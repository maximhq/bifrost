package vectorstore

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	ChromemTestTimeout   = 30 * time.Second
	ChromemTestNamespace = "chromem_test_collection"
	ChromemTestDimension = 384
)

// ChromemTestSetup provides utilities for chromem store testing.
// Chromem is embedded, so unlike the other backends these tests need no
// external server and no testing.Short() gating.
type ChromemTestSetup struct {
	Store  *ChromemStore
	Logger schemas.Logger
	Config ChromemConfig
	ctx    context.Context
	cancel context.CancelFunc
}

// NewChromemTestSetup creates a new memory-only test setup for chromem tests.
func NewChromemTestSetup(t *testing.T) *ChromemTestSetup {
	return newChromemTestSetupWithConfig(t, ChromemConfig{})
}

func newChromemTestSetupWithConfig(t *testing.T, config ChromemConfig) *ChromemTestSetup {
	logger := bifrost.NewDefaultLogger(schemas.LogLevelInfo)
	ctx, cancel := context.WithTimeout(context.Background(), ChromemTestTimeout)

	store, err := newChromemStore(ctx, &config, logger)
	require.NoError(t, err, "Failed to create chromem store")

	setup := &ChromemTestSetup{
		Store:  store,
		Logger: logger,
		Config: config,
		ctx:    ctx,
		cancel: cancel,
	}
	setup.ensureNamespaceExists(t)
	return setup
}

// Cleanup releases test resources.
func (ts *ChromemTestSetup) Cleanup(t *testing.T) {
	defer ts.cancel()
	err := ts.Store.DeleteNamespace(ts.ctx, ChromemTestNamespace)
	assert.NoError(t, err, "Failed to delete test namespace")
	err = ts.Store.Close(ts.ctx, "")
	assert.NoError(t, err, "Failed to close store")
}

func (ts *ChromemTestSetup) ensureNamespaceExists(t *testing.T) {
	err := ts.Store.CreateNamespace(ts.ctx, ChromemTestNamespace, ChromemTestDimension, map[string]VectorStoreProperties{
		"key":      {DataType: VectorStorePropertyTypeString, Description: "Cache key"},
		"type":     {DataType: VectorStorePropertyTypeString, Description: "Entry type"},
		"size":     {DataType: VectorStorePropertyTypeInteger, Description: "Entry size"},
		"public":   {DataType: VectorStorePropertyTypeBoolean, Description: "Is public"},
		"tags":     {DataType: VectorStorePropertyTypeStringArray, Description: "Tags"},
		"content":  {DataType: VectorStorePropertyTypeString, Description: "Content"},
		"category": {DataType: VectorStorePropertyTypeString, Description: "Category"},
	})
	require.NoError(t, err, "Failed to create test namespace")
}

func TestChromemConfig_Validation(t *testing.T) {
	logger := bifrost.NewDefaultLogger(schemas.LogLevelInfo)
	ctx := context.Background()

	tests := []struct {
		name        string
		config      *ChromemConfig
		expectError bool
	}{
		{name: "nil config", config: nil, expectError: true},
		{name: "empty config (memory-only)", config: &ChromemConfig{}, expectError: false},
		{name: "persistent path", config: &ChromemConfig{Path: filepath.Join(t.TempDir(), "chromem")}, expectError: false},
		{name: "compressed persistent path", config: &ChromemConfig{Path: filepath.Join(t.TempDir(), "chromem"), Compress: true}, expectError: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store, err := newChromemStore(ctx, tt.config, logger)
			if tt.expectError {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.NoError(t, store.Ping(ctx))
		})
	}

	t.Run("path is an existing file", func(t *testing.T) {
		filePath := filepath.Join(t.TempDir(), "not-a-dir")
		require.NoError(t, os.WriteFile(filePath, []byte("x"), 0o600))
		_, err := newChromemStore(ctx, &ChromemConfig{Path: filePath}, logger)
		assert.Error(t, err)
	})
}

