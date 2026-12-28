package utils

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/cespare/xxhash/v2"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/tidwall/gjson"
)

// namespaceToolSeparator joins a namespace and a nested function name into one flat
// tool name. Double underscore matches the flat "mcp__server__tool" convention Codex
// used before the namespace type existed, and the separator Bedrock's own tool-name
// aliaser already splits on.
const namespaceToolSeparator = "__"

// ResponsesNamespaceToolsSupported reports whether the OpenAI Responses `namespace`
// tool type can be sent to baseProvider as is. It is the answer for providers that do
// not implement schemas.ResponsesNamespaceToolProvider; baseProvider must already be
// resolved through schemas.ResolveBaseProvider so a custom provider wrapping OpenAI is
// answered like OpenAI.
//
// Wires that structurally lack a namespace container answer false regardless of the
// datasheet (wireCannotCarryNamespaceTools). Elsewhere a datasheet row
// (supports_namespace_tools) for the canonical model wins, and with no row
// DefaultNamespaceToolSupport applies.
func ResponsesNamespaceToolsSupported(ctx *schemas.BifrostContext, baseProvider schemas.ModelProvider, model string) bool {
	if wireCannotCarryNamespaceTools(ctx, baseProvider, model) {
		return false
	}
	caps := schemas.ResolveModelCaps(baseProvider, schemas.ResolveCanonicalModel(ctx, model))
	return caps.SupportsNamespaceTools(DefaultNamespaceToolSupport(ctx, baseProvider, model))
}

// wireCannotCarryNamespaceTools reports the wires Bifrost itself converts to that have
// no namespace container at all: the Anthropic Messages API (Anthropic, and Claude on
// Azure or Bedrock Mantle) and the Gemini API (Gemini, Vertex). A datasheet row cannot
// enable namespace tools there; flattening is the only option. Third-party
// OpenAI-shaped wires are not listed, since a row is exactly how one of them declares
// that it has started accepting the container. Bedrock answers for itself through
// schemas.ResponsesNamespaceToolProvider, from its resolved surface.
func wireCannotCarryNamespaceTools(ctx *schemas.BifrostContext, baseProvider schemas.ModelProvider, model string) bool {
	switch baseProvider {
	case schemas.Anthropic, schemas.Gemini, schemas.Vertex:
		return true
	case schemas.Azure, schemas.BedrockMantle:
		return schemas.IsAnthropicModelFamily(ctx, model)
	default:
		return false
	}
}

// toolArgsNeverEncrypted reports wires Bifrost translates from a format that cannot encrypt
// tool arguments. OpenAI's own models are excluded, since Vertex and Bedrock host them too.
func toolArgsNeverEncrypted(ctx *schemas.BifrostContext, baseProvider schemas.ModelProvider, model string) bool {
	switch baseProvider {
	case schemas.Anthropic, schemas.Gemini:
		return true
	case schemas.Vertex, schemas.Bedrock:
		return !schemas.IsOpenAIModelFamily(ctx, model)
	case schemas.Azure, schemas.BedrockMantle:
		return schemas.IsAnthropicModelFamily(ctx, model)
	default:
		return false
	}
}

// DefaultNamespaceToolSupport is the per-provider answer used when the datasheet has
// no row for the model. Only OpenAI's own wire accepts the type. Azure and Bedrock
// Mantle expose that wire for OpenAI-family models, but route Claude to the Anthropic
// Messages surface, which does not. Everything else, including every OpenAI-compatible
// third party, gets false: flattened function tools are valid on every wire, while a
// namespace object on a wire that does not know it is exactly the failure this file
// exists to prevent (#7048).
func DefaultNamespaceToolSupport(ctx *schemas.BifrostContext, baseProvider schemas.ModelProvider, model string) bool {
	switch baseProvider {
	case schemas.OpenAI:
		return true
	case schemas.Azure, schemas.BedrockMantle:
		return !schemas.IsAnthropicModelFamily(ctx, model)
	default:
		return false
	}
}

// DefaultToolNamespace is the namespace OpenAI-family models address top-level tools
// under. Codex >= 0.147 declares it explicitly on every request
// (openai/codex#37022, "Canonicalize default tools under the functions namespace")
// and normalizes a missing, empty or explicit "functions" namespace to the same tool
// identity. Bedrock Mantle reserves the name and rejects an explicit declaration:
// "Invalid Value: 'tools.namespace'. User-defined namespace 'functions' collides
// with an existing tool namespace."
const DefaultToolNamespace = "functions"

// namespaceDescriptionSeparator joins a namespace's description onto each hoisted
// member's description, so the context the namespace carried is not lost.
const namespaceDescriptionSeparator = "\n\n"

