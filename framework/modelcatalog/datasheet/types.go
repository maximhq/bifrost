// Package pricing owns the pricing/model-parameters catalog (compartments A + B + E):
// canonical pricing rows fetched from the upstream datasheet, per-provider
// datasheet-derived model views, supported request types and parameters,
// and scoped pricing overrides. It also computes per-response cost.
//
// The package performs no list-models I/O — that's the live store's domain.
// The hourly sync ticker lives on the composer (ModelCatalog), not here; the
// composer calls SyncFromURL / LoadFromDB / Sync*ModelParams*. Reads are
// hot-path and lock-free where possible.
package datasheet

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/schemas"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
)

// Tier boundaries for tiered token pricing. Matches the upstream datasheet
// keys (input_cost_per_token_above_<N>k_tokens).
const (
	TokenTierAbove272K = 272000
	TokenTierAbove200K = 200000
	TokenTierAbove128K = 128000
	TokenTierAbove100K = 100000
)

// retryBackoffMin is the initial wait before the first retry; subsequent
// retries scale exponentially up to maxBackoff.
const retryBackoffMin = time.Second

// Entry represents a single model's pricing information. Field names and
// JSON tags match the datasheet schema exactly. AdditionalAttributes carries
// editorial metadata stored on the pricing row — never populated from the
// URL datasheet, only from DB reads via the management API.
type Entry struct {
	BaseModel string `json:"base_model,omitempty"`
	Provider  string `json:"provider"`
	Mode      string `json:"mode"`

	ContextLength   *int                  `json:"context_length,omitempty"`
	MaxInputTokens  *int                  `json:"max_input_tokens,omitempty"`
	MaxOutputTokens *int                  `json:"max_output_tokens,omitempty"`
	Architecture    *schemas.Architecture `json:"architecture,omitempty"`
	IsDeprecated    bool                  `json:"is_deprecated,omitempty"`

	// AdditionalAttributes carries editorial metadata stored on the pricing
	// row (e.g. description). Populated from the DB read path only; the
	// json:"-" tag prevents URL datasheet payloads from ever feeding into
	// this field via json.Unmarshal.
	AdditionalAttributes map[string]string `json:"-"`

	Options
}

// UnmarshalJSON handles the special case where search_context_cost_per_query
// may arrive as either a plain float64 or a tiered object
// {"search_context_size_low":…, "search_context_size_medium":…, "search_context_size_high":…}.
func (p *Entry) UnmarshalJSON(data []byte) error {
	type entryAlias Entry
	var raw struct {
		entryAlias
		SearchContextCostPerQuery *struct {
			Low    *float64 `json:"search_context_size_low"`
			Medium *float64 `json:"search_context_size_medium"`
			High   *float64 `json:"search_context_size_high"`
		} `json:"search_context_cost_per_query,omitempty"`
		// Capability flags and modality lists the datasheet ships in place of an
		// architecture block; used to derive Architecture modalities below.
		SupportsVision            *bool    `json:"supports_vision,omitempty"`
		SupportsAudioInput        *bool    `json:"supports_audio_input,omitempty"`
		SupportsVideoInput        *bool    `json:"supports_video_input,omitempty"`
		SupportsPdfInput          *bool    `json:"supports_pdf_input,omitempty"`
		SupportsAudioOutput       *bool    `json:"supports_audio_output,omitempty"`
		SupportedModalities       []string `json:"supported_modalities,omitempty"`
		SupportedInputModalities  []string `json:"supported_input_modalities,omitempty"`
		SupportedOutputModalities []string `json:"supported_output_modalities,omitempty"`
	}
	if err := sonic.Unmarshal(data, &raw); err != nil {
		return err
	}
	*p = Entry(raw.entryAlias)

	// search_context_cost_per_query arrives as a tiered object — all three values are
	// equal for non-Perplexity providers; we prefer medium, then low, then high.
	// Perplexity always returns a pre-computed total_cost so the per-query rate is
	// never consumed for that provider.
	if q := raw.SearchContextCostPerQuery; q != nil {
		switch {
		case q.Medium != nil:
			p.SearchContextCostPerQuery = q.Medium
		case q.Low != nil:
			p.SearchContextCostPerQuery = q.Low
		case q.High != nil:
			p.SearchContextCostPerQuery = q.High
		}
	}
	// Older datasheet rows lack web_search_cost_per_request; fall back to the per-query search rate.
	if p.WebSearchCostPerRequest == nil {
		p.WebSearchCostPerRequest = p.SearchContextCostPerQuery
	}

	// Datasheet rows describe modalities through supports_* flags and
	// supported_*modalities lists rather than an architecture block, so derive
	// Architecture modalities from them. An explicit architecture block wins.
	inputModalities := datasheetInputModalities(raw.SupportsVision, raw.SupportsAudioInput, raw.SupportsVideoInput, raw.SupportsPdfInput,
		raw.SupportedInputModalities, raw.SupportedModalities)
	outputModalities := datasheetOutputModalities(p.Mode, raw.SupportsAudioOutput, raw.SupportedOutputModalities, len(inputModalities) > 0)
	if len(inputModalities) > 0 || len(outputModalities) > 0 {
		if p.Architecture == nil {
			p.Architecture = &schemas.Architecture{}
		}
		if len(p.Architecture.InputModalities) == 0 {
			p.Architecture.InputModalities = inputModalities
		}
		if len(p.Architecture.OutputModalities) == 0 {
			p.Architecture.OutputModalities = outputModalities
		}
	}
	return nil
}

// architectureModalities is the set of modality names the architecture block
// carries. Datasheet values outside it (e.g. "code") are dropped so upstream
// editorial labels never reach /v1/models.
var architectureModalities = []string{"text", "image", "audio", "video", "file", "embeddings"}

// modeOutputModalities is the output a datasheet mode implies when the row has
// no supported_output_modalities list. Modes without a clear output (rerank,
// moderation, ...) are absent and yield no output modalities.
var modeOutputModalities = map[string][]string{
	"chat":                {"text"},
	"responses":           {"text"},
	"completion":          {"text"},
	"text_completion":     {"text"},
	"realtime":            {"text"},
	"audio_transcription": {"text"},
	"image_generation":    {"image"},
	"image_edit":          {"image"},
	"image_variation":     {"image"},
	"video_generation":    {"video"},
	"audio_speech":        {"audio"},
	"embedding":           {"embeddings"},
}

// normalizeModalities appends the lowercased, trimmed modalities of list to dst,
// skipping blanks, duplicates and names outside architectureModalities. "pdf"
// maps to "file", the name the architecture modalities use for document input.
func normalizeModalities(dst []string, list []string) []string {
	for _, m := range list {
		v := strings.ToLower(strings.TrimSpace(m))
		if v == "pdf" {
			v = "file"
		}
		if slices.Contains(architectureModalities, v) && !slices.Contains(dst, v) {
			dst = append(dst, v)
		}
	}
	return dst
}

// datasheetInputModalities returns the input modalities a datasheet row
// advertises. An explicit supported_input_modalities / supported_modalities
// list is authoritative (a transcription row listing only "audio" takes no
// text), with the supports_* input flags added on top, even when every listed
// name was dropped by normalization. Without a list, "text" is assumed and the
// true flags are appended. A row with neither a list nor a true flag returns
// nil, so it carries no architecture.
func datasheetInputModalities(supportsVision, supportsAudio, supportsVideo, supportsPdf *bool, lists ...[]string) []string {
	var modalities []string
	explicit := false
	for _, list := range lists {
		explicit = explicit || len(list) > 0
		modalities = normalizeModalities(modalities, list)
	}
	for _, flag := range []struct {
		set      *bool
		modality string
	}{
		{supportsVision, "image"},
		{supportsAudio, "audio"},
		{supportsVideo, "video"},
		{supportsPdf, "file"},
	} {
		if flag.set == nil || !*flag.set || slices.Contains(modalities, flag.modality) {
			continue
		}
		if !explicit && len(modalities) == 0 {
			modalities = append(modalities, "text")
		}
		modalities = append(modalities, flag.modality)
	}
	return modalities
}

// datasheetOutputModalities returns the output modalities a datasheet row
// advertises: its supported_output_modalities list or, when the row has no
// such list and carries other modality data (hasInput or
// supports_audio_output), the output its mode implies. An explicit list wins
// even when every listed name was dropped by normalization.
// supports_audio_output adds "audio" either way.
func datasheetOutputModalities(mode string, supportsAudioOutput *bool, list []string, hasInput bool) []string {
	modalities := normalizeModalities(nil, list)
	audioOut := supportsAudioOutput != nil && *supportsAudioOutput
	if len(list) == 0 && (hasInput || audioOut) {
		modalities = normalizeModalities(nil, modeOutputModalities[strings.ToLower(mode)])
	}
	if audioOut && !slices.Contains(modalities, "audio") {
		modalities = append(modalities, "audio")
	}
	return modalities
}

