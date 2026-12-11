package routing

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/providers/nace"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/plugins/routing/complexity"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// decisionTestPlugin returns a plugin with the decision model as the primary classifier and the given executor.
func decisionTestPlugin(decision *complexity.DecisionConfig, executor DecisionRequestExecutor) *RoutingPlugin {
	p := &RoutingPlugin{}
	p.complexityConfig.Store(&complexity.AnalyzerConfig{Classifier: complexity.ClassifierDecision, Decision: decision})
	p.SetDecisionRequestExecutor(executor)
	return p
}

// decisionChoiceResponse builds a decision response carrying one complexity_tier answer.
func decisionChoiceResponse(value interface{}) *schemas.BifrostDecisionResponse {
	return &schemas.BifrostDecisionResponse{
		Model:   "jev-1.13.0",
		Answers: []schemas.DecisionAnswer{decisionAnswer(decisionComplexityQuestion, schemas.DecisionTypeChoice, value)},
		Usage:   &schemas.BifrostLLMUsage{PromptTokens: 30, CompletionTokens: 1},
	}
}

// decisionAnswer builds a named answer of the given type choosing value: a
// string, number, or boolean becomes the choice, and any other value leaves
// the answer without one, as a malformed upstream answer would.
func decisionAnswer(name string, answerType schemas.DecisionType, value interface{}) schemas.DecisionAnswer {
	answer := schemas.DecisionAnswer{Type: answerType, Name: schemas.Ptr(name)}
	switch typed := value.(type) {
	case string:
		answer.Choice = &schemas.DecisionScalar{Str: &typed}
	case float64:
		answer.Choice = &schemas.DecisionScalar{Num: &typed}
	case bool:
		answer.Choice = &schemas.DecisionScalar{Bool: &typed}
	}
	return answer
}

// choiceTiers lists a captured choice question's tiers in choice order.
func choiceTiers(question schemas.DecisionQuestion) []string {
	tiers := make([]string, 0, len(question.Choices))
	for _, choice := range question.Choices {
		tiers = append(tiers, *choice.Value.Str)
	}
	return tiers
}

// choiceDescriptions keys a captured choice question's descriptions by tier.
func choiceDescriptions(question schemas.DecisionQuestion) map[string]interface{} {
	descriptions := make(map[string]interface{}, len(question.Choices))
	for _, choice := range question.Choices {
		descriptions[*choice.Value.Str] = choice.Description.Value()
	}
	return descriptions
}

// conversationOf reads a captured request's input messages back as the
// conversation window they were built from.
func conversationOf(input schemas.DecisionInput) []complexity.ConversationMessage {
	window := make([]complexity.ConversationMessage, len(input.Messages))
	for i, message := range input.Messages {
		window[i] = complexity.ConversationMessage{Role: message.Role, Content: *message.Content.Text}
	}
	return window
}

// decisionTestInput is a multi-turn conversation with assistant replies between user turns.
func decisionTestInput() complexity.ComplexityInput {
	return complexity.ComplexityInput{
		LastUserText: "current question",
		Conversation: []complexity.ConversationMessage{
			{Role: "user", Content: "oldest question"},
			{Role: "assistant", Content: "oldest answer"},
			{Role: "user", Content: "older question"},
			{Role: "assistant", Content: "older answer"},
			{Role: "user", Content: "previous question"},
			{Role: "assistant", Content: "previous answer"},
			{Role: "user", Content: "current question"},
		},
	}
}

// decisionTestContext returns a request context that is cancelled with the test.
func decisionTestContext(t *testing.T) *schemas.BifrostContext {
	t.Helper()
	ctx := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)
	t.Cleanup(ctx.Cancel)
	return ctx
}

// TestClassifyDecisionComplexityRequestShape pins what Bifrost sends to the decision model:
// the default model when none is configured, the user-only history window, one choice
// question over the three tiers, and a deadline bounded by the decision-model timeout.
func TestClassifyDecisionComplexityRequestShape(t *testing.T) {
	count := 2
	var captured *schemas.BifrostDecisionRequest
	var remaining time.Duration
	p := decisionTestPlugin(&complexity.DecisionConfig{PreviousMessageCount: &count, Timeout: 250 * time.Millisecond},
		func(ctx *schemas.BifrostContext, req *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
			captured = req
			deadline, ok := ctx.Deadline()
			require.True(t, ok, "The decision model call must carry the configured timeout as a deadline")
			remaining = time.Until(deadline)
			return decisionChoiceResponse("MEDIUM"), nil
		})

	proposal := p.classifyDecisionComplexity(decisionTestContext(t), decisionTestInput())

	require.NotNil(t, captured)
	assert.Equal(t, schemas.Typesafe, captured.Provider)
	assert.Equal(t, "jev-latest", captured.Model)
	assert.Equal(t, []complexity.ConversationMessage{
		{Role: "user", Content: "older question"},
		{Role: "user", Content: "previous question"},
		{Role: "user", Content: "current question"},
	}, conversationOf(captured.Input))
	assert.Greater(t, remaining, time.Duration(0))
	assert.LessOrEqual(t, remaining, 250*time.Millisecond)

	require.Len(t, captured.Questions, 1)
	question := captured.Questions[0]
	assert.Equal(t, decisionComplexityQuestion, *question.Name)
	assert.Equal(t, schemas.DecisionTypeChoice, question.Type)
	assert.Equal(t, []string{complexity.TierSimple, complexity.TierMedium, complexity.TierComplex}, choiceTiers(question))
	instructions, ok := question.Instructions.Value().(map[string]interface{})
	require.True(t, ok)
	assert.Equal(t, []string{complexity.TierSimple, complexity.TierMedium, complexity.TierComplex}, instructions["tier_order"])

	require.NotNil(t, proposal.Result)
	assert.Equal(t, complexity.TierMedium, proposal.Result.Tier)
	assert.Equal(t, complexity.MechanismDecision, proposal.Mechanism)
}

