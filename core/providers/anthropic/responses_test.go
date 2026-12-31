package anthropic

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/providers/openai"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
)

// file_content takes precedence over file_data / file_url / file_id when converting to Anthropic,
// on both the Chat and the Responses converter.
func TestCustomDocumentContentTakesPrecedence(t *testing.T) {
	content := json.RawMessage(`[{"type":"text","text":"Budget: $4.2M."}]`)
	chatBlock := ConvertToAnthropicDocumentBlock(schemas.ChatContentBlock{Type: schemas.ChatContentBlockTypeFile, File: &schemas.ChatInputFile{
		FileContent: content, FileData: schemas.Ptr("aGVsbG8="), FileURL: schemas.Ptr("https://example.com/a.pdf"), FileID: schemas.Ptr("file_1"),
	}})
	responsesBlock := ConvertResponsesFileBlockToAnthropic(&schemas.ResponsesInputMessageContentBlockFile{
		FileContent: content, FileData: schemas.Ptr("aGVsbG8="), FileURL: schemas.Ptr("https://example.com/a.pdf"),
	}, schemas.Ptr("file_1"), nil, nil)
	for name, block := range map[string]AnthropicContentBlock{"chat": chatBlock, "responses": responsesBlock} {
		src := block.Source.SourceObj
		if src == nil || src.Type != "content" || string(src.Content) != string(content) || src.Data != nil || src.URL != nil || src.FileID != nil {
			t.Fatalf("%s: file_content must be the only source, got %+v", name, src)
		}
	}
}

func TestCustomDocumentContentRoundTrip(t *testing.T) {
	for _, sourceType := range []string{"content", "content_block"} {
		for _, content := range []string{`"Budget: $4.2M."`, `[{"type":"text","text":"Budget: $4.2M."},{"type":"text","text":"Audit: March."}]`} {
			// content_block is retained only as Bifrost's compatibility spelling;
			// current Anthropic requests and the rendered output use content.
			body := `{"model":"claude-haiku-5-5","max_tokens":128,"thinking":{"type":"disabled"},"messages":[{"role":"user","content":[{"type":"document","title":"pack","source":{"type":"` + sourceType + `","content":` + content + `},"citations":{"enabled":true}}]}]}`
			var in AnthropicMessageRequest
			if err := sonic.Unmarshal([]byte(body), &in); err != nil {
				t.Fatal(err)
			}
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			req := in.ToBifrostResponsesRequest(ctx)
			out, err := ToAnthropicResponsesRequest(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			if got := out.Messages[0].Content.ContentBlocks[0].Source.SourceObj; got.Type != "content" || string(got.Content) != content {
				t.Fatalf("custom document chunks changed: %+v", got)
			}
			chat, err := ToAnthropicChatRequest(ctx, req.ToChatRequest())
			if err != nil {
				t.Fatal(err)
			}
			var block AnthropicContentBlock
			for _, candidate := range chat.Messages[0].Content.ContentBlocks {
				if candidate.Type == AnthropicContentBlockTypeDocument {
					block = candidate
				}
			}
			if block.Source == nil || block.Source.SourceObj == nil || block.Source.SourceObj.Type != "content" || string(block.Source.SourceObj.Content) != content || block.Title == nil || *block.Title != "pack" || block.Citations == nil || block.Citations.Config == nil || block.Citations.Config.Enabled == nil || !*block.Citations.Config.Enabled {
				t.Fatalf("chat conversion lost custom content, title or citation setting: %+v", block)
			}
		}
	}
}

func TestWebSearchStreamQueryVariants(t *testing.T) {
	for _, passthrough := range []bool{false, true} {
		for _, prepopulated := range []bool{false, true} {
			t.Run(fmt.Sprintf("passthrough=%t/prepopulated=%t", passthrough, prepopulated), func(t *testing.T) {
				ctx := schemas.NewBifrostContext(nil, time.Time{})
				if passthrough {
					SetResponsesStreamPassthrough(ctx)
				}
				for i, query := range []string{"bbc top headline", "東京 \"news\"\nweather"} {
					item := &schemas.ResponsesMessage{
						ID: schemas.Ptr(fmt.Sprintf("srvtoolu_%d", i)), Type: schemas.Ptr(schemas.ResponsesMessageTypeWebSearchCall),
						ResponsesToolMessage: &schemas.ResponsesToolMessage{Action: &schemas.ResponsesToolMessageActionStruct{
							ResponsesWebSearchToolCallAction: &schemas.ResponsesWebSearchToolCallAction{Type: "search", Query: &query},
						}},
					}
					startItem := *item
					if !prepopulated {
						startItem.ResponsesToolMessage = nil
					}
					events := ToAnthropicResponsesStreamResponse(ctx, &schemas.BifrostResponsesStreamResponse{
						Type: schemas.ResponsesStreamResponseTypeOutputItemAdded, Item: &startItem, OutputIndex: &i,
					})
					events = append(events, ToAnthropicResponsesStreamResponse(ctx, &schemas.BifrostResponsesStreamResponse{
						Type: schemas.ResponsesStreamResponseTypeOutputItemDone, Item: item, OutputIndex: &i,
					})...)
					// A finished search is followed by its web_search_tool_result, also when it
					// found nothing (Anthropic sends one for every finished search).
					if n := len(events); n < 2 || events[n-2].Type != AnthropicStreamEventTypeContentBlockStart ||
						events[n-2].ContentBlock.Type != AnthropicContentBlockTypeWebSearchToolResult ||
						events[n-1].Type != AnthropicStreamEventTypeContentBlockStop {
						t.Fatalf("finished search must end with a web_search_tool_result start and stop, got %d events", n)
					}
					events = events[:len(events)-2]
					var input strings.Builder
					index, stops := -1, 0
					for _, event := range events {
						if stops != 0 {
							t.Fatal("event emitted after search block closed")
						}
						switch event.Type {
						case AnthropicStreamEventTypeContentBlockStart:
							index = *event.Index
							if string(event.ContentBlock.Input) != "{}" {
								input.Write(event.ContentBlock.Input)
							}
						case AnthropicStreamEventTypeContentBlockDelta:
							if *event.Index != index {
								t.Fatal("delta index differs from start")
							}
							input.WriteString(*event.Delta.PartialJSON)
						case AnthropicStreamEventTypeContentBlockStop:
							if *event.Index != index {
								t.Fatal("stop index differs from start")
							}
							stops++
						}
					}
					var replay struct {
						Query string `json:"query"`
					}
					if err := json.Unmarshal([]byte(input.String()), &replay); err != nil {
						t.Fatalf("invalid or duplicated input %q: %v", input.String(), err)
					}
					if replay.Query != query || stops != 1 {
						t.Fatalf("query=%q stops=%d, want %q and one stop", replay.Query, stops, query)
					}
				}
			})
		}
	}
}

func BenchmarkWebSearchStreamQueryReplay(b *testing.B) {
	for _, prepopulated := range []bool{false, true} {
		b.Run(fmt.Sprintf("prepopulated=%t", prepopulated), func(b *testing.B) {
			item := &schemas.ResponsesMessage{
				ID: schemas.Ptr("srvtoolu_bench"), Type: schemas.Ptr(schemas.ResponsesMessageTypeWebSearchCall),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{Action: &schemas.ResponsesToolMessageActionStruct{
					ResponsesWebSearchToolCallAction: &schemas.ResponsesWebSearchToolCallAction{Type: "search", Query: schemas.Ptr("bbc top headline")},
				}},
			}
			startItem := *item
			if !prepopulated {
				startItem.ResponsesToolMessage = nil
			}
			start := &schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeOutputItemAdded, Item: &startItem, OutputIndex: schemas.Ptr(0)}
			done := &schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeOutputItemDone, Item: item, OutputIndex: schemas.Ptr(0)}
			b.ReportAllocs()
			for b.Loop() {
				ctx := schemas.NewBifrostContext(nil, time.Time{})
				ToAnthropicResponsesStreamResponse(ctx, start)
				ToAnthropicResponsesStreamResponse(ctx, done)
			}
		})
	}
}

func BenchmarkAnthropicTextStreamQueryReplay(b *testing.B) {
	ctx := schemas.NewBifrostContext(nil, time.Time{})
	ToAnthropicResponsesStreamResponse(ctx, &schemas.BifrostResponsesStreamResponse{
		Type: schemas.ResponsesStreamResponseTypeOutputItemAdded, OutputIndex: schemas.Ptr(0),
		Item: &schemas.ResponsesMessage{ID: schemas.Ptr("msg_bench"), Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage)},
	})
	delta := &schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeOutputTextDelta, ItemID: schemas.Ptr("msg_bench"), OutputIndex: schemas.Ptr(0), Delta: schemas.Ptr("hello")}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		ToAnthropicResponsesStreamResponse(ctx, delta)
	}
}

func TestWebSearchStreamQueryReplay(t *testing.T) {
	ctx := schemas.NewBifrostContext(nil, time.Time{})
	state := AcquireAnthropicResponsesStreamState()
	defer ReleaseAnthropicResponsesStreamState(state)
	var input string
	index := -1
	seq := 0
	for _, raw := range webSearchStreamEvents {
		var chunk AnthropicStreamEvent
		if err := sonic.Unmarshal([]byte(raw), &chunk); err != nil {
			t.Fatal(err)
		}
		responses, bErr, _ := chunk.ToBifrostResponsesStream(ctx, seq, state)
		if bErr != nil {
			t.Fatal(bErr)
		}
		for _, response := range responses {
			seq++
			for _, event := range ToAnthropicResponsesStreamResponse(ctx, response) {
				if event.ContentBlock != nil && event.ContentBlock.Type == AnthropicContentBlockTypeServerToolUse {
					index = *event.Index
					if string(event.ContentBlock.Input) != "{}" {
						input = string(event.ContentBlock.Input)
					}
				}
				if event.Index == nil || *event.Index != index {
					continue
				}
				if event.Delta != nil && event.Delta.Type == AnthropicStreamDeltaTypeInputJSON && event.Delta.PartialJSON != nil {
					input += *event.Delta.PartialJSON
				}
				if event.Type == AnthropicStreamEventTypeContentBlockStop {
					var replay struct {
						Query string `json:"query"`
					}
					if err := json.Unmarshal([]byte(input), &replay); err != nil {
						t.Fatalf("web_search replay input = %q; want JSON with query %q: %v", input, "bbc top headline", err)
					}
					if replay.Query != "bbc top headline" {
						t.Fatalf("replay query = %q, want %q", replay.Query, "bbc top headline")
					}
				}
			}
		}
	}
	if index == -1 {
		t.Fatal("missing web_search server_tool_use")
	}
}

// makeResponsesTextFormat returns a minimal json_schema text config for the
// Responses API structured-output request path.
func makeResponsesTextFormat(schemaName string) *schemas.ResponsesTextConfig {
	properties := map[string]any{
		"color":  map[string]interface{}{"type": "string"},
		"animal": map[string]interface{}{"type": "string"},
	}
	return &schemas.ResponsesTextConfig{
		Format: &schemas.ResponsesTextConfigFormat{
			Type: "json_schema",
			Name: schemas.Ptr(schemaName),
			JSONSchema: &schemas.ResponsesTextConfigFormatJSONSchema{
				Type:       schemas.Ptr("object"),
				Properties: schemas.OrderedMapFromMap(properties),
				Required:   []string{"color", "animal"},
			},
		},
	}
}

// TestAnthropicContainerRoundTrip covers issue #5707: the "container" request
// param (string id for container reuse, or object with skills[]) must survive
// the /v1/messages ingress-to-egress round trip. Both forms were silently
// dropped: ToBifrostResponsesRequest never read req.Container, so a client
// requesting container reuse got HTTP 200 with a fresh container and all
// previously staged files missing.
func TestAnthropicContainerRoundTrip(t *testing.T) {
	t.Run("StringForm", func(t *testing.T) {
		req := &AnthropicMessageRequest{
			Model:     "claude-sonnet-4-5",
			MaxTokens: 100,
			Container: &AnthropicContainer{ContainerStr: schemas.Ptr("container_011CPQ2vNi9wkjJdrCFJNkCq")},
		}

		bifrostReq := req.ToBifrostResponsesRequest(nil)
		out, err := ToAnthropicResponsesRequest(nil, bifrostReq)
		if err != nil {
			t.Fatalf("egress error: %v", err)
		}

		if out.Container == nil || out.Container.ContainerStr == nil {
			t.Fatalf("string-form container dropped in round trip: %+v", out.Container)
		}
		if *out.Container.ContainerStr != "container_011CPQ2vNi9wkjJdrCFJNkCq" {
			t.Errorf("container id = %q, want %q", *out.Container.ContainerStr, "container_011CPQ2vNi9wkjJdrCFJNkCq")
		}
		// Consumed onto the typed field, so it must not also linger in
		// ExtraParams and serialize twice.
		if _, ok := out.ExtraParams["container"]; ok {
			t.Errorf("container left in ExtraParams after promotion: %#v", out.ExtraParams["container"])
		}
	})

	t.Run("ObjectForm", func(t *testing.T) {
		req := &AnthropicMessageRequest{
			Model:     "claude-sonnet-4-5",
			MaxTokens: 100,
			Container: &AnthropicContainer{ContainerObject: &AnthropicContainerObject{
				ID:     schemas.Ptr("container_011CPQ2vNi9wkjJdrCFJNkCq"),
				Skills: []AnthropicContainerSkill{{SkillID: "pdf", Type: "anthropic"}},
			}},
		}

		bifrostReq := req.ToBifrostResponsesRequest(nil)
		out, err := ToAnthropicResponsesRequest(nil, bifrostReq)
		if err != nil {
			t.Fatalf("egress error: %v", err)
		}

		if out.Container == nil || out.Container.ContainerObject == nil {
			t.Fatalf("object-form container dropped in round trip: %+v", out.Container)
		}
		obj := out.Container.ContainerObject
		if obj.ID == nil || *obj.ID != "container_011CPQ2vNi9wkjJdrCFJNkCq" {
			t.Errorf("container object id = %v, want container_011CPQ2vNi9wkjJdrCFJNkCq", obj.ID)
		}
		if len(obj.Skills) != 1 || obj.Skills[0].SkillID != "pdf" || obj.Skills[0].Type != "anthropic" {
			t.Errorf("container skills not preserved: %+v", obj.Skills)
		}
		if _, ok := out.ExtraParams["container"]; ok {
			t.Errorf("container left in ExtraParams after promotion: %#v", out.ExtraParams["container"])
		}
	})
}

// TestToAnthropicResponsesRequest_StructuredOutput_ToolConversion verifies that,
// mirroring the Chat Completions path, providers whose native Anthropic endpoint
// rejects output_config.format get structured output converted into a synthetic
// bf_so_*/json_response tool instead. Any provider added to toolConversionProviders
// in the future must also be added to the branch under test in responses.go.
func TestToAnthropicResponsesRequest_StructuredOutput_ToolConversion(t *testing.T) {
	for _, provider := range toolConversionProviders {
		t.Run(string(provider), func(t *testing.T) {
			req := &schemas.BifrostResponsesRequest{
				Provider: provider,
				Model:    "claude-opus-4-6",
				Input: []schemas.ResponsesMessage{
					{
						Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
						Content: &schemas.ResponsesMessageContent{
							ContentStr: schemas.Ptr("Hello"),
						},
					},
				},
				Params: &schemas.ResponsesParameters{
					Text: makeResponsesTextFormat("my_schema"),
				},
			}

			ctx := schemas.NewBifrostContext(nil, time.Time{})
			result, err := ToAnthropicResponsesRequest(ctx, req)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if result.OutputConfig != nil {
				t.Errorf("expected OutputConfig to stay unset for %s (native field unsupported), got %+v", provider, result.OutputConfig)
			}

			found := false
			for _, tool := range result.Tools {
				if tool.Name == "bf_so_my_schema" {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("expected a synthetic tool named %q to be added for %s structured output", "bf_so_my_schema", provider)
			}

			if result.ToolChoice == nil || result.ToolChoice.Name != "bf_so_my_schema" {
				t.Errorf("expected ToolChoice to be forced to the synthetic tool for %s, got %+v", provider, result.ToolChoice)
			}
		})
	}
}

// TestToAnthropicResponsesRequest_StructuredOutput_Fable51_NoForcedToolChoice is the
// Fable 5.1 counterpart: the synthetic tool is still added, but the pin is not,
// because Fable 5.1 / Mythos 5.1 reject tool_choice "tool" and "any" with a 400.
// The model reaches the tool under the default "auto" — with only the bf_so_*
// tool bound there is nothing else it can call.
func TestToAnthropicResponsesRequest_StructuredOutput_Fable51_NoForcedToolChoice(t *testing.T) {
	for _, provider := range toolConversionProviders {
		for _, model := range []string{"claude-fable-5-1", "claude-mythos-5-1"} {
			t.Run(string(provider)+"/"+model, func(t *testing.T) {
				req := &schemas.BifrostResponsesRequest{
					Provider: provider,
					Model:    model,
					Input: []schemas.ResponsesMessage{
						{
							Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
							Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("Hello")},
						},
					},
					Params: &schemas.ResponsesParameters{Text: makeResponsesTextFormat("my_schema")},
				}

				ctx := schemas.NewBifrostContext(nil, time.Time{})
				result, err := ToAnthropicResponsesRequest(ctx, req)
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}

				found := false
				for _, tool := range result.Tools {
					if tool.Name == "bf_so_my_schema" {
						found = true
						break
					}
				}
				if !found {
					t.Fatalf("expected the synthetic tool to still be added for %s/%s", provider, model)
				}
				if result.ToolChoice != nil {
					t.Errorf("expected no forced ToolChoice for %s/%s, got %+v", provider, model, result.ToolChoice)
				}
			})
		}
	}
}

// TestToAnthropicResponsesRequest_StructuredOutput_NativeOutputConfig_Anthropic is the
// negative-case control: Anthropic itself supports output_config.format natively, so no
// synthetic tool should be added. This is the branch that Azure incorrectly took before
// being added to toolConversionProviders.
func TestToAnthropicResponsesRequest_StructuredOutput_NativeOutputConfig_Anthropic(t *testing.T) {
	req := &schemas.BifrostResponsesRequest{
		Provider: schemas.Anthropic,
		Model:    "claude-opus-4-6",
		Input: []schemas.ResponsesMessage{
			{
				Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{
					ContentStr: schemas.Ptr("Hello"),
				},
			},
		},
		Params: &schemas.ResponsesParameters{
			Text: makeResponsesTextFormat("my_schema"),
		},
	}

	ctx := schemas.NewBifrostContext(nil, time.Time{})
	result, err := ToAnthropicResponsesRequest(ctx, req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result.OutputConfig == nil || result.OutputConfig.Format == nil {
		t.Fatal("expected OutputConfig.Format to be set natively for Anthropic")
	}

	for _, tool := range result.Tools {
		if tool.Name == "bf_so_my_schema" {
			t.Errorf("did not expect a synthetic tool for Anthropic, got %q", tool.Name)
		}
	}
}

// TestBuildAnthropicResponsesRequestBody_VertexNativeStructuredOutput is the Responses counterpart.
// Claude rejects an assistant prefill and a message document with citations alongside native structured
// outputs, so an opted-in Vertex request whose converted messages carry either keeps the synthetic tool,
// built exactly as it is without the opt-in. A cited document inside a tool result is accepted natively.
// Anthropic direct drops the schema beside citations as before.
func TestBuildAnthropicResponsesRequestBody_VertexNativeStructuredOutput(t *testing.T) {
	citedBlock := schemas.ResponsesMessageContentBlock{
		Type:                                  schemas.ResponsesInputMessageContentBlockTypeFile,
		ResponsesInputMessageContentBlockFile: &schemas.ResponsesInputMessageContentBlockFile{FileData: schemas.Ptr("Budget: $4.2M."), Filename: schemas.Ptr("budget.txt"), FileType: schemas.Ptr("text/plain")},
		Citations:                             &schemas.Citations{Enabled: new(true)},
	}
	cited := schemas.ResponsesMessage{
		Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
		Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{citedBlock}},
	}
	plain := schemas.ResponsesMessage{
		Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
		Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("Hello")},
	}
	prefill := schemas.ResponsesMessage{
		Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
		Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("{")},
	}
	emptyUser := schemas.ResponsesMessage{
		Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
		Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("")},
	}
	emptyAssistant := schemas.ResponsesMessage{
		Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
		Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("")},
	}
	call := schemas.ResponsesMessage{
		Type:                 schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
		ResponsesToolMessage: &schemas.ResponsesToolMessage{CallID: schemas.Ptr("call_1"), Name: schemas.Ptr("read_budget"), Arguments: schemas.Ptr("{}")},
	}
	citedOutput := schemas.ResponsesMessage{
		Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput),
		ResponsesToolMessage: &schemas.ResponsesToolMessage{CallID: schemas.Ptr("call_1"), Output: &schemas.ResponsesToolMessageOutputStruct{
			ResponsesFunctionToolCallOutputBlocks: []schemas.ResponsesMessageContentBlock{citedBlock},
		}},
	}
	for _, tc := range []struct {
		name      string
		provider  schemas.ModelProvider
		model     string
		optIn     bool
		input     []schemas.ResponsesMessage
		noPrefill bool
		forceTool bool
		want      string
	}{
		{name: "vertex opt-in", provider: schemas.Vertex, model: "claude-sonnet-5-5", optIn: true, input: []schemas.ResponsesMessage{plain}, want: "native"},
		{name: "vertex opt-in with citations keeps the tool", provider: schemas.Vertex, model: "claude-sonnet-5-5", optIn: true, input: []schemas.ResponsesMessage{cited}, want: "tool"},
		{name: "vertex opt-in on opus 4.1 keeps the tool", provider: schemas.Vertex, model: "claude-opus-4-1", optIn: true, input: []schemas.ResponsesMessage{plain}, want: "tool"},
		{name: "vertex opt-in with an assistant prefill keeps the tool", provider: schemas.Vertex, model: "claude-sonnet-4-5", optIn: true, input: []schemas.ResponsesMessage{plain, prefill}, want: "tool"},
		{name: "vertex opt-in with a prefill the model trims goes native", provider: schemas.Vertex, model: "claude-sonnet-5-5", optIn: true, input: []schemas.ResponsesMessage{plain, prefill}, noPrefill: true, want: "native"},
		{name: "vertex opt-in re-send after a schema rejection keeps the tool", provider: schemas.Vertex, model: "claude-sonnet-5-5", optIn: true, input: []schemas.ResponsesMessage{plain}, forceTool: true, want: "tool"},
		{name: "vertex opt-in with a prefill before an empty user turn keeps the tool", provider: schemas.Vertex, model: "claude-sonnet-4-5", optIn: true, input: []schemas.ResponsesMessage{plain, prefill, emptyUser}, want: "tool"},
		{name: "vertex opt-in with an empty assistant turn goes native", provider: schemas.Vertex, model: "claude-sonnet-4-5", optIn: true, input: []schemas.ResponsesMessage{plain, emptyAssistant}, want: "native"},
		{name: "vertex opt-in with citations in a tool output goes native", provider: schemas.Vertex, model: "claude-sonnet-5-5", optIn: true, input: []schemas.ResponsesMessage{plain, call, citedOutput}, want: "native"},
		{name: "vertex without the opt-in", provider: schemas.Vertex, model: "claude-sonnet-5-5", input: []schemas.ResponsesMessage{plain}, want: "tool"},
		{name: "vertex without the opt-in with citations", provider: schemas.Vertex, model: "claude-sonnet-5-5", input: []schemas.ResponsesMessage{cited}, want: "tool"},
		{name: "anthropic", provider: schemas.Anthropic, model: "claude-sonnet-5-5", input: []schemas.ResponsesMessage{plain}, want: "native"},
		{name: "anthropic with citations drops the schema", provider: schemas.Anthropic, model: "claude-sonnet-5-5", input: []schemas.ResponsesMessage{cited}, want: "none"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			build := func(optIn bool) []byte {
				req := &schemas.BifrostResponsesRequest{
					Provider: tc.provider,
					Model:    tc.model,
					Input:    tc.input,
					Params:   &schemas.ResponsesParameters{Text: makeResponsesTextFormat("my_schema")},
				}
				ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
				if tc.noPrefill {
					ctx.SetValue(schemas.BifrostContextKeySupportsAssistantPrefill, false)
				}
				if tc.forceTool {
					ctx.SetValue(schemas.BifrostContextKeyStructuredOutputGrammarRetry, schemas.StructuredOutputForceTool)
				}
				body, bifrostErr := BuildAnthropicResponsesRequestBody(ctx, req, AnthropicRequestBuildConfig{
					Provider: tc.provider, Model: tc.model, NativeStructuredOutput: optIn,
				})
				if bifrostErr != nil {
					t.Fatalf("build failed: %s", bifrostErr.GetErrorString())
				}
				return body
			}
			body := build(tc.optIn)
			requireStructuredOutputShape(t, body, "bf_so_my_schema", tc.want)
			if off := build(false); tc.optIn && tc.want == "tool" && string(off) != string(body) {
				t.Errorf("an opted-in request that keeps the tool must be built as it is without the opt-in\nopt-in:  %s\nopt-out: %s", body, off)
			}
		})
	}
}

// makeContextManagementReq builds a minimal BifrostResponsesRequest for the
// ContextManagement conversion tests below.
func makeContextManagementReq(params *schemas.ResponsesParameters) *schemas.BifrostResponsesRequest {
	return &schemas.BifrostResponsesRequest{
		Provider: schemas.Anthropic,
		Model:    "claude-opus-4-6",
		Input: []schemas.ResponsesMessage{
			{
				Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("Hello")},
			},
		},
		Params: params,
	}
}

