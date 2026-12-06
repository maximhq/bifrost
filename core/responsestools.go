package bifrost

import (
	"slices"

	"github.com/maximhq/bifrost/core/providers/gemini"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
)

// hoistResponsesAdditionalTools promotes embedded client declarations before wire conversion without mutating the request shared by fallback attempts.
// Declarations are merged, not appended: Codex re-declares a tool in a later item when its
// definition changes mid-thread, and a flat wire would otherwise carry that tool twice.
func hoistResponsesAdditionalTools(request *schemas.BifrostResponsesRequest) (*schemas.BifrostResponsesRequest, *schemas.BifrostError) {
	if request == nil {
		return nil, nil
	}
	var tools []schemas.ResponsesTool
	found := false
	for _, message := range request.Input {
		if message.Type == nil || *message.Type != schemas.ResponsesMessageTypeAdditionalTools {
			continue
		}
		found = true
		var declared []schemas.ResponsesTool
		if err := schemas.Unmarshal(message.AdditionalTools, &declared); err != nil {
			return nil, providerUtils.NewBifrostBadRequestError("invalid tools in additional_tools input item")
		}
		tools = append(tools, declared...)
	}
	if !found {
		return request, nil
	}

	prepared := *request
	params := schemas.ResponsesParameters{}
	if request.Params != nil {
		params = *request.Params
	}
	params.Tools = mergeResponsesToolDeclarations(params.Tools, tools)
	prepared.Params = &params
	prepared.Input = make([]schemas.ResponsesMessage, 0, len(request.Input))
	for _, message := range request.Input {
		if message.Type == nil || *message.Type != schemas.ResponsesMessageTypeAdditionalTools {
			prepared.Input = append(prepared.Input, message)
		}
	}
	return &prepared, nil
}

// toolDeclarationKey identifies a declared tool: its namespace and name. The default
// "functions" namespace and the top level share the empty namespace, since Codex and
// UnwrapDefaultNamespaceTools treat functions.exec and a bare exec as the same tool.
type toolDeclarationKey struct{ namespace, name string }

// toolDeclarationSlot is where a declared tool sits in the merged list: index into the
// list, and member index inside that entry's namespace, or -1 for a top-level tool.
type toolDeclarationSlot struct{ index, member int }

