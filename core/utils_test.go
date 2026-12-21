package bifrost

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/network"
	"github.com/maximhq/bifrost/core/providers/anthropic"
	"github.com/maximhq/bifrost/core/providers/azure"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestValidateExternalURL(t *testing.T) {
	tests := []struct {
		name                string
		url                 string
		allowPrivateNetwork bool
		wantErr             bool
		errMsg              string
	}{
		// Valid URLs
		{
			name:    "valid https URL",
			url:     "https://api.openai.com",
			wantErr: false,
		},
		{
			name:    "valid http URL",
			url:     "http://api.openai.com",
			wantErr: false,
		},
		{
			name:    "valid https URL with path",
			url:     "https://api.openai.com/v1",
			wantErr: false,
		},
		{
			name:    "valid https URL with port",
			url:     "https://api.openai.com:443",
			wantErr: false,
		},

		// Empty / malformed
		{
			name:    "empty URL",
			url:     "",
			wantErr: true,
			errMsg:  "URL cannot be empty",
		},
		{
			name:    "no scheme",
			url:     "api.openai.com",
			wantErr: true,
			errMsg:  "only https and http schemes are allowed",
		},
		{
			name:    "ftp scheme",
			url:     "ftp://api.openai.com",
			wantErr: true,
			errMsg:  "only https and http schemes are allowed",
		},
		{
			name:    "file scheme",
			url:     "file:///etc/passwd",
			wantErr: true,
			errMsg:  "only https and http schemes are allowed",
		},
		{
			name:    "missing hostname",
			url:     "http://",
			wantErr: true,
			errMsg:  "URL must have a hostname",
		},

		// Localhost / loopback — allowed for local deployments (Ollama, vLLM, SGL)
		{
			name:    "localhost",
			url:     "http://localhost",
			wantErr: false,
		},
		{
			name:    "localhost with port",
			url:     "http://localhost:8080",
			wantErr: false,
		},
		{
			name:    "loopback 127.0.0.1",
			url:     "http://127.0.0.1",
			wantErr: false,
		},
		{
			name:    "loopback ::1",
			url:     "http://[::1]",
			wantErr: false,
		},
		{
			name:    "all-zeros 0.0.0.0",
			url:     "http://0.0.0.0",
			wantErr: true,
			errMsg:  "unspecified IP addresses are not allowed",
		},

		// Private IP ranges (RFC 1918)
		{
			name:    "private 10.x.x.x",
			url:     "http://10.0.0.1",
			wantErr: true,
			errMsg:  "private IP addresses are not allowed: set network_config.allow_private_network to true",
		},
		{
			name:    "private 172.16.x.x",
			url:     "http://172.16.0.1",
			wantErr: true,
			errMsg:  "private IP addresses are not allowed",
		},
		{
			name:    "private 192.168.x.x",
			url:     "http://192.168.1.1",
			wantErr: true,
			errMsg:  "private IP addresses are not allowed",
		},

		// Link-local / cloud metadata — always blocked even with AllowPrivateNetwork
		{
			name:    "AWS metadata service",
			url:     "http://169.254.169.254",
			wantErr: true,
			errMsg:  "link-local IP addresses are not allowed",
		},
		{
			name:    "AWS metadata with path",
			url:     "http://169.254.169.254/latest/meta-data/",
			wantErr: true,
			errMsg:  "link-local IP addresses are not allowed",
		},
		{
			name:    "link-local 169.254.x.x",
			url:     "http://169.254.1.1",
			wantErr: true,
			errMsg:  "link-local IP addresses are not allowed",
		},

		// Query-parameter injection (the PoC vector from the advisory)
		{
			name:    "query param injection targeting metadata service",
			url:     "http://169.254.169.254/latest/meta-data/iam/security-credentials/role?x=",
			wantErr: true,
			errMsg:  "link-local IP addresses are not allowed",
		},
		{
			name:    "query param injection targeting internal host",
			url:     "http://10.0.0.1/arbitrary/path?x=",
			wantErr: true,
			errMsg:  "private IP addresses are not allowed",
		},

		// AllowPrivateNetwork=true: RFC 1918 allowed, link-local still blocked
		{
			name:                "allow_private_network permits 10.x.x.x",
			url:                 "http://10.0.0.5:8000",
			allowPrivateNetwork: true,
			wantErr:             false,
		},
		{
			name:                "allow_private_network permits 192.168.x.x",
			url:                 "http://192.168.1.50:11434",
			allowPrivateNetwork: true,
			wantErr:             false,
		},
		{
			name:                "allow_private_network still blocks 169.254.169.254",
			url:                 "http://169.254.169.254",
			allowPrivateNetwork: true,
			wantErr:             true,
			errMsg:              "link-local IP addresses are not allowed",
		},
		{
			name:                "allow_private_network still blocks 0.0.0.0",
			url:                 "http://0.0.0.0",
			allowPrivateNetwork: true,
			wantErr:             true,
			errMsg:              "unspecified IP addresses are not allowed",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateExternalURL(tt.url, tt.allowPrivateNetwork)
			if tt.wantErr {
				if err == nil {
					t.Errorf("expected error containing %q, got nil", tt.errMsg)
					return
				}
				if tt.errMsg != "" && !strings.Contains(err.Error(), tt.errMsg) {
					t.Errorf("expected error containing %q, got %q", tt.errMsg, err.Error())
				}
			} else {
				if err != nil {
					t.Errorf("expected no error, got %q", err.Error())
				}
			}
		})
	}
}

// TestPrepareContextForInternalEmbeddingRequestDisablesRawCapture ensures plugin-owned embeddings never inherit provider raw capture.
func TestPrepareContextForInternalEmbeddingRequestDisablesRawCapture(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	PrepareContextForInternalEmbeddingRequest(ctx)

	applyRawCaptureSignals(ctx, &schemas.ProviderConfig{
		SendBackRawRequest:      true,
		SendBackRawResponse:     true,
		StoreRawRequestResponse: true,
	})

	for key, name := range map[schemas.BifrostContextKey]string{
		schemas.BifrostContextKeyCaptureRawRequest:    "capture raw request",
		schemas.BifrostContextKeyCaptureRawResponse:   "capture raw response",
		schemas.BifrostContextKeyShouldStoreRawInLogs: "store raw request/response",
	} {
		if enabled, _ := ctx.Value(key).(bool); enabled {
			t.Errorf("%s = true, want false", name)
		}
	}
}

// TestValidateExternalURLBoundsDNSLookup guards against regressing to the package-level
// net.LookupIP (which has no context/deadline of its own, and previously let a stalled
// resolver block the caller indefinitely -- see externalURLDNSLookupTimeout's doc). A
// hostname under the .invalid TLD (reserved by RFC 2606 to never resolve) still exercises
// the real resolution path; the assertion is on wall-clock bound, not on the specific
// error, since what matters is that resolution can never run unbounded.
func TestValidateExternalURLBoundsDNSLookup(t *testing.T) {
	start := time.Now()
	err := ValidateExternalURL("https://this-host-does-not-exist-12345.invalid", false)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("expected an error resolving a .invalid hostname, got nil")
	}
	// Generous margin above externalURLDNSLookupTimeout (5s): proves resolution is bounded
	// by that timeout rather than by an unrelated, much longer OS/runtime resolver ceiling.
	if elapsed > 8*time.Second {
		t.Errorf("ValidateExternalURL took %v to fail on an unresolvable host, want well under externalURLDNSLookupTimeout + margin", elapsed)
	}
}

// TestValidateExternalURLBoundsInFlightDNSLookup complements
// TestValidateExternalURLBoundsDNSLookup: a .invalid hostname NXDOMAINs almost immediately,
// so it never proves the timeout can cut off a lookup that's actually in flight -- the exact
// scenario externalURLDNSLookupTimeout exists to guard against (a hung/blackholed resolver).
// This substitutes a resolver that blocks until its context is canceled, so the only way
// ValidateExternalURL returns is via externalURLDNSLookupTimeout firing. Runs inside a
// synctest bubble -- context.WithTimeout is explicitly supported there (see the
// testing/synctest package docs' Context.WithTimeout example) -- so the 5s timeout resolves
// against a deterministic fake clock instead of a real 5-second wait.
func TestValidateExternalURLBoundsInFlightDNSLookup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		original := lookupIPAddr
		defer func() { lookupIPAddr = original }()

		lookupIPAddr = func(ctx context.Context, host string) ([]net.IPAddr, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}

		err := ValidateExternalURL("https://api.openai.com", false)
		if err == nil {
			t.Fatal("expected an error when the resolver blocks past the timeout, got nil")
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("expected error to wrap context.DeadlineExceeded (proving externalURLDNSLookupTimeout fired), got %v", err)
		}
	})
}

// TestResolverLookupIPAddrRespectsContextDeadline pins down the stdlib behavior
// ValidateExternalURL's fix relies on: unlike the package-level net.LookupIP (which
// always uses context.Background() internally and ignores any external deadline),
// net.Resolver.LookupIPAddr honors a context deadline and returns promptly once it
// elapses, even against a real hostname that would otherwise resolve.
func TestResolverLookupIPAddrRespectsContextDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancel()
	// Let the deadline definitely elapse before the lookup starts.
	time.Sleep(time.Millisecond)

	start := time.Now()
	_, err := (&net.Resolver{}).LookupIPAddr(ctx, "api.openai.com")
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("expected LookupIPAddr to fail against an already-expired context, got nil error")
	}
	if elapsed > time.Second {
		t.Errorf("LookupIPAddr took %v to return after an already-expired deadline, want near-instant", elapsed)
	}
}

func TestIsLocalhost(t *testing.T) {
	tests := []struct {
		hostname string
		want     bool
	}{
		{"localhost", true},
		{"127.0.0.1", true},
		{"::1", true},
		{"0.0.0.0", true},
		{"::", true},
		{"api.openai.com", false},
		{"10.0.0.1", false}, // private but not localhost — handled by IsPrivateIP
		{"169.254.169.254", false},
	}

	for _, tt := range tests {
		t.Run(tt.hostname, func(t *testing.T) {
			if got := network.IsLocalhost(tt.hostname); got != tt.want {
				t.Errorf("IsLocalhost(%q) = %v, want %v", tt.hostname, got, tt.want)
			}
		})
	}
}

func TestIsPrivateIP(t *testing.T) {
	tests := []struct {
		ip   string
		want bool
	}{
		// Private IPv4 (RFC 1918)
		{"10.0.0.1", true},
		{"10.255.255.255", true},
		{"172.16.0.1", true},
		{"172.31.255.255", true},
		{"192.168.0.1", true},
		{"192.168.255.255", true},
		// Link-local
		{"169.254.0.1", true},
		{"169.254.169.254", true},
		// Loopback
		{"127.0.0.1", true},
		{"127.255.255.255", true},
		// Public IPv4
		{"8.8.8.8", false},
		{"1.1.1.1", false},
		{"104.21.0.1", false},
		// Private IPv6
		{"::1", true},     // loopback
		{"fe80::1", true}, // link-local
		{"fc00::1", true}, // unique local
		{"fd00::1", true}, // unique local
		// Public IPv6
		{"2606:4700::1", false},
		// Unspecified addresses (fail-closed)
		{"0.0.0.0", true},         // IPv4 unspecified
		{"0:0:0:0:0:0:0:0", true}, // IPv6 unspecified long form
		{"::", true},              // IPv6 unspecified short form
	}

	for _, tt := range tests {
		t.Run(tt.ip, func(t *testing.T) {
			ip := net.ParseIP(tt.ip)
			if ip == nil {
				t.Fatalf("failed to parse IP %q", tt.ip)
			}
			if got := network.IsPrivateIP(ip); got != tt.want {
				t.Errorf("IsPrivateIP(%q) = %v, want %v", tt.ip, got, tt.want)
			}
		})
	}
}

// Failing over starts a fresh attempt, so the state the previous attempt resolved for itself must not
// survive into it. What the request may reach is not among it: that is a fact about the caller, not
// the attempt, and the presented credential and the caller's identity survive with it so the limits
// of the next attempt can be resolved against the same access.
func TestClearCtxForFallback(t *testing.T) {
	cleared := []schemas.BifrostContextKey{
		schemas.BifrostContextKeyAPIKeyID,
		schemas.BifrostContextKeyAPIKeyName,
		schemas.BifrostContextKeyGovernanceIncludeOnlyKeys,
		schemas.BifrostContextKeyChangeRequestType,
		schemas.BifrostContextKeyAttemptTrail,
		schemas.BifrostContextKeyStreamEndIndicator,
		schemas.BifrostContextKeyConnectionClosed,
		schemas.BifrostContextKeyStreamBodyExhausted,
		schemas.BifrostContextKeyStreamParkedAfterFinish,
		schemas.BifrostContextKeySupportsAssistantPrefill,
		// Set by a provider configured with disable_store for its own attempt only.
		schemas.BifrostContextKeyDisableStore,
		// Set by the Bedrock InvokeModel stream path; a fallback to a plain-SSE
		// provider must not inherit the AWS event-stream reader (#6825).
		schemas.BifrostContextKeySSEReaderFactory,
		// The load balancer's record of the attempt that just failed.
		schemas.BifrostContextKeyLoadBalancerAttempt,
		// A fallback model decides its own structured-output path.
		schemas.BifrostContextKeyStructuredOutputGrammarRetry,
		// Tools the previous attempt's provider dropped; the next attempt reports its own.
		schemas.BifrostContextKeyDroppedUnsupportedTools,
		// Whether the previous attempt sent safeguards upstream; the next attempt's log row records its own.
		schemas.BifrostContextKeySafeguardsSent,
	}
	// The next attempt resolves its own limits, which needs the same credential and caller.
	preserved := []schemas.BifrostContextKey{
		schemas.BifrostContextKeyVirtualKey,
		schemas.BifrostContextKeyUserID,
		// What the caller sent is the same for every attempt of the request.
		schemas.BifrostContextKeyRequestedProvider,
		schemas.BifrostContextKeyRequestedModel,
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	for _, key := range append(append([]schemas.BifrostContextKey{}, cleared...), preserved...) {
		ctx.SetValue(key, "set")
	}

	clearCtxForFallback(ctx)

	for _, key := range cleared {
		if ctx.Value(key) != nil {
			t.Errorf("%v survived into the next attempt", key)
		}
	}
	for _, key := range preserved {
		if ctx.Value(key) == nil {
			t.Errorf("%v was cleared, leaving the next attempt unable to resolve its own limits", key)
		}
	}
}

// TestCanProviderKeyValueBeEmptyGithubCopilot pins that a GitHub Copilot key needs a value:
// every way to authenticate, including Sign in with GitHub, ends with a token in it.
func TestCanProviderKeyValueBeEmptyGithubCopilot(t *testing.T) {
	if CanProviderKeyValueBeEmpty(schemas.GithubCopilot) {
		t.Fatal("GitHub Copilot keys always carry a token; the allowlist must not include the provider")
	}
}

// TestStampRequestedRoute pins what core records as the caller's route before any
// PreRequestHook runs: plugins read it to report the model a routing rule rewrote.
func TestStampRequestedRoute(t *testing.T) {
	requested := func(ctx *schemas.BifrostContext) (schemas.ModelProvider, string) {
		provider, _ := ctx.Value(schemas.BifrostContextKeyRequestedProvider).(schemas.ModelProvider)
		model, _ := ctx.Value(schemas.BifrostContextKeyRequestedModel).(string)
		return provider, model
	}

	t.Run("records the caller's provider and model", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		stampRequestedRoute(ctx, schemas.Route{Provider: schemas.OpenAI, Model: "gpt-4o-mini"})
		provider, model := requested(ctx)
		assert.Equal(t, schemas.OpenAI, provider)
		assert.Equal(t, "gpt-4o-mini", model)
	})

	// Large-payload requests carry the model only in the metadata, and the routing plugin
	// rewrites it there in place, so the value must be copied before the hooks run.
	t.Run("large payload model is copied before routing rewrites it", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		metadata := &schemas.LargePayloadMetadata{Model: "gpt-4o-mini"}
		ctx.SetValue(schemas.BifrostContextKeyLargePayloadMetadata, metadata)
		stampRequestedRoute(ctx, schemas.Route{Provider: schemas.OpenAI})
		metadata.Model = "gpt-4o"
		_, model := requested(ctx)
		assert.Equal(t, "gpt-4o-mini", model)
	})

	// bifrost.ctx is shared by every nil-ctx caller, so an empty provider must overwrite the
	// previous request's rather than leave it in place.
	t.Run("reused context does not keep the previous request's route", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		stampRequestedRoute(ctx, schemas.Route{Provider: schemas.OpenAI, Model: "gpt-4o-mini"})
		stampRequestedRoute(ctx, schemas.Route{Model: "claude-sonnet-4-6"})
		provider, model := requested(ctx)
		assert.Empty(t, provider)
		assert.Equal(t, "claude-sonnet-4-6", model)
	})
}

