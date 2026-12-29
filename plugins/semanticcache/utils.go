package semanticcache

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bytedance/sonic"
	"github.com/cespare/xxhash/v2"
	"github.com/google/uuid"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
)

// Cache explicit usage zeros and the restored stream shape. CustomToolsRestored
// is internal and disappears on replay, so omit the upstream function wrapper
// from the cached copy only. Other hooks still need the original raw capture.
func marshalCachedResponse(res *schemas.BifrostResponse) ([]byte, error) {
	if chat := res.ChatResponse; chat != nil {
		if chat.ExtraFields.CustomToolsRestored && chat.ExtraFields.RawResponse != nil {
			frame := *chat
			frame.ExtraFields.RawResponse = nil
			chat = &frame
		}
		if view := chat.WithPreservedUsage(); view != res.ChatResponse {
			return sonic.Marshal(&struct {
				*schemas.BifrostResponse
				ChatResponse any
			}{res, view})
		}
	}
	if event := res.ResponsesStreamResponse; event != nil && event.ExtraFields.CustomToolsRestored && event.ExtraFields.RawResponse != nil {
		frame := *event
		frame.ExtraFields.RawResponse = nil
		return sonic.Marshal(&struct {
			*schemas.BifrostResponse
			ResponsesStreamResponse *schemas.BifrostResponsesStreamResponse
		}{res, &frame})
	}
	if res.TextCompletionResponse != nil {
		if view := res.TextCompletionResponse.WithPreservedUsage(); view != res.TextCompletionResponse {
			return sonic.Marshal(&struct {
				*schemas.BifrostResponse
				TextCompletionResponse any
			}{res, view})
		}
	}
	return sonic.Marshal(res)
}

func unmarshalCachedResponse(data []byte, res *schemas.BifrostResponse) error {
	if err := json.Unmarshal(data, res); err != nil {
		return err
	}
	if res.ChatResponse != nil {
		res.ChatResponse.Usage.PreserveTokenCountZeros(data, "ChatResponse.usage.prompt_tokens", "ChatResponse.usage.completion_tokens")
	}
	if res.TextCompletionResponse != nil {
		res.TextCompletionResponse.Usage.PreserveTokenCountZeros(data, "TextCompletionResponse.usage.prompt_tokens", "TextCompletionResponse.usage.completion_tokens")
	}
	return nil
}

// directCacheNamespace is a fixed namespace UUID for generating deterministic
// UUID v5 cache IDs via uuid.NewSHA1, used by generateDirectCacheID. The
// bytes are arbitrary — they only need to be stable across restarts so the
// same (cache_key, request_hash, params_hash) tuple maps to the same ID.
var directCacheNamespace = uuid.MustParse("b1f3c2d4-e5a6-7890-abcd-ef1234567890")

// isSemanticCacheSupportedRequestType reports whether semantic cache supports
// this request type for cache lookup and storage. Unsupported types are skipped.
//
// IMPORTANT: this list must stay in sync with the switch in buildRequestMetadataForCaching.
// When adding a new case there, add it here too.
func isSemanticCacheSupportedRequestType(requestType schemas.RequestType) bool {
	switch requestType {
	case schemas.TextCompletionRequest,
		schemas.TextCompletionStreamRequest,
		schemas.ChatCompletionRequest,
		schemas.ChatCompletionStreamRequest,
		schemas.ResponsesRequest,
		schemas.ResponsesStreamRequest,
		schemas.WebSocketResponsesRequest,
		schemas.SpeechRequest,
		schemas.SpeechStreamRequest,
		schemas.EmbeddingRequest,
		schemas.TranscriptionRequest,
		schemas.TranscriptionStreamRequest,
		schemas.ImageGenerationRequest,
		schemas.ImageGenerationStreamRequest:
		return true
	default:
		return false
	}
}

// hashSortedSet returns a deterministic hex hash for an order-insensitive
// list of items. Some request fields are semantically sets but JSON-encoded
// as lists (most notably Tools, where MCP's randomized map iteration would
// otherwise perturb the request hash). The caller supplies a key extractor
// because shapes differ across fields (e.g. ChatTool.Function.Name vs
// ResponsesTool.Name). Use this for set-shaped fields large enough to be
// worth compressing; for short []string sets, prefer sortedStringSet which
// keeps the metadata human-debuggable.
func hashSortedSet[T any](items []T, key func(T) string) (string, error) {
	if len(items) == 0 {
		return "", nil
	}
	sorted := make([]T, len(items))
	copy(sorted, items)
	sort.SliceStable(sorted, func(i, j int) bool {
		return key(sorted[i]) < key(sorted[j])
	})
	payload := make([]any, len(sorted))
	for i, t := range sorted {
		payload[i] = t
	}
	itemsJSON, err := schemas.MarshalDeeplySorted(payload)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", xxhash.Sum64(itemsJSON)), nil
}

// exactNumberJSON sorts map keys and decodes numbers as json.Number, so a
// round-trip keeps every number exactly as it was written.
var exactNumberJSON = sonic.Config{SortMapKeys: true, UseNumber: true}.Froze()

// hashExactSorted returns a deterministic xxhash hex digest of v with every
// map key sorted. Unlike MarshalDeeplySorted it keeps numbers exact, so two
// integers above 2^53 that float64 would round to one value hash apart.
func hashExactSorted(v any) (string, error) {
	data, err := sonic.Marshal(v)
	if err != nil {
		return "", err
	}
	var normalized any
	if err := exactNumberJSON.Unmarshal(data, &normalized); err != nil {
		return "", err
	}
	sorted, err := exactNumberJSON.Marshal(normalized)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", xxhash.Sum64(sorted)), nil
}

// hashMap returns a deterministic xxhash hex digest of the map. Uses
// MarshalDeeplySorted because plain json.Marshal doesn't guarantee key
// ordering on Go maps.
func hashMap(m map[string]interface{}) (string, error) {
	jsonData, err := schemas.MarshalDeeplySorted(m)
	if err != nil {
		return "", fmt.Errorf("failed to marshal metadata for metadata hash: %w", err)
	}
	return fmt.Sprintf("%x", xxhash.Sum64(jsonData)), nil
}

// sortedStringSet returns a sorted copy of a string slice that is semantically
// a set (e.g. modalities, stop sequences, include flags). Sorting in place
// would mutate the caller's parameters, so a copy is returned.
func sortedStringSet(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	sorted := make([]string, len(values))
	copy(sorted, values)
	sort.Strings(sorted)
	return sorted
}

// putIfSet writes m[key] = *v when v is non-nil. Used by extract*ParametersToMetadata
// to collapse the if-nil-set boilerplate that dominates those functions.
func putIfSet[T any](m map[string]any, key string, v *T) {
	if v != nil {
		m[key] = *v
	}
}

// putPromptCacheOptions keys the prompt_cache_options fields that change the response.
func putPromptCacheOptions(m map[string]any, opts *schemas.PromptCacheOptions) {
	if opts == nil {
		return
	}
	if opts.Prewarm != nil && *opts.Prewarm {
		m["prompt_cache_options.prewarm"] = true
	}
	putIfSet(m, "prompt_cache_options.comparison_response_id", opts.ComparisonResponseID)
}

// isPrewarmRequest reports a prewarm, which must reach the provider to warm its cache.
func isPrewarmRequest(req *schemas.BifrostRequest) bool {
	var opts *schemas.PromptCacheOptions
	switch {
	case req.ResponsesRequest != nil && req.ResponsesRequest.Params != nil:
		opts = req.ResponsesRequest.Params.PromptCacheOptions
	case req.ChatRequest != nil && req.ChatRequest.Params != nil:
		opts = req.ChatRequest.Params.PromptCacheOptions
	}
	return opts != nil && opts.Prewarm != nil && *opts.Prewarm
}

// copyExtraParams adds provider-specific params under their own key, so a
// request field can never collide with a key the plugin derives itself
// (stream, attachments or any *_hash) and stand in for it.
func copyExtraParams(metadata map[string]any, extraParams map[string]any) {
	if len(extraParams) > 0 {
		metadata["extra_params"] = extraParams
	}
}

// putSortedSetIfNonEmpty writes m[key] = sortedStringSet(values) when values
// has any entries — otherwise leaves the key absent so the resulting metadata
// hash treats "unset" and "empty" identically.
func putSortedSetIfNonEmpty(m map[string]any, key string, values []string) {
	if len(values) > 0 {
		m[key] = sortedStringSet(values)
	}
}

// normalizeText applies consistent normalization to text inputs for better cache hit rates.
// It converts text to lowercase and trims whitespace to reduce cache misses due to minor variations.
func normalizeText(text string) string {
	return strings.ToLower(strings.TrimSpace(text))
}

