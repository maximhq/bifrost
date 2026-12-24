package configstore

import (
	"errors"
	"fmt"
	"strings"
)

var ErrNotFound = errors.New("not found")

// ErrLimitWindowNotFound is returned when a limit is saved with the ID of a window it does not hold.
var ErrLimitWindowNotFound = errors.New("the limit has no window with this id")

// ErrLimitPlaceTaken is returned when a limit is saved at a provider and model its owner already has another
// limit at. It wraps ErrAlreadyExists.
var ErrLimitPlaceTaken = fmt.Errorf("a limit for this provider and model %w", ErrAlreadyExists)

// ErrLimitIDTaken is returned when a limit or a window is made under an ID that exists already, whoever has it. It
// wraps ErrAlreadyExists.
var ErrLimitIDTaken = fmt.Errorf("a limit or window with this id %w", ErrAlreadyExists)
var ErrAlreadyExists = errors.New("already exists")

// ErrFolderHasHiddenPrompts is returned when a folder delete would cascade to prompts the caller's
// row-visibility scope hides.
var ErrFolderHasHiddenPrompts = errors.New("folder contains prompts you cannot access")

// ErrDatasheetPricingClaimTaken is returned when a datasheet override's pricing
// patch targets a pricing row another override already patches (for example
// bedrock and bedrock_mantle, which share pricing rows). It wraps
// ErrAlreadyExists.
var ErrDatasheetPricingClaimTaken = fmt.Errorf("pricing for this datasheet row is already set by another override: %w", ErrAlreadyExists)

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
