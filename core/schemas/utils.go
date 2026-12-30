package schemas

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode"
)

// Ptr creates a pointer to any value.
// This is a helper function for creating pointers to values.
func Ptr[T any](v T) *T {
	return &v
}

// letters is the hex alphabet GetRandomString draws from.
const letters = "abcdef0123456789"

// GetRandomString generates a random hex string of the given length.
// Uses rand/v2 (seedless, per-thread): the old per-call time-seeded source cost
// ~7µs per call and could mint identical strings for same-tick calls.
func GetRandomString(length int) string {
	if length <= 0 {
		return ""
	}
	b := make([]byte, length)
	for i := range b {
		b[i] = letters[rand.IntN(len(letters))]
	}
	return string(b)
}

// SecretVarAsString returns the wire form used when serializing *SecretVar as a string.
func SecretVarAsString(e *SecretVar) string {
	if e == nil {
		return ""
	}
	if e.IsFromSecret() {
		return e.ref
	}
	return e.GetValue()
}

// NewSecretVarMap wraps each value of a string map in a SecretVar via NewSecretVar.
func NewSecretVarMap(values map[string]string) map[string]SecretVar {
	if values == nil {
		return nil
	}
	out := make(map[string]SecretVar, len(values))
	for name, value := range values {
		out[name] = *NewSecretVar(value)
	}
	return out
}

// knownProvidersMu protects concurrent access to knownProviders.
var knownProvidersMu sync.RWMutex

// knownProviders is a set of all known provider strings for O(1) lookup.
// Built once from StandardProviders at package init time, and dynamically
// updated when custom providers are added or removed.
// Used by ParseModelString to distinguish real provider prefixes (e.g. "openai/gpt-4o")
// from model namespace prefixes (e.g. "meta-llama/Llama-3.1-8B").
var knownProviders = func() map[string]bool {
	m := make(map[string]bool, len(StandardProviders))
	for _, p := range StandardProviders {
		m[string(p)] = true
	}
	return m
}()

// RegisterKnownProvider adds a provider to the known providers set.
// This allows ParseModelString to correctly parse model strings with
// custom provider prefixes (e.g., "my-custom-provider/gpt-4").
func RegisterKnownProvider(provider ModelProvider) {
	knownProvidersMu.Lock()
	defer knownProvidersMu.Unlock()
	knownProviders[string(provider)] = true
}

// UnregisterKnownProvider removes a custom provider from the known providers set.
// Standard providers cannot be unregistered.
func UnregisterKnownProvider(provider ModelProvider) {
	for _, p := range StandardProviders {
		if p == provider {
			return // Don't unregister standard providers
		}
	}
	knownProvidersMu.Lock()
	defer knownProvidersMu.Unlock()
	delete(knownProviders, string(provider))
}

// IsKnownProvider checks if a provider string is known.
func IsKnownProvider(provider string) bool {
	knownProvidersMu.RLock()
	defer knownProvidersMu.RUnlock()
	return knownProviders[provider]
}

// ParseModelString extracts provider and model from a model string.
// For model strings like "anthropic/claude", it returns ("anthropic", "claude").
// For model strings like "claude", it returns ("", "claude").
// Only splits on "/" when the prefix is a known Bifrost provider, so model
// namespaces like "meta-llama/Llama-3.1-8B" are preserved as-is.
func ParseModelString(model string, defaultProvider ModelProvider) (ModelProvider, string) {
	if provider, bare, ok := strings.Cut(model, "/"); ok && IsKnownProvider(provider) {
		return ModelProvider(provider), bare
	}
	return defaultProvider, model
}

