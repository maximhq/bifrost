package fireworks_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	fireworksprovider "github.com/maximhq/bifrost/core/providers/fireworks"
	"github.com/maximhq/bifrost/core/providers/openai"
	"github.com/maximhq/bifrost/core/providers/typesafe"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/require"
)

const fireworksRune = "accounts/fireworks/models/rune"

// fireworksDecisionResponseBody is a Fireworks /v1/systemone reply for Rune, with
// most of its input served from the prompt cache.
const fireworksDecisionResponseBody = `{"model":"accounts/fireworks/models/rune","answers":{"category":{"type":"choice","probabilities":{"billing":0.9998,"bug":0.0001,"other":0.0001},"confidence":0.9997,"choice":"billing"},"is_frustrated":{"type":"noul","noul":0.9999},"urgency":{"type":"score","score":1.99,"legend":{"0":"can wait","1":"reply soon","2":"reply today"},"probabilities":{"0":0.001,"1":0.004,"2":0.995},"confidence":0.993},"wants_refund":{"type":"choice","probabilities":{"false":0.0005,"true":0.9995},"confidence":0.999,"choice":"true"}},"usage":{"input_tokens":5504,"cached_input_tokens":5440,"output_tokens":0}}`

var fireworksFrustratedQuestion = schemas.DecisionQuestion{
	Type:         schemas.DecisionTypePredicate,
	Name:         schemas.Ptr("is_frustrated"),
	Instructions: schemas.NewDecisionText("Is the customer frustrated?"),
}

func newFireworksDecisionRequest(input schemas.DecisionInput, questions ...schemas.DecisionQuestion) *schemas.BifrostDecisionRequest {
	if len(questions) == 0 {
		questions = []schemas.DecisionQuestion{fireworksFrustratedQuestion}
	}
	return &schemas.BifrostDecisionRequest{Provider: schemas.Fireworks, Model: fireworksRune, Input: input, Questions: questions}
}

// fireworksDecisionQuestions is one question of every type Rune answers, with a
// boolean choice, which System One keys "true" and "false".
func fireworksDecisionQuestions() []schemas.DecisionQuestion {
	return []schemas.DecisionQuestion{
		fireworksFrustratedQuestion,
		{Type: schemas.DecisionTypeChoice, Name: schemas.Ptr("category"), Instructions: schemas.NewDecisionText("Pick the ticket category."), Choices: []schemas.DecisionChoice{
			{Value: schemas.DecisionScalar{Str: schemas.Ptr("billing")}, Description: schemas.NewDecisionText("Charges, refunds, invoices")},
			{Value: schemas.DecisionScalar{Str: schemas.Ptr("bug")}, Description: schemas.NewDecisionText("Something is broken")},
			{Value: schemas.DecisionScalar{Str: schemas.Ptr("other")}, Description: schemas.NewDecisionText("Anything else")},
		}},
		{Type: schemas.DecisionTypeScore, Name: schemas.Ptr("urgency"), Instructions: schemas.NewDecisionText("Rate the urgency."), Levels: []schemas.DecisionLevel{
			{Label: "0", Description: schemas.NewDecisionText("can wait")},
			{Label: "1", Description: schemas.NewDecisionText("reply soon")},
			{Label: "2", Description: schemas.NewDecisionText("reply today")},
		}},
		{Type: schemas.DecisionTypeChoice, Name: schemas.Ptr("wants_refund"), Instructions: schemas.NewDecisionText("Does the customer want a refund?"), Choices: []schemas.DecisionChoice{
			{Value: schemas.DecisionScalar{Bool: schemas.Ptr(true)}, Description: schemas.NewDecisionText("asks for money back")},
			{Value: schemas.DecisionScalar{Bool: schemas.Ptr(false)}, Description: schemas.NewDecisionText("does not")},
		}},
	}
}