func TestChromemStore_Integration(t *testing.T) {
	ts := NewChromemTestSetup(t)
	defer ts.Cleanup(t)

	id1 := generateUUID()
	id2 := generateUUID()
	embedding1 := generateTestEmbedding(ChromemTestDimension)
	embedding2 := generateSimilarEmbedding(embedding1, 0.9)

	err := ts.Store.Add(ts.ctx, ChromemTestNamespace, id1, embedding1, map[string]interface{}{
		"key":     "entry-1",
		"type":    "chat",
		"size":    int64(128),
		"public":  true,
		"tags":    []string{"alpha", "beta"},
		"content": "hello world",
	})
	require.NoError(t, err)

	err = ts.Store.Add(ts.ctx, ChromemTestNamespace, id2, embedding2, map[string]interface{}{
		"key":    "entry-2",
		"type":   "completion",
		"size":   int64(256),
		"public": false,
	})
	require.NoError(t, err)

	// GetChunk round-trips typed metadata.
	result, err := ts.Store.GetChunk(ts.ctx, ChromemTestNamespace, id1)
	require.NoError(t, err)
	assert.Equal(t, id1, result.ID)
	assert.Equal(t, "entry-1", result.Properties["key"])
	assert.Equal(t, int64(128), result.Properties["size"])
	assert.Equal(t, true, result.Properties["public"])
	assert.Equal(t, []string{"alpha", "beta"}, result.Properties["tags"])

	// GetChunks skips missing IDs.
	results, err := ts.Store.GetChunks(ts.ctx, ChromemTestNamespace, []string{id1, "missing-id", id2})
	require.NoError(t, err)
	assert.Len(t, results, 2)

	// GetAll returns both entries.
	all, cursor, err := ts.Store.GetAll(ts.ctx, ChromemTestNamespace, nil, nil, nil, 100)
	require.NoError(t, err)
	assert.Nil(t, cursor)
	assert.Len(t, all, 2)

	// GetAll with select fields projects properties.
	all, _, err = ts.Store.GetAll(ts.ctx, ChromemTestNamespace, nil, []string{"key"}, nil, 100)
	require.NoError(t, err)
	for _, res := range all {
		assert.Contains(t, res.Properties, "key")
		assert.NotContains(t, res.Properties, "type")
	}

	// Upsert overwrites in place.
	err = ts.Store.Add(ts.ctx, ChromemTestNamespace, id1, embedding1, map[string]interface{}{"key": "entry-1-updated"})
	require.NoError(t, err)
	result, err = ts.Store.GetChunk(ts.ctx, ChromemTestNamespace, id1)
	require.NoError(t, err)
	assert.Equal(t, "entry-1-updated", result.Properties["key"])
}

func TestChromemStore_Filtering(t *testing.T) {
	ts := NewChromemTestSetup(t)
	defer ts.Cleanup(t)

	base := generateTestEmbedding(ChromemTestDimension)
	for i, meta := range []map[string]interface{}{
		{"key": "a", "type": "chat", "size": int64(10), "public": true, "tags": []string{"x", "y"}, "content": "the quick brown fox"},
		{"key": "b", "type": "chat", "size": int64(20), "public": false, "tags": []string{"y", "z"}, "content": "lazy dog"},
		{"key": "c", "type": "completion", "size": int64(30), "public": true, "content": "quick start guide"},
	} {
		require.NoError(t, ts.Store.Add(ts.ctx, ChromemTestNamespace, fmt.Sprintf("doc-%d", i), generateSimilarEmbedding(base, 0.95), meta))
	}

	tests := []struct {
		name     string
		queries  []Query
		expected int
	}{
		{"equal", []Query{{Field: "type", Operator: QueryOperatorEqual, Value: "chat"}}, 2},
		{"not equal", []Query{{Field: "type", Operator: QueryOperatorNotEqual, Value: "chat"}}, 1},
		{"greater than", []Query{{Field: "size", Operator: QueryOperatorGreaterThan, Value: 10}}, 2},
		{"less than or equal", []Query{{Field: "size", Operator: QueryOperatorLessThanOrEqual, Value: 20}}, 2},
		{"boolean equal", []Query{{Field: "public", Operator: QueryOperatorEqual, Value: true}}, 2},
		{"like substring", []Query{{Field: "content", Operator: QueryOperatorLike, Value: "quick"}}, 2},
		{"like wildcard", []Query{{Field: "content", Operator: QueryOperatorLike, Value: "the%fox"}}, 1},
		{"contains any", []Query{{Field: "tags", Operator: QueryOperatorContainsAny, Value: []string{"z", "nope"}}}, 1},
		{"contains all", []Query{{Field: "tags", Operator: QueryOperatorContainsAll, Value: []string{"x", "y"}}}, 1},
		{"is null", []Query{{Field: "tags", Operator: QueryOperatorIsNull}}, 1},
		{"is not null", []Query{{Field: "tags", Operator: QueryOperatorIsNotNull}}, 2},
		{"combined", []Query{
			{Field: "type", Operator: QueryOperatorEqual, Value: "chat"},
			{Field: "public", Operator: QueryOperatorEqual, Value: true},
		}, 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			results, _, err := ts.Store.GetAll(ts.ctx, ChromemTestNamespace, tt.queries, nil, nil, 100)
			require.NoError(t, err)
			assert.Len(t, results, tt.expected)
		})
	}
}

