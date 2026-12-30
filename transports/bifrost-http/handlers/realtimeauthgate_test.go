package handlers

import (
	"context"
	bifrost "github.com/maximhq/bifrost/core"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/grant"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib/libtest"
	"github.com/valyala/fasthttp"
)

func newRealtimeGateContext(t *testing.T) (*schemas.BifrostContext, context.CancelFunc) {
	t.Helper()
	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	return ctx, cancel
}

// TestRefuseUnauthenticatedRealtime_AnonymousRefusedWhenEnforced is the reported bypass: an
// operator has turned on enforce_auth_on_inference, and a client presenting nothing at all
// opens a realtime session on the operator's provider key.
func TestRefuseUnauthenticatedRealtime_AnonymousRefusedWhenEnforced(t *testing.T) {
	ctx, cancel := newRealtimeGateContext(t)
	defer cancel()

	err := refuseUnauthenticatedRealtime(true, ctx, "")

	if err == nil {
		t.Fatal("expected an anonymous realtime connection to be refused when auth is enforced")
	}
	if err.StatusCode == nil || *err.StatusCode != 401 {
		t.Errorf("expected status 401, got %v", err.StatusCode)
	}
}

// TestRefuseUnauthenticatedRealtime_AnonymousAllowedWhenNotEnforced proves the gate follows the
// operator's own switch. With enforce_auth_on_inference off, realtime must stay exactly as open
// as /v1/chat/completions on the same deployment - this fix must not make realtime stricter than
// the rest of inference.
func TestRefuseUnauthenticatedRealtime_AnonymousAllowedWhenNotEnforced(t *testing.T) {
	ctx, cancel := newRealtimeGateContext(t)
	defer cancel()

	if err := refuseUnauthenticatedRealtime(false, ctx, ""); err != nil {
		t.Fatalf("expected an anonymous connection to be allowed when auth is not enforced, got %v", err)
	}
}

// TestRefuseUnauthenticatedRealtime_VirtualKeyAllowed proves a virtual-key caller is admitted.
// The credential is recorded the same way createBifrostContextFromHeaders records it at upgrade.
func TestRefuseUnauthenticatedRealtime_VirtualKeyAllowed(t *testing.T) {
	ctx, cancel := newRealtimeGateContext(t)
	defer cancel()
	ctx.SetValue(schemas.BifrostContextKeyVirtualKey, "sk-bf-test")
	lib.RecordCredential(ctx, grant.NewCredential(grant.CredentialVirtualKey, "sk-bf-test"))

	if err := refuseUnauthenticatedRealtime(true, ctx, ""); err != nil {
		t.Fatalf("expected a virtual-key caller to be admitted, got %v", err)
	}
}

// TestRefuseUnauthenticatedRealtime_MappedEphemeralTokenAllowed proves the documented browser
// flow still works. Admission depends on the credential shape, while mapping resolution happens
// later in the transport.
func TestRefuseUnauthenticatedRealtime_MappedEphemeralTokenAllowed(t *testing.T) {
	ctx, cancel := newRealtimeGateContext(t)
	defer cancel()

	if gateErr := refuseUnauthenticatedRealtime(true, ctx, "Bearer ek_test_token"); gateErr != nil {
		t.Fatalf("expected an ephemeral client secret to be admitted, got %v", gateErr)
	}
}

// TestRefuseUnauthenticatedRealtime_UnmappedBifrostPrefixedTokenAllowed keeps provider-issued
// credentials opaque. A provider may issue an ek_bf_ token too, so absence from Bifrost's mapping
// cannot establish that the credential is invalid. The provider makes that decision upstream.
func TestRefuseUnauthenticatedRealtime_UnmappedBifrostPrefixedTokenAllowed(t *testing.T) {
	ctx, cancel := newRealtimeGateContext(t)
	defer cancel()

	if gateErr := refuseUnauthenticatedRealtime(true, ctx, "Bearer ek_bf_external_token"); gateErr != nil {
		t.Fatalf("expected an unmapped ephemeral token to be passed upstream, got %v", gateErr)
	}
}

// TestRefuseUnauthenticatedRealtime_NonEphemeralBearerRefused proves an arbitrary bearer token
// that is neither a virtual key nor an ephemeral secret does not satisfy the gate. Without this
// the check would degrade to "sent an Authorization header".
func TestRefuseUnauthenticatedRealtime_NonEphemeralBearerRefused(t *testing.T) {
	ctx, cancel := newRealtimeGateContext(t)
	defer cancel()

	if gateErr := refuseUnauthenticatedRealtime(true, ctx, "Bearer sk-some-openai-key"); gateErr == nil {
		t.Fatal("expected a non-virtual-key, non-ephemeral bearer token to be refused")
	}
}

