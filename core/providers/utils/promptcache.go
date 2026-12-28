package utils

import (
	"cmp"
	"slices"
	"strings"

	"github.com/maximhq/bifrost/core/schemas"
)

// MaxInjectedCacheBreakpoints caps how many markers injection may create.
//
// Anthropic rejects a request carrying more than four blocks with cache_control
// outright ("A maximum of 4 blocks with cache_control may be provided. Found 5."),
// and every downstream dialect derives from that ceiling. The per-provider clamps
// (clampAnthropicCacheBreakpoints, clampBedrockCachePoints) are the backstop, but
// injection must not rely on them: a clamp silently discards the earliest marker,
// so overshooting here would quietly throw away work rather than fail loudly.
const MaxInjectedCacheBreakpoints = 4

// MaxInjectedCacheBreakpointsFor is the injection budget for one provider and model.
//
// Gemini served through OpenRouter takes one marker. OpenRouter bills a second
// cache_control breakpoint on a Gemini prompt as if the prompt were sent again:
// prompt_tokens doubles and the cost rises six- to elevenfold, cache hits included
// (#9416). Gemini's explicit cache holds a single prefix, so the extra markers buy
// nothing in return. Every other provider and model keeps MaxInjectedCacheBreakpoints.
func MaxInjectedCacheBreakpointsFor(provider schemas.ModelProvider, model string) int {
	if provider == schemas.OpenRouter && schemas.IsGeminiModel(strings.ToLower(model)) {
		return 1
	}
	return MaxInjectedCacheBreakpoints
}

// PromptCacheInjectionEnabled reports whether breakpoint injection should run for
// this provider and model.
//
// Two gates, and both must pass. The operator has to have opted in (Bifrost never
// invents a breakpoint by default — the four-marker budget is scarce and spending one
// is a cost decision that belongs to them), and the model has to be able to act on a
// per-block marker at all. The capability gate is what makes this safe to call
// unconditionally for all providers: implicit-caching endpoints answer false and are
// never sent a marker they would reject or ignore.
func PromptCacheInjectionEnabled(cfg *schemas.PromptCacheConfig, provider schemas.ModelProvider, model string) bool {
	if cfg == nil || (!cfg.AutoInject && len(cfg.InjectionPoints) == 0) {
		return false
	}
	caps := schemas.ResolveModelCaps(provider, model)
	return caps.SupportsPromptCaching(schemas.ModelSupportsPromptCaching(provider, model))
}

// ResolvePromptCacheConfig applies a per-request override of auto_inject on top of the
// provider config, mirroring how the raw-capture flags resolve.
//
// The override cannot manufacture opt-in. A provider with no prompt_cache config at all
// is one whose operator has expressed no opinion, and a request header must not spend a
// cache checkpoint — or change the billing profile — on their behalf. Once the operator
// has configured prompt_cache, the header flips auto_inject in either direction: on for
// a single request without a config change, or off for a request that should not be
// touched.
//
// Only auto_inject is overridable. Injection points stay a config-level decision, since
// a caller that wants specific placement can simply send the markers itself. The model
// capability gate applies either way, so a header cannot force a marker onto a model
// that has no use for one.
//
// The returned config is a copy whenever the override changes anything: the provider
// config is shared across every request to that provider and must never be written
// through.
func ResolvePromptCacheConfig(ctx *schemas.BifrostContext, cfg *schemas.PromptCacheConfig) *schemas.PromptCacheConfig {
	if ctx == nil || cfg == nil {
		return cfg
	}
	override, ok := ctx.Value(schemas.BifrostContextKeyPromptCacheAutoInject).(bool)
	if !ok || cfg.AutoInject == override {
		return cfg
	}
	cp := *cfg
	cp.AutoInject = override
	return &cp
}

