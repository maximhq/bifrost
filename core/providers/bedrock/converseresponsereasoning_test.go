package bedrock

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"testing"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/providers/openai"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// The Converse-shaped ingress routes (/bedrock converse and the framework drop-ins
// that reuse it) render a Bifrost response back through the request-direction
// message converter. That converter picks a reasoning shape per model family so
// that Bedrock never receives a block it did not sign, which is right for a
// replay and wrong for a response: a native xai Grok reasoning item carries a
// summary and no encrypted content, and the redacted shape silently dropped it
// (harness 47.5.G, 48.1.B, 48.2.B, 48.3.B). The response direction must render
// whatever the upstream exposed.
func TestConverseResponseRendersUpstreamReasoning(t *testing.T) {
	answer := "44"

	t.Run("summary without encrypted content becomes reasoningText", func(t *testing.T) {
		resp, err := ToBedrockConverseResponse(&schemas.BifrostResponsesResponse{
			Model: "xai/grok-4-0709",
			Output: []schemas.ResponsesMessage{
				{
					Type: schemas.Ptr(schemas.ResponsesMessageTypeReasoning),
					ResponsesReasoning: &schemas.ResponsesReasoning{
						Summary: []schemas.ResponsesReasoningSummary{{Type: "summary_text", Text: "simulate night by night"}},
					},
				},
				{
					Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
					Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
					Content: &schemas.ResponsesMessageContent{
						ContentBlocks: []schemas.ResponsesMessageContentBlock{
							{Type: schemas.ResponsesOutputMessageContentTypeText, Text: &answer},
						},
					},
				},
			},
		})
		require.NoError(t, err)
		require.NotNil(t, resp.Output)
		require.NotNil(t, resp.Output.Message)
		content := resp.Output.Message.Content
		require.Len(t, content, 2, "reasoning block must precede the text block, got %+v", content)
		require.NotNil(t, content[0].ReasoningContent, "first block must be the reasoning block")
		require.NotNil(t, content[0].ReasoningContent.ReasoningText, "an exposed summary renders as reasoningText")
		require.NotNil(t, content[0].ReasoningContent.ReasoningText.Text)
		require.Equal(t, "simulate night by night", *content[0].ReasoningContent.ReasoningText.Text)
		require.Nil(t, content[0].ReasoningContent.ReasoningText.Signature, "no signature exists to echo")
		require.Nil(t, content[0].ReasoningContent.RedactedContent)
		require.NotNil(t, content[1].Text)
		require.Equal(t, answer, *content[1].Text)
	})

	t.Run("encrypted content without text stays redactedContent", func(t *testing.T) {
		blob := "cnNuXzVaVnJpZjRKMGJYSXFtV2RsZWRqN1FJRmVGZWdz"
		resp, err := ToBedrockConverseResponse(&schemas.BifrostResponsesResponse{
			Model: "us.xai.grok-4.6",
			Output: []schemas.ResponsesMessage{
				{
					Type: schemas.Ptr(schemas.ResponsesMessageTypeReasoning),
					ResponsesReasoning: &schemas.ResponsesReasoning{
						Summary:          []schemas.ResponsesReasoningSummary{},
						EncryptedContent: &blob,
					},
				},
				{
					Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
					Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
					Content: &schemas.ResponsesMessageContent{
						ContentBlocks: []schemas.ResponsesMessageContentBlock{
							{Type: schemas.ResponsesOutputMessageContentTypeText, Text: &answer},
						},
					},
				},
			},
		})
		require.NoError(t, err)
		content := resp.Output.Message.Content
		require.Len(t, content, 2)
		require.NotNil(t, content[0].ReasoningContent)
		require.NotNil(t, content[0].ReasoningContent.RedactedContent, "an opaque block must stay redacted")
		require.Equal(t, blob, *content[0].ReasoningContent.RedactedContent)
		require.Nil(t, content[0].ReasoningContent.ReasoningText, "reasoningText must never accompany a redacted block")
	})

	// An answer cut off mid-reasoning carries only the reasoning item; the Converse
	// client must get it as Bedrock returned it, not an empty message.
	for _, model := range []string{"us.xai.grok-4.7", "global.anthropic.claude-sonnet-4-6"} {
		t.Run("reasoning-only output stopped at max tokens is kept/"+model, func(t *testing.T) {
			output := []schemas.ResponsesMessage{{
				Type: new(schemas.ResponsesMessageTypeReasoning),
				Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{
					{Type: schemas.ResponsesOutputMessageContentTypeReasoning, Text: new("two trains close at 133mph"), Signature: new("rsn_sig")},
				}},
				ResponsesReasoning: &schemas.ResponsesReasoning{Summary: []schemas.ResponsesReasoningSummary{}},
			}}
			resp, err := ToBedrockConverseResponse(&schemas.BifrostResponsesResponse{Model: model, Output: output, StopReason: new("length")})
			require.NoError(t, err)
			require.Equal(t, "max_tokens", resp.StopReason)
			content := resp.Output.Message.Content
			require.Len(t, content, 1, "the reasoning block must reach the client, got %+v", content)
			require.NotNil(t, content[0].ReasoningContent)
			require.NotNil(t, content[0].ReasoningContent.ReasoningText)
			require.Equal(t, "two trains close at 133mph", *content[0].ReasoningContent.ReasoningText.Text)
			require.Equal(t, "rsn_sig", *content[0].ReasoningContent.ReasoningText.Signature)

			// A replay to Bedrock still cannot send a reasoning-only assistant turn.
			msgs, _, err := ConvertBifrostMessagesToBedrockMessages(context.Background(), model, output, false)
			require.NoError(t, err)
			require.Empty(t, msgs, "the request direction must not send lone reasoning to Bedrock")
		})
	}

	t.Run("request direction still drops unsigned Grok text", func(t *testing.T) {
		blocks := convertBifrostReasoningToBedrockReasoning(&schemas.ResponsesMessage{
			Type: schemas.Ptr(schemas.ResponsesMessageTypeReasoning),
			ResponsesReasoning: &schemas.ResponsesReasoning{
				Summary: []schemas.ResponsesReasoningSummary{{Type: "summary_text", Text: "simulate night by night"}},
			},
		}, converseReasoningShape("xai/grok-4-0709"), converseRequiresSignedReasoning(context.Background(), "xai/grok-4-0709"), false)
		require.Empty(t, blocks, "a replay to Bedrock must not send a block Bedrock cannot verify")
	})
}

