package chaosmock

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// Server is one virtual MCP server. A fleet hosts many, each independently
// mutable, so a single test process can hold a healthy server next to a
// failing one and prove that a client's handling of the second did not disturb
// the first.
//
// Nothing here touches HTTP. This layer decides what a well-formed JSON-RPC
// exchange should answer given the current tool set, auth and faults; the
// transport layers decide whether a well-formed answer is what actually goes
// on the wire. Splitting it that way is what lets the same protocol behaviour
// be served over streamable HTTP, legacy SSE and stdio without three copies.
type Server struct {
	name     string
	tools    *toolSet
	faults   *faultState
	auth     *authState
	sessions *sessionStore
	counters *Counters
	streams  *streamRegistry
	oauth    *oauthState
	sigv4    *sigv4State
	rest     *restSurface
	llm      *llmSurface
	prompts  *promptSurface
	versions *versionState
	gates    *gateSet

	// version is reported in serverInfo. Scenarios that restart a server with
	// changed behaviour bump it so a client's own logs distinguish the two.
	version string

	// mu guards the fields below, which the control API writes while
	// requests read them.
	mu sync.Mutex

	// instructions is served in the initialize result, empty for none.
	instructions string

	// identityInstructions replaces instructions for one caller.
	identityInstructions map[string]string

	// stdioPID is the process id of the child currently bridging this server
	// over stdin and stdout, when one has registered. It exists so a scenario
	// can kill that process, which is the fault this transport has and the
	// others do not, and which nothing else can inject: the child is spawned
	// by the system under test, not by the fleet.
	stdioPID int

	// stdioEnv is the environment that child registered, already filtered to
	// the variables it may share. See bridgeEnv.
	stdioEnv map[string]string
}

// NewServer creates a healthy virtual server with no tools and no auth.
func NewServer(name string) *Server {
	return &Server{
		name:     name,
		tools:    newToolSet(),
		faults:   newFaultState(),
		auth:     newAuthState(),
		sessions: newSessionStore(),
		counters: newCounters(),
		streams:  newStreamRegistry(),
		oauth:    newOAuthState(),
		sigv4:    &sigv4State{},
		rest:     &restSurface{},
		llm:      newLLMSurface(),
		prompts:  &promptSurface{},
		versions: newVersionState(),
		gates:    newGateSet(),
		version:  "1.0.0",
	}
}

// Name returns the server's fleet-unique name.
func (s *Server) Name() string { return s.name }

// Tools exposes the mutable tool set for direct manipulation from a test that
// would rather call Go than the control API.
func (s *Server) Tools() *toolSet { return s.tools }

// Counters exposes the served-side ground truth.
func (s *Server) Counters() *Counters { return s.counters }

// SetFaults replaces the fault set wholesale.
func (s *Server) SetFaults(f Faults) { s.faults.set(f) }

// UpdateFaults mutates the fault set under its lock.
func (s *Server) UpdateFaults(fn func(*Faults)) { s.faults.update(fn) }

// Faults returns the current fault set without consuming one-shot state.
func (s *Server) Faults() Faults { return s.faults.peek() }

// ClearFaults returns the server to healthy.
func (s *Server) ClearFaults() { s.faults.clear() }

// SetAuth replaces the auth requirements. OAuth clients in the configuration
// are registered with the authorization server, which keeps the clients and
// grants it already has.
func (s *Server) SetAuth(a Auth) {
	s.auth.set(a)
	if a.OAuth != nil {
		for _, c := range a.OAuth.Clients {
			s.oauth.addClient(c)
		}
	}
}

// Auth returns the current auth requirements.
func (s *Server) Auth() Auth { return s.auth.get() }

// RevokeToken drops one bearer token, leaving the rest working.
func (s *Server) RevokeToken(token string) bool { return s.auth.revoke(token) }

// GrantToken adds or replaces one bearer token.
func (s *Server) GrantToken(token, identity string) { s.auth.grant(token, identity) }

// KillSessions invalidates every live session without touching the transport.
func (s *Server) KillSessions() int { return s.sessions.killAll() }

// SessionCount reports how many sessions are live, which is the cheapest
// signal that a client is re-initializing more than it should.
func (s *Server) SessionCount() int { return s.sessions.count() }

