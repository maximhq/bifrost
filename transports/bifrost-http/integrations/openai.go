package integrations

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/bytedance/sonic"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/providers/openai"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"

	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/tidwall/gjson"
	"github.com/valyala/fasthttp"
)

// setAzureModelName sets the model name for Azure requests with proper prefix handling
// When deploymentID is present, it always takes precedence over the request body model
// to avoid deployment/model mismatches.
func setAzureModelName(currentModel, deploymentID string) string {
	if deploymentID != "" {
		return "azure/" + deploymentID
	} else if currentModel != "" && !strings.HasPrefix(currentModel, "azure/") {
		return "azure/" + currentModel
	}
	return currentModel
}

// OpenAIRouter holds route registrations for OpenAI endpoints.
// It supports standard chat completions, speech synthesis, audio transcription, and streaming capabilities with OpenAI-specific formatting.
type OpenAIRouter struct {
	*GenericRouter
}

// azureEndpointStarters is the fixed set of path segments that can follow a
// deployment-id in Azure OpenAI URLs.
var azureEndpointStarters = map[string]bool{
	"chat":        true,
	"audio":       true,
	"images":      true,
	"completions": true,
	"embeddings":  true,
	"responses":   true,
	"models":      true,
}

// IsAzureSDKRequest reports whether the request originates from the Azure OpenAI
// SDK by inspecting the User-Agent header directly from the HTTP request, or arrives
// on the /azure resource mount, whose URL already names Azure.
// This avoids any ordering dependency on AzureEndpointPreHook.
func IsAzureSDKRequest(ctx *fasthttp.RequestCtx) bool {
	return strings.Contains(string(ctx.UserAgent()), "AzureOpenAI") || bytes.HasPrefix(ctx.Path(), azureOpenAIMountPrefix)
}

func hydrateOpenAIRequestFromLargePayloadMetadata(ctx *fasthttp.RequestCtx, bifrostCtx *schemas.BifrostContext, req interface{}) {
	if bifrostCtx == nil {
		return
	}
	isLargePayload, _ := bifrostCtx.Value(schemas.BifrostContextKeyLargePayloadMode).(bool)
	if !isLargePayload {
		return
	}
	metadata := resolveLargePayloadMetadata(bifrostCtx)
	if metadata == nil {
		return
	}

	streamRequested := false
	hasStream := metadata.StreamRequested != nil
	if hasStream {
		streamRequested = *metadata.StreamRequested
	}

	switch r := req.(type) {
	case *openai.OpenAITextCompletionRequest:
		if r.Model == "" {
			r.Model = metadata.Model
		}
		if hasStream && r.Stream == nil {
			r.Stream = schemas.Ptr(streamRequested)
		}
	case *openai.OpenAIChatRequest:
		if r.Model == "" {
			r.Model = metadata.Model
		}
		if hasStream && r.Stream == nil {
			r.Stream = schemas.Ptr(streamRequested)
		}
	case *openai.OpenAIResponsesRequest:
		if r.Model == "" {
			r.Model = metadata.Model
		}
		if hasStream && r.Stream == nil {
			r.Stream = schemas.Ptr(streamRequested)
		}
	case *openai.OpenAICompactionRequest:
		if r.Model == "" {
			r.Model = metadata.Model
		}
	case *openai.OpenAIEmbeddingRequest:
		if r.Model == "" {
			r.Model = metadata.Model
		}
	case *openai.OpenAISpeechRequest:
		if r.Model == "" {
			r.Model = metadata.Model
		}
		if hasStream && streamRequested && r.StreamFormat == nil {
			r.StreamFormat = schemas.Ptr("sse")
		}
	case *openai.OpenAITranscriptionRequest:
		if r.Model == "" {
			r.Model = metadata.Model
		}
		if hasStream && r.Stream == nil {
			r.Stream = schemas.Ptr(streamRequested)
		}
	case *openai.OpenAIImageGenerationRequest:
		if r.Model == "" {
			r.Model = metadata.Model
		}
		if hasStream && r.Stream == nil {
			r.Stream = schemas.Ptr(streamRequested)
		}
	case *openai.OpenAIImageEditRequest:
		if r.Model == "" {
			r.Model = metadata.Model
		}
		if hasStream && r.Stream == nil {
			r.Stream = schemas.Ptr(streamRequested)
		}
	case *openai.OpenAIImageVariationRequest:
		if r.Model == "" {
			r.Model = metadata.Model
		}
	case *openai.OpenAIVideoGenerationRequest:
		if r.Model == "" {
			r.Model = metadata.Model
		}
	}
}

// openAILargePayloadPreHook populates model + stream from LargePayloadMetadata
// when body parsing is skipped under large payload mode. An Azure SDK's direct key is
// marked as Azure's, so a bare model goes to Azure when the catalog lists it there or nowhere.
func openAILargePayloadPreHook(ctx *fasthttp.RequestCtx, bifrostCtx *schemas.BifrostContext, req interface{}) error {
	hydrateOpenAIRequestFromLargePayloadMetadata(ctx, bifrostCtx, req)
	schemas.ExtractAndSetUserAgentFromHeaders(extractHeadersFromRequest(ctx), bifrostCtx)
	if _, direct := bifrostCtx.Value(schemas.BifrostContextKeyDirectKey).(schemas.Key); direct && IsAzureSDKRequest(ctx) {
		bifrostCtx.SetValue(schemas.BifrostContextKeyIsAzureUserAgent, true)
	}
	return nil
}

func AzureEndpointPreHook(handlerStore lib.HandlerStore) func(ctx *fasthttp.RequestCtx, bifrostCtx *schemas.BifrostContext, req interface{}) error {
	return func(ctx *fasthttp.RequestCtx, bifrostCtx *schemas.BifrostContext, req interface{}) error {
		hydrateOpenAIRequestFromLargePayloadMetadata(ctx, bifrostCtx, req)
		schemas.ExtractAndSetUserAgentFromHeaders(extractHeadersFromRequest(ctx), bifrostCtx)

		// -----------------------------
		// Parse deploymentPath wildcard
		// -----------------------------

		deploymentPathRaw := ctx.UserValue("deploymentPath")
		if deploymentPathRaw == nil {
			return nil
		}

		deploymentPath, ok := deploymentPathRaw.(string)
		if !ok {
			return nil
		}

		// Guard against empty input before splitting
		if deploymentPath == "" {
			return nil
		}

		// Example:
		// gpt-4o/chat/completions
		// openai/gpt-4o/chat/completions
		// huggingface/fal-ai/flux/dev/images/generations

		parts := strings.Split(deploymentPath, "/")

		if len(parts) < 1 {
			return nil
		}

		// Find endpoint start
		endpointIndex := -1
		for i, p := range parts {
			if azureEndpointStarters[p] {
				endpointIndex = i
				break
			}
		}

		if endpointIndex == -1 {
			return errors.New("invalid azure deployment path")
		}

		deploymentParts := parts[:endpointIndex]

		if len(deploymentParts) == 0 {
			return errors.New("missing deployment id")
		}

		var deploymentProviderStr string
		var deploymentIDStr string

		// provider/deployment-id OR deployment-id
		if len(deploymentParts) >= 2 {
			deploymentProviderStr = deploymentParts[0]
			deploymentIDStr = strings.Join(deploymentParts[1:], "/")
		} else {
			deploymentIDStr = deploymentParts[0]
		}

		// -----------------------------
		// Set Model
		// -----------------------------

		setModel := func(currentModel string) string {
			if deploymentProviderStr != "" {
				return deploymentProviderStr + "/" + deploymentIDStr
			}
			return setAzureModelName(currentModel, deploymentIDStr)
		}

		switch r := req.(type) {
		case *openai.OpenAITextCompletionRequest:
			r.Model = setModel(r.Model)

		case *openai.OpenAIChatRequest:
			r.Model = setModel(r.Model)
			if deploymentProviderStr == "" || schemas.ModelProvider(deploymentProviderStr) == schemas.Azure {
				forwardAzureDeploymentChatFields(ctx, bifrostCtx, r)
			}

		case *openai.OpenAIResponsesRequest:
			r.Model = setModel(r.Model)

		case *openai.OpenAISpeechRequest:
			r.Model = setModel(r.Model)

		case *openai.OpenAITranscriptionRequest:
			r.Model = setModel(r.Model)

		case *openai.OpenAIEmbeddingRequest:
			r.Model = setModel(r.Model)

		case *openai.OpenAIImageGenerationRequest:
			r.Model = setModel(r.Model)

		case *openai.OpenAIImageEditRequest:
			r.Model = setModel(r.Model)

		case *openai.OpenAIImageVariationRequest:
			r.Model = setModel(r.Model)

		case *schemas.BifrostListModelsRequest:
			if deploymentProviderStr != "" {
				r.Provider = schemas.ModelProvider(deploymentProviderStr)
			} else {
				r.Provider = schemas.Azure
			}
		}

		return nil
	}
}

// forwardAzureDeploymentChatFields keeps the top-level fields of an Azure
// deployments chat body that OpenAIChatRequest does not model (On Your Data
// data_sources, or a field a newer Azure SDK sends) and turns on extra-params
// passthrough, so they reach the deployment as the Azure SDK sent them instead
// of being dropped at decode. The route is Azure's own wire, so no header is
// needed; it is called only when the deployment resolves to Azure, since a
// provider-prefixed path names a provider whose wire these fields are not.
// Fields nested under extra_params (lifted by the router when the passthrough
// header is set) win over a top-level field of the same name. A large payload
// is streamed unparsed and is left alone.
func forwardAzureDeploymentChatFields(ctx *fasthttp.RequestCtx, bifrostCtx *schemas.BifrostContext, req *openai.OpenAIChatRequest) {
	if bifrostCtx == nil {
		return
	}
	if isLargePayload, _ := bifrostCtx.Value(schemas.BifrostContextKeyLargePayloadMode).(bool); isLargePayload {
		return
	}
	unknown := openai.OpenAIChatRequestUnknownFields(ctx.Request.Body())
	if len(unknown) == 0 {
		return
	}
	for name, value := range req.ExtraParams {
		unknown[name] = value
	}
	req.SetExtraParams(unknown)
	bifrostCtx.SetValue(schemas.BifrostContextKeyPassthroughExtraParams, true)
	// An On Your Data request goes to the deployments route, which takes an api-version: the
	// caller's picks the Azure API contract its code expects, so the provider sends it instead
	// of its own default. Recorded only here, so a plain chat request sets nothing on the context.
	if _, onYourData := unknown["data_sources"]; onYourData {
		if version := ctx.QueryArgs().Peek("api-version"); len(version) > 0 {
			bifrostCtx.SetValue(schemas.BifrostContextKeyAzureDeploymentAPIVersion, string(version))
		}
	}
}

// openAIRawPassthrough reports whether the raw upstream bytes are already the
// caller's OpenAI wire format. A converted request (chat served through Responses,
// text through chat, Responses through chat) carries the other API's raw bytes, so
// the Bifrost response is serialized instead. Restored custom tools also
// change the event shape and may suppress wrapper-only frames.
func openAIRawPassthrough(extra *schemas.BifrostResponseExtraFields) bool {
	return extra.Provider == schemas.OpenAI && extra.RawResponse != nil && extra.ConvertedRequestType == "" && !extra.CustomToolsRestored
}

// openAIResponsesWireConverter maps a Bifrost responses payload to the OpenAI wire JSON shape.
func openAIResponsesWireConverter(ctx *schemas.BifrostContext, resp *schemas.BifrostResponsesResponse) (interface{}, error) {
	if resp == nil {
		return nil, nil
	}
	if openAIRawPassthrough(&resp.ExtraFields) {
		return resp.ExtraFields.RawResponse, nil
	}
	return openAIWireCostResponse(resp.WithDefaults()), nil
}

// openAIChatStreamWireConverter frames raw upstream payloads at the HTTP boundary.
// The provider buffers non-forwarding frames (such as finish and usage) in one
// RawResponse separated by blank lines. SendEvent adds only one data prefix, so
// a bundle must be emitted as preformatted SSE with a prefix on every frame.
// Keep the raw capture itself unchanged for logging and plugins.
func openAIChatStreamWireConverter(_ *schemas.BifrostContext, resp *schemas.BifrostChatResponse) (string, interface{}, error) {
	if openAIRawPassthrough(&resp.ExtraFields) {
		raw := resp.ExtraFields.RawResponse
		if frames, ok := raw.(string); ok && strings.Contains(frames, "\n\n") {
			var framed strings.Builder
			framed.Grow(len(frames) + 8*(strings.Count(frames, "\n\n")+1))
			for frame := range strings.SplitSeq(frames, "\n\n") {
				if frame == "" {
					continue
				}
				framed.WriteString("data: ")
				framed.WriteString(frame)
				framed.WriteString("\n\n")
			}
			return "", framed.String(), nil
		}
		return "", raw, nil
	}
	return "", openAIWireCostResponse(resp), nil
}

// openAIChatMessagesShortCircuit rejects missing roles before provider conversion or streaming.
func openAIChatMessagesShortCircuit(ctx *fasthttp.RequestCtx, bifrostCtx *schemas.BifrostContext, req interface{}) (bool, error) {
	chatReq, ok := req.(*openai.OpenAIChatRequest)
	if !ok {
		return false, nil
	}
	// Large-payload passthrough has routing metadata but no parsed message body.
	if isLargePayload, _ := bifrostCtx.Value(schemas.BifrostContextKeyLargePayloadMode).(bool); isLargePayload {
		return false, nil
	}
	for i := range chatReq.Messages {
		if chatReq.Messages[i].Role != "" {
			continue
		}
		bifrostErr := newBifrostErrorWithCode(nil, fmt.Sprintf("messages[%d].role is required", i), fasthttp.StatusBadRequest)
		bifrostErr.Error.Type = schemas.Ptr("invalid_request_error")
		payload, err := providerUtils.MarshalSorted(bifrostErr)
		if err != nil {
			return true, err
		}
		ctx.SetStatusCode(fasthttp.StatusBadRequest)
		ctx.SetContentType("application/json")
		ctx.SetBody(lib.StripExtraFieldsIfInHeaders(ctx, payload))
		return true, nil
	}
	return false, nil
}

