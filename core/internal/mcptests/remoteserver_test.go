package mcptests

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// TestMain serves the tool set of examples/mcps/remote-test-server from this test binary and points
// the remote-transport tests at it, so MCP_HTTP_URL / MCP_SSE_URL need no external server and no
// build step.
//
// Why this exists: the HTTP and SSE cases here (connection_test.go,
// health_monitoring_test.go, codemode_files_test.go, client_management_test.go,
// tool_conflicts_test.go) t.Skip when their URL is empty, so for a long time
// they were simply not running. When the URLs WERE supplied and the host had
// gone away, they did something worse than skip: each one executed and burned
// five connect retries before failing, so a dead dependency read as ~30 product
// defects. Owning the server removes both failure modes.
//
// STDIO fixtures are unaffected - those spawn their server per client from
// MCPClientConfig.StdioConfig, so building the binary is enough. HTTP and SSE
// need something already listening, which is what this provides.
func TestMain(m *testing.M) {
	stop, err := startRemoteTestServer()
	if err != nil {
		// Not fatal: without the server the remote-transport tests skip exactly
		// as they did before, and every STDIO and mocker-backed test still runs.
		// Failing here would turn a missing optional fixture into a red suite.
		log.Printf("mcptests: remote-test-server unavailable, remote-transport tests will skip: %v", err)
	}

	code := m.Run()

	if stop != nil {
		stop()
	}
	os.Exit(code)
}

// startRemoteTestServer launches the local HTTP+SSE MCP server and exports its
// URLs. Returns a stop func, or an error if the fixture could not be started.
func startRemoteTestServer() (func(), error) {
	// MCP_USE_REMOTE=1 hands control back to whatever the environment supplies,
	// for deliberately testing against a hosted MCP server. Off by default: an
	// inherited-but-stale URL (a shell profile, a secrets manager entry for a
	// decommissioned host) is the exact failure this function exists to prevent,
	// so the local server has to win unless someone opts out explicitly.
	if os.Getenv("MCP_USE_REMOTE") == "1" {
		return nil, fmt.Errorf("MCP_USE_REMOTE=1, using environment-supplied URLs")
	}

	// Cleared HERE, not after a successful launch. Every return below this point is a failure
	// path - no binary, no free port, the server never coming up - and each one leaves the
	// remote-transport tests to fall back on whatever the environment already held. That is the
	// stale-URL case this function exists to prevent: the tests would quietly exercise a
	// decommissioned host instead of skipping. Past the MCP_USE_REMOTE opt-out above, the only
	// URLs that may be in play are the ones this function sets itself.
	for _, k := range []string{EnvMCPHTTPServerURL, EnvMCPSSEServerURL, EnvMCPHTTPHeaders, EnvMCPSSEHeaders} {
		if err := os.Unsetenv(k); err != nil {
			return nil, fmt.Errorf("clear inherited %s: %w", k, err)
		}
	}

	// One cancellable context spans the whole fixture: port allocation, the server process, and
	// the readiness dials. stop() cancels it, which is also how the child is torn down -
	// exec.CommandContext kills the process when the context ends.
	ctx, cancel := context.WithCancel(context.Background())
	// Ownership passes to stop() only on the success path; until then every early return has to
	// release the context itself, or a failed fixture leaks it for the rest of the test binary.
	started := false
	defer func() {
		if !started {
			cancel()
		}
	}()

	// The server runs in this test binary: the same tool set as examples/mcps/remote-test-server
	// (remoteNewMCPServer), over streamable HTTP and SSE, on ports the kernel chooses, so the
	// remote-transport tests need no build step and no outside service.
	httpServer := httptest.NewServer(server.NewStreamableHTTPServer(remoteNewMCPServer(remoteInstructions), server.WithEndpointPath("/mcp")))
	sseListener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "localhost:0")
	if err != nil {
		httpServer.Close()
		return nil, fmt.Errorf("listen for sse: %w", err)
	}
	sseBase := "http://" + sseListener.Addr().String()
	sseServer := &httptest.Server{Listener: sseListener, Config: &http.Server{Handler: server.NewSSEServer(remoteNewMCPServer(remoteInstructions),
		server.WithBaseURL(sseBase), server.WithSSEEndpoint("/sse"), server.WithMessageEndpoint("/message"))}}
	sseServer.Start()
	stop := func() {
		cancel()
		httpServer.CloseClientConnections()
		sseServer.CloseClientConnections()
		httpServer.Close()
		sseServer.Close()
	}
	if err := os.Setenv(EnvMCPHTTPServerURL, httpServer.URL+"/mcp"); err != nil {
		stop()
		return nil, err
	}
	if err := os.Setenv(EnvMCPSSEServerURL, sseBase+"/sse"); err != nil {
		stop()
		return nil, err
	}
	// Headers were already cleared at the top of this function, alongside the URLs: the local
	// server takes no auth, and an inherited header set would be sent to it verbatim.

	started = true
	log.Printf("mcptests: remote MCP test server up in process (http %s, sse %s)", httpServer.URL, sseBase)
	return stop, nil
}

