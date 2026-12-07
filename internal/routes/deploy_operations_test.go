package routes

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/router"

	gitpkg "github.com/wireops/wireops/internal/git"
	"github.com/wireops/wireops/internal/protocol"
	wiresync "github.com/wireops/wireops/internal/sync"
)

func TestDeployOperationRoutes(t *testing.T) {
	app := newSetupTestApp(t)
	operator := createTestUser(t, app, "operator-deploy@example.com", "password123", "operator")
	viewer := createTestUser(t, app, "viewer-deploy@example.com", "password123", "viewer")
	repo := createTestRepoWithBranch(t, app, "main")
	worker := createWorkerListTestWorker(t, app, "deploy-test", nil)
	stack := createTestStackWithWebhookSecret(t, app, repo.Id, "")
	stack.Set("worker", worker.Id)
	stack.Set("status", "paused")
	if err := app.Save(stack); err != nil {
		t.Fatal(err)
	}

	dispatcher := &mapConnectedDispatcher{connected: map[string]bool{worker.Id: true}}
	scheduler := wiresync.NewScheduler(app, dispatcher)
	t.Cleanup(scheduler.Shutdown)
	r := router.NewRouter(func(w http.ResponseWriter, req *http.Request) (*core.RequestEvent, router.EventCleanupFunc) {
		actor := map[string]*core.Record{"viewer": viewer, "operator": operator}[req.Header.Get("Test-Role")]
		return &core.RequestEvent{App: app, Auth: actor, Event: router.Event{Response: w, Request: req}}, nil
	})
	rr := routeRegistrar{r: r, app: app, scheduler: scheduler, workerSvc: dispatcher}
	rr.registerStackTriggerRoutes()
	mux, err := r.BuildMux()
	if err != nil {
		t.Fatal(err)
	}

	call := func(method, path, body, role string, status int) map[string]any {
		t.Helper()
		response := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Test-Role", role)
		mux.ServeHTTP(response, req)
		if response.Code != status {
			t.Fatalf("%s %s: got %d, want %d: %s", method, path, response.Code, status, response.Body)
		}
		var result map[string]any
		if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	path := "/api/custom/stacks/" + stack.Id + "/sync"
	call(http.MethodPost, path, "", "viewer", http.StatusForbidden)
	call(http.MethodPost, path, `{"expected_commit":"abc"}`, "operator", http.StatusBadRequest)
	call(http.MethodPost, path, `{} {}`, "operator", http.StatusBadRequest)
	triggered := call(http.MethodPost, path, "", "operator", http.StatusOK)
	id, ok := triggered["operation_id"].(string)
	if !ok || id == "" || triggered["status"] != "triggered" {
		t.Fatalf("invalid trigger receipt: %v", triggered)
	}
	readPath := "/api/custom/deploy-operations/" + id
	call(http.MethodGet, readPath, "", "", http.StatusUnauthorized)
	deadline := time.Now().Add(5 * time.Second)
	for {
		operation := call(http.MethodGet, readPath, "", "viewer", http.StatusOK)
		if operation["state"] == "noop" {
			if operation["operation_id"] != id || operation["stack_id"] != stack.Id ||
				operation["requested_by"] != operator.Id || operation["stack_status"] != "paused" ||
				operation["busy_sync_log_id"] != "" || operation["sync_log_id"] != "" {
				t.Fatalf("invalid noop receipt: %v", operation)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("operation did not finish: %v", operation)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestDeployOperationRetriesTerminalSave(t *testing.T) {
	for _, tc := range []struct {
		name      string
		failStart bool
		state     string
		message   string
	}{
		{name: "completed_reconcile", state: "noop"},
		{name: "failed_to_save_running", failStart: true, state: "error", message: "Could not record the start of synchronization."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := newSetupTestApp(t)
			repo := createTestRepoWithBranch(t, app, "main")
			stack := createTestStackWithWebhookSecret(t, app, repo.Id, "")
			stack.Set("status", "paused")
			if err := app.Save(stack); err != nil {
				t.Fatal(err)
			}
			failedTerminal := false
			app.OnRecordUpdate(wiresync.DeployOperationsCollection).BindFunc(func(e *core.RecordEvent) error {
				state := e.Record.GetString("state")
				if tc.failStart && state == "running" {
					return errors.New("injected failure saving running state")
				}
				if !failedTerminal && state == tc.state {
					failedTerminal = true
					return errors.New("injected transient failure saving terminal state")
				}
				return e.Next()
			})
			scheduler := wiresync.NewScheduler(app, nil)
			t.Cleanup(scheduler.Shutdown)
			id, err := scheduler.EnqueueDeployOperation(stack.Id, "operator", "")
			if err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(2 * time.Second)
			for {
				op, err := app.FindRecordById(wiresync.DeployOperationsCollection, id)
				if err != nil {
					t.Fatal(err)
				}
				if op.GetString("state") == tc.state {
					if op.GetDateTime("finished_at").IsZero() || op.GetString("error") != tc.message {
						t.Fatalf("terminal result did not survive retry: %v", op.PublicExport())
					}
					return
				}
				if time.Now().After(deadline) {
					t.Fatalf("operation stayed %q after a transient save failure", op.GetString("state"))
				}
				time.Sleep(10 * time.Millisecond)
			}
		})
	}
}

type deployOperationDispatcher struct {
	entered chan struct{}
	release chan struct{}
}

func (d *deployOperationDispatcher) IsConnected(string) bool { return true }

func (d *deployOperationDispatcher) Dispatch(ctx context.Context, _ string, cmd any) (protocol.CommandResult, error) {
	switch cmd.(type) {
	case protocol.DeployCommand:
		select {
		case d.entered <- struct{}{}:
		case <-ctx.Done():
			return protocol.CommandResult{}, ctx.Err()
		}
		select {
		case <-d.release:
		case <-ctx.Done():
			return protocol.CommandResult{}, ctx.Err()
		}
	case protocol.GetStatusCommand:
		result := protocol.CommandResult{Output: `[{"ServiceName":"web","Status":"running","Health":"healthy"}]`}
		if len(cmd.(protocol.GetStatusCommand).ImageDigestServices) > 0 {
			at := time.Now().UTC()
			result.ImageDigests = &protocol.ImageDigestObservation{
				State: "observed", ObservedAt: &at,
				Services: []protocol.ServiceImageEvidence{{Service: "web", Images: []protocol.ContainerImageEvidence{
					{ImageRef: "nginx:alpine", ImageID: "sha256:docker-id", RepoDigests: []string{"nginx@sha256:index-a", "nginx@sha256:index-b"}},
				}}},
			}
		}
		return result, nil
	case protocol.InspectCommand:
		return protocol.CommandResult{Output: `{}`}, nil
	}
	return protocol.CommandResult{}, nil
}

func TestDeployOperationReconcile(t *testing.T) {
	if err := exec.Command("docker", "compose", "version").Run(); err != nil {
		t.Skip("Docker Compose CLI is required to render the test revision")
	}
	app := newSetupTestApp(t)
	workspace := t.TempDir()
	t.Setenv("REPOS_WORKSPACE", workspace)
	t.Setenv("STACKS_STORAGE_PATH", t.TempDir())

	remote := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = remote
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, output)
		}
		return strings.TrimSpace(string(output))
	}
	git("init", "--quiet", "-b", "main")
	writeCompose := func(content, title string) string {
		t.Helper()
		if err := os.WriteFile(filepath.Join(remote, "compose.yml"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		git("add", "compose.yml")
		git("-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "--quiet", "-m", title)
		return git("rev-parse", "HEAD")
	}
	sha := writeCompose("services:\n  web:\n    image: nginx:alpine\n", "working")
	repo := createTestRepoWithBranch(t, app, "main")
	repo.Set("git_url", remote)
	if err := app.Save(repo); err != nil {
		t.Fatal(err)
	}
	worker := createWorkerListTestWorker(t, app, "deploy-lifecycle", map[string]any{"capabilities": []string{protocol.CapabilityImageDigestV1}})
	stack := createTestStackWithWebhookSecret(t, app, repo.Id, "")
	stack.Set("worker", worker.Id)
	stack.Set("compose_file", "compose.yml")
	stack.Set("status", "active")
	if err := app.Save(stack); err != nil {
		t.Fatal(err)
	}

	d := &deployOperationDispatcher{entered: make(chan struct{}, 2), release: make(chan struct{})}
	t.Setenv("MAX_CONCURRENT_SYNCS", "2")
	scheduler := wiresync.NewScheduler(app, d)
	t.Cleanup(scheduler.Shutdown)

	enqueue := func(expected string) string {
		t.Helper()
		id, err := scheduler.EnqueueDeployOperation(stack.Id, "operator", expected)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	await := func(id, state string) *core.Record {
		t.Helper()
		deadline := time.Now().Add(12 * time.Second)
		for {
			op, err := app.FindRecordById(wiresync.DeployOperationsCollection, id)
			if err != nil {
				t.Fatal(err)
			}
			if op.GetString("state") == state {
				return op
			}
			if !op.GetDateTime("finished_at").IsZero() || time.Now().After(deadline) {
				t.Fatalf("operation %s: got %s, want %s (%s)", id, op.GetString("state"), state, op.GetString("error"))
			}
			time.Sleep(10 * time.Millisecond)
		}
	}

	mismatch := await(enqueue(strings.Repeat("0", 40)), "commit_mismatch")
	if mismatch.GetString("observed_commit") != sha || mismatch.GetInt("deployed_version") != 0 || mismatch.GetString("sync_log") != "" {
		t.Fatalf("commit mismatch unexpectedly dispatched: %v", mismatch.PublicExport())
	}

	id := enqueue(sha)
	select {
	case <-d.entered:
	case <-time.After(5 * time.Second):
		await(id, "running")
		t.Fatal("worker received no deploy")
	}
	running := await(id, "running")
	busy := await(enqueue(sha), "busy")
	if busy.GetString("busy_operation_id") != id || busy.GetString("busy_sync_log_id") != running.GetString("sync_log") ||
		busy.GetString("busy_sync_log_id") == "" || busy.GetString("sync_log") != "" {
		t.Fatalf("busy identified the wrong execution: %v", busy.PublicExport())
	}
	other := createTestStackWithWebhookSecret(t, app, repo.Id, "")
	other.Set("name", "second-running-stack")
	other.Set("worker", worker.Id)
	other.Set("compose_file", "compose.yml")
	other.Set("status", "active")
	if err := app.Save(other); err != nil {
		t.Fatal(err)
	}
	secondID, err := scheduler.EnqueueDeployOperation(other.Id, "operator", sha)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-d.entered:
	case <-time.After(5 * time.Second):
		await(secondID, "running")
		t.Fatal("worker received no second deploy")
	}
	paused := createTestStackWithWebhookSecret(t, app, repo.Id, "")
	paused.Set("name", "queued-stack")
	paused.Set("status", "paused")
	if err := app.Save(paused); err != nil {
		t.Fatal(err)
	}
	queuedID, err := scheduler.EnqueueDeployOperation(paused.Id, "operator", "")
	if err != nil {
		t.Fatal(err)
	}
	queued := await(queuedID, "queued")
	if queued.GetDateTime("queued_at").IsZero() || !queued.GetDateTime("started_at").IsZero() || queued.GetString("sync_log") != "" {
		t.Fatalf("operation should exist before reconcile starts: %v", queued.PublicExport())
	}

	close(d.release)
	await(secondID, "success")
	await(queuedID, "noop")
	done := await(id, "success")
	if done.GetInt("deployed_version") != 1 || done.GetString("deployed_commit") != sha || done.GetString("sync_log") == "" {
		t.Fatalf("success lacks deploy evidence: %v", done.PublicExport())
	}
	var health struct {
		State      string    `json:"state"`
		ObservedAt time.Time `json:"observed_at"`
	}
	if err := done.UnmarshalJSONField("health", &health); err != nil || health.State != "healthy" || health.ObservedAt.IsZero() {
		t.Fatalf("success lacks Docker health: %+v, %v", health, err)
	}

	var digests protocol.ImageDigestObservation
	if err := done.UnmarshalJSONField("image_digests", &digests); err != nil ||
		digests.State != "observed" || digests.ObservedAt == nil || len(digests.Services) != 1 ||
		len(digests.Services[0].Images) != 1 || len(digests.Services[0].Images[0].RepoDigests) != 2 {
		t.Fatalf("success lacks digest evidence: %+v, %v", digests, err)
	}

	worker.Set("capabilities", []string{})
	if err := app.Save(worker); err != nil {
		t.Fatal(err)
	}
	legacySHA := writeCompose("services:\n  web:\n    image: nginx:stable\n", "legacy worker")
	legacy := await(enqueue(legacySHA), "success")
	<-d.entered
	digests = protocol.ImageDigestObservation{}
	if err := legacy.UnmarshalJSONField("image_digests", &digests); err != nil || digests.State != "unavailable" || !strings.Contains(digests.Reason, "image_digest_v1") {
		t.Fatalf("legacy worker must provide a reason for missing digest evidence: %+v, %v", digests, err)
	}

	noop := await(enqueue(legacySHA), "noop")
	if noop.GetString("deployed_commit") != legacySHA || noop.GetString("sync_log") == "" {
		t.Fatalf("noop lost its enrolled revision or log: %v", noop.PublicExport())
	}

	stack, err = app.FindRecordById("stacks", stack.Id)
	if err != nil {
		t.Fatal(err)
	}
	stack.Set("wait_running_jobs", "always")
	if err := app.Save(stack); err != nil {
		t.Fatal(err)
	}
	job := createTestScheduledJob(t, app, repo.Id, "checkout-lock-test", "active")
	runs, err := app.FindCollectionByNameOrId("job_runs")
	if err != nil {
		t.Fatal(err)
	}
	run := core.NewRecord(runs)
	run.Set("job", job.Id)
	run.Set("status", "running")
	run.Set("trigger", "manual")
	if err := app.Save(run); err != nil {
		t.Fatal(err)
	}
	waitingID := enqueue(legacySHA)
	deadline := time.Now().Add(5 * time.Second)
	for {
		op := await(waitingID, "running")
		if op.GetString("sync_log") != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("operation never began waiting for the job")
		}
		time.Sleep(10 * time.Millisecond)
	}
	movedSHA := writeCompose("services:\n  web:\n    image: nginx:mainline\n", "head moved during job")
	release, err := scheduler.LockRepositoryWorkspace(t.Context(), repo.Id)
	if err != nil {
		t.Fatal(err)
	}
	_, fetchErr := gitpkg.CloneOrFetchContext(t.Context(), repo.Id, remote, "main", nil, workspace)
	release()
	if fetchErr != nil {
		t.Fatal(fetchErr)
	}
	run.Set("status", "success")
	if err := app.Save(run); err != nil {
		t.Fatal(err)
	}
	moved := await(waitingID, "commit_mismatch")
	if moved.GetString("observed_commit") != movedSHA || moved.GetString("deployed_commit") != legacySHA {
		t.Fatalf("checkout moved but the guarded operation continued: %v", moved.PublicExport())
	}

	failureSHA := writeCompose("services: [\n", "broken")
	failed := await(enqueue(failureSHA), "error")
	if failed.GetString("deployed_commit") != legacySHA || failed.GetString("observed_commit") != failureSHA ||
		failed.GetString("sync_log") == "" || failed.GetString("error") == "" {
		t.Fatalf("failed deploy lost the previous deployed commit or errors: %v", failed.PublicExport())
	}
	select {
	case <-d.entered:
		t.Fatal("unexpected second dispatch")
	default:
	}
}