func TestChromemStore_VectorSearch(t *testing.T) {
	ts := NewChromemTestSetup(t)
	defer ts.Cleanup(t)

	// Deterministic vectors: cosine similarity is exactly 0.9 for "near"
	// (0.9*e0 + sqrt(1-0.81)*e1) and exactly 0 for the orthogonal "far" (e1).
	queryVector := make([]float32, ChromemTestDimension)
	queryVector[0] = 1
	near := make([]float32, ChromemTestDimension)
	near[0] = 0.9
	near[1] = 0.43589
	far := make([]float32, ChromemTestDimension)
	far[1] = 1

	require.NoError(t, ts.Store.Add(ts.ctx, ChromemTestNamespace, "near", near, map[string]interface{}{"key": "near", "type": "chat"}))
	require.NoError(t, ts.Store.Add(ts.ctx, ChromemTestNamespace, "far", far, map[string]interface{}{"key": "far", "type": "chat"}))

	results, err := ts.Store.GetNearest(ts.ctx, ChromemTestNamespace, queryVector, nil, nil, -1.0, 10)
	require.NoError(t, err)
	require.Len(t, results, 2)
	assert.Equal(t, "near", results[0].ID, "nearest result should rank first")
	require.NotNil(t, results[0].Score)

	// A threshold between the two similarities excludes the orthogonal vector.
	results, err = ts.Store.GetNearest(ts.ctx, ChromemTestNamespace, queryVector, nil, nil, 0.5, 10)
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, "near", results[0].ID)
	require.NotNil(t, results[0].Score)
	assert.InDelta(t, 0.9, *results[0].Score, 0.01)

	// Filters apply on top of similarity.
	results, err = ts.Store.GetNearest(ts.ctx, ChromemTestNamespace, queryVector,
		[]Query{{Field: "key", Operator: QueryOperatorEqual, Value: "far"}}, nil, -1.0, 10)
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, "far", results[0].ID)

	// Empty namespace returns no results, not an error.
	require.NoError(t, ts.Store.CreateNamespace(ts.ctx, "chromem_empty_ns", ChromemTestDimension, nil))
	defer func() { _ = ts.Store.DeleteNamespace(ts.ctx, "chromem_empty_ns") }()
	results, err = ts.Store.GetNearest(ts.ctx, "chromem_empty_ns", queryVector, nil, nil, -1.0, 10)
	require.NoError(t, err)
	assert.Empty(t, results)
}

func TestChromemStore_Pagination(t *testing.T) {
	ts := NewChromemTestSetup(t)
	defer ts.Cleanup(t)

	base := generateTestEmbedding(ChromemTestDimension)
	for i := 0; i < 5; i++ {
		require.NoError(t, ts.Store.Add(ts.ctx, ChromemTestNamespace, fmt.Sprintf("page-doc-%d", i),
			generateSimilarEmbedding(base, 0.9), map[string]interface{}{"key": fmt.Sprintf("k-%d", i)}))
	}

	seen := make(map[string]bool)
	var cursor *string
	pages := 0
	for {
		results, next, err := ts.Store.GetAll(ts.ctx, ChromemTestNamespace, nil, nil, cursor, 2)
		require.NoError(t, err)
		for _, res := range results {
			assert.False(t, seen[res.ID], "duplicate result across pages: %s", res.ID)
			seen[res.ID] = true
		}
		pages++
		if next == nil {
			break
		}
		cursor = next
	}
	assert.Len(t, seen, 5)
	assert.Equal(t, 3, pages)

	// Invalid cursor errors instead of silently rescanning.
	badCursor := "not-a-number"
	_, _, err := ts.Store.GetAll(ts.ctx, ChromemTestNamespace, nil, nil, &badCursor, 2)
	assert.Error(t, err)

	// A caller-supplied limit is unbounded, so offset+limit can overflow int64
	// and wrap negative. Nothing downstream catches that: the end > total check
	// is false for a negative end, and the slice bounds then panic. Every page
	// past the first is reachable this way, since it needs a non-zero cursor.
	hugeLimit := int64(math.MaxInt64)
	firstCursor := "1"
	results, next, err := ts.Store.GetAll(ts.ctx, ChromemTestNamespace, nil, nil, &firstCursor, hugeLimit)
	require.NoError(t, err)
	assert.Nil(t, next, "a limit past the end leaves nothing to page to")
	assert.Len(t, results, 4, "an oversized limit returns the remainder, not a panic")
}

