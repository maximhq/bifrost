package credstore

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
)

// fakeOAuth2Provider implements schemas.OAuth2Provider. Only
// GetUserAccessTokenByMode and InitiateUserOAuthFlow need real behavior for
// the ConnectionHeaders re-auth path exercised here, plus GetAdminAccessToken
// (configurable via adminAccessToken/adminAccessTokenErr) for the
// AdminConnectionHeaders tests below; the rest are unused.
type fakeOAuth2Provider struct {
	authorizeURL string

	adminAccessToken    string
	adminAccessTokenErr error

	lastUserToken   string
	olderUserTokens []string             // sign-ins before lastUserToken, newest first
	onLastUser      func(skip int) error // fails the lookup of the sign-in at skip
	lastUserCalls   int
	globalOn        bool // the global last_user_credential setting the provider applies
}

func (f *fakeOAuth2Provider) GetAccessToken(ctx context.Context, oauthConfigID string) (string, error) {
	return "", errors.New("not implemented")
}

// GetAdminAccessToken returns adminAccessTokenErr if set, else
// adminAccessToken. Neither field set (the zero value) preserves the
// original "not implemented" stub behavior for callers that don't care.
func (f *fakeOAuth2Provider) GetAdminAccessToken(ctx context.Context, oauthConfigID string) (string, error) {
	if f.adminAccessTokenErr != nil {
		return "", f.adminAccessTokenErr
	}
	if f.adminAccessToken != "" {
		return f.adminAccessToken, nil
	}
	return "", errors.New("not implemented")
}

func (f *fakeOAuth2Provider) ValidateToken(ctx context.Context, oauthConfigID string) (bool, error) {
	return false, errors.New("not implemented")
}

func (f *fakeOAuth2Provider) RevokeToken(ctx context.Context, oauthConfigID string) error {
	return errors.New("not implemented")
}

func (f *fakeOAuth2Provider) GetUserAccessTokenByMode(ctx context.Context, mode schemas.MCPAuthMode, identity string, target schemas.CredentialTarget) (string, error) {
	return "", schemas.ErrOAuth2TokenNotFound
}

func (f *fakeOAuth2Provider) InitiateUserOAuthFlow(ctx context.Context, oauthConfigID string, target schemas.CredentialTarget, redirectURI string, flowMode schemas.MCPAuthMode, _ string, _ string) (*schemas.OAuth2FlowInitiation, string, error) {
	return &schemas.OAuth2FlowInitiation{AuthorizeURL: f.authorizeURL}, "flow-session-id", nil
}

func (f *fakeOAuth2Provider) CompleteUserOAuthFlow(ctx context.Context, state string, code string) (*schemas.UserOAuthCompletion, error) {
	return nil, errors.New("not implemented")
}

func (f *fakeOAuth2Provider) RefreshAccessToken(ctx context.Context, tokenID string) error {
	return errors.New("not implemented")
}

func (f *fakeOAuth2Provider) ForceRefreshAccessToken(ctx *schemas.BifrostContext, config *schemas.MCPClientConfig) error {
	return errors.New("not implemented")
}

func (f *fakeOAuth2Provider) ForceRefreshUserAccessToken(ctx *schemas.BifrostContext, target schemas.CredentialTarget) error {
	return errors.New("not implemented")
}

func (f *fakeOAuth2Provider) TokenExchangeAvailable() bool { return false }

func (f *fakeOAuth2Provider) GetExchangedAccessToken(ctx *schemas.BifrostContext, config *schemas.MCPClientConfig) (string, error) {
	return "", errors.New("not implemented")
}

func (f *fakeOAuth2Provider) GetLastUserAccessToken(ctx context.Context, mcpClientID string, mode schemas.MCPLastUserCredential, skip int) (string, error) {
	f.lastUserCalls++
	if f.onLastUser != nil {
		if err := f.onLastUser(skip); err != nil {
			return "", err
		}
	}
	tokens := append([]string{f.lastUserToken}, f.olderUserTokens...)
	if f.lastUserToken == "" || !mode.On(f.globalOn) || skip >= len(tokens) {
		return "", schemas.ErrOAuth2TokenNotFound
	}
	return tokens[skip], nil
}