// IsAllDigitsASCII checks if a string contains only ASCII digits (0-9).
func IsAllDigitsASCII(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// ParseFallbacks parses a slice of strings into a slice of Fallback structs
func ParseFallbacks(fallbacks []string) []Fallback {
	if len(fallbacks) == 0 {
		return nil
	}
	parsedFallbacks := make([]Fallback, 0, len(fallbacks))
	for _, fallback := range fallbacks {
		if fallback == "" {
			continue
		}
		fallbackProvider, fallbackModel := ParseModelString(fallback, "")
		if fallbackProvider != "" && fallbackModel != "" {
			parsedFallbacks = append(parsedFallbacks, Fallback{Provider: fallbackProvider, Model: fallbackModel})
		}
	}
	return parsedFallbacks
}

//* IMAGE UTILS *//

// dataURIRegex is a precompiled regex for matching data URI format patterns.
// It matches patterns like: data:image/png;base64,iVBORw0KGgo...
// Group 1 is the header (media type plus any parameters, e.g. ";charset=utf-8;base64"),
// group 2 the payload.
var dataURIRegex = regexp.MustCompile(`^data:([^,]*),([\s\S]+)$`)

// base64Regex is a precompiled regex for matching base64 strings.
// It matches strings containing only valid base64 characters with optional padding.
var base64Regex = regexp.MustCompile(`^[A-Za-z0-9+/]*={0,2}$`)

// fileExtensionToMediaType maps common image file extensions to their corresponding media types.
// This map is used to infer media types from file extensions in URLs.
var fileExtensionToMediaType = map[string]string{
	".jpg":  "image/jpeg",
	".jpeg": "image/jpeg",
	".png":  "image/png",
	".gif":  "image/gif",
	".webp": "image/webp",
	".svg":  "image/svg+xml",
	".bmp":  "image/bmp",
}

// ImageContentType represents the type of image content
type ImageContentType string

const (
	ImageContentTypeBase64 ImageContentType = "base64"
	ImageContentTypeURL    ImageContentType = "url"
)

// URLTypeInfo contains extracted information about a URL
type URLTypeInfo struct {
	Type                 ImageContentType
	MediaType            *string
	DataURLWithoutPrefix *string // URL without the prefix (eg data:image/png;base64,iVBORw0KGgo...)
}

// defaultImageURLSchemes is the historical allowlist enforced by SanitizeImageURL.
// Provider-specific code paths that need to accept additional schemes (e.g. Vertex's
// gs://) must use SanitizeImageURLWithAllowedSchemes with an explicit list.
var defaultImageURLSchemes = []string{"http", "https"}

// SanitizeImageURL sanitizes and normalizes an image URL.
// It handles both data URLs and regular URLs, accepting only http/https for non-data
// URLs. Callers that need to accept provider-specific schemes (e.g. gs://) must use
// SanitizeImageURLWithAllowedSchemes.
func SanitizeImageURL(rawURL string) (string, error) {
	return sanitizeImageURL(rawURL, defaultImageURLSchemes)
}

// SanitizeImageURLWithAllowedSchemes sanitizes and normalizes an image URL, then
// validates regular URL schemes against the target provider's allowlist. Passing an
// empty list is treated as "no non-data URL is acceptable" — call SanitizeImageURL
// if you want the default http/https policy.
func SanitizeImageURLWithAllowedSchemes(rawURL string, allowedSchemes ...string) (string, error) {
	return sanitizeImageURL(rawURL, allowedSchemes)
}

func sanitizeImageURL(rawURL string, allowedSchemes []string) (string, error) {
	if rawURL == "" {
		return rawURL, fmt.Errorf("URL cannot be empty")
	}

	// Trim whitespace
	rawURL = strings.TrimSpace(rawURL)

	// Check if it's already a proper data URL
	if strings.HasPrefix(rawURL, "data:") {
		// Validate data URL format
		if _, _, _, ok := ParseDataURL(rawURL); !ok {
			return rawURL, fmt.Errorf("invalid data URL format")
		}
		return rawURL, nil
	}

	// Check if it looks like raw base64 image data
	if isLikelyBase64(rawURL) {
		// Detect the image type from the base64 data
		mediaType := detectImageTypeFromBase64(rawURL)

		// Remove any whitespace/newlines from base64 data
		cleanBase64 := strings.ReplaceAll(strings.ReplaceAll(rawURL, "\n", ""), " ", "")

		// Create proper data URL
		return fmt.Sprintf("data:%s;base64,%s", mediaType, cleanBase64), nil
	}

	// Parse as regular URL
	parsedURL, err := url.Parse(rawURL)
	if err != nil {
		return rawURL, fmt.Errorf("invalid URL format: %w", err)
	}

	if parsedURL.Scheme == "" {
		return rawURL, fmt.Errorf("URL must have a valid scheme")
	}

	if len(allowedSchemes) == 0 {
		return rawURL, fmt.Errorf("URL scheme %q is not allowed: no schemes permitted", parsedURL.Scheme)
	}
	allowed := false
	for _, scheme := range allowedSchemes {
		if strings.EqualFold(parsedURL.Scheme, scheme) {
			allowed = true
			break
		}
	}
	if !allowed {
		return rawURL, fmt.Errorf("URL scheme %q is not allowed; expected one of: %s", parsedURL.Scheme, strings.Join(allowedSchemes, ", "))
	}

	// Validate host
	if parsedURL.Host == "" {
		return rawURL, fmt.Errorf("URL must have a valid host")
	}

	return parsedURL.String(), nil
}

// ExtractURLTypeInfo extracts type and media type information from a sanitized URL.
// For data URLs, it parses the media type and encoding.
// For regular URLs, it attempts to infer the media type from the file extension.
func ExtractURLTypeInfo(sanitizedURL string) URLTypeInfo {
	if strings.HasPrefix(sanitizedURL, "data:") {
		return extractDataURLInfo(sanitizedURL)
	}
	return extractRegularURLInfo(sanitizedURL)
}

// ParseDataURL splits a data URL (data:[<mediatype>][;<param>=<value>][;base64],<data>)
// into its media type, base64 flag and payload. Media type parameters such as
// ";charset=utf-8" are dropped from mediaType and the payload is returned as-is
// (still base64-encoded when isBase64 is true, percent-encoded otherwise).
// ok is false when the input is not a data URL carrying both a media type and a payload.
func ParseDataURL(dataURL string) (mediaType string, isBase64 bool, payload string, ok bool) {
	matches := dataURIRegex.FindStringSubmatch(dataURL)
	if len(matches) != 3 {
		return "", false, "", false
	}

	segments := strings.Split(matches[1], ";")
	mediaType = strings.ToLower(strings.TrimSpace(segments[0]))
	if mediaType == "" {
		return "", false, "", false
	}
	for _, segment := range segments[1:] {
		if strings.EqualFold(strings.TrimSpace(segment), "base64") {
			isBase64 = true
		}
	}

	return mediaType, isBase64, matches[2], true
}

// extractDataURLInfo extracts information from a data URL
func extractDataURLInfo(dataURL string) URLTypeInfo {
	mediaType, isBase64, payload, ok := ParseDataURL(dataURL)
	if !ok {
		return URLTypeInfo{Type: ImageContentTypeBase64}
	}

	dataURLWithoutPrefix := dataURL
	if isBase64 {
		dataURLWithoutPrefix = payload
	}

	info := URLTypeInfo{
		MediaType:            &mediaType,
		DataURLWithoutPrefix: &dataURLWithoutPrefix,
	}

	if isBase64 {
		info.Type = ImageContentTypeBase64
	} else {
		info.Type = ImageContentTypeURL // Non-base64 data URL
	}

	return info
}

// extractRegularURLInfo extracts information from a regular HTTP/HTTPS URL
func extractRegularURLInfo(regularURL string) URLTypeInfo {
	info := URLTypeInfo{
		Type: ImageContentTypeURL,
	}

	// Try to infer media type from file extension
	parsedURL, err := url.Parse(regularURL)
	if err != nil {
		return info
	}

	path := strings.ToLower(parsedURL.Path)

	// Check for known file extensions using the map
	for ext, mediaType := range fileExtensionToMediaType {
		if strings.HasSuffix(path, ext) {
			info.MediaType = &mediaType
			break
		}
	}
	// For URLs without recognizable extensions, MediaType remains nil

	return info
}

// detectImageTypeFromBase64 detects the image type from base64 data by examining the header bytes
func detectImageTypeFromBase64(base64Data string) string {
	// Remove any whitespace or newlines
	cleanData := strings.ReplaceAll(strings.ReplaceAll(base64Data, "\n", ""), " ", "")

	// Check common image format signatures in base64
	switch {
	case strings.HasPrefix(cleanData, "/9j/") || strings.HasPrefix(cleanData, "/9k/"):
		// JPEG images typically start with /9j/ or /9k/ in base64 (FFD8 in hex)
		return "image/jpeg"
	case strings.HasPrefix(cleanData, "iVBORw0KGgo"):
		// PNG images start with iVBORw0KGgo in base64 (89504E470D0A1A0A in hex)
		return "image/png"
	case strings.HasPrefix(cleanData, "R0lGOD"):
		// GIF images start with R0lGOD in base64 (474946 in hex)
		return "image/gif"
	case strings.HasPrefix(cleanData, "Qk"):
		// BMP images start with Qk in base64 (424D in hex)
		return "image/bmp"
	case strings.HasPrefix(cleanData, "UklGR") && len(cleanData) >= 16 && cleanData[12:16] == "V0VC":
		// WebP images start with RIFF header (UklGR in base64) and have WEBP signature at offset 8-11 (V0VC in base64)
		return "image/webp"
	case strings.HasPrefix(cleanData, "PHN2Zy") || strings.HasPrefix(cleanData, "PD94bW"):
		// SVG images often start with <svg or <?xml in base64
		return "image/svg+xml"
	default:
		// Default to JPEG for unknown formats
		return "image/jpeg"
	}
}

// isLikelyBase64 checks if a string looks like base64 data
func isLikelyBase64(s string) bool {
	// Remove whitespace for checking
	cleanData := strings.ReplaceAll(strings.ReplaceAll(s, "\n", ""), " ", "")

	// Check if it contains only base64 characters using pre-compiled regex
	return base64Regex.MatchString(cleanData)
}

// JsonifyInput converts an interface{} to a JSON string
func JsonifyInput(input interface{}) string {
	if input == nil {
		return "{}"
	}
	jsonString, err := MarshalString(input)
	if err != nil {
		return "{}"
	}
	return jsonString
}

//* SAFE EXTRACTION UTILITIES *//

// SafeExtractString safely extracts a string value from an interface{} with type checking
func SafeExtractString(value interface{}) (string, bool) {
	if value == nil {
		return "", false
	}
	switch v := value.(type) {
	case string:
		return v, true
	case *string:
		if v != nil {
			return *v, true
		}
		return "", false
	case json.Number:
		return string(v), true
	default:
		return "", false
	}
}

// SafeExtractInt safely extracts an int value from an interface{} with type checking
func SafeExtractInt(value interface{}) (int, bool) {
	if value == nil {
		return 0, false
	}
	switch v := value.(type) {
	case int:
		return v, true
	case int8:
		return int(v), true
	case int16:
		return int(v), true
	case int32:
		return int(v), true
	case int64:
		return int(v), true
	case uint:
		return int(v), true
	case uint8:
		return int(v), true
	case uint16:
		return int(v), true
	case uint32:
		return int(v), true
	case uint64:
		return int(v), true
	case float32:
		return int(v), true
	case float64:
		return int(v), true
	case json.Number:
		if intVal, err := v.Int64(); err == nil {
			return int(intVal), true
		}
		return 0, false
	case string:
		if intVal, err := strconv.Atoi(v); err == nil {
			return intVal, true
		}
		return 0, false
	default:
		return 0, false
	}
}

// SafeExtractFloat64 safely extracts a float64 value from an interface{} with type checking
func SafeExtractFloat64(value interface{}) (float64, bool) {
	if value == nil {
		return 0, false
	}
	switch v := value.(type) {
	case float64:
		return v, true
	case float32:
		return float64(v), true
	case int:
		return float64(v), true
	case int8:
		return float64(v), true
	case int16:
		return float64(v), true
	case int32:
		return float64(v), true
	case int64:
		return float64(v), true
	case uint:
		return float64(v), true
	case uint8:
		return float64(v), true
	case uint16:
		return float64(v), true
	case uint32:
		return float64(v), true
	case uint64:
		return float64(v), true
	case json.Number:
		if floatVal, err := v.Float64(); err == nil {
			return floatVal, true
		}
		return 0, false
	case string:
		if floatVal, err := strconv.ParseFloat(v, 64); err == nil {
			return floatVal, true
		}
		return 0, false
	default:
		return 0, false
	}
}

// SafeExtractBool safely extracts a bool value from an interface{} with type checking
func SafeExtractBool(value interface{}) (bool, bool) {
	if value == nil {
		return false, false
	}
	switch v := value.(type) {
	case bool:
		return v, true
	case *bool:
		if v != nil {
			return *v, true
		}
		return false, false
	case string:
		if boolVal, err := strconv.ParseBool(v); err == nil {
			return boolVal, true
		}
		return false, false
	case int:
		return v != 0, true
	case int8:
		return v != 0, true
	case int16:
		return v != 0, true
	case int32:
		return v != 0, true
	case int64:
		return v != 0, true
	case uint:
		return v != 0, true
	case uint8:
		return v != 0, true
	case uint16:
		return v != 0, true
	case uint32:
		return v != 0, true
	case uint64:
		return v != 0, true
	case float32:
		return v != 0, true
	case float64:
		return v != 0, true
	default:
		return false, false
	}
}

// SafeExtractStringSlice safely extracts a []string value from an interface{} with type checking
func SafeExtractStringSlice(value interface{}) ([]string, bool) {
	if value == nil {
		return nil, false
	}
	switch v := value.(type) {
	case []string:
		return v, true
	case []interface{}:
		var result []string
		for _, item := range v {
			if str, ok := SafeExtractString(item); ok {
				result = append(result, str)
			} else {
				return nil, false // If any item is not a string, fail
			}
		}
		return result, true
	case []*string:
		var result []string
		for _, item := range v {
			if item != nil {
				result = append(result, *item)
			}
		}
		return result, true
	default:
		return nil, false
	}
}

// SafeExtractStringPointer safely extracts a *string value from an interface{} with type checking
func SafeExtractStringPointer(value interface{}) (*string, bool) {
	if value == nil {
		return nil, false
	}
	switch v := value.(type) {
	case *string:
		return v, true
	case string:
		return &v, true
	case json.Number:
		str := string(v)
		return &str, true
	default:
		return nil, false
	}
}

// SafeExtractIntPointer safely extracts an *int value from an interface{} with type checking
func SafeExtractIntPointer(value interface{}) (*int, bool) {
	if value == nil {
		return nil, false
	}
	if intVal, ok := SafeExtractInt(value); ok {
		return &intVal, true
	}
	return nil, false
}

// SafeExtractFloat64Pointer safely extracts a *float64 value from an interface{} with type checking
func SafeExtractFloat64Pointer(value interface{}) (*float64, bool) {
	if value == nil {
		return nil, false
	}
	if floatVal, ok := SafeExtractFloat64(value); ok {
		return &floatVal, true
	}
	return nil, false
}

// SafeExtractBoolPointer safely extracts a *bool value from an interface{} with type checking
func SafeExtractBoolPointer(value interface{}) (*bool, bool) {
	if value == nil {
		return nil, false
	}
	if boolVal, ok := SafeExtractBool(value); ok {
		return &boolVal, true
	}
	return nil, false
}

// SafeExtractFromMap safely extracts a value from a map[string]interface{} with type checking
func SafeExtractFromMap(m map[string]interface{}, key string) (interface{}, bool) {
	if m == nil {
		return nil, false
	}
	value, exists := m[key]
	return value, exists
}

// SafeExtractStringMap safely extracts a map[string]string from an interface{} with type checking.
// Handles both direct map[string]string and JSON-deserialized map[string]interface{} cases.
func SafeExtractStringMap(value interface{}) (map[string]string, bool) {
	if value == nil {
		return nil, false
	}
	switch v := value.(type) {
	case map[string]string:
		return v, true
	case map[string]interface{}:
		result := make(map[string]string, len(v))
		for key, val := range v {
			if str, ok := SafeExtractString(val); ok {
				result[key] = str
			} else {
				return nil, false
			}
		}
		return result, true
	default:
		return nil, false
	}
}

func SafeExtractOrderedMap(value interface{}) (*OrderedMap, bool) {
	if value == nil {
		return nil, false
	}
	switch v := value.(type) {
	case map[string]interface{}:
		mapped := OrderedMapFromMap(v)
		if mapped != nil {
			return mapped, true
		}
		return nil, false
	case *map[string]interface{}:
		if v != nil {
			mapped := OrderedMapFromMap(*v)
			if mapped != nil {
				return mapped, true
			}
		}
		return nil, false
	case *OrderedMap:
		if v != nil {
			return v, true
		}
		return nil, false
	case OrderedMap:
		return &v, true
	case json.RawMessage:
		// Schemas forwarded verbatim are carried as raw JSON; decode on demand,
		// preserving the key order of the document.
		//
		// The object-shape check comes first because OrderedMap.UnmarshalJSON accepts the
		// null literal by design -- it clears the map and returns no error. Without this,
		// a null raw schema decoded "successfully" into an empty map and reported ok, so
		// callers treating ok as "a schema was present" got an empty one rather than a miss.
		if strings.TrimSpace(string(v)) == "" || strings.TrimSpace(string(v))[0] != '{' {
			return nil, false
		}
		decoded := NewOrderedMap()
		if err := decoded.UnmarshalJSON(v); err != nil {
			return nil, false
		}
		return decoded, true
	}
	return nil, false
}

// GET DEEP COPY UNTIL

func DeepCopy(in interface{}) interface{} {
	var out interface{}
	b, err := json.Marshal(in)
	if err != nil {
		return in
	}
	if err = json.Unmarshal(b, &out); err != nil {
		return in
	}
	return out
}

// DeepCopyChatMessage creates a deep copy of a ChatMessage
// to prevent shared data mutation between different plugin accumulators
func DeepCopyChatMessage(original ChatMessage) ChatMessage {
	copy := ChatMessage{}

	// Copy primitive fields
	if original.Name != nil {
		copyName := *original.Name
		copy.Name = &copyName
	}

	copy.Role = original.Role

	// Deep copy Content if present
	if original.Content != nil {
		copy.Content = &ChatMessageContent{}

		if original.Content.ContentStr != nil {
			copyContentStr := *original.Content.ContentStr
			copy.Content.ContentStr = &copyContentStr
		}

		if original.Content.ContentBlocks != nil {
			copy.Content.ContentBlocks = make([]ChatContentBlock, len(original.Content.ContentBlocks))
			for i, block := range original.Content.ContentBlocks {
				copy.Content.ContentBlocks[i] = deepCopyChatContentBlock(block)
			}
		}
	}

	// Deep copy ChatToolMessage if present
	if original.ChatToolMessage != nil {
		copy.ChatToolMessage = &ChatToolMessage{}
		if original.ChatToolMessage.ToolCallID != nil {
			copyToolCallID := *original.ChatToolMessage.ToolCallID
			copy.ChatToolMessage.ToolCallID = &copyToolCallID
		}
	}

	// Deep copy ChatAssistantMessage if present
	if original.ChatAssistantMessage != nil {
		copy.ChatAssistantMessage = &ChatAssistantMessage{}

		if original.ChatAssistantMessage.Refusal != nil {
			copyRefusal := *original.ChatAssistantMessage.Refusal
			copy.ChatAssistantMessage.Refusal = &copyRefusal
		}
		if len(original.ChatAssistantMessage.Context) > 0 {
			copy.ChatAssistantMessage.Context = append(json.RawMessage(nil), original.ChatAssistantMessage.Context...)
		}

		// Deep copy Annotations
		if original.ChatAssistantMessage.Annotations != nil {
			copy.ChatAssistantMessage.Annotations = make([]ChatAssistantMessageAnnotation, len(original.ChatAssistantMessage.Annotations))
			for i, annotation := range original.ChatAssistantMessage.Annotations {
				copyAnnotation := ChatAssistantMessageAnnotation{
					Type: annotation.Type,
					URLCitation: ChatAssistantMessageAnnotationCitation{
						StartIndex: annotation.URLCitation.StartIndex,
						EndIndex:   annotation.URLCitation.EndIndex,
						Title:      annotation.URLCitation.Title,
					},
				}
				if annotation.URLCitation.URL != nil {
					copyURL := *annotation.URLCitation.URL
					copyAnnotation.URLCitation.URL = &copyURL
				}
				if annotation.URLCitation.Text != nil {
					copyText := *annotation.URLCitation.Text
					copyAnnotation.URLCitation.Text = &copyText
				}
				if annotation.URLCitation.Sources != nil {
					copySources := *annotation.URLCitation.Sources
					copyAnnotation.URLCitation.Sources = &copySources
				}
				if annotation.URLCitation.Type != nil {
					copyType := *annotation.URLCitation.Type
					copyAnnotation.URLCitation.Type = &copyType
				}
				copy.ChatAssistantMessage.Annotations[i] = copyAnnotation
			}
		}

		// Deep copy ToolCalls
		if original.ChatAssistantMessage.ToolCalls != nil {
			copy.ChatAssistantMessage.ToolCalls = make([]ChatAssistantMessageToolCall, len(original.ChatAssistantMessage.ToolCalls))
			for i, toolCall := range original.ChatAssistantMessage.ToolCalls {
				copyToolCall := ChatAssistantMessageToolCall{
					Index: toolCall.Index,
					Function: ChatAssistantMessageToolCallFunction{
						Arguments: toolCall.Function.Arguments,
					},
				}
				if toolCall.Type != nil {
					copyType := *toolCall.Type
					copyToolCall.Type = &copyType
				}
				if toolCall.ID != nil {
					copyID := *toolCall.ID
					copyToolCall.ID = &copyID
				}
				if toolCall.Function.Name != nil {
					copyName := *toolCall.Function.Name
					copyToolCall.Function.Name = &copyName
				}
				if toolCall.Custom != nil {
					copyCustom := *toolCall.Custom
					if toolCall.Custom.Name != nil {
						copyCustom.Name = Ptr(*toolCall.Custom.Name)
					}
					copyToolCall.Custom = &copyCustom
				}
				if len(toolCall.ExtraContent) > 0 {
					copyToolCall.ExtraContent = append(json.RawMessage(nil), toolCall.ExtraContent...)
				}
				copy.ChatAssistantMessage.ToolCalls[i] = copyToolCall
			}
		}
	}

	return copy
}

// deepCopyChatContentBlock creates a deep copy of a ChatContentBlock
func deepCopyChatContentBlock(original ChatContentBlock) ChatContentBlock {
	copy := ChatContentBlock{
		Type: original.Type,
	}

	if original.Text != nil {
		copyText := *original.Text
		copy.Text = &copyText
	}

	if original.Refusal != nil {
		copyRefusal := *original.Refusal
		copy.Refusal = &copyRefusal
	}

	if original.ImageURLStruct != nil {
		copyImage := ChatInputImage{
			URL: original.ImageURLStruct.URL,
		}
		if original.ImageURLStruct.FileID != nil {
			copyFileID := *original.ImageURLStruct.FileID
			copyImage.FileID = &copyFileID
		}
		if original.ImageURLStruct.Detail != nil {
			copyDetail := *original.ImageURLStruct.Detail
			copyImage.Detail = &copyDetail
		}
		copy.ImageURLStruct = &copyImage
	}

	if original.InputAudio != nil {
		copyAudio := ChatInputAudio{
			Data: original.InputAudio.Data,
		}
		if original.InputAudio.Format != nil {
			copyFormat := *original.InputAudio.Format
			copyAudio.Format = &copyFormat
		}
		copy.InputAudio = &copyAudio
	}

	if original.File != nil {
		copyFile := ChatInputFile{}
		copyFile.FileContent = bytes.Clone(original.File.FileContent)
		if original.File.FileData != nil {
			copyFileData := *original.File.FileData
			copyFile.FileData = &copyFileData
		}
		if original.File.FileID != nil {
			copyFileID := *original.File.FileID
			copyFile.FileID = &copyFileID
		}
		if original.File.Filename != nil {
			copyFilename := *original.File.Filename
			copyFile.Filename = &copyFilename
		}
		copy.File = &copyFile
	}

	// The guard marker is replayed to Bedrock verbatim; copy the qualifiers slice so the
	// two blocks never share backing storage.
	if original.GuardContent != nil {
		copyGuardContent := &GuardContent{}
		if original.GuardContent.Qualifiers != nil {
			copyGuardContent.Qualifiers = append([]string(nil), original.GuardContent.Qualifiers...)
		}
		copy.GuardContent = copyGuardContent
	}

	// Deep copy CacheControl if present
	if original.CacheControl != nil {
		copyCacheControl := &CacheControl{Type: original.CacheControl.Type}
		if original.CacheControl.TTL != nil {
			copyTTL := *original.CacheControl.TTL
			copyCacheControl.TTL = &copyTTL
		}
		if original.CacheControl.Scope != nil {
			copyScope := *original.CacheControl.Scope
			copyCacheControl.Scope = &copyScope
		}
		copy.CacheControl = copyCacheControl
	}

	// Deep copy Citations.
	if original.Citations != nil {
		copyCitations := &Citations{}
		if original.Citations.Enabled != nil {
			copyEnabled := *original.Citations.Enabled
			copyCitations.Enabled = &copyEnabled
		}
		copy.Citations = copyCitations
	}

	// Deep copy PromptCacheBreakpoint.
	if original.PromptCacheBreakpoint != nil {
		copyPromptCacheBreakpoint := &PromptCacheBreakpoint{}
		if original.PromptCacheBreakpoint.Mode != nil {
			copyMode := *original.PromptCacheBreakpoint.Mode
			copyPromptCacheBreakpoint.Mode = &copyMode
		}
		if original.PromptCacheBreakpoint.TTL != nil {
			copyTTL := *original.PromptCacheBreakpoint.TTL
			copyPromptCacheBreakpoint.TTL = &copyTTL
		}
		copy.PromptCacheBreakpoint = copyPromptCacheBreakpoint
	}

	// Deep copy CachePoint.
	if original.CachePoint != nil {
		copyCachePoint := &CachePoint{Type: original.CachePoint.Type}
		if original.CachePoint.TTL != nil {
			copyTTL := *original.CachePoint.TTL
			copyCachePoint.TTL = &copyTTL
		}
		copy.CachePoint = copyCachePoint
	}

	return copy
}

// DeepCopyChatTool creates a deep copy of a ChatTool
// to prevent shared data mutation between different plugin accumulators
func DeepCopyChatTool(original ChatTool) ChatTool {
	copyTool := ChatTool{
		Type: original.Type,
		// Anthropic server tools (shape 3) carry their identity at the top level:
		// Name for computer/text_editor/bash/memory/web_* tools, MCPServerName for
		// mcp_toolset. Copying these is required or the cloned request loses the
		// tool's identity (e.g. Bedrock rejects a server tool with no name).
		Name:          original.Name,
		MCPServerName: original.MCPServerName,
	}

	// Deep copy Function if present
	if original.Function != nil {
		copyTool.Function = &ChatToolFunction{
			Name: original.Function.Name,
		}

		if original.Function.Description != nil {
			copyDescription := *original.Function.Description
			copyTool.Function.Description = &copyDescription
		}

		if original.Function.Parameters != nil {
			copyTool.Function.Parameters = DeepCopyToolFunctionParameters(original.Function.Parameters)
		}

		if original.Function.Strict != nil {
			copyStrict := *original.Function.Strict
			copyTool.Function.Strict = &copyStrict
		}
	}

	// Deep copy Annotations if present
	if original.Annotations != nil {
		copyAnnotations := &MCPToolAnnotations{
			Title: original.Annotations.Title,
		}
		if original.Annotations.ReadOnlyHint != nil {
			v := *original.Annotations.ReadOnlyHint
			copyAnnotations.ReadOnlyHint = &v
		}
		if original.Annotations.DestructiveHint != nil {
			v := *original.Annotations.DestructiveHint
			copyAnnotations.DestructiveHint = &v
		}
		if original.Annotations.IdempotentHint != nil {
			v := *original.Annotations.IdempotentHint
			copyAnnotations.IdempotentHint = &v
		}
		if original.Annotations.OpenWorldHint != nil {
			v := *original.Annotations.OpenWorldHint
			copyAnnotations.OpenWorldHint = &v
		}
		copyTool.Annotations = copyAnnotations
	}

	if original.MCP != nil {
		copyTool.MCP = original.MCP.Clone()
	}

	// Deep copy Custom if present
	if original.Custom != nil {
		copyTool.Custom = &ChatToolCustom{Name: original.Custom.Name}
		if original.Custom.Description != nil {
			copyTool.Custom.Description = Ptr(*original.Custom.Description)
		}

		if original.Custom.Format != nil {
			copyFormat := &ChatToolCustomFormat{
				Type: original.Custom.Format.Type,
			}

			if original.Custom.Format.Grammar != nil {
				copyGrammar := &ChatToolCustomGrammarFormat{
					Definition: original.Custom.Format.Grammar.Definition,
					Syntax:     original.Custom.Format.Grammar.Syntax,
				}
				copyFormat.Grammar = copyGrammar
			}

			copyTool.Custom.Format = copyFormat
		}
	}

	// Deep copy CacheControl if present
	if original.CacheControl != nil {
		copyCacheControl := &CacheControl{
			Type: original.CacheControl.Type,
		}

		if original.CacheControl.TTL != nil {
			copyTTL := *original.CacheControl.TTL
			copyCacheControl.TTL = &copyTTL
		}

		copyTool.CacheControl = copyCacheControl
	}

	// Anthropic-native per-tool flags (promoted to the neutral layer).
	if original.DeferLoading != nil {
		v := *original.DeferLoading
		copyTool.DeferLoading = &v
	}
	if original.AllowedCallers != nil {
		copyTool.AllowedCallers = append([]string(nil), original.AllowedCallers...)
	}
	if original.InputExamples != nil {
		copyTool.InputExamples = make([]ChatToolInputExample, len(original.InputExamples))
		for i, ex := range original.InputExamples {
			copyEx := ChatToolInputExample{}
			if ex.Input != nil {
				copyEx.Input = append(json.RawMessage(nil), ex.Input...)
			}
			if ex.Description != nil {
				d := *ex.Description
				copyEx.Description = &d
			}
			copyTool.InputExamples[i] = copyEx
		}
	}
	if original.EagerInputStreaming != nil {
		v := *original.EagerInputStreaming
		copyTool.EagerInputStreaming = &v
	}

	// web_search_* and web_fetch_* variant fields.
	if original.MaxUses != nil {
		v := *original.MaxUses
		copyTool.MaxUses = &v
	}
	if original.AllowedDomains != nil {
		copyTool.AllowedDomains = append([]string(nil), original.AllowedDomains...)
	}
	if original.BlockedDomains != nil {
		copyTool.BlockedDomains = append([]string(nil), original.BlockedDomains...)
	}
	if original.UserLocation != nil {
		copyLoc := &ChatToolUserLocation{}
		if original.UserLocation.Type != nil {
			v := *original.UserLocation.Type
			copyLoc.Type = &v
		}
		if original.UserLocation.City != nil {
			v := *original.UserLocation.City
			copyLoc.City = &v
		}
		if original.UserLocation.Region != nil {
			v := *original.UserLocation.Region
			copyLoc.Region = &v
		}
		if original.UserLocation.Country != nil {
			v := *original.UserLocation.Country
			copyLoc.Country = &v
		}
		if original.UserLocation.Timezone != nil {
			v := *original.UserLocation.Timezone
			copyLoc.Timezone = &v
		}
		copyTool.UserLocation = copyLoc
	}

	// web_fetch_* only.
	if original.MaxContentTokens != nil {
		v := *original.MaxContentTokens
		copyTool.MaxContentTokens = &v
	}
	if original.Citations != nil {
		copyCitations := &ChatToolCitationsConfig{}
		if original.Citations.Enabled != nil {
			v := *original.Citations.Enabled
			copyCitations.Enabled = &v
		}
		copyTool.Citations = copyCitations
	}
	if original.UseCache != nil {
		v := *original.UseCache
		copyTool.UseCache = &v
	}

	// computer_* variant fields.
	if original.DisplayWidthPx != nil {
		v := *original.DisplayWidthPx
		copyTool.DisplayWidthPx = &v
	}
	if original.DisplayHeightPx != nil {
		v := *original.DisplayHeightPx
		copyTool.DisplayHeightPx = &v
	}
	if original.DisplayNumber != nil {
		v := *original.DisplayNumber
		copyTool.DisplayNumber = &v
	}
	if original.EnableZoom != nil {
		v := *original.EnableZoom
		copyTool.EnableZoom = &v
	}

	// text_editor_* variant field.
	if original.MaxCharacters != nil {
		v := *original.MaxCharacters
		copyTool.MaxCharacters = &v
	}

	// mcp_toolset variant fields (MCPServerName is copied in the literal above).
	if original.DefaultConfig != nil {
		copyTool.DefaultConfig = deepCopyChatMCPToolsetConfig(original.DefaultConfig)
	}
	if original.Configs != nil {
		copyTool.Configs = make(map[string]*ChatMCPToolsetConfig, len(original.Configs))
		for k, v := range original.Configs {
			copyTool.Configs[k] = deepCopyChatMCPToolsetConfig(v)
		}
	}

	return copyTool
}

// deepCopyChatMCPToolsetConfig creates a deep copy of a ChatMCPToolsetConfig
// (mcp_toolset default/per-server config), or returns nil if the input is nil.
func deepCopyChatMCPToolsetConfig(original *ChatMCPToolsetConfig) *ChatMCPToolsetConfig {
	if original == nil {
		return nil
	}
	copyConfig := &ChatMCPToolsetConfig{}
	if original.Enabled != nil {
		v := *original.Enabled
		copyConfig.Enabled = &v
	}
	if original.DeferLoading != nil {
		v := *original.DeferLoading
		copyConfig.DeferLoading = &v
	}
	return copyConfig
}

// DeepCopyToolFunctionParameters creates a deep copy of ToolFunctionParameters,
// preserving all JSON Schema fields so references and validation metadata are
// not dropped during tool cloning.
func DeepCopyToolFunctionParameters(original *ToolFunctionParameters) *ToolFunctionParameters {
	if original == nil {
		return nil
	}

	copyParams := &ToolFunctionParameters{
		Type:                original.Type,
		keyOrder:            JSONKeyOrder{keys: append([]string(nil), original.keyOrder.keys...)},
		explicitEmptyObject: original.explicitEmptyObject,
	}

	if original.Description != nil {
		copyParamDesc := *original.Description
		copyParams.Description = &copyParamDesc
	}
	if original.Required != nil {
		copyParams.Required = append(make([]string, 0, len(original.Required)), original.Required...)
	}
	if original.Properties != nil {
		copyParams.Properties = deepCopyOrderedMap(original.Properties)
	}
	if original.AdditionalProperties != nil {
		copyAdditionalProps := AdditionalPropertiesStruct{}
		if original.AdditionalProperties.AdditionalPropertiesBool != nil {
			b := *original.AdditionalProperties.AdditionalPropertiesBool
			copyAdditionalProps.AdditionalPropertiesBool = &b
		}
		if original.AdditionalProperties.AdditionalPropertiesMap != nil {
			copyAdditionalProps.AdditionalPropertiesMap = deepCopyOrderedMap(original.AdditionalProperties.AdditionalPropertiesMap)
		}
		copyParams.AdditionalProperties = &copyAdditionalProps
	}
	if original.Enum != nil {
		copyParams.Enum = append([]string(nil), original.Enum...)
	}
	if original.Defs != nil {
		copyParams.Defs = deepCopyOrderedMap(original.Defs)
	}
	if original.Definitions != nil {
		copyParams.Definitions = deepCopyOrderedMap(original.Definitions)
	}
	if original.Ref != nil {
		ref := *original.Ref
		copyParams.Ref = &ref
	}
	if original.Items != nil {
		copyParams.Items = deepCopyOrderedMap(original.Items)
	}
	if original.MinItems != nil {
		minItems := *original.MinItems
		copyParams.MinItems = &minItems
	}
	if original.MaxItems != nil {
		maxItems := *original.MaxItems
		copyParams.MaxItems = &maxItems
	}
	copyParams.AnyOf = deepCopyOrderedMapSlice(original.AnyOf)
	copyParams.OneOf = deepCopyOrderedMapSlice(original.OneOf)
	copyParams.AllOf = deepCopyOrderedMapSlice(original.AllOf)
	if original.Format != nil {
		format := *original.Format
		copyParams.Format = &format
	}
	if original.Pattern != nil {
		pattern := *original.Pattern
		copyParams.Pattern = &pattern
	}
	if original.MinLength != nil {
		minLength := *original.MinLength
		copyParams.MinLength = &minLength
	}
	if original.MaxLength != nil {
		maxLength := *original.MaxLength
		copyParams.MaxLength = &maxLength
	}
	if original.Minimum != nil {
		minimum := *original.Minimum
		copyParams.Minimum = &minimum
	}
	if original.Maximum != nil {
		maximum := *original.Maximum
		copyParams.Maximum = &maximum
	}
	if original.Title != nil {
		title := *original.Title
		copyParams.Title = &title
	}
	copyParams.Default = DeepCopy(original.Default)
	if original.Nullable != nil {
		nullable := *original.Nullable
		copyParams.Nullable = &nullable
	}

	return copyParams
}

func deepCopyOrderedMap(original *OrderedMap) *OrderedMap {
	if original == nil {
		return nil
	}
	copyMap := NewOrderedMapWithCapacity(original.Len())
	original.Range(func(k string, v interface{}) bool {
		copyMap.Set(k, deepCopySchemaValue(v))
		return true
	})
	return copyMap
}

func deepCopyOrderedMapSlice(original []OrderedMap) []OrderedMap {
	if original == nil {
		return nil
	}
	copied := make([]OrderedMap, len(original))
	for i := range original {
		if copyMap := deepCopyOrderedMap(&original[i]); copyMap != nil {
			copied[i] = *copyMap
		}
	}
	return copied
}

func deepCopySchemaValue(original interface{}) interface{} {
	switch v := original.(type) {
	case *OrderedMap:
		return deepCopyOrderedMap(v)
	case OrderedMap:
		return deepCopyOrderedMap(&v)
	case map[string]interface{}:
		copied := make(map[string]interface{}, len(v))
		for key, value := range v {
			copied[key] = deepCopySchemaValue(value)
		}
		return copied
	case []interface{}:
		copied := make([]interface{}, len(v))
		for i, value := range v {
			copied[i] = deepCopySchemaValue(value)
		}
		return copied
	default:
		return DeepCopy(v)
	}
}

// deepCopyComputerToolCallAction copies a computer action, including its pointers and slices.
func deepCopyComputerToolCallAction(original ResponsesComputerToolCallAction) ResponsesComputerToolCallAction {
	copied := original
	copied.X = clonePtr(original.X)
	copied.Y = clonePtr(original.Y)
	copied.Button = clonePtr(original.Button)
	copied.ScrollX = clonePtr(original.ScrollX)
	copied.ScrollY = clonePtr(original.ScrollY)
	copied.Text = clonePtr(original.Text)
	if original.Path != nil {
		copied.Path = append([]ResponsesComputerToolCallActionPath(nil), original.Path...)
	}
	if original.Keys != nil {
		copied.Keys = append([]string(nil), original.Keys...)
	}
	if original.Region != nil {
		copied.Region = append([]int(nil), original.Region...)
	}
	return copied
}

func clonePtr[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// DeepCopyResponsesMessage creates a deep copy of a ResponsesMessage
// to prevent shared data mutation between different plugin accumulators
func DeepCopyResponsesMessage(original ResponsesMessage) ResponsesMessage {
	copy := ResponsesMessage{}

	if original.ID != nil {
		copyID := *original.ID
		copy.ID = &copyID
	}
	copy.RecoveredID = original.RecoveredID

	if original.Type != nil {
		copyType := *original.Type
		copy.Type = &copyType
	}

	if original.Status != nil {
		copyStatus := *original.Status
		copy.Status = &copyStatus
	}

	if original.Phase != nil {
		copy.Phase = new(string)
		*copy.Phase = *original.Phase
	}

	if original.Role != nil {
		copyRole := *original.Role
		copy.Role = &copyRole
	}
	if original.CacheControl != nil {
		copyCacheControl := &CacheControl{Type: original.CacheControl.Type}
		if original.CacheControl.TTL != nil {
			copyTTL := *original.CacheControl.TTL
			copyCacheControl.TTL = &copyTTL
		}
		if original.CacheControl.Scope != nil {
			copyScope := *original.CacheControl.Scope
			copyCacheControl.Scope = &copyScope
		}
		copy.CacheControl = copyCacheControl
	}

	// Deep copy Author and Recipient (multi-agent collab_tool_call items).
	// json.RawMessage is a []byte slice; copy the bytes so callers don't share
	// (and mutate) the underlying array.
	if original.Author != nil {
		copy.Author = append(json.RawMessage(nil), original.Author...)
	}
	if original.Recipient != nil {
		copy.Recipient = append(json.RawMessage(nil), original.Recipient...)
	}
	if original.ToolSearchOutputTools != nil {
		copy.ToolSearchOutputTools = append(json.RawMessage(nil), original.ToolSearchOutputTools...)
	}
	if original.AdditionalTools != nil {
		copy.AdditionalTools = append(json.RawMessage(nil), original.AdditionalTools...)
	}
	// Deep copy ProviderNativeParts.
	if original.ProviderNativeParts != nil {
		copy.ProviderNativeParts = append(json.RawMessage(nil), original.ProviderNativeParts...)
	}
	// Raw-preserved items re-marshal from these bytes; without them the copy
	// falls back to a field-by-field encode and loses the item's payload.
	if original.rawPreserved != nil {
		copy.rawPreserved = append([]byte(nil), original.rawPreserved...)
	}

	if original.Content != nil {
		copy.Content = &ResponsesMessageContent{}

		if original.Content.ContentStr != nil {
			copyContentStr := *original.Content.ContentStr
			copy.Content.ContentStr = &copyContentStr
		}

		if original.Content.ContentBlocks != nil {
			copy.Content.ContentBlocks = make([]ResponsesMessageContentBlock, len(original.Content.ContentBlocks))
			for i, block := range original.Content.ContentBlocks {
				copy.Content.ContentBlocks[i] = deepCopyResponsesMessageContentBlock(block)
			}
		}
	}

	// Deep copy ResponsesToolMessage if present (this is complex, using the existing pattern from streaming/responses.go)
	if original.ResponsesToolMessage != nil {
		copy.ResponsesToolMessage = &ResponsesToolMessage{}

		// Deep copy primitive fields
		if original.ResponsesToolMessage.CallID != nil {
			copyCallID := *original.ResponsesToolMessage.CallID
			copy.ResponsesToolMessage.CallID = &copyCallID
		}

		if original.ResponsesToolMessage.Name != nil {
			copyName := *original.ResponsesToolMessage.Name
			copy.ResponsesToolMessage.Name = &copyName
		}

		if original.ResponsesToolMessage.Arguments != nil {
			copyArguments := *original.ResponsesToolMessage.Arguments
			copy.ResponsesToolMessage.Arguments = &copyArguments
		}

		if original.ResponsesToolMessage.ResponsesCustomToolCall != nil {
			copyCustomToolCall := *original.ResponsesToolMessage.ResponsesCustomToolCall
			copy.ResponsesToolMessage.ResponsesCustomToolCall = &copyCustomToolCall
		}

		if original.ResponsesToolMessage.Namespace != nil {
			copyNamespace := *original.ResponsesToolMessage.Namespace
			copy.ResponsesToolMessage.Namespace = &copyNamespace
		}

		if original.ResponsesToolMessage.EncryptedFunctionArgs != nil {
			copy.ResponsesToolMessage.EncryptedFunctionArgs = new(slices.Clone(*original.ResponsesToolMessage.EncryptedFunctionArgs))
		}

		if original.ResponsesToolMessage.Execution != nil {
			copyExecution := *original.ResponsesToolMessage.Execution
			copy.ResponsesToolMessage.Execution = &copyExecution
		}

		if original.ResponsesToolMessage.Async != nil {
			copy.ResponsesToolMessage.Async = new(*original.ResponsesToolMessage.Async)
		}

		if original.ResponsesToolMessage.Error != nil {
			copyError := ResponsesToolMessageError{}
			if original.ResponsesToolMessage.Error.ResponsesToolMessageErrorStr != nil {
				copyErrorStr := *original.ResponsesToolMessage.Error.ResponsesToolMessageErrorStr
				copyError.ResponsesToolMessageErrorStr = &copyErrorStr
			}
			if original.ResponsesToolMessage.Error.ResponsesToolMessageErrorStruct != nil {
				copyErrorStruct := *original.ResponsesToolMessage.Error.ResponsesToolMessageErrorStruct
				if copyErrorStruct.Code != nil {
					copyCode := *copyErrorStruct.Code
					copyErrorStruct.Code = &copyCode
				}
				if copyErrorStruct.Message != nil {
					copyMessage := *copyErrorStruct.Message
					copyErrorStruct.Message = &copyMessage
				}
				copyErrorStruct.Content = append(json.RawMessage(nil), copyErrorStruct.Content...)
				copyError.ResponsesToolMessageErrorStruct = &copyErrorStruct
			}
			copy.ResponsesToolMessage.Error = &copyError
		}

		// Deep copy Output
		if original.ResponsesToolMessage.Output != nil {
			copy.ResponsesToolMessage.Output = &ResponsesToolMessageOutputStruct{}

			if original.ResponsesToolMessage.Output.ResponsesToolCallOutputStr != nil {
				copyStr := *original.ResponsesToolMessage.Output.ResponsesToolCallOutputStr
				copy.ResponsesToolMessage.Output.ResponsesToolCallOutputStr = &copyStr
			}

			if original.ResponsesToolMessage.Output.ResponsesFunctionToolCallOutputBlocks != nil {
				copy.ResponsesToolMessage.Output.ResponsesFunctionToolCallOutputBlocks = make([]ResponsesMessageContentBlock, len(original.ResponsesToolMessage.Output.ResponsesFunctionToolCallOutputBlocks))
				for i, block := range original.ResponsesToolMessage.Output.ResponsesFunctionToolCallOutputBlocks {
					copy.ResponsesToolMessage.Output.ResponsesFunctionToolCallOutputBlocks[i] = deepCopyResponsesMessageContentBlock(block)
				}
			}

			if original.ResponsesToolMessage.Output.ResponsesShellCallOutput != nil {
				copy.ResponsesToolMessage.Output.ResponsesShellCallOutput = deepCopyShellCallOutput(original.ResponsesToolMessage.Output.ResponsesShellCallOutput)
			}

			if original.ResponsesToolMessage.Output.ResponsesComputerToolCallOutput != nil {
				copyOutput := *original.ResponsesToolMessage.Output.ResponsesComputerToolCallOutput
				copy.ResponsesToolMessage.Output.ResponsesComputerToolCallOutput = &copyOutput
			}
		}

		// Deep copy Action
		if original.ResponsesToolMessage.Action != nil {
			copy.ResponsesToolMessage.Action = &ResponsesToolMessageActionStruct{}
			// Deep copy bare-string action.
			if original.ResponsesToolMessage.Action.ResponsesToolCallActionStr != nil {
				copyActionString := *original.ResponsesToolMessage.Action.ResponsesToolCallActionStr
				copy.ResponsesToolMessage.Action.ResponsesToolCallActionStr = &copyActionString
			}

			if original.ResponsesToolMessage.Action.ResponsesComputerToolCallAction != nil {
				copyAction := deepCopyComputerToolCallAction(*original.ResponsesToolMessage.Action.ResponsesComputerToolCallAction)
				copy.ResponsesToolMessage.Action.ResponsesComputerToolCallAction = &copyAction
			}

			if original.ResponsesToolMessage.Action.ResponsesWebSearchToolCallAction != nil {
				copyAction := *original.ResponsesToolMessage.Action.ResponsesWebSearchToolCallAction
				copy.ResponsesToolMessage.Action.ResponsesWebSearchToolCallAction = &copyAction
			}

			if original.ResponsesToolMessage.Action.ResponsesWebFetchToolCallAction != nil {
				copyAction := *original.ResponsesToolMessage.Action.ResponsesWebFetchToolCallAction
				copy.ResponsesToolMessage.Action.ResponsesWebFetchToolCallAction = &copyAction
			}

			if original.ResponsesToolMessage.Action.ResponsesLocalShellToolCallAction != nil {
				copyAction := *original.ResponsesToolMessage.Action.ResponsesLocalShellToolCallAction
				copy.ResponsesToolMessage.Action.ResponsesLocalShellToolCallAction = &copyAction
			}

			if original.ResponsesToolMessage.Action.ResponsesShellToolCallAction != nil {
				copyAction := *original.ResponsesToolMessage.Action.ResponsesShellToolCallAction
				copyAction.Commands = append([]string(nil), copyAction.Commands...)
				if copyAction.TimeoutMS != nil {
					timeoutMS := *copyAction.TimeoutMS
					copyAction.TimeoutMS = &timeoutMS
				}
				if copyAction.MaxOutputLength != nil {
					maxOutputLength := *copyAction.MaxOutputLength
					copyAction.MaxOutputLength = &maxOutputLength
				}
				copy.ResponsesToolMessage.Action.ResponsesShellToolCallAction = &copyAction
			}

			if original.ResponsesToolMessage.Action.ResponsesMCPApprovalRequestAction != nil {
				copyAction := *original.ResponsesToolMessage.Action.ResponsesMCPApprovalRequestAction
				copy.ResponsesToolMessage.Action.ResponsesMCPApprovalRequestAction = &copyAction
			}
		}

		if original.ResponsesToolMessage.Caller != nil {
			copyCaller := *original.ResponsesToolMessage.Caller
			if original.ResponsesToolMessage.Caller.ToolID != nil {
				copyToolID := *original.ResponsesToolMessage.Caller.ToolID
				copyCaller.ToolID = &copyToolID
			}
			copy.ResponsesToolMessage.Caller = &copyCaller
		}

		if original.ResponsesToolMessage.ItemCaller != nil {
			itemCaller := *original.ResponsesToolMessage.ItemCaller
			if original.ResponsesToolMessage.ItemCaller.CallerID != nil {
				callerID := *original.ResponsesToolMessage.ItemCaller.CallerID
				itemCaller.CallerID = &callerID
			}
			copy.ResponsesToolMessage.ItemCaller = &itemCaller
		}

		if original.ResponsesToolMessage.CreatedBy != nil {
			createdBy := *original.ResponsesToolMessage.CreatedBy
			copy.ResponsesToolMessage.CreatedBy = &createdBy
		}

		if original.ResponsesToolMessage.ResponsesShellCall != nil {
			copy.ResponsesToolMessage.ResponsesShellCall = deepCopyShellCall(original.ResponsesToolMessage.ResponsesShellCall)
		}

		if original.ResponsesToolMessage.ResponsesApplyPatchCall != nil {
			copy.ResponsesToolMessage.ResponsesApplyPatchCall = deepCopyApplyPatchCall(original.ResponsesToolMessage.ResponsesApplyPatchCall)
		}

		// Deep copy embedded tool call structs (simplified version - add more as needed)
		if original.ResponsesToolMessage.ResponsesFileSearchToolCall != nil {
			copyToolCall := *original.ResponsesToolMessage.ResponsesFileSearchToolCall
			// Deep copy Queries slice
			if copyToolCall.Queries != nil {
				copyToolCall.Queries = make([]string, len(copyToolCall.Queries))
				for i, query := range original.ResponsesToolMessage.ResponsesFileSearchToolCall.Queries {
					copyToolCall.Queries[i] = query
				}
			}
			copy.ResponsesToolMessage.ResponsesFileSearchToolCall = &copyToolCall
		}

		if original.ResponsesToolMessage.ResponsesWebFetchCall != nil {
			copyCall := *original.ResponsesToolMessage.ResponsesWebFetchCall
			if original.ResponsesToolMessage.ResponsesWebFetchCall.Document != nil {
				docCopy := *original.ResponsesToolMessage.ResponsesWebFetchCall.Document
				if original.ResponsesToolMessage.ResponsesWebFetchCall.Document.Source != nil {
					srcCopy := *original.ResponsesToolMessage.ResponsesWebFetchCall.Document.Source
					docCopy.Source = &srcCopy
				}
				if original.ResponsesToolMessage.ResponsesWebFetchCall.Document.Citations != nil {
					citationsCopy := *original.ResponsesToolMessage.ResponsesWebFetchCall.Document.Citations
					docCopy.Citations = &citationsCopy
				}
				copyCall.Document = &docCopy
			}
			copy.ResponsesToolMessage.ResponsesWebFetchCall = &copyCall
		}

		// Deep copy ResponsesComputerToolCall.
		if original.ResponsesToolMessage.ResponsesComputerToolCall != nil {
			copyToolCall := *original.ResponsesToolMessage.ResponsesComputerToolCall
			if original.ResponsesToolMessage.ResponsesComputerToolCall.PendingSafetyChecks != nil {
				copyToolCall.PendingSafetyChecks = append([]ResponsesComputerToolCallPendingSafetyCheck(nil), original.ResponsesToolMessage.ResponsesComputerToolCall.PendingSafetyChecks...)
			}
			if actions := original.ResponsesToolMessage.ResponsesComputerToolCall.Actions; actions != nil {
				copyToolCall.Actions = make([]ResponsesComputerToolCallAction, len(actions))
				for i := range actions {
					copyToolCall.Actions[i] = deepCopyComputerToolCallAction(actions[i])
				}
			}
			copy.ResponsesToolMessage.ResponsesComputerToolCall = &copyToolCall
		}

		// Deep copy ResponsesComputerToolCallOutput.
		if original.ResponsesToolMessage.ResponsesComputerToolCallOutput != nil {
			copyToolCallOutput := *original.ResponsesToolMessage.ResponsesComputerToolCallOutput
			if original.ResponsesToolMessage.ResponsesComputerToolCallOutput.AcknowledgedSafetyChecks != nil {
				copyToolCallOutput.AcknowledgedSafetyChecks = make([]ResponsesComputerToolCallAcknowledgedSafetyCheck, len(original.ResponsesToolMessage.ResponsesComputerToolCallOutput.AcknowledgedSafetyChecks))
				for i, safetyCheck := range original.ResponsesToolMessage.ResponsesComputerToolCallOutput.AcknowledgedSafetyChecks {
					copySafetyCheck := ResponsesComputerToolCallAcknowledgedSafetyCheck{ID: safetyCheck.ID}
					if safetyCheck.Code != nil {
						copyCode := *safetyCheck.Code
						copySafetyCheck.Code = &copyCode
					}
					if safetyCheck.Message != nil {
						copyMessage := *safetyCheck.Message
						copySafetyCheck.Message = &copyMessage
					}
					copyToolCallOutput.AcknowledgedSafetyChecks[i] = copySafetyCheck
				}
			}
			copy.ResponsesToolMessage.ResponsesComputerToolCallOutput = &copyToolCallOutput
		}

		// Deep copy ResponsesCodeInterpreterToolCall.
		if original.ResponsesToolMessage.ResponsesCodeInterpreterToolCall != nil {
			copyToolCall := *original.ResponsesToolMessage.ResponsesCodeInterpreterToolCall
			if original.ResponsesToolMessage.ResponsesCodeInterpreterToolCall.Code != nil {
				copyCode := *original.ResponsesToolMessage.ResponsesCodeInterpreterToolCall.Code
				copyToolCall.Code = &copyCode
			}
			if original.ResponsesToolMessage.ResponsesCodeInterpreterToolCall.Outputs != nil {
				copyToolCall.Outputs = make([]ResponsesCodeInterpreterOutput, len(original.ResponsesToolMessage.ResponsesCodeInterpreterToolCall.Outputs))
				for i, output := range original.ResponsesToolMessage.ResponsesCodeInterpreterToolCall.Outputs {
					copyOutput := ResponsesCodeInterpreterOutput{}
					if output.ResponsesCodeInterpreterOutputLogs != nil {
						copyLogs := *output.ResponsesCodeInterpreterOutputLogs
						copyOutput.ResponsesCodeInterpreterOutputLogs = &copyLogs
					}
					if output.ResponsesCodeInterpreterOutputImage != nil {
						copyImage := *output.ResponsesCodeInterpreterOutputImage
						copyOutput.ResponsesCodeInterpreterOutputImage = &copyImage
					}
					copyToolCall.Outputs[i] = copyOutput
				}
			}
			copy.ResponsesToolMessage.ResponsesCodeInterpreterToolCall = &copyToolCall
		}

		// Deep copy ServerLabel (shared by the MCP items).
		if original.ResponsesToolMessage.ServerLabel != nil {
			serverLabel := *original.ResponsesToolMessage.ServerLabel
			copy.ResponsesToolMessage.ServerLabel = &serverLabel
		}

		// Deep copy ResponsesImageGenerationCall.
		if original.ResponsesToolMessage.ResponsesImageGenerationCall != nil {
			copyToolCall := *original.ResponsesToolMessage.ResponsesImageGenerationCall
			if original.ResponsesToolMessage.ResponsesImageGenerationCall.Background != nil {
				copyBackground := *original.ResponsesToolMessage.ResponsesImageGenerationCall.Background
				copyToolCall.Background = &copyBackground
			}
			if original.ResponsesToolMessage.ResponsesImageGenerationCall.OutputFormat != nil {
				copyOutputFormat := *original.ResponsesToolMessage.ResponsesImageGenerationCall.OutputFormat
				copyToolCall.OutputFormat = &copyOutputFormat
			}
			if original.ResponsesToolMessage.ResponsesImageGenerationCall.Quality != nil {
				copyQuality := *original.ResponsesToolMessage.ResponsesImageGenerationCall.Quality
				copyToolCall.Quality = &copyQuality
			}
			if original.ResponsesToolMessage.ResponsesImageGenerationCall.RevisedPrompt != nil {
				copyRevisedPrompt := *original.ResponsesToolMessage.ResponsesImageGenerationCall.RevisedPrompt
				copyToolCall.RevisedPrompt = &copyRevisedPrompt
			}
			if original.ResponsesToolMessage.ResponsesImageGenerationCall.Size != nil {
				copySize := *original.ResponsesToolMessage.ResponsesImageGenerationCall.Size
				copyToolCall.Size = &copySize
			}
			copy.ResponsesToolMessage.ResponsesImageGenerationCall = &copyToolCall
		}

		// Deep copy ResponsesMCPListTools.
		if original.ResponsesToolMessage.ResponsesMCPListTools != nil {
			copyToolList := *original.ResponsesToolMessage.ResponsesMCPListTools
			if original.ResponsesToolMessage.ResponsesMCPListTools.Tools != nil {
				copyToolList.Tools = make([]ResponsesMCPTool, len(original.ResponsesToolMessage.ResponsesMCPListTools.Tools))
				for i, tool := range original.ResponsesToolMessage.ResponsesMCPListTools.Tools {
					copyTool := tool
					if tool.InputSchema != nil {
						copyTool.InputSchema = DeepCopy(tool.InputSchema).(map[string]any)
					}
					if tool.Description != nil {
						copyDescription := *tool.Description
						copyTool.Description = &copyDescription
					}
					if tool.Annotations != nil {
						var copyAnnotations map[string]any
						if *tool.Annotations != nil {
							copyAnnotations = DeepCopy(*tool.Annotations).(map[string]any)
						}
						copyTool.Annotations = &copyAnnotations
					}
					copyToolList.Tools[i] = copyTool
				}
			}
			copy.ResponsesToolMessage.ResponsesMCPListTools = &copyToolList
		}

		// Deep copy ResponsesMCPApprovalResponse.
		if original.ResponsesToolMessage.ResponsesMCPApprovalResponse != nil {
			copyApprovalResponse := *original.ResponsesToolMessage.ResponsesMCPApprovalResponse
			if original.ResponsesToolMessage.ResponsesMCPApprovalResponse.Reason != nil {
				copyReason := *original.ResponsesToolMessage.ResponsesMCPApprovalResponse.Reason
				copyApprovalResponse.Reason = &copyReason
			}
			copy.ResponsesToolMessage.ResponsesMCPApprovalResponse = &copyApprovalResponse
		}

		// Deep copy ResponsesAdvisorCall.
		if original.ResponsesToolMessage.ResponsesAdvisorCall != nil {
			copyAdvisorCall := *original.ResponsesToolMessage.ResponsesAdvisorCall
			if original.ResponsesToolMessage.ResponsesAdvisorCall.Text != nil {
				copyText := *original.ResponsesToolMessage.ResponsesAdvisorCall.Text
				copyAdvisorCall.Text = &copyText
			}
			if original.ResponsesToolMessage.ResponsesAdvisorCall.EncryptedContent != nil {
				copyEncryptedContent := *original.ResponsesToolMessage.ResponsesAdvisorCall.EncryptedContent
				copyAdvisorCall.EncryptedContent = &copyEncryptedContent
			}
			if original.ResponsesToolMessage.ResponsesAdvisorCall.ErrorCode != nil {
				copyErrorCode := *original.ResponsesToolMessage.ResponsesAdvisorCall.ErrorCode
				copyAdvisorCall.ErrorCode = &copyErrorCode
			}
			if original.ResponsesToolMessage.ResponsesAdvisorCall.StopReason != nil {
				copyStopReason := *original.ResponsesToolMessage.ResponsesAdvisorCall.StopReason
				copyAdvisorCall.StopReason = &copyStopReason
			}
			copy.ResponsesToolMessage.ResponsesAdvisorCall = &copyAdvisorCall
		}

		// Deep copy ResponsesToolSearchCall.
		if original.ResponsesToolMessage.ResponsesToolSearchCall != nil {
			copyToolSearchCall := *original.ResponsesToolMessage.ResponsesToolSearchCall
			copyToolSearchCall.ToolReferences = append([]string(nil), original.ResponsesToolMessage.ResponsesToolSearchCall.ToolReferences...)
			copy.ResponsesToolMessage.ResponsesToolSearchCall = &copyToolSearchCall
		}

		// Deep copy ResponsesCodeExecutionCall.
		if original.ResponsesToolMessage.ResponsesCodeExecutionCall != nil {
			copyCodeExecutionCall := *original.ResponsesToolMessage.ResponsesCodeExecutionCall
			if original.ResponsesToolMessage.ResponsesCodeExecutionCall.Input != nil {
				copyInput := *original.ResponsesToolMessage.ResponsesCodeExecutionCall.Input
				copyCodeExecutionCall.Input = &copyInput
			}
			if original.ResponsesToolMessage.ResponsesCodeExecutionCall.Stdout != nil {
				copyStdout := *original.ResponsesToolMessage.ResponsesCodeExecutionCall.Stdout
				copyCodeExecutionCall.Stdout = &copyStdout
			}
			if original.ResponsesToolMessage.ResponsesCodeExecutionCall.Stderr != nil {
				copyStderr := *original.ResponsesToolMessage.ResponsesCodeExecutionCall.Stderr
				copyCodeExecutionCall.Stderr = &copyStderr
			}
			if original.ResponsesToolMessage.ResponsesCodeExecutionCall.ReturnCode != nil {
				copyReturnCode := *original.ResponsesToolMessage.ResponsesCodeExecutionCall.ReturnCode
				copyCodeExecutionCall.ReturnCode = &copyReturnCode
			}
			if original.ResponsesToolMessage.ResponsesCodeExecutionCall.EncryptedStdout != nil {
				copyEncryptedStdout := *original.ResponsesToolMessage.ResponsesCodeExecutionCall.EncryptedStdout
				copyCodeExecutionCall.EncryptedStdout = &copyEncryptedStdout
			}
			if original.ResponsesToolMessage.ResponsesCodeExecutionCall.FileType != nil {
				copyFileType := *original.ResponsesToolMessage.ResponsesCodeExecutionCall.FileType
				copyCodeExecutionCall.FileType = &copyFileType
			}
			if original.ResponsesToolMessage.ResponsesCodeExecutionCall.FileContent != nil {
				copyFileContent := *original.ResponsesToolMessage.ResponsesCodeExecutionCall.FileContent
				copyCodeExecutionCall.FileContent = &copyFileContent
			}
			if original.ResponsesToolMessage.ResponsesCodeExecutionCall.StartLine != nil {
				copyStartLine := *original.ResponsesToolMessage.ResponsesCodeExecutionCall.StartLine
				copyCodeExecutionCall.StartLine = &copyStartLine
			}
			if original.ResponsesToolMessage.ResponsesCodeExecutionCall.NumLines != nil {
				copyNumLines := *original.ResponsesToolMessage.ResponsesCodeExecutionCall.NumLines
				copyCodeExecutionCall.NumLines = &copyNumLines
			}
			if original.ResponsesToolMessage.ResponsesCodeExecutionCall.TotalLines != nil {
				copyTotalLines := *original.ResponsesToolMessage.ResponsesCodeExecutionCall.TotalLines
				copyCodeExecutionCall.TotalLines = &copyTotalLines
			}
			if original.ResponsesToolMessage.ResponsesCodeExecutionCall.IsFileUpdate != nil {
				copyIsFileUpdate := *original.ResponsesToolMessage.ResponsesCodeExecutionCall.IsFileUpdate
				copyCodeExecutionCall.IsFileUpdate = &copyIsFileUpdate
			}
			if original.ResponsesToolMessage.ResponsesCodeExecutionCall.OldStart != nil {
				copyOldStart := *original.ResponsesToolMessage.ResponsesCodeExecutionCall.OldStart
				copyCodeExecutionCall.OldStart = &copyOldStart
			}
			if original.ResponsesToolMessage.ResponsesCodeExecutionCall.OldLines != nil {
				copyOldLines := *original.ResponsesToolMessage.ResponsesCodeExecutionCall.OldLines
				copyCodeExecutionCall.OldLines = &copyOldLines
			}
			if original.ResponsesToolMessage.ResponsesCodeExecutionCall.NewStart != nil {
				copyNewStart := *original.ResponsesToolMessage.ResponsesCodeExecutionCall.NewStart
				copyCodeExecutionCall.NewStart = &copyNewStart
			}
			if original.ResponsesToolMessage.ResponsesCodeExecutionCall.NewLines != nil {
				copyNewLines := *original.ResponsesToolMessage.ResponsesCodeExecutionCall.NewLines
				copyCodeExecutionCall.NewLines = &copyNewLines
			}
			if original.ResponsesToolMessage.ResponsesCodeExecutionCall.Lines != nil {
				copyCodeExecutionCall.Lines = append([]string(nil), original.ResponsesToolMessage.ResponsesCodeExecutionCall.Lines...)
			}
			if original.ResponsesToolMessage.ResponsesCodeExecutionCall.ErrorCode != nil {
				copyErrorCode := *original.ResponsesToolMessage.ResponsesCodeExecutionCall.ErrorCode
				copyCodeExecutionCall.ErrorCode = &copyErrorCode
			}
			if original.ResponsesToolMessage.ResponsesCodeExecutionCall.Files != nil {
				copyCodeExecutionCall.Files = append([]ResponsesCodeExecutionFileOutput(nil), original.ResponsesToolMessage.ResponsesCodeExecutionCall.Files...)
			}
			if original.ResponsesToolMessage.ResponsesCodeExecutionCall.ContainerExpiresAt != nil {
				copyContainerExpiresAt := *original.ResponsesToolMessage.ResponsesCodeExecutionCall.ContainerExpiresAt
				copyCodeExecutionCall.ContainerExpiresAt = &copyContainerExpiresAt
			}
			if original.ResponsesToolMessage.ResponsesCodeExecutionCall.Caller != nil {
				copyCaller := *original.ResponsesToolMessage.ResponsesCodeExecutionCall.Caller
				if original.ResponsesToolMessage.ResponsesCodeExecutionCall.Caller.ToolID != nil {
					copyToolID := *original.ResponsesToolMessage.ResponsesCodeExecutionCall.Caller.ToolID
					copyCaller.ToolID = &copyToolID
				}
				copyCodeExecutionCall.Caller = &copyCaller
			}
			copy.ResponsesToolMessage.ResponsesCodeExecutionCall = &copyCodeExecutionCall
		}

		// Add other embedded tool calls as needed...
	}

	// Deep copy ResponsesReasoning if present
	if original.ResponsesReasoning != nil {
		copyReasoning := *original.ResponsesReasoning
		copy.ResponsesReasoning = &copyReasoning
	}

	return copy
}

// deepCopyShellCallOutput copies a shell_call_output "output" array, pointers included.
func deepCopyShellCallOutput(original []ResponsesShellCallOutputContent) []ResponsesShellCallOutputContent {
	copied := make([]ResponsesShellCallOutputContent, len(original))
	for i, content := range original {
		copied[i] = content
		if content.Outcome.ExitCode != nil {
			exitCode := *content.Outcome.ExitCode
			copied[i].Outcome.ExitCode = &exitCode
		}
		if content.CreatedBy != nil {
			createdBy := *content.CreatedBy
			copied[i].CreatedBy = &createdBy
		}
	}
	return copied
}

// deepCopyShellCall copies the shell_call / shell_call_output fields.
func deepCopyShellCall(original *ResponsesShellCall) *ResponsesShellCall {
	copied := *original
	if original.Environment != nil {
		environment := *original.Environment
		if original.Environment.ContainerID != nil {
			containerID := *original.Environment.ContainerID
			environment.ContainerID = &containerID
		}
		copied.Environment = &environment
	}
	if original.MaxOutputLength != nil {
		maxOutputLength := *original.MaxOutputLength
		copied.MaxOutputLength = &maxOutputLength
	}
	return &copied
}

// deepCopyApplyPatchCall copies the apply_patch_call operation.
func deepCopyApplyPatchCall(original *ResponsesApplyPatchCall) *ResponsesApplyPatchCall {
	copied := *original
	if original.Operation != nil {
		operation := *original.Operation
		if original.Operation.Diff != nil {
			diff := *original.Operation.Diff
			operation.Diff = &diff
		}
		copied.Operation = &operation
	}
	return &copied
}

// DeepCopyResponsesOutputMessageContentTextAnnotation returns an annotation that shares no
// pointer or slice with the original.
func DeepCopyResponsesOutputMessageContentTextAnnotation(annotation ResponsesOutputMessageContentTextAnnotation) ResponsesOutputMessageContentTextAnnotation {
	copyAnnotation := ResponsesOutputMessageContentTextAnnotation{
		Type:          annotation.Type,
		SourceContent: append([]string(nil), annotation.SourceContent...),
	}
	if annotation.Index != nil {
		copyIndex := *annotation.Index
		copyAnnotation.Index = &copyIndex
	}
	if annotation.FileID != nil {
		copyFileID := *annotation.FileID
		copyAnnotation.FileID = &copyFileID
	}
	if annotation.Text != nil {
		copyText := *annotation.Text
		copyAnnotation.Text = &copyText
	}
	if annotation.StartIndex != nil {
		copyStartIndex := *annotation.StartIndex
		copyAnnotation.StartIndex = &copyStartIndex
	}
	if annotation.EndIndex != nil {
		copyEndIndex := *annotation.EndIndex
		copyAnnotation.EndIndex = &copyEndIndex
	}
	if annotation.Filename != nil {
		copyFilename := *annotation.Filename
		copyAnnotation.Filename = &copyFilename
	}
	if annotation.Title != nil {
		copyTitle := *annotation.Title
		copyAnnotation.Title = &copyTitle
	}
	if annotation.URL != nil {
		copyURL := *annotation.URL
		copyAnnotation.URL = &copyURL
	}
	if annotation.ContainerID != nil {
		copyContainerID := *annotation.ContainerID
		copyAnnotation.ContainerID = &copyContainerID
	}
	// Deep copy Anthropic-specific annotation fields.
	if annotation.StartCharIndex != nil {
		copyStartCharIndex := *annotation.StartCharIndex
		copyAnnotation.StartCharIndex = &copyStartCharIndex
	}
	if annotation.EndCharIndex != nil {
		copyEndCharIndex := *annotation.EndCharIndex
		copyAnnotation.EndCharIndex = &copyEndCharIndex
	}
	if annotation.StartPageNumber != nil {
		copyStartPageNumber := *annotation.StartPageNumber
		copyAnnotation.StartPageNumber = &copyStartPageNumber
	}
	if annotation.EndPageNumber != nil {
		copyEndPageNumber := *annotation.EndPageNumber
		copyAnnotation.EndPageNumber = &copyEndPageNumber
	}
	if annotation.StartBlockIndex != nil {
		copyStartBlockIndex := *annotation.StartBlockIndex
		copyAnnotation.StartBlockIndex = &copyStartBlockIndex
	}
	if annotation.EndBlockIndex != nil {
		copyEndBlockIndex := *annotation.EndBlockIndex
		copyAnnotation.EndBlockIndex = &copyEndBlockIndex
	}
	if annotation.Source != nil {
		copySource := *annotation.Source
		copyAnnotation.Source = &copySource
	}
	if annotation.EncryptedIndex != nil {
		copyEncryptedIndex := *annotation.EncryptedIndex
		copyAnnotation.EncryptedIndex = &copyEncryptedIndex
	}
	return copyAnnotation
}

// deepCopyResponsesMessageContentBlock creates a deep copy of a ResponsesMessageContentBlock
func deepCopyResponsesMessageContentBlock(original ResponsesMessageContentBlock) ResponsesMessageContentBlock {
	copy := ResponsesMessageContentBlock{
		Type: original.Type,
	}

	// Deep copy CacheControl if present
	if original.CacheControl != nil {
		copyCacheControl := &CacheControl{Type: original.CacheControl.Type}
		if original.CacheControl.TTL != nil {
			copyTTL := *original.CacheControl.TTL
			copyCacheControl.TTL = &copyTTL
		}
		if original.CacheControl.Scope != nil {
			copyScope := *original.CacheControl.Scope
			copyCacheControl.Scope = &copyScope
		}
		copy.CacheControl = copyCacheControl
	}
	// Deep copy Citations.
	if original.Citations != nil {
		copyCitations := &Citations{}
		if original.Citations.Enabled != nil {
			copyEnabled := *original.Citations.Enabled
			copyCitations.Enabled = &copyEnabled
		}
		copy.Citations = copyCitations
	}
	// Deep copy PromptCacheBreakpoint.
	if original.PromptCacheBreakpoint != nil {
		copyPromptCacheBreakpoint := &PromptCacheBreakpoint{}
		if original.PromptCacheBreakpoint.Mode != nil {
			copyMode := *original.PromptCacheBreakpoint.Mode
			copyPromptCacheBreakpoint.Mode = &copyMode
		}
		if original.PromptCacheBreakpoint.TTL != nil {
			copyTTL := *original.PromptCacheBreakpoint.TTL
			copyPromptCacheBreakpoint.TTL = &copyTTL
		}
		copy.PromptCacheBreakpoint = copyPromptCacheBreakpoint
	}

	// Copy FileID if present
	if original.FileID != nil {
		copyFileID := *original.FileID
		copy.FileID = &copyFileID
	}

	if original.Text != nil {
		copyText := *original.Text
		copy.Text = &copyText
	}

	if original.ToolName != nil {
		copy.ToolName = new(*original.ToolName)
	}

	// Reasoning replay fields: Signature and EncryptedContent are echoed back
	// verbatim to the provider, so they must survive the deep copy.
	if original.Signature != nil {
		copy.Signature = new(string)
		*copy.Signature = *original.Signature
	}
	if original.EncryptedContent != nil {
		copy.EncryptedContent = new(string)
		*copy.EncryptedContent = *original.EncryptedContent
	}

	// Gemini's per-part media resolution is replayed to the provider verbatim, so it has to
	// survive the copy -- and must not share the NumTokens pointer with the original.
	if original.MediaResolution != nil {
		copyMediaResolution := &MediaResolution{Level: original.MediaResolution.Level}
		if original.MediaResolution.NumTokens != nil {
			copyMediaResolution.NumTokens = new(*original.MediaResolution.NumTokens)
		}
		copy.MediaResolution = copyMediaResolution
	}

	if vm := original.VideoMetadata; vm != nil {
		copyVideoMetadata := &VideoMetadata{}
		if vm.FPS != nil {
			copyVideoMetadata.FPS = new(*vm.FPS)
		}
		if vm.StartOffset != nil {
			copyVideoMetadata.StartOffset = new(*vm.StartOffset)
		}
		if vm.EndOffset != nil {
			copyVideoMetadata.EndOffset = new(*vm.EndOffset)
		}
		copy.VideoMetadata = copyVideoMetadata
	}

	// The guard marker is replayed to Bedrock verbatim; copy the qualifiers slice so the
	// two blocks never share backing storage.
	if original.GuardContent != nil {
		copyGuardContent := &GuardContent{}
		if original.GuardContent.Qualifiers != nil {
			copyGuardContent.Qualifiers = append([]string(nil), original.GuardContent.Qualifiers...)
		}
		copy.GuardContent = copyGuardContent
	}

	// Deep copy ResponsesInputMessageContentBlockImage
	if original.ResponsesInputMessageContentBlockImage != nil {
		copyImage := &ResponsesInputMessageContentBlockImage{}
		if original.ResponsesInputMessageContentBlockImage.ImageURL != nil {
			copyImageURL := *original.ResponsesInputMessageContentBlockImage.ImageURL
			copyImage.ImageURL = &copyImageURL
		}
		if original.ResponsesInputMessageContentBlockImage.Detail != nil {
			copyDetail := *original.ResponsesInputMessageContentBlockImage.Detail
			copyImage.Detail = &copyDetail
		}
		copy.ResponsesInputMessageContentBlockImage = copyImage
	}

	// Deep copy ResponsesInputMessageContentBlockFile
	if original.ResponsesInputMessageContentBlockFile != nil {
		copyFile := &ResponsesInputMessageContentBlockFile{}
		copyFile.FileContent = bytes.Clone(original.ResponsesInputMessageContentBlockFile.FileContent)
		if original.ResponsesInputMessageContentBlockFile.FileData != nil {
			copyFileData := *original.ResponsesInputMessageContentBlockFile.FileData
			copyFile.FileData = &copyFileData
		}
		if original.ResponsesInputMessageContentBlockFile.FileURL != nil {
			copyFileURL := *original.ResponsesInputMessageContentBlockFile.FileURL
			copyFile.FileURL = &copyFileURL
		}
		if original.ResponsesInputMessageContentBlockFile.Filename != nil {
			copyFilename := *original.ResponsesInputMessageContentBlockFile.Filename
			copyFile.Filename = &copyFilename
		}
		// Deep copy FileType.
		if original.ResponsesInputMessageContentBlockFile.FileType != nil {
			copyFileType := *original.ResponsesInputMessageContentBlockFile.FileType
			copyFile.FileType = &copyFileType
		}
		copy.ResponsesInputMessageContentBlockFile = copyFile
	}

	// Deep copy Audio
	if original.Audio != nil {
		copyAudio := &ResponsesInputMessageContentBlockAudio{
			Format: original.Audio.Format,
			Data:   original.Audio.Data,
		}
		copy.Audio = copyAudio
	}
	if original.AudioURL != nil {
		copyAudioURL := *original.AudioURL
		copy.AudioURL = &copyAudioURL
	}
	if original.AudioFormat != nil {
		copyAudioFormat := *original.AudioFormat
		if original.AudioFormat.SampleRate != nil {
			copyAudioFormat.SampleRate = new(*original.AudioFormat.SampleRate)
		}
		copy.AudioFormat = &copyAudioFormat
	}
	if original.VideoID != nil {
		copy.VideoID = new(*original.VideoID)
	}
	if original.Execution != nil {
		copy.Execution = new(*original.Execution)
	}

	// Deep copy ResponsesOutputMessageContentText
	if original.ResponsesOutputMessageContentText != nil {
		copyText := &ResponsesOutputMessageContentText{}

		// Deep copy Annotations
		if original.ResponsesOutputMessageContentText.Annotations != nil {
			copyText.Annotations = make([]ResponsesOutputMessageContentTextAnnotation, len(original.ResponsesOutputMessageContentText.Annotations))
			for i, annotation := range original.ResponsesOutputMessageContentText.Annotations {
				copyText.Annotations[i] = DeepCopyResponsesOutputMessageContentTextAnnotation(annotation)
			}
		}

		// Deep copy LogProbs
		if original.ResponsesOutputMessageContentText.LogProbs != nil {
			copyText.LogProbs = make([]ResponsesOutputMessageContentTextLogProb, len(original.ResponsesOutputMessageContentText.LogProbs))
			for i, logProb := range original.ResponsesOutputMessageContentText.LogProbs {
				copyLogProb := ResponsesOutputMessageContentTextLogProb{
					LogProb: logProb.LogProb,
					Token:   logProb.Token,
				}
				// Deep copy Bytes slice
				if logProb.Bytes != nil {
					copyLogProb.Bytes = make([]int, len(logProb.Bytes))
					for k, b := range logProb.Bytes {
						copyLogProb.Bytes[k] = b
					}
				}
				// Deep copy TopLogProbs slice
				if logProb.TopLogProbs != nil {
					copyLogProb.TopLogProbs = make([]LogProb, len(logProb.TopLogProbs))
					for j, topLogProb := range logProb.TopLogProbs {
						copyTopLogProb := LogProb{
							LogProb: topLogProb.LogProb,
							Token:   topLogProb.Token,
						}
						// Deep copy Bytes slice in TopLogProb
						if topLogProb.Bytes != nil {
							copyTopLogProb.Bytes = make([]int, len(topLogProb.Bytes))
							for k, b := range topLogProb.Bytes {
								copyTopLogProb.Bytes[k] = b
							}
						}
						copyLogProb.TopLogProbs[j] = copyTopLogProb
					}
				}
				copyText.LogProbs[i] = copyLogProb
			}
		}

		copy.ResponsesOutputMessageContentText = copyText
	}

	// Deep copy ResponsesOutputMessageContentRefusal
	if original.ResponsesOutputMessageContentRefusal != nil {
		copyRefusal := &ResponsesOutputMessageContentRefusal{
			Refusal: original.ResponsesOutputMessageContentRefusal.Refusal,
		}
		copy.ResponsesOutputMessageContentRefusal = copyRefusal
	}
	// Deep copy extended output content variants.
	if original.ResponsesOutputMessageContentRenderedContent != nil {
		copy.ResponsesOutputMessageContentRenderedContent = &ResponsesOutputMessageContentRenderedContent{
			RenderedContent: original.ResponsesOutputMessageContentRenderedContent.RenderedContent,
		}
	}
	if original.ResponsesOutputMessageContentCompaction != nil {
		copyCompaction := &ResponsesOutputMessageContentCompaction{
			Summary: original.ResponsesOutputMessageContentCompaction.Summary,
		}
		// tool_changes are replayed to the provider verbatim, so they must survive the copy.
		if changes := original.ResponsesOutputMessageContentCompaction.ToolChanges; changes != nil {
			copyCompaction.ToolChanges = make([]ResponsesMessageContentBlock, len(changes))
			for i, change := range changes {
				copyCompaction.ToolChanges[i] = deepCopyResponsesMessageContentBlock(change)
			}
		}
		copy.ResponsesOutputMessageContentCompaction = copyCompaction
	}
	// The tool target of a tool_addition / tool_removal block is what the provider acts on;
	// without it the block is dropped on egress. The definition is copied by value (its nested
	// schema pointers are shared, as no transform mutates a tool definition in place).
	if original.ToolChange != nil {
		copyTarget := &ResponsesToolChangeTarget{Type: original.ToolChange.Type}
		if original.ToolChange.Name != nil {
			copyTarget.Name = new(*original.ToolChange.Name)
		}
		if original.ToolChange.ServerName != nil {
			copyTarget.ServerName = new(*original.ToolChange.ServerName)
		}
		if original.ToolChange.Definition != nil {
			copyDefinition := *original.ToolChange.Definition
			copyTarget.Definition = &copyDefinition
		}
		copy.ToolChange = copyTarget
	}
	if original.ResponsesOutputMessageContentFallback != nil {
		copyFallback := &ResponsesOutputMessageContentFallback{
			FromModel:   original.ResponsesOutputMessageContentFallback.FromModel,
			ToModel:     original.ResponsesOutputMessageContentFallback.ToModel,
			TriggerType: original.ResponsesOutputMessageContentFallback.TriggerType,
		}
		if original.ResponsesOutputMessageContentFallback.TriggerCategory != nil {
			copyTriggerCategory := *original.ResponsesOutputMessageContentFallback.TriggerCategory
			copyFallback.TriggerCategory = &copyTriggerCategory
		}
		copy.ResponsesOutputMessageContentFallback = copyFallback
	}

	return copy
}

// IsNovaModel checks if the model is a Nova model.
func IsNovaModel(model string) bool {
	return strings.Contains(model, "nova")
}

// IsAmazonErgoModel checks if the model is Amazon Ergo, with or without a region prefix.
func IsAmazonErgoModel(model string) bool {
	return strings.Contains(strings.ToLower(model), "amazon.ergo")
}

func IsNova2Model(model string) bool {
	return strings.Contains(model, "nova-2") && (strings.Contains(model, "lite") || strings.Contains(model, "sonic"))
}

// IsGLMModel checks if the model is a Z.AI GLM model.
func IsGLMModel(model string) bool {
	return strings.Contains(model, "glm")
}

// IsDeepSeekModel checks if the model is a DeepSeek model. Deployment names are
// case-sensitive on some providers (Azure ships "DeepSeek-V3.1"), so match case-insensitively.
func IsDeepSeekModel(model string) bool {
	return strings.Contains(strings.ToLower(model), "deepseek")
}

// IsMoonshotModel reports whether the model is a Moonshot (Kimi) model, under
// any of the ids it is reached by: "moonshotai.kimi-k3" on Bedrock (with or
// without an inference-profile prefix), "moonshotai/kimi-k2-instruct" on Groq,
// or a bare "kimi-k3" behind an OpenAI-compatible gateway.
//
// Matching is boundary-aware: a "moonshotai" path segment, or a segment that
// starts with "kimi-", the prefix every model on Moonshot's own list carries.
// A bare substring match would also claim unrelated ids such as
// "kimina-prover", and this predicate gates a lossy schema rewrite, so a false
// positive quietly degrades a model that was fine.
func IsMoonshotModel(model string) bool {
	for start := 0; start < len(model); {
		for start < len(model) && (model[start] == '/' || model[start] == '.' || model[start] == ':') {
			start++
		}
		if start >= len(model) {
			break
		}
		end := start
		for end < len(model) && model[end] != '/' && model[end] != '.' && model[end] != ':' {
			end++
		}
		segment := model[start:end]
		if (len(segment) == len("moonshotai") && strings.EqualFold(segment, "moonshotai")) ||
			(len(segment) >= len("kimi-") && strings.EqualFold(segment[:len("kimi-")], "kimi-")) {
			return true
		}
		start = end
	}
	return false
}

// IsGPT63AstraModel reports whether the model is OpenAI's gpt-6.3-astra (dated snapshots and
// provider-prefixed names included). It is the name-based fallback for the Responses features
// that model introduced (flat input_audio, video_read, persistent reasoning) until the
// datasheet row says otherwise.
func IsGPT63AstraModel(model string) bool {
	const needle = "gpt-6.3-astra"
	if len(model) < len(needle) {
		return false
	}
	return strings.Contains(strings.ToLower(model), needle)
}

// IsGPT56Model reports whether the model belongs to the gpt-5.6 family, which is the
// first OpenAI generation to accept prompt_cache_options / prompt_cache_breakpoint.
//
// Substring-matched on the full dot-revision, deliberately. Catalog IDs carry region
// and vendor namespaces ("azure/eu/gpt-5.6", "openai.gpt-5.6-terra"), so a prefix test
// would miss them. Including the revision in the needle rules out gpt-5.5 and earlier,
// but not a longer one: a bare Contains also answers true for gpt-5.60, a different
// model that never declared support. Hence the trailing boundary - the character after
// the needle must be absent or non-numeric. This mirrors the gating in
// core/providers/openai/utils.go, restated here because core/schemas cannot import a
// provider package.
func IsGPT56Model(model string) bool {
	const needle = "gpt-5.6"
	lower := strings.ToLower(model)
	for start := 0; start < len(lower); {
		idx := strings.Index(lower[start:], needle)
		if idx < 0 {
			return false
		}
		end := start + idx + len(needle)
		if end == len(lower) || lower[end] < '0' || lower[end] > '9' {
			return true
		}
		// A digit here means a longer dot-revision; keep scanning, since a
		// namespaced id may carry the real match further along.
		start = end
	}
	return false
}

// ModelSupportsPromptCacheBreakpoint is the name-based fallback for
// ModelCaps.SupportsPromptCacheBreakpoint: the gpt-5.6 and gpt-6 families.
func ModelSupportsPromptCacheBreakpoint(model string) bool {
	return IsGPT56Model(model) || strings.Contains(strings.ToLower(model), "gpt-6")
}

// ModelSupportsRootSchemaComposition is the name-based fallback for
// ModelCaps.SupportsRootSchemaComposition: OpenAI gpt-5 and later accept a root
// oneOf/anyOf/allOf in function parameters; gpt-4.x, gpt-4o, gpt-3.5 and the o-series
// reject it with a 400. Any other model reports false, so its root composition is
// flattened. The major version is one digit, so Azure's "gpt-35-turbo" (gpt-3.5) is not
// read as 35.
func ModelSupportsRootSchemaComposition(model string) bool {
	lower := strings.ToLower(model)
	for start := 0; start < len(lower); {
		idx := strings.Index(lower[start:], "gpt-")
		if idx < 0 {
			return false
		}
		i := start + idx + len("gpt-")
		start = i
		if i < len(lower) && lower[i] >= '5' && lower[i] <= '9' &&
			(i+1 == len(lower) || lower[i+1] < '0' || lower[i+1] > '9') {
			return true
		}
	}
	return false
}

// IsAnthropicModel checks if the model is an Anthropic model.
func IsAnthropicModel(model string) bool {
	return strings.Contains(model, "anthropic.") || strings.Contains(model, "claude")
}

// IsOpenAIModel checks if the model is an OpenAI model.
func IsOpenAIModel(model string) bool {
	if strings.Contains(model, "gpt-") || strings.Contains(model, "text-embedding-") {
		return true
	}
	// OpenAI reasoning families (o1, o3, o4, ...). Match the bare id or a
	// version-suffixed variant (e.g. "o3", "o4-mini", "o1-preview") while
	// avoiding false matches on substrings like "co1" or "model-o3x".
	return isOSeriesModel(model)
}

// isOSeriesModel reports whether model names an OpenAI o-series model. It
// strips any provider prefix (e.g. "openai/o3") and matches an "o" followed by
// a single digit, where the next character is either end of string or a "-"
// separator, so "o3" and "o4-mini" match but "co1" and "o3x" do not. Narrower
// than IsOpenAIReasoningModel, which also covers GPT-5.x and gpt-oss.
func isOSeriesModel(model string) bool {
	name := model
	if idx := strings.LastIndexAny(name, "/:"); idx >= 0 {
		name = name[idx+1:]
	}
	if len(name) < 2 || name[0] != 'o' || name[1] < '0' || name[1] > '9' {
		return false
	}
	return len(name) == 2 || name[2] == '-'
}

// IsAzureModelRouter reports whether model is Azure's model-router model.
func IsAzureModelRouter(model string) bool {
	return strings.Contains(model, "model-router")
}

// ServedModel returns the model the provider named on the response body. It can
// differ from the model the caller addressed.
func (r *BifrostResponse) ServedModel() string {
	if r == nil {
		return ""
	}
	switch {
	case r.ChatResponse != nil:
		return r.ChatResponse.Model
	case r.ResponsesResponse != nil:
		return r.ResponsesResponse.Model
	case r.ResponsesStreamResponse != nil && r.ResponsesStreamResponse.Response != nil:
		return r.ResponsesStreamResponse.Response.Model
	case r.TextCompletionResponse != nil:
		return r.TextCompletionResponse.Model
	}
	return ""
}

// IsElevenlabsSoundModel checks if the model targets ElevenLabs' text-to-sound
// effects API (POST /v1/sound-generation, e.g. "eleven_text_to_sound_v2")
// rather than text-to-speech. These models are not tied to a voice.
func IsElevenlabsSoundModel(model string) bool {
	return strings.Contains(model, "eleven_text_to_sound")
}

// IsTypesafeModel checks if the model targets a TypeSafe System One decisions
// endpoint (e.g. "typesafe/jev-1.13", "~typesafe/jev-latest") rather than chat.
func IsTypesafeModel(model string) bool {
	return strings.HasPrefix(strings.TrimPrefix(strings.ToLower(model), "~"), "typesafe/")
}

// IsClefModel checks if the model is a Clef decision model on Cloudflare Workers AI,
// by its bare name ("clef-flash") or Cloudflare's full ID ("@cf/cloudflare/clef-flash").
// Any "clef" name matches, so new Clef variants work without a code change.
func IsClefModel(model string) bool {
	return strings.HasPrefix(strings.TrimPrefix(model, "@cf/cloudflare/"), "clef")
}

// IsPerplexityDeciderModel checks if the model is one of Perplexity's decider models
// ("pplx-decider-v1.1-27b"), served on its decisions endpoint rather than chat. Dated
// snapshots share the prefix.
func IsPerplexityDeciderModel(model string) bool {
	return strings.HasPrefix(strings.ToLower(model), "pplx-decider")
}

// IsFireworksDecisionModel checks if the model is one of Fireworks' decision models
// ("accounts/fireworks/models/rune"), served on its systemone endpoint rather than
// chat. Fireworks also accepts the short forms "rune" and "fireworks/rune". Later
// variants share the name ("rune-...").
func IsFireworksDecisionModel(model string) bool {
	model = strings.ToLower(model)
	model = strings.TrimPrefix(model, "accounts/fireworks/models/")
	model = strings.TrimPrefix(model, "fireworks/")
	return model == "rune" || strings.HasPrefix(model, "rune-")
}

// IsBasetenDecisionModel checks if the model is one of Baseten's decision models
// ("decision-models/baseten-joey-2b-latest"), served on Model APIs' /v1/systemone
// rather than chat. Baseten namespaces all of them under decision-models/.
func IsBasetenDecisionModel(model string) bool {
	return strings.HasPrefix(strings.ToLower(model), "decision-models/")
}

// IsGeminiDecisionModel checks if the model is a Gemini Decision model
// ("gemini-decision-1"), served on the Gemini API's /v1beta/decisions rather
// than generateContent. The API's "models/" resource prefix is accepted.
func IsGeminiDecisionModel(model string) bool {
	return strings.HasPrefix(strings.TrimPrefix(strings.ToLower(model), "models/"), "gemini-decision-")
}

// ollamaDecisionModelPrefixes are the System One model families in Ollama's
// library, served on its /v1/systemone endpoint rather than chat.
var ollamaDecisionModelPrefixes = []string{"nimble", "tev1", "clef", "laya"}

// IsOllamaDecisionModel checks if the model is one of Ollama's System One
// models ("nimble", "clef-flash", "tev1:0.8b"). Any name in a System One family
// matches, so new variants work without a code change.
func IsOllamaDecisionModel(model string) bool {
	model = strings.ToLower(model)
	for _, prefix := range ollamaDecisionModelPrefixes {
		if strings.HasPrefix(model, prefix) {
			return true
		}
	}
	return false
}

// IsMicrosoftDecisionModel checks if the model is one of Microsoft's decision models
// on Azure ("Microsoft-Decision-1"), served on the resource's systemone endpoint rather
// than chat. The match is on the model name, so a deployment named otherwise is
// recognized only when its key's deployments map it from that name. Later versions
// share the prefix.
func IsMicrosoftDecisionModel(model string) bool {
	return strings.HasPrefix(strings.ToLower(model), "microsoft-decision")
}

// IsDatabricksDecisionModel checks if the model answers decisions natively on Databricks:
// the ai_decide AI Function, served on the workspace's AI Functions endpoint and matched
// on its exact name, or a System One model (see IsDatabricksSystemOneModel).
func IsDatabricksDecisionModel(model string) bool {
	return strings.EqualFold(model, "ai_decide") || IsDatabricksSystemOneModel(model)
}

// IsDatabricksSystemOneModel checks if the model is a System One model service that a
// workspace's Unity Gateway serves on its systemone endpoint: an OpenJev or TypeSafe AI
// Jev model, by its Unity Catalog name ("system.ai.openjev-qwen35-4b",
// "system.ai.typesafeai-jev-1-14-0"). The endpoint takes only Unity Catalog names, so
// their serving endpoint names ("databricks-openjev-qwen35-4b") do not match. Later
// versions share the prefixes.
func IsDatabricksSystemOneModel(model string) bool {
	name, ok := strings.CutPrefix(strings.ToLower(model), "system.ai.")
	return ok && (strings.HasPrefix(name, "openjev") || strings.HasPrefix(name, "typesafeai-jev"))
}

// BedrockModelSupportsCachePoints reports whether the Bedrock model supports
// explicit prompt-caching cache points in the Converse API request.
func BedrockModelSupportsCachePoints(model string) bool {
	return IsAnthropicModel(model) || IsNovaModel(model)
}

// BedrockModelSupportsToolResultImages reports whether the Bedrock model accepts
// image blocks inside a Converse toolResult.
func BedrockModelSupportsToolResultImages(model string) bool {
	return !IsOpenAIModel(model) && !IsGrokModel(model)
}

// ResolveBedrockMantleBasePath returns the URL base path Bedrock Mantle serves the
// model's OpenAI-compatible APIs on, preferring the datasheet and falling back to
// family detection.
//
// Mantle answers a model on exactly one of its two paths and 400s on the other
// ("model `openai.gpt-6-astra` isn't supported on this route"), so the fallback has
// to name every closed generation explicitly: one that nothing matches drops to the
// bare path the open-weight families use and fails outright. That is why the
// datasheet leads — a new generation becomes a published row rather than a release.
//
// Takes the canonical (capability-resolved) model; the request body still carries
// the wire model.
func ResolveBedrockMantleBasePath(model string) BedrockMantleBasePath {
	fallback := BedrockMantleBasePathV1
	lower := strings.ToLower(model)
	if strings.Contains(lower, "gpt-5") || strings.Contains(lower, "gpt-6") ||
		strings.Contains(lower, "gemma-4") || IsGrokModel(model) {
		fallback = BedrockMantleBasePathOpenAIV1
	}
	return ResolveModelCaps(BedrockMantle, model).BedrockMantleBasePath(fallback)
}

// ModelSupportsPromptCaching is the datasheet-independent fallback for
// ModelCaps.SupportsPromptCaching. It answers the narrower question the breakpoint
// injector needs: can a marker placed on a content block actually do anything here?
//
// It is deliberately conservative. Providers whose caching is implicit and
// provider-managed (OpenAI pre-5.6, DeepSeek, xAI, Groq, and the OpenAI-compatible
// long tail) answer false, so injection is a no-op for them and no marker is ever
// sent to an endpoint that would reject it. Gemini also answers false: its caching is
// a server-side cachedContent resource with its own lifecycle, not a per-block
// marker, so a breakpoint there would be inert.
func ModelSupportsPromptCaching(provider ModelProvider, model string) bool {
	switch provider {
	case Anthropic, OpenRouter:
		return IsAnthropicModel(model)
	case Bedrock, BedrockMantle:
		return BedrockModelSupportsCachePoints(model) || ModelSupportsPromptCacheBreakpoint(model)
	case Vertex:
		// Vertex serves Claude (cache_control) and Gemini (cachedContent) side by
		// side; only the former is markable.
		return IsAnthropicModel(model)
	case Azure, OpenAI:
		return ModelSupportsPromptCacheBreakpoint(model)
	default:
		return false
	}
}

// BedrockModelSupportsExtendedCacheTTL reports whether the Bedrock model supports
// the 1h (extended) prompt-caching TTL. This is Anthropic-only; other cache-point
// models (e.g. Nova) support caching but only the default 5m TTL and 400 with
// "Extended TTL prompt caching is only supported for Anthropic models".
func BedrockModelSupportsExtendedCacheTTL(model string) bool {
	return IsAnthropicModel(model)
}

// BedrockModelSupportsS3Location reports whether the model's Converse backend actually
// resolves the s3Location member of an image/document/video source union.
//
// s3Location is part of the Converse schema for every model, but the API reference is
// explicit that reading it is not: "To see which models support S3 uploads, see Supported
// models and features for Converse."
// https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_DocumentSource.html
//
// The gate has to exist because an unsupported model does not produce an s3Location error.
// Converse validates the union, translates the request into the model's native format, and
// drops the member when that format has no S3 source type. Anthropic's does not, so the
// model receives an empty source and answers in its own vocabulary:
//
//	messages.0.content.0.document.source.type: Field required
//
// naming a field Converse has never had. Nothing upstream of the model ever touches S3, so
// the object's existence and the caller's permissions are irrelevant to that failure.
//
// Allowlist rather than a denylist: AWS folded the per-model matrix into its model cards
// and no longer publishes an S3 column, so "supported" is only knowable where it has been
// observed. Nova is the family AWS's own Converse S3 examples use. Add families here as
// they are confirmed - a model missing from this list is refused with an actionable error
// rather than silently mangled, which is the safer way to be wrong.
func BedrockModelSupportsS3Location(model string) bool {
	return IsNovaModel(model)
}

// IsMistralModel checks if the model is a Mistral or Codestral model.
func IsMistralModel(model string) bool {
	return strings.Contains(model, "mistral") || strings.Contains(model, "codestral")
}

// IsFable51 checks if the model is Claude Fable 5.1 or Claude Mythos 5.1, which
// removed forced tool use: tool_choice "any" and "tool" (and their OpenAI
// spellings) return a 400. Matches the Bedrock/Vertex/date-suffixed forms.
//
// Only the versions known to have dropped it are matched here; a later model
// that also drops it is carried by the datasheet's supports_forced_tool_choice
// rather than this fallback.
//
// Source: https://platform.claude.com/docs/en/models/fable-5-1/whats-new-fable-5-1
func IsFable51(model string) bool {
	m := strings.ToLower(model)
	if !strings.Contains(m, "fable") && !strings.Contains(m, "mythos") {
		return false
	}
	return strings.Contains(m, "5-1") || strings.Contains(m, "5.1")
}

// IsOpus55Plus checks if the model is Claude Opus 5.5 or later, which dropped
// forced tool use and made thinking always-on: tool_choice "any"/"tool" and
// thinking:{"type":"disabled"} each return a 400 at every effort level. Matches
// the Bedrock/Vertex/date-suffixed forms.
//
// Only the versions known to have dropped them are matched here; a later model
// that also drops them is carried by the datasheet rather than this fallback.
// The sibling thinking:{"type":"enabled"} rejection is already covered by the
// adaptive-only gate these models share with Opus 4.7+.
//
// Source: https://platform.claude.com/docs/en/models/opus-5-5/whats-new-opus-5-5
func IsOpus55Plus(model string) bool {
	m := strings.ToLower(model)
	if !strings.Contains(m, "opus") {
		return false
	}
	return strings.Contains(m, "5-5") || strings.Contains(m, "5.5")
}

// openAIDecisionModelPrefixes are the model families OpenAI serves on its
// POST /v1/decisions endpoint. They back DefaultSupportsDecisions for
// deployments without the datasheet; with it, the supports_decisions row
// decides.
var openAIDecisionModelPrefixes = []string{"gpt-6-luna"}

// DefaultSupportsDecisions is the name-based fallback for
// ModelCaps.SupportsDecisions, used when the datasheet says nothing: true for
// a model family OpenAI serves on its decisions endpoint. Dated snapshots
// share their family's prefix.
func DefaultSupportsDecisions(model string) bool {
	model = strings.TrimPrefix(strings.ToLower(model), "openai/")
	for _, prefix := range openAIDecisionModelPrefixes {
		if strings.HasPrefix(model, prefix) {
			return true
		}
	}
	return false
}

// ServesDecisionsNatively reports whether provider serves model on its native
// decisions endpoint: the model catalog's supports_decisions row, or without a
// row the decisions model families each provider recognizes by name
// (gpt-6-luna on OpenAI and Azure, Typesafe's typesafe/ models, Clef on
// Cloudflare, deciders on Perplexity, System One models on Ollama, Microsoft's
// decision models on Azure, ai_decide and System One models on Databricks,
// decision-models/ on Baseten, Gemini Decision models on Gemini and Vertex,
// Rune on Fireworks). Alchemy's decision model IDs are not public, so only its
// supports_decisions rows count: a typesafe/ name does not. Typesafe, vLLM and
// SGLang serve every model natively. It is the
// one rule both the compat plugin and core's internal decision calls use to
// choose between the decisions endpoint and Responses emulation. Custom
// providers have no catalog rows and are matched by their own name here.
func ServesDecisionsNatively(provider ModelProvider, model string) bool {
	if provider == Typesafe || provider == VLLM || provider == SGL {
		return true
	}
	fallback := (provider == OpenAI && DefaultSupportsDecisions(model)) || IsTypesafeModel(model) ||
		(provider == Cloudflare && IsClefModel(model)) ||
		(provider == Perplexity && IsPerplexityDeciderModel(model)) ||
		(provider == Ollama && IsOllamaDecisionModel(model)) ||
		(provider == Azure && (IsMicrosoftDecisionModel(model) || DefaultSupportsDecisions(model))) ||
		(provider == Databricks && IsDatabricksDecisionModel(model)) ||
		(provider == Baseten && IsBasetenDecisionModel(model)) ||
		((provider == Gemini || provider == Vertex) && IsGeminiDecisionModel(model)) ||
		(provider == Fireworks && IsFireworksDecisionModel(model))
	if provider == Alchemy {
		fallback = false
	}
	return ResolveModelCaps(provider, model).SupportsDecisions(fallback)
}

// DefaultSupportsForcedToolChoice is the name-based fallback for
// ModelCaps.SupportsForcedToolChoice, used when the datasheet says nothing.
func DefaultSupportsForcedToolChoice(model string) bool {
	return !IsFable51(model) && !IsOpus55Plus(model)
}

// IsLlamaModel checks if the model is a Meta Llama model.
//
// Used by the Bedrock provider to gate tool_choice handling: Bedrock Converse
// rejects toolConfig.toolChoice.tool on Meta Llama variants with HTTP 400
// ("This model doesn't support the toolConfig.toolChoice.tool field"). See
// AWS docs for the per-model tool_choice support matrix:
// https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_ToolChoice.html
func IsLlamaModel(model string) bool {
	return strings.Contains(model, "llama")
}

func IsGeminiModel(model string) bool {
	return strings.Contains(model, "gemini")
}

// IsGemini3PlusModel reports whether model names Gemini 3 or later.
func IsGemini3PlusModel(model string) bool {
	model = strings.ToLower(model)
	idx := strings.Index(model, "gemini-")
	if idx == -1 {
		return false
	}
	afterPrefix := model[idx+7:] // len("gemini-") = 7
	if len(afterPrefix) == 0 {
		return false
	}
	firstChar := afterPrefix[0]
	if firstChar < '0' || firstChar > '9' {
		return false
	}
	return firstChar >= '3'
}

// GeminiSearchUnits is how many search units queries Google Search queries bill as: Gemini 3 and
// later bill each query, an older model bills one unit however many ran.
func GeminiSearchUnits(queries int, model string) int {
	if queries <= 0 {
		return 0
	}
	if !IsGemini3PlusModel(model) {
		return 1
	}
	return queries
}

func IsVeoModel(model string) bool {
	return strings.Contains(model, "veo")
}

func IsGemmaModel(model string) bool {
	return strings.Contains(model, "gemma")
}

// IsImagenModel checks if the model is an Imagen model.
func IsImagenModel(model string) bool {
	return strings.Contains(strings.ToLower(model), "imagen")
}

// IsCohereModel checks if the model is a Cohere model. Matches the Bedrock
// identifier prefix ("cohere.embed-*", "cohere.command-*") which is the wire
// shape that flows through alias resolution.
func IsCohereModel(model string) bool {
	return strings.Contains(model, "cohere")
}

// IsTitanModel checks if the model is an Amazon Titan model. Matches the
// Bedrock identifier prefix ("amazon.titan-*").
func IsTitanModel(model string) bool {
	return strings.Contains(model, "titan")
}

// IsTitanMultimodalEmbeddingModel checks if the model is Titan's multimodal embedding model.
func IsTitanMultimodalEmbeddingModel(model string) bool {
	return strings.Contains(strings.ToLower(model), "titan-embed-image")
}

// IsGrokModel checks if the model is an xAI Grok model.
func IsGrokModel(model string) bool {
	return strings.Contains(model, "grok")
}

// List of grok reasoning models
var grokReasoningModels = []string{
	"grok-3",
	"grok-3-mini",
	"grok-4",
	"grok-4-fast-reasoning",
	"grok-4-1-fast-reasoning",
	"grok-code-fast-1",
}

// grokDateSuffixRe matches xAI's 4-digit MMDD release suffix, e.g. "grok-4-0709".
// SplitModelAndVersion does not cover this: it only knows 8-digit Anthropic dates
// and "v"-prefixed tags, both of which deliberately skip bare 4-digit segments.
var grokDateSuffixRe = regexp.MustCompile(`-\d{4}$`)

// normalizeGrokModel reduces a model id to the bare xAI model name so it can be
// compared exactly rather than by substring. Substring matching is what made the
// reasoning_effort rule misfire: "grok-4" is a prefix of "grok-4.5", "grok-4.6"
// and "grok-4.20-*", so a rule written for the grok-4 leaf silently captured the
// entire later lineup.
func normalizeGrokModel(model string) string {
	m := strings.ToLower(strings.TrimSpace(model))
	// Drop any routing prefix, e.g. "xai/grok-4.6" or "openrouter/x-ai/grok-4.6".
	if idx := strings.LastIndex(m, "/"); idx != -1 {
		m = m[idx+1:]
	}
	m = strings.TrimSuffix(m, "-latest")
	return grokDateSuffixRe.ReplaceAllString(m, "")
}

// grokModelsWithoutReasoningEffort lists the Grok reasoning models that do NOT
// accept reasoning_effort. This is a deny-list on purpose: xAI ships new models
// far faster than this list can be maintained, and the two failure modes are not
// symmetric. Sending effort to a model that rejects it surfaces as a 400 the
// caller can see and act on; silently dropping it yields a successful response at
// the wrong reasoning depth, wrong cost and wrong latency, with no signal at all.
// Fail open, and only list models we have positively confirmed reject it.
//
// Confirmed to SUPPORT reasoning_effort (https://docs.x.ai/docs/guides/reasoning):
//   - grok-4.6            low | medium | high (default) | xhigh
//   - grok-4.5            low | medium | high (default); xhigh is coerced to high upstream
//   - grok-4.20-multi-agent  low | medium | high | xhigh (selects agent count, not depth)
var grokModelsWithoutReasoningEffort = map[string]struct{}{
	"grok-3":                  {}, // not a reasoning model; xAI lists it separately from them
	"grok-4":                  {},
	"grok-4-fast-reasoning":   {},
	"grok-4-1-fast-reasoning": {},
	"grok-code-fast-1":        {},
}

// SupportsGrokReasoningEffort reports whether a Grok model accepts reasoning_effort.
// Unknown models are allowed through; see grokModelsWithoutReasoningEffort.
func SupportsGrokReasoningEffort(model string) bool {
	_, denied := grokModelsWithoutReasoningEffort[normalizeGrokModel(model)]
	return !denied
}

// grokModelsWithXHighReasoningEffort lists the Grok models that accept the "xhigh"
// effort tier. Unlike the deny-list above this is an allow-list, because the safe
// fallback here is a real value ("high") rather than dropping the field: a model
// that does not know "xhigh" would 400 on it.
//
// grok-4.5 is deliberately absent. xAI documents it as accepting "xhigh" but
// treating it as "high", so downgrading locally matches upstream behaviour exactly
// while keeping the request honest about what it asked for.
var grokModelsWithXHighReasoningEffort = map[string]struct{}{
	"grok-4.6":              {},
	"grok-4.7":              {},
	"grok-4.20-multi-agent": {},
}

// SupportsGrokXHighReasoningEffort reports whether a Grok model accepts effort "xhigh".
func SupportsGrokXHighReasoningEffort(model string) bool {
	_, ok := grokModelsWithXHighReasoningEffort[normalizeGrokModel(model)]
	return ok
}

// IsGrokReasoningModel checks if the given model is a grok reasoning model
func IsGrokReasoningModel(model string) bool {
	// Check if the model matches any of the reasoning models
	for _, reasoningModel := range grokReasoningModels {
		if strings.Contains(model, reasoningModel) {
			// Make sure it's not a non-reasoning variant. Safety check for variants
			if strings.Contains(model, "non-reasoning") {
				return false
			}
			return true
		}
	}
	return false
}

// Precompiled regexes for different kinds of version suffixes.
var (
	// Anthropic-style date: 20250514
	anthropicDateRe = regexp.MustCompile(`^\d{8}$`)

	// OpenAI-style date: 2024-09-12
	openAIDateRe = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

	// Generic tagged versions:
	//   v1, v1.2, v1.2.3, rc1, alpha, beta, preview, canary, experimental, etc.
	//
	// NOTE: we intentionally require 'v' for numeric semver-ish versions so that
	// things like "-4" or "-4.5" are NOT treated as version tags.
	taggedVersionRe = regexp.MustCompile(
		`^(?:v\d+(?:\.\d+){0,2}|rc\d+|alpha|beta|preview|canary|experimental)$`,
	)
)

// SplitModelAndVersion splits a model id into (base, versionSuffix).
// If no known version suffix is found, versionSuffix will be empty and
// base will be the original id.
//
// Examples:
//
//	"claude-sonnet-4"                 -> ("claude-sonnet-4", "")
//	"claude-sonnet-4-20250514"        -> ("claude-sonnet-4", "20250514")
//	"gpt-4.1-2024-09-12"              -> ("gpt-4.1", "2024-09-12")
//	"gpt-4.1-mini-2024-09-12"         -> ("gpt-4.1-mini", "2024-09-12")
//	"some-model-v2"                   -> ("some-model", "v2")
//	"text-embedding-3-large-beta"     -> ("text-embedding-3-large", "beta")
//	"claude-sonnet-4.5"               -> ("claude-sonnet-4.5", "")
func SplitModelAndVersion(id string) (base, version string) {
	// A date occupies exactly the last ten bytes and must be a complete
	// suffix. Avoid splitting and rejoining every ID during model listings.
	if start := len(id) - len("2006-01-02"); start >= 0 && (start == 0 || id[start-1] == '-') && openAIDateRe.MatchString(id[start:]) {
		return id[:max(0, start-1)], id[start:]
	}
	if i := strings.LastIndexByte(id, '-'); i >= 0 {
		last := id[i+1:]
		if anthropicDateRe.MatchString(last) || taggedVersionRe.MatchString(last) {
			return id[:i], last
		}
	}
	return id, ""
}

// BaseModelName returns the model id with any recognized version suffix stripped.
//
// This is your "model name without version".
func BaseModelName(id string) string {
	base, _ := SplitModelAndVersion(id)
	return base
}

// CanonicalEntitySet returns id/name arrays as deduped, id-sorted, comma-joined
// strings so the same set always yields the same pair. Empty set → "","". For
// low-count dimensions (a user's teams), not unbounded sets.
func CanonicalEntitySet(ids, names []string) (idsCSV, namesCSV string) {
	if len(ids) == 0 {
		return "", ""
	}
	type pair struct{ id, name string }
	seen := make(map[string]struct{}, len(ids))
	pairs := make([]pair, 0, len(ids))
	for i, id := range ids {
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		name := ""
		if i < len(names) {
			name = names[i]
		}
		pairs = append(pairs, pair{id, name})
	}
	sort.Slice(pairs, func(i, j int) bool { return pairs[i].id < pairs[j].id })
	idList := make([]string, len(pairs))
	nameList := make([]string, len(pairs))
	for i, p := range pairs {
		idList[i] = p.id
		nameList[i] = p.name
	}
	return strings.Join(idList, ","), strings.Join(nameList, ",")
}

// modelVendorPrefixRe matches a leading "<letters>." segment (us., anthropic.),
// never a digit-dotted one, so "gpt-3.5-turbo" is left intact.
var modelVendorPrefixRe = regexp.MustCompile(`^[a-z][a-z-]*\.`)

// bedrockVersionSuffixRe matches a trailing Bedrock version suffix (":0", "-v1:0").
var bedrockVersionSuffixRe = regexp.MustCompile(`(-v\d+)?:\d+$`)

// NormalizeModelName strips Bedrock vendor/region prefixes, version suffixes, and
// trailing date suffixes so the same model doesn't split across series. Preserves
// digit-dotted names ("gpt-3.5-turbo") and fine-tune ids ("ft:...").
//
//	"us.anthropic.claude-opus-4-20250101-v1:0" → "claude-opus-4"
//	"gpt-4o-mini-2024-07-18"                    → "gpt-4o-mini"
func NormalizeModelName(model string) string {
	// Trim so blank/whitespace-only collapses to "" and stray spaces are dropped.
	model = strings.TrimSpace(model)
	if model == "" {
		return model
	}
	// Strip vendor/region prefixes; loop to remove both (e.g. "us.anthropic.").
	for {
		stripped := modelVendorPrefixRe.ReplaceAllString(model, "")
		if stripped == model || stripped == "" {
			break
		}
		model = stripped
	}
	// Fine-tune ids: trailing segment is an id, not a version. Return as-is so
	// BaseModelName doesn't strip a date-like custom suffix.
	if strings.HasPrefix(model, "ft:") {
		return model
	}
	model = bedrockVersionSuffixRe.ReplaceAllString(model, "")
	return BaseModelName(model)
}

// SameBaseModel reports whether two model ids refer to the same base model,
// ignoring any recognized version suffixes.
//
// This works even if both sides are versioned, or both unversioned.
func SameBaseModel(a, b string) bool {
	// Fast path: exact match.
	if a == b {
		return true
	}

	// Compare normalized base names.
	return BaseModelName(a) == BaseModelName(b)
}

// ProviderModel identifies a model on a configured provider. Model is the full upstream ID.
type ProviderModel struct {
	Provider ModelProvider `json:"provider"`
	Model    string        `json:"model"`
}

// ParseQualifiedModel reads a provider/model header.
func ParseQualifiedModel(value string) ProviderModel {
	provider, model, _ := strings.Cut(value, "/")
	return ProviderModel{Provider: ModelProvider(provider), Model: model}
}

// Valid matches the config schema: no whitespace anywhere and no slash in the provider.
func (m ProviderModel) Valid() bool {
	return m.Provider != "" && m.Model != "" && !strings.Contains(string(m.Provider), "/") &&
		!strings.ContainsFunc(string(m.Provider), unicode.IsSpace) && !strings.ContainsFunc(m.Model, unicode.IsSpace)
}

func (m ProviderModel) QualifiedName() string {
	return string(m.Provider) + "/" + m.Model
}

// SafeguardsClassifier configures both roles of gateway tool-use review. Every released version
// decodes a stored pair with unknown fields refused, so a field added here would stop an older
// node from reading the client config or any provider: review settings that are not the models go
// beside the pair, as the client config's safeguard thresholds do.
type SafeguardsClassifier struct {
	Classifier ProviderModel `json:"classifier"`
	Reviewer   ProviderModel `json:"reviewer"`
}

const (
	// DefaultSafeguardThreshold is the severity both review stages act on when none is set.
	DefaultSafeguardThreshold = 50
	// MaxSafeguardThreshold is the highest severity a stage scores, and so the highest threshold.
	MaxSafeguardThreshold = 100
)

// ValidSafeguardThreshold reports whether n is a threshold a stage can act on.
func ValidSafeguardThreshold(n int) bool { return n >= 1 && n <= MaxSafeguardThreshold }

// Valid reports whether both roles name a model; nil is valid.
func (c *SafeguardsClassifier) Valid() bool {
	return c == nil || c.Classifier.Valid() && c.Reviewer.Valid()
}

// UnmarshalJSON requires a complete model selection for both roles.
func (c *SafeguardsClassifier) UnmarshalJSON(data []byte) error {
	type fields SafeguardsClassifier
	var decoded fields
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&decoded); err != nil {
		return err
	}
	pair := SafeguardsClassifier(decoded)
	if !pair.Valid() {
		return fmt.Errorf("classifier and reviewer each require a provider and model")
	}
	*c = pair
	return nil
}
