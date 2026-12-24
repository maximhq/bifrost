package schemas

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestRedactSensitiveHeaders pins that captured request headers exported to
// observability backends have credential-bearing values replaced (keys kept),
// covering the identity-aware-proxy headers IsSensitiveHeader now matches.
func TestRedactSensitiveHeaders(t *testing.T) {
	in := map[string]string{
		"cf-access-jwt-assertion": "eyJ.jwt.sig",
		"x-amzn-oidc-data":        "eyJ.jwt.sig",
		"authorization":           "Bearer sk-ant",
		"x-api-key":               "sk-key",
		"x-app":                   "cli",
		"anthropic-beta":          "interleaved-thinking-2025-05-14",
	}
	out := RedactSensitiveHeaders(in)

	redacted := []string{"cf-access-jwt-assertion", "x-amzn-oidc-data", "authorization", "x-api-key"}
	for _, k := range redacted {
		if out[k] != RedactedAttrValue {
			t.Errorf("%q = %q, want %q", k, out[k], RedactedAttrValue)
		}
	}
	if out["x-app"] != "cli" {
		t.Errorf("x-app = %q, want it preserved", out["x-app"])
	}
	if out["anthropic-beta"] != "interleaved-thinking-2025-05-14" {
		t.Errorf("anthropic-beta = %q, want it preserved", out["anthropic-beta"])
	}
}

// Redacting a nil map must not panic and returns nil.
func TestRedactSensitiveHeaders_Nil(t *testing.T) {
	if got := RedactSensitiveHeaders(nil); got != nil {
		t.Errorf("got %v, want nil", got)
	}
}

// The virtual key travels in Bifrost's own x-bf-vk header, which no generic credential pattern
// names. It is a credential all the same and is redacted like Authorization, in any casing.
func TestRedactSensitiveHeaders_VirtualKeyHeader(t *testing.T) {
	for _, name := range []string{"x-bf-vk", "X-BF-VK", " x-bf-vk "} {
		if !IsSensitiveHeader(name) {
			t.Errorf("IsSensitiveHeader(%q) = false, want true", name)
		}
	}
	out := RedactSensitiveHeaders(map[string]string{"x-bf-vk": "sk-bf-secret", "x-bf-session-id": "sess-1"})
	if out["x-bf-vk"] != RedactedAttrValue {
		t.Errorf("x-bf-vk = %q, want %q", out["x-bf-vk"], RedactedAttrValue)
	}
	if out["x-bf-session-id"] != "sess-1" {
		t.Errorf("x-bf-session-id = %q, want it preserved", out["x-bf-session-id"])
	}
}

// Ocp-Apim-Subscription-Key carries an Azure AI Speech key or a virtual key, and no generic pattern names it.
func TestIsSensitiveHeader_AzureSpeechKeyHeader(t *testing.T) {
	for _, name := range []string{"ocp-apim-subscription-key", "Ocp-Apim-Subscription-Key"} {
		if !IsSensitiveHeader(name) {
			t.Errorf("IsSensitiveHeader(%q) = false, want true", name)
		}
	}
}

// BenchmarkIsSensitiveHeader measures the redaction check run on every captured header when a
// trace is exported, over a typical request's header names.
func BenchmarkIsSensitiveHeader(b *testing.B) {
	names := []string{"content-type", "user-agent", "accept", "authorization", "x-bf-vk", "x-request-id", "x-api-key", "x-stainless-os", "cookie", "traceparent"}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		for _, name := range names {
			_ = IsSensitiveHeader(name)
		}
	}
}

// Relay job validation and Relay Logs redaction share this check, so they agree on every name.
func TestIsCredentialQueryParam(t *testing.T) {
	for _, name := range []string{"api_key", "API-KEY", "apikey", "key", "token", "access_token", "refresh_token", "client_secret",
		"password", "pwd", "sig", "Signature", "X-Amz-Signature", "x-amz-credential", "X-Amz-Security-Token", "x-goog-api-key", " auth_token ",
		"subscription-key", "subscription_key", "x-functions-key"} {
		if !IsCredentialQueryParam(name) {
			t.Errorf("IsCredentialQueryParam(%q) = false, want true", name)
		}
	}
	// Generic words that status APIs use for ordinary values are not credentials.
	for _, name := range []string{"code", "auth", "id", "page", "q", "status", "job_id"} {
		if IsCredentialQueryParam(name) {
			t.Errorf("IsCredentialQueryParam(%q) = true, want false", name)
		}
	}
}

