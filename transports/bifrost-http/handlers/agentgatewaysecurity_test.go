package handlers

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib/libtest"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// TestAgentGatewayBypassedCredentialOrigins verifies permission changes stop before any manager call.
func TestAgentGatewayBypassedCredentialOrigins(t *testing.T) {
	for _, operation := range []string{"create", "update"} {
		t.Run(operation, func(t *testing.T) {
			h := &AgentGatewayHandler{}
			ctx := &fasthttp.RequestCtx{}
			ctx.SetUserValue(schemas.BifrostContextKeyAuthBypassed, true)
			ctx.Request.SetBodyString(`{"name":"fixture","credential_origins":["https://runtime.example.com"]}`)
			if operation == "create" {
				h.create(ctx)
			} else {
				h.update(ctx)
			}
			require.Equal(t, fasthttp.StatusForbidden, ctx.Response.StatusCode())
		})
	}
}

// TestAgentGatewayReplacementCredentialOrigins preserves operator permissions on bypassed replacements:
// a bypassed replacement writes the stored origins back, and one that names others is refused before
// anything is written.
func TestAgentGatewayReplacementCredentialOrigins(t *testing.T) {
	for _, bypassed := range []bool{false, true} {
		for _, field := range []string{"", `,"credential_origins":[]`, `,"credential_origins":["https://replacement.example.com"]`} {
			t.Run(fmt.Sprintf("bypassed=%t/field=%s", bypassed, field), func(t *testing.T) {
				origins := []string{"https://runtime.example.com"}
				config := libtest.Config(t, nil, nil)
				now := time.Now().UTC()
				require.NoError(t, config.ConfigStore.CreateAgentRegistration(context.Background(), &schemas.AgentRegistration{Name: "fixture", AgentCardURL: "https://agent.example.com/card", CredentialOrigins: origins, CreatedAt: now, UpdatedAt: now}))
				manager := newAgentTestClient(t, config, schemas.AgentsConfig{})
				recorder := &liveAgentManager{config: config, runtime: manager}
				h, err := NewAgentGatewayHandler(recorder, config, pricingOverrideTestGovernanceManager{})
				require.NoError(t, err)
				ctx := &fasthttp.RequestCtx{}
				ctx.SetUserValue("name", "fixture")
				ctx.SetUserValue(schemas.BifrostContextKeyAuthBypassed, bypassed)
				ctx.Request.SetBodyString(`{"agent_card_url":"https://agent.example.com/card","enabled":false` + field + `}`)
				h.update(ctx)
				stored, err := config.ConfigStore.GetAgentRegistration(context.Background(), "fixture")
				require.NoError(t, err)
				if bypassed && field == `,"credential_origins":["https://replacement.example.com"]` {
					require.Equal(t, fasthttp.StatusForbidden, ctx.Response.StatusCode())
					require.Empty(t, recorder.reloads)
					require.Equal(t, origins, stored.CredentialOrigins, "a refused replacement writes nothing")
					return
				}
				require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
				require.Equal(t, []string{"fixture"}, recorder.reloads)
				if bypassed {
					require.Equal(t, origins, stored.CredentialOrigins)
				} else if field == `,"credential_origins":["https://replacement.example.com"]` {
					require.Equal(t, []string{"https://replacement.example.com"}, stored.CredentialOrigins)
				} else {
					require.Empty(t, stored.CredentialOrigins)
				}
			})
		}
	}
}

// TestAgentGatewayPublicPolicyComesFromAuthentication verifies JSON cannot override the server-owned policy.
func TestAgentGatewayPublicPolicyComesFromAuthentication(t *testing.T) {
	for _, bypassed := range []bool{false, true} {
		t.Run(fmt.Sprint(bypassed), func(t *testing.T) {
			config := libtest.Config(t, nil, nil)
			manager := newAgentTestClient(t, config, schemas.AgentsConfig{})
			h, err := NewAgentGatewayHandler(&liveAgentManager{config: config, runtime: manager}, config, pricingOverrideTestGovernanceManager{})
			require.NoError(t, err)
			ctx := &fasthttp.RequestCtx{}
			ctx.SetUserValue(schemas.BifrostContextKeyAuthBypassed, bypassed)
			ctx.Request.SetBodyString(fmt.Sprintf(`{"name":"fixture","agent_card_url":"https://agent.example.com/card","enabled":false,"require_public_target":%t}`, !bypassed))
			h.create(ctx)
			require.Equal(t, fasthttp.StatusCreated, ctx.Response.StatusCode(), string(ctx.Response.Body()))
			stored, err := config.ConfigStore.GetAgentRegistration(context.Background(), "fixture")
			require.NoError(t, err)
			require.Equal(t, bypassed, stored.RequirePublicTarget)
		})
	}
}