// TestClassifyDecisionComplexityGuidance checks the request carries the shipped
// guidance by default and the administrator's overrides list by list, while
// the fixed question and context rule never change.
func TestClassifyDecisionComplexityGuidance(t *testing.T) {
	capture := func(decision *complexity.DecisionConfig) schemas.DecisionQuestion {
		var captured *schemas.BifrostDecisionRequest
		p := decisionTestPlugin(decision, func(_ *schemas.BifrostContext, req *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
			captured = req
			return decisionChoiceResponse("SIMPLE"), nil
		})
		p.classifyDecisionComplexity(decisionTestContext(t), decisionTestInput())
		require.NotNil(t, captured)
		return captured.Questions[0]
	}
	defaults := configstore.DefaultComplexityDecisionGuidance()

	shipped := capture(nil)
	instructions := shipped.Instructions.Value().(map[string]interface{})
	criteria := choiceDescriptions(shipped)
	assert.Equal(t, map[string]interface{}{
		"definition": defaults.Criteria[complexity.TierMedium].Definition,
		"signals":    defaults.Criteria[complexity.TierMedium].Signals,
		"examples":   defaults.Criteria[complexity.TierMedium].Examples,
	}, criteria[complexity.TierMedium])

	edited := capture(&complexity.DecisionConfig{
		Criteria: map[string]configstore.ComplexityDecisionTierCriteria{
			complexity.TierSimple:  {Definition: "custom definition"},
			complexity.TierComplex: {Signals: []string{"custom signal"}},
		},
	})
	editedInstructions := edited.Instructions.Value().(map[string]interface{})
	assert.Equal(t, instructions["question"], editedInstructions["question"], "the question is fixed")
	assert.Equal(t, instructions["decision_rule"], editedInstructions["decision_rule"], "the decision rule is fixed")
	assert.Equal(t, instructions["context_rule"], editedInstructions["context_rule"], "the context rule is fixed")
	simpleCriteria := choiceDescriptions(edited)[complexity.TierSimple].(map[string]interface{})
	assert.Equal(t, "custom definition", simpleCriteria["definition"])
	assert.Equal(t, defaults.Criteria[complexity.TierSimple].Signals, simpleCriteria["signals"])
	complexCriteria := choiceDescriptions(edited)[complexity.TierComplex].(map[string]interface{})
	assert.Equal(t, []string{"custom signal"}, complexCriteria["signals"])
	assert.Equal(t, defaults.Criteria[complexity.TierComplex].Examples, complexCriteria["examples"])
	assert.Equal(t, defaults.Criteria[complexity.TierComplex].Definition, complexCriteria["definition"])
	assert.NotContains(t, complexCriteria, "not_for")
}

// TestClassifyDecisionComplexityInputSerializesAsRoleContentArray pins the wire
// shape of the input: user messages, which OpenAI reads as is and which reach
// Typesafe as the same role/content array its state has always been.
func TestClassifyDecisionComplexityInputSerializesAsRoleContentArray(t *testing.T) {
	var captured *schemas.BifrostDecisionRequest
	p := decisionTestPlugin(nil, func(_ *schemas.BifrostContext, req *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
		captured = req
		return decisionChoiceResponse("SIMPLE"), nil
	})

	p.classifyDecisionComplexity(decisionTestContext(t), decisionTestInput())

	require.NotNil(t, captured)
	data, err := json.Marshal(captured.Input)
	require.NoError(t, err)
	assert.JSONEq(t, `[{"role":"user","content":"previous question"},{"role":"user","content":"current question"}]`, string(data))
}

// TestClassifyDecisionComplexityDefaultsWithoutDecisionBlock covers a runtime config that
// selects the decision model but carries no decision block: the defaults (one earlier user message,
// 1500ms) must apply instead of an unbounded call or an empty history.
func TestClassifyDecisionComplexityDefaultsWithoutDecisionBlock(t *testing.T) {
	for name, decision := range map[string]*complexity.DecisionConfig{
		"nil block":    nil,
		"zero timeout": {},
	} {
		t.Run(name, func(t *testing.T) {
			var captured *schemas.BifrostDecisionRequest
			var remaining time.Duration
			p := decisionTestPlugin(decision, func(ctx *schemas.BifrostContext, req *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
				captured = req
				deadline, ok := ctx.Deadline()
				require.True(t, ok)
				remaining = time.Until(deadline)
				return decisionChoiceResponse("SIMPLE"), nil
			})

			p.classifyDecisionComplexity(decisionTestContext(t), decisionTestInput())

			require.NotNil(t, captured)
			assert.Len(t, captured.Input.Messages, configstore.DefaultComplexityDecisionPreviousMessageCount+1)
			assert.Greater(t, remaining, configstore.DefaultComplexityDecisionTimeout-200*time.Millisecond)
			assert.LessOrEqual(t, remaining, configstore.DefaultComplexityDecisionTimeout)
		})
	}
}