// mergeResponsesToolDeclarations combines the request's top-level tools with the tools
// declared by its additional_tools items, in order, so a later declaration of the same
// tool replaces the earlier one. The replacement keeps the earlier one's position (and
// container form, namespaced or top-level) so the unchanged tools before it keep their
// byte-stable prompt-cache prefix. A namespace declared again merges its members into
// the first declaration instead of replacing it, so an item that re-declares only exec
// keeps the namespace's other members. A tool placed in a container (a namespace, or
// the top level) that would give it a different deferral than its own declaration did
// carries that deferral as its own defer_loading. Tools without a name, and non-function tools
// other than namespaces, are kept as declared.
//
// Namespace entries get fresh member slices, so neither input is mutated.
func mergeResponsesToolDeclarations(top, declared []schemas.ResponsesTool) []schemas.ResponsesTool {
	merged := make([]schemas.ResponsesTool, 0, len(top)+len(declared))
	slots := make(map[toolDeclarationKey]toolDeclarationSlot, len(top)+len(declared))
	namespaces := make(map[string]int)
	// fit returns tool as it sits in container (nil for the top level): a tool that
	// would read a different deferral there than the one its declaration gave it
	// (deferred) carries defer_loading itself.
	fit := func(tool schemas.ResponsesTool, deferred bool, container *schemas.ResponsesTool) schemas.ResponsesTool {
		inherited := tool.DeferLoading != nil && *tool.DeferLoading
		if container != nil {
			inherited = schemas.IsDeferredNamespaceMember(container, &tool)
		}
		if inherited != deferred {
			tool.DeferLoading = schemas.Ptr(deferred)
		}
		return tool
	}
	place := func(key toolDeclarationKey, tool schemas.ResponsesTool, deferred bool, appendSlot func() toolDeclarationSlot) {
		slot, seen := slots[key]
		if !seen {
			slots[key] = appendSlot()
			return
		}
		if slot.member < 0 {
			merged[slot.index] = fit(tool, deferred, nil)
		} else {
			merged[slot.index].ResponsesToolNamespace.Tools[slot.member] = fit(tool, deferred, &merged[slot.index])
		}
	}
	add := func(tool schemas.ResponsesTool) {
		switch {
		case tool.Type == schemas.ResponsesToolTypeNamespace && tool.Name != nil && tool.ResponsesToolNamespace != nil:
			namespace := *tool.Name
			keyNamespace := namespace
			if namespace == providerUtils.DefaultToolNamespace {
				keyNamespace = ""
			}
			index, seen := namespaces[namespace]
			if !seen {
				index = len(merged)
				namespaces[namespace] = index
				entry := tool
				entry.ResponsesToolNamespace = &schemas.ResponsesToolNamespace{
					Tools: make([]schemas.ResponsesTool, 0, len(tool.ResponsesToolNamespace.Tools)),
				}
				merged = append(merged, entry)
			}
			for _, member := range tool.ResponsesToolNamespace.Tools {
				deferred := schemas.IsDeferredNamespaceMember(&tool, &member)
				appendMember := func() toolDeclarationSlot {
					container := merged[index].ResponsesToolNamespace
					container.Tools = append(container.Tools, fit(member, deferred, &merged[index]))
					return toolDeclarationSlot{index: index, member: len(container.Tools) - 1}
				}
				if member.Name == nil || *member.Name == "" {
					appendMember()
					continue
				}
				place(toolDeclarationKey{keyNamespace, *member.Name}, member, deferred, appendMember)
			}
		case (tool.Type == schemas.ResponsesToolTypeFunction || tool.Type == schemas.ResponsesToolTypeCustom) && tool.Name != nil && *tool.Name != "":
			place(toolDeclarationKey{"", *tool.Name}, tool, tool.DeferLoading != nil && *tool.DeferLoading, func() toolDeclarationSlot {
				merged = append(merged, tool)
				return toolDeclarationSlot{index: len(merged) - 1, member: -1}
			})
		default:
			merged = append(merged, tool)
		}
	}
	for _, tool := range top {
		add(tool)
	}
	for _, tool := range declared {
		add(tool)
	}
	return merged
}

// hoistClientToolSearchOutputTools declares the tools a caller's client-run tool search
// loaded, for a Claude request or a Gemini request on generateContent (which has no tool
// search, so a loaded tool is callable only once declared). Codex keeps its deferred tools on its side and returns
// the matches in tool_search_output items; OpenAI loads them from there, but the
// Anthropic Messages API only resolves a tool_reference to a tool declared in the
// request with defer_loading. Each loaded tool is therefore added to the tools,
// deferred (so the prompt-cache prefix is unchanged), before namespaces are flattened,
// so the loaded tools get the same flat names and response-side restore as the rest.
// The output items stay in input: the converter turns them into tool_result blocks.
//
// Only those requests that declare a client tool_search are touched (a Gemini turn on Google's own
// Interactions API is not: Google loads the tools from the search's result itself); everything else,
// and a request whose history holds no client search output, comes back as the same
// pointer without allocating. Copy-on-write, so fallbacks see the caller's request.
func hoistClientToolSearchOutputTools(ctx *schemas.BifrostContext, request *schemas.BifrostResponsesRequest) (*schemas.BifrostResponsesRequest, *schemas.BifrostError) {
	if request == nil || !declaresClientToolSearch(request) || !clientToolSearchNeedsDeclaredTools(ctx, request) {
		return request, nil
	}
	return mergeClientToolSearchOutputTools(ctx, request, true)
}

