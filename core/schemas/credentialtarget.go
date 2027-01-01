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
