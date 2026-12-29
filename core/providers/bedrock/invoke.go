package bedrock

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/bytedance/sonic"
	"github.com/google/uuid"
	"github.com/maximhq/bifrost/core/providers/anthropic"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/tidwall/gjson"
)

// GetExtraParams implements the RequestBodyWithExtraParams interface
func (r *BedrockInvokeRequest) GetExtraParams() map[string]interface{} {
	return r.ExtraParams
}

// IsStreamingRequested implements the StreamingRequest interface
func (r *BedrockInvokeRequest) IsStreamingRequested() bool {
	return r.Stream
}

// Known fields for BedrockInvokeRequest — used by UnmarshalJSON to capture extras
var bedrockInvokeRequestKnownFields = map[string]bool{
	// Common
	"messages": true, "system": true, "prompt": true,
	"temperature": true, "top_p": true, "top_k": true,
	"max_tokens": true, "max_tokens_to_sample": true, "max_gen_len": true,
	"stop": true, "stop_sequences": true,
	// Anthropic
	"anthropic_version": true, "anthropic_beta": true,
	"tools": true, "tool_choice": true, "thinking": true,
	"output_config": true, "metadata": true,
	// Nova
	"schemaVersion": true, "inferenceConfig": true, "toolConfig": true,
	"additionalModelRequestFields": true,
	// Llama
	"images": true,
	// Cohere
	"p": true, "k": true, "return_likelihoods": true,
	"num_generations": true, "logit_bias": true, "truncate": true,
	"message": true, "chat_history": true,
	// AI21
	"n": true, "frequency_penalty": true, "presence_penalty": true,
	// Bedrock image gen / edit / variation (Titan/Nova Canvas)
	"taskType": true, "textToImageParams": true, "imageVariationParams": true,
	"inPaintingParams": true, "outPaintingParams": true, "backgroundRemovalParams": true,
	"imageGenerationConfig": true,
	// Stability AI image
	"image": true, "mask": true, "negative_prompt": true,
	"aspect_ratio": true, "output_format": true, "seed": true,
	// Embeddings
	"inputText": true, "texts": true, "input_type": true,
	"normalize": true, "dimensions": true,
	"embedding_types": true, "embeddingTypes": true,
	"output_dimension": true, "inputs": true,
	"inputImage": true, "embeddingConfig": true,
	// Internal
	"stream": true, "extra_params": true,
}

// UnmarshalJSON implements custom JSON unmarshalling for BedrockInvokeRequest.
// It captures unknown fields into ExtraParams and normalizes AI21 Jamba messages
// (where content may be a string instead of []BedrockContentBlock).
func (r *BedrockInvokeRequest) UnmarshalJSON(data []byte) error {
	// Create an alias to avoid infinite recursion
	type Alias BedrockInvokeRequest
	aux := &struct {
		*Alias
		// Override Messages to use raw JSON for AI21 normalization
		Messages json.RawMessage `json:"messages,omitempty"`
	}{
		Alias: (*Alias)(r),
	}

	if err := sonic.Unmarshal(data, aux); err != nil {
		return err
	}

	// Normalize messages: handle AI21 Jamba where content can be a plain string
	if len(aux.Messages) > 0 {
		r.Messages = nil // Clear before re-parsing

		// Try standard []BedrockMessage first
		var standardMsgs []BedrockMessage
		if err := sonic.Unmarshal(aux.Messages, &standardMsgs); err == nil {
			r.Messages = applyMessageContentCacheControl(standardMsgs, aux.Messages)
		} else {
			// Try AI21 format where content is a string
			var rawMsgs []struct {
				Role    BedrockMessageRole `json:"role"`
				Content json.RawMessage    `json:"content"`
			}
			if err := sonic.Unmarshal(aux.Messages, &rawMsgs); err == nil {
				for _, rm := range rawMsgs {
					msg := BedrockMessage{Role: rm.Role}
					// Try as string first (AI21 format)
					var contentStr string
					if err := sonic.Unmarshal(rm.Content, &contentStr); err == nil {
						msg.Content = []BedrockContentBlock{{Text: &contentStr}}
					} else if len(rm.Content) > 0 {
						// Fall back to standard content blocks. A block that fails to
						// decode is the caller's error: dropping it here sent the message
						// upstream with its content silently gone.
						var blocks []BedrockContentBlock
						if err := sonic.Unmarshal(rm.Content, &blocks); err != nil {
							return fmt.Errorf("invalid message content: %w", err)
						}
						msg.Content = blocks
					}
					r.Messages = append(r.Messages, msg)
				}
				// The standard path above translates cache_control into cache
				// points; this one has to as well. A single message whose
				// content is a bare string diverts the whole request here, so
				// skipping it dropped cache_control from every other message in
				// the same request too.
				r.Messages = applyMessageContentCacheControl(r.Messages, aux.Messages)
			}
		}
	}

	// Parse raw JSON to extract unknown fields into ExtraParams
	var rawData map[string]json.RawMessage
	if err := sonic.Unmarshal(data, &rawData); err != nil {
		return err
	}

	if r.ExtraParams == nil {
		r.ExtraParams = make(map[string]interface{})
	}

	// Preserve nested key ordering for prompt caching.
	for key, value := range rawData {
		if !bedrockInvokeRequestKnownFields[key] {
			var buf bytes.Buffer
			if err := json.Compact(&buf, value); err == nil {
				r.ExtraParams[key] = json.RawMessage(buf.Bytes())
			} else {
				r.ExtraParams[key] = json.RawMessage(value)
			}
		}
	}

	return nil
}

// UnmarshalJSON implements custom JSON unmarshalling for BedrockContentBlock.
// Bedrock's InvokeModel route passes Claude's native Anthropic Messages format
// straight through, so content blocks may arrive in Anthropic's type-discriminated
// shape (e.g. {"type":"tool_use","id",...}) instead of Converse's field-name-
// discriminated shape ({"toolUse":{"toolUseId",...}}). A plain struct-tag unmarshal
// leaves every field nil in that case without erroring. This detects the Anthropic
// shape via its "type" field (absent from every valid Converse-shaped block) and
// normalizes it into the Converse-shaped fields below; Converse-shaped and
// plain-text input is left byte-for-byte equivalent to the previous behavior.
func (b *BedrockContentBlock) UnmarshalJSON(data []byte) error {
	type Alias BedrockContentBlock
	aux := &struct {
		Type   *string `json:"type,omitempty"`
		Source *struct {
			Type      string `json:"type,omitempty"`
			MediaType string `json:"media_type,omitempty"`
			Data      string `json:"data,omitempty"`
			URL       string `json:"url,omitempty"`
		} `json:"source,omitempty"`
		Title     *string         `json:"title,omitempty"`
		Citations json.RawMessage `json:"citations,omitempty"` // settings object on documents, citation array on replayed text
		ID        *string         `json:"id,omitempty"`
		Name      *string         `json:"name,omitempty"`
		Input     json.RawMessage `json:"input,omitempty"`
		ToolUseID *string         `json:"tool_use_id,omitempty"`
		Content   json.RawMessage `json:"content,omitempty"`
		IsError   *bool           `json:"is_error,omitempty"`
		Thinking  *string         `json:"thinking,omitempty"`
		Signature *string         `json:"signature,omitempty"`
		Data      *string         `json:"data,omitempty"`
		ToolName  *string         `json:"tool_name,omitempty"`
		*Alias
	}{
		Alias: (*Alias)(b),
	}

	if err := sonic.Unmarshal(data, aux); err != nil {
		return err
	}

	if aux.Type == nil {
		// Already Converse-shaped (or a coincidentally-matching plain-text block).
		return nil
	}

	switch *aux.Type {
	case "image":
		if aux.Source == nil || aux.Source.Data == "" {
			return nil
		}
		format := "jpeg"
		switch aux.Source.MediaType {
		case "image/png":
			format = "png"
		case "image/gif":
			format = "gif"
		case "image/webp":
			format = "webp"
		}
		imgData := aux.Source.Data
		b.Image = &BedrockImageSource{
			Format: format,
			Source: BedrockImageSourceData{Bytes: &imgData},
		}
	case "document":
		sourceType, mediaType, data, sourceURL := "", "", "", ""
		if aux.Source != nil {
			sourceType, mediaType, data, sourceURL = aux.Source.Type, aux.Source.MediaType, aux.Source.Data, aux.Source.URL
		}
		title := ""
		if aux.Title != nil {
			title = *aux.Title
		}
		document, err := anthropicDocumentToBedrock(sourceType, mediaType, data, sourceURL, title)
		if err != nil {
			return err
		}
		if len(aux.Citations) > 0 && string(aux.Citations) != "null" {
			var citations struct {
				Enabled *bool `json:"enabled"`
			}
			if err := sonic.Unmarshal(aux.Citations, &citations); err != nil {
				return err
			}
			// An absent or null "enabled" stays unset instead of becoming false.
			if citations.Enabled != nil {
				document.Citations = &BedrockCitationsConfig{Enabled: *citations.Enabled}
			}
		}
		b.Document = document
	case "tool_use":
		if aux.ID == nil || aux.Name == nil {
			return nil
		}
		b.ToolUse = &BedrockToolUse{
			ToolUseID: *aux.ID,
			Name:      *aux.Name,
			Input:     aux.Input,
		}
	case "tool_result":
		if aux.ToolUseID == nil {
			return nil
		}
		content, err := normalizeAnthropicToolResultContent(aux.Content)
		if err != nil {
			return err
		}
		b.ToolResult = &BedrockToolResult{
			ToolUseID: *aux.ToolUseID,
			Content:   content,
		}
		if aux.IsError != nil && *aux.IsError {
			b.ToolResult.Status = schemas.Ptr("error")
		}
	case "server_tool_use":
		// Only tool search is carried. Every other Anthropic server tool is either
		// Converse-representable or unsupported on this ingress, and reshaping one
		// here would be a silent behaviour change well beyond #7155.
		if aux.ID == nil || aux.Name == nil || !strings.HasPrefix(*aux.Name, "tool_search_tool_") {
			return nil
		}
		b.AnthropicToolSearchUse = &BedrockAnthropicToolSearchUse{ID: *aux.ID, Name: *aux.Name, Input: aux.Input}
	case "tool_search_tool_result":
		if aux.ToolUseID == nil {
			return nil
		}
		res := &BedrockAnthropicToolSearchResult{ToolUseID: *aux.ToolUseID}
		// Anthropic nests tool_references inside the content object
		// ({"type":"tool_search_tool_search_result","tool_references":[...]}); accept the
		// flat spelling too, mirroring AnthropicContentBlock.DiscoveredToolReferences.
		for _, path := range []string{"content.tool_references", "tool_references"} {
			refs := gjson.GetBytes(data, path)
			if !refs.Exists() {
				continue
			}
			for _, ref := range refs.Array() {
				if name := ref.Get("tool_name"); name.Exists() {
					res.ToolReferences = append(res.ToolReferences, name.String())
				}
			}
			break
		}
		b.AnthropicToolSearchResult = res
	case "tool_reference":
		if aux.ToolName == nil {
			return nil
		}
		b.AnthropicToolReference = aux.ToolName
	case "thinking":
		if aux.Thinking == nil {
			return nil
		}
		b.ReasoningContent = &BedrockReasoningContent{
			ReasoningText: &BedrockReasoningContentText{
				Text:      aux.Thinking,
				Signature: aux.Signature,
			},
		}
	case "redacted_thinking":
		if aux.Data == nil || *aux.Data == "" {
			return nil
		}
		// Converse carries the same block as a blob: Anthropic's data, base64-encoded once.
		data := *aux.Data
		if kind, payload, ok := schemas.ClaudeReasoningToken(data); ok && kind == schemas.ReasoningTokenKindRedacted {
			data = payload
		}
		b.ReasoningContent = &BedrockReasoningContent{RedactedContent: new(providerUtils.ConverseRedactedContentFromClaudeData(data))}
	}

	return nil
}

// anthropicDocumentToBedrock maps an Anthropic-native document block's source onto a
// Converse DocumentBlock. The base64 and text sources are inlined here. A url source is
// carried on the block and fetched by the Converse egress (materializeBedrockDocument),
// because the decoder has no request context and must not do I/O; that is the same
// fetch-and-inline every other Bedrock file_url already gets. Any other source, or a
// malformed one, is an error so the caller gets a 4xx rather than a request that reaches
// the model without the document. The title becomes the document name; naming rules and
// uniqueness are applied when the block is egressed. Errors never echo the URL: a
// pre-signed URL's query is a bearer credential.
func anthropicDocumentToBedrock(sourceType, mediaType, data, sourceURL, title string) (*BedrockDocumentSource, error) {
	var format string
	source := &BedrockDocumentSourceData{}
	switch sourceType {
	case "base64":
		if data == "" {
			return nil, fmt.Errorf("document block with a base64 source requires source.data")
		}
		var ok bool
		if format, _, ok = bedrockDocumentFormat(mediaType); !ok {
			return nil, fmt.Errorf("unsupported document media_type %q for a base64 source", mediaType)
		}
		source.Bytes = &data
	case "text":
		if data == "" {
			return nil, fmt.Errorf("document block with a text source requires source.data")
		}
		format = "txt"
		encoded := base64.StdEncoding.EncodeToString([]byte(data))
		source.Bytes = &encoded
	case "url":
		if sourceURL == "" {
			return nil, fmt.Errorf("document block with a url source requires source.url")
		}
		// Gate on the scheme before the egress fetches, as the other FetchAndEncodeURL
		// callers do, so an unusable scheme is a 4xx naming the scheme rather than a
		// low-level fetch failure.
		parsed, err := url.Parse(sourceURL)
		if err != nil {
			return nil, fmt.Errorf("document block has an invalid source.url")
		}
		switch strings.ToLower(parsed.Scheme) {
		case "http", "https":
		default:
			return nil, fmt.Errorf("unsupported document url scheme %q: only http and https are supported", parsed.Scheme)
		}
		if parsed.Hostname() == "" {
			return nil, fmt.Errorf("document url has no host")
		}
		// The extension is only a fallback hint for a server that answers octet-stream;
		// a recognised Content-Type from the fetch still wins.
		format, _ = bedrockDocumentFormatFromPath(sourceURL)
		source.URL = &sourceURL
	default:
		return nil, fmt.Errorf("unsupported document source type %q on the Bedrock invoke route: only base64, text and url sources are supported", sourceType)
	}
	return &BedrockDocumentSource{Format: format, Name: title, Source: source}, nil
}