// fireworksWireBody converts the request and returns the body Fireworks receives,
// by top-level key.
func fireworksWireBody(t *testing.T, request *schemas.BifrostDecisionRequest) map[string]json.RawMessage {
	t.Helper()
	native, err := fireworksprovider.ToFireworksDecisionRequest(request)
	require.NoError(t, err)
	body, err := providerUtils.MarshalProviderRequest(native)
	require.NoError(t, err)
	var wire map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(body, &wire))
	return wire
}

// The input becomes the state Fireworks reads: text as a string, a structured
// input as is, and a conversation with its assistant turns and tool items, which
// Rune reads as evidence.
func TestToFireworksDecisionRequest_WireBody(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		input     schemas.DecisionInput
		wantState string
	}{
		"text":       {input: schemas.DecisionInput{Text: schemas.Ptr("The sky is blue.")}, wantState: `"The sky is blue."`},
		"structured": {input: schemas.DecisionInput{Structured: map[string]any{"ticket": "A-4021"}}, wantState: `{"ticket":"A-4021"}`},
		"conversation": {
			input: schemas.DecisionInput{Messages: []schemas.DecisionInputMessage{
				{Role: "user", Content: schemas.DecisionInputContent{Text: schemas.Ptr("Where is my refund for order A1?")}},
				{Role: "assistant", Content: schemas.DecisionInputContent{Text: schemas.Ptr("Let me check.")}},
				{Type: schemas.Ptr(schemas.DecisionInputItemTypeFunctionCall), CallID: schemas.Ptr("call_1"), Name: schemas.Ptr("lookup_order"), Arguments: schemas.Ptr(`{"order_id":"A1"}`)},
				{Type: schemas.Ptr(schemas.DecisionInputItemTypeFunctionCallOutput), CallID: schemas.Ptr("call_1"), Output: &schemas.DecisionInputContent{Text: schemas.Ptr("charged twice")}},
			}},
			wantState: `[{"role":"user","content":"Where is my refund for order A1?"},{"role":"assistant","content":"Let me check."},{"type":"function_call","call_id":"call_1","name":"lookup_order","arguments":"{\"order_id\":\"A1\"}"},{"type":"function_call_output","call_id":"call_1","output":"charged twice"}]`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			wire := fireworksWireBody(t, newFireworksDecisionRequest(tc.input))
			require.JSONEq(t, tc.wantState, string(wire["state"]), "state")
			require.JSONEq(t, `"`+fireworksRune+`"`, string(wire["model"]), "model")
			require.JSONEq(t, `{"is_frustrated":{"type":"noul","instructions":"Is the customer frustrated?"}}`, string(wire["questions"]), "questions")
			require.NotContains(t, wire, "assets", "Fireworks reads no assets")
		})
	}
}

