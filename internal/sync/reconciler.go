package sync

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"golang.org/x/sync/semaphore"

	"github.com/wireops/wireops/internal/audit"
	"github.com/wireops/wireops/internal/compose"
	"github.com/wireops/wireops/internal/config"
	"github.com/wireops/wireops/internal/configfiles"
	"github.com/wireops/wireops/internal/constants"
	"github.com/wireops/wireops/internal/crypto"
	"github.com/wireops/wireops/internal/envvars"
	gitpkg "github.com/wireops/wireops/internal/git"
	"github.com/wireops/wireops/internal/notify"
	"github.com/wireops/wireops/internal/protocol"
	"github.com/wireops/wireops/internal/registry"
	"github.com/wireops/wireops/internal/safepath"
	"github.com/wireops/wireops/internal/secrets"
	"github.com/wireops/wireops/internal/statemetrics"
)

// WorkerDispatcher defines how the reconciler sends compose commands to workers.
// The MTLSServer implements this interface.
type WorkerDispatcher interface {
	Dispatch(ctx context.Context, workerID string, cmd interface{}) (protocol.CommandResult, error)
	// IsConnected reports whether the worker currently has an active WebSocket connection.
	IsConnected(workerID string) bool
}

type Reconciler struct {
	app              core.App
	mu               sync.Map
	repoMu           sync.Map
	projectMu        sync.Map
	activeReconciles sync.Map
	notifier         *notify.Notifier
	renderer         *Renderer
	dispatcher       WorkerDispatcher
	secretsRegistry  *secrets.Registry
}

func NewReconciler(app core.App, notifier *notify.Notifier, dispatcher WorkerDispatcher) *Reconciler {
	key := crypto.NormalizeSecretKey(os.Getenv("SECRET_KEY"))

	reg := secrets.NewDefaultRegistry(app, key)

	return &Reconciler{
		app:             app,
		notifier:        notifier,
		renderer:        NewRenderer(app),
		dispatcher:      dispatcher,
		secretsRegistry: reg,
	}
}

// resolveWorker returns the assigned worker id and fingerprint for a stack.
func (r *Reconciler) resolveWorker(stack *core.Record) (workerID, fingerprint string, err error) {
	workerID = stack.GetString("worker")
	if workerID == "" {
		return "", "", fmt.Errorf("stack has no worker assigned")
	}
	worker, err := r.app.FindRecordById("workers", workerID)
	if err != nil {
		return "", "", fmt.Errorf("failed to find worker %s: %w", workerID, err)
	}
	return workerID, worker.GetString("fingerprint"), nil
}

// resolveComposeRuntimeFlags resolves the force_pull/remove_orphans flags to
// send with a deploy command. remove_orphans defaults to true (the
// historical, unconditional behavior) for every stack except one explicitly
// created from a wireops.yaml with remove_orphans: false.
func resolveComposeRuntimeFlags(stack *core.Record) (forcePull, removeOrphans bool) {
	forcePull = stack.GetBool("force_pull")
	removeOrphans = true
	configSource := stack.GetString("config_source")
	fileManaged := configSource == "wireops_file" || configSource == "compose_embedded"
	if fileManaged && !stack.GetBool("remove_orphans") {
		removeOrphans = false
	}
	return forcePull, removeOrphans
}

// resolveRegistryAuth builds the per-command Docker config from the registry
// hosts referenced by the final rendered Compose YAML. Rendered revisions
// deliberately retain Compose placeholders, so interpolate against the same
// .env values sent to the worker before selecting credentials. Overrides have
// already been applied at this point. Missing credentials remain anonymous; a
// matching credential that cannot be loaded fails the deploy rather than
// producing an opaque unauthorized pull later.
func (r *Reconciler) resolveRegistryAuth(composeContent []byte, envVars []string) (authB64 string, insecureHosts []string, err error) {
	hosts, err := registry.RegistryHostsFromComposeYAMLWithEnv(composeContent, envVars)
	if err != nil {
		return "", nil, err
	}
	return registry.BuildDockerAuthForHosts(r.app, hosts)
}

// deployUpTimeoutSeconds returns the stack's own deploy_timeout_seconds
// (sourced from wireops.yaml's timeout field) when positive, otherwise the
// global default from config.GetDeployTimeout(). This bounds only the
// worker's `docker compose up` step — see withDeployTimeout.
func deployUpTimeoutSeconds(stack *core.Record) int {
	if seconds := stack.GetInt("deploy_timeout_seconds"); seconds > 0 {
		return seconds
	}
	return int(config.GetDeployTimeout().Seconds())
}

// withDeployTimeout wraps ctx with a deadline covering both phases the
// worker will run for this dispatch: config.GetPullTimeout() for `docker
// compose pull` plus deployUpTimeoutSeconds for `docker compose up`. The two
// budgets are also sent to the worker individually (see
// protocol.DeployCommand.PullTimeoutSeconds/UpTimeoutSeconds) so it enforces
// them as separate deadlines instead of racing a single one across both
// commands — a slow registry on a large image shouldn't need a bigger
// deploy_timeout_seconds just to survive the download.
func withDeployTimeout(ctx context.Context, stack *core.Record) (context.Context, context.CancelFunc) {
	total := config.GetPullTimeout() + time.Duration(deployUpTimeoutSeconds(stack))*time.Second
	return context.WithTimeout(ctx, total)
}

// ReconcileStack fetches the repo, checks for changes, and deploys the compose stack.
func (r *Reconciler) ReconcileStack(ctx context.Context, stackID string, trigger string, queueTotal int) error {
	return r.reconcile(ctx, stackID, trigger, queueTotal, nil)
}

func (r *Reconciler) reconcile(ctx context.Context, stackID, trigger string, queueTotal int, op *core.Record) (retErr error) {
	mu := r.stackMutex(stackID)
	before, _ := r.activeReconciles.Load(stackID)
	if !mu.TryLock() {
		if op != nil {
			// A new reconcile could take the lock between TryLock and Load.
			// Only name the holder if the same entry spans both observations.
			if entry, ok := r.activeReconciles.Load(stackID); ok && entry == before {
				active := entry.(*activeReconcile)
				op.Set("busy_operation_id", active.operationID)
				if id := active.syncLogID.Load(); id != nil {
					op.Set("busy_sync_log_id", *id)
				}
			}
			return finishDeployOperation(r.app, op, "busy", "A reconcile is already in progress for this stack.")
		}
		log.Printf("[reconciler] stack %s already syncing, skipping", stackID)
		return nil
	}
	defer mu.Unlock()

	active := &activeReconcile{operation: op}
	if op != nil {
		active.operationID = op.Id
	}
	r.activeReconciles.Store(stackID, active)
	defer r.activeReconciles.Delete(stackID)

	if op != nil {
		op.Set("state", "running")
		op.Set("started_at", time.Now().UTC())
		if err := r.app.Save(op); err != nil {
			saveErr := finishDeployOperation(r.app, op, "error", "Could not record the start of synchronization.")
			return errors.Join(err, saveErr)
		}
		defer func() {
			if panicValue := recover(); panicValue != nil {
				_ = r.finishTrackedReconcile(op, errors.New("Synchronization interrupted. The deployment result is unknown."))
				panic(panicValue)
			}
			finishErr := r.finishTrackedReconcile(op, retErr)
			if errors.Is(retErr, errExpectedCommitMismatch) {
				retErr = nil
			}
			retErr = errors.Join(retErr, finishErr)
		}()
	}

	retErr = r.reconcileStackLocked(ctx, stackID, trigger, queueTotal, op)
	if errors.Is(retErr, errReconcileDeferred) {
		return nil
	}
	return retErr
}