// float64ToFloat32Embedding converts a []float64 to a []float32. The semantic cache
// keeps vector payloads as float32 even though the embedding APIs now
// preserve full float64 precision — the cosine similarity used at query
// time is well within float32 range.
func float64ToFloat32Embedding(values []float64) []float32 {
	if len(values) == 0 {
		return nil
	}

	embedding := make([]float32, len(values))
	for i, value := range values {
		embedding[i] = float32(value)
	}

	return embedding
}

// int8ToFloat32Embedding promotes a quantized int8 embedding (used for
// binary/quantized formats by some providers) to float32 so the cache can
// store and compare it uniformly against float32 entries.
func int8ToFloat32Embedding(values []int8) []float32 {
	if len(values) == 0 {
		return nil
	}
	embedding := make([]float32, len(values))
	for i, value := range values {
		embedding[i] = float32(value)
	}
	return embedding
}

// int32ToFloat32Embedding promotes a uint8/ubinary-style int32 embedding to
// float32 for the same reason as int8ToFloat32Embedding.
func int32ToFloat32Embedding(values []int32) []float32 {
	if len(values) == 0 {
		return nil
	}
	embedding := make([]float32, len(values))
	for i, value := range values {
		embedding[i] = float32(value)
	}
	return embedding
}

// decodeBase64Embedding decodes a base64-encoded embedding of raw IEEE 754 float32 bytes (little-endian).
func decodeBase64Embedding(s string) ([]float32, error) {
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		b, err = base64.URLEncoding.DecodeString(s)
		if err != nil {
			return nil, fmt.Errorf("base64 decode failed: %w", err)
		}
	}
	if len(b)%4 != 0 {
		return nil, fmt.Errorf("base64 embedding byte length %d is not a multiple of 4", len(b))
	}
	vals := make([]float32, len(b)/4)
	for i := range vals {
		bits := binary.LittleEndian.Uint32(b[i*4 : i*4+4])
		vals[i] = math.Float32frombits(bits)
	}
	return vals, nil
}

// uint8ToFloat32Embedding promotes a uint8/ubinary embedding to float32 for
// cosine-similarity search in the semantic cache.
func uint8ToFloat32Embedding(values []uint8) []float32 {
	if len(values) == 0 {
		return nil
	}
	embedding := make([]float32, len(values))
	for i, value := range values {
		embedding[i] = float32(value)
	}
	return embedding
}

// flattenToFloat32Embedding concatenates a 2D embedding (one inner slice per
// input chunk) into a single flat []float32. Used when the provider returns
// per-chunk embeddings that we want to store as a single vector.
func flattenToFloat32Embedding(values [][]float64) []float32 {
	total := 0
	for _, arr := range values {
		total += len(arr)
	}
	if total == 0 {
		return nil
	}

	embedding := make([]float32, 0, total)
	for _, arr := range values {
		embedding = append(embedding, float64ToFloat32Embedding(arr)...)
	}

	return embedding
}

// buildRequestMetadataForCaching extracts the canonical, hashable parameter
// set for the request: anything that should change the cache key when it
// changes. The returned map is fed to hashMap to derive params_hash, which
// then anchors both direct and semantic lookups.
func (plugin *Plugin) buildRequestMetadataForCaching(state *cacheState, req *schemas.BifrostRequest) (map[string]interface{}, error) {
	metadata := map[string]interface{}{
		"stream": bifrost.IsStreamRequestType(req.RequestType),
	}

	if attachments := plugin.extractAttachmentsForCaching(state, req); len(attachments) > 0 {
		metadata["attachments"] = attachments
	}

	// request_family separates endpoints whose input and params hash the same,
	// such as chat and responses (issue #7560). It is set after the params so
	// extra params cannot override it. Stream variants share a family because
	// "stream" is already in the hash.
	switch req.RequestType {
	case schemas.TextCompletionRequest, schemas.TextCompletionStreamRequest:
		if req.TextCompletionRequest == nil {
			return nil, fmt.Errorf("text completion payload is nil")
		}
		if req.TextCompletionRequest != nil && req.TextCompletionRequest.Params != nil {
			plugin.extractTextCompletionParametersToMetadata(req.TextCompletionRequest.Params, metadata)
		}
		metadata["request_family"] = schemas.TextCompletionRequest
	case schemas.ChatCompletionRequest, schemas.ChatCompletionStreamRequest:
		if req.ChatRequest == nil {
			return nil, fmt.Errorf("chat payload is nil")
		}
		if req.ChatRequest != nil && req.ChatRequest.Params != nil {
			plugin.extractChatParametersToMetadata(req.ChatRequest.Params, metadata)
		}
		metadata["request_family"] = schemas.ChatCompletionRequest
	case schemas.ResponsesRequest, schemas.ResponsesStreamRequest, schemas.WebSocketResponsesRequest:
		if req.ResponsesRequest == nil {
			return nil, fmt.Errorf("responses payload is nil")
		}
		if req.ResponsesRequest != nil && req.ResponsesRequest.Params != nil {
			plugin.extractResponsesParametersToMetadata(req.ResponsesRequest.Params, metadata)
		}
		metadata["request_family"] = schemas.ResponsesRequest
	case schemas.SpeechRequest, schemas.SpeechStreamRequest:
		if req.SpeechRequest == nil {
			return nil, fmt.Errorf("speech payload is nil")
		}
		if req.SpeechRequest != nil && req.SpeechRequest.Params != nil {
			plugin.extractSpeechParametersToMetadata(req.SpeechRequest.Params, metadata)
		}
		metadata["request_family"] = schemas.SpeechRequest
	case schemas.EmbeddingRequest:
		if req.EmbeddingRequest == nil {
			return nil, fmt.Errorf("embedding payload is nil")
		}
		if req.EmbeddingRequest != nil && req.EmbeddingRequest.Params != nil {
			plugin.extractEmbeddingParametersToMetadata(req.EmbeddingRequest.Params, metadata)
		}
		metadata["request_family"] = schemas.EmbeddingRequest
	case schemas.TranscriptionRequest, schemas.TranscriptionStreamRequest:
		if req.TranscriptionRequest == nil {
			return nil, fmt.Errorf("transcription payload is nil")
		}
		if req.TranscriptionRequest != nil && req.TranscriptionRequest.Params != nil {
			plugin.extractTranscriptionParametersToMetadata(req.TranscriptionRequest.Params, metadata)
		}
		metadata["request_family"] = schemas.TranscriptionRequest
	case schemas.ImageGenerationRequest, schemas.ImageGenerationStreamRequest:
		if req.ImageGenerationRequest == nil {
			return nil, fmt.Errorf("image generation payload is nil")
		}
		if req.ImageGenerationRequest != nil && req.ImageGenerationRequest.Params != nil {
			plugin.extractImageGenerationParametersToMetadata(req.ImageGenerationRequest.Params, metadata)
		}
		metadata["request_family"] = schemas.ImageGenerationRequest
	default:
		return nil, fmt.Errorf("unsupported request type for semantic caching")
	}

	// identity_scope keeps entries with the identity that wrote them (see
	// resolveIdentityScope). Like request_family it is set after the params, so a
	// request body field of the same name can never claim another identity's
	// scope; with scoping disabled such a field is dropped rather than hashed, so
	// the key stays the plugin's own in both modes.
	if state != nil && state.IdentityScope != nil {
		metadata["identity_scope"] = state.IdentityScope
	} else {
		delete(metadata, "identity_scope")
	}

	// conversation_history pins a follow-up turn to its exact earlier messages. Semantic search
	// filters on this hash, so a follow-up can only match an entry written after the same history,
	// never an earlier turn of the conversation, and only the newest message is compared by meaning
	// (see extractTextForEmbedding). One-message requests carry no key, so their entries are unchanged.
	// Like identity_scope it is set after the params, so a request field cannot supply it.
	delete(metadata, "conversation_history")
	history, err := plugin.conversationHistoryHash(req)
	if err != nil {
		return nil, err
	}
	if history != "" {
		metadata["conversation_history"] = history
	}

	return metadata, nil
}

