package manifest

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestIsWireopsFile(t *testing.T) {
	cases := []struct {
		name  string
		input string
		want  bool
	}{
		{name: "ExactYaml", input: "wireops.yaml", want: true},
		{name: "ExactYml", input: "wireops.yml", want: true},
		{name: "NestedPath", input: "apps/api/wireops.yaml", want: true},
		{name: "DotPrefixed", input: ".wireops.yml", want: false},
		{name: "Uppercase", input: "WIREOPS.YAML", want: false},
		{name: "WrongName", input: "notwireops.yaml", want: false},
		{name: "ComposeFile", input: "docker-compose.yml", want: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := IsWireopsFile(tc.input)
			if got != tc.want {
				t.Errorf("IsWireopsFile(%q) = %v, want %v", tc.input, got, tc.want)
			}
		})
	}
}

func TestDefinitionValidate(t *testing.T) {
	cases := []struct {
		name    string
		def     Definition
		wantErr string
	}{
		{
			name: "Valid minimal",
			def:  Definition{Version: "wireops.v1", Name: "api"},
		},
		{
			name: "Valid with timeout",
			def:  Definition{Version: "wireops.v1", Name: "api", Timeout: "5m"},
		},
		{
			name:    "Missing version",
			def:     Definition{Name: "api"},
			wantErr: "version is required",
		},
		{
			name:    "Unsupported version",
			def:     Definition{Version: "wireops.v2", Name: "api"},
			wantErr: `unsupported version "wireops.v2"`,
		},
		{
			name:    "Missing name",
			def:     Definition{Version: "wireops.v1"},
			wantErr: "name is required",
		},
		{
			name:    "Invalid timeout",
			def:     Definition{Version: "wireops.v1", Name: "api", Timeout: "not-a-duration"},
			wantErr: "timeout is invalid",
		},
		{
			name: "Valid sync interval",
			def:  Definition{Version: "wireops.v1", Name: "api", Sync: &SyncConfig{Interval: "5m"}},
		},
		{
			name:    "Invalid sync interval format",
			def:     Definition{Version: "wireops.v1", Name: "api", Sync: &SyncConfig{Interval: "not-a-duration"}},
			wantErr: "sync.interval is invalid",
		},
		{
			name:    "Zero sync interval",
			def:     Definition{Version: "wireops.v1", Name: "api", Sync: &SyncConfig{Interval: "0s"}},
			wantErr: "sync.interval must be at least 1s",
		},
		{
			name:    "Negative sync interval",
			def:     Definition{Version: "wireops.v1", Name: "api", Sync: &SyncConfig{Interval: "-5m"}},
			wantErr: "sync.interval must be at least 1s",
		},
		{
			name:    "Sub-second sync interval",
			def:     Definition{Version: "wireops.v1", Name: "api", Sync: &SyncConfig{Interval: "500ms"}},
			wantErr: "sync.interval must be at least 1s",
		},
		{
			name:    "Sub-second timeout",
			def:     Definition{Version: "wireops.v1", Name: "api", Timeout: "500ms"},
			wantErr: "timeout must be at least 1s",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.def.Validate()
			if tc.wantErr == "" {
				if err != nil {
					t.Errorf("expected no error, got: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			var ve *ValidationError
			if !errors.As(err, &ve) {
				t.Fatalf("expected error to be *ValidationError, got %T: %v", err, err)
			}
			combined := strings.Join(ve.Errors, ", ")
			if !strings.Contains(combined, tc.wantErr) {
				t.Errorf("expected validation errors to contain %q, got: %v", tc.wantErr, combined)
			}
		})
	}
}

func TestParseWireopsFile(t *testing.T) {
	tmpDir := t.TempDir()

	validContent := `
version: wireops.v1
name: api
timeout: 5m
compose:
  remove_orphans: true
  force_pull: false
jobs:
  wait_running: true
worker:
  tags:
    - prod
    - amd64
`
	if err := os.WriteFile(filepath.Join(tmpDir, "wireops.yaml"), []byte(validContent), 0644); err != nil {
		t.Fatalf("failed to create valid test file: %v", err)
	}

	multipleContent := `
version: wireops.v1
name: api
---
version: wireops.v1
name: api2
`
	multipleDir := filepath.Join(tmpDir, "multiple")
	if err := os.MkdirAll(multipleDir, 0755); err != nil {
		t.Fatalf("failed to create multiple test dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(multipleDir, "wireops.yaml"), []byte(multipleContent), 0644); err != nil {
		t.Fatalf("failed to create multiple test file: %v", err)
	}

	invalidContent := `
name: api
`
	invalidDir := filepath.Join(tmpDir, "invalid")
	if err := os.MkdirAll(invalidDir, 0755); err != nil {
		t.Fatalf("failed to create invalid test dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(invalidDir, "wireops.yaml"), []byte(invalidContent), 0644); err != nil {
		t.Fatalf("failed to create invalid test file: %v", err)
	}

	def, err := ParseWireopsFile(tmpDir, "", "wireops.yaml")
	if err != nil {
		t.Fatalf("expected no error for valid wireops file, got: %v", err)
	}
	if def.Name != "api" {
		t.Errorf("expected name 'api', got: %q", def.Name)
	}
	if def.DeployTimeoutSeconds != 300 {
		t.Errorf("expected deploy_timeout_seconds=300, got: %d", def.DeployTimeoutSeconds)
	}
	if def.Compose == nil || def.Compose.RemoveOrphans == nil || !*def.Compose.RemoveOrphans {
		t.Errorf("expected compose.remove_orphans=true, got: %+v", def.Compose)
	}
	if def.Jobs == nil || def.Jobs.WaitRunning == nil || !*def.Jobs.WaitRunning {
		t.Errorf("expected jobs.wait_running=true, got: %+v", def.Jobs)
	}
	if def.Worker == nil || len(def.Worker.Tags) != 2 {
		t.Errorf("expected worker.tags with 2 entries, got: %+v", def.Worker)
	}
	if !def.Deprecated {
		t.Errorf("expected standalone wireops.yaml to be flagged Deprecated")
	}
	if def.DeprecationNotice == "" {
		t.Errorf("expected a deprecation notice for standalone wireops.yaml")
	}

	if _, err := ParseWireopsFile(tmpDir, "", "multiple/wireops.yaml"); err == nil {
		t.Errorf("expected error for multiple YAML documents, got nil")
	} else if !strings.Contains(err.Error(), "multiple YAML documents (separated by '---') are not allowed") {
		t.Errorf("expected error message to contain multiple documents warning, got: %v", err)
	}

	if _, err := ParseWireopsFile(tmpDir, "", "invalid/wireops.yaml"); err == nil {
		t.Errorf("expected error for missing version, got nil")
	} else if !strings.Contains(err.Error(), "version is required") {
		t.Errorf("expected error to mention missing version, got: %v", err)
	}

	if _, err := ParseWireopsFile(tmpDir, "", "does-not-exist/wireops.yaml"); err == nil {
		t.Errorf("expected error for missing file, got nil")
	}

	if _, err := ParseWireopsFile(tmpDir, "", "../wireops.yaml"); err == nil {
		t.Errorf("expected error for path escaping repository directory, got nil")
	}

	if _, err := ParseWireopsFile(tmpDir, "", "/etc/passwd"); err == nil {
		t.Errorf("expected error for absolute path, got nil")
	}
}

func TestParseWireopsFileEnforcesFilenameContract(t *testing.T) {
	tmpDir := t.TempDir()

	content := `
version: wireops.v1
name: api
`
	nested := filepath.Join(tmpDir, "deploy", "prod")
	if err := os.MkdirAll(nested, 0755); err != nil {
		t.Fatalf("failed to create nested dir: %v", err)
	}
	for _, name := range []string{"wireops.yaml", "wireops.yml", "stack.yaml", "Wireops.yaml", ".wireops.yaml"} {
		if err := os.WriteFile(filepath.Join(nested, name), []byte(content), 0644); err != nil {
			t.Fatalf("failed to write %s: %v", name, err)
		}
	}

	accepted := []string{"deploy/prod/wireops.yaml", "deploy/prod/wireops.yml"}
	for _, p := range accepted {
		if _, err := ParseWireopsFile(tmpDir, "", p); err != nil {
			t.Errorf("expected %q to be accepted, got: %v", p, err)
		}
	}

	rejected := []string{"deploy/prod/stack.yaml", "deploy/prod/Wireops.yaml", "deploy/prod/.wireops.yaml", "deploy/prod"}
	for _, p := range rejected {
		_, err := ParseWireopsFile(tmpDir, "", p)
		if err == nil {
			t.Errorf("expected %q to be rejected, got nil error", p)
			continue
		}
		if !strings.Contains(err.Error(), "must be wireops.yaml or wireops.yml") {
			t.Errorf("expected filename contract error for %q, got: %v", p, err)
		}
	}
}

func TestParseComposeManifestNoExtensionBlock(t *testing.T) {
	compose := `
services:
  web:
    image: nginx
`
	def, err := ParseComposeManifest([]byte(compose))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if def != nil {
		t.Fatalf("expected nil Definition when x-wireops is absent, got %+v", def)
	}
}

func TestParseComposeManifestValid(t *testing.T) {
	compose := `
name: myapp
x-wireops:
  version: wireops.v1
  name: myapp
  group: prod
  timeout: 5m
  sync:
    interval: 30s
  worker:
    tags: [gpu, us-east]
  compose:
    remove_orphans: true
services:
  web:
    image: nginx
`
	def, err := ParseComposeManifest([]byte(compose))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if def == nil {
		t.Fatal("expected non-nil Definition")
	}
	if def.Name != "myapp" {
		t.Errorf("Name = %q, want %q", def.Name, "myapp")
	}
	if def.Group != "prod" {
		t.Errorf("Group = %q, want %q", def.Group, "prod")
	}
	if def.DeployTimeoutSeconds != 300 {
		t.Errorf("DeployTimeoutSeconds = %d, want 300", def.DeployTimeoutSeconds)
	}
	if def.SyncIntervalSeconds != 30 {
		t.Errorf("SyncIntervalSeconds = %d, want 30", def.SyncIntervalSeconds)
	}
	if def.Worker == nil || len(def.Worker.Tags) != 2 || def.Worker.Tags[0] != "gpu" {
		t.Errorf("Worker.Tags = %+v, want [gpu us-east]", def.Worker)
	}
	if def.Deprecated {
		t.Errorf("embedded x-wireops block must not be flagged Deprecated")
	}
	if def.Compose == nil || def.Compose.RemoveOrphans == nil || !*def.Compose.RemoveOrphans {
		t.Errorf("Compose.RemoveOrphans not set to true: %+v", def.Compose)
	}
}

func TestHasEmbeddedXWireops(t *testing.T) {
	cases := []struct {
		name    string
		compose string
		want    bool
	}{
		{
			name: "Present",
			compose: `
x-wireops:
  version: wireops.v1
  name: myapp
services:
  web:
    image: nginx
`,
			want: true,
		},
		{
			name: "Absent",
			compose: `
services:
  web:
    image: nginx
`,
			want: false,
		},
		{
			name:    "MalformedYAML",
			compose: `x-wireops: [this, is, not, a, map`,
			want:    false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := HasEmbeddedXWireops([]byte(tc.compose)); got != tc.want {
				t.Errorf("HasEmbeddedXWireops() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestParseComposeManifestInvalid(t *testing.T) {
	cases := []struct {
		name    string
		compose string
		wantErr string
	}{
		{
			name: "MissingVersion",
			compose: `
x-wireops:
  name: myapp
services:
  web:
    image: nginx
`,
			wantErr: "version is required",
		},
		{
			name: "MissingName",
			compose: `
x-wireops:
  version: wireops.v1
services:
  web:
    image: nginx
`,
			wantErr: "name is required",
		},
		{
			name: "BadTimeout",
			compose: `
x-wireops:
  version: wireops.v1
  name: myapp
  timeout: not-a-duration
services:
  web:
    image: nginx
`,
			wantErr: "timeout is invalid",
		},
		{
			name: "MalformedYAML",
			compose: `
x-wireops: [this, is, not, a, map]
services:
  web:
    image: nginx
`,
			wantErr: "invalid x-wireops block",
		},
		{
			name:    "NotATopLevelMap",
			compose: "- just\n- a\n- list\n",
			wantErr: "invalid compose file",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseComposeManifest([]byte(tc.compose))
			if err == nil {
				t.Fatalf("expected error, got nil")
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("error = %q, want substring %q", err.Error(), tc.wantErr)
			}
		})
	}
}

func TestParseWireopsFileStaysInsideRepository(t *testing.T) {
	const content = "version: wireops.v1\nname: api\n"
	workspace := t.TempDir()
	repoDir := filepath.Join(workspace, "repo1")
	outsideDir := filepath.Join(workspace, "outside")
	for _, dir := range []string{filepath.Join(repoDir, "apps"), outsideDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("create %s: %v", dir, err)
		}
		if err := os.WriteFile(filepath.Join(dir, "wireops.yaml"), []byte(content), 0o600); err != nil {
			t.Fatalf("write manifest: %v", err)
		}
	}
	if err := os.Symlink("apps", filepath.Join(repoDir, "inside")); err != nil {
		t.Fatalf("create symlink: %v", err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(repoDir, "escape")); err != nil {
		t.Fatalf("create symlink: %v", err)
	}

	for _, file := range []string{"apps/wireops.yaml", "inside/wireops.yaml"} {
		if _, err := ParseWireopsFile(workspace, "repo1", file); err != nil {
			t.Errorf("ParseWireopsFile(%q): %v", file, err)
		}
	}
	if _, err := ParseWireopsFile(workspace, "repo1", "escape/wireops.yaml"); err == nil {
		t.Error("expected a symlinked directory leading out of the repository to be refused")
	}
}