func (r *Reconciler) reconcileStackLocked(ctx context.Context, stackID, trigger string, queueTotal int, op *core.Record) error {

	stack, err := r.app.FindRecordById("stacks", stackID)
	if err != nil {
		return fmt.Errorf("stack not found: %w", err)
	}

	if stack.GetString("status") == "paused" {
		return nil
	}

	if trigger == "cron" && stack.GetBool("secret_error") {
		log.Printf("[reconciler] stack %s previously failed on secret fetch, skipping cron reconcile until fixed and manually triggered", stackID)
		return nil
	}

	if stack.GetString("source_type") == "local" {
		if err := observeDeployCommit(op, ""); err != nil {
			return err
		}
		return r.reconcileLocalStack(ctx, stackID, stack, trigger, op)
	}

	if err := r.checkSecretBackends(stackID, trigger, "", stack); err != nil {
		return err
	}

	originalStatus := stack.GetString("status")
	prevStatus := effectivePrevStatus(stack)
	if err := r.saveRecordStatus(stack, "stacks", "syncing", fmt.Sprintf("start reconcile trigger=%s", trigger)); err != nil {
		return err
	}

	// --- git fetch ---
	gitFetchStart := time.Now()

	repoID := stack.GetString("repository")
	repo, err := r.app.FindRecordById("repositories", repoID)
	if err != nil {
		errMsg := fmt.Sprintf("repository %s not found for stack %s", repoID, stackID)
		r.logFailureWithPhase(stackID, trigger, "", errMsg, constants.PhaseGitFetch, gitFetchStart)
		r.markSyncError(stack, errMsg)
		return fmt.Errorf("%s: %w", errMsg, err)
	}

	// The repo-level ticker (or a concurrent manual/webhook trigger) owns the
	// actual git fetch; cron ticks here just read its already-fetched state.
	remoteSHA, gitRepo, err := r.ensureRepoFetched(ctx, repo, trigger)
	if err != nil {
		errMsg := fmt.Sprintf("git fetch failed for repo %s: %v", repoID, err)
		r.logFailureWithPhase(stackID, trigger, "", errMsg, constants.PhaseGitFetch, gitFetchStart)
		r.markSyncError(stack, errMsg)
		return fmt.Errorf("git operation failed: %w", err)
	}
	if err := observeDeployCommit(op, remoteSHA); err != nil {
		if restoreErr := r.saveRecordStatus(stack, "stacks", originalStatus, "restore status after commit mismatch"); restoreErr != nil {
			return restoreErr
		}
		return err
	}
	// Reload the repo record: ensureRepoFetched may have refreshed
	// last_commit_sha/status via a fetch this call or another goroutine triggered.
	repo, err = r.app.FindRecordById("repositories", repoID)
	if err != nil {
		errMsg := fmt.Sprintf("repository %s vanished mid-reconcile for stack %s", repoID, stackID)
		r.logFailureWithPhase(stackID, trigger, remoteSHA, errMsg, constants.PhaseGitFetch, gitFetchStart)
		r.markSyncError(stack, errMsg, remoteSHA)
		return fmt.Errorf("%s: %w", errMsg, err)
	}

	// Re-read the committed schedule straight after the fetch, before any of
	// the skip gates below. It has to run even on a reconcile that deploys
	// nothing: the renderer strips the x-wireops block, so editing only
	// `timeout:` or `sync.interval` leaves the rendered compose byte-identical
	// and every gate below would short-circuit — which is exactly the case
	// this exists for. A definition that cannot be read is logged and the
	// stored values are kept; the render phase validates the compose properly
	// and fails with a better message than this would.
	r.refreshScheduleUnderRepoLock(stack, repoID, stackID)

	// lastSHA is this stack's own last deployed commit (not the repo's prior
	// fetch state, since the repo fetch cadence is now decoupled from this
	// stack's tick): a stack has "changes to pick up" when the repo's current
	// known commit differs from what it last deployed.
	lastSHA := stack.GetString("deployed_commit")

	workerID, workerFingerprint, err := r.resolveWorker(stack)
	if err != nil {
		errMsg := fmt.Sprintf("worker resolution failed: %v", err)
		r.logFailureWithPhase(stackID, trigger, "", errMsg, constants.PhaseGitFetch, gitFetchStart)
		r.markSyncError(stack, errMsg, remoteSHA)
		return fmt.Errorf("%s", errMsg)
	}
	// git_fetch phase (repo lookup, clone/fetch, local SHA, persist repo,
	// worker resolution) is now known-complete — its sync_log_phases row is
	// written retroactively once we know which sync_logs row (if any) this
	// deploy attempt ends up with, below.
	gitFetchDuration := time.Since(gitFetchStart).Milliseconds()

	isOnline := r.dispatcher != nil && r.dispatcher.IsConnected(workerID)

	neverSynced := stack.GetString("last_synced_at") == ""
	repoChanged := gitpkg.HasChanged(remoteSHA, lastSHA)

	if !isOnline {
		if op != nil {
			if err := r.saveRecordStatus(stack, "stacks", originalStatus, "restore status after worker disconnect"); err != nil {
				return err
			}
			return errors.New("worker disconnected before deployment")
		}
		if repoChanged || trigger != "cron" {
			log.Printf("[reconciler] worker %s is offline, queueing pending reconcile for stack %s", workerID, stackID)
			if err := r.queuePendingReconcile(stackID, trigger, remoteSHA); err != nil {
				_ = r.logFailure(stackID, trigger, remoteSHA, err.Error())
				_ = r.markSyncError(stack, err.Error(), remoteSHA)
				return err
			}
			if shouldMarkPendingOnQueue(stack) {
				if err := r.saveRecordStatus(stack, "stacks", "pending", "mark stack pending after offline queue"); err != nil {
					return err
				}
			}
			return errReconcileDeferred
		}
		// Worker offline but no changes and it's a cron, just skip quietly.
		if err := r.saveRecordStatus(stack, "stacks", prevStatus, "restore status after offline cron skip"); err != nil {
			return err
		}
		return errReconcileDeferred
	}

	// Worker is online. Fetch the currently running commit SHA from the worker.
	// This is used as a fast-path skip for the cron trigger: if the container is
	// already running the expected commit AND the repo hasn't changed, we can skip
	// without even running the renderer. However, this check can fail if docker
	// compose didn't recreate the container (e.g. only wireops labels changed),
	// leaving a stale commit_sha label. The renderer-based skip below handles that.
	containerSHA := ""
	if !neverSynced {
		containerSHA = r.inspectStackCommit(ctx, workerID, stackID)
	}

	if trigger == "cron" && !neverSynced && !repoChanged && containerSHA == remoteSHA {
		if err := r.restoreStatusAfterSkip(stack, prevStatus, "restore status after unchanged container skip"); err != nil {
			return err
		}
		return nil
	}

	// The job-wait policy runs before any checkout read and outside the
	// repository lock: with wait_running_jobs: always it blocks for as long
	// as jobs keep running, and holding a read lock across that would stall
	// every fetch — and, through the RWMutex's writer priority, every other
	// stack's reconcile — for the whole wait.
	reusedSyncLog, err := r.waitForRunningJobs(ctx, stack, repoID, stackID, trigger, remoteSHA)
	if err != nil {
		return err
	}

	// From here on we read commit objects and compose/env files out of the
	// repo's shared working tree (workspace/<repoID>), so a concurrent
	// fetch/reset (repo ticker or another trigger) must not rewrite those
	// files out from under us mid-read.
	//
	// The lock is released as soon as the last of those reads is done
	// (GenerateRevision below), not at function exit: an RWMutex gives
	// writers priority, so a single queued fetch waiting behind a deploy
	// would block every other stack's RLock for the whole deploy. Everything
	// after the render works from memory and DATA_DIR, never the checkout.
	// sync.OnceFunc keeps the early release and the deferred one from
	// double-unlocking, the same idiom used for TryLockStack.
	repoRLock := r.repoMutex(repoID)
	repoRLock.RLock()
	releaseRepoRead := sync.OnceFunc(repoRLock.RUnlock)
	defer releaseRepoRead()

	// The fetch above ran (and released its lock) before we got here, and
	// the job wait may have taken minutes, so a concurrent fetch/reset could
	// have moved the working tree past the SHA captured earlier. Reload
	// under the read lock so the SHA we render and record as
	// deployed_commit matches the checked-out files we're about to read.
	shaBeforeWait := remoteSHA
	if fresh, ferr := r.app.FindRecordById("repositories", repoID); ferr == nil {
		if sha := fresh.GetString("last_commit_sha"); sha != "" {
			remoteSHA = sha
		}
	}
	if reopened, oerr := gogit.PlainOpen(filepath.Join(r.reposWorkspace(), repoID)); oerr == nil {
		gitRepo = reopened
	}

	if op != nil {
		head, err := gitRepo.Head()
		if err != nil {
			if restoreErr := r.saveRecordStatus(stack, "stacks", originalStatus, "restore status after reading Git HEAD failed"); restoreErr != nil {
				return errors.Join(err, restoreErr)
			}
			return fmt.Errorf("read Git HEAD before rendering: %w", err)
		}
		remoteSHA = head.Hash().String()
	}
	if err := observeDeployCommit(op, remoteSHA); err != nil {
		if restoreErr := r.saveRecordStatus(stack, "stacks", originalStatus, "restore status after checkout changed"); restoreErr != nil {
			return restoreErr
		}
		return err
	}

	// waitForRunningJobs stamped its sync log with the pre-wait SHA, and the
	// row is reused as this deploy's log. updateSyncLog only writes
	// status/output/duration, so realign commit_sha explicitly rather than
	// reporting the deploy against a commit it did not build.
	if reusedSyncLog != nil && remoteSHA != shaBeforeWait {
		if err := r.updateSyncLogCommit(reusedSyncLog.Id, remoteSHA); err != nil {
			log.Printf("[reconciler] warning: failed to realign sync log %s to commit %s: %v", reusedSyncLog.Id, remoteSHA, err)
		}
	}

	commitMsg := ""
	if obj, err := gitRepo.CommitObject(mustParseHash(remoteSHA)); err == nil {
		commitMsg = obj.Message
	}

	// --- compose deploy ---
	// This phase (env/secrets load, lint, docker compose config via
	// GenerateRevision) is local and normally sub-second. Give it its own
	// fresh timeout budget instead of inheriting whatever remains of ctx's
	// shared reconcile deadline: the git fetch above can retry for several
	// minutes against a flaky remote (cloneOrFetchWithRetry), and if that
	// exhausts most of the parent deadline, compose config would otherwise
	// fail instantly with a misleading "context deadline exceeded" even
	// though the render itself never ran long. freshTimeout drops ctx's
	// already-ticking deadline but still cancels renderCtx on a real parent
	// cancellation (e.g. app shutdown), not merely on ctx's own timeout.
	renderCtx, renderCancel := freshTimeout(ctx, renderPhaseTimeout)
	defer renderCancel()

	renderStart := time.Now()
	workDir, err := r.stackWorkDir(stack, repoID)
	if err != nil {
		errMsg := fmt.Sprintf("invalid compose_path: %v", err)
		r.logFailureWithPhase(stackID, trigger, remoteSHA, errMsg, constants.PhaseRender, renderStart,
			completedPhase{constants.PhaseGitFetch, gitFetchStart, gitFetchDuration, ""})
		r.markSyncError(stack, errMsg, remoteSHA)
		return fmt.Errorf("%s", errMsg)
	}

	composeFile, err := r.resolveComposeFile(stack, workDir, stackID, trigger, remoteSHA)
	if err != nil {
		return err
	}

	envVars, envErr := r.loadEnvVars(renderCtx, stackID)
	if envErr != nil {
		errMsg := fmt.Sprintf("failed to load env vars: %v", envErr)
		r.logFailureWithPhase(stackID, trigger, remoteSHA, errMsg, constants.PhaseRender, renderStart,
			completedPhase{constants.PhaseGitFetch, gitFetchStart, gitFetchDuration, ""})
		r.markSecretError(stack, errMsg, remoteSHA)
		return fmt.Errorf("%s", errMsg)
	}

	sopsStart := time.Now()
	sopsValues, sopsErr := r.loadSopsEnv(renderCtx, repo, workDir)
	if sopsErr != nil {
		errMsg := fmt.Sprintf("failed to decrypt SOPS secrets file: %v", sopsErr)
		r.logFailureWithPhase(stackID, trigger, remoteSHA, errMsg, constants.PhaseSecretsFetch, sopsStart,
			completedPhase{constants.PhaseGitFetch, gitFetchStart, gitFetchDuration, ""},
			completedPhase{constants.PhaseRender, renderStart, time.Since(renderStart).Milliseconds(), ""})
		r.markSecretError(stack, errMsg, remoteSHA)
		return fmt.Errorf("%s", errMsg)
	}
	envVars = overlaySopsEnv(envVars, sopsValues)
	r.clearSecretError(stack, "stacks")

	// --- lint ---
	// This run is only for the deploy timeline's phase detail — it never aborts
	// the reconcile itself. GenerateRevision below runs its own lint.Run over
	// the fully-resolved config and does abort on error-severity findings; this
	// earlier one exists so the timeline shows *why* before the render phase
	// fails, and so a render success still has a lint summary attached.
	lintRes := r.lintCompose(renderCtx, containmentRootFor(repo, workDir), workDir, composeFile, workerID, envVars)
	if lintRes.err != nil {
		log.Printf("[reconciler] lint skipped for stack %s: %v", stackID, lintRes.err)
	} else if len(lintRes.report.Findings) > 0 {
		log.Printf("[reconciler] lint for stack %s: %s", stackID, lintRes.report.Summary())
	}

	// Reload stack after possible checksum/version update by renderer setup.
	// (stack record may have been modified above by markError etc.)
	stack, err = r.app.FindRecordById("stacks", stackID)
	if err != nil {
		return fmt.Errorf("stack vanished mid-reconcile: %w", err)
	}
	prevChecksum := stack.GetString("checksum")
	prevVersion := stack.GetInt("current_version")

	renderRes, err := r.renderer.GenerateRevision(renderCtx, stack, repo, workDir, composeFile, envVars, remoteSHA, false, workerID, workerFingerprint, LoadRenderOverrides(stack))
	if err != nil && errors.Is(err, ErrUnknownOverrideService) {
		r.clearStaleRenderOverrides(stack, stackID, err.Error())
		renderRes, err = r.renderer.GenerateRevision(renderCtx, stack, repo, workDir, composeFile, envVars, remoteSHA, false, workerID, workerFingerprint, nil)
	}
	if err != nil {
		errMsg := fmt.Sprintf("failed to generate label revision: %v", err)
		// Backfill the phases that already succeeded, so a render failure
		// still shows what the lint found rather than dropping it.
		r.logFailureWithPhaseAnd(stackID, trigger, remoteSHA, errMsg, constants.PhaseRender, renderStart, func(pt *phaseTracker) {
			_ = pt.recordCompleted(constants.PhaseGitFetch, constants.PhaseStatusSuccess, gitFetchStart, gitFetchDuration, "")
			recordLintPhase(pt, lintRes)
		})
		r.markSyncError(stack, errMsg, remoteSHA)
		return fmt.Errorf("%s", errMsg)
	}
	// Last read of the repo checkout is done. The rendered revision lives in
	// DATA_DIR and the env/SOPS values are already in memory, so the dispatch
	// loop, the post-check and the record writes below need no repo lock.
	releaseRepoRead()

	renderDuration := time.Since(renderStart).Milliseconds()
	r.upsertStackConfigTracking(stackID, renderRes.ConfigFiles)

	// If the renderer found no changes (same checksum -> same version returned),
	// the compose file content is identical to what's already deployed. Skip the
	// deploy regardless of whether the commit SHA changed — a new commit may have
	// only touched other files in the repo (e.g. README, job.yaml, etc.).
	// The compose checksum is the definitive signal, not the commit SHA.
	if !neverSynced && renderRes.Checksum == prevChecksum && renderRes.Version == prevVersion {
		log.Printf("[reconciler] %s skip: compose unchanged for stack %s (checksum=%s)", trigger, stackID, renderRes.Checksum)
		if err := r.restoreStatusAfterSkip(stack, prevStatus, "restore status after unchanged compose skip"); err != nil {
			return err
		}
		if trigger != "cron" {
			output := fmt.Sprintf(
				"No changes detected.\n\nRendered compose checksum: %s\nRevision: v%d\nDeployment skipped because the rendered compose matches the last generated revision.",
				renderRes.Checksum,
				renderRes.Version,
			)
			return r.logNoopSyncWithPhases(ctx, stack, stackID, trigger, remoteSHA, commitMsg, output, reusedSyncLog, gitFetchStart, gitFetchDuration, lintRes, renderStart, renderDuration)
		}
		return nil
	}

	var syncLog *core.Record
	if reusedSyncLog != nil {
		syncLog = reusedSyncLog
	} else {
		syncLog, err = r.createSyncLog(stackID, trigger, remoteSHA, commitMsg)
		if err != nil {
			return fmt.Errorf("failed to create sync log: %w", err)
		}
	}

	pt := newPhaseTracker(r.app, syncLog.Id)
	defer pt.finishCurrentAsError("deploy aborted")
	_ = pt.recordCompleted(constants.PhaseGitFetch, constants.PhaseStatusSuccess, gitFetchStart, gitFetchDuration, "")
	recordLintPhase(pt, lintRes)
	if reusedSyncLog == nil {
		_ = pt.recordSkipped(constants.PhasePolicyCheck, "no wait needed")
	}
	_ = pt.recordCompleted(constants.PhaseRender, constants.PhaseStatusSuccess, renderStart, renderDuration, renderPhaseDetail(renderRes))

	r.notifier.Dispatch(ctx, notify.Payload{
		Event:     notify.SyncStarted,
		StackID:   stackID,
		StackName: stack.GetString("name"),
		SyncLogID: syncLog.Id,
		Trigger:   trigger,
		CommitSHA: remoteSHA,
	})

	renderedFilePath := r.renderer.GetRevisionFilePath(stackID, renderRes.Version)
	var output string
	var runErr error
	var duration int64
	var lastComposeContent []byte

	_ = pt.start(constants.PhaseDispatch)

	// Held across the retry loop so a project-identity migration never races
	// another stack tearing the same previous project down. Released as soon
	// as the deploy is over — the post-check only reads container state.
	releaseProject := sync.OnceFunc(r.lockDeployProject(workerID, renderRes))
	defer releaseProject()

	var lastAttemptStart time.Time
	var composeUpMs int64
	var failureReason string

	maxRetries := 3
	for attempt := 1; attempt <= maxRetries; attempt++ {
		// Every retry starts a fresh dispatch attempt. In particular, a
		// previous worker error must not suppress the next dispatch.
		runErr = nil
		failureReason = ""
		start := time.Now()
		lastAttemptStart = start
		composeContent, err := r.readRenderedCompose(stack, stackID, trigger, remoteSHA, renderedFilePath)
		if err != nil {
			return err
		}
		lastComposeContent = composeContent
		registryAuthB64, insecureRegistries, registryErr := r.resolveRegistryAuth(composeContent, envVars)
		if registryErr != nil {
			// A matching credential must be decryptable before the worker can
			// receive a command. Never fall back to anonymous authentication.
			runErr = fmt.Errorf("failed to resolve registry credentials: %w", registryErr)
		}
		envFileB64, b64Err := buildEnvFileB64(envVars)
		if runErr == nil && b64Err != nil {
			runErr = fmt.Errorf("failed to serialize env vars for remote deploy: %w", b64Err)
		}
		if runErr == nil {
			forcePull, removeOrphans := resolveComposeRuntimeFlags(stack)
			dispatchCtx, cancelDispatch := withDeployTimeout(ctx, stack)
			baseCommand := protocol.DeployCommand{
				CommandID:          syncLog.Id,
				StackID:            stackID,
				CommitSHA:          remoteSHA,
				Trigger:            trigger,
				QueueTotal:         queueTotal,
				ComposeFileB64:     base64.StdEncoding.EncodeToString(composeContent),
				EnvFileB64:         envFileB64,
				ForcePull:          forcePull,
				RemoveOrphans:      removeOrphans,
				RegistryAuthB64:    registryAuthB64,
				InsecureRegistries: insecureRegistries,
				PullTimeoutSeconds: int(config.GetPullTimeout().Seconds()),
				UpTimeoutSeconds:   deployUpTimeoutSeconds(stack),
			}
			command, commandErr := r.deployCommandForRender(workerID, baseCommand, renderRes, false, false, false)
			var result protocol.CommandResult
			var dispatchErr error
			if commandErr != nil {
				dispatchErr = commandErr
			} else {
				result, dispatchErr = r.dispatcher.Dispatch(dispatchCtx, workerID, command)
			}
			cancelDispatch()
			composeUpMs = result.ComposeUpMs
			failureReason = deployFailureReason(result, dispatchErr)
			output, runErr = extractDispatchResult(result, dispatchErr)
		}

		duration += time.Since(start).Milliseconds()

		if runErr == nil {
			break // Success
		}

		if registryErr != nil {
			break
		}
		if shouldRetryDeploy(attempt, maxRetries) {
			log.Printf("[reconciler] deploy attempt %d of %d failed for stack %s: %v, retrying in 3s...", attempt, maxRetries, stackID, runErr)
			if syncLog != nil {
				if err := r.updateSyncLog(syncLog.Id, "running", fmt.Sprintf("%s\n\n[Attempt %d failed: %v. Retrying in 3s...]\n", output, attempt, runErr), duration); err != nil {
					_ = r.markDeployError(stack, err.Error(), remoteSHA)
					return err
				}
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(3 * time.Second):
			}
		}
	}

	releaseProject()

	if runErr != nil {
		_ = pt.finish(constants.PhaseDispatch, constants.PhaseStatusError, runErr.Error())
		errOutput := buildErrorOutput(output, runErr)

		// A deploy killed by its own budget is the one failure that can leave
		// the host *ahead* of the record: `docker compose up` is not atomic,
		// so the containers it had already recreated are running the new
		// revision while deployed_commit still names the old one. Ask the
		// worker what is actually there before writing a record that
		// contradicts it (issue #178 item 2). Every other failure leaves the
		// deployed_* fields untouched, as before.
		deployStatus := "error"
		if failureReason == reasonTimeout {
			converged := r.convergeAfterTimeout(ctx, workerID, stackID, workDir, lastComposeContent, remoteSHA, lastSHA)
			if converged.Detail != "" {
				errOutput += "\n\n[post-timeout] " + converged.Detail
			}
			if converged.Converged {
				deployStatus = converged.Status
				applyTimeoutConvergence(stack, renderRes, remoteSHA)
			}
		}

		if err := r.updateSyncLog(syncLog.Id, "error", errOutput, duration); err != nil {
			_ = r.markDeployError(stack, err.Error(), remoteSHA)
			return err
		}
		// One save: markDeployFailure persists the convergence above along
		// with the error bundle, so the record never exists in a state where
		// the revision moved but the failure is unrecorded.
		if err := r.markDeployFailure(stack, failureReason, deployStatus, errOutput, remoteSHA); err != nil {
			return err
		}
		_ = pt.start(constants.PhaseNotify)
		r.notifier.Dispatch(ctx, notify.Payload{
			Event:      notify.SyncError,
			StackID:    stackID,
			StackName:  stack.GetString("name"),
			SyncLogID:  syncLog.Id,
			Trigger:    trigger,
			CommitSHA:  remoteSHA,
			DurationMs: duration,
			Error:      runErr.Error(),
		})
		_ = pt.finish(constants.PhaseNotify, constants.PhaseStatusSuccess, "")
		return runErr
	}
	_ = pt.finish(constants.PhaseDispatch, constants.PhaseStatusSuccess, "")
	r.recordWorkerAckAndComposeUpPhases(pt, syncLog.Id, lastAttemptStart, composeUpMs)

	_ = pt.start(constants.PhasePostCheck)
	check := r.postDeployCheck(ctx, workerID, stackID, workDir, lastComposeContent, op != nil)
	recordDeployHealth(op, check)
	output = output + "\n\n[post-check] " + check.Detail
	postCheckStatus := constants.PhaseStatusSuccess
	if check.Status == "error" || check.Status == "degraded" {
		postCheckStatus = constants.PhaseStatusError
	}
	_ = pt.finish(constants.PhasePostCheck, postCheckStatus, check.Detail)

	stack.Set("last_synced_at", time.Now().UTC().Format(time.RFC3339))
	stack.Set("status", check.Status)
	stack.Set("deployed_version", renderRes.Version)
	stack.Set("deployed_commit", remoteSHA)
	stack.Set("deployed_checksum", renderRes.Checksum)
	stack.Set("deployed_at", time.Now().UTC().Format(time.RFC3339))
	persistProjectIdentity(stack, renderRes)
	r.clearLastError(stack)
	if err := r.saveRecord(stack, "stacks", "complete reconcile"); err != nil {
		_ = r.updateSyncLog(syncLog.Id, "error", "worker deploy succeeded but failed to persist stack success: "+err.Error(), duration)
		return err
	}
	logStatus := "success"
	if check.Status != "active" {
		logStatus = check.Status
	}
	if err := r.updateSyncLog(syncLog.Id, logStatus, output, duration); err != nil {
		_ = r.markDeployError(stack, err.Error(), remoteSHA)
		return err
	}
	notifyEvent := notify.SyncDone
	notifyErr := ""
	if check.Status == "error" {
		notifyEvent = notify.SyncError
		notifyErr = check.Detail
	}
	_ = pt.start(constants.PhaseNotify)
	r.notifier.Dispatch(ctx, notify.Payload{
		Event:      notifyEvent,
		StackID:    stackID,
		StackName:  stack.GetString("name"),
		SyncLogID:  syncLog.Id,
		Trigger:    trigger,
		CommitSHA:  remoteSHA,
		DurationMs: duration,
		Error:      notifyErr,
	})
	_ = pt.finish(constants.PhaseNotify, constants.PhaseStatusSuccess, "")

	return nil
}

// shouldRetryDeploy reports whether an ordinary failed deploy should make
// another worker attempt. Credential preparation errors exit the retry loop
// before this helper is reached.
func shouldRetryDeploy(attempt, maxRetries int) bool {
	return attempt < maxRetries
}

