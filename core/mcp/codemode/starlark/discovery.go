//go:build !tinygo && !wasm

package starlark

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/bytedance/sonic"
	codemcp "github.com/maximhq/bifrost/core/mcp"
	"github.com/maximhq/bifrost/core/schemas"
)

// Ranked discovery: listToolFiles(query=...) returns a short, ranked list of
// the tool files the caller can already see, instead of the complete listing.
// Ranking only orders what the caller's listing would contain; it never
// executes a tool and never adds a tool the caller cannot see.

const (
	discoveryDefaultLimit  = 8
	discoveryMaxLimit      = 20
	discoveryMaxQueryRunes = 2048
	// discoveryMaxToolsPerFile bounds the tool names listed for one server
	// file at server binding; the rest are summarized as "+N more". The file
	// itself lists them all.
	discoveryMaxToolsPerFile = 8

	// Lexical weights: a query term found in the server or tool name counts more
	// than one found in the description or parameter names; naming a tool
	// outright ("server.tool" or its file path) puts it first.
	discoveryNameWeight        = 4
	discoveryNameWordBonus     = 2
	discoveryDescriptionWeight = 1
	discoveryExplicitWeight    = 1000
)

// discoveryTool is one visible tool with its lexical score and, once the
// decision ranker scored it, its relevance. name is the tool's callable name,
// which is unique per server (see callableChatToolNames); path is its .pyi
// file at tool binding and ref its "server.name" reference.
type discoveryTool struct {
	server, name, path, ref string
	function                *schemas.ChatToolFunction
	lexical, relevance      float64
}

// parseListToolFilesArgs reads the optional query and limit. An empty query
// means the complete listing, and limit is then ignored, not validated.
func parseListToolFilesArgs(raw string) (string, int, error) {
	limit := discoveryDefaultLimit
	if strings.TrimSpace(raw) == "" {
		return "", limit, nil
	}
	var args map[string]interface{}
	if err := sonic.Unmarshal([]byte(raw), &args); err != nil {
		return "", limit, fmt.Errorf("failed to parse tool arguments: %v", err)
	}
	query := ""
	if value, ok := args["query"]; ok && value != nil {
		text, isString := value.(string)
		if !isString {
			return "", limit, fmt.Errorf("query must be a string")
		}
		query = strings.TrimSpace(text)
		if query != "" && utf8.RuneCountInString(text) > discoveryMaxQueryRunes {
			return "", limit, fmt.Errorf("query must be at most %d characters", discoveryMaxQueryRunes)
		}
	}
	if query == "" {
		return "", limit, nil
	}
	if value, ok := args["limit"]; ok && value != nil {
		n, isNumber := value.(float64)
		if !isNumber || n != math.Trunc(n) || n < 1 || n > discoveryMaxLimit {
			return "", limit, fmt.Errorf("limit must be an integer from 1 to %d", discoveryMaxLimit)
		}
		limit = int(n)
	}
	return query, limit, nil
}

// discoveryCatalogue collects the code mode tools visible to this caller, the
// same set the complete listing shows, sorted by path. Callable names do not
// depend on the order the tools were listed in, so neither does the result.
// toolsPerClient holds every server's tools the catalogue was built from.
func (s *StarlarkCodeMode) discoveryCatalogue(ctx context.Context) (items []discoveryTool, toolsPerClient map[string][]schemas.ChatTool) {
	toolsPerClient = s.clientManager.GetToolPerClient(codemcp.WithModelToolsOnly(ctx))
	for clientName, tools := range toolsPerClient {
		client := s.clientManager.GetClientByName(clientName)
		if client == nil || client.ExecutionConfig == nil || !client.ExecutionConfig.CodeModeFor(ctx) {
			continue
		}
		names := callableChatToolNames(clientName, tools)
		for _, tool := range tools {
			if tool.Function == nil || tool.Function.Name == "" {
				continue
			}
			name := names[tool.Function.Name]
			if validateNormalizedToolName(name) != nil {
				continue
			}
			items = append(items, discoveryTool{
				server:   clientName,
				name:     name,
				path:     "servers/" + clientName + "/" + name + ".pyi",
				ref:      clientName + "." + name,
				function: tool.Function,
			})
		}
	}
	slices.SortFunc(items, func(a, b discoveryTool) int { return strings.Compare(a.path, b.path) })
	return items, toolsPerClient
}

