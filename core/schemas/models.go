package schemas

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
)

// DefaultPageSize is the default page size for listing models
const DefaultPageSize = 1000

// MaxPaginationRequests is the maximum number of pagination requests to make
const MaxPaginationRequests = 20

// Structure to collect results from goroutines
type ListModelsByKeyResult struct {
	Response *BifrostListModelsResponse
	Err      *BifrostError
	KeyID    string
}

// KeyStatus represents the status of model listing for a specific key
type KeyStatus struct {
	KeyID    string        `json:"key_id"`   // Empty for keyless providers
	Status   KeyStatusType `json:"status"`   // "success", "failed"
	Provider ModelProvider `json:"provider"` // Always populated
	Error    *BifrostError `json:"error,omitempty"`
}

// MarshalJSON implements custom JSON marshaling for KeyStatus to prevent
// circular reference: KeyStatus.Error → BifrostError.ExtraFields.KeyStatuses → KeyStatus.
func (k KeyStatus) MarshalJSON() ([]byte, error) {
	type Alias KeyStatus
	alias := Alias(k)
	if alias.Error != nil {
		errCopy := *alias.Error
		errCopy.ExtraFields.KeyStatuses = nil
		alias.Error = &errCopy
	}
	return MarshalSorted(alias)
}

type BifrostListModelsRequest struct {
	Provider ModelProvider `json:"provider"`

	PageSize int `json:"page_size"`

	// PageToken: Token received from previous request to retrieve next page
	PageToken string `json:"page_token"`

	// Unfiltered: If true, the response will include all models for the provider, regardless of the allowed models (internal bifrost use only, not sent to the provider)
	Unfiltered bool `json:"-"`

	// KeyID: If non-nil, scope the call to a single key (matched by Key.ID).
	// Lets callers cache list-models output per-key for fine-grained
	// invalidation. Internal bifrost use only; not sent to the provider.
	//
	// Matching runs against the already-filtered set of supported keys for the
	// provider — keys that are disabled (Enabled == false) or fail validation
	// are excluded before the lookup, so a KeyID referring to such a key
	// produces the same "no key found" error as a KeyID that does not exist
	// at all. Callers needing to distinguish those cases must check the raw
	// account configuration themselves.
	KeyID *string `json:"-"`

	// ExtraParams: Additional provider-specific query parameters
	// This allows for flexibility to pass any custom parameters that specific providers might support
	ExtraParams map[string]interface{} `json:"-"`
}

type BifrostListModelsResponse struct {
	Data          []Model                    `json:"data"`
	ExtraFields   BifrostResponseExtraFields `json:"extra_fields"`
	NextPageToken string                     `json:"next_page_token,omitempty"` // Token to retrieve next page

	// Key-level status tracking for multi-key providers
	KeyStatuses []KeyStatus `json:"key_statuses,omitempty"`

	// Anthropic specific fields
	FirstID *string `json:"-"`
	LastID  *string `json:"-"`
	HasMore *bool   `json:"-"`
}

// ApplyPagination applies offset-based pagination to a BifrostListModelsResponse.
// Uses opaque tokens with LastID validation to ensure cursor integrity.
// Returns the paginated response with properly set NextPageToken.
func (response *BifrostListModelsResponse) ApplyPagination(pageSize int, pageToken string) *BifrostListModelsResponse {
	if response == nil {
		return nil
	}

	totalItems := len(response.Data)

	if pageSize <= 0 {
		return response
	}

	cursor := decodePaginationCursor(pageToken)
	offset := cursor.Offset

	// Validate cursor integrity if LastID is present
	if cursor.LastID != "" && !validatePaginationCursor(cursor, response.Data) {
		// Listing shifted since the cursor was issued: continue after the last
		// returned ID rather than re-emitting earlier rows.
		offset = resumeOffsetAfterLastID(response.Data, cursor.LastID, offset)
	}

	if offset >= totalItems {
		// Return empty page, no next token
		return &BifrostListModelsResponse{
			Data:          []Model{},
			ExtraFields:   response.ExtraFields,
			NextPageToken: "",
			KeyStatuses:   response.KeyStatuses,
		}
	}

	endIndex := offset + pageSize
	if endIndex > totalItems {
		endIndex = totalItems
	}

	paginatedData := response.Data[offset:endIndex]

	paginatedResponse := &BifrostListModelsResponse{
		Data:        paginatedData,
		ExtraFields: response.ExtraFields,
		KeyStatuses: response.KeyStatuses,
	}

	if endIndex < totalItems {
		// Get the last item ID for cursor validation
		var lastID string
		if len(paginatedData) > 0 {
			lastID = paginatedData[len(paginatedData)-1].ID
		}

		nextToken, err := encodePaginationCursor(endIndex, lastID)
		if err == nil {
			paginatedResponse.NextPageToken = nextToken
		}
	} else {
		paginatedResponse.NextPageToken = ""
	}

	return paginatedResponse
}

