package callercreds

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
)

// fakeOAuthProvider implements schemas.OAuth2Provider for the per-user methods the resolver calls,
// recording the targets it was asked about.
type fakeOAuthProvider struct {
	schemas.OAuth2Provider
	token        string
	tokenErr     error
	authorizeURL string
	gotTargets   []schemas.CredentialTarget
	gotModes     []schemas.MCPAuthMode
	refreshed    []schemas.CredentialTarget
}

func (f *fakeOAuthProvider) GetUserAccessTokenByMode(_ context.Context, mode schemas.MCPAuthMode, _ string, target schemas.CredentialTarget) (string, error) {
	f.gotTargets = append(f.gotTargets, target)
	f.gotModes = append(f.gotModes, mode)
	return f.token, f.tokenErr
}

func (f *fakeOAuthProvider) InitiateUserOAuthFlow(_ context.Context, _ string, target schemas.CredentialTarget, _ string, _ schemas.MCPAuthMode, _ string, _ string) (*schemas.OAuth2FlowInitiation, string, error) {
	f.gotTargets = append(f.gotTargets, target)
	return &schemas.OAuth2FlowInitiation{AuthorizeURL: f.authorizeURL}, "flow-1", nil
}

func (f *fakeOAuthProvider) ForceRefreshUserAccessToken(_ *schemas.BifrostContext, target schemas.CredentialTarget) error {
	f.refreshed = append(f.refreshed, target)
	return nil
}

// fakeHeadersProvider implements schemas.MCPHeadersProvider, recording the targets it was asked about.
type fakeHeadersProvider struct {
	cred       *schemas.MCPHeadersUserCredential
	credErr    error
	gotTargets []schemas.CredentialTarget
}

func (f *fakeHeadersProvider) GetCredentialByMode(_ context.Context, _ schemas.MCPAuthMode, _ string, target schemas.CredentialTarget) (*schemas.MCPHeadersUserCredential, error) {
	f.gotTargets = append(f.gotTargets, target)
	if f.credErr != nil {
		return nil, f.credErr
	}
	if f.cred == nil {
		return nil, schemas.ErrHeadersCredentialNotFound
	}
	return f.cred, nil
}

func (f *fakeHeadersProvider) UpsertCredential(context.Context, *schemas.MCPHeadersUserCredential) error {
	return errors.New("not implemented")
}

func (f *fakeHeadersProvider) DeleteCredential(context.Context, string) error {
	return errors.New("not implemented")
}

func (f *fakeHeadersProvider) InitiateUserSubmissionFlow(_ context.Context, _ schemas.MCPAuthMode, _ string, target schemas.CredentialTarget, baseURL string) (*schemas.MCPHeadersFlowInitiation, error) {
	f.gotTargets = append(f.gotTargets, target)
	return &schemas.MCPHeadersFlowInitiation{FlowID: "hflow-1", FrontendURL: baseURL + "/submit"}, nil
}

// relayTarget is a per-user target that accepts users and virtual keys only.
func relayTarget() schemas.CredentialTarget {
	return schemas.CredentialTarget{
		Kind:              schemas.CredentialTargetRelay,
		ID:                "billing",
		Name:              "billing",
		OauthConfigID:     "cfg-1",
		PerUserHeaderKeys: []string{"x-api-key"},
		AllowedModes:      []schemas.MCPAuthMode{schemas.MCPAuthModeUser, schemas.MCPAuthModeVK},
	}
}

// callerContext returns a context carrying the given identities and a callback base URL.
func callerContext(vkID, sessionID string) *schemas.BifrostContext {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyMCPCallbackBaseURL, "https://bifrost.test/")
	if vkID != "" {
		ctx.SetValue(schemas.BifrostContextKeyGovernanceVirtualKeyID, vkID)
	}
	if sessionID != "" {
		ctx.SetValue(schemas.BifrostContextKeyMCPSessionID, sessionID)
	}
	return ctx
}