// NotifyToolListChanged pushes the tool-list-changed notification to every
// open server-to-client stream and reports how many accepted it. Zero is a
// result, not a failure: a client that opened no listening channel cannot be
// told, and proving that is often the point.
func (s *Server) NotifyToolListChanged() int {
	payload, err := json.Marshal(newNotification(NotificationToolListChanged, struct{}{}))
	if err != nil {
		return 0
	}
	return s.streams.broadcast(payload)
}

// ReleaseGates removes every gate, letting through whatever they hold. The
// fleet calls it before it stops or replaces a server, so no held request
// outlives the server it was waiting on.
func (s *Server) ReleaseGates() { _ = s.gates.remove("") }

// DropStreams closes every open server-to-client stream without touching
// sessions or the listener. A client sees its stream end while its session
// stays valid, which is the shape of a proxy reaping an idle connection.
func (s *Server) DropStreams() int { return s.streams.closeAll() }

// OpenStreams reports how many server-to-client streams are currently held.
func (s *Server) OpenStreams() int { return s.streams.count() }

// SetInstructions replaces the instructions served in the initialize result.
// Empty removes them. Clients read them during the handshake, so a change
// reaches only clients that initialize afterwards.
func (s *Server) SetInstructions(text string) {
	s.mu.Lock()
	s.instructions = text
	s.mu.Unlock()
}

// Instructions returns the instructions served in the initialize result.
func (s *Server) Instructions() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.instructions
}

// SetIdentityInstructions gives one identity instructions of its own, served
// in place of the server-wide text when that identity initializes.
func (s *Server) SetIdentityInstructions(identity, text string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.identityInstructions == nil {
		s.identityInstructions = map[string]string{}
	}
	s.identityInstructions[identity] = text
}

// ClearIdentityInstructions returns one identity to the server-wide text,
// reporting whether it had instructions of its own.
func (s *Server) ClearIdentityInstructions(identity string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.identityInstructions[identity]; !ok {
		return false
	}
	delete(s.identityInstructions, identity)
	return true
}

// IdentityInstructions returns a copy of every identity's own instructions,
// nil when there are none.
func (s *Server) IdentityInstructions() map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.identityInstructions) == 0 {
		return nil
	}
	out := make(map[string]string, len(s.identityInstructions))
	for identity, text := range s.identityInstructions {
		out[identity] = text
	}
	return out
}

// instructionsFor is what identity's initialize result carries: its own
// instructions, else the server-wide text.
func (s *Server) instructionsFor(identity string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if text, ok := s.identityInstructions[identity]; ok && identity != "" {
		return text
	}
	return s.instructions
}

// RegisterStdio records the child process bridging this server over stdio and
// the environment it shares. A later registration replaces both, which is what
// a respawned child produces.
func (s *Server) RegisterStdio(pid int, env map[string]string) {
	s.mu.Lock()
	s.stdioPID = pid
	s.stdioEnv = env
	s.mu.Unlock()
}

// StdioPID reports the registered child process id, or 0 when none has
// registered. A scenario reads it to tell "the subprocess is gone" apart from
// "the subprocess never started".
func (s *Server) StdioPID() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stdioPID
}

// StdioEnv returns a copy of the environment the bridging child registered, or
// nil when none has.
func (s *Server) StdioEnv() map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stdioEnv == nil {
		return nil
	}
	out := make(map[string]string, len(s.stdioEnv))
	for k, v := range s.stdioEnv {
		out[k] = v
	}
	return out
}

// KillStdio kills the registered child process, reproducing an upstream server
// that dies without warning. The registration is cleared either way: a pid
// that could not be signalled is not one worth trying again, and leaving it
// would make a later respawn look like it had already registered.
func (s *Server) KillStdio() error {
	s.mu.Lock()
	pid := s.stdioPID
	s.stdioPID = 0
	s.stdioEnv = nil
	s.mu.Unlock()

	if pid == 0 {
		return fmt.Errorf("no stdio process is registered for %q", s.name)
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		return fmt.Errorf("could not find pid %d: %w", pid, err)
	}
	if err := proc.Kill(); err != nil {
		return fmt.Errorf("could not kill pid %d: %w", pid, err)
	}
	return nil
}

// initializeResult is the payload of a successful initialize.
type initializeResult struct {
	ProtocolVersion string       `json:"protocolVersion"`
	Capabilities    capabilities `json:"capabilities"`
	ServerInfo      serverInfo   `json:"serverInfo"`
	Instructions    string       `json:"instructions,omitempty"`
}