// TestToAnthropicResponsesRequest_ContextManagement_NeutralField covers the
// /v1/responses ingest path: OpenAIResponsesRequest embeds schemas.ResponsesParameters
// directly, so an incoming context_management body field lands in the neutral
// Params.ContextManagement json.RawMessage — not in ExtraParams. Before this fix,
// ToAnthropicResponsesRequest only read ExtraParams["context_management"], so this
// value was silently dropped and never reached Anthropic.
func TestToAnthropicResponsesRequest_ContextManagement_NeutralField(t *testing.T) {
	req := makeContextManagementReq(&schemas.ResponsesParameters{
		ContextManagement: []byte(`{"edits":[{"type":"` + string(ContextManagementEditTypeCompact) + `"}]}`),
	})

	ctx := schemas.NewBifrostContext(nil, time.Time{})
	result, err := ToAnthropicResponsesRequest(ctx, req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result.ContextManagement == nil || len(result.ContextManagement.Edits) != 1 {
		t.Fatalf("expected ContextManagement to be decoded from the neutral field, got %+v", result.ContextManagement)
	}
	if result.ContextManagement.Edits[0].Type != ContextManagementEditTypeCompact {
		t.Errorf("expected compact edit type, got %q", result.ContextManagement.Edits[0].Type)
	}
}

// TestToAnthropicResponsesRequest_ContextManagement_ExtraParamsFallback covers the
// /v1/messages ingest path, where AnthropicMessageRequest.ToBifrostResponsesRequest
// stuffs the already-typed ContextManagement into ExtraParams instead of the neutral
// field. This must keep working alongside the neutral-field path above.
func TestToAnthropicResponsesRequest_ContextManagement_ExtraParamsFallback(t *testing.T) {
	params := &schemas.ResponsesParameters{
		ExtraParams: map[string]interface{}{
			"context_management": &ContextManagement{
				Edits: []ContextManagementEdit{{Type: ContextManagementEditTypeCompact}},
			},
		},
	}
	req := makeContextManagementReq(params)

	ctx := schemas.NewBifrostContext(nil, time.Time{})
	result, err := ToAnthropicResponsesRequest(ctx, req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result.ContextManagement == nil || len(result.ContextManagement.Edits) != 1 {
		t.Fatalf("expected ContextManagement to be decoded from ExtraParams, got %+v", result.ContextManagement)
	}
	if _, exists := result.ExtraParams["context_management"]; exists {
		t.Errorf("expected context_management to be consumed out of the outgoing request's ExtraParams")
	}
}

// TestToAnthropicResponsesRequest_ContextManagement_OpenAIShapeIsDroppedNotErrored
// covers the case this fix is actually guarding: /v1/responses is OpenAI's own
// documented endpoint, and OpenAI's real Responses API defines its own native
// context_management shape — an array of {type, compact_threshold} objects — which
// is completely different from Anthropic's {edits:[...]} object shape. A client
// (or SDK default) may send that OpenAI-shaped value on a request that happens to
// route to an Anthropic model. This must NOT hard-fail the request — Anthropic
// simply doesn't support this shape, so it's dropped like any other inapplicable
// provider-specific param, the same way malformed/incompatible JSON is.
func TestToAnthropicResponsesRequest_ContextManagement_OpenAIShapeIsDroppedNotErrored(t *testing.T) {
	req := makeContextManagementReq(&schemas.ResponsesParameters{
		ContextManagement: []byte(`[{"type":"compaction","compact_threshold":2000}]`),
	})

	ctx := schemas.NewBifrostContext(nil, time.Time{})
	result, err := ToAnthropicResponsesRequest(ctx, req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.ContextManagement != nil {
		t.Errorf("expected ContextManagement to be dropped for an OpenAI-shaped payload, got %+v", result.ContextManagement)
	}
}

// TestToAnthropicResponsesRequest_ContextManagement_MalformedJSONIsDroppedNotErrored
// mirrors the OpenAI-shape case for plain invalid JSON: it must not fail the request.
func TestToAnthropicResponsesRequest_ContextManagement_MalformedJSONIsDroppedNotErrored(t *testing.T) {
	req := makeContextManagementReq(&schemas.ResponsesParameters{
		ContextManagement: []byte(`{"edits":`),
	})

	ctx := schemas.NewBifrostContext(nil, time.Time{})
	result, err := ToAnthropicResponsesRequest(ctx, req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.ContextManagement != nil {
		t.Errorf("expected ContextManagement to be dropped for malformed JSON, got %+v", result.ContextManagement)
	}
}

// TestToAnthropicResponsesRequest_ContextManagement_FallsBackAfterFailedNeutralDecode
// covers the case the existing ExtraParamsFallback/OpenAIShape/MalformedJSON tests each
// only prove half of: ExtraParamsFallback only exercises the fallback when the neutral
// field is absent entirely, and OpenAIShapeIsDroppedNotErrored/MalformedJSONIsDroppedNotErrored
// only prove a failed neutral decode is dropped when there's nothing else to fall back to.
// Neither proves that a neutral field which is PRESENT but fails to decode (wrong shape or
// malformed) still falls back to a valid Anthropic value sitting in ExtraParams, rather than
// short-circuiting to nil once the neutral field is non-empty.
func TestToAnthropicResponsesRequest_ContextManagement_FallsBackAfterFailedNeutralDecode(t *testing.T) {
	validExtra := &ContextManagement{
		Edits: []ContextManagementEdit{{Type: ContextManagementEditTypeClearThinking}},
	}

	cases := []struct {
		name    string
		neutral []byte
	}{
		{"OpenAI-shaped neutral field", []byte(`[{"type":"compaction","compact_threshold":2000}]`)},
		{"malformed neutral field", []byte(`{"edits":`)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := makeContextManagementReq(&schemas.ResponsesParameters{
				ContextManagement: tc.neutral,
				ExtraParams: map[string]interface{}{
					"context_management": validExtra,
				},
			})

			ctx := schemas.NewBifrostContext(nil, time.Time{})
			result, err := ToAnthropicResponsesRequest(ctx, req)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if result.ContextManagement == nil || len(result.ContextManagement.Edits) != 1 {
				t.Fatalf("expected fallback to the valid ExtraParams value, got %+v", result.ContextManagement)
			}
			if result.ContextManagement.Edits[0].Type != ContextManagementEditTypeClearThinking {
				t.Errorf("expected the ExtraParams edit type to survive, got %q", result.ContextManagement.Edits[0].Type)
			}
			if _, exists := result.ExtraParams["context_management"]; exists {
				t.Errorf("expected context_management to be removed from the outgoing request's ExtraParams")
			}
		})
	}
}

// TestToAnthropicResponsesRequest_ContextManagement_SkippedWhenUnsupportedByProvider
// verifies the parse is skipped entirely (not attempted-then-discarded) for a
// provider whose ProviderFeatures entry has ContextManagementField: false — avoids
// wasted unmarshal work when the post-processing strip pass would throw the result
// away anyway (see stripUnsupportedAnthropicFields, utils.go:382).
func TestToAnthropicResponsesRequest_ContextManagement_SkippedWhenUnsupportedByProvider(t *testing.T) {
	const noContextManagementProvider = schemas.ModelProvider("test-no-context-management")
	ProviderFeatures[noContextManagementProvider] = ProviderFeatureSupport{ContextManagementField: false}
	defer delete(ProviderFeatures, noContextManagementProvider)

	req := makeContextManagementReq(&schemas.ResponsesParameters{
		ContextManagement: []byte(`{"edits":[{"type":"` + string(ContextManagementEditTypeCompact) + `"}]}`),
	})
	req.Provider = noContextManagementProvider

	ctx := schemas.NewBifrostContext(nil, time.Time{})
	result, err := ToAnthropicResponsesRequest(ctx, req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.ContextManagement != nil {
		t.Errorf("expected ContextManagement to be skipped for a provider with ContextManagementField=false, got %+v", result.ContextManagement)
	}
}

// TestToAnthropicResponsesRequest_ContextManagement_UnknownProviderFailsOpen verifies
// that a provider absent from ProviderFeatures entirely still gets the parse attempted
// (fail-open), mirroring stripUnsupportedAnthropicFields's own "unknown provider — safe
// default: don't strip anything" behavior (utils.go:247).
func TestToAnthropicResponsesRequest_ContextManagement_UnknownProviderFailsOpen(t *testing.T) {
	const unknownProvider = schemas.ModelProvider("test-unknown-provider")
	if _, ok := ProviderFeatures[unknownProvider]; ok {
		t.Fatalf("test sentinel provider %q unexpectedly already present in ProviderFeatures", unknownProvider)
	}

	req := makeContextManagementReq(&schemas.ResponsesParameters{
		ContextManagement: []byte(`{"edits":[{"type":"` + string(ContextManagementEditTypeCompact) + `"}]}`),
	})
	req.Provider = unknownProvider

	ctx := schemas.NewBifrostContext(nil, time.Time{})
	result, err := ToAnthropicResponsesRequest(ctx, req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.ContextManagement == nil || len(result.ContextManagement.Edits) != 1 {
		t.Fatalf("expected ContextManagement to be decoded (fail-open) for an unknown provider, got %+v", result.ContextManagement)
	}
}

// TestToAnthropicResponsesRequest_ContextManagement_BothInputSources covers
// both input sources being present at once: Params.ContextManagement (the
// neutral field) decodes successfully, which used to mean the
// ExtraParams-consuming branch below it was skipped entirely — leaving a raw
// duplicate of context_management sitting in the outgoing ExtraParams. The
// neutral field must win, and the extra must still be removed either way.
func TestToAnthropicResponsesRequest_ContextManagement_BothInputSources(t *testing.T) {
	req := makeContextManagementReq(&schemas.ResponsesParameters{
		ContextManagement: []byte(`{"edits":[{"type":"` + string(ContextManagementEditTypeCompact) + `"}]}`),
		ExtraParams: map[string]interface{}{
			"context_management": &ContextManagement{
				Edits: []ContextManagementEdit{{Type: ContextManagementEditTypeClearThinking}},
			},
		},
	})

	ctx := schemas.NewBifrostContext(nil, time.Time{})
	result, err := ToAnthropicResponsesRequest(ctx, req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result.ContextManagement == nil || len(result.ContextManagement.Edits) != 1 {
		t.Fatalf("expected ContextManagement to be decoded, got %+v", result.ContextManagement)
	}
	if result.ContextManagement.Edits[0].Type != ContextManagementEditTypeCompact {
		t.Errorf("expected the neutral field to win over ExtraParams, got edit type %q", result.ContextManagement.Edits[0].Type)
	}
	if _, exists := result.ExtraParams["context_management"]; exists {
		t.Errorf("expected context_management to be removed from the outgoing request's ExtraParams even though the neutral field won")
	}
}

// TestToAnthropicResponsesRequest_ContextManagement_UnsupportedProviderExtraParamsDropped
// covers a provider with ContextManagementField: false carrying
// ExtraParams["context_management"] (not the neutral field). The whole
// feature gate is skipped for such a provider, which used to mean the
// ExtraParams-consuming delete never ran either — leaving the unsupported
// value sitting in the outgoing ExtraParams to potentially leak through if
// passthrough is enabled. It must be removed regardless of the gate.
func TestToAnthropicResponsesRequest_ContextManagement_UnsupportedProviderExtraParamsDropped(t *testing.T) {
	const noContextManagementProvider = schemas.ModelProvider("test-no-context-management-extra")
	ProviderFeatures[noContextManagementProvider] = ProviderFeatureSupport{ContextManagementField: false}
	defer delete(ProviderFeatures, noContextManagementProvider)

	req := makeContextManagementReq(&schemas.ResponsesParameters{
		ExtraParams: map[string]interface{}{
			"context_management": &ContextManagement{
				Edits: []ContextManagementEdit{{Type: ContextManagementEditTypeCompact}},
			},
		},
	})
	req.Provider = noContextManagementProvider

	ctx := schemas.NewBifrostContext(nil, time.Time{})
	result, err := ToAnthropicResponsesRequest(ctx, req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.ContextManagement != nil {
		t.Errorf("expected ContextManagement to stay unset for a provider with ContextManagementField=false, got %+v", result.ContextManagement)
	}
	if _, exists := result.ExtraParams["context_management"]; exists {
		t.Errorf("expected context_management to be removed from the outgoing request's ExtraParams even though the feature gate is closed")
	}
}

// TestAnthropicIngressLiftsServerSideToolOptIn covers issue #5679: the
// include_server_side_tool_invocations opt-in arrives as an unregistered
// Anthropic field (captured into ExtraParams) but the Gemini declaration-drop
// gate reads the typed Params.IncludeServerSideToolInvocations, so the ingress
// conversion must lift it. Without the lift, combining a server-side tool with
// a function tool on /anthropic/v1/messages routed to Gemini silently drops
// the function declarations.
func TestAnthropicIngressLiftsServerSideToolOptIn(t *testing.T) {
	body := []byte(`{
		"model": "gemini-3-pro",
		"max_tokens": 512,
		"messages": [{"role": "user", "content": "search and compute"}],
		"include_server_side_tool_invocations": true
	}`)

	var req AnthropicMessageRequest
	if err := req.UnmarshalJSON(body); err != nil {
		t.Fatalf("unmarshal request: %v", err)
	}

	bifrostReq := req.ToBifrostResponsesRequest(nil)
	if bifrostReq == nil || bifrostReq.Params == nil {
		t.Fatal("converted request or params is nil")
	}
	if bifrostReq.Params.IncludeServerSideToolInvocations == nil ||
		!*bifrostReq.Params.IncludeServerSideToolInvocations {
		t.Fatalf("include_server_side_tool_invocations not lifted to typed param: %v",
			bifrostReq.Params.IncludeServerSideToolInvocations)
	}
}

// A non-streaming Responses turn cut short by the output-token cap arrives from
// OpenAI-shaped providers (Azure, OpenAI, chat-completions fallbacks) with
// status "incomplete" and incomplete_details.reason set, but no stop_reason:
// that field is Anthropic/Bedrock-only. The Anthropic egress must derive
// stop_reason from incomplete_details, never report end_turn for a truncated
// turn (#6782). Mirrors the streaming precedence StopReason > IncompleteDetails
// > tool_use inference > end_turn.
func TestToAnthropicResponsesResponse_IncompleteReportsTruncationStopReason(t *testing.T) {
	cases := []struct {
		name       string
		status     string
		stopReason *string
		incomplete *schemas.ResponsesResponseIncompleteDetails
		want       AnthropicStopReason
	}{
		{
			name:       "StopReasonLength",
			status:     schemas.ResponsesResponseStatusIncomplete,
			stopReason: schemas.Ptr("length"),
			incomplete: &schemas.ResponsesResponseIncompleteDetails{Reason: schemas.ResponsesResponseIncompleteReasonMaxOutputTokens},
			want:       AnthropicStopReasonMaxTokens,
		},
		{
			// The reported shape: Azure /openai/v1/responses sets no stop_reason.
			name:       "MaxTokensFromIncompleteDetailsOnly",
			status:     schemas.ResponsesResponseStatusIncomplete,
			incomplete: &schemas.ResponsesResponseIncompleteDetails{Reason: schemas.ResponsesResponseIncompleteReasonMaxOutputTokens},
			want:       AnthropicStopReasonMaxTokens,
		},
		{
			name:       "ContentFilterFromIncompleteDetailsOnly",
			status:     schemas.ResponsesResponseStatusIncomplete,
			incomplete: &schemas.ResponsesResponseIncompleteDetails{Reason: schemas.ResponsesResponseIncompleteReasonContentFilter},
			want:       AnthropicStopReasonRefusal,
		},
		{
			// Control: a completed text turn with neither field keeps end_turn.
			name:   "CompletedTextIsEndTurn",
			status: schemas.ResponsesResponseStatusCompleted,
			want:   AnthropicStopReasonEndTurn,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
			resp := ToAnthropicResponsesResponse(ctx, &schemas.BifrostResponsesResponse{
				ID:                schemas.Ptr("resp_1"),
				Model:             "azure-glm-5.2",
				Status:            schemas.Ptr(tc.status),
				StopReason:        tc.stopReason,
				IncompleteDetails: tc.incomplete,
				Output: []schemas.ResponsesMessage{{
					Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
					Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
					Content: &schemas.ResponsesMessageContent{
						ContentBlocks: []schemas.ResponsesMessageContentBlock{{
							Type: schemas.ResponsesOutputMessageContentTypeText,
							Text: schemas.Ptr("1\n2\n3"),
						}},
					},
				}},
				Usage: &schemas.ResponsesResponseUsage{InputTokens: 55974, OutputTokens: 4096, TotalTokens: 60070},
			})
			if resp == nil {
				t.Fatal("ToAnthropicResponsesResponse returned nil")
			}
			if resp.StopReason != tc.want {
				t.Errorf("stop_reason = %q, want %q", resp.StopReason, tc.want)
			}
			if resp.Usage == nil || resp.Usage.OutputTokens != 4096 {
				t.Errorf("usage.output_tokens not carried: %+v", resp.Usage)
			}
		})
	}
}

// Claude Code auto-mode classifier: safeguards must survive the typed
// (non-passthrough) ingress→egress request conversion for Anthropic direct.
func TestAnthropicSafeguardsRequestRoundTrip(t *testing.T) {
	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()

	var req AnthropicMessageRequest
	if err := sonic.Unmarshal([]byte(`{"model":"claude-opus-4-8","max_tokens":32,"messages":[{"role":"user","content":"hi"}],"safeguards":{"check":"auto_mode"}}`), &req); err != nil {
		t.Fatalf("unmarshal request: %v", err)
	}

	bifrostReq := req.ToBifrostResponsesRequest(ctx)
	if bifrostReq == nil || bifrostReq.Params == nil {
		t.Fatal("nil bifrost request from ingress")
	}

	out, err := ToAnthropicResponsesRequest(ctx, bifrostReq)
	if err != nil {
		t.Fatalf("egress conversion: %v", err)
	}
	body, err := sonic.Marshal(out)
	if err != nil {
		t.Fatalf("marshal egress request: %v", err)
	}
	if want := `"safeguards":{"check":"auto_mode"}`; !strings.Contains(string(body), want) {
		t.Fatalf("safeguards dropped on typed request round trip: %s", string(body))
	}
}

// Claude Code auto-mode classifier: safeguard_results must survive the typed
// unary response conversion (provider decode → Bifrost → Anthropic client shape).
func TestAnthropicSafeguardResultsUnaryRoundTrip(t *testing.T) {
	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()

	var resp AnthropicMessageResponse
	if err := sonic.Unmarshal([]byte(`{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-4-8","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":1,"output_tokens":1},"safeguard_results":[{"id":"sg_1","verdict":"allow"}]}`), &resp); err != nil {
		t.Fatalf("unmarshal provider response: %v", err)
	}

	bifrostResp := resp.ToBifrostResponsesResponse(ctx)
	if bifrostResp == nil {
		t.Fatal("nil bifrost response")
	}

	out := ToAnthropicResponsesResponse(ctx, bifrostResp)
	body, err := sonic.Marshal(out)
	if err != nil {
		t.Fatalf("marshal client response: %v", err)
	}
	if want := `"safeguard_results":[{"id":"sg_1","verdict":"allow"}]`; !strings.Contains(string(body), want) {
		t.Fatalf("safeguard_results dropped on typed unary round trip: %s", string(body))
	}
}

// Issue #7601: /v1/responses on anthropic/* returned no status, and a turn cut
// short by max_tokens was indistinguishable from a complete one. OpenAI's
// Responses contract (and the Bedrock fix in #4679) sets status "completed" on a
// finished turn and status "incomplete" + incomplete_details on a truncated or
// refused one.
func TestAnthropicResponsesStatusFromStopReason(t *testing.T) {
	for _, tc := range []struct {
		stopReason     AnthropicStopReason
		wantStatus     string
		wantIncomplete string
	}{
		{AnthropicStopReasonEndTurn, schemas.ResponsesResponseStatusCompleted, ""},
		{AnthropicStopReasonStopSequence, schemas.ResponsesResponseStatusCompleted, ""},
		{AnthropicStopReasonToolUse, schemas.ResponsesResponseStatusCompleted, ""},
		{AnthropicStopReasonMaxTokens, schemas.ResponsesResponseStatusIncomplete, schemas.ResponsesResponseIncompleteReasonMaxOutputTokens},
		{AnthropicStopReasonModelContextWindowExceeded, schemas.ResponsesResponseStatusIncomplete, schemas.ResponsesResponseIncompleteReasonMaxOutputTokens},
		{AnthropicStopReasonRefusal, schemas.ResponsesResponseStatusIncomplete, schemas.ResponsesResponseIncompleteReasonContentFilter},
	} {
		t.Run(string(tc.stopReason), func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			resp := (&AnthropicMessageResponse{
				ID:         "msg_01",
				Model:      "claude-sonnet-4-6",
				Content:    []AnthropicContentBlock{{Type: AnthropicContentBlockTypeText, Text: schemas.Ptr("Rome was")}},
				StopReason: tc.stopReason,
				Usage:      &AnthropicUsage{InputTokens: 20, OutputTokens: 40},
			}).ToBifrostResponsesResponse(ctx)

			if resp.Status == nil || *resp.Status != tc.wantStatus {
				t.Fatalf("status = %v, want %q", resp.Status, tc.wantStatus)
			}
			assertIncompleteDetails(t, resp.IncompleteDetails, tc.wantIncomplete)
		})
	}
}

// The streaming half of #7601: the terminal event was always response.completed
// with no status, even when message_delta carried stop_reason max_tokens.
func TestAnthropicResponsesStreamTerminalFromStopReason(t *testing.T) {
	for _, tc := range []struct {
		stopReason     AnthropicStopReason
		wantType       schemas.ResponsesStreamResponseType
		wantStatus     string
		wantIncomplete string
	}{
		{AnthropicStopReasonEndTurn, schemas.ResponsesStreamResponseTypeCompleted, schemas.ResponsesResponseStatusCompleted, ""},
		{AnthropicStopReasonMaxTokens, schemas.ResponsesStreamResponseTypeIncomplete, schemas.ResponsesResponseStatusIncomplete, schemas.ResponsesResponseIncompleteReasonMaxOutputTokens},
	} {
		t.Run(string(tc.stopReason), func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			state := AcquireAnthropicResponsesStreamState()
			defer ReleaseAnthropicResponsesStreamState(state)

			frames := []string{
				`{"type":"message_start","message":{"id":"msg_01","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[],"stop_reason":null,"usage":{"input_tokens":20,"output_tokens":1}}}`,
				`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
				`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Rome was"}}`,
				`{"type":"content_block_stop","index":0}`,
				`{"type":"message_delta","delta":{"stop_reason":"` + string(tc.stopReason) + `","stop_sequence":null},"usage":{"output_tokens":40}}`,
				`{"type":"message_stop"}`,
			}
			var terminal *schemas.BifrostResponsesStreamResponse
			seq := 0
			for _, frame := range frames {
				var chunk AnthropicStreamEvent
				if err := sonic.Unmarshal([]byte(frame), &chunk); err != nil {
					t.Fatalf("unmarshal %s: %v", frame, err)
				}
				responses, bErr, isLast := chunk.ToBifrostResponsesStream(ctx, seq, state)
				if bErr != nil {
					t.Fatalf("ToBifrostResponsesStream error: %v", bErr)
				}
				seq += len(responses)
				if isLast && len(responses) > 0 {
					terminal = responses[len(responses)-1]
				}
			}
			if terminal == nil || terminal.Response == nil {
				t.Fatal("stream produced no terminal event")
			}
			if terminal.Type != tc.wantType {
				t.Errorf("terminal event type = %q, want %q", terminal.Type, tc.wantType)
			}
			if terminal.Response.Status == nil || *terminal.Response.Status != tc.wantStatus {
				t.Errorf("terminal status = %v, want %q", terminal.Response.Status, tc.wantStatus)
			}
			assertIncompleteDetails(t, terminal.Response.IncompleteDetails, tc.wantIncomplete)
		})
	}
}

func assertIncompleteDetails(t *testing.T, got *schemas.ResponsesResponseIncompleteDetails, wantReason string) {
	t.Helper()
	if wantReason == "" {
		if got != nil {
			t.Errorf("incomplete_details = %+v, want nil", got)
		}
		return
	}
	if got == nil || got.Reason != wantReason {
		t.Errorf("incomplete_details = %+v, want reason %q", got, wantReason)
	}
}

// Follow-up to #7601: OpenAI marks the output item that was being written when the
// cap hit as status "incomplete". The response-level status was fixed, but the
// truncated message item still reported "completed".
func TestAnthropicResponsesTruncatedOutputItemIncomplete(t *testing.T) {
	for _, tc := range []struct {
		stopReason AnthropicStopReason
		want       string
	}{
		{AnthropicStopReasonMaxTokens, schemas.ResponsesResponseStatusIncomplete},
		{AnthropicStopReasonEndTurn, "completed"},
	} {
		t.Run(string(tc.stopReason), func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			resp := (&AnthropicMessageResponse{
				ID: "msg_01", Model: "claude-sonnet-4-6",
				Content:    []AnthropicContentBlock{{Type: AnthropicContentBlockTypeText, Text: schemas.Ptr("Rome was")}},
				StopReason: tc.stopReason,
				Usage:      &AnthropicUsage{InputTokens: 20, OutputTokens: 40},
			}).ToBifrostResponsesResponse(ctx)
			assertAnthropicLastOutputItemStatus(t, "non-stream", resp.Output, tc.want)

			state := AcquireAnthropicResponsesStreamState()
			defer ReleaseAnthropicResponsesStreamState(state)
			var terminal *schemas.BifrostResponsesStreamResponse
			seq := 0
			for _, frame := range []string{
				`{"type":"message_start","message":{"id":"msg_01","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[],"stop_reason":null,"usage":{"input_tokens":20,"output_tokens":1}}}`,
				`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
				`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Rome was"}}`,
				`{"type":"content_block_stop","index":0}`,
				`{"type":"message_delta","delta":{"stop_reason":"` + string(tc.stopReason) + `","stop_sequence":null},"usage":{"output_tokens":40}}`,
				`{"type":"message_stop"}`,
			} {
				var chunk AnthropicStreamEvent
				if err := sonic.Unmarshal([]byte(frame), &chunk); err != nil {
					t.Fatalf("unmarshal %s: %v", frame, err)
				}
				responses, bErr, isLast := chunk.ToBifrostResponsesStream(ctx, seq, state)
				if bErr != nil {
					t.Fatalf("ToBifrostResponsesStream error: %v", bErr)
				}
				seq += len(responses)
				if isLast && len(responses) > 0 {
					terminal = responses[len(responses)-1]
				}
			}
			if terminal == nil || terminal.Response == nil {
				t.Fatal("stream produced no terminal event")
			}
			assertAnthropicLastOutputItemStatus(t, "stream terminal", terminal.Response.Output, tc.want)
		})
	}
}

// TestConvertBifrostMessages_ShellCallKeepsCommands verifies that a shell_call
// replayed to Anthropic keeps its commands instead of collapsing to a bare type name.
func TestConvertBifrostMessages_ShellCallKeepsCommands(t *testing.T) {
	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()
	caps := schemas.ResolveModelCaps(schemas.Anthropic, "claude-sonnet-4-5-20250929")

	callID := "shell_call_1"
	timeout := 5000
	shellCall := schemas.ResponsesMessage{
		Type: schemas.Ptr(schemas.ResponsesMessageTypeShellCall),
		ResponsesToolMessage: &schemas.ResponsesToolMessage{
			CallID: &callID,
			Action: &schemas.ResponsesToolMessageActionStruct{
				ResponsesShellToolCallAction: &schemas.ResponsesShellToolCallAction{
					Commands:  []string{"ls -la", "cat go.mod"},
					TimeoutMS: &timeout,
				},
			},
			ResponsesShellCall: &schemas.ResponsesShellCall{
				Environment: &schemas.ResponsesShellCallEnvironment{Type: "local"},
			},
		},
	}

	msgs, _ := ConvertBifrostMessagesToAnthropicMessages(ctx, []schemas.ResponsesMessage{shellCall}, true, caps)
	if len(msgs) != 1 {
		t.Fatalf("expected 1 message, got %d: %+v", len(msgs), msgs)
	}
	if len(msgs[0].Content.ContentBlocks) != 1 || msgs[0].Content.ContentBlocks[0].Text == nil {
		t.Fatalf("expected a single text block, got %+v", msgs[0].Content.ContentBlocks)
	}

	text := *msgs[0].Content.ContentBlocks[0].Text
	for _, want := range []string{"ls -la", "cat go.mod", `"timeout_ms":5000`} {
		if !strings.Contains(text, want) {
			t.Errorf("shell call text missing %q, got:\n%s", want, text)
		}
	}
}

// TestConvertBifrostMessages_ShellCallOutputKeepsOutcome pins the replayed output:
// without the outcome a failed command reads like a successful one, and a silent
// command used to produce no message at all.
func TestConvertBifrostMessages_ShellCallOutputKeepsOutcome(t *testing.T) {
	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()
	caps := schemas.ResolveModelCaps(schemas.Anthropic, "claude-sonnet-4-5-20250929")

	callID := "shell_call_1"
	exit127 := 127
	exit0 := 0

	tests := []struct {
		name    string
		output  []schemas.ResponsesShellCallOutputContent
		want    []string
		notWant []string
	}{
		{
			name:   "failure keeps stderr and the exit code",
			output: []schemas.ResponsesShellCallOutputContent{{Stderr: "bash: nope: command not found", Outcome: schemas.ResponsesShellCallOutcome{Type: "exit", ExitCode: &exit127}}},
			want:   []string{"command not found", "[exit code 127]"},
		},
		{
			name:   "silent success still reaches the model",
			output: []schemas.ResponsesShellCallOutputContent{{Outcome: schemas.ResponsesShellCallOutcome{Type: "exit", ExitCode: &exit0}}},
			want:   []string{"[exit code 0]"},
		},
		{
			name:   "timeout is named",
			output: []schemas.ResponsesShellCallOutputContent{{Stdout: "partial", Outcome: schemas.ResponsesShellCallOutcome{Type: "timeout"}}},
			want:   []string{"partial", "[command timed out]"},
		},
		{
			name:   "no text and no outcome still emits a message",
			output: []schemas.ResponsesShellCallOutputContent{{}},
			want:   []string{"[no output]"},
		},
		{
			name:    "success with output does not gain noise",
			output:  []schemas.ResponsesShellCallOutputContent{{Stdout: "go.mod", Outcome: schemas.ResponsesShellCallOutcome{Type: "exit", ExitCode: &exit0}}},
			want:    []string{"go.mod", "[exit code 0]"},
			notWant: []string{"[no output]"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			msg := schemas.ResponsesMessage{
				Type: schemas.Ptr(schemas.ResponsesMessageTypeShellCallOutput),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID: &callID,
					Output: &schemas.ResponsesToolMessageOutputStruct{ResponsesShellCallOutput: tt.output},
				},
			}

			msgs, _ := ConvertBifrostMessagesToAnthropicMessages(ctx, []schemas.ResponsesMessage{msg}, true, caps)
			if len(msgs) != 1 {
				t.Fatalf("expected 1 message, got %d: %+v", len(msgs), msgs)
			}
			if len(msgs[0].Content.ContentBlocks) != 1 || msgs[0].Content.ContentBlocks[0].Text == nil {
				t.Fatalf("expected a single text block, got %+v", msgs[0].Content.ContentBlocks)
			}

			text := *msgs[0].Content.ContentBlocks[0].Text
			for _, want := range tt.want {
				if !strings.Contains(text, want) {
					t.Errorf("replayed output missing %q, got:\n%s", want, text)
				}
			}
			for _, notWant := range tt.notWant {
				if strings.Contains(text, notWant) {
					t.Errorf("replayed output must not contain %q, got:\n%s", notWant, text)
				}
			}
		})
	}
}

func assertAnthropicLastOutputItemStatus(t *testing.T, label string, output []schemas.ResponsesMessage, want string) {
	t.Helper()
	if len(output) == 0 {
		t.Fatalf("%s: no output items", label)
	}
	last := output[len(output)-1]
	if last.Status == nil || *last.Status != want {
		t.Errorf("%s: last output item status = %v, want %q", label, derefStatus(last.Status), want)
	}
}

func derefStatus(s *string) string {
	if s == nil {
		return "<nil>"
	}
	return *s
}

// perMessageEffortPiBody is the exact body Pi 0.87.1 sends when supportsMidConvoEffort is
// on: a top-level output_config.effort for the conversation plus an effort-only
// role:"system" message (empty content, output_config.effort) that overrides it for the
// current turn under beta mid-conversation-output-config-2026-07-01. The gateway must
// forward the override verbatim; AnthropicMessage previously kept only role and content,
// so the per-message effort was dropped and the upstream request ran at "high".
const perMessageEffortPiBody = `{
  "model": "claude-opus-5-5",
  "max_tokens": 128,
  "stream": true,
  "thinking": {"type": "adaptive"},
  "output_config": {"effort": "high"},
  "messages": [
    {"role": "user", "content": "Say hello."},
    {"role": "system", "content": [], "output_config": {"effort": "low"}}
  ]
}`

func decodeAnthropicMessagesBody(t *testing.T, body string) *AnthropicMessageRequest {
	t.Helper()
	var req AnthropicMessageRequest
	if err := schemas.Unmarshal([]byte(body), &req); err != nil {
		t.Fatalf("decoding Messages API body: %v", err)
	}
	return &req
}

// jsonArrayOfObjects marshals v (a slice) and decodes it back generically, so a test can
// assert on the wire shape without depending on struct fields that may not exist yet.
func jsonArrayOfObjects(t *testing.T, v any) ([]map[string]any, string) {
	t.Helper()
	raw, err := sonic.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var out []map[string]any
	if err := sonic.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	return out, string(raw)
}

// assertEffortOnlySystemMessage checks one wire message is the per-message effort form:
// role system, an empty content array, and output_config.effort == want.
func assertEffortOnlySystemMessage(t *testing.T, msg map[string]any, want string, wire string) {
	t.Helper()
	if msg["role"] != "system" {
		t.Errorf("role = %v, want system: %s", msg["role"], wire)
	}
	if content, ok := msg["content"].([]any); !ok || len(content) != 0 {
		t.Errorf("content = %v, want an empty array (effort-only message carries no text): %s", msg["content"], wire)
	}
	oc, _ := msg["output_config"].(map[string]any)
	if oc == nil || oc["effort"] != want {
		t.Errorf("output_config.effort = %v, want %q: %s", oc, want, wire)
	}
}

// TestAnthropicIngress_PerMessageEffortReachesNeutralRequest: the effort-only system
// message must survive the Anthropic -> Bifrost conversion as its own input item carrying
// the override, instead of being discarded for having no content blocks.
func TestAnthropicIngress_PerMessageEffortReachesNeutralRequest(t *testing.T) {
	t.Parallel()

	bifrostReq := decodeAnthropicMessagesBody(t, perMessageEffortPiBody).ToBifrostResponsesRequest(effortTestCtx(t))
	if bifrostReq == nil {
		t.Fatal("nil neutral request")
	}
	input, wire := jsonArrayOfObjects(t, bifrostReq.Input)
	if len(input) != 2 {
		t.Fatalf("neutral input has %d items, want 2 (the effort-only system message was dropped on ingress): %s", len(input), wire)
	}
	assertEffortOnlySystemMessage(t, input[1], "low", wire)
}

// TestAnthropicRoundTrip_PerMessageEffortOverrideForwarded is the direct regression for
// the report: the request Pi sends must leave the gateway with both the top-level effort
// and the per-message override intact.
func TestAnthropicRoundTrip_PerMessageEffortOverrideForwarded(t *testing.T) {
	t.Parallel()

	ctx := effortTestCtx(t)
	bifrostReq := decodeAnthropicMessagesBody(t, perMessageEffortPiBody).ToBifrostResponsesRequest(ctx)
	// Pi sends an unprefixed model, so ingress leaves Provider empty and core resolves it
	// from the model before egress (bifrost.go, req.Provider == ""). The converters never
	// see an empty provider in production, so resolve it here as roundTrip does.
	bifrostReq.Provider = schemas.Anthropic
	out, err := ToAnthropicResponsesRequest(ctx, bifrostReq)
	if err != nil {
		t.Fatalf("ToAnthropicResponsesRequest: %v", err)
	}
	if out.OutputConfig == nil || out.OutputConfig.Effort == nil || *out.OutputConfig.Effort != "high" {
		t.Errorf("top-level output_config.effort = %v, want high", out.OutputConfig)
	}
	msgs, wire := jsonArrayOfObjects(t, out.Messages)
	if len(msgs) != 2 {
		t.Fatalf("forwarded messages = %d, want 2 (per-message effort override was dropped, upstream runs at the top-level effort): %s", len(msgs), wire)
	}
	if msgs[0]["role"] != "user" {
		t.Errorf("messages[0].role = %v, want user: %s", msgs[0]["role"], wire)
	}
	assertEffortOnlySystemMessage(t, msgs[1], "low", wire)
}

// TestToAnthropicResponsesRequest_PerMessageEffortFromNeutralInput covers the neutral wire:
// a /v1/responses caller expressing the same override on an input item reaches Anthropic
// in the documented shape.
func TestToAnthropicResponsesRequest_PerMessageEffortFromNeutralInput(t *testing.T) {
	t.Parallel()

	var input []schemas.ResponsesMessage
	if err := schemas.Unmarshal([]byte(`[
		{"type":"message","role":"user","content":"Say hello."},
		{"type":"message","role":"system","content":[],"output_config":{"effort":"low"}}
	]`), &input); err != nil {
		t.Fatalf("decode neutral input: %v", err)
	}
	ctx := effortTestCtx(t)
	out, err := ToAnthropicResponsesRequest(ctx, &schemas.BifrostResponsesRequest{
		Provider: schemas.Anthropic,
		Model:    "claude-opus-5-5",
		Input:    input,
		Params:   &schemas.ResponsesParameters{MaxOutputTokens: schemas.Ptr(128)},
	})
	if err != nil {
		t.Fatalf("ToAnthropicResponsesRequest: %v", err)
	}
	msgs, wire := jsonArrayOfObjects(t, out.Messages)
	if len(msgs) != 2 {
		t.Fatalf("forwarded messages = %d, want 2 (neutral per-message effort was dropped): %s", len(msgs), wire)
	}
	assertEffortOnlySystemMessage(t, msgs[1], "low", wire)
}

// TestToAnthropicResponsesRequest_PerMessageEffortSurvivesTextFallbacks: a system item that
// carries text AND a per-message effort can only go out natively when its placement is
// valid. On the hoist (leading run) and inline (rejected placement) fallbacks the text cannot
// carry the override, so it is re-emitted as an effort-only system message, which Anthropic
// exempts from placement rules ("It can appear anywhere in messages, including as the first
// entry", https://platform.claude.com/docs/en/build-with-claude/effort). Without it the
// caller's effort change is silently lost (PR #8018 review).
func TestToAnthropicResponsesRequest_PerMessageEffortSurvivesTextFallbacks(t *testing.T) {
	t.Parallel()

	convert := func(t *testing.T, provider schemas.ModelProvider, inputJSON string) ([]map[string]any, string, *AnthropicMessageRequest) {
		t.Helper()
		var input []schemas.ResponsesMessage
		if err := schemas.Unmarshal([]byte(inputJSON), &input); err != nil {
			t.Fatalf("decode neutral input: %v", err)
		}
		out, err := ToAnthropicResponsesRequest(effortTestCtx(t), &schemas.BifrostResponsesRequest{
			Provider: provider,
			Model:    "claude-opus-5-5",
			Input:    input,
			Params:   &schemas.ResponsesParameters{MaxOutputTokens: schemas.Ptr(128)},
		})
		if err != nil {
			t.Fatalf("ToAnthropicResponsesRequest: %v", err)
		}
		msgs, wire := jsonArrayOfObjects(t, out.Messages)
		return msgs, wire, out
	}

	t.Run("hoisted leading system item keeps its effort", func(t *testing.T) {
		t.Parallel()
		msgs, wire, out := convert(t, schemas.Anthropic, `[
			{"type":"message","role":"system","content":"Be terse.","output_config":{"effort":"low"}},
			{"type":"message","role":"user","content":"Say hello."}
		]`)
		system, _ := sonic.Marshal(out.System)
		if !strings.Contains(string(system), "Be terse.") {
			t.Fatalf("leading system text was not hoisted into system: %s", system)
		}
		if len(msgs) != 2 {
			t.Fatalf("messages = %d, want 2 (effort-only override + user): %s", len(msgs), wire)
		}
		assertEffortOnlySystemMessage(t, msgs[0], "low", wire)
		if msgs[1]["role"] != "user" {
			t.Fatalf("messages[1].role = %v, want user: %s", msgs[1]["role"], wire)
		}
	})

	t.Run("inlined mid-conversation system item keeps its effort", func(t *testing.T) {
		t.Parallel()
		// Followed by a user turn, so the native placement is rejected and the text is inlined.
		msgs, wire, _ := convert(t, schemas.Anthropic, `[
			{"type":"message","role":"user","content":"First question."},
			{"type":"message","role":"system","content":"Be terse.","output_config":{"effort":"low"}},
			{"type":"message","role":"user","content":"Second question."}
		]`)
		effortAt := -1
		for i, m := range msgs {
			if m["role"] == "system" {
				if effortAt != -1 {
					t.Fatalf("more than one system message: %s", wire)
				}
				effortAt = i
				assertEffortOnlySystemMessage(t, m, "low", wire)
			}
		}
		if effortAt == -1 {
			t.Fatalf("per-message effort lost on the inline fallback: %s", wire)
		}
		if effortAt+1 >= len(msgs) {
			t.Fatalf("effort-only message must precede the inlined reminder: %s", wire)
		}
		next, _ := sonic.Marshal(msgs[effortAt+1])
		if !strings.Contains(string(next), "system-reminder") || !strings.Contains(string(next), "Be terse.") {
			t.Fatalf("message after the effort-only override is not the inlined reminder: %s", wire)
		}
	})

	t.Run("unsupported surface emits no override on the hoist", func(t *testing.T) {
		t.Parallel()
		var input []schemas.ResponsesMessage
		if err := schemas.Unmarshal([]byte(`[
			{"type":"message","role":"system","content":"Be terse.","output_config":{"effort":"low"}},
			{"type":"message","role":"user","content":"Say hello."}
		]`), &input); err != nil {
			t.Fatalf("decode neutral input: %v", err)
		}
		// Bedrock rejects per-message effort on Opus 5 ("Extra inputs are not permitted").
		out, err := ToAnthropicResponsesRequest(effortTestCtx(t), &schemas.BifrostResponsesRequest{
			Provider: schemas.Bedrock,
			Model:    "global.anthropic.claude-opus-5",
			Input:    input,
			Params:   &schemas.ResponsesParameters{MaxOutputTokens: schemas.Ptr(128)},
		})
		if err != nil {
			t.Fatalf("ToAnthropicResponsesRequest: %v", err)
		}
		msgs, wire := jsonArrayOfObjects(t, out.Messages)
		if len(msgs) != 1 || msgs[0]["role"] != "user" {
			t.Fatalf("Bedrock Opus 5 must receive only the user turn: %s", wire)
		}
	})
}

// TestAnthropicRoundTrip_PerMessageEffortDroppedWhenModelLacksSupport pins the fail-soft
// side: Opus 4.8 accepts mid-conversation system messages but not per-turn effort
// (Anthropic 400s "output_config.effort requires a model that supports per-turn effort"),
// so the override is dropped rather than forwarded into a guaranteed rejection.
func TestAnthropicRoundTrip_PerMessageEffortDroppedWhenModelLacksSupport(t *testing.T) {
	t.Parallel()

	ctx := effortTestCtx(t)
	body := strings.Replace(perMessageEffortPiBody, "claude-opus-5-5", "claude-opus-4-8", 1)
	bifrostReq := decodeAnthropicMessagesBody(t, body).ToBifrostResponsesRequest(ctx)
	bifrostReq.Provider = schemas.Anthropic // see TestAnthropicRoundTrip_PerMessageEffortOverrideForwarded
	out, err := ToAnthropicResponsesRequest(ctx, bifrostReq)
	if err != nil {
		t.Fatalf("ToAnthropicResponsesRequest: %v", err)
	}
	msgs, wire := jsonArrayOfObjects(t, out.Messages)
	if len(msgs) != 1 || msgs[0]["role"] != "user" {
		t.Fatalf("forwarded messages = %s, want only the user turn on a model without per-turn effort", wire)
	}
	if out.OutputConfig == nil || out.OutputConfig.Effort == nil || *out.OutputConfig.Effort != "high" {
		t.Errorf("top-level output_config.effort = %v, want high (unchanged)", out.OutputConfig)
	}
}

// TestBuildAnthropicResponsesRequestBody_PerMessageEffortInEffect drives the typed builder
// (Anthropic, Vertex, Foundry, Mantle and Bedrock InvokeModel all build through it) with what
// Pi sends: the top level pinned to "low" for caching and the active level in a trailing
// effort-only message. A pair that takes per-message effort gets the marker and the pinned top
// level untouched; any other pair runs the reply at the marker's level, not at "low".
func TestBuildAnthropicResponsesRequestBody_PerMessageEffortInEffect(t *testing.T) {
	t.Parallel()
	pi := func(model, topLevel, thinking string) string {
		top := ""
		if topLevel != "" {
			top = `"output_config":{"effort":"` + topLevel + `"},`
		}
		return `{"model":"` + model + `","max_tokens":1024,"thinking":` + thinking + `,` + top +
			`"messages":[{"role":"user","content":"Review this diff."},{"role":"system","content":[],"output_config":{"effort":"xhigh"}}]}`
	}
	const adaptive = `{"type":"adaptive"}`
	for _, tc := range []struct {
		name       string
		provider   schemas.ModelProvider
		model      string
		body       string
		wantTop    string
		wantMarker bool
	}{
		{"anthropic opus 5.5 forwards the marker", schemas.Anthropic, "claude-opus-5-5", pi("claude-opus-5-5", "low", adaptive), "low", true},
		{"anthropic haiku 5.5 forwards the marker", schemas.Anthropic, "claude-haiku-5-5", pi("claude-haiku-5-5", "low", adaptive), "low", true},
		{"vertex opus 5.5 forwards the marker", schemas.Vertex, "claude-opus-5-5", pi("claude-opus-5-5", "low", adaptive), "low", true},
		{"azure sonnet 5.5 forwards the marker", schemas.Azure, "claude-sonnet-5-5", pi("claude-sonnet-5-5", "low", adaptive), "low", true},
		{"bedrock invoke opus 5.5 forwards the marker", schemas.Bedrock, "global.anthropic.claude-opus-5-5", pi("global.anthropic.claude-opus-5-5", "low", adaptive), "low", true},
		{"bedrock invoke opus 5 runs at the marker's level", schemas.Bedrock, "global.anthropic.claude-opus-5", pi("global.anthropic.claude-opus-5", "low", adaptive), "xhigh", false},
		{"mantle opus 5 runs at the marker's level", schemas.BedrockMantle, "anthropic.claude-opus-5", pi("anthropic.claude-opus-5", "low", adaptive), "xhigh", false},
		{"anthropic fable 5 runs at the marker's level", schemas.Anthropic, "claude-fable-5", pi("claude-fable-5", "low", adaptive), "xhigh", false},
		// Opus 4.6 has no xhigh: the moved level snaps onto its ladder (ties round up), never past it.
		{"anthropic opus 4.6 snaps the marker's level onto its ladder", schemas.Anthropic, "claude-opus-4-6", pi("claude-opus-4-6", "low", adaptive), "max", false},
		// The caller sent no top-level effort, so the native-surface restore clears the
		// converter's default; the marker's level must survive that.
		{"no top-level effort still runs at the marker's level", schemas.Anthropic, "claude-fable-5", pi("claude-fable-5", "", adaptive), "xhigh", false},
		{"thinking disabled keeps the request-level effort", schemas.Bedrock, "global.anthropic.claude-opus-5", pi("global.anthropic.claude-opus-5", "low", `{"type":"disabled"}`), "low", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := effortTestCtx(t)
			req := decodeAnthropicMessagesBody(t, tc.body).ToBifrostResponsesRequest(ctx)
			req.Provider = tc.provider
			req.Model = tc.model
			out, bifrostErr := BuildAnthropicResponsesRequestBody(ctx, req, AnthropicRequestBuildConfig{Provider: tc.provider})
			if bifrostErr != nil {
				t.Fatalf("BuildAnthropicResponsesRequestBody: %v", bifrostErr.Error)
			}
			if got := providerUtils.GetJSONField(out, "output_config.effort").String(); got != tc.wantTop {
				t.Errorf("top-level output_config.effort = %q, want %q; body=%s", got, tc.wantTop, out)
			}
			msgs := providerUtils.GetJSONField(out, "messages").Array()
			hasMarker := len(msgs) == 2 && msgs[1].Get("output_config.effort").String() == "xhigh"
			if hasMarker != tc.wantMarker || (!tc.wantMarker && len(msgs) != 1) {
				t.Errorf("messages = %s, want marker forwarded = %v", providerUtils.GetJSONField(out, "messages").Raw, tc.wantMarker)
			}
		})
	}
}

// BenchmarkHoistPerMessageEffort measures what the typed builder's hoist costs per request:
// every Claude request without markers, and Pi's markers on a host that forwards them
// natively and on one where the level is moved to the top level.
func BenchmarkHoistPerMessageEffort(b *testing.B) {
	history := func(turns int, markers bool) []schemas.ResponsesMessage {
		var input []schemas.ResponsesMessage
		for i := range turns {
			if markers {
				input = append(input, schemas.ResponsesMessage{Type: new(schemas.ResponsesMessageTypeMessage), Role: new(schemas.ResponsesInputMessageRoleSystem), Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{}}, OutputConfig: &schemas.ResponsesMessageOutputConfig{Effort: new("high")}})
			}
			input = append(input,
				schemas.ResponsesMessage{Type: new(schemas.ResponsesMessageTypeMessage), Role: new(schemas.ResponsesInputMessageRoleAssistant), Content: &schemas.ResponsesMessageContent{ContentStr: new(fmt.Sprintf("reply %d", i))}},
				schemas.ResponsesMessage{Type: new(schemas.ResponsesMessageTypeMessage), Role: new(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: new(fmt.Sprintf("turn %d", i))}},
			)
		}
		return input
	}
	for _, tc := range []struct {
		name     string
		provider schemas.ModelProvider
		model    string
		markers  bool
	}{
		{"no_marker_bedrock_sonnet_4_6", schemas.Bedrock, "global.anthropic.claude-sonnet-4-6", false},
		{"pi_markers_vertex_sonnet_5_5_native", schemas.Vertex, "claude-sonnet-5-5", true},
		{"pi_markers_bedrock_sonnet_5_5_hoisted", schemas.Bedrock, "global.anthropic.claude-sonnet-5-5", true},
	} {
		for _, turns := range []int{100, 1000} {
			input := history(turns, tc.markers)
			b.Run(fmt.Sprintf("%s_%d_items", tc.name, len(input)), func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					hoistPerMessageEffort(&AnthropicMessageRequest{}, input, tc.provider, tc.model)
				}
			})
		}
	}
}