func TestConverseResponseRendersEmbeddedReasoning(t *testing.T) {
	for _, model := range []string{unsignedReasoningClaude, unsignedReasoningNova, "xai/grok-4-0709"} {
		for name, signature := range map[string]*string{"absent": nil, "empty": schemas.Ptr(""), "signed": schemas.Ptr("signed-fixture")} {
			t.Run(model+"/"+name, func(t *testing.T) {
				resp, err := ToBedrockConverseResponse(&schemas.BifrostResponsesResponse{
					Model: model,
					Output: []schemas.ResponsesMessage{{
						Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage), Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
						Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{
							{Type: schemas.ResponsesOutputMessageContentTypeReasoning, Text: schemas.Ptr("thinking"), Signature: signature},
							{Type: schemas.ResponsesOutputMessageContentTypeText, Text: schemas.Ptr("answer")},
						}},
					}},
				})
				require.NoError(t, err)
				require.Len(t, resp.Output.Message.Content, 2)
				reasoning := resp.Output.Message.Content[0].ReasoningContent
				require.NotNil(t, reasoning)
				require.NotNil(t, reasoning.ReasoningText)
				require.Equal(t, "thinking", *reasoning.ReasoningText.Text)
				require.Equal(t, reasoningSignatureForBedrock(signature), reasoning.ReasoningText.Signature)
				require.Equal(t, "answer", *resp.Output.Message.Content[1].Text)
			})
		}
	}
}

func TestConverseResponseMixedReasoningRoundTrip(t *testing.T) {
	for name, text := range map[string]string{"text": "visible thinking", "empty text": ""} {
		t.Run(name, func(t *testing.T) {
			content := []BedrockContentBlock{
				{ReasoningContent: &BedrockReasoningContent{ReasoningText: &BedrockReasoningContentText{Text: &text, Signature: schemas.Ptr("text-signature")}}},
				{ReasoningContent: &BedrockReasoningContent{RedactedContent: schemas.Ptr("b3BhcXVl")}},
				{Text: schemas.Ptr("answer")},
			}
			upstream := &BedrockConverseResponse{Output: &BedrockConverseOutput{Message: &BedrockMessage{Role: BedrockMessageRoleAssistant, Content: content}}}
			bifrost, err := upstream.ToBifrostResponsesResponse(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), "")
			require.NoError(t, err)
			bifrost.Model = unsignedReasoningClaude
			rendered, err := ToBedrockConverseResponse(bifrost)
			require.NoError(t, err)
			require.Equal(t, content, rendered.Output.Message.Content, "both reasoning variants and their signatures must survive in order")
		})
	}
}

// Converse declares reasoningContent.redactedContent a blob, so strict clients
// (aws-sdk-go-v2, boto3) base64-decode it. A non-Bedrock upstream's encrypted
// reasoning is an arbitrary token: OpenAI and Azure mint URL-safe Fernet tokens,
// whose '-' and '_' are illegal in standard base64. Rendering one raw made the
// SDK fail with "decode base64 blob: illegal base64 data" (#7514).
const foreignReasoningToken = "gAAAAABo1x-Kq2_Zr8vJ3mNcY0tW5bQpL7hEfGdA=="

func renderRedactedReasoningWithToolCall(t *testing.T, token string) string {
	t.Helper()
	resp, err := ToBedrockConverseResponse(&schemas.BifrostResponsesResponse{
		Model: "gpt-5.6-luna",
		Output: []schemas.ResponsesMessage{
			{
				Type: schemas.Ptr(schemas.ResponsesMessageTypeReasoning),
				ResponsesReasoning: &schemas.ResponsesReasoning{
					Summary:          []schemas.ResponsesReasoningSummary{},
					EncryptedContent: &token,
				},
			},
			{
				Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID:    schemas.Ptr("call_1"),
					Name:      schemas.Ptr("get_weather"),
					Arguments: schemas.Ptr(`{"city":"Paris"}`),
				},
			},
		},
	})
	require.NoError(t, err)
	content := resp.Output.Message.Content
	require.Len(t, content, 2, "reasoning block then toolUse block, got %+v", content)
	require.NotNil(t, content[0].ReasoningContent)
	require.NotNil(t, content[0].ReasoningContent.RedactedContent, "the encrypted token must render as redactedContent")
	require.NotNil(t, content[1].ToolUse)
	return *content[0].ReasoningContent.RedactedContent
}

func TestConverseResponseRedactedContentIsStandardBase64(t *testing.T) {
	redacted := renderRedactedReasoningWithToolCall(t, foreignReasoningToken)
	_, err := base64.StdEncoding.DecodeString(redacted)
	require.NoError(t, err, "redactedContent is a Converse blob and must be standard base64, got %q", redacted)
}

