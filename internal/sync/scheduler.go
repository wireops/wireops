package sync

import (
	"context"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"

	"github.com/wireops/wireops/internal/config"
	"github.com/wireops/wireops/internal/contextutil"
	"github.com/wireops/wireops/internal/notify"
)

type Scheduler struct {
	mu              sync.Mutex
	jobs            map[string]context.CancelFunc // keyed by stack ID
	repoJobs        map[string]context.CancelFunc // keyed by repository ID
	reconciler      *Reconciler
	app             core.App
	pendingReplayMu sync.Mutex

	// rootCtx / rootCancel are used for a global graceful shutdown.
	// Shutdown() cancels rootCtx, causing all goroutines to stop.
	rootCtx    context.Context
	rootCancel context.CancelFunc

	// syncSemaphore bounds concurrent reconciles (cron ticks, manual syncs,
	// rollbacks, force-redeploys, transfers). fetchSemaphore is a separate
	// pool for the repo-level git fetch tickers, so a slow remote cannot eat
	// the capacity deploys run in. A reconcile that fetches inline
	// (ensureRepoFetched) deliberately does NOT take a fetch slot: it already
	// holds a sync slot, and nesting the two would invite deadlock.
	syncSemaphore  chan struct{}
	fetchSemaphore chan struct{}
}

func NewScheduler(app core.App, dispatcher WorkerDispatcher) *Scheduler {
	notifier := notify.New(app)
	rootCtx, rootCancel := context.WithCancel(context.Background())

	return &Scheduler{
		jobs:           make(map[string]context.CancelFunc),
		repoJobs:       make(map[string]context.CancelFunc),
		reconciler:     NewReconciler(app, notifier, dispatcher),
		app:            app,
		rootCtx:        rootCtx,
		rootCancel:     rootCancel,
		syncSemaphore:  make(chan struct{}, config.GetMaxConcurrentSyncs()),
		fetchSemaphore: make(chan struct{}, config.GetMaxConcurrentFetches()),
	}
}

// Shutdown cancels the root context, signalling all background goroutines to stop.
// Should be called when the application is terminating.
func (s *Scheduler) Shutdown() {
	log.Printf("[scheduler] shutdown: cancelling all background jobs")
	s.rootCancel()
}

// safeRun executes fn, recovering from any panics. Errors and panics that occur
// after the context is done are suppressed, as they are expected during shutdown.
func (s *Scheduler) safeRun(ctx context.Context, label string, fn func() error) {
	defer func() {
		if rec := recover(); rec != nil {
			if ctx.Err() != nil {
				log.Printf("[scheduler] %s interrupted by shutdown", label)
			} else {
				log.Printf("[scheduler] panic in %s: %v", label, rec)
			}
		}
	}()
	if ctx.Err() != nil {
		return
	}
	if err := fn(); err != nil && ctx.Err() == nil {
		log.Printf("[scheduler] error in %s: %v", label, err)
	}
}

// Start boots every cron ticker. Both record sets are loaded up front so a
// failure to read either one returns before any goroutine is spawned —
// starting stack jobs first would leave them running with no way for the
// caller to stop them after the error.
func (s *Scheduler) Start() error {
	stacks, err := s.app.FindAllRecords("stacks")
	if err != nil {
		return err
	}
	repos, err := s.app.FindAllRecords("repositories")
	if err != nil {
		return err
	}

	for _, stack := range stacks {
		if stack.GetString("status") != "paused" {
			s.startJob(stack)
		}
	}
	for _, repo := range repos {
		s.startRepoJob(repo)
	}
	return nil
}

func (s *Scheduler) RegisterStack(stack *core.Record) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cancel, ok := s.jobs[stack.Id]; ok {
		cancel()
	}
	if stack.GetString("status") == "paused" {
		delete(s.jobs, stack.Id)
		return
	}
	s.startJobLocked(stack)
}

func (s *Scheduler) UnregisterStack(stackID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cancel, ok := s.jobs[stackID]; ok {
		cancel()
		delete(s.jobs, stackID)
	}
}

