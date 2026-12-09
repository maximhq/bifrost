package utils

import (
	"encoding/base64"
	"slices"
	"strings"

	"github.com/maximhq/bifrost/core/schemas"
)

// A reasoning token is the opaque value a provider returns with its reasoning and needs
// back on a later turn to restore it: Claude's thinking signature, Claude's redacted
// thinking, OpenAI's encrypted reasoning, Gemini's thought signature. Bifrost carries
// them in fields that do not say which kind they are: a Responses reasoning item's
// encrypted_content and a Chat reasoning.encrypted detail's data. In those fields a
// token is labelled when it arrives, so converters read its kind and origin instead of
// guessing them from the target model:
//
//	bifrost:rt1:<kind>:<format>:<id>:<payload>
//
// kind is what the token is, format who minted it (OpenRouter's reasoning_details format
// names), id an optional item or call id, and payload the token in its issuer's own
// encoding. A payload never holds ':' (every token is base64, base64url or JWS), so the id
// runs to the last ':'. ':' is in neither base64 alphabet, so a label never collides with a
// raw token.
//
// Fields whose type already says the kind carry tokens unlabelled: a Claude token in an
// Anthropic thinking or redacted_thinking block, a Converse redactedContent blob. A label
// never reaches an upstream: converters that understand it decode it, and every other
// converter sends ReasoningTokenPayload.
const ReasoningTokenLabelPrefix = "bifrost:rt1:"

// ReasoningTokenKind is what a reasoning token is.
type ReasoningTokenKind string

const (
	ReasoningTokenKindSignature ReasoningTokenKind = "signature" // a thinking block's signature
	ReasoningTokenKindRedacted  ReasoningTokenKind = "redacted"  // a redacted_thinking block's data
)

// ReasoningTokenFormat is who minted a reasoning token, named as OpenRouter's
// reasoning_details format field names it.
type ReasoningTokenFormat string

const ReasoningTokenFormatAnthropicClaude ReasoningTokenFormat = "anthropic-claude-v1"

// ReasoningToken is a parsed label.
type ReasoningToken struct {
	Kind    ReasoningTokenKind
	Format  ReasoningTokenFormat
	ID      string
	Payload string
}

// LabelReasoningToken labels payload as a token of kind minted by format.
func LabelReasoningToken(kind ReasoningTokenKind, format ReasoningTokenFormat, id, payload string) string {
	return ReasoningTokenLabelPrefix + string(kind) + ":" + string(format) + ":" + id + ":" + payload
}

// ParseReasoningToken reads a label. It returns false for any value that is not one,
// which is how a raw or legacy token is told apart.
func ParseReasoningToken(value string) (ReasoningToken, bool) {
	rest, ok := strings.CutPrefix(value, ReasoningTokenLabelPrefix)
	if !ok {
		return ReasoningToken{}, false
	}
	kind, rest, ok := strings.Cut(rest, ":")
	if !ok || kind == "" {
		return ReasoningToken{}, false
	}
	format, rest, ok := strings.Cut(rest, ":")
	if !ok || format == "" {
		return ReasoningToken{}, false
	}
	i := strings.LastIndexByte(rest, ':')
	if i < 0 {
		return ReasoningToken{}, false
	}
	return ReasoningToken{Kind: ReasoningTokenKind(kind), Format: ReasoningTokenFormat(format), ID: rest[:i], Payload: rest[i+1:]}, true
}

// ReasoningTokenPayload returns the token a value carries: the payload of a label, the
// value itself otherwise. Converters that do not read labels send this upstream.
func ReasoningTokenPayload(value string) string {
	if token, ok := ParseReasoningToken(value); ok {
		return token.Payload
	}
	return value
}

// LabelClaudeReasoningToken labels payload, Claude's own value, as a Claude token of kind.
func LabelClaudeReasoningToken(kind ReasoningTokenKind, payload string) string {
	return LabelReasoningToken(kind, ReasoningTokenFormatAnthropicClaude, "", payload)
}

// ClaudeReasoningToken returns the kind and payload of a labelled Claude token, and false
// for anything else.
func ClaudeReasoningToken(value string) (ReasoningTokenKind, string, bool) {
	token, ok := ParseReasoningToken(value)
	if !ok || token.Format != ReasoningTokenFormatAnthropicClaude {
		return "", "", false
	}
	return token.Kind, token.Payload, true
}

// LabelClaudeRedactedData labels the data of a redacted_thinking block that arrived on an
// Anthropic-format surface, where unmarked data is Claude's. Data Bifrost marked as another
// provider's token (ReasoningItemIDMarker, ThoughtSignatureCallMarker) and data already
// labelled come back unchanged.
func LabelClaudeRedactedData(data string) string {
	if data == "" || strings.HasPrefix(data, ReasoningTokenLabelPrefix) ||
		strings.HasPrefix(data, ReasoningItemIDMarker) || strings.HasPrefix(data, ThoughtSignatureCallMarker) {
		return data
	}
	return LabelClaudeReasoningToken(ReasoningTokenKindRedacted, data)
}

// ClaudeRedactedDataFromConverse returns the redacted_thinking data a Bedrock Converse
// redactedContent blob holds: Converse base64-encodes Anthropic's data once. It returns
// false for a blob that does not decode, or would not encode back to the same bytes, since
// its replay could then not hand AWS what it sent.
func ClaudeRedactedDataFromConverse(blob string) (string, bool) {
	data, err := base64.StdEncoding.DecodeString(blob)
	if err != nil || len(data) == 0 || base64.StdEncoding.EncodeToString(data) != blob {
		return "", false
	}
	return string(data), true
}

// ConverseRedactedContentFromClaudeData is the redactedContent blob Converse takes for
// Claude's redacted_thinking data.
func ConverseRedactedContentFromClaudeData(data string) string {
	return base64.StdEncoding.EncodeToString([]byte(data))
}

// ReasoningDetailsWithTokenPayloads returns details with every labelled Data replaced by
// the token it carries, for an upstream that takes reasoning_details as they are. It
// returns details itself when nothing is labelled.
func ReasoningDetailsWithTokenPayloads(details []schemas.ChatReasoningDetails) []schemas.ChatReasoningDetails {
	var out []schemas.ChatReasoningDetails
	for i := range details {
		if details[i].Data == nil || !strings.HasPrefix(*details[i].Data, ReasoningTokenLabelPrefix) {
			continue
		}
		if out == nil {
			out = slices.Clone(details)
		}
		out[i].Data = new(ReasoningTokenPayload(*details[i].Data))
	}
	if out == nil {
		return details
	}
	return out
}