// Each route that reaches Fireworks converts its own wire shape into the
// normalized request, and all of them send Fireworks the same System One body: the
// normalized shape of /v1/decisions and the Go SDK, OpenAI's Decisions request on
// /openai/v1/decisions, and a systemone request on /typesafe/v1/systemone.
func TestToFireworksDecisionRequest_EveryIngressShape(t *testing.T) {
	t.Parallel()
	const conversation = `[{"role":"user","content":"I was double charged."},{"role":"assistant","content":"Sorry, let me check."}]`
	for name, tc := range map[string]struct {
		toRequest     func(t *testing.T) *schemas.BifrostDecisionRequest
		wantState     string
		wantQuestions string
	}{
		"normalized": {
			toRequest: func(t *testing.T) *schemas.BifrostDecisionRequest {
				var request schemas.BifrostDecisionRequest
				require.NoError(t, json.Unmarshal([]byte(`{"provider":"fireworks","model":"`+fireworksRune+`","input":`+conversation+`,"questions":[{"type":"predicate","name":"is_frustrated","instructions":"Is the customer frustrated?","criteria":{"true":"angry","false":"calm"}}]}`), &request))
				return &request
			},
			wantState:     conversation,
			wantQuestions: `{"is_frustrated":{"type":"noul","instructions":"Is the customer frustrated?","criteria":{"true":"angry","false":"calm"}}}`,
		},
		"openai": {
			toRequest: func(t *testing.T) *schemas.BifrostDecisionRequest {
				var wire openai.OpenAIDecisionRequest
				require.NoError(t, json.Unmarshal([]byte(`{"model":"fireworks/`+fireworksRune+`","input":`+conversation+`,"questions":[{"type":"predicate","name":"is_frustrated","instructions":"Is the customer frustrated?"}]}`), &wire))
				request, err := wire.ToBifrostDecisionRequest()
				require.NoError(t, err)
				return request
			},
			wantState:     conversation,
			wantQuestions: `{"is_frustrated":{"type":"noul","instructions":"Is the customer frustrated?"}}`,
		},
		"typesafe": {
			toRequest: func(t *testing.T) *schemas.BifrostDecisionRequest {
				var wire typesafe.TypesafeDecisionRequest
				require.NoError(t, json.Unmarshal([]byte(`{"model":"fireworks/`+fireworksRune+`","state":{"ticket":"A-4021"},"questions":{"is_frustrated":{"type":"noul","instructions":"Is the customer frustrated?","criteria":{"true":"angry","false":"calm"}}}}`), &wire))
				request, err := wire.ToBifrostDecisionRequest(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline))
				require.NoError(t, err)
				return request
			},
			wantState:     `{"ticket":"A-4021"}`,
			wantQuestions: `{"is_frustrated":{"type":"noul","instructions":"Is the customer frustrated?","criteria":{"true":"angry","false":"calm"}}}`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			request := tc.toRequest(t)
			require.Equal(t, schemas.Fireworks, request.Provider)
			wire := fireworksWireBody(t, request)
			require.JSONEq(t, `"`+fireworksRune+`"`, string(wire["model"]), "model")
			require.JSONEq(t, tc.wantState, string(wire["state"]), "state")
			require.JSONEq(t, tc.wantQuestions, string(wire["questions"]), "questions")
		})
	}
}

// Fireworks answers a request that carries an image without reading it: it ignores
// an assets map, and reads an image part inside the state as data. Neither returns
// an error to pass on, so both are a local 400.
func TestToFireworksDecisionRequest_RejectsImages(t *testing.T) {
	t.Parallel()
	text := schemas.DecisionInputPart{Type: schemas.DecisionInputPartTypeText, Text: schemas.NewDecisionText("see the receipt")}
	for name, image := range map[string]schemas.DecisionInputPart{
		"by reference": {Type: schemas.DecisionInputPartTypeImage, ID: schemas.Ptr("r1"), Data: schemas.DecisionData{File: []byte{0x89, 0x50}}},
		"inline":       {Type: schemas.DecisionInputPartTypeImage, ImageURL: schemas.Ptr("data:image/png;base64,iVBORw0KGgo=")},
	} {
		request := newFireworksDecisionRequest(schemas.DecisionInput{Messages: []schemas.DecisionInputMessage{
			{Role: "user", Content: schemas.DecisionInputContent{Parts: []schemas.DecisionInputPart{text, image}}},
		}})
		_, err := fireworksprovider.ToFireworksDecisionRequest(request)
		require.Error(t, err, name)
		_, isBadRequest := providerUtils.AsBifrostBadRequestError(err)
		require.True(t, isBadRequest, "%s: want a 400, got %v", name, err)
	}
}

// Fireworks rejects a box question with its own 422, so it is sent rather than
// refused locally.
func TestToFireworksDecisionRequest_SendsBoxQuestion(t *testing.T) {
	t.Parallel()
	wire := fireworksWireBody(t, newFireworksDecisionRequest(
		schemas.DecisionInput{Text: schemas.Ptr("hi")},
		schemas.DecisionQuestion{Type: schemas.DecisionTypeBox, Name: schemas.Ptr("where"), Instructions: schemas.NewDecisionText("Where is the logo?")},
	))
	require.JSONEq(t, `{"where":{"type":"box","instructions":"Where is the logo?"}}`, string(wire["questions"]))
}

