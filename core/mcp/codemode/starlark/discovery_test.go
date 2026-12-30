//go:build !tinygo && !wasm

package starlark

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	codemcp "github.com/maximhq/bifrost/core/mcp"
	"github.com/maximhq/bifrost/core/schemas"
)

func discoveryTestTool(name, description string, params ...string) schemas.ChatTool {
	properties := schemas.NewOrderedMap()
	for _, p := range params {
		properties.Set(p, map[string]interface{}{"type": "string", "description": p + " value"})
	}
	return schemas.ChatTool{Function: &schemas.ChatToolFunction{
		Name:        name,
		Description: schemas.Ptr(description),
		Parameters:  &schemas.ToolFunctionParameters{Type: "object", Properties: properties},
	}}
}

// newDiscoveryCodeMode builds a code mode with three code mode servers and one
// server that is connected but not in code mode.
func newDiscoveryCodeMode(level schemas.CodeModeBindingLevel) *StarlarkCodeMode {
	mode := NewStarlarkCodeMode(&codemcp.CodeModeConfig{BindingLevel: level, ToolExecutionTimeout: time.Second}, nil)
	client := func(name string, codeMode bool) *schemas.MCPClientState {
		return &schemas.MCPClientState{Name: name, ExecutionConfig: &schemas.MCPClientConfig{ID: name + "-id", Name: name, IsCodeModeClient: codeMode}}
	}
	mode.clientManager = &testClientManager{
		clients: map[string]*schemas.MCPClientState{
			"github":  client("github", true),
			"slack":   client("slack", true),
			"jira":    client("jira", true),
			"billing": client("billing", false),
		},
		tools: map[string][]schemas.ChatTool{
			"github": {
				discoveryTestTool("search_repos", "Search repositories by keyword", "keyword"),
				discoveryTestTool("create_issue", "Open a new issue in a repository", "repo", "title", "body"),
				discoveryTestTool("list_pull_requests", "List pull requests of a repository", "repo"),
			},
			"slack": {
				discoveryTestTool("send_message", "Post a message to a channel", "channel", "text"),
				discoveryTestTool("search_messages", "Search messages across channels", "query"),
			},
			"jira": {
				discoveryTestTool("create_issue", "Create a ticket in a project", "project", "summary"),
			},
			"billing": {
				discoveryTestTool("create_invoice", "Create an invoice for an issue", "customer"),
			},
		},
		instructions: map[string]string{"slack-id": "Prefer search_messages before send_message."},
	}
	return mode
}

func listToolFiles(t *testing.T, mode *StarlarkCodeMode, args string) string {
	t.Helper()
	msg, err := mode.handleListToolFiles(context.Background(), schemas.ChatAssistantMessageToolCall{
		ID:       schemas.Ptr("call-1"),
		Function: schemas.ChatAssistantMessageToolCallFunction{Name: schemas.Ptr(codemcp.ToolTypeListToolFiles), Arguments: args},
	})
	if err != nil {
		t.Fatalf("listToolFiles(%s) returned error: %v", args, err)
	}
	if msg == nil || msg.Content == nil || msg.Content.ContentStr == nil {
		t.Fatalf("listToolFiles(%s) returned no content", args)
	}
	return *msg.Content.ContentStr
}

// shortlistPaths returns the file lines of a shortlist, in order, without annotations.
func shortlistPaths(text string) []string {
	var paths []string
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(line, "servers/") {
			paths = append(paths, strings.SplitN(line, "  #", 2)[0])
		}
	}
	return paths
}

func TestListToolFilesWithoutQueryKeepsCompleteListing(t *testing.T) {
	for _, level := range []schemas.CodeModeBindingLevel{schemas.CodeModeBindingLevelServer, schemas.CodeModeBindingLevelTool} {
		mode := newDiscoveryCodeMode(level)
		complete, err := mode.handleCompleteToolFiles(context.Background(), schemas.ChatAssistantMessageToolCall{ID: schemas.Ptr("call-1")})
		if err != nil {
			t.Fatal(err)
		}
		want := *complete.Content.ContentStr
		for _, args := range []string{"", "{}", "null", `{"query":""}`, `{"query":"   "}`, `{"limit":3}`, `{"query":null}`,
			// limit is ignored, not validated, without a query.
			`{"limit":0}`, `{"limit":99}`, `{"limit":"x"}`, `{"query":"","limit":0}`, `{"query":" ","limit":2.5}`,
			// A blank query over the length cap is still blank.
			`{"query":"` + strings.Repeat(" ", discoveryMaxQueryRunes+1) + `","limit":0}`} {
			if got := listToolFiles(t, mode, args); got != want {
				t.Fatalf("%s binding, args %q: listing changed\nwant:\n%s\ngot:\n%s", level, args, want, got)
			}
		}
		if strings.Contains(want, "billing") {
			t.Fatalf("complete listing shows a non code mode server:\n%s", want)
		}
	}
}