type capabilities struct {
	Tools       *toolsCapability `json:"tools,omitempty"`
	Prompts     *struct{}        `json:"prompts,omitempty"`
	Resources   *struct{}        `json:"resources,omitempty"`
	Completions *struct{}        `json:"completions,omitempty"`
}

// toolsCapability advertises listChanged. The mock sets it true because it can
// genuinely emit the notification on any open channel; whether a client acts on
// that is one of the things worth finding out.
type toolsCapability struct {
	ListChanged bool `json:"listChanged"`
}

type serverInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type initializeParams struct {
	ProtocolVersion string `json:"protocolVersion"`
	ClientInfo      struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	} `json:"clientInfo"`
}

type toolsListResult struct {
	Tools []wireTool `json:"tools"`
}

type callParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
	Meta      struct {
		ProgressToken json.RawMessage `json:"progressToken,omitempty"`
	} `json:"_meta"`
}

type contentBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type callResult struct {
	Content           []contentBlock  `json:"content"`
	StructuredContent json.RawMessage `json:"structuredContent,omitempty"`
	IsError           bool            `json:"isError,omitempty"`
}

// handleResult is what the protocol layer hands back to a transport. Most
// exchanges produce Response. The other fields describe outcomes a JSON-RPC
// response cannot express, which the transport must render itself.
type handleResult struct {
	// Response is the message to send, or nil for a notification that needs
	// no reply.
	Response *response
	// NewSession is set when initialize issued one, so the transport can put
	// the id on the response headers.
	NewSession *Session
	// HTTPStatus, when non-zero, tells the transport to abandon JSON-RPC and
	// answer with this bare status instead, with Message as the body. An
	// err_kind http failure on a tool call takes this path.
	HTTPStatus int
	Message    string
	// Malformed tells the transport to write a body that is not valid
	// JSON-RPC, to exercise a client's decoder rather than its error handling.
	Malformed bool
	// Notifications are sent, in order, on the request's own stream ahead of Response.
	Notifications [][]byte
	ProgressTool  string // the tool Notifications report progress on, counted once they are sent
}

// Handle runs one JSON-RPC message against the server's current state. It is
// transport-agnostic: sessionID, identity and the fault set f are resolved by
// the caller, since only the transport knows where the first two came from and
// which faults it has already answered with.
//
// f is resolved once per request, so a control-API write landing mid-call
// cannot change how this exchange finishes. A request that started against a
// healthy server completes against a healthy server.
func (s *Server) Handle(req *request, sessionID, identity string, f Faults) handleResult {
	return s.HandleWithHeaders(req, sessionID, identity, f, nil)
}

// HandleWithHeaders runs one JSON-RPC message like Handle, carrying the HTTP
// request headers so tools with ReplyHeaders enabled can echo them.
func (s *Server) HandleWithHeaders(req *request, sessionID, identity string, f Faults, headers http.Header) handleResult {
	// Hang before anything else. A client's own timeout is what should cut
	// this short, and putting the sleep first means even a method that would
	// have failed still takes the full time, which is what a wedged upstream
	// looks like.
	s.wait(f)

	switch req.Method {
	case MethodInitialize:
		return s.handleInitialize(req, sessionID, identity, f)
	case MethodInitialized:
		// A notification. Nothing to answer, but it is counted above so a test
		// can assert the handshake completed rather than merely started.
		return handleResult{}
	case MethodPing:
		return s.handlePing(req, f)
	case MethodToolsList:
		return s.handleToolsList(req, identity, f)
	case MethodToolsCall:
		return s.handleToolsCall(req, identity, f, headers)
	case MethodPromptsList:
		return s.handlePromptsList(req, identity, f)
	case MethodPromptsGet:
		return s.handlePromptsGet(req, identity)
	case MethodResourcesList:
		return s.handleResourcesList(req, identity, f)
	case MethodResourceTemplatesList:
		return s.handleResourceTemplatesList(req, identity, f)
	case MethodResourcesRead:
		return s.handleResourcesRead(req, identity)
	case MethodCompletionComplete:
		return s.handleCompletionComplete(req, identity)
	default:
		return handleResult{Response: newError(req.ID, CodeMethodNotFound,
			fmt.Sprintf("method %q is not supported by chaosmock", req.Method))}
	}
}