// Options holds every individual cost field. Embedded into Entry and reused
// as the patch shape for Override.
type Options struct {
	// Costs - Text
	InputCostPerToken           *float64 `json:"input_cost_per_token,omitempty"`
	OutputCostPerToken          *float64 `json:"output_cost_per_token,omitempty"`
	InputCostPerTokenBatches    *float64 `json:"input_cost_per_token_batches,omitempty"`
	OutputCostPerTokenBatches   *float64 `json:"output_cost_per_token_batches,omitempty"`
	InputCostPerTokenPriority   *float64 `json:"input_cost_per_token_priority,omitempty"`
	OutputCostPerTokenPriority  *float64 `json:"output_cost_per_token_priority,omitempty"`
	InputCostPerTokenUltrafast  *float64 `json:"input_cost_per_token_ultrafast,omitempty"`
	OutputCostPerTokenUltrafast *float64 `json:"output_cost_per_token_ultrafast,omitempty"`
	InputCostPerTokenFlex       *float64 `json:"input_cost_per_token_flex,omitempty"`
	OutputCostPerTokenFlex      *float64 `json:"output_cost_per_token_flex,omitempty"`
	// Deferred tier (Vertex Interactions service_tier "deferred").
	InputCostPerTokenDeferred  *float64 `json:"input_cost_per_token_deferred,omitempty"`
	OutputCostPerTokenDeferred *float64 `json:"output_cost_per_token_deferred,omitempty"`
	// Decision requests on a model whose row is another mode (OpenAI's gpt-6-luna
	// is a chat row served natively on /v1/decisions). See computeDecisionCost.
	InputCostPerTokenDecisions  *float64 `json:"input_cost_per_token_decisions,omitempty"`
	OutputCostPerTokenDecisions *float64 `json:"output_cost_per_token_decisions,omitempty"`
	// Fast mode (Anthropic research preview, speed:"fast" on Opus 4.6/4.7/4.8).
	// Flat rate across the full context window — no 128k/200k/272k tiering.
	InputCostPerTokenFast  *float64 `json:"input_cost_per_token_fast,omitempty"`
	OutputCostPerTokenFast *float64 `json:"output_cost_per_token_fast,omitempty"`
	InputCostPerCharacter  *float64 `json:"input_cost_per_character,omitempty"`
	// Costs - 128k Tier
	InputCostPerTokenAbove128kTokens          *float64 `json:"input_cost_per_token_above_128k_tokens,omitempty"`
	InputCostPerImageAbove128kTokens          *float64 `json:"input_cost_per_image_above_128k_tokens,omitempty"`
	InputCostPerVideoPerSecondAbove128kTokens *float64 `json:"input_cost_per_video_per_second_above_128k_tokens,omitempty"`
	InputCostPerAudioPerSecondAbove128kTokens *float64 `json:"input_cost_per_audio_per_second_above_128k_tokens,omitempty"`
	OutputCostPerTokenAbove128kTokens         *float64 `json:"output_cost_per_token_above_128k_tokens,omitempty"`
	// Costs - 100k Tier
	InputCostPerTokenAbove100kTokens  *float64 `json:"input_cost_per_token_above_100k_tokens,omitempty"`
	OutputCostPerTokenAbove100kTokens *float64 `json:"output_cost_per_token_above_100k_tokens,omitempty"`
	// Costs - 200k Tier
	InputCostPerTokenAbove200kTokens          *float64 `json:"input_cost_per_token_above_200k_tokens,omitempty"`
	InputCostPerTokenAbove200kTokensPriority  *float64 `json:"input_cost_per_token_above_200k_tokens_priority,omitempty"`
	OutputCostPerTokenAbove200kTokens         *float64 `json:"output_cost_per_token_above_200k_tokens,omitempty"`
	OutputCostPerTokenAbove200kTokensPriority *float64 `json:"output_cost_per_token_above_200k_tokens_priority,omitempty"`
	InputCostPerTokenAbove200kTokensDeferred  *float64 `json:"input_cost_per_token_above_200k_tokens_deferred,omitempty"`
	OutputCostPerTokenAbove200kTokensDeferred *float64 `json:"output_cost_per_token_above_200k_tokens_deferred,omitempty"`
	// Costs - 272k Tier
	InputCostPerTokenAbove272kTokens           *float64 `json:"input_cost_per_token_above_272k_tokens,omitempty"`
	InputCostPerTokenAbove272kTokensPriority   *float64 `json:"input_cost_per_token_above_272k_tokens_priority,omitempty"`
	InputCostPerTokenFlexAbove272kTokens       *float64 `json:"input_cost_per_token_flex_above_272k_tokens,omitempty"`
	OutputCostPerTokenAbove272kTokens          *float64 `json:"output_cost_per_token_above_272k_tokens,omitempty"`
	OutputCostPerTokenAbove272kTokensPriority  *float64 `json:"output_cost_per_token_above_272k_tokens_priority,omitempty"`
	OutputCostPerTokenFlexAbove272kTokens      *float64 `json:"output_cost_per_token_flex_above_272k_tokens,omitempty"`
	InputCostPerTokenAbove272kTokensUltrafast  *float64 `json:"input_cost_per_token_above_272k_tokens_ultrafast,omitempty"`
	OutputCostPerTokenAbove272kTokensUltrafast *float64 `json:"output_cost_per_token_above_272k_tokens_ultrafast,omitempty"`

	// Costs - Cache
	CacheCreationInputTokenCost                        *float64 `json:"cache_creation_input_token_cost,omitempty"`
	CacheReadInputTokenCost                            *float64 `json:"cache_read_input_token_cost,omitempty"`
	CacheCreationInputTokenCostAbove200kTokens         *float64 `json:"cache_creation_input_token_cost_above_200k_tokens,omitempty"`
	CacheReadInputTokenCostAbove200kTokens             *float64 `json:"cache_read_input_token_cost_above_200k_tokens,omitempty"`
	CacheReadInputTokenCostAbove200kTokensPriority     *float64 `json:"cache_read_input_token_cost_above_200k_tokens_priority,omitempty"`
	CacheCreationInputTokenCostAbove1hr                *float64 `json:"cache_creation_input_token_cost_above_1hr,omitempty"`
	CacheCreationInputTokenCostAbove1hrAbove200kTokens *float64 `json:"cache_creation_input_token_cost_above_1hr_above_200k_tokens,omitempty"`
	CacheCreationInputTokenCostAbove100kTokens         *float64 `json:"cache_creation_input_token_cost_above_100k_tokens,omitempty"`
	CacheReadInputTokenCostAbove100kTokens             *float64 `json:"cache_read_input_token_cost_above_100k_tokens,omitempty"`
	CacheCreationInputTokenCostAbove1hrAbove100kTokens *float64 `json:"cache_creation_input_token_cost_above_1hr_above_100k_tokens,omitempty"`
	CacheCreationInputAudioTokenCost                   *float64 `json:"cache_creation_input_audio_token_cost,omitempty"`
	CacheReadInputTokenCostPriority                    *float64 `json:"cache_read_input_token_cost_priority,omitempty"`
	CacheReadInputTokenCostUltrafast                   *float64 `json:"cache_read_input_token_cost_ultrafast,omitempty"`
	CacheReadInputTokenCostFlex                        *float64 `json:"cache_read_input_token_cost_flex,omitempty"`
	CacheReadInputTokenCostDeferred                    *float64 `json:"cache_read_input_token_cost_deferred,omitempty"`
	CacheReadInputTokenCostAbove200kTokensDeferred     *float64 `json:"cache_read_input_token_cost_above_200k_tokens_deferred,omitempty"`
	CacheReadInputImageTokenCost                       *float64 `json:"cache_read_input_image_token_cost,omitempty"`
	CacheReadInputTokenCostAbove272kTokens             *float64 `json:"cache_read_input_token_cost_above_272k_tokens,omitempty"`
	CacheReadInputTokenCostAbove272kTokensPriority     *float64 `json:"cache_read_input_token_cost_above_272k_tokens_priority,omitempty"`
	CacheReadInputTokenCostFlexAbove272kTokens         *float64 `json:"cache_read_input_token_cost_flex_above_272k_tokens,omitempty"`
	CacheReadInputTokenCostAbove272kTokensUltrafast    *float64 `json:"cache_read_input_token_cost_above_272k_tokens_ultrafast,omitempty"`
	// OpenAI cache-write (cache-creation) tiered rates, added with gpt-5.6.
	CacheCreationInputTokenCostAbove272kTokens          *float64 `json:"cache_creation_input_token_cost_above_272k_tokens,omitempty"`
	CacheCreationInputTokenCostFlex                     *float64 `json:"cache_creation_input_token_cost_flex,omitempty"`
	CacheCreationInputTokenCostFlexAbove272kTokens      *float64 `json:"cache_creation_input_token_cost_flex_above_272k_tokens,omitempty"`
	CacheCreationInputTokenCostPriority                 *float64 `json:"cache_creation_input_token_cost_priority,omitempty"`
	CacheCreationInputTokenCostAbove272kTokensPriority  *float64 `json:"cache_creation_input_token_cost_above_272k_tokens_priority,omitempty"`
	CacheCreationInputTokenCostUltrafast                *float64 `json:"cache_creation_input_token_cost_ultrafast,omitempty"`
	CacheCreationInputTokenCostAbove272kTokensUltrafast *float64 `json:"cache_creation_input_token_cost_above_272k_tokens_ultrafast,omitempty"`
	// Fast mode (Anthropic) cache rates — flat across the full context window, no tiering.
	CacheCreationInputTokenCostFast         *float64 `json:"cache_creation_input_token_cost_fast,omitempty"`
	CacheCreationInputTokenCostAbove1hrFast *float64 `json:"cache_creation_input_token_cost_above_1hr_fast,omitempty"`
	CacheReadInputTokenCostFast             *float64 `json:"cache_read_input_token_cost_fast,omitempty"`
	// OpenAI 12h cache-write rates (prompt_cache_breakpoint.ttl "12h"), tiered like the 30m rates.
	CacheCreationInputTokenCostAbove12hr                         *float64 `json:"cache_creation_input_token_cost_above_12hr,omitempty"`
	CacheCreationInputTokenCostAbove12hrAbove272kTokens          *float64 `json:"cache_creation_input_token_cost_above_12hr_above_272k_tokens,omitempty"`
	CacheCreationInputTokenCostAbove12hrPriority                 *float64 `json:"cache_creation_input_token_cost_above_12hr_priority,omitempty"`
	CacheCreationInputTokenCostAbove12hrAbove272kTokensPriority  *float64 `json:"cache_creation_input_token_cost_above_12hr_above_272k_tokens_priority,omitempty"`
	CacheCreationInputTokenCostAbove12hrFlex                     *float64 `json:"cache_creation_input_token_cost_above_12hr_flex,omitempty"`
	CacheCreationInputTokenCostAbove12hrAbove272kTokensFlex      *float64 `json:"cache_creation_input_token_cost_above_12hr_above_272k_tokens_flex,omitempty"`
	CacheCreationInputTokenCostAbove12hrUltrafast                *float64 `json:"cache_creation_input_token_cost_above_12hr_ultrafast,omitempty"`
	CacheCreationInputTokenCostAbove12hrAbove272kTokensUltrafast *float64 `json:"cache_creation_input_token_cost_above_12hr_above_272k_tokens_ultrafast,omitempty"`

	// Costs - Image
	InputCostPerImage                             *float64 `json:"input_cost_per_image,omitempty"`
	InputCostPerPixel                             *float64 `json:"input_cost_per_pixel,omitempty"`
	OutputCostPerImage                            *float64 `json:"output_cost_per_image,omitempty"`
	OutputCostPerPixel                            *float64 `json:"output_cost_per_pixel,omitempty"`
	OutputCostPerImagePremiumImage                *float64 `json:"output_cost_per_image_premium_image,omitempty"`
	OutputCostPerImageAbove512x512Pixels          *float64 `json:"output_cost_per_image_above_512_and_512_pixels,omitempty"`
	OutputCostPerImageAbove512x512PixelsPremium   *float64 `json:"output_cost_per_image_above_512_and_512_pixels_and_premium_image,omitempty"`
	OutputCostPerImageAbove1024x1024Pixels        *float64 `json:"output_cost_per_image_above_1024_and_1024_pixels,omitempty"`
	OutputCostPerImageAbove1024x1024PixelsPremium *float64 `json:"output_cost_per_image_above_1024_and_1024_pixels_and_premium_image,omitempty"`
	OutputCostPerImageAbove1024x1536Pixels        *float64 `json:"output_cost_per_image_above_1024_and_1536_pixels,omitempty"`
	OutputCostPerImageAbove1536x1024Pixels        *float64 `json:"output_cost_per_image_above_1536_and_1024_pixels,omitempty"`
	OutputCostPerImageAbove2048x2048Pixels        *float64 `json:"output_cost_per_image_above_2048_and_2048_pixels,omitempty"`
	OutputCostPerImageAbove4096x4096Pixels        *float64 `json:"output_cost_per_image_above_4096_and_4096_pixels,omitempty"`
	OutputCostPerImageAbove4Megapixels            *float64 `json:"output_cost_per_image_above_4_megapixels,omitempty"`
	OutputCostPerImageAbove8Megapixels            *float64 `json:"output_cost_per_image_above_8_megapixels,omitempty"`
	OutputCostPerImageAbove16Megapixels           *float64 `json:"output_cost_per_image_above_16_megapixels,omitempty"`
	OutputCostPerImageAbove32Megapixels           *float64 `json:"output_cost_per_image_above_32_megapixels,omitempty"`
	OutputCostPerImageAbove64Megapixels           *float64 `json:"output_cost_per_image_above_64_megapixels,omitempty"`
	OutputCostPerImageLowQuality                  *float64 `json:"output_cost_per_image_low_quality,omitempty"`
	OutputCostPerImageMediumQuality               *float64 `json:"output_cost_per_image_medium_quality,omitempty"`
	OutputCostPerImageHighQuality                 *float64 `json:"output_cost_per_image_high_quality,omitempty"`
	OutputCostPerImageAutoQuality                 *float64 `json:"output_cost_per_image_auto_quality,omitempty"`
	InputCostPerImageToken                        *float64 `json:"input_cost_per_image_token,omitempty"`
	OutputCostPerImageToken                       *float64 `json:"output_cost_per_image_token,omitempty"`

	// Costs - Image, joint size and quality. These are the most specific
	// per-image rates: they win over the quality-only and size-only rates
	// above, since upstream prices size and quality together.
	OutputCostPerImageAbove1024x1024PixelsLowQuality      *float64 `json:"output_cost_per_image_above_1024_and_1024_pixels_low_quality,omitempty"`
	OutputCostPerImageAbove1024x1536PixelsLowQuality      *float64 `json:"output_cost_per_image_above_1024_and_1536_pixels_low_quality,omitempty"`
	OutputCostPerImageAbove1536x1024PixelsLowQuality      *float64 `json:"output_cost_per_image_above_1536_and_1024_pixels_low_quality,omitempty"`
	OutputCostPerImageAbove1024x1024PixelsMediumQuality   *float64 `json:"output_cost_per_image_above_1024_and_1024_pixels_medium_quality,omitempty"`
	OutputCostPerImageAbove1024x1536PixelsMediumQuality   *float64 `json:"output_cost_per_image_above_1024_and_1536_pixels_medium_quality,omitempty"`
	OutputCostPerImageAbove1536x1024PixelsMediumQuality   *float64 `json:"output_cost_per_image_above_1536_and_1024_pixels_medium_quality,omitempty"`
	OutputCostPerImageAbove1024x1024PixelsHighQuality     *float64 `json:"output_cost_per_image_above_1024_and_1024_pixels_high_quality,omitempty"`
	OutputCostPerImageAbove1024x1536PixelsHighQuality     *float64 `json:"output_cost_per_image_above_1024_and_1536_pixels_high_quality,omitempty"`
	OutputCostPerImageAbove1536x1024PixelsHighQuality     *float64 `json:"output_cost_per_image_above_1536_and_1024_pixels_high_quality,omitempty"`
	OutputCostPerImageAbove1024x1024PixelsStandardQuality *float64 `json:"output_cost_per_image_above_1024_and_1024_pixels_standard_quality,omitempty"`
	OutputCostPerImageAbove1024x1536PixelsStandardQuality *float64 `json:"output_cost_per_image_above_1024_and_1536_pixels_standard_quality,omitempty"`
	OutputCostPerImageAbove1536x1024PixelsStandardQuality *float64 `json:"output_cost_per_image_above_1536_and_1024_pixels_standard_quality,omitempty"`

	// Costs - Audio/Video
	InputCostPerAudioToken      *float64 `json:"input_cost_per_audio_token,omitempty"`
	InputCostPerAudioPerSecond  *float64 `json:"input_cost_per_audio_per_second,omitempty"`
	InputCostPerSecond          *float64 `json:"input_cost_per_second,omitempty"`
	InputCostPerVideoPerSecond  *float64 `json:"input_cost_per_video_per_second,omitempty"`
	OutputCostPerAudioToken     *float64 `json:"output_cost_per_audio_token,omitempty"`
	OutputCostPerVideoPerSecond *float64 `json:"output_cost_per_video_per_second,omitempty"`
	OutputCostPerSecond         *float64 `json:"output_cost_per_second,omitempty"`

	// Azure Voice Live rates, used on Voice Live turns in place of the matching rates above when set. The
	// speech rates price the audio Azure Speech handled.
	InputCostPerTokenVoiceLive                     *float64 `json:"input_cost_per_token_voice_live,omitempty"`
	OutputCostPerTokenVoiceLive                    *float64 `json:"output_cost_per_token_voice_live,omitempty"`
	CacheReadInputTokenCostVoiceLive               *float64 `json:"cache_read_input_token_cost_voice_live,omitempty"`
	InputCostPerAudioTokenVoiceLive                *float64 `json:"input_cost_per_audio_token_voice_live,omitempty"`
	OutputCostPerAudioTokenVoiceLive               *float64 `json:"output_cost_per_audio_token_voice_live,omitempty"`
	InputCostPerStandardSpeechAudioTokenVoiceLive  *float64 `json:"input_cost_per_standard_speech_audio_token_voice_live,omitempty"`
	OutputCostPerStandardSpeechAudioTokenVoiceLive *float64 `json:"output_cost_per_standard_speech_audio_token_voice_live,omitempty"`
	InputCostPerCustomSpeechAudioTokenVoiceLive    *float64 `json:"input_cost_per_custom_speech_audio_token_voice_live,omitempty"`
	OutputCostPerCustomSpeechAudioTokenVoiceLive   *float64 `json:"output_cost_per_custom_speech_audio_token_voice_live,omitempty"`

	// Realtime avatar rates, per billable second an avatar runs.
	OutputCostPerAvatarSecond       *float64 `json:"output_cost_per_avatar_second,omitempty"`
	OutputCostPerCustomAvatarSecond *float64 `json:"output_cost_per_custom_avatar_second,omitempty"` // Falls back to OutputCostPerAvatarSecond

	// Resolution-banded video output rates, matched on the short edge of the response's
	// size. Absent band falls back to OutputCostPerVideoPerSecond, then OutputCostPerSecond.
	OutputCostPerVideoPerSecond480p  *float64 `json:"output_cost_per_video_per_second_480p,omitempty"`
	OutputCostPerVideoPerSecond720p  *float64 `json:"output_cost_per_video_per_second_720p,omitempty"`
	OutputCostPerVideoPerSecond1024p *float64 `json:"output_cost_per_video_per_second_1024p,omitempty"`
	OutputCostPerVideoPerSecond1080p *float64 `json:"output_cost_per_video_per_second_1080p,omitempty"`
	OutputCostPerVideoPerSecond4k    *float64 `json:"output_cost_per_video_per_second_4k,omitempty"`

	// Per-token video output rate, for providers that meter video in tokens (BytePlus Seedance).
	// Takes precedence over OutputCostPerToken for video output tokens.
	OutputCostPerVideoToken *float64 `json:"output_cost_per_video_token,omitempty"`

	// Costs - Other.
	//
	// SearchContextCostPerQuery is stored as a single float64, but the upstream datasheet
	// represents it as a tiered object. See Entry.UnmarshalJSON.
	SearchContextCostPerQuery *float64 `json:"search_context_cost_per_query,omitempty"`
	// WebSearchCostPerRequest prices each server-side web search call (usage.tool_usage.web_search.num_requests).
	WebSearchCostPerRequest       *float64 `json:"web_search_cost_per_request,omitempty"`
	CodeInterpreterCostPerSession *float64 `json:"code_interpreter_cost_per_session,omitempty"`
	// InputCostPerQuery is the per-query rate rerank models bill on. Cohere and Bedrock both
	// define a query (a "search unit") as one query against up to 100 document chunks, so a
	// request over that many chunks bills as several queries. It is unrelated to
	// SearchContextCostPerQuery, which prices web-search context on chat models.
	//
	// Not applicable to Vertex: its Ranking API bills "ranking units" derived from record count
	// and title/content size, so a flat per-query rate would misprice every call.
	InputCostPerQuery        *float64 `json:"input_cost_per_query,omitempty"`
	InferenceGeoUSMultiplier *float64 `json:"inference_geo_us_multiplier,omitempty"`
	// RegionalProcessingUpliftMultiplierUS and EU scale usage-based costs (not flat fees) when the provider serves
	// the request from its US or EU processing region (OpenAI data residency endpoints).
	RegionalProcessingUpliftMultiplierUS *float64 `json:"regional_processing_uplift_multiplier_us,omitempty"`
	RegionalProcessingUpliftMultiplierEU *float64 `json:"regional_processing_uplift_multiplier_eu,omitempty"`
	// CostPerRequest is a flat fee added once per billed request, on top of
	// whatever usage-based cost the request otherwise computes to.
	CostPerRequest *float64 `json:"cost_per_request,omitempty"`

	// Costs - OCR
	OCRCostPerPage        *float64 `json:"ocr_cost_per_page,omitempty"`
	AnnotationCostPerPage *float64 `json:"annotation_cost_per_page,omitempty"`

	// Costs - Time of day
	//
	// OffPeakCostMultiplier scales every usage-based charge when the request
	// falls outside the PeakHours windows. Every other rate on this struct is
	// the PEAK price, so the multiplier is expected to be in (0, 1] — 0.5 for
	// DeepSeek's 50% off-peak discount. Both fields must be present for a
	// discount to apply; either one alone bills at peak.
	OffPeakCostMultiplier *float64           `json:"off_peak_cost_multiplier,omitempty"`
	PeakHours             *PeakHoursSchedule `json:"peak_hours,omitempty"`
}