func TestOAuthResolverSendsTheCallersTokenForTheTarget(t *testing.T) {
	provider := &fakeOAuthProvider{token: "caller-token"}
	headers, err := NewOAuthResolver(provider).ConnectionHeaders(callerContext("vk-1", ""), relayTarget())
	if err != nil {
		t.Fatalf("ConnectionHeaders: %v", err)
	}
	if got := headers.Get("Authorization"); got != "Bearer caller-token" {
		t.Fatalf("Authorization = %q, want the caller's token", got)
	}
	if len(provider.gotTargets) != 1 || provider.gotTargets[0].Kind != schemas.CredentialTargetRelay || provider.gotModes[0] != schemas.MCPAuthModeVK {
		t.Fatalf("lookup went to %+v in modes %v, want the relay target in vk mode", provider.gotTargets, provider.gotModes)
	}
}

func TestOAuthResolverAsksACallerWithNoTokenToSignInToTheTarget(t *testing.T) {
	for _, tokenErr := range []error{schemas.ErrOAuth2TokenNotFound, schemas.ErrOAuth2TokenExpired} {
		provider := &fakeOAuthProvider{tokenErr: tokenErr, authorizeURL: "https://bifrost.test/workspace/mcp-sessions/auth?flow=flow-1"}
		_, err := NewOAuthResolver(provider).ConnectionHeaders(callerContext("vk-1", ""), relayTarget())
		var authRequired *schemas.CallerAuthRequiredError
		if !errors.As(err, &authRequired) {
			t.Fatalf("err = %v, want a CallerAuthRequiredError", err)
		}
		if authRequired.Kind != schemas.MCPAuthRequiredKindOAuth || authRequired.AuthorizeURL != provider.authorizeURL || authRequired.SessionID != "flow-1" {
			t.Fatalf("auth required = %+v", authRequired)
		}
		if authRequired.Target.Kind != schemas.CredentialTargetRelay || authRequired.Target.ID != "billing" {
			t.Fatalf("auth required names target %+v, want the relay", authRequired.Target)
		}
		if !strings.Contains(authRequired.Message, provider.authorizeURL) {
			t.Fatalf("message %q must carry the URL", authRequired.Message)
		}
		if provider.gotTargets[1].Kind != schemas.CredentialTargetRelay {
			t.Fatalf("flow started for %+v, want the relay", provider.gotTargets[1])
		}
	}
}

func TestOAuthResolverRefusesACallerWithNoIdentityTheTargetAccepts(t *testing.T) {
	provider := &fakeOAuthProvider{token: "unused"}
	_, err := NewOAuthResolver(provider).ConnectionHeaders(callerContext("", "sess-1"), relayTarget())
	if err == nil || !strings.Contains(err.Error(), "sign in, or send a Virtual Key") {
		t.Fatalf("err = %v, want the sign-in refusal", err)
	}
	if strings.Contains(err.Error(), "x-bf-mcp-session-id") {
		t.Fatalf("a target that refuses session callers must not suggest the session header: %v", err)
	}
	if len(provider.gotTargets) != 0 {
		t.Fatalf("no credential may be read without an accepted identity, got %+v", provider.gotTargets)
	}

	mcp := schemas.CredentialTarget{Kind: schemas.CredentialTargetMCPClient, ID: "c1", Name: "github",
		AllowedModes: []schemas.MCPAuthMode{schemas.MCPAuthModeUser, schemas.MCPAuthModeVK, schemas.MCPAuthModeSession}}
	_, err = NewOAuthResolver(provider).ConnectionHeaders(callerContext("", ""), mcp)
	want := "per-user OAuth for github requires an identity: send a Virtual Key (x-bf-vk), authenticate as a user, or set x-bf-mcp-session-id"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("err = %v, want %q", err, want)
	}
}

func TestOAuthResolverForceRefreshesTheTargetsToken(t *testing.T) {
	provider := &fakeOAuthProvider{}
	if err := NewOAuthResolver(provider).ForceRefresh(callerContext("vk-1", ""), relayTarget()); err != nil {
		t.Fatalf("ForceRefresh: %v", err)
	}
	if len(provider.refreshed) != 1 || provider.refreshed[0].Kind != schemas.CredentialTargetRelay {
		t.Fatalf("refreshed %+v, want the relay", provider.refreshed)
	}
	if err := NewOAuthResolver(nil).ForceRefresh(callerContext("vk-1", ""), relayTarget()); err == nil {
		t.Fatal("a resolver without a provider must refuse")
	}
}

