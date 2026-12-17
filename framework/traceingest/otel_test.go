package traceingest

import (
	"maps"
	"testing"
	"time"

	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func otelSpan(attrs map[string]any) *OTelSpan {
	start := time.Date(2026, 11, 12, 10, 0, 0, 0, time.UTC)
	return &OTelSpan{TraceID: "0af7651916cd43dd8448eb211c80319c", SpanID: "b7ad6b7169203331", ParentSpanID: "00f067aa0ba902b7", Name: "span", StartTime: start, EndTime: start.Add(time.Second), Attributes: attrs}
}

// TestMapOTelSpanReadsEveryConvention pins the mapping of each LLM convention on the OTLP wire onto
// the same Bifrost fields.
func TestMapOTelSpanReadsEveryConvention(t *testing.T) {
	t.Run("openinference with flattened messages", func(t *testing.T) {
		part := MapOTelSpan(otelSpan(map[string]any{
			"openinference.span.kind":                   "LLM",
			"llm.model_name":                            "gpt-4o",
			"llm.provider":                              "openai",
			"llm.token_count.prompt":                    int64(12),
			"llm.token_count.completion":                int64(5),
			"llm.token_count.total":                     int64(17),
			"llm.token_count.prompt_details.cache_read": int64(4),
			"llm.input_messages.0.message.role":         "system",
			"llm.input_messages.0.message.content":      "be brief",
			"llm.input_messages.1.message.role":         "user",
			"llm.input_messages.1.message.content":      "hi",
			"output.value":                              `{"id":"chatcmpl-123","choices":[{"message":{"content":"hello"}}]}`,
			"session.id":                                "sess-1",
			"user.id":                                   "u-1",
			"metadata":                                  `{"team":"search"}`,
			"tag.tags":                                  []any{"prod", "v2"},
			"custom.attribute":                          "kept",
		}))
		assert.Equal(t, logstore.TraceSpanKindLLM, part.Kind)
		assert.Equal(t, "gpt-4o", part.Model)
		assert.Equal(t, "openai", part.Provider)
		assert.Equal(t, 12, part.PromptTokens)
		assert.Equal(t, 5, part.CompletionTokens)
		assert.Equal(t, 17, part.TotalTokens)
		assert.Equal(t, 4, part.CachedReadTokens)
		assert.Equal(t, []any{
			map[string]any{"message": map[string]any{"role": "system", "content": "be brief"}},
			map[string]any{"message": map[string]any{"role": "user", "content": "hi"}},
		}, part.Input, "flattened message keys are rebuilt into a list")
		assert.Equal(t, "chatcmpl-123", part.ProviderResponseID, "the provider's response id is read from the raw output")
		assert.Equal(t, "sess-1", part.SessionID)
		assert.Equal(t, "u-1", part.UserID)
		assert.Equal(t, map[string]any{"team": "search"}, part.Metadata)
		assert.Equal(t, []string{"prod", "v2"}, part.Tags)
		assert.Equal(t, "kept", part.Attributes["custom.attribute"])
		assert.NotContains(t, part.Attributes, "output.value", "content folded into output is not stored twice")
		assert.NotContains(t, part.Attributes, "llm.input_messages.0.message.role")
		assert.Equal(t, []string{"00f067aa0ba902b7"}, part.ParentSpanIDs)
	})

	t.Run("otel gen_ai", func(t *testing.T) {
		part := MapOTelSpan(otelSpan(map[string]any{
			"gen_ai.operation.name":      "chat",
			"gen_ai.provider.name":       "anthropic",
			"gen_ai.request.model":       "claude-sonnet-5-5",
			"gen_ai.response.model":      "claude-sonnet-5-5-20260101",
			"gen_ai.response.id":         "msg_01",
			"gen_ai.usage.input_tokens":  int64(100),
			"gen_ai.usage.output_tokens": int64(20),
			"gen_ai.input.messages":      `[{"role":"user","parts":[{"type":"text","content":"hi"}]}]`,
			"gen_ai.output.messages":     `[{"role":"assistant","parts":[{"type":"text","content":"hello"}]}]`,
		}))
		assert.Equal(t, logstore.TraceSpanKindLLM, part.Kind)
		assert.Equal(t, "claude-sonnet-5-5-20260101", part.Model, "the response model wins over the requested one")
		assert.Equal(t, "anthropic", part.Provider)
		assert.Equal(t, "msg_01", part.ProviderResponseID)
		assert.Equal(t, 100, part.PromptTokens)
		assert.Equal(t, 20, part.CompletionTokens)
		require.IsType(t, []any{}, part.Input)
	})

	t.Run("langfuse", func(t *testing.T) {
		part := MapOTelSpan(otelSpan(map[string]any{
			"langfuse.observation.type":            "generation",
			"langfuse.observation.input":           `[{"role":"user","content":"hi"}]`,
			"langfuse.observation.output":          "hello",
			"langfuse.observation.model.name":      "gpt-4o-mini",
			"langfuse.observation.usage_details":   `{"input":7,"output":2,"total":9}`,
			"langfuse.observation.cost_details":    `{"total":0.0003}`,
			"langfuse.observation.metadata.source": "cron",
			// v5 SDKs JSON-encode every metadata value, strings included: a bare number is a number,
			// and the string "123" arrives quoted.
			"langfuse.observation.metadata.team":  `"growth"`,
			"langfuse.observation.metadata.count": "123",
			"langfuse.observation.metadata.flag":  "true",
			"langfuse.observation.metadata.code":  `"123"`,
			// A nested key is encoded the same way, at its own level.
			"langfuse.observation.metadata.config.region": `"eu"`,
			"langfuse.trace.metadata.limits":              `{"max":3}`,
			"langfuse.session.id":                         "s-9",
			"langfuse.user.id":                            "u-9",
			"langfuse.trace.tags":                         []any{"nightly"},
			"langfuse.environment":                        "staging",
		}))
		assert.Equal(t, logstore.TraceSpanKindLLM, part.Kind)
		assert.Equal(t, "hello", part.Output)
		assert.Equal(t, "gpt-4o-mini", part.Model)
		assert.Equal(t, 7, part.PromptTokens)
		assert.Equal(t, 9, part.TotalTokens)
		require.NotNil(t, part.Cost)
		assert.InDelta(t, 0.0003, *part.Cost, 1e-12, "a cost the SDK sent is kept")
		assert.Equal(t, map[string]any{"source": "cron", "team": "growth", "count": float64(123), "flag": true, "code": "123", "limits": map[string]any{"max": float64(3)}, "config": map[string]any{"region": "eu"}}, part.Metadata)
		assert.Equal(t, "s-9", part.SessionID)
		assert.Equal(t, "staging", part.Environment)
		assert.Equal(t, []string{"nightly"}, part.Tags)
	})

	t.Run("langfuse metadata object keeps the quotes inside its values", func(t *testing.T) {
		part := MapOTelSpan(otelSpan(map[string]any{
			"langfuse.observation.type": "span",
			// A whole object is parsed once. A quoted string inside it is the user's value.
			"langfuse.observation.metadata.config":      `{"literal":"\"growth\""}`,
			"langfuse.observation.metadata.region.zone": `"eu"`,
			"langfuse.trace.metadata.labels":            `{"name":"\"quoted\""}`,
		}))
		assert.Equal(t, map[string]any{
			"config": map[string]any{"literal": `"growth"`},
			"region": map[string]any{"zone": "eu"},
			"labels": map[string]any{"name": `"quoted"`},
		}, part.Metadata)
	})

	t.Run("langfuse before v5 sends string metadata unencoded", func(t *testing.T) {
		span := otelSpan(map[string]any{
			"langfuse.observation.type":             "span",
			"langfuse.observation.metadata.literal": `"growth"`,
			"langfuse.trace.metadata.team":          `"growth"`,
			"langfuse.trace.metadata.retries":       "3",
			"langfuse.trace.metadata.exact":         `"3"`,
			"langfuse.trace.metadata.shadow":        "true",
		})
		span.Scope, span.ScopeVersion = "langfuse-sdk", "4.0.0"
		assert.Equal(t, map[string]any{"literal": `"growth"`, "team": `"growth"`, "retries": "3", "exact": `"3"`, "shadow": "true"}, MapOTelSpan(span).Metadata, "a v4 value is kept as sent, quote characters and digits included")

		span.ScopeVersion = "5.1.0"
		want := map[string]any{"literal": "growth", "team": "growth", "retries": float64(3), "exact": "3", "shadow": true}
		assert.Equal(t, want, MapOTelSpan(span).Metadata, "v5 JSON-encodes every value, so trace metadata numbers and booleans decode")

		span.ScopeVersion = ""
		assert.Equal(t, want, MapOTelSpan(span).Metadata, "an unknown version is read as v5")
	})

	t.Run("openllmetry", func(t *testing.T) {
		part := MapOTelSpan(otelSpan(map[string]any{
			"traceloop.span.kind":         "workflow",
			"traceloop.entity.input":      `{"inputs":{"q":"hi"}}`,
			"traceloop.entity.output":     `{"outputs":"ok"}`,
			"gen_ai.prompt.0.role":        "user",
			"gen_ai.prompt.0.content":     "hi",
			"gen_ai.completion.0.content": "hello",
		}))
		assert.Equal(t, logstore.TraceSpanKindChain, part.Kind)
		assert.Equal(t, []any{map[string]any{"role": "user", "content": "hi"}}, part.Input, "legacy indexed prompt keys are rebuilt")
	})

	t.Run("vercel ai sdk", func(t *testing.T) {
		inner := MapOTelSpan(otelSpan(map[string]any{
			"ai.operationId":            "ai.generateText.doGenerate",
			"ai.model.id":               "gpt-4o",
			"ai.model.provider":         "openai.chat",
			"ai.prompt.messages":        `[{"role":"user","content":"hi"}]`,
			"ai.response.text":          "hello",
			"ai.response.id":            "chatcmpl-9",
			"ai.usage.promptTokens":     int64(3),
			"ai.usage.completionTokens": int64(1),
		}))
		assert.Equal(t, logstore.TraceSpanKindLLM, inner.Kind)
		assert.Equal(t, 3, inner.PromptTokens)
		assert.Equal(t, "chatcmpl-9", inner.ProviderResponseID)
		outer := MapOTelSpan(otelSpan(map[string]any{"ai.operationId": "ai.generateText", "ai.usage.promptTokens": int64(3)}))
		assert.Equal(t, logstore.TraceSpanKindFunction, outer.Kind, "the outer span repeats the inner call's usage and must not count as a model call")
	})

	t.Run("mlflow", func(t *testing.T) {
		part := MapOTelSpan(otelSpan(map[string]any{
			"mlflow.spanType":        `"CHAT_MODEL"`,
			"mlflow.spanInputs":      `{"messages":[{"role":"user","content":"hi"}]}`,
			"mlflow.spanOutputs":     `{"content":"hello"}`,
			"mlflow.chat.tokenUsage": `{"input_tokens":4,"output_tokens":2,"total_tokens":6}`,
		}))
		assert.Equal(t, logstore.TraceSpanKindLLM, part.Kind)
		assert.Equal(t, 6, part.TotalTokens)
	})
}

// TestMapOTelSpanNeverDropsASpan pins the raw-storage rule: a span no convention explains is kept
// as kind unknown with every attribute, and an HTTP client span is recognised so the tree can hide it.
func TestMapOTelSpanNeverDropsASpan(t *testing.T) {
	span := otelSpan(map[string]any{"db.system": "postgresql", "db.statement": "select 1"})
	span.StatusError, span.StatusMessage = true, "timeout"
	span.Resource = map[string]any{"service.name": "api", "deployment.environment": "prod"}
	part := MapOTelSpan(span)
	assert.Empty(t, part.Kind, "the fold stores an empty kind as unknown")
	assert.Equal(t, "select 1", part.Attributes["db.statement"])
	assert.Equal(t, logstore.TraceSpanStatusError, part.Status)
	assert.Equal(t, "timeout", part.Error)
	assert.Equal(t, "prod", part.Environment)
	assert.Equal(t, span.Resource, part.Attributes["resource"])

	http := MapOTelSpan(otelSpan(map[string]any{"http.request.method": "POST", "url.full": "https://api.openai.com/v1/chat/completions"}))
	assert.Equal(t, logstore.TraceSpanKindHTTP, http.Kind)
}

// A cost or token attribute that is not a finite number is treated as absent, so the part can be
// stored.
func TestMapOTelSpanIgnoresNonFiniteNumbers(t *testing.T) {
	part := MapOTelSpan(otelSpan(map[string]any{"gen_ai.usage.cost": "NaN", "llm.cost.total": "-Infinity", "gen_ai.usage.input_tokens": "Inf"}))
	assert.Nil(t, part.Cost)
	assert.Zero(t, part.PromptTokens)
	_, err := part.toStoredPart("p1", logstore.TraceSourceOTel, time.Now(), nil)
	assert.NoError(t, err)
}

// A span attribute that shares a name with the resource, the events or the links is kept: the
// structured value is stored beside it under an otel.-prefixed name instead of replacing it.
func TestMapOTelSpanKeepsAttributesNamedLikeItsStructuredFields(t *testing.T) {
	span := otelSpan(map[string]any{"links": "from the span", "events": "also kept", "resource": "mine"})
	span.Resource = map[string]any{"service.name": "api"}
	span.Events = []OTelEvent{{Name: "retry", Time: time.Unix(1, 0)}}
	span.Links = []OTelLink{{TraceID: "t2", SpanID: "s2"}}
	part := MapOTelSpan(span)
	assert.Equal(t, "from the span", part.Attributes["links"])
	assert.Equal(t, "also kept", part.Attributes["events"])
	assert.Equal(t, "mine", part.Attributes["resource"])
	assert.Len(t, part.Attributes["otel.links"], 1)
	assert.Len(t, part.Attributes["otel.events"], 1)
	assert.Equal(t, span.Resource, part.Attributes["otel.resource"])

	plain := otelSpan(map[string]any{"db.system": "postgresql"})
	plain.Links = []OTelLink{{TraceID: "t2", SpanID: "s2"}}
	assert.Len(t, MapOTelSpan(plain).Attributes["links"], 1, "without a clash the links keep their name")
}

// TestMapOTelSpanKeepsAnUnusedContentFallback pins that a content attribute is consumed only when
// it fills a field: a fallback the span does not need stays in Attributes as received.
func TestMapOTelSpanKeepsAnUnusedContentFallback(t *testing.T) {
	part := MapOTelSpan(otelSpan(map[string]any{
		"openinference.span.kind":              "LLM",
		"llm.input_messages.0.message.role":    "user",
		"llm.input_messages.0.message.content": "hi",
		"input.value":                          "raw request",
	}))
	assert.Equal(t, []any{map[string]any{"message": map[string]any{"role": "user", "content": "hi"}}}, part.Input, "the indexed messages fill the input")
	assert.Equal(t, "raw request", part.Attributes["input.value"], "the unused fallback is kept")
}

// TestMapOTelSpanClassifiesIndexedContentWithoutRoleOrText pins that an indexed message family is
// content whatever keys it holds: an output that carries only tool-call arguments is folded into
// the output, so hiding content removes it.
func TestMapOTelSpanClassifiesIndexedContentWithoutRoleOrText(t *testing.T) {
	for _, prefix := range []string{"llm.output_messages", "gen_ai.completion"} {
		part := MapOTelSpan(otelSpan(map[string]any{
			prefix + ".0.message.tool_calls.0.tool_call.function.arguments": `{"secret":"x"}`,
		}))
		require.NotNil(t, part.Output, prefix)
		part.hideContent()
		assert.Empty(t, part.Attributes[prefix+".0.message.tool_calls.0.tool_call.function.arguments"], prefix)
		assert.NotContains(t, part.Attributes, prefix+".0.message.tool_calls.0.tool_call.function.arguments", prefix)
	}
}

// TestMapOTelSpanRebuildsFamiliesSafely pins how flattened keys are rebuilt: a key that is both a
// leaf and a parent keeps its children and leaves the leaf as an attribute, whatever the map order;
// the decoded span's own maps are never rewritten; and a metadata family is an object at its root
// even when its keys are numbers.
func TestMapOTelSpanRebuildsFamiliesSafely(t *testing.T) {
	t.Run("a leaf that is also a parent", func(t *testing.T) {
		for range 20 {
			part := MapOTelSpan(otelSpan(map[string]any{
				"llm.output_messages.0.message":      "plain text",
				"llm.output_messages.0.message.role": "assistant",
			}))
			assert.Equal(t, []any{map[string]any{"message": map[string]any{"role": "assistant"}}}, part.Output)
			assert.Equal(t, "plain text", part.Attributes["llm.output_messages.0.message"], "the leaf stays an attribute")
			assert.Contains(t, part.contentAttributes, "llm.output_messages.0.message", "and is content")
		}
	})
	t.Run("a map the span owns is not rewritten", func(t *testing.T) {
		child := map[string]any{"0": "a", "1": "b"}
		owned := map[string]any{"extra": child}
		part := MapOTelSpan(otelSpan(map[string]any{"llm.input_messages.0.message.owned": owned}))
		assert.Equal(t, []any{map[string]any{"message": map[string]any{"owned": map[string]any{"extra": []any{"a", "b"}}}}}, part.Input,
			"the rebuilt tree turns the numbered child into a list")
		assert.Equal(t, map[string]any{"0": "a", "1": "b"}, child, "the span's own nested map stays a map")
		assert.Equal(t, map[string]any{"extra": child}, owned)
	})
	t.Run("metadata with numeric keys", func(t *testing.T) {
		part := MapOTelSpan(otelSpan(map[string]any{"langfuse.observation.metadata.0": "owner"}))
		assert.Equal(t, map[string]any{"0": "owner"}, part.Metadata)
	})
}

// TestMapOTelSpanClassifiesVercelContentWithoutAnOperation pins that the Vercel AI SDK content keys
// are content whether or not the span names an operation: a span that carries ai.prompt alone keeps
// it as an attribute, which hiding content removes and masking rewrites.
func TestMapOTelSpanClassifiesVercelContentWithoutAnOperation(t *testing.T) {
	part := MapOTelSpan(otelSpan(map[string]any{"ai.prompt": "my secret", "ai.response.text": "reply", "other": "kept"}))
	assert.Equal(t, "my secret", part.Attributes["ai.prompt"], "the span's attributes are kept as received")
	masked := MapOTelSpan(otelSpan(map[string]any{"ai.prompt": "my secret"}))
	masked.MaskContent(func(any) any { return "***" })
	assert.Equal(t, "***", masked.Attributes["ai.prompt"], "masking reaches the prompt")
	part.hideContent()
	assert.NotContains(t, part.Attributes, "ai.prompt")
	assert.NotContains(t, part.Attributes, "ai.response.text")
	assert.Equal(t, "kept", part.Attributes["other"])
}

// TestMapOTelSpanClassifiesVercelLinkContentWhateverTheSpanOperation pins that a link's Vercel
// content keys are classified on the link's own attributes: a span that names an operation does not
// change how a link holding only ai.prompt is read, so hiding and masking reach that prompt.
func TestMapOTelSpanClassifiesVercelLinkContentWhateverTheSpanOperation(t *testing.T) {
	build := func() *SpanPart {
		span := otelSpan(map[string]any{"ai.operationId": "ai.generateText.doGenerate"})
		span.Links = []OTelLink{{TraceID: "other", SpanID: "o", Attributes: map[string]any{"ai.prompt": "secret", "kept": "v"}}}
		return MapOTelSpan(span)
	}
	linkAttributes := func(part *SpanPart) map[string]any {
		links := part.Attributes[part.linksKey].([]any)
		return links[0].(map[string]any)["attributes"].(map[string]any)
	}
	masked := build()
	masked.MaskContent(func(any) any { return "***" })
	assert.Equal(t, "***", linkAttributes(masked)["ai.prompt"])
	assert.Equal(t, "v", linkAttributes(masked)["kept"])
	hidden := build()
	hidden.hideContent()
	assert.NotContains(t, linkAttributes(hidden), "ai.prompt")
	assert.Equal(t, "v", linkAttributes(hidden)["kept"])
}

// TestMapOTelSpanClassifiesLinkContentKeysWithoutTheSameKeyOnTheSpan pins that a content key found
// only on a link, whether a system instruction, an OpenInference content key or a member of a
// content family, is dropped from the link when content is hidden and rewritten when it is masked,
// and that the stored payload keeps no trace of the secret.
func TestMapOTelSpanClassifiesLinkContentKeysWithoutTheSameKeyOnTheSpan(t *testing.T) {
	for _, key := range []string{"gen_ai.system_instructions", "input.value", "llm.input_messages.0.message.content"} {
		t.Run(key, func(t *testing.T) {
			build := func() *SpanPart {
				span := otelSpan(map[string]any{"unrelated": "x"})
				span.Links = []OTelLink{{TraceID: "other", SpanID: "o", Attributes: map[string]any{key: "secret", "kept": "v"}}}
				return MapOTelSpan(span)
			}
			linkAttributes := func(part *SpanPart) map[string]any {
				links := part.Attributes[part.linksKey].([]any)
				return links[0].(map[string]any)["attributes"].(map[string]any)
			}
			hidden := build()
			hidden.hideContent()
			assert.NotContains(t, linkAttributes(hidden), key)
			assert.Equal(t, "v", linkAttributes(hidden)["kept"])
			masked := build()
			masked.MaskContent(func(any) any { return "***" })
			assert.Equal(t, "***", linkAttributes(masked)[key])
			assert.Equal(t, "v", linkAttributes(masked)["kept"])
			stored, err := hidden.toStoredPart("p1", logstore.TraceSourceOTel, time.Now(), nil)
			require.NoError(t, err)
			assert.NotContains(t, stored.Payload, "secret")
		})
	}
}

// TestMapOTelSpanFamilyChildrenWinOverADecodedParent pins the tree rule for a key that is both a
// leaf and the parent of others: whichever the map iterates first, the children stay in the tree and
// the parent stays an attribute.
func TestMapOTelSpanFamilyChildrenWinOverADecodedParent(t *testing.T) {
	for range 200 {
		part := MapOTelSpan(otelSpan(map[string]any{
			"llm.input_messages.0.message":         `{"content":"parent"}`,
			"llm.input_messages.0.message.content": "child",
		}))
		input, ok := part.Input.([]any)
		require.True(t, ok, "%v", part.Input)
		assert.Equal(t, map[string]any{"message": map[string]any{"content": "child"}}, input[0])
		assert.Equal(t, `{"content":"parent"}`, part.Attributes["llm.input_messages.0.message"])
	}
}

// TestMapOTelSpanKeepsAttributesThatShareAGeneratedName pins that an attribute named like one the
// mapper adds (resource, events, otel.scope.name, otel.span.kind) is kept beside it, not overwritten.
func TestMapOTelSpanKeepsAttributesThatShareAGeneratedName(t *testing.T) {
	span := otelSpan(map[string]any{
		"resource": "mine", "events": "mine", "otel.scope.name": "mine", "otel.span.kind": "mine",
	})
	span.Kind, span.Scope = "client", "scope"
	span.Resource = map[string]any{"service.name": "svc"}
	span.Events = []OTelEvent{{Name: "e", Time: span.StartTime}}
	part := MapOTelSpan(span)
	assert.Equal(t, "client", part.Attributes["otel.span.kind"])
	assert.Equal(t, "scope", part.Attributes["otel.scope.name"])
	for _, name := range []string{"otel.scope.name", "otel.span.kind"} {
		assert.Equal(t, "mine", part.Attributes["otel.attribute."+name], name)
	}
	// The structured parts step aside instead (structuredKey): the received attribute keeps its name.
	assert.Equal(t, "mine", part.Attributes["resource"])
	assert.Equal(t, "mine", part.Attributes["events"])
	assert.Equal(t, span.Resource, part.Attributes["otel.resource"])
	assert.IsType(t, []any{}, part.Attributes["otel.events"])
}

// TestMapOTelSpanTreatsGenAISystemInstructionsAsContent pins that gen_ai.system_instructions, which
// the GenAI conventions send beside the chat history, is hidden with the content and masked with it.
func TestMapOTelSpanTreatsGenAISystemInstructionsAsContent(t *testing.T) {
	attrs := map[string]any{"gen_ai.system_instructions": "you are a secret agent", "gen_ai.request.model": "m", "other": "kept"}
	part := MapOTelSpan(otelSpan(attrs))
	assert.Equal(t, "you are a secret agent", part.Attributes["gen_ai.system_instructions"], "kept while content is logged")
	part.hideContent()
	assert.NotContains(t, part.Attributes, "gen_ai.system_instructions")
	assert.Equal(t, "kept", part.Attributes["other"])
	masked := MapOTelSpan(otelSpan(attrs))
	masked.MaskContent(func(any) any { return "***" })
	assert.Equal(t, "***", masked.Attributes["gen_ai.system_instructions"])
}

// TestMapOTelSpanReadsVercelMetadataWithoutAnOperationID pins that ai.telemetry.metadata.* is stored
// as metadata whether or not ai.operationId is present, since masking reaches metadata only.
func TestMapOTelSpanReadsVercelMetadataWithoutAnOperationID(t *testing.T) {
	for _, withOperation := range []bool{false, true} {
		attrs := map[string]any{"ai.telemetry.metadata.team": "blue"}
		if withOperation {
			attrs["ai.operationId"] = "ai.generateText"
		}
		part := MapOTelSpan(otelSpan(attrs))
		assert.Equal(t, "blue", part.Metadata["team"], "operation id present: %v", withOperation)
		assert.NotContains(t, part.Attributes, "ai.telemetry.metadata.team", "operation id present: %v", withOperation)
	}
}

// TestMapOTelSpanCountsVercelEmbeddingTokensOnTheProviderCall pins that ai.usage.tokens becomes the
// prompt tokens of the provider embedding span only, so the outer span's repeat is not counted.
func TestMapOTelSpanCountsVercelEmbeddingTokensOnTheProviderCall(t *testing.T) {
	inner := MapOTelSpan(otelSpan(map[string]any{"ai.operationId": "ai.embed.doEmbed", "ai.usage.tokens": int64(12)}))
	assert.Equal(t, logstore.TraceSpanKindEmbedding, inner.Kind)
	assert.Equal(t, 12, inner.PromptTokens)
	outer := MapOTelSpan(otelSpan(map[string]any{"ai.operationId": "ai.embed", "ai.usage.tokens": int64(12)}))
	assert.Zero(t, outer.PromptTokens)
}

// TestMapOTelSpanTreatsOpenInferenceDocumentsAsContent pins that retrieved text, reranker input and
// output documents and embedding input text are hidden with the content and masked with it, in the
// flattened and the structured form, whether or not Input or Output is filled.
func TestMapOTelSpanTreatsOpenInferenceDocumentsAsContent(t *testing.T) {
	content := map[string]any{
		"retrieval.documents.0.document.content":       "secret passage",
		"reranker.query":                               "secret query",
		"reranker.input_documents.0.document.content":  "secret candidate",
		"reranker.output_documents.0.document.content": "secret ranked",
		"embedding.embeddings.0.embedding.text":        "secret text",
		"retrieval.documents":                          `[{"document":{"content":"secret structured"}}]`,
		"input.documents":                              "secret input documents",
		"output.documents":                             "secret output documents",
	}
	for _, filled := range []bool{false, true} {
		attrs := map[string]any{"openinference.span.kind": "RETRIEVER", "other": "kept", "embedding.model_name": "m"}
		maps.Copy(attrs, content)
		if filled {
			attrs["input.value"], attrs["output.value"] = "q", "a"
		}
		part := MapOTelSpan(otelSpan(attrs))
		for key, want := range content {
			assert.Equal(t, want, part.Attributes[key], "%s kept while content is logged (input filled: %v)", key, filled)
		}
		masked := MapOTelSpan(otelSpan(attrs))
		masked.MaskContent(func(any) any { return "***" })
		for key := range content {
			assert.Equal(t, "***", masked.Attributes[key], "%s masked (input filled: %v)", key, filled)
		}
		part.hideContent()
		for key := range content {
			assert.NotContains(t, part.Attributes, key, "%s hidden (input filled: %v)", key, filled)
		}
		assert.Equal(t, "kept", part.Attributes["other"])
		assert.Equal(t, "m", part.Attributes["embedding.model_name"], "a model name is not content")
	}
}

// TestMapOTelSpanClassifiesGenAIRetrievalAsRetriever pins that gen_ai.operation.name retrieval wins
// over the LLM fallback a provider name triggers.
func TestMapOTelSpanClassifiesGenAIRetrievalAsRetriever(t *testing.T) {
	part := MapOTelSpan(otelSpan(map[string]any{"gen_ai.operation.name": "retrieval", "gen_ai.provider.name": "openai"}))
	assert.Equal(t, logstore.TraceSpanKindRetriever, part.Kind)
	fallback := MapOTelSpan(otelSpan(map[string]any{"gen_ai.provider.name": "openai"}))
	assert.Equal(t, logstore.TraceSpanKindLLM, fallback.Kind)
}

// TestKindForCoversEverySDKSpanType pins a kind for every span type the pinned SDK releases can send:
// Braintrust 0.49.2 SpanTypeAttribute, OpenInference 0.1.43 span kinds, Langfuse 5 observation types.
// A type with no mapping would land as "unknown" and lose its icon and filter in the Traces view.
func TestKindForCoversEverySDKSpanType(t *testing.T) {
	sdkTypes := map[string][]string{
		"braintrust":    {"llm", "score", "function", "eval", "task", "tool", "automation", "facet", "preprocessor", "classifier", "review", "decision", "question", "log"},
		"openinference": {"TOOL", "CHAIN", "LLM", "RETRIEVER", "EMBEDDING", "AGENT", "RERANKER", "GUARDRAIL", "EVALUATOR", "PROMPT", "DECISION"},
		"langfuse":      {"span", "generation", "event", "agent", "tool", "chain", "retriever", "evaluator", "embedding", "guardrail"},
	}
	for sdk, types := range sdkTypes {
		for _, name := range types {
			assert.NotEmpty(t, KindFor(name), "%s span type %q has no Bifrost kind", sdk, name)
		}
	}
	assert.Equal(t, logstore.TraceSpanKindFunction, KindFor("decision"))
	assert.Equal(t, logstore.TraceSpanKindTask, KindFor("question"))
	assert.Equal(t, logstore.TraceSpanKindEvent, KindFor("log"))
}

// TestMapOTelSpanNamesToolSpansAfterTheirTool pins that a tool span named only after its operation
// ("execute_tool", Vercel's "ai.toolCall") takes the tool's name, so the tree does not read the same
// word on every tool. A name the instrumentation chose is kept.
func TestMapOTelSpanNamesToolSpansAfterTheirTool(t *testing.T) {
	named := func(name string, attrs map[string]any) string {
		span := otelSpan(attrs)
		span.Name = name
		return MapOTelSpan(span).Name
	}
	assert.Equal(t, "get_weather", named("execute_tool", map[string]any{"gen_ai.operation.name": "execute_tool", "gen_ai.tool.name": "get_weather"}))
	assert.Equal(t, "lookup", named("ai.toolCall", map[string]any{"ai.operationId": "ai.toolCall", "ai.toolCall.name": "lookup"}))
	assert.Equal(t, "execute_tool get_weather", named("execute_tool get_weather", map[string]any{"gen_ai.operation.name": "execute_tool", "gen_ai.tool.name": "get_weather"}))
	assert.Equal(t, "my step", named("my step", map[string]any{"ai.operationId": "ai.toolCall", "ai.toolCall.name": "lookup"}))
}

// benchOTelSpans are spans as the SDKs send them, one per convention, sized like real traffic.
func benchOTelSpans() map[string]*OTelSpan {
	withAttrs := func(attrs map[string]any) *OTelSpan {
		span := otelSpan(attrs)
		span.Kind, span.Scope = "internal", "bench"
		span.Resource = map[string]any{"service.name": "bench", "telemetry.sdk.language": "python"}
		return span
	}
	return map[string]*OTelSpan{
		"openinference": withAttrs(map[string]any{
			"openinference.span.kind": "LLM", "llm.model_name": "gpt-4o", "llm.provider": "openai",
			"llm.invocation_parameters":             `{"temperature":0}`,
			"llm.input_messages.0.message.role":     "system",
			"llm.input_messages.0.message.content":  "Answer from context.",
			"llm.input_messages.1.message.role":     "user",
			"llm.input_messages.1.message.content":  "Who wrote Dune?",
			"llm.output_messages.0.message.role":    "assistant",
			"llm.output_messages.0.message.content": "Frank Herbert.",
			"llm.token_count.prompt":                int64(18), "llm.token_count.completion": int64(4), "llm.token_count.total": int64(22),
			"llm.cost.total": 0.00015, "session.id": "s-1", "user.id": "u-1", "tag.tags": []any{"rag", "sample"},
			"metadata": `{"tenant":"acme"}`, "input.value": "Who wrote Dune?", "output.value": "Frank Herbert.",
		}),
		"genai": withAttrs(map[string]any{
			"gen_ai.operation.name": "chat", "gen_ai.provider.name": "openai", "gen_ai.request.model": "gpt-4o",
			"gen_ai.response.model": "gpt-4o-2024-11-20", "gen_ai.response.id": "chatcmpl-1", "gen_ai.conversation.id": "s-1",
			"gen_ai.input.messages":     `[{"role":"system","parts":[{"type":"text","content":"You report the weather."}]},{"role":"user","parts":[{"type":"text","content":"Weather in Oslo?"}]}]`,
			"gen_ai.output.messages":    `[{"role":"assistant","parts":[{"type":"tool_call","id":"call_1","name":"get_weather","arguments":{"city":"Oslo"}}]}]`,
			"gen_ai.usage.input_tokens": int64(30), "gen_ai.usage.output_tokens": int64(9), "gen_ai.request.temperature": 0.1,
		}),
		"langfuse": withAttrs(map[string]any{
			"langfuse.observation.type": "generation", "langfuse.observation.model.name": "claude-sonnet-5-5",
			"langfuse.observation.input":         `[{"role":"user","content":"Plan 3 days in Lisbon"}]`,
			"langfuse.observation.output":        "Day 1 Alfama, Day 2 Belem, Day 3 Sintra.",
			"langfuse.observation.usage_details": `{"input":41,"output":12,"cache_read_input_tokens":20}`,
			"langfuse.observation.cost_details":  `{"total":0.0012}`,
			"langfuse.session.id":                "s-1", "langfuse.user.id": "u-1", "langfuse.environment": "staging",
			"langfuse.trace.tags": []any{"travel"}, "langfuse.trace.metadata.team": `"growth"`,
			"langfuse.observation.metadata.source": `"cron"`,
		}),
		// A span no convention claims: the common case for HTTP and framework spans in a trace.
		"plain": withAttrs(map[string]any{
			"http.request.method": "POST", "url.full": "https://api.openai.com/v1/chat/completions",
			"http.response.status_code": int64(200), "server.address": "api.openai.com", "network.protocol.version": "1.1",
		}),
	}
}

// BenchmarkMapOTelSpan measures mapping one OTLP span of each convention onto a span part.
func BenchmarkMapOTelSpan(b *testing.B) {
	for name, span := range benchOTelSpans() {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				MapOTelSpan(span)
			}
		})
	}
}
