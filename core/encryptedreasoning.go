package bifrost

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/maximhq/bifrost/core/providers/anthropic"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	schemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// encryptedContentErrorCode is the error code OpenAI returns when a replayed
// reasoning item's encrypted_content cannot be verified for the request's upstream
// identity. The accompanying reason varies ("Encrypted content could not be
// decrypted or parsed", "Encrypted content item_id did not match the target item
// id"), so the code is the stable signal.
const encryptedContentErrorCode = "invalid_encrypted_content"

// encryptedReasoningFieldMarkers name the wire fields Bifrost's egress converters
// write a replayed reasoning item's encrypted_content into. One Responses payload
// reaches each provider as a different field, so each provider refuses it in its own
// vocabulary -- an OpenAI-only detector heals the OpenAI route and hands every other
// provider the raw 400:
//
//   - encrypted_content: OpenAI and Azure, forwarded verbatim.
//   - redacted_thinking: Anthropic on every platform it is served from (direct,
//     Vertex, Bedrock), via convertBifrostReasoningToAnthropicThinking, which maps
//     encrypted_content onto a redacted_thinking block's `data` field.
//   - thought_signature: Gemini and Vertex Gemini, via thoughtSignatureFromEncryptedContent.
//   - reasoningContent: Bedrock Converse, via reasoningSignatureForBedrock, which
//     carries the payload as the reasoning block's signature.
//
// Cohere is absent deliberately: it has no encrypted-reasoning field, so the payload
// travels as a marked thinking block that the upstream never validates. There is no
// refusal to catch.
//
// "encrypted content" (spaced) is the same field named in prose rather than by key.
// Bedrock Mantle's OpenAI-compatible /v1/responses surface refuses a foreign payload
// that way -- it mints its own `rsn_`/`smry_`-prefixed tokens and checks the prefix
// before it ever attempts to decrypt, so its 400 quotes neither the JSON key nor an
// item id. That is the exact refusal a fallback from Azure to Bedrock Mantle earns on
// the next turn, both hosting the same OpenAI-family model.
//
// The match is on the field name rather than on the sentence around it because the
// field names are Bifrost's own output -- they change only when a converter changes,
// and a converter change breaks these same tests. Upstream prose can be reworded at
// any time, and only OpenAI and Anthropic document theirs at all.
var encryptedReasoningFieldMarkers = []string{
	"encrypted_content",
	"encrypted content",
	"redacted_thinking",
	"thought_signature",
	"thoughtsignature",
	"reasoningcontent",
}

// unverifiablePayloadMarkers are the ways an upstream says the payload itself is
// unusable, as opposed to absent, too large, or in the wrong place.
//
// The prefix entries cover upstreams that reject on shape before attempting to
// decrypt. Bedrock Mantle stamps its own tokens (`rsn_` for the reasoning body,
// `smry_` for the summary) and refuses anything else with "missing recognized
// prefix", never reaching the vocabulary of decryption or verification. The verdict
// is the same as an outright decrypt failure -- this identity did not mint the
// payload -- so it earns the same fail-soft strip.
var unverifiablePayloadMarkers = []string{
	"invalid",
	"could not be verified",
	"cannot be verified",
	"could not be decrypted",
	"failed to verify",
	"malformed",
	"missing recognized prefix",
	"unrecognized prefix",
}

// unsupportedFieldMarkers are the ways an upstream says it does not accept the field at
// all, as opposed to accepting it and failing to verify what arrived in it. Bedrock
// Converse answers a replayed reasoning signature on a non-Anthropic model this way:
// "This model doesn't support the reasoningContent.reasoningText.signature field. Remove
// reasoningContent.reasoningText.signature and try again." That is what a mid-conversation
// model switch earns -- a Claude-minted signature replayed onto Kimi, GLM or DeepSeek --
// and the verdict matches an unverifiable payload: this model will never take the token,
// so it earns the same fail-soft strip.
var unsupportedFieldMarkers = []string{
	"does not support",
	"doesn't support",
}

// namesEncryptedReasoningField reports whether a lowercased error message points at
// the field this request's encrypted reasoning was written into.
func namesEncryptedReasoningField(message string) bool {
	for _, marker := range encryptedReasoningFieldMarkers {
		if strings.Contains(message, marker) {
			return true
		}
	}
	// Bedrock Converse names the field in prose rather than by key, and AWS does not
	// document the sentence, so a bare "signature" is accepted only alongside a
	// reasoning word. On its own it is far more likely to be a request-signing
	// failure -- SigV4 mismatch reads "the request signature we calculated does not
	// match" -- which stripping reasoning cannot fix.
	if !strings.Contains(message, "signature") {
		return false
	}
	return strings.Contains(message, "reasoning") ||
		strings.Contains(message, "thinking") ||
		strings.Contains(message, "thought")
}

func containsAnyMarker(message string, markers []string) bool {
	for _, marker := range markers {
		if strings.Contains(message, marker) {
			return true
		}
	}
	return false
}

// reasoningTokenWords are the family names every upstream uses when it refuses a
// replayed reasoning token, whatever else the sentence says. OpenAI, Azure, xAI and
// Bedrock's OpenAI-compatible surfaces say "encrypted content" or "encrypted
// reasoning"; Bedrock Converse says "reasoningContent"; Anthropic says "thinking" and
// "redacted_thinking"; Gemini and Vertex say "thought signature". These are the names
// of the field, not the provider's verdict on it, which is why they hold still while
// the verdict wording ("invalid", "corrupted", "not valid", "could not decrypt",
// "different region") keeps changing.
var reasoningTokenWords = []string{"encrypted", "reasoning", "thinking", "thought"}

// reasoningConfigParams are request parameters that configure reasoning rather than
// replay it. A 400 naming one is a configuration error -- an effort level or summary
// mode the model does not take, a thinking budget outside Anthropic's documented
// bounds, or a thinking mode the model has retired -- and the strip never touches
// these parameters, so the retry would only earn the same 400.
var reasoningConfigParams = []string{
	"reasoning.effort",
	"reasoning_effort",
	"reasoning.summary",
	"reasoning_summary",
	"budget_tokens",
	"thinking.type",
	"thinking_budget",
	"thinkingbudget",
	"thinking_level",
	"thinkinglevel",
	"include_thoughts",
	"includethoughts",
}