// A response without cached tokens reports usage exactly as Typesafe's does; one
// with them carries the count as cached-read tokens, which cost tracking prices at
// the model's cache-read rate.
func TestToBifrostDecisionResponse_CachedInputTokens(t *testing.T) {
	t.Parallel()
	request := newFireworksDecisionRequest(schemas.DecisionInput{Text: schemas.Ptr("hi")})
	for name, tc := range map[string]struct {
		usage      string
		wantCached *int
	}{
		"uncached": {usage: `{"input_tokens":128,"cached_input_tokens":0,"output_tokens":0}`},
		"cached":   {usage: `{"input_tokens":5504,"cached_input_tokens":5440,"output_tokens":0}`, wantCached: schemas.Ptr(5440)},
	} {
		t.Run(name, func(t *testing.T) {
			var native fireworksprovider.FireworksDecisionResponse
			require.NoError(t, json.Unmarshal([]byte(`{"model":"`+fireworksRune+`","answers":{"is_frustrated":{"type":"noul","noul":0.9}},"usage":`+tc.usage+`}`), &native))
			resp, bifrostErr := fireworksprovider.ToBifrostDecisionResponse(&native, request)
			require.Nil(t, bifrostErr)
			require.NotNil(t, resp.Usage)
			require.Equal(t, native.Usage.InputTokens, resp.Usage.PromptTokens)
			require.Equal(t, native.Usage.InputTokens, resp.Usage.TotalTokens)
			if tc.wantCached == nil {
				require.Nil(t, resp.Usage.PromptTokensDetails)
				return
			}
			require.NotNil(t, resp.Usage.PromptTokensDetails)
			require.Equal(t, *tc.wantCached, resp.Usage.PromptTokensDetails.CachedReadTokens)
		})
	}
}

// A decision posts to /v1/systemone with Bearer auth and exactly the System One
// body, and every answer maps back in question order: a boolean choice as its
// boolean, and the cached input tokens on usage.
func TestFireworksDecision_PostsToSystemOne(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var gotPath, gotAuth string
	var gotBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		gotPath, gotAuth, gotBody = r.URL.Path, r.Header.Get("Authorization"), body
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, fireworksDecisionResponseBody)
	}))
	defer server.Close()

	provider := newTestFireworksProvider(t, server.URL)
	key := schemas.Key{Value: *schemas.NewSecretVar("fireworks-token")}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	request := newFireworksDecisionRequest(schemas.DecisionInput{Text: schemas.Ptr("Customer: I was double charged.")}, fireworksDecisionQuestions()...)

	resp, bifrostErr := provider.Decision(ctx, key, request)
	require.Nil(t, bifrostErr)

	mu.Lock()
	path, auth, body := gotPath, gotAuth, gotBody
	mu.Unlock()
	require.Equal(t, "/v1/systemone", path)
	require.Equal(t, "Bearer fireworks-token", auth)

	var top map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(body, &top))
	keys := make([]string, 0, len(top))
	for name := range top {
		keys = append(keys, name)
	}
	require.ElementsMatch(t, []string{"state", "model", "questions"}, keys)
	require.JSONEq(t, `"`+fireworksRune+`"`, string(top["model"]))
	require.JSONEq(t, `{"type":"choice","instructions":"Does the customer want a refund?","criteria":{"true":"asks for money back","false":"does not"}}`, string(fireworksQuestion(t, top["questions"], "wants_refund")))

	require.Equal(t, fireworksRune, resp.Model)
	require.Len(t, resp.Answers, 4)
	require.NotNil(t, resp.Answers[0].Probability)
	require.Equal(t, 0.9999, *resp.Answers[0].Probability)
	require.Nil(t, resp.Answers[0].Confidence, "Rune reports no confidence on a predicate")
	require.NotNil(t, resp.Answers[1].Choice)
	require.Equal(t, "billing", *resp.Answers[1].Choice.Str)
	require.NotNil(t, resp.Answers[2].Score)
	require.Equal(t, 1.99, *resp.Answers[2].Score)
	require.Equal(t, map[string]any{"0": "can wait", "1": "reply soon", "2": "reply today"}, resp.Answers[2].Legend)
	require.NotNil(t, resp.Answers[3].Choice)
	require.NotNil(t, resp.Answers[3].Choice.Bool, "a boolean choice is answered with its boolean")
	require.True(t, *resp.Answers[3].Choice.Bool)

	require.NotNil(t, resp.Usage)
	require.Equal(t, 5504, resp.Usage.PromptTokens)
	require.Equal(t, 0, resp.Usage.CompletionTokens)
	require.NotNil(t, resp.Usage.PromptTokensDetails)
	require.Equal(t, 5440, resp.Usage.PromptTokensDetails.CachedReadTokens)
}