// InjectResponsesCacheBreakpoints returns input with cache_control markers added
// where the config asks for them, or input unchanged when it does not apply.
//
// The returned slice is safe to hand to a provider: messages that are marked are
// deep-copied first. The caller's slice, its ResponsesMessageContent pointers and the
// block arrays beneath them are never written to. That matters because
// bifrostReq.Input is shared with the plugin pipeline and the fallback chain — the
// in-place mutation in the closed PR #6181 is what leaked provider-specific cache
// settings into reused requests.
//
// A caller that supplied any marker of its own is left completely alone. Injection is
// a default for clients that say nothing, never an override of a client that spoke.
func InjectResponsesCacheBreakpoints(cfg *schemas.PromptCacheConfig, input []schemas.ResponsesMessage) []schemas.ResponsesMessage {
	return InjectResponsesCacheBreakpointsSkipping(cfg, input, -1)
}

// InjectResponsesCacheBreakpointsSkipping is InjectResponsesCacheBreakpoints with the item at
// skip treated as absent: positions, roles and the auto strategy resolve against the remaining
// items, and the skipped item is sent unmarked. It is how a message the gateway added (MCP
// server instructions) is kept out of the caller's transcript. A negative skip skips nothing.
func InjectResponsesCacheBreakpointsSkipping(cfg *schemas.PromptCacheConfig, input []schemas.ResponsesMessage, skip int) []schemas.ResponsesMessage {
	return InjectResponsesCacheBreakpointsLimited(cfg, input, skip, MaxInjectedCacheBreakpoints)
}

// InjectResponsesCacheBreakpointsLimited is InjectResponsesCacheBreakpointsSkipping with at most
// limit markers, keeping the ones earliest in the input (see earliestTargets). Callers pass
// MaxInjectedCacheBreakpointsFor the attempt's provider and model. A limit below one applies no
// limit beyond MaxInjectedCacheBreakpoints.
func InjectResponsesCacheBreakpointsLimited(cfg *schemas.PromptCacheConfig, input []schemas.ResponsesMessage, skip, limit int) []schemas.ResponsesMessage {
	if cfg == nil || len(input) == 0 || responsesHasCacheMarker(input) {
		return input
	}

	var targets []injectionTarget
	if skip < 0 || skip >= len(input) {
		targets = responsesInjectionTargets(cfg, input)
	} else {
		targets = shiftTargetsPast(responsesInjectionTargets(cfg, withoutIndex(input, skip)), skip)
	}
	targets = earliestTargets(targets, limit)
	if len(targets) == 0 {
		return input
	}

	marker := &schemas.CacheControl{Type: schemas.CacheControlTypeEphemeral, TTL: cfg.TTL}
	out := make([]schemas.ResponsesMessage, len(input))
	copy(out, input)
	copied := make(map[int]bool, len(targets))
	for _, t := range targets {
		if !copied[t.msg] {
			out[t.msg] = schemas.DeepCopyResponsesMessage(input[t.msg])
			copied[t.msg] = true
		}
		msg := &out[t.msg]
		if t.toolOutput {
			msg.CacheControl = marker
			continue
		}
		if t.promoteStr {
			// A bare string has nowhere to hang a marker, so it becomes a single
			// text block. Deterministic: the same message always renders the same
			// way, so the cached prefix stays byte-identical across turns.
			text := *msg.Content.ContentStr
			msg.Content.ContentStr = nil
			msg.Content.ContentBlocks = []schemas.ResponsesMessageContentBlock{{
				Type: schemas.ResponsesInputMessageContentBlockTypeText,
				Text: &text,
			}}
			msg.Content.ContentBlocks[0].CacheControl = marker
			continue
		}
		msg.Content.ContentBlocks[t.block].CacheControl = marker
	}
	return out
}

// InjectChatCacheBreakpoints is the Chat Completions parallel of
// InjectResponsesCacheBreakpoints. Same rules, same copy-on-write guarantee.
func InjectChatCacheBreakpoints(cfg *schemas.PromptCacheConfig, input []schemas.ChatMessage) []schemas.ChatMessage {
	return InjectChatCacheBreakpointsSkipping(cfg, input, -1)
}

