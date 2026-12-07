package hooks

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tests"
	"github.com/pocketbase/pocketbase/tools/auth"
	"github.com/pocketbase/pocketbase/tools/router"
	"github.com/pocketbase/pocketbase/tools/types"

	"github.com/wireops/wireops/internal/constants"
	"github.com/wireops/wireops/internal/crypto"
	"github.com/wireops/wireops/internal/logstream"
)

func TestPasswordResetEmailShowsConfiguredExpiration(t *testing.T) {
	for duration, text := range map[time.Duration]string{
		time.Minute:      "1 minute",
		2 * time.Minute:  "2 minutes",
		30 * time.Second: "30s",
	} {
		if body := buildPasswordResetEmailHTML("https://wireops.test/reset", duration); !strings.Contains(body, "expires in "+text+".") {
			t.Errorf("reset email for %s should say it expires in %s", duration, text)
		}
	}
}

func TestValidateRepositoryKeyAssignment(t *testing.T) {
	app, err := tests.NewTestApp()
	if err != nil {
		t.Fatalf("new test app: %v", err)
	}
	t.Cleanup(func() { app.Cleanup() })

	keys := core.NewBaseCollection("repository_keys")
	keys.Fields.Add(&core.TextField{Name: "auth_type"})
	if err := app.Save(keys); err != nil {
		t.Fatalf("save keys collection: %v", err)
	}
	repositories := core.NewBaseCollection("repositories")
	repositories.Fields.Add(&core.TextField{Name: "git_url"})
	repositories.Fields.Add(&core.RelationField{Name: "repository_key", CollectionId: keys.Id, MaxSelect: 1})
	if err := app.Save(repositories); err != nil {
		t.Fatalf("save repositories collection: %v", err)
	}

	basicKey := core.NewRecord(keys)
	basicKey.Set("auth_type", "basic")
	if err := app.Save(basicKey); err != nil {
		t.Fatalf("save basic key: %v", err)
	}
	sshKey := core.NewRecord(keys)
	sshKey.Set("auth_type", "ssh_key")
	if err := app.Save(sshKey); err != nil {
		t.Fatalf("save ssh key: %v", err)
	}

	tests := []struct {
		name    string
		gitURL  string
		keyID   string
		wantErr bool
	}{
		{name: "public HTTP", gitURL: "https://example.com/repo.git"},
		{name: "private HTTP", gitURL: "https://example.com/repo.git", keyID: basicKey.Id},
		{name: "HTTP rejects SSH key", gitURL: "https://example.com/repo.git", keyID: sshKey.Id, wantErr: true},
		{name: "SSH requires key", gitURL: "git@example.com:repo.git", wantErr: true},
		{name: "SSH accepts SSH key", gitURL: "git@example.com:repo.git", keyID: sshKey.Id},
		{name: "SSH rejects basic key", gitURL: "git@example.com:repo.git", keyID: basicKey.Id, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repository := core.NewRecord(repositories)
			repository.Set("git_url", tt.gitURL)
			repository.Set("repository_key", tt.keyID)
			err := validateRepositoryKeyAssignment(app, repository)
			if (err != nil) != tt.wantErr {
				t.Fatalf("validateRepositoryKeyAssignment() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestRepositoryKeyTypeCannotChangeAfterCreate(t *testing.T) {
	t.Setenv("SECRET_KEY", "12345678901234567890123456789012")

	app, err := tests.NewTestApp()
	if err != nil {
		t.Fatalf("new test app: %v", err)
	}
	t.Cleanup(func() { app.Cleanup() })

	keys := core.NewBaseCollection("repository_keys")
	keys.Fields.Add(&core.TextField{Name: "name"})
	keys.Fields.Add(&core.TextField{Name: "auth_type"})
	keys.Fields.Add(&core.TextField{Name: "ssh_private_key"})
	keys.Fields.Add(&core.TextField{Name: "ssh_passphrase"})
	keys.Fields.Add(&core.TextField{Name: "ssh_known_host"})
	keys.Fields.Add(&core.TextField{Name: "git_username"})
	keys.Fields.Add(&core.TextField{Name: "git_password"})
	if err := app.Save(keys); err != nil {
		t.Fatalf("save keys collection: %v", err)
	}
	repositories := core.NewBaseCollection("repositories")
	repositories.Fields.Add(&core.RelationField{Name: "repository_key", CollectionId: keys.Id, MaxSelect: 1})
	if err := app.Save(repositories); err != nil {
		t.Fatalf("save repositories collection: %v", err)
	}

	Register(app, nil, nil, logstream.New())

	key := core.NewRecord(keys)
	key.Set("name", "Production")
	key.Set("auth_type", "basic")
	if err := app.Save(key); err != nil {
		t.Fatalf("save key: %v", err)
	}

	key.Set("name", "Production API")
	if err := app.Save(key); err != nil {
		t.Fatalf("rename key: %v", err)
	}

	key.Set("auth_type", "ssh_key")
	err = app.Save(key)
	if err == nil {
		t.Fatal("expected auth_type change to be rejected")
	}
	if !strings.Contains(err.Error(), "Repository key type cannot be changed after creation") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestEnvSecretMaskedUpdatePreservesEncryptedValue(t *testing.T) {
	t.Setenv("SECRET_KEY", "12345678901234567890123456789012")

	app, err := tests.NewTestApp()
	if err != nil {
		t.Fatalf("new test app: %v", err)
	}
	t.Cleanup(func() { app.Cleanup() })

	envVars := core.NewBaseCollection("stack_env_vars")
	envVars.Fields.Add(&core.TextField{Name: "key"})
	envVars.Fields.Add(&core.TextField{Name: "value"})
	envVars.Fields.Add(&core.BoolField{Name: "secret"})
	envVars.Fields.Add(&core.TextField{Name: "secret_provider"})
	if err := app.Save(envVars); err != nil {
		t.Fatalf("save stack_env_vars collection: %v", err)
	}

	Register(app, nil, nil, logstream.New())

	rec := core.NewRecord(envVars)
	rec.Set("key", "TOKEN")
	rec.Set("value", "initial-secret")
	rec.Set("secret", true)
	if err := app.Save(rec); err != nil {
		t.Fatalf("save secret env var: %v", err)
	}

	saved, err := app.FindRecordById("stack_env_vars", rec.Id)
	if err != nil {
		t.Fatalf("find saved secret env var: %v", err)
	}
	encryptedValue := saved.GetString("value")
	secretKey := crypto.NormalizeSecretKey(os.Getenv("SECRET_KEY"))
	if encryptedValue == "" || encryptedValue == "initial-secret" || !crypto.IsEncrypted(encryptedValue, secretKey) {
		t.Fatalf("secret value was not encrypted: %q", encryptedValue)
	}

	saved.Set("key", "RENAMED_TOKEN")
	saved.Set("value", "")
	if err := app.Save(saved); err != nil {
		t.Fatalf("save masked secret update: %v", err)
	}

	updated, err := app.FindRecordById("stack_env_vars", rec.Id)
	if err != nil {
		t.Fatalf("find updated secret env var: %v", err)
	}
	if got := updated.GetString("value"); got != encryptedValue {
		t.Fatalf("secret value changed on masked update: got %q, want %q", got, encryptedValue)
	}
}

// TestEnvSecretPlaintextResemblingCiphertextIsStillEncrypted guards against a
// regression where crypto.IsEncrypted's "already encrypted" check inferred
// encryption from decoded length instead of actually authenticating the
// value. Ordinary plaintext secrets that happen to be valid base64 satisfied
// any length-based heuristic — including one requiring at least the 28
// decoded bytes a real nonce+tag needs — which caused prepareEnvSecretRecord
// to skip encryption entirely and store the secret as plaintext under
// secret=true. Resolve() then failed at deploy time with an AES-GCM auth
// error. IsEncrypted must instead attempt a real decrypt and trust only the
// GCM authentication result.
func TestEnvSecretPlaintextResemblingCiphertextIsStillEncrypted(t *testing.T) {
	t.Setenv("SECRET_KEY", "12345678901234567890123456789012")

	app, err := tests.NewTestApp()
	if err != nil {
		t.Fatalf("new test app: %v", err)
	}
	t.Cleanup(func() { app.Cleanup() })

	envVars := core.NewBaseCollection("stack_env_vars")
	envVars.Fields.Add(&core.TextField{Name: "key"})
	envVars.Fields.Add(&core.TextField{Name: "value"})
	envVars.Fields.Add(&core.BoolField{Name: "secret"})
	envVars.Fields.Add(&core.TextField{Name: "secret_provider"})
	if err := app.Save(envVars); err != nil {
		t.Fatalf("save stack_env_vars collection: %v", err)
	}

	Register(app, nil, nil, logstream.New())
	secretKey := crypto.NormalizeSecretKey(os.Getenv("SECRET_KEY"))

	cases := []struct {
		name      string
		plaintext string
	}{
		// 20 lowercase letters: valid base64 alphabet, decodes cleanly to 15
		// bytes — enough to fool a bare ">12 decoded bytes" heuristic.
		{"15 decoded bytes", "abcdefghijklmnopqrst"},
		// 40 lowercase letters: valid base64 alphabet, decodes cleanly to 30
		// bytes — enough to fool a "nonce+tag minimum" (>=28 decoded bytes)
		// heuristic too, since that's still just a length guess.
		{"30 decoded bytes", "abcdefghijklmnopqrstabcdefghijklmnopqrst"},
		{"multiline JSON", "{\n  \"private_key\": \"FAKE\\nKEY\\n\"\n}\n"},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := core.NewRecord(envVars)
			rec.Set("key", fmt.Sprintf("TOKEN_%d", i))
			rec.Set("value", tc.plaintext)
			rec.Set("secret", true)
			if err := app.Save(rec); err != nil {
				t.Fatalf("save secret env var: %v", err)
			}

			saved, err := app.FindRecordById("stack_env_vars", rec.Id)
			if err != nil {
				t.Fatalf("find saved secret env var: %v", err)
			}
			stored := saved.GetString("value")
			if stored == tc.plaintext {
				t.Fatalf("plaintext secret resembling ciphertext was stored unencrypted: %q", stored)
			}

			decrypted, err := crypto.Decrypt(stored, secretKey)
			if err != nil {
				t.Fatalf("stored value could not be decrypted: %v", err)
			}
			if string(decrypted) != tc.plaintext {
				t.Fatalf("decrypted value = %q, want %q", decrypted, tc.plaintext)
			}
		})
	}
}

// TestEnvSecretExternalProviderValueNotEncrypted guards against a
// regression where prepareEnvSecretRecord unconditionally AES-GCM encrypted
// "value" for any secret=true record. Only the "internal" provider decrypts
// it at Resolve time — vault/infisical expect their raw reference string
// ("mount/data/path#field", "project/env#NAME") stored verbatim, so
// encrypting it here would make Resolve() fail trying to parse ciphertext
// as a reference.
func TestEnvSecretExternalProviderValueNotEncrypted(t *testing.T) {
	t.Setenv("SECRET_KEY", "12345678901234567890123456789012")

	app, err := tests.NewTestApp()
	if err != nil {
		t.Fatalf("new test app: %v", err)
	}
	t.Cleanup(func() { app.Cleanup() })

	envVars := core.NewBaseCollection("stack_env_vars")
	envVars.Fields.Add(&core.TextField{Name: "key"})
	envVars.Fields.Add(&core.TextField{Name: "value"})
	envVars.Fields.Add(&core.BoolField{Name: "secret"})
	envVars.Fields.Add(&core.TextField{Name: "secret_provider"})
	if err := app.Save(envVars); err != nil {
		t.Fatalf("save stack_env_vars collection: %v", err)
	}

	Register(app, nil, nil, logstream.New())

	rec := core.NewRecord(envVars)
	rec.Set("key", "DB_PASS")
	rec.Set("value", "secret/data/myapp#DB_PASS")
	rec.Set("secret", true)
	rec.Set("secret_provider", "vault")
	if err := app.Save(rec); err != nil {
		t.Fatalf("save vault-provider secret env var: %v", err)
	}

	saved, err := app.FindRecordById("stack_env_vars", rec.Id)
	if err != nil {
		t.Fatalf("find saved secret env var: %v", err)
	}
	if got := saved.GetString("value"); got != "secret/data/myapp#DB_PASS" {
		t.Fatalf("vault reference was mangled: got %q, want raw reference", got)
	}
	if crypto.IsEncrypted(saved.GetString("value"), crypto.NormalizeSecretKey(os.Getenv("SECRET_KEY"))) {
		t.Fatal("vault reference must not be AES-GCM encrypted at rest")
	}

	// The API-facing enrich step must not blank an external provider's
	// value either — it's a locator, not the secret, so the frontend needs
	// to see and edit it like a normal field. Internal-provider secrets
	// still get blanked (asserted below).
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/", nil)
	e := &core.RequestEvent{App: app, Event: router.Event{Response: httptest.NewRecorder(), Request: req}}
	if err := apis.EnrichRecord(e, saved); err != nil {
		t.Fatalf("enrich vault-provider record: %v", err)
	}
	if got := saved.GetString("value"); got != "secret/data/myapp#DB_PASS" {
		t.Fatalf("vault reference was blanked by enrich: got %q", got)
	}

	internalRec := core.NewRecord(envVars)
	internalRec.Set("key", "INTERNAL_TOKEN")
	internalRec.Set("value", "s3cr3t")
	internalRec.Set("secret", true)
	internalRec.Set("secret_provider", "internal")
	if err := app.Save(internalRec); err != nil {
		t.Fatalf("save internal-provider secret env var: %v", err)
	}
	if err := apis.EnrichRecord(e, internalRec); err != nil {
		t.Fatalf("enrich internal-provider record: %v", err)
	}
	if got := internalRec.GetString("value"); got != "" {
		t.Fatalf("internal-provider secret was not blanked by enrich: got %q", got)
	}
}

func TestEnvVarKeyIsTrimmedAndBlankRejected(t *testing.T) {
	t.Setenv("SECRET_KEY", "12345678901234567890123456789012")

	app, err := tests.NewTestApp()
	if err != nil {
		t.Fatalf("new test app: %v", err)
	}
	t.Cleanup(func() { app.Cleanup() })

	envVars := core.NewBaseCollection("stack_env_vars")
	envVars.Fields.Add(&core.TextField{Name: "key"})
	envVars.Fields.Add(&core.TextField{Name: "value"})
	envVars.Fields.Add(&core.BoolField{Name: "secret"})
	envVars.Fields.Add(&core.TextField{Name: "secret_provider"})
	if err := app.Save(envVars); err != nil {
		t.Fatalf("save stack_env_vars collection: %v", err)
	}

	Register(app, nil, nil, logstream.New())

	rec := core.NewRecord(envVars)
	rec.Set("key", "  API_KEY  ")
	rec.Set("value", "plain-value")
	if err := app.Save(rec); err != nil {
		t.Fatalf("save env var with padded key: %v", err)
	}
	saved, err := app.FindRecordById("stack_env_vars", rec.Id)
	if err != nil {
		t.Fatalf("find saved env var: %v", err)
	}
	if got := saved.GetString("key"); got != "API_KEY" {
		t.Fatalf("env var key = %q, want API_KEY", got)
	}

	blank := core.NewRecord(envVars)
	blank.Set("key", "   ")
	blank.Set("value", "plain-value")
	if err := app.Save(blank); err == nil {
		t.Fatal("expected blank env var key to be rejected")
	}
}

func TestPublishSyncLogEventFansOutToBroker(t *testing.T) {
	app, err := tests.NewTestApp()
	if err != nil {
		t.Fatalf("new test app: %v", err)
	}
	t.Cleanup(func() { app.Cleanup() })

	syncLogs := core.NewBaseCollection("sync_logs")
	syncLogs.Fields.Add(&core.TextField{Name: "stack"})
	syncLogs.Fields.Add(&core.TextField{Name: "output"})
	syncLogs.Fields.Add(&core.TextField{Name: "status"})
	if err := app.Save(syncLogs); err != nil {
		t.Fatalf("save sync_logs collection: %v", err)
	}

	broker := logstream.New()
	Register(app, nil, nil, broker)

	const stackID = "stack-under-test"
	ch, unsubscribe := broker.Subscribe(stackID)
	t.Cleanup(unsubscribe)

	rec := core.NewRecord(syncLogs)
	rec.Set("stack", stackID)
	rec.Set("output", "cloning repo\n")
	rec.Set("status", "running")
	if err := app.Save(rec); err != nil {
		t.Fatalf("create sync_log: %v", err)
	}

	select {
	case ev := <-ch:
		if ev.RecordID != rec.Id {
			t.Fatalf("create event RecordID = %q, want %q", ev.RecordID, rec.Id)
		}
		if ev.Output != "cloning repo\n" {
			t.Fatalf("create event Output = %q, want %q", ev.Output, "cloning repo\n")
		}
		if ev.Status != "running" {
			t.Fatalf("create event Status = %q, want %q", ev.Status, "running")
		}
	default:
		t.Fatal("expected broker event on create, got none")
	}

	rec.Set("output", "cloning repo\ndeploy complete\n")
	rec.Set("status", "success")
	if err := app.Save(rec); err != nil {
		t.Fatalf("update sync_log: %v", err)
	}

	select {
	case ev := <-ch:
		if ev.RecordID != rec.Id {
			t.Fatalf("update event RecordID = %q, want %q", ev.RecordID, rec.Id)
		}
		if ev.Output != "cloning repo\ndeploy complete\n" {
			t.Fatalf("update event Output = %q, want %q", ev.Output, "cloning repo\ndeploy complete\n")
		}
		if ev.Status != "success" {
			t.Fatalf("update event Status = %q, want %q", ev.Status, "success")
		}
	default:
		t.Fatal("expected broker event on update, got none")
	}
}

func TestIsSSHGitURL(t *testing.T) {
	tests := []struct {
		name   string
		gitURL string
		want   bool
	}{
		{name: "scp style ssh", gitURL: "git@github.com:wireops/wireops.git", want: true},
		{name: "ssh scheme", gitURL: "ssh://git@github.com/wireops/wireops.git", want: true},
		{name: "https scheme", gitURL: "https://github.com/wireops/wireops.git", want: false},
		{name: "http scheme", gitURL: "http://example.com/repo.git", want: false},
		{name: "local path", gitURL: "/tmp/repo.git", want: false},
		{name: "blank", gitURL: "   ", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isSSHGitURL(tt.gitURL); got != tt.want {
				t.Fatalf("isSSHGitURL(%q) = %v, want %v", tt.gitURL, got, tt.want)
			}
		})
	}
}

func TestMaskEmailForLog(t *testing.T) {
	tests := []struct {
		name     string
		email    string
		expected string
	}{
		{
			name:     "normal email",
			email:    "user@example.com",
			expected: "u***@example.com",
		},
		{
			name:     "single char local part",
			email:    "a@domain.org",
			expected: "a***@domain.org",
		},
		{
			name:     "empty email",
			email:    "",
			expected: "[empty]",
		},
		{
			name:     "no @ sign",
			email:    "invalidemail",
			expected: "[invalid]",
		},
		{
			name:     "long local part",
			email:    "verylongemail@domain.org",
			expected: "v***@domain.org",
		},
		{
			name:     "subdomain in domain",
			email:    "admin@mail.example.com",
			expected: "a***@mail.example.com",
		},
		{
			name:     "numbers in email",
			email:    "user123@test.io",
			expected: "u***@test.io",
		},
		{
			name:     "plus addressing",
			email:    "user+tag@example.com",
			expected: "u***@example.com",
		},
		{
			name:     "dots in local part",
			email:    "first.last@company.com",
			expected: "f***@company.com",
		},
		{
			name:     "multiple @ signs (invalid but handled)",
			email:    "bad@@example.com",
			expected: "b***@@example.com",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := maskEmailForLog(tt.email)
			if result != tt.expected {
				t.Errorf("maskEmailForLog(%q) = %q, want %q", tt.email, result, tt.expected)
			}
		})
	}
}

func TestMaskEmailForLog_ConsistentOutput(t *testing.T) {
	// Ensure the function produces consistent output for the same input
	email := "consistent@test.com"
	expected := "c***@test.com"

	for i := 0; i < 100; i++ {
		result := maskEmailForLog(email)
		if result != expected {
			t.Errorf("Inconsistent output on iteration %d: got %q, want %q", i, result, expected)
		}
	}
}

func TestHandleSSOAuthRequest(t *testing.T) {
	scenarios := []struct {
		name                 string
		requireEmailVerified bool
		oauth2User           *auth.AuthUser
		record               *core.Record
		nextErr              error
		expectError          bool
		expectConsumeFalse   bool
	}{
		{
			name:                 "nil oauth2user proceeds to next",
			requireEmailVerified: true,
			oauth2User:           nil,
			record:               nil,
			expectError:          false,
		},
		{
			name:                 "valid user with verified email",
			requireEmailVerified: true,
			oauth2User: &auth.AuthUser{
				Email:   "test@example.com",
				RawUser: map[string]any{"email_verified": true, "groups": []any{"wireops-operators"}},
			},
			record:             core.NewRecord(core.NewBaseCollection("sso_users")),
			expectError:        false,
			expectConsumeFalse: true,
		},
		{
			name:                 "unverified email rejected when required",
			requireEmailVerified: true,
			oauth2User: &auth.AuthUser{
				Email:   "test@example.com",
				RawUser: map[string]any{"email_verified": false},
			},
			record:      core.NewRecord(core.NewBaseCollection("sso_users")),
			expectError: true,
		},
		{
			name:                 "unverified email allowed when not required",
			requireEmailVerified: false,
			oauth2User: &auth.AuthUser{
				Email:   "test@example.com",
				RawUser: map[string]any{"email_verified": false, "groups": []any{"wireops-operators"}},
			},
			record:             core.NewRecord(core.NewBaseCollection("sso_users")),
			expectError:        false,
			expectConsumeFalse: true,
		},
		{
			name:                 "recovers missing email from raw claims",
			requireEmailVerified: false,
			oauth2User: &auth.AuthUser{
				Email:   "",
				RawUser: map[string]any{"email": "recovered@example.com", "groups": []any{"wireops-operators"}},
			},
			record:             core.NewRecord(core.NewBaseCollection("sso_users")),
			expectError:        false,
			expectConsumeFalse: true,
		},
		{
			name:                 "fails if no email is found at all",
			requireEmailVerified: false,
			oauth2User: &auth.AuthUser{
				Email:   "",
				RawUser: map[string]any{},
			},
			record:      core.NewRecord(core.NewBaseCollection("sso_users")),
			expectError: true,
		},
		{
			name:                 "does not reset fields when downstream auth fails",
			requireEmailVerified: true,
			oauth2User: &auth.AuthUser{
				Email:   "test@example.com",
				RawUser: map[string]any{"email_verified": true, "groups": []any{"wireops-operators"}},
			},
			record:      core.NewRecord(core.NewBaseCollection("sso_users")),
			nextErr:     errors.New("downstream auth failed"),
			expectError: true,
		},
	}

	for _, tt := range scenarios {
		t.Run(tt.name, func(t *testing.T) {
			app, err := tests.NewTestApp()
			if err != nil {
				t.Fatalf("new test app: %v", err)
			}
			t.Cleanup(func() { app.Cleanup() })
			if tt.oauth2User != nil && tt.oauth2User.RawUser["groups"] != nil {
				createSSOGroupRoleMapping(t, app, "wireops-operators", "operator")
			}

			handler := HandleSSOAuthRequest(tt.requireEmailVerified)
			app.OnRecordAuthWithOAuth2Request("sso_users").BindFunc(handler)

			if tt.record != nil {
				tt.record.Set("elevate_consumed", true)
				tt.record.Set("elevate_consumed_at", types.NowDateTime())
			}

			event := &core.RecordAuthWithOAuth2RequestEvent{
				RequestEvent: &core.RequestEvent{App: app},
				OAuth2User:   tt.oauth2User,
				Record:       tt.record,
			}
			event.Collection = core.NewBaseCollection("sso_users")

			err = app.OnRecordAuthWithOAuth2Request().Trigger(event, func(e *core.RecordAuthWithOAuth2RequestEvent) error {
				return tt.nextErr
			})

			if tt.expectError && err == nil {
				t.Errorf("expected error but got nil")
			}
			if !tt.expectError && err != nil {
				t.Errorf("unexpected error: %v", err)
			}
			if tt.expectConsumeFalse && tt.record != nil {
				if tt.record.GetBool("elevate_consumed") != false {
					t.Errorf("expected elevate_consumed to be false, got true")
				}
				if tt.record.GetString("elevate_consumed_at") != "" {
					t.Errorf("expected elevate_consumed_at to be empty")
				}
			}
			if !tt.expectConsumeFalse && tt.record != nil && tt.nextErr != nil {
				if tt.record.GetBool("elevate_consumed") != true {
					t.Errorf("expected elevate_consumed to remain true when auth fails")
				}
				if tt.record.GetString("elevate_consumed_at") == "" {
					t.Errorf("expected elevate_consumed_at to remain set when auth fails")
				}
			}
			if tt.oauth2User != nil && tt.name == "recovers missing email from raw claims" && tt.oauth2User.Email != "recovered@example.com" {
				t.Errorf("expected email to be recovered, got %q", tt.oauth2User.Email)
			}
		})
	}
}

func TestHandleSSOAuthRequestPersistsElevateResetAfterSuccess(t *testing.T) {
	app, err := tests.NewTestApp()
	if err != nil {
		t.Fatalf("new test app: %v", err)
	}
	t.Cleanup(func() { app.Cleanup() })
	createSSOGroupRoleMapping(t, app, "wireops-operators", "operator")

	col := core.NewBaseCollection("sso_users")
	col.Fields.Add(&core.BoolField{Name: "elevate_consumed"})
	col.Fields.Add(&core.DateField{Name: "elevate_consumed_at"})
	if err := app.Save(col); err != nil {
		t.Fatalf("save collection: %v", err)
	}

	record := core.NewRecord(col)
	record.Set("elevate_consumed", true)
	record.Set("elevate_consumed_at", types.NowDateTime())
	if err := app.Save(record); err != nil {
		t.Fatalf("save record: %v", err)
	}

	app.OnRecordAuthWithOAuth2Request("sso_users").BindFunc(HandleSSOAuthRequest(true))

	event := &core.RecordAuthWithOAuth2RequestEvent{
		RequestEvent: &core.RequestEvent{App: app},
		OAuth2User: &auth.AuthUser{
			Email:   "test@example.com",
			RawUser: map[string]any{"email_verified": true, "groups": []any{"wireops-operators"}},
		},
		Record: record,
	}
	event.Collection = col

	if err := app.OnRecordAuthWithOAuth2Request().Trigger(event, func(e *core.RecordAuthWithOAuth2RequestEvent) error {
		return nil
	}); err != nil {
		t.Fatalf("trigger auth hook: %v", err)
	}

	reloaded, err := app.FindRecordById("sso_users", record.Id)
	if err != nil {
		t.Fatalf("reload record: %v", err)
	}
	if reloaded.GetBool("elevate_consumed") {
		t.Fatalf("expected elevate_consumed to be reset in db")
	}
	if reloaded.GetString("elevate_consumed_at") != "" {
		t.Fatalf("expected elevate_consumed_at to be NULL in db, got %q", reloaded.GetString("elevate_consumed_at"))
	}
}

func createSSOGroupRoleMapping(t *testing.T, app core.App, group, role string) {
	t.Helper()
	col, err := app.FindCollectionByNameOrId("sso_group_roles")
	if err != nil {
		col = core.NewBaseCollection("sso_group_roles")
		col.Fields.Add(&core.TextField{Name: "group", Required: true})
		col.Fields.Add(&core.SelectField{
			Name:      "role",
			Required:  true,
			MaxSelect: 1,
			Values:    []string{"viewer", "operator", "admin"},
		})
		if err := app.Save(col); err != nil {
			t.Fatalf("create sso_group_roles fixture: %v", err)
		}
	}
	rec := core.NewRecord(col)
	rec.Set("group", group)
	rec.Set("role", role)
	if err := app.Save(rec); err != nil {
		t.Fatalf("save sso group role mapping: %v", err)
	}
}

func TestEnsureRepositorySopsKeypairOverridesCallerSuppliedValues(t *testing.T) {
	t.Setenv("SECRET_KEY", "12345678901234567890123456789012")

	repositories := core.NewBaseCollection("repositories")
	repositories.Fields.Add(&core.TextField{Name: "sops_age_key"})
	repositories.Fields.Add(&core.TextField{Name: "sops_age_public_key"})

	repository := core.NewRecord(repositories)
	repository.Set("sops_age_key", "plaintext-attacker-supplied-key")
	repository.Set("sops_age_public_key", "age1attacker-supplied-public-key")

	if err := ensureRepositorySopsKeypair(repository); err != nil {
		t.Fatalf("ensureRepositorySopsKeypair() error = %v", err)
	}

	if got := repository.GetString("sops_age_key"); got == "plaintext-attacker-supplied-key" {
		t.Fatalf("caller-supplied sops_age_key was not overwritten")
	}
	if got := repository.GetString("sops_age_public_key"); got == "age1attacker-supplied-public-key" {
		t.Fatalf("caller-supplied sops_age_public_key was not overwritten")
	}

	secretKey := crypto.NormalizeSecretKey(os.Getenv("SECRET_KEY"))
	decrypted, err := crypto.Decrypt(repository.GetString("sops_age_key"), secretKey)
	if err != nil {
		t.Fatalf("expected stored sops_age_key to be encrypted with crypto.Encrypt, decrypt failed: %v", err)
	}
	if !strings.HasPrefix(string(decrypted), "AGE-SECRET-KEY-") {
		t.Fatalf("decrypted sops_age_key does not look like an age private key: %q", decrypted)
	}
	if !strings.HasPrefix(repository.GetString("sops_age_public_key"), "age1") {
		t.Fatalf("sops_age_public_key does not look like an age public key: %q", repository.GetString("sops_age_public_key"))
	}
}

// GenerateAgeKeypair (age.GenerateX25519Identity, backed by crypto/rand) has
// no injectable failure seam, so its error path isn't covered here.
func TestEnsureRepositorySopsKeypairEncryptFailure(t *testing.T) {
	// An invalid SECRET_KEY normalizes to a nil key, which makes
	// aes.NewCipher (and so crypto.Encrypt) fail — a real, reachable error
	// path rather than a mocked one.
	t.Setenv("SECRET_KEY", "too-short")

	repositories := core.NewBaseCollection("repositories")
	repositories.Fields.Add(&core.TextField{Name: "sops_age_key"})
	repositories.Fields.Add(&core.TextField{Name: "sops_age_public_key"})

	repository := core.NewRecord(repositories)

	err := ensureRepositorySopsKeypair(repository)
	if err == nil {
		t.Fatal("expected ensureRepositorySopsKeypair() to fail with an invalid SECRET_KEY, got nil error")
	}
	if !strings.Contains(err.Error(), "failed to encrypt SOPS age key") {
		t.Fatalf("expected encrypt-failure error, got: %v", err)
	}
	if repository.GetString("sops_age_key") != "" {
		t.Fatalf("sops_age_key should remain unset after an encrypt failure, got %q", repository.GetString("sops_age_key"))
	}
	if repository.GetString("sops_age_public_key") != "" {
		t.Fatalf("sops_age_public_key should remain unset after an encrypt failure, got %q", repository.GetString("sops_age_public_key"))
	}
}

// TestRegistryCredentialPasswordEncryptedOnCreateAndUpdate exercises the
// OnRecordCreate/OnRecordUpdate hooks registered for registry_credentials
// (mirroring repository_keys' git_password/ssh_private_key handling): the
// password must never be persisted in plaintext, on either create or a
// later update. Not testing the OnRecordEnrich hide-on-read hook here — no
// collection in this codebase (including the original repository_keys it
// was copied from) has enrich-hook test coverage, since it only fires
// through the full HTTP-served request pipeline rather than app.Save();
// building that harness is out of scope for this fix.
func TestRegistryCredentialPasswordEncryptedOnCreateAndUpdate(t *testing.T) {
	secret := "12345678901234567890123456789012"
	t.Setenv(constants.EnvSecretKey, secret)

	app, err := tests.NewTestApp()
	if err != nil {
		t.Fatalf("new test app: %v", err)
	}
	t.Cleanup(func() { app.Cleanup() })

	credentials := core.NewBaseCollection("registry_credentials")
	credentials.Fields.Add(&core.TextField{Name: "name"})
	credentials.Fields.Add(&core.TextField{Name: "registry_url"})
	credentials.Fields.Add(&core.TextField{Name: "registry_host"})
	credentials.Fields.Add(&core.TextField{Name: "auth_type"})
	credentials.Fields.Add(&core.TextField{Name: "username"})
	credentials.Fields.Add(&core.TextField{Name: "password"})
	credentials.Fields.Add(&core.BoolField{Name: "insecure"})
	if err := app.Save(credentials); err != nil {
		t.Fatalf("save registry_credentials collection: %v", err)
	}

	Register(app, nil, nil, logstream.New())

	cred := core.NewRecord(credentials)
	cred.Set("name", "GHCR")
	cred.Set("registry_url", "ghcr.io")
	cred.Set("auth_type", "basic")
	cred.Set("username", "deploy")
	cred.Set("password", "hunter2")
	if err := app.Save(cred); err != nil {
		t.Fatalf("save credential: %v", err)
	}

	stored := cred.GetString("password")
	if stored == "hunter2" || stored == "" {
		t.Fatalf("expected password to be encrypted at rest after create, got %q", stored)
	}
	plain, err := crypto.Decrypt(stored, []byte(secret))
	if err != nil {
		t.Fatalf("decrypt stored password: %v", err)
	}
	if string(plain) != "hunter2" {
		t.Fatalf("decrypted password = %q, want %q", plain, "hunter2")
	}
	if got := cred.GetString("registry_host"); got != "ghcr.io" {
		t.Fatalf("registry_host = %q, want ghcr.io", got)
	}

	cred.Set("password", "rotated-secret")
	if err := app.Save(cred); err != nil {
		t.Fatalf("update credential: %v", err)
	}
	updatedStored := cred.GetString("password")
	if updatedStored == "rotated-secret" || updatedStored == "" {
		t.Fatalf("expected password to be encrypted at rest after update, got %q", updatedStored)
	}
	updatedPlain, err := crypto.Decrypt(updatedStored, []byte(secret))
	if err != nil {
		t.Fatalf("decrypt updated password: %v", err)
	}
	if string(updatedPlain) != "rotated-secret" {
		t.Fatalf("decrypted updated password = %q, want %q", updatedPlain, "rotated-secret")
	}
}

func TestRegistryCredentialNormalizesHostAndRejectsDuplicate(t *testing.T) {
	secret := "12345678901234567890123456789012"
	t.Setenv(constants.EnvSecretKey, secret)

	app, err := tests.NewTestApp()
	if err != nil {
		t.Fatalf("new test app: %v", err)
	}
	t.Cleanup(func() { app.Cleanup() })

	credentials := core.NewBaseCollection("registry_credentials")
	credentials.Fields.Add(&core.TextField{Name: "name"})
	credentials.Fields.Add(&core.TextField{Name: "registry_url"})
	credentials.Fields.Add(&core.TextField{Name: "registry_host"})
	credentials.Fields.Add(&core.TextField{Name: "auth_type"})
	credentials.Fields.Add(&core.TextField{Name: "username"})
	credentials.Fields.Add(&core.TextField{Name: "password"})
	credentials.Fields.Add(&core.BoolField{Name: "insecure"})
	if err := app.Save(credentials); err != nil {
		t.Fatalf("save registry_credentials collection: %v", err)
	}
	Register(app, nil, nil, logstream.New())

	first := core.NewRecord(credentials)
	first.Set("name", "First")
	first.Set("registry_url", "HTTPS://REGISTRY.EXAMPLE.COM:5000/v2/")
	first.Set("auth_type", "basic")
	first.Set("username", "deploy")
	first.Set("password", "hunter2")
	if err := app.Save(first); err != nil {
		t.Fatalf("save first credential: %v", err)
	}
	if got := first.GetString("registry_host"); got != "registry.example.com:5000" {
		t.Fatalf("registry_host = %q, want registry.example.com:5000", got)
	}
	first.Set("name", "Renamed")
	if err := app.Save(first); err != nil {
		t.Fatalf("updating the credential itself should not conflict: %v", err)
	}
	if got := first.GetString("registry_host"); got != "registry.example.com:5000" {
		t.Fatalf("registry_host after self update = %q, want registry.example.com:5000", got)
	}

	duplicate := core.NewRecord(credentials)
	duplicate.Set("name", "Duplicate")
	duplicate.Set("registry_url", "registry.example.com:5000")
	duplicate.Set("auth_type", "basic")
	duplicate.Set("username", "deploy")
	duplicate.Set("password", "hunter2")
	err = app.Save(duplicate)
	if err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("duplicate registry credential error = %v, want field validation", err)
	}
}