// exactDiscoveryMatch returns the tool a query names outright, as its file
// path or its "server.tool" reference, resolved as readToolFile and
// executeToolCode resolve that reference. A query equal to a listed path or
// reference wins. Otherwise the server is resolved first, a server named in
// the query's exact case before one matching only when case is ignored, and
// then the tool within that server by findToolReference: an identifier
// executeToolCode binds (crm.GetUser calls GetUser even when getuser holds
// the callable name), then a raw name, then a callable name with case
// ignored. Client names are ASCII, so the server part compares with ASCII
// case folding; the tool part is lowercased, as findToolReference does.
func exactDiscoveryMatch(catalogue []discoveryTool, toolsPerClient map[string][]schemas.ChatTool, query string) (discoveryTool, bool) {
	for _, item := range catalogue {
		if query == item.path || query == item.ref {
			return item, true
		}
	}
	type split struct {
		server, tool string
		exactCase    bool
	}
	var splits []split
	seen := map[string]bool{}
	for _, item := range catalogue {
		server := item.server
		if seen[server] {
			continue
		}
		seen[server] = true
		if tool, exactCase, ok := cutDiscoveryServer(query, "servers/", server, "/", ".pyi"); ok {
			splits = append(splits, split{server, tool, exactCase})
		} else if tool, exactCase, ok := cutDiscoveryServer(query, "", server, ".", ""); ok {
			splits = append(splits, split{server, tool, exactCase})
		}
	}
	if len(splits) == 0 {
		return discoveryTool{}, false
	}
	// An exact server first; then the longest server name, as dotted
	// references split at the longest known server (splitDottedToolReference).
	slices.SortStableFunc(splits, func(a, b split) int {
		if a.exactCase != b.exactCase {
			if a.exactCase {
				return -1
			}
			return 1
		}
		return len(b.server) - len(a.server)
	})
	if !splits[0].exactCase && len(splits) > 1 && !splits[1].exactCase && len(splits[1].server) == len(splits[0].server) {
		// Servers that differ only by case, none in the query's case: as
		// readToolFile does, name none of them.
		return discoveryTool{}, false
	}
	names := toolNameCache{}
	for _, sp := range splits {
		tools := toolsPerClient[sp.server]
		i := findToolReference(tools, names.of(sp.server, tools), sp.tool, sp.server)
		if i < 0 {
			continue
		}
		for _, item := range catalogue {
			if item.server == sp.server && item.function.Name == tools[i].Function.Name {
				return item, true
			}
		}
	}
	return discoveryTool{}, false
}

// cutDiscoveryServer cuts lead+server+sep and suffix from query and returns
// the non-empty rest. As in readToolFile, lead and server ignore case and the
// suffix does not. exactCase reports whether the server matched in its exact
// case. Client names are ASCII, so a byte-length cut covers every spelling
// that matches.
func cutDiscoveryServer(query, lead, server, sep, suffix string) (rest string, exactCase, ok bool) {
	prefix := len(lead) + len(server) + len(sep)
	if len(query) <= prefix+len(suffix) || !strings.EqualFold(query[:prefix], lead+server+sep) || !strings.HasSuffix(query, suffix) {
		return "", false, false
	}
	return query[prefix : len(query)-len(suffix)], query[len(lead):len(lead)+len(server)] == server, true
}

// containsDiscoveryReference reports whether text holds ref as a whole
// reference: the characters on either side of it are not part of a name, so
// "slack.search" does not match inside "slack.search_a".
func containsDiscoveryReference(text, ref string) bool {
	for start := 0; start <= len(text)-len(ref); {
		i := strings.Index(text[start:], ref)
		if i < 0 {
			return false
		}
		i += start
		end := i + len(ref)
		before, _ := utf8.DecodeLastRuneInString(text[:i])
		after, _ := utf8.DecodeRuneInString(text[end:])
		if (i == 0 || !isDiscoveryNameRune(before)) && (end == len(text) || !isDiscoveryNameRune(after)) {
			return true
		}
		_, size := utf8.DecodeRuneInString(text[i:])
		start = i + size
	}
	return false
}

func isDiscoveryNameRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-'
}

// discoveryWords splits text into lowercase letter/digit words.
func discoveryWords(text string) []string {
	return strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
}

// scoreDiscovery sets each tool's lexical score for query and returns the tools
// that scored above 0, best first; equal scores keep path order. items is
// reordered in place.
func scoreDiscovery(items []discoveryTool, query string) []discoveryTool {
	lowerQuery := strings.ToLower(query)
	terms := make([]string, 0)
	for _, word := range discoveryWords(query) {
		if utf8.RuneCountInString(word) >= 2 && !slices.Contains(terms, word) {
			terms = append(terms, word)
		}
	}
	var other strings.Builder
	for i := range items {
		item := &items[i]
		nameText := strings.ToLower(item.server + " " + item.name)
		nameWords := discoveryWords(nameText)
		other.Reset()
		if item.function.Description != nil {
			other.WriteString(*item.function.Description)
		}
		if item.function.Parameters != nil {
			for _, key := range item.function.Parameters.Properties.Keys() {
				other.WriteByte(' ')
				other.WriteString(key)
			}
		}
		otherText := strings.ToLower(other.String())
		score := 0.0
		for _, term := range terms {
			if strings.Contains(nameText, term) {
				score += discoveryNameWeight
				if slices.Contains(nameWords, term) {
					score += discoveryNameWordBonus
				}
			}
			if strings.Contains(otherText, term) {
				score += discoveryDescriptionWeight
			}
		}
		if containsDiscoveryReference(lowerQuery, strings.ToLower(item.path)) || containsDiscoveryReference(lowerQuery, strings.ToLower(item.ref)) {
			score += discoveryExplicitWeight
		}
		item.lexical = score
	}
	slices.SortStableFunc(items, func(a, b discoveryTool) int {
		switch {
		case a.lexical > b.lexical:
			return -1
		case a.lexical < b.lexical:
			return 1
		}
		return 0
	})
	matched := 0
	for matched < len(items) && items[matched].lexical > 0 {
		matched++
	}
	return items[:matched]
}

// handleRankedToolFiles answers listToolFiles(query=...).
func (s *StarlarkCodeMode) handleRankedToolFiles(ctx context.Context, toolCall schemas.ChatAssistantMessageToolCall, query string, limit int) (*schemas.ChatMessage, error) {
	// One binding level for the whole call, so the shortlist layout cannot
	// change while it is built.
	bindingLevel := s.GetBindingLevel()
	catalogue, toolsPerClient := s.discoveryCatalogue(ctx)
	if len(catalogue) == 0 {
		// Nothing to rank: the complete listing explains why.
		return s.handleCompleteToolFiles(ctx, toolCall)
	}
	visible := len(catalogue)

	// A query that is exactly a tool reference needs no ranking.
	if item, ok := exactDiscoveryMatch(catalogue, toolsPerClient, query); ok {
		return createToolResponseMessage(toolCall, s.discoveryShortlist(ctx, bindingLevel, []discoveryTool{item}, false, limit,
			fmt.Sprintf("# Exact match for this query: 1 of %d tools visible to this caller.", visible)), false), nil
	}

	// scoreDiscovery leaves the whole catalogue in lexical order, matched first.
	matched := scoreDiscovery(catalogue, query)
	notRanked := ""
	if ranker := s.discoveryRanker.Load(); ranker != nil {
		candidates := rankCandidates(catalogue, discoveryMaxDecisionChoices)
		ranking, err := ranker.rank(ctx, query, candidates)
		// A caller that gave up while the ranker ran gets its error, whether or
		// not an answer arrived; a usable answer stays cached for the next call.
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if err != nil {
			s.logger.Warn("%s discovery ranker failed, using lexical ranking: %v", codemcp.CodeModeLogPrefix, err)
			notRanked = "it did not return a usable answer"
		} else if selected := rankedByRelevance(candidates, ranking.relevance); len(selected) == 0 {
			// Zero scores must not empty the shortlist: the lexical one stands.
			notRanked = "it found no relevant tool"
		} else {
			header := fmt.Sprintf("# Ranked shortlist for this query (discovery ranker): %d of %d tools visible to this caller were ranked.", len(candidates), visible)
			if ranking.sufficient != nil && *ranking.sufficient < discoveryInsufficientBelow {
				header += "\n# The ranker reports these tools may not cover the request; call listToolFiles without query for the complete listing."
			}
			return createToolResponseMessage(toolCall, s.discoveryShortlist(ctx, bindingLevel, selected, true, limit, header), false), nil
		}
	}

	if len(matched) == 0 {
		return createToolResponseMessage(toolCall, fmt.Sprintf(
			"No tool names or descriptions matched this query among the %d tools visible to this caller. "+
				"Try other words, or call listToolFiles without query for the complete listing.", visible), false), nil
	}
	header := fmt.Sprintf("# Ranked shortlist for this query (lexical match): %d of %d tools visible to this caller matched.", len(matched), visible)
	if notRanked != "" {
		header += "\n# The discovery ranker was not used (" + notRanked + ")."
	}
	return createToolResponseMessage(toolCall, s.discoveryShortlist(ctx, bindingLevel, matched, false, limit, header), false), nil
}