// RollbackStack resets the repo to a given commit and redeploys the stack.
func (r *Reconciler) RollbackStack(ctx context.Context, stackID string, commitSHA string) error {
	mu := r.stackMutex(stackID)
	if !mu.TryLock() {
		return fmt.Errorf("stack %s already syncing", stackID)
	}
	defer mu.Unlock()

	stack, err := r.app.FindRecordById("stacks", stackID)
	if err != nil {
		return fmt.Errorf("stack not found: %w", err)
	}

	if err := r.checkSecretBackends(stackID, "manual", commitSHA, stack); err != nil {
		return err
	}

	if err := r.saveRecordStatus(stack, "stacks", "syncing", "start rollback"); err != nil {
		return err
	}

	gitFetchStart := time.Now()

	repoID := stack.GetString("repository")
	repo, err := r.app.FindRecordById("repositories", repoID)
	if err != nil {
		errMsg := fmt.Sprintf("repository %s not found for stack %s", repoID, stackID)
		r.logFailureWithPhase(stackID, "manual", commitSHA, errMsg, constants.PhaseGitFetch, gitFetchStart)
		r.markSyncError(stack, errMsg, commitSHA)
		return fmt.Errorf("%s: %w", errMsg, err)
	}

	workspace := r.reposWorkspace()
	repoDir := filepath.Join(workspace, repoID)

	// Serialize against the repo-level fetch ticker (and any other concurrent
	// fetch/reset) so this reset never races a concurrent clone/fetch on the
	// same working tree.
	repoMu := r.repoMutex(repoID)
	repoMu.Lock()
	resetErr := func() error {
		defer repoMu.Unlock()

		gogitRepo, err := gogit.PlainOpen(repoDir)
		if err != nil {
			return fmt.Errorf("failed to open local repo directory: %s: %w", repoDir, err)
		}

		wt, err := gogitRepo.Worktree()
		if err != nil {
			return fmt.Errorf("failed to get worktree: %w", err)
		}

		return wt.Reset(&gogit.ResetOptions{
			Commit: mustParseHash(commitSHA),
			Mode:   gogit.HardReset,
		})
	}()
	if resetErr != nil {
		errMsg := fmt.Sprintf("git reset to %s failed: %v", commitSHA, resetErr)
		r.logFailureWithPhase(stackID, "manual", commitSHA, errMsg, constants.PhaseGitFetch, gitFetchStart)
		r.markSyncError(stack, errMsg, commitSHA)
		return fmt.Errorf("git reset failed: %w", resetErr)
	}
	gitFetchDuration := time.Since(gitFetchStart).Milliseconds()

	renderStart := time.Now()
	workDir, err := r.stackWorkDir(stack, repoID)
	if err != nil {
		errMsg := fmt.Sprintf("invalid compose_path: %v", err)
		r.logFailureWithPhase(stackID, "manual", commitSHA, errMsg, constants.PhaseRender, renderStart,
			completedPhase{constants.PhaseGitFetch, gitFetchStart, gitFetchDuration, ""})
		r.markSyncError(stack, errMsg, commitSHA)
		return fmt.Errorf("%s", errMsg)
	}
	composeFile, err := r.resolveComposeFile(stack, workDir, stackID, "manual", commitSHA)
	if err != nil {
		return err
	}

	envVars, envErr := r.loadEnvVars(ctx, stackID)
	if envErr != nil {
		errMsg := fmt.Sprintf("failed to load env vars: %v", envErr)
		r.logFailureWithPhase(stackID, "manual", commitSHA, errMsg, constants.PhaseRender, renderStart,
			completedPhase{constants.PhaseGitFetch, gitFetchStart, gitFetchDuration, ""})
		r.markSecretError(stack, errMsg, commitSHA)
		return fmt.Errorf("%s", errMsg)
	}

	sopsStart := time.Now()
	sopsValues, sopsErr := r.loadSopsEnv(ctx, repo, workDir)
	if sopsErr != nil {
		errMsg := fmt.Sprintf("failed to decrypt SOPS secrets file: %v", sopsErr)
		r.logFailureWithPhase(stackID, "manual", commitSHA, errMsg, constants.PhaseSecretsFetch, sopsStart,
			completedPhase{constants.PhaseGitFetch, gitFetchStart, gitFetchDuration, ""},
			completedPhase{constants.PhaseRender, renderStart, time.Since(renderStart).Milliseconds(), ""})
		r.markSecretError(stack, errMsg, commitSHA)
		return fmt.Errorf("%s", errMsg)
	}
	envVars = overlaySopsEnv(envVars, sopsValues)
	r.clearSecretError(stack, "stacks")

	workerID, workerFingerprint, err := r.resolveWorker(stack)
	if err != nil {
		errMsg := fmt.Sprintf("worker resolution failed: %v", err)
		r.logFailureWithPhase(stackID, "manual", commitSHA, errMsg, constants.PhaseGitFetch, gitFetchStart)
		r.markSyncError(stack, errMsg, commitSHA)
		return fmt.Errorf("%s", errMsg)
	}

	renderRes, err := r.renderer.GenerateRevision(ctx, stack, repo, workDir, composeFile, envVars, commitSHA, true, workerID, workerFingerprint, LoadRenderOverrides(stack))
	if err != nil {
		errMsg := fmt.Sprintf("failed to generate label revision on rollback: %v", err)
		r.logFailureWithPhase(stackID, "manual", commitSHA, errMsg, constants.PhaseRender, renderStart,
			completedPhase{constants.PhaseGitFetch, gitFetchStart, gitFetchDuration, ""})
		r.markSyncError(stack, errMsg, commitSHA)
		return fmt.Errorf("%s", errMsg)
	}
	renderDuration := time.Since(renderStart).Milliseconds()
	r.upsertStackConfigTracking(stackID, renderRes.ConfigFiles)

	syncLog, err := r.createSyncLog(stackID, "manual", commitSHA, "rollback to "+commitSHA)
	if err != nil {
		_ = r.markSyncError(stack, err.Error(), commitSHA)
		return err
	}

	pt := newPhaseTracker(r.app, syncLog.Id)
	defer pt.finishCurrentAsError("rollback aborted")
	_ = pt.recordCompleted(constants.PhaseGitFetch, constants.PhaseStatusSuccess, gitFetchStart, gitFetchDuration, "")
	_ = pt.recordSkipped(constants.PhaseLint, "n/a: rollback deploys an already-linted revision")
	_ = pt.recordSkipped(constants.PhasePolicyCheck, "n/a: rollback")
	_ = pt.recordCompleted(constants.PhaseRender, constants.PhaseStatusSuccess, renderStart, renderDuration, renderPhaseDetail(renderRes))

	r.notifier.Dispatch(ctx, notify.Payload{
		Event:     notify.SyncStarted,
		StackID:   stackID,
		StackName: stack.GetString("name"),
		SyncLogID: syncLog.Id,
		Trigger:   "manual",
		CommitSHA: commitSHA,
	})

	start := time.Now()
	_ = pt.start(constants.PhaseDispatch)

	renderedFilePath := r.renderer.GetRevisionFilePath(stackID, renderRes.Version)
	var output string
	var runErr error

	composeContent, err := r.readRenderedCompose(stack, stackID, "manual", commitSHA, renderedFilePath)
	if err != nil {
		return err
	}
	var cmdID string
	if syncLog != nil {
		cmdID = syncLog.Id
	}
	var composeUpMs int64
	var failureReason string
	registryAuthB64, insecureRegistries, registryErr := r.resolveRegistryAuth(composeContent, envVars)
	if registryErr != nil {
		// A matching but unreadable credential must stop the rollback before
		// the worker attempts an anonymous pull.
		runErr = fmt.Errorf("failed to resolve registry credentials: %w", registryErr)
	}
	envFileB64, b64Err := buildEnvFileB64(envVars)
	if runErr == nil && b64Err != nil {
		runErr = fmt.Errorf("failed to serialize env vars for remote rollback: %w", b64Err)
	}
	if runErr == nil {
		// Same project guard as ReconcileStack: a rollback can carry a
		// project-identity migration too. Released when the function
		// returns, like the cancelDispatch below it.
		defer r.lockDeployProject(workerID, renderRes)()

		forcePull, removeOrphans := resolveComposeRuntimeFlags(stack)
		dispatchCtx, cancelDispatch := withDeployTimeout(ctx, stack)
		defer cancelDispatch()
		baseCommand := protocol.DeployCommand{
			CommandID:          cmdID,
			StackID:            stackID,
			CommitSHA:          commitSHA,
			Trigger:            "rollback",
			ComposeFileB64:     base64.StdEncoding.EncodeToString(composeContent),
			EnvFileB64:         envFileB64,
			ForcePull:          forcePull,
			RemoveOrphans:      removeOrphans,
			RegistryAuthB64:    registryAuthB64,
			InsecureRegistries: insecureRegistries,
			PullTimeoutSeconds: int(config.GetPullTimeout().Seconds()),
			UpTimeoutSeconds:   deployUpTimeoutSeconds(stack),
		}
		command, commandErr := r.deployCommandForRender(workerID, baseCommand, renderRes, false, false, false)
		var result protocol.CommandResult
		var dispatchErr error
		if commandErr != nil {
			dispatchErr = commandErr
		} else {
			result, dispatchErr = r.dispatcher.Dispatch(dispatchCtx, workerID, command)
		}
		composeUpMs = result.ComposeUpMs
		failureReason = deployFailureReason(result, dispatchErr)
		output, runErr = extractDispatchResult(result, dispatchErr)
	}

	duration := time.Since(start).Milliseconds()

	if runErr != nil {
		_ = pt.finish(constants.PhaseDispatch, constants.PhaseStatusError, runErr.Error())
		errOutput := buildErrorOutput(output, runErr)
		if err := r.updateSyncLog(syncLog.Id, "error", errOutput, duration); err != nil {
			_ = r.markDeployError(stack, err.Error(), commitSHA)
			return err
		}
		_ = pt.start(constants.PhaseNotify)
		r.notifier.Dispatch(ctx, notify.Payload{
			Event:      notify.SyncError,
			StackID:    stackID,
			StackName:  stack.GetString("name"),
			SyncLogID:  syncLog.Id,
			Trigger:    "manual",
			CommitSHA:  commitSHA,
			DurationMs: duration,
			Error:      runErr.Error(),
		})
		_ = pt.finish(constants.PhaseNotify, constants.PhaseStatusSuccess, "")
		if err := r.markDeployFailure(stack, failureReason, "error", errOutput, commitSHA); err != nil {
			return err
		}
		return runErr
	}
	_ = pt.finish(constants.PhaseDispatch, constants.PhaseStatusSuccess, "")
	r.recordWorkerAckAndComposeUpPhases(pt, cmdID, start, composeUpMs)

	repo.Set("last_commit_sha", commitSHA)
	repo.Set("last_fetched_at", time.Now().UTC().Format(time.RFC3339))
	if err := r.saveRecord(repo, "repositories", "persist rollback repository state"); err != nil {
		_ = r.updateSyncLog(syncLog.Id, "error", "rollback succeeded but failed to persist repository state: "+err.Error(), duration)
		return err
	}

	_ = pt.start(constants.PhasePostCheck)
	check := r.postDeployCheck(ctx, workerID, stackID, workDir, composeContent, false)
	output = output + "\n\n[post-check] " + check.Detail
	postCheckStatus := constants.PhaseStatusSuccess
	if check.Status == "error" || check.Status == "degraded" {
		postCheckStatus = constants.PhaseStatusError
	}
	_ = pt.finish(constants.PhasePostCheck, postCheckStatus, check.Detail)

	// Rollback's terminal success state is historically "paused" (to avoid
	// GitOps re-syncing it back to HEAD), not "active" — only remap it when
	// the post-check found a real problem.
	rollbackStatus := resolvePostDeployStatus(check.Status, true)

	stack.Set("last_synced_at", time.Now().UTC().Format(time.RFC3339))
	stack.Set("status", rollbackStatus)
	stack.Set("deployed_version", renderRes.Version)
	stack.Set("deployed_commit", commitSHA)
	stack.Set("deployed_checksum", renderRes.Checksum)
	stack.Set("deployed_at", time.Now().UTC().Format(time.RFC3339))
	persistProjectIdentity(stack, renderRes)
	r.clearLastError(stack)
	if err := r.saveRecord(stack, "stacks", "complete rollback"); err != nil {
		_ = r.updateSyncLog(syncLog.Id, "error", "rollback succeeded but failed to persist stack state: "+err.Error(), duration)
		return err
	}
	logStatus := "success"
	if check.Status != "active" {
		logStatus = check.Status
	}
	if err := r.updateSyncLog(syncLog.Id, logStatus, output, duration); err != nil {
		_ = r.markDeployError(stack, err.Error(), commitSHA)
		return err
	}
	notifyEvent := notify.SyncDone
	notifyErr := ""
	if check.Status == "error" {
		notifyEvent = notify.SyncError
		notifyErr = check.Detail
	}
	_ = pt.start(constants.PhaseNotify)
	r.notifier.Dispatch(ctx, notify.Payload{
		Event:      notifyEvent,
		StackID:    stackID,
		StackName:  stack.GetString("name"),
		SyncLogID:  syncLog.Id,
		Trigger:    "manual",
		CommitSHA:  commitSHA,
		DurationMs: duration,
		Error:      notifyErr,
	})
	_ = pt.finish(constants.PhaseNotify, constants.PhaseStatusSuccess, "")

	return nil
}

// resolvePostDeployStatus mirrors the normal reconcile path (status set
// straight from the post-deploy check) except that on a successful deploy the
// caller can opt into leaving the stack paused, e.g. to keep the scheduler
// from racing a follow-up reconcile against a redeploy or rollback the
// operator triggered by hand.
func resolvePostDeployStatus(checkStatus string, pauseAfter bool) string {
	if checkStatus == "active" && pauseAfter {
		return "paused"
	}
	return checkStatus
}