// normalizeAnthropicToolResultContent decodes an Anthropic-native tool_result's
// "content" field, which per Anthropic's API is either a plain string or an
// array of content blocks. Array elements are decoded as []BedrockContentBlock,
// so a nested image, tool_use or tool_reference inside a tool_result is normalized recursively
// via BedrockContentBlock.UnmarshalJSON above.
func normalizeAnthropicToolResultContent(raw json.RawMessage) ([]BedrockContentBlock, error) {
	if len(raw) == 0 {
		return nil, nil
	}

	var asString string
	if err := sonic.Unmarshal(raw, &asString); err == nil {
		return []BedrockContentBlock{{Text: &asString}}, nil
	}

	var blocks []BedrockContentBlock
	if err := sonic.Unmarshal(raw, &blocks); err != nil {
		return nil, err
	}
	return blocks, nil
}

// DetectInvokeRequestType determines the request type from raw JSON body and model ID
// without full deserialization, keeping detection logic colocated with conversion methods.
func DetectInvokeRequestType(body []byte, modelID string) schemas.RequestType {
	// Messages → chat/responses path
	if node, _ := sonic.Get(body, "messages"); node.Exists() {
		if raw, err := node.Raw(); err == nil && raw != "null" && raw != "[]" {
			return schemas.ResponsesRequest
		}
	}

	// Titan uses "inputText" for both embeddings and text generation.
	// Use the model ID to disambiguate: embedding models contain "embed".
	if node, _ := sonic.Get(body, "inputText"); node.Exists() {
		if strings.Contains(strings.ToLower(modelID), "embed") {
			return schemas.EmbeddingRequest
		}
		return schemas.TextCompletionRequest
	}

	// Cohere embedding: text-only (texts), image-only (images), or mixed (inputs).
	// Titan multimodal embedding sends inputImage, with inputText optional.
	// Use model ID to identify embed models, then check for any non-empty payload field.
	if strings.Contains(strings.ToLower(modelID), "embed") {
		for _, field := range []string{"texts", "images", "inputs", "inputImage"} {
			if node, _ := sonic.Get(body, field); node.Exists() {
				if raw, err := node.Raw(); err == nil && raw != "null" && raw != "[]" {
					return schemas.EmbeddingRequest
				}
			}
		}
	}

	// taskType-based image routing
	if taskNode, _ := sonic.Get(body, "taskType"); taskNode.Exists() {
		taskType, _ := taskNode.String()
		switch taskType {
		case TaskTypeTextImage:
			return schemas.ImageGenerationRequest
		case TaskTypeImageVariation:
			return schemas.ImageVariationRequest
		case TaskTypeInpainting, TaskTypeOutpainting, TaskTypeBackgroundRemoval:
			return schemas.ImageEditRequest
		case TaskTypeSingleEmbedding:
			return schemas.EmbeddingRequest
		}
	}

	// URL-decode the model ID once for all model-name checks below
	decodedModelID := modelID
	if unescaped, err := url.PathUnescape(modelID); err == nil {
		decodedModelID = unescaped
	}

	// Stability AI: supports both generation (prompt-only) and edit (image+prompt)
	if isStabilityAIModel(decodedModelID) {
		if node, _ := sonic.Get(body, "image"); node.Exists() {
			return schemas.ImageEditRequest
		}
		return schemas.ImageGenerationRequest
	}

	// explicit image field -> edit request
	if node, _ := sonic.Get(body, "image"); node.Exists() {
		return schemas.ImageEditRequest
	}

	// Checked after all body-field and model-specific signals so it doesn't shadow known models.
	if isPromptOnlyImageGenerationModel(decodedModelID) {
		return schemas.ImageGenerationRequest
	}

	return schemas.TextCompletionRequest
}

// IsMessagesRequest returns true when the request uses a messages-based format
// (Anthropic Messages API, Nova, or AI21 Jamba — has messages array)
func (r *BedrockInvokeRequest) IsMessagesRequest() bool {
	return len(r.Messages) > 0
}

// IsCohereCommandRRequest returns true for Cohere Command R/R+ native format
// (uses singular "message" field + "chat_history", not "messages" array or "prompt")
func (r *BedrockInvokeRequest) IsCohereCommandRRequest() bool {
	return r.Message != "" && r.Prompt == "" && len(r.Messages) == 0
}

// ToBedrockConverseRequest converts the invoke request to BedrockConverseRequest
// so we can reuse ToBifrostResponsesRequest() for messages-based requests.
// InvokeModel guardrail request headers, the AWS-native way to name a guardrail on the
// InvokeModel and InvokeModelWithResponseStream APIs (Converse takes a body field instead).
const (
	GuardrailIdentifierHeader = guardrailIdentifierHeader
	GuardrailVersionHeader    = guardrailVersionHeader
	GuardrailTraceHeader      = guardrailTraceHeader
)

// ApplyGuardrailHeaders records the X-Amzn-Bedrock-Guardrail* request headers of an
// InvokeModel ingress call on the request, as the Converse-shaped guardrailConfig extra
// param that ToBedrockConverseRequest lifts into the typed config. AWS requires both the
// identifier and the version, so one without the other is ignored. Header values win over a
// body guardrailConfig, which is a Bifrost extension AWS itself never reads.
func (r *BedrockInvokeRequest) ApplyGuardrailHeaders(identifier, version, trace string) {
	if identifier == "" || version == "" {
		return
	}
	if r.ExtraParams == nil {
		r.ExtraParams = make(map[string]interface{}, 1)
	} else {
		// The map may be shared with other in-process requests, so this one gets its own copy.
		r.ExtraParams = maps.Clone(r.ExtraParams)
	}
	config, _ := extraParamObject(r.ExtraParams["guardrailConfig"])
	if config == nil {
		config = make(map[string]interface{}, 3)
	} else {
		// A decoded map is the caller's own, possibly shared across requests, so write to a copy.
		config = maps.Clone(config)
	}
	config["guardrailIdentifier"] = identifier
	config["guardrailVersion"] = version
	if trace != "" {
		// The InvokeModel header takes ENABLED/DISABLED/ENABLED_FULL; Converse only accepts lowercase.
		config["trace"] = strings.ToLower(trace)
	}
	r.ExtraParams["guardrailConfig"] = config
}

// liftInvokeGuardrailConfig folds guardrail fields that an InvokeModel body carries as
// unknown top-level keys into the typed Converse GuardrailConfig, which is the only form
// the Bedrock -> Bifrost converter reads (it never forwards arbitrary extra params).
// amazon-bedrock-guardrailConfig is AWS's own InvokeModel field (tagSuffix,
// streamProcessingMode); a Converse-shaped guardrailConfig is how an invoke client names
// the guardrail through Bifrost, since the X-Amzn-Bedrock-Guardrail* request headers are
// not read on this route. Either field may arrive as a decoded map (in-process) or as raw
// JSON (HTTP ingress).
func liftInvokeGuardrailConfig(req *BedrockConverseRequest) {
	if req == nil || len(req.ExtraParams) == 0 {
		return
	}
	config := req.GuardrailConfig
	if raw, ok := extraParamObject(req.ExtraParams["guardrailConfig"]); ok {
		delete(req.ExtraParams, "guardrailConfig")
		if config == nil {
			config = &BedrockGuardrailConfig{}
		}
		if value, ok := raw["guardrailIdentifier"].(string); ok {
			config.GuardrailIdentifier = value
		}
		if value, ok := raw["guardrailVersion"].(string); ok {
			config.GuardrailVersion = value
		}
		if value, ok := raw["trace"].(string); ok && value != "" {
			config.Trace = &value
		}
		if value, ok := raw["streamProcessingMode"].(string); ok && value != "" {
			config.StreamProcessingMode = &value
		}
		if value, ok := raw["tagSuffix"].(string); ok && value != "" {
			config.TagSuffix = value
		}
	}
	if raw, ok := extraParamObject(req.ExtraParams["amazon-bedrock-guardrailConfig"]); ok {
		delete(req.ExtraParams, "amazon-bedrock-guardrailConfig")
		if config == nil {
			config = &BedrockGuardrailConfig{}
		}
		if value, ok := raw["tagSuffix"].(string); ok && value != "" {
			config.TagSuffix = value
		}
		if value, ok := raw["streamProcessingMode"].(string); ok && value != "" {
			config.StreamProcessingMode = &value
		}
	}
	req.GuardrailConfig = config
	if len(req.ExtraParams) == 0 {
		req.ExtraParams = nil
	}
}

// extraParamObject returns an extra param that is a JSON object, whether it was decoded
// already (in-process callers) or captured as raw JSON by UnmarshalJSON (HTTP ingress).
func extraParamObject(value any) (map[string]interface{}, bool) {
	switch v := value.(type) {
	case map[string]interface{}:
		return v, v != nil
	case json.RawMessage:
		var out map[string]interface{}
		if err := sonic.Unmarshal(v, &out); err != nil || out == nil {
			return nil, false
		}
		return out, true
	case []byte:
		var out map[string]interface{}
		if err := sonic.Unmarshal(v, &out); err != nil || out == nil {
			return nil, false
		}
		return out, true
	}
	return nil, false
}

func (r *BedrockInvokeRequest) ToBedrockConverseRequest() *BedrockConverseRequest {
	converseReq := &BedrockConverseRequest{
		ModelID:     r.ModelID,
		Messages:    r.Messages,
		Stream:      r.Stream,
		ExtraParams: r.ExtraParams,
	}

	// Convert system field: interface{} → []BedrockSystemMessage
	converseReq.System = r.parseSystemMessages()

	liftInvokeGuardrailConfig(converseReq)

	// Handle InferenceConfig: if Nova-style InferenceConfig is set, use it directly.
	// Otherwise, build from top-level fields.
	if r.InferenceConfig != nil {
		converseReq.InferenceConfig = r.InferenceConfig
	} else {
		inferenceConfig := &BedrockInferenceConfig{}
		hasConfig := false

		// MaxTokens: prefer max_tokens, fall back to max_tokens_to_sample
		if r.MaxTokens != nil {
			inferenceConfig.MaxTokens = r.MaxTokens
			hasConfig = true
		} else if r.MaxTokensToSample != nil {
			inferenceConfig.MaxTokens = r.MaxTokensToSample
			hasConfig = true
		}

		if r.Temperature != nil {
			inferenceConfig.Temperature = r.Temperature
			hasConfig = true
		}
		if r.TopP != nil {
			inferenceConfig.TopP = r.TopP
			hasConfig = true
		}

		// StopSequences: prefer stop_sequences, fall back to stop
		if len(r.StopSequences) > 0 {
			inferenceConfig.StopSequences = r.StopSequences
			hasConfig = true
		} else if len(r.Stop) > 0 {
			inferenceConfig.StopSequences = r.Stop
			hasConfig = true
		}

		if hasConfig {
			converseReq.InferenceConfig = inferenceConfig
		}
	}

	// Handle ToolConfig: if Nova-style ToolConfig is set, use it directly.
	// Otherwise, convert from Anthropic tool format if present.
	if r.ToolConfig != nil {
		converseReq.ToolConfig = r.ToolConfig
	} else if r.Tools != nil {
		converseReq.ToolConfig = r.convertAnthropicTools()
	}

	// Build AdditionalModelRequestFields for model-family-specific fields
	additionalFields := schemas.NewOrderedMap()
	hasAdditional := false

	// TopK → additionalModelRequestFields (not a standard Converse field)
	if r.TopK != nil {
		additionalFields.Set("top_k", *r.TopK)
		hasAdditional = true
	}

	// Anthropic thinking/reasoning
	if r.Thinking != nil {
		additionalFields.Set("thinking", r.Thinking)
		hasAdditional = true
	}

	// Anthropic output_config
	if r.OutputConfig != nil {
		additionalFields.Set("output_config", r.OutputConfig)
		hasAdditional = true
	}

	// Anthropic disable_parallel_tool_use has no typed Converse slot; this is the spelling Converse takes.
	if choice, ok := r.ToolChoice.(map[string]interface{}); ok && converseReq.ToolConfig != nil && choice["type"] != "none" {
		if disable, ok := choice["disable_parallel_tool_use"].(bool); ok {
			additionalFields.Set("tool_choice", schemas.NewOrderedMapFromPairs(schemas.Pair{Key: "disable_parallel_tool_use", Value: disable}))
			hasAdditional = true
		}
	}

	// AI21-specific fields
	if r.N != nil {
		additionalFields.Set("n", *r.N)
		hasAdditional = true
	}
	if r.FrequencyPenalty != nil {
		additionalFields.Set("frequency_penalty", *r.FrequencyPenalty)
		hasAdditional = true
	}
	if r.PresencePenalty != nil {
		additionalFields.Set("presence_penalty", *r.PresencePenalty)
		hasAdditional = true
	}

	// Nova AdditionalModelRequestFields (merge if present)
	if r.AdditionalModelRequestFields != nil {
		if amrf, ok := r.AdditionalModelRequestFields.(map[string]interface{}); ok {
			for k, v := range amrf {
				additionalFields.Set(k, v)
				hasAdditional = true
			}
		}
	}

	if hasAdditional {
		converseReq.AdditionalModelRequestFields = additionalFields
	}

	return converseReq
}

// ToBifrostTextCompletionRequest handles ALL prompt-based families
// (Anthropic legacy, Mistral, Llama, Cohere Command, Cohere Command R).
func (r *BedrockInvokeRequest) ToBifrostTextCompletionRequest(ctx *schemas.BifrostContext) *schemas.BifrostTextCompletionRequest {
	// Normalize prompt: Cohere Command R uses "message" field, not "prompt"
	prompt := r.Prompt
	if prompt == "" && r.Message != "" {
		prompt = r.buildCohereCommandRPrompt()
	}

	// Normalize max tokens: Llama uses max_gen_len
	maxTokens := r.MaxTokens
	if maxTokens == nil && r.MaxGenLen != nil {
		maxTokens = r.MaxGenLen
	}

	// Normalize top_p/top_k: Cohere uses p/k
	topP := r.TopP
	if topP == nil && r.CohereP != nil {
		topP = r.CohereP
	}
	topK := r.TopK
	if topK == nil && r.CohereK != nil {
		topK = r.CohereK
	}

	// Build a BedrockTextCompletionRequest and delegate to its ToBifrostTextCompletionRequest
	textReq := &BedrockTextCompletionRequest{
		ModelID:           r.ModelID,
		Prompt:            prompt,
		MaxTokens:         maxTokens,
		MaxTokensToSample: r.MaxTokensToSample,
		Temperature:       r.Temperature,
		TopP:              topP,
		TopK:              topK,
		Stop:              r.Stop,
		StopSequences:     r.StopSequences,
		Messages:          r.Messages,
		System:            r.System,
		AnthropicVersion:  r.AnthropicVersion,
		Stream:            r.Stream,
		ExtraParams:       r.ExtraParams,
	}
	return textReq.ToBifrostTextCompletionRequest(ctx)
}

