package routing

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/vectorstore"
	"github.com/maximhq/bifrost/plugins/routing/complexity"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeGenerations stands in for the classifiers' view of the vector store. active is the
// generation a classifier serves; served lists more, as when several routers classify with
// different settings.
type fakeGenerations struct {
	mu      sync.Mutex
	names   []string
	active  string
	served  []string
	deleted []string
	listErr error
}

// isServed reports whether a classifier serves the named generation.
func (f *fakeGenerations) isServed(name string) bool {
	if name == f.active {
		return true
	}
	for _, served := range f.served {
		if served == name {
			return true
		}
	}
	return false
}

func (f *fakeGenerations) ListComplexityGenerations(context.Context) ([]complexity.GenerationInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listErr != nil {
		return nil, f.listErr
	}
	out := make([]complexity.GenerationInfo, 0, len(f.names))
	for _, name := range f.names {
		out = append(out, complexity.GenerationInfo{Namespace: name, Active: f.isServed(name)})
	}
	return out, nil
}

func (f *fakeGenerations) deleteComplexityGenerationUnchecked(_ context.Context, namespace string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, namespace)
	kept := f.names[:0]
	for _, name := range f.names {
		if name != namespace {
			kept = append(kept, name)
		}
	}
	f.names = kept
	return nil
}

func (f *fakeGenerations) deletedNamespaces() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.deleted...)
}

func newTestRegistry(t *testing.T, backing *stubDimensionConfigStore, nodeID string, generations generationLister) *complexityGenerationRegistry {
	t.Helper()
	registry := newComplexityGenerationRegistry(backing, bifrost.NewDefaultLogger(schemas.LogLevelError), nodeID, generations)
	require.NotNil(t, registry)
	return registry
}

// TestSweepReclaimsUnclaimedGenerations is the behaviour that makes deletion
// automatic: a retired generation nobody is using goes away on its own.
func TestSweepReclaimsUnclaimedGenerations(t *testing.T) {
	backing := newStubDimensionConfigStore()
	generations := &fakeGenerations{
		names:  []string{"ns-active", "ns-retired-a", "ns-retired-b"},
		active: "ns-active",
	}
	registry := newTestRegistry(t, backing, "node-a", generations)

	serving := registry.heartbeatOnce(context.Background())
	registry.sweepOnce(context.Background(), serving)
	assert.Empty(t, generations.deletedNamespaces(),
		"the first pass only observes; a generation must look unused twice")

	registry.sweepOnce(context.Background(), serving)
	assert.ElementsMatch(t, []string{"ns-retired-a", "ns-retired-b"}, generations.deletedNamespaces())
}

// TestSweepNeverDeletesTheServingGeneration guards the case that would break
// routing outright.
func TestSweepNeverDeletesTheServingGeneration(t *testing.T) {
	backing := newStubDimensionConfigStore()
	generations := &fakeGenerations{names: []string{"ns-active"}, active: "ns-active"}
	registry := newTestRegistry(t, backing, "node-a", generations)

	serving := registry.heartbeatOnce(context.Background())
	registry.sweepOnce(context.Background(), serving)

	assert.Empty(t, generations.deletedNamespaces())
}

// TestSweepSparesAGenerationAnotherNodeIsServing is the property that lets this
// work without any cluster transport. A node that never learned about a
// configuration change keeps serving an older generation; its registration is
// what stops the sweeping node from pulling those vectors out from under it.
func TestSweepSparesAGenerationAnotherNodeIsServing(t *testing.T) {
	backing := newStubDimensionConfigStore()

	// A peer registered the older generation and is still heartbeating it.
	peerClaims, err := json.Marshal(map[string]complexityGenerationClaim{
		complexityGenerationClaimKey("node-stale", "ns-old"): {NodeID: "node-stale", Namespace: "ns-old", SeenAt: time.Now().Unix()},
	})
	require.NoError(t, err)
	backing.rows[tables.ConfigComplexitySemanticGenerationsKey] = string(peerClaims)

	generations := &fakeGenerations{names: []string{"ns-new", "ns-old", "ns-abandoned"}, active: "ns-new"}
	registry := newTestRegistry(t, backing, "node-current", generations)

	serving := registry.heartbeatOnce(context.Background())
	registry.sweepOnce(context.Background(), serving)
	registry.sweepOnce(context.Background(), serving)

	assert.Equal(t, []string{"ns-abandoned"}, generations.deletedNamespaces(),
		"only the generation no node claims may be reclaimed")
}