// mergeClientToolSearchOutputTools adds the tools request's client tool_search_output
// items loaded to its tools, deferred and declared once, merging namespace members into
// a namespace the request already declares. It returns request itself when no item
// loaded a tool. The gateway tool search uses it too, so it can catalog those tools.
// withholdDeferred applies the Gemini generateContent withholding; the gateway search passes false.
func mergeClientToolSearchOutputTools(ctx *schemas.BifrostContext, request *schemas.BifrostResponsesRequest, withholdDeferred bool) (*schemas.BifrostResponsesRequest, *schemas.BifrostError) {
	var declared []schemas.ResponsesTool
	if request.Params != nil {
		declared = request.Params.Tools
	}
	var loaded []schemas.ResponsesTool
	for i := range request.Input {
		message := &request.Input[i]
		if message.Type == nil || *message.Type != schemas.ResponsesMessageTypeToolSearchOutput ||
			!message.IsClientToolSearchItem() || len(message.ToolSearchOutputTools) == 0 {
			continue
		}
		var tools []schemas.ResponsesTool
		if err := schemas.Unmarshal(message.ToolSearchOutputTools, &tools); err != nil {
			return nil, providerUtils.NewBifrostBadRequestError("invalid tools in tool_search_output input item")
		}
		loaded = append(loaded, tools...)
	}
	withhold := withholdDeferred && slices.ContainsFunc(declared, hasDeferredTool) &&
		schemas.IsGeminiModelFamily(ctx, request.Model) && !gemini.ShouldUseGeminiInteractions(ctx, request)
	if len(loaded) == 0 && !withhold {
		return request, nil
	}

	var merged []schemas.ResponsesTool
	if withhold {
		merged = withoutDeferredTools(ctx, request, loaded)
	} else {
		merged = make([]schemas.ResponsesTool, len(declared), len(declared)+len(loaded))
		copy(merged, declared)
	}
	functions := make(map[string]bool)
	namespaces := make(map[string]int)
	for i := range merged {
		tool := &merged[i]
		if tool.Name == nil {
			continue
		}
		switch tool.Type {
		case schemas.ResponsesToolTypeFunction, schemas.ResponsesToolTypeCustom:
			functions[*tool.Name] = true
		case schemas.ResponsesToolTypeNamespace:
			namespaces[*tool.Name] = i
			if *tool.Name == providerUtils.DefaultToolNamespace && tool.ResponsesToolNamespace != nil {
				for _, member := range tool.ResponsesToolNamespace.Tools {
					if member.Name != nil {
						functions[*member.Name] = true
					}
				}
			}
		}
	}
	for _, tool := range loaded {
		if tool.Name == nil || *tool.Name == "" {
			continue
		}
		switch tool.Type {
		case schemas.ResponsesToolTypeFunction, schemas.ResponsesToolTypeCustom:
			// A tool found by several searches, or already declared, is declared once.
			if functions[*tool.Name] {
				continue
			}
			functions[*tool.Name] = true
			tool.DeferLoading = schemas.Ptr(true)
			merged = append(merged, tool)
		case schemas.ResponsesToolTypeNamespace:
			if tool.ResponsesToolNamespace == nil {
				continue
			}
			idx, seen := namespaces[*tool.Name]
			var members []schemas.ResponsesTool
			if seen && merged[idx].ResponsesToolNamespace != nil {
				members = slices.Clone(merged[idx].ResponsesToolNamespace.Tools)
			}
			defaultNamespace := *tool.Name == providerUtils.DefaultToolNamespace
			for _, member := range tool.ResponsesToolNamespace.Tools {
				if member.Name == nil || slices.ContainsFunc(members, func(m schemas.ResponsesTool) bool {
					return m.Name != nil && *m.Name == *member.Name
				}) {
					continue
				}
				if defaultNamespace {
					if functions[*member.Name] {
						continue
					}
					functions[*member.Name] = true
				}
				member.DeferLoading = schemas.Ptr(true)
				members = append(members, member)
			}
			if seen {
				merged[idx].ResponsesToolNamespace = &schemas.ResponsesToolNamespace{Tools: members}
				continue
			}
			tool.ResponsesToolNamespace = &schemas.ResponsesToolNamespace{Tools: members}
			namespaces[*tool.Name] = len(merged)
			merged = append(merged, tool)
		}
	}

	prepared := *request
	var params schemas.ResponsesParameters
	if request.Params != nil {
		params = *request.Params
	}
	params.Tools = merged
	prepared.Params = &params
	return &prepared, nil
}