// TestToAnthropicResponsesRequest_PerMessageEffortEmptyStringContent: content:"" with an
// override is the effort-only form as much as content:[] is, even as the first item. A
// non-nil empty string must not be hoisted into the system block with the effort dropped.
func TestToAnthropicResponsesRequest_PerMessageEffortEmptyStringContent(t *testing.T) {
	t.Parallel()

	var input []schemas.ResponsesMessage
	if err := schemas.Unmarshal([]byte(`[
		{"type":"message","role":"system","content":"","output_config":{"effort":"low"}},
		{"type":"message","role":"user","content":"Say hello."}
	]`), &input); err != nil {
		t.Fatalf("decode neutral input: %v", err)
	}
	ctx := effortTestCtx(t)
	out, err := ToAnthropicResponsesRequest(ctx, &schemas.BifrostResponsesRequest{
		Provider: schemas.Anthropic, Model: "claude-opus-5-5", Input: input,
		Params: &schemas.ResponsesParameters{MaxOutputTokens: schemas.Ptr(128)},
	})
	if err != nil {
		t.Fatalf("ToAnthropicResponsesRequest: %v", err)
	}
	if out.System != nil {
		t.Errorf("empty-string effort-only item was hoisted into the system block: %+v", out.System)
	}
	msgs, wire := jsonArrayOfObjects(t, out.Messages)
	if len(msgs) != 2 || msgs[1]["role"] != "user" {
		t.Fatalf("forwarded messages = %s, want [effort-only system, user]", wire)
	}
	assertEffortOnlySystemMessage(t, msgs[0], "low", wire)
}

// TestToAnthropicResponsesRequest_PerMessageEffortThenTextSystemStaysNative: "Consecutive
// system messages are accepted and treated as a single system section" (Anthropic docs), so
// a text-bearing system item right after an emitted effort-only one must still be judged
// against the user turn before the group, not against its sibling, and stay native.
func TestToAnthropicResponsesRequest_PerMessageEffortThenTextSystemStaysNative(t *testing.T) {
	t.Parallel()

	var input []schemas.ResponsesMessage
	if err := schemas.Unmarshal([]byte(`[
		{"type":"message","role":"user","content":"Hello"},
		{"type":"message","role":"system","content":[],"output_config":{"effort":"low"}},
		{"type":"message","role":"system","content":"Respond in one word.","output_config":{"effort":"high"}}
	]`), &input); err != nil {
		t.Fatalf("decode neutral input: %v", err)
	}
	ctx := effortTestCtx(t)
	out, err := ToAnthropicResponsesRequest(ctx, &schemas.BifrostResponsesRequest{
		Provider: schemas.Anthropic, Model: "claude-opus-5-5", Input: input,
		Params: &schemas.ResponsesParameters{MaxOutputTokens: schemas.Ptr(128)},
	})
	if err != nil {
		t.Fatalf("ToAnthropicResponsesRequest: %v", err)
	}
	msgs, wire := jsonArrayOfObjects(t, out.Messages)
	if len(msgs) != 3 || msgs[0]["role"] != "user" || msgs[1]["role"] != "system" || msgs[2]["role"] != "system" {
		t.Fatalf("forwarded roles wrong, want user,system,system (text item was inlined as a user reminder): %s", wire)
	}
	assertEffortOnlySystemMessage(t, msgs[1], "low", wire)
	if msgs[2]["content"] != "Respond in one word." {
		t.Errorf("text system item content = %v, want the text kept native: %s", msgs[2]["content"], wire)
	}
	oc, _ := msgs[2]["output_config"].(map[string]any)
	if oc == nil || oc["effort"] != "high" {
		t.Errorf("text system item lost its override, output_config = %v: %s", oc, wire)
	}
}

// TestToAnthropicResponsesRequest_PerMessageEffortTextSystemOnSonnet55: Sonnet 5.5 supports
// both mid-conversation system messages and per-message effort (Anthropic docs), so a
// text-bearing system item with an override must take the native path there, not be
// inlined as a user reminder with the override dropped.
func TestToAnthropicResponsesRequest_PerMessageEffortTextSystemOnSonnet55(t *testing.T) {
	t.Parallel()

	var input []schemas.ResponsesMessage
	if err := schemas.Unmarshal([]byte(`[
		{"type":"message","role":"user","content":"Hello"},
		{"type":"message","role":"system","content":"Respond in one word.","output_config":{"effort":"low"}}
	]`), &input); err != nil {
		t.Fatalf("decode neutral input: %v", err)
	}
	ctx := effortTestCtx(t)
	out, err := ToAnthropicResponsesRequest(ctx, &schemas.BifrostResponsesRequest{
		Provider: schemas.Anthropic, Model: "claude-sonnet-5-5", Input: input,
		Params: &schemas.ResponsesParameters{MaxOutputTokens: schemas.Ptr(128)},
	})
	if err != nil {
		t.Fatalf("ToAnthropicResponsesRequest: %v", err)
	}
	msgs, wire := jsonArrayOfObjects(t, out.Messages)
	if len(msgs) != 2 || msgs[1]["role"] != "system" {
		t.Fatalf("forwarded roles wrong, want user,system on Sonnet 5.5: %s", wire)
	}
	oc, _ := msgs[1]["output_config"].(map[string]any)
	if oc == nil || oc["effort"] != "low" {
		t.Errorf("Sonnet 5.5 text system item lost its override, output_config = %v: %s", oc, wire)
	}
}

// TestToAnthropicResponsesRequest_PerMessageEffortSystemGroupTrailingBoundary: the placement
// rule applies to a consecutive system group "as a whole", so the FIRST member of
// [user, system(text+override), system(text)] must be judged by what follows the group (end
// of messages), not by its sibling. Judging it by the sibling inlines it and drops its override.
func TestToAnthropicResponsesRequest_PerMessageEffortSystemGroupTrailingBoundary(t *testing.T) {
	t.Parallel()

	var input []schemas.ResponsesMessage
	if err := schemas.Unmarshal([]byte(`[
		{"type":"message","role":"user","content":"Hello"},
		{"type":"message","role":"system","content":"Answer in lowercase.","output_config":{"effort":"low"}},
		{"type":"message","role":"system","content":"Be brief."}
	]`), &input); err != nil {
		t.Fatalf("decode neutral input: %v", err)
	}
	ctx := effortTestCtx(t)
	out, err := ToAnthropicResponsesRequest(ctx, &schemas.BifrostResponsesRequest{
		Provider: schemas.Anthropic, Model: "claude-opus-5-5", Input: input,
		Params: &schemas.ResponsesParameters{MaxOutputTokens: schemas.Ptr(128)},
	})
	if err != nil {
		t.Fatalf("ToAnthropicResponsesRequest: %v", err)
	}
	msgs, wire := jsonArrayOfObjects(t, out.Messages)
	if len(msgs) != 3 || msgs[0]["role"] != "user" || msgs[1]["role"] != "system" || msgs[2]["role"] != "system" {
		t.Fatalf("forwarded roles wrong, want user,system,system (first system item was inlined as a user reminder): %s", wire)
	}
	oc, _ := msgs[1]["output_config"].(map[string]any)
	if oc == nil || oc["effort"] != "low" {
		t.Errorf("first system item lost its override, output_config = %v: %s", oc, wire)
	}
}

// TestToAnthropicResponsesRequest_LeadingEffortOnlyKeepsSystemPromptHoisted: an effort-only
// item emitted first is not a conversation turn. The system prompt that follows it is still
// the leading system run and must be hoisted into the top-level system block, not demoted to
// a mid-conversation reminder (which here would be inlined as a user turn, leaving system null).
func TestToAnthropicResponsesRequest_LeadingEffortOnlyKeepsSystemPromptHoisted(t *testing.T) {
	t.Parallel()

	var input []schemas.ResponsesMessage
	if err := schemas.Unmarshal([]byte(`[
		{"type":"message","role":"system","content":[],"output_config":{"effort":"low"}},
		{"type":"message","role":"system","content":"Always answer in JSON."},
		{"type":"message","role":"user","content":"Hello"}
	]`), &input); err != nil {
		t.Fatalf("decode neutral input: %v", err)
	}
	ctx := effortTestCtx(t)
	out, err := ToAnthropicResponsesRequest(ctx, &schemas.BifrostResponsesRequest{
		Provider: schemas.Anthropic, Model: "claude-opus-5-5", Input: input,
		Params: &schemas.ResponsesParameters{MaxOutputTokens: schemas.Ptr(128)},
	})
	if err != nil {
		t.Fatalf("ToAnthropicResponsesRequest: %v", err)
	}
	if out.System == nil || out.System.ContentStr == nil || *out.System.ContentStr != "Always answer in JSON." {
		t.Errorf("leading system prompt was not hoisted into the system block: %+v", out.System)
	}
	msgs, wire := jsonArrayOfObjects(t, out.Messages)
	if len(msgs) != 2 || msgs[0]["role"] != "system" || msgs[1]["role"] != "user" {
		t.Fatalf("forwarded roles wrong, want system(effort-only),user (system prompt demoted to a user reminder): %s", wire)
	}
	assertEffortOnlySystemMessage(t, msgs[0], "low", wire)
}

// A turn that ended on a requested stop sequence must reach Anthropic-compatible
// clients as stop_reason "stop_sequence" with the matched string, not end_turn/null,
// after the Anthropic -> Bifrost Responses -> Anthropic round trip.

// assertStopFields checks that a converted stop_reason and stop_sequence match the
// expected pair, treating a nil wantSeq as requiring a null stop_sequence.
func assertStopFields(t *testing.T, gotReason AnthropicStopReason, gotSeq *string, wantReason AnthropicStopReason, wantSeq *string) {
	t.Helper()
	if gotReason != wantReason {
		t.Errorf("stop_reason = %q, want %q", gotReason, wantReason)
	}
	switch {
	case wantSeq == nil && gotSeq != nil:
		t.Errorf("stop_sequence = %q, want null", *gotSeq)
	case wantSeq != nil && (gotSeq == nil || *gotSeq != *wantSeq):
		t.Errorf("stop_sequence = %v, want %q", gotSeq, *wantSeq)
	}
}

// TestStopSequence_NonStreamingRoundTrip verifies that a non-streaming Anthropic message
// keeps its stop_reason and matched stop_sequence through the Responses round trip, and
// that a stray sequence on a non-stop_sequence reason is dropped.
func TestStopSequence_NonStreamingRoundTrip(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		reason     AnthropicStopReason
		sequence   *string
		wantReason AnthropicStopReason
		wantSeq    *string
	}{
		{"stop_sequence keeps reason and match", AnthropicStopReasonStopSequence, schemas.Ptr("###"), AnthropicStopReasonStopSequence, schemas.Ptr("###")},
		{"end_turn stays end_turn", AnthropicStopReasonEndTurn, nil, AnthropicStopReasonEndTurn, nil},
		{"stray sequence on end_turn is dropped", AnthropicStopReasonEndTurn, schemas.Ptr("###"), AnthropicStopReasonEndTurn, nil},
		{"max_tokens unaffected", AnthropicStopReasonMaxTokens, nil, AnthropicStopReasonMaxTokens, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
			defer cancel()

			anthropicResp := &AnthropicMessageResponse{
				ID:           "msg_stopseq",
				Type:         "message",
				Role:         "assistant",
				Model:        "claude-sonnet-4-5",
				StopReason:   tt.reason,
				StopSequence: tt.sequence,
				Content:      []AnthropicContentBlock{{Type: AnthropicContentBlockTypeText, Text: schemas.Ptr("1 2 3")}},
			}
			result := ToAnthropicResponsesResponse(ctx, anthropicResp.ToBifrostResponsesResponse(ctx))
			assertStopFields(t, result.StopReason, result.StopSequence, tt.wantReason, tt.wantSeq)
		})
	}
}

// TestStopSequence_BifrostStopWithoutSequenceIsEndTurn verifies that the ambiguous "stop"
// OpenAI-style providers report with no matched sequence keeps mapping to end_turn
// rather than guessing stop_sequence.
func TestStopSequence_BifrostStopWithoutSequenceIsEndTurn(t *testing.T) {
	t.Parallel()
	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()

	result := ToAnthropicResponsesResponse(ctx, &schemas.BifrostResponsesResponse{
		Model:      "gpt-5.1",
		StopReason: schemas.Ptr(string(schemas.BifrostFinishReasonStop)),
	})
	assertStopFields(t, result.StopReason, result.StopSequence, AnthropicStopReasonEndTurn, nil)
}

// TestStopSequence_StreamingRoundTrip verifies that stop_reason and stop_sequence survive
// streaming conversion, both on the relayed message_delta and on the message_delta
// synthesized from response.completed.
func TestStopSequence_StreamingRoundTrip(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		reason     AnthropicStopReason
		sequence   *string
		wantReason AnthropicStopReason
		wantSeq    *string
	}{
		{"stop_sequence", AnthropicStopReasonStopSequence, schemas.Ptr("END"), AnthropicStopReasonStopSequence, schemas.Ptr("END")},
		{"end_turn", AnthropicStopReasonEndTurn, nil, AnthropicStopReasonEndTurn, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ingressCtx := context.WithValue(context.Background(), schemas.BifrostContextKeyIntegrationType, "anthropic")
			state := newFallbackStreamState()

			delta := &AnthropicStreamEvent{
				Type:  AnthropicStreamEventTypeMessageDelta,
				Delta: &AnthropicStreamDelta{StopReason: schemas.Ptr(tt.reason), StopSequence: tt.sequence},
				Usage: &AnthropicUsage{OutputTokens: 3},
			}
			deltaResps, bErr, _ := delta.ToBifrostResponsesStream(ingressCtx, 1, state)
			if bErr != nil || len(deltaResps) != 1 || deltaResps[0].Response == nil {
				t.Fatalf("unexpected message_delta conversion: %v %+v", bErr, deltaResps)
			}
			stop := &AnthropicStreamEvent{Type: AnthropicStreamEventTypeMessageStop}
			stopResps, bErr, _ := stop.ToBifrostResponsesStream(ingressCtx, 2, state)
			if bErr != nil || len(stopResps) != 1 || stopResps[0].Response == nil {
				t.Fatalf("unexpected message_stop conversion: %v %+v", bErr, stopResps)
			}

			// Egress of the relayed message_delta event.
			egressCtx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
			defer cancel()
			egressCtx.SetValue(schemas.BifrostContextKeyIntegrationType, "anthropic")
			events := ToAnthropicResponsesStreamResponse(egressCtx, deltaResps[0])
			if len(events) == 0 || events[0].Delta == nil || events[0].Delta.StopReason == nil {
				t.Fatalf("message_delta egress missing stop_reason: %+v", events)
			}
			assertStopFields(t, *events[0].Delta.StopReason, events[0].Delta.StopSequence, tt.wantReason, tt.wantSeq)

			// Egress when message_delta is synthesized from response.completed.
			completedCtx, cancel2 := schemas.NewBifrostContextWithCancel(context.Background())
			defer cancel2()
			events = ToAnthropicResponsesStreamResponse(completedCtx, stopResps[0])
			if len(events) != 2 || events[0].Delta == nil || events[0].Delta.StopReason == nil {
				t.Fatalf("completed egress missing message_delta: %+v", events)
			}
			assertStopFields(t, *events[0].Delta.StopReason, events[0].Delta.StopSequence, tt.wantReason, tt.wantSeq)
		})
	}
}

// TestConvertBifrostMessages_UnsupportedToolCallWithoutShellAction verifies the
// generic fallback still applies to non-shell unsupported tool calls.
func TestConvertBifrostMessages_UnsupportedToolCallWithoutShellAction(t *testing.T) {
	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()
	caps := schemas.ResolveModelCaps(schemas.Anthropic, "claude-sonnet-4-5-20250929")

	callID := "fs_1"
	fileSearch := schemas.ResponsesMessage{
		Type: schemas.Ptr(schemas.ResponsesMessageTypeFileSearchCall),
		ResponsesToolMessage: &schemas.ResponsesToolMessage{
			CallID: &callID,
			Name:   schemas.Ptr("file_search"),
		},
	}

	msgs, _ := ConvertBifrostMessagesToAnthropicMessages(ctx, []schemas.ResponsesMessage{fileSearch}, true, caps)
	if len(msgs) != 1 || len(msgs[0].Content.ContentBlocks) != 1 || msgs[0].Content.ContentBlocks[0].Text == nil {
		t.Fatalf("expected a single text block, got %+v", msgs)
	}
	if text := *msgs[0].Content.ContentBlocks[0].Text; !strings.Contains(text, "Tool call: file_search") {
		t.Fatalf("unexpected fallback text: %s", text)
	}
}

// TestConvertBifrostToolsToAnthropicDropsMCPAllowedCallers pins the drop. Anthropic
// answers "tools.0.mcp_toolset.allowed_callers: Extra inputs are not permitted", so the
// restriction is not expressible on a toolset and must not fail the request either.
func TestConvertBifrostToolsToAnthropicDropsMCPAllowedCallers(t *testing.T) {
	caps := schemas.ModelCaps{}
	mcpTool := func(callers []string) schemas.ResponsesTool {
		return schemas.ResponsesTool{
			Type:           schemas.ResponsesToolTypeMCP,
			AllowedCallers: callers,
			ResponsesToolMCP: &schemas.ResponsesToolMCP{
				ServerLabel: "docs",
				ServerURL:   schemas.Ptr("https://mcp.example.com"),
			},
		}
	}

	for _, tc := range []struct {
		name    string
		callers []string
	}{
		{"no callers", nil},
		{"direct", []string{"direct"}},
		{"programmatic", []string{"programmatic"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tools, servers, err := convertBifrostToolsToAnthropic(caps, []schemas.ResponsesTool{mcpTool(tc.callers)}, schemas.Anthropic)
			if err != nil {
				t.Fatalf("convert failed: %v", err)
			}
			if len(servers) != 1 || len(tools) != 1 || tools[0].MCPToolset == nil {
				t.Fatalf("expected one mcp server and one toolset, got %d servers and %+v", len(servers), tools)
			}
			data, err := sonic.Marshal(tools[0])
			if err != nil {
				t.Fatalf("marshal failed: %v", err)
			}
			if strings.Contains(string(data), "allowed_callers") {
				t.Fatalf("mcp_toolset must not carry allowed_callers: %s", data)
			}
		})
	}

	// The callers are dropped, so they must not reach the shared code-execution
	// resolution either: no version raise, and no failure on a legacy version.
	t.Run("does not raise the code execution version", func(t *testing.T) {
		tools, _, err := convertBifrostToolsToAnthropic(caps, []schemas.ResponsesTool{
			{Type: schemas.ResponsesToolTypeCodeInterpreter, ResponsesToolCodeInterpreter: &schemas.ResponsesToolCodeInterpreter{}},
			mcpTool([]string{"programmatic"}),
		}, schemas.Anthropic)
		if err != nil {
			t.Fatalf("convert failed: %v", err)
		}
		assertCodeExecutionVersion(t, tools, "code_execution_20250825")
	})

	t.Run("does not trip the legacy version guard", func(t *testing.T) {
		_, _, err := convertBifrostToolsToAnthropic(caps, []schemas.ResponsesTool{
			{
				Type:                         schemas.ResponsesToolTypeCodeInterpreter,
				ResponsesToolCodeInterpreter: &schemas.ResponsesToolCodeInterpreter{Version: schemas.Ptr("code_execution_20250522")},
			},
			mcpTool([]string{"programmatic"}),
		}, schemas.Anthropic)
		if err != nil {
			t.Fatalf("an mcp caller must not fail the request: %v", err)
		}
	})

	// A real programmatic caller alongside an mcp tool is still translated.
	t.Run("a function tool beside it still gets its caller", func(t *testing.T) {
		tools, _, err := convertBifrostToolsToAnthropic(caps, []schemas.ResponsesTool{
			mcpTool([]string{"programmatic"}),
			{
				Type:                  schemas.ResponsesToolTypeFunction,
				Name:                  schemas.Ptr("query_database"),
				AllowedCallers:        []string{"programmatic"},
				ResponsesToolFunction: &schemas.ResponsesToolFunction{},
			},
		}, schemas.Anthropic)
		if err != nil {
			t.Fatalf("convert failed: %v", err)
		}
		assertToolCallers(t, tools, "query_database", []string{"code_execution_20260120"})
	})
}

// TestConvertBifrostToolsToAnthropicTranslatesProgrammaticCaller runs the rewrite
// through the request converter, including the code_interpreter version it has to
// raise so programmatic tool calling exists at all.
func TestConvertBifrostToolsToAnthropicTranslatesProgrammaticCaller(t *testing.T) {
	caps := schemas.ModelCaps{}
	queryTool := schemas.ResponsesTool{
		Type:                  schemas.ResponsesToolTypeFunction,
		Name:                  schemas.Ptr("query_database"),
		AllowedCallers:        []string{"programmatic"},
		ResponsesToolFunction: &schemas.ResponsesToolFunction{},
	}

	t.Run("version-less code_interpreter is raised to 20260120", func(t *testing.T) {
		tools, _, err := convertBifrostToolsToAnthropic(caps, []schemas.ResponsesTool{
			{Type: schemas.ResponsesToolTypeCodeInterpreter, ResponsesToolCodeInterpreter: &schemas.ResponsesToolCodeInterpreter{}},
			queryTool,
		}, schemas.Anthropic)
		if err != nil {
			t.Fatalf("convert failed: %v", err)
		}
		assertToolCallers(t, tools, "query_database", []string{"code_execution_20260120"})
		assertCodeExecutionVersion(t, tools, "code_execution_20260120")
	})

	t.Run("explicit version is matched, not raised", func(t *testing.T) {
		tools, _, err := convertBifrostToolsToAnthropic(caps, []schemas.ResponsesTool{
			{
				Type:                         schemas.ResponsesToolTypeCodeInterpreter,
				ResponsesToolCodeInterpreter: &schemas.ResponsesToolCodeInterpreter{Version: schemas.Ptr("code_execution_20250825")},
			},
			queryTool,
		}, schemas.Anthropic)
		if err != nil {
			t.Fatalf("convert failed: %v", err)
		}
		assertToolCallers(t, tools, "query_database", []string{"code_execution_20250825"})
		assertCodeExecutionVersion(t, tools, "code_execution_20250825")
	})

	t.Run("no code execution tool falls back to the auto-injected version", func(t *testing.T) {
		tools, _, err := convertBifrostToolsToAnthropic(caps, []schemas.ResponsesTool{queryTool}, schemas.Anthropic)
		if err != nil {
			t.Fatalf("convert failed: %v", err)
		}
		assertToolCallers(t, tools, "query_database", []string{"code_execution_20260120"})
	})

	// Legacy 20250522 has no allowed_callers value at all. Dropping the caller would
	// hand the model a tool the request said was sandbox-only, so this fails instead.
	t.Run("legacy 20250522 is rejected rather than silently widened", func(t *testing.T) {
		_, _, err := convertBifrostToolsToAnthropic(caps, []schemas.ResponsesTool{
			{
				Type:                         schemas.ResponsesToolTypeCodeInterpreter,
				ResponsesToolCodeInterpreter: &schemas.ResponsesToolCodeInterpreter{Version: schemas.Ptr("code_execution_20250522")},
			},
			queryTool,
		}, schemas.Anthropic)
		if err == nil {
			t.Fatal("expected a conversion error for a programmatic caller on code_execution_20250522")
		}
		if !strings.Contains(err.Error(), "code_execution_20250522") {
			t.Fatalf("error must name the offending version: %v", err)
		}
	})

	// Beside an auto-injecting web search version the interpreter is never sent (Anthropic
	// injects its own code execution), so its legacy version must not block the request.
	legacyInterpreter := func(callers ...string) schemas.ResponsesTool {
		return schemas.ResponsesTool{
			Type:                         schemas.ResponsesToolTypeCodeInterpreter,
			AllowedCallers:               callers,
			ResponsesToolCodeInterpreter: &schemas.ResponsesToolCodeInterpreter{Version: schemas.Ptr("code_execution_20250522")},
		}
	}
	webSearch := schemas.ResponsesTool{
		Type:                   schemas.ResponsesToolTypeWebSearch,
		ResponsesToolWebSearch: &schemas.ResponsesToolWebSearch{Version: schemas.Ptr(string(AnthropicToolTypeWebSearch20260209))},
	}

	t.Run("a dropped legacy interpreter with a programmatic caller does not block the request", func(t *testing.T) {
		tools, _, err := convertBifrostToolsToAnthropic(caps, []schemas.ResponsesTool{webSearch, legacyInterpreter("programmatic")}, schemas.Anthropic)
		if err != nil {
			t.Fatalf("convert failed: %v", err)
		}
		if len(tools) != 1 || tools[0].Type == nil || !strings.HasPrefix(string(*tools[0].Type), "web_search") {
			t.Fatalf("want only the web_search tool, got %+v", tools)
		}
	})

	t.Run("a dropped legacy interpreter does not decide another tool's caller", func(t *testing.T) {
		tools, _, err := convertBifrostToolsToAnthropic(caps, []schemas.ResponsesTool{webSearch, legacyInterpreter(), queryTool}, schemas.Anthropic)
		if err != nil {
			t.Fatalf("convert failed: %v", err)
		}
		assertToolCallers(t, tools, "query_database", []string{"code_execution_20260120"})
	})

	t.Run("a request without programmatic callers is untouched", func(t *testing.T) {
		tools, _, err := convertBifrostToolsToAnthropic(caps, []schemas.ResponsesTool{
			{Type: schemas.ResponsesToolTypeCodeInterpreter, ResponsesToolCodeInterpreter: &schemas.ResponsesToolCodeInterpreter{}},
			{
				Type:                  schemas.ResponsesToolTypeFunction,
				Name:                  schemas.Ptr("query_database"),
				AllowedCallers:        []string{"direct"},
				ResponsesToolFunction: &schemas.ResponsesToolFunction{},
			},
		}, schemas.Anthropic)
		if err != nil {
			t.Fatalf("convert failed: %v", err)
		}
		assertToolCallers(t, tools, "query_database", []string{"direct"})
		// The default version stands when nothing asks for programmatic tool calling.
		assertCodeExecutionVersion(t, tools, "code_execution_20250825")
	})
}

func assertToolCallers(t *testing.T, tools []AnthropicTool, name string, want []string) {
	t.Helper()
	for _, tool := range tools {
		if tool.Name != name {
			continue
		}
		if len(tool.AllowedCallers) != len(want) {
			t.Fatalf("%s allowed_callers = %v, want %v", name, tool.AllowedCallers, want)
		}
		for i := range want {
			if tool.AllowedCallers[i] != want[i] {
				t.Fatalf("%s allowed_callers = %v, want %v", name, tool.AllowedCallers, want)
			}
		}
		return
	}
	t.Fatalf("tool %s missing from %+v", name, tools)
}

func assertCodeExecutionVersion(t *testing.T, tools []AnthropicTool, want string) {
	t.Helper()
	for _, tool := range tools {
		if tool.Name != string(AnthropicToolNameCodeExecution) {
			continue
		}
		if tool.Type == nil || string(*tool.Type) != want {
			t.Fatalf("code_execution type = %v, want %s", tool.Type, want)
		}
		return
	}
	t.Fatalf("code_execution tool missing from %+v", tools)
}

// TestConvertBifrostMessages_ApplyPatchCallKeepsOperation verifies that an
// apply_patch_call replayed to Anthropic keeps its file operation.
func TestConvertBifrostMessages_ApplyPatchCallKeepsOperation(t *testing.T) {
	tests := []struct {
		name      string
		operation schemas.ResponsesApplyPatchOperation
		want      []string
		notWant   []string
	}{
		{
			name:      "create_file",
			operation: schemas.ResponsesApplyPatchOperation{Type: "create_file", Path: "hello.txt", Diff: schemas.Ptr("+hello\n")},
			want:      []string{`"type":"create_file"`, `"path":"hello.txt"`, "+hello"},
		},
		{
			name:      "update_file",
			operation: schemas.ResponsesApplyPatchOperation{Type: "update_file", Path: "main.go", Diff: schemas.Ptr("-old\n+new\n")},
			want:      []string{`"type":"update_file"`, `"path":"main.go"`, "-old", "+new"},
		},
		{
			name:      "delete_file carries no diff",
			operation: schemas.ResponsesApplyPatchOperation{Type: "delete_file", Path: "gone.txt"},
			want:      []string{`"type":"delete_file"`, `"path":"gone.txt"`},
			notWant:   []string{"diff"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
			defer cancel()
			caps := schemas.ResolveModelCaps(schemas.Anthropic, "claude-sonnet-4-5-20250929")

			operation := tt.operation
			applyPatchCall := schemas.ResponsesMessage{
				Type: schemas.Ptr(schemas.ResponsesMessageTypeApplyPatchCall),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID:                  schemas.Ptr("apply_patch_call_1"),
					ResponsesApplyPatchCall: &schemas.ResponsesApplyPatchCall{Operation: &operation},
				},
			}

			msgs, _ := ConvertBifrostMessagesToAnthropicMessages(ctx, []schemas.ResponsesMessage{applyPatchCall}, true, caps)
			if len(msgs) != 1 || len(msgs[0].Content.ContentBlocks) != 1 || msgs[0].Content.ContentBlocks[0].Text == nil {
				t.Fatalf("expected a single text block, got %+v", msgs)
			}

			text := *msgs[0].Content.ContentBlocks[0].Text
			if !strings.Contains(text, "apply_patch_call") {
				t.Errorf("apply_patch call text missing the item type, got:\n%s", text)
			}
			for _, want := range tt.want {
				if !strings.Contains(text, want) {
					t.Errorf("apply_patch call text missing %q, got:\n%s", want, text)
				}
			}
			for _, notWant := range tt.notWant {
				if strings.Contains(text, notWant) {
					t.Errorf("apply_patch call text unexpectedly contains %q, got:\n%s", notWant, text)
				}
			}
		})
	}
}

// TestConvertBifrostMessages_UnsupportedToolCallTurnOrder verifies that an unsupported
// tool call replayed as text keeps the reasoning before it and follows earlier tool calls.
func TestConvertBifrostMessages_UnsupportedToolCallTurnOrder(t *testing.T) {
	applyPatchCall := schemas.ResponsesMessage{
		Type: schemas.Ptr(schemas.ResponsesMessageTypeApplyPatchCall),
		ResponsesToolMessage: &schemas.ResponsesToolMessage{
			CallID: schemas.Ptr("call_patch"),
			ResponsesApplyPatchCall: &schemas.ResponsesApplyPatchCall{
				Operation: &schemas.ResponsesApplyPatchOperation{Type: "update_file", Path: "main.go", Diff: schemas.Ptr("-a\n+b\n")},
			},
		},
	}
	user := schemas.ResponsesMessage{
		Type:    schemas.Ptr(schemas.ResponsesMessageTypeMessage),
		Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
		Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("fix the bug")},
	}
	convert := func(t *testing.T, input []schemas.ResponsesMessage) []AnthropicMessage {
		ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
		defer cancel()
		msgs, _ := ConvertBifrostMessagesToAnthropicMessages(ctx, input, true, schemas.ResolveModelCaps(schemas.Anthropic, "claude-sonnet-4-5-20250929"))
		return msgs
	}

	t.Run("reasoning leads the call turn", func(t *testing.T) {
		reasoning := schemas.ResponsesMessage{
			Type: schemas.Ptr(schemas.ResponsesMessageTypeReasoning),
			ResponsesReasoning: &schemas.ResponsesReasoning{
				Summary: []schemas.ResponsesReasoningSummary{{Type: schemas.ResponsesReasoningContentBlockTypeSummaryText, Text: "patch main.go"}},
			},
		}
		msgs := convert(t, []schemas.ResponsesMessage{user, reasoning, applyPatchCall})
		if len(msgs) != 2 {
			t.Fatalf("expected user + assistant, got %+v", msgs)
		}
		blocks := msgs[1].Content.ContentBlocks
		if len(blocks) != 2 || blocks[0].Type != AnthropicContentBlockTypeThinking || blocks[1].Type != AnthropicContentBlockTypeText {
			t.Fatalf("expected [thinking, text] on the call turn, got %+v", blocks)
		}
	})

	t.Run("call follows a pending tool_use", func(t *testing.T) {
		functionCall := schemas.ResponsesMessage{
			Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{
				CallID:    schemas.Ptr("call_read"),
				Name:      schemas.Ptr("read"),
				Arguments: schemas.Ptr("{}"),
			},
		}
		msgs := convert(t, []schemas.ResponsesMessage{user, functionCall, applyPatchCall})
		if len(msgs) != 3 {
			t.Fatalf("expected user + tool_use + call text, got %+v", msgs)
		}
		if b := msgs[1].Content.ContentBlocks; len(b) != 1 || b[0].Type != AnthropicContentBlockTypeToolUse {
			t.Fatalf("expected the tool_use turn first, got %+v", b)
		}
		if b := msgs[2].Content.ContentBlocks; len(b) != 1 || b[0].Text == nil || !strings.Contains(*b[0].Text, "apply_patch_call") {
			t.Fatalf("expected the apply_patch text after the tool_use, got %+v", b)
		}
	})

	// Anthropic rejects a user turn whose tool_result is not first, so a held
	// function result must be written before a text-rendered tool output.
	for _, outputType := range []schemas.ResponsesMessageType{
		schemas.ResponsesMessageTypeShellCallOutput,
		schemas.ResponsesMessageTypeApplyPatchCallOutput,
		schemas.ResponsesMessageTypeLocalShellCallOutput,
		schemas.ResponsesMessageTypeCustomToolCallOutput,
	} {
		t.Run("pending tool_result precedes "+string(outputType), func(t *testing.T) {
			functionCall := schemas.ResponsesMessage{
				Type:                 schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{CallID: schemas.Ptr("call_fn"), Name: schemas.Ptr("get_time"), Arguments: schemas.Ptr("{}")},
			}
			functionOutput := schemas.ResponsesMessage{
				Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{CallID: schemas.Ptr("call_fn"),
					Output: &schemas.ResponsesToolMessageOutputStruct{ResponsesToolCallOutputStr: schemas.Ptr("12:00")}},
			}
			toolOutput := schemas.ResponsesMessage{
				Type: schemas.Ptr(outputType),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{CallID: schemas.Ptr("call_patch"),
					Output: &schemas.ResponsesToolMessageOutputStruct{ResponsesToolCallOutputStr: schemas.Ptr("done")}},
			}
			// Either output order must replay the same way.
			for name, outputs := range map[string][]schemas.ResponsesMessage{
				"function output first": {functionOutput, toolOutput},
				"tool output first":     {toolOutput, functionOutput},
			} {
				t.Run(name, func(t *testing.T) {
					msgs := convert(t, append([]schemas.ResponsesMessage{user, functionCall, applyPatchCall}, outputs...))
					if len(msgs) != 5 {
						t.Fatalf("expected user, tool_use, call text, tool_result, output text; got %+v", msgs)
					}
					if b := msgs[3].Content.ContentBlocks; len(b) != 1 || b[0].Type != AnthropicContentBlockTypeToolResult {
						t.Fatalf("expected the tool_result before the tool output text, got %+v", msgs[3])
					}
					if b := msgs[4].Content.ContentBlocks; msgs[4].Role != AnthropicMessageRoleUser || len(b) != 1 || b[0].Type != AnthropicContentBlockTypeText {
						t.Fatalf("expected the tool output text as the last user turn, got %+v", msgs[4])
					}
				})
			}
		})
	}
}