// CreateOpenAIRouteConfigs creates route configurations for OpenAI endpoints.
func CreateOpenAIRouteConfigs(pathPrefix string, handlerStore lib.HandlerStore) []RouteConfig {
	var routes []RouteConfig

	routes = append(routes, RouteConfig{
		Type:   RouteConfigTypeOpenAI,
		Path:   pathPrefix + "/openai/deployments/{deploymentPath:*}",
		Method: "POST",
		GetHTTPRequestType: func(ctx *fasthttp.RequestCtx) schemas.RequestType {
			deploymentPathVal, ok := ctx.UserValue("deploymentPath").(string)
			if !ok {
				return schemas.UnknownRequest
			}
			path := deploymentPathVal

			switch {
			case strings.HasSuffix(path, "/chat/completions"):
				return schemas.ChatCompletionRequest

			case strings.HasSuffix(path, "/responses/input_tokens"):
				return schemas.CountTokensRequest

			case strings.HasSuffix(path, "/responses"):
				return schemas.ResponsesRequest

			case strings.HasSuffix(path, "/completions"):
				return schemas.TextCompletionRequest

			case strings.HasSuffix(path, "/embeddings"):
				return schemas.EmbeddingRequest

			case strings.HasSuffix(path, "/audio/speech"):
				return schemas.SpeechRequest

			case strings.HasSuffix(path, "/audio/transcriptions"):
				return schemas.TranscriptionRequest

			case strings.HasSuffix(path, "/images/generations"):
				return schemas.ImageGenerationRequest

			case strings.HasSuffix(path, "/images/edits"):
				return schemas.ImageEditRequest

			case strings.HasSuffix(path, "/images/variations"):
				return schemas.ImageVariationRequest
			}

			return schemas.UnknownRequest
		},
		GetRequestTypeInstance: func(ctx context.Context) interface{} {
			if requestType, ok := ctx.Value(schemas.BifrostContextKeyHTTPRequestType).(schemas.RequestType); ok {
				switch requestType {
				case schemas.ChatCompletionRequest:
					return &openai.OpenAIChatRequest{}
				case schemas.ResponsesRequest, schemas.CountTokensRequest:
					return &openai.OpenAIResponsesRequest{}
				case schemas.TextCompletionRequest:
					return &openai.OpenAITextCompletionRequest{}
				case schemas.EmbeddingRequest:
					return &openai.OpenAIEmbeddingRequest{}
				case schemas.SpeechRequest:
					return &openai.OpenAISpeechRequest{}
				case schemas.TranscriptionRequest:
					return &openai.OpenAITranscriptionRequest{}
				case schemas.ImageGenerationRequest:
					return &openai.OpenAIImageGenerationRequest{}
				case schemas.ImageEditRequest:
					return &openai.OpenAIImageEditRequest{}
				case schemas.ImageVariationRequest:
					return &openai.OpenAIImageVariationRequest{}
				default:
					return &openai.OpenAIChatRequest{}
				}
			}
			return &openai.OpenAIChatRequest{}
		},
		// Dynamic RequestParser: dispatch to the correct multipart parser for
		// transcription/image-edit/image-variation, fall through to default JSON
		// parsing (nil return) for everything else.
		RequestParser: func(ctx *fasthttp.RequestCtx, req interface{}) error {
			switch req.(type) {
			case *openai.OpenAITranscriptionRequest:
				return parseTranscriptionMultipartRequest(ctx, req)
			case *openai.OpenAIImageEditRequest:
				return parseOpenAIImageEditMultipartRequest(ctx, req)
			case *openai.OpenAIImageVariationRequest:
				return parseOpenAIImageVariationMultipartRequest(ctx, req)
			default:
				// JSON-based request — parse manually here since returning nil
				// would mean "no error, parsing done" but body wasn't parsed.
				rawBody := ctx.Request.Body()
				if len(rawBody) > 0 {
					return sonic.Unmarshal(rawBody, req)
				}
				return nil
			}
		},
		RequestConverter: func(ctx *schemas.BifrostContext, req interface{}) (*schemas.BifrostRequest, error) {
			if openaiReq, ok := req.(*openai.OpenAIChatRequest); ok {
				return &schemas.BifrostRequest{
					ChatRequest: openaiReq.ToBifrostChatRequest(ctx),
				}, nil
			} else if openaiReq, ok := req.(*openai.OpenAIResponsesRequest); ok {
				if reqType, _ := ctx.Value(schemas.BifrostContextKeyHTTPRequestType).(schemas.RequestType); reqType == schemas.CountTokensRequest {
					return &schemas.BifrostRequest{
						CountTokensRequest: openaiReq.ToBifrostResponsesRequest(ctx),
					}, nil
				}
				return &schemas.BifrostRequest{
					ResponsesRequest: openaiReq.ToBifrostResponsesRequest(ctx),
				}, nil
			} else if openaiReq, ok := req.(*openai.OpenAITextCompletionRequest); ok {
				return &schemas.BifrostRequest{
					TextCompletionRequest: openaiReq.ToBifrostTextCompletionRequest(ctx),
				}, nil
			} else if openaiReq, ok := req.(*openai.OpenAIEmbeddingRequest); ok {
				embReq, err := openaiReq.ToBifrostEmbeddingRequest(ctx)
				if err != nil {
					return nil, err
				}
				return &schemas.BifrostRequest{
					EmbeddingRequest: embReq,
				}, nil
			} else if openaiReq, ok := req.(*openai.OpenAISpeechRequest); ok {
				return &schemas.BifrostRequest{
					SpeechRequest: openaiReq.ToBifrostSpeechRequest(ctx),
				}, nil
			} else if openaiReq, ok := req.(*openai.OpenAITranscriptionRequest); ok {
				return &schemas.BifrostRequest{
					TranscriptionRequest: openaiReq.ToBifrostTranscriptionRequest(ctx),
				}, nil
			} else if openaiReq, ok := req.(*openai.OpenAIImageGenerationRequest); ok {
				return &schemas.BifrostRequest{
					ImageGenerationRequest: openaiReq.ToBifrostImageGenerationRequest(ctx),
				}, nil
			} else if openaiReq, ok := req.(*openai.OpenAIImageEditRequest); ok {
				return &schemas.BifrostRequest{
					ImageEditRequest: openaiReq.ToBifrostImageEditRequest(ctx),
				}, nil
			} else if openaiReq, ok := req.(*openai.OpenAIImageVariationRequest); ok {
				return &schemas.BifrostRequest{
					ImageVariationRequest: openaiReq.ToBifrostImageVariationRequest(ctx),
				}, nil
			}
			return nil, errors.New("invalid request type")
		},
		ChatResponseConverter: func(ctx *schemas.BifrostContext, resp *schemas.BifrostChatResponse) (interface{}, error) {
			if openAIRawPassthrough(&resp.ExtraFields) {
				return resp.ExtraFields.RawResponse, nil
			}
			return openAIWireCostResponse(resp), nil
		},
		TextResponseConverter: func(ctx *schemas.BifrostContext, resp *schemas.BifrostTextCompletionResponse) (interface{}, error) {
			if openAIRawPassthrough(&resp.ExtraFields) {
				return resp.ExtraFields.RawResponse, nil
			}
			return openAIWireCostResponse(resp), nil
		},
		EmbeddingResponseConverter: func(ctx *schemas.BifrostContext, resp *schemas.BifrostEmbeddingResponse) (interface{}, error) {
			if resp.ExtraFields.Provider == schemas.OpenAI {
				if resp.ExtraFields.RawResponse != nil {
					return resp.ExtraFields.RawResponse, nil
				}
			}
			return resp, nil
		},
		// No SpeechResponseConverter: like /v1/audio/speech, the router then writes the raw
		// audio bytes, which is what the Azure OpenAI SDK reads. A converter's return value is
		// JSON-encoded, which turned the audio into {"audio":"<base64>"}.
		TranscriptionResponseConverter: func(ctx *schemas.BifrostContext, resp *schemas.BifrostTranscriptionResponse) (interface{}, error) {
			if schemas.IsPlainTextTranscriptionFormat(resp.ResponseFormat) {
				return []byte(resp.Text), nil
			}
			if resp.ExtraFields.Provider == schemas.OpenAI {
				if resp.ExtraFields.RawResponse != nil {
					return resp.ExtraFields.RawResponse, nil
				}
			}
			return resp, nil
		},
		ImageGenerationResponseConverter: func(ctx *schemas.BifrostContext, resp *schemas.BifrostImageGenerationResponse) (interface{}, error) {
			if resp.ExtraFields.Provider == schemas.OpenAI {
				if resp.ExtraFields.RawResponse != nil {
					return resp.ExtraFields.RawResponse, nil
				}
			}
			return openAIWireCostResponse(resp), nil
		},
		ResponsesResponseConverter: openAIResponsesWireConverter,
		StreamConfig: &StreamConfig{
			ChatStreamResponseConverter: openAIChatStreamWireConverter,
			TextStreamResponseConverter: func(ctx *schemas.BifrostContext, resp *schemas.BifrostTextCompletionResponse) (string, interface{}, error) {
				if openAIRawPassthrough(&resp.ExtraFields) {
					return "", resp.ExtraFields.RawResponse, nil
				}
				return "", openAIWireCostResponse(resp), nil
			},
			SpeechStreamResponseConverter: func(ctx *schemas.BifrostContext, resp *schemas.BifrostSpeechStreamResponse) (string, interface{}, error) {
				if resp.ExtraFields.Provider == schemas.OpenAI {
					if resp.ExtraFields.RawResponse != nil {
						return "", resp.ExtraFields.RawResponse, nil
					}
				}
				return "", resp, nil
			},
			TranscriptionStreamResponseConverter: func(ctx *schemas.BifrostContext, resp *schemas.BifrostTranscriptionStreamResponse) (string, interface{}, error) {
				if resp.ExtraFields.Provider == schemas.OpenAI {
					if resp.ExtraFields.RawResponse != nil {
						return "", resp.ExtraFields.RawResponse, nil
					}
				}
				return "", resp, nil
			},
			ImageGenerationStreamResponseConverter: func(ctx *schemas.BifrostContext, resp *schemas.BifrostImageGenerationStreamResponse) (string, interface{}, error) {
				if resp.ExtraFields.Provider == schemas.OpenAI {
					if resp.ExtraFields.RawResponse != nil {
						return "", resp.ExtraFields.RawResponse, nil
					}
				}
				return "", openAIWireCostResponse(resp), nil
			},
			ResponsesStreamResponseConverter: func(ctx *schemas.BifrostContext, resp *schemas.BifrostResponsesStreamResponse) (string, interface{}, error) {
				if openAIRawPassthrough(&resp.ExtraFields) {
					return string(resp.Type), resp.ExtraFields.RawResponse, nil
				}
				converted := resp.WithDefaults()
				if converted == nil {
					return "", nil, nil
				}
				return string(resp.Type), openAIWireCostResponse(converted), nil
			},
			ErrorConverter: func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
				return err
			},
		},
		ErrorConverter: func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
			return err
		},
		PreCallback:  AzureEndpointPreHook(handlerStore),
		ShortCircuit: openAIChatMessagesShortCircuit,
	})

	// Chat completions endpoint
	for _, path := range []string{
		"/v1/chat/completions",
		"/chat/completions",
	} {
		routes = append(routes, RouteConfig{
			Type:         RouteConfigTypeOpenAI,
			Path:         pathPrefix + path,
			Method:       "POST",
			PreCallback:  openAILargePayloadPreHook,
			ShortCircuit: openAIChatMessagesShortCircuit,
			GetHTTPRequestType: func(ctx *fasthttp.RequestCtx) schemas.RequestType {
				return schemas.ChatCompletionRequest
			},
			GetRequestTypeInstance: func(ctx context.Context) interface{} {
				return &openai.OpenAIChatRequest{}
			},
			RequestConverter: func(ctx *schemas.BifrostContext, req interface{}) (*schemas.BifrostRequest, error) {
				if openaiReq, ok := req.(*openai.OpenAIChatRequest); ok {
					br := &schemas.BifrostRequest{
						ChatRequest: openaiReq.ToBifrostChatRequest(ctx),
					}
					return br, nil
				}
				return nil, errors.New("invalid request type")
			},
			ChatResponseConverter: func(ctx *schemas.BifrostContext, resp *schemas.BifrostChatResponse) (interface{}, error) {
				if openAIRawPassthrough(&resp.ExtraFields) {
					return resp.ExtraFields.RawResponse, nil
				}
				// Here we will combine content blocks into a single text block as required by openai SDK
				if len(resp.Choices) == 0 {
					return openAIWireCostResponse(resp), nil
				}
				choice := resp.Choices[0]
				allText := true
				message := choice.ChatNonStreamResponseChoice.Message
				if message == nil || message.Content == nil || message.Content.ContentBlocks == nil {
					return openAIWireCostResponse(resp), nil
				}
				for _, block := range message.Content.ContentBlocks {
					if block.Type != schemas.ChatContentBlockTypeText {
						allText = false
						break
					}
				}
				if !allText || len(message.Content.ContentBlocks) == 0 {
					return openAIWireCostResponse(resp), nil
				}
				var contentStr *string
				contentBlocks := message.Content.ContentBlocks
				var reasoningDetails []schemas.ChatReasoningDetails
				if message.ChatAssistantMessage != nil && message.ChatAssistantMessage.ReasoningDetails != nil {
					reasoningDetails = message.ChatAssistantMessage.ReasoningDetails
				}
				needsCombine := len(contentBlocks) > 1
				if !needsCombine {
					contentStr = contentBlocks[0].Text
				} else {
					var parts []string
					// Then text blocks top to bottom
					for _, block := range contentBlocks {
						if block.Text != nil {
							parts = append(parts, *block.Text)
						}
					}
					joined := strings.Join(parts, "\n\n")
					contentStr = &joined
				}
				if message.ChatAssistantMessage != nil {
					message.ReasoningDetails = reasoningDetails
				}
				message.Content.ContentStr = contentStr
				message.Content.ContentBlocks = nil
				return openAIWireCostResponse(resp), nil
			},
			ErrorConverter: func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
				return err
			},
			StreamConfig: &StreamConfig{
				ChatStreamResponseConverter: openAIChatStreamWireConverter,
				ErrorConverter: func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
					return err
				},
			},
		})
	}

	// Text completions endpoint
	for _, path := range []string{
		"/v1/completions",
		"/completions",
	} {
		routes = append(routes, RouteConfig{
			Type:        RouteConfigTypeOpenAI,
			Path:        pathPrefix + path,
			Method:      "POST",
			PreCallback: openAILargePayloadPreHook,
			GetHTTPRequestType: func(ctx *fasthttp.RequestCtx) schemas.RequestType {
				return schemas.TextCompletionRequest
			},
			GetRequestTypeInstance: func(ctx context.Context) interface{} {
				return &openai.OpenAITextCompletionRequest{}
			},
			RequestConverter: func(ctx *schemas.BifrostContext, req interface{}) (*schemas.BifrostRequest, error) {
				if openaiReq, ok := req.(*openai.OpenAITextCompletionRequest); ok {
					return &schemas.BifrostRequest{
						TextCompletionRequest: openaiReq.ToBifrostTextCompletionRequest(ctx),
					}, nil
				}
				return nil, errors.New("invalid request type")
			},
			TextResponseConverter: func(ctx *schemas.BifrostContext, resp *schemas.BifrostTextCompletionResponse) (interface{}, error) {
				if openAIRawPassthrough(&resp.ExtraFields) {
					return resp.ExtraFields.RawResponse, nil
				}
				return openAIWireCostResponse(resp), nil
			},
			ErrorConverter: func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
				return err
			},
			StreamConfig: &StreamConfig{
				TextStreamResponseConverter: func(ctx *schemas.BifrostContext, resp *schemas.BifrostTextCompletionResponse) (string, interface{}, error) {
					if openAIRawPassthrough(&resp.ExtraFields) {
						return "", resp.ExtraFields.RawResponse, nil
					}
					return "", openAIWireCostResponse(resp), nil
				},
				ErrorConverter: func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
					return err
				},
			},
		})
	}

	// Responses endpoint
	for _, path := range []string{
		"/v1/responses",
		"/responses",
		"/openai/responses",
	} {
		routes = append(routes, RouteConfig{
			Type:   RouteConfigTypeOpenAI,
			Path:   pathPrefix + path,
			Method: "POST",
			GetHTTPRequestType: func(ctx *fasthttp.RequestCtx) schemas.RequestType {
				return schemas.ResponsesRequest
			},
			GetRequestTypeInstance: func(ctx context.Context) interface{} {
				return &openai.OpenAIResponsesRequest{}
			},
			RequestConverter: func(ctx *schemas.BifrostContext, req interface{}) (*schemas.BifrostRequest, error) {
				if openaiReq, ok := req.(*openai.OpenAIResponsesRequest); ok {
					return &schemas.BifrostRequest{
						ResponsesRequest: openaiReq.ToBifrostResponsesRequest(ctx),
					}, nil
				}
				return nil, errors.New("invalid request type")
			},
			ResponsesResponseConverter: openAIResponsesWireConverter,
			AsyncResponsesResponseConverter: func(ctx *schemas.BifrostContext, resp *schemas.AsyncJobResponse, responsesResponseConverter ResponsesResponseConverter) (interface{}, map[string]string, error) {
				bifrostResponse := &schemas.BifrostResponsesResponse{
					ID:     &resp.ID,
					Status: bifrost.Ptr(string(resp.Status)),
				}
				if resp.Status == schemas.AsyncJobStatusCompleted {
					responsesResp, ok := resp.Result.(*schemas.BifrostResponsesResponse)
					if !ok {
						return nil, nil, errors.New("invalid responses response type")
					}
					bifrostResponse = responsesResp
				}
				response, err := responsesResponseConverter(ctx, bifrostResponse)
				if err != nil {
					return nil, nil, err
				}
				return response, nil, nil
			},
			ErrorConverter: func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
				return err
			},
			StreamConfig: &StreamConfig{
				ResponsesStreamResponseConverter: func(ctx *schemas.BifrostContext, resp *schemas.BifrostResponsesStreamResponse) (string, interface{}, error) {
					if openAIRawPassthrough(&resp.ExtraFields) {
						return string(resp.Type), resp.ExtraFields.RawResponse, nil
					}
					converted := resp.WithDefaults()
					if converted == nil {
						return "", nil, nil
					}
					return string(resp.Type), openAIWireCostResponse(converted), nil
				},
				ErrorConverter: func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
					return err
				},
			},
			PreCallback: func(ctx *fasthttp.RequestCtx, bifrostCtx *schemas.BifrostContext, req interface{}) error {
				hydrateOpenAIRequestFromLargePayloadMetadata(ctx, bifrostCtx, req)
				schemas.ExtractAndSetUserAgentFromHeaders(extractHeadersFromRequest(ctx), bifrostCtx)
				if IsAzureSDKRequest(ctx) {
					bifrostCtx.SetValue(schemas.BifrostContextKeyIsAzureUserAgent, true)
				}
				return nil
			},
		})
	}

	// Input tokens endpoint (for counting tokens in a request)
	for _, path := range []string{
		"/v1/responses/input_tokens",
		"/responses/input_tokens",
		"/openai/responses/input_tokens",
	} {
		routes = append(routes, RouteConfig{
			Type:        RouteConfigTypeOpenAI,
			Path:        pathPrefix + path,
			Method:      "POST",
			PreCallback: openAILargePayloadPreHook,
			GetHTTPRequestType: func(ctx *fasthttp.RequestCtx) schemas.RequestType {
				return schemas.CountTokensRequest
			},
			GetRequestTypeInstance: func(ctx context.Context) interface{} {
				return &openai.OpenAIResponsesRequest{}
			},
			RequestConverter: func(ctx *schemas.BifrostContext, req interface{}) (*schemas.BifrostRequest, error) {
				if openaiReq, ok := req.(*openai.OpenAIResponsesRequest); ok {
					return &schemas.BifrostRequest{
						CountTokensRequest: openaiReq.ToBifrostResponsesRequest(ctx),
					}, nil
				}
				return nil, errors.New("invalid request type for input tokens")
			},
			CountTokensResponseConverter: func(ctx *schemas.BifrostContext, resp *schemas.BifrostCountTokensResponse) (interface{}, error) {
				if resp.ExtraFields.Provider == schemas.OpenAI {
					if resp.ExtraFields.RawResponse != nil {
						return resp.ExtraFields.RawResponse, nil
					}
				}
				return resp, nil
			},
			ErrorConverter: func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
				return err
			},
		})
	}

	// Responses lifecycle: GET retrieve
	for _, path := range []string{
		"/v1/responses/{response_id}",
		"/responses/{response_id}",
		"/openai/responses/{response_id}",
	} {
		routes = append(routes, RouteConfig{
			Type:   RouteConfigTypeOpenAI,
			Path:   pathPrefix + path,
			Method: "GET",
			GetHTTPRequestType: func(ctx *fasthttp.RequestCtx) schemas.RequestType {
				return schemas.ResponsesRetrieveRequest
			},
			GetRequestTypeInstance: func(ctx context.Context) interface{} {
				return &schemas.BifrostResponsesRetrieveRequest{}
			},
			PreCallback: extractResponsesLifecycleFromPath(handlerStore),
			RequestConverter: func(ctx *schemas.BifrostContext, req interface{}) (*schemas.BifrostRequest, error) {
				if rr, ok := req.(*schemas.BifrostResponsesRetrieveRequest); ok {
					return &schemas.BifrostRequest{
						RequestType:              schemas.ResponsesRetrieveRequest,
						ResponsesRetrieveRequest: rr,
					}, nil
				}
				return nil, errors.New("invalid responses retrieve request")
			},
			ResponsesResponseConverter: openAIResponsesWireConverter,
			StreamConfig: &StreamConfig{
				ResponsesStreamResponseConverter: func(ctx *schemas.BifrostContext, resp *schemas.BifrostResponsesStreamResponse) (string, interface{}, error) {
					if openAIRawPassthrough(&resp.ExtraFields) {
						return string(resp.Type), resp.ExtraFields.RawResponse, nil
					}
					converted := resp.WithDefaults()
					if converted == nil {
						return "", nil, nil
					}
					return string(resp.Type), openAIWireCostResponse(converted), nil
				},
				ErrorConverter: func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
					return err
				},
			},
			ErrorConverter: func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
				return err
			},
		})
	}

	// Responses lifecycle: DELETE
	for _, path := range []string{
		"/v1/responses/{response_id}",
		"/responses/{response_id}",
		"/openai/responses/{response_id}",
	} {
		routes = append(routes, RouteConfig{
			Type:   RouteConfigTypeOpenAI,
			Path:   pathPrefix + path,
			Method: "DELETE",
			GetHTTPRequestType: func(ctx *fasthttp.RequestCtx) schemas.RequestType {
				return schemas.ResponsesDeleteRequest
			},
			GetRequestTypeInstance: func(ctx context.Context) interface{} {
				return &schemas.BifrostResponsesDeleteRequest{}
			},
			PreCallback: extractResponsesLifecycleFromPath(handlerStore),
			RequestConverter: func(ctx *schemas.BifrostContext, req interface{}) (*schemas.BifrostRequest, error) {
				if dr, ok := req.(*schemas.BifrostResponsesDeleteRequest); ok {
					return &schemas.BifrostRequest{
						RequestType:            schemas.ResponsesDeleteRequest,
						ResponsesDeleteRequest: dr,
					}, nil
				}
				return nil, errors.New("invalid responses delete request")
			},
			ErrorConverter: func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
				return err
			},
		})
	}

	// Responses lifecycle: POST cancel
	for _, path := range []string{
		"/v1/responses/{response_id}/cancel",
		"/responses/{response_id}/cancel",
		"/openai/responses/{response_id}/cancel",
	} {
		routes = append(routes, RouteConfig{
			Type:   RouteConfigTypeOpenAI,
			Path:   pathPrefix + path,
			Method: "POST",
			GetHTTPRequestType: func(ctx *fasthttp.RequestCtx) schemas.RequestType {
				return schemas.ResponsesCancelRequest
			},
			GetRequestTypeInstance: func(ctx context.Context) interface{} {
				return &schemas.BifrostResponsesCancelRequest{}
			},
			PreCallback: extractResponsesLifecycleFromPath(handlerStore),
			RequestConverter: func(ctx *schemas.BifrostContext, req interface{}) (*schemas.BifrostRequest, error) {
				if cr, ok := req.(*schemas.BifrostResponsesCancelRequest); ok {
					return &schemas.BifrostRequest{
						RequestType:            schemas.ResponsesCancelRequest,
						ResponsesCancelRequest: cr,
					}, nil
				}
				return nil, errors.New("invalid responses cancel request")
			},
			ResponsesResponseConverter: openAIResponsesWireConverter,
			ErrorConverter: func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
				return err
			},
		})
	}

	// Responses lifecycle: GET input_items
	for _, path := range []string{
		"/v1/responses/{response_id}/input_items",
		"/responses/{response_id}/input_items",
		"/openai/responses/{response_id}/input_items",
	} {
		routes = append(routes, RouteConfig{
			Type:   RouteConfigTypeOpenAI,
			Path:   pathPrefix + path,
			Method: "GET",
			GetHTTPRequestType: func(ctx *fasthttp.RequestCtx) schemas.RequestType {
				return schemas.ResponsesInputItemsRequest
			},
			GetRequestTypeInstance: func(ctx context.Context) interface{} {
				return &schemas.BifrostResponsesInputItemsRequest{}
			},
			PreCallback: extractResponsesLifecycleFromPath(handlerStore),
			RequestConverter: func(ctx *schemas.BifrostContext, req interface{}) (*schemas.BifrostRequest, error) {
				if ir, ok := req.(*schemas.BifrostResponsesInputItemsRequest); ok {
					return &schemas.BifrostRequest{
						RequestType:                schemas.ResponsesInputItemsRequest,
						ResponsesInputItemsRequest: ir,
					}, nil
				}
				return nil, errors.New("invalid responses input items request")
			},
			ErrorConverter: func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
				return err
			},
		})
	}

	// Compaction endpoint (POST /v1/responses/compact)
	for _, path := range []string{
		"/v1/responses/compact",
		"/responses/compact",
		"/openai/responses/compact",
	} {
		routes = append(routes, RouteConfig{
			Type:   RouteConfigTypeOpenAI,
			Path:   pathPrefix + path,
			Method: "POST",
			PreCallback: func(ctx *fasthttp.RequestCtx, bifrostCtx *schemas.BifrostContext, req interface{}) error {
				hydrateOpenAIRequestFromLargePayloadMetadata(ctx, bifrostCtx, req)
				schemas.ExtractAndSetUserAgentFromHeaders(extractHeadersFromRequest(ctx), bifrostCtx)
				if IsAzureSDKRequest(ctx) {
					bifrostCtx.SetValue(schemas.BifrostContextKeyIsAzureUserAgent, true)
				}
				return nil
			},
			GetHTTPRequestType: func(ctx *fasthttp.RequestCtx) schemas.RequestType {
				return schemas.CompactionRequest
			},
			GetRequestTypeInstance: func(ctx context.Context) interface{} {
				return &openai.OpenAICompactionRequest{}
			},
			RequestConverter: func(ctx *schemas.BifrostContext, req interface{}) (*schemas.BifrostRequest, error) {
				if r, ok := req.(*openai.OpenAICompactionRequest); ok {
					return &schemas.BifrostRequest{
						CompactionRequest: r.ToBifrostCompactionRequest(ctx),
					}, nil
				}
				return nil, errors.New("invalid compaction request type")
			},
			CompactionResponseConverter: func(ctx *schemas.BifrostContext, resp *schemas.BifrostCompactionResponse) (interface{}, error) {
				if resp.ExtraFields.Provider == schemas.OpenAI {
					if resp.ExtraFields.RawResponse != nil {
						return resp.ExtraFields.RawResponse, nil
					}
				}
				return resp, nil
			},
			ErrorConverter: func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
				return err
			},
		})
	}

	// Embeddings endpoint
	for _, path := range []string{
		"/v1/embeddings",
		"/embeddings",
	} {
		routes = append(routes, RouteConfig{
			Type:        RouteConfigTypeOpenAI,
			Path:        pathPrefix + path,
			Method:      "POST",
			PreCallback: openAILargePayloadPreHook,
			GetHTTPRequestType: func(ctx *fasthttp.RequestCtx) schemas.RequestType {
				return schemas.EmbeddingRequest
			},
			GetRequestTypeInstance: func(ctx context.Context) interface{} {
				return &openai.OpenAIEmbeddingRequest{}
			},
			RequestConverter: func(ctx *schemas.BifrostContext, req interface{}) (*schemas.BifrostRequest, error) {
				if embeddingReq, ok := req.(*openai.OpenAIEmbeddingRequest); ok {
					embReq, err := embeddingReq.ToBifrostEmbeddingRequest(ctx)
					if err != nil {
						return nil, err
					}
					return &schemas.BifrostRequest{
						EmbeddingRequest: embReq,
					}, nil
				}
				return nil, errors.New("invalid embedding request type")
			},
			EmbeddingResponseConverter: func(ctx *schemas.BifrostContext, resp *schemas.BifrostEmbeddingResponse) (interface{}, error) {
				if resp.ExtraFields.Provider == schemas.OpenAI {
					if resp.ExtraFields.RawResponse != nil {
						return resp.ExtraFields.RawResponse, nil
					}
				}
				return resp, nil
			},
			ErrorConverter: func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
				return err
			},
		})
	}

	// Decisions endpoint. The route speaks OpenAI's Decisions API, and any
	// decision model can answer: the request is converted to the normalized
	// shape, so Typesafe-based models and emulation serve it as well as
	// OpenAI's own decisions models. It registers no large-payload hook: a
	// decision body is small, and the hook would leave the questions unparsed.
	for _, path := range []string{
		"/v1/decisions",
		"/decisions",
	} {
		routes = append(routes, RouteConfig{
			Type:   RouteConfigTypeOpenAI,
			Path:   pathPrefix + path,
			Method: "POST",
			GetHTTPRequestType: func(ctx *fasthttp.RequestCtx) schemas.RequestType {
				return schemas.DecisionRequest
			},
			GetRequestTypeInstance: func(ctx context.Context) interface{} {
				return &openai.OpenAIDecisionRequest{}
			},
			RequestConverter: func(ctx *schemas.BifrostContext, req interface{}) (*schemas.BifrostRequest, error) {
				decisionReq, ok := req.(*openai.OpenAIDecisionRequest)
				if !ok {
					return nil, errors.New("invalid decision request type")
				}
				bifrostDecisionReq, err := decisionReq.ToBifrostDecisionRequest()
				if err != nil {
					return nil, err
				}
				// The route is OpenAI's wire shape: a field a newer SDK sends
				// always reaches the provider, no header needed.
				if len(decisionReq.ExtraParams) > 0 && ctx != nil {
					ctx.SetValue(schemas.BifrostContextKeyPassthroughExtraParams, true)
				}
				return &schemas.BifrostRequest{DecisionRequest: bifrostDecisionReq}, nil
			},
			DecisionResponseConverter: func(ctx *schemas.BifrostContext, resp *schemas.BifrostDecisionResponse) (interface{}, error) {
				// As on the other OpenAI routes, the upstream body is relayed only
				// when raw responses were asked for; otherwise the normalized
				// response, as plugins left it, is rendered. Custom providers report
				// their own name, so match on the base provider that served it.
				if schemas.ResolveBaseProvider(ctx, resp.ExtraFields.Provider) == schemas.OpenAI && resp.ExtraFields.RawResponse != nil {
					return resp.ExtraFields.RawResponse, nil
				}
				return openai.ToOpenAIDecisionResponse(resp), nil
			},
			ErrorConverter: func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
				return err
			},
		})
	}

	// Speech synthesis endpoint
	for _, path := range []string{
		"/v1/audio/speech",
		"/audio/speech",
	} {
		routes = append(routes, RouteConfig{
			Type:        RouteConfigTypeOpenAI,
			Path:        pathPrefix + path,
			Method:      "POST",
			PreCallback: openAILargePayloadPreHook,
			GetHTTPRequestType: func(ctx *fasthttp.RequestCtx) schemas.RequestType {
				return schemas.SpeechRequest
			},
			GetRequestTypeInstance: func(ctx context.Context) interface{} {
				return &openai.OpenAISpeechRequest{}
			},
			RequestConverter: func(ctx *schemas.BifrostContext, req interface{}) (*schemas.BifrostRequest, error) {
				if speechReq, ok := req.(*openai.OpenAISpeechRequest); ok {
					return &schemas.BifrostRequest{
						SpeechRequest: speechReq.ToBifrostSpeechRequest(ctx),
					}, nil
				}
				return nil, errors.New("invalid speech request type")
			},
			ErrorConverter: func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
				return err
			},
			StreamConfig: &StreamConfig{
				SpeechStreamResponseConverter: func(ctx *schemas.BifrostContext, resp *schemas.BifrostSpeechStreamResponse) (string, interface{}, error) {
					if resp.ExtraFields.Provider == schemas.OpenAI {
						if resp.ExtraFields.RawResponse != nil {
							return "", resp.ExtraFields.RawResponse, nil
						}
					}
					return "", resp, nil
				},
				ErrorConverter: func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
					return err
				},
			},
		})
	}

	// Audio transcription endpoint
	for _, path := range []string{
		"/v1/audio/transcriptions",
		"/audio/transcriptions",
	} {
		routes = append(routes, RouteConfig{
			Type:        RouteConfigTypeOpenAI,
			Path:        pathPrefix + path,
			Method:      "POST",
			PreCallback: openAILargePayloadPreHook,
			GetHTTPRequestType: func(ctx *fasthttp.RequestCtx) schemas.RequestType {
				return schemas.TranscriptionRequest
			},
			GetRequestTypeInstance: func(ctx context.Context) interface{} {
				return &openai.OpenAITranscriptionRequest{}
			},
			RequestParser: parseTranscriptionMultipartRequest, // Handle multipart form parsing
			RequestConverter: func(ctx *schemas.BifrostContext, req interface{}) (*schemas.BifrostRequest, error) {
				if transcriptionReq, ok := req.(*openai.OpenAITranscriptionRequest); ok {
					return &schemas.BifrostRequest{
						TranscriptionRequest: transcriptionReq.ToBifrostTranscriptionRequest(ctx),
					}, nil
				}
				return nil, errors.New("invalid transcription request type")
			},
			TranscriptionResponseConverter: func(ctx *schemas.BifrostContext, resp *schemas.BifrostTranscriptionResponse) (interface{}, error) {
				if schemas.IsPlainTextTranscriptionFormat(resp.ResponseFormat) {
					return []byte(resp.Text), nil
				}
				if resp.ExtraFields.Provider == schemas.OpenAI {
					if resp.ExtraFields.RawResponse != nil {
						return resp.ExtraFields.RawResponse, nil
					}
				}
				return resp, nil
			},
			ErrorConverter: func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
				return err
			},
			StreamConfig: &StreamConfig{
				TranscriptionStreamResponseConverter: func(ctx *schemas.BifrostContext, resp *schemas.BifrostTranscriptionStreamResponse) (string, interface{}, error) {
					if resp.ExtraFields.Provider == schemas.OpenAI {
						if resp.ExtraFields.RawResponse != nil {
							return "", resp.ExtraFields.RawResponse, nil
						}
					}
					return "", resp, nil
				},
				ErrorConverter: func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
					return err
				},
			},
		})
	}

	// Image Generation endpoint
	for _, path := range []string{
		"/v1/images/generations",
		"/images/generations",
	} {
		routes = append(routes, RouteConfig{
			Type:        RouteConfigTypeOpenAI,
			Path:        pathPrefix + path,
			Method:      "POST",
			PreCallback: openAILargePayloadPreHook,
			GetHTTPRequestType: func(ctx *fasthttp.RequestCtx) schemas.RequestType {
				return schemas.ImageGenerationRequest
			},
			GetRequestTypeInstance: func(ctx context.Context) interface{} {
				return &openai.OpenAIImageGenerationRequest{}
			},
			RequestConverter: func(ctx *schemas.BifrostContext, req interface{}) (*schemas.BifrostRequest, error) {
				if imageGenReq, ok := req.(*openai.OpenAIImageGenerationRequest); ok {
					return &schemas.BifrostRequest{
						ImageGenerationRequest: imageGenReq.ToBifrostImageGenerationRequest(ctx),
					}, nil
				}
				return nil, errors.New("invalid image generation request type")
			},
			ImageGenerationResponseConverter: func(ctx *schemas.BifrostContext, resp *schemas.BifrostImageGenerationResponse) (interface{}, error) {
				if resp.ExtraFields.Provider == schemas.OpenAI {
					if resp.ExtraFields.RawResponse != nil {
						return resp.ExtraFields.RawResponse, nil
					}
				}
				return openAIWireCostResponse(resp), nil
			},
			ErrorConverter: func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
				return err
			},
			StreamConfig: &StreamConfig{
				ImageGenerationStreamResponseConverter: func(ctx *schemas.BifrostContext, resp *schemas.BifrostImageGenerationStreamResponse) (string, interface{}, error) {
					if resp.ExtraFields.Provider == schemas.OpenAI {
						if resp.ExtraFields.RawResponse != nil {
							return string(resp.Type), resp.ExtraFields.RawResponse, nil
						}
					}
					return string(resp.Type), openAIWireCostResponse(resp), nil
				},
				ErrorConverter: func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
					return err
				},
			},
		})
	}

	for _, path := range []string{
		"/v1/images/edits",
		"/images/edits",
	} {
		routes = append(routes, RouteConfig{
			Type:        RouteConfigTypeOpenAI,
			Path:        pathPrefix + path,
			Method:      "POST",
			PreCallback: openAILargePayloadPreHook,
			GetHTTPRequestType: func(ctx *fasthttp.RequestCtx) schemas.RequestType {
				return schemas.ImageEditRequest
			},
			GetRequestTypeInstance: func(ctx context.Context) interface{} {
				return &openai.OpenAIImageEditRequest{}
			},
			RequestParser: parseOpenAIImageEditMultipartRequest, // Handle multipart form parsing
			RequestConverter: func(ctx *schemas.BifrostContext, req interface{}) (*schemas.BifrostRequest, error) {
				if imageEditReq, ok := req.(*openai.OpenAIImageEditRequest); ok {
					return &schemas.BifrostRequest{
						ImageEditRequest: imageEditReq.ToBifrostImageEditRequest(ctx),
					}, nil
				}
				return nil, errors.New("invalid image edit request type")
			},
			ImageGenerationResponseConverter: func(ctx *schemas.BifrostContext, resp *schemas.BifrostImageGenerationResponse) (interface{}, error) {
				if resp.ExtraFields.Provider == schemas.OpenAI {
					if resp.ExtraFields.RawResponse != nil {
						return resp.ExtraFields.RawResponse, nil
					}
				}
				return openAIWireCostResponse(resp), nil
			},
			ErrorConverter: func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
				return err
			},
			StreamConfig: &StreamConfig{
				ImageGenerationStreamResponseConverter: func(ctx *schemas.BifrostContext, resp *schemas.BifrostImageGenerationStreamResponse) (string, interface{}, error) {
					if resp.ExtraFields.Provider == schemas.OpenAI {
						if resp.ExtraFields.RawResponse != nil {
							return string(resp.Type), resp.ExtraFields.RawResponse, nil
						}
					}
					return string(resp.Type), openAIWireCostResponse(resp), nil
				},
				ErrorConverter: func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
					return err
				},
			},
		})
	}
	for _, path := range []string{
		"/v1/images/variations",
		"/images/variations",
	} {
		routes = append(routes, RouteConfig{
			Type:        RouteConfigTypeOpenAI,
			Path:        pathPrefix + path,
			Method:      "POST",
			PreCallback: openAILargePayloadPreHook,
			GetHTTPRequestType: func(ctx *fasthttp.RequestCtx) schemas.RequestType {
				return schemas.ImageVariationRequest
			},
			GetRequestTypeInstance: func(ctx context.Context) interface{} {
				return &openai.OpenAIImageVariationRequest{}
			},
			RequestParser: parseOpenAIImageVariationMultipartRequest,
			RequestConverter: func(ctx *schemas.BifrostContext, req interface{}) (*schemas.BifrostRequest, error) {
				if imageVariationReq, ok := req.(*openai.OpenAIImageVariationRequest); ok {
					return &schemas.BifrostRequest{
						ImageVariationRequest: imageVariationReq.ToBifrostImageVariationRequest(ctx),
					}, nil
				}
				return nil, errors.New("invalid image variation request type")
			},
			ImageGenerationResponseConverter: func(ctx *schemas.BifrostContext, resp *schemas.BifrostImageGenerationResponse) (interface{}, error) {
				if resp.ExtraFields.Provider == schemas.OpenAI {
					if resp.ExtraFields.RawResponse != nil {
						return resp.ExtraFields.RawResponse, nil
					}
				}
				return openAIWireCostResponse(resp), nil
			},
			ErrorConverter: func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
				return err
			},
			StreamConfig: &StreamConfig{
				ImageGenerationStreamResponseConverter: func(ctx *schemas.BifrostContext, resp *schemas.BifrostImageGenerationStreamResponse) (string, interface{}, error) {
					if resp.ExtraFields.Provider == schemas.OpenAI {
						if resp.ExtraFields.RawResponse != nil {
							return string(resp.Type), resp.ExtraFields.RawResponse, nil
						}
					}
					return string(resp.Type), openAIWireCostResponse(resp), nil
				},
				ErrorConverter: func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
					return err
				},
			},
		})
	}

	// generate video endpoint
	for _, path := range []string{
		"/v1/videos",
		"/videos",
		"/openai/videos",
	} {
		routes = append(routes, RouteConfig{
			Type:   RouteConfigTypeOpenAI,
			Path:   pathPrefix + path,
			Method: "POST",
			GetHTTPRequestType: func(ctx *fasthttp.RequestCtx) schemas.RequestType {
				return schemas.VideoGenerationRequest
			},
			GetRequestTypeInstance: func(ctx context.Context) interface{} {
				return &openai.OpenAIVideoGenerationRequest{}
			},
			RequestParser: parseOpenAIVideoGenerationMultipartRequest,
			RequestConverter: func(ctx *schemas.BifrostContext, req interface{}) (*schemas.BifrostRequest, error) {
				if videoGenerationReq, ok := req.(*openai.OpenAIVideoGenerationRequest); ok {
					return &schemas.BifrostRequest{
						VideoGenerationRequest: videoGenerationReq.ToBifrostVideoGenerationRequest(ctx),
					}, nil
				}
				return nil, errors.New("invalid video generation request type")
			},
			VideoGenerationResponseConverter: func(ctx *schemas.BifrostContext, resp *schemas.BifrostVideoGenerationResponse) (interface{}, error) {
				return openAIWireCostResponse(resp), nil
			},
			ErrorConverter: func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
				return err
			},
			PreCallback: func(ctx *fasthttp.RequestCtx, bifrostCtx *schemas.BifrostContext, req interface{}) error {
				hydrateOpenAIRequestFromLargePayloadMetadata(ctx, bifrostCtx, req)
				if IsAzureSDKRequest(ctx) {
					bifrostCtx.SetValue(schemas.BifrostContextKeyIsAzureUserAgent, true)
				}
				return nil
			},
		})
	}

	// retrieve video endpoint
	for _, path := range []string{
		"/v1/videos/{video_id}",
		"/videos/{video_id}",
		"/openai/videos/{video_id}",
	} {
		routes = append(routes, RouteConfig{
			Type:   RouteConfigTypeOpenAI,
			Path:   pathPrefix + path,
			Method: "GET",
			GetHTTPRequestType: func(ctx *fasthttp.RequestCtx) schemas.RequestType {
				return schemas.VideoRetrieveRequest
			},
			GetRequestTypeInstance: func(ctx context.Context) interface{} {
				return &schemas.BifrostVideoRetrieveRequest{}
			},
			RequestConverter: func(ctx *schemas.BifrostContext, req interface{}) (*schemas.BifrostRequest, error) {
				if videoRetrieveReq, ok := req.(*schemas.BifrostVideoRetrieveRequest); ok {
					return &schemas.BifrostRequest{
						VideoRetrieveRequest: videoRetrieveReq,
					}, nil
				}
				return nil, errors.New("invalid video retrieve request type")
			},
			VideoGenerationResponseConverter: func(ctx *schemas.BifrostContext, resp *schemas.BifrostVideoGenerationResponse) (interface{}, error) {
				return openAIWireCostResponse(resp), nil
			},
			ErrorConverter: func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
				return err
			},
			PreCallback: extractVideoIDFromPath(handlerStore),
		})
	}

	// download video endpoint
	for _, path := range []string{
		"/v1/videos/{video_id}/content",
		"/videos/{video_id}/content",
		"/openai/videos/{video_id}/content",
	} {
		routes = append(routes, RouteConfig{
			Type:   RouteConfigTypeOpenAI,
			Path:   pathPrefix + path,
			Method: "GET",
			GetHTTPRequestType: func(ctx *fasthttp.RequestCtx) schemas.RequestType {
				return schemas.VideoDownloadRequest
			},
			GetRequestTypeInstance: func(ctx context.Context) interface{} {
				return &schemas.BifrostVideoDownloadRequest{}
			},
			RequestConverter: func(ctx *schemas.BifrostContext, req interface{}) (*schemas.BifrostRequest, error) {
				if videoDownloadReq, ok := req.(*schemas.BifrostVideoDownloadRequest); ok {
					return &schemas.BifrostRequest{
						VideoDownloadRequest: videoDownloadReq,
					}, nil
				}
				return nil, errors.New("invalid video retrieve request type")
			},
			VideoDownloadResponseConverter: func(ctx *schemas.BifrostContext, resp *schemas.BifrostVideoDownloadResponse) (interface{}, error) {
				return resp.Content, nil
			},
			ErrorConverter: func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
				return err
			},
			PreCallback: extractVideoIDFromPath(handlerStore),
		})
	}

	// delete video endpoint
	for _, path := range []string{
		"/v1/videos/{video_id}",
		"/videos/{video_id}",
		"/openai/videos/{video_id}",
	} {
		routes = append(routes, RouteConfig{
			Type:   RouteConfigTypeOpenAI,
			Path:   pathPrefix + path,
			Method: "DELETE",
			GetHTTPRequestType: func(ctx *fasthttp.RequestCtx) schemas.RequestType {
				return schemas.VideoDeleteRequest
			},
			GetRequestTypeInstance: func(ctx context.Context) interface{} {
				return &schemas.BifrostVideoDeleteRequest{}
			},
			RequestConverter: func(ctx *schemas.BifrostContext, req interface{}) (*schemas.BifrostRequest, error) {
				if videoDeleteReq, ok := req.(*schemas.BifrostVideoDeleteRequest); ok {
					return &schemas.BifrostRequest{
						VideoDeleteRequest: videoDeleteReq,
					}, nil
				}
				return nil, errors.New("invalid video delete request type")
			},
			VideoDeleteResponseConverter: func(ctx *schemas.BifrostContext, resp *schemas.BifrostVideoDeleteResponse) (interface{}, error) {
				return resp, nil
			},
			ErrorConverter: func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
				return err
			},
			PreCallback: extractVideoIDFromPath(handlerStore),
		})
	}

	// remix video endpoint
	for _, path := range []string{
		"/v1/videos/{video_id}/remix",
		"/videos/{video_id}/remix",
		"/openai/videos/{video_id}/remix",
	} {
		routes = append(routes, RouteConfig{
			Type:   RouteConfigTypeOpenAI,
			Path:   pathPrefix + path,
			Method: "POST",
			GetHTTPRequestType: func(ctx *fasthttp.RequestCtx) schemas.RequestType {
				return schemas.VideoRemixRequest
			},
			GetRequestTypeInstance: func(ctx context.Context) interface{} {
				return &openai.OpenAIVideoRemixRequest{}
			},
			RequestConverter: func(ctx *schemas.BifrostContext, req interface{}) (*schemas.BifrostRequest, error) {
				if videoRemixReq, ok := req.(*openai.OpenAIVideoRemixRequest); ok {
					return &schemas.BifrostRequest{
						VideoRemixRequest: openai.ToBifrostVideoRemixRequest(videoRemixReq),
					}, nil
				}
				return nil, errors.New("invalid video remix request type")
			},
			VideoGenerationResponseConverter: func(ctx *schemas.BifrostContext, resp *schemas.BifrostVideoGenerationResponse) (interface{}, error) {
				return openAIWireCostResponse(resp), nil
			},
			ErrorConverter: func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
				return err
			},
			PreCallback: extractVideoIDFromPath(handlerStore),
		})
	}

	// edit video endpoint
	for _, path := range []string{
		"/v1/videos/edits",
		"/videos/edits",
	} {
		routes = append(routes, RouteConfig{
			Type:   RouteConfigTypeOpenAI,
			Path:   pathPrefix + path,
			Method: "POST",
			GetHTTPRequestType: func(ctx *fasthttp.RequestCtx) schemas.RequestType {
				return schemas.VideoEditRequest
			},
			GetRequestTypeInstance: func(ctx context.Context) interface{} {
				return &openai.OpenAIVideoEditRequest{}
			},
			RequestParser: parseOpenAIVideoEditRequest,
			RequestConverter: func(ctx *schemas.BifrostContext, req interface{}) (*schemas.BifrostRequest, error) {
				if videoEditReq, ok := req.(*openai.OpenAIVideoEditRequest); ok {
					return &schemas.BifrostRequest{
						VideoEditRequest: openai.ToBifrostVideoEditRequest(videoEditReq),
					}, nil
				}
				return nil, errors.New("invalid video edit request type")
			},
			VideoGenerationResponseConverter: func(ctx *schemas.BifrostContext, resp *schemas.BifrostVideoGenerationResponse) (interface{}, error) {
				return openAIWireCostResponse(resp), nil
			},
			ErrorConverter: func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
				return err
			},
		})
	}

	// list videos endpoint
	for _, path := range []string{
		"/v1/videos",
		"/videos",
		"/openai/videos",
	} {
		routes = append(routes, RouteConfig{
			Type:   RouteConfigTypeOpenAI,
			Path:   pathPrefix + path,
			Method: "GET",
			GetHTTPRequestType: func(ctx *fasthttp.RequestCtx) schemas.RequestType {
				return schemas.VideoListRequest
			},
			GetRequestTypeInstance: func(ctx context.Context) interface{} {
				return &schemas.BifrostVideoListRequest{}
			},
			RequestConverter: func(ctx *schemas.BifrostContext, req interface{}) (*schemas.BifrostRequest, error) {
				if videoListReq, ok := req.(*schemas.BifrostVideoListRequest); ok {
					return &schemas.BifrostRequest{
						VideoListRequest: videoListReq,
					}, nil
				}
				return nil, errors.New("invalid video list request type")
			},
			VideoListResponseConverter: func(ctx *schemas.BifrostContext, resp *schemas.BifrostVideoListResponse) (interface{}, error) {
				return resp, nil
			},
			ErrorConverter: func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
				return err
			},
		})
	}

	return routes
}