// InjectChatCacheBreakpointsSkipping is the Chat Completions parallel of
// InjectResponsesCacheBreakpointsSkipping.
func InjectChatCacheBreakpointsSkipping(cfg *schemas.PromptCacheConfig, input []schemas.ChatMessage, skip int) []schemas.ChatMessage {
	return InjectChatCacheBreakpointsLimited(cfg, input, skip, MaxInjectedCacheBreakpoints)
}

// InjectChatCacheBreakpointsLimited is the Chat Completions parallel of
// InjectResponsesCacheBreakpointsLimited.
func InjectChatCacheBreakpointsLimited(cfg *schemas.PromptCacheConfig, input []schemas.ChatMessage, skip, limit int) []schemas.ChatMessage {
	if cfg == nil || len(input) == 0 || chatHasCacheMarker(input) {
		return input
	}

	var targets []injectionTarget
	if skip < 0 || skip >= len(input) {
		targets = chatInjectionTargets(cfg, input)
	} else {
		targets = shiftTargetsPast(chatInjectionTargets(cfg, withoutIndex(input, skip)), skip)
	}
	targets = earliestTargets(targets, limit)
	if len(targets) == 0 {
		return input
	}

	marker := &schemas.CacheControl{Type: schemas.CacheControlTypeEphemeral, TTL: cfg.TTL}
	out := make([]schemas.ChatMessage, len(input))
	copy(out, input)
	copied := make(map[int]bool, len(targets))
	for _, t := range targets {
		if !copied[t.msg] {
			out[t.msg] = schemas.DeepCopyChatMessage(input[t.msg])
			copied[t.msg] = true
		}
		msg := &out[t.msg]
		if t.promoteStr {
			text := *msg.Content.ContentStr
			msg.Content.ContentStr = nil
			msg.Content.ContentBlocks = []schemas.ChatContentBlock{{
				Type: schemas.ChatContentBlockTypeText,
				Text: &text,
			}}
			msg.Content.ContentBlocks[0].CacheControl = marker
			continue
		}
		msg.Content.ContentBlocks[t.block].CacheControl = marker
	}
	return out
}

// promptCacheBreakpointModeExplicit is the only mode an OpenAI prompt_cache_breakpoint accepts.
const promptCacheBreakpointModeExplicit = "explicit"

func isExplicitBreakpoint(bp *schemas.PromptCacheBreakpoint) bool {
	return bp != nil && bp.Mode != nil && *bp.Mode == promptCacheBreakpointModeExplicit
}

// breakpointRef addresses one translated marker. toolOutput marks the function_call_output
// item itself, block is then unused.
type breakpointRef struct {
	msg, block int
	toolOutput bool
}