// PeakHoursSchedule and PeakHoursWindow are defined in the configstore tables
// package (TableModelPricing has to reference them and datasheet already
// imports tables, so the dependency can only run that way). Aliased here so
// the datasheet JSON shape reads as one self-contained type set.
type (
	PeakHoursSchedule = configstoreTables.PeakHoursSchedule
	PeakHoursWindow   = configstoreTables.PeakHoursWindow
)

// LookupScopes carries the runtime identifiers used to resolve scoped pricing
// overrides during cost calculation.
type LookupScopes struct {
	UserID        string
	VirtualKeyID  string
	SelectedKeyID string
	Provider      string
	// BilledAt is the instant used to decide peak vs off-peak for models that
	// carry a PeakHours schedule. It is the request's START time, not the
	// completion time: that keeps pricing deterministic and reproducible, makes
	// streaming and non-streaming agree, and matches the timestamp users see in
	// logs. A long stream that crosses a window boundary bills entirely at its
	// start-time rate. The zero value means "unknown" and falls back to the
	// wall clock at evaluation time.
	BilledAt time.Time
}

// LookupScopesFromContext builds a LookupScopes from a BifrostContext. Reads
// the governance virtual key ID (not the raw VK token), the selected key ID,
// and the resolved calling user ID. provider should be the provider name
// string (e.g. "openai"); pass "" if unavailable. Returns nil only when ctx
// is nil. An empty scopes value is still returned when all fields are empty
// so global-scope overrides remain evaluable.
//
// NOT SAFE in a goroutine — reads from ctx which is cancelled when the
// request ends. Call synchronously in PostHooks and pass the result by value
// to anything that may outlive the request.
func LookupScopesFromContext(ctx *schemas.BifrostContext, provider string) *LookupScopes {
	if ctx == nil {
		return nil
	}
	userID := grantUserID(ctx)
	if userID == "" {
		userID, _ = ctx.Value(schemas.BifrostContextKeyUserID).(string)
	}
	virtualKeyID, _ := ctx.Value(schemas.BifrostContextKeyGovernanceVirtualKeyID).(string)
	selectedKeyID, _ := ctx.Value(schemas.BifrostContextKeySelectedKeyID).(string)
	billedAt, _ := ctx.Value(schemas.BifrostContextKeyRequestStartTime).(time.Time)
	return &LookupScopes{
		UserID:        userID,
		VirtualKeyID:  virtualKeyID,
		SelectedKeyID: selectedKeyID,
		Provider:      provider,
		BilledAt:      billedAt,
	}
}