// OpenAIUsage is the Chat/Text Completions usage shape. Explicitly reported zero
// counts remain present, and cost is the bare total (float) rather than the
// nested BifrostCost object which strict OpenAI SDKs reject. The embedded pointer
// promotes the remaining usage fields unchanged.
type OpenAIUsage struct {
	*schemas.BifrostLLMUsage
	PromptTokens     *int     `json:"prompt_tokens,omitempty"`
	CompletionTokens *int     `json:"completion_tokens,omitempty"`
	Cost             *float64 `json:"cost,omitempty"`
}

// newOpenAIUsage wraps u so cost serializes as the bare total float. Copies the
// total into a local, so the wrapper never aliases into the shared response.
func newOpenAIUsage(u *schemas.BifrostLLMUsage) *OpenAIUsage {
	usage := &OpenAIUsage{BifrostLLMUsage: u}
	if u != nil {
		if u.PromptTokens != 0 || u.PromptTokensExplicitZero {
			usage.PromptTokens = &u.PromptTokens
		}
		if u.CompletionTokens != 0 || u.CompletionTokensExplicitZero {
			usage.CompletionTokens = &u.CompletionTokens
		}
		if u.Cost != nil {
			total := u.Cost.TotalCost
			usage.Cost = &total
		}
	}
	return usage
}

// openAIResponsesUsage / openAIImageUsage / openAIVideoUsage are the same
// float-cost shadow for the modalities whose usage type differs from
// BifrostLLMUsage. Each provider that reports cost natively (xAI Responses via
// ticks; Runware images/videos) surfaces it here.
type openAIResponsesUsage struct {
	*schemas.ResponsesResponseUsage
	Cost *float64 `json:"cost,omitempty"`
}

type openAIImageUsage struct {
	*schemas.ImageUsage
	Cost *float64 `json:"cost,omitempty"`
}

type openAIVideoUsage struct {
	*schemas.VideoUsage
	Cost *float64 `json:"cost,omitempty"`
}

