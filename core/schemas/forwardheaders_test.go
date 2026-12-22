package schemas

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"unsafe"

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
// cache an inherited state, that a selection lands only on the delivery scope it was made on, and
// that every context a provider derives from that scope (directly, through a foreign wrapper or a
// plugin scope) reaches the same selection.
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
	if derived.forward.Load() != nil || derived.ForwardedHeaders() != nil {
		t.Fatal("selecting on a request context that is not a delivery scope writes nothing")
	}
	delivery := derived.ForDelivery()
	delivery.SelectForwardedHeaders(mustForwardMatcher(t, OpenAI, "x-team-id"))
	if !delivery.ForwardedHeaders().Has("x-team-id") || derived.ForwardedHeaders() != nil || root.ForwardedHeaders() != nil {
		t.Fatal("the selection lands on the delivery scope only")
	}
	if delivery.ForwardCandidates() != c {
		t.Fatal("a delivery scope reads the candidates of its request context")
	}
	grandchild := NewBifrostContext(delivery, NoDeadline)
	if !grandchild.ForwardedHeaders().Has("x-team-id") {
		t.Fatal("a context a provider derives from the delivery must reach the selection")
	}
	if !ForwardedHeadersFromContext(foreignCtx{delivery}).Has("x-team-id") {
		t.Fatal("a foreign wrapper around the delivery must reach the selection")
	}
	scoped := delivery.WithPluginScope(new("p"))
	if scoped.ForwardCandidates() != c || !scoped.ForwardedHeaders().Has("x-team-id") {
		t.Fatal("a plugin scope of the delivery reads the delivery's state")
	}
	scoped.ReleasePluginScope()
	fallback := derived.ForDelivery()
	fallback.SelectForwardedHeaders(mustForwardMatcher(t, OpenAI, "x-unlisted"))
	if sel := fallback.ForwardedHeaders(); sel.Has("x-team-id") || !sel.Has("x-unlisted") {
		t.Fatalf("a fallback delivery selects from the same candidates, got %v", sel.Names())
	}
	if sel := delivery.ForwardedHeaders(); !sel.Has("x-team-id") || sel.Has("x-unlisted") {
		t.Fatalf("the fallback must not change the first delivery's selection, got %v", sel.Names())
	}
	delivery.SelectForwardedHeaders(nil)
	if delivery.ForwardedHeaders() != nil || delivery.ForwardCandidates() != c {
		t.Fatal("a nil matcher clears the selection and keeps the candidates")
	}
}

// TestForwardSelectionIsPerDelivery pins that deliveries sharing one request context each read
// only their own selection, even when they select at the same time, and that a delivery scope is
// a full stand-in for its request context: values, restricted writes, cancellation and plugin logs
// all reach the request context, and nothing is allocated when nothing was captured.
func TestForwardSelectionIsPerDelivery(t *testing.T) {
	if size := unsafe.Sizeof(BifrostContext{}); size != 224 {
		t.Fatalf("BifrostContext is %d bytes, want 224", size)
	}
	plain := NewBifrostContext(context.Background(), NoDeadline)
	defer plain.Cancel()
	if plain.ForDelivery() != plain {
		t.Fatal("with nothing captured a delivery uses the request context itself")
	}
	if allocs := testing.AllocsPerRun(100, func() { plain.ForDelivery().SelectForwardedHeaders(nil) }); allocs != 0 {
		t.Fatalf("a delivery with nothing captured allocated %v times", allocs)
	}

	root := NewBifrostContext(context.Background(), NoDeadline)
	candidates := NewForwardCandidates(2)
	candidates.Add("x-one", "1")
	candidates.Add("x-two", "2")
	root.SetForwardCandidates(candidates)
	one := mustForwardMatcher(t, OpenAI, "x-one")
	two := mustForwardMatcher(t, OpenAI, "x-two")
	var wg sync.WaitGroup
	errs := make(chan string, 400)
	for i := range 400 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			want, other, matcher := "x-one", "x-two", one
			if i%2 == 1 {
				want, other, matcher = "x-two", "x-one", two
			}
			d := root.ForDelivery()
			d.SelectForwardedHeaders(matcher)
			runtime.Gosched()
			if sel := d.ForwardedHeaders(); !sel.Has(want) || sel.Has(other) {
				errs <- fmt.Sprintf("delivery for %s read %v", want, sel.Names())
			}
		}()
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Fatal(e)
	}
	if root.ForwardedHeaders() != nil {
		t.Fatal("the request context never holds a selection")
	}

	d := root.ForDelivery()
	d.SetValue(BifrostContextKeyRequestID, "r1")
	if root.Value(BifrostContextKeyRequestID) != "r1" || d.GetUserValues()[BifrostContextKeyRequestID] != "r1" {
		t.Fatal("values written through a delivery scope belong to its request context")
	}
	d.BlockRestrictedWrites()
	root.SetValue(BifrostContextKeySelectedKeyID, "k")
	d.UnblockRestrictedWrites()
	if root.Value(BifrostContextKeySelectedKeyID) != nil {
		t.Fatal("blocking restricted writes through a delivery scope blocks them on its request context")
	}
	scoped := d.WithPluginScope(new("p"))
	scoped.Log(LogLevelInfo, "hello")
	scoped.ReleasePluginScope()
	if !d.HasPluginLogs() || len(d.DrainPluginLogs()) != 1 {
		t.Fatal("plugin logs written under a delivery scope drain through it")
	}
	d.Cancel()
	select {
	case <-root.Done():
	default:
		t.Fatal("cancelling a delivery scope cancels its request context")
	}
	root.Cancel() // must not close the done channel a second time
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