func TestListToolFilesToolDeclaresQueryAndLimit(t *testing.T) {
	tool := newDiscoveryCodeMode(schemas.CodeModeBindingLevelTool).createListToolFilesTool()
	params := tool.Function.Parameters
	if len(params.Required) != 0 {
		t.Fatalf("listToolFiles must not require arguments, got %v", params.Required)
	}
	if keys := params.Properties.Keys(); len(keys) != 2 || keys[0] != "query" || keys[1] != "limit" {
		t.Fatalf("expected query and limit properties, got %v", keys)
	}
	limit, _ := params.Properties.Get("limit")
	spec := limit.(map[string]interface{})
	if spec["minimum"] != 1 || spec["maximum"] != discoveryMaxLimit {
		t.Fatalf("unexpected limit bounds %v", spec)
	}
}

func TestListToolFilesLexicalRanking(t *testing.T) {
	mode := newDiscoveryCodeMode(schemas.CodeModeBindingLevelTool)
	out := listToolFiles(t, mode, `{"query":"create an issue"}`)
	paths := shortlistPaths(out)
	want := []string{"servers/github/create_issue.pyi", "servers/jira/create_issue.pyi"}
	if len(paths) < 2 || paths[0] != want[0] || paths[1] != want[1] {
		t.Fatalf("expected %v first, got %v\n%s", want, paths, out)
	}
	if !strings.Contains(out, "lexical match") || !strings.Contains(out, "without query for the complete listing") {
		t.Fatalf("shortlist header missing:\n%s", out)
	}
	if strings.Contains(out, "billing") {
		t.Fatalf("shortlist shows a tool the caller cannot list:\n%s", out)
	}

	// Description and parameter words count, below name words.
	out = listToolFiles(t, mode, `{"query":"post to a channel"}`)
	if paths := shortlistPaths(out); len(paths) == 0 || paths[0] != "servers/slack/send_message.pyi" {
		t.Fatalf("expected send_message first, got %v\n%s", paths, out)
	}
	if !strings.Contains(out, "Servers with their own usage instructions: slack") {
		t.Fatalf("expected instructions pointer for slack:\n%s", out)
	}

	// Naming a tool outright returns just that tool.
	out = listToolFiles(t, mode, `{"query":"jira.create_issue"}`)
	if paths := shortlistPaths(out); len(paths) != 1 || paths[0] != "servers/jira/create_issue.pyi" {
		t.Fatalf("expected exact match, got %v\n%s", paths, out)
	}

	out = listToolFiles(t, mode, `{"query":"zzz qqq"}`)
	if len(shortlistPaths(out)) != 0 || !strings.Contains(out, "No tool names or descriptions matched") {
		t.Fatalf("expected no match message:\n%s", out)
	}
}

func TestListToolFilesExplicitReferenceNeedsNameBoundary(t *testing.T) {
	mode := newDiscoveryCodeMode(schemas.CodeModeBindingLevelTool)
	manager := mode.clientManager.(*testClientManager)
	manager.tools["slack"] = append(manager.tools["slack"], discoveryTestTool("search", ""), discoveryTestTool("search_a", ""))
	out := listToolFiles(t, mode, `{"query":"use slack.search_a","limit":1}`)
	if paths := shortlistPaths(out); len(paths) != 1 || paths[0] != "servers/slack/search_a.pyi" {
		t.Fatalf("expected the tool named in full, got %v\n%s", paths, out)
	}
	out = listToolFiles(t, mode, `{"query":"use slack.search, then reply","limit":1}`)
	if paths := shortlistPaths(out); len(paths) != 1 || paths[0] != "servers/slack/search.pyi" {
		t.Fatalf("expected the shorter tool when it is the one named, got %v\n%s", paths, out)
	}
}