func totalOf(c *schemas.BifrostCost) *float64 {
	total := c.TotalCost
	return &total
}

type openAIChatResponse struct {
	*schemas.BifrostChatResponse
	Usage *OpenAIUsage `json:"usage,omitempty"`
}

type openAITextResponse struct {
	*schemas.BifrostTextCompletionResponse
	Usage *OpenAIUsage `json:"usage,omitempty"`
}

type openAIResponsesResponse struct {
	*schemas.BifrostResponsesResponse
	Usage *openAIResponsesUsage `json:"usage,omitempty"`
}

// MarshalJSON is required because the embedded response's own MarshalJSON would otherwise be
// promoted and drop the flattened usage override. Like it, tool_usage goes top-level only.
func (r openAIResponsesResponse) MarshalJSON() ([]byte, error) {
	type responsesAlias schemas.BifrostResponsesResponse
	resp := *r.BifrostResponsesResponse
	usage := r.Usage
	if usage != nil && usage.ResponsesResponseUsage != nil && usage.ResponsesResponseUsage.ToolUsage != nil {
		if resp.ToolUsage == nil {
			resp.ToolUsage = usage.ResponsesResponseUsage.ToolUsage
		}
		inner := *usage.ResponsesResponseUsage
		inner.ToolUsage = nil
		usage = &openAIResponsesUsage{ResponsesResponseUsage: &inner, Cost: usage.Cost}
	}
	return schemas.Marshal(struct {
		*responsesAlias
		Usage *openAIResponsesUsage `json:"usage,omitempty"`
	}{(*responsesAlias)(&resp), usage})
}

type openAIResponsesStreamResponse struct {
	*schemas.BifrostResponsesStreamResponse
	Response *openAIResponsesResponse `json:"response,omitempty"`
}

type openAIImageResponse struct {
	*schemas.BifrostImageGenerationResponse
	Usage *openAIImageUsage `json:"usage,omitempty"`
}

type openAIImageStreamResponse struct {
	*schemas.BifrostImageGenerationStreamResponse
	Usage *openAIImageUsage `json:"usage,omitempty"`
}

type openAIVideoResponse struct {
	*schemas.BifrostVideoGenerationResponse
	Usage *openAIVideoUsage `json:"usage,omitempty"`
}

func openAIWireResponses(r *schemas.BifrostResponsesResponse) *openAIResponsesResponse {
	return &openAIResponsesResponse{
		BifrostResponsesResponse: r,
		Usage:                    &openAIResponsesUsage{ResponsesResponseUsage: r.Usage, Cost: totalOf(r.Usage.Cost)},
	}
}

// openAIWireCostResponse rewrites usage.cost to the bare total (float) for the
// OpenAI-compatible wire. The OpenAI usage schema has no nested cost object, so a
// BifrostCost object breaks strict SDK deserialization; a bare number is the
// legacy shape SDKs tolerate. Only provider-supplied cost reaches here (Bifrost
// computes cost log-only), and it stays intact in logs. The rewrite wraps rather
// than mutates, so the shared response (which governance/telemetry may still read
// on another goroutine) is untouched. Chat/Text Completions also retain the
// explicitly reported zero counts. Raw upstream payloads pass through unchanged.
func openAIWireCostResponse(v interface{}) interface{} {
	switch r := v.(type) {
	case *schemas.BifrostChatResponse:
		if r != nil && r.Usage != nil && r.Usage.Cost != nil {
			return &openAIChatResponse{BifrostChatResponse: r, Usage: newOpenAIUsage(r.Usage)}
		}
		return r.WithPreservedUsage()
	case *schemas.BifrostTextCompletionResponse:
		if r != nil && r.Usage != nil && r.Usage.Cost != nil {
			return &openAITextResponse{BifrostTextCompletionResponse: r, Usage: newOpenAIUsage(r.Usage)}
		}
		return r.WithPreservedUsage()
	case *schemas.BifrostResponsesResponse:
		if r != nil && r.Usage != nil && r.Usage.Cost != nil {
			return openAIWireResponses(r)
		}
	case *schemas.BifrostResponsesStreamResponse:
		if r != nil && r.Response != nil && r.Response.Usage != nil && r.Response.Usage.Cost != nil {
			return &openAIResponsesStreamResponse{BifrostResponsesStreamResponse: r, Response: openAIWireResponses(r.Response)}
		}
	case *schemas.BifrostImageGenerationResponse:
		if r != nil && r.Usage != nil && r.Usage.Cost != nil {
			return &openAIImageResponse{BifrostImageGenerationResponse: r, Usage: &openAIImageUsage{ImageUsage: r.Usage, Cost: totalOf(r.Usage.Cost)}}
		}
	case *schemas.BifrostImageGenerationStreamResponse:
		if r != nil && r.Usage != nil && r.Usage.Cost != nil {
			return &openAIImageStreamResponse{BifrostImageGenerationStreamResponse: r, Usage: &openAIImageUsage{ImageUsage: r.Usage, Cost: totalOf(r.Usage.Cost)}}
		}
	case *schemas.BifrostVideoGenerationResponse:
		if r != nil && r.Usage != nil && r.Usage.Cost != nil {
			return &openAIVideoResponse{BifrostVideoGenerationResponse: r, Usage: &openAIVideoUsage{VideoUsage: r.Usage, Cost: totalOf(r.Usage.Cost)}}
		}
	}
	return v
}

// CreateOpenAIListModelsRouteConfigs creates route configurations for OpenAI list models endpoint.
func CreateOpenAIListModelsRouteConfigs(pathPrefix string, handlerStore lib.HandlerStore) []RouteConfig {
	var routes []RouteConfig

	// Models endpoint
	for _, path := range []string{
		"/v1/models",
		"/models",
		"/openai/models",
	} {
		routes = append(routes, RouteConfig{
			Type:   RouteConfigTypeOpenAI,
			Path:   pathPrefix + path,
			Method: "GET",
			GetHTTPRequestType: func(ctx *fasthttp.RequestCtx) schemas.RequestType {
				return schemas.ListModelsRequest
			},
			GetRequestTypeInstance: func(ctx context.Context) interface{} {
				return &schemas.BifrostListModelsRequest{}
			},
			RequestConverter: func(ctx *schemas.BifrostContext, req interface{}) (*schemas.BifrostRequest, error) {
				if listModelsReq, ok := req.(*schemas.BifrostListModelsRequest); ok {
					return &schemas.BifrostRequest{
						ListModelsRequest: listModelsReq,
					}, nil
				}
				return nil, errors.New("invalid request type")
			},
			ListModelsResponseConverter: func(ctx *schemas.BifrostContext, resp *schemas.BifrostListModelsResponse) (interface{}, error) {
				return openai.ToOpenAIListModelsResponse(resp), nil
			},
			ErrorConverter: func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
				return err
			},
		})
	}

	return routes
}

// CreateOpenAIModelRetrieveRouteConfigs creates route configurations for the OpenAI retrieve model endpoint.
func CreateOpenAIModelRetrieveRouteConfigs(pathPrefix string, handlerStore lib.HandlerStore) []RouteConfig {
	var routes []RouteConfig

	// Retrieve model endpoint. The catch-all lets a model be addressed as "provider/model" too.
	for _, path := range []string{
		"/v1/models/{model:*}",
		"/models/{model:*}",
		"/openai/models/{model:*}",
	} {
		routes = append(routes, RouteConfig{
			Type:   RouteConfigTypeOpenAI,
			Path:   pathPrefix + path,
			Method: "GET",
			GetHTTPRequestType: func(ctx *fasthttp.RequestCtx) schemas.RequestType {
				return schemas.ModelRetrieveRequest
			},
			GetRequestTypeInstance: func(ctx context.Context) interface{} {
				return &schemas.BifrostModelRetrieveRequest{}
			},
			RequestConverter: func(ctx *schemas.BifrostContext, req interface{}) (*schemas.BifrostRequest, error) {
				if modelRetrieveReq, ok := req.(*schemas.BifrostModelRetrieveRequest); ok {
					return &schemas.BifrostRequest{
						ModelRetrieveRequest: modelRetrieveReq,
					}, nil
				}
				return nil, errors.New("invalid request type")
			},
			ModelRetrieveResponseConverter: func(ctx *schemas.BifrostContext, resp *schemas.BifrostModelRetrieveResponse) (interface{}, error) {
				return openai.ToOpenAIModelRetrieveResponse(resp), nil
			},
			ErrorConverter: func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
				return err
			},
			PreCallback: extractOpenAIModelRetrieveParams,
		})
	}

	return routes
}

// extractOpenAIModelRetrieveParams maps GET /v1/models/{model} onto a model retrieve request.
func extractOpenAIModelRetrieveParams(ctx *fasthttp.RequestCtx, bifrostCtx *schemas.BifrostContext, req interface{}) error {
	modelRetrieveReq, ok := req.(*schemas.BifrostModelRetrieveRequest)
	if !ok {
		return errors.New("invalid request type for OpenAI model retrieve")
	}

	rawModel, _ := ctx.UserValue("model").(string)
	// The router hands the catch-all over still percent-encoded, and OpenAI SDKs send "provider%2Fmodel".
	decodedModel, err := url.PathUnescape(rawModel)
	if err != nil {
		return errors.New("invalid model encoding")
	}
	rawModel = strings.Trim(strings.TrimSpace(decodedModel), "/")
	if rawModel == "" {
		return errors.New("model parameter is required")
	}

	// An explicit header wins, since ParseModelString cannot recognise a custom provider.
	provider := getProviderFromHeader(ctx, "")
	model := rawModel
	if provider != "" {
		model = strings.TrimPrefix(rawModel, string(provider)+"/")
	} else {
		provider, model = schemas.ParseModelString(rawModel, schemas.OpenAI)
	}

	modelRetrieveReq.Provider = provider
	modelRetrieveReq.Model = model
	return nil
}

// CreateOpenAIBatchRouteConfigs creates route configurations for OpenAI Batch API endpoints.
func CreateOpenAIBatchRouteConfigs(pathPrefix string, handlerStore lib.HandlerStore) []RouteConfig {
	var routes []RouteConfig

	// Create batch endpoint - POST /v1/batches
	for _, path := range []string{
		"/v1/batches",
		"/batches",
		"/openai/batches",
	} {
		routes = append(routes, RouteConfig{
			Type:   RouteConfigTypeOpenAI,
			Path:   pathPrefix + path,
			Method: "POST",
			GetHTTPRequestType: func(ctx *fasthttp.RequestCtx) schemas.RequestType {
				return schemas.BatchCreateRequest
			},
			GetRequestTypeInstance: func(ctx context.Context) interface{} {
				return &schemas.BifrostBatchCreateRequest{}
			},
			BatchRequestConverter: func(ctx *schemas.BifrostContext, req interface{}) (*BatchRequest, error) {
				if openaiReq, ok := req.(*schemas.BifrostBatchCreateRequest); ok {
					switch openaiReq.Provider {
					case schemas.Gemini:
						if openaiReq.InputFileID != "" {
							openaiReq.InputFileID = strings.Replace(openaiReq.InputFileID, "files-", "files/", 1)
						}
					case schemas.Bedrock:
						if openaiReq.InputFileID != "" {
							// Base64 decode the input field id if it's base64 encoded
							if decodedFileID, err := base64.StdEncoding.DecodeString(openaiReq.InputFileID); err == nil {
								openaiReq.InputFileID = string(decodedFileID)
							}
						}
					case schemas.Vertex:
						if openaiReq.InputFileID != "" {
							if decodedFileID, err := base64.RawURLEncoding.DecodeString(openaiReq.InputFileID); err == nil {
								openaiReq.InputFileID = string(decodedFileID)
							}
						}
					}
					return &BatchRequest{
						Type:          schemas.BatchCreateRequest,
						CreateRequest: openaiReq,
					}, nil
				}
				return nil, errors.New("invalid batch create request type")
			},
			BatchCreateResponseConverter: func(ctx *schemas.BifrostContext, resp *schemas.BifrostBatchCreateResponse) (interface{}, error) {
				switch resp.ExtraFields.Provider {
				case schemas.Gemini:
					resp.ID = strings.Replace(resp.ID, "batches/", "batches-", 1)
					resp.InputFileID = strings.Replace(resp.InputFileID, "files/", "files-", 1)
				case schemas.Bedrock:
					resp.ID = base64.StdEncoding.EncodeToString([]byte(resp.ID))
					resp.InputFileID = base64.StdEncoding.EncodeToString([]byte(resp.InputFileID))
				case schemas.Vertex:
					// id is a full resource name (projects/.../batchPredictionJobs/{id}) and
					// input_file_id is a gs:// URI; both contain slashes. RawURLEncoding keeps
					// them path-safe so callers can use them in retrieve/cancel without escaping.
					resp.ID = base64.RawURLEncoding.EncodeToString([]byte(resp.ID))
					resp.InputFileID = base64.RawURLEncoding.EncodeToString([]byte(resp.InputFileID))
				}
				return resp, nil
			},
			ErrorConverter: func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
				return err
			},
			PreCallback: func(ctx *fasthttp.RequestCtx, bifrostCtx *schemas.BifrostContext, req interface{}) error {
				// Provider is parsed from JSON body (extra_body), default to OpenAI if not set
				if createReq, ok := req.(*schemas.BifrostBatchCreateRequest); ok {
					if createReq.Provider == "" {
						if IsAzureSDKRequest(ctx) {
							createReq.Provider = schemas.Azure
						} else {
							createReq.Provider = schemas.OpenAI
						}
					}
					// For Bedrock, extract extra params from raw body
					// ExtraParams has json:"-" tag so it's not auto-populated
					if createReq.Provider == schemas.Bedrock {
						var extraFields map[string]interface{}
						if err := json.Unmarshal(ctx.Request.Body(), &extraFields); err == nil {
							if createReq.ExtraParams == nil {
								createReq.ExtraParams = make(map[string]interface{})
							}
							// Extract role_arn (required for Bedrock)
							if roleArn, ok := extraFields["role_arn"].(string); ok {
								createReq.ExtraParams["role_arn"] = roleArn
							}
							// Extract output_s3_uri (required for Bedrock)
							if outputS3Uri, ok := extraFields["output_s3_uri"].(string); ok {
								createReq.ExtraParams["output_s3_uri"] = outputS3Uri
							}
							// Extract job_name (optional, stored in Metadata)
							if jobName, ok := extraFields["job_name"].(string); ok {
								if createReq.Metadata == nil {
									createReq.Metadata = make(map[string]string)
								}
								createReq.Metadata["job_name"] = jobName
							}
						}
					}

					// For Anthropic, extract inline requests from raw body
					// Anthropic uses inline requests instead of file-based batching
					if createReq.Provider == schemas.Anthropic {
						var extraFields map[string]interface{}
						if err := json.Unmarshal(ctx.Request.Body(), &extraFields); err == nil {
							// Extract requests array for inline batching
							if requestsRaw, ok := extraFields["requests"].([]interface{}); ok {
								createReq.Requests = make([]schemas.BatchRequestItem, len(requestsRaw))
								for i, r := range requestsRaw {
									if reqMap, ok := r.(map[string]interface{}); ok {
										item := schemas.BatchRequestItem{}
										if customID, ok := reqMap["custom_id"].(string); ok {
											item.CustomID = customID
										}
										if params, ok := reqMap["params"].(map[string]interface{}); ok {
											item.Params = params
										}
										createReq.Requests[i] = item
									}
								}
							}
						}
					}

					// Azure (input_blob + output_folder) and Vertex (output_folder, a gs:// prefix)
					// carry their storage location in the request body rather than a managed file.
					if createReq.Provider == schemas.Azure || createReq.Provider == schemas.Vertex {
						var extraFields map[string]interface{}
						if err := json.Unmarshal(ctx.Request.Body(), &extraFields); err == nil {
							if createReq.Provider == schemas.Azure {
								if inputBlob, ok := extraFields["input_blob"].(string); ok {
									createReq.InputBlob = &inputBlob
								}
							}
							if outputFolder, ok := extraFields["output_folder"].(map[string]interface{}); ok {
								outputURL, ok := outputFolder["url"].(string)
								if !ok || strings.TrimSpace(outputURL) == "" {
									return errors.New("output_folder.url must be a non-empty string")
								}
								createReq.OutputFolder = &schemas.BatchOutputFolder{
									URL: outputURL,
								}
							}
						}
					}
				}
				return nil
			},
		})
	}

	// List batches endpoint - GET /v1/batches
	for _, path := range []string{
		"/v1/batches",
		"/batches",
		"/openai/batches",
	} {
		routes = append(routes, RouteConfig{
			Type:   RouteConfigTypeOpenAI,
			Path:   pathPrefix + path,
			Method: "GET",
			GetHTTPRequestType: func(ctx *fasthttp.RequestCtx) schemas.RequestType {
				return schemas.BatchListRequest
			},
			GetRequestTypeInstance: func(ctx context.Context) interface{} {
				return &schemas.BifrostBatchListRequest{}
			},
			BatchRequestConverter: func(ctx *schemas.BifrostContext, req interface{}) (*BatchRequest, error) {
				if listReq, ok := req.(*schemas.BifrostBatchListRequest); ok {
					if listReq.Provider == "" {
						listReq.Provider = schemas.OpenAI
					}
					return &BatchRequest{
						Type:        schemas.BatchListRequest,
						ListRequest: listReq,
					}, nil
				}
				return nil, errors.New("invalid batch list request type")
			},
			BatchListResponseConverter: func(ctx *schemas.BifrostContext, resp *schemas.BifrostBatchListResponse) (interface{}, error) {
				switch resp.ExtraFields.Provider {
				case schemas.Gemini:
					for i, batch := range resp.Data {
						resp.Data[i].ID = strings.Replace(batch.ID, "batches/", "batches-", 1)
						resp.Data[i].InputFileID = strings.Replace(batch.InputFileID, "files/", "files-", 1)
					}
				case schemas.Bedrock:
					for i, batch := range resp.Data {
						resp.Data[i].ID = base64.StdEncoding.EncodeToString([]byte(batch.ID))
						resp.Data[i].InputFileID = base64.StdEncoding.EncodeToString([]byte(batch.InputFileID))
					}
				case schemas.Vertex:
					for i, batch := range resp.Data {
						resp.Data[i].ID = base64.RawURLEncoding.EncodeToString([]byte(batch.ID))
						resp.Data[i].InputFileID = base64.RawURLEncoding.EncodeToString([]byte(batch.InputFileID))
					}
				}
				return resp, nil
			},
			ErrorConverter: func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
				return err
			},
			PreCallback: extractBatchListQueryParams(handlerStore),
		})
	}

	// Retrieve batch endpoint - GET /v1/batches/{batch_id}
	for _, path := range []string{
		"/v1/batches/{batch_id}",
		"/batches/{batch_id}",
		"/openai/batches/{batch_id}",
	} {
		routes = append(routes, RouteConfig{
			Type:   RouteConfigTypeOpenAI,
			Path:   pathPrefix + path,
			Method: "GET",
			GetHTTPRequestType: func(ctx *fasthttp.RequestCtx) schemas.RequestType {
				return schemas.BatchRetrieveRequest
			},
			GetRequestTypeInstance: func(ctx context.Context) interface{} {
				return &schemas.BifrostBatchRetrieveRequest{}
			},
			BatchRequestConverter: func(ctx *schemas.BifrostContext, req interface{}) (*BatchRequest, error) {
				if retrieveReq, ok := req.(*schemas.BifrostBatchRetrieveRequest); ok {
					if retrieveReq.Provider == "" {
						retrieveReq.Provider = schemas.OpenAI
					}
					switch retrieveReq.Provider {
					case schemas.Gemini:
						retrieveReq.BatchID = strings.Replace(retrieveReq.BatchID, "batches-", "batches/", 1)
					case schemas.Bedrock:
						// Base64 decode the batch ID (ARN) for Bedrock
						if decodedBatchID, err := base64.StdEncoding.DecodeString(retrieveReq.BatchID); err == nil {
							retrieveReq.BatchID = string(decodedBatchID)
						}
					case schemas.Vertex:
						// Reverse the RawURLEncoding applied to the full resource name.
						if decodedBatchID, err := base64.RawURLEncoding.DecodeString(retrieveReq.BatchID); err == nil {
							retrieveReq.BatchID = string(decodedBatchID)
						}
					}
					return &BatchRequest{
						Type:            schemas.BatchRetrieveRequest,
						RetrieveRequest: retrieveReq,
					}, nil
				}
				return nil, errors.New("invalid batch retrieve request type")
			},
			BatchRetrieveResponseConverter: func(ctx *schemas.BifrostContext, resp *schemas.BifrostBatchRetrieveResponse) (interface{}, error) {
				switch resp.ExtraFields.Provider {
				case schemas.Gemini:
					resp.ID = strings.Replace(resp.ID, "batches/", "batches-", 1)
					resp.InputFileID = strings.Replace(resp.InputFileID, "files/", "files-", 1)
				case schemas.Bedrock:
					resp.ID = base64.StdEncoding.EncodeToString([]byte(resp.ID))
					resp.InputFileID = base64.StdEncoding.EncodeToString([]byte(resp.InputFileID))
				case schemas.Vertex:
					resp.ID = base64.RawURLEncoding.EncodeToString([]byte(resp.ID))
					resp.InputFileID = base64.RawURLEncoding.EncodeToString([]byte(resp.InputFileID))
				}
				return resp, nil
			},
			ErrorConverter: func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
				return err
			},
			PreCallback: extractBatchIDFromPath(handlerStore),
		})
	}

	// Cancel batch endpoint - POST /v1/batches/{batch_id}/cancel
	for _, path := range []string{
		"/v1/batches/{batch_id}/cancel",
		"/batches/{batch_id}/cancel",
		"/openai/batches/{batch_id}/cancel",
	} {
		routes = append(routes, RouteConfig{
			Type:   RouteConfigTypeOpenAI,
			Path:   pathPrefix + path,
			Method: "POST",
			GetHTTPRequestType: func(ctx *fasthttp.RequestCtx) schemas.RequestType {
				return schemas.BatchCancelRequest
			},
			GetRequestTypeInstance: func(ctx context.Context) interface{} {
				return &schemas.BifrostBatchCancelRequest{}
			},
			BatchRequestConverter: func(ctx *schemas.BifrostContext, req interface{}) (*BatchRequest, error) {
				if cancelReq, ok := req.(*schemas.BifrostBatchCancelRequest); ok {
					if cancelReq.Provider == "" {
						cancelReq.Provider = schemas.OpenAI
					}
					switch cancelReq.Provider {
					case schemas.Gemini:
						cancelReq.BatchID = strings.Replace(cancelReq.BatchID, "batches-", "batches/", 1)
					case schemas.Bedrock:
						// Base64 decode the batch ID (ARN) for Bedrock
						if decodedBatchID, err := base64.StdEncoding.DecodeString(cancelReq.BatchID); err == nil {
							cancelReq.BatchID = string(decodedBatchID)
						}
					case schemas.Vertex:
						// Reverse the RawURLEncoding applied to the full resource name.
						if decodedBatchID, err := base64.RawURLEncoding.DecodeString(cancelReq.BatchID); err == nil {
							cancelReq.BatchID = string(decodedBatchID)
						}
					}
					return &BatchRequest{
						Type:          schemas.BatchCancelRequest,
						CancelRequest: cancelReq,
					}, nil
				}
				return nil, errors.New("invalid batch cancel request type")
			},
			BatchCancelResponseConverter: func(ctx *schemas.BifrostContext, resp *schemas.BifrostBatchCancelResponse) (interface{}, error) {
				switch resp.ExtraFields.Provider {
				case schemas.Gemini:
					resp.ID = strings.Replace(resp.ID, "batches/", "batches-", 1)
				case schemas.Bedrock:
					resp.ID = base64.StdEncoding.EncodeToString([]byte(resp.ID))
				case schemas.Vertex:
					resp.ID = base64.RawURLEncoding.EncodeToString([]byte(resp.ID))
				}
				return resp, nil
			},
			ErrorConverter: func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
				return err
			},
			PreCallback: extractBatchIDFromPath(handlerStore),
		})
	}
	return routes
}