// TestValidateKeyBedrockProfile pins the profile exclusivity rules on the public Go SDK path:
// a Bedrock key cannot carry both an API key (or explicit AWS credentials) and a profile.
func TestValidateKeyBedrockProfile(t *testing.T) {
	region := schemas.NewSecretVar("us-east-1")
	cases := []struct {
		name    string
		key     schemas.Key
		wantErr string
	}{
		{
			name: "profile only",
			key: schemas.Key{BedrockKeyConfig: &schemas.BedrockKeyConfig{
				Profile: schemas.NewSecretVar("team-a"), Region: region,
			}},
		},
		{
			name: "profile with assume role",
			key: schemas.Key{BedrockKeyConfig: &schemas.BedrockKeyConfig{
				Profile: schemas.NewSecretVar("team-a"), Region: region, RoleARN: schemas.NewSecretVar("arn:aws:iam::123456789012:role/Bedrock"),
			}},
		},
		{
			name: "profile through environment reference",
			key: schemas.Key{BedrockKeyConfig: &schemas.BedrockKeyConfig{
				Profile: schemas.NewSecretVar("env.BIFROST_BEDROCK_PROFILE"), Region: region,
			}},
		},
		{
			name: "blank profile",
			key: schemas.Key{BedrockKeyConfig: &schemas.BedrockKeyConfig{
				Profile: schemas.NewSecretVar(""), Region: region,
			}},
			wantErr: "bedrock_key_config.profile",
		},
		{
			name: "whitespace-only profile",
			key: schemas.Key{BedrockKeyConfig: &schemas.BedrockKeyConfig{
				Profile: schemas.NewSecretVar("   "), Region: region,
			}},
			wantErr: "bedrock_key_config.profile",
		},
		{
			name: "profile with static credentials",
			key: schemas.Key{BedrockKeyConfig: &schemas.BedrockKeyConfig{
				Profile: schemas.NewSecretVar("team-a"), Region: region,
				AccessKey: *schemas.NewSecretVar("AKIAEXAMPLE"), SecretKey: *schemas.NewSecretVar("secret"),
			}},
			wantErr: "bedrock_key_config.profile",
		},
		{
			name: "profile with explicit session token",
			key: schemas.Key{BedrockKeyConfig: &schemas.BedrockKeyConfig{
				Profile: schemas.NewSecretVar("team-a"), Region: region, SessionToken: schemas.NewSecretVar("temporary-token"),
			}},
			wantErr: "bedrock_key_config.profile",
		},
		{
			name: "profile with Bedrock API key",
			key: schemas.Key{
				Value: *schemas.NewSecretVar("bedrock-api-key"),
				BedrockKeyConfig: &schemas.BedrockKeyConfig{
					Profile: schemas.NewSecretVar("team-a"), Region: region,
				},
			},
			wantErr: "bedrock_key_config.profile",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			key := tc.key
			err := validateKey(schemas.Bedrock, &key)
			if tc.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

// BenchmarkValidateKeyBedrockProfile measures the per-request key validation path for a
// profile-backed Bedrock key versus a default-chain Bedrock key.
func BenchmarkValidateKeyBedrockProfile(b *testing.B) {
	region := schemas.NewSecretVar("us-east-1")
	cases := []struct {
		name string
		key  schemas.Key
	}{
		{
			name: "profile",
			key: schemas.Key{BedrockKeyConfig: &schemas.BedrockKeyConfig{
				Profile: schemas.NewSecretVar("team-a"),
				Region:  region,
			}},
		},
		{
			name: "default_chain",
			key:  schemas.Key{BedrockKeyConfig: &schemas.BedrockKeyConfig{Region: region}},
		},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				key := tc.key
				if err := validateKey(schemas.Bedrock, &key); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// TestValidateKeyGithubCopilot pins that a GitHub Copilot key without a token is refused at
// setup rather than at the first inference call.
func TestValidateKeyGithubCopilot(t *testing.T) {
	assert.NoError(t, validateKey(schemas.GithubCopilot, &schemas.Key{Value: *schemas.NewSecretVar("github_pat_abc")}))
	assert.False(t, keyValueMayBeEmpty(schemas.GithubCopilot, &schemas.Key{}), "a key with no token is not a credential")
}

func TestValidateKeyOAuthKeyConfig(t *testing.T) {
	cc := func(mutate func(*schemas.OAuthKeyConfig)) *schemas.OAuthKeyConfig {
		c := &schemas.OAuthKeyConfig{
			GrantType:    schemas.OAuthGrantClientCredentials,
			TokenURL:     *schemas.NewSecretVar("https://idp.example/oauth2/token"),
			ClientID:     schemas.NewSecretVar("id"),
			ClientSecret: schemas.NewSecretVar("secret"),
		}
		if mutate != nil {
			mutate(c)
		}
		return c
	}
	jb := func(mutate func(*schemas.OAuthKeyConfig)) *schemas.OAuthKeyConfig {
		c := &schemas.OAuthKeyConfig{
			GrantType:  schemas.OAuthGrantJWTBearer,
			TokenURL:   *schemas.NewSecretVar("https://idp.example/oauth2/token"),
			PrivateKey: schemas.NewSecretVar("pem"),
			Issuer:     "client",
			Audience:   "https://idp.example/oauth2/token",
		}
		if mutate != nil {
			mutate(c)
		}
		return c
	}

	tests := []struct {
		name      string
		key       schemas.Key
		wantError string
	}{
		{name: "client_credentials is sufficient", key: schemas.Key{OAuthKeyConfig: cc(nil)}},
		{name: "jwt_bearer is sufficient", key: schemas.Key{OAuthKeyConfig: jb(nil)}},
		// Key selection runs this on every request. A static value always wins over the block, so
		// an incomplete block must not take a usable key out of rotation; the management API
		// still refuses to save one (handlers.validateProviderKey).
		{name: "a value alongside an incomplete config keeps the key usable", key: schemas.Key{Value: *schemas.NewSecretVar("sk"), OAuthKeyConfig: cc(func(c *schemas.OAuthKeyConfig) { c.ClientSecret = nil })}},
		{name: "missing grant", key: schemas.Key{OAuthKeyConfig: cc(func(c *schemas.OAuthKeyConfig) { c.GrantType = "" })}, wantError: "grant_type is required"},
		{name: "unknown grant", key: schemas.Key{OAuthKeyConfig: cc(func(c *schemas.OAuthKeyConfig) { c.GrantType = "password" })}, wantError: "must be client_credentials or jwt_bearer"},
		{name: "missing token url", key: schemas.Key{OAuthKeyConfig: cc(func(c *schemas.OAuthKeyConfig) { c.TokenURL = *schemas.NewSecretVar(" ") })}, wantError: "token_url is required"},
		{name: "relative token url", key: schemas.Key{OAuthKeyConfig: cc(func(c *schemas.OAuthKeyConfig) { c.TokenURL = *schemas.NewSecretVar("/token") })}, wantError: "must be https"},
		{name: "plain http on a public host", key: schemas.Key{OAuthKeyConfig: cc(func(c *schemas.OAuthKeyConfig) { c.TokenURL = *schemas.NewSecretVar("http://idp.example/token") })}, wantError: "must be https"},
		{name: "token url with userinfo", key: schemas.Key{OAuthKeyConfig: cc(func(c *schemas.OAuthKeyConfig) {
			c.TokenURL = *schemas.NewSecretVar("https://user:pass@idp.example/token")
		})}, wantError: "must not carry userinfo, a query, or a fragment"},
		{name: "token url with a query", key: schemas.Key{OAuthKeyConfig: cc(func(c *schemas.OAuthKeyConfig) {
			c.TokenURL = *schemas.NewSecretVar("https://idp.example/token?client_secret=x")
		})}, wantError: "must not carry userinfo, a query, or a fragment"},
		{name: "token url with a fragment", key: schemas.Key{OAuthKeyConfig: cc(func(c *schemas.OAuthKeyConfig) { c.TokenURL = *schemas.NewSecretVar("https://idp.example/token#frag") })}, wantError: "must not carry userinfo, a query, or a fragment"},
		{name: "plain http on loopback is accepted", key: schemas.Key{OAuthKeyConfig: cc(func(c *schemas.OAuthKeyConfig) { c.TokenURL = *schemas.NewSecretVar("http://127.0.0.1:9/token") })}},
		{name: "jwt_bearer negative lifetime names the accepted range", key: schemas.Key{OAuthKeyConfig: jb(func(c *schemas.OAuthKeyConfig) { c.AssertionLifetimeSeconds = -1 })}, wantError: "between 0 (default) and 3600"},
		{name: "missing client id", key: schemas.Key{OAuthKeyConfig: cc(func(c *schemas.OAuthKeyConfig) { c.ClientID = schemas.NewSecretVar(" ") })}, wantError: "client_id and oauth_key_config.client_secret are required"},
		{name: "bad auth style", key: schemas.Key{OAuthKeyConfig: cc(func(c *schemas.OAuthKeyConfig) { c.AuthStyle = "query" })}, wantError: "auth_style must be header or body"},
		{name: "jwt_bearer missing key", key: schemas.Key{OAuthKeyConfig: jb(func(c *schemas.OAuthKeyConfig) { c.PrivateKey = nil })}, wantError: "private_key is required"},
		{name: "jwt_bearer missing issuer", key: schemas.Key{OAuthKeyConfig: jb(func(c *schemas.OAuthKeyConfig) { c.Issuer = "" })}, wantError: "issuer is required"},
		{name: "jwt_bearer missing audience", key: schemas.Key{OAuthKeyConfig: jb(func(c *schemas.OAuthKeyConfig) { c.Audience = "" })}, wantError: "audience is required"},
		{name: "jwt_bearer symmetric algorithm", key: schemas.Key{OAuthKeyConfig: jb(func(c *schemas.OAuthKeyConfig) { c.SigningAlgorithm = "HS256" })}, wantError: "signing_algorithm must be one of"},
		{name: "jwt_bearer lifetime too long", key: schemas.Key{OAuthKeyConfig: jb(func(c *schemas.OAuthKeyConfig) { c.AssertionLifetimeSeconds = 7200 })}, wantError: "assertion_lifetime_seconds"},
		{name: "env-backed references count as present", key: schemas.Key{OAuthKeyConfig: cc(func(c *schemas.OAuthKeyConfig) {
			c.TokenURL = *schemas.NewSecretVar("env.IDP_TOKEN_URL_UNSET_IN_TEST")
			c.ClientSecret = schemas.NewSecretVar("env.IDP_SECRET_UNSET_IN_TEST")
		})}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			key := tt.key
			err := validateKey(schemas.OpenAI, &key)
			if tt.wantError == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantError)
		})
	}

	t.Run("a key with oauth_key_config may have no value on an openai-based provider", func(t *testing.T) {
		assert.True(t, keyValueMayBeEmpty(schemas.OpenAI, &schemas.Key{OAuthKeyConfig: cc(nil)}))
		assert.False(t, keyValueMayBeEmpty(schemas.OpenAI, &schemas.Key{}))
		assert.False(t, keyValueMayBeEmpty(schemas.Anthropic, &schemas.Key{OAuthKeyConfig: cc(nil)}))
		assert.True(t, keyValueMayBeEmpty(schemas.Databricks, &schemas.Key{}))
	})

	t.Run("oauth_key_config is refused on a provider that does not resolve it", func(t *testing.T) {
		key := schemas.Key{OAuthKeyConfig: cc(nil)}
		err := validateKey(schemas.Anthropic, &key)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "only supported on openai")
	})
}

func TestValidateKeyAnthropicWorkloadIdentity(t *testing.T) {
	wif := func(mutate func(*schemas.AnthropicWorkloadIdentityConfig)) *schemas.AnthropicKeyConfig {
		c := &schemas.AnthropicWorkloadIdentityConfig{
			FederationRuleID: *schemas.NewSecretVar("fdrl_rule"),
			OrganizationID:   *schemas.NewSecretVar("00000000-0000-0000-0000-000000000000"),
			ServiceAccountID: *schemas.NewSecretVar("svac_account"),
			IdentitySource:   &schemas.IdentitySource{Type: schemas.IdentitySourceFile, Path: schemas.NewSecretVar("/var/run/secrets/anthropic.com/token")},
		}
		if mutate != nil {
			mutate(c)
		}
		return &schemas.AnthropicKeyConfig{WorkloadIdentity: c}
	}

	tests := []struct {
		name      string
		key       schemas.Key
		wantError string
	}{
		{name: "a token file is sufficient", key: schemas.Key{AnthropicKeyConfig: wif(nil)}},
		{name: "an inline token is sufficient", key: schemas.Key{AnthropicKeyConfig: wif(func(c *schemas.AnthropicWorkloadIdentityConfig) {
			c.IdentitySource = &schemas.IdentitySource{Type: schemas.IdentitySourceInline, Token: schemas.NewSecretVar("eyJ.eyJ.sig")}
		})}},
		{name: "env-backed references count as present", key: schemas.Key{AnthropicKeyConfig: wif(func(c *schemas.AnthropicWorkloadIdentityConfig) {
			c.FederationRuleID = *schemas.NewSecretVar("env.ANTHROPIC_FEDERATION_RULE_ID_UNSET_IN_TEST")
			c.IdentitySource = &schemas.IdentitySource{Type: schemas.IdentitySourceInline, Token: schemas.NewSecretVar("env.ANTHROPIC_IDENTITY_TOKEN_UNSET_IN_TEST")}
		})}},
		{name: "a value alongside an incomplete config keeps the key usable", key: schemas.Key{Value: *schemas.NewSecretVar("sk-ant"), AnthropicKeyConfig: wif(func(c *schemas.AnthropicWorkloadIdentityConfig) {
			c.ServiceAccountID = schemas.SecretVar{}
		})}},
		{name: "an empty anthropic_key_config is ignored", key: schemas.Key{Value: *schemas.NewSecretVar("sk-ant"), AnthropicKeyConfig: &schemas.AnthropicKeyConfig{}}},
		{name: "missing rule", key: schemas.Key{AnthropicKeyConfig: wif(func(c *schemas.AnthropicWorkloadIdentityConfig) { c.FederationRuleID = *schemas.NewSecretVar(" ") })}, wantError: "federation_rule_id is required"},
		{name: "missing organization", key: schemas.Key{AnthropicKeyConfig: wif(func(c *schemas.AnthropicWorkloadIdentityConfig) { c.OrganizationID = schemas.SecretVar{} })}, wantError: "organization_id is required"},
		{name: "missing service account", key: schemas.Key{AnthropicKeyConfig: wif(func(c *schemas.AnthropicWorkloadIdentityConfig) { c.ServiceAccountID = schemas.SecretVar{} })}, wantError: "service_account_id is required"},
		{name: "no identity source", key: schemas.Key{AnthropicKeyConfig: wif(func(c *schemas.AnthropicWorkloadIdentityConfig) { c.IdentitySource = nil })}, wantError: "identity_source is required"},
		{name: "a file source without a path", key: schemas.Key{AnthropicKeyConfig: wif(func(c *schemas.AnthropicWorkloadIdentityConfig) { c.IdentitySource.Path = nil })}, wantError: "of type file needs path and no token"},
		{name: "a file source that also carries a token", key: schemas.Key{AnthropicKeyConfig: wif(func(c *schemas.AnthropicWorkloadIdentityConfig) {
			c.IdentitySource.Token = schemas.NewSecretVar("eyJ.eyJ.sig")
		})}, wantError: "of type file needs path and no token"},
		{name: "an inline source without a token", key: schemas.Key{AnthropicKeyConfig: wif(func(c *schemas.AnthropicWorkloadIdentityConfig) {
			c.IdentitySource = &schemas.IdentitySource{Type: schemas.IdentitySourceInline, Token: schemas.NewSecretVar(" ")}
		})}, wantError: "of type inline needs token and no path"},
		{name: "an unknown source type", key: schemas.Key{AnthropicKeyConfig: wif(func(c *schemas.AnthropicWorkloadIdentityConfig) { c.IdentitySource.Type = "gcp_metadata" })}, wantError: "identity_source.type must be file or inline"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			key := tt.key
			err := validateKey(schemas.Anthropic, &key)
			if tt.wantError == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantError)
		})
	}

	t.Run("a federated key may have no value only on an anthropic-based provider", func(t *testing.T) {
		assert.True(t, keyValueMayBeEmpty(schemas.Anthropic, &schemas.Key{AnthropicKeyConfig: wif(nil)}))
		assert.False(t, keyValueMayBeEmpty(schemas.Anthropic, &schemas.Key{}))
		assert.False(t, keyValueMayBeEmpty(schemas.Anthropic, &schemas.Key{AnthropicKeyConfig: &schemas.AnthropicKeyConfig{}}))
		assert.False(t, keyValueMayBeEmpty(schemas.OpenAI, &schemas.Key{AnthropicKeyConfig: wif(nil)}))
	})

	t.Run("workload identity is refused on a provider that does not federate", func(t *testing.T) {
		key := schemas.Key{AnthropicKeyConfig: wif(nil)}
		err := validateKey(schemas.OpenAI, &key)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "only supported on anthropic")
	})
}