// A failed apply_patch whose output text is absent must still replay as a message.
// Dropping it leaves the turn looking like the patch was never attempted, so the model
// retries or assumes success.
func TestConvertBifrostToolOutputFailureWithoutOutputText(t *testing.T) {
	tests := []struct {
		name string
		msg  schemas.ResponsesMessage
		want string
	}{
		{
			name: "failed status with error string",
			msg: schemas.ResponsesMessage{
				Type:   schemas.Ptr(schemas.ResponsesMessageTypeApplyPatchCallOutput),
				Status: schemas.Ptr("failed"),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID: schemas.Ptr("ap_1"),
					Error: &schemas.ResponsesToolMessageError{
						ResponsesToolMessageErrorStr: schemas.Ptr("context lines did not match"),
					},
				},
			},
			want: "[tool call failed: context lines did not match]",
		},
		{
			name: "failed status with structured error message",
			msg: schemas.ResponsesMessage{
				Type:   schemas.Ptr(schemas.ResponsesMessageTypeApplyPatchCallOutput),
				Status: schemas.Ptr("failed"),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID: schemas.Ptr("ap_2"),
					Error: &schemas.ResponsesToolMessageError{
						ResponsesToolMessageErrorStruct: &schemas.ResponsesToolMessageErrorStruct{
							Type:    "invalid_patch",
							Message: schemas.Ptr("file not found"),
						},
					},
				},
			},
			want: "[tool call failed: file not found]",
		},
		{
			name: "structured error falls back to its type",
			msg: schemas.ResponsesMessage{
				Type:   schemas.Ptr(schemas.ResponsesMessageTypeApplyPatchCallOutput),
				Status: schemas.Ptr("failed"),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID: schemas.Ptr("ap_3"),
					Error: &schemas.ResponsesToolMessageError{
						ResponsesToolMessageErrorStruct: &schemas.ResponsesToolMessageErrorStruct{Type: "invalid_patch"},
					},
				},
			},
			want: "[tool call failed: invalid_patch]",
		},
		{
			name: "failed status with no error detail",
			msg: schemas.ResponsesMessage{
				Type:                 schemas.Ptr(schemas.ResponsesMessageTypeApplyPatchCallOutput),
				Status:               schemas.Ptr("failed"),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{CallID: schemas.Ptr("ap_4")},
			},
			want: "[tool call failed]",
		},
		{
			name: "error without a failed status",
			msg: schemas.ResponsesMessage{
				Type: schemas.Ptr(schemas.ResponsesMessageTypeApplyPatchCallOutput),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID: schemas.Ptr("ap_5"),
					Error: &schemas.ResponsesToolMessageError{
						ResponsesToolMessageErrorStr: schemas.Ptr("patch rejected"),
					},
				},
			},
			want: "[tool call error: patch rejected]",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := convertBifrostToolOutputToAnthropicMessage(&tc.msg)
			if got == nil {
				t.Fatalf("message dropped; want replay text %q", tc.want)
			}
			if len(got.Content.ContentBlocks) != 1 || got.Content.ContentBlocks[0].Text == nil {
				t.Fatalf("content = %+v, want one text block", got.Content)
			}
			if text := *got.Content.ContentBlocks[0].Text; text != tc.want {
				t.Fatalf("text = %q, want %q", text, tc.want)
			}
			if got.Role != AnthropicMessageRoleUser {
				t.Fatalf("role = %q, want user", got.Role)
			}
		})
	}
}

// computerCallHistoryRequest builds an OpenAI-shaped history with one computer_call and its screenshot output.
func computerCallHistoryRequest(t *testing.T, computerCall string) *AnthropicMessageRequest {
	t.Helper()
	body := `{"provider":"anthropic","model":"claude-sonnet-4-6","input":[
		{"type":"message","role":"user","content":"click then type"},
		` + computerCall + `,
		{"type":"computer_call_output","call_id":"call_1","output":{"type":"computer_screenshot","image_url":"data:image/png;base64,iVBORw0KGgo="}}],
		"params":{"tools":[{"type":"computer_use_preview","display_width":1280,"display_height":800,"environment":"browser"}]}}`
	var req schemas.BifrostResponsesRequest
	if err := sonic.Unmarshal([]byte(body), &req); err != nil {
		t.Fatalf("unmarshal request: %v", err)
	}
	out, err := ToAnthropicResponsesRequest(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), &req)
	if err != nil {
		t.Fatalf("convert failed: %v", err)
	}
	if len(out.Messages) != 3 {
		t.Fatalf("expected user, assistant, user messages, got %d", len(out.Messages))
	}
	return out
}

// A batched computer_call becomes one tool_use per action, and the single
// screenshot output gains a filler result for each earlier action.
func TestToAnthropicResponsesRequest_ComputerCallActionsSplit(t *testing.T) {
	out := computerCallHistoryRequest(t, `{"type":"computer_call","id":"cu_1","call_id":"call_1","status":"completed",
		"actions":[{"type":"click","button":"left","x":100,"y":200},{"type":"type","text":"hi"}]}`)

	calls := out.Messages[1].Content.ContentBlocks
	if len(calls) != 2 {
		t.Fatalf("expected 2 tool_use blocks, got %d", len(calls))
	}
	wantCalls := []struct{ id, input string }{
		{"call_1_0", `{"action":"left_click","coordinate":[100,200]}`},
		{"call_1", `{"action":"type","text":"hi"}`},
	}
	for i, want := range wantCalls {
		if calls[i].ID == nil || *calls[i].ID != want.id {
			t.Fatalf("tool_use %d: expected id %q, got %v", i, want.id, calls[i].ID)
		}
		if string(calls[i].Input) != want.input {
			t.Fatalf("tool_use %d: expected input %s, got %s", i, want.input, calls[i].Input)
		}
	}

	results := out.Messages[2].Content.ContentBlocks
	if len(results) != 2 {
		t.Fatalf("expected 2 tool_result blocks, got %d", len(results))
	}
	if *results[0].ToolUseID != "call_1_0" || results[0].Content == nil || results[0].Content.ContentStr == nil {
		t.Fatalf("expected a text filler result for call_1_0, got %+v", results[0])
	}
	if *results[1].ToolUseID != "call_1" || results[1].Content == nil || len(results[1].Content.ContentBlocks) != 1 ||
		results[1].Content.ContentBlocks[0].Type != AnthropicContentBlockTypeImage {
		t.Fatalf("expected the screenshot on call_1, got %+v", results[1])
	}
}

// A computer_call with the single action field keeps one tool_use under the call id.
func TestToAnthropicResponsesRequest_ComputerCallSingleAction(t *testing.T) {
	out := computerCallHistoryRequest(t, `{"type":"computer_call","id":"cu_1","call_id":"call_1","status":"completed",
		"action":{"type":"click","button":"left","x":100,"y":200}}`)

	calls := out.Messages[1].Content.ContentBlocks
	if len(calls) != 1 || calls[0].ID == nil || *calls[0].ID != "call_1" {
		t.Fatalf("expected one tool_use with id call_1, got %+v", calls)
	}
	if string(calls[0].Input) != `{"action":"left_click","coordinate":[100,200]}` {
		t.Fatalf("unexpected input %s", calls[0].Input)
	}
	results := out.Messages[2].Content.ContentBlocks
	if len(results) != 1 || *results[0].ToolUseID != "call_1" {
		t.Fatalf("expected one tool_result for call_1, got %+v", results)
	}
}

// assertComputerCallActions checks a computer_call carries its action in both action and actions.
func assertComputerCallActions(t *testing.T, item schemas.ResponsesMessage) {
	t.Helper()
	if item.Type == nil || *item.Type != schemas.ResponsesMessageTypeComputerCall {
		t.Fatalf("expected computer_call, got %v", item.Type)
	}
	data, err := sonic.Marshal(item)
	if err != nil {
		t.Fatalf("marshal failed: %v", err)
	}
	for _, want := range []string{
		`"action":{"type":"click","x":100,"y":200,"button":"left"}`,
		`"actions":[{"type":"click","x":100,"y":200,"button":"left"}]`,
	} {
		if !strings.Contains(string(data), want) {
			t.Fatalf("expected %s in %s", want, data)
		}
	}
}

// A Claude computer tool_use reaches the client with both action and actions.
func TestToBifrostResponsesResponse_ComputerCallActions(t *testing.T) {
	var resp AnthropicMessageResponse
	if err := sonic.Unmarshal([]byte(`{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-4-6","stop_reason":"tool_use",
		"content":[{"type":"tool_use","id":"toolu_1","name":"computer","input":{"action":"left_click","coordinate":[100,200]}}],
		"usage":{"input_tokens":1,"output_tokens":1}}`), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	out := resp.ToBifrostResponsesResponse(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline))
	if len(out.Output) != 1 {
		t.Fatalf("expected one output item, got %d", len(out.Output))
	}
	assertComputerCallActions(t, out.Output[0])
}

// The streaming computer_call output_item.done carries both action and actions.
func TestToBifrostResponsesStream_ComputerCallActions(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
	state := AcquireAnthropicResponsesStreamState()
	defer ReleaseAnthropicResponsesStreamState(state)

	var done *schemas.ResponsesMessage
	for seq, raw := range []string{
		`{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[],"usage":{"input_tokens":1,"output_tokens":1}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"computer","input":{}}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"action\":\"left_click\","}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"\"coordinate\":[100,200]}"}}`,
		`{"type":"content_block_stop","index":0}`,
	} {
		var chunk AnthropicStreamEvent
		if err := sonic.Unmarshal([]byte(raw), &chunk); err != nil {
			t.Fatalf("unmarshal event: %v", err)
		}
		responses, bErr, _ := chunk.ToBifrostResponsesStream(ctx, seq, state)
		if bErr != nil {
			t.Fatalf("ToBifrostResponsesStream error: %v", bErr)
		}
		for _, r := range responses {
			if r.Type == schemas.ResponsesStreamResponseTypeOutputItemDone && r.Item != nil {
				done = r.Item
			}
		}
	}
	if done == nil {
		t.Fatal("expected an output_item.done for the computer_call")
	}
	assertComputerCallActions(t, *done)
}

// OpenAI rejects a replayed computer_call whose id does not begin with "cu", so the
// item minted for an assistant computer tool_use must not reuse the function call prefix.
func TestAnthropicComputerToolUseReplaysWithComputerCallID(t *testing.T) {
	msgs := []AnthropicMessage{
		{Role: AnthropicMessageRoleUser, Content: AnthropicContent{ContentStr: schemas.Ptr("Take a screenshot.")}},
		{Role: AnthropicMessageRoleAssistant, Content: AnthropicContent{ContentBlocks: []AnthropicContentBlock{{
			Type: AnthropicContentBlockTypeToolUse, ID: schemas.Ptr("call_turn2"), Name: schemas.Ptr("computer"), Input: json.RawMessage(`{"action":"screenshot"}`),
		}}}},
	}
	for _, grouped := range []bool{true, false} {
		ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
		var call *schemas.ResponsesMessage
		out := convertAnthropicMessagesToBifrostMessages(ctx, msgs, nil, false, grouped, false)
		cancel()
		for i := range out {
			if out[i].Type != nil && *out[i].Type == schemas.ResponsesMessageTypeComputerCall {
				call = &out[i]
			}
		}
		if call == nil || call.ID == nil || !strings.HasPrefix(*call.ID, "cu_") {
			t.Fatalf("grouped=%v: want a computer_call with a cu_ id, got %+v", grouped, call)
		}
	}
}

// A computer_call's actions only arrive on output_item.done, often as actions with no
// action (OpenAI), so each action must stream as a complete tool_use block, matching the
// non-streaming conversion.
func TestToAnthropicResponsesStream_ComputerCallActions(t *testing.T) {
	type block struct {
		index int
		id    string
		input string
	}
	collect := func(t *testing.T, ctx *schemas.BifrostContext, events []*schemas.BifrostResponsesStreamResponse) []block {
		var blocks []block
		open := map[int]*block{}
		for _, ev := range events {
			for _, out := range ToAnthropicResponsesStreamResponse(ctx, ev) {
				switch out.Type {
				case AnthropicStreamEventTypeContentBlockStart:
					if out.ContentBlock == nil || out.ContentBlock.Type != AnthropicContentBlockTypeToolUse {
						continue
					}
					b := &block{index: *out.Index}
					if out.ContentBlock.ID != nil {
						b.id = *out.ContentBlock.ID
					}
					open[*out.Index] = b
				case AnthropicStreamEventTypeContentBlockDelta:
					if b := open[*out.Index]; b != nil && out.Delta != nil && out.Delta.PartialJSON != nil {
						b.input += *out.Delta.PartialJSON
					}
				case AnthropicStreamEventTypeContentBlockStop:
					if b := open[*out.Index]; b != nil {
						blocks = append(blocks, *b)
						delete(open, *out.Index)
					}
				}
			}
		}
		if len(open) != 0 {
			t.Fatalf("tool_use blocks left open: %+v", open)
		}
		return blocks
	}
	computerCall := func(status string, actions ...schemas.ResponsesComputerToolCallAction) *schemas.ResponsesMessage {
		return &schemas.ResponsesMessage{
			ID:     schemas.Ptr("cu_1"),
			Type:   schemas.Ptr(schemas.ResponsesMessageTypeComputerCall),
			Status: schemas.Ptr(status),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{
				CallID:                    schemas.Ptr("call_1"),
				ResponsesComputerToolCall: &schemas.ResponsesComputerToolCall{Actions: actions},
			},
		}
	}
	stream := func(prefix []*schemas.BifrostResponsesStreamResponse, done *schemas.ResponsesMessage) []*schemas.BifrostResponsesStreamResponse {
		oi := len(prefix)
		return append(prefix,
			&schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeOutputItemAdded, OutputIndex: schemas.Ptr(oi), Item: computerCall("in_progress")},
			&schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeOutputItemDone, OutputIndex: schemas.Ptr(oi), Item: done},
		)
	}
	actionOf := func(t *testing.T, input string) string {
		var m map[string]any
		if err := sonic.Unmarshal([]byte(input), &m); err != nil {
			t.Fatalf("tool_use input %q is not JSON: %v", input, err)
		}
		a, _ := m["action"].(string)
		return a
	}
	newCtx := func() *schemas.BifrostContext { return schemas.NewBifrostContext(context.Background(), time.Time{}) }

	t.Run("single action sent only as actions", func(t *testing.T) {
		blocks := collect(t, newCtx(), stream(nil, computerCall("completed", schemas.ResponsesComputerToolCallAction{Type: "screenshot"})))
		if len(blocks) != 1 || blocks[0].id != "call_1" || actionOf(t, blocks[0].input) != "screenshot" {
			t.Fatalf("want one screenshot tool_use with the call id, got %+v", blocks)
		}
	})

	t.Run("batched actions become one block each", func(t *testing.T) {
		blocks := collect(t, newCtx(), stream(nil, computerCall("completed",
			schemas.ResponsesComputerToolCallAction{Type: "click", X: schemas.Ptr(100), Y: schemas.Ptr(200), Button: schemas.Ptr("left")},
			schemas.ResponsesComputerToolCallAction{Type: "type", Text: schemas.Ptr("hello")},
		)))
		if len(blocks) != 2 {
			t.Fatalf("want two tool_use blocks, got %+v", blocks)
		}
		if blocks[0].id != "call_1_0" || blocks[1].id != "call_1" {
			t.Fatalf("ids = %q, %q; want call_1_0, call_1 (the last keeps the call id)", blocks[0].id, blocks[1].id)
		}
		if actionOf(t, blocks[0].input) != "left_click" || actionOf(t, blocks[1].input) != "type" {
			t.Fatalf("inputs = %s, %s", blocks[0].input, blocks[1].input)
		}
		if blocks[1].index != blocks[0].index+1 {
			t.Fatalf("indices = %d, %d; want consecutive", blocks[0].index, blocks[1].index)
		}
	})

	t.Run("a preceding text block keeps its index", func(t *testing.T) {
		ctx := newCtx()
		text := []*schemas.BifrostResponsesStreamResponse{
			{Type: schemas.ResponsesStreamResponseTypeOutputItemAdded, OutputIndex: schemas.Ptr(0), Item: &schemas.ResponsesMessage{
				ID: schemas.Ptr("msg_1"), Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage), Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant)}},
			{Type: schemas.ResponsesStreamResponseTypeOutputItemDone, OutputIndex: schemas.Ptr(0), Item: &schemas.ResponsesMessage{
				ID: schemas.Ptr("msg_1"), Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage), Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant)}},
		}
		blocks := collect(t, ctx, stream(text, computerCall("completed", schemas.ResponsesComputerToolCallAction{Type: "screenshot"})))
		if len(blocks) != 1 || blocks[0].index != 1 {
			t.Fatalf("want the tool_use at index 1 after the text block, got %+v", blocks)
		}
	})

	t.Run("Claude computer stream round-trips", func(t *testing.T) {
		ctx := newCtx()
		state := AcquireAnthropicResponsesStreamState()
		defer ReleaseAnthropicResponsesStreamState(state)
		var neutral []*schemas.BifrostResponsesStreamResponse
		for seq, raw := range []string{
			`{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[],"usage":{"input_tokens":1,"output_tokens":1}}}`,
			`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"computer","input":{}}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"action\":\"left_click\",\"coordinate\":[100,200]}"}}`,
			`{"type":"content_block_stop","index":0}`,
		} {
			var chunk AnthropicStreamEvent
			if err := sonic.Unmarshal([]byte(raw), &chunk); err != nil {
				t.Fatalf("unmarshal event: %v", err)
			}
			responses, bErr, _ := chunk.ToBifrostResponsesStream(ctx, seq, state)
			if bErr != nil {
				t.Fatalf("ToBifrostResponsesStream error: %v", bErr)
			}
			neutral = append(neutral, responses...)
		}
		blocks := collect(t, ctx, neutral)
		if len(blocks) != 1 || blocks[0].id != "toolu_1" || actionOf(t, blocks[0].input) != "left_click" {
			t.Fatalf("want the left_click tool_use back unchanged, got %+v", blocks)
		}
	})
}

// The fallback must not disturb the existing paths: real output text still wins, and an
// output carrying neither text nor a failure is still dropped rather than replayed as
// an empty user turn.
func TestConvertBifrostToolOutputFallbackPreservesExistingBehavior(t *testing.T) {
	t.Run("output text wins over the failure fallback", func(t *testing.T) {
		msg := schemas.ResponsesMessage{
			Type:   schemas.Ptr(schemas.ResponsesMessageTypeApplyPatchCallOutput),
			Status: schemas.Ptr("failed"),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{
				CallID: schemas.Ptr("ap_6"),
				Output: &schemas.ResponsesToolMessageOutputStruct{
					ResponsesToolCallOutputStr: schemas.Ptr("failed to apply patch to greet.txt"),
				},
				Error: &schemas.ResponsesToolMessageError{
					ResponsesToolMessageErrorStr: schemas.Ptr("should not be used"),
				},
			},
		}
		got := convertBifrostToolOutputToAnthropicMessage(&msg)
		if got == nil {
			t.Fatal("message dropped")
		}
		if text := *got.Content.ContentBlocks[0].Text; text != "failed to apply patch to greet.txt" {
			t.Fatalf("text = %q, want the original output text", text)
		}
	})

	t.Run("no text and no failure is still dropped", func(t *testing.T) {
		msg := schemas.ResponsesMessage{
			Type:                 schemas.Ptr(schemas.ResponsesMessageTypeApplyPatchCallOutput),
			Status:               schemas.Ptr("completed"),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{CallID: schemas.Ptr("ap_7")},
		}
		if got := convertBifrostToolOutputToAnthropicMessage(&msg); got != nil {
			t.Fatalf("message = %+v, want nil", got)
		}
	})
}

// TestConvertBifrostToolsToAnthropic_ServerToolCacheControl pins that a
// cache_control breakpoint on a server tool reaches Anthropic for every branch
// of convertBifrostToolToAnthropic, not only the generic function path.
func TestConvertBifrostToolsToAnthropic_ServerToolCacheControl(t *testing.T) {
	const cc = `"cache_control":{"type":"ephemeral"}`
	for _, tc := range []struct {
		name  string
		model string
		raw   string
	}{
		{"function", "claude-sonnet-4-6", `{"type":"function","name":"get_weather",` + cc + `}`},
		{"computer dated", "claude-sonnet-4-6", `{"type":"computer_use_preview","display_width":1280,"display_height":800,"environment":"browser",` + cc + `}`},
		{"computer toolset", "claude-opus-5-5", `{"type":"computer_use_preview","display_width":1280,"display_height":800,"environment":"browser",` + cc + `}`},
		{"code interpreter", "claude-sonnet-4-6", `{"type":"code_interpreter",` + cc + `}`},
		{"web search", "claude-sonnet-4-6", `{"type":"web_search",` + cc + `}`},
		{"web fetch", "claude-sonnet-4-6", `{"type":"web_fetch",` + cc + `}`},
		{"memory", "claude-sonnet-4-6", `{"type":"memory_20250818","name":"memory",` + cc + `}`},
		{"tool search", "claude-sonnet-4-6", `{"type":"tool_search_tool_regex_20251119","name":"tool_search_tool_regex",` + cc + `}`},
		{"local shell", "claude-sonnet-4-6", `{"type":"local_shell",` + cc + `}`},
		{"text editor", "claude-sonnet-4-6", `{"type":"text_editor_20250728","name":"str_replace_based_edit_tool",` + cc + `}`},
		{"advisor", "claude-sonnet-4-6", `{"type":"advisor_20260301","name":"advisor","model":"claude-opus-4-8",` + cc + `}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			caps := schemas.ResolveModelCaps(schemas.Anthropic, tc.model)
			tools, _, err := convertBifrostToolsToAnthropic(caps, []schemas.ResponsesTool{responsesToolFromJSON(t, tc.raw)}, schemas.Anthropic)
			if err != nil {
				t.Fatalf("convert failed: %v", err)
			}
			if len(tools) != 1 {
				t.Fatalf("expected one tool, got %d", len(tools))
			}
			data, err := sonic.Marshal(tools[0])
			if err != nil {
				t.Fatalf("marshal failed: %v", err)
			}
			if !strings.Contains(string(data), cc) {
				t.Fatalf("cache_control dropped: %s", data)
			}
		})
	}
}

// TestAnthropicToolsRoundTrip_ServerToolCacheControl pins that a cache_control
// breakpoint on an inbound /v1/messages server tool survives the Anthropic ->
// Responses -> Anthropic round trip, not only on the function tool path.
// The outgoing tool must own its cache_control: stripping the scope for a cloud
// surface must not reach the caller's tool, or an Anthropic fallback built from the
// same request loses the scope it asked for.
func TestServerToolCacheControlStripLeavesSourceUnchanged(t *testing.T) {
	const model = "claude-sonnet-4-6"
	strippedForVertex := func(t *testing.T, tools []AnthropicTool) {
		t.Helper()
		req := &AnthropicMessageRequest{Model: model, Tools: tools}
		stripUnsupportedAnthropicFields(req, schemas.Vertex, model, false)
		if cc := req.Tools[0].CacheControl; cc != nil && cc.Scope != nil {
			t.Fatalf("precondition: Vertex strip kept the scope %q", *cc.Scope)
		}
	}

	t.Run("responses tool to anthropic", func(t *testing.T) {
		source := schemas.ResponsesTool{Type: schemas.ResponsesToolTypeWebSearch,
			CacheControl: &schemas.CacheControl{Type: schemas.CacheControlTypeEphemeral, Scope: schemas.Ptr("global")}}
		tools, _, err := convertBifrostToolsToAnthropic(schemas.ResolveModelCaps(schemas.Vertex, model), []schemas.ResponsesTool{source}, schemas.Vertex)
		if err != nil || len(tools) != 1 {
			t.Fatalf("convert: %v, %+v", err, tools)
		}
		strippedForVertex(t, tools)
		if source.CacheControl.Scope == nil || *source.CacheControl.Scope != "global" {
			t.Fatalf("the caller's tool lost its scope: %+v", source.CacheControl)
		}
	})

	t.Run("anthropic tool through responses and back", func(t *testing.T) {
		var req AnthropicMessageRequest
		raw := `{"model":"anthropic/` + model + `","max_tokens":64,"messages":[{"role":"user","content":"hi"}],` +
			`"tools":[{"type":"web_search_20250305","name":"web_search","cache_control":{"type":"ephemeral","scope":"global"}}]}`
		if err := sonic.Unmarshal([]byte(raw), &req); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		bifrostReq := req.ToBifrostResponsesRequest(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline))
		tools, _, err := convertBifrostToolsToAnthropic(schemas.ResolveModelCaps(schemas.Vertex, model), bifrostReq.Params.Tools, schemas.Vertex)
		if err != nil || len(tools) != 1 {
			t.Fatalf("convert: %v, %+v", err, tools)
		}
		strippedForVertex(t, tools)
		if cc := bifrostReq.Params.Tools[0].CacheControl; cc == nil || cc.Scope == nil || *cc.Scope != "global" {
			t.Fatalf("the neutral tool lost its scope: %+v", cc)
		}
		if cc := req.Tools[0].CacheControl; cc == nil || cc.Scope == nil || *cc.Scope != "global" {
			t.Fatalf("the client's tool lost its scope: %+v", cc)
		}
	})
}

func TestAnthropicToolsRoundTrip_ServerToolCacheControl(t *testing.T) {
	const cc = `"cache_control":{"type":"ephemeral"}`
	for _, tc := range []struct {
		name  string
		model string
		raw   string
	}{
		{"custom", "claude-sonnet-4-6", `{"name":"get_weather","input_schema":{"type":"object","properties":{}},` + cc + `}`},
		{"web search", "claude-sonnet-4-6", `{"type":"web_search_20250305","name":"web_search",` + cc + `}`},
		{"web fetch", "claude-sonnet-4-6", `{"type":"web_fetch_20250910","name":"web_fetch",` + cc + `}`},
		{"computer dated", "claude-sonnet-4-6", `{"type":"computer_20251124","name":"computer","display_width_px":1280,"display_height_px":800,` + cc + `}`},
		{"computer toolset", "claude-opus-5-5", `{"type":"computer_toolset_20260801",` + cc + `}`},
		{"code execution", "claude-sonnet-4-6", `{"type":"code_execution_20250825","name":"code_execution",` + cc + `}`},
		{"memory", "claude-sonnet-4-6", `{"type":"memory_20250818","name":"memory",` + cc + `}`},
		{"tool search", "claude-sonnet-4-6", `{"type":"tool_search_tool_regex_20251119","name":"tool_search_tool_regex",` + cc + `}`},
		{"bash", "claude-sonnet-4-6", `{"type":"bash_20250124","name":"bash",` + cc + `}`},
		{"text editor", "claude-sonnet-4-6", `{"type":"text_editor_20250728","name":"str_replace_based_edit_tool",` + cc + `}`},
		{"advisor", "claude-sonnet-4-6", `{"type":"advisor_20260301","name":"advisor","model":"claude-opus-4-8",` + cc + `}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := `{"model":"anthropic/` + tc.model + `","max_tokens":64,"messages":[{"role":"user","content":"hi"}],"tools":[` + tc.raw + `]}`
			var req AnthropicMessageRequest
			if err := sonic.Unmarshal([]byte(raw), &req); err != nil {
				t.Fatalf("unmarshal failed: %v", err)
			}
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			bifrostReq := req.ToBifrostResponsesRequest(ctx)
			if bifrostReq.Params == nil || len(bifrostReq.Params.Tools) != 1 {
				t.Fatalf("expected one responses tool, got %+v", bifrostReq.Params)
			}
			if bifrostReq.Params.Tools[0].CacheControl == nil {
				t.Fatalf("cache_control dropped on ingress: %+v", bifrostReq.Params.Tools[0])
			}
			out, err := ToAnthropicResponsesRequest(ctx, bifrostReq)
			if err != nil {
				t.Fatalf("convert failed: %v", err)
			}
			if len(out.Tools) != 1 {
				t.Fatalf("expected one anthropic tool, got %d", len(out.Tools))
			}
			data, err := sonic.Marshal(out.Tools[0])
			if err != nil {
				t.Fatalf("marshal failed: %v", err)
			}
			if !strings.Contains(string(data), cc) {
				t.Fatalf("cache_control dropped on egress: %s", data)
			}
		})
	}
}

// --- maximhq/bifrost#8207: tool_addition / tool_removal blocks and compaction tool_changes ---
//
// Mid-conversation tool changes (beta mid-conversation-tool-changes-2026-07-01, by-value
// definitions under inline-tools-2026-09-15) ride on role:"system" messages as
// tool_addition / tool_removal blocks whose `tool` field names or defines the tool.
// Pre-fix AnthropicContentBlock had no `tool` slot and the Responses converters had no
// case for either block type, so the block vanished on ingress: the request still
// reached Anthropic with a 200, but the model never saw the added tool. A compaction
// block's `tool_changes` (the net tool set of the summarized range) was lost the same way.
// https://platform.claude.com/docs/en/build-with-claude/mid-conversation-system-messages

// toolAdditionInlineDefinitionBody is the issue's reproduction: one tool in tools[], a
// second added by value through a tool_addition block on a trailing system message.
const toolAdditionInlineDefinitionBody = `{
  "model": "claude-sonnet-5-5",
  "max_tokens": 512,
  "tools": [
    {"name": "echo", "description": "Echo text back.",
     "input_schema": {"type": "object", "properties": {"text": {"type": "string"}}, "required": ["text"]}}
  ],
  "messages": [
    {"role": "user", "content": "What's the weather in Paris? Use the weather tool."},
    {"role": "system", "content": [
      {"type": "tool_addition", "tool": {"type": "tool_definition", "definition": {
        "name": "get_weather", "description": "Get the current weather for a city.",
        "input_schema": {"type": "object", "properties": {"city": {"type": "string"}}, "required": ["city"]}}}}
    ]}
  ]
}`

// toolRemovalReferenceBody withdraws a tools[] entry by reference and mixes the block with
// a text block, the documented "tool set updated" shape.
const toolRemovalReferenceBody = `{
  "model": "claude-sonnet-5-5",
  "max_tokens": 256,
  "tools": [
    {"name": "echo", "description": "Echo text back.",
     "input_schema": {"type": "object", "properties": {"text": {"type": "string"}}, "required": ["text"]}},
    {"name": "get_weather", "description": "Get the current weather for a city.",
     "input_schema": {"type": "object", "properties": {"city": {"type": "string"}}, "required": ["city"]}}
  ],
  "messages": [
    {"role": "user", "content": "What's the weather in Paris?"},
    {"role": "system", "content": [
      {"type": "tool_removal", "tool": {"type": "tool_reference", "name": "get_weather"}},
      {"type": "text", "text": "Weather lookups are disabled for phase 2."}
    ]}
  ]
}`

// compactionToolChangesBody replays a server-written compaction block whose tool_changes
// records a tool added inside the summarized range. The block must go back unchanged.
const compactionToolChangesBody = `{
  "model": "claude-sonnet-5-5",
  "max_tokens": 256,
  "tools": [
    {"name": "echo", "description": "Echo text back.",
     "input_schema": {"type": "object", "properties": {"text": {"type": "string"}}, "required": ["text"]}}
  ],
  "messages": [
    {"role": "assistant", "content": [
      {"type": "compaction",
       "content": "Summary: the user asked about the weather in Paris and a weather tool was added.",
       "tool_changes": [
         {"type": "tool_addition", "tool": {"type": "tool_definition", "definition": {
           "name": "get_weather", "description": "Get the current weather for a city.",
           "input_schema": {"type": "object", "properties": {"city": {"type": "string"}}, "required": ["city"]}}}}
       ]}
    ]},
    {"role": "user", "content": "And in Berlin?"}
  ]
}`

// wireContentBlocks returns msg.content as an array of objects, failing when the content
// is a string or missing: every case here sends block-array content.
func wireContentBlocks(t *testing.T, msg map[string]any, wire string) []map[string]any {
	t.Helper()
	raw, ok := msg["content"].([]any)
	if !ok {
		t.Fatalf("content = %v, want a block array: %s", msg["content"], wire)
	}
	blocks := make([]map[string]any, 0, len(raw))
	for i, b := range raw {
		obj, ok := b.(map[string]any)
		if !ok {
			t.Fatalf("content[%d] = %v, want an object: %s", i, b, wire)
		}
		blocks = append(blocks, obj)
	}
	return blocks
}

// wireToolTarget returns block.tool as an object, the discriminated `tool` field every
// tool_addition / tool_removal block (and compaction tool_changes entry) carries.
func wireToolTarget(t *testing.T, block map[string]any, wire string) map[string]any {
	t.Helper()
	tool, ok := block["tool"].(map[string]any)
	if !ok {
		t.Fatalf("block.tool = %v, want an object (the tool object was dropped): %s", block["tool"], wire)
	}
	return tool
}

// toolChangeIngress runs an Anthropic Messages body through ingress and resolves the
// provider the way core does before egress (Pi sends an unprefixed model).
func toolChangeIngress(t *testing.T, body string) (*schemas.BifrostContext, *schemas.BifrostResponsesRequest) {
	t.Helper()
	ctx := effortTestCtx(t)
	bifrostReq := decodeAnthropicMessagesBody(t, body).ToBifrostResponsesRequest(ctx)
	if bifrostReq == nil {
		t.Fatal("nil neutral request")
	}
	bifrostReq.Provider = schemas.Anthropic
	return ctx, bifrostReq
}

// TestAnthropicIngress_ToolAdditionBlockReachesNeutralRequest: the system message that
// carries only a tool_addition block must survive Anthropic -> Bifrost as a system input
// item whose block still holds the tool object, instead of being discarded as empty.
func TestAnthropicIngress_ToolAdditionBlockReachesNeutralRequest(t *testing.T) {
	t.Parallel()

	_, bifrostReq := toolChangeIngress(t, toolAdditionInlineDefinitionBody)
	input, wire := jsonArrayOfObjects(t, bifrostReq.Input)
	if len(input) != 2 {
		t.Fatalf("neutral input has %d items, want 2 (the tool_addition system message was dropped on ingress): %s", len(input), wire)
	}
	if input[1]["role"] != "system" {
		t.Errorf("input[1].role = %v, want system: %s", input[1]["role"], wire)
	}
	blocks := wireContentBlocks(t, input[1], wire)
	if len(blocks) != 1 || blocks[0]["type"] != "tool_addition" {
		t.Fatalf("input[1].content = %v, want exactly one tool_addition block: %s", blocks, wire)
	}
	tool := wireToolTarget(t, blocks[0], wire)
	if tool["type"] != "tool_definition" {
		t.Errorf("tool.type = %v, want tool_definition: %s", tool["type"], wire)
	}
	def, _ := tool["definition"].(map[string]any)
	if def == nil || def["name"] != "get_weather" {
		t.Errorf("tool.definition = %v, want the get_weather definition: %s", tool["definition"], wire)
	}
}