// TestClassifyDecisionComplexityFallsBackToLastUserText covers requests with no
// role-preserving conversation (text completions): the current prompt alone is sent.
func TestClassifyDecisionComplexityFallsBackToLastUserText(t *testing.T) {
	var captured *schemas.BifrostDecisionRequest
	p := decisionTestPlugin(nil, func(_ *schemas.BifrostContext, req *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
		captured = req
		return decisionChoiceResponse("SIMPLE"), nil
	})

	proposal := p.classifyDecisionComplexity(decisionTestContext(t), complexity.ComplexityInput{LastUserText: "complete this sentence"})

	require.NotNil(t, captured)
	assert.Equal(t, []complexity.ConversationMessage{{Role: "user", Content: "complete this sentence"}}, conversationOf(captured.Input))
	require.NotNil(t, proposal.Result)
}

// TestClassifyDecisionComplexitySkipsWithoutUserText checks that the decision model is never
// called (and never billed) when there is no human-authored text to classify.
func TestClassifyDecisionComplexitySkipsWithoutUserText(t *testing.T) {
	called := false
	p := decisionTestPlugin(nil, func(_ *schemas.BifrostContext, _ *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
		called = true
		return decisionChoiceResponse("SIMPLE"), nil
	})

	proposal := p.classifyDecisionComplexity(decisionTestContext(t), complexity.ComplexityInput{
		Conversation: []complexity.ConversationMessage{{Role: "assistant", Content: "only an assistant turn"}},
	})

	assert.False(t, called)
	assert.Nil(t, proposal.Result)
	assert.Equal(t, complexity.MechanismSkipped, proposal.Mechanism)
}

// TestClassifyDecisionComplexitySkipsWithoutExecutor covers a gateway where the
// decision executor was never wired (the enterprise Bootstrap regression).
func TestClassifyDecisionComplexitySkipsWithoutExecutor(t *testing.T) {
	p := decisionTestPlugin(nil, nil)

	proposal := p.classifyDecisionComplexity(decisionTestContext(t), decisionTestInput())

	assert.Nil(t, proposal.Result)
	assert.Equal(t, complexity.MechanismSkipped, proposal.Mechanism)
	assert.Equal(t, schemas.LogLevelWarn, proposal.LogLevel)
	assert.Contains(t, proposal.LogMessage, "executor is not configured")
}

// TestClassifyDecisionComplexityParsesTierAnswers pins which answers publish a tier.
// Anything but the three tier names, in any case, must publish nothing rather
// than route on a guess.
func TestClassifyDecisionComplexityParsesTierAnswers(t *testing.T) {
	cases := []struct {
		name  string
		value interface{}
		want  string
	}{
		{name: "exact", value: "COMPLEX", want: complexity.TierComplex},
		{name: "lowercase", value: "simple", want: complexity.TierSimple},
		{name: "padded", value: "  Medium \n", want: complexity.TierMedium},
		{name: "unknown tier", value: "EXTREME"},
		{name: "empty", value: ""},
		{name: "number", value: 2.0},
		{name: "null", value: nil},
		{name: "object", value: map[string]interface{}{"tier": "SIMPLE"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := decisionTestPlugin(nil, func(_ *schemas.BifrostContext, _ *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
				return decisionChoiceResponse(tc.value), nil
			})

			proposal := p.classifyDecisionComplexity(decisionTestContext(t), decisionTestInput())

			if tc.want == "" {
				assert.Nil(t, proposal.Result)
				assert.Equal(t, complexity.MechanismSkipped, proposal.Mechanism)
				assert.Equal(t, schemas.LogLevelWarn, proposal.LogLevel)
				return
			}
			require.NotNil(t, proposal.Result)
			assert.Equal(t, tc.want, proposal.Result.Tier)
			assert.Equal(t, complexity.MechanismDecision, proposal.Mechanism)
		})
	}
}

// TestClassifyDecisionComplexityRejectsMalformedResponses covers upstream shapes
// that carry no usable choice answer.
func TestClassifyDecisionComplexityRejectsMalformedResponses(t *testing.T) {
	cases := map[string]*schemas.BifrostDecisionResponse{
		"nil response": nil,
		"missing answer": {
			Answers: []schemas.DecisionAnswer{decisionAnswer("other_question", schemas.DecisionTypeChoice, "SIMPLE")},
		},
		"wrong kind": {
			Answers: []schemas.DecisionAnswer{decisionAnswer(decisionComplexityQuestion, schemas.DecisionTypeScore, "SIMPLE")},
		},
	}
	for name, response := range cases {
		t.Run(name, func(t *testing.T) {
			p := decisionTestPlugin(nil, func(_ *schemas.BifrostContext, _ *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
				return response, nil
			})

			proposal := p.classifyDecisionComplexity(decisionTestContext(t), decisionTestInput())

			assert.Nil(t, proposal.Result)
			assert.Equal(t, complexity.MechanismSkipped, proposal.Mechanism)
			assert.Equal(t, schemas.LogLevelWarn, proposal.LogLevel)
		})
	}
}