// A request cancelled at the same instant its backoff expires must still be
// reported as cancelled: Go's select picks uniformly among ready cases, so a
// timer-only check lets roughly half of such requests run one more attempt
// (maximhq/bifrost#7105 review). With a cancelled ctx and a zero backoff both
// cases are ready on every call, so 64 calls expose a missing ctx check with
// probability 1 - 2^-64.
func TestWaitRetryBackoffReportsCancellationAtTimerExpiry(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for i := 0; i < 64; i++ {
		if !waitRetryBackoff(ctx, 0) {
			t.Fatalf("call %d: backoff expired together with the cancel and the wait reported not cancelled", i)
		}
	}
}

// OpenAI-compatible clients take the assistant role from the first chunk of a
// choice and drop tool calls without it (maximhq/bifrost#7693). Some clients
// concatenate a repeated role, so it must appear exactly once.
func TestWrapConvertedStreamPostHookRunnerSendsAssistantRoleOnce(t *testing.T) {
	reasoning := schemas.ResponsesMessageTypeReasoning
	functionCall := schemas.ResponsesMessageTypeFunctionCall
	message := schemas.ResponsesMessageTypeMessage

	tests := []struct {
		name   string
		events []*schemas.BifrostResponsesStreamResponse
	}{
		{
			name: "tool call turn without a message item",
			events: []*schemas.BifrostResponsesStreamResponse{
				{Type: schemas.ResponsesStreamResponseTypeCreated},
				{Type: schemas.ResponsesStreamResponseTypeInProgress},
				{Type: schemas.ResponsesStreamResponseTypeOutputItemAdded, Item: &schemas.ResponsesMessage{Type: &reasoning}},
				{
					Type:        schemas.ResponsesStreamResponseTypeOutputItemAdded,
					OutputIndex: schemas.Ptr(1),
					Item: &schemas.ResponsesMessage{
						Type: &functionCall,
						ResponsesToolMessage: &schemas.ResponsesToolMessage{
							CallID: schemas.Ptr("call_1"),
							Name:   schemas.Ptr("get_weather"),
						},
					},
				},
				{Type: schemas.ResponsesStreamResponseTypeFunctionCallArgumentsDelta, Delta: schemas.Ptr("{}")},
				{Type: schemas.ResponsesStreamResponseTypeCompleted},
			},
		},
		{
			name: "text turn",
			events: []*schemas.BifrostResponsesStreamResponse{
				{Type: schemas.ResponsesStreamResponseTypeCreated},
				{Type: schemas.ResponsesStreamResponseTypeOutputItemAdded, Item: &schemas.ResponsesMessage{Type: &message}},
				{Type: schemas.ResponsesStreamResponseTypeOutputTextDelta, Delta: schemas.Ptr("Hello")},
				{Type: schemas.ResponsesStreamResponseTypeCompleted},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var roles []*string
			runner := wrapConvertedStreamPostHookRunner(func(_ *schemas.BifrostContext, result *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
				require.NotNil(t, result.ChatResponse)
				require.NotEmpty(t, result.ChatResponse.Choices)
				roles = append(roles, result.ChatResponse.Choices[0].Delta.Role)
				return result, bifrostErr
			}, schemas.ResponsesRequest)

			ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
			for _, event := range tt.events {
				runner(ctx, &schemas.BifrostResponse{ResponsesStreamResponse: event}, nil)
			}

			require.Len(t, roles, len(tt.events))
			require.NotNil(t, roles[0], "first chunk has no role")
			assert.Equal(t, string(schemas.ChatMessageRoleAssistant), *roles[0])
			for i, role := range roles[1:] {
				assert.Nil(t, role, "chunk %d repeats the role", i+1)
			}
		})
	}
}

// Only the response.created, in_progress and completed events carry the Response
// object, so the deltas between them convert with no id, model or created. OpenAI
// SDK stream accumulators drop a chunk whose id differs from the stream's, which
// left the streamed text empty.
func TestWrapConvertedStreamPostHookRunnerKeepsStreamIdentityOnEveryChunk(t *testing.T) {
	message := schemas.ResponsesMessageTypeMessage
	functionCall := schemas.ResponsesMessageTypeFunctionCall
	upstream := &schemas.BifrostResponsesResponse{ID: schemas.Ptr("resp_0dd8"), Model: "gpt-6-luna", CreatedAt: 1760000000}
	tests := []struct {
		name   string
		events []*schemas.BifrostResponsesStreamResponse
	}{
		{
			name: "text turn",
			events: []*schemas.BifrostResponsesStreamResponse{
				{Type: schemas.ResponsesStreamResponseTypeCreated, Response: upstream},
				{Type: schemas.ResponsesStreamResponseTypeInProgress, Response: upstream},
				{Type: schemas.ResponsesStreamResponseTypeOutputItemAdded, Item: &schemas.ResponsesMessage{Type: &message}},
				{Type: schemas.ResponsesStreamResponseTypeContentPartAdded},
				{Type: schemas.ResponsesStreamResponseTypeOutputTextDelta, Delta: schemas.Ptr("ok")},
				{Type: schemas.ResponsesStreamResponseTypeOutputTextDone},
				{Type: schemas.ResponsesStreamResponseTypeOutputItemDone},
				{Type: schemas.ResponsesStreamResponseTypeCompleted, Response: upstream},
			},
		},
		{
			name: "tool call turn",
			events: []*schemas.BifrostResponsesStreamResponse{
				{Type: schemas.ResponsesStreamResponseTypeCreated, Response: upstream},
				{
					Type: schemas.ResponsesStreamResponseTypeOutputItemAdded,
					Item: &schemas.ResponsesMessage{
						Type:                 &functionCall,
						ResponsesToolMessage: &schemas.ResponsesToolMessage{CallID: schemas.Ptr("call_1"), Name: schemas.Ptr("get_weather")},
					},
				},
				{Type: schemas.ResponsesStreamResponseTypeFunctionCallArgumentsDelta, Delta: schemas.Ptr("{}")},
				{Type: schemas.ResponsesStreamResponseTypeCompleted, Response: upstream},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var chunks []*schemas.BifrostChatResponse
			runner := wrapConvertedStreamPostHookRunner(func(_ *schemas.BifrostContext, result *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
				require.NotNil(t, result.ChatResponse)
				chunks = append(chunks, result.ChatResponse)
				return result, bifrostErr
			}, schemas.ResponsesRequest)

			ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
			for _, event := range tt.events {
				runner(ctx, &schemas.BifrostResponse{ResponsesStreamResponse: event}, nil)
			}

			require.Len(t, chunks, len(tt.events))
			for i, chunk := range chunks {
				assert.Equal(t, "resp_0dd8", chunk.ID, "chunk %d (%s) id", i, tt.events[i].Type)
				assert.Equal(t, "gpt-6-luna", chunk.Model, "chunk %d (%s) model", i, tt.events[i].Type)
				assert.Equal(t, 1760000000, chunk.Created, "chunk %d (%s) created", i, tt.events[i].Type)
			}
		})
	}
}

// BenchmarkWrapConvertedStreamPostHookRunner measures one converted text turn,
// created through completed, as a chat stream served through Responses sees it.
func BenchmarkWrapConvertedStreamPostHookRunner(b *testing.B) {
	message := schemas.ResponsesMessageTypeMessage
	upstream := &schemas.BifrostResponsesResponse{ID: schemas.Ptr("resp_0dd8"), Model: "gpt-6-luna", CreatedAt: 1760000000}
	events := []*schemas.BifrostResponsesStreamResponse{
		{Type: schemas.ResponsesStreamResponseTypeCreated, Response: upstream},
		{Type: schemas.ResponsesStreamResponseTypeInProgress, Response: upstream},
		{Type: schemas.ResponsesStreamResponseTypeOutputItemAdded, Item: &schemas.ResponsesMessage{Type: &message}},
		{Type: schemas.ResponsesStreamResponseTypeContentPartAdded},
		{Type: schemas.ResponsesStreamResponseTypeOutputTextDelta, Delta: schemas.Ptr("ok")},
		{Type: schemas.ResponsesStreamResponseTypeOutputTextDone},
		{Type: schemas.ResponsesStreamResponseTypeOutputItemDone},
		{Type: schemas.ResponsesStreamResponseTypeCompleted, Response: upstream},
	}
	noop := func(_ *schemas.BifrostContext, result *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
		return result, bifrostErr
	}
	ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		runner := wrapConvertedStreamPostHookRunner(noop, schemas.ResponsesRequest)
		for _, event := range events {
			runner(ctx, &schemas.BifrostResponse{ResponsesStreamResponse: event}, nil)
		}
	}
}

// A converted stream chunk still carries the upstream API's raw bytes, so it must
// say it was converted: integrations echo RawResponse only for unconverted chunks.
func TestWrapConvertedStreamPostHookRunnerMarksConvertedChunks(t *testing.T) {
	tests := []struct {
		name       string
		targetType schemas.RequestType
		result     *schemas.BifrostResponse
		extra      func(*schemas.BifrostResponse) *schemas.BifrostResponseExtraFields
	}{
		{
			name:       "chat served through responses",
			targetType: schemas.ResponsesRequest,
			result: &schemas.BifrostResponse{ResponsesStreamResponse: &schemas.BifrostResponsesStreamResponse{
				Type:        schemas.ResponsesStreamResponseTypeCreated,
				ExtraFields: schemas.BifrostResponseExtraFields{Provider: schemas.OpenAI, RawResponse: `{"type":"response.created"}`},
			}},
			extra: func(r *schemas.BifrostResponse) *schemas.BifrostResponseExtraFields {
				return &r.ChatResponse.ExtraFields
			},
		},
		{
			name:       "text served through chat",
			targetType: schemas.ChatCompletionRequest,
			result: &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{
				ExtraFields: schemas.BifrostResponseExtraFields{Provider: schemas.OpenAI, RawResponse: `{"object":"chat.completion.chunk"}`},
			}},
			extra: func(r *schemas.BifrostResponse) *schemas.BifrostResponseExtraFields {
				return &r.TextCompletionResponse.ExtraFields
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got *schemas.BifrostResponse
			runner := wrapConvertedStreamPostHookRunner(func(_ *schemas.BifrostContext, result *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
				got = result
				return result, bifrostErr
			}, tt.targetType)
			runner(schemas.NewBifrostContext(context.Background(), time.Time{}), tt.result, nil)
			require.NotNil(t, got)
			assert.Equal(t, tt.targetType, tt.extra(got).ConvertedRequestType)
		})
	}
}

// A plugin-owned sub-request is built on a context DERIVED from the caller's,
// and BifrostContext.Value reads through to its parent. So every piece of
// caller-request state that a provider egress consults has to be shed here, or
// the sub-request is answered with the caller's parameters instead of its own.
//
// The Anthropic native-request surface is exactly such a witness: it records an
// inbound Anthropic Messages caller's own thinking and sampling scalars so the
// Anthropic egress can rebuild them verbatim. Inherited by a fresh internal
// Sonnet 5.5 request, it would apply one caller's temperature/top_p/top_k and
// thinking mode to a request that never had them --- external parameters
// steering a plugin-owned call. The provider half (a shed witness means the
// egress restores nothing) is asserted in
// core/providers/anthropic/requestbuilder_test.go.
func TestPrepareContextForInternalRequestShedsAnthropicNativeSurface(t *testing.T) {
	caller := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)
	caller.SetValue(schemas.BifrostContextKeyAnthropicNativeRequestSurface, "caller-surface")

	internal := schemas.NewBifrostContext(caller, schemas.NoDeadline)
	require.Equal(t, "caller-surface", internal.Value(schemas.BifrostContextKeyAnthropicNativeRequestSurface),
		"a derived context reads the caller's witness through to the parent; that is the state under test")

	PrepareContextForInternalRequest(internal)

	assert.Nil(t, internal.Value(schemas.BifrostContextKeyAnthropicNativeRequestSurface),
		"an internal sub-request must not inherit the caller's native Anthropic request surface")
	assert.Equal(t, "caller-surface", caller.Value(schemas.BifrostContextKeyAnthropicNativeRequestSurface),
		"shedding it on the derived context must not disarm the caller's own request")
}

// ClearContextForInternalRequest is public and documented to shed caller-request
// state on its own; PrepareContextForInternalRequest is the variant that ALSO
// skips the plugin pipeline. A plugin that wants its sub-request to run the
// pipeline is expected to call the clearing helper directly, so that entry point
// has to shed just as completely.
//
// It is the hostile ordering for a shed: ClearValue only shadows a parent's
// value through the derived context's OWN value map, and NewBifrostContext
// leaves that map unallocated until something is written to it. Prepare's
// skip-pipeline write happens to allocate it first; called directly on a fresh
// child, nothing has. A shed that relies on that incidental write leaves the
// caller's witness readable on a sub-request that never carried it.
func TestClearContextForInternalRequestShedsAnthropicNativeSurfaceOnFreshChild(t *testing.T) {
	caller := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)
	caller.SetValue(schemas.BifrostContextKeyAnthropicNativeRequestSurface, "caller-surface")

	// No write of any kind on the child before the shed: this is what
	// NewBifrostContext hands a plugin.
	internal := schemas.NewBifrostContext(caller, schemas.NoDeadline)
	require.Equal(t, "caller-surface", internal.Value(schemas.BifrostContextKeyAnthropicNativeRequestSurface),
		"a derived context reads the caller's witness through to the parent; that is the state under test")

	ClearContextForInternalRequest(internal)

	assert.Nil(t, internal.Value(schemas.BifrostContextKeyAnthropicNativeRequestSurface),
		"the documented clearing helper must shed the caller's native Anthropic request surface "+
			"even on a child whose value map no write has allocated yet")
	assert.Equal(t, "caller-surface", caller.Value(schemas.BifrostContextKeyAnthropicNativeRequestSurface),
		"shedding it on the derived context must not disarm the caller's own request")
}

