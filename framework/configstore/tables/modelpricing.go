package tables

import (
	"encoding/json"

	"github.com/maximhq/bifrost/core/schemas"
	"gorm.io/gorm"
)

// TableModelPricing represents pricing information for AI models
type TableModelPricing struct {
	ID              uint                  `gorm:"primaryKey;autoIncrement" json:"id"`
	Model           string                `gorm:"type:varchar(255);not null;uniqueIndex:idx_model_provider_mode" json:"model"`
	BaseModel       string                `gorm:"type:varchar(255);default:null" json:"base_model,omitempty"`
	Provider        string                `gorm:"type:varchar(50);not null;uniqueIndex:idx_model_provider_mode" json:"provider"`
	Mode            string                `gorm:"type:varchar(50);not null;uniqueIndex:idx_model_provider_mode" json:"mode"`
	ContextLength   *int                  `gorm:"default:null" json:"context_length,omitempty"`
	MaxInputTokens  *int                  `gorm:"default:null" json:"max_input_tokens,omitempty"`
	MaxOutputTokens *int                  `gorm:"default:null" json:"max_output_tokens,omitempty"`
	Architecture    *schemas.Architecture `gorm:"type:text;serializer:json;default:null" json:"architecture,omitempty"`
	IsDeprecated    bool                  `gorm:"default:false;column:is_deprecated" json:"is_deprecated"`

	// Costs - Text
	InputCostPerToken           *float64 `gorm:"default:null" json:"input_cost_per_token,omitempty"`
	OutputCostPerToken          *float64 `gorm:"default:null" json:"output_cost_per_token,omitempty"`
	InputCostPerTokenBatches    *float64 `gorm:"default:null;column:input_cost_per_token_batches" json:"input_cost_per_token_batches,omitempty"`
	OutputCostPerTokenBatches   *float64 `gorm:"default:null;column:output_cost_per_token_batches" json:"output_cost_per_token_batches,omitempty"`
	InputCostPerTokenPriority   *float64 `gorm:"default:null;column:input_cost_per_token_priority" json:"input_cost_per_token_priority,omitempty"`
	OutputCostPerTokenPriority  *float64 `gorm:"default:null;column:output_cost_per_token_priority" json:"output_cost_per_token_priority,omitempty"`
	InputCostPerTokenUltrafast  *float64 `gorm:"default:null;column:input_cost_per_token_ultrafast" json:"input_cost_per_token_ultrafast,omitempty"`
	OutputCostPerTokenUltrafast *float64 `gorm:"default:null;column:output_cost_per_token_ultrafast" json:"output_cost_per_token_ultrafast,omitempty"`
	InputCostPerTokenFlex       *float64 `gorm:"default:null;column:input_cost_per_token_flex" json:"input_cost_per_token_flex,omitempty"`
	OutputCostPerTokenFlex      *float64 `gorm:"default:null;column:output_cost_per_token_flex" json:"output_cost_per_token_flex,omitempty"`
	// Deferred tier (Vertex Interactions service_tier "deferred").
	InputCostPerTokenDeferred  *float64 `gorm:"default:null;column:input_cost_per_token_deferred" json:"input_cost_per_token_deferred,omitempty"`
	OutputCostPerTokenDeferred *float64 `gorm:"default:null;column:output_cost_per_token_deferred" json:"output_cost_per_token_deferred,omitempty"`
	// Fast mode (Anthropic research preview, speed:"fast" on Opus 4.6/4.7/4.8).
	// Flat rate across the full context window; cache tokens use the _fast cache columns below.
	InputCostPerTokenFast  *float64 `gorm:"default:null;column:input_cost_per_token_fast" json:"input_cost_per_token_fast,omitempty"`
	OutputCostPerTokenFast *float64 `gorm:"default:null;column:output_cost_per_token_fast" json:"output_cost_per_token_fast,omitempty"`
	InputCostPerCharacter  *float64 `gorm:"default:null;column:input_cost_per_character" json:"input_cost_per_character,omitempty"`
	// Costs - Decisions. Rates for decision requests on a row of another mode
	// (e.g. a chat row served natively on /v1/decisions); see decisionRates.
	InputCostPerTokenDecisions  *float64 `gorm:"default:null;column:input_cost_per_token_decisions" json:"input_cost_per_token_decisions,omitempty"`
	OutputCostPerTokenDecisions *float64 `gorm:"default:null;column:output_cost_per_token_decisions" json:"output_cost_per_token_decisions,omitempty"`
	// Costs - 128k Tier
	InputCostPerTokenAbove128kTokens          *float64 `gorm:"default:null;column:input_cost_per_token_above_128k_tokens" json:"input_cost_per_token_above_128k_tokens,omitempty"`
	InputCostPerImageAbove128kTokens          *float64 `gorm:"default:null;column:input_cost_per_image_above_128k_tokens" json:"input_cost_per_image_above_128k_tokens,omitempty"`
	InputCostPerVideoPerSecondAbove128kTokens *float64 `gorm:"default:null;column:input_cost_per_video_per_second_above_128k_tokens" json:"input_cost_per_video_per_second_above_128k_tokens,omitempty"`
	InputCostPerAudioPerSecondAbove128kTokens *float64 `gorm:"default:null;column:input_cost_per_audio_per_second_above_128k_tokens" json:"input_cost_per_audio_per_second_above_128k_tokens,omitempty"`
	OutputCostPerTokenAbove128kTokens         *float64 `gorm:"default:null;column:output_cost_per_token_above_128k_tokens" json:"output_cost_per_token_above_128k_tokens,omitempty"`
	// Costs - 100k Tier
	InputCostPerTokenAbove100kTokens  *float64 `gorm:"default:null;column:input_cost_per_token_above_100k_tokens" json:"input_cost_per_token_above_100k_tokens,omitempty"`
	OutputCostPerTokenAbove100kTokens *float64 `gorm:"default:null;column:output_cost_per_token_above_100k_tokens" json:"output_cost_per_token_above_100k_tokens,omitempty"`
	// Costs - 200k Tier
	InputCostPerTokenAbove200kTokens          *float64 `gorm:"default:null;column:input_cost_per_token_above_200k_tokens" json:"input_cost_per_token_above_200k_tokens,omitempty"`
	InputCostPerTokenAbove200kTokensPriority  *float64 `gorm:"default:null;column:input_cost_per_token_above_200k_tokens_priority" json:"input_cost_per_token_above_200k_tokens_priority,omitempty"`
	OutputCostPerTokenAbove200kTokens         *float64 `gorm:"default:null;column:output_cost_per_token_above_200k_tokens" json:"output_cost_per_token_above_200k_tokens,omitempty"`
	OutputCostPerTokenAbove200kTokensPriority *float64 `gorm:"default:null;column:output_cost_per_token_above_200k_tokens_priority" json:"output_cost_per_token_above_200k_tokens_priority,omitempty"`
	InputCostPerTokenAbove200kTokensDeferred  *float64 `gorm:"default:null;column:input_cost_per_token_above_200k_tokens_deferred" json:"input_cost_per_token_above_200k_tokens_deferred,omitempty"`
	OutputCostPerTokenAbove200kTokensDeferred *float64 `gorm:"default:null;column:output_cost_per_token_above_200k_tokens_deferred" json:"output_cost_per_token_above_200k_tokens_deferred,omitempty"`
	// Costs - 272k Tier
	InputCostPerTokenAbove272kTokens           *float64 `gorm:"default:null;column:input_cost_per_token_above_272k_tokens" json:"input_cost_per_token_above_272k_tokens,omitempty"`
	InputCostPerTokenAbove272kTokensPriority   *float64 `gorm:"default:null;column:input_cost_per_token_above_272k_tokens_priority" json:"input_cost_per_token_above_272k_tokens_priority,omitempty"`
	InputCostPerTokenFlexAbove272kTokens       *float64 `gorm:"default:null;column:input_cost_per_token_flex_above_272k_tokens" json:"input_cost_per_token_flex_above_272k_tokens,omitempty"`
	OutputCostPerTokenAbove272kTokens          *float64 `gorm:"default:null;column:output_cost_per_token_above_272k_tokens" json:"output_cost_per_token_above_272k_tokens,omitempty"`
	OutputCostPerTokenAbove272kTokensPriority  *float64 `gorm:"default:null;column:output_cost_per_token_above_272k_tokens_priority" json:"output_cost_per_token_above_272k_tokens_priority,omitempty"`
	OutputCostPerTokenFlexAbove272kTokens      *float64 `gorm:"default:null;column:output_cost_per_token_flex_above_272k_tokens" json:"output_cost_per_token_flex_above_272k_tokens,omitempty"`
	InputCostPerTokenAbove272kTokensUltrafast  *float64 `gorm:"default:null;column:input_cost_per_token_above_272k_tokens_ultrafast" json:"input_cost_per_token_above_272k_tokens_ultrafast,omitempty"`
	OutputCostPerTokenAbove272kTokensUltrafast *float64 `gorm:"default:null;column:output_cost_per_token_above_272k_tokens_ultrafast" json:"output_cost_per_token_above_272k_tokens_ultrafast,omitempty"`

	// Costs - Cache
	CacheCreationInputTokenCost                        *float64 `gorm:"default:null;column:cache_creation_input_token_cost" json:"cache_creation_input_token_cost,omitempty"`
	CacheReadInputTokenCost                            *float64 `gorm:"default:null;column:cache_read_input_token_cost" json:"cache_read_input_token_cost,omitempty"`
	CacheCreationInputTokenCostAbove200kTokens         *float64 `gorm:"default:null;column:cache_creation_input_token_cost_above_200k_tokens" json:"cache_creation_input_token_cost_above_200k_tokens,omitempty"`
	CacheReadInputTokenCostAbove200kTokens             *float64 `gorm:"default:null;column:cache_read_input_token_cost_above_200k_tokens" json:"cache_read_input_token_cost_above_200k_tokens,omitempty"`
	CacheReadInputTokenCostAbove200kTokensPriority     *float64 `gorm:"default:null;column:cache_read_input_token_cost_above_200k_tokens_priority" json:"cache_read_input_token_cost_above_200k_tokens_priority,omitempty"`
	CacheCreationInputTokenCostAbove1hr                *float64 `gorm:"default:null;column:cache_creation_input_token_cost_above_1hr" json:"cache_creation_input_token_cost_above_1hr,omitempty"`
	CacheCreationInputTokenCostAbove1hrAbove200kTokens *float64 `gorm:"default:null;column:cache_creation_input_token_cost_above_1hr_above_200k_tokens" json:"cache_creation_input_token_cost_above_1hr_above_200k_tokens,omitempty"`
	CacheCreationInputTokenCostAbove100kTokens         *float64 `gorm:"default:null;column:cache_creation_input_token_cost_above_100k_tokens" json:"cache_creation_input_token_cost_above_100k_tokens,omitempty"`
	CacheReadInputTokenCostAbove100kTokens             *float64 `gorm:"default:null;column:cache_read_input_token_cost_above_100k_tokens" json:"cache_read_input_token_cost_above_100k_tokens,omitempty"`
	CacheCreationInputTokenCostAbove1hrAbove100kTokens *float64 `gorm:"default:null;column:cache_creation_input_token_cost_above_1hr_above_100k_tokens" json:"cache_creation_input_token_cost_above_1hr_above_100k_tokens,omitempty"`
	CacheCreationInputAudioTokenCost                   *float64 `gorm:"default:null;column:cache_creation_input_audio_token_cost" json:"cache_creation_input_audio_token_cost,omitempty"`
	CacheReadInputTokenCostPriority                    *float64 `gorm:"default:null;column:cache_read_input_token_cost_priority" json:"cache_read_input_token_cost_priority,omitempty"`
	CacheReadInputTokenCostUltrafast                   *float64 `gorm:"default:null;column:cache_read_input_token_cost_ultrafast" json:"cache_read_input_token_cost_ultrafast,omitempty"`
	CacheReadInputTokenCostFlex                        *float64 `gorm:"default:null;column:cache_read_input_token_cost_flex" json:"cache_read_input_token_cost_flex,omitempty"`
	CacheReadInputTokenCostDeferred                    *float64 `gorm:"default:null;column:cache_read_input_token_cost_deferred" json:"cache_read_input_token_cost_deferred,omitempty"`
	CacheReadInputTokenCostAbove200kTokensDeferred     *float64 `gorm:"default:null;column:cache_read_input_token_cost_above_200k_tokens_deferred" json:"cache_read_input_token_cost_above_200k_tokens_deferred,omitempty"`
	CacheReadInputImageTokenCost                       *float64 `gorm:"default:null;column:cache_read_input_image_token_cost" json:"cache_read_input_image_token_cost,omitempty"`
	CacheReadInputTokenCostAbove272kTokens             *float64 `gorm:"default:null;column:cache_read_input_token_cost_above_272k_tokens" json:"cache_read_input_token_cost_above_272k_tokens,omitempty"`
	CacheReadInputTokenCostAbove272kTokensPriority     *float64 `gorm:"default:null;column:cache_read_input_token_cost_above_272k_tokens_priority" json:"cache_read_input_token_cost_above_272k_tokens_priority,omitempty"`
	CacheReadInputTokenCostFlexAbove272kTokens         *float64 `gorm:"default:null;column:cache_read_input_token_cost_flex_above_272k_tokens" json:"cache_read_input_token_cost_flex_above_272k_tokens,omitempty"`
	CacheReadInputTokenCostAbove272kTokensUltrafast    *float64 `gorm:"default:null;column:cache_read_input_token_cost_above_272k_tokens_ultrafast" json:"cache_read_input_token_cost_above_272k_tokens_ultrafast,omitempty"`
	// OpenAI cache-write (cache-creation) tiered rates, added with gpt-5.6.
	CacheCreationInputTokenCostAbove272kTokens          *float64 `gorm:"default:null;column:cache_creation_input_token_cost_above_272k_tokens" json:"cache_creation_input_token_cost_above_272k_tokens,omitempty"`
	CacheCreationInputTokenCostFlex                     *float64 `gorm:"default:null;column:cache_creation_input_token_cost_flex" json:"cache_creation_input_token_cost_flex,omitempty"`
	CacheCreationInputTokenCostFlexAbove272kTokens      *float64 `gorm:"default:null;column:cache_creation_input_token_cost_flex_above_272k_tokens" json:"cache_creation_input_token_cost_flex_above_272k_tokens,omitempty"`
	CacheCreationInputTokenCostPriority                 *float64 `gorm:"default:null;column:cache_creation_input_token_cost_priority" json:"cache_creation_input_token_cost_priority,omitempty"`
	CacheCreationInputTokenCostAbove272kTokensPriority  *float64 `gorm:"default:null;column:cache_creation_input_token_cost_above_272k_tokens_priority" json:"cache_creation_input_token_cost_above_272k_tokens_priority,omitempty"`
	CacheCreationInputTokenCostUltrafast                *float64 `gorm:"default:null;column:cache_creation_input_token_cost_ultrafast" json:"cache_creation_input_token_cost_ultrafast,omitempty"`
	CacheCreationInputTokenCostAbove272kTokensUltrafast *float64 `gorm:"default:null;column:cache_creation_input_token_cost_above_272k_tokens_ultrafast" json:"cache_creation_input_token_cost_above_272k_tokens_ultrafast,omitempty"`
	// Fast mode (Anthropic) cache rates — flat across the full context window, no tiering.
	CacheCreationInputTokenCostFast         *float64 `gorm:"default:null;column:cache_creation_input_token_cost_fast" json:"cache_creation_input_token_cost_fast,omitempty"`
	CacheCreationInputTokenCostAbove1hrFast *float64 `gorm:"default:null;column:cache_creation_input_token_cost_above_1hr_fast" json:"cache_creation_input_token_cost_above_1hr_fast,omitempty"`
	CacheReadInputTokenCostFast             *float64 `gorm:"default:null;column:cache_read_input_token_cost_fast" json:"cache_read_input_token_cost_fast,omitempty"`
	// OpenAI 12h cache-write rates (prompt_cache_breakpoint.ttl "12h"), tiered like the 30m rates.
	CacheCreationInputTokenCostAbove12hr                         *float64 `gorm:"default:null;column:cache_creation_input_token_cost_above_12hr" json:"cache_creation_input_token_cost_above_12hr,omitempty"`
	CacheCreationInputTokenCostAbove12hrAbove272kTokens          *float64 `gorm:"default:null;column:cache_creation_input_token_cost_above_12hr_above_272k_tokens" json:"cache_creation_input_token_cost_above_12hr_above_272k_tokens,omitempty"`
	CacheCreationInputTokenCostAbove12hrPriority                 *float64 `gorm:"default:null;column:cache_creation_input_token_cost_above_12hr_priority" json:"cache_creation_input_token_cost_above_12hr_priority,omitempty"`
	CacheCreationInputTokenCostAbove12hrAbove272kTokensPriority  *float64 `gorm:"default:null;column:cache_creation_input_token_cost_above_12hr_above_272k_priority" json:"cache_creation_input_token_cost_above_12hr_above_272k_tokens_priority,omitempty"`
	CacheCreationInputTokenCostAbove12hrFlex                     *float64 `gorm:"default:null;column:cache_creation_input_token_cost_above_12hr_flex" json:"cache_creation_input_token_cost_above_12hr_flex,omitempty"`
	CacheCreationInputTokenCostAbove12hrAbove272kTokensFlex      *float64 `gorm:"default:null;column:cache_creation_input_token_cost_above_12hr_above_272k_flex" json:"cache_creation_input_token_cost_above_12hr_above_272k_tokens_flex,omitempty"`
	CacheCreationInputTokenCostAbove12hrUltrafast                *float64 `gorm:"default:null;column:cache_creation_input_token_cost_above_12hr_ultrafast" json:"cache_creation_input_token_cost_above_12hr_ultrafast,omitempty"`
	CacheCreationInputTokenCostAbove12hrAbove272kTokensUltrafast *float64 `gorm:"default:null;column:cache_creation_input_token_cost_above_12hr_above_272k_ultrafast" json:"cache_creation_input_token_cost_above_12hr_above_272k_tokens_ultrafast,omitempty"`

	// Costs - Image
	InputCostPerImage                             *float64 `gorm:"default:null;column:input_cost_per_image" json:"input_cost_per_image,omitempty"`
	InputCostPerPixel                             *float64 `gorm:"default:null;column:input_cost_per_pixel" json:"input_cost_per_pixel,omitempty"`
	OutputCostPerImage                            *float64 `gorm:"default:null;column:output_cost_per_image" json:"output_cost_per_image,omitempty"`
	OutputCostPerPixel                            *float64 `gorm:"default:null;column:output_cost_per_pixel" json:"output_cost_per_pixel,omitempty"`
	OutputCostPerImagePremiumImage                *float64 `gorm:"default:null;column:output_cost_per_image_premium_image" json:"output_cost_per_image_premium_image,omitempty"`
	OutputCostPerImageAbove512x512Pixels          *float64 `gorm:"default:null;column:output_cost_per_image_above_512_and_512_pixels" json:"output_cost_per_image_above_512_and_512_pixels,omitempty"`
	OutputCostPerImageAbove512x512PixelsPremium   *float64 `gorm:"default:null;column:output_cost_per_image_above_512x512_pixels_premium" json:"output_cost_per_image_above_512_and_512_pixels_and_premium_image,omitempty"`
	OutputCostPerImageAbove1024x1024Pixels        *float64 `gorm:"default:null;column:output_cost_per_image_above_1024_and_1024_pixels" json:"output_cost_per_image_above_1024_and_1024_pixels,omitempty"`
	OutputCostPerImageAbove1024x1024PixelsPremium *float64 `gorm:"default:null;column:output_cost_per_image_above_1024x1024_pixels_premium" json:"output_cost_per_image_above_1024_and_1024_pixels_and_premium_image,omitempty"`
	OutputCostPerImageAbove1024x1536Pixels        *float64 `gorm:"default:null;column:output_cost_per_image_above_1024_and_1536_pixels" json:"output_cost_per_image_above_1024_and_1536_pixels,omitempty"`
	OutputCostPerImageAbove1536x1024Pixels        *float64 `gorm:"default:null;column:output_cost_per_image_above_1536_and_1024_pixels" json:"output_cost_per_image_above_1536_and_1024_pixels,omitempty"`
	OutputCostPerImageAbove2048x2048Pixels        *float64 `gorm:"default:null;column:output_cost_per_image_above_2048_and_2048_pixels" json:"output_cost_per_image_above_2048_and_2048_pixels,omitempty"`
	OutputCostPerImageAbove4096x4096Pixels        *float64 `gorm:"default:null;column:output_cost_per_image_above_4096_and_4096_pixels" json:"output_cost_per_image_above_4096_and_4096_pixels,omitempty"`
	OutputCostPerImageAbove4Megapixels            *float64 `gorm:"default:null;column:output_cost_per_image_above_4_megapixels" json:"output_cost_per_image_above_4_megapixels,omitempty"`
	OutputCostPerImageAbove8Megapixels            *float64 `gorm:"default:null;column:output_cost_per_image_above_8_megapixels" json:"output_cost_per_image_above_8_megapixels,omitempty"`
	OutputCostPerImageAbove16Megapixels           *float64 `gorm:"default:null;column:output_cost_per_image_above_16_megapixels" json:"output_cost_per_image_above_16_megapixels,omitempty"`
	OutputCostPerImageAbove32Megapixels           *float64 `gorm:"default:null;column:output_cost_per_image_above_32_megapixels" json:"output_cost_per_image_above_32_megapixels,omitempty"`
	OutputCostPerImageAbove64Megapixels           *float64 `gorm:"default:null;column:output_cost_per_image_above_64_megapixels" json:"output_cost_per_image_above_64_megapixels,omitempty"`
	OutputCostPerImageLowQuality                  *float64 `gorm:"default:null;column:output_cost_per_image_low_quality" json:"output_cost_per_image_low_quality,omitempty"`
	OutputCostPerImageMediumQuality               *float64 `gorm:"default:null;column:output_cost_per_image_medium_quality" json:"output_cost_per_image_medium_quality,omitempty"`
	OutputCostPerImageHighQuality                 *float64 `gorm:"default:null;column:output_cost_per_image_high_quality" json:"output_cost_per_image_high_quality,omitempty"`
	OutputCostPerImageAutoQuality                 *float64 `gorm:"default:null;column:output_cost_per_image_auto_quality" json:"output_cost_per_image_auto_quality,omitempty"`
	InputCostPerImageToken                        *float64 `gorm:"default:null;column:input_cost_per_image_token" json:"input_cost_per_image_token,omitempty"`
	OutputCostPerImageToken                       *float64 `gorm:"default:null;column:output_cost_per_image_token" json:"output_cost_per_image_token,omitempty"`

	// Costs - Image, joint size and quality. The standard-quality columns use
	// the compact WxH form because the full name exceeds the 63-byte Postgres
	// identifier limit.
	OutputCostPerImageAbove1024x1024PixelsLowQuality      *float64 `gorm:"default:null;column:output_cost_per_image_above_1024_and_1024_pixels_low_quality" json:"output_cost_per_image_above_1024_and_1024_pixels_low_quality,omitempty"`
	OutputCostPerImageAbove1024x1536PixelsLowQuality      *float64 `gorm:"default:null;column:output_cost_per_image_above_1024_and_1536_pixels_low_quality" json:"output_cost_per_image_above_1024_and_1536_pixels_low_quality,omitempty"`
	OutputCostPerImageAbove1536x1024PixelsLowQuality      *float64 `gorm:"default:null;column:output_cost_per_image_above_1536_and_1024_pixels_low_quality" json:"output_cost_per_image_above_1536_and_1024_pixels_low_quality,omitempty"`
	OutputCostPerImageAbove1024x1024PixelsMediumQuality   *float64 `gorm:"default:null;column:output_cost_per_image_above_1024_and_1024_pixels_medium_quality" json:"output_cost_per_image_above_1024_and_1024_pixels_medium_quality,omitempty"`
	OutputCostPerImageAbove1024x1536PixelsMediumQuality   *float64 `gorm:"default:null;column:output_cost_per_image_above_1024_and_1536_pixels_medium_quality" json:"output_cost_per_image_above_1024_and_1536_pixels_medium_quality,omitempty"`
	OutputCostPerImageAbove1536x1024PixelsMediumQuality   *float64 `gorm:"default:null;column:output_cost_per_image_above_1536_and_1024_pixels_medium_quality" json:"output_cost_per_image_above_1536_and_1024_pixels_medium_quality,omitempty"`
	OutputCostPerImageAbove1024x1024PixelsHighQuality     *float64 `gorm:"default:null;column:output_cost_per_image_above_1024_and_1024_pixels_high_quality" json:"output_cost_per_image_above_1024_and_1024_pixels_high_quality,omitempty"`
	OutputCostPerImageAbove1024x1536PixelsHighQuality     *float64 `gorm:"default:null;column:output_cost_per_image_above_1024_and_1536_pixels_high_quality" json:"output_cost_per_image_above_1024_and_1536_pixels_high_quality,omitempty"`
	OutputCostPerImageAbove1536x1024PixelsHighQuality     *float64 `gorm:"default:null;column:output_cost_per_image_above_1536_and_1024_pixels_high_quality" json:"output_cost_per_image_above_1536_and_1024_pixels_high_quality,omitempty"`
	OutputCostPerImageAbove1024x1024PixelsStandardQuality *float64 `gorm:"default:null;column:output_cost_per_image_above_1024x1024_pixels_standard_quality" json:"output_cost_per_image_above_1024_and_1024_pixels_standard_quality,omitempty"`
	OutputCostPerImageAbove1024x1536PixelsStandardQuality *float64 `gorm:"default:null;column:output_cost_per_image_above_1024x1536_pixels_standard_quality" json:"output_cost_per_image_above_1024_and_1536_pixels_standard_quality,omitempty"`
	OutputCostPerImageAbove1536x1024PixelsStandardQuality *float64 `gorm:"default:null;column:output_cost_per_image_above_1536x1024_pixels_standard_quality" json:"output_cost_per_image_above_1536_and_1024_pixels_standard_quality,omitempty"`

	// Costs - Audio/Video
	InputCostPerAudioToken      *float64 `gorm:"default:null;column:input_cost_per_audio_token" json:"input_cost_per_audio_token,omitempty"`
	InputCostPerAudioPerSecond  *float64 `gorm:"default:null;column:input_cost_per_audio_per_second" json:"input_cost_per_audio_per_second,omitempty"`
	InputCostPerSecond          *float64 `gorm:"default:null;column:input_cost_per_second" json:"input_cost_per_second,omitempty"` // Only for transcription models
	InputCostPerVideoPerSecond  *float64 `gorm:"default:null;column:input_cost_per_video_per_second" json:"input_cost_per_video_per_second,omitempty"`
	OutputCostPerAudioToken     *float64 `gorm:"default:null;column:output_cost_per_audio_token" json:"output_cost_per_audio_token,omitempty"`
	OutputCostPerVideoPerSecond *float64 `gorm:"default:null;column:output_cost_per_video_per_second" json:"output_cost_per_video_per_second,omitempty"`
	OutputCostPerSecond         *float64 `gorm:"default:null;column:output_cost_per_second" json:"output_cost_per_second,omitempty"` // For both speech and video models

	// Azure Voice Live rates, used on Voice Live turns in place of the matching rates above when set. The
	// speech rates price the audio Azure Speech handled.
	InputCostPerTokenVoiceLive                     *float64 `gorm:"default:null;column:input_cost_per_token_voice_live" json:"input_cost_per_token_voice_live,omitempty"`
	OutputCostPerTokenVoiceLive                    *float64 `gorm:"default:null;column:output_cost_per_token_voice_live" json:"output_cost_per_token_voice_live,omitempty"`
	CacheReadInputTokenCostVoiceLive               *float64 `gorm:"default:null;column:cache_read_input_token_cost_voice_live" json:"cache_read_input_token_cost_voice_live,omitempty"`
	InputCostPerAudioTokenVoiceLive                *float64 `gorm:"default:null;column:input_cost_per_audio_token_voice_live" json:"input_cost_per_audio_token_voice_live,omitempty"`
	OutputCostPerAudioTokenVoiceLive               *float64 `gorm:"default:null;column:output_cost_per_audio_token_voice_live" json:"output_cost_per_audio_token_voice_live,omitempty"`
	InputCostPerStandardSpeechAudioTokenVoiceLive  *float64 `gorm:"default:null;column:input_cost_per_standard_speech_audio_token_voice_live" json:"input_cost_per_standard_speech_audio_token_voice_live,omitempty"`
	OutputCostPerStandardSpeechAudioTokenVoiceLive *float64 `gorm:"default:null;column:output_cost_per_standard_speech_audio_token_voice_live" json:"output_cost_per_standard_speech_audio_token_voice_live,omitempty"`
	InputCostPerCustomSpeechAudioTokenVoiceLive    *float64 `gorm:"default:null;column:input_cost_per_custom_speech_audio_token_voice_live" json:"input_cost_per_custom_speech_audio_token_voice_live,omitempty"`
	OutputCostPerCustomSpeechAudioTokenVoiceLive   *float64 `gorm:"default:null;column:output_cost_per_custom_speech_audio_token_voice_live" json:"output_cost_per_custom_speech_audio_token_voice_live,omitempty"`

	// Realtime avatar rates, per billable second an avatar runs.
	OutputCostPerAvatarSecond       *float64 `gorm:"default:null;column:output_cost_per_avatar_second" json:"output_cost_per_avatar_second,omitempty"`
	OutputCostPerCustomAvatarSecond *float64 `gorm:"default:null;column:output_cost_per_custom_avatar_second" json:"output_cost_per_custom_avatar_second,omitempty"` // Falls back to OutputCostPerAvatarSecond

	// Resolution-banded video output rates, matched on the short edge of the generated
	// video's size. Absent band falls back to OutputCostPerVideoPerSecond, then OutputCostPerSecond.
	OutputCostPerVideoPerSecond480p  *float64 `gorm:"default:null;column:output_cost_per_video_per_second_480p" json:"output_cost_per_video_per_second_480p,omitempty"`
	OutputCostPerVideoPerSecond720p  *float64 `gorm:"default:null;column:output_cost_per_video_per_second_720p" json:"output_cost_per_video_per_second_720p,omitempty"`
	OutputCostPerVideoPerSecond1024p *float64 `gorm:"default:null;column:output_cost_per_video_per_second_1024p" json:"output_cost_per_video_per_second_1024p,omitempty"`
	OutputCostPerVideoPerSecond1080p *float64 `gorm:"default:null;column:output_cost_per_video_per_second_1080p" json:"output_cost_per_video_per_second_1080p,omitempty"`
	OutputCostPerVideoPerSecond4k    *float64 `gorm:"default:null;column:output_cost_per_video_per_second_4k" json:"output_cost_per_video_per_second_4k,omitempty"`

	// Per-token video output rate, for providers that meter video in tokens (BytePlus Seedance).
	OutputCostPerVideoToken *float64 `gorm:"default:null;column:output_cost_per_video_token" json:"output_cost_per_video_token,omitempty"`

	// Costs - Other
	SearchContextCostPerQuery     *float64 `gorm:"default:null;column:search_context_cost_per_query" json:"search_context_cost_per_query,omitempty"`
	WebSearchCostPerRequest       *float64 `gorm:"default:null;column:web_search_cost_per_request" json:"web_search_cost_per_request,omitempty"`
	InputCostPerQuery             *float64 `gorm:"default:null;column:input_cost_per_query" json:"input_cost_per_query,omitempty"`
	CodeInterpreterCostPerSession *float64 `gorm:"default:null;column:code_interpreter_cost_per_session" json:"code_interpreter_cost_per_session,omitempty"`
	// Data-residency multiplier scaling all token/cache costs when Anthropic serves inference_geo:"us" (1.1x); nil = no multiplier.
	InferenceGeoUSMultiplier *float64 `gorm:"default:null;column:inference_geo_us_multiplier" json:"inference_geo_us_multiplier,omitempty"`
	// Regional processing uplift scaling all usage-based costs (not flat fees) when the provider serves the request from its US or EU processing region; nil = no uplift.
	RegionalProcessingUpliftMultiplierUS *float64 `gorm:"default:null;column:regional_processing_uplift_multiplier_us" json:"regional_processing_uplift_multiplier_us,omitempty"`
	RegionalProcessingUpliftMultiplierEU *float64 `gorm:"default:null;column:regional_processing_uplift_multiplier_eu" json:"regional_processing_uplift_multiplier_eu,omitempty"`
	// CostPerRequest is a flat fee added once per billed request, regardless of request type or usage.
	CostPerRequest *float64 `gorm:"default:null;column:cost_per_request" json:"cost_per_request,omitempty"`

	// Costs - OCR
	OCRCostPerPage        *float64 `gorm:"default:null;column:ocr_cost_per_page" json:"ocr_cost_per_page,omitempty"`
	AnnotationCostPerPage *float64 `gorm:"default:null;column:annotation_cost_per_page" json:"annotation_cost_per_page,omitempty"`

	// Costs - Time of day
	//
	// Some providers (e.g. DeepSeek) bill the same model at different rates
	// depending on when the request is made. The convention is that every base
	// rate above is the PEAK (higher) price and OffPeakCostMultiplier scales it
	// down outside the windows declared in PeakHours. Holding the base at peak
	// means a row that carries a schedule but no multiplier — or one whose
	// schedule fails to evaluate — bills at the higher rate rather than
	// silently under-billing.
	OffPeakCostMultiplier *float64           `gorm:"default:null;column:off_peak_cost_multiplier" json:"off_peak_cost_multiplier,omitempty"`
	PeakHours             *PeakHoursSchedule `gorm:"type:text;serializer:json;default:null;column:peak_hours" json:"peak_hours,omitempty"`

	// AdditionalAttributes holds editorial per-model metadata (e.g. description,
	// tags). Persisted as a JSON string in the additional_attributes column and
	// surfaced as a typed map via BeforeSave/AfterFind. This column is
	// intentionally excluded from the pricing-sync upsert path so the 24-hour
	// datasheet sync never overwrites user-set values.
	AdditionalAttributesJSON string            `gorm:"type:text;column:additional_attributes" json:"-"`
	AdditionalAttributes     map[string]string `gorm:"-" json:"additional_attributes,omitempty"`
}

