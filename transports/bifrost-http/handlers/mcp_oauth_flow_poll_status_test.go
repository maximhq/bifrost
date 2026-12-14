package handlers

import (
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/valyala/fasthttp"
)

// TestResolveOAuthFlowPollStatus pins what a reauthorize poll must report.
// The dashboard dialog polls /api/oauth/config/{id}/status every couple of
// seconds after opening the consent popup, and closes the popup the moment
// it reads "authorized". A reauthorizing client's oauth_configs row has been
// "authorized" since its original bootstrap and never regresses, so a poll
// that only read the config status would close the popup on its first tick,
// before the admin had signed in upstream. With the flow row folded in, the
// poll stays "pending" until the callback actually completes the flow.
func TestResolveOAuthFlowPollStatus(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	future := now.Add(10 * time.Minute)
	past := now.Add(-time.Minute)

	tests := []struct {
		name         string
		flow         *tables.TableMCPOauthFlow
		configStatus string
		want         string
	}{
		{
			name:         "reauthorize in flight: pending flow beats the config's stale authorized",
			flow:         &tables.TableMCPOauthFlow{Status: "pending", ExpiresAt: future},
			configStatus: "authorized",
			want:         "pending",
		},
		{
			name:         "callback being processed (claiming) is still pending",
			flow:         &tables.TableMCPOauthFlow{Status: "claiming", ExpiresAt: future},
			configStatus: "authorized",
			want:         "pending",
		},
		{
			name:         "pending flow past its deadline: the callback never came",
			flow:         &tables.TableMCPOauthFlow{Status: "pending", ExpiresAt: past},
			configStatus: "authorized",
			want:         "expired",
		},
		{
			name:         "upstream denied or errored before redirecting back",
			flow:         &tables.TableMCPOauthFlow{Status: "failed", ExpiresAt: future},
			configStatus: "authorized",
			want:         "failed",
		},
		{
			name:         "flow cleaned up by a successful completion: config says authorized",
			flow:         nil,
			configStatus: "authorized",
			want:         "authorized",
		},
		{
			name:         "flow cleaned up by a failed token exchange: config says failed",
			flow:         nil,
			configStatus: "failed",
			want:         "failed",
		},
		{
			name:         "flow gone while the config never left pending: swept bootstrap, not something to wait on",
			flow:         nil,
			configStatus: "pending",
			want:         "expired",
		},
		{
			name:         "bootstrap flow still pending reads pending regardless of config",
			flow:         &tables.TableMCPOauthFlow{Status: "pending", ExpiresAt: future},
			configStatus: "pending",
			want:         "pending",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := resolveOAuthFlowPollStatus(tt.flow, tt.configStatus, now)
			if got != tt.want {
				t.Errorf("resolveOAuthFlowPollStatus(%+v, %q, %v) = %q, want %q", tt.flow, tt.configStatus, now, got, tt.want)
			}
		})
	}
}

// TestPerUserCallbackRedirect_BasePath pins that the post-callback Location
// lands back under server.base_path, and is unchanged at the domain root.
func TestPerUserCallbackRedirect_BasePath(t *testing.T) {
	ctx := &fasthttp.RequestCtx{}
	if got := perUserCallbackRedirect(ctx, nil, "", true, "", schemas.UpstreamRef{}); got != "/workspace/mcp-sessions/auth-success" {
		t.Fatalf("redirect without base path = %q", got)
	}

	lib.SetBasePath("/bifrost")
	t.Cleanup(func() { lib.SetBasePath("") })
	if got := perUserCallbackRedirect(ctx, nil, "", true, "", schemas.UpstreamRef{}); got != "/bifrost/workspace/mcp-sessions/auth-success" {
		t.Fatalf("success redirect = %q", got)
	}
	if got := perUserCallbackRedirect(ctx, nil, "denied", false, "", schemas.UpstreamRef{}); got != "/bifrost/workspace/mcp-sessions/auth-failed?error=denied" {
		t.Fatalf("failure redirect = %q", got)
	}
}

// TestPerUserCallbackRedirect_ByUpstreamKind pins where a per-user sign-in
// lands for each upstream kind: Home names the MCP client or the agent on its
// own tab, and a visitor without a dashboard session lands on the shared
// sign-in result pages whatever the upstream.
func TestPerUserCallbackRedirect_ByUpstreamKind(t *testing.T) {
	ctx := &fasthttp.RequestCtx{}
	cases := []struct {
		name     string
		msg      string
		success  bool
		origin   string
		upstream schemas.UpstreamRef
		want     string
	}{
		{"mcp from home", "", true, tables.MCPOauthFlowOriginHome, schemas.MCPClientRef("mcp-1"), "/workspace/home?tab=access&sign_in=connected&mcp_client_id=mcp-1"},
		{"agent from home", "", true, tables.MCPOauthFlowOriginHome, schemas.AgentRef("github prod"), "/workspace/home?tab=access&sign_in=connected&agent=github+prod"},
		{"agent failed from home", "denied", false, tables.MCPOauthFlowOriginHome, schemas.AgentRef("gh"), "/workspace/home?tab=access&sign_in=failed&agent=gh&error=denied"},
		{"agent without a session", "", true, "", schemas.AgentRef("gh"), "/workspace/mcp-sessions/auth-success?kind=agent"},
		{"agent failed without a session", "denied", false, "", schemas.AgentRef("gh"), "/workspace/mcp-sessions/auth-failed?error=denied&kind=agent"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := perUserCallbackRedirect(ctx, nil, tc.msg, tc.success, tc.origin, tc.upstream); got != tc.want {
				t.Fatalf("redirect = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestPerUserCallbackRedirect_SignedInAgentSignInLandsOnConnections pins that a
// visitor with a dashboard session who signed in to an agent lands back on the
// Agent Gateway connections list, under server.base_path when one is set.
func TestPerUserCallbackRedirect_SignedInAgentSignInLandsOnConnections(t *testing.T) {
	SetLogger(&mockLogger{})
	store := &cookieOriginSessionStore{}
	signedIn := func() *fasthttp.RequestCtx {
		ctx := &fasthttp.RequestCtx{}
		ctx.Request.Header.SetCookie("token", "admin-session")
		return ctx
	}
	for _, basePath := range []string{"", "/bifrost"} {
		t.Run("base path "+basePath, func(t *testing.T) {
			lib.SetBasePath(basePath)
			t.Cleanup(func() { lib.SetBasePath("") })
			if got, want := perUserCallbackRedirect(signedIn(), store, "", true, "", schemas.AgentRef("gh")), basePath+"/workspace/agent-gateway/connections?completed=1"; got != want {
				t.Fatalf("success redirect = %q, want %q", got, want)
			}
			if got, want := perUserCallbackRedirect(signedIn(), store, "access denied", false, "", schemas.AgentRef("gh")), basePath+"/workspace/agent-gateway/connections?error=access+denied"; got != want {
				t.Fatalf("failure redirect = %q, want %q", got, want)
			}
		})
	}
}