// RegisterRepo (re)starts the repo-level fetch ticker for repo, replacing
// any previously running one (e.g. after a sync_interval_seconds change).
func (s *Scheduler) RegisterRepo(repo *core.Record) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cancel, ok := s.repoJobs[repo.Id]; ok {
		cancel()
	}
	s.startRepoJobLocked(repo)
}

func (s *Scheduler) UnregisterRepo(repoID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cancel, ok := s.repoJobs[repoID]; ok {
		cancel()
		delete(s.repoJobs, repoID)
	}
}

// RemoveRepoWorkspace stops the repository's fetch ticker and then deletes its
// on-disk working tree. Cancelling the ticker only stops future ticks — a
// fetch already running keeps writing into that directory — so the removal
// itself waits on the reconciler's per-repo lock. Every caller that deletes or
// replaces workspace/<repoID> should go through here rather than calling
// os.RemoveAll directly.
func (s *Scheduler) RemoveRepoWorkspace(repoID string) error {
	s.UnregisterRepo(repoID)
	return s.reconciler.RemoveRepoWorkspace(repoID)
}

// LockRepositoryWorkspace serializes checkout writes with the reconciler.
// Callers must use an existing repository ID and release the lock once done.
func (s *Scheduler) LockRepositoryWorkspace(ctx context.Context, repoID string) (release func(), err error) {
	lock := s.reconciler.repoMutex(repoID)
	if err := lock.LockContext(ctx); err != nil {
		return nil, err
	}
	return lock.Unlock, nil
}

func (s *Scheduler) TriggerSync(stackID, trigger string, queueTotal int, userID string) {
	ctx := contextutil.WithUserID(s.rootCtx, userID)
	go s.safeRun(ctx, fmt.Sprintf("sync[%s] trigger=%s", stackID, trigger), func() error {
		select {
		case s.syncSemaphore <- struct{}{}:
			defer func() { <-s.syncSemaphore }()
		case <-ctx.Done():
			return ctx.Err()
		}
		return s.reconciler.ReconcileStack(ctx, stackID, trigger, queueTotal)
	})
}

func (s *Scheduler) TriggerRollback(stackID, commitSHA string, userID string) {
	ctx := contextutil.WithUserID(s.rootCtx, userID)
	go s.safeRun(ctx, fmt.Sprintf("rollback[%s]", stackID), func() error {
		select {
		case s.syncSemaphore <- struct{}{}:
			defer func() { <-s.syncSemaphore }()
		case <-ctx.Done():
			return ctx.Err()
		}
		return s.reconciler.RollbackStack(ctx, stackID, commitSHA)
	})
}

// TriggerForceRedeploy runs a force redeploy with the given recreate options.
// Any render_overrides persisted on the stack record are reapplied automatically
// by ForceRedeployStack, same as every other reconcile path.
func (s *Scheduler) TriggerForceRedeploy(stackID string, recreateContainers, recreateVolumes, recreateNetworks, pauseAfter bool, userID string) {
	ctx := contextutil.WithUserID(s.rootCtx, userID)
	go s.safeRun(ctx, fmt.Sprintf("force-redeploy[%s]", stackID), func() error {
		select {
		case s.syncSemaphore <- struct{}{}:
			defer func() { <-s.syncSemaphore }()
		case <-ctx.Done():
			return ctx.Err()
		}
		return s.reconciler.ForceRedeployStack(ctx, stackID, recreateContainers, recreateVolumes, recreateNetworks, pauseAfter)
	})
}

// LoadStackEnvVars resolves the stack's effective env vars (repo .env + secret-backed
// values), for callers outside the sync package that need to reproduce the same
// resolution the renderer uses (e.g. the render-overrides diff endpoint).
func (s *Scheduler) LoadStackEnvVars(ctx context.Context, stackID string) ([]string, error) {
	return s.reconciler.loadEnvVars(ctx, stackID)
}

// IsSyncing reports whether stackID has a reconcile/transfer/migrate in
// flight — a single point-in-time probe. A caller that needs to reject a
// concurrent mutation across its own multi-step critical section (validate,
// then act) should use TryLockStack instead: checking IsSyncing and later
// acting on that answer is a check-then-act race, since nothing stops
// another reconcile/migrate from acquiring the lock in between.
func (s *Scheduler) IsSyncing(stackID string) bool {
	return s.reconciler.IsSyncing(stackID)
}