// UnwrapDefaultNamespaceTools hoists the members of a namespace named "functions"
// to the top level, verbatim and unprefixed. It runs for EVERY provider, before the
// wire support check: on wires that accept namespaces it is a semantic no-op, on
// Bedrock Mantle it avoids the reserved-name 400, and on wires that flatten it
// keeps Codex's default tools from acquiring a "functions__" prefix. No reverse map
// is needed because the caller already treats the bare name and the explicit
// namespace as the same tool.
//
// Copy-on-write like the other helpers here; the same pointer comes back when no
// such namespace is present. A hoisted name that duplicates a top-level tool is a
// 400, since the upstream would reject it as well, less clearly.
func UnwrapDefaultNamespaceTools(req *schemas.BifrostResponsesRequest) (*schemas.BifrostResponsesRequest, *schemas.BifrostError) {
	if req == nil || req.Params == nil {
		return req, nil
	}
	found := false
	for _, tool := range req.Params.Tools {
		if isDefaultNamespaceTool(tool) {
			found = true
			break
		}
	}
	if !found {
		return req, nil
	}

	unwrapped := make([]schemas.ResponsesTool, 0, len(req.Params.Tools))
	for _, tool := range req.Params.Tools {
		if !isDefaultNamespaceTool(tool) {
			unwrapped = append(unwrapped, tool)
			continue
		}
		if tool.ResponsesToolNamespace != nil {
			// Members are hoisted verbatim except for the description: the namespace's
			// own description is context the member would otherwise lose, so it is
			// prepended the same way FlattenResponsesNamespaceTools does it.
			for _, nested := range tool.ResponsesToolNamespace.Tools {
				hoisted := nested
				hoisted.Description = joinNamespaceDescription(tool.Description, nested.Description)
				hoisted.DeferLoading = inheritDeferLoading(tool.DeferLoading, nested.DeferLoading)
				unwrapped = append(unwrapped, hoisted)
			}
		}
	}
	if bifrostErr := checkUniqueToolNames(unwrapped, nil); bifrostErr != nil {
		return nil, bifrostErr
	}

	cp := *req
	params := *req.Params
	params.Tools = unwrapped
	cp.Params = &params
	return &cp, nil
}

func isDefaultNamespaceTool(tool schemas.ResponsesTool) bool {
	return tool.Type == schemas.ResponsesToolTypeNamespace && tool.Name != nil && *tool.Name == DefaultToolNamespace
}

// FlattenResponsesNamespaceTools rewrites a Responses request for a wire that does not
// understand namespace tools. Every nested function tool is hoisted to the top level
// under the name "<namespace>__<function>", so two namespaces that both define "js"
// no longer collide. The alias map rides on the prepared copy
// (NamespaceToolAliases) so the response path can hand the caller back the OpenAI shape.
//
// The result is a SHALLOW COPY whenever anything changes, never the shared request:
// req survives across retries and fallbacks, and a later attempt against OpenAI must
// still see the caller's namespaces. When nothing needs flattening the same pointer is
// returned, and it carries no alias map.
//
// Input history is rewritten to match: a function_call item carrying `namespace` is
// re-aliased so a multi-turn conversation keeps referring to the tool definitions the
// provider will see. tool_choice names are resolved the same way. A name that is still
// duplicated after flattening, or a tool_choice that matches functions in more than one
// namespace, is a 400 here rather than an opaque upstream rejection.
func FlattenResponsesNamespaceTools(ctx *schemas.BifrostContext, req *schemas.BifrostResponsesRequest) (*schemas.BifrostResponsesRequest, *schemas.BifrostError) {
	if req == nil || req.Params == nil || !hasNamespaceTool(req.Params.Tools) {
		return req, nil
	}

	baseProvider := schemas.ResolveBaseProvider(ctx, req.Provider)
	limit := ResolveToolNameLimit(ctx, baseProvider, req.Model)
	aliases := make(map[string]schemas.NamespaceToolAlias)
	// byFunction resolves a bare nested name to every alias that carries it, for
	// tool_choice and for history items that name a function without a namespace.
	byFunction := make(map[string][]string)
	flattened := make([]schemas.ResponsesTool, 0, len(req.Params.Tools))
	for _, tool := range req.Params.Tools {
		if tool.Type != schemas.ResponsesToolTypeNamespace {
			flattened = append(flattened, tool)
			continue
		}
		if tool.Name == nil || *tool.Name == "" || tool.ResponsesToolNamespace == nil || len(tool.ResponsesToolNamespace.Tools) == 0 {
			schemas.AppendToContextList(ctx, schemas.BifrostContextKeyDroppedUnsupportedTools, string(schemas.ResponsesToolTypeNamespace))
			continue
		}
		namespace := *tool.Name
		for _, nested := range tool.ResponsesToolNamespace.Tools {
			if nested.Type != schemas.ResponsesToolTypeFunction || nested.Name == nil || *nested.Name == "" {
				schemas.AppendToContextList(ctx, schemas.BifrostContextKeyDroppedUnsupportedTools, namespace+namespaceToolSeparator+string(nested.Type))
				continue
			}
			alias := NamespaceToolAlias(namespace, *nested.Name, limit)
			hoisted := nested
			hoisted.Name = new(alias)
			hoisted.Description = joinNamespaceDescription(tool.Description, nested.Description)
			hoisted.DeferLoading = inheritDeferLoading(tool.DeferLoading, nested.DeferLoading)
			flattened = append(flattened, hoisted)
			aliases[alias] = schemas.NamespaceToolAlias{Namespace: namespace, Name: *nested.Name}
			byFunction[*nested.Name] = append(byFunction[*nested.Name], alias)
		}
	}

	if bifrostErr := checkUniqueToolNames(flattened, aliases); bifrostErr != nil {
		return nil, bifrostErr
	}

	cp := *req
	params := *req.Params
	params.Tools = flattened
	cp.Params = &params

	if len(aliases) > 0 {
		cp.Input = realiasNamespacedFunctionCalls(req.Input, aliases, limit)
		toolChoice, bifrostErr := realiasToolChoice(req.Params.ToolChoice, flattened, byFunction, aliases)
		if bifrostErr != nil {
			return nil, bifrostErr
		}
		params.ToolChoice = toolChoice
		// The response-side map also carries bare-name fallbacks; request-side
		// re-aliasing above keeps using the qualified aliases only.
		cp.NamespaceToolAliases = withBareNameFallbacks(aliases, byFunction, flattened)
		cp.PlaintextToolArgs = toolArgsNeverEncrypted(ctx, baseProvider, req.Model)
	}
	return &cp, nil
}

