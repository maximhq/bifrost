package lib

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/valyala/fasthttp"
)

func TestHeaderMatchesPattern(t *testing.T) {
	tests := []struct {
		pattern    string
		headerName string
		want       bool
	}{
		// Exact match
		{"anthropic-beta", "anthropic-beta", true},
		{"anthropic-beta", "anthropic-alpha", false},

		// Case insensitive exact match
		{"Anthropic-Beta", "anthropic-beta", true},
		{"anthropic-beta", "Anthropic-Beta", true},

		// Star matches all
		{"*", "anything", true},
		{"*", "", true},

		// Prefix wildcard
		{"anthropic-*", "anthropic-beta", true},
		{"anthropic-*", "anthropic-version", true},
		{"anthropic-*", "anthropic-", true},
		{"anthropic-*", "openai-version", false},
		{"anthropic-*", "anthropic", false},

		// Case insensitive prefix wildcard
		{"Anthropic-*", "anthropic-beta", true},
		{"anthropic-*", "Anthropic-Beta", true},

		// No match
		{"foo", "bar", false},
		{"", "foo", false},

		// Pattern without wildcard doesn't prefix match
		{"anthropic-", "anthropic-beta", false},
	}

	for _, tt := range tests {
		t.Run(tt.pattern+"_"+tt.headerName, func(t *testing.T) {
			got := HeaderMatchesPattern(tt.pattern, tt.headerName)
			if got != tt.want {
				t.Errorf("HeaderMatchesPattern(%q, %q) = %v, want %v", tt.pattern, tt.headerName, got, tt.want)
			}
		})
	}
}

func TestNewHeaderMatcher_Nil(t *testing.T) {
	m := NewHeaderMatcher(nil)
	if m != nil {
		t.Fatal("expected nil matcher for nil config")
	}
	// nil matcher should allow everything
	if !m.ShouldAllow("anything") {
		t.Error("nil matcher should allow all headers")
	}
	if m.HasAllowlist() {
		t.Error("nil matcher should have no allowlist")
	}
}

func TestNewHeaderMatcher_Empty(t *testing.T) {
	m := NewHeaderMatcher(&configstoreTables.GlobalHeaderFilterConfig{})
	if m == nil {
		t.Fatal("expected non-nil matcher for empty config")
	}
	if m.HasAllowlist() {
		t.Error("empty config should have no allowlist")
	}
	if !m.ShouldAllow("anything") {
		t.Error("empty config should allow all headers")
	}
}

func TestHeaderMatcher_ExactAllowlist(t *testing.T) {
	m := NewHeaderMatcher(&configstoreTables.GlobalHeaderFilterConfig{
		Allowlist: []string{"anthropic-beta", "custom-id"},
	})
	if !m.ShouldAllow("anthropic-beta") {
		t.Error("should allow anthropic-beta")
	}
	if !m.ShouldAllow("custom-id") {
		t.Error("should allow custom-id")
	}
	if m.ShouldAllow("openai-version") {
		t.Error("should not allow openai-version")
	}
	// Case insensitive
	if !m.ShouldAllow("Anthropic-Beta") {
		t.Error("should allow Anthropic-Beta (case insensitive)")
	}
}

func TestHeaderMatcher_WildcardAllowlist(t *testing.T) {
	m := NewHeaderMatcher(&configstoreTables.GlobalHeaderFilterConfig{
		Allowlist: []string{"anthropic-*"},
	})
	if !m.ShouldAllow("anthropic-beta") {
		t.Error("should allow anthropic-beta")
	}
	if !m.ShouldAllow("anthropic-version") {
		t.Error("should allow anthropic-version")
	}
	if m.ShouldAllow("openai-version") {
		t.Error("should not allow openai-version")
	}
}

func TestHeaderMatcher_StarAllowlist(t *testing.T) {
	m := NewHeaderMatcher(&configstoreTables.GlobalHeaderFilterConfig{
		Allowlist: []string{"*"},
	})
	if !m.ShouldAllow("anything") {
		t.Error("* should allow anything")
	}
	if !m.ShouldAllow("") {
		t.Error("* should allow empty string")
	}
}

func TestHeaderMatcher_ExactDenylist(t *testing.T) {
	m := NewHeaderMatcher(&configstoreTables.GlobalHeaderFilterConfig{
		Denylist: []string{"secret-token"},
	})
	if m.ShouldAllow("secret-token") {
		t.Error("should deny secret-token")
	}
	if !m.ShouldAllow("public-key") {
		t.Error("should allow public-key")
	}
}

func TestHeaderMatcher_WildcardDenylist(t *testing.T) {
	m := NewHeaderMatcher(&configstoreTables.GlobalHeaderFilterConfig{
		Denylist: []string{"x-internal-*"},
	})
	if m.ShouldAllow("x-internal-id") {
		t.Error("should deny x-internal-id")
	}
	if m.ShouldAllow("x-internal-secret") {
		t.Error("should deny x-internal-secret")
	}
	if !m.ShouldAllow("x-external-id") {
		t.Error("should allow x-external-id")
	}
}

func TestHeaderMatcher_StarDenylist(t *testing.T) {
	m := NewHeaderMatcher(&configstoreTables.GlobalHeaderFilterConfig{
		Denylist: []string{"*"},
	})
	if m.ShouldAllow("anything") {
		t.Error("* denylist should deny everything")
	}
}