// TestClearContextForInternalRequestShedsEveryKeyOnFreshChild is the general
// case of the test above. ClearValue shadows a parent's value through this
// context's OWN value map, and NewBifrostContext leaves that map unallocated
// until something is written, so until the allocating write was moved to the top
// of ClearContextForInternalRequest every ClearValue in it was a no-op on a
// fresh child and the caller's credentials and headers stayed readable through
// to the parent. These are the keys where that mattered most.
func TestClearContextForInternalRequestShedsEveryKeyOnFreshChild(t *testing.T) {
	sensitive := map[schemas.BifrostContextKey]any{
		schemas.BifrostContextKeyDirectKey:             "caller-direct-key",
		schemas.BifrostContextKeyAPIKeyID:              "caller-api-key-id",
		schemas.BifrostContextKeyAPIKeyName:            "caller-api-key-name",
		schemas.BifrostContextKeyRoutingPinnedAPIKeyID: "caller-pinned-key",
		schemas.BifrostContextKeyExtraHeaders:          map[string]string{"x-caller": "secret"},
		schemas.BifrostContextKeyPassthroughHeaders:    map[string]string{"x-caller": "secret"},
		schemas.BifrostContextKeyURLPath:               "/v1/caller/path",
		schemas.BifrostContextKeyJobAccounting:         true,
		schemas.BifrostContextKeyStreamProviderJob:     &schemas.BifrostPassthroughJob{ID: "v1_x"},
	}

	caller := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)
	for k, v := range sensitive {
		caller.SetValue(k, v)
	}

	// No write of any kind on the child before the shed: this is what
	// NewBifrostContext hands a plugin.
	internal := schemas.NewBifrostContext(caller, schemas.NoDeadline)
	for k := range sensitive {
		require.NotNil(t, internal.Value(k),
			"a derived context reads the caller's value through to the parent; that is the state under test")
	}

	ClearContextForInternalRequest(internal)

	for k := range sensitive {
		assert.Nil(t, internal.Value(k),
			"ClearContextForInternalRequest must shed %s on a child whose value map no write has allocated yet", k)
	}
	for k, v := range sensitive {
		assert.Equal(t, v, caller.Value(k),
			"shedding %s on the derived context must not disarm the caller's own request", k)
	}
}

// This test lives in the core package, not beside the Anthropic provider, for one
// reason: ClearContextForInternalRequest is here. The provider's streaming
// prompt-usage witness is carried on the request context, and
// BifrostContext.Value reads THROUGH to a parent -- so a context derived to carry
// a plugin's internal sub-request sees the caller's witness. The sub-request's own
// chunk numbering restarts at zero, so its sequence numbers collide with the
// caller's, and a witness bound to a chunk number alone would strip the prompt
// counters the sub-request's own frame legitimately reported.
//
// The witness is therefore bound to the value store that recorded it, and this is
// the regression for that boundary: it drives the REAL streaming handler to record
// a real witness, derives a child the way an internal sub-request is derived,
// passes it through the REAL clearing helper, and asserts the child's own
// fully-reporting terminal frame keeps every counter -- while the owning request's
// frame still gets the correction.

const anthropicStreamUsageTurn = "event: message_start\n" +
	`data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-5","content":[],"stop_reason":null,"usage":{"input_tokens":100,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":0}}}` + "\n\n" +
	"event: content_block_start\n" +
	`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}` + "\n\n" +
	"event: content_block_delta\n" +
	`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}` + "\n\n" +
	"event: content_block_stop\n" +
	`data: {"type":"content_block_stop","index":0}` + "\n\n" +
	"event: message_delta\n" +
	`data: {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":25}}` + "\n\n" +
	"event: message_stop\n" +
	`data: {"type":"message_stop"}` + "\n\n"

// anthropicStreamUsageServer serves one fixed Anthropic SSE turn.
func anthropicStreamUsageServer(t *testing.T, body string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Error("test server ResponseWriter is not an http.Flusher")
			return
		}
		flusher.Flush()
		if _, err := w.Write([]byte(body)); err != nil {
			t.Errorf("failed writing SSE body: %v", err)
			return
		}
		flusher.Flush()
	}))
}

// anthropicStreamUsageCtx is shaped like the context the /v1/messages integration
// runs with.
func anthropicStreamUsageCtx() *schemas.BifrostContext {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyIntegrationType, "anthropic")
	return ctx
}

// runAnthropicStreamUsageTurn drives the shipped Anthropic streaming handler on
// ctx and returns the sequence number of the neutral message_delta chunk it
// produced -- the chunk whose witness the handler recorded on ctx.
func runAnthropicStreamUsageTurn(t *testing.T, ctx *schemas.BifrostContext, baseURL string) int {
	t.Helper()
	provider := anthropic.NewAnthropicProvider(&schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{BaseURL: baseURL},
	}, NewDefaultLogger(schemas.LogLevelError))

	stream, bifrostErr := provider.ResponsesStream(ctx,
		func(_ *schemas.BifrostContext, resp *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
			return resp, err
		}, nil,
		schemas.Key{Value: *schemas.NewSecretVar("test-key")},
		&schemas.BifrostResponsesRequest{
			Provider: schemas.Anthropic,
			Model:    "claude-opus-5-5",
			Input: []schemas.ResponsesMessage{{
				Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")},
			}},
		})
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}

	sequenceNumber := -1
	timeout := time.NewTimer(20 * time.Second)
	defer timeout.Stop()
	for {
		select {
		case chunk, ok := <-stream:
			if !ok {
				if sequenceNumber < 0 {
					t.Fatal("the handler produced no message_delta chunk")
				}
				return sequenceNumber
			}
			if chunk == nil {
				continue
			}
			if chunk.BifrostError != nil {
				t.Fatalf("unexpected stream error: %+v", chunk.BifrostError)
			}
			if resp := chunk.BifrostResponsesStreamResponse; resp != nil && resp.Type == "message_delta" {
				sequenceNumber = resp.SequenceNumber
			}
		case <-timeout.C:
			t.Fatal("timed out waiting for the provider stream to close")
			return sequenceNumber
		}
	}
}

// subRequestTerminalFrame renders a message_delta chunk that reports every prompt
// counter -- 11 uncached + 2 written + 5 read -- as an internal sub-request's own
// terminal frame, and returns the client-visible usage bytes.
func subRequestTerminalFrame(t *testing.T, ctx *schemas.BifrostContext, sequenceNumber int) string {
	t.Helper()
	events := anthropic.ToAnthropicResponsesStreamResponse(ctx, &schemas.BifrostResponsesStreamResponse{
		Type:           "message_delta",
		SequenceNumber: sequenceNumber,
		Response: &schemas.BifrostResponsesResponse{
			Usage: &schemas.ResponsesResponseUsage{
				InputTokens:  18,
				OutputTokens: 3,
				InputTokensDetails: &schemas.ResponsesResponseInputTokens{
					CachedReadTokens:  5,
					CachedWriteTokens: 2,
				},
			},
		},
	})
	if len(events) != 1 {
		t.Fatalf("expected exactly 1 client frame, got %d", len(events))
	}
	data, err := sonic.Marshal(events[0])
	if err != nil {
		t.Fatalf("marshal client frame: %v", err)
	}
	return string(data)
}

func TestClearContextForInternalRequestKeepsTheAnthropicStreamPromptUsageWitnessOwned(t *testing.T) {
	server := anthropicStreamUsageServer(t, anthropicStreamUsageTurn)
	defer server.Close()

	caller := anthropicStreamUsageCtx()
	sequenceNumber := runAnthropicStreamUsageTurn(t, caller, server.URL)

	// Anti-vacuity control: the witness the handler recorded DOES reshape the
	// owning request's own frame at that sequence number. Without this, every
	// assertion below would pass on a correction that never fires at all.
	t.Run("the owning request's frame is still corrected", func(t *testing.T) {
		frame := subRequestTerminalFrame(t, caller, sequenceNumber)
		for _, key := range []string{"input_tokens", "cache_creation_input_tokens", "cache_read_input_tokens"} {
			if gjson.Get(frame, "usage."+key).Exists() {
				t.Errorf("the upstream reported no %s; the owning request's frame must not invent one: %s", key, frame)
			}
		}
		if got := gjson.Get(frame, "usage.output_tokens"); !got.Exists() || got.Int() != 3 {
			t.Errorf("the terminal frame must still report output_tokens, got %s", frame)
		}
	})

	for _, tc := range []struct {
		name    string
		prepare func(child *schemas.BifrostContext)
	}{
		{name: "a plain derived child", prepare: func(*schemas.BifrostContext) {}},
		{
			name:    "a child through the real clearing helper",
			prepare: func(child *schemas.BifrostContext) { ClearContextForInternalRequest(child) },
		},
		{
			name: "a child through the real clearing helper with an allocated value map",
			prepare: func(child *schemas.BifrostContext) {
				// ClearValue only writes a nil shadow into an ALREADY allocated
				// value map, so the fresh-child and allocated-child shapes are
				// genuinely different code paths. Both must be isolated.
				child.SetValue(schemas.BifrostContextKeyIntegrationType, "anthropic")
				ClearContextForInternalRequest(child)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			child := schemas.NewBifrostContext(caller, schemas.NoDeadline)
			child.SetValue(schemas.BifrostContextKeyIntegrationType, "anthropic")
			tc.prepare(child)

			// The sub-request's own terminal frame, at the SAME sequence number the
			// caller's witness names -- chunk numbering restarts per request.
			frame := subRequestTerminalFrame(t, child, sequenceNumber)
			for key, want := range map[string]int64{
				"input_tokens":                11,
				"cache_creation_input_tokens": 2,
				"cache_read_input_tokens":     5,
				"output_tokens":               3,
			} {
				got := gjson.Get(frame, "usage."+key)
				if !got.Exists() {
					t.Errorf("the caller's witness crossed the boundary: usage.%s was dropped from the sub-request's own frame: %s", key, frame)
					continue
				}
				if got.Int() != want {
					t.Errorf("usage.%s is %s, want %d (%s)", key, got.Raw, want, frame)
				}
			}
		})
	}
}

// passesKeyListToProvider decides both which keyed requests get every key and which keyless
// requests get the single zero key, so it must keep the exact set the worker used before:
// every batch, file, container and cached content operation except the creates.
func TestPassesKeyListToProvider(t *testing.T) {
	legacy := func(rt schemas.RequestType) bool {
		return (isBatchRequestType(rt) && rt != schemas.BatchCreateRequest) ||
			(isFileRequestType(rt) && rt != schemas.FileUploadRequest) ||
			(isContainerRequestType(rt) && rt != schemas.ContainerCreateRequest && rt != schemas.ContainerFileCreateRequest) ||
			(isCachedContentRequestType(rt) && rt != schemas.CachedContentCreateRequest)
	}
	for _, rt := range []schemas.RequestType{
		schemas.BatchCreateRequest, schemas.BatchListRequest, schemas.BatchRetrieveRequest, schemas.BatchCancelRequest, schemas.BatchResultsRequest, schemas.BatchDeleteRequest,
		schemas.FileUploadRequest, schemas.FileListRequest, schemas.FileRetrieveRequest, schemas.FileDeleteRequest, schemas.FileContentRequest,
		schemas.ContainerCreateRequest, schemas.ContainerListRequest, schemas.ContainerRetrieveRequest, schemas.ContainerDeleteRequest,
		schemas.ContainerFileCreateRequest, schemas.ContainerFileListRequest, schemas.ContainerFileRetrieveRequest, schemas.ContainerFileContentRequest, schemas.ContainerFileDeleteRequest,
		schemas.CachedContentCreateRequest, schemas.CachedContentListRequest, schemas.CachedContentRetrieveRequest, schemas.CachedContentUpdateRequest, schemas.CachedContentDeleteRequest,
		schemas.ListModelsRequest, schemas.ChatCompletionRequest, schemas.ResponsesRequest, schemas.ResponsesRetrieveRequest,
		schemas.VideoListRequest, schemas.VideoRetrieveRequest, schemas.PassthroughRequest,
	} {
		if got, want := passesKeyListToProvider(rt), legacy(rt); got != want {
			t.Errorf("%s: passesKeyListToProvider = %v, want %v", rt, got, want)
		}
	}
	if !passesKeyListToProvider(schemas.FileContentRequest) {
		t.Fatal("file content must walk the key list")
	}
}

// Only a video edit that names an existing video is walked across keys; one that uploads content keeps normal key selection.
func TestIsKeyScopedLookupRequest_VideoEdit(t *testing.T) {
	byID := &schemas.BifrostRequest{RequestType: schemas.VideoEditRequest, VideoEditRequest: &schemas.BifrostVideoEditRequest{Input: &schemas.VideoEditInput{Video: schemas.VideoInput{ID: "video_1"}}}}
	byBytes := &schemas.BifrostRequest{RequestType: schemas.VideoEditRequest, VideoEditRequest: &schemas.BifrostVideoEditRequest{Input: &schemas.VideoEditInput{Video: schemas.VideoInput{Video: []byte("x")}}}}
	if !isKeyScopedLookupRequest(byID) {
		t.Fatal("edit by id should be walked across keys")
	}
	if isKeyScopedLookupRequest(byBytes) {
		t.Fatal("edit with uploaded content should keep normal key selection")
	}
}

// A Responses stream failure carries the event name ("response.failed", "error") as its top-level
// type and the provider's error type nested; the fallback attempt reports the nested one, and a
// refusal that sets only the top-level type (governance) keeps it.
func TestFallbackAttemptOfPrefersNestedErrorType(t *testing.T) {
	fallback := schemas.Fallback{Provider: "prov-b", Model: "m-b"}
	cases := []struct {
		name string
		err  *schemas.BifrostError
		want string
	}{
		{"response.failed event", &schemas.BifrostError{Type: schemas.Ptr("response.failed"), Error: &schemas.ErrorField{Type: schemas.Ptr("server_error"), Message: "upstream failed"}}, "server_error"},
		{"error event", &schemas.BifrostError{Type: schemas.Ptr("error"), Error: &schemas.ErrorField{Type: schemas.Ptr("rate_limit_exceeded"), Message: "slow down"}}, "rate_limit_exceeded"},
		{"top-level type only", &schemas.BifrostError{Type: schemas.Ptr("provider_blocked"), Error: &schemas.ErrorField{Message: "not allowed"}}, "provider_blocked"},
		{"empty nested type", &schemas.BifrostError{Type: schemas.Ptr("provider_blocked"), Error: &schemas.ErrorField{Type: schemas.Ptr(""), Message: "not allowed"}}, "provider_blocked"},
		{"nested type only", &schemas.BifrostError{Error: &schemas.ErrorField{Type: schemas.Ptr("invalid_request_error"), Message: "bad"}}, "invalid_request_error"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, fallbackAttemptOf(fallback, tc.err).Type)
		})
	}
}