// A Converse client replays redactedContent as the bytes it decoded, re-encoded
// canonically. The next turn must hand the upstream its original token back.
func TestConverseRedactedContentSurvivesSDKReplay(t *testing.T) {
	for name, token := range map[string]string{
		"foreign token":       foreignReasoningToken,
		"native bedrock blob": "cnNuXzVaVnJpZjRKMGJYSXFtV2RsZWRqN1FJRmVGZWdz",
	} {
		t.Run(name, func(t *testing.T) {
			redacted := renderRedactedReasoningWithToolCall(t, token)
			sdkBytes, err := base64.StdEncoding.DecodeString(redacted)
			require.NoError(t, err, "the SDK rejects a non-base64 blob, got %q", redacted)
			replayed := base64.StdEncoding.EncodeToString(sdkBytes)

			req := &BedrockConverseRequest{
				ModelID: "azure/gpt-5.6-luna",
				Messages: []BedrockMessage{
					{Role: BedrockMessageRoleUser, Content: []BedrockContentBlock{{Text: schemas.Ptr("weather in Paris?")}}},
					{Role: BedrockMessageRoleAssistant, Content: []BedrockContentBlock{
						{ReasoningContent: &BedrockReasoningContent{RedactedContent: &replayed}},
						{ToolUse: &BedrockToolUse{ToolUseID: "call_1", Name: "get_weather", Input: json.RawMessage(`{"city":"Paris"}`)}},
					}},
				},
			}
			bifrostReq, err := req.ToBifrostResponsesRequest(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline))
			require.NoError(t, err)
			var encrypted *string
			for _, msg := range bifrostReq.Input {
				if msg.Type != nil && *msg.Type == schemas.ResponsesMessageTypeReasoning && msg.ResponsesReasoning != nil {
					encrypted = msg.ResponsesReasoning.EncryptedContent
				}
			}
			require.NotNil(t, encrypted, "the replayed reasoning item must carry encrypted_content")
			require.Equal(t, token, *encrypted, "the upstream must get back exactly the token it minted")
		})
	}
}

// OpenAI and Azure bind encrypted reasoning to the item id they issued it under and
// reject a replay under any other id ("Encrypted content item_id did not match the
// target item id"). Converse has no field for that id, so it must ride inside the
// redactedContent blob Bifrost wraps, or the next turn mints a fresh rs_<nanos> id
// and the upstream rejects the token (#7729).
func TestConverseRedactedContentReplayKeepsReasoningItemID(t *testing.T) {
	const upstreamID = "rs_0d858eaabfe10a85016abb467322cc8193b7c99f03fac32cce"
	nativeBlob := "cnNuXzVaVnJpZjRKMGJYSXFtV2RsZWRqN1FJRmVGZWdz"

	for name, tc := range map[string]struct {
		token   string
		keepsID bool
	}{
		"foreign token":       {token: foreignReasoningToken, keepsID: true},
		"native bedrock blob": {token: nativeBlob, keepsID: false},
	} {
		t.Run(name, func(t *testing.T) {
			resp, err := ToBedrockConverseResponse(&schemas.BifrostResponsesResponse{
				Model: "gpt-5.6-luna",
				Output: []schemas.ResponsesMessage{
					{
						ID:   schemas.Ptr(upstreamID),
						Type: schemas.Ptr(schemas.ResponsesMessageTypeReasoning),
						ResponsesReasoning: &schemas.ResponsesReasoning{
							Summary:          []schemas.ResponsesReasoningSummary{},
							EncryptedContent: schemas.Ptr(tc.token),
						},
					},
					{
						Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
						ResponsesToolMessage: &schemas.ResponsesToolMessage{
							CallID:    schemas.Ptr("call_1"),
							Name:      schemas.Ptr("get_weather"),
							Arguments: schemas.Ptr(`{"city":"Paris"}`),
						},
					},
				},
			})
			require.NoError(t, err)
			content := resp.Output.Message.Content
			require.Len(t, content, 2, "reasoning block then toolUse block, got %+v", content)
			require.NotNil(t, content[0].ReasoningContent)
			require.NotNil(t, content[0].ReasoningContent.RedactedContent)
			redacted := *content[0].ReasoningContent.RedactedContent
			if !tc.keepsID {
				require.Equal(t, nativeBlob, redacted, "a native Bedrock blob must reach the client byte-identical")
			}

			sdkBytes, err := base64.StdEncoding.DecodeString(redacted)
			require.NoError(t, err, "the SDK rejects a non-base64 blob, got %q", redacted)
			replayed := base64.StdEncoding.EncodeToString(sdkBytes)

			req := &BedrockConverseRequest{
				ModelID: "azure/gpt-5.6-luna",
				Messages: []BedrockMessage{
					{Role: BedrockMessageRoleUser, Content: []BedrockContentBlock{{Text: schemas.Ptr("weather in Paris?")}}},
					{Role: BedrockMessageRoleAssistant, Content: []BedrockContentBlock{
						{ReasoningContent: &BedrockReasoningContent{RedactedContent: &replayed}},
						{ToolUse: &BedrockToolUse{ToolUseID: "call_1", Name: "get_weather", Input: json.RawMessage(`{"city":"Paris"}`)}},
					}},
					{Role: BedrockMessageRoleUser, Content: []BedrockContentBlock{
						{ToolResult: &BedrockToolResult{ToolUseID: "call_1", Content: []BedrockContentBlock{{Text: schemas.Ptr("sunny")}}}},
					}},
				},
			}
			bifrostReq, err := req.ToBifrostResponsesRequest(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline))
			require.NoError(t, err)
			var reasoning *schemas.ResponsesMessage
			for i := range bifrostReq.Input {
				if msg := &bifrostReq.Input[i]; msg.Type != nil && *msg.Type == schemas.ResponsesMessageTypeReasoning {
					reasoning = msg
				}
			}
			require.NotNil(t, reasoning, "the replayed turn must carry a reasoning item")
			require.NotNil(t, reasoning.ResponsesReasoning)
			require.NotNil(t, reasoning.ResponsesReasoning.EncryptedContent)
			require.Equal(t, tc.token, *reasoning.ResponsesReasoning.EncryptedContent, "the upstream must get back exactly the token it minted")
			require.NotNil(t, reasoning.ID)
			require.Equal(t, tc.keepsID, reasoning.RecoveredID)
			if tc.keepsID {
				require.Equal(t, upstreamID, *reasoning.ID, "the encrypted token must replay under the id the upstream bound it to")
			} else {
				require.NotEqual(t, upstreamID, *reasoning.ID, "a native blob carries no id; Bedrock ignores reasoning item ids")
			}
		})
	}
}