// ForceRedeployStack runs a force redeploy with recreate options and logs it.
// Like every other reconcile path, it reapplies whatever render_overrides are persisted
// on the stack record — a plain force redeploy must not silently drop active overrides.
func (r *Reconciler) ForceRedeployStack(ctx context.Context, stackID string, recreateContainers, recreateVolumes, recreateNetworks, pauseAfter bool) error {
	mu := r.stackMutex(stackID)
	if !mu.TryLock() {
		return fmt.Errorf("stack %s already syncing", stackID)
	}
	defer mu.Unlock()

	stack, err := r.app.FindRecordById("stacks", stackID)
	if err != nil {
		return fmt.Errorf("stack not found: %w", err)
	}

	if err := r.checkSecretBackends(stackID, "redeploy", "", stack); err != nil {
		return err
	}

	if err := r.saveRecordStatus(stack, "stacks", "syncing", "start force redeploy"); err != nil {
		return err
	}

	repoID := stack.GetString("repository")
	repo, err := r.app.FindRecordById("repositories", repoID)
	if err != nil {
		errMsg := fmt.Sprintf("repository %s not found for stack %s", repoID, stackID)
		r.logFailure(stackID, "redeploy", "", errMsg)
		r.markSyncError(stack, errMsg)
		return fmt.Errorf("%s: %w", errMsg, err)
	}

	lastSHA := repo.GetString("last_commit_sha")
	syncLog, err := r.createSyncLog(stackID, "redeploy", lastSHA, "force redeploy")
	if err != nil {
		_ = r.markSyncError(stack, err.Error(), lastSHA)
		return err
	}
	if r.notifier != nil {
		r.notifier.Dispatch(ctx, notify.Payload{
			Event:     notify.SyncStarted,
			StackID:   stackID,
			StackName: stack.GetString("name"),
			SyncLogID: syncLog.Id,
			Trigger:   "redeploy",
			CommitSHA: lastSHA,
		})
	}

	pt := newPhaseTracker(r.app, syncLog.Id)
	defer pt.finishCurrentAsError("force redeploy aborted")
	// Force redeploy reuses the repository's already-known last_commit_sha —
	// there's no git fetch or wait_running_jobs step in this flow.
	_ = pt.recordSkipped(constants.PhaseGitFetch, "n/a: force redeploy uses last known commit")
	_ = pt.recordSkipped(constants.PhaseLint, "n/a: force redeploy")
	_ = pt.recordSkipped(constants.PhasePolicyCheck, "n/a: force redeploy")
	_ = pt.start(constants.PhaseRender)

	// Declared ahead of failRedeploy, which reads it: the dispatch below
	// assigns it, and the closure is called from both sides of that point.
	var failureReason string

	failRedeploy := func(errMsg string, duration int64, category string) error {
		// A reason only ever accompanies a deploy-category failure: the
		// "sync" calls below all happen before anything is dispatched, so
		// failureReason is necessarily still empty for them.
		reason := ""
		if category == "deploy" {
			reason = failureReason
		}
		pt.finishCurrentAsError(errMsg)
		if err := r.updateSyncLog(syncLog.Id, "error", errMsg, duration); err != nil {
			_ = r.markStackError(stack, category, err.Error(), lastSHA)
			return err
		}
		if r.notifier != nil {
			r.notifier.Dispatch(ctx, notify.Payload{
				Event:      notify.SyncError,
				StackID:    stackID,
				StackName:  stack.GetString("name"),
				SyncLogID:  syncLog.Id,
				Trigger:    "redeploy",
				CommitSHA:  lastSHA,
				DurationMs: duration,
				Error:      errMsg,
			})
		}
		if err := r.markStackFailure(stack, category, reason, "error", errMsg, lastSHA); err != nil {
			return err
		}
		return fmt.Errorf("%s", errMsg)
	}

	start := time.Now()

	workDir, err := r.stackWorkDir(stack, repoID)
	if err != nil {
		errMsg := fmt.Sprintf("invalid compose_path: %v", err)
		return failRedeploy(errMsg, time.Since(start).Milliseconds(), "sync")
	}
	composeFile := stack.GetString("compose_file")
	if composeFile == "" {
		composeFile = "docker-compose.yml"
	}

	envVars, envErr := r.loadEnvVars(ctx, stackID)
	if envErr != nil {
		errMsg := fmt.Sprintf("failed to load env vars: %v", envErr)
		stack.Set("secret_error", true)
		return failRedeploy(errMsg, time.Since(start).Milliseconds(), "sync")
	}

	_ = pt.start(constants.PhaseSecretsFetch)
	sopsValues, sopsErr := r.loadSopsEnv(ctx, repo, workDir)
	if sopsErr != nil {
		errMsg := fmt.Sprintf("failed to decrypt SOPS secrets file: %v", sopsErr)
		stack.Set("secret_error", true)
		return failRedeploy(errMsg, time.Since(start).Milliseconds(), "sync")
	}
	envVars = overlaySopsEnv(envVars, sopsValues)
	r.clearSecretError(stack, "stacks")

	workerID, workerFingerprint, err := r.resolveWorker(stack)
	if err != nil {
		errMsg := fmt.Sprintf("worker resolution failed: %v", err)
		return failRedeploy(errMsg, time.Since(start).Milliseconds(), "sync")
	}

	renderRes, err := r.renderer.GenerateRevision(ctx, stack, repo, workDir, composeFile, envVars, lastSHA, true, workerID, workerFingerprint, LoadRenderOverrides(stack))
	if err != nil {
		errMsg := fmt.Sprintf("failed to generate label revision on redeploy: %v", err)
		return failRedeploy(errMsg, time.Since(start).Milliseconds(), "sync")
	}
	r.upsertStackConfigTracking(stackID, renderRes.ConfigFiles)

	renderedFilePath := r.renderer.GetRevisionFilePath(stackID, renderRes.Version)
	var output string
	var runErr error

	composeContent, err := r.readRenderedCompose(stack, stackID, "redeploy", lastSHA, renderedFilePath)
	if err != nil {
		return failRedeploy(err.Error(), time.Since(start).Milliseconds(), "sync")
	}
	_ = pt.finish(constants.PhaseRender, constants.PhaseStatusSuccess, renderPhaseDetail(renderRes))
	_ = pt.start(constants.PhaseDispatch)
	dispatchStart := time.Now()
	var composeUpMs int64
	var cmdID string
	if syncLog != nil {
		cmdID = syncLog.Id
	}
	registryAuthB64, insecureRegistries, registryErr := r.resolveRegistryAuth(composeContent, envVars)
	if registryErr != nil {
		// A matching credential could not be prepared. Keep this operation
		// local instead of sending a command that would pull anonymously.
		runErr = fmt.Errorf("failed to resolve registry credentials: %w", registryErr)
	}
	envFileB64, b64Err := buildEnvFileB64(envVars)
	if runErr == nil && b64Err != nil {
		runErr = fmt.Errorf("failed to serialize env vars for remote redeploy: %w", b64Err)
	}
	if runErr == nil {
		// Same project guard as ReconcileStack. Released when the function
		// returns, like the cancelDispatch below it.
		defer r.lockDeployProject(workerID, renderRes)()

		forcePull, removeOrphans := resolveComposeRuntimeFlags(stack)
		dispatchCtx, cancelDispatch := withDeployTimeout(ctx, stack)
		defer cancelDispatch()
		baseCommand := protocol.DeployCommand{
			CommandID:          cmdID,
			StackID:            stackID,
			CommitSHA:          lastSHA,
			Trigger:            "force-redeploy",
			ComposeFileB64:     base64.StdEncoding.EncodeToString(composeContent),
			EnvFileB64:         envFileB64,
			ForcePull:          forcePull,
			RemoveOrphans:      removeOrphans,
			RegistryAuthB64:    registryAuthB64,
			InsecureRegistries: insecureRegistries,
			PullTimeoutSeconds: int(config.GetPullTimeout().Seconds()),
			UpTimeoutSeconds:   deployUpTimeoutSeconds(stack),
		}
		command, commandErr := r.deployCommandForRender(workerID, baseCommand, renderRes, recreateContainers, recreateVolumes, recreateNetworks)
		var result protocol.CommandResult
		var dispatchErr error
		if commandErr != nil {
			dispatchErr = commandErr
		} else {
			result, dispatchErr = r.dispatcher.Dispatch(dispatchCtx, workerID, command)
		}
		composeUpMs = result.ComposeUpMs
		failureReason = deployFailureReason(result, dispatchErr)
		output, runErr = extractDispatchResult(result, dispatchErr)
	}

	duration := time.Since(start).Milliseconds()

	if runErr != nil {
		errOutput := buildErrorOutput(output, runErr)
		return failRedeploy(errOutput, duration, "deploy")
	}
	_ = pt.finish(constants.PhaseDispatch, constants.PhaseStatusSuccess, "")
	r.recordWorkerAckAndComposeUpPhases(pt, cmdID, dispatchStart, composeUpMs)

	_ = pt.start(constants.PhasePostCheck)
	check := r.postDeployCheck(ctx, workerID, stackID, workDir, composeContent, false)
	output = output + "\n\n[post-check] " + check.Detail
	postCheckStatus := constants.PhaseStatusSuccess
	if check.Status == "error" || check.Status == "degraded" {
		postCheckStatus = constants.PhaseStatusError
	}
	_ = pt.finish(constants.PhasePostCheck, postCheckStatus, check.Detail)

	redeployStatus := resolvePostDeployStatus(check.Status, pauseAfter)

	stack.Set("last_synced_at", time.Now().UTC().Format(time.RFC3339))
	stack.Set("status", redeployStatus)
	stack.Set("deployed_version", renderRes.Version)
	stack.Set("deployed_commit", lastSHA)
	stack.Set("deployed_checksum", renderRes.Checksum)
	stack.Set("deployed_at", time.Now().UTC().Format(time.RFC3339))
	persistProjectIdentity(stack, renderRes)
	r.clearLastError(stack)
	if err := r.saveRecord(stack, "stacks", "complete force redeploy"); err != nil {
		_ = r.updateSyncLog(syncLog.Id, "error", "redeploy succeeded but failed to persist stack state: "+err.Error(), duration)
		return err
	}
	logStatus := "success"
	if check.Status != "active" {
		logStatus = check.Status
	}
	if err := r.updateSyncLog(syncLog.Id, logStatus, output, duration); err != nil {
		_ = r.markDeployError(stack, err.Error(), lastSHA)
		return err
	}
	_ = pt.start(constants.PhaseNotify)
	if r.notifier != nil {
		notifyEvent := notify.SyncDone
		notifyErr := ""
		if check.Status == "error" {
			notifyEvent = notify.SyncError
			notifyErr = check.Detail
		}
		r.notifier.Dispatch(ctx, notify.Payload{
			Event:      notifyEvent,
			StackID:    stackID,
			StackName:  stack.GetString("name"),
			SyncLogID:  syncLog.Id,
			Trigger:    "redeploy",
			CommitSHA:  lastSHA,
			DurationMs: duration,
			Error:      notifyErr,
		})
	}
	_ = pt.finish(constants.PhaseNotify, constants.PhaseStatusSuccess, "")

	return nil
}

// --- helpers ---

func (r *Reconciler) stackMutex(stackID string) *sync.Mutex {
	mu, _ := r.mu.LoadOrStore(stackID, &sync.Mutex{})
	return mu.(*sync.Mutex)
}

// IsSyncing reports whether stackID currently holds its per-stack mutex —
// i.e. a reconcile/transfer/migrate is in flight. Callers that need to
// reject a concurrent mutation synchronously (e.g. the migrate route's 409
// guard) probe with a TryLock/Unlock pair rather than blocking.
//
// This is a point-in-time check only: a caller doing a multi-step mutation
// (validate, then act) needs TryLockStack instead, to hold the lock across
// its own critical section rather than re-probing and racing whatever else
// might acquire it in between.
func (r *Reconciler) IsSyncing(stackID string) bool {
	mu := r.stackMutex(stackID)
	if !mu.TryLock() {
		return true
	}
	mu.Unlock()
	return false
}

// TryLockStack attempts to acquire stackID's per-stack mutex without
// blocking, returning ok=false if a reconcile/transfer/migrate already holds
// it. On success the caller owns the lock and must call release exactly
// once (e.g. via defer) — typically held across a whole validate-then-act
// critical section, unlike IsSyncing's single point-in-time probe.
func (r *Reconciler) TryLockStack(stackID string) (release func(), ok bool) {
	mu := r.stackMutex(stackID)
	if !mu.TryLock() {
		return nil, false
	}
	return mu.Unlock, true
}

// repoMutex guards a repository's on-disk working tree at
// workspace/<repoID>: writers (FetchRepo, RollbackStack) take the write lock
// while they clone/fetch/reset it; readers (ReconcileStack, once it starts
// reading commit objects and compose/env files out of that same directory)
// take the read lock so they never observe a torn checkout mid-fetch.
func (r *Reconciler) repoMutex(repoID string) *repositoryMutex {
	if mu, ok := r.repoMu.Load(repoID); ok {
		return mu.(*repositoryMutex)
	}
	mu, _ := r.repoMu.LoadOrStore(repoID, &repositoryMutex{semaphore.NewWeighted(repositoryWriterWeight)})
	return mu.(*repositoryMutex)
}

// One writer consumes the full capacity. Readers use a single slot each.
// Writers waiting for a request can abandon the queue when its context ends.
const repositoryWriterWeight = 1 << 30

type repositoryMutex struct{ slots *semaphore.Weighted }

func (m *repositoryMutex) LockContext(ctx context.Context) error {
	return m.slots.Acquire(ctx, repositoryWriterWeight)
}

func (m *repositoryMutex) Lock()         { _ = m.LockContext(context.Background()) }
func (m *repositoryMutex) Unlock()       { m.slots.Release(repositoryWriterWeight) }
func (m *repositoryMutex) TryLock() bool { return m.slots.TryAcquire(repositoryWriterWeight) }
func (m *repositoryMutex) RLock()        { _ = m.slots.Acquire(context.Background(), 1) }
func (m *repositoryMutex) RUnlock()      { m.slots.Release(1) }

// RemoveRepoWorkspace deletes a repository's on-disk working tree through the
// same per-repo lock that FetchRepo/RollbackStack hold, so the directory is
// never yanked out from under an in-flight clone/fetch/reset. Callers should
// stop the repo's fetch ticker first (Scheduler.RemoveRepoWorkspace does).
//
// Any fetch still queued behind the lock re-reads the repositories record
// before touching disk, so it fails fast once the record is gone instead of
// recreating the directory we just removed.
func (r *Reconciler) RemoveRepoWorkspace(repoID string) error {
	mu := r.repoMutex(repoID)
	mu.Lock()
	defer mu.Unlock()

	if err := os.RemoveAll(filepath.Join(r.reposWorkspace(), repoID)); err != nil {
		return err
	}
	r.repoMu.Delete(repoID)
	return nil
}

// projectMutex guards one Compose project on one worker. Project names are
// unique per worker (the renderer forces the top-level `name`, and migration
// 75 backs it with a unique index), so this normally never contends — it
// exists for the one case where two stacks really do act on the same project:
// a project-identity migration, where the deploy also tears the *previous*
// project down (see deployCommandForRender). Two legacy stacks that shared a
// checkout directory derived the same basename project name, and the old
// workDir mutex is what kept their first post-upgrade deploys from tearing
// each other down. Keyed on worker + project, it keeps that guarantee without
// serializing unrelated stacks that merely share a directory.
func (r *Reconciler) projectMutex(workerID, projectName string) *sync.Mutex {
	mu, _ := r.projectMu.LoadOrStore(workerID+"|"+projectName, &sync.Mutex{})
	return mu.(*sync.Mutex)
}

// lockDeployProject locks every Compose project a deploy of render is about
// to touch and returns a release func for all of them. An identity migration
// touches two: it tears the previous project down and brings the target up,
// and target names are only unique among *persisted* records — an in-flight
// render elsewhere can still be heading for the same one — so holding just
// one of the pair would leave the other open to a concurrent `up`.
//
// Names are locked in sorted order so two deploys that overlap on both
// projects can never take them in opposite orders and deadlock.
func (r *Reconciler) lockDeployProject(workerID string, render *RenderResult) func() {
	var names []string
	if render != nil {
		if render.ProjectName != "" {
			names = append(names, render.ProjectName)
		}
		if render.PreviousProjectName != "" && render.PreviousProjectName != render.ProjectName {
			names = append(names, render.PreviousProjectName)
		}
	}
	if len(names) == 0 {
		return func() {}
	}
	sort.Strings(names)

	locked := make([]*sync.Mutex, 0, len(names))
	for _, name := range names {
		mu := r.projectMutex(workerID, name)
		mu.Lock()
		locked = append(locked, mu)
	}
	return func() {
		for i := len(locked) - 1; i >= 0; i-- {
			locked[i].Unlock()
		}
	}
}

// FetchRepo clones or fetches the given repository's working tree and persists
// its last_commit_sha/last_fetched_at/status. It is the single place that
// touches a repository's on-disk clone, coordinated via a per-repo mutex so
// stacks sharing a repository never race on the same working directory.
//
// For trigger=="cron" (the repo's own background ticker) it uses a
// non-blocking TryLock and skips quietly if a fetch is already in flight.
// Any other trigger (manual/webhook/redeploy-initiated) blocks until it can
// acquire the lock, so a user-initiated sync deterministically waits for a
// fresh pull instead of racing with a concurrent fetch.
func (r *Reconciler) FetchRepo(ctx context.Context, repoID, trigger string) (changed bool, remoteSHA string, err error) {
	return r.fetchRepo(ctx, repoID, trigger != "cron")
}

// fetchRepo is FetchRepo with the lock policy stated explicitly: blocking
// callers wait for an in-flight fetch and observe its result, non-blocking
// ones skip quietly. Callers that have no cached repository state to fall
// back on (the bootstrap path in ensureRepoFetched) must block even on a
// cron tick, otherwise they mistake a healthy concurrent fetch for a repo
// that was never fetched.
func (r *Reconciler) fetchRepo(ctx context.Context, repoID string, blocking bool) (changed bool, remoteSHA string, err error) {
	mu := r.repoMutex(repoID)
	if blocking {
		if err := mu.LockContext(ctx); err != nil {
			return false, "", err
		}
		defer mu.Unlock()
	} else {
		if !mu.TryLock() {
			log.Printf("[reconciler] repo %s already fetching, skipping", repoID)
			return false, "", nil
		}
		defer mu.Unlock()
	}

	repo, err := r.app.FindRecordById("repositories", repoID)
	if err != nil {
		return false, "", fmt.Errorf("repository %s not found: %w", repoID, err)
	}

	gitAuth, authErr := r.resolveGitAuth(ctx, repoID)
	if authErr != nil {
		log.Printf("[reconciler] failed to resolve auth for repo %s; continuing without auth", repoID)
	}

	workspace := r.reposWorkspace()
	gitURL := repo.GetString("git_url")
	branch := repo.GetString("branch")
	if branch == "" {
		branch = "main"
	}

	repoDir := filepath.Join(workspace, repoID)
	if _, statErr := os.Stat(filepath.Join(repoDir, ".git")); os.IsNotExist(statErr) {
		_ = os.RemoveAll(repoDir)
		log.Printf("[reconciler] repo dir missing for %s, will clone fresh", repoID)
	}

	gitRepo, err := r.cloneOrFetchWithRetry(ctx, repoID, gitURL, branch, gitAuth, workspace)
	if err != nil {
		r.markError(repo, "repositories")
		return false, "", fmt.Errorf("git operation failed for repo %s (%s): %w", repo.GetString("name"), gitURL, err)
	}

	remoteSHA, err = gitpkg.LocalHeadSHA(gitRepo)
	if err != nil {
		return false, "", fmt.Errorf("failed to get local SHA after fetching branch %s: %w", branch, err)
	}

	lastSHA := repo.GetString("last_commit_sha")
	changed = gitpkg.HasChanged(remoteSHA, lastSHA)

	repo.Set("last_commit_sha", remoteSHA)
	repo.Set("last_fetched_at", time.Now().UTC().Format(time.RFC3339))
	repo.Set("status", "connected")
	if err := r.saveRecord(repo, "repositories", "persist fetched repository state"); err != nil {
		return changed, remoteSHA, err
	}

	return changed, remoteSHA, nil
}

// ensureRepoFetched returns the repository's current remote HEAD SHA and an
// open handle to its working tree, without necessarily performing a git
// fetch itself. cron ticks read the state the repo's own ticker already
// keeps fresh; any other trigger forces an immediate fetch so a
// user-initiated sync is guaranteed up to date.
func (r *Reconciler) ensureRepoFetched(ctx context.Context, repo *core.Record, trigger string) (remoteSHA string, gitRepo *gogit.Repository, err error) {
	repoID := repo.Id
	repoDir := filepath.Join(r.reposWorkspace(), repoID)
	_, statErr := os.Stat(filepath.Join(repoDir, ".git"))
	neverFetched := repo.GetString("last_fetched_at") == "" || os.IsNotExist(statErr)

	if trigger != "cron" || neverFetched {
		// A never-fetched repo has no cached last_commit_sha to fall back on,
		// so it has to wait for whatever fetch is in flight rather than skip
		// it — skipping would surface as a false "has not been fetched yet"
		// sync error while a healthy fetch is still running.
		if _, sha, fetchErr := r.fetchRepo(ctx, repoID, true); fetchErr != nil {
			return "", nil, fetchErr
		} else if sha != "" {
			remoteSHA = sha
		}
	}

	// Reload the repo record in case FetchRepo (this call or a concurrent
	// repo-ticker fetch) updated last_commit_sha since it was loaded.
	fresh, err := r.app.FindRecordById("repositories", repoID)
	if err != nil {
		return "", nil, fmt.Errorf("repository %s not found: %w", repoID, err)
	}
	if remoteSHA == "" {
		remoteSHA = fresh.GetString("last_commit_sha")
	}
	if remoteSHA == "" {
		return "", nil, fmt.Errorf("repository %s has not been fetched yet", repoID)
	}

	gitRepo, err = gogit.PlainOpen(repoDir)
	if err != nil {
		return "", nil, fmt.Errorf("failed to open local repo directory: %s: %w", repoDir, err)
	}
	return remoteSHA, gitRepo, nil
}

func (r *Reconciler) stackWorkDir(stack *core.Record, repoID string) (string, error) {
	workspace := r.reposWorkspace()
	base := filepath.Join(workspace, repoID)
	composePath := stack.GetString("compose_path")
	if err := safepath.ValidateComposePath(composePath); err != nil {
		return "", err
	}
	if composePath != "" && composePath != "." {
		return filepath.Join(base, composePath), nil
	}
	return base, nil
}