// A server that runs in code mode only on its own /mcp/<slug> is ranked there,
// as the complete listing shows it there.
func TestListToolFilesRankedFollowsServerTypeOnSlug(t *testing.T) {
	mode := newDiscoveryCodeMode(schemas.CodeModeBindingLevelTool)
	manager := mode.clientManager.(*testClientManager)
	manager.clients["direct"] = &schemas.MCPClientState{
		Name:            "direct",
		ExecutionConfig: &schemas.MCPClientConfig{ID: "direct-id", Name: "direct", ServerTypeOnSlug: schemas.MCPServerTypeOnSlugEnabled},
	}
	manager.tools["direct"] = []schemas.ChatTool{discoveryTestTool("ping_host", "Ping a host")}
	list := func(ctx context.Context) string {
		msg, err := mode.handleListToolFiles(ctx, schemas.ChatAssistantMessageToolCall{
			ID:       schemas.Ptr("call-1"),
			Function: schemas.ChatAssistantMessageToolCallFunction{Arguments: `{"query":"ping host"}`},
		})
		if err != nil {
			t.Fatal(err)
		}
		return *msg.Content.ContentStr
	}
	onSlug := context.WithValue(context.Background(), schemas.BifrostContextKeyMCPGatewayClient, "direct")
	if out := list(onSlug); !strings.Contains(out, "servers/direct/ping_host.pyi") {
		t.Fatalf("expected the slug's own code mode server to be ranked:\n%s", out)
	}
	if out := list(context.Background()); strings.Contains(out, "servers/direct/") {
		t.Fatalf("a direct server must not be ranked on /mcp:\n%s", out)
	}
}

func TestListToolFilesServerBindingGroupsTools(t *testing.T) {
	mode := newDiscoveryCodeMode(schemas.CodeModeBindingLevelServer)
	out := listToolFiles(t, mode, `{"query":"search"}`)
	paths := shortlistPaths(out)
	if len(paths) != 2 {
		t.Fatalf("expected one file per server, got %v\n%s", paths, out)
	}
	if !strings.Contains(out, "servers/github.pyi  # tools: search_repos") || !strings.Contains(out, "servers/slack.pyi  # tools: search_messages") {
		t.Fatalf("expected server files annotated with matching tools:\n%s", out)
	}
}

func TestListToolFilesServerBindingCapsToolNames(t *testing.T) {
	mode := newDiscoveryCodeMode(schemas.CodeModeBindingLevelServer)
	manager := mode.clientManager.(*testClientManager)
	for i := range discoveryMaxToolsPerFile + 4 {
		manager.tools["github"] = append(manager.tools["github"], discoveryTestTool(fmt.Sprintf("report_%02d", i), "Build a report"))
	}
	out := listToolFiles(t, mode, `{"query":"report"}`)
	var line string
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, "servers/github.pyi") {
			line = l
		}
	}
	if strings.Count(line, "report_") != discoveryMaxToolsPerFile || !strings.Contains(line, ", +4 more") {
		t.Fatalf("expected %d tool names and a +4 more summary, got %q\n%s", discoveryMaxToolsPerFile, line, out)
	}
}

func TestListToolFilesLimitBounds(t *testing.T) {
	mode := newDiscoveryCodeMode(schemas.CodeModeBindingLevelTool)
	call := func(args string) error {
		_, err := mode.handleListToolFiles(context.Background(), schemas.ChatAssistantMessageToolCall{
			ID:       schemas.Ptr("call-1"),
			Function: schemas.ChatAssistantMessageToolCallFunction{Arguments: args},
		})
		return err
	}
	for _, args := range []string{
		`{"query":"issue","limit":0}`,
		`{"query":"issue","limit":21}`,
		`{"query":"issue","limit":2.5}`,
		`{"query":"issue","limit":"3"}`,
		`{"query":"issue","limit":-1}`,
		`{"query":7}`,
		`{"query":"` + strings.Repeat("a", discoveryMaxQueryRunes+1) + `"}`,
		`{not json`,
	} {
		if err := call(args); err == nil {
			t.Fatalf("expected %s to be rejected", args)
		}
	}
	if paths := shortlistPaths(listToolFiles(t, mode, `{"query":"issue repository","limit":1}`)); len(paths) != 1 {
		t.Fatalf("limit 1 returned %v", paths)
	}
	if paths := shortlistPaths(listToolFiles(t, mode, `{"query":"issue repository","limit":20}`)); len(paths) < 2 {
		t.Fatalf("limit 20 returned %v", paths)
	}

	// Default limit is 8, over a fleet bigger than that.
	tools := make([]schemas.ChatTool, 0, 30)
	for i := range 30 {
		tools = append(tools, discoveryTestTool(fmt.Sprintf("report_%02d", i), "Build a report"))
	}
	mode.clientManager.(*testClientManager).tools["reports"] = tools
	mode.clientManager.(*testClientManager).clients["reports"] = &schemas.MCPClientState{Name: "reports", ExecutionConfig: &schemas.MCPClientConfig{ID: "reports-id", Name: "reports", IsCodeModeClient: true}}
	if paths := shortlistPaths(listToolFiles(t, mode, `{"query":"report"}`)); len(paths) != discoveryDefaultLimit {
		t.Fatalf("default limit returned %d files: %v", len(paths), paths)
	}
}

