package anthropic

import (
	"bytes"

	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/tidwall/gjson"
)

// NormalizeAnthropicToolInputSchema converts root-level JSON Schema
// compositions into an object schema accepted by Anthropic, which accepts
// composition inside properties but rejects oneOf, anyOf, and allOf directly
// on a custom tool's input_schema. The caller-owned request is not mutated.
// A schema that cannot be flattened, because it is too complex or its raw
// bytes do not decode, is an invalid request.
func NormalizeAnthropicToolInputSchema(input *schemas.ToolFunctionParameters) (*schemas.ToolFunctionParameters, error) {
	normalized, err := schemas.FlattenRootComposition(input)
	if err != nil {
		return nil, providerUtils.InvalidRequestErrorf("anthropic %s", err.Error())
	}
	return normalized, nil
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
	if raw := input.RawJSON(); raw != nil {
		return withAnthropicRawObjectRootType(input, raw)
	}
	out := *input
	out.Type = "object"
	return &out
}

// withAnthropicRawObjectRootType is withAnthropicObjectRootType for raw parameters,
// whose typed fields are empty: setting the typed Type would make MarshalJSON drop
// the raw bytes. A raw {} becomes the empty object schema, a raw root with its own
// type is sent as written, and any other raw root gets "type":"object" in front of
// its members.
func withAnthropicRawObjectRootType(input *schemas.ToolFunctionParameters, raw []byte) *schemas.ToolFunctionParameters {
	if input.IsExplicitEmptyObject() {
		return &schemas.ToolFunctionParameters{Type: "object", Properties: schemas.NewOrderedMap()}
	}
	if gjson.GetBytes(raw, "type").Exists() {
		return input
	}
	// NewRawToolFunctionParameters trimmed the bytes, so raw starts with '{' and has members.
	typed := make([]byte, 0, len(raw)+16)
	typed = append(typed, `{"type":"object",`...)
	typed = append(typed, bytes.TrimSpace(raw[1:])...)
	out, err := schemas.NewRawToolFunctionParameters(typed)
	if err != nil {
		return input
	}
	return out
}