// TestSweepReclaimsAfterAClaimExpires means a departed node's generation does
// not leak forever.
func TestSweepReclaimsAfterAClaimExpires(t *testing.T) {
	backing := newStubDimensionConfigStore()
	staleClaims, err := json.Marshal(map[string]complexityGenerationClaim{
		complexityGenerationClaimKey("node-gone", "ns-old"): {NodeID: "node-gone", Namespace: "ns-old", SeenAt: time.Now().Add(-complexityGenerationExpiry - time.Minute).Unix()},
	})
	require.NoError(t, err)
	backing.rows[tables.ConfigComplexitySemanticGenerationsKey] = string(staleClaims)

	generations := &fakeGenerations{names: []string{"ns-new", "ns-old"}, active: "ns-new"}
	registry := newTestRegistry(t, backing, "node-current", generations)

	serving := registry.heartbeatOnce(context.Background())
	registry.sweepOnce(context.Background(), serving)
	registry.sweepOnce(context.Background(), serving)

	assert.Equal(t, []string{"ns-old"}, generations.deletedNamespaces())

	// The expired registration is pruned rather than left to accumulate.
	var claims map[string]complexityGenerationClaim
	require.NoError(t, json.Unmarshal([]byte(backing.rows[tables.ConfigComplexitySemanticGenerationsKey]), &claims))
	assert.NotContains(t, claims, complexityGenerationClaimKey("node-gone", "ns-old"))
	assert.Contains(t, claims, complexityGenerationClaimKey("node-current", "ns-new"))
}

// TestSweepDoesNothingWhenTheStoreCannotBeListed keeps an unreadable vector
// store from being mistaken for an empty one.
func TestSweepDoesNothingWhenTheStoreCannotBeListed(t *testing.T) {
	backing := newStubDimensionConfigStore()
	generations := &fakeGenerations{names: []string{"ns-a", "ns-b"}, active: "ns-a", listErr: errConfigStoreUnavailable}
	registry := newTestRegistry(t, backing, "node-a", generations)

	serving := registry.heartbeatOnce(context.Background())
	registry.sweepOnce(context.Background(), serving)

	assert.Empty(t, generations.deletedNamespaces())
}

// TestHeartbeatRecordsThisNodesGeneration covers the write every other node's
// sweep depends on.
func TestHeartbeatRecordsThisNodesGeneration(t *testing.T) {
	backing := newStubDimensionConfigStore()
	generations := &fakeGenerations{names: []string{"ns-active"}, active: "ns-active"}
	registry := newTestRegistry(t, backing, "node-a", generations)

	registry.heartbeatOnce(context.Background())

	var claims map[string]complexityGenerationClaim
	require.NoError(t, json.Unmarshal([]byte(backing.rows[tables.ConfigComplexitySemanticGenerationsKey]), &claims))
	key := complexityGenerationClaimKey("node-a", "ns-active")
	require.Contains(t, claims, key)
	assert.Equal(t, "ns-active", claims[key].Namespace)
	assert.Positive(t, claims[key].SeenAt)
}

// TestHeartbeatRecordsEveryGenerationThisNodeServes covers a node whose routers classify with
// different settings: each generation they serve is claimed, and a retired one is not.
func TestHeartbeatRecordsEveryGenerationThisNodeServes(t *testing.T) {
	backing := newStubDimensionConfigStore()
	generations := &fakeGenerations{
		names:  []string{"ns-router-a", "ns-router-b", "ns-retired"},
		active: "ns-router-a",
		served: []string{"ns-router-b"},
	}
	registry := newTestRegistry(t, backing, "node-a", generations)

	registry.heartbeatOnce(context.Background())

	var claims map[string]complexityGenerationClaim
	require.NoError(t, json.Unmarshal([]byte(backing.rows[tables.ConfigComplexitySemanticGenerationsKey]), &claims))
	assert.Contains(t, claims, complexityGenerationClaimKey("node-a", "ns-router-a"))
	assert.Contains(t, claims, complexityGenerationClaimKey("node-a", "ns-router-b"))
	assert.NotContains(t, claims, complexityGenerationClaimKey("node-a", "ns-retired"))
}

