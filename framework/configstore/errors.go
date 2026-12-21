package configstore

import (
	"errors"
	"fmt"
	"strings"
)

var ErrNotFound = errors.New("not found")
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

// ErrProviderKeyConfigAcceptancePending is returned when an update tries to rename a key
// while its stored row still carries the accept-file marker. The marker must be consumed by
// a restart before the row's name changes, or reconciliation can no longer match it.
var ErrProviderKeyConfigAcceptancePending = errors.New("cannot rename a provider key while config.json acceptance is pending; restart to apply config.json before renaming the key")

// ErrProviderKeyRenameConfigClear is returned when an update tries to rename a file-backed key
// while setting the accept-file marker in the same write.
var ErrProviderKeyRenameConfigClear = errors.New("cannot rename a file-backed provider key while accepting config.json; rename the key separately or omit the config_hash clear")

// ErrProviderKeyConfigResolutionStale is returned when an update tries to replace a pending
// accept-file marker with a non-marker hash computed from a stale read. The client should
// reload the key and retry so the pending acceptance is not lost.
var ErrProviderKeyConfigResolutionStale = errors.New("config.json acceptance is pending for this key; reload the key and retry the update")