// TestDeliveryScopeKeepsThePluginScopeItWasMadeFrom pins that a delivery made from a plugin scope
// answers like that plugin scope did before delivery scopes existed: its span override, its plugin
// name on logs, and its values, while the selection stays on the delivery.
func TestDeliveryScopeKeepsThePluginScopeItWasMadeFrom(t *testing.T) {
	root := NewBifrostContext(context.Background(), NoDeadline)
	defer root.Cancel()
	root.SetForwardCandidates(sampleCandidates())
	root.SetValue(BifrostContextKeySpanID, "root-span")
	scope := root.WithPluginScopeSpan(new("plug"), "plugin-span")
	delivery := scope.ForDelivery()
	if delivery == scope || !delivery.isDeliveryScope() {
		t.Fatal("with candidates a delivery scope is made")
	}
	if got := delivery.Value(BifrostContextKeySpanID); got != "plugin-span" {
		t.Fatalf("span: got %v, want the plugin scope's override", got)
	}
	delivery.Log(LogLevelInfo, "from the provider")
	scope.ReleasePluginScope()
	logs := root.DrainPluginLogs()
	if len(logs) != 1 || logs[0].PluginName != "plug" {
		t.Fatalf("logs: got %v, want one entry under the plugin's name", logs)
	}
	delivery.SelectForwardedHeaders(mustForwardMatcher(t, OpenAI, "x-team-id"))
	if !delivery.ForwardedHeaders().Has("x-team-id") || scope.ForwardedHeaders() != nil || root.ForwardedHeaders() != nil {
		t.Fatal("only the delivery holds the selection")
	}
	again := delivery.ForDelivery()
	if again.valueDelegate != scope {
		t.Fatal("a delivery made from a delivery replaces it instead of nesting")
	}
}

// TestPluginScopeCannotReselectItsDelivery pins that a plugin scope made from a delivery scope (a
// streaming post-hook, or a tool loop that reuses the delivery for later turns) cannot change the
// delivery's selection: SelectForwardedHeaders on it does nothing, so a plugin can neither clear
// the serving provider's headers nor select names outside its list.
func TestPluginScopeCannotReselectItsDelivery(t *testing.T) {
	root := NewBifrostContext(context.Background(), NoDeadline)
	defer root.Cancel()
	root.SetForwardCandidates(sampleCandidates())
	delivery := root.ForDelivery()
	delivery.SelectForwardedHeaders(mustForwardMatcher(t, OpenAI, "x-team-id"))
	scope := delivery.WithPluginScope(new("post-hook"))
	defer scope.ReleasePluginScope()
	scope.SelectForwardedHeaders(nil)
	if !delivery.ForwardedHeaders().Has("x-team-id") {
		t.Fatal("a plugin scope cleared its delivery's selection")
	}
	scope.SelectForwardedHeaders(mustForwardMatcher(t, OpenAI, "x-unlisted"))
	if sel := delivery.ForwardedHeaders(); sel.Has("x-unlisted") || !sel.Has("x-team-id") {
		t.Fatalf("a plugin scope replaced its delivery's selection: %v", sel.Names())
	}
}