// TestSweepSparesWhatTheHeartbeatFoundServing pins that the sweep protects
// the generations the heartbeat before it found this node serving, though
// their claims never reached the row and the classifier has moved off them by
// the time the sweep lists the store.
func TestSweepSparesWhatTheHeartbeatFoundServing(t *testing.T) {
	backing := newStubDimensionConfigStore()
	generations := &fakeGenerations{names: []string{"ns-serving", "ns-retired"}, active: "ns-serving"}
	registry := newTestRegistry(t, backing, "node-a", generations)

	serving := registry.heartbeatOnce(context.Background())
	require.Equal(t, []string{"ns-serving"}, serving)
	delete(backing.rows, tables.ConfigComplexitySemanticGenerationsKey)
	generations.mu.Lock()
	generations.active = ""
	generations.mu.Unlock()

	registry.sweepOnce(context.Background(), serving)
	registry.sweepOnce(context.Background(), serving)
	assert.Equal(t, []string{"ns-retired"}, generations.deletedNamespaces())
}

// TestSweepSparesEveryGenerationAPeerServes covers two nodes on one shared store: the sweeping
// node serves none of the generations its peer's routers serve, and deletes only the one nobody
// serves.
func TestSweepSparesEveryGenerationAPeerServes(t *testing.T) {
	backing := newStubDimensionConfigStore()
	shared := []string{"ns-router-a", "ns-router-b", "ns-retired", "ns-new"}

	peer := &fakeGenerations{names: append([]string(nil), shared...), active: "ns-router-a", served: []string{"ns-router-b"}}
	newTestRegistry(t, backing, "node-peer", peer).heartbeatOnce(context.Background())

	sweeping := &fakeGenerations{names: append([]string(nil), shared...), active: "ns-new"}
	registry := newTestRegistry(t, backing, "node-sweeping", sweeping)
	serving := registry.heartbeatOnce(context.Background())
	registry.sweepOnce(context.Background(), serving)
	registry.sweepOnce(context.Background(), serving)

	assert.Equal(t, []string{"ns-retired"}, sweeping.deletedNamespaces(),
		"every generation the peer serves stays; only the one nobody serves is reclaimed")
}

// TestRegistryNilWithoutDependencies documents deployments with no config
// store: nothing is reclaimed automatically, as before.
func TestRegistryNilWithoutDependencies(t *testing.T) {
	assert.Nil(t, newComplexityGenerationRegistry(nil, nil, "node-a", &fakeGenerations{}))
	assert.Nil(t, newComplexityGenerationRegistry(newStubDimensionConfigStore(), nil, "node-a", nil))

	var registry *complexityGenerationRegistry
	assert.NotPanics(t, func() { registry.Run(context.Background()) })
}

// TestSweepRefusesToActWhenClaimsCannotBeRead is the safety property behind the
// whole registry. An unreadable claims row means "we do not know what peers are
// serving", not "nobody is serving anything" — and only the second reading
// makes deletion safe.
func TestSweepRefusesToActWhenClaimsCannotBeRead(t *testing.T) {
	backing := newStubDimensionConfigStore()
	backing.getErr = errConfigStoreUnavailable
	generations := &fakeGenerations{names: []string{"ns-active", "ns-retired"}, active: "ns-active"}
	registry := newTestRegistry(t, backing, "node-a", generations)

	serving := registry.heartbeatOnce(context.Background())
	registry.sweepOnce(context.Background(), serving)

	assert.Empty(t, generations.deletedNamespaces(),
		"a sweep that cannot read the claims must delete nothing")
}

// TestSweepRefusesToActOnACorruptClaimsRow covers the same reasoning for a row
// that is present but undecodable.
func TestSweepRefusesToActOnACorruptClaimsRow(t *testing.T) {
	backing := newStubDimensionConfigStore()
	backing.rows[tables.ConfigComplexitySemanticGenerationsKey] = "{not json"
	generations := &fakeGenerations{names: []string{"ns-active", "ns-retired"}, active: "ns-active"}
	registry := newTestRegistry(t, backing, "node-a", generations)

	registry.sweepOnce(context.Background(), nil)

	assert.Empty(t, generations.deletedNamespaces(),
		"a corrupt claims row must not be read as an empty registry")
}

