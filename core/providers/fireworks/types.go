package fireworks

import "github.com/maximhq/bifrost/core/providers/typesafe"

// FireworksDecisionUsage is the usage of a systemone response: Typesafe's token
// counts plus the input tokens Fireworks served from its prompt cache.
type FireworksDecisionUsage struct {
	typesafe.TypesafeUsage
	CachedInputTokens int `json:"cached_input_tokens"` // counted in input_tokens
}

// FireworksDecisionResponse is the body of a successful POST /v1/systemone. Its
// answers are Typesafe's; only the usage differs.
type FireworksDecisionResponse struct {
	Model   string                             `json:"model"`
	Answers map[string]typesafe.TypesafeAnswer `json:"answers"`
	Usage   *FireworksDecisionUsage            `json:"usage,omitempty"`
}