// reconcileLocalStack handles the reconcile loop for stacks imported from a local
// filesystem path (source_type=local), bypassing the git fetch flow.
func (r *Reconciler) reconcileLocalStack(ctx context.Context, stackID string, stack *core.Record, trigger string, op *core.Record) (retErr error) {
	if err := r.checkSecretBackends(stackID, trigger, "", stack); err != nil {
		return err
	}

	importPath := stack.GetString("import_path")
	if importPath == "" {
		errMsg := "import_path is required for local stacks"
		r.logFailure(stackID, trigger, "", errMsg)
		r.markSyncError(stack, errMsg)
		return fmt.Errorf("%s", errMsg)
	}

	workerID, workerFingerprint, err := r.resolveWorker(stack)
	if err != nil {
		errMsg := fmt.Sprintf("worker resolution failed: %v", err)
		r.logFailure(stackID, trigger, "", errMsg)
		r.markSyncError(stack, errMsg)
		return fmt.Errorf("%s", errMsg)
	}
	isOnline := r.dispatcher != nil && r.dispatcher.IsConnected(workerID)
	if !isOnline {
		if op != nil {
			return errors.New("worker disconnected before deployment")
		}
		log.Printf("[reconciler] worker %s is offline, queueing pending reconcile for local stack %s", workerID, stackID)
		if err := r.queuePendingReconcile(stackID, trigger, ""); err != nil {
			_ = r.logFailure(stackID, trigger, "", err.Error())
			_ = r.markSyncError(stack, err.Error())
			return err
		}
		if shouldMarkPendingOnQueue(stack) {
			if err := r.saveRecordStatus(stack, "stacks", "pending", "mark local stack pending after offline queue"); err != nil {
				return err
			}
		}
		return errReconcileDeferred
	}

	prevStatus := effectivePrevStatus(stack)
	if err := r.saveRecordStatus(stack, "stacks", "syncing", fmt.Sprintf("start local reconcile trigger=%s", trigger)); err != nil {
		return err
	}

	// Read the compose file from the worker host via ReadFileCommand.
	// This is this flow's equivalent of the git-based flows' git_fetch phase
	// (fetching the desired compose source), since local stacks have no git
	// repository to clone/fetch from.
	fetchStart := time.Now()
	var composeContent []byte
	var workDir, composeFile string

	cmdID := fmt.Sprintf("readfile-%s", stackID)
	result, dispatchErr := r.dispatcher.Dispatch(ctx, workerID, protocol.ReadFileCommand{
		CommandID: cmdID,
		Path:      importPath,
	})
	if dispatchErr != nil || result.Error != "" {
		errMsg := fmt.Sprintf("failed to read remote compose file %s: %v %s", importPath, dispatchErr, result.Error)
		r.logFailureWithPhase(stackID, trigger, "", errMsg, constants.PhaseGitFetch, fetchStart)
		r.markSyncError(stack, errMsg)
		return fmt.Errorf("%s", errMsg)
	}
	data, err := base64.StdEncoding.DecodeString(result.Output)
	if err != nil {
		errMsg := fmt.Sprintf("failed to decode remote compose file: %v", err)
		r.logFailureWithPhase(stackID, trigger, "", errMsg, constants.PhaseGitFetch, fetchStart)
		r.markSyncError(stack, errMsg)
		return fmt.Errorf("%s", errMsg)
	}
	composeContent = data

	// Store a local working copy in a temporary directory so the generated .env
	// used for interpolation never lands in persistent stack storage.
	workDir, err = os.MkdirTemp("", "wireops-local-stack-*")
	if err != nil {
		errMsg := fmt.Sprintf("failed to create temp work dir: %v", err)
		r.logFailureWithPhase(stackID, trigger, "", errMsg, constants.PhaseGitFetch, fetchStart)
		r.markSyncError(stack, errMsg)
		return fmt.Errorf("%s", errMsg)
	}
	defer func() {
		if cleanupErr := os.RemoveAll(workDir); cleanupErr != nil {
			errMsg := fmt.Sprintf("failed to clean temp work dir for local stack %s (trigger=%s): %v", stackID, trigger, cleanupErr)
			log.Printf("[reconciler] %s", errMsg)
			_ = r.logFailure(stackID, trigger, "", errMsg)
			if retErr == nil {
				retErr = fmt.Errorf("%s", errMsg)
			}
		}
	}()

	sourceFile := filepath.Join(workDir, "source.yml")
	if writeErr := os.WriteFile(sourceFile, composeContent, 0644); writeErr != nil {
		errMsg := fmt.Sprintf("failed to write source file: %v", writeErr)
		r.logFailureWithPhase(stackID, trigger, "", errMsg, constants.PhaseGitFetch, fetchStart)
		r.markSyncError(stack, errMsg)
		return fmt.Errorf("%s", errMsg)
	}
	composeFile = "source.yml"
	fetchDuration := time.Since(fetchStart).Milliseconds()

	// Change detection: compare SHA256 of raw file content with stored checksum.
	newChecksum := fmt.Sprintf("%x", sha256bytes(composeContent))
	currentChecksum := stack.GetString("checksum")
	neverSynced := stack.GetString("last_synced_at") == ""
	fileChanged := newChecksum != currentChecksum

	if trigger == "cron" && !neverSynced && !fileChanged {
		if err := r.restoreStatusAfterSkip(stack, prevStatus, "restore status after unchanged local stack skip"); err != nil {
			return err
		}
		return nil
	}

	renderStart := time.Now()
	envVars, envErr := r.loadEnvVars(ctx, stackID)
	if envErr != nil {
		errMsg := fmt.Sprintf("failed to load env vars: %v", envErr)
		r.logFailureWithPhase(stackID, trigger, "", errMsg, constants.PhaseRender, renderStart,
			completedPhase{constants.PhaseGitFetch, fetchStart, fetchDuration, ""})
		r.markSecretError(stack, errMsg)
		return fmt.Errorf("%s", errMsg)
	}
	r.clearSecretError(stack, "stacks")

	// Local stacks (source_type=local) have only the single compose file
	// copied from the worker host into workDir, not a git checkout — a
	// dev.wireops.config.* annotation here would simply fail to resolve its
	// source, which is the expected outcome (configs is a GitOps-only feature).
	renderRes, err := r.renderer.GenerateRevision(ctx, stack, nil, workDir, composeFile, envVars, "imported", false, workerID, workerFingerprint, LoadRenderOverrides(stack))
	if err != nil && errors.Is(err, ErrUnknownOverrideService) {
		r.clearStaleRenderOverrides(stack, stackID, err.Error())
		renderRes, err = r.renderer.GenerateRevision(ctx, stack, nil, workDir, composeFile, envVars, "imported", false, workerID, workerFingerprint, nil)
	}
	if err != nil {
		errMsg := fmt.Sprintf("failed to generate label revision: %v", err)
		r.logFailureWithPhase(stackID, trigger, "", errMsg, constants.PhaseRender, renderStart,
			completedPhase{constants.PhaseGitFetch, fetchStart, fetchDuration, ""})
		r.markSyncError(stack, errMsg)
		return fmt.Errorf("%s", errMsg)
	}
	renderDuration := time.Since(renderStart).Milliseconds()

	syncLog, err := r.createSyncLog(stackID, trigger, "imported", "local stack sync")
	if err != nil {
		return fmt.Errorf("failed to create sync log: %w", err)
	}

	pt := newPhaseTracker(r.app, syncLog.Id)
	defer pt.finishCurrentAsError("local sync aborted")
	_ = pt.recordCompleted(constants.PhaseGitFetch, constants.PhaseStatusSuccess, fetchStart, fetchDuration, "")
	_ = pt.recordSkipped(constants.PhaseLint, "n/a: local stack compose comes from the worker, not git")
	_ = pt.recordSkipped(constants.PhasePolicyCheck, "n/a: local stack sync")
	_ = pt.recordCompleted(constants.PhaseRender, constants.PhaseStatusSuccess, renderStart, renderDuration, renderPhaseDetail(renderRes))

	renderedFilePath := r.renderer.GetRevisionFilePath(stackID, renderRes.Version)
	recreateContainers := neverSynced
	recreateVolumes := false
	if neverSynced {
		recreateVolumes = stack.GetBool("import_recreate_volumes")
	}

	var output string
	var runErr error
	var composeUpMs int64
	var failureReason string
	start := time.Now()
	_ = pt.start(constants.PhaseDispatch)

	composeBytes, err := r.readRenderedCompose(stack, stackID, trigger, "", renderedFilePath)
	if err != nil {
		return err
	}
	b64 := base64.StdEncoding.EncodeToString(composeBytes)

	registryAuthB64, insecureRegistries, registryErr := r.resolveRegistryAuth(composeBytes, envVars)
	if registryErr != nil {
		// Do not continue to either imported-stack deploy path with missing
		// authentication when a matching credential is unreadable.
		runErr = fmt.Errorf("failed to resolve registry credentials: %w", registryErr)
	}
	envFileB64, b64Err := buildEnvFileB64(envVars)
	if runErr == nil && b64Err != nil {
		runErr = fmt.Errorf("failed to serialize env vars for remote local-sync: %w", b64Err)
	}
	if runErr == nil && recreateContainers {
		forcePull, removeOrphans := resolveComposeRuntimeFlags(stack)
		dispatchCtx, cancelDispatch := withDeployTimeout(ctx, stack)
		defer cancelDispatch()
		baseCommand := protocol.DeployCommand{
			CommandID:          syncLog.Id,
			StackID:            stackID,
			CommitSHA:          "imported",
			Trigger:            trigger,
			ComposeFileB64:     b64,
			EnvFileB64:         envFileB64,
			ForcePull:          forcePull,
			RemoveOrphans:      removeOrphans,
			RegistryAuthB64:    registryAuthB64,
			InsecureRegistries: insecureRegistries,
			PullTimeoutSeconds: int(config.GetPullTimeout().Seconds()),
			UpTimeoutSeconds:   deployUpTimeoutSeconds(stack),
		}
		command, commandErr := r.deployCommandForRender(workerID, baseCommand, renderRes, true, recreateVolumes, false)
		var result protocol.CommandResult
		var dispatchErr error
		if commandErr != nil {
			dispatchErr = commandErr
		} else {
			result, dispatchErr = r.dispatcher.Dispatch(dispatchCtx, workerID, command)
		}
		composeUpMs = result.ComposeUpMs
		failureReason = deployFailureReason(result, dispatchErr)
		output, runErr = extractDispatchResult(result, dispatchErr)
	} else if runErr == nil {
		forcePull, removeOrphans := resolveComposeRuntimeFlags(stack)
		dispatchCtx, cancelDispatch := withDeployTimeout(ctx, stack)
		defer cancelDispatch()
		baseCommand := protocol.DeployCommand{
			CommandID:          syncLog.Id,
			StackID:            stackID,
			CommitSHA:          "imported",
			Trigger:            trigger,
			ComposeFileB64:     b64,
			EnvFileB64:         envFileB64,
			ForcePull:          forcePull,
			RemoveOrphans:      removeOrphans,
			RegistryAuthB64:    registryAuthB64,
			InsecureRegistries: insecureRegistries,
			PullTimeoutSeconds: int(config.GetPullTimeout().Seconds()),
			UpTimeoutSeconds:   deployUpTimeoutSeconds(stack),
		}
		command, commandErr := r.deployCommandForRender(workerID, baseCommand, renderRes, false, false, false)
		var result protocol.CommandResult
		var dispatchErr error
		if commandErr != nil {
			dispatchErr = commandErr
		} else {
			result, dispatchErr = r.dispatcher.Dispatch(dispatchCtx, workerID, command)
		}
		composeUpMs = result.ComposeUpMs
		failureReason = deployFailureReason(result, dispatchErr)
		output, runErr = extractDispatchResult(result, dispatchErr)
	}

	duration := time.Since(start).Milliseconds()

	if runErr != nil {
		_ = pt.finish(constants.PhaseDispatch, constants.PhaseStatusError, runErr.Error())
		errOutput := buildErrorOutput(output, runErr)
		if err := r.updateSyncLog(syncLog.Id, "error", errOutput, duration); err != nil {
			_ = r.markDeployError(stack, err.Error())
			return err
		}
		if err := r.markDeployFailure(stack, failureReason, "error", errOutput, ""); err != nil {
			return err
		}
		return runErr
	}
	_ = pt.finish(constants.PhaseDispatch, constants.PhaseStatusSuccess, "")
	r.recordWorkerAckAndComposeUpPhases(pt, syncLog.Id, start, composeUpMs)

	_ = pt.start(constants.PhasePostCheck)
	check := r.postDeployCheck(ctx, workerID, stackID, workDir, composeBytes, op != nil)
	recordDeployHealth(op, check)
	output = output + "\n\n[post-check] " + check.Detail
	postCheckStatus := constants.PhaseStatusSuccess
	if check.Status == "error" || check.Status == "degraded" {
		postCheckStatus = constants.PhaseStatusError
	}
	_ = pt.finish(constants.PhasePostCheck, postCheckStatus, check.Detail)

	// Update the stack's raw-file checksum after a successful deploy.
	stack.Set("checksum", newChecksum)
	stack.Set("last_synced_at", time.Now().UTC().Format(time.RFC3339))
	stack.Set("status", check.Status)
	stack.Set("deployed_version", renderRes.Version)
	stack.Set("deployed_commit", "imported")
	stack.Set("deployed_checksum", newChecksum)
	stack.Set("deployed_at", time.Now().UTC().Format(time.RFC3339))
	persistProjectIdentity(stack, renderRes)
	r.clearLastError(stack)
	if err := r.saveRecord(stack, "stacks", "complete local reconcile"); err != nil {
		_ = r.updateSyncLog(syncLog.Id, "error", "local deploy succeeded but failed to persist stack success: "+err.Error(), duration)
		return err
	}
	logStatus := "success"
	if check.Status != "active" {
		logStatus = check.Status
	}
	if err := r.updateSyncLog(syncLog.Id, logStatus, output, duration); err != nil {
		_ = r.markDeployError(stack, err.Error())
		return err
	}
	// reconcileLocalStack has no notifier calls (local stacks aren't wired
	// to the notify pipeline yet) — record the phase as skipped so the
	// timeline's 8-phase shape stays consistent across every flow.
	_ = pt.recordSkipped(constants.PhaseNotify, "n/a: local stack sync has no notifications")

	return nil
}

func sha256bytes(data []byte) []byte {
	h := sha256.New()
	h.Write(data)
	return h.Sum(nil)
}

// inspectStack asks the worker which revisions the stack's containers are
// running. A zero result means the worker could not report the revision.
func (r *Reconciler) inspectStack(ctx context.Context, workerID, stackID string) protocol.InspectResult {
	result, err := r.dispatcher.Dispatch(ctx, workerID, protocol.InspectCommand{
		CommandID: "inspect-" + stackID + "-" + fmt.Sprint(time.Now().UnixNano()),
		StackID:   stackID,
	})
	if err != nil {
		log.Printf("[reconciler] failed to dispatch inspect command for stack %s: %v", stackID, err)
		return protocol.InspectResult{}
	}
	if result.Error != "" {
		log.Printf("[reconciler] inspect command returned error for stack %s: %s", stackID, result.Error)
		return protocol.InspectResult{}
	}

	var inspectRes protocol.InspectResult
	if err := json.Unmarshal([]byte(result.Output), &inspectRes); err != nil {
		log.Printf("[reconciler] failed to unmarshal inspect result for stack %s: %v", stackID, err)
		return protocol.InspectResult{}
	}

	return inspectRes
}

// inspectStackCommit reports one container's commit label, which is all the
// cron fast path below needs: it is a best-effort skip hint backed by the
// renderer's checksum gate, not a decision about what the host is running. A
// caller that acts on the revision itself wants inspectStack and the agreement
// check in deploy_timeout.go.
func (r *Reconciler) inspectStackCommit(ctx context.Context, workerID, stackID string) string {
	return r.inspectStack(ctx, workerID, stackID).CommitSHA
}

func (r *Reconciler) reposWorkspace() string {
	return config.GetReposWorkspace()
}

func (r *Reconciler) resolveGitAuth(ctx context.Context, repoID string) (transport.AuthMethod, error) {
	cred, err := r.loadCredential(ctx, repoID)
	if err != nil {
		return nil, err
	}
	return gitpkg.ResolveTransportAuth(*cred)
}

func (r *Reconciler) loadCredential(ctx context.Context, repoID string) (*gitpkg.Credential, error) {
	return gitpkg.LoadRepositoryCredential(ctx, r.app, repoID)
}

// gitFetchAttemptTimeout bounds a single clone/fetch attempt. It is deliberately
// shorter than the overall reconcile deadline so that a stalled TCP/TLS
// connection to the remote (which go-git only notices between protocol
// checkpoints, not mid-read) burns one attempt's budget instead of the whole
// parent context - otherwise a single hang exhausts the shared deadline and
// the remaining "retries" die instantly on ctx.Done() without ever touching
// the network again.
const gitFetchAttemptTimeout = 90 * time.Second

// renderPhaseTimeout bounds the compose-deploy phase (env/secrets load,
// lint, docker compose config) with its own clock, independent of the
// shared reconcile deadline — see the "--- compose deploy ---" comment in
// ReconcileStack for why.
const renderPhaseTimeout = 3 * time.Minute

