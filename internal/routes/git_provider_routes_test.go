package routes

import (
	"strings"
	"testing"
	"time"

	"github.com/wireops/wireops/internal/gitprovider"
	"github.com/wireops/wireops/internal/gitprovider/gitlab"
)

func TestOAuthReconnectReplacesCredentialLifetime(t *testing.T) {
	t.Setenv("SECRET_KEY", strings.Repeat("k", 32))
	rr := routeRegistrar{app: newSetupTestApp(t)}
	provider := &gitlab.Provider{}
	expires := time.Now().Add(time.Hour)
	id, err := rr.upsertOAuthRepositoryKey(provider, &gitprovider.Token{
		AccessToken: "old-access", RefreshToken: "old-refresh", ExpiresAt: expires,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		token *gitprovider.Token
	}{
		{"no refresh token", &gitprovider.Token{AccessToken: "reconnect", ExpiresAt: expires}},
		{"no expiration", &gitprovider.Token{AccessToken: "long-lived"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reconnected, err := rr.upsertOAuthRepositoryKey(provider, tc.token)
			if err != nil || reconnected != id {
				t.Fatalf("reconnect did not reuse repository key: id=%q err=%v", reconnected, err)
			}
			record, err := rr.app.FindRecordById("repository_keys", id)
			if err != nil {
				t.Fatal(err)
			}
			if record.GetString("oauth_refresh_token") != "" {
				t.Fatal("reconnect retained a stale refresh token")
			}
			stored := record.GetDateTime("oauth_token_expires_at").Time()
			if tc.token.ExpiresAt.IsZero() != stored.IsZero() || !stored.Equal(tc.token.ExpiresAt.Truncate(time.Millisecond)) {
				t.Fatalf("expiration = %v, want %v", stored, tc.token.ExpiresAt)
			}
		})
	}
}