// novaSingleEmbeddingMediaPart maps one of Nova's native media objects back onto a
// canonical media part. The format travels as a media type, which the outbound converter
// turns into the same format name again.
func novaSingleEmbeddingMediaPart(kind, format string, source BedrockNovaEmbeddingSource) (*schemas.EmbeddingMediaPart, error) {
	media := &schemas.EmbeddingMediaPart{}
	if mediaType, ok := novaEmbeddingMediaTypes[format]; ok {
		media.MIMEType = &mediaType
	}
	switch {
	case source.Bytes != nil:
		bytesCopy := *source.Bytes
		media.Data = &bytesCopy
	case source.S3Location != nil:
		uri := source.S3Location.URI
		media.URL = &uri
	default:
		return nil, providerUtils.InvalidRequestErrorf("singleEmbeddingParams.%s.source carries neither bytes nor s3Location", kind)
	}
	return media, nil
}

// novaSingleEmbeddingParamsToContent maps Nova's one-modality params object onto the
// canonical content parts.
func novaSingleEmbeddingParamsToContent(params *BedrockNovaSingleEmbeddingParams) (schemas.EmbeddingContent, error) {
	switch {
	case params.Text != nil:
		// A text source is S3-only on Nova and a canonical text part holds a string, so
		// there is nowhere to put it; the value form is the one that round-trips.
		if params.Text.Value == nil {
			return nil, providerUtils.InvalidRequestErrorf("singleEmbeddingParams.text requires value; an S3 text source is not supported here")
		}
		value := *params.Text.Value
		return schemas.EmbeddingContent{{Type: schemas.EmbeddingContentPartTypeText, Text: &value}}, nil
	case params.Image != nil:
		media, err := novaSingleEmbeddingMediaPart("image", params.Image.Format, params.Image.Source)
		if err != nil {
			return nil, err
		}
		return schemas.EmbeddingContent{{Type: schemas.EmbeddingContentPartTypeImage, Image: media}}, nil
	case params.Audio != nil:
		media, err := novaSingleEmbeddingMediaPart("audio", params.Audio.Format, params.Audio.Source)
		if err != nil {
			return nil, err
		}
		return schemas.EmbeddingContent{{Type: schemas.EmbeddingContentPartTypeAudio, Audio: media}}, nil
	case params.Video != nil:
		media, err := novaSingleEmbeddingMediaPart("video", params.Video.Format, params.Video.Source)
		if err != nil {
			return nil, err
		}
		return schemas.EmbeddingContent{{Type: schemas.EmbeddingContentPartTypeVideo, Video: media}}, nil
	default:
		return nil, providerUtils.InvalidRequestErrorf("singleEmbeddingParams carries no text, image, audio or video")
	}
}

// ToBifrostEmbeddingRequest converts the invoke request to a BifrostEmbeddingRequest.
// Handles the Titan (inputText), Cohere (texts) and Nova (singleEmbeddingParams) formats.
func (r *BedrockInvokeRequest) ToBifrostEmbeddingRequest(ctx *schemas.BifrostContext) (*schemas.BifrostEmbeddingRequest, error) {
	modelID := r.ModelID
	if unescaped, err := url.PathUnescape(r.ModelID); err == nil {
		modelID = unescaped
	}
	provider, model := schemas.ParseModelString(modelID, "")
	req := &schemas.BifrostEmbeddingRequest{
		Provider: provider,
		Model:    model,
	}

	var contents []schemas.EmbeddingInputItem
	if r.SingleEmbeddingParams != nil {
		content, err := novaSingleEmbeddingParamsToContent(r.SingleEmbeddingParams)
		if err != nil {
			return nil, err
		}
		contents = append(contents, schemas.EmbeddingInputItem{Content: content})
	} else if r.InputText != "" || r.InputImage != "" {
		// Titan's single-item shape: inputText and inputImage describe one input, so they
		// aggregate into one content list rather than two separate items.
		var content schemas.EmbeddingContent
		if r.InputText != "" {
			inputText := r.InputText
			content = append(content, schemas.EmbeddingContentPart{Type: schemas.EmbeddingContentPartTypeText, Text: &inputText})
		}
		if r.InputImage != "" {
			inputImage := r.InputImage
			content = append(content, schemas.EmbeddingContentPart{Type: schemas.EmbeddingContentPartTypeImage, Image: &schemas.EmbeddingMediaPart{Data: &inputImage}})
		}
		contents = append(contents, schemas.EmbeddingInputItem{Content: content})
	} else if len(r.Texts) > 0 {
		for _, t := range r.Texts {
			text := t
			contents = append(contents, schemas.EmbeddingInputItem{Content: schemas.EmbeddingContent{
				{Type: schemas.EmbeddingContentPartTypeText, Text: &text},
			}})
		}
	}
	for _, img := range r.Images {
		imgCopy := img
		contents = append(contents, schemas.EmbeddingInputItem{Content: schemas.EmbeddingContent{
			{Type: schemas.EmbeddingContentPartTypeImage, Image: &schemas.EmbeddingMediaPart{Data: &imgCopy}},
		}})
	}
	for i, input := range r.Inputs {
		content := make(schemas.EmbeddingContent, 0, len(input.Content))
		for j, block := range input.Content {
			switch block.Type {
			case "text":
				if block.Text == nil {
					return nil, providerUtils.InvalidRequestErrorf("inputs[%d].content[%d]: text block missing text", i, j)
				}
				t := *block.Text
				content = append(content, schemas.EmbeddingContentPart{Type: schemas.EmbeddingContentPartTypeText, Text: &t})
			case "image_url":
				if block.ImageURL == nil {
					return nil, providerUtils.InvalidRequestErrorf("inputs[%d].content[%d]: image_url block missing image_url", i, j)
				}
				u := block.ImageURL.URL
				content = append(content, schemas.EmbeddingContentPart{Type: schemas.EmbeddingContentPartTypeImage, Image: &schemas.EmbeddingMediaPart{URL: &u}})
			default:
				return nil, providerUtils.InvalidRequestErrorf("inputs[%d].content[%d]: unsupported embedding block type %q", i, j, block.Type)
			}
		}
		if len(content) > 0 {
			contents = append(contents, schemas.EmbeddingInputItem{Content: content})
		}
	}
	if len(contents) > 0 {
		req.Input = contents
	}

	extraParams := make(map[string]interface{})
	// Forward known embedding-only params into ExtraParams so the provider can pick them up
	if r.InputType != nil {
		extraParams["input_type"] = *r.InputType
	}
	if r.Normalize != nil {
		extraParams["normalize"] = *r.Normalize
	}
	if len(r.EmbeddingTypes) > 0 {
		extraParams["embedding_types"] = r.EmbeddingTypes
	}
	if len(r.TitanEmbeddingTypes) > 0 {
		extraParams["embeddingTypes"] = r.TitanEmbeddingTypes
	}
	if r.Truncate != nil {
		extraParams["truncate"] = *r.Truncate
	}
	if len(r.Images) > 0 {
		extraParams["images"] = r.Images
	}
	if len(r.Inputs) > 0 {
		extraParams["inputs"] = r.Inputs
	}
	if r.MaxTokens != nil {
		extraParams["max_tokens"] = *r.MaxTokens
	}
	// Nova's required knobs live inside singleEmbeddingParams, whose other fields the
	// content conversion above already consumed.
	if r.SingleEmbeddingParams != nil {
		if r.SingleEmbeddingParams.EmbeddingPurpose != "" {
			extraParams[BedrockNovaExtraParamEmbeddingPurpose] = string(r.SingleEmbeddingParams.EmbeddingPurpose)
		}
		if r.SingleEmbeddingParams.Text != nil && r.SingleEmbeddingParams.Text.TruncationMode != "" {
			extraParams[BedrockNovaExtraParamTruncationMode] = string(r.SingleEmbeddingParams.Text.TruncationMode)
		}
		if r.SingleEmbeddingParams.Video != nil && r.SingleEmbeddingParams.Video.EmbeddingMode != "" {
			extraParams[BedrockNovaExtraParamEmbeddingMode] = string(r.SingleEmbeddingParams.Video.EmbeddingMode)
		}
		if r.SingleEmbeddingParams.Image != nil && r.SingleEmbeddingParams.Image.DetailLevel != nil {
			extraParams[BedrockNovaExtraParamDetailLevel] = string(*r.SingleEmbeddingParams.Image.DetailLevel)
		}
	}
	// Merge any remaining extra params from the request
	for k, v := range r.ExtraParams {
		extraParams[k] = v
	}

	// output_dimension maps to Dimensions; prefer OutputDimension over Dimensions.
	// Titan's multimodal models carry the same value under embeddingConfig instead.
	dimensions := r.Dimensions
	if r.OutputDimension != nil {
		dimensions = r.OutputDimension
	}
	if r.EmbeddingConfig != nil && r.EmbeddingConfig.OutputEmbeddingLength != nil {
		dimensions = r.EmbeddingConfig.OutputEmbeddingLength
	}
	if r.SingleEmbeddingParams != nil && r.SingleEmbeddingParams.EmbeddingDimension != nil {
		dimensions = r.SingleEmbeddingParams.EmbeddingDimension
	}
	params := &schemas.EmbeddingParameters{
		Dimensions: dimensions,
	}
	if len(extraParams) > 0 {
		params.ExtraParams = extraParams
	}
	req.Params = params

	return req, nil
}

// ToBifrostImageGenerationRequest converts the invoke request to a BifrostImageGenerationRequest.
// Handles Titan/Nova Canvas (taskType=TEXT_IMAGE with textToImageParams) and Stability AI (flat prompt fields).
func (r *BedrockInvokeRequest) ToBifrostImageGenerationRequest(ctx *schemas.BifrostContext) *schemas.BifrostImageGenerationRequest {
	modelID := r.ModelID
	if unescaped, err := url.PathUnescape(r.ModelID); err == nil {
		modelID = unescaped
	}
	provider, model := schemas.ParseModelString(modelID, "")
	req := &schemas.BifrostImageGenerationRequest{
		Provider: provider,
		Model:    model,
	}

	params := &schemas.ImageGenerationParameters{
		NegativePrompt: r.NegativePrompt,
		AspectRatio:    r.AspectRatio,
		N:              r.N,
		OutputFormat:   r.OutputFormat,
		Seed:           r.Seed,
	}

	if r.TextToImageParams != nil {
		// Titan / Nova Canvas path
		req.Input = &schemas.ImageGenerationInput{Prompt: r.TextToImageParams.Text}
		if r.TextToImageParams.NegativeText != nil {
			params.NegativePrompt = r.TextToImageParams.NegativeText
		}
		if r.TextToImageParams.Style != nil {
			params.Style = r.TextToImageParams.Style
		}
		if cfg := r.ImageGenerationConfig; cfg != nil {
			params.N = cfg.NumberOfImages
			params.Seed = cfg.Seed
			params.Quality = cfg.Quality
			if cfg.Width != nil && cfg.Height != nil {
				size := fmt.Sprintf("%dx%d", *cfg.Width, *cfg.Height)
				params.Size = &size
			}
			if cfg.CfgScale != nil {
				if params.ExtraParams == nil {
					params.ExtraParams = make(map[string]interface{})
				}
				params.ExtraParams["cfgScale"] = *cfg.CfgScale
			}
		}
	} else {
		// Stability AI path — prompt comes from the top-level "prompt" field
		req.Input = &schemas.ImageGenerationInput{Prompt: r.Prompt}
	}

	// Forward any remaining ExtraParams
	if len(r.ExtraParams) > 0 {
		if params.ExtraParams == nil {
			params.ExtraParams = make(map[string]interface{})
		}
		for k, v := range r.ExtraParams {
			params.ExtraParams[k] = v
		}
	}

	req.Params = params
	return req
}

// ToBifrostImageEditRequest converts the invoke request to a BifrostImageEditRequest.
// Handles Titan/Nova Canvas (taskType in INPAINTING/OUTPAINTING/BACKGROUND_REMOVAL) and Stability AI (flat image/mask fields).
func (r *BedrockInvokeRequest) ToBifrostImageEditRequest(ctx *schemas.BifrostContext) (*schemas.BifrostImageEditRequest, error) {
	modelID := r.ModelID
	if unescaped, err := url.PathUnescape(r.ModelID); err == nil {
		modelID = unescaped
	}
	provider, model := schemas.ParseModelString(modelID, "")
	req := &schemas.BifrostImageEditRequest{
		Provider: provider,
		Model:    model,
	}
	params := &schemas.ImageEditParameters{
		NegativePrompt: r.NegativePrompt,
		Seed:           r.Seed,
	}

	if r.TaskType != nil {
		// Titan / Nova Canvas path
		switch *r.TaskType {
		case TaskTypeInpainting:
			if r.InPaintingParams == nil {
				return nil, fmt.Errorf("inPaintingParams required for INPAINTING task")
			}
			imgBytes, err := base64.StdEncoding.DecodeString(r.InPaintingParams.Image)
			if err != nil {
				return nil, fmt.Errorf("failed to decode inpainting image: %w", err)
			}
			req.Input = &schemas.ImageEditInput{
				Images: []schemas.ImageInput{{Image: imgBytes}},
				Prompt: r.InPaintingParams.Text,
			}
			params.Type = schemas.Ptr("inpainting")
			if r.InPaintingParams.NegativeText != nil {
				params.NegativePrompt = r.InPaintingParams.NegativeText
			}
			if r.InPaintingParams.MaskImage != nil {
				maskBytes, err := base64.StdEncoding.DecodeString(*r.InPaintingParams.MaskImage)
				if err != nil {
					return nil, fmt.Errorf("failed to decode inpainting mask: %w", err)
				}
				params.Mask = maskBytes
			}
			if r.InPaintingParams.MaskPrompt != nil || r.InPaintingParams.ReturnMask != nil {
				if params.ExtraParams == nil {
					params.ExtraParams = make(map[string]interface{})
				}
				if r.InPaintingParams.MaskPrompt != nil {
					params.ExtraParams["mask_prompt"] = *r.InPaintingParams.MaskPrompt
				}
				if r.InPaintingParams.ReturnMask != nil {
					params.ExtraParams["return_mask"] = *r.InPaintingParams.ReturnMask
				}
			}

		case TaskTypeOutpainting:
			if r.OutPaintingParams == nil {
				return nil, fmt.Errorf("outPaintingParams required for OUTPAINTING task")
			}
			imgBytes, err := base64.StdEncoding.DecodeString(r.OutPaintingParams.Image)
			if err != nil {
				return nil, fmt.Errorf("failed to decode outpainting image: %w", err)
			}
			req.Input = &schemas.ImageEditInput{
				Images: []schemas.ImageInput{{Image: imgBytes}},
				Prompt: r.OutPaintingParams.Text,
			}
			params.Type = schemas.Ptr("outpainting")
			if r.OutPaintingParams.NegativeText != nil {
				params.NegativePrompt = r.OutPaintingParams.NegativeText
			}
			if r.OutPaintingParams.MaskImage != nil {
				maskBytes, err := base64.StdEncoding.DecodeString(*r.OutPaintingParams.MaskImage)
				if err != nil {
					return nil, fmt.Errorf("failed to decode outpainting mask: %w", err)
				}
				params.Mask = maskBytes
			}
			if r.OutPaintingParams.MaskPrompt != nil || r.OutPaintingParams.ReturnMask != nil || r.OutPaintingParams.OutPaintingMode != nil {
				if params.ExtraParams == nil {
					params.ExtraParams = make(map[string]interface{})
				}
				if r.OutPaintingParams.MaskPrompt != nil {
					params.ExtraParams["mask_prompt"] = *r.OutPaintingParams.MaskPrompt
				}
				if r.OutPaintingParams.ReturnMask != nil {
					params.ExtraParams["return_mask"] = *r.OutPaintingParams.ReturnMask
				}
				if r.OutPaintingParams.OutPaintingMode != nil {
					params.ExtraParams["outpainting_mode"] = *r.OutPaintingParams.OutPaintingMode
				}
			}

		case TaskTypeBackgroundRemoval:
			if r.BackgroundRemovalParams == nil {
				return nil, fmt.Errorf("backgroundRemovalParams required for BACKGROUND_REMOVAL task")
			}
			imgBytes, err := base64.StdEncoding.DecodeString(r.BackgroundRemovalParams.Image)
			if err != nil {
				return nil, fmt.Errorf("failed to decode background removal image: %w", err)
			}
			req.Input = &schemas.ImageEditInput{
				Images: []schemas.ImageInput{{Image: imgBytes}},
			}
			params.Type = schemas.Ptr("background_removal")

		default:
			return nil, fmt.Errorf("unsupported taskType for image edit: %s", *r.TaskType)
		}

		// Map imageGenerationConfig fields into edit params (Titan/Nova Canvas only)
		if cfg := r.ImageGenerationConfig; cfg != nil {
			params.N = cfg.NumberOfImages
			params.Seed = cfg.Seed
			params.Quality = cfg.Quality
			if cfg.Width != nil && cfg.Height != nil {
				size := fmt.Sprintf("%dx%d", *cfg.Width, *cfg.Height)
				params.Size = &size
			}
			if cfg.CfgScale != nil {
				if params.ExtraParams == nil {
					params.ExtraParams = make(map[string]interface{})
				}
				params.ExtraParams["cfgScale"] = *cfg.CfgScale
			}
		}
	} else {
		// Stability AI path
		if r.Image == nil {
			return nil, fmt.Errorf("image field is required for Stability AI image edit")
		}
		imgBytes, err := base64.StdEncoding.DecodeString(*r.Image)
		if err != nil {
			return nil, fmt.Errorf("failed to decode stability AI image: %w", err)
		}
		req.Input = &schemas.ImageEditInput{
			Images: []schemas.ImageInput{{Image: imgBytes}},
			Prompt: r.Prompt,
		}
		// Infer task type from model name
		taskType, err := getStabilityAIEditTaskType(r.ModelID)
		if err != nil {
			return nil, fmt.Errorf("cannot determine Stability AI edit task: %w", err)
		}
		params.Type = &taskType
		if r.Mask != nil {
			maskBytes, err := base64.StdEncoding.DecodeString(*r.Mask)
			if err != nil {
				return nil, fmt.Errorf("failed to decode stability AI mask: %w", err)
			}
			params.Mask = maskBytes
		}
	}

	if len(r.ExtraParams) > 0 {
		if params.ExtraParams == nil {
			params.ExtraParams = make(map[string]interface{}, len(r.ExtraParams))
		}
		for k, v := range r.ExtraParams {
			params.ExtraParams[k] = v
		}
	}
	req.Params = params
	return req, nil
}