// inheritDeferLoading is a hoisted member's defer_loading: its own when set, otherwise
// the namespace's, so a namespace deferred as a whole stays deferred once flattened.
func inheritDeferLoading(namespace, member *bool) *bool {
	if member != nil {
		return member
	}
	return namespace
}

// joinNamespaceDescription prepends the namespace's description to a hoisted
// member's, blank-line separated, so the grouping context survives flattening. A
// missing side is simply omitted; both missing leaves the description nil.
func joinNamespaceDescription(namespace, member *string) *string {
	nsDesc := ""
	if namespace != nil {
		nsDesc = *namespace
	}
	switch {
	case nsDesc == "":
		return member
	case member == nil || *member == "":
		return new(nsDesc)
	default:
		return new(nsDesc + namespaceDescriptionSeparator + *member)
	}
}

// withBareNameFallbacks returns the restore map extended with each nested function's
// bare name, when that name lives in exactly one namespace and is not itself a
// top-level tool. A model sometimes calls the short name even though the definition
// was prefixed; mapping it back keeps the caller's dispatch working. Only the map
// stored for the response side gets these entries; request-side lookups keep using
// the qualified aliases.
func withBareNameFallbacks(aliases map[string]schemas.NamespaceToolAlias, byFunction map[string][]string, tools []schemas.ResponsesTool) map[string]schemas.NamespaceToolAlias {
	out := make(map[string]schemas.NamespaceToolAlias, len(aliases)+len(byFunction))
	for alias, target := range aliases {
		out[alias] = target
	}
	for bare, candidates := range byFunction {
		if len(candidates) != 1 {
			continue
		}
		if _, taken := out[bare]; taken {
			continue
		}
		if isTopLevelToolName(bare, tools, aliases) {
			continue
		}
		out[bare] = aliases[candidates[0]]
	}
	return out
}

func isTopLevelToolName(name string, tools []schemas.ResponsesTool, aliases map[string]schemas.NamespaceToolAlias) bool {
	for _, tool := range tools {
		if tool.Name == nil || *tool.Name != name {
			continue
		}
		if _, isAlias := aliases[*tool.Name]; !isAlias {
			return true
		}
	}
	return false
}

// restoreResponsesNamespaceToolCalls rewrites function_call items whose name is a
// flattened alias back to the caller's shape: the bare function name plus the
// namespace field, which is how OpenAI reports a namespaced call. aliases is the map
// the prepared request carried (BifrostResponsesRequest.NamespaceToolAliases). It
// covers the unary response, the stream item events (output_item.added /
// output_item.done) and the terminal stream events that carry the full response.
// No-op when the map is empty, so plain function tools are never touched.
func restoreResponsesNamespaceToolCalls(aliases map[string]schemas.NamespaceToolAlias, plaintextArgs bool, resp *schemas.BifrostResponse) {
	if resp == nil || len(aliases) == 0 {
		return
	}
	if resp.ResponsesResponse != nil {
		restoreNamespacedItems(resp.ResponsesResponse.Output, aliases, plaintextArgs)
	}
	if stream := resp.ResponsesStreamResponse; stream != nil {
		if stream.Item != nil {
			restoreNamespacedItem(stream.Item, aliases, plaintextArgs)
		}
		if stream.Response != nil {
			restoreNamespacedItems(stream.Response.Output, aliases, plaintextArgs)
		}
	}
}

// wrapNamespaceRestorePostHookRunner returns a PostHookRunner that restores the
// caller's tool names on every streaming chunk before delegating, so the post hooks
// and the client both see bare names plus namespaces. Returns the runner unchanged
// when there is nothing to restore.
func wrapNamespaceRestorePostHookRunner(runner schemas.PostHookRunner, aliases map[string]schemas.NamespaceToolAlias, plaintextArgs bool) schemas.PostHookRunner {
	if len(aliases) == 0 || runner == nil {
		return runner
	}
	return func(ctx *schemas.BifrostContext, result *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
		restoreResponsesNamespaceToolCalls(aliases, plaintextArgs, result)
		return runner(ctx, result, bifrostErr)
	}
}