// thinkingPrefixBindingMismatchMarker is the lowercased phrase Anthropic adds to a thinking
// block's signature refusal when the block is valid but the content before it changed.
const thinkingPrefixBindingMismatchMarker = "bound to a different conversation"

// shouldStripReasoningAfterClientError reports whether a failed attempt earns one more
// try with the request's replayed reasoning tokens removed.
//
// The gate is a 400 whose message names a reasoning token, by family word alone. It
// deliberately does not require the upstream's verdict wording: only Anthropic
// documents its refusal text, and every mid-conversation provider or model switch
// (bedrock to bedrock_mantle, Azure to Mantle, a per-turn router) produced a new
// sentence per surface that the older verdict-based matcher missed, each time handing a
// healable 400 straight to the client. Requiring the family word keeps an unrelated
// 400 (context length, an unsupported parameter) from spending an upstream call that
// would only return the same error.
//
// A 400 is the only class where the payload is the plausible cause: 401/403 are
// identity, 404 is routing, 429 and 5xx are transient, and the ordinary retry classes
// already own those. The caller pairs this with stripUnverifiableReasoning, which
// returns false when the request carries no token, so the extra attempt is spent only
// on requests that replay one. A 400 that names the family for another reason (a
// missing thought_signature) costs one cheap call that is rejected before inference
// and returns the same error; a successful response is never touched, because the
// strip runs only after a refusal.
//
// Two exclusions are certain to earn the same 400 again. Anthropic's documented
// "`thinking` or `redacted_thinking` blocks in the latest assistant message cannot be
// modified": the strip drops those blocks. And a 400 that names a reasoning
// configuration parameter (see reasoningConfigParams) but no replayed-token field:
// the strip leaves the parameter in place.
//
// A thinking block "bound to a different conversation" is a third. Its signature is
// valid, but the content before it changed since it was created. The client keeps the
// block in its history, so the 400 returns next turn, and the 200 a stripped retry earns
// carries a new block bound to a prefix with no thinking, which the client then replays
// after the blocks it still holds. The caller gets the 400 and owns the fix: removing the
// block from its history or sending thinking.block_binding.
// https://platform.claude.com/docs/en/build-with-claude/preserved-thinking/fix-bound-to-a-different-conversation
func shouldStripReasoningAfterClientError(err *schemas.BifrostError) bool {
	if err == nil || err.Error == nil || err.StatusCode == nil || *err.StatusCode != 400 {
		return false
	}
	message := strings.ToLower(err.Error.Message)
	if strings.Contains(message, "cannot be modified") || strings.Contains(message, thinkingPrefixBindingMismatchMarker) {
		return false
	}
	if containsAnyMarker(message, reasoningConfigParams) && !namesEncryptedReasoningField(message) {
		return false
	}
	return containsAnyMarker(message, reasoningTokenWords)
}

// shouldRetryThinkingWithDropBlock reports whether a "bound to a different conversation" 400
// earns one resend of the unchanged request with thinking.block_binding "drop_block", so the
// host drops only the block whose prefix changed and the turn answers. Unlike stripping every
// thinking block, the reply is created against the history the client holds, so the next turn
// carries no new bad block. The client still holds the old one, so each later turn of that
// session repeats the 400 and this retry. Clients that cannot heal (claude-cli <= 2.1.250,
// Codex) would otherwise get the same 400 on every turn.
//
// It fires once per request, only on a host that takes the binding beta, and never for token
// counting, a caller that set block_binding itself (that caller asked for the 400), or a
// thinking.type that takes no binding (disabled, between_tools), which it would resend unchanged.
// https://platform.claude.com/docs/en/build-with-claude/preserved-thinking/fix-bound-to-a-different-conversation
func shouldRetryThinkingWithDropBlock(ctx *schemas.BifrostContext, req *schemas.BifrostRequest, err *schemas.BifrostError, baseProvider schemas.ModelProvider) bool {
	if err == nil || err.Error == nil || err.StatusCode == nil || *err.StatusCode != 400 || req == nil ||
		!strings.Contains(strings.ToLower(err.Error.Message), thinkingPrefixBindingMismatchMarker) ||
		!anthropic.ProviderFeatures[baseProvider].ThinkingBinding || anthropic.ThinkingDropBlockRetry(ctx) {
		return false
	}
	var rawBody []byte
	var binding *schemas.ReasoningBlockBinding
	var extraParams map[string]interface{}
	var model string
	switch {
	case req.ResponsesRequest != nil:
		rawBody, model = req.ResponsesRequest.RawRequestBody, req.ResponsesRequest.Model
		if params := req.ResponsesRequest.Params; params != nil {
			extraParams = params.ExtraParams
			if params.Reasoning != nil {
				binding = params.Reasoning.BlockBinding
			}
		}
	case req.ChatRequest != nil:
		rawBody, model = req.ChatRequest.RawRequestBody, req.ChatRequest.Model
		if params := req.ChatRequest.Params; params != nil {
			extraParams = params.ExtraParams
			if params.Reasoning != nil {
				binding = params.Reasoning.BlockBinding
			}
		}
	default:
		return false
	}
	return !anthropic.CallerSetThinkingBlockBinding(ctx, rawBody, binding, extraParams["thinking"]) &&
		!anthropic.ThinkingDropBlockRetryNoop(ctx, rawBody, baseProvider, model)
}