// A paged read enumerates the namespace once and pages through what that
// matched. Re-enumerating on every page cost a full similarity scan per page,
// and an offset into a namespace that shrank between pages skipped documents
// that were still there. Documents deleted mid-read are skipped without
// leaving a page short, and one added mid-read is not read, as a snapshot
// would have it.
func TestChromemStore_GetAllPagesFromOneSnapshot(t *testing.T) {
	ts := NewChromemTestSetup(t)
	defer ts.Cleanup(t)
	store := ts.Store

	for i := 0; i < 10; i++ {
		require.NoError(t, store.Add(ts.ctx, ChromemTestNamespace, fmt.Sprintf("snap-doc-%02d", i), generateTestEmbedding(ChromemTestDimension), map[string]interface{}{"key": i}))
	}
	first, cursor, err := store.GetAll(ts.ctx, ChromemTestNamespace, nil, nil, nil, 3)
	require.NoError(t, err)
	require.Len(t, first, 3)
	require.NotNil(t, cursor)
	require.Len(t, store.snapshots, 1, "the first page keeps what it matched for the rest")

	require.NoError(t, store.Delete(ts.ctx, ChromemTestNamespace, "snap-doc-01"))
	require.NoError(t, store.Delete(ts.ctx, ChromemTestNamespace, "snap-doc-04"))
	require.NoError(t, store.Delete(ts.ctx, ChromemTestNamespace, "snap-doc-05"))
	require.NoError(t, store.Add(ts.ctx, ChromemTestNamespace, "snap-doc-10", generateTestEmbedding(ChromemTestDimension), map[string]interface{}{"key": 99}))

	seen := map[string]bool{}
	for _, result := range first {
		seen[result.ID] = true
	}
	var sizes []int
	for cursor != nil {
		var page []SearchResult
		page, cursor, err = store.GetAll(ts.ctx, ChromemTestNamespace, nil, nil, cursor, 3)
		require.NoError(t, err)
		sizes = append(sizes, len(page))
		for _, result := range page {
			require.False(t, seen[result.ID], "read twice: %s", result.ID)
			seen[result.ID] = true
		}
	}
	for _, id := range []string{"snap-doc-02", "snap-doc-03", "snap-doc-06", "snap-doc-07", "snap-doc-08", "snap-doc-09"} {
		require.True(t, seen[id], "%s was in the namespace throughout and was skipped", id)
	}
	require.False(t, seen["snap-doc-04"] || seen["snap-doc-05"], "a document deleted mid-read is not returned")
	require.False(t, seen["snap-doc-10"], "a document added mid-read is not in the snapshot")
	require.Equal(t, []int{3, 2}, sizes, "a deletion does not leave a page short before the end")
	require.Empty(t, store.snapshots, "the last page drops the snapshot")

	// A snapshot that has gone - expired, evicted, or another process's - is
	// rebuilt and read from the same offset.
	gone := "no-such-snapshot:2"
	page, _, err := store.GetAll(ts.ctx, ChromemTestNamespace, nil, nil, &gone, 2)
	require.NoError(t, err)
	require.Equal(t, []string{"snap-doc-03", "snap-doc-06"}, []string{page[0].ID, page[1].ID})

	// Reads abandoned after their first page are bounded in what they keep.
	for i := 0; i < chromemMaxSnapshots+4; i++ {
		_, next, err := store.GetAll(ts.ctx, ChromemTestNamespace, nil, nil, nil, 1)
		require.NoError(t, err)
		require.NotNil(t, next)
	}
	require.Len(t, store.snapshots, chromemMaxSnapshots)
}