// ToBifrostImageVariationRequest converts the invoke request to a BifrostImageVariationRequest.
// Reads from imageVariationParams (Titan/Nova Canvas format).
func (r *BedrockInvokeRequest) ToBifrostImageVariationRequest(ctx *schemas.BifrostContext) (*schemas.BifrostImageVariationRequest, error) {
	if r.ImageVariationParams == nil || len(r.ImageVariationParams.Images) == 0 {
		return nil, fmt.Errorf("imageVariationParams.images is required for IMAGE_VARIATION")
	}

	primaryBytes, err := base64.StdEncoding.DecodeString(r.ImageVariationParams.Images[0])
	if err != nil {
		return nil, fmt.Errorf("failed to decode primary variation image: %w", err)
	}

	modelID := r.ModelID
	if unescaped, err := url.PathUnescape(r.ModelID); err == nil {
		modelID = unescaped
	}
	provider, model := schemas.ParseModelString(modelID, "")
	req := &schemas.BifrostImageVariationRequest{
		Provider: provider,
		Model:    model,
		Input: &schemas.ImageVariationInput{
			Image: schemas.ImageInput{Image: primaryBytes},
		},
	}

	params := &schemas.ImageVariationParameters{}
	extraParams := make(map[string]interface{})

	// Additional images (index 1+) stored under "images" key for the provider
	if len(r.ImageVariationParams.Images) > 1 {
		additionalImages := make([][]byte, 0, len(r.ImageVariationParams.Images)-1)
		for _, imgB64 := range r.ImageVariationParams.Images[1:] {
			imgBytes, err := base64.StdEncoding.DecodeString(imgB64)
			if err != nil {
				return nil, fmt.Errorf("failed to decode additional variation image: %w", err)
			}
			additionalImages = append(additionalImages, imgBytes)
		}
		extraParams["images"] = additionalImages
	}

	// Text / negative text / similarity strength go to ExtraParams (provider reads them from there)
	if r.ImageVariationParams.Text != nil {
		extraParams["prompt"] = *r.ImageVariationParams.Text
	}
	if r.ImageVariationParams.NegativeText != nil {
		extraParams["negativeText"] = *r.ImageVariationParams.NegativeText
	}
	if r.ImageVariationParams.SimilarityStrength != nil {
		extraParams["similarityStrength"] = *r.ImageVariationParams.SimilarityStrength
	}

	// ImageGenerationConfig → N, Size, Seed, Quality, CfgScale
	if cfg := r.ImageGenerationConfig; cfg != nil {
		params.N = cfg.NumberOfImages
		if cfg.Width != nil && cfg.Height != nil {
			size := fmt.Sprintf("%dx%d", *cfg.Width, *cfg.Height)
			params.Size = &size
		}
		if cfg.Seed != nil {
			extraParams["seed"] = *cfg.Seed
		}
		if cfg.Quality != nil {
			extraParams["quality"] = *cfg.Quality
		}
		if cfg.CfgScale != nil {
			extraParams["cfgScale"] = *cfg.CfgScale
		}
	}

	// Forward any remaining ExtraParams from the request body
	for k, v := range r.ExtraParams {
		extraParams[k] = v
	}
	if len(extraParams) > 0 {
		params.ExtraParams = extraParams
	}

	req.Params = params
	return req, nil
}

// buildCohereCommandRPrompt converts Cohere Command R's message + chat_history into a text prompt.
func (r *BedrockInvokeRequest) buildCohereCommandRPrompt() string {
	var sb strings.Builder
	for _, hist := range r.ChatHistory {
		role := hist.Role
		if strings.EqualFold(role, "USER") {
			sb.WriteString("User: ")
		} else {
			sb.WriteString("Assistant: ")
		}
		sb.WriteString(hist.Message)
		sb.WriteString("\n")
	}
	sb.WriteString("User: ")
	sb.WriteString(r.Message)
	return sb.String()
}

// parseSystemMessages converts the polymorphic System field to []BedrockSystemMessage.
// System can be: string, []BedrockSystemMessage, or []map[string]interface{}.
func (r *BedrockInvokeRequest) parseSystemMessages() []BedrockSystemMessage {
	if r.System == nil {
		return nil
	}

	switch s := r.System.(type) {
	case string:
		if s == "" {
			return nil
		}
		return []BedrockSystemMessage{{Text: &s}}
	case []interface{}:
		var result []BedrockSystemMessage
		for _, item := range s {
			if m, ok := item.(map[string]interface{}); ok {
				// Re-marshal and unmarshal to capture all fields (text, guardContent, cachePoint)
				itemBytes, err := providerUtils.MarshalSorted(m)
				if err != nil {
					continue
				}
				var msg BedrockSystemMessage
				if err := sonic.Unmarshal(itemBytes, &msg); err != nil {
					continue
				}
				result = append(result, msg)

				// Anthropic-dialect blocks mark a breakpoint with a per-block "cache_control"
				// instead of Converse's positional cachePoint entry; translate it the same
				// way convertSystemMessages does for the Bifrost->Bedrock egress direction.
				if cacheControl, ok := m["cache_control"].(map[string]interface{}); ok {
					result = append(result, BedrockSystemMessage{CachePoint: newBedrockCachePoint(cacheControlTTL(cacheControl))})
				}
			}
		}
		return result
	}

	// Try direct type assertion for []BedrockSystemMessage (rare in JSON deserialization)
	if msgs, ok := r.System.([]BedrockSystemMessage); ok {
		return msgs
	}

	return nil
}

// cacheControlTTL extracts the optional "ttl" string from an Anthropic-dialect
// cache_control map, e.g. {"type": "ephemeral", "ttl": "1h"}.
func cacheControlTTL(cacheControl map[string]interface{}) *string {
	if ttl, ok := cacheControl["ttl"].(string); ok {
		return &ttl
	}
	return nil
}

// applyMessageContentCacheControl catches per-block "cache_control" markers that
// BedrockContentBlock's UnmarshalJSON normalizes structurally but doesn't translate, since
// Converse instead expects a positional cachePoint sibling entry — mirroring the same
// translation parseSystemMessages and convertAnthropicTools already apply for system
// messages and tools. Queries only the "cache_control" path per already-parsed block
// directly via gjson — no intermediate parse of the raw messages JSON into a map or tree.
func applyMessageContentCacheControl(msgs []BedrockMessage, raw json.RawMessage) []BedrockMessage {
	for i := range msgs {
		msgs[i].Content = injectContentBlockCachePoints(msgs[i].Content, raw, fmt.Sprintf("%d.content", i))
	}
	return msgs
}

// injectContentBlockCachePoints walks the already-parsed blocks by index and, for each one,
// queries "<basePath>.<index>.cache_control" directly against the raw JSON via gjson. A block
// carrying cache_control gets a trailing standalone CachePoint sibling appended after it.
// Recurses into tool_result blocks first, whose own nested content array can carry an
// independent cache_control breakpoint of its own.
func injectContentBlockCachePoints(blocks []BedrockContentBlock, raw json.RawMessage, basePath string) []BedrockContentBlock {
	result := make([]BedrockContentBlock, 0, len(blocks))
	for j, block := range blocks {
		blockPath := fmt.Sprintf("%s.%d", basePath, j)
		if block.ToolResult != nil {
			block.ToolResult.Content = injectContentBlockCachePoints(block.ToolResult.Content, raw, blockPath+".content")
		}
		result = append(result, block)
		if cc := gjson.GetBytes(raw, blockPath+".cache_control"); cc.Exists() {
			result = append(result, BedrockContentBlock{CachePoint: newBedrockCachePoint(cacheControlTTLFromJSON(cc))})
		}
	}
	return result
}

// cacheControlTTLFromJSON extracts the optional "ttl" string from a gjson-parsed cache_control
// object — the gjson equivalent of cacheControlTTL, which operates on the map[string]interface{}
// shape parseSystemMessages/convertAnthropicTools already have on hand.
func cacheControlTTLFromJSON(cacheControl gjson.Result) *string {
	ttl := cacheControl.Get("ttl")
	if !ttl.Exists() {
		return nil
	}
	s := ttl.String()
	return &s
}

// convertAnthropicTools converts Anthropic-format tools to Bedrock ToolConfig.
// BedrockContextKeyAnthropicInvokeIngress marks a request that arrived on the
// InvokeModel-shaped ingress (/bedrock/model/{id}/invoke and its stream sibling).
// The transport sets it; responsesUsesAnthropicInvokePath reads it to send
// Anthropic-family requests with thinking on to InvokeModel upstream, because
// Converse TokenUsage carries no thinking-token breakdown (#7649). Requests
// from every other ingress keep their Converse routing.
const BedrockContextKeyAnthropicInvokeIngress schemas.BifrostContextKey = "bedrock-anthropic-invoke-ingress"

// Anthropic tools are: [{"name": "...", "description": "...", "input_schema": {...}}]
func (r *BedrockInvokeRequest) convertAnthropicTools() *BedrockToolConfig {
	toolsSlice, ok := r.Tools.([]interface{})
	if !ok || len(toolsSlice) == 0 {
		return nil
	}

	// The legacy opt-in is the fine-grained-tool-streaming beta alone, which
	// applies to every custom tool; carry it as the per-tool flag.
	fineGrained := r.hasAnthropicBetaPrefix(anthropic.AnthropicEagerInputStreamingBetaHeaderPrefix)

	var bedrockTools []BedrockTool
	for _, toolIface := range toolsSlice {
		toolMap, ok := toolIface.(map[string]interface{})
		if !ok {
			continue
		}

		// tool_search_tool_* is a server tool, not an invocable function, and
		// Converse has no slot for it: "On Amazon Bedrock, server-side tool search
		// is available only through the InvokeModel API, not the Converse API."
		// (https://platform.claude.com/docs/en/agents-and-tools/tool-use/tool-search-tool)
		//
		// Carry it on an ingress-only marker rather than dropping it. The egress
		// predicate (responsesUsesAnthropicInvokePath) decides InvokeModel vs
		// Converse from the neutral request, and this conversion is what builds
		// that request — so dropping the tool here left the predicate blind and the
		// feature silently no-op on this ingress (#7155). Building an invocable,
		// schema-less "function" tool out of it would be wrong too.
		//
		// Gate on a recognized variant, not the bare prefix. schemas'
		// normalizeResponsesToolType makes the same distinction deliberately, so that an
		// unrecognized tool_search sibling "should reach unknown-tool handling instead of
		// silently becoming a variant-less tool_search". A marker built for an unknown
		// variant would resolve to no name, yet toolNeedsAnthropicInvokePath still matches
		// the canonical "tool_search" prefix — so it would select InvokeModel and be sent
		// to AWS as though Bifrost supported it. An unrecognized variant keeps the prior
		// skip instead: it is not forwarded, and it never routes.
		if typeStr, ok := toolMap["type"].(string); ok && strings.HasPrefix(typeStr, "tool_search_tool_") {
			if schemas.ToolSearchVariantName(typeStr) == "" {
				continue
			}
			marker := &BedrockAnthropicToolSearch{Type: typeStr}
			if name, ok := toolMap["name"].(string); ok {
				marker.Name = name
			}
			bedrockTools = append(bedrockTools, BedrockTool{AnthropicToolSearch: marker})
			continue
		}

		// Claude's client tools (computer, bash, text editor) carry no input_schema:
		// Bedrock adds the built-in schema itself, and only through InvokeModel. A
		// ToolSpec built from them reaches the model as a same-named custom tool with
		// no schema (#9522), so carry them on a marker the same way as tool search.
		// The marker keeps the whole tool, cache_control included.
		if clientTool := anthropicClientToolFromMap(toolMap); clientTool != nil {
			bedrockTools = append(bedrockTools, BedrockTool{AnthropicClientTool: clientTool})
			continue
		}

		spec := &BedrockToolSpec{}
		if name, ok := toolMap["name"].(string); ok {
			spec.Name = name
		}
		if desc, ok := toolMap["description"].(string); ok {
			spec.Description = &desc
		}
		if inputSchema, ok := toolMap["input_schema"]; ok {
			inputSchemaBytes, _ := providerUtils.MarshalSorted(inputSchema)
			spec.InputSchema = BedrockToolInputSchema{JSON: json.RawMessage(inputSchemaBytes)}
		}
		if strict, ok := toolMap["strict"].(bool); ok {
			spec.Strict = new(strict)
		}
		if deferLoading, ok := toolMap["defer_loading"].(bool); ok {
			spec.DeferLoading = new(deferLoading)
		}
		if eager, ok := toolMap["eager_input_streaming"].(bool); ok {
			spec.EagerInputStreaming = new(eager)
		} else if fineGrained {
			spec.EagerInputStreaming = new(true)
		}

		bedrockTools = append(bedrockTools, BedrockTool{ToolSpec: spec})

		// Anthropic attaches cache_control to the tool itself; Converse instead expects a
		// positional cachePoint element in toolConfig.tools. The downstream shared builder
		// (BedrockConverseRequest.ToBifrostResponsesRequest) already knows how to read this —
		// see responses.go's tool.CachePoint handling — including the Nova-family exclusion,
		// so no extra gating is needed here.
		//
		// A deferred tool is the exception: "A tool with defer_loading: true can't
		// also carry cache_control: the API returns a 400." Honour the combination
		// the client sent rather than manufacturing a breakpoint that guarantees one.
		if cacheControl, ok := toolMap["cache_control"].(map[string]interface{}); ok &&
			(spec.DeferLoading == nil || !*spec.DeferLoading) {
			bedrockTools = append(bedrockTools, BedrockTool{CachePoint: newBedrockCachePoint(cacheControlTTL(cacheControl))})
		}
	}

	if len(bedrockTools) == 0 {
		return nil
	}

	toolConfig := &BedrockToolConfig{
		Tools: bedrockTools,
	}

	// Convert tool_choice
	if r.ToolChoice != nil {
		toolConfig.ToolChoice = convertAnthropicToolChoice(r.ToolChoice)
	}

	return toolConfig
}