// isEncryptedReasoningRejection reports whether err is an upstream refusal to accept
// replayed encrypted reasoning content, as far as the known phrasings go.
//
// It no longer gates the fail-soft retry; shouldStripReasoningAfterClientError does,
// on status alone. This classifier labels the retry in logs and metrics, so an
// operator can tell a recognised token refusal from a speculative strip after an
// unrelated 400. A miss here costs a less specific log line, not a failed turn.
//
// encrypted_content is bound to the identity that minted it: the item id it was
// issued with, the API key's organization, and the serving endpoint. A gateway
// legitimately changes any of those between turns of one conversation -- key
// rotation across a multi-key pool, a fallback that served an earlier turn from a
// different provider, or a client whose traffic starts (or stops) being routed
// through Bifrost mid-session. The ciphertext arrives byte-perfect and is still
// undecryptable, and no amount of retrying the same payload will fix it.
//
// Older deployments return no code field, so the message text is checked as a
// fallback. Providers other than OpenAI return no code for this at all and describe
// the refusal in terms of the field they received the payload in, so the text check
// also covers those (see encryptedReasoningFieldMarkers). Every check is gated on
// 400: a 5xx carrying similar text is a transient upstream fault the normal retry
// path already covers.
func isEncryptedReasoningRejection(err *schemas.BifrostError) bool {
	if err == nil || err.Error == nil {
		return false
	}
	if err.StatusCode == nil || *err.StatusCode != 400 {
		return false
	}
	if err.Error.Code != nil && strings.Contains(*err.Error.Code, encryptedContentErrorCode) {
		return true
	}
	message := strings.ToLower(err.Error.Message)
	if strings.Contains(message, encryptedContentErrorCode) ||
		(strings.Contains(message, "encrypted content") && strings.Contains(message, "could not be verified")) {
		return true
	}

	// Anthropic's neighbouring 400 -- "`thinking` or `redacted_thinking` blocks in the
	// latest assistant message cannot be modified" -- names the same block and is the
	// exact opposite complaint: the payload was dropped or rewritten, not unverifiable.
	// The strip drops the redacted block outright, so treating this as a fail-soft
	// trigger would spend an upstream call to arrive at the same error, worse.
	if strings.Contains(message, "cannot be modified") {
		return false
	}
	// A prefix binding mismatch names the same signature, but the signature verified; the
	// content before the block changed (see shouldStripReasoningAfterClientError).
	if strings.Contains(message, thinkingPrefixBindingMismatchMarker) {
		return false
	}

	// Bedrock runtime's OpenAI-compatible Responses endpoint uses validation_error
	// for model/account-bound reasoning replay. Match its specific refusal rather
	// than treating unrelated reasoning validation errors as recoverable.
	if strings.Contains(message, "encrypted reasoning was created for a different account or model") {
		return true
	}

	if !namesEncryptedReasoningField(message) {
		return false
	}
	return containsAnyMarker(message, unverifiablePayloadMarkers) ||
		containsAnyMarker(message, unsupportedFieldMarkers)
}

// isReasoningItemIDRejection reports whether an upstream refused a replayed
// Responses reasoning item because its server-side id cannot be resolved. Some
// OpenAI-compatible providers return encrypted_content for stateless replay but
// issue item ids that are scoped to the response that created them. Replaying
// the whole item then fails even though the encrypted payload remains usable.
func isReasoningItemIDRejection(err *schemas.BifrostError) bool {
	if err == nil || err.Error == nil || err.StatusCode == nil || *err.StatusCode != 400 {
		return false
	}
	message := strings.ToLower(err.Error.Message)
	return strings.Contains(message, "referenced reasoning item") &&
		(strings.Contains(message, "not found") || strings.Contains(message, "expired"))
}

// encryptedReasoningCarriers returns the input array and raw body of the request
// shape that replays reasoning items, or nils when this request carries none.
//
// Three endpoints replay the same []ResponsesMessage and all three reach the
// provider through the retry loop that calls the strip: /v1/responses, its
// token-counting twin, and /v1/responses/compact. The last one is a separate
// top-level request rather than a flag on the first, and a coding CLI resuming a
// session hits it with the entire prior transcript -- the exact payload most likely
// to be refused. Keying the strip off one shape would hand that 400 straight to
// the client, so the shapes are resolved here and rewritten by one code path.
//
// Pointers are returned rather than values because both branches write back.
func encryptedReasoningCarriers(req *schemas.BifrostRequest) (input *[]schemas.ResponsesMessage, rawBody *[]byte) {
	if req == nil {
		return nil, nil
	}
	switch {
	case req.ResponsesRequest != nil:
		return &req.ResponsesRequest.Input, &req.ResponsesRequest.RawRequestBody
	case req.CountTokensRequest != nil:
		return &req.CountTokensRequest.Input, &req.CountTokensRequest.RawRequestBody
	case req.CompactionRequest != nil:
		return &req.CompactionRequest.Input, &req.CompactionRequest.RawRequestBody
	default:
		return nil, nil
	}
}

// stripResponsesReasoningItemIDs removes only the server-side handles from
// replayed Responses reasoning items. The visible summary and encrypted_content
// survive so providers that support stateless replay retain the prior turn's
// reasoning state.
func stripResponsesReasoningItemIDs(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) bool {
	inputRef, rawBodyRef := encryptedReasoningCarriers(req)
	if inputRef == nil {
		return false
	}
	if ctx != nil {
		if isLargePayload, ok := ctx.Value(schemas.BifrostContextKeyLargePayloadMode).(bool); ok && isLargePayload {
			return false
		}
		if useRawBody, ok := ctx.Value(schemas.BifrostContextKeyUseRawRequestBody).(bool); ok && useRawBody {
			return stripRawResponsesReasoningItemIDs(rawBodyRef)
		}
	}

	input := *inputRef
	rewritten := make([]schemas.ResponsesMessage, len(input))
	copy(rewritten, input)
	changed := false
	for i := range rewritten {
		if rewritten[i].ID == nil || rewritten[i].ResponsesReasoning == nil {
			continue
		}
		rewritten[i].ID = nil
		changed = true
	}
	if !changed {
		return false
	}
	*inputRef = rewritten
	return true
}

func stripRawResponsesReasoningItemIDs(rawBody *[]byte) bool {
	if rawBody == nil || len(*rawBody) == 0 {
		return false
	}
	input := gjson.GetBytes(*rawBody, "input")
	if !input.IsArray() {
		return false
	}

	items := make([]string, 0, len(input.Array()))
	changed := false
	for _, item := range input.Array() {
		rest := item.Raw
		if gjson.Get(rest, "type").String() == string(schemas.ResponsesMessageTypeReasoning) &&
			gjson.Get(rest, "id").Exists() {
			if withoutID, err := sjson.Delete(rest, "id"); err == nil {
				rest = withoutID
				changed = true
			}
		}
		items = append(items, rest)
	}
	if !changed {
		return false
	}
	updated, err := sjson.SetRawBytes(*rawBody, "input", []byte("["+strings.Join(items, ",")+"]"))
	if err != nil {
		return false
	}
	*rawBody = updated
	return true
}

