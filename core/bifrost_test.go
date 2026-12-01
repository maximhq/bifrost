package bifrost

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/maximhq/bifrost/core/internal/memtest"
	"github.com/maximhq/bifrost/core/keyselectors"
	"github.com/maximhq/bifrost/core/mcp"
	mistralprovider "github.com/maximhq/bifrost/core/providers/mistral"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/core/streamusage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"golang.org/x/text/cases"
	"golang.org/x/text/language"
)

// Mock time.Sleep to avoid real delays in tests
var mockSleep func(time.Duration)

// Override time.Sleep in tests and setup logger
func init() {
	mockSleep = func(d time.Duration) {
		// Do nothing in tests to avoid real delays
	}
}

// Helper function to create test config with specific retry settings
func createTestConfig(maxRetries int, initialBackoff, maxBackoff time.Duration) *schemas.ProviderConfig {
	return &schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{
			MaxRetries:          maxRetries,
			RetryBackoffInitial: initialBackoff,
			RetryBackoffMax:     maxBackoff,
		},
	}
}

// Helper function to create a BifrostError
func createBifrostError(message string, statusCode *int, errorType *string, isBifrostError bool) *schemas.BifrostError {
	return &schemas.BifrostError{
		IsBifrostError: isBifrostError,
		StatusCode:     statusCode,
		Error: &schemas.ErrorField{
			Message: message,
			Type:    errorType,
		},
	}
}

// Test executeRequestWithRetries - success scenarios
func TestExecuteRequestWithRetries_SuccessScenarios(t *testing.T) {
	config := createTestConfig(3, 100*time.Millisecond, 1*time.Second)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	logger := NewDefaultLogger(schemas.LogLevelError)
	// Adding dummy tracer to the context
	ctx.SetValue(schemas.BifrostContextKeyTracer, &schemas.NoOpTracer{})
	// Test immediate success
	t.Run("ImmediateSuccess", func(t *testing.T) {
		callCount := 0
		handler := func(_ schemas.Key) (string, *schemas.BifrostError) {
			callCount++
			return "success", nil
		}

		result, err := executeRequestWithRetries(
			ctx,
			config,
			handler,
			nil,
			schemas.ChatCompletionRequest,
			schemas.OpenAI,
			"gpt-4",
			nil,
			logger,
		)

		if callCount != 1 {
			t.Errorf("Expected 1 call, got %d", callCount)
		}
		if result != "success" {
			t.Errorf("Expected 'success', got %s", result)
		}
		if err != nil {
			t.Errorf("Expected no error, got %v", err)
		}
	})

	// Test success after retries
	t.Run("SuccessAfterRetries", func(t *testing.T) {
		callCount := 0
		handler := func(_ schemas.Key) (string, *schemas.BifrostError) {
			callCount++
			if callCount <= 2 {
				// First two calls fail with retryable error
				return "", createBifrostError("rate limit exceeded", Ptr(429), nil, false)
			}
			// Third call succeeds
			return "success", nil
		}

		result, err := executeRequestWithRetries(
			ctx,
			config,
			handler,
			nil,
			schemas.ChatCompletionRequest,
			schemas.OpenAI,
			"gpt-4",
			nil,
			logger,
		)

		if callCount != 3 {
			t.Errorf("Expected 3 calls, got %d", callCount)
		}
		if result != "success" {
			t.Errorf("Expected 'success', got %s", result)
		}
		if err != nil {
			t.Errorf("Expected no error, got %v", err)
		}
	})
}

// Selecting a provider key stamps its content-logging decision for the post-hooks, which run after
// selection. The stamp is sticky: once a key that turned content off has been sent the request, a
// retry onto a key that turns it on does not reopen content, and a request that fails outright keeps
// the stamp although the selected key itself is cleared.
func TestExecuteRequestWithRetries_StampsProviderKeyContentLogging(t *testing.T) {
	logger := NewDefaultLogger(schemas.LogLevelError)
	keyOff := schemas.Key{ID: "key-off", Name: "off", DisableContentLogging: Ptr(true)}
	keyOn := schemas.Key{ID: "key-on", Name: "on", DisableContentLogging: Ptr(false)}
	keyInherit := schemas.Key{ID: "key-inherit", Name: "inherit"}
	inOrder := func(keys ...schemas.Key) func(map[string]bool, map[string]bool) (schemas.Key, error) {
		return func(used, _ map[string]bool) (schemas.Key, error) {
			for _, k := range keys {
				if !used[k.ID] {
					return k, nil
				}
			}
			return keys[len(keys)-1], nil
		}
	}
	// failFirst fails the first n attempts with status and records the key each attempt was sent on.
	failFirst := func(n, status int, sent *[]string) func(schemas.Key) (string, *schemas.BifrostError) {
		calls := 0
		return func(key schemas.Key) (string, *schemas.BifrostError) {
			*sent = append(*sent, key.Name)
			calls++
			if calls <= n {
				return "", createBifrostError("upstream refused", Ptr(status), nil, false)
			}
			return "success", nil
		}
	}
	for _, tc := range []struct {
		name        string
		keys        []schemas.Key
		failures    int
		status      int
		maxRetries  int
		wantKeys    []string
		wantPresent bool
		wantValue   bool
	}{
		{name: "a key that turns content off", keys: []schemas.Key{keyOff}, wantKeys: []string{"off"}, wantPresent: true, wantValue: true},
		{name: "a key that turns content on", keys: []schemas.Key{keyOn}, wantKeys: []string{"on"}, wantPresent: true, wantValue: false},
		{name: "a key that inherits stamps nothing", keys: []schemas.Key{keyInherit}, wantKeys: []string{"inherit"}},
		// A rate limit is a per-key failure, so the retry rotates onto the on key.
		{name: "off stays off after a retry onto an on key", keys: []schemas.Key{keyOff, keyOn}, failures: 1, status: 429, maxRetries: 2, wantKeys: []string{"off", "on"}, wantPresent: true, wantValue: true},
		// A 5xx is transient: the retry stays on the same key, which keeps its own decision.
		{name: "a transient retry stays on the same key", keys: []schemas.Key{keyOff, keyOn}, failures: 1, status: 503, maxRetries: 2, wantKeys: []string{"off", "off"}, wantPresent: true, wantValue: true},
		{name: "a failed request keeps the stamp", keys: []schemas.Key{keyOff}, failures: 10, status: 503, maxRetries: 0, wantKeys: []string{"off"}, wantPresent: true, wantValue: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			ctx.SetValue(schemas.BifrostContextKeyTracer, &schemas.NoOpTracer{})
			config := createTestConfig(tc.maxRetries, time.Millisecond, time.Millisecond)
			var sent []string
			_, _ = executeRequestWithRetries(ctx, config, failFirst(tc.failures, tc.status, &sent), inOrder(tc.keys...), schemas.ChatCompletionRequest, schemas.OpenAI, "gpt-4", nil, logger)
			if !slices.Equal(sent, tc.wantKeys) {
				t.Fatalf("attempts were sent on keys %v, want %v", sent, tc.wantKeys)
			}
			value, present := ctx.Value(schemas.BifrostContextKeyProviderKeyDisableContentLogging).(bool)
			if present != tc.wantPresent || value != tc.wantValue {
				t.Fatalf("provider key layer = (%v, present %v), want (%v, present %v)", value, present, tc.wantValue, tc.wantPresent)
			}
		})
	}
}

// Realtime and WebSocket sessions pick their key here rather than through the retry executor, and
// their turns are logged on the same context, so the key's content-logging decision is stamped at
// this selection too.
func TestSelectKeyForProviderRequestType_StampsProviderKeyContentLogging(t *testing.T) {
	account := NewMockAccount()
	account.AddProvider(schemas.OpenAI, 5, 1000)
	account.SetKeysForProvider(schemas.OpenAI, []schemas.Key{
		{ID: "key-off", Name: "Key Off", Value: *schemas.NewSecretVar("sk-off"), Models: schemas.WhiteList{"*"}, Weight: 1, DisableContentLogging: Ptr(true)},
	})
	bifrost, err := Init(context.Background(), schemas.BifrostConfig{Account: account, Logger: NewDefaultLogger(schemas.LogLevelError)})
	if err != nil {
		t.Fatalf("Init failed: %v", err)
	}
	t.Cleanup(bifrost.Shutdown)

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	key, err := bifrost.SelectKeyForProviderRequestType(ctx, schemas.RealtimeRequest, schemas.OpenAI, "gpt-4o-realtime-preview")
	if err != nil {
		t.Fatalf("SelectKeyForProviderRequestType: %v", err)
	}
	if key.ID != "key-off" {
		t.Fatalf("selected %q, want key-off", key.ID)
	}
	if got, _ := ctx.Value(schemas.BifrostContextKeyProviderKeyDisableContentLogging).(bool); !got {
		t.Fatalf("provider key layer = %v, want true", ctx.Value(schemas.BifrostContextKeyProviderKeyDisableContentLogging))
	}
}

// Test executeRequestWithRetries - retry limits
func TestExecuteRequestWithRetries_RetryLimits(t *testing.T) {
	config := createTestConfig(2, 100*time.Millisecond, 1*time.Second)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyTracer, &schemas.NoOpTracer{})
	logger := NewDefaultLogger(schemas.LogLevelError)
	t.Run("ExceedsMaxRetries", func(t *testing.T) {
		callCount := 0
		handler := func(_ schemas.Key) (string, *schemas.BifrostError) {
			callCount++
			// Always fail with retryable error
			return "", createBifrostError("rate limit exceeded", Ptr(429), nil, false)
		}

		result, err := executeRequestWithRetries(
			ctx,
			config,
			handler,
			nil,
			schemas.ChatCompletionRequest,
			schemas.OpenAI,
			"gpt-4",
			nil,
			logger,
		)

		// Should try: initial + 2 retries = 3 total attempts
		if callCount != 3 {
			t.Errorf("Expected 3 calls (initial + 2 retries), got %d", callCount)
		}
		if result != "" {
			t.Errorf("Expected empty result, got %s", result)
		}
		if err == nil {
			t.Fatal("Expected error after exceeding max retries")
		}
		if err.Error == nil {
			t.Fatal("Expected error structure, got nil")
		}
		if err.Error.Message != "rate limit exceeded" {
			t.Errorf("Expected rate limit error, got %s", err.Error.Message)
		}
	})
}

// Test executeRequestWithRetries - non-retryable errors
func TestExecuteRequestWithRetries_NonRetryableErrors(t *testing.T) {
	config := createTestConfig(3, 100*time.Millisecond, 1*time.Second)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyTracer, &schemas.NoOpTracer{})
	testCases := []struct {
		name  string
		error *schemas.BifrostError
	}{
		{
			name:  "BifrostError",
			error: createBifrostError("validation error", nil, nil, true),
		},
		{
			name:  "RequestCancelled",
			error: createBifrostError("request cancelled", nil, Ptr(schemas.ErrRequestCancelled), false),
		},
		{
			name:  "Non-retryable status code",
			error: createBifrostError("bad request", Ptr(400), nil, false),
		},
		{
			name:  "Non-retryable error message",
			error: createBifrostError("invalid model", nil, nil, false),
		},
	}
	logger := NewDefaultLogger(schemas.LogLevelError)
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			callCount := 0
			handler := func(_ schemas.Key) (string, *schemas.BifrostError) {
				callCount++
				return "", tc.error
			}

			result, err := executeRequestWithRetries(
				ctx,
				config,
				handler,
				nil,
				schemas.ChatCompletionRequest,
				schemas.OpenAI,
				"gpt-4",
				nil,
				logger,
			)

			if callCount != 1 {
				t.Errorf("Expected 1 call (no retries), got %d", callCount)
			}
			if result != "" {
				t.Errorf("Expected empty result, got %s", result)
			}
			if err != tc.error {
				t.Error("Expected original error to be returned")
			}
		})
	}
}

// Test executeRequestWithRetries - retryable conditions
func TestExecuteRequestWithRetries_RetryableConditions(t *testing.T) {
	config := createTestConfig(1, 100*time.Millisecond, 1*time.Second)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyTracer, &schemas.NoOpTracer{})
	testCases := []struct {
		name  string
		error *schemas.BifrostError
	}{
		{
			name:  "StatusCode_500",
			error: createBifrostError("internal server error", Ptr(500), nil, false),
		},
		{
			name:  "StatusCode_502",
			error: createBifrostError("bad gateway", Ptr(502), nil, false),
		},
		{
			name:  "StatusCode_503",
			error: createBifrostError("service unavailable", Ptr(503), nil, false),
		},
		{
			name:  "StatusCode_504",
			error: createBifrostError("gateway timeout", Ptr(504), nil, false),
		},
		{
			name:  "StatusCode_429",
			error: createBifrostError("too many requests", Ptr(429), nil, false),
		},
		{
			name:  "ErrProviderDoRequest",
			error: createBifrostError(schemas.ErrProviderDoRequest, nil, nil, false),
		},
		{
			name:  "RateLimitMessage",
			error: createBifrostError("rate limit exceeded", nil, nil, false),
		},
		{
			name:  "RateLimitType",
			error: createBifrostError("some error", nil, Ptr("rate_limit"), false),
		},
	}
	logger := NewDefaultLogger(schemas.LogLevelError)

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			callCount := 0
			handler := func(_ schemas.Key) (string, *schemas.BifrostError) {
				callCount++
				return "", tc.error
			}

			result, err := executeRequestWithRetries(
				ctx,
				config,
				handler,
				nil,
				schemas.ChatCompletionRequest,
				schemas.OpenAI,
				"gpt-4",
				nil,
				logger,
			)

			// Should try: initial + 1 retry = 2 total attempts
			if callCount != 2 {
				t.Errorf("Expected 2 calls (initial + 1 retry), got %d", callCount)
			}
			if result != "" {
				t.Errorf("Expected empty result, got %s", result)
			}
			if err != tc.error {
				t.Error("Expected original error to be returned")
			}
		})
	}
}

// Test calculateBackoff - exponential growth (base calculations without jitter)
func TestCalculateBackoff_ExponentialGrowth(t *testing.T) {
	config := createTestConfig(5, 100*time.Millisecond, 5*time.Second)

	// Test the base exponential calculation by checking that results fall within expected ranges
	// Since we can't easily mock rand.Float64, we'll test the bounds instead
	testCases := []struct {
		attempt     int
		minExpected time.Duration
		maxExpected time.Duration
	}{
		{0, 80 * time.Millisecond, 120 * time.Millisecond},    // 100ms ± 20%
		{1, 160 * time.Millisecond, 240 * time.Millisecond},   // 200ms ± 20%
		{2, 320 * time.Millisecond, 480 * time.Millisecond},   // 400ms ± 20%
		{3, 640 * time.Millisecond, 960 * time.Millisecond},   // 800ms ± 20%
		{4, 1280 * time.Millisecond, 1920 * time.Millisecond}, // 1600ms ± 20%
		{5, 2560 * time.Millisecond, 3840 * time.Millisecond}, // 3200ms ± 20%
		{10, 4 * time.Second, 6 * time.Second},                // should be capped at max (5s) ± 20%
	}

	for _, tc := range testCases {
		t.Run(fmt.Sprintf("Attempt_%d", tc.attempt), func(t *testing.T) {
			backoff := calculateBackoff(tc.attempt, config)
			if backoff < tc.minExpected || backoff > tc.maxExpected {
				t.Errorf("Backoff %v outside expected range [%v, %v]", backoff, tc.minExpected, tc.maxExpected)
			}
		})
	}
}

// Test calculateBackoff - jitter bounds
func TestCalculateBackoff_JitterBounds(t *testing.T) {
	config := createTestConfig(3, 100*time.Millisecond, 5*time.Second)

	// Test jitter bounds for multiple attempts
	for attempt := 0; attempt < 3; attempt++ {
		t.Run(fmt.Sprintf("Attempt_%d_JitterBounds", attempt), func(t *testing.T) {
			// Calculate expected base backoff
			baseBackoff := config.NetworkConfig.RetryBackoffInitial * time.Duration(1<<uint(attempt))
			if baseBackoff > config.NetworkConfig.RetryBackoffMax {
				baseBackoff = config.NetworkConfig.RetryBackoffMax
			}

			// Test multiple samples to verify jitter bounds
			for i := 0; i < 100; i++ {
				backoff := calculateBackoff(attempt, config)

				// Jitter should be ±20% (0.8 to 1.2 multiplier), but capped at configured max
				minExpected := time.Duration(float64(baseBackoff) * 0.8)
				maxExpected := min(time.Duration(float64(baseBackoff)*1.2), config.NetworkConfig.RetryBackoffMax)

				if backoff < minExpected || backoff > maxExpected {
					t.Errorf("Backoff %v outside expected range [%v, %v] for attempt %d",
						backoff, minExpected, maxExpected, attempt)
				}
			}
		})
	}
}

// Test calculateBackoff - max backoff cap
func TestCalculateBackoff_MaxBackoffCap(t *testing.T) {
	config := createTestConfig(10, 100*time.Millisecond, 500*time.Millisecond)

	// High attempt numbers should be capped at max backoff
	for attempt := 5; attempt < 10; attempt++ {
		backoff := calculateBackoff(attempt, config)

		// Jitter should never exceed the configured maximum
		if backoff > config.NetworkConfig.RetryBackoffMax {
			t.Errorf("Backoff %v exceeds configured max %v for attempt %d",
				backoff, config.NetworkConfig.RetryBackoffMax, attempt)
		}
	}
}

// Test IsRateLimitErrorMessage - all patterns
func TestIsRateLimitError_AllPatterns(t *testing.T) {
	// Test all patterns from rateLimitPatterns
	patterns := []string{
		"rate limit",
		"rate_limit",
		"ratelimit",
		"too many requests",
		"quota exceeded",
		"quota_exceeded",
		"request limit",
		"throttled",
		"throttling",
		"rate exceeded",
		"limit exceeded",
		"requests per",
		"rpm exceeded",
		"tpm exceeded",
		"tokens per minute",
		"requests per minute",
		"requests per second",
		"api rate limit",
		"usage limit",
		"concurrent requests limit",
		"burst_rate",
		"rate increased",
	}

	for _, pattern := range patterns {
		t.Run(fmt.Sprintf("Pattern_%s", strings.ReplaceAll(pattern, " ", "_")), func(t *testing.T) {
			// Test exact match
			if !IsRateLimitErrorMessage(pattern) {
				t.Errorf("Pattern '%s' should be detected as rate limit error", pattern)
			}

			// Test case insensitive - uppercase
			if !IsRateLimitErrorMessage(strings.ToUpper(pattern)) {
				t.Errorf("Uppercase pattern '%s' should be detected as rate limit error", strings.ToUpper(pattern))
			}

			// Test case insensitive - mixed case
			if !IsRateLimitErrorMessage(cases.Title(language.English).String(pattern)) {
				t.Errorf("Title case pattern '%s' should be detected as rate limit error", cases.Title(language.English).String(pattern))
			}

			// Test as part of larger message
			message := fmt.Sprintf("Error: %s occurred", pattern)
			if !IsRateLimitErrorMessage(message) {
				t.Errorf("Pattern '%s' in message '%s' should be detected", pattern, message)
			}

			// Test with prefix and suffix
			message = fmt.Sprintf("API call failed due to %s - please retry later", pattern)
			if !IsRateLimitErrorMessage(message) {
				t.Errorf("Pattern '%s' in complex message should be detected", pattern)
			}
		})
	}
}

// Test IsRateLimitErrorMessage - negative cases
func TestIsRateLimitError_NegativeCases(t *testing.T) {
	negativeCases := []string{
		"",
		"invalid request",
		"authentication failed",
		"model not found",
		"internal server error",
		"bad gateway",
		"service unavailable",
		"timeout",
		"connection refused",
		"rate",     // partial match shouldn't trigger
		"limit",    // partial match shouldn't trigger
		"quota",    // partial match shouldn't trigger
		"throttle", // partial match shouldn't trigger (need 'throttled' or 'throttling')
	}

	for _, testCase := range negativeCases {
		t.Run(fmt.Sprintf("Negative_%s", strings.ReplaceAll(testCase, " ", "_")), func(t *testing.T) {
			if IsRateLimitErrorMessage(testCase) {
				t.Errorf("Message '%s' should NOT be detected as rate limit error", testCase)
			}
		})
	}
}

// Test IsRateLimitErrorMessage - edge cases
func TestIsRateLimitError_EdgeCases(t *testing.T) {
	t.Run("EmptyString", func(t *testing.T) {
		if IsRateLimitErrorMessage("") {
			t.Error("Empty string should not be detected as rate limit error")
		}
	})

	t.Run("OnlyWhitespace", func(t *testing.T) {
		if IsRateLimitErrorMessage("   \t\n  ") {
			t.Error("Whitespace-only string should not be detected as rate limit error")
		}
	})

	t.Run("UnicodeCharacters", func(t *testing.T) {
		// Test with unicode characters that might affect case conversion
		message := "RATE LIMIT exceeded 🚫"
		if !IsRateLimitErrorMessage(message) {
			t.Error("Message with unicode should still detect rate limit pattern")
		}
	})

	t.Run("DashScopeErrorCode", func(t *testing.T) {
		// DashScope returns "limit_burst_rate" as the error code
		if !IsRateLimitErrorMessage("limit_burst_rate") {
			t.Error("DashScope error code 'limit_burst_rate' should be detected as rate limit error")
		}
	})

	t.Run("DashScopeErrorMessage", func(t *testing.T) {
		// DashScope returns this as the error message
		if !IsRateLimitErrorMessage("Request rate increased too quickly, please slow down and try again") {
			t.Error("DashScope error message should be detected as rate limit error")
		}
	})
}

// Test retry logging and attempt counting
func TestExecuteRequestWithRetries_LoggingAndCounting(t *testing.T) {
	config := createTestConfig(2, 50*time.Millisecond, 1*time.Second)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyTracer, &schemas.NoOpTracer{})
	// Capture calls and timing for verification
	var attemptCounts []int
	callCount := 0

	handler := func(_ schemas.Key) (string, *schemas.BifrostError) {
		callCount++
		attemptCounts = append(attemptCounts, callCount)

		if callCount <= 2 {
			// First two calls fail with retryable error
			return "", createBifrostError("rate limit exceeded", Ptr(429), nil, false)
		}
		// Third call succeeds
		return "success", nil
	}
	logger := NewDefaultLogger(schemas.LogLevelError)

	result, err := executeRequestWithRetries(
		ctx,
		config,
		handler,
		nil,
		schemas.ChatCompletionRequest,
		schemas.OpenAI,
		"gpt-4",
		nil,
		logger,
	)

	// Verify call progression
	if len(attemptCounts) != 3 {
		t.Errorf("Expected 3 attempts, got %d", len(attemptCounts))
	}

	for i, count := range attemptCounts {
		if count != i+1 {
			t.Errorf("Attempt %d should have call count %d, got %d", i, i+1, count)
		}
	}

	if result != "success" {
		t.Errorf("Expected success result, got %s", result)
	}

	if err != nil {
		t.Errorf("Expected no error, got %v", err)
	}
}

// TestCreateBaseProvider_CustomTypesafeBase pins that typesafe is accepted as a
// custom provider base and that the provider answers to the custom name, while
// a base outside SupportedBaseProviders is still refused.
func TestCreateBaseProvider_CustomTypesafeBase(t *testing.T) {
	bifrost := &Bifrost{logger: NewDefaultLogger(schemas.LogLevelError)}
	provider, err := bifrost.createBaseProvider("my-typesafe", &schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{BaseURL: "http://127.0.0.1:1", DefaultRequestTimeoutInSeconds: 1},
		CustomProviderConfig: &schemas.CustomProviderConfig{
			BaseProviderType: schemas.Typesafe,
		},
	})
	if err != nil {
		t.Fatalf("typesafe must be a supported base provider: %v", err)
	}
	if provider.GetProviderKey() != schemas.ModelProvider("my-typesafe") {
		t.Fatalf("expected custom provider key my-typesafe, got %q", provider.GetProviderKey())
	}

	_, err = bifrost.createBaseProvider("my-vertex", &schemas.ProviderConfig{
		CustomProviderConfig: &schemas.CustomProviderConfig{BaseProviderType: schemas.Vertex},
	})
	if err == nil || !strings.Contains(err.Error(), "unsupported base provider type") {
		t.Fatalf("vertex is not a supported base provider, got err=%v", err)
	}
}

func TestHandleProviderRequest_OCROperationNotAllowed(t *testing.T) {
	providerConfig := &schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{
			BaseURL:                        "http://127.0.0.1:1",
			DefaultRequestTimeoutInSeconds: 1,
		},
		CustomProviderConfig: &schemas.CustomProviderConfig{
			CustomProviderKey: "custom-mistral",
			BaseProviderType:  schemas.Mistral,
			AllowedRequests:   &schemas.AllowedRequests{},
		},
	}
	provider := mistralprovider.NewMistralProvider(providerConfig, NewDefaultLogger(schemas.LogLevelError))
	if provider.GetProviderKey() != schemas.ModelProvider("custom-mistral") {
		t.Fatalf("expected custom provider key, got %q", provider.GetProviderKey())
	}
	bifrost := &Bifrost{}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	request := &ChannelMessage{
		Context: ctx,
		BifrostRequest: schemas.BifrostRequest{
			RequestType: schemas.OCRRequest,
			OCRRequest: &schemas.BifrostOCRRequest{
				Model: "custom-mistral/mistral-ocr-latest",
				Document: schemas.OCRDocument{
					Type:        schemas.OCRDocumentTypeDocumentURL,
					DocumentURL: Ptr("https://example.com/doc.pdf"),
				},
			},
		},
	}

	response, err := bifrost.handleProviderRequest(provider, providerConfig, request, schemas.Key{}, nil)
	if response != nil {
		t.Fatalf("expected nil response, got %#v", response)
	}
	if err == nil {
		t.Fatal("expected unsupported operation error, got nil")
	}
	if err.Error == nil {
		t.Fatal("expected detailed error, got nil")
	}
	if err.Error.Code == nil || *err.Error.Code != "unsupported_operation" {
		t.Fatalf("expected unsupported_operation code, got %#v", err.Error.Code)
	}
	if err.ExtraFields.Provider != schemas.ModelProvider("custom-mistral") {
		t.Fatalf("expected custom provider name, got %q", err.ExtraFields.Provider)
	}
	if err.ExtraFields.RequestType != schemas.OCRRequest {
		t.Fatalf("expected OCR request type, got %q", err.ExtraFields.RequestType)
	}
	if err.ExtraFields.OriginalModelRequested != "custom-mistral/mistral-ocr-latest" {
		t.Fatalf("expected model to be preserved, got %q", err.ExtraFields.OriginalModelRequested)
	}
}

// An integration that decodes a body without messages builds an empty, non-nil Input; it must
// be rejected as a 400 before dispatch, where the Responses conversion would panic on it.
func TestChatCompletionRequest_EmptyInputRejected(t *testing.T) {
	// A bare Bifrost has no request pools, so a request that slips past the guard panics.
	guard := func(call func() *schemas.BifrostError) (err *schemas.BifrostError, passed bool) {
		defer func() { passed = recover() != nil }()
		return call(), false
	}
	bifrost := &Bifrost{}
	for _, input := range [][]schemas.ChatMessage{nil, {}} {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		req := &schemas.BifrostChatRequest{Provider: schemas.OpenAI, Model: "gpt-5.6-luna", Input: input}

		err, passed := guard(func() *schemas.BifrostError { _, err := bifrost.ChatCompletionRequest(ctx, req); return err })
		if passed || err == nil || err.EffectiveHTTPStatus() != http.StatusBadRequest {
			t.Fatalf("chat: expected 400 for input %#v, got err=%v passedGuard=%v", input, err, passed)
		}
		err, passed = guard(func() *schemas.BifrostError { _, err := bifrost.ChatCompletionStreamRequest(ctx, req); return err })
		if passed || err == nil || err.EffectiveHTTPStatus() != http.StatusBadRequest {
			t.Fatalf("chat stream: expected 400 for input %#v, got err=%v passedGuard=%v", input, err, passed)
		}
	}
}

// https://github.com/maximhq/bifrost/issues/6784: an OpenAI-compatible upstream that ends
// generation on finish_reason, never sends [DONE] and then parks the connection behind SSE
// heartbeats holds the stream open indefinitely — heartbeat bytes reset the idle timer without
// making semantic progress. custom_provider_config.does_not_send_done_marker is the operator's
// declaration that finish_reason is terminal for this upstream; this pins the whole path, from
// the account config through the per-attempt context stamp to the provider's read loop.
func TestCustomProviderDoesNotSendDoneMarkerEndsParkedStream(t *testing.T) {
	const chunk = `data: {"id":"chatcmpl-repro","object":"chat.completion.chunk","created":1,"model":"repro-model",` +
		`"choices":[{"index":0,"delta":{"content":"hello"},"finish_reason":null}]}` + "\n\n" +
		`data: {"id":"chatcmpl-repro","object":"chat.completion.chunk","created":1,"model":"repro-model",` +
		`"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}` + "\n\n"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl, ok := w.(http.Flusher)
		if !ok {
			return
		}
		if _, err := w.Write([]byte(chunk)); err != nil {
			return
		}
		fl.Flush()

		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-r.Context().Done():
				return
			case <-ticker.C:
				if _, err := w.Write([]byte(": ping\n\n")); err != nil {
					return
				}
				fl.Flush()
			}
		}
	}))
	defer server.Close()

	const customProvider = schemas.ModelProvider("custom-openai")
	account := NewMockAccount()
	account.AddProviderWithBaseURL(customProvider, 1, 1, server.URL)
	account.configs[customProvider].NetworkConfig.MaxRetries = 0
	account.SetCustomProviderConfig(customProvider, &schemas.CustomProviderConfig{
		BaseProviderType:      schemas.OpenAI,
		DoesNotSendDoneMarker: true,
	})
	account.SetKeysForProvider(customProvider, []schemas.Key{
		{ID: "custom-key", Value: *schemas.NewSecretVar("sk-custom"), Models: schemas.WhiteList{"*"}, Weight: 100},
	})

	client := newStreamTestClient(t, account)
	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()

	stream, bifrostErr := client.ChatCompletionStreamRequest(ctx, &schemas.BifrostChatRequest{
		Provider: customProvider,
		Model:    "repro-model",
		Input: []schemas.ChatMessage{{
			Role:    schemas.ChatMessageRoleUser,
			Content: &schemas.ChatMessageContent{ContentStr: Ptr("hi")},
		}},
	})
	if bifrostErr != nil {
		t.Fatalf("stream request failed: %v", bifrostErr)
	}

	type drained struct {
		content string
		errs    []string
	}
	done := make(chan drained, 1)
	go func() {
		content, errs := drainChatStream(stream)
		done <- drained{content: content, errs: errs}
	}()

	select {
	case result := <-done:
		if len(result.errs) > 0 {
			t.Fatalf("stream carried errors: %v", result.errs)
		}
		if result.content != "hello" {
			t.Errorf("expected the streamed content to survive the early break, got %q", result.content)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("stream never terminated: does_not_send_done_marker did not reach the provider read loop")
	}
}

// TestExecuteRequestWithRetries_529RetriesSameKeyWithoutRotation pins the behavior behind the
// transient classification. TestClassifyFailure_StatusOnly only proves 529 is *classified* as
// transient; this proves executeRequestWithRetries acts on that classification (retry on the
// same key, with no rotation), which is the part that would actually regress.
//
// 529 is Anthropic's overloaded_error: "the API experiences high traffic across all users"
// (platform.claude.com/docs/en/api/errors). It says nothing about this credential, so rotating
// would burn every key in the pool on a condition none of them can avoid.
func TestExecuteRequestWithRetries_529RetriesSameKeyWithoutRotation(t *testing.T) {
	config := createTestConfig(2, 0, 0)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyTracer, &schemas.NoOpTracer{})
	logger := NewDefaultLogger(schemas.LogLevelError)

	keyA := schemas.Key{ID: "key-a", Name: "Key A", Value: *schemas.NewSecretVar("sk-a"), Weight: 1}
	keyB := schemas.Key{ID: "key-b", Name: "Key B", Value: *schemas.NewSecretVar("sk-b"), Weight: 1}

	// Rotation-capable provider: it hands out key-b the moment key-a is marked used or dead.
	// A nil keyProvider would make this test vacuous — the rotation path is what's under test.
	keyProvider := func(usedKeyIDs, deadKeyIDs map[string]bool) (schemas.Key, error) {
		if usedKeyIDs[keyA.ID] || deadKeyIDs[keyA.ID] {
			return keyB, nil
		}
		return keyA, nil
	}

	var seenKeyIDs []string
	callCount := 0
	handler := func(k schemas.Key) (string, *schemas.BifrostError) {
		seenKeyIDs = append(seenKeyIDs, k.ID)
		callCount++
		if callCount == 1 {
			return "", createBifrostError("overloaded_error", Ptr(529), Ptr("overloaded_error"), false)
		}
		return "recovered", nil
	}

	result, err := executeRequestWithRetries(ctx, config, handler, keyProvider,
		schemas.ChatCompletionRequest, schemas.Anthropic, "claude-sonnet-4-5", nil, logger)

	if err != nil {
		t.Fatalf("expected 529 to be retried to success, got error: %v", err)
	}
	if result != "recovered" {
		t.Errorf("expected 'recovered', got %q", result)
	}
	if len(seenKeyIDs) != 2 {
		t.Fatalf("expected 2 attempts (529 then success), got %d: %v", len(seenKeyIDs), seenKeyIDs)
	}
	for i, id := range seenKeyIDs {
		if id != keyA.ID {
			t.Errorf("attempt %d used %s, expected the same key %s throughout (sequence: %v); "+
				"529 is capacity-wide and must not rotate credentials", i+1, id, keyA.ID, seenKeyIDs)
		}
	}
}

// Benchmark calculateBackoff performance
func BenchmarkCalculateBackoff(b *testing.B) {
	config := createTestConfig(10, 100*time.Millisecond, 5*time.Second)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		calculateBackoff(i%10, config)
	}
}

// BenchmarkReadyHeldStreamCommit measures what the held-stream commit signal adds per stream
// attempt, on the chunk that commits it. An ungated stream (nothing paused it) pays one context
// lookup; only a held stream also marks the watch, which the gate then consumes.
func BenchmarkReadyHeldStreamCommit(b *testing.B) {
	newCtx := func() *schemas.BifrostContext {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyRequestID, "req")
		ctx.SetValue(schemas.BifrostContextKeyTraceID, "trace")
		return ctx
	}
	b.Run("ungated", func(b *testing.B) {
		ctx := newCtx()
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			readyHeldStreamCommit(ctx)
		}
	})
	b.Run("held", func(b *testing.B) {
		ctx := newCtx()
		ctx.SetValue(schemas.BifrostContextKeyStreamGated, true)
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			readyHeldStreamCommit(ctx)
			ctx.ConsumeStreamCommitWatch()
		}
	})
}

// BenchmarkAgentContinuationChecksOnPlainRequest measures what the MCP agent-loop continuation
// and MCP-instructions cache-placement checks add to a request that uses neither: one context
// lookup each, expected to allocate nothing.
func BenchmarkAgentContinuationChecksOnPlainRequest(b *testing.B) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyRequestedModel, "gpt-4o-mini")
	input := []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}}}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if agentContinuationRoute(ctx) != nil || injectedMCPInstructionsChatIndex(ctx, input) != -1 {
			b.Fatal("plain request read as an agent continuation")
		}
	}
}

// Benchmark IsRateLimitErrorMessage performance
func BenchmarkIsRateLimitError(b *testing.B) {
	messages := []string{
		"rate limit exceeded",
		"too many requests",
		"quota exceeded",
		"throttled by provider",
		"API rate limit reached",
		"not a rate limit error",
		"authentication failed",
		"model not found",
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		IsRateLimitErrorMessage(messages[i%len(messages)])
	}
}

// Mock Account implementation for testing UpdateProvider
type MockAccount struct {
	mu         sync.RWMutex
	configs    map[schemas.ModelProvider]*schemas.ProviderConfig
	keys       map[schemas.ModelProvider][]schemas.Key
	mcpClients []*schemas.MCPClientConfig // in the order they were added
	// keyLookups counts GetKeysForProvider calls per provider
	keyLookups sync.Map
}

func NewMockAccount() *MockAccount {
	return &MockAccount{
		configs: make(map[schemas.ModelProvider]*schemas.ProviderConfig),
		keys:    make(map[schemas.ModelProvider][]schemas.Key),
	}
}

func (ma *MockAccount) AddProvider(provider schemas.ModelProvider, concurrency int, bufferSize int) {
	ma.AddProviderWithBaseURL(provider, concurrency, bufferSize, "")
}

func (ma *MockAccount) AddProviderWithBaseURL(provider schemas.ModelProvider, concurrency int, bufferSize int, baseURL string) {
	ma.mu.Lock()
	defer ma.mu.Unlock()
	ma.configs[provider] = &schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{
			BaseURL:                        baseURL,
			DefaultRequestTimeoutInSeconds: 300,
			MaxRetries:                     3,
			RetryBackoffInitial:            500 * time.Millisecond,
			RetryBackoffMax:                5 * time.Second,
		},
		ConcurrencyAndBufferSize: schemas.ConcurrencyAndBufferSize{
			Concurrency: concurrency,
			BufferSize:  bufferSize,
		},
	}

	ma.keys[provider] = []schemas.Key{
		{
			ID:     fmt.Sprintf("test-key-%s", provider),
			Value:  *schemas.NewSecretVar(fmt.Sprintf("sk-test-%s", provider)),
			Weight: 100,
		},
	}
}

func (ma *MockAccount) UpdateProviderConfig(provider schemas.ModelProvider, concurrency int, bufferSize int) {
	ma.mu.Lock()
	defer ma.mu.Unlock()
	if config, exists := ma.configs[provider]; exists {
		config.ConcurrencyAndBufferSize.Concurrency = concurrency
		config.ConcurrencyAndBufferSize.BufferSize = bufferSize
	}
}

func (ma *MockAccount) GetConfiguredProviders() ([]schemas.ModelProvider, error) {
	ma.mu.RLock()
	defer ma.mu.RUnlock()
	providers := make([]schemas.ModelProvider, 0, len(ma.configs))
	for provider := range ma.configs {
		providers = append(providers, provider)
	}
	return providers, nil
}

func (ma *MockAccount) GetConfigForProvider(provider schemas.ModelProvider) (*schemas.ProviderConfig, error) {
	ma.mu.RLock()
	defer ma.mu.RUnlock()
	if config, exists := ma.configs[provider]; exists {
		// Return a copy to simulate real behavior
		configCopy := *config
		return &configCopy, nil
	}
	return nil, fmt.Errorf("provider %s not configured", provider)
}

// AddMCPClients configures MCP clients on the account, for ConnectConfiguredMCPClients to dial.
func (ma *MockAccount) AddMCPClients(clients ...*schemas.MCPClientConfig) {
	ma.mu.Lock()
	defer ma.mu.Unlock()
	ma.mcpClients = append(ma.mcpClients, clients...)
}

// SetMCPClient stores client as the record for its ID, replacing the record added with that ID or
// adding it last. A record is read-only once stored: to edit a client, store a changed copy.
func (ma *MockAccount) SetMCPClient(client *schemas.MCPClientConfig) {
	ma.mu.Lock()
	defer ma.mu.Unlock()
	for i, existing := range ma.mcpClients {
		if existing.ID == client.ID {
			ma.mcpClients[i] = client
			return
		}
	}
	ma.mcpClients = append(ma.mcpClients, client)
}

// addMCPClient stores client on b's MockAccount and adds it, as a caller writes the client's
// configuration and then adds the client by ID.
func addMCPClient(ctx context.Context, b *Bifrost, client *schemas.MCPClientConfig) error {
	account, ok := b.account.(*MockAccount)
	if !ok {
		return fmt.Errorf("addMCPClient: the Bifrost account is a %T, not a *MockAccount", b.account)
	}
	account.SetMCPClient(client)
	return b.AddMCPClient(ctx, client.ID)
}

// GetConfiguredMCPClients lists the IDs of the MCP clients added with AddMCPClients.
func (ma *MockAccount) GetConfiguredMCPClients() ([]string, error) {
	ma.mu.RLock()
	defer ma.mu.RUnlock()
	ids := make([]string, 0, len(ma.mcpClients))
	for _, client := range ma.mcpClients {
		ids = append(ids, client.ID)
	}
	return ids, nil
}

// GetConfigForMCPClient returns the MCP client added with this ID.
func (ma *MockAccount) GetConfigForMCPClient(clientID string) (*schemas.MCPClientConfig, error) {
	ma.mu.RLock()
	defer ma.mu.RUnlock()
	for _, client := range ma.mcpClients {
		if client.ID == clientID {
			return client, nil
		}
	}
	return nil, fmt.Errorf("MCP client %s not configured", clientID)
}

// GetConfigForMCPClientByName returns the MCP client added with this name.
func (ma *MockAccount) GetConfigForMCPClientByName(name string) (*schemas.MCPClientConfig, error) {
	ma.mu.RLock()
	defer ma.mu.RUnlock()
	for _, client := range ma.mcpClients {
		if client.Name == name {
			return client, nil
		}
	}
	return nil, fmt.Errorf("MCP client %s not configured", name)
}

func (ma *MockAccount) GetKeysForProvider(ctx context.Context, provider schemas.ModelProvider) ([]schemas.Key, error) {
	counter, _ := ma.keyLookups.LoadOrStore(provider, &atomic.Int64{})
	counter.(*atomic.Int64).Add(1)

	ma.mu.RLock()
	defer ma.mu.RUnlock()
	if keys, exists := ma.keys[provider]; exists {
		return keys, nil
	}
	return nil, fmt.Errorf("no keys for provider %s", provider)
}

func (ma *MockAccount) SetKeysForProvider(provider schemas.ModelProvider, keys []schemas.Key) {
	ma.mu.Lock()
	defer ma.mu.Unlock()
	ma.keys[provider] = keys
}

func (ma *MockAccount) SetCustomProviderConfig(provider schemas.ModelProvider, customConfig *schemas.CustomProviderConfig) {
	ma.mu.Lock()
	defer ma.mu.Unlock()
	if config, exists := ma.configs[provider]; exists {
		config.CustomProviderConfig = customConfig
	}
}

func (ma *MockAccount) KeyLookupCount(provider schemas.ModelProvider) int64 {
	if counter, ok := ma.keyLookups.Load(provider); ok {
		return counter.(*atomic.Int64).Load()
	}
	return 0
}

type countingTracer struct {
	schemas.NoOpTracer
	flushed atomic.Int32
}

func (t *countingTracer) CreateTrace(_ string, _ ...string) string {
	return "trace-ws-final"
}

func (t *countingTracer) CompleteAndFlushTrace(_ string) {
	t.flushed.Add(1)
}

func TestFilterProvidersByContext(t *testing.T) {
	providers := []schemas.ModelProvider{
		schemas.OpenAI,
		schemas.Anthropic,
		schemas.Mistral,
	}

	t.Run("no context filter keeps all providers", func(t *testing.T) {
		filtered := filterProvidersByContext(nil, providers)
		if len(filtered) != len(providers) {
			t.Fatalf("expected all providers, got %v", filtered)
		}
	})

	t.Run("available providers restrict list models fanout", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyAvailableProviders, []schemas.ModelProvider{schemas.Anthropic})

		filtered := filterProvidersByContext(ctx, providers)
		if len(filtered) != 1 || filtered[0] != schemas.Anthropic {
			t.Fatalf("expected only anthropic, got %v", filtered)
		}
	})

	t.Run("empty available providers denies all providers", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyAvailableProviders, []schemas.ModelProvider{})

		filtered := filterProvidersByContext(ctx, providers)
		if len(filtered) != 0 {
			t.Fatalf("expected no providers, got %v", filtered)
		}
	})

	t.Run("malformed available providers fails closed", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyAvailableProviders, "openai")

		filtered := filterProvidersByContext(ctx, providers)
		if len(filtered) != 0 {
			t.Fatalf("expected no providers for malformed context value, got %v", filtered)
		}
	})
}

// TestListAllModels_CustomProviderAllowedRequestsGate covers the fan-out gate:
// a custom provider that disables list_models via allowed_requests must not be
// dispatched at all, while providers that allow it — explicitly or by leaving
// AllowedRequests nil, which permits every operation — still report their models.
// The key lookup count is what separates "skipped" from "dispatched and bounced":
// both end up contributing no models to the aggregated response.
func TestListAllModels_CustomProviderAllowedRequestsGate(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"object":"list","data":[{"id":"model-a","object":"model","created":0,"owned_by":"test"}]}`)
	}))
	defer server.Close()

	tests := []struct {
		name            string
		provider        schemas.ModelProvider
		allowedRequests *schemas.AllowedRequests
		wantDispatched  bool
	}{
		{
			name:            "nil allowed requests allows all operations",
			provider:        schemas.ModelProvider("custom-openai-nil"),
			allowedRequests: nil,
			wantDispatched:  true,
		},
		{
			name:            "list models explicitly allowed",
			provider:        schemas.ModelProvider("custom-openai-allowed"),
			allowedRequests: &schemas.AllowedRequests{ListModels: true},
			wantDispatched:  true,
		},
		{
			name:            "list models explicitly disallowed",
			provider:        schemas.ModelProvider("custom-openai-gated"),
			allowedRequests: &schemas.AllowedRequests{ListModels: false},
			wantDispatched:  false,
		},
	}

	// All cases share one fan-out so the gate is exercised the way it runs in
	// production: a mix of gated and ungated providers in a single pass.
	account := NewMockAccount()
	for _, tt := range tests {
		account.AddProviderWithBaseURL(tt.provider, 1, 1, server.URL)
		account.SetKeysForProvider(tt.provider, []schemas.Key{
			{
				ID:     fmt.Sprintf("test-key-%s", tt.provider),
				Value:  *schemas.NewSecretVar(fmt.Sprintf("sk-test-%s", tt.provider)),
				Models: schemas.WhiteList{"*"},
				Weight: 100,
			},
		})
		account.SetCustomProviderConfig(tt.provider, &schemas.CustomProviderConfig{
			BaseProviderType: schemas.OpenAI,
			AllowedRequests:  tt.allowedRequests,
		})
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	client, err := Init(ctx, schemas.BifrostConfig{
		Account: account,
		Logger:  NewDefaultLogger(schemas.LogLevelError),
	})
	if err != nil {
		t.Fatalf("Error initializing Bifrost: %v", err)
	}
	defer client.Shutdown()

	response, bifrostErr := client.ListAllModels(ctx, &schemas.BifrostListModelsRequest{})
	if bifrostErr != nil {
		t.Fatalf("ListAllModels returned error: %v", bifrostErr)
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			keyLookups := account.KeyLookupCount(tt.provider)
			foundModels := false
			for _, model := range response.Data {
				if strings.HasPrefix(model.ID, string(tt.provider)+"/") {
					foundModels = true
					break
				}
			}

			if tt.wantDispatched {
				if keyLookups == 0 {
					t.Error("expected provider to be dispatched, got 0 key lookups")
				}
				if !foundModels {
					t.Errorf("expected models from provider, got %+v", response.Data)
				}
				return
			}

			if keyLookups != 0 {
				t.Errorf("expected provider to be skipped before key selection, got %d key lookups", keyLookups)
			}
			if foundModels {
				t.Errorf("expected no models from skipped provider, got %+v", response.Data)
			}
		})
	}
}

func TestRunStreamPreHooks_FinalChunkFlushesTrace(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	account := NewMockAccount()
	tracer := &countingTracer{}

	client, err := Init(ctx, schemas.BifrostConfig{
		Account: account,
		Tracer:  tracer,
		Logger:  NewDefaultLogger(schemas.LogLevelError),
	})
	if err != nil {
		t.Fatalf("Error initializing Bifrost: %v", err)
	}
	defer client.Shutdown()

	hooks, bifrostErr := client.RunStreamPreHooks(ctx, &schemas.BifrostRequest{
		RequestType: schemas.WebSocketResponsesRequest,
		ResponsesRequest: &schemas.BifrostResponsesRequest{
			Provider: schemas.OpenAI,
			Model:    "gpt-4o-mini",
		},
	})
	if bifrostErr != nil {
		t.Fatalf("RunStreamPreHooks returned error: %v", bifrostErr)
	}
	defer hooks.Cleanup()

	ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
	_, bifrostErr = hooks.PostHookRunner(ctx, &schemas.BifrostResponse{
		ResponsesResponse: &schemas.BifrostResponsesResponse{
			Object:    "response",
			CreatedAt: int(time.Now().Unix()),
			Model:     "gpt-4o-mini",
		},
	}, nil)
	if bifrostErr != nil {
		t.Fatalf("PostHookRunner returned error: %v", bifrostErr)
	}

	if tracer.flushed.Load() != 1 {
		t.Fatalf("expected trace flush count 1, got %d", tracer.flushed.Load())
	}
}

// passthroughBodyRewritingPlugin replaces the request in PreLLMHook with a new passthrough
// request carrying a different body, the way a guardrail redacts a passthrough turn.
type passthroughBodyRewritingPlugin struct {
	body []byte
}

func (p *passthroughBodyRewritingPlugin) GetName() string { return "passthrough-body-rewriting" }
func (p *passthroughBodyRewritingPlugin) Cleanup() error  { return nil }
func (p *passthroughBodyRewritingPlugin) PreRequestHook(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) error {
	return nil
}
func (p *passthroughBodyRewritingPlugin) PreLLMHook(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) (*schemas.BifrostRequest, *schemas.LLMPluginShortCircuit, error) {
	rewritten := *req.PassthroughRequest
	rewritten.Body = p.body
	return &schemas.BifrostRequest{RequestType: req.RequestType, PassthroughRequest: &rewritten}, nil, nil
}
func (p *passthroughBodyRewritingPlugin) PostLLMHook(ctx *schemas.BifrostContext, resp *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError, error) {
	return resp, bifrostErr, nil
}

// TestRunStreamPreHooks_ReturnsPreHookRequest pins that a request a pre-hook replaces comes back
// on WSStreamHooks.Request, so a websocket relay forwards the rewritten body instead of the frame
// it received. With no plugin rewriting, the original request comes back unchanged.
func TestRunStreamPreHooks_ReturnsPreHookRequest(t *testing.T) {
	original := []byte(`{"type":"response.create","model":"gpt-5","input":"secret"}`)
	rewrittenBody := []byte(`{"type":"response.create","model":"gpt-5","input":"[redacted]"}`)
	newRequest := func() *schemas.BifrostRequest {
		return &schemas.BifrostRequest{
			RequestType: schemas.PassthroughStreamRequest,
			PassthroughRequest: &schemas.BifrostPassthroughRequest{
				Method:   "POST",
				Path:     "/backend-api/codex/responses",
				Body:     original,
				Provider: schemas.OpenAI,
				Model:    "gpt-5",
			},
		}
	}

	t.Run("rewritten", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		client, err := Init(ctx, schemas.BifrostConfig{
			Account:    NewMockAccount(),
			Logger:     NewNoOpLogger(),
			LLMPlugins: []schemas.LLMPlugin{&passthroughBodyRewritingPlugin{body: rewrittenBody}},
		})
		if err != nil {
			t.Fatalf("Error initializing Bifrost: %v", err)
		}
		defer client.Shutdown()

		req := newRequest()
		hooks, bifrostErr := client.RunStreamPreHooks(ctx, req)
		if bifrostErr != nil {
			t.Fatalf("RunStreamPreHooks returned error: %v", bifrostErr)
		}
		defer hooks.Cleanup()
		if hooks.Request == nil || hooks.Request == req {
			t.Fatalf("expected the pre-hook's replacement request, got %p (original %p)", hooks.Request, req)
		}
		if got := string(hooks.Request.PassthroughRequest.Body); got != string(rewrittenBody) {
			t.Fatalf("expected rewritten body %s, got %s", rewrittenBody, got)
		}
		if got := string(req.PassthroughRequest.Body); got != string(original) {
			t.Fatalf("original request body changed to %s", got)
		}
	})

	t.Run("unchanged", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		client, err := Init(ctx, schemas.BifrostConfig{Account: NewMockAccount(), Logger: NewNoOpLogger()})
		if err != nil {
			t.Fatalf("Error initializing Bifrost: %v", err)
		}
		defer client.Shutdown()

		req := newRequest()
		hooks, bifrostErr := client.RunStreamPreHooks(ctx, req)
		if bifrostErr != nil {
			t.Fatalf("RunStreamPreHooks returned error: %v", bifrostErr)
		}
		defer hooks.Cleanup()
		if hooks.Request != req {
			t.Fatalf("expected the original request back when no plugin rewrites it")
		}
	})
}

// mockKVStore implements SessionAffinityStore for session stickiness tests, keeping each
// value with the TTL it was written with so tests can check both.
type mockKVStore struct {
	mu   sync.RWMutex
	data map[string]struct {
		value string
		ttl   time.Duration
	}
}

// newMockKVStore returns an empty store.
func newMockKVStore() *mockKVStore {
	return &mockKVStore{data: make(map[string]struct {
		value string
		ttl   time.Duration
	})}
}

// Get implements SessionAffinityStore.
func (m *mockKVStore) Get(key string) (string, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	e, ok := m.data[key]
	return e.value, ok
}

// PutWithTTL implements SessionAffinityStore.
func (m *mockKVStore) PutWithTTL(key, value string, ttl time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.data[key] = struct {
		value string
		ttl   time.Duration
	}{value: value, ttl: ttl}
}

// PutIfAbsent implements SessionAffinityStore.
func (m *mockKVStore) PutIfAbsent(key, value string, ttl time.Duration) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.data[key]; ok {
		return false
	}
	m.data[key] = struct {
		value string
		ttl   time.Duration
	}{value: value, ttl: ttl}
	return true
}

// Delete implements SessionAffinityStore.
func (m *mockKVStore) Delete(key string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.data, key)
}

// Test selectKeyFromProviderForModelWithPool with session stickiness: nothing is bound until a
// request is served, and a bound key then comes back alone with rotation off.
func TestSelectKeyFromProviderForModel_SessionStickiness(t *testing.T) {
	kvStore := newMockKVStore()
	account := NewMockAccount()
	account.AddProvider(schemas.OpenAI, 5, 1000)
	// Use 2 keys so the pool can rotate (single key returns early)
	account.SetKeysForProvider(schemas.OpenAI, []schemas.Key{
		{ID: "key-a", Name: "Key A", Value: *schemas.NewSecretVar("sk-a"), Models: schemas.WhiteList{"*"}, Weight: 1},
		{ID: "key-b", Name: "Key B", Value: *schemas.NewSecretVar("sk-b"), Models: schemas.WhiteList{"*"}, Weight: 1},
	})

	var keySelectorCalls int
	deterministicSelector := func(ctx *schemas.BifrostContext, keys []schemas.Key, _ schemas.ModelProvider, _ string) (schemas.Key, error) {
		keySelectorCalls++
		return keys[0], nil // always return first key
	}

	ctx := context.Background()
	bifrost, err := Init(ctx, schemas.BifrostConfig{
		Account:         account,
		Logger:          NewDefaultLogger(schemas.LogLevelError),
		SessionAffinity: storeAffinity(kvStore),
		KeySelector:     deterministicSelector,
	})
	if err != nil {
		t.Fatalf("Init failed: %v", err)
	}

	bfCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	bfCtx.SetValue(schemas.BifrostContextKeySessionID, "sess-123")

	// First request: nothing bound, so the whole pool comes back with rotation allowed and the
	// pool builder neither selects nor writes.
	keys1, canRotate1, err := bifrost.selectKeyFromProviderForModelWithPool(bfCtx, schemas.ChatCompletionRequest, schemas.OpenAI, "gpt-4", schemas.OpenAI)
	if err != nil {
		t.Fatalf("first selectKeyFromProviderForModelWithPool: %v", err)
	}
	if !canRotate1 || len(keys1) != 2 {
		t.Fatalf("first call: got %d keys canRotate=%v, want the full pool with rotation", len(keys1), canRotate1)
	}
	if keySelectorCalls != 0 {
		t.Errorf("first call: the pool builder should not select, got %d keySelector calls", keySelectorCalls)
	}
	kvKey := SessionStateKey(bfCtx, SessionStateKindKey, string(schemas.OpenAI), "gpt-4")
	if _, ok := kvStore.Get(kvKey); ok {
		t.Error("session bound before anything served it")
	}

	// The request is served by key-a, which binds the session to it.
	bfCtx.SetValue(schemas.BifrostContextKeySelectedKeyID, "key-a")
	route := schemas.Route{Provider: schemas.OpenAI, Model: "gpt-4"}
	bifrost.observeSessionOutcome(bfCtx, route, &route, false, false, nil)
	if raw, ok := kvStore.Get(kvKey); !ok || raw != "key-a" {
		t.Errorf("session store after the request served: expected key-a, got %q (found=%v)", raw, ok)
	}

	// Second request: the bound key comes first with the rest of the pool behind it, rotation off,
	// selector not consulted.
	keys2, canRotate2, err := bifrost.selectKeyFromProviderForModelWithPool(bfCtx, schemas.ChatCompletionRequest, schemas.OpenAI, "gpt-4", schemas.OpenAI)
	if err != nil {
		t.Fatalf("second selectKeyFromProviderForModelWithPool: %v", err)
	}
	if canRotate2 {
		t.Error("second call: canRotate should be false for a session-bound key")
	}
	if len(keys2) != 2 || keys2[0].ID != "key-a" || keys2[1].ID != "key-b" {
		t.Errorf("second call: expected [key-a key-b] (bound first), got %v", keys2)
	}
	if keySelectorCalls != 0 {
		t.Errorf("second call: keySelector should not run, got %d calls", keySelectorCalls)
	}
}

// Test selectKeyFromProviderForModelWithPool - no stickiness when session ID absent
func TestSelectKeyFromProviderForModel_NoStickinessWithoutSessionID(t *testing.T) {
	kvStore := newMockKVStore()
	account := NewMockAccount()
	account.AddProvider(schemas.OpenAI, 5, 1000)
	account.SetKeysForProvider(schemas.OpenAI, []schemas.Key{
		{ID: "key-a", Name: "Key A", Value: *schemas.NewSecretVar("sk-a"), Models: schemas.WhiteList{"*"}, Weight: 1},
		{ID: "key-b", Name: "Key B", Value: *schemas.NewSecretVar("sk-b"), Models: schemas.WhiteList{"*"}, Weight: 1},
	})

	var keySelectorCalls int
	deterministicSelector := func(ctx *schemas.BifrostContext, keys []schemas.Key, _ schemas.ModelProvider, _ string) (schemas.Key, error) {
		keySelectorCalls++
		return keys[0], nil
	}

	ctx := context.Background()
	bifrost, err := Init(ctx, schemas.BifrostConfig{
		Account:         account,
		Logger:          NewDefaultLogger(schemas.LogLevelError),
		SessionAffinity: storeAffinity(kvStore),
		KeySelector:     deterministicSelector,
	})
	if err != nil {
		t.Fatalf("Init failed: %v", err)
	}

	bfCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	// No session ID set — pool is returned with canRotate=true; keySelector is called each time.

	for i := 0; i < 2; i++ {
		pool, canRotate, err := bifrost.selectKeyFromProviderForModelWithPool(bfCtx, schemas.ChatCompletionRequest, schemas.OpenAI, "gpt-4", schemas.OpenAI)
		if err != nil {
			t.Fatalf("selectKeyFromProviderForModelWithPool call %d: %v", i+1, err)
		}
		if !canRotate {
			t.Fatalf("call %d: canRotate should be true without a session id", i+1)
		}
		if len(pool) == 0 {
			t.Fatalf("call %d: expected non-empty pool", i+1)
		}
	}
	if keySelectorCalls != 0 {
		t.Errorf("expected 0 keySelector calls from pool building (no session id), got %d", keySelectorCalls)
	}
	// The session store should not have a sticky entry for an empty session id
	kvStore.mu.RLock()
	entries := len(kvStore.data)
	kvStore.mu.RUnlock()
	if entries != 0 {
		t.Errorf("kvstore should not have a sticky entry for an empty session id, got %d entries", entries)
	}
}

// TestSelectKeyFromProviderForModel_SessionStickinessNoRotation verifies that once a session
// is bound to a key, rate-limit retries reuse that key rather than rotating to another.
func TestSelectKeyFromProviderForModel_SessionStickinessNoRotation(t *testing.T) {
	kvStore := newMockKVStore()
	account := NewMockAccount()
	account.AddProvider(schemas.OpenAI, 5, 1000)
	account.SetKeysForProvider(schemas.OpenAI, []schemas.Key{
		{ID: "key-a", Name: "Key A", Value: *schemas.NewSecretVar("sk-a"), Models: schemas.WhiteList{"*"}, Weight: 1},
		{ID: "key-b", Name: "Key B", Value: *schemas.NewSecretVar("sk-b"), Models: schemas.WhiteList{"*"}, Weight: 1},
	})

	deterministicSelector := func(ctx *schemas.BifrostContext, keys []schemas.Key, _ schemas.ModelProvider, _ string) (schemas.Key, error) {
		return keys[0], nil // always picks key-a when pool includes it
	}

	ctx := context.Background()
	bifrost, err := Init(ctx, schemas.BifrostConfig{
		Account:         account,
		Logger:          NewDefaultLogger(schemas.LogLevelError),
		SessionAffinity: storeAffinity(kvStore),
		KeySelector:     deterministicSelector,
	})
	if err != nil {
		t.Fatalf("Init failed: %v", err)
	}

	bfCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	bfCtx.SetValue(schemas.BifrostContextKeySessionID, "sess-sticky")
	bfCtx.SetValue(schemas.BifrostContextKeyTracer, &schemas.NoOpTracer{})

	// An earlier request served by key-a bound the session to it.
	bfCtx.SetValue(schemas.BifrostContextKeySelectedKeyID, "key-a")
	route := schemas.Route{Provider: schemas.OpenAI, Model: "gpt-4"}
	bifrost.observeSessionOutcome(bfCtx, route, &route, false, false, nil)

	config := createTestConfig(3, 0, 0)
	logger := NewDefaultLogger(schemas.LogLevelError)

	// Build keyProvider the same way requestWorker does.
	pool, canRotate, poolErr := bifrost.selectKeyFromProviderForModelWithPool(bfCtx, schemas.ChatCompletionRequest, schemas.OpenAI, "gpt-4", schemas.OpenAI)
	if poolErr != nil {
		t.Fatalf("pool build failed: %v", poolErr)
	}
	if canRotate {
		t.Fatal("expected canRotate=false for session-sticky request")
	}
	if len(pool) == 0 || pool[0].ID != "key-a" {
		t.Fatalf("expected sticky pool led by key-a, got %v", pool)
	}

	fixedKey := pool[0]
	keyProvider := func(_, _ map[string]bool) (schemas.Key, error) { return fixedKey, nil }

	// Simulate 3 rate-limit failures then success; all attempts must use key-a.
	var usedKeyIDs []string
	callCount := 0
	handler := func(k schemas.Key) (string, *schemas.BifrostError) {
		usedKeyIDs = append(usedKeyIDs, k.ID)
		callCount++
		if callCount <= 3 {
			return "", createBifrostError("rate limit exceeded", Ptr(429), nil, false)
		}
		return "ok", nil
	}

	result, retryErr := executeRequestWithRetries(bfCtx, config, handler, keyProvider,
		schemas.ChatCompletionRequest, schemas.OpenAI, "gpt-4", nil, logger)

	if retryErr != nil {
		t.Fatalf("expected success, got error: %v", retryErr)
	}
	if result != "ok" {
		t.Errorf("expected 'ok', got %s", result)
	}
	for i, id := range usedKeyIDs {
		if id != "key-a" {
			t.Errorf("attempt %d: expected sticky key-a, got %s (full sequence: %v)", i, id, usedKeyIDs)
		}
	}
}

func TestSelectKeyFromProviderForModel_BlacklistedModels(t *testing.T) {
	account := NewMockAccount()
	account.AddProvider(schemas.OpenAI, 5, 1000)

	ctx := context.Background()
	bifrost, err := Init(ctx, schemas.BifrostConfig{
		Account: account,
		Logger:  NewDefaultLogger(schemas.LogLevelError),
	})
	if err != nil {
		t.Fatalf("Init failed: %v", err)
	}
	bfCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	// Each key that blacklists the model allows every model otherwise: a key with no models list
	// allows none, which would exclude it whatever its blacklist said.
	t.Run("all keys blacklist model", func(t *testing.T) {
		account.SetKeysForProvider(schemas.OpenAI, []schemas.Key{
			{ID: "k1", Name: "K1", Value: *schemas.NewSecretVar("sk-1"), Weight: 1, Models: []string{"*"}, BlacklistedModels: []string{"gpt-4"}},
		})
		_, _, err := bifrost.selectKeyFromProviderForModelWithPool(bfCtx, schemas.ChatCompletionRequest, schemas.OpenAI, "gpt-4", schemas.OpenAI)
		if err == nil {
			t.Fatal("expected error when model is only blacklisted")
		}
		if !strings.Contains(err.Error(), "no keys found that support model") {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("blacklist wins over models allow list", func(t *testing.T) {
		account.SetKeysForProvider(schemas.OpenAI, []schemas.Key{
			{
				ID: "k1", Name: "K1", Value: *schemas.NewSecretVar("sk-1"), Weight: 1,
				Models:            []string{"gpt-4"},
				BlacklistedModels: []string{"gpt-4"},
			},
		})
		_, _, err := bifrost.selectKeyFromProviderForModelWithPool(bfCtx, schemas.ChatCompletionRequest, schemas.OpenAI, "gpt-4", schemas.OpenAI)
		if err == nil {
			t.Fatal("expected error when model is both allowed and blacklisted")
		}
	})

	t.Run("second key used when first blacklists", func(t *testing.T) {
		account.SetKeysForProvider(schemas.OpenAI, []schemas.Key{
			{ID: "k1", Name: "K1", Value: *schemas.NewSecretVar("sk-1"), Weight: 1, Models: []string{"*"}, BlacklistedModels: []string{"gpt-4"}},
			{ID: "k2", Name: "K2", Value: *schemas.NewSecretVar("sk-2"), Weight: 1, Models: []string{"*"}},
		})
		pool, canRotate, err := bifrost.selectKeyFromProviderForModelWithPool(bfCtx, schemas.ChatCompletionRequest, schemas.OpenAI, "gpt-4", schemas.OpenAI)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		// After filtering, only k2 remains — single key returns canRotate=false.
		if canRotate {
			t.Fatal("expected canRotate=false for single-key pool after filtering")
		}
		if len(pool) != 1 || pool[0].ID != "k2" {
			t.Fatalf("expected pool=[k2], got %v", pool)
		}
	})
}

func TestSelectKeyFromProviderForModel_VLLMAliasResolution(t *testing.T) {
	account := NewMockAccount()
	bifrost := &Bifrost{account: account, logger: NewDefaultLogger(schemas.LogLevelError)}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	newVLLMKey := func(id, modelName string, models schemas.WhiteList, aliases schemas.KeyAliases) schemas.Key {
		return schemas.Key{
			ID:      id,
			Name:    id,
			Value:   *schemas.NewSecretVar("test-key"),
			Models:  models,
			Aliases: aliases,
			Weight:  1,
			VLLMKeyConfig: &schemas.VLLMKeyConfig{
				URL:       *schemas.NewSecretVar("http://localhost:8000"),
				ModelName: modelName,
			},
		}
	}

	t.Run("resolves alias independently for each key", func(t *testing.T) {
		account.SetKeysForProvider(schemas.VLLM, []schemas.Key{
			newVLLMKey("vllm-a", "served-model-a", schemas.WhiteList{"chat-model"}, schemas.KeyAliases{
				"chat-model": {ModelID: "served-model-a"},
			}),
			newVLLMKey("vllm-b", "served-model-b", schemas.WhiteList{"chat-model"}, schemas.KeyAliases{
				"chat-model": {ModelID: "served-model-b"},
			}),
		})

		keys, canRotate, err := bifrost.selectKeyFromProviderForModelWithPool(ctx, schemas.ChatCompletionRequest, schemas.VLLM, "chat-model", schemas.VLLM)
		if err != nil {
			t.Fatalf("selectKeyFromProviderForModelWithPool: %v", err)
		}
		if !canRotate {
			t.Fatal("canRotate = false, want true for two matching keys")
		}
		if len(keys) != 2 || keys[0].ID != "vllm-a" || keys[1].ID != "vllm-b" {
			t.Fatalf("got keys %v, want [vllm-a vllm-b]", keys)
		}
	})

	t.Run("keeps allowlist checks on requested alias", func(t *testing.T) {
		account.SetKeysForProvider(schemas.VLLM, []schemas.Key{
			newVLLMKey("vllm-a", "served-model-a", schemas.WhiteList{"chat-model"}, schemas.KeyAliases{
				"chat-model": {ModelID: "served-model-a"},
			}),
		})

		_, _, err := bifrost.selectKeyFromProviderForModelWithPool(ctx, schemas.ChatCompletionRequest, schemas.VLLM, "served-model-a", schemas.VLLM)
		if err == nil {
			t.Fatal("expected direct model request to be rejected when only the alias is allowlisted")
		}
	})

	t.Run("still supports direct model names", func(t *testing.T) {
		account.SetKeysForProvider(schemas.VLLM, []schemas.Key{
			newVLLMKey("vllm-a", "served-model-a", schemas.WhiteList{"served-model-a"}, nil),
		})

		keys, canRotate, err := bifrost.selectKeyFromProviderForModelWithPool(ctx, schemas.ChatCompletionRequest, schemas.VLLM, "served-model-a", schemas.VLLM)
		if err != nil {
			t.Fatalf("selectKeyFromProviderForModelWithPool: %v", err)
		}
		if canRotate {
			t.Fatal("canRotate = true, want false for one matching key")
		}
		if len(keys) != 1 || keys[0].ID != "vllm-a" {
			t.Fatalf("got keys %v, want [vllm-a]", keys)
		}
	})
}

// affinityPrefers is a session policy that keeps a session on one key whenever that key is offered.
type affinityPrefers struct{ id string }

func (affinityPrefers) ResolveRoute(_ *schemas.BifrostContext, _ schemas.Route, chain []schemas.Route) []schemas.Route {
	return chain
}

func (a affinityPrefers) ResolveKey(_ *schemas.BifrostContext, _ schemas.ModelProvider, _ string, eligible []schemas.Key) (schemas.Key, bool) {
	for _, key := range eligible {
		if key.ID == a.id {
			return key, true
		}
	}
	return schemas.Key{}, false
}

func (affinityPrefers) Observe(*schemas.BifrostContext, schemas.Route, schemas.RouteOutcome) {}

func TestSelectKeyForProviderRequestType_AdditionalModels(t *testing.T) {
	account := NewMockAccount()
	bifrost := &Bifrost{account: account, logger: NewDefaultLogger(schemas.LogLevelError), keySelector: keyselectors.WeightedRandom}
	newKey := func(id string, models schemas.WhiteList, blacklisted schemas.BlackList) schemas.Key {
		return schemas.Key{ID: id, Name: id, Value: *schemas.NewSecretVar("sk-" + id), Weight: 1, Models: models, BlacklistedModels: blacklisted}
	}
	voiceOnly := newKey("voice-only", schemas.WhiteList{"gpt-live-1"}, nil)
	both := newKey("both", schemas.WhiteList{"gpt-live-1", "gpt-5.6-luna"}, nil)
	backendOnly := newKey("backend-only", schemas.WhiteList{"gpt-5.6-luna"}, nil)
	wildcardBlocked := newKey("wildcard-blocked", schemas.WhiteList{"*"}, schemas.BlackList{"gpt-5.6-luna"})

	t.Run("selects only keys that serve every model", func(t *testing.T) {
		account.SetKeysForProvider(schemas.OpenAI, []schemas.Key{voiceOnly, both, backendOnly, wildcardBlocked})
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		for range 20 {
			key, err := bifrost.SelectKeyForProviderRequestType(ctx, schemas.LiveRequest, schemas.OpenAI, "gpt-live-1", "gpt-5.6-luna")
			if err != nil {
				t.Fatalf("SelectKeyForProviderRequestType: %v", err)
			}
			if key.ID != "both" {
				t.Fatalf("selected %q, want both", key.ID)
			}
		}
	})

	t.Run("errors when no key serves every model", func(t *testing.T) {
		account.SetKeysForProvider(schemas.OpenAI, []schemas.Key{voiceOnly, backendOnly, wildcardBlocked})
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		_, err := bifrost.SelectKeyForProviderRequestType(ctx, schemas.LiveRequest, schemas.OpenAI, "gpt-live-1", "gpt-5.6-luna")
		if err == nil || !strings.Contains(err.Error(), "gpt-live-1") || !strings.Contains(err.Error(), "gpt-5.6-luna") {
			t.Fatalf("err = %v, want an error naming both models", err)
		}
	})

	t.Run("pinned key must serve every model", func(t *testing.T) {
		account.SetKeysForProvider(schemas.OpenAI, []schemas.Key{voiceOnly, both})
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyAPIKeyName, "both")
		if key, err := bifrost.SelectKeyForProviderRequestType(ctx, schemas.LiveRequest, schemas.OpenAI, "gpt-live-1", "gpt-5.6-luna"); err != nil || key.ID != "both" {
			t.Fatalf("pinned both: key=%q err=%v", key.ID, err)
		}
		ctx.SetValue(schemas.BifrostContextKeyAPIKeyName, "voice-only")
		if key, err := bifrost.SelectKeyForProviderRequestType(ctx, schemas.LiveRequest, schemas.OpenAI, "gpt-live-1", "gpt-5.6-luna"); err == nil {
			t.Fatalf("pinned voice-only: selected %q, want error", key.ID)
		}
	})

	t.Run("session affinity picks among keys that serve every model", func(t *testing.T) {
		// The session's last key serves only the voice model; another key serves both. Affinity
		// must choose from the pool narrowed by every model, not rebind to the voice-only key.
		account.SetKeysForProvider(schemas.OpenAI, []schemas.Key{voiceOnly, both})
		sticky := &Bifrost{account: account, logger: NewDefaultLogger(schemas.LogLevelError), keySelector: keyselectors.WeightedRandom, sessionAffinity: affinityPrefers{id: "voice-only"}}
		key, err := sticky.SelectKeyForProviderRequestType(sessionCtx("live-1"), schemas.LiveRequest, schemas.OpenAI, "gpt-live-1", "gpt-5.6-luna")
		if err != nil || key.ID != "both" {
			t.Fatalf("key=%q err=%v, want both", key.ID, err)
		}
	})

	t.Run("empty additional model and no additional models keep single-model selection", func(t *testing.T) {
		account.SetKeysForProvider(schemas.OpenAI, []schemas.Key{voiceOnly})
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		for _, extra := range [][]string{nil, {""}} {
			key, err := bifrost.SelectKeyForProviderRequestType(ctx, schemas.LiveRequest, schemas.OpenAI, "gpt-live-1", extra...)
			if err != nil || key.ID != "voice-only" {
				t.Fatalf("additional=%v: key=%q err=%v", extra, key.ID, err)
			}
		}
	})

	t.Run("KeySupportsModel applies the same rules to a pinned session key", func(t *testing.T) {
		if !bifrost.KeySupportsModel(schemas.OpenAI, both, "gpt-5.6-luna") {
			t.Fatal("key listing the model should support it")
		}
		if bifrost.KeySupportsModel(schemas.OpenAI, voiceOnly, "gpt-5.6-luna") {
			t.Fatal("key not listing the model should not support it")
		}
		if bifrost.KeySupportsModel(schemas.OpenAI, wildcardBlocked, "gpt-5.6-luna") {
			t.Fatal("deny list must win over a wildcard allow list")
		}
	})

	t.Run("direct key bypasses model lists", func(t *testing.T) {
		account.SetKeysForProvider(schemas.OpenAI, []schemas.Key{voiceOnly})
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyDirectKey, schemas.Key{ID: "direct", Value: *schemas.NewSecretVar("sk-direct")})
		key, err := bifrost.SelectKeyForProviderRequestType(ctx, schemas.LiveRequest, schemas.OpenAI, "gpt-live-1", "gpt-5.6-luna")
		if err != nil || key.ID != "direct" {
			t.Fatalf("key=%q err=%v, want direct", key.ID, err)
		}
	})
}

// Test key rotation in executeRequestWithRetries on rate-limit errors
func TestExecuteRequestWithRetries_KeyRotation(t *testing.T) {
	config := createTestConfig(3, 0, 0)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyTracer, &schemas.NoOpTracer{})
	logger := NewDefaultLogger(schemas.LogLevelError)

	keys := []schemas.Key{
		{ID: "k1", Name: "K1"},
		{ID: "k2", Name: "K2"},
		{ID: "k3", Name: "K3"},
	}

	t.Run("RotatesKeyOnRateLimitRetry", func(t *testing.T) {
		var selectedKeyIDs []string
		keyProvider := func(usedKeyIDs, _ map[string]bool) (schemas.Key, error) {
			for _, k := range keys {
				if !usedKeyIDs[k.ID] {
					return k, nil
				}
			}
			// Fresh round
			for id := range usedKeyIDs {
				delete(usedKeyIDs, id)
			}
			return keys[0], nil
		}

		handler := func(k schemas.Key) (string, *schemas.BifrostError) {
			selectedKeyIDs = append(selectedKeyIDs, k.ID)
			// First two calls rate-limit, third succeeds
			if len(selectedKeyIDs) <= 2 {
				return "", createBifrostError("rate limit exceeded", Ptr(429), nil, false)
			}
			return "success", nil
		}

		result, err := executeRequestWithRetries(ctx, config, handler, keyProvider,
			schemas.ChatCompletionRequest, schemas.OpenAI, "gpt-4", nil, logger)

		if err != nil {
			t.Fatalf("expected success, got error: %v", err)
		}
		if result != "success" {
			t.Errorf("expected 'success', got %s", result)
		}
		if len(selectedKeyIDs) != 3 {
			t.Fatalf("expected 3 attempts, got %d", len(selectedKeyIDs))
		}
		// Each attempt should use a different key
		seen := map[string]struct{}{}
		for _, id := range selectedKeyIDs {
			seen[id] = struct{}{}
		}
		if len(seen) != len(selectedKeyIDs) {
			t.Errorf("expected distinct keys per rate-limit retry, got %v", selectedKeyIDs)
		}
	})

	t.Run("SameKeyOnNetworkError", func(t *testing.T) {
		var selectedKeyIDs []string
		keyProviderCalls := 0
		keyProvider := func(usedKeyIDs, _ map[string]bool) (schemas.Key, error) {
			keyProviderCalls++
			for _, k := range keys {
				if !usedKeyIDs[k.ID] {
					return k, nil
				}
			}
			for id := range usedKeyIDs {
				delete(usedKeyIDs, id)
			}
			return keys[0], nil
		}

		callCount := 0
		handler := func(k schemas.Key) (string, *schemas.BifrostError) {
			selectedKeyIDs = append(selectedKeyIDs, k.ID)
			callCount++
			if callCount <= 2 {
				return "", createBifrostError(schemas.ErrProviderDoRequest, nil, nil, false)
			}
			return "success", nil
		}

		result, err := executeRequestWithRetries(ctx, config, handler, keyProvider,
			schemas.ChatCompletionRequest, schemas.OpenAI, "gpt-4", nil, logger)

		if err != nil {
			t.Fatalf("expected success, got error: %v", err)
		}
		if result != "success" {
			t.Errorf("expected 'success', got %s", result)
		}
		if len(selectedKeyIDs) != 3 {
			t.Fatalf("expected 3 attempts, got %d", len(selectedKeyIDs))
		}
		if keyProviderCalls != 1 {
			t.Fatalf("expected keyProvider to be called once for network retries, got %d", keyProviderCalls)
		}
		// All attempts should use the same key (network error = same key)
		for i := 1; i < len(selectedKeyIDs); i++ {
			if selectedKeyIDs[i] != selectedKeyIDs[0] {
				t.Errorf("expected same key for all network-error retries, got %v", selectedKeyIDs)
			}
		}
	})

	t.Run("CyclesFreshRoundWhenPoolExhausted", func(t *testing.T) {
		var selectedKeyIDs []string
		// 3 keys, 6 retries — should cycle through all 3 keys twice
		config6 := createTestConfig(5, 0, 0) // 5 retries = 6 total attempts
		keyProvider := func(usedKeyIDs, _ map[string]bool) (schemas.Key, error) {
			available := make([]schemas.Key, 0)
			for _, k := range keys {
				if !usedKeyIDs[k.ID] {
					available = append(available, k)
				}
			}
			if len(available) == 0 {
				for id := range usedKeyIDs {
					delete(usedKeyIDs, id)
				}
				available = keys
			}
			return available[0], nil
		}

		handler := func(k schemas.Key) (string, *schemas.BifrostError) {
			selectedKeyIDs = append(selectedKeyIDs, k.ID)
			return "", createBifrostError("rate limit exceeded", Ptr(429), nil, false)
		}

		executeRequestWithRetries(ctx, config6, handler, keyProvider,
			schemas.ChatCompletionRequest, schemas.OpenAI, "gpt-4", nil, logger)

		if len(selectedKeyIDs) != 6 {
			t.Fatalf("expected 6 attempts (1 initial + 5 retries), got %d", len(selectedKeyIDs))
		}
		// First cycle: k1, k2, k3; second cycle: k1, k2, k3
		expected := []string{"k1", "k2", "k3", "k1", "k2", "k3"}
		for i, id := range selectedKeyIDs {
			if id != expected[i] {
				t.Errorf("attempt %d: expected key %s, got %s (full sequence: %v)", i, expected[i], id, selectedKeyIDs)
			}
		}
	})

	t.Run("NilKeyProviderUsesZeroKey", func(t *testing.T) {
		cleanCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		cleanCtx.SetValue(schemas.BifrostContextKeyTracer, &schemas.NoOpTracer{})

		var receivedKey schemas.Key
		handler := func(k schemas.Key) (string, *schemas.BifrostError) {
			receivedKey = k
			return "ok", nil
		}

		result, err := executeRequestWithRetries(cleanCtx, config, handler, nil,
			schemas.ChatCompletionRequest, schemas.OpenAI, "gpt-4", nil, logger)

		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if result != "ok" {
			t.Errorf("expected 'ok', got %s", result)
		}
		if receivedKey.ID != "" {
			t.Errorf("expected zero Key when keyProvider is nil, got ID=%s", receivedKey.ID)
		}
		if trail, ok := cleanCtx.Value(schemas.BifrostContextKeyAttemptTrail).([]schemas.KeyAttemptRecord); ok && len(trail) > 0 {
			t.Fatalf("expected no attempt trail for nil keyProvider, got %v", trail)
		}
		if selectedID, _ := cleanCtx.Value(schemas.BifrostContextKeySelectedKeyID).(string); selectedID != "" {
			t.Fatalf("expected empty selected key id, got %q", selectedID)
		}
		if selectedName, _ := cleanCtx.Value(schemas.BifrostContextKeySelectedKeyName).(string); selectedName != "" {
			t.Fatalf("expected empty selected key name, got %q", selectedName)
		}
	})
}

// Test UpdateProvider functionality
func TestUpdateProvider(t *testing.T) {
	t.Run("SuccessfulUpdate", func(t *testing.T) {
		// Setup mock account with initial configuration
		account := NewMockAccount()
		account.AddProvider(schemas.OpenAI, 5, 1000)

		// Initialize Bifrost
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		bifrost, err := Init(ctx, schemas.BifrostConfig{
			Account: account,
			Logger:  NewDefaultLogger(schemas.LogLevelError), // Keep tests quiet
		})
		if err != nil {
			t.Fatalf("Failed to initialize Bifrost: %v", err)
		}

		// Verify initial provider exists
		initialProvider := bifrost.getProviderByKey(schemas.OpenAI)
		if initialProvider == nil {
			t.Fatalf("Initial provider not found")
		}

		// Update configuration
		account.UpdateProviderConfig(schemas.OpenAI, 10, 2000)

		// Perform update
		err = bifrost.UpdateProvider(schemas.OpenAI)
		if err != nil {
			t.Fatalf("UpdateProvider failed: %v", err)
		}

		// Verify provider was replaced
		updatedProvider := bifrost.getProviderByKey(schemas.OpenAI)
		if updatedProvider == nil {
			t.Fatalf("Updated provider not found")
		}

		// Verify it's a different instance (provider should have been recreated)
		if initialProvider == updatedProvider {
			t.Errorf("Provider instance was not replaced - same memory address")
		}

		// Verify provider key is still correct
		if updatedProvider.GetProviderKey() != schemas.OpenAI {
			t.Errorf("Updated provider has wrong key: got %s, want %s",
				updatedProvider.GetProviderKey(), schemas.OpenAI)
		}
	})

	t.Run("UpdateNonExistentProvider", func(t *testing.T) {
		// Setup account without the provider we'll try to update
		account := NewMockAccount()
		account.AddProvider(schemas.OpenAI, 5, 1000)

		ctx := context.Background()
		bifrost, err := Init(ctx, schemas.BifrostConfig{
			Account: account,
			Logger:  NewDefaultLogger(schemas.LogLevelError),
		})
		if err != nil {
			t.Fatalf("Failed to initialize Bifrost: %v", err)
		}

		// Try to update a provider not in the account
		err = bifrost.UpdateProvider(schemas.Anthropic)
		if err == nil {
			t.Errorf("Expected error when updating non-existent provider, got nil")
		}

		// Verify error message
		expectedErrMsg := "failed to get updated config for provider anthropic"
		if err != nil && !strings.Contains(err.Error(), expectedErrMsg) {
			t.Errorf("Expected error containing '%s', got: %v", expectedErrMsg, err)
		}
	})

	t.Run("UpdateInactiveProvider", func(t *testing.T) {
		// Setup account with provider but don't initialize it in Bifrost
		account := NewMockAccount()

		ctx := context.Background()
		bifrost, err := Init(ctx, schemas.BifrostConfig{
			Account: account,
			Logger:  NewDefaultLogger(schemas.LogLevelError),
		})
		if err != nil {
			t.Fatalf("Failed to initialize Bifrost: %v", err)
		}

		// Verify provider doesn't exist initially
		// Note: Use Ollama (not in dynamicallyConfigurableProviders) to test truly inactive provider
		if bifrost.getProviderByKey(schemas.Ollama) != nil {
			t.Fatal("Provider should not exist initially")
		}

		// Add provider to account after bifrost initialization
		// Note: Ollama requires a BaseURL
		account.AddProviderWithBaseURL(schemas.Ollama, 3, 500, "http://localhost:11434")

		// Update should succeed and initialize the provider
		err = bifrost.UpdateProvider(schemas.Ollama)
		if err != nil {
			t.Fatalf("UpdateProvider should succeed for inactive provider: %v", err)
		}

		// Verify provider now exists
		provider := bifrost.getProviderByKey(schemas.Ollama)
		if provider == nil {
			t.Fatal("Provider should exist after update")
		}

		if provider.GetProviderKey() != schemas.Ollama {
			t.Errorf("Provider has wrong key: got %s, want %s",
				provider.GetProviderKey(), schemas.Ollama)
		}
	})

	t.Run("MultipleProviderUpdates", func(t *testing.T) {
		// Test updating multiple different providers
		account := NewMockAccount()
		account.AddProvider(schemas.OpenAI, 5, 1000)
		account.AddProvider(schemas.Anthropic, 3, 500)
		account.AddProvider(schemas.Cohere, 2, 200)

		ctx := context.Background()
		bifrost, err := Init(ctx, schemas.BifrostConfig{
			Account: account,
			Logger:  NewDefaultLogger(schemas.LogLevelError),
		})
		if err != nil {
			t.Fatalf("Failed to initialize Bifrost: %v", err)
		}

		// Get initial provider references
		initialOpenAI := bifrost.getProviderByKey(schemas.OpenAI)
		initialAnthropic := bifrost.getProviderByKey(schemas.Anthropic)
		initialCohere := bifrost.getProviderByKey(schemas.Cohere)

		// Update configurations
		account.UpdateProviderConfig(schemas.OpenAI, 10, 2000)
		account.UpdateProviderConfig(schemas.Anthropic, 6, 1000)
		account.UpdateProviderConfig(schemas.Cohere, 4, 400)

		// Update all providers
		providers := []schemas.ModelProvider{schemas.OpenAI, schemas.Anthropic, schemas.Cohere}
		for _, provider := range providers {
			err = bifrost.UpdateProvider(provider)
			if err != nil {
				t.Fatalf("Failed to update provider %s: %v", provider, err)
			}
		}

		// Verify all providers were replaced
		newOpenAI := bifrost.getProviderByKey(schemas.OpenAI)
		newAnthropic := bifrost.getProviderByKey(schemas.Anthropic)
		newCohere := bifrost.getProviderByKey(schemas.Cohere)

		if initialOpenAI == newOpenAI {
			t.Error("OpenAI provider was not replaced")
		}
		if initialAnthropic == newAnthropic {
			t.Error("Anthropic provider was not replaced")
		}
		if initialCohere == newCohere {
			t.Error("Cohere provider was not replaced")
		}

		// Verify all providers still have correct keys
		if newOpenAI.GetProviderKey() != schemas.OpenAI {
			t.Error("OpenAI provider has wrong key after update")
		}
		if newAnthropic.GetProviderKey() != schemas.Anthropic {
			t.Error("Anthropic provider has wrong key after update")
		}
		if newCohere.GetProviderKey() != schemas.Cohere {
			t.Error("Cohere provider has wrong key after update")
		}
	})

	t.Run("ConcurrentProviderUpdates", func(t *testing.T) {
		// Test updating the same provider concurrently (should be serialized by mutex)
		account := NewMockAccount()
		account.AddProvider(schemas.OpenAI, 5, 1000)

		ctx := context.Background()
		bifrost, err := Init(ctx, schemas.BifrostConfig{
			Account: account,
			Logger:  NewDefaultLogger(schemas.LogLevelError),
		})
		if err != nil {
			t.Fatalf("Failed to initialize Bifrost: %v", err)
		}

		// Launch concurrent updates
		const numConcurrentUpdates = 5
		errChan := make(chan error, numConcurrentUpdates)

		for i := 0; i < numConcurrentUpdates; i++ {
			go func(updateNum int) {
				// Update with slightly different config each time
				account.UpdateProviderConfig(schemas.OpenAI, 5+updateNum, 1000+updateNum*100)
				err := bifrost.UpdateProvider(schemas.OpenAI)
				errChan <- err
			}(i)
		}

		// Collect results
		var errors []error
		for i := 0; i < numConcurrentUpdates; i++ {
			if err := <-errChan; err != nil {
				errors = append(errors, err)
			}
		}

		// All updates should succeed (mutex should serialize them)
		if len(errors) > 0 {
			t.Fatalf("Expected no errors from concurrent updates, got: %v", errors)
		}

		// Verify provider still exists and has correct key
		provider := bifrost.getProviderByKey(schemas.OpenAI)
		if provider == nil {
			t.Fatal("Provider should exist after concurrent updates")
		}
		if provider.GetProviderKey() != schemas.OpenAI {
			t.Error("Provider has wrong key after concurrent updates")
		}
	})
}

// Test provider slice management during updates
func TestUpdateProvider_ProviderSliceIntegrity(t *testing.T) {
	t.Run("ProviderSliceConsistency", func(t *testing.T) {
		account := NewMockAccount()
		account.AddProvider(schemas.OpenAI, 5, 1000)
		account.AddProvider(schemas.Anthropic, 3, 500)

		ctx := context.Background()
		bifrost, err := Init(ctx, schemas.BifrostConfig{
			Account: account,
			Logger:  NewDefaultLogger(schemas.LogLevelError),
		})
		if err != nil {
			t.Fatalf("Failed to initialize Bifrost: %v", err)
		}

		// Get initial provider count
		initialProviders := bifrost.providers.Load()
		initialCount := len(*initialProviders)

		// Update one provider
		account.UpdateProviderConfig(schemas.OpenAI, 10, 2000)
		err = bifrost.UpdateProvider(schemas.OpenAI)
		if err != nil {
			t.Fatalf("UpdateProvider failed: %v", err)
		}

		// Verify provider count is the same (replacement, not addition)
		updatedProviders := bifrost.providers.Load()
		updatedCount := len(*updatedProviders)

		if initialCount != updatedCount {
			t.Errorf("Provider count changed: initial=%d, updated=%d", initialCount, updatedCount)
		}

		// Verify both providers still exist with correct keys
		foundOpenAI := false
		foundAnthropic := false

		for _, provider := range *updatedProviders {
			switch provider.GetProviderKey() {
			case schemas.OpenAI:
				foundOpenAI = true
			case schemas.Anthropic:
				foundAnthropic = true
			}
		}

		if !foundOpenAI {
			t.Error("OpenAI provider not found in providers slice after update")
		}
		if !foundAnthropic {
			t.Error("Anthropic provider not found in providers slice after update")
		}
	})

	t.Run("ProviderSliceNoMemoryLeaks", func(t *testing.T) {
		account := NewMockAccount()
		account.AddProvider(schemas.OpenAI, 5, 1000)

		ctx := context.Background()
		bifrost, err := Init(ctx, schemas.BifrostConfig{
			Account: account,
			Logger:  NewDefaultLogger(schemas.LogLevelError),
		})
		if err != nil {
			t.Fatalf("Failed to initialize Bifrost: %v", err)
		}

		// Perform multiple updates to ensure no memory leaks in provider slice
		for i := 0; i < 10; i++ {
			account.UpdateProviderConfig(schemas.OpenAI, 5+i, 1000+i*100)
			err = bifrost.UpdateProvider(schemas.OpenAI)
			if err != nil {
				t.Fatalf("UpdateProvider failed on iteration %d: %v", i, err)
			}

			// Verify only one OpenAI provider exists
			providers := bifrost.providers.Load()
			openAICount := 0
			for _, provider := range *providers {
				if provider.GetProviderKey() == schemas.OpenAI {
					openAICount++
				}
			}

			if openAICount != 1 {
				t.Fatalf("Expected exactly 1 OpenAI provider, found %d on iteration %d", openAICount, i)
			}
		}
	})
}

// TestProviderQueue_SendOnClosedChannel_Race demonstrates the TOCTOU race that
// caused the "send on closed channel" production panic in the OLD code.
//
// The old code called close(pq.queue) during provider shutdown. The sequence:
//  1. Producer calls isClosing() → false  (queue is still open)
//  2. Concurrently: shutdown calls signalClosing() then close(pq.queue)
//  3. Producer enters select { case pq.queue <- msg: ... case <-pq.done: ... }
//     → PANIC: Go's selectgo iterates cases in a randomised pollorder. When the
//     closed-channel send case is checked first, it immediately panics via
//     goto sclose — before it can reach the done case.
//     The case <-pq.done: guard only saves you when done happens to be checked
//     first in that random ordering (≈50 % of the time with two cases).
//
// THE FIX: pq.queue is never closed. See the ProviderQueue struct comment for
// the full explanation. This test is kept as a proof-of-concept showing why
// closing pq.queue is unsafe; the fix is validated by TestProviderQueue_NoPanicWithoutCloseQueue.
//
// We run many iterations so that the panic is statistically certain to surface
// at least once, confirming the hypothesis.
func TestProviderQueue_SendOnClosedChannel_Race(t *testing.T) {
	// With two select cases each iteration has a ~50 % chance of panicking.
	// The probability of never panicking in 200 iterations is (0.5)^200 ≈ 0.
	const iterations = 200
	panicCount := 0

	for i := 0; i < iterations; i++ {
		func() {
			pq := &ProviderQueue{
				queue:      make(chan *ChannelMessage, 10),
				done:       make(chan struct{}),
				signalOnce: sync.Once{},
			}

			// Synchronization barriers to force the exact race interleaving.
			passedIsClosingCheck := make(chan struct{})
			queueClosed := make(chan struct{})

			var panicked bool
			var wg sync.WaitGroup
			wg.Add(1)

			// Producer — mirrors the hot path in tryRequest.
			go func() {
				defer wg.Done()
				defer func() {
					if r := recover(); r != nil && fmt.Sprint(r) == "send on closed channel" {
						panicked = true
					}
				}()

				// Step 1: isClosing() passes — queue is open.
				if pq.isClosing() {
					return
				}

				// Signal: past the isClosing() gate.
				close(passedIsClosingCheck)

				// Wait for the queue to be closed. This represents the real work
				// tryRequest does between the isClosing() check and the select
				// (MCP setup, tracer lookup, plugin pipeline acquisition).
				<-queueClosed

				// Step 2: enter the exact select guard used in production.
				// pq.queue is closed AND pq.done is closed.
				// When selectgo picks the send case first in its random pollorder
				// it hits goto sclose and panics — the done case cannot save it.
				msg := &ChannelMessage{}
				select {
				case pq.queue <- msg: // panics ~50 % of iterations
				case <-pq.done: // selected the other ~50 %
				}
			}()

			// Closer — mirrors UpdateProvider / RemoveProvider.
			go func() {
				<-passedIsClosingCheck
				pq.signalClosing() // closes done, sets closing = 1
				close(pq.queue)
				close(queueClosed) // release the producer into the select
			}()

			wg.Wait()
			if panicked {
				panicCount++
			}
		}()
	}

	if panicCount == 0 {
		t.Fatalf("expected at least one 'send on closed channel' panic across %d iterations, got none", iterations)
	}
	t.Logf("confirmed: panic triggered in %d / %d iterations — hypothesis is correct", panicCount, iterations)
}

// =============================================================================
// ProviderQueue Unit Tests
//
// These tests exercise the ProviderQueue lifecycle in isolation — no full
// Bifrost instance required. They validate the core safety invariants that
// prevent the "send on closed channel" panic.
// =============================================================================

// newTestChannelMessage creates a minimal ChannelMessage suitable for drain tests.
// The Err channel is buffered (size 1) so the worker can send without blocking.
func newTestChannelMessage(ctx *schemas.BifrostContext) *ChannelMessage {
	return &ChannelMessage{
		BifrostRequest: schemas.BifrostRequest{
			RequestType: schemas.ChatCompletionRequest,
			ChatRequest: &schemas.BifrostChatRequest{
				Provider: schemas.OpenAI,
				Model:    "gpt-4",
			},
		},
		Context:  ctx,
		Response: make(chan *schemas.BifrostResponse, 1),
		Err:      make(chan schemas.BifrostError, 1),
	}
}

// TestProviderQueue_IsClosingStateTransition verifies the atomic state flag:
// isClosing() must return false before signalClosing() and true after.
func TestProviderQueue_IsClosingStateTransition(t *testing.T) {
	pq := &ProviderQueue{
		queue:      make(chan *ChannelMessage, 10),
		done:       make(chan struct{}),
		signalOnce: sync.Once{},
	}

	if pq.isClosing() {
		t.Fatal("isClosing() must be false before signalClosing() is called")
	}

	pq.signalClosing()

	if !pq.isClosing() {
		t.Fatal("isClosing() must be true after signalClosing() is called")
	}

	// done channel must also be closed
	select {
	case <-pq.done:
		// correct: done is closed
	default:
		t.Fatal("pq.done must be closed after signalClosing()")
	}

	// queue channel must remain OPEN — this is the core of the fix
	// (sending should not panic even though done is closed)
	panicked := false
	func() {
		defer func() {
			if r := recover(); r != nil {
				panicked = true
			}
		}()
		select {
		case pq.queue <- &ChannelMessage{}:
		case <-pq.done: // done is closed so this is always ready — no panic
		}
	}()
	if panicked {
		t.Fatal("queue channel must stay open after signalClosing() — sending to it must not panic")
	}
}

// TestProviderQueue_SignalOnceIdempotent verifies that calling signalClosing()
// multiple times is safe. sync.Once ensures done is only closed once and the
// atomic store only happens once — no "close of closed channel" panic.
func TestProviderQueue_SignalOnceIdempotent(t *testing.T) {
	pq := &ProviderQueue{
		queue:      make(chan *ChannelMessage, 10),
		done:       make(chan struct{}),
		signalOnce: sync.Once{},
	}

	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("unexpected panic from multiple signalClosing() calls: %v", r)
		}
	}()

	pq.signalClosing()
	pq.signalClosing()
	pq.signalClosing()

	if !pq.isClosing() {
		t.Fatal("isClosing() must be true after multiple signalClosing() calls")
	}
}

// TestProviderQueue_WorkerExitsViaDone verifies that a worker running the
// fixed select loop exits cleanly after signalClosing() without closeQueue().
// Before the fix, workers used `for req := range pq.queue` which required
// the channel to be closed. After the fix, done is the exit signal.
func TestProviderQueue_WorkerExitsViaDone(t *testing.T) {
	pq := &ProviderQueue{
		queue:      make(chan *ChannelMessage, 10),
		done:       make(chan struct{}),
		signalOnce: sync.Once{},
	}

	workerExited := make(chan struct{})

	// Minimal worker loop — mirrors the exact select pattern in requestWorker
	go func() {
		defer close(workerExited)
		for {
			select {
			case r, ok := <-pq.queue:
				if !ok {
					return
				}
				_ = r // process (no-op in this test)
			case <-pq.done:
				// Drain remaining buffered items (queue is empty here)
				for {
					select {
					case <-pq.queue:
					default:
						return
					}
				}
			}
		}
	}()

	// Worker is now blocked on the select. Signal shutdown WITHOUT closing queue.
	pq.signalClosing()

	select {
	case <-workerExited:
		// correct: worker exited via done
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not exit after signalClosing() — it may be stuck on range over unclosed channel")
	}
}

// TestProviderQueue_WorkerDrainSendsErrors verifies the drain behaviour when
// done fires while items are still buffered: every buffered ChannelMessage must
// receive a "provider is shutting down" error on its Err channel. No client
// should be left blocked waiting for a response that will never come.
//
// This test exercises the drain path directly — same code as requestWorker's
// case <-pq.done: branch — to avoid a non-deterministic select race between the
// normal processing path and the done path.
func TestProviderQueue_WorkerDrainSendsErrors(t *testing.T) {
	const numBuffered = 5

	pq := &ProviderQueue{
		queue:      make(chan *ChannelMessage, numBuffered+2),
		done:       make(chan struct{}),
		signalOnce: sync.Once{},
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	// Pre-fill queue — simulates requests buffered when done fires
	msgs := make([]*ChannelMessage, numBuffered)
	for i := 0; i < numBuffered; i++ {
		msgs[i] = newTestChannelMessage(ctx)
		pq.queue <- msgs[i]
	}

	// Signal closing: done is now closed
	pq.signalClosing()

	// Execute the drain path synchronously — exactly what requestWorker does in
	// the case <-pq.done: branch. This is deterministic: we know done is closed
	// and the queue has numBuffered items.
	<-pq.done // fires immediately since signalClosing was already called
drainLoop:
	for {
		select {
		case r := <-pq.queue:
			provKey, mod, _ := r.GetRequestFields()
			r.Err <- schemas.BifrostError{
				IsBifrostError: false,
				Error: &schemas.ErrorField{
					Message: "provider is shutting down",
				},
				ExtraFields: schemas.BifrostErrorExtraFields{
					RequestType:            r.RequestType,
					Provider:               provKey,
					OriginalModelRequested: mod,
				},
			}
		default:
			break drainLoop
		}
	}

	// Verify every message received a shutdown error
	for i, msg := range msgs {
		select {
		case bifrostErr := <-msg.Err:
			if bifrostErr.Error == nil {
				t.Errorf("message %d: received nil Error field", i)
				continue
			}
			if bifrostErr.Error.Message != "provider is shutting down" {
				t.Errorf("message %d: expected 'provider is shutting down', got %q",
					i, bifrostErr.Error.Message)
			}
			if bifrostErr.ExtraFields.Provider != schemas.OpenAI {
				t.Errorf("message %d: expected provider %s, got %s",
					i, schemas.OpenAI, bifrostErr.ExtraFields.Provider)
			}
			if bifrostErr.ExtraFields.RequestType != schemas.ChatCompletionRequest {
				t.Errorf("message %d: expected requestType %v, got %v",
					i, schemas.ChatCompletionRequest, bifrostErr.ExtraFields.RequestType)
			}
		default:
			t.Errorf("message %d: no error received — client would be left hanging indefinitely", i)
		}
	}
}

// TestProviderQueue_NoPanicWithoutCloseQueue verifies that the fixed hot path
// — select { case pq.queue <- msg | case <-pq.done } — never panics when
// signalClosing() fires but the queue channel is NOT closed.
//
// This is the direct inverse of TestProviderQueue_SendOnClosedChannel_Race:
// that test proves the old code panics ~50% of the time; this test proves
// the fixed code panics 0% of the time.
func TestProviderQueue_NoPanicWithoutCloseQueue(t *testing.T) {
	const iterations = 500

	for i := 0; i < iterations; i++ {
		func() {
			pq := &ProviderQueue{
				queue:      make(chan *ChannelMessage, 10),
				done:       make(chan struct{}),
				signalOnce: sync.Once{},
			}

			passedIsClosingCheck := make(chan struct{})
			shutdownDone := make(chan struct{})

			var panicked bool
			var wg sync.WaitGroup
			wg.Add(1)

			// Producer: mirrors the tryRequest hot path after the fix.
			// Passes isClosing(), waits for signalClosing, then sends.
			// The queue channel is NEVER closed — only done is closed.
			go func() {
				defer wg.Done()
				defer func() {
					if r := recover(); r != nil {
						panicked = true
					}
				}()

				if pq.isClosing() {
					return
				}
				close(passedIsClosingCheck)
				<-shutdownDone

				msg := &ChannelMessage{}
				select {
				case pq.queue <- msg: // queue is open → safe to send
				case <-pq.done: // done is closed → selected immediately
				}
			}()

			// Closer: signal shutdown but never close the queue channel
			go func() {
				<-passedIsClosingCheck
				pq.signalClosing() // closes done; does NOT close queue
				close(shutdownDone)
			}()

			wg.Wait()

			if panicked {
				t.Errorf("iteration %d: unexpected panic — queue must not be closed in the fixed path", i)
			}
		}()

		if t.Failed() {
			return
		}
	}

	t.Logf("confirmed: zero panics in %d iterations with the fix applied", iterations)
}

// =============================================================================
// UpdateProvider Lifecycle Tests
//
// These tests verify the three key invariants of the UpdateProvider fix:
//   1. New queue is stored BEFORE signalClosing fires (stale producers re-route)
//   2. Transfer happens BEFORE signalClosing (items go to new workers, not errored)
//   3. Concurrent producers + UpdateProvider produce zero panics
// =============================================================================

// TestUpdateProvider_StaleProducerReroutes verifies that a "stale producer" —
// a goroutine that fetched oldPq before UpdateProvider atomically replaced it —
// can transparently re-route to newPq when it later detects isClosing().
//
// The re-routing logic in tryRequest is:
//
//	if pq.isClosing() {
//	    if newPq, err := bifrost.getProviderQueue(provider); err == nil && newPq != pq {
//	        pq = newPq   // transparent re-route
//	    }
//	}
//
// This test exercises that exact sequence without a full Bifrost instance.
func TestUpdateProvider_StaleProducerReroutes(t *testing.T) {
	var requestQueues sync.Map
	provider := schemas.OpenAI

	oldPq := &ProviderQueue{
		queue:      make(chan *ChannelMessage, 10),
		done:       make(chan struct{}),
		signalOnce: sync.Once{},
	}
	newPq := &ProviderQueue{
		queue:      make(chan *ChannelMessage, 10),
		done:       make(chan struct{}),
		signalOnce: sync.Once{},
	}

	// Initial state: requestQueues holds oldPq
	requestQueues.Store(provider, oldPq)

	// Stale producer: fetched its reference before UpdateProvider ran
	stalePq := oldPq

	// Simulate UpdateProvider steps 2 + 4:
	// Step 2: atomically replace — new producers now get newPq
	requestQueues.Store(provider, newPq)
	// Step 4: signal old closing — stale producers will detect this
	oldPq.signalClosing()

	// --- Stale producer detects isClosing and attempts re-route ---
	var reroutedPq *ProviderQueue
	if stalePq.isClosing() {
		if val, ok := requestQueues.Load(provider); ok {
			candidate := val.(*ProviderQueue)
			if candidate != stalePq {
				reroutedPq = candidate
			}
		}
	}

	if reroutedPq == nil {
		t.Fatal("stale producer failed to re-route: re-route returned nil (check step ordering)")
	}
	if reroutedPq != newPq {
		t.Fatal("stale producer re-routed to wrong queue: expected newPq")
	}
	if reroutedPq.isClosing() {
		t.Fatal("re-routed queue is already closing — re-route is useless (newPq must be fresh)")
	}

	// Verify: sending to re-routed queue succeeds without panic
	panicked := false
	func() {
		defer func() {
			if r := recover(); r != nil {
				panicked = true
			}
		}()
		msg := &ChannelMessage{}
		select {
		case reroutedPq.queue <- msg:
		case <-reroutedPq.done:
			t.Error("newPq.done fired — newPq should be open")
		}
	}()
	if panicked {
		t.Fatal("panic while sending to re-routed queue — queue must not be closed")
	}
}

// TestUpdateProvider_TransferOrdering verifies the ordering invariant:
// items are moved from oldPq to newPq BEFORE signalClosing(oldPq) is called.
//
// Observable consequence: during the entire transfer loop, oldPq.isClosing()
// must remain false. Only after transfer completes does signalClosing fire.
func TestUpdateProvider_TransferOrdering(t *testing.T) {
	const numMessages = 8

	oldPq := &ProviderQueue{
		queue:      make(chan *ChannelMessage, numMessages+2),
		done:       make(chan struct{}),
		signalOnce: sync.Once{},
	}
	newPq := &ProviderQueue{
		queue:      make(chan *ChannelMessage, numMessages+2),
		done:       make(chan struct{}),
		signalOnce: sync.Once{},
	}

	// Pre-fill oldPq — simulates buffered requests at the moment UpdateProvider runs
	for i := 0; i < numMessages; i++ {
		oldPq.queue <- &ChannelMessage{}
	}

	// Invariant check before transfer begins
	if oldPq.isClosing() {
		t.Fatal("invariant violated: oldPq already closing before transfer begins")
	}

	// Perform transfer, mirroring UpdateProvider step 3.
	// Record whether isClosing() ever fired during the loop.
	closingDuringTransfer := false
	transferred := 0
	for {
		select {
		case msg := <-oldPq.queue:
			if oldPq.isClosing() {
				closingDuringTransfer = true
			}
			newPq.queue <- msg
			transferred++
		default:
			goto transferComplete
		}
	}
transferComplete:

	if closingDuringTransfer {
		t.Error("invariant violated: oldPq was already closing during transfer — " +
			"signalClosing must fire AFTER the transfer loop completes")
	}

	// NOW signal closing, mirroring UpdateProvider step 4
	oldPq.signalClosing()

	if !oldPq.isClosing() {
		t.Error("expected isClosing() == true after signalClosing()")
	}

	// All messages must have moved to newPq
	if transferred != numMessages {
		t.Errorf("expected %d messages transferred, got %d", numMessages, transferred)
	}
	if len(newPq.queue) != numMessages {
		t.Errorf("expected %d messages in newPq after transfer, got %d", numMessages, len(newPq.queue))
	}
	if len(oldPq.queue) != 0 {
		t.Errorf("expected 0 messages remaining in oldPq after transfer, got %d", len(oldPq.queue))
	}
}

// TestUpdateProvider_NoPanicConcurrentAccess verifies that concurrent producers
// sending to a queue that is being replaced (UpdateProvider-style) never cause
// a "send on closed channel" panic.
//
// This test directly models the production scenario that triggered the bug:
// many goroutines continuously send to a ProviderQueue while UpdateProvider
// atomically swaps the queue and signals the old one closing. With the fix
// (queue channel is never closed), the select in producers is always safe.
func TestUpdateProvider_NoPanicConcurrentAccess(t *testing.T) {
	const (
		numProducers    = 10
		numUpdates      = 30
		producerRunTime = 300 * time.Millisecond
	)

	var requestQueues sync.Map
	provider := schemas.OpenAI

	makePq := func() *ProviderQueue {
		return &ProviderQueue{
			queue:      make(chan *ChannelMessage, 200),
			done:       make(chan struct{}),
			signalOnce: sync.Once{},
		}
	}

	initialPq := makePq()
	requestQueues.Store(provider, initialPq)

	var panicCount int64
	var transferDropCount int64

	stop := make(chan struct{})
	var producerWg sync.WaitGroup

	// Drainer: continuously empties queues so producers never block on a full queue
	drainStop := make(chan struct{})
	go func() {
		for {
			select {
			case <-drainStop:
				return
			default:
				if val, ok := requestQueues.Load(provider); ok {
					pq := val.(*ProviderQueue)
					select {
					case <-pq.queue:
					default:
					}
				}
				runtime.Gosched()
			}
		}
	}()

	// Producers: continuously simulate the tryRequest hot path
	for i := 0; i < numProducers; i++ {
		producerWg.Add(1)
		go func() {
			defer producerWg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}

				val, ok := requestQueues.Load(provider)
				if !ok {
					runtime.Gosched()
					continue
				}
				pq := val.(*ProviderQueue)

				func() {
					defer func() {
						if r := recover(); r != nil {
							atomic.AddInt64(&panicCount, 1)
						}
					}()

					// Re-route check (mirrors tryRequest)
					if pq.isClosing() {
						if newVal, ok2 := requestQueues.Load(provider); ok2 {
							if candidate := newVal.(*ProviderQueue); candidate != pq {
								pq = candidate
							}
						}
						// If still closing (RemoveProvider path), just return
						if pq.isClosing() {
							return
						}
					}

					msg := &ChannelMessage{}
					select {
					case pq.queue <- msg:
					case <-pq.done:
					case <-stop: // unblock immediately when the test signals stop
					}
				}()

				runtime.Gosched()
			}
		}()
	}

	// Updater: repeatedly performs UpdateProvider-style queue replacements
	var updaterWg sync.WaitGroup
	updaterWg.Add(1)
	go func() {
		defer updaterWg.Done()
		for i := 0; i < numUpdates; i++ {
			val, ok := requestQueues.Load(provider)
			if !ok {
				continue
			}
			oldPq := val.(*ProviderQueue)
			newPq := makePq()

			// Mirror production UpdateProvider step order exactly:
			// Step 2: expose newPq first so stale producers can re-route to it
			// once they see oldPq is closing.
			requestQueues.Store(provider, newPq)

			// Step 3: transfer buffered messages oldPq → newPq.
		drain:
			for {
				select {
				case msg := <-oldPq.queue:
					select {
					case newPq.queue <- msg:
					default:
						// newPq full during transfer — mirrors production cancel path.
						atomic.AddInt64(&transferDropCount, 1)
					}
				default:
					break drain
				}
			}

			// Step 4: signal closing — producers holding a stale oldPq ref now
			// re-route to newPq (already in the map from step 2).
			oldPq.signalClosing()

			time.Sleep(5 * time.Millisecond)
		}
	}()

	time.Sleep(producerRunTime)
	close(stop)
	close(drainStop)
	producerWg.Wait()
	updaterWg.Wait()

	if n := atomic.LoadInt64(&panicCount); n > 0 {
		t.Errorf("detected %d panic(s) — fix did not eliminate the concurrent-access race", n)
	} else {
		t.Logf("confirmed: zero panics across %d producers + %d queue replacements over %v",
			numProducers, numUpdates, producerRunTime)
	}
	if drops := atomic.LoadInt64(&transferDropCount); drops > 0 {
		t.Logf("note: %d message(s) dropped during transfer (oldPq had >200 buffered items) — does not affect panic correctness", drops)
	}
}

// =============================================================================
// RemoveProvider Lifecycle Tests
//
// These tests verify the behavioral contract of RemoveProvider:
//   1. signalClosing() blocks new producers (isClosing() → true)
//   2. Buffered items in the queue get "provider is shutting down" errors
//   3. Workers exit cleanly and the WaitGroup reaches zero
// =============================================================================

// TestRemoveProvider_BlocksNewProducers verifies that after signalClosing(),
// isClosing() returns true. Producers check this flag before sending and return
// a "provider is shutting down" error rather than trying to enqueue.
func TestRemoveProvider_BlocksNewProducers(t *testing.T) {
	pq := &ProviderQueue{
		queue:      make(chan *ChannelMessage, 10),
		done:       make(chan struct{}),
		signalOnce: sync.Once{},
	}

	// Sanity: before shutdown, producers can proceed
	if pq.isClosing() {
		t.Fatal("isClosing() must be false before RemoveProvider runs")
	}

	// RemoveProvider step 2: signal closing
	pq.signalClosing()

	// New producers must see isClosing() == true and abort
	if !pq.isClosing() {
		t.Fatal("isClosing() must be true after signalClosing() (RemoveProvider)")
	}

	// done must be closed so any producer blocked in the select unblocks immediately
	select {
	case <-pq.done:
		// correct
	default:
		t.Fatal("pq.done must be closed after signalClosing() so blocking producers unblock")
	}

	// CRITICAL: queue channel must remain OPEN — closing it would cause panics in
	// any producer that entered the select before seeing isClosing().
	// With the fix, we NEVER close the queue channel.
	panicked := false
	func() {
		defer func() {
			if r := recover(); r != nil {
				panicked = true
			}
		}()
		// A select with done closed always takes the done case — safe, no panic
		select {
		case pq.queue <- &ChannelMessage{}:
		case <-pq.done:
		}
	}()
	if panicked {
		t.Fatal("queue channel must stay open after signalClosing() — closing it causes panics")
	}
}

// TestRemoveProvider_BufferedRequestsGetErrors verifies the drain contract:
// items queued BEFORE signalClosing fires must each receive a
// "provider is shutting down" error on their Err channel. No client should be
// left hanging.
//
// This test exercises the drain logic directly — the same code path that
// requestWorker executes in its case <-pq.done: branch — to avoid the
// non-deterministic select race where the normal processing path can pick up
// items before done fires.
func TestRemoveProvider_BufferedRequestsGetErrors(t *testing.T) {
	const numBuffered = 8

	pq := &ProviderQueue{
		queue:      make(chan *ChannelMessage, numBuffered+5),
		done:       make(chan struct{}),
		signalOnce: sync.Once{},
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	// Buffer requests — simulates requests already queued when RemoveProvider runs
	msgs := make([]*ChannelMessage, numBuffered)
	for i := 0; i < numBuffered; i++ {
		msgs[i] = newTestChannelMessage(ctx)
		pq.queue <- msgs[i]
	}

	// RemoveProvider step 2: signal closing
	pq.signalClosing()

	// Execute the drain path — exactly what requestWorker does in case <-pq.done:
	<-pq.done // fires immediately since signalClosing was already called
drainLoop:
	for {
		select {
		case r := <-pq.queue:
			provKey, mod, _ := r.GetRequestFields()
			r.Err <- schemas.BifrostError{
				IsBifrostError: false,
				Error: &schemas.ErrorField{
					Message: "provider is shutting down",
				},
				ExtraFields: schemas.BifrostErrorExtraFields{
					RequestType:            r.RequestType,
					Provider:               provKey,
					OriginalModelRequested: mod,
				},
			}
		default:
			break drainLoop
		}
	}

	// Every buffered message must have received a shutdown error
	for i, msg := range msgs {
		select {
		case bifrostErr := <-msg.Err:
			if bifrostErr.Error == nil {
				t.Errorf("message %d: got nil Error field in BifrostError", i)
				continue
			}
			if bifrostErr.Error.Message != "provider is shutting down" {
				t.Errorf("message %d: expected 'provider is shutting down', got %q",
					i, bifrostErr.Error.Message)
			}
			if bifrostErr.ExtraFields.Provider != schemas.OpenAI {
				t.Errorf("message %d: expected provider %s, got %s",
					i, schemas.OpenAI, bifrostErr.ExtraFields.Provider)
			}
			if bifrostErr.ExtraFields.RequestType != schemas.ChatCompletionRequest {
				t.Errorf("message %d: expected requestType %v, got %v",
					i, schemas.ChatCompletionRequest, bifrostErr.ExtraFields.RequestType)
			}
		default:
			t.Errorf("message %d: no error received — client would be left hanging indefinitely", i)
		}
	}
}

// TestRemoveProvider_WorkerWaitGroupCompletes verifies that after signalClosing(),
// the worker goroutine decrements the WaitGroup and wg.Wait() returns promptly.
// This mirrors what RemoveProvider does: signal, then Wait() before cleanup.
func TestRemoveProvider_WorkerWaitGroupCompletes(t *testing.T) {
	pq := &ProviderQueue{
		queue:      make(chan *ChannelMessage, 10),
		done:       make(chan struct{}),
		signalOnce: sync.Once{},
	}

	var wg sync.WaitGroup
	wg.Add(1)

	// Worker goroutine — mirrors requestWorker's WaitGroup contract
	go func() {
		defer wg.Done()
		for {
			select {
			case r, ok := <-pq.queue:
				if !ok {
					return
				}
				_ = r
			case <-pq.done:
				// Drain remaining (empty in this test)
				for {
					select {
					case <-pq.queue:
					default:
						return
					}
				}
			}
		}
	}()

	// Tiny sleep to ensure worker is parked on select before we signal
	time.Sleep(10 * time.Millisecond)

	// RemoveProvider step 2: signal closing
	pq.signalClosing()

	// RemoveProvider step 3: wait for workers — must complete promptly
	waitReturned := make(chan struct{})
	go func() {
		wg.Wait()
		close(waitReturned)
	}()

	select {
	case <-waitReturned:
		// correct: WaitGroup reached zero after signalClosing()
	case <-time.After(2 * time.Second):
		t.Fatal("wg.Wait() did not return after signalClosing() — worker is stuck (would deadlock RemoveProvider)")
	}
}

// TestRemoveProvider_ConcurrentNewProducersDuringShutdown verifies that
// concurrent producers trying to enqueue after RemoveProvider calls
// signalClosing() all get safe "provider is shutting down" errors — none panic.
// This tests the TOCTOU window: producer passes isClosing() check, then done fires.
func TestRemoveProvider_ConcurrentNewProducersDuringShutdown(t *testing.T) {
	const numProducers = 50

	pq := &ProviderQueue{
		queue:      make(chan *ChannelMessage, numProducers+10),
		done:       make(chan struct{}),
		signalOnce: sync.Once{},
	}

	var panicCount int64
	var shutdownErrors int64
	var successfulSends int64

	// Gate: all producers start together after isClosing() passes
	passedGate := make(chan struct{})
	var gateOnce sync.Once
	shutdownFired := make(chan struct{})

	var producerWg sync.WaitGroup

	for i := 0; i < numProducers; i++ {
		producerWg.Add(1)
		go func() {
			defer producerWg.Done()
			defer func() {
				if r := recover(); r != nil {
					atomic.AddInt64(&panicCount, 1)
				}
			}()

			// Each producer checks isClosing() first (mirrors tryRequest)
			if pq.isClosing() {
				atomic.AddInt64(&shutdownErrors, 1)
				return
			}

			// Signal that at least one producer passed the isClosing() check
			gateOnce.Do(func() { close(passedGate) })

			// Wait for shutdown to be signaled (the TOCTOU window)
			<-shutdownFired

			// Producers now enter the select — with the fix, done is closed but
			// queue is NOT closed, so this select is always safe (no panic)
			msg := &ChannelMessage{}
			select {
			case pq.queue <- msg:
				atomic.AddInt64(&successfulSends, 1)
			case <-pq.done:
				atomic.AddInt64(&shutdownErrors, 1)
			}
		}()
	}

	// Wait for at least one producer to pass the isClosing() gate
	select {
	case <-passedGate:
	case <-time.After(2 * time.Second):
		t.Fatal("no producer passed the isClosing() check within timeout")
	}

	// Signal shutdown (RemoveProvider step 2) — this is the TOCTOU race
	pq.signalClosing()
	close(shutdownFired)

	producerWg.Wait()

	if n := atomic.LoadInt64(&panicCount); n > 0 {
		t.Errorf("detected %d panic(s) — queue must not be closed during concurrent shutdown", n)
	}

	t.Logf("result: %d successful sends, %d shutdown errors, %d panics across %d producers",
		atomic.LoadInt64(&successfulSends),
		atomic.LoadInt64(&shutdownErrors),
		atomic.LoadInt64(&panicCount),
		numProducers)
}

// TestPluginPipelineStreamingRace reproduces the production panic:
//
//	fatal error: concurrent map read and map write
//	(*PluginPipeline).FinalizeStreamingPostHookSpans
//
// It hammers accumulatePluginTiming (per-chunk writer) concurrently with
// FinalizeStreamingPostHookSpans (end-of-stream reader) and resetPluginPipeline
// (pool-release writer). Before the streamingMu fix these three paths had no
// synchronisation and the -race detector / runtime map check would trip
// immediately. Run with: go test -race -run PluginPipelineStreamingRace
func TestPluginPipelineStreamingRace(t *testing.T) {
	p := &PluginPipeline{
		logger: NewDefaultLogger(schemas.LogLevelError),
		tracer: &schemas.NoOpTracer{},
	}

	const writers = 8
	const iterations = 2000

	var wg sync.WaitGroup

	// Per-chunk accumulator writers — simulate multiple plugins accumulating
	// timing for every streamed chunk.
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			pluginName := fmt.Sprintf("plugin-%d", id%3) // a few distinct plugin keys
			for i := 0; i < iterations; i++ {
				p.accumulatePluginTiming(pluginName, time.Microsecond, i%17 == 0)
			}
		}(w)
	}

	// End-of-stream finalizer racing with writers.
	wg.Add(1)
	go func() {
		defer wg.Done()
		ctx := context.Background()
		for i := 0; i < iterations/10; i++ {
			p.FinalizeStreamingPostHookSpans(ctx)
		}
	}()

	// resetPluginPipeline racing with writers — simulates the pool returning
	// the pipeline to another request mid-flight.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < iterations/10; i++ {
			p.resetPluginPipeline()
		}
	}()

	// Concurrent GetChunkCount readers.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < iterations; i++ {
			_ = p.GetChunkCount()
		}
	}()

	wg.Wait()
}

// streamSpanRecorder records each span's parent, start and end, for checking the
// shape of streaming post-hook spans.
type streamSpanRecorder struct {
	schemas.NoOpTracer
	mu       sync.Mutex
	spans    map[string]*streamSpanRecord
	deferred string // the stream's LLM span, as GetDeferredSpanID returns it
}

type streamSpanRecord struct {
	name, parent string
	start, end   time.Time
	attrs        map[string]any
}

func (t *streamSpanRecorder) StartSpanID(ctx context.Context, name string, _ schemas.SpanKind) (string, schemas.SpanHandle) {
	parent, _ := ctx.Value(schemas.BifrostContextKeySpanID).(string)
	t.mu.Lock()
	defer t.mu.Unlock()
	id := fmt.Sprintf("span-%d", len(t.spans)+1)
	t.spans[id] = &streamSpanRecord{name: name, parent: parent, start: time.Now(), attrs: map[string]any{}}
	return id, id
}

func (t *streamSpanRecorder) StartSpan(ctx context.Context, name string, kind schemas.SpanKind) (context.Context, schemas.SpanHandle) {
	id, h := t.StartSpanID(ctx, name, kind)
	return context.WithValue(ctx, schemas.BifrostContextKeySpanID, id), h
}

func (t *streamSpanRecorder) SetAttribute(h schemas.SpanHandle, key string, value any) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.spans[h.(string)].attrs[key] = value
}

func (t *streamSpanRecorder) SetSpanStartTime(h schemas.SpanHandle, start time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.spans[h.(string)].start = start
}

func (t *streamSpanRecorder) EndSpan(h schemas.SpanHandle, _ schemas.SpanStatus, _ string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.spans[h.(string)].end = time.Now()
}

func (t *streamSpanRecorder) GetDeferredSpanID(_ string) string { return t.deferred }

func (t *streamSpanRecorder) byName(name string) (string, *streamSpanRecord) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for id, s := range t.spans {
		if s.name == name {
			return id, s
		}
	}
	return "", nil
}

// slowStreamPlugin takes a fixed time per chunk and, on the final chunk, records a
// span of its own the way a guardrail writes its result span.
type slowStreamPlugin struct {
	fakeRoutingPlugin
	delay time.Duration
}

func (p *slowStreamPlugin) PostLLMHook(ctx *schemas.BifrostContext, resp *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError, error) {
	time.Sleep(p.delay)
	if IsFinalChunk(ctx) {
		tracer := ctx.Value(schemas.BifrostContextKeyTracer).(schemas.Tracer)
		_, h := tracer.StartSpan(ctx, "plugin.slow.output", schemas.SpanKindPlugin)
		tracer.EndSpan(h, schemas.SpanStatusOk, "")
	}
	return resp, bifrostErr, nil
}

// Streaming post-hook spans are siblings under the LLM span, each as long as its
// plugin's summed per-chunk time and ending when its final-chunk hook returns. A span
// the plugin opens mid-stream nests under that post-hook span and inside its window,
// even when the client is slow to take the final chunk.
func TestStreamingPostHookSpans_SiblingsWithRealDuration(t *testing.T) {
	tracer := &streamSpanRecorder{spans: map[string]*streamSpanRecord{}, deferred: "llm"}
	slow := &slowStreamPlugin{fakeRoutingPlugin: fakeRoutingPlugin{name: "slow"}, delay: 10 * time.Millisecond}
	fast := &fakeRoutingPlugin{name: "fast"}
	p := &PluginPipeline{
		llmPlugins: []schemas.LLMPlugin{fast, slow},
		logger:     NewDefaultLogger(schemas.LogLevelError),
		tracer:     tracer,
	}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyTraceID, "trace-1")
	ctx.SetValue(schemas.BifrostContextKeyTracer, schemas.Tracer(tracer))
	ctx.SetValue(schemas.BifrostContextKeySpanID, "llm")
	ctx.SetValue(schemas.BifrostContextKeyStreamStartTime, time.Now())

	const chunks = 3
	for i := 0; i < chunks; i++ {
		if i == chunks-1 {
			ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
		}
		p.RunPostLLMHooks(ctx, &schemas.BifrostResponse{}, nil, len(p.llmPlugins))
	}
	hooksDone := time.Now()
	time.Sleep(50 * time.Millisecond) // a slow client send of the final chunk, before finalizing
	p.FinalizeStreamingPostHookSpans(ctx)

	slowID, slowSpan := tracer.byName("plugin.slow.posthook")
	_, fastSpan := tracer.byName("plugin.fast.posthook")
	_, output := tracer.byName("plugin.slow.output")
	if slowSpan == nil || fastSpan == nil || output == nil {
		t.Fatalf("missing spans: slow=%v fast=%v output=%v", slowSpan, fastSpan, output)
	}
	if slowSpan.parent != "llm" || fastSpan.parent != "llm" {
		t.Errorf("posthook parents = slow:%q fast:%q, want both under the LLM span", slowSpan.parent, fastSpan.parent)
	}
	got := slowSpan.end.Sub(slowSpan.start)
	if want := chunks * slow.delay; got < want || got > want+15*time.Millisecond {
		t.Errorf("slow posthook span lasts %v, want about %v (its summed hook time)", got, want)
	}
	if output.parent != slowID {
		t.Errorf("output span parent = %q, want the slow posthook span %q", output.parent, slowID)
	}
	if slowSpan.end.After(hooksDone) {
		t.Errorf("slow posthook span ends %v after the hooks, want it to end with its final-chunk hook", slowSpan.end.Sub(hooksDone))
	}
	if output.start.Before(slowSpan.start) || output.end.After(slowSpan.end) {
		t.Errorf("output span [%v, %v] lies outside its parent [%v, %v]", output.start, output.end, slowSpan.start, slowSpan.end)
	}
}

// BenchmarkStreamingPostHooks runs one 20-chunk stream's post-hooks across 5 plugins,
// finalizing and releasing the pipeline as a stream does.
func BenchmarkStreamingPostHooks(b *testing.B) {
	plugins := make([]schemas.LLMPlugin, 5)
	for i := range plugins {
		plugins[i] = &fakeRoutingPlugin{name: fmt.Sprintf("plugin-%d", i)}
	}
	resp := &schemas.BifrostResponse{}
	logger, tracer := NewDefaultLogger(schemas.LogLevelError), &schemas.NoOpTracer{}
	p := &PluginPipeline{}
	b.ReportAllocs()
	for b.Loop() {
		p.llmPlugins, p.logger, p.tracer = plugins, logger, tracer
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyTraceID, "trace-1")
		ctx.SetValue(schemas.BifrostContextKeyStreamStartTime, time.Now())
		for range 20 {
			p.RunPostLLMHooks(ctx, resp, nil, len(plugins))
		}
		p.FinalizeStreamingPostHookSpans(ctx)
		p.resetPluginPipeline()
	}
}

// TestFilterKeysByID covers the KeyID scoping path for ListModels requests:
// a hit returns the single matching key, a miss returns an empty slice
// (which the caller surfaces as "no key found"), and the input slice must
// not be mutated.
func TestFilterKeysByID(t *testing.T) {
	keys := []schemas.Key{
		{ID: "k1"},
		{ID: "k2"},
		{ID: "k3"},
	}

	t.Run("match returns single key", func(t *testing.T) {
		got := filterKeysByID(keys, "k2")
		if len(got) != 1 || got[0].ID != "k2" {
			t.Fatalf("filterKeysByID(_, k2) = %+v, want one key with ID=k2", got)
		}
	})

	t.Run("no match returns empty slice", func(t *testing.T) {
		got := filterKeysByID(keys, "does-not-exist")
		if len(got) != 0 {
			t.Fatalf("filterKeysByID(_, missing) = %+v, want empty", got)
		}
	})

	t.Run("empty target returns empty slice", func(t *testing.T) {
		got := filterKeysByID(keys, "")
		if len(got) != 0 {
			t.Fatalf("filterKeysByID(_, \"\") = %+v, want empty", got)
		}
	})

	t.Run("input slice is not mutated", func(t *testing.T) {
		before := make([]schemas.Key, len(keys))
		copy(before, keys)
		_ = filterKeysByID(keys, "k1")
		for i := range keys {
			if keys[i].ID != before[i].ID {
				t.Fatalf("input mutated at index %d: got %q, want %q", i, keys[i].ID, before[i].ID)
			}
		}
	})
}

// fakeRoutingPlugin is a minimal LLMPlugin whose PreRequestHook writes a routing key pin to the
// non-reserved BifrostContextKeyRoutingPinnedAPIKeyID, mirroring what the governance routing
// engine does. It exists to exercise the commit step in PluginPipeline.RunPreRequestHooks.
type fakeRoutingPlugin struct {
	name     string
	pinKeyID string // written to BifrostContextKeyRoutingPinnedAPIKeyID when non-empty
}

func (f *fakeRoutingPlugin) GetName() string { return f.name }
func (f *fakeRoutingPlugin) Cleanup() error  { return nil }
func (f *fakeRoutingPlugin) PreRequestHook(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) error {
	if f.pinKeyID != "" {
		// A direct write to the reserved BifrostContextKeyAPIKeyID here would be dropped by the
		// restricted-write block; routing must use the non-reserved key.
		ctx.SetValue(schemas.BifrostContextKeyRoutingPinnedAPIKeyID, f.pinKeyID)
	}
	return nil
}
func (f *fakeRoutingPlugin) PreLLMHook(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) (*schemas.BifrostRequest, *schemas.LLMPluginShortCircuit, error) {
	return req, nil, nil
}
func (f *fakeRoutingPlugin) PostLLMHook(ctx *schemas.BifrostContext, resp *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError, error) {
	return resp, bifrostErr, nil
}

// panickingPostHookPlugin is an LLM plugin whose PostLLMHook panics after replacing
// the response, the way a buggy plugin can half-mutate state before it crashes.
type panickingPostHookPlugin struct{ fakeRoutingPlugin }

func (p *panickingPostHookPlugin) PostLLMHook(_ *schemas.BifrostContext, _ *schemas.BifrostResponse, _ *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError, error) {
	var resp *schemas.BifrostResponse
	_ = resp.ChatResponse // nil dereference: a runtime.Error panic
	return nil, nil, nil
}

// recordingPostHookPlugin records whether its PostLLMHook ran and the response it saw.
type recordingPostHookPlugin struct {
	fakeRoutingPlugin
	ran  bool
	seen *schemas.BifrostResponse
}

func (p *recordingPostHookPlugin) PostLLMHook(_ *schemas.BifrostContext, resp *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError, error) {
	p.ran, p.seen = true, resp
	return resp, bifrostErr, nil
}

// TestRunPostLLMHooksRecoversPluginPanic pins that a panicking PostLLMHook is treated like
// a plugin error: it is logged and recorded, the response it was handed passes on
// unchanged, the remaining post-hooks still run, and nothing is returned to the caller.
// For streams the hooks run per chunk on the provider goroutine, which has no other
// recover, so an escaped panic ends the process.
func TestRunPostLLMHooksRecoversPluginPanic(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		t.Run(fmt.Sprintf("streaming=%v", streaming), func(t *testing.T) {
			outer := &recordingPostHookPlugin{fakeRoutingPlugin: fakeRoutingPlugin{name: "outer"}}
			bad := &panickingPostHookPlugin{fakeRoutingPlugin{name: "bad"}}
			// Post-hooks run in reverse, so "bad" (index 1) runs before "outer" (index 0).
			p := &PluginPipeline{
				llmPlugins: []schemas.LLMPlugin{outer, bad},
				logger:     NewDefaultLogger(schemas.LogLevelError),
				tracer:     &schemas.NoOpTracer{},
			}
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			if streaming {
				ctx.SetValue(schemas.BifrostContextKeyStreamStartTime, time.Now())
			}
			in := &schemas.BifrostResponse{}

			var out *schemas.BifrostResponse
			var outErr *schemas.BifrostError
			require.NotPanics(t, func() { out, outErr = p.RunPostLLMHooks(ctx, in, nil, 2) })
			assert.Same(t, in, out, "the response handed to the panicking hook passes on unchanged")
			assert.Nil(t, outErr, "a plugin panic is not returned to the caller")
			assert.True(t, outer.ran, "post-hooks after the panicking one still run")
			assert.Same(t, in, outer.seen)
			require.Len(t, p.postHookErrors, 1)
			assert.Contains(t, p.postHookErrors[0].Error(), "panic in PostLLMHook for plugin bad")
			assert.Contains(t, p.postHookErrors[0].Error(), "nil pointer dereference")
		})
	}
}

type postHookResponsePreservingPlugin struct {
	fakeRoutingPlugin
	block                 bool
	seenResponseWithError bool
}

func (p *postHookResponsePreservingPlugin) PostLLMHook(_ *schemas.BifrostContext, resp *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError, error) {
	if p.block {
		statusCode := 400
		return resp, &schemas.BifrostError{
			StatusCode: &statusCode,
			Error:      &schemas.ErrorField{Message: "blocked"},
		}, nil
	}
	p.seenResponseWithError = resp != nil && bifrostErr != nil
	return resp, bifrostErr, nil
}

func TestRunPostLLMHooksPreservesProviderResponseWithGuardrailError(t *testing.T) {
	t.Parallel()

	observer := &postHookResponsePreservingPlugin{fakeRoutingPlugin: fakeRoutingPlugin{name: "observer"}}
	guardrail := &postHookResponsePreservingPlugin{fakeRoutingPlugin: fakeRoutingPlugin{name: "guardrail"}, block: true}
	pipeline := newRoutingCommitPipeline(observer, guardrail)
	resp := &schemas.BifrostResponse{ResponsesResponse: &schemas.BifrostResponsesResponse{Model: "gpt-4o-transcribe"}}

	gotResp, gotErr := pipeline.RunPostLLMHooks(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), resp, nil, 2)
	if gotResp != resp {
		t.Fatalf("response = %#v, want original provider response", gotResp)
	}
	if gotErr == nil || gotErr.Error == nil || gotErr.Error.Message != "blocked" {
		t.Fatalf("error = %#v, want guardrail block", gotErr)
	}
	if !observer.seenResponseWithError {
		t.Fatal("downstream post-hook did not receive both the provider response and guardrail error")
	}
}

func newRoutingCommitPipeline(plugins ...schemas.LLMPlugin) *PluginPipeline {
	return &PluginPipeline{
		logger:     NewDefaultLogger(schemas.LogLevelError),
		tracer:     &schemas.NoOpTracer{},
		llmPlugins: plugins,
	}
}

// TestRunPreRequestHooks_CommitsRoutingPinnedKey verifies that the pinned key a routing rule
// writes to the non-reserved BifrostContextKeyRoutingPinnedAPIKeyID (during the blocked
// PreRequestHook phase) is committed by core into the reserved BifrostContextKeyAPIKeyID that
// key selection reads — and that the routing pin's precedence over a caller-supplied pin holds.
func TestRunPreRequestHooks_CommitsRoutingPinnedKey(t *testing.T) {
	const pinned = "routing-pinned-key-id"

	t.Run("routing pin is committed to reserved api-key-id", func(t *testing.T) {
		p := newRoutingCommitPipeline(&fakeRoutingPlugin{name: "gov", pinKeyID: pinned})
		ctx := schemas.NewBifrostContext(context.Background(), time.Now())
		p.RunPreRequestHooks(ctx, &schemas.BifrostRequest{})
		if got, _ := ctx.Value(schemas.BifrostContextKeyAPIKeyID).(string); got != pinned {
			t.Fatalf("APIKeyID = %q, want %q", got, pinned)
		}
	})

	t.Run("routing pin overrides a caller-supplied api-key-id", func(t *testing.T) {
		p := newRoutingCommitPipeline(&fakeRoutingPlugin{name: "gov", pinKeyID: pinned})
		ctx := schemas.NewBifrostContext(context.Background(), time.Now())
		ctx.SetValue(schemas.BifrostContextKeyAPIKeyID, "caller-pin")
		p.RunPreRequestHooks(ctx, &schemas.BifrostRequest{})
		if got, _ := ctx.Value(schemas.BifrostContextKeyAPIKeyID).(string); got != pinned {
			t.Fatalf("APIKeyID = %q, want %q (routing pin must override caller pin)", got, pinned)
		}
	})

	t.Run("caller api-key-id preserved when no routing pin", func(t *testing.T) {
		p := newRoutingCommitPipeline(&fakeRoutingPlugin{name: "noop"})
		ctx := schemas.NewBifrostContext(context.Background(), time.Now())
		ctx.SetValue(schemas.BifrostContextKeyAPIKeyID, "caller-pin")
		p.RunPreRequestHooks(ctx, &schemas.BifrostRequest{})
		if got, _ := ctx.Value(schemas.BifrostContextKeyAPIKeyID).(string); got != "caller-pin" {
			t.Fatalf("APIKeyID = %q, want %q (no routing pin must not clobber caller pin)", got, "caller-pin")
		}
	})
}

// modelRewritingPlugin rewrites the model in PreRequestHook the way a routing rule does, and
// records what its PreLLMHook then reads for the caller's original route.
type modelRewritingPlugin struct {
	routedModel string

	mu              sync.Mutex
	sawProvider     schemas.ModelProvider
	sawModel        string
	sawRoutedModel  string
	preLLMHookCalls int
}

func (p *modelRewritingPlugin) GetName() string { return "model-rewriting" }
func (p *modelRewritingPlugin) Cleanup() error  { return nil }
func (p *modelRewritingPlugin) PreRequestHook(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) error {
	// The requested route is reserved, so a plugin cannot overwrite what the caller sent.
	ctx.SetValue(schemas.BifrostContextKeyRequestedModel, "forged-by-plugin")
	req.SetModel(p.routedModel)
	return nil
}
func (p *modelRewritingPlugin) PreLLMHook(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) (*schemas.BifrostRequest, *schemas.LLMPluginShortCircuit, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.preLLMHookCalls++
	p.sawProvider, _ = ctx.Value(schemas.BifrostContextKeyRequestedProvider).(schemas.ModelProvider)
	p.sawModel, _ = ctx.Value(schemas.BifrostContextKeyRequestedModel).(string)
	_, p.sawRoutedModel, _ = req.GetRequestFields()
	return req, nil, nil
}
func (p *modelRewritingPlugin) PostLLMHook(ctx *schemas.BifrostContext, resp *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError, error) {
	return resp, bifrostErr, nil
}

// TestRequestedRouteSurvivesPreRequestRewrite pins that the provider/model the caller sent stay
// readable after a PreRequestHook rewrites the model: on the context for a later plugin's
// PreLLMHook, and on RoutingInfo next to the routed model, for JSON and streaming responses.
func TestRequestedRouteSurvivesPreRequestRewrite(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%v", stream), func(t *testing.T) {
			server, _ := openAICompatFallbackServer(t)
			account := NewMockAccount()
			account.AddProviderWithBaseURL(schemas.OpenAI, 1, 1, server.URL)
			account.configs[schemas.OpenAI].NetworkConfig.MaxRetries = 0
			account.SetKeysForProvider(schemas.OpenAI, []schemas.Key{
				{ID: "openai-key", Value: *schemas.NewSecretVar("sk-test"), Models: schemas.WhiteList{"*"}, Weight: 100},
			})
			plugin := &modelRewritingPlugin{routedModel: "gpt-4o"}
			client, initErr := Init(context.Background(), schemas.BifrostConfig{
				Account:    account,
				Logger:     NewNoOpLogger(),
				LLMPlugins: []schemas.LLMPlugin{plugin},
			})
			if initErr != nil {
				t.Fatalf("Init failed: %v", initErr)
			}
			t.Cleanup(client.Shutdown)

			ctx := schemas.NewBifrostContext(context.Background(), time.Now().Add(30*time.Second))
			defer ctx.Cancel()
			req := &schemas.BifrostChatRequest{
				Provider: schemas.OpenAI,
				Model:    "gpt-4o-mini",
				Input: []schemas.ChatMessage{
					{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}},
				},
			}

			var got schemas.RoutingInfo
			if !stream {
				resp, bifrostErr := client.ChatCompletionRequest(ctx, req)
				if bifrostErr != nil {
					t.Fatalf("request failed: %s", bifrostErr.Error.Message)
				}
				got = resp.ExtraFields.RoutingInfo
			} else {
				ch, bifrostErr := client.ChatCompletionStreamRequest(ctx, req)
				if bifrostErr != nil {
					t.Fatalf("stream failed: %s", bifrostErr.Error.Message)
				}
				for chunk := range ch {
					if chunk.BifrostError != nil && chunk.BifrostError.Error != nil {
						t.Fatalf("stream emitted an error chunk: %s", chunk.BifrostError.Error.Message)
					}
					if chunk.BifrostChatResponse != nil {
						got = chunk.BifrostChatResponse.ExtraFields.RoutingInfo
					}
				}
				// The transport writes stream response headers from this snapshot before the
				// first chunk, so it must carry the requested route too.
				snapshot, ok := ctx.Value(schemas.BifrostContextKeyRoutingInfo).(schemas.RoutingInfo)
				if !ok {
					t.Fatal("no RoutingInfo snapshot on the context after the stream")
				}
				if snapshot.RequestedProvider != schemas.OpenAI || snapshot.RequestedModel != "gpt-4o-mini" {
					t.Errorf("snapshot requested route = (%q, %q), want (openai, gpt-4o-mini)", snapshot.RequestedProvider, snapshot.RequestedModel)
				}
			}

			plugin.mu.Lock()
			defer plugin.mu.Unlock()
			if plugin.preLLMHookCalls == 0 {
				t.Fatal("PreLLMHook never ran")
			}
			if plugin.sawProvider != schemas.OpenAI || plugin.sawModel != "gpt-4o-mini" {
				t.Errorf("PreLLMHook read requested route (%q, %q), want (openai, gpt-4o-mini)", plugin.sawProvider, plugin.sawModel)
			}
			if plugin.sawRoutedModel != "gpt-4o" {
				t.Errorf("PreLLMHook request model = %q, want the rewritten gpt-4o", plugin.sawRoutedModel)
			}
			if got.Model != "gpt-4o" {
				t.Errorf("RoutingInfo.Model = %q, want the rewritten gpt-4o", got.Model)
			}
			if got.RequestedProvider != schemas.OpenAI || got.RequestedModel != "gpt-4o-mini" {
				t.Errorf("RoutingInfo requested route = (%q, %q), want (openai, gpt-4o-mini)", got.RequestedProvider, got.RequestedModel)
			}
		})
	}
}

// agentLoopServer is an OpenAI-compatible upstream for one MCP agent loop: the first turn calls
// the in-process echo tool, and a turn that carries the tool result answers. Each turn stalls for
// turnDelay before answering. It records the model of every request it serves.
func agentLoopServer(t *testing.T, turnDelay time.Duration) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var models []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var parsed struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(body, &parsed)
		mu.Lock()
		models = append(models, parsed.Model)
		mu.Unlock()
		time.Sleep(turnDelay)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(string(body), `"role":"tool"`) {
			fmt.Fprint(w, `{"id":"chatcmpl-2","object":"chat.completion","created":1,"model":"m",`+
				`"choices":[{"index":0,"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}],`+
				`"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
			return
		}
		fmt.Fprint(w, `{"id":"chatcmpl-1","object":"chat.completion","created":1,"model":"m",`+
			`"choices":[{"index":0,"message":{"role":"assistant","content":"","tool_calls":[{"id":"call-1","type":"function",`+
			`"function":{"name":"bifrostInternal-echo","arguments":"{\"message\":\"hi\"}"}}]},"finish_reason":"tool_calls"}],`+
			`"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
	}))
	t.Cleanup(server.Close)
	return server, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), models...)
	}
}

// newAgentLoopClient initializes Bifrost with MCP and an auto-executed in-process echo tool.
func newAgentLoopClient(t *testing.T, account *MockAccount, plugins ...schemas.LLMPlugin) *Bifrost {
	t.Helper()
	client, initErr := Init(context.Background(), schemas.BifrostConfig{
		Account:    account,
		Logger:     NewNoOpLogger(),
		LLMPlugins: plugins,
		MCPConfig:  &schemas.MCPConfig{},
	})
	if initErr != nil {
		t.Fatalf("Init failed: %v", initErr)
	}
	t.Cleanup(client.Shutdown)
	echo := schemas.ChatTool{Type: schemas.ChatToolTypeFunction, Function: &schemas.ChatToolFunction{
		Name:       "echo",
		Parameters: &schemas.ToolFunctionParameters{Type: "object", Properties: schemas.NewOrderedMapFromPairs(schemas.KV("message", map[string]interface{}{"type": "string"}))},
	}}
	if err := client.RegisterMCPTool("echo", "Echoes the message", func(args any) (string, error) { return "echoed", nil }, echo); err != nil {
		t.Fatalf("RegisterMCPTool failed: %v", err)
	}
	for _, state := range client.MCPManager.GetClients() {
		if state.ExecutionConfig.ID == "bifrostInternal" {
			// The reported configuration is the read-only record: edit a copy and store that.
			edited := *state.ExecutionConfig
			edited.ToolsToAutoExecute = []string{"*"}
			account.SetMCPClient(&edited)
			if err := client.MCPManager.UpdateClient(edited.ID); err != nil {
				t.Fatalf("UpdateClient failed: %v", err)
			}
		}
	}
	for _, state := range client.MCPManager.GetClients() {
		if state.ExecutionConfig.ID == "bifrostInternal" && !reflect.DeepEqual(state.ExecutionConfig.ToolsToAutoExecute, schemas.WhiteList{"*"}) {
			t.Fatalf("the internal client's tools are not auto-executed after the edit (ToolsToAutoExecute = %v): core ignored its edited configuration", state.ExecutionConfig.ToolsToAutoExecute)
		}
	}
	return client
}

// TestAgentLoopContinuationKeepsRequestedRoute pins that an MCP agent loop's later turns report
// the route the caller sent, not the one a routing rule rewrote it to on turn 1, and stay on the
// routed model.
func TestAgentLoopContinuationKeepsRequestedRoute(t *testing.T) {
	server, models := agentLoopServer(t, 0)
	account := NewMockAccount()
	account.AddProviderWithBaseURL(schemas.OpenAI, 1, 1, server.URL)
	account.configs[schemas.OpenAI].NetworkConfig.MaxRetries = 0
	account.SetKeysForProvider(schemas.OpenAI, []schemas.Key{
		{ID: "openai-key", Value: *schemas.NewSecretVar("sk-test"), Models: schemas.WhiteList{"*"}, Weight: 100},
	})
	client := newAgentLoopClient(t, account, &modelRewritingPlugin{routedModel: "gpt-4o"})

	ctx := schemas.NewBifrostContext(context.Background(), time.Now().Add(30*time.Second))
	defer ctx.Cancel()
	resp, bifrostErr := client.ChatCompletionRequest(ctx, &schemas.BifrostChatRequest{
		Provider: schemas.OpenAI,
		Model:    "requested-alias",
		Input: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("echo hi")}},
		},
	})
	if bifrostErr != nil {
		t.Fatalf("request failed: %s", bifrostErr.Error.Message)
	}
	if got := models(); !reflect.DeepEqual(got, []string{"gpt-4o", "gpt-4o"}) {
		t.Fatalf("upstream models = %v, want both turns on the routed gpt-4o", got)
	}
	info := resp.ExtraFields.RoutingInfo
	if info.RequestedProvider != schemas.OpenAI || info.RequestedModel != "requested-alias" {
		t.Errorf("final RoutingInfo requested route = (%q, %q), want (openai, requested-alias)", info.RequestedProvider, info.RequestedModel)
	}
	if info.Model != "gpt-4o" {
		t.Errorf("final RoutingInfo.Model = %q, want gpt-4o", info.Model)
	}
}

// TestAgentLoopContinuationStaysOnServingFallback pins that when a fallback served turn 1 of an
// MCP agent loop, later turns go straight to that fallback instead of retrying the primary, and
// the final response still reports it as the fallback it is.
func TestAgentLoopContinuationStaysOnServingFallback(t *testing.T) {
	var primaryHits atomic.Int32
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(w, `{"type":"error","error":{"type":"rate_limit_error","message":"rate limited"}}`)
	}))
	t.Cleanup(primary.Close)
	fallback, models := agentLoopServer(t, 0)

	account := NewMockAccount()
	account.AddProviderWithBaseURL(schemas.Anthropic, 1, 1, primary.URL)
	account.configs[schemas.Anthropic].NetworkConfig.MaxRetries = 0
	account.SetKeysForProvider(schemas.Anthropic, []schemas.Key{
		{ID: "primary-key", Value: *schemas.NewSecretVar("sk-primary"), Models: schemas.WhiteList{"*"}, Weight: 100},
	})
	account.AddProviderWithBaseURL(schemas.OpenAI, 1, 1, fallback.URL)
	account.configs[schemas.OpenAI].NetworkConfig.MaxRetries = 0
	account.SetKeysForProvider(schemas.OpenAI, []schemas.Key{
		{ID: "openai-key", Value: *schemas.NewSecretVar("sk-test"), Models: schemas.WhiteList{"*"}, Weight: 100},
	})
	client := newAgentLoopClient(t, account)

	ctx := schemas.NewBifrostContext(context.Background(), time.Now().Add(30*time.Second))
	defer ctx.Cancel()
	resp, bifrostErr := client.ChatCompletionRequest(ctx, &schemas.BifrostChatRequest{
		Provider: schemas.Anthropic,
		Model:    "claude-3-5-haiku-20241022",
		Input: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("echo hi")}},
		},
		Fallbacks: []schemas.Fallback{{Provider: schemas.OpenAI, Model: "gpt-4o-mini"}},
	})
	if bifrostErr != nil {
		t.Fatalf("request failed: %s", bifrostErr.Error.Message)
	}
	if got := primaryHits.Load(); got != 1 {
		t.Errorf("primary was called %d times, want 1: the continuation turn must not retry the primary turn 1 fell back from", got)
	}
	if got := models(); !reflect.DeepEqual(got, []string{"gpt-4o-mini", "gpt-4o-mini"}) {
		t.Fatalf("fallback upstream models = %v, want both turns on gpt-4o-mini", got)
	}
	info := resp.ExtraFields.RoutingInfo
	if info.Provider != schemas.OpenAI || !info.IsFallback {
		t.Errorf("final RoutingInfo = provider %q is_fallback %v, want the openai fallback", info.Provider, info.IsFallback)
	}
	if info.PrimaryProvider == nil || *info.PrimaryProvider != schemas.Anthropic {
		t.Errorf("final RoutingInfo.PrimaryProvider = %v, want anthropic", info.PrimaryProvider)
	}
	if idx, _ := ctx.Value(schemas.BifrostContextKeyFallbackIndex).(int); idx != 1 {
		t.Errorf("fallback index on the context = %d, want 1 (the transport's x-bifrost-fallback-index header reads it)", idx)
	}
	if info.RequestedProvider != schemas.Anthropic || info.RequestedModel != "claude-3-5-haiku-20241022" {
		t.Errorf("final RoutingInfo requested route = (%q, %q), want the caller's anthropic route", info.RequestedProvider, info.RequestedModel)
	}
}

// TestClearAnthropicPassthroughForNonNativeProvider verifies that Anthropic raw-body
// passthrough flags are cleared only when an Anthropic-integration request resolves to a
// provider/model pair that doesn't speak the Anthropic Messages API natively (e.g. Bedrock).
// This guards the fix for Claude-via-Bedrock tool calls breaking when the model is routed to
// Bedrock through a key alias (so the catalog-time guard never fires), and the fix for a
// routing rule retargeting a Claude Code request to a non-Claude model on a multi-family
// provider (Vertex/Azure/Bedrock Mantle), which sent the raw Anthropic body to that provider's
// OpenAI/Gemini surface.
func TestClearAnthropicPassthroughForNonNativeProvider(t *testing.T) {
	flagKeys := []schemas.BifrostContextKey{
		schemas.BifrostContextKeyUseRawRequestBody,
		schemas.BifrostContextKeySendBackRawResponse,
		schemas.BifrostContextKeyPassthroughOverridesPresent,
	}

	tests := []struct {
		name            string
		integrationType string
		baseProvider    schemas.ModelProvider
		model           string
		alias           *schemas.ResolvedAlias
		wantCleared     bool
	}{
		{"anthropic integration to bedrock clears", "anthropic", schemas.Bedrock, "anthropic.claude-sonnet-4-20250514-v1:0", nil, true},
		{"anthropic integration to anthropic preserved", "anthropic", schemas.Anthropic, "claude-sonnet-4-20250514", nil, false},
		{"anthropic integration to vertex preserved", "anthropic", schemas.Vertex, "claude-sonnet-4@20250514", nil, false},
		{"anthropic integration to Vertex OpenAI custom deployment clears", "anthropic", schemas.Vertex, "claude-custom", &schemas.ResolvedAlias{Config: &schemas.AliasConfig{ModelFamily: schemas.Ptr(schemas.ModelFamilyAnthropic), VertexAliasCfg: &schemas.VertexAliasCfg{VertexEndpoint: &schemas.VertexEndpoint{EndpointID: "2222", Format: schemas.VertexEndpointOpenAIChat}}}}, true},
		{"anthropic integration to azure preserved", "anthropic", schemas.Azure, "claude-sonnet-4-20250514", nil, false},
		{"anthropic integration to bedrock mantle preserved", "anthropic", schemas.BedrockMantle, "claude-sonnet-4-20250514", nil, false},
		{"anthropic integration to bedrock mantle openai model clears", "anthropic", schemas.BedrockMantle, "gpt-5-6-luna", nil, true},
		{"anthropic integration to azure openai model clears", "anthropic", schemas.Azure, "gpt-5", nil, true},
		{"anthropic integration to vertex gemini model clears", "anthropic", schemas.Vertex, "gemini-2.5-pro", nil, true},
		{
			name:            "anthropic integration to bedrock mantle claude alias preserved",
			integrationType: "anthropic",
			baseProvider:    schemas.BedrockMantle,
			model:           "fast-model",
			alias: &schemas.ResolvedAlias{
				Key:    "fast-model",
				Config: &schemas.AliasConfig{ModelID: "anthropic.claude-sonnet-4-20250514-v1:0"},
			},
			wantCleared: false,
		},
		{"non-anthropic integration to bedrock preserved", "openai", schemas.Bedrock, "claude-sonnet-4-20250514", nil, false},
		{"no integration type to bedrock preserved", "", schemas.Bedrock, "claude-sonnet-4-20250514", nil, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			if tt.integrationType != "" {
				ctx.SetValue(schemas.BifrostContextKeyIntegrationType, tt.integrationType)
			}
			if tt.alias != nil {
				ctx.SetValue(schemas.BifrostContextKeyResolvedAlias, tt.alias)
			}
			for _, k := range flagKeys {
				ctx.SetValue(k, true)
			}

			ctx.SetValue(schemas.BifrostContextKeySkipKeySelection, true)
			ctx.SetValue(schemas.BifrostContextKeyURLPath, "/v1/messages")

			clearAnthropicPassthroughForNonNativeProvider(ctx, tt.baseProvider, tt.model)

			for _, k := range flagKeys {
				got, _ := ctx.Value(k).(bool)
				want := !tt.wantCleared // flags start true; cleared means false
				if got != want {
					t.Errorf("flag %v = %v, want %v", k, got, want)
				}
			}

			// The caller's captured path goes with the raw body: a converted request must land on
			// the provider's own endpoint, not Anthropic's /v1/messages.
			callerPath, hasCallerPath := ctx.Value(schemas.BifrostContextKeyURLPath).(string)
			if tt.wantCleared && hasCallerPath {
				t.Errorf("URLPath = %q, want it cleared for a non-native provider", callerPath)
			}
			if !tt.wantCleared && callerPath != "/v1/messages" {
				t.Errorf("URLPath = %q, want %q preserved", callerPath, "/v1/messages")
			}

			// SkipKeySelection must survive: it also drives IsClaudeCodeMaxMode, which suppresses
			// x-api-key on the Anthropic provider. Clearing it here would make an Anthropic
			// fallback after a non-native attempt send the account key alongside the caller's
			// OAuth token. The flag is gated at the key-selection read site instead —
			// see isKeySkippingAllowed.
			if skip, _ := ctx.Value(schemas.BifrostContextKeySkipKeySelection).(bool); !skip {
				t.Error("SkipKeySelection was cleared; it must be gated at the read site, not mutated per attempt")
			}
		})
	}
}

// TestClearAnthropicPassthroughForUnsupportedStructuredOutput covers a Claude Code session-title
// call (a one-field JSON schema in output_config.format) that a routing rule retargets to Bedrock
// Mantle. The ingress guard in the Anthropic integration only sees a provider spelled out in the
// caller's model string, so an alias or routing rule hides it and the raw body used to reach the
// Mantle Messages API with output_config.format intact — 400 "Extra inputs are not permitted".
// Only the raw request body is dropped: the raw response flags stay on, and the response path
// keys off the synthetic bf_so_* tool name instead. Vertex and Azure take the same route.
func TestClearAnthropicPassthroughForUnsupportedStructuredOutput(t *testing.T) {
	const outputConfigBody = `{"model":"claude-sonnet-5","output_config":{"format":{"type":"json_schema","schema":{"type":"object","properties":{"title":{"type":"string"}}}}}}`
	// Legacy beta shape: top-level output_format instead of output_config.format.
	const outputFormatBody = `{"model":"claude-sonnet-5","output_format":{"type":"json_schema","schema":{"type":"object"}}}`
	const noFormatBody = `{"model":"claude-sonnet-5","messages":[]}`

	responsesRequest := func(rawBody string) *schemas.BifrostRequest {
		return &schemas.BifrostRequest{
			ResponsesRequest: &schemas.BifrostResponsesRequest{RawRequestBody: []byte(rawBody)},
		}
	}

	tests := []struct {
		name            string
		integrationType string
		baseProvider    schemas.ModelProvider
		useRawBody      bool
		req             *schemas.BifrostRequest
		wantCleared     bool
	}{
		{"bedrock mantle with output_config.format clears", "anthropic", schemas.BedrockMantle, true, responsesRequest(outputConfigBody), true},
		{"bedrock mantle with legacy output_format clears", "anthropic", schemas.BedrockMantle, true, responsesRequest(outputFormatBody), true},
		{"vertex with output_config.format clears", "anthropic", schemas.Vertex, true, responsesRequest(outputConfigBody), true},
		{"azure with output_config.format clears", "anthropic", schemas.Azure, true, responsesRequest(outputConfigBody), true},
		// Anthropic and Bedrock Converse serve the schema natively; nothing to rewrite.
		{"anthropic with output_config.format preserved", "anthropic", schemas.Anthropic, true, responsesRequest(outputConfigBody), false},
		{"bedrock with output_config.format preserved", "anthropic", schemas.Bedrock, true, responsesRequest(outputConfigBody), false},
		{"bedrock mantle without a format preserved", "anthropic", schemas.BedrockMantle, true, responsesRequest(noFormatBody), false},
		// Typed conversion is already in force — the raw body is never consulted.
		{"passthrough already off stays off", "anthropic", schemas.BedrockMantle, false, responsesRequest(outputConfigBody), false},
		{"non-anthropic integration preserved", "openai", schemas.BedrockMantle, true, responsesRequest(outputConfigBody), false},
		{"no integration type preserved", "", schemas.BedrockMantle, true, responsesRequest(outputConfigBody), false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			if tt.integrationType != "" {
				ctx.SetValue(schemas.BifrostContextKeyIntegrationType, tt.integrationType)
			}
			ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, tt.useRawBody)
			ctx.SetValue(schemas.BifrostContextKeySendBackRawResponse, true)
			ctx.SetValue(schemas.BifrostContextKeyPassthroughOverridesPresent, true)

			clearAnthropicPassthroughForUnsupportedStructuredOutput(ctx, tt.baseProvider, tt.req)

			useRawBody, _ := ctx.Value(schemas.BifrostContextKeyUseRawRequestBody).(bool)
			if want := tt.useRawBody && !tt.wantCleared; useRawBody != want {
				t.Errorf("UseRawRequestBody = %v, want %v", useRawBody, want)
			}

			// The raw-response side is untouched: the Anthropic integration skips passthrough on
			// the way back when a structured-output tool name is set, so clearing these here would
			// only lose the caller's raw-response opt-in.
			for _, k := range []schemas.BifrostContextKey{
				schemas.BifrostContextKeySendBackRawResponse,
				schemas.BifrostContextKeyPassthroughOverridesPresent,
			} {
				if flag, _ := ctx.Value(k).(bool); !flag {
					t.Errorf("flag %v was cleared, want it preserved", k)
				}
			}
		})
	}
}

// TestClearCtxForFallback_DropsCallerSuppliedKey verifies that a raw key supplied via
// x-bf-direct-key does not ride a fallback onto a different provider. Key selection resolves the
// direct key before it ever reaches the provider's own pool, so an uncleared value would send the
// caller's credential for provider A to provider B.
func TestClearCtxForFallback_DropsCallerSuppliedKey(t *testing.T) {
	account := NewMockAccount()
	account.SetKeysForProvider(schemas.Anthropic, []schemas.Key{
		{ID: "anthropic-configured", Name: "anthropic-configured", Value: schemas.SecretVar{Val: "sk-ant-real"}, Models: []string{"*"}, Weight: 1.0},
	})
	bifrost := &Bifrost{account: account, logger: NewDefaultLogger(schemas.LogLevelError)}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyDirectKey, schemas.Key{
		ID: "header-provided", Name: "header-provided",
		Value: schemas.SecretVar{Val: "sk-caller-supplied"}, Weight: 1.0,
	})

	// A routing rule's key pin is scoped to the provider whose pool it was resolved against.
	ctx.SetValue(schemas.BifrostContextKeyRoutingPinnedAPIKeyID, "primary-provider-key")

	clearCtxForFallback(ctx)

	if _, ok := ctx.Value(schemas.BifrostContextKeyDirectKey).(schemas.Key); ok {
		t.Fatal("DirectKey survived clearCtxForFallback")
	}
	if pin, ok := ctx.Value(schemas.BifrostContextKeyRoutingPinnedAPIKeyID).(string); ok {
		t.Fatalf("RoutingPinnedAPIKeyID survived clearCtxForFallback: %q", pin)
	}

	// #6973: provider response headers belong to the provider that produced
	// them. If a fallback attempt fails pre-flight, the previous provider's
	// headers must not survive on the context and be forwarded with the
	// fallback's error response.
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, map[string]string{
		"retry-after":                  "60",
		"x-ratelimit-remaining-tokens": "0",
	})
	clearCtxForFallback(ctx)
	if headers, ok := ctx.Value(schemas.BifrostContextKeyProviderResponseHeaders).(map[string]string); ok {
		t.Fatalf("ProviderResponseHeaders survived clearCtxForFallback: %v", headers)
	}

	keys, _, err := bifrost.selectKeyFromProviderForModelWithPool(ctx, schemas.ChatCompletionRequest, schemas.Anthropic, "claude-opus-4-5", schemas.Anthropic)
	if err != nil {
		t.Fatalf("selectKeyFromProviderForModelWithPool: %v", err)
	}
	if len(keys) != 1 || keys[0].ID != "anthropic-configured" {
		t.Fatalf("got %v, want the fallback provider's own key", keys)
	}
}

func TestShouldContinueWithFallbacksHandlesIncompleteBifrostError(t *testing.T) {
	statusCode := http.StatusServiceUnavailable
	bifrost := &Bifrost{logger: NewDefaultLogger(schemas.LogLevelError)}
	fallback := schemas.Fallback{Provider: schemas.Anthropic}
	fallbackErr := &schemas.BifrostError{StatusCode: &statusCode}

	if !bifrost.shouldContinueWithFallbacks(fallback, fallbackErr) {
		t.Fatal("incomplete plugin error should allow the next fallback")
	}
}

func TestShouldContinueWithFallbacksStopsOnNilError(t *testing.T) {
	bifrost := &Bifrost{logger: NewDefaultLogger(schemas.LogLevelError)}
	fallback := schemas.Fallback{Provider: schemas.Anthropic}
	if bifrost.shouldContinueWithFallbacks(fallback, nil) {
		t.Fatal("nil error should stop fallback processing")
	}
}

// TestSelectKeyFromProviderForModelWithPool_SkipKeySelectionGatedOnBaseProvider verifies that the
// Claude Code OAuth key-selection skip applies only when the attempt resolved to Anthropic. A
// governance routing rule can rewrite provider/model after the transport set the flag, and every
// non-Anthropic provider authenticates with its own configured key — so it must still get one.
// OpenAI passthrough is the exception: a ChatGPT token forwarded to the Codex backend is the
// credential, and a stored API key in its place is refused upstream (api_key_not_supported).
func TestSelectKeyFromProviderForModelWithPool_SkipKeySelectionGatedOnBaseProvider(t *testing.T) {
	account := NewMockAccount()
	account.SetKeysForProvider(schemas.Anthropic, []schemas.Key{
		{ID: "anthropic-key", Name: "anthropic-key", Value: schemas.SecretVar{Val: "sk-ant"}, Models: []string{"*"}, Weight: 1.0},
	})
	account.SetKeysForProvider(schemas.OpenAI, []schemas.Key{
		{ID: "openai-key", Name: "openai-key", Value: schemas.SecretVar{Val: "sk-openai"}, Models: []string{"*"}, Weight: 1.0},
	})
	account.SetKeysForProvider(schemas.Fireworks, []schemas.Key{
		{ID: "fireworks-key", Name: "fireworks-key", Value: schemas.SecretVar{Val: "fw-key"}, Models: []string{"*"}, Weight: 1.0, UseAnthropicEndpoints: schemas.Ptr(true)},
	})
	bifrost := &Bifrost{account: account, logger: NewDefaultLogger(schemas.LogLevelError)}

	tests := []struct {
		name        string
		requestType schemas.RequestType
		provider    schemas.ModelProvider
		model       string
		wantKeyID   string // "" means the pool must be empty (key selection skipped)
	}{
		{"anthropic keeps the skip", schemas.ResponsesRequest, schemas.Anthropic, "claude-opus-4-5", ""},
		{"fireworks selects its own key", schemas.ResponsesRequest, schemas.Fireworks, "accounts/fireworks/models/kimi-k2p7-code", "fireworks-key"},
		{"openai passthrough keeps the skip", schemas.PassthroughRequest, schemas.OpenAI, "", ""},
		{"openai passthrough stream keeps the skip", schemas.PassthroughStreamRequest, schemas.OpenAI, "gpt-5.5", ""},
		{"openai inference selects its own key", schemas.ResponsesRequest, schemas.OpenAI, "gpt-5.5", "openai-key"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			ctx.SetValue(schemas.BifrostContextKeySkipKeySelection, true)

			keys, canRotate, err := bifrost.selectKeyFromProviderForModelWithPool(ctx, tt.requestType, tt.provider, tt.model, tt.provider)
			if err != nil {
				t.Fatalf("selectKeyFromProviderForModelWithPool: %v", err)
			}
			if canRotate {
				t.Error("canRotate = true, want false")
			}
			if tt.wantKeyID == "" {
				if len(keys) != 0 {
					t.Fatalf("got %d keys, want an empty pool (key selection skipped)", len(keys))
				}
				return
			}
			if len(keys) != 1 || keys[0].ID != tt.wantKeyID {
				t.Fatalf("got %v, want a single key %q", keys, tt.wantKeyID)
			}
			// The regression: without a key, UseAnthropicEndpoints is unreadable and the request
			// is built with the OpenAI schema, which Fireworks rejects for missing max_tokens.
			if tt.provider == schemas.Fireworks && (keys[0].UseAnthropicEndpoints == nil || !*keys[0].UseAnthropicEndpoints) {
				t.Error("selected key lost UseAnthropicEndpoints")
			}
		})
	}
}

// Test that releaseChannelMessage clears all request-scoped references so an
// idle pooled ChannelMessage cannot pin the parsed request body, the request
// context, or an undelivered response/error.
func TestReleaseChannelMessage_ClearsPooledReferences(t *testing.T) {
	b := &Bifrost{
		channelMessagePool: sync.Pool{New: func() interface{} { return &ChannelMessage{} }},
		responseChannelPool: sync.Pool{New: func() interface{} {
			return make(chan *schemas.BifrostResponse, 1)
		}},
		errorChannelPool: sync.Pool{New: func() interface{} {
			return make(chan schemas.BifrostError, 1)
		}},
		responseStreamPool: sync.Pool{New: func() interface{} {
			return make(chan chan *schemas.BifrostStreamChunk, 1)
		}},
	}

	req := schemas.BifrostRequest{
		RequestType: schemas.ChatCompletionRequest,
		ChatRequest: &schemas.BifrostChatRequest{
			Model: "test-model",
			Input: []schemas.ChatMessage{{}},
		},
	}
	msg := b.getChannelMessage(req)
	msg.Context = schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	// Simulate an undelivered response and error sitting in the channels.
	respCh := msg.Response
	errCh := msg.Err
	respCh <- &schemas.BifrostResponse{}
	errCh <- schemas.BifrostError{}

	b.releaseChannelMessage(msg)

	if msg.ChatRequest != nil || msg.RequestType != "" {
		t.Error("releaseChannelMessage should zero the embedded BifrostRequest")
	}
	if msg.Context != nil {
		t.Error("releaseChannelMessage should clear the Context reference")
	}
	select {
	case <-respCh:
		t.Error("pooled response channel should be drained before Put")
	default:
	}
	select {
	case <-errCh:
		t.Error("pooled error channel should be drained before Put")
	default:
	}
}

// Streaming variant: releaseChannelMessage must also drain and clear
// ResponseStream, which is only allocated for stream request types.
func TestReleaseChannelMessage_ClearsPooledReferences_Streaming(t *testing.T) {
	b := &Bifrost{
		channelMessagePool: sync.Pool{New: func() interface{} { return &ChannelMessage{} }},
		responseChannelPool: sync.Pool{New: func() interface{} {
			return make(chan *schemas.BifrostResponse, 1)
		}},
		errorChannelPool: sync.Pool{New: func() interface{} {
			return make(chan schemas.BifrostError, 1)
		}},
		responseStreamPool: sync.Pool{New: func() interface{} {
			return make(chan chan *schemas.BifrostStreamChunk, 1)
		}},
	}

	req := schemas.BifrostRequest{
		RequestType: schemas.ChatCompletionStreamRequest,
		ChatRequest: &schemas.BifrostChatRequest{
			Model: "test-model",
			Input: []schemas.ChatMessage{{}},
		},
	}
	msg := b.getChannelMessage(req)
	msg.Context = schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	if msg.ResponseStream == nil {
		t.Fatal("getChannelMessage should allocate ResponseStream for stream request types")
	}
	msg.streamForwarding = &sdkStreamForwarding{BifrostContext: msg.Context}
	msg.fallbackPrimary = &schemas.Route{Provider: schemas.Anthropic, Model: "primary-model"}

	// Simulate an undelivered stream handoff sitting in the channel.
	streamCh := msg.ResponseStream
	streamCh <- make(chan *schemas.BifrostStreamChunk)

	b.releaseChannelMessage(msg)

	if msg.ChatRequest != nil || msg.RequestType != "" {
		t.Error("releaseChannelMessage should zero the embedded BifrostRequest")
	}
	if msg.Context != nil {
		t.Error("releaseChannelMessage should clear the Context reference")
	}
	if msg.ResponseStream != nil {
		t.Error("releaseChannelMessage should clear the ResponseStream reference")
	}
	if msg.streamForwarding != nil || msg.fallbackPrimary != nil {
		t.Error("releaseChannelMessage should clear the stream's forwarding state and fallback primary")
	}
	select {
	case <-streamCh:
		t.Error("pooled response stream channel should be drained before Put")
	default:
	}
}

// TestExecuteRequestWithRetries_EmptyStreamReturnsClosedChannel pins the public
// streaming contract for zero-chunk streams: when the provider's channel closes
// before the first chunk, the caller must receive a NON-nil, closed channel with
// a nil error — not (nil, nil). A nil channel with a nil error makes integrators
// that range/receive on the result block forever, since a receive from a nil
// channel never returns.
func TestExecuteRequestWithRetries_EmptyStreamReturnsClosedChannel(t *testing.T) {
	config := createTestConfig(1, 10*time.Millisecond, 100*time.Millisecond)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	logger := NewDefaultLogger(schemas.LogLevelError)
	ctx.SetValue(schemas.BifrostContextKeyTracer, &schemas.NoOpTracer{})

	handler := func(_ schemas.Key) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
		ch := make(chan *schemas.BifrostStreamChunk)
		close(ch) // provider stream ends before emitting any chunk
		return ch, nil
	}

	stream, err := executeRequestWithRetries(
		ctx,
		config,
		handler,
		nil,
		schemas.ChatCompletionStreamRequest,
		schemas.OpenAI,
		"gpt-4",
		nil,
		logger,
	)

	if err != nil {
		t.Fatalf("Expected no error, got %v", err)
	}
	if stream == nil {
		t.Fatal("Expected non-nil closed channel for an empty stream; a nil channel with a nil error hangs consumers on a nil-channel receive")
	}
	select {
	case _, ok := <-stream:
		if ok {
			t.Error("Expected zero chunks from an empty stream")
		}
	case <-time.After(time.Second):
		t.Fatal("Receive on the returned channel blocked; expected a closed channel")
	}
	count := 0
	for range stream {
		count++
	}
	if count != 0 {
		t.Errorf("Expected range over empty stream to yield 0 chunks, got %d", count)
	}
}

// deferredStreamTracer models the tracer's deferred-span store for stream tests: one
// record per trace ID, as the real TraceStore keys it, counting the chunks recorded
// against it, plus each span's end count, status, attributes and populated outcome.
type deferredStreamTracer struct {
	schemas.NoOpTracer
	mu      sync.Mutex
	nextID  int
	records map[string]*deferredStreamRecord
	spans   map[string]*deferredStreamSpan
}

type deferredStreamRecord struct {
	spanID string
	chunks int
}

type deferredStreamSpan struct {
	kind         schemas.SpanKind
	ends         int
	status       schemas.SpanStatus
	attrs        map[string]any
	populated    *schemas.BifrostResponse
	populatedErr *schemas.BifrostError
}

func newDeferredStreamTracer() *deferredStreamTracer {
	return &deferredStreamTracer{records: map[string]*deferredStreamRecord{}, spans: map[string]*deferredStreamSpan{}}
}

func (t *deferredStreamTracer) StartSpanID(_ context.Context, _ string, kind schemas.SpanKind) (string, schemas.SpanHandle) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.nextID++
	id := fmt.Sprintf("span-%d", t.nextID)
	t.spans[id] = &deferredStreamSpan{kind: kind, attrs: map[string]any{}}
	return id, id
}

func (t *deferredStreamTracer) spanFor(handle schemas.SpanHandle) *deferredStreamSpan {
	id, _ := handle.(string)
	return t.spans[id]
}

func (t *deferredStreamTracer) SetAttribute(handle schemas.SpanHandle, key string, value any) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if s := t.spanFor(handle); s != nil {
		s.attrs[key] = value
	}
}

func (t *deferredStreamTracer) PopulateLLMResponseAttributes(_ *schemas.BifrostContext, handle schemas.SpanHandle, resp *schemas.BifrostResponse, err *schemas.BifrostError) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if s := t.spanFor(handle); s != nil {
		if resp != nil {
			s.populated = resp
		}
		if err != nil {
			s.populatedErr = err
		}
	}
}

func (t *deferredStreamTracer) EndSpan(handle schemas.SpanHandle, status schemas.SpanStatus, _ string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if s := t.spanFor(handle); s != nil {
		s.ends++
		s.status = status
	}
}

func (t *deferredStreamTracer) StoreDeferredSpan(traceID string, handle schemas.SpanHandle) {
	t.mu.Lock()
	defer t.mu.Unlock()
	id, _ := handle.(string)
	t.records[traceID] = &deferredStreamRecord{spanID: id}
}

func (t *deferredStreamTracer) GetDeferredSpanHandle(traceID string) schemas.SpanHandle {
	t.mu.Lock()
	defer t.mu.Unlock()
	if r := t.records[traceID]; r != nil {
		return r.spanID
	}
	return nil
}

func (t *deferredStreamTracer) GetDeferredSpanID(traceID string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if r := t.records[traceID]; r != nil {
		return r.spanID
	}
	return ""
}

func (t *deferredStreamTracer) ClearDeferredSpan(traceID string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.records, traceID)
}

func (t *deferredStreamTracer) AddStreamingChunk(traceID string, _ *schemas.BifrostResponse) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if r := t.records[traceID]; r != nil {
		r.chunks++
	}
}

func (t *deferredStreamTracer) GetAccumulatedChunks(traceID string) (*schemas.BifrostResponse, int64, int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if r := t.records[traceID]; r != nil {
		return nil, 0, r.chunks
	}
	return nil, 0, 0
}

// llmSpans returns the LLM-call and retry-attempt spans in start order.
func (t *deferredStreamTracer) llmSpans() []*deferredStreamSpan {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []*deferredStreamSpan
	for i := 1; i <= t.nextID; i++ {
		if s := t.spans[fmt.Sprintf("span-%d", i)]; s != nil && (s.kind == schemas.SpanKindLLMCall || s.kind == schemas.SpanKindRetry) {
			out = append(out, s)
		}
	}
	return out
}

func (t *deferredStreamTracer) recordCount() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.records)
}

func newDeferredStreamContext(tracer *deferredStreamTracer) *schemas.BifrostContext {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyTracer, tracer)
	ctx.SetValue(schemas.BifrostContextKeyTraceID, "trace-1")
	return ctx
}

// responsesStreamChunks returns two text deltas and a response.completed chunk carrying usage.
func responsesStreamChunks() []*schemas.BifrostResponse {
	text := "hi"
	return []*schemas.BifrostResponse{
		{ResponsesStreamResponse: &schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeOutputTextDelta, Delta: &text}},
		{ResponsesStreamResponse: &schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeOutputTextDelta, Delta: &text}},
		{ResponsesStreamResponse: &schemas.BifrostResponsesStreamResponse{
			Type:     schemas.ResponsesStreamResponseTypeCompleted,
			Response: &schemas.BifrostResponsesResponse{Usage: &schemas.ResponsesResponseUsage{InputTokens: 5, OutputTokens: 7, TotalTokens: 12}},
		}},
	}
}

func passthroughPostHookRunner(_ *schemas.BifrostContext, resp *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
	return resp, err
}

// onceFinalizer mirrors the core's sync.Once-wrapped per-attempt finalizer.
func onceFinalizer() func(context.Context) {
	var once sync.Once
	return func(context.Context) { once.Do(func() {}) }
}

// startFakeProviderStream runs chunks through ProcessAndSendResponse and closes the
// stream with the defers a provider goroutine uses. With hold set, nothing reaches the
// returned channel until the final chunk has been processed, as when a plugin pauses
// the stream until its last chunk.
func startFakeProviderStream(ctx *schemas.BifrostContext, chunks []*schemas.BifrostResponse, hold bool) (chan *schemas.BifrostStreamChunk, <-chan struct{}) {
	finalizer := onceFinalizer()
	out := make(chan *schemas.BifrostStreamChunk, len(chunks))
	sendTo := out
	if hold {
		sendTo = make(chan *schemas.BifrostStreamChunk, len(chunks))
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer providerUtils.EnsureStreamFinalizerCalled(ctx, finalizer)
		defer providerUtils.CloseStream(ctx, out)
		for i, chunk := range chunks {
			if i == len(chunks)-1 {
				ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
			}
			providerUtils.ProcessAndSendResponse(ctx, passthroughPostHookRunner, chunk, sendTo, finalizer)
		}
		if hold {
			for range chunks {
				out <- <-sendTo
			}
		}
	}()
	return out, done
}

// drainStream reads a stream to its end and returns how many chunks it carried.
func drainStream(stream chan *schemas.BifrostStreamChunk) int {
	n := 0
	for range stream {
		n++
	}
	return n
}

// A plugin that holds a stream until its final chunk lets the provider goroutine finish
// the stream before the retry loop has seen its first chunk. The LLM span must still be
// completed OK with every chunk counted and the terminal chunk as its outcome.
func TestExecuteRequestWithRetries_StreamSpanCompletesWhenStreamEndsBeforeFirstChunkCheck(t *testing.T) {
	for _, hold := range []bool{true, false} {
		t.Run(fmt.Sprintf("hold=%v", hold), func(t *testing.T) {
			tracer := newDeferredStreamTracer()
			ctx := newDeferredStreamContext(tracer)
			chunks := responsesStreamChunks()
			var done <-chan struct{}
			handler := func(_ schemas.Key) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
				var out chan *schemas.BifrostStreamChunk
				out, done = startFakeProviderStream(ctx, chunks, hold)
				return out, nil
			}

			stream, err := executeRequestWithRetries(ctx, createTestConfig(0, time.Millisecond, time.Millisecond), handler, nil,
				schemas.ResponsesStreamRequest, schemas.Anthropic, "test-model", nil, NewDefaultLogger(schemas.LogLevelError))
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got := drainStream(stream); got != len(chunks) {
				t.Errorf("client received %d chunks, want %d", got, len(chunks))
			}
			<-done

			spans := tracer.llmSpans()
			if len(spans) != 1 {
				t.Fatalf("got %d LLM spans, want 1", len(spans))
			}
			span := spans[0]
			if span.ends == 0 || span.status != schemas.SpanStatusOk {
				t.Errorf("LLM span ended %d times with status %q, want ended with %q", span.ends, span.status, schemas.SpanStatusOk)
			}
			if got := span.attrs[schemas.AttrTotalChunks]; got != len(chunks) {
				t.Errorf("%s = %v, want %d", schemas.AttrTotalChunks, got, len(chunks))
			}
			if span.populated != chunks[len(chunks)-1] {
				t.Error("LLM span was not populated from the stream's terminal chunk")
			}
			if n := tracer.recordCount(); n != 0 {
				t.Errorf("%d deferred span records left behind", n)
			}
		})
	}
}

// The stream span is registered before each attempt's provider starts. A failed
// attempt's goroutine that is still unwinding when the retry starts must not touch the
// retry's span; the retry loop owns the failed attempt's outcome.
func TestExecuteRequestWithRetries_FailedStreamAttemptLeavesRetrySpanAlone(t *testing.T) {
	tracer := newDeferredStreamTracer()
	ctx := newDeferredStreamContext(tracer)
	chunks := responsesStreamChunks()
	logger := NewDefaultLogger(schemas.LogLevelError)
	retryStarted := make(chan struct{})
	firstDone := make(chan struct{})
	var retryDone <-chan struct{}
	attempts := 0

	handler := func(_ schemas.Key) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
		attempts++
		if attempts == 1 {
			finalizer := onceFinalizer()
			out := make(chan *schemas.BifrostStreamChunk, 1)
			go func() {
				defer close(firstDone)
				ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
				providerUtils.ProcessAndSendBifrostError(ctx, passthroughPostHookRunner,
					createBifrostError("rate limit exceeded", schemas.Ptr(429), nil, false), out, logger, finalizer)
				providerUtils.CloseStream(ctx, out)
				// The dead attempt's last defer runs only once the retry is underway.
				<-retryStarted
				providerUtils.EnsureStreamFinalizerCalled(ctx, finalizer)
			}()
			return out, nil
		}
		close(retryStarted)
		<-firstDone
		out, done := startFakeProviderStream(ctx, chunks, true)
		retryDone = done
		return out, nil
	}

	stream, err := executeRequestWithRetries(ctx, createTestConfig(1, time.Millisecond, time.Millisecond), handler, nil,
		schemas.ResponsesStreamRequest, schemas.Anthropic, "test-model", nil, logger)
	if err != nil {
		t.Fatalf("expected the retry to succeed, got %v", err)
	}
	drainStream(stream)
	<-retryDone

	if attempts != 2 {
		t.Fatalf("got %d attempts, want 2", attempts)
	}
	spans := tracer.llmSpans()
	if len(spans) != 2 {
		t.Fatalf("got %d LLM/retry spans, want 2", len(spans))
	}
	if first := spans[0]; first.ends != 1 || first.status != schemas.SpanStatusError || first.populatedErr == nil {
		t.Errorf("failed attempt's span ended %d times with %q (error recorded: %v), want ended once %q with its error", first.ends, first.status, first.populatedErr != nil, schemas.SpanStatusError)
	}
	retry := spans[1]
	if retry.ends == 0 || retry.status != schemas.SpanStatusOk || retry.populatedErr != nil {
		t.Errorf("retry's span ended %d times with %q (error recorded: %v), want ended %q without an error", retry.ends, retry.status, retry.populatedErr != nil, schemas.SpanStatusOk)
	}
	if got := retry.attrs[schemas.AttrTotalChunks]; got != len(chunks) {
		t.Errorf("retry %s = %v, want %d", schemas.AttrTotalChunks, got, len(chunks))
	}
	if n := tracer.recordCount(); n != 0 {
		t.Errorf("%d deferred span records left behind", n)
	}
}

// A stream that closes before producing a chunk is the retry loop's empty stream: its
// span ends OK with no error stamped, as it did before spans were registered up front.
func TestExecuteRequestWithRetries_EmptyStreamSpanEndsOk(t *testing.T) {
	tracer := newDeferredStreamTracer()
	ctx := newDeferredStreamContext(tracer)
	handler := func(_ schemas.Key) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
		out := make(chan *schemas.BifrostStreamChunk)
		providerUtils.CloseStream(ctx, out)
		providerUtils.EnsureStreamFinalizerCalled(ctx, onceFinalizer())
		return out, nil
	}

	stream, err := executeRequestWithRetries(ctx, createTestConfig(0, time.Millisecond, time.Millisecond), handler, nil,
		schemas.ResponsesStreamRequest, schemas.Anthropic, "test-model", nil, NewDefaultLogger(schemas.LogLevelError))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := drainStream(stream); got != 0 {
		t.Errorf("empty stream carried %d chunks", got)
	}
	spans := tracer.llmSpans()
	if len(spans) != 1 {
		t.Fatalf("got %d LLM spans, want 1", len(spans))
	}
	if span := spans[0]; span.status != schemas.SpanStatusOk || span.populatedErr != nil {
		t.Errorf("empty stream's span status %q (error recorded: %v), want %q without an error", span.status, span.populatedErr != nil, schemas.SpanStatusOk)
	}
	if n := tracer.recordCount(); n != 0 {
		t.Errorf("%d deferred span records left behind", n)
	}
}

// TestApplyRawCaptureSignals_RunsAfterPassthroughClear pins the ordering between
// clearAnthropicPassthroughForNonNativeProvider and applyRawCaptureSignals. The derivation reads
// the very override keys the clear drops, so deriving first leaves a converted provider response
// captured and unstripped on a request that no longer passes anything through.
func TestApplyRawCaptureSignals_RunsAfterPassthroughClear(t *testing.T) {
	// Provider config asks for nothing: any capture must come from the passthrough override.
	config := &schemas.ProviderConfig{}

	tests := []struct {
		name            string
		model           string
		wantCaptureResp bool
	}{
		{"non-native model drops the override", "gpt-5-6-luna", false},
		{"claude model keeps the override", "claude-sonnet-4-20250514", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			ctx.SetValue(schemas.BifrostContextKeyIntegrationType, "anthropic")
			ctx.SetValue(schemas.BifrostContextKeyPassthroughOverridesPresent, true)
			ctx.SetValue(schemas.BifrostContextKeySendBackRawResponse, true)

			clearAnthropicPassthroughForNonNativeProvider(ctx, schemas.BedrockMantle, tt.model)
			applyRawCaptureSignals(ctx, config)

			captureResp, _ := ctx.Value(schemas.BifrostContextKeyCaptureRawResponse).(bool)
			if captureResp != tt.wantCaptureResp {
				t.Errorf("CaptureRawResponse = %v, want %v", captureResp, tt.wantCaptureResp)
			}
			// Nothing is stored, so the client-strip flag stays off either way.
			if dropResp, _ := ctx.Value(schemas.BifrostContextKeyDropRawResponseFromClient).(bool); dropResp {
				t.Error("DropRawResponseFromClient = true, want false (store is off)")
			}
		})
	}
}

// TestApplyProviderProxySignal_RewritesPerAttempt pins that each attempt publishes its
// own provider's proxy, so a fallback from a proxied provider (Vertex behind a corporate
// proxy) to a directly reachable one (Bedrock over a VPC endpoint) does not send the
// fallback's URL fetches through the first provider's proxy.
func TestApplyProviderProxySignal_RewritesPerAttempt(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	vertexProxy := &schemas.ProxyConfig{Type: schemas.HTTPProxy, URL: schemas.NewSecretVar("http://10.0.0.9:3128")}

	applyProviderProxySignal(ctx, &schemas.ProviderConfig{ProxyConfig: vertexProxy})
	if got, _ := ctx.Value(schemas.BifrostContextKeyProviderProxyConfig).(*schemas.ProxyConfig); got != vertexProxy {
		t.Fatalf("primary attempt: proxy = %v, want the Vertex proxy", got)
	}

	applyProviderProxySignal(ctx, &schemas.ProviderConfig{})
	if got, _ := ctx.Value(schemas.BifrostContextKeyProviderProxyConfig).(*schemas.ProxyConfig); got != nil {
		t.Fatalf("fallback attempt: proxy = %v, want nil (the fallback has no proxy)", got)
	}

	ctx.BlockRestrictedWrites()
	ctx.SetValue(schemas.BifrostContextKeyProviderProxyConfig, vertexProxy)
	ctx.UnblockRestrictedWrites()
	if got, _ := ctx.Value(schemas.BifrostContextKeyProviderProxyConfig).(*schemas.ProxyConfig); got != nil {
		t.Fatal("a plugin write must not be able to redirect provider fetches through another proxy")
	}
}

// https://github.com/maximhq/bifrost/issues/6966: prepareFallbackRequest enumerates sub-request
// types by hand, and the shallow copy shares any pointer it does not re-target with the
// original request. A type it forgets therefore keeps the primary provider and model, so the
// "fallback" attempt is routed back to the primary while RoutingInfo reports it as a fallback.
// Deriving the cases from the schema (every sub-request that declares Fallbacks) pins every
// fallback-capable type today and fails loudly for any type added later without an arm.
func TestPrepareFallbackRequestRetargetsEveryFallbackCapableType(t *testing.T) {
	account := NewMockAccount()
	account.AddProvider(schemas.OpenAI, 1, 1)
	account.AddProvider(schemas.Azure, 1, 1)
	bifrost := &Bifrost{account: account, logger: NewDefaultLogger(schemas.LogLevelError)}
	fallback := schemas.Fallback{Provider: schemas.Azure, Model: "fallback-model"}

	reqType := reflect.TypeOf(schemas.BifrostRequest{})
	cases := 0
	for i := 0; i < reqType.NumField(); i++ {
		field := reqType.Field(i)
		if field.Type.Kind() != reflect.Ptr || field.Type.Elem().Kind() != reflect.Struct {
			continue
		}
		if _, ok := field.Type.Elem().FieldByName("Fallbacks"); !ok {
			continue
		}
		cases++
		t.Run(field.Name, func(t *testing.T) {
			sub := reflect.New(field.Type.Elem())
			sub.Elem().FieldByName("Provider").SetString(string(schemas.OpenAI))
			sub.Elem().FieldByName("Model").SetString("primary-model")
			req := &schemas.BifrostRequest{}
			reflect.ValueOf(req).Elem().Field(i).Set(sub)

			got := bifrost.prepareFallbackRequest(req, fallback)
			if got == nil {
				t.Fatal("prepareFallbackRequest returned nil for a configured fallback provider")
			}
			provider, model, _ := got.GetRequestFields()
			if provider != fallback.Provider || model != fallback.Model {
				t.Errorf("fallback request targets %s/%s, want %s/%s (the attempt would be routed back to the primary)", provider, model, fallback.Provider, fallback.Model)
			}
			origProvider, origModel, _ := req.GetRequestFields()
			if origProvider != schemas.OpenAI || origModel != "primary-model" {
				t.Errorf("original request was mutated to %s/%s", origProvider, origModel)
			}
		})
	}
	if cases == 0 {
		t.Fatal("no fallback-capable sub-request types found on BifrostRequest; the reflection walk is broken")
	}
}

// TestShutdown_RetentionNoGoroutineLeak is the core-side retention assertion.
//
// Bifrost runs a worker pool per provider, and a production profile showed 5120 of those
// goroutines on a single pod. Each holds channel references and, while serving, the
// request-scoped state that flows through them. A Shutdown that returns while workers are
// still parked leaks the whole pool plus everything it can still reach, and nothing in the
// suite asserted otherwise: the existing tests all `defer client.Shutdown()` and never
// check it did anything.
//
// This is the same class as the client-disconnect watcher leak that pinned roughly 2.0 GB
// of a 2.66 GB heap while GC ran perfectly, because every byte of it was reachable.
func TestShutdown_RetentionNoGoroutineLeak(t *testing.T) {
	memtest.AssertNoGoroutineLeak(t, func() {
		account := NewMockAccount()
		account.AddProviderWithBaseURL(schemas.ModelProvider("custom-openai-shutdown"), 1, 1, "http://127.0.0.1:1")
		account.SetKeysForProvider(schemas.ModelProvider("custom-openai-shutdown"), []schemas.Key{
			{
				ID:     "test-key-shutdown",
				Value:  *schemas.NewSecretVar("sk-test-shutdown"),
				Models: schemas.WhiteList{"*"},
				Weight: 100,
			},
		})
		account.SetCustomProviderConfig(schemas.ModelProvider("custom-openai-shutdown"), &schemas.CustomProviderConfig{
			BaseProviderType: schemas.OpenAI,
		})

		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		client, err := Init(ctx, schemas.BifrostConfig{
			Account: account,
			Logger:  NewDefaultLogger(schemas.LogLevelError),
		})
		if err != nil {
			t.Fatalf("Error initializing Bifrost: %v", err)
		}
		client.Shutdown()
	})
}

// TestShutdown_RetentionClientReleased complements TestShutdown_RetentionNoGoroutineLeak.
//
// A goroutine count returning to baseline proves nothing is still running; it does not
// prove nothing still holds a reference. A package-level registry, a pool entry or a
// closure captured somewhere can keep the whole client (and its provider queues) alive
// with zero goroutines running. That is precisely the shape that made a production heap
// unreclaimable: not busy, just reachable.
//
// The weak pointer asserts unreachability directly rather than inferring it from a number.
func TestShutdown_RetentionClientReleased(t *testing.T) {
	memtest.AssertReleased(t, "the Bifrost client after Shutdown", func() *Bifrost {
		account := NewMockAccount()
		account.AddProviderWithBaseURL(schemas.ModelProvider("custom-openai-release"), 1, 1, "http://127.0.0.1:1")
		account.SetKeysForProvider(schemas.ModelProvider("custom-openai-release"), []schemas.Key{
			{
				ID:     "test-key-release",
				Value:  *schemas.NewSecretVar("sk-test-release"),
				Models: schemas.WhiteList{"*"},
				Weight: 100,
			},
		})
		account.SetCustomProviderConfig(schemas.ModelProvider("custom-openai-release"), &schemas.CustomProviderConfig{
			BaseProviderType: schemas.OpenAI,
		})

		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		client, err := Init(ctx, schemas.BifrostConfig{
			Account: account,
			Logger:  NewDefaultLogger(schemas.LogLevelError),
		})
		if err != nil {
			t.Fatalf("Error initializing Bifrost: %v", err)
		}
		client.Shutdown()
		return client
	})
}

// patternOf reads properties.p.pattern from a tool schema without a JSON round trip.
func patternOf(t *testing.T, params *schemas.ToolFunctionParameters) string {
	t.Helper()
	v, ok := params.Properties.Get("p")
	if !ok {
		t.Fatal("property p missing")
	}
	pm, ok := v.(*schemas.OrderedMap)
	if !ok {
		t.Fatalf("property p is %T, want *OrderedMap", v)
	}
	pat, _ := pm.Get("pattern")
	s, _ := pat.(string)
	return s
}

func lookaroundToolParams() *schemas.ToolFunctionParameters {
	prop := schemas.NewOrderedMap()
	prop.Set("type", "string")
	prop.Set("pattern", `^(?!\.\.?$)[^\0]{1,200}$`)
	props := schemas.NewOrderedMap()
	props.Set("p", prop)
	return &schemas.ToolFunctionParameters{Type: "object", Properties: props}
}

// Without a datasheet row, only Moonshot and DeepSeek models get their tool-schema
// patterns rewritten. Every other model must reach the wire byte-identical, and the
// no-op path must hand back the caller's request itself so nothing is copied.
func TestToolSchemaPatternRewriteAppliesOnlyToMoonshotAndDeepSeek(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	cases := []struct {
		model     string
		rewritten bool
	}{
		{"gpt-4o-mini", false},
		{"claude-haiku-4-5", false},
		{"global.anthropic.claude-sonnet-5", false},
		{"gemini-3.6-flash", false},
		{"mistral-large-latest", false},
		{"kimina-prover", false}, // contains "kimi" but is not a Moonshot model
		{"global.moonshotai.kimi-k3", true},
		{"kimi-k3", true},
		{"moonshotai/kimi-k2-instruct", true},
		{"deepseek-chat", true},
		{"deepseek-v4.1-flash", true},
		{"us.deepseek.r1-v1:0", true},
	}
	for _, tc := range cases {
		t.Run(tc.model, func(t *testing.T) {
			req := &schemas.BifrostResponsesRequest{
				Model: tc.model,
				Params: &schemas.ResponsesParameters{Tools: []schemas.ResponsesTool{{
					Type:                  schemas.ResponsesToolTypeFunction,
					Name:                  schemas.Ptr("probe"),
					ResponsesToolFunction: &schemas.ResponsesToolFunction{Parameters: lookaroundToolParams()},
				}}},
			}
			out := normalizeResponsesToolSchemas(ctx, schemas.Bedrock, req)
			got := patternOf(t, out.Params.Tools[0].ResponsesToolFunction.Parameters)
			if !tc.rewritten {
				if out != req {
					t.Fatal("a model outside the relaxed set must get its own request back, not a copy")
				}
				if !strings.Contains(got, `\0`) || !strings.Contains(got, `(?!`) {
					t.Fatalf("pattern was rewritten for a model outside the relaxed set: %q", got)
				}
				return
			}
			if strings.Contains(got, `\0`) || strings.Contains(got, `(?!`) || !strings.Contains(got, `\x00`) {
				t.Fatalf("pattern not fully rewritten for a relaxed-set model: %q", got)
			}
			if orig := patternOf(t, req.Params.Tools[0].ResponsesToolFunction.Parameters); !strings.Contains(orig, `\0`) {
				t.Fatalf("caller's request was mutated in place: %q", orig)
			}
		})
	}
}

// kimiRejectedToolParams mirrors the Claude Code tools moonshotai.kimi-k3 on Bedrock
// rejected (Gmail's nested `format: byte`, Artifact's `\0` and lookahead), next to
// formats it accepts.
func kimiRejectedToolParams(t *testing.T) *schemas.ToolFunctionParameters {
	t.Helper()
	raw := `{"type":"object","properties":{` +
		`"attachments":{"type":"array","items":{"$ref":"#/$defs/Attachment"}},` +
		`"send_at":{"type":"string","format":"date-time"},` +
		`"size":{"type":"integer","format":"int64"},` +
		`"path":{"type":"string","pattern":"^(?!\\.\\.?$)[^\\0]{1,200}$"}},` +
		`"$defs":{"Attachment":{"type":"object","properties":{"content":{"type":"string","format":"byte"}},"required":["content"]}}}`
	var params schemas.ToolFunctionParameters
	if err := json.Unmarshal([]byte(raw), &params); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	return &params
}

// assertKimiToolParamsNormalized checks the rejected constructs are gone, the accepted
// ones survive, and the caller's schema was not written through.
func assertKimiToolParamsNormalized(t *testing.T, caller, sent *schemas.ToolFunctionParameters) {
	t.Helper()
	out, err := json.Marshal(sent)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	rendered := string(out)
	for _, gone := range []string{`"byte"`, `(?!`, `\\0`} {
		if strings.Contains(rendered, gone) {
			t.Fatalf("%s reached the provider: %s", gone, rendered)
		}
	}
	for _, kept := range []string{`"date-time"`, `"int64"`, `[^\\x00]{1,200}`} {
		if !strings.Contains(rendered, kept) {
			t.Fatalf("%s was lost before the provider: %s", kept, rendered)
		}
	}
	if before, _ := json.Marshal(caller); !strings.Contains(string(before), `"byte"`) {
		t.Fatalf("caller's schema was mutated in place: %s", before)
	}
}

// kimi-k3 on Bedrock answers a nested non-standard `format` with HTTP 200 and an empty
// stream, so the Responses path drops it alongside the regex rewrites.
func TestPrepareResponsesRequest_NormalizesToolSchemasForKimi(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	params := kimiRejectedToolParams(t)
	req := &schemas.BifrostResponsesRequest{
		Provider: schemas.Bedrock,
		Model:    "us.moonshotai.kimi-k3",
		Params: &schemas.ResponsesParameters{Tools: []schemas.ResponsesTool{{
			Type:                  schemas.ResponsesToolTypeFunction,
			Name:                  new("send_message"),
			ResponsesToolFunction: &schemas.ResponsesToolFunction{Parameters: params},
		}}},
	}
	prepared, bifrostErr := prepareResponsesRequest(ctx, &schemas.ProviderConfig{}, stubProvider{key: schemas.Bedrock}, schemas.Key{}, req)
	if bifrostErr != nil {
		t.Fatalf("prepare failed: %v", bifrostErr.Error)
	}
	assertKimiToolParamsNormalized(t, params, prepared.Params.Tools[0].ResponsesToolFunction.Parameters)
}

// Codex also declares tools inside namespaces and additional_tools input items. Converse
// has no namespace container, so both are hoisted to the top level; a wire that has one
// keeps the namespace. Either way the schemas kimi-k3 receives are normalized.
func TestPrepareResponsesRequest_NormalizesEmbeddedToolSchemasForKimi(t *testing.T) {
	sendMessage := func(params *schemas.ToolFunctionParameters) schemas.ResponsesTool {
		return schemas.ResponsesTool{
			Type:                  schemas.ResponsesToolTypeFunction,
			Name:                  new("send_message"),
			ResponsesToolFunction: &schemas.ResponsesToolFunction{Parameters: params},
		}
	}
	namespaced := func(t *testing.T, params *schemas.ToolFunctionParameters) *schemas.BifrostResponsesRequest {
		return &schemas.BifrostResponsesRequest{Params: &schemas.ResponsesParameters{Tools: []schemas.ResponsesTool{{
			Type:                   schemas.ResponsesToolTypeNamespace,
			Name:                   new("gmail"),
			ResponsesToolNamespace: &schemas.ResponsesToolNamespace{Tools: []schemas.ResponsesTool{sendMessage(params)}},
		}}}}
	}
	cases := []struct {
		name     string
		provider schemas.ModelProvider
		model    string
		wantType schemas.ResponsesToolType
		build    func(t *testing.T, params *schemas.ToolFunctionParameters) *schemas.BifrostResponsesRequest
	}{
		{"additional_tools item hoisted for Converse", schemas.Bedrock, "us.moonshotai.kimi-k3", schemas.ResponsesToolTypeFunction,
			func(t *testing.T, params *schemas.ToolFunctionParameters) *schemas.BifrostResponsesRequest {
				declared, err := json.Marshal([]schemas.ResponsesTool{sendMessage(params)})
				if err != nil {
					t.Fatalf("marshal: %v", err)
				}
				return &schemas.BifrostResponsesRequest{Input: []schemas.ResponsesMessage{{
					Type:            new(schemas.ResponsesMessageTypeAdditionalTools),
					AdditionalTools: declared,
				}}}
			}},
		{"namespace flattened for Converse", schemas.Bedrock, "us.moonshotai.kimi-k3", schemas.ResponsesToolTypeFunction, namespaced},
		{"namespace kept by an OpenAI-compatible wire", schemas.OpenAI, "kimi-k3", schemas.ResponsesToolTypeNamespace, namespaced},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			params := kimiRejectedToolParams(t)
			req := tc.build(t, params)
			req.Provider, req.Model = tc.provider, tc.model
			prepared, bifrostErr := prepareResponsesRequest(ctx, &schemas.ProviderConfig{}, stubProvider{key: tc.provider}, schemas.Key{}, req)
			if bifrostErr != nil {
				t.Fatalf("prepare failed: %v", bifrostErr.Error)
			}
			if len(prepared.Params.Tools) != 1 || prepared.Params.Tools[0].Type != tc.wantType {
				t.Fatalf("want one %s tool on the wire, got %+v", tc.wantType, prepared.Params.Tools)
			}
			sent := prepared.Params.Tools[0]
			if sent.ResponsesToolNamespace != nil {
				sent = sent.ResponsesToolNamespace.Tools[0]
			}
			assertKimiToolParamsNormalized(t, params, sent.ResponsesToolFunction.Parameters)
		})
	}
}

// A Codex thread whose tool definitions changed mid-session carries a second
// additional_tools item re-declaring functions.exec. Every wire that hoists those items
// must send exec once, with the later definition, instead of rejecting the request
// with "tool name \"exec\" is not unique after flattening namespace tools".
func TestPrepareResponsesRequest_AdditionalToolsRedeclaration(t *testing.T) {
	first := `[{"type":"namespace","name":"functions","tools":[{"type":"function","name":"exec","description":"v1","parameters":{"type":"object"}},{"type":"function","name":"wait","parameters":{"type":"object"}}]}]`
	second := `[{"type":"namespace","name":"functions","tools":[{"type":"function","name":"exec","description":"v2","parameters":{"type":"object"}}]}]`
	for _, tc := range []struct {
		name     string
		provider schemas.ModelProvider
		model    string
	}{
		{"bedrock converse", schemas.Bedrock, "us.anthropic.claude-sonnet-4-5-20250929-v1:0"},
		{"anthropic", schemas.Anthropic, "claude-sonnet-4-5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			req := &schemas.BifrostResponsesRequest{Provider: tc.provider, Model: tc.model, Input: []schemas.ResponsesMessage{
				{Type: new(schemas.ResponsesMessageTypeAdditionalTools), AdditionalTools: []byte(first)},
				{Type: new(schemas.ResponsesMessageTypeAdditionalTools), AdditionalTools: []byte(second)},
			}}
			prepared, bifrostErr := prepareResponsesRequest(ctx, &schemas.ProviderConfig{}, stubProvider{key: tc.provider}, schemas.Key{}, req)
			if bifrostErr != nil {
				t.Fatalf("prepare failed: %v", bifrostErr.Error.Message)
			}
			var names []string
			for _, tool := range prepared.Params.Tools {
				names = append(names, *tool.Name)
			}
			if len(names) != 2 || names[0] != "exec" || names[1] != "wait" {
				t.Fatalf("want [exec wait] on the wire, got %v", names)
			}
			if got := *prepared.Params.Tools[0].Description; got != "v2" {
				t.Fatalf("want the later exec definition, got description %q", got)
			}
			if len(prepared.Input) != 0 {
				t.Fatalf("additional_tools items must be consumed, got %d input items", len(prepared.Input))
			}
		})
	}
}

// The Chat Completions path reaches kimi-k3 too and must normalize the same way.
func TestHandleProviderRequest_ChatNormalizesToolSchemasForKimi(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	params := kimiRejectedToolParams(t)
	provider := &chatCapturingProvider{stubProvider: stubProvider{key: schemas.Bedrock}}
	msg := &ChannelMessage{
		Context: ctx,
		BifrostRequest: schemas.BifrostRequest{
			RequestType: schemas.ChatCompletionRequest,
			ChatRequest: &schemas.BifrostChatRequest{
				Provider: schemas.Bedrock,
				Model:    "us.moonshotai.kimi-k3",
				Params: &schemas.ChatParameters{Tools: []schemas.ChatTool{{
					Type:     schemas.ChatToolTypeFunction,
					Function: &schemas.ChatToolFunction{Name: "send_message", Parameters: params},
				}}},
			},
		},
	}
	if _, bifrostErr := (&Bifrost{}).handleProviderRequest(provider, &schemas.ProviderConfig{}, msg, schemas.Key{}, nil); bifrostErr != nil {
		t.Fatalf("dispatch failed: %v", bifrostErr.Error)
	}
	if provider.got == nil {
		t.Fatal("the provider never received the request")
	}
	assertKimiToolParamsNormalized(t, params, provider.got.Params.Tools[0].Function.Parameters)
}

// A datasheet row decides in either direction: it restricts a model the fallback leaves
// alone, and lifts a restriction the fallback would apply. A model with neither row nor
// fallback gets the zero policy, which skips the walk.
func TestToolSchemaPolicy_DatasheetRowWins(t *testing.T) {
	schemas.SetCapabilityResolver(func(_ schemas.ModelProvider, model string) *schemas.ModelCapabilities {
		switch model {
		case "xai.grok-4.7":
			return &schemas.ModelCapabilities{SupportsRegexLookaround: new(false), SupportedSchemaFormats: []string{"date-time"}}
		case "us.moonshotai.kimi-k3":
			return &schemas.ModelCapabilities{SupportsRegexLookaround: new(true), SupportsRegexNULEscape: new(true), SupportedSchemaFormats: []string{"byte"}}
		}
		return nil
	})
	t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })

	grok := toolSchemaPolicy(schemas.ResolveModelCaps(schemas.Bedrock, "xai.grok-4.7"))
	if !grok.StripLookaround || grok.NormalizeNULEscape || !slices.Equal(grok.StringFormats, []string{"date-time"}) {
		t.Fatalf("grok row not applied: %+v", grok)
	}
	kimi := toolSchemaPolicy(schemas.ResolveModelCaps(schemas.Bedrock, "us.moonshotai.kimi-k3"))
	if kimi.StripLookaround || kimi.NormalizeNULEscape || !slices.Equal(kimi.StringFormats, []string{"byte"}) {
		t.Fatalf("kimi row did not override the fallback: %+v", kimi)
	}
	if claude := toolSchemaPolicy(schemas.ResolveModelCaps(schemas.Bedrock, "global.anthropic.claude-sonnet-5")); !claude.IsZero() {
		t.Fatalf("a model with no row and no fallback must get the zero policy: %+v", claude)
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	req := &schemas.BifrostChatRequest{
		Provider: schemas.Bedrock,
		Model:    "global.anthropic.claude-sonnet-5",
		Params: &schemas.ChatParameters{Tools: []schemas.ChatTool{{
			Type:     schemas.ChatToolTypeFunction,
			Function: &schemas.ChatToolFunction{Name: "send_message", Parameters: kimiRejectedToolParams(t)},
		}}},
	}
	if out := prepareChatRequest(ctx, nil, schemas.Bedrock, req); out != req {
		t.Fatal("a chat request for an unrestricted model must be returned as-is")
	}
}

// zai.glm-5.3 on Bedrock answers Claude Code's ArtifactData tool with "The task request
// was rejected by the target" over the `(?:...)` pattern on its top-level collection, so
// its row drops tool-schema patterns on both dispatch paths. There is no name fallback:
// GLM-5 and 4.7 accept patterns and keep their exact tool bytes.
func TestToolSchemaPolicy_DropsPatternsOnlyWhenTheRowSaysSo(t *testing.T) {
	schemas.SetCapabilityResolver(func(_ schemas.ModelProvider, model string) *schemas.ModelCapabilities {
		if model == "us.zai.glm-5.3" {
			return &schemas.ModelCapabilities{SupportsSchemaPattern: new(false)}
		}
		return nil
	})
	t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })

	if glm := toolSchemaPolicy(schemas.ResolveModelCaps(schemas.Bedrock, "us.zai.glm-5.3")); !glm.DropPattern {
		t.Fatalf("the glm-5.3 row did not turn pattern dropping on: %+v", glm)
	}
	for _, model := range []string{"us.zai.glm-5", "us.zai.glm-4.7", "us.moonshotai.kimi-k3"} {
		if p := toolSchemaPolicy(schemas.ResolveModelCaps(schemas.Bedrock, model)); p.DropPattern {
			t.Fatalf("%s must keep its patterns without a row: %+v", model, p)
		}
	}

	raw := `{"type":"object","properties":{` +
		`"collection":{"type":"string","pattern":"^[A-Za-z0-9_\\-.~:@+]{1,200}(?:\\/[A-Za-z0-9_\\-.~:@+]{1,200}){0,14}$"},` +
		`"doc_id":{"type":"string","pattern":"^[A-Za-z0-9_\\-.~:@+]{1,200}$"}}}`
	var params schemas.ToolFunctionParameters
	if err := json.Unmarshal([]byte(raw), &params); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	assertDropped := func(t *testing.T, sent *schemas.ToolFunctionParameters) {
		t.Helper()
		out, err := json.Marshal(sent)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if strings.Contains(string(out), "pattern") || !strings.Contains(string(out), `"collection"`) {
			t.Fatalf("patterns reached the provider or the property was lost: %s", out)
		}
		if before, _ := json.Marshal(&params); !strings.Contains(string(before), `(?:`) {
			t.Fatalf("caller's schema was mutated in place: %s", before)
		}
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	t.Run("responses", func(t *testing.T) {
		req := &schemas.BifrostResponsesRequest{
			Provider: schemas.Bedrock,
			Model:    "us.zai.glm-5.3",
			Params: &schemas.ResponsesParameters{Tools: []schemas.ResponsesTool{{
				Type:                  schemas.ResponsesToolTypeFunction,
				Name:                  new("ArtifactData"),
				ResponsesToolFunction: &schemas.ResponsesToolFunction{Parameters: &params},
			}}},
		}
		prepared, bifrostErr := prepareResponsesRequest(ctx, &schemas.ProviderConfig{}, stubProvider{key: schemas.Bedrock}, schemas.Key{}, req)
		if bifrostErr != nil {
			t.Fatalf("prepare failed: %v", bifrostErr.Error)
		}
		assertDropped(t, prepared.Params.Tools[0].ResponsesToolFunction.Parameters)
	})
	t.Run("chat", func(t *testing.T) {
		req := &schemas.BifrostChatRequest{
			Provider: schemas.Bedrock,
			Model:    "us.zai.glm-5.3",
			Params: &schemas.ChatParameters{Tools: []schemas.ChatTool{{
				Type:     schemas.ChatToolTypeFunction,
				Function: &schemas.ChatToolFunction{Name: "ArtifactData", Parameters: &params},
			}}},
		}
		assertDropped(t, prepareChatRequest(ctx, nil, schemas.Bedrock, req).Params.Tools[0].Function.Parameters)
	})

	unrestricted := &schemas.BifrostChatRequest{
		Provider: schemas.Bedrock,
		Model:    "us.zai.glm-5",
		Params: &schemas.ChatParameters{Tools: []schemas.ChatTool{{
			Type:     schemas.ChatToolTypeFunction,
			Function: &schemas.ChatToolFunction{Name: "ArtifactData", Parameters: &params},
		}}},
	}
	if out := prepareChatRequest(ctx, nil, schemas.Bedrock, unrestricted); out != unrestricted {
		t.Fatal("a model without the row must be returned as-is")
	}
}

// A model with no row (the common case) builds the zero policy; the drop-pattern lookup adds nothing to it.
func BenchmarkToolSchemaPolicy_NoRow(b *testing.B) {
	caps := schemas.ResolveModelCaps(schemas.Bedrock, "us.zai.glm-5")
	b.ReportAllocs()
	for b.Loop() {
		if !toolSchemaPolicy(caps).IsZero() {
			b.Fatal("a model with no row must get the zero policy")
		}
	}
}

// chatCapturingProvider records the Chat request dispatch hands the provider.
type chatCapturingProvider struct {
	stubProvider
	got *schemas.BifrostChatRequest
}

func (p *chatCapturingProvider) ChatCompletion(_ *schemas.BifrostContext, _ schemas.Key, req *schemas.BifrostChatRequest) (*schemas.BifrostChatResponse, *schemas.BifrostError) {
	p.got = req
	return &schemas.BifrostChatResponse{}, nil
}

// TestSetFallbackPinnedAPIKeyID_SurvivesBlockedWrites covers the streaming race, where a prior attempt's async post-hooks hold blockRestrictedWrites.
func TestSetFallbackPinnedAPIKeyID_SurvivesBlockedWrites(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.BlockRestrictedWrites()
	defer ctx.UnblockRestrictedWrites()

	ctx.SetValue(schemas.BifrostContextKeyAPIKeyID, "dropped")
	if pin, _ := ctx.Value(schemas.BifrostContextKeyAPIKeyID).(string); pin != "" {
		t.Fatalf("SetValue on a reserved key should have been dropped, got %q", pin)
	}

	ctx.SetFallbackPinnedAPIKeyID("fallback-key")
	if pin, _ := ctx.Value(schemas.BifrostContextKeyAPIKeyID).(string); pin != "fallback-key" {
		t.Fatalf("fallback pin did not land: got %q", pin)
	}
}

// TestClearCtxForFallback_ClearsPreviousFallbackPin keeps one fallback's pinned key from leaking into the next attempt.
func TestClearCtxForFallback_ClearsPreviousFallbackPin(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetFallbackPinnedAPIKeyID("fallback-1-key")

	clearCtxForFallback(ctx)

	if pin, ok := ctx.Value(schemas.BifrostContextKeyAPIKeyID).(string); ok && pin != "" {
		t.Fatalf("fallback pin survived clearCtxForFallback: %q", pin)
	}
}

// TestStreamFallbackUsesPinnedKey proves the pin, not the weighted selector, picks which credential goes upstream (the unpinned key carries all the weight).
func TestStreamFallbackUsesPinnedKey(t *testing.T) {
	primary := httptest.NewServer(sseHandler(`{"error":{"message":"rate limited","type":"rate_limit_error"}}`))
	defer primary.Close()

	var gotAPIKey atomic.Value
	fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAPIKey.Store(r.Header.Get("x-api-key"))
		anthropicMessagesHandler()(w, r)
	}))
	defer fallback.Close()

	account := NewMockAccount()
	account.AddProviderWithBaseURL(schemas.OpenAI, 1, 1, primary.URL)
	account.AddProviderWithBaseURL(schemas.Anthropic, 1, 1, fallback.URL)
	account.configs[schemas.OpenAI].NetworkConfig.MaxRetries = 0
	account.configs[schemas.Anthropic].NetworkConfig.MaxRetries = 0
	account.SetKeysForProvider(schemas.OpenAI, []schemas.Key{
		{ID: "primary-key", Value: *schemas.NewSecretVar("sk-primary"), Models: schemas.WhiteList{"*"}, Weight: 100},
	})
	account.SetKeysForProvider(schemas.Anthropic, []schemas.Key{
		{ID: "unpinned-key", Value: *schemas.NewSecretVar("sk-unpinned"), Models: schemas.WhiteList{"*"}, Weight: 100},
		{ID: "pinned-key", Value: *schemas.NewSecretVar("sk-pinned"), Models: schemas.WhiteList{"*"}, Weight: 0},
	})
	client := newStreamTestClient(t, account)

	ctx := schemas.NewBifrostContext(context.Background(), time.Now().Add(30*time.Second))
	stream, bifrostErr := client.ChatCompletionStreamRequest(ctx, &schemas.BifrostChatRequest{
		Provider: schemas.OpenAI,
		Model:    "gpt-4o-mini",
		Input: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}},
		},
		Fallbacks: []schemas.Fallback{{
			Provider: schemas.Anthropic,
			Model:    "claude-3-5-haiku-20241022",
			KeyID:    "pinned-key",
		}},
	})
	if bifrostErr != nil {
		t.Fatalf("pinned fallback stream failed: %s", bifrostErr.Error.Message)
	}
	if _, errs := drainChatStream(stream); len(errs) > 0 {
		t.Fatalf("pinned fallback stream emitted error chunks: %v", errs)
	}

	if got, _ := gotAPIKey.Load().(string); got != "sk-pinned" {
		t.Fatalf("fallback used api key %q, want %q", got, "sk-pinned")
	}
}

// TestFallbackWithUnknownPinnedKeyIsSkipped covers a pin that names no key in the provider's pool: the attempt is skipped, not load-balanced.
func TestFallbackWithUnknownPinnedKeyIsSkipped(t *testing.T) {
	primary := httptest.NewServer(sseHandler(`{"error":{"message":"rate limited","type":"rate_limit_error"}}`))
	defer primary.Close()

	var hits atomic.Int32
	fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		anthropicMessagesHandler()(w, r)
	}))
	defer fallback.Close()

	account := NewMockAccount()
	account.AddProviderWithBaseURL(schemas.OpenAI, 1, 1, primary.URL)
	account.AddProviderWithBaseURL(schemas.Anthropic, 1, 1, fallback.URL)
	account.configs[schemas.OpenAI].NetworkConfig.MaxRetries = 0
	account.configs[schemas.Anthropic].NetworkConfig.MaxRetries = 0
	account.SetKeysForProvider(schemas.OpenAI, []schemas.Key{
		{ID: "primary-key", Value: *schemas.NewSecretVar("sk-primary"), Models: schemas.WhiteList{"*"}, Weight: 100},
	})
	account.SetKeysForProvider(schemas.Anthropic, []schemas.Key{
		{ID: "anthropic-key", Value: *schemas.NewSecretVar("sk-anthropic"), Models: schemas.WhiteList{"*"}, Weight: 100},
	})
	client := newStreamTestClient(t, account)

	ctx := schemas.NewBifrostContext(context.Background(), time.Now().Add(30*time.Second))
	stream, bifrostErr := client.ChatCompletionStreamRequest(ctx, &schemas.BifrostChatRequest{
		Provider: schemas.OpenAI,
		Model:    "gpt-4o-mini",
		Input: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}},
		},
		Fallbacks: []schemas.Fallback{
			{Provider: schemas.Anthropic, Model: "claude-3-5-haiku-20241022", KeyID: "not-in-this-pool"},
			{Provider: schemas.Anthropic, Model: "claude-3-5-haiku-20241022"},
		},
	})
	if bifrostErr != nil {
		t.Fatalf("chain did not recover after the mis-pinned fallback: %s", bifrostErr.Error.Message)
	}
	if _, errs := drainChatStream(stream); len(errs) > 0 {
		t.Fatalf("stream emitted error chunks: %v", errs)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("fallback server hits = %d, want 1 (the mis-pinned attempt must not reach upstream)", got)
	}
}

// TestFallbackUsesPinnedKey is the non-streaming twin of TestStreamFallbackUsesPinnedKey; the two orchestrator loops are independent copies.
func TestFallbackUsesPinnedKey(t *testing.T) {
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(w, `{"error":{"message":"rate limited","type":"rate_limit_error"}}`)
	}))
	defer primary.Close()

	var gotAPIKey atomic.Value
	fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAPIKey.Store(r.Header.Get("x-api-key"))
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"msg_1","type":"message","role":"assistant","model":"claude-3-5-haiku-20241022",`+
			`"content":[{"type":"text","text":"hello"}],"stop_reason":"end_turn",`+
			`"usage":{"input_tokens":10,"output_tokens":2}}`)
	}))
	defer fallback.Close()

	account := NewMockAccount()
	account.AddProviderWithBaseURL(schemas.OpenAI, 1, 1, primary.URL)
	account.AddProviderWithBaseURL(schemas.Anthropic, 1, 1, fallback.URL)
	account.configs[schemas.OpenAI].NetworkConfig.MaxRetries = 0
	account.configs[schemas.Anthropic].NetworkConfig.MaxRetries = 0
	account.SetKeysForProvider(schemas.OpenAI, []schemas.Key{
		{ID: "primary-key", Value: *schemas.NewSecretVar("sk-primary"), Models: schemas.WhiteList{"*"}, Weight: 100},
	})
	account.SetKeysForProvider(schemas.Anthropic, []schemas.Key{
		{ID: "unpinned-key", Value: *schemas.NewSecretVar("sk-unpinned"), Models: schemas.WhiteList{"*"}, Weight: 100},
		{ID: "pinned-key", Value: *schemas.NewSecretVar("sk-pinned"), Models: schemas.WhiteList{"*"}, Weight: 0},
	})
	client := newStreamTestClient(t, account)

	ctx := schemas.NewBifrostContext(context.Background(), time.Now().Add(30*time.Second))
	_, bifrostErr := client.ChatCompletionRequest(ctx, &schemas.BifrostChatRequest{
		Provider: schemas.OpenAI,
		Model:    "gpt-4o-mini",
		Input: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}},
		},
		Fallbacks: []schemas.Fallback{{
			Provider: schemas.Anthropic,
			Model:    "claude-3-5-haiku-20241022",
			KeyID:    "pinned-key",
		}},
	})
	if bifrostErr != nil {
		t.Fatalf("pinned fallback failed: %s", bifrostErr.Error.Message)
	}

	if got, _ := gotAPIKey.Load().(string); got != "sk-pinned" {
		t.Fatalf("fallback used api key %q, want %q", got, "sk-pinned")
	}
}

// openAICompatFallbackServer answers chat completions in OpenAI shape, JSON or SSE, and records the
// bearer token of every request so a test can tell which provider key served each attempt.
func openAICompatFallbackServer(t *testing.T) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var seen []string
	stream := sseHandler(`{"id":"chatcmpl-fb","object":"chat.completion.chunk","created":1,"model":"fb-model","choices":[{"index":0,"delta":{"role":"assistant","content":"hello"},"finish_reason":null}]}`,
		`{"id":"chatcmpl-fb","object":"chat.completion.chunk","created":1,"model":"fb-model","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		seen = append(seen, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		mu.Unlock()
		if strings.Contains(string(body), `"stream":true`) {
			stream(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"chatcmpl-fb","object":"chat.completion","created":1,"model":"fb-model",`+
			`"choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],`+
			`"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
	}))
	t.Cleanup(server.Close)
	return server, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), seen...)
	}
}

// failingAnthropicPrimary always answers 429 so every request moves on to its fallbacks.
func failingAnthropicPrimary(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(w, `{"type":"error","error":{"type":"rate_limit_error","message":"rate limited"}}`)
	}))
	t.Cleanup(server.Close)
	return server
}

// addFallbackProvider registers a standard OpenAI provider or a custom OpenAI-compatible one at
// baseURL, with an unpinned key that normal selection always picks and a zero-weight pinned key
// that only a pin can reach.
func addFallbackProvider(account *MockAccount, provider schemas.ModelProvider, custom bool, baseURL string) {
	account.AddProviderWithBaseURL(provider, 1, 1, baseURL)
	account.configs[provider].NetworkConfig.MaxRetries = 0
	if custom {
		account.SetCustomProviderConfig(provider, &schemas.CustomProviderConfig{BaseProviderType: schemas.OpenAI})
	}
	account.SetKeysForProvider(provider, []schemas.Key{
		{ID: "unpinned-key", Value: *schemas.NewSecretVar("sk-unpinned"), Models: schemas.WhiteList{"*"}, Weight: 100},
		{ID: "pinned-key", Value: *schemas.NewSecretVar("sk-pinned"), Models: schemas.WhiteList{"*"}, Weight: 0},
	})
}

// runFallbackChat sends one chat request, JSON or streaming, and fails the test if it does not
// succeed end to end.
func runFallbackChat(t *testing.T, client *Bifrost, stream bool, primary schemas.ModelProvider, fallbacks []schemas.Fallback) {
	t.Helper()
	ctx := schemas.NewBifrostContext(context.Background(), time.Now().Add(30*time.Second))
	req := &schemas.BifrostChatRequest{
		Provider: primary,
		Model:    "claude-3-5-haiku-20241022",
		Input: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}},
		},
		Fallbacks: fallbacks,
	}
	if !stream {
		if _, bifrostErr := client.ChatCompletionRequest(ctx, req); bifrostErr != nil {
			t.Fatalf("request failed: %s", bifrostErr.Error.Message)
		}
		return
	}
	ch, bifrostErr := client.ChatCompletionStreamRequest(ctx, req)
	if bifrostErr != nil {
		t.Fatalf("stream failed: %s", bifrostErr.Error.Message)
	}
	if _, errs := drainChatStream(ch); len(errs) > 0 {
		t.Fatalf("stream emitted error chunks: %v", errs)
	}
}

// TestFallbackKeyPinMatrix covers a routing fallback's key pin on both orchestrator loops, for a
// standard provider and a custom OpenAI-compatible one: a pin reaches its key, an unpinned
// fallback keeps normal selection, and a pin to a key the provider does not have skips only that
// attempt.
func TestFallbackKeyPinMatrix(t *testing.T) {
	providers := []struct {
		name     string
		provider schemas.ModelProvider
		custom   bool
	}{
		{name: "standard", provider: schemas.OpenAI},
		{name: "custom", provider: schemas.ModelProvider("custom-fallback-pin"), custom: true},
	}
	scenarios := []struct {
		name      string
		fallbacks func(p schemas.ModelProvider) []schemas.Fallback
		wantKeys  []string // bearer tokens the fallback upstream must see, in order
	}{
		{
			name: "pinned",
			fallbacks: func(p schemas.ModelProvider) []schemas.Fallback {
				return []schemas.Fallback{{Provider: p, Model: "fb-model", KeyID: "pinned-key"}}
			},
			wantKeys: []string{"sk-pinned"},
		},
		{
			name: "unpinned",
			fallbacks: func(p schemas.ModelProvider) []schemas.Fallback {
				return []schemas.Fallback{{Provider: p, Model: "fb-model"}}
			},
			wantKeys: []string{"sk-unpinned"},
		},
		{
			name: "pin to a missing key is skipped, next fallback serves",
			fallbacks: func(p schemas.ModelProvider) []schemas.Fallback {
				return []schemas.Fallback{{Provider: p, Model: "fb-model", KeyID: "not-in-this-pool"}, {Provider: p, Model: "fb-model"}}
			},
			wantKeys: []string{"sk-unpinned"},
		},
		{
			name: "pin does not leak into the next fallback",
			fallbacks: func(p schemas.ModelProvider) []schemas.Fallback {
				// The first attempt's model is refused by both keys, so it fails before upstream and
				// the second, unpinned attempt must not inherit the first attempt's pin.
				return []schemas.Fallback{{Provider: p, Model: "blocked-model", KeyID: "pinned-key"}, {Provider: p, Model: "fb-model"}}
			},
			wantKeys: []string{"sk-unpinned"},
		},
	}
	for _, prov := range providers {
		for _, sc := range scenarios {
			for _, stream := range []bool{false, true} {
				name := fmt.Sprintf("%s/%s/stream=%t", prov.name, sc.name, stream)
				t.Run(name, func(t *testing.T) {
					primary := failingAnthropicPrimary(t)
					fallback, seen := openAICompatFallbackServer(t)

					account := NewMockAccount()
					account.AddProviderWithBaseURL(schemas.Anthropic, 1, 1, primary.URL)
					account.configs[schemas.Anthropic].NetworkConfig.MaxRetries = 0
					account.SetKeysForProvider(schemas.Anthropic, []schemas.Key{
						{ID: "primary-key", Value: *schemas.NewSecretVar("sk-primary"), Models: schemas.WhiteList{"*"}, Weight: 100},
					})
					addFallbackProvider(account, prov.provider, prov.custom, fallback.URL)
					keys := account.keys[prov.provider]
					for i := range keys {
						keys[i].BlacklistedModels = schemas.BlackList{"blocked-model"}
					}
					client := newStreamTestClient(t, account)

					runFallbackChat(t, client, stream, schemas.Anthropic, sc.fallbacks(prov.provider))
					if got := seen(); !reflect.DeepEqual(got, sc.wantKeys) {
						t.Fatalf("fallback upstream saw keys %v, want %v", got, sc.wantKeys)
					}
				})
			}
		}
	}
}

// continuationProvider is a provider that places a continued turn.
type continuationProvider struct {
	schemas.Provider
	calls int
}

func (p *continuationProvider) ContinuationKeys(_ *schemas.BifrostContext, _ *schemas.BifrostResponsesRequest, keys []schemas.Key) ([]schemas.Key, *schemas.BifrostError) {
	p.calls++
	return keys[1:], nil
}

// TestNarrowContinuationKeys pins that only a Responses request that continues a turn, with more than one
// key, asks the provider where the turn is stored.
func TestNarrowContinuationKeys(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	keys := []schemas.Key{{ID: "a"}, {ID: "b"}}
	request := func(previous *string) *schemas.BifrostRequest {
		return &schemas.BifrostRequest{RequestType: schemas.ResponsesRequest, ResponsesRequest: &schemas.BifrostResponsesRequest{Params: &schemas.ResponsesParameters{PreviousResponseID: previous}}}
	}
	provider := &continuationProvider{}
	if got, err := narrowContinuationKeys(ctx, provider, request(schemas.Ptr("v1_x")), keys); err != nil || len(got) != 1 || got[0].ID != "b" {
		t.Errorf("got %v, want the key that reaches the turn", got)
	}
	narrow := func(provider schemas.Provider, req *schemas.BifrostRequest) []schemas.Key {
		got, _ := narrowContinuationKeys(ctx, provider, req, keys)
		return got
	}
	for name, got := range map[string][]schemas.Key{
		"no previous turn": narrow(provider, request(nil)),
		"empty id":         narrow(provider, request(schemas.Ptr(""))),
		"no params":        narrow(provider, &schemas.BifrostRequest{ResponsesRequest: &schemas.BifrostResponsesRequest{}}),
		"chat":             narrow(provider, &schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest}),
		"other provider":   narrow(struct{ schemas.Provider }{}, request(schemas.Ptr("v1_x"))),
	} {
		if len(got) != 2 {
			t.Errorf("%s: got %v, want every key", name, got)
		}
	}
	narrowContinuationKeys(ctx, provider, request(schemas.Ptr("v1_x")), keys[:1])
	if provider.calls != 1 {
		t.Errorf("the provider was asked %d times, want 1", provider.calls)
	}
}

// BenchmarkNarrowContinuationKeys measures what a request that continues nothing pays.
func BenchmarkNarrowContinuationKeys(b *testing.B) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	keys := []schemas.Key{{ID: "a"}, {ID: "b"}}
	req := &schemas.BifrostRequest{RequestType: schemas.ResponsesRequest, ResponsesRequest: &schemas.BifrostResponsesRequest{Params: &schemas.ResponsesParameters{}}}
	provider := &continuationProvider{}
	b.ReportAllocs()
	for b.Loop() {
		narrowContinuationKeys(ctx, provider, req, keys)
	}
}

// TestVertexInteractionsLifecycleKeySelection pins that a call on a stored Vertex run, which names no
// model to choose a key by, never picks a key whose region cannot serve Interactions while another can.
// A pinned key and every other request keep the full pool.
func TestVertexInteractionsLifecycleKeySelection(t *testing.T) {
	account := NewMockAccount()
	account.AddProvider(schemas.Vertex, 5, 1000)
	key := func(id, region string) schemas.Key {
		return schemas.Key{ID: id, Name: id, Models: schemas.WhiteList{"*"}, Weight: 1, VertexKeyConfig: &schemas.VertexKeyConfig{
			ProjectID: *schemas.NewSecretVar("p1"), Region: *schemas.NewSecretVar(region), AuthCredentials: *schemas.NewSecretVar("{}"),
		}}
	}
	account.SetKeysForProvider(schemas.Vertex, []schemas.Key{key("regional", "us-central1"), key("global", "global"), key("eu", "eu")})
	client, err := Init(context.Background(), schemas.BifrostConfig{Account: account, Logger: NewDefaultLogger(schemas.LogLevelError)})
	if err != nil {
		t.Fatalf("Init failed: %v", err)
	}
	t.Cleanup(client.Shutdown)
	pool := func(ctx *schemas.BifrostContext, requestType schemas.RequestType, model string) []string {
		t.Helper()
		var keys []schemas.Key
		var err error
		if isResponsesLifecycleRequestType(requestType) {
			// The worker walks these keys for a call that addresses a stored object by id.
			if keys, err = client.getKeysForBatchAndFileOps(ctx, schemas.Vertex, schemas.Vertex, nil, false); err == nil {
				keys = narrowVertexInteractionsKeys(ctx, schemas.Vertex, requestType, "", keys)
			}
		} else {
			keys, _, err = client.selectKeyFromProviderForModelWithPool(ctx, requestType, schemas.Vertex, model, schemas.Vertex)
		}
		if err != nil {
			t.Fatalf("select key: %v", err)
		}
		var ids []string
		for _, k := range keys {
			ids = append(ids, k.ID)
		}
		slices.Sort(ids)
		return ids
	}
	newCtx := func() *schemas.BifrostContext {
		return schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	}
	for _, requestType := range []schemas.RequestType{schemas.ResponsesRetrieveRequest, schemas.ResponsesRetrieveStreamRequest, schemas.ResponsesCancelRequest, schemas.ResponsesDeleteRequest, schemas.ResponsesInputItemsRequest} {
		if got := pool(newCtx(), requestType, ""); !slices.Equal(got, []string{"eu", "global"}) {
			t.Errorf("%s: got %v, want the keys in locations that serve Interactions", requestType, got)
		}
	}
	if got := pool(newCtx(), schemas.ResponsesRequest, "gemini-3.8-flash"); !slices.Equal(got, []string{"eu", "global", "regional"}) {
		t.Errorf("a create keeps the full pool, got %v", got)
	}
	located := newCtx()
	located.SetValue(schemas.BifrostContextKeyInteractionsLocation, "eu")
	if got := pool(located, schemas.ResponsesRequest, "gemini-3.8-flash"); !slices.Equal(got, []string{"eu"}) {
		t.Errorf("a create on a path naming a location: got %v, want that location's key", got)
	}
	pinned := newCtx()
	pinned.SetValue(schemas.BifrostContextKeyAPIKeyName, "regional")
	if got := pool(pinned, schemas.ResponsesRetrieveRequest, ""); !slices.Equal(got, []string{"regional"}) {
		t.Errorf("a pinned key is used as asked, got %v", got)
	}
}

// allowedKeysAccount mirrors the transport account: it offers only the keys a virtual key allows,
// read from the per-attempt governance context value.
type allowedKeysAccount struct {
	*MockAccount
}

func (a *allowedKeysAccount) GetKeysForProvider(ctx context.Context, provider schemas.ModelProvider) ([]schemas.Key, error) {
	keys, err := a.MockAccount.GetKeysForProvider(ctx, provider)
	if err != nil {
		return nil, err
	}
	allowed, ok := ctx.Value(schemas.BifrostContextKeyGovernanceIncludeOnlyKeys).([]string)
	if !ok {
		return keys, nil
	}
	filtered := make([]schemas.Key, 0, len(keys))
	for _, key := range keys {
		if slices.Contains(allowed, key.ID) {
			filtered = append(filtered, key)
		}
	}
	return filtered, nil
}

// allowedKeysPlugin stands in for governance, which publishes a virtual key's allowed keys in
// PreLLMHook on every attempt, after core has cleared the previous attempt's value.
type allowedKeysPlugin struct {
	allowed map[schemas.ModelProvider][]string
}

func (p *allowedKeysPlugin) GetName() string { return "allowed-keys" }
func (p *allowedKeysPlugin) Cleanup() error  { return nil }
func (p *allowedKeysPlugin) PreRequestHook(*schemas.BifrostContext, *schemas.BifrostRequest) error {
	return nil
}
func (p *allowedKeysPlugin) PreLLMHook(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) (*schemas.BifrostRequest, *schemas.LLMPluginShortCircuit, error) {
	provider, _, _ := req.GetRequestFields()
	if ids, ok := p.allowed[provider]; ok {
		ctx.SetValue(schemas.BifrostContextKeyGovernanceIncludeOnlyKeys, ids)
	}
	return req, nil, nil
}
func (p *allowedKeysPlugin) PostLLMHook(_ *schemas.BifrostContext, resp *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError, error) {
	return resp, bifrostErr, nil
}

// TestFallbackPinOutsideAllowedKeysIsRefused pins that a routing fallback's key pin cannot reach a
// key the virtual key does not allow: the pinned attempt is skipped without touching upstream and
// the next fallback serves on an allowed key, for standard and custom providers on both loops.
func TestFallbackPinOutsideAllowedKeysIsRefused(t *testing.T) {
	providers := []struct {
		name     string
		provider schemas.ModelProvider
		custom   bool
	}{
		{name: "standard", provider: schemas.OpenAI},
		{name: "custom", provider: schemas.ModelProvider("custom-fallback-allowed"), custom: true},
	}
	for _, prov := range providers {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", prov.name, stream), func(t *testing.T) {
				primary := failingAnthropicPrimary(t)
				fallback, seen := openAICompatFallbackServer(t)

				mock := NewMockAccount()
				mock.AddProviderWithBaseURL(schemas.Anthropic, 1, 1, primary.URL)
				mock.configs[schemas.Anthropic].NetworkConfig.MaxRetries = 0
				mock.SetKeysForProvider(schemas.Anthropic, []schemas.Key{
					{ID: "primary-key", Value: *schemas.NewSecretVar("sk-primary"), Models: schemas.WhiteList{"*"}, Weight: 100},
				})
				addFallbackProvider(mock, prov.provider, prov.custom, fallback.URL)

				client, err := Init(context.Background(), schemas.BifrostConfig{
					Account:    &allowedKeysAccount{MockAccount: mock},
					Logger:     NewDefaultLogger(schemas.LogLevelError),
					LLMPlugins: []schemas.LLMPlugin{&allowedKeysPlugin{allowed: map[schemas.ModelProvider][]string{prov.provider: {"unpinned-key"}}}},
				})
				if err != nil {
					t.Fatalf("failed to initialize bifrost: %v", err)
				}
				t.Cleanup(client.Shutdown)

				runFallbackChat(t, client, stream, schemas.Anthropic, []schemas.Fallback{
					{Provider: prov.provider, Model: "fb-model", KeyID: "pinned-key"},
					{Provider: prov.provider, Model: "fb-model"},
				})
				if got := seen(); !reflect.DeepEqual(got, []string{"sk-unpinned"}) {
					t.Fatalf("fallback upstream saw keys %v, want only the allowed key [sk-unpinned]", got)
				}
			})
		}
	}
}

// TestSDKFidelityDecisionRequestNullStateReachesProvider pins #7599 at the core
// entrypoint: a decision request whose state is null (an SDK-valid EntryType)
// must be dispatched to the provider as {"state": null} instead of being
// rejected before dispatch.
func TestSDKFidelityDecisionRequestNullStateReachesProvider(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(raw))
		mu.Unlock()
		if r.URL.Path != "/v1/systemone" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"model":"jev-1.13.0","answers":{"q":{"type":"noul","noul":0.25}},"usage":{"input_tokens":3,"output_tokens":0}}`))
	}))
	defer server.Close()

	account := NewMockAccount()
	account.AddProviderWithBaseURL(schemas.Typesafe, 1, 1, server.URL)
	account.SetKeysForProvider(schemas.Typesafe, []schemas.Key{{
		ID:     "test-key-typesafe",
		Value:  *schemas.NewSecretVar("sk-test-typesafe"),
		Models: schemas.WhiteList{"*"},
		Weight: 100,
	}})

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	client, err := Init(ctx, schemas.BifrostConfig{
		Account: account,
		Logger:  NewDefaultLogger(schemas.LogLevelError),
	})
	if err != nil {
		t.Fatalf("Error initializing Bifrost: %v", err)
	}
	defer client.Shutdown()

	resp, bifrostErr := client.DecisionRequest(ctx, &schemas.BifrostDecisionRequest{
		Provider: schemas.Typesafe,
		Model:    "jev-1.13.0",
		Questions: []schemas.DecisionQuestion{
			{Type: schemas.DecisionTypePredicate, Name: schemas.Ptr("q"), Instructions: schemas.NewDecisionText("Evaluate this state.")},
		},
	})
	if bifrostErr != nil {
		t.Fatalf("null state must reach the provider, got error: %v", bifrostErr)
	}
	if resp == nil || len(resp.Answers) != 1 || resp.Answers[0].Probability == nil || *resp.Answers[0].Probability != 0.25 {
		t.Fatalf("unexpected response: %+v", resp)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 1 || !strings.Contains(bodies[0], `"state":null`) {
		t.Errorf("provider must receive state null, got bodies %v", bodies)
	}
}

// TestDecisionEmulationRequiresCompatOptIn pins that core emulates a decision
// only when the compat plugin marks it (ChangeRequestType = ResponsesRequest, set
// by convert_decision_to_responses for a model the catalog does not list as a
// native decisions model). Unmarked, the provider answers: natively for a
// decisions model, and with an unsupported_operation that names the setting for
// any other model, without calling the emulating model.
func TestDecisionEmulationRequiresCompatOptIn(t *testing.T) {
	var mu sync.Mutex
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/decisions" {
			_, _ = w.Write([]byte(`{"id":"dec_1","model":"gpt-6-luna","answers":[{"type":"predicate","name":"approve","probability":0.9}],"usage":{"input_tokens":3,"output_tokens":1,"total_tokens":4}}`))
			return
		}
		if r.URL.Path != "/v1/responses" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{"id":"resp_1","object":"response","created_at":1,"model":"gpt-4o","status":"completed","output":[{"type":"function_call","id":"fc_1","call_id":"call_1","name":"emit_decision","arguments":"{\"approve\":{\"value\":0.9,\"confidence\":0.8}}","status":"completed"}],"usage":{"input_tokens":5,"output_tokens":5,"total_tokens":10}}`))
	}))
	defer server.Close()

	account := NewMockAccount()
	account.AddProviderWithBaseURL(schemas.OpenAI, 1, 1, server.URL)
	account.SetKeysForProvider(schemas.OpenAI, []schemas.Key{{
		ID:     "test-key-openai",
		Value:  *schemas.NewSecretVar("sk-test-openai"),
		Models: schemas.WhiteList{"*"},
		Weight: 100,
	}})

	initCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	client, err := Init(initCtx, schemas.BifrostConfig{
		Account: account,
		Logger:  NewDefaultLogger(schemas.LogLevelError),
	})
	if err != nil {
		t.Fatalf("Error initializing Bifrost: %v", err)
	}
	defer client.Shutdown()

	newRequest := func(model ...string) *schemas.BifrostDecisionRequest {
		m := "gpt-4o"
		if len(model) > 0 {
			m = model[0]
		}
		return &schemas.BifrostDecisionRequest{
			Provider: schemas.OpenAI,
			Model:    m,
			Input:    schemas.DecisionInput{Text: schemas.Ptr("Customer message: I was double charged.")},
			Questions: []schemas.DecisionQuestion{
				{Type: schemas.DecisionTypePredicate, Name: schemas.Ptr("approve"), Instructions: schemas.NewDecisionText("Approve a billing review?")},
			},
		}
	}

	t.Run("disabled", func(t *testing.T) {
		mu.Lock()
		paths = nil
		mu.Unlock()
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		resp, bifrostErr := client.DecisionRequest(ctx, newRequest())
		if bifrostErr == nil {
			t.Fatalf("expected unsupported_operation without compat opt-in, got response %+v", resp)
		}
		if bifrostErr.Error == nil || bifrostErr.Error.Code == nil || *bifrostErr.Error.Code != "unsupported_operation" {
			t.Fatalf("expected unsupported_operation code, got %+v", bifrostErr.Error)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(paths) != 0 {
			t.Errorf("no upstream call expected without opt-in, got %v", paths)
		}
	})

	t.Run("enabled", func(t *testing.T) {
		mu.Lock()
		paths = nil
		mu.Unlock()
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyChangeRequestType, schemas.ResponsesRequest)
		resp, bifrostErr := client.DecisionRequest(ctx, newRequest())
		if bifrostErr != nil {
			t.Fatalf("expected emulated decision, got error: %+v", bifrostErr.Error)
		}
		if resp == nil || len(resp.Answers) != 1 {
			t.Fatalf("expected one emulated answer, got %+v", resp)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(paths) != 1 || paths[0] != "/v1/responses" {
			t.Errorf("emulation must call the Responses API once, got %v", paths)
		}
	})

	t.Run("unmarked native model is served natively", func(t *testing.T) {
		mu.Lock()
		paths = nil
		mu.Unlock()
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		if _, bifrostErr := client.DecisionRequest(ctx, newRequest("gpt-6-luna")); bifrostErr != nil {
			t.Fatalf("expected a native decision, got error: %+v", bifrostErr.Error)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(paths) != 1 || paths[0] != "/v1/decisions" {
			t.Errorf("a native model must call the decisions endpoint once, got %v", paths)
		}
	})
}

// An attempt that already ran a provider-injected MCP tool is not retried: a retry would
// restart the injected loop from the original request and run the tool's side effects,
// and bill the finished turns, a second time.
func TestExecuteRequestWithRetries_StopsAfterInjectedToolRan(t *testing.T) {
	config := createTestConfig(2, time.Millisecond, 10*time.Millisecond)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyTracer, &schemas.NoOpTracer{})
	logger := NewDefaultLogger(schemas.LogLevelError)

	callCount := 0
	handler := func(_ schemas.Key) (string, *schemas.BifrostError) {
		callCount++
		ctx.SetValue(schemas.BifrostContextKeyInjectedToolsExecuted, true)
		return "", createBifrostError("service unavailable", Ptr(503), nil, false)
	}
	_, err := executeRequestWithRetries(ctx, config, handler, nil, schemas.ChatCompletionRequest, schemas.OpenAI, "gpt-4", nil, logger)
	if err == nil {
		t.Fatal("expected the 503 to come back")
	}
	if callCount != 1 {
		t.Fatalf("a retryable error after an injected tool ran ends the request: %d attempts", callCount)
	}
}

// Routing scenarios from the routing test plan, run in-process: real core (key selection, retries,
// fallbacks, session affinity, the caller-pin step) against one OpenAI-compatible upstream that
// answers by bearer token. A test plugin stands in for whatever picked the route (a routing rule, a
// virtual key's weighted pick), including the key a rule's target pins. Each test names the plan
// rows it covers.

const (
	provA schemas.ModelProvider = "prov-a"
	provB schemas.ModelProvider = "prov-b"
	provC schemas.ModelProvider = "prov-c"
)

// scenarioUpstream is the one upstream every provider of a scenario points at. It answers by the
// bearer token a request carries, so each key can be made to fail on its own, and it counts the
// requests by token and by token and model.
type scenarioUpstream struct {
	*httptest.Server
	mu        sync.Mutex
	status    map[string]int           // by "token" or "token|model"; 0 answers 200
	remaining map[string]int           // by the status's match: how many more requests answer it before 200
	replies   map[string]scenarioReply // by "token" or "token|model"; overrides status
	hits      map[string]int           // by "token" and by "token|model"
	arrivals  map[string][]time.Time   // by "token": when each request with it arrived
}

// scenarioReply is an answer spelled out in full, for the failure classes the default bodies do not
// produce: a status with its own body and headers, after an optional stall. midStream answers a
// streamed request with one content chunk and then an error event, the failure after content that
// a stream cannot fall back from.
type scenarioReply struct {
	status    int
	body      string
	header    map[string]string
	stall     time.Duration
	midStream bool
}

// newScenarioUpstream starts an upstream that serves every request until told otherwise.
func newScenarioUpstream(t *testing.T) *scenarioUpstream {
	t.Helper()
	u := &scenarioUpstream{status: map[string]int{}, remaining: map[string]int{}, replies: map[string]scenarioReply{}, hits: map[string]int{}, arrivals: map[string][]time.Time{}}
	u.Server = httptest.NewServer(http.HandlerFunc(u.serve))
	t.Cleanup(u.Close)
	return u
}

// serveStream answers a streamed chat completion that succeeds: two content chunks, a final chunk
// with usage, then [DONE], so a caller can tell a stream that ran to its end from one cut short.
func serveStream(w http.ResponseWriter, model string) {
	w.Header().Set("Content-Type", "text/event-stream")
	flusher, _ := w.(http.Flusher)
	for _, payload := range []string{
		fmt.Sprintf(`{"id":"c1","object":"chat.completion.chunk","created":1,"model":%q,"choices":[{"index":0,"delta":{"role":"assistant","content":"o"}}]}`, model),
		fmt.Sprintf(`{"id":"c1","object":"chat.completion.chunk","created":1,"model":%q,"choices":[{"index":0,"delta":{"content":"k"}}]}`, model),
		fmt.Sprintf(`{"id":"c1","object":"chat.completion.chunk","created":1,"model":%q,"choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`, model),
	} {
		fmt.Fprintf(w, "data: %s\n\n", payload)
		if flusher != nil {
			flusher.Flush()
		}
	}
	fmt.Fprint(w, "data: [DONE]\n\n")
	if flusher != nil {
		flusher.Flush()
	}
}

// serveMidStreamFailure answers a streamed chat completion with one content chunk and then an
// error event, as a provider that fails after it has started answering does.
func serveMidStreamFailure(w http.ResponseWriter, model string) {
	w.Header().Set("Content-Type", "text/event-stream")
	flusher, _ := w.(http.Flusher)
	fmt.Fprintf(w, "data: %s\n\n", fmt.Sprintf(`{"id":"c1","object":"chat.completion.chunk","created":1,"model":%q,"choices":[{"index":0,"delta":{"role":"assistant","content":"partial"}}]}`, model))
	if flusher != nil {
		flusher.Flush()
	}
	fmt.Fprint(w, "data: {\"error\":{\"message\":\"The server had an error while processing your request.\",\"type\":\"server_error\"}}\n\n")
	if flusher != nil {
		flusher.Flush()
	}
}

// serve answers one chat completion: the status set for the token and model, else for the token,
// else 200, with an error body shaped like OpenAI's for the failure classes core reads. A streamed
// request that is answered 200 gets an SSE stream.
func (u *scenarioUpstream) serve(w http.ResponseWriter, r *http.Request) {
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	var body struct {
		Model  string `json:"model"`
		Stream bool   `json:"stream"`
	}
	raw, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(raw, &body)
	u.mu.Lock()
	u.hits[token]++
	u.hits[token+"|"+body.Model]++
	u.arrivals[token] = append(u.arrivals[token], time.Now())
	match := token + "|" + body.Model
	status, ok := u.status[match]
	if !ok {
		match = token
		status = u.status[token]
	}
	if left, limited := u.remaining[match]; limited && status != 0 {
		if left <= 1 {
			delete(u.status, match)
			delete(u.remaining, match)
		} else {
			u.remaining[match] = left - 1
		}
	}
	reply, replied := u.replies[token+"|"+body.Model]
	if !replied {
		reply, replied = u.replies[token]
	}
	u.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if replied {
		if reply.stall > 0 {
			select {
			case <-time.After(reply.stall):
			case <-r.Context().Done():
				return
			}
		}
		for name, value := range reply.header {
			w.Header().Set(name, value)
		}
		if reply.midStream && body.Stream {
			serveMidStreamFailure(w, body.Model)
			return
		}
		if reply.status == 0 || reply.status == http.StatusOK {
			if body.Stream {
				serveStream(w, body.Model)
				return
			}
			fmt.Fprintf(w, `{"id":"c1","object":"chat.completion","created":1,"model":%q,"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`, body.Model)
			return
		}
		w.WriteHeader(reply.status)
		_, _ = w.Write([]byte(reply.body))
		return
	}
	switch status {
	case 0, http.StatusOK:
		if body.Stream {
			serveStream(w, body.Model)
			return
		}
		fmt.Fprintf(w, `{"id":"c1","object":"chat.completion","created":1,"model":%q,"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`, body.Model)
	case http.StatusUnauthorized:
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"error":{"message":"Incorrect API key provided","type":"invalid_request_error","code":"invalid_api_key"}}`))
	case http.StatusTooManyRequests:
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"error":{"message":"Rate limit reached for requests","type":"requests","code":"rate_limit_exceeded"}}`))
	default:
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"error":{"message":"The server had an error while processing your request","type":"server_error"}}`))
	}
}

// answer sets the status the upstream answers for a token, or for "token|model".
func (u *scenarioUpstream) answer(match string, status int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.status[match] = status
	delete(u.remaining, match)
}

// answerFirst sets the status the upstream answers for a token, or for "token|model", for the next n
// requests only; after them it answers 200 again.
func (u *scenarioUpstream) answerFirst(match string, status, n int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.status[match] = status
	u.remaining[match] = n
}

// reply sets the full answer for a token, or for "token|model"; heal removes it.
func (u *scenarioUpstream) reply(match string, r scenarioReply) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.replies[match] = r
}

// heal makes a token, or "token|model", answer 200 again, whatever it was set to answer.
func (u *scenarioUpstream) heal(match string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	delete(u.replies, match)
	delete(u.status, match)
	delete(u.remaining, match)
}

// count returns how many requests reached the upstream with a token, or with "token|model".
func (u *scenarioUpstream) count(match string) int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.hits[match]
}

// clearHits forgets the counts, so a turn's hits can be read on their own.
func (u *scenarioUpstream) clearHits() {
	u.mu.Lock()
	defer u.mu.Unlock()
	clear(u.hits)
	clear(u.arrivals)
}

// arrivalsOf returns when each request carrying token reached the upstream, in order.
func (u *scenarioUpstream) arrivalsOf(token string) []time.Time {
	u.mu.Lock()
	defer u.mu.Unlock()
	return slices.Clone(u.arrivals[token])
}

// scenarioKey is a key whose id and name are name and whose value, the upstream's token, is "sk-"+name.
func scenarioKey(name string, weight float64) schemas.Key {
	return schemas.Key{ID: name, Name: name, Value: *schemas.NewSecretVar("sk-" + name), Models: schemas.WhiteList{"*"}, Weight: weight}
}

// scenarioAccount registers each provider as an OpenAI-compatible custom provider at the upstream,
// with two retries and a near-zero backoff, and the given keys.
func scenarioAccount(u *scenarioUpstream, keys map[schemas.ModelProvider][]schemas.Key) *MockAccount {
	account := NewMockAccount()
	for provider, providerKeys := range keys {
		addScenarioProvider(account, u, provider, providerKeys)
	}
	return account
}

// addScenarioProvider registers one provider the way scenarioAccount does, so a test can also add a
// provider back after deleting it, as an operator would.
func addScenarioProvider(account *MockAccount, u *scenarioUpstream, provider schemas.ModelProvider, keys []schemas.Key) {
	account.AddProviderWithBaseURL(provider, 4, 256, u.URL)
	account.mu.Lock()
	network := &account.configs[provider].NetworkConfig
	network.MaxRetries = 2
	network.RetryBackoffInitial = time.Millisecond
	network.RetryBackoffMax = 2 * time.Millisecond
	account.mu.Unlock()
	account.SetCustomProviderConfig(provider, &schemas.CustomProviderConfig{BaseProviderType: schemas.OpenAI})
	account.SetKeysForProvider(provider, keys)
}

// scenarioRouter stands in for a routing rule or a virtual key's weighted pick: a request that names
// no provider gets the chain route returns, and the primary's KeyID is set as the rule's key pin. It
// also records the attempt trail each provider attempt leaves, since a fallback starts a trail of its
// own and the request's context keeps only the last one.
type scenarioRouter struct {
	mu       sync.Mutex
	route    func() (schemas.Fallback, []schemas.Fallback)
	attempts []scenarioAttempt
}

// scenarioAttempt is what one provider attempt of a request left behind: its attempt trail, one
// record per upstream call, and the number_of_retries it reported.
type scenarioAttempt struct {
	trail   []schemas.KeyAttemptRecord
	retries int
}

// awaitAttempts waits up to two seconds for n attempts to be recorded, since an attempt the caller
// stopped waiting for (a cancel, a deadline) reaches the post-hooks after the request returns, then
// returns them like takeAttempts.
func (r *scenarioRouter) awaitAttempts(t *testing.T, n int) []scenarioAttempt {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		r.mu.Lock()
		got := len(r.attempts)
		r.mu.Unlock()
		if got >= n {
			break
		}
	}
	attempts := r.takeAttempts()
	if len(attempts) < n {
		t.Fatalf("recorded %d provider attempts, want %d", len(attempts), n)
	}
	return attempts
}

// takeAttempts returns the attempts recorded since the last call and forgets them.
func (r *scenarioRouter) takeAttempts() []scenarioAttempt {
	r.mu.Lock()
	defer r.mu.Unlock()
	attempts := r.attempts
	r.attempts = nil
	return attempts
}

// fixedRoute always routes to primary, with the given fallbacks.
func fixedRoute(primary schemas.Fallback, fallbacks ...schemas.Fallback) func() (schemas.Fallback, []schemas.Fallback) {
	return func() (schemas.Fallback, []schemas.Fallback) { return primary, fallbacks }
}

// setRoute replaces the router's route, as an operator editing the rule would.
func (r *scenarioRouter) setRoute(route func() (schemas.Fallback, []schemas.Fallback)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.route = route
}

// GetName implements schemas.LLMPlugin.
func (r *scenarioRouter) GetName() string { return "scenario-router" }

// Cleanup implements schemas.LLMPlugin.
func (r *scenarioRouter) Cleanup() error { return nil }

// PreRequestHook routes a request that names no provider, as the routing plugin does.
func (r *scenarioRouter) PreRequestHook(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) error {
	if provider, _, _ := req.GetRequestFields(); provider != "" {
		return nil
	}
	r.mu.Lock()
	route := r.route
	r.mu.Unlock()
	primary, fallbacks := route()
	req.SetProvider(primary.Provider)
	req.SetModel(primary.Model)
	req.SetFallbacks(fallbacks)
	if primary.KeyID != "" {
		ctx.SetValue(schemas.BifrostContextKeyRoutingPinnedAPIKeyID, primary.KeyID)
	}
	return nil
}

// PreLLMHook implements schemas.LLMPlugin.
func (r *scenarioRouter) PreLLMHook(_ *schemas.BifrostContext, req *schemas.BifrostRequest) (*schemas.BifrostRequest, *schemas.LLMPluginShortCircuit, error) {
	return req, nil, nil
}

// PostLLMHook records the attempt trail and retry count the provider attempt left on the context.
func (r *scenarioRouter) PostLLMHook(ctx *schemas.BifrostContext, resp *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError, error) {
	trail, _ := ctx.Value(schemas.BifrostContextKeyAttemptTrail).([]schemas.KeyAttemptRecord)
	retries, _ := ctx.Value(schemas.BifrostContextKeyNumberOfRetries).(int)
	r.mu.Lock()
	r.attempts = append(r.attempts, scenarioAttempt{trail: slices.Clone(trail), retries: retries})
	r.mu.Unlock()
	return resp, bifrostErr, nil
}

// scenarioClient starts core over the account, with the router when given and session state in kv
// when given.
func scenarioClient(t *testing.T, account *MockAccount, router *scenarioRouter, kv SessionAffinityStore) *Bifrost {
	t.Helper()
	config := schemas.BifrostConfig{Account: account, Logger: NewDefaultLogger(schemas.LogLevelError), SessionAffinity: storeAffinity(kv)}
	if router != nil {
		config.LLMPlugins = []schemas.LLMPlugin{router}
	}
	client, err := Init(context.Background(), config)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	t.Cleanup(client.Shutdown)
	return client
}

// scenarioChat sends one non-streaming chat request and returns the provider that served it.
func scenarioChat(client *Bifrost, ctx *schemas.BifrostContext, provider schemas.ModelProvider, model string, fallbacks ...schemas.Fallback) (schemas.ModelProvider, *schemas.BifrostError) {
	resp, err := client.ChatCompletionRequest(ctx, scenarioRequest(provider, model, fallbacks))
	if err != nil {
		return "", err
	}
	return resp.ExtraFields.RoutingInfo.Provider, nil
}

// scenarioChatInfo sends one non-streaming chat request and returns the routing info of the attempt
// that answered it, the one that served or, when every attempt failed, the one whose error came back.
func scenarioChatInfo(client *Bifrost, ctx *schemas.BifrostContext, provider schemas.ModelProvider, model string, fallbacks ...schemas.Fallback) (schemas.RoutingInfo, *schemas.BifrostError) {
	resp, err := client.ChatCompletionRequest(ctx, scenarioRequest(provider, model, fallbacks))
	if err != nil {
		return err.ExtraFields.RoutingInfo, err
	}
	return resp.ExtraFields.RoutingInfo, nil
}

// scenarioRequest is the one-message chat request every scenario sends.
func scenarioRequest(provider schemas.ModelProvider, model string, fallbacks []schemas.Fallback) *schemas.BifrostChatRequest {
	return &schemas.BifrostChatRequest{
		Provider:  provider,
		Model:     model,
		Fallbacks: fallbacks,
		Input:     []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}}},
	}
}

// requireHits fails the test unless each token or "token|model" reached the upstream as often as given.
func requireHits(t *testing.T, u *scenarioUpstream, want map[string]int) {
	t.Helper()
	for match, n := range want {
		if got := u.count(match); got != n {
			t.Errorf("%s reached the upstream %d times, want %d", match, got, n)
		}
	}
}

// requireServed fails the test when the request failed or was served by another provider.
func requireServed(t *testing.T, got schemas.ModelProvider, err *schemas.BifrostError, want schemas.ModelProvider) {
	t.Helper()
	if err != nil {
		t.Fatalf("request failed: %s", err.GetErrorString())
	}
	if got != want {
		t.Fatalf("served by %s, want %s", got, want)
	}
}

// pinnedRule is the rule every explicit-key scenario uses: target A pinned to a1, fallback B pinned to b1.
func pinnedRule() func() (schemas.Fallback, []schemas.Fallback) {
	return fixedRoute(schemas.Fallback{Provider: provA, Model: "m", KeyID: "a1"}, schemas.Fallback{Provider: provB, Model: "m", KeyID: "b1"})
}

// pinnedRuleAccount gives A three keys and B two, all at the same weight, so only a pin explains a
// request landing on one of them every time.
func pinnedRuleAccount(u *scenarioUpstream) *MockAccount {
	return scenarioAccount(u, map[schemas.ModelProvider][]schemas.Key{
		provA: {scenarioKey("a1", 1), scenarioKey("a2", 1), scenarioKey("a3", 1)},
		provB: {scenarioKey("b1", 1), scenarioKey("b2", 1)},
	})
}

// A rule target pinned to a key never uses another key of its provider, whatever the pinned key
// answers; the request moves to the fallback, uses only the fallback's pinned key, and the fresh
// session binds to the fallback and its key. A transient error and a rate limit are retried on the
// pin, a rejected key is not (plan rows EK-02, EK-03, EK-04; one test, one subtest per row).
func TestScenarioPinnedTargetFailsOverToItsPinnedFallback(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		wantA1 int
	}{
		{name: "EK-02 transient 500", status: http.StatusInternalServerError, wantA1: 3},
		{name: "EK-03 rate limit 429", status: http.StatusTooManyRequests, wantA1: 3},
		{name: "EK-04 rejected key 401", status: http.StatusUnauthorized, wantA1: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := newScenarioUpstream(t)
			kv := newMockKVStore()
			client := scenarioClient(t, pinnedRuleAccount(u), &scenarioRouter{route: pinnedRule()}, kv)
			u.answer("sk-a1", tc.status)

			info, err := scenarioChatInfo(client, sessionCtx("s"), "", "m")
			requireServed(t, info.Provider, err, provB)
			if !info.IsFallback || info.PrimaryProvider == nil || *info.PrimaryProvider != provA || info.Key != "b1" {
				t.Fatalf("B should serve on b1 as the fallback of primary A, routing info %+v", info)
			}
			requireHits(t, u, map[string]int{"sk-a1": tc.wantA1, "sk-a2": 0, "sk-a3": 0, "sk-b1": 1, "sk-b2": 0})
			requireSessionState(t, kv, "s", SessionStateKindRoute, "", "m", "prov-b/m")
			requireSessionState(t, kv, "s", SessionStateKindKey, provB, "m", "b1")
		})
	}
}

// With a session, the request the pinned fallback rescued binds the session to B and b1, so the next
// ten turns start there, with B as the primary, A never tried, and a trail line naming the move and
// the pins; when b1 fails, the demoted A entry runs as a fallback on a1 alone, the session moves back,
// the turn after it has A as the primary with the chain as the rule built it, and B@b1 is still its
// fallback (plan rows EK-05, EK-06; EK-02's rescue sets them up).
func TestScenarioSessionFollowsThePinnedFallbackAndBack(t *testing.T) {
	u := newScenarioUpstream(t)
	kv := newMockKVStore()
	client := scenarioClient(t, pinnedRuleAccount(u), &scenarioRouter{route: pinnedRule()}, kv)
	turn := func() (schemas.RoutingInfo, *schemas.BifrostError) {
		u.clearHits()
		return scenarioChatInfo(client, sessionCtx("s"), "", "m")
	}

	u.answer("sk-a1", http.StatusInternalServerError)
	info, err := turn()
	requireServed(t, info.Provider, err, provB)
	requireHits(t, u, map[string]int{"sk-a1": 3, "sk-b1": 1})

	// EK-05: a1 still fails; ten turns start on B with b1 as the primary, and A is not tried. Each
	// turn's trail says the session moved the request to B with B's own pin, and that A's pin stays
	// with A for when A is tried as a fallback.
	const moved = "Session moved the request from prov-a to prov-b, which brings the key pinned for it; the key pinned for prov-a applies if prov-a is tried as a fallback"
	u.clearHits()
	for i := range 10 {
		ctx := sessionCtx("s")
		info, err = scenarioChatInfo(client, ctx, "", "m")
		requireServed(t, info.Provider, err, provB)
		if info.IsFallback || info.Key != "b1" {
			t.Fatalf("turn %d should be served by B on b1 as the primary, routing info %+v", i+2, info)
		}
		if logs := routingLogs(ctx); !strings.Contains(logs, moved) {
			t.Fatalf("turn %d should report the move to B and the pins it carries:\n%s", i+2, logs)
		}
	}
	requireHits(t, u, map[string]int{"sk-a1": 0, "sk-b1": 10, "sk-b2": 0})

	// EK-06: a1 heals and b1 fails. The demoted A entry runs as a fallback on a1 alone, and the session
	// moves its route and A's key binding to A and a1.
	u.answer("sk-a1", http.StatusOK)
	u.answer("sk-b1", http.StatusInternalServerError)
	info, err = turn()
	requireServed(t, info.Provider, err, provA)
	if !info.IsFallback || info.Key != "a1" {
		t.Fatalf("A should serve on a1 as a fallback, routing info %+v", info)
	}
	requireHits(t, u, map[string]int{"sk-b1": 3, "sk-a1": 1, "sk-a2": 0, "sk-a3": 0})
	requireSessionState(t, kv, "s", SessionStateKindRoute, "", "m", "prov-a/m")
	requireSessionState(t, kv, "s", SessionStateKindKey, provA, "m", "a1")

	// The next turn's chain is the rule's own, [A@a1, B@b1], so A is the primary and the session
	// moves nothing.
	ctx := sessionCtx("s")
	u.clearHits()
	info, err = scenarioChatInfo(client, ctx, "", "m")
	requireServed(t, info.Provider, err, provA)
	if info.IsFallback || info.Key != "a1" {
		t.Fatalf("A should serve on a1 as the primary, routing info %+v", info)
	}
	requireHits(t, u, map[string]int{"sk-a1": 1, "sk-a2": 0, "sk-a3": 0, "sk-b1": 0})
	if logs := routingLogs(ctx); strings.Contains(logs, "Session moved the request") {
		t.Fatalf("with the session back on the rule's primary the chain should be left as the rule built it:\n%s", logs)
	}

	// B@b1 is still the chain's fallback: with a1 failing again and b1 healed, B serves the next turn
	// as fallback 1 on b1 alone, never b2.
	u.heal("sk-b1")
	u.answer("sk-a1", http.StatusInternalServerError)
	info, err = turn()
	requireServed(t, info.Provider, err, provB)
	if !info.IsFallback || info.Key != "b1" || info.PrimaryProvider == nil || *info.PrimaryProvider != provA {
		t.Fatalf("B should serve on b1 as the fallback of primary A, routing info %+v", info)
	}
	requireHits(t, u, map[string]int{"sk-a1": 3, "sk-a2": 0, "sk-a3": 0, "sk-b1": 1, "sk-b2": 0})
}

// A session bound to B and b1 after a rescue, with both pinned keys failing: every attempt stays on
// its own pin, the turn returns the error of B, the provider the session put first, and the binding
// it followed is dropped; with both healed the next turn follows the rule to A and a1 (plan row EK-07).
func TestScenarioBothPinnedKeysFailUnderABoundSession(t *testing.T) {
	u := newScenarioUpstream(t)
	kv := newMockKVStore()
	client := scenarioClient(t, pinnedRuleAccount(u), &scenarioRouter{route: pinnedRule()}, kv)
	u.answer("sk-a1", http.StatusInternalServerError)
	info, err := scenarioChatInfo(client, sessionCtx("s"), "", "m")
	requireServed(t, info.Provider, err, provB)
	requireSessionState(t, kv, "s", SessionStateKindRoute, "", "m", "prov-b/m")

	u.answer("sk-b1", http.StatusInternalServerError)
	u.clearHits()
	info, err = scenarioChatInfo(client, sessionCtx("s"), "", "m")
	if err == nil {
		t.Fatal("a turn whose every attempt failed was served")
	}
	if info.Provider != provB {
		t.Fatalf("the failed turn returned the error of %q, want B's, the head of the chain the session reordered", info.Provider)
	}
	requireHits(t, u, map[string]int{"sk-b1": 3, "sk-a1": 3, "sk-a2": 0, "sk-a3": 0, "sk-b2": 0})
	requireSessionState(t, kv, "s", SessionStateKindRoute, "", "m", "")

	u.heal("sk-a1")
	u.heal("sk-b1")
	u.clearHits()
	info, err = scenarioChatInfo(client, sessionCtx("s"), "", "m")
	requireServed(t, info.Provider, err, provA)
	if info.Key != "a1" {
		t.Fatalf("the turn after should follow the rule to a1, routing info %+v", info)
	}
	requireHits(t, u, map[string]int{"sk-a1": 1, "sk-b1": 0})
}

// keyPinClient is a client over A{a1,a2,a3} at equal weights with a router whose target is A, pinned
// to pin when it is not empty, and a session store.
func keyPinClient(t *testing.T, pin string) (*scenarioUpstream, *mockKVStore, *scenarioRouter, *Bifrost) {
	t.Helper()
	u := newScenarioUpstream(t)
	kv := newMockKVStore()
	router := &scenarioRouter{route: fixedRoute(schemas.Fallback{Provider: provA, Model: "m", KeyID: pin})}
	client := scenarioClient(t, scenarioAccount(u, map[schemas.ModelProvider][]schemas.Key{
		provA: {scenarioKey("a1", 1), scenarioKey("a2", 1), scenarioKey("a3", 1)},
	}), router, kv)
	return u, kv, router, client
}

// keyPinTurns sends n turns with a fresh context from ctx each time, after forgetting the upstream's
// counts, and fails unless A serves every one.
func keyPinTurns(t *testing.T, u *scenarioUpstream, client *Bifrost, n int, ctx func() *schemas.BifrostContext) {
	t.Helper()
	u.clearHits()
	for range n {
		served, err := scenarioChat(client, ctx(), "", "m")
		requireServed(t, served, err, provA)
	}
}

// A rule's key pin outranks the session's key binding, and a pinned serve does not replace that
// binding: three pinned turns on a1 bind it, three turns after the pin moves to a2 use a2 with the
// binding still a1, and the turn after the pin is removed is back on a1 (plan row EK-12).
func TestScenarioKeyPinEditedUnderABoundSession(t *testing.T) {
	u, kv, router, client := keyPinClient(t, "a1")
	session := func() *schemas.BifrostContext { return sessionCtx("s") }

	keyPinTurns(t, u, client, 3, session)
	requireHits(t, u, map[string]int{"sk-a1": 3, "sk-a2": 0, "sk-a3": 0})
	requireSessionState(t, kv, "s", SessionStateKindKey, provA, "m", "a1")

	router.setRoute(fixedRoute(schemas.Fallback{Provider: provA, Model: "m", KeyID: "a2"}))
	keyPinTurns(t, u, client, 3, session)
	requireHits(t, u, map[string]int{"sk-a1": 0, "sk-a2": 3, "sk-a3": 0})
	requireSessionState(t, kv, "s", SessionStateKindKey, provA, "m", "a1")

	router.setRoute(fixedRoute(schemas.Fallback{Provider: provA, Model: "m"}))
	keyPinTurns(t, u, client, 1, session)
	requireHits(t, u, map[string]int{"sk-a1": 1, "sk-a2": 0, "sk-a3": 0})
}

// A pin removed from the target while a session is bound: the session keeps the key its pinned turns
// bound for all ten turns after the edit, and a2 and a3 get traffic only from new sessions (plan row
// EK-11; EK-01's pinned turns set it up).
func TestScenarioKeyPinRemovedUnderABoundSession(t *testing.T) {
	u, kv, router, client := keyPinClient(t, "a1")
	keyPinTurns(t, u, client, 3, func() *schemas.BifrostContext { return sessionCtx("s") })
	requireSessionState(t, kv, "s", SessionStateKindKey, provA, "m", "a1")

	router.setRoute(fixedRoute(schemas.Fallback{Provider: provA, Model: "m"}))
	keyPinTurns(t, u, client, 10, func() *schemas.BifrostContext { return sessionCtx("s") })
	requireHits(t, u, map[string]int{"sk-a1": 10, "sk-a2": 0, "sk-a3": 0})

	// Sixty new sessions with neither a2 nor a3 among them happens once in about ten billion runs.
	n := 0
	keyPinTurns(t, u, client, 60, func() *schemas.BifrostContext { n++; return sessionCtx(fmt.Sprintf("new-%d", n)) })
	if u.count("sk-a2") == 0 || u.count("sk-a3") == 0 {
		t.Fatalf("new sessions should rotate across a1 to a3: a1=%d a2=%d a3=%d", u.count("sk-a1"), u.count("sk-a2"), u.count("sk-a3"))
	}
}

// A weighted pick with the other provider as a fallback: the first turn of each session follows the
// weights, and every later turn stays where the first was served. Without fallbacks the pick is rolled
// on every turn, so one session sees both providers (plan rows GV-19, RR-30, RR-29; one subtest each).
func TestScenarioSessionsKeepTheirWeightedPick(t *testing.T) {
	a, b := schemas.Fallback{Provider: provA, Model: "m"}, schemas.Fallback{Provider: provB, Model: "m"}
	// roll picks A with probability shareA, else B.
	roll := func(shareA float64) schemas.Fallback {
		if rand.Float64() < shareA {
			return a
		}
		return b
	}
	// virtualKeyPick is a virtual key's weighted pick: the other provider rides as the fallback.
	virtualKeyPick := func(shareA float64) func() (schemas.Fallback, []schemas.Fallback) {
		return func() (schemas.Fallback, []schemas.Fallback) {
			if primary := roll(shareA); primary == a {
				return a, []schemas.Fallback{b}
			}
			return b, []schemas.Fallback{a}
		}
	}
	// rulePick is a rule's weighted targets with the rule's own fallback list.
	rulePick := func(shareA float64, fallbacks ...schemas.Fallback) func() (schemas.Fallback, []schemas.Fallback) {
		return func() (schemas.Fallback, []schemas.Fallback) { return roll(shareA), fallbacks }
	}
	keys := map[schemas.ModelProvider][]schemas.Key{provA: {scenarioKey("a1", 1)}, provB: {scenarioKey("b1", 1)}}

	t.Run("GV-19 with fallbacks the session keeps its first pick", func(t *testing.T) {
		u := newScenarioUpstream(t)
		client := scenarioClient(t, scenarioAccount(u, keys), &scenarioRouter{route: virtualKeyPick(0.7)}, newMockKVStore())
		const sessions = 500
		first := map[schemas.ModelProvider]int{}
		for i := range sessions {
			id := fmt.Sprintf("s-%d", i)
			var bound schemas.ModelProvider
			for turn := range 3 {
				served, err := scenarioChat(client, sessionCtx(id), "", "m")
				if err != nil {
					t.Fatalf("session %s turn %d failed: %s", id, turn, err.GetErrorString())
				}
				if turn == 0 {
					bound = served
					first[served]++
				} else if served != bound {
					t.Fatalf("session %s moved from %s to %s on turn %d", id, bound, served, turn)
				}
			}
		}
		// Chi-square at p = 1e-6 on one degree of freedom.
		stat := 0.0
		for provider, share := range map[schemas.ModelProvider]float64{provA: 0.7, provB: 0.3} {
			expected := sessions * share
			diff := float64(first[provider]) - expected
			stat += diff * diff / expected
		}
		if stat >= 23.928 {
			t.Fatalf("first turns %v do not fit 70/30 (chi-square %.1f)", first, stat)
		}
	})

	t.Run("RR-30 targets with fallbacks keep the session on its first provider", func(t *testing.T) {
		u := newScenarioUpstream(t)
		client := scenarioClient(t, scenarioAccount(u, keys), &scenarioRouter{route: rulePick(0.5, a, b)}, newMockKVStore())
		var bound schemas.ModelProvider
		for turn := range 20 {
			ctx := sessionCtx("s")
			served, err := scenarioChat(client, ctx, "", "m")
			if err != nil {
				t.Fatalf("turn %d failed: %s", turn+1, err.GetErrorString())
			}
			if turn == 0 {
				bound = served
				continue
			}
			if served != bound {
				t.Fatalf("turn %d was served by %s, but turn 1 bound %s", turn+1, served, bound)
			}
			if !strings.Contains(routingLogs(ctx), "Session stays on "+string(bound)+"/m") {
				t.Fatalf("turn %d should report the session keeping its binding first:\n%s", turn+1, routingLogs(ctx))
			}
		}
	})

	t.Run("RR-29 targets without fallbacks are rolled every turn", func(t *testing.T) {
		u := newScenarioUpstream(t)
		client := scenarioClient(t, scenarioAccount(u, keys), &scenarioRouter{route: rulePick(0.5)}, newMockKVStore())
		seen := map[schemas.ModelProvider]bool{}
		dropped := false
		// Twenty turns on one provider happens about twice in a million runs.
		for range 20 {
			ctx := sessionCtx("one")
			served, err := scenarioChat(client, ctx, "", "m")
			if err != nil {
				t.Fatalf("turn failed: %s", err.GetErrorString())
			}
			seen[served] = true
			dropped = dropped || strings.Contains(routingLogs(ctx), "which this request cannot use")
		}
		if len(seen) != 2 {
			t.Fatalf("a one-entry chain cannot be held by a session, yet 20 turns only reached %v", seen)
		}
		if !dropped {
			t.Fatal("a turn whose roll differed from the binding should report dropping it")
		}
	})
}

// With a fixed configuration and a session, identical requests take identical routes: the same
// provider and the same key every time, and from turn 2 on the same routing trail (plan row IX-21).
func TestScenarioIdenticalRequestsTakeIdenticalRoutes(t *testing.T) {
	u := newScenarioUpstream(t)
	client := scenarioClient(t, scenarioAccount(u, map[schemas.ModelProvider][]schemas.Key{
		provA: {scenarioKey("a1", 1), scenarioKey("a2", 1), scenarioKey("a3", 1)},
		provB: {scenarioKey("b1", 1)},
	}), &scenarioRouter{route: fixedRoute(schemas.Fallback{Provider: provA, Model: "m"}, schemas.Fallback{Provider: provB, Model: "m"})}, newMockKVStore())
	var trail string
	for turn := range 100 {
		ctx := sessionCtx("s")
		served, err := scenarioChat(client, ctx, "", "m")
		requireServed(t, served, err, provA)
		switch logs := routingLogs(ctx); {
		case turn == 1:
			trail = logs
		case turn > 1 && logs != trail:
			t.Fatalf("turn %d's routing trail differs from turn 2's:\n%s\n--- turn 2 ---\n%s", turn+1, logs, trail)
		}
	}
	used := 0
	for _, token := range []string{"sk-a1", "sk-a2", "sk-a3"} {
		switch u.count(token) {
		case 0:
		case 100:
			used++
		default:
			t.Fatalf("%s served %d of 100 identical requests; one key should serve them all", token, u.count(token))
		}
	}
	if used != 1 {
		t.Fatalf("%d keys served the session, want exactly one", used)
	}
}

// A caller's key pin applies to the attempt on the provider the caller named and to nothing after
// it: a pinned key's transient failure is retried on the pin and then falls back to a free pick, a
// fallback to another model of the same provider picks a key of its own, and a pin naming another
// provider's key fails key selection on the named provider with no upstream call, and is not carried
// to that provider's fallback (plan rows KH-03, KH-06, KH-07, KH-08; one subtest each, KH-07 in two
// parts). A bare model's pin is tried on the provider routing put first, which is never changed for
// it (KH-08).
func TestScenarioCallerPinStaysOffFallbacks(t *testing.T) {
	// The Key-ID header base: A{a1,a2,a3} and B{b1,b2}, every key at the same weight.
	keys := map[schemas.ModelProvider][]schemas.Key{
		provA: {scenarioKey("a1", 1), scenarioKey("a2", 1), scenarioKey("a3", 1)},
		provB: {scenarioKey("b1", 1), scenarioKey("b2", 1)},
	}
	t.Run("KH-06 a model fallback on the same provider picks a key of its own", func(t *testing.T) {
		u := newScenarioUpstream(t)
		client := scenarioClient(t, scenarioAccount(u, keys), nil, nil)
		u.answer("sk-a2|m", http.StatusInternalServerError)
		for range 10 {
			served, err := scenarioChat(client, pinCtx("", "a2"), provA, "m", schemas.Fallback{Provider: provA, Model: "m2"})
			requireServed(t, served, err, provA)
		}
		requireHits(t, u, map[string]int{"sk-a2|m": 30, "sk-a1|m": 0, "sk-a3|m": 0})
		if got := u.count("sk-a1|m2") + u.count("sk-a2|m2") + u.count("sk-a3|m2"); got != 10 {
			t.Fatalf("the m2 fallback ran %d times, want once per request", got)
		}
		// A carried pin would send all ten to a2; a free pick does so once in about 59,000 runs.
		if u.count("sk-a2|m2") == 10 {
			t.Fatal("every m2 fallback ran on a2, the caller's pin; the fallback should pick freely among a1 to a3")
		}
	})
	// The row sends 10 requests; 20 are sent so that "b1 and b2 both seen" fails by chance only about
	// twice in a million runs rather than once in 512.
	t.Run("KH-03 a pinned key's transient failure falls back to a free pick on B", func(t *testing.T) {
		u := newScenarioUpstream(t)
		client := scenarioClient(t, scenarioAccount(u, keys), nil, nil)
		u.answer("sk-a2", http.StatusInternalServerError)
		for range 20 {
			info, err := scenarioChatInfo(client, pinCtx("", "a2"), provA, "m", schemas.Fallback{Provider: provB, Model: "m"})
			requireServed(t, info.Provider, err, provB)
			if !info.IsFallback || info.PrimaryProvider == nil || *info.PrimaryProvider != provA {
				t.Fatalf("B should serve as the fallback of A, routing info %+v", info)
			}
		}
		requireHits(t, u, map[string]int{"sk-a2": 60, "sk-a1": 0, "sk-a3": 0})
		if u.count("sk-b1") == 0 || u.count("sk-b2") == 0 {
			t.Fatalf("the fallback should pick freely on B, b1=%d b2=%d", u.count("sk-b1"), u.count("sk-b2"))
		}
	})
	t.Run("KH-07 a pin on another provider's key, with no fallbacks, is refused on the named provider", func(t *testing.T) {
		u := newScenarioUpstream(t)
		client := scenarioClient(t, scenarioAccount(u, keys), nil, nil)
		_, err := scenarioChat(client, pinCtx("", "b1"), provA, "m")
		requireStatus(t, err, http.StatusBadRequest, "")
		if !strings.Contains(err.GetErrorString(), "no supported key found with id") {
			t.Fatalf("the refusal should say no key with the pinned id was found: %s", err.GetErrorString())
		}
		requireHits(t, u, map[string]int{"sk-a1": 0, "sk-a2": 0, "sk-a3": 0, "sk-b1": 0, "sk-b2": 0})
	})
	t.Run("KH-07 a pin on another provider's key is not carried to that provider's fallback", func(t *testing.T) {
		u := newScenarioUpstream(t)
		client := scenarioClient(t, scenarioAccount(u, keys), nil, nil)
		for range 20 {
			served, err := scenarioChat(client, pinCtx("", "b1"), provA, "m", schemas.Fallback{Provider: provB, Model: "m"})
			requireServed(t, served, err, provB)
		}
		requireHits(t, u, map[string]int{"sk-a1": 0, "sk-a2": 0, "sk-a3": 0})
		// A carried pin would send all twenty to b1; a free pick does so about once in a million runs.
		if u.count("sk-b2") == 0 {
			t.Fatal("every B fallback ran on b1, the caller's pin; the fallback should pick freely")
		}
	})
	// A pin is tried on the first attempt only, on whatever provider routing put first: Bifrost never
	// moves the pinned key's provider forward. Routing chose A for a bare model with B as its fallback;
	// the caller's pin on b1 fails key selection on A with no upstream call, and B runs as a fallback,
	// without the pin.
	t.Run("KH-08 routing's choice of provider stands against a pin on another provider's key", func(t *testing.T) {
		u := newScenarioUpstream(t)
		router := &scenarioRouter{}
		router.setRoute(fixedRoute(schemas.Fallback{Provider: provA, Model: "m"}, schemas.Fallback{Provider: provB, Model: "m"}))
		client := scenarioClient(t, scenarioAccount(u, keys), router, nil)
		for range 20 {
			info, err := scenarioChatInfo(client, pinCtx("", "b1"), "", "m")
			if err != nil {
				t.Fatalf("request failed: %s", err.GetErrorString())
			}
			if info.Provider != provB || !info.IsFallback {
				t.Fatalf("served by %s (fallback %v), want B as the fallback", info.Provider, info.IsFallback)
			}
		}
		requireHits(t, u, map[string]int{"sk-a1": 0, "sk-a2": 0, "sk-a3": 0})
		// A carried pin would send all twenty to b1; a free pick does so about once in a million runs.
		if u.count("sk-b2") == 0 {
			t.Fatal("every B fallback ran on b1, the caller's pin; the fallback should pick freely")
		}
	})
}

// directKeyAccount registers A{a1,a2} at uA and B{b1} at uB, the direct-key base, so what each
// provider received can be read on its own upstream.
func directKeyAccount(uA, uB *scenarioUpstream) *MockAccount {
	account := NewMockAccount()
	addScenarioProvider(account, uA, provA, []schemas.Key{scenarioKey("a1", 1), scenarioKey("a2", 1)})
	addScenarioProvider(account, uB, provB, []schemas.Key{scenarioKey("b1", 1)})
	return account
}

// A caller's direct key is used on the first provider of the chain, retries included, and on nothing
// after it: a fallback to another provider, or to another model of the same provider, runs on that
// provider's configured keys. With a bare model the first provider is whatever routing picks, so the
// caller's key can reach a provider it is not for (plan rows DK-01, DK-05, DK-06, DK-07; one subtest
// each).
func TestScenarioDirectKeyGoesOnlyToTheFirstProvider(t *testing.T) {
	directCtx := func() *schemas.BifrostContext {
		ctx := sessionCtx("")
		ctx.SetValue(schemas.BifrostContextKeyDirectKey, schemas.Key{ID: "header-provided", Name: "header-provided", Value: *schemas.NewSecretVar("sk-caller"), Weight: 1})
		return ctx
	}
	keys := map[schemas.ModelProvider][]schemas.Key{
		provA: {scenarioKey("a1", 1), scenarioKey("a2", 1)},
		provB: {scenarioKey("b1", 1)},
	}

	t.Run("DK-01 served on the caller's key", func(t *testing.T) {
		u := newScenarioUpstream(t)
		client := scenarioClient(t, scenarioAccount(u, keys), nil, nil)
		for range 5 {
			info, err := scenarioChatInfo(client, directCtx(), provA, "m")
			requireServed(t, info.Provider, err, provA)
			if info.Key != "header-provided" {
				t.Fatalf("routing info should name the caller's key, got %q", info.Key)
			}
		}
		requireHits(t, u, map[string]int{"sk-caller": 5, "sk-a1": 0, "sk-a2": 0})
	})
	t.Run("DK-05 a provider fallback runs on its own keys", func(t *testing.T) {
		uA, uB := newScenarioUpstream(t), newScenarioUpstream(t)
		client := scenarioClient(t, directKeyAccount(uA, uB), nil, nil)
		uA.answer("sk-caller", http.StatusInternalServerError)
		served, err := scenarioChat(client, directCtx(), provA, "m", schemas.Fallback{Provider: provB, Model: "m"})
		requireServed(t, served, err, provB)
		requireHits(t, uA, map[string]int{"sk-caller": 3, "sk-a1": 0, "sk-a2": 0})
		requireHits(t, uB, map[string]int{"sk-caller": 0, "sk-b1": 1})
	})
	t.Run("DK-06 a model fallback on the same provider runs on the pool", func(t *testing.T) {
		u := newScenarioUpstream(t)
		client := scenarioClient(t, scenarioAccount(u, keys), nil, nil)
		u.answer("sk-caller", http.StatusUnauthorized)
		served, err := scenarioChat(client, directCtx(), provA, "m", schemas.Fallback{Provider: provA, Model: "m2"})
		requireServed(t, served, err, provA)
		requireHits(t, u, map[string]int{"sk-caller|m": 1, "sk-caller|m2": 0})
		if u.count("sk-a1|m2")+u.count("sk-a2|m2") != 1 {
			t.Fatalf("the model fallback should run once on a pool key, a1=%d a2=%d", u.count("sk-a1|m2"), u.count("sk-a2|m2"))
		}
	})
	t.Run("DK-07 with a bare model the caller's key goes to whichever provider routing picks", func(t *testing.T) {
		uA, uB := newScenarioUpstream(t), newScenarioUpstream(t)
		// The caller's key works on A only; B refuses it.
		uB.answer("sk-caller", http.StatusUnauthorized)
		// vk1 A=1, B=1: either provider is picked, the other rides as its fallback.
		router := &scenarioRouter{route: func() (schemas.Fallback, []schemas.Fallback) {
			a, b := schemas.Fallback{Provider: provA, Model: "m"}, schemas.Fallback{Provider: provB, Model: "m"}
			if rand.IntN(2) == 0 {
				a, b = b, a
			}
			return a, []schemas.Fallback{b}
		}}
		client := scenarioClient(t, directKeyAccount(uA, uB), router, nil)
		const n = 40
		for range n {
			if _, err := scenarioChat(client, directCtx(), "", "m"); err != nil {
				t.Fatalf("request failed: %s", err.GetErrorString())
			}
		}
		toB := uB.count("sk-caller")
		if got := uA.count("sk-caller") + toB; got != n {
			t.Fatalf("the caller's key reached a first provider %d times, want %d", got, n)
		}
		if toB == 0 {
			t.Fatal("routing never put B first in 40 requests; the caller's key should have reached it")
		}
		if got := uA.count("sk-a1") + uA.count("sk-a2"); got != toB {
			t.Fatalf("each request B refused should be served by A on a pool key: %d, want %d", got, toB)
		}
		requireHits(t, uB, map[string]int{"sk-b1": 0})
	})
}

// A session's key is used for every retry, so a rate limit does not rotate to a sibling; only the
// fallback provider moves the session, and A's key binding is dropped. The same request without a
// session rotates to a sibling on A (plan row IX-19).
func TestScenarioBoundKeyOnARateLimitDoesNotRotate(t *testing.T) {
	u := newScenarioUpstream(t)
	kv := newMockKVStore()
	// a2 and a3 have weight 0: a free pick always lands on a1, a rotation on one of them.
	client := scenarioClient(t, scenarioAccount(u, map[schemas.ModelProvider][]schemas.Key{
		provA: {scenarioKey("a1", 1), scenarioKey("a2", 0), scenarioKey("a3", 0)},
		provB: {scenarioKey("b1", 1)},
	}), &scenarioRouter{route: fixedRoute(schemas.Fallback{Provider: provA, Model: "m"}, schemas.Fallback{Provider: provB, Model: "m"})}, kv)

	served, err := scenarioChat(client, sessionCtx("s"), "", "m")
	requireServed(t, served, err, provA)

	u.answer("sk-a1", http.StatusTooManyRequests)
	u.clearHits()
	served, err = scenarioChat(client, sessionCtx("s"), "", "m")
	requireServed(t, served, err, provB)
	requireHits(t, u, map[string]int{"sk-a1": 3, "sk-a2": 0, "sk-a3": 0, "sk-b1": 1})
	if entry := kv.data[SessionStateKey(sessionCtx("s"), SessionStateKindRoute, "", "m")]; entry.value != "prov-b/m" {
		t.Fatalf("the session should move to the fallback that served, got %+v", entry)
	}
	if _, bound := kv.data[SessionStateKey(sessionCtx("s"), SessionStateKindKey, string(provA), "m")]; bound {
		t.Fatal("the key binding the turn followed into a failure survived")
	}

	// Without a session the same rate limit rotates to a sibling on A.
	u.clearHits()
	served, err = scenarioChat(client, sessionCtx(""), "", "m")
	requireServed(t, served, err, provA)
	if u.count("sk-a2")+u.count("sk-a3") != 1 || u.count("sk-b1") != 0 {
		t.Fatalf("a request without a session should rotate on A: a2=%d a3=%d b1=%d", u.count("sk-a2"), u.count("sk-a3"), u.count("sk-b1"))
	}
}

// A key bound to the session that starts answering 429, with no fallbacks: the retry policy runs on
// the bound key, never its siblings, the turn returns the 429 and drops the key binding with a trail
// line saying so, and the next turn picks a key normally and binds the one that serves (plan row
// KS-04).
func TestScenarioBoundKeyRateLimitedWithNoFallbacks(t *testing.T) {
	u := newScenarioUpstream(t)
	kv := newMockKVStore()
	client := scenarioClient(t, scenarioAccount(u, map[schemas.ModelProvider][]schemas.Key{
		provA: {scenarioKey("a1", 1), scenarioKey("a2", 1), scenarioKey("a3", 1)},
	}), nil, kv)
	bindSession(t, kv, "s", SessionStateKindKey, provA, "m", "a1")
	u.answer("sk-a1", http.StatusTooManyRequests)

	ctx := sessionCtx("s")
	_, err := scenarioChat(client, ctx, provA, "m")
	requireStatus(t, err, http.StatusTooManyRequests, "")
	requireHits(t, u, map[string]int{"sk-a1": 3, "sk-a2": 0, "sk-a3": 0})
	requireSessionState(t, kv, "s", SessionStateKindKey, provA, "m", "")
	if !strings.Contains(routingLogs(ctx), "The key this session followed for prov-a/m failed") {
		t.Fatalf("the turn should report dropping the key binding it followed:\n%s", routingLogs(ctx))
	}

	// a1 still answers 429; the normal pick rotates off it when it lands there, and binds what serves.
	u.clearHits()
	served, err := scenarioChat(client, sessionCtx("s"), provA, "m")
	requireServed(t, served, err, provA)
	bound, _ := sessionState(kv, "s", SessionStateKindKey, provA, "m")
	if bound == "" || bound == "a1" || u.count("sk-"+bound) != 1 {
		t.Fatalf("the session should bind the key that served, holds %q (a1=%d a2=%d a3=%d)", bound, u.count("sk-a1"), u.count("sk-a2"), u.count("sk-a3"))
	}
}

// Before a session has a key, a transient error is retried on the same key and never rotates: a key
// that recovers within the retries serves on the third attempt and binds, and one that does not fails
// the turn with nothing bound, though healthy siblings sit beside it (plan row KS-03; one subtest per
// case). a2 and a3 weigh 0 so that a1 is picked first, as the row sets up.
func TestScenarioTransientErrorStaysOnItsKey(t *testing.T) {
	keys := map[schemas.ModelProvider][]schemas.Key{provA: {scenarioKey("a1", 1), scenarioKey("a2", 0), scenarioKey("a3", 0)}}
	t.Run("(a) a1 recovers on the third attempt", func(t *testing.T) {
		u := newScenarioUpstream(t)
		kv := newMockKVStore()
		client := scenarioClient(t, scenarioAccount(u, keys), nil, kv)
		u.answerFirst("sk-a1", http.StatusInternalServerError, 2)
		served, err := scenarioChat(client, sessionCtx("s"), provA, "m")
		requireServed(t, served, err, provA)
		requireHits(t, u, map[string]int{"sk-a1": 3, "sk-a2": 0, "sk-a3": 0})
		requireSessionState(t, kv, "s", SessionStateKindKey, provA, "m", "a1")
	})
	t.Run("(b) a1 keeps failing", func(t *testing.T) {
		u := newScenarioUpstream(t)
		kv := newMockKVStore()
		client := scenarioClient(t, scenarioAccount(u, keys), nil, kv)
		u.answer("sk-a1", http.StatusInternalServerError)
		_, err := scenarioChat(client, sessionCtx("s"), provA, "m")
		requireStatus(t, err, http.StatusInternalServerError, "")
		requireHits(t, u, map[string]int{"sk-a1": 3, "sk-a2": 0, "sk-a3": 0})
		requireSessionState(t, kv, "s", SessionStateKindKey, provA, "m", "")
	})
}

// When several fallbacks fail before one serves, the session binds the one that served, at fallback
// index 2, and the next turn's chain starts there with the rule's order behind it, [C, A, B]: a turn
// on which C fails is served by A at fallback index 1 with B never reached (plan row PS-04).
func TestScenarioSessionBindsTheFallbackThatServed(t *testing.T) {
	u := newScenarioUpstream(t)
	kv := newMockKVStore()
	client := scenarioClient(t, scenarioAccount(u, map[schemas.ModelProvider][]schemas.Key{
		provA: {scenarioKey("a1", 1)}, provB: {scenarioKey("b1", 1)}, provC: {scenarioKey("c1", 1)},
	}), &scenarioRouter{route: fixedRoute(schemas.Fallback{Provider: provA, Model: "m"}, schemas.Fallback{Provider: provB, Model: "m"}, schemas.Fallback{Provider: provC, Model: "m"})}, kv)
	u.answer("sk-a1", http.StatusInternalServerError)
	u.answer("sk-b1", http.StatusInternalServerError)

	ctx := sessionCtx("s")
	served, err := scenarioChat(client, ctx, "", "m")
	requireServed(t, served, err, provC)
	if index, _ := ctx.Value(schemas.BifrostContextKeyFallbackIndex).(int); index != 2 {
		t.Fatalf("C should serve as fallback 2, served at index %d", index)
	}
	requireHits(t, u, map[string]int{"sk-a1": 3, "sk-b1": 3, "sk-c1": 1})
	requireSessionState(t, kv, "s", SessionStateKindRoute, "", "m", "prov-c/m")

	u.clearHits()
	ctx = sessionCtx("s")
	served, err = scenarioChat(client, ctx, "", "m")
	requireServed(t, served, err, provC)
	requireHits(t, u, map[string]int{"sk-a1": 0, "sk-b1": 0, "sk-c1": 1})
	if logs := routingLogs(ctx); !strings.Contains(logs, "Session stays on prov-c/m for m; routing proposed prov-a/m") {
		t.Fatalf("turn 2 should put the bound C ahead of the rule's A:\n%s", logs)
	}

	// The rest of the chain keeps the rule's order behind C, [A, B]: with C failing and A and B healed,
	// A serves as fallback 1 and B is never reached.
	u.answer("sk-c1", http.StatusInternalServerError)
	u.heal("sk-a1")
	u.heal("sk-b1")
	u.clearHits()
	ctx = sessionCtx("s")
	served, err = scenarioChat(client, ctx, "", "m")
	requireServed(t, served, err, provA)
	if index, _ := ctx.Value(schemas.BifrostContextKeyFallbackIndex).(int); index != 1 {
		t.Fatalf("A should serve as fallback 1 behind the bound C, served at index %d", index)
	}
	requireHits(t, u, map[string]int{"sk-c1": 3, "sk-a1": 1, "sk-b1": 0})
}

// Editing the rule while a session is bound: the session keeps its provider while the edited rule
// still offers it, and rebinds when the rule no longer does (plan row DC-06).
func TestScenarioEditedRuleAndABoundSession(t *testing.T) {
	u := newScenarioUpstream(t)
	kv := newMockKVStore()
	router := &scenarioRouter{route: fixedRoute(schemas.Fallback{Provider: provA, Model: "m"}, schemas.Fallback{Provider: provB, Model: "m"})}
	client := scenarioClient(t, scenarioAccount(u, map[schemas.ModelProvider][]schemas.Key{
		provA: {scenarioKey("a1", 1)}, provB: {scenarioKey("b1", 1)}, provC: {scenarioKey("c1", 1)},
	}), router, kv)
	served, err := scenarioChat(client, sessionCtx("s"), "", "m")
	requireServed(t, served, err, provA)

	// (a) The rule now targets B, with A as its fallback: for two turns the session stays on A, and the
	// binding is kept.
	router.setRoute(fixedRoute(schemas.Fallback{Provider: provB, Model: "m"}, schemas.Fallback{Provider: provA, Model: "m"}))
	for range 2 {
		served, err = scenarioChat(client, sessionCtx("s"), "", "m")
		requireServed(t, served, err, provA)
		requireSessionState(t, kv, "s", SessionStateKindRoute, "", "m", "prov-a/m")
	}

	// (b) The rule targets C with B as its fallback, so it no longer offers A: the binding is dropped,
	// C serves and rebinds it, and the second turn stays on C.
	router.setRoute(fixedRoute(schemas.Fallback{Provider: provC, Model: "m"}, schemas.Fallback{Provider: provB, Model: "m"}))
	for range 2 {
		served, err = scenarioChat(client, sessionCtx("s"), "", "m")
		requireServed(t, served, err, provC)
		requireSessionState(t, kv, "s", SessionStateKindRoute, "", "m", "prov-c/m")
	}
}

// A rule target pinned to a1, with a fallback pinned to b1, over fifty turns of one session: every
// turn is served by A on a1, a2, a3 and B are never used, the first turn binds the session's route
// to A/m and its key on A to a1, and every later turn's trail says the session agrees with the rule
// (plan row EK-01).
func TestScenarioPinnedRuleHoldsItsKeyForFiftyTurns(t *testing.T) {
	u := newScenarioUpstream(t)
	kv := newMockKVStore()
	client := scenarioClient(t, pinnedRuleAccount(u), &scenarioRouter{route: pinnedRule()}, kv)
	for turn := 1; turn <= 50; turn++ {
		ctx := sessionCtx("s")
		info, err := scenarioChatInfo(client, ctx, "", "m")
		requireServed(t, info.Provider, err, provA)
		if info.IsFallback || info.Key != "a1" {
			t.Fatalf("turn %d should be served by A on a1 as the primary, routing info %+v", turn, info)
		}
		if turn == 1 {
			requireSessionState(t, kv, "s", SessionStateKindRoute, "", "m", "prov-a/m")
			requireSessionState(t, kv, "s", SessionStateKindKey, provA, "m", "a1")
			continue
		}
		if logs := routingLogs(ctx); !strings.Contains(logs, "Session stays on prov-a/m for m, which routing also proposed") {
			t.Fatalf("turn %d should report the session agreeing with the rule:\n%s", turn, logs)
		}
	}
	requireHits(t, u, map[string]int{"sk-a1": 50, "sk-a2": 0, "sk-a3": 0, "sk-b1": 0, "sk-b2": 0})
}

// The caller's direct key beats the rule's pin: a healthy direct key serves on A with a1 never
// used, binding the route but no key; a direct key answering 500 is retried on itself, then the
// fallback runs on b1 (the direct key does not travel), and a fallback that served without the
// caller's key binds no route (plan row EK-10).
func TestScenarioDirectKeyBeatsTheRulesPin(t *testing.T) {
	u := newScenarioUpstream(t)
	kv := newMockKVStore()
	client := scenarioClient(t, pinnedRuleAccount(u), &scenarioRouter{route: pinnedRule()}, kv)

	info, err := scenarioChatInfo(client, directKeyCtx("healthy"), "", "m")
	requireServed(t, info.Provider, err, provA)
	if info.Key != "header-provided" {
		t.Fatalf("A should serve on the caller's key, routing info %+v", info)
	}
	requireHits(t, u, map[string]int{"sk-caller": 1, "sk-a1": 0, "sk-a2": 0, "sk-a3": 0, "sk-b1": 0})
	requireSessionState(t, kv, "healthy", SessionStateKindRoute, "", "m", "prov-a/m")
	requireSessionState(t, kv, "healthy", SessionStateKindKey, provA, "m", "")

	u.answer("sk-caller", http.StatusInternalServerError)
	u.clearHits()
	info, err = scenarioChatInfo(client, directKeyCtx("failing"), "", "m")
	requireServed(t, info.Provider, err, provB)
	if !info.IsFallback || info.Key != "b1" {
		t.Fatalf("B should serve on its pinned b1 as the fallback, routing info %+v", info)
	}
	requireHits(t, u, map[string]int{"sk-caller": 3, "sk-a1": 0, "sk-a2": 0, "sk-a3": 0, "sk-b1": 1, "sk-b2": 0})
	requireSessionState(t, kv, "failing", SessionStateKindRoute, "", "m", "")
}

// The rule's fallback pinned to a disabled key: a1 answers 500 and is retried on itself, B's attempt
// fails key selection without reaching the upstream, no further fallback exists, and the request
// returns A's error, the primary's. The session had followed its binding to A, so the binding is
// dropped (plan row EK-16).
func TestScenarioPinnedFallbackKeyDisabled(t *testing.T) {
	u := newScenarioUpstream(t)
	kv := newMockKVStore()
	account := pinnedRuleAccount(u)
	b1 := scenarioKey("b1", 1)
	b1.Enabled = schemas.Ptr(false)
	account.SetKeysForProvider(provB, []schemas.Key{b1, scenarioKey("b2", 1)})
	client := scenarioClient(t, account, &scenarioRouter{route: pinnedRule()}, kv)

	served, err := scenarioChat(client, sessionCtx("s"), "", "m")
	requireServed(t, served, err, provA)
	requireSessionState(t, kv, "s", SessionStateKindRoute, "", "m", "prov-a/m")

	u.answer("sk-a1", http.StatusInternalServerError)
	u.clearHits()
	ctx := sessionCtx("s")
	info, err := scenarioChatInfo(client, ctx, "", "m")
	requireStatus(t, err, http.StatusInternalServerError, "")
	if info.Provider != provA {
		t.Fatalf("the error should be A's, the primary's, routing info %+v", info)
	}
	requireHits(t, u, map[string]int{"sk-a1": 3, "sk-a2": 0, "sk-a3": 0, "sk-b1": 0, "sk-b2": 0})
	logs := routingLogs(ctx)
	for _, want := range []string{"Trying fallback 1/1: prov-b/m", "Fallback 1/1 pinned to provider key b1", "All 1 fallback(s) exhausted; returning primary error"} {
		if !strings.Contains(logs, want) {
			t.Fatalf("the trail should show B's attempt on its pinned key failing (%q):\n%s", want, logs)
		}
	}
	requireSessionState(t, kv, "s", SessionStateKindRoute, "", "m", "")
	if !strings.Contains(logs, "The provider this session followed for m failed") {
		t.Fatalf("the trail should report dropping the followed binding:\n%s", logs)
	}
}

// streamTurn sends one streamed chat turn and drains it, returning what the stream carried and the
// routing info of the attempt that answered.
func streamTurn(t *testing.T, client *Bifrost, ctx *schemas.BifrostContext) (content string, errs []string, info schemas.RoutingInfo) {
	t.Helper()
	stream, err := client.ChatCompletionStreamRequest(ctx, scenarioRequest("", "m", nil))
	if err != nil {
		t.Fatalf("the stream did not start: %s", err.GetErrorString())
	}
	var builder strings.Builder
	for chunk := range stream {
		if chunk.BifrostError != nil {
			if chunk.BifrostError.Error != nil {
				errs = append(errs, chunk.BifrostError.Error.Message)
			}
			continue
		}
		if chunk.BifrostChatResponse == nil {
			continue
		}
		info = chunk.BifrostChatResponse.ExtraFields.RoutingInfo
		for _, choice := range chunk.BifrostChatResponse.Choices {
			if choice.ChatStreamResponseChoice != nil && choice.ChatStreamResponseChoice.Delta != nil && choice.ChatStreamResponseChoice.Delta.Content != nil {
				builder.WriteString(*choice.ChatStreamResponseChoice.Delta.Content)
			}
		}
	}
	return builder.String(), errs, info
}

// Streams under the pinned rule. (a) a1 answers 500 before any chunk: it is retried on itself, then
// b1 serves the whole stream, the session binds B/m and b1, and the next streamed turn starts on
// B/b1 with A untouched. (b) a1 fails after its first chunk: nothing falls back, and the error
// reaches the caller after the content already sent (plan row EK-19).
func TestScenarioPinnedRuleOnStreams(t *testing.T) {
	t.Run("(a) a 500 before the first chunk falls back to b1", func(t *testing.T) {
		u := newScenarioUpstream(t)
		kv := newMockKVStore()
		client := scenarioClient(t, pinnedRuleAccount(u), &scenarioRouter{route: pinnedRule()}, kv)
		u.answer("sk-a1", http.StatusInternalServerError)

		content, errs, info := streamTurn(t, client, sessionCtx("s"))
		if len(errs) > 0 || content != "ok" {
			t.Fatalf("the rescued stream should carry the fallback's whole answer, content %q errors %v", content, errs)
		}
		if info.Provider != provB || info.Key != "b1" || !info.IsFallback {
			t.Fatalf("B should serve the stream on b1 as the fallback, routing info %+v", info)
		}
		requireHits(t, u, map[string]int{"sk-a1": 3, "sk-a2": 0, "sk-a3": 0, "sk-b1": 1, "sk-b2": 0})
		requireSessionState(t, kv, "s", SessionStateKindRoute, "", "m", "prov-b/m")
		requireSessionState(t, kv, "s", SessionStateKindKey, provB, "m", "b1")

		u.clearHits()
		content, errs, info = streamTurn(t, client, sessionCtx("s"))
		if len(errs) > 0 || content != "ok" {
			t.Fatalf("the second streamed turn should complete, content %q errors %v", content, errs)
		}
		if info.Provider != provB || info.Key != "b1" || info.IsFallback {
			t.Fatalf("the second turn should start on B/b1 as the primary, routing info %+v", info)
		}
		requireHits(t, u, map[string]int{"sk-a1": 0, "sk-b1": 1, "sk-b2": 0})
	})
	t.Run("(b) a failure after the first chunk reaches the caller", func(t *testing.T) {
		u := newScenarioUpstream(t)
		kv := newMockKVStore()
		client := scenarioClient(t, pinnedRuleAccount(u), &scenarioRouter{route: pinnedRule()}, kv)
		u.reply("sk-a1", scenarioReply{midStream: true})

		content, errs, _ := streamTurn(t, client, sessionCtx("s"))
		if content != "partial" {
			t.Fatalf("the caller should get A's partial content, got %q", content)
		}
		if len(errs) == 0 {
			t.Fatal("the failure after content never reached the caller")
		}
		requireHits(t, u, map[string]int{"sk-a1": 1, "sk-a2": 0, "sk-a3": 0, "sk-b1": 0, "sk-b2": 0})
	})
}

// providerRulePlugin stands in for a routing rule matching provider == A: a request that names A
// keeps A, pinned to a1, with B pinned to b1 as its fallback, as the routing plugin sets them for a
// matched rule.
type providerRulePlugin struct{}

// GetName implements schemas.LLMPlugin.
func (providerRulePlugin) GetName() string { return "provider-rule" }

// Cleanup implements schemas.LLMPlugin.
func (providerRulePlugin) Cleanup() error { return nil }

// PreRequestHook applies the rule to a request that named A.
func (providerRulePlugin) PreRequestHook(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) error {
	if provider, _, _ := req.GetRequestFields(); provider != provA {
		return nil
	}
	req.SetFallbacks([]schemas.Fallback{{Provider: provB, Model: "m", KeyID: "b1"}})
	ctx.SetValue(schemas.BifrostContextKeyRoutingPinnedAPIKeyID, "a1")
	return nil
}

// PreLLMHook implements schemas.LLMPlugin.
func (providerRulePlugin) PreLLMHook(_ *schemas.BifrostContext, req *schemas.BifrostRequest) (*schemas.BifrostRequest, *schemas.LLMPluginShortCircuit, error) {
	return req, nil, nil
}

// PostLLMHook implements schemas.LLMPlugin.
func (providerRulePlugin) PostLLMHook(_ *schemas.BifrostContext, resp *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError, error) {
	return resp, bifrostErr, nil
}

// A provider-prefixed request against a rule matching that provider: each turn retries a1 on its
// 500 three times and falls back to b1, the caller named A so no route binding is written, and the
// second turn starts at A again (plan row EK-20).
func TestScenarioProviderPrefixedRequestUnderThePinnedRule(t *testing.T) {
	u := newScenarioUpstream(t)
	kv := newMockKVStore()
	account := pinnedRuleAccount(u)
	client, initErr := Init(context.Background(), schemas.BifrostConfig{Account: account, Logger: NewDefaultLogger(schemas.LogLevelError), SessionAffinity: storeAffinity(kv), LLMPlugins: []schemas.LLMPlugin{providerRulePlugin{}}})
	if initErr != nil {
		t.Fatalf("Init: %v", initErr)
	}
	t.Cleanup(client.Shutdown)
	u.answer("sk-a1", http.StatusInternalServerError)
	for turn := 1; turn <= 2; turn++ {
		u.clearHits()
		info, err := scenarioChatInfo(client, sessionCtx("s"), provA, "m")
		requireServed(t, info.Provider, err, provB)
		if !info.IsFallback || info.Key != "b1" {
			t.Fatalf("turn %d should be served by B on b1 as the fallback, routing info %+v", turn, info)
		}
		requireHits(t, u, map[string]int{"sk-a1": 3, "sk-a2": 0, "sk-a3": 0, "sk-b1": 1, "sk-b2": 0})
		requireSessionState(t, kv, "s", SessionStateKindRoute, "", "m", "")
	}
}

// A caller's pin does not rebind the session's key: unpinned turns bind a1, a turn pinned to a2 is
// served on a2 and leaves the binding on a1, and with the weights moved so a free pick would land on
// a3 the next unpinned turn is back on a1 (plan row KH-12).
func TestScenarioCallerPinLeavesTheSessionsKey(t *testing.T) {
	u := newScenarioUpstream(t)
	kv := newMockKVStore()
	account := scenarioAccount(u, map[schemas.ModelProvider][]schemas.Key{provA: {scenarioKey("a1", 1), scenarioKey("a2", 0), scenarioKey("a3", 0)}})
	client := scenarioClient(t, account, nil, kv)
	for range 2 {
		served, err := scenarioChat(client, sessionCtx("s"), provA, "m")
		requireServed(t, served, err, provA)
	}
	requireSessionState(t, kv, "s", SessionStateKindKey, provA, "m", "a1")

	u.clearHits()
	info, err := scenarioChatInfo(client, pinCtx("s", "a2"), provA, "m")
	requireServed(t, info.Provider, err, provA)
	if info.Key != "a2" {
		t.Fatalf("the pinned turn should be served on a2, routing info %+v", info)
	}
	requireHits(t, u, map[string]int{"sk-a1": 0, "sk-a2": 1, "sk-a3": 0})
	requireSessionState(t, kv, "s", SessionStateKindKey, provA, "m", "a1")

	// From here a free pick lands on a3; only the binding keeps the session on a1.
	account.SetKeysForProvider(provA, []schemas.Key{scenarioKey("a1", 0), scenarioKey("a2", 0), scenarioKey("a3", 1)})
	u.clearHits()
	ctx := sessionCtx("s")
	served, err := scenarioChat(client, ctx, provA, "m")
	requireServed(t, served, err, provA)
	requireHits(t, u, map[string]int{"sk-a1": 1, "sk-a2": 0, "sk-a3": 0})
	if !strings.Contains(routingLogs(ctx), "Session reused key a1 for prov-a/m") {
		t.Fatalf("the unpinned turn should reuse the session's a1:\n%s", routingLogs(ctx))
	}
}

// A session bound to B, the rule's primary, and a caller pin on a2, a key of A, the rule's fallback:
// the session keeps B first, the pin fails key selection on B with no upstream call, A serves as the
// fallback on a free pick without the pin, and the session drops B and rebinds to A and the key that
// served (plan row KH-14).
func TestScenarioCallerPinOnTheFallbacksKeyUnderABoundSession(t *testing.T) {
	u := newScenarioUpstream(t)
	kv := newMockKVStore()
	// a2 weighs 0, so a free pick on A never lands on it; only a carried pin would.
	client := scenarioClient(t, scenarioAccount(u, map[schemas.ModelProvider][]schemas.Key{
		provA: {scenarioKey("a1", 1), scenarioKey("a2", 0), scenarioKey("a3", 1)},
		provB: {scenarioKey("b1", 1), scenarioKey("b2", 1)},
	}), &scenarioRouter{route: chainOf(provB, provA)}, kv)
	served, err := scenarioChat(client, sessionCtx("s"), "", "m")
	requireServed(t, served, err, provB)
	requireSessionState(t, kv, "s", SessionStateKindRoute, "", "m", "prov-b/m")

	u.clearHits()
	ctx := pinCtx("s", "a2")
	info, err := scenarioChatInfo(client, ctx, "", "m")
	requireServed(t, info.Provider, err, provA)
	if !info.IsFallback || info.PrimaryProvider == nil || *info.PrimaryProvider != provB || info.Key == "a2" {
		t.Fatalf("A should serve as B's fallback on a free pick, not the caller's a2; routing info %+v", info)
	}
	if !strings.Contains(routingLogs(ctx), "Session stays on prov-b/m") {
		t.Fatalf("the session should keep B first:\n%s", routingLogs(ctx))
	}
	requireHits(t, u, map[string]int{"sk-b1": 0, "sk-b2": 0, "sk-a2": 0, "sk-" + info.Key: 1})
	requireSessionState(t, kv, "s", SessionStateKindRoute, "", "m", "prov-a/m")
	requireSessionState(t, kv, "s", SessionStateKindKey, provA, "m", info.Key)
}

// A session that followed its route binding to A, then sends the caller's key, which A refuses: each
// turn tries the key on A once, B serves on b1 without the caller's key, the binding the first turn
// followed is dropped, nothing is bound, and the second turn starts on A again (plan row DK-09).
func TestScenarioDirectKeyRescuedByTheFallbackDropsTheBinding(t *testing.T) {
	uA, uB := newScenarioUpstream(t), newScenarioUpstream(t)
	kv := newMockKVStore()
	client := scenarioClient(t, directKeyAccount(uA, uB), &scenarioRouter{route: chainOf(provA, provB)}, kv)
	served, err := scenarioChat(client, sessionCtx("s"), "", "m")
	requireServed(t, served, err, provA)
	requireSessionState(t, kv, "s", SessionStateKindRoute, "", "m", "prov-a/m")

	uA.answer("sk-caller", http.StatusUnauthorized)
	for turn := 1; turn <= 2; turn++ {
		uA.clearHits()
		uB.clearHits()
		ctx := directKeyCtx("s")
		info, err := scenarioChatInfo(client, ctx, "", "m")
		requireServed(t, info.Provider, err, provB)
		if !info.IsFallback || info.Key != "b1" {
			t.Fatalf("turn %d should be served by B on b1 as the fallback, routing info %+v", turn, info)
		}
		requireHits(t, uA, map[string]int{"sk-caller": 1, "sk-a1": 0, "sk-a2": 0})
		requireHits(t, uB, map[string]int{"sk-caller": 0, "sk-b1": 1})
		requireSessionState(t, kv, "s", SessionStateKindRoute, "", "m", "")
		if !strings.Contains(routingLogs(ctx), "without the caller's own key") {
			t.Fatalf("turn %d should say the fallback served without the caller's key:\n%s", turn, routingLogs(ctx))
		}
	}
}

// Key-level routing scenarios from the routing test plan: pinned keys (a rule's pin, the caller's
// x-bf-api-key-id, a direct key), key stickiness within a provider, and what each failure class does
// to the retry and fallback loops. They run on the scenario upstream, account and router above. Each
// test names the plan rows it covers.

// failureReplies are OpenAI-shaped answers for the failure classes the upstream's default bodies do
// not produce, keyed by the plan's name for each.
var failureReplies = map[string]scenarioReply{
	"402 quota":        {status: http.StatusPaymentRequired, body: `{"error":{"message":"You exceeded your current quota, please check your plan and billing details.","type":"insufficient_quota","code":"insufficient_quota"}}`},
	"429 quota":        {status: http.StatusTooManyRequests, body: `{"error":{"message":"You exceeded your current quota, please check your plan and billing details.","type":"insufficient_quota","code":"insufficient_quota"}}`},
	"404 model":        {status: http.StatusNotFound, body: "{\"error\":{\"message\":\"The model `m` does not exist or you do not have access to it.\",\"type\":\"invalid_request_error\",\"code\":\"model_not_found\"}}"},
	"410 retired":      {status: http.StatusGone, body: `{"error":{"message":"The model has been deprecated and is no longer available.","type":"invalid_request_error","code":"model_deprecated"}}`},
	"403 region":       {status: http.StatusForbidden, body: `{"error":{"message":"Country, region, or territory not supported","type":"request_forbidden","code":"unsupported_country_region_territory"}}`},
	"400 caller fault": {status: http.StatusBadRequest, body: `{"error":{"message":"Invalid value for 'temperature': must be at most 2.","type":"invalid_request_error","param":"temperature","code":"invalid_value"}}`},
}

// setMaxRetries sets a provider's max_retries in the account, as an operator editing its network
// config would; a running client picks the change up on UpdateProvider.
func setMaxRetries(account *MockAccount, provider schemas.ModelProvider, n int) {
	account.mu.Lock()
	defer account.mu.Unlock()
	account.configs[provider].NetworkConfig.MaxRetries = n
}

// sessionState reads one of a session's bindings: its route for model (provider "") or its key on
// provider for model.
func sessionState(kv SessionAffinityStore, session, kind string, provider schemas.ModelProvider, model string) (string, bool) {
	return SessionStateString(kv, SessionStateKey(sessionCtx(session), kind, string(provider), model))
}

// bindSession writes one of a session's bindings directly, as earlier turns would have left it.
func bindSession(t *testing.T, kv SessionAffinityStore, session, kind string, provider schemas.ModelProvider, model, value string) {
	t.Helper()
	kv.PutWithTTL(SessionStateKey(sessionCtx(session), kind, string(provider), model), value, time.Hour)
}

// requireSessionState fails the test unless the binding holds want, or is absent when want is "".
func requireSessionState(t *testing.T, kv SessionAffinityStore, session, kind string, provider schemas.ModelProvider, model, want string) {
	t.Helper()
	got, found := sessionState(kv, session, kind, provider, model)
	if want == "" && found {
		t.Fatalf("the session's %s binding for %s/%s should be gone, holds %q", kind, provider, model, got)
	}
	if want != "" && got != want {
		t.Fatalf("the session's %s binding for %s/%s holds %q, want %q", kind, provider, model, got, want)
	}
}

// pinCtx is a context for session (none when empty) whose caller pins keyID with x-bf-api-key-id.
func pinCtx(session, keyID string) *schemas.BifrostContext {
	ctx := sessionCtx(session)
	ctx.SetValue(schemas.BifrostContextKeyAPIKeyID, keyID)
	return ctx
}

// directKeyCtx is a context for session (none when empty) that carries the caller's own key, whose
// value the upstream sees as the token "sk-caller".
func directKeyCtx(session string) *schemas.BifrostContext {
	ctx := sessionCtx(session)
	ctx.SetValue(schemas.BifrostContextKeyDirectKey, schemas.Key{ID: "header-provided", Name: "header-provided", Value: *schemas.NewSecretVar("sk-caller"), Weight: 1})
	return ctx
}

// routingLogs joins the routing engine log messages a request left on ctx, for substring checks.
func routingLogs(ctx *schemas.BifrostContext) string {
	var lines []string
	for _, entry := range ctx.GetRoutingEngineLogs() {
		lines = append(lines, entry.Engine+": "+entry.Message)
	}
	return strings.Join(lines, "\n")
}

// trailKeys lists the key each upstream call of an attempt trail went to.
func trailKeys(trail []schemas.KeyAttemptRecord) []string {
	keys := make([]string, len(trail))
	for i, record := range trail {
		keys[i] = record.KeyID
	}
	return keys
}

// requireClass fails the test unless every record of the trail carries class.
func requireClass(t *testing.T, trail []schemas.KeyAttemptRecord, class schemas.FailureClass) {
	t.Helper()
	for i, record := range trail {
		if record.FailureClass != class {
			t.Fatalf("attempt %d on %s was classed %q, want %q (trail %+v)", i, record.KeyID, record.FailureClass, class, trail)
		}
	}
}

// requireStatus fails the test unless the request failed with status, and, when errType is given,
// with that error type.
func requireStatus(t *testing.T, err *schemas.BifrostError, status int, errType string) {
	t.Helper()
	if err == nil {
		t.Fatalf("the request was served, want a %d", status)
	}
	if err.StatusCode == nil || *err.StatusCode != status {
		t.Fatalf("the request failed with status %v (%s), want %d", err.StatusCode, err.GetErrorString(), status)
	}
	if errType != "" && (err.Error == nil || err.Error.Type == nil || *err.Error.Type != errType) {
		t.Fatalf("the request failed with %q, want type %q", err.GetErrorString(), errType)
	}
}

// A rule target pinned to one key sends every request to that key, with healthy siblings beside it
// (plan row RR-07).
func TestScenarioRulePinnedKeyIsTheOnlyKeyUsed(t *testing.T) {
	u := newScenarioUpstream(t)
	client := scenarioClient(t, pinnedRuleAccount(u), &scenarioRouter{route: fixedRoute(schemas.Fallback{Provider: provA, Model: "m", KeyID: "a2"})}, nil)
	for range 30 {
		served, err := scenarioChat(client, sessionCtx(""), "", "m")
		requireServed(t, served, err, provA)
	}
	requireHits(t, u, map[string]int{"sk-a1": 0, "sk-a2": 30, "sk-a3": 0})
}

// pinBackoff is the initial retry backoff the transient pinned-key cases run with, long enough that
// a retry sent without waiting for it cannot pass for one that did.
const pinBackoff = 40 * time.Millisecond

// requireBackoff fails the test unless each retry in arrivals came after the backoff core owes it:
// retry n waits initial×2^(n-1) less at most 20% jitter.
func requireBackoff(t *testing.T, arrivals []time.Time, initial time.Duration) {
	t.Helper()
	for n := 1; n < len(arrivals); n++ {
		floor := time.Duration(float64(initial*time.Duration(1<<(n-1))) * 0.8)
		if gap := arrivals[n].Sub(arrivals[n-1]); gap < floor {
			t.Fatalf("retry %d came %s after the attempt before it, want at least the %s backoff", n, gap, floor)
		}
	}
}

// A pinned key, whether a rule's target pinned it or the caller sent x-bf-api-key-id, has nothing
// behind it: a transient error and a rate limit are retried on the pin and returned, and a rejected
// key is tried once. Within the retry budget that rejection becomes 502 upstream_credentials_exhausted;
// with no retries it is the provider's own 401. The transient retries wait out the backoff between
// attempts (plan rows RR-08, RR-09, RR-10 for the rule's pin and KH-02, KH-05, KH-04 for the
// caller's; one subtest per row and case, named after the row).
func TestScenarioPinnedKeyFailuresStayOnThePin(t *testing.T) {
	type pinSource struct {
		name  string
		route func() (schemas.Fallback, []schemas.Fallback)
		ctx   func() *schemas.BifrostContext
		named schemas.ModelProvider
		rows  []string // the plan row of each case below, in order
	}
	sources := []pinSource{
		{name: "rule pin", route: fixedRoute(schemas.Fallback{Provider: provA, Model: "m", KeyID: "a2"}), ctx: func() *schemas.BifrostContext { return sessionCtx("") }, rows: []string{"RR-08", "RR-09", "RR-10", "RR-10"}},
		{name: "caller pin", ctx: func() *schemas.BifrostContext { return pinCtx("", "a2") }, named: provA, rows: []string{"KH-02", "KH-05", "KH-04", "KH-04"}},
	}
	for _, source := range sources {
		for i, tc := range []struct {
			name       string
			reply      scenarioReply
			maxRetries int
			hits       int
			status     int
			errType    string
			class      schemas.FailureClass
		}{
			{name: "transient 500", reply: scenarioReply{status: http.StatusInternalServerError, body: `{"error":{"message":"The server had an error","type":"server_error"}}`}, maxRetries: 2, hits: 3, status: 500, class: schemas.FailureClassTransient},
			{name: "rate limit 429", reply: scenarioReply{status: http.StatusTooManyRequests, body: `{"error":{"message":"Rate limit reached for requests","type":"requests","code":"rate_limit_exceeded"}}`, header: map[string]string{"Retry-After": "7"}}, maxRetries: 2, hits: 3, status: 429, class: schemas.FailureClassRateLimit},
			{name: "rejected 401 within the budget", reply: scenarioReply{status: http.StatusUnauthorized, body: `{"error":{"message":"Incorrect API key provided","type":"invalid_request_error","code":"invalid_api_key"}}`}, maxRetries: 2, hits: 1, status: 502, errType: "upstream_credentials_exhausted", class: schemas.FailureClassCredential},
			{name: "rejected 401 with no retries", reply: scenarioReply{status: http.StatusUnauthorized, body: `{"error":{"message":"Incorrect API key provided","type":"invalid_request_error","code":"invalid_api_key"}}`}, maxRetries: 0, hits: 1, status: 401, class: schemas.FailureClassCredential},
		} {
			t.Run(source.rows[i]+" "+source.name+"/"+tc.name, func(t *testing.T) {
				u := newScenarioUpstream(t)
				account := pinnedRuleAccount(u)
				setMaxRetries(account, provA, tc.maxRetries)
				if tc.class == schemas.FailureClassTransient {
					// A backoff long enough to measure: retry n waits initial×2^(n-1), give or take 20%.
					account.configs[provA].NetworkConfig.RetryBackoffInitial = pinBackoff
					account.configs[provA].NetworkConfig.RetryBackoffMax = time.Second
				}
				router := &scenarioRouter{route: source.route}
				client := scenarioClient(t, account, router, nil)
				u.reply("sk-a2", tc.reply)

				_, err := scenarioChat(client, source.ctx(), source.named, "m")
				requireStatus(t, err, tc.status, tc.errType)
				requireHits(t, u, map[string]int{"sk-a1": 0, "sk-a2": tc.hits, "sk-a3": 0, "sk-b1": 0, "sk-b2": 0})
				if tc.class == schemas.FailureClassTransient {
					requireBackoff(t, u.arrivalsOf("sk-a2"), pinBackoff)
				}
				attempts := router.takeAttempts()
				if len(attempts) != 1 {
					t.Fatalf("recorded %d provider attempts, want 1", len(attempts))
				}
				if keys := trailKeys(attempts[0].trail); len(keys) != tc.hits || strings.Count(strings.Join(keys, ","), "a2") != tc.hits {
					t.Fatalf("attempt trail %v, want a2 ×%d", keys, tc.hits)
				}
				requireClass(t, attempts[0].trail, tc.class)
				if tc.reply.header != nil {
					if err.ExtraFields.RetryAfter != 7000 {
						t.Fatalf("the 429 came back with retry hint %dms, want the provider's 7000ms", err.ExtraFields.RetryAfter)
					}
				}
			})
		}
	}
}

// A rule's key pin takes the primary attempt over from the caller's x-bf-api-key-id, and with a rule
// pin present the caller's pin does not hold the chain still: a session the rule's fallback served
// starts there, whatever key the caller pins (plan row EK-09).
func TestScenarioRulePinBeatsTheCallersKeyPin(t *testing.T) {
	u := newScenarioUpstream(t)
	kv := newMockKVStore()
	client := scenarioClient(t, pinnedRuleAccount(u), &scenarioRouter{route: pinnedRule()}, kv)
	for range 5 {
		served, err := scenarioChat(client, pinCtx("s", "a2"), "", "m")
		requireServed(t, served, err, provA)
	}
	requireHits(t, u, map[string]int{"sk-a1": 5, "sk-a2": 0, "sk-a3": 0})

	// a1 fails once: the rule's fallback serves on its own pin, and the session moves to it.
	u.answer("sk-a1", http.StatusInternalServerError)
	u.clearHits()
	served, err := scenarioChat(client, pinCtx("s", "a2"), "", "m")
	requireServed(t, served, err, provB)
	requireHits(t, u, map[string]int{"sk-a1": 3, "sk-a2": 0, "sk-b1": 1})
	requireSessionState(t, kv, "s", SessionStateKindRoute, "", "m", "prov-b/m")

	// a1 is healthy again, and the caller still pins a2, a key of the rule's target. The session
	// still starts on B: only a caller pin with no rule pin beside it keeps the target first.
	u.heal("sk-a1")
	u.clearHits()
	served, err = scenarioChat(client, pinCtx("s", "a2"), "", "m")
	requireServed(t, served, err, provB)
	requireHits(t, u, map[string]int{"sk-a1": 0, "sk-a2": 0, "sk-b1": 1})
}

// A request on the caller's own key stays on that key whatever it answers: a transient error and a
// rate limit are retried on it and returned, and the pool is never touched. Sent with
// x-bf-api-key-id as well, the direct key still wins (plan rows DK-03, DK-04, DK-13).
func TestScenarioDirectKeyFailuresStayOnTheCallersKey(t *testing.T) {
	keys := map[schemas.ModelProvider][]schemas.Key{provA: {scenarioKey("a1", 1), scenarioKey("a2", 1)}}
	t.Run("transient 500", func(t *testing.T) {
		u := newScenarioUpstream(t)
		client := scenarioClient(t, scenarioAccount(u, keys), nil, nil)
		u.answer("sk-caller", http.StatusInternalServerError)
		_, err := scenarioChat(client, directKeyCtx(""), provA, "m")
		requireStatus(t, err, 500, "")
		requireHits(t, u, map[string]int{"sk-caller": 3, "sk-a1": 0, "sk-a2": 0})
	})
	t.Run("rate limit 429", func(t *testing.T) {
		u := newScenarioUpstream(t)
		client := scenarioClient(t, scenarioAccount(u, keys), nil, nil)
		u.answer("sk-caller", http.StatusTooManyRequests)
		_, err := scenarioChat(client, directKeyCtx(""), provA, "m")
		requireStatus(t, err, 429, "")
		requireHits(t, u, map[string]int{"sk-caller": 3, "sk-a1": 0, "sk-a2": 0})
	})
	t.Run("with x-bf-api-key-id", func(t *testing.T) {
		u := newScenarioUpstream(t)
		client := scenarioClient(t, scenarioAccount(u, keys), nil, nil)
		ctx := directKeyCtx("")
		ctx.SetValue(schemas.BifrostContextKeyAPIKeyID, "a2")
		served, err := scenarioChat(client, ctx, provA, "m")
		requireServed(t, served, err, provA)
		requireHits(t, u, map[string]int{"sk-caller": 1, "sk-a1": 0, "sk-a2": 0})
	})
}

// A direct-key turn neither reads nor writes the session's key binding on its provider: the turn
// after it is back on the bound key, though a free pick would now land elsewhere (plan row DK-10).
func TestScenarioDirectKeyLeavesTheSessionsKeyBinding(t *testing.T) {
	u := newScenarioUpstream(t)
	kv := newMockKVStore()
	account := scenarioAccount(u, map[schemas.ModelProvider][]schemas.Key{provA: {scenarioKey("a1", 0), scenarioKey("a2", 1)}})
	client := scenarioClient(t, account, nil, kv)
	served, err := scenarioChat(client, sessionCtx("s"), provA, "m")
	requireServed(t, served, err, provA)
	requireSessionState(t, kv, "s", SessionStateKindKey, provA, "m", "a2")

	// From here a free pick lands on a1; only the binding keeps the session on a2.
	account.SetKeysForProvider(provA, []schemas.Key{scenarioKey("a1", 1), scenarioKey("a2", 0)})
	u.clearHits()
	ctx := directKeyCtx("s")
	served, err = scenarioChat(client, ctx, provA, "m")
	requireServed(t, served, err, provA)
	requireHits(t, u, map[string]int{"sk-caller": 1, "sk-a1": 0, "sk-a2": 0})
	if logs := routingLogs(ctx); strings.Contains(logs, "Session reused key") || strings.Contains(logs, "no longer eligible") {
		t.Fatalf("the direct-key turn consulted the session's key binding:\n%s", logs)
	}
	requireSessionState(t, kv, "s", SessionStateKindKey, provA, "m", "a2")

	served, err = scenarioChat(client, sessionCtx("s"), provA, "m")
	requireServed(t, served, err, provA)
	requireHits(t, u, map[string]int{"sk-a1": 0, "sk-a2": 1})
}

// A bare turn served on the caller's key by the primary binds the session's route but no key, so the
// next turn without a direct key starts on the same provider and picks a pool key normally, with no
// stale key binding to drop (plan row DK-08).
func TestScenarioDirectKeyServedTurnBindsTheRouteOnly(t *testing.T) {
	u := newScenarioUpstream(t)
	kv := newMockKVStore()
	client := scenarioClient(t, scenarioAccount(u, map[schemas.ModelProvider][]schemas.Key{
		provA: {scenarioKey("a1", 1), scenarioKey("a2", 1)},
		provB: {scenarioKey("b1", 1), scenarioKey("b2", 1)},
	}), &scenarioRouter{route: func() (schemas.Fallback, []schemas.Fallback) {
		a, b := schemas.Fallback{Provider: provA, Model: "m"}, schemas.Fallback{Provider: provB, Model: "m"}
		if rand.IntN(2) == 0 {
			a, b = b, a
		}
		return a, []schemas.Fallback{b}
	}}, kv)
	for i := range 10 {
		session := fmt.Sprintf("s-%d", i)
		first, err := scenarioChat(client, directKeyCtx(session), "", "m")
		if err != nil {
			t.Fatalf("direct-key turn failed: %s", err.GetErrorString())
		}
		requireSessionState(t, kv, session, SessionStateKindRoute, "", "m", string(first)+"/m")
		requireSessionState(t, kv, session, SessionStateKindKey, first, "m", "")

		ctx := sessionCtx(session)
		served, err := scenarioChat(client, ctx, "", "m")
		requireServed(t, served, err, first)
		if logs := routingLogs(ctx); strings.Contains(logs, "no longer eligible") {
			t.Fatalf("the turn after the direct-key turn found a stale key binding:\n%s", logs)
		}
		if bound, found := sessionState(kv, session, SessionStateKindKey, first, "m"); !found || bound == "header-provided" {
			t.Fatalf("the pool turn should bind a pool key, got %q", bound)
		}
	}
}

// A session's key refused for good, by any permanent per-key class, is tried once; the attempt is
// granted back, a sibling serves, and the session rebinds to it. At max_retries 0 the sibling's
// attempt can only be the granted one, so the grant is shown there as well as within a retry budget
// (plan row KS-06).
func TestScenarioSessionKeyRefusedForGoodRebinds(t *testing.T) {
	for _, name := range []string{"404 model", "429 quota", "410 retired", "403 region"} {
		for _, maxRetries := range []int{0, 2} {
			t.Run(fmt.Sprintf("%s at max_retries %d", name, maxRetries), func(t *testing.T) {
				u := newScenarioUpstream(t)
				kv := newMockKVStore()
				router := &scenarioRouter{}
				account := pinnedRuleAccount(u)
				setMaxRetries(account, provA, maxRetries)
				client := scenarioClient(t, account, router, kv)
				bindSession(t, kv, "s", SessionStateKindKey, provA, "m", "a1")
				u.reply("sk-a1", failureReplies[name])

				served, err := scenarioChat(client, sessionCtx("s"), provA, "m")
				requireServed(t, served, err, provA)
				keys := trailKeys(router.takeAttempts()[0].trail)
				if len(keys) != 2 || keys[0] != "a1" || keys[1] == "a1" {
					t.Fatalf("attempt trail %v, want a1 once and then a sibling", keys)
				}
				requireHits(t, u, map[string]int{"sk-a1": 1, "sk-" + keys[1]: 1})
				requireSessionState(t, kv, "s", SessionStateKindKey, provA, "m", keys[1])
			})
		}
	}
}

// With max_retries 0 and a fresh session, a rate limit on the first pick is not retried, so a
// multi-key pool returns the 429 with no sibling tried and nothing bound; a refused key is walked
// past by the one granted attempt, a sibling serves, and the session binds the sibling. a2 and a3
// weigh 0 so the first pick is a1 (plan row KS-07; one subtest per case).
func TestScenarioZeroRetriesStillWalksDeadKeys(t *testing.T) {
	keys := map[schemas.ModelProvider][]schemas.Key{provA: {scenarioKey("a1", 1), scenarioKey("a2", 0), scenarioKey("a3", 0)}}
	setup := func(t *testing.T) (*scenarioUpstream, *mockKVStore, *scenarioRouter, *Bifrost) {
		u := newScenarioUpstream(t)
		kv := newMockKVStore()
		router := &scenarioRouter{}
		account := scenarioAccount(u, keys)
		setMaxRetries(account, provA, 0)
		return u, kv, router, scenarioClient(t, account, router, kv)
	}
	t.Run("(a) a1 answers 429", func(t *testing.T) {
		u, kv, router, client := setup(t)
		u.answer("sk-a1", http.StatusTooManyRequests)
		_, err := scenarioChat(client, sessionCtx("s"), provA, "m")
		requireStatus(t, err, http.StatusTooManyRequests, "")
		requireHits(t, u, map[string]int{"sk-a1": 1, "sk-a2": 0, "sk-a3": 0})
		if keys := trailKeys(router.takeAttempts()[0].trail); len(keys) != 1 || keys[0] != "a1" {
			t.Fatalf("attempt trail %v, want a1 alone", keys)
		}
		requireSessionState(t, kv, "s", SessionStateKindKey, provA, "m", "")
	})
	t.Run("(b) a1 answers 401", func(t *testing.T) {
		u, kv, router, client := setup(t)
		u.answer("sk-a1", http.StatusUnauthorized)
		served, err := scenarioChat(client, sessionCtx("s"), provA, "m")
		requireServed(t, served, err, provA)
		keys := trailKeys(router.takeAttempts()[0].trail)
		if len(keys) != 2 || keys[0] != "a1" || keys[1] == "a1" {
			t.Fatalf("attempt trail %v, want a1 once and then a sibling", keys)
		}
		requireHits(t, u, map[string]int{"sk-a1": 1, "sk-" + keys[1]: 1})
		requireSessionState(t, kv, "s", SessionStateKindKey, provA, "m", keys[1])
	})
}

// Every key of A refuses the credential: each is tried exactly once, none twice, and nothing is
// bound. At max_retries 2 the three keys walked exceed the budget, so the provider's own 401 comes
// back; at max_retries 5 they fit within it, so the request ends as 502
// upstream_credentials_exhausted (plan row KS-08; one subtest per budget).
func TestScenarioEveryKeyRefusedIsTriedOnce(t *testing.T) {
	for _, tc := range []struct {
		maxRetries int
		status     int
		errType    string
	}{
		{maxRetries: 2, status: http.StatusUnauthorized},
		{maxRetries: 5, status: http.StatusBadGateway, errType: "upstream_credentials_exhausted"},
	} {
		t.Run(fmt.Sprintf("max_retries %d", tc.maxRetries), func(t *testing.T) {
			u := newScenarioUpstream(t)
			kv := newMockKVStore()
			router := &scenarioRouter{}
			account := pinnedRuleAccount(u)
			setMaxRetries(account, provA, tc.maxRetries)
			client := scenarioClient(t, account, router, kv)
			for _, token := range []string{"sk-a1", "sk-a2", "sk-a3"} {
				u.answer(token, http.StatusUnauthorized)
			}
			_, err := scenarioChat(client, sessionCtx("s"), provA, "m")
			requireStatus(t, err, tc.status, tc.errType)
			requireHits(t, u, map[string]int{"sk-a1": 1, "sk-a2": 1, "sk-a3": 1})
			if keys := trailKeys(router.takeAttempts()[0].trail); len(keys) != 3 {
				t.Fatalf("attempt trail %v, want each of the three keys once", keys)
			}
			requireSessionState(t, kv, "s", SessionStateKindKey, provA, "m", "")
			if n := len(kv.data); n != 0 {
				t.Fatalf("a request every key refused wrote %d session entries", n)
			}
		})
	}
}

// Before a session has a key, a rate limit on the first pick rotates to another key within the same
// request, and the session binds to the key that served, never the one that refused (plan row KS-02).
func TestScenarioRateLimitBeforeABindingRotates(t *testing.T) {
	u := newScenarioUpstream(t)
	kv := newMockKVStore()
	router := &scenarioRouter{}
	client := scenarioClient(t, pinnedRuleAccount(u), router, kv)
	u.answer("sk-a1", http.StatusTooManyRequests)
	rotated := false
	for i := 0; i < 200 && !rotated; i++ {
		session := fmt.Sprintf("s-%d", i)
		served, err := scenarioChat(client, sessionCtx(session), provA, "m")
		requireServed(t, served, err, provA)
		trail := router.takeAttempts()[0].trail
		bound, _ := sessionState(kv, session, SessionStateKindKey, provA, "m")
		if bound == "a1" || bound != trail[len(trail)-1].KeyID {
			t.Fatalf("the session bound %q; the key that served was %s", bound, trail[len(trail)-1].KeyID)
		}
		if trail[0].KeyID != "a1" {
			continue
		}
		rotated = true
		if len(trail) != 2 || trail[0].FailureClass != schemas.FailureClassRateLimit || !trail[0].TriggeredRotation || trail[1].KeyID == "a1" {
			t.Fatalf("a rate limit on the first pick should rotate once, trail %+v", trail)
		}
	}
	if !rotated {
		t.Fatal("no request's first pick landed on a1 in 200 tries")
	}
}

// A session's key that stops serving the model is dropped, and the sibling that serves becomes the
// binding (plan row KS-11).
func TestScenarioBoundKeyThatLeavesTheModelIsReplaced(t *testing.T) {
	u := newScenarioUpstream(t)
	kv := newMockKVStore()
	account := pinnedRuleAccount(u)
	client := scenarioClient(t, account, nil, kv)
	bindSession(t, kv, "s", SessionStateKindKey, provA, "m", "a1")
	a1 := scenarioKey("a1", 1)
	a1.Models = schemas.WhiteList{"m2"}
	account.SetKeysForProvider(provA, []schemas.Key{a1, scenarioKey("a2", 1), scenarioKey("a3", 1)})

	ctx := sessionCtx("s")
	served, err := scenarioChat(client, ctx, provA, "m")
	requireServed(t, served, err, provA)
	if !strings.Contains(routingLogs(ctx), "is no longer eligible") {
		t.Fatalf("the stale key binding should be reported:\n%s", routingLogs(ctx))
	}
	bound, _ := sessionState(kv, "s", SessionStateKindKey, provA, "m")
	if bound != "a2" && bound != "a3" {
		t.Fatalf("the session should rebind to the sibling that served, holds %q", bound)
	}
	requireHits(t, u, map[string]int{"sk-a1": 0, "sk-" + bound: 1})
}

// Keys a4 and a5 added to a provider after a session bound a1 leave the session on a1 for ten turns,
// while new sessions pick among all of them (plan row KS-12).
func TestScenarioKeysAddedDuringASession(t *testing.T) {
	u := newScenarioUpstream(t)
	kv := newMockKVStore()
	account := pinnedRuleAccount(u)
	client := scenarioClient(t, account, nil, kv)
	bindSession(t, kv, "s", SessionStateKindKey, provA, "m", "a1")
	bound := "a1"

	account.SetKeysForProvider(provA, []schemas.Key{scenarioKey("a1", 1), scenarioKey("a2", 1), scenarioKey("a3", 1), scenarioKey("a4", 1), scenarioKey("a5", 1)})
	u.clearHits()
	for range 10 {
		served, err := scenarioChat(client, sessionCtx("s"), provA, "m")
		requireServed(t, served, err, provA)
	}
	requireHits(t, u, map[string]int{"sk-" + bound: 10})
	requireSessionState(t, kv, "s", SessionStateKindKey, provA, "m", bound)

	// Thirty new sessions all missing the two new keys happens once in about five million runs.
	u.clearHits()
	for i := range 30 {
		served, err := scenarioChat(client, sessionCtx(fmt.Sprintf("new-%d", i)), provA, "m")
		requireServed(t, served, err, provA)
	}
	if u.count("sk-a4")+u.count("sk-a5") == 0 {
		t.Fatal("no new session used a key added during the first session")
	}
}

// A provider with one key has nothing to choose, so the session's key level is not consulted on its
// turns. Those turns still write a key binding to the one key, once (set if absent), and a later turn
// on the single key does not consult it, so it is never refreshed. Once a second key is added, the
// session stays on that first key, as KS-12 has a session stay on its key when keys are added (plan
// row KS-13).
func TestScenarioSingleKeyProviderSkipsTheKeyLevel(t *testing.T) {
	u := newScenarioUpstream(t)
	kv := newMockKVStore()
	account := scenarioAccount(u, map[schemas.ModelProvider][]schemas.Key{provC: {scenarioKey("c1", 1)}})
	client := scenarioClient(t, account, nil, kv)
	for range 3 {
		ctx := sessionCtx("s")
		served, err := scenarioChat(client, ctx, provC, "m")
		requireServed(t, served, err, provC)
		if logs := routingLogs(ctx); strings.Contains(logs, "Session reused key") || strings.Contains(logs, "no longer eligible") {
			t.Fatalf("a single-key provider consulted the session's key binding:\n%s", logs)
		}
	}

	if bound, found := sessionState(kv, "s", SessionStateKindKey, provC, "m"); !found || bound != "c1" {
		t.Fatalf("the single-key turns should bind the session to c1, got %q (found %v)", bound, found)
	}

	account.SetKeysForProvider(provC, []schemas.Key{scenarioKey("c1", 1), scenarioKey("c2", 1)})
	u.clearHits()
	for range 5 {
		served, err := scenarioChat(client, sessionCtx("s"), provC, "m")
		requireServed(t, served, err, provC)
	}
	if bound, found := sessionState(kv, "s", SessionStateKindKey, provC, "m"); !found || bound != "c1" {
		t.Fatalf("after c2 is added the session should still hold c1, got %q (found %v)", bound, found)
	}
	// A free pick would leave c1 for c2 at least once in five turns 31 times in 32.
	requireHits(t, u, map[string]int{"sk-c1": 5, "sk-c2": 0})
}

// A session's key removed from its provider is dropped on the next turn, and the session rebinds to
// the key that served, whether one key or several are left. Added back, the removed key does not
// take the session back: it stays on the key it rebound to, though a free pick would land on the
// returning key (plan row KS-22; one subtest per pool size).
func TestScenarioSessionKeyRemovedThenAddedBack(t *testing.T) {
	for _, tc := range []struct {
		name string
		left []string // the keys left once a2 is removed
	}{
		{"one key left", []string{"a1"}},
		{"two keys left", []string{"a1", "a3"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := newScenarioUpstream(t)
			kv := newMockKVStore()
			all := append([]string{"a2"}, tc.left...)
			keysOf := func(names []string, weightOf func(string) float64) []schemas.Key {
				keys := make([]schemas.Key, 0, len(names))
				for _, name := range names {
					keys = append(keys, scenarioKey(name, weightOf(name)))
				}
				return keys
			}
			even := func(string) float64 { return 1 }
			account := scenarioAccount(u, map[schemas.ModelProvider][]schemas.Key{provA: keysOf(all, even)})
			client := scenarioClient(t, account, nil, kv)
			bindSession(t, kv, "s", SessionStateKindKey, provA, "m", "a2")

			account.SetKeysForProvider(provA, keysOf(tc.left, even))
			ctx := sessionCtx("s")
			served, err := scenarioChat(client, ctx, provA, "m")
			requireServed(t, served, err, provA)
			if !strings.Contains(routingLogs(ctx), "no longer eligible") {
				t.Fatalf("the removed key's binding should be reported as dropped:\n%s", routingLogs(ctx))
			}
			rebound, _ := sessionState(kv, "s", SessionStateKindKey, provA, "m")
			if !slices.Contains(tc.left, rebound) {
				t.Fatalf("the session should rebind to a key left on the provider, holds %q", rebound)
			}

			// a2 returns as the only key with weight, so only the binding keeps a turn off it.
			account.SetKeysForProvider(provA, keysOf(all, func(name string) float64 {
				if name == "a2" {
					return 1
				}
				return 0
			}))
			u.clearHits()
			for range 5 {
				served, err := scenarioChat(client, sessionCtx("s"), provA, "m")
				requireServed(t, served, err, provA)
			}
			requireHits(t, u, map[string]int{"sk-" + rebound: 5, "sk-a2": 0})
			requireSessionState(t, kv, "s", SessionStateKindKey, provA, "m", rebound)
		})
	}
}

// batchOnlyA2 is a provider whose keys both serve chat, but only a2 is enabled for the batch and file
// APIs, so a batch or file pool holds a2 alone.
func batchOnlyA2() []schemas.Key {
	a2 := scenarioKey("a2", 1)
	a2.UseForBatchAPI = schemas.Ptr(true)
	return []schemas.Key{scenarioKey("a1", 1), a2}
}

// A one-key pool that does not hold the session's key leaves the binding alone when the pool says
// nothing about the session's own requests, each case on its own guard: a pool a second model
// narrowed, or a batch or file pool cut to its batch-enabled keys, where the bound key still serves
// the session's HTTP turns, and a realtime or WebSocket Responses pick, which never writes the
// session's bindings, though there the bound key is gone (plan rows KS-20 and KS-22).
func TestScenarioOneKeyPoolKeepsTheSessionKeyWhenItSaysNothing(t *testing.T) {
	for _, tc := range []struct {
		name        string
		requestType schemas.RequestType
		keys        func() []schemas.Key
		extraModels []string
	}{
		{
			name:        "a chat pool a second model narrowed",
			requestType: schemas.ChatCompletionRequest,
			keys: func() []schemas.Key {
				a1 := scenarioKey("a1", 1)
				a1.Models = schemas.WhiteList{"m"}
				return []schemas.Key{a1, scenarioKey("a2", 1)}
			},
			extraModels: []string{"m2"},
		},
		{
			name:        "a realtime pick",
			requestType: schemas.RealtimeRequest,
			keys:        func() []schemas.Key { return []schemas.Key{scenarioKey("a2", 1)} },
		},
		{
			name:        "a WebSocket Responses pick",
			requestType: schemas.WebSocketResponsesRequest,
			keys:        func() []schemas.Key { return []schemas.Key{scenarioKey("a2", 1)} },
		},
		{
			name:        "a batch pool of the one batch-enabled key",
			requestType: schemas.BatchCreateRequest,
			keys:        batchOnlyA2,
		},
		{
			name:        "a file pool of the one batch-enabled key",
			requestType: schemas.FileUploadRequest,
			keys:        batchOnlyA2,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := newScenarioUpstream(t)
			kv := newMockKVStore()
			client := scenarioClient(t, scenarioAccount(u, map[schemas.ModelProvider][]schemas.Key{provA: tc.keys()}), nil, kv)
			bindSession(t, kv, "s", SessionStateKindKey, provA, "m", "a1")

			ctx := sessionCtx("s")
			key, err := client.SelectKeyForProviderRequestType(ctx, tc.requestType, provA, "m", tc.extraModels...)
			if err != nil || key.ID != "a2" {
				t.Fatalf("the pick got %q (err %v), want a2, the one key in the pool", key.ID, err)
			}
			requireSessionState(t, kv, "s", SessionStateKindKey, provA, "m", "a1")
			if logs := routingLogs(ctx); strings.Contains(logs, "no longer eligible") {
				t.Fatalf("the pool should not judge the session's key:\n%s", logs)
			}
		})
	}
}

// A fallback picks its key without the session, so the key binding the session already held on the
// fallback's provider is replaced by the key that served there, and the binding the request followed
// on the failed primary is dropped (plan row KS-15).
func TestScenarioFallbackReplacesTheSessionsKeyOnItsProvider(t *testing.T) {
	u := newScenarioUpstream(t)
	kv := newMockKVStore()
	// b2 has weight 0, so a free pick on B lands on b1.
	client := scenarioClient(t, scenarioAccount(u, map[schemas.ModelProvider][]schemas.Key{
		provA: {scenarioKey("a1", 1), scenarioKey("a2", 1)},
		provB: {scenarioKey("b1", 1), scenarioKey("b2", 0)},
	}), &scenarioRouter{route: fixedRoute(schemas.Fallback{Provider: provA, Model: "m"}, schemas.Fallback{Provider: provB, Model: "m"})}, kv)
	bindSession(t, kv, "s", SessionStateKindRoute, "", "m", "prov-a/m")
	bindSession(t, kv, "s", SessionStateKindKey, provA, "m", "a1")
	bindSession(t, kv, "s", SessionStateKindKey, provB, "m", "b2")
	u.answer("sk-a1", http.StatusInternalServerError)

	served, err := scenarioChat(client, sessionCtx("s"), "", "m")
	requireServed(t, served, err, provB)
	requireHits(t, u, map[string]int{"sk-a1": 3, "sk-a2": 0, "sk-b1": 1, "sk-b2": 0})
	requireSessionState(t, kv, "s", SessionStateKindRoute, "", "m", "prov-b/m")
	requireSessionState(t, kv, "s", SessionStateKindKey, provB, "m", "b1")
	requireSessionState(t, kv, "s", SessionStateKindKey, provA, "m", "")
}

// Both levels of stickiness through a failover and back: the session follows the fallback that
// served, keeps the key it served on, and returns to the first provider on a fresh key when the
// fallback fails in turn (plan row KS-16).
func TestScenarioStickinessThroughAFailoverAndBack(t *testing.T) {
	u := newScenarioUpstream(t)
	kv := newMockKVStore()
	weighted := func() (schemas.Fallback, []schemas.Fallback) {
		a, b := schemas.Fallback{Provider: provA, Model: "m"}, schemas.Fallback{Provider: provB, Model: "m"}
		if rand.Float64() >= 1/1.5 {
			a, b = b, a
		}
		return a, []schemas.Fallback{b}
	}
	client := scenarioClient(t, pinnedRuleAccount(u), &scenarioRouter{route: weighted}, kv)
	bindSession(t, kv, "s", SessionStateKindRoute, "", "m", "prov-a/m")
	bindSession(t, kv, "s", SessionStateKindKey, provA, "m", "a2")
	turn := func() (schemas.ModelProvider, *schemas.BifrostError) {
		u.clearHits()
		return scenarioChat(client, sessionCtx("s"), "", "m")
	}

	served, err := turn()
	requireServed(t, served, err, provA)
	requireHits(t, u, map[string]int{"sk-a2": 1})

	// A=500: every key of A fails; the session's a2 is retried and never rotated.
	for _, token := range []string{"sk-a1", "sk-a2", "sk-a3"} {
		u.answer(token, http.StatusInternalServerError)
	}
	served, err = turn()
	requireServed(t, served, err, provB)
	requireHits(t, u, map[string]int{"sk-a2": 3, "sk-a1": 0, "sk-a3": 0})
	requireSessionState(t, kv, "s", SessionStateKindRoute, "", "m", "prov-b/m")
	requireSessionState(t, kv, "s", SessionStateKindKey, provA, "m", "")
	bKey, _ := sessionState(kv, "s", SessionStateKindKey, provB, "m")
	if bKey == "" || u.count("sk-"+bKey) != 1 {
		t.Fatalf("B's key binding %q should be the key that served", bKey)
	}

	served, err = turn()
	requireServed(t, served, err, provB)
	requireHits(t, u, map[string]int{"sk-" + bKey: 1, "sk-a2": 0})

	// Heal A and set B=500: every key of B fails; the session's B key is retried, then A serves.
	for _, token := range []string{"sk-a1", "sk-a2", "sk-a3"} {
		u.heal(token)
	}
	for _, token := range []string{"sk-b1", "sk-b2"} {
		u.answer(token, http.StatusInternalServerError)
	}
	served, err = turn()
	requireServed(t, served, err, provA)
	otherB := "b1"
	if bKey == "b1" {
		otherB = "b2"
	}
	requireHits(t, u, map[string]int{"sk-" + bKey: 3, "sk-" + otherB: 0})
	requireSessionState(t, kv, "s", SessionStateKindRoute, "", "m", "prov-a/m")
	aKey, _ := sessionState(kv, "s", SessionStateKindKey, provA, "m")
	if aKey == "" || u.count("sk-"+aKey) != 1 {
		t.Fatalf("A's key binding %q should be the key that served", aKey)
	}
}

// A rule target pinned to a key whose fallback is unpinned: the fallback serves on a key it picks
// freely, and both bindings follow it, so later turns start on the fallback and reuse that key
// (plan row EK-08).
func TestScenarioUnpinnedRuleFallbackKeepsItsKey(t *testing.T) {
	u := newScenarioUpstream(t)
	kv := newMockKVStore()
	client := scenarioClient(t, pinnedRuleAccount(u), &scenarioRouter{route: fixedRoute(schemas.Fallback{Provider: provA, Model: "m", KeyID: "a1"}, schemas.Fallback{Provider: provB, Model: "m"})}, kv)
	u.answer("sk-a1", http.StatusInternalServerError)

	served, err := scenarioChat(client, sessionCtx("s"), "", "m")
	requireServed(t, served, err, provB)
	requireHits(t, u, map[string]int{"sk-a1": 3, "sk-a2": 0, "sk-a3": 0})
	requireSessionState(t, kv, "s", SessionStateKindRoute, "", "m", "prov-b/m")
	bKey, _ := sessionState(kv, "s", SessionStateKindKey, provB, "m")
	if u.count("sk-"+bKey) != 1 {
		t.Fatalf("B's key binding %q should be the key that served", bKey)
	}

	for range 2 {
		u.clearHits()
		ctx := sessionCtx("s")
		served, err = scenarioChat(client, ctx, "", "m")
		requireServed(t, served, err, provB)
		requireHits(t, u, map[string]int{"sk-a1": 0, "sk-" + bKey: 1})
		if !strings.Contains(routingLogs(ctx), "Session reused key "+bKey+" for prov-b/m") {
			t.Fatalf("the turn should reuse the session's key on B:\n%s", routingLogs(ctx))
		}
	}
}

// The same rule without a session: A pinned to a2, which answers 500, and an unpinned fallback to B.
// Each of twenty requests retries a2 three times and is served by B, and with nothing to hold a key,
// B's weighted pick lands on both of its keys across the run (plan row RR-12). Twenty requests at
// equal weight all landing on one key happens about twice in a million runs.
func TestScenarioUnpinnedRuleFallbackSpreadsWithoutASession(t *testing.T) {
	u := newScenarioUpstream(t)
	client := scenarioClient(t, pinnedRuleAccount(u), &scenarioRouter{route: fixedRoute(schemas.Fallback{Provider: provA, Model: "m", KeyID: "a2"}, schemas.Fallback{Provider: provB, Model: "m"})}, nil)
	u.answer("sk-a2", http.StatusInternalServerError)
	for i := range 20 {
		info, err := scenarioChatInfo(client, sessionCtx(""), "", "m")
		requireServed(t, info.Provider, err, provB)
		if !info.IsFallback {
			t.Fatalf("request %d should be served by B as the fallback, routing info %+v", i+1, info)
		}
	}
	requireHits(t, u, map[string]int{"sk-a2": 60, "sk-a1": 0, "sk-a3": 0})
	if u.count("sk-b1") == 0 || u.count("sk-b2") == 0 || u.count("sk-b1")+u.count("sk-b2") != 20 {
		t.Fatalf("B should serve every request on a free pick across both keys, b1=%d b2=%d", u.count("sk-b1"), u.count("sk-b2"))
	}
}

// A session's key is read, never written, by the realtime and WebSocket Responses paths: HTTP turns
// bind a2, a realtime or WebSocket Responses key pick for the same session returns a2 though a free
// pick would land on a1, and the binding is unchanged afterwards, as the next HTTP turn's reuse of a2
// shows. A pick for a session with no binding writes nothing. When an HTTP turn moves the binding,
// the next realtime pick follows it (plan row KS-20).
func TestScenarioRealtimeReadsTheSessionKeyButNeverWritesIt(t *testing.T) {
	u := newScenarioUpstream(t)
	kv := newMockKVStore()
	account := scenarioAccount(u, map[schemas.ModelProvider][]schemas.Key{provA: {scenarioKey("a1", 0), scenarioKey("a2", 1), scenarioKey("a3", 0)}})
	client := scenarioClient(t, account, nil, kv)
	for range 2 {
		served, err := scenarioChat(client, sessionCtx("s"), provA, "m")
		requireServed(t, served, err, provA)
	}
	requireSessionState(t, kv, "s", SessionStateKindKey, provA, "m", "a2")

	// From here a free pick lands on a1; only the binding sends a pick to a2.
	account.SetKeysForProvider(provA, []schemas.Key{scenarioKey("a1", 1), scenarioKey("a2", 0), scenarioKey("a3", 0)})
	for _, requestType := range []schemas.RequestType{schemas.RealtimeRequest, schemas.WebSocketResponsesRequest} {
		key, err := client.SelectKeyForProviderRequestType(sessionCtx("s"), requestType, provA, "m")
		if err != nil || key.ID != "a2" {
			t.Fatalf("%s picked %q (err %v), want the session's a2", requestType, key.ID, err)
		}
		requireSessionState(t, kv, "s", SessionStateKindKey, provA, "m", "a2")
		before := len(kv.data)
		if key, err := client.SelectKeyForProviderRequestType(sessionCtx("fresh-"+string(requestType)), requestType, provA, "m"); err != nil || key.ID != "a1" {
			t.Fatalf("%s for a session with no binding picked %q (err %v), want the free pick a1", requestType, key.ID, err)
		}
		if after := len(kv.data); after != before {
			t.Fatalf("%s for a session with no binding wrote %d session entries", requestType, after-before)
		}
	}
	u.clearHits()
	ctx := sessionCtx("s")
	served, err := scenarioChat(client, ctx, provA, "m")
	requireServed(t, served, err, provA)
	requireHits(t, u, map[string]int{"sk-a2": 1, "sk-a1": 0})
	if !strings.Contains(routingLogs(ctx), "Session reused key a2 for prov-a/m") {
		t.Fatalf("the HTTP turn after the realtime picks should reuse a2:\n%s", routingLogs(ctx))
	}

	// An HTTP turn on which a2 is refused for good moves the binding to the sibling that serves; the
	// next realtime pick follows the new binding.
	u.answer("sk-a2", http.StatusUnauthorized)
	served, err = scenarioChat(client, sessionCtx("s"), provA, "m")
	requireServed(t, served, err, provA)
	moved, _ := sessionState(kv, "s", SessionStateKindKey, provA, "m")
	if moved == "" || moved == "a2" {
		t.Fatalf("the HTTP turn should move the binding off a2, holds %q", moved)
	}
	for _, requestType := range []schemas.RequestType{schemas.RealtimeRequest, schemas.WebSocketResponsesRequest} {
		if key, err := client.SelectKeyForProviderRequestType(sessionCtx("s"), requestType, provA, "m"); err != nil || key.ID != moved {
			t.Fatalf("%s after the switch picked %q (err %v), want the new binding %s", requestType, key.ID, err, moved)
		}
	}
	requireSessionState(t, kv, "s", SessionStateKindKey, provA, "m", moved)
}

// A direct key the provider refuses is the caller's own failure at every retry budget: with pool
// keys configured beside it, the provider's own 401 comes back from one attempt on the caller's key
// at max_retries 0, 1 and 3, never 502 upstream_credentials_exhausted, and no pool key is used
// (plan row DK-02; one subtest per budget).
func TestScenarioRefusedDirectKeyIsTheCallersOwn401(t *testing.T) {
	for _, maxRetries := range []int{0, 1, 3} {
		t.Run(fmt.Sprintf("max_retries %d", maxRetries), func(t *testing.T) {
			u := newScenarioUpstream(t)
			router := &scenarioRouter{}
			account := scenarioAccount(u, map[schemas.ModelProvider][]schemas.Key{provA: {scenarioKey("a1", 1), scenarioKey("a2", 1)}})
			setMaxRetries(account, provA, maxRetries)
			client := scenarioClient(t, account, router, nil)
			u.answer("sk-caller", http.StatusUnauthorized)
			_, err := scenarioChat(client, directKeyCtx(""), provA, "m")
			requireStatus(t, err, http.StatusUnauthorized, "")
			if err.Error == nil || !strings.Contains(err.Error.Message, "Incorrect API key") {
				t.Fatalf("the 401 should be the provider's own refusal, got %s", err.GetErrorString())
			}
			requireHits(t, u, map[string]int{"sk-caller": 1, "sk-a1": 0, "sk-a2": 0})
			if keys := trailKeys(router.takeAttempts()[0].trail); len(keys) != 1 {
				t.Fatalf("attempt trail %v, want the caller's key once", keys)
			}
		})
	}
}

// A session keeps one key binding per provider and model, so alternating two models of one provider
// keeps each on its own key (plan row KS-17). The session starts bound to a1 for m and to a2 for m2,
// so a binding shared across models would send one of them to the other's key.
func TestScenarioKeyBindingsArePerModel(t *testing.T) {
	u := newScenarioUpstream(t)
	kv := newMockKVStore()
	bindSession(t, kv, "s", SessionStateKindKey, provA, "m", "a1")
	bindSession(t, kv, "s", SessionStateKindKey, provA, "m2", "a2")
	client := scenarioClient(t, pinnedRuleAccount(u), nil, kv)
	for range 6 {
		for _, model := range []string{"m", "m2"} {
			served, err := scenarioChat(client, sessionCtx("s"), provA, model)
			requireServed(t, served, err, provA)
		}
	}
	requireHits(t, u, map[string]int{
		"sk-a1|m": 6, "sk-a2|m": 0, "sk-a3|m": 0,
		"sk-a2|m2": 6, "sk-a1|m2": 0, "sk-a3|m2": 0,
	})
	requireSessionState(t, kv, "s", SessionStateKindKey, provA, "m", "a1")
	requireSessionState(t, kv, "s", SessionStateKindKey, provA, "m2", "a2")
}

// A batch names its work once: an input file (or blob) or inline requests. No provider runs inline
// requests beside a file, so the mix is refused at the core entrypoint, which every route reaches
// (the /v1/batches handler, the OpenAI, Azure and GenAI SDK batch routes, and the Go SDK), before
// a provider is looked up. Each input on its own still passes this check.
func TestBatchCreateRequest_RejectsFileAndInlineRequestsTogether(t *testing.T) {
	blob := "eyJjdXN0b21faWQiOiAiYSJ9"
	inline := []schemas.BatchRequestItem{{CustomID: "a", Body: map[string]interface{}{"model": "gpt-4o-mini"}}}
	b := &Bifrost{}
	for name, req := range map[string]*schemas.BifrostBatchCreateRequest{
		"file and requests": {Provider: schemas.OpenAI, InputFileID: "file-abc", Requests: inline},
		"blob and requests": {Provider: schemas.OpenAI, InputBlob: &blob, Requests: inline},
	} {
		t.Run(name, func(t *testing.T) {
			resp, bifrostErr := b.BatchCreateRequest(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), req)
			if resp != nil || bifrostErr == nil {
				t.Fatalf("a batch naming a file and inline requests must be refused, got resp=%v err=%v", resp, bifrostErr)
			}
			if bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != 400 {
				t.Fatalf("the refusal must carry status 400, got %v (%s)", bifrostErr.StatusCode, bifrostErr.Error.Message)
			}
			if !strings.Contains(bifrostErr.Error.Message, "exclusive") {
				t.Fatalf("the refusal must say the inputs are exclusive, got %q", bifrostErr.Error.Message)
			}
		})
	}
}

// callerFaultBody is an OpenAI-shaped refusal of the request itself, the way Google answers a
// logprobs value outside its range: no key or provider is at fault, the request is.
const callerFaultBody = `{"error":{"message":"logprobs must be in the range [0, 20]","type":"invalid_request_error","param":"logprobs","code":"invalid_value"}}`

// TestScenarioInferredFallbacksStopOnCallerFault pins which primary failures run a fallback chain
// Bifrost inferred (the model-catalog resolver promoting every other provider that serves a bare
// model) rather than one the caller or a routing config named. A refusal of the request itself
// (a 400 with a provider error body) comes back to the caller instead of being answered by a
// provider nobody asked for; a failure another provider or key can get past (5xx, 429, a rejected
// key, a model this provider cannot reach) still falls back. A caller-named chain falls back on the
// same 400, as it always has. Both orchestrator loops are covered.
func TestScenarioInferredFallbacksStopOnCallerFault(t *testing.T) {
	notFound := `{"error":{"message":"The model m does not exist or you do not have access to it.","type":"invalid_request_error","code":"model_not_found"}}`
	for _, tc := range []struct {
		name         string
		reply        scenarioReply
		inferred     bool
		wantFallback bool
	}{
		{name: "inferred chain, caller fault 400 returns the primary error", reply: scenarioReply{status: http.StatusBadRequest, body: callerFaultBody}, inferred: true},
		{name: "inferred chain, caller fault 422 returns the primary error", reply: scenarioReply{status: http.StatusUnprocessableEntity, body: callerFaultBody}, inferred: true},
		{name: "inferred chain, 503 falls back", reply: scenarioReply{status: http.StatusServiceUnavailable, body: `{"error":{"message":"overloaded","type":"server_error"}}`}, inferred: true, wantFallback: true},
		{name: "inferred chain, 429 falls back", reply: scenarioReply{status: http.StatusTooManyRequests, body: `{"error":{"message":"Rate limit reached for requests","type":"requests","code":"rate_limit_exceeded"}}`}, inferred: true, wantFallback: true},
		{name: "inferred chain, rejected key 401 falls back", reply: scenarioReply{status: http.StatusUnauthorized, body: `{"error":{"message":"Incorrect API key provided","type":"invalid_request_error","code":"invalid_api_key"}}`}, inferred: true, wantFallback: true},
		{name: "inferred chain, model not found 404 falls back", reply: scenarioReply{status: http.StatusNotFound, body: notFound}, inferred: true, wantFallback: true},
		{name: "caller-named chain, caller fault 400 still falls back", reply: scenarioReply{status: http.StatusBadRequest, body: callerFaultBody}, wantFallback: true},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%v", tc.name, stream), func(t *testing.T) {
				u := newScenarioUpstream(t)
				account := scenarioAccount(u, map[schemas.ModelProvider][]schemas.Key{
					provA: {scenarioKey("a1", 1)},
					provB: {scenarioKey("b1", 1)},
				})
				route := fixedRoute(schemas.Fallback{Provider: provA, Model: "m"}, schemas.Fallback{Provider: provB, Model: "m", Inferred: tc.inferred})
				client := scenarioClient(t, account, &scenarioRouter{route: route}, nil)
				u.reply("sk-a1", tc.reply)

				ctx := schemas.NewBifrostContext(context.Background(), time.Now().Add(30*time.Second))
				var bifrostErr *schemas.BifrostError
				if stream {
					var ch chan *schemas.BifrostStreamChunk
					ch, bifrostErr = client.ChatCompletionStreamRequest(ctx, scenarioRequest("", "m", nil))
					if bifrostErr == nil {
						if _, errs := drainChatStream(ch); len(errs) > 0 {
							t.Fatalf("stream emitted error chunks: %v", errs)
						}
					}
				} else {
					_, bifrostErr = client.ChatCompletionRequest(ctx, scenarioRequest("", "m", nil))
				}

				if tc.wantFallback {
					if bifrostErr != nil {
						t.Fatalf("want the fallback to serve, got error: %s", bifrostErr.GetErrorString())
					}
					if got := u.count("sk-b1"); got != 1 {
						t.Fatalf("fallback reached the upstream %d times, want 1", got)
					}
					return
				}
				if bifrostErr == nil {
					t.Fatalf("an inferred fallback answered a request the primary refused as malformed (fallback hits %d)", u.count("sk-b1"))
				}
				if bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != tc.reply.status {
					t.Fatalf("status %v, want the primary's %d: %s", bifrostErr.StatusCode, tc.reply.status, bifrostErr.GetErrorString())
				}
				if got := u.count("sk-b1"); got != 0 {
					t.Fatalf("fallback reached the upstream %d times, want 0", got)
				}
			})
		}
	}
}

// scenarioPolicyRefuser refuses every attempt on one provider the way the governance plugin refuses
// a provider a virtual key does not allow: a 403 short-circuit that leaves fallbacks allowed.
type scenarioPolicyRefuser struct{ refuses schemas.ModelProvider }

func (p *scenarioPolicyRefuser) GetName() string { return "scenario-policy-refuser" }
func (p *scenarioPolicyRefuser) Cleanup() error  { return nil }
func (p *scenarioPolicyRefuser) PreRequestHook(*schemas.BifrostContext, *schemas.BifrostRequest) error {
	return nil
}
func (p *scenarioPolicyRefuser) PreLLMHook(_ *schemas.BifrostContext, req *schemas.BifrostRequest) (*schemas.BifrostRequest, *schemas.LLMPluginShortCircuit, error) {
	if provider, _, _ := req.GetRequestFields(); provider != p.refuses {
		return req, nil, nil
	}
	return req, &schemas.LLMPluginShortCircuit{Error: &schemas.BifrostError{
		Type:       schemas.Ptr("provider_blocked"),
		StatusCode: schemas.Ptr(http.StatusForbidden),
		Error:      &schemas.ErrorField{Message: fmt.Sprintf("Provider '%s' is not allowed for virtual key 'vk'", p.refuses)},
	}}, nil
}
func (p *scenarioPolicyRefuser) PostLLMHook(_ *schemas.BifrostContext, resp *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError, error) {
	return resp, bifrostErr, nil
}

// TestScenarioExhaustedFallbacksReportEachAttempt pins #3261. When the primary and every fallback
// fail, the caller gets the primary's error, and that error has to say what became of each
// fallback: a fallback a virtual key refuses never reaches its provider, and without this the
// caller reads the primary's fast 429 as a routing rule whose fallback never ran. A fallback that
// could not even be prepared is reported as skipped. Both orchestrator loops are covered.
func TestScenarioExhaustedFallbacksReportEachAttempt(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%v", stream), func(t *testing.T) {
			u := newScenarioUpstream(t)
			account := scenarioAccount(u, map[schemas.ModelProvider][]schemas.Key{
				provA: {scenarioKey("a1", 1)},
				provB: {scenarioKey("b1", 1)},
			})
			// provC has no provider config, so its fallback is skipped before any attempt.
			router := &scenarioRouter{route: fixedRoute(schemas.Fallback{Provider: provA, Model: "m"}, schemas.Fallback{Provider: provB, Model: "m-b"}, schemas.Fallback{Provider: provC, Model: "m-c"})}
			client, err := Init(context.Background(), schemas.BifrostConfig{
				Account:    account,
				Logger:     NewDefaultLogger(schemas.LogLevelError),
				LLMPlugins: []schemas.LLMPlugin{router, &scenarioPolicyRefuser{refuses: provB}},
			})
			if err != nil {
				t.Fatalf("Init: %v", err)
			}
			t.Cleanup(client.Shutdown)
			u.reply("sk-a1", scenarioReply{status: http.StatusTooManyRequests, body: `{"error":{"message":"Rate limit reached for requests","type":"requests","code":"rate_limit_exceeded"}}`})

			ctx := schemas.NewBifrostContext(context.Background(), time.Now().Add(30*time.Second))
			var bifrostErr *schemas.BifrostError
			if stream {
				_, bifrostErr = client.ChatCompletionStreamRequest(ctx, scenarioRequest("", "m", nil))
			} else {
				_, bifrostErr = client.ChatCompletionRequest(ctx, scenarioRequest("", "m", nil))
			}

			if bifrostErr == nil || bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != http.StatusTooManyRequests {
				t.Fatalf("want the primary's 429 back, got %v", bifrostErr)
			}
			if got := u.count("sk-b1"); got != 0 {
				t.Fatalf("the refused fallback reached its upstream %d times, want 0", got)
			}
			attempts := bifrostErr.ExtraFields.FallbackAttempts
			if len(attempts) != 2 {
				t.Fatalf("fallback_attempts = %+v, want one entry per fallback (refused, skipped)", attempts)
			}
			refused := attempts[0]
			if refused.Provider != provB || refused.Model != "m-b" || refused.StatusCode == nil || *refused.StatusCode != http.StatusForbidden || refused.Type != "provider_blocked" || !strings.Contains(refused.Message, "not allowed") || refused.Skipped {
				t.Fatalf("the refused fallback must carry its provider, model, status, type and message: %+v", refused)
			}
			skipped := attempts[1]
			if skipped.Provider != provC || skipped.Model != "m-c" || !skipped.Skipped || skipped.StatusCode != nil {
				t.Fatalf("the unprepared fallback must be reported as skipped: %+v", skipped)
			}
			body, err := json.Marshal(bifrostErr)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			if !strings.Contains(string(body), `"fallback_attempts":[{"provider":"prov-b","model":"m-b","status_code":403,"type":"provider_blocked"`) {
				t.Fatalf("the wire error must carry fallback_attempts: %s", body)
			}
		})
	}
}

// scenarioErrorRetainer keeps the first error its PostLLMHook sees, as the logging plugin does
// with raw logging on, where the error is serialized later on another goroutine.
type scenarioErrorRetainer struct {
	mu       sync.Mutex
	retained *schemas.BifrostError
}

func (p *scenarioErrorRetainer) GetName() string { return "scenario-error-retainer" }
func (p *scenarioErrorRetainer) Cleanup() error  { return nil }
func (p *scenarioErrorRetainer) PreRequestHook(*schemas.BifrostContext, *schemas.BifrostRequest) error {
	return nil
}
func (p *scenarioErrorRetainer) PreLLMHook(_ *schemas.BifrostContext, req *schemas.BifrostRequest) (*schemas.BifrostRequest, *schemas.LLMPluginShortCircuit, error) {
	return req, nil, nil
}
func (p *scenarioErrorRetainer) PostLLMHook(_ *schemas.BifrostContext, resp *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError, error) {
	p.mu.Lock()
	if p.retained == nil && bifrostErr != nil {
		p.retained = bifrostErr
	}
	p.mu.Unlock()
	return resp, bifrostErr, nil
}

// TestScenarioExhaustedFallbacksLeaveRetainedPrimaryErrorUnchanged pins that reporting the
// fallbacks' outcomes does not write to the primary's error after its post-hooks ran: a plugin may
// still hold that pointer, and a write there races its asynchronous serialization.
func TestScenarioExhaustedFallbacksLeaveRetainedPrimaryErrorUnchanged(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%v", stream), func(t *testing.T) {
			u := newScenarioUpstream(t)
			account := scenarioAccount(u, map[schemas.ModelProvider][]schemas.Key{
				provA: {scenarioKey("a1", 1)},
				provB: {scenarioKey("b1", 1)},
			})
			retainer := &scenarioErrorRetainer{}
			router := &scenarioRouter{route: fixedRoute(schemas.Fallback{Provider: provA, Model: "m"}, schemas.Fallback{Provider: provB, Model: "m-b"})}
			client, err := Init(context.Background(), schemas.BifrostConfig{
				Account:    account,
				Logger:     NewDefaultLogger(schemas.LogLevelError),
				LLMPlugins: []schemas.LLMPlugin{router, retainer, &scenarioPolicyRefuser{refuses: provB}},
			})
			if err != nil {
				t.Fatalf("Init: %v", err)
			}
			t.Cleanup(client.Shutdown)
			u.reply("sk-a1", scenarioReply{status: http.StatusTooManyRequests, body: `{"error":{"message":"Rate limit reached for requests","type":"requests","code":"rate_limit_exceeded"}}`})

			ctx := schemas.NewBifrostContext(context.Background(), time.Now().Add(30*time.Second))
			var bifrostErr *schemas.BifrostError
			if stream {
				_, bifrostErr = client.ChatCompletionStreamRequest(ctx, scenarioRequest("", "m", nil))
			} else {
				_, bifrostErr = client.ChatCompletionRequest(ctx, scenarioRequest("", "m", nil))
			}

			if bifrostErr == nil || len(bifrostErr.ExtraFields.FallbackAttempts) != 1 {
				t.Fatalf("want the primary's error with one fallback attempt, got %v", bifrostErr)
			}
			retainer.mu.Lock()
			retained := retainer.retained
			retainer.mu.Unlock()
			if retained == nil || retained.StatusCode == nil || *retained.StatusCode != http.StatusTooManyRequests {
				t.Fatalf("the retainer must have kept the primary's 429, got %v", retained)
			}
			if retained.ExtraFields.FallbackAttempts != nil {
				t.Fatalf("the primary's error a plugin retained was written after its post-hooks ran: %+v", retained.ExtraFields.FallbackAttempts)
			}
		})
	}
}

// TestScenarioInferredFallbacksPassNoKeySupportsModel pins that a primary whose key pool has no
// key for the model (400 no_key_supports_model, built before any upstream call) does not stop an
// inferred chain: that 400 says this provider cannot serve the model, not that the request is
// malformed. A caller-named chain falls back as before, and a caller-named provider with no
// fallbacks still gets the 400.
func TestScenarioInferredFallbacksPassNoKeySupportsModel(t *testing.T) {
	restricted := scenarioKey("a1", 1)
	restricted.Models = schemas.WhiteList{"other-model"}
	for _, tc := range []struct {
		name         string
		fallbacks    []schemas.Fallback
		wantFallback bool
	}{
		{name: "inferred chain falls back", fallbacks: []schemas.Fallback{{Provider: provB, Model: "m", Inferred: true}}, wantFallback: true},
		{name: "caller-named chain falls back", fallbacks: []schemas.Fallback{{Provider: provB, Model: "m"}}, wantFallback: true},
		{name: "caller-named provider without fallbacks returns the 400"},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%v", tc.name, stream), func(t *testing.T) {
				u := newScenarioUpstream(t)
				account := scenarioAccount(u, map[schemas.ModelProvider][]schemas.Key{
					provA: {restricted},
					provB: {scenarioKey("b1", 1)},
				})
				route := fixedRoute(schemas.Fallback{Provider: provA, Model: "m"}, tc.fallbacks...)
				client := scenarioClient(t, account, &scenarioRouter{route: route}, nil)

				ctx := schemas.NewBifrostContext(context.Background(), time.Now().Add(30*time.Second))
				var bifrostErr *schemas.BifrostError
				if stream {
					var ch chan *schemas.BifrostStreamChunk
					ch, bifrostErr = client.ChatCompletionStreamRequest(ctx, scenarioRequest("", "m", nil))
					if bifrostErr == nil {
						if _, errs := drainChatStream(ch); len(errs) > 0 {
							t.Fatalf("stream emitted error chunks: %v", errs)
						}
					}
				} else {
					_, bifrostErr = client.ChatCompletionRequest(ctx, scenarioRequest("", "m", nil))
				}

				if got := u.count("sk-a1"); got != 0 {
					t.Fatalf("primary with no key for the model reached the upstream %d times, want 0", got)
				}
				if tc.wantFallback {
					if bifrostErr != nil {
						t.Fatalf("want the fallback to serve, got error: %s", bifrostErr.GetErrorString())
					}
					if got := u.count("sk-b1"); got != 1 {
						t.Fatalf("fallback reached the upstream %d times, want 1", got)
					}
					return
				}
				if bifrostErr == nil || bifrostErr.Type == nil || *bifrostErr.Type != schemas.NoKeySupportsModel {
					t.Fatalf("want the primary's %s error, got %+v", schemas.NoKeySupportsModel, bifrostErr)
				}
				if bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != http.StatusBadRequest {
					t.Fatalf("status %v, want 400", bifrostErr.StatusCode)
				}
			})
		}
	}
}

// BenchmarkShouldTryFallbacks measures the fallback decision on a failed primary, for a
// caller-named chain (the common case, which must stay a field check) and an inferred chain
// refused as a caller fault (which classifies the error).
func BenchmarkShouldTryFallbacks(b *testing.B) {
	bifrost := &Bifrost{logger: NewDefaultLogger(schemas.LogLevelError)}
	status := http.StatusBadRequest
	errType := "invalid_request_error"
	primaryErr := &schemas.BifrostError{StatusCode: &status, Error: &schemas.ErrorField{Type: &errType, Message: "logprobs must be in the range [0, 20]"}}
	for _, bc := range []struct {
		name     string
		inferred bool
	}{{"caller-named", false}, {"inferred", true}} {
		req := &schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest, ChatRequest: &schemas.BifrostChatRequest{
			Provider: provA, Model: "m", Fallbacks: []schemas.Fallback{{Provider: provB, Model: "m", Inferred: bc.inferred}},
		}}
		b.Run(bc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = bifrost.shouldTryFallbacks(nil, req, primaryErr)
			}
		})
	}
}

// BenchmarkFallbackAttemptOf measures summarizing one failed fallback for the primary's error. It
// runs only on a fallback that already failed, never on a request its primary served.
func BenchmarkFallbackAttemptOf(b *testing.B) {
	fallback := schemas.Fallback{Provider: provB, Model: "m"}
	fallbackErr := &schemas.BifrostError{Type: schemas.Ptr("provider_blocked"), StatusCode: schemas.Ptr(http.StatusForbidden), Error: &schemas.ErrorField{Message: "Provider 'prov-b' is not allowed"}}
	b.ReportAllocs()
	for b.Loop() {
		_ = fallbackAttemptOf(fallback, fallbackErr)
	}
}

// TestSetMCPManager_ReceivesTheRegisteredFactory: an SDK caller may register
// the openapi factory before injecting its own manager; the injected manager
// gets the factory, and the two setters do not race (run with -race).
func TestSetMCPManager_ReceivesTheRegisteredFactory(t *testing.T) {
	factory := func(context.Context, *schemas.MCPClientConfig, schemas.InProcessServerDeps) (*server.MCPServer, error) {
		return server.NewMCPServer("stub-openapi", "1.0.0", server.WithToolCapabilities(false)), nil
	}
	account := NewMockAccount()
	b, err := Init(context.Background(), schemas.BifrostConfig{Account: account, Logger: NewNoOpLogger()})
	if err != nil {
		t.Fatalf("Init failed: %v", err)
	}
	defer b.Shutdown()
	b.SetMCPInProcessServerFactory(factory)
	injected := mcp.NewMCPManager(context.Background(), schemas.MCPConfig{}, account, nil, NewNoOpLogger(), nil)
	b.SetMCPManager(injected)
	err = addMCPClient(context.Background(), b, &schemas.MCPClientConfig{ID: "oa-id", Name: "oa", ConnectionType: schemas.MCPConnectionTypeOpenAPI, ToolsToExecute: schemas.WhiteList{"*"}, OpenAPIConfig: &schemas.MCPOpenAPIConfig{Spec: "x"}})
	if err != nil {
		t.Fatalf("the injected manager did not get the registered factory: %v", err)
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); b.SetMCPInProcessServerFactory(factory) }()
	go func() {
		defer wg.Done()
		b.SetMCPManager(mcp.NewMCPManager(context.Background(), schemas.MCPConfig{}, account, nil, NewNoOpLogger(), nil))
	}()
	wg.Wait()
}

// TestLazyMCPManager_ConcurrentFirstCallersDoNotRace: the first MCP calls on a
// Bifrost without an mcp block create the manager lazily. Concurrent first
// callers must not read the manager field while another publishes it (run
// with -race), and a manager injected with SetMCPManager is never replaced.
func TestLazyMCPManager_ConcurrentFirstCallersDoNotRace(t *testing.T) {
	client := func(name string) *schemas.MCPClientConfig {
		return &schemas.MCPClientConfig{ID: name + "-id", Name: name, ConnectionType: schemas.MCPConnectionTypeOpenAPI, ToolsToExecute: schemas.WhiteList{"*"}, OpenAPIConfig: &schemas.MCPOpenAPIConfig{Spec: "x"}}
	}
	for i := 0; i < 10; i++ {
		b, err := Init(context.Background(), schemas.BifrostConfig{Account: NewMockAccount(), Logger: NewNoOpLogger()})
		if err != nil {
			t.Fatalf("Init failed: %v", err)
		}
		var wg sync.WaitGroup
		wg.Add(3)
		go func() { defer wg.Done(); _ = addMCPClient(context.Background(), b, client("a")) }()
		go func() {
			defer wg.Done()
			_, _ = b.VerifyHeadersConnection(context.Background(), client("b"), map[string]string{"X-Key": "v"})
		}()
		go func() {
			defer wg.Done()
			_, _ = b.VerifyPerUserOAuthConnection(context.Background(), client("c"), "token")
		}()
		wg.Wait()
		b.Shutdown()
	}

	account := NewMockAccount()
	b, err := Init(context.Background(), schemas.BifrostConfig{Account: account, Logger: NewNoOpLogger()})
	if err != nil {
		t.Fatalf("Init failed: %v", err)
	}
	defer b.Shutdown()
	injected := mcp.NewMCPManager(context.Background(), schemas.MCPConfig{}, account, nil, NewNoOpLogger(), nil)
	b.SetMCPManager(injected)
	_ = addMCPClient(context.Background(), b, client("d"))
	if b.MCPManager != mcp.MCPManagerInterface(injected) {
		t.Fatal("an injected MCP manager was replaced by the lazy one")
	}
}

// TestUpdateMCPMaxProtocolVersion_LikeOtherGlobalMCPSettings: the global cap arrives through MCPConfig
// and is hot-reloaded on the running manager, like the tool sync interval; without a manager the
// update is refused, and an unsupported value is refused either way.
func TestUpdateMCPMaxProtocolVersion_LikeOtherGlobalMCPSettings(t *testing.T) {
	without, err := Init(context.Background(), schemas.BifrostConfig{Account: NewMockAccount(), Logger: NewNoOpLogger()})
	if err != nil {
		t.Fatalf("Init failed: %v", err)
	}
	defer without.Shutdown()
	if err := without.UpdateMCPMaxProtocolVersion(schemas.MCPProtocolVersion20250618); err == nil {
		t.Fatal("without an MCP manager the update must be refused, as UpdateMCPToolSyncInterval is")
	}

	with, err := Init(context.Background(), schemas.BifrostConfig{Account: NewMockAccount(), Logger: NewNoOpLogger(),
		MCPConfig: &schemas.MCPConfig{MaxProtocolVersion: schemas.MCPProtocolVersion20250618}})
	if err != nil {
		t.Fatalf("Init failed: %v", err)
	}
	defer with.Shutdown()
	if err := with.UpdateMCPMaxProtocolVersion("latest"); err == nil {
		t.Fatal("an unsupported version must be refused")
	}
	if err := with.UpdateMCPMaxProtocolVersion(schemas.MCPProtocolVersion20251125); err != nil {
		t.Fatalf("updating the running manager's cap: %v", err)
	}
}

// TestSetMCPDiscoveryChangeCallback_ReachesLazyManager: the HTTP transport registers its discovery
// callback at boot, before a deployment with no mcp block has a manager. The manager created lazily
// for the first client must still fire it, or that client's discoveries are never persisted.
func TestSetMCPDiscoveryChangeCallback_ReachesLazyManager(t *testing.T) {
	b, err := Init(context.Background(), schemas.BifrostConfig{Account: NewMockAccount(), Logger: NewNoOpLogger()})
	if err != nil {
		t.Fatalf("Init failed: %v", err)
	}
	defer b.Shutdown()
	fired := make(chan string, 4)
	b.SetMCPDiscoveryChangeCallback(func(clientID, _ string, _ *schemas.MCPDiscovery) { fired <- clientID })
	b.SetMCPInProcessServerFactory(func(context.Context, *schemas.MCPClientConfig, schemas.InProcessServerDeps) (*server.MCPServer, error) {
		s := server.NewMCPServer("stub-openapi", "1.0.0", server.WithToolCapabilities(false))
		s.AddTool(mcpgo.NewTool("ping"), func(context.Context, mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
			return mcpgo.NewToolResultText("pong"), nil
		})
		return s, nil
	})
	if err := addMCPClient(context.Background(), b, &schemas.MCPClientConfig{
		ID:             "first-id",
		Name:           "first",
		ConnectionType: schemas.MCPConnectionTypeOpenAPI,
		ToolsToExecute: schemas.WhiteList{"*"},
		OpenAPIConfig:  &schemas.MCPOpenAPIConfig{Spec: "unused by the stub"},
	}); err != nil {
		t.Fatalf("AddMCPClient: %v", err)
	}
	select {
	case id := <-fired:
		if id != "first-id" {
			t.Fatalf("callback fired for %q, want first-id", id)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the lazily created manager never fired the discovery callback registered before it existed")
	}
}

// listedToolsManager serves one client whose tool the test holds on to.
type listedToolsManager struct {
	mcp.MCPManagerInterface
	state     schemas.MCPClientState
	discovery *schemas.MCPDiscovery
}

// GetClients returns the held client state as the manager would.
func (m *listedToolsManager) GetClients() []schemas.MCPClientState {
	return []schemas.MCPClientState{m.state}
}

// GetClientDiscovery returns the held discovery as the manager's store would.
func (m *listedToolsManager) GetClientDiscovery(context.Context, string) *schemas.MCPDiscovery {
	return m.discovery
}

// TestGetMCPClients_ListedToolsAreOwned: a caller that edits a listed tool's annotations, icons or
// output schema must not change the tool the manager serves.
func TestGetMCPClients_ListedToolsAreOwned(t *testing.T) {
	held := schemas.ChatTool{
		Type:        schemas.ChatToolTypeFunction,
		Function:    &schemas.ChatToolFunction{Name: "docs-search"},
		Annotations: &schemas.MCPToolAnnotations{Title: "Search"},
		MCP: &schemas.MCPToolMetadata{
			Icons:        []mcpgo.Icon{{Src: "https://example.com/search.png"}},
			OutputSchema: json.RawMessage(`{"type":"object"}`),
		},
	}
	manager := &listedToolsManager{
		state: schemas.MCPClientState{ExecutionConfig: &schemas.MCPClientConfig{ID: "docs-id", Name: "docs"}},
		discovery: &schemas.MCPDiscovery{
			Tools:             map[string]schemas.ChatTool{"docs-search": held},
			Resources:         []mcpgo.Resource{mcpgo.NewResource("file:///b.md", "b"), mcpgo.NewResource("file:///a.md", "a")},
			ResourceTemplates: []mcpgo.ResourceTemplate{mcpgo.NewResourceTemplate("repo://{name}", "repo")},
			Prompts:           []mcpgo.Prompt{mcpgo.NewPrompt("docs-review")},
		},
	}
	b := &Bifrost{MCPManager: manager}

	clients, err := b.GetMCPClients()
	if err != nil {
		t.Fatalf("GetMCPClients: %v", err)
	}
	listed := clients[0].Tools[0]
	listed.Annotations.Title = "edited"
	listed.Icons[0].Src = "edited"
	listed.OutputSchema[0] = '['

	if held.Annotations.Title != "Search" || held.MCP.Icons[0].Src != "https://example.com/search.png" || string(held.MCP.OutputSchema) != `{"type":"object"}` {
		t.Fatalf("editing a listed tool changed the served one: annotations %q, icon %q, schema %s", held.Annotations.Title, held.MCP.Icons[0].Src, held.MCP.OutputSchema)
	}

	// The discovered lists are the caller's own copies too, so sorting or editing one cannot
	// change what the manager serves.
	clients[0].Resources[0] = mcpgo.NewResource("file:///edited.md", "edited")
	clients[0].ResourceTemplates[0].Name = "edited"
	clients[0].Prompts[0].Name = "edited"
	served := manager.discovery
	if served.Resources[0].URI != "file:///b.md" || served.ResourceTemplates[0].Name != "repo" || served.Prompts[0].Name != "docs-review" {
		t.Fatalf("editing a listed list changed the served one: resource %q, template %q, prompt %q", served.Resources[0].URI, served.ResourceTemplates[0].Name, served.Prompts[0].Name)
	}
}

// TestSetMCPInProcessServerFactory_RacesLazyManagerCreation: the HTTP transport
// registers the openapi factory after Init, while a request may be lazily
// creating the MCP manager. Whichever wins, the manager that ends up serving
// must carry the factory, and the registration must not race the creation.
func TestSetMCPInProcessServerFactory_RacesLazyManagerCreation(t *testing.T) {
	factory := func(context.Context, *schemas.MCPClientConfig, schemas.InProcessServerDeps) (*server.MCPServer, error) {
		return server.NewMCPServer("stub-openapi", "1.0.0", server.WithToolCapabilities(false)), nil
	}
	openAPIClient := func(name string) *schemas.MCPClientConfig {
		return &schemas.MCPClientConfig{
			ID:             name + "-id",
			Name:           name,
			ConnectionType: schemas.MCPConnectionTypeOpenAPI,
			ToolsToExecute: schemas.WhiteList{"*"},
			OpenAPIConfig:  &schemas.MCPOpenAPIConfig{Spec: "unused by the stub"},
		}
	}
	for i := 0; i < 20; i++ {
		// No MCPConfig: the manager is created lazily by the first MCP call.
		b, err := Init(context.Background(), schemas.BifrostConfig{Account: NewMockAccount(), Logger: NewNoOpLogger()})
		if err != nil {
			t.Fatalf("Init failed: %v", err)
		}
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			b.SetMCPInProcessServerFactory(factory)
		}()
		go func() {
			defer wg.Done()
			_ = addMCPClient(context.Background(), b, openAPIClient("first"))
		}()
		wg.Wait()
		if err := addMCPClient(context.Background(), b, openAPIClient("second")); err != nil {
			t.Fatalf("iteration %d: the manager lost the registered factory: %v", i, err)
		}
		b.Shutdown()
	}
}

// A Responses request that defers tools on a model with no tool search of its own
// (gpt-4o) goes through the gateway-run search: the upstream first sees only the
// eager tools plus bifrost_tool_search, the model searches, and the second upstream
// call carries the loaded tool and the search turn. The caller sees one response.
func TestResponsesRequest_GatewayToolSearch(t *testing.T) {
	searchCall := `{"id":"resp_1","object":"response","created_at":1,"status":"completed","model":"gpt-4o","output":[` +
		`{"id":"fc_1","type":"function_call","status":"completed","call_id":"call_s1","name":"bifrost_tool_search","arguments":"{\"query\":\"weather\"}"}],` +
		`"usage":{"input_tokens":10,"output_tokens":2,"total_tokens":12}}`
	weatherCall := `{"id":"resp_2","object":"response","created_at":1,"status":"completed","model":"gpt-4o","output":[` +
		`{"id":"fc_2","type":"function_call","status":"completed","call_id":"call_w1","name":"get_weather","arguments":"{\"city\":\"Tokyo\"}"}],` +
		`"usage":{"input_tokens":20,"output_tokens":3,"total_tokens":23}}`
	upstream := newRecordingServer(func(attempt int, w http.ResponseWriter) {
		if attempt == 1 {
			writeJSON(w, http.StatusOK, searchCall)
			return
		}
		writeJSON(w, http.StatusOK, weatherCall)
	})
	defer upstream.Close()

	account := NewMockAccount()
	configureUpstream(account, schemas.OpenAI, "openai-key", upstream.URL, 0)
	client := newStreamTestClient(t, account)

	tool := func(name string, deferred bool) schemas.ResponsesTool {
		t := schemas.ResponsesTool{
			Type: schemas.ResponsesToolTypeFunction, Name: schemas.Ptr(name), Description: schemas.Ptr(name + " tool"),
			ResponsesToolFunction: &schemas.ResponsesToolFunction{Parameters: &schemas.ToolFunctionParameters{Type: "object"}},
		}
		if deferred {
			t.DeferLoading = schemas.Ptr(true)
		}
		return t
	}
	ctx := schemas.NewBifrostContext(context.Background(), time.Now().Add(10*time.Second))
	resp, bifrostErr := client.ResponsesRequest(ctx, &schemas.BifrostResponsesRequest{
		Provider: schemas.OpenAI,
		Model:    "gpt-4o",
		Input: []schemas.ResponsesMessage{{
			Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("weather in Tokyo?")},
		}},
		Params: &schemas.ResponsesParameters{Tools: []schemas.ResponsesTool{tool("lookup_city", false), tool("get_weather", true)}},
	})
	if bifrostErr != nil {
		t.Fatalf("request failed: %v", bifrostErr.Error)
	}

	bodies := upstream.snapshot()
	if len(bodies) != 2 {
		t.Fatalf("want 2 upstream calls, got %d", len(bodies))
	}
	names := func(body string) []string {
		var out []string
		for _, tool := range gjson.Get(body, "tools").Array() {
			out = append(out, tool.Get("name").String())
		}
		return out
	}
	if got := names(bodies[0]); !slices.Equal(got, []string{"lookup_city", "bifrost_tool_search"}) {
		t.Errorf("first call tools = %v, want the eager tool plus the search", got)
	}
	if strings.Contains(bodies[0], "defer_loading") {
		t.Errorf("defer_loading must not reach a model without tool search: %s", bodies[0])
	}
	if got := names(bodies[1]); !slices.Equal(got, []string{"lookup_city", "get_weather", "bifrost_tool_search"}) {
		t.Errorf("second call tools = %v, want the loaded tool too", got)
	}
	if out := gjson.Get(bodies[1], `input.#(type=="function_call_output").output`).String(); !strings.Contains(out, "get_weather") {
		t.Errorf("second call must carry the search result, got input %s", gjson.Get(bodies[1], "input").Raw)
	}

	if len(resp.Output) != 1 || resp.Output[0].Name == nil || *resp.Output[0].Name != "get_weather" {
		t.Fatalf("want only the get_weather call in the response, got %+v", resp.Output)
	}
	if resp.Usage == nil || resp.Usage.InputTokens != 30 || resp.Usage.OutputTokens != 5 {
		t.Errorf("want usage summed across both calls, got %+v", resp.Usage)
	}
}

// recordingEndpointsPlugin records the order its Relays hooks run in and can
// short-circuit the call in its pre-hook.
type recordingEndpointsPlugin struct {
	name  string
	order *[]string
	deny  bool
}

func (p *recordingEndpointsPlugin) GetName() string { return p.name }
func (p *recordingEndpointsPlugin) Cleanup() error  { return nil }
func (p *recordingEndpointsPlugin) PreRelayHook(_ *schemas.BifrostContext, req *schemas.BifrostRelayRequest) (*schemas.BifrostRelayRequest, *schemas.RelayPluginShortCircuit, error) {
	*p.order = append(*p.order, "pre:"+p.name)
	if p.deny {
		return req, &schemas.RelayPluginShortCircuit{Error: &schemas.BifrostError{StatusCode: schemas.Ptr(403), Error: &schemas.ErrorField{Message: "denied"}}}, nil
	}
	return req, nil, nil
}
func (p *recordingEndpointsPlugin) PostRelayHook(_ *schemas.BifrostContext, resp *schemas.BifrostRelayResponse, bErr *schemas.BifrostError) (*schemas.BifrostRelayResponse, *schemas.BifrostError, error) {
	*p.order = append(*p.order, "post:"+p.name)
	return resp, bErr, nil
}

func TestRelaysHooksRunInPipelineOrder(t *testing.T) {
	bifrost := &Bifrost{logger: NewDefaultLogger(schemas.LogLevelError)}
	bifrost.tracer.Store(&tracerWrapper{tracer: &schemas.NoOpTracer{}})
	bifrost.llmPlugins.Store(&[]schemas.LLMPlugin{})
	bifrost.mcpPlugins.Store(&[]schemas.MCPPlugin{})
	bifrost.a2aPlugins.Store(&[]schemas.A2APlugin{})
	bifrost.relayPlugins.Store(&[]schemas.RelayPlugin{})
	bifrost.pluginPipelinePool = sync.Pool{New: func() any { return &PluginPipeline{} }}

	var order []string
	first := &recordingEndpointsPlugin{name: "governance", order: &order}
	second := &recordingEndpointsPlugin{name: "logging", order: &order}
	for _, p := range []*recordingEndpointsPlugin{first, second} {
		if err := bifrost.ReloadPlugin(p, []schemas.PluginType{schemas.PluginTypeRelay}); err != nil {
			t.Fatalf("ReloadPlugin: %v", err)
		}
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	defer ctx.Cancel()
	pipeline := bifrost.AcquirePluginPipeline()
	req := &schemas.BifrostRelayRequest{RelayName: "tavily"}
	_, shortCircuit, ran := pipeline.RunRelayPreHooks(ctx, req, nil)
	if shortCircuit != nil {
		t.Fatalf("unexpected short-circuit")
	}
	pipeline.RunRelayPostHooks(ctx, &schemas.BifrostRelayResponse{}, nil, ran)
	bifrost.ReleasePluginPipeline(pipeline)
	if got, want := strings.Join(order, ","), "pre:governance,pre:logging,post:logging,post:governance"; got != want {
		t.Fatalf("hook order = %s, want %s", got, want)
	}

	// A pre-hook short-circuit stops the chain; only the plugins that entered see the post-hook.
	order = nil
	first.deny = true
	pipeline = bifrost.AcquirePluginPipeline()
	_, shortCircuit, ran = pipeline.RunRelayPreHooks(ctx, req, nil)
	if shortCircuit == nil {
		t.Fatalf("expected a short-circuit")
	}
	_, bErr := pipeline.RunRelayPostHooks(ctx, nil, shortCircuit.Error, ran)
	bifrost.ReleasePluginPipeline(pipeline)
	if bErr == nil {
		t.Fatalf("expected the refusal to reach the caller")
	}
	if got, want := strings.Join(order, ","), "pre:governance,post:governance"; got != want {
		t.Fatalf("hook order = %s, want %s", got, want)
	}

	if err := bifrost.RemovePlugin("logging", []schemas.PluginType{schemas.PluginTypeRelay}); err != nil {
		t.Fatalf("RemovePlugin: %v", err)
	}
	if n := len(*bifrost.relayPlugins.Load()); n != 1 {
		t.Fatalf("plugins after remove = %d, want 1", n)
	}
}

// keyScopedUpstream serves stored responses only to the key that owns them, as OpenAI does across projects,
// and records which bearer each call carried.
type keyScopedUpstream struct {
	mu    sync.Mutex
	owner string
	seen  []string
}

func (u *keyScopedUpstream) handler(w http.ResponseWriter, r *http.Request) {
	auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	u.mu.Lock()
	u.seen = append(u.seen, auth)
	owner := u.owner
	u.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if auth != owner {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"message":"Response with id 'resp_1' not found.","type":"invalid_request_error","param":null,"code":null}}`))
		return
	}
	status := "completed"
	if strings.HasSuffix(r.URL.Path, "/cancel") {
		status = "cancelled"
	}
	_, _ = w.Write([]byte(`{"id":"resp_1","object":"response","created_at":1,"status":"` + status + `","model":"gpt-4o","output":[]}`))
}

func (u *keyScopedUpstream) calls() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string(nil), u.seen...)
}

func newKeyScopedClient(t *testing.T, owner string) (*Bifrost, *keyScopedUpstream) {
	t.Helper()
	upstream := &keyScopedUpstream{owner: owner}
	server := httptest.NewServer(http.HandlerFunc(upstream.handler))
	t.Cleanup(server.Close)

	account := NewMockAccount()
	account.AddProviderWithBaseURL(schemas.OpenAI, 1, 10, server.URL)
	account.configs[schemas.OpenAI].NetworkConfig.AllowPrivateNetwork = true
	account.SetKeysForProvider(schemas.OpenAI, []schemas.Key{
		{ID: "k1", Name: "one", Value: *schemas.NewSecretVar("sk-one"), Models: schemas.WhiteList{"gpt-4o"}, Weight: 1},
		{ID: "k2", Name: "two", Value: *schemas.NewSecretVar("sk-two"), Models: schemas.WhiteList{"gpt-4o-mini"}, Weight: 1},
		{ID: "k3", Name: "three", Value: *schemas.NewSecretVar("sk-three"), Models: schemas.WhiteList{"*"}, Weight: 1},
	})
	return newStreamTestClient(t, account), upstream
}

// A stored response is found on whichever key created it: the follow-up asks each key in turn and the
// one that owns it serves, whatever the key weights would have picked.
func TestResponsesLifecycle_FindsTheOwningKey(t *testing.T) {
	client, upstream := newKeyScopedClient(t, "sk-three")

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	resp, err := client.ResponsesRetrieveRequest(ctx, &schemas.BifrostResponsesRetrieveRequest{Provider: schemas.OpenAI, ResponseID: "resp_1"})
	if err != nil {
		t.Fatalf("retrieve failed: %+v", err.Error)
	}
	if resp.ID == nil || *resp.ID != "resp_1" {
		t.Fatalf("retrieve returned %+v", resp)
	}
	if got, _ := ctx.Value(schemas.BifrostContextKeySelectedKeyID).(string); got != "k3" {
		t.Fatalf("selected key = %q, want k3", got)
	}
	if got := upstream.calls(); strings.Join(got, ",") != "sk-one,sk-two,sk-three" {
		t.Fatalf("upstream calls = %v, want each key once in id order", got)
	}

	ctx = schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	cancelled, err := client.ResponsesCancelRequest(ctx, &schemas.BifrostResponsesCancelRequest{Provider: schemas.OpenAI, ResponseID: "resp_1"})
	if err != nil {
		t.Fatalf("cancel failed: %+v", err.Error)
	}
	if cancelled.Status == nil || *cancelled.Status != "cancelled" {
		t.Fatalf("cancel returned %+v", cancelled)
	}
}

// A response no key owns comes back as the provider's 404 after one call per key, not one per retry.
func TestResponsesLifecycle_NotFoundOnEveryKey(t *testing.T) {
	client, upstream := newKeyScopedClient(t, "sk-nobody")

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	_, err := client.ResponsesRetrieveRequest(ctx, &schemas.BifrostResponsesRetrieveRequest{Provider: schemas.OpenAI, ResponseID: "resp_1"})
	if err == nil || err.StatusCode == nil || *err.StatusCode != http.StatusNotFound {
		t.Fatalf("error = %+v, want 404", err)
	}
	if got := upstream.calls(); len(got) != 3 {
		t.Fatalf("upstream calls = %v, want one per key", got)
	}
}

// A caller that pins a key is answered by that key alone, as single-key selection does.
func TestResponsesLifecycle_PinnedKeyIsTheOnlyOneAsked(t *testing.T) {
	client, upstream := newKeyScopedClient(t, "sk-three")

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyAPIKeyName, "one")
	_, err := client.ResponsesRetrieveRequest(ctx, &schemas.BifrostResponsesRetrieveRequest{Provider: schemas.OpenAI, ResponseID: "resp_1"})
	if err == nil || err.StatusCode == nil || *err.StatusCode != http.StatusNotFound {
		t.Fatalf("error = %+v, want 404 from the pinned key", err)
	}
	if got := upstream.calls(); strings.Join(got, ",") != "sk-one" {
		t.Fatalf("upstream calls = %v, want only the pinned key", got)
	}
}

// videoUpstream owns each video on one key and pages each key's listing one video at a time.
type videoUpstream struct {
	mu     sync.Mutex
	owners map[string][]string // bearer -> video ids it owns, in listing order
	seen   []string
}

func (u *videoUpstream) handler(w http.ResponseWriter, r *http.Request) {
	auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	u.mu.Lock()
	u.seen = append(u.seen, auth+" "+r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery)
	owned := u.owners[auth]
	u.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	notFound := func() {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"message":"Video not found","type":"invalid_request_error"}}`))
	}
	if r.URL.Path == "/v1/videos" {
		start := 0
		if after := r.URL.Query().Get("after"); after != "" {
			start = -1
			for i, id := range owned {
				if id == after {
					start = i + 1
				}
			}
			if start < 0 {
				notFound()
				return
			}
		}
		data, last, more := "", "", false
		if start < len(owned) {
			data = `{"id":"` + owned[start] + `","object":"video","status":"completed","model":"sora-2","created_at":1}`
			last = owned[start]
			more = start+1 < len(owned)
		}
		body := `{"object":"list","data":[` + data + `],"has_more":` + map[bool]string{true: "true", false: "false"}[more]
		if last != "" {
			body += `,"last_id":"` + last + `"`
		}
		_, _ = w.Write([]byte(body + `}`))
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/v1/videos/")
	for _, owned := range owned {
		if owned == id {
			if r.Method == http.MethodDelete {
				_, _ = w.Write([]byte(`{"id":"` + id + `","object":"video.deleted","deleted":true}`))
				return
			}
			_, _ = w.Write([]byte(`{"id":"` + id + `","object":"video","status":"completed","model":"sora-2","created_at":1}`))
			return
		}
	}
	notFound()
}

func (u *videoUpstream) calls() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string(nil), u.seen...)
}

func newVideoClient(t *testing.T, owners map[string][]string) (*Bifrost, *videoUpstream) {
	t.Helper()
	upstream := &videoUpstream{owners: owners}
	server := httptest.NewServer(http.HandlerFunc(upstream.handler))
	t.Cleanup(server.Close)

	account := NewMockAccount()
	account.AddProviderWithBaseURL(schemas.OpenAI, 1, 10, server.URL)
	account.configs[schemas.OpenAI].NetworkConfig.AllowPrivateNetwork = true
	account.SetKeysForProvider(schemas.OpenAI, []schemas.Key{
		{ID: "k1", Name: "one", Value: *schemas.NewSecretVar("sk-one"), Models: schemas.WhiteList{"*"}, Weight: 1},
		{ID: "k2", Name: "two", Value: *schemas.NewSecretVar("sk-two"), Models: schemas.WhiteList{"*"}, Weight: 1},
		{ID: "k3", Name: "three", Value: *schemas.NewSecretVar("sk-three"), Models: schemas.WhiteList{"*"}, Weight: 1},
	})
	return newStreamTestClient(t, account), upstream
}

// A video is polled and deleted through whichever key created it.
func TestVideo_RetrieveAndDeleteFindTheOwningKey(t *testing.T) {
	client, _ := newVideoClient(t, map[string][]string{"sk-two": {"video_b"}})

	for i := 0; i < 3; i++ {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		resp, err := client.VideoRetrieveRequest(ctx, &schemas.BifrostVideoRetrieveRequest{Provider: schemas.OpenAI, ID: "video_b"})
		if err != nil {
			t.Fatalf("retrieve %d failed: %+v", i, err.Error)
		}
		if !strings.HasPrefix(resp.ID, "video_b") {
			t.Fatalf("retrieve returned %q", resp.ID)
		}
		if got, _ := ctx.Value(schemas.BifrostContextKeySelectedKeyID).(string); got != "k2" {
			t.Fatalf("selected key = %q, want k2", got)
		}
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	if _, err := client.VideoDeleteRequest(ctx, &schemas.BifrostVideoDeleteRequest{Provider: schemas.OpenAI, ID: "video_b"}); err != nil {
		t.Fatalf("delete failed: %+v", err.Error)
	}
}

// Video listing walks every key's videos once, page by page, ending with has_more false.
func TestVideo_ListPagesAcrossKeys(t *testing.T) {
	client, _ := newVideoClient(t, map[string][]string{"sk-one": {"v1", "v2"}, "sk-three": {"v3"}})

	var ids []string
	var after *string
	for page := 0; page < 10; page++ {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		resp, err := client.VideoListRequest(ctx, &schemas.BifrostVideoListRequest{Provider: schemas.OpenAI, After: after})
		if err != nil {
			t.Fatalf("page %d failed: %+v", page, err.Error)
		}
		for _, v := range resp.Data {
			ids = append(ids, strings.SplitN(v.ID, ":", 2)[0])
		}
		if resp.HasMore == nil || !*resp.HasMore {
			if resp.After != nil {
				t.Fatalf("last page carried a cursor %q", *resp.After)
			}
			break
		}
		if resp.After == nil {
			t.Fatalf("page %d has more but no cursor", page)
		}
		after = resp.After
	}
	if strings.Join(ids, ",") != "v1,v2,v3" {
		t.Fatalf("listed %v, want v1,v2,v3", ids)
	}
}

// A provider-native cursor (the last video id, as SDKs send it) resumes on the key that knows that video.
func TestVideo_ListResumesFromNativeCursor(t *testing.T) {
	client, _ := newVideoClient(t, map[string][]string{"sk-one": {"v1"}, "sk-two": {"v2", "v3"}})

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	resp, err := client.VideoListRequest(ctx, &schemas.BifrostVideoListRequest{Provider: schemas.OpenAI, After: schemas.Ptr("v2")})
	if err != nil {
		t.Fatalf("list failed: %+v", err.Error)
	}
	if len(resp.Data) != 1 || !strings.HasPrefix(resp.Data[0].ID, "v3") {
		t.Fatalf("list returned %+v, want v3", resp.Data)
	}
	if resp.HasMore == nil || !*resp.HasMore || resp.After == nil {
		t.Fatalf("expected the listing to continue to the next key, got has_more=%v after=%v", resp.HasMore, resp.After)
	}
	decoded, decodeErr := schemas.DecodeSerialCursor(*resp.After)
	if decodeErr != nil || decoded.KeyIndex != 2 {
		t.Fatalf("cursor = %+v (%v), want the third key", decoded, decodeErr)
	}
}

// snapshotTracer hands a fixed accumulated response to cancelled-stream estimation.
type snapshotTracer struct {
	schemas.NoOpTracer
	snapshot *schemas.BifrostResponse
}

func (s *snapshotTracer) GetAccumulatedResponse(string) *schemas.BifrostResponse { return s.snapshot }

// usageEstimationTokenizerFor reports the tokenizer a cancelled stream of model is
// estimated with under the families currently configured.
func usageEstimationTokenizerFor(t *testing.T, model string) string {
	t.Helper()
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyTracer, schemas.Tracer(&snapshotTracer{snapshot: &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{
		Choices: []schemas.BifrostResponseChoice{{ChatNonStreamResponseChoice: &schemas.ChatNonStreamResponseChoice{Message: &schemas.ChatMessage{
			Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: new("hello world")},
		}}}},
	}}}))
	ctx.SetValue(schemas.BifrostContextKeyTraceID, "trace-usage-estimation")
	failure := &schemas.BifrostError{Error: &schemas.ErrorField{Type: new(schemas.RequestCancelled)}}
	streamusage.Estimate(ctx, &schemas.BifrostRequest{RequestType: schemas.ChatCompletionStreamRequest, ChatRequest: &schemas.BifrostChatRequest{
		Model: model, Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("hi")}}},
	}}, model, failure)
	if failure.ExtraFields.BilledUsage == nil || failure.ExtraFields.BilledUsage.Estimation == nil {
		t.Fatalf("no estimate for %s: %+v", model, failure.ExtraFields.BilledUsage)
	}
	return failure.ExtraFields.BilledUsage.Estimation.Tokenizer
}

// UsageEstimationTokenizers reaches cancelled-stream estimation from every path that
// carries it: Init, ReloadConfig (the path a saved config takes) and the runtime update.
func TestUsageEstimationTokenizersFollowConfig(t *testing.T) {
	t.Cleanup(func() { streamusage.Configure(nil) })
	const model = "claude-opus-4-5"
	account := NewMockAccount()
	account.AddProvider(schemas.OpenAI, 1, 1)
	client, err := Init(context.Background(), schemas.BifrostConfig{
		Account: account, Logger: NewNoOpLogger(), UsageEstimationTokenizers: []string{"anthropic"},
	})
	if err != nil {
		t.Fatalf("Init failed: %v", err)
	}
	t.Cleanup(client.Shutdown)
	expect := func(step, want string) {
		t.Helper()
		if got := usageEstimationTokenizerFor(t, model); got != want {
			t.Fatalf("%s: %s estimated with %q, want %q", step, model, got, want)
		}
	}

	expect("Init with anthropic", "anthropic")

	if err := client.ReloadConfig(schemas.BifrostConfig{Account: account}); err != nil {
		t.Fatalf("ReloadConfig: %v", err)
	}
	expect("ReloadConfig with no families", "cl100k_base")

	if err := client.ReloadConfig(schemas.BifrostConfig{Account: account, UsageEstimationTokenizers: []string{"llama3", "Anthropic"}}); err != nil {
		t.Fatalf("ReloadConfig: %v", err)
	}
	expect("ReloadConfig with anthropic", "anthropic")

	client.UpdateUsageEstimationTokenizers([]string{"deepseek"})
	expect("update to another family", "cl100k_base")

	client.UpdateUsageEstimationTokenizers([]string{"all"})
	expect("update to all", "anthropic")

	// An unknown name is ignored with a warning; it must not enable anything.
	client.UpdateUsageEstimationTokenizers([]string{"gpt2"})
	expect("update to an unknown family", "cl100k_base")
}

// TestPatternKeyAliasRoutesAndNamesModel pins that a regex: key alias sends the expanded template upstream and sets no model name.
func TestPatternKeyAliasRoutesAndNamesModel(t *testing.T) {
	server, models := agentLoopServer(t, 0)
	account := NewMockAccount()
	account.AddProviderWithBaseURL(schemas.OpenAI, 1, 1, server.URL)
	account.configs[schemas.OpenAI].NetworkConfig.MaxRetries = 0
	account.SetKeysForProvider(schemas.OpenAI, []schemas.Key{{
		ID: "openai-key", Value: *schemas.NewSecretVar("sk-test"), Models: schemas.WhiteList{"regex:claude-.*"}, Weight: 100,
		Aliases: schemas.KeyAliases{"regex:(claude-.*)": {ModelID: "global.anthropic.$1"}},
	}})
	client, initErr := Init(context.Background(), schemas.BifrostConfig{Account: account, Logger: NewNoOpLogger()})
	if initErr != nil {
		t.Fatalf("Init failed: %v", initErr)
	}
	t.Cleanup(client.Shutdown)

	ctx := schemas.NewBifrostContext(context.Background(), time.Now().Add(30*time.Second))
	defer ctx.Cancel()
	resp, bifrostErr := client.ChatCompletionRequest(ctx, &schemas.BifrostChatRequest{
		Provider: schemas.OpenAI,
		Model:    "claude-fable-5",
		Input: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}},
		},
	})
	if bifrostErr != nil {
		t.Fatalf("request failed: %s", bifrostErr.Error.Message)
	}
	if got := models(); !reflect.DeepEqual(got, []string{"global.anthropic.claude-fable-5"}) {
		t.Fatalf("upstream models = %v, want [global.anthropic.claude-fable-5]", got)
	}
	alias := resp.ExtraFields.RoutingInfo.ResolvedKeyAlias
	if alias == nil || alias.ModelID != "global.anthropic.claude-fable-5" || alias.ModelName != nil {
		t.Fatalf("ResolvedKeyAlias = %+v, want model_id global.anthropic.claude-fable-5 and no model_name", alias)
	}

	_, bifrostErr = client.ChatCompletionRequest(ctx, &schemas.BifrostChatRequest{
		Provider: schemas.OpenAI,
		Model:    "gpt-4o",
		Input: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}},
		},
	})
	if bifrostErr == nil {
		t.Error("a model outside the key's allow list was served; a pattern alias must not widen the allow list")
	}
}

// patternAliasServer records the bearer token and model of each upstream call and answers 429 for a "fail." model.
func patternAliasServer(t *testing.T) (*httptest.Server, func() [][2]string) {
	t.Helper()
	var mu sync.Mutex
	var calls [][2]string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		model := gjson.GetBytes(body, "model").String()
		mu.Lock()
		calls = append(calls, [2]string{strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), model})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if strings.HasPrefix(model, "fail.") {
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, `{"error":{"message":"rate limited","type":"rate_limit_error","code":"rate_limit_exceeded"}}`)
			return
		}
		fmt.Fprint(w, `{"id":"chatcmpl-1","object":"chat.completion","created":1,"model":"m",`+
			`"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],`+
			`"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
	}))
	t.Cleanup(server.Close)
	return server, func() [][2]string {
		mu.Lock()
		defer mu.Unlock()
		return append([][2]string(nil), calls...)
	}
}

// patternAliasChat sends one chat request for model on the OpenAI mock provider.
func patternAliasChat(client *Bifrost, model string) (*schemas.BifrostChatResponse, *schemas.BifrostError) {
	ctx := schemas.NewBifrostContext(context.Background(), time.Now().Add(30*time.Second))
	defer ctx.Cancel()
	return client.ChatCompletionRequest(ctx, &schemas.BifrostChatRequest{
		Provider: schemas.OpenAI,
		Model:    model,
		Input: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}},
		},
	})
}

// TestPatternKeyAliasBlockListChecksRequestedName pins that a blocked name is refused without falling through to a pattern, and that the upstream id is never checked.
func TestPatternKeyAliasBlockListChecksRequestedName(t *testing.T) {
	server, calls := patternAliasServer(t)
	account := NewMockAccount()
	account.AddProviderWithBaseURL(schemas.OpenAI, 1, 1, server.URL)
	account.configs[schemas.OpenAI].NetworkConfig.MaxRetries = 0
	account.SetKeysForProvider(schemas.OpenAI, []schemas.Key{{
		ID: "openai-key", Value: *schemas.NewSecretVar("sk-test"), Models: schemas.WhiteList{"*"}, Weight: 100,
		BlacklistedModels: schemas.BlackList{"claude-opus-5", "regex:claude-haiku-.*", "global.anthropic.claude-sonnet-5"},
		Aliases: schemas.KeyAliases{
			"claude-opus-5":     {ModelID: "exact-target"},
			"regex:(claude-.*)": {ModelID: "global.anthropic.$1"},
		},
	}})
	client, initErr := Init(context.Background(), schemas.BifrostConfig{Account: account, Logger: NewNoOpLogger()})
	if initErr != nil {
		t.Fatalf("Init failed: %v", initErr)
	}
	t.Cleanup(client.Shutdown)

	for _, model := range []string{"claude-opus-5", "CLAUDE-OPUS-5", "claude-haiku-5"} {
		if _, bifrostErr := patternAliasChat(client, model); bifrostErr == nil {
			t.Errorf("blocked model %q was served", model)
		}
	}
	if got := calls(); len(got) != 0 {
		t.Fatalf("blocked requests reached upstream: %v", got)
	}
	resp, bifrostErr := patternAliasChat(client, "claude-sonnet-5")
	if bifrostErr != nil {
		t.Fatalf("claude-sonnet-5 failed: %s", bifrostErr.Error.Message)
	}
	if alias := resp.ExtraFields.RoutingInfo.ResolvedKeyAlias; alias == nil || alias.ModelID != "global.anthropic.claude-sonnet-5" {
		t.Errorf("ResolvedKeyAlias = %+v, want global.anthropic.claude-sonnet-5", alias)
	}
	if got := calls(); len(got) != 1 || got[0][1] != "global.anthropic.claude-sonnet-5" {
		t.Errorf("upstream calls = %v, want one for global.anthropic.claude-sonnet-5", got)
	}
}

// TestPatternKeyAliasTemplateFollowsSelectedKey pins that every attempt sends the template of the key it used, across key selection and retries.
func TestPatternKeyAliasTemplateFollowsSelectedKey(t *testing.T) {
	server, calls := patternAliasServer(t)
	account := NewMockAccount()
	account.AddProviderWithBaseURL(schemas.OpenAI, 1, 1, server.URL)
	account.configs[schemas.OpenAI].NetworkConfig.MaxRetries = 2
	account.configs[schemas.OpenAI].NetworkConfig.RetryBackoffInitial = time.Millisecond
	account.configs[schemas.OpenAI].NetworkConfig.RetryBackoffMax = 2 * time.Millisecond
	templates := map[string]string{"sk-us": "us.", "sk-eu": "eu.", "sk-fail": "fail."}
	keys := make([]schemas.Key, 0, len(templates))
	for value, prefix := range templates {
		keys = append(keys, schemas.Key{
			ID: value, Name: value, Value: *schemas.NewSecretVar(value), Models: schemas.WhiteList{"regex:claude-.*"}, Weight: 1,
			Aliases: schemas.KeyAliases{"regex:(claude-.*)": {ModelID: prefix + "$1"}},
		})
	}
	account.SetKeysForProvider(schemas.OpenAI, keys)
	client, initErr := Init(context.Background(), schemas.BifrostConfig{Account: account, Logger: NewNoOpLogger()})
	if initErr != nil {
		t.Fatalf("Init failed: %v", initErr)
	}
	t.Cleanup(client.Shutdown)

	served := map[string]int{}
	for i := 0; i < 60; i++ {
		model := fmt.Sprintf("claude-fable-%d", i)
		resp, bifrostErr := patternAliasChat(client, model)
		got := calls()
		last := got[len(got)-1]
		if bifrostErr != nil {
			if last[1] != "fail."+model {
				t.Fatalf("request %d failed after upstream call %v", i, last)
			}
			continue
		}
		alias := resp.ExtraFields.RoutingInfo.ResolvedKeyAlias
		if alias == nil || alias.ModelID != last[1] || resp.ExtraFields.RoutingInfo.Key != last[0] {
			t.Fatalf("request %d: routing info key=%q alias=%+v, upstream call %v", i, resp.ExtraFields.RoutingInfo.Key, alias, last)
		}
		served[last[0]]++
	}
	for _, call := range calls() {
		prefix, ok := templates[call[0]]
		if !ok || !strings.HasPrefix(call[1], prefix+"claude-fable-") {
			t.Errorf("key %q sent %q, want its own template %q", call[0], call[1], prefix)
		}
	}
	if served["sk-us"] == 0 || served["sk-eu"] == 0 || served["sk-fail"] != 0 {
		t.Errorf("served per key = %v, want both healthy keys used and the failing key never", served)
	}
}

// TestKeyAliasResolvesAdvisorToolModel pins that advisor tool models follow the attempt key's alias.
func TestKeyAliasResolvesAdvisorToolModel(t *testing.T) {
	var mu sync.Mutex
	var calls [][3]string // key, request model, advisor model
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		model := gjson.GetBytes(body, "model").String()
		mu.Lock()
		calls = append(calls, [3]string{r.Header.Get("x-api-key"), model, gjson.GetBytes(body, "tools.0.model").String()})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if strings.HasPrefix(model, "fail.") {
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, `{"type":"error","error":{"type":"rate_limit_error","message":"rate limited"}}`)
			return
		}
		fmt.Fprint(w, `{"id":"msg_1","type":"message","role":"assistant","model":"m",`+
			`"content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)
	}))
	t.Cleanup(server.Close)
	lastCall := func() [3]string {
		mu.Lock()
		defer mu.Unlock()
		return calls[len(calls)-1]
	}

	const requested = "anthropic.claude-opus-5"
	newRequest := func() *schemas.BifrostResponsesRequest {
		return &schemas.BifrostResponsesRequest{
			Provider: schemas.Anthropic,
			Model:    requested,
			Input: []schemas.ResponsesMessage{{
				Role:    new(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{ContentStr: new("hi")},
			}},
			Params: &schemas.ResponsesParameters{Tools: []schemas.ResponsesTool{{
				Type:                 schemas.ResponsesToolTypeAdvisor,
				ResponsesToolAdvisor: &schemas.ResponsesToolAdvisor{Model: requested},
			}}},
			RawRequestBody: []byte(`{"model":"` + requested + `","max_tokens":64,"messages":[{"role":"user","content":"hi"}],` +
				`"tools":[{"type":"advisor_20260301","name":"advisor","model":"` + requested + `"}]}`),
		}
	}
	send := func(client *Bifrost, request *schemas.BifrostResponsesRequest, raw bool) *schemas.BifrostError {
		ctx := schemas.NewBifrostContext(context.Background(), time.Now().Add(30*time.Second))
		defer ctx.Cancel()
		if raw {
			ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, true)
		}
		_, bifrostErr := client.ResponsesRequest(ctx, request)
		return bifrostErr
	}

	t.Run("single key", func(t *testing.T) {
		account := NewMockAccount()
		account.AddProviderWithBaseURL(schemas.Anthropic, 1, 1, server.URL)
		account.configs[schemas.Anthropic].NetworkConfig.MaxRetries = 0
		account.SetKeysForProvider(schemas.Anthropic, []schemas.Key{{
			ID: "sk-alias", Value: *schemas.NewSecretVar("sk-alias"), Models: schemas.WhiteList{"*"}, Weight: 100,
			Aliases: schemas.KeyAliases{requested: {ModelID: "claude-opus-5"}},
		}})
		client, initErr := Init(context.Background(), schemas.BifrostConfig{Account: account, Logger: NewNoOpLogger()})
		if initErr != nil {
			t.Fatalf("Init failed: %v", initErr)
		}
		t.Cleanup(client.Shutdown)

		for _, raw := range []bool{false, true} {
			request := newRequest()
			if bifrostErr := send(client, request, raw); bifrostErr != nil {
				t.Fatalf("raw=%v: request failed: %s", raw, bifrostErr.Error.Message)
			}
			if got := lastCall(); got[1] != "claude-opus-5" || got[2] != "claude-opus-5" {
				t.Errorf("raw=%v: upstream model=%q advisor model=%q, want both claude-opus-5", raw, got[1], got[2])
			}
			if got := request.Params.Tools[0].ResponsesToolAdvisor.Model; got != requested {
				t.Errorf("raw=%v: caller's advisor model rewritten to %q", raw, got)
			}
			if got := gjson.GetBytes(request.RawRequestBody, "tools.0.model").String(); got != requested {
				t.Errorf("raw=%v: caller's raw advisor model rewritten to %q", raw, got)
			}
		}

		// An advisor declared in an additional_tools item is hoisted into the tools during prep.
		declared := json.RawMessage(`[{"type":"advisor","model":"` + requested + `"}]`)
		request := newRequest()
		request.Params = nil
		request.RawRequestBody = nil
		request.Input = append(request.Input, schemas.ResponsesMessage{Type: new(schemas.ResponsesMessageTypeAdditionalTools), AdditionalTools: declared})
		if bifrostErr := send(client, request, false); bifrostErr != nil {
			t.Fatalf("additional_tools: request failed: %s", bifrostErr.Error.Message)
		}
		if got := lastCall(); got[2] != "claude-opus-5" {
			t.Errorf("additional_tools: upstream advisor model=%q, want claude-opus-5", got[2])
		}
		if got := string(request.Input[1].AdditionalTools); got != string(declared) {
			t.Errorf("additional_tools: caller's declaration rewritten to %s", got)
		}
	})

	t.Run("each retry follows its key", func(t *testing.T) {
		account := NewMockAccount()
		account.AddProviderWithBaseURL(schemas.Anthropic, 1, 1, server.URL)
		account.configs[schemas.Anthropic].NetworkConfig.MaxRetries = 2
		account.configs[schemas.Anthropic].NetworkConfig.RetryBackoffInitial = time.Millisecond
		account.configs[schemas.Anthropic].NetworkConfig.RetryBackoffMax = 2 * time.Millisecond
		account.SetKeysForProvider(schemas.Anthropic, []schemas.Key{
			{ID: "sk-fail", Value: *schemas.NewSecretVar("sk-fail"), Models: schemas.WhiteList{"*"}, Weight: 1,
				Aliases: schemas.KeyAliases{requested: {ModelID: "fail.claude-opus-5"}}},
			{ID: "sk-plain", Value: *schemas.NewSecretVar("sk-plain"), Models: schemas.WhiteList{"*"}, Weight: 1},
		})
		client, initErr := Init(context.Background(), schemas.BifrostConfig{Account: account, Logger: NewNoOpLogger()})
		if initErr != nil {
			t.Fatalf("Init failed: %v", initErr)
		}
		t.Cleanup(client.Shutdown)

		for i := 0; i < 20; i++ {
			for _, raw := range []bool{false, true} {
				if bifrostErr := send(client, newRequest(), raw); bifrostErr != nil {
					t.Fatalf("raw=%v: request %d failed: %s", raw, i, bifrostErr.Error.Message)
				}
			}
		}
		mu.Lock()
		defer mu.Unlock()
		for _, call := range calls {
			if call[0] == "sk-fail" && call[2] != "fail.claude-opus-5" || call[0] == "sk-plain" && call[2] != requested {
				t.Errorf("key %q sent advisor model %q with request model %q", call[0], call[2], call[1])
			}
		}
	})
}

// customToolProvider answers with a function call to apply_patch, the way a wire that
// took the rewritten custom tool does, and records what it was sent.
type customToolProvider struct {
	stubProvider
	gotResponses *schemas.BifrostResponsesRequest
	gotChat      *schemas.BifrostChatRequest
}

func applyPatchFunctionCallResponse() *schemas.BifrostResponsesResponse {
	return &schemas.BifrostResponsesResponse{
		Status: schemas.Ptr(schemas.ResponsesResponseStatusCompleted),
		Output: []schemas.ResponsesMessage{{
			ID:   schemas.Ptr("fc_1"),
			Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
			Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{
				CallID:    schemas.Ptr("call_1"),
				Name:      schemas.Ptr("apply_patch"),
				Arguments: schemas.Ptr(`{"input":"*** Begin Patch"}`),
			},
		}},
	}
}

func (p *customToolProvider) Responses(_ *schemas.BifrostContext, _ schemas.Key, req *schemas.BifrostResponsesRequest) (*schemas.BifrostResponsesResponse, *schemas.BifrostError) {
	p.gotResponses = req
	return applyPatchFunctionCallResponse(), nil
}

func (p *customToolProvider) ChatCompletion(_ *schemas.BifrostContext, _ schemas.Key, req *schemas.BifrostChatRequest) (*schemas.BifrostChatResponse, *schemas.BifrostError) {
	p.gotChat = req
	return applyPatchFunctionCallResponse().ToBifrostChatResponse(), nil
}

// ResponsesStream replays a function-call stream through the runner it was handed and
// records what the post hooks received.
func (p *customToolProvider) ResponsesStream(ctx *schemas.BifrostContext, runner schemas.PostHookRunner, _ func(context.Context), _ schemas.Key, req *schemas.BifrostResponsesRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	p.gotResponses = req
	item := applyPatchFunctionCallResponse().Output[0]
	item.Arguments = schemas.Ptr("")
	events := []*schemas.BifrostResponsesStreamResponse{
		{Type: schemas.ResponsesStreamResponseTypeOutputItemAdded, Item: &item},
		{Type: schemas.ResponsesStreamResponseTypeFunctionCallArgumentsDelta, ItemID: item.ID, Delta: schemas.Ptr(`{"input":"*** Begin`)},
		{Type: schemas.ResponsesStreamResponseTypeFunctionCallArgumentsDelta, ItemID: item.ID, Delta: schemas.Ptr(` Patch"}`)},
		{Type: schemas.ResponsesStreamResponseTypeFunctionCallArgumentsDone, ItemID: item.ID, Arguments: schemas.Ptr(`{"input":"*** Begin Patch"}`)},
		{Type: schemas.ResponsesStreamResponseTypeCompleted, Response: applyPatchFunctionCallResponse()},
	}
	out := make(chan *schemas.BifrostStreamChunk, len(events))
	for _, event := range events {
		result, bifrostErr := runner(ctx, &schemas.BifrostResponse{ResponsesStreamResponse: event}, nil)
		if bifrostErr != nil {
			continue
		}
		out <- &schemas.BifrostStreamChunk{BifrostResponsesStreamResponse: result.ResponsesStreamResponse}
	}
	close(out)
	return out, nil
}

// stubCustomToolsRows gives openai/gpt-5 a supports_custom_tools true row; nothing else has one.
func stubCustomToolsRows(t *testing.T) {
	schemas.SetCapabilityResolver(func(provider schemas.ModelProvider, model string) *schemas.ModelCapabilities {
		if provider == schemas.OpenAI && model == "gpt-5" {
			return &schemas.ModelCapabilities{SupportsCustomTools: schemas.Ptr(true)}
		}
		return nil
	})
	t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })
}

func applyPatchResponsesRequest(provider schemas.ModelProvider, model string) *schemas.BifrostResponsesRequest {
	return &schemas.BifrostResponsesRequest{
		Provider: provider,
		Model:    model,
		Input: []schemas.ResponsesMessage{{
			Type:    schemas.Ptr(schemas.ResponsesMessageTypeMessage),
			Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("patch it")},
		}},
		Params: &schemas.ResponsesParameters{Tools: []schemas.ResponsesTool{{
			Type:        schemas.ResponsesToolTypeCustom,
			Name:        schemas.Ptr("apply_patch"),
			Description: schemas.Ptr("Apply a patch"),
			ResponsesToolCustom: &schemas.ResponsesToolCustom{Format: &schemas.ResponsesToolCustomFormat{
				Type: "grammar", Syntax: schemas.Ptr("lark"), Definition: schemas.Ptr("start: /.+/"),
			}},
		}}},
	}
}

// Without a supports_custom_tools true row, every provider gets the custom tool as a
// function tool and the client gets a custom_tool_call back, on the native Responses
// route and on the chat fallback, which used to drop the tool.
func TestDispatchResponses_CustomToolsAsFunctionsByDefault(t *testing.T) {
	stubCustomToolsRows(t)
	for _, tc := range []struct {
		name         string
		provider     schemas.ModelProvider
		model        string
		chatFallback bool
	}{
		{"anthropic native", schemas.Anthropic, "claude-sonnet-4-5", false},
		{"openai without a row", schemas.OpenAI, "gpt-4.1-mini", false},
		{"groq chat fallback", schemas.Groq, "openai/gpt-oss-120b", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			if tc.chatFallback {
				ctx.SetValue(schemas.BifrostContextKeyChangeRequestType, schemas.ChatCompletionRequest)
			}
			provider := &customToolProvider{stubProvider: stubProvider{key: tc.provider}}
			req := applyPatchResponsesRequest(tc.provider, tc.model)
			resp, bifrostErr := (&Bifrost{}).dispatchResponses(ctx, provider, &schemas.ProviderConfig{}, schemas.Key{}, req, req)
			if bifrostErr != nil {
				t.Fatalf("dispatch failed: %v", bifrostErr.Error.Message)
			}

			var sentType, sentName string
			if tc.chatFallback {
				if provider.gotChat == nil || len(provider.gotChat.Params.Tools) != 1 {
					t.Fatalf("the chat fallback must keep the tool, got %+v", provider.gotChat)
				}
				sentType, sentName = string(provider.gotChat.Params.Tools[0].Type), provider.gotChat.Params.Tools[0].Function.Name
			} else {
				sentType, sentName = string(provider.gotResponses.Params.Tools[0].Type), *provider.gotResponses.Params.Tools[0].Name
			}
			if sentType != "function" || sentName != "apply_patch" {
				t.Fatalf("want function apply_patch on the wire, got %s %s", sentType, sentName)
			}
			if req.Params.Tools[0].Type != schemas.ResponsesToolTypeCustom {
				t.Fatal("the caller's request must stay untouched")
			}

			var call *schemas.ResponsesMessage
			for i := range resp.Output {
				if resp.Output[i].Type != nil && *resp.Output[i].Type == schemas.ResponsesMessageTypeCustomToolCall {
					call = &resp.Output[i]
				}
			}
			if call == nil || call.ResponsesCustomToolCall == nil || call.ResponsesCustomToolCall.Input != "*** Begin Patch" {
				t.Fatalf("want a restored custom_tool_call with the raw input, got %+v", resp.Output)
			}
		})
	}
}

// A stored response created with a rewritten custom tool is restored on GET /v1/responses/{id},
// plain and streamed, with no prepared request to carry the names.
func TestResponsesRetrieve_RestoresCustomToolCalls(t *testing.T) {
	rewritten := providerUtils.RewriteResponsesCustomTools(nil, schemas.OpenAI, applyPatchResponsesRequest(schemas.OpenAI, "gpt-4.1"))
	tools, err := providerUtils.MarshalSorted(rewritten.Params.Tools)
	if err != nil {
		t.Fatal(err)
	}
	call := `{"id":"fc_1","type":"function_call","call_id":"call_1","name":"apply_patch","arguments":"{\"input\":\"*** Begin Patch\"}","status":"completed"}`
	stored := `{"id":"resp_1","object":"response","created_at":1,"status":"completed","model":"gpt-4.1","tools":` + string(tools) + `,"output":[` + call + `]}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("stream") != "true" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(stored))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, event := range []string{
			`{"type":"response.created","sequence_number":0,"response":` + strings.Replace(stored, `"output":[`+call+`]`, `"output":[]`, 1) + `}`,
			`{"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":` + strings.Replace(call, `{\"input\":\"*** Begin Patch\"}`, "", 1) + `}`,
			`{"type":"response.function_call_arguments.done","sequence_number":2,"output_index":0,"item_id":"fc_1","arguments":"{\"input\":\"*** Begin Patch\"}"}`,
			`{"type":"response.output_item.done","sequence_number":3,"output_index":0,"item":` + call + `}`,
			`{"type":"response.completed","sequence_number":4,"response":` + stored + `}`,
		} {
			_, _ = fmt.Fprintf(w, "data: %s\n\n", event)
		}
	}))
	t.Cleanup(server.Close)
	account := NewMockAccount()
	account.AddProviderWithBaseURL(schemas.OpenAI, 1, 10, server.URL)
	account.configs[schemas.OpenAI].NetworkConfig.AllowPrivateNetwork = true
	account.SetKeysForProvider(schemas.OpenAI, []schemas.Key{{ID: "k1", Value: *schemas.NewSecretVar("sk-one"), Models: schemas.WhiteList{"*"}, Weight: 1}})
	client := newStreamTestClient(t, account)
	isRestored := func(item *schemas.ResponsesMessage) bool {
		return item != nil && item.Type != nil && *item.Type == schemas.ResponsesMessageTypeCustomToolCall &&
			item.ResponsesCustomToolCall != nil && item.ResponsesCustomToolCall.Input == "*** Begin Patch"
	}

	resp, bifrostErr := client.ResponsesRetrieveRequest(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline),
		&schemas.BifrostResponsesRetrieveRequest{Provider: schemas.OpenAI, ResponseID: "resp_1"})
	if bifrostErr != nil {
		t.Fatalf("retrieve failed: %+v", bifrostErr.Error)
	}
	if len(resp.Output) != 1 || !isRestored(&resp.Output[0]) {
		t.Fatalf("want a restored custom_tool_call, got %+v", resp.Output)
	}

	stream, bifrostErr := client.ResponsesRetrieveStreamRequest(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline),
		&schemas.BifrostResponsesRetrieveRequest{Provider: schemas.OpenAI, ResponseID: "resp_1", Stream: schemas.Ptr(true)})
	if bifrostErr != nil {
		t.Fatalf("retrieve stream failed: %+v", bifrostErr.Error)
	}
	var inputDone, itemDone, completed bool
	for chunk := range stream {
		event := chunk.BifrostResponsesStreamResponse
		if event == nil {
			continue
		}
		switch event.Type {
		case schemas.ResponsesStreamResponseTypeFunctionCallArgumentsDelta, schemas.ResponsesStreamResponseTypeFunctionCallArgumentsDone:
			t.Fatalf("a restored call must not stream function argument events: %+v", event)
		case schemas.ResponsesStreamResponseTypeCustomToolCallInputDone:
			inputDone = event.Input != nil && *event.Input == "*** Begin Patch"
		case schemas.ResponsesStreamResponseTypeOutputItemDone:
			itemDone = isRestored(event.Item)
		case schemas.ResponsesStreamResponseTypeCompleted:
			completed = event.Response != nil && len(event.Response.Output) == 1 && isRestored(&event.Response.Output[0])
		}
	}
	if !inputDone || !itemDone || !completed {
		t.Fatalf("stream not restored: input_done=%v item_done=%v completed=%v", inputDone, itemDone, completed)
	}
}

// A model whose row says true gets the custom tool unchanged and its call is not touched.
func TestDispatchResponses_CustomToolsPassThroughWithTrueRow(t *testing.T) {
	stubCustomToolsRows(t)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	provider := &customToolProvider{stubProvider: stubProvider{key: schemas.OpenAI}}
	req := applyPatchResponsesRequest(schemas.OpenAI, "gpt-5")
	resp, bifrostErr := (&Bifrost{}).dispatchResponses(ctx, provider, &schemas.ProviderConfig{}, schemas.Key{}, req, req)
	if bifrostErr != nil {
		t.Fatalf("dispatch failed: %v", bifrostErr.Error.Message)
	}
	if got := provider.gotResponses.Params.Tools[0].Type; got != schemas.ResponsesToolTypeCustom {
		t.Fatalf("want the custom tool forwarded, got %s", got)
	}
	if got := *resp.Output[0].Type; got != schemas.ResponsesMessageTypeFunctionCall {
		t.Fatalf("a function call to a tool that was not rewritten must stay as-is, got %s", got)
	}
}

func TestDispatchResponsesStream_RestoresCustomToolCallEvents(t *testing.T) {
	stubCustomToolsRows(t)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	provider := &customToolProvider{stubProvider: stubProvider{key: schemas.Bedrock}}
	req := applyPatchResponsesRequest(schemas.Bedrock, "us.anthropic.claude-sonnet-4-5-20250929-v1:0")
	identity := func(_ *schemas.BifrostContext, r *schemas.BifrostResponse, e *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
		return r, e
	}
	stream, bifrostErr := (&Bifrost{}).dispatchResponsesStream(ctx, provider, &schemas.ProviderConfig{}, schemas.Key{}, req, identity, nil)
	if bifrostErr != nil {
		t.Fatalf("dispatch failed: %v", bifrostErr.Error.Message)
	}
	var types []schemas.ResponsesStreamResponseType
	input := ""
	for chunk := range stream {
		event := chunk.BifrostResponsesStreamResponse
		types = append(types, event.Type)
		if event.Type == schemas.ResponsesStreamResponseTypeCustomToolCallInputDone {
			input = *event.Input
		}
		if event.Type == schemas.ResponsesStreamResponseTypeCompleted && *event.Response.Output[0].Type != schemas.ResponsesMessageTypeCustomToolCall {
			t.Fatalf("the completed response must carry the custom_tool_call, got %s", *event.Response.Output[0].Type)
		}
	}
	want := []schemas.ResponsesStreamResponseType{
		schemas.ResponsesStreamResponseTypeOutputItemAdded,
		schemas.ResponsesStreamResponseTypeCustomToolCallInputDone,
		schemas.ResponsesStreamResponseTypeCompleted,
	}
	if !slices.Equal(types, want) {
		t.Fatalf("event types:\n got  %v\n want %v", types, want)
	}
	if input != "*** Begin Patch" {
		t.Fatalf("the done event must carry the raw input, got %q", input)
	}
}

// Codex sends its exec custom tool inside an additional_tools item, nested in the
// "functions" namespace. OpenAI takes additional_tools items, but a model without a
// true row must still get exec as a function tool, so the item is lifted first.
func TestPrepareResponsesRequest_CodexCustomToolInAdditionalTools(t *testing.T) {
	stubCustomToolsRows(t)
	tools := `[{"type":"namespace","name":"functions","tools":[{"type":"custom","name":"exec","description":"Run JavaScript","format":{"type":"grammar","syntax":"lark","definition":"start: /.+/"}}]}]`
	for _, tc := range []struct {
		model     string
		rewritten bool
	}{{"gpt-4.1-mini", true}, {"gpt-5", false}} {
		t.Run(tc.model, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			req := &schemas.BifrostResponsesRequest{Provider: schemas.OpenAI, Model: tc.model, Input: []schemas.ResponsesMessage{
				{Type: schemas.Ptr(schemas.ResponsesMessageTypeAdditionalTools), AdditionalTools: []byte(tools)},
			}}
			prepared, bifrostErr := prepareResponsesRequest(ctx, &schemas.ProviderConfig{}, stubProvider{key: schemas.OpenAI}, schemas.Key{}, req)
			if bifrostErr != nil {
				t.Fatalf("prepare failed: %v", bifrostErr.Error.Message)
			}
			if !tc.rewritten {
				if prepared.CustomToolNames != nil || len(prepared.Input) != 1 {
					t.Fatalf("a model with a true row keeps the additional_tools item, got %+v", prepared)
				}
				return
			}
			if len(prepared.Input) != 0 || prepared.Params == nil || len(prepared.Params.Tools) != 1 {
				t.Fatalf("want exec lifted to the top level, got input %d tools %+v", len(prepared.Input), prepared.Params)
			}
			exec := prepared.Params.Tools[0]
			if exec.Type != schemas.ResponsesToolTypeFunction || *exec.Name != "exec" {
				t.Fatalf("want function exec, got %s %v", exec.Type, exec.Name)
			}
			if _, ok := prepared.CustomToolNames["exec"]; !ok {
				t.Fatalf("exec must be restored on the way out, got %v", prepared.CustomToolNames)
			}
		})
	}
}

// The chat route rewrites too, for every provider without a true row.
func TestPrepareChatRequest_CustomToolsAsFunctionsByDefault(t *testing.T) {
	stubCustomToolsRows(t)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	chat := func(provider schemas.ModelProvider, model string) *schemas.BifrostChatRequest {
		return &schemas.BifrostChatRequest{Provider: provider, Model: model, Params: &schemas.ChatParameters{Tools: []schemas.ChatTool{{
			Type:   schemas.ChatToolTypeCustom,
			Custom: &schemas.ChatToolCustom{Name: "ApplyPatch", Format: &schemas.ChatToolCustomFormat{Type: "text"}},
		}}}}
	}
	for _, provider := range []schemas.ModelProvider{schemas.Anthropic, schemas.Groq, schemas.Gemini, schemas.Bedrock} {
		prepared := prepareChatRequest(ctx, nil, provider, chat(provider, "some-model"))
		tool := prepared.Params.Tools[0]
		if tool.Type != schemas.ChatToolTypeFunction || tool.Function == nil || tool.Function.Name != "ApplyPatch" {
			t.Fatalf("%s: want function ApplyPatch, got %+v", provider, tool)
		}
	}
	supported := chat(schemas.OpenAI, "gpt-5")
	if got := prepareChatRequest(ctx, nil, schemas.OpenAI, supported).Params.Tools[0].Type; got != schemas.ChatToolTypeCustom {
		t.Fatalf("a model with a true row keeps the custom tool, got %s", got)
	}
}

// countTokensProvider records the count tokens and compaction requests it was sent.
type countTokensProvider struct {
	stubProvider
	gotCount      *schemas.BifrostResponsesRequest
	gotCompaction *schemas.BifrostCompactionRequest
	compactOutput []schemas.ResponsesMessage
}

func (p *countTokensProvider) CountTokens(_ *schemas.BifrostContext, _ schemas.Key, req *schemas.BifrostResponsesRequest) (*schemas.BifrostCountTokensResponse, *schemas.BifrostError) {
	p.gotCount = req
	return &schemas.BifrostCountTokensResponse{}, nil
}

func (p *countTokensProvider) Compaction(_ *schemas.BifrostContext, _ schemas.Key, req *schemas.BifrostCompactionRequest) (*schemas.BifrostCompactionResponse, *schemas.BifrostError) {
	p.gotCompaction = req
	return &schemas.BifrostCompactionResponse{Output: p.compactOutput}, nil
}

// handleCountTokens runs one count tokens attempt and returns what the provider received.
func handleCountTokens(t *testing.T, ctx *schemas.BifrostContext, config *schemas.ProviderConfig, req *schemas.BifrostResponsesRequest) *schemas.BifrostResponsesRequest {
	t.Helper()
	provider := &countTokensProvider{stubProvider: stubProvider{key: req.Provider}}
	msg := &ChannelMessage{Context: ctx, BifrostRequest: schemas.BifrostRequest{RequestType: schemas.CountTokensRequest, CountTokensRequest: req}}
	if _, bifrostErr := (&Bifrost{}).handleProviderRequest(provider, config, msg, schemas.Key{}, nil); bifrostErr != nil {
		t.Fatalf("count tokens failed: %v", bifrostErr.Error.Message)
	}
	if provider.gotCount == nil {
		t.Fatal("the provider never received the count tokens request")
	}
	return provider.gotCount
}

// Count tokens must measure the request dispatch would send. It used to reach OpenAI's
// converter, which rewrote custom tools for pre-GPT-5 models; moving the rewrite to
// prepareResponsesRequest left count tokens sending custom tools those models reject.
func TestCountTokens_CustomToolsAsFunctionsByDefault(t *testing.T) {
	stubCustomToolsRows(t)
	for _, tc := range []struct {
		provider  schemas.ModelProvider
		model     string
		rewritten bool
	}{
		{schemas.OpenAI, "gpt-4.1-mini", true},
		{schemas.Anthropic, "claude-sonnet-4-5", true},
		{schemas.Bedrock, "us.anthropic.claude-sonnet-4-5-20250929-v1:0", true},
		{schemas.OpenAI, "gpt-5", false},
	} {
		t.Run(string(tc.provider)+"/"+tc.model, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			req := applyPatchResponsesRequest(tc.provider, tc.model)
			req.Params.ToolChoice = &schemas.ResponsesToolChoice{ResponsesToolChoiceStruct: &schemas.ResponsesToolChoiceStruct{
				Type: schemas.ResponsesToolChoiceTypeCustom, Name: schemas.Ptr("apply_patch"),
			}}
			req.Input = append(req.Input, schemas.ResponsesMessage{
				Type: schemas.Ptr(schemas.ResponsesMessageTypeCustomToolCall),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID: schemas.Ptr("call_1"), Name: schemas.Ptr("apply_patch"),
					ResponsesCustomToolCall: &schemas.ResponsesCustomToolCall{Input: "*** Begin Patch"},
				},
			})
			got := handleCountTokens(t, ctx, &schemas.ProviderConfig{}, req)

			tool, choice, call := got.Params.Tools[0], got.Params.ToolChoice.ResponsesToolChoiceStruct, got.Input[1]
			if !tc.rewritten {
				if tool.Type != schemas.ResponsesToolTypeCustom || *call.Type != schemas.ResponsesMessageTypeCustomToolCall {
					t.Fatalf("a model with a true row keeps custom tools and calls, got %s / %s", tool.Type, *call.Type)
				}
				return
			}
			if tool.Type != schemas.ResponsesToolTypeFunction || *tool.Name != "apply_patch" {
				t.Fatalf("want function apply_patch counted, got %s %v", tool.Type, tool.Name)
			}
			if choice.Type != schemas.ResponsesToolChoiceTypeFunction {
				t.Fatalf("want the custom choice pointed at the function, got %s", choice.Type)
			}
			if *call.Type != schemas.ResponsesMessageTypeFunctionCall || call.Arguments == nil || *call.Arguments != `{"input":"*** Begin Patch"}` {
				t.Fatalf("want the replayed call counted as a function call, got %s %v", *call.Type, call.Arguments)
			}
			if req.Params.Tools[0].Type != schemas.ResponsesToolTypeCustom || *req.Input[1].Type != schemas.ResponsesMessageTypeCustomToolCall {
				t.Fatal("the caller's request must stay untouched, since fallbacks re-run the preparation")
			}
		})
	}
}

// Codex declares exec inside an additional_tools item; count tokens lifts it out and
// rewrites it, like dispatch, instead of sending the custom tool in the raw item.
func TestCountTokens_CodexCustomToolInAdditionalTools(t *testing.T) {
	stubCustomToolsRows(t)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	tools := `[{"type":"namespace","name":"functions","tools":[{"type":"custom","name":"exec","description":"Run JavaScript","format":{"type":"grammar","syntax":"lark","definition":"start: /.+/"}}]}]`
	req := &schemas.BifrostResponsesRequest{Provider: schemas.OpenAI, Model: "gpt-4.1-mini", Input: []schemas.ResponsesMessage{
		{Type: schemas.Ptr(schemas.ResponsesMessageTypeAdditionalTools), AdditionalTools: []byte(tools)},
	}}
	got := handleCountTokens(t, ctx, &schemas.ProviderConfig{}, req)
	if len(got.Input) != 0 || got.Params == nil || len(got.Params.Tools) != 1 {
		t.Fatalf("want exec lifted to the top level, got input %d params %+v", len(got.Input), got.Params)
	}
	if exec := got.Params.Tools[0]; exec.Type != schemas.ResponsesToolTypeFunction || *exec.Name != "exec" {
		t.Fatalf("want function exec, got %s %v", exec.Type, exec.Name)
	}
}

// Namespaces are flattened for count tokens on wires without namespace support, as for dispatch.
func TestCountTokens_FlattensNamespaceTools(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	req := &schemas.BifrostResponsesRequest{Provider: schemas.Anthropic, Model: "claude-sonnet-4-5", Params: &schemas.ResponsesParameters{Tools: []schemas.ResponsesTool{{
		Type: schemas.ResponsesToolTypeNamespace,
		Name: schemas.Ptr("clock"),
		ResponsesToolNamespace: &schemas.ResponsesToolNamespace{Tools: []schemas.ResponsesTool{{
			Type: schemas.ResponsesToolTypeFunction, Name: schemas.Ptr("sleep"), ResponsesToolFunction: &schemas.ResponsesToolFunction{},
		}}},
	}}}}
	got := handleCountTokens(t, ctx, &schemas.ProviderConfig{}, req)
	for _, tool := range got.Params.Tools {
		if tool.Type == schemas.ResponsesToolTypeNamespace {
			t.Fatalf("namespace sent to a wire without namespace support: %+v", got.Params.Tools)
		}
	}
}

// Prompt-cache breakpoints change no token count, so count tokens does not inject them;
// the billing header is part of the measured request, so it is restored.
func TestCountTokens_SkipsPromptCacheInjectionKeepsBillingHeader(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	got := handleCountTokens(t, ctx, promptCacheOn(), responsesReqWithText("stable prefix"))
	if got.Input[0].Content.ContentBlocks[0].CacheControl != nil {
		t.Fatal("count tokens must not inject prompt-cache breakpoints")
	}

	ctx, req := billingHeaderRequest(t)
	req.Provider, req.Model = schemas.Anthropic, "claude-sonnet-4"
	got = handleCountTokens(t, ctx, &schemas.ProviderConfig{}, req)
	if blocks := got.Input[0].Content.ContentBlocks; len(blocks) != 2 || *blocks[0].Text != billingHeaderFixture {
		t.Fatalf("want the billing header restored into the counted system message, got %+v", blocks)
	}
}

// Compaction replays the conversation, so custom calls in it are sent as function calls
// to a model without a true row, and come back as custom calls.
func TestCompaction_ReplayedCustomCallsAsFunctions(t *testing.T) {
	stubCustomToolsRows(t)
	customCall := func() schemas.ResponsesMessage {
		return schemas.ResponsesMessage{
			Type: schemas.Ptr(schemas.ResponsesMessageTypeCustomToolCall),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{
				CallID: schemas.Ptr("call_1"), Name: schemas.Ptr("apply_patch"),
				ResponsesCustomToolCall: &schemas.ResponsesCustomToolCall{Input: "*** Begin Patch"},
			},
		}
	}
	for _, tc := range []struct {
		provider  schemas.ModelProvider
		model     string
		rewritten bool
	}{{schemas.XAI, "grok-4", true}, {schemas.OpenAI, "gpt-5", false}} {
		t.Run(string(tc.provider), func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			req := &schemas.BifrostCompactionRequest{Provider: tc.provider, Model: tc.model, Input: []schemas.ResponsesMessage{customCall()}}
			echoed := applyPatchFunctionCallResponse().Output
			provider := &countTokensProvider{stubProvider: stubProvider{key: tc.provider}, compactOutput: echoed}
			msg := &ChannelMessage{Context: ctx, BifrostRequest: schemas.BifrostRequest{RequestType: schemas.CompactionRequest, CompactionRequest: req}}
			resp, bifrostErr := (&Bifrost{}).handleProviderRequest(provider, &schemas.ProviderConfig{}, msg, schemas.Key{}, nil)
			if bifrostErr != nil {
				t.Fatalf("compaction failed: %v", bifrostErr.Error.Message)
			}
			sent, out := *provider.gotCompaction.Input[0].Type, *resp.CompactionResponse.Output[0].Type
			if !tc.rewritten {
				if sent != schemas.ResponsesMessageTypeCustomToolCall || out != schemas.ResponsesMessageTypeFunctionCall {
					t.Fatalf("a model with a true row is left alone, sent %s got %s", sent, out)
				}
				return
			}
			if sent != schemas.ResponsesMessageTypeFunctionCall {
				t.Fatalf("want the replayed custom call sent as a function call, got %s", sent)
			}
			if out != schemas.ResponsesMessageTypeCustomToolCall || resp.CompactionResponse.Output[0].ResponsesCustomToolCall.Input != "*** Begin Patch" {
				t.Fatalf("want a function call kept by compaction restored, got %+v", resp.CompactionResponse.Output[0])
			}
			if *req.Input[0].Type != schemas.ResponsesMessageTypeCustomToolCall {
				t.Fatal("the caller's request must stay untouched")
			}
		})
	}
}

// grammarLimitRequest is a chat request for the structured-output grammar-limit retry tests.
func grammarLimitRequest(requestType schemas.RequestType) *schemas.BifrostRequest {
	return &schemas.BifrostRequest{
		RequestType: requestType,
		ChatRequest: &schemas.BifrostChatRequest{
			Provider: schemas.Bedrock,
			Model:    "us.anthropic.claude-sonnet-4-5-20250929-v1:0",
			Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Invent an invoice.")}}},
		},
	}
}

func grammarLimitError() *schemas.BifrostError {
	return &schemas.BifrostError{
		StatusCode: schemas.Ptr(400),
		Error:      &schemas.ErrorField{Message: "The model returned the following errors: The compiled grammar is too large, which would cause performance issues."},
	}
}

// TestExecuteRequestWithRetries_GrammarLimitRetriesOnceWithTool pins the one re-send after a provider
// marks a native structured-output request as rejected for grammar size: granted at MaxRetries 0,
// immediate, on the same key, with the context switched to force the synthetic tool.
func TestExecuteRequestWithRetries_GrammarLimitRetriesOnceWithTool(t *testing.T) {
	for _, requestType := range []schemas.RequestType{schemas.ChatCompletionRequest, schemas.ChatCompletionStreamRequest} {
		t.Run(string(requestType), func(t *testing.T) {
			config := createTestConfig(0, 3*time.Second, 3*time.Second)
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			ctx.SetValue(schemas.BifrostContextKeyTracer, &schemas.NoOpTracer{})
			logger := NewDefaultLogger(schemas.LogLevelError)

			callCount := 0
			var secondState any
			handler := func(_ schemas.Key) (string, *schemas.BifrostError) {
				callCount++
				if callCount == 1 {
					ctx.SetValue(schemas.BifrostContextKeyStructuredOutputGrammarRetry, schemas.StructuredOutputGrammarRejected)
					return "", grammarLimitError()
				}
				secondState = ctx.Value(schemas.BifrostContextKeyStructuredOutputGrammarRetry)
				return "success", nil
			}

			start := time.Now()
			result, err := executeRequestWithRetries(ctx, config, handler, nil,
				requestType, schemas.Bedrock, "us.anthropic.claude-sonnet-4-5-20250929-v1:0", grammarLimitRequest(requestType), logger)
			elapsed := time.Since(start)

			if err != nil {
				t.Fatalf("expected the tool-path retry to succeed, got %v", err)
			}
			if result != "success" || callCount != 2 {
				t.Fatalf("expected success on the 2nd attempt, got %q after %d attempts", result, callCount)
			}
			if secondState != schemas.StructuredOutputForceTool {
				t.Fatalf("second attempt must force the synthetic tool, context held %v", secondState)
			}
			if elapsed > time.Second {
				t.Fatalf("the tool-path retry must skip the %s backoff, took %s", config.NetworkConfig.RetryBackoffInitial, elapsed)
			}
			if got := ctx.Value(schemas.BifrostContextKeyNumberOfRetries); got != 1 {
				t.Fatalf("expected number_of_retries 1, got %v", got)
			}
		})
	}
}

// TestExecuteRequestWithRetries_GrammarLimitRetryRunsOnce: a tool-path attempt that fails too returns
// its own error, and the provider cannot re-mark it since it carries no outputConfig.
func TestExecuteRequestWithRetries_GrammarLimitRetryRunsOnce(t *testing.T) {
	config := createTestConfig(0, time.Millisecond, time.Millisecond)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyTracer, &schemas.NoOpTracer{})
	logger := NewDefaultLogger(schemas.LogLevelError)

	callCount := 0
	second := &schemas.BifrostError{StatusCode: schemas.Ptr(400), Error: &schemas.ErrorField{Message: "tool path failed"}}
	handler := func(_ schemas.Key) (string, *schemas.BifrostError) {
		callCount++
		if ctx.Value(schemas.BifrostContextKeyStructuredOutputGrammarRetry) == nil {
			ctx.SetValue(schemas.BifrostContextKeyStructuredOutputGrammarRetry, schemas.StructuredOutputGrammarRejected)
			return "", grammarLimitError()
		}
		return "", second
	}

	_, err := executeRequestWithRetries(ctx, config, handler, nil,
		schemas.ChatCompletionRequest, schemas.Bedrock, "us.anthropic.claude-sonnet-4-5-20250929-v1:0", grammarLimitRequest(schemas.ChatCompletionRequest), logger)
	if err == nil || err.Error == nil || err.Error.Message != "tool path failed" {
		t.Fatalf("expected the tool-path attempt's error, got %+v", err)
	}
	if callCount != 2 {
		t.Fatalf("expected exactly 2 attempts, got %d", callCount)
	}
}

// TestExecuteRequestWithRetries_GrammarLimitRetryBoundedWhenRemarked: a body the converter does not
// build (raw body, outputConfig passed through extra params) is marked again; it still gets one retry.
func TestExecuteRequestWithRetries_GrammarLimitRetryBoundedWhenRemarked(t *testing.T) {
	config := createTestConfig(0, time.Millisecond, time.Millisecond)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyTracer, &schemas.NoOpTracer{})
	logger := NewDefaultLogger(schemas.LogLevelError)

	callCount := 0
	handler := func(_ schemas.Key) (string, *schemas.BifrostError) {
		callCount++
		if callCount > 10 {
			return "stopped a runaway loop", nil
		}
		ctx.SetValue(schemas.BifrostContextKeyStructuredOutputGrammarRetry, schemas.StructuredOutputGrammarRejected)
		return "", grammarLimitError()
	}

	_, err := executeRequestWithRetries(ctx, config, handler, nil,
		schemas.ChatCompletionRequest, schemas.Bedrock, "us.anthropic.claude-sonnet-4-5-20250929-v1:0", grammarLimitRequest(schemas.ChatCompletionRequest), logger)
	if callCount != 2 {
		t.Fatalf("expected exactly 2 attempts, got %d", callCount)
	}
	if err == nil {
		t.Fatal("expected the second rejection to be returned")
	}
}

// TestExecuteRequestWithRetries_GrammarLimitUnmarkedNotRetried: the same 400 without the provider's
// mark (a tool-path request, or any other client error) is returned as is.
func TestExecuteRequestWithRetries_GrammarLimitUnmarkedNotRetried(t *testing.T) {
	config := createTestConfig(0, time.Millisecond, time.Millisecond)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyTracer, &schemas.NoOpTracer{})
	logger := NewDefaultLogger(schemas.LogLevelError)

	callCount := 0
	handler := func(_ schemas.Key) (string, *schemas.BifrostError) {
		callCount++
		return "", grammarLimitError()
	}

	if _, err := executeRequestWithRetries(ctx, config, handler, nil,
		schemas.ChatCompletionRequest, schemas.Bedrock, "us.anthropic.claude-sonnet-4-5-20250929-v1:0", grammarLimitRequest(schemas.ChatCompletionRequest), logger); err == nil {
		t.Fatal("expected the 400 to be returned")
	}
	if callCount != 1 {
		t.Fatalf("expected a single attempt, got %d", callCount)
	}
}

// plainFileProvider is a provider that does not stream uploads (no FileSourceUploader).
type plainFileProvider struct{ schemas.Provider }

// streamingFileProvider is a provider that streams BifrostFileUploadRequest.FileSource.
type streamingFileProvider struct{ schemas.Provider }

func (streamingFileProvider) UploadsFileSource() {}

// openCountingSource is a BodySource that counts Open calls, to assert a file is not read.
type openCountingSource struct {
	schemas.BodySource
	opens int
}

func (s *openCountingSource) Open() (io.ReadCloser, error) {
	s.opens++
	return s.BodySource.Open()
}

// TestPrepareFileUploadContent asserts an upload passed as a FileSource is read into File only
// for a provider that needs the bytes, and is left as a handle for one that streams it.
func TestPrepareFileUploadContent(t *testing.T) {
	newReq := func() *schemas.BifrostFileUploadRequest {
		return &schemas.BifrostFileUploadRequest{FileSource: schemas.NewBytesBodySource([]byte("file-bytes"))}
	}

	req := newReq()
	if err := prepareFileUploadContent(plainFileProvider{}, req); err != nil {
		t.Fatalf("plain provider: %v", err.Error.Message)
	}
	if string(req.File) != "file-bytes" {
		t.Errorf("plain provider: File = %q, want the source read into memory", req.File)
	}

	source := &openCountingSource{BodySource: schemas.NewBytesBodySource([]byte("file-bytes"))}
	req = &schemas.BifrostFileUploadRequest{FileSource: source}
	if err := prepareFileUploadContent(streamingFileProvider{}, req); err != nil {
		t.Fatalf("streaming provider: %v", err.Error.Message)
	}
	if req.File != nil {
		t.Errorf("streaming provider: File = %q, want nil (the file must stay a stream)", req.File)
	}
	if req.FileSource != schemas.BodySource(source) {
		t.Errorf("streaming provider: FileSource = %v, want the caller's source kept for the provider to stream", req.FileSource)
	}
	if source.opens != 0 {
		t.Errorf("streaming provider: the source was opened %d times, want 0 (preparation must not read the file)", source.opens)
	}

	req = &schemas.BifrostFileUploadRequest{File: []byte("sdk-bytes")}
	if err := prepareFileUploadContent(plainFileProvider{}, req); err != nil || string(req.File) != "sdk-bytes" {
		t.Errorf("File set by a Go SDK caller must be left as is, got %q", req.File)
	}

	// FileSource is used instead of File, for every provider: a provider that needs bytes must
	// read the source even when File already holds other bytes, as OpenAI streams the source.
	// The source is cleared once read, so a retry or fallback reuses File instead of reading again.
	req = &schemas.BifrostFileUploadRequest{File: []byte("stale"), FileSource: schemas.NewBytesBodySource([]byte("from source"))}
	if err := prepareFileUploadContent(plainFileProvider{}, req); err != nil {
		t.Fatalf("plain provider with File and FileSource: %v", err.Error.Message)
	}
	if string(req.File) != "from source" || req.FileSource != nil {
		t.Errorf("plain provider with File and FileSource: File = %q, FileSource set = %v; want the source's bytes and the source cleared", req.File, req.FileSource != nil)
	}
	got, readErr := schemas.ReadBodySource(providerUtils.FileUploadSource(req))
	if readErr != nil || string(got) != "from source" {
		t.Errorf("a fallback to a streaming provider would send %q, want the same bytes", got)
	}
}

func (streamingFileProvider) SendsPassthroughBodySource() {}

// TestPreparePassthroughBody asserts a passthrough body passed as a BodySource is read into Body
// only for a provider that needs the bytes, and stays a stream for one that sends it.
func TestPreparePassthroughBody(t *testing.T) {
	newReq := func() *schemas.BifrostPassthroughRequest {
		return &schemas.BifrostPassthroughRequest{BodySource: schemas.NewBytesBodySource([]byte("form-bytes"))}
	}

	req := newReq()
	if err := preparePassthroughBody(plainFileProvider{}, req); err != nil {
		t.Fatalf("plain provider: %v", err.Error.Message)
	}
	if string(req.Body) != "form-bytes" {
		t.Errorf("plain provider: Body = %q, want the source read into memory", req.Body)
	}

	req = newReq()
	if err := preparePassthroughBody(streamingFileProvider{}, req); err != nil {
		t.Fatalf("streaming provider: %v", err.Error.Message)
	}
	if req.Body != nil {
		t.Errorf("streaming provider: Body = %q, want nil (the body must stay a stream)", req.Body)
	}

	req = &schemas.BifrostPassthroughRequest{Body: []byte(`{"model":"gpt-4o"}`)}
	if err := preparePassthroughBody(plainFileProvider{}, req); err != nil || string(req.Body) != `{"model":"gpt-4o"}` {
		t.Errorf("a JSON Body must be left as is, got %q", req.Body)
	}
}

// Pin image delivery through real core dispatch, including custom/built-in
// Responses fallback and both streaming modes, against a strict Chat wire.
func TestChatToolImages(t *testing.T) {
	const firstImage = "data:image/png;base64,aW1hZ2UtYQ=="
	const secondImage = "data:image/png;base64,aW1hZ2UtYg=="
	type capturedRequest struct {
		path string
		body []byte
	}
	captures := make(chan capturedRequest, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		// Never block the handler: a subtest that fails before reading its capture
		// would otherwise stall every later request.
		select {
		case captures <- capturedRequest{r.URL.Path, body}:
		default:
		}
		for _, message := range gjson.GetBytes(body, "messages").Array() {
			if message.Get("role").String() != "tool" || !message.Get("content").IsArray() {
				continue
			}
			for _, part := range message.Get("content").Array() {
				if part.Get("type").String() != "text" {
					w.WriteHeader(http.StatusBadRequest)
					fmt.Fprint(w, `{"error":{"message":"tool content must contain text only"}}`)
					return
				}
			}
		}
		streaming := gjson.GetBytes(body, "stream").Bool()
		if r.URL.Path == "/v1/responses" {
			response := `{"id":"resp_capture","object":"response","created_at":1,"model":"vision","status":"completed","output":[{"type":"message","id":"msg_capture","role":"assistant","status":"completed","content":[{"type":"output_text","text":"captured","annotations":[]}]}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`
			if streaming {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprintf(w, "event: response.created\ndata: {\"type\":\"response.created\",\"sequence_number\":0,\"response\":%s}\n\nevent: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":1,\"response\":%s}\n\n", response, response)
			} else {
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, response)
			}
			return
		}
		if streaming {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, `data: {"id":"chatcmpl_capture","object":"chat.completion.chunk","created":1,"model":"vision","choices":[{"index":0,"delta":{"role":"assistant","content":"captured"},"finish_reason":null}]}`+"\n\n")
			fmt.Fprint(w, `data: {"id":"chatcmpl_capture","object":"chat.completion.chunk","created":1,"model":"vision","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`+"\n\ndata: [DONE]\n\n")
		} else {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"id":"chatcmpl_capture","object":"chat.completion","created":1,"model":"vision","choices":[{"index":0,"message":{"role":"assistant","content":"captured"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
		}
	}))
	t.Cleanup(upstream.Close)
	// Ollama and SGL serve text-only models too; with no datasheet record saying
	// the model takes images they keep the placeholder and get no extra user turn.
	cases := []struct {
		name                           string
		provider                       schemas.ModelProvider
		responses, native, placeholder bool
	}{
		{"custom direct Chat", "custom_chat", false, false, false},
		{"custom Responses fallback", "custom_chat", true, false, false},
		{"strict OpenAI Chat", schemas.OpenAI, false, false, false},
		{"Ollama Responses fallback", schemas.Ollama, true, false, true},
		{"SGL Responses fallback", schemas.SGL, true, false, true},
		{"custom native Responses", "custom_native", true, true, false},
	}
	account := NewMockAccount()
	for _, tc := range cases {
		account.AddProviderWithBaseURL(tc.provider, 1, 10, upstream.URL)
		account.configs[tc.provider].NetworkConfig.MaxRetries = 0
		account.configs[tc.provider].NetworkConfig.AllowPrivateNetwork = true
		key := schemas.Key{ID: "key-" + string(tc.provider), Value: *schemas.NewSecretVar("dummy-test-key"), Models: schemas.WhiteList{"*"}, Weight: 1}
		switch tc.provider {
		case "custom_chat", "custom_native":
			account.SetCustomProviderConfig(tc.provider, &schemas.CustomProviderConfig{BaseProviderType: schemas.OpenAI, AllowedRequests: &schemas.AllowedRequests{ChatCompletion: true, ChatCompletionStream: true, Responses: tc.native, ResponsesStream: tc.native}})
		case schemas.Ollama:
			key.OllamaKeyConfig = &schemas.OllamaKeyConfig{URL: *schemas.NewSecretVar(upstream.URL)}
		case schemas.SGL:
			key.SGLKeyConfig = &schemas.SGLKeyConfig{URL: *schemas.NewSecretVar(upstream.URL)}
		}
		account.SetKeysForProvider(tc.provider, []schemas.Key{key})
	}
	client, err := Init(context.Background(), schemas.BifrostConfig{Account: account, Logger: NewNoOpLogger()})
	require.NoError(t, err)
	t.Cleanup(client.Shutdown)
	for _, tc := range cases {
		for _, streaming := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, streaming), func(t *testing.T) {
				select {
				case <-captures: // a capture left by an earlier failed subtest
				default:
				}
				ctx := schemas.NewBifrostContext(context.Background(), time.Now().Add(10*time.Second))
				defer ctx.Cancel()
				assistant := &schemas.ChatAssistantMessage{}
				chat := &schemas.BifrostChatRequest{Provider: tc.provider, Model: "vision", Input: []schemas.ChatMessage{
					{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Read both images")}},
					{Role: schemas.ChatMessageRoleAssistant, ChatAssistantMessage: assistant},
				}}
				for _, image := range []struct{ id, url string }{{"call_a", firstImage}, {"call_b", secondImage}} {
					assistant.ToolCalls = append(assistant.ToolCalls, schemas.ChatAssistantMessageToolCall{ID: schemas.Ptr(image.id), Type: schemas.Ptr("function"), Function: schemas.ChatAssistantMessageToolCallFunction{Name: schemas.Ptr("read"), Arguments: `{}`}})
					chat.Input = append(chat.Input, schemas.ChatMessage{Role: schemas.ChatMessageRoleTool, ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: schemas.Ptr(image.id)}, Content: &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{{Type: schemas.ChatContentBlockTypeImage, ImageURLStruct: &schemas.ChatInputImage{URL: image.url}}}}})
				}
				before, err := schemas.MarshalSorted(chat.Input)
				require.NoError(t, err)
				if streaming {
					var stream chan *schemas.BifrostStreamChunk
					var bifrostErr *schemas.BifrostError
					if tc.responses {
						stream, bifrostErr = client.ResponsesStreamRequest(ctx, chat.ToResponsesRequest())
					} else {
						stream, bifrostErr = client.ChatCompletionStreamRequest(ctx, chat)
					}
					require.Nil(t, bifrostErr)
					completed := false
					for chunk := range stream {
						require.Nil(t, chunk.BifrostError)
						if response := chunk.BifrostResponsesStreamResponse; response != nil && response.Type == schemas.ResponsesStreamResponseTypeCompleted {
							completed = true
						}
						if response := chunk.BifrostChatResponse; response != nil {
							for _, choice := range response.Choices {
								if choice.FinishReason != nil && *choice.FinishReason == "stop" {
									completed = true
								}
							}
						}
					}
					require.True(t, completed, "stream closed without completion")
				} else {
					var response any
					var bifrostErr *schemas.BifrostError
					if tc.responses {
						response, bifrostErr = client.ResponsesRequest(ctx, chat.ToResponsesRequest())
					} else {
						response, bifrostErr = client.ChatCompletionRequest(ctx, chat)
					}
					require.Nil(t, bifrostErr)
					wire, err := schemas.MarshalSorted(response)
					require.NoError(t, err)
					require.Contains(t, string(wire), "captured")
				}
				var captured capturedRequest
				select {
				case captured = <-captures:
				case <-ctx.Done():
					t.Fatal("no upstream request captured")
				}
				var images []string
				if tc.native {
					require.Equal(t, "/v1/responses", captured.path)
					require.False(t, gjson.GetBytes(captured.body, "messages").Exists())
					for _, item := range gjson.GetBytes(captured.body, "input").Array() {
						if item.Get("type").String() != "function_call_output" {
							continue
						}
						for _, part := range item.Get("output").Array() {
							if part.Get("type").String() == "input_image" {
								images = append(images, part.Get("image_url").String())
							}
						}
					}
				} else if tc.placeholder {
					require.Equal(t, "/v1/chat/completions", captured.path)
					messages := gjson.GetBytes(captured.body, "messages").Array()
					require.Len(t, messages, 4, "no user turn may be added: %s", captured.body)
					for i, id := range []string{"call_a", "call_b"} {
						tool := messages[2+i]
						require.Equal(t, id, tool.Get("tool_call_id").String())
						require.Equal(t, "[image/png, 9 bytes returned by the tool, not shown]", tool.Get("content").String(), string(captured.body))
					}
					require.NotContains(t, string(captured.body), "image_url")
					after, err := schemas.MarshalSorted(chat.Input)
					require.NoError(t, err)
					require.Equal(t, string(before), string(after), "dispatch mutated the caller's history")
					return
				} else {
					require.Equal(t, "/v1/chat/completions", captured.path)
					messages := gjson.GetBytes(captured.body, "messages").Array()
					require.Len(t, messages, 5, string(captured.body))
					require.Equal(t, "tool", messages[2].Get("role").String())
					require.Equal(t, "call_a", messages[2].Get("tool_call_id").String())
					require.Equal(t, "tool", messages[3].Get("role").String())
					require.Equal(t, "call_b", messages[3].Get("tool_call_id").String())
					require.Equal(t, "user", messages[4].Get("role").String())
					parts := messages[4].Get("content").Array()
					require.Len(t, parts, 4)
					require.Equal(t, "Images returned by tool call call_a:", parts[0].Get("text").String())
					require.Equal(t, "Images returned by tool call call_b:", parts[2].Get("text").String())
					for _, part := range parts {
						if part.Get("type").String() == "image_url" {
							images = append(images, part.Get("image_url.url").String())
						}
					}
				}
				require.Equal(t, []string{firstImage, secondImage}, images, string(captured.body))
				after, err := schemas.MarshalSorted(chat.Input)
				require.NoError(t, err)
				require.Equal(t, string(before), string(after), "dispatch mutated the caller's history")
			})
		}
	}
}

// keyServiceTierUpstream answers OpenAI chat completions, recording which API key each call
// carried and the service_tier on its body; keys in rateLimited get a 429.
type keyServiceTierUpstream struct {
	mu          sync.Mutex
	calls       []string // "<api key>:<service_tier>"
	rateLimited map[string]bool
}

func (u *keyServiceTierUpstream) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		apiKey := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		u.mu.Lock()
		u.calls = append(u.calls, apiKey+":"+gjson.GetBytes(body, "service_tier").String())
		u.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if u.rateLimited[apiKey] {
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, `{"error":{"message":"Resource exhausted. Please try again later.","type":"rate_limit_error"}}`)
			return
		}
		fmt.Fprintf(w, `{"id":"c1","object":"chat.completion","created":1,"model":%q,"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`, gjson.GetBytes(body, "model").String())
	}
}

// TestKeyServiceTier pins the key and alias service_tier end to end on the wire: a weight-0
// spare key with a tier serves only after the weighted key is rate limited, an alias tier
// overrides its key's, a key or alias tier overrides the one the caller sends, and the
// caller's tier passes through only when neither sets one.
func TestKeyServiceTier(t *testing.T) {
	priority := schemas.BifrostServiceTierPriority
	flex := schemas.BifrostServiceTierFlex
	standardKey := schemas.Key{ID: "standard", Value: *schemas.NewSecretVar("sk-standard"), Models: schemas.WhiteList{"*"}, Weight: 1}
	priorityKey := schemas.Key{ID: "priority", Value: *schemas.NewSecretVar("sk-priority"), Models: schemas.WhiteList{"*"}, Weight: 0, ServiceTier: &priority}

	run := func(t *testing.T, keys []schemas.Key, rateLimited map[string]bool, req *schemas.BifrostChatRequest) ([]string, *schemas.BifrostError) {
		t.Helper()
		upstream := &keyServiceTierUpstream{rateLimited: rateLimited}
		server := httptest.NewServer(upstream.handler())
		t.Cleanup(server.Close)
		account := NewMockAccount()
		account.AddProviderWithBaseURL(schemas.OpenAI, 1, 10, server.URL)
		account.configs[schemas.OpenAI].NetworkConfig.MaxRetries = 1
		account.configs[schemas.OpenAI].NetworkConfig.RetryBackoffInitial = time.Millisecond
		account.configs[schemas.OpenAI].NetworkConfig.RetryBackoffMax = time.Millisecond
		account.SetKeysForProvider(schemas.OpenAI, keys)
		client := newStreamTestClient(t, account)
		req.Provider = schemas.OpenAI
		req.Input = []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}}}
		_, bifrostErr := client.ChatCompletionRequest(schemas.NewBifrostContext(context.Background(), time.Now().Add(30*time.Second)), req)
		upstream.mu.Lock()
		defer upstream.mu.Unlock()
		return slices.Clone(upstream.calls), bifrostErr
	}

	t.Run("spare_key_serves_after_rate_limit", func(t *testing.T) {
		calls, bifrostErr := run(t, []schemas.Key{standardKey, priorityKey}, map[string]bool{"sk-standard": true}, &schemas.BifrostChatRequest{Model: "gpt-4o-mini"})
		if bifrostErr != nil {
			t.Fatalf("expected the priority key to serve, got %s", bifrostErr.Error.Message)
		}
		if want := []string{"sk-standard:", "sk-priority:priority"}; !slices.Equal(calls, want) {
			t.Fatalf("upstream calls = %v, want %v", calls, want)
		}
	})

	t.Run("spare_key_idle_while_weighted_key_serves", func(t *testing.T) {
		for range 5 {
			calls, bifrostErr := run(t, []schemas.Key{standardKey, priorityKey}, nil, &schemas.BifrostChatRequest{Model: "gpt-4o-mini"})
			if bifrostErr != nil {
				t.Fatalf("unexpected error: %s", bifrostErr.Error.Message)
			}
			if want := []string{"sk-standard:"}; !slices.Equal(calls, want) {
				t.Fatalf("upstream calls = %v, want %v", calls, want)
			}
		}
	})

	t.Run("alias_tier_overrides_key_tier", func(t *testing.T) {
		key := priorityKey
		key.Weight = 1
		key.Aliases = schemas.KeyAliases{"flex-model": {ModelID: "gpt-4o-mini", ServiceTier: &flex}}
		calls, bifrostErr := run(t, []schemas.Key{key}, nil, &schemas.BifrostChatRequest{Model: "flex-model"})
		if bifrostErr != nil {
			t.Fatalf("unexpected error: %s", bifrostErr.Error.Message)
		}
		if want := []string{"sk-priority:flex"}; !slices.Equal(calls, want) {
			t.Fatalf("upstream calls = %v, want %v", calls, want)
		}
	})

	t.Run("key_tier_overrides_request_tier", func(t *testing.T) {
		key := priorityKey
		key.Weight = 1
		calls, bifrostErr := run(t, []schemas.Key{key}, nil, &schemas.BifrostChatRequest{Model: "gpt-4o-mini", Params: &schemas.ChatParameters{ServiceTier: &flex}})
		if bifrostErr != nil {
			t.Fatalf("unexpected error: %s", bifrostErr.Error.Message)
		}
		if want := []string{"sk-priority:priority"}; !slices.Equal(calls, want) {
			t.Fatalf("upstream calls = %v, want %v", calls, want)
		}
	})

	t.Run("alias_tier_overrides_request_tier", func(t *testing.T) {
		key := priorityKey
		key.Weight = 1
		key.Aliases = schemas.KeyAliases{"flex-model": {ModelID: "gpt-4o-mini", ServiceTier: &flex}}
		calls, bifrostErr := run(t, []schemas.Key{key}, nil, &schemas.BifrostChatRequest{Model: "flex-model", Params: &schemas.ChatParameters{ServiceTier: &priority}})
		if bifrostErr != nil {
			t.Fatalf("unexpected error: %s", bifrostErr.Error.Message)
		}
		if want := []string{"sk-priority:flex"}; !slices.Equal(calls, want) {
			t.Fatalf("upstream calls = %v, want %v", calls, want)
		}
	})

	t.Run("request_tier_passes_without_key_tier", func(t *testing.T) {
		calls, bifrostErr := run(t, []schemas.Key{standardKey}, nil, &schemas.BifrostChatRequest{Model: "gpt-4o-mini", Params: &schemas.ChatParameters{ServiceTier: &flex}})
		if bifrostErr != nil {
			t.Fatalf("unexpected error: %s", bifrostErr.Error.Message)
		}
		if want := []string{"sk-standard:flex"}; !slices.Equal(calls, want) {
			t.Fatalf("upstream calls = %v, want %v", calls, want)
		}
	})
}

// TestApplyKeyServiceTier pins the copy-on-write contract of the per-attempt tier fill: the
// caller's request is never mutated, and a request that needs no change is returned as-is.
func TestApplyKeyServiceTier(t *testing.T) {
	priority := schemas.BifrostServiceTierPriority
	flex := schemas.BifrostServiceTierFlex
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	tiered := schemas.Key{ServiceTier: &priority}

	chat := &schemas.BifrostChatRequest{Model: "m", Params: &schemas.ChatParameters{Temperature: schemas.Ptr(0.5)}}
	out := applyKeyServiceTierChat(ctx, &tiered, chat)
	if out == chat || out.Params == chat.Params || out.Params.ServiceTier == nil || *out.Params.ServiceTier != priority {
		t.Fatalf("expected a copy carrying the key tier, got %+v", out.Params)
	}
	if chat.Params.ServiceTier != nil || out.Params.Temperature == nil || *out.Params.Temperature != 0.5 {
		t.Fatalf("caller request mutated or params lost: caller=%+v copy=%+v", chat.Params, out.Params)
	}
	if noParams := (&schemas.BifrostChatRequest{Model: "m"}); applyKeyServiceTierChat(ctx, &tiered, noParams).Params.ServiceTier == nil {
		t.Fatal("a request without params must still get the key tier")
	}
	explicit := &schemas.BifrostChatRequest{Params: &schemas.ChatParameters{ServiceTier: &flex}}
	if got := applyKeyServiceTierChat(ctx, &tiered, explicit); got == explicit || *got.Params.ServiceTier != priority || *explicit.Params.ServiceTier != flex {
		t.Fatalf("the key tier must override the caller's on a copy, got %q, caller %q", *got.Params.ServiceTier, *explicit.Params.ServiceTier)
	}
	same := &schemas.BifrostChatRequest{Params: &schemas.ChatParameters{ServiceTier: &priority}}
	if applyKeyServiceTierChat(ctx, &tiered, same) != same {
		t.Fatal("a request already carrying the key tier must be returned unchanged")
	}
	if allocs := testing.AllocsPerRun(100, func() { applyKeyServiceTierChat(ctx, &tiered, same) }); allocs != 0 {
		t.Fatalf("a request already carrying the key tier must not allocate, got %v allocs", allocs)
	}
	if untiered := (&schemas.BifrostChatRequest{Params: &schemas.ChatParameters{ServiceTier: &flex}}); applyKeyServiceTierChat(ctx, &schemas.Key{}, untiered) != untiered {
		t.Fatal("the caller's tier must pass through a key without one")
	}
	if applyKeyServiceTierChat(ctx, &schemas.Key{}, chat) != chat {
		t.Fatal("a key without a tier must return the request unchanged")
	}

	responses := &schemas.BifrostResponsesRequest{Model: "m"}
	if got := applyKeyServiceTierResponses(ctx, &tiered, responses); got == responses || got.Params == nil || *got.Params.ServiceTier != priority || responses.Params != nil {
		t.Fatalf("responses: expected a copy carrying the key tier and an untouched caller request, got %+v", got.Params)
	}
	explicitResponses := &schemas.BifrostResponsesRequest{Model: "m", Params: &schemas.ResponsesParameters{ServiceTier: &flex}}
	if got := applyKeyServiceTierResponses(ctx, &tiered, explicitResponses); *got.Params.ServiceTier != priority || *explicitResponses.Params.ServiceTier != flex {
		t.Fatal("responses: the key tier must override the caller's on a copy")
	}

	// The resolved alias wins over the key, in both directions of set/unset.
	aliasCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	aliasCtx.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{Key: "a", Config: &schemas.AliasConfig{ModelID: "m", ServiceTier: &flex}})
	aliased := schemas.Key{ServiceTier: &priority, Aliases: schemas.KeyAliases{"a": {ModelID: "m", ServiceTier: &flex}}}
	if got := applyKeyServiceTierChat(aliasCtx, &aliased, &schemas.BifrostChatRequest{Model: "m"}); *got.Params.ServiceTier != flex {
		t.Fatalf("alias tier must override the key tier, got %q", *got.Params.ServiceTier)
	}
	aliasOnly := schemas.Key{Aliases: schemas.KeyAliases{"a": {ModelID: "m", ServiceTier: &flex}}}
	if got := applyKeyServiceTierChat(aliasCtx, &aliasOnly, &schemas.BifrostChatRequest{Model: "m"}); got.Params == nil || *got.Params.ServiceTier != flex {
		t.Fatal("an alias tier must apply when the key sets none")
	}
}

// A key with no tier and no aliases, the common case, must add no allocations.
func BenchmarkApplyKeyServiceTier_NoTier(b *testing.B) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	req := &schemas.BifrostChatRequest{Model: "m", Params: &schemas.ChatParameters{}}
	key := schemas.Key{ID: "k"}
	b.ReportAllocs()
	for b.Loop() {
		if applyKeyServiceTierChat(ctx, &key, req) != req {
			b.Fatal("request must be returned unchanged")
		}
	}
}

// A key with a tier copies the request and its params once per attempt.
func BenchmarkApplyKeyServiceTier_KeyTier(b *testing.B) {
	priority := schemas.BifrostServiceTierPriority
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	req := &schemas.BifrostChatRequest{Model: "m", Params: &schemas.ChatParameters{}}
	key := schemas.Key{ID: "k", ServiceTier: &priority}
	b.ReportAllocs()
	for b.Loop() {
		if applyKeyServiceTierChat(ctx, &key, req) == req {
			b.Fatal("request must be copied")
		}
	}
}

// TestResolveRawAdvisorToolAliases_AllocationScaling pins that resolving aliased advisor tool models
// stays linear in the number of advisor tools instead of rewriting the whole body once per tool.
func TestResolveRawAdvisorToolAliases_AllocationScaling(t *testing.T) {
	aliases := schemas.KeyAliases{"advisor-alias": {ModelID: "claude-opus-4-8"}}
	memtest.AssertAllocScaling(t, func(tools int) []byte {
		var b strings.Builder
		b.WriteString(`{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"hi"}],"tools":[`)
		for i := range tools {
			if i > 0 {
				b.WriteByte(',')
			}
			fmt.Fprintf(&b, `{"type":"advisor_20260301","name":"advisor_%d","model":"advisor-alias","description":"%s"}`, i, strings.Repeat("x", 300))
		}
		b.WriteString(`]}`)
		return []byte(b.String())
	}, func(body []byte) {
		if resolveRawAdvisorToolAliases(aliases, body) == nil {
			t.Fatal("expected the advisor aliases to resolve")
		}
	})
}

// TestResolveRawAdvisorToolAliases_NoMatchDoesNotAllocatePerTool pins that a request with no aliased
// advisor tool pays nothing proportional to its tools array: nothing is built until a match is found.
func TestResolveRawAdvisorToolAliases_NoMatchDoesNotAllocatePerTool(t *testing.T) {
	aliases := schemas.KeyAliases{"advisor-alias": {ModelID: "claude-opus-4-8"}}
	build := func(tools int) []byte {
		var b strings.Builder
		b.WriteString(`{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"hi"}],"tools":[`)
		for i := range tools {
			if i > 0 {
				b.WriteByte(',')
			}
			fmt.Fprintf(&b, `{"type":"function","name":"tool_%d","description":"%s","input_schema":{"type":"object"}}`, i, strings.Repeat("x", 200))
		}
		b.WriteString(`]}`)
		return []byte(b.String())
	}
	allocs := func(body []byte) float64 {
		return testing.AllocsPerRun(50, func() {
			if resolveRawAdvisorToolAliases(aliases, body) != nil {
				t.Fatal("no advisor alias matches, so the body must not be rewritten")
			}
		})
	}
	one, many := allocs(build(1)), allocs(build(200))
	if many > one {
		t.Fatalf("no-match allocations grew with the tools array: %.0f allocs for 1 tool, %.0f for 200", one, many)
	}
}

type requestContextRecorder struct {
	streamHookRecorder
	first *schemas.BifrostContext
}

// PreLLMHook records the request root so stream tests can verify context ownership and lifetime.
func (p *requestContextRecorder) PreLLMHook(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) (*schemas.BifrostRequest, *schemas.LLMPluginShortCircuit, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.pre == 0 {
		p.first = ctx.Root()
	}
	p.pre++
	return req, nil, nil
}

// requestContext returns the root observed by the request's single pre-hook invocation.
func (p *requestContextRecorder) requestContext(t *testing.T) *schemas.BifrostContext {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	require.Equal(t, 1, p.pre, "expected exactly one pre-hook invocation")
	require.NotNil(t, p.first, "pre-hook recorded a nil request context")
	return p.first
}

// TestLiveSessionContentRequestContext verifies that a recording stays readable
// after the SDK returns and that closing it releases only an SDK-owned context.
func TestLiveSessionContentRequestContext(t *testing.T) {
	for _, tc := range []struct {
		name          string
		explicit      bool
		upstreamError bool
	}{
		{name: "sdk_context"},
		{name: "caller_context", explicit: true},
		{name: "upstream_error", upstreamError: true},
		{name: "caller_upstream_error", explicit: true, upstreamError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeTail := make(chan struct{})
			release := sync.OnceFunc(func() { close(writeTail) })
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/v1/live/sessions/live_recording/content" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
					return
				}
				if tc.upstreamError {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusNotFound)
					_, _ = io.WriteString(w, `{"error":{"message":"recording not found"}}`)
					return
				}
				w.Header().Set("Content-Type", "audio/wav")
				_, _ = io.WriteString(w, "RIFF")
				w.(http.Flusher).Flush()
				select {
				case <-writeTail:
					_, _ = io.WriteString(w, "WAVE")
				case <-r.Context().Done():
				}
			}))
			t.Cleanup(func() {
				release()
				server.Close()
			})
			account := NewMockAccount()
			account.AddProviderWithBaseURL(schemas.OpenAI, 1, 1, server.URL)
			account.keys[schemas.OpenAI][0].Models = schemas.WhiteList{"*"}
			account.configs[schemas.OpenAI].NetworkConfig.StreamIdleTimeoutInSeconds = 5
			plugin := &requestContextRecorder{}
			client := newStreamTestClient(t, account, plugin)

			var callerCtx *schemas.BifrostContext
			if tc.explicit {
				callerCtx = schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)
				t.Cleanup(callerCtx.Cancel)
			}
			recording, bifrostErr := client.LiveSessionContentRequest(callerCtx, &schemas.BifrostLiveContentRequest{
				Provider: schemas.OpenAI, SessionID: "live_recording",
			})
			closed := false
			defer func() {
				release()
				if !closed && recording != nil && recording.Body != nil {
					_ = recording.Body.Close()
				}
			}()
			requestCtx := plugin.requestContext(t)
			if callerCtx == nil {
				require.NotSame(t, client.ctx, requestCtx, "a recording needs its own request context")
			} else {
				require.Same(t, callerCtx, requestCtx)
			}
			if tc.upstreamError {
				require.Nil(t, recording)
				require.NotNil(t, bifrostErr)
				require.Equal(t, new(http.StatusNotFound), bifrostErr.StatusCode)
			} else {
				require.Nil(t, bifrostErr)
				require.NotNil(t, recording)
				require.NotNil(t, recording.Body)
				require.NoError(t, requestCtx.Err(), "the recording context ended before the body was read")

				first := make([]byte, 4)
				_, err := io.ReadFull(recording.Body, first)
				require.NoError(t, err)
				require.Equal(t, "RIFF", string(first))
				release()
				tail, err := io.ReadAll(recording.Body)
				require.NoError(t, err)
				require.Equal(t, "WAVE", string(tail))
				require.NoError(t, requestCtx.Err(), "the recording context must live through EOF until Close")

				err = recording.Body.Close()
				closed = true
				require.NoError(t, err)
			}
			require.NoError(t, client.ctx.Err(), "recording cleanup must leave the SDK instance active")
			if tc.explicit {
				require.NoError(t, callerCtx.Err(), "the caller still owns its context")
			} else {
				require.ErrorIs(t, requestCtx.Err(), context.Canceled)
			}
		})
	}
}

type liveContentBenchmarkPlugin struct {
	fakeRoutingPlugin
}

func (*liveContentBenchmarkPlugin) PreLLMHook(_ *schemas.BifrostContext, req *schemas.BifrostRequest) (*schemas.BifrostRequest, *schemas.LLMPluginShortCircuit, error) {
	return req, &schemas.LLMPluginShortCircuit{Response: &schemas.BifrostResponse{
		LiveContentResponse: &schemas.LiveContentResponse{Body: io.NopCloser(strings.NewReader("RIFFWAVE"))},
	}}, nil
}

// BenchmarkLiveSessionContentRequestContext isolates SDK context ownership from provider I/O.
func BenchmarkLiveSessionContentRequestContext(b *testing.B) {
	account := NewMockAccount()
	account.AddProvider(schemas.OpenAI, 1, 1)
	client, err := Init(context.Background(), schemas.BifrostConfig{
		Account: account, Logger: NewDefaultLogger(schemas.LogLevelError),
		LLMPlugins: []schemas.LLMPlugin{&liveContentBenchmarkPlugin{fakeRoutingPlugin{name: "live-content-benchmark"}}},
	})
	require.NoError(b, err)
	b.Cleanup(client.Shutdown)
	req := &schemas.BifrostLiveContentRequest{Provider: schemas.OpenAI, SessionID: "live_recording"}
	b.ReportAllocs()
	for b.Loop() {
		content, bifrostErr := client.LiveSessionContentRequest(nil, req)
		if bifrostErr != nil {
			b.Fatal(bifrostErr)
		}
		if err := content.Body.Close(); err != nil {
			b.Fatal(err)
		}
	}
}

// TestNilContextStreamLifetime checks that an owned context follows stream production, even if the caller pauses reading.
func TestNilContextStreamLifetime(t *testing.T) {
	for _, mode := range []string{"complete", "paused_reader", "shutdown", "caller_context"} {
		t.Run(mode, func(t *testing.T) {
			release := make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: {\"id\":\"nil-context\",\"object\":\"chat.completion.chunk\",\"model\":\"test-model\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello\"}}]}\n\n")
				w.(http.Flusher).Flush()
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
				if mode == "paused_reader" {
					fmt.Fprint(w, "data: {\"id\":\"nil-context\",\"object\":\"chat.completion.chunk\",\"model\":\"test-model\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\" world\"}}]}\n\n")
				}
				fmt.Fprint(w, "data: [DONE]\n\n")
			}))
			t.Cleanup(server.Close)
			account := NewMockAccount()
			account.AddProviderWithBaseURL(schemas.OpenAI, 1, 1, server.URL)
			account.keys[schemas.OpenAI][0].Models = schemas.WhiteList{"*"}
			account.configs[schemas.OpenAI].NetworkConfig.MaxRetries = 0
			plugin := &requestContextRecorder{}
			client := newStreamTestClient(t, account, plugin)
			t.Cleanup(unblock)
			var callerCtx *schemas.BifrostContext
			if mode == "caller_context" {
				callerCtx = schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)
				defer callerCtx.Cancel()
			}
			stream, err := client.ChatCompletionStreamRequest(callerCtx, &schemas.BifrostChatRequest{
				Provider: schemas.OpenAI, Model: "test-model",
				Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("test")}}},
			})
			if err != nil {
				t.Fatal(err)
			}
			require.NotNil(t, stream)
			ctx := plugin.requestContext(t)
			if ctx.Err() != nil {
				t.Fatal("context cancelled before stream consumption")
			}
			if callerCtx == nil {
				require.NotSame(t, client.ctx, ctx, "a stream needs its own request context")
			} else {
				require.Same(t, callerCtx, ctx)
			}
			select {
			case chunk, ok := <-stream:
				if !ok || chunk == nil || chunk.BifrostError != nil {
					t.Fatalf("lost first chunk: %v", chunk)
				}
				require.NotNil(t, chunk.BifrostChatResponse)
				require.Len(t, chunk.BifrostChatResponse.Choices, 1)
				choice := chunk.BifrostChatResponse.Choices[0].ChatStreamResponseChoice
				require.NotNil(t, choice)
				require.NotNil(t, choice.Delta)
				require.Equal(t, new("hello"), choice.Delta.Content)
			case <-time.After(5 * time.Second):
				t.Fatal("first chunk not delivered")
			}
			if mode == "shutdown" {
				client.ctx.Cancel()
			} else {
				unblock()
			}
			if mode == "paused_reader" {
				// The provider can finish within its existing buffer. The caller
				// reads nothing further until the owned context is released.
				select {
				case <-ctx.Done():
				case <-time.After(time.Second):
					t.Fatal("finished stream retained its context while the caller stopped reading")
				}
			}
			var remaining strings.Builder
			var terminalErr *schemas.BifrostError
			deadline := time.After(5 * time.Second)
		drain:
			for {
				select {
				case chunk, ok := <-stream:
					if !ok {
						break drain
					}
					require.NotNil(t, chunk, "stream delivered a nil chunk before EOF")
					require.Nil(t, terminalErr, "EOF must follow the terminal error immediately")
					if chunk.BifrostError != nil {
						terminalErr = chunk.BifrostError
					} else if chat := chunk.BifrostChatResponse; chat != nil {
						for _, choice := range chat.Choices {
							if choice.ChatStreamResponseChoice != nil && choice.Delta != nil && choice.Delta.Content != nil {
								remaining.WriteString(*choice.Delta.Content)
							}
						}
					}
				case <-deadline:
					t.Fatal("stream did not close")
				}
			}
			if mode == "paused_reader" {
				require.Equal(t, " world", remaining.String(), "buffered data must survive context cleanup")
			}
			if callerCtx != nil {
				require.NoError(t, callerCtx.Err(), "caller-owned context cancelled")
			} else {
				select {
				case <-ctx.Done():
				case <-time.After(time.Second):
					t.Fatal("stream context was not released")
				}
			}
			if mode == "shutdown" {
				require.NotNil(t, terminalErr, "shutdown after partial data must deliver a terminal error")
				require.Equal(t, new(499), terminalErr.StatusCode)
				require.NotNil(t, terminalErr.Error)
				require.Equal(t, new(schemas.RequestCancelled), terminalErr.Error.Type)
			} else {
				require.Nil(t, terminalErr, "normal completion must end without a terminal error")
				require.NoError(t, client.ctx.Err(), "stream cleanup must leave the SDK instance active")
			}
		})
	}
}

// TestNilContextStreamShutdownAtEOF checks which event ends a relay waiting after the last successful send.
func TestNilContextStreamShutdownAtEOF(t *testing.T) {
	for _, eofFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("eof_first=%t", eofFirst), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				instance, shutdown := context.WithCancel(t.Context())
				defer shutdown()
				ctx := schemas.NewBifrostContext(instance, schemas.NoDeadline)
				source := make(chan *schemas.BifrostStreamChunk)
				closeSource := sync.OnceFunc(func() { close(source) })
				defer closeSource()
				stream := streamWithContextCleanup(ctx, source, &sdkStreamForwarding{BifrostContext: ctx})
				last := &schemas.BifrostStreamChunk{BifrostChatResponse: &schemas.BifrostChatResponse{ID: "last"}}
				source <- last
				require.Same(t, last, <-stream)
				synctest.Wait() // The last chunk was delivered and the relay is waiting on its source.

				if eofFirst {
					closeSource()
					shutdown()
				} else {
					shutdown()
					<-ctx.Done()
					closeSource()
					chunk, ok := <-stream
					require.True(t, ok)
					require.NotNil(t, chunk)
					require.NotNil(t, chunk.BifrostError)
					require.NotNil(t, chunk.BifrostError.Error)
					require.Equal(t, new(schemas.RequestCancelled), chunk.BifrostError.Error.Type)
				}
				chunk, ok := <-stream
				require.False(t, ok, "expected EOF, got %+v", chunk)
			})
		})
	}
}

// TestNilContextStreamShutdownWithClosedSource checks whether the last buffered send completed before shutdown.
func TestNilContextStreamShutdownWithClosedSource(t *testing.T) {
	for _, delivered := range []bool{true, false} {
		t.Run(fmt.Sprintf("last_delivered=%t", delivered), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				instance, shutdown := context.WithCancel(t.Context())
				defer shutdown()
				ctx := schemas.NewBifrostContext(instance, schemas.NoDeadline)
				source := make(chan *schemas.BifrostStreamChunk, 1)
				closeSource := sync.OnceFunc(func() { close(source) })
				defer closeSource()
				first := &schemas.BifrostStreamChunk{BifrostChatResponse: &schemas.BifrostChatResponse{ID: "first"}}
				final := &schemas.BifrostStreamChunk{BifrostChatResponse: &schemas.BifrostChatResponse{ID: "last"}}
				source <- first
				forwarding := &sdkStreamForwarding{BifrostContext: ctx}
				wrapped, drained := checkedProviderRelay(t, forwarding, source, false)
				stream := streamWithContextCleanup(ctx, wrapped, forwarding)
				source <- final
				synctest.Wait()
				require.Empty(t, wrapped, "the SDK relay must hold the final chunk")
				require.Len(t, stream, cap(stream), "the first chunk must fill the output")
				closeSource()
				<-drained // Both upstream sends succeeded and the provider reported EOF.
				if delivered {
					require.Same(t, first, <-stream) // Frees the slot for the waiting send.
					require.Len(t, stream, 1, "the final chunk must occupy the slot before shutdown")
				}
				shutdown()
				synctest.Wait()

				last, ok := <-stream
				require.True(t, ok)
				require.NotNil(t, last)
				if delivered {
					require.Same(t, final, last)
				} else {
					require.NotNil(t, last.BifrostError)
					require.NotNil(t, last.BifrostError.Error)
					require.Equal(t, new(schemas.RequestCancelled), last.BifrostError.Error.Type)
				}
				_, ok = <-stream
				require.False(t, ok)
			})
		})
	}
}

// TestNilContextStreamTimeoutKeepsAvailableFailure checks the consumer timeout with a full buffer and a live request.
func TestNilContextStreamTimeoutKeepsAvailableFailure(t *testing.T) {
	for _, queued := range []bool{false, true} {
		for _, closed := range []bool{false, true} {
			t.Run(fmt.Sprintf("queued=%t/closed=%t", queued, closed), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					ctx := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)
					defer ctx.Cancel()
					source := make(chan *schemas.BifrostStreamChunk, 1)
					closeSource := sync.OnceFunc(func() { close(source) })
					defer closeSource()
					output := streamWithContextCleanup(ctx, source, &sdkStreamForwarding{BifrostContext: ctx})
					data := &schemas.BifrostStreamChunk{BifrostChatResponse: &schemas.BifrostChatResponse{ID: "data"}}
					source <- data
					synctest.Wait()
					require.Len(t, output, 1)
					failure := geminiBlockedStreamChunk(t)
					wantGemini := *failure.BifrostResponsesStreamResponse.Response.Error
					var wantErrorJSON string
					if queued {
						source <- data
						synctest.Wait()
						failure = &schemas.BifrostStreamChunk{BifrostError: createBifrostError("upstream failed", new(503), nil, false)}
						wantErrorJSON = failure.BifrostError.String()
					}
					source <- failure
					synctest.Wait()
					if queued {
						require.Len(t, source, 1, "the upstream failure must be queued behind the blocked send")
					} else {
						require.Empty(t, source, "the relay must be holding the upstream failure")
					}
					if closed {
						closeSource()
					}
					require.NoError(t, ctx.Err())
					time.Sleep(nilContextStreamSendTimeout + time.Millisecond)
					synctest.Wait()
					chunks := closedSDKStreamChunks(t, output)
					require.Len(t, chunks, 1)
					got := chunks[0]
					require.Same(t, failure, got, "preserve the complete upstream event")
					if queued {
						require.NotNil(t, got.BifrostError)
						require.Equal(t, wantErrorJSON, got.BifrostError.String())
					} else {
						requireStreamFailureDetails(t, got, wantGemini)
					}
				})
			})
		}
	}
}

// TestSDKReaderTimeoutWithProviderCancellation checks queued and undelivered provider errors after a stalled send.
func TestSDKReaderTimeoutWithProviderCancellation(t *testing.T) {
	for _, dropped := range []bool{false, true} {
		for _, ending := range []string{"reader_timeout", "upstream_499", "shutdown"} {
			t.Run(fmt.Sprintf("dropped=%t/%s", dropped, ending), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					ctx := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)
					defer ctx.Cancel()
					attempt, cancel := schemas.NewBifrostContextWithCancel(ctx)
					defer cancel()
					forwarding := &sdkStreamForwarding{BifrostContext: attempt}
					forwarding.StartStreamForwarding()
					endForwarding := sync.OnceFunc(func() { forwarding.EndStreamForwarding(false) })
					defer endForwarding()
					source := make(chan *schemas.BifrostStreamChunk, 1)
					defer close(source)
					stream := streamWithContextCleanup(ctx, source, forwarding)
					data := &schemas.BifrostStreamChunk{BifrostChatResponse: &schemas.BifrostChatResponse{ID: "data"}}
					source <- data
					source <- data
					synctest.Wait()
					require.Len(t, stream, 1)
					require.Empty(t, source, "the SDK must be blocked on its second send")

					// The registered relay either queues the final event or reports a blocked send.
					providerOutput := source
					if dropped {
						providerOutput = make(chan *schemas.BifrostStreamChunk, 1)
					}
					failure := &schemas.BifrostStreamChunk{BifrostError: &schemas.BifrostError{
						StatusCode: new(499), Error: &schemas.ErrorField{Type: new(schemas.RequestCancelled), Message: "provider cancelled its job"},
					}}
					if ending == "upstream_499" {
						providerOutput <- failure
					}
					go func() {
						defer endForwarding()
						<-attempt.Done()
						if ending != "upstream_499" {
							providerUtils.HandleStreamCancellation(attempt, passthroughPostHookRunner, providerOutput, NewNoOpLogger(), nil, nil)
						}
						if dropped {
							forwarding.StreamChunkDropped(<-providerOutput)
						}
					}()
					if ending == "shutdown" {
						ctx.Cancel()
					} else {
						time.Sleep(nilContextStreamSendTimeout + time.Millisecond)
					}
					synctest.Wait()
					chunks := closedSDKStreamChunks(t, stream)
					require.Len(t, chunks, 1)
					last := chunks[0]
					require.NotNil(t, last)
					require.NotNil(t, last.BifrostError)
					require.NotNil(t, last.BifrostError.StatusCode)
					require.NotNil(t, last.BifrostError.Error)
					switch ending {
					case "upstream_499":
						require.Same(t, failure, last)
						require.Equal(t, 499, *last.BifrostError.StatusCode)
						require.Equal(t, "provider cancelled its job", last.BifrostError.Error.Message)
					case "shutdown":
						require.Equal(t, 499, *last.BifrostError.StatusCode)
						require.Equal(t, new(schemas.RequestCancelled), last.BifrostError.Error.Type)
					case "reader_timeout":
						require.Equal(t, 504, *last.BifrostError.StatusCode)
						require.Equal(t, new(schemas.RequestTimedOut), last.BifrostError.Error.Type)
						require.Equal(t, "stream consumer stopped reading", last.BifrostError.Error.Message)
					}
				})
			})
		}
	}
}

// closedSDKStreamChunks collects the buffered result once the SDK relay is quiescent.
func closedSDKStreamChunks(t *testing.T, stream <-chan *schemas.BifrostStreamChunk) []*schemas.BifrostStreamChunk {
	t.Helper()
	var chunks []*schemas.BifrostStreamChunk
	for {
		select {
		case chunk, ok := <-stream:
			if !ok {
				return chunks
			}
			chunks = append(chunks, chunk)
		default:
			t.Fatal("SDK stream must close before the raw producer")
		}
	}
}

// BenchmarkProviderStreamCancellation measures reporting an ordinary disconnect through the provider post-hook.
func BenchmarkProviderStreamCancellation(b *testing.B) {
	ctx := schemas.NewBifrostContext(b.Context(), schemas.NoDeadline)
	ctx.Cancel()
	output := make(chan *schemas.BifrostStreamChunk, 1)
	logger := NewNoOpLogger()
	b.ReportAllocs()
	for b.Loop() {
		ctx.ClearValue(schemas.BifrostContextKeyStreamEndIndicator)
		providerUtils.HandleStreamCancellation(ctx, passthroughPostHookRunner, output, logger, nil, nil)
		<-output
	}
}

// TestSDKBufferedSourceTerminalOrder verifies that a large provider buffer
// keeps its own capacity while the SDK can finish with its producer still open.
func TestSDKBufferedSourceTerminalOrder(t *testing.T) {
	for _, resume := range []bool{false, true} {
		t.Run(fmt.Sprintf("resumed=%t", resume), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)
				defer ctx.Cancel()
				source := make(chan *schemas.BifrostStreamChunk, 8)
				defer close(source)
				output := streamWithContextCleanup(ctx, source, &sdkStreamForwarding{BifrostContext: ctx})
				first := &schemas.BifrostStreamChunk{BifrostChatResponse: &schemas.BifrostChatResponse{ID: "first"}}
				second := &schemas.BifrostStreamChunk{BifrostChatResponse: &schemas.BifrostChatResponse{ID: "second"}}
				failure := &schemas.BifrostStreamChunk{BifrostError: createBifrostError("upstream unavailable", new(503), nil, false)}
				source <- first
				source <- second
				source <- failure
				synctest.Wait()
				require.Equal(t, 2, cap(output))
				require.Len(t, output, 2)
				require.Empty(t, source, "the SDK must have taken the failure before shutdown")
				if resume {
					require.Same(t, first, <-output)
				}
				ctx.Cancel()
				synctest.Wait()
				chunks := closedSDKStreamChunks(t, output)
				require.Len(t, chunks, 2)
				require.Same(t, second, chunks[0])
				require.Same(t, failure, chunks[1])
			})
		})
	}
}

// TestSDKStreamTerminalKeepsFreedSlot orders each reader handoff between the
// initial failed terminal send and its cleanup. A producer may reuse pointers.
func TestSDKStreamTerminalKeepsFreedSlot(t *testing.T) {
	first := &schemas.BifrostStreamChunk{BifrostChatResponse: &schemas.BifrostChatResponse{ID: "first"}}
	terminal := &schemas.BifrostStreamChunk{BifrostError: createBifrostError("terminal", new(503), nil, false)}
	for _, second := range []*schemas.BifrostStreamChunk{first, {BifrostChatResponse: &schemas.BifrostChatResponse{ID: "second"}}} {
		for reads := range 3 {
			t.Run(fmt.Sprintf("same=%t/reads=%d", first == second, reads), func(t *testing.T) {
				output := make(chan *schemas.BifrostStreamChunk, 2)
				output <- first
				output <- second
				select {
				case output <- terminal:
					t.Fatal("terminal send must encounter a full buffer")
				default:
				}
				if reads > 0 {
					require.Same(t, first, <-output)
				}
				if reads == 2 {
					require.Same(t, second, <-output)
				}
				sendTerminalAfterFullBuffer(output, second, terminal)
				close(output)
				chunks := closedSDKStreamChunks(t, output)
				if reads < 2 {
					require.Len(t, chunks, 2)
					require.Same(t, second, chunks[0])
				} else {
					require.Len(t, chunks, 1)
				}
				require.Same(t, terminal, chunks[len(chunks)-1])
			})
		}
	}
}

// requireStreamFailureDetails checks the delivered error against its value before handoff.
func requireStreamFailureDetails(t *testing.T, chunk *schemas.BifrostStreamChunk, want schemas.ResponsesResponseError) {
	t.Helper()
	require.NotNil(t, chunk.BifrostResponsesStreamResponse)
	require.Equal(t, schemas.ResponsesStreamResponseTypeFailed, chunk.BifrostResponsesStreamResponse.Type)
	require.NotNil(t, chunk.BifrostResponsesStreamResponse.Response)
	require.Equal(t, &want, chunk.BifrostResponsesStreamResponse.Response.Error)
}

// checkedProviderRelay starts the production ordinary or preamble forwarder for a test stream.
func checkedProviderRelay(t *testing.T, ctx context.Context, source chan *schemas.BifrostStreamChunk, preamble bool) (chan *schemas.BifrostStreamChunk, <-chan struct{}) {
	t.Helper()
	var wrapped chan *schemas.BifrostStreamChunk
	var drained <-chan struct{}
	var err *schemas.BifrostError
	if preamble {
		wrapped, drained, err = providerUtils.CheckStreamPreambleForError(ctx, t.Name(), source, nil)
	} else {
		wrapped, drained, err = providerUtils.CheckFirstStreamChunkForError(ctx, source)
	}
	require.Nil(t, err)
	require.NotNil(t, wrapped, "nonempty input must produce a stream")
	require.NotNil(t, drained, "the provider relay must expose its completion channel")
	return wrapped, drained
}

// TestNilContextStreamShutdownThroughProviderRelay exercises shutdown and reader timeout with both relays full.
func TestNilContextStreamShutdownThroughProviderRelay(t *testing.T) {
	blocked := geminiBlockedStreamChunk(t)
	wantFailure := *blocked.BifrostResponsesStreamResponse.Response.Error
	for _, preamble := range []bool{false, true} {
		for _, ending := range []string{"eof", "interrupted", "response.failed", "reader_timeout", "reader_timeout_with_failure"} {
			t.Run(fmt.Sprintf("preamble=%t/%s", preamble, ending), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					sdk := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)
					defer sdk.Cancel()
					upstream, stopUpstream := schemas.NewBifrostContextWithCancel(sdk)
					defer stopUpstream()
					forwarding := &sdkStreamForwarding{BifrostContext: upstream}
					source := make(chan *schemas.BifrostStreamChunk, 1)
					closeSource := sync.OnceFunc(func() { close(source) })
					defer closeSource()
					data := &schemas.BifrostStreamChunk{BifrostChatResponse: &schemas.BifrostChatResponse{ID: "partial"}}
					tail := &schemas.BifrostStreamChunk{BifrostChatResponse: &schemas.BifrostChatResponse{ID: "last"}}
					source <- data
					wrapped, done := checkedProviderRelay(t, forwarding, source, preamble)
					stream := streamWithContextCleanup(sdk, wrapped, forwarding)
					require.Same(t, data, <-stream)

					// One chunk fills each output and each relay holds one blocked send.
					for range 3 {
						source <- data
					}
					hasFailure := ending == "response.failed" || ending == "reader_timeout_with_failure"
					readerTimeout := ending == "reader_timeout" || ending == "reader_timeout_with_failure"
					if hasFailure {
						source <- blocked
					} else {
						source <- tail
					}
					if !readerTimeout {
						closeSource()
					}
					synctest.Wait()
					require.Empty(t, source)
					require.Len(t, wrapped, 1)
					require.Len(t, stream, 1)
					if ending == "eof" {
						for range 3 {
							require.Same(t, data, <-stream)
						}
						<-done
						synctest.Wait() // The last chunk is in the SDK's output.
						sdk.Cancel()
						require.Same(t, tail, <-stream)
						_, ok := <-stream
						require.False(t, ok)
						return
					}
					if readerTimeout {
						// The provider holds the final event. Leave its producer open
						// until the SDK has reported the outcome of the blocked send.
						time.Sleep(nilContextStreamSendTimeout + time.Millisecond)
						synctest.Wait()
					} else {
						// The SDK must learn the upstream close reason while its own context is live.
						stopUpstream()
						<-done
					}
					var received []*schemas.BifrostStreamChunk
					if readerTimeout {
						received = closedSDKStreamChunks(t, stream)
					} else {
						for chunk := range stream {
							received = append(received, chunk)
						}
					}
					require.NotEmpty(t, received)
					last := received[len(received)-1]
					require.NotNil(t, last)
					for _, chunk := range received[:len(received)-1] {
						require.Same(t, data, chunk)
					}
					if hasFailure {
						require.Same(t, blocked, last)
						requireStreamFailureDetails(t, last, wantFailure)
						return
					}
					require.NotNil(t, last.BifrostError, "interrupted upstream forwarding must not end in clean EOF")
					require.NotNil(t, last.BifrostError.Error)
					if readerTimeout {
						require.Equal(t, new(504), last.BifrostError.StatusCode)
						require.Equal(t, new(schemas.RequestTimedOut), last.BifrostError.Error.Type)
						return
					}
					require.Equal(t, new(499), last.BifrostError.StatusCode)
					require.Equal(t, new(schemas.RequestCancelled), last.BifrostError.Error.Type)
					require.ErrorIs(t, last.BifrostError.Error.Error, context.Canceled)
				})
			})
		}
	}
}

// pausedProviderRelay pauses one handoff while the SDK observes cancellation on the same context.
type pausedProviderRelay struct {
	*sdkStreamForwarding
	phase  string
	armed  atomic.Bool
	paused chan struct{}
	resume chan struct{}
}

// pauseAt blocks the selected handoff once, after the test has armed it.
func (f *pausedProviderRelay) pauseAt(phase string) {
	if f.phase == phase && f.armed.Swap(false) {
		close(f.paused)
		<-f.resume
	}
}

// requirePaused checks that the relay reached the expected handoff inside the test bubble.
func (f *pausedProviderRelay) requirePaused(t *testing.T) {
	t.Helper()
	synctest.Wait()
	select {
	case <-f.paused:
	default:
		t.Fatalf("provider relay did not pause at %q", f.phase)
	}
}

// Done pauses evaluation of the send select after the relay has taken the raw event.
func (f *pausedProviderRelay) Done() <-chan struct{} {
	f.pauseAt("received")
	return f.sdkStreamForwarding.Done()
}

// StreamChunkDropped pauses publication of a failed send.
func (f *pausedProviderRelay) StreamChunkDropped(chunk *schemas.BifrostStreamChunk) {
	f.pauseAt("dropped")
	f.sdkStreamForwarding.StreamChunkDropped(chunk)
}

// EndStreamForwarding pauses after the raw EOF and before it reaches the SDK.
func (f *pausedProviderRelay) EndStreamForwarding(eof bool) {
	if eof {
		f.pauseAt("eof")
	}
	f.sdkStreamForwarding.EndStreamForwarding(eof)
}

// TestNilContextStreamShutdownSharedContext orders shutdown against each provider handoff.
func TestNilContextStreamShutdownSharedContext(t *testing.T) {
	failed := geminiBlockedStreamChunk(t)
	wantFailure := *failed.BifrostResponsesStreamResponse.Response.Error
	for _, preamble := range []bool{false, true} {
		for _, phase := range []string{"received", "dropped", "eof", "idle"} {
			t.Run(fmt.Sprintf("preamble=%t/%s", preamble, phase), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					ctx := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)
					defer ctx.Cancel()
					forwarding := &sdkStreamForwarding{
						BifrostContext: ctx,
						requestType:    schemas.ResponsesStreamRequest,
						routingInfo:    schemas.RoutingInfo{Provider: schemas.Gemini, Model: "served-model"},
					}
					observer := &pausedProviderRelay{sdkStreamForwarding: forwarding, phase: phase, paused: make(chan struct{}), resume: make(chan struct{})}
					release := sync.OnceFunc(func() { close(observer.resume) })
					defer release()
					raw := make(chan *schemas.BifrostStreamChunk, 1)
					closeRaw := sync.OnceFunc(func() { close(raw) })
					defer closeRaw()
					data := &schemas.BifrostStreamChunk{BifrostChatResponse: &schemas.BifrostChatResponse{ID: "partial"}}
					raw <- data
					wrapped, drained := checkedProviderRelay(t, observer, raw, preamble)
					stream := streamWithContextCleanup(ctx, wrapped, forwarding)
					require.Same(t, data, <-stream)
					synctest.Wait() // The provider is waiting for the next input.
					observer.armed.Store(true)

					switch phase {
					case "received":
						raw <- failed
						observer.requirePaused(t)
						require.Empty(t, raw, "the provider relay must already own the failure")
					case "dropped":
						for range 3 {
							raw <- data
						}
						raw <- failed
						synctest.Wait()
						require.Empty(t, raw)
						require.Len(t, wrapped, cap(wrapped))
						require.Len(t, stream, cap(stream))
					case "eof":
						closeRaw()
						observer.requirePaused(t)
					}

					ctx.Cancel()
					if phase == "dropped" {
						observer.requirePaused(t)
					} else {
						synctest.Wait()
					}
					release()
					synctest.Wait()

					if phase != "eof" {
						select {
						case last, ok := <-stream:
							require.True(t, ok)
							require.NotNil(t, last)
							if phase == "idle" {
								require.NotNil(t, last.BifrostError)
								require.Equal(t, new(499), last.BifrostError.StatusCode)
								require.Equal(t, forwarding.requestType, last.BifrostError.ExtraFields.RequestType)
								require.Equal(t, forwarding.routingInfo, last.BifrostError.ExtraFields.RoutingInfo)
							} else {
								require.Same(t, failed, last)
								requireStreamFailureDetails(t, last, wantFailure)
							}
						default:
							t.Fatal("SDK waited for the raw producer to close")
						}
					}
					select {
					case _, ok := <-stream:
						require.False(t, ok, "expected EOF after the last delivered chunk")
					default:
						t.Fatal("SDK output is still open")
					}
					if phase != "eof" {
						select {
						case <-drained:
							t.Fatal("cleanup finished with the raw producer still open")
						default:
						}
						closeRaw()
					}
					<-drained
				})
			})
		}
	}
}

// TestNilContextStreamShutdownDuringPreambleReplay preserves the event that committed the stream.
func TestNilContextStreamShutdownDuringPreambleReplay(t *testing.T) {
	failed := geminiBlockedStreamChunk(t)
	wantFailure := *failed.BifrostResponsesStreamResponse.Response.Error
	synctest.Test(t, func(t *testing.T) {
		ctx := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)
		defer ctx.Cancel()
		forwarding := &sdkStreamForwarding{BifrostContext: ctx}
		raw := make(chan *schemas.BifrostStreamChunk)
		stopProducer := make(chan struct{})
		defer close(stopProducer)
		metadata := &schemas.BifrostStreamChunk{BifrostChatResponse: &schemas.BifrostChatResponse{ID: "metadata"}}
		go func() {
			defer close(raw)
			for _, event := range []*schemas.BifrostStreamChunk{metadata, metadata, failed} {
				select {
				case raw <- event:
				case <-stopProducer:
					return
				}
			}
			// The SDK must finish while the raw producer is still open.
			<-stopProducer
		}()
		wrapped, _, err := providerUtils.CheckStreamPreambleForError(forwarding, t.Name(), raw, func(chunk *schemas.BifrostStreamChunk) bool {
			return chunk == metadata
		})
		require.Nil(t, err)
		require.NotNil(t, wrapped, "the committing failure must produce a stream")
		synctest.Wait()
		require.Len(t, wrapped, 1, "the second preamble send must be blocked ahead of the failure")
		ctx.Cancel()
		synctest.Wait()
		stream := streamWithContextCleanup(ctx, wrapped, forwarding)
		synctest.Wait()
		var last *schemas.BifrostStreamChunk
		var failures int
	drain:
		for {
			select {
			case chunk, ok := <-stream:
				if !ok {
					break drain
				}
				last = chunk
				if isSDKStreamError(chunk) {
					failures++
				}
			default:
				t.Fatal("SDK stream remained open while the preamble producer was still running")
			}
		}
		require.Same(t, failed, last)
		requireStreamFailureDetails(t, last, wantFailure)
		require.Equal(t, 1, failures)
	})
}

// pendingPluginResult short-circuits a request and can pause error recovery in its post-hook.
type pendingPluginResult struct {
	streamHookRecorder
	raw          chan *schemas.BifrostStreamChunk
	immediateErr *schemas.BifrostError
	entered      chan struct{}
	resume       chan struct{}
}

// PreLLMHook supplies the plugin's stream or its immediate error.
func (p *pendingPluginResult) PreLLMHook(_ *schemas.BifrostContext, _ *schemas.BifrostRequest) (*schemas.BifrostRequest, *schemas.LLMPluginShortCircuit, error) {
	return nil, &schemas.LLMPluginShortCircuit{Stream: p.raw, Error: p.immediateErr}, nil
}

// PostLLMHook holds a recoverable error until the test has observed SDK shutdown.
func (p *pendingPluginResult) PostLLMHook(_ *schemas.BifrostContext, resp *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError, error) {
	if err != nil && p.entered != nil {
		close(p.entered)
		<-p.resume
		return &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{ID: "recovered"}}, nil, nil
	}
	return resp, err, nil
}

// TestNilContextPluginStreamClosure holds the SDK's next read until the plugin has closed its output.
func TestNilContextPluginStreamClosure(t *testing.T) {
	t.Run("closed_before_next_receive", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)
		defer ctx.Cancel()
		forwarding := &sdkStreamForwarding{BifrostContext: ctx}
		source := make(chan *schemas.BifrostStreamChunk, 1)
		last := &schemas.BifrostStreamChunk{BifrostChatResponse: &schemas.BifrostChatResponse{ID: "last"}}
		source <- last
		chunk, ok := forwarding.receivePluginChunk(source)
		require.True(t, ok)
		require.Same(t, last, chunk)
		close(source)
		ctx.Cancel()
		_, ok = forwarding.receivePluginChunk(source)
		require.False(t, ok)
		failure, interrupted := forwarding.stop(true)
		require.Nil(t, failure)
		require.False(t, interrupted, "a ready plugin EOF must survive shutdown between receives")
	})
	for _, ending := range []string{"cancelled", "normal", "upstream_error"} {
		t.Run(ending, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				sdk := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)
				defer sdk.Cancel()
				ctx, cancelPlugin := schemas.NewBifrostContextWithCancel(sdk)
				defer cancelPlugin()
				forwarding := &sdkStreamForwarding{BifrostContext: ctx}
				plugin := &pendingPluginResult{raw: make(chan *schemas.BifrostStreamChunk, 2)}
				account := NewMockAccount()
				account.AddProvider(schemas.OpenAI, 1, 1)
				client := newStreamTestClient(t, account, plugin)
				head := &schemas.BifrostStreamChunk{BifrostChatResponse: &schemas.BifrostChatResponse{ID: "partial"}}
				tail := &schemas.BifrostStreamChunk{BifrostChatResponse: &schemas.BifrostChatResponse{ID: "next"}}
				if ending == "upstream_error" {
					tail = &schemas.BifrostStreamChunk{BifrostError: createBifrostError("upstream unavailable", new(503), nil, false)}
				}
				plugin.raw <- head
				plugin.raw <- tail
				finish := make(chan struct{})
				go func() {
					// On normal completion, close the source and cancel immediately, before
					// the relay that was waiting for the next event needs to run again.
					defer cancelPlugin()
					defer close(plugin.raw)
					select {
					case <-ctx.Done():
					case <-finish:
					}
				}()
				wrapped, err := client.tryStreamRequest(ctx, &schemas.BifrostRequest{
					RequestType: schemas.ChatCompletionStreamRequest,
					ChatRequest: &schemas.BifrostChatRequest{
						Provider: schemas.OpenAI, Model: "test-model",
						Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("test")}}},
					},
				}, 0, forwarding, nil)
				require.Nil(t, err)
				require.NotNil(t, wrapped)
				stream := streamWithContextCleanup(sdk, wrapped, forwarding)
				synctest.Wait()
				require.Len(t, stream, 1, "the partial chunk must fill the SDK output")

				// Keep the SDK blocked sending the second chunk. It can learn why the
				// plugin ended only from the relay's already-closed output on its next read.
				if ending == "normal" {
					close(finish)
				} else {
					cancelPlugin()
				}
				synctest.Wait()
				select {
				case _, open := <-wrapped:
					require.False(t, open, "the plugin relay must have finished both sends")
				default:
					t.Fatal("plugin relay did not close its output")
				}
				first, ok := <-stream
				require.True(t, ok)
				require.NotNil(t, first)
				require.Same(t, head.BifrostChatResponse, first.BifrostChatResponse)
				synctest.Wait() // A terminal error may replace the unread second data chunk.
				require.Len(t, stream, 1, "the SDK must have queued its final chunk")
				last, ok := <-stream
				require.True(t, ok)
				require.NotNil(t, last)
				switch ending {
				case "normal":
					require.Same(t, tail.BifrostChatResponse, last.BifrostChatResponse)
				case "upstream_error":
					require.Same(t, tail.BifrostError, last.BifrostError)
				default:
					require.NotNil(t, last.BifrostError, "plugin cancellation must reach the SDK before EOF")
					require.NotNil(t, last.BifrostError.Error)
					require.Equal(t, new(499), last.BifrostError.StatusCode)
					require.Equal(t, new(schemas.RequestCancelled), last.BifrostError.Error.Type)
					require.ErrorIs(t, last.BifrostError.Error.Error, context.Canceled)
					require.Equal(t, first.BifrostChatResponse.ExtraFields.RoutingInfo, last.BifrostError.ExtraFields.RoutingInfo)
					require.Equal(t, schemas.ChatCompletionStreamRequest, last.BifrostError.ExtraFields.RequestType)
				}
				select {
				case _, ok = <-stream:
					require.False(t, ok, "expected EOF after the final chunk")
				default:
					t.Fatal("SDK output remained open after the plugin relay closed")
				}
			})
		})
	}
}

// blockedStreamCloseTracer holds closure bookkeeping after the relay sees the source EOF.
type blockedStreamCloseTracer struct {
	schemas.NoOpTracer
	closing chan struct{}
	resume  chan struct{}
}

// CreateTrace makes the relay run the tracer's stream close bookkeeping.
func (t *blockedStreamCloseTracer) CreateTrace(string, ...string) string { return "plugin-stream" }

// GetAccumulatedChunks blocks the final trace lookup while the SDK shuts down.
func (t *blockedStreamCloseTracer) GetAccumulatedChunks(string) (*schemas.BifrostResponse, int64, int) {
	close(t.closing)
	<-t.resume
	return nil, 0, 0
}

// TestNilContextPluginStreamEOFBeforeTraceCleanup verifies completed delivery stays EOF
// when shutdown arrives before close bookkeeping finishes.
func TestNilContextPluginStreamEOFBeforeTraceCleanup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		plugin := &pendingPluginResult{raw: make(chan *schemas.BifrostStreamChunk, 1)}
		tracer := &blockedStreamCloseTracer{closing: make(chan struct{}), resume: make(chan struct{})}
		defer close(tracer.resume)
		account := NewMockAccount()
		account.AddProvider(schemas.OpenAI, 1, 1)
		client := newStreamTestClient(t, account, plugin)
		client.SetTracer(tracer)
		head := &schemas.BifrostChatResponse{ID: "last"}
		plugin.raw <- &schemas.BifrostStreamChunk{BifrostChatResponse: head}
		close(plugin.raw)
		stream, err := client.ChatCompletionStreamRequest(nil, &schemas.BifrostChatRequest{
			Provider: schemas.OpenAI, Model: "test-model",
			Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("test")}}},
		})
		require.Nil(t, err)
		require.NotNil(t, stream)
		first, ok := <-stream
		require.True(t, ok)
		require.NotNil(t, first)
		require.Same(t, head, first.BifrostChatResponse)
		synctest.Wait()
		select {
		case <-tracer.closing:
		default:
			t.Fatal("plugin EOF did not reach trace cleanup")
		}
		client.ctx.Cancel()
		synctest.Wait()
		select {
		case last, open := <-stream:
			require.False(t, open, "completed stream should return EOF during shutdown, got %v", last)
		default:
			t.Fatal("SDK waited for trace cleanup instead of returning EOF")
		}
	})
}

// TestNilContextStreamShutdownDuringPluginHook checks cancellation before a plugin publishes a result.
func TestNilContextStreamShutdownDuringPluginHook(t *testing.T) {
	for _, serving := range []schemas.ModelProvider{schemas.OpenAI, schemas.Anthropic} {
		t.Run(string(serving), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				plugin := &pendingPluginResult{raw: make(chan *schemas.BifrostStreamChunk), entered: make(chan struct{}), resume: make(chan struct{})}
				defer close(plugin.raw)
				defer close(plugin.resume)
				account := NewMockAccount()
				account.AddProvider(schemas.OpenAI, 1, 1)
				req := &schemas.BifrostChatRequest{
					Provider: schemas.OpenAI, Model: "test-model",
					Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("test")}}},
				}
				wantRoute := schemas.RoutingInfo{Provider: serving, Model: "plugin-model", RequestedProvider: req.Provider, RequestedModel: req.Model}
				var plugins []schemas.LLMPlugin
				wantOriginal := wantRoute.Model
				if serving != req.Provider {
					account.AddProvider(serving, 1, 1)
					req.Fallbacks = []schemas.Fallback{{Provider: serving, Model: "fallback-model"}}
					plugins = append(plugins, &primaryRefusingPlugin{refuses: req.Provider})
					wantRoute.IsFallback = true
					wantRoute.PrimaryProvider, wantRoute.PrimaryModel = new(req.Provider), new(req.Model)
					wantOriginal = req.Model
				}
				plugins = append(plugins, &fallbackModelRewritingPlugin{provider: serving, model: wantRoute.Model}, plugin)
				client := newStreamTestClient(t, account, plugins...)
				stream, err := client.ChatCompletionStreamRequest(nil, req)
				require.Nil(t, err)
				require.NotNil(t, stream)
				plugin.raw <- &schemas.BifrostStreamChunk{BifrostChatResponse: &schemas.BifrostChatResponse{ID: "partial"}}
				first, ok := <-stream
				require.True(t, ok)
				require.NotNil(t, first)
				require.NotNil(t, first.BifrostChatResponse)
				require.Equal(t, "partial", first.BifrostChatResponse.ID)
				fields := first.BifrostChatResponse.ExtraFields
				require.Equal(t, schemas.ChatCompletionStreamRequest, fields.RequestType)
				require.Equal(t, wantRoute, fields.RoutingInfo)
				require.Equal(t, serving, fields.Provider)
				require.Equal(t, wantOriginal, fields.OriginalModelRequested)
				require.Equal(t, wantRoute.Model, fields.ResolvedModelUsed)
				plugin.raw <- &schemas.BifrostStreamChunk{BifrostError: createBifrostError("unprocessed", new(503), nil, false)}
				synctest.Wait()
				select {
				case <-plugin.entered:
				default:
					t.Fatal("plugin post-hook did not receive the upstream error")
				}
				client.ctx.Cancel()
				synctest.Wait()
				select {
				case last, ok := <-stream:
					require.True(t, ok, "shutdown must deliver a terminal chunk before EOF")
					require.NotNil(t, last)
					require.NotNil(t, last.BifrostError)
					require.Equal(t, new(499), last.BifrostError.StatusCode)
					require.NotNil(t, last.BifrostError.Error)
					require.Equal(t, new(schemas.RequestCancelled), last.BifrostError.Error.Type)
					require.ErrorIs(t, last.BifrostError.Error.Error, context.Canceled)
					require.Equal(t, fields.RequestType, last.BifrostError.ExtraFields.RequestType)
					require.Equal(t, fields.RoutingInfo, last.BifrostError.ExtraFields.RoutingInfo)
					require.Equal(t, fields.Provider, last.BifrostError.ExtraFields.Provider)
					require.Equal(t, fields.OriginalModelRequested, last.BifrostError.ExtraFields.OriginalModelRequested)
					require.Equal(t, fields.ResolvedModelUsed, last.BifrostError.ExtraFields.ResolvedModelUsed)
				default:
					t.Fatal("SDK waited for the plugin post-hook")
				}
				synctest.Wait()
				select {
				case extra, ok := <-stream:
					require.False(t, ok, "expected EOF after the shutdown error, got %v", extra)
				default:
					t.Fatal("SDK waited for the plugin post-hook before closing the stream")
				}
			})
		})
	}
}

// copyingStreamModelRewriter returns a new chat request while leaving its input unchanged.
type copyingStreamModelRewriter struct{ fallbackModelRewritingPlugin }

func (p *copyingStreamModelRewriter) PreLLMHook(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) (*schemas.BifrostRequest, *schemas.LLMPluginShortCircuit, error) {
	chat := *req.ChatRequest
	return p.fallbackModelRewritingPlugin.PreLLMHook(ctx, &schemas.BifrostRequest{RequestType: req.RequestType, ChatRequest: &chat})
}

// editingFallbackChunkPlugin edits the first chunk's primary model through its route pointer.
type editingFallbackChunkPlugin struct {
	pendingPluginResult
	seen []string
}

// PostLLMHook records what each chunk sees before changing the first one in place.
func (p *editingFallbackChunkPlugin) PostLLMHook(_ *schemas.BifrostContext, resp *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError, error) {
	if resp != nil && resp.ChatResponse != nil {
		if model := resp.ChatResponse.ExtraFields.RoutingInfo.PrimaryModel; model != nil {
			p.seen = append(p.seen, *model)
			if len(p.seen) == 1 {
				*model = "hook edit"
			}
		}
	}
	return resp, err, nil
}

// TestPluginFallbackChunksOwnRoute checks the post-hook, client chunks and header snapshot independently.
func TestPluginFallbackChunksOwnRoute(t *testing.T) {
	account := NewMockAccount()
	account.AddProvider(schemas.OpenAI, 1, 1)
	plugin := &editingFallbackChunkPlugin{}
	plugin.raw = make(chan *schemas.BifrostStreamChunk, 2)
	for _, id := range []string{"first", "second"} {
		resp := &schemas.BifrostChatResponse{ID: id}
		resp.ExtraFields.RoutingInfo.ServerSideFallbackModel = new("server-" + id)
		plugin.raw <- &schemas.BifrostStreamChunk{BifrostChatResponse: resp}
	}
	close(plugin.raw)
	client := newStreamTestClient(t, account, plugin)
	ctx := schemas.NewBifrostContext(t.Context(), time.Now().Add(5*time.Second))
	defer ctx.Cancel()
	stream, err := client.ChatCompletionStreamRequest(ctx, &schemas.BifrostChatRequest{
		Provider: schemas.Anthropic, Model: "primary", Fallbacks: []schemas.Fallback{{Provider: schemas.OpenAI, Model: "served"}},
		Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("test")}}},
	})
	require.Nil(t, err)
	require.NotNil(t, stream)
	var delivered []*string
	for chunk := range stream {
		require.NotNil(t, chunk)
		require.NotNil(t, chunk.BifrostChatResponse)
		fields := chunk.BifrostChatResponse.ExtraFields
		require.Equal(t, new("primary"), fields.RoutingInfo.PrimaryModel)
		require.Equal(t, "primary", fields.OriginalModelRequested)
		require.Equal(t, new("server-"+chunk.BifrostChatResponse.ID), fields.RoutingInfo.ServerSideFallbackModel)
		delivered = append(delivered, fields.RoutingInfo.PrimaryModel)
	}
	require.Equal(t, []string{"primary", "primary"}, plugin.seen)
	require.Len(t, delivered, 2)
	*delivered[0] = "client edit"
	require.Equal(t, "primary", *delivered[1])
	headers, ok := ctx.Value(schemas.BifrostContextKeyRoutingInfo).(schemas.RoutingInfo)
	require.True(t, ok)
	require.Equal(t, new("primary"), headers.PrimaryModel)
}

// TestPluginStreamPreservesUpstreamError checks how a rewritten plugin route fills missing error attribution.
func TestPluginStreamPreservesUpstreamError(t *testing.T) {
	for _, tc := range []struct {
		attribution string
		immediate   bool
	}{
		{"upstream", false}, {"legacy", false},
		{"type_only", false}, {"type_only", true},
		{"route_only", false}, {"route_only", true},
		{"requested_only", false}, {"requested_only", true},
		{"replacement", false}, {"replacement", true},
	} {
		t.Run(fmt.Sprintf("%s/immediate=%t", tc.attribution, tc.immediate), func(t *testing.T) {
			account := NewMockAccount()
			account.AddProvider(schemas.OpenAI, 1, 1)
			plugin := &responseRouteRecorder{}
			upstream := createBifrostError("upstream unavailable", new(503), new("upstream_unavailable"), false)
			delivered := upstream
			if tc.attribution == "upstream" || tc.attribution == "type_only" {
				upstream.ExtraFields.RequestType = schemas.ResponsesStreamRequest
			}
			switch tc.attribution {
			case "legacy":
				upstream.ExtraFields.OriginalModelRequested = "upstream-model"
			case "upstream", "route_only":
				route := schemas.RoutingInfo{Provider: schemas.Gemini, Model: "upstream-model"}
				if tc.attribution == "upstream" {
					route.ResolvedKeyAlias = &schemas.ResolvedKeyAlias{ModelID: "wire-model", ModelName: new("catalog-model")}
				}
				upstream.PopulateRoutingInfo(route)
			case "requested_only":
				upstream.ExtraFields.RoutingInfo.RequestedModel = "upstream-request"
				if tc.immediate {
					upstream.ExtraFields.RoutingInfo.RequestedProvider = schemas.Vertex
				}
			case "replacement":
				delivered = createBifrostError("upstream unavailable", new(503), new("upstream_unavailable"), false)
				delivered.PopulateRoutingInfo(schemas.RoutingInfo{Provider: schemas.Gemini, Model: "replacement-model"})
				if tc.immediate {
					delivered.ExtraFields.RequestType = schemas.ResponsesStreamRequest
				}
				plugin.replacement = delivered
			}
			want := upstream.ExtraFields
			want.RoutingInfo = want.RoutingInfo.Clone()
			if want.RequestType == "" {
				want.RequestType = schemas.ChatCompletionStreamRequest
			}
			if tc.attribution == "type_only" || tc.attribution == "requested_only" || tc.attribution == "replacement" {
				want.RoutingInfo = schemas.RoutingInfo{Provider: schemas.OpenAI, Model: "plugin-model", RequestedProvider: schemas.OpenAI, RequestedModel: "test-model"}
				if tc.attribution == "requested_only" {
					want.RoutingInfo.RequestedModel = "upstream-request"
					want.RoutingInfo.RequestedProvider = upstream.ExtraFields.RoutingInfo.RequestedProvider
				}
				want.Provider, want.OriginalModelRequested, want.ResolvedModelUsed = schemas.OpenAI, "plugin-model", "plugin-model"
			}
			wantDelivered := want
			wantDelivered.RetryAfter = 120
			if plugin.replacement != nil {
				wantDelivered = delivered.ExtraFields
				if !tc.immediate {
					wantDelivered.RequestType = schemas.ChatCompletionStreamRequest
				}
			}
			if tc.immediate {
				plugin.immediateErr = upstream
			} else {
				plugin.raw = make(chan *schemas.BifrostStreamChunk, 2)
				plugin.raw <- &schemas.BifrostStreamChunk{BifrostChatResponse: &schemas.BifrostChatResponse{ID: "partial"}}
				plugin.raw <- &schemas.BifrostStreamChunk{BifrostError: upstream}
				close(plugin.raw)
			}
			client := newStreamTestClient(t, account, &copyingStreamModelRewriter{fallbackModelRewritingPlugin{provider: schemas.OpenAI, model: "plugin-model"}}, plugin)
			ctx := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)
			defer ctx.Cancel()
			stream, err := client.ChatCompletionStreamRequest(ctx, &schemas.BifrostChatRequest{
				Provider: schemas.OpenAI, Model: "test-model",
				Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("test")}}},
			})
			if tc.immediate {
				require.Nil(t, stream)
			} else {
				require.Nil(t, err)
				require.NotNil(t, stream)
				chunk, ok := <-stream
				require.True(t, ok)
				require.NotNil(t, chunk)
				require.NotNil(t, chunk.BifrostChatResponse)
				require.Equal(t, "plugin-model", chunk.BifrostChatResponse.ExtraFields.RoutingInfo.Model)
				chunk, ok = <-stream
				require.True(t, ok)
				require.NotNil(t, chunk)
				err = chunk.BifrostError
				_, ok = <-stream
				require.False(t, ok)
			}
			require.Same(t, delivered, err)
			require.Equal(t, new(503), err.StatusCode)
			require.NotNil(t, err.Error)
			require.Equal(t, new("upstream_unavailable"), err.Error.Type)
			require.Equal(t, "upstream unavailable", err.Error.Message)
			require.Equal(t, want, plugin.errorFields)
			require.Equal(t, wantDelivered, err.ExtraFields)
			if tc.attribution == "upstream" {
				alias := err.ExtraFields.RoutingInfo.ResolvedKeyAlias
				require.NotNil(t, alias)
				require.Equal(t, "wire-model", alias.ModelID)
				require.Equal(t, new("catalog-model"), alias.ModelName)
			}
		})
	}
}

// responseRouteRecorder captures the metadata the post-hook sees before the client receives the event.
type responseRouteRecorder struct {
	pendingPluginResult
	seen        schemas.BifrostResponseExtraFields
	errorFields schemas.BifrostErrorExtraFields
	replacement *schemas.BifrostError
}

// PostLLMHook records the incoming route and edits failure attribution before returning it.
func (p *responseRouteRecorder) PostLLMHook(_ *schemas.BifrostContext, resp *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError, error) {
	if resp != nil && resp.ResponsesStreamResponse != nil {
		p.seen = resp.ResponsesStreamResponse.ExtraFields
		if isResponsesStreamFailure(resp.ResponsesStreamResponse) {
			fields := &resp.ResponsesStreamResponse.ExtraFields
			fields.RequestType, fields.Provider = schemas.EmbeddingRequest, schemas.Bedrock
			fields.RoutingInfo.Provider, fields.RoutingInfo.Model = schemas.Bedrock, "post-hook"
			fields.OriginalModelRequested, fields.ResolvedModelUsed = "changed", "changed"
		}
	}
	if err != nil {
		p.errorFields = err.ExtraFields
		p.errorFields.RoutingInfo = p.errorFields.RoutingInfo.Clone()
		err.ExtraFields.RequestType = schemas.EmbeddingRequest
		if alias := err.ExtraFields.RoutingInfo.ResolvedKeyAlias; alias != nil {
			alias.ModelID = "changed"
			if alias.ModelName != nil {
				*alias.ModelName = "changed"
			}
		} else {
			err.ExtraFields.RoutingInfo = schemas.RoutingInfo{Provider: schemas.Bedrock, Model: "post-hook"}
		}
		err.ExtraFields.Provider, err.ExtraFields.OriginalModelRequested, err.ExtraFields.ResolvedModelUsed = schemas.Anthropic, "changed", "changed"
		err.ExtraFields.RetryAfter = 120
		if p.replacement != nil {
			return nil, p.replacement, nil
		}
	}
	return resp, err, nil
}

// TestPluginStreamResponsesFailureRouting covers terminal Responses events forwarded by a plugin.
func TestPluginStreamResponsesFailureRouting(t *testing.T) {
	for _, tc := range []struct {
		event       schemas.ResponsesStreamResponseType
		attribution string
	}{
		{schemas.ResponsesStreamResponseTypeFailed, "upstream"},
		{schemas.ResponsesStreamResponseTypeFailed, "legacy"},
		{schemas.ResponsesStreamResponseTypeFailed, "none"},
		{schemas.ResponsesStreamResponseTypeFailed, "requested_only"},
		{schemas.ResponsesStreamResponseTypeError, "upstream"},
		{schemas.ResponsesStreamResponseTypeError, "legacy"},
		{schemas.ResponsesStreamResponseTypeError, "none"},
		{schemas.ResponsesStreamResponseTypeError, "requested_only"},
		{schemas.ResponsesStreamResponseTypeCreated, "upstream"},
	} {
		t.Run(string(tc.event)+"/"+tc.attribution, func(t *testing.T) {
			account := NewMockAccount()
			account.AddProvider(schemas.OpenAI, 1, 1)
			event := &schemas.BifrostResponsesStreamResponse{Type: tc.event}
			var wantFailure schemas.ResponsesResponseError
			switch tc.event {
			case schemas.ResponsesStreamResponseTypeFailed:
				event = geminiBlockedStreamChunk(t).BifrostResponsesStreamResponse
				wantFailure = *event.Response.Error
			case schemas.ResponsesStreamResponseTypeError:
				event.Message = new("upstream overloaded")
			}
			switch tc.attribution {
			case "upstream":
				route := schemas.RoutingInfo{Provider: schemas.Gemini, Model: "upstream-model", Key: "upstream-key"}
				event.ExtraFields = route.ToExtraFields(schemas.ChatCompletionStreamRequest)
			case "legacy":
				event.ExtraFields = schemas.BifrostResponseExtraFields{OriginalModelRequested: "upstream-model"}
			case "requested_only":
				event.ExtraFields.RoutingInfo.RequestedModel = "upstream-request"
			default:
				event.ExtraFields = schemas.BifrostResponseExtraFields{RequestType: schemas.ResponsesStreamRequest}
			}
			original := event.ExtraFields
			if original.RequestType == "" {
				original.RequestType = schemas.ResponsesStreamRequest
			}
			plugin := &responseRouteRecorder{pendingPluginResult: pendingPluginResult{raw: make(chan *schemas.BifrostStreamChunk, 1)}}
			plugin.raw <- &schemas.BifrostStreamChunk{BifrostResponsesStreamResponse: event}
			close(plugin.raw)
			client := newStreamTestClient(t, account, &fallbackModelRewritingPlugin{provider: schemas.OpenAI, model: "plugin-model"}, plugin)
			stream, err := client.ResponsesStreamRequest(nil, &schemas.BifrostResponsesRequest{
				Provider: schemas.OpenAI, Model: "requested",
				Input: []schemas.ResponsesMessage{{Role: new(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: new("test")}}},
			})
			require.Nil(t, err)
			require.NotNil(t, stream)
			chunk, ok := <-stream
			require.True(t, ok)
			require.NotNil(t, chunk)
			require.Same(t, event, chunk.BifrostResponsesStreamResponse)
			require.Equal(t, tc.event, chunk.BifrostResponsesStreamResponse.Type)
			switch tc.event {
			case schemas.ResponsesStreamResponseTypeError:
				require.Equal(t, new("upstream overloaded"), chunk.BifrostResponsesStreamResponse.Message)
			case schemas.ResponsesStreamResponseTypeFailed:
				requireStreamFailureDetails(t, chunk, wantFailure)
			}
			require.Equal(t, plugin.seen, chunk.BifrostResponsesStreamResponse.ExtraFields)
			if (tc.attribution == "upstream" || tc.attribution == "legacy") && tc.event != schemas.ResponsesStreamResponseTypeCreated {
				require.Equal(t, original, chunk.BifrostResponsesStreamResponse.ExtraFields)
			} else {
				fields := chunk.BifrostResponsesStreamResponse.ExtraFields
				require.Equal(t, schemas.ResponsesStreamRequest, fields.RequestType)
				require.Equal(t, schemas.OpenAI, fields.RoutingInfo.Provider)
				require.Equal(t, "plugin-model", fields.RoutingInfo.Model)
				wantRequested := "requested"
				if tc.attribution == "requested_only" {
					wantRequested = "upstream-request"
					require.Empty(t, fields.RoutingInfo.RequestedProvider, "the upstream requested a bare model")
				}
				require.Equal(t, wantRequested, fields.RoutingInfo.RequestedModel)
				require.Equal(t, schemas.OpenAI, fields.Provider)
				require.Equal(t, "plugin-model", fields.OriginalModelRequested)
				require.Equal(t, "plugin-model", fields.ResolvedModelUsed)
			}
			_, ok = <-stream
			require.False(t, ok)
		})
	}
}

// fixedStreamResponse supplies a single response from a pre-hook.
type fixedStreamResponse struct {
	fakeRoutingPlugin
	response *schemas.BifrostResponse
}

// PreLLMHook answers the request before dispatch to a provider worker.
func (p *fixedStreamResponse) PreLLMHook(_ *schemas.BifrostContext, req *schemas.BifrostRequest) (*schemas.BifrostRequest, *schemas.LLMPluginShortCircuit, error) {
	return req, &schemas.LLMPluginShortCircuit{Response: p.response}, nil
}

// TestPluginStreamPassthroughPayload covers the single-response and channel forms of a passthrough short circuit.
func TestPluginStreamPassthroughPayload(t *testing.T) {
	for _, channel := range []bool{false, true} {
		t.Run(fmt.Sprintf("channel=%t", channel), func(t *testing.T) {
			data := &schemas.BifrostPassthroughResponse{ServedModel: "served-model"}
			var plugin schemas.LLMPlugin = &fixedStreamResponse{fakeRoutingPlugin: fakeRoutingPlugin{name: "passthrough"}, response: &schemas.BifrostResponse{PassthroughResponse: data}}
			if channel {
				source := make(chan *schemas.BifrostStreamChunk, 1)
				source <- &schemas.BifrostStreamChunk{BifrostPassthroughResponse: data}
				close(source)
				plugin = &pendingPluginResult{raw: source}
			}
			account := NewMockAccount()
			account.AddProvider(schemas.OpenAI, 1, 1)
			client := newStreamTestClient(t, account, plugin)
			stream, err := client.PassthroughStream(nil, schemas.OpenAI, &schemas.BifrostPassthroughRequest{Method: http.MethodGet, Path: "/events", Model: "test-model"})
			require.Nil(t, err)
			require.NotNil(t, stream)
			chunk, ok := <-stream
			require.True(t, ok)
			require.NotNil(t, chunk)
			require.Same(t, data, chunk.BifrostPassthroughResponse)
			require.Equal(t, "served-model", chunk.BifrostPassthroughResponse.ServedModel)
			_, ok = <-stream
			require.False(t, ok)
		})
	}
}

// emptyStreamPostHook drops its input unless the test supplies a recovery response.
type emptyStreamPostHook struct {
	fakeRoutingPlugin
	inputErr *schemas.BifrostError
	recovery *schemas.BifrostResponse
}

// PostLLMHook records the original error and returns the configured recovery outcome.
func (p *emptyStreamPostHook) PostLLMHook(_ *schemas.BifrostContext, _ *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError, error) {
	p.inputErr = err
	if p.recovery != nil {
		return p.recovery, nil, nil
	}
	return nil, nil, io.ErrUnexpectedEOF
}

// TestPluginStreamShortCircuitPostHookResult exercises each outcome of a single-response short circuit.
func TestPluginStreamShortCircuitPostHookResult(t *testing.T) {
	const wantID, wantB64 = "image", "aW1hZ2U="
	for _, direct := range []bool{true, false} {
		t.Run(fmt.Sprintf("image/direct=%t", direct), func(t *testing.T) {
			image := &schemas.BifrostImageGenerationStreamResponse{
				ID: wantID, B64JSON: wantB64,
				ExtraFields: schemas.BifrostResponseExtraFields{RawRequest: "request", RawResponse: "stored response"},
			}
			resp := &schemas.BifrostResponse{ImageGenerationStreamResponse: image}
			plugins := []schemas.LLMPlugin{&fixedStreamResponse{fakeRoutingPlugin: fakeRoutingPlugin{name: "image-answer"}, response: resp}}
			if !direct {
				plugins = []schemas.LLMPlugin{
					&emptyStreamPostHook{fakeRoutingPlugin: fakeRoutingPlugin{name: "image-recovery"}, recovery: resp},
					&primaryRefusingPlugin{refuses: schemas.OpenAI},
				}
			}
			account := NewMockAccount()
			account.AddProvider(schemas.OpenAI, 1, 1)
			client := newStreamTestClient(t, account, plugins...)
			ctx := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)
			defer ctx.Cancel()
			applyRawCaptureSignals(ctx, &schemas.ProviderConfig{StoreRawRequestResponse: true, SendBackRawRequest: true})
			stream, err := client.ImageGenerationStreamRequest(ctx, &schemas.BifrostImageGenerationRequest{
				Provider: schemas.OpenAI, Model: "image-model", Input: &schemas.ImageGenerationInput{Prompt: "test"},
			})
			require.Nil(t, err)
			require.NotNil(t, stream)
			require.Equal(t, 1, cap(stream))
			chunk, ok := <-stream
			require.True(t, ok)
			require.NotNil(t, chunk)
			got := chunk.BifrostImageGenerationStreamResponse
			require.NotNil(t, got)
			require.Equal(t, wantID, got.ID)
			require.Equal(t, wantB64, got.B64JSON)
			require.Equal(t, schemas.ImageGenerationStreamRequest, got.ExtraFields.RequestType)
			require.Equal(t, "request", got.ExtraFields.RawRequest)
			require.Nil(t, got.ExtraFields.RawResponse)
			require.Equal(t, "request", image.ExtraFields.RawRequest)
			require.Equal(t, "stored response", image.ExtraFields.RawResponse)
			_, ok = <-stream
			require.False(t, ok)
		})
	}
	for _, outcome := range []string{"removed_response", "unrecovered_error", "recovered_response"} {
		t.Run(outcome, func(t *testing.T) {
			account := NewMockAccount()
			account.AddProvider(schemas.OpenAI, 1, 1)
			hook := &emptyStreamPostHook{fakeRoutingPlugin: fakeRoutingPlugin{name: "post-hook-result"}}
			var answer schemas.LLMPlugin = &primaryRefusingPlugin{refuses: schemas.OpenAI}
			switch outcome {
			case "removed_response":
				answer = &fallbackAnsweringPlugin{answers: schemas.OpenAI}
			case "recovered_response":
				hook.recovery = &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{ID: "recovered"}}
			}
			client := newStreamTestClient(t, account, hook, answer)
			var stream chan *schemas.BifrostStreamChunk
			var err *schemas.BifrostError
			require.NotPanics(t, func() {
				stream, err = client.ChatCompletionStreamRequest(nil, &schemas.BifrostChatRequest{
					Provider: schemas.OpenAI, Model: "test-model",
					Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("test")}}},
				})
			})
			if hook.recovery != nil {
				require.Nil(t, err)
				require.NotNil(t, stream)
				chunk, ok := <-stream
				require.True(t, ok)
				require.NotNil(t, chunk)
				require.Same(t, hook.recovery.ChatResponse, chunk.BifrostChatResponse)
				_, ok = <-stream
				require.False(t, ok)
				return
			}
			require.Nil(t, stream)
			require.NotNil(t, err)
			if outcome == "unrecovered_error" {
				require.Same(t, hook.inputErr, err)
				require.Equal(t, new(http.StatusForbidden), err.StatusCode)
			} else {
				require.Equal(t, new(http.StatusInternalServerError), err.StatusCode)
				require.NotNil(t, err.Error)
				require.Contains(t, err.Error.Message, "neither a response nor an error")
			}
			require.Equal(t, schemas.ChatCompletionStreamRequest, err.ExtraFields.RequestType)
			require.Equal(t, schemas.OpenAI, err.ExtraFields.RoutingInfo.Provider)
			require.Equal(t, "test-model", err.ExtraFields.RoutingInfo.Model)
		})
	}
}

// TestNilContextStreamShutdown checks which error reaches an SDK caller who stops reading before shutdown.
func TestNilContextStreamShutdown(t *testing.T) {
	data := &schemas.BifrostStreamChunk{BifrostChatResponse: &schemas.BifrostChatResponse{ID: "partial"}}
	providerError := &schemas.BifrostStreamChunk{BifrostError: createBifrostError("upstream overloaded", new(503), new("overloaded_error"), false)}
	providerError.BifrostError.ExtraFields.RequestType = schemas.ResponsesStreamRequest
	providerError.BifrostError.PopulateRoutingInfo(schemas.RoutingInfo{Provider: schemas.Gemini, Model: "upstream-model"})
	statusOnly := &schemas.BifrostStreamChunk{BifrostError: &schemas.BifrostError{StatusCode: new(504)}}
	upstreamCancelled := &schemas.BifrostStreamChunk{BifrostError: createBifrostError("cancelled upstream", new(499), new(schemas.RequestCancelled), false)}
	blocked := geminiBlockedStreamChunk(t)
	wantFailure := *blocked.BifrostResponsesStreamResponse.Response.Error
	eventError := &schemas.BifrostStreamChunk{BifrostResponsesStreamResponse: &schemas.BifrostResponsesStreamResponse{
		Type: schemas.ResponsesStreamResponseTypeError, Message: new("too many requests"),
	}}
	emptyError := &schemas.BifrostStreamChunk{BifrostError: &schemas.BifrostError{Error: &schemas.ErrorField{}}}
	for _, tc := range []struct {
		name              string
		outputTail, held  *schemas.BifrostStreamChunk
		queued, wantError *schemas.BifrostStreamChunk
	}{
		{"queued_error", data, data, providerError, providerError},
		{"queued_status_only", data, data, statusOnly, statusOnly},
		{"queued_upstream_cancel", data, data, upstreamCancelled, upstreamCancelled},
		{"in_flight_error", data, providerError, nil, providerError},
		{"forwarded_error", providerError, nil, nil, providerError},
		{"in_flight_response_failed", data, blocked, nil, blocked},
		{"queued_response_failed", data, data, blocked, blocked},
		{"forwarded_response_failed", blocked, nil, nil, blocked},
		{"in_flight_response_error", data, eventError, nil, eventError},
		{"no_error", data, data, nil, nil},
		{"empty_error", data, emptyError, nil, nil},
		{"idle", nil, nil, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var wantErrorJSON string
				if tc.wantError != nil && tc.wantError.BifrostError != nil {
					wantErrorJSON = tc.wantError.BifrostError.String()
				}
				instance, shutdown := context.WithCancel(t.Context())
				defer shutdown()
				ctx := schemas.NewBifrostContext(instance, schemas.NoDeadline)
				source := make(chan *schemas.BifrostStreamChunk, 2)
				defer close(source) // The SDK must close its output before the producer exits.
				stream := streamWithContextCleanup(ctx, source, &sdkStreamForwarding{
					BifrostContext: ctx,
					requestType:    schemas.ChatCompletionStreamRequest,
					routingInfo:    schemas.RoutingInfo{Provider: schemas.OpenAI, Model: "sdk-model"},
				})
				source <- data
				require.Same(t, data, <-stream)
				if tc.outputTail != nil {
					source <- data
					source <- tc.outputTail
					synctest.Wait()
					require.Len(t, stream, cap(stream))
				}
				if tc.held != nil {
					source <- tc.held
					synctest.Wait()
					require.Empty(t, source, "the relay must already hold the blocked chunk")
				}
				if tc.queued != nil {
					source <- data
					source <- tc.queued
				}

				shutdown()
				synctest.Wait()
				var received []*schemas.BifrostStreamChunk
				for range len(stream) {
					received = append(received, <-stream)
				}
				select {
				case _, ok := <-stream:
					require.False(t, ok, "shutdown must complete before the caller resumes reading")
				default:
					t.Fatal("SDK stream is still open after shutdown")
				}
				require.NotEmpty(t, received)
				last := received[len(received)-1]
				require.NotNil(t, last, "shutdown must deliver a terminal chunk")
				for _, chunk := range received[:len(received)-1] {
					require.Same(t, data, chunk, "only the last chunk may report an error")
				}
				if tc.wantError == nil {
					require.NotNil(t, last.BifrostError)
					require.NotNil(t, last.BifrostError.Error)
					require.Equal(t, new(schemas.RequestCancelled), last.BifrostError.Error.Type)
					require.Equal(t, new(499), last.BifrostError.StatusCode)
					require.ErrorIs(t, last.BifrostError.Error.Error, context.Canceled)
				} else {
					require.Same(t, tc.wantError, last, "preserve the original chunk and all its metadata")
					switch {
					case wantErrorJSON != "":
						require.NotNil(t, last.BifrostError)
						require.JSONEq(t, wantErrorJSON, last.BifrostError.String())
					case tc.wantError == blocked:
						requireStreamFailureDetails(t, last, wantFailure)
					case tc.wantError == eventError:
						require.NotNil(t, last.BifrostResponsesStreamResponse)
						require.Equal(t, schemas.ResponsesStreamResponseTypeError, last.BifrostResponsesStreamResponse.Type)
						require.Equal(t, new("too many requests"), last.BifrostResponsesStreamResponse.Message)
					}
				}
			})
		})
	}
}

type bufferedSDKStreamProvider struct {
	schemas.Provider
	finished  chan<- *schemas.BifrostContext
	rejected  chan<- string
	editAlias bool
}

func (p *bufferedSDKStreamProvider) ChatCompletionStream(ctx *schemas.BifrostContext, runner schemas.PostHookRunner, finalize func(context.Context), _ schemas.Key, req *schemas.BifrostChatRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	if p.rejected != nil {
		p.rejected <- req.Model
		return nil, createBifrostError("primary unavailable", new(503), nil, false)
	}
	if p.editAlias {
		route, _ := ctx.Value(schemas.BifrostContextKeyRoutingInfo).(schemas.RoutingInfo)
		if route.ResolvedKeyAlias != nil {
			route.ResolvedKeyAlias.ModelID = "provider-edit"
		}
	}
	source := make(chan *schemas.BifrostStreamChunk, 2)
	go func() {
		defer func() {
			close(source)
			p.finished <- ctx
		}()
		defer finalize(ctx)
		// The provider can finish before the first read, with more chunks pending
		// than fit into the returned two-slot channel.
		for i := range 5 {
			resp := &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{ID: fmt.Sprint(i)}}
			providerUtils.ProcessAndSendResponse(ctx, runner, resp, source, finalize)
		}
	}()
	return source, nil
}

// fallbackStreamRecovery answers the fallback's error and retains its context so the test can inspect the header snapshot.
type fallbackStreamRecovery struct {
	errorRecoveringPlugin
	ctx *schemas.BifrostContext
}

// PostLLMHook recovers only the fallback so the failed primary reaches the real fallback loop.
func (p *fallbackStreamRecovery) PostLLMHook(ctx *schemas.BifrostContext, resp *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError, error) {
	if index, _ := ctx.Value(schemas.BifrostContextKeyFallbackIndex).(int); index == 1 && err != nil {
		p.ctx = ctx
		return &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{ID: "recovered"}}, nil, nil
	}
	return resp, err, nil
}

// TestStreamFallbackRecoveryBeforeDispatch checks the single recovered chunk and the route published for HTTP headers.
func TestStreamFallbackRecoveryBeforeDispatch(t *testing.T) {
	for _, sdkOwned := range []bool{false, true} {
		for _, closedQueue := range []bool{false, true} {
			t.Run(fmt.Sprintf("sdk=%t/closed_queue=%t", sdkOwned, closedQueue), func(t *testing.T) {
				var hits atomic.Int32
				upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					hits.Add(1)
					http.Error(w, "primary unavailable", http.StatusServiceUnavailable)
				}))
				t.Cleanup(upstream.Close)
				account := NewMockAccount()
				account.AddProviderWithBaseURL(schemas.OpenAI, 1, 1, upstream.URL)
				account.configs[schemas.OpenAI].NetworkConfig.MaxRetries = 0
				account.keys[schemas.OpenAI][0].Models = schemas.WhiteList{"*"}
				account.keys[schemas.OpenAI][0].Aliases = schemas.KeyAliases{"primary": {ModelID: "primary-wire"}}
				account.AddProviderWithBaseURL(schemas.Anthropic, 1, 1, upstream.URL)
				account.SetKeysForProvider(schemas.Anthropic, nil)
				plugin := &fallbackStreamRecovery{}
				client := newStreamTestClient(t, account, &fallbackModelRewritingPlugin{provider: schemas.Anthropic, model: "rewritten"}, plugin)
				if closedQueue {
					q, err := client.getProviderQueue(schemas.Anthropic)
					require.Nil(t, err)
					q.signalClosing()
				}
				var ctx *schemas.BifrostContext
				if !sdkOwned {
					ctx = schemas.NewBifrostContext(t.Context(), time.Now().Add(5*time.Second))
					defer ctx.Cancel()
				}
				stream, err := client.ChatCompletionStreamRequest(ctx, &schemas.BifrostChatRequest{
					Provider: schemas.OpenAI, Model: "primary",
					Input:     []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("test")}}},
					Fallbacks: []schemas.Fallback{{Provider: schemas.Anthropic, Model: "backup"}},
				})
				require.Nil(t, err)
				require.NotNil(t, stream)
				require.NotNil(t, plugin.ctx)
				want := schemas.RoutingInfo{Provider: schemas.Anthropic, Model: "rewritten", IsFallback: true,
					PrimaryProvider: new(schemas.OpenAI), PrimaryModel: new("primary"), RequestedProvider: schemas.OpenAI, RequestedModel: "primary"}
				header, ok := plugin.ctx.Value(schemas.BifrostContextKeyRoutingInfo).(schemas.RoutingInfo)
				require.True(t, ok)
				require.Equal(t, want, header)
				header = header.Clone()
				chunk, ok := <-stream
				require.True(t, ok)
				require.NotNil(t, chunk)
				require.NotNil(t, chunk.BifrostChatResponse)
				require.Equal(t, "recovered", chunk.BifrostChatResponse.ID)
				fields := chunk.BifrostChatResponse.ExtraFields
				require.Equal(t, header, fields.RoutingInfo)
				require.Equal(t, schemas.ChatCompletionStreamRequest, fields.RequestType)
				require.Equal(t, "primary", fields.OriginalModelRequested)
				require.Equal(t, "rewritten", fields.ResolvedModelUsed)
				_, ok = <-stream
				require.False(t, ok)
				require.EqualValues(t, 1, hits.Load())
			})
		}
	}
}

// TestNilContextStreamLifetimeWithFullBuffer checks resumed delivery and attributed terminal errors.
func TestNilContextStreamLifetimeWithFullBuffer(t *testing.T) {
	for _, tc := range []struct {
		ending  string
		primary string
	}{
		{"resume", "serving"},
		{"timeout", "serving"},
		{"timeout", "unconfigured"},
		{"shutdown", "unconfigured"},
		{"timeout", "rewritten"},
		{"shutdown", "rewritten"},
	} {
		t.Run(tc.ending+"/"+tc.primary, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				account := NewMockAccount()
				client := newStreamTestClient(t, account, &fallbackModelRewritingPlugin{provider: schemas.Anthropic, model: "rewritten-primary"})
				finished := make(chan *schemas.BifrostContext, 1)
				rejected := make(chan string, 1)
				names := []schemas.ModelProvider{schemas.OpenAI}
				if tc.primary == "rewritten" {
					names = append(names, schemas.Anthropic)
				}
				var providers []schemas.Provider
				for _, name := range names {
					account.AddProvider(name, 1, 1)
					account.keys[name][0].Models = schemas.WhiteList{"*"}
					config := account.configs[name]
					config.NetworkConfig.MaxRetries = 0
					base, err := client.createBaseProvider(name, config)
					require.NoError(t, err)
					upstream := &bufferedSDKStreamProvider{Provider: base, finished: finished, editAlias: tc.primary == "rewritten"}
					if name == schemas.Anthropic {
						upstream.rejected = rejected
					}
					providers = append(providers, upstream)
					queue := &ProviderQueue{queue: make(chan *ChannelMessage, 1), done: make(chan struct{})}
					wg := &sync.WaitGroup{}
					client.requestQueues.Store(name, queue)
					client.waitGroups.Store(name, wg)
					wg.Add(1)
					go client.requestWorker(upstream, config, queue, wg)
				}
				client.providers.Store(&providers)
				account.keys[schemas.OpenAI][0].Aliases = schemas.KeyAliases{"fallback-model": {
					ModelID: "wire-model", ModelName: new("catalog-model"), ModelFamily: new(schemas.ModelFamilyOpenAI),
				}}

				request := &schemas.BifrostChatRequest{
					Provider: schemas.OpenAI, Model: "test-model",
					Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("test")}}},
				}
				fallback := tc.primary != "serving"
				if fallback {
					request.Provider, request.Model = schemas.Anthropic, "primary-model"
					request.Fallbacks = []schemas.Fallback{{Provider: schemas.OpenAI, Model: "fallback-model"}}
				}
				stream, streamErr := client.ChatCompletionStreamRequest(nil, request)
				require.Nil(t, streamErr)
				require.NotNil(t, stream, "stream startup must return a channel")
				if tc.primary == "rewritten" {
					select {
					case model := <-rejected:
						require.Equal(t, "rewritten-primary", model)
					default:
						t.Fatal("the primary provider must reject the rewritten model")
					}
				}
				// Let the provider close before reading even the first chunk.
				var ctx *schemas.BifrostContext
				select {
				case ctx = <-finished:
				case <-time.After(time.Second):
					t.Fatal("provider did not finish before the first read")
				}
				first, ok := <-stream
				require.True(t, ok, "the serving provider must deliver a chunk before EOF")
				require.NotNil(t, first)
				require.NotNil(t, first.BifrostChatResponse)
				require.Equal(t, "0", first.BifrostChatResponse.ID)
				if fallback {
					primaryModel := first.BifrostChatResponse.ExtraFields.RoutingInfo.PrimaryModel
					require.NotNil(t, primaryModel)
					require.Equal(t, "primary-model", *primaryModel)
				}
				synctest.Wait()
				require.Equal(t, cap(stream), len(stream), "the returned buffer must be full after one read")
				require.NoError(t, ctx.Err(), "a full buffer alone must not end the stream")

				if tc.ending != "resume" {
					wantRoute := first.BifrostChatResponse.ExtraFields.RoutingInfo.Clone()
					if fallback {
						alias := first.BifrostChatResponse.ExtraFields.RoutingInfo.ResolvedKeyAlias
						require.NotNil(t, alias)
						require.NotNil(t, alias.ModelName)
						require.NotNil(t, alias.ModelFamily)
						if tc.primary == "rewritten" {
							require.Equal(t, "provider-edit", alias.ModelID)
							wantRoute.ResolvedKeyAlias.ModelID = "wire-model"
						}
						alias.ModelID = "caller-edit"
						*alias.ModelName = "edited-name"
						*alias.ModelFamily = schemas.ModelFamilyGemini
						*first.BifrostChatResponse.ExtraFields.RoutingInfo.PrimaryModel = "caller-primary"
						ctxRoute, ok := ctx.Value(schemas.BifrostContextKeyRoutingInfo).(schemas.RoutingInfo)
						require.True(t, ok)
						require.NotNil(t, ctxRoute.ResolvedKeyAlias)
						ctxRoute.ResolvedKeyAlias.ModelID = "context-edit"
					}
					ctx.SetRoutingInfoSnapshot(schemas.RoutingInfo{Provider: schemas.Gemini, Model: "later-model"})
					if tc.ending == "shutdown" {
						client.ctx.Cancel()
					} else {
						time.Sleep(2*time.Minute - time.Second)
						require.NoError(t, ctx.Err(), "the caller gets the full grace period")
					}
					select {
					case <-ctx.Done():
					case <-time.After(2 * time.Second):
						t.Fatal("completed provider stream retained its context while the returned buffer was full")
					}
					synctest.Wait()
					var terminal *schemas.BifrostStreamChunk
					var failures int
					// Snapshot the buffer before a read can give a blocked sender another slot.
					for range len(stream) {
						select {
						case chunk := <-stream:
							require.NotNil(t, chunk)
							if isSDKStreamError(chunk) {
								failures++
							}
							terminal = chunk
						default:
							t.Fatal("a buffered chunk was unavailable when the reader resumed")
						}
					}
					select {
					case extra, ok := <-stream:
						require.False(t, ok, "SDK delivered an extra chunk after the reader resumed: %v", extra)
					default:
						t.Fatal("SDK stream was still open when the reader resumed")
					}
					require.Equal(t, 1, failures, "the stream must deliver exactly one terminal error")
					require.NotNil(t, terminal)
					require.NotNil(t, terminal.BifrostError)
					require.NotNil(t, terminal.BifrostError.Error)
					require.NotNil(t, terminal.BifrostError.Error.Type)
					if tc.ending == "timeout" {
						require.NoError(t, client.ctx.Err(), "cleanup must not cancel the instance")
						require.Equal(t, new(504), terminal.BifrostError.StatusCode)
						require.Equal(t, schemas.RequestTimedOut, *terminal.BifrostError.Error.Type)
						require.Contains(t, terminal.BifrostError.GetErrorString(), "stream consumer stopped reading")
					} else {
						require.Equal(t, new(499), terminal.BifrostError.StatusCode)
						require.Equal(t, schemas.RequestCancelled, *terminal.BifrostError.Error.Type)
					}
					fields := terminal.BifrostError.ExtraFields
					require.Equal(t, schemas.ChatCompletionStreamRequest, fields.RequestType)
					require.Equal(t, schemas.OpenAI, fields.Provider)
					require.Equal(t, schemas.OpenAI, fields.RoutingInfo.Provider)
					require.Equal(t, fallback, fields.RoutingInfo.IsFallback)
					require.Equal(t, wantRoute, fields.RoutingInfo)
					if fallback {
						require.Equal(t, new(schemas.Anthropic), fields.RoutingInfo.PrimaryProvider)
						require.Equal(t, "fallback-model", fields.RoutingInfo.Model)
						require.NotNil(t, fields.RoutingInfo.ResolvedKeyAlias)
						require.Equal(t, "wire-model", fields.RoutingInfo.ResolvedKeyAlias.ModelID)
						require.Equal(t, "primary-model", fields.OriginalModelRequested)
						require.Equal(t, "wire-model", fields.ResolvedModelUsed)
					} else {
						require.Equal(t, "test-model", fields.RoutingInfo.Model)
						require.Equal(t, "test-model", fields.ResolvedModelUsed)
					}
					return
				}

				time.Sleep(time.Minute)
				var remaining []string
				for chunk := range stream {
					require.NotNil(t, chunk)
					require.Nil(t, chunk.BifrostError)
					require.NotNil(t, chunk.BifrostChatResponse)
					remaining = append(remaining, chunk.BifrostChatResponse.ID)
				}
				require.Equal(t, []string{"1", "2", "3", "4"}, remaining)
				select {
				case <-ctx.Done():
				case <-time.After(time.Second):
					t.Fatal("context was retained after the resumed reader drained the stream")
				}
			})
		})
	}
}

// An invalid request stops before dispatch, isolating the entrypoint's context cost.
func BenchmarkNilContextEntrypoints(b *testing.B) {
	client := &Bifrost{ctx: schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)}
	defer client.ctx.Cancel()
	callerCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	defer callerCtx.Cancel()
	for _, api := range []string{"chat", "responses"} {
		for _, nilContext := range []bool{false, true} {
			b.Run(fmt.Sprintf("%s/nil_%t", api, nilContext), func(b *testing.B) {
				ctx := callerCtx
				if nilContext {
					ctx = nil
				}
				b.ReportAllocs()
				for b.Loop() {
					if api == "chat" {
						_, _ = client.ChatCompletionRequest(ctx, nil)
					} else {
						_, _ = client.ResponsesRequest(ctx, nil)
					}
				}
			})
		}
	}
}

// BenchmarkPluginStreamRouting measures 16 rewritten chunks on primary and fallback routes.
func BenchmarkPluginStreamRouting(b *testing.B) {
	account := NewMockAccount()
	account.AddProvider(schemas.OpenAI, 1, 1)
	plugin := &pendingPluginResult{}
	client, err := Init(b.Context(), schemas.BifrostConfig{
		Account: account, Logger: NewNoOpLogger(),
		LLMPlugins: []schemas.LLMPlugin{&fallbackModelRewritingPlugin{provider: schemas.OpenAI, model: "served"}, plugin},
	})
	require.NoError(b, err)
	b.Cleanup(client.Shutdown)
	input := []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("test")}}}
	for _, provider := range []schemas.ModelProvider{schemas.OpenAI, schemas.Anthropic} {
		b.Run(string(provider), func(b *testing.B) {
			req := &schemas.BifrostChatRequest{Provider: provider, Model: "requested", Input: input}
			if provider == schemas.Anthropic {
				req.Fallbacks = []schemas.Fallback{{Provider: schemas.OpenAI, Model: "fallback"}}
			}
			b.ReportAllocs()
			for b.Loop() {
				plugin.raw = make(chan *schemas.BifrostStreamChunk, 16)
				for range cap(plugin.raw) {
					plugin.raw <- &schemas.BifrostStreamChunk{BifrostChatResponse: &schemas.BifrostChatResponse{ID: "chunk"}}
				}
				close(plugin.raw)
				stream, streamErr := client.ChatCompletionStreamRequest(nil, req)
				if streamErr != nil || stream == nil {
					b.Fatalf("stream startup returned channel %v and error %v", stream, streamErr)
				}
				count := 0
				for chunk := range stream {
					if chunk == nil || chunk.BifrostChatResponse == nil {
						b.Fatal("missing plugin data chunk")
					}
					if model := chunk.BifrostChatResponse.ExtraFields.RoutingInfo.Model; model != "served" {
						b.Fatalf("chunk %d routed to model %q, want served", count+1, model)
					}
					if provider == schemas.Anthropic {
						primary := chunk.BifrostChatResponse.ExtraFields.RoutingInfo.PrimaryModel
						if primary == nil || *primary != "requested" {
							b.Fatal("missing primary model on fallback")
						}
					}
					count++
				}
				if count != cap(plugin.raw) {
					b.Fatalf("received %d plugin chunks, want %d", count, cap(plugin.raw))
				}
			}
		})
	}
}

// BenchmarkPluginStreamErrorAttribution measures a plugin error with and without pointer-backed routing details.
func BenchmarkPluginStreamErrorAttribution(b *testing.B) {
	account := NewMockAccount()
	account.AddProvider(schemas.OpenAI, 1, 1)
	failure := createBifrostError("upstream unavailable", new(503), nil, false)
	client, err := Init(b.Context(), schemas.BifrostConfig{
		Account: account, Logger: NewNoOpLogger(), LLMPlugins: []schemas.LLMPlugin{&pendingPluginResult{immediateErr: failure}},
	})
	require.NoError(b, err)
	b.Cleanup(client.Shutdown)
	req := &schemas.BifrostChatRequest{Provider: schemas.OpenAI, Model: "requested", Input: []schemas.ChatMessage{
		{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("test")}},
	}}
	for _, name := range []string{"serving", "fallback_alias"} {
		b.Run(name, func(b *testing.B) {
			route := schemas.RoutingInfo{Provider: schemas.Gemini, Model: "served"}
			if name == "fallback_alias" {
				route.IsFallback, route.PrimaryProvider, route.PrimaryModel = true, new(schemas.OpenAI), new("primary")
				route.ResolvedKeyAlias = &schemas.ResolvedKeyAlias{ModelID: "wire-model", ModelName: new("catalog-model")}
			}
			failure.PopulateRoutingInfo(route)
			wantResolved := route.ToExtraFields(schemas.ChatCompletionStreamRequest).ResolvedModelUsed
			b.ReportAllocs()
			for b.Loop() {
				failure.ExtraFields.RequestType = ""
				stream, got := client.ChatCompletionStreamRequest(nil, req)
				if got != failure || stream != nil || got.ExtraFields.RequestType != schemas.ChatCompletionStreamRequest || got.ExtraFields.RoutingInfo.Provider != route.Provider ||
					got.ExtraFields.RoutingInfo.Model != route.Model || got.ExtraFields.ResolvedModelUsed != wantResolved {
					b.Fatal("plugin error lost its request type or upstream route")
				}
			}
		})
	}
}

// BenchmarkPluginStreamShortCircuitResponse measures the single response handed back after post-hooks.
func BenchmarkPluginStreamShortCircuitResponse(b *testing.B) {
	account := NewMockAccount()
	account.AddProvider(schemas.OpenAI, 1, 1)
	client, err := Init(b.Context(), schemas.BifrostConfig{
		Account: account, Logger: NewNoOpLogger(), LLMPlugins: []schemas.LLMPlugin{&fallbackAnsweringPlugin{answers: schemas.OpenAI}},
	})
	require.NoError(b, err)
	b.Cleanup(client.Shutdown)
	req := &schemas.BifrostChatRequest{
		Provider: schemas.OpenAI, Model: "test-model",
		Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("test")}}},
	}
	b.ReportAllocs()
	for b.Loop() {
		stream, streamErr := client.ChatCompletionStreamRequest(nil, req)
		if streamErr != nil || stream == nil {
			b.Fatalf("stream startup returned channel %v and error %v", stream, streamErr)
		}
		if chunk, ok := <-stream; !ok || chunk == nil || chunk.BifrostChatResponse == nil {
			b.Fatal("missing short-circuit response")
		}
		if _, ok := <-stream; ok {
			b.Fatal("expected EOF after the short-circuit response")
		}
	}
}

// BenchmarkStreamPostHookRecovery measures a public SDK stream recovered from a key-selection error.
func BenchmarkStreamPostHookRecovery(b *testing.B) {
	account := NewMockAccount()
	account.AddProvider(schemas.OpenAI, 1, 1)
	account.SetKeysForProvider(schemas.OpenAI, nil)
	client, err := Init(b.Context(), schemas.BifrostConfig{Account: account, Logger: NewNoOpLogger(), LLMPlugins: []schemas.LLMPlugin{errorRecoveringPlugin{}}})
	require.NoError(b, err)
	b.Cleanup(client.Shutdown)
	req := &schemas.BifrostChatRequest{Provider: schemas.OpenAI, Model: "test",
		Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("hi")}}}}
	b.ReportAllocs()
	for b.Loop() {
		stream, bifrostErr := client.ChatCompletionStreamRequest(nil, req)
		if bifrostErr != nil || stream == nil {
			b.Fatalf("missing recovered stream: %v", bifrostErr)
		}
		if chunk, ok := <-stream; !ok || chunk == nil || chunk.BifrostChatResponse == nil {
			b.Fatal("missing recovered response")
		}
		if _, ok := <-stream; ok {
			b.Fatal("expected EOF after recovery")
		}
	}
}

// BenchmarkNilContextProviderStreamForwarding measures 64 chunks through both SDK-owned forwarding stages.
func BenchmarkNilContextProviderStreamForwarding(b *testing.B) {
	const chunksPerStream = 64
	parent := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	defer parent.Cancel()
	chunk := &schemas.BifrostStreamChunk{BifrostChatResponse: &schemas.BifrostChatResponse{ID: "chunk"}}
	metadata := &schemas.BifrostStreamChunk{BifrostChatResponse: &schemas.BifrostChatResponse{ID: "metadata"}}
	isPreamble := func(chunk *schemas.BifrostStreamChunk) bool { return chunk == metadata }
	for _, preamble := range []bool{false, true} {
		b.Run(fmt.Sprintf("preamble=%t", preamble), func(b *testing.B) {
			b.ReportAllocs()
			var totalChunks int64
			for b.Loop() {
				ctx := schemas.NewBifrostContext(parent, schemas.NoDeadline)
				forwarding := &sdkStreamForwarding{BifrostContext: ctx}
				source := make(chan *schemas.BifrostStreamChunk, chunksPerStream)
				if preamble {
					source <- metadata
				}
				for len(source) < cap(source) {
					source <- chunk
				}
				close(source)
				var wrapped chan *schemas.BifrostStreamChunk
				var startupErr *schemas.BifrostError
				if preamble {
					wrapped, _, startupErr = providerUtils.CheckStreamPreambleForError(forwarding, "bench", source, isPreamble)
				} else {
					wrapped, _, startupErr = providerUtils.CheckFirstStreamChunkForError(forwarding, source)
				}
				if startupErr != nil || wrapped == nil {
					ctx.Cancel()
					b.Fatalf("stream startup returned channel %v and error %v", wrapped, startupErr)
				}
				delivered := 0
				for got := range streamWithContextCleanup(ctx, wrapped, forwarding) {
					if got == nil || got.BifrostChatResponse == nil {
						b.Fatal("missing forwarded chat chunk")
					}
					if preamble && delivered == 0 && got.BifrostChatResponse.ID != "metadata" {
						b.Fatal("missing initial preamble metadata")
					}
					delivered++
				}
				if delivered != chunksPerStream {
					b.Fatalf("forwarded chunk count = %d, want %d", delivered, chunksPerStream)
				}
				totalChunks += int64(delivered)
			}
			b.ReportMetric(float64(totalChunks)/float64(b.N), "chunks/op")
		})
	}
}

// BenchmarkNilContextStreamDelivery measures delivery of a completed one-chunk stream.
func BenchmarkNilContextStreamDelivery(b *testing.B) {
	parent := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	defer parent.Cancel()
	chunk := &schemas.BifrostStreamChunk{}
	for _, owned := range []bool{false, true} {
		b.Run(fmt.Sprintf("owned_%t", owned), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				stream := make(chan *schemas.BifrostStreamChunk, 1)
				stream <- chunk
				close(stream)
				if owned {
					ctx := schemas.NewBifrostContext(parent, schemas.NoDeadline)
					stream = streamWithContextCleanup(ctx, stream, &sdkStreamForwarding{BifrostContext: ctx})
				}
				if got, ok := <-stream; !ok || got != chunk {
					b.Fatal("missing single stream chunk")
				}
				if _, ok := <-stream; ok {
					b.Fatal("expected EOF after the single stream chunk")
				}
			}
		})
	}
}

type concurrentRootRecorder struct {
	streamHookRecorder
	entered chan *schemas.BifrostContext
	release chan struct{}
}

// PreLLMHook holds concurrent requests at the same point before returning a local error.
func (p *concurrentRootRecorder) PreLLMHook(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) (*schemas.BifrostRequest, *schemas.LLMPluginShortCircuit, error) {
	p.entered <- ctx.Root()
	<-p.release
	return req, &schemas.LLMPluginShortCircuit{Error: createBifrostError("local fixture", new(400), nil, false)}, nil
}

// TestConcurrentNilSDKContexts verifies ownership through unary and streaming public entrypoints.
func TestConcurrentNilSDKContexts(t *testing.T) {
	for _, operation := range []string{"chat", "responses", "chat_stream", "responses_stream", "embedding"} {
		t.Run(operation, func(t *testing.T) {
			account := NewMockAccount()
			account.AddProvider(schemas.OpenAI, 1, 1)
			plugin := &concurrentRootRecorder{entered: make(chan *schemas.BifrostContext, 2), release: make(chan struct{})}
			release := sync.OnceFunc(func() { close(plugin.release) })
			client := newStreamTestClient(t, account, plugin)
			defer release()
			results := make(chan *schemas.BifrostError, 2)
			for range 2 {
				go func() {
					chat := &schemas.BifrostChatRequest{Provider: schemas.OpenAI, Model: "model", Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("hello")}}}}
					responses := &schemas.BifrostResponsesRequest{Provider: schemas.OpenAI, Model: "model", Input: []schemas.ResponsesMessage{{Role: new(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: new("hello")}}}}
					var err *schemas.BifrostError
					switch operation {
					case "chat":
						_, err = client.ChatCompletionRequest(nil, chat)
					case "responses":
						_, err = client.ResponsesRequest(nil, responses)
					case "chat_stream":
						_, err = client.ChatCompletionStreamRequest(nil, chat)
					case "responses_stream":
						_, err = client.ResponsesStreamRequest(nil, responses)
					case "embedding":
						_, err = client.EmbeddingRequest(nil, &schemas.BifrostEmbeddingRequest{Provider: schemas.OpenAI, Model: "model", Input: []schemas.EmbeddingInputItem{{Content: schemas.EmbeddingContent{{Type: schemas.EmbeddingContentPartTypeText, Text: new("hello")}}}}})
					}
					results <- err
				}()
			}
			var roots [2]*schemas.BifrostContext
			for i := range roots {
				select {
				case roots[i] = <-plugin.entered:
				case err := <-results:
					t.Fatalf("request returned before the pre-hook: %v", err)
				case <-time.After(5 * time.Second):
					t.Fatal("concurrent request did not reach the pre-hook")
				}
				require.NotSame(t, client.ctx.Root(), roots[i])
			}
			require.NotSame(t, roots[0], roots[1])
			release()
			for range roots {
				select {
				case err := <-results:
					require.NotNil(t, err)
					require.Contains(t, err.GetErrorString(), "local fixture")
				case <-time.After(5 * time.Second):
					t.Fatal("request did not return")
				}
			}
			for _, root := range roots {
				require.ErrorIs(t, root.Err(), context.Canceled)
			}
			require.NoError(t, client.ctx.Err())
		})
	}
}

// TestPluginFallbackFailurePartialPrimary preserves explicit primary fields and completes the missing half.
func TestPluginFallbackFailurePartialPrimary(t *testing.T) {
	for _, native := range []bool{false, true} {
		for _, hasProvider := range []bool{false, true} {
			t.Run(fmt.Sprintf("native=%t/has_provider=%t", native, hasProvider), func(t *testing.T) {
				account := NewMockAccount()
				account.AddProvider(schemas.OpenAI, 1, 1)
				account.AddProvider(schemas.Anthropic, 1, 1)
				wantProvider, wantModel := schemas.OpenAI, "primary"
				partial := schemas.RoutingInfo{}
				if hasProvider {
					wantProvider = schemas.Vertex
					partial.PrimaryProvider = new(wantProvider)
				} else {
					wantModel = "upstream primary"
					partial.PrimaryModel = new(wantModel)
				}
				plugin := &pendingPluginResult{raw: make(chan *schemas.BifrostStreamChunk, 1)}
				chunk := &schemas.BifrostStreamChunk{}
				if native {
					chunk = geminiBlockedStreamChunk(t)
					chunk.BifrostResponsesStreamResponse.ExtraFields.RoutingInfo = partial
				} else {
					chunk.BifrostError = createBifrostError("upstream unavailable", new(503), nil, false)
					chunk.BifrostError.ExtraFields.RoutingInfo = partial
				}
				plugin.raw <- chunk
				close(plugin.raw)
				client := newStreamTestClient(t, account, &primaryRefusingPlugin{refuses: schemas.OpenAI}, plugin)
				stream, err := client.ResponsesStreamRequest(nil, &schemas.BifrostResponsesRequest{
					Provider: schemas.OpenAI, Model: "primary", Fallbacks: []schemas.Fallback{{Provider: schemas.Anthropic, Model: "backup"}},
					Input: []schemas.ResponsesMessage{{Role: new(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: new("hello")}}},
				})
				require.Nil(t, err)
				require.NotNil(t, stream)
				got, ok := <-stream
				require.True(t, ok)
				require.NotNil(t, got)
				var route schemas.RoutingInfo
				var original string
				if native {
					require.Same(t, chunk.BifrostResponsesStreamResponse, got.BifrostResponsesStreamResponse)
					fields := got.BifrostResponsesStreamResponse.ExtraFields
					route, original = fields.RoutingInfo, fields.OriginalModelRequested
				} else {
					require.Same(t, chunk.BifrostError, got.BifrostError)
					fields := got.BifrostError.ExtraFields
					route, original = fields.RoutingInfo, fields.OriginalModelRequested
				}
				require.True(t, route.IsFallback)
				require.Equal(t, schemas.Anthropic, route.Provider)
				require.Equal(t, "backup", route.Model)
				require.Equal(t, &wantProvider, route.PrimaryProvider)
				require.Equal(t, &wantModel, route.PrimaryModel)
				require.Equal(t, wantModel, original)
				_, ok = <-stream
				require.False(t, ok)
			})
		}
	}
}