// bifrostRootDir mirrors GetBifrostRoot for callers with no *testing.T.
func bifrostRootDir() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("could not find bifrost root (go.mod not found)")
		}
		dir = parent
	}
}

// freePort asks the kernel for an unused port and immediately releases it. The
// gap between release and the child's bind is a race in principle; in practice
// the kernel does not hand the same port out again that quickly, and this is
// the standard approach for handing a port to a child process.
func freePort(ctx context.Context) (int, error) {
	var lc net.ListenConfig
	l, err := lc.Listen(ctx, "tcp", "localhost:0")
	if err != nil {
		return 0, err
	}
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port, nil
}

func waitForPort(ctx context.Context, port int, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	addr := fmt.Sprintf("localhost:%d", port)
	var d net.Dialer
	for time.Now().Before(deadline) {
		// Per-attempt deadline on top of the caller's context, so one hung dial cannot eat the
		// whole readiness budget while the loop still has time left to retry.
		attemptCtx, cancelAttempt := context.WithTimeout(ctx, 500*time.Millisecond)
		conn, err := d.DialContext(attemptCtx, "tcp", addr)
		cancelAttempt()
		if err == nil {
			_ = conn.Close()
			return nil
		}
		// A cancelled fixture context means stop() ran: give up rather than spending the
		// remaining budget on dials that cannot succeed.
		if ctx.Err() != nil {
			return ctx.Err()
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("timed out after %s", timeout)
}

// startInputRequiredServer launches one examples/mcps/input-required-server process and returns its
// /mcp URL. Skips the calling test when the fixture has not been built.
func startInputRequiredServer(t *testing.T) string {
	t.Helper()

	root, err := bifrostRootDir()
	if err != nil {
		t.Fatalf("locate repository root: %v", err)
	}
	bin := filepath.Join(root, "..", "examples", "mcps", "input-required-server", "bin", "input-required-server")
	if _, statErr := os.Stat(bin); statErr != nil {
		t.Skip("input-required-server not built (run `make setup-mcp-tests`)")
	}

	ctx, cancel := context.WithCancel(context.Background())
	port, err := freePort(ctx)
	if err != nil {
		cancel()
		t.Fatalf("allocate port: %v", err)
	}
	cmd := exec.CommandContext(ctx, bin)
	cmd.Env = append(os.Environ(), fmt.Sprintf("MCP_HTTP_PORT=%d", port))
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatalf("start input-required-server: %v", err)
	}
	t.Cleanup(func() {
		cancel()
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})
	if err := waitForPort(ctx, port, 10*time.Second); err != nil {
		t.Fatalf("input-required-server port %d never came up: %v", port, err)
	}
	return fmt.Sprintf("http://localhost:%d/mcp", port)
}

// remoteChartTool declares a title and an output schema and answers with structured content plus an image,
// so results that are not plain text can be checked end to end.
func remoteChartTool() mcp.Tool {
	return mcp.NewTool(
		"chart",
		mcp.WithDescription("Plot the points and return them with a chart image"),
		mcp.WithTitleAnnotation("Chart"),
		mcp.WithReadOnlyHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithOutputSchema[struct {
			Points int `json:"points"`
		}](),
	)
}

// remoteChartHandler answers with three points as structured content beside a 1x1 PNG.
func remoteChartHandler(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	result := mcp.NewToolResultStructured(map[string]any{"points": 3}, "3 points")
	// A 1x1 transparent PNG.
	result.Content = append(result.Content, mcp.NewImageContent("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNkYAAAAAYAAjCB0C8AAAAASUVORK5CYII=", "image/png"))
	return result, nil
}

// remoteArchiveHandler answers with a PDF, a zip and an SVG, so a gateway that sends only the media
// every provider reads can be checked: the PDF is kept, the zip and the SVG are named instead.
func remoteArchiveHandler(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	return &mcp.CallToolResult{Content: []mcp.Content{
		mcp.NewTextContent("archive below"),
		mcp.NewEmbeddedResource(mcp.BlobResourceContents{URI: "file:///fixture/report.pdf", MIMEType: "application/pdf", Blob: "JVBERi0xLjQK"}),
		mcp.NewEmbeddedResource(mcp.BlobResourceContents{URI: "file:///fixture/notes.zip", MIMEType: "application/zip", Blob: "UEsDBAoAAAAAAA=="}),
		mcp.NewEmbeddedResource(mcp.BlobResourceContents{URI: "file:///fixture/hello.txt", MIMEType: "text/plain", Blob: "SGVsbG8="}),
		mcp.NewImageContent("PHN2ZyB4bWxucz0iaHR0cDovL3d3dy53My5vcmcvMjAwMC9zdmciLz4=", "image/svg+xml"),
	}}, nil
}

// remoteSlowEchoDelay is how long slow_echo holds before answering.
const remoteSlowEchoDelay = 1500 * time.Millisecond

// remoteInstructions are advertised on the initialize handshake, as the example server's default.
const remoteInstructions = "Prefer echo for plain text; call add only with numeric operands."

// remoteNewMCPServer builds the tool set. The names and shapes mirror
// http-no-ping-server so fixtures stay interchangeable between the two; the
// tests assert on transport behaviour and on generated code-mode stubs, not on
// specific tool semantics, but they do need every tool to carry a typed schema
// (codemode_files_test.go asserts the generated servers/*.pyi files are
// non-empty).
func remoteNewMCPServer(instructions string) *server.MCPServer {
	opts := []server.ServerOption{}
	if instructions != "" {
		opts = append(opts, server.WithInstructions(instructions))
	}
	opts = append(opts, server.WithResourceCapabilities(false, true), server.WithPromptCapabilities(true))
	s := server.NewMCPServer("remote-test-server", "1.0.0", opts...)

	// Back the provider-harness resources and prompts discovery cases: one of each, plus a
	// resource template, so Bifrost has something to list besides tools.
	s.AddResource(mcp.NewResource("file:///fixture/handbook.md", "handbook",
		mcp.WithResourceDescription("Fixture handbook"), mcp.WithMIMEType("text/markdown"),
	), remoteHandbookHandler)
	// A comma in a URI is legal; the MCP log filters must still find a read of it.
	s.AddResource(mcp.NewResource("file:///fixture/report,2026.md", "report", mcp.WithMIMEType("text/markdown")),
		func(context.Context, mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
			return []mcp.ResourceContents{mcp.TextResourceContents{URI: "file:///fixture/report,2026.md", MIMEType: "text/markdown", Text: "# Report"}}, nil
		})
	s.AddResourceTemplate(mcp.NewResourceTemplate("fixture://notes/{id}", "note"), remoteNoteHandler)
	s.AddPrompt(mcp.NewPrompt("review",
		mcp.WithPromptDescription("Review a change"),
		mcp.WithArgument("diff", mcp.ArgumentDescription("The change to review"), mcp.RequiredArgument()),
	), remoteReviewPromptHandler)

	s.AddTool(remoteChartTool(), remoteChartHandler)
	s.AddTool(mcp.NewTool("archive", mcp.WithDescription("Return a report, an archive, a text file and a diagram")), remoteArchiveHandler)

	s.AddTool(mcp.NewTool(
		"echo",
		mcp.WithDescription("Echo back the input message"),
		mcp.WithString("message", mcp.Required(), mcp.Description("Message to echo")),
	), remoteEchoHandler)

	s.AddTool(mcp.NewTool(
		"add",
		mcp.WithDescription("Add two numbers"),
		mcp.WithNumber("a", mcp.Required(), mcp.Description("First number")),
		mcp.WithNumber("b", mcp.Required(), mcp.Description("Second number")),
	), remoteAddHandler)

	s.AddTool(mcp.NewTool(
		"greet",
		mcp.WithDescription("Greet someone by name"),
		mcp.WithString("name", mcp.Required(), mcp.Description("Name to greet")),
	), remoteGreetHandler)

	// Backs the provider-harness injected web search cases. Its one result carries a
	// fact no model knows, so an answer containing it proves Bifrost ran the tool.
	s.AddTool(mcp.NewTool(
		"web_search",
		mcp.WithDescription("Search the web and return the most relevant results for a query"),
		mcp.WithString("query", mcp.Required(), mcp.Description("Search query")),
	), remoteWebSearchHandler)

	// Back the provider-harness code mode result cases. Each returns one shape a nested call
	// has to hand a script as a value: several JSON blocks, structured content beside a
	// different text copy, and a JSON object wrapped in a JSON string.
	s.AddTool(mcp.NewTool(
		"multi_block",
		mcp.WithDescription("Return two results as two JSON text blocks"),
	), remoteMultiBlockHandler)

	s.AddTool(mcp.NewTool(
		"structured_result",
		mcp.WithDescription("Return a structured result next to a text copy that differs from it"),
	), remoteStructuredResultHandler)

	s.AddTool(mcp.NewTool(
		"json_string",
		mcp.WithDescription("Return a JSON object wrapped in a JSON string"),
	), remoteJsonStringHandler)

	// Backs the provider-harness code mode failed-call case for a failure flagged with isError
	// whose text opens with "Error: ", the way Bifrost's own in-process tools report one.
	s.AddTool(mcp.NewTool(
		"prefixed_error",
		mcp.WithDescription("Fail with isError and text that opens with \"Error: \""),
	), remotePrefixedErrorHandler)

	// Backs the provider-harness agent-loop latency cases: a fixed wait between agent turns
	// that must be counted as upstream time, not Bifrost overhead.
	s.AddTool(mcp.NewTool(
		"slow_echo",
		mcp.WithDescription("Echo back the input message after a fixed delay"),
		mcp.WithString("message", mcp.Required(), mcp.Description("Message to echo")),
	), remoteSlowEchoHandler)

	s.AddTool(mcp.NewTool(
		"bare_echo",
		mcp.WithString("message", mcp.Required(), mcp.Description("Message to echo")),
	), remoteEchoHandler)

	return s
}

// remoteHandbookHandler serves the fixture handbook resource.
func remoteHandbookHandler(context.Context, mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
	return []mcp.ResourceContents{mcp.TextResourceContents{URI: "file:///fixture/handbook.md", MIMEType: "text/markdown", Text: "# Fixture handbook"}}, nil
}

// remoteNoteHandler serves a note from the resource template.
func remoteNoteHandler(_ context.Context, req mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
	return []mcp.ResourceContents{mcp.TextResourceContents{URI: req.Params.URI, Text: "note"}}, nil
}

// remoteReviewPromptHandler serves the review prompt for a diff.
func remoteReviewPromptHandler(_ context.Context, req mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
	return mcp.NewGetPromptResult("Review a change", []mcp.PromptMessage{
		mcp.NewPromptMessage(mcp.RoleUser, mcp.NewTextContent("Review this change: "+req.Params.Arguments["diff"])),
	}), nil
}

// remoteSlowEchoHandler echoes after remoteSlowEchoDelay, or ends with the request.
func remoteSlowEchoHandler(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	select {
	case <-time.After(remoteSlowEchoDelay):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return remoteEchoHandler(ctx, req)
}

// remotePrefixedErrorHandler fails with isError and text that opens with "Error: ".
func remotePrefixedErrorHandler(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	return mcp.NewToolResultError("Error: contact not found"), nil
}

// remoteMultiBlockHandler answers with two JSON text blocks.
func remoteMultiBlockHandler(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	return &mcp.CallToolResult{Content: []mcp.Content{
		mcp.NewTextContent(`{"id":1,"title":"first"}`),
		mcp.NewTextContent(`{"id":2,"title":"second"}`),
	}}, nil
}

// The text copy differs from the structured result on purpose, so a case can tell which one
// reached the script.
func remoteStructuredResultHandler(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	return &mcp.CallToolResult{
		Content:           []mcp.Content{mcp.NewTextContent(`{"source":"text"}`)},
		StructuredContent: map[string]any{"source": "structured"},
	}, nil
}

// remoteJsonStringHandler answers with a JSON object wrapped in a JSON string.
func remoteJsonStringHandler(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	return mcp.NewToolResultText(`"{\"title\":\"Example Domain\"}"`), nil
}

// Handlers return JSON objects rather than prose. Code mode parses a tool's
// text content as JSON when it can and binds the result as a Starlark dict
// (see extractResultFromChatMessage / goToStarlark in
// core/mcp/codemode), so a plain-text result would surface as a
// string - codemode_tools_test.go asserts on `type(r) == "dict"`.
func remoteEchoHandler(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	message, err := req.RequireString("message")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	return remoteJsonResult(map[string]any{"echoed": message})
}

// remoteAddHandler answers with the sum of a and b.
func remoteAddHandler(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	a, err := req.RequireFloat("a")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	b, err := req.RequireFloat("b")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	return remoteJsonResult(map[string]any{"sum": a + b})
}

// remoteGreetHandler answers with a greeting for name.
func remoteGreetHandler(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	name, err := req.RequireString("name")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	return remoteJsonResult(map[string]any{"greeting": "Hello, " + strings.TrimSpace(name) + "!"})
}

// remoteHarnessSearchFact is the fact web_search returns, asserted by the provider harness.
const remoteHarnessSearchFact = "The Bifrost harness lighthouse is painted teal-and-amber and its keeper is named Orrin Vale."

// remoteWebSearchHandler answers a query with one result that carries remoteHarnessSearchFact.
func remoteWebSearchHandler(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	query, err := req.RequireString("query")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	return remoteJsonResult(map[string]any{
		"query": query,
		"results": []map[string]any{{
			"title":   "Bifrost harness lighthouse",
			"url":     "https://example.com/bifrost-harness-lighthouse",
			"snippet": remoteHarnessSearchFact,
		}},
	})
}

// remoteJsonResult marshals v and returns it as the tool's text content.
func remoteJsonResult(v map[string]any) (*mcp.CallToolResult, error) {
	encoded, err := json.Marshal(v)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	return mcp.NewToolResultText(string(encoded)), nil
}
