package schemas

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// mustForwardMatcher compiles patterns for baseProvider or fails the test.
func mustForwardMatcher(t testing.TB, baseProvider ModelProvider, patterns ...string) *ForwardHeaderMatcher {
	t.Helper()
	m, err := NewForwardHeaderMatcher(patterns, baseProvider)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// sampleCandidates returns candidates with repeated values and refused names mixed in.
func sampleCandidates() *ForwardCandidates {
	c := NewForwardCandidates(4)
	c.Add("x-team-id", "t1")
	c.Add("authorization", "Bearer client")
	c.Add("x-team-id", "t2")
	c.Add("x-amz-date", "20260101T000000Z")
	c.Add("x-unlisted", "u")
	return c
}

// TestForwardHeaderMatcherSelect pins selection: matched names keep every value in order;
// refused names, protocol-owned names and exact-only names behind a wildcard are dropped.
// TestForwardCandidatesCanonicalizeNames pins that names added programmatically in any case are
// stored lowercased, so refused, gateway and Bedrock signing names never pass selection even when a
// wildcard covers them.
func TestForwardCandidatesCanonicalizeNames(t *testing.T) {
	c := NewForwardCandidates(4)
	c.Add("Authorization", "Bearer x")
	c.Add("X-Bf-Vk", "sk-bf-1")
	c.Add("X-Amz-Date", "20260101T000000Z")
	c.Add("X-Team-Id", "t1")
	c.Add("x-team-id", "t2")
	m, err := NewForwardHeaderMatcher([]string{"auth*", "x-*"}, Bedrock)
	if err != nil {
		t.Fatal(err)
	}
	got := m.Select(c)
	if strings.Join(got.Names(), ",") != "x-team-id" || strings.Join(got.Values("x-team-id"), ",") != "t1,t2" {
		t.Fatalf("selected %v %v", got.Names(), got.Values("x-team-id"))
	}
	if allocs := testing.AllocsPerRun(100, func() { canonicalForwardName("x-team-id") }); allocs != 0 {
		t.Fatalf("an already lowercase name must not allocate, got %v", allocs)
	}
}

func TestForwardHeaderMatcherSelect(t *testing.T) {
	c := sampleCandidates()
	sel := mustForwardMatcher(t, Bedrock, "x-team-*", "auth*", "x-amz-*").Select(c)
	if strings.Join(sel.Names(), ",") != "x-team-id" {
		t.Fatalf("selected %v", sel.Names())
	}
	if strings.Join(sel.Values("x-team-id"), ",") != "t1,t2" {
		t.Fatalf("values %v", sel.Values("x-team-id"))
	}
	if !mustForwardMatcher(t, OpenAI, "x-amz-date").Select(c).Has("x-amz-date") {
		t.Fatal("x-amz-date is protocol-owned only on Bedrock")
	}
	c.MarkExactOnly("x-team-id")
	if mustForwardMatcher(t, OpenAI, "x-team-*").Select(c) != nil {
		t.Fatal("an exact-only name must not be forwarded by a wildcard")
	}
	if !mustForwardMatcher(t, OpenAI, "x-team-id").Select(c).Has("x-team-id") {
		t.Fatal("an exact-only name is forwarded by an exact entry")
	}
	var nilMatcher *ForwardHeaderMatcher
	if nilMatcher.Select(c) != nil {
		t.Fatal("a nil matcher selects nothing")
	}
	if m, err := NewForwardHeaderMatcher(nil, OpenAI); m != nil || err != nil {
		t.Fatal("an empty list compiles to nil")
	}
}

// TestForwardSelectionDropsWebSocketOriginAndGatewayTokens pins that a broad prefix list never
// selects a WebSocket protocol header, origin or a gateway token, even when a candidate set holds
// them (a capture layer that missed them, or a test seeding them directly), while another sec-
// header still forwards.
func TestForwardSelectionDropsWebSocketOriginAndGatewayTokens(t *testing.T) {
	c := NewForwardCandidates(6)
	for _, name := range []string{"sec-websocket-protocol", "sec-websocket-key", "origin", "x-bifrost-temp-token", "sec-ch-ua"} {
		c.Add(name, "v")
	}
	sel := mustForwardMatcher(t, OpenAI, "sec-*", "orig*", "x-bif*").Select(c)
	if got := strings.Join(sel.Names(), ","); got != "sec-ch-ua" {
		t.Fatalf("selected %q, want only sec-ch-ua", got)
	}
}

// foreignCtx wraps a context the way a library inserting its own context.WithValue does.
type foreignCtx struct{ context.Context }

// TestForwardStateParentRule pins that accessors walk BifrostContext and foreign parents, never
// cache an inherited state, and that a selection on a derived context carries the inherited
// candidates for a later delivery.
func TestForwardStateParentRule(t *testing.T) {
	root := NewBifrostContext(context.Background(), NoDeadline)
	defer root.Cancel() // ends the watchers of the contexts derived from root
	if root.ForwardCandidates() != nil || root.ForwardedHeaders() != nil {
		t.Fatal("no state anywhere")
	}
	root.SelectForwardedHeaders(mustForwardMatcher(t, OpenAI, "x-team-id"))
	if root.forward.Load() != nil {
		t.Fatal("selecting with no reachable state must write nothing")
	}
	c := sampleCandidates()
	root.SetForwardCandidates(c)

	derived := NewBifrostContext(foreignCtx{root}, NoDeadline)
	if derived.ForwardCandidates() != c {
		t.Fatal("a derived context through a foreign wrapper must reach the candidates")
	}
	if derived.forward.Load() != nil {
		t.Fatal("an inherited state must not be cached on the derived context")
	}
	derived.SelectForwardedHeaders(mustForwardMatcher(t, OpenAI, "x-team-id"))
	if !derived.ForwardedHeaders().Has("x-team-id") || root.ForwardedHeaders() != nil {
		t.Fatal("the selection lands on the derived context only")
	}
	grandchild := NewBifrostContext(derived, NoDeadline)
	if !grandchild.ForwardedHeaders().Has("x-team-id") {
		t.Fatal("a context a provider derives must reach the selection")
	}
	derived.SelectForwardedHeaders(mustForwardMatcher(t, OpenAI, "x-unlisted"))
	if sel := derived.ForwardedHeaders(); sel.Has("x-team-id") || !sel.Has("x-unlisted") {
		t.Fatalf("a fallback on the derived context selects from the inherited candidates, got %v", sel.Names())
	}
	derived.SelectForwardedHeaders(nil)
	if derived.ForwardedHeaders() != nil || derived.ForwardCandidates() != c {
		t.Fatal("a nil matcher clears the selection and keeps the candidates")
	}
	scoped := derived.WithPluginScope(new("p"))
	if scoped.ForwardCandidates() != c {
		t.Fatal("a plugin-scoped context reads its root's state")
	}
	scoped.ReleasePluginScope()
}

// TestForwardStateShadowRule pins that a shadowed context, and everything derived from it, sees no
// candidates and can never be given a selection from an ancestor's headers.
func TestForwardStateShadowRule(t *testing.T) {
	root := NewBifrostContext(context.Background(), NoDeadline)
	defer root.Cancel() // ends the watchers of the contexts derived from root
	root.SetForwardCandidates(sampleCandidates())
	internal := NewBifrostContext(root, NoDeadline)
	internal.ShadowForwardState()
	internal.SelectForwardedHeaders(mustForwardMatcher(t, OpenAI, "x-team-id"))
	child := NewBifrostContext(internal, NoDeadline)
	if internal.ForwardCandidates() != nil || internal.ForwardedHeaders() != nil || child.ForwardedHeaders() != nil {
		t.Fatal("a shadowed context must see no candidates and no selection")
	}
}

// TestWithCompiledForwardHeaders pins that compiling never writes the shared config, returns the
// receiver when there is no list, and reports an invalid list.
func TestWithCompiledForwardHeaders(t *testing.T) {
	plain := &ProviderConfig{}
	if got, err := plain.WithCompiledForwardHeaders(OpenAI); err != nil || got != plain || got.ForwardHeaderMatcher() != nil {
		t.Fatal("no list: the receiver comes back unchanged")
	}
	cfg := &ProviderConfig{NetworkConfig: NetworkConfig{ForwardHeaders: []string{"x-team-id"}}}
	got, err := cfg.WithCompiledForwardHeaders(OpenAI)
	if err != nil || got == cfg || got.ForwardHeaderMatcher() == nil || cfg.ForwardHeaderMatcher() != nil {
		t.Fatal("a list compiles onto a copy")
	}
	got.NetworkConfig.ForwardHeaders = nil
	cleared, err := got.WithCompiledForwardHeaders(OpenAI)
	if err != nil || cleared.ForwardHeaderMatcher() != nil {
		t.Fatal("a cleared list drops the compiled matcher")
	}
	bad := &ProviderConfig{NetworkConfig: NetworkConfig{ForwardHeaders: []string{"*"}}}
	if _, err := bad.WithCompiledForwardHeaders(OpenAI); err == nil || !strings.Contains(err.Error(), "forward_headers") {
		t.Fatalf("an invalid list is an error naming the field, got %v", err)
	}
}

// TestNetworkConfigForwardHeadersNotInJSONYet pins that the Go field is not part of the JSON
// shapes, so it cannot be set through config.json or the API and legacy bytes stay unchanged.
func TestNetworkConfigForwardHeadersNotInJSONYet(t *testing.T) {
	out, err := json.Marshal(NetworkConfig{ForwardHeaders: []string{"x-team-id"}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), "forward_headers") {
		t.Fatalf("marshal must not carry forward_headers: %s", out)
	}
	var nc NetworkConfig
	if err := json.Unmarshal([]byte(`{"forward_headers":["x-team-id"]}`), &nc); err != nil {
		t.Fatal(err)
	}
	if nc.ForwardHeaders != nil {
		t.Fatal("unmarshal must not read forward_headers")
	}
}

// BenchmarkForwardedHeadersOff measures the feature-off read on a root and a derived context.
func BenchmarkForwardedHeadersOff(b *testing.B) {
	root := NewBifrostContext(context.Background(), NoDeadline)
	defer root.Cancel() // ends the watchers of the contexts derived from root
	derived := NewBifrostContext(root, NoDeadline)
	b.Run("root", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = root.ForwardedHeaders()
		}
	})
	b.Run("derived", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = derived.ForwardedHeaders()
		}
	})
}