// stripUnverifiableReasoning removes the parts of a replayed reasoning turn that only
// the identity that minted them can verify, reporting whether anything changed.
//
// Two request shapes carry replayed reasoning and both reach the provider through the
// retry loop, so both are handled here:
//
//   - Responses-shaped (/v1/responses, its token-counting twin, /v1/responses/compact),
//     where the payload rides on reasoning items.
//   - Chat-shaped (/v1/chat/completions, /v1/messages), where it rides on an assistant
//     message's reasoning_details. This is the shape a complexity or virtual-model
//     router produces: it picks a model per turn, so turn N+1 replays a thinking block
//     minted by whichever model answered turn N, and the new model refuses the
//     signature it did not issue ("messages.N.content.0: Invalid `signature` in
//     `thinking` block"). Handling only the Responses shape handed that 400 straight
//     to the client -- isEncryptedReasoningRejection already recognised the refusal,
//     but the strip it gates returned false, so no retry ever happened.
func stripUnverifiableReasoning(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) bool {
	if req == nil {
		return false
	}
	if req.ChatRequest != nil {
		return stripChatUnverifiableReasoning(ctx, req.ChatRequest)
	}
	return stripResponsesEncryptedContent(ctx, req)
}

// stripChatUnverifiableReasoning clears signatures and encrypted payloads from every
// assistant turn's reasoning_details, dropping details left with nothing to say.
//
// The visible reasoning text and summaries survive: the model loses the verifiable
// chain of thought from earlier turns but keeps the narrative, which is what a client
// that never captured a signature would have sent anyway.
//
// The caller's slice and structs are shared with plugins and the transport layer, so
// the rewrite builds new slices and clones each message it touches rather than
// mutating in place.
func stripChatUnverifiableReasoning(ctx *schemas.BifrostContext, req *schemas.BifrostChatRequest) bool {
	if req == nil || len(req.Input) == 0 {
		return false
	}

	// Large-payload mode streams a body core never parsed, so it returns false rather
	// than claiming a change it cannot make: the answer must be truthful, because the
	// caller spends an upstream call on a true.
	//
	// Raw passthrough sends the client's own bytes, so the rewrite has to be written per
	// dialect. It is dispatched on the integration rather than declined outright because
	// /v1/messages is the route this failure actually arrives on -- a router replaying a
	// thinking block minted by another model, which is the case the doc comment above
	// describes. Declining here meant the typed path healed that request while the
	// drop-in route handed the client the same 400.
	if ctx != nil {
		if isLargePayload, ok := ctx.Value(schemas.BifrostContextKeyLargePayloadMode).(bool); ok && isLargePayload {
			return false
		}
		if useRawBody, ok := ctx.Value(schemas.BifrostContextKeyUseRawRequestBody).(bool); ok && useRawBody {
			// Only the Anthropic Messages dialect is rewritten. Gemini is the other
			// integration that enables raw chat passthrough, but its thought_signature
			// rides inside parts[*] on a generateContent body -- applying the Anthropic
			// field paths there would corrupt the request, and nothing shows it produces
			// this refusal, so it keeps the truthful false.
			if integrationType, _ := ctx.Value(schemas.BifrostContextKeyIntegrationType).(string); integrationType == "anthropic" {
				return stripRawAnthropicChatThinking(&req.RawRequestBody)
			}
			return false
		}
	}

	rewritten := make([]schemas.ChatMessage, len(req.Input))
	copy(rewritten, req.Input)

	// Anthropic refuses a blanked signature wherever it appears, so there the detail is
	// dropped whole rather than emptied (see dropsWholeReasoningBlocks).
	dropWhole := dropsWholeReasoningBlocks(ctx, req.Model)

	changed := false
	for i := range rewritten {
		// The chat analogue of the Responses call-id strip: the Gemini chat converter
		// carries the thought signature inside tool_calls[].id as "<id>_ts_<signature>"
		// and rebuilds it from there, so a history minted on the other platform has no
		// reasoning detail to strip and the retry never fired. Cloned only when a strip
		// is needed, so the caller's slices are never mutated.
		if assistant := rewritten[i].ChatAssistantMessage; assistant != nil && len(assistant.ToolCalls) > 0 {
			var cloned []schemas.ChatAssistantMessageToolCall
			clone := func() {
				if cloned == nil {
					cloned = make([]schemas.ChatAssistantMessageToolCall, len(assistant.ToolCalls))
					copy(cloned, assistant.ToolCalls)
				}
			}
			for j := range assistant.ToolCalls {
				if id := assistant.ToolCalls[j].ID; id != nil {
					if base := providerUtils.StripThoughtSignature(*id); base != *id {
						clone()
						cloned[j].ID = &base
					}
				}
				// The Gemini chat converter also replays the signature from
				// extra_content.google.thought_signature.
				if extra, ok := stripExtraContentThoughtSignature(assistant.ToolCalls[j].ExtraContent); ok {
					clone()
					cloned[j].ExtraContent = extra
				}
			}
			if cloned != nil {
				assistantCopy := *assistant
				assistantCopy.ToolCalls = cloned
				rewritten[i].ChatAssistantMessage = &assistantCopy
				changed = true
			}
		}
		if tool := rewritten[i].ChatToolMessage; tool != nil && tool.ToolCallID != nil {
			if base := providerUtils.StripThoughtSignature(*tool.ToolCallID); base != *tool.ToolCallID {
				toolCopy := *tool
				toolCopy.ToolCallID = &base
				rewritten[i].ChatToolMessage = &toolCopy
				changed = true
			}
		}

		assistant := rewritten[i].ChatAssistantMessage
		if assistant == nil || len(assistant.ReasoningDetails) == 0 {
			continue
		}
		details, detailsChanged := stripChatReasoningDetails(assistant.ReasoningDetails)
		if dropWhole {
			details, detailsChanged = dropChatReasoningDetails(assistant.ReasoningDetails)
		}
		if !detailsChanged {
			continue
		}
		assistantCopy := *assistant
		assistantCopy.ReasoningDetails = details
		rewritten[i].ChatAssistantMessage = &assistantCopy
		changed = true
	}

	if !changed {
		return false
	}
	req.Input = rewritten
	return true
}

// stripExtraContentThoughtSignature returns a copy of a tool call's extra_content without
// google.thought_signature, and whether there was one to remove.
func stripExtraContentThoughtSignature(extraContent json.RawMessage) (json.RawMessage, bool) {
	const path = "google.thought_signature"
	if len(extraContent) == 0 || !gjson.GetBytes(extraContent, path).Exists() {
		return nil, false
	}
	stripped, err := sjson.DeleteBytes(extraContent, path)
	if err != nil {
		return nil, false
	}
	return stripped, true
}