// TestShadowForwardStateShadowsTheEffectiveReceiver pins that ShadowForwardState and
// SetForwardCandidates write the state the receiver reads first: a delivery scope's own state, the
// delivery's state from one of its plugin scopes, and a derived context's own state, never the
// request context's when the receiver reads a nearer one.
func TestShadowForwardStateShadowsTheEffectiveReceiver(t *testing.T) {
	newDelivery := func(t *testing.T) (*BifrostContext, *BifrostContext) {
		root := NewBifrostContext(context.Background(), NoDeadline)
		t.Cleanup(root.Cancel)
		root.SetForwardCandidates(sampleCandidates())
		d := root.ForDelivery()
		d.SelectForwardedHeaders(mustForwardMatcher(t, OpenAI, "x-team-id"))
		return root, d
	}
	t.Run("a delivery scope", func(t *testing.T) {
		root, d := newDelivery(t)
		d.ShadowForwardState()
		if d.ForwardCandidates() != nil || d.ForwardedHeaders() != nil || root.ForwardCandidates() == nil {
			t.Fatal("the delivery is shadowed and the request context keeps its candidates")
		}
	})
	t.Run("a plugin scope of a delivery", func(t *testing.T) {
		root, d := newDelivery(t)
		d.WithPluginScope(new("p")).ShadowForwardState()
		if d.ForwardCandidates() != nil || d.ForwardedHeaders() != nil || root.ForwardCandidates() == nil {
			t.Fatal("the delivery is shadowed and the request context keeps its candidates")
		}
	})
	t.Run("a context derived from a delivery", func(t *testing.T) {
		_, d := newDelivery(t)
		derived := NewBifrostContext(d, NoDeadline)
		derived.ShadowForwardState()
		if derived.ForwardCandidates() != nil || derived.ForwardedHeaders() != nil || !d.ForwardedHeaders().Has("x-team-id") {
			t.Fatal("the derived context is shadowed and the delivery keeps its selection")
		}
	})
	t.Run("SetForwardCandidates on a delivery scope", func(t *testing.T) {
		root, d := newDelivery(t)
		fresh := NewForwardCandidates(1)
		fresh.Add("x-new", "1")
		d.SetForwardCandidates(fresh)
		if d.ForwardCandidates() != fresh || d.ForwardedHeaders() != nil || root.ForwardCandidates() == fresh {
			t.Fatal("candidates written on a delivery replace the delivery's state only")
		}
	})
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

// TestNetworkConfigForwardHeadersJSONRoundTrip pins forward_headers on both hand-written JSON
// shapes, and that a config without it marshals without the key, so legacy bytes stay unchanged.
func TestNetworkConfigForwardHeadersJSONRoundTrip(t *testing.T) {
	out, err := json.Marshal(NetworkConfig{ForwardHeaders: []string{"x-team-id", "x-tenant-*"}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), `"forward_headers":["x-team-id","x-tenant-*"]`) {
		t.Fatalf("marshal must carry forward_headers: %s", out)
	}
	var nc NetworkConfig
	if err := json.Unmarshal(out, &nc); err != nil {
		t.Fatal(err)
	}
	if strings.Join(nc.ForwardHeaders, ",") != "x-team-id,x-tenant-*" {
		t.Fatalf("round trip = %v", nc.ForwardHeaders)
	}
	legacy, err := json.Marshal(NetworkConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(legacy), "forward_headers") {
		t.Fatalf("an unset list must not add the key: %s", legacy)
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
	b.Run("off_delivery", func(b *testing.B) {
		ctx := NewBifrostContext(context.Background(), NoDeadline)
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			ctx.ForDelivery().SelectForwardedHeaders(matcher)
		}
	})
	b.Run("on_root", func(b *testing.B) {
		ctx := NewBifrostContext(context.Background(), NoDeadline)
		ctx.SetForwardCandidates(sampleCandidates())
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			ctx.ForDelivery().SelectForwardedHeaders(matcher)
		}
	})
	b.Run("on_derived", func(b *testing.B) {
		root := NewBifrostContext(context.Background(), NoDeadline)
		defer root.Cancel()
		root.SetForwardCandidates(sampleCandidates())
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			ctx := NewBifrostContext(root, NoDeadline)
			ctx.ForDelivery().SelectForwardedHeaders(matcher)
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