// BenchmarkSelectForwardedHeaders measures one delivery's selection with no state, and with
// candidates on a root and on a derived context.
func BenchmarkSelectForwardedHeaders(b *testing.B) {
	matcher := mustForwardMatcher(b, OpenAI, "x-team-*", "x-org-unit")
	b.Run("off", func(b *testing.B) {
		ctx := NewBifrostContext(context.Background(), NoDeadline)
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			ctx.SelectForwardedHeaders(matcher)
		}
	})
	b.Run("on_root", func(b *testing.B) {
		ctx := NewBifrostContext(context.Background(), NoDeadline)
		ctx.SetForwardCandidates(sampleCandidates())
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			ctx.SelectForwardedHeaders(matcher)
		}
	})
	b.Run("on_derived", func(b *testing.B) {
		root := NewBifrostContext(context.Background(), NoDeadline)
		defer root.Cancel()
		root.SetForwardCandidates(sampleCandidates())
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			ctx := NewBifrostContext(root, NoDeadline)
			ctx.SelectForwardedHeaders(matcher)
			// Cancel each child so its cancellation watcher exits before the next iteration;
			// the cancel is not part of the measured selection.
			b.StopTimer()
			ctx.Cancel()
			b.StartTimer()
		}
	})
}

// TestForwardProtocolOwnedCoversEverySigV4Signer finds every provider package that signs with
// SigV4 (it imports the AWS v4 signer or the awsauth helper, or calls the Bedrock body signer) and
// requires its provider type to own the SigV4 inputs in forwardProtocolOwnedHeaders, so a client
// value for them is never selected. A package whose signer never touches a request that carries
// forwarded headers is listed with the reason.
func TestForwardProtocolOwnedCoversEverySigV4Signer(t *testing.T) {
	providerOfDir := map[string]ModelProvider{"bedrock": Bedrock, "bedrockmantle": BedrockMantle, "sagemaker": SageMaker}
	notProviderRequests := map[string]string{
		"vertex": "signs only the AWS STS call of workload identity federation, never a provider request",
		"utils":  "holds the shared awsauth signing helper; the provider packages that call it are checked",
	}
	signerMarkers := []string{`"github.com/aws/aws-sdk-go-v2/aws/signer/v4"`, `/core/providers/utils/awsauth"`, "bedrock.SignMantleV4Headers("}

	files, err := filepath.Glob(filepath.Join("..", "providers", "*", "*.go"))
	require.NoError(t, err)
	require.NotEmpty(t, files)
	signers := map[string]bool{}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		require.NoError(t, err)
		for _, marker := range signerMarkers {
			if strings.Contains(string(src), marker) {
				signers[filepath.Base(filepath.Dir(f))] = true
			}
		}
	}
	nested, err := filepath.Glob(filepath.Join("..", "providers", "utils", "awsauth", "*.go"))
	require.NoError(t, err)
	require.NotEmpty(t, nested, "the awsauth helper moved; update the scan")

	require.NotEmpty(t, signers)
	for dir := range signers {
		if _, ok := notProviderRequests[dir]; ok {
			continue
		}
		provider, ok := providerOfDir[dir]
		require.True(t, ok, "core/providers/%s signs with SigV4: add its provider type to forwardProtocolOwnedHeaders and to providerOfDir, or list it in notProviderRequests with the reason", dir)
		for name := range sigV4InputHeaders {
			_, owned := forwardProtocolOwnedHeaders[provider][name]
			require.True(t, owned, "%s must own %s", provider, name)
		}
	}
	for dir := range providerOfDir {
		require.True(t, signers[dir], "core/providers/%s no longer signs with SigV4; drop it from providerOfDir", dir)
	}
}
