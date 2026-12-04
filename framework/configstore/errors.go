package configstore

import (
	"errors"
	"fmt"
	"strings"

	"github.com/maximhq/bifrost/core/schemas"
)

var ErrNotFound = errors.New("not found")
var ErrAlreadyExists = errors.New("already exists")

// ErrFolderHasHiddenPrompts is returned when a folder delete would cascade to prompts the caller's
// row-visibility scope hides.
var ErrFolderHasHiddenPrompts = errors.New("folder contains prompts you cannot access")

// ErrRoutingRulePriorityTaken is returned when a routing rule's priority is already used by another
// rule in the same scope and scope ID. It wraps ErrAlreadyExists and reads the same, so callers that
// only ask whether something already exists are unaffected; callers that advise changing the
// priority check for it, since a duplicate name surfaces as ErrAlreadyExists too.
var ErrRoutingRulePriorityTaken = fmt.Errorf("%w", ErrAlreadyExists)

// ErrDatasheetPricingClaimTaken is returned when a datasheet override's pricing
// patch targets a pricing row another override already patches (for example
// bedrock and bedrock_mantle, which share pricing rows). It wraps
// ErrAlreadyExists.
var ErrDatasheetPricingClaimTaken = fmt.Errorf("pricing for this datasheet row is already set by another override: %w", ErrAlreadyExists)

// ErrAgentIdPClientIDInUse is returned when an agent registration write links
// an identity-provider client ID another agent already holds. AgentName names
// that agent; it is empty when the holder could not be read.
type ErrAgentIdPClientIDInUse struct {
	ClientID  string
	AgentName string
}

func (e *ErrAgentIdPClientIDInUse) Error() string {
	if e.AgentName == "" {
		return fmt.Sprintf("client ID %q is already linked to another agent", e.ClientID)
	}
	return fmt.Sprintf("client ID %q is already linked to agent %q", e.ClientID, e.AgentName)
}

// ErrInvalidAgentGrant marks malformed Agent grant input supplied by a caller.
var ErrInvalidAgentGrant = errors.New("invalid agent grant")

// ErrInvalidRelayGrant reports a virtual-key grant naming an empty, duplicate or unknown endpoint.
var ErrInvalidRelayGrant = errors.New("invalid relay grant")

// ErrMCPEndpointSlugExists is returned when a create resolves an endpoint slug already used by a
// Virtual MCP or an MCP client. Both serve at /mcp/<slug>, so the slug namespace is shared; callers
// answer with a clear message and a 409. (Name uniqueness is left to each table's own unique index
// and surfaces as a generic unique-constraint error.)
var ErrMCPEndpointSlugExists = errors.New("an MCP endpoint with this slug already exists")

// ErrMCPEndpointSlugInvalid is returned when a create cannot derive an endpoint slug (the name
// slugifies to empty and no endpoint_slug was supplied). It is caller input, so handlers map it
// to a 400 rather than a 500.
var ErrMCPEndpointSlugInvalid = errors.New("could not derive an MCP endpoint slug; provide an endpoint_slug")

// ErrVirtualKeyAccessProfileManaged is returned by AttachVirtualMCPToVirtualKey (enterprise) when the
// target virtual key is managed by an access profile: its MCP access is governed by the profile, so it
// cannot be assigned a Virtual MCP directly. OSS never returns it (no access profiles).
var ErrVirtualKeyAccessProfileManaged = errors.New("access-profile-managed virtual keys cannot be assigned a virtual MCP directly")

// ErrConfigUnreadable marks a stored configuration value that could not be
// decoded or that failed validation — the value is present but this version
// cannot make sense of it.
//
// It exists so callers can tell that apart from the store itself being
// unreachable. A caller with usable defaults should degrade on this and only
// this: degrading on every error would report an unreachable database as a
// working installation running on defaults, which is a worse lie than an error.
var ErrConfigUnreadable = errors.New("stored configuration is unreadable")

// ErrUnresolvedKeys is returned when one or more keys could not be resolved
type ErrUnresolvedKeys struct {
	Identifiers []string
}

func (e *ErrUnresolvedKeys) Error() string {
	return fmt.Sprintf("could not resolve keys: %s", strings.Join(e.Identifiers, ", "))
}

// ErrOAuthConfigChanged is returned when an oauth config was rebound by another caller first.
var ErrOAuthConfigChanged = errors.New("oauth config was changed concurrently")

// ErrAgentSettingsChanged is returned when an agent's OAuth client was prepared
// from settings a registration write has since replaced. It is the core
// sentinel, so the gateway can answer it without importing this package.
var ErrAgentSettingsChanged = schemas.ErrAgentOAuthSettingsChanged