// TestClassifyDecisionComplexityCarriesConfidence checks that the decision model's confidence
// reaches the proposal, where session logs report it.
func TestClassifyDecisionComplexityCarriesConfidence(t *testing.T) {
	confidence := 0.87
	p := decisionTestPlugin(nil, func(_ *schemas.BifrostContext, _ *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
		response := decisionChoiceResponse("COMPLEX")
		response.Answers[0].Confidence = &confidence
		return response, nil
	})

	proposal := p.classifyDecisionComplexity(decisionTestContext(t), decisionTestInput())

	require.NotNil(t, proposal.Confidence)
	assert.InDelta(t, confidence, *proposal.Confidence, 1e-9)
	assert.Contains(t, proposal.LogMessage, "confidence=0.87")
}

// TestClassifyDecisionComplexityTimesOut checks that a slow decision-model call is cut at
// the configured timeout and reported as a timeout, not a generic failure.
func TestClassifyDecisionComplexityTimesOut(t *testing.T) {
	p := decisionTestPlugin(&complexity.DecisionConfig{Timeout: 20 * time.Millisecond},
		func(ctx *schemas.BifrostContext, _ *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
			<-ctx.Done()
			return nil, &schemas.BifrostError{Error: &schemas.ErrorField{Message: "context deadline exceeded"}}
		})

	start := time.Now()
	proposal := p.classifyDecisionComplexity(decisionTestContext(t), decisionTestInput())

	assert.Less(t, time.Since(start), time.Second)
	assert.Nil(t, proposal.Result)
	assert.Equal(t, complexity.MechanismSkipped, proposal.Mechanism)
	assert.Equal(t, schemas.LogLevelWarn, proposal.LogLevel)
	assert.Contains(t, proposal.LogMessage, "timed out after 20ms (model=typesafe/jev-latest)")
}

// TestClassifyDecisionComplexityProviderErrorPublishesNothing covers an upstream
// failure (bad key, 5xx): no tier, and the cause is surfaced in the log.
func TestClassifyDecisionComplexityProviderErrorPublishesNothing(t *testing.T) {
	p := decisionTestPlugin(nil, func(_ *schemas.BifrostContext, _ *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
		return nil, &schemas.BifrostError{Error: &schemas.ErrorField{Message: "invalid api key"}}
	})

	proposal := p.classifyDecisionComplexity(decisionTestContext(t), decisionTestInput())

	assert.Nil(t, proposal.Result)
	assert.Equal(t, complexity.MechanismSkipped, proposal.Mechanism)
	assert.Contains(t, proposal.LogMessage, "unavailable")
	assert.Contains(t, proposal.LogMessage, "invalid api key")
}

// TestClassifyDecisionComplexityRecordsUsage pins decision-call cost attribution:
// a successful call is recorded under the resolved model, and a failed call
// that Typesafe still billed is recorded too, while an unbilled failure is not.
// TestClassifyDecisionComplexityUsesConfiguredModel checks that a configured
// provider and model reach the decision request, and that usage is recorded under
// the provider that served the call rather than the Typesafe default.
func TestClassifyDecisionComplexityUsesConfiguredModel(t *testing.T) {
	var captured *schemas.BifrostDecisionRequest
	p := decisionTestPlugin(&complexity.DecisionConfig{Provider: "nimble", Model: "nimble-latest"}, func(_ *schemas.BifrostContext, request *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
		captured = request
		response := decisionChoiceResponse("MEDIUM")
		response.Model = "nimble-latest"
		response.ExtraFields.Provider = "nimble"
		return response, nil
	})
	ctx := decisionTestContext(t)

	proposal := p.classifyDecisionComplexity(ctx, decisionTestInput())

	require.NotNil(t, captured)
	assert.Equal(t, schemas.ModelProvider("nimble"), captured.Provider)
	assert.Equal(t, "nimble-latest", captured.Model)
	require.NotNil(t, proposal.Result)
	assert.Equal(t, complexity.TierMedium, proposal.Result.Tier)
	assert.Equal(t, "nimble/nimble-latest", proposal.Model, "the proposal names the model that classified")
	assert.Contains(t, proposal.LogMessage, "model=nimble/nimble-latest")
	usage, ok := schemas.RoutingMetadataFromContext(ctx)
	require.True(t, ok)
	require.Len(t, usage.Calls, 1)
	assert.Equal(t, "nimble", *usage.Calls[0].ProviderUsed)
	assert.Equal(t, "nimble-latest", *usage.Calls[0].ModelUsed)
}

// TestClassifyDecisionComplexityNimbleCriteriaAsText pins that a Nimble model,
// whose server accepts only string descriptions, receives each tier's guidance
// as one text description, while other models keep the structured object.
func TestClassifyDecisionComplexityNimbleCriteriaAsText(t *testing.T) {
	capture := func(decision *complexity.DecisionConfig) map[string]interface{} {
		var captured *schemas.BifrostDecisionRequest
		p := decisionTestPlugin(decision, func(_ *schemas.BifrostContext, request *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
			captured = request
			return decisionChoiceResponse("SIMPLE"), nil
		})
		p.classifyDecisionComplexity(decisionTestContext(t), decisionTestInput())
		require.NotNil(t, captured)
		return choiceDescriptions(captured.Questions[0])
	}

	defaults := configstore.DefaultComplexityDecisionGuidance().Criteria[complexity.TierComplex]
	for _, model := range []string{"nimble-latest", "bespokelabs/Bespoke-Nimble-9B"} {
		criteria := capture(&complexity.DecisionConfig{Provider: "nimble", Model: model})
		text, ok := criteria[complexity.TierComplex].(string)
		require.True(t, ok, "%s must receive string criteria, got %T", model, criteria[complexity.TierComplex])
		assert.True(t, strings.HasPrefix(text, defaults.Definition+"\nSignals:\n- "+defaults.Signals[0]), "text: %q", text)
		assert.Contains(t, text, "\nExamples:\n- "+defaults.Examples[0])
	}

	// OpenAI's request conversion renders an object description as text, so an
	// OpenAI decisions model, like the default Jev model, keeps the object.
	for _, decision := range []*complexity.DecisionConfig{nil, {Provider: schemas.OpenAI, Model: "gpt-6-luna"}} {
		_, isObject := capture(decision)[complexity.TierComplex].(map[string]interface{})
		assert.True(t, isObject, "%v keeps object criteria", decision)
	}
}