// ResponsesBreakpointsAsCacheControl returns input with each OpenAI prompt_cache_breakpoint
// rewritten as an ephemeral cache_control, for converters that only read cache_control (the
// Anthropic family and Bedrock Converse). It is the inverse of the openai provider's
// applyResponsesCacheBreakpoints and follows the same rules:
//
//   - A block that already carries cache_control keeps it, TTL included.
//   - Only mode "explicit" converts. The breakpoint ttl ("30m"/"12h") has no cache_control
//     equivalent, and mapping 12h onto "1h" would double the write price unasked, so a
//     translated marker takes the default lifetime.
//   - A breakpoint inside a function_call_output marks the item, which converters render as
//     tool_result.cache_control. Anthropic rejects cache_control inside tool_result.content.
//   - Translated markers spend only the ceiling the caller's own cache_control markers leave,
//     keeping the latest, so a provider clamp never drops a caller marker to make room.
//
// Input without a breakpoint is returned unchanged. Marked messages are deep-copied, since
// input is shared with plugins and the fallback chain.
func ResponsesBreakpointsAsCacheControl(input []schemas.ResponsesMessage, params *schemas.ResponsesParameters, ceiling int) []schemas.ResponsesMessage {
	var refs []breakpointRef
	existing := 0
	for i := range input {
		msg := &input[i]
		if msg.CacheControl != nil {
			existing++
		}
		if msg.Content != nil {
			for j := range msg.Content.ContentBlocks {
				b := &msg.Content.ContentBlocks[j]
				if b.CacheControl != nil {
					existing++
				} else if isExplicitBreakpoint(b.PromptCacheBreakpoint) && isCacheableResponsesBlock(b.Type) {
					refs = append(refs, breakpointRef{msg: i, block: j})
				}
			}
		}
		if !isResponsesToolOutput(msg) {
			continue
		}
		marked := false
		for _, b := range msg.ResponsesToolMessage.Output.ResponsesFunctionToolCallOutputBlocks {
			if b.CacheControl != nil {
				existing++
			} else if isExplicitBreakpoint(b.PromptCacheBreakpoint) {
				marked = true
			}
		}
		if marked && msg.CacheControl == nil {
			refs = append(refs, breakpointRef{msg: i, toolOutput: true})
		}
	}
	if len(refs) == 0 {
		return input
	}
	if params != nil {
		for i := range params.Tools {
			if params.Tools[i].CacheControl != nil {
				existing++
			}
		}
		if params.ExtraParams["cache_control"] != nil {
			existing++
		}
	}
	budget := ceiling - existing
	if budget <= 0 {
		return input
	}
	if len(refs) > budget {
		refs = refs[len(refs)-budget:]
	}

	out := slices.Clone(input)
	copied := make(map[int]bool, len(refs))
	for _, ref := range refs {
		msg := &out[ref.msg]
		if ref.toolOutput {
			msg.CacheControl = &schemas.CacheControl{Type: schemas.CacheControlTypeEphemeral}
			continue
		}
		// Clone only the content written below; every other field keeps the caller's value.
		if !copied[ref.msg] {
			content := *msg.Content
			content.ContentBlocks = slices.Clone(content.ContentBlocks)
			msg.Content = &content
			copied[ref.msg] = true
		}
		msg.Content.ContentBlocks[ref.block].CacheControl = &schemas.CacheControl{Type: schemas.CacheControlTypeEphemeral}
	}
	return out
}

// ChatBreakpointsAsCacheControl is the Chat Completions parallel of
// ResponsesBreakpointsAsCacheControl. A tool message needs no special case: the converters
// already hoist a block marker onto the tool_result.
func ChatBreakpointsAsCacheControl(input []schemas.ChatMessage, params *schemas.ChatParameters, ceiling int) []schemas.ChatMessage {
	var refs []breakpointRef
	existing := 0
	for i := range input {
		msg := &input[i]
		if msg.Content != nil {
			for j := range msg.Content.ContentBlocks {
				b := &msg.Content.ContentBlocks[j]
				if b.CacheControl != nil {
					existing++
				} else if isExplicitBreakpoint(b.PromptCacheBreakpoint) && isCacheableChatBlock(b.Type) {
					refs = append(refs, breakpointRef{msg: i, block: j})
				}
			}
		}
		if msg.ChatAssistantMessage != nil {
			for _, tc := range msg.ChatAssistantMessage.ToolCalls {
				if tc.CacheControl != nil {
					existing++
				}
			}
		}
	}
	if len(refs) == 0 {
		return input
	}
	if params != nil {
		for i := range params.Tools {
			if params.Tools[i].CacheControl != nil {
				existing++
			}
		}
		if params.CacheControl != nil || params.ExtraParams["cache_control"] != nil {
			existing++
		}
	}
	budget := ceiling - existing
	if budget <= 0 {
		return input
	}
	if len(refs) > budget {
		refs = refs[len(refs)-budget:]
	}

	out := slices.Clone(input)
	copied := make(map[int]bool, len(refs))
	for _, ref := range refs {
		msg := &out[ref.msg]
		if !copied[ref.msg] {
			content := *msg.Content
			content.ContentBlocks = slices.Clone(content.ContentBlocks)
			msg.Content = &content
			copied[ref.msg] = true
		}
		msg.Content.ContentBlocks[ref.block].CacheControl = &schemas.CacheControl{Type: schemas.CacheControlTypeEphemeral}
	}
	return out
}