// freshTimeout returns a context with its own deadline d from now, detached
// from parent's already-ticking deadline (so a parent that's starved its
// budget on an earlier phase doesn't hand this phase an instantly-expired
// context) — but it still stops immediately if parent is cancelled for a
// real reason rather than merely timing out, e.g. app shutdown cancelling
// the scheduler's rootCtx (see OnTerminate in cmd/serve.go, which cancels
// in-flight reconciles before the DB connection is torn down). Only
// context.Canceled propagates; context.DeadlineExceeded on parent does not.
func freshTimeout(parent context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), d)
	stop := context.AfterFunc(parent, func() {
		if parent.Err() == context.Canceled {
			cancel()
		}
	})
	return ctx, func() { stop(); cancel() }
}

func (r *Reconciler) cloneOrFetchWithRetry(ctx context.Context, repoID, gitURL, branch string, auth transport.AuthMethod, workspace string) (_ *gogit.Repository, err error) {
	const maxAttempts = 3

	// Count every give-up for wireops_repository_fetch_failures_total, except
	// when the caller cancelled (server shutdown): that is not the remote
	// failing.
	defer func() {
		if err != nil && !errors.Is(ctx.Err(), context.Canceled) {
			statemetrics.RecordFetchFailure(repoID)
		}
	}()

	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		attemptCtx, cancel := context.WithTimeout(ctx, gitFetchAttemptTimeout)
		repo, err := gitpkg.CloneOrFetchContext(attemptCtx, repoID, gitURL, branch, auth, workspace)
		cancel()
		if err == nil {
			if attempt > 1 {
				log.Printf("[reconciler] git operation recovered for repo %s on attempt %d", repoID, attempt)
			}
			return repo, nil
		}
		lastErr = err
		if attempt == maxAttempts || !isTransientGitError(err) {
			break
		}

		// Retry on a fresh connection rather than whatever the failed attempt
		// left in the pool. This cannot close an HTTP/2 connection that still
		// has the cancelled request's stream reset pending — that one is not
		// idle; the transport's ping health check (internal/git/httpclient.go)
		// is what closes a connection that went silent.
		gitpkg.CloseIdleHTTPConnections()

		delay := time.Duration(attempt*attempt) * time.Second
		log.Printf("[reconciler] transient git operation failure for repo %s on attempt %d/%d: %v; retrying in %s", repoID, attempt, maxAttempts, err, delay)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(delay):
		}
	}

	return nil, lastErr
}

func isTransientGitError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}

	msg := strings.ToLower(err.Error())
	transientMarkers := []string{
		"connection reset",
		"connection timed out",
		"context deadline exceeded",
		"deadline exceeded",
		"handshake failed",
		"i/o timeout",
		"network is unreachable",
		"no route to host",
		"temporary",
		"timeout",
		"timed out",
		"unexpected packet",
		"eof",
	}
	for _, marker := range transientMarkers {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}

func (r *Reconciler) loadEnvVars(ctx context.Context, stackID string) ([]string, error) {
	return envvars.LoadStack(ctx, r.app, r.secretsRegistry, stackID)
}

// upsertStackConfigTracking refreshes the stack_config_files rows for
// stackID from a render result. It's UI/drift tracking only, so a failure
// here is logged, not surfaced as a deploy error.
func (r *Reconciler) upsertStackConfigTracking(stackID string, files []configfiles.TrackedFile) {
	if err := configfiles.UpsertStackConfigFiles(r.app, stackID, files); err != nil {
		log.Printf("[reconciler] warning: failed to update stack_config_files tracking for %s: %v", stackID, err)
	}
}

// LoadRenderOverrides reads any persisted render-time overrides for the stack.
// Overrides stay in effect across every deploy (sync, rollback, force-redeploy)
// until explicitly cleared via DELETE /stacks/{id}/render-overrides. It's a plain
// function of the record (no reconciler state needed) so routes can reuse it too,
// instead of re-implementing the same UnmarshalJSONField call inline.
func LoadRenderOverrides(stack *core.Record) map[string]ServiceOverride {
	var overrides map[string]ServiceOverride
	_ = stack.UnmarshalJSONField("render_overrides", &overrides)
	return overrides
}

// clearStaleRenderOverrides drops a persisted render_overrides value that no longer
// applies (e.g. it targets a service renamed/removed by an unrelated Git commit).
// Used only on unattended reconcile paths so a stale override self-heals back to
// pure Git state instead of failing every sync indefinitely.
func (r *Reconciler) clearStaleRenderOverrides(stack *core.Record, stackID, cause string) {
	stack.Set("render_overrides", nil)
	if err := r.app.Save(stack); err != nil {
		log.Printf("[reconciler] failed to auto-clear stale render overrides for stack %s: %v", stackID, err)
		return
	}
	log.Printf("[reconciler] auto-cleared stale render overrides for stack %s: %s", stackID, cause)
	audit.RecordSystem(r.app, "stack.render_overrides.auto_cleared", "stack", stackID, audit.StatusSuccess, "")
}

// loadSopsEnv looks for a secrets.yaml/secrets.yml next to the stack's
// wireops.yaml (workDir) and, if found, decrypts it with the repository's
// age key. Returns (nil, nil) when no secrets file is present — the common
// case, and a no-op for stacks not using SOPS. repo may be nil (e.g. local
// stacks, which have no repository record and no wireops.yaml) — SOPS is a
// GitOps-only feature, so that also returns (nil, nil).
func (r *Reconciler) loadSopsEnv(ctx context.Context, repo *core.Record, workDir string) (map[string]string, error) {
	if repo == nil {
		return nil, nil
	}
	// containmentRootFor (renderer.go) is the same "root workDir must resolve
	// inside" helper lintCompose already uses a few lines up the call chain
	// (ReconcileStack passes its result there too): real reconciles always
	// have workDir nested under the repo checkout, so this resolves to the
	// checkout root and secrets.ReadSecretsFile enforces containment against
	// it. Callers that pass an unrelated workDir (tests; local-import stacks
	// have no repo checkout at all) fall back to workDir as its own root —
	// no narrower boundary to enforce there, matching pre-existing behavior.
	root := containmentRootFor(repo, workDir)

	path, content, err := secrets.ReadSecretsFile(root, workDir)
	if err != nil {
		return nil, err
	}
	if path == "" {
		return nil, nil
	}

	encryptedKey := repo.GetString("sops_age_key")
	if encryptedKey == "" {
		return nil, fmt.Errorf("found %q but repository %q has no SOPS age key configured", filepath.Base(path), repo.GetString("name"))
	}

	secretKey := crypto.NormalizeSecretKey(os.Getenv("SECRET_KEY"))
	ageKey, err := crypto.Decrypt(encryptedKey, secretKey)
	if err != nil {
		return nil, fmt.Errorf("failed to decrypt repository SOPS age key: %w", err)
	}

	return secrets.DecryptSecretsFile(ctx, content, string(ageKey))
}

// overlaySopsEnv merges SOPS-decrypted values on top of envVars ("KEY=VALUE"
// list from global/stack env vars), with SOPS values taking precedence on
// key collisions. Returns envVars unchanged when overlay is empty.
func overlaySopsEnv(envVars []string, overlay map[string]string) []string {
	if len(overlay) == 0 {
		return envVars
	}

	values := make(map[string]string, len(envVars)+len(overlay))
	for _, kv := range envVars {
		if idx := strings.Index(kv, "="); idx >= 0 {
			values[kv[:idx]] = kv[idx+1:]
		}
	}
	for k, v := range overlay {
		values[k] = v
	}

	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	merged := make([]string, 0, len(keys))
	for _, k := range keys {
		merged = append(merged, k+"="+values[k])
	}
	return merged
}

// buildEnvFileB64 renders envVars as a .env file using the canonical
// serializeEnvContent serializer (same quoting and validation as WriteEnvFile)
// and returns the base64-encoded result. If envVars is empty, returns ("", nil)
// which signals the worker to remove the .env file.
func buildEnvFileB64(envVars []string) (string, error) {
	if len(envVars) == 0 {
		return "", nil
	}
	content, err := serializeEnvContent(envVars)
	if err != nil {
		return "", fmt.Errorf("buildEnvFileB64: %w", err)
	}
	return base64.StdEncoding.EncodeToString([]byte(content)), nil
}

func (r *Reconciler) createSyncLog(stackID, trigger, commitSHA, commitMsg string) (*core.Record, error) {
	collection, err := r.app.FindCollectionByNameOrId("sync_logs")
	if err != nil {
		return nil, fmt.Errorf("create sync log stack=%s trigger=%s: %w", stackID, trigger, err)
	}
	record := core.NewRecord(collection)
	record.Set("stack", stackID)
	record.Set("trigger", trigger)
	record.Set("status", "running")
	record.Set("commit_sha", commitSHA)
	record.Set("commit_message", commitMsg)
	if err := r.app.Save(record); err != nil {
		return nil, fmt.Errorf("create sync log stack=%s trigger=%s status=running: %w", stackID, trigger, err)
	}
	if entry, ok := r.activeReconciles.Load(stackID); ok {
		active := entry.(*activeReconcile)
		id := record.Id
		if active.syncLogID.CompareAndSwap(nil, &id) && active.operation != nil {
			active.operation.Set("sync_log", id)
			if err := r.app.Save(active.operation); err != nil {
				log.Printf("[deploy operations] persist sync log link for %s: %v", active.operation.Id, err)
			}
		}
	}

	return record, nil
}

// truncateOutput caps output at constants.MaxOutputLength, keeping a prefix
// and suffix around a marker rather than just cutting the tail — the start of
// a compose/job run and its final error are both more useful than whatever
// happens to be in the middle. Shared by updateSyncLog and markStackError so
// every write into a sync_logs.output/job_runs.output/stacks.last_error_message
// TextField (all capped at the same Max, see pb_migrations) stays under the
// limit instead of failing PocketBase validation silently.
func truncateOutput(output string) string {
	const maxOutputLength = constants.MaxOutputLength
	if len(output) <= maxOutputLength {
		return output
	}
	marker := "\n\n... [OUTPUT TRUNCATED FOR SIZE] ...\n\n"
	prefixLen := (maxOutputLength - len(marker)) / 2
	suffixLen := maxOutputLength - len(marker) - prefixLen
	return output[:prefixLen] + marker + output[len(output)-suffixLen:]
}

func (r *Reconciler) updateSyncLog(id, status, output string, durationMs int64) error {
	record, err := r.app.FindRecordById("sync_logs", id)
	if err != nil {
		return fmt.Errorf("update sync log id=%s status=%s: %w", id, status, err)
	}
	record.Set("status", status)
	record.Set("output", truncateOutput(output))
	record.Set("duration_ms", durationMs)
	if err := r.app.Save(record); err != nil {
		return fmt.Errorf("update sync log id=%s status=%s: %w", id, status, err)
	}
	return nil
}

// updateSyncLogCommit repoints an existing sync_logs row at another commit.
// Only the wait-for-jobs path needs it: its row is created before the wait
// and reused afterwards, by which time a concurrent fetch may have advanced
// the repository.
func (r *Reconciler) updateSyncLogCommit(id, commitSHA string) error {
	record, err := r.app.FindRecordById("sync_logs", id)
	if err != nil {
		return fmt.Errorf("update sync log commit id=%s: %w", id, err)
	}
	record.Set("commit_sha", commitSHA)
	if err := r.app.Save(record); err != nil {
		return fmt.Errorf("update sync log commit id=%s: %w", id, err)
	}
	return nil
}

func (r *Reconciler) logNoopSync(ctx context.Context, stack *core.Record, stackID, trigger, commitSHA, commitMsg, output string) error {
	syncLog, err := r.createSyncLog(stackID, trigger, commitSHA, commitMsg)
	if err != nil {
		return fmt.Errorf("failed to create no-op sync log: %w", err)
	}
	if r.notifier != nil {
		r.notifier.Dispatch(ctx, notify.Payload{
			Event:     notify.SyncStarted,
			StackID:   stackID,
			StackName: stack.GetString("name"),
			SyncLogID: syncLog.Id,
			Trigger:   trigger,
			CommitSHA: commitSHA,
		})
	}
	if err := r.updateSyncLog(syncLog.Id, "noop", output, 0); err != nil {
		return err
	}
	if r.notifier != nil {
		r.notifier.Dispatch(ctx, notify.Payload{
			Event:     notify.SyncDone,
			StackID:   stackID,
			StackName: stack.GetString("name"),
			SyncLogID: syncLog.Id,
			Trigger:   trigger,
			CommitSHA: commitSHA,
		})
	}
	return nil
}

// logNoopSyncWithPhases behaves like logNoopSync but also backfills the
// git_fetch/render/policy_check phases that already ran before the noop
// decision was made, so a noop deploy's timeline is complete instead of
// empty. If reused is non-nil (waitForRunningJobs already created a sync log
// for this attempt while waiting on jobs), that row is reused instead of
// creating a second one.
func (r *Reconciler) logNoopSyncWithPhases(
	ctx context.Context, stack *core.Record, stackID, trigger, commitSHA, commitMsg, output string,
	reused *core.Record,
	gitFetchStart time.Time, gitFetchDuration int64,
	lintRes lintResult,
	renderStart time.Time, renderDuration int64,
) error {
	syncLog := reused
	if syncLog == nil {
		rec, err := r.createSyncLog(stackID, trigger, commitSHA, commitMsg)
		if err != nil {
			return fmt.Errorf("failed to create no-op sync log: %w", err)
		}
		syncLog = rec
	}

	pt := newPhaseTracker(r.app, syncLog.Id)
	_ = pt.recordCompleted(constants.PhaseGitFetch, constants.PhaseStatusSuccess, gitFetchStart, gitFetchDuration, "")
	recordLintPhase(pt, lintRes)
	if reused == nil {
		_ = pt.recordSkipped(constants.PhasePolicyCheck, "no wait needed")
	}
	_ = pt.recordCompleted(constants.PhaseRender, constants.PhaseStatusSkipped, renderStart, renderDuration, "compose unchanged, deploy skipped")

	if reused == nil && r.notifier != nil {
		r.notifier.Dispatch(ctx, notify.Payload{
			Event:     notify.SyncStarted,
			StackID:   stackID,
			StackName: stack.GetString("name"),
			SyncLogID: syncLog.Id,
			Trigger:   trigger,
			CommitSHA: commitSHA,
		})
	}
	if err := r.updateSyncLog(syncLog.Id, "noop", output, 0); err != nil {
		return err
	}
	if r.notifier != nil {
		r.notifier.Dispatch(ctx, notify.Payload{
			Event:     notify.SyncDone,
			StackID:   stackID,
			StackName: stack.GetString("name"),
			SyncLogID: syncLog.Id,
			Trigger:   trigger,
			CommitSHA: commitSHA,
		})
	}
	return nil
}

func (r *Reconciler) saveRecord(rec *core.Record, collection, op string) error {
	if err := r.app.Save(rec); err != nil {
		return fmt.Errorf("%s persistence failed collection=%s record=%s status=%s: %w", op, collection, rec.Id, rec.GetString("status"), err)
	}
	return nil
}

func (r *Reconciler) saveRecordStatus(rec *core.Record, collection, status, op string) error {
	rec.Set("status", status)
	return r.saveRecord(rec, collection, op)
}

// effectivePrevStatus returns the status a reconcile's skip paths should
// restore on early return. "pending" is overloaded: it's both the initial
// state of a never-synced stack and the marker set while a reconcile is
// queued for replay (offline worker). If a stack was previously deployed
// (last_synced_at set) and its current status is still "pending", that
// value is the leftover queue marker, not a real prior state — restoring it
// verbatim would freeze the UI on "queued" forever even after a successful
// no-op skip. In that case fall back to "active".
func effectivePrevStatus(stack *core.Record) string {
	status := stack.GetString("status")
	if status == "pending" && stack.GetString("last_synced_at") != "" {
		return "active"
	}
	return status
}

// restoreStatusAfterSkip saves the status a reconcile restores when it finds
// nothing to deploy. That is prevStatus, except for a stack that is in
// "error" only because a server restart interrupted its last reconcile
// (markStackInterrupted): once the revision it would deploy is the one it last
// deployed successfully, nothing is wrong with it, so it returns to "active"
// and the interruption is cleared. Restoring "error" there would keep it in
// error until its compose next changed, since every later tick skips too.
//
// The checksum test matters because the renderer stores a new revision's
// checksum before the deploy is dispatched: a restart mid-deploy leaves a
// revision that renders as "unchanged" but never reached the worker, and
// that stack stays in "error". Genuine errors are always restored as they are.
//
// Only the skips that have reached the worker call this; the offline-worker
// skip keeps the error until the worker is back and can be checked.
func (r *Reconciler) restoreStatusAfterSkip(stack *core.Record, prevStatus, op string) error {
	status := prevStatus
	if prevStatus == "error" && interruptedWithRevisionDeployed(stack) {
		log.Printf("[reconciler] stack %s: last reconcile was interrupted by a server restart and its revision is deployed, returning to active", stack.Id)
		status = "active"
		r.clearLastError(stack)
	}
	return r.saveRecordStatus(stack, "stacks", status, op)
}

// interruptedWithRevisionDeployed reports whether stack's last error is a
// boot interruption and its current revision is the one last deployed
// successfully.
func interruptedWithRevisionDeployed(stack *core.Record) bool {
	if stack.GetString("last_error_reason") != reasonInterrupted {
		return false
	}
	deployed := stack.GetString("deployed_checksum")
	return deployed != "" && deployed == stack.GetString("checksum")
}