// TestRefuseUnauthenticatedRealtime_DirectKeyAllowed proves a direct provider key admits the
// connection. Governance's own first step counts it as authentication presented, and the gate
// must give the same answer rather than a stricter one of its own.
func TestRefuseUnauthenticatedRealtime_DirectKeyAllowed(t *testing.T) {
	ctx, cancel := newRealtimeGateContext(t)
	defer cancel()
	ctx.SetValue(schemas.BifrostContextKeyDirectKey, schemas.Key{Value: *schemas.NewSecretVar("sk-direct")})

	if gateErr := refuseUnauthenticatedRealtime(true, ctx, ""); gateErr != nil {
		t.Fatalf("expected a direct-key caller to be admitted, got %v", gateErr)
	}
}

// newRealtimeUpgradeRequest builds a well-formed WebSocket handshake for path, so that if the
// handler does reach the upgrader the upgrade succeeds and the response records 101. That is
// what lets the tests below tell "refused on the HTTP request" (401) apart from "upgraded and
// told in-band" (101), which is the whole distinction the admission gate exists to draw.
func newRealtimeUpgradeRequest(path string) *fasthttp.RequestCtx {
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetRequestURI(path)
	ctx.Request.Header.SetMethod(fasthttp.MethodGet)
	ctx.Request.Header.Set("Connection", "Upgrade")
	ctx.Request.Header.Set("Upgrade", "websocket")
	ctx.Request.Header.Set("Sec-WebSocket-Version", "13")
	ctx.Request.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	return ctx
}

// newRealtimeUpgradeHandler returns a realtime handler over a config with a live store and its
// shared tables, as LoadConfig builds one.
func newRealtimeUpgradeHandler(t *testing.T, enforceAuthOnInference bool) *WSRealtimeHandler {
	t.Helper()
	config := libtest.FileOnly(t, libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{EnforceAuthOnInference: enforceAuthOnInference}}), nil, nil)
	return &WSRealtimeHandler{config: config, handlerStore: config}
}

// TestWSRealtimeHandleUpgrade_AnonymousRefusedBeforeTargetResolution pins the gate's position in
// the WebSocket handler, not just its verdict. With auth enforced, an anonymous caller must be
// refused with a plain 401 on the HTTP request regardless of what else is wrong with it. If the
// target is resolved first, a request with a missing or malformed model is upgraded and answered
// in-band with a 400 before the gate ever runs, which both hands an anonymous caller a completed
// upgrade and lets them probe which models and paths the deployment accepts.
func TestWSRealtimeHandleUpgrade_AnonymousRefusedBeforeTargetResolution(t *testing.T) {
	SetLogger(&mockLogger{})
	ctx := newRealtimeUpgradeRequest("/v1/realtime") // no model: target resolution fails

	newRealtimeUpgradeHandler(t, true).handleUpgrade(ctx)

	if got := ctx.Response.StatusCode(); got != fasthttp.StatusUnauthorized {
		t.Fatalf("expected an anonymous upgrade with an unresolvable target to be refused with 401 before any upgrade, got %d", got)
	}
}

// TestWSRealtimeHandleUpgrade_TargetErrorStaysInBandWhenNotEnforced is the control for the test
// above: with auth not enforced, an unresolvable target must still take the existing path of a
// completed upgrade and an in-band error frame, so the reorder narrows nothing for open
// deployments.
func TestWSRealtimeHandleUpgrade_TargetErrorStaysInBandWhenNotEnforced(t *testing.T) {
	SetLogger(&mockLogger{})
	ctx := newRealtimeUpgradeRequest("/v1/realtime")

	newRealtimeUpgradeHandler(t, false).handleUpgrade(ctx)

	if got := ctx.Response.StatusCode(); got != fasthttp.StatusSwitchingProtocols {
		t.Fatalf("expected an open deployment to upgrade and report the target error in-band (101), got %d", got)
	}
}

// usableTestPermit is the smallest active, unexpired permit, so a test can put resolved access on
// a grant the way governance's ResolveAccess does.
type usableTestPermit struct{}

func (usableTestPermit) Type() string                              { return "virtual_key" }
func (usableTestPermit) ID() string                                { return "vk-1" }
func (usableTestPermit) Name() string                              { return "test" }
func (usableTestPermit) IsActive() bool                            { return true }
func (usableTestPermit) IsExpired() bool                           { return false }
func (usableTestPermit) ProviderPermits() []schemas.ProviderPermit { return nil }
func (usableTestPermit) MCPPermits() []schemas.MCPPermit           { return nil }
func (usableTestPermit) AgentPermits() []string                    { return nil }
func (usableTestPermit) AllowsAllProviders() bool                  { return true }
func (usableTestPermit) RelayPermits() []schemas.RelayPermit       { return nil }
func (usableTestPermit) Level() int                                { return 0 }