// ChatCachePointsSupported reports whether this attempt accepts cachePoint markers.
// cachePoint is a Converse-only element, so the provider gate comes first: the name
// fallback matches a Claude model whatever serves it.
func ChatCachePointsSupported(provider schemas.ModelProvider, model string) bool {
	if provider != schemas.Bedrock {
		return false
	}
	return schemas.ResolveModelCaps(provider, model).SupportsCachePoint(schemas.BedrockModelSupportsCachePoints(model))
}

// StripChatCachePoints returns input without Bedrock cachePoint markers, copying only the messages that carry one.
func StripChatCachePoints(input []schemas.ChatMessage) ([]schemas.ChatMessage, bool) {
	var out []schemas.ChatMessage
	for i := range input {
		content := input[i].Content
		if content == nil || !slices.ContainsFunc(content.ContentBlocks, hasChatCachePoint) {
			continue
		}
		if out == nil {
			out = slices.Clone(input)
		}
		blocks := make([]schemas.ChatContentBlock, 0, len(content.ContentBlocks))
		for _, block := range content.ContentBlocks {
			if block.CachePoint != nil {
				// A standalone marker has nothing else to send.
				if block.Type == "" {
					continue
				}
				block.CachePoint = nil
			}
			blocks = append(blocks, block)
		}
		contentCopy := *content
		contentCopy.ContentBlocks = blocks
		out[i].Content = &contentCopy
	}
	if out == nil {
		return input, false
	}
	return out, true
}

func hasChatCachePoint(block schemas.ChatContentBlock) bool {
	return block.CachePoint != nil
}

// withoutIndex returns a copy of input without the element at skip (0 <= skip < len(input)).
func withoutIndex[T any](input []T, skip int) []T {
	view := make([]T, 0, len(input)-1)
	view = append(view, input[:skip]...)
	return append(view, input[skip+1:]...)
}

// shiftTargetsPast maps targets resolved on a view without the element at skip back onto the
// full input.
func shiftTargetsPast(targets []injectionTarget, skip int) []injectionTarget {
	for i := range targets {
		if targets[i].msg >= skip {
			targets[i].msg++
		}
	}
	return targets
}

// earliestTargets keeps the limit targets closest to the start of the input. The earliest
// marker bounds the longest prefix an agent loop replays verbatim each turn, so it is the one
// worth keeping when the budget is smaller than the configured points: a marker on the latest
// turn would move every turn and bill a cache write each time. A limit below one keeps every
// target, which the point and auto strategies already cap at MaxInjectedCacheBreakpoints.
func earliestTargets(targets []injectionTarget, limit int) []injectionTarget {
	if limit < 1 || len(targets) <= limit {
		return targets
	}
	sorted := slices.Clone(targets)
	slices.SortStableFunc(sorted, func(a, b injectionTarget) int {
		if a.msg != b.msg {
			return cmp.Compare(a.msg, b.msg)
		}
		return cmp.Compare(a.block, b.block)
	})
	return sorted[:limit]
}

// injectionTarget names one place to write a marker. promoteStr means the message
// carries a bare ContentStr that must become a block first, in which case block is
// meaningless.
type injectionTarget struct {
	msg        int
	block      int
	promoteStr bool
	toolOutput bool // mark the function_call_output item itself (message-level marker)
}

// isResponsesToolOutput reports whether a message is a function_call_output item
// with a body. Such an item has no role and no Content of its own; its marker lives
// on the message, which every converter reads (Anthropic as tool_result.cache_control,
// OpenAI gpt-5.6+ as a prompt_cache_breakpoint on the output's last part).
func isResponsesToolOutput(msg *schemas.ResponsesMessage) bool {
	return msg.Type != nil && *msg.Type == schemas.ResponsesMessageTypeFunctionCallOutput &&
		msg.ResponsesToolMessage != nil && msg.ResponsesToolMessage.Output != nil
}

// responsesRoleAt is the role an injection point sees for a Responses item. A
// function_call_output carries none on the wire, but it is the client-supplied turn
// that follows a tool call - Anthropic places the same content inside a user message -
// so a point on role "user" reaches it, as does any index that lands on it.
func responsesRoleAt(msg *schemas.ResponsesMessage) string {
	if isResponsesToolOutput(msg) {
		return string(schemas.ResponsesInputMessageRoleUser)
	}
	if msg.Role == nil {
		return ""
	}
	return string(*msg.Role)
}