// TestHeartbeatDoesNotWipePeerClaimsOnAReadFailure guards the other half: a
// heartbeat that read nothing must not write a row that drops every peer.
func TestHeartbeatDoesNotWipePeerClaimsOnAReadFailure(t *testing.T) {
	backing := newStubDimensionConfigStore()
	peer, err := json.Marshal(map[string]complexityGenerationClaim{
		complexityGenerationClaimKey("node-peer", "ns-peer"): {NodeID: "node-peer", Namespace: "ns-peer", SeenAt: time.Now().Unix()},
	})
	require.NoError(t, err)
	backing.rows[tables.ConfigComplexitySemanticGenerationsKey] = string(peer)
	backing.getErr = errConfigStoreUnavailable

	generations := &fakeGenerations{names: []string{"ns-active"}, active: "ns-active"}
	registry := newTestRegistry(t, backing, "node-a", generations)
	registry.heartbeatOnce(context.Background())

	var claims map[string]complexityGenerationClaim
	require.NoError(t, json.Unmarshal([]byte(backing.rows[tables.ConfigComplexitySemanticGenerationsKey]), &claims))
	assert.Contains(t, claims, complexityGenerationClaimKey("node-peer", "ns-peer"), "a failed read must not overwrite peers out of the row")
}

// TestComplexityGenerationsWithoutAStoreOrRouters pins what a plugin with no
// configured vector store and no model routers answers: it lists no
// generations, deleting a generation finds nothing to remove and succeeds, so
// a retry converges, and a namespace outside the generations' naming scheme is
// refused.
func TestComplexityGenerationsWithoutAStoreOrRouters(t *testing.T) {
	ctx := context.Background()
	plugin := &RoutingPlugin{}

	generations, err := plugin.ListComplexityGenerations(ctx)
	require.NoError(t, err)
	assert.Empty(t, generations)

	require.NoError(t, plugin.DeleteComplexityGeneration(ctx, complexity.SemanticVectorStoreNamespace+"_abc"))
	for _, namespace := range []string{"BifrostSemanticCache", "", complexity.SemanticVectorStoreNamespace} {
		require.ErrorIs(t, plugin.DeleteComplexityGeneration(ctx, namespace), complexity.ErrNotAGeneration, "namespace %q", namespace)
	}
}

// storeOnlyGenerationPlugin serves one semantic model router, "support", on
// an embedded vector store, beside a configured vector store holding a
// generation no router serves or holds. It returns the plugin, the configured
// store, that generation's namespace and the one the router serves.
func storeOnlyGenerationPlugin(t *testing.T) (*RoutingPlugin, vectorstore.VectorStore, string, string) {
	t.Helper()
	p, _ := sharedClassifierTestPlugin(t)
	store := newChromemTestStore(t)
	p.SetComplexityVectorStore(store)
	config := semanticRouterConfig("a casual greeting")
	config.Semantic.VectorStore = configstore.ComplexitySemanticVectorStoreEmbedded
	serving := serveReadyRouter(t, p, "support", config).semantic.Status().Namespace
	require.NotEmpty(t, serving)
	retired := complexity.SemanticVectorStoreNamespace + "_retired"
	require.NoError(t, store.CreateNamespace(context.Background(), retired, 3, nil))
	return p, store, retired, serving
}

// generationsByNamespace lists the plugin's generations, each with whether a
// router serves it.
func generationsByNamespace(t *testing.T, p *RoutingPlugin) map[string]bool {
	t.Helper()
	generations, err := p.ListComplexityGenerations(context.Background())
	require.NoError(t, err)
	active := make(map[string]bool, len(generations))
	for _, generation := range generations {
		active[generation.Namespace] = generation.Active
	}
	return active
}

// storeGenerations lists the generation namespaces store holds.
func storeGenerations(t *testing.T, store vectorstore.VectorStore) []string {
	t.Helper()
	names, err := store.ListNamespaces(context.Background(), complexity.SemanticVectorStoreNamespace+"_")
	require.NoError(t, err)
	return names
}