// stripChatReasoningDetails returns the details with every signature and encrypted
// payload removed, and whether anything was removed. Details left with neither text
// nor summary are dropped rather than forwarded as empty shells.
func stripChatReasoningDetails(details []schemas.ChatReasoningDetails) ([]schemas.ChatReasoningDetails, bool) {
	changed := false
	kept := make([]schemas.ChatReasoningDetails, 0, len(details))
	// detail is the loop's copy, so clearing its fields leaves the caller's slice alone.
	for _, detail := range details {
		if detail.Signature == nil && detail.Data == nil {
			kept = append(kept, detail)
			continue
		}
		changed = true
		detail.Signature = nil
		detail.Data = nil
		if detail.Text == nil && detail.Summary == nil {
			continue
		}
		kept = append(kept, detail)
	}
	if !changed {
		return nil, false
	}
	return kept, true
}

// dropChatReasoningDetails removes every reasoning detail carrying an unverifiable
// payload, reporting whether any were removed. Unlike stripChatReasoningDetails the
// text does not survive: on Anthropic it is the thinking prose the refused signature
// signed, and replaying it without a valid signature is itself a 400.
func dropChatReasoningDetails(details []schemas.ChatReasoningDetails) ([]schemas.ChatReasoningDetails, bool) {
	kept := make([]schemas.ChatReasoningDetails, 0, len(details))
	changed := false
	for _, detail := range details {
		if detail.Signature != nil || detail.Data != nil {
			changed = true
			continue
		}
		kept = append(kept, detail)
	}
	if !changed {
		return nil, false
	}
	return kept, true
}

// contentBlockReasoningCarriers name the ResponsesMessageContentBlock fields that can
// hold a payload the next upstream cannot verify. Both are cleared in one pass: the
// strip gets a single retry, so healing one field per attempt would need two upstream
// calls to reach a payload the upstream accepts.
var contentBlockReasoningCarriers = []string{"signature", "encrypted_content"}

// contentBlockTypeEncryptedContent is the block type Codex multi_agent v1 uses to carry a
// subagent task's ciphertext on an agent_message: {"type":"encrypted_content",
// "encrypted_content":"..."}. The block holds nothing but that field.
const contentBlockTypeEncryptedContent = "encrypted_content"

// dropsWholeContentBlock reports whether the strip must remove a content block rather than
// clear its encrypted_content. An "encrypted_content" block is nothing but the field, so a
// blanked one is refused with "Missing required parameter:
// 'input[N].content[M].encrypted_content'" (ticket 11340: a Codex subagent turn moved from
// Azure East to Azure West). It carries no text, so dropping it loses nothing visible. Every
// other block keeps its text and loses only the field.
func dropsWholeContentBlock(blockType string) bool {
	return blockType == contentBlockTypeEncryptedContent
}

// dropsWholeReasoningBlocks reports whether the upstream this request is bound for
// requires a replayed thinking block to be deleted outright rather than emptied.
//
// Anthropic verifies a thinking block's signature on every assistant turn it receives,
// not only the latest, and answers a blanked one with "messages.N.content.M: Invalid
// `signature` in `thinking` block". Clearing the field therefore turns a request the
// API accepts into one it refuses -- measured against the live API on
// claude-sonnet-4-5, claude-haiku-4-5 and claude-opus-5: the same history replays 200
// untouched, 400 with signatures blanked, and 200 again with the blocks removed whole.
// Removal is accepted on every turn including the latest, with tool_use present and
// thinking still enabled, so no turn has to be spared and thinking need not be
// disabled for the retry.
//
// Gated on the family rather than the provider key, because the behaviour follows the
// model: Claude is served from Anthropic, Bedrock and Vertex alike. OpenAI keeps the
// blanking path -- a reasoning summary without encrypted_content is legal there, and
// dropping the item would throw away narrative the model can still use.
func dropsWholeReasoningBlocks(ctx *schemas.BifrostContext, model string) bool {
	return schemas.IsAnthropicModelFamily(ctx, model)
}

// dropReasoningContentBlocks removes every reasoning content block that carries an
// unverifiable payload, reporting whether any were removed.
func dropReasoningContentBlocks(content *schemas.ResponsesMessageContent) ([]schemas.ResponsesMessageContentBlock, bool) {
	if content == nil || len(content.ContentBlocks) == 0 {
		return nil, false
	}
	kept := make([]schemas.ResponsesMessageContentBlock, 0, len(content.ContentBlocks))
	changed := false
	for _, block := range content.ContentBlocks {
		if block.Signature != nil || block.EncryptedContent != nil {
			changed = true
			continue
		}
		kept = append(kept, block)
	}
	if !changed {
		return nil, false
	}
	return kept, true
}