// A foreign token is not always recognisable by its characters: one that happens to
// be canonical standard base64 looks exactly like a native Bedrock blob. Whether the
// id must travel is a property of who served the response, not of the token's
// alphabet, so a non-Bedrock upstream's reasoning id is carried either way.
func TestConverseCanonicalForeignTokenKeepsReasoningItemID(t *testing.T) {
	const upstreamID = "rs_0d858eaabfe10a85016abb467322cc8193b7c99f03fac32cce"
	canonicalToken := base64.StdEncoding.EncodeToString([]byte("opaque reasoning state"))

	for name, tc := range map[string]struct {
		provider schemas.ModelProvider
		keepsID  bool
	}{
		"served by azure":   {provider: schemas.Azure, keepsID: true},
		"served by bedrock": {provider: schemas.Bedrock, keepsID: false},
	} {
		t.Run(name, func(t *testing.T) {
			resp, err := ToBedrockConverseResponse(&schemas.BifrostResponsesResponse{
				Model:       "gpt-5.6-luna",
				ExtraFields: schemas.BifrostResponseExtraFields{RoutingInfo: schemas.RoutingInfo{Provider: tc.provider}},
				Output: []schemas.ResponsesMessage{
					{
						ID:   schemas.Ptr(upstreamID),
						Type: schemas.Ptr(schemas.ResponsesMessageTypeReasoning),
						ResponsesReasoning: &schemas.ResponsesReasoning{
							Summary:          []schemas.ResponsesReasoningSummary{},
							EncryptedContent: schemas.Ptr(canonicalToken),
						},
					},
					{
						Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
						Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
						Content: &schemas.ResponsesMessageContent{
							ContentBlocks: []schemas.ResponsesMessageContentBlock{
								{Type: schemas.ResponsesOutputMessageContentTypeText, Text: schemas.Ptr("hello")},
							},
						},
					},
				},
			})
			require.NoError(t, err)
			content := resp.Output.Message.Content
			require.Len(t, content, 2, "reasoning block then text block, got %+v", content)
			require.NotNil(t, content[0].ReasoningContent)
			require.NotNil(t, content[0].ReasoningContent.RedactedContent)
			redacted := *content[0].ReasoningContent.RedactedContent
			if !tc.keepsID {
				require.Equal(t, canonicalToken, redacted, "a Bedrock-served blob must reach the client byte-identical")
			}

			sdkBytes, err := base64.StdEncoding.DecodeString(redacted)
			require.NoError(t, err, "the SDK rejects a non-base64 blob, got %q", redacted)
			replayed := base64.StdEncoding.EncodeToString(sdkBytes)

			req := &BedrockConverseRequest{
				ModelID: "azure/gpt-5.6-luna",
				Messages: []BedrockMessage{
					{Role: BedrockMessageRoleUser, Content: []BedrockContentBlock{{Text: schemas.Ptr("hi")}}},
					{Role: BedrockMessageRoleAssistant, Content: []BedrockContentBlock{
						{ReasoningContent: &BedrockReasoningContent{RedactedContent: &replayed}},
						{Text: schemas.Ptr("hello")},
					}},
					{Role: BedrockMessageRoleUser, Content: []BedrockContentBlock{{Text: schemas.Ptr("and then?")}}},
				},
			}
			bifrostReq, err := req.ToBifrostResponsesRequest(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline))
			require.NoError(t, err)
			var reasoning *schemas.ResponsesMessage
			for i := range bifrostReq.Input {
				if msg := &bifrostReq.Input[i]; msg.Type != nil && *msg.Type == schemas.ResponsesMessageTypeReasoning {
					reasoning = msg
				}
			}
			require.NotNil(t, reasoning, "the replayed turn must carry a reasoning item")
			require.NotNil(t, reasoning.ResponsesReasoning.EncryptedContent)
			require.Equal(t, canonicalToken, *reasoning.ResponsesReasoning.EncryptedContent, "the upstream must get back exactly the token it minted")
			require.NotNil(t, reasoning.ID)
			if tc.keepsID {
				require.Equal(t, upstreamID, *reasoning.ID, "a non-Bedrock upstream's token must replay under the id it was bound to")
			} else {
				require.NotEqual(t, upstreamID, *reasoning.ID, "a native blob carries no id; Bedrock ignores reasoning item ids")
			}
		})
	}
}

// Clients may still hold blobs rendered before the id was carried; those must keep
// decoding to the bare token. A native blob never carries an id, since wrapping it
// would break its byte-identical replay to Bedrock.
func TestConverseRedactedContentIDWrapperCompatibility(t *testing.T) {
	id := schemas.Ptr("rs_0d858eaabfe10a85016abb467322cc8193b7c99f03fac32cce")

	t.Run("blob wrapped without an id", func(t *testing.T) {
		legacy := base64.StdEncoding.EncodeToString([]byte(foreignRedactedContentPrefix + foreignReasoningToken))
		gotID, token := decodeRedactedContentFromConverse(legacy)
		require.Nil(t, gotID)
		require.Equal(t, foreignReasoningToken, token)
		require.Equal(t, legacy, encodeRedactedContentForConverse(nil, foreignReasoningToken), "an id-less item must render the same bytes as before")
	})

	t.Run("foreign token round-trips its id", func(t *testing.T) {
		gotID, token := decodeRedactedContentFromConverse(encodeRedactedContentForConverse(id, foreignReasoningToken))
		require.NotNil(t, gotID)
		require.Equal(t, *id, *gotID)
		require.Equal(t, foreignReasoningToken, token)
	})

	t.Run("native blob ignores the id", func(t *testing.T) {
		native := "cnNuXzVaVnJpZjRKMGJYSXFtV2RsZWRqN1FJRmVGZWdz"
		require.Equal(t, native, encodeRedactedContentForConverse(id, native))
		gotID, token := decodeRedactedContentFromConverse(native)
		require.Nil(t, gotID)
		require.Equal(t, native, token)
	})
}