func TestWrapConvertedStreamPostHookRunner_ToolCallIndexes(t *testing.T) {
	added := func(output int, itemType schemas.ResponsesMessageType, callID string) *schemas.BifrostResponsesStreamResponse {
		return &schemas.BifrostResponsesStreamResponse{
			Type:        schemas.ResponsesStreamResponseTypeOutputItemAdded,
			OutputIndex: schemas.Ptr(output),
			Item: &schemas.ResponsesMessage{
				ID:                   schemas.Ptr("item_" + callID),
				Type:                 schemas.Ptr(itemType),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{CallID: schemas.Ptr(callID), Name: schemas.Ptr("tool_" + callID)},
			},
		}
	}
	argsDelta := func(output int, callID string) *schemas.BifrostResponsesStreamResponse {
		return &schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeFunctionCallArgumentsDelta, OutputIndex: schemas.Ptr(output), ItemID: schemas.Ptr("item_" + callID), Delta: schemas.Ptr(`{}`)}
	}
	inputDelta := func(output int, callID string) *schemas.BifrostResponsesStreamResponse {
		return &schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeCustomToolCallInputDelta, OutputIndex: schemas.Ptr(output), ItemID: schemas.Ptr("item_" + callID), Delta: schemas.Ptr("print(1)")}
	}
	nonTool := func(output int, itemType schemas.ResponsesMessageType) *schemas.BifrostResponsesStreamResponse {
		return &schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeOutputItemAdded, OutputIndex: schemas.Ptr(output), Item: &schemas.ResponsesMessage{Type: schemas.Ptr(itemType)}}
	}
	run := func(events ...*schemas.BifrostResponsesStreamResponse) []uint16 {
		var indexes []uint16
		runner := wrapConvertedStreamPostHookRunner(func(_ *schemas.BifrostContext, result *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
			if result.ChatResponse != nil {
				for _, choice := range result.ChatResponse.Choices {
					if choice.ChatStreamResponseChoice != nil && choice.Delta != nil {
						for _, tc := range choice.Delta.ToolCalls {
							indexes = append(indexes, tc.Index)
						}
					}
				}
			}
			return result, bifrostErr
		}, schemas.ResponsesRequest)
		for _, event := range events {
			runner(nil, &schemas.BifrostResponse{ResponsesStreamResponse: event}, nil)
		}
		return indexes
	}

	t.Run("no reasoning item", func(t *testing.T) {
		got := run(
			added(0, schemas.ResponsesMessageTypeFunctionCall, "a"), argsDelta(0, "a"),
			added(1, schemas.ResponsesMessageTypeCustomToolCall, "b"), inputDelta(1, "b"),
		)
		assert.Equal(t, []uint16{0, 0, 1, 1}, got)
	})
	t.Run("reasoning and a message first", func(t *testing.T) {
		got := run(
			nonTool(0, schemas.ResponsesMessageTypeReasoning), nonTool(1, schemas.ResponsesMessageTypeMessage),
			added(2, schemas.ResponsesMessageTypeFunctionCall, "a"), argsDelta(2, "a"),
			added(3, schemas.ResponsesMessageTypeFunctionCall, "b"), argsDelta(3, "b"),
		)
		assert.Equal(t, []uint16{0, 0, 1, 1}, got)
	})
}

// A phase "commentary" message reaches the chat stream once when a following
// phase "final_answer" starts with the whole commentary: that is a full repeat,
// whether the final text ends there or continues past it. Chat Completions cannot
// express phase, so writing both items' text into one choice would show the same
// reply twice. When the final text diverges before the commentary is consumed,
// the commentary is delivered first and the final text follows. A final_answer
// that ends while it is still a proper prefix of the commentary is not a full
// repeat, so the held commentary is delivered and the shorter final text is not
// written again. Commentary that a tool call, a phaseless message or the stream
// end follows keeps its text as reply content, and a message without phase
// streams its deltas untouched.
func TestWrapConvertedStreamPostHookRunnerCommentaryPhase(t *testing.T) {
	messageItem := func(id, phase string) *schemas.ResponsesMessage {
		item := &schemas.ResponsesMessage{
			ID:   schemas.Ptr(id),
			Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
			Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
		}
		if phase != "" {
			item.Phase = schemas.Ptr(phase)
		}
		return item
	}
	messageEvents := func(outputIndex int, id, phase string, deltas ...string) []*schemas.BifrostResponsesStreamResponse {
		events := []*schemas.BifrostResponsesStreamResponse{
			{Type: schemas.ResponsesStreamResponseTypeOutputItemAdded, OutputIndex: schemas.Ptr(outputIndex), Item: messageItem(id, phase)},
			{Type: schemas.ResponsesStreamResponseTypeContentPartAdded, OutputIndex: schemas.Ptr(outputIndex), ItemID: schemas.Ptr(id)},
		}
		for _, delta := range deltas {
			events = append(events, &schemas.BifrostResponsesStreamResponse{
				Type: schemas.ResponsesStreamResponseTypeOutputTextDelta, OutputIndex: schemas.Ptr(outputIndex), ItemID: schemas.Ptr(id), Delta: schemas.Ptr(delta),
			})
		}
		return append(events,
			&schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeOutputTextDone, OutputIndex: schemas.Ptr(outputIndex), ItemID: schemas.Ptr(id)},
			&schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeContentPartDone, OutputIndex: schemas.Ptr(outputIndex), ItemID: schemas.Ptr(id)},
			&schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeOutputItemDone, OutputIndex: schemas.Ptr(outputIndex), Item: messageItem(id, phase)},
		)
	}
	functionCallEvents := func(outputIndex int, callID string) []*schemas.BifrostResponsesStreamResponse {
		return []*schemas.BifrostResponsesStreamResponse{
			{
				Type:        schemas.ResponsesStreamResponseTypeOutputItemAdded,
				OutputIndex: schemas.Ptr(outputIndex),
				Item: &schemas.ResponsesMessage{
					ID:                   schemas.Ptr("item_" + callID),
					Type:                 schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
					ResponsesToolMessage: &schemas.ResponsesToolMessage{CallID: schemas.Ptr(callID), Name: schemas.Ptr("get_weather")},
				},
			},
			{Type: schemas.ResponsesStreamResponseTypeFunctionCallArgumentsDelta, OutputIndex: schemas.Ptr(outputIndex), ItemID: schemas.Ptr("item_" + callID), Delta: schemas.Ptr(`{}`)},
			{Type: schemas.ResponsesStreamResponseTypeFunctionCallArgumentsDone, OutputIndex: schemas.Ptr(outputIndex), ItemID: schemas.Ptr("item_" + callID)},
			{Type: schemas.ResponsesStreamResponseTypeOutputItemDone, OutputIndex: schemas.Ptr(outputIndex)},
		}
	}

	tests := []struct {
		name        string
		events      []*schemas.BifrostResponsesStreamResponse
		wantContent string
		wantTools   int
	}{
		{
			name: "commentary repeated by final_answer is sent once",
			events: append(append(
				messageEvents(0, "msg_1", "commentary", "Hello", " world"),
				messageEvents(1, "msg_2", "final_answer", "Hello", " world")...),
				&schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeCompleted},
			),
			wantContent: "Hello world",
		},
		{
			name: "commentary repeated by final_answer across unaligned deltas is sent once",
			events: append(append(
				messageEvents(0, "msg_1", "commentary", "Hel", "lo world"),
				messageEvents(1, "msg_2", "final_answer", "Hello ", "world")...),
				&schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeCompleted},
			),
			wantContent: "Hello world",
		},
		{
			name: "commentary before a function call keeps its text",
			events: append(append(
				messageEvents(0, "msg_1", "commentary", "Checking the weather."),
				functionCallEvents(1, "call_1")...),
				&schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeCompleted},
			),
			wantContent: "Checking the weather.",
			wantTools:   2, // header fragment on the item, arguments fragment on the delta
		},
		{
			name: "commentary alone at stream end keeps its text",
			events: append(
				messageEvents(0, "msg_1", "commentary", "Only commentary."),
				&schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeCompleted},
			),
			wantContent: "Only commentary.",
		},
		{
			name: "commentary followed by a phaseless message keeps both texts",
			events: append(append(
				messageEvents(0, "msg_1", "commentary", "Preamble. "),
				messageEvents(1, "msg_2", "", "Answer.")...),
				&schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeCompleted},
			),
			wantContent: "Preamble. Answer.",
		},
		{
			name: "final_answer alone streams its text",
			events: append(
				messageEvents(0, "msg_1", "final_answer", "The answer is 4."),
				&schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeCompleted},
			),
			wantContent: "The answer is 4.",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var content strings.Builder
			var contentAtFirstTool string
			firstToolSeen := false
			tools := 0
			chunks := 0
			runner := wrapConvertedStreamPostHookRunner(func(_ *schemas.BifrostContext, result *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
				require.NotNil(t, result.ChatResponse)
				chunks++
				for _, choice := range result.ChatResponse.Choices {
					if choice.ChatStreamResponseChoice == nil || choice.Delta == nil {
						continue
					}
					if choice.Delta.Content != nil {
						content.WriteString(*choice.Delta.Content)
					}
					tools += len(choice.Delta.ToolCalls)
					if !firstToolSeen && len(choice.Delta.ToolCalls) > 0 {
						firstToolSeen = true
						contentAtFirstTool = content.String()
					}
				}
				return result, bifrostErr
			}, schemas.ResponsesRequest)

			ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
			for _, event := range tt.events {
				runner(ctx, &schemas.BifrostResponse{ResponsesStreamResponse: event}, nil)
			}

			assert.Equal(t, tt.wantContent, content.String(), "chat stream content")
			if tt.wantTools > 0 {
				assert.True(t, firstToolSeen, "a tool_calls delta was seen")
				assert.Equal(t, tt.wantContent, contentAtFirstTool, "commentary present on or before the first tool_calls delta")
			}
			assert.Equal(t, tt.wantTools, tools, "tool call fragments")
			assert.Equal(t, len(tt.events), chunks, "one chat chunk per event")
		})
	}

	t.Run("commentary deltas without item ids are still sent once", func(t *testing.T) {
		events := append(append(
			messageEvents(0, "msg_1", "commentary", "Hello", " world"),
			messageEvents(1, "msg_2", "final_answer", "Hello", " world")...),
			&schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeCompleted},
		)
		for _, event := range events {
			if event.Type == schemas.ResponsesStreamResponseTypeOutputTextDelta {
				event.ItemID = nil
				event.OutputIndex = nil
			}
		}
		var content strings.Builder
		runner := wrapConvertedStreamPostHookRunner(func(_ *schemas.BifrostContext, result *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
			for _, choice := range result.ChatResponse.Choices {
				if choice.ChatStreamResponseChoice != nil && choice.Delta != nil && choice.Delta.Content != nil {
					content.WriteString(*choice.Delta.Content)
				}
			}
			return result, bifrostErr
		}, schemas.ResponsesRequest)
		ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
		for _, event := range events {
			runner(ctx, &schemas.BifrostResponse{ResponsesStreamResponse: event}, nil)
		}
		assert.Equal(t, "Hello world", content.String(), "chat stream content")
	})

	t.Run("a message without phase streams its deltas live", func(t *testing.T) {
		events := messageEvents(0, "msg_1", "", "Hel", "lo")
		var contents []*string
		runner := wrapConvertedStreamPostHookRunner(func(_ *schemas.BifrostContext, result *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
			var content *string
			for _, choice := range result.ChatResponse.Choices {
				if choice.ChatStreamResponseChoice != nil && choice.Delta != nil && choice.Delta.Content != nil {
					content = choice.Delta.Content
				}
			}
			contents = append(contents, content)
			return result, bifrostErr
		}, schemas.ResponsesRequest)
		ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
		for _, event := range events {
			runner(ctx, &schemas.BifrostResponse{ResponsesStreamResponse: event}, nil)
		}
		require.Len(t, contents, len(events))
		for i, event := range events {
			if event.Type == schemas.ResponsesStreamResponseTypeOutputTextDelta {
				require.NotNil(t, contents[i], "delta event %d lost its live content", i)
				assert.Equal(t, *event.Delta, *contents[i])
			} else {
				assert.Nil(t, contents[i], "non-delta event %d carries content", i)
			}
		}
	})

	contentAt := func(events []*schemas.BifrostResponsesStreamResponse) []*string {
		contents := make([]*string, 0, len(events))
		runner := wrapConvertedStreamPostHookRunner(func(_ *schemas.BifrostContext, result *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
			var content *string
			if result != nil && result.ChatResponse != nil {
				for _, choice := range result.ChatResponse.Choices {
					if choice.ChatStreamResponseChoice != nil && choice.Delta != nil && choice.Delta.Content != nil {
						content = choice.Delta.Content
					}
				}
			}
			contents = append(contents, content)
			return result, bifrostErr
		}, schemas.ResponsesRequest)
		ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
		for _, event := range events {
			runner(ctx, &schemas.BifrostResponse{ResponsesStreamResponse: event}, nil)
		}
		return contents
	}
	joined := func(contents []*string) string {
		var b strings.Builder
		for _, c := range contents {
			if c != nil {
				b.WriteString(*c)
			}
		}
		return b.String()
	}

	t.Run("commentary different from final_answer is delivered before it", func(t *testing.T) {
		events := append(append(
			messageEvents(0, "msg_1", "commentary", "Let me look that up."),
			messageEvents(1, "msg_2", "final_answer", "Paris.")...),
			&schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeCompleted},
		)
		contents := contentAt(events)
		assert.Equal(t, "Let me look that up.Paris.", joined(contents))
		var first string
		for _, c := range contents {
			if c != nil {
				first = *c
				break
			}
		}
		assert.True(t, strings.HasPrefix(first, "Let me look that up."), "commentary before final, first content %q", first)
	})

	// A final_answer that closes as a proper prefix never finished repeating the
	// commentary, so the held commentary is what the client receives. The shorter
	// final text is not written again: each of its bytes is the start of that
	// commentary, and the rest of the commentary never arrived as final text.
	t.Run("final_answer that ends as a prefix flushes the held commentary", func(t *testing.T) {
		events := append(append(
			messageEvents(0, "msg_1", "commentary", "Let me look that up."),
			messageEvents(1, "msg_2", "final_answer", "Let me look")...),
			&schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeCompleted},
		)
		assert.Equal(t, "Let me look that up.", joined(contentAt(events)))
	})

	t.Run("final_answer that diverges after a shared prefix delivers commentary first", func(t *testing.T) {
		commentary := messageEvents(0, "msg_1", "commentary", "Let me look that up.")
		final := messageEvents(1, "msg_2", "final_answer", "Let me ", "search.")
		events := append(append(commentary, final...),
			&schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeCompleted},
		)
		contents := contentAt(events)
		base := len(commentary) + 2 // output_item.added, content_part.added, then the deltas
		require.Equal(t, schemas.ResponsesStreamResponseTypeOutputTextDelta, events[base].Type)
		require.NotNil(t, events[base].Delta)
		require.Equal(t, "Let me ", *events[base].Delta)
		assert.Nil(t, contents[base], "a delta that is still a prefix stays held")
		require.NotNil(t, contents[base+1])
		assert.Equal(t, "Let me look that up.Let me search.", *contents[base+1])
	})

	t.Run("commentary and final_answer compared across unaligned deltas", func(t *testing.T) {
		commentary := messageEvents(0, "msg_1", "commentary", "abcde", "fghij")
		final := messageEvents(1, "msg_2", "final_answer", "ab", "cdef", "ghX", "YZ")
		events := append(append(commentary, final...),
			&schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeCompleted},
		)
		contents := contentAt(events)
		base := len(commentary) + 2
		require.Equal(t, schemas.ResponsesStreamResponseTypeOutputTextDelta, events[base].Type)
		require.NotNil(t, events[base].Delta)
		require.Equal(t, "ab", *events[base].Delta)
		assert.Nil(t, contents[base], "matching piece stays held when the delta boundary is not the text boundary")
		assert.Nil(t, contents[base+1], "matching piece stays held when the delta boundary is not the text boundary")
		require.NotNil(t, contents[base+2])
		assert.Equal(t, "abcdefghijabcdefghX", *contents[base+2], "commentary is flushed before the diverging final text")
		require.NotNil(t, contents[base+3])
		assert.Equal(t, "YZ", *contents[base+3], "final deltas after the divergence stream live")
		assert.Equal(t, "abcdefghijabcdefghXYZ", joined(contents))
	})
}

