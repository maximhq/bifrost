package bedrock

import (
	"context"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/tidwall/gjson"
)

func TestBedrockConvertersGateServiceTierByModelCapability(t *testing.T) {
	schemas.SetCapabilityResolver(func(provider schemas.ModelProvider, model string) *schemas.ModelCapabilities {
		if provider != schemas.Bedrock {
			return nil
		}
		switch model {
		case "priority-model":
			return &schemas.ModelCapabilities{ServiceTiers: []string{"priority", "flex"}}
		case "flex-only-model":
			return &schemas.ModelCapabilities{ServiceTiers: []string{"flex"}}
		default:
			return nil
		}
	})
	t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })

	tests := []struct {
		name           string
		model          string
		canonicalModel string
		tier           schemas.BifrostServiceTier
		wantTier       *BedrockServiceTierType
	}{
		{name: "supported priority", model: "priority-model", tier: schemas.BifrostServiceTierPriority, wantTier: schemas.Ptr(BedrockServiceTierTypePriority)},
		{name: "alias resolves supported priority", model: "friendly-alias", canonicalModel: "priority-model", tier: schemas.BifrostServiceTierPriority, wantTier: schemas.Ptr(BedrockServiceTierTypePriority)},
		{name: "supported flex", model: "priority-model", tier: schemas.BifrostServiceTierFlex, wantTier: schemas.Ptr(BedrockServiceTierTypeFlex)},
		{name: "tier omitted from explicit list", model: "flex-only-model", tier: schemas.BifrostServiceTierPriority},
		{name: "missing capabilities fail closed", model: "unknown-model", tier: schemas.BifrostServiceTierPriority},
		{name: "default uses omission", model: "priority-model", tier: schemas.BifrostServiceTierDefault},
		{name: "auto uses omission", model: "priority-model", tier: schemas.BifrostServiceTierAuto},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			if tt.canonicalModel != "" {
				ctx.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{
					Key: tt.model,
					Config: &schemas.AliasConfig{
						ModelID:   tt.model,
						ModelName: &tt.canonicalModel,
					},
				})
			}
			chat, err := ToBedrockChatCompletionRequest(ctx, &schemas.BifrostChatRequest{
				Provider: schemas.Bedrock,
				Model:    tt.model,
				Input: []schemas.ChatMessage{{
					Role:    schemas.ChatMessageRoleUser,
					Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hello")},
				}},
				Params: &schemas.ChatParameters{ServiceTier: &tt.tier},
			})
			if err != nil {
				t.Fatalf("chat conversion failed: %v", err)
			}

			responses, err := ToBedrockResponsesRequest(ctx, &schemas.BifrostResponsesRequest{
				Provider: schemas.Bedrock,
				Model:    tt.model,
				Params:   &schemas.ResponsesParameters{ServiceTier: &tt.tier},
			})
			if err != nil {
				t.Fatalf("responses conversion failed: %v", err)
			}

			for name, request := range map[string]*BedrockConverseRequest{"chat": chat, "responses": responses} {
				if tt.wantTier == nil {
					if request.ServiceTier != nil {
						t.Errorf("%s service tier = %q, want omitted", name, request.ServiceTier.Type)
					}
					continue
				}
				if request.ServiceTier == nil || request.ServiceTier.Type != *tt.wantTier {
					t.Errorf("%s service tier = %v, want %q", name, request.ServiceTier, *tt.wantTier)
				}
			}
		})
	}
}

// TestConverseIngressCarriesServiceTier covers #9535: /bedrock/model/{id}/converse
// (and converse-stream) dropped the request's serviceTier, so a priority or flex
// request reached Bedrock on the default tier. The tier is now carried into the
// Bifrost request and sent on through the same capability gate as every other route.
func TestConverseIngressCarriesServiceTier(t *testing.T) {
	schemas.SetCapabilityResolver(func(provider schemas.ModelProvider, model string) *schemas.ModelCapabilities {
		if provider == schemas.Bedrock && model == "us.amazon.nova-pro-v1:0" {
			return &schemas.ModelCapabilities{ServiceTiers: []string{"default", "flex", "priority"}}
		}
		return nil
	})
	t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })

	tests := []struct {
		name      string
		model     string
		tier      *BedrockServiceTier
		wantParam *schemas.BifrostServiceTier
		wantSent  *BedrockServiceTierType
	}{
		{name: "priority", model: "us.amazon.nova-pro-v1:0", tier: &BedrockServiceTier{Type: BedrockServiceTierTypePriority},
			wantParam: schemas.Ptr(schemas.BifrostServiceTierPriority), wantSent: schemas.Ptr(BedrockServiceTierTypePriority)},
		{name: "flex", model: "us.amazon.nova-pro-v1:0", tier: &BedrockServiceTier{Type: BedrockServiceTierTypeFlex},
			wantParam: schemas.Ptr(schemas.BifrostServiceTierFlex), wantSent: schemas.Ptr(BedrockServiceTierTypeFlex)},
		{name: "default is sent as omission", model: "us.amazon.nova-pro-v1:0", tier: &BedrockServiceTier{Type: BedrockServiceTierTypeDefault},
			wantParam: schemas.Ptr(schemas.BifrostServiceTierDefault)},
		{name: "model without the tier is gated", model: "unknown-model", tier: &BedrockServiceTier{Type: BedrockServiceTierTypePriority},
			wantParam: schemas.Ptr(schemas.BifrostServiceTierPriority)},
		{name: "no tier", model: "us.amazon.nova-pro-v1:0"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			ingress := &BedrockConverseRequest{
				ModelID:     "bedrock/" + tt.model,
				ServiceTier: tt.tier,
				Messages: []BedrockMessage{{
					Role:    BedrockMessageRoleUser,
					Content: []BedrockContentBlock{{Text: schemas.Ptr("hi")}},
				}},
			}
			bifrostReq, err := ingress.ToBifrostResponsesRequest(ctx)
			if err != nil {
				t.Fatalf("ingress conversion failed: %v", err)
			}
			got := bifrostReq.Params.ServiceTier
			if (got == nil) != (tt.wantParam == nil) || (got != nil && *got != *tt.wantParam) {
				t.Fatalf("Params.ServiceTier = %v, want %v", got, tt.wantParam)
			}

			egress, err := ToBedrockResponsesRequest(ctx, bifrostReq)
			if err != nil {
				t.Fatalf("egress conversion failed: %v", err)
			}
			if tt.wantSent == nil {
				if egress.ServiceTier != nil {
					t.Errorf("sent service tier = %q, want omitted", egress.ServiceTier.Type)
				}
				return
			}
			if egress.ServiceTier == nil || egress.ServiceTier.Type != *tt.wantSent {
				t.Errorf("sent service tier = %v, want %q", egress.ServiceTier, *tt.wantSent)
			}
		})
	}
}