// ToolNameLimit is what one wire accepts as a tool name: a maximum length and the
// character set. Anything outside the set is replaced with "_" before the length
// check.
type ToolNameLimit struct {
	MaxLength int
	unsafe    *regexp.Regexp
}

// Sanitize replaces every run of characters the wire rejects with a single "_".
func (l ToolNameLimit) Sanitize(name string) string {
	return l.unsafe.ReplaceAllString(name, "_")
}

var (
	// [A-Za-z0-9_-] is the charset OpenAI, Anthropic, Bedrock Converse and Fireworks
	// document; Gemini and Vertex also accept "." and ":".
	toolNameUnsafeStrict = regexp.MustCompile(`[^A-Za-z0-9_-]+`)
	toolNameUnsafeGemini = regexp.MustCompile(`[^A-Za-z0-9_.:-]+`)
)

// DefaultToolNameLimit is the documented limit per base provider, used when the
// datasheet row says nothing:
//   - OpenAI: 64, [A-Za-z0-9_-] (openai-openapi FunctionObject.name)
//   - Bedrock and Bedrock Mantle: 64, [A-Za-z0-9_-] (Converse ToolSpecification.name)
//   - Fireworks: 64, [A-Za-z0-9_-] (function-calling guide)
//   - Anthropic: 128, [A-Za-z0-9_-] (Messages API tools[].name)
//   - Gemini and Vertex: 128, [A-Za-z0-9_.:-] (FunctionDeclaration.name)
//   - everything else, including custom providers: the OpenAI-compatible 64. Mistral,
//     Groq, xAI, Cohere, DeepSeek, Cerebras and Ollama document no limit of their own.
func DefaultToolNameLimit(baseProvider schemas.ModelProvider) ToolNameLimit {
	switch baseProvider {
	case schemas.Anthropic:
		return ToolNameLimit{MaxLength: 128, unsafe: toolNameUnsafeStrict}
	case schemas.Gemini, schemas.Vertex:
		return ToolNameLimit{MaxLength: 128, unsafe: toolNameUnsafeGemini}
	default:
		return ToolNameLimit{MaxLength: 64, unsafe: toolNameUnsafeStrict}
	}
}

// ResolveToolNameLimit is DefaultToolNameLimit with the datasheet row's
// tool_name_max_length applied when present. The charset stays the provider's.
func ResolveToolNameLimit(ctx *schemas.BifrostContext, baseProvider schemas.ModelProvider, model string) ToolNameLimit {
	limit := DefaultToolNameLimit(baseProvider)
	caps := schemas.ResolveModelCaps(baseProvider, schemas.ResolveCanonicalModel(ctx, model))
	// A row below the hashed form's floor cannot hold "<hash>_<char>", so it is
	// ignored rather than allowed to make every over-limit alias unrepresentable.
	if row := caps.ToolNameMaxLength(limit.MaxLength); row >= minToolNameLimit {
		limit.MaxLength = row
	}
	return limit
}

// minToolNameLimit is the smallest limit the hashed alias form can honour: the
// "t"-prefixed hash, the "_" separator and one character of the function name.
const minToolNameLimit = namespaceAliasHashLength + 2

// namespaceAliasHashLength is the width of the "t%08x" prefix in a hashed alias.
const namespaceAliasHashLength = 9

// NamespaceToolAlias returns the flat tool name for one nested function under the
// wire's limit. It is a pure function of (namespace, function, limit): history items
// and tool_choice names are re-aliased by recomputing it within the same attempt, so
// the same inputs must always yield the same string.
//
// The plain "<namespace>__<function>" form is used when it fits. Over the limit the
// name becomes "t<8-hex xxhash>_<function>", the same scheme bedrockAliasToolName uses:
// the hash of the full alias keeps the name unique per (namespace, function), and the
// tail keeps the function readable to the model. The "t" keeps the name letter-first:
// a bare hex hash starts with a digit 10 times in 16, and moonshotai.kimi-k3 on
// Bedrock answers any digit-leading tool name with HTTP 200 and an empty stream. The
// response-side alias map is keyed on whichever string was produced, so restore never
// needs to invert this.
func NamespaceToolAlias(namespace, function string, limit ToolNameLimit) string {
	full := namespace + namespaceToolSeparator + function
	sanitized := limit.Sanitize(full)
	if len(sanitized) <= limit.MaxLength {
		return sanitized
	}
	// Hash the unsanitized alias so namespaces that differ only in a replaced
	// character still hash apart.
	hash := fmt.Sprintf("t%08x", uint32(xxhash.Sum64String(full)))
	semantic := strings.Trim(limit.Sanitize(function), "_")
	if semantic == "" {
		semantic = "tool"
	}
	room := limit.MaxLength - len(hash) - 1
	if room <= 0 {
		// A limit that cannot hold the hash plus a separator keeps the unique part.
		return hash[:min(len(hash), limit.MaxLength)]
	}
	if len(semantic) > room {
		semantic = semantic[:room]
	}
	return hash + "_" + semantic
}