func TestHeaderMatcher_AllowlistWithDenylist(t *testing.T) {
	m := NewHeaderMatcher(&configstoreTables.GlobalHeaderFilterConfig{
		Allowlist: []string{"*"},
		Denylist:  []string{"x-internal-*"},
	})
	if !m.ShouldAllow("anthropic-beta") {
		t.Error("should allow anthropic-beta")
	}
	if m.ShouldAllow("x-internal-id") {
		t.Error("should deny x-internal-id (denylist overrides)")
	}
}

func TestHeaderMatcher_AllowlistPrefixWithDenylistExact(t *testing.T) {
	m := NewHeaderMatcher(&configstoreTables.GlobalHeaderFilterConfig{
		Allowlist: []string{"anthropic-*"},
		Denylist:  []string{"anthropic-dangerous"},
	})
	if !m.ShouldAllow("anthropic-beta") {
		t.Error("should allow anthropic-beta")
	}
	if m.ShouldAllow("anthropic-dangerous") {
		t.Error("should deny anthropic-dangerous")
	}
	if m.ShouldAllow("openai-version") {
		t.Error("should not allow openai-version (not in allowlist)")
	}
}

func TestHeaderMatcher_CaseInsensitive(t *testing.T) {
	m := NewHeaderMatcher(&configstoreTables.GlobalHeaderFilterConfig{
		Allowlist: []string{"Anthropic-*"},
		Denylist:  []string{"X-Internal-*"},
	})
	if !m.ShouldAllow("anthropic-beta") {
		t.Error("should allow anthropic-beta (case insensitive)")
	}
	if m.ShouldAllow("x-internal-id") {
		t.Error("should deny x-internal-id (case insensitive)")
	}
}

func TestHeaderMatcher_MatchesAllow(t *testing.T) {
	m := NewHeaderMatcher(&configstoreTables.GlobalHeaderFilterConfig{
		Allowlist: []string{"anthropic-*", "custom-id"},
	})
	if !m.MatchesAllow("anthropic-beta") {
		t.Error("should match anthropic-beta")
	}
	if !m.MatchesAllow("custom-id") {
		t.Error("should match custom-id")
	}
	if m.MatchesAllow("openai-version") {
		t.Error("should not match openai-version")
	}
}

func TestHeaderMatcher_MatchesDeny(t *testing.T) {
	m := NewHeaderMatcher(&configstoreTables.GlobalHeaderFilterConfig{
		Denylist: []string{"secret-*", "blocked"},
	})
	if !m.MatchesDeny("secret-token") {
		t.Error("should match secret-token")
	}
	if !m.MatchesDeny("blocked") {
		t.Error("should match blocked")
	}
	if m.MatchesDeny("allowed") {
		t.Error("should not match allowed")
	}
}

func TestHeaderMatcher_HasAllowlist(t *testing.T) {
	m := NewHeaderMatcher(&configstoreTables.GlobalHeaderFilterConfig{
		Allowlist: []string{"foo"},
	})
	if !m.HasAllowlist() {
		t.Error("should have allowlist")
	}

	m2 := NewHeaderMatcher(&configstoreTables.GlobalHeaderFilterConfig{
		Denylist: []string{"bar"},
	})
	if m2.HasAllowlist() {
		t.Error("should not have allowlist")
	}
}

func TestHeaderMatcher_NamesAllow(t *testing.T) {
	m := NewHeaderMatcher(&configstoreTables.GlobalHeaderFilterConfig{
		Allowlist: []string{"X-Exact", "x-prefix-*"},
	})
	if !m.NamesAllow("x-exact") {
		t.Error("should name x-exact")
	}
	if m.NamesAllow("x-prefix-one") {
		t.Error("a prefix entry should not name x-prefix-one")
	}
	star := NewHeaderMatcher(&configstoreTables.GlobalHeaderFilterConfig{Allowlist: []string{"*"}})
	if star.NamesAllow("x-exact") {
		t.Error("a * entry should not name x-exact")
	}
	var none *HeaderMatcher
	if none.NamesAllow("x-exact") {
		t.Error("a nil matcher should name nothing")
	}
}

// TestHeaderMatcher_ParityWithPatternRules pins that the compiled global matcher agrees with
// HeaderMatchesPattern for every allowlist and denylist shape, so building it on the shared
// core matcher keeps the global filter's semantics.
func TestHeaderMatcher_ParityWithPatternRules(t *testing.T) {
	lists := [][]string{nil, {}, {""}, {"x-a"}, {"X-A", "x-b-*"}, {"*"}, {"x-*", "x-b-*"}, {"anthropic-*", "*"}}
	names := []string{"x-a", "x-b-c", "x-c", "anthropic-beta", "content-type"}
	matches := func(list []string, name string) bool {
		for _, p := range list {
			if strings.TrimSpace(p) != "" && HeaderMatchesPattern(p, name) {
				return true
			}
		}
		return false
	}
	for _, allow := range lists {
		for _, deny := range lists {
			m := NewHeaderMatcher(&configstoreTables.GlobalHeaderFilterConfig{Allowlist: allow, Denylist: deny})
			for _, name := range names {
				hasAllow := len(nonEmpty(allow)) > 0
				want := (!hasAllow || matches(allow, name)) && !matches(deny, name)
				if got := m.ShouldAllow(name); got != want {
					t.Errorf("allow=%v deny=%v ShouldAllow(%q)=%v want %v", allow, deny, name, got, want)
				}
				if got := m.MatchesAllow(name); got != matches(allow, name) {
					t.Errorf("allow=%v MatchesAllow(%q)=%v", allow, name, got)
				}
				if got := m.MatchesDeny(name); got != matches(deny, name) {
					t.Errorf("deny=%v MatchesDeny(%q)=%v", deny, name, got)
				}
			}
			if m.HasAllowlist() != (len(nonEmpty(allow)) > 0) {
				t.Errorf("allow=%v HasAllowlist=%v", allow, m.HasAllowlist())
			}
		}
	}
}