// A paging read hands back the stored vectors only when it is asked to, the
// same opt-in the Weaviate backend honours: a listing that wants ids must not
// carry a vector per row, and a caller that needs them must get what was
// stored.
func TestChromemStore_GetAllIncludesVectorsOnRequest(t *testing.T) {
	ts := NewChromemTestSetup(t)
	defer ts.Cleanup(t)

	stored := map[string][]float32{}
	for i := 0; i < 3; i++ {
		id := fmt.Sprintf("vector-doc-%d", i)
		embedding := make([]float32, ChromemTestDimension)
		embedding[i] = 1
		stored[id] = append([]float32(nil), embedding...)
		require.NoError(t, ts.Store.Add(ts.ctx, ChromemTestNamespace, id, embedding, map[string]interface{}{"key": id}))
	}

	plain, _, err := ts.Store.GetAll(ts.ctx, ChromemTestNamespace, nil, nil, nil, 10)
	require.NoError(t, err)
	require.Len(t, plain, 3)
	for _, result := range plain {
		assert.Nil(t, result.Vector, "vectors are opt-in")
	}

	withVectors, _, err := ts.Store.GetAll(WithIncludeVectors(ts.ctx), ChromemTestNamespace, nil, nil, nil, 10)
	require.NoError(t, err)
	require.Len(t, withVectors, 3)
	for _, result := range withVectors {
		assert.Equal(t, stored[result.ID], result.Vector)
	}

	// A caller that writes into a returned vector must not reach the stored
	// embedding.
	for _, result := range withVectors {
		for index := range result.Vector {
			result.Vector[index] = 42
		}
	}
	again, _, err := ts.Store.GetAll(WithIncludeVectors(ts.ctx), ChromemTestNamespace, nil, nil, nil, 10)
	require.NoError(t, err)
	require.Len(t, again, 3)
	for _, result := range again {
		assert.Equal(t, stored[result.ID], result.Vector, "a returned vector aliases the stored embedding")
	}

	// Vectors are copied per page, so a page reached by cursor is copied too,
	// and the page cannot be resliced into the uncopied rows past it.
	first, cursor, err := ts.Store.GetAll(WithIncludeVectors(ts.ctx), ChromemTestNamespace, nil, nil, nil, 1)
	require.NoError(t, err)
	require.Len(t, first, 1)
	require.NotNil(t, cursor)
	assert.Equal(t, 1, cap(first), "the page's capacity ends at the page")
	second, _, err := ts.Store.GetAll(WithIncludeVectors(ts.ctx), ChromemTestNamespace, nil, nil, cursor, 1)
	require.NoError(t, err)
	require.Len(t, second, 1)
	for index := range second[0].Vector {
		second[0].Vector[index] = 42
	}
	again, _, err = ts.Store.GetAll(WithIncludeVectors(ts.ctx), ChromemTestNamespace, nil, nil, nil, 10)
	require.NoError(t, err)
	for _, result := range again {
		assert.Equal(t, stored[result.ID], result.Vector, "a vector from a later page aliases the stored embedding")
	}
}

// BenchmarkChromemStore_GetAllPageWithVectors pages a large namespace with
// vectors, the shape of the topic clustering run: only the page's vectors
// should be copied, not every matching document's.
func BenchmarkChromemStore_GetAllPageWithVectors(b *testing.B) {
	ctx := context.Background()
	store, err := newChromemStore(ctx, &ChromemConfig{}, bifrost.NewDefaultLogger(schemas.LogLevelError))
	require.NoError(b, err)
	require.NoError(b, store.CreateNamespace(ctx, ChromemTestNamespace, ChromemTestDimension, nil))
	for i := 0; i < 2000; i++ {
		require.NoError(b, store.Add(ctx, ChromemTestNamespace, fmt.Sprintf("doc-%05d", i), generateTestEmbedding(ChromemTestDimension), map[string]interface{}{"key": i}))
	}
	vectorCtx := WithIncludeVectors(ctx)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, _, err := store.GetAll(vectorCtx, ChromemTestNamespace, nil, nil, nil, 100); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkChromemStore_GetAllFullReadWithVectors reads a whole namespace page
// by page, as a topics run on Chromem does. Its cost should grow with the
// namespace, not with the namespace times the number of pages.
func BenchmarkChromemStore_GetAllFullReadWithVectors(b *testing.B) {
	ctx := context.Background()
	store, err := newChromemStore(ctx, &ChromemConfig{}, bifrost.NewDefaultLogger(schemas.LogLevelError))
	require.NoError(b, err)
	require.NoError(b, store.CreateNamespace(ctx, ChromemTestNamespace, ChromemTestDimension, nil))
	for i := 0; i < 2000; i++ {
		require.NoError(b, store.Add(ctx, ChromemTestNamespace, fmt.Sprintf("doc-%05d", i), generateTestEmbedding(ChromemTestDimension), map[string]interface{}{"key": i}))
	}
	vectorCtx := WithIncludeVectors(ctx)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		var cursor *string
		for {
			_, next, err := store.GetAll(vectorCtx, ChromemTestNamespace, nil, nil, cursor, 200)
			if err != nil {
				b.Fatal(err)
			}
			if next == nil {
				break
			}
			cursor = next
		}
	}
}