func TestClassifyDecisionComplexityRecordsUsage(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		p := decisionTestPlugin(nil, func(_ *schemas.BifrostContext, _ *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
			return decisionChoiceResponse("SIMPLE"), nil
		})
		ctx := decisionTestContext(t)

		p.classifyDecisionComplexity(ctx, decisionTestInput())

		usage, ok := schemas.RoutingMetadataFromContext(ctx)
		require.True(t, ok)
		require.Len(t, usage.Calls, 1)
		call := usage.Calls[0]
		assert.Equal(t, schemas.DecisionRequest, call.RequestType)
		assert.Equal(t, string(schemas.Typesafe), *call.ProviderUsed)
		assert.Equal(t, "jev-1.13.0", *call.ModelUsed)
		assert.Equal(t, 30, *call.InputTokens)
		assert.Equal(t, 1, *call.OutputTokens)
		assert.True(t, call.CountTowardBudgets)
	})

	t.Run("billed failure", func(t *testing.T) {
		p := decisionTestPlugin(nil, func(_ *schemas.BifrostContext, _ *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
			bifrostErr := &schemas.BifrostError{Error: &schemas.ErrorField{Message: "upstream closed"}}
			bifrostErr.ExtraFields.BilledUsage = &schemas.BifrostLLMUsage{PromptTokens: 12}
			return nil, bifrostErr
		})
		ctx := decisionTestContext(t)

		p.classifyDecisionComplexity(ctx, decisionTestInput())

		usage, ok := schemas.RoutingMetadataFromContext(ctx)
		require.True(t, ok)
		require.Len(t, usage.Calls, 1)
		assert.Equal(t, configstore.DefaultComplexityDecisionModel, *usage.Calls[0].ModelUsed)
		assert.Equal(t, 12, *usage.Calls[0].InputTokens)
	})

	t.Run("unbilled failure", func(t *testing.T) {
		p := decisionTestPlugin(nil, func(_ *schemas.BifrostContext, _ *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
			return nil, &schemas.BifrostError{Error: &schemas.ErrorField{Message: "no keys found"}}
		})
		ctx := decisionTestContext(t)

		p.classifyDecisionComplexity(ctx, decisionTestInput())

		if usage, ok := schemas.RoutingMetadataFromContext(ctx); ok {
			assert.Empty(t, usage.Calls)
		}
	})
}

// TestClassifyComplexityInputDispatchesByClassifier pins classifier selection:
// The decision model as primary never touches semantic, and semantic with fallback "decision"
// reaches the decision model only when semantic has no tier.
func TestClassifyComplexityInputDispatchesByClassifier(t *testing.T) {
	calls := 0
	executor := func(_ *schemas.BifrostContext, _ *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
		calls++
		return decisionChoiceResponse("COMPLEX"), nil
	}

	t.Run("decision primary", func(t *testing.T) {
		calls = 0
		p := decisionTestPlugin(nil, executor)
		proposal := p.classifyComplexityInput(decisionTestContext(t), decisionTestInput())
		assert.Equal(t, 1, calls)
		assert.Equal(t, complexity.MechanismDecision, proposal.Mechanism)
	})

	t.Run("semantic unconfigured with decision fallback", func(t *testing.T) {
		calls = 0
		p := &RoutingPlugin{}
		p.complexityConfig.Store(&complexity.AnalyzerConfig{
			Classifier: complexity.ClassifierSemantic,
			Semantic:   &complexity.SemanticConfig{Fallback: configstore.ComplexitySemanticFallbackDecision},
		})
		p.SetDecisionRequestExecutor(executor)
		ctx := decisionTestContext(t)

		proposal := p.classifyComplexityInput(ctx, decisionTestInput())

		assert.Equal(t, 1, calls)
		assert.Equal(t, complexity.MechanismDecision, proposal.Mechanism)
		assert.True(t, hasRoutingLog(ctx, "falling back to the decision model"))
	})

	t.Run("semantic unconfigured without fallback", func(t *testing.T) {
		calls = 0
		p := &RoutingPlugin{}
		p.complexityConfig.Store(&complexity.AnalyzerConfig{Classifier: complexity.ClassifierSemantic})
		p.SetDecisionRequestExecutor(executor)

		proposal := p.classifyComplexityInput(decisionTestContext(t), decisionTestInput())

		assert.Zero(t, calls, "a configured decision executor must not run unless the decision model is selected")
		assert.Equal(t, complexity.MechanismSkipped, proposal.Mechanism)
	})
}

// hasRoutingLog reports whether any routing-engine log entry contains the fragment.
func hasRoutingLog(ctx *schemas.BifrostContext, fragment string) bool {
	for _, entry := range ctx.GetRoutingEngineLogs() {
		if strings.Contains(entry.Message, fragment) {
			return true
		}
	}
	return false
}