// wait sleeps for the hang and latency faults in f, before a request is answered.
func (s *Server) wait(f Faults) {
	if d := time.Duration(f.Hang); d > 0 {
		time.Sleep(d)
	}
	if d := s.faults.delay(f); d > 0 {
		time.Sleep(d)
	}
}

// handleInitialize answers initialize: it negotiates a version from the ones the server speaks,
// opens or reuses the caller's session, and records the handshake.
func (s *Server) handleInitialize(req *request, sessionID, identity string, f Faults) handleResult {
	if f.InitFail {
		s.counters.faulted()
		return handleResult{Response: newError(req.ID, CodeInternalError, f.text("initialize failed (injected)"))}
	}

	var params initializeParams
	if len(req.Params) > 0 {
		// A malformed params block is the client's problem to hear about, not
		// grounds for the mock to fail the handshake: MCP permits initialize
		// with an unrecognized shape, and the version negotiation below
		// already handles a missing version.
		_ = json.Unmarshal(req.Params, &params)
	}

	version := s.versions.negotiateLegacy(params.ProtocolVersion)
	if f.BadVersion != "" {
		// Deliberately answer with a version the client did not ask for and
		// may not support, which is the one thing a strict client must reject.
		version = f.BadVersion
		s.counters.faulted()
	}
	if version == "" {
		// A server set to speak only the sessionless core has no initialize to offer.
		return handleResult{Response: unsupportedVersion(req.ID, params.ProtocolVersion, s.versions.list())}
	}

	// A session the caller already holds is reused rather than replaced. The
	// two transports arrive here differently: under streamable HTTP initialize
	// is what mints the session, while under the legacy transport the stream
	// itself is the session and already exists by the time initialize is sent.
	// Minting unconditionally would double-count the second case and leave the
	// client addressing a session the server no longer routes its responses to.
	sess, existing := s.sessions.get(sessionID)
	if existing {
		s.sessions.negotiated(sess.ID, version)
	} else {
		sess = s.sessions.create(identity, version)
		s.counters.session()
	}
	s.counters.initialize()
	s.counters.handshake(Handshake{Method: MethodInitialize, Requested: params.ProtocolVersion, Negotiated: version})

	result := initializeResult{
		ProtocolVersion: version,
		Capabilities:    s.capabilities(),
		ServerInfo:      serverInfo{Name: s.name, Version: s.version},
		Instructions:    s.instructionsFor(identity),
	}
	return handleResult{Response: newResult(req.ID, result), NewSession: sess}
}

// capabilities is what the server advertises in initialize and server/discover. Prompts, resources
// and completion are advertised only once a scenario sets some, so a server without them keeps
// the handshake every other scenario expects.
func (s *Server) capabilities() capabilities {
	caps := capabilities{Tools: &toolsCapability{ListChanged: true}}
	if hasPrompts, hasResources := s.prompts.offers(); hasPrompts || hasResources {
		if hasPrompts {
			caps.Prompts = &struct{}{}
			caps.Completions = &struct{}{}
		}
		if hasResources {
			caps.Resources = &struct{}{}
		}
	}
	return caps
}

// handlePing answers ping, or fails it as the no_ping and ping_fail faults ask.
func (s *Server) handlePing(req *request, f Faults) handleResult {
	s.counters.ping()
	switch {
	case f.NoPing:
		// A server that never implemented ping. Distinct from PingFail: a
		// client should treat this as "cannot ping here" and fall back to
		// another liveness signal, not as a failure.
		s.counters.faulted()
		return handleResult{Response: newError(req.ID, CodeMethodNotFound, "ping is not supported")}
	case f.PingFail:
		s.counters.faulted()
		return handleResult{Response: newError(req.ID, CodeInternalError, f.text("ping failed (injected)"))}
	}
	return handleResult{Response: newResult(req.ID, struct{}{})}
}

// handleToolsList answers tools/list with the tools the caller's identity sees, unless a fault fails it.
func (s *Server) handleToolsList(req *request, identity string, f Faults) handleResult {
	s.counters.toolsList()
	if res, failed := s.listFault(req, f); failed {
		return res
	}
	tools := s.tools.List(identity)
	wire := make([]wireTool, len(tools))
	for i, t := range tools {
		wire[i] = t.wire()
	}
	return handleResult{Response: newResult(req.ID, toolsListResult{Tools: wire})}
}