// grantUserID returns the user the request's grant attributes it to, or "" when
// the context carries no grant, no identity, or no user. Callers fall back to the
// deprecated BifrostContextKeyUserID for contexts built without a grant.
func grantUserID(ctx *schemas.BifrostContext) string {
	g := ctx.Grant()
	if g == nil {
		return ""
	}
	identity := g.Identity()
	if identity == nil {
		return ""
	}
	if user := identity.User(); user != nil {
		return user.ID
	}
	return ""
}

// ScopeKind identifies which governance scope an override applies to.
type ScopeKind string

const (
	ScopeKindGlobal                ScopeKind = "global"
	ScopeKindProvider              ScopeKind = "provider"
	ScopeKindProviderKey           ScopeKind = "provider_key"
	ScopeKindVirtualKey            ScopeKind = "virtual_key"
	ScopeKindVirtualKeyProvider    ScopeKind = "virtual_key_provider"
	ScopeKindVirtualKeyProviderKey ScopeKind = "virtual_key_provider_key"
	// The user scope family targets the resolved calling user. It ranks
	// below the virtual-key family and above the provider scopes during
	// resolution: virtual-key pricing is checked first, then the user's.
	// Within the family, more identifiers = more specific.
	ScopeKindUser            ScopeKind = "user"
	ScopeKindUserProvider    ScopeKind = "user_provider"
	ScopeKindUserProviderKey ScopeKind = "user_provider_key"
)

// MatchType controls how an override pattern is matched against model names.
type MatchType string

const (
	MatchTypeExact    MatchType = "exact"
	MatchTypeWildcard MatchType = "wildcard"
)

// Override describes a scoped pricing override shared across config storage,
// model catalog compilation, and governance APIs.
type Override struct {
	ID            string                `json:"id"`
	Name          string                `json:"name"`
	ScopeKind     ScopeKind             `json:"scope_kind"`
	UserID        *string               `json:"user_id,omitempty"`
	VirtualKeyID  *string               `json:"virtual_key_id,omitempty"`
	ProviderID    *string               `json:"provider_id,omitempty"`
	ProviderKeyID *string               `json:"provider_key_id,omitempty"`
	MatchType     MatchType             `json:"match_type"`
	Pattern       string                `json:"pattern"`
	RequestTypes  []schemas.RequestType `json:"request_types,omitempty"`
	Options       Options               `json:"options"`
}

// serviceTier captures the OpenAI service_tier value from a response.
// Add new tier flags here as OpenAI introduces them.
type serviceTier struct {
	isPriority  bool // true when service_tier == "priority" or "fast" (OpenAI renamed Priority to Fast on 2026-07-30)
	isFlex      bool // true when service_tier == "flex"
	isDeferred  bool // true when service_tier == "deferred" (Vertex Interactions)
	isUltrafast bool // true when service_tier == "ultrafast"
	isFast      bool // true when usage.speed == "fast" (Anthropic fast mode)
	// processing region that served the request, lowercased ("us", "eu"); selects the regional uplift multiplier
	inferenceGeo string
	// true when ExtraFields.PricingSurface == voice_live; the turn uses the model's _voice_live rates
	voiceLive bool
}

// costInput holds the extracted usage data from a BifrostResponse,
// normalized for the pricing engine.
type costInput struct {
	usage               *schemas.BifrostLLMUsage
	audioTextInputChars int
	audioSeconds        *float64
	audioTokenDetails   *schemas.TranscriptionUsageInputTokenDetails
	imageUsage          *schemas.ImageUsage
	imageSize           string // e.g. "1024x1024", used for per-pixel pricing
	imageQuality        string // "low", "medium", "high", "auto" (gpt-image-1.5); empty = use base rate
	videoSeconds        *int
	videoSize           string // e.g. "1920x1080", used for resolution-banded video pricing
	videoCount          int    // generated clips on the response; 0 until the job returns them
	// videoStatus is the job's lifecycle status. A video is billed at settlement,
	// not at submission, so a non-terminal status prices to nothing.
	videoStatus       schemas.VideoStatus
	ocrProcessedPages *int
	ocrIsAnnotated    *bool
	avatar            *schemas.AvatarUsage
	// containerIdentifierString, when non-empty, replaces the actual requested/resolved
	// model names during pricing lookup. Used for request types whose cost is not
	// tied to a specific model. Currently only used for container creates.
	containerIdentifierString string
	tier                      serviceTier
}

// customPricingEntry is one flattened override ready for lookup.
type customPricingEntry struct {
	id            string
	scopeKind     ScopeKind
	userID        string
	virtualKeyID  string
	providerID    string
	providerKeyID string
	pattern       string // exact model name, or wildcard prefix (trailing * stripped)
	wildcard      bool
	requestModes  map[string]struct{} // always non-nil for valid overrides
	options       Options
}

// customPricingData is the in-memory lookup structure for pricing overrides.
// Exact matches are indexed by model name; wildcards are a flat slice.
type customPricingData struct {
	exact    map[string][]customPricingEntry
	wildcard []customPricingEntry
}

// --- private helpers (shared across pricing/*.go files) ---

// makeKey is the exact-spelling composite key, model|provider|mode. It keeps the
// casing, matching the database's case-sensitive unique index.
func makeKey(model, provider, mode string) string {
	return model + "|" + provider + "|" + mode
}

// makeKeyNormalized is makeKey lowercased, the key pricingData uses so a model
// name matches its row in any casing.
func makeKeyNormalized(model, provider, mode string) string {
	return strings.ToLower(makeKey(model, provider, mode))
}

// normalizeProvider folds equivalent provider identifiers onto the canonical
// provider name used by the pricing catalog.
func normalizeProvider(p string) string {
	switch {
	case strings.Contains(p, "together"):
		return "together_ai"
	case strings.Contains(p, "vertex_ai") || p == "google-vertex":
		return string(schemas.Vertex)
	case strings.Contains(p, "bedrock"):
		return string(schemas.Bedrock)
	case strings.Contains(p, "cohere"):
		return string(schemas.Cohere)
	case strings.Contains(p, "runwayml"):
		return string(schemas.Runway)
	case strings.Contains(p, "fireworks_ai"):
		return string(schemas.Fireworks)
	case strings.Contains(p, "github_copilot"):
		return string(schemas.GithubCopilot)
	default:
		return p
	}
}

// pricingLookupModes are the modes normalizeRequestType maps requests to, the
// only modes a pricing lookup ever asks for.
var pricingLookupModes = map[string]struct{}{
	"completion": {}, "chat": {}, "responses": {}, "embedding": {}, "rerank": {}, "decisions": {},
	"audio_speech": {}, "audio_transcription": {}, "image_generation": {}, "image_edit": {},
	"video_generation": {}, "ocr": {}, "container_create": {}, "live": {},
}

// PricingLookupModes returns the pricing modes, sorted.
func PricingLookupModes() []string {
	modes := make([]string, 0, len(pricingLookupModes))
	for mode := range pricingLookupModes {
		modes = append(modes, mode)
	}
	slices.Sort(modes)
	return modes
}

// IsPricingLookupMode reports whether requests are ever priced under mode.
func IsPricingLookupMode(mode string) bool {
	_, ok := pricingLookupModes[mode]
	return ok
}

// normalizeRequestType collapses streaming and non-streaming variants of a
// request type to a single pricing mode string.
func normalizeRequestType(reqType schemas.RequestType) string {
	switch reqType {
	case schemas.TextCompletionRequest, schemas.TextCompletionStreamRequest:
		return "completion"
	case schemas.ChatCompletionRequest, schemas.ChatCompletionStreamRequest, schemas.BatchResultsRequest:
		return "chat"
	case schemas.ResponsesRequest, schemas.ResponsesStreamRequest, schemas.WebSocketResponsesRequest, schemas.RealtimeRequest, schemas.CompactionRequest:
		return "responses"
	case schemas.EmbeddingRequest:
		return "embedding"
	case schemas.RerankRequest:
		return "rerank"
	case schemas.DecisionRequest:
		return "decisions"
	case schemas.SpeechRequest, schemas.SpeechStreamRequest:
		return "audio_speech"
	case schemas.TranscriptionRequest, schemas.TranscriptionStreamRequest:
		return "audio_transcription"
	case schemas.ImageGenerationRequest, schemas.ImageGenerationStreamRequest, schemas.ImageVariationRequest:
		return "image_generation"
	case schemas.ImageEditRequest, schemas.ImageEditStreamRequest:
		return "image_edit"
	case schemas.VideoGenerationRequest, schemas.VideoRemixRequest, schemas.VideoEditRequest:
		return "video_generation"
	case schemas.OCRRequest:
		return "ocr"
	case schemas.ContainerCreateRequest:
		return "container_create"
	case schemas.LiveRequest:
		return "live"
	}
	return "unknown"
}

// chatResponsesFallbackMode returns the counterpart pricing mode for request
// types that providers serve over both the chat-completions and the responses
// API. Many models carry a datasheet row under only one of the two modes (e.g.
// bedrock's openai.gpt-5.5 ships as responses-only), so a lookup that misses in
// its own mode retries under the counterpart rather than pricing at zero.
// Decision requests retry under chat: a model served natively on a decisions
// endpoint carries its decision rates on its chat row (see computeDecisionCost), and
// one answered by emulation is billed as the chat call it is. A model with
// only a responses row stays unpriced for decisions.
// Returns false for request types with no such counterpart.
func chatResponsesFallbackMode(reqType schemas.RequestType) (string, bool) {
	switch reqType {
	case schemas.ResponsesRequest, schemas.ResponsesStreamRequest, schemas.WebSocketResponsesRequest, schemas.RealtimeRequest, schemas.CompactionRequest:
		return normalizeRequestType(schemas.ChatCompletionRequest), true
	case schemas.ChatCompletionRequest, schemas.ChatCompletionStreamRequest:
		return normalizeRequestType(schemas.ResponsesRequest), true
	case schemas.DecisionRequest:
		return normalizeRequestType(schemas.ChatCompletionRequest), true
	}
	return "", false
}