func hasNamespaceTool(tools []schemas.ResponsesTool) bool {
	for _, tool := range tools {
		if tool.Type == schemas.ResponsesToolTypeNamespace {
			return true
		}
	}
	return false
}

// checkUniqueToolNames rejects a flat tool list that still carries a duplicate name,
// which happens when a top-level tool is literally named "<ns>__<fn>" or when two
// namespaces compose to the same alias ("a" + "b__c" vs "a__b" + "c").
func checkUniqueToolNames(tools []schemas.ResponsesTool, aliases map[string]schemas.NamespaceToolAlias) *schemas.BifrostError {
	seen := make(map[string]bool, len(tools))
	for _, tool := range tools {
		if tool.Name == nil || *tool.Name == "" {
			continue
		}
		if tool.Type != schemas.ResponsesToolTypeFunction && tool.Type != schemas.ResponsesToolTypeCustom {
			continue
		}
		name := *tool.Name
		if seen[name] {
			message := fmt.Sprintf("tool name %q is not unique after flattening namespace tools", name)
			if alias, ok := aliases[name]; ok {
				message += fmt.Sprintf("; rename function %q in namespace %q or the top-level tool that shares the name", alias.Name, alias.Namespace)
			}
			return NewBifrostBadRequestError(message)
		}
		seen[name] = true
	}
	return nil
}

// realiasNamespacedFunctionCalls returns req.Input with every function_call item that
// carries a namespace rewritten to its alias, so history matches the flattened tool
// definitions. The input slice is copied lazily: when no item changes the original
// slice is returned as is.
func realiasNamespacedFunctionCalls(input []schemas.ResponsesMessage, aliases map[string]schemas.NamespaceToolAlias, limit ToolNameLimit) []schemas.ResponsesMessage {
	var out []schemas.ResponsesMessage
	for i, msg := range input {
		if msg.Type == nil || *msg.Type != schemas.ResponsesMessageTypeFunctionCall || msg.ResponsesToolMessage == nil {
			continue
		}
		call := msg.ResponsesToolMessage
		if call.Namespace == nil || *call.Namespace == "" || call.Name == nil {
			continue
		}
		alias := NamespaceToolAlias(*call.Namespace, *call.Name, limit)
		// Sanitization is many-to-one, so alias existence alone does not prove this
		// call's namespace owns it; only the exact (namespace, function) is rewritten.
		owner := schemas.NamespaceToolAlias{Namespace: *call.Namespace, Name: *call.Name}
		if mapped, known := aliases[alias]; !known || mapped != owner {
			continue
		}
		if out == nil {
			out = make([]schemas.ResponsesMessage, len(input))
			copy(out, input)
		}
		rewritten := *call
		rewritten.Name = new(alias)
		rewritten.Namespace = nil
		out[i].ResponsesToolMessage = &rewritten
	}
	if out == nil {
		return input
	}
	return out
}

// FlattenLoadedNamespaceTools flattens the namespaces a client tool search loaded, for a wire that takes the loaded
// tools from the search's output and knows no namespace. Each output lists its members as functions under the names
// FlattenResponsesNamespaceTools gives declared ones, function_call history and tool_choice use the same names, and the aliases are
// added to the request's, so the response is restored. A flat name that stands for another tool already is a 400, as
// it is for declared namespaces. Copy-on-write; a request no search loaded a namespace for is returned as it is.
func FlattenLoadedNamespaceTools(ctx *schemas.BifrostContext, req *schemas.BifrostResponsesRequest) (*schemas.BifrostResponsesRequest, *schemas.BifrostError) {
	if req == nil {
		return req, nil
	}
	var input []schemas.ResponsesMessage
	var aliases map[string]schemas.NamespaceToolAlias
	var limit ToolNameLimit
	for i := range req.Input {
		msg := &req.Input[i]
		if msg.Type == nil || *msg.Type != schemas.ResponsesMessageTypeToolSearchOutput || !msg.IsClientToolSearchItem() ||
			!bytes.Contains(msg.ToolSearchOutputTools, []byte(`"namespace"`)) {
			continue
		}
		if input == nil {
			input = slices.Clone(req.Input)
			aliases = make(map[string]schemas.NamespaceToolAlias)
			limit = ResolveToolNameLimit(ctx, schemas.ResolveBaseProvider(ctx, req.Provider), req.Model)
		}
		flat := msg.WithoutPreservedBytes()
		var clash string
		if flat.ToolSearchOutputTools, clash = flattenLoadedTools(msg.ToolSearchOutputTools, aliases, limit); clash != "" {
			return nil, loadedNameClash(clash)
		}
		input[i] = flat
	}
	if len(aliases) == 0 && input == nil {
		return req, nil
	}
	if clash := loadedAliasClash(req, aliases); clash != "" {
		return nil, loadedNameClash(clash)
	}
	cp := *req
	cp.Input = realiasNamespacedFunctionCalls(input, aliases, limit)
	if len(aliases) > 0 {
		merged := maps.Clone(req.NamespaceToolAliases)
		if merged == nil {
			merged = make(map[string]schemas.NamespaceToolAlias, len(aliases))
		}
		maps.Copy(merged, aliases)
		cp.NamespaceToolAliases = merged
		cp.PlaintextToolArgs = toolArgsNeverEncrypted(ctx, schemas.ResolveBaseProvider(ctx, req.Provider), req.Model)
		if req.Params != nil && req.Params.ToolChoice != nil {
			choice, bifrostErr := realiasLoadedToolChoice(req.Params, cp.Input, aliases)
			if bifrostErr != nil {
				return nil, bifrostErr
			}
			params := *req.Params
			params.ToolChoice = choice
			cp.Params = &params
		}
	}
	return &cp, nil
}