// shouldMarkPendingOnQueue reports whether a stack's status should be
// overwritten to "pending" when its reconcile is queued for replay because
// the worker is offline. "error" is left untouched: it's already meaningful,
// and clobbering it with "pending" would let effectivePrevStatus mistake the
// stack for healthy (since it was previously synced) once the worker
// reconnects and the queued reconcile replays into a no-op skip.
func shouldMarkPendingOnQueue(stack *core.Record) bool {
	return stack.GetString("status") != "error"
}

func (r *Reconciler) markError(rec *core.Record, collection string) error {
	return r.markErrorWithStatus(rec, collection, "error")
}

// markErrorWithStatus is markError for a failure that leaves the record in a
// state other than "error" — a timeout whose containers did come up at the
// new revision ends on the post-check's own verdict (see
// convergeAfterTimeout), because "error" would describe a host that is in
// fact running the change.
func (r *Reconciler) markErrorWithStatus(rec *core.Record, collection, status string) error {
	rec.Set("status", status)
	if err := r.saveRecord(rec, collection, "mark error"); err != nil {
		log.Printf("[reconciler] failed to mark error collection=%s record=%s: %v", collection, rec.Id, err)
		return err
	}
	log.Printf("[reconciler] %s/%s status=%s", collection, rec.Id, status)
	return nil
}

// markStackError is markError for the "stacks" collection plus a denormalized
// last_error_category/reason/message/at/commit on the stack record, so the UI
// can show a sync-status card without joining sync_logs/sync_log_phases.
// category is either "sync" (everything before a compose command is dispatched
// to a worker: git fetch, render, secrets/env resolve, policy check) or
// "deploy" (dispatch, worker ack, compose up, post-check) — the two failure
// classes the user wants told apart on the stack page. It leaves the reason
// empty; see markStackFailure for the callers that know one.
func (r *Reconciler) markStackError(stack *core.Record, category, errMsg string, attemptedCommit ...string) error {
	return r.markStackFailure(stack, category, "", "error", errMsg, attemptedCommit...)
}

// markStackFailure is markStackError with the two things a timeout needs to
// record that "a deploy error" alone cannot express: a reason, and a status
// other than "error".
//
// reason goes to last_error_reason (migration 78) and is "" wherever the
// server cannot tell — most failures. status is what the stack is left at;
// every caller but the timeout path passes "error".
func (r *Reconciler) markStackFailure(stack *core.Record, category, reason, status, errMsg string, attemptedCommit ...string) error {
	stack.Set("last_error_category", category)
	stack.Set("last_error_reason", reason)
	stack.Set("last_error_message", truncateOutput(errMsg))
	stack.Set("last_error_at", time.Now().UTC().Format(time.RFC3339))
	commit := ""
	if len(attemptedCommit) > 0 {
		commit = attemptedCommit[0]
	}
	stack.Set("last_error_commit", commit)
	return r.markErrorWithStatus(stack, "stacks", status)
}

func (r *Reconciler) markSyncError(stack *core.Record, errMsg string, attemptedCommit ...string) error {
	return r.markStackError(stack, "sync", errMsg, attemptedCommit...)
}

func (r *Reconciler) markDeployError(stack *core.Record, errMsg string, attemptedCommit ...string) error {
	return r.markStackError(stack, "deploy", errMsg, attemptedCommit...)
}

// markDeployFailure records a deploy failure whose reason the server does
// know, leaving the stack at status. Used by the timeout path, where the
// reason is "timeout" and the status comes from what the containers turned
// out to be doing.
func (r *Reconciler) markDeployFailure(stack *core.Record, reason, status, errMsg, attemptedCommit string) error {
	return r.markStackFailure(stack, "deploy", reason, status, errMsg, attemptedCommit)
}

// clearLastError resets the denormalized last_error_* fields once a
// reconcile makes it through to a successful deploy.
func (r *Reconciler) clearLastError(stack *core.Record) {
	stack.Set("last_error_category", "")
	stack.Set("last_error_reason", "")
	stack.Set("last_error_message", "")
	stack.Set("last_error_at", "")
	stack.Set("last_error_commit", "")
}

// markSecretError behaves like markSyncError but additionally flags the stack as
// failing on secret fetch/decrypt (vault/infisical backend, env var secret
// resolve, or SOPS decrypt). Cron will not retry a stack flagged this way —
// the secret failure won't resolve itself on its own, so re-attempting every
// tick just repeats the same decrypt/fetch failure until a human fixes the
// underlying secret and manually triggers a sync (which clears the flag).
func (r *Reconciler) markSecretError(stack *core.Record, errMsg string, attemptedCommit ...string) error {
	stack.Set("secret_error", true)
	return r.markSyncError(stack, errMsg, attemptedCommit...)
}

// clearSecretError resets the secret_error flag once the stack has made it
// past all secret fetch/decrypt steps successfully, re-enabling cron retries.
func (r *Reconciler) clearSecretError(rec *core.Record, collection string) {
	if !rec.GetBool("secret_error") {
		return
	}
	rec.Set("secret_error", false)
	if err := r.saveRecord(rec, collection, "clear secret error"); err != nil {
		log.Printf("[reconciler] failed to clear secret_error collection=%s record=%s: %v", collection, rec.Id, err)
	}
}

// logFailure creates a sync log entry for early failures (before the normal sync log is created).
func (r *Reconciler) logFailure(stackID, trigger, commitSHA, errMsg string) error {
	log.Printf("[reconciler] stack %s failure: %s", stackID, errMsg)
	syncLog, err := r.createSyncLog(stackID, trigger, commitSHA, "")
	if err != nil {
		log.Printf("[reconciler] failed to create failure sync log: %v", err)
		return err
	}
	if err := r.updateSyncLog(syncLog.Id, "error", errMsg, 0); err != nil {
		log.Printf("[reconciler] failed to persist failure sync log stack=%s trigger=%s: %v", stackID, trigger, err)
		return err
	}
	return nil
}

// completedPhase describes a pipeline phase that already finished
// successfully before a later phase failed, so logFailureWithPhase can
// backfill it instead of leaving it looking un-run in the deploy timeline.
type completedPhase struct {
	phase    string
	start    time.Time
	duration int64
	detail   string
}

// logFailureWithPhase behaves like logFailure but also records which
// pipeline phase the failure occurred in (git_fetch or render, for the
// failures that happen before the normal deploy sync log exists), so the
// deploy timeline has a concrete failing step for pre-dispatch failures too.
// priorPhases backfills phases that already succeeded before this one failed
// (e.g. git_fetch, when the failure happens later in render/secrets_fetch) —
// without it those phases would render as never-started instead of done.
func (r *Reconciler) logFailureWithPhase(stackID, trigger, commitSHA, errMsg, phase string, phaseStart time.Time, priorPhases ...completedPhase) error {
	return r.logFailureWithPhaseAnd(stackID, trigger, commitSHA, errMsg, phase, phaseStart, func(pt *phaseTracker) {
		for _, p := range priorPhases {
			if perr := pt.recordCompleted(p.phase, constants.PhaseStatusSuccess, p.start, p.duration, p.detail); perr != nil {
				log.Printf("[reconciler] failed to record prior phase %s for stack %s: %v", p.phase, stackID, perr)
			}
		}
	})
}

// logFailureWithPhaseAnd is logFailureWithPhase with a hook for phases that
// already finished before the failure.
//
// Without it, a failure creates a sync log carrying only the failing phase, so
// everything that succeeded first vanishes from the deploy timeline — the
// reader cannot tell whether the lint ran and what it said, only that the
// render blew up afterwards.
func (r *Reconciler) logFailureWithPhaseAnd(stackID, trigger, commitSHA, errMsg, phase string, phaseStart time.Time, backfill func(*phaseTracker)) error {
	log.Printf("[reconciler] stack %s failure: %s", stackID, errMsg)
	syncLog, err := r.createSyncLog(stackID, trigger, commitSHA, "")
	if err != nil {
		log.Printf("[reconciler] failed to create failure sync log: %v", err)
		return err
	}
	pt := newPhaseTracker(r.app, syncLog.Id)
	if backfill != nil {
		backfill(pt)
	}
	if perr := pt.recordCompleted(phase, "error", phaseStart, time.Since(phaseStart).Milliseconds(), errMsg); perr != nil {
		log.Printf("[reconciler] failed to record failing phase %s for stack %s: %v", phase, stackID, perr)
	}
	if err := r.updateSyncLog(syncLog.Id, "error", errMsg, 0); err != nil {
		log.Printf("[reconciler] failed to persist failure sync log stack=%s trigger=%s: %v", stackID, trigger, err)
		return err
	}
	return nil
}

// checkSecretBackends is a fast pre-flight gate: it rejects the deploy
// immediately if any of the stack's secret env vars reference a
// vault/infisical backend that is currently disabled or unconfigured,
// before any git fetch/render work happens. Tagged as PhasePolicyCheck —
// otherwise unused in most of these flows — so it shows up as a clean
// "Policy Check" failure in the deploy timeline instead of a deep,
// confusing PhaseRender error from env var resolution.
func (r *Reconciler) checkSecretBackends(stackID, trigger, commitSHA string, stack *core.Record) error {
	if err := envvars.CheckStackSecretBackends(r.app, stackID); err != nil {
		errMsg := fmt.Sprintf("cannot deploy: %v", err)
		_ = r.logFailureWithPhase(stackID, trigger, commitSHA, errMsg, constants.PhasePolicyCheck, time.Now())
		r.markSecretError(stack, errMsg, commitSHA)
		return fmt.Errorf("%s", errMsg)
	}
	return nil
}

// recordWorkerAckAndComposeUpPhases backfills the worker_ack and compose_up
// phases for a deploy/redeploy command once it has completed successfully.
// worker_ack duration is reconstructed from worker_commands.acked_at (set by
// internal/worker.LogCommandAck when the worker acknowledges receipt) minus
// dispatchStart, since Dispatch() itself only blocks until the final result
// and doesn't expose the intermediate ack to its caller. compose_up duration
// comes directly from the worker's own report (protocol.CommandResult.ComposeUpMs),
// populated by worker/executor around the actual `docker compose up` call.
// Either phase is recorded as skipped when the underlying data isn't
// available (older worker, ack raced with the result, non-durable dispatch).
func (r *Reconciler) recordWorkerAckAndComposeUpPhases(pt *phaseTracker, commandID string, dispatchStart time.Time, composeUpMs int64) {
	ackedAt := time.Time{}
	if commandID != "" {
		if records, err := r.app.FindAllRecords("worker_commands", dbx.HashExp{"command_id": commandID}); err == nil && len(records) > 0 {
			if t := records[0].GetDateTime("acked_at").Time(); !t.IsZero() {
				ackedAt = t
			}
		}
	}

	if ackedAt.IsZero() {
		_ = pt.recordSkipped(constants.PhaseWorkerAck, "ack timestamp not observed")
	} else {
		ackMs := ackedAt.Sub(dispatchStart).Milliseconds()
		if ackMs < 0 {
			ackMs = 0
		}
		_ = pt.recordCompleted(constants.PhaseWorkerAck, constants.PhaseStatusSuccess, dispatchStart, ackMs, "")
	}

	if composeUpMs <= 0 {
		_ = pt.recordSkipped(constants.PhaseComposeUp, "not reported by worker")
		return
	}
	composeUpStart := dispatchStart
	if !ackedAt.IsZero() {
		composeUpStart = ackedAt
	}
	_ = pt.recordCompleted(constants.PhaseComposeUp, constants.PhaseStatusSuccess, composeUpStart, composeUpMs, "")
}

func buildErrorOutput(output string, runErr error) string {
	var b strings.Builder
	if output != "" {
		b.WriteString(output)
		if output[len(output)-1] != '\n' {
			b.WriteByte('\n')
		}
	}
	if runErr != nil {
		fmt.Fprintf(&b, "\nerror: %v", runErr)
	}
	return b.String()
}

// last_error_reason values (pb_migrations/78_add_last_error_reason_to_stacks.go).
// They say *why* a deploy failed, where last_error_category says *where*: the
// first three are category "deploy"; "interrupted" (migration 80) is not a
// failure at all.
const (
	reasonTimeout  = "timeout"
	reasonDispatch = "dispatch"
	reasonCompose  = "compose"
	// reasonInterrupted is not a deploy failure: RecoverOrphanState sets it on
	// a stack whose reconcile a server restart cut short (category "sync").
	reasonInterrupted = "interrupted"
)

// deployFailureReason classifies a deploy dispatch for last_error_reason, so
// a caller can branch on a field instead of matching `signal: killed` out of
// a compose progress log. Returns "" when the dispatch did not fail.
func deployFailureReason(result protocol.CommandResult, dispatchErr error) string {
	switch {
	case dispatchTimedOut(result, dispatchErr):
		return reasonTimeout
	case dispatchErr != nil:
		// The command never completed through the worker: it went offline,
		// refused the command, or never answered.
		return reasonDispatch
	case result.Error != "":
		return reasonCompose
	default:
		return ""
	}
}

// dispatchTimedOut reports whether a failed deploy dispatch ran out of time
// rather than failing on its own terms. Two deadlines can fire: the worker's
// own per-step budget, which it reports as CommandResult.TimedOut
// (DeployCommand.Pull/UpTimeoutSeconds), and the server's dispatchCtx from
// withDeployTimeout, which surfaces as context.DeadlineExceeded. Either one
// means the containers were killed mid-`compose up`, not that compose
// rejected the change — and `docker compose up failed: signal: killed` is all
// the error text says, which an OOM kill produces too.
//
// result is only consulted when dispatchErr is nil, mirroring the precedence
// extractDispatchResult applies: a dispatch that failed outright (worker gone,
// command refused) carries a zero-value result, and a non-deadline dispatch
// error is not a timeout however that result reads.
func dispatchTimedOut(result protocol.CommandResult, dispatchErr error) bool {
	if dispatchErr != nil {
		return errors.Is(dispatchErr, context.DeadlineExceeded)
	}
	return result.TimedOut
}

// extractDispatchResult unpacks a dispatcher response into (output, error).
// dispatchErr takes precedence over a non-empty result.Error field.
func extractDispatchResult(result protocol.CommandResult, dispatchErr error) (string, error) {
	var runErr error
	if result.Error != "" {
		runErr = fmt.Errorf("%s", result.Error)
	}
	if dispatchErr != nil {
		runErr = dispatchErr
	}
	return result.Output, runErr
}

// readRenderedCompose reads the rendered compose file at path. On failure it logs
// the error, marks the stack as error, and returns a non-nil error.
func (r *Reconciler) readRenderedCompose(stack *core.Record, stackID, trigger, sha, path string) ([]byte, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		errMsg := fmt.Sprintf("failed to read rendered compose file: %v", err)
		r.logFailure(stackID, trigger, sha, errMsg)
		r.markSyncError(stack, errMsg, sha)
		return nil, fmt.Errorf("%s", errMsg)
	}
	return content, nil
}

// resolveComposeFile returns the validated compose filename for a stack, applying
// the default name, checking path safety, and verifying the file exists.
// On any failure it logs the error, marks the stack as error, and returns a non-nil error.
func (r *Reconciler) resolveComposeFile(stack *core.Record, workDir, stackID, trigger, sha string) (string, error) {
	composeFile := stack.GetString("compose_file")
	if composeFile == "" {
		composeFile = "docker-compose.yml"
	}
	if err := safepath.ValidateComposeFile(composeFile); err != nil {
		errMsg := fmt.Sprintf("invalid compose_file: %v", err)
		r.logFailure(stackID, trigger, sha, errMsg)
		r.markSyncError(stack, errMsg, sha)
		return "", fmt.Errorf("%s", errMsg)
	}
	if _, statErr := os.Stat(filepath.Join(workDir, composeFile)); os.IsNotExist(statErr) {
		errMsg := fmt.Sprintf("compose file not found: %s (workdir: %s)", composeFile, workDir)
		r.logFailure(stackID, trigger, sha, errMsg)
		r.markSyncError(stack, errMsg, sha)
		return "", fmt.Errorf("%s", errMsg)
	}
	return composeFile, nil
}