// TestConverseEgressEchoesServiceTier checks that the /bedrock converse response
// carries the tier Bedrock served, as Bedrock's own response does, and nothing for
// tiers Converse has no spelling for.
func TestConverseEgressEchoesServiceTier(t *testing.T) {
	tests := []struct {
		name string
		tier *schemas.BifrostServiceTier
		want *BedrockServiceTierType
	}{
		{name: "priority", tier: schemas.Ptr(schemas.BifrostServiceTierPriority), want: schemas.Ptr(BedrockServiceTierTypePriority)},
		{name: "flex", tier: schemas.Ptr(schemas.BifrostServiceTierFlex), want: schemas.Ptr(BedrockServiceTierTypeFlex)},
		{name: "default", tier: schemas.Ptr(schemas.BifrostServiceTierDefault), want: schemas.Ptr(BedrockServiceTierTypeDefault)},
		{name: "auto is not echoed", tier: schemas.Ptr(schemas.BifrostServiceTierAuto)},
		{name: "another provider's tier is not echoed", tier: schemas.Ptr(schemas.BifrostServiceTierUltrafast)},
		{name: "no tier", tier: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, err := ToBedrockConverseResponse(&schemas.BifrostResponsesResponse{ServiceTier: tt.tier})
			if err != nil {
				t.Fatalf("conversion failed: %v", err)
			}
			if tt.want == nil {
				if resp.ServiceTier != nil {
					t.Errorf("serviceTier = %q, want omitted", resp.ServiceTier.Type)
				}
				return
			}
			if resp.ServiceTier == nil || resp.ServiceTier.Type != *tt.want {
				t.Errorf("serviceTier = %v, want %q", resp.ServiceTier, *tt.want)
			}
		})
	}
}

// TestCountTokensDropsServiceTier covers /bedrock/model/{id}/count-tokens: it shares
// the Converse ingress, so a client that reuses its converse body there sends
// serviceTier too. CountTokens takes no serviceTier, so the tier must not reach it.
func TestCountTokensDropsServiceTier(t *testing.T) {
	schemas.SetCapabilityResolver(func(provider schemas.ModelProvider, model string) *schemas.ModelCapabilities {
		if provider == schemas.Bedrock && model == "us.amazon.nova-pro-v1:0" {
			return &schemas.ModelCapabilities{ServiceTiers: []string{"default", "flex", "priority"}}
		}
		return nil
	})
	t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })

	for _, tier := range []BedrockServiceTierType{BedrockServiceTierTypePriority, BedrockServiceTierTypeFlex} {
		t.Run(string(tier), func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			ingress := &BedrockCountTokensRequest{ModelID: "bedrock/us.amazon.nova-pro-v1:0"}
			ingress.Input.Converse = &BedrockConverseRequest{
				ModelID:     "bedrock/us.amazon.nova-pro-v1:0",
				ServiceTier: &BedrockServiceTier{Type: tier},
				Messages: []BedrockMessage{{
					Role:    BedrockMessageRoleUser,
					Content: []BedrockContentBlock{{Text: schemas.Ptr("hi")}},
				}},
			}
			bifrostReq, err := ingress.ToBifrostResponsesRequest(ctx)
			if err != nil {
				t.Fatalf("ingress conversion failed: %v", err)
			}

			// The same request on the converse route does send the tier, so the
			// body below is clean because count-tokens drops it, not the gate.
			converse, err := ToBedrockResponsesRequest(ctx, bifrostReq)
			if err != nil {
				t.Fatalf("converse conversion failed: %v", err)
			}
			if converse.ServiceTier == nil || converse.ServiceTier.Type != tier {
				t.Fatalf("converse service tier = %v, want %q", converse.ServiceTier, tier)
			}

			body, err := (&BedrockProvider{}).buildCountTokensBody(ctx, bifrostReq)
			if err != nil {
				t.Fatalf("count-tokens body failed: %v", err)
			}
			if !gjson.GetBytes(body, "input.converse.messages").Exists() {
				t.Fatalf("expected a converse count body, got %s", body)
			}
			if gjson.GetBytes(body, "input.converse.serviceTier").Exists() {
				t.Errorf("count-tokens body carries serviceTier: %s", body)
			}
		})
	}
}
