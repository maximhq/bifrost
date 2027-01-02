package schemas

import (
	"context"
	"sync/atomic"
)

// OpenAIQuotaGuardContextKey carries only a guard handle, never request bodies or secrets.
const OpenAIQuotaGuardContextKey BifrostContextKey = "bf-openai-free-only-guard"
const OpenAIQuotaProtectedContextKey BifrostContextKey = "bf-openai-free-only-protected"

// InitOpenAIQuotaProtection installs request-scoped state before routing can create
// child contexts. Children share the marker, including when OpenAI is chosen later.
func InitOpenAIQuotaProtection(ctx *BifrostContext) {
	if ctx.Value(OpenAIQuotaProtectedContextKey) == nil {
		ctx.SetValue(OpenAIQuotaProtectedContextKey, &atomic.Bool{})
	}
}

// ResetOpenAIQuotaProtection starts a new logical request on a reused context.
// Retries, fallbacks and agent turns of that request share the fresh marker.
func ResetOpenAIQuotaProtection(ctx *BifrostContext) {
	ctx.SetValue(OpenAIQuotaProtectedContextKey, &atomic.Bool{})
}

// ProtectOpenAIQuota permanently marks this logical request as free-only OpenAI.
func ProtectOpenAIQuota(ctx *BifrostContext) {
	InitOpenAIQuotaProtection(ctx)
	ctx.Value(OpenAIQuotaProtectedContextKey).(*atomic.Bool).Store(true)
}

// IsOpenAIQuotaProtected reports whether any attempt targeted protected OpenAI.
func IsOpenAIQuotaProtected(ctx *BifrostContext) bool {
	protected, _ := ctx.Value(OpenAIQuotaProtectedContextKey).(*atomic.Bool)
	return protected != nil && protected.Load()
}

// OpenAIQuotaRequest describes the final, key-selected upstream request.
// Authorization is deliberately excluded: only the provider owns credentials.
type OpenAIQuotaRequest struct {
	URL          string
	Method       string
	KeyID        string
	Organization string
	Project      string
	Body         []byte
}

type OpenAIInputCounter func(context.Context, []byte) (int64, error)

// OpenAIQuotaLease belongs to one physical upstream attempt. Missing usage must
// leave its durable reservation intact; settlement must be idempotent.
type OpenAIQuotaLease interface {
	Settle(inputTokens, outputTokens int64) error
}

type OpenAIQuotaGuard interface {
	Reserve(context.Context, OpenAIQuotaRequest, OpenAIInputCounter) ([]byte, OpenAIQuotaLease, *BifrostError)
}

// NewFreeOnlyError is deliberately not a retryable 429. Clients must treat it as
// a terminal policy refusal rather than as permission to use a paid fallback.
func NewFreeOnlyError(code, message string) *BifrostError {
	return &BifrostError{
		IsBifrostError: true, StatusCode: Ptr(403), AllowFallbacks: Ptr(false),
		Type:  Ptr("free_only_policy"),
		Error: &ErrorField{Type: Ptr("free_only_policy"), Code: Ptr(code), Message: message},
	}
}