// normalizeStreamRequestType maps a stream variant to its non-stream base type.
// Idempotent — passing a non-stream type returns it unchanged.
func normalizeStreamRequestType(rt schemas.RequestType) schemas.RequestType {
	switch rt {
	case schemas.TextCompletionStreamRequest:
		return schemas.TextCompletionRequest
	case schemas.ChatCompletionStreamRequest:
		return schemas.ChatCompletionRequest
	case schemas.ResponsesStreamRequest, schemas.WebSocketResponsesRequest:
		return schemas.ResponsesRequest
	case schemas.RealtimeRequest:
		return schemas.RealtimeRequest
	case schemas.SpeechStreamRequest:
		return schemas.SpeechRequest
	case schemas.TranscriptionStreamRequest:
		return schemas.TranscriptionRequest
	case schemas.ImageGenerationStreamRequest:
		return schemas.ImageGenerationRequest
	case schemas.ImageEditStreamRequest:
		return schemas.ImageEditRequest
	default:
		return rt
	}
}

// extractModelName strips a leading "provider/" prefix from a model key.
func extractModelName(modelKey string) string {
	if idx := strings.Index(modelKey, "/"); idx >= 0 {
		return modelKey[idx+1:]
	}
	return modelKey
}

// normalizeEndpointToOutputType converts a supported_endpoints URL path to a
// normalized output type. Empty string for unrecognized endpoints.
func normalizeEndpointToOutputType(endpoint string) string {
	switch {
	case strings.Contains(endpoint, "/chat/completions"):
		return "chat_completion"
	case strings.Contains(endpoint, "/responses"):
		return "responses"
	case strings.Contains(endpoint, "/completions"):
		return "text_completion"
	default:
		return ""
	}
}

// normalizeModeToOutputType converts mode to a normalized output type.
func normalizeModeToOutputType(mode string) string {
	switch mode {
	case "chat":
		return "chat_completion"
	case "completion":
		return "text_completion"
	case "responses":
		return "responses"
	default:
		return ""
	}
}

// extractSupportedParams builds a list of supported OpenAI-compatible parameter
// names from model_parameters[].id values and supports_* boolean flags.
func extractSupportedParams(parsed *schemas.ModelCapabilities) []string {
	var supported []string
	addParam := func(name string) {
		if !slices.Contains(supported, name) {
			supported = append(supported, name)
		}
	}

	// A row with no model_parameters list (93 Bedrock rows in the 2026-10-20
	// datasheet, e.g. apac.anthropic.claude-sonnet-4-6) declares no parameter
	// surface at all, so the loop below contributes nothing and the allowlist
	// shrinks to the capability flags. compat's should_drop_params then strips
	// max_tokens/temperature/top_p and the provider silently substitutes its
	// own defaults (bedrock fills MaxTokens from the model default). An
	// undisclosed parameter list means "unknown", not "unsupported": keep the
	// universally-supported sampling and token-limit params in the allowlist.
	// An explicit empty list ([]) is a declared empty surface and gets no defaults.
	if parsed.ModelParameters == nil {
		addParam("temperature")
		addParam("top_p")
		addParam("stop")
		addParam("max_tokens")
		addParam("max_completion_tokens")
		addParam("max_output_tokens")
	}

	for _, mp := range parsed.ModelParameters {
		switch mp.ID {
		case "reasoning_effort", "reasoning_summary":
			addParam("reasoning")
		case "web_search":
			addParam("web_search_options") // chat-path param
			addParam("web_search")         // responses-path server tool
		// Anthropic rows spell it stop_sequences; Bedrock's Nova/Titan rows carry the
		// Converse camelCase stopSequences. Both mean the neutral "stop" parameter that
		// compat's dropUnsupportedParams gates on — without the camelCase spelling those
		// 81 models silently lose stop, and the provider runs to end_turn instead.
		case "stop_sequences", "stopSequences":
			addParam("stop")
		case "promptTools", "image_detail", "stream":
			// skip — not top-level request parameters
		default:
			addParam(mp.ID)
		}
	}

	if parsed.SupportsAssistantPrefill != nil && *parsed.SupportsAssistantPrefill {
		// Not an actual request parameter; if present, trailing assistant messages are
		// left in place instead of being trimmed. Read by anthropic and by bedrock's
		// anthropic models, and by gemini/vertex -- where the default is the opposite
		// (no model supports prefill, so the trim is on unless a record turns it off),
		// because Gemini rejects any conversation ending on a role:"model" turn.
		addParam("assistant_prefill")
	}
	if parsed.SupportsFunctionCalling != nil && *parsed.SupportsFunctionCalling {
		addParam("tools")
	}
	if parsed.SupportsParallelFunctionCalling != nil && *parsed.SupportsParallelFunctionCalling {
		addParam("parallel_tool_calls")
	}
	if parsed.SupportsToolChoice != nil && *parsed.SupportsToolChoice {
		addParam("tool_choice")
	}
	if parsed.SupportsReasoning != nil && *parsed.SupportsReasoning {
		addParam("reasoning")
	}
	if parsed.SupportsReasoningWithToolCalls == nil || *parsed.SupportsReasoningWithToolCalls {
		addParam("reasoning_with_tool_calls")
	}
	if parsed.SupportsNoneReasoningEffort != nil && *parsed.SupportsNoneReasoningEffort {
		addParam("supports_none_reasoning_effort")
	}
	if parsed.SupportsReasoningSummaryDetailed == nil || *parsed.SupportsReasoningSummaryDetailed {
		addParam("reasoning_summary_detailed")
	}
	if parsed.SupportsReasoningSummaryConcise == nil || *parsed.SupportsReasoningSummaryConcise {
		addParam("reasoning_summary_concise")
	}
	if parsed.SupportsReasoningSummaryAuto == nil || *parsed.SupportsReasoningSummaryAuto {
		addParam("reasoning_summary_auto")
	}
	if parsed.SupportsResponseSchema != nil && *parsed.SupportsResponseSchema {
		addParam("response_format")
		addParam("text")
	}
	if parsed.SupportsServiceTier != nil && *parsed.SupportsServiceTier {
		addParam("service_tier")
	}
	if parsed.SupportsPromptCaching != nil && *parsed.SupportsPromptCaching {
		addParam("cachePoint")
		addParam("cache_control")
		addParam("prompt_cache_key")
		addParam("prompt_cache_retention")
	}
	if parsed.SupportsWebSearch != nil && *parsed.SupportsWebSearch {
		addParam("web_search")
		addParam("web_search_options")
	}

	return supported
}

// withRetries runs op until it succeeds or maxRetries retries are exhausted
// (1 initial attempt + maxRetries retries). After each failure it waits with
// exponential backoff starting at 1 second (retryBackoffMin), capped at
// maxBackoff when > 0. If maxBackoff is zero, the delay grows unbounded.
func withRetries[T any](ctx context.Context, maxRetries int, maxBackoff time.Duration, op func() (T, error)) (T, error) {
	var zero T
	if maxRetries < 0 {
		maxRetries = 0
	}
	var lastErr error
	for attempt := 0; attempt <= maxRetries; attempt++ {
		select {
		case <-ctx.Done():
			return zero, retryAbortErr(ctx, lastErr)
		default:
		}

		if attempt > 0 {
			backoff := retryBackoffMin * time.Duration(1<<uint(attempt-1))
			if maxBackoff > 0 && backoff > maxBackoff {
				backoff = maxBackoff
			}
			select {
			case <-ctx.Done():
				return zero, retryAbortErr(ctx, lastErr)
			case <-time.After(backoff):
			}
		}
		v, err := op()
		if err == nil {
			return v, nil
		}
		lastErr = err
	}
	return zero, lastErr
}

// retryAbortErr keeps the last attempt's error when ctx ends mid-retry, since
// a bare "context deadline exceeded" hides which URL failed and why.
func retryAbortErr(ctx context.Context, lastErr error) error {
	if lastErr == nil {
		return ctx.Err()
	}
	return fmt.Errorf("%w (last attempt: %v)", ctx.Err(), lastErr)
}