// stripRawAnthropicChatThinking rewrites a buffered Anthropic Messages body so no
// unverifiable thinking payload survives on any assistant turn, reporting whether
// anything changed. Each surviving block keeps its original bytes
// (minus the edited field) so fields Bifrost's schema does not model are not lost on
// the way through.
//
// The two block types are handled differently because their payloads differ in kind:
//
//   - thinking: the signature is the unverifiable half, and the thinking text is the
//     client's own bytes. The signature is blanked rather than deleted, matching what
//     convertBifrostReasoningToAnthropicThinking already puts on the wire for reasoning
//     that carries no signature ("required by the Agent SDK ... default to empty rather
//     than omitting the field"), so the retry sends a shape this provider already accepts.
//   - redacted_thinking: `data` IS the whole block, so blanking it would forward an empty
//     shell. The block is dropped instead, which is what a client that never captured
//     redacted reasoning would have sent.
//
// A turn that removal would leave with an empty content array is left untouched: Anthropic
// rejects an empty array, and dropping the message would break user/assistant alternation.
// That turn keeps its unverifiable block and the retry will fail again -- but only when the
// assistant turn was redacted-only, and reporting a change that cannot help is worse.
func stripRawAnthropicChatThinking(rawBody *[]byte) bool {
	if rawBody == nil || len(*rawBody) == 0 {
		return false
	}
	body := *rawBody
	messages := gjson.GetBytes(body, "messages")
	if !messages.IsArray() {
		return false
	}

	// A thinking block is deleted, never emptied. Anthropic verifies the signature on
	// every turn it appears in and answers a blanked one with "messages.N.content.M:
	// Invalid `signature` in `thinking` block", so the rewrite that used to run here --
	// blank the signature, keep the prose -- turned a request the API accepts into one
	// it refuses. Removing the blocks is accepted on every turn including the latest,
	// with tool_use present and thinking still enabled; measured against the live API on
	// claude-sonnet-4-5, claude-haiku-4-5 and claude-opus-5.
	// https://platform.claude.com/docs/en/build-with-claude/thinking#preserving-thinking-blocks
	// Each message is rewritten in its own JSON and the messages array is written back
	// once. Addressing through the whole body (messages.<i>.content) would reserialise
	// the entire request per changed message, making this O(messages x body).
	// Pinned by TestStripRawAnthropicChatThinking_AllocationScaling.
	changed := false
	var rebuilt [][]byte
	for _, message := range messages.Array() {
		messageRaw := []byte(message.Raw)
		content := message.Get("content")
		// The shorthand string form carries no blocks, so there is nothing to rewrite.
		if !content.IsArray() {
			rebuilt = append(rebuilt, messageRaw)
			continue
		}

		blocks := content.Array()
		kept := make([]string, 0, len(blocks))
		messageChanged := false
		for _, block := range blocks {
			switch block.Get("type").String() {
			case "redacted_thinking":
				messageChanged = true
				continue
			case "thinking":
				if !block.Get("signature").Exists() {
					break
				}
				messageChanged = true
				continue
			}
			kept = append(kept, block.Raw)
		}

		if !messageChanged || len(kept) == 0 {
			rebuilt = append(rebuilt, messageRaw)
			continue
		}
		updated, err := sjson.SetRawBytes(messageRaw, "content", []byte("["+strings.Join(kept, ",")+"]"))
		if err != nil {
			rebuilt = append(rebuilt, messageRaw)
			continue
		}
		rebuilt = append(rebuilt, updated)
		changed = true
	}

	if !changed {
		return false
	}
	updated, err := sjson.SetRawBytes(body, "messages", joinRawJSONArray(rebuilt, len(body)))
	if err != nil {
		return false
	}
	*rawBody = updated
	return true
}

// joinRawJSONArray concatenates pre-encoded JSON values into one array, so a batch of
// element-local edits costs a single write of the enclosing document instead of one per
// element.
func joinRawJSONArray(parts [][]byte, sizeHint int) []byte {
	var buf bytes.Buffer
	buf.Grow(sizeHint)
	buf.WriteByte('[')
	for i, p := range parts {
		if i > 0 {
			buf.WriteByte(',')
		}
		buf.Write(p)
	}
	buf.WriteByte(']')
	return buf.Bytes()
}

// stripContentBlockReasoningPayloads returns the message's content blocks with every
// unverifiable reasoning payload removed -- signature and encrypted_content -- and
// whether anything was removed. A block of type "encrypted_content" is dropped whole (see
// dropsWholeContentBlock). Anthropic thinking replayed over the Responses shape
// carries its signature here rather than on the reasoning item, so clearing the
// reasoning item's encrypted_content alone left the unverifiable half in place; the
// block models encrypted_content too, so a block-only ciphertext survived the same way.
func stripContentBlockReasoningPayloads(content *schemas.ResponsesMessageContent) ([]schemas.ResponsesMessageContentBlock, bool) {
	if content == nil || len(content.ContentBlocks) == 0 {
		return nil, false
	}
	blocks := make([]schemas.ResponsesMessageContentBlock, 0, len(content.ContentBlocks))
	changed := false
	for _, block := range content.ContentBlocks {
		if dropsWholeContentBlock(string(block.Type)) {
			changed = true
			continue
		}
		if block.Signature != nil {
			block.Signature = nil
			changed = true
		}
		if block.EncryptedContent != nil {
			block.EncryptedContent = nil
			changed = true
		}
		blocks = append(blocks, block)
	}
	if !changed {
		return nil, false
	}
	return blocks, true
}