// anthropicClientToolFromMap decodes an inbound tool whose type is one of the
// Claude client-tool versions the Anthropic converters map to a typed neutral
// tool. Any other type, or a tool that does not decode, returns nil and keeps
// the custom-tool conversion.
func anthropicClientToolFromMap(toolMap map[string]interface{}) *anthropic.AnthropicTool {
	typeStr, _ := toolMap["type"].(string)
	switch anthropic.AnthropicToolType(typeStr) {
	case anthropic.AnthropicToolTypeComputer20250124, anthropic.AnthropicToolTypeComputer20251124,
		anthropic.AnthropicToolTypeComputerToolset20260801, anthropic.AnthropicToolTypeBash20250124,
		anthropic.AnthropicToolTypeTextEditor20250124, anthropic.AnthropicToolTypeTextEditor20250429,
		anthropic.AnthropicToolTypeTextEditor20250728:
	default:
		return nil
	}
	data, err := providerUtils.MarshalSorted(toolMap)
	if err != nil {
		return nil
	}
	var tool anthropic.AnthropicTool
	if err := sonic.Unmarshal(data, &tool); err != nil {
		return nil
	}
	return &tool
}

// hasAnthropicBetaPrefix reports whether the body's anthropic_beta (a string
// or an array of strings) lists a beta starting with prefix.
func (r *BedrockInvokeRequest) hasAnthropicBetaPrefix(prefix string) bool {
	var betas []string
	switch v := r.AnthropicBeta.(type) {
	case string:
		betas = strings.Split(v, ",")
	case []string:
		betas = v
	case []interface{}:
		for _, item := range v {
			if s, ok := item.(string); ok {
				betas = append(betas, s)
			}
		}
	}
	for _, beta := range betas {
		if strings.HasPrefix(strings.TrimSpace(beta), prefix) {
			return true
		}
	}
	return false
}

// convertAnthropicToolChoice converts Anthropic-format tool_choice to Bedrock ToolChoice.
// Anthropic format: {"type": "auto"} | {"type": "any"} | {"type": "tool", "name": "..."}
func convertAnthropicToolChoice(choice interface{}) *BedrockToolChoice {
	choiceMap, ok := choice.(map[string]interface{})
	if !ok {
		return nil
	}

	typeStr, ok := choiceMap["type"].(string)
	if !ok {
		return nil
	}

	switch typeStr {
	case "auto":
		return &BedrockToolChoice{Auto: &BedrockToolChoiceAuto{}}
	case "any":
		return &BedrockToolChoice{Any: &BedrockToolChoiceAny{}}
	case "tool":
		if name, ok := choiceMap["name"].(string); ok {
			return &BedrockToolChoice{Tool: &BedrockToolChoiceTool{Name: name}}
		}
	}

	return nil
}

// ToBedrockInvokeMessagesResponse converts a BifrostResponsesResponse to the model-family-specific
// InvokeModel response format. Switches on model family to produce the correct JSON structure.
func ToBedrockInvokeMessagesResponse(ctx *schemas.BifrostContext, resp *schemas.BifrostResponsesResponse) (interface{}, error) {
	if resp == nil {
		return nil, fmt.Errorf("bifrost response is nil")
	}

	model := ""
	if resp.Model != "" {
		model = resp.Model
	} else {
		extraFields := resp.ExtraFields
		if extraFields.ResolvedModelUsed != "" {
			model = extraFields.ResolvedModelUsed
		} else if extraFields.OriginalModelRequested != "" {
			model = extraFields.OriginalModelRequested
		}
	}

	// Nova models: delegate to existing ToBedrockConverseResponse (Nova InvokeModel matches Converse format)
	if schemas.IsNovaModel(model) {
		return ToBedrockConverseResponse(resp)
	}

	// AI21 models
	if strings.Contains(model, "ai21") {
		return toBedrockInvokeAI21Response(resp), nil
	}

	// Default: Anthropic Messages API format (most common InvokeModel + messages use case)
	return toBedrockInvokeAnthropicResponse(resp, model), nil
}

// bedrockInvokeGuardrailFields renders the guardrail outcome the way InvokeModel reports
// it: amazon-bedrock-guardrailAction ("INTERVENED" or "NONE") whenever a guardrail
// assessed the request, and amazon-bedrock-trace when the caller enabled the trace. The
// Converse upstream carries the same assessment in trace.guardrail, which the provider
// stores under ProviderExtraFields["trace"]; without it only an intervention is
// reportable, from the stop reason.
func bedrockInvokeGuardrailFields(resp *schemas.BifrostResponsesResponse) (string, json.RawMessage) {
	if resp == nil {
		return "", nil
	}
	// A native InvokeModel upstream already reported its outcome in AWS's own shape.
	nativeAction, _ := resp.ProviderExtraFields[anthropic.BedrockInvokeGuardrailActionKey].(string)
	nativeTrace, _ := resp.ProviderExtraFields[anthropic.BedrockInvokeGuardrailTraceKey].(json.RawMessage)
	if nativeAction != "" || len(nativeTrace) > 0 {
		return nativeAction, nativeTrace
	}

	var trace *BedrockConverseTrace
	if resp.ProviderExtraFields != nil {
		trace = extractBedrockTrace(resp.ProviderExtraFields["trace"])
	}
	var rawTrace json.RawMessage
	if trace != nil {
		if raw, err := providerUtils.MarshalSorted(trace); err == nil {
			rawTrace = raw
		}
	}
	intervened := invokeGuardrailIntervened(resp)
	switch {
	case intervened:
		return "INTERVENED", rawTrace
	case trace != nil && trace.Guardrail != nil:
		return "NONE", rawTrace
	}
	return "", rawTrace
}

func ToBedrockInvokeImagesResponse(ctx *schemas.BifrostContext, resp *schemas.BifrostImageGenerationResponse) (interface{}, error) {
	if resp == nil {
		return nil, fmt.Errorf("bifrost response is nil")
	}

	// If the provider stored the raw Bedrock response, return it verbatim (preserves seeds, finish_reasons, etc.)
	if resp.ExtraFields.RawResponse != nil {
		return resp.ExtraFields.RawResponse, nil
	}

	model := resp.Model
	if model == "" {
		if resp.ExtraFields.ResolvedModelUsed != "" {
			model = resp.ExtraFields.ResolvedModelUsed
		} else if resp.ExtraFields.OriginalModelRequested != "" {
			model = resp.ExtraFields.OriginalModelRequested
		}
	}

	// Stability AI models use the same BedrockImageGenerationResponse format as Titan/Nova Canvas
	if isStabilityAIModel(model) {
		return ToStabilityAIImageGenerationResponse(resp)
	}

	// Default: Titan Image Generator v1/v2, Nova Canvas — reconstruct from Bifrost data
	result := &BedrockImageGenerationResponse{}
	for _, d := range resp.Data {
		result.Images = append(result.Images, d.B64JSON)
	}
	return result, nil
}

// ToBedrockEmbeddingInvokeResponse converts a BifrostEmbeddingResponse back to the native
// Bedrock invoke API response format, rebuilt entirely from the canonical response so the
// same request produces the same envelope whether it was served live or from a cache.
// Single-embedding (Titan) responses use: {"embedding": [...], "inputTextTokenCount": N}
// Multi-embedding (Cohere) responses use:  {"embeddings": [[...],[...]], "response_type": "embeddings_floats"}
// Entries carrying an EncodingFormat produce the typed envelopes instead: embeddingsByType
// for Titan, and {"embeddings": {"<type>": ...}, "response_type": "embeddings_by_type"} for Cohere.
func ToBedrockEmbeddingInvokeResponse(ctx *schemas.BifrostContext, resp *schemas.BifrostEmbeddingResponse) (interface{}, error) {
	if resp == nil {
		return nil, fmt.Errorf("bifrost embedding response is nil")
	}

	tokenCount := 0
	if resp.Usage != nil {
		tokenCount = resp.Usage.PromptTokens
	}

	if len(resp.Data) == 0 {
		return &BedrockInvokeEmbeddingResp{InputTextTokenCount: tokenCount}, nil
	}

	// Use the resolved family to distinguish Cohere from Titan — not batch size.
	// A single-input Cohere request must still return the Cohere envelope format.
	model := resp.Model
	if model == "" {
		if resp.ExtraFields.ResolvedModelUsed != "" {
			model = resp.ExtraFields.ResolvedModelUsed
		} else if resp.ExtraFields.OriginalModelRequested != "" {
			model = resp.ExtraFields.OriginalModelRequested
		}
	}

	// Nova labels every vector with the modality it came from, and its separate video
	// mode returns two for one input, so neither of the other envelopes fits.
	if schemas.IsNovaModelFamily(ctx, model) {
		return toBedrockNovaEmbeddingInvokeResponse(resp), nil
	}

	// The Titan envelope holds a single input's vectors. A response covering several
	// inputs — reachable when the invoke route fronts a non-Titan provider — only fits
	// the multi-embedding envelope; forcing it into Titan's drops all but one vector.
	if schemas.IsCohereModelFamily(ctx, model) || bedrockDistinctEmbeddingInputs(resp.Data) > 1 {
		return toBedrockCohereEmbeddingInvokeResponse(resp), nil
	}
	return toBedrockTitanEmbeddingInvokeResponse(resp, tokenCount), nil
}

// toBedrockNovaEmbeddingInvokeResponse rebuilds the Nova invoke envelope. Nova reports
// its token count in a response header rather than the body, so nothing carries it here.
func toBedrockNovaEmbeddingInvokeResponse(resp *schemas.BifrostEmbeddingResponse) *BedrockNovaEmbeddingResponse {
	out := &BedrockNovaEmbeddingResponse{Embeddings: make([]BedrockNovaEmbedding, 0, len(resp.Data))}
	for _, d := range resp.Data {
		out.Embeddings = append(out.Embeddings, BedrockNovaEmbedding{
			Embedding:     d.Embedding.EmbeddingArray,
			EmbeddingType: novaEmbeddingTypes[d.Modality],
		})
	}
	return out
}

// bedrockDistinctEmbeddingInputs counts the inputs a response covers. Titan's typed
// responses carry several entries for one input (float plus binary), so the index — not
// the entry count — decides whether the Titan envelope fits.
func bedrockDistinctEmbeddingInputs(data []schemas.EmbeddingData) int {
	seen := make(map[int]struct{}, len(data))
	for _, d := range data {
		seen[d.Index] = struct{}{}
	}
	return len(seen)
}

// toBedrockTitanEmbeddingInvokeResponse rebuilds the Titan invoke envelope from the
// canonical data. Entries carry the encoding they arrived as, so embeddingsByType is
// reconstructed without holding on to the provider payload. AWS returns the top-level
// float vector alongside embeddingsByType whenever float was among the requested
// representations, and omits it for a binary-only request.
func toBedrockTitanEmbeddingInvokeResponse(resp *schemas.BifrostEmbeddingResponse, tokenCount int) *BedrockInvokeEmbeddingResp {
	out := &BedrockInvokeEmbeddingResp{InputTextTokenCount: tokenCount}

	for _, d := range resp.Data {
		switch d.EncodingFormat {
		case schemas.EmbeddingEncodingFloat:
			if out.EmbeddingsByType == nil {
				out.EmbeddingsByType = &BedrockTitanEmbeddingsByType{}
			}
			out.EmbeddingsByType.Float = d.Embedding.EmbeddingArray
			out.Embedding = d.Embedding.EmbeddingArray
		case schemas.EmbeddingEncodingBinary:
			if out.EmbeddingsByType == nil {
				out.EmbeddingsByType = &BedrockTitanEmbeddingsByType{}
			}
			out.EmbeddingsByType.Binary = d.Embedding.EmbeddingInt8Array
		}
	}

	// Unlabelled data means the provider sent only the legacy top-level vector
	// (Titan G1, and V2 responses that predate embeddingsByType).
	if out.EmbeddingsByType == nil {
		out.Embedding = resp.Data[0].Embedding.EmbeddingArray
	}
	return out
}