// TestComplexityGenerationOnlyTheConfiguredStoreHolds pins that a generation
// in the configured vector store that no router's classifier holds is listed,
// not flagged as served, beside the generation a router serves, and that
// deleting it removes it from that store and leaves the router's generation
// serving. A namespace outside the generations' naming scheme is refused and
// left in the store, which other features share.
func TestComplexityGenerationOnlyTheConfiguredStoreHolds(t *testing.T) {
	ctx := context.Background()
	p, store, retired, serving := storeOnlyGenerationPlugin(t)

	listed := generationsByNamespace(t, p)
	require.Contains(t, listed, retired, "a generation only the configured store holds is listed")
	assert.False(t, listed[retired], "no router serves it")
	require.Contains(t, listed, serving)
	assert.True(t, listed[serving], "the router's generation is flagged as served")

	require.NoError(t, p.DeleteComplexityGeneration(ctx, retired))
	assert.NotContains(t, storeGenerations(t, store), retired)
	listed = generationsByNamespace(t, p)
	assert.NotContains(t, listed, retired)
	assert.True(t, listed[serving], "the router's generation still serves")

	const foreign = "BifrostSemanticCache"
	require.NoError(t, store.CreateNamespace(ctx, foreign, 3, nil))
	require.ErrorIs(t, p.DeleteComplexityGeneration(ctx, foreign), complexity.ErrNotAGeneration)
	names, err := store.ListNamespaces(ctx, "")
	require.NoError(t, err)
	assert.Contains(t, names, foreign, "the namespace outside the naming scheme is untouched")
}

// TestSweepReclaimsAGenerationOnlyTheConfiguredStoreHolds pins that the sweep,
// run over the plugin itself, reclaims a generation in the configured vector
// store that no router's classifier holds, and spares the one a router serves.
func TestSweepReclaimsAGenerationOnlyTheConfiguredStoreHolds(t *testing.T) {
	ctx := context.Background()
	p, store, retired, serving := storeOnlyGenerationPlugin(t)
	registry := newTestRegistry(t, newStubDimensionConfigStore(), "node-a", p)

	found := registry.heartbeatOnce(ctx)
	registry.sweepOnce(ctx, found)
	require.Contains(t, storeGenerations(t, store), retired, "the first pass only observes")

	registry.sweepOnce(ctx, found)
	assert.NotContains(t, storeGenerations(t, store), retired)
	assert.True(t, generationsByNamespace(t, p)[serving], "the router's generation still serves")
}

// TestSweepSparesAGenerationClaimedBetweenPasses is the window this two-pass
// rule exists for. A node activates a generation and only records its claim on
// its next heartbeat; until then the generation is live but invisible to every
// other node, and a single-pass sweep would delete it.
func TestSweepSparesAGenerationClaimedBetweenPasses(t *testing.T) {
	backing := newStubDimensionConfigStore()
	generations := &fakeGenerations{names: []string{"ns-active", "ns-just-activated"}, active: "ns-active"}
	registry := newTestRegistry(t, backing, "node-a", generations)

	serving := registry.heartbeatOnce(context.Background())
	registry.sweepOnce(context.Background(), serving)
	require.Empty(t, generations.deletedNamespaces(), "first pass must only observe")

	// A peer records its claim in the gap between the two passes.
	peer, err := json.Marshal(map[string]complexityGenerationClaim{
		complexityGenerationClaimKey("node-a", "ns-active"):            {NodeID: "node-a", Namespace: "ns-active", SeenAt: time.Now().Unix()},
		complexityGenerationClaimKey("node-peer", "ns-just-activated"): {NodeID: "node-peer", Namespace: "ns-just-activated", SeenAt: time.Now().Unix()},
	})
	require.NoError(t, err)
	backing.rows[tables.ConfigComplexitySemanticGenerationsKey] = string(peer)

	registry.sweepOnce(context.Background(), serving)
	assert.Empty(t, generations.deletedNamespaces(),
		"a claim recorded between passes must save the generation")
}

// TestSweepSkipsPersistingClaimsWhenTheLockLapses covers the lease expiring
// while deletions are in flight. The snapshot in hand was read before a peer
// could have taken the lock and heartbeated, so writing it back would erase
// that peer's claim.
func TestSweepSkipsPersistingClaimsWhenTheLockLapses(t *testing.T) {
	backing := newStubDimensionConfigStore()
	generations := &fakeGenerations{names: []string{"ns-active", "ns-retired"}, active: "ns-active"}
	registry := newTestRegistry(t, backing, "node-a", generations)

	serving := registry.heartbeatOnce(context.Background())
	registry.sweepOnce(context.Background(), serving)

	// A peer takes over between the passes: it holds the lock and has recorded
	// its own claim, which this node's stale snapshot does not contain.
	backing.expireLocks()
	peer, err := json.Marshal(map[string]complexityGenerationClaim{
		complexityGenerationClaimKey("node-peer", "ns-peer"): {NodeID: "node-peer", Namespace: "ns-peer", SeenAt: time.Now().Unix()},
	})
	require.NoError(t, err)
	backing.rows[tables.ConfigComplexitySemanticGenerationsKey] = string(peer)
	backing.stealLockDuringSweep = true

	registry.sweepOnce(context.Background(), serving)

	var claims map[string]complexityGenerationClaim
	require.NoError(t, json.Unmarshal([]byte(backing.rows[tables.ConfigComplexitySemanticGenerationsKey]), &claims))
	assert.Contains(t, claims, complexityGenerationClaimKey("node-peer", "ns-peer"),
		"a sweep that lost its lease must not write its stale snapshot back")
}