// conversationHistoryHash returns a hash of every normalized input message before the newest one, or
// "" when the request has at most one message or is not a conversation (chat or responses) request.
func (plugin *Plugin) conversationHistoryHash(req *schemas.BifrostRequest) (string, error) {
	// Only a chat or Responses request with two or more messages has a history. Check before
	// normalizing, so every other request (one message, embeddings, speech, images) pays nothing.
	switch {
	case req.ChatRequest != nil && len(req.ChatRequest.Input) >= 2:
	case req.ResponsesRequest != nil && len(req.ResponsesRequest.Input) >= 2:
	default:
		return "", nil
	}
	var history any
	switch input := plugin.getNormalizedInputForCaching(req).(type) {
	case []schemas.ChatMessage:
		if len(input) < 2 {
			return "", nil
		}
		history = input[:len(input)-1]
	case []schemas.ResponsesMessage:
		if len(input) < 2 {
			return "", nil
		}
		history = input[:len(input)-1]
	default:
		return "", nil
	}
	data, err := schemas.MarshalDeeplySorted(history)
	if err != nil {
		return "", fmt.Errorf("failed to marshal conversation history for hashing: %w", err)
	}
	return fmt.Sprintf("%x", xxhash.Sum64(data)), nil
}

// newestMessage returns only the last message of a conversation. Earlier messages are matched exactly
// through the conversation_history filter, so embedding them would let a long shared history hide a
// different newest question.
func newestMessage[T any](messages []T) []T {
	if len(messages) > 1 {
		return messages[len(messages)-1:]
	}
	return messages
}

// responseHasToolCalls reports whether a response (or stream chunk) carries a
// tool call the client would execute: chat tool_calls on a message or delta,
// or a Responses API output item of a tool-call type. Server-side tool items
// (web search, file search, code interpreter, image generation) are not
// client-executed and do not count.
func responseHasToolCalls(res *schemas.BifrostResponse) bool {
	if res == nil {
		return false
	}
	switch {
	case res.ChatResponse != nil:
		for _, choice := range res.ChatResponse.Choices {
			if choice.ChatNonStreamResponseChoice != nil && choice.Message != nil &&
				choice.Message.ChatAssistantMessage != nil && len(choice.Message.ToolCalls) > 0 {
				return true
			}
			if choice.ChatStreamResponseChoice != nil && choice.Delta != nil && len(choice.Delta.ToolCalls) > 0 {
				return true
			}
		}
	case res.ResponsesResponse != nil:
		return responsesOutputHasToolCalls(res.ResponsesResponse.Output)
	case res.ResponsesStreamResponse != nil:
		if item := res.ResponsesStreamResponse.Item; item != nil && item.Type != nil && isResponsesToolCallItem(*item.Type) {
			return true
		}
		if full := res.ResponsesStreamResponse.Response; full != nil {
			return responsesOutputHasToolCalls(full.Output)
		}
	}
	return false
}

func responsesOutputHasToolCalls(output []schemas.ResponsesMessage) bool {
	for _, item := range output {
		if item.Type != nil && isResponsesToolCallItem(*item.Type) {
			return true
		}
	}
	return false
}

// isAgentTurn reports whether a chat or Responses request offers tools or carries tool calls or tool
// results in its input. A chat request also offers tools through the parameters a provider runs as
// tools: web search options and MCP servers.
func isAgentTurn(req *schemas.BifrostRequest) bool {
	switch {
	case req.ChatRequest != nil:
		if params := req.ChatRequest.Params; params != nil &&
			(len(params.Tools) > 0 || params.WebSearchOptions != nil || len(params.MCPServers) > 0) {
			return true
		}
		for _, msg := range req.ChatRequest.Input {
			if msg.Role == schemas.ChatMessageRoleTool ||
				(msg.ChatAssistantMessage != nil && len(msg.ChatAssistantMessage.ToolCalls) > 0) {
				return true
			}
		}
	case req.ResponsesRequest != nil:
		if req.ResponsesRequest.Params != nil && len(req.ResponsesRequest.Params.Tools) > 0 {
			return true
		}
		for _, item := range req.ResponsesRequest.Input {
			if item.ResponsesToolMessage != nil || (item.Type != nil && !isResponsesConversationItem(*item.Type)) {
				return true
			}
		}
	}
	return false
}

// isResponsesConversationItem reports whether t is an input item that carries conversation text or
// state and no tool declaration, tool call or tool result. Every other type marks an agent turn.
func isResponsesConversationItem(t schemas.ResponsesMessageType) bool {
	switch t {
	case schemas.ResponsesMessageTypeMessage,
		schemas.ResponsesMessageTypeReasoning,
		schemas.ResponsesMessageTypeRefusal,
		schemas.ResponsesMessageTypeCompaction,
		schemas.ResponsesMessageTypeItemReference,
		schemas.ResponsesMessageTypeConfigurationUpdate:
		return true
	}
	return false
}

func isResponsesToolCallItem(t schemas.ResponsesMessageType) bool {
	switch t {
	case schemas.ResponsesMessageTypeFunctionCall,
		schemas.ResponsesMessageTypeCustomToolCall,
		schemas.ResponsesMessageTypeComputerCall,
		schemas.ResponsesMessageTypeLocalShellCall,
		schemas.ResponsesMessageTypeShellCall,
		schemas.ResponsesMessageTypeApplyPatchCall,
		schemas.ResponsesMessageTypeMCPCall,
		schemas.ResponsesMessageTypeMCPApprovalRequest:
		return true
	}
	return false
}

// extractAttachmentsForCaching collects the media a request input carries, in
// document order, as strings that go into the cache key. Attachments are part
// of the cache key: two messages with identical text but different images,
// files or audio must not collide. Image and file URLs are kept as they are;
// inline data, file IDs and anything that changes how a URL is read (detail,
// media resolution, citations) are folded into a digest, so a large base64
// payload is hashed without being copied. Honors ExcludeSystemPrompt via
// getInputForCaching. Returns nil for request types without attachment-bearing
// content blocks.
func (plugin *Plugin) extractAttachmentsForCaching(state *cacheState, req *schemas.BifrostRequest) []string {
	var attachments []string
	plugin.walkMediaBlocks(state, req, func(keys []string, _ bool) {
		attachments = append(attachments, keys...)
	})
	return attachments
}

// hasUnkeyedMedia reports whether the request carries a media block the cache key cannot fully see: a
// block that adds nothing to the key, or one with a field this plugin does not read. Its text alone
// cannot tell it from another request, so it is served only an exact repeat, as an agent turn is.
func (plugin *Plugin) hasUnkeyedMedia(state *cacheState, req *schemas.BifrostRequest) bool {
	unkeyed := false
	plugin.walkMediaBlocks(state, req, func(keys []string, unread bool) {
		if len(keys) == 0 || unread {
			unkeyed = true
		}
	})
	return unkeyed
}

// walkMediaBlocks calls visit once for every media block of a chat or Responses input, in document
// order, with the cache key strings that block contributes and whether it holds a field the key
// does not read.
func (plugin *Plugin) walkMediaBlocks(state *cacheState, req *schemas.BifrostRequest, visit func(keys []string, unread bool)) {
	switch req.RequestType {
	case schemas.ChatCompletionRequest, schemas.ChatCompletionStreamRequest:
		messages, ok := plugin.getInputForCaching(state, req).([]schemas.ChatMessage)
		if !ok {
			return
		}
		for _, msg := range messages {
			if msg.Content == nil {
				continue
			}
			for _, block := range msg.Content.ContentBlocks {
				if isChatMediaBlock(block) {
					visit(chatMediaKeys(block))
				}
			}
		}
	case schemas.ResponsesRequest, schemas.ResponsesStreamRequest, schemas.WebSocketResponsesRequest:
		messages, ok := plugin.getInputForCaching(state, req).([]schemas.ResponsesMessage)
		if !ok {
			return
		}
		for _, msg := range messages {
			if msg.Content == nil {
				continue
			}
			for _, block := range msg.Content.ContentBlocks {
				if isResponsesMediaBlock(block) {
					visit(responsesMediaKeys(block))
				}
			}
		}
	}
}

func isChatMediaBlock(block schemas.ChatContentBlock) bool {
	switch block.Type {
	case schemas.ChatContentBlockTypeImage, schemas.ChatContentBlockTypeFile, schemas.ChatContentBlockTypeInputAudio:
		return true
	}
	return block.ImageURLStruct != nil || block.File != nil || block.InputAudio != nil
}

func isResponsesMediaBlock(block schemas.ResponsesMessageContentBlock) bool {
	if isResponsesMediaType(block.Type) {
		return true
	}
	return block.ResponsesInputMessageContentBlockImage != nil || block.ResponsesInputMessageContentBlockFile != nil ||
		block.Audio != nil || block.AudioURL != nil
}

// isResponsesMediaType reports whether t is an input block type that carries media, and so may carry a file ID.
func isResponsesMediaType(t schemas.ResponsesMessageContentBlockType) bool {
	switch t {
	case schemas.ResponsesInputMessageContentBlockTypeFile,
		schemas.ResponsesInputMessageContentBlockTypeImage,
		schemas.ResponsesInputMessageContentBlockTypeAudio,
		schemas.ResponsesInputMessageContentBlockTypeVideoReference,
		schemas.ResponsesInputMessageContentBlockTypeContainer:
		return true
	}
	return false
}