// toBedrockCohereEmbeddingInvokeResponse rebuilds the Cohere invoke envelope, picking
// the typed shape when the entries carry encoding labels and the plain float shape
// otherwise — matching the two response_type values Bedrock returns.
func toBedrockCohereEmbeddingInvokeResponse(resp *schemas.BifrostEmbeddingResponse) interface{} {
	var typed BedrockCohereEmbeddingsByType
	isTyped := false
	floats := make([][]float32, 0, len(resp.Data))

	for _, d := range resp.Data {
		switch d.EncodingFormat {
		case schemas.EmbeddingEncodingFloat:
			isTyped = true
			typed.Float = append(typed.Float, bedrockFloat32Vector(d.Embedding.EmbeddingArray))
		case schemas.EmbeddingEncodingBase64:
			isTyped = true
			if d.Embedding.EmbeddingStr != nil {
				typed.Base64 = append(typed.Base64, *d.Embedding.EmbeddingStr)
			}
		case schemas.EmbeddingEncodingInt8:
			isTyped = true
			typed.Int8 = append(typed.Int8, d.Embedding.EmbeddingInt8Array)
		case schemas.EmbeddingEncodingBinary:
			isTyped = true
			typed.Binary = append(typed.Binary, d.Embedding.EmbeddingInt8Array)
		case schemas.EmbeddingEncodingUint8:
			isTyped = true
			typed.Uint8 = append(typed.Uint8, d.Embedding.EmbeddingInt32Array)
		case schemas.EmbeddingEncodingUbinary:
			isTyped = true
			typed.Ubinary = append(typed.Ubinary, d.Embedding.EmbeddingInt32Array)
		default:
			floats = append(floats, bedrockFloat32Vector(d.Embedding.EmbeddingArray))
		}
	}

	if isTyped {
		return &BedrockInvokeCohereTypedEmbeddingResp{
			Embeddings:   typed,
			ResponseType: "embeddings_by_type",
		}
	}
	return &BedrockInvokeCohereEmbeddingResp{
		Embeddings:   floats,
		ResponseType: "embeddings_floats",
	}
}

// bedrockFloat32Vector narrows a canonical float64 vector to the float32 precision the
// Bedrock invoke wire format uses. An absent vector yields an empty slice, which
// omitempty drops from the Titan envelope.
func bedrockFloat32Vector(values []float64) []float32 {
	out := make([]float32, len(values))
	for i, v := range values {
		out[i] = float32(v)
	}
	return out
}

// toBedrockInvokeAnthropicResponse converts BifrostResponsesResponse to Anthropic Messages API format.
// invokeRedactedThinkingData returns the redacted_thinking data of a reasoning item that
// carries encrypted content: the payload of a labelled Claude redacted token, or an
// unlabelled token as it is. A labelled signature is not redacted thinking, and a
// redactedContent model's token (OpenAI, xAI) is not Anthropic data and could not replay
// through this route, so neither gets a block, as before.
func invokeRedactedThinkingData(item *schemas.ResponsesMessage, model string) (string, bool) {
	if item == nil || item.Type == nil || *item.Type != schemas.ResponsesMessageTypeReasoning ||
		item.ResponsesReasoning == nil || item.ResponsesReasoning.EncryptedContent == nil ||
		*item.ResponsesReasoning.EncryptedContent == "" {
		return "", false
	}
	encrypted := *item.ResponsesReasoning.EncryptedContent
	if kind, payload, ok := schemas.ClaudeReasoningToken(encrypted); ok {
		return payload, kind == schemas.ReasoningTokenKindRedacted
	}
	if converseReasoningShape(model) == schemas.BedrockReasoningShapeRedacted {
		return "", false
	}
	return encrypted, true
}

func toBedrockInvokeAnthropicResponse(resp *schemas.BifrostResponsesResponse, model string) *BedrockInvokeMessagesResponse {
	result := &BedrockInvokeMessagesResponse{
		Type: "message",
		Role: "assistant",
	}

	if resp.ID != nil {
		result.ID = *resp.ID
	} else {
		result.ID = "msg_" + uuid.New().String()
	}

	if resp.Model != "" {
		result.Model = resp.Model
	} else {
		result.Model = model
	}
	result.GuardrailAction, result.Trace = bedrockInvokeGuardrailFields(resp)
	// InvokeModel reports Claude Code's auto-mode verdicts top-level; without them the
	// client marks the session ineligible and bills its own classifier call.
	if len(resp.SafeguardResults) > 0 {
		result.SafeguardResults = resp.SafeguardResults
	}

	// Convert output items to Anthropic content blocks
	for _, item := range resp.Output {
		// Text content from message items
		if item.Type != nil && *item.Type == schemas.ResponsesMessageTypeMessage && item.Content != nil {
			for _, contentPart := range item.Content.ContentBlocks {
				if contentPart.Text != nil {
					result.Content = append(result.Content, BedrockInvokeMessagesContentBlock{
						Type: "text",
						Text: *contentPart.Text,
					})
				}
			}
		}
		// Server-side tool search replays as the server_tool_use + tool_search_tool_result
		// pair Anthropic sent, never as a client tool_use. The caller must not return a
		// tool_result for a srvtoolu_ id — "Never return a tool_result for its
		// srvtoolu_... ID" — and must echo both blocks back unchanged on the next turn.
		// (https://platform.claude.com/docs/en/agents-and-tools/tool-use/tool-search-tool)
		//
		// This runs before the generic ResponsesToolMessage branch below, which would
		// otherwise emit the search as an invocable tool_use.
		if item.Type != nil && *item.Type == schemas.ResponsesMessageTypeToolSearchCall &&
			item.ResponsesToolMessage != nil {
			ts := item.ResponsesToolMessage
			// Preserve the query the model searched with. Anthropic requires this block
			// to be echoed back unchanged on the next turn, so rebuilding input as {}
			// would silently rewrite it. Same parse as the generic tool branch below;
			// {} remains the fallback when no arguments were captured.
			var searchInput interface{} = map[string]interface{}{}
			if ts.Arguments != nil && *ts.Arguments != "" {
				var parsed interface{}
				if err := sonic.UnmarshalString(*ts.Arguments, &parsed); err == nil {
					searchInput = parsed
				} else {
					searchInput = *ts.Arguments
				}
			}
			use := BedrockInvokeMessagesContentBlock{Type: "server_tool_use", Input: searchInput}
			if ts.CallID != nil {
				use.ID = *ts.CallID
			}
			if ts.Name != nil {
				use.Name = *ts.Name
			}
			result.Content = append(result.Content, use)

			refs := []BedrockInvokeToolReference{}
			if ts.ResponsesToolSearchCall != nil {
				for _, name := range ts.ResponsesToolSearchCall.ToolReferences {
					refs = append(refs, BedrockInvokeToolReference{Type: "tool_reference", ToolName: name})
				}
			}
			res := BedrockInvokeMessagesContentBlock{
				Type: "tool_search_tool_result",
				Content: &BedrockInvokeToolSearchResult{
					Type:           "tool_search_tool_search_result",
					ToolReferences: refs,
				},
			}
			if ts.CallID != nil {
				res.ToolUseID = *ts.CallID
			}
			result.Content = append(result.Content, res)
			continue
		}
		// The Anthropic decoder turns a computer tool_use into a computer_call, which
		// carries its input as a typed action rather than Name/Arguments (#9522).
		if item.Type != nil && *item.Type == schemas.ResponsesMessageTypeComputerCall {
			result.Content = append(result.Content, invokeComputerToolUseBlocks(&item)...)
			continue
		}
		// Tool use content
		if item.ResponsesToolMessage != nil {
			var input interface{}
			if item.ResponsesToolMessage.Arguments != nil {
				// Try to parse arguments as JSON
				var parsed interface{}
				if err := sonic.UnmarshalString(*item.ResponsesToolMessage.Arguments, &parsed); err == nil {
					input = parsed
				} else {
					input = *item.ResponsesToolMessage.Arguments
				}
			}
			block := BedrockInvokeMessagesContentBlock{
				Type:  "tool_use",
				Input: input,
			}
			if item.ResponsesToolMessage.Name != nil {
				block.Name = *item.ResponsesToolMessage.Name
			}
			if item.ResponsesToolMessage.CallID != nil {
				block.ID = *item.ResponsesToolMessage.CallID
			}
			result.Content = append(result.Content, block)
		}
		// Reasoning content
		if item.ResponsesReasoning != nil {
			// A Claude item's label signs its thinking text when no content block carries a
			// signature of its own: the item every Claude host returns (ClaudeThinkingItem).
			if signature, ok := claudeItemSignature(&item); ok {
				result.Content = append(result.Content, BedrockInvokeMessagesContentBlock{Type: "thinking", Thinking: claudeItemThinkingText(&item), Signature: signature})
				continue
			}
			// Bedrock-origin reasoning lives in Content.ContentBlocks (see
			// convertSingleBedrockMessageToBifrostMessages); the streaming path instead
			// closes its reasoning items with a Summary. Fall back
			// to Summary whenever ContentBlocks yields no usable reasoning block, not
			// merely when ContentBlocks is empty — a non-empty ContentBlocks containing
			// no reasoning-type block would otherwise silently lose the Summary data.
			emittedFromContentBlocks := false
			if item.Content != nil {
				for _, block := range item.Content.ContentBlocks {
					// Only require Text != nil (matching convertBifrostReasoningToBedrockReasoning,
					// the sibling egress function) — not non-empty. Bedrock can return a
					// reasoning block with empty text but a real signature; requiring
					// non-empty text here would drop the whole block, losing the
					// signature a client needs to replay history on the next turn.
					if block.Type == schemas.ResponsesOutputMessageContentTypeReasoning && block.Text != nil {
						blk := BedrockInvokeMessagesContentBlock{
							Type:     "thinking",
							Thinking: *block.Text,
						}
						if sig := reasoningSignatureForBedrock(block.Signature); sig != nil {
							blk.Signature = *sig
						}
						result.Content = append(result.Content, blk)
						emittedFromContentBlocks = true
					}
				}
			}
			if !emittedFromContentBlocks {
				// The signature signs the first summary entry only, matching the sibling
				// Converse converter. An unsigned thinking block is rejected on replay, so
				// it has to travel with the text rather than being left behind here.
				signature := reasoningSignatureForBedrock(item.ResponsesReasoning.EncryptedContent)
				signatureLabelled := false
				if signature != nil {
					if kind, payload, ok := schemas.ClaudeReasoningToken(*signature); ok {
						// A labelled token says what it is: redacted thinking goes out below as
						// its own block, and a signature signs the thinking.
						signature = nil
						if kind == schemas.ReasoningTokenKindSignature {
							signature = new(payload)
							signatureLabelled = true
						}
					}
				}
				emittedSummary := false
				for _, summary := range item.ResponsesReasoning.Summary {
					if summary.Text != "" {
						blk := BedrockInvokeMessagesContentBlock{
							Type:     "thinking",
							Thinking: summary.Text,
						}
						if signature != nil {
							blk.Signature = *signature
							signature = nil
						}
						result.Content = append(result.Content, blk)
						emittedSummary = true
					}
				}
				if signatureLabelled && signature != nil {
					// A signature that signed no text is thinking under display "omitted".
					result.Content = append(result.Content, BedrockInvokeMessagesContentBlock{Type: "thinking", Signature: *signature})
				}
				// Encrypted content alone is a redacted_thinking block, which the client
				// must send back unchanged on the next turn.
				if data, ok := invokeRedactedThinkingData(&item, model); ok && !emittedSummary {
					result.Content = append(result.Content, BedrockInvokeMessagesContentBlock{
						Type: "redacted_thinking",
						Data: data,
					})
				}
			}
		}
	}

	hasToolUse := false
	for _, block := range result.Content {
		if block.Type == "tool_use" {
			hasToolUse = true
			break
		}
	}
	stopReason := anthropicInvokeTerminalStopReason(resp, hasToolUse)
	if stopReason == string(anthropic.AnthropicStopReasonEndTurn) && resp.StopSequence != nil && !invokeGuardrailIntervened(resp) {
		stopReason = string(anthropic.AnthropicStopReasonStopSequence)
		result.StopSequence = resp.StopSequence
	}
	result.StopReason = stopReason
	result.StopDetails = resp.StopDetails

	// Usage
	if resp.Usage != nil {
		usage := buildBedrockTokenUsage(resp.Usage)
		result.Usage = &BedrockInvokeMessagesUsage{
			InputTokens:              usage.InputTokens,
			OutputTokens:             usage.OutputTokens,
			CacheReadInputTokens:     usage.CacheReadInputTokens,
			CacheCreationInputTokens: usage.CacheWriteInputTokens,
			CacheCreation:            invokeCacheCreation(resp.Usage),
		}
		// Thinking tokens are already inside OutputTokens on both sides, so only the
		// breakdown is added; OutputTokens is left untouched (#7649).
		if thinking, ok := invokeThinkingTokens(resp.Usage); ok {
			result.Usage.OutputTokensDetails = &BedrockInvokeMessagesOutputTokensDetails{ThinkingTokens: thinking}
		}
	}

	return result
}

// invokeCacheCreation preserves the provider's cache-write TTL breakdown. A missing
// breakdown stays absent: the flat write count alone does not identify its TTL.
func invokeCacheCreation(usage *schemas.ResponsesResponseUsage) *BedrockInvokeMessagesCacheCreation {
	if usage == nil || usage.InputTokensDetails == nil || usage.InputTokensDetails.CachedWriteTokenDetails == nil {
		return nil
	}
	details := usage.InputTokensDetails.CachedWriteTokenDetails
	return &BedrockInvokeMessagesCacheCreation{
		Ephemeral5mInputTokens: details.CachedWriteTokens5m,
		Ephemeral1hInputTokens: details.CachedWriteTokens1h,
	}
}

// invokeThinkingTokens returns the extended-thinking token count Bifrost holds for a
// response and whether a thinking breakdown is present at all. The Bedrock InvokeModel
// upstream path fills OutputTokensDetails through the shared anthropic handlers,
// including Anthropic's explicit thinking_tokens: 0 when adaptive thinking chose not to
// think - that zero must reach the client (#7649). Converse never reports the figure,
// so Converse-backed responses carry no details and the Anthropic-shaped egress omits
// output_tokens_details exactly as Anthropic does for non-thinking responses. Details
// that only carry web-search counts are not a thinking breakdown either.
func invokeThinkingTokens(usage *schemas.ResponsesResponseUsage) (int, bool) {
	if usage == nil || usage.OutputTokensDetails == nil {
		return 0, false
	}
	details := usage.OutputTokensDetails
	if details.ReasoningTokens == 0 && details.NumSearchQueries != nil {
		return 0, false
	}
	return details.ReasoningTokens, true
}

// invokeComputerToolUseBlocks rebuilds the computer tool_use blocks, name and
// input included, from a computer_call output item.
func invokeComputerToolUseBlocks(item *schemas.ResponsesMessage) []BedrockInvokeMessagesContentBlock {
	toolUses := anthropic.ConvertBifrostComputerCallToAnthropicToolUse(item)
	blocks := make([]BedrockInvokeMessagesContentBlock, 0, len(toolUses))
	for _, toolUse := range toolUses {
		block := BedrockInvokeMessagesContentBlock{Type: "tool_use", Input: map[string]interface{}{}}
		if toolUse.ID != nil {
			block.ID = *toolUse.ID
		}
		if toolUse.Name != nil {
			block.Name = *toolUse.Name
		}
		if len(toolUse.Input) > 0 {
			block.Input = toolUse.Input
		}
		blocks = append(blocks, block)
	}
	return blocks
}