// realiasLoadedToolChoice resolves a tool choice against the functions a search loaded under aliases, by the rules
// for declared ones. input is the flattened one: a function it lists under a name of its own keeps that name.
func realiasLoadedToolChoice(params *schemas.ResponsesParameters, input []schemas.ResponsesMessage, aliases map[string]schemas.NamespaceToolAlias) (*schemas.ResponsesToolChoice, *schemas.BifrostError) {
	byFunction := make(map[string][]string, len(aliases))
	for alias, target := range aliases {
		byFunction[target.Name] = append(byFunction[target.Name], alias)
	}
	tools := slices.Clone(params.Tools)
	for i := range input {
		msg := &input[i]
		if msg.Type == nil || *msg.Type != schemas.ResponsesMessageTypeToolSearchOutput || !msg.IsClientToolSearchItem() {
			continue
		}
		for _, name := range msg.ToolSearchOutputToolNames() {
			tools = append(tools, schemas.ResponsesTool{Type: schemas.ResponsesToolTypeFunction, Name: &name})
		}
	}
	return realiasToolChoice(params.ToolChoice, tools, byFunction, aliases)
}

func loadedNameClash(name string) *schemas.BifrostError {
	return NewBifrostBadRequestError(fmt.Sprintf("tool name %q is not unique after flattening the namespaces a tool search loaded", name))
}

// loadedAliasClash is the first of aliases that another tool of req holds already, "" when none does: a declared
// function, unless it is the same namespace's member, or a function a search loaded outside a namespace.
func loadedAliasClash(req *schemas.BifrostResponsesRequest, aliases map[string]schemas.NamespaceToolAlias) string {
	if req.Params != nil {
		for _, tool := range req.Params.Tools {
			if tool.Name == nil || (tool.Type != schemas.ResponsesToolTypeFunction && tool.Type != schemas.ResponsesToolTypeCustom) {
				continue
			}
			if target, ok := aliases[*tool.Name]; ok && req.NamespaceToolAliases[*tool.Name] != target {
				return *tool.Name
			}
		}
	}
	for i := range req.Input {
		msg := &req.Input[i]
		if msg.Type == nil || *msg.Type != schemas.ResponsesMessageTypeToolSearchOutput || !msg.IsClientToolSearchItem() {
			continue
		}
		for _, tool := range gjson.ParseBytes(msg.ToolSearchOutputTools).Array() {
			name := tool.Get("name").String()
			if _, ok := aliases[name]; ok && tool.Get("type").String() != string(schemas.ResponsesToolTypeNamespace) {
				return name
			}
		}
	}
	return ""
}

// flattenLoadedTools is a tool_search_output's tools with each namespace replaced by its members. Members keep
// their bytes but for the name, description and type, so a schema's key order is kept. clash is a flat name two
// members of different namespaces share, "" when there is none.
func flattenLoadedTools(tools json.RawMessage, aliases map[string]schemas.NamespaceToolAlias, limit ToolNameLimit) (flat json.RawMessage, clash string) {
	var out [][]byte
	for _, tool := range gjson.ParseBytes(tools).Array() {
		if tool.Get("type").String() != string(schemas.ResponsesToolTypeNamespace) {
			out = append(out, []byte(tool.Raw))
			continue
		}
		namespace := tool.Get("name").String()
		for _, member := range tool.Get("tools").Array() {
			name := member.Get("name").String()
			if name == "" {
				continue
			}
			raw := []byte(member.Raw)
			if namespace != "" && namespace != DefaultToolNamespace {
				alias := NamespaceToolAlias(namespace, name, limit)
				target := schemas.NamespaceToolAlias{Namespace: namespace, Name: name}
				if held, ok := aliases[alias]; ok && held != target {
					return nil, alias
				}
				aliases[alias] = target
				name = alias
			}
			set := func(field, value string) {
				if updated, err := SetJSONField(raw, field, value); err == nil {
					raw = updated
				}
			}
			set("name", name)
			if !member.Get("type").Exists() {
				set("type", string(schemas.ResponsesToolTypeFunction))
			}
			outer, inner := tool.Get("description").String(), member.Get("description").String()
			if description := joinNamespaceDescription(&outer, &inner); outer != "" {
				set("description", *description)
			}
			out = append(out, raw)
		}
	}
	return json.RawMessage("[" + string(bytes.Join(out, []byte(","))) + "]"), ""
}