// nonEmpty returns the entries of list that are not blank.
func nonEmpty(list []string) []string {
	var out []string
	for _, p := range list {
		if strings.TrimSpace(p) != "" {
			out = append(out, p)
		}
	}
	return out
}

// headerSeq yields name/value pairs in order, the shape fasthttp's Header.All returns.
func headerSeq(pairs ...string) iter.Seq2[[]byte, []byte] {
	raw := make([][]byte, len(pairs))
	for i, p := range pairs {
		raw[i] = []byte(p)
	}
	return func(yield func([]byte, []byte) bool) {
		for i := 0; i+1 < len(raw); i += 2 {
			if !yield(raw[i], raw[i+1]) {
				return
			}
		}
	}
}

// TestCaptureForwardCandidates pins what capture keeps: matched names with every value in order,
// never a refused name (even behind a wildcard), a globally denied name, a Connection-nominated
// name, or an MCP-named header that no list names exactly.
// TestForwardCaptureFinishLeavesUnchangedEntriesAlone pins that Connection nominations are
// applied without rebuilding the set: a nomination that names no candidate returns the captured
// set itself, and a real one keeps the surviving entries' value slices and exact-only marks.
func TestForwardCaptureFinishLeavesUnchangedEntriesAlone(t *testing.T) {
	m := NewProviderForwardMatcher([]string{"x-team-*", "x-hop", "x-mcp"})
	fc := newForwardCapture(m, nil, schemas.WhiteList{"x-mcp"})
	fc.observe("x-team-id", []byte("t1"))
	fc.observe("x-mcp", []byte("e"))
	fc.observe("connection", []byte("keep-alive, x-other"))
	captured := fc.candidates
	if got := fc.finish(); got != captured {
		t.Fatal("a nomination that names no candidate must return the captured set as is")
	}
	fc.observe("x-hop", []byte("h"))
	fc.observe("connection", []byte("X-Hop"))
	got := fc.finish()
	if strings.Join(got.Names(), ",") != "x-team-id,x-mcp" || !got.IsExactOnly("x-mcp") {
		t.Fatalf("names %v, exact-only kept %v", got.Names(), got.IsExactOnly("x-mcp"))
	}
	if &got.Values("x-team-id")[0] != &captured.Values("x-team-id")[0] {
		t.Fatal("a surviving entry must keep its value slice")
	}
}

func TestCaptureForwardCandidates(t *testing.T) {
	if CaptureForwardCandidates(nil, nil, nil, headerSeq("X-Team-Id", "t1")) != nil {
		t.Fatal("no capture matcher: nothing is captured")
	}
	m := NewProviderForwardMatcher([]string{"x-team-*", "auth*", "x-hop", "x-mcp-exact", "x-mcp-*", "x-denied"})
	global := NewHeaderMatcher(&configstoreTables.GlobalHeaderFilterConfig{Denylist: []string{"x-denied"}})
	c := CaptureForwardCandidates(m, global, schemas.WhiteList{"x-mcp-exact", "x-mcp-wild"}, headerSeq(
		"X-Team-Id", "t1",
		"Authorization", "Bearer client",
		"X-Team-Id", "t2",
		"Connection", "keep-alive, X-Hop",
		"X-Hop", "h",
		"X-Denied", "d",
		"X-Mcp-Exact", "e",
		"X-Mcp-Wild", "w",
		"X-Unlisted", "u",
	))
	if got := strings.Join(c.Names(), ","); got != "x-team-id,x-mcp-exact" {
		t.Fatalf("names %q", got)
	}
	if got := strings.Join(c.Values("x-team-id"), ","); got != "t1,t2" {
		t.Fatalf("values %q", got)
	}
	wild, err := schemas.NewForwardHeaderMatcher([]string{"x-mcp-*"}, schemas.OpenAI)
	if err != nil {
		t.Fatal(err)
	}
	if wild.Select(c).Has("x-mcp-exact") {
		t.Fatal("an MCP-named header is forwarded only by an exact entry")
	}
	if CaptureForwardCandidates(m, nil, nil, headerSeq("X-Unlisted", "u")) != nil {
		t.Fatal("no match: nil candidates")
	}
}

