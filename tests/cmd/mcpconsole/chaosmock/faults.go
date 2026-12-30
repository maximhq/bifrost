package chaosmock

import (
	"fmt"
	"math/rand"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// Faults is the behaviour a virtual server is currently exhibiting. Every field
// is independently settable so a scenario can combine them: a server can be
// slow AND intermittently 429 AND refuse ping, which is what a degrading
// upstream actually looks like.
//
// The zero value is a healthy server. Fields are grouped by the layer they
// break at, because that grouping is exactly what a client should attribute a
// failure to, and attribution is one of the things under test.
type Faults struct {
	// Transport layer: the connection itself never carries a usable response.
	Refuse  bool `json:"refuse,omitempty"`   // accept then immediately close, so a dial fails
	Reset   bool `json:"reset,omitempty"`    // hijack and close mid-response, producing a truncated read
	DropSSE bool `json:"drop_sse,omitempty"` // close any open SSE stream at the next write

	// HTTP layer: a well-formed HTTP response that is not a JSON-RPC one.
	Status     int    `json:"status,omitempty"`      // answer every request with this status
	StatusOnce bool   `json:"status_once,omitempty"` // clear Status after it fires once
	RetryAfter string `json:"retry_after,omitempty"` // Retry-After header, paired with 429/503
	WWWAuth    string `json:"www_auth,omitempty"`    // WWW-Authenticate header, paired with 401

	// RedirectTo answers every request with a redirect to this URL, which may
	// point at another fleet server, another listener or another host, so a
	// client's redirect policy is testable. RedirectStatus is the 3xx status
	// it uses, 307 when unset, so a POST keeps its method and body.
	RedirectTo     string `json:"redirect_to,omitempty"`
	RedirectStatus int    `json:"redirect_status,omitempty"`

	// Protocol layer: valid HTTP, but the MCP exchange is wrong.
	InitFail    bool   `json:"init_fail,omitempty"`    // initialize returns a JSON-RPC error
	BadVersion  string `json:"bad_version,omitempty"`  // advertise this protocolVersion instead
	NoPing      bool   `json:"no_ping,omitempty"`      // ping answers method-not-found
	PingFail    bool   `json:"ping_fail,omitempty"`    // ping answers an internal error
	ListFail    bool   `json:"list_fail,omitempty"`    // every list method answers an error
	KillSession bool   `json:"kill_session,omitempty"` // every known session is invalid, so requests 404

	// Timing. Hang is applied before answering and is what a client's own
	// timeout should cut short; Latency plus Jitter model an upstream that is
	// merely slow. Kept separate because "slow" and "stuck" must be
	// distinguishable in the results.
	Hang    Duration `json:"hang,omitempty"`
	Latency Duration `json:"latency,omitempty"`
	Jitter  Duration `json:"jitter,omitempty"`

	// Call layer: tools/call, and every list method for Malformed.
	ErrRate   float64 `json:"err_rate,omitempty"`  // probability in [0,1] that a call fails
	ErrKind   ErrKind `json:"err_kind,omitempty"`  // how it fails when it does
	Malformed bool    `json:"malformed,omitempty"` // answer with a body that is not valid JSON-RPC

	// Methods limits the whole set to JSON-RPC requests for the listed
	// methods. Every other request, and every stream opened with GET, sees a
	// healthy server, so a scenario can fail a call without also failing the
	// handshake in front of it. Empty means every request.
	Methods []string `json:"methods,omitempty"`

	// Message is the text an injected failure carries: the body of an
	// injected status or err_kind http, the JSON-RPC error message of
	// err_kind protocol, init_fail, ping_fail and list_fail (on every list
	// method), and the text of an err_kind tool result. Empty keeps the
	// mock's own wording.
	Message string `json:"message,omitempty"`
}

// appliesTo reports whether the set covers a request for method. A GET stream
// has no method, so only an unscoped set reaches it.
func (f Faults) appliesTo(method string) bool {
	return len(f.Methods) == 0 || slices.Contains(f.Methods, method)
}

// text returns Message, or def when none is set.
func (f Faults) text(def string) string {
	if f.Message != "" {
		return f.Message
	}
	return def
}

// validate rejects a redirect the server could not send: a status outside
// 3xx, or a status with no URL to send the client to.
func (f Faults) validate() error {
	if f.RedirectStatus != 0 && (f.RedirectStatus < 300 || f.RedirectStatus > 399) {
		return fmt.Errorf("redirect_status must be a 3xx status, got %d", f.RedirectStatus)
	}
	if f.RedirectStatus != 0 && f.RedirectTo == "" {
		return fmt.Errorf("redirect_status needs redirect_to")
	}
	return nil
}

// redirectStatus returns RedirectStatus, or 307 when it is unset.
func (f Faults) redirectStatus() int {
	if f.RedirectStatus != 0 {
		return f.RedirectStatus
	}
	return http.StatusTemporaryRedirect
}

// validateForTool rejects the fields a per-tool fault cannot honour. Each acts
// on the handshake, the listing, the session or the stream, none of which
// belongs to one tool, so accepting them would mean ignoring them.
func (f Faults) validateForTool() error {
	var bad []string
	for name, set := range map[string]bool{
		"methods":      len(f.Methods) > 0,
		"init_fail":    f.InitFail,
		"bad_version":  f.BadVersion != "",
		"no_ping":      f.NoPing,
		"ping_fail":    f.PingFail,
		"list_fail":    f.ListFail,
		"kill_session": f.KillSession,
		"drop_sse":     f.DropSSE,
	} {
		if set {
			bad = append(bad, name)
		}
	}
	if len(bad) == 0 {
		return f.validate()
	}
	sort.Strings(bad)
	return fmt.Errorf("a tool's fault cannot set %s", strings.Join(bad, ", "))
}

// ErrKind selects the shape of an injected tool-call failure. These are not
// interchangeable: a tool-level error is a successful MCP exchange reporting a
// failed tool, while a protocol error is a failed exchange. A client that
// conflates them will look correct under one and wrong under the other.
type ErrKind string

const (
	// ErrKindTool returns a normal result with isError true. The MCP call
	// succeeded; the tool did not.
	ErrKindTool ErrKind = "tool"
	// ErrKindProtocol returns a JSON-RPC error object.
	ErrKindProtocol ErrKind = "protocol"
	// ErrKindHTTP returns a bare HTTP 500 with no JSON-RPC body at all.
	ErrKindHTTP ErrKind = "http"
)

// Duration is a time.Duration that round-trips through JSON as a string, so
// control-API payloads read as "1500ms" rather than a nanosecond count.
type Duration time.Duration

func (d Duration) MarshalJSON() ([]byte, error) {
	return []byte(`"` + time.Duration(d).String() + `"`), nil
}

func (d *Duration) UnmarshalJSON(b []byte) error {
	s := string(b)
	if len(s) >= 2 && s[0] == '"' {
		s = s[1 : len(s)-1]
	}
	if s == "" || s == "null" || s == "0" {
		*d = 0
		return nil
	}
	parsed, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	*d = Duration(parsed)
	return nil
}

// faultState holds a server's live fault set behind a lock. Faults are read on
// every request and written by the control API at arbitrary times, so the
// snapshot a request works from must be a copy: a scenario that flips a fault
// halfway through a slow request should not change how that request finishes.
type faultState struct {
	mu sync.Mutex
	f  Faults
	// byIdentity holds the sets that replace f for one caller's requests.
	byIdentity map[string]*Faults
	// rng is per-server and seeded once, so an ErrRate run is reproducible
	// within a process rather than depending on global rand scheduling.
	rng *rand.Rand
}

func newFaultState() *faultState {
	return &faultState{
		byIdentity: map[string]*Faults{},
		rng:        rand.New(rand.NewSource(time.Now().UnixNano())),
	}
}

// forRequest returns a copy of the faults that apply to one request for
// method from identity, the empty set when the request is out of scope. A
// caller with a set of its own gets that set in place of the server-wide one,
// scope included, so it sees none of the server-wide faults. One-shot status is
// consumed only by a request it applies to, which is the request it fires on,
// so the next one sees a healthy server again.
func (fs *faultState) forRequest(method, identity string) Faults {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	target := &fs.f
	if own, ok := fs.byIdentity[identity]; ok && identity != "" {
		target = own
	}
	if !target.appliesTo(method) {
		return Faults{}
	}
	f := *target
	if target.StatusOnce && target.Status != 0 {
		target.Status = 0
		target.StatusOnce = false
	}
	// DropSSE is edge-triggered: it closes the streams open when it was set,
	// not every stream opened forever after.
	if target.DropSSE {
		target.DropSSE = false
	}
	return f
}

// setIdentity gives one caller its own fault set.
func (fs *faultState) setIdentity(identity string, f Faults) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	fs.byIdentity[identity] = &f
}