// The commentary hold buffers each delta's text and must buffer its logprobs too,
// restoring them on the chunk the text is flushed onto. A final_answer whose text
// starts with the whole commentary drops those logprobs with the text, including
// when the final text continues past it. A final_answer that diverges before the
// commentary is consumed restores them ahead of the final text's own logprobs.
func TestWrapConvertedStreamPostHookRunnerCommentaryKeepsLogProbs(t *testing.T) {
	deltaEvent := func(outputIndex int, id, text, token string, logprob float64) *schemas.BifrostResponsesStreamResponse {
		return &schemas.BifrostResponsesStreamResponse{
			Type:        schemas.ResponsesStreamResponseTypeOutputTextDelta,
			OutputIndex: schemas.Ptr(outputIndex),
			ItemID:      schemas.Ptr(id),
			Delta:       schemas.Ptr(text),
			LogProbs: []schemas.ResponsesOutputMessageContentTextLogProb{
				{Token: token, LogProb: logprob, Bytes: []int{int(token[0])}},
			},
		}
	}
	commentaryAdded := &schemas.BifrostResponsesStreamResponse{
		Type:        schemas.ResponsesStreamResponseTypeOutputItemAdded,
		OutputIndex: schemas.Ptr(0),
		Item: &schemas.ResponsesMessage{
			ID:    schemas.Ptr("msg_1"),
			Type:  schemas.Ptr(schemas.ResponsesMessageTypeMessage),
			Role:  schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
			Phase: schemas.Ptr("commentary"),
		},
	}

	t.Run("logprobs are restored on the flushed chunk", func(t *testing.T) {
		functionAdded := &schemas.BifrostResponsesStreamResponse{
			Type:        schemas.ResponsesStreamResponseTypeOutputItemAdded,
			OutputIndex: schemas.Ptr(1),
			Item: &schemas.ResponsesMessage{
				ID:                   schemas.Ptr("item_call_1"),
				Type:                 schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{CallID: schemas.Ptr("call_1"), Name: schemas.Ptr("get_weather")},
			},
		}
		events := []*schemas.BifrostResponsesStreamResponse{
			commentaryAdded,
			deltaEvent(0, "msg_1", "Hel", "Hel", -0.1),
			deltaEvent(0, "msg_1", "lo", "lo", -0.2),
			functionAdded,
			{Type: schemas.ResponsesStreamResponseTypeCompleted},
		}
		var flushed *schemas.BifrostChatResponse
		var seen strings.Builder
		var contentAtFirstTool string
		firstToolSeen := false
		runner := wrapConvertedStreamPostHookRunner(func(_ *schemas.BifrostContext, result *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
			if result != nil && result.ChatResponse != nil {
				for _, choice := range result.ChatResponse.Choices {
					if choice.ChatStreamResponseChoice != nil && choice.Delta != nil && choice.Delta.Content != nil {
						flushed = result.ChatResponse
						seen.WriteString(*choice.Delta.Content)
					}
					if !firstToolSeen && choice.ChatStreamResponseChoice != nil && choice.Delta != nil && len(choice.Delta.ToolCalls) > 0 {
						firstToolSeen = true
						contentAtFirstTool = seen.String()
					}
				}
			}
			return result, bifrostErr
		}, schemas.ResponsesRequest)
		ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
		for _, event := range events {
			runner(ctx, &schemas.BifrostResponse{ResponsesStreamResponse: event}, nil)
		}
		require.NotNil(t, flushed, "commentary text was flushed onto a chunk")
		assert.True(t, firstToolSeen, "a tool_calls delta was seen")
		assert.Equal(t, "Hello", contentAtFirstTool, "commentary present on or before the first tool_calls delta")
		require.Len(t, flushed.Choices, 1)
		require.NotNil(t, flushed.Choices[0].LogProbs, "flushed chunk keeps the held logprobs")
		content := flushed.Choices[0].LogProbs.Content
		require.Len(t, content, 2)
		assert.Equal(t, "Hel", content[0].Token)
		assert.InDelta(t, -0.1, content[0].LogProb, 1e-9)
		assert.Equal(t, "lo", content[1].Token)
		assert.InDelta(t, -0.2, content[1].LogProb, 1e-9)
	})

	t.Run("empty commentary text still flushes its logprobs", func(t *testing.T) {
		functionAdded := &schemas.BifrostResponsesStreamResponse{
			Type:        schemas.ResponsesStreamResponseTypeOutputItemAdded,
			OutputIndex: schemas.Ptr(1),
			Item: &schemas.ResponsesMessage{
				ID:                   schemas.Ptr("item_call_1"),
				Type:                 schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{CallID: schemas.Ptr("call_1"), Name: schemas.Ptr("get_weather")},
			},
		}
		events := []*schemas.BifrostResponsesStreamResponse{
			commentaryAdded,
			deltaEvent(0, "msg_1", "", "empty-c", -0.1),
			functionAdded,
			{Type: schemas.ResponsesStreamResponseTypeCompleted},
		}
		var tokens []string
		var tokensAtFirstTool []string
		firstToolSeen := false
		var text string
		runner := wrapConvertedStreamPostHookRunner(func(_ *schemas.BifrostContext, result *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
			if result != nil && result.ChatResponse != nil {
				for _, choice := range result.ChatResponse.Choices {
					if choice.ChatStreamResponseChoice != nil && choice.Delta != nil && choice.Delta.Content != nil {
						text += *choice.Delta.Content
					}
					if choice.LogProbs != nil {
						for _, lp := range choice.LogProbs.Content {
							tokens = append(tokens, lp.Token)
						}
					}
					if !firstToolSeen && choice.ChatStreamResponseChoice != nil && choice.Delta != nil && len(choice.Delta.ToolCalls) > 0 {
						firstToolSeen = true
						tokensAtFirstTool = append([]string(nil), tokens...)
					}
				}
			}
			return result, bifrostErr
		}, schemas.ResponsesRequest)
		ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
		for _, event := range events {
			runner(ctx, &schemas.BifrostResponse{ResponsesStreamResponse: event}, nil)
		}
		assert.Empty(t, text)
		assert.True(t, firstToolSeen, "a tool_calls delta was seen")
		assert.Equal(t, []string{"empty-c"}, tokensAtFirstTool, "logprobs of an empty commentary delta are flushed on or before the first tool_calls delta")
	})

	t.Run("empty final_answer text still writes its own logprobs", func(t *testing.T) {
		finalAdded := &schemas.BifrostResponsesStreamResponse{
			Type:        schemas.ResponsesStreamResponseTypeOutputItemAdded,
			OutputIndex: schemas.Ptr(1),
			Item: &schemas.ResponsesMessage{
				ID:    schemas.Ptr("msg_2"),
				Type:  schemas.Ptr(schemas.ResponsesMessageTypeMessage),
				Role:  schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
				Phase: schemas.Ptr("final_answer"),
			},
		}
		events := []*schemas.BifrostResponsesStreamResponse{
			commentaryAdded,
			deltaEvent(0, "msg_1", "", "empty-c", -0.1),
			finalAdded,
			deltaEvent(1, "msg_2", "", "empty-f", -0.3),
			{Type: schemas.ResponsesStreamResponseTypeCompleted},
		}
		var tokens []string
		var text string
		runner := wrapConvertedStreamPostHookRunner(func(_ *schemas.BifrostContext, result *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
			if result != nil && result.ChatResponse != nil {
				for _, choice := range result.ChatResponse.Choices {
					if choice.ChatStreamResponseChoice != nil && choice.Delta != nil && choice.Delta.Content != nil {
						text += *choice.Delta.Content
					}
					if choice.LogProbs != nil {
						for _, lp := range choice.LogProbs.Content {
							tokens = append(tokens, lp.Token)
						}
					}
				}
			}
			return result, bifrostErr
		}, schemas.ResponsesRequest)
		ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
		for _, event := range events {
			runner(ctx, &schemas.BifrostResponse{ResponsesStreamResponse: event}, nil)
		}
		assert.Empty(t, text)
		assert.Equal(t, []string{"empty-f"}, tokens, "final logprobs are written and commentary logprobs are dropped on replace")
	})

	t.Run("empty final_answer text after nonempty commentary keeps both logprobs", func(t *testing.T) {
		finalAdded := &schemas.BifrostResponsesStreamResponse{
			Type:        schemas.ResponsesStreamResponseTypeOutputItemAdded,
			OutputIndex: schemas.Ptr(1),
			Item: &schemas.ResponsesMessage{
				ID:    schemas.Ptr("msg_2"),
				Type:  schemas.Ptr(schemas.ResponsesMessageTypeMessage),
				Role:  schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
				Phase: schemas.Ptr("final_answer"),
			},
		}
		events := []*schemas.BifrostResponsesStreamResponse{
			commentaryAdded,
			deltaEvent(0, "msg_1", "Hello", "Hello", -0.1),
			finalAdded,
			deltaEvent(1, "msg_2", "", "empty-f", -0.3),
			{Type: schemas.ResponsesStreamResponseTypeCompleted},
		}
		type chunkLog struct {
			content  string
			tokens   []string
			logprobs []float64
		}
		var chunks []chunkLog
		var text string
		runner := wrapConvertedStreamPostHookRunner(func(_ *schemas.BifrostContext, result *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
			if result != nil && result.ChatResponse != nil {
				chunk := chunkLog{}
				for _, choice := range result.ChatResponse.Choices {
					if choice.ChatStreamResponseChoice != nil && choice.Delta != nil && choice.Delta.Content != nil {
						chunk.content += *choice.Delta.Content
						text += *choice.Delta.Content
					}
					if choice.LogProbs != nil {
						for _, lp := range choice.LogProbs.Content {
							chunk.tokens = append(chunk.tokens, lp.Token)
							chunk.logprobs = append(chunk.logprobs, lp.LogProb)
						}
					}
				}
				chunks = append(chunks, chunk)
			}
			return result, bifrostErr
		}, schemas.ResponsesRequest)
		ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
		for _, event := range events {
			runner(ctx, &schemas.BifrostResponse{ResponsesStreamResponse: event}, nil)
		}
		assert.Equal(t, "Hello", text)
		var helloChunks []chunkLog
		emptyFCount := 0
		for _, chunk := range chunks {
			if chunk.content == "Hello" {
				helloChunks = append(helloChunks, chunk)
			}
			for _, token := range chunk.tokens {
				if token == "empty-f" {
					emptyFCount++
				}
			}
		}
		require.Len(t, helloChunks, 1, "exactly one chunk carries the full Hello text")
		assert.Equal(t, []string{"Hello", "empty-f"}, helloChunks[0].tokens, "both logprobs arrive on the Hello chunk, in order")
		require.Len(t, helloChunks[0].logprobs, 2)
		assert.InDelta(t, -0.1, helloChunks[0].logprobs[0], 1e-9)
		assert.InDelta(t, -0.3, helloChunks[0].logprobs[1], 1e-9)
		assert.Equal(t, 1, emptyFCount, "empty-f appears exactly once across all chunks")
		for i, chunk := range chunks {
			if chunk.content != "Hello" {
				assert.NotContains(t, chunk.tokens, "empty-f", "chunk %d must not carry empty-f separately", i)
			}
		}
	})

	t.Run("final_answer drops the commentary logprobs with its text", func(t *testing.T) {
		finalAdded := &schemas.BifrostResponsesStreamResponse{
			Type:        schemas.ResponsesStreamResponseTypeOutputItemAdded,
			OutputIndex: schemas.Ptr(1),
			Item: &schemas.ResponsesMessage{
				ID:    schemas.Ptr("msg_2"),
				Type:  schemas.Ptr(schemas.ResponsesMessageTypeMessage),
				Role:  schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
				Phase: schemas.Ptr("final_answer"),
			},
		}
		events := []*schemas.BifrostResponsesStreamResponse{
			commentaryAdded,
			deltaEvent(0, "msg_1", "Hello", "Hello", -0.1),
			finalAdded,
			{Type: schemas.ResponsesStreamResponseTypeOutputTextDelta, OutputIndex: schemas.Ptr(1), ItemID: schemas.Ptr("msg_2"), Delta: schemas.Ptr("Hello")},
			{Type: schemas.ResponsesStreamResponseTypeCompleted},
		}
		var sawHeldLogProbs bool
		runner := wrapConvertedStreamPostHookRunner(func(_ *schemas.BifrostContext, result *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
			if result != nil && result.ChatResponse != nil {
				for _, choice := range result.ChatResponse.Choices {
					if choice.LogProbs != nil && len(choice.LogProbs.Content) > 0 {
						sawHeldLogProbs = true
					}
				}
			}
			return result, bifrostErr
		}, schemas.ResponsesRequest)
		ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
		for _, event := range events {
			runner(ctx, &schemas.BifrostResponse{ResponsesStreamResponse: event}, nil)
		}
		assert.False(t, sawHeldLogProbs, "the dropped commentary's logprobs must not reappear")
	})

	t.Run("different final_answer flushes commentary logprobs ahead of its own", func(t *testing.T) {
		finalAdded := &schemas.BifrostResponsesStreamResponse{
			Type:        schemas.ResponsesStreamResponseTypeOutputItemAdded,
			OutputIndex: schemas.Ptr(1),
			Item: &schemas.ResponsesMessage{
				ID:    schemas.Ptr("msg_2"),
				Type:  schemas.Ptr(schemas.ResponsesMessageTypeMessage),
				Role:  schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
				Phase: schemas.Ptr("final_answer"),
			},
		}
		events := []*schemas.BifrostResponsesStreamResponse{
			commentaryAdded,
			deltaEvent(0, "msg_1", "Look", "Look", -0.1),
			finalAdded,
			deltaEvent(1, "msg_2", "Paris", "Paris", -0.5),
			{Type: schemas.ResponsesStreamResponseTypeCompleted},
		}
		var flushed *schemas.BifrostChatResponse
		runner := wrapConvertedStreamPostHookRunner(func(_ *schemas.BifrostContext, result *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
			if result != nil && result.ChatResponse != nil {
				for _, choice := range result.ChatResponse.Choices {
					if choice.ChatStreamResponseChoice != nil && choice.Delta != nil && choice.Delta.Content != nil {
						flushed = result.ChatResponse
					}
				}
			}
			return result, bifrostErr
		}, schemas.ResponsesRequest)
		ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
		for _, event := range events {
			runner(ctx, &schemas.BifrostResponse{ResponsesStreamResponse: event}, nil)
		}
		require.NotNil(t, flushed)
		require.NotNil(t, flushed.Choices[0].Delta.Content)
		assert.Equal(t, "LookParis", *flushed.Choices[0].Delta.Content)
		require.NotNil(t, flushed.Choices[0].LogProbs)
		content := flushed.Choices[0].LogProbs.Content
		require.Len(t, content, 2)
		assert.Equal(t, "Look", content[0].Token)
		assert.InDelta(t, -0.1, content[0].LogProb, 1e-9)
		assert.Equal(t, "Paris", content[1].Token)
		assert.InDelta(t, -0.5, content[1].LogProb, 1e-9)
	})

	// The shorter final text is not a full repeat, so its logprobs are dropped
	// with it and the held commentary's logprobs are restored.
	t.Run("prefix final_answer flushes the commentary logprobs", func(t *testing.T) {
		finalAdded := &schemas.BifrostResponsesStreamResponse{
			Type:        schemas.ResponsesStreamResponseTypeOutputItemAdded,
			OutputIndex: schemas.Ptr(1),
			Item: &schemas.ResponsesMessage{
				ID:    schemas.Ptr("msg_2"),
				Type:  schemas.Ptr(schemas.ResponsesMessageTypeMessage),
				Role:  schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
				Phase: schemas.Ptr("final_answer"),
			},
		}
		events := []*schemas.BifrostResponsesStreamResponse{
			commentaryAdded,
			deltaEvent(0, "msg_1", "Hello", "Hello", -0.1),
			finalAdded,
			deltaEvent(1, "msg_2", "Hell", "Hell", -0.3),
			{Type: schemas.ResponsesStreamResponseTypeCompleted},
		}
		var tokens []string
		var text string
		runner := wrapConvertedStreamPostHookRunner(func(_ *schemas.BifrostContext, result *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
			if result != nil && result.ChatResponse != nil {
				for _, choice := range result.ChatResponse.Choices {
					if choice.ChatStreamResponseChoice != nil && choice.Delta != nil && choice.Delta.Content != nil {
						text += *choice.Delta.Content
					}
					if choice.LogProbs != nil {
						for _, lp := range choice.LogProbs.Content {
							tokens = append(tokens, lp.Token)
						}
					}
				}
			}
			return result, bifrostErr
		}, schemas.ResponsesRequest)
		ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
		for _, event := range events {
			runner(ctx, &schemas.BifrostResponse{ResponsesStreamResponse: event}, nil)
		}
		assert.Equal(t, "Hello", text)
		assert.Equal(t, []string{"Hello"}, tokens)
	})

	// A final_answer that starts with the whole commentary is a full repeat even
	// when it continues past that text. The held commentary and its logprobs are
	// dropped, and the final text gathered so far is written once on the chunk
	// that passes the end of the commentary. Later final deltas stream live.
	t.Run("final_answer that continues past the commentary is sent once", func(t *testing.T) {
		finalAdded := &schemas.BifrostResponsesStreamResponse{
			Type:        schemas.ResponsesStreamResponseTypeOutputItemAdded,
			OutputIndex: schemas.Ptr(1),
			Item: &schemas.ResponsesMessage{
				ID:    schemas.Ptr("msg_2"),
				Type:  schemas.Ptr(schemas.ResponsesMessageTypeMessage),
				Role:  schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
				Phase: schemas.Ptr("final_answer"),
			},
		}
		tests := []struct {
			name       string
			deltas     []string
			wantPieces []string
			wantTokens []string
		}{
			{
				name:       "deltas split after the commentary",
				deltas:     []string{"Hello", " world"},
				wantPieces: []string{"Hello world"},
				wantTokens: []string{"Hello", " world"},
			},
			{
				name:       "one delta longer than the commentary",
				deltas:     []string{"Hello world"},
				wantPieces: []string{"Hello world"},
				wantTokens: []string{"Hello world"},
			},
			{
				name:       "delta boundary inside the commentary",
				deltas:     []string{"He", "llo wor", "ld"},
				wantPieces: []string{"Hello wor", "ld"},
				wantTokens: []string{"He", "llo wor", "ld"},
			},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				events := []*schemas.BifrostResponsesStreamResponse{
					commentaryAdded,
					deltaEvent(0, "msg_1", "Hello", "commentary", -0.1),
					finalAdded,
				}
				for i, delta := range tt.deltas {
					events = append(events, deltaEvent(1, "msg_2", delta, delta, -0.4-float64(i)*0.1))
				}
				events = append(events, &schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeCompleted})

				var pieces []string
				var tokens []string
				runner := wrapConvertedStreamPostHookRunner(func(_ *schemas.BifrostContext, result *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
					if result != nil && result.ChatResponse != nil {
						for _, choice := range result.ChatResponse.Choices {
							if choice.ChatStreamResponseChoice != nil && choice.Delta != nil && choice.Delta.Content != nil {
								pieces = append(pieces, *choice.Delta.Content)
							}
							if choice.LogProbs != nil {
								for _, lp := range choice.LogProbs.Content {
									tokens = append(tokens, lp.Token)
								}
							}
						}
					}
					return result, bifrostErr
				}, schemas.ResponsesRequest)
				ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
				for _, event := range events {
					runner(ctx, &schemas.BifrostResponse{ResponsesStreamResponse: event}, nil)
				}
				assert.Equal(t, "Hello world", strings.Join(pieces, ""), "chat stream content")
				assert.Equal(t, tt.wantPieces, pieces, "final text is written once, then live")
				assert.Equal(t, tt.wantTokens, tokens, "commentary logprobs are dropped")
			})
		}
	})
}

