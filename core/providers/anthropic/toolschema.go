package anthropic

import (
	"errors"

	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
)

// NormalizeAnthropicToolInputSchema converts root-level JSON Schema
// compositions into an object schema accepted by Anthropic, which accepts
// composition inside properties but rejects oneOf, anyOf, and allOf directly
// on a custom tool's input_schema. The caller-owned request is not mutated.
func NormalizeAnthropicToolInputSchema(input *schemas.ToolFunctionParameters) (*schemas.ToolFunctionParameters, error) {
	normalized, err := schemas.FlattenRootComposition(input)
	if errors.Is(err, schemas.ErrToolSchemaTooComplex) {
		return nil, providerUtils.InvalidRequestErrorf("anthropic %s", err.Error())
	}
	return normalized, err
}

// withAnthropicObjectRootType returns input with `"type":"object"` at the
// root when the root has no `type`. Anthropic requires input_schema.type on
// every custom tool and accepts only "object", so a typeless root — a bare
// `properties`, `description` or `$ref` object, or a raw `{}` — is sent as an
// object schema with every other key kept. A root composition never reaches
// here typeless: normalizeAnthropicToolInputSchema already rewrote it into an
// object schema. A root with any other `type` is returned unchanged, since
// rewriting it would change what the client asked for. When it injects the
// type it writes a shallow copy, so the caller-owned schema is not mutated.
func withAnthropicObjectRootType(input *schemas.ToolFunctionParameters) *schemas.ToolFunctionParameters {
	if input == nil || input.Type != "" {
		return input
	}
	out := *input
	out.Type = "object"
	return &out
}