func TestConverseResponseSummarySignatureIsNotRedactedContent(t *testing.T) {
	blocks := convertBifrostReasoningToConverseResponseReasoning(&schemas.ResponsesMessage{
		ResponsesReasoning: &schemas.ResponsesReasoning{
			Summary:          []schemas.ResponsesReasoningSummary{{Text: "summary"}},
			EncryptedContent: schemas.Ptr("summary-signature"),
		},
	}, false, false)
	require.Len(t, blocks, 1, "summary encrypted_content is its signature, not a second opaque block")
	require.Equal(t, "summary-signature", *blocks[0].ReasoningContent.ReasoningText.Signature)
	require.Nil(t, blocks[0].ReasoningContent.RedactedContent)
}

// Over HTTP, BedrockConverseRequest.UnmarshalJSON keeps unknown top-level fields as
// json.RawMessage. include and reasoning_summary were read with SafeExtract*, which
// has no RawMessage case, so a Converse client could never ask a non-Bedrock
// upstream for encrypted reasoning or a summary level: both were silently dropped.
func TestConverseRequestHonorsIncludeAndReasoningSummaryFromHTTPBody(t *testing.T) {
	body := `{"messages":[{"role":"user","content":[{"text":"hi"}]}],` +
		`"additionalModelRequestFields":{"reasoning_config":{"type":"enabled","budget_tokens":1024}},` +
		`"include":["reasoning.encrypted_content"],"reasoning_summary":"detailed"}`
	var req BedrockConverseRequest
	require.NoError(t, sonic.Unmarshal([]byte(body), &req))
	req.ModelID = "azure/gpt-5.6-luna"

	bifrostReq, err := req.ToBifrostResponsesRequest(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline))
	require.NoError(t, err)
	require.Equal(t, []string{"reasoning.encrypted_content"}, bifrostReq.Params.Include, "include from the HTTP body must reach the upstream request")
	require.NotNil(t, bifrostReq.Params.Reasoning)
	require.NotNil(t, bifrostReq.Params.Reasoning.Summary)
	require.Equal(t, "detailed", *bifrostReq.Params.Reasoning.Summary, "reasoning_summary from the HTTP body must win over the auto default")
}

// A JSON null decodes into a Go string without error, so a raw `null` used to come
// back as a pointer to "": non-nil, which suppressed the "auto" summary default and
// left an OpenAI reasoning model returning no reasoning text. null means absent.
func TestConverseRequestTreatsNullReasoningSummaryAsAbsent(t *testing.T) {
	body := `{"messages":[{"role":"user","content":[{"text":"hi"}]}],` +
		`"additionalModelRequestFields":{"reasoning_config":{"type":"enabled","budget_tokens":1024}},` +
		`"include":null,"reasoning_summary":null}`
	var req BedrockConverseRequest
	require.NoError(t, sonic.Unmarshal([]byte(body), &req))
	req.ModelID = "azure/gpt-5.6-luna"

	bifrostReq, err := req.ToBifrostResponsesRequest(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline))
	require.NoError(t, err)
	require.Nil(t, bifrostReq.Params.Include, "a null include is absent")
	require.NotNil(t, bifrostReq.Params.Reasoning)
	require.NotNil(t, bifrostReq.Params.Reasoning.Summary, "a null reasoning_summary must still get the auto default")
	require.Equal(t, "auto", *bifrostReq.Params.Reasoning.Summary, "a null reasoning_summary must not suppress the auto default")
}

// renderSummarizedReasoning renders a reasoning item that carries a summary and
// an encrypted token the way the upstream issued it, and returns the assistant
// content a Converse client receives.
func renderSummarizedReasoning(t *testing.T, provider schemas.ModelProvider, model, id, token string) []BedrockContentBlock {
	t.Helper()
	resp, err := ToBedrockConverseResponse(&schemas.BifrostResponsesResponse{
		Model: model,
		Output: []schemas.ResponsesMessage{
			{
				ID:   &id,
				Type: schemas.Ptr(schemas.ResponsesMessageTypeReasoning),
				ResponsesReasoning: &schemas.ResponsesReasoning{
					Summary: []schemas.ResponsesReasoningSummary{
						{Type: "summary_text", Text: "count the legs"},
						{Type: "summary_text", Text: "then add them"},
					},
					EncryptedContent: &token,
				},
			},
			{
				Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
				Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
				Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{
					{Type: schemas.ResponsesOutputMessageContentTypeText, Text: schemas.Ptr("44")},
				}},
			},
		},
		ExtraFields: schemas.BifrostResponseExtraFields{
			RoutingInfo: schemas.RoutingInfo{Provider: provider, Model: model},
		},
	})
	require.NoError(t, err)
	content := resp.Output.Message.Content
	require.NotEmpty(t, content)
	require.NotNil(t, content[0].ReasoningContent)
	require.NotNil(t, content[0].ReasoningContent.ReasoningText, "a summary renders as reasoningText")
	require.NotNil(t, content[0].ReasoningContent.ReasoningText.Signature, "the encrypted token rides on the first block's signature")

	// The client keeps the assistant message and sends it back unchanged.
	raw, err := sonic.Marshal(content)
	require.NoError(t, err)
	var replayed []BedrockContentBlock
	require.NoError(t, sonic.Unmarshal(raw, &replayed))
	return replayed
}