// clearIdentity returns one caller to the server-wide set, reporting whether
// it had a set of its own.
func (fs *faultState) clearIdentity(identity string) bool {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if _, ok := fs.byIdentity[identity]; !ok {
		return false
	}
	delete(fs.byIdentity, identity)
	return true
}

// identities returns a copy of every caller's own set, nil when there are none.
func (fs *faultState) identities() map[string]Faults {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if len(fs.byIdentity) == 0 {
		return nil
	}
	out := make(map[string]Faults, len(fs.byIdentity))
	for identity, f := range fs.byIdentity {
		out[identity] = *f
	}
	return out
}

// peek returns the current faults without consuming one-shot state. Used by
// the control API's readback, which must not itself be a request.
func (fs *faultState) peek() Faults {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	return fs.f
}

// set replaces the fault set wholesale.
func (fs *faultState) set(f Faults) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	fs.f = f
}

// update applies a mutation under the lock, so read-modify-write from the
// control API cannot interleave with a request's snapshot.
func (fs *faultState) update(fn func(*Faults)) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	fn(&fs.f)
}

// clear returns the server, and every caller with a set of its own, to
// healthy.
func (fs *faultState) clear() {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	fs.f = Faults{}
	fs.byIdentity = map[string]*Faults{}
}

// shouldFail rolls against ErrRate.
func (fs *faultState) shouldFail(rate float64) bool {
	if rate <= 0 {
		return false
	}
	if rate >= 1 {
		return true
	}
	fs.mu.Lock()
	defer fs.mu.Unlock()
	return fs.rng.Float64() < rate
}

// delay returns the pause to apply before answering: the base latency plus a
// symmetric jitter, so the mean stays at Latency and a scenario that sets only
// jitter does not also slow the server down.
func (fs *faultState) delay(f Faults) time.Duration {
	base := time.Duration(f.Latency)
	jit := time.Duration(f.Jitter)
	if jit <= 0 {
		return base
	}
	fs.mu.Lock()
	offset := time.Duration(fs.rng.Int63n(int64(jit))) - jit/2
	fs.mu.Unlock()
	d := base + offset
	if d < 0 {
		return 0
	}
	return d
}