// CreateOpenAIFileRouteConfigs creates route configurations for OpenAI Files API endpoints.
func CreateOpenAIFileRouteConfigs(pathPrefix string, handlerStore lib.HandlerStore) []RouteConfig {
	var routes []RouteConfig

	// Upload file endpoint - POST /v1/files
	for _, path := range []string{
		"/v1/files",
		"/files",
		"/openai/files",
	} {
		routes = append(routes, RouteConfig{
			Type:   RouteConfigTypeOpenAI,
			Path:   pathPrefix + path,
			Method: "POST",
			GetHTTPRequestType: func(ctx *fasthttp.RequestCtx) schemas.RequestType {
				return schemas.FileUploadRequest
			},
			GetRequestTypeInstance: func(ctx context.Context) interface{} {
				return &schemas.BifrostFileUploadRequest{}
			},
			RequestParser: parseOpenAIFileUploadMultipartRequest,
			FileRequestConverter: func(ctx *schemas.BifrostContext, req interface{}) (*FileRequest, error) {
				if uploadReq, ok := req.(*schemas.BifrostFileUploadRequest); ok {
					return &FileRequest{
						Type:          schemas.FileUploadRequest,
						UploadRequest: uploadReq,
					}, nil
				}
				return nil, errors.New("invalid file upload request type")
			},
			FileUploadResponseConverter: func(ctx *schemas.BifrostContext, resp *schemas.BifrostFileUploadResponse) (interface{}, error) {
				if resp.ExtraFields.RawResponse != nil && resp.ExtraFields.Provider == schemas.OpenAI {
					return resp.ExtraFields.RawResponse, nil
				}
				switch resp.ExtraFields.Provider {
				case schemas.Gemini:
					resp.ID = strings.Replace(resp.ID, "files/", "files-", 1)
				case schemas.Bedrock:
					// s3:// ids contain slashes that break single-segment path routing;
					// encode to an opaque id (StdEncoding, as originally shipped for Bedrock).
					resp.ID = base64.StdEncoding.EncodeToString([]byte(resp.ID))
				case schemas.Vertex:
					// gs:// ids: RawURLEncoding is fully path-safe (no /, +, or = padding),
					// so the id never needs percent-encoding. Matches the native handler.
					resp.ID = base64.RawURLEncoding.EncodeToString([]byte(resp.ID))
				default:
					return resp, nil
				}
				return resp, nil
			},
			ErrorConverter: func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
				return err
			},
			PreCallback: func(ctx *fasthttp.RequestCtx, bifrostCtx *schemas.BifrostContext, req interface{}) error {
				// Default to OpenAI if provider not set from extra_body
				if bifrostReq, ok := req.(*schemas.BifrostFileUploadRequest); ok {
					if bifrostReq.Provider == "" {
						if IsAzureSDKRequest(ctx) {
							bifrostReq.Provider = schemas.Azure
						} else {
							bifrostReq.Provider = schemas.OpenAI
						}
					}
				}
				return nil
			},
		})
	}

	// List files endpoint - GET /v1/files
	for _, path := range []string{
		"/v1/files",
		"/files",
		"/openai/files",
	} {
		routes = append(routes, RouteConfig{
			Type:   RouteConfigTypeOpenAI,
			Path:   pathPrefix + path,
			Method: "GET",
			GetHTTPRequestType: func(ctx *fasthttp.RequestCtx) schemas.RequestType {
				return schemas.FileListRequest
			},
			GetRequestTypeInstance: func(ctx context.Context) interface{} {
				return &schemas.BifrostFileListRequest{}
			},
			FileRequestConverter: func(ctx *schemas.BifrostContext, req interface{}) (*FileRequest, error) {
				if listReq, ok := req.(*schemas.BifrostFileListRequest); ok {
					if listReq.Provider == "" {
						listReq.Provider = schemas.OpenAI
					}
					return &FileRequest{
						Type:        schemas.FileListRequest,
						ListRequest: listReq,
					}, nil
				}
				return nil, errors.New("invalid file list request type")
			},
			FileListResponseConverter: func(ctx *schemas.BifrostContext, resp *schemas.BifrostFileListResponse) (interface{}, error) {
				if resp.ExtraFields.RawResponse != nil && resp.ExtraFields.Provider == schemas.OpenAI {
					return resp.ExtraFields.RawResponse, nil
				}
				switch resp.ExtraFields.Provider {
				case schemas.Gemini:
					for i, file := range resp.Data {
						resp.Data[i].ID = strings.Replace(file.ID, "files/", "files-", 1)
					}
				case schemas.Bedrock:
					for i, file := range resp.Data {
						resp.Data[i].ID = base64.StdEncoding.EncodeToString([]byte(file.ID))
					}
				case schemas.Vertex:
					for i, file := range resp.Data {
						resp.Data[i].ID = base64.RawURLEncoding.EncodeToString([]byte(file.ID))
					}
				}
				return resp, nil
			},
			ErrorConverter: func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
				return err
			},
			PreCallback: extractFileListQueryParams(handlerStore),
		})
	}

	// Retrieve file endpoint - GET /v1/files/{file_id}
	for _, path := range []string{
		"/v1/files/{file_id}",
		"/files/{file_id}",
		"/openai/files/{file_id}",
	} {
		routes = append(routes, RouteConfig{
			Type:   RouteConfigTypeOpenAI,
			Path:   pathPrefix + path,
			Method: "GET",
			GetHTTPRequestType: func(ctx *fasthttp.RequestCtx) schemas.RequestType {
				return schemas.FileRetrieveRequest
			},
			GetRequestTypeInstance: func(ctx context.Context) interface{} {
				return &schemas.BifrostFileRetrieveRequest{}
			},
			FileRequestConverter: func(ctx *schemas.BifrostContext, req interface{}) (*FileRequest, error) {
				if retrieveReq, ok := req.(*schemas.BifrostFileRetrieveRequest); ok {
					if retrieveReq.Provider == "" {
						retrieveReq.Provider = schemas.OpenAI
					}
					if retrieveReq.Provider == schemas.Gemini {
						retrieveReq.FileID = strings.Replace(retrieveReq.FileID, "files-", "files/", 1)
					}
					return &FileRequest{
						Type:            schemas.FileRetrieveRequest,
						RetrieveRequest: retrieveReq,
					}, nil
				}
				return nil, errors.New("invalid file content request type")
			},
			FileRetrieveResponseConverter: func(ctx *schemas.BifrostContext, resp *schemas.BifrostFileRetrieveResponse) (interface{}, error) {
				// Raw response is invalid even for OpenAI
				switch resp.ExtraFields.Provider {
				case schemas.Gemini:
					resp.ID = strings.Replace(resp.ID, "files/", "files-", 1)
				case schemas.Bedrock:
					// s3:// ids contain slashes that break single-segment path routing;
					// encode to an opaque id (StdEncoding, as originally shipped for Bedrock).
					resp.ID = base64.StdEncoding.EncodeToString([]byte(resp.ID))
				case schemas.Vertex:
					// gs:// ids: RawURLEncoding is fully path-safe (no /, +, or = padding),
					// so the id never needs percent-encoding. Matches the native handler.
					resp.ID = base64.RawURLEncoding.EncodeToString([]byte(resp.ID))
				default:
					return resp, nil
				}
				return resp, nil
			},
			ErrorConverter: func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
				return err
			},
			PreCallback: extractFileIDFromPath(handlerStore),
		})
	}

	// Delete file endpoint - DELETE /v1/files/{file_id}
	for _, path := range []string{
		"/v1/files/{file_id}",
		"/files/{file_id}",
		"/openai/files/{file_id}",
	} {
		routes = append(routes, RouteConfig{
			Type:   RouteConfigTypeOpenAI,
			Path:   pathPrefix + path,
			Method: "DELETE",
			GetHTTPRequestType: func(ctx *fasthttp.RequestCtx) schemas.RequestType {
				return schemas.FileDeleteRequest
			},
			GetRequestTypeInstance: func(ctx context.Context) interface{} {
				return &schemas.BifrostFileDeleteRequest{}
			},
			FileRequestConverter: func(ctx *schemas.BifrostContext, req interface{}) (*FileRequest, error) {
				if deleteReq, ok := req.(*schemas.BifrostFileDeleteRequest); ok {
					if deleteReq.Provider == "" {
						deleteReq.Provider = schemas.OpenAI
					}
					if deleteReq.Provider == schemas.Gemini {
						deleteReq.FileID = strings.Replace(deleteReq.FileID, "files-", "files/", 1)
					}
					return &FileRequest{
						Type:          schemas.FileDeleteRequest,
						DeleteRequest: deleteReq,
					}, nil
				}
				return nil, errors.New("invalid file delete request type")
			},
			FileDeleteResponseConverter: func(ctx *schemas.BifrostContext, resp *schemas.BifrostFileDeleteResponse) (interface{}, error) {
				if resp.ExtraFields.RawResponse != nil && resp.ExtraFields.Provider == schemas.OpenAI {
					return resp.ExtraFields.RawResponse, nil
				}
				switch resp.ExtraFields.Provider {
				case schemas.Gemini:
					resp.ID = strings.Replace(resp.ID, "files/", "files-", 1)
				case schemas.Bedrock:
					// s3:// ids contain slashes that break single-segment path routing;
					// encode to an opaque id (StdEncoding, as originally shipped for Bedrock).
					resp.ID = base64.StdEncoding.EncodeToString([]byte(resp.ID))
				case schemas.Vertex:
					// gs:// ids: RawURLEncoding is fully path-safe (no /, +, or = padding),
					// so the id never needs percent-encoding. Matches the native handler.
					resp.ID = base64.RawURLEncoding.EncodeToString([]byte(resp.ID))
				default:
					return resp, nil
				}
				return resp, nil
			},
			ErrorConverter: func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
				return err
			},
			PreCallback: extractFileIDFromPath(handlerStore),
		})
	}

	// Get file content endpoint - GET /v1/files/{file_id}/content
	for _, path := range []string{
		"/v1/files/{file_id}/content",
		"/files/{file_id}/content",
		"/openai/files/{file_id}/content",
	} {
		routes = append(routes, RouteConfig{
			Type:   RouteConfigTypeOpenAI,
			Path:   pathPrefix + path,
			Method: "GET",
			GetHTTPRequestType: func(ctx *fasthttp.RequestCtx) schemas.RequestType {
				return schemas.FileContentRequest
			},
			GetRequestTypeInstance: func(ctx context.Context) interface{} {
				return &schemas.BifrostFileContentRequest{}
			},
			FileRequestConverter: func(ctx *schemas.BifrostContext, req interface{}) (*FileRequest, error) {
				if contentReq, ok := req.(*schemas.BifrostFileContentRequest); ok {
					if contentReq.Provider == "" {
						contentReq.Provider = schemas.OpenAI
					}
					switch contentReq.Provider {
					case schemas.Gemini:
						contentReq.FileID = strings.Replace(contentReq.FileID, "files-", "files/", 1)
					}
					return &FileRequest{
						Type:           schemas.FileContentRequest,
						ContentRequest: contentReq,
					}, nil
				}
				return nil, errors.New("invalid file content request type")
			},
			ErrorConverter: func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
				return err
			},
			PreCallback: extractFileIDFromPath(handlerStore),
		})
	}

	return routes
}

// extractBatchListQueryParams extracts query parameters for batch list requests
func extractBatchListQueryParams(_ lib.HandlerStore) PreRequestCallback {
	return func(ctx *fasthttp.RequestCtx, bifrostCtx *schemas.BifrostContext, req interface{}) error {
		if listReq, ok := req.(*schemas.BifrostBatchListRequest); ok {
			// Extract provider from extra_query
			if provider := string(ctx.QueryArgs().Peek("provider")); provider != "" {
				listReq.Provider = schemas.ModelProvider(provider)
			}
			if listReq.Provider == "" {
				if IsAzureSDKRequest(ctx) {
					listReq.Provider = schemas.Azure
				} else {
					listReq.Provider = schemas.OpenAI
				}
			}

			// Extract limit from query parameters
			if limitStr := string(ctx.QueryArgs().Peek("limit")); limitStr != "" {
				if limit, err := strconv.Atoi(limitStr); err == nil {
					listReq.Limit = limit
				} else {
					// We are keeping default as 30
					listReq.Limit = 30
				}
			}

			// Extract after cursor
			if after := string(ctx.QueryArgs().Peek("after")); after != "" {
				listReq.After = &after
			}
		}

		return nil
	}
}

// extractBatchIDFromPath extracts batch_id from path parameters and provider from query params
func extractBatchIDFromPath(_ lib.HandlerStore) PreRequestCallback {
	return func(ctx *fasthttp.RequestCtx, bifrostCtx *schemas.BifrostContext, req interface{}) error {
		batchID := ctx.UserValue("batch_id")
		if batchID == nil {
			return errors.New("batch_id is required")
		}

		batchIDStr, ok := batchID.(string)
		if !ok || batchIDStr == "" {
			return errors.New("batch_id must be a non-empty string")
		}

		// Extract provider from extra_query (for GET requests)
		provider := schemas.ModelProvider(string(ctx.QueryArgs().Peek("provider")))
		if provider == "" {
			if IsAzureSDKRequest(ctx) {
				provider = schemas.Azure
			} else {
				provider = schemas.OpenAI
			}
		}

		switch r := req.(type) {
		case *schemas.BifrostBatchRetrieveRequest:
			r.BatchID = batchIDStr
			r.Provider = provider
		case *schemas.BifrostBatchCancelRequest:
			r.BatchID = batchIDStr
			// For POST cancel, provider comes from body, only set if empty
			if r.Provider == "" {
				r.Provider = provider
			}
		case *schemas.BifrostBatchResultsRequest:
			r.BatchID = batchIDStr
			r.Provider = provider
		}

		return nil
	}
}

// extractVideoIDFromPath extracts video_id from path parameters in provider:id format.
func extractVideoIDFromPath(_ lib.HandlerStore) PreRequestCallback {
	return func(ctx *fasthttp.RequestCtx, bifrostCtx *schemas.BifrostContext, req interface{}) error {
		videoID := ctx.UserValue("video_id")
		if videoID == nil {
			return errors.New("video_id is required")
		}

		videoIDStr, ok := videoID.(string)
		if !ok || videoIDStr == "" {
			return errors.New("video_id must be a non-empty string")
		}

		decodedVideoID, err := url.PathUnescape(videoIDStr)
		if err != nil {
			return errors.New("invalid video_id encoding")
		}

		providerName, rawVideoID, err := ParseProviderScopedVideoID(decodedVideoID)
		if err != nil {
			return err
		}

		// extract variant from query parameters
		variant := string(ctx.QueryArgs().Peek("variant"))
		if variant == "" {
			variant = "video"
		}

		switch r := req.(type) {
		case *schemas.BifrostVideoReferenceRequest:
			r.Provider = providerName
			r.ID = rawVideoID
		case *schemas.BifrostVideoDownloadRequest:
			r.Provider = providerName
			r.ID = rawVideoID
			r.Variant = schemas.Ptr(schemas.VideoDownloadVariant(variant))
		case *openai.OpenAIVideoRemixRequest:
			r.Provider = providerName
			r.ID = rawVideoID
		}

		return nil
	}
}

// extractFileListQueryParams extracts query parameters for file list requests
func extractFileListQueryParams(_ lib.HandlerStore) PreRequestCallback {
	return func(ctx *fasthttp.RequestCtx, bifrostCtx *schemas.BifrostContext, req interface{}) error {
		if listReq, ok := req.(*schemas.BifrostFileListRequest); ok {
			// Extract provider from extra_query
			if provider := string(ctx.QueryArgs().Peek("provider")); provider != "" {
				listReq.Provider = schemas.ModelProvider(provider)
			}
			if listReq.Provider == "" {
				if IsAzureSDKRequest(ctx) {
					listReq.Provider = schemas.Azure
				} else {
					listReq.Provider = schemas.OpenAI
				}
			}

			// We extract S3 storage config from extra_query for Bedrock provider only.
			if listReq.Provider == schemas.Bedrock {
				// Extract S3 storage config from extra_query (bracket notation: storage_config[s3][bucket])
				if s3Bucket := string(ctx.QueryArgs().Peek("storage_config[s3][bucket]")); s3Bucket != "" {
					if listReq.StorageConfig == nil {
						listReq.StorageConfig = &schemas.FileStorageConfig{}
					}
					if listReq.StorageConfig.S3 == nil {
						listReq.StorageConfig.S3 = &schemas.S3StorageConfig{}
					}
					listReq.StorageConfig.S3.Bucket = s3Bucket
				}
				if s3Region := string(ctx.QueryArgs().Peek("storage_config[s3][region]")); s3Region != "" {
					if listReq.StorageConfig == nil {
						listReq.StorageConfig = &schemas.FileStorageConfig{}
					}
					if listReq.StorageConfig.S3 == nil {
						listReq.StorageConfig.S3 = &schemas.S3StorageConfig{}
					}
					listReq.StorageConfig.S3.Region = s3Region
				}
				if s3Prefix := string(ctx.QueryArgs().Peek("storage_config[s3][prefix]")); s3Prefix != "" {
					if listReq.StorageConfig == nil {
						listReq.StorageConfig = &schemas.FileStorageConfig{}
					}
					if listReq.StorageConfig.S3 == nil {
						listReq.StorageConfig.S3 = &schemas.S3StorageConfig{}
					}
					listReq.StorageConfig.S3.Prefix = s3Prefix
				}
			}

			// Extract GCS storage config for Vertex (bracket notation: storage_config[gcs][bucket])
			if listReq.Provider == schemas.Vertex {
				if gcsBucket := string(ctx.QueryArgs().Peek("storage_config[gcs][bucket]")); gcsBucket != "" {
					if listReq.StorageConfig == nil {
						listReq.StorageConfig = &schemas.FileStorageConfig{}
					}
					if listReq.StorageConfig.GCS == nil {
						listReq.StorageConfig.GCS = &schemas.GCSStorageConfig{}
					}
					listReq.StorageConfig.GCS.Bucket = gcsBucket
				}
				if gcsPrefix := string(ctx.QueryArgs().Peek("storage_config[gcs][prefix]")); gcsPrefix != "" {
					if listReq.StorageConfig == nil {
						listReq.StorageConfig = &schemas.FileStorageConfig{}
					}
					if listReq.StorageConfig.GCS == nil {
						listReq.StorageConfig.GCS = &schemas.GCSStorageConfig{}
					}
					listReq.StorageConfig.GCS.Prefix = gcsPrefix
				}
			}

			// Extract purpose filter
			if purpose := string(ctx.QueryArgs().Peek("purpose")); purpose != "" {
				listReq.Purpose = schemas.FilePurpose(purpose)
			}

			// Extract limit
			if limitStr := string(ctx.QueryArgs().Peek("limit")); limitStr != "" {
				if limit, err := strconv.Atoi(limitStr); err == nil {
					listReq.Limit = limit
				}
			}

			// Extract after cursor
			if after := string(ctx.QueryArgs().Peek("after")); after != "" {
				listReq.After = &after
			}

			// Extract order
			if order := string(ctx.QueryArgs().Peek("order")); order != "" {
				listReq.Order = &order
			}
		}

		return nil
	}
}