// hasUnreadFields reports whether a media struct still holds a field after the caller cleared every
// field the cache key reads. It catches a field a newer core adds to the struct, such as custom file
// content, which this build cannot name: the block then falls back to exact matching.
func hasUnreadFields[T any](rest T) bool {
	return !reflect.ValueOf(rest).IsZero()
}

func deref(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

// chatMediaKeys returns the cache key strings of one chat media block and whether it holds a field
// the key does not read. An image URL is kept as it is, so existing image entries keep their key;
// everything else is a digest. The file name and cache_control are left out: neither changes the
// answer, and both would split identical content.
func chatMediaKeys(block schemas.ChatContentBlock) ([]string, bool) {
	var keys []string
	unread := false
	if image := block.ImageURLStruct; image != nil {
		if image.URL != "" {
			keys = append(keys, image.URL)
		}
		h := newMediaHasher("image")
		h.url("image_url", image.URL)
		h.payload("file_id", deref(image.FileID))
		h.qualifier("detail", deref(image.Detail))
		if digest := h.sum(); digest != "" {
			keys = append(keys, digest)
		}
		rest := *image
		rest.URL, rest.FileID, rest.Detail = "", nil, nil
		unread = unread || hasUnreadFields(rest)
	}
	if file := block.File; file != nil {
		h := newMediaHasher("file")
		h.payload("file_data", deref(file.FileData))
		h.payload("file_id", deref(file.FileID))
		h.payload("file_url", deref(file.FileURL))
		h.qualifier("file_type", deref(file.FileType))
		h.citations(block.Citations)
		if digest := h.sum(); digest != "" {
			keys = append(keys, digest)
		}
		rest := *file
		rest.FileData, rest.FileID, rest.FileURL, rest.FileType, rest.Filename = nil, nil, nil, nil, nil
		unread = unread || hasUnreadFields(rest)
	}
	if audio := block.InputAudio; audio != nil {
		h := newMediaHasher("input_audio")
		h.payload("data", audio.Data)
		h.qualifier("format", deref(audio.Format))
		if digest := h.sum(); digest != "" {
			keys = append(keys, digest)
		}
		rest := *audio
		rest.Data, rest.Format = "", nil
		unread = unread || hasUnreadFields(rest)
	}
	return keys, unread
}

// responsesMediaKeys returns the cache key strings of one Responses media block and whether it holds
// a field the key does not read. Image and file URLs are kept as they are, so existing entries keep
// their key; inline data, IDs and anything that changes how a URL is read are a digest. The ID fields
// are read only on block types that hold media, so a text or output block never adds an attachment.
func responsesMediaKeys(block schemas.ResponsesMessageContentBlock) ([]string, bool) {
	var keys []string
	unread := false
	h := newMediaHasher(string(block.Type))
	if isResponsesMediaType(block.Type) {
		h.payload("file_id", deref(block.FileID))
		h.payload("video_id", deref(block.VideoID))
		h.qualifier("execution", deref(block.Execution))
	}
	if image := block.ResponsesInputMessageContentBlockImage; image != nil {
		if url := deref(image.ImageURL); url != "" {
			keys = append(keys, url)
			h.url("image_url", url)
		}
		h.qualifier("detail", deref(image.Detail))
		rest := *image
		rest.ImageURL, rest.Detail = nil, nil
		unread = unread || hasUnreadFields(rest)
	}
	if file := block.ResponsesInputMessageContentBlockFile; file != nil {
		if url := deref(file.FileURL); url != "" {
			keys = append(keys, url)
			h.url("file_url", url)
		}
		h.payload("file_data", deref(file.FileData))
		h.qualifier("file_type", deref(file.FileType))
		rest := *file
		rest.FileData, rest.FileURL, rest.FileType, rest.Filename = nil, nil, nil, nil
		unread = unread || hasUnreadFields(rest)
	}
	if audio := block.Audio; audio != nil {
		h.payload("data", audio.Data)
		h.qualifier("format", audio.Format)
		rest := *audio
		rest.Data, rest.Format = "", ""
		unread = unread || hasUnreadFields(rest)
	}
	h.payload("audio_url", deref(block.AudioURL))
	if format := block.AudioFormat; format != nil {
		h.qualifier("audio_type", format.Type)
		if format.SampleRate != nil {
			h.qualifier("audio_sample_rate", strconv.Itoa(*format.SampleRate))
		}
	}
	if resolution := block.MediaResolution; resolution != nil {
		h.qualifier("media_resolution", resolution.Level)
		if resolution.NumTokens != nil {
			h.qualifier("media_resolution_tokens", strconv.Itoa(int(*resolution.NumTokens)))
		}
	}
	if clip := block.VideoMetadata; clip != nil {
		if clip.FPS != nil {
			h.qualifier("video_fps", strconv.FormatFloat(*clip.FPS, 'g', -1, 64))
		}
		h.qualifier("video_start", deref(clip.StartOffset))
		h.qualifier("video_end", deref(clip.EndOffset))
	}
	h.citations(block.Citations)
	if digest := h.sum(); digest != "" {
		keys = append(keys, digest)
	}
	return keys, unread
}

// mediaHasher streams the fields of one media block into an xxhash digest. A
// payload field says which bytes or which stored file the block points at; a
// url field is an address that the block's raw URL key already stands for; a
// qualifier field changes how the model reads the media (format, detail,
// citations, media resolution). A block with no payload and no URL has no
// media, and a URL block with no qualifier is covered by its raw URL key, so
// neither gets a digest. Values are length-prefixed, so two fields can never
// run into each other.
type mediaHasher struct {
	kind         string
	digest       *xxhash.Digest
	hasPayload   bool
	hasURL       bool
	hasQualifier bool
}

func newMediaHasher(kind string) *mediaHasher {
	return &mediaHasher{kind: kind, digest: xxhash.New()}
}

func (h *mediaHasher) write(name, value string) {
	_, _ = h.digest.WriteString(name)
	_, _ = h.digest.WriteString(":")
	_, _ = h.digest.WriteString(strconv.Itoa(len(value)))
	_, _ = h.digest.WriteString(":")
	_, _ = h.digest.WriteString(value)
}

func (h *mediaHasher) payload(name, value string) {
	if value == "" {
		return
	}
	h.hasPayload = true
	h.write(name, value)
}

func (h *mediaHasher) url(name, value string) {
	if value == "" {
		return
	}
	h.hasURL = true
	h.write(name, value)
}

func (h *mediaHasher) qualifier(name, value string) {
	if value == "" {
		return
	}
	h.hasQualifier = true
	h.write(name, value)
}

func (h *mediaHasher) citations(citations *schemas.Citations) {
	if citations != nil && citations.Enabled != nil {
		h.qualifier("citations", strconv.FormatBool(*citations.Enabled))
	}
}

// sum returns the digest, or "" when the raw URL key or no key at all stands for the block.
func (h *mediaHasher) sum() string {
	if !h.hasPayload && !(h.hasURL && h.hasQualifier) {
		return ""
	}
	return fmt.Sprintf("%s:%x", h.kind, h.digest.Sum64())
}

// extractChatMessageContent flattens a ChatMessage's content (string or
// blocks) into a single space-joined string. Returns "" when the message
// carries no text (e.g. assistant tool-call messages with nil content).
func extractChatMessageContent(msg schemas.ChatMessage) string {
	if msg.Content == nil {
		return ""
	}
	if msg.Content.ContentStr != nil {
		return *msg.Content.ContentStr
	}
	if msg.Content.ContentBlocks != nil {
		var parts []string
		for _, block := range msg.Content.ContentBlocks {
			if block.Text != nil {
				parts = append(parts, *block.Text)
			}
		}
		return strings.Join(parts, " ")
	}
	return ""
}

// extractResponsesMessageContent flattens a ResponsesMessage's content into a
// single string, mirroring extractChatMessageContent but for the Responses API.
func extractResponsesMessageContent(msg schemas.ResponsesMessage) string {
	if msg.Content == nil {
		return extractResponsesToolOutputText(msg)
	}
	if msg.Content.ContentStr != nil {
		return *msg.Content.ContentStr
	}
	if msg.Content.ContentBlocks != nil {
		var parts []string
		for _, block := range msg.Content.ContentBlocks {
			if block.Text != nil {
				parts = append(parts, *block.Text)
			}
		}
		return strings.Join(parts, " ")
	}
	return ""
}

// extractResponsesToolOutputText returns the text of a tool output item (function, custom, shell),
// which carries its result in Output, not Content. Outputs with no text, such as a computer
// screenshot, return "".
func extractResponsesToolOutputText(msg schemas.ResponsesMessage) string {
	if msg.ResponsesToolMessage == nil || msg.ResponsesToolMessage.Output == nil {
		return ""
	}
	output := msg.ResponsesToolMessage.Output
	if output.ResponsesToolCallOutputStr != nil {
		return *output.ResponsesToolCallOutputStr
	}
	var parts []string
	for _, block := range output.ResponsesFunctionToolCallOutputBlocks {
		if block.Text != nil {
			parts = append(parts, *block.Text)
		}
	}
	for _, shell := range output.ResponsesShellCallOutput {
		if shell.Stdout != "" {
			parts = append(parts, shell.Stdout)
		}
		if shell.Stderr != "" {
			parts = append(parts, shell.Stderr)
		}
	}
	return strings.Join(parts, " ")
}

// extractTextForEmbedding flattens the request input into a single string
// suitable for embedding generation. PreLLMHook short-circuits embedding and
// transcription requests before this is called (their inputs aren't
// themselves embeddable), so this function only handles request types that
// reach performSemanticSearch.
//
// Text serialization format (for cache consistency):
//   - Chat API: "role: content"
//   - Responses API: "role: msgType: content" (when msgType is present), "role: content" (when msgType is empty)
func (plugin *Plugin) extractTextForEmbedding(state *cacheState, req *schemas.BifrostRequest) (string, error) {
	switch {
	case req.TextCompletionRequest != nil:
		if req.TextCompletionRequest.Input.PromptStr != nil {
			return normalizeText(*req.TextCompletionRequest.Input.PromptStr), nil
		}
		if len(req.TextCompletionRequest.Input.PromptArray) > 0 {
			return normalizeText(strings.Join(req.TextCompletionRequest.Input.PromptArray, " ")), nil
		}
		return "", fmt.Errorf("no prompt found in text completion request")

	case req.ChatRequest != nil:
		reqInput, ok := plugin.getInputForCaching(state, req).([]schemas.ChatMessage)
		if !ok {
			return "", fmt.Errorf("failed to cast request input to chat messages")
		}
		var textParts []string
		for _, msg := range newestMessage(reqInput) {
			content := extractChatMessageContent(msg)
			if content == "" {
				continue
			}
			textParts = append(textParts, fmt.Sprintf("%s: %s", msg.Role, normalizeText(content)))
		}
		if len(textParts) == 0 {
			return "", fmt.Errorf("no text content found in chat messages")
		}
		return strings.Join(textParts, "\n"), nil

	case req.ResponsesRequest != nil:
		reqInput, ok := plugin.getInputForCaching(state, req).([]schemas.ResponsesMessage)
		if !ok {
			return "", fmt.Errorf("failed to cast request input to responses messages")
		}
		var textParts []string
		for _, msg := range newestMessage(reqInput) {
			content := extractResponsesMessageContent(msg)
			if content == "" {
				continue
			}
			content = normalizeText(content)
			role := ""
			msgType := ""
			if msg.Role != nil {
				role = string(*msg.Role)
			}
			if msg.Type != nil {
				msgType = string(*msg.Type)
			}
			if msgType != "" {
				textParts = append(textParts, fmt.Sprintf("%s: %s: %s", role, msgType, content))
			} else {
				textParts = append(textParts, fmt.Sprintf("%s: %s", role, content))
			}
		}
		if len(textParts) == 0 {
			return "", fmt.Errorf("no text content found in responses messages")
		}
		return strings.Join(textParts, "\n"), nil

	case req.SpeechRequest != nil:
		if req.SpeechRequest.Input.Input == "" {
			return "", fmt.Errorf("no input text found in speech request")
		}
		return normalizeText(req.SpeechRequest.Input.Input), nil

	case req.ImageGenerationRequest != nil:
		if req.ImageGenerationRequest.Input == nil || req.ImageGenerationRequest.Input.Prompt == "" {
			return "", fmt.Errorf("no prompt found in image generation request")
		}
		return normalizeText(req.ImageGenerationRequest.Input.Prompt), nil

	default:
		return "", fmt.Errorf("unsupported input type for semantic caching")
	}
}

// buildUnifiedMetadata builds the property map written alongside the cache
// entry: filter fields (cache_key, provider, model, params_hash and the
// from_bifrost marker) plus expires_at for expiry checks after retrieval.
// Caller still adds the response payload (response or stream_chunks) before Add.
func (plugin *Plugin) buildUnifiedMetadata(provider schemas.ModelProvider, model string, paramsHash string, cacheKey string, ttl time.Duration) map[string]interface{} {
	unifiedMetadata := make(map[string]interface{})
	unifiedMetadata["provider"] = string(provider)
	unifiedMetadata["model"] = model
	unifiedMetadata["cache_key"] = cacheKey
	unifiedMetadata["from_bifrost_semantic_cache_plugin"] = true
	unifiedMetadata["expires_at"] = time.Now().Add(ttl).Unix()
	if paramsHash != "" {
		unifiedMetadata["params_hash"] = paramsHash
	}
	return unifiedMetadata
}

// addNonStreamingResponse writes an already-serialized response as a single
// cache entry. The caller (PostLLMHook) marshals the response synchronously
// before the hook returns — this function must only ever receive owned bytes,
// never the caller's *BifrostResponse, because core mutates that object right
// after the post-hook chain returns (issue #7233). The metadata map is
// mutated (response + stream_chunks added) — safe because the calling
// goroutine owns it. The ttl parameter is retained for symmetry with
// addStreamingResponse; the actual expiry is already encoded in
// metadata["expires_at"] by buildUnifiedMetadata.
func (plugin *Plugin) addNonStreamingResponse(ctx context.Context, responseID string, responseData []byte, embedding []float32, metadata map[string]interface{}, ttl time.Duration) error {
	metadata["response"] = string(responseData)
	metadata["stream_chunks"] = []string{}

	if err := plugin.store.Add(ctx, plugin.config.VectorStoreNamespace, responseID, embedding, metadata); err != nil {
		return fmt.Errorf("failed to store unified cache entry: %w", err)
	}

	plugin.logger.Debug("Successfully cached single response with ID: %s", responseID)
	return nil
}

// addStreamingResponse appends one pre-serialized chunk to the per-request
// accumulator and reports whether the caller should flush the accumulated
// stream (final chunk observed, and this call won the completion gate). It
// runs synchronously inside PostLLMHook — only the flush's store write is
// async — so the accumulator never retains the caller's response pointer
// (issue #7233).
//
// Errors never reach this function: PostLLMHook returns early on bifrostErr
// (errors are always delivered as the final chunk), so an errored stream
// simply leaves its accumulator behind for the periodic reaper. A stream
// with a chunk that failed to serialize (see failStreamAccumulator) is
// different: it is never flushed, and its accumulator is dropped as soon as
// the final chunk arrives.
func (plugin *Plugin) addStreamingResponse(requestID string, storageID string, chunk *StreamChunk, embedding []float32, metadata map[string]interface{}, ttl time.Duration, isFinalChunk bool) (shouldFlush bool, err error) {
	accumulator := plugin.getOrCreateStreamAccumulator(requestID, storageID, embedding, metadata, ttl)

	accumulator.mu.Lock()
	failed := accumulator.Failed
	if failed {
		// Discarded chunks still count as arrivals: keep LastSeenAt moving so
		// the reaper doesn't evict the Failed marker mid-stream, which would
		// let the next chunk start a clean accumulator and flush a partial
		// entry on the final chunk.
		accumulator.LastSeenAt = chunk.Timestamp
	}
	accumulator.mu.Unlock()
	if failed {
		if isFinalChunk {
			plugin.cleanupStreamAccumulator(requestID)
		}
		return false, nil
	}

	if err := plugin.addStreamChunk(requestID, chunk); err != nil {
		return false, fmt.Errorf("failed to add stream chunk: %w", err)
	}

	if !isFinalChunk {
		return false, nil
	}

	// Gate final processing so it runs exactly once even if multiple chunks
	// race here (shouldn't happen in practice but cheap insurance).
	accumulator.mu.Lock()
	alreadyComplete := accumulator.IsComplete
	if !alreadyComplete {
		accumulator.IsComplete = true
	}
	accumulator.mu.Unlock()

	return !alreadyComplete, nil
}

// parseStreamChunks parses stream_chunks data from the various shapes
// different vector store drivers hand back (Weaviate's JSON-decoded
// []interface{}, typed []string, or Redis's JSON-encoded string) into a
// flat []string of per-chunk JSON payloads.
//
// Non-string elements in the []interface{} case are dropped with a warning
// rather than failing the whole replay — partial cache hits are better than
// no hit at all.
func (plugin *Plugin) parseStreamChunks(streamData interface{}) ([]string, error) {
	if streamData == nil {
		return nil, fmt.Errorf("stream data is nil")
	}

	switch v := streamData.(type) {
	case []string:
		return v, nil
	case []interface{}:
		result := make([]string, 0, len(v))
		for i, item := range v {
			s, ok := item.(string)
			if !ok {
				plugin.logger.Warn("Stream chunk %d is not a string (got %T), skipping", i, item)
				continue
			}
			result = append(result, s)
		}
		return result, nil
	case string:
		// Redis: stream_chunks stored as a JSON-encoded array of strings.
		var stringArray []string
		if err := json.Unmarshal([]byte(v), &stringArray); err != nil {
			return nil, fmt.Errorf("failed to parse JSON string: %w", err)
		}
		return stringArray, nil
	default:
		return nil, fmt.Errorf("unsupported stream data type: %T", streamData)
	}
}

// getInputForCaching extracts request input for hashing/embedding without
// normalization. For Chat/Responses requests, system messages are filtered
// out when ExcludeSystemPrompt is enabled — that path returns a fresh slice;
// otherwise the original slice is returned by reference (no allocation).
// Other request types always return the underlying input directly.
//
// The slice for Chat/Responses is memoized on state so attachment extraction,
// embedding text extraction, and the history-threshold check reuse the same
// slice instead of re-walking on each call. State may be nil (tests /
// pre-state callers), in which case nothing is cached.
func (plugin *Plugin) getInputForCaching(state *cacheState, req *schemas.BifrostRequest) interface{} {
	if state != nil && state.FilteredInput != nil {
		return state.FilteredInput
	}
	excludeSystem := plugin.config.ExcludeSystemPrompt != nil && *plugin.config.ExcludeSystemPrompt
	var out interface{}
	switch req.RequestType {
	case schemas.TextCompletionRequest, schemas.TextCompletionStreamRequest:
		out = req.TextCompletionRequest.Input
	case schemas.ChatCompletionRequest, schemas.ChatCompletionStreamRequest:
		out = filterChatMessages(req.ChatRequest.Input, excludeSystem)
	case schemas.ResponsesRequest, schemas.ResponsesStreamRequest, schemas.WebSocketResponsesRequest:
		out = filterResponsesMessages(req.ResponsesRequest.Input, excludeSystem)
	case schemas.SpeechRequest, schemas.SpeechStreamRequest:
		out = req.SpeechRequest.Input.Input
	case schemas.EmbeddingRequest:
		out = req.EmbeddingRequest.Input
	case schemas.TranscriptionRequest, schemas.TranscriptionStreamRequest:
		out = req.TranscriptionRequest.Input
	case schemas.ImageGenerationRequest, schemas.ImageGenerationStreamRequest:
		out = req.ImageGenerationRequest.Input
	default:
		return nil
	}
	if state != nil {
		state.FilteredInput = out
	}
	return out
}

// filterChatMessages returns msgs unchanged when excludeSystem is false.
// Otherwise, returns a copy with system messages dropped.
func filterChatMessages(msgs []schemas.ChatMessage, excludeSystem bool) []schemas.ChatMessage {
	if !excludeSystem {
		return msgs
	}
	out := make([]schemas.ChatMessage, 0, len(msgs))
	for _, m := range msgs {
		if m.Role == schemas.ChatMessageRoleSystem {
			continue
		}
		out = append(out, m)
	}
	return out
}

// filterResponsesMessages returns msgs unchanged when excludeSystem is false.
// Otherwise, returns a copy with system messages dropped.
func filterResponsesMessages(msgs []schemas.ResponsesMessage, excludeSystem bool) []schemas.ResponsesMessage {
	if !excludeSystem {
		return msgs
	}
	out := make([]schemas.ResponsesMessage, 0, len(msgs))
	for _, m := range msgs {
		if m.Role != nil && *m.Role == schemas.ResponsesInputMessageRoleSystem {
			continue
		}
		out = append(out, m)
	}
	return out
}

// getNormalizedInputForCaching returns a copy of req.Input with text fields
// lowercased + trimmed, suitable for hashing/embedding. System messages are
// dropped when ExcludeSystemPrompt is enabled.
//
// Allocation strategy: the original request must never be mutated, but the
// returned value only needs to round-trip through json.Marshal — it's hashed,
// not stored. So we shallow-copy each message struct and rewrite Content
// (the only field we normalize), sharing all other pointer fields with the
// original. This avoids the per-call message-graph deep copy that
// schemas.DeepCopy*Message would otherwise do.
func (plugin *Plugin) getNormalizedInputForCaching(req *schemas.BifrostRequest) interface{} {
	excludeSystem := plugin.config.ExcludeSystemPrompt != nil && *plugin.config.ExcludeSystemPrompt
	switch req.RequestType {
	case schemas.TextCompletionRequest, schemas.TextCompletionStreamRequest:
		input := req.TextCompletionRequest.Input
		out := schemas.TextCompletionInput{}
		if input.PromptStr != nil {
			ns := normalizeText(*input.PromptStr)
			out.PromptStr = &ns
		} else if len(input.PromptArray) > 0 {
			arr := make([]string, len(input.PromptArray))
			for i, p := range input.PromptArray {
				arr[i] = normalizeText(p)
			}
			out.PromptArray = arr
		}
		return out
	case schemas.ChatCompletionRequest, schemas.ChatCompletionStreamRequest:
		originalMessages := req.ChatRequest.Input
		normalizedMessages := make([]schemas.ChatMessage, 0, len(originalMessages))
		for _, msg := range originalMessages {
			if excludeSystem && msg.Role == schemas.ChatMessageRoleSystem {
				continue
			}
			normalizedMessages = append(normalizedMessages, normalizeChatMessage(msg))
		}
		return normalizedMessages
	case schemas.ResponsesRequest, schemas.ResponsesStreamRequest, schemas.WebSocketResponsesRequest:
		originalMessages := req.ResponsesRequest.Input
		normalizedMessages := make([]schemas.ResponsesMessage, 0, len(originalMessages))
		for _, msg := range originalMessages {
			if excludeSystem && msg.Role != nil && *msg.Role == schemas.ResponsesInputMessageRoleSystem {
				continue
			}
			normalizedMessages = append(normalizedMessages, normalizeResponsesMessage(msg))
		}
		return normalizedMessages
	case schemas.SpeechRequest, schemas.SpeechStreamRequest:
		return normalizeText(req.SpeechRequest.Input.Input)
	case schemas.EmbeddingRequest:
		// Deep copy contents and normalize text parts; non-text parts are
		// copied as-is so multimodal inputs participate in cache hashing.
		src := req.EmbeddingRequest.Input
		copiedItems := make([]schemas.EmbeddingInputItem, len(src))
		for i, item := range src {
			copiedContent := make(schemas.EmbeddingContent, len(item.Content))
			for j, part := range item.Content {
				copied := part
				if part.Type == schemas.EmbeddingContentPartTypeText && part.Text != nil {
					normalized := normalizeText(*part.Text)
					copied.Text = &normalized
				}
				copiedContent[j] = copied
			}
			// Per-item params change the vector, so they belong in the hash.
			copiedItems[i] = schemas.EmbeddingInputItem{Content: copiedContent, Params: item.Params}
		}
		return copiedItems
	case schemas.TranscriptionRequest, schemas.TranscriptionStreamRequest:
		return req.TranscriptionRequest.Input
	case schemas.ImageGenerationRequest, schemas.ImageGenerationStreamRequest:
		if req.ImageGenerationRequest != nil && req.ImageGenerationRequest.Input != nil {
			return &schemas.ImageGenerationInput{
				Prompt: normalizeText(req.ImageGenerationRequest.Input.Prompt),
			}
		}
		return nil
	default:
		return nil
	}
}

// normalizeChatMessage returns a shallow copy of msg with its Content
// rewritten so text fields are lowercased + trimmed. Other pointer fields
// (ToolCalls, Annotations, ChatToolMessage, ChatAssistantMessage) are
// aliased — safe because we don't mutate them.
func normalizeChatMessage(msg schemas.ChatMessage) schemas.ChatMessage {
	out := msg
	if msg.Content == nil {
		return out
	}
	nc := *msg.Content
	if msg.Content.ContentStr != nil {
		ns := normalizeText(*msg.Content.ContentStr)
		nc.ContentStr = &ns
	} else if msg.Content.ContentBlocks != nil {
		blocks := make([]schemas.ChatContentBlock, len(msg.Content.ContentBlocks))
		for i, b := range msg.Content.ContentBlocks {
			blocks[i] = b
			if b.Text != nil {
				nt := normalizeText(*b.Text)
				blocks[i].Text = &nt
			}
		}
		nc.ContentBlocks = blocks
	}
	out.Content = &nc
	return out
}

// normalizeResponsesMessage mirrors normalizeChatMessage for the Responses API.
// The item ID is dropped when the item is identified without it: inbound converters
// (e.g. Anthropic tool_use / assistant history) mint a fresh random ID per request,
// so hashing it would make identical requests miss. An ID they recovered is the
// provider's own and the same on every replay, so it stays.
func normalizeResponsesMessage(msg schemas.ResponsesMessage) schemas.ResponsesMessage {
	out := msg
	if !msg.RecoveredID && responsesItemIdentifiedWithoutID(msg) {
		out.ID = nil
	}
	if msg.Content == nil {
		return out
	}
	nc := *msg.Content
	if msg.Content.ContentStr != nil {
		ns := normalizeText(*msg.Content.ContentStr)
		nc.ContentStr = &ns
	} else if msg.Content.ContentBlocks != nil {
		blocks := make([]schemas.ResponsesMessageContentBlock, len(msg.Content.ContentBlocks))
		for i, b := range msg.Content.ContentBlocks {
			blocks[i] = b
			if b.Text != nil {
				nt := normalizeText(*b.Text)
				blocks[i].Text = &nt
			}
		}
		nc.ContentBlocks = blocks
	}
	out.Content = &nc
	return out
}

// responsesItemIdentifiedWithoutID reports whether msg carries a payload or call_id
// that tells it apart from other items. Items sent by ID alone (item_reference, a
// stored image_generation_call) do not: their ID is what the provider resolves. Nor
// does a reasoning summary, which only outlines the reasoning stored under the ID.
func responsesItemIdentifiedWithoutID(msg schemas.ResponsesMessage) bool {
	if content := msg.Content; content != nil && (content.ContentStr != nil || len(content.ContentBlocks) > 0) {
		return true
	}
	if msg.ResponsesReasoning != nil && msg.ResponsesReasoning.EncryptedContent != nil {
		return true
	}
	tool := msg.ResponsesToolMessage
	if tool == nil {
		return false
	}
	if tool.CallID != nil {
		return true
	}
	return tool.ResponsesCodeInterpreterToolCall != nil && tool.ResponsesCodeInterpreterToolCall.Code != nil
}

// extractChatParametersToMetadata extracts Chat API parameters into metadata map.
func (plugin *Plugin) extractChatParametersToMetadata(params *schemas.ChatParameters, metadata map[string]interface{}) {
	if params.ToolChoice != nil {
		if params.ToolChoice.ChatToolChoiceStr != nil {
			metadata["tool_choice"] = *params.ToolChoice.ChatToolChoiceStr
		} else if params.ToolChoice.ChatToolChoiceStruct != nil && params.ToolChoice.ChatToolChoiceStruct.Function != nil && params.ToolChoice.ChatToolChoiceStruct.Function.Name != "" {
			metadata["tool_choice"] = params.ToolChoice.ChatToolChoiceStruct.Function.Name
		}
	}
	putIfSet(metadata, "temperature", params.Temperature)
	putIfSet(metadata, "top_p", params.TopP)
	putIfSet(metadata, "max_tokens", params.MaxCompletionTokens)
	putSortedSetIfNonEmpty(metadata, "stop_sequences", params.Stop)
	putIfSet(metadata, "presence_penalty", params.PresencePenalty)
	putIfSet(metadata, "frequency_penalty", params.FrequencyPenalty)
	putIfSet(metadata, "parallel_tool_calls", params.ParallelToolCalls)
	putIfSet(metadata, "user", params.User)
	putIfSet(metadata, "logit_bias", params.LogitBias)
	putIfSet(metadata, "logprobs", params.LogProbs)
	putSortedSetIfNonEmpty(metadata, "modalities", params.Modalities)
	putIfSet(metadata, "audio", params.Audio)
	putIfSet(metadata, "n", params.N)
	putIfSet(metadata, "top_k", params.TopK)
	putIfSet(metadata, "prompt_cache_key", params.PromptCacheKey)
	putPromptCacheOptions(metadata, params.PromptCacheOptions)
	if params.Reasoning != nil {
		putIfSet(metadata, "reasoning_enabled", params.Reasoning.Enabled)
		putIfSet(metadata, "reasoning_effort", params.Reasoning.Effort)
		putIfSet(metadata, "reasoning_max_tokens", params.Reasoning.MaxTokens)
		putIfSet(metadata, "reasoning_summary", params.Reasoning.Summary)
		putIfSet(metadata, "reasoning_display", params.Reasoning.Display)
		putIfSet(metadata, "reasoning_mode", params.Reasoning.Mode)
		putIfSet(metadata, "reasoning_type", params.Reasoning.Type)
	}
	putIfSet(metadata, "web_search_options", params.WebSearchOptions)
	putIfSet(metadata, "container", params.Container)
	if len(params.MCPServers) > 0 {
		// MCP servers are an order-insensitive set, hashed once like tools. On a
		// marshal error the raw servers go in instead, so hashMap fails the same
		// way and the request skips the cache rather than sharing an entry.
		if mcpServersHash, err := hashSortedSet(params.MCPServers, func(s schemas.ChatMCPServer) string {
			return s.Name
		}); err != nil {
			metadata["mcp_servers"] = params.MCPServers
		} else if mcpServersHash != "" {
			metadata["mcp_servers_hash"] = mcpServersHash
		}
	}
	if params.ResponseFormat != nil {
		// ResponseFormat is a struct pointer that callers expect to round-trip
		// through JSON; store the pointer directly so MarshalDeeplySorted walks it.
		metadata["response_format"] = params.ResponseFormat
	}
	putIfSet(metadata, "safety_identifier", params.SafetyIdentifier)
	putIfSet(metadata, "seed", params.Seed)
	putIfSet(metadata, "service_tier", params.ServiceTier)
	putIfSet(metadata, "store", params.Store)
	putIfSet(metadata, "top_logprobs", params.TopLogProbs)
	putIfSet(metadata, "verbosity", params.Verbosity)
	copyExtraParams(metadata, params.ExtraParams)
	if len(params.Tools) > 0 {
		// Tools are an order-insensitive set; producer-side ordering (notably
		// MCP's randomized map iteration) must not perturb the request hash.
		if toolsHash, err := hashSortedSet(params.Tools, func(t schemas.ChatTool) string {
			if t.Function == nil {
				return ""
			}
			return t.Function.Name
		}); err != nil {
			plugin.logger.Warn("Failed to marshal tools for metadata: %v", err)
		} else if toolsHash != "" {
			metadata["tools_hash"] = toolsHash
		}
	}
}

// extractResponsesParametersToMetadata extracts Responses API parameters into metadata map.
func (plugin *Plugin) extractResponsesParametersToMetadata(params *schemas.ResponsesParameters, metadata map[string]interface{}) {
	if params.ToolChoice != nil {
		if params.ToolChoice.ResponsesToolChoiceStr != nil {
			metadata["tool_choice"] = *params.ToolChoice.ResponsesToolChoiceStr
		} else if params.ToolChoice.ResponsesToolChoiceStruct != nil && params.ToolChoice.ResponsesToolChoiceStruct.Name != nil {
			metadata["tool_choice"] = *params.ToolChoice.ResponsesToolChoiceStruct.Name
		}
	}
	putIfSet(metadata, "temperature", params.Temperature)
	putIfSet(metadata, "top_p", params.TopP)
	putIfSet(metadata, "max_tokens", params.MaxOutputTokens)
	putIfSet(metadata, "parallel_tool_calls", params.ParallelToolCalls)
	putIfSet(metadata, "background", params.Background)
	if params.Conversation != nil {
		if params.Conversation.ResponsesResponseConversationStr != nil {
			metadata["conversation"] = *params.Conversation.ResponsesResponseConversationStr
		} else if params.Conversation.ResponsesResponseConversationStruct != nil {
			metadata["conversation"] = params.Conversation.ResponsesResponseConversationStruct.ID
		}
	}
	putSortedSetIfNonEmpty(metadata, "include", params.Include)
	putIfSet(metadata, "instructions", params.Instructions)
	putIfSet(metadata, "max_tool_calls", params.MaxToolCalls)
	putIfSet(metadata, "previous_response_id", params.PreviousResponseID)
	putIfSet(metadata, "prompt_cache_key", params.PromptCacheKey)
	putPromptCacheOptions(metadata, params.PromptCacheOptions)
	if params.Reasoning != nil {
		putIfSet(metadata, "reasoning_effort", params.Reasoning.Effort)
		putIfSet(metadata, "reasoning_max_tokens", params.Reasoning.MaxTokens)
		putIfSet(metadata, "reasoning_summary", params.Reasoning.Summary)
		putIfSet(metadata, "reasoning_mode", params.Reasoning.Mode)
		putIfSet(metadata, "reasoning_context", params.Reasoning.Context)
		putIfSet(metadata, "reasoning_type", params.Reasoning.Type)
	}
	putIfSet(metadata, "safety_identifier", params.SafetyIdentifier)
	putIfSet(metadata, "service_tier", params.ServiceTier)
	putIfSet(metadata, "store", params.Store)
	if params.Text != nil {
		putIfSet(metadata, "text_verbosity", params.Text.Verbosity)
		if params.Text.Format != nil {
			// A JSON schema can be large, so it is marshaled once into a hash here
			// instead of being walked again by both the params and request hashes.
			// On a marshal error the raw format goes in instead, so hashMap fails the
			// same way and the request skips the cache rather than sharing an entry.
			if formatHash, err := hashExactSorted(params.Text.Format); err != nil {
				metadata["text_format"] = params.Text.Format
			} else {
				metadata["text_format_hash"] = formatHash
			}
		}
	}
	putIfSet(metadata, "top_logprobs", params.TopLogProbs)
	putIfSet(metadata, "truncation", params.Truncation)
	copyExtraParams(metadata, params.ExtraParams)
	if len(params.Tools) > 0 {
		// Tools are an order-insensitive set; producer-side ordering (notably
		// MCP's randomized map iteration) must not perturb the request hash.
		if toolsHash, err := hashSortedSet(params.Tools, func(t schemas.ResponsesTool) string {
			if t.Name == nil {
				return ""
			}
			return *t.Name
		}); err != nil {
			plugin.logger.Warn("Failed to marshal tools for metadata: %v", err)
		} else if toolsHash != "" {
			metadata["tools_hash"] = toolsHash
		}
	}
}

// extractTextCompletionParametersToMetadata extracts Text Completion parameters into metadata map.
func (plugin *Plugin) extractTextCompletionParametersToMetadata(params *schemas.TextCompletionParameters, metadata map[string]interface{}) {
	putIfSet(metadata, "temperature", params.Temperature)
	putIfSet(metadata, "top_p", params.TopP)
	putIfSet(metadata, "max_tokens", params.MaxTokens)
	putSortedSetIfNonEmpty(metadata, "stop_sequences", params.Stop)
	putIfSet(metadata, "presence_penalty", params.PresencePenalty)
	putIfSet(metadata, "frequency_penalty", params.FrequencyPenalty)
	putIfSet(metadata, "user", params.User)
	putIfSet(metadata, "best_of", params.BestOf)
	putIfSet(metadata, "echo", params.Echo)
	putIfSet(metadata, "logit_bias", params.LogitBias)
	putIfSet(metadata, "logprobs", params.LogProbs)
	putIfSet(metadata, "n", params.N)
	putIfSet(metadata, "seed", params.Seed)
	putIfSet(metadata, "suffix", params.Suffix)
	copyExtraParams(metadata, params.ExtraParams)
}

// extractSpeechParametersToMetadata extracts Speech parameters into metadata map.
func (plugin *Plugin) extractSpeechParametersToMetadata(params *schemas.SpeechParameters, metadata map[string]interface{}) {
	if params == nil {
		return
	}
	putIfSet(metadata, "speed", params.Speed)
	if params.ResponseFormat != "" {
		metadata["response_format"] = params.ResponseFormat
	}
	if params.Instructions != "" {
		metadata["instructions"] = params.Instructions
	}
	putIfSet(metadata, "voice", params.VoiceConfig.Voice)
	if len(params.VoiceConfig.MultiVoiceConfig) > 0 {
		flattenedVC := make([]string, len(params.VoiceConfig.MultiVoiceConfig))
		for i, vc := range params.VoiceConfig.MultiVoiceConfig {
			flattenedVC[i] = fmt.Sprintf("%s:%s", vc.Speaker, vc.Voice)
		}
		metadata["multi_voice_count"] = flattenedVC
	}
	if len(params.PronunciationDictionaryLocators) > 0 {
		if hash, err := hashSortedSet(params.PronunciationDictionaryLocators, func(l schemas.SpeechPronunciationDictionaryLocator) string {
			return l.PronunciationDictionaryID
		}); err != nil {
			plugin.logger.Warn("Failed to marshal pronunciation_dictionary_locators for metadata: %v", err)
		} else if hash != "" {
			metadata["pronunciation_dictionary_locators_hash"] = hash
		}
	}
	copyExtraParams(metadata, params.ExtraParams)
}

// extractEmbeddingParametersToMetadata extracts Embedding parameters into metadata map.
func (plugin *Plugin) extractEmbeddingParametersToMetadata(params *schemas.EmbeddingParameters, metadata map[string]interface{}) {
	putIfSet(metadata, "encoding_format", params.EncodingFormat)
	putIfSet(metadata, "dimensions", params.Dimensions)
	putIfSet(metadata, "task_type", params.TaskType)
	putIfSet(metadata, "title", params.Title)
	putIfSet(metadata, "auto_truncate", params.AutoTruncate)
	copyExtraParams(metadata, params.ExtraParams)
}

// extractTranscriptionParametersToMetadata extracts Transcription parameters into metadata map.
func (plugin *Plugin) extractTranscriptionParametersToMetadata(params *schemas.TranscriptionParameters, metadata map[string]interface{}) {
	putIfSet(metadata, "language", params.Language)
	putIfSet(metadata, "response_format", params.ResponseFormat)
	putIfSet(metadata, "prompt", params.Prompt)
	putIfSet(metadata, "file_format", params.Format)
	putSortedSetIfNonEmpty(metadata, "timestamp_granularities", params.TimestampGranularities)
	putSortedSetIfNonEmpty(metadata, "include", params.Include)
	if len(params.AdditionalFormats) > 0 {
		if hash, err := hashSortedSet(params.AdditionalFormats, func(f schemas.TranscriptionAdditionalFormat) string {
			return string(f.Format)
		}); err != nil {
			plugin.logger.Warn("Failed to marshal additional_formats for metadata: %v", err)
		} else if hash != "" {
			metadata["additional_formats_hash"] = hash
		}
	}
	copyExtraParams(metadata, params.ExtraParams)
}

// extractImageGenerationParametersToMetadata extracts Image Generation parameters into metadata map.
func (plugin *Plugin) extractImageGenerationParametersToMetadata(params *schemas.ImageGenerationParameters, metadata map[string]interface{}) {
	if params == nil {
		return
	}
	putIfSet(metadata, "n", params.N)
	putIfSet(metadata, "background", params.Background)
	putIfSet(metadata, "moderation", params.Moderation)
	putIfSet(metadata, "partial_images", params.PartialImages)
	putIfSet(metadata, "size", params.Size)
	putIfSet(metadata, "quality", params.Quality)
	putIfSet(metadata, "output_compression", params.OutputCompression)
	putIfSet(metadata, "output_format", params.OutputFormat)
	putIfSet(metadata, "style", params.Style)
	putIfSet(metadata, "response_format", params.ResponseFormat)
	putIfSet(metadata, "seed", params.Seed)
	putIfSet(metadata, "negative_prompt", params.NegativePrompt)
	putIfSet(metadata, "num_inference_steps", params.NumInferenceSteps)
	putIfSet(metadata, "user", params.User)
	if len(params.InputImages) > 0 {
		metadata["input_images"] = params.InputImages
	}
	copyExtraParams(metadata, params.ExtraParams)
}

// isConversationHistoryThresholdExceeded returns true when the request's
// conversation history is longer than ConversationHistoryThreshold. Long
// histories are unlikely to repeat and unlikely to be semantically similar
// to other requests, so caching them mostly bloats the store; PreLLMHook
// uses this to skip caching such requests entirely.
func (plugin *Plugin) isConversationHistoryThresholdExceeded(state *cacheState, req *schemas.BifrostRequest) bool {
	switch {
	case req.ChatRequest != nil:
		input, ok := plugin.getInputForCaching(state, req).([]schemas.ChatMessage)
		if !ok {
			return false
		}
		return len(input) > plugin.config.ConversationHistoryThreshold
	case req.ResponsesRequest != nil:
		input, ok := plugin.getInputForCaching(state, req).([]schemas.ResponsesMessage)
		if !ok {
			return false
		}
		return len(input) > plugin.config.ConversationHistoryThreshold
	default:
		return false
	}
}