// TransferStack provisions the stack on targetWorkerID, then tears it down on the
// original worker, and updates the stack record to point to the new worker.
// Data (volumes, container state) is NOT preserved — this is by design for v1.
func (r *Reconciler) TransferStack(ctx context.Context, stackID, targetWorkerID string) error {
	mu := r.stackMutex(stackID)
	if !mu.TryLock() {
		log.Printf("[transfer] stack=%s skipped: already syncing", stackID)
		return fmt.Errorf("stack %s already syncing", stackID)
	}
	defer mu.Unlock()

	stack, err := r.app.FindRecordById("stacks", stackID)
	if err != nil {
		return fmt.Errorf("stack not found: %w", err)
	}

	// Transfers deploy the existing revision, so its deployed commit is the
	// exact attempted commit to retain if any transfer step fails.
	attemptedCommit := stack.GetString("deployed_commit")
	if err := r.checkSecretBackends(stackID, "transfer", attemptedCommit, stack); err != nil {
		return err
	}

	sourceWorkerID := stack.GetString("worker")
	if sourceWorkerID == "" {
		return fmt.Errorf("stack has no worker assigned")
	}
	if sourceWorkerID == targetWorkerID {
		return fmt.Errorf("target worker is the same as the current worker")
	}
	projectName, err := DeployedProjectName(stack)
	if err != nil {
		return err
	}
	if stack.GetString("compose_project_name") == "" {
		desiredName := compose.SanitizeProjectName(stack.GetString("name"))
		if projectName != desiredName {
			return fmt.Errorf("stack Compose identity must migrate from %q to %q before transfer; redeploy the stack first", projectName, desiredName)
		}
		stack.Set("compose_project_name", projectName)
		if err := r.saveRecord(stack, "stacks", "persist compose project identity before transfer"); err != nil {
			return err
		}
	}
	if err := r.renderer.ensureProjectNameUnique(stackID, targetWorkerID, projectName); err != nil {
		return fmt.Errorf("target worker project identity conflict: %w", err)
	}

	log.Printf("[transfer] START stack=%s source_worker=%s target_worker=%s", stackID, sourceWorkerID, targetWorkerID)

	// Read the current rendered compose file for both deploy and teardown.
	var composeContent []byte
	var composeFilePath string
	deployedVersion := stack.GetInt("deployed_version")
	if deployedVersion == 0 {
		return fmt.Errorf("stack has no deployed revision — sync the stack successfully before transferring")
	}
	composeFilePath = r.renderer.GetRevisionFilePath(stackID, deployedVersion)
	composeContent, err = os.ReadFile(composeFilePath)
	if err != nil {
		return fmt.Errorf("failed to read deployed compose revision v%d: %w", deployedVersion, err)
	}
	if len(composeContent) == 0 || composeFilePath == "" {
		return fmt.Errorf("stack has no deployed compose file — sync the stack successfully before transferring")
	}

	envVars, envErr := r.loadEnvVars(ctx, stackID)
	if envErr != nil {
		return fmt.Errorf("failed to load env vars: %w", envErr)
	}

	if repoID := stack.GetString("repository"); repoID != "" {
		repo, repoErr := r.app.FindRecordById("repositories", repoID)
		if repoErr != nil {
			return fmt.Errorf("failed to load repository for SOPS secrets: %w", repoErr)
		}
		workDir, workDirErr := r.stackWorkDir(stack, repoID)
		if workDirErr != nil {
			return fmt.Errorf("failed to resolve work dir for SOPS secrets: %w", workDirErr)
		}
		sopsValues, sopsErr := r.loadSopsEnv(ctx, repo, workDir)
		if sopsErr != nil {
			return fmt.Errorf("failed to decrypt SOPS secrets file: %w", sopsErr)
		}
		envVars = overlaySopsEnv(envVars, sopsValues)
	}

	transferRegistryAuthB64, transferInsecureRegistries, registryErr := r.resolveRegistryAuth(composeContent, envVars)
	if registryErr != nil {
		return fmt.Errorf("failed to resolve registry credentials for transfer: %w", registryErr)
	}
	composeB64 := base64.StdEncoding.EncodeToString(composeContent)

	envFileB64, b64Err := buildEnvFileB64(envVars)
	if b64Err != nil {
		return fmt.Errorf("failed to serialize env vars for transfer: %w", b64Err)
	}

	// Resolve worker hostnames and fingerprints for human-friendly sync log messages.
	sourceHostname := sourceWorkerID
	if a, err := r.app.FindRecordById("workers", sourceWorkerID); err != nil {
		return fmt.Errorf("failed to find source worker %s: %w", sourceWorkerID, err)
	} else {
		sourceHostname = a.GetString("hostname")
	}

	var targetHostname string
	if a, err := r.app.FindRecordById("workers", targetWorkerID); err != nil {
		return fmt.Errorf("failed to find target worker %s: %w", targetWorkerID, err)
	} else {
		targetHostname = a.GetString("hostname")
	}

	prevStatus := stack.GetString("status")

	// Mark stack as syncing during the transfer
	if err := r.saveRecordStatus(stack, "stacks", "syncing", "start transfer"); err != nil {
		return err
	}

	syncLog, err := r.createSyncLog(stackID, "transfer", attemptedCommit,
		fmt.Sprintf("%s → %s", sourceHostname, targetHostname))
	if err != nil {
		_ = r.markSyncError(stack, err.Error(), attemptedCommit)
		return err
	}

	syncLogID := syncLog.Id

	pt := newPhaseTracker(r.app, syncLog.Id)
	defer pt.finishCurrentAsError("transfer aborted")
	// A transfer reuses the stack's already-rendered compose file — there's
	// no git fetch, render, or wait_running_jobs step in this flow.
	_ = pt.recordSkipped(constants.PhaseGitFetch, "n/a: transfer reuses last rendered compose")
	_ = pt.recordSkipped(constants.PhaseLint, "n/a: transfer reuses last rendered compose")
	_ = pt.recordSkipped(constants.PhaseRender, "n/a: transfer reuses last rendered compose")
	_ = pt.recordSkipped(constants.PhasePolicyCheck, "n/a: transfer")
	_ = pt.start(constants.PhaseDispatch)

	r.notifier.Dispatch(ctx, notify.Payload{
		Event:     notify.SyncStarted,
		StackID:   stackID,
		StackName: stack.GetString("name"),
		SyncLogID: syncLogID,
		Trigger:   "transfer",
		CommitSHA: attemptedCommit,
	})

	start := time.Now()
	var outputBuf strings.Builder

	// --- Pre-flight 1: check if target agent already has a stack with this name ---
	stackName := stack.GetString("name")
	existingStacks, err := r.app.FindAllRecords("stacks", dbx.HashExp{"name": stackName, "worker": targetWorkerID})
	if err == nil && len(existingStacks) > 0 {
		errMsg := fmt.Sprintf("a stack named '%s' already exists on target agent %s", stackName, targetHostname)
		log.Printf("[transfer] validation error: %s", errMsg)
		outputBuf.WriteString("error: " + errMsg + "\n")

		if err := r.updateSyncLog(syncLog.Id, "error", outputBuf.String(), time.Since(start).Milliseconds()); err != nil {
			_ = r.markDeployError(stack, err.Error(), attemptedCommit)
			return err
		}
		r.notifier.Dispatch(ctx, notify.Payload{
			Event:      notify.SyncError,
			StackID:    stackID,
			StackName:  stackName,
			SyncLogID:  syncLogID,
			Trigger:    "transfer",
			DurationMs: time.Since(start).Milliseconds(),
			Error:      errMsg,
		})
		if err := r.saveRecordStatus(stack, "stacks", prevStatus, "restore status after transfer validation failure"); err != nil {
			return err
		}
		return fmt.Errorf("transfer failed: %s", errMsg)
	}

	// --- Pre-flight 2: probe agent B to detect existing containers ---
	// If containers (any state) already exist for this project on the target host,
	// we abort early to avoid conflicting volumes, networks, or port bindings.
	var probeErrMsg string
	probeID := fmt.Sprintf("probe-%s", stackID)
	log.Printf("[transfer] probe: dispatching to target_agent=%s stack=%s", targetWorkerID, stackID)
	probeResult, probeErr := r.dispatcher.Dispatch(ctx, targetWorkerID, protocol.ProbeCommand{
		CommandID:      probeID,
		StackID:        stackID,
		ComposeFileB64: composeB64,
		EnvFileB64:     envFileB64,
	})
	if probeErr == nil && probeResult.Error == "" && probeResult.Output != "" {
		var probe protocol.ProbeResult
		if jsonErr := json.Unmarshal([]byte(probeResult.Output), &probe); jsonErr == nil {
			log.Printf("[transfer] probe: target_agent=%s containers=%d services=%v", targetWorkerID, probe.ContainerCount, probe.Services)
			if probe.ContainerCount > 0 {
				probeErrMsg = fmt.Sprintf(
					"target agent %s already has %d container(s) for this stack (services: %s) — "+
						"remove them manually before transferring",
					targetHostname, probe.ContainerCount, strings.Join(probe.Services, ", "),
				)
			}
		}
	}
	if probeErr != nil {
		log.Printf("[transfer] probe error target_agent=%s (non-blocking): %v", targetWorkerID, probeErr)
	}

	if probeErrMsg != "" {
		log.Printf("[transfer] validation error: %s", probeErrMsg)
		outputBuf.WriteString("error: " + probeErrMsg + "\n")

		if err := r.updateSyncLog(syncLog.Id, "error", outputBuf.String(), time.Since(start).Milliseconds()); err != nil {
			_ = r.markDeployError(stack, err.Error(), attemptedCommit)
			return err
		}
		r.notifier.Dispatch(ctx, notify.Payload{
			Event:      notify.SyncError,
			StackID:    stackID,
			StackName:  stackName,
			SyncLogID:  syncLogID,
			Trigger:    "transfer",
			DurationMs: time.Since(start).Milliseconds(),
			Error:      probeErrMsg,
		})
		if err := r.saveRecordStatus(stack, "stacks", prevStatus, "restore status after transfer probe failure"); err != nil {
			return err
		}
		return fmt.Errorf("transfer failed: %s", probeErrMsg)
	}
	fmt.Fprintf(&outputBuf, "=== Step 1/2: Deploy on target agent (%s) ===\n", targetHostname)

	// --- Step 1: Deploy on target agent (agent B) ---
	cmdID := ""
	cmdID = syncLog.Id

	var deployOutput string
	var deployErr error
	var dispatchErr error

	log.Printf("[transfer] step 1/2: deploy dispatching to target_agent=%s (%s) stack=%s", targetWorkerID, targetHostname, stackID)
	transferForcePull, transferRemoveOrphans := resolveComposeRuntimeFlags(stack)
	transferDispatchCtx, cancelTransferDispatch := withDeployTimeout(ctx, stack)
	defer cancelTransferDispatch()
	deployDispatchStart := time.Now()
	deployResult, dErr := r.dispatcher.Dispatch(transferDispatchCtx, targetWorkerID, protocol.DeployCommand{
		CommandID:          cmdID,
		StackID:            stackID,
		CommitSHA:          attemptedCommit,
		Trigger:            "transfer",
		ComposeFileB64:     composeB64,
		EnvFileB64:         envFileB64,
		ForcePull:          transferForcePull,
		RemoveOrphans:      transferRemoveOrphans,
		RegistryAuthB64:    transferRegistryAuthB64,
		InsecureRegistries: transferInsecureRegistries,
		PullTimeoutSeconds: int(config.GetPullTimeout().Seconds()),
		UpTimeoutSeconds:   deployUpTimeoutSeconds(stack),
	})
	deployOutput = deployResult.Output
	dispatchErr = dErr
	if deployResult.Error != "" {
		deployErr = fmt.Errorf("%s", deployResult.Error)
	}

	if dispatchErr != nil || deployErr != nil {
		deployErrMsg := fmt.Sprintf("%v%v", dispatchErr, deployErr)
		log.Printf("[transfer] step 1/2: deploy error target_agent=%s elapsed=%dms: %s", targetWorkerID, time.Since(start).Milliseconds(), deployErrMsg)
		outputBuf.WriteString(deployOutput)
		fmt.Fprintf(&outputBuf, "\nerror: %s\n", deployErrMsg)
		fmt.Fprintf(&outputBuf, "\n=== Step 2/2: Cleanup on target agent (%s) ===\n", targetHostname)

		// Best-effort cleanup on agent B — remove any partial containers it may have started.
		if r.dispatcher != nil && r.dispatcher.IsConnected(targetWorkerID) {
			log.Printf("[transfer] step 2/2: cleanup dispatching to target_agent=%s stack=%s", targetWorkerID, stackID)
			cleanupResult, cleanupErr := r.dispatcher.Dispatch(ctx, targetWorkerID, protocol.TeardownCommand{
				CommandID:      fmt.Sprintf("teardown-cleanup-%s", stackID),
				StackID:        stackID,
				ComposeFileB64: composeB64,
				EnvFileB64:     envFileB64,
			})
			if cleanupErr != nil || cleanupResult.Error != "" {
				log.Printf("[transfer] step 2/2: cleanup error target_agent=%s: %v %s", targetWorkerID, cleanupErr, cleanupResult.Error)
				fmt.Fprintf(&outputBuf, "cleanup teardown failed: %v %s\n", cleanupErr, cleanupResult.Error)
			} else {
				log.Printf("[transfer] step 2/2: cleanup done target_agent=%s", targetWorkerID)
				outputBuf.WriteString(cleanupResult.Output)
				fmt.Fprintf(&outputBuf, "cleanup teardown succeeded.\n")
			}
		} else {
			log.Printf("[transfer] step 2/2: cleanup skipped — target agent offline")
			outputBuf.WriteString("target agent offline — skipping cleanup.\n")
		}

		if err := r.updateSyncLog(syncLog.Id, "error", outputBuf.String(), time.Since(start).Milliseconds()); err != nil {
			_ = r.markDeployError(stack, err.Error(), attemptedCommit)
			return err
		}
		r.notifier.Dispatch(ctx, notify.Payload{
			Event:      notify.SyncError,
			StackID:    stackID,
			StackName:  stack.GetString("name"),
			SyncLogID:  syncLogID,
			Trigger:    "transfer",
			DurationMs: time.Since(start).Milliseconds(),
			Error:      deployErrMsg,
		})
		if err := r.markDeployFailure(stack, deployFailureReason(deployResult, dispatchErr), "error", deployErrMsg, attemptedCommit); err != nil {
			return err
		}
		return fmt.Errorf("transfer failed: %s", deployErrMsg)
	}

	_ = pt.finish(constants.PhaseDispatch, constants.PhaseStatusSuccess, "")
	r.recordWorkerAckAndComposeUpPhases(pt, cmdID, deployDispatchStart, deployResult.ComposeUpMs)
	outputBuf.WriteString(deployOutput)
	fmt.Fprintf(&outputBuf, "deploy on %s: done.\n", targetHostname)
	log.Printf("[transfer] step 1/2: deploy done target_agent=%s elapsed=%dms", targetWorkerID, time.Since(start).Milliseconds())

	// --- Step 2: Teardown on source agent (agent A) ---
	fmt.Fprintf(&outputBuf, "\n=== Step 2/2: Teardown on source agent (%s) ===\n", sourceHostname)
	if sourceWorkerID != "" && r.dispatcher != nil && r.dispatcher.IsConnected(sourceWorkerID) {
		log.Printf("[transfer] step 2/2: teardown dispatching to source_agent=%s (%s) stack=%s", sourceWorkerID, sourceHostname, stackID)
		teardownResult, teardownErr := r.dispatcher.Dispatch(ctx, sourceWorkerID, protocol.TeardownCommand{
			CommandID:      fmt.Sprintf("teardown-transfer-%s", stackID),
			StackID:        stackID,
			ComposeFileB64: composeB64,
			EnvFileB64:     envFileB64,
		})
		outputBuf.WriteString(teardownResult.Output)
		if teardownErr != nil || teardownResult.Error != "" {
			log.Printf("[transfer] step 2/2: teardown error source_agent=%s: %v %s — containers may be orphaned", sourceWorkerID, teardownErr, teardownResult.Error)
			fmt.Fprintf(&outputBuf, "teardown failed: %v %s — containers may be orphaned.\n", teardownErr, teardownResult.Error)
		} else {
			log.Printf("[transfer] step 2/2: teardown done source_agent=%s", sourceWorkerID)
			fmt.Fprintf(&outputBuf, "teardown on %s: done.\n", sourceHostname)
		}
	} else {
		log.Printf("[transfer] step 2/2: teardown skipped — source agent offline")
		fmt.Fprintf(&outputBuf, "source agent offline — skipping teardown.\n")
	}

	duration := time.Since(start).Milliseconds()

	_ = pt.start(constants.PhasePostCheck)
	transferWorkDir, workDirErr := r.stackWorkDir(stack, stack.GetString("repository"))
	checkStatus := "active"
	checkDetail := "post-check skipped: could not resolve work dir for status query"
	if workDirErr == nil {
		check := r.postDeployCheck(ctx, targetWorkerID, stackID, transferWorkDir, composeContent, false)
		checkStatus = check.Status
		checkDetail = check.Detail
		postCheckStatus := constants.PhaseStatusSuccess
		if checkStatus == "error" || checkStatus == "degraded" {
			postCheckStatus = constants.PhaseStatusError
		}
		_ = pt.finish(constants.PhasePostCheck, postCheckStatus, checkDetail)
	} else {
		_ = pt.finish(constants.PhasePostCheck, constants.PhaseStatusSkipped, checkDetail)
	}
	fmt.Fprintf(&outputBuf, "\n[post-check] %s\n", checkDetail)

	// --- Step 3: Update stack record to point to the new agent ---
	stack.Set("worker", targetWorkerID)
	stack.Set("status", checkStatus)
	stack.Set("last_synced_at", time.Now().UTC().Format(time.RFC3339))
	r.clearLastError(stack)
	if err := r.saveRecord(stack, "stacks", "complete transfer"); err != nil {
		_ = r.updateSyncLog(syncLog.Id, "error", "transfer succeeded but failed to persist stack state: "+err.Error(), duration)
		return err
	}

	logStatus := "success"
	if checkStatus != "active" {
		logStatus = checkStatus
	}
	if err := r.updateSyncLog(syncLog.Id, logStatus, outputBuf.String(), duration); err != nil {
		_ = r.markDeployError(stack, err.Error(), attemptedCommit)
		return err
	}

	notifyEvent := notify.SyncDone
	notifyErr := ""
	if checkStatus == "error" {
		notifyEvent = notify.SyncError
		notifyErr = checkDetail
	}
	_ = pt.start(constants.PhaseNotify)
	r.notifier.Dispatch(ctx, notify.Payload{
		Event:      notifyEvent,
		StackID:    stackID,
		StackName:  stack.GetString("name"),
		SyncLogID:  syncLogID,
		Trigger:    "transfer",
		DurationMs: duration,
		Error:      notifyErr,
	})
	_ = pt.finish(constants.PhaseNotify, constants.PhaseStatusSuccess, "")

	log.Printf("[transfer] DONE stack=%s source_agent=%s target_agent=%s elapsed=%dms", stackID, sourceWorkerID, targetWorkerID, duration)
	return nil
}