// extractFileIDFromPath extracts file_id from path parameters and provider/S3 config from query params
func extractFileIDFromPath(_ lib.HandlerStore) PreRequestCallback {
	return func(ctx *fasthttp.RequestCtx, bifrostCtx *schemas.BifrostContext, req interface{}) error {
		fileID := ctx.UserValue("file_id")
		if fileID == nil {
			return errors.New("file_id is required")
		}

		fileIDStr, ok := fileID.(string)
		if !ok || fileIDStr == "" {
			return errors.New("file_id must be a non-empty string")
		}

		// Extract provider from extra_query
		provider := schemas.ModelProvider(string(ctx.QueryArgs().Peek("provider")))
		if provider == "" {
			if IsAzureSDKRequest(ctx) {
				provider = schemas.Azure
			} else {
				provider = schemas.OpenAI
			}
		}

		var storageConfig *schemas.FileStorageConfig
		if provider == schemas.Vertex {
			// Vertex file ids are RawURL-base64-encoded gs:// URIs (see file response
			// converters); decode back. The bucket is parsed from the gs:// URI by the
			// provider, so no storage config is needed. This branch is provider-gated,
			// so no extra gs:// guard is needed.
			if decodedFileID, err := base64.RawURLEncoding.DecodeString(fileIDStr); err == nil {
				fileIDStr = string(decodedFileID)
			}
		} else if provider == schemas.Bedrock {
			// Check fileIDStr is base64 encoded
			if decodedFileID, err := base64.StdEncoding.DecodeString(fileIDStr); err == nil {
				fileIDStr = string(decodedFileID)
			}
			// First checking if fileIDStr starting with s3://
			if strings.HasPrefix(fileIDStr, "s3://") {
				bucket, key := parseS3URI(fileIDStr)
				storageConfig = &schemas.FileStorageConfig{
					S3: &schemas.S3StorageConfig{
						Bucket: bucket,
						Prefix: key,
					},
				}
			} else {
				// Extract S3 storage config from extra_query (bracket notation: storage_config[s3][bucket])
				s3Bucket := string(ctx.QueryArgs().Peek("storage_config[s3][bucket]"))
				s3Region := string(ctx.QueryArgs().Peek("storage_config[s3][region]"))
				s3Prefix := string(ctx.QueryArgs().Peek("storage_config[s3][prefix]"))
				if s3Bucket != "" || s3Region != "" || s3Prefix != "" {
					storageConfig = &schemas.FileStorageConfig{
						S3: &schemas.S3StorageConfig{
							Bucket: s3Bucket,
							Region: s3Region,
							Prefix: s3Prefix,
						},
					}
				}
			}
		}

		switch r := req.(type) {
		case *schemas.BifrostFileRetrieveRequest:
			r.FileID = fileIDStr
			r.Provider = provider
			if storageConfig != nil {
				r.StorageConfig = storageConfig
			}
		case *schemas.BifrostFileDeleteRequest:
			r.FileID = fileIDStr
			r.Provider = provider
			if storageConfig != nil {
				r.StorageConfig = storageConfig
			}
		case *schemas.BifrostFileContentRequest:
			r.FileID = fileIDStr
			r.Provider = provider
			if storageConfig != nil {
				r.StorageConfig = storageConfig
			}
		}

		return nil
	}
}

// extractResponsesLifecycleFromPath fills response_id, provider, and query-derived fields for Responses lifecycle routes.
func extractResponsesLifecycleFromPath(_ lib.HandlerStore) PreRequestCallback {
	return func(ctx *fasthttp.RequestCtx, bifrostCtx *schemas.BifrostContext, req interface{}) error {
		rid := ctx.UserValue("response_id")
		if rid == nil {
			return errors.New("response_id is required")
		}
		idStr, ok := rid.(string)
		if !ok || idStr == "" {
			return errors.New("response_id must be a non-empty string")
		}
		provider := schemas.ModelProvider(string(ctx.QueryArgs().Peek("provider")))
		if provider == "" {
			if IsAzureSDKRequest(ctx) {
				provider = schemas.Azure
			} else {
				provider = schemas.OpenAI
			}
		}
		switch r := req.(type) {
		case *schemas.BifrostResponsesRetrieveRequest:
			r.ResponseID = idStr
			r.Provider = provider
			ctx.QueryArgs().VisitAll(func(key, value []byte) {
				switch string(key) {
				case "include":
					r.Include = append(r.Include, string(value))
				}
			})
			if raw := ctx.QueryArgs().Peek("starting_after"); len(raw) > 0 {
				n, err := strconv.Atoi(string(raw))
				if err != nil {
					return fmt.Errorf("starting_after must be an integer")
				}
				r.StartingAfter = schemas.Ptr(n)
			}
			if raw := ctx.QueryArgs().Peek("last_event_id"); len(raw) > 0 {
				r.LastEventID = schemas.Ptr(string(raw))
			}
			if raw := ctx.QueryArgs().Peek("include_obfuscation"); len(raw) > 0 {
				b, err := strconv.ParseBool(string(raw))
				if err != nil {
					return fmt.Errorf("include_obfuscation must be a boolean")
				}
				r.IncludeObfuscation = &b
			}
			if raw := ctx.QueryArgs().Peek("stream"); len(raw) > 0 {
				b, err := strconv.ParseBool(string(raw))
				if err != nil {
					return fmt.Errorf("stream must be a boolean")
				}
				r.Stream = &b
			}
		case *schemas.BifrostResponsesDeleteRequest:
			r.ResponseID = idStr
			r.Provider = provider
		case *schemas.BifrostResponsesCancelRequest:
			r.ResponseID = idStr
			r.Provider = provider
		case *schemas.BifrostResponsesInputItemsRequest:
			r.ResponseID = idStr
			r.Provider = provider
			ctx.QueryArgs().VisitAll(func(key, value []byte) {
				switch string(key) {
				case "after":
					r.After = string(value)
				case "include":
					r.Include = append(r.Include, string(value))
				case "order":
					r.Order = string(value)
				}
			})
			if raw := ctx.QueryArgs().Peek("limit"); len(raw) > 0 {
				n, err := strconv.Atoi(string(raw))
				if err != nil {
					return fmt.Errorf("limit must be an integer")
				}
				r.Limit = schemas.Ptr(n)
			}
		default:
			return errors.New("invalid request type for responses lifecycle path")
		}
		return nil
	}
}

// parseOpenAIFileUploadMultipartRequest parses multipart/form-data for file upload requests
func parseOpenAIFileUploadMultipartRequest(ctx *fasthttp.RequestCtx, req interface{}) error {
	uploadReq, ok := req.(*schemas.BifrostFileUploadRequest)
	if !ok {
		return errors.New("invalid request type for file upload")
	}

	// Parse multipart form
	form, err := ctx.MultipartForm()
	if err != nil {
		return err
	}

	// Extract purpose (required)
	purposeValues := form.Value["purpose"]
	if len(purposeValues) == 0 || purposeValues[0] == "" {
		return errors.New("purpose field is required")
	}
	uploadReq.Purpose = schemas.FilePurpose(purposeValues[0])

	// Extract file (required)
	fileHeaders := form.File["file"]
	if len(fileHeaders) == 0 {
		return errors.New("file field is required")
	}

	// Pass the file as a handle, not bytes: a file over fasthttp's in-memory limit stays in the
	// request's temp file and is streamed to the provider (or read once, for a provider that
	// needs the bytes). Uploads are served synchronously, so the temp file outlives its use.
	fileHeader := fileHeaders[0]
	uploadReq.FileSource = schemas.NewMultipartFileBodySource(fileHeader)
	uploadReq.Filename = fileHeader.Filename

	if contentTypeValues := form.Value["content_type"]; len(contentTypeValues) > 0 && contentTypeValues[0] != "" {
		uploadReq.ContentType = &contentTypeValues[0]
	} else if partContentType := strings.TrimSpace(fileHeader.Header.Get("Content-Type")); partContentType != "" {
		uploadReq.ContentType = &partContentType
	}

	// Extract provider from extra_body (form field)
	if providerValues := form.Value["provider"]; len(providerValues) > 0 && providerValues[0] != "" {
		uploadReq.Provider = schemas.ModelProvider(providerValues[0])
	}

	// Extract expiration config (bracket notation: expires_after[anchor], expires_after[seconds])
	if anchorValues := form.Value["expires_after[anchor]"]; len(anchorValues) > 0 && anchorValues[0] != "" {
		if uploadReq.ExpiresAfter == nil {
			uploadReq.ExpiresAfter = &schemas.FileExpiresAfter{}
		}
		uploadReq.ExpiresAfter.Anchor = anchorValues[0]
	}
	if secondsValues := form.Value["expires_after[seconds]"]; len(secondsValues) > 0 && secondsValues[0] != "" {
		seconds, err := strconv.Atoi(secondsValues[0])
		if err != nil {
			return errors.New("invalid expires_after[seconds] value: " + secondsValues[0])
		}
		if uploadReq.ExpiresAfter == nil {
			uploadReq.ExpiresAfter = &schemas.FileExpiresAfter{}
		}
		uploadReq.ExpiresAfter.Seconds = seconds
	}

	// Extract S3 storage config from extra_body (form fields)
	// OpenAI client sends nested objects as bracket notation: storage_config[s3][bucket]
	if uploadReq.Provider == schemas.Bedrock {
		if s3BucketValues := form.Value["storage_config[s3][bucket]"]; len(s3BucketValues) > 0 && s3BucketValues[0] != "" {
			if uploadReq.StorageConfig == nil {
				uploadReq.StorageConfig = &schemas.FileStorageConfig{}
			}
			if uploadReq.StorageConfig.S3 == nil {
				uploadReq.StorageConfig.S3 = &schemas.S3StorageConfig{}
			}
			uploadReq.StorageConfig.S3.Bucket = s3BucketValues[0]
		}
		if s3RegionValues := form.Value["storage_config[s3][region]"]; len(s3RegionValues) > 0 && s3RegionValues[0] != "" {
			if uploadReq.StorageConfig == nil {
				uploadReq.StorageConfig = &schemas.FileStorageConfig{}
			}
			if uploadReq.StorageConfig.S3 == nil {
				uploadReq.StorageConfig.S3 = &schemas.S3StorageConfig{}
			}
			uploadReq.StorageConfig.S3.Region = s3RegionValues[0]
		}
		if s3PrefixValues := form.Value["storage_config[s3][prefix]"]; len(s3PrefixValues) > 0 && s3PrefixValues[0] != "" {
			if uploadReq.StorageConfig == nil {
				uploadReq.StorageConfig = &schemas.FileStorageConfig{}
			}
			if uploadReq.StorageConfig.S3 == nil {
				uploadReq.StorageConfig.S3 = &schemas.S3StorageConfig{}
			}
			uploadReq.StorageConfig.S3.Prefix = s3PrefixValues[0]
		}
	}

	// Extract GCS storage config for Vertex (bracket notation: storage_config[gcs][bucket])
	if uploadReq.Provider == schemas.Vertex {
		if gcsBucketValues := form.Value["storage_config[gcs][bucket]"]; len(gcsBucketValues) > 0 && gcsBucketValues[0] != "" {
			if uploadReq.StorageConfig == nil {
				uploadReq.StorageConfig = &schemas.FileStorageConfig{}
			}
			if uploadReq.StorageConfig.GCS == nil {
				uploadReq.StorageConfig.GCS = &schemas.GCSStorageConfig{}
			}
			uploadReq.StorageConfig.GCS.Bucket = gcsBucketValues[0]
		}
		if gcsPrefixValues := form.Value["storage_config[gcs][prefix]"]; len(gcsPrefixValues) > 0 && gcsPrefixValues[0] != "" {
			if uploadReq.StorageConfig == nil {
				uploadReq.StorageConfig = &schemas.FileStorageConfig{}
			}
			if uploadReq.StorageConfig.GCS == nil {
				uploadReq.StorageConfig.GCS = &schemas.GCSStorageConfig{}
			}
			uploadReq.StorageConfig.GCS.Prefix = gcsPrefixValues[0]
		}
	}

	return nil
}

// CreateOpenAIContainerRouteConfigs creates route configurations for OpenAI Containers API endpoints.
func CreateOpenAIContainerRouteConfigs(pathPrefix string, handlerStore lib.HandlerStore) []RouteConfig {
	var routes []RouteConfig

	// Create container endpoint - POST /v1/containers
	for _, path := range []string{
		"/v1/containers",
		"/containers",
	} {
		routes = append(routes, RouteConfig{
			Type:   RouteConfigTypeOpenAI,
			Path:   pathPrefix + path,
			Method: "POST",
			GetHTTPRequestType: func(ctx *fasthttp.RequestCtx) schemas.RequestType {
				return schemas.ContainerCreateRequest
			},
			GetRequestTypeInstance: func(ctx context.Context) interface{} {
				return &schemas.BifrostContainerCreateRequest{}
			},
			ContainerRequestConverter: func(ctx *schemas.BifrostContext, req interface{}) (*ContainerRequest, error) {
				enableRawRequestResponseForContainer(ctx)
				if createReq, ok := req.(*schemas.BifrostContainerCreateRequest); ok {
					return &ContainerRequest{
						Type:          schemas.ContainerCreateRequest,
						CreateRequest: createReq,
					}, nil
				}
				return nil, errors.New("invalid container create request type")
			},
			ContainerCreateResponseConverter: func(ctx *schemas.BifrostContext, resp *schemas.BifrostContainerCreateResponse) (interface{}, error) {
				return resp, nil
			},
			ErrorConverter: func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
				return err
			},
			PreCallback: func(ctx *fasthttp.RequestCtx, bifrostCtx *schemas.BifrostContext, req interface{}) error {
				if createReq, ok := req.(*schemas.BifrostContainerCreateRequest); ok {
					if createReq.Provider == "" {
						createReq.Provider = schemas.OpenAI
					}
				}
				return nil
			},
		})
	}

	// List containers endpoint - GET /v1/containers
	for _, path := range []string{
		"/v1/containers",
		"/containers",
	} {
		routes = append(routes, RouteConfig{
			Type:   RouteConfigTypeOpenAI,
			Path:   pathPrefix + path,
			Method: "GET",
			GetHTTPRequestType: func(ctx *fasthttp.RequestCtx) schemas.RequestType {
				return schemas.ContainerListRequest
			},
			GetRequestTypeInstance: func(ctx context.Context) interface{} {
				return &schemas.BifrostContainerListRequest{}
			},
			ContainerRequestConverter: func(ctx *schemas.BifrostContext, req interface{}) (*ContainerRequest, error) {
				enableRawRequestResponseForContainer(ctx)
				if listReq, ok := req.(*schemas.BifrostContainerListRequest); ok {
					if listReq.Provider == "" {
						listReq.Provider = schemas.OpenAI
					}
					return &ContainerRequest{
						Type:        schemas.ContainerListRequest,
						ListRequest: listReq,
					}, nil
				}
				return nil, errors.New("invalid container list request type")
			},
			ContainerListResponseConverter: func(ctx *schemas.BifrostContext, resp *schemas.BifrostContainerListResponse) (interface{}, error) {
				return resp, nil
			},
			ErrorConverter: func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
				return err
			},
			PreCallback: extractContainerListQueryParams(handlerStore),
		})
	}

	// Retrieve container endpoint - GET /v1/containers/{container_id}
	for _, path := range []string{
		"/v1/containers/{container_id}",
		"/containers/{container_id}",
	} {
		routes = append(routes, RouteConfig{
			Type:   RouteConfigTypeOpenAI,
			Path:   pathPrefix + path,
			Method: "GET",
			GetHTTPRequestType: func(ctx *fasthttp.RequestCtx) schemas.RequestType {
				return schemas.ContainerRetrieveRequest
			},
			GetRequestTypeInstance: func(ctx context.Context) interface{} {
				return &schemas.BifrostContainerRetrieveRequest{}
			},
			ContainerRequestConverter: func(ctx *schemas.BifrostContext, req interface{}) (*ContainerRequest, error) {
				enableRawRequestResponseForContainer(ctx)
				if retrieveReq, ok := req.(*schemas.BifrostContainerRetrieveRequest); ok {
					if retrieveReq.Provider == "" {
						retrieveReq.Provider = schemas.OpenAI
					}
					return &ContainerRequest{
						Type:            schemas.ContainerRetrieveRequest,
						RetrieveRequest: retrieveReq,
					}, nil
				}
				return nil, errors.New("invalid container retrieve request type")
			},
			ContainerRetrieveResponseConverter: func(ctx *schemas.BifrostContext, resp *schemas.BifrostContainerRetrieveResponse) (interface{}, error) {
				return resp, nil
			},
			ErrorConverter: func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
				return err
			},
			PreCallback: extractContainerIDFromPath(handlerStore),
		})
	}

	// Delete container endpoint - DELETE /v1/containers/{container_id}
	for _, path := range []string{
		"/v1/containers/{container_id}",
		"/containers/{container_id}",
	} {
		routes = append(routes, RouteConfig{
			Type:   RouteConfigTypeOpenAI,
			Path:   pathPrefix + path,
			Method: "DELETE",
			GetHTTPRequestType: func(ctx *fasthttp.RequestCtx) schemas.RequestType {
				return schemas.ContainerDeleteRequest
			},
			GetRequestTypeInstance: func(ctx context.Context) interface{} {
				return &schemas.BifrostContainerDeleteRequest{}
			},
			ContainerRequestConverter: func(ctx *schemas.BifrostContext, req interface{}) (*ContainerRequest, error) {
				enableRawRequestResponseForContainer(ctx)
				if deleteReq, ok := req.(*schemas.BifrostContainerDeleteRequest); ok {
					if deleteReq.Provider == "" {
						deleteReq.Provider = schemas.OpenAI
					}
					return &ContainerRequest{
						Type:          schemas.ContainerDeleteRequest,
						DeleteRequest: deleteReq,
					}, nil
				}
				return nil, errors.New("invalid container delete request type")
			},
			ContainerDeleteResponseConverter: func(ctx *schemas.BifrostContext, resp *schemas.BifrostContainerDeleteResponse) (interface{}, error) {
				return resp, nil
			},
			ErrorConverter: func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
				return err
			},
			PreCallback: extractContainerIDFromPath(handlerStore),
		})
	}

	return routes
}

// extractContainerListQueryParams extracts query parameters for container list requests
func extractContainerListQueryParams(_ lib.HandlerStore) PreRequestCallback {
	return func(ctx *fasthttp.RequestCtx, bifrostCtx *schemas.BifrostContext, req interface{}) error {
		if listReq, ok := req.(*schemas.BifrostContainerListRequest); ok {
			// Extract provider from query
			if provider := string(ctx.QueryArgs().Peek("provider")); provider != "" {
				listReq.Provider = schemas.ModelProvider(provider)
			}
			if listReq.Provider == "" {
				listReq.Provider = schemas.OpenAI
			}

			// Extract limit
			if limitStr := string(ctx.QueryArgs().Peek("limit")); limitStr != "" {
				if limit, err := strconv.Atoi(limitStr); err == nil {
					listReq.Limit = limit
				}
			}

			// Extract after cursor
			if after := string(ctx.QueryArgs().Peek("after")); after != "" {
				listReq.After = &after
			}

			// Extract order
			if order := string(ctx.QueryArgs().Peek("order")); order != "" {
				listReq.Order = &order
			}
		}

		return nil
	}
}

// extractContainerIDFromPath extracts container_id from path parameters and provider from query params
func extractContainerIDFromPath(_ lib.HandlerStore) PreRequestCallback {
	return func(ctx *fasthttp.RequestCtx, bifrostCtx *schemas.BifrostContext, req interface{}) error {
		containerID := ctx.UserValue("container_id")
		if containerID == nil {
			return errors.New("container_id is required")
		}

		containerIDStr, ok := containerID.(string)
		if !ok || containerIDStr == "" {
			return errors.New("container_id must be a non-empty string")
		}

		// Extract provider from query
		provider := schemas.ModelProvider(string(ctx.QueryArgs().Peek("provider")))
		if provider == "" {
			provider = schemas.OpenAI
		}

		switch r := req.(type) {
		case *schemas.BifrostContainerRetrieveRequest:
			r.ContainerID = containerIDStr
			r.Provider = provider
		case *schemas.BifrostContainerDeleteRequest:
			r.ContainerID = containerIDStr
			r.Provider = provider
		}

		return nil
	}
}

// =============================================================================
// CONTAINER FILES API ROUTES
// =============================================================================