// BifrostModelRetrieveRequest retrieves a single model's metadata (OpenAI GET /v1/models/{model}).
type BifrostModelRetrieveRequest struct {
	Provider ModelProvider `json:"provider"`
	Model    string        `json:"model"`
}

// BifrostModelRetrieveResponse carries the retrieved model inline, alongside the usual extra fields.
type BifrostModelRetrieveResponse struct {
	Model
	ExtraFields BifrostResponseExtraFields `json:"extra_fields"`
}

// ListingPricing identifies datasheet rows for a model as advertised by one
// provider key, before the catalog resolves the effective price.
type ListingPricing struct {
	ConfiguredName string
	CanonicalSlug  string
	WireAlias      string
}

func (p ListingPricing) Common(other ListingPricing) ListingPricing {
	if p.ConfiguredName != other.ConfiguredName {
		p.ConfiguredName = ""
	}
	if p.CanonicalSlug != other.CanonicalSlug {
		p.CanonicalSlug = ""
		p.WireAlias = ""
	} else if p.WireAlias != other.WireAlias {
		p.WireAlias = ""
	}
	return p
}

func (m Model) ListingPricing() ListingPricing {
	p := ListingPricing{ConfiguredName: m.ConfiguredPricingName}
	if m.CanonicalSlug != nil {
		p.CanonicalSlug = *m.CanonicalSlug
	}
	if m.Alias != nil {
		p.WireAlias = *m.Alias
	}
	return p
}

// ListingSources keeps distinct per-key candidate chains until the datasheet
// can establish whether they resolve to the same effective row.
type ListingSources []ListingPricing

// With returns a union without modifying either listing's backing array.
func (sources ListingSources) With(other ListingSources) ListingSources {
	result := sources
	cloned := false
	for _, source := range other {
		if !slices.Contains(result, source) {
			if !cloned {
				result = slices.Clone(sources)
				cloned = true
			}
			result = append(result, source)
		}
	}
	return result
}

func (m Model) PricingSources() ListingSources {
	if len(m.ListedPrices) != 0 {
		return m.ListedPrices
	}
	return ListingSources{m.ListingPricing()}
}

type Model struct {
	ID                  string             `json:"id"`
	CanonicalSlug       *string            `json:"canonical_slug,omitempty"`
	Name                *string            `json:"name,omitempty"`
	NormalizedName      *string            `json:"normalized_name,omitempty"` // Human-readable name derived from the datasheet base_model (e.g. "Claude Sonnet 4.5")
	Alias               *string            `json:"alias,omitempty"`           // Provider API identifier this model alias maps to (e.g. Azure deployment name, Bedrock ARN)
	Created             *int64             `json:"created,omitempty"`
	ContextLength       *int               `json:"context_length,omitempty"`
	MaxInputTokens      *int               `json:"max_input_tokens,omitempty"`
	MaxOutputTokens     *int               `json:"max_output_tokens,omitempty"`
	Architecture        *Architecture      `json:"architecture,omitempty"`
	IsDeprecated        bool               `json:"is_deprecated,omitempty"`
	ShutdownDate        *string            `json:"shutdown_date,omitempty"` // Provider-announced retirement date
	Pricing             *Pricing           `json:"pricing,omitempty"`
	TopProvider         *TopProvider       `json:"top_provider,omitempty"`
	PerRequestLimits    *PerRequestLimits  `json:"per_request_limits,omitempty"`
	SupportedParameters []string           `json:"supported_parameters,omitempty"`
	DefaultParameters   *DefaultParameters `json:"default_parameters,omitempty"`
	Reasoning           *ModelReasoning    `json:"reasoning,omitempty"`
	HuggingFaceID       *string            `json:"hugging_face_id,omitempty"`
	Description         *string            `json:"description,omitempty"`

	// AdditionalAttributes carries editorial per-model metadata stored on the
	// governance_model_pricing row (e.g. description, tags). Preserved across
	// the 24-hour pricing sync.
	AdditionalAttributes map[string]string `json:"additional_attributes,omitempty"`

	OwnedBy          *string  `json:"owned_by,omitempty"`
	SupportedMethods []string `json:"supported_methods,omitempty"`

	// ProviderExtra carries opaque provider-specific data (e.g. Anthropic capabilities)
	// through the Bifrost pipeline for integration reverse-conversion. Never serialized.
	ProviderExtra json.RawMessage `json:"-"`

	// Internal inputs to catalog enrichment, collected before provider keys are aggregated.
	ConfiguredPricingName string         `json:"-"`
	ListedPrices          ListingSources `json:"-"`
}