// TestAnthropicRoundTrip_ToolAdditionDefinitionForwarded is the direct regression for the
// report: the inline definition must leave the gateway on the system message, byte-level
// equivalent to what the client sent, and must NOT be hoisted into tools[] (that would
// re-send the tools array and defeat the cache-preserving purpose of the block).
func TestAnthropicRoundTrip_ToolAdditionDefinitionForwarded(t *testing.T) {
	t.Parallel()

	ctx, bifrostReq := toolChangeIngress(t, toolAdditionInlineDefinitionBody)
	out, err := ToAnthropicResponsesRequest(ctx, bifrostReq)
	if err != nil {
		t.Fatalf("ToAnthropicResponsesRequest: %v", err)
	}
	if len(out.Tools) != 1 || out.Tools[0].Name != "echo" {
		t.Errorf("tools[] = %+v, want exactly [echo] (the added tool must stay on the system message, not be hoisted into tools)", out.Tools)
	}
	msgs, wire := jsonArrayOfObjects(t, out.Messages)
	if len(msgs) != 2 {
		t.Fatalf("forwarded messages = %d, want 2 (the tool_addition system message was dropped, the model never sees get_weather): %s", len(msgs), wire)
	}
	if msgs[1]["role"] != "system" {
		t.Errorf("messages[1].role = %v, want system: %s", msgs[1]["role"], wire)
	}
	blocks := wireContentBlocks(t, msgs[1], wire)
	if len(blocks) != 1 || blocks[0]["type"] != "tool_addition" {
		t.Fatalf("messages[1].content = %v, want exactly one tool_addition block: %s", blocks, wire)
	}
	tool := wireToolTarget(t, blocks[0], wire)
	if tool["type"] != "tool_definition" {
		t.Errorf("tool.type = %v, want tool_definition: %s", tool["type"], wire)
	}
	def, _ := tool["definition"].(map[string]any)
	if def == nil {
		t.Fatalf("tool.definition missing: %s", wire)
	}
	if def["name"] != "get_weather" {
		t.Errorf("definition.name = %v, want get_weather: %s", def["name"], wire)
	}
	if def["description"] != "Get the current weather for a city." {
		t.Errorf("definition.description = %v, want the client's description: %s", def["description"], wire)
	}
	schema, _ := def["input_schema"].(map[string]any)
	props, _ := schema["properties"].(map[string]any)
	if props == nil || props["city"] == nil {
		t.Errorf("definition.input_schema = %v, want the object schema with a city property: %s", def["input_schema"], wire)
	}
}

// TestAnthropicRoundTrip_ToolRemovalReferenceKeepsOrder: a by-reference removal mixed with
// a text block keeps both blocks, in content order (Anthropic processes them in order).
func TestAnthropicRoundTrip_ToolRemovalReferenceKeepsOrder(t *testing.T) {
	t.Parallel()

	ctx, bifrostReq := toolChangeIngress(t, toolRemovalReferenceBody)
	out, err := ToAnthropicResponsesRequest(ctx, bifrostReq)
	if err != nil {
		t.Fatalf("ToAnthropicResponsesRequest: %v", err)
	}
	msgs, wire := jsonArrayOfObjects(t, out.Messages)
	if len(msgs) != 2 || msgs[1]["role"] != "system" {
		t.Fatalf("forwarded messages = %v, want [user, system]: %s", msgs, wire)
	}
	blocks := wireContentBlocks(t, msgs[1], wire)
	if len(blocks) != 2 {
		t.Fatalf("messages[1].content has %d blocks, want 2 (tool_removal was dropped, only the text survived): %s", len(blocks), wire)
	}
	if blocks[0]["type"] != "tool_removal" {
		t.Errorf("content[0].type = %v, want tool_removal (order must be preserved): %s", blocks[0]["type"], wire)
	}
	tool := wireToolTarget(t, blocks[0], wire)
	if tool["type"] != "tool_reference" || tool["name"] != "get_weather" {
		t.Errorf("content[0].tool = %v, want {type: tool_reference, name: get_weather}: %s", tool, wire)
	}
	if blocks[1]["type"] != "text" || blocks[1]["text"] != "Weather lookups are disabled for phase 2." {
		t.Errorf("content[1] = %v, want the text block: %s", blocks[1], wire)
	}
}

// TestAnthropicRoundTrip_CompactionToolChangesForwarded: a replayed compaction block keeps
// its tool_changes, otherwise the tool set the server recorded for the summarized range is
// lost and the model forgets the tools added before compaction.
func TestAnthropicRoundTrip_CompactionToolChangesForwarded(t *testing.T) {
	t.Parallel()

	ctx, bifrostReq := toolChangeIngress(t, compactionToolChangesBody)
	out, err := ToAnthropicResponsesRequest(ctx, bifrostReq)
	if err != nil {
		t.Fatalf("ToAnthropicResponsesRequest: %v", err)
	}
	msgs, wire := jsonArrayOfObjects(t, out.Messages)
	if len(msgs) != 2 || msgs[0]["role"] != "assistant" {
		t.Fatalf("forwarded messages = %v, want [assistant(compaction), user]: %s", msgs, wire)
	}
	blocks := wireContentBlocks(t, msgs[0], wire)
	if len(blocks) != 1 || blocks[0]["type"] != "compaction" {
		t.Fatalf("messages[0].content = %v, want exactly one compaction block: %s", blocks, wire)
	}
	if blocks[0]["content"] != "Summary: the user asked about the weather in Paris and a weather tool was added." {
		t.Errorf("compaction.content = %v, want the summary unchanged: %s", blocks[0]["content"], wire)
	}
	changes, ok := blocks[0]["tool_changes"].([]any)
	if !ok || len(changes) != 1 {
		t.Fatalf("compaction.tool_changes = %v, want one tool_addition entry (tool_changes was dropped): %s", blocks[0]["tool_changes"], wire)
	}
	change, _ := changes[0].(map[string]any)
	if change["type"] != "tool_addition" {
		t.Errorf("tool_changes[0].type = %v, want tool_addition: %s", change["type"], wire)
	}
	tool := wireToolTarget(t, change, wire)
	def, _ := tool["definition"].(map[string]any)
	if tool["type"] != "tool_definition" || def == nil || def["name"] != "get_weather" {
		t.Errorf("tool_changes[0].tool = %v, want the get_weather tool_definition: %s", tool, wire)
	}
}

// TestNeutralRoute_ToolAdditionDefinitionForwardedToAnthropic covers the second inbound
// route for #8207: an OpenAI-shaped /v1/responses request (or the Go SDK) carrying a
// tool_addition block with a Responses-shaped function definition. The block must reach
// the Anthropic wire on the system message in Anthropic shape (parameters become
// input_schema), tools[] must stay untouched, and both betas must be derived from the body
// because a client on this route cannot set anthropic-beta itself.
func TestNeutralRoute_ToolAdditionDefinitionForwardedToAnthropic(t *testing.T) {
	t.Parallel()

	const body = `{
  "model": "anthropic/claude-sonnet-5-5",
  "max_output_tokens": 512,
  "tools": [
    {"type": "function", "name": "echo", "description": "Echo text back.",
     "parameters": {"type": "object", "properties": {"text": {"type": "string"}}, "required": ["text"]}}
  ],
  "input": [
    {"role": "user", "content": "What's the weather in Paris? Use the weather tool."},
    {"role": "system", "content": [
      {"type": "tool_addition", "tool": {"type": "tool_definition", "definition": {
        "type": "function", "name": "get_weather", "description": "Get the current weather for a city.",
        "parameters": {"type": "object", "properties": {"city": {"type": "string"}}, "required": ["city"]}}}}
    ]}
  ]
}`
	var openAIReq openai.OpenAIResponsesRequest
	if err := schemas.Unmarshal([]byte(body), &openAIReq); err != nil {
		t.Fatalf("decode /v1/responses body: %v", err)
	}
	ctx := effortTestCtx(t)
	bifrostReq := openAIReq.ToBifrostResponsesRequest(ctx)
	if bifrostReq == nil {
		t.Fatal("nil neutral request")
	}
	bifrostReq.Provider = schemas.Anthropic
	bifrostReq.Model = "claude-sonnet-5-5"

	out, err := ToAnthropicResponsesRequest(ctx, bifrostReq)
	if err != nil {
		t.Fatalf("ToAnthropicResponsesRequest: %v", err)
	}
	if len(out.Tools) != 1 || out.Tools[0].Name != "echo" {
		t.Errorf("tools[] = %+v, want exactly [echo] (the added tool must stay on the system message)", out.Tools)
	}
	msgs, wire := jsonArrayOfObjects(t, out.Messages)
	if len(msgs) != 2 {
		t.Fatalf("forwarded messages = %d, want 2 (the tool_addition system message was dropped on the neutral route): %s", len(msgs), wire)
	}
	if msgs[1]["role"] != "system" {
		t.Errorf("messages[1].role = %v, want system: %s", msgs[1]["role"], wire)
	}
	blocks := wireContentBlocks(t, msgs[1], wire)
	if len(blocks) != 1 || blocks[0]["type"] != "tool_addition" {
		t.Fatalf("messages[1].content = %v, want exactly one tool_addition block: %s", blocks, wire)
	}
	tool := wireToolTarget(t, blocks[0], wire)
	if tool["type"] != "tool_definition" {
		t.Errorf("tool.type = %v, want tool_definition: %s", tool["type"], wire)
	}
	def, _ := tool["definition"].(map[string]any)
	if def == nil {
		t.Fatalf("tool.definition missing: %s", wire)
	}
	if def["name"] != "get_weather" || def["description"] != "Get the current weather for a city." {
		t.Errorf("definition name/description = %v/%v, want get_weather with the client's description: %s", def["name"], def["description"], wire)
	}
	schema, _ := def["input_schema"].(map[string]any)
	props, _ := schema["properties"].(map[string]any)
	if props == nil || props["city"] == nil {
		t.Errorf("definition.input_schema = %v, want the Responses parameters converted to input_schema: %s", def["input_schema"], wire)
	}
	if _, leaked := def["parameters"]; leaked {
		t.Errorf("definition.parameters leaked onto the Anthropic wire: %s", wire)
	}

	// No anthropic-beta header can arrive on this route: both betas must come from the body.
	betaCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	if err := AddMissingBetaHeadersToContext(betaCtx, out, schemas.Anthropic); err != nil {
		t.Fatalf("AddMissingBetaHeadersToContext: %v", err)
	}
	merged := FilterBetaHeadersForProvider(MergeBetaHeaders(betaCtx, nil), schemas.Anthropic)
	for _, want := range []string{AnthropicMidConversationToolChangesBetaHeader, AnthropicInlineToolsBetaHeader} {
		if !slices.Contains(merged, want) {
			t.Errorf("beta %s not derived from the body on the neutral route; got %v", want, merged)
		}
	}
}

// toolAdditionInlineFlagsBody defines get_weather by value with every Anthropic tool flag that
// a tools[] entry would carry. PR #8278 review: the inline path skipped the flag helpers.
const toolAdditionInlineFlagsBody = `{
  "model": "claude-sonnet-5-5",
  "max_tokens": 128,
  "tools": [{"name": "echo", "description": "Echo text back.", "input_schema": {"type": "object", "properties": {"text": {"type": "string"}}}}],
  "messages": [
    {"role": "user", "content": "What's the weather in Paris?"},
    {"role": "system", "content": [{"type": "tool_addition", "tool": {"type": "tool_definition", "definition": {
      "name": "get_weather", "description": "Get the current weather for a city.",
      "input_schema": {"type": "object", "properties": {"city": {"type": "string"}}, "required": ["city"]},
      "strict": true,
      "defer_loading": true,
      "allowed_callers": ["code_execution_20260120"],
      "input_examples": [{"city": "Paris"}],
      "eager_input_streaming": true
    }}}]}
  ]
}`

// inlineDefinitionOnWire runs body through ingress and egress and returns the wire form of
// the first tool_addition definition on the single mid-conversation system message.
func inlineDefinitionOnWire(t *testing.T, body string) (map[string]any, string) {
	t.Helper()
	ctx, bifrostReq := toolChangeIngress(t, body)
	out, err := ToAnthropicResponsesRequest(ctx, bifrostReq)
	if err != nil {
		t.Fatalf("ToAnthropicResponsesRequest: %v", err)
	}
	msgs, wire := jsonArrayOfObjects(t, out.Messages)
	var sys map[string]any
	for _, m := range msgs {
		if m["role"] == "system" {
			sys = m
		}
	}
	if sys == nil {
		t.Fatalf("no role:system message reached the wire: %s", wire)
	}
	blocks := wireContentBlocks(t, sys, wire)
	if len(blocks) == 0 || blocks[0]["type"] != "tool_addition" {
		t.Fatalf("system content = %v, want a tool_addition block first: %s", blocks, wire)
	}
	def, _ := wireToolTarget(t, blocks[0], wire)["definition"].(map[string]any)
	if def == nil {
		t.Fatalf("tool_addition.tool.definition missing: %s", wire)
	}
	return def, wire
}

// TestAnthropicRoundTrip_InlineDefinitionKeepsToolFlags: an inline definition must leave with
// the same flags a tools[] entry keeps (strict, defer_loading, allowed_callers,
// input_examples, eager_input_streaming). Dropping allowed_callers changes how Claude may call
// the tool; dropping defer_loading makes a deferred tool immediately available.
func TestAnthropicRoundTrip_InlineDefinitionKeepsToolFlags(t *testing.T) {
	t.Parallel()
	def, wire := inlineDefinitionOnWire(t, toolAdditionInlineFlagsBody)
	if def["strict"] != true {
		t.Errorf("definition.strict = %v, want true: %s", def["strict"], wire)
	}
	if def["defer_loading"] != true {
		t.Errorf("definition.defer_loading = %v, want true: %s", def["defer_loading"], wire)
	}
	callers, _ := def["allowed_callers"].([]any)
	if len(callers) != 1 || callers[0] != "code_execution_20260120" {
		t.Errorf("definition.allowed_callers = %v, want [code_execution_20260120]: %s", def["allowed_callers"], wire)
	}
	examples, _ := def["input_examples"].([]any)
	if len(examples) != 1 {
		t.Errorf("definition.input_examples = %v, want the one example: %s", def["input_examples"], wire)
	}
	if def["eager_input_streaming"] != true {
		t.Errorf("definition.eager_input_streaming = %v, want true: %s", def["eager_input_streaming"], wire)
	}
}

// toolAdditionInlineMCPToolsetBody adds an MCP toolset by value: the documented inline form
// under inline-tools-2026-09-15 + mcp-client-2026-09-15.
const toolAdditionInlineMCPToolsetBody = `{
  "model": "claude-sonnet-5-5",
  "max_tokens": 128,
  "mcp_servers": [{"type": "url", "url": "https://mcp.example.com/calendar", "name": "calendar"}],
  "messages": [
    {"role": "user", "content": "What's on my calendar today?"},
    {"role": "system", "content": [{"type": "tool_addition", "tool": {"type": "tool_definition", "definition": {
      "type": "mcp_toolset", "mcp_server_name": "calendar",
      "default_config": {"enabled": false},
      "configs": {"list_events": {"enabled": true}}
    }}}]}
  ]
}`

// TestAnthropicRoundTrip_InlineMCPToolsetDefinitionForwarded: an inline mcp_toolset must reach
// the wire as an mcp_toolset definition (server name + per-tool configs), not as a
// tool_definition with no definition.
func TestAnthropicRoundTrip_InlineMCPToolsetDefinitionForwarded(t *testing.T) {
	t.Parallel()
	def, wire := inlineDefinitionOnWire(t, toolAdditionInlineMCPToolsetBody)
	if def["type"] != "mcp_toolset" {
		t.Fatalf("definition.type = %v, want mcp_toolset: %s", def["type"], wire)
	}
	if def["mcp_server_name"] != "calendar" {
		t.Errorf("definition.mcp_server_name = %v, want calendar: %s", def["mcp_server_name"], wire)
	}
	configs, _ := def["configs"].(map[string]any)
	if configs["list_events"] == nil {
		t.Errorf("definition.configs.list_events missing (allowlist lost): %s", wire)
	}
}

// TestAnthropicRoundTrip_ToolChangeAfterServerToolResultKeepsNativePlacement: Anthropic accepts
// a mid-conversation system message after an assistant turn that ends in a server tool result.
// The placement gate must recognise that, because the inline fallback has nowhere to carry a
// tool_removal and would silently leave the withdrawn tool available.
func TestAnthropicRoundTrip_ToolChangeAfterServerToolResultKeepsNativePlacement(t *testing.T) {
	t.Parallel()
	const body = `{
  "model": "claude-sonnet-5-5",
  "max_tokens": 128,
  "tools": [
    {"type": "web_search_20260209", "name": "web_search"},
    {"name": "get_weather", "description": "Get the current weather for a city.", "input_schema": {"type": "object", "properties": {"city": {"type": "string"}}}}
  ],
  "messages": [
    {"role": "user", "content": "Search for today's weather in Paris."},
    {"role": "assistant", "content": [
      {"type": "server_tool_use", "id": "srvtoolu_01", "name": "web_search", "input": {"query": "weather Paris"}},
      {"type": "web_search_tool_result", "tool_use_id": "srvtoolu_01", "content": [{"type": "web_search_result", "url": "https://example.com/paris", "title": "Paris weather", "encrypted_content": "abc", "page_age": "1 hour ago"}]}
    ]},
    {"role": "system", "content": [{"type": "tool_removal", "tool": {"type": "tool_reference", "name": "get_weather"}}]}
  ]
}`
	ctx, bifrostReq := toolChangeIngress(t, body)
	out, err := ToAnthropicResponsesRequest(ctx, bifrostReq)
	if err != nil {
		t.Fatalf("ToAnthropicResponsesRequest: %v", err)
	}
	msgs, wire := jsonArrayOfObjects(t, out.Messages)
	last := msgs[len(msgs)-1]
	if last["role"] != "system" {
		t.Fatalf("last message role = %v, want system (tool_removal after a server-tool turn was inlined and dropped): %s", last["role"], wire)
	}
	blocks := wireContentBlocks(t, last, wire)
	if len(blocks) != 1 || blocks[0]["type"] != "tool_removal" {
		t.Fatalf("system content = %v, want exactly the tool_removal block: %s", blocks, wire)
	}
	if got := wireToolTarget(t, blocks[0], wire)["name"]; got != "get_weather" {
		t.Errorf("tool_removal.tool.name = %v, want get_weather: %s", got, wire)
	}
}

// TestAnthropicRoundTrip_InlineMCPToolsetKeepsFullConfig: an inline mcp_toolset must leave
// with its configuration intact, not just the allowlist shape the tools[] merge derives: a
// denylist (default enabled, one tool disabled), per-tool and default defer_loading, and a
// deny-all default_config with no configs at all.
func TestAnthropicRoundTrip_InlineMCPToolsetKeepsFullConfig(t *testing.T) {
	t.Parallel()
	t.Run("denylist and defer_loading", func(t *testing.T) {
		t.Parallel()
		const body = `{
  "model": "claude-sonnet-5-5", "max_tokens": 128,
  "mcp_servers": [{"type": "url", "url": "https://mcp.example.com/calendar", "name": "calendar"}],
  "messages": [
    {"role": "user", "content": "What's on my calendar today?"},
    {"role": "system", "content": [{"type": "tool_addition", "tool": {"type": "tool_definition", "definition": {
      "type": "mcp_toolset", "mcp_server_name": "calendar",
      "default_config": {"enabled": true, "defer_loading": true},
      "configs": {"delete_event": {"enabled": false}, "list_events": {"defer_loading": false}}
    }}}]}
  ]
}`
		def, wire := inlineDefinitionOnWire(t, body)
		dc, _ := def["default_config"].(map[string]any)
		if dc == nil || dc["enabled"] != true || dc["defer_loading"] != true {
			t.Errorf("default_config = %v, want enabled+defer_loading true: %s", def["default_config"], wire)
		}
		configs, _ := def["configs"].(map[string]any)
		del, _ := configs["delete_event"].(map[string]any)
		if del == nil || del["enabled"] != false {
			t.Errorf("configs.delete_event = %v, want enabled false (denylist lost): %s", configs["delete_event"], wire)
		}
		list, _ := configs["list_events"].(map[string]any)
		if list == nil || list["defer_loading"] != false {
			t.Errorf("configs.list_events = %v, want defer_loading false: %s", configs["list_events"], wire)
		}
	})
	t.Run("deny-all without configs", func(t *testing.T) {
		t.Parallel()
		const body = `{
  "model": "claude-sonnet-5-5", "max_tokens": 128,
  "mcp_servers": [{"type": "url", "url": "https://mcp.example.com/calendar", "name": "calendar"}],
  "messages": [
    {"role": "user", "content": "hi"},
    {"role": "system", "content": [{"type": "tool_addition", "tool": {"type": "tool_definition", "definition": {
      "type": "mcp_toolset", "mcp_server_name": "calendar", "default_config": {"enabled": false}
    }}}]}
  ]
}`
		def, wire := inlineDefinitionOnWire(t, body)
		dc, _ := def["default_config"].(map[string]any)
		if dc == nil || dc["enabled"] != false {
			t.Errorf("default_config = %v, want enabled false (deny-all lost): %s", def["default_config"], wire)
		}
	})
}

// inlineFunctionRequest builds a neutral /v1/responses-shaped request whose system message
// adds a function by value with the given parameters.
func inlineFunctionRequest(params *schemas.ToolFunctionParameters) *schemas.BifrostResponsesRequest {
	return &schemas.BifrostResponsesRequest{
		Provider: schemas.Anthropic,
		Model:    "claude-sonnet-5-5",
		Input: []schemas.ResponsesMessage{
			{Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hello")}},
			{Role: schemas.Ptr(schemas.ResponsesInputMessageRoleSystem), Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{{
				Type: schemas.ResponsesInputMessageContentBlockTypeToolAddition,
				ToolChange: &schemas.ResponsesToolChangeTarget{
					Type: schemas.ResponsesToolChangeTargetTypeToolDefinition,
					Definition: &schemas.ResponsesTool{
						Type:                  schemas.ResponsesToolTypeFunction,
						Name:                  schemas.Ptr("automation_update"),
						ResponsesToolFunction: &schemas.ResponsesToolFunction{Parameters: params},
					},
				},
			}}}},
		},
		Params: &schemas.ResponsesParameters{MaxOutputTokens: schemas.Ptr(64)},
	}
}

// TestAnthropicRoundTrip_InlineFunctionNormalizesInputSchema: a function added by value gets
// the same root-composition normalization as a tools[] entry, and the same complexity error.
func TestAnthropicRoundTrip_InlineFunctionNormalizesInputSchema(t *testing.T) {
	t.Parallel()
	t.Run("root oneOf is rewritten", func(t *testing.T) {
		t.Parallel()
		out, err := ToAnthropicResponsesRequest(effortTestCtx(t), inlineFunctionRequest(codexUnionToolSchema(t)))
		if err != nil {
			t.Fatalf("ToAnthropicResponsesRequest: %v", err)
		}
		var def *AnthropicTool
		for _, m := range out.Messages {
			for _, b := range m.Content.ContentBlocks {
				if b.Type == AnthropicContentBlockTypeToolAddition && b.Tool != nil {
					def = b.Tool.Definition
				}
			}
		}
		if def == nil || def.InputSchema == nil {
			t.Fatalf("inline definition missing on the wire: %+v", out.Messages)
		}
		assertAnthropicRootCompositionRemoved(t, def.InputSchema)
	})
	t.Run("excessive complexity is a request error", func(t *testing.T) {
		t.Parallel()
		_, err := ToAnthropicResponsesRequest(effortTestCtx(t), inlineFunctionRequest(explosiveAnthropicToolSchema(t)))
		if err == nil {
			t.Fatal("expected the normalizer's complexity error, got nil (inline definitions skip normalization)")
		}
	})
}

// inlineProgrammaticRequest adds a function by value whose callers are the neutral
// "programmatic" value, alongside a declared code execution version in tools[].
func inlineProgrammaticRequest(codeExecVersion string) *schemas.BifrostResponsesRequest {
	req := inlineFunctionRequest(&schemas.ToolFunctionParameters{Type: "object"})
	req.Input[1].Content.ContentBlocks[0].ToolChange.Definition.AllowedCallers = []string{schemas.ResponsesToolCallerProgrammatic}
	req.Params.Tools = []schemas.ResponsesTool{{
		Type:                         schemas.ResponsesToolTypeCodeInterpreter,
		ResponsesToolCodeInterpreter: &schemas.ResponsesToolCodeInterpreter{Version: schemas.Ptr(codeExecVersion)},
	}}
	return req
}

// TestAnthropicRoundTrip_InlineFunctionResolvesProgrammaticCaller: a neutral "programmatic"
// caller on an inline definition resolves against the request's code execution version the
// way a tools[] entry does, and errors the same way when that version cannot express it.
// Dropping it would silently widen the tool to any caller.
func TestAnthropicRoundTrip_InlineFunctionResolvesProgrammaticCaller(t *testing.T) {
	t.Parallel()
	t.Run("resolved against the declared version", func(t *testing.T) {
		t.Parallel()
		out, err := ToAnthropicResponsesRequest(effortTestCtx(t), inlineProgrammaticRequest(string(AnthropicToolTypeCodeExecution20260120)))
		if err != nil {
			t.Fatalf("ToAnthropicResponsesRequest: %v", err)
		}
		var def *AnthropicTool
		for _, m := range out.Messages {
			for _, b := range m.Content.ContentBlocks {
				if b.Type == AnthropicContentBlockTypeToolAddition && b.Tool != nil {
					def = b.Tool.Definition
				}
			}
		}
		if def == nil {
			t.Fatalf("inline definition missing on the wire: %+v", out.Messages)
		}
		if len(def.AllowedCallers) != 1 || def.AllowedCallers[0] != string(AnthropicToolTypeCodeExecution20260120) {
			t.Errorf("allowed_callers = %v, want [%s] (programmatic caller dropped, tool widened to any caller)", def.AllowedCallers, AnthropicToolTypeCodeExecution20260120)
		}
	})
	t.Run("inexpressible restriction is a request error", func(t *testing.T) {
		t.Parallel()
		_, err := ToAnthropicResponsesRequest(effortTestCtx(t), inlineProgrammaticRequest(string(AnthropicToolTypeCodeExecution20250522)))
		if err == nil {
			t.Fatal("expected an error: code_execution_20250522 has no allowed_callers value, so the restriction cannot be expressed")
		}
	})
}

// TestAnthropicRoundTrip_TextEditorKeepsMaxCharacters: text_editor_20250728's max_characters
// must survive the Responses round trip, both as a tools[] entry and as an inline definition
// (the inline path reuses the tools[] converters, so both are pinned here).
func TestAnthropicRoundTrip_TextEditorKeepsMaxCharacters(t *testing.T) {
	t.Parallel()
	t.Run("tools[] entry", func(t *testing.T) {
		t.Parallel()
		const body = `{
  "model": "claude-sonnet-5-5", "max_tokens": 128,
  "tools": [{"type": "text_editor_20250728", "name": "str_replace_based_edit_tool", "max_characters": 10000}],
  "messages": [{"role": "user", "content": "Open main.go"}]
}`
		ctx, bifrostReq := toolChangeIngress(t, body)
		out, err := ToAnthropicResponsesRequest(ctx, bifrostReq)
		if err != nil {
			t.Fatalf("ToAnthropicResponsesRequest: %v", err)
		}
		if len(out.Tools) != 1 || out.Tools[0].MaxCharacters == nil || *out.Tools[0].MaxCharacters != 10000 {
			wire, _ := sonic.Marshal(out.Tools)
			t.Errorf("tools[0].max_characters lost on the Responses round trip: %s", wire)
		}
	})
	t.Run("inline definition", func(t *testing.T) {
		t.Parallel()
		const body = `{
  "model": "claude-sonnet-5-5", "max_tokens": 128,
  "messages": [
    {"role": "user", "content": "Open main.go"},
    {"role": "system", "content": [{"type": "tool_addition", "tool": {"type": "tool_definition", "definition": {
      "type": "text_editor_20250728", "name": "str_replace_based_edit_tool", "max_characters": 10000
    }}}]}
  ]
}`
		def, wire := inlineDefinitionOnWire(t, body)
		if def["type"] != "text_editor_20250728" {
			t.Fatalf("definition.type = %v, want text_editor_20250728: %s", def["type"], wire)
		}
		if def["max_characters"] != float64(10000) {
			t.Errorf("definition.max_characters = %v, want 10000 (view limit lost): %s", def["max_characters"], wire)
		}
	})
}

// claudeCodeCachingTurn is the request shape Claude Code sends on every agent turn:
// two system blocks marked for caching, then the conversation, with a single rolling
// marker on the newest tool_result.
const claudeCodeCachingTurn = `{
	"model": "%s",
	"max_tokens": 1024,
	"system": [
		{"type": "text", "text": "You are Claude Code.", "cache_control": {"type": "ephemeral"}},
		{"type": "text", "text": "Project instructions.", "cache_control": {"type": "ephemeral"}}
	],
	"tools": [{"name": "Read", "description": "Read a file", "input_schema": {"type": "object", "properties": {"path": {"type": "string"}}}}],
	"messages": [
		{"role": "user", "content": [{"type": "text", "text": "Read main.go"}]},
		{"role": "assistant", "content": [{"type": "tool_use", "id": "toolu_1", "name": "Read", "input": {"path": "main.go"}}]},
		{"role": "user", "content": [{"type": "tool_result", "tool_use_id": "toolu_1", "content": "package main", "cache_control": {"type": "ephemeral"}}]}
	]
}`

// TestClaudeCodeCacheMarkersOnGPTKeepImplicitMode pins the request Claude Code sends
// through /anthropic/v1/messages to a gpt-5.6+ model. Its markers must translate to
// prompt_cache_breakpoint, and the request must NOT be switched to
// prompt_cache_options.mode=explicit.
//
// Explicit-only mode looks up only the breakpoints in the current request
// (https://developers.openai.com/api/docs/guides/prompt-caching). Claude Code's
// tool_result marker moves forward every turn, so the previous turn's cache entry is
// never a lookup candidate: the whole conversation is rewritten at the 1.25x write rate
// every turn. The default implicit mode honours the same explicit breakpoints and also
// looks back over up to 20 earlier message endings, which is the reuse Claude Code
// relies on.
func TestClaudeCodeCacheMarkersOnGPTKeepImplicitMode(t *testing.T) {
	for _, tc := range []struct {
		name, model string
	}{
		{"bedrock gpt-5.6", "bedrock/openai.gpt-5.6-sol"},
		{"bedrock gpt-6", "bedrock/openai.gpt-6-astra"},
		{"bedrock mantle gpt-5.6", "bedrock_mantle/openai.gpt-5.6-terra"},
		{"openai gpt-5.6", "openai/gpt-5.6-sol"},
		{"azure gpt-5.6", "azure/gpt-5.6-sol"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var req AnthropicMessageRequest
			body := strings.Replace(claudeCodeCachingTurn, "%s", tc.model, 1)
			if err := sonic.Unmarshal([]byte(body), &req); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
			bifrostReq := req.ToBifrostResponsesRequest(ctx)
			openaiReq := openai.ToOpenAIResponsesRequest(ctx, bifrostReq)
			if openaiReq == nil {
				t.Fatal("ToOpenAIResponsesRequest returned nil")
			}
			wire, err := openaiReq.MarshalJSON()
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			raw := string(wire)

			if got := strings.Count(raw, `"prompt_cache_breakpoint"`); got != 3 {
				t.Errorf("want 3 prompt_cache_breakpoint (2 system + tool_result), got %d; raw=%s", got, raw)
			}
			if strings.Contains(raw, `"cache_control"`) {
				t.Errorf("cache_control must not reach an OpenAI-shaped endpoint; raw=%s", raw)
			}
			if strings.Contains(raw, `"prompt_cache_options"`) {
				t.Errorf("Bifrost must not switch a Claude Code request to explicit-only caching; "+
					"it disables the implicit lookback the rolling tool_result marker relies on; raw=%s", raw)
			}
		})
	}
}

// TestClaudeCodeCacheMarkersOnGPTCallerExplicitModeWins checks the opt-in: a caller
// that sets prompt_cache_options itself gets it forwarded unchanged.
func TestClaudeCodeCacheMarkersOnGPTCallerExplicitModeWins(t *testing.T) {
	var req AnthropicMessageRequest
	body := strings.Replace(claudeCodeCachingTurn, "%s", "bedrock/openai.gpt-5.6-sol", 1)
	if err := sonic.Unmarshal([]byte(body), &req); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
	bifrostReq := req.ToBifrostResponsesRequest(ctx)
	bifrostReq.Params.PromptCacheOptions = &schemas.PromptCacheOptions{Mode: schemas.Ptr("explicit")}
	wire, err := openai.ToOpenAIResponsesRequest(ctx, bifrostReq).MarshalJSON()
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	raw := string(wire)
	if !strings.Contains(raw, `"prompt_cache_options":{"mode":"explicit"}`) {
		t.Errorf("caller's explicit mode must be forwarded; raw=%s", raw)
	}
	if got := strings.Count(raw, `"prompt_cache_breakpoint"`); got != 3 {
		t.Errorf("want 3 prompt_cache_breakpoint, got %d; raw=%s", got, raw)
	}
}

// parallelToolsResponsesReq builds a two-tool Responses request for the parallel_tool_calls tests.
func parallelToolsResponsesReq(choice *schemas.ResponsesToolChoice, parallel *bool) *schemas.BifrostResponsesRequest {
	tool := func(name string) schemas.ResponsesTool {
		return schemas.ResponsesTool{
			Type:                  schemas.ResponsesToolTypeFunction,
			Name:                  schemas.Ptr(name),
			ResponsesToolFunction: &schemas.ResponsesToolFunction{},
		}
	}
	return &schemas.BifrostResponsesRequest{
		Provider: schemas.Anthropic,
		Model:    "claude-sonnet-5",
		Input: []schemas.ResponsesMessage{{
			Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("Weather in Tokyo, Paris and Lima?")},
		}},
		Params: &schemas.ResponsesParameters{
			Tools:             []schemas.ResponsesTool{tool("get_weather"), tool("get_time")},
			ToolChoice:        choice,
			ParallelToolCalls: parallel,
		},
	}
}

// parallel_tool_calls: false on /v1/responses must reach Anthropic as
// tool_choice.disable_parallel_tool_use, as it already does on the chat path.
func TestToAnthropicResponsesRequest_ParallelToolCalls(t *testing.T) {
	auto := string(schemas.ResponsesToolChoiceTypeAuto)
	required := string(schemas.ResponsesToolChoiceTypeRequired)
	none := string(schemas.ResponsesToolChoiceTypeNone)

	tests := []struct {
		name        string
		choice      *schemas.ResponsesToolChoice
		parallel    *bool
		wantType    string // "" means no tool_choice is sent
		wantDisable bool
	}{
		{"false with no tool choice synthesizes auto", nil, schemas.Ptr(false), "auto", true},
		{"false with auto", &schemas.ResponsesToolChoice{ResponsesToolChoiceStr: &auto}, schemas.Ptr(false), "auto", true},
		{"false with required", &schemas.ResponsesToolChoice{ResponsesToolChoiceStr: &required}, schemas.Ptr(false), "any", true},
		{"false with none is not sent", &schemas.ResponsesToolChoice{ResponsesToolChoiceStr: &none}, schemas.Ptr(false), "none", false},
		{"true sends nothing", nil, schemas.Ptr(true), "", false},
		{"unset sends nothing", nil, nil, "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(nil, time.Time{})
			out, err := ToAnthropicResponsesRequest(ctx, parallelToolsResponsesReq(tt.choice, tt.parallel))
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tt.wantType == "" {
				if out.ToolChoice != nil {
					t.Fatalf("expected no tool_choice, got %+v", out.ToolChoice)
				}
				return
			}
			if out.ToolChoice == nil {
				t.Fatalf("expected tool_choice type %q, got nil", tt.wantType)
			}
			if out.ToolChoice.Type != tt.wantType {
				t.Errorf("tool_choice.type = %q, want %q", out.ToolChoice.Type, tt.wantType)
			}
			gotDisable := out.ToolChoice.DisableParallelToolUse != nil && *out.ToolChoice.DisableParallelToolUse
			if gotDisable != tt.wantDisable {
				t.Errorf("disable_parallel_tool_use = %s, want %v", boolPtrString(out.ToolChoice.DisableParallelToolUse), tt.wantDisable)
			}
		})
	}
}