// TestCaptureNeverKeepsWebSocketOriginOrGatewayTokens pins that both capture walks (session
// ingresses through CaptureForwardCandidates, plain HTTP and integration routes through
// ConvertToBifrostContext) drop the WebSocket protocol headers, origin and gateway tokens under a
// broad prefix list, so a refused value never enters the context, while another sec- header is
// kept.
func TestCaptureNeverKeepsWebSocketOriginOrGatewayTokens(t *testing.T) {
	m := NewProviderForwardMatcher([]string{"sec-*", "orig*", "x-bif*"})
	pairs := []string{
		"Sec-WebSocket-Protocol", "openai-insecure-api-key.sk-bf-secret",
		"Sec-WebSocket-Key", "k",
		"Origin", "https://client.example",
		"X-Bifrost-Temp-Token", "tok",
		"Sec-Ch-Ua", "browser",
	}
	if got := strings.Join(CaptureForwardCandidates(m, nil, nil, headerSeq(pairs...)).Names(), ","); got != "sec-ch-ua" {
		t.Errorf("session capture kept %q, want only sec-ch-ua", got)
	}
	ctx := &fasthttp.RequestCtx{}
	for i := 0; i < len(pairs); i += 2 {
		ctx.Request.Header.Add(pairs[i], pairs[i+1])
	}
	bctx, cancel := ConvertToBifrostContext(ctx, forwardHandlerStore{forward: m})
	defer cancel()
	if got := strings.Join(bctx.ForwardCandidates().Names(), ","); got != "sec-ch-ua" {
		t.Errorf("HTTP capture kept %q, want only sec-ch-ua", got)
	}
}

// TestRebuildProviderForwardMatcher pins the capture matcher across add, update and remove, and
// that it is nil when no provider has a list.
func TestRebuildProviderForwardMatcher(t *testing.T) {
	c := &Config{Providers: map[schemas.ModelProvider]configstore.ProviderConfig{}}
	c.RebuildProviderForwardMatcher()
	if c.GetProviderForwardMatcher() != nil {
		t.Fatal("no list anywhere: nil matcher")
	}
	c.Providers["a"] = configstore.ProviderConfig{NetworkConfig: &schemas.NetworkConfig{ForwardHeaders: []string{"X-Team-Id"}}}
	c.Providers["b"] = configstore.ProviderConfig{NetworkConfig: &schemas.NetworkConfig{ForwardHeaders: []string{"*"}}}
	c.RebuildProviderForwardMatcher()
	if m := c.GetProviderForwardMatcher(); m == nil || !m.union.Matches("x-team-id") || m.union.MatchesAll() {
		t.Fatal("valid lists are compiled and an invalid one is skipped")
	}
	c.Providers["a"] = configstore.ProviderConfig{NetworkConfig: &schemas.NetworkConfig{ForwardHeaders: []string{"x-org-*"}}}
	c.RebuildProviderForwardMatcher()
	if m := c.GetProviderForwardMatcher(); m.union.Matches("x-team-id") || !m.union.Matches("x-org-unit") {
		t.Fatal("an update replaces the union")
	}
	delete(c.Providers, "a")
	c.RebuildProviderForwardMatcher()
	if c.GetProviderForwardMatcher() != nil {
		t.Fatal("removing the last list turns capture off")
	}
}

// BenchmarkCaptureForwardCandidates measures capture off, with no match, with a match, with many
// prefixes and with repeated values, over a typical set of request headers.
func BenchmarkCaptureForwardCandidates(b *testing.B) {
	base := []string{"Content-Type", "application/json", "Accept", "*/*", "User-Agent", "sdk/1.0",
		"Authorization", "Bearer sk-bf-x", "X-Request-Id", "r1", "Accept-Encoding", "gzip"}
	many := []string{"x-team-id"}
	for i := 0; i < 200; i++ {
		many = append(many, "x-p"+strconv.Itoa(i)+"-*")
	}
	cases := []struct {
		name    string
		m       *ProviderForwardMatcher
		headers []string
	}{
		{"off", nil, base},
		{"no_match", NewProviderForwardMatcher([]string{"x-team-id"}), base},
		{"match", NewProviderForwardMatcher([]string{"x-team-id"}), append(slices.Clone(base), "X-Team-Id", "t1")},
		{"many_prefixes", NewProviderForwardMatcher(many), append(slices.Clone(base), "X-Team-Id", "t1")},
		{"repeated_values", NewProviderForwardMatcher([]string{"x-team-id"}), append(slices.Clone(base), "X-Team-Id", "t1", "X-Team-Id", "t2", "X-Team-Id", "t3")},
	}
	for _, tc := range cases {
		seq := headerSeq(tc.headers...)
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				_ = CaptureForwardCandidates(tc.m, nil, nil, seq)
			}
		})
	}
}

// rebuildInUpdateAccount wraps the gateway account so that, once armed, the core update's config
// read first rebuilds the capture matcher (what a concurrent reload of another provider does in
// that window) and then fails, leaving the previous provider active.
type rebuildInUpdateAccount struct {
	schemas.Account
	config *Config
	armed  atomic.Bool
}

// GetConfigForProvider rebuilds the capture matcher and fails while armed.
func (a *rebuildInUpdateAccount) GetConfigForProvider(provider schemas.ModelProvider) (*schemas.ProviderConfig, error) {
	if a.armed.Load() {
		a.config.RebuildProviderForwardMatcher()
		return nil, errors.New("update refused")
	}
	return a.Account.GetConfigForProvider(provider)
}

