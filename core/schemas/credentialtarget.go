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