// When Azure returns a reasoning item with a summary, the Converse response
// carries the summary as reasoningText and the encrypted token as its signature.
// Replayed unchanged, the token used to stay a content-block signature only:
// encrypted_content stayed empty, ToOpenAIResponsesRequest dropped the
// content-only item, and the reasoning never reached the upstream. It must reach
// the upstream as encrypted_content, byte for byte, under the id it was issued
// with, since OpenAI and Azure bind the token to that id (#7730).
func TestConverseReasoningTextReplayReachesOpenAIUpstream(t *testing.T) {
	const upstreamID = "rs_0d858eaa5e1b7c2f0068f3a1d2c4b8e19c"
	for _, tc := range []struct {
		provider schemas.ModelProvider
		model    string
	}{
		{schemas.Azure, "gpt-5.6-luna"},
		{schemas.OpenAI, "gpt-5"},
	} {
		t.Run(string(tc.provider), func(t *testing.T) {
			replayed := renderSummarizedReasoning(t, tc.provider, tc.model, upstreamID, foreignReasoningToken)

			req := &BedrockConverseRequest{
				ModelID: string(tc.provider) + "/" + tc.model,
				Messages: []BedrockMessage{
					{Role: BedrockMessageRoleUser, Content: []BedrockContentBlock{{Text: schemas.Ptr("how many legs do 11 spiders have?")}}},
					{Role: BedrockMessageRoleAssistant, Content: replayed},
					{Role: BedrockMessageRoleUser, Content: []BedrockContentBlock{{Text: schemas.Ptr("and 12?")}}},
				},
			}
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			bifrostReq, err := req.ToBifrostResponsesRequest(ctx)
			require.NoError(t, err)

			upstream := openai.ToOpenAIResponsesRequest(ctx, bifrostReq)
			require.NotNil(t, upstream)
			var reasoning []schemas.ResponsesMessage
			for _, item := range upstream.Input.OpenAIResponsesRequestInputArray {
				if item.Type != nil && *item.Type == schemas.ResponsesMessageTypeReasoning {
					reasoning = append(reasoning, item)
				}
			}
			require.Len(t, reasoning, 1, "the replayed reasoning item must reach the upstream, got input %+v", upstream.Input.OpenAIResponsesRequestInputArray)
			require.NotNil(t, reasoning[0].ResponsesReasoning)
			require.NotNil(t, reasoning[0].ResponsesReasoning.EncryptedContent, "the signature must reach the upstream as encrypted_content")
			require.Equal(t, foreignReasoningToken, *reasoning[0].ResponsesReasoning.EncryptedContent, "the upstream must get back exactly the token it minted")
			require.NotNil(t, reasoning[0].ID)
			require.Equal(t, upstreamID, *reasoning[0].ID, "the token is bound to the id the upstream issued it under")
		})
	}
}

// Bedrock verifies the signatures of its own reasoning models, so a signature
// from a native Bedrock model must reach the client and come back unchanged,
// and must not be mistaken for an encrypted token on the way back in.
func TestConverseReasoningTextSignatureFromBedrockIsUnchanged(t *testing.T) {
	const signature = "EqQBCkYIBxgCKkBnative-bedrock-signature"
	replayed := renderSummarizedReasoning(t, schemas.Bedrock, unsignedReasoningClaude, "rs_1790658165393622867", signature)
	require.Equal(t, signature, *replayed[0].ReasoningContent.ReasoningText.Signature, "the client must receive the signature Bedrock issued")

	req := &BedrockConverseRequest{
		ModelID: unsignedReasoningClaude,
		Messages: []BedrockMessage{
			{Role: BedrockMessageRoleUser, Content: []BedrockContentBlock{{Text: schemas.Ptr("how many legs do 11 spiders have?")}}},
			{Role: BedrockMessageRoleAssistant, Content: replayed},
			{Role: BedrockMessageRoleUser, Content: []BedrockContentBlock{{Text: schemas.Ptr("and 12?")}}},
		},
	}
	bifrostReq, err := req.ToBifrostResponsesRequest(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline))
	require.NoError(t, err)
	var reasoning *schemas.ResponsesMessage
	for i := range bifrostReq.Input {
		if msg := &bifrostReq.Input[i]; msg.Type != nil && *msg.Type == schemas.ResponsesMessageTypeReasoning {
			reasoning = msg
		}
	}
	require.NotNil(t, reasoning)
	require.Nil(t, reasoning.ResponsesReasoning.EncryptedContent, "a Bedrock signature is not an encrypted token")
	require.NotNil(t, reasoning.Content)
	require.Equal(t, signature, *reasoning.Content.ContentBlocks[0].Signature, "Bedrock must get back exactly the signature it issued")
}

// History captured before the id rode inside the signature carries the bare
// token. Promoting it to encrypted_content under a fresh id would only earn a 400
// ("Encrypted content item_id did not match") and a strip-and-retry, so it stays
// a block signature and the item keeps the shape it always had.
func TestConverseReasoningTextUnmarkedSignatureIsNotEncryptedContent(t *testing.T) {
	req := &BedrockConverseRequest{
		ModelID: "azure/gpt-5.6-luna",
		Messages: []BedrockMessage{
			{Role: BedrockMessageRoleUser, Content: []BedrockContentBlock{{Text: schemas.Ptr("how many legs do 11 spiders have?")}}},
			{Role: BedrockMessageRoleAssistant, Content: []BedrockContentBlock{
				{ReasoningContent: &BedrockReasoningContent{ReasoningText: &BedrockReasoningContentText{
					Text: schemas.Ptr("count the legs"), Signature: schemas.Ptr(foreignReasoningToken),
				}}},
				{Text: schemas.Ptr("88")},
			}},
		},
	}
	bifrostReq, err := req.ToBifrostResponsesRequest(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline))
	require.NoError(t, err)
	var reasoning *schemas.ResponsesMessage
	for i := range bifrostReq.Input {
		if msg := &bifrostReq.Input[i]; msg.Type != nil && *msg.Type == schemas.ResponsesMessageTypeReasoning {
			reasoning = msg
		}
	}
	require.NotNil(t, reasoning)
	require.Nil(t, reasoning.ResponsesReasoning.EncryptedContent, "a token without its id cannot be replayed")
	require.Equal(t, foreignReasoningToken, *reasoning.Content.ContentBlocks[0].Signature)
}