func newTestOAuthContext() *schemas.BifrostContext {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyMCPSessionID, "sess-1")
	ctx.SetValue(schemas.BifrostContextKeyMCPCallbackBaseURL, "https://host")
	return ctx
}

func TestPerUserOAuthResolverConnectionHeadersTempTokenReminder(t *testing.T) {
	oauthConfigID := "oauth-config-1"
	config := &schemas.MCPClientConfig{
		ID:            "client-1",
		Name:          "Test Client",
		OauthConfigID: &oauthConfigID,
	}

	tests := []struct {
		name         string
		authorizeURL string
		wantReminder bool
	}{
		{
			name:         "authorize URL with temp-token fragment includes reminder",
			authorizeURL: "https://host/workspace/mcp-sessions/auth?flow=abc123#t=xyz",
			wantReminder: true,
		},
		{
			name:         "authorize URL without fragment omits reminder",
			authorizeURL: "https://host/workspace/mcp-sessions/auth?flow=abc123",
			wantReminder: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resolver := &perUserOAuthResolver{provider: &fakeOAuth2Provider{authorizeURL: tt.authorizeURL}}
			ctx := newTestOAuthContext()

			_, err := resolver.ConnectionHeaders(ctx, config)
			if err == nil {
				t.Fatalf("expected an MCPAuthRequiredError, got nil")
			}
			authErr, ok := err.(*schemas.MCPAuthRequiredError)
			if !ok {
				t.Fatalf("expected *schemas.MCPAuthRequiredError, got %T: %v", err, err)
			}

			gotReminder := strings.Contains(authErr.Message, schemas.MCPAuthTempTokenReminder)
			if gotReminder != tt.wantReminder {
				t.Errorf("Message = %q, contains reminder = %v, want %v", authErr.Message, gotReminder, tt.wantReminder)
			}
		})
	}
}