func isDeferredTool(tool schemas.ResponsesTool) bool {
	return tool.DeferLoading != nil && *tool.DeferLoading
}

// hasDeferredTool reports whether tool or one of its namespace members is deferred.
func hasDeferredTool(tool schemas.ResponsesTool) bool {
	return isDeferredTool(tool) || (tool.ResponsesToolNamespace != nil && slices.ContainsFunc(tool.ResponsesToolNamespace.Tools, isDeferredTool))
}

// withoutDeferredTools copies tools without the deferred ones that neither a client search loaded nor the
// tool_choice names, dropping a namespace left empty. A kept tool keeps the request's current definition.
func withoutDeferredTools(ctx *schemas.BifrostContext, request *schemas.BifrostResponsesRequest, loaded []schemas.ResponsesTool) []schemas.ResponsesTool {
	tools := request.Params.Tools
	keep := make(map[string]bool, len(loaded))
	for _, tool := range loaded {
		if tool.Name == nil {
			continue
		}
		if tool.ResponsesToolNamespace == nil {
			keep[*tool.Name] = true
			continue
		}
		for _, member := range tool.ResponsesToolNamespace.Tools {
			if member.Name != nil {
				keep[deferredToolKey(*tool.Name, *member.Name)] = true
			}
		}
	}
	if choice := request.Params.ToolChoice; choice != nil && choice.ResponsesToolChoiceStruct != nil {
		limit := providerUtils.ResolveToolNameLimit(ctx, schemas.ResolveBaseProvider(ctx, request.Provider), request.Model)
		markChosenTool(keep, tools, choice.ResponsesToolChoiceStruct.Name, limit)
		for _, allowed := range choice.ResponsesToolChoiceStruct.Tools {
			markChosenTool(keep, tools, allowed.Name, limit)
		}
	}
	var out []schemas.ResponsesTool
	for _, tool := range tools {
		if tool.ResponsesToolNamespace == nil || tool.Name == nil {
			if !isWithheldTool(tool, "", false, keep) {
				out = append(out, tool)
			}
			continue
		}
		// A namespace is filtered member by member; a member's own defer_loading wins over the namespace's.
		namespace := *tool.ResponsesToolNamespace
		namespace.Tools = make([]schemas.ResponsesTool, 0, len(tool.ResponsesToolNamespace.Tools))
		for _, member := range tool.ResponsesToolNamespace.Tools {
			if !isWithheldTool(member, *tool.Name, schemas.IsDeferredNamespaceMember(&tool, &member), keep) {
				namespace.Tools = append(namespace.Tools, member)
			}
		}
		if len(namespace.Tools) == 0 {
			continue
		}
		tool.ResponsesToolNamespace = &namespace
		out = append(out, tool)
	}
	return out
}

// markChosenTool keeps the tool a tool_choice name resolves to, with realiasToolChoice's precedence: a
// top-level tool of that name, otherwise the namespace members it names by flat alias or bare name.
func markChosenTool(keep map[string]bool, tools []schemas.ResponsesTool, name *string, limit providerUtils.ToolNameLimit) {
	if name == nil || *name == "" {
		return
	}
	for _, tool := range tools {
		if tool.Name == nil {
			continue
		}
		if tool.ResponsesToolNamespace == nil && *tool.Name == *name {
			keep[*name] = true
			return
		}
		if *tool.Name == providerUtils.DefaultToolNamespace && tool.ResponsesToolNamespace != nil &&
			slices.ContainsFunc(tool.ResponsesToolNamespace.Tools, func(member schemas.ResponsesTool) bool { return member.Name != nil && *member.Name == *name }) {
			keep[*name] = true
			return
		}
	}
	for _, tool := range tools {
		if tool.ResponsesToolNamespace == nil || tool.Name == nil {
			continue
		}
		for _, member := range tool.ResponsesToolNamespace.Tools {
			if member.Name != nil && (*member.Name == *name || providerUtils.NamespaceToolAlias(*tool.Name, *member.Name, limit) == *name) {
				keep[deferredToolKey(*tool.Name, *member.Name)] = true
			}
		}
	}
}