// stripResponsesEncryptedContent removes encrypted_content from every reasoning item
// in a Responses-shaped request, reporting whether anything changed. Reasoning items
// left with nothing to say -- no summary and no content blocks -- are dropped entirely
// rather than forwarded as bare ids the upstream never issued.
//
// Summaries, call ids and every other item are preserved: the model loses the verbatim
// chain of thought from earlier turns but keeps the visible narrative, which is what
// a client that never captured encrypted reasoning would have sent anyway. On a retry to
// OpenAI's Responses API item ids are not: see detachableItemTypes and clearsReplayedItemIDs.
//
// Both wire forms are handled, because the answer must be truthful for the caller to
// decide whether a retry is worth an upstream call:
//
//   - Typed input, the normal path. The slice and the reasoning structs it points at
//     are shared with the caller (plugins and the transport layer hold the same
//     pointers), so the rewrite builds a new slice and clones each reasoning struct it
//     touches instead of mutating in place.
//   - Raw request body passthrough, where the typed input is not what reaches the
//     provider. Items are filtered by their verbatim JSON so unknown fields survive.
//
// Large-payload mode is the one case that returns false with work left undone: the
// body streams straight from a reader that core never parsed and cannot rewrite, so
// claiming a change would buy a second identical upstream call.
func stripResponsesEncryptedContent(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) bool {
	inputRef, rawBodyRef := encryptedReasoningCarriers(req)
	if inputRef == nil {
		return false
	}

	targetProvider, targetModel, _ := req.GetRequestFields()
	// Compaction looks a stripped reasoning id up and answers 404, so that id goes on every provider.
	dropItemIDs := req.CompactionRequest != nil
	clearIDs := clearsReplayedItemIDs(ctx, targetProvider, targetModel)

	if ctx != nil {
		if isLargePayload, ok := ctx.Value(schemas.BifrostContextKeyLargePayloadMode).(bool); ok && isLargePayload {
			return false
		}
		if useRawBody, ok := ctx.Value(schemas.BifrostContextKeyUseRawRequestBody).(bool); ok && useRawBody {
			// /anthropic/v1/messages is typed as Responses but its raw body is an Anthropic messages array.
			if integrationType, _ := ctx.Value(schemas.BifrostContextKeyIntegrationType).(string); integrationType == "anthropic" {
				return stripRawAnthropicChatThinking(rawBodyRef)
			}
			return stripRawResponsesEncryptedContent(rawBodyRef, dropItemIDs, clearIDs)
		}
	}

	if len(*inputRef) == 0 {
		return false
	}

	input := *inputRef

	// Anthropic refuses a blanked signature on every turn it appears in, so there the
	// only rewrite it accepts is deleting the block (see dropsWholeReasoningBlocks).
	dropWhole := dropsWholeReasoningBlocks(ctx, targetModel)

	signedSearches := schemas.SignedToolSearchCalls(input)
	stripped := make([]schemas.ResponsesMessage, 0, len(input))
	changed := false

	for _, message := range input {
		messageChanged := false

		// A tool search item is history, not reasoning: it outlives the signature Google put on it, and
		// is held in decoded form so a converter can rebuild it without one.
		if message.Type != nil && (*message.Type == schemas.ResponsesMessageTypeToolSearchCall || *message.Type == schemas.ResponsesMessageTypeToolSearchOutput) {
			unsigned, signed := message.WithoutEncryptedContent()
			if !signed && message.ResponsesToolMessage != nil && message.CallID != nil {
				_, signed = signedSearches[*message.CallID] // the other half of a signed pair
			}
			if signed {
				unsigned.ResponsesReasoning = nil
				stripped = append(stripped, unsigned.WithoutPreservedBytes())
				changed = true
				continue
			}
		}

		// Gemini and Vertex mint no encrypted_content: the thought signature rides on the
		// function call, and the converters carry it inside the call id as
		// "<id>_ts_<signature>" and rebuild thoughtSignature from that suffix on the way
		// back in. A history minted on the other platform therefore had nothing below to
		// strip, the strip reported false, and the one fail-soft retry never fired: the
		// "Corrupted thought signature." 400 reached the client. The suffix IS the token
		// here, so it is dropped from the call and from its output (both strip to the same
		// base id, which is what keeps them paired), and from an item id the streaming path
		// built from the call id. A tool item is never an emptied reasoning item, so it is
		// appended here rather than routed through the survival check below.
		if message.ResponsesToolMessage != nil && message.ResponsesToolMessage.CallID != nil {
			callID := *message.ResponsesToolMessage.CallID
			if base := providerUtils.StripThoughtSignature(callID); base != callID {
				toolCopy := *message.ResponsesToolMessage
				toolCopy.CallID = &base
				message.ResponsesToolMessage = &toolCopy
				if message.ID != nil {
					if baseID := providerUtils.StripThoughtSignature(*message.ID); baseID != *message.ID {
						message.ID = &baseID
					}
				}
				changed = true
				stripped = append(stripped, message)
				continue
			}
		}

		if message.ResponsesReasoning != nil && message.ResponsesReasoning.EncryptedContent != nil {
			reasoningCopy := *message.ResponsesReasoning
			reasoningCopy.EncryptedContent = nil
			if dropWhole {
				// The summary is the visible half of the same block. Anthropic replays it
				// as the thinking text the refused signature signed, so it cannot outlive
				// the signature the way an OpenAI summary can.
				reasoningCopy.Summary = nil
			}
			message.ResponsesReasoning = &reasoningCopy
			messageChanged = true
		}

		// A thinking signature rides on the content block rather than the reasoning
		// item, so a message can need the strip with encrypted_content already absent.
		blocks, ok := stripContentBlockReasoningPayloads(message.Content)
		if dropWhole {
			blocks, ok = dropReasoningContentBlocks(message.Content)
		}
		if ok {
			contentCopy := *message.Content
			contentCopy.ContentBlocks = blocks
			message.Content = &contentCopy
			messageChanged = true
		}

		if !messageChanged {
			stripped = append(stripped, message)
			continue
		}

		changed = true
		if dropItemIDs {
			// message is the loop's copy of the slice element, so this writes to the new
			// slice only, leaving the caller's items alone the way reasoningCopy does.
			message.ID = nil
		}

		// An item the strip emptied is dropped rather than forwarded as a shell: providers
		// reject an empty content array outright. Only items the strip actually touched
		// reach here, so an untouched message keeps its own content either way.
		//
		// The test is what SURVIVES, not what the item is called. Gating on the reasoning
		// shape missed both directions in turn: a reasoning-typed item whose payload rode
		// on a content block (the Anthropic dialect, with ResponsesReasoning left nil) was
		// forwarded empty, and so was a message-typed item whose content was nothing but
		// signed reasoning blocks.
		hasSummary := message.ResponsesReasoning != nil && len(message.ResponsesReasoning.Summary) > 0
		hasContent := message.Content != nil &&
			(len(message.Content.ContentBlocks) > 0 || message.Content.ContentStr != nil)
		if !hasSummary && !hasContent {
			continue
		}
		stripped = append(stripped, message)
	}

	if !changed {
		return false
	}

	// stripped holds copies of the caller's items, so clearing a pointer here leaves theirs alone.
	for i := range stripped {
		if clearIDs && detachableItemTypes[responsesItemType(&stripped[i])] && !isReasoningReference(&stripped[i]) {
			stripped[i].ID = nil
		}
	}

	*inputRef = stripped
	return true
}

// detachableItemTypes replay without an id; the strip clears theirs so none points at dropped reasoning.
var detachableItemTypes = map[string]bool{
	string(schemas.ResponsesMessageTypeReasoning):      true,
	string(schemas.ResponsesMessageTypeMessage):        true,
	string(schemas.ResponsesMessageTypeFunctionCall):   true,
	string(schemas.ResponsesMessageTypeCustomToolCall): true,
	string(schemas.ResponsesMessageTypeWebSearchCall):  true,
	string(schemas.ResponsesMessageTypeComputerCall):   true,
	string(schemas.ResponsesMessageTypeMCPCall):        true,
	string(schemas.ResponsesMessageTypeMCPListTools):   true,
}

// clearsReplayedItemIDs reports whether the retry goes to OpenAI's Responses API, the only upstream that pairs item ids with reasoning.
func clearsReplayedItemIDs(ctx *schemas.BifrostContext, provider schemas.ModelProvider, model string) bool {
	switch schemas.ResolveBaseProvider(ctx, provider) {
	case schemas.OpenAI, schemas.Azure:
		return !schemas.IsAnthropicModelFamily(ctx, model)
	}
	return false
}

