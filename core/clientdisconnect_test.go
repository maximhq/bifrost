package bifrost

import (
	"context"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
)

func ptrBool(b bool) *bool { return &b }

func TestCompleteOnClientDisconnect(t *testing.T) {
	full := schemas.CancelBillingFull
	lookups := 0
	schemas.SetCapabilityResolver(func(p schemas.ModelProvider, m string) *schemas.ModelCapabilities {
		lookups++
		if p == schemas.Vertex && m == "claude-haiku-4-5" {
			return &schemas.ModelCapabilities{CancelBilling: map[string]schemas.CancelBilling{schemas.CancelBillingDefaultAPI: {Unary: &full}}}
		}
		return nil
	})
	t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })

	chat := &schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest, ChatRequest: &schemas.BifrostChatRequest{}}
	chatStream := &schemas.BifrostRequest{RequestType: schemas.ChatCompletionStreamRequest, ChatRequest: &schemas.BifrostChatRequest{}}
	ifBilled := &schemas.ProviderConfig{OnClientDisconnect: &schemas.ClientDisconnectPolicy{Unary: schemas.ClientDisconnectCompleteIfBilled}}
	newCtx := func() *schemas.BifrostContext {
		return schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	}

	t.Run("default policy never consults the datasheet", func(t *testing.T) {
		lookups = 0
		if completeOnClientDisconnect(newCtx(), &schemas.ProviderConfig{}, schemas.Vertex, "claude-haiku-4-5", chat) {
			t.Fatal("nil policy must cancel")
		}
		if lookups != 0 {
			t.Fatalf("datasheet consulted %d times for the default policy", lookups)
		}
	})
	t.Run("complete_if_billed follows the datasheet", func(t *testing.T) {
		if !completeOnClientDisconnect(newCtx(), ifBilled, schemas.Vertex, "claude-haiku-4-5", chat) {
			t.Fatal("full billing must keep the call running")
		}
		if completeOnClientDisconnect(newCtx(), ifBilled, schemas.Anthropic, "claude-haiku-4-5", chat) {
			t.Fatal("unknown billing must cancel")
		}
	})
	t.Run("stream requests use the stream mode", func(t *testing.T) {
		if completeOnClientDisconnect(newCtx(), ifBilled, schemas.Vertex, "claude-haiku-4-5", chatStream) {
			t.Fatal("stream mode is cancel, so the stream must cancel")
		}
	})
	t.Run("per-request override wins", func(t *testing.T) {
		ctx := newCtx()
		ctx.SetValue(schemas.BifrostContextKeyClientDisconnectOverride, schemas.ClientDisconnectComplete)
		if !completeOnClientDisconnect(ctx, &schemas.ProviderConfig{}, schemas.OpenAI, "gpt-4o", chat) {
			t.Fatal("override complete must keep the call running under the default policy")
		}
		ctx = newCtx()
		ctx.SetValue(schemas.BifrostContextKeyClientDisconnectOverride, schemas.ClientDisconnectCancel)
		if completeOnClientDisconnect(ctx, ifBilled, schemas.Vertex, "claude-haiku-4-5", chat) {
			t.Fatal("override cancel must win over a full-billing datasheet row")
		}
	})
}