// TestUpdateProviderConfigRebuildsCaptureAfterAFailedUpdate pins that when the core update fails
// and the provider config is rolled back, the capture matcher is rebuilt from the restored config,
// so a rebuild made while the failed update was in flight cannot leave it missing the patterns of
// the provider that is still active.
func TestUpdateProviderConfigRebuildsCaptureAfterAFailedUpdate(t *testing.T) {
	listed := configstore.ProviderConfig{
		Keys:          []schemas.Key{{ID: "k1", Name: "k1", Value: *schemas.NewSecretVar("sk-test"), Models: schemas.WhiteList{"*"}, Weight: 1}},
		NetworkConfig: &schemas.NetworkConfig{ForwardHeaders: []string{"x-team-id"}},
	}
	c := &Config{Providers: map[schemas.ModelProvider]configstore.ProviderConfig{schemas.OpenAI: listed}}
	account := &rebuildInUpdateAccount{Account: NewBaseAccount(c), config: c}
	client, err := bifrost.Init(context.Background(), schemas.BifrostConfig{Account: account, Logger: bifrost.NewDefaultLogger(schemas.LogLevelError)})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Shutdown()
	c.SetBifrostClient(client)
	c.RebuildProviderForwardMatcher()
	if m := c.GetProviderForwardMatcher(); m == nil || !m.union.Matches("x-team-id") {
		t.Fatal("the listed provider's pattern is captured before the update")
	}

	cleared := listed
	cleared.NetworkConfig = &schemas.NetworkConfig{}
	account.armed.Store(true)
	if err := c.UpdateProviderConfig(context.Background(), schemas.OpenAI, cleared); err == nil {
		t.Fatal("the update must fail when the core update fails")
	}
	account.armed.Store(false)
	if got := c.Providers[schemas.OpenAI].NetworkConfig.ForwardHeaders; len(got) != 1 || got[0] != "x-team-id" {
		t.Fatalf("the provider config is rolled back, got %v", got)
	}
	if m := c.GetProviderForwardMatcher(); m == nil || !m.union.Matches("x-team-id") {
		t.Fatal("after the rollback the capture matcher covers the still-active provider's list again")
	}
}

// captureAtPublishAccount wraps the gateway account and records, when the core update reads the
// provider config it is about to publish, whether the capture matcher already covers name. With
// during set, it first runs during once for the watched provider, so a test can interleave other
// work in the window before core publishes.
type captureAtPublishAccount struct {
	schemas.Account
	config   *Config
	name     string
	watched  schemas.ModelProvider // empty: every provider
	armed    atomic.Bool
	covered  atomic.Bool
	observed atomic.Int32 // armed reads recorded, so a test can tell a skipped check from an uncovered name
	during   func()
	once     sync.Once
}

// GetConfigForProvider records the capture matcher's coverage of name while armed.
func (a *captureAtPublishAccount) GetConfigForProvider(provider schemas.ModelProvider) (*schemas.ProviderConfig, error) {
	if a.armed.Load() && (a.watched == "" || provider == a.watched) {
		if a.during != nil {
			a.once.Do(a.during)
		}
		m := a.config.GetProviderForwardMatcher()
		a.covered.Store(m != nil && m.union.Matches(a.name))
		a.observed.Add(1)
	}
	return a.Account.GetConfigForProvider(provider)
}

// TestCaptureCoversEveryInFlightProviderUpdate pins that the capture matcher keeps the list of a
// generation still serving for as long as its update is in flight, whatever else rebuilds the
// matcher meanwhile: provider A removes its list, and while core is about to publish A, provider
// B is updated from start to finish. A's list must still be captured when A is published, and
// dropped once it has been.
func TestCaptureCoversEveryInFlightProviderUpdate(t *testing.T) {
	SetLogger(bifrost.NewDefaultLogger(schemas.LogLevelError))
	plain := configstore.ProviderConfig{
		Keys:          []schemas.Key{{ID: "k1", Name: "k1", Value: *schemas.NewSecretVar("sk-test"), Models: schemas.WhiteList{"*"}, Weight: 1}},
		NetworkConfig: &schemas.NetworkConfig{},
	}
	listedA, listedB := plain, plain
	listedA.NetworkConfig = &schemas.NetworkConfig{ForwardHeaders: []string{"x-team-id"}}
	listedB.NetworkConfig = &schemas.NetworkConfig{ForwardHeaders: []string{"x-org-id"}}
	c := &Config{Providers: map[schemas.ModelProvider]configstore.ProviderConfig{schemas.OpenAI: listedA, schemas.Anthropic: plain}}
	account := &captureAtPublishAccount{Account: NewBaseAccount(c), config: c, name: "x-team-id", watched: schemas.OpenAI}
	client, err := bifrost.Init(context.Background(), schemas.BifrostConfig{Account: account, Logger: bifrost.NewDefaultLogger(schemas.LogLevelError)})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Shutdown()
	c.SetBifrostClient(client)
	c.RebuildProviderForwardMatcher()

	var errB error
	account.during = func() {
		done := make(chan struct{})
		go func() {
			defer close(done)
			errB = c.UpdateProviderConfig(context.Background(), schemas.Anthropic, listedB)
		}()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("provider B's update did not finish while A's was in flight")
		}
	}
	account.armed.Store(true)
	if err := c.UpdateProviderConfig(context.Background(), schemas.OpenAI, plain); err != nil {
		t.Fatal(err)
	}
	account.armed.Store(false)
	if errB != nil {
		t.Fatal(errB)
	}
	if account.observed.Load() == 0 {
		t.Fatal("core never read A's config, so the check did not run")
	}
	if !account.covered.Load() {
		t.Error("B's update dropped A's serving list from capture before A's new generation was published")
	}
	m := c.GetProviderForwardMatcher()
	if m == nil || m.union.Matches("x-team-id") || !m.union.Matches("x-org-id") {
		t.Error("after both updates, capture covers B's list and no longer A's")
	}
}