// convertEntryToTablePricing converts a parsed Entry from the upstream
// datasheet into the row shape persisted in the config store.
func convertEntryToTablePricing(modelKey string, entry Entry) configstoreTables.TableModelPricing {
	provider := normalizeProvider(entry.Provider)
	modelName := extractModelName(modelKey)
	return configstoreTables.TableModelPricing{
		Model:           modelName,
		BaseModel:       entry.BaseModel,
		Provider:        provider,
		Mode:            entry.Mode,
		ContextLength:   entry.ContextLength,
		MaxInputTokens:  entry.MaxInputTokens,
		MaxOutputTokens: entry.MaxOutputTokens,
		Architecture:    entry.Architecture,
		IsDeprecated:    entry.IsDeprecated,

		InputCostPerToken:                              entry.InputCostPerToken,
		OutputCostPerToken:                             entry.OutputCostPerToken,
		InputCostPerTokenBatches:                       entry.InputCostPerTokenBatches,
		OutputCostPerTokenBatches:                      entry.OutputCostPerTokenBatches,
		InputCostPerTokenPriority:                      entry.InputCostPerTokenPriority,
		OutputCostPerTokenPriority:                     entry.OutputCostPerTokenPriority,
		InputCostPerTokenUltrafast:                     entry.InputCostPerTokenUltrafast,
		OutputCostPerTokenUltrafast:                    entry.OutputCostPerTokenUltrafast,
		InputCostPerTokenFlex:                          entry.InputCostPerTokenFlex,
		InputCostPerTokenDeferred:                      entry.InputCostPerTokenDeferred,
		OutputCostPerTokenDeferred:                     entry.OutputCostPerTokenDeferred,
		InputCostPerTokenAbove200kTokensDeferred:       entry.InputCostPerTokenAbove200kTokensDeferred,
		OutputCostPerTokenAbove200kTokensDeferred:      entry.OutputCostPerTokenAbove200kTokensDeferred,
		CacheReadInputTokenCostDeferred:                entry.CacheReadInputTokenCostDeferred,
		CacheReadInputTokenCostAbove200kTokensDeferred: entry.CacheReadInputTokenCostAbove200kTokensDeferred,
		OutputCostPerTokenFlex:                         entry.OutputCostPerTokenFlex,
		InputCostPerTokenDecisions:                     entry.InputCostPerTokenDecisions,
		OutputCostPerTokenDecisions:                    entry.OutputCostPerTokenDecisions,
		InputCostPerTokenFast:                          entry.InputCostPerTokenFast,
		OutputCostPerTokenFast:                         entry.OutputCostPerTokenFast,
		InputCostPerTokenAbove200kTokens:               entry.InputCostPerTokenAbove200kTokens,
		InputCostPerTokenAbove200kTokensPriority:       entry.InputCostPerTokenAbove200kTokensPriority,
		OutputCostPerTokenAbove200kTokens:              entry.OutputCostPerTokenAbove200kTokens,
		OutputCostPerTokenAbove200kTokensPriority:      entry.OutputCostPerTokenAbove200kTokensPriority,
		InputCostPerTokenAbove272kTokens:               entry.InputCostPerTokenAbove272kTokens,
		InputCostPerTokenAbove272kTokensPriority:       entry.InputCostPerTokenAbove272kTokensPriority,
		InputCostPerTokenFlexAbove272kTokens:           entry.InputCostPerTokenFlexAbove272kTokens,
		OutputCostPerTokenAbove272kTokens:              entry.OutputCostPerTokenAbove272kTokens,
		OutputCostPerTokenAbove272kTokensPriority:      entry.OutputCostPerTokenAbove272kTokensPriority,
		OutputCostPerTokenFlexAbove272kTokens:          entry.OutputCostPerTokenFlexAbove272kTokens,
		InputCostPerTokenAbove272kTokensUltrafast:      entry.InputCostPerTokenAbove272kTokensUltrafast,
		OutputCostPerTokenAbove272kTokensUltrafast:     entry.OutputCostPerTokenAbove272kTokensUltrafast,
		InputCostPerCharacter:                          entry.InputCostPerCharacter,
		InputCostPerTokenAbove128kTokens:               entry.InputCostPerTokenAbove128kTokens,
		InputCostPerImageAbove128kTokens:               entry.InputCostPerImageAbove128kTokens,
		InputCostPerVideoPerSecondAbove128kTokens:      entry.InputCostPerVideoPerSecondAbove128kTokens,
		InputCostPerAudioPerSecondAbove128kTokens:      entry.InputCostPerAudioPerSecondAbove128kTokens,
		OutputCostPerTokenAbove128kTokens:              entry.OutputCostPerTokenAbove128kTokens,
		InputCostPerTokenAbove100kTokens:               entry.InputCostPerTokenAbove100kTokens,
		OutputCostPerTokenAbove100kTokens:              entry.OutputCostPerTokenAbove100kTokens,

		CacheCreationInputTokenCost:                                  entry.CacheCreationInputTokenCost,
		CacheReadInputTokenCost:                                      entry.CacheReadInputTokenCost,
		CacheCreationInputTokenCostAbove200kTokens:                   entry.CacheCreationInputTokenCostAbove200kTokens,
		CacheReadInputTokenCostAbove200kTokens:                       entry.CacheReadInputTokenCostAbove200kTokens,
		CacheReadInputTokenCostAbove200kTokensPriority:               entry.CacheReadInputTokenCostAbove200kTokensPriority,
		CacheCreationInputTokenCostAbove1hr:                          entry.CacheCreationInputTokenCostAbove1hr,
		CacheCreationInputTokenCostAbove1hrAbove200kTokens:           entry.CacheCreationInputTokenCostAbove1hrAbove200kTokens,
		CacheCreationInputTokenCostAbove100kTokens:                   entry.CacheCreationInputTokenCostAbove100kTokens,
		CacheReadInputTokenCostAbove100kTokens:                       entry.CacheReadInputTokenCostAbove100kTokens,
		CacheCreationInputTokenCostAbove1hrAbove100kTokens:           entry.CacheCreationInputTokenCostAbove1hrAbove100kTokens,
		CacheCreationInputAudioTokenCost:                             entry.CacheCreationInputAudioTokenCost,
		CacheReadInputTokenCostPriority:                              entry.CacheReadInputTokenCostPriority,
		CacheReadInputTokenCostUltrafast:                             entry.CacheReadInputTokenCostUltrafast,
		CacheReadInputTokenCostFlex:                                  entry.CacheReadInputTokenCostFlex,
		CacheReadInputImageTokenCost:                                 entry.CacheReadInputImageTokenCost,
		CacheReadInputTokenCostAbove272kTokens:                       entry.CacheReadInputTokenCostAbove272kTokens,
		CacheReadInputTokenCostAbove272kTokensPriority:               entry.CacheReadInputTokenCostAbove272kTokensPriority,
		CacheReadInputTokenCostFlexAbove272kTokens:                   entry.CacheReadInputTokenCostFlexAbove272kTokens,
		CacheReadInputTokenCostAbove272kTokensUltrafast:              entry.CacheReadInputTokenCostAbove272kTokensUltrafast,
		CacheCreationInputTokenCostAbove272kTokens:                   entry.CacheCreationInputTokenCostAbove272kTokens,
		CacheCreationInputTokenCostFlex:                              entry.CacheCreationInputTokenCostFlex,
		CacheCreationInputTokenCostFlexAbove272kTokens:               entry.CacheCreationInputTokenCostFlexAbove272kTokens,
		CacheCreationInputTokenCostPriority:                          entry.CacheCreationInputTokenCostPriority,
		CacheCreationInputTokenCostAbove272kTokensPriority:           entry.CacheCreationInputTokenCostAbove272kTokensPriority,
		CacheCreationInputTokenCostUltrafast:                         entry.CacheCreationInputTokenCostUltrafast,
		CacheCreationInputTokenCostAbove272kTokensUltrafast:          entry.CacheCreationInputTokenCostAbove272kTokensUltrafast,
		CacheCreationInputTokenCostFast:                              entry.CacheCreationInputTokenCostFast,
		CacheCreationInputTokenCostAbove1hrFast:                      entry.CacheCreationInputTokenCostAbove1hrFast,
		CacheCreationInputTokenCostAbove12hr:                         entry.CacheCreationInputTokenCostAbove12hr,
		CacheCreationInputTokenCostAbove12hrAbove272kTokens:          entry.CacheCreationInputTokenCostAbove12hrAbove272kTokens,
		CacheCreationInputTokenCostAbove12hrPriority:                 entry.CacheCreationInputTokenCostAbove12hrPriority,
		CacheCreationInputTokenCostAbove12hrAbove272kTokensPriority:  entry.CacheCreationInputTokenCostAbove12hrAbove272kTokensPriority,
		CacheCreationInputTokenCostAbove12hrFlex:                     entry.CacheCreationInputTokenCostAbove12hrFlex,
		CacheCreationInputTokenCostAbove12hrAbove272kTokensFlex:      entry.CacheCreationInputTokenCostAbove12hrAbove272kTokensFlex,
		CacheCreationInputTokenCostAbove12hrUltrafast:                entry.CacheCreationInputTokenCostAbove12hrUltrafast,
		CacheCreationInputTokenCostAbove12hrAbove272kTokensUltrafast: entry.CacheCreationInputTokenCostAbove12hrAbove272kTokensUltrafast,
		CacheReadInputTokenCostFast:                                  entry.CacheReadInputTokenCostFast,

		InputCostPerImage:                             entry.InputCostPerImage,
		InputCostPerPixel:                             entry.InputCostPerPixel,
		OutputCostPerImage:                            entry.OutputCostPerImage,
		OutputCostPerPixel:                            entry.OutputCostPerPixel,
		OutputCostPerImagePremiumImage:                entry.OutputCostPerImagePremiumImage,
		OutputCostPerImageAbove512x512Pixels:          entry.OutputCostPerImageAbove512x512Pixels,
		OutputCostPerImageAbove512x512PixelsPremium:   entry.OutputCostPerImageAbove512x512PixelsPremium,
		OutputCostPerImageAbove1024x1024Pixels:        entry.OutputCostPerImageAbove1024x1024Pixels,
		OutputCostPerImageAbove1024x1024PixelsPremium: entry.OutputCostPerImageAbove1024x1024PixelsPremium,
		OutputCostPerImageAbove2048x2048Pixels:        entry.OutputCostPerImageAbove2048x2048Pixels,
		OutputCostPerImageAbove4096x4096Pixels:        entry.OutputCostPerImageAbove4096x4096Pixels,
		OutputCostPerImageAbove4Megapixels:            entry.OutputCostPerImageAbove4Megapixels,
		OutputCostPerImageAbove8Megapixels:            entry.OutputCostPerImageAbove8Megapixels,
		OutputCostPerImageAbove16Megapixels:           entry.OutputCostPerImageAbove16Megapixels,
		OutputCostPerImageAbove32Megapixels:           entry.OutputCostPerImageAbove32Megapixels,
		OutputCostPerImageAbove64Megapixels:           entry.OutputCostPerImageAbove64Megapixels,
		OutputCostPerImageLowQuality:                  entry.OutputCostPerImageLowQuality,
		OutputCostPerImageMediumQuality:               entry.OutputCostPerImageMediumQuality,
		OutputCostPerImageHighQuality:                 entry.OutputCostPerImageHighQuality,
		OutputCostPerImageAutoQuality:                 entry.OutputCostPerImageAutoQuality,
		InputCostPerImageToken:                        entry.InputCostPerImageToken,
		OutputCostPerImageToken:                       entry.OutputCostPerImageToken,

		OutputCostPerImageAbove1024x1536Pixels:                entry.OutputCostPerImageAbove1024x1536Pixels,
		OutputCostPerImageAbove1536x1024Pixels:                entry.OutputCostPerImageAbove1536x1024Pixels,
		OutputCostPerImageAbove1024x1024PixelsLowQuality:      entry.OutputCostPerImageAbove1024x1024PixelsLowQuality,
		OutputCostPerImageAbove1024x1536PixelsLowQuality:      entry.OutputCostPerImageAbove1024x1536PixelsLowQuality,
		OutputCostPerImageAbove1536x1024PixelsLowQuality:      entry.OutputCostPerImageAbove1536x1024PixelsLowQuality,
		OutputCostPerImageAbove1024x1024PixelsMediumQuality:   entry.OutputCostPerImageAbove1024x1024PixelsMediumQuality,
		OutputCostPerImageAbove1024x1536PixelsMediumQuality:   entry.OutputCostPerImageAbove1024x1536PixelsMediumQuality,
		OutputCostPerImageAbove1536x1024PixelsMediumQuality:   entry.OutputCostPerImageAbove1536x1024PixelsMediumQuality,
		OutputCostPerImageAbove1024x1024PixelsHighQuality:     entry.OutputCostPerImageAbove1024x1024PixelsHighQuality,
		OutputCostPerImageAbove1024x1536PixelsHighQuality:     entry.OutputCostPerImageAbove1024x1536PixelsHighQuality,
		OutputCostPerImageAbove1536x1024PixelsHighQuality:     entry.OutputCostPerImageAbove1536x1024PixelsHighQuality,
		OutputCostPerImageAbove1024x1024PixelsStandardQuality: entry.OutputCostPerImageAbove1024x1024PixelsStandardQuality,
		OutputCostPerImageAbove1024x1536PixelsStandardQuality: entry.OutputCostPerImageAbove1024x1536PixelsStandardQuality,
		OutputCostPerImageAbove1536x1024PixelsStandardQuality: entry.OutputCostPerImageAbove1536x1024PixelsStandardQuality,

		InputCostPerAudioToken:      entry.InputCostPerAudioToken,
		InputCostPerAudioPerSecond:  entry.InputCostPerAudioPerSecond,
		InputCostPerSecond:          entry.InputCostPerSecond,
		InputCostPerVideoPerSecond:  entry.InputCostPerVideoPerSecond,
		OutputCostPerAudioToken:     entry.OutputCostPerAudioToken,
		OutputCostPerVideoPerSecond: entry.OutputCostPerVideoPerSecond,
		OutputCostPerSecond:         entry.OutputCostPerSecond,

		InputCostPerTokenVoiceLive:                     entry.InputCostPerTokenVoiceLive,
		OutputCostPerTokenVoiceLive:                    entry.OutputCostPerTokenVoiceLive,
		CacheReadInputTokenCostVoiceLive:               entry.CacheReadInputTokenCostVoiceLive,
		InputCostPerAudioTokenVoiceLive:                entry.InputCostPerAudioTokenVoiceLive,
		OutputCostPerAudioTokenVoiceLive:               entry.OutputCostPerAudioTokenVoiceLive,
		InputCostPerStandardSpeechAudioTokenVoiceLive:  entry.InputCostPerStandardSpeechAudioTokenVoiceLive,
		OutputCostPerStandardSpeechAudioTokenVoiceLive: entry.OutputCostPerStandardSpeechAudioTokenVoiceLive,
		InputCostPerCustomSpeechAudioTokenVoiceLive:    entry.InputCostPerCustomSpeechAudioTokenVoiceLive,
		OutputCostPerCustomSpeechAudioTokenVoiceLive:   entry.OutputCostPerCustomSpeechAudioTokenVoiceLive,

		OutputCostPerAvatarSecond:       entry.OutputCostPerAvatarSecond,
		OutputCostPerCustomAvatarSecond: entry.OutputCostPerCustomAvatarSecond,

		OutputCostPerVideoPerSecond480p:  entry.OutputCostPerVideoPerSecond480p,
		OutputCostPerVideoPerSecond720p:  entry.OutputCostPerVideoPerSecond720p,
		OutputCostPerVideoPerSecond1024p: entry.OutputCostPerVideoPerSecond1024p,
		OutputCostPerVideoPerSecond1080p: entry.OutputCostPerVideoPerSecond1080p,
		OutputCostPerVideoPerSecond4k:    entry.OutputCostPerVideoPerSecond4k,
		OutputCostPerVideoToken:          entry.OutputCostPerVideoToken,

		SearchContextCostPerQuery:            entry.SearchContextCostPerQuery,
		WebSearchCostPerRequest:              entry.WebSearchCostPerRequest,
		CodeInterpreterCostPerSession:        entry.CodeInterpreterCostPerSession,
		InputCostPerQuery:                    entry.InputCostPerQuery,
		InferenceGeoUSMultiplier:             entry.InferenceGeoUSMultiplier,
		RegionalProcessingUpliftMultiplierUS: entry.RegionalProcessingUpliftMultiplierUS,
		RegionalProcessingUpliftMultiplierEU: entry.RegionalProcessingUpliftMultiplierEU,
		CostPerRequest:                       entry.CostPerRequest,

		OCRCostPerPage:        entry.OCRCostPerPage,
		AnnotationCostPerPage: entry.AnnotationCostPerPage,

		OffPeakCostMultiplier: entry.OffPeakCostMultiplier,
		PeakHours:             entry.PeakHours,
	}
}