// toBedrockInvokeAI21Response converts BifrostResponsesResponse to AI21 Jamba format.
func toBedrockInvokeAI21Response(resp *schemas.BifrostResponsesResponse) *BedrockInvokeAI21Response {
	result := &BedrockInvokeAI21Response{}

	if resp.ID != nil {
		result.ID = *resp.ID
	} else {
		result.ID = uuid.New().String()
	}

	// Build a single choice from the output
	var contentParts []string
	for _, item := range resp.Output {
		if item.Type != nil && *item.Type == schemas.ResponsesMessageTypeMessage && item.Content != nil {
			for _, contentPart := range item.Content.ContentBlocks {
				if contentPart.Text != nil {
					contentParts = append(contentParts, *contentPart.Text)
				}
			}
		}
	}

	finishReason := "stop"
	if resp.IncompleteDetails != nil {
		finishReason = resp.IncompleteDetails.Reason
	}

	result.Choices = []BedrockInvokeAI21Choice{
		{
			Index: 0,
			Message: BedrockInvokeAI21Message{
				Role:    "assistant",
				Content: strings.Join(contentParts, ""),
			},
			FinishReason: finishReason,
		},
	}

	if resp.Usage != nil {
		result.Usage = &BedrockInvokeAI21Usage{
			PromptTokens:     resp.Usage.InputTokens,
			CompletionTokens: resp.Usage.OutputTokens,
			TotalTokens:      resp.Usage.TotalTokens,
		}
	}

	return result
}

// ToBedrockInvokeMessagesStreamResponse converts a Bifrost Responses stream event to
// a BedrockStreamEvent with InvokeModelRawChunk for the invoke-with-response-stream endpoint.
func ToBedrockInvokeMessagesStreamResponse(ctx *schemas.BifrostContext, resp *schemas.BifrostResponsesStreamResponse) (string, interface{}, error) {
	if resp == nil {
		return "", nil, fmt.Errorf("bifrost stream response is nil")
	}

	// Get model from the stream chunk's ExtraFields first (set on every chunk by the
	// streaming handler), then fall back to resp.Response fields (only present on the
	// final Completed event). Without checking resp.ExtraFields, early chunks would
	// have model="" and Nova streams would be mis-routed through the Anthropic path.
	model := ""
	if resp.Response != nil {
		if resp.Response.Model != "" {
			model = resp.Response.Model
		} else {
			extraFields := resp.Response.ExtraFields
			if extraFields.ResolvedModelUsed != "" {
				model = extraFields.ResolvedModelUsed
			} else if extraFields.OriginalModelRequested != "" {
				model = extraFields.OriginalModelRequested
			}
		}
	}

	// Nova models: delegate to existing converse stream response (same format)
	if schemas.IsNovaModel(model) {
		bedrockEvent, err := ToBedrockConverseStreamResponse(resp)
		if err != nil {
			return "", nil, err
		}
		if bedrockEvent == nil {
			return "", nil, nil
		}
		return "", bedrockEvent, nil
	}

	// For Anthropic models (and default): serialize as Anthropic Messages API SSE events,
	// then wrap in InvokeModelRawChunks. Some Bifrost events map to multiple Anthropic events
	// (e.g., Completed → message_delta + message_stop).
	rawChunks, err := toAnthropicInvokeStreamBytes(ctx, resp)
	if err != nil {
		return "", nil, err
	}
	if len(rawChunks) == 0 {
		return "", nil, nil
	}

	bedrockEvent := &BedrockStreamEvent{
		InvokeModelRawChunks: rawChunks,
	}
	if resp.Type == schemas.ResponsesStreamResponseTypeCompleted || resp.Type == schemas.ResponsesStreamResponseTypeIncomplete {
		bedrockEvent.InvokeModelGuardrailAction, bedrockEvent.InvokeModelTrace = bedrockInvokeGuardrailFields(resp.Response)
	}

	return "", bedrockEvent, nil
}

type bedrockInvokeStreamStateKeyType struct{}

var bedrockInvokeStreamStateKey = bedrockInvokeStreamStateKeyType{}

// bedrockInvokeStreamState remembers the content-block index each output item opened its
// content_block_start at, so the matching content_block_stop closes that same block.
//
// The neutral stream collapses Anthropic's server_tool_use + tool_search_tool_result pair
// into a single tool_search_call item: output_item.added carries the server_tool_use
// index, while output_item.done is emitted on the result block's stop and carries the
// index after it. Copying each event's ContentIndex straight through therefore opens
// block N and closes block N+1, leaving N open for the rest of the stream. The Anthropic
// egress keeps the same bookkeeping for the same reason (blockIndexFor / allocBlockIndex
// in providers/anthropic/responses.go). It also records whether a client tool_use block
// was streamed, so the terminal message_delta can report tool_use like the non-streaming
// converter does.
//
// Only the pointer lives on the context: the map is bounded by the number of content
// blocks in the stream rather than by its content, and it is released with the request.
type bedrockInvokeStreamState struct {
	mu           sync.Mutex
	openedBlocks map[string]int // item key -> content index its content_block_start used
	sawToolUse   bool           // a client tool_use block was streamed
	redacted     []int          // content indexes opened as redacted_thinking and still open
	pending      []int          // content indexes whose untagged encrypted content waits for the item to close
}

func getOrCreateBedrockInvokeStreamState(ctx *schemas.BifrostContext) *bedrockInvokeStreamState {
	if ctx == nil {
		return nil
	}
	if state, ok := ctx.Value(bedrockInvokeStreamStateKey).(*bedrockInvokeStreamState); ok && state != nil {
		return state
	}
	state := &bedrockInvokeStreamState{openedBlocks: make(map[string]int)}
	ctx.SetValue(bedrockInvokeStreamStateKey, state)
	return state
}

// lookupBedrockInvokeStreamState returns the stream state without creating one, so a
// stream that never opened a tracked block allocates nothing.
func lookupBedrockInvokeStreamState(ctx *schemas.BifrostContext) *bedrockInvokeStreamState {
	if ctx == nil {
		return nil
	}
	state, _ := ctx.Value(bedrockInvokeStreamStateKey).(*bedrockInvokeStreamState)
	return state
}

func (s *bedrockInvokeStreamState) markToolUse() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sawToolUse = true
}

func (s *bedrockInvokeStreamState) hasToolUse() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sawToolUse
}

func (s *bedrockInvokeStreamState) rememberBlockIndex(key string, index int) {
	if s == nil || key == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.openedBlocks[key] = index
}

// markRedacted records a content index opened as redacted_thinking.
func (s *bedrockInvokeStreamState) markRedacted(index int) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !slices.Contains(s.redacted, index) {
		s.redacted = append(s.redacted, index)
	}
}

// markPendingRedacted records an index whose untagged encrypted content is not yet known
// to be redacted data.
func (s *bedrockInvokeStreamState) markPendingRedacted(index int) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !slices.Contains(s.pending, index) {
		s.pending = append(s.pending, index)
	}
}

// takePendingRedacted reports whether index was pending and forgets it.
func (s *bedrockInvokeStreamState) takePendingRedacted(index int) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	at := slices.Index(s.pending, index)
	if at < 0 {
		return false
	}
	s.pending = slices.Delete(s.pending, at, at+1)
	return true
}

// closeRedacted forgets that index was opened as redacted_thinking. Its block is closing,
// so the state holds only blocks still open.
func (s *bedrockInvokeStreamState) closeRedacted(index int) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if at := slices.Index(s.redacted, index); at >= 0 {
		s.redacted = slices.Delete(s.redacted, at, at+1)
	}
}

func (s *bedrockInvokeStreamState) openedAsRedacted(index int) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Contains(s.redacted, index)
}

// invokeThinkingBlockStart is the content_block_start of a thinking block at idx, or nil
// when the item already opened idx as redacted_thinking: a Converse-served item follows
// its redacted block with a part too, and opening the index twice would leave the client
// a block it never closes.
func invokeThinkingBlockStart(ctx *schemas.BifrostContext, idx int) map[string]interface{} {
	state := lookupBedrockInvokeStreamState(ctx)
	if state.openedAsRedacted(idx) {
		return nil
	}
	state.takePendingRedacted(idx) // a signature Converse served: the block is thinking, as before
	return map[string]interface{}{
		"type":  "content_block_start",
		"index": idx,
		"content_block": map[string]interface{}{
			"type":     "thinking",
			"thinking": "",
		},
	}
}

// invokeStreamModel is the model a stream chunk belongs to; core sets it on every chunk.
func invokeStreamModel(resp *schemas.BifrostResponsesStreamResponse) string {
	if resp.ExtraFields.ResolvedModelUsed != "" {
		return resp.ExtraFields.ResolvedModelUsed
	}
	return resp.ExtraFields.OriginalModelRequested
}

// takeBlockIndex returns the index the item opened at and forgets it, so an id reused
// after its block closed cannot close that block a second time.
func (s *bedrockInvokeStreamState) takeBlockIndex(key string) (int, bool) {
	if s == nil || key == "" {
		return 0, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	index, ok := s.openedBlocks[key]
	if ok {
		delete(s.openedBlocks, key)
	}
	return index, ok
}

// bedrockInvokeStreamItemKey identifies a stream item across its added/done pair. The
// srvtoolu_ id is carried by both events for a tool search; OutputIndex is the fallback
// for items that carry no id.
func bedrockInvokeStreamItemKey(resp *schemas.BifrostResponsesStreamResponse) string {
	if resp == nil {
		return ""
	}
	if resp.Item != nil {
		if resp.Item.ID != nil && *resp.Item.ID != "" {
			return "id:" + *resp.Item.ID
		}
		if resp.Item.ResponsesToolMessage != nil &&
			resp.Item.ResponsesToolMessage.CallID != nil &&
			*resp.Item.ResponsesToolMessage.CallID != "" {
			return "call:" + *resp.Item.ResponsesToolMessage.CallID
		}
	}
	if resp.OutputIndex != nil {
		return "oi:" + strconv.Itoa(*resp.OutputIndex)
	}
	return ""
}

// anthropicInvokeStopReason derives the Anthropic stop_reason for an InvokeModel response,
// shared by the streaming and non-streaming converters so both report the same reason.
// StopReason wins over IncompleteDetails: the Converse conversion folds guardrail_intervened
// and content_filtered into one content_filter incomplete reason, and only StopReason keeps
// them apart (a guardrail block is end_turn on InvokeModel, a model filter is refusal).
// IncompleteDetails covers providers that report no StopReason. Returns "" when neither
// field is set, leaving the default to the caller. The shared converter reports a guardrail
// block as refusal; InvokeModel reports it as end_turn and carries the signal in
// amazon-bedrock-guardrailAction instead (bedrockInvokeGuardrailFields).
func anthropicInvokeStopReason(resp *schemas.BifrostResponsesResponse) string {
	if resp == nil {
		return ""
	}
	if invokeGuardrailIntervened(resp) {
		return string(anthropic.AnthropicStopReasonEndTurn)
	}
	if resp.StopReason != nil && *resp.StopReason != "" {
		return string(anthropic.ConvertBifrostFinishReasonToAnthropic(*resp.StopReason))
	}
	return string(anthropic.AnthropicStopReasonFromIncompleteDetails(resp.IncompleteDetails))
}

// anthropicInvokeTerminalStopReason is the stop_reason both InvokeModel converters report:
// anthropicInvokeStopReason, defaulting to end_turn, upgraded to tool_use when the turn
// carried a client tool_use block. Some providers (e.g. Gemini) report a plain stop on a
// function-call turn. The upgrade never overrides max_tokens, refusal or a guardrail block.
func anthropicInvokeTerminalStopReason(resp *schemas.BifrostResponsesResponse, hasToolUse bool) string {
	stopReason := anthropicInvokeStopReason(resp)
	if stopReason != "" && stopReason != string(anthropic.AnthropicStopReasonEndTurn) {
		return stopReason
	}
	if hasToolUse && !invokeGuardrailIntervened(resp) {
		return string(anthropic.AnthropicStopReasonToolUse)
	}
	return string(anthropic.AnthropicStopReasonEndTurn)
}

// invokeGuardrailIntervened reports whether a Bedrock guardrail blocked the turn.
func invokeGuardrailIntervened(resp *schemas.BifrostResponsesResponse) bool {
	return resp != nil && resp.StopReason != nil && *resp.StopReason == bedrockStopReasonGuardrailIntervened
}

// toAnthropicInvokeStreamBytes converts a Bifrost stream event into raw bytes representing
// the Anthropic Messages API streaming event JSON, suitable for wrapping in InvokeModelRawChunks.
// Returns a slice of byte slices since some Bifrost events map to multiple Anthropic events
// (e.g., Completed → message_delta + message_stop).
// invokeComputerToolUseStreamEvents emits a finished computer_call as the
// content_block_start / input_json_delta / content_block_stop sequence Anthropic
// streams for a computer tool_use, at the block index the call arrived on.
func invokeComputerToolUseStreamEvents(ctx *schemas.BifrostContext, item *schemas.ResponsesMessage, idx int) ([][]byte, error) {
	blocks := invokeComputerToolUseBlocks(item)
	if len(blocks) == 0 {
		return nil, nil
	}
	getOrCreateBedrockInvokeStreamState(ctx).markToolUse()
	events := make([][]byte, 0, 3*len(blocks))
	for i, block := range blocks {
		input := block.Input
		block.Input = map[string]interface{}{}
		partial, err := providerUtils.MarshalSorted(input)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal computer tool input: %w", err)
		}
		for _, event := range []map[string]interface{}{
			{"type": "content_block_start", "index": idx + i, "content_block": block},
			{"type": "content_block_delta", "index": idx + i, "delta": map[string]interface{}{"type": "input_json_delta", "partial_json": string(partial)}},
			{"type": "content_block_stop", "index": idx + i},
		} {
			eventBytes, err := providerUtils.MarshalSorted(event)
			if err != nil {
				return nil, fmt.Errorf("failed to marshal computer tool event: %w", err)
			}
			events = append(events, eventBytes)
		}
	}
	return events, nil
}