// tool_choice.disable_parallel_tool_use on /anthropic/v1/messages must become
// ParallelToolCalls so non-Anthropic targets (Bedrock Converse, OpenAI) honor it too.
func TestAnthropicIngress_DisableParallelToolUseMapsToParallelToolCalls(t *testing.T) {
	tests := []struct {
		name    string
		disable *bool
		want    *bool
	}{
		{"disable true", schemas.Ptr(true), schemas.Ptr(false)},
		{"disable false", schemas.Ptr(false), schemas.Ptr(true)},
		{"absent", nil, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := &AnthropicMessageRequest{
				Model:      "claude-sonnet-5",
				MaxTokens:  256,
				Messages:   []AnthropicMessage{{Role: AnthropicMessageRoleUser, Content: AnthropicContent{ContentStr: schemas.Ptr("Weather in Tokyo and Paris?")}}},
				Tools:      []AnthropicTool{{Name: "get_weather", InputSchema: &schemas.ToolFunctionParameters{Type: "object"}}},
				ToolChoice: &AnthropicToolChoice{Type: "auto", DisableParallelToolUse: tt.disable},
			}
			ctx := schemas.NewBifrostContext(nil, time.Time{})
			bifrostReq := req.ToBifrostResponsesRequest(ctx)
			got := bifrostReq.Params.ParallelToolCalls
			if (got == nil) != (tt.want == nil) || (got != nil && *got != *tt.want) {
				t.Fatalf("ParallelToolCalls = %s, want %s", boolPtrString(got), boolPtrString(tt.want))
			}

			// Round trip back to Anthropic keeps the instruction.
			out, err := ToAnthropicResponsesRequest(ctx, bifrostReq)
			if err != nil {
				t.Fatalf("egress error: %v", err)
			}
			if out.ToolChoice == nil || out.ToolChoice.Type != "auto" {
				t.Fatalf("expected tool_choice auto after round trip, got %+v", out.ToolChoice)
			}
			gotDisable := out.ToolChoice.DisableParallelToolUse != nil && *out.ToolChoice.DisableParallelToolUse
			wantDisable := tt.disable != nil && *tt.disable
			if gotDisable != wantDisable {
				t.Errorf("round-trip disable_parallel_tool_use = %s, want %v", boolPtrString(out.ToolChoice.DisableParallelToolUse), wantDisable)
			}
		})
	}
}

func boolPtrString(b *bool) string {
	if b == nil {
		return "<nil>"
	}
	return fmt.Sprint(*b)
}

// BenchmarkToAnthropicResponsesRequestParallelToolCalls measures the Responses
// conversion with parallel_tool_calls unset (the common case) and false.
func BenchmarkToAnthropicResponsesRequestParallelToolCalls(b *testing.B) {
	for _, bc := range []struct {
		name     string
		parallel *bool
	}{
		{"unset", nil},
		{"false", schemas.Ptr(false)},
	} {
		b.Run(bc.name, func(b *testing.B) {
			ctx := schemas.NewBifrostContext(nil, time.Time{})
			b.ReportAllocs()
			for b.Loop() {
				if _, err := ToAnthropicResponsesRequest(ctx, parallelToolsResponsesReq(nil, bc.parallel)); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// TestToAnthropicResponsesRequest_InstructionsLeadSystemInput: top-level instructions and
// system/developer input are complementary, so both reach system with instructions first
// (OpenAI places instructions ahead of input). Previously instructions were dropped whenever
// the input carried any system content.
func TestToAnthropicResponsesRequest_InstructionsLeadSystemInput(t *testing.T) {
	user := schemas.ResponsesMessage{
		Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
		Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")},
	}
	developer := schemas.ResponsesMessage{
		Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleDeveloper),
		Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("DEVELOPER_MUST_SURVIVE")},
	}
	cachedSystem := schemas.ResponsesMessage{
		Role: schemas.Ptr(schemas.ResponsesInputMessageRoleSystem),
		Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{{
			Type:         schemas.ResponsesInputMessageContentBlockTypeText,
			Text:         schemas.Ptr("SYSTEM_MUST_SURVIVE"),
			CacheControl: &schemas.CacheControl{Type: schemas.CacheControlTypeEphemeral},
		}}},
	}

	tests := []struct {
		name         string
		instructions *string
		input        []schemas.ResponsesMessage
		want         string
	}{
		{
			name:         "instructions and developer input both reach system, instructions first",
			instructions: schemas.Ptr("BASE_MUST_SURVIVE"),
			input:        []schemas.ResponsesMessage{developer, user},
			want:         `[{"type":"text","text":"BASE_MUST_SURVIVE"},{"type":"text","text":"DEVELOPER_MUST_SURVIVE"}]`,
		},
		{
			name:         "cache_control on a system block survives behind instructions",
			instructions: schemas.Ptr("BASE_MUST_SURVIVE"),
			input:        []schemas.ResponsesMessage{cachedSystem, user},
			want:         `[{"type":"text","text":"BASE_MUST_SURVIVE"},{"type":"text","text":"SYSTEM_MUST_SURVIVE","cache_control":{"type":"ephemeral"}}]`,
		},
		{
			name:         "instructions alone keep the block form",
			instructions: schemas.Ptr("BASE_MUST_SURVIVE"),
			input:        []schemas.ResponsesMessage{user},
			want:         `[{"type":"text","text":"BASE_MUST_SURVIVE"}]`,
		},
		{
			name:  "developer input alone keeps the string form",
			input: []schemas.ResponsesMessage{developer, user},
			want:  `"DEVELOPER_MUST_SURVIVE"`,
		},
		{
			name:         "empty instructions add nothing",
			instructions: schemas.Ptr(""),
			input:        []schemas.ResponsesMessage{developer, user},
			want:         `"DEVELOPER_MUST_SURVIVE"`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := &schemas.BifrostResponsesRequest{
				Provider: schemas.Anthropic,
				Model:    "claude-opus-4-6",
				Input:    tc.input,
				Params:   &schemas.ResponsesParameters{Instructions: tc.instructions},
			}
			result, err := ToAnthropicResponsesRequest(schemas.NewBifrostContext(nil, time.Time{}), req)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			got, err := sonic.Marshal(result.System)
			if err != nil {
				t.Fatalf("marshal system: %v", err)
			}
			if string(got) != tc.want {
				t.Fatalf("system mismatch\n got: %s\nwant: %s", got, tc.want)
			}
			if len(result.Messages) != 1 || result.Messages[0].Role != AnthropicMessageRoleUser {
				t.Fatalf("expected only the user turn in messages, got %+v", result.Messages)
			}
		})
	}
}

// TestGroupedConversion_ClientToolNamedLikeServerTool verifies that a client
// tool_use whose name collides with an Anthropic server tool (web_search,
// web_fetch) stays a function_call. Converting it to a web_search_call /
// web_fetch_call orphans the matching tool_result, and Bedrock rejects the
// replay with "The number of toolResult blocks ... exceeds the number of
// toolUse blocks of previous turn".
func TestGroupedConversion_ClientToolNamedLikeServerTool(t *testing.T) {
	tests := []struct {
		name  string
		input string
	}{
		{name: string(AnthropicToolNameWebSearch), input: `{"query":"bifrost"}`},
		{name: string(AnthropicToolNameWebFetch), input: `{"url":"https://example.com"}`},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assistant := schemas.ResponsesMessageRoleType(AnthropicMessageRoleAssistant)
			msgs := convertAnthropicContentBlocksToResponsesMessagesGrouped([]AnthropicContentBlock{
				{
					Type:  AnthropicContentBlockTypeToolUse,
					ID:    schemas.Ptr("toolu_client"),
					Name:  schemas.Ptr(tc.name),
					Input: json.RawMessage(tc.input),
				},
			}, &assistant, true)

			if len(msgs) != 1 {
				t.Fatalf("expected 1 converted message, got %d", len(msgs))
			}
			msg := msgs[0]
			if msg.Type == nil || *msg.Type != schemas.ResponsesMessageTypeFunctionCall {
				t.Fatalf("expected function_call, got %s", messageType(msg))
			}
			if msg.ResponsesToolMessage == nil || msg.ResponsesToolMessage.Name == nil || *msg.ResponsesToolMessage.Name != tc.name {
				t.Fatalf("expected function name %q to be preserved", tc.name)
			}
			if msg.ResponsesToolMessage.Arguments == nil || *msg.ResponsesToolMessage.Arguments != tc.input {
				t.Fatalf("expected arguments %q to be preserved, got %v", tc.input, msg.ResponsesToolMessage.Arguments)
			}
		})
	}
}

// TestGroupedConversion_ServerWebSearchStillMapped guards the server tool path:
// a server_tool_use web_search must still become a web_search_call.
func TestGroupedConversion_ServerWebSearchStillMapped(t *testing.T) {
	assistant := schemas.ResponsesMessageRoleType(AnthropicMessageRoleAssistant)
	msgs := convertAnthropicContentBlocksToResponsesMessagesGrouped([]AnthropicContentBlock{
		{
			Type:  AnthropicContentBlockTypeServerToolUse,
			ID:    schemas.Ptr("srvtoolu_server"),
			Name:  schemas.Ptr(string(AnthropicToolNameWebSearch)),
			Input: json.RawMessage(`{"query":"bifrost"}`),
		},
	}, &assistant, true)

	if len(msgs) != 1 {
		t.Fatalf("expected 1 converted message, got %d", len(msgs))
	}
	if msgs[0].Type == nil || *msgs[0].Type != schemas.ResponsesMessageTypeWebSearchCall {
		t.Fatalf("expected web_search_call, got %s", messageType(msgs[0]))
	}
}

func messageType(msg schemas.ResponsesMessage) string {
	if msg.Type == nil {
		return "<nil>"
	}
	return string(*msg.Type)
}

func BenchmarkGroupedConversion_ToolUseBlocks(b *testing.B) {
	assistant := schemas.ResponsesMessageRoleType(AnthropicMessageRoleAssistant)
	blocks := []AnthropicContentBlock{
		{
			Type:  AnthropicContentBlockTypeToolUse,
			ID:    schemas.Ptr("toolu_client"),
			Name:  schemas.Ptr(string(AnthropicToolNameWebSearch)),
			Input: json.RawMessage(`{"query":"bifrost"}`),
		},
		{
			Type:  AnthropicContentBlockTypeServerToolUse,
			ID:    schemas.Ptr("srvtoolu_server"),
			Name:  schemas.Ptr(string(AnthropicToolNameWebFetch)),
			Input: json.RawMessage(`{"url":"https://example.com"}`),
		},
		{
			Type:  AnthropicContentBlockTypeToolUse,
			ID:    schemas.Ptr("toolu_other"),
			Name:  schemas.Ptr("get_time"),
			Input: json.RawMessage(`{"timezone":"UTC"}`),
		},
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = convertAnthropicContentBlocksToResponsesMessagesGrouped(blocks, &assistant, true)
	}
}

// TestToAnthropicResponsesRequest_EmptyTextBlocksAreDropped pins that an empty
// input_text/output_text block, or an empty string content, never reaches the
// Anthropic wire as {"type":"text","text":""}. Anthropic rejects such a block with
// 400 "text content blocks must be non-empty" (messages) and the same for system.
// OpenAI accepts empty text, so Responses clients such as Codex send it; the Chat
// Completions converter already skips empty text, the Responses converter did not.
func TestToAnthropicResponsesRequest_EmptyTextBlocksAreDropped(t *testing.T) {
	cases := []struct {
		name         string
		input        string
		wantMessages []string // "role:text|text" per emitted message
		wantSystem   []string
	}{
		{
			name:         "user input_text block",
			input:        `[{"type":"message","role":"user","content":[{"type":"input_text","text":""}]},{"type":"message","role":"user","content":[{"type":"input_text","text":"sds"}]}]`,
			wantMessages: []string{"user:sds"},
		},
		{
			name:         "user string content",
			input:        `[{"type":"message","role":"user","content":""},{"type":"message","role":"user","content":[{"type":"input_text","text":"sds"}]}]`,
			wantMessages: []string{"user:sds"},
		},
		{
			name:         "assistant output_text block",
			input:        `[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]},{"type":"message","role":"assistant","content":[{"type":"output_text","text":""}]},{"type":"message","role":"user","content":[{"type":"input_text","text":"sds"}]}]`,
			wantMessages: []string{"user:hi", "user:sds"},
		},
		{
			name:         "empty block beside a non-empty one",
			input:        `[{"type":"message","role":"user","content":[{"type":"input_text","text":""},{"type":"input_text","text":"sds"}]}]`,
			wantMessages: []string{"user:sds"},
		},
		{
			name:         "leading developer block",
			input:        `[{"type":"message","role":"developer","content":[{"type":"input_text","text":"perm"},{"type":"input_text","text":""}]},{"type":"message","role":"user","content":[{"type":"input_text","text":"sds"}]}]`,
			wantMessages: []string{"user:sds"},
			wantSystem:   []string{"perm"},
		},
		{
			name:         "leading developer string content",
			input:        `[{"type":"message","role":"developer","content":""},{"type":"message","role":"user","content":[{"type":"input_text","text":"sds"}]}]`,
			wantMessages: []string{"user:sds"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var input []schemas.ResponsesMessage
			if err := sonic.Unmarshal([]byte(tc.input), &input); err != nil {
				t.Fatalf("unmarshal input: %v", err)
			}
			req := &schemas.BifrostResponsesRequest{Provider: schemas.Anthropic, Model: "claude-opus-4-6", Input: input}
			result, err := ToAnthropicResponsesRequest(schemas.NewBifrostContext(nil, time.Time{}), req)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			wire, err := sonic.Marshal(result)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			if strings.Contains(string(wire), `"text":""`) {
				t.Fatalf("empty text block reached the wire: %s", wire)
			}

			var gotMessages []string
			for _, msg := range result.Messages {
				var texts []string
				for _, block := range msg.Content.ContentBlocks {
					if block.Text != nil {
						texts = append(texts, *block.Text)
					}
				}
				if msg.Content.ContentStr != nil {
					texts = append(texts, *msg.Content.ContentStr)
				}
				gotMessages = append(gotMessages, string(msg.Role)+":"+strings.Join(texts, "|"))
			}
			if !slices.Equal(gotMessages, tc.wantMessages) {
				t.Errorf("messages = %q, want %q (wire: %s)", gotMessages, tc.wantMessages, wire)
			}

			var gotSystem []string
			if result.System != nil {
				if result.System.ContentStr != nil {
					gotSystem = append(gotSystem, *result.System.ContentStr)
				}
				for _, block := range result.System.ContentBlocks {
					if block.Text != nil {
						gotSystem = append(gotSystem, *block.Text)
					}
				}
			}
			if !slices.Equal(gotSystem, tc.wantSystem) {
				t.Errorf("system = %q, want %q (wire: %s)", gotSystem, tc.wantSystem, wire)
			}
		})
	}
}

// TestToAnthropicResponsesRequest_EmptyTextMessagesDoNotShapeTurns pins that a message
// dropped for having only empty text does not count as a turn: neither the
// mid-conversation system placement lookahead nor the assistant-prefill trim may
// judge the request by a message that never reaches the wire, and pending signed
// thinking still reaches the wire beside an empty assistant text.
func TestToAnthropicResponsesRequest_EmptyTextMessagesDoNotShapeTurns(t *testing.T) {
	user := schemas.ResponsesInputMessageRoleUser
	assistant := schemas.ResponsesInputMessageRoleAssistant
	system := schemas.ResponsesInputMessageRoleSystem
	text := func(role schemas.ResponsesMessageRoleType, s string) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage), Role: &role,
			Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr(s)}}
	}
	convert := func(t *testing.T, model string, ctx *schemas.BifrostContext, input []schemas.ResponsesMessage) *AnthropicMessageRequest {
		t.Helper()
		result, err := ToAnthropicResponsesRequest(ctx, &schemas.BifrostResponsesRequest{Provider: schemas.Anthropic, Model: model, Input: input})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		return result
	}
	roles := func(msgs []AnthropicMessage) []string {
		var out []string
		for _, m := range msgs {
			out = append(out, string(m.Role))
		}
		return out
	}

	t.Run("system before an empty assistant is not placed natively", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(nil, time.Time{})
		result := convert(t, "claude-opus-5-5", ctx, []schemas.ResponsesMessage{
			text(user, "hi"), text(system, "reminder"), text(assistant, ""), text(user, "next"),
		})
		for i, m := range result.Messages {
			if m.Role == AnthropicMessageRoleSystem && i+1 < len(result.Messages) && result.Messages[i+1].Role != AnthropicMessageRoleAssistant {
				t.Fatalf("role:system at %d is followed by %s, which Anthropic rejects: %v", i, result.Messages[i+1].Role, roles(result.Messages))
			}
		}
	})

	t.Run("prefill trim looks past a trailing empty user", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(nil, time.Time{})
		ctx.SetValue(schemas.BifrostContextKeySupportsAssistantPrefill, false)
		result := convert(t, "claude-opus-4-6", ctx, []schemas.ResponsesMessage{
			text(user, "hi"), text(assistant, "answer"), text(user, ""),
		})
		if got := roles(result.Messages); !slices.Equal(got, []string{"user"}) {
			t.Fatalf("messages = %v, want only the leading user: the request must not end in an assistant prefill", got)
		}
	})

	t.Run("pending thinking survives beside empty assistant text", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(nil, time.Time{})
		reasoning := schemas.ResponsesMessage{
			Type: schemas.Ptr(schemas.ResponsesMessageTypeReasoning),
			Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{
				{Type: schemas.ResponsesOutputMessageContentTypeReasoning, Text: schemas.Ptr("Read the file."), Signature: schemas.Ptr("sig-1")},
			}},
		}
		result := convert(t, "claude-opus-4-6", ctx, []schemas.ResponsesMessage{
			text(user, "hi"), reasoning, text(assistant, ""), text(user, "next"),
		})
		if got := roles(result.Messages); !slices.Equal(got, []string{"user", "assistant", "user"}) {
			t.Fatalf("messages = %v, want user, assistant, user", got)
		}
		blocks := result.Messages[1].Content.ContentBlocks
		if len(blocks) != 1 || blocks[0].Type != AnthropicContentBlockTypeThinking ||
			blocks[0].Thinking == nil || *blocks[0].Thinking != "Read the file." ||
			blocks[0].Signature == nil || *blocks[0].Signature != "sig-1" {
			wire, _ := sonic.Marshal(result.Messages[1])
			t.Fatalf("assistant must carry only the signed thinking block, got %s", wire)
		}
	})
}

// codexAgentMessage is a Codex multi-agent v2 agent_message: roleless, from author to recipient.
func codexAgentMessage(author, recipient, text string) schemas.ResponsesMessage {
	return schemas.ResponsesMessage{
		Type:      new(schemas.ResponsesMessageTypeAgentMessage),
		Author:    json.RawMessage(`"` + author + `"`),
		Recipient: json.RawMessage(`"` + recipient + `"`),
		Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{
			{Type: schemas.ResponsesInputMessageContentBlockTypeText, Text: new(text)},
		}},
	}
}

// codexAgentMessageInputs are a subagent's first request, carrying its task, and the parent's
// request after the subagent replied.
func codexAgentMessageInputs() map[string][]schemas.ResponsesMessage {
	task := "Message Type: NEW_TASK\nTask name: /root/worker\nSender: /root\nPayload:\nRead clue-a.txt"
	reply := "Message Type: FINAL_ANSWER\nTask name: /root\nSender: /root/worker\nPayload:\n17"
	return map[string][]schemas.ResponsesMessage{
		task: {
			{Role: new(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: new("<environment_context>cwd</environment_context>")}},
			codexAgentMessage("/root", "/root/worker", task),
		},
		reply: {
			{Role: new(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: new("Spawn a worker")}},
			{Type: new(schemas.ResponsesMessageTypeFunctionCall), ResponsesToolMessage: &schemas.ResponsesToolMessage{
				CallID: new("call_1"), Name: new("wait_agent"), Arguments: new(`{}`),
			}},
			{Type: new(schemas.ResponsesMessageTypeFunctionCallOutput), ResponsesToolMessage: &schemas.ResponsesToolMessage{
				CallID: new("call_1"), Output: &schemas.ResponsesToolMessageOutputStruct{ResponsesToolCallOutputStr: new("done")},
			}},
			codexAgentMessage("/root/worker", "/root", reply),
		},
	}
}

// Claude has no agent_message item, so a subagent's task and its reply to the parent reach it
// as user turns, as on Gemini (#10258), on every host of the Anthropic converter.
func TestToAnthropicResponsesRequest_AgentMessageBecomesUserTurn(t *testing.T) {
	for want, input := range codexAgentMessageInputs() {
		for _, host := range []struct {
			provider schemas.ModelProvider
			model    string
		}{
			{schemas.Anthropic, "claude-haiku-4-5"},
			{schemas.Vertex, "claude-sonnet-4-6"},
			{schemas.Azure, "claude-sonnet-5-5"},
			{schemas.BedrockMantle, "anthropic.claude-opus-5"},
		} {
			t.Run(string(host.provider)+"/"+strings.SplitN(want, "\n", 2)[0], func(t *testing.T) {
				ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
				req, err := ToAnthropicResponsesRequest(ctx, &schemas.BifrostResponsesRequest{Provider: host.provider, Model: host.model, Input: input})
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				last := req.Messages[len(req.Messages)-1]
				wire, _ := sonic.Marshal(req.Messages)
				if last.Role != AnthropicMessageRoleUser {
					t.Fatalf("last turn role = %q, want user: %s", last.Role, wire)
				}
				texts := []string{}
				if last.Content.ContentStr != nil {
					texts = append(texts, *last.Content.ContentStr)
				}
				for _, block := range last.Content.ContentBlocks {
					if block.Text != nil {
						texts = append(texts, *block.Text)
					}
				}
				if !slices.Contains(texts, want) {
					t.Fatalf("the agent_message text never reached Claude: %s", wire)
				}
			})
		}
	}
}

// An agent_message between parallel tool outputs must not split them: Anthropic wants every
// tool_result of a tool_use turn in the next user message, ahead of any text.
func TestToAnthropicResponsesRequest_AgentMessageWaitsBehindParallelToolResults(t *testing.T) {
	call := func(id string) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{Type: new(schemas.ResponsesMessageTypeFunctionCall), ResponsesToolMessage: &schemas.ResponsesToolMessage{
			CallID: new(id), Name: new("wait_agent"), Arguments: new(`{}`),
		}}
	}
	output := func(id string) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{Type: new(schemas.ResponsesMessageTypeFunctionCallOutput), ResponsesToolMessage: &schemas.ResponsesToolMessage{
			CallID: new(id), Output: &schemas.ResponsesToolMessageOutputStruct{ResponsesToolCallOutputStr: new("done")},
		}}
	}
	reply := "Message Type: FINAL_ANSWER\nTask name: /root\nSender: /root/worker\nPayload:\n7391"
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	req, err := ToAnthropicResponsesRequest(ctx, &schemas.BifrostResponsesRequest{Provider: schemas.Anthropic, Model: "claude-haiku-4-5", Input: []schemas.ResponsesMessage{
		{Role: new(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: new("Wait for both workers")}},
		call("call_a"), call("call_b"), output("call_a"),
		codexAgentMessage("/root/worker", "/root", reply),
		output("call_b"),
	}})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	wire, _ := sonic.Marshal(req.Messages)
	if len(req.Messages) != 4 {
		t.Fatalf("want user, tool_use turn, both results, agent text; got %d messages: %s", len(req.Messages), wire)
	}
	var results []string
	for _, block := range req.Messages[2].Content.ContentBlocks {
		if block.Type == AnthropicContentBlockTypeToolResult && block.ToolUseID != nil {
			results = append(results, *block.ToolUseID)
		}
	}
	if !slices.Equal(results, []string{"call_a", "call_b"}) {
		t.Fatalf("both results must follow the tool_use turn together, got %v: %s", results, wire)
	}
	last := req.Messages[3]
	if last.Role != AnthropicMessageRoleUser || len(last.Content.ContentBlocks) != 1 || last.Content.ContentBlocks[0].Text == nil || *last.Content.ContentBlocks[0].Text != reply {
		t.Fatalf("the agent text must come after the results: %s", wire)
	}
}