// newResolvedVirtualKeyContext is a context whose presented virtual key resolved to usable
// access, mirroring what the per-request pipeline leaves behind for a real key.
func newResolvedVirtualKeyContext(t *testing.T) (*schemas.BifrostContext, context.CancelFunc) {
	t.Helper()
	ctx, cancel := newRealtimeGateContext(t)
	ctx.SetValue(schemas.BifrostContextKeyVirtualKey, "sk-bf-valid")
	lib.RecordCredential(ctx, grant.NewCredential(grant.CredentialVirtualKey, "sk-bf-valid"))
	ctx.Grant().SetAccess(grant.NewAccess([]schemas.Permit{usableTestPermit{}}, "", nil, "", nil))
	return ctx, cancel
}

// TestRefuseUnresolvedRealtimeCredential_ForgedVirtualKeyRefused is the reported issue: a
// nonexistent sk-bf-* key passes the presence gate, and without this check the connection opens
// an upstream session on the operator's key before the first turn refuses it.
func TestRefuseUnresolvedRealtimeCredential_ForgedVirtualKeyRefused(t *testing.T) {
	ctx, cancel := newRealtimeGateContext(t)
	defer cancel()
	ctx.SetValue(schemas.BifrostContextKeyVirtualKey, "sk-bf-forged")
	lib.RecordCredential(ctx, grant.NewCredential(grant.CredentialVirtualKey, "sk-bf-forged"))
	// No access recorded: this is what the pipeline leaves behind for a key the store cannot
	// resolve.

	err := refuseUnresolvedRealtimeCredential(true, ctx, "sk-bf-forged", false)

	if err == nil {
		t.Fatal("expected a virtual key that resolved to nothing to be refused")
	}
	if err.StatusCode == nil || *err.StatusCode != 401 {
		t.Errorf("expected status 401, got %v", err.StatusCode)
	}
}

// TestRefuseUnresolvedRealtimeCredential_ResolvedVirtualKeyAdmitted proves a key that resolved to
// usable access passes: the check refuses forged keys, never valid ones.
func TestRefuseUnresolvedRealtimeCredential_ResolvedVirtualKeyAdmitted(t *testing.T) {
	ctx, cancel := newResolvedVirtualKeyContext(t)
	defer cancel()

	if err := refuseUnresolvedRealtimeCredential(true, ctx, "sk-bf-valid", false); err != nil {
		t.Fatalf("expected a resolved virtual key to be admitted, got %v", err)
	}
}

// TestRefuseUnresolvedRealtimeCredential_EphemeralTokenExempt keeps ephemeral client secrets
// provider-validated. Bifrost may not have minted the token, so no local resolution can exist and
// its absence proves nothing.
func TestRefuseUnresolvedRealtimeCredential_EphemeralTokenExempt(t *testing.T) {
	ctx, cancel := newRealtimeGateContext(t)
	defer cancel()

	if err := refuseUnresolvedRealtimeCredential(true, ctx, "ek_bf_external_token", false); err != nil {
		t.Fatalf("expected an ephemeral token to skip local resolution, got %v", err)
	}
}

// TestRefuseUnresolvedRealtimeCredential_MappedEphemeralTokenNotExempt closes the revocation
// window: a Bifrost-minted token's mapping restores its virtual key before the pipeline runs, so
// that key is locally resolvable and must still resolve. A mapped token whose key was revoked
// after minting is refused at admission rather than at the first turn.
func TestRefuseUnresolvedRealtimeCredential_MappedEphemeralTokenNotExempt(t *testing.T) {
	ctx, cancel := newRealtimeGateContext(t)
	defer cancel()
	ctx.SetValue(schemas.BifrostContextKeyVirtualKey, "sk-bf-revoked")
	lib.RecordCredential(ctx, grant.NewCredential(grant.CredentialVirtualKey, "sk-bf-revoked"))
	// No access recorded: the pipeline could not resolve the mapping's virtual key.

	err := refuseUnresolvedRealtimeCredential(true, ctx, "ek_bf_mapped_token", true)

	if err == nil {
		t.Fatal("expected a mapped token with an unresolved virtual key to be refused")
	}
	if err.StatusCode == nil || *err.StatusCode != 401 {
		t.Errorf("expected status 401, got %v", err.StatusCode)
	}
}