// CreateOpenAIContainerFileRouteConfigs creates route configurations for OpenAI Container Files API endpoints.
func CreateOpenAIContainerFileRouteConfigs(pathPrefix string, handlerStore lib.HandlerStore) []RouteConfig {
	var routes []RouteConfig

	// Create container file endpoint - POST /v1/containers/{container_id}/files
	for _, path := range []string{
		"/v1/containers/{container_id}/files",
		"/containers/{container_id}/files",
	} {
		routes = append(routes, RouteConfig{
			Type:   RouteConfigTypeOpenAI,
			Path:   pathPrefix + path,
			Method: "POST",
			GetHTTPRequestType: func(ctx *fasthttp.RequestCtx) schemas.RequestType {
				return schemas.ContainerFileCreateRequest
			},
			GetRequestTypeInstance: func(ctx context.Context) interface{} {
				return &schemas.BifrostContainerFileCreateRequest{}
			},
			RequestParser: parseContainerFileCreateMultipartRequest,
			ContainerFileRequestConverter: func(ctx *schemas.BifrostContext, req interface{}) (*ContainerFileRequest, error) {
				enableRawRequestResponseForContainer(ctx)
				if createReq, ok := req.(*schemas.BifrostContainerFileCreateRequest); ok {
					return &ContainerFileRequest{
						Type:          schemas.ContainerFileCreateRequest,
						CreateRequest: createReq,
					}, nil
				}
				return nil, errors.New("invalid container file create request type")
			},
			ContainerFileCreateResponseConverter: func(ctx *schemas.BifrostContext, resp *schemas.BifrostContainerFileCreateResponse) (interface{}, error) {
				return resp, nil
			},
			ErrorConverter: func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
				return err
			},
			PreCallback: extractContainerFileCreateParams(handlerStore),
		})
	}

	// List container files endpoint - GET /v1/containers/{container_id}/files
	for _, path := range []string{
		"/v1/containers/{container_id}/files",
		"/containers/{container_id}/files",
	} {
		routes = append(routes, RouteConfig{
			Type:   RouteConfigTypeOpenAI,
			Path:   pathPrefix + path,
			Method: "GET",
			GetHTTPRequestType: func(ctx *fasthttp.RequestCtx) schemas.RequestType {
				return schemas.ContainerFileListRequest
			},
			GetRequestTypeInstance: func(ctx context.Context) interface{} {
				return &schemas.BifrostContainerFileListRequest{}
			},
			ContainerFileRequestConverter: func(ctx *schemas.BifrostContext, req interface{}) (*ContainerFileRequest, error) {
				enableRawRequestResponseForContainer(ctx)
				if listReq, ok := req.(*schemas.BifrostContainerFileListRequest); ok {
					return &ContainerFileRequest{
						Type:        schemas.ContainerFileListRequest,
						ListRequest: listReq,
					}, nil
				}
				return nil, errors.New("invalid container file list request type")
			},
			ContainerFileListResponseConverter: func(ctx *schemas.BifrostContext, resp *schemas.BifrostContainerFileListResponse) (interface{}, error) {
				return resp, nil
			},
			ErrorConverter: func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
				return err
			},
			PreCallback: extractContainerFileListQueryParams(handlerStore),
		})
	}

	// Retrieve container file endpoint - GET /v1/containers/{container_id}/files/{file_id}
	for _, path := range []string{
		"/v1/containers/{container_id}/files/{file_id}",
		"/containers/{container_id}/files/{file_id}",
	} {
		routes = append(routes, RouteConfig{
			Type:   RouteConfigTypeOpenAI,
			Path:   pathPrefix + path,
			Method: "GET",
			GetHTTPRequestType: func(ctx *fasthttp.RequestCtx) schemas.RequestType {
				return schemas.ContainerFileRetrieveRequest
			},
			GetRequestTypeInstance: func(ctx context.Context) interface{} {
				return &schemas.BifrostContainerFileRetrieveRequest{}
			},
			ContainerFileRequestConverter: func(ctx *schemas.BifrostContext, req interface{}) (*ContainerFileRequest, error) {
				enableRawRequestResponseForContainer(ctx)
				if retrieveReq, ok := req.(*schemas.BifrostContainerFileRetrieveRequest); ok {
					return &ContainerFileRequest{
						Type:            schemas.ContainerFileRetrieveRequest,
						RetrieveRequest: retrieveReq,
					}, nil
				}
				return nil, errors.New("invalid container file retrieve request type")
			},
			ContainerFileRetrieveResponseConverter: func(ctx *schemas.BifrostContext, resp *schemas.BifrostContainerFileRetrieveResponse) (interface{}, error) {
				return resp, nil
			},
			ErrorConverter: func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
				return err
			},
			PreCallback: extractContainerAndFileIDFromPath(handlerStore),
		})
	}

	// Retrieve container file content endpoint - GET /v1/containers/{container_id}/files/{file_id}/content
	for _, path := range []string{
		"/v1/containers/{container_id}/files/{file_id}/content",
		"/containers/{container_id}/files/{file_id}/content",
	} {
		routes = append(routes, RouteConfig{
			Type:   RouteConfigTypeOpenAI,
			Path:   pathPrefix + path,
			Method: "GET",
			GetHTTPRequestType: func(ctx *fasthttp.RequestCtx) schemas.RequestType {
				return schemas.ContainerFileContentRequest
			},
			GetRequestTypeInstance: func(ctx context.Context) interface{} {
				return &schemas.BifrostContainerFileContentRequest{}
			},
			ContainerFileRequestConverter: func(ctx *schemas.BifrostContext, req interface{}) (*ContainerFileRequest, error) {
				enableRawRequestResponseForContainer(ctx)
				if contentReq, ok := req.(*schemas.BifrostContainerFileContentRequest); ok {
					return &ContainerFileRequest{
						Type:           schemas.ContainerFileContentRequest,
						ContentRequest: contentReq,
					}, nil
				}
				return nil, errors.New("invalid container file content request type")
			},
			ContainerFileContentResponseConverter: func(ctx *schemas.BifrostContext, resp *schemas.BifrostContainerFileContentResponse) (interface{}, error) {
				return resp.Content, nil
			},
			ErrorConverter: func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
				return err
			},
			PreCallback: extractContainerAndFileIDFromPath(handlerStore),
		})
	}

	// Delete container file endpoint - DELETE /v1/containers/{container_id}/files/{file_id}
	for _, path := range []string{
		"/v1/containers/{container_id}/files/{file_id}",
		"/containers/{container_id}/files/{file_id}",
	} {
		routes = append(routes, RouteConfig{
			Type:   RouteConfigTypeOpenAI,
			Path:   pathPrefix + path,
			Method: "DELETE",
			GetHTTPRequestType: func(ctx *fasthttp.RequestCtx) schemas.RequestType {
				return schemas.ContainerFileDeleteRequest
			},
			GetRequestTypeInstance: func(ctx context.Context) interface{} {
				return &schemas.BifrostContainerFileDeleteRequest{}
			},
			ContainerFileRequestConverter: func(ctx *schemas.BifrostContext, req interface{}) (*ContainerFileRequest, error) {
				enableRawRequestResponseForContainer(ctx)
				if deleteReq, ok := req.(*schemas.BifrostContainerFileDeleteRequest); ok {
					return &ContainerFileRequest{
						Type:          schemas.ContainerFileDeleteRequest,
						DeleteRequest: deleteReq,
					}, nil
				}
				return nil, errors.New("invalid container file delete request type")
			},
			ContainerFileDeleteResponseConverter: func(ctx *schemas.BifrostContext, resp *schemas.BifrostContainerFileDeleteResponse) (interface{}, error) {
				return resp, nil
			},
			ErrorConverter: func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
				return err
			},
			PreCallback: extractContainerAndFileIDFromPath(handlerStore),
		})
	}

	return routes
}

// extractContainerFileCreateParams extracts container_id from path and provider from query for file create
func extractContainerFileCreateParams(_ lib.HandlerStore) PreRequestCallback {
	return func(ctx *fasthttp.RequestCtx, bifrostCtx *schemas.BifrostContext, req interface{}) error {
		containerID := ctx.UserValue("container_id")
		if containerID == nil {
			return errors.New("container_id is required")
		}

		containerIDStr, ok := containerID.(string)
		if !ok || containerIDStr == "" {
			return errors.New("container_id must be a non-empty string")
		}

		provider := schemas.ModelProvider(string(ctx.QueryArgs().Peek("provider")))
		if provider == "" {
			provider = schemas.OpenAI
		}

		if createReq, ok := req.(*schemas.BifrostContainerFileCreateRequest); ok {
			createReq.ContainerID = containerIDStr
			if createReq.Provider == "" {
				createReq.Provider = provider
			}
		}

		return nil
	}
}

// extractContainerFileListQueryParams extracts query parameters for container file list requests
func extractContainerFileListQueryParams(_ lib.HandlerStore) PreRequestCallback {
	return func(ctx *fasthttp.RequestCtx, bifrostCtx *schemas.BifrostContext, req interface{}) error {
		containerID := ctx.UserValue("container_id")
		if containerID == nil {
			return errors.New("container_id is required")
		}

		containerIDStr, ok := containerID.(string)
		if !ok || containerIDStr == "" {
			return errors.New("container_id must be a non-empty string")
		}

		if listReq, ok := req.(*schemas.BifrostContainerFileListRequest); ok {
			listReq.ContainerID = containerIDStr

			// Extract provider from query
			if provider := string(ctx.QueryArgs().Peek("provider")); provider != "" {
				listReq.Provider = schemas.ModelProvider(provider)
			}
			if listReq.Provider == "" {
				listReq.Provider = schemas.OpenAI
			}

			// Extract limit
			if limitStr := string(ctx.QueryArgs().Peek("limit")); limitStr != "" {
				if limit, err := strconv.Atoi(limitStr); err == nil {
					listReq.Limit = limit
				}
			}

			// Extract after cursor
			if after := string(ctx.QueryArgs().Peek("after")); after != "" {
				listReq.After = &after
			}

			// Extract order
			if order := string(ctx.QueryArgs().Peek("order")); order != "" {
				listReq.Order = &order
			}
		}

		return nil
	}
}

// extractContainerAndFileIDFromPath extracts container_id and file_id from path parameters and provider from query params
func extractContainerAndFileIDFromPath(handlerStore lib.HandlerStore) PreRequestCallback {
	return func(ctx *fasthttp.RequestCtx, bifrostCtx *schemas.BifrostContext, req interface{}) error {
		containerID := ctx.UserValue("container_id")
		if containerID == nil {
			return errors.New("container_id is required")
		}

		containerIDStr, ok := containerID.(string)
		if !ok || containerIDStr == "" {
			return errors.New("container_id must be a non-empty string")
		}

		fileID := ctx.UserValue("file_id")
		if fileID == nil {
			return errors.New("file_id is required")
		}

		fileIDStr, ok := fileID.(string)
		if !ok || fileIDStr == "" {
			return errors.New("file_id must be a non-empty string")
		}

		// Extract provider from query
		provider := schemas.ModelProvider(string(ctx.QueryArgs().Peek("provider")))
		if provider == "" {
			provider = schemas.OpenAI
		}

		switch r := req.(type) {
		case *schemas.BifrostContainerFileRetrieveRequest:
			r.ContainerID = containerIDStr
			r.FileID = fileIDStr
			r.Provider = provider
		case *schemas.BifrostContainerFileContentRequest:
			r.ContainerID = containerIDStr
			r.FileID = fileIDStr
			r.Provider = provider
		case *schemas.BifrostContainerFileDeleteRequest:
			r.ContainerID = containerIDStr
			r.FileID = fileIDStr
			r.Provider = provider
		}

		return nil
	}
}

// OpenAIWSResponsesPaths returns WebSocket GET paths for the Responses API.
// Mirrors the HTTP POST paths from CreateOpenAIRouteConfigs for /v1/responses and /responses.
// No /deployments/ paths — model is specified in event body, not URL.
func OpenAIWSResponsesPaths(pathPrefix string) []string {
	basePaths := []string{
		"/v1/responses",
		"/responses",
		"/openai/responses",
	}
	paths := make([]string, 0, len(basePaths))
	for _, p := range basePaths {
		paths = append(paths, pathPrefix+p)
	}
	return paths
}

// OpenAIRealtimePaths returns WebSocket GET paths for the Realtime API.
// Azure GA uses /openai/v1/realtime?model=..., preview uses /openai/realtime?deployment=...
// No /deployments/ paths — model is always in query params.
func OpenAIRealtimePaths(pathPrefix string) []string {
	basePaths := []string{
		"/v1/realtime",
		"/realtime",
		"/openai/realtime",
	}
	paths := make([]string, 0, len(basePaths))
	for _, p := range basePaths {
		paths = append(paths, pathPrefix+p)
	}
	return paths
}

// OpenAILivePaths returns WebSocket paths for GPT Live primary sessions under an integration prefix.
func OpenAILivePaths(pathPrefix string) []string {
	return []string{
		pathPrefix + "/v1/live/sessions",
		pathPrefix + "/live/sessions",
	}
}

// OpenAILiveSessionPaths returns paths for an action on an existing GPT Live session (attach,
// content, ...) under an integration prefix.
func OpenAILiveSessionPaths(pathPrefix, action string) []string {
	return []string{
		pathPrefix + "/v1/live/sessions/{session_id}/" + action,
		pathPrefix + "/live/sessions/{session_id}/" + action,
	}
}

// OpenAIRealtimeWebRTCCallsPaths returns HTTP POST paths for the GA /realtime/calls
// WebRTC SDP exchange endpoint (multipart sdp + session format).
func OpenAIRealtimeWebRTCCallsPaths(pathPrefix string) []string {
	basePaths := []string{
		"/v1/realtime/calls",
		"/realtime/calls",
		"/openai/realtime/calls",
	}
	paths := make([]string, 0, len(basePaths))
	for _, p := range basePaths {
		paths = append(paths, pathPrefix+p)
	}
	return paths
}

// OpenAIRealtimeClientSecretPaths returns HTTP POST paths for OpenAI-compatible
// realtime client secret creation aliases.
func OpenAIRealtimeClientSecretPaths(pathPrefix string) []string {
	basePaths := []string{
		"/v1/realtime/client_secrets",
	}
	paths := make([]string, 0, len(basePaths))
	for _, p := range basePaths {
		paths = append(paths, pathPrefix+p)
	}
	return paths
}

// NewOpenAIRouter creates a new OpenAIRouter with the given bifrost client.
func NewOpenAIRouter(client *bifrost.Bifrost, handlerStore lib.HandlerStore, accessResolver AccessResolver, logger schemas.Logger) *OpenAIRouter {
	routes := CreateOpenAIRouteConfigs("/openai", handlerStore)
	routes = append(routes, CreateOpenAIListModelsRouteConfigs("/openai", handlerStore)...)
	routes = append(routes, CreateOpenAIModelRetrieveRouteConfigs("/openai", handlerStore)...)
	routes = append(routes, CreateOpenAIBatchRouteConfigs("/openai", handlerStore)...)
	routes = append(routes, CreateOpenAIFileRouteConfigs("/openai", handlerStore)...)
	routes = append(routes, CreateOpenAIContainerRouteConfigs("/openai", handlerStore)...)
	routes = append(routes, CreateOpenAIContainerFileRouteConfigs("/openai", handlerStore)...)

	return &OpenAIRouter{
		GenericRouter: NewGenericRouter(client, handlerStore, accessResolver, routes, nil, logger),
	}
}

// parseTranscriptionMultipartRequest is a RequestParser that handles multipart/form-data for transcription requests
func parseTranscriptionMultipartRequest(ctx *fasthttp.RequestCtx, req interface{}) error {
	transcriptionReq, ok := req.(*openai.OpenAITranscriptionRequest)
	if !ok {
		return errors.New("invalid request type for transcription")
	}

	// Parse multipart form
	form, err := ctx.MultipartForm()
	if err != nil {
		return err
	}

	// Extract model (required)
	modelValues := form.Value["model"]
	if len(modelValues) == 0 || modelValues[0] == "" {
		return errors.New("model field is required")
	}
	transcriptionReq.Model = modelValues[0]

	// Extract file (required)
	fileHeaders := form.File["file"]
	if len(fileHeaders) == 0 {
		return errors.New("file field is required")
	}

	fileHeader := fileHeaders[0]
	file, err := fileHeader.Open()
	if err != nil {
		return err
	}
	defer file.Close()

	// Read file data
	fileData, err := io.ReadAll(file)
	if err != nil {
		return err
	}
	transcriptionReq.File = fileData
	// Carry the part's filename so the outbound request preserves the container
	// format; without it the provider falls back to magic-byte sniffing, which
	// mislabels non-sniffable containers (e.g. m4a/mp4) as audio.mp3.
	transcriptionReq.Filename = fileHeader.Filename

	// Extract optional parameters
	if languageValues := form.Value["language"]; len(languageValues) > 0 && languageValues[0] != "" {
		language := languageValues[0]
		transcriptionReq.TranscriptionParameters.Language = &language
	}

	if promptValues := form.Value["prompt"]; len(promptValues) > 0 && promptValues[0] != "" {
		prompt := promptValues[0]
		transcriptionReq.TranscriptionParameters.Prompt = &prompt
	}

	if responseFormatValues := form.Value["response_format"]; len(responseFormatValues) > 0 && responseFormatValues[0] != "" {
		responseFormat := responseFormatValues[0]
		transcriptionReq.TranscriptionParameters.ResponseFormat = &responseFormat
	}

	if streamValues := form.Value["stream"]; len(streamValues) > 0 && streamValues[0] != "" {
		stream, err := strconv.ParseBool(streamValues[0])
		if err != nil {
			return errors.New("invalid stream value")
		}
		transcriptionReq.Stream = &stream
	}

	if temperatureValues := form.Value["temperature"]; len(temperatureValues) > 0 && temperatureValues[0] != "" {
		temperature, err := strconv.ParseFloat(temperatureValues[0], 64)
		if err != nil {
			return errors.New("invalid temperature value")
		}
		transcriptionReq.TranscriptionParameters.Temperature = &temperature
	}

	// The SDK sends repeated "timestamp_granularities[]" fields for the array
	// (verified against the openai-python client's actual multipart encoding).
	if granularityValues := form.Value["timestamp_granularities[]"]; len(granularityValues) > 0 {
		transcriptionReq.TranscriptionParameters.TimestampGranularities = granularityValues
	}

	// chunking_strategy is OpenAI-specific (required by diarization models). It is a
	// Union["auto", server_vad object], so decode object-shaped values and pass
	// plain strings (e.g. "auto") through verbatim via ExtraParams passthrough.
	if csValues := form.Value["chunking_strategy"]; len(csValues) > 0 && csValues[0] != "" {
		raw := csValues[0]
		if transcriptionReq.ExtraParams == nil {
			transcriptionReq.ExtraParams = map[string]interface{}{}
		}
		var obj map[string]interface{}
		if err := json.Unmarshal([]byte(raw), &obj); err == nil {
			transcriptionReq.ExtraParams["chunking_strategy"] = obj
		} else {
			transcriptionReq.ExtraParams["chunking_strategy"] = raw
		}
	}

	// Any remaining multipart fields aren't part of OpenAI's own transcription
	// schema, but provider-specific parameters (e.g. ElevenLabs' diarize,
	// num_speakers, timestamps_granularity, sent via the SDK's extra_body) are
	// still passed as plain multipart form fields. Without this, they'd be
	// silently dropped instead of reaching ToElevenlabsTranscriptionRequest's
	// ExtraParams lookups.
	knownTranscriptionFields := map[string]bool{
		"model": true, "file": true, "language": true, "prompt": true,
		"response_format": true, "stream": true, "chunking_strategy": true,
		"temperature": true, "timestamp_granularities[]": true,
	}
	for key, values := range form.Value {
		if knownTranscriptionFields[key] || len(values) == 0 || values[0] == "" {
			continue
		}
		if transcriptionReq.ExtraParams == nil {
			transcriptionReq.ExtraParams = map[string]interface{}{}
		}
		raw := values[0]
		var decoded interface{}
		if err := json.Unmarshal([]byte(raw), &decoded); err == nil {
			transcriptionReq.ExtraParams[key] = decoded
		} else {
			transcriptionReq.ExtraParams[key] = raw
		}
	}

	return nil
}

// parseOpenAIVideoEditRequest is a RequestParser for /v1/videos/edits. The documented encoding is
// JSON, carrying the source as a reference: {"prompt": "...", "video": {"id": "video_123"}}. It
// also accepts multipart, which is the only way to upload a source file — and what the official
// OpenAI SDKs send unconditionally, flattening the reference form to a "video[id]" field.
func parseOpenAIVideoEditRequest(ctx *fasthttp.RequestCtx, req interface{}) error {
	videoEditReq, ok := req.(*openai.OpenAIVideoEditRequest)
	if !ok {
		return errors.New("invalid request type for video edit")
	}

	if !strings.HasPrefix(strings.ToLower(string(ctx.Request.Header.ContentType())), "multipart/form-data") {
		rawBody := ctx.Request.Body()
		if len(rawBody) == 0 {
			return errors.New("request body is required")
		}
		if err := sonic.Unmarshal(rawBody, videoEditReq); err != nil {
			return err
		}
		if videoEditReq.Prompt == "" {
			return errors.New("prompt field is required")
		}
		if videoEditReq.Video.ID == "" {
			return errors.New("video.id is required when the source video is not uploaded")
		}
		videoEditReq.Provider = resolveOpenAIVideoEditProvider(ctx, videoEditReq.Video.ID)
		return nil
	}

	form, err := ctx.MultipartForm()
	if err != nil {
		return err
	}

	promptValues := form.Value["prompt"]
	if len(promptValues) == 0 || promptValues[0] == "" {
		return errors.New("prompt field is required")
	}
	videoEditReq.Prompt = promptValues[0]

	if modelValues := form.Value["model"]; len(modelValues) > 0 {
		videoEditReq.Model = modelValues[0]
	}
	if fallbackValues := form.Value["fallbacks"]; len(fallbackValues) > 0 {
		videoEditReq.Fallbacks = fallbackValues
	}

	if videoFiles := form.File["video"]; len(videoFiles) > 0 {
		f, err := videoFiles[0].Open()
		if err != nil {
			return err
		}
		defer f.Close()
		fileData, err := io.ReadAll(f)
		if err != nil {
			return err
		}
		videoEditReq.Video.Bytes = fileData
		// An uploaded source carries no ID, so the query parameter or header is the only hint.
		videoEditReq.Provider = resolveOpenAIVideoEditProvider(ctx, "")
		return nil
	}

	if idValues := form.Value["video[id]"]; len(idValues) > 0 && idValues[0] != "" {
		videoEditReq.Video.ID = idValues[0]
		videoEditReq.Provider = resolveOpenAIVideoEditProvider(ctx, videoEditReq.Video.ID)
		return nil
	}

	return errors.New("a video file or video[id] field is required")
}

// resolveOpenAIVideoEditProvider picks the provider for a video edit from the routing hints the
// request carries. The official SDKs send no model on this route, so without these a request that
// uploads its source has nothing to route on. An empty result leaves resolution to the model.
func resolveOpenAIVideoEditProvider(ctx *fasthttp.RequestCtx, videoID string) schemas.ModelProvider {
	for _, candidate := range []string{
		string(ctx.QueryArgs().Peek("provider")),
		string(ctx.Request.Header.Peek("x-model-provider")),
		videoIDProviderSuffix(videoID),
	} {
		if candidate != "" {
			return schemas.ModelProvider(candidate)
		}
	}
	return ""
}

// videoIDProviderSuffix returns the provider a video ID is scoped to, if it carries one. The suffix
// counts only when it names a real provider, so an ID that merely contains a colon is left alone.
func videoIDProviderSuffix(videoID string) string {
	idx := strings.LastIndex(videoID, ":")
	if idx <= 0 || idx == len(videoID)-1 {
		return ""
	}
	if suffix := videoID[idx+1:]; schemas.IsKnownProvider(suffix) {
		return suffix
	}
	return ""
}

// parseOpenAIImageEditJSONRequest reads OpenAI's application/json image edit body, where images
// are referenced by image_url. A mask must be a base64 data URL, since Bifrost carries mask bytes only.
func parseOpenAIImageEditJSONRequest(body []byte, imageEditReq *openai.OpenAIImageEditRequest) error {
	var jsonReq openai.OpenAIImageEditJSONRequest
	if err := sonic.Unmarshal(body, &jsonReq); err != nil {
		return fmt.Errorf("invalid image edit request: %w", err)
	}
	if jsonReq.Model == "" {
		return errors.New("model field is required")
	}
	if jsonReq.Prompt == "" {
		return errors.New("prompt field is required")
	}
	if len(jsonReq.Images) == 0 {
		return errors.New("at least one image is required")
	}
	images := make([]schemas.ImageInput, 0, len(jsonReq.Images))
	for _, ref := range jsonReq.Images {
		if ref.ImageURL == "" {
			return errors.New("each image needs an image_url; file_id references are not supported")
		}
		images = append(images, schemas.ImageInput{URL: ref.ImageURL})
	}
	if jsonReq.Mask != nil {
		_, isBase64, payload, ok := schemas.ParseDataURL(jsonReq.Mask.ImageURL)
		if !ok || !isBase64 {
			return errors.New("mask must be a base64 data URL in image_url")
		}
		mask, err := base64.StdEncoding.DecodeString(payload)
		if err != nil {
			return fmt.Errorf("invalid mask data URL: %w", err)
		}
		imageEditReq.Mask = mask
	}

	imageEditReq.Model = jsonReq.Model
	imageEditReq.Input = &schemas.ImageEditInput{Images: images, Prompt: jsonReq.Prompt}
	imageEditReq.Stream = jsonReq.Stream
	imageEditReq.Fallbacks = jsonReq.Fallbacks
	imageEditReq.N = jsonReq.N
	imageEditReq.Size = jsonReq.Size
	imageEditReq.ResponseFormat = jsonReq.ResponseFormat
	imageEditReq.Quality = jsonReq.Quality
	imageEditReq.Background = jsonReq.Background
	imageEditReq.InputFidelity = jsonReq.InputFidelity
	imageEditReq.PartialImages = jsonReq.PartialImages
	imageEditReq.OutputFormat = jsonReq.OutputFormat
	imageEditReq.OutputCompression = jsonReq.OutputCompression
	imageEditReq.User = jsonReq.User
	return nil
}