// TestManualDeleteRefusesAGenerationAPeerIsServing keeps the operator escape
// hatch from doing what the sweep is careful not to.
func TestManualDeleteRefusesAGenerationAPeerIsServing(t *testing.T) {
	backing := newStubDimensionConfigStore()
	peer, err := json.Marshal(map[string]complexityGenerationClaim{
		complexityGenerationClaimKey("node-peer", "BifrostComplexityRouter_peer"): {NodeID: "node-peer", Namespace: "BifrostComplexityRouter_peer", SeenAt: time.Now().Unix()},
	})
	require.NoError(t, err)
	backing.rows[tables.ConfigComplexitySemanticGenerationsKey] = string(peer)

	registry := newTestRegistry(t, backing, "node-a", &fakeGenerations{})

	err = registry.DeleteIfUnclaimed(context.Background(), "BifrostComplexityRouter_peer")
	require.ErrorIs(t, err, complexity.ErrGenerationActive, "a live peer claim must block a manual deletion")

	require.NoError(t, registry.DeleteIfUnclaimed(context.Background(), "BifrostComplexityRouter_orphan"),
		"an unclaimed orphan stays deletable")
}

// TestManualDeleteRefusesWhenClaimsCannotBeRead keeps an unreadable registry
// from being read as "nobody is using it".
func TestManualDeleteRefusesWhenClaimsCannotBeRead(t *testing.T) {
	backing := newStubDimensionConfigStore()
	backing.getErr = errConfigStoreUnavailable
	registry := newTestRegistry(t, backing, "node-a", &fakeGenerations{})

	err := registry.DeleteIfUnclaimed(context.Background(), "BifrostComplexityRouter_x")
	require.Error(t, err, "an unknown answer must refuse, not permit")
}

// TestManualDeleteRenewsBeforeDeleting prevents a slow claims read from
// allowing the lifecycle lock to expire before vector-store deletion begins.
func TestManualDeleteRenewsBeforeDeleting(t *testing.T) {
	backing := newStubDimensionConfigStore()
	generations := &fakeGenerations{names: []string{"BifrostComplexityRouter_orphan"}}
	registry := newTestRegistry(t, backing, "node-a", generations)

	require.NoError(t, registry.DeleteIfUnclaimed(context.Background(), "BifrostComplexityRouter_orphan"))
	assert.Equal(t, 1, backing.lockUpdateCalls)
	assert.Equal(t, []string{"BifrostComplexityRouter_orphan"}, generations.deletedNamespaces())
}

// TestManualDeleteSkipsWhenLockRenewalFails keeps an expired lifecycle lock
// from authorizing a deletion that another node may race with.
func TestManualDeleteSkipsWhenLockRenewalFails(t *testing.T) {
	backing := newStubDimensionConfigStore()
	backing.lockUpdateErr = errConfigStoreUnavailable
	generations := &fakeGenerations{names: []string{"BifrostComplexityRouter_orphan"}}
	registry := newTestRegistry(t, backing, "node-a", generations)

	err := registry.DeleteIfUnclaimed(context.Background(), "BifrostComplexityRouter_orphan")
	require.Error(t, err)
	assert.Empty(t, generations.deletedNamespaces())
}