func TestChromemStore_DimensionHandling(t *testing.T) {
	ts := NewChromemTestSetup(t)
	defer ts.Cleanup(t)

	namespace := "chromem_dimension_test"
	require.NoError(t, ts.Store.CreateNamespace(ts.ctx, namespace, 512, nil))

	// Mismatched embedding dimension is rejected.
	err := ts.Store.Add(ts.ctx, namespace, "doc-1", generateTestEmbedding(384), nil)
	assert.Error(t, err)

	// Recreate at a different dimension.
	require.NoError(t, ts.Store.DeleteNamespace(ts.ctx, namespace))
	require.NoError(t, ts.Store.CreateNamespace(ts.ctx, namespace, 384, nil))
	defer func() { _ = ts.Store.DeleteNamespace(ts.ctx, namespace) }()

	embedding := generateTestEmbedding(384)
	require.NoError(t, ts.Store.Add(ts.ctx, namespace, "doc-1", embedding, map[string]interface{}{"key": "v"}))
	results, err := ts.Store.GetNearest(ts.ctx, namespace, embedding, nil, nil, 0.0, 10)
	require.NoError(t, err)
	assert.Len(t, results, 1)

	// Invalid dimensions are rejected at namespace creation.
	assert.Error(t, ts.Store.CreateNamespace(ts.ctx, "chromem_bad_dim", 0, nil))
	assert.Error(t, ts.Store.CreateNamespace(ts.ctx, "chromem_bad_dim", -1, nil))
	assert.Error(t, ts.Store.CreateNamespace(ts.ctx, "chromem_bad_dim", maxChromemDimension+1, nil))
}

// TestChromemStore_CreateNamespaceRejectsDimensionChange pins the guard every store shares: a
// collection that already holds vectors of one size cannot be reopened at another. chromem keeps
// no dimension of its own, so the stored vectors are what is compared.
func TestChromemStore_CreateNamespaceRejectsDimensionChange(t *testing.T) {
	ts := NewChromemTestSetup(t)
	defer ts.Cleanup(t)

	namespace := "chromem_dimension_guard"
	defer func() { _ = ts.Store.DeleteNamespace(ts.ctx, namespace) }()

	require.NoError(t, ts.Store.CreateNamespace(ts.ctx, namespace, 512, nil))
	// An empty collection has no vectors to compare, so reopening it at another size is allowed.
	require.NoError(t, ts.Store.CreateNamespace(ts.ctx, namespace, 384, nil))
	require.NoError(t, ts.Store.CreateNamespace(ts.ctx, namespace, 512, nil))

	require.NoError(t, ts.Store.Add(ts.ctx, namespace, "doc-1", generateTestEmbedding(512), map[string]interface{}{"key": "v"}))
	require.NoError(t, ts.Store.CreateNamespace(ts.ctx, namespace, 512, nil))

	err := ts.Store.CreateNamespace(ts.ctx, namespace, 384, nil)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrDimensionMismatch)

	// CheckNamespaceDimension answers what CreateNamespace would, without creating anything.
	err = ts.Store.CheckNamespaceDimension(ts.ctx, namespace, 384)
	assert.ErrorIs(t, err, ErrDimensionMismatch)
	assert.NoError(t, ts.Store.CheckNamespaceDimension(ts.ctx, namespace, 512))
	absent := namespace + "_absent"
	assert.NoError(t, ts.Store.CheckNamespaceDimension(ts.ctx, absent, 384))
	listed, err := ts.Store.ListNamespaces(ts.ctx, absent)
	require.NoError(t, err)
	assert.Empty(t, listed, "checking a namespace that does not exist must not create it")

	// A dimension above the store's cap is refused before the probe that compares it is allocated.
	err = ts.Store.CheckNamespaceDimension(ts.ctx, namespace, maxChromemDimension+1)
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrDimensionMismatch)
	assert.Contains(t, err.Error(), fmt.Sprintf("dimension must be at most %d", maxChromemDimension))
}