// replayConverseToOpenAI sends a rendered assistant turn back through Converse
// ingress and returns the reasoning items the OpenAI-family upstream receives.
func replayConverseToOpenAI(t *testing.T, modelID string, assistant []BedrockContentBlock) []schemas.ResponsesMessage {
	t.Helper()
	raw, err := sonic.Marshal(assistant)
	require.NoError(t, err)
	var replayed []BedrockContentBlock
	require.NoError(t, sonic.Unmarshal(raw, &replayed))
	req := &BedrockConverseRequest{
		ModelID: modelID,
		Messages: []BedrockMessage{
			{Role: BedrockMessageRoleUser, Content: []BedrockContentBlock{{Text: schemas.Ptr("how many legs do 11 spiders have?")}}},
			{Role: BedrockMessageRoleAssistant, Content: replayed},
			{Role: BedrockMessageRoleUser, Content: []BedrockContentBlock{{Text: schemas.Ptr("and 12?")}}},
		},
	}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	bifrostReq, err := req.ToBifrostResponsesRequest(ctx)
	require.NoError(t, err)
	upstream := openai.ToOpenAIResponsesRequest(ctx, bifrostReq)
	require.NotNil(t, upstream)
	var reasoning []schemas.ResponsesMessage
	for _, item := range upstream.Input.OpenAIResponsesRequestInputArray {
		if item.Type != nil && *item.Type == schemas.ResponsesMessageTypeReasoning {
			reasoning = append(reasoning, item)
		}
	}
	return reasoning
}

// A Converse reply is one assistant message, so every reasoning item of an
// OpenAI-family response lands in it. Replay used to fold all of them into one
// item: the first id and token won, and the others were stripped as content-block
// signatures before reaching the upstream. Each item must come back on its own,
// with its own id and token, in order.
func TestConverseReplayKeepsEachReasoningItem(t *testing.T) {
	const secondToken = "gAAAAABo2y-Second_reasoning-token_8Zr2vJ3mNcY0tW5bQ=="
	summarized := func(id, token string) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{
			ID:   schemas.Ptr(id),
			Type: schemas.Ptr(schemas.ResponsesMessageTypeReasoning),
			ResponsesReasoning: &schemas.ResponsesReasoning{
				Summary:          []schemas.ResponsesReasoningSummary{{Type: "summary_text", Text: "step for " + id}},
				EncryptedContent: schemas.Ptr(token),
			},
		}
	}
	redacted := func(id, token string) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{
			ID:   schemas.Ptr(id),
			Type: schemas.Ptr(schemas.ResponsesMessageTypeReasoning),
			ResponsesReasoning: &schemas.ResponsesReasoning{
				Summary:          []schemas.ResponsesReasoningSummary{},
				EncryptedContent: schemas.Ptr(token),
			},
		}
	}
	for name, second := range map[string]func(id, token string) schemas.ResponsesMessage{
		"two summarized items":          summarized,
		"summarized then redacted item": redacted,
	} {
		t.Run(name, func(t *testing.T) {
			resp, err := ToBedrockConverseResponse(&schemas.BifrostResponsesResponse{
				Model: "gpt-5.6-luna",
				Output: []schemas.ResponsesMessage{
					summarized("rs_first0d858eaabfe10a85016abb4673", foreignReasoningToken),
					second("rs_second7c2f0068f3a1d2c4b8e19c0a11", secondToken),
					{
						Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
						Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
						Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{
							{Type: schemas.ResponsesOutputMessageContentTypeText, Text: schemas.Ptr("88")},
						}},
					},
				},
				ExtraFields: schemas.BifrostResponseExtraFields{
					RoutingInfo: schemas.RoutingInfo{Provider: schemas.Azure, Model: "gpt-5.6-luna"},
				},
			})
			require.NoError(t, err)
			reasoning := replayConverseToOpenAI(t, "azure/gpt-5.6-luna", resp.Output.Message.Content)
			require.Len(t, reasoning, 2, "each reasoning item must reach the upstream on its own")
			for i, want := range []struct{ id, token string }{
				{"rs_first0d858eaabfe10a85016abb4673", foreignReasoningToken},
				{"rs_second7c2f0068f3a1d2c4b8e19c0a11", secondToken},
			} {
				require.NotNil(t, reasoning[i].ID)
				require.Equal(t, want.id, *reasoning[i].ID, "item %d", i)
				require.NotNil(t, reasoning[i].ResponsesReasoning.EncryptedContent, "item %d", i)
				require.Equal(t, want.token, *reasoning[i].ResponsesReasoning.EncryptedContent, "item %d must carry its own token", i)
			}
		})
	}
}