// TestAgentGatewayBypassedSecretReferences rejects operator-owned credentials on each management entry point.
func TestAgentGatewayBypassedSecretReferences(t *testing.T) {
	for _, reference := range []string{"env.AGENT_SECRET", "vault.agent-secret", "<REDACTED>"} {
		for _, operation := range []string{"create", "update", "inspect"} {
			t.Run(operation+"/"+reference, func(t *testing.T) {
				h := &AgentGatewayHandler{}
				ctx := &fasthttp.RequestCtx{}
				ctx.SetUserValue(schemas.BifrostContextKeyAuthBypassed, true)
				ctx.Request.SetBodyString(fmt.Sprintf(`{"name":"fixture","agent_card_url":"https://agent.example.com/card","discovery_auth":{"type":"headers","headers":{"Authorization":%q}}}`, reference))
				switch operation {
				case "create":
					h.create(ctx)
				case "update":
					h.update(ctx)
				case "inspect":
					h.inspect(ctx)
				}
				require.Equal(t, fasthttp.StatusForbidden, ctx.Response.StatusCode())
			})
		}
	}
}

// TestAgentGatewayBypassedRuntimeAndTLSReferences covers credentials outside discovery headers.
func TestAgentGatewayBypassedRuntimeAndTLSReferences(t *testing.T) {
	for _, field := range []string{"runtime_auth", "discovery_auth"} {
		for _, auth := range []string{`{"type":"oauth","oauth":{"client_id":"env.AGENT_ID","client_secret":"vault.agent-secret"}}`, `{"type":"none","tls":{"client_cert_pem":"env.AGENT_CERT","client_key_pem":"vault.agent-key"}}`} {
			t.Run(field+"/"+auth, func(t *testing.T) {
				h := &AgentGatewayHandler{}
				ctx := &fasthttp.RequestCtx{}
				ctx.SetUserValue(schemas.BifrostContextKeyAuthBypassed, true)
				ctx.Request.SetBodyString(fmt.Sprintf(`{"name":"fixture",%q:%s}`, field, auth))
				h.create(ctx)
				require.Equal(t, fasthttp.StatusForbidden, ctx.Response.StatusCode())
			})
		}
	}
}

// TestAgentGatewayBypassedAWSSigV4 refuses signing settings from a caller with no
// credential check: the requests would go out under Bifrost's own AWS identity.
func TestAgentGatewayBypassedAWSSigV4(t *testing.T) {
	for _, field := range []string{"discovery_auth", "runtime_auth"} {
		for _, auth := range []string{`{"type":"aws_sigv4","aws_sigv4":{"region":"us-east-1"}}`, `{"type":"none","aws_sigv4":{"region":"us-east-1"}}`} {
			for _, operation := range []string{"create", "update", "inspect"} {
				if operation == "inspect" && field == "runtime_auth" {
					continue // inspection only fetches the card
				}
				t.Run(operation+"/"+field, func(t *testing.T) {
					h := &AgentGatewayHandler{}
					ctx := &fasthttp.RequestCtx{}
					ctx.SetUserValue(schemas.BifrostContextKeyAuthBypassed, true)
					ctx.Request.SetBodyString(fmt.Sprintf(`{"name":"fixture","agent_card_url":"https://agent.example.com/card",%q:%s}`, field, auth))
					map[string]func(*fasthttp.RequestCtx){"create": h.create, "update": h.update, "inspect": h.inspect}[operation](ctx)
					require.Equal(t, fasthttp.StatusForbidden, ctx.Response.StatusCode(), string(ctx.Response.Body()))
					require.Contains(t, string(ctx.Response.Body()), "aws_sigv4 authentication requires dashboard authentication")
				})
			}
		}
	}
}