// realiasToolChoice resolves a forced or allowed tool name against the flattened
// list. A name that already exists at the top level is left alone. A bare nested name
// that lives in exactly one namespace is rewritten to its alias; one that lives in
// several is ambiguous and rejected, since the upstream would otherwise pick, or
// reject, silently. Unknown names pass through for the upstream to report.
func realiasToolChoice(choice *schemas.ResponsesToolChoice, tools []schemas.ResponsesTool, byFunction map[string][]string, aliases map[string]schemas.NamespaceToolAlias) (*schemas.ResponsesToolChoice, *schemas.BifrostError) {
	if choice == nil || choice.ResponsesToolChoiceStruct == nil {
		return choice, nil
	}
	topLevel := make(map[string]bool, len(tools))
	for _, tool := range tools {
		if tool.Name != nil {
			if _, isAlias := aliases[*tool.Name]; !isAlias {
				topLevel[*tool.Name] = true
			}
		}
	}
	resolve := func(name *string) (*string, *schemas.BifrostError) {
		if name == nil || *name == "" || topLevel[*name] {
			return name, nil
		}
		candidates := byFunction[*name]
		switch len(candidates) {
		case 0:
			return name, nil
		case 1:
			return new(candidates[0]), nil
		}
		namespaces := make([]string, 0, len(candidates))
		for _, alias := range candidates {
			namespaces = append(namespaces, aliases[alias].Namespace)
		}
		sort.Strings(namespaces)
		return nil, NewBifrostBadRequestError(fmt.Sprintf("tool_choice %q is ambiguous across namespaces [%s]; the target provider does not support namespace tools, so the choice must name a single function", *name, strings.Join(namespaces, ", ")))
	}

	structCopy := *choice.ResponsesToolChoiceStruct
	resolvedName, bifrostErr := resolve(structCopy.Name)
	if bifrostErr != nil {
		return nil, bifrostErr
	}
	structCopy.Name = resolvedName
	if len(structCopy.Tools) > 0 {
		allowed := make([]schemas.ResponsesToolChoiceAllowedToolDef, len(structCopy.Tools))
		copy(allowed, structCopy.Tools)
		for i := range allowed {
			resolved, bifrostErr := resolve(allowed[i].Name)
			if bifrostErr != nil {
				return nil, bifrostErr
			}
			allowed[i].Name = resolved
		}
		structCopy.Tools = allowed
	}
	return &schemas.ResponsesToolChoice{
		ResponsesToolChoiceStr:    choice.ResponsesToolChoiceStr,
		ResponsesToolChoiceStruct: &structCopy,
	}, nil
}

func restoreNamespacedItems(items []schemas.ResponsesMessage, aliases map[string]schemas.NamespaceToolAlias, plaintextArgs bool) {
	for i := range items {
		restoreNamespacedItem(&items[i], aliases, plaintextArgs)
	}
}

func restoreNamespacedItem(item *schemas.ResponsesMessage, aliases map[string]schemas.NamespaceToolAlias, plaintextArgs bool) {
	if item == nil || item.Type == nil || *item.Type != schemas.ResponsesMessageTypeFunctionCall || item.ResponsesToolMessage == nil || item.ResponsesToolMessage.Name == nil {
		return
	}
	alias, ok := aliases[*item.ResponsesToolMessage.Name]
	if !ok {
		return
	}
	item.ResponsesToolMessage.Name = new(alias.Name)
	item.ResponsesToolMessage.Namespace = new(alias.Namespace)
	// Codex then hands collaboration messages to the subagent as text, not as an encrypted_content block.
	if plaintextArgs {
		item.ResponsesToolMessage.EncryptedFunctionArgs = new([]string{})
	}
}