type Architecture struct {
	Modality         *string  `json:"modality,omitempty"`
	Tokenizer        *string  `json:"tokenizer,omitempty"`
	InstructType     *string  `json:"instruct_type,omitempty"`
	InputModalities  []string `json:"input_modalities,omitempty"`
	OutputModalities []string `json:"output_modalities,omitempty"`
}

type Pricing struct {
	Prompt            *string `json:"prompt,omitempty"`
	Completion        *string `json:"completion,omitempty"`
	Request           *string `json:"request,omitempty"`
	Image             *string `json:"image,omitempty"`
	WebSearch         *string `json:"web_search,omitempty"`
	InternalReasoning *string `json:"internal_reasoning,omitempty"`
	InputCacheRead    *string `json:"input_cache_read,omitempty"`
	InputCacheWrite   *string `json:"input_cache_write,omitempty"`
}

type TopProvider struct {
	IsModerated         *bool `json:"is_moderated,omitempty"`
	ContextLength       *int  `json:"context_length,omitempty"`
	MaxCompletionTokens *int  `json:"max_completion_tokens,omitempty"`
}

type PerRequestLimits struct {
	PromptTokens     *int `json:"prompt_tokens,omitempty"`
	CompletionTokens *int `json:"completion_tokens,omitempty"`
}

type DefaultParameters struct {
	Temperature      *float64 `json:"temperature,omitempty"`
	TopP             *float64 `json:"top_p,omitempty"`
	FrequencyPenalty *float64 `json:"frequency_penalty,omitempty"`
}

// ModelReasoning describes a model's reasoning capabilities as advertised by
// the provider's list-models API (e.g. OpenRouter's per-model `reasoning`
// object). All fields are optional — providers omit `supported_efforts` /
// `default_effort` for models whose reasoning has no selectable effort level.
type ModelReasoning struct {
	Mandatory        *bool    `json:"mandatory,omitempty"`
	DefaultEnabled   *bool    `json:"default_enabled,omitempty"`
	SupportedEfforts []string `json:"supported_efforts,omitempty"`
	DefaultEffort    *string  `json:"default_effort,omitempty"`
}

// paginationCursor represents the internal cursor structure for pagination.
type paginationCursor struct {
	Offset int    `json:"o"`
	LastID string `json:"l,omitempty"`
}

// encodePaginationCursor creates an opaque base64-encoded page token from cursor data.
// Returns empty string if offset is 0 or negative.
func encodePaginationCursor(offset int, lastID string) (string, error) {
	if offset <= 0 {
		return "", nil
	}

	cursor := paginationCursor{
		Offset: offset,
		LastID: lastID,
	}

	jsonData, err := MarshalSorted(cursor)
	if err != nil {
		return "", fmt.Errorf("failed to marshal pagination cursor: %w", err)
	}

	// Use URL-safe base64 encoding without padding for opaque token
	encoded := base64.RawURLEncoding.EncodeToString(jsonData)
	return encoded, nil
}

// decodePaginationCursor extracts cursor data from an opaque base64-encoded page token.
// Returns cursor with 0 offset for empty or invalid tokens.
func decodePaginationCursor(token string) paginationCursor {
	if token == "" {
		return paginationCursor{}
	}

	// Decode base64
	decoded, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return paginationCursor{}
	}

	var cursor paginationCursor
	if err := Unmarshal(decoded, &cursor); err != nil {
		return paginationCursor{}
	}

	if cursor.Offset < 0 {
		return paginationCursor{}
	}

	return cursor
}

// validatePaginationCursor validates that the cursor matches the expected position in the data.
// Returns true if the cursor is valid, false otherwise.
func validatePaginationCursor(cursor paginationCursor, data []Model) bool {
	if cursor.LastID == "" {
		return true
	}

	if cursor.Offset <= 0 || cursor.Offset > len(data) {
		return false
	}

	prevIndex := cursor.Offset - 1
	if prevIndex >= 0 && prevIndex < len(data) {
		return data[prevIndex].ID == cursor.LastID
	}

	return true
}

// resumeOffsetAfterLastID returns the index at which to resume a page after lastID
// when the listing changed since the cursor was issued. For ID-sorted data it finds the
// first ID greater than lastID (which also handles a removed cursor row). For unsorted
// data it resumes after lastID's new index, or keeps fallback (clamped) if the row is gone.
func resumeOffsetAfterLastID(data []Model, lastID string, fallback int) int {
	if sort.SliceIsSorted(data, func(i, j int) bool { return data[i].ID < data[j].ID }) {
		return sort.Search(len(data), func(i int) bool { return data[i].ID > lastID })
	}
	for i := range data {
		if data[i].ID == lastID {
			return i + 1
		}
	}
	if fallback > len(data) {
		return len(data)
	}
	return fallback
}