// TestClassifyDecisionComplexityMinConfidence pins the gate: an answer below
// min_confidence publishes no tier, one at or above it does, and an answer that
// reports no confidence is kept, since rejecting it would stop a model that
// never reports one from routing at all.
func TestClassifyDecisionComplexityMinConfidence(t *testing.T) {
	tests := []struct {
		name          string
		minConfidence float64
		confidence    *float64
		probabilities []float64 // SIMPLE, MEDIUM, COMPLEX
		wantTier      bool
		wantLog       string
	}{
		{name: "unset keeps a low answer", confidence: schemas.Ptr(0.01), wantTier: true},
		{name: "below is rejected", minConfidence: 0.8, confidence: schemas.Ptr(0.79), wantLog: "rejected: tier=COMPLEX confidence=0.79 below min_confidence=0.80"},
		{name: "equal is kept", minConfidence: 0.8, confidence: schemas.Ptr(0.8), wantTier: true},
		{name: "above is kept", minConfidence: 0.8, confidence: schemas.Ptr(0.95), wantTier: true},
		{name: "no confidence or probabilities is kept", minConfidence: 0.8, wantTier: true, wantLog: "reported no usable confidence"},
		{name: "derived below is rejected", minConfidence: 0.8, probabilities: []float64{0.1, 0.3, 0.6}, wantLog: "confidence=0.40 (derived from probabilities) below min_confidence=0.80"},
		{name: "derived above is kept", minConfidence: 0.8, probabilities: []float64{0.02, 0.03, 0.95}, wantTier: true, wantLog: "confidence=0.92 (derived from probabilities)"},
		{name: "derived from the chosen tier, not the likeliest", minConfidence: 0.5, probabilities: []float64{0.7, 0.2, 0.1}, wantLog: "confidence=0.00 (derived from probabilities) below min_confidence=0.50"},
		{name: "reported confidence is never replaced", minConfidence: 0.92, confidence: schemas.Ptr(0.9029), probabilities: []float64{0.0136, 0.0196, 0.9668}, wantLog: "confidence=0.90 below min_confidence=0.92"},
		{name: "distribution short of 1 is not derived", minConfidence: 0.8, probabilities: []float64{0.05, 0.05, 0.3}, wantTier: true, wantLog: "reported no usable confidence"},
		{name: "threshold off derives nothing", probabilities: []float64{0.1, 0.3, 0.6}, wantTier: true},
		{name: "confidence above 1 falls back to probabilities", minConfidence: 0.8, confidence: schemas.Ptr(1.5), probabilities: []float64{0.1, 0.3, 0.6}, wantLog: "confidence=0.40 (derived from probabilities) below min_confidence=0.80"},
		{name: "negative confidence falls back to probabilities", minConfidence: 0.8, confidence: schemas.Ptr(-0.2), probabilities: []float64{0.02, 0.03, 0.95}, wantTier: true, wantLog: "confidence=0.92 (derived from probabilities)"},
		{name: "out-of-range confidence alone is unusable", minConfidence: 0.8, confidence: schemas.Ptr(1.5), wantTier: true, wantLog: "reported no usable confidence"},
		{name: "NaN confidence falls back to probabilities", minConfidence: 0.8, confidence: schemas.Ptr(math.NaN()), probabilities: []float64{0.1, 0.3, 0.6}, wantLog: "confidence=0.40 (derived from probabilities) below min_confidence=0.80"},
		{name: "NaN confidence alone is unusable", minConfidence: 0.8, confidence: schemas.Ptr(math.NaN()), wantTier: true, wantLog: "reported no usable confidence"},
		{name: "infinite confidence alone is unusable", minConfidence: 0.8, confidence: schemas.Ptr(math.Inf(1)), wantTier: true, wantLog: "reported no usable confidence"},
		{name: "NaN probability derives nothing", minConfidence: 0.8, probabilities: []float64{0.1, math.NaN(), 0.6}, wantTier: true, wantLog: "reported no usable confidence"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			response := decisionChoiceResponse("COMPLEX")
			response.Answers[0].Confidence = tt.confidence
			for i, tier := range []string{"SIMPLE", "MEDIUM", "COMPLEX"} {
				if tt.probabilities != nil {
					response.Answers[0].Probabilities = append(response.Answers[0].Probabilities, schemas.DecisionProbability{Value: schemas.DecisionScalar{Str: schemas.Ptr(tier)}, Probability: tt.probabilities[i]})
				}
			}
			p := decisionTestPlugin(&complexity.DecisionConfig{MinConfidence: tt.minConfidence}, func(*schemas.BifrostContext, *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
				return response, nil
			})
			proposal := p.classifyDecisionComplexity(decisionTestContext(t), decisionTestInput())
			if tt.wantTier {
				require.NotNil(t, proposal.Result)
				assert.Equal(t, complexity.TierComplex, proposal.Result.Tier)
				assert.Equal(t, complexity.MechanismDecision, proposal.Mechanism)
			} else {
				assert.Nil(t, proposal.Result)
				assert.Equal(t, complexity.MechanismSkipped, proposal.Mechanism)
				assert.Equal(t, schemas.LogLevelInfo, proposal.LogLevel, "a low-confidence answer is expected behaviour, not a failure")
			}
			assert.Contains(t, proposal.LogMessage, tt.wantLog)
			if tt.minConfidence == 0 {
				assert.NotContains(t, proposal.LogMessage, "derived")
			}
		})
	}
}