// TestHeaderPatternMatcher pins exact, prefix, "*" and nil behaviour of the compiled matcher,
// and that it agrees with MatchHeaderPattern on every pattern and name.
func TestHeaderPatternMatcher(t *testing.T) {
	compacted := NewHeaderPatternMatcher([]string{"x-team-a*", "x-b*", "x-team-*", "x-team-*", "y*", "x-bb*", "x-team-ab*"})
	if strings.Join(compacted.prefixes, ",") != "x-b,x-team-,y" {
		t.Fatalf("covered and duplicate prefixes must be dropped, got %v", compacted.prefixes)
	}
	if NewHeaderPatternMatcher(nil) != nil || NewHeaderPatternMatcher([]string{"", "  "}) != nil {
		t.Fatal("an empty pattern list must compile to nil")
	}
	var nilMatcher *HeaderPatternMatcher
	if nilMatcher.Matches("x") || nilMatcher.Names("x") || nilMatcher.MatchesAll() {
		t.Fatal("a nil matcher must match nothing")
	}
	patterns := []string{" X-Team-ID ", "x-org-*", "x-org-unit-*", "x-*", "anthropic-beta"}
	m := NewHeaderPatternMatcher(patterns)
	names := []string{"x-team-id", "x-org-unit", "x-anything", "anthropic-beta", "anthropic-version", "y-team-id", ""}
	for _, name := range names {
		want := false
		for _, p := range patterns {
			if MatchHeaderPattern(name, p) {
				want = true
			}
		}
		if got := m.Matches(name); got != want {
			t.Errorf("Matches(%q) = %v, want %v", name, got, want)
		}
	}
	if len(m.prefixes) != 1 || m.prefixes[0] != "x-" {
		t.Errorf("covered prefixes must be dropped, got %v", m.prefixes)
	}
	if !m.Names("x-team-id") || m.Names("x-org-unit") {
		t.Error("Names must report only exact entries")
	}
	star := NewHeaderPatternMatcher([]string{"*", "x-a"})
	if !star.MatchesAll() || !star.Matches("anything") || !star.Names("x-a") || star.Names("anything") {
		t.Error("a bare * matches every name and Names still reports only exact entries")
	}
}

// TestNormalizeHeaderPatterns pins trimming, lowercasing, dropping empties, the wildcard
// position rule, and that the input slice is never modified.
func TestNormalizeHeaderPatterns(t *testing.T) {
	if out, err := NormalizeHeaderPatterns(nil); out != nil || err != nil {
		t.Fatalf("nil input: got %v, %v", out, err)
	}
	in := []string{" X-A ", "", "x-b-*", "*"}
	out, err := NormalizeHeaderPatterns(in)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"x-a", "x-b-*", "*"}
	if len(out) != len(want) {
		t.Fatalf("got %v, want %v", out, want)
	}
	for i := range want {
		if out[i] != want[i] {
			t.Fatalf("got %v, want %v", out, want)
		}
	}
	if in[0] != " X-A " {
		t.Fatal("the input slice must not be modified")
	}
	if out, err := NormalizeHeaderPatterns([]string{""}); err != nil || out == nil || len(out) != 0 {
		t.Fatalf("all-empty input must return an empty non-nil slice, got %v, %v", out, err)
	}
	for _, bad := range []string{"x-*-a", "*x", "**"} {
		if _, err := NormalizeHeaderPatterns([]string{bad}); err == nil {
			t.Errorf("%q must be refused", bad)
		}
	}
}

// BenchmarkHeaderPatternMatcher measures one match against an exact entry, a prefix entry and
// a miss on a matcher with many prefixes.
func BenchmarkHeaderPatternMatcher(b *testing.B) {
	patterns := []string{"x-team-id", "anthropic-beta"}
	for i := 0; i < 32; i++ {
		patterns = append(patterns, "x-p"+string(rune('a'+i%26))+string(rune('a'+i/26))+"-*")
	}
	m := NewHeaderPatternMatcher(patterns)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = m.Matches("x-team-id")
		_ = m.Matches("x-pab-value")
		_ = m.Matches("content-type")
	}
}

