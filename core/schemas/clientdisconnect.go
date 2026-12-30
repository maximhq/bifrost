package schemas

import "fmt"

// ClientDisconnectMode says what happens to the upstream call when the client disconnects.
type ClientDisconnectMode string

const (
	ClientDisconnectCancel           ClientDisconnectMode = "cancel"             // close the upstream call (default)
	ClientDisconnectComplete         ClientDisconnectMode = "complete"           // let the upstream call finish and record its real usage
	ClientDisconnectCompleteIfBilled ClientDisconnectMode = "complete_if_billed" // finish only when the datasheet says the provider bills the full response anyway
)

// ClientDisconnectPolicy is the per-provider choice for unary and streaming requests.
type ClientDisconnectPolicy struct {
	Unary  ClientDisconnectMode `json:"unary,omitempty"`
	Stream ClientDisconnectMode `json:"stream,omitempty"`
}

// Validate rejects modes other than the three defined ones; empty means cancel.
func (p *ClientDisconnectPolicy) Validate() error {
	if p == nil {
		return nil
	}
	for field, mode := range map[string]ClientDisconnectMode{"unary": p.Unary, "stream": p.Stream} {
		switch mode {
		case "", ClientDisconnectCancel, ClientDisconnectComplete, ClientDisconnectCompleteIfBilled:
		default:
			return fmt.Errorf("on_client_disconnect.%s: unknown mode %q (want cancel, complete or complete_if_billed)", field, mode)
		}
	}
	return nil
}

// IsDefault reports whether the policy cancels in every case, so callers can skip it.
func (p *ClientDisconnectPolicy) IsDefault() bool {
	return p == nil || ((p.Unary == "" || p.Unary == ClientDisconnectCancel) && (p.Stream == "" || p.Stream == ClientDisconnectCancel))
}

// CancelBillingMode is what a provider bills for a request cancelled mid-generation.
type CancelBillingMode string

const (
	CancelBillingFull    CancelBillingMode = "full"    // keeps generating and bills the whole response
	CancelBillingPartial CancelBillingMode = "partial" // bills input plus output generated before the cancel
	CancelBillingNone    CancelBillingMode = "none"    // bills nothing
)

// CancelBillingDefaultAPI is the cancel_billing key that applies to APIs without their own entry.
const CancelBillingDefaultAPI = "default"

// CancelBilling is one API's cancel billing; the *Stored fields apply when the request stores its response.
type CancelBilling struct {
	Unary        *CancelBillingMode `json:"unary,omitempty"`
	Stream       *CancelBillingMode `json:"stream,omitempty"`
	UnaryStored  *CancelBillingMode `json:"unary_stored,omitempty"`
	StreamStored *CancelBillingMode `json:"stream_stored,omitempty"`
}

func (b CancelBilling) pick(stream, stored bool) CancelBillingMode {
	plain, storedMode := b.Unary, b.UnaryStored
	if stream {
		plain, storedMode = b.Stream, b.StreamStored
	}
	if stored && storedMode != nil {
		return *storedMode
	}
	if plain != nil {
		return *plain
	}
	return ""
}

// CancelBillingFor returns the datasheet's cancel billing for an API and mode, or "" when unknown.
func (c *ModelCapabilities) CancelBillingFor(api string, stream, stored bool) CancelBillingMode {
	if c == nil || len(c.CancelBilling) == 0 {
		return ""
	}
	if entry, ok := c.CancelBilling[api]; ok && api != "" {
		if mode := entry.pick(stream, stored); mode != "" {
			return mode
		}
	}
	if entry, ok := c.CancelBilling[CancelBillingDefaultAPI]; ok {
		return entry.pick(stream, stored)
	}
	return ""
}

// CancelBillingAPI maps a request type to its cancel_billing key, or "" for APIs only "default" covers.
func CancelBillingAPI(reqType RequestType) string {
	switch reqType {
	case ChatCompletionRequest, ChatCompletionStreamRequest:
		return "chat_completions"
	case ResponsesRequest, ResponsesStreamRequest:
		return "responses"
	case TextCompletionRequest, TextCompletionStreamRequest:
		return "text_completions"
	}
	return ""
}

// CompletesOnClientDisconnect reports whether an upstream call should run to completion after the client leaves.
func CompletesOnClientDisconnect(policy *ClientDisconnectPolicy, caps *ModelCapabilities, api string, stream, stored bool) bool {
	if policy == nil {
		return false
	}
	mode := policy.Unary
	if stream {
		mode = policy.Stream
	}
	switch mode {
	case ClientDisconnectComplete:
		return true
	case ClientDisconnectCompleteIfBilled:
		return caps.CancelBillingFor(api, stream, stored) == CancelBillingFull
	}
	return false
}

// SetClientDisconnectProbe installs the transport's nonblocking check for a
// closed client socket. Keep it out of user values copied to detached jobs.
func (bc *BifrostContext) SetClientDisconnectProbe(probe func() bool) {
	bc = bc.Root()
	bc.errMu.Lock()
	if bc.err == nil {
		bc.clientDisconnectProbe = probe
	}
	bc.errMu.Unlock()
}

// ProbeClientDisconnect checks the live HTTP request, if any. An inconclusive
// check (including a transport without socket access) leaves the request alone.
func (bc *BifrostContext) ProbeClientDisconnect() bool {
	for bc != nil {
		bc = bc.Root()
		bc.errMu.RLock()
		probe, ended := bc.clientDisconnectProbe, bc.err != nil
		bc.errMu.RUnlock()
		if ended {
			return false
		}
		if probe != nil {
			return probe()
		}
		bc, _ = bc.parent.(*BifrostContext)
	}
	return false
}