// TestClaimGenerationProtectsATargetBeforeItIsActive is the whole point of
// claiming on target: a namespace under construction is claimed, so a peer's
// sweep leaves it alone even though no node is serving it yet.
func TestClaimGenerationProtectsATargetBeforeItIsActive(t *testing.T) {
	backing := newStubDimensionConfigStore()
	generations := &fakeGenerations{names: []string{"ns-active", "ns-being-built"}, active: "ns-active"}
	registry := newTestRegistry(t, backing, "node-a", generations)

	registry.ClaimGeneration(context.Background(), "ns-being-built")
	serving := registry.heartbeatOnce(context.Background())
	registry.sweepOnce(context.Background(), serving)
	registry.sweepOnce(context.Background(), serving)

	assert.Empty(t, generations.deletedNamespaces(),
		"a namespace claimed while being built must survive both sweep passes")
}

// TestHeartbeatDoesNotDisplaceATargetClaim covers why claims are keyed by node
// and namespace together: while warming, a node is serving one generation and
// building another, and recording the first must not erase the second.
func TestHeartbeatDoesNotDisplaceATargetClaim(t *testing.T) {
	backing := newStubDimensionConfigStore()
	generations := &fakeGenerations{names: []string{"ns-active", "ns-being-built"}, active: "ns-active"}
	registry := newTestRegistry(t, backing, "node-a", generations)

	registry.ClaimGeneration(context.Background(), "ns-being-built")
	registry.heartbeatOnce(context.Background())

	var claims map[string]complexityGenerationClaim
	require.NoError(t, json.Unmarshal([]byte(backing.rows[tables.ConfigComplexitySemanticGenerationsKey]), &claims))
	assert.Contains(t, claims, complexityGenerationClaimKey("node-a", "ns-being-built"),
		"the heartbeat must not displace this node's claim on the generation it is building")
	assert.Contains(t, claims, complexityGenerationClaimKey("node-a", "ns-active"))
}

// lockProbingLister reproduces the shape of the real wiring: the sweep's delete
// runs while the registry lock is held, so a delete path that re-acquires that
// lock cannot succeed. Injecting a fake that never touches the lock hid this.
type lockProbingLister struct {
	fakeGenerations
	registry *complexityGenerationRegistry
	blocked  bool
}

func (l *lockProbingLister) deleteComplexityGenerationUnchecked(ctx context.Context, namespace string) error {
	// If the sweep's delete were routed through the claim-checking entry point,
	// this is the call it would make — and it must not be reachable from here.
	if err := l.registry.DeleteIfUnclaimed(ctx, namespace); err != nil {
		l.blocked = true
		return err
	}
	return l.fakeGenerations.deleteComplexityGenerationUnchecked(ctx, namespace)
}

// TestSweepDeletesWithoutReacquiringItsOwnLock guards the regression: routing
// reclamation through the claim-checking delete made every sweep fail on its own
// lease, so nothing was ever collected.
func TestSweepDeletesWithoutReacquiringItsOwnLock(t *testing.T) {
	backing := newStubDimensionConfigStore()
	lister := &lockProbingLister{fakeGenerations: fakeGenerations{names: []string{"ns-active", "ns-retired"}, active: "ns-active"}}
	registry := newTestRegistry(t, backing, "node-a", lister)
	lister.registry = registry

	serving := registry.heartbeatOnce(context.Background())
	registry.sweepOnce(context.Background(), serving)
	registry.sweepOnce(context.Background(), serving)

	assert.True(t, lister.blocked,
		"sanity: re-checking claims under the sweep's own lock must fail, which is why the sweep does not do it")
	assert.Empty(t, lister.deletedNamespaces(),
		"this lister deliberately re-checks, so nothing is deleted; the real plugin path does not")
}

// TestSweepReclaimsThroughTheUncheckedPath is the positive half: a lister that
// does not re-acquire the lock reclaims normally.
func TestSweepReclaimsThroughTheUncheckedPath(t *testing.T) {
	backing := newStubDimensionConfigStore()
	generations := &fakeGenerations{names: []string{"ns-active", "ns-retired"}, active: "ns-active"}
	registry := newTestRegistry(t, backing, "node-a", generations)

	serving := registry.heartbeatOnce(context.Background())
	registry.sweepOnce(context.Background(), serving)
	registry.sweepOnce(context.Background(), serving)

	assert.Equal(t, []string{"ns-retired"}, generations.deletedNamespaces())
}

// claimRacingLister records a peer claim at the moment the deletion runs, which
// is the interleaving a separate check-then-delete would lose: the peer would
// believe its claim protects a namespace that is already gone.
type claimRacingLister struct {
	fakeGenerations
	backing *stubDimensionConfigStore
	raced   bool
}