// TestChromemStore_DeleteMissingIDSucceeds pins deleting an id that was never written as a no-op,
// the contract every store shares so clearing an unknown cache entry is not a server error.
func TestChromemStore_DeleteMissingIDSucceeds(t *testing.T) {
	ts := NewChromemTestSetup(t)
	defer ts.Cleanup(t)

	assert.NoError(t, ts.Store.Delete(ts.ctx, ChromemTestNamespace, "never-written"))
}

func TestChromemStore_ErrorHandling(t *testing.T) {
	ts := NewChromemTestSetup(t)
	defer ts.Cleanup(t)

	// Empty IDs are rejected.
	err := ts.Store.Add(ts.ctx, ChromemTestNamespace, "", generateTestEmbedding(ChromemTestDimension), nil)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "id is required")

	_, err = ts.Store.GetChunk(ts.ctx, ChromemTestNamespace, "")
	assert.Error(t, err)

	err = ts.Store.Delete(ts.ctx, ChromemTestNamespace, "")
	assert.Error(t, err)

	// Missing embedding is rejected (RequiresVectors is true).
	err = ts.Store.Add(ts.ctx, ChromemTestNamespace, "doc-x", nil, nil)
	assert.Error(t, err)

	// Missing chunk surfaces ErrNotFound.
	_, err = ts.Store.GetChunk(ts.ctx, ChromemTestNamespace, "missing-id")
	assert.Error(t, err)
	assert.ErrorIs(t, err, ErrNotFound)
	assert.Contains(t, err.Error(), "not found")

	// Deleting a missing document is idempotent.
	assert.NoError(t, ts.Store.Delete(ts.ctx, ChromemTestNamespace, "missing-id"))

	// Deleting a missing namespace is idempotent.
	assert.NoError(t, ts.Store.DeleteNamespace(ts.ctx, "chromem_never_created"))

	// Enumerating a missing namespace is ErrNotFound, not an empty result: a
	// namespace that was never created must not read back as an empty one.
	_, _, err = ts.Store.GetAll(ts.ctx, "chromem_never_created", nil, nil, nil, 100)
	assert.ErrorIs(t, err, ErrNotFound)
	_, err = ts.Store.DeleteAll(ts.ctx, "chromem_never_created", nil)
	assert.ErrorIs(t, err, ErrNotFound)

	// An existing but empty namespace still enumerates to nothing.
	require.NoError(t, ts.Store.CreateNamespace(ts.ctx, "chromem_empty_ns", ChromemTestDimension, nil))
	empty, cursor, err := ts.Store.GetAll(ts.ctx, "chromem_empty_ns", nil, nil, nil, 100)
	require.NoError(t, err)
	assert.Empty(t, empty)
	assert.Nil(t, cursor)
}

func TestChromemStore_DeleteOperations(t *testing.T) {
	ts := NewChromemTestSetup(t)
	defer ts.Cleanup(t)

	base := generateTestEmbedding(ChromemTestDimension)
	for i := 0; i < 4; i++ {
		entryType := "chat"
		if i%2 == 1 {
			entryType = "completion"
		}
		require.NoError(t, ts.Store.Add(ts.ctx, ChromemTestNamespace, fmt.Sprintf("del-doc-%d", i),
			generateSimilarEmbedding(base, 0.9), map[string]interface{}{"type": entryType}))
	}

	// Single delete.
	require.NoError(t, ts.Store.Delete(ts.ctx, ChromemTestNamespace, "del-doc-0"))
	_, err := ts.Store.GetChunk(ts.ctx, ChromemTestNamespace, "del-doc-0")
	assert.ErrorIs(t, err, ErrNotFound)

	// Filtered DeleteAll only removes matches.
	results, err := ts.Store.DeleteAll(ts.ctx, ChromemTestNamespace, []Query{{Field: "type", Operator: QueryOperatorEqual, Value: "completion"}})
	require.NoError(t, err)
	assert.Len(t, results, 2)
	for _, res := range results {
		assert.Equal(t, DeleteStatusSuccess, res.Status)
	}

	// A non-matching filter must not delete anything.
	results, err = ts.Store.DeleteAll(ts.ctx, ChromemTestNamespace, []Query{{Field: "type", Operator: QueryOperatorEqual, Value: "no-such-type"}})
	require.NoError(t, err)
	assert.Empty(t, results)

	remaining, _, err := ts.Store.GetAll(ts.ctx, ChromemTestNamespace, nil, nil, nil, 100)
	require.NoError(t, err)
	assert.Len(t, remaining, 1)

	// Unfiltered DeleteAll clears the namespace.
	_, err = ts.Store.DeleteAll(ts.ctx, ChromemTestNamespace, nil)
	require.NoError(t, err)
	remaining, _, err = ts.Store.GetAll(ts.ctx, ChromemTestNamespace, nil, nil, nil, 100)
	require.NoError(t, err)
	assert.Empty(t, remaining)
}

