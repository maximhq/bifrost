package callercreds

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/maximhq/bifrost/core/schemas"
)

// HeadersResolver resolves the header values the caller submitted for a per-user headers target.
// A caller with no values, or with values missing a key the target now declares, gets a
// *schemas.CallerAuthRequiredError naming a fresh submission flow.
type HeadersResolver struct {
	provider schemas.MCPHeadersProvider
}

// NewHeadersResolver returns a resolver over provider. A nil provider makes every call fail with
// a configuration error.
func NewHeadersResolver(provider schemas.MCPHeadersProvider) *HeadersResolver {
	return &HeadersResolver{provider: provider}
}

// ConnectionHeaders returns the values the caller on ctx submitted for target.PerUserHeaderKeys.
// A stored row missing a declared key is kept, so the submission page can prefill what it has,
// and the caller is asked to submit again.
func (r *HeadersResolver) ConnectionHeaders(ctx *schemas.BifrostContext, target schemas.CredentialTarget) (http.Header, error) {
	if r == nil || r.provider == nil {
		return nil, fmt.Errorf("per-user headers requires an MCPHeadersProvider but none is configured")
	}
	if len(target.PerUserHeaderKeys) == 0 {
		return nil, fmt.Errorf("per-user headers for %s has no PerUserHeaderKeys declared (admin config error)", subject(target))
	}
	mode, identity := target.CallerIdentity(ctx)
	if identity == "" {
		return nil, missingIdentityError("per-user headers", target)
	}

	cred, err := r.provider.GetCredentialByMode(ctx, mode, identity, target)
	switch {
	case err == nil:
		if missing := MissingHeaderKeys(target.PerUserHeaderKeys, cred.Headers); len(missing) > 0 {
			return nil, r.authRequired(ctx, target, mode, identity)
		}
		return HeaderValues(target.PerUserHeaderKeys, cred.Headers), nil
	case errors.Is(err, schemas.ErrHeadersCredentialNotFound),
		errors.Is(err, schemas.ErrHeadersCredentialNeedsUpdate):
		return nil, r.authRequired(ctx, target, mode, identity)
	default:
		return nil, fmt.Errorf("failed to load per-user header credential for %s: %w", target.Name, err)
	}
}

// StoredHeaders is ConnectionHeaders for background work with nobody waiting to submit values:
// it returns the identity's stored values when every declared key has one and
// ErrNotConnected otherwise, and never starts a flow.
func (r *HeadersResolver) StoredHeaders(ctx *schemas.BifrostContext, target schemas.CredentialTarget) (http.Header, error) {
	if r == nil || r.provider == nil {
		return nil, fmt.Errorf("per-user headers requires an MCPHeadersProvider but none is configured")
	}
	mode, identity := target.CallerIdentity(ctx)
	if identity == "" {
		return nil, missingIdentityError("per-user headers", target)
	}
	cred, err := r.provider.GetCredentialByMode(ctx, mode, identity, target)
	switch {
	case err == nil && len(MissingHeaderKeys(target.PerUserHeaderKeys, cred.Headers)) == 0:
		return HeaderValues(target.PerUserHeaderKeys, cred.Headers), nil
	case err == nil, errors.Is(err, schemas.ErrHeadersCredentialNotFound), errors.Is(err, schemas.ErrHeadersCredentialNeedsUpdate):
		return nil, fmt.Errorf("%w for %s", ErrNotConnected, subject(target))
	default:
		return nil, fmt.Errorf("failed to load per-user header credential for %s: %w", target.Name, err)
	}
}

// authRequired starts the caller's submission flow for target and returns the error that points
// them at it. Starting a flow grants nothing: the submission step checks the flow's recorded
// identity, and a user's flow carries no shareable token.
func (r *HeadersResolver) authRequired(ctx *schemas.BifrostContext, target schemas.CredentialTarget, mode schemas.MCPAuthMode, identity string) error {
	baseURL := CallbackBaseURL(ctx)
	if baseURL == "" {
		return fmt.Errorf("per-user headers requires a callback base URL but none is available in context")
	}
	initiation, err := r.provider.InitiateUserSubmissionFlow(ctx, mode, identity, target, baseURL)
	if err != nil {
		return fmt.Errorf("failed to initiate per-user headers submission flow for %s: %w", target.Name, err)
	}
	message := fmt.Sprintf("Authentication required for %s. Visit %s to submit the required headers.", target.Name, initiation.FrontendURL)
	if schemas.MCPAuthURLHasTempTokenFragment(initiation.FrontendURL) {
		message += schemas.MCPAuthTempTokenReminder
	}
	return &schemas.CallerAuthRequiredError{
		Target:             target,
		Kind:               schemas.MCPAuthRequiredKindHeaders,
		SubmitURL:          initiation.FrontendURL,
		SessionID:          initiation.FlowID,
		RequiredHeaderKeys: append([]string(nil), target.PerUserHeaderKeys...),
		Message:            message,
	}
}