// parseOpenAIImageEditMultipartRequest is a RequestParser that handles multipart/form-data for image edit requests
func parseOpenAIImageEditMultipartRequest(ctx *fasthttp.RequestCtx, req interface{}) error {
	imageEditReq, ok := req.(*openai.OpenAIImageEditRequest)
	if !ok {
		return errors.New("invalid request type for image edit")
	}
	if !strings.HasPrefix(strings.ToLower(string(ctx.Request.Header.ContentType())), "multipart/form-data") {
		return parseOpenAIImageEditJSONRequest(ctx.PostBody(), imageEditReq)
	}

	// Parse multipart form
	form, err := ctx.MultipartForm()
	if err != nil {
		return err
	}

	// Extract model (required)
	modelValues := form.Value["model"]
	if len(modelValues) == 0 || modelValues[0] == "" {
		return errors.New("model field is required")
	}
	imageEditReq.Model = modelValues[0]

	// Extract prompt (required)
	promptValues := form.Value["prompt"]
	if len(promptValues) == 0 || promptValues[0] == "" {
		return errors.New("prompt field is required")
	}
	prompt := promptValues[0]

	// Extract images (required) - handle both "image[]" and "image"
	var imageFiles []*multipart.FileHeader
	if imageFilesArray := form.File["image[]"]; len(imageFilesArray) > 0 {
		imageFiles = imageFilesArray
	} else if imageFilesSingle := form.File["image"]; len(imageFilesSingle) > 0 {
		imageFiles = imageFilesSingle
	}

	if len(imageFiles) == 0 {
		return errors.New("at least one image is required")
	}

	// Read all image files
	images := make([]schemas.ImageInput, 0, len(imageFiles))
	for _, fileHeader := range imageFiles {
		file, err := fileHeader.Open()
		if err != nil {
			return err
		}
		defer file.Close()

		// Read file data
		fileData, err := io.ReadAll(file)
		if err != nil {
			return err
		}

		images = append(images, schemas.ImageInput{
			Image: fileData,
		})
	}

	// Create image edit input
	imageEditReq.Input = &schemas.ImageEditInput{
		Images: images,
		Prompt: prompt,
	}

	// Extract optional parameters
	if nValues := form.Value["n"]; len(nValues) > 0 && nValues[0] != "" {
		n, err := strconv.Atoi(nValues[0])
		if err != nil {
			return errors.New("invalid n value")
		}
		imageEditReq.N = &n
	}

	if sizeValues := form.Value["size"]; len(sizeValues) > 0 && sizeValues[0] != "" {
		size := sizeValues[0]
		imageEditReq.Size = &size
	}

	if qualityValues := form.Value["quality"]; len(qualityValues) > 0 && qualityValues[0] != "" {
		quality := qualityValues[0]
		imageEditReq.Quality = &quality
	}

	if responseFormatValues := form.Value["response_format"]; len(responseFormatValues) > 0 && responseFormatValues[0] != "" {
		responseFormat := responseFormatValues[0]
		imageEditReq.ResponseFormat = &responseFormat
	}

	if backgroundValues := form.Value["background"]; len(backgroundValues) > 0 && backgroundValues[0] != "" {
		background := backgroundValues[0]
		imageEditReq.Background = &background
	}

	if inputFidelityValues := form.Value["input_fidelity"]; len(inputFidelityValues) > 0 && inputFidelityValues[0] != "" {
		inputFidelity := inputFidelityValues[0]
		imageEditReq.InputFidelity = &inputFidelity
	}

	if partialImagesValues := form.Value["partial_images"]; len(partialImagesValues) > 0 && partialImagesValues[0] != "" {
		partialImages, err := strconv.Atoi(partialImagesValues[0])
		if err != nil {
			return errors.New("invalid partial_images value")
		}
		imageEditReq.PartialImages = &partialImages
	}

	if outputFormatValues := form.Value["output_format"]; len(outputFormatValues) > 0 && outputFormatValues[0] != "" {
		outputFormat := outputFormatValues[0]
		imageEditReq.OutputFormat = &outputFormat
	}

	if numInferenceStepsValues := form.Value["num_inference_steps"]; len(numInferenceStepsValues) > 0 && numInferenceStepsValues[0] != "" {
		numInferenceSteps, err := strconv.Atoi(numInferenceStepsValues[0])
		if err != nil {
			return errors.New("invalid num_inference_steps value")
		}
		imageEditReq.NumInferenceSteps = &numInferenceSteps
	}

	if seedValues := form.Value["seed"]; len(seedValues) > 0 && seedValues[0] != "" {
		seed, err := strconv.Atoi(seedValues[0])
		if err != nil {
			return errors.New("invalid seed value")
		}
		imageEditReq.Seed = &seed
	}

	if outputCompressionValues := form.Value["output_compression"]; len(outputCompressionValues) > 0 && outputCompressionValues[0] != "" {
		outputCompression, err := strconv.Atoi(outputCompressionValues[0])
		if err != nil {
			return errors.New("invalid output_compression value")
		}
		imageEditReq.OutputCompression = &outputCompression
	}

	if negativePromptValues := form.Value["negative_prompt"]; len(negativePromptValues) > 0 && negativePromptValues[0] != "" {
		negativePrompt := negativePromptValues[0]
		imageEditReq.NegativePrompt = &negativePrompt
	}

	if userValues := form.Value["user"]; len(userValues) > 0 && userValues[0] != "" {
		user := userValues[0]
		imageEditReq.User = &user
	}

	// Extract type (required for Bedrock, optional for others)
	if typeValues := form.Value["type"]; len(typeValues) > 0 && typeValues[0] != "" {
		editType := typeValues[0]
		imageEditReq.Type = &editType
	}

	// Extract mask if present
	if maskFiles := form.File["mask"]; len(maskFiles) > 0 {
		maskFile := maskFiles[0]
		file, err := maskFile.Open()
		if err != nil {
			return err
		}
		defer file.Close()

		maskData, err := io.ReadAll(file)
		if err != nil {
			return err
		}
		imageEditReq.Mask = maskData
	}

	// Extract stream parameter
	if streamValues := form.Value["stream"]; len(streamValues) > 0 && streamValues[0] != "" {
		stream, err := strconv.ParseBool(streamValues[0])
		if err != nil {
			return errors.New("invalid stream value")
		}
		imageEditReq.Stream = &stream
	}

	// Extract fallbacks
	if fallbackValues := form.Value["fallbacks"]; len(fallbackValues) > 0 {
		imageEditReq.Fallbacks = fallbackValues
	}

	return nil
}

// parseOpenAIImageVariationMultipartRequest parses multipart/form-data for image variation requests
func parseOpenAIImageVariationMultipartRequest(ctx *fasthttp.RequestCtx, req interface{}) error {
	imageVariationReq, ok := req.(*openai.OpenAIImageVariationRequest)
	if !ok {
		return errors.New("invalid request type for image variation")
	}

	// Parse multipart form
	form, err := ctx.MultipartForm()
	if err != nil {
		return err
	}

	// Extract model (required)
	modelValues := form.Value["model"]
	if len(modelValues) == 0 || modelValues[0] == "" {
		return errors.New("model field is required")
	}
	imageVariationReq.Model = modelValues[0]

	// Extract image (required) - handle both "image[]" and "image"
	var imageFiles []*multipart.FileHeader
	if imageFilesArray := form.File["image[]"]; len(imageFilesArray) > 0 {
		imageFiles = imageFilesArray
	} else if imageFilesSingle := form.File["image"]; len(imageFilesSingle) > 0 {
		imageFiles = imageFilesSingle
	}

	if len(imageFiles) == 0 {
		return errors.New("at least one image is required")
	}

	// Read first image file (image variation only uses the first image)
	fileHeader := imageFiles[0]
	file, err := fileHeader.Open()
	if err != nil {
		return err
	}
	defer file.Close()

	// Read file data
	fileData, err := io.ReadAll(file)
	if err != nil {
		return err
	}

	// Create image variation input
	imageVariationReq.Input = &schemas.ImageVariationInput{
		Image: schemas.ImageInput{
			Image: fileData,
		},
	}

	// Extract optional parameters
	if nValues := form.Value["n"]; len(nValues) > 0 && nValues[0] != "" {
		n, err := strconv.Atoi(nValues[0])
		if err != nil {
			return errors.New("invalid n value")
		}
		imageVariationReq.N = &n
	}

	if sizeValues := form.Value["size"]; len(sizeValues) > 0 && sizeValues[0] != "" {
		size := sizeValues[0]
		imageVariationReq.Size = &size
	}

	if responseFormatValues := form.Value["response_format"]; len(responseFormatValues) > 0 && responseFormatValues[0] != "" {
		responseFormat := responseFormatValues[0]
		imageVariationReq.ResponseFormat = &responseFormat
	}

	if userValues := form.Value["user"]; len(userValues) > 0 && userValues[0] != "" {
		user := userValues[0]
		imageVariationReq.User = &user
	}
	// Extract fallbacks
	if fallbackValues := form.Value["fallbacks"]; len(fallbackValues) > 0 {
		imageVariationReq.Fallbacks = fallbackValues
	}
	return nil
}

func parseOpenAIVideoGenerationMultipartRequest(ctx *fasthttp.RequestCtx, req interface{}) error {
	videoGenerationReq, ok := req.(*openai.OpenAIVideoGenerationRequest)
	if !ok {
		return errors.New("invalid request type for video generation")
	}

	contentType := string(ctx.Request.Header.ContentType())
	if !strings.HasPrefix(contentType, "multipart/form-data") {
		// For JSON requests (no input_reference file), parse request body directly.
		rawBody := ctx.Request.Body()
		if len(rawBody) == 0 {
			return errors.New("request body is required for video generation")
		}
		if err := json.Unmarshal(rawBody, videoGenerationReq); err != nil {
			return err
		}
		if videoGenerationReq.Model == "" {
			return errors.New("model field is required")
		}
		if videoGenerationReq.Prompt == "" {
			return errors.New("prompt field is required")
		}
		return nil
	}

	// Parse multipart form
	form, err := ctx.MultipartForm()
	if err != nil {
		return err
	}

	// Extract model (required)
	modelValues := form.Value["model"]
	if len(modelValues) == 0 || modelValues[0] == "" {
		return errors.New("model field is required")
	}
	videoGenerationReq.Model = modelValues[0]

	// Extract prompt (required)
	promptValues := form.Value["prompt"]
	if len(promptValues) == 0 || promptValues[0] == "" {
		return errors.New("prompt field is required")
	}
	videoGenerationReq.Prompt = promptValues[0]

	// Extract optional input_reference file (image that guides generation)
	if inputRefFiles := form.File["input_reference"]; len(inputRefFiles) > 0 {
		fileHeader := inputRefFiles[0]
		file, err := fileHeader.Open()
		if err != nil {
			return err
		}
		defer file.Close()

		// Read file data
		fileData, err := io.ReadAll(file)
		if err != nil {
			return err
		}

		videoGenerationReq.InputReference = fileData
	}

	// Extract optional parameters
	if secondsValues := form.Value["seconds"]; len(secondsValues) > 0 && secondsValues[0] != "" {
		seconds := secondsValues[0]
		videoGenerationReq.Seconds = &seconds
	}

	if sizeValues := form.Value["size"]; len(sizeValues) > 0 && sizeValues[0] != "" {
		size := sizeValues[0]
		videoGenerationReq.Size = size
	}

	if negativePromptValues := form.Value["negative_prompt"]; len(negativePromptValues) > 0 && negativePromptValues[0] != "" {
		negativePrompt := negativePromptValues[0]
		videoGenerationReq.NegativePrompt = &negativePrompt
	}

	if seedValues := form.Value["seed"]; len(seedValues) > 0 && seedValues[0] != "" {
		seed, err := strconv.Atoi(seedValues[0])
		if err != nil {
			return errors.New("invalid seed value")
		}
		videoGenerationReq.Seed = &seed
	}

	if videoURIValues := form.Value["video_uri"]; len(videoURIValues) > 0 && videoURIValues[0] != "" {
		videoURI := videoURIValues[0]
		videoGenerationReq.VideoURI = &videoURI
	}

	// Extract fallbacks
	if fallbackValues := form.Value["fallbacks"]; len(fallbackValues) > 0 {
		videoGenerationReq.Fallbacks = fallbackValues
	}

	return nil
}

// enableRawRequestResponseForContainer sets per-request overrides to always capture and
// send back raw request/response for container operations. Container operations don't have
// model-specific content, so raw data is useful for debugging and should be enabled by default.
func enableRawRequestResponseForContainer(bifrostCtx *schemas.BifrostContext) {
	bifrostCtx.SetValue(schemas.BifrostContextKeySendBackRawRequest, true)
	bifrostCtx.SetValue(schemas.BifrostContextKeySendBackRawResponse, true)
	bifrostCtx.SetValue(schemas.BifrostContextKeyStoreRawRequestResponse, true)
}

// parseContainerFileCreateMultipartRequest is a RequestParser that handles multipart/form-data for container file create requests
func parseContainerFileCreateMultipartRequest(ctx *fasthttp.RequestCtx, req interface{}) error {
	createReq, ok := req.(*schemas.BifrostContainerFileCreateRequest)
	if !ok {
		return errors.New("invalid request type for container file create")
	}

	contentType := string(ctx.Request.Header.ContentType())
	if !strings.HasPrefix(contentType, "multipart/form-data") {
		return nil // Let JSON parsing handle it
	}

	// Parse multipart form
	form, err := ctx.MultipartForm()
	if err != nil {
		return err
	}

	// Extract file (optional for multipart - could be file_id instead)
	if fileHeaders := form.File["file"]; len(fileHeaders) > 0 {
		fileHeader := fileHeaders[0]
		file, err := fileHeader.Open()
		if err != nil {
			return err
		}
		defer file.Close()

		fileData, err := io.ReadAll(file)
		if err != nil {
			return err
		}
		createReq.File = fileData
	}

	// Extract optional file_id
	if fileIDValues := form.Value["file_id"]; len(fileIDValues) > 0 && fileIDValues[0] != "" {
		fileID := fileIDValues[0]
		createReq.FileID = &fileID
	}

	// Extract optional file_path
	if filePathValues := form.Value["file_path"]; len(filePathValues) > 0 && filePathValues[0] != "" {
		filePath := filePathValues[0]
		createReq.Path = &filePath
	}

	// Extract optional provider
	if providerValues := form.Value["provider"]; len(providerValues) > 0 {
		if providerValue := strings.TrimSpace(providerValues[0]); providerValue != "" {
			createReq.Provider = schemas.ModelProvider(providerValue)
		}
	}

	return nil
}

// openAIRawRequestBodyRewriter returns the raw-body rewriter for an OpenAI request kind whose JSON body carries text a
// plugin may change, or nil when the kind carries none or is sent as a multipart upload.
func openAIRawRequestBodyRewriter(requestType schemas.RequestType) schemas.RawRequestBodyTextRewriter {
	var collect rawRequestTextPathCollector
	switch requestType {
	case schemas.ChatCompletionRequest:
		collect = collectOpenAIChatRawRequestTextPaths
	case schemas.ResponsesRequest, schemas.CompactionRequest:
		// A compaction body carries the same input and instructions as a Responses body.
		collect = collectOpenAIResponsesRawRequestTextPaths
	case schemas.TextCompletionRequest:
		collect = collectOpenAITextCompletionRawRequestTextPaths
	case schemas.SpeechRequest:
		collect = collectRawRequestStringFields("input", "instructions")
	case schemas.ImageGenerationRequest:
		collect = collectRawRequestStringFields("prompt")
	default:
		return nil
	}
	return func(rawBody []byte, replacements map[string]string) ([]byte, error) {
		return rewriteRawRequestTextFields(rawBody, replacements, collect)
	}
}

// collectOpenAIChatRawRequestTextPaths selects Chat Completions message text and tool-call arguments, the fields
// mirrored as mutable normalized text. Names, tool definitions, and other request fields stay untouched.
func collectOpenAIChatRawRequestTextPaths(root gjson.Result, _ map[string]string) ([]string, error) {
	paths := make([]string, 0)
	messages := root.Get("messages")
	if !messages.Exists() || messages.Type == gjson.Null {
		return paths, nil
	}
	if !messages.IsArray() {
		return nil, fmt.Errorf("raw OpenAI chat messages must be an array")
	}
	var collectErr error
	messages.ForEach(func(index, message gjson.Result) bool {
		messagePath := rawRequestArrayPath("messages", int(index.Int()))
		collectErr = collectOpenAIRawContentPaths(&paths, message.Get("content"), rawRequestObjectPath(messagePath, "content"), "text")
		if collectErr != nil {
			return false
		}
		toolCallsPath := rawRequestObjectPath(messagePath, "tool_calls")
		message.Get("tool_calls").ForEach(func(callIndex, call gjson.Result) bool {
			functionPath := rawRequestObjectPath(rawRequestArrayPath(toolCallsPath, int(callIndex.Int())), "function")
			collectErr = appendRawRequestStringPath(&paths, call.Get("function.arguments"), rawRequestObjectPath(functionPath, "arguments"))
			return collectErr == nil
		})
		return collectErr == nil
	})
	return paths, collectErr
}

// collectOpenAIResponsesRawRequestTextPaths selects Responses instructions, input text, function-call arguments,
// custom-tool input, and tool outputs, the fields mirrored as mutable normalized text. Reasoning items, IDs, and tool
// definitions stay untouched.
func collectOpenAIResponsesRawRequestTextPaths(root gjson.Result, _ map[string]string) ([]string, error) {
	paths := make([]string, 0)
	if err := appendRawRequestStringPath(&paths, root.Get("instructions"), "instructions"); err != nil {
		return nil, err
	}
	input := root.Get("input")
	switch {
	case !input.Exists() || input.Type == gjson.Null:
		return paths, nil
	case input.Type == gjson.String:
		return append(paths, "input"), nil
	case !input.IsArray():
		return nil, fmt.Errorf("raw OpenAI Responses input must be a string or an array")
	}
	var collectErr error
	input.ForEach(func(index, item gjson.Result) bool {
		collectErr = collectOpenAIResponsesItemPaths(&paths, item, rawRequestArrayPath("input", int(index.Int())))
		return collectErr == nil
	})
	return paths, collectErr
}

// collectOpenAIResponsesItemPaths selects the mutable text of one Responses input item by its type; items without
// mutable text, such as reasoning, contribute nothing.
func collectOpenAIResponsesItemPaths(paths *[]string, item gjson.Result, path string) error {
	if !item.IsObject() {
		return fmt.Errorf("raw OpenAI Responses input item %q must be an object", path)
	}
	switch schemas.ResponsesMessageType(item.Get("type").String()) {
	case schemas.ResponsesMessageTypeFunctionCall:
		return appendRawRequestStringPath(paths, item.Get("arguments"), rawRequestObjectPath(path, "arguments"))
	case schemas.ResponsesMessageTypeCustomToolCall:
		return appendRawRequestStringPath(paths, item.Get("input"), rawRequestObjectPath(path, "input"))
	case schemas.ResponsesMessageTypeFunctionCallOutput, schemas.ResponsesMessageTypeCustomToolCallOutput:
		return collectOpenAIRawContentPaths(paths, item.Get("output"), rawRequestObjectPath(path, "output"),
			string(schemas.ResponsesInputMessageContentBlockTypeText), string(schemas.ResponsesOutputMessageContentTypeText))
	case "", schemas.ResponsesMessageTypeMessage:
		return collectOpenAIRawContentPaths(paths, item.Get("content"), rawRequestObjectPath(path, "content"),
			string(schemas.ResponsesInputMessageContentBlockTypeText), string(schemas.ResponsesOutputMessageContentTypeText))
	}
	return nil
}

// collectOpenAIRawContentPaths selects string content, or the parts of a content list whose type is one of textTypes
// (their text) or refusal (their refusal). Other parts, such as images and files, stay untouched.
func collectOpenAIRawContentPaths(paths *[]string, content gjson.Result, path string, textTypes ...string) error {
	switch {
	case !content.Exists() || content.Type == gjson.Null:
		return nil
	case content.Type == gjson.String:
		*paths = append(*paths, path)
		return nil
	case !content.IsArray():
		return fmt.Errorf("raw OpenAI content %q must be a string or an array", path)
	}
	var collectErr error
	content.ForEach(func(index, part gjson.Result) bool {
		partPath := rawRequestArrayPath(path, int(index.Int()))
		switch partType := part.Get("type").String(); {
		case partType == "refusal":
			collectErr = appendRawRequestStringPath(paths, part.Get("refusal"), rawRequestObjectPath(partPath, "refusal"))
		case slices.Contains(textTypes, partType):
			collectErr = appendRawRequestStringPath(paths, part.Get("text"), rawRequestObjectPath(partPath, "text"))
		}
		return collectErr == nil
	})
	return collectErr
}

// collectOpenAITextCompletionRawRequestTextPaths selects the legacy completions prompt: a string, or the strings of a
// prompt array. Token-array prompts carry no text and are left alone.
func collectOpenAITextCompletionRawRequestTextPaths(root gjson.Result, _ map[string]string) ([]string, error) {
	paths := make([]string, 0)
	prompt := root.Get("prompt")
	if !prompt.IsArray() {
		err := appendRawRequestStringPath(&paths, prompt, "prompt")
		return paths, err
	}
	prompt.ForEach(func(index, part gjson.Result) bool {
		if part.Type == gjson.String {
			paths = append(paths, rawRequestArrayPath("prompt", int(index.Int())))
		}
		return true
	})
	return paths, nil
}

// collectRawRequestStringFields returns a collector for top-level string fields of a JSON body, for request kinds
// whose only mutable text is a few flat fields.
func collectRawRequestStringFields(fields ...string) rawRequestTextPathCollector {
	return func(root gjson.Result, _ map[string]string) ([]string, error) {
		paths := make([]string, 0, len(fields))
		for _, field := range fields {
			if err := appendRawRequestStringPath(&paths, root.Get(field), rawRequestObjectPath("", field)); err != nil {
				return nil, err
			}
		}
		return paths, nil
	}
}