// convertTablePricingToEntry converts a TableModelPricing row from the DB back
// into the Entry shape callers consume.
func convertTablePricingToEntry(pricing *configstoreTables.TableModelPricing) *Entry {
	options := Options{
		InputCostPerToken:                              pricing.InputCostPerToken,
		OutputCostPerToken:                             pricing.OutputCostPerToken,
		InputCostPerTokenBatches:                       pricing.InputCostPerTokenBatches,
		OutputCostPerTokenBatches:                      pricing.OutputCostPerTokenBatches,
		InputCostPerTokenPriority:                      pricing.InputCostPerTokenPriority,
		OutputCostPerTokenPriority:                     pricing.OutputCostPerTokenPriority,
		InputCostPerTokenUltrafast:                     pricing.InputCostPerTokenUltrafast,
		OutputCostPerTokenUltrafast:                    pricing.OutputCostPerTokenUltrafast,
		InputCostPerTokenFlex:                          pricing.InputCostPerTokenFlex,
		InputCostPerTokenDeferred:                      pricing.InputCostPerTokenDeferred,
		OutputCostPerTokenDeferred:                     pricing.OutputCostPerTokenDeferred,
		InputCostPerTokenAbove200kTokensDeferred:       pricing.InputCostPerTokenAbove200kTokensDeferred,
		OutputCostPerTokenAbove200kTokensDeferred:      pricing.OutputCostPerTokenAbove200kTokensDeferred,
		CacheReadInputTokenCostDeferred:                pricing.CacheReadInputTokenCostDeferred,
		CacheReadInputTokenCostAbove200kTokensDeferred: pricing.CacheReadInputTokenCostAbove200kTokensDeferred,
		OutputCostPerTokenFlex:                         pricing.OutputCostPerTokenFlex,
		InputCostPerTokenDecisions:                     pricing.InputCostPerTokenDecisions,
		OutputCostPerTokenDecisions:                    pricing.OutputCostPerTokenDecisions,
		InputCostPerTokenFast:                          pricing.InputCostPerTokenFast,
		OutputCostPerTokenFast:                         pricing.OutputCostPerTokenFast,
		InputCostPerTokenAbove200kTokens:               pricing.InputCostPerTokenAbove200kTokens,
		InputCostPerTokenAbove200kTokensPriority:       pricing.InputCostPerTokenAbove200kTokensPriority,
		OutputCostPerTokenAbove200kTokens:              pricing.OutputCostPerTokenAbove200kTokens,
		OutputCostPerTokenAbove200kTokensPriority:      pricing.OutputCostPerTokenAbove200kTokensPriority,
		InputCostPerTokenAbove272kTokens:               pricing.InputCostPerTokenAbove272kTokens,
		InputCostPerTokenAbove272kTokensPriority:       pricing.InputCostPerTokenAbove272kTokensPriority,
		InputCostPerTokenFlexAbove272kTokens:           pricing.InputCostPerTokenFlexAbove272kTokens,
		OutputCostPerTokenAbove272kTokens:              pricing.OutputCostPerTokenAbove272kTokens,
		OutputCostPerTokenAbove272kTokensPriority:      pricing.OutputCostPerTokenAbove272kTokensPriority,
		OutputCostPerTokenFlexAbove272kTokens:          pricing.OutputCostPerTokenFlexAbove272kTokens,
		InputCostPerTokenAbove272kTokensUltrafast:      pricing.InputCostPerTokenAbove272kTokensUltrafast,
		OutputCostPerTokenAbove272kTokensUltrafast:     pricing.OutputCostPerTokenAbove272kTokensUltrafast,
		InputCostPerCharacter:                          pricing.InputCostPerCharacter,
		InputCostPerTokenAbove128kTokens:               pricing.InputCostPerTokenAbove128kTokens,
		InputCostPerImageAbove128kTokens:               pricing.InputCostPerImageAbove128kTokens,
		InputCostPerVideoPerSecondAbove128kTokens:      pricing.InputCostPerVideoPerSecondAbove128kTokens,
		InputCostPerAudioPerSecondAbove128kTokens:      pricing.InputCostPerAudioPerSecondAbove128kTokens,
		OutputCostPerTokenAbove128kTokens:              pricing.OutputCostPerTokenAbove128kTokens,
		InputCostPerTokenAbove100kTokens:               pricing.InputCostPerTokenAbove100kTokens,
		OutputCostPerTokenAbove100kTokens:              pricing.OutputCostPerTokenAbove100kTokens,

		CacheCreationInputTokenCost:                                  pricing.CacheCreationInputTokenCost,
		CacheReadInputTokenCost:                                      pricing.CacheReadInputTokenCost,
		CacheCreationInputTokenCostAbove200kTokens:                   pricing.CacheCreationInputTokenCostAbove200kTokens,
		CacheReadInputTokenCostAbove200kTokens:                       pricing.CacheReadInputTokenCostAbove200kTokens,
		CacheReadInputTokenCostAbove200kTokensPriority:               pricing.CacheReadInputTokenCostAbove200kTokensPriority,
		CacheCreationInputTokenCostAbove1hr:                          pricing.CacheCreationInputTokenCostAbove1hr,
		CacheCreationInputTokenCostAbove1hrAbove200kTokens:           pricing.CacheCreationInputTokenCostAbove1hrAbove200kTokens,
		CacheCreationInputTokenCostAbove100kTokens:                   pricing.CacheCreationInputTokenCostAbove100kTokens,
		CacheReadInputTokenCostAbove100kTokens:                       pricing.CacheReadInputTokenCostAbove100kTokens,
		CacheCreationInputTokenCostAbove1hrAbove100kTokens:           pricing.CacheCreationInputTokenCostAbove1hrAbove100kTokens,
		CacheCreationInputAudioTokenCost:                             pricing.CacheCreationInputAudioTokenCost,
		CacheReadInputTokenCostPriority:                              pricing.CacheReadInputTokenCostPriority,
		CacheReadInputTokenCostUltrafast:                             pricing.CacheReadInputTokenCostUltrafast,
		CacheReadInputTokenCostFlex:                                  pricing.CacheReadInputTokenCostFlex,
		CacheReadInputImageTokenCost:                                 pricing.CacheReadInputImageTokenCost,
		CacheReadInputTokenCostAbove272kTokens:                       pricing.CacheReadInputTokenCostAbove272kTokens,
		CacheReadInputTokenCostAbove272kTokensPriority:               pricing.CacheReadInputTokenCostAbove272kTokensPriority,
		CacheReadInputTokenCostFlexAbove272kTokens:                   pricing.CacheReadInputTokenCostFlexAbove272kTokens,
		CacheReadInputTokenCostAbove272kTokensUltrafast:              pricing.CacheReadInputTokenCostAbove272kTokensUltrafast,
		CacheCreationInputTokenCostAbove272kTokens:                   pricing.CacheCreationInputTokenCostAbove272kTokens,
		CacheCreationInputTokenCostFlex:                              pricing.CacheCreationInputTokenCostFlex,
		CacheCreationInputTokenCostFlexAbove272kTokens:               pricing.CacheCreationInputTokenCostFlexAbove272kTokens,
		CacheCreationInputTokenCostPriority:                          pricing.CacheCreationInputTokenCostPriority,
		CacheCreationInputTokenCostAbove272kTokensPriority:           pricing.CacheCreationInputTokenCostAbove272kTokensPriority,
		CacheCreationInputTokenCostUltrafast:                         pricing.CacheCreationInputTokenCostUltrafast,
		CacheCreationInputTokenCostAbove272kTokensUltrafast:          pricing.CacheCreationInputTokenCostAbove272kTokensUltrafast,
		CacheCreationInputTokenCostFast:                              pricing.CacheCreationInputTokenCostFast,
		CacheCreationInputTokenCostAbove1hrFast:                      pricing.CacheCreationInputTokenCostAbove1hrFast,
		CacheCreationInputTokenCostAbove12hr:                         pricing.CacheCreationInputTokenCostAbove12hr,
		CacheCreationInputTokenCostAbove12hrAbove272kTokens:          pricing.CacheCreationInputTokenCostAbove12hrAbove272kTokens,
		CacheCreationInputTokenCostAbove12hrPriority:                 pricing.CacheCreationInputTokenCostAbove12hrPriority,
		CacheCreationInputTokenCostAbove12hrAbove272kTokensPriority:  pricing.CacheCreationInputTokenCostAbove12hrAbove272kTokensPriority,
		CacheCreationInputTokenCostAbove12hrFlex:                     pricing.CacheCreationInputTokenCostAbove12hrFlex,
		CacheCreationInputTokenCostAbove12hrAbove272kTokensFlex:      pricing.CacheCreationInputTokenCostAbove12hrAbove272kTokensFlex,
		CacheCreationInputTokenCostAbove12hrUltrafast:                pricing.CacheCreationInputTokenCostAbove12hrUltrafast,
		CacheCreationInputTokenCostAbove12hrAbove272kTokensUltrafast: pricing.CacheCreationInputTokenCostAbove12hrAbove272kTokensUltrafast,
		CacheReadInputTokenCostFast:                                  pricing.CacheReadInputTokenCostFast,

		InputCostPerImage:                             pricing.InputCostPerImage,
		InputCostPerPixel:                             pricing.InputCostPerPixel,
		OutputCostPerImage:                            pricing.OutputCostPerImage,
		OutputCostPerPixel:                            pricing.OutputCostPerPixel,
		OutputCostPerImagePremiumImage:                pricing.OutputCostPerImagePremiumImage,
		OutputCostPerImageAbove512x512Pixels:          pricing.OutputCostPerImageAbove512x512Pixels,
		OutputCostPerImageAbove512x512PixelsPremium:   pricing.OutputCostPerImageAbove512x512PixelsPremium,
		OutputCostPerImageAbove1024x1024Pixels:        pricing.OutputCostPerImageAbove1024x1024Pixels,
		OutputCostPerImageAbove1024x1024PixelsPremium: pricing.OutputCostPerImageAbove1024x1024PixelsPremium,
		OutputCostPerImageAbove2048x2048Pixels:        pricing.OutputCostPerImageAbove2048x2048Pixels,
		OutputCostPerImageAbove4096x4096Pixels:        pricing.OutputCostPerImageAbove4096x4096Pixels,
		OutputCostPerImageAbove4Megapixels:            pricing.OutputCostPerImageAbove4Megapixels,
		OutputCostPerImageAbove8Megapixels:            pricing.OutputCostPerImageAbove8Megapixels,
		OutputCostPerImageAbove16Megapixels:           pricing.OutputCostPerImageAbove16Megapixels,
		OutputCostPerImageAbove32Megapixels:           pricing.OutputCostPerImageAbove32Megapixels,
		OutputCostPerImageAbove64Megapixels:           pricing.OutputCostPerImageAbove64Megapixels,
		OutputCostPerImageLowQuality:                  pricing.OutputCostPerImageLowQuality,
		OutputCostPerImageMediumQuality:               pricing.OutputCostPerImageMediumQuality,
		OutputCostPerImageHighQuality:                 pricing.OutputCostPerImageHighQuality,
		OutputCostPerImageAutoQuality:                 pricing.OutputCostPerImageAutoQuality,
		InputCostPerImageToken:                        pricing.InputCostPerImageToken,
		OutputCostPerImageToken:                       pricing.OutputCostPerImageToken,

		OutputCostPerImageAbove1024x1536Pixels:                pricing.OutputCostPerImageAbove1024x1536Pixels,
		OutputCostPerImageAbove1536x1024Pixels:                pricing.OutputCostPerImageAbove1536x1024Pixels,
		OutputCostPerImageAbove1024x1024PixelsLowQuality:      pricing.OutputCostPerImageAbove1024x1024PixelsLowQuality,
		OutputCostPerImageAbove1024x1536PixelsLowQuality:      pricing.OutputCostPerImageAbove1024x1536PixelsLowQuality,
		OutputCostPerImageAbove1536x1024PixelsLowQuality:      pricing.OutputCostPerImageAbove1536x1024PixelsLowQuality,
		OutputCostPerImageAbove1024x1024PixelsMediumQuality:   pricing.OutputCostPerImageAbove1024x1024PixelsMediumQuality,
		OutputCostPerImageAbove1024x1536PixelsMediumQuality:   pricing.OutputCostPerImageAbove1024x1536PixelsMediumQuality,
		OutputCostPerImageAbove1536x1024PixelsMediumQuality:   pricing.OutputCostPerImageAbove1536x1024PixelsMediumQuality,
		OutputCostPerImageAbove1024x1024PixelsHighQuality:     pricing.OutputCostPerImageAbove1024x1024PixelsHighQuality,
		OutputCostPerImageAbove1024x1536PixelsHighQuality:     pricing.OutputCostPerImageAbove1024x1536PixelsHighQuality,
		OutputCostPerImageAbove1536x1024PixelsHighQuality:     pricing.OutputCostPerImageAbove1536x1024PixelsHighQuality,
		OutputCostPerImageAbove1024x1024PixelsStandardQuality: pricing.OutputCostPerImageAbove1024x1024PixelsStandardQuality,
		OutputCostPerImageAbove1024x1536PixelsStandardQuality: pricing.OutputCostPerImageAbove1024x1536PixelsStandardQuality,
		OutputCostPerImageAbove1536x1024PixelsStandardQuality: pricing.OutputCostPerImageAbove1536x1024PixelsStandardQuality,

		InputCostPerAudioToken:      pricing.InputCostPerAudioToken,
		InputCostPerAudioPerSecond:  pricing.InputCostPerAudioPerSecond,
		InputCostPerSecond:          pricing.InputCostPerSecond,
		InputCostPerVideoPerSecond:  pricing.InputCostPerVideoPerSecond,
		OutputCostPerAudioToken:     pricing.OutputCostPerAudioToken,
		OutputCostPerVideoPerSecond: pricing.OutputCostPerVideoPerSecond,
		OutputCostPerSecond:         pricing.OutputCostPerSecond,

		InputCostPerTokenVoiceLive:                     pricing.InputCostPerTokenVoiceLive,
		OutputCostPerTokenVoiceLive:                    pricing.OutputCostPerTokenVoiceLive,
		CacheReadInputTokenCostVoiceLive:               pricing.CacheReadInputTokenCostVoiceLive,
		InputCostPerAudioTokenVoiceLive:                pricing.InputCostPerAudioTokenVoiceLive,
		OutputCostPerAudioTokenVoiceLive:               pricing.OutputCostPerAudioTokenVoiceLive,
		InputCostPerStandardSpeechAudioTokenVoiceLive:  pricing.InputCostPerStandardSpeechAudioTokenVoiceLive,
		OutputCostPerStandardSpeechAudioTokenVoiceLive: pricing.OutputCostPerStandardSpeechAudioTokenVoiceLive,
		InputCostPerCustomSpeechAudioTokenVoiceLive:    pricing.InputCostPerCustomSpeechAudioTokenVoiceLive,
		OutputCostPerCustomSpeechAudioTokenVoiceLive:   pricing.OutputCostPerCustomSpeechAudioTokenVoiceLive,

		OutputCostPerAvatarSecond:       pricing.OutputCostPerAvatarSecond,
		OutputCostPerCustomAvatarSecond: pricing.OutputCostPerCustomAvatarSecond,

		OutputCostPerVideoPerSecond480p:  pricing.OutputCostPerVideoPerSecond480p,
		OutputCostPerVideoPerSecond720p:  pricing.OutputCostPerVideoPerSecond720p,
		OutputCostPerVideoPerSecond1024p: pricing.OutputCostPerVideoPerSecond1024p,
		OutputCostPerVideoPerSecond1080p: pricing.OutputCostPerVideoPerSecond1080p,
		OutputCostPerVideoPerSecond4k:    pricing.OutputCostPerVideoPerSecond4k,
		OutputCostPerVideoToken:          pricing.OutputCostPerVideoToken,

		SearchContextCostPerQuery:            pricing.SearchContextCostPerQuery,
		WebSearchCostPerRequest:              pricing.WebSearchCostPerRequest,
		InputCostPerQuery:                    pricing.InputCostPerQuery,
		CodeInterpreterCostPerSession:        pricing.CodeInterpreterCostPerSession,
		InferenceGeoUSMultiplier:             pricing.InferenceGeoUSMultiplier,
		RegionalProcessingUpliftMultiplierUS: pricing.RegionalProcessingUpliftMultiplierUS,
		RegionalProcessingUpliftMultiplierEU: pricing.RegionalProcessingUpliftMultiplierEU,
		CostPerRequest:                       pricing.CostPerRequest,

		OCRCostPerPage:        pricing.OCRCostPerPage,
		AnnotationCostPerPage: pricing.AnnotationCostPerPage,

		OffPeakCostMultiplier: pricing.OffPeakCostMultiplier,
		PeakHours:             pricing.PeakHours,
	}
	entry := &Entry{
		BaseModel:            pricing.BaseModel,
		Provider:             pricing.Provider,
		Mode:                 pricing.Mode,
		ContextLength:        pricing.ContextLength,
		MaxInputTokens:       pricing.MaxInputTokens,
		MaxOutputTokens:      pricing.MaxOutputTokens,
		Architecture:         pricing.Architecture,
		IsDeprecated:         pricing.IsDeprecated,
		AdditionalAttributes: pricing.AdditionalAttributes,
		Options:              options,
	}
	return entry
}