func TestHeadersResolverSendsOnlyTheDeclaredValues(t *testing.T) {
	provider := &fakeHeadersProvider{cred: &schemas.MCPHeadersUserCredential{
		Headers: map[string]string{"x-api-key": "secret", "x-stale": "dropped"},
	}}
	headers, err := NewHeadersResolver(provider).ConnectionHeaders(callerContext("vk-1", ""), relayTarget())
	if err != nil {
		t.Fatalf("ConnectionHeaders: %v", err)
	}
	if headers.Get("X-Api-Key") != "secret" || headers.Get("X-Stale") != "" {
		t.Fatalf("headers = %v, want only the declared key", headers)
	}
	if provider.gotTargets[0].Kind != schemas.CredentialTargetRelay {
		t.Fatalf("lookup went to %+v, want the relay", provider.gotTargets[0])
	}
}

func TestHeadersResolverAsksForASubmissionWhenValuesAreMissing(t *testing.T) {
	for name, provider := range map[string]*fakeHeadersProvider{
		"no credential":       {},
		"needs update":        {credErr: schemas.ErrHeadersCredentialNeedsUpdate},
		"missing a known key": {cred: &schemas.MCPHeadersUserCredential{Headers: map[string]string{"x-other": "v"}}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := NewHeadersResolver(provider).ConnectionHeaders(callerContext("vk-1", ""), relayTarget())
			var authRequired *schemas.CallerAuthRequiredError
			if !errors.As(err, &authRequired) {
				t.Fatalf("err = %v, want a CallerAuthRequiredError", err)
			}
			if authRequired.Kind != schemas.MCPAuthRequiredKindHeaders || authRequired.SubmitURL != "https://bifrost.test/submit" || authRequired.SessionID != "hflow-1" {
				t.Fatalf("auth required = %+v", authRequired)
			}
			if len(authRequired.RequiredHeaderKeys) != 1 || authRequired.RequiredHeaderKeys[0] != "x-api-key" {
				t.Fatalf("required keys = %v", authRequired.RequiredHeaderKeys)
			}
			if last := provider.gotTargets[len(provider.gotTargets)-1]; last.Kind != schemas.CredentialTargetRelay {
				t.Fatalf("flow started for %+v, want the relay", last)
			}
		})
	}
}

func TestCallerAuthRequiredErrorToMCPKeepsTheMCPShape(t *testing.T) {
	target := schemas.CredentialTarget{Kind: schemas.CredentialTargetMCPClient, ID: "c1", Name: "github"}
	oauth := (&schemas.CallerAuthRequiredError{Target: target, Kind: schemas.MCPAuthRequiredKindOAuth,
		AuthorizeURL: "https://a", SessionID: "f1", Message: "m"}).ToMCP([]string{"x-admin"})
	if oauth.MCPClientID != "c1" || oauth.MCPClientName != "github" || oauth.AuthorizeURL != "https://a" || oauth.SessionID != "f1" ||
		oauth.Message != "m" || oauth.SubmitURL != "" || oauth.AdminHeaderKeys != nil || oauth.RequiredHeaderKeys != nil {
		t.Fatalf("oauth = %+v", oauth)
	}
	headers := (&schemas.CallerAuthRequiredError{Target: target, Kind: schemas.MCPAuthRequiredKindHeaders,
		SubmitURL: "https://s", SessionID: "h1", RequiredHeaderKeys: []string{"x-k"}, Message: "m"}).ToMCP([]string{"x-admin"})
	if headers.SubmitURL != "https://s" || headers.AuthorizeURL != "" || headers.RequiredHeaderKeys[0] != "x-k" || headers.AdminHeaderKeys[0] != "x-admin" {
		t.Fatalf("headers = %+v", headers)
	}
}

func TestHeaderValuesAndMissingHeaderKeys(t *testing.T) {
	stored := map[string]string{"a": "1", "b": ""}
	if missing := MissingHeaderKeys([]string{"a", "b", "c"}, stored); strings.Join(missing, ",") != "b,c" {
		t.Fatalf("missing = %v", missing)
	}
	if got := HeaderValues([]string{"a", "b"}, stored); len(got) != 1 || got.Get("A") != "1" {
		t.Fatalf("values = %v", got)
	}
	if missing := MissingHeaderKeys([]string{"a"}, nil); len(missing) != 1 {
		t.Fatalf("missing with nothing stored = %v", missing)
	}
}
