package modelsdevpricing

import (
	"slices"
	"strings"

	"github.com/maximhq/bifrost/core/schemas"
)

// providerIDs maps a Bifrost provider to the provider key used by
// models.dev/api.json. Bifrost and models.dev use different names for several
// hosts (Bedrock, Vertex, Fireworks, ...). Providers absent from this map are
// skipped: models.dev has hundreds of OpenCode-specific aggregator IDs that
// do not correspond to a Bifrost provider.
var providerIDs = map[schemas.ModelProvider]string{
	schemas.Anthropic:     "anthropic",
	schemas.Azure:         "azure",
	schemas.Baseten:       "baseten",
	schemas.Bedrock:       "amazon-bedrock",
	schemas.BytePlus:      "byteplus",
	schemas.Cerebras:      "cerebras",
	schemas.Cloudflare:    "cloudflare-workers-ai",
	schemas.Cohere:        "cohere",
	schemas.Databricks:    "databricks",
	schemas.DeepSeek:      "deepseek",
	schemas.Fireworks:     "fireworks-ai",
	schemas.Gemini:        "google",
	schemas.GithubCopilot: "github-copilot",
	schemas.Groq:          "groq",
	schemas.HuggingFace:   "huggingface",
	schemas.Kimchi:        "kimchi",
	schemas.MiniMax:       "minimax",
	schemas.Mistral:       "mistral",
	schemas.Nebius:        "nebius",
	schemas.OpenAI:        "openai",
	// Bifrost's opencode-zen (https://opencode.ai/zen) is models.dev's
	// "opencode" provider (https://opencode.ai/inference/openai/v1); Bifrost's
	// opencode-go (https://opencode.ai/zen/go) is models.dev's "opencode-go".
	schemas.OpencodeGo:  "opencode-go",
	schemas.OpencodeZen: "opencode",
	schemas.OpenRouter:  "openrouter",
	schemas.Perplexity:  "perplexity",
	schemas.Sarvam:      "sarvam",
	schemas.Vertex:      "google-vertex",
	schemas.Wafer:       "wafer.ai",
	schemas.XAI:         "xai",
}

func modelsDevProviderID(provider schemas.ModelProvider) (string, bool) {
	id, ok := providerIDs[provider]
	return id, ok
}

// findModel resolves a Bifrost model name against one provider's models.dev
// entries. It tries the exact ID, a case-insensitive ID, the canonical model
// ID (with its provider prefix removed) and finally the canonical base name.
// The returned string is the key in the models.dev map.
func findModel(providerName string, provider modelsDevProvider, model string) (string, modelsDevModel, bool) {
	if provider.Models == nil {
		return "", modelsDevModel{}, false
	}
	_, bare := schemas.ParseModelString(model, "")
	candidates := []string{model, bare}
	for _, candidate := range candidates {
		if m, ok := provider.Models[candidate]; ok {
			return candidate, m, true
		}
	}
	keys := make([]string, 0, len(provider.Models))
	for key := range provider.Models {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		m := provider.Models[key]
		if strings.EqualFold(key, model) || strings.EqualFold(key, bare) {
			return key, m, true
		}
		if m.ID != "" && (strings.EqualFold(m.ID, bare) || strings.EqualFold(m.ID, model)) {
			return key, m, true
		}
		if canonical := canonicalModelName(m.CanonicalModelID); canonical != "" &&
			(strings.EqualFold(canonical, bare) || strings.EqualFold(canonical, schemas.BaseModelName(bare))) {
			return key, m, true
		}
	}
	base := schemas.BaseModelName(bare)
	for _, key := range keys {
		m := provider.Models[key]
		if strings.EqualFold(canonicalModelName(m.CanonicalModelID), base) ||
			strings.EqualFold(schemas.BaseModelName(key), base) {
			return key, m, true
		}
	}
	return "", modelsDevModel{}, false
}

func canonicalModelName(id string) string {
	if i := strings.LastIndexByte(id, '/'); i >= 0 {
		return id[i+1:]
	}
	return id
}