// TestDecisionConfidenceFromProbabilities pins the formula's end points and the
// distributions it must refuse.
func TestDecisionConfidenceFromProbabilities(t *testing.T) {
	distribution := func(values map[string]float64) []schemas.DecisionProbability {
		out := make([]schemas.DecisionProbability, 0, len(values))
		for tier, probability := range values {
			out = append(out, schemas.DecisionProbability{Value: schemas.DecisionScalar{Str: schemas.Ptr(tier)}, Probability: probability})
		}
		return out
	}
	third := 1.0 / 3
	value, ok := decisionConfidenceFromProbabilities("COMPLEX", distribution(map[string]float64{"SIMPLE": third, "MEDIUM": third, "COMPLEX": third}))
	require.True(t, ok)
	assert.InDelta(t, 0, value, 1e-9, "an even spread is no confidence")
	value, ok = decisionConfidenceFromProbabilities("COMPLEX", distribution(map[string]float64{"SIMPLE": 0, "MEDIUM": 0, "COMPLEX": 1}))
	require.True(t, ok)
	assert.InDelta(t, 1, value, 1e-9)
	value, ok = decisionConfidenceFromProbabilities("COMPLEX", distribution(map[string]float64{"SIMPLE": 0.1, "MEDIUM": 0.1, "COMPLEX": 0.8}))
	require.True(t, ok)
	assert.InDelta(t, 0.7, value, 1e-9)
	value, ok = decisionConfidenceFromProbabilities("MEDIUM", distribution(map[string]float64{"SIMPLE": 0.1, "MEDIUM": 0.4, "COMPLEX": 0.5}))
	require.True(t, ok)
	assert.InDelta(t, 0.1, value, 1e-9, "a chosen tier that is not the likeliest scores its own probability")

	for name, refused := range map[string][]schemas.DecisionProbability{
		"empty":         nil,
		"missing tier":  distribution(map[string]float64{"SIMPLE": 0.5, "MEDIUM": 0.5}),
		"unknown tier":  distribution(map[string]float64{"SIMPLE": 0.5, "MEDIUM": 0.25, "OTHER": 0.25}),
		"sums below 1":  distribution(map[string]float64{"SIMPLE": 0.1, "MEDIUM": 0.1, "COMPLEX": 0.3}),
		"negative":      distribution(map[string]float64{"SIMPLE": -0.5, "MEDIUM": 0.5, "COMPLEX": 1}),
		"NaN chosen":    distribution(map[string]float64{"SIMPLE": 0.1, "MEDIUM": 0.1, "COMPLEX": math.NaN()}),
		"NaN other":     distribution(map[string]float64{"SIMPLE": math.NaN(), "MEDIUM": 0.1, "COMPLEX": 0.8}),
		"infinite":      distribution(map[string]float64{"SIMPLE": math.Inf(-1), "MEDIUM": math.Inf(1), "COMPLEX": 0.8}),
		"repeated tier": {{Value: schemas.DecisionScalar{Str: schemas.Ptr("SIMPLE")}, Probability: 0.5}, {Value: schemas.DecisionScalar{Str: schemas.Ptr("SIMPLE")}, Probability: 0.25}, {Value: schemas.DecisionScalar{Str: schemas.Ptr("COMPLEX")}, Probability: 0.25}},
	} {
		_, ok := decisionConfidenceFromProbabilities("COMPLEX", refused)
		assert.False(t, ok, name)
	}
}

// TestClassifyDecisionComplexityMinConfidenceKeepsUsage pins that a rejected
// answer is still billed: the decision call happened and the provider charged it.
func TestClassifyDecisionComplexityMinConfidenceKeepsUsage(t *testing.T) {
	response := decisionChoiceResponse("COMPLEX")
	response.Answers[0].Confidence = schemas.Ptr(0.1)
	p := decisionTestPlugin(&complexity.DecisionConfig{MinConfidence: 0.8}, func(*schemas.BifrostContext, *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
		return response, nil
	})
	ctx := decisionTestContext(t)
	proposal := p.classifyDecisionComplexity(ctx, decisionTestInput())
	require.Nil(t, proposal.Result)
	usage, ok := schemas.RoutingMetadataFromContext(ctx)
	require.True(t, ok)
	require.Len(t, usage.Calls, 1)
}

// BenchmarkClassifyDecisionComplexity measures the classifier around a stubbed
// decision call, so the numbers are the gateway's own cost, not the model's.
func BenchmarkClassifyDecisionComplexity(b *testing.B) {
	for _, bench := range []struct {
		name          string
		minConfidence float64
		derive        bool
	}{{"GateOff", 0, false}, {"GateKeeps", 0.5, false}, {"GateRejects", 0.95, false}, {"GateDerives", 0.5, true}} {
		b.Run(bench.name, func(b *testing.B) {
			confidence := 0.9
			response := decisionChoiceResponse("MEDIUM")
			response.Answers[0].Confidence = &confidence
			if bench.derive {
				response.Answers[0].Confidence = nil
				for _, tier := range []string{"SIMPLE", "MEDIUM", "COMPLEX"} {
					response.Answers[0].Probabilities = append(response.Answers[0].Probabilities, schemas.DecisionProbability{Value: schemas.DecisionScalar{Str: schemas.Ptr(tier)}, Probability: 1.0 / 3})
				}
			}
			p := decisionTestPlugin(&complexity.DecisionConfig{MinConfidence: bench.minConfidence}, func(*schemas.BifrostContext, *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
				return response, nil
			})
			input := decisionTestInput()
			b.ReportAllocs()
			for b.Loop() {
				ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
				p.classifyDecisionComplexity(ctx, input)
				ctx.Cancel()
			}
		})
	}
}