// TestRefuseUnresolvedRealtimeCredential_ProviderTokenOnlyMappingExempt keeps a mapping that
// carries no virtual key (minted on an open deployment or with a direct provider key) on the
// unmapped contract: nothing locally resolvable was restored, so the provider stays authoritative
// and enforcement must not refuse a token Bifrost itself minted. Callers express this by passing
// mappedVirtualKey=false for such mappings.
func TestRefuseUnresolvedRealtimeCredential_ProviderTokenOnlyMappingExempt(t *testing.T) {
	ctx, cancel := newRealtimeGateContext(t)
	defer cancel()
	// The ek_bf_ value itself settled as a credential-shaped header value; no access can exist.
	ctx.SetValue(schemas.BifrostContextKeyVirtualKey, "ek_bf_provider_only_token")
	lib.RecordCredential(ctx, grant.NewCredential(grant.CredentialVirtualKey, "ek_bf_provider_only_token"))

	if err := refuseUnresolvedRealtimeCredential(true, ctx, "ek_bf_provider_only_token", false); err != nil {
		t.Fatalf("expected a provider-token-only mapped token to be admitted, got %v", err)
	}
}

// TestRefuseUnresolvedRealtimeCredential_DirectKeyAdmitted proves a direct provider key passes.
// It resolves to nothing by design, and refusing it for that would close direct-key realtime.
func TestRefuseUnresolvedRealtimeCredential_DirectKeyAdmitted(t *testing.T) {
	ctx, cancel := newRealtimeGateContext(t)
	defer cancel()
	ctx.SetValue(schemas.BifrostContextKeyDirectKey, schemas.Key{Value: *schemas.NewSecretVar("sk-direct")})

	if err := refuseUnresolvedRealtimeCredential(true, ctx, "sk-direct", false); err != nil {
		t.Fatalf("expected a direct-key caller to be admitted, got %v", err)
	}
}

// TestRefuseUnresolvedRealtimeCredential_NotEnforcedAllowsEverything follows the operator's
// switch, like the presence gate: an open deployment stays exactly as open as the rest of
// inference.
func TestRefuseUnresolvedRealtimeCredential_NotEnforcedAllowsEverything(t *testing.T) {
	ctx, cancel := newRealtimeGateContext(t)
	defer cancel()
	ctx.SetValue(schemas.BifrostContextKeyVirtualKey, "sk-bf-forged")
	lib.RecordCredential(ctx, grant.NewCredential(grant.CredentialVirtualKey, "sk-bf-forged"))

	if err := refuseUnresolvedRealtimeCredential(false, ctx, "sk-bf-forged", false); err != nil {
		t.Fatalf("expected an open deployment to admit an unresolved credential, got %v", err)
	}
}

// modelLimitedTestPermit is a usable permit that grants one model on one provider and nothing
// else, openai/gpt-realtime unless set, so a test can ask for a model or a provider the key was not
// given.
type modelLimitedTestPermit struct {
	usableTestPermit
	keyIDs   schemas.WhiteList
	provider schemas.ModelProvider
	model    string
}

func (modelLimitedTestPermit) AllowsAllProviders() bool { return false }
func (p modelLimitedTestPermit) ProviderPermits() []schemas.ProviderPermit {
	provider, model := p.provider, p.model
	if provider == "" {
		provider, model = schemas.OpenAI, "gpt-realtime"
	}
	if p.keyIDs == nil {
		p.keyIDs = schemas.WhiteList{"*"}
	}
	return []schemas.ProviderPermit{{
		Provider:      string(provider),
		AllowedModels: schemas.WhiteList{model},
		KeyIDs:        p.keyIDs,
	}}
}

// newModelLimitedVirtualKeyContext is a context whose virtual key resolved to access granting only
// openai/gpt-realtime.
func newModelLimitedVirtualKeyContext(t *testing.T) (*schemas.BifrostContext, context.CancelFunc) {
	t.Helper()
	ctx, cancel := newRealtimeGateContext(t)
	ctx.SetValue(schemas.BifrostContextKeyVirtualKey, "sk-bf-limited")
	lib.RecordCredential(ctx, grant.NewCredential(grant.CredentialVirtualKey, "sk-bf-limited"))
	ctx.Grant().SetAccess(grant.NewAccess([]schemas.Permit{modelLimitedTestPermit{}}, "", nil, "", nil))
	return ctx, cancel
}