// isReasoningReference reports an id-only reasoning item, which resolves server-side and keeps its id.
func isReasoningReference(message *schemas.ResponsesMessage) bool {
	if responsesItemType(message) != string(schemas.ResponsesMessageTypeReasoning) || message.Content != nil {
		return false
	}
	reasoning := message.ResponsesReasoning
	return reasoning == nil || (len(reasoning.Summary) == 0 && reasoning.EncryptedContent == nil)
}

// responsesItemType returns an input item's wire type, inferring it for the untyped
// reasoning and role-only message shapes.
func responsesItemType(message *schemas.ResponsesMessage) string {
	switch {
	case message.Type != nil:
		return string(*message.Type)
	case message.ResponsesReasoning != nil:
		return string(schemas.ResponsesMessageTypeReasoning)
	case message.Role != nil:
		return string(schemas.ResponsesMessageTypeMessage)
	}
	return ""
}

// stripRawResponsesEncryptedContent applies the same rewrite to a buffered raw request
// body, which is what reaches the provider when the caller opted into passthrough.
// Each surviving item keeps its original bytes (minus the deleted fields) so fields
// Bifrost's schema does not model are not lost on the way through.
//
// dropItemIDs and clearIDs carry the caller's target decisions, described at their assignment.
func stripRawResponsesEncryptedContent(rawBody *[]byte, dropItemIDs, clearIDs bool) bool {
	if rawBody == nil {
		return false
	}
	body := *rawBody
	if len(body) == 0 {
		return false
	}
	input := gjson.GetBytes(body, "input")
	if !input.IsArray() {
		return false
	}

	items := make([]string, 0, len(input.Array()))
	changed := false
	for _, item := range input.Array() {
		rest := item.Raw
		itemChanged := false

		// The raw analogue of the call-id strip on the typed path: a Gemini/Vertex thought
		// signature lives in call_id (and in an item id built from it), not in any
		// reasoning field. Rewritten in place and appended directly, since a tool item can
		// never be an emptied reasoning item.
		if callID := gjson.Get(rest, "call_id"); callID.Type == gjson.String {
			if base := providerUtils.StripThoughtSignature(callID.Str); base != callID.Str {
				updated, err := sjson.Set(rest, "call_id", base)
				if err != nil {
					items = append(items, item.Raw)
					continue
				}
				if itemID := gjson.Get(updated, "id"); itemID.Type == gjson.String {
					if baseID := providerUtils.StripThoughtSignature(itemID.Str); baseID != itemID.Str {
						if withID, err := sjson.Set(updated, "id", baseID); err == nil {
							updated = withID
						}
					}
				}
				changed = true
				items = append(items, updated)
				continue
			}
		}

		if gjson.Get(rest, "encrypted_content").Exists() {
			updated, err := sjson.Delete(rest, "encrypted_content")
			if err != nil {
				// Leave the item untouched rather than corrupting it; the retry still
				// helps if the other items carried the unverifiable content.
				items = append(items, item.Raw)
				continue
			}
			rest, itemChanged = updated, true
		}

		// The raw analogue of stripContentBlockReasoningPayloads. Keying the whole item
		// off a top-level encrypted_content forwarded an item whose only carrier was a
		// content-block signature -- replayed Anthropic thinking -- verbatim AND reported
		// no change, so the one fail-soft retry never fired on the passthrough path even
		// though the typed path heals the identical request.
		//
		// Deleting a field inside a block never reorders the content array, so the indices
		// read before the deletes stay valid. A string-valued content yields a one-element
		// array carrying neither field, and falls through untouched.
		// Each carrier is dropped from the block's own JSON and the content array is
		// written back once. Deleting content.<i>.<field> through the whole item would
		// reserialise it per block per carrier, making this O(blocks x item).
		// Pinned by TestStripRawResponsesEncryptedContent_AllocationScaling.
		if contentResult := gjson.Get(rest, "content"); contentResult.IsArray() {
			var rebuiltBlocks [][]byte
			contentChanged := false
			for _, block := range contentResult.Array() {
				if dropsWholeContentBlock(block.Get("type").Str) {
					contentChanged = true
					continue
				}
				blockRaw := []byte(block.Raw)
				for _, field := range contentBlockReasoningCarriers {
					if !gjson.GetBytes(blockRaw, field).Exists() {
						continue
					}
					updated, err := sjson.DeleteBytes(blockRaw, field)
					if err != nil {
						continue
					}
					blockRaw, contentChanged = updated, true
				}
				rebuiltBlocks = append(rebuiltBlocks, blockRaw)
			}
			if contentChanged && len(rebuiltBlocks) == 0 {
				// Every block was dropped. Remove content so the empty-item check below drops
				// the item: providers reject an empty content array outright.
				if updated, err := sjson.Delete(rest, "content"); err == nil {
					rest, itemChanged = updated, true
				}
			} else if contentChanged {
				if updated, err := sjson.SetRawBytes([]byte(rest), "content", joinRawJSONArray(rebuiltBlocks, len(rest))); err == nil {
					rest, itemChanged = string(updated), true
				}
			}
		}

		if !itemChanged {
			items = append(items, item.Raw)
			continue
		}
		changed = true
		if dropItemIDs {
			if withoutID, err := sjson.Delete(rest, "id"); err == nil {
				rest = withoutID
			}
		}
		if len(gjson.Get(rest, "summary").Array()) == 0 && !gjson.Get(rest, "content").Exists() {
			continue
		}
		items = append(items, rest)
	}
	if !changed {
		return false
	}

	for i, item := range items {
		itemType := gjson.Get(item, "type").Str
		if itemType == "" && gjson.Get(item, "role").Exists() {
			itemType = string(schemas.ResponsesMessageTypeMessage)
		}
		if !clearIDs || !detachableItemTypes[itemType] || !gjson.Get(item, "id").Exists() {
			continue
		}
		// A bare reasoning reference resolves server-side, see isReasoningReference.
		if itemType == string(schemas.ResponsesMessageTypeReasoning) && len(gjson.Get(item, "summary").Array()) == 0 &&
			!gjson.Get(item, "content").Exists() && !gjson.Get(item, "encrypted_content").Exists() {
			continue
		}
		if withoutID, err := sjson.Delete(item, "id"); err == nil {
			items[i] = withoutID
		}
	}

	updated, err := sjson.SetRawBytes(body, "input", []byte("["+strings.Join(items, ",")+"]"))
	if err != nil {
		return false
	}
	*rawBody = updated
	return true
}