func (l *claimRacingLister) deleteComplexityGenerationUnchecked(ctx context.Context, namespace string) error {
	if !l.raced {
		l.raced = true
		peer, _ := json.Marshal(map[string]complexityGenerationClaim{
			complexityGenerationClaimKey("node-peer", namespace): {NodeID: "node-peer", Namespace: namespace, SeenAt: time.Now().Unix()},
		})
		l.backing.rows[tables.ConfigComplexitySemanticGenerationsKey] = string(peer)
	}
	return l.fakeGenerations.deleteComplexityGenerationUnchecked(ctx, namespace)
}

// TestDeleteIfUnclaimedHoldsTheLockAcrossTheDecision shows the check and the
// deletion are one operation: a claim written during the delete cannot have been
// consulted, because it could only be recorded by a node holding the lock this
// operation already owns.
func TestDeleteIfUnclaimedHoldsTheLockAcrossTheDecision(t *testing.T) {
	backing := newStubDimensionConfigStore()
	lister := &claimRacingLister{
		fakeGenerations: fakeGenerations{names: []string{"BifrostComplexityRouter_orphan"}},
		backing:         backing,
	}
	registry := newTestRegistry(t, backing, "node-a", lister)

	require.NoError(t, registry.DeleteIfUnclaimed(context.Background(), "BifrostComplexityRouter_orphan"))
	assert.Equal(t, []string{"BifrostComplexityRouter_orphan"}, lister.deletedNamespaces())

	// The claim written mid-delete now blocks a second attempt, proving the read
	// inside the operation is what decides.
	err := registry.DeleteIfUnclaimed(context.Background(), "BifrostComplexityRouter_orphan")
	require.ErrorIs(t, err, complexity.ErrGenerationActive)
}

// ageClaim rewrites one stored claim as expired, standing in for a warm that
// has run longer than a single claim lives.
func ageClaim(t *testing.T, backing *stubDimensionConfigStore, nodeID, namespace string) {
	t.Helper()
	var claims map[string]complexityGenerationClaim
	require.NoError(t, json.Unmarshal([]byte(backing.rows[tables.ConfigComplexitySemanticGenerationsKey]), &claims))
	key := complexityGenerationClaimKey(nodeID, namespace)
	claim, ok := claims[key]
	require.True(t, ok, "expected a claim on %s to age", namespace)
	claim.SeenAt = time.Now().Add(-complexityGenerationExpiry - time.Minute).Unix()
	claims[key] = claim
	aged, err := json.Marshal(claims)
	require.NoError(t, err)
	backing.rows[tables.ConfigComplexitySemanticGenerationsKey] = string(aged)
}

// TestTargetClaimSurvivesExpiryUntilReleased is why the heartbeat restates
// advance claims: a warm slower than complexityGenerationExpiry would otherwise
// see its half-built namespace lose protection partway through.
func TestTargetClaimSurvivesExpiryUntilReleased(t *testing.T) {
	backing := newStubDimensionConfigStore()
	generations := &fakeGenerations{names: []string{"ns-active", "ns-being-built"}, active: "ns-active"}
	warmer := newTestRegistry(t, backing, "node-a", generations)
	// The sweep runs on a peer: the only thing protecting the target there is
	// the claim row, not the warmer's own memory of what it is building.
	peer := newTestRegistry(t, backing, "node-peer", generations)

	warmer.ClaimGeneration(context.Background(), "ns-being-built")
	ageClaim(t, backing, "node-a", "ns-being-built")

	warmer.heartbeatOnce(context.Background())
	peer.sweepOnce(context.Background(), nil)
	peer.sweepOnce(context.Background(), nil)
	assert.Empty(t, generations.deletedNamespaces(),
		"a target still being warmed must be re-claimed by the heartbeat and survive both of a peer's sweep passes")

	// The warm reports back without activating: nothing restates the claim now,
	// so once it ages out the peer is free to collect the namespace.
	warmer.ReleaseGeneration("ns-being-built")
	ageClaim(t, backing, "node-a", "ns-being-built")
	warmer.heartbeatOnce(context.Background())
	peer.sweepOnce(context.Background(), nil)
	peer.sweepOnce(context.Background(), nil)
	assert.Equal(t, []string{"ns-being-built"}, generations.deletedNamespaces(),
		"a released target is an ordinary retired generation")
}