// deferredToolKey identifies a tool in a namespace, or a top-level one; default namespace members are plain functions.
func deferredToolKey(namespace, name string) string {
	if namespace == "" || namespace == providerUtils.DefaultToolNamespace {
		return name
	}
	return namespace + "/" + name
}

// isWithheldTool reports whether a deferred tool, or a member of a deferred namespace, is not kept.
func isWithheldTool(tool schemas.ResponsesTool, namespace string, inherited bool, keep map[string]bool) bool {
	return (inherited || isDeferredTool(tool)) && tool.Name != nil && !keep[deferredToolKey(namespace, *tool.Name)]
}

// clientToolSearchNeedsDeclaredTools reports whether request's model can call a tool a client
// search loaded only once it is declared: Claude, Gemini on generateContent, and Gemini on Vertex's
// Interactions, which refuses the list of functions Google's own loads them from.
func clientToolSearchNeedsDeclaredTools(ctx *schemas.BifrostContext, request *schemas.BifrostResponsesRequest) bool {
	if schemas.IsAnthropicModelFamily(ctx, request.Model) {
		return true
	}
	return schemas.IsGeminiModelFamily(ctx, request.Model) &&
		(!gemini.ShouldUseGeminiInteractions(ctx, request) || schemas.ResolveBaseProvider(ctx, request.Provider) == schemas.Vertex)
}

// declareChosenLoadedTools declares the functions a client search loaded that tool_choice names. Google loads a search's
// functions from its result, but refuses a choice of a function tools does not list. It runs once namespaces are flat,
// so the choice and the loaded functions share names. Copy-on-write; a request whose choice names no loaded function
// comes back as it is.
func declareChosenLoadedTools(request *schemas.BifrostResponsesRequest) *schemas.BifrostResponsesRequest {
	if request.Params == nil || request.Params.ToolChoice == nil || request.Params.ToolChoice.ResponsesToolChoiceStruct == nil {
		return request
	}
	choice := request.Params.ToolChoice.ResponsesToolChoiceStruct
	missing := make(map[string]bool, len(choice.Tools)+1)
	if choice.Name != nil {
		missing[*choice.Name] = true
	}
	for i := range choice.Tools {
		if name := choice.Tools[i].Name; name != nil {
			missing[*name] = true
		}
	}
	for i := range request.Params.Tools {
		if name := request.Params.Tools[i].Name; name != nil {
			delete(missing, *name)
		}
	}
	var chosen []schemas.ResponsesTool
	for i := range request.Input {
		message := &request.Input[i]
		if len(missing) == 0 {
			break
		}
		// An incomplete output is a search that failed, so it loaded nothing.
		if message.Type == nil || *message.Type != schemas.ResponsesMessageTypeToolSearchOutput || !message.IsClientToolSearchItem() ||
			(message.Status != nil && *message.Status == "incomplete") {
			continue
		}
		var loaded []schemas.ResponsesTool
		if err := schemas.Unmarshal(message.ToolSearchOutputTools, &loaded); err != nil {
			continue // the converter sends the result as the caller wrote it
		}
		for _, tool := range loaded {
			if tool.Type == schemas.ResponsesToolTypeFunction && tool.Name != nil && missing[*tool.Name] {
				delete(missing, *tool.Name)
				tool.DeferLoading = nil
				chosen = append(chosen, tool)
			}
		}
	}
	if len(chosen) == 0 {
		return request
	}
	prepared := *request
	params := *request.Params
	params.Tools = slices.Concat(request.Params.Tools, chosen)
	prepared.Params = &params
	return &prepared
}

// declaresClientToolSearch reports whether request declares a client-run tool_search,
// in tools or by a tool_addition block.
func declaresClientToolSearch(request *schemas.BifrostResponsesRequest) bool {
	if request.Params != nil {
		for i := range request.Params.Tools {
			if request.Params.Tools[i].IsClientToolSearch() {
				return true
			}
		}
	}
	found := false
	schemas.ForEachInlineToolDefinition(request.Input, func(def *schemas.ResponsesTool) bool {
		found = def.IsClientToolSearch()
		return !found
	})
	return found
}