func toAnthropicInvokeStreamBytes(ctx *schemas.BifrostContext, resp *schemas.BifrostResponsesStreamResponse) ([][]byte, error) {
	var event interface{}

	// An InvokeModel stream numbers its blocks as Converse does, so an event that carries the
	// native block index is written at it, not at its item-local content index.
	if resp.BedrockContentBlockIndex != nil {
		native := *resp
		native.ContentIndex = resp.BedrockContentBlockIndex
		resp = &native
	}

	switch resp.Type {
	case schemas.ResponsesStreamResponseTypeCreated:
		// message_start — prefer resolved model for accurate family detection on early chunks
		model := resp.ExtraFields.ResolvedModelUsed
		if model == "" {
			model = resp.ExtraFields.OriginalModelRequested
		}
		// message_start.usage is always emitted, even though Converse has no counts this
		// early: Anthropic populates it on every real stream and strict clients treat it as
		// required (@ai-sdk/anthropic's schema marks usage.input_tokens non-optional), so a
		// missing key aborts the stream before the first token — see #5885. Zeros are the
		// placeholder; the authoritative figures land on message_delta below.
		msgStart := map[string]interface{}{
			"type": "message_start",
			"message": map[string]interface{}{
				"id":      "msg_" + uuid.New().String(),
				"type":    "message",
				"role":    "assistant",
				"content": []interface{}{},
				"model":   model,
				"usage": map[string]interface{}{
					"input_tokens":  0,
					"output_tokens": 0,
				},
			},
		}
		if resp.Response != nil {
			if resp.Response.Model != "" {
				msgStart["message"].(map[string]interface{})["model"] = resp.Response.Model
			}
			if resp.Response.ID != nil {
				msgStart["message"].(map[string]interface{})["id"] = *resp.Response.ID
			}
			if resp.Response.Usage != nil {
				usage := buildBedrockTokenUsage(resp.Response.Usage)
				usageMap := map[string]interface{}{
					"input_tokens":  usage.InputTokens,
					"output_tokens": usage.OutputTokens,
				}
				if usage.CacheReadInputTokens > 0 {
					usageMap["cache_read_input_tokens"] = usage.CacheReadInputTokens
				}
				if usage.CacheWriteInputTokens > 0 {
					usageMap["cache_creation_input_tokens"] = usage.CacheWriteInputTokens
				}
				if creation := invokeCacheCreation(resp.Response.Usage); creation != nil {
					usageMap["cache_creation"] = creation
				}
				if thinking, ok := invokeThinkingTokens(resp.Response.Usage); ok {
					usageMap["output_tokens_details"] = map[string]interface{}{"thinking_tokens": thinking}
				}
				msgStart["message"].(map[string]interface{})["usage"] = usageMap
			}
			if len(resp.Response.SafeguardResults) > 0 {
				msgStart["message"].(map[string]interface{})["safeguard_results"] = resp.Response.SafeguardResults
			}
		}
		event = msgStart

	case schemas.ResponsesStreamResponseTypeSafeguardsUpdate:
		// Intermediate Claude Code auto-mode verdicts; forwarded as the native event.
		if len(resp.SafeguardResults) == 0 {
			return nil, nil
		}
		event = map[string]interface{}{
			"type":              "safeguards_update",
			"safeguard_results": resp.SafeguardResults,
		}

	case schemas.ResponsesStreamResponseTypeInProgress:
		// Skip — no Anthropic equivalent
		return nil, nil

	case schemas.ResponsesStreamResponseTypeOutputItemAdded:
		if resp.Item != nil && resp.Item.Type != nil && *resp.Item.Type == schemas.ResponsesMessageTypeComputerCall {
			// A computer call's action only arrives on output_item.done; its whole
			// tool_use block is emitted there.
			return nil, nil
		}
		if resp.Item != nil && resp.Item.ResponsesToolMessage != nil {
			// content_block_start for tool_use
			idx := 0
			if resp.ContentIndex != nil {
				idx = *resp.ContentIndex
			}
			// A tool_search_call is Anthropic's server-side search, not a client tool
			// call. Emitting it as tool_use makes the caller execute a srvtoolu_ id and
			// return a tool_result for it, which the API rejects on the next turn:
			// "Never return a tool_result for its srvtoolu_... ID."
			// (https://platform.claude.com/docs/en/agents-and-tools/tool-use/tool-search-tool)
			//
			// The paired tool_search_tool_result block is deliberately NOT re-emitted
			// here. The neutral stream collapses Anthropic's two blocks into a single
			// tool_search_call item, so the caller sees the query block alone; the
			// non-streaming path emits the full pair. The stop for this block is
			// realigned onto the index opened here (see bedrockInvokeStreamState), so
			// dropping the result block does not leave an unclosed block behind.
			blockType := "tool_use"
			if resp.Item.Type != nil && *resp.Item.Type == schemas.ResponsesMessageTypeToolSearchCall {
				blockType = "server_tool_use"
			}
			block := map[string]interface{}{
				"type":  blockType,
				"id":    "",
				"name":  "",
				"input": map[string]interface{}{},
			}
			if resp.Item.ResponsesToolMessage.CallID != nil {
				block["id"] = *resp.Item.ResponsesToolMessage.CallID
			}
			if resp.Item.ResponsesToolMessage.Name != nil {
				block["name"] = *resp.Item.ResponsesToolMessage.Name
			}
			event = map[string]interface{}{
				"type":          "content_block_start",
				"index":         idx,
				"content_block": block,
			}
			// Remember where this item opened so its output_item.done closes this block
			// and not whichever index the neutral stream happens to carry by then.
			state := getOrCreateBedrockInvokeStreamState(ctx)
			state.rememberBlockIndex(bedrockInvokeStreamItemKey(resp), idx)
			if blockType == "tool_use" {
				state.markToolUse()
			}
		} else if data, ok := invokeRedactedThinkingData(resp.Item, invokeStreamModel(resp)); ok {
			idx := 0
			if resp.ContentIndex != nil {
				idx = *resp.ContentIndex
			}
			if _, labelled := converseRedactedThinkingItemBlob(resp.Item); !labelled {
				// Unlabelled encrypted content is redacted data when InvokeModel served the item and a
				// signature when Converse did, and only Converse follows with a content part: decide
				// when the item closes (see OutputItemDone).
				getOrCreateBedrockInvokeStreamState(ctx).markPendingRedacted(idx)
				return nil, nil
			}
			// Converse redacted thinking arrives whole: its start carries the data.
			getOrCreateBedrockInvokeStreamState(ctx).markRedacted(idx)
			event = map[string]interface{}{
				"type":  "content_block_start",
				"index": idx,
				"content_block": map[string]interface{}{
					"type": "redacted_thinking",
					"data": data,
				},
			}
		} else {
			// Skip — content_block_start is emitted on ContentPartAdded where we know the block type
			return nil, nil
		}

	case schemas.ResponsesStreamResponseTypeContentPartAdded:
		// Emit content_block_start here, where we know if it's thinking or text
		idx := 0
		if resp.ContentIndex != nil {
			idx = *resp.ContentIndex
		}
		// Check if this is a reasoning/thinking block
		if resp.Part != nil && resp.Part.Type == schemas.ResponsesOutputMessageContentTypeReasoning {
			start := invokeThinkingBlockStart(ctx, idx)
			if start == nil {
				return nil, nil
			}
			event = start
		} else {
			// text content block
			event = map[string]interface{}{
				"type":  "content_block_start",
				"index": idx,
				"content_block": map[string]interface{}{
					"type": "text",
					"text": "",
				},
			}
		}

	case schemas.ResponsesStreamResponseTypeReasoningSummaryPartAdded:
		// The Anthropic and Converse converters open a thinking block with its summary part,
		// carrying the block's index; a second summary part of the same item opens nothing.
		if resp.ContentIndex == nil || (resp.SummaryIndex != nil && *resp.SummaryIndex != 0) {
			return nil, nil
		}
		start := invokeThinkingBlockStart(ctx, *resp.ContentIndex)
		if start == nil {
			return nil, nil
		}
		event = start

	case schemas.ResponsesStreamResponseTypeOutputTextDelta:
		if resp.Delta != nil && *resp.Delta != "" {
			idx := 0
			if resp.ContentIndex != nil {
				idx = *resp.ContentIndex
			}
			event = map[string]interface{}{
				"type":  "content_block_delta",
				"index": idx,
				"delta": map[string]interface{}{
					"type": "text_delta",
					"text": *resp.Delta,
				},
			}
		} else {
			return nil, nil
		}

	case schemas.ResponsesStreamResponseTypeFunctionCallArgumentsDelta:
		if resp.Delta != nil {
			idx := 0
			if resp.ContentIndex != nil {
				idx = *resp.ContentIndex
			}
			event = map[string]interface{}{
				"type":  "content_block_delta",
				"index": idx,
				"delta": map[string]interface{}{
					"type":         "input_json_delta",
					"partial_json": *resp.Delta,
				},
			}
		} else {
			return nil, nil
		}

	case schemas.ResponsesStreamResponseTypeReasoningSummaryTextDelta:
		idx := 0
		if resp.ContentIndex != nil {
			idx = *resp.ContentIndex
		}
		if resp.Signature != nil {
			// Anthropic emits the signature as its own event type, not nested inside
			// thinking_delta — https://platform.claude.com/docs/en/build-with-claude/thinking#streaming-thinking
			event = map[string]interface{}{
				"type":  "content_block_delta",
				"index": idx,
				"delta": map[string]interface{}{
					"type":      "signature_delta",
					"signature": *resp.Signature,
				},
			}
		} else if resp.Delta != nil && *resp.Delta != "" {
			event = map[string]interface{}{
				"type":  "content_block_delta",
				"index": idx,
				"delta": map[string]interface{}{
					"type":     "thinking_delta",
					"thinking": *resp.Delta,
				},
			}
		} else {
			return nil, nil
		}

	case schemas.ResponsesStreamResponseTypeOutputItemDone:
		idx := 0
		if resp.ContentIndex != nil {
			idx = *resp.ContentIndex
		}
		if resp.Item != nil && resp.Item.Type != nil && *resp.Item.Type == schemas.ResponsesMessageTypeComputerCall {
			return invokeComputerToolUseStreamEvents(ctx, resp.Item, idx)
		}
		// A tool_search_call's done event carries the tool_search_tool_result index, one
		// past the server_tool_use its added event opened, so close the opened block.
		if opened, ok := lookupBedrockInvokeStreamState(ctx).takeBlockIndex(bedrockInvokeStreamItemKey(resp)); ok {
			idx = opened
		}
		lookupBedrockInvokeStreamState(ctx).closeRedacted(idx)
		event = map[string]interface{}{
			"type":  "content_block_stop",
			"index": idx,
		}
		// No content part followed the item, so its encrypted content was redacted data, an
		// atomic block: open it with its data and close it together.
		if lookupBedrockInvokeStreamState(ctx).takePendingRedacted(idx) {
			if data, ok := invokeRedactedThinkingData(resp.Item, invokeStreamModel(resp)); ok {
				start, err := providerUtils.MarshalSorted(map[string]interface{}{
					"type":          "content_block_start",
					"index":         idx,
					"content_block": map[string]interface{}{"type": "redacted_thinking", "data": data},
				})
				if err != nil {
					return nil, fmt.Errorf("failed to marshal invoke stream event: %w", err)
				}
				stop, err := providerUtils.MarshalSorted(event)
				if err != nil {
					return nil, fmt.Errorf("failed to marshal invoke stream event: %w", err)
				}
				return [][]byte{start, stop}, nil
			}
		}

	case schemas.ResponsesStreamResponseTypeContentPartDone,
		schemas.ResponsesStreamResponseTypeOutputTextDone,
		schemas.ResponsesStreamResponseTypeReasoningSummaryTextDone:
		// Skip — the content_block_stop is emitted on OutputItemDone
		return nil, nil

	// response.incomplete is terminal too: a truncated or filtered turn must still close
	// with message_delta + message_stop, or the client never sees the stop reason.
	case schemas.ResponsesStreamResponseTypeCompleted, schemas.ResponsesStreamResponseTypeIncomplete:
		// Emit message_delta + message_stop as two separate events
		stopReason := anthropicInvokeTerminalStopReason(resp.Response, lookupBedrockInvokeStreamState(ctx).hasToolUse())

		// A matched sequence turns end_turn into stop_sequence, as InvokeModel reports it.
		var stopSequence interface{}
		if stopReason == string(anthropic.AnthropicStopReasonEndTurn) && resp.Response != nil && resp.Response.StopSequence != nil &&
			(resp.Response.StopReason == nil || *resp.Response.StopReason != bedrockStopReasonGuardrailIntervened) {
			stopReason = string(anthropic.AnthropicStopReasonStopSequence)
			stopSequence = *resp.Response.StopSequence
		}

		// Build message_delta event
		delta := map[string]interface{}{
			"stop_reason":   stopReason,
			"stop_sequence": stopSequence,
		}
		if resp.Response != nil && resp.Response.StopDetails != nil {
			delta["stop_details"] = resp.Response.StopDetails
		}
		messageDelta := map[string]interface{}{
			"type":  "message_delta",
			"delta": delta,
		}
		// Final auto-mode verdicts ride on message_delta.delta, as InvokeModel streams them.
		if resp.Response != nil && len(resp.Response.SafeguardResults) > 0 {
			messageDelta["delta"].(map[string]interface{})["safeguard_results"] = resp.Response.SafeguardResults
		}
		if resp.Response != nil && resp.Response.Usage != nil {
			// Bedrock Converse only reports usage on the terminal event (unlike native
			// Anthropic, which also puts input_tokens on message_start) — see
			// buildBedrockTokenUsage's doc comment. This is the only stream event where
			// Bifrost has input/cache token counts for a Bedrock-backed call, so all of
			// them are reported here rather than split across message_start/message_delta.
			usage := buildBedrockTokenUsage(resp.Response.Usage)
			usageMap := map[string]interface{}{
				"input_tokens":  usage.InputTokens,
				"output_tokens": usage.OutputTokens,
			}
			if usage.CacheReadInputTokens > 0 {
				usageMap["cache_read_input_tokens"] = usage.CacheReadInputTokens
			}
			if usage.CacheWriteInputTokens > 0 {
				usageMap["cache_creation_input_tokens"] = usage.CacheWriteInputTokens
			}
			if creation := invokeCacheCreation(resp.Response.Usage); creation != nil {
				usageMap["cache_creation"] = creation
			}
			// Native Anthropic reports the thinking breakdown on message_delta (#7649).
			if thinking, ok := invokeThinkingTokens(resp.Response.Usage); ok {
				usageMap["output_tokens_details"] = map[string]interface{}{"thinking_tokens": thinking}
			}
			messageDelta["usage"] = usageMap
		}

		// Build message_stop event
		messageStop := map[string]interface{}{
			"type": "message_stop",
		}

		// Marshal both events
		deltaBytes, err := providerUtils.MarshalSorted(messageDelta)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal message_delta event: %w", err)
		}
		stopBytes, err := providerUtils.MarshalSorted(messageStop)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal message_stop event: %w", err)
		}
		return [][]byte{deltaBytes, stopBytes}, nil

	default:
		return nil, nil
	}

	if event == nil {
		return nil, nil
	}

	eventBytes, err := providerUtils.MarshalSorted(event)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal invoke stream event: %w", err)
	}
	return [][]byte{eventBytes}, nil
}