// IsEmptyModelCapabilities reports whether a record contains no capability
// values. An explicit empty ModelParameters list clears the parameter surface;
// other empty containers contribute nothing. Scalar pointers and map entries
// preserve explicit false, zero and empty-string overrides.
func IsEmptyModelCapabilities(ov *schemas.ModelCapabilities) bool {
	if ov == nil {
		return true
	}
	// extractSupportedParams supplies defaults for nil, but not for []. Keep
	// that distinction before sync filters rows and capability lookups decode them.
	if ov.ModelParameters != nil && len(ov.ModelParameters) == 0 {
		return false
	}
	return isEmptyCapabilityValue(reflect.ValueOf(ov).Elem())
}

// isEmptyCapabilityValue recursively ignores empty containers while retaining explicit scalar values.
func isEmptyCapabilityValue(value reflect.Value) bool {
	switch value.Kind() {
	case reflect.Pointer:
		if value.IsNil() {
			return true
		}
		if value.Elem().Kind() == reflect.Struct {
			return isEmptyCapabilityValue(value.Elem())
		}
		return false
	case reflect.Struct:
		for i := 0; i < value.NumField(); i++ {
			if !isEmptyCapabilityValue(value.Field(i)) {
				return false
			}
		}
		return true
	case reflect.Slice:
		for i := 0; i < value.Len(); i++ {
			if !isEmptyCapabilityValue(value.Index(i)) {
				return false
			}
		}
		return true
	case reflect.Map:
		return value.Len() == 0
	default:
		return value.IsZero()
	}
}

// convertTableOverride converts a TablePricingOverride to an Override.
func convertTableOverride(override *configstoreTables.TablePricingOverride) (Override, error) {
	var options Options
	if err := sonic.Unmarshal([]byte(override.PricingPatchJSON), &options); err != nil {
		return Override{}, err
	}
	return Override{
		ID:            override.ID,
		Name:          override.Name,
		ScopeKind:     ScopeKind(override.ScopeKind),
		UserID:        override.UserID,
		VirtualKeyID:  override.VirtualKeyID,
		ProviderID:    override.ProviderID,
		ProviderKeyID: override.ProviderKeyID,
		MatchType:     MatchType(override.MatchType),
		Pattern:       override.Pattern,
		RequestTypes:  override.RequestTypes,
		Options:       options,
	}, nil
}