// requireReplayableClaudeReasoning checks the reasoning items of a Responses output as a
// client receives them. Pass-through clients replay content as it came; Codex, LangChain
// streaming and the AI SDK rebuild reasoning items from summary and encrypted_content only.
// So every reasoning item has a summary array and no string content, and each signed
// thinking block is an item of its own carrying its text in content and summary and its
// signature on the block and, labelled, in encrypted_content. thinking maps each signature
// to its block's text; redacted lists the redacted_thinking data in order.
func requireReplayableClaudeReasoning(t *testing.T, output []schemas.ResponsesMessage, thinking map[string]string, redacted []string) {
	t.Helper()
	raw, err := sonic.Marshal(output)
	require.NoError(t, err)
	seenThinking := map[string]bool{}
	var seenRedacted []string
	for _, item := range gjson.ParseBytes(raw).Array() {
		if item.Get("type").String() != "reasoning" {
			continue
		}
		require.True(t, item.Get("summary").IsArray(), "summary must be an array: %s", item.Raw)
		if content := item.Get("content"); content.Exists() {
			require.True(t, content.IsArray(), "content must be omitted or an array: %s", item.Raw)
		}
		kind, payload, ok := schemas.ClaudeReasoningToken(item.Get("encrypted_content").String())
		require.True(t, ok, "encrypted_content must carry the labelled Claude token: %s", item.Raw)
		if kind == schemas.ReasoningTokenKindRedacted {
			require.False(t, item.Get("content").Exists(), "redacted thinking has no content: %s", item.Raw)
			require.Empty(t, item.Get("summary").Array(), "%s", item.Raw)
			seenRedacted = append(seenRedacted, payload)
			continue
		}
		text, want := thinking[payload]
		require.True(t, want, "unexpected signature %q: %s", payload, item.Raw)
		// Claude's thinking text is a summary of its reasoning, never the raw chain of thought
		// that OpenAI's reasoning_text content carries: it goes in summary only.
		require.False(t, item.Get("content").Exists(), "signed thinking carries its text in summary only: %s", item.Raw)
		summary := item.Get("summary").Array()
		if text == "" {
			require.Empty(t, summary, "%s", item.Raw)
		} else {
			require.Len(t, summary, 1, "%s", item.Raw)
			require.Equal(t, "summary_text", summary[0].Get("type").String(), "%s", item.Raw)
			require.Equal(t, text, summary[0].Get("text").String(), "%s", item.Raw)
		}
		seenThinking[payload] = true
	}
	require.Len(t, seenThinking, len(thinking), "every signed thinking block needs its own item: %s", raw)
	require.Equal(t, redacted, seenRedacted, "%s", raw)
}

func TestConverseResponseClaudeThinkingCarriesEveryReplayField(t *testing.T) {
	resp := &BedrockConverseResponse{Output: &BedrockConverseOutput{Message: &BedrockMessage{
		Role: BedrockMessageRoleAssistant,
		Content: []BedrockContentBlock{
			{ReasoningContent: &BedrockReasoningContent{ReasoningText: &BedrockReasoningContentText{Text: new("plan"), Signature: new("sig-a")}}},
			{ReasoningContent: &BedrockReasoningContent{ReasoningText: &BedrockReasoningContentText{Text: new("more"), Signature: new("sig-b")}}},
			{ReasoningContent: &BedrockReasoningContent{RedactedContent: new(claudeRedactedBlob1)}},
			{Text: new("Hi")},
		},
	}}}
	out, err := resp.ToBifrostResponsesResponse(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), claudeConverseModel)
	require.NoError(t, err)
	requireReplayableClaudeReasoning(t, out.Output, map[string]string{"sig-a": "plan", "sig-b": "more"}, []string{claudeRedactedData1})
}

// A Claude thinking item carries its signature on the content block and, labelled, in
// encrypted_content. A Converse client gets it once, as the signed reasoningText block, from
// a Claude turn served by any host.
func TestConverseResponseRendersClaudeThinkingOnce(t *testing.T) {
	summary := func(text string) []schemas.ResponsesReasoningSummary {
		if text == "" {
			return []schemas.ResponsesReasoningSummary{}
		}
		return []schemas.ResponsesReasoningSummary{{Type: schemas.ResponsesReasoningContentBlockTypeSummaryText, Text: text}}
	}
	item := func(text string, contentSignature *string, withContent bool, label bool) *schemas.ResponsesMessage {
		msg := &schemas.ResponsesMessage{ID: new("rs_1"), Type: new(schemas.ResponsesMessageTypeReasoning),
			ResponsesReasoning: &schemas.ResponsesReasoning{Summary: summary(text)}}
		if withContent {
			msg.Content = &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{reasoningTextBlock(text, contentSignature)}}
		}
		if label {
			msg.ResponsesReasoning.EncryptedContent = new(claudeSignatureLabel(claudeThinkingSig))
		}
		return msg
	}
	// Every shape a client holds a Claude thinking item in: what Bifrost returns, what each
	// kind of client sends back, and what earlier Bifrost versions returned.
	for name, tc := range map[string]struct {
		msg  *schemas.ResponsesMessage
		text string
	}{
		"Bifrost's item (signature only in the label)":    {item("plan", nil, true, true), "plan"},
		"signature on the content block and in the label": {item("plan", new(claudeThinkingSig), true, true), "plan"},
		"text and label, no summary (Codex, pydantic-ai)": {func() *schemas.ResponsesMessage {
			m := item("plan", nil, true, true)
			m.ResponsesReasoning.Summary = summary("")
			return m
		}(), "plan"},
		"summary and label only (AI SDK, LangChain streams)": {item("plan", nil, false, true), "plan"},
		"thinking display omitted (empty text)":              {item("", nil, true, true), ""},
		"signature on the content block only (v2.10)":        {item("plan", new(claudeThinkingSig), true, false), "plan"},
	} {
		for _, foreign := range []bool{false, true} {
			blocks := convertBifrostReasoningToConverseResponseReasoning(tc.msg, foreign, false)
			require.Len(t, blocks, 1, "%s, foreign=%v: %+v", name, foreign, blocks)
			require.NotNil(t, blocks[0].ReasoningContent.ReasoningText, "%s, foreign=%v", name, foreign)
			require.NotNil(t, blocks[0].ReasoningContent.ReasoningText.Signature, "%s, foreign=%v: signature lost", name, foreign)
			require.Equal(t, claudeThinkingSig, *blocks[0].ReasoningContent.ReasoningText.Signature, "%s, foreign=%v", name, foreign)
			require.Equal(t, tc.text, *blocks[0].ReasoningContent.ReasoningText.Text, "%s, foreign=%v", name, foreign)
		}
	}
}