// BenchmarkToAnthropicResponsesRequest_AgentMessage measures a Codex parent turn that ends in a
// subagent's reply, against the same turn without it.
func BenchmarkToAnthropicResponsesRequest_AgentMessage(b *testing.B) {
	for want, input := range codexAgentMessageInputs() {
		if !strings.HasPrefix(want, "Message Type: FINAL_ANSWER") {
			continue
		}
		for _, c := range []struct {
			name  string
			input []schemas.ResponsesMessage
		}{
			{"without_agent_message", input[:len(input)-1]},
			{"with_agent_message", input},
		} {
			b.Run(c.name, func(b *testing.B) {
				ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
				req := &schemas.BifrostResponsesRequest{Provider: schemas.Anthropic, Model: "claude-haiku-4-5", Input: c.input}
				b.ReportAllocs()
				for b.Loop() {
					if _, err := ToAnthropicResponsesRequest(ctx, req); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}

func BenchmarkToAnthropicResponsesRequest_TextMessages(b *testing.B) {
	user := schemas.ResponsesInputMessageRoleUser
	assistant := schemas.ResponsesInputMessageRoleAssistant
	input := make([]schemas.ResponsesMessage, 0, 20)
	for i := 0; i < 10; i++ {
		input = append(input,
			schemas.ResponsesMessage{Role: &user, Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{
				{Type: schemas.ResponsesInputMessageContentBlockTypeText, Text: schemas.Ptr("What time is it?")},
			}}},
			schemas.ResponsesMessage{Role: &assistant, Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("It is noon.")}},
		)
	}
	req := &schemas.BifrostResponsesRequest{Provider: schemas.Anthropic, Model: "claude-opus-4-6", Input: input}
	for _, prefill := range []bool{true, false} {
		b.Run(fmt.Sprintf("prefill=%t", prefill), func(b *testing.B) {
			ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
			if !prefill {
				ctx.SetValue(schemas.BifrostContextKeySupportsAssistantPrefill, false)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := ToAnthropicResponsesRequest(ctx, req); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkToAnthropicResponsesRequest_MidConvReminders measures a Claude Code-shaped request:
// ten turns that each end in a system reminder, followed by a tool_use-led reply. "native" is a
// model that takes role:"system" (the placement pass runs), "inline" one that does not.
func BenchmarkToAnthropicResponsesRequest_MidConvReminders(b *testing.B) {
	user := schemas.ResponsesInputMessageRoleUser
	system := schemas.ResponsesInputMessageRoleSystem
	functionCall := schemas.ResponsesMessageTypeFunctionCall
	functionCallOutput := schemas.ResponsesMessageTypeFunctionCallOutput
	input := make([]schemas.ResponsesMessage, 0, 40)
	for i := 0; i < 10; i++ {
		callID := fmt.Sprintf("toolu_%d", i)
		input = append(input,
			schemas.ResponsesMessage{Role: &user, Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("Read the file.")}},
			schemas.ResponsesMessage{Role: &system, Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{
				{Type: schemas.ResponsesInputMessageContentBlockTypeText, Text: schemas.Ptr("The date is 2026-11-18.")},
			}}},
			schemas.ResponsesMessage{Type: &functionCall, ResponsesToolMessage: &schemas.ResponsesToolMessage{
				CallID: schemas.Ptr(callID), Name: schemas.Ptr("read"), Arguments: schemas.Ptr("{}"),
			}},
			schemas.ResponsesMessage{Type: &functionCallOutput, ResponsesToolMessage: &schemas.ResponsesToolMessage{
				CallID: schemas.Ptr(callID), Output: &schemas.ResponsesToolMessageOutputStruct{ResponsesToolCallOutputStr: schemas.Ptr("ok")},
			}},
		)
	}
	for name, req := range map[string]*schemas.BifrostResponsesRequest{
		"native": {Provider: schemas.Bedrock, Model: "us.anthropic.claude-opus-5-5", Input: input},
		"inline": {Provider: schemas.Anthropic, Model: "claude-opus-4-6", Input: input},
	} {
		b.Run(name, func(b *testing.B) {
			ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
			b.ReportAllocs()
			for b.Loop() {
				if _, err := ToAnthropicResponsesRequest(ctx, req); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestSearchToolVersionRoundTrip(t *testing.T) {
	for _, version := range []AnthropicToolType{
		AnthropicToolTypeWebSearch20250305, AnthropicToolTypeWebSearch20260209,
		AnthropicToolTypeWebFetch20250910, AnthropicToolTypeWebFetch20260209,
		AnthropicToolTypeWebFetch20260309, AnthropicToolTypeWebFetch20260318,
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", version, stream), func(t *testing.T) {
				name := "web_search"
				if strings.HasPrefix(string(version), "web_fetch_") {
					name = "web_fetch"
				}
				request := &AnthropicMessageRequest{
					Model: "claude-sonnet-4-6", MaxTokens: 32, Stream: &stream,
					Tools: []AnthropicTool{{Type: &version, Name: name}},
				}
				neutral := request.ToBifrostResponsesRequest(nil)
				neutral.Provider = schemas.Anthropic
				out, err := ToAnthropicResponsesRequest(nil, neutral)
				if err != nil {
					t.Fatal(err)
				}
				if len(out.Tools) != 1 || out.Tools[0].Type == nil {
					t.Fatalf("tools = %+v", out.Tools)
				}
				if got := *out.Tools[0].Type; got != version {
					t.Errorf("tool version = %s, want %s", got, version)
				}
			})
		}
	}
}

func BenchmarkSearchToolVersionConversion(b *testing.B) {
	caps := schemas.ResolveModelCaps(schemas.Anthropic, "claude-sonnet-4-6")
	b.Run("neutral", func(b *testing.B) {
		tool := &schemas.ResponsesTool{Type: schemas.ResponsesToolTypeWebSearch}
		b.ReportAllocs()
		for b.Loop() {
			_ = convertBifrostToolToAnthropic(caps, tool, schemas.Anthropic, false)
		}
	})
	b.Run("roundtrip", func(b *testing.B) {
		tool := &AnthropicTool{Type: schemas.Ptr(AnthropicToolTypeWebSearch20250305), Name: "web_search"}
		b.ReportAllocs()
		for b.Loop() {
			neutral := convertAnthropicToolToBifrost(tool)
			_ = convertBifrostToolToAnthropic(caps, neutral, schemas.Anthropic, false)
		}
	})
}

func TestSearchToolVersionDefaultsAndOpenAIWire(t *testing.T) {
	caps := schemas.ResolveModelCaps(schemas.Anthropic, "claude-sonnet-4-6")
	for _, tool := range []schemas.ResponsesTool{
		{Type: schemas.ResponsesToolTypeWebSearch},
		{Type: schemas.ResponsesToolTypeWebSearch, ResponsesToolWebSearch: &schemas.ResponsesToolWebSearch{Version: schemas.Ptr("")}},
		{Type: schemas.ResponsesToolTypeWebFetch},
		{Type: schemas.ResponsesToolTypeWebFetch, ResponsesToolWebFetch: &schemas.ResponsesToolWebFetch{Version: schemas.Ptr("")}},
	} {
		got := convertBifrostToolToAnthropic(caps, &tool, schemas.Anthropic, false)
		want := AnthropicToolTypeWebSearch20260209
		if tool.Type == schemas.ResponsesToolTypeWebFetch {
			want = AnthropicToolTypeWebFetch20260309
		}
		if got == nil || got.Type == nil || *got.Type != want {
			t.Errorf("default %s = %+v, want %s", tool.Type, got, want)
		}
	}
	tool := convertAnthropicToolToBifrost(&AnthropicTool{Type: schemas.Ptr(AnthropicToolTypeWebSearch20250305), Name: "web_search"})
	// Persisting the neutral shape must retain the version, including SDK/Responses input.
	encoded, err := json.Marshal(tool)
	if err != nil {
		t.Fatal(err)
	}
	var restored schemas.ResponsesTool
	if err := json.Unmarshal(encoded, &restored); err != nil {
		t.Fatal(err)
	}
	if restored.ResponsesToolWebSearch == nil || restored.ResponsesToolWebSearch.Version == nil || *restored.ResponsesToolWebSearch.Version != string(AnthropicToolTypeWebSearch20250305) {
		t.Fatalf("version lost: %s", encoded)
	}
	request := &schemas.BifrostResponsesRequest{Provider: schemas.OpenAI, Model: "gpt-4o-mini", Input: makeSimpleInput("hello"), Params: &schemas.ResponsesParameters{Tools: []schemas.ResponsesTool{restored}}}
	for _, direct := range []bool{false, true} {
		out := openai.ToOpenAIResponsesRequest(nil, request)
		if direct {
			out.Tools = request.Params.Tools
		} // The serializer also accepts SDK-built requests directly.
		body, err := json.Marshal(out)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(body), "web_search_version") {
			t.Errorf("Anthropic version leaked to OpenAI: %s", body)
		}
		if !strings.Contains(string(body), `"type":"web_search"`) {
			t.Errorf("web search dropped: %s", body)
		}
	}
	if restored.ResponsesToolWebSearch.Version == nil {
		t.Fatal("OpenAI conversion mutated the caller's tool")
	}
}

// The neutral /v1/responses route reaches the same model gates as chat: on Haiku
// 5.5 reasoning.effort becomes adaptive thinking plus output_config.effort, and
// temperature/top_p are dropped rather than forwarded into a 400.
func TestToAnthropicResponsesRequest_Haiku55_EffortAndSampling(t *testing.T) {
	temp, topP := 0.0, 0.9
	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()

	out, err := ToAnthropicResponsesRequest(ctx, &schemas.BifrostResponsesRequest{
		Provider: schemas.Anthropic,
		Model:    "claude-haiku-5-5",
		Input:    makeSimpleInput("think"),
		Params: &schemas.ResponsesParameters{
			MaxOutputTokens: new(8192),
			Temperature:     &temp,
			TopP:            &topP,
			Reasoning:       &schemas.ResponsesParametersReasoning{Effort: new("xhigh")},
		},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if out.Thinking == nil || out.Thinking.Type != "adaptive" || out.Thinking.BudgetTokens != nil {
		t.Errorf("thinking = %+v, want adaptive without budget_tokens", out.Thinking)
	}
	if out.OutputConfig == nil || out.OutputConfig.Effort == nil || *out.OutputConfig.Effort != "xhigh" {
		t.Errorf("output_config = %+v, want effort \"xhigh\"", out.OutputConfig)
	}
	if out.Temperature != nil || out.TopP != nil {
		t.Errorf("sampling forwarded: temperature=%v top_p=%v", out.Temperature, out.TopP)
	}
}

// The Responses converter resolves a custom provider to its base the same way.
func TestToAnthropicResponsesRequest_CustomProviderUsesBaseProviderRow(t *testing.T) {
	const model = "claude-datasheet-only-test"
	yes, no := true, false
	setOverride(t, model, schemas.ModelCapabilities{SupportsAdaptiveThinking: &yes, SupportsNativeEffort: &yes, SupportsSamplingParams: &no})

	temp := 0.0
	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()
	ctx.SetValue(schemas.BifrostContextKeyBaseProviderType, schemas.Anthropic)

	out, err := ToAnthropicResponsesRequest(ctx, &schemas.BifrostResponsesRequest{
		Provider: schemas.ModelProvider("my-claude"),
		Model:    model,
		Input:    makeSimpleInput("think"),
		Params: &schemas.ResponsesParameters{
			MaxOutputTokens: new(8192),
			Temperature:     &temp,
			Reasoning:       &schemas.ResponsesParametersReasoning{Effort: new("medium")},
		},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if out.Thinking == nil || out.Thinking.Type != "adaptive" {
		t.Errorf("thinking = %+v, want adaptive from the base provider's row", out.Thinking)
	}
	if out.OutputConfig == nil || out.OutputConfig.Effort == nil || *out.OutputConfig.Effort != "medium" {
		t.Errorf("output_config = %+v, want effort \"medium\"", out.OutputConfig)
	}
	if out.Temperature != nil {
		t.Errorf("temperature forwarded: %v", *out.Temperature)
	}
}

// openAIBreakpointTurn is a /v1/responses body as an OpenAI SDK client sends it, with
// prompt_cache_breakpoint on a developer block and inside a function_call_output.
const openAIBreakpointTurn = `[
	{"role":"developer","content":[{"type":"input_text","text":"stable system","prompt_cache_breakpoint":{"mode":"explicit","ttl":"12h"}}]},
	{"role":"user","content":[{"type":"input_text","text":"weather in paris?"}]},
	{"type":"function_call","call_id":"call_1","name":"get_weather","arguments":"{}"},
	{"type":"function_call_output","call_id":"call_1","output":[{"type":"input_text","text":"18C","prompt_cache_breakpoint":{"mode":"explicit"}}]}
]`

// TestToAnthropicResponsesRequest_PromptCacheBreakpointBecomesCacheControl pins the
// OpenAI -> Anthropic half of breakpoint translation on /v1/responses.
func TestToAnthropicResponsesRequest_PromptCacheBreakpointBecomesCacheControl(t *testing.T) {
	var input []schemas.ResponsesMessage
	if err := sonic.Unmarshal([]byte(openAIBreakpointTurn), &input); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
	result, err := ToAnthropicResponsesRequest(ctx, &schemas.BifrostResponsesRequest{
		Provider: schemas.Anthropic,
		Model:    "claude-sonnet-4-6",
		Input:    input,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result.System == nil || len(result.System.ContentBlocks) != 1 {
		t.Fatalf("expected one system block, got %+v", result.System)
	}
	cc := result.System.ContentBlocks[0].CacheControl
	if cc == nil || cc.Type != schemas.CacheControlTypeEphemeral {
		t.Fatalf("developer breakpoint must become cache_control ephemeral, got %+v", cc)
	}
	if cc.TTL != nil {
		t.Errorf("a 12h breakpoint has no cache_control equivalent and must fall back to the default lifetime, got ttl %q", *cc.TTL)
	}

	var toolResult *AnthropicContentBlock
	for i := range result.Messages {
		for j := range result.Messages[i].Content.ContentBlocks {
			block := &result.Messages[i].Content.ContentBlocks[j]
			if block.Type == AnthropicContentBlockTypeToolResult {
				toolResult = block
			} else if block.CacheControl != nil {
				t.Errorf("unmarked block %q gained cache_control", block.Type)
			}
		}
	}
	if toolResult == nil {
		t.Fatal("expected a tool_result block")
	}
	if toolResult.CacheControl == nil || toolResult.CacheControl.Type != schemas.CacheControlTypeEphemeral {
		t.Fatalf("function_call_output breakpoint must become tool_result.cache_control, got %+v", toolResult.CacheControl)
	}
	if toolResult.Content != nil {
		for _, nested := range toolResult.Content.ContentBlocks {
			if nested.CacheControl != nil {
				t.Error("Anthropic rejects cache_control inside tool_result.content")
			}
		}
	}

	if input[0].Content.ContentBlocks[0].CacheControl != nil || input[3].CacheControl != nil {
		t.Error("the caller's input was mutated; fallbacks reuse it")
	}
	if input[0].Content.ContentBlocks[0].PromptCacheBreakpoint == nil {
		t.Error("the caller's breakpoint was removed from the shared input")
	}
}

// TestToAnthropicResponsesRequest_PromptCacheBreakpointBudget pins that translated
// breakpoints only spend the slots the caller's own cache_control markers leave, so the
// clamp never drops a caller marker to make room for one.
func TestToAnthropicResponsesRequest_PromptCacheBreakpointBudget(t *testing.T) {
	breakpoint := &schemas.PromptCacheBreakpoint{Mode: schemas.Ptr("explicit")}
	ephemeral := func() *schemas.CacheControl { return &schemas.CacheControl{Type: schemas.CacheControlTypeEphemeral} }
	userBlock := func(text string, cc *schemas.CacheControl, bp *schemas.PromptCacheBreakpoint) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{
			Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{{
				Type: schemas.ResponsesInputMessageContentBlockTypeText, Text: schemas.Ptr(text),
				CacheControl: cc, PromptCacheBreakpoint: bp,
			}}},
		}
	}
	assistant := func(text string) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{
			Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
			Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr(text)},
		}
	}
	marked := func(req *AnthropicMessageRequest) []string {
		var out []string
		for _, m := range req.Messages {
			for _, b := range m.Content.ContentBlocks {
				if b.CacheControl != nil && b.Text != nil {
					out = append(out, *b.Text)
				}
			}
		}
		return out
	}
	convert := func(input []schemas.ResponsesMessage) *AnthropicMessageRequest {
		ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
		result, err := ToAnthropicResponsesRequest(ctx, &schemas.BifrostResponsesRequest{
			Provider: schemas.Anthropic, Model: "claude-sonnet-4-6", Input: input,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		return result
	}

	t.Run("caller markers fill the cap", func(t *testing.T) {
		got := marked(convert([]schemas.ResponsesMessage{
			userBlock("c1", ephemeral(), nil), assistant("a"),
			userBlock("c2", ephemeral(), nil), assistant("a"),
			userBlock("c3", ephemeral(), nil), assistant("a"),
			userBlock("c4", ephemeral(), nil), assistant("a"),
			userBlock("bp", nil, breakpoint),
		}))
		if !slices.Equal(got, []string{"c1", "c2", "c3", "c4"}) {
			t.Errorf("caller cache_control markers must survive untouched, got %v", got)
		}
	})

	t.Run("over budget keeps the latest breakpoints", func(t *testing.T) {
		got := marked(convert([]schemas.ResponsesMessage{
			userBlock("c1", ephemeral(), nil), assistant("a"),
			userBlock("b1", nil, breakpoint), assistant("a"),
			userBlock("b2", nil, breakpoint), assistant("a"),
			userBlock("b3", nil, breakpoint), assistant("a"),
			userBlock("b4", nil, breakpoint),
		}))
		if !slices.Equal(got, []string{"c1", "b2", "b3", "b4"}) {
			t.Errorf("want the caller marker plus the three latest breakpoints, got %v", got)
		}
	})

	t.Run("cache_control on the same block wins", func(t *testing.T) {
		ttl := "1h"
		result := convert([]schemas.ResponsesMessage{
			userBlock("both", &schemas.CacheControl{Type: schemas.CacheControlTypeEphemeral, TTL: &ttl}, breakpoint),
		})
		cc := result.Messages[0].Content.ContentBlocks[0].CacheControl
		if cc == nil || cc.TTL == nil || *cc.TTL != "1h" {
			t.Errorf("the caller's cache_control (ttl 1h) must win over the breakpoint, got %+v", cc)
		}
	})

	t.Run("non-explicit mode is ignored", func(t *testing.T) {
		got := marked(convert([]schemas.ResponsesMessage{
			userBlock("implicit", nil, &schemas.PromptCacheBreakpoint{Mode: schemas.Ptr("implicit")}),
		}))
		if len(got) != 0 {
			t.Errorf("only mode explicit is a breakpoint, got markers on %v", got)
		}
	})
}

// Same contract as the chat path (see
// TestBuildAnthropicChatRequestBody_InvalidToolArgumentsReplayAsEmptyObject):
// a function_call input item with invalid arguments replays as {} instead of
// failing the request marshal with a 500.
func TestBuildAnthropicResponsesRequestBody_InvalidFunctionCallArgumentsReplayAsEmptyObject(t *testing.T) {
	cases := map[string]struct{ arguments, wantInput string }{
		"valid keeps keys": {`{"z": 1, "a": {"b": true}}`, `{"z":1,"a":{"b":true}}`},
	}
	for name, arguments := range invalidToolArgumentCases {
		cases[name] = struct{ arguments, wantInput string }{arguments, `{}`}
	}

	for _, provider := range []schemas.ModelProvider{schemas.Anthropic, schemas.Bedrock} {
		for name, tc := range cases {
			t.Run(string(provider)+"/"+name, func(t *testing.T) {
				input := append(makeSimpleInput("find my notes"),
					schemas.ResponsesMessage{
						Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
						ResponsesToolMessage: &schemas.ResponsesToolMessage{
							CallID:    schemas.Ptr("call_1"),
							Name:      schemas.Ptr("memory_search"),
							Arguments: schemas.Ptr(tc.arguments),
						},
					},
					schemas.ResponsesMessage{
						Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput),
						ResponsesToolMessage: &schemas.ResponsesToolMessage{
							CallID: schemas.Ptr("call_1"),
							Output: &schemas.ResponsesToolMessageOutputStruct{ResponsesToolCallOutputStr: schemas.Ptr("Error: arguments were not valid JSON, tool not called.")},
						},
					},
				)
				req := &schemas.BifrostResponsesRequest{
					Provider: provider,
					Model:    "claude-sonnet-4-6",
					Input:    input,
					Params:   &schemas.ResponsesParameters{MaxOutputTokens: schemas.Ptr(1024)},
				}
				ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
				body, bifrostErr := BuildAnthropicResponsesRequestBody(ctx, req, AnthropicRequestBuildConfig{Provider: provider, Model: req.Model})
				if bifrostErr != nil {
					t.Fatalf("build failed: %+v", bifrostErr.Error)
				}
				if got := toolUseInputsFromBody(t, body); !slices.Equal(got, []string{tc.wantInput}) {
					t.Errorf("tool_use inputs = %v, want [%s]", got, tc.wantInput)
				}
			})
		}
	}
}

// TestMCPToolBlocksDroppedOnChatFallback pins #9721: an Anthropic Messages request whose
// history holds mcp_tool_use / mcp_tool_result (or server web_search) blocks, routed to a
// chat-only (OpenAI-compatible) provider, must not produce a roleless chat message. The
// server-tool turns have no chat rendering, so only the plain user text survives.
func TestMCPToolBlocksDroppedOnChatFallback(t *testing.T) {
	var req AnthropicMessageRequest
	if err := schemas.Unmarshal([]byte(`{
		"model": "deepseek/deepseek-flash",
		"max_tokens": 30,
		"messages": [
			{"role": "user", "content": "look"},
			{"role": "assistant", "content": [
				{"type": "mcp_tool_use", "id": "call_1", "name": "analyze_image",
				 "input": {"prompt": "desc"}, "server_name": "4_5v_mcp"}
			]},
			{"role": "user", "content": [
				{"type": "mcp_tool_result", "tool_use_id": "call_1",
				 "content": [{"type": "text", "text": "a red pixel"}]}
			]},
			{"role": "assistant", "content": [
				{"type": "server_tool_use", "id": "srvtoolu_1", "name": "web_search", "input": {"query": "red pixel"}},
				{"type": "web_search_tool_result", "tool_use_id": "srvtoolu_1", "content": [
					{"type": "web_search_result", "url": "https://example.org", "title": "Pixels", "encrypted_content": "abc"}
				]}
			]},
			{"role": "user", "content": "reply OK"}
		]
	}`), &req); err != nil {
		t.Fatalf("unmarshal request: %v", err)
	}

	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()

	chatReq := req.ToBifrostResponsesRequest(ctx).ToChatRequest()
	if chatReq == nil {
		t.Fatal("ToChatRequest returned nil")
	}
	want := []string{"look", "reply OK"}
	if len(chatReq.Input) != len(want) {
		t.Fatalf("expected %d chat messages, got %d: %+v", len(want), len(chatReq.Input), chatReq.Input)
	}
	for i, msg := range chatReq.Input {
		if msg.Role != schemas.ChatMessageRoleUser {
			t.Fatalf("chat message %d role = %q, want user: %+v", i, msg.Role, msg)
		}
		if msg.Content == nil || msg.Content.ContentStr == nil || *msg.Content.ContentStr != want[i] {
			t.Fatalf("chat message %d content = %+v, want %q", i, msg.Content, want[i])
		}
	}
}

// allowed_tools on /v1/responses has to reach Anthropic the way the chat path sends it: the
// declarations narrowed to the allowed names, and the mode mapped onto auto/any. It used to
// leave tool_choice.type empty, which Anthropic rejects with a 400.
func TestToAnthropicResponsesRequest_AllowedTools(t *testing.T) {
	allowed := func(mode string, tools ...schemas.ResponsesToolChoiceAllowedToolDef) *schemas.ResponsesToolChoice {
		return &schemas.ResponsesToolChoice{ResponsesToolChoiceStruct: &schemas.ResponsesToolChoiceStruct{
			Type:  schemas.ResponsesToolChoiceTypeAllowedTools,
			Mode:  schemas.Ptr(mode),
			Tools: tools,
		}}
	}
	function := func(name string) schemas.ResponsesToolChoiceAllowedToolDef {
		return schemas.ResponsesToolChoiceAllowedToolDef{Type: "function", Name: schemas.Ptr(name)}
	}
	custom := func(name string) schemas.ResponsesToolChoiceAllowedToolDef {
		return schemas.ResponsesToolChoiceAllowedToolDef{Type: "custom", Name: schemas.Ptr(name)}
	}
	mcp := func(label string, name *string) schemas.ResponsesToolChoiceAllowedToolDef {
		return schemas.ResponsesToolChoiceAllowedToolDef{Type: "mcp", ServerLabel: schemas.Ptr(label), Name: name}
	}
	mcpTool := schemas.ResponsesTool{Type: schemas.ResponsesToolTypeMCP, ResponsesToolMCP: &schemas.ResponsesToolMCP{
		ServerLabel: "docs", ServerURL: schemas.Ptr("https://mcp.example.com/sse"),
	}}
	cases := []struct {
		name       string
		provider   schemas.ModelProvider
		model      string
		text       *schemas.ResponsesTextConfig
		withMCP    bool
		toolChoice *schemas.ResponsesToolChoice
		wantType   string // "" means no tool_choice is sent
		wantTools  []string
	}{
		{name: "required narrows to the allowed function", toolChoice: allowed("required", function("tool_a")), wantType: "any", wantTools: []string{"tool_a"}},
		{name: "auto does not force a call", toolChoice: allowed("auto", function("tool_a")), wantType: "auto", wantTools: []string{"tool_a"}},
		{name: "a custom tool is matched by name", toolChoice: allowed("required", custom("code_exec")), wantType: "any", wantTools: []string{"code_exec"}},
		{name: "unknown names permit nothing", toolChoice: allowed("required", function("not_declared")), wantType: "none", wantTools: []string{}},
		{name: "a model rejecting forced choices still gets the narrowed tools", model: "claude-fable-5-1",
			toolChoice: allowed("required", function("tool_a")), wantType: "", wantTools: []string{"tool_a"}},
		{name: "a model rejecting forced choices still gets none when nothing is allowed", model: "claude-fable-5-1",
			toolChoice: allowed("required", function("not_declared")), wantType: "none", wantTools: []string{}},
		{name: "an mcp-only selection drops every function tool", withMCP: true,
			toolChoice: allowed("required", mcp("docs", nil)), wantType: "any", wantTools: []string{"mcp:docs"}},
		{name: "an mcp selector naming one of its tools is not read as a function name", withMCP: true,
			toolChoice: allowed("auto", mcp("docs", schemas.Ptr("search"))), wantType: "auto", wantTools: []string{"mcp:docs"}},
		{name: "the synthetic structured-output tool survives the narrowing", provider: schemas.Vertex, model: "claude-sonnet-4-6",
			text: makeResponsesTextFormat("pick"), toolChoice: allowed("required", function("tool_a")), wantType: "any",
			wantTools: []string{"bf_so_pick", "tool_a"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			provider, model := tc.provider, tc.model
			if provider == "" {
				provider = schemas.Anthropic
			}
			if model == "" {
				model = "claude-haiku-4-5"
			}
			tools := []schemas.ResponsesTool{
				{Type: schemas.ResponsesToolTypeFunction, Name: schemas.Ptr("tool_a")},
				{Type: schemas.ResponsesToolTypeFunction, Name: schemas.Ptr("tool_b")},
				{Type: schemas.ResponsesToolTypeCustom, Name: schemas.Ptr("code_exec")},
			}
			if tc.withMCP {
				tools = append(tools, mcpTool)
			}
			req := &schemas.BifrostResponsesRequest{
				Provider: provider,
				Model:    model,
				Input: []schemas.ResponsesMessage{{
					Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
					Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("Run the code.")},
				}},
				Params: &schemas.ResponsesParameters{ToolChoice: tc.toolChoice, Tools: tools, Text: tc.text},
			}
			result, err := ToAnthropicResponsesRequest(schemas.NewBifrostContext(nil, time.Time{}), req)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			gotType := ""
			if result.ToolChoice != nil {
				gotType = result.ToolChoice.Type
			}
			if gotType != tc.wantType {
				t.Fatalf("tool_choice = %+v, want type %q", result.ToolChoice, tc.wantType)
			}
			got := []string{}
			for _, tool := range result.Tools {
				if tool.MCPToolset != nil {
					got = append(got, "mcp:"+tool.MCPToolset.MCPServerName)
					continue
				}
				got = append(got, tool.Name)
			}
			if !slices.Equal(got, tc.wantTools) {
				t.Fatalf("tools = %v, want %v", got, tc.wantTools)
			}
		})
	}
}

func TestAnthropicResponsesItemIDsFitOpenAIReplay(t *testing.T) {
	messageID := "msg_" + strings.Repeat("a", 57)
	seen := map[string]bool{}
	for _, kind := range []string{"item", "reasoning"} {
		for _, index := range []int{0, 1, 100} {
			id := anthropicResponsesItemID(&messageID, kind, index)
			if len(id) > 64 || seen[id] || id != anthropicResponsesItemID(&messageID, kind, index) {
				t.Fatalf("expected a bounded, stable, distinct %s ID, got %q", kind, id)
			}
			seen[id] = true
		}
	}
	short := "msg_01"
	if got := anthropicResponsesItemID(&short, "item", 0); got != "msg_msg_01_item_0" {
		t.Fatalf("short ID changed: %q", got)
	}
}

func BenchmarkAnthropicResponsesItemID(b *testing.B) {
	for _, id := range []string{"msg_01", "msg_" + strings.Repeat("a", 57)} {
		b.Run(fmt.Sprintf("length_%d", len(id)), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				anthropicResponsesItemID(&id, "item", 0)
			}
		})
	}
}

func TestAnthropicLongMessageIDStaysStableAcrossStreamEvents(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	state := AcquireAnthropicResponsesStreamState()
	defer ReleaseAnthropicResponsesStreamState(state)
	messageID := "msg_" + strings.Repeat("a", 57)
	frames := []string{
		`{"type":"message_start","message":{"id":"` + messageID + `","role":"assistant","model":"claude-sonnet-4-6","content":[],"usage":{"input_tokens":20,"output_tokens":1}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hello"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":4}}`,
		`{"type":"message_stop"}`,
	}
	want := anthropicResponsesItemID(&messageID, "item", 0)
	var added, delta, done bool
	sequence := 0
	for _, frame := range frames {
		var chunk AnthropicStreamEvent
		if err := sonic.Unmarshal([]byte(frame), &chunk); err != nil {
			t.Fatal(err)
		}
		events, err, _ := chunk.ToBifrostResponsesStream(ctx, sequence, state)
		if err != nil {
			t.Fatal(err)
		}
		sequence += len(events)
		for _, event := range events {
			switch event.Type {
			case schemas.ResponsesStreamResponseTypeOutputItemAdded:
				added = event.Item != nil && event.Item.ID != nil && *event.Item.ID == want
			case schemas.ResponsesStreamResponseTypeOutputTextDelta:
				delta = event.ItemID != nil && *event.ItemID == want
			case schemas.ResponsesStreamResponseTypeOutputItemDone:
				done = event.Item != nil && event.Item.ID != nil && *event.Item.ID == want
			}
		}
	}
	if !added || !delta || !done {
		t.Fatalf("expected the same bounded ID in added, delta, and done events, got %t, %t, %t", added, delta, done)
	}
}

// TestUserMessageBetweenParallelToolResultsFollowsTheResults checks a Responses input where a user message
// sits between the outputs of one assistant turn's parallel tool calls (a client that attaches a file read by
// the first call). Anthropic requires every tool_use of a turn to be answered in the very next user message,
// so all of the turn's tool_result blocks must lead that message and the user content must come after them.
func TestUserMessageBetweenParallelToolResultsFollowsTheResults(t *testing.T) {
	t.Parallel()
	call := func(id string) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{
			Type: new(schemas.ResponsesMessageTypeFunctionCall),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{
				CallID: new(id), Name: new("read_file"), Arguments: new(`{"file_path":"` + id + `"}`),
			},
		}
	}
	output := func(id, text string) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{
			Type: new(schemas.ResponsesMessageTypeFunctionCallOutput),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{
				CallID: new(id),
				Output: &schemas.ResponsesToolMessageOutputStruct{ResponsesToolCallOutputStr: new(text)},
			},
		}
	}
	computerCall := func(id string) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{
			Type:                 new(schemas.ResponsesMessageTypeComputerCall),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{CallID: new(id)},
		}
	}
	computerOutput := func(id string) schemas.ResponsesMessage {
		out := output(id, "screenshot taken")
		out.Type = new(schemas.ResponsesMessageTypeComputerCallOutput)
		return out
	}
	user := func(text string) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{
			Type: new(schemas.ResponsesMessageTypeMessage),
			Role: new(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{
				{Type: schemas.ResponsesInputMessageContentBlockTypeText, Text: new(text)},
			}},
		}
	}
	noRole := func(text string) schemas.ResponsesMessage {
		msg := user(text)
		msg.Role = nil
		return msg
	}
	reasoning := schemas.ResponsesMessage{
		Type: new(schemas.ResponsesMessageTypeReasoning),
		Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{
			{Type: schemas.ResponsesOutputMessageContentTypeReasoning, Text: new("Both files are needed."), Signature: new("sig-1")},
		}},
	}

	for _, tc := range []struct {
		name         string
		input        []schemas.ResponsesMessage
		wantThinking bool
	}{
		{name: "function outputs", input: []schemas.ResponsesMessage{
			user("read both files"), call("toolu_a"), call("toolu_b"),
			output("toolu_a", "Binary content provided (1 item(s))."), user("attached file content"), output("toolu_b", "notes"),
		}},
		{name: "computer outputs", input: []schemas.ResponsesMessage{
			user("click twice"), computerCall("toolu_a"), computerCall("toolu_b"),
			computerOutput("toolu_a"), user("attached file content"), computerOutput("toolu_b"),
		}},
		{name: "call ids the tool_use id sanitizer rewrites", input: []schemas.ResponsesMessage{
			user("read both files"), call("call/a"), call("call/b"),
			output("call/a", "Binary content provided (1 item(s))."), user("attached file content"), output("call/b", "notes"),
		}},
		{name: "user message with no role", input: []schemas.ResponsesMessage{
			user("read both files"), call("toolu_a"), call("toolu_b"),
			output("toolu_a", "Binary content provided (1 item(s))."), noRole("attached file content"), output("toolu_b", "notes"),
		}},
		{name: "reasoning after the calls is kept", wantThinking: true, input: []schemas.ResponsesMessage{
			user("read both files"), call("toolu_a"), call("toolu_b"), reasoning,
			output("toolu_a", "Binary content provided (1 item(s))."), user("attached file content"), output("toolu_b", "notes"),
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
			defer cancel()
			msgs, _ := ConvertBifrostMessagesToAnthropicMessages(ctx, tc.input, true, schemas.ResolveModelCaps(schemas.Anthropic, "claude-sonnet-4-5"))
			wire, _ := sonic.Marshal(msgs)

			turn := -1
			var callIDs []string
			for i, m := range msgs {
				for _, b := range m.Content.ContentBlocks {
					if b.Type == AnthropicContentBlockTypeToolUse && b.ID != nil {
						turn = i
						callIDs = append(callIDs, *b.ID)
					}
				}
			}
			if len(callIDs) != 2 || turn+1 >= len(msgs) {
				t.Fatalf("expected one assistant turn with two tool_use blocks followed by a user message, got %s", wire)
			}
			next := msgs[turn+1]
			if next.Role != AnthropicMessageRoleUser {
				t.Fatalf("message after the tool_use turn has role %s: %s", next.Role, wire)
			}
			answered := map[string]bool{}
			sawOther := false
			for _, b := range next.Content.ContentBlocks {
				if b.Type == AnthropicContentBlockTypeToolResult && b.ToolUseID != nil {
					if sawOther {
						t.Fatalf("tool_result %s follows other content in the answering message: %s", *b.ToolUseID, wire)
					}
					answered[*b.ToolUseID] = true
				} else {
					sawOther = true
				}
			}
			for _, id := range callIDs {
				if !answered[id] {
					t.Fatalf("tool_use %s is not answered in the next message: %s", id, wire)
				}
			}
			foundUser, foundThinking := false, false
			for _, m := range msgs[turn+1:] {
				for _, b := range m.Content.ContentBlocks {
					if m.Role == AnthropicMessageRoleUser && b.Text != nil && *b.Text == "attached file content" {
						foundUser = true
					}
					if m.Role == AnthropicMessageRoleAssistant && b.Type == AnthropicContentBlockTypeThinking &&
						b.Thinking != nil && *b.Thinking == "Both files are needed." && !foundUser {
						foundThinking = true
					}
				}
			}
			if !foundUser {
				t.Fatalf("the user message between the results was dropped: %s", wire)
			}
			if tc.wantThinking && !foundThinking {
				t.Fatalf("the reasoning item must reach the wire as an assistant thinking block ahead of the held user content: %s", wire)
			}
		})
	}
}

// BenchmarkToAnthropicResponsesRequest_ToolResultLookahead measures the lookahead that holds a user message
// arriving between one turn's parallel tool outputs. "completed" is the ordinary history, where every call is
// answered before the user speaks and the lookahead must cost nothing; "interleaved" holds a message every turn.
func BenchmarkToAnthropicResponsesRequest_ToolResultLookahead(b *testing.B) {
	user := schemas.ResponsesInputMessageRoleUser
	functionCall := schemas.ResponsesMessageTypeFunctionCall
	functionCallOutput := schemas.ResponsesMessageTypeFunctionCallOutput
	say := func(s string) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{Role: &user, Content: &schemas.ResponsesMessageContent{ContentStr: new(s)}}
	}
	call := func(id string) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{Type: &functionCall, ResponsesToolMessage: &schemas.ResponsesToolMessage{
			CallID: new(id), Name: new("read"), Arguments: new("{}"),
		}}
	}
	output := func(id string) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{Type: &functionCallOutput, ResponsesToolMessage: &schemas.ResponsesToolMessage{
			CallID: new(id), Output: &schemas.ResponsesToolMessageOutputStruct{ResponsesToolCallOutputStr: new("ok")},
		}}
	}
	const turns = 100
	completed := make([]schemas.ResponsesMessage, 0, turns*5)
	interleaved := make([]schemas.ResponsesMessage, 0, turns*6)
	for i := range turns {
		a, c := fmt.Sprintf("toolu_%d_a", i), fmt.Sprintf("toolu_%d_b", i)
		completed = append(completed, say("Read both files."), call(a), call(c), output(a), output(c))
		interleaved = append(interleaved, say("Read both files."), call(a), call(c), output(a), say("Attached file content."), output(c))
	}
	completed = append(completed, say("Thanks."))
	for _, bc := range []struct {
		name  string
		input []schemas.ResponsesMessage
	}{
		{"completed", completed},
		{"interleaved", interleaved},
	} {
		b.Run(bc.name, func(b *testing.B) {
			req := &schemas.BifrostResponsesRequest{Provider: schemas.Anthropic, Model: "claude-opus-4-6", Input: bc.input}
			ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
			b.ReportAllocs()
			for b.Loop() {
				if _, err := ToAnthropicResponsesRequest(ctx, req); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// TestToAnthropicResponsesRequest_PreservesExplicitEmptyRequired checks that an
// explicit required: [] reaches Anthropic on the /v1/responses route.
func TestToAnthropicResponsesRequest_PreservesExplicitEmptyRequired(t *testing.T) {
	var params schemas.ToolFunctionParameters
	if err := schemas.Unmarshal([]byte(`{"type":"object","properties":{},"required":[],"additionalProperties":false}`), &params); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()
	result, err := ToAnthropicResponsesRequest(ctx, &schemas.BifrostResponsesRequest{
		Provider: schemas.Anthropic,
		Model:    "claude-sonnet-4-20250514",
		Input: []schemas.ResponsesMessage{{
			Type:    schemas.Ptr(schemas.ResponsesMessageTypeMessage),
			Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("Take a screenshot.")},
		}},
		Params: &schemas.ResponsesParameters{
			Tools: []schemas.ResponsesTool{{
				Type:                  schemas.ResponsesToolTypeFunction,
				Name:                  schemas.Ptr("take_screenshot"),
				ResponsesToolFunction: &schemas.ResponsesToolFunction{Parameters: &params, Strict: schemas.Ptr(true)},
			}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Tools) != 1 {
		t.Fatalf("tools = %d, want 1", len(result.Tools))
	}
	out, err := schemas.MarshalSorted(result.Tools[0].InputSchema)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), `"required":[]`) {
		t.Fatalf("input_schema lost required: []: %s", out)
	}
}

// TestNeutralReasoningSnapshotCoversEveryField: native thinking restoration decides from a
// snapshot of the ingress reasoning whether a later layer (a plugin) changed it. A field left out
// of the copy or the comparison reads as unchanged, so the restore undoes an edit to it
// (BlockBinding was). Walks every field, so a field added later fails here by name.
func TestNeutralReasoningSnapshotCoversEveryField(t *testing.T) {
	typ := reflect.TypeOf(schemas.ResponsesParametersReasoning{})
	full := schemas.ResponsesParametersReasoning{}
	for i := range typ.NumField() {
		reflect.ValueOf(&full).Elem().Field(i).Set(reasoningFieldValue(t, typ.Field(i), 1))
	}
	snapshot := copyResponsesReasoning(&full)
	if !reflect.DeepEqual(*snapshot, full) {
		t.Fatalf("copyResponsesReasoning drops a field:\n got  %+v\n want %+v", *snapshot, full)
	}
	if !neutralReasoningUnchanged(snapshot, &full) {
		t.Fatal("an untouched reasoning must compare unchanged")
	}
	for i := range typ.NumField() {
		field := typ.Field(i)
		t.Run(field.Name, func(t *testing.T) {
			edited := full
			reflect.ValueOf(&edited).Elem().Field(i).Set(reasoningFieldValue(t, field, 2))
			if neutralReasoningUnchanged(snapshot, &edited) {
				t.Fatalf("an edit to %s compares unchanged, so the native restore would undo it", field.Name)
			}
		})
	}
	t.Run("an in-place edit after the snapshot", func(t *testing.T) {
		*full.BlockBinding.PrefixMismatchBehavior = "edited"
		if neutralReasoningUnchanged(snapshot, &full) {
			t.Fatal("the snapshot shares the binding with the live request, so an in-place edit reads as unchanged")
		}
	})
}

// reasoningFieldValue builds a set value for one ResponsesParametersReasoning field, different
// for each variant.
func reasoningFieldValue(t *testing.T, field reflect.StructField, variant int) reflect.Value {
	t.Helper()
	switch field.Type {
	case reflect.TypeOf((*string)(nil)):
		return reflect.ValueOf(new(fmt.Sprintf("%s-%d", field.Name, variant)))
	case reflect.TypeOf((*int)(nil)):
		return reflect.ValueOf(new(variant))
	case reflect.TypeOf((*schemas.ReasoningBlockBinding)(nil)):
		return reflect.ValueOf(&schemas.ReasoningBlockBinding{PrefixMismatchBehavior: new(fmt.Sprintf("binding-%d", variant))})
	case reflect.TypeOf((*schemas.ResponsesReasoningExperimental)(nil)):
		return reflect.ValueOf(&schemas.ResponsesReasoningExperimental{Persistent: &schemas.ResponsesReasoningPersistent{Deadline: new(fmt.Sprintf("deadline-%d", variant))}})
	}
	t.Fatalf("cannot fill %s (%s): add it here, to copyResponsesReasoning and to neutralReasoningUnchanged", field.Name, field.Type)
	return reflect.Value{}
}

// TestToAnthropicResponsesResponse_TrailingSignatureAfterText: a signature-only reasoning block that
// follows the answer's text with nothing after it is left out, so the answer ends in its text, as the stream
// drops it. One with more thinking or content after it, and one with no text before it, are kept in order.
func TestToAnthropicResponsesResponse_TrailingSignatureAfterText(t *testing.T) {
	cases := []struct {
		name    string
		content string
		want    string
	}{
		{
			name:    "a signature after the text is left out",
			content: `[{"type":"text","text":"Hello."},{"type":"redacted_thinking","data":"sig1"}]`,
			want:    "text",
		},
		{
			name:    "several signatures after the text are left out",
			content: `[{"type":"thinking","thinking":"th0 plan","signature":"sig0"},{"type":"text","text":"Hello."},{"type":"redacted_thinking","data":"sig1"},{"type":"redacted_thinking","data":"sig2"}]`,
			want:    "thinking:th0 plan,text",
		},
		{
			name:    "a signature followed by thinking stays",
			content: `[{"type":"text","text":"Part one."},{"type":"redacted_thinking","data":"sig1"},{"type":"thinking","thinking":"th2 plan part two","signature":"sig2"}]`,
			want:    "text,redacted_thinking,thinking:th2 plan part two",
		},
		{
			name:    "a signature with no text before it stays",
			content: `[{"type":"redacted_thinking","data":"sig1"}]`,
			want:    "redacted_thinking",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var resp AnthropicMessageResponse
			if err := json.Unmarshal([]byte(`{"id":"msg_01","type":"message","role":"assistant","model":"claude-sonnet-4-6",
"stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":10},"content":`+tc.content+`}`), &resp); err != nil {
				t.Fatalf("unmarshal response: %v", err)
			}
			ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
			defer cancel()
			back := ToAnthropicResponsesResponse(ctx, resp.ToBifrostResponsesResponse(ctx))
			if got := strings.Join(thinkingAwareBlockTypes(back.Content), ","); got != tc.want {
				t.Fatalf("/anthropic/v1/messages response content\n got: %s\nwant: %s", got, tc.want)
			}
		})
	}
}

// trailingReasoningAnswer is an answer whose text is followed by the given reasoning items.
func trailingReasoningAnswer(reasoning ...schemas.ResponsesMessage) *schemas.BifrostResponsesResponse {
	return &schemas.BifrostResponsesResponse{ID: schemas.Ptr("resp_1"), Model: "gpt-5", Output: append([]schemas.ResponsesMessage{{
		ID: schemas.Ptr("msg_1"), Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage), Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
		Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{{
			Type: schemas.ResponsesOutputMessageContentTypeText, Text: schemas.Ptr("Hello."),
		}}},
	}}, reasoning...)}
}

// reasoningItem is a reasoning item with the given encrypted content and, when summary is not empty, a visible
// summary.
func reasoningItem(id, summary, encrypted string) schemas.ResponsesMessage {
	reasoning := &schemas.ResponsesReasoning{Summary: []schemas.ResponsesReasoningSummary{}}
	if summary != "" {
		reasoning.Summary = append(reasoning.Summary, schemas.ResponsesReasoningSummary{Type: schemas.ResponsesReasoningContentBlockTypeSummaryText, Text: summary})
	}
	if encrypted != "" {
		reasoning.EncryptedContent = &encrypted
	}
	return schemas.ResponsesMessage{ID: &id, Type: schemas.Ptr(schemas.ResponsesMessageTypeReasoning), ResponsesReasoning: reasoning}
}

// TestTrailingReasoningEndsAlikeStreamedAndUnary: reasoning after the answer's text ends the answer the same
// way in the stream and in the unary answer. Encrypted content stays when its own item has a visible summary,
// and is left out when the item holds nothing else.
func TestTrailingReasoningEndsAlikeStreamedAndUnary(t *testing.T) {
	for _, tc := range []struct {
		name      string
		reasoning []schemas.ResponsesMessage
		late      bool // the first reasoning item's encrypted content is only in the stream's output_item.done
		want      string
	}{
		{"a summary with encrypted content", []schemas.ResponsesMessage{reasoningItem("rs_1", "plan", "enc1")}, false, "text,thinking,redacted_thinking"},
		{"encrypted content alone", []schemas.ResponsesMessage{reasoningItem("rs_1", "", "enc1")}, false, "text"},
		{"a summary with encrypted content, then encrypted content alone",
			[]schemas.ResponsesMessage{reasoningItem("rs_1", "plan", "enc1"), reasoningItem("rs_2", "", "enc2")}, false, "text,thinking,redacted_thinking"},
		{"a summary alone, then encrypted content alone",
			[]schemas.ResponsesMessage{reasoningItem("rs_1", "plan", ""), reasoningItem("rs_2", "", "enc2")}, false, "text,thinking"},
		{"encrypted content alone, then a summary with encrypted content",
			[]schemas.ResponsesMessage{reasoningItem("rs_1", "", "enc1"), reasoningItem("rs_2", "plan", "enc2")}, false, "text,redacted_thinking,thinking,redacted_thinking"},
		{"encrypted content alone at the end of its item", []schemas.ResponsesMessage{reasoningItem("rs_1", "", "enc1")}, true, "text"},
		{"encrypted content alone at the end of its item, then a summary with encrypted content",
			[]schemas.ResponsesMessage{reasoningItem("rs_1", "", "enc1"), reasoningItem("rs_2", "plan", "enc2")}, true, "text,redacted_thinking,thinking,redacted_thinking"},
		{"a summary with encrypted content at the end of its item", []schemas.ResponsesMessage{reasoningItem("rs_1", "plan", "enc1")}, true, "text,thinking,redacted_thinking"},
		{"neither", []schemas.ResponsesMessage{reasoningItem("rs_1", "", "")}, false, "text"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			answer := trailingReasoningAnswer(tc.reasoning...)
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			var unary []string
			for _, block := range ToAnthropicResponsesResponse(ctx, answer).Content {
				unary = append(unary, string(block.Type))
			}
			if got := strings.Join(unary, ","); got != tc.want {
				t.Errorf("unary blocks %s, want %s", got, tc.want)
			}

			streamCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			streamCtx.SetValue(schemas.BifrostContextKeyIntegrationType, "anthropic")
			var streamed []string
			send := func(event *schemas.BifrostResponsesStreamResponse) {
				for _, frame := range ToAnthropicResponsesStreamResponse(streamCtx, event) {
					if frame != nil && frame.Type == AnthropicStreamEventTypeContentBlockStart {
						streamed = append(streamed, string(frame.ContentBlock.Type))
					}
				}
			}
			for i := range answer.Output {
				item := &answer.Output[i]
				added := *item
				if tc.late && i == 1 {
					added = reasoningItem(*item.ID, "", "")
				}
				send(&schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeOutputItemAdded, OutputIndex: &i, ItemID: item.ID, Item: &added})
				if i == 0 {
					send(&schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeOutputTextDelta, OutputIndex: &i, ItemID: item.ID,
						ContentIndex: schemas.Ptr(0), Delta: schemas.Ptr("Hello.")})
				}
				send(&schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeOutputItemDone, OutputIndex: &i, ItemID: item.ID, Item: item})
			}
			send(&schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeCompleted, Response: answer})
			if got := strings.Join(streamed, ","); got != tc.want {
				t.Errorf("streamed blocks %s, want %s", got, tc.want)
			}
		})
	}
}

