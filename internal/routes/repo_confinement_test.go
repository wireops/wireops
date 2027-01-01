package routes

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/router"

	"github.com/wireops/wireops/internal/manifest"
	"github.com/wireops/wireops/internal/rbac"
)

const confinementCompose = "services:\n  web:\n    image: nginx\n"

func symlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("create symlink %s: %v", link, err)
	}
}

func TestListYAMLFilesStaysInsideRepository(t *testing.T) {
	outside := t.TempDir()
	writeTestFile(t, outside, "host.yml", confinementCompose)
	repoDir := t.TempDir()
	writeTestFile(t, repoDir, "apps/compose.yml", confinementCompose)
	symlink(t, filepath.Join("apps", "compose.yml"), filepath.Join(repoDir, "inside.yml"))
	symlink(t, filepath.Join(outside, "host.yml"), filepath.Join(repoDir, "escape.yml"))

	var rr routeRegistrar
	got, err := rr.listYAMLFiles(repoDir, func([]byte) bool { return true })
	if err != nil {
		t.Fatalf("listYAMLFiles: %v", err)
	}
	if want := []string{"apps/compose.yml", "inside.yml"}; !slices.Equal(got, want) {
		t.Fatalf("files = %v, want %v", got, want)
	}
}

func TestListYAMLFilesMissingRepository(t *testing.T) {
	var rr routeRegistrar
	if _, err := rr.listYAMLFiles(filepath.Join(t.TempDir(), "missing"), func([]byte) bool { return true }); err == nil {
		t.Fatal("expected an error for a checkout that does not exist")
	}
}

func TestResolveWireopsComposeFileStaysInsideRepository(t *testing.T) {
	outside := t.TempDir()
	writeTestFile(t, outside, "compose.yml", confinementCompose)

	tests := []struct {
		name        string
		prepare     func(t *testing.T, repoDir string)
		wireopsFile string
		want        string
	}{
		{"symlink inside", func(t *testing.T, repoDir string) {
			writeTestFile(t, repoDir, "shared/base.txt", confinementCompose)
			symlink(t, filepath.Join("shared", "base.txt"), filepath.Join(repoDir, "compose.yml"))
		}, "wireops.yaml", "compose.yml"},
		{"file outside", func(t *testing.T, repoDir string) {
			symlink(t, filepath.Join(outside, "compose.yml"), filepath.Join(repoDir, "compose.yml"))
		}, "wireops.yaml", ""},
		{"directory outside", func(t *testing.T, repoDir string) {
			symlink(t, outside, filepath.Join(repoDir, "apps"))
		}, "apps/wireops.yaml", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repoDir := t.TempDir()
			tt.prepare(t, repoDir)
			def := &manifest.Definition{}
			resolveWireopsComposeFile(repoDir, tt.wireopsFile, def)
			if def.ResolvedComposeFile != tt.want {
				t.Fatalf("resolved file = %q, want %q (error %q)", def.ResolvedComposeFile, tt.want, def.ResolutionError)
			}
			if (def.ResolutionError == "") != (tt.want != "") {
				t.Fatalf("resolution error = %q with resolved file %q", def.ResolutionError, def.ResolvedComposeFile)
			}
		})
	}
}

func TestResolveWireopsComposeFileMissingRepository(t *testing.T) {
	def := &manifest.Definition{}
	resolveWireopsComposeFile(filepath.Join(t.TempDir(), "missing"), "wireops.yaml", def)
	if def.ResolutionError == "" {
		t.Fatal("expected a resolution error for a checkout that does not exist")
	}
}

func TestJobRawStaysInsideRepository(t *testing.T) {
	workspace := t.TempDir()
	t.Setenv("REPOS_WORKSPACE", workspace)
	app := newSetupTestApp(t)
	clearAllUsers(t, app)
	viewer := createTestUser(t, app, "raw-viewer@example.com", "Password1!", rbac.RoleViewer)

	r := router.NewRouter(func(w http.ResponseWriter, req *http.Request) (*core.RequestEvent, router.EventCleanupFunc) {
		return &core.RequestEvent{App: app, Event: router.Event{Response: w, Request: req}, Auth: viewer}, nil
	})
	RegisterJobRoutes(r, app, nil)
	mux, err := r.BuildMux()
	if err != nil {
		t.Fatalf("build mux: %v", err)
	}

	repo := createTestRepository(t, app, "repo-raw")
	repoDir := filepath.Join(workspace, repo.Id)
	writeTestFile(t, workspace, "host-secret", "super-secret")
	writeTestFile(t, repoDir, "jobs/plain.yaml", "name: plain")
	symlink(t, "plain.yaml", filepath.Join(repoDir, "jobs", "inside.yaml"))
	symlink(t, filepath.Join(workspace, "host-secret"), filepath.Join(repoDir, "jobs", "escape.yaml"))

	for name, want := range map[string]int{
		"plain":  http.StatusOK,
		"inside": http.StatusOK,
		"escape": http.StatusNotFound,
	} {
		jobRecord := createTestScheduledJob(t, app, repo.Id, name, "active")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/custom/jobs/"+jobRecord.Id+"/raw", nil))
		if rec.Code != want {
			t.Errorf("%s: status = %d, want %d: %s", name, rec.Code, want, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "super-secret") {
			t.Errorf("%s: response holds a file from outside the repository", name)
		}
	}
}