// discoveryShortlist renders up to limit tool files in rank order. At server
// binding several tools share one file, which is listed once with the matching
// tool names. scored annotates each file with its best relevance.
func (s *StarlarkCodeMode) discoveryShortlist(ctx context.Context, bindingLevel schemas.CodeModeBindingLevel, items []discoveryTool, scored bool, limit int, header string) string {
	type file struct {
		path      string
		server    string
		tools     []string
		relevance float64
	}
	files := make([]*file, 0, limit)
	byPath := map[string]*file{}
	for _, item := range items {
		path := item.path
		if bindingLevel == schemas.CodeModeBindingLevelServer {
			path = "servers/" + item.server + ".pyi"
		}
		f, ok := byPath[path]
		if !ok {
			if len(files) == limit {
				continue
			}
			f = &file{path: path, server: item.server, relevance: item.relevance}
			byPath[path] = f
			files = append(files, f)
		}
		f.tools = append(f.tools, item.name)
	}

	var serversWithInstructions []string
	for _, f := range files {
		if slices.Contains(serversWithInstructions, f.server) {
			continue
		}
		if client := s.clientManager.GetClientByName(f.server); client != nil && client.ExecutionConfig != nil &&
			s.clientManager.GetInstructionsForClient(ctx, client.ExecutionConfig.ID) != "" {
			serversWithInstructions = append(serversWithInstructions, f.server)
		}
	}
	slices.Sort(serversWithInstructions)

	lines := []string{
		header,
		"# Not exhaustive: call listToolFiles without query for the complete listing.",
		"# Workflow: listToolFiles -> readToolFile -> (optional) getToolDocs -> executeToolCode",
	}
	if bindingLevel == schemas.CodeModeBindingLevelServer {
		lines = append(lines, "# Read the server .pyi file before executeToolCode to confirm exact tool names and parameters.")
	} else {
		lines = append(lines, "# Call readToolFile before executeToolCode to confirm parameters and return shape.")
	}
	if len(serversWithInstructions) > 0 {
		lines = append(lines, fmt.Sprintf("# Servers with their own usage instructions: %s. Read their .pyi before calling their tools.",
			strings.Join(serversWithInstructions, ", ")))
	}
	lines = append(lines, "")
	for _, f := range files {
		var notes []string
		if bindingLevel == schemas.CodeModeBindingLevelServer {
			tools := f.tools
			if len(tools) > discoveryMaxToolsPerFile {
				tools = append(tools[:discoveryMaxToolsPerFile:discoveryMaxToolsPerFile], fmt.Sprintf("+%d more", len(f.tools)-discoveryMaxToolsPerFile))
			}
			notes = append(notes, "tools: "+strings.Join(tools, ", "))
		}
		if scored {
			notes = append(notes, fmt.Sprintf("relevance=%.2f", f.relevance))
		}
		if len(notes) == 0 {
			lines = append(lines, f.path)
			continue
		}
		lines = append(lines, f.path+"  # "+strings.Join(notes, "; "))
	}
	return strings.Join(lines, "\n")
}