// TestCaptureKeepsTheServingListWhenARebuildFollowsTheInventoryWrite pins that the serving list
// is held from the moment the new provider config becomes visible: a rebuild made at that exact
// point, before core has published the new generation, still covers the list being removed.
func TestCaptureKeepsTheServingListWhenARebuildFollowsTheInventoryWrite(t *testing.T) {
	SetLogger(bifrost.NewDefaultLogger(schemas.LogLevelError))
	plain := configstore.ProviderConfig{
		Keys:          []schemas.Key{{ID: "k1", Name: "k1", Value: *schemas.NewSecretVar("sk-test"), Models: schemas.WhiteList{"*"}, Weight: 1}},
		NetworkConfig: &schemas.NetworkConfig{},
	}
	listed := plain
	listed.NetworkConfig = &schemas.NetworkConfig{ForwardHeaders: []string{"x-team-id"}}
	c := &Config{Providers: map[schemas.ModelProvider]configstore.ProviderConfig{schemas.OpenAI: listed}}
	client, err := bifrost.Init(context.Background(), schemas.BifrostConfig{Account: NewBaseAccount(c), Logger: bifrost.NewDefaultLogger(schemas.LogLevelError)})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Shutdown()
	c.SetBifrostClient(client)
	c.RebuildProviderForwardMatcher()

	var covered, ran bool
	testHookProviderInventoryWritten = func() {
		ran = true
		c.RebuildProviderForwardMatcher() // what a concurrent reload of another provider does here
		m := c.GetProviderForwardMatcher()
		covered = m != nil && m.union.Matches("x-team-id")
	}
	t.Cleanup(func() { testHookProviderInventoryWritten = nil })
	if err := c.UpdateProviderConfig(context.Background(), schemas.OpenAI, plain); err != nil {
		t.Fatal(err)
	}
	if !ran {
		t.Fatal("the hook never ran")
	}
	if !covered {
		t.Error("a rebuild right after the inventory write dropped the serving list before core published the new generation")
	}
	if c.GetProviderForwardMatcher() != nil {
		t.Error("after the provider without a list is published, capture is off")
	}
}

// panicInUpdateAccount wraps the gateway account so that, once armed, the core update's config
// read panics.
type panicInUpdateAccount struct {
	schemas.Account
	armed atomic.Bool
}

// GetConfigForProvider panics while armed.
func (a *panicInUpdateAccount) GetConfigForProvider(provider schemas.ModelProvider) (*schemas.ProviderConfig, error) {
	if a.armed.Load() {
		panic("update exploded")
	}
	return a.Account.GetConfigForProvider(provider)
}

// TestUpdateProviderConfigCleansUpWhenTheCoreUpdatePanics pins that a panic in the core update
// rolls the provider config back, ends the serving-list hold, leaves the config lock free and
// re-raises the panic to the caller, instead of unlocking an unlocked mutex.
func TestUpdateProviderConfigCleansUpWhenTheCoreUpdatePanics(t *testing.T) {
	SetLogger(bifrost.NewDefaultLogger(schemas.LogLevelError))
	listed := configstore.ProviderConfig{
		Keys:          []schemas.Key{{ID: "k1", Name: "k1", Value: *schemas.NewSecretVar("sk-test"), Models: schemas.WhiteList{"*"}, Weight: 1}},
		NetworkConfig: &schemas.NetworkConfig{ForwardHeaders: []string{"x-team-id"}},
	}
	other := listed
	other.NetworkConfig = &schemas.NetworkConfig{ForwardHeaders: []string{"x-org-id"}}
	c := &Config{Providers: map[schemas.ModelProvider]configstore.ProviderConfig{schemas.OpenAI: listed}}
	account := &panicInUpdateAccount{Account: NewBaseAccount(c)}
	client, err := bifrost.Init(context.Background(), schemas.BifrostConfig{Account: account, Logger: bifrost.NewDefaultLogger(schemas.LogLevelError)})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Shutdown()
	c.SetBifrostClient(client)
	c.RebuildProviderForwardMatcher()

	account.armed.Store(true)
	func() {
		defer func() {
			if recover() == nil {
				t.Error("the core update's panic reaches the caller")
			}
		}()
		_ = c.UpdateProviderConfig(context.Background(), schemas.OpenAI, other)
	}()
	account.armed.Store(false)
	if !c.Mu.TryLock() {
		t.Fatal("the config lock is still held after the panic")
	}
	got := c.Providers[schemas.OpenAI].NetworkConfig.ForwardHeaders
	c.Mu.Unlock()
	if len(got) != 1 || got[0] != "x-team-id" {
		t.Fatalf("the provider config is rolled back, got %v", got)
	}
	m := c.GetProviderForwardMatcher()
	if m == nil || !m.union.Matches("x-team-id") || m.union.Matches("x-org-id") {
		t.Error("after the panic, capture covers only the serving list again")
	}
}

// firstReadAccount wraps the gateway account and, the first time the core update reads the
// watched provider's config while armed, runs during before answering. Later reads pass through.
type firstReadAccount struct {
	schemas.Account
	watched schemas.ModelProvider
	armed   atomic.Bool
	fired   atomic.Bool
	during  func()
	fail    bool          // refuse the first armed read after during
	later   chan struct{} // when set, later armed reads of the watched provider wait for it to close
}

// GetConfigForProvider runs during on the first armed read of the watched provider.
func (a *firstReadAccount) GetConfigForProvider(provider schemas.ModelProvider) (*schemas.ProviderConfig, error) {
	if a.armed.Load() && provider == a.watched && a.fired.CompareAndSwap(false, true) {
		a.during()
		if a.fail {
			return nil, errors.New("update refused")
		}
	} else if a.armed.Load() && provider == a.watched && a.later != nil {
		<-a.later
	}
	return a.Account.GetConfigForProvider(provider)
}