// Colliding tools are shortlisted under distinct files, each of which
// readToolFile resolves to the tool it was listed for, whichever of the two
// is listed first.
func TestListToolFilesCollidingToolsReadTheirOwnFiles(t *testing.T) {
	mode := newDiscoveryCodeMode(schemas.CodeModeBindingLevelTool)
	manager := mode.clientManager.(*testClientManager)
	manager.clients["crm"] = &schemas.MCPClientState{Name: "crm", ExecutionConfig: &schemas.MCPClientConfig{ID: "crm-id", Name: "crm", IsCodeModeClient: true}}
	byID := discoveryTestTool("get_user", "Look up a user record", "id")
	byEmail := discoveryTestTool("get-user", "Fetch a user by email", "email")
	for _, tools := range [][]schemas.ChatTool{{byID, byEmail}, {byEmail, byID}} {
		manager.tools["crm"] = tools
		out := listToolFiles(t, mode, `{"query":"get user"}`)
		paths := shortlistPaths(out)
		if len(paths) != 2 || paths[0] == paths[1] {
			t.Fatalf("expected one distinct file per colliding tool, got %v\n%s", paths, out)
		}
		seen := map[string]bool{}
		for _, path := range paths {
			stub := readFileContent(t, mode, path)
			for _, description := range []string{"Look up a user record", "Fetch a user by email"} {
				if strings.Contains(stub, description) {
					if seen[description] {
						t.Fatalf("%s reads a tool another file already reads:\n%s", path, stub)
					}
					seen[description] = true
				}
			}
		}
		if len(seen) != 2 {
			t.Fatalf("the shortlisted files do not read both tools: %v\n%s", paths, out)
		}
	}
}

// A reference that names one tool exactly wins over another tool that only
// matches when case is ignored. Case is ignored as file lookup ignores it, by
// lowercasing: ſ (U+017F) does not stand for s, as EqualFold would have it.
// A reference resolves as readToolFile and executeToolCode resolve it: the
// server named in the query's case first, then the tool within that server,
// an identifier the sandbox binds (crm.GetUser calls GetUser, listed as
// getuser_2) before a callable name with case ignored.
func TestListToolFilesExactReferencePrefersExactCase(t *testing.T) {
	mode := newDiscoveryCodeMode(schemas.CodeModeBindingLevelTool)
	manager := mode.clientManager.(*testClientManager)
	for _, name := range []string{"crm", "CRM"} {
		manager.clients[name] = &schemas.MCPClientState{Name: name, ExecutionConfig: &schemas.MCPClientConfig{ID: name + "-id", Name: name, IsCodeModeClient: true}}
	}
	manager.tools["CRM"] = []schemas.ChatTool{discoveryTestTool("lookup", "Look up a user record", "id")}
	manager.tools["crm"] = []schemas.ChatTool{
		discoveryTestTool("lookup", "Fetch a user by email", "email"),
		discoveryTestTool("GetUser", "Look up a user record", "id"),
		discoveryTestTool("getuser", "Fetch a user by email", "email"),
		discoveryTestTool("search", "Search users", "q"),
		discoveryTestTool("ſearch", "Search accounts", "q"),
	}
	for query, want := range map[string]string{
		"servers/crm/lookup.pyi":  "servers/crm/lookup.pyi",
		"servers/CRM/lookup.pyi":  "servers/CRM/lookup.pyi",
		"crm.lookup":              "servers/crm/lookup.pyi",
		"CRM.lookup":              "servers/CRM/lookup.pyi",
		"servers/crm/getuser.pyi": "servers/crm/getuser.pyi",
		"crm.ſEARCH":              "servers/crm/ſearch.pyi",
		"crm.SEARCH":              "servers/crm/search.pyi",
		"crm.GetUser":             "servers/crm/getuser_2.pyi",
		"crm.getuser":             "servers/crm/getuser.pyi",
		"crm.getuser_2":           "servers/crm/getuser_2.pyi",
		"crm.LOOKUP":              "servers/crm/lookup.pyi",
		"CRM.LOOKUP":              "servers/CRM/lookup.pyi",
		"servers/crm/LOOKUP.pyi":  "servers/crm/lookup.pyi",
		"SERVERS/CRM/LOOKUP.pyi":  "servers/CRM/lookup.pyi",
	} {
		out := listToolFiles(t, mode, fmt.Sprintf(`{"query":%q}`, query))
		if paths := shortlistPaths(out); len(paths) != 1 || paths[0] != want {
			t.Fatalf("query %q: expected %s, got %v\n%s", query, want, paths, out)
		}
	}

	// CRM is the server these name and it has no such tool, so crm's is not an
	// exact match: the query is ranked instead.
	for _, query := range []string{"CRM.GetUser", "servers/CRM/getuser.pyi"} {
		if out := listToolFiles(t, mode, fmt.Sprintf(`{"query":%q}`, query)); !strings.Contains(out, "# Ranked shortlist for this query") {
			t.Fatalf("query %q: expected a ranked shortlist, got\n%s", query, out)
		}
	}
}