// TestPerUserOAuthResolverAdminConnectionHeaders covers
// perUserOAuthResolver.AdminConnectionHeaders: the retained admin
// bootstrap-token lookup used by the periodic tool syncer's per-user path
// (see ClientToolSyncer.performSync / MCPManager.performAdminToolDiscovery),
// as distinct from ConnectionHeaders' real-caller path exercised above.
func TestPerUserOAuthResolverAdminConnectionHeaders(t *testing.T) {
	oauthConfigID := "oauth-config-1"
	baseConfig := &schemas.MCPClientConfig{
		ID:            "client-1",
		Name:          "Test Client",
		OauthConfigID: &oauthConfigID,
	}

	t.Run("success delegates to provider and returns a Bearer header", func(t *testing.T) {
		resolver := &perUserOAuthResolver{provider: &fakeOAuth2Provider{adminAccessToken: "admin-access-token-123"}}

		headers, err := resolver.AdminConnectionHeaders(context.Background(), baseConfig)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got, want := headers.Get("Authorization"), "Bearer admin-access-token-123"; got != want {
			t.Errorf("Authorization = %q, want %q", got, want)
		}
	})

	t.Run("nil provider returns an error", func(t *testing.T) {
		resolver := &perUserOAuthResolver{provider: nil}

		_, err := resolver.AdminConnectionHeaders(context.Background(), baseConfig)
		if err == nil {
			t.Fatal("expected an error when provider is nil")
		}
		if !strings.Contains(err.Error(), "OAuth2Provider") {
			t.Errorf("error = %q, expected to mention the missing OAuth2Provider", err.Error())
		}
	})

	t.Run("missing OauthConfigID returns an error", func(t *testing.T) {
		resolver := &perUserOAuthResolver{provider: &fakeOAuth2Provider{adminAccessToken: "unused"}}
		config := &schemas.MCPClientConfig{ID: "client-2", Name: "No Oauth Config"}

		_, err := resolver.AdminConnectionHeaders(context.Background(), config)
		if err == nil {
			t.Fatal("expected an error when OauthConfigID is nil")
		}
		if !strings.Contains(err.Error(), "no linked oauth config") {
			t.Errorf("error = %q, expected to mention the missing linked oauth config", err.Error())
		}
	})

	t.Run("empty OauthConfigID returns an error", func(t *testing.T) {
		empty := ""
		resolver := &perUserOAuthResolver{provider: &fakeOAuth2Provider{adminAccessToken: "unused"}}
		config := &schemas.MCPClientConfig{ID: "client-3", Name: "Empty Oauth Config", OauthConfigID: &empty}

		_, err := resolver.AdminConnectionHeaders(context.Background(), config)
		if err == nil {
			t.Fatal("expected an error when OauthConfigID is empty")
		}
		if !strings.Contains(err.Error(), "no linked oauth config") {
			t.Errorf("error = %q, expected to mention the missing linked oauth config", err.Error())
		}
	})

	// last_user_credential: a dead or absent admin credential is stood in for
	// by the last caller's sign-in, and only then.
	t.Run("last_user_credential stands in for a dead admin credential", func(t *testing.T) {
		for name, adminErr := range map[string]error{
			"dead":   fmt.Errorf("oauth token is not active: %w", schemas.ErrOAuth2TokenExpired),
			"absent": fmt.Errorf("no admin token retained: %w", schemas.ErrOAuth2TokenNotFound),
		} {
			for _, tc := range []struct {
				mode     schemas.MCPLastUserCredential
				globalOn bool
			}{
				{schemas.MCPLastUserCredentialEnabled, false},
				{schemas.MCPLastUserCredentialInherit, true},
			} {
				config := *baseConfig
				config.LastUserCredential = tc.mode
				provider := &fakeOAuth2Provider{adminAccessTokenErr: adminErr, lastUserToken: "last-user-token", globalOn: tc.globalOn}
				headers, err := (&perUserOAuthResolver{provider: provider}).AdminConnectionHeaders(context.Background(), &config)
				if err != nil {
					t.Fatalf("%s/%s: unexpected error: %v", name, tc.mode, err)
				}
				if got, want := headers.Get("Authorization"), "Bearer last-user-token"; got != want {
					t.Errorf("%s/%s: Authorization = %q, want %q", name, tc.mode, got, want)
				}
			}
		}
	})

	t.Run("last_user_credential leaves a working admin credential and other failures alone", func(t *testing.T) {
		dead := fmt.Errorf("oauth token is not active: %w", schemas.ErrOAuth2TokenExpired)
		transient := errors.New("admin token store unavailable")
		enabled, disabled, inherit := schemas.MCPLastUserCredentialEnabled, schemas.MCPLastUserCredentialDisabled, schemas.MCPLastUserCredentialInherit
		cases := []struct {
			name      string
			mode      schemas.MCPLastUserCredential
			provider  *fakeOAuth2Provider
			wantErr   error
			want      string
			wantCalls int // reads of the last sign-in
		}{
			{"working admin credential is used", enabled, &fakeOAuth2Provider{adminAccessToken: "admin-token", lastUserToken: "last-user-token"}, nil, "Bearer admin-token", 0},
			{"disabled keeps the dead-credential error", disabled, &fakeOAuth2Provider{adminAccessTokenErr: dead, lastUserToken: "last-user-token", globalOn: true}, dead, "", 0},
			{"inherit with the global setting off keeps the dead-credential error", inherit, &fakeOAuth2Provider{adminAccessTokenErr: dead, lastUserToken: "last-user-token"}, dead, "", 1},
			{"a transient failure is not papered over", enabled, &fakeOAuth2Provider{adminAccessTokenErr: transient, lastUserToken: "last-user-token"}, transient, "", 0},
			{"no caller signed in keeps the dead-credential error", enabled, &fakeOAuth2Provider{adminAccessTokenErr: dead}, dead, "", 1},
		}
		for _, tc := range cases {
			config := *baseConfig
			config.LastUserCredential = tc.mode
			headers, err := (&perUserOAuthResolver{provider: tc.provider}).AdminConnectionHeaders(context.Background(), &config)
			if tc.provider.lastUserCalls != tc.wantCalls {
				t.Errorf("%s: the last sign-in was read %d times, want %d", tc.name, tc.provider.lastUserCalls, tc.wantCalls)
			}
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Errorf("%s: err = %v, want it to wrap %v", tc.name, err, tc.wantErr)
				}
				continue
			}
			if err != nil {
				t.Errorf("%s: unexpected error: %v", tc.name, err)
				continue
			}
			if got := headers.Get("Authorization"); got != tc.want {
				t.Errorf("%s: Authorization = %q, want %q", tc.name, got, tc.want)
			}
		}
	})

	// A stand-in sign-in the MCP server rejects is followed by the one before it; nothing else is retried.
	t.Run("a rejected stand-in is followed by the sign-in before it", func(t *testing.T) {
		dead := fmt.Errorf("oauth token is not active: %w", schemas.ErrOAuth2TokenExpired)
		rejected, down := errors.New("401 unauthorized"), errors.New("connection refused")
		standIns := func() *fakeOAuth2Provider {
			return &fakeOAuth2Provider{adminAccessTokenErr: dead, lastUserToken: "newest", olderUserTokens: []string{"middle", "oldest"}, globalOn: true}
		}
		cases := []struct {
			name     string
			provider *fakeOAuth2Provider
			accept   string // the bearer the MCP server accepts
			failure  error  // what it answers every other bearer with
			wantErr  error
			want     []string
		}{
			{"the second sign-in is accepted", standIns(), "middle", rejected, nil, []string{"newest", "middle"}},
			{"every sign-in is rejected", standIns(), "", rejected, rejected, []string{"newest", "middle", "oldest"}},
			{"a failure that is not a rejection ends it", standIns(), "", down, down, []string{"newest"}},
			{"a rejected admin credential is not stood in for", &fakeOAuth2Provider{adminAccessToken: "admin", lastUserToken: "newest", globalOn: true}, "", rejected, rejected, []string{"admin"}},
		}
		for _, tc := range cases {
			var tried []string
			err := (&perUserOAuthResolver{provider: tc.provider}).TryAdminConnectionHeaders(context.Background(), baseConfig, func(h http.Header) (bool, error) {
				bearer := strings.TrimPrefix(h.Get("Authorization"), "Bearer ")
				tried = append(tried, bearer)
				if bearer == tc.accept {
					return false, nil
				}
				return tc.failure == rejected, tc.failure
			})
			if !errors.Is(err, tc.wantErr) {
				t.Errorf("%s: err = %v, want %v", tc.name, err, tc.wantErr)
			}
			if strings.Join(tried, ",") != strings.Join(tc.want, ",") {
				t.Errorf("%s: tried %v, want %v", tc.name, tried, tc.want)
			}
		}

		// A caller that stops waiting during a lookup gets the cancellation, before a rejection and after one.
		for name, cancelAt := range map[string]int{"before the first sign-in": 0, "after a rejected sign-in": 1} {
			ctx, cancel := context.WithCancel(context.Background())
			provider := standIns()
			provider.onLastUser = func(skip int) error {
				if skip < cancelAt {
					return nil
				}
				cancel()
				return ctx.Err()
			}
			err := (&perUserOAuthResolver{provider: provider}).TryAdminConnectionHeaders(ctx, baseConfig, func(http.Header) (bool, error) {
				return true, rejected
			})
			if !errors.Is(err, context.Canceled) {
				t.Errorf("cancelled %s: err = %v, want context.Canceled", name, err)
			}
		}

		// With nothing to try, the failure is the unresolved credential.
		err := (&perUserOAuthResolver{provider: &fakeOAuth2Provider{adminAccessTokenErr: dead}}).TryAdminConnectionHeaders(context.Background(), baseConfig, func(http.Header) (bool, error) {
			t.Error("try ran without a credential")
			return false, nil
		})
		if !errors.Is(err, schemas.ErrOAuth2TokenExpired) {
			t.Errorf("err = %v, want it to wrap the dead credential", err)
		}
	})

	t.Run("provider error propagates", func(t *testing.T) {
		providerErr := errors.New("admin token store unavailable")
		resolver := &perUserOAuthResolver{provider: &fakeOAuth2Provider{adminAccessTokenErr: providerErr}}

		_, err := resolver.AdminConnectionHeaders(context.Background(), baseConfig)
		if err == nil {
			t.Fatal("expected an error when the provider fails")
		}
		if !errors.Is(err, providerErr) {
			t.Errorf("expected error to wrap the provider error, got: %v", err)
		}
	})
}

func (f *fakeOAuth2Provider) GetClientCredentialsAccessToken(_ context.Context, _ *schemas.MCPClientConfig) (string, error) {
	return "", errors.New("not implemented")
}