// TestSameProviderUpdatesKeepTheServingListUntilPublished pins that a second update of the same
// provider cannot change its inventory while the first is in flight: update A removes the list
// and fails in core, update B starts during A. B waits for A, A rolls back, and the list of the
// generation still serving stays captured throughout; B then applies on top of the restored state.
func TestSameProviderUpdatesKeepTheServingListUntilPublished(t *testing.T) {
	SetLogger(bifrost.NewDefaultLogger(schemas.LogLevelError))
	plain := configstore.ProviderConfig{
		Keys:          []schemas.Key{{ID: "k1", Name: "k1", Value: *schemas.NewSecretVar("sk-test"), Models: schemas.WhiteList{"*"}, Weight: 1}},
		NetworkConfig: &schemas.NetworkConfig{},
	}
	listed, changed := plain, plain
	listed.NetworkConfig = &schemas.NetworkConfig{ForwardHeaders: []string{"x-team-id"}}
	changed.NetworkConfig = &schemas.NetworkConfig{ForwardHeaders: []string{"x-org-id"}}
	c := &Config{Providers: map[schemas.ModelProvider]configstore.ProviderConfig{schemas.OpenAI: listed}}
	// B's core read waits on later, so A's rollback state is checked before B can publish.
	later := make(chan struct{})
	account := &firstReadAccount{Account: NewBaseAccount(c), watched: schemas.OpenAI, fail: true, later: later}
	client, err := bifrost.Init(context.Background(), schemas.BifrostConfig{Account: account, Logger: bifrost.NewDefaultLogger(schemas.LogLevelError)})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Shutdown()
	c.SetBifrostClient(client)
	c.RebuildProviderForwardMatcher()

	doneB := make(chan error, 1)
	var finishedDuringA bool
	account.during = func() {
		go func() { doneB <- c.UpdateProviderConfig(context.Background(), schemas.OpenAI, changed) }()
		select {
		case <-doneB:
			finishedDuringA = true
		case <-time.After(300 * time.Millisecond):
		}
	}
	account.armed.Store(true)
	if err := c.UpdateProviderConfig(context.Background(), schemas.OpenAI, plain); err == nil {
		t.Fatal("update A must fail when the core update fails")
	}
	if finishedDuringA {
		t.Fatal("update B changed the provider while update A was still in flight")
	}
	m := c.GetProviderForwardMatcher()
	if m == nil || !m.union.Matches("x-team-id") {
		t.Error("after A rolled back, capture lost the serving list")
	}
	close(later)
	select {
	case err := <-doneB:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("update B never finished")
	}
	account.armed.Store(false)
	m = c.GetProviderForwardMatcher()
	if m == nil || m.union.Matches("x-team-id") || !m.union.Matches("x-org-id") {
		t.Error("after B is published, capture covers B's list only")
	}
}

// deleteDuringFailedUpdate runs an update that removes a provider's forward list and fails in
// core, and deletes the provider while that update is in flight. It reports whether the delete
// finished before the update did. The caller shuts the client down.
func deleteDuringFailedUpdate(t *testing.T) (c *Config, client *bifrost.Bifrost, plain configstore.ProviderConfig, deleteFinishedDuringUpdate bool) {
	t.Helper()
	SetLogger(bifrost.NewDefaultLogger(schemas.LogLevelError))
	plain = configstore.ProviderConfig{
		Keys:          []schemas.Key{{ID: "k1", Name: "k1", Value: *schemas.NewSecretVar("sk-test"), Models: schemas.WhiteList{"*"}, Weight: 1}},
		NetworkConfig: &schemas.NetworkConfig{},
	}
	listed := plain
	listed.NetworkConfig = &schemas.NetworkConfig{ForwardHeaders: []string{"x-team-id"}}
	c = &Config{Providers: map[schemas.ModelProvider]configstore.ProviderConfig{schemas.OpenAI: listed}}
	account := &firstReadAccount{Account: NewBaseAccount(c), watched: schemas.OpenAI, fail: true}
	client, err := bifrost.Init(context.Background(), schemas.BifrostConfig{Account: account, Logger: bifrost.NewDefaultLogger(schemas.LogLevelError)})
	if err != nil {
		t.Fatal(err)
	}
	c.SetBifrostClient(client)
	c.RebuildProviderForwardMatcher()
	deleted := make(chan error, 1)
	account.during = func() {
		go func() { deleted <- c.RemoveProvider(context.Background(), schemas.OpenAI) }()
		select {
		case <-deleted:
			deleteFinishedDuringUpdate = true
		case <-time.After(300 * time.Millisecond):
		}
	}
	account.armed.Store(true)
	if err := c.UpdateProviderConfig(context.Background(), schemas.OpenAI, plain); err == nil {
		t.Fatal("the update must fail when the core update fails")
	}
	account.armed.Store(false)
	if !deleteFinishedDuringUpdate {
		if err := <-deleted; err != nil {
			t.Fatal(err)
		}
	}
	c.RebuildProviderForwardMatcher()
	return c, client, plain, deleteFinishedDuringUpdate
}