// responsesHasCacheMarker reports whether the caller already expressed caching
// intent anywhere — either dialect counts, since a request that already carries
// prompt_cache_breakpoint is just as much an explicit statement as cache_control.
func responsesHasCacheMarker(input []schemas.ResponsesMessage) bool {
	for i := range input {
		if input[i].CacheControl != nil {
			return true
		}
		if input[i].Content == nil {
			continue
		}
		for j := range input[i].Content.ContentBlocks {
			b := &input[i].Content.ContentBlocks[j]
			if b.CacheControl != nil || b.PromptCacheBreakpoint != nil {
				return true
			}
		}
	}
	return false
}

func chatHasCacheMarker(input []schemas.ChatMessage) bool {
	for i := range input {
		if input[i].Content == nil {
			continue
		}
		for j := range input[i].Content.ContentBlocks {
			b := &input[i].Content.ContentBlocks[j]
			if b.CacheControl != nil || b.PromptCacheBreakpoint != nil {
				return true
			}
		}
	}
	return false
}

// responsesInjectionTargets resolves the configured strategy into concrete positions.
// InjectionPoints replaces AutoInject rather than adding to it, so an operator who
// configures explicit points gets exactly those and no surprise extra marker.
func responsesInjectionTargets(cfg *schemas.PromptCacheConfig, input []schemas.ResponsesMessage) []injectionTarget {
	if len(cfg.InjectionPoints) > 0 {
		return responsesPointTargets(cfg.InjectionPoints, input)
	}
	if !cfg.AutoInject {
		return nil
	}
	// Default strategy: the FIRST cacheable block. That is the prefix an agent loop
	// replays verbatim every turn, so the cached region stays stable and turn 2
	// onward is a read. Marking the last block instead would move the boundary every
	// turn and bill a write each time — the exact failure #6180 reported.
	for i := range input {
		if input[i].Content == nil {
			continue
		}
		if s := input[i].Content.ContentStr; s != nil && *s != "" {
			return []injectionTarget{{msg: i, promoteStr: true}}
		}
		for j := range input[i].Content.ContentBlocks {
			if isCacheableResponsesBlock(input[i].Content.ContentBlocks[j].Type) {
				return []injectionTarget{{msg: i, block: j}}
			}
		}
	}
	return nil
}

func chatInjectionTargets(cfg *schemas.PromptCacheConfig, input []schemas.ChatMessage) []injectionTarget {
	if len(cfg.InjectionPoints) > 0 {
		return chatPointTargets(cfg.InjectionPoints, input)
	}
	if !cfg.AutoInject {
		return nil
	}
	for i := range input {
		if input[i].Content == nil {
			continue
		}
		if s := input[i].Content.ContentStr; s != nil && *s != "" {
			return []injectionTarget{{msg: i, promoteStr: true}}
		}
		for j := range input[i].Content.ContentBlocks {
			if isCacheableChatBlock(input[i].Content.ContentBlocks[j].Type) {
				return []injectionTarget{{msg: i, block: j}}
			}
		}
	}
	return nil
}

// responsesPointTargets applies LiteLLM's injection-point semantics: match messages
// by role and/or index, and mark the LAST content block of each match. Last rather
// than first here because a point names a message the operator wants cached through
// to its end, unlike the default strategy which names a prefix boundary.
func responsesPointTargets(points []schemas.CacheControlInjectionPoint, input []schemas.ResponsesMessage) []injectionTarget {
	var out []injectionTarget
	seen := make(map[int]bool)
	for _, p := range points {
		for _, idx := range matchMessageIndices(p, len(input), func(i int) string {
			return responsesRoleAt(&input[i])
		}) {
			if seen[idx] || len(out) >= MaxInjectedCacheBreakpoints {
				continue
			}
			msg := input[idx]
			if isResponsesToolOutput(&msg) {
				out = append(out, injectionTarget{msg: idx, toolOutput: true})
				seen[idx] = true
				continue
			}
			if msg.Content == nil {
				continue
			}
			if s := msg.Content.ContentStr; s != nil && *s != "" {
				out = append(out, injectionTarget{msg: idx, promoteStr: true})
				seen[idx] = true
				continue
			}
			if b := lastCacheableResponsesBlock(msg.Content.ContentBlocks); b >= 0 {
				out = append(out, injectionTarget{msg: idx, block: b})
				seen[idx] = true
			}
		}
	}
	return out
}