// TestValidateForwardHeaderPatterns pins what a provider's forward_headers list accepts at write.
func TestValidateForwardHeaderPatterns(t *testing.T) {
	out, err := ValidateForwardHeaderPatterns([]string{"X-Team-ID", "x-team-id", "auth*", "x-org-*"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(out, ",") != "x-team-id,auth*,x-org-*" {
		t.Fatalf("got %v", out)
	}
	for _, bad := range []string{"*", "x-*-a", "x team", "x:team", "authorization", "Api-Key", "ocp-apim-subscription-key",
		"x-bf-vk", "x-bf-*", "cookie", "host", "x-api-key", "x-goog-api-key", "xi-api-key", "proxy-authorization",
		"content-length", "connection", "transfer-encoding", "content-type", "Content-Encoding", "accept-encoding", "accept", "te",
		"upgrade", "trailer", "expect", "range"} {
		if _, err := ValidateForwardHeaderPatterns([]string{bad}); err == nil {
			t.Errorf("%q must be refused", bad)
		}
	}
	if out, err := ValidateForwardHeaderPatterns(nil); out != nil || err != nil {
		t.Fatalf("nil list: %v %v", out, err)
	}
}

// TestForwardRefusesWebSocketOriginAndGatewayTokens pins the refused set that every forwarding
// layer reads (validation at write, capture and selection) for the names a client uses to
// authenticate to the gateway or to frame its own WebSocket: every sec-websocket-* name (the
// subprotocol can carry the client's gateway key), origin, and the gateway's own x-bifrost-*
// headers (temp and setup tokens). Exact names and prefixes that can only match refused names are
// refused at write; a broader prefix such as sec-* stays accepted and never forwards a refused name.
func TestForwardRefusesWebSocketOriginAndGatewayTokens(t *testing.T) {
	for _, name := range []string{"sec-websocket-protocol", "sec-websocket-key", "sec-websocket-version",
		"sec-websocket-extensions", "sec-websocket-accept", "origin", "x-bifrost-temp-token", "x-bifrost-setup-token",
		"x-bifrost-view-as", "a2a-notification-token", "x-amz-security-token"} {
		if !IsForwardRefusedHeader(name) {
			t.Errorf("IsForwardRefusedHeader(%q) = false, want true", name)
		}
	}
	for _, name := range []string{"sec-ch-ua", "sec-fetch-mode", "x-team-id", "original-request-id", "x-bifrostish"} {
		if IsForwardRefusedHeader(name) {
			t.Errorf("IsForwardRefusedHeader(%q) = true, want false", name)
		}
	}
	for _, bad := range []string{"sec-websocket-protocol", "Sec-WebSocket-Key", "origin", "sec-websocket-*",
		"sec-websocket-p*", "x-bifrost-temp-token", "x-bifrost-*", "A2A-Notification-Token", "X-Amz-Security-Token"} {
		if _, err := ValidateForwardHeaderPatterns([]string{bad}); err == nil {
			t.Errorf("%q must be refused at write", bad)
		}
	}
	out, err := ValidateForwardHeaderPatterns([]string{"sec-*", "sec-ch-ua", "orig*", "x-bif*"})
	if err != nil {
		t.Fatalf("broader prefixes and ordinary sec- names stay accepted: %v", err)
	}
	if strings.Join(out, ",") != "sec-*,sec-ch-ua,orig*,x-bif*" {
		t.Fatalf("got %v", out)
	}
}

// TestValidateForwardHeaderPatternsRefusesPaddedAndBlankEntries pins the one rule the config
// schemas, the Helm schema and the OpenAPI spec state: every forward_headers entry is a header
// name or prefix as written, so an entry with surrounding whitespace or an empty entry is refused
// at write instead of being trimmed or dropped. Case still normalizes, as header names do.
func TestValidateForwardHeaderPatternsRefusesPaddedAndBlankEntries(t *testing.T) {
	for _, list := range [][]string{{" x-team-id"}, {"x-team-id "}, {"\tx-team-*"}, {""}, {"   "}, {"x-team-id", ""}} {
		if got, err := ValidateForwardHeaderPatterns(list); err == nil {
			t.Errorf("ValidateForwardHeaderPatterns(%q) = %q, want an error", list, got)
		}
	}
	got, err := ValidateForwardHeaderPatterns([]string{"X-Team-Id", "x-tenant-*"})
	if err != nil || len(got) != 2 || got[0] != "x-team-id" || got[1] != "x-tenant-*" {
		t.Fatalf("ValidateForwardHeaderPatterns = %q, %v; want [x-team-id x-tenant-*]", got, err)
	}
}

// TestValidateForwardHeaderPatternsRefusesNonASCIINames pins that validation checks the raw
// bytes of each entry before folding case. strings.ToLower maps some non-ASCII runes onto ASCII
// letters (the Kelvin sign U+212A becomes "k", the dotted capital I U+0130 becomes "i" plus a
// combining dot), so a check after lowering would accept a name the config, Helm and OpenAPI
// schemas refuse with their ASCII token pattern.
func TestValidateForwardHeaderPatternsRefusesNonASCIINames(t *testing.T) {
	for _, bad := range []string{"x-team-\u212a", "\u212a-*", "x-\u0130d", "x-t\u00e9am", "x-team-\u212aey*"} {
		if got, err := ValidateForwardHeaderPatterns([]string{bad}); err == nil {
			t.Errorf("ValidateForwardHeaderPatterns(%q) = %q, want an error", bad, got)
		}
	}
	if got, err := ValidateForwardHeaderPatterns([]string{"X-Team-K", "x-k-*"}); err != nil || len(got) != 2 {
		t.Fatalf("ASCII entries: %q, %v", got, err)
	}
}

// TestPublishedSchemasRefuseEveryForwardRefusedHeader pins that every JSON schema that publishes
// forward_headers refuses each name and prefix the gateway refuses, in any letter case, so a name
// added to forwardRefusedHeaders cannot be left out of the schemas that validate config before
// the gateway sees it. Each schema's refused patterns are the ones under "not" in the
// forward_headers definition.
func TestPublishedSchemasRefuseEveryForwardRefusedHeader(t *testing.T) {
	samples := make([]string, 0, 2*(len(forwardRefusedHeaders)+len(forwardRefusedPrefixes)))
	for name := range forwardRefusedHeaders {
		samples = append(samples, name, strings.ToUpper(name))
	}
	for _, prefix := range forwardRefusedPrefixes {
		samples = append(samples, prefix+"team", strings.ToUpper(prefix)+"TEAM")
	}
	for _, file := range []string{
		"transports/config.schema.json",
		"docs/openapi/openapi.json",
		"docs/openapi/openapi-oss.json",
		"helm-charts/bifrost/values.schema.json",
	} {
		data, err := os.ReadFile(filepath.Join("..", "..", file))
		if err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		var doc any
		if err := json.Unmarshal(data, &doc); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		refused := forwardHeadersRefusedPatterns(t, doc, false, false)
		if len(refused) == 0 {
			t.Fatalf("%s: no refused patterns under forward_headers", file)
		}
		for _, name := range samples {
			matched := false
			for _, re := range refused {
				if re.MatchString(name) {
					matched = true
					break
				}
			}
			if !matched {
				t.Errorf("%s accepts %q in forward_headers, which the gateway refuses", file, name)
			}
		}
	}
}

// forwardHeadersRefusedPatterns walks a decoded JSON schema and compiles every "pattern" found
// under a "not" inside a forward_headers definition.
func forwardHeadersRefusedPatterns(t *testing.T, node any, inForward, inNot bool) []*regexp.Regexp {
	t.Helper()
	var out []*regexp.Regexp
	switch v := node.(type) {
	case map[string]any:
		for key, child := range v {
			switch {
			case key == "pattern" && inForward && inNot:
				if s, ok := child.(string); ok {
					out = append(out, regexp.MustCompile(s))
				}
			default:
				out = append(out, forwardHeadersRefusedPatterns(t, child, inForward || key == "forward_headers", inNot || (inForward && key == "not"))...)
			}
		}
	case []any:
		for _, child := range v {
			out = append(out, forwardHeadersRefusedPatterns(t, child, inForward, inNot)...)
		}
	}
	return out
}