func fireworksQuestion(t *testing.T, questions json.RawMessage, name string) json.RawMessage {
	t.Helper()
	var byName map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(questions, &byName))
	require.Contains(t, byName, name)
	return byName[name]
}

// Fireworks' own errors reach the caller with their status, message, and code
// intact: a model that does not serve decisions, and a question type Rune does not
// answer.
func TestFireworksDecision_PassesErrorsThrough(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		status      int
		body        string
		wantMessage string
		wantCode    string
	}{
		"chat model": {
			status:      http.StatusBadRequest,
			body:        `{"error":{"message":"model \"accounts/fireworks/models/glm-5p3-flash\" does not support /v1/systemone","param":null,"code":"BAD_REQUEST","type":"error"},"request_id":"req-1"}`,
			wantMessage: "does not support /v1/systemone",
			wantCode:    "BAD_REQUEST",
		},
		"box question": {
			status:      http.StatusUnprocessableEntity,
			body:        `{"error":{"message":"question \"where\": unknown question type \"box\"","param":null,"code":"UNPROCESSABLE_ENTITY","type":"error"},"request_id":"req-2"}`,
			wantMessage: `unknown question type "box"`,
			wantCode:    "UNPROCESSABLE_ENTITY",
		},
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = fmt.Fprint(w, tc.body)
			}))
			defer server.Close()

			provider := newTestFireworksProvider(t, server.URL)
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			_, bifrostErr := provider.Decision(ctx, schemas.Key{}, newFireworksDecisionRequest(schemas.DecisionInput{Text: schemas.Ptr("hi")}))
			require.NotNil(t, bifrostErr)
			require.Equal(t, schemas.Ptr(tc.status), bifrostErr.StatusCode)
			require.NotNil(t, bifrostErr.Error)
			require.Contains(t, bifrostErr.Error.Message, tc.wantMessage)
			require.NotNil(t, bifrostErr.Error.Code)
			require.Equal(t, tc.wantCode, *bifrostErr.Error.Code)
			require.False(t, bifrostErr.IsBifrostError)
		})
	}
}

// BenchmarkFireworksDecisionConversion measures the per-request work a Fireworks
// decision adds: converting the request to the System One body and the reply back.
func BenchmarkFireworksDecisionConversion(b *testing.B) {
	request := newFireworksDecisionRequest(schemas.DecisionInput{Text: schemas.Ptr("Customer: I was double charged.")}, fireworksDecisionQuestions()...)
	var native fireworksprovider.FireworksDecisionResponse
	if err := json.Unmarshal([]byte(fireworksDecisionResponseBody), &native); err != nil {
		b.Fatal(err)
	}
	b.Run("request", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := fireworksprovider.ToFireworksDecisionRequest(request); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("response", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, bifrostErr := fireworksprovider.ToBifrostDecisionResponse(&native, request); bifrostErr != nil {
				b.Fatal(bifrostErr.Error.Message)
			}
		}
	})
}