// pooledHoldStream builds a Responses stream with one phase message per text,
// each text in deltas of up to size bytes with one logprob per delta.
func pooledHoldStream(size int, items ...struct{ phase, text string }) []*schemas.BifrostResponsesStreamResponse {
	var events []*schemas.BifrostResponsesStreamResponse
	for i, item := range items {
		id := "msg_" + strconv.Itoa(i)
		msg := &schemas.ResponsesMessage{
			ID:    schemas.Ptr(id),
			Type:  schemas.Ptr(schemas.ResponsesMessageTypeMessage),
			Role:  schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
			Phase: schemas.Ptr(item.phase),
		}
		events = append(events, &schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeOutputItemAdded, OutputIndex: schemas.Ptr(i), Item: msg})
		for rest := item.text; rest != ""; {
			n := min(size, len(rest))
			piece := rest[:n]
			rest = rest[n:]
			events = append(events, &schemas.BifrostResponsesStreamResponse{
				Type: schemas.ResponsesStreamResponseTypeOutputTextDelta, OutputIndex: schemas.Ptr(i), ItemID: schemas.Ptr(id), Delta: schemas.Ptr(piece),
				LogProbs: []schemas.ResponsesOutputMessageContentTextLogProb{{Token: piece, LogProb: -0.5, Bytes: []int{int(piece[0])}}},
			})
		}
		events = append(events, &schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeOutputItemDone, OutputIndex: schemas.Ptr(i), Item: msg})
	}
	return append(events, &schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeCompleted})
}

// runPooledHoldStream runs events through one converted stream and returns the
// chat chunks the post-hook saw.
func runPooledHoldStream(events []*schemas.BifrostResponsesStreamResponse) []*schemas.BifrostChatResponse {
	var chunks []*schemas.BifrostChatResponse
	runner := wrapConvertedStreamPostHookRunner(func(_ *schemas.BifrostContext, result *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
		if result != nil && result.ChatResponse != nil {
			chunks = append(chunks, result.ChatResponse)
		}
		return result, bifrostErr
	}, schemas.ResponsesRequest)
	ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
	for _, event := range events {
		runner(ctx, &schemas.BifrostResponse{ResponsesStreamResponse: event}, nil)
	}
	return chunks
}

// pooledHoldOutput joins the content and the logprob tokens of chunks.
func pooledHoldOutput(chunks []*schemas.BifrostChatResponse) (string, string) {
	var text, tokens strings.Builder
	for _, chunk := range chunks {
		for _, choice := range chunk.Choices {
			if choice.ChatStreamResponseChoice != nil && choice.Delta != nil && choice.Delta.Content != nil {
				text.WriteString(*choice.Delta.Content)
			}
			if choice.LogProbs != nil {
				for _, lp := range choice.LogProbs.Content {
					tokens.WriteString(lp.Token)
				}
			}
		}
	}
	return text.String(), tokens.String()
}

// Commentary holds come from a pool. A chunk must never share memory with a
// hold that went back to it, so text and logprobs written by a settled hold stay
// as they were while later streams reuse pooled holds, and streams running at
// the same time never see each other's text.
func TestCommentaryHoldPoolReuse(t *testing.T) {
	type item = struct{ phase, text string }
	scenarios := func(a, b string) map[string][]*schemas.BifrostResponsesStreamResponse {
		size := max(3, len(a)/64) // a few dozen deltas per text
		return map[string][]*schemas.BifrostResponsesStreamResponse{
			"repeat":   pooledHoldStream(size, item{"commentary", a}, item{"final_answer", a}),
			"continue": pooledHoldStream(size, item{"commentary", a}, item{"final_answer", a + b}),
			"diverge":  pooledHoldStream(size, item{"commentary", a}, item{"final_answer", b}),
			"prefix":   pooledHoldStream(size, item{"commentary", a + b}, item{"final_answer", a}),
			"end":      pooledHoldStream(size, item{"commentary", a}),
		}
	}
	want := func(name, a, b string) string {
		switch name {
		case "continue":
			return a + b
		case "diverge":
			return a + b
		case "prefix":
			return a + b
		default:
			return a
		}
	}

	t.Run("settled chunks keep their text and logprobs", func(t *testing.T) {
		// A text past the pooling cap is copied too, and its buffer is dropped instead of pooled.
		long := strings.Repeat("long commentary ", maxPooledCommentaryTextBytes/8)
		for _, a := range []string{"Hello there", long} {
			first := map[string][]*schemas.BifrostChatResponse{}
			for name, events := range scenarios(a, " friend") {
				first[name] = runPooledHoldStream(events)
			}
			// Reuse pooled holds many times with other text of the same length, so
			// a buffer shared with an earlier chunk would be overwritten.
			for i := 0; i < 50; i++ {
				for _, events := range scenarios(strings.Repeat("X", len(a)), "YYYYYYY") {
					runPooledHoldStream(events)
				}
			}
			for name, chunks := range first {
				text, tokens := pooledHoldOutput(chunks)
				assert.Equal(t, want(name, a, " friend"), text, name)
				assert.Equal(t, text, tokens, name+": logprob tokens follow the text")
			}
		}
	})

	t.Run("concurrent streams do not share holds", func(t *testing.T) {
		var wg sync.WaitGroup
		for g := 0; g < 16; g++ {
			wg.Add(1)
			go func(g int) {
				defer wg.Done()
				a := strings.Repeat(string(rune('a'+g)), 40+g)
				b := strings.Repeat(string(rune('A'+g)), 7+g)
				for i := 0; i < 20; i++ {
					for name, events := range scenarios(a, b) {
						text, tokens := pooledHoldOutput(runPooledHoldStream(events))
						assert.Equal(t, want(name, a, b), text, name)
						assert.Equal(t, text, tokens, name)
					}
				}
			}(g)
		}
		wg.Wait()
	})

	// A stream that ends without settling the hold (an error, a cancel, a
	// timeout, or a clean last chunk that is not response.completed) releases it,
	// so a later delta of the same item is not held anymore. The error drops the
	// held text; the clean last chunk carries it.
	t.Run("a stream end that does not settle the hold releases it", func(t *testing.T) {
		events := pooledHoldStream(5, item{"commentary", "Hello"})
		added, delta := events[0], events[1]
		for _, end := range []string{"error", "final chunk"} {
			t.Run(end, func(t *testing.T) {
				var pieces []string
				runner := wrapConvertedStreamPostHookRunner(func(_ *schemas.BifrostContext, result *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
					if result != nil && result.ChatResponse != nil {
						text, _ := pooledHoldOutput([]*schemas.BifrostChatResponse{result.ChatResponse})
						pieces = append(pieces, text)
					}
					return result, bifrostErr
				}, schemas.ResponsesRequest)
				ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
				runner(ctx, &schemas.BifrostResponse{ResponsesStreamResponse: added}, nil)
				runner(ctx, &schemas.BifrostResponse{ResponsesStreamResponse: delta}, nil)
				if end == "error" {
					runner(ctx, nil, &schemas.BifrostError{Error: &schemas.ErrorField{Message: "Request cancelled: client disconnected"}})
				} else {
					ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
					runner(ctx, &schemas.BifrostResponse{ResponsesStreamResponse: &schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeContentPartDone, OutputIndex: schemas.Ptr(0), ItemID: schemas.Ptr("msg_0")}}, nil)
					ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, false)
				}
				runner(ctx, &schemas.BifrostResponse{ResponsesStreamResponse: delta}, nil)
				assert.Equal(t, "Hello", pieces[len(pieces)-1], "the delta after the release streams live")
				if end == "error" {
					assert.NotContains(t, pieces[:len(pieces)-1], "Hello", "an error drops the held text")
				} else {
					assert.Equal(t, "Hello", pieces[len(pieces)-2], "a clean last chunk carries the held text")
					assert.NotContains(t, pieces[:len(pieces)-2], "Hello", "the held text was not written before the end")
				}
			})
		}
	})
}

// benchChatStreamEvents builds a realistic Responses stream sequence for one
// message item per (phase, deltas) pair, terminated by response.completed.
func benchChatStreamEvents(items ...struct {
	phase  string
	deltas []string
}) []*schemas.BifrostResponsesStreamResponse {
	var events []*schemas.BifrostResponsesStreamResponse
	for i, item := range items {
		id := "msg_" + strconv.Itoa(i)
		msg := &schemas.ResponsesMessage{
			ID:   schemas.Ptr(id),
			Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
			Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
		}
		if item.phase != "" {
			msg.Phase = schemas.Ptr(item.phase)
		}
		events = append(events,
			&schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeOutputItemAdded, OutputIndex: schemas.Ptr(i), Item: msg},
			&schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeContentPartAdded, OutputIndex: schemas.Ptr(i), ItemID: schemas.Ptr(id)},
		)
		for _, delta := range item.deltas {
			events = append(events, &schemas.BifrostResponsesStreamResponse{
				Type: schemas.ResponsesStreamResponseTypeOutputTextDelta, OutputIndex: schemas.Ptr(i), ItemID: schemas.Ptr(id), Delta: schemas.Ptr(delta),
			})
		}
		events = append(events,
			&schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeOutputTextDone, OutputIndex: schemas.Ptr(i), ItemID: schemas.Ptr(id)},
			&schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeContentPartDone, OutputIndex: schemas.Ptr(i), ItemID: schemas.Ptr(id)},
			&schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeOutputItemDone, OutputIndex: schemas.Ptr(i), Item: msg},
		)
	}
	return append(events, &schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeCompleted})
}

func benchmarkConvertResponsesStreamToChat(b *testing.B, events []*schemas.BifrostResponsesStreamResponse) {
	ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
	responses := make([]*schemas.BifrostResponse, len(events))
	for i, event := range events {
		responses[i] = &schemas.BifrostResponse{ResponsesStreamResponse: event}
	}
	noop := func(_ *schemas.BifrostContext, result *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
		return result, bifrostErr
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		runner := wrapConvertedStreamPostHookRunner(noop, schemas.ResponsesRequest)
		for _, resp := range responses {
			runner(ctx, resp, nil)
		}
	}
}

func BenchmarkConvertResponsesStreamToChatNoCommentary(b *testing.B) {
	benchmarkConvertResponsesStreamToChat(b, benchChatStreamEvents(struct {
		phase  string
		deltas []string
	}{"", []string{"Hello", " world", ", how", " are", " you?"}}))
}

func BenchmarkConvertResponsesStreamToChatCommentaryFinalAnswer(b *testing.B) {
	benchmarkConvertResponsesStreamToChat(b, benchChatStreamEvents(
		struct {
			phase  string
			deltas []string
		}{"commentary", []string{"Hello", " world"}},
		struct {
			phase  string
			deltas []string
		}{"final_answer", []string{"Hello", " world"}},
	))
}

func BenchmarkConvertResponsesStreamToChatFinalAnswerOnly(b *testing.B) {
	benchmarkConvertResponsesStreamToChat(b, benchChatStreamEvents(struct {
		phase  string
		deltas []string
	}{"final_answer", []string{"The", " answer", " is", " 4."}}))
}