func TestChromemStore_Persistence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "chromem-data")
	logger := bifrost.NewDefaultLogger(schemas.LogLevelInfo)
	ctx := context.Background()

	embedding := generateTestEmbedding(ChromemTestDimension)

	store1, err := newChromemStore(ctx, &ChromemConfig{Path: path}, logger)
	require.NoError(t, err)
	require.NoError(t, store1.CreateNamespace(ctx, ChromemTestNamespace, ChromemTestDimension, nil))
	require.NoError(t, store1.Add(ctx, ChromemTestNamespace, "persistent-doc", embedding, map[string]interface{}{
		"key":  "persisted",
		"size": int64(42),
	}))
	require.NoError(t, store1.Close(ctx, ""))

	// Reopen from disk with a fresh store.
	store2, err := newChromemStore(ctx, &ChromemConfig{Path: path}, logger)
	require.NoError(t, err)

	// GetChunk works before CreateNamespace (no enumeration needed).
	result, err := store2.GetChunk(ctx, ChromemTestNamespace, "persistent-doc")
	require.NoError(t, err)
	assert.Equal(t, "persisted", result.Properties["key"])
	assert.Equal(t, int64(42), result.Properties["size"])

	// Enumeration requires the dimension, which is only known after
	// CreateNamespace — the documented startup contract.
	_, _, err = store2.GetAll(ctx, ChromemTestNamespace, nil, nil, nil, 100)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "dimension not set")

	require.NoError(t, store2.CreateNamespace(ctx, ChromemTestNamespace, ChromemTestDimension, nil))
	all, _, err := store2.GetAll(ctx, ChromemTestNamespace, nil, nil, nil, 100)
	require.NoError(t, err)
	assert.Len(t, all, 1)

	results, err := store2.GetNearest(ctx, ChromemTestNamespace, embedding, nil, nil, 0.9, 10)
	require.NoError(t, err)
	assert.Len(t, results, 1)
}

func TestChromemStore_InterfaceCompliance(t *testing.T) {
	var _ VectorStore = (*ChromemStore)(nil)
}

func TestVectorStoreFactory_Chromem(t *testing.T) {
	logger := bifrost.NewDefaultLogger(schemas.LogLevelInfo)
	ctx := context.Background()

	config := &Config{
		Enabled: true,
		Type:    VectorStoreTypeChromem,
		Config:  ChromemConfig{},
	}
	store, err := NewVectorStore(ctx, config, logger)
	require.NoError(t, err)
	_, ok := store.(*ChromemStore)
	assert.True(t, ok, "expected *ChromemStore from factory")
	assert.True(t, store.RequiresVectors())

	// JSON round-trip through Config.UnmarshalJSON, including a missing
	// config block (valid for chromem).
	var parsed Config
	require.NoError(t, parsed.UnmarshalJSON([]byte(`{"enabled": true, "type": "chromem", "config": {"path": "", "compress": false}}`)))
	assert.Equal(t, VectorStoreTypeChromem, parsed.Type)
	_, ok = parsed.Config.(ChromemConfig)
	assert.True(t, ok)

	var parsedNoConfig Config
	require.NoError(t, parsedNoConfig.UnmarshalJSON([]byte(`{"enabled": true, "type": "chromem"}`)))
	store, err = NewVectorStore(ctx, &parsedNoConfig, logger)
	require.NoError(t, err)
	assert.NotNil(t, store)
}