// ServerToolNameForType returns the canonical client-facing name for a built-in server
// tool whose converted struct has no Name field, or "" for unknown tool types.
func ServerToolNameForType(toolType string) string {
	switch {
	case toolType == string(schemas.ResponsesToolTypeWebSearch),
		toolType == string(schemas.ResponsesToolTypeWebSearchPreview),
		strings.HasPrefix(toolType, "web_search_"):
		return "web_search"
	case toolType == string(schemas.ResponsesToolTypeWebFetch),
		strings.HasPrefix(toolType, "web_fetch_"):
		return "web_fetch"
	case toolType == string(schemas.ResponsesToolTypeFileSearch),
		strings.HasPrefix(toolType, "file_search_"):
		return "file_search"
	case toolType == string(schemas.ResponsesToolTypeImageGeneration),
		strings.HasPrefix(toolType, "image_generation_"):
		return "image_generation"
	case toolType == string(schemas.ResponsesToolTypeAdvisor),
		strings.HasPrefix(toolType, "advisor_"):
		return "advisor"
	case toolType == string(schemas.ResponsesToolTypeMemory),
		strings.HasPrefix(toolType, "memory_"):
		return "memory"
	case toolType == string(schemas.ResponsesToolTypeLocalShell),
		toolType == "bash",
		strings.HasPrefix(toolType, "bash_"):
		return "bash"
	case toolType == string(schemas.ResponsesToolTypeShell):
		return "shell"
	case toolType == string(schemas.ResponsesToolTypeApplyPatch):
		return "apply_patch"
	case toolType == string(schemas.ResponsesToolTypeXSearch):
		return "x_search"
	case toolType == string(schemas.ResponsesToolTypeCodeInterpreter),
		toolType == "code_execution",
		strings.HasPrefix(toolType, "code_execution_"):
		return "code_execution"
	case toolType == string(schemas.ResponsesToolTypeComputer),
		toolType == string(schemas.ResponsesToolTypeComputerUsePreview),
		strings.HasPrefix(toolType, "computer_"):
		return "computer"
	default:
		return ""
	}
}

// isToolSearchType reports whether toolType is a known tool search: the neutral
// tool_search or Anthropic's regex or bm25 variant, dated or not. Any other tool_search*
// type is unknown, so a nameless tool of that type keeps pin validation lenient.
func isToolSearchType(toolType string) bool {
	return toolType == string(schemas.ResponsesToolTypeToolSearch) || schemas.ToolSearchVariantName(toolType) != ""
}

// ChatToolResolvedName returns the client-facing name for a ChatTool, or skip=true for
// nameless declarations (mcp_toolset and the tool search tools) that do not carry a
// callable tool name and must not disable pin validation.
func ChatToolResolvedName(tool schemas.ChatTool) (name string, skip bool) {
	name = tool.Name
	if tool.Function != nil && tool.Function.Name != "" {
		name = tool.Function.Name
	} else if tool.Custom != nil && tool.Custom.Name != "" {
		name = tool.Custom.Name
	}
	if name == "" {
		if tool.Type == "mcp_toolset" || isToolSearchType(string(tool.Type)) {
			return "", true
		}
		name = ServerToolNameForType(string(tool.Type))
	}
	return name, false
}

// CollectChatToolNames extracts resolved client-facing tool names and whether every
// non-skipped tool had a usable name.
func CollectChatToolNames(tools []schemas.ChatTool) ([]string, bool) {
	names := make([]string, 0, len(tools))
	allHaveNames := true
	for _, tool := range tools {
		name, skip := ChatToolResolvedName(tool)
		if skip {
			continue
		}
		if name == "" {
			allHaveNames = false
			continue
		}
		names = append(names, name)
	}
	return names, allHaveNames
}

// ResponsesToolResolvedName returns the client-facing name for a non-namespace
// ResponsesTool, or skip=true for nameless mcp/tool_search declarations that must not
// disable pin validation.
func ResponsesToolResolvedName(tool schemas.ResponsesTool) (name string, skip bool) {
	if tool.Name != nil {
		name = *tool.Name
	}
	if name == "" {
		if tool.Type == schemas.ResponsesToolTypeMCP || isToolSearchType(string(tool.Type)) {
			return "", true
		}
		name = ServerToolNameForType(string(tool.Type))
	}
	return name, false
}

// CollectResponsesToolNames extracts resolved client-facing tool names (unwrapping the
// default "functions" namespace and resolving named namespace members to both their
// bare and qualified alias forms when limit.MaxLength > 0) and whether every
// non-skipped tool had a usable name.
func CollectResponsesToolNames(tools []schemas.ResponsesTool, limit ToolNameLimit) ([]string, bool) {
	names := make([]string, 0, len(tools))
	allHaveNames := true
	appendSingle := func(tool schemas.ResponsesTool) {
		name, skip := ResponsesToolResolvedName(tool)
		if skip {
			return
		}
		if name == "" {
			allHaveNames = false
			return
		}
		names = append(names, name)
	}
	for _, tool := range tools {
		if tool.Type == schemas.ResponsesToolTypeNamespace {
			if tool.Name == nil || *tool.Name == "" || tool.ResponsesToolNamespace == nil || len(tool.ResponsesToolNamespace.Tools) == 0 {
				continue
			}
			if *tool.Name == DefaultToolNamespace {
				for _, nested := range tool.ResponsesToolNamespace.Tools {
					appendSingle(nested)
				}
				continue
			}
			namespace := *tool.Name
			for _, nested := range tool.ResponsesToolNamespace.Tools {
				if (nested.Type != schemas.ResponsesToolTypeFunction && nested.Type != schemas.ResponsesToolTypeCustom) || nested.Name == nil || *nested.Name == "" {
					continue
				}
				names = append(names, *nested.Name)
				if limit.MaxLength > 0 {
					if alias := NamespaceToolAlias(namespace, *nested.Name, limit); alias != *nested.Name {
						names = append(names, alias)
					}
				}
			}
			continue
		}
		appendSingle(tool)
	}
	return names, allHaveNames
}