func TestRequestStoresResponse(t *testing.T) {
	ctx := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)
	cases := []struct {
		name string
		req  *schemas.BifrostRequest
		want bool
	}{
		{"responses without params stores", &schemas.BifrostRequest{ResponsesRequest: &schemas.BifrostResponsesRequest{}}, true},
		{"responses with store unset stores", &schemas.BifrostRequest{ResponsesRequest: &schemas.BifrostResponsesRequest{Params: &schemas.ResponsesParameters{}}}, true},
		{"responses with store false does not", &schemas.BifrostRequest{ResponsesRequest: &schemas.BifrostResponsesRequest{Params: &schemas.ResponsesParameters{Store: ptrBool(false)}}}, false},
		{"chat without store does not", &schemas.BifrostRequest{ChatRequest: &schemas.BifrostChatRequest{}}, false},
		{"chat with store true does", &schemas.BifrostRequest{ChatRequest: &schemas.BifrostChatRequest{Params: &schemas.ChatParameters{Store: ptrBool(true)}}}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := requestStoresResponse(ctx, tc.req, schemas.OpenAI, nil); got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestUnbilledStreamCancellation(t *testing.T) {
	ctx := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)
	none, partial, full := schemas.CancelBillingNone, schemas.CancelBillingPartial, schemas.CancelBillingFull
	schemas.SetCapabilityResolver(func(provider schemas.ModelProvider, model string) *schemas.ModelCapabilities {
		if provider != schemas.OpenAI || model != "gpt-4o-mini" {
			return nil
		}
		return &schemas.ModelCapabilities{CancelBilling: map[string]schemas.CancelBilling{
			"chat_completions": {Stream: &none, StreamStored: &partial},
			"responses":        {Stream: &full, StreamStored: &none},
		}}
	})
	t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })
	for _, tc := range []struct {
		name  string
		model string
		typ   string
		req   schemas.BifrostRequest
		want  bool
	}{
		{"none", "gpt-4o-mini", schemas.RequestCancelled, schemas.BifrostRequest{ChatRequest: &schemas.BifrostChatRequest{}}, true},
		{"partial", "gpt-4o-mini", schemas.RequestCancelled, schemas.BifrostRequest{ChatRequest: &schemas.BifrostChatRequest{Params: &schemas.ChatParameters{Store: ptrBool(true)}}}, false},
		{"stored default", "gpt-4o-mini", schemas.RequestCancelled, schemas.BifrostRequest{ResponsesRequest: &schemas.BifrostResponsesRequest{}}, true},
		{"full", "gpt-4o-mini", schemas.RequestCancelled, schemas.BifrostRequest{ResponsesRequest: &schemas.BifrostResponsesRequest{Params: &schemas.ResponsesParameters{Store: ptrBool(false)}}}, false},
		{"unknown", "unknown", schemas.RequestCancelled, schemas.BifrostRequest{}, false},
		{"timeout", "gpt-4o-mini", schemas.RequestTimedOut, schemas.BifrostRequest{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := &schemas.BifrostError{Error: &schemas.ErrorField{Type: &tc.typ}}
			err.ExtraFields.RequestType = schemas.ChatCompletionStreamRequest
			if tc.req.ResponsesRequest != nil {
				err.ExtraFields.RequestType = schemas.ResponsesStreamRequest
			}
			if got := unbilledStreamCancellation(ctx, &schemas.ProviderConfig{}, schemas.OpenAI, tc.model, &tc.req, err); got != tc.want {
				t.Fatalf("skip estimation = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestDisconnectDisableStore(t *testing.T) {
	full, none := schemas.CancelBillingFull, schemas.CancelBillingNone
	schemas.SetCapabilityResolver(func(schemas.ModelProvider, string) *schemas.ModelCapabilities {
		return &schemas.ModelCapabilities{CancelBilling: map[string]schemas.CancelBilling{
			"responses": {Unary: &none, UnaryStored: &full, Stream: &none, StreamStored: &full},
		}}
	})
	t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })
	cfg := &schemas.ProviderConfig{
		OnClientDisconnect: &schemas.ClientDisconnectPolicy{
			Unary:  schemas.ClientDisconnectCompleteIfBilled,
			Stream: schemas.ClientDisconnectCompleteIfBilled,
		},
		OpenAIConfig: &schemas.OpenAIConfig{DisableStore: true},
	}
	ctx := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)
	failure := &schemas.BifrostError{Error: &schemas.ErrorField{Type: new(schemas.RequestCancelled)}}
	failure.ExtraFields.RequestType = schemas.ResponsesStreamRequest
	for _, store := range []*bool{nil, new(true)} {
		params := &schemas.ResponsesParameters{Store: store}
		req := &schemas.BifrostRequest{ResponsesRequest: &schemas.BifrostResponsesRequest{Params: params}}
		for _, provider := range []schemas.ModelProvider{schemas.OpenAI, schemas.Fireworks, schemas.Bedrock, schemas.BedrockMantle, schemas.Vertex, schemas.Anthropic} {
			stored := provider == schemas.Anthropic // control provider ignores OpenAIConfig
			for _, typ := range []schemas.RequestType{schemas.ResponsesRequest, schemas.ResponsesStreamRequest} {
				req.RequestType = typ
				if completeOnClientDisconnect(ctx, cfg, provider, "model", req) != stored {
					t.Errorf("%s %s: wrong stored billing row", provider, typ)
				}
			}
			if skip := unbilledStreamCancellation(ctx, cfg, provider, "model", req, failure); skip != !stored {
				t.Errorf("%s: wrong estimate decision", provider)
			}
			if params.Store != store || store != nil && !*store {
				t.Fatal("mutated caller store")
			}
		}
	}
}

func BenchmarkClientDisconnectPolicy(b *testing.B) {
	ctx := schemas.NewBifrostContext(b.Context(), schemas.NoDeadline)
	cfg := &schemas.ProviderConfig{}
	req := &schemas.BifrostRequest{RequestType: schemas.ResponsesRequest, ResponsesRequest: &schemas.BifrostResponsesRequest{}}
	for b.Loop() {
		completeOnClientDisconnect(ctx, cfg, schemas.OpenAI, "model", req)
	}
}

func TestClientDisconnectRawStore(t *testing.T) {
	full, none := schemas.CancelBillingFull, schemas.CancelBillingNone
	schemas.SetCapabilityResolver(func(schemas.ModelProvider, string) *schemas.ModelCapabilities {
		return &schemas.ModelCapabilities{CancelBilling: map[string]schemas.CancelBilling{
			schemas.CancelBillingDefaultAPI: {Stream: &none, StreamStored: &full},
		}}
	})
	t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })
	cfg := &schemas.ProviderConfig{OnClientDisconnect: &schemas.ClientDisconnectPolicy{Stream: schemas.ClientDisconnectCompleteIfBilled}}
	for _, tc := range []struct {
		name                 string
		responses            bool
		body                 string
		typed                *bool
		raw, disable, stored bool
	}{
		{"responses false", true, `{"store":false}`, nil, true, false, false},
		{"responses default", true, `{}`, new(false), true, false, true},
		{"chat true", false, `{"store":true}`, nil, true, false, true},
		{"chat default", false, `{}`, new(true), true, false, false},
		{"raw bypasses converter", true, `{"store":true}`, new(false), true, true, true},
		{"typed override", true, `{"store":true}`, new(true), false, true, false},
		{"inactive raw body", false, `{"store":true}`, nil, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)
			ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, tc.raw)
			cfg.OpenAIConfig = &schemas.OpenAIConfig{DisableStore: tc.disable}
			req := &schemas.BifrostRequest{}
			if tc.responses {
				req.RequestType = schemas.ResponsesStreamRequest
				req.ResponsesRequest = &schemas.BifrostResponsesRequest{Params: &schemas.ResponsesParameters{Store: tc.typed}}
			} else {
				req.RequestType = schemas.ChatCompletionStreamRequest
				req.ChatRequest = &schemas.BifrostChatRequest{Params: &schemas.ChatParameters{Store: tc.typed}}
			}
			req.SetRawRequestBody([]byte(tc.body))
			if completeOnClientDisconnect(ctx, cfg, schemas.OpenAI, "model", req) != tc.stored {
				t.Error("wrong completion policy")
			}
			failure := &schemas.BifrostError{Error: &schemas.ErrorField{Type: new(schemas.RequestCancelled)}}
			failure.ExtraFields.RequestType = req.RequestType
			if unbilledStreamCancellation(ctx, cfg, schemas.OpenAI, "model", req, failure) == tc.stored {
				t.Error("wrong cancellation estimate")
			}
		})
	}
}