// TestNaceDecisionClassifier checks that a Nace decision model proposes a tier only when its
// confidence meets the minimum, and proposes none on a provider failure or a timeout.
func TestNaceDecisionClassifier(t *testing.T) {
	for _, test := range []struct {
		name             string
		confidence       float64
		failure, timeout bool
		wantTier         bool
	}{
		{name: "classifies", confidence: 0.9, wantTier: true},
		{name: "min_confidence", confidence: 0.4},
		{name: "provider_failure", failure: true},
		{name: "timeout", timeout: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			called := false
			p := decisionTestPlugin(&complexity.DecisionConfig{Provider: schemas.Nace, Model: "drex-max-v2", MinConfidence: 0.7, Timeout: 20 * time.Millisecond}, func(ctx *schemas.BifrostContext, req *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
				called = true
				require.Equal(t, schemas.Nace, req.Provider)
				require.Equal(t, "drex-max-v2", req.Model)
				if test.timeout {
					<-ctx.Done()
				}
				if test.failure || test.timeout {
					return nil, &schemas.BifrostError{Error: &schemas.ErrorField{Message: "nace unavailable"}}
				}
				response := decisionChoiceResponse("COMPLEX")
				response.Model = "drex-max-v2"
				response.Answers[0].Confidence = schemas.Ptr(test.confidence)
				return response, nil
			})
			proposal := p.classifyDecisionComplexity(decisionTestContext(t), decisionTestInput())
			require.True(t, called)
			if test.wantTier {
				require.NotNil(t, proposal.Result)
				require.Equal(t, complexity.TierComplex, proposal.Result.Tier)
				require.Equal(t, "nace/drex-max-v2", proposal.Model)
			} else {
				require.Nil(t, proposal.Result)
				require.Equal(t, complexity.MechanismSkipped, proposal.Mechanism)
			}
			if test.timeout {
				require.Contains(t, proposal.LogMessage, "timed out after 20ms")
			}
			if test.name == "min_confidence" {
				require.Contains(t, proposal.LogMessage, "below min_confidence=0.70")
			}
		})
	}
}

// TestNaceRouterQuestionWireContract sends the router's actual question through
// the provider and checks Drex's string-only instructions and choice criteria.
func TestNaceRouterQuestionWireContract(t *testing.T) {
	requests := make(chan *schemas.BifrostDecisionRequest, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		original := <-requests
		var body struct {
			Questions map[string]struct {
				Instructions any            `json:"instructions"`
				Criteria     map[string]any `json:"criteria"`
			} `json:"questions"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			w.WriteHeader(422)
			return
		}
		question := body.Questions[decisionComplexityQuestion]
		instruction, ok := question.Instructions.(string)
		if !ok {
			w.WriteHeader(422)
			return
		}
		originalQuestion := original.Questions[0]
		expected, err := providerUtils.MarshalSortedIndent(originalQuestion.Instructions.Value(), "", "  ")
		if !assert.NoError(t, err) || !assert.Equal(t, string(expected), instruction) || !assert.Len(t, question.Criteria, 3) {
			w.WriteHeader(422)
			return
		}
		for _, choice := range originalQuestion.Choices {
			key, err := choice.Key()
			if !assert.NoError(t, err) {
				w.WriteHeader(422)
				return
			}
			description := question.Criteria[key]
			text, ok := description.(string)
			if description != nil && !ok {
				w.WriteHeader(422)
				return
			}
			expected, err := providerUtils.MarshalSortedIndent(choice.Description.Value(), "", "  ")
			if !assert.NoError(t, err) || !assert.Equal(t, string(expected), text) {
				w.WriteHeader(422)
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		err = json.NewEncoder(w).Encode(map[string]any{
			"model":   "drex-max-v2",
			"answers": map[string]any{decisionComplexityQuestion: map[string]any{"type": "choice", "choice": "COMPLEX", "confidence": 0.9, "probabilities": map[string]float64{"SIMPLE": 0.02, "MEDIUM": 0.03, "COMPLEX": 0.95}}},
			"usage":   map[string]int{"input_tokens": 42, "output_tokens": 0},
		})
		assert.NoError(t, err)
	}))
	defer server.Close()
	provider, err := nace.NewNaceProvider(&schemas.ProviderConfig{NetworkConfig: schemas.NetworkConfig{BaseURL: server.URL, AllowPrivateNetwork: true}}, bifrost.NewNoOpLogger(), "2.5.0")
	require.NoError(t, err)
	plugin := decisionTestPlugin(&complexity.DecisionConfig{Provider: schemas.Nace, Model: "drex-max-v2", MinConfidence: 0.7}, func(ctx *schemas.BifrostContext, req *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
		requests <- req
		return provider.Decision(ctx, schemas.Key{Value: *schemas.NewSecretVar("test-key")}, req)
	})
	proposal := plugin.classifyDecisionComplexity(decisionTestContext(t), decisionTestInput())
	require.NotNil(t, proposal.Result, proposal.LogMessage)
	require.Equal(t, complexity.TierComplex, proposal.Result.Tier)
	require.Equal(t, "nace/drex-max-v2", proposal.Model)
}