// Withheld commentary text, and a final_answer prefix still being compared with
// it, count as first-token output for the converted-stream startup check. The
// text stays off the chunk until the comparison releases it. Startup events
// that carry no text stay metadata, so a stream that never produces text still
// misses its deadline.
func TestHeldCommentaryCountsAsFirstTokenOutput(t *testing.T) {
	upstream := &schemas.BifrostResponsesResponse{ID: schemas.Ptr("resp_held"), Model: "gpt-test", CreatedAt: 1760000000}
	commentaryItem := &schemas.ResponsesMessage{
		ID:    schemas.Ptr("msg_1"),
		Type:  schemas.Ptr(schemas.ResponsesMessageTypeMessage),
		Role:  schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
		Phase: schemas.Ptr("commentary"),
	}
	finalItem := &schemas.ResponsesMessage{
		ID:    schemas.Ptr("msg_2"),
		Type:  schemas.Ptr(schemas.ResponsesMessageTypeMessage),
		Role:  schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
		Phase: schemas.Ptr("final_answer"),
	}
	commentaryDelta := &schemas.BifrostResponsesStreamResponse{
		Type:        schemas.ResponsesStreamResponseTypeOutputTextDelta,
		OutputIndex: schemas.Ptr(0),
		ItemID:      schemas.Ptr("msg_1"),
		Delta:       schemas.Ptr("Hello"),
		LogProbs: []schemas.ResponsesOutputMessageContentTextLogProb{
			{Token: "Hello", LogProb: -0.2, Bytes: []int{'H'}},
		},
	}
	startup := []*schemas.BifrostResponsesStreamResponse{
		{Type: schemas.ResponsesStreamResponseTypeCreated, Response: upstream},
		{Type: schemas.ResponsesStreamResponseTypeInProgress, Response: upstream},
		{Type: schemas.ResponsesStreamResponseTypeOutputItemAdded, OutputIndex: schemas.Ptr(0), Item: commentaryItem},
		{Type: schemas.ResponsesStreamResponseTypeContentPartAdded, OutputIndex: schemas.Ptr(0), ItemID: schemas.Ptr("msg_1")},
	}

	convert := func(t *testing.T, events []*schemas.BifrostResponsesStreamResponse) []*schemas.BifrostChatResponse {
		t.Helper()
		var got []*schemas.BifrostChatResponse
		runner := wrapConvertedStreamPostHookRunner(func(_ *schemas.BifrostContext, result *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
			require.NotNil(t, result)
			require.NotNil(t, result.ChatResponse)
			got = append(got, result.ChatResponse)
			return result, bifrostErr
		}, schemas.ResponsesRequest)
		ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
		for _, event := range events {
			runner(ctx, &schemas.BifrostResponse{ResponsesStreamResponse: event}, nil)
		}
		return got
	}
	assertWithheld := func(t *testing.T, chunk *schemas.BifrostChatResponse, hidden string) {
		t.Helper()
		chunkForCheck := &schemas.BifrostStreamChunk{BifrostChatResponse: chunk}
		assert.False(t, azure.IsStreamPreamble(chunkForCheck), "withheld text must count as first-token output")
		require.NotEmpty(t, chunk.Choices)
		choice := chunk.Choices[0]
		if choice.ChatStreamResponseChoice != nil && choice.Delta != nil && choice.Delta.Content != nil {
			t.Fatalf("withheld text leaked onto the chunk: %q", *choice.Delta.Content)
		}
		assert.Nil(t, choice.LogProbs, "withheld logprobs must stay off the chunk")
		encoded, err := sonic.Marshal(chunk)
		require.NoError(t, err)
		assert.NotContains(t, string(encoded), hidden, "withheld text must not be serialized")
		withoutMark := *chunk
		withoutMark.ExtraParams = nil
		plain, err := sonic.Marshal(&withoutMark)
		require.NoError(t, err)
		assert.Equal(t, string(plain), string(encoded), "the output mark must not be serialized")
	}

	t.Run("commentary delta is output while its text stays held", func(t *testing.T) {
		events := append(append([]*schemas.BifrostResponsesStreamResponse{}, startup...), commentaryDelta)
		got := convert(t, events)
		require.Len(t, got, len(events))
		for i, event := range startup {
			assert.True(t, azure.IsStreamPreamble(&schemas.BifrostStreamChunk{BifrostChatResponse: got[i]}),
				"startup event %s must stay metadata", event.Type)
		}
		assertWithheld(t, got[len(startup)], "Hello")
	})

	t.Run("every held delta carries the same output mark map", func(t *testing.T) {
		second := *commentaryDelta
		second.Delta = schemas.Ptr(" world")
		events := append(append([]*schemas.BifrostResponsesStreamResponse{}, startup...), commentaryDelta, &second)
		got := convert(t, events)
		require.Len(t, got, len(events))
		first := got[len(startup)]
		assert.Equal(t, true, first.ExtraParams[heldStreamOutputParam], "first held delta must carry the output mark")
		assert.False(t, azure.IsStreamPreamble(&schemas.BifrostStreamChunk{BifrostChatResponse: first}))
		mark := first.ExtraParams
		for _, chunk := range got[len(startup)+1:] {
			assert.Equal(t, true, chunk.ExtraParams[heldStreamOutputParam], "every held delta must carry the output mark, so skipping an earlier chunk with SkipStream leaves the stream marked")
			assert.False(t, azure.IsStreamPreamble(&schemas.BifrostStreamChunk{BifrostChatResponse: chunk}))
			assert.Equal(t, reflect.ValueOf(mark).Pointer(), reflect.ValueOf(chunk.ExtraParams).Pointer(), "every held delta must share the stream's single mark map")
		}
	})

	t.Run("matching final_answer prefix is output while its text stays held", func(t *testing.T) {
		events := append(append([]*schemas.BifrostResponsesStreamResponse{}, startup...),
			commentaryDelta,
			&schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeOutputItemAdded, OutputIndex: schemas.Ptr(1), Item: finalItem},
			&schemas.BifrostResponsesStreamResponse{
				Type:        schemas.ResponsesStreamResponseTypeOutputTextDelta,
				OutputIndex: schemas.Ptr(1),
				ItemID:      schemas.Ptr("msg_2"),
				Delta:       schemas.Ptr("Hel"),
				LogProbs: []schemas.ResponsesOutputMessageContentTextLogProb{
					{Token: "Hel", LogProb: -0.4, Bytes: []int{'H'}},
				},
			},
		)
		got := convert(t, events)
		require.Len(t, got, len(events))
		// The held commentary delta and the held final_answer prefix delta carry
		// the stream's shared mark map.
		assertWithheld(t, got[len(startup)], "Hello")
		last := got[len(events)-1]
		assert.Equal(t, true, last.ExtraParams[heldStreamOutputParam])
		assert.False(t, azure.IsStreamPreamble(&schemas.BifrostStreamChunk{BifrostChatResponse: last}))
		assert.Equal(t, reflect.ValueOf(got[len(startup)].ExtraParams).Pointer(), reflect.ValueOf(last.ExtraParams).Pointer(), "the final_answer prefix delta must share the commentary delta's mark map")
		require.NotEmpty(t, last.Choices)
		if c := last.Choices[0]; c.ChatStreamResponseChoice != nil && c.ChatStreamResponseChoice.Delta != nil && c.ChatStreamResponseChoice.Delta.Content != nil {
			t.Fatalf("withheld final text leaked onto the chunk: %q", *c.ChatStreamResponseChoice.Delta.Content)
		}
		assert.Nil(t, last.Choices[0].LogProbs, "withheld final logprobs must stay off the chunk")
		// The commentary that opened the comparison is still held, not sent ahead of the prefix.
		for _, chunk := range got {
			for _, choice := range chunk.Choices {
				if choice.ChatStreamResponseChoice != nil && choice.Delta != nil && choice.Delta.Content != nil {
					t.Fatalf("comparison released text early: %q", *choice.Delta.Content)
				}
			}
		}
	})

	t.Run("deadline disarms on withheld commentary without releasing it", func(t *testing.T) {
		// Runs in a synctest bubble: the bubble's fake clock only advances once every
		// goroutine is blocked, and the preamble check consumes the ready delta before
		// that, so the 300ms deadline cannot fire first however the test goroutine is
		// scheduled.
		synctest.Test(t, func(t *testing.T) {
			events := append(append([]*schemas.BifrostResponsesStreamResponse{}, startup...), commentaryDelta)
			chunks := convert(t, events)
			err := checkConvertedChunks(t, chunks, 300*time.Millisecond)
			if err != nil {
				t.Fatalf("withheld commentary must disarm the first-token deadline, got %v", err)
			}
		})
	})

	t.Run("startup events alone still miss the deadline", func(t *testing.T) {
		// Same bubble as the success subtest: the check blocks on the source
		// channel, so the fake clock reaches the cutoff and the deadline fires.
		synctest.Test(t, func(t *testing.T) {
			chunks := convert(t, startup)
			err := checkConvertedChunks(t, chunks, 200*time.Millisecond)
			if err == nil || err.Error == nil || err.Error.Code == nil || *err.Error.Code != schemas.FirstTokenTimeoutErrorCode {
				t.Fatalf("startup metadata must leave the deadline armed, got %v", err)
			}
		})
	})

	t.Run("stream end still flushes the held commentary", func(t *testing.T) {
		events := append(append([]*schemas.BifrostResponsesStreamResponse{}, startup...),
			commentaryDelta,
			&schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeCompleted, Response: upstream},
		)
		got := convert(t, events)
		var text string
		for _, chunk := range got {
			for _, choice := range chunk.Choices {
				if choice.ChatStreamResponseChoice != nil && choice.Delta != nil && choice.Delta.Content != nil {
					text += *choice.Delta.Content
				}
			}
		}
		assert.Equal(t, "Hello", text)
	})

	// A failed turn drops held commentary: the client gets the error, and text
	// that was waiting on the next item is not sent ahead of it. Responses
	// failures arrive as errors named after their event ("response.failed",
	// "error"), and a truncated body as an error without one.
	for _, eventType := range []string{"response.failed", "error", ""} {
		t.Run("error does not flush held commentary "+eventType, func(t *testing.T) {
			var released string
			runner := wrapConvertedStreamPostHookRunner(func(_ *schemas.BifrostContext, result *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
				if result != nil && result.ChatResponse != nil {
					for _, choice := range result.ChatResponse.Choices {
						if choice.ChatStreamResponseChoice != nil && choice.Delta != nil && choice.Delta.Content != nil {
							released += *choice.Delta.Content
						}
					}
				}
				return result, bifrostErr
			}, schemas.ResponsesRequest)
			ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
			for _, event := range append(append([]*schemas.BifrostResponsesStreamResponse{}, startup...), commentaryDelta) {
				runner(ctx, &schemas.BifrostResponse{ResponsesStreamResponse: event}, nil)
			}
			streamErr := &schemas.BifrostError{Error: &schemas.ErrorField{Message: "truncated"}}
			if eventType != "" {
				streamErr.Type = schemas.Ptr(eventType)
			}
			ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
			runner(ctx, nil, streamErr)
			assert.Empty(t, released, "an error must drop held commentary")
			// Nothing is held anymore, so a clean close that follows sends nothing.
			sent := make(chan *schemas.BifrostStreamChunk, 1)
			providerUtils.SendHeldStreamOutput(ctx, runner, sent, nil, 0)
			assert.Empty(t, sent, "no held text is left to send after an error")
		})
	}
}

// A Responses body that ends on [DONE] without a terminal event calls no
// post-hook, so the converter would never write text it is holding. The
// provider sends one last chunk through the post-hooks instead (see
// providerUtils.SendHeldStreamOutput), and the converter writes the held text
// on it. A stream that holds nothing gets no extra chunk.
func TestConvertedStreamCleanDoneWritesHeldCommentary(t *testing.T) {
	commentaryItem := &schemas.ResponsesMessage{
		ID:    schemas.Ptr("msg_1"),
		Type:  schemas.Ptr(schemas.ResponsesMessageTypeMessage),
		Role:  schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
		Phase: schemas.Ptr("commentary"),
	}
	finalItem := &schemas.ResponsesMessage{
		ID:    schemas.Ptr("msg_2"),
		Type:  schemas.Ptr(schemas.ResponsesMessageTypeMessage),
		Role:  schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
		Phase: schemas.Ptr("final_answer"),
	}
	commentary := []*schemas.BifrostResponsesStreamResponse{
		{Type: schemas.ResponsesStreamResponseTypeOutputItemAdded, OutputIndex: schemas.Ptr(0), Item: commentaryItem},
		{
			Type: schemas.ResponsesStreamResponseTypeOutputTextDelta, OutputIndex: schemas.Ptr(0), ItemID: schemas.Ptr("msg_1"), Delta: schemas.Ptr("Hello"),
			LogProbs: []schemas.ResponsesOutputMessageContentTextLogProb{{Token: "Hello", LogProb: -0.2, Bytes: []int{'H'}}},
		},
		{Type: schemas.ResponsesStreamResponseTypeOutputItemDone, OutputIndex: schemas.Ptr(0), Item: commentaryItem},
	}
	finalPrefix := []*schemas.BifrostResponsesStreamResponse{
		{Type: schemas.ResponsesStreamResponseTypeOutputItemAdded, OutputIndex: schemas.Ptr(1), Item: finalItem},
		{Type: schemas.ResponsesStreamResponseTypeOutputTextDelta, OutputIndex: schemas.Ptr(1), ItemID: schemas.Ptr("msg_2"), Delta: schemas.Ptr("Hel")},
	}

	run := func(t *testing.T, events []*schemas.BifrostResponsesStreamResponse) (text string, tokens []string, last *schemas.BifrostStreamChunk) {
		t.Helper()
		runner := wrapConvertedStreamPostHookRunner(func(_ *schemas.BifrostContext, result *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
			if result != nil && result.ChatResponse != nil {
				for _, choice := range result.ChatResponse.Choices {
					if choice.ChatStreamResponseChoice != nil && choice.Delta != nil && choice.Delta.Content != nil {
						text += *choice.Delta.Content
					}
					if choice.LogProbs != nil {
						for _, lp := range choice.LogProbs.Content {
							tokens = append(tokens, lp.Token)
						}
					}
				}
			}
			return result, bifrostErr
		}, schemas.ResponsesRequest)
		ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
		for _, event := range events {
			runner(ctx, &schemas.BifrostResponse{ResponsesStreamResponse: event}, nil)
		}
		sent := make(chan *schemas.BifrostStreamChunk, 1)
		providerUtils.SendHeldStreamOutput(ctx, runner, sent, nil, 250*time.Millisecond)
		close(sent)
		last = <-sent
		if last != nil {
			assert.True(t, IsFinalChunk(ctx), "the chunk sent on a clean close is the stream's final chunk")
		}
		return text, tokens, last
	}

	t.Run("held commentary is written on the closing chunk", func(t *testing.T) {
		text, tokens, last := run(t, commentary)
		require.NotNil(t, last, "a stream holding text gets one closing chunk")
		require.NotNil(t, last.BifrostChatResponse)
		assert.Equal(t, "Hello", text)
		assert.Equal(t, []string{"Hello"}, tokens, "the held logprobs go out with the text")
		assert.Equal(t, int64(250), last.BifrostChatResponse.ExtraFields.Latency, "the closing chunk carries the elapsed stream latency")
	})

	t.Run("a final_answer still matching the commentary releases the commentary", func(t *testing.T) {
		text, _, last := run(t, append(append([]*schemas.BifrostResponsesStreamResponse{}, commentary...), finalPrefix...))
		require.NotNil(t, last)
		assert.Equal(t, "Hello", text, "a final_answer that ends as a proper prefix is not a repeat")
	})

	t.Run("a stream holding nothing gets no extra chunk", func(t *testing.T) {
		completed := append(append([]*schemas.BifrostResponsesStreamResponse{}, commentary...),
			&schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeOutputItemAdded, OutputIndex: schemas.Ptr(1), Item: &schemas.ResponsesMessage{
				ID: schemas.Ptr("fc_1"), Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
			}})
		text, _, last := run(t, completed)
		assert.Nil(t, last, "the hold settled on the function call, so the close adds nothing")
		assert.Equal(t, "Hello", text)
	})
}

// checkConvertedChunks runs the converted chat chunks through the same preamble
// check a stream attempt uses, and returns that check's error.
func checkConvertedChunks(t *testing.T, chunks []*schemas.BifrostChatResponse, deadline time.Duration) *schemas.BifrostError {
	t.Helper()
	source := make(chan *schemas.BifrostStreamChunk, len(chunks)+1)
	for _, chunk := range chunks {
		source <- &schemas.BifrostStreamChunk{BifrostChatResponse: chunk}
	}
	parent, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	abort := providerUtils.NewAttemptAbort(deadline)
	defer abort.Disarm()
	ctx := context.WithValue(parent, schemas.BifrostContextKeyStreamAttemptAbort, abort)
	stream, drainDone, err := providerUtils.CheckStreamPreambleForError(ctx, t.Name(), source, azure.IsStreamPreamble)
	close(source)
	if stream != nil {
		for chunk := range stream {
			if chunk == nil || chunk.BifrostChatResponse == nil {
				continue
			}
			for _, choice := range chunk.BifrostChatResponse.Choices {
				if choice.ChatStreamResponseChoice != nil && choice.Delta != nil && choice.Delta.Content != nil && *choice.Delta.Content != "" {
					t.Fatalf("first-token check forwarded withheld text %q", *choice.Delta.Content)
				}
			}
		}
	}
	select {
	case <-drainDone:
	case <-parent.Done():
		t.Fatal("preamble check did not finish")
	}
	return err
}