// TryLockStack attempts to acquire stackID's per-stack mutex without
// blocking, returning ok=false if something else (a reconcile, transfer, or
// another migrate request) already holds it. On success the caller owns the
// lock for as long as it likes and must call release exactly once on every
// exit path before returning — e.g. via a sync.Once-guarded defer, so an
// early release (to let a subsequently-triggered reconcile acquire it)
// doesn't double-unlock when the deferred call also fires.
func (s *Scheduler) TryLockStack(stackID string) (release func(), ok bool) {
	return s.reconciler.TryLockStack(stackID)
}

// LockStackForTest acquires stackID's per-stack mutex and returns a func
// that releases it. Test-only helper: package tests outside internal/sync
// (e.g. internal/routes' migrate-route 409 guard) can use it to make
// IsSyncing deterministically true instead of racing a real background
// reconcile to observe the same state.
func (s *Scheduler) LockStackForTest(stackID string) func() {
	mu := s.reconciler.stackMutex(stackID)
	mu.Lock()
	return mu.Unlock
}

func (s *Scheduler) TriggerTransfer(stackID, targetWorkerID string, userID string) {
	ctx := contextutil.WithUserID(s.rootCtx, userID)
	go s.safeRun(ctx, fmt.Sprintf("transfer[%s]", stackID), func() error {
		select {
		case s.syncSemaphore <- struct{}{}:
			defer func() { <-s.syncSemaphore }()
		case <-ctx.Done():
			return ctx.Err()
		}
		return s.reconciler.TransferStack(ctx, stackID, targetWorkerID)
	})
}