// TestProviderDeleteWaitsForAnInFlightUpdateAndEndsItsHold pins that a provider delete is
// serialized with an update of the same provider, and that the delete ends the serving-list hold
// of an update core never published, so no list is kept for a provider that no longer exists.
func TestProviderDeleteWaitsForAnInFlightUpdateAndEndsItsHold(t *testing.T) {
	c, client, _, early := deleteDuringFailedUpdate(t)
	defer client.Shutdown()
	if early {
		t.Error("the delete changed the provider while its update was in flight")
	}
	c.Mu.RLock()
	_, held := c.providerForwardServing[schemas.OpenAI]
	c.Mu.RUnlock()
	if held {
		t.Error("a serving-list hold is left for a deleted provider")
	}
	if m := c.GetProviderForwardMatcher(); m != nil && m.union.Matches("x-team-id") {
		t.Error("capture keeps the list of a deleted provider")
	}
}

// TestRecreatedProviderNeverKeepsTheDeletedProvidersList pins that a provider created again under a
// deleted name starts with no serving-list hold: neither the create nor its next update, published
// or not, captures the list the deleted provider had.
func TestRecreatedProviderNeverKeepsTheDeletedProvidersList(t *testing.T) {
	c, client, plain, _ := deleteDuringFailedUpdate(t)
	defer client.Shutdown()
	if err := c.AddProvider(context.Background(), schemas.OpenAI, plain); err != nil {
		t.Fatal(err)
	}
	c.RebuildProviderForwardMatcher()
	if m := c.GetProviderForwardMatcher(); m != nil && m.union.Matches("x-team-id") {
		t.Fatal("the recreated provider captures the deleted provider's list")
	}
	next := plain
	next.NetworkConfig = &schemas.NetworkConfig{ForwardHeaders: []string{"x-org-id"}}
	_ = c.UpdateProviderConfig(context.Background(), schemas.OpenAI, next)
	if m := c.GetProviderForwardMatcher(); m != nil && m.union.Matches("x-team-id") {
		t.Fatal("the recreated provider's next update captures the deleted provider's list")
	}
}

// TestProviderLocksAreBoundedByInFlightCalls pins that the per-provider lock map holds an entry only
// while a call holds or waits for it: updates naming providers that do not exist, as request
// input can, leave nothing behind.
func TestProviderLocksAreBoundedByInFlightCalls(t *testing.T) {
	c := &Config{Providers: map[schemas.ModelProvider]configstore.ProviderConfig{}}
	for i := range 100 {
		name := schemas.ModelProvider(fmt.Sprintf("missing-%d", i))
		if err := c.UpdateProviderConfig(context.Background(), name, configstore.ProviderConfig{}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("update of a missing provider: got %v, want ErrNotFound", err)
		}
		_ = c.RemoveProvider(context.Background(), name)
	}
	if n := c.providerLockEntries(); n != 0 {
		t.Fatalf("the provider lock map kept %d entries after every call returned", n)
	}
}

// TestUpdateProviderConfigPublishesCaptureBeforeTheProvider pins the reload order between the
// capture matcher and the provider generation core publishes. When a list is added, the capture
// matcher covers it before the provider that forwards it is published; when the last list is
// removed, it keeps covering it until the provider without the list is published, and drops it
// after. A session that reads the new provider therefore always finds its headers captured.
func TestUpdateProviderConfigPublishesCaptureBeforeTheProvider(t *testing.T) {
	SetLogger(bifrost.NewDefaultLogger(schemas.LogLevelError))
	plain := configstore.ProviderConfig{
		Keys:          []schemas.Key{{ID: "k1", Name: "k1", Value: *schemas.NewSecretVar("sk-test"), Models: schemas.WhiteList{"*"}, Weight: 1}},
		NetworkConfig: &schemas.NetworkConfig{},
	}
	listed := plain
	listed.NetworkConfig = &schemas.NetworkConfig{ForwardHeaders: []string{"x-team-id"}}
	c := &Config{Providers: map[schemas.ModelProvider]configstore.ProviderConfig{schemas.OpenAI: plain}}
	account := &captureAtPublishAccount{Account: NewBaseAccount(c), config: c, name: "x-team-id"}
	client, err := bifrost.Init(context.Background(), schemas.BifrostConfig{Account: account, Logger: bifrost.NewDefaultLogger(schemas.LogLevelError)})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Shutdown()
	c.SetBifrostClient(client)
	c.RebuildProviderForwardMatcher()

	account.armed.Store(true)
	if err := c.UpdateProviderConfig(context.Background(), schemas.OpenAI, listed); err != nil {
		t.Fatal(err)
	}
	if account.observed.Load() == 0 || !account.covered.Load() {
		t.Error("adding the first list: the capture matcher must cover it before core publishes the provider")
	}
	account.covered.Store(false)
	before := account.observed.Load()
	if err := c.UpdateProviderConfig(context.Background(), schemas.OpenAI, plain); err != nil {
		t.Fatal(err)
	}
	account.armed.Store(false)
	if account.observed.Load() == before {
		t.Fatal("removing the last list: core never read the provider config, so the check did not run")
	}
	if !account.covered.Load() {
		t.Error("removing the last list: the capture matcher must keep covering it until core publishes the provider without it")
	}
	if c.GetProviderForwardMatcher() != nil {
		t.Error("after the provider without a list is published, capture is off")
	}
}

// providerLockEntries counts the per-provider lock entries.
func (c *Config) providerLockEntries() int {
	c.providerLocksMu.Lock()
	defer c.providerLocksMu.Unlock()
	return len(c.providerLocks)
}