// handleToolsCall runs one tool call against the tool set, applying the tool's scripted reply and faults.
func (s *Server) handleToolsCall(req *request, identity string, f Faults, headers http.Header) handleResult {
	var params callParams
	if err := json.Unmarshal(req.Params, &params); err != nil {
		return handleResult{Response: newError(req.ID, CodeInvalidParams, "invalid tools/call params")}
	}

	tool, found := s.tools.Lookup(identity, params.Name)
	if !found {
		// Counted before the error so a test can prove the call arrived and
		// was rejected for the right reason, rather than never arriving. The
		// name is recorded as asked for, which is precisely what catches a
		// caller-facing name being mapped to the wrong upstream tool.
		s.counters.call(params.Name, identity)
		return handleResult{Response: newError(req.ID, CodeInvalidParams,
			fmt.Sprintf("unknown tool %q", params.Name))}
	}

	s.counters.call(tool.Name, identity)
	var raw struct {
		Meta json.RawMessage `json:"_meta"`
	}
	_ = json.Unmarshal(req.Params, &raw) // already decoded above, so it cannot fail here
	s.counters.callMeta(tool.Name, raw.Meta)

	// A per-tool fault has already replaced the server-wide set in f (see
	// Server.callFaults), so one broken tool on an otherwise healthy server
	// is expressible without anything special here.
	if f.Malformed {
		s.counters.faulted()
		return handleResult{Malformed: true}
	}

	if s.faults.shouldFail(f.ErrRate) {
		s.counters.faulted()
		switch f.ErrKind {
		case ErrKindHTTP:
			return handleResult{HTTPStatus: 500, Message: f.text("injected failure")}
		case ErrKindProtocol:
			return handleResult{Response: newError(req.ID, CodeInternalError,
				f.text(fmt.Sprintf("tool %q failed (injected)", tool.Name)))}
		default:
			// ErrKindTool, and the zero value. A successful MCP exchange
			// reporting a failed tool is the most common real-world shape, so
			// it is what an unspecified ErrKind produces.
			return handleResult{Response: newResult(req.ID, callResult{
				Content: []contentBlock{{Type: "text",
					Text: f.text(fmt.Sprintf("tool %q reported an error (injected)", tool.Name))}},
				IsError: true,
			})}
		}
	}

	res := s.toolReply(req, tool, params, headers)
	if len(tool.Progress) > 0 && hasJSON(params.Meta.ProgressToken) {
		res.Notifications = progressNotifications(params.Meta.ProgressToken, tool.Progress)
		res.ProgressTool = tool.Name
	}
	return res
}

// progressNotifications renders steps as notifications/progress carrying token.
func progressNotifications(token json.RawMessage, steps []ProgressStep) [][]byte {
	out := make([][]byte, 0, len(steps))
	for _, step := range steps {
		params := struct {
			ProgressToken json.RawMessage `json:"progressToken"`
			ProgressStep
		}{token, step}
		payload, err := json.Marshal(struct {
			JSONRPC string `json:"jsonrpc"`
			Method  string `json:"method"`
			Params  any    `json:"params"`
		}{jsonRPCVersion, NotificationProgress, params})
		if err == nil {
			out = append(out, payload)
		}
	}
	return out
}