// A dotted reference names the longest server it can, whatever its case, and
// only that server's tools: a.b.c is c on a.B, not b.c on a, as in readToolFile.
func TestListToolFilesExactReferencePrefersLongestServer(t *testing.T) {
	mode := newDiscoveryCodeMode(schemas.CodeModeBindingLevelTool)
	manager := mode.clientManager.(*testClientManager)
	for _, name := range []string{"a", "a.B"} {
		manager.clients[name] = &schemas.MCPClientState{Name: name, ExecutionConfig: &schemas.MCPClientConfig{ID: name + "-id", Name: name, IsCodeModeClient: true}}
	}
	manager.tools["a"] = []schemas.ChatTool{discoveryTestTool("b.c", "Archive an entry"), discoveryTestTool("b.d", "Rename an entry")}
	manager.tools["a.B"] = []schemas.ChatTool{discoveryTestTool("c", "Merge an entry")}

	for _, query := range []string{"a.b.c", "a.B.c", "A.B.C"} {
		out := listToolFiles(t, mode, fmt.Sprintf(`{"query":%q}`, query))
		if paths := shortlistPaths(out); len(paths) != 1 || paths[0] != "servers/a.B/c.pyi" {
			t.Fatalf("query %q: expected servers/a.B/c.pyi, got %v\n%s", query, paths, out)
		}
		if stub := readFileContent(t, mode, query); !strings.Contains(stub, "Merge an entry") {
			t.Fatalf("readToolFile %q does not read the shortlisted tool:\n%s", query, stub)
		}
	}
	if out := listToolFiles(t, mode, `{"query":"a.b.d"}`); strings.Contains(out, "# Exact match") {
		t.Fatalf("a.b.d names a.B, which has no tool d, got\n%s", out)
	}
}

// A call without arguments, in each form the callers send, costs the complete
// listing nothing.
func TestListToolFilesNoArgumentsDoNotAllocate(t *testing.T) {
	for _, args := range []string{"", "{}", "null"} {
		if allocs := testing.AllocsPerRun(100, func() {
			if query, _, err := parseListToolFilesArgs(args); query != "" || err != nil {
				t.Fatalf("arguments %q: query %q, error %v", args, query, err)
			}
		}); allocs != 0 {
			t.Fatalf("arguments %q: %v allocations", args, allocs)
		}
	}
}

// BenchmarkListToolFiles measures listToolFiles on a large catalogue (40 code
// mode servers of 25 tools each): the complete listing, and a ranked lexical
// shortlist, which walks and scores every visible tool.
func BenchmarkListToolFiles(b *testing.B) {
	mode := newDiscoveryCodeMode(schemas.CodeModeBindingLevelTool)
	manager := mode.clientManager.(*testClientManager)
	for s := range 40 {
		server := fmt.Sprintf("server%02d", s)
		manager.clients[server] = &schemas.MCPClientState{Name: server, ExecutionConfig: &schemas.MCPClientConfig{ID: server + "-id", Name: server, IsCodeModeClient: true}}
		for i := range 25 {
			manager.tools[server] = append(manager.tools[server], discoveryTestTool(fmt.Sprintf("tool_%02d", i), fmt.Sprintf("Read and update record kind %d of %s", i, server), "id", "filter", "limit"))
		}
	}
	for _, bc := range []struct{ name, args string }{
		{"complete", `{}`},
		{"ranked", `{"query":"update record kind 7 of server12"}`},
	} {
		b.Run(bc.name, func(b *testing.B) {
			call := schemas.ChatAssistantMessageToolCall{
				ID:       schemas.Ptr("call-bench"),
				Function: schemas.ChatAssistantMessageToolCallFunction{Name: schemas.Ptr(codemcp.ToolTypeListToolFiles), Arguments: bc.args},
			}
			b.ReportAllocs()
			for b.Loop() {
				if _, err := mode.handleListToolFiles(context.Background(), call); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