// TableName sets the table name for each model
func (TableModelPricing) TableName() string { return "governance_model_pricing" }

// PeakHoursSchedule declares the windows during which a model is billed at its
// peak (base) rates. Any instant falling outside every window is off-peak and
// is discounted by TableModelPricing.OffPeakCostMultiplier.
//
// Lives in this package rather than in the datasheet package because
// TableModelPricing must reference it and datasheet already imports tables;
// the datasheet package aliases it back out.
type PeakHoursSchedule struct {
	// Timezone is an IANA location name (e.g. "UTC", "Asia/Shanghai"). Empty
	// means UTC.
	Timezone string            `json:"timezone,omitempty"`
	Windows  []PeakHoursWindow `json:"windows,omitempty"`
}

// PeakHoursWindow is one recurring weekly peak-rate window. Start and End are
// "HH:MM" in the schedule's timezone and describe the half-open interval
// [Start, End). An End less than or equal to Start wraps past midnight, in
// which case Days names the weekday the window *starts* on.
type PeakHoursWindow struct {
	// Days uses Go's time.Weekday numbering (0 = Sunday .. 6 = Saturday).
	Days  []int  `json:"days"`
	Start string `json:"start"`
	End   string `json:"end"`
}

// BeforeSave marshals AdditionalAttributes → AdditionalAttributesJSON. A nil
// or empty map serializes to "{}" so the column always holds a valid JSON
// object; reads round-trip back to a nil map via AfterFind. Mirrors the
// convention used by TableMCPClient.HeadersJSON.
func (p *TableModelPricing) BeforeSave(tx *gorm.DB) error {
	if len(p.AdditionalAttributes) == 0 {
		p.AdditionalAttributesJSON = "{}"
		return nil
	}
	data, err := json.Marshal(p.AdditionalAttributes)
	if err != nil {
		return err
	}
	p.AdditionalAttributesJSON = string(data)
	return nil
}

// AfterFind unmarshals AdditionalAttributesJSON → AdditionalAttributes.
// Empty/missing JSON resolves to a nil map so callers can use len() and
// idiomatic nil checks.
func (p *TableModelPricing) AfterFind(tx *gorm.DB) error {
	if p.AdditionalAttributesJSON == "" || p.AdditionalAttributesJSON == "{}" {
		p.AdditionalAttributes = nil
		return nil
	}
	var attrs map[string]string
	if err := json.Unmarshal([]byte(p.AdditionalAttributesJSON), &attrs); err != nil {
		return err
	}
	p.AdditionalAttributes = attrs
	return nil
}