// toolReply is the result a call to tool answers with when nothing is faulted.
func (s *Server) toolReply(req *request, tool Tool, params callParams, hdr http.Header) handleResult {
	switch {
	case len(tool.Reply) > 0:
		// Verbatim, so the scenario decides every field of the result,
		// including ones this mock has no type for.
		return handleResult{Response: &response{JSONRPC: jsonRPCVersion, ID: req.ID, Result: tool.Reply}}
	case len(tool.ReplyError) > 0:
		// Validate accepted it as a JSON-RPC error object, so it decodes.
		var e rpcError
		_ = json.Unmarshal(tool.ReplyError, &e)
		return handleResult{Response: &response{JSONRPC: jsonRPCVersion, ID: req.ID, Error: &e}}
	case tool.ReplyEnv != "":
		value, ok := s.StdioEnv()[tool.ReplyEnv]
		if !ok {
			return handleResult{Response: newResult(req.ID, callResult{
				Content: []contentBlock{{Type: "text",
					Text: fmt.Sprintf("%s is not set in the bridging process", tool.ReplyEnv)}},
				IsError: true,
			})}
		}
		return handleResult{Response: newResult(req.ID, callResult{
			Content: []contentBlock{{Type: "text", Text: value}},
		})}
	case tool.ReplyHeaders:
		flat := map[string]string{}
		for name, values := range hdr {
			flat[name] = strings.Join(values, ", ")
		}
		encoded, err := json.Marshal(struct {
			Tool    string            `json:"tool"`
			Headers map[string]string `json:"headers"`
		}{tool.Name, flat})
		if err != nil {
			return handleResult{Response: newError(req.ID, CodeInternalError, "failed to marshal reply headers")}
		}
		return handleResult{Response: newResult(req.ID, callResult{
			Content: []contentBlock{{Type: "text", Text: string(encoded)}},
		})}
	}

	if len(tool.OutputSchema) > 0 {
		// A tool with an output schema answers with structuredContent, and
		// with the same JSON as text for a client that does not read it, as
		// MCP asks of a server.
		args := params.Arguments
		if trimmed := bytes.TrimSpace(args); len(trimmed) == 0 || string(trimmed) == "null" {
			args = json.RawMessage(`{}`)
		}
		structured, err := json.Marshal(struct {
			Tool      string          `json:"tool"`
			Arguments json.RawMessage `json:"arguments"`
		}{tool.Name, args})
		if err != nil {
			return handleResult{Response: newError(req.ID, CodeInternalError, "failed to marshal structuredContent")}
		}
		return handleResult{Response: newResult(req.ID, callResult{
			Content:           []contentBlock{{Type: "text", Text: string(structured)}},
			StructuredContent: structured,
		})}
	}

	// Echo the tool name and arguments. Naming the tool in its own reply means
	// a test can catch a misdispatch from the response alone, before it even
	// consults the counters.
	return handleResult{Response: newResult(req.ID, callResult{
		Content: []contentBlock{{Type: "text", Text: fmt.Sprintf("%s:%s", tool.Name, string(params.Arguments))}},
	})}
}

// callFaults returns the fault set a request is answered with once its caller
// is known. A tools/call for a tool with its own fault gets that fault in place
// of the server-wide set f, which is how one broken tool on an otherwise
// healthy server is expressed. Every other request keeps f.
func (s *Server) callFaults(req *request, identity string, f Faults) Faults {
	if req.Method != MethodToolsCall {
		return f
	}
	var params callParams
	if err := json.Unmarshal(req.Params, &params); err != nil {
		return f
	}
	if tf, ok := s.tools.callFault(identity, params.Name); ok {
		return tf
	}
	return f
}

// callerIdentity resolves who sent r without answering it, so the faults,
// counters and gates that depend on the caller can be resolved before the
// credential and session checks do. A request on a known session is the
// session's identity, as it is everywhere else; initialize, and a request with
// no session, is whoever its credential names. An unknown or rejected
// credential resolves to no one.
func (s *Server) callerIdentity(r *http.Request, method, sessionID string) string {
	if method != MethodInitialize {
		if sess, ok := s.sessions.get(sessionID); ok {
			return sess.Identity
		}
	}
	a := s.auth.get()
	if a.SigV4 != nil {
		return sigv4Identity(r)
	}
	if a.OAuth == nil {
		return s.auth.check(r.Header).Identity
	}
	token := bearerToken(r.Header)
	if identity, ok := a.Bearer[token]; ok && token != "" {
		return identity
	}
	identity, _ := s.oauth.identityFor(token)
	return identity
}

// SetIdentityFaults gives one identity a fault set of its own, which replaces
// the server-wide set for that identity's MCP requests.
func (s *Server) SetIdentityFaults(identity string, f Faults) { s.faults.setIdentity(identity, f) }

// ClearIdentityFaults returns one identity to the server-wide set, reporting
// whether it had a set of its own.
func (s *Server) ClearIdentityFaults(identity string) bool { return s.faults.clearIdentity(identity) }

// countMethod records a parsed request as it arrives, before any fault,
// credential or session check can answer it, so a request the client sent is
// counted even when the mock refused it. The per-session tally only takes ids
// the server issued, so a stale id cannot grow it, and the per-identity tally
// takes the caller callerIdentity resolved.
func (s *Server) countMethod(method, sessionID, identity string) {
	if _, ok := s.sessions.get(sessionID); !ok {
		sessionID = ""
	}
	s.counters.method(method, sessionID, identity)
}