// TriggerPendingReconciles schedules work for the reconnected worker. An
// empty worker ID retries all eligible stacks, including work skipped while
// a stack or the concurrency pool was busy.
func (s *Scheduler) TriggerPendingReconciles(workerID string) {
	ctx := contextutil.WithUserID(s.rootCtx, "system")
	go s.safeRun(ctx, fmt.Sprintf("pending-reconciles[worker=%s]", workerID), func() error {
		// A capacity-bound sweep can outlive the retry interval. Keep one
		// waiter and let the next sweep pick up any new reconnects.
		if !s.pendingReplayMu.TryLock() {
			return nil
		}
		defer s.pendingReplayMu.Unlock()
		var stacks []struct {
			ID     string `db:"id"`
			Worker string `db:"worker"`
		}
		if err := s.app.DB().NewQuery(`
			SELECT s.id, s.worker FROM stacks s JOIN stack_pending_reconciles q ON q.id = (
				SELECT latest.id FROM stack_pending_reconciles latest WHERE latest.stack = s.id
				ORDER BY latest.created DESC, latest.id DESC LIMIT 1
			)
			WHERE ({:worker} = '' OR s.worker = {:worker}) AND s.status != 'paused'
			  AND (q.trigger != 'cron' OR NOT s.secret_error)
			ORDER BY q.created, q.id
		`).Bind(dbx.Params{"worker": workerID}).WithContext(ctx).All(&stacks); err != nil {
			return fmt.Errorf("list pending reconciles: %w", err)
		}
		for _, stack := range stacks {
			if s.reconciler.dispatcher == nil || !s.reconciler.dispatcher.IsConnected(stack.Worker) ||
				s.reconciler.IsSyncing(stack.ID) {
				continue
			}
			select {
			case s.syncSemaphore <- struct{}{}:
				go func() {
					defer func() { <-s.syncSemaphore }()
					s.safeRun(ctx, "replay["+stack.ID+"]", func() error {
						return s.reconciler.replayPendingReconcile(ctx, stack.ID, stack.Worker, len(stacks))
					})
				}()
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	})
}

func (s *Scheduler) startJob(stack *core.Record) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.startJobLocked(stack)
}

// maxSyncIntervalSeconds bounds any sync_interval_seconds value before it is
// converted to a time.Duration. Without it, `time.Duration(seconds) *
// time.Second` overflows int64 for values above ~9.2e9 and wraps to a
// non-positive duration, which makes time.NewTicker panic. One year is far
// beyond any useful polling cadence, and it is the same ceiling the
// repositories collection enforces at write time (migration 68).
const maxSyncIntervalSeconds = 365 * 24 * 60 * 60

// intervalFromSeconds converts a stored sync_interval_seconds value into a
// ticker interval, clamping out-of-range values instead of overflowing.
// Non-positive (unset) values fall back to the global SCAN_PERIOD.
func intervalFromSeconds(seconds int, label string) time.Duration {
	if seconds <= 0 {
		return config.GetScanPeriod()
	}
	if seconds > maxSyncIntervalSeconds {
		log.Printf("[scheduler] %s: sync_interval_seconds=%d exceeds the maximum of %d, clamping", label, seconds, maxSyncIntervalSeconds)
		seconds = maxSyncIntervalSeconds
	}
	return time.Duration(seconds) * time.Second
}

// resolveSyncInterval returns the sync interval for a stack: wireops.yaml's
// sync.interval (stored as sync_interval_seconds) overrides the global
// SCAN_PERIOD; 0 (unset, or manually-configured stacks) falls back to it.
func resolveSyncInterval(stack *core.Record) time.Duration {
	return intervalFromSeconds(stack.GetInt("sync_interval_seconds"), "stack "+stack.Id)
}

// resolveRepoSyncInterval returns the git fetch interval for a repository:
// its own sync_interval_seconds overrides the global SCAN_PERIOD.
func resolveRepoSyncInterval(repo *core.Record) time.Duration {
	return intervalFromSeconds(repo.GetInt("sync_interval_seconds"), "repo "+repo.Id)
}

func (s *Scheduler) startJobLocked(stack *core.Record) {
	stackID := stack.Id
	interval := resolveSyncInterval(stack)

	// jobCtx is cancelled either when this specific job is unregistered
	// OR when the root context (app shutdown) is cancelled.
	jobCtx, jobCancel := context.WithCancel(s.rootCtx)
	s.jobs[stackID] = jobCancel

	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		for {
			select {
			case <-jobCtx.Done():
				return
			case <-ticker.C:
				if jobCtx.Err() != nil {
					return
				}
				// Use a detached context with timeout so re-registering the stack
				// does not cancel in-flight reconciles. jobCtx is only for
				// stopping the ticker loop.
				reconcileCtx, cancel := context.WithTimeout(s.rootCtx, 10*time.Minute)
				s.safeRun(reconcileCtx, fmt.Sprintf("cron[%s]", stackID), func() error {
					defer cancel()
					select {
					case s.syncSemaphore <- struct{}{}:
						defer func() { <-s.syncSemaphore }()
					case <-reconcileCtx.Done():
						return reconcileCtx.Err()
					}
					return s.reconciler.ReconcileStack(reconcileCtx, stackID, "cron", 0)
				})
			}
		}
	}()
}

func (s *Scheduler) startRepoJob(repo *core.Record) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.startRepoJobLocked(repo)
}

// startRepoJobLocked runs the repo-level fetch ticker: periodically pulls the
// repository's git state so stacks sharing it never need to fetch themselves.
func (s *Scheduler) startRepoJobLocked(repo *core.Record) {
	repoID := repo.Id
	interval := resolveRepoSyncInterval(repo)

	jobCtx, jobCancel := context.WithCancel(s.rootCtx)
	s.repoJobs[repoID] = jobCancel

	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		for {
			select {
			case <-jobCtx.Done():
				return
			case <-ticker.C:
				if jobCtx.Err() != nil {
					return
				}
				reconcileCtx, cancel := context.WithTimeout(s.rootCtx, 10*time.Minute)
				s.safeRun(reconcileCtx, fmt.Sprintf("repo-cron[%s]", repoID), func() error {
					defer cancel()
					select {
					case s.fetchSemaphore <- struct{}{}:
						defer func() { <-s.fetchSemaphore }()
					case <-reconcileCtx.Done():
						return reconcileCtx.Err()
					}
					_, _, err := s.reconciler.FetchRepo(reconcileCtx, repoID, "cron")
					return err
				})
			}
		}
	}()
}