// BenchmarkToAnthropicResponsesResponse_TrailingReasoning measures a unary answer with no reasoning, with a
// signature-only item after its text, and with a summary and encrypted content after its text.
func BenchmarkToAnthropicResponsesResponse_TrailingReasoning(b *testing.B) {
	for _, bc := range []struct {
		name   string
		answer *schemas.BifrostResponsesResponse
	}{
		{"text_only", trailingReasoningAnswer()},
		{"signature_after_text", trailingReasoningAnswer(reasoningItem("rs_1", "", "enc1"))},
		{"summary_and_encrypted_after_text", trailingReasoningAnswer(reasoningItem("rs_1", "plan", "enc1"))},
	} {
		b.Run(bc.name, func(b *testing.B) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			b.ReportAllocs()
			for b.Loop() {
				ToAnthropicResponsesResponse(ctx, bc.answer)
			}
		})
	}
}

// stopReasonTestFunctionCall returns a completed get_weather function_call output item.
func stopReasonTestFunctionCall() schemas.ResponsesMessage {
	return schemas.ResponsesMessage{
		ID:   schemas.Ptr("call_1"),
		Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
		ResponsesToolMessage: &schemas.ResponsesToolMessage{
			CallID:    schemas.Ptr("call_1"),
			Name:      schemas.Ptr("get_weather"),
			Arguments: schemas.Ptr(`{"city":"Paris"}`),
		},
	}
}

// stopReasonTestSecondFunctionCall is a second client function call (call_2) with the
// same arguments as stopReasonTestFunctionCall, for turns carrying two calls.
func stopReasonTestSecondFunctionCall() schemas.ResponsesMessage {
	call := stopReasonTestFunctionCall()
	call.ID = schemas.Ptr("call_2")
	call.ResponsesToolMessage.CallID = schemas.Ptr("call_2")
	return call
}

// stopReasonTestText returns an assistant text output message with no tool call.
func stopReasonTestText() schemas.ResponsesMessage {
	return schemas.ResponsesMessage{
		ID:   schemas.Ptr("msg_1"),
		Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
		Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
		Content: &schemas.ResponsesMessageContent{
			ContentBlocks: []schemas.ResponsesMessageContentBlock{{
				Type: schemas.ResponsesOutputMessageContentTypeText,
				Text: schemas.Ptr("Let me check."),
			}},
		},
	}
}

// maxOutputTokensDetails returns incomplete_details for a max_output_tokens truncation.
func maxOutputTokensDetails() *schemas.ResponsesResponseIncompleteDetails {
	return &schemas.ResponsesResponseIncompleteDetails{Reason: schemas.ResponsesResponseIncompleteReasonMaxOutputTokens}
}

// TestToAnthropicResponsesResponse_ToolCallTurnReportsToolUse checks the non-streaming
// egress promotes a natural stop on a tool-call turn to tool_use while leaving
// truncation and pause_turn untouched.
func TestToAnthropicResponsesResponse_ToolCallTurnReportsToolUse(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		stopReason *string
		incomplete *schemas.ResponsesResponseIncompleteDetails
		output     []schemas.ResponsesMessage
		want       AnthropicStopReason
	}{
		{
			name:       "gemini-shaped: explicit stop with function call",
			stopReason: schemas.Ptr("stop"),
			output:     []schemas.ResponsesMessage{stopReasonTestText(), stopReasonTestFunctionCall()},
			want:       AnthropicStopReasonToolUse,
		},
		{
			name:   "openai-shaped: no stop reason with function call",
			output: []schemas.ResponsesMessage{stopReasonTestFunctionCall()},
			want:   AnthropicStopReasonToolUse,
		},
		{
			name:       "explicit stop without tool call stays end_turn",
			stopReason: schemas.Ptr("stop"),
			output:     []schemas.ResponsesMessage{stopReasonTestText()},
			want:       AnthropicStopReasonEndTurn,
		},
		{
			name:       "length with function call stays max_tokens",
			stopReason: schemas.Ptr("length"),
			output:     []schemas.ResponsesMessage{stopReasonTestFunctionCall()},
			want:       AnthropicStopReasonMaxTokens,
		},
		{
			name:       "incomplete max_output_tokens with function call stays max_tokens",
			incomplete: maxOutputTokensDetails(),
			output:     []schemas.ResponsesMessage{stopReasonTestFunctionCall()},
			want:       AnthropicStopReasonMaxTokens,
		},
		{
			name:       "pause_turn with function call is preserved",
			stopReason: schemas.Ptr(string(AnthropicStopReasonPauseTurn)),
			output:     []schemas.ResponsesMessage{stopReasonTestFunctionCall()},
			want:       AnthropicStopReasonPauseTurn,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
			defer cancel()

			result := ToAnthropicResponsesResponse(ctx, &schemas.BifrostResponsesResponse{
				ID:                schemas.Ptr("resp_1"),
				Model:             "gemini-2.5-pro",
				StopReason:        tt.stopReason,
				IncompleteDetails: tt.incomplete,
				Output:            tt.output,
			})
			if result.StopReason != tt.want {
				t.Errorf("stop_reason = %q, want %q", result.StopReason, tt.want)
			}
		})
	}
}

// TestToAnthropicResponsesStreamResponse_ToolCallTurnReportsToolUse checks the
// streaming message_delta reports tool_use when a tool_use block was streamed or the
// completed output carries a tool call, without overriding truncation. A call that
// reaches the client only on response.completed is delivered as a tool_use block
// before the message_delta, so a tool_use stop always has a block to dispatch, and a
// call that was already streamed is never repeated.
func TestToAnthropicResponsesStreamResponse_ToolCallTurnReportsToolUse(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		provider   schemas.ModelProvider
		streamTool bool // stream a function_call item before response.completed
		stopReason *string
		incomplete *schemas.ResponsesResponseIncompleteDetails
		output     []schemas.ResponsesMessage // Output carried on response.completed
		want       AnthropicStopReason
		wantBlocks int // tool_use content blocks the client receives
	}{
		{
			name:       "gemini-shaped: streamed function call, completed with stop",
			provider:   schemas.Gemini,
			streamTool: true,
			stopReason: schemas.Ptr("stop"),
			want:       AnthropicStopReasonToolUse,
			wantBlocks: 1,
		},
		{
			name:       "openai-shaped: streamed function call, completed without stop reason",
			provider:   schemas.OpenAI,
			streamTool: true,
			want:       AnthropicStopReasonToolUse,
			wantBlocks: 1,
		},
		{
			name:       "openai-shaped: function call only in completed output",
			provider:   schemas.OpenAI,
			output:     []schemas.ResponsesMessage{stopReasonTestFunctionCall()},
			want:       AnthropicStopReasonToolUse,
			wantBlocks: 1,
		},
		{
			name:       "streamed function call also on completed output is not repeated",
			provider:   schemas.OpenAI,
			streamTool: true,
			output:     []schemas.ResponsesMessage{stopReasonTestFunctionCall()},
			want:       AnthropicStopReasonToolUse,
			wantBlocks: 1,
		},
		{
			name:       "one streamed call plus a second only in completed output delivers both",
			provider:   schemas.OpenAI,
			streamTool: true,
			output:     []schemas.ResponsesMessage{stopReasonTestFunctionCall(), stopReasonTestSecondFunctionCall()},
			want:       AnthropicStopReasonToolUse,
			wantBlocks: 2,
		},
		{
			name:       "text-only turn stays end_turn",
			provider:   schemas.Gemini,
			stopReason: schemas.Ptr("stop"),
			output:     []schemas.ResponsesMessage{stopReasonTestText()},
			want:       AnthropicStopReasonEndTurn,
		},
		{
			name:       "length with streamed function call stays max_tokens",
			provider:   schemas.Gemini,
			streamTool: true,
			stopReason: schemas.Ptr("length"),
			want:       AnthropicStopReasonMaxTokens,
			wantBlocks: 1,
		},
		{
			name:       "incomplete max_output_tokens with streamed function call stays max_tokens",
			provider:   schemas.OpenAI,
			streamTool: true,
			incomplete: maxOutputTokensDetails(),
			want:       AnthropicStopReasonMaxTokens,
			wantBlocks: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			extra := schemas.BifrostResponseExtraFields{Provider: tt.provider}
			var frames []*schemas.BifrostResponsesStreamResponse
			if tt.streamTool {
				item := stopReasonTestFunctionCall()
				item.Arguments = nil
				frames = append(frames,
					&schemas.BifrostResponsesStreamResponse{
						Type:        schemas.ResponsesStreamResponseTypeOutputItemAdded,
						OutputIndex: schemas.Ptr(0),
						Item:        &item,
						ExtraFields: extra,
					},
					&schemas.BifrostResponsesStreamResponse{
						Type:        schemas.ResponsesStreamResponseTypeFunctionCallArgumentsDelta,
						OutputIndex: schemas.Ptr(0),
						ItemID:      item.ID,
						Delta:       schemas.Ptr(`{"city":"Paris"}`),
						ExtraFields: extra,
					},
					&schemas.BifrostResponsesStreamResponse{
						Type:        schemas.ResponsesStreamResponseTypeOutputItemDone,
						OutputIndex: schemas.Ptr(0),
						Item:        &item,
						ExtraFields: extra,
					},
				)
			}
			frames = append(frames, &schemas.BifrostResponsesStreamResponse{
				Type: schemas.ResponsesStreamResponseTypeCompleted,
				Response: &schemas.BifrostResponsesResponse{
					ID:                schemas.Ptr("resp_1"),
					StopReason:        tt.stopReason,
					IncompleteDetails: tt.incomplete,
					Output:            tt.output,
				},
				ExtraFields: extra,
			})

			var messageDelta *AnthropicStreamEvent
			toolBlocks := map[int]bool{}
			toolInput := map[int]string{}
			for _, event := range driveAnthropicEgress(t, frames) {
				if event == nil {
					continue
				}
				switch event.Type {
				case AnthropicStreamEventTypeMessageDelta:
					messageDelta = event
				case AnthropicStreamEventTypeContentBlockStart:
					if event.ContentBlock != nil && event.ContentBlock.Type == AnthropicContentBlockTypeToolUse && event.Index != nil {
						if messageDelta != nil {
							t.Errorf("tool_use block %d started after message_delta", *event.Index)
						}
						toolBlocks[*event.Index] = true
					}
				case AnthropicStreamEventTypeContentBlockDelta:
					if event.Index != nil && toolBlocks[*event.Index] && event.Delta != nil && event.Delta.PartialJSON != nil {
						toolInput[*event.Index] += *event.Delta.PartialJSON
					}
				}
			}
			if len(toolBlocks) != tt.wantBlocks {
				t.Errorf("tool_use blocks = %d, want %d", len(toolBlocks), tt.wantBlocks)
			}
			for idx := range toolBlocks {
				if toolInput[idx] != `{"city":"Paris"}` {
					t.Errorf("tool_use block %d input = %q, want the call's arguments", idx, toolInput[idx])
				}
			}
			if messageDelta == nil || messageDelta.Delta == nil || messageDelta.Delta.StopReason == nil {
				t.Fatalf("expected a message_delta carrying stop_reason, got %#v", messageDelta)
			}
			if got := *messageDelta.Delta.StopReason; got != tt.want {
				t.Errorf("stop_reason = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestToAnthropicResponsesStreamResponse_CompletedOnlyWebSearchIsSanitized checks that
// a WebSearch call delivered only on response.completed gets the same domain-filter
// sanitization as one streamed through output_item.done: Anthropic accepts
// allowed_domains or blocked_domains, never both.
func TestToAnthropicResponsesStreamResponse_CompletedOnlyWebSearchIsSanitized(t *testing.T) {
	t.Parallel()

	call := stopReasonTestFunctionCall()
	call.ResponsesToolMessage.Name = schemas.Ptr("WebSearch")
	call.ResponsesToolMessage.Arguments = schemas.Ptr(`{"query":"bifrost","allowed_domains":["example.com"],"blocked_domains":["spam.example"]}`)
	frames := []*schemas.BifrostResponsesStreamResponse{{
		Type: schemas.ResponsesStreamResponseTypeCompleted,
		Response: &schemas.BifrostResponsesResponse{
			ID:     schemas.Ptr("resp_1"),
			Output: []schemas.ResponsesMessage{call},
		},
		ExtraFields: schemas.BifrostResponseExtraFields{Provider: schemas.OpenAI},
	}}

	input := ""
	for _, event := range driveAnthropicEgress(t, frames) {
		if event != nil && event.Type == AnthropicStreamEventTypeContentBlockDelta && event.Delta != nil && event.Delta.PartialJSON != nil {
			input += *event.Delta.PartialJSON
		}
	}
	if input == "" {
		t.Fatal("expected the completed-only WebSearch call to be delivered as input_json deltas")
	}
	if strings.Contains(input, "blocked_domains") {
		t.Errorf("WebSearch input = %s, want blocked_domains removed when allowed_domains is set", input)
	}
	if !strings.Contains(input, "allowed_domains") {
		t.Errorf("WebSearch input = %s, want allowed_domains kept", input)
	}
}

// stopReasonTestComputerCall returns a completed screenshot computer_call output item
// that is identified only by its item ID and carries no call_id.
func stopReasonTestComputerCall() schemas.ResponsesMessage {
	call := schemas.ResponsesMessage{
		ID:                   schemas.Ptr("cu_1"),
		Type:                 schemas.Ptr(schemas.ResponsesMessageTypeComputerCall),
		ResponsesToolMessage: &schemas.ResponsesToolMessage{},
	}
	setResponsesComputerCallAction(call.ResponsesToolMessage, &schemas.ResponsesComputerToolCallAction{Type: "screenshot"})
	return call
}

// TestToAnthropicResponsesStreamResponse_ComputerCallWithoutCallID checks that a
// computer_call without a call_id reaches the client as exactly one tool_use block
// carrying the item ID, whether it was streamed and repeated on response.completed or
// appears only there, and that the shared response item is left unchanged.
func TestToAnthropicResponsesStreamResponse_ComputerCallWithoutCallID(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name     string
		streamed bool // stream the item before response.completed repeats it
	}{
		{name: "streamed and repeated on completed output", streamed: true},
		{name: "only in completed output"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			extra := schemas.BifrostResponseExtraFields{Provider: schemas.OpenAI}
			var frames []*schemas.BifrostResponsesStreamResponse
			if tt.streamed {
				for _, eventType := range []schemas.ResponsesStreamResponseType{
					schemas.ResponsesStreamResponseTypeOutputItemAdded,
					schemas.ResponsesStreamResponseTypeOutputItemDone,
				} {
					item := stopReasonTestComputerCall()
					frames = append(frames, &schemas.BifrostResponsesStreamResponse{
						Type:        eventType,
						OutputIndex: schemas.Ptr(0),
						Item:        &item,
						ExtraFields: extra,
					})
				}
			}
			output := []schemas.ResponsesMessage{stopReasonTestComputerCall()}
			frames = append(frames, &schemas.BifrostResponsesStreamResponse{
				Type:        schemas.ResponsesStreamResponseTypeCompleted,
				Response:    &schemas.BifrostResponsesResponse{ID: schemas.Ptr("resp_1"), Output: output},
				ExtraFields: extra,
			})

			events := driveAnthropicEgress(t, frames)
			assertToolUseMessageDelta(t, events)
			var ids []string
			for _, event := range events {
				if event == nil || event.Type != AnthropicStreamEventTypeContentBlockStart ||
					event.ContentBlock == nil || event.ContentBlock.Type != AnthropicContentBlockTypeToolUse {
					continue
				}
				id := "<none>"
				if event.ContentBlock.ID != nil {
					id = *event.ContentBlock.ID
				}
				ids = append(ids, id)
			}
			if len(ids) != 1 || ids[0] != "cu_1" {
				t.Errorf("tool_use block ids = %v, want [cu_1]", ids)
			}
			if output[0].ResponsesToolMessage.CallID != nil {
				t.Errorf("completed output call_id = %q, want the shared item left unchanged", *output[0].ResponsesToolMessage.CallID)
			}
		})
	}
}

// TestUnstreamedToolUseEvents_PassthroughSendsNothing checks that no tool_use block is
// synthesized on the passthrough path, where the raw upstream frames already carry
// every block and are not recorded in the stream state.
func TestUnstreamedToolUseEvents_PassthroughSendsNothing(t *testing.T) {
	t.Parallel()

	output := []schemas.ResponsesMessage{stopReasonTestFunctionCall(), stopReasonTestComputerCall()}
	if events := unstreamedToolUseEvents(&anthropicToResponsesStreamState{passthrough: true}, output); len(events) != 0 {
		t.Errorf("events = %d, want none on the passthrough path", len(events))
	}
}

// TestToAnthropicResponsesStreamResponse_TruncatedCompletedOnlyCallIsSkipped checks that
// a function call present only on the terminal event is sent as a tool_use block only when
// its arguments are complete: arguments cut off by the output cap are not, while complete
// and empty arguments are, and one skipped call does not hide the others.
func TestToAnthropicResponsesStreamResponse_TruncatedCompletedOnlyCallIsSkipped(t *testing.T) {
	t.Parallel()

	truncated := stopReasonTestFunctionCall()
	truncated.ResponsesToolMessage.Arguments = schemas.Ptr(`{"city":"Par`)
	empty := stopReasonTestSecondFunctionCall()
	empty.ResponsesToolMessage.Arguments = schemas.Ptr("")

	for _, tt := range []struct {
		name    string
		output  []schemas.ResponsesMessage
		wantIDs []string
	}{
		{name: "truncated call only", output: []schemas.ResponsesMessage{truncated}},
		{
			name:    "truncated call before a complete one",
			output:  []schemas.ResponsesMessage{truncated, stopReasonTestSecondFunctionCall()},
			wantIDs: []string{"call_2"},
		},
		{
			name:    "truncated call before one with empty arguments",
			output:  []schemas.ResponsesMessage{truncated, empty},
			wantIDs: []string{"call_2"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var ids []string
			var stopReason AnthropicStopReason
			for _, event := range driveAnthropicEgress(t, []*schemas.BifrostResponsesStreamResponse{{
				Type: schemas.ResponsesStreamResponseTypeIncomplete,
				Response: &schemas.BifrostResponsesResponse{
					ID:                schemas.Ptr("resp_1"),
					IncompleteDetails: maxOutputTokensDetails(),
					Output:            tt.output,
				},
				ExtraFields: schemas.BifrostResponseExtraFields{Provider: schemas.OpenAI},
			}}) {
				if event == nil {
					continue
				}
				if event.Type == AnthropicStreamEventTypeContentBlockStart && event.ContentBlock != nil &&
					event.ContentBlock.Type == AnthropicContentBlockTypeToolUse && event.ContentBlock.ID != nil {
					ids = append(ids, *event.ContentBlock.ID)
				}
				if event.Type == AnthropicStreamEventTypeMessageDelta && event.Delta != nil && event.Delta.StopReason != nil {
					stopReason = *event.Delta.StopReason
				}
			}
			if !slices.Equal(ids, tt.wantIDs) {
				t.Errorf("tool_use block ids = %v, want %v", ids, tt.wantIDs)
			}
			if stopReason != AnthropicStopReasonMaxTokens {
				t.Errorf("stop_reason = %q, want %q", stopReason, AnthropicStopReasonMaxTokens)
			}
		})
	}
}

// TestUnstreamedToolUseEvents_StreamedFunctionCallAllocatesNothing checks that a function
// call already sent on the stream is skipped without any allocation. It is not parallel
// because testing.AllocsPerRun measures the whole process.
func TestUnstreamedToolUseEvents_StreamedFunctionCallAllocatesNothing(t *testing.T) {
	state := &anthropicToResponsesStreamState{streamedToolUseIDs: map[string]bool{"call_1": true}}
	output := []schemas.ResponsesMessage{stopReasonTestFunctionCall()}
	allocs := testing.AllocsPerRun(100, func() {
		if events := unstreamedToolUseEvents(state, output); events != nil {
			t.Fatalf("events = %d, want none for an already streamed call", len(events))
		}
	})
	if allocs != 0 {
		t.Errorf("allocations = %v, want 0", allocs)
	}
}

// toolCallStreamBenchmarkFrames returns an OpenAI-shaped Responses stream carrying the
// given number of function calls. Streamed calls arrive as output_item.added, an arguments
// delta and output_item.done, and are repeated on response.completed; otherwise they appear
// only on response.completed. With no calls the turn is a single text message.
func toolCallStreamBenchmarkFrames(calls int, streamed bool) []*schemas.BifrostResponsesStreamResponse {
	extra := schemas.BifrostResponseExtraFields{Provider: schemas.OpenAI}
	var frames []*schemas.BifrostResponsesStreamResponse
	var output []schemas.ResponsesMessage
	// addItem appends one output item's added, delta and done frames.
	addItem := func(index int, deltaType schemas.ResponsesStreamResponseType, delta string, added, done schemas.ResponsesMessage) {
		frames = append(frames,
			&schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeOutputItemAdded, OutputIndex: schemas.Ptr(index), Item: &added, ExtraFields: extra},
			&schemas.BifrostResponsesStreamResponse{Type: deltaType, OutputIndex: schemas.Ptr(index), ItemID: added.ID, Delta: &delta, ExtraFields: extra},
			&schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeOutputItemDone, OutputIndex: schemas.Ptr(index), Item: &done, ExtraFields: extra},
		)
	}

	if calls == 0 {
		text := "It is sunny in Paris."
		added := schemas.ResponsesMessage{
			ID:   schemas.Ptr("msg_1"),
			Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
			Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
		}
		done := added
		done.Content = &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{{
			Type: schemas.ResponsesOutputMessageContentTypeText,
			Text: &text,
		}}}
		addItem(0, schemas.ResponsesStreamResponseTypeOutputTextDelta, text, added, done)
		output = append(output, done)
	}
	for i := range calls {
		arguments := `{"city":"Paris"}`
		// newCall returns the call's item with the given arguments.
		newCall := func(arguments *string) schemas.ResponsesMessage {
			return schemas.ResponsesMessage{
				ID:   schemas.Ptr(fmt.Sprintf("fc_%d", i)),
				Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID:    schemas.Ptr(fmt.Sprintf("call_%d", i)),
					Name:      schemas.Ptr("get_weather"),
					Arguments: arguments,
				},
			}
		}
		if streamed {
			addItem(i, schemas.ResponsesStreamResponseTypeFunctionCallArgumentsDelta, arguments, newCall(nil), newCall(&arguments))
		}
		output = append(output, newCall(&arguments))
	}
	return append(frames, &schemas.BifrostResponsesStreamResponse{
		Type:        schemas.ResponsesStreamResponseTypeCompleted,
		Response:    &schemas.BifrostResponsesResponse{ID: schemas.Ptr("resp_1"), Output: output},
		ExtraFields: extra,
	})
}

// BenchmarkToAnthropicResponsesStreamResponse_ToolCalls measures converting one whole
// Responses stream to Anthropic events: a text-only turn, and turns whose function calls
// are streamed or appear only on response.completed. The frames are shared by every
// iteration, so it also checks that converting them leaves them unchanged.
func BenchmarkToAnthropicResponsesStreamResponse_ToolCalls(b *testing.B) {
	for _, bm := range []struct {
		name     string
		calls    int
		streamed bool
	}{
		{name: "text_only"},
		{name: "streamed_calls=1", calls: 1, streamed: true},
		{name: "streamed_calls=10", calls: 10, streamed: true},
		{name: "completed_only_calls=1", calls: 1},
		{name: "completed_only_calls=10", calls: 10},
	} {
		b.Run(bm.name, func(b *testing.B) {
			frames := toolCallStreamBenchmarkFrames(bm.calls, bm.streamed)
			b.ReportAllocs()
			for b.Loop() {
				ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
				for _, frame := range frames {
					ToAnthropicResponsesStreamResponse(ctx, frame)
				}
				cancel()
			}
			if !reflect.DeepEqual(frames, toolCallStreamBenchmarkFrames(bm.calls, bm.streamed)) {
				b.Fatal("converting the stream changed its input frames")
			}
		})
	}
}

// TestToAnthropicResponsesStreamResponse_CompletedStopSequenceIsNull guards the
// message_delta wire shape: with no stop sequence matched, Anthropic sends
// "stop_sequence": null, never an empty string.
func TestToAnthropicResponsesStreamResponse_CompletedStopSequenceIsNull(t *testing.T) {
	t.Parallel()

	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()

	events := ToAnthropicResponsesStreamResponse(ctx, &schemas.BifrostResponsesStreamResponse{
		Type:     schemas.ResponsesStreamResponseTypeCompleted,
		Response: &schemas.BifrostResponsesResponse{ID: schemas.Ptr("resp_1")},
	})
	if len(events) != 2 || events[0].Type != AnthropicStreamEventTypeMessageDelta {
		t.Fatalf("expected message_delta + message_stop, got %#v", events)
	}
	raw, err := json.Marshal(events[0].Delta)
	if err != nil {
		t.Fatalf("marshal message_delta delta: %v", err)
	}
	if !strings.Contains(string(raw), `"stop_sequence":null`) {
		t.Errorf("message_delta delta = %s, want \"stop_sequence\":null", raw)
	}
}

// azureResponsesFramesFromWire decodes Azure Responses stream events the way the
// shared OpenAI Responses stream handler does and stamps the Azure provider.
func azureResponsesFramesFromWire(t *testing.T, events []string) []*schemas.BifrostResponsesStreamResponse {
	t.Helper()
	frames := make([]*schemas.BifrostResponsesStreamResponse, 0, len(events))
	for _, raw := range events {
		var frame schemas.BifrostResponsesStreamResponse
		if err := sonic.UnmarshalString(raw, &frame); err != nil {
			t.Fatalf("decode azure responses event %s: %v", raw, err)
		}
		frame.ExtraFields.Provider = schemas.Azure
		frames = append(frames, &frame)
	}
	return frames
}

// azureChatFramesFromWire decodes Azure chat completion chunks and converts them to
// Responses stream events, as the chat-completions fallback of ResponsesStream does.
func azureChatFramesFromWire(t *testing.T, chunks []string) []*schemas.BifrostResponsesStreamResponse {
	t.Helper()
	state := schemas.AcquireChatToResponsesStreamState()
	defer schemas.ReleaseChatToResponsesStreamState(state)

	var frames []*schemas.BifrostResponsesStreamResponse
	for _, raw := range chunks {
		var chunk schemas.BifrostChatResponse
		if err := sonic.UnmarshalString(raw, &chunk); err != nil {
			t.Fatalf("decode azure chat chunk %s: %v", raw, err)
		}
		chunk.ExtraFields.Provider = schemas.Azure
		frames = append(frames, chunk.ToBifrostResponsesStreamResponse(state)...)
	}
	return frames
}

// assertToolUseMessageDelta checks that the Anthropic stream opened a tool_use
// block and that the terminal message_delta reports stop_reason "tool_use".
func assertToolUseMessageDelta(t *testing.T, events []*AnthropicStreamEvent) {
	t.Helper()
	var sawToolUseBlock bool
	var messageDelta *AnthropicStreamEvent
	for _, event := range events {
		if event == nil {
			continue
		}
		switch event.Type {
		case AnthropicStreamEventTypeContentBlockStart:
			if event.ContentBlock != nil && event.ContentBlock.Type == AnthropicContentBlockTypeToolUse {
				sawToolUseBlock = true
			}
		case AnthropicStreamEventTypeMessageDelta:
			messageDelta = event
		}
	}
	if !sawToolUseBlock {
		t.Fatal("expected a tool_use content_block_start")
	}
	if messageDelta == nil || messageDelta.Delta == nil || messageDelta.Delta.StopReason == nil {
		t.Fatalf("expected a message_delta carrying stop_reason, got %#v", messageDelta)
	}
	if got := *messageDelta.Delta.StopReason; got != AnthropicStopReasonToolUse {
		t.Errorf("stop_reason = %q, want %q", got, AnthropicStopReasonToolUse)
	}
}

// TestAzureOpenAIToolCallReportsToolUse_Stream reproduces #4065: a streamed Azure
// OpenAI tool-call turn served through /anthropic/v1/messages must end with
// message_delta stop_reason "tool_use" on both Azure upstream routes.
func TestAzureOpenAIToolCallReportsToolUse_Stream(t *testing.T) {
	t.Parallel()

	t.Run("responses route", func(t *testing.T) {
		t.Parallel()
		assertToolUseMessageDelta(t, driveAnthropicEgress(t, azureResponsesFramesFromWire(t, azureResponsesToolCallStreamEvents)))
	})

	t.Run("responses route, completed without output", func(t *testing.T) {
		t.Parallel()
		// Some Responses streams do not repeat the output on response.completed;
		// the opened tool_use block alone must still drive tool_use.
		events := append([]string(nil), azureResponsesToolCallStreamEvents[:len(azureResponsesToolCallStreamEvents)-1]...)
		events = append(events, `{"type":"response.completed","sequence_number":6,"response":{"id":"resp_az1","object":"response","created_at":1759500000,"status":"completed","model":"gpt-4o"}}`)
		assertToolUseMessageDelta(t, driveAnthropicEgress(t, azureResponsesFramesFromWire(t, events)))
	})

	t.Run("chat completions fallback", func(t *testing.T) {
		t.Parallel()
		assertToolUseMessageDelta(t, driveAnthropicEgress(t, azureChatFramesFromWire(t, azureChatToolCallChunks)))
	})
}

// TestAzureOpenAIToolCallReportsToolUse_NonStream covers the non-streaming side of
// #4065 on both Azure upstream routes.
func TestAzureOpenAIToolCallReportsToolUse_NonStream(t *testing.T) {
	t.Parallel()

	t.Run("responses route", func(t *testing.T) {
		t.Parallel()
		var resp schemas.BifrostResponsesResponse
		if err := sonic.UnmarshalString(azureResponsesToolCallBody, &resp); err != nil {
			t.Fatalf("decode azure responses body: %v", err)
		}
		resp.ExtraFields.Provider = schemas.Azure
		assertToolUseResponse(t, &resp)
	})

	t.Run("chat completions fallback", func(t *testing.T) {
		t.Parallel()
		var chat schemas.BifrostChatResponse
		if err := sonic.UnmarshalString(azureChatToolCallBody, &chat); err != nil {
			t.Fatalf("decode azure chat body: %v", err)
		}
		chat.ExtraFields.Provider = schemas.Azure
		assertToolUseResponse(t, chat.ToBifrostResponsesResponse())
	})
}

// assertToolUseResponse converts a Responses result to an Anthropic message and
// checks it carries a tool_use block with stop_reason "tool_use".
func assertToolUseResponse(t *testing.T, resp *schemas.BifrostResponsesResponse) {
	t.Helper()
	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()

	result := ToAnthropicResponsesResponse(ctx, resp)
	var sawToolUseBlock bool
	for _, block := range result.Content {
		if block.Type == AnthropicContentBlockTypeToolUse {
			sawToolUseBlock = true
		}
	}
	if !sawToolUseBlock {
		t.Fatalf("expected a tool_use content block, got %#v", result.Content)
	}
	if result.StopReason != AnthropicStopReasonToolUse {
		t.Errorf("stop_reason = %q, want %q", result.StopReason, AnthropicStopReasonToolUse)
	}
}

// azureResponsesToolCallStreamEvents is a gpt-4o tool-call turn as streamed by
// Azure's /openai/v1/responses route: response.completed carries the function_call
// output and status "completed" but no stop reason.
var azureResponsesToolCallStreamEvents = []string{
	`{"type":"response.created","sequence_number":0,"response":{"id":"resp_az1","object":"response","created_at":1759500000,"status":"in_progress","model":"gpt-4o","output":[]}}`,
	`{"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":{"id":"fc_az1","type":"function_call","status":"in_progress","arguments":"","call_id":"call_az1","name":"get_weather"}}`,
	`{"type":"response.function_call_arguments.delta","sequence_number":2,"item_id":"fc_az1","output_index":0,"delta":"{\"city\":"}`,
	`{"type":"response.function_call_arguments.delta","sequence_number":3,"item_id":"fc_az1","output_index":0,"delta":"\"Paris\"}"}`,
	`{"type":"response.function_call_arguments.done","sequence_number":4,"item_id":"fc_az1","output_index":0,"arguments":"{\"city\":\"Paris\"}"}`,
	`{"type":"response.output_item.done","sequence_number":5,"output_index":0,"item":{"id":"fc_az1","type":"function_call","status":"completed","arguments":"{\"city\":\"Paris\"}","call_id":"call_az1","name":"get_weather"}}`,
	`{"type":"response.completed","sequence_number":6,"response":{"id":"resp_az1","object":"response","created_at":1759500000,"status":"completed","model":"gpt-4o","output":[{"id":"fc_az1","type":"function_call","status":"completed","arguments":"{\"city\":\"Paris\"}","call_id":"call_az1","name":"get_weather"}],"usage":{"input_tokens":60,"output_tokens":16,"total_tokens":76}}}`,
}

// azureResponsesToolCallBody is the non-streaming /openai/v1/responses body for
// the same turn.
const azureResponsesToolCallBody = `{"id":"resp_az1","object":"response","created_at":1759500000,"status":"completed","model":"gpt-4o","output":[{"id":"fc_az1","type":"function_call","status":"completed","arguments":"{\"city\":\"Paris\"}","call_id":"call_az1","name":"get_weather"}],"usage":{"input_tokens":60,"output_tokens":16,"total_tokens":76}}`

// azureChatToolCallChunks is the same turn streamed by Azure chat completions,
// finishing with finish_reason "tool_calls".
var azureChatToolCallChunks = []string{
	`{"id":"chatcmpl-az1","object":"chat.completion.chunk","created":1759500000,"model":"gpt-4o-2024-11-20","choices":[{"index":0,"delta":{"role":"assistant","content":null,"tool_calls":[{"index":0,"id":"call_az1","type":"function","function":{"name":"get_weather","arguments":""}}]},"finish_reason":null}]}`,
	`{"id":"chatcmpl-az1","object":"chat.completion.chunk","created":1759500000,"model":"gpt-4o-2024-11-20","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"city\":\"Paris\"}"}}]},"finish_reason":null}]}`,
	`{"id":"chatcmpl-az1","object":"chat.completion.chunk","created":1759500000,"model":"gpt-4o-2024-11-20","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
}

// azureChatToolCallBody is the non-streaming Azure chat completion for the turn.
const azureChatToolCallBody = `{"id":"chatcmpl-az1","object":"chat.completion","created":1759500000,"model":"gpt-4o-2024-11-20","choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call_az1","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Paris\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":60,"completion_tokens":16,"total_tokens":76}}`