func TestRealtimeAdmissionCarriesProviderKeyRestriction(t *testing.T) {
	ctx, cancel := newModelLimitedVirtualKeyContext(t)
	defer cancel()
	permit := modelLimitedTestPermit{provider: schemas.Gnani, model: "prisma-v3.0", keyIDs: schemas.WhiteList{"selected"}}
	ctx.Grant().SetAccess(grant.NewAccess([]schemas.Permit{permit}, "", nil, "", nil))
	if err := refuseUngrantedRealtimeModel(ctx, &lib.Config{}, permit.provider, permit.model); err != nil {
		t.Fatal(err)
	}
	values := snapshotRealtimeMiddlewareValuesWithContext(&fasthttp.RequestCtx{}, ctx)
	session, closeSession := newRealtimeGateContext(t)
	defer closeSession()
	applyRealtimeMiddlewareValues(session, values)
	ids, ok := session.Value(schemas.BifrostContextKeyGovernanceIncludeOnlyKeys).([]string)
	if !ok || len(ids) != 1 || ids[0] != "selected" {
		t.Fatalf("session key restriction = %v, want [selected]", ids)
	}
}

// TestRefuseUngrantedRealtimeModel checks the third admission question: a key may open a realtime
// session only on a provider and model its access grants, refused with governance's own 403 before
// a provider key is selected or an upstream session opens. A caller with no recorded access (a
// direct provider key, or an open deployment with no key) is not narrowed here, as governance
// does not narrow it per turn either.
func TestRefuseUngrantedRealtimeModel(t *testing.T) {
	for _, tc := range []struct {
		name      string
		provider  schemas.ModelProvider
		model     string
		wantType  schemas.ErrorType
		wantAdmit bool
	}{
		{name: "granted model", provider: schemas.OpenAI, model: "gpt-realtime", wantAdmit: true},
		{name: "model not granted", provider: schemas.OpenAI, model: "gpt-realtime-mini", wantType: schemas.ErrorTypePolicyModelBlocked},
		{name: "provider not granted", provider: schemas.Azure, model: "gpt-realtime", wantType: schemas.ErrorTypePolicyProviderBlocked},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := newModelLimitedVirtualKeyContext(t)
			defer cancel()

			err := refuseUngrantedRealtimeModel(ctx, &lib.Config{}, tc.provider, tc.model)

			if tc.wantAdmit {
				if err != nil {
					t.Fatalf("expected %s/%s to be admitted, got %v", tc.provider, tc.model, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected %s/%s to be refused before the upstream session opens", tc.provider, tc.model)
			}
			if err.StatusCode == nil || *err.StatusCode != 403 {
				t.Errorf("expected status 403, got %v", err.StatusCode)
			}
			if err.Error == nil || err.Error.Type == nil || *err.Error.Type != string(tc.wantType) {
				t.Errorf("expected error type %q, got %+v", tc.wantType, err.Error)
			}
		})
	}

	t.Run("no recorded access", func(t *testing.T) {
		ctx, cancel := newRealtimeGateContext(t)
		defer cancel()
		ctx.SetValue(schemas.BifrostContextKeyDirectKey, schemas.Key{Value: *schemas.NewSecretVar("sk-direct")})
		if err := refuseUngrantedRealtimeModel(ctx, &lib.Config{}, schemas.OpenAI, "gpt-realtime-mini"); err != nil {
			t.Fatalf("expected a caller with no recorded access to be admitted, got %v", err)
		}
	})
}

// TestWSRealtimeHandleUpgrade_UngrantedModelRefusedBeforeUpgrade pins the model question's place in
// the WebSocket handler: a key whose access does not grant the requested model is refused with
// governance's 403 on the HTTP request, never upgraded, so no upstream session opens for it.
func TestWSRealtimeHandleUpgrade_UngrantedModelRefusedBeforeUpgrade(t *testing.T) {
	SetLogger(&mockLogger{})
	client, err := bifrost.Init(context.Background(), schemas.BifrostConfig{
		Account:    geminiLiveAccount{baseURL: "http://127.0.0.1:1"},
		LLMPlugins: []schemas.LLMPlugin{modelLimitingRecorder{liveTurnRecorder: &liveTurnRecorder{}, provider: schemas.OpenAI, model: "gpt-realtime"}},
		Logger:     bifrost.NewDefaultLogger(schemas.LogLevelError),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Shutdown)
	handler := newRealtimeUpgradeHandler(t, false)
	handler.client = client

	ctx := newRealtimeUpgradeRequest("/v1/realtime?model=openai/gpt-realtime-mini")
	handler.handleUpgrade(ctx)

	if got := ctx.Response.StatusCode(); got != fasthttp.StatusForbidden {
		t.Fatalf("expected a model the key was not granted to be refused with 403 before any upgrade, got %d", got)
	}
}