func chatPointTargets(points []schemas.CacheControlInjectionPoint, input []schemas.ChatMessage) []injectionTarget {
	var out []injectionTarget
	seen := make(map[int]bool)
	for _, p := range points {
		for _, idx := range matchMessageIndices(p, len(input), func(i int) string {
			// A tool message is the same client-supplied turn as a Responses
			// function_call_output, so role "user" reaches it here too.
			if input[i].Role == schemas.ChatMessageRoleTool {
				return string(schemas.ChatMessageRoleUser)
			}
			return string(input[i].Role)
		}) {
			if seen[idx] || len(out) >= MaxInjectedCacheBreakpoints {
				continue
			}
			msg := input[idx]
			if msg.Content == nil {
				continue
			}
			if s := msg.Content.ContentStr; s != nil && *s != "" {
				out = append(out, injectionTarget{msg: idx, promoteStr: true})
				seen[idx] = true
				continue
			}
			if b := lastCacheableChatBlock(msg.Content.ContentBlocks); b >= 0 {
				out = append(out, injectionTarget{msg: idx, block: b})
				seen[idx] = true
			}
		}
	}
	return out
}

// matchMessageIndices resolves one injection point to message positions. A point
// with neither Role nor Index matches nothing: it is almost certainly a
// misconfiguration, and marking every message would burn the whole budget.
//
// Out-of-range indices match nothing rather than clamping. A conversation shorter
// than the configured index is ordinary — early turns of a session that will grow —
// so clamping would silently mark a different message than the operator named.
func matchMessageIndices(p schemas.CacheControlInjectionPoint, n int, roleAt func(int) string) []int {
	if p.Location != "" && p.Location != schemas.CacheControlInjectionLocationMessage {
		return nil
	}
	if p.Index != nil {
		idx := *p.Index
		if idx < 0 {
			idx += n
		}
		if idx < 0 || idx >= n {
			return nil
		}
		if p.Role != nil && roleAt(idx) != *p.Role {
			return nil
		}
		return []int{idx}
	}
	if p.Role == nil {
		return nil
	}
	var out []int
	for i := 0; i < n; i++ {
		if roleAt(i) == *p.Role {
			out = append(out, i)
		}
	}
	return out
}

// isCacheableResponsesBlock reports whether a marker on this block type means
// anything upstream. Text, image and file blocks carry prompt content and count
// toward the cached prefix; reasoning, refusal and tool-call plumbing do not.
func isCacheableResponsesBlock(t schemas.ResponsesMessageContentBlockType) bool {
	switch t {
	case schemas.ResponsesInputMessageContentBlockTypeText,
		schemas.ResponsesInputMessageContentBlockTypeImage,
		schemas.ResponsesInputMessageContentBlockTypeFile,
		schemas.ResponsesOutputMessageContentTypeText:
		return true
	default:
		return false
	}
}

func isCacheableChatBlock(t schemas.ChatContentBlockType) bool {
	switch t {
	case schemas.ChatContentBlockTypeText, schemas.ChatContentBlockTypeImage:
		return true
	default:
		return false
	}
}

func lastCacheableResponsesBlock(blocks []schemas.ResponsesMessageContentBlock) int {
	for i := len(blocks) - 1; i >= 0; i-- {
		if isCacheableResponsesBlock(blocks[i].Type) {
			return i
		}
	}
	return -1
}

func lastCacheableChatBlock(blocks []schemas.ChatContentBlock) int {
	for i := len(blocks) - 1; i >= 0; i-- {
		if isCacheableChatBlock(blocks[i].Type) {
			return i
		}
	}
	return -1
}
