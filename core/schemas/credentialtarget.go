package schemas

import "slices"

// CredentialTargetKind names the kind of thing a per-user credential is held for.
// It is stored in the per-user credential tables' target_kind column, so a value never changes once written.
type CredentialTargetKind string

const (
	// CredentialTargetMCPClient is an MCP client; the target ID is its client_id.
	CredentialTargetMCPClient CredentialTargetKind = "mcp_client"
	// CredentialTargetRelay is a relay; the target ID is its name.
	CredentialTargetRelay CredentialTargetKind = "relay"
)

// CredentialTarget is what a per-user credential (an OAuth token or a set of
// header values) is held for. Kind and ID key the stored rows; the other fields
// describe how a user, virtual key or session connects to it.
type CredentialTarget struct {
	Kind CredentialTargetKind
	ID   string
	// Name is the target's display name.
	Name string
	// OauthConfigID is the oauth_configs row a per-user OAuth target signs in with; "" when it has none.
	OauthConfigID string
	// PerUserHeaderKeys are the header names each identity submits values for.
	PerUserHeaderKeys []string
	// AllowedModes are the identities a credential may be held under.
	AllowedModes []MCPAuthMode
}

// MCPClientCredentialTarget is the target of the MCP client with the given client_id,
// with only its kind and ID set.
func MCPClientCredentialTarget(clientID string) CredentialTarget {
	return CredentialTarget{Kind: CredentialTargetMCPClient, ID: clientID}
}

// RelayCredentialTarget is the target of the relay with the given name, with only its kind and ID set.
func RelayCredentialTarget(name string) CredentialTarget {
	return CredentialTarget{Kind: CredentialTargetRelay, ID: name}
}

// IsSet reports whether the target names a kind and an ID, the two values its rows are keyed by.
func (t CredentialTarget) IsSet() bool {
	return t.Kind != "" && t.ID != ""
}

// AllowsMode reports whether a credential may be held for the target under mode.
func (t CredentialTarget) AllowsMode(mode MCPAuthMode) bool {
	return slices.Contains(t.AllowedModes, mode)
}

// CallerIdentity returns the auth mode and identity the caller on ctx holds a credential for this
// target under: the mode ctx resolves to (user, then virtual key, then session) and its identity.
// The identity is "" when the caller has none or the target does not allow that mode.
func (t CredentialTarget) CallerIdentity(ctx *BifrostContext) (MCPAuthMode, string) {
	mode := ctx.MCPAuthMode()
	if !t.AllowsMode(mode) {
		return mode, ""
	}
	return mode, ctx.MCPIdentity(mode)
}

// CallerAuthRequiredError says a caller has no usable credential of their own for a target and
// must connect one first. Kind is MCPAuthRequiredKindOAuth (sign in at AuthorizeURL) or
// MCPAuthRequiredKindHeaders (submit RequiredHeaderKeys at SubmitURL); SessionID is the pending
// flow row's ID. Each consumer turns it into the error its callers receive (ToMCP for an MCP client).
type CallerAuthRequiredError struct {
	Target             CredentialTarget
	Kind               string
	AuthorizeURL       string
	SubmitURL          string
	SessionID          string
	RequiredHeaderKeys []string
	// Message names the target and carries the URL, for clients that read only the message.
	Message string
}

// Error returns the message, which carries the URL to visit.
func (e *CallerAuthRequiredError) Error() string {
	return e.Message
}

// ToMCP is the error an MCP client's caller receives for e. adminHeaderKeys are the names of the
// client's static headers, shown beside a headers submission.
func (e *CallerAuthRequiredError) ToMCP(adminHeaderKeys []string) *MCPAuthRequiredError {
	out := &MCPAuthRequiredError{
		Kind:          e.Kind,
		MCPClientID:   e.Target.ID,
		MCPClientName: e.Target.Name,
		AuthorizeURL:  e.AuthorizeURL,
		SessionID:     e.SessionID,
		SubmitURL:     e.SubmitURL,
		Message:       e.Message,
	}
	if e.Kind == MCPAuthRequiredKindHeaders {
		out.RequiredHeaderKeys = append([]string(nil), e.RequiredHeaderKeys...)
		out.AdminHeaderKeys = adminHeaderKeys
	}
	return out
}

// RelayAuthRequiredErrorType is the error type of a relay call refused because the user or virtual
// key has not connected its own credential for the relay yet.
const RelayAuthRequiredErrorType = "relay_auth_required"

// RelayAuthRequiredError is extra_fields.relay_auth_required on a relay call refused because the
// user or virtual key holds no usable credential of its own for the relay. Its fields are those of
// MCPAuthRequiredError with the relay in place of the MCP client: Kind "oauth" carries
// AuthorizeURL, Kind "headers" carries SubmitURL and RequiredHeaderKeys, and SessionID names the
// pending flow either way.
type RelayAuthRequiredError struct {
	Kind               string   `json:"kind"`
	RelayName          string   `json:"relay_name"`
	Message            string   `json:"message"`
	AuthorizeURL       string   `json:"authorize_url,omitempty"`
	SessionID          string   `json:"session_id,omitempty"`
	SubmitURL          string   `json:"submit_url,omitempty"`
	RequiredHeaderKeys []string `json:"required_header_keys,omitempty"`
}

// Error returns the message, which carries the URL to visit.
func (e *RelayAuthRequiredError) Error() string {
	return e.Message
}

// ToRelay is the error a relay's user or virtual key receives for e.
func (e *CallerAuthRequiredError) ToRelay() *RelayAuthRequiredError {
	out := &RelayAuthRequiredError{
		Kind:         e.Kind,
		RelayName:    e.Target.ID,
		Message:      e.Message,
		AuthorizeURL: e.AuthorizeURL,
		SessionID:    e.SessionID,
		SubmitURL:    e.SubmitURL,
	}
	if e.Kind == MCPAuthRequiredKindHeaders {
		out.RequiredHeaderKeys = append([]string(nil), e.RequiredHeaderKeys...)
	}
	return out
}
