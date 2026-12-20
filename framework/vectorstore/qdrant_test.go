package vectorstore

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	QdrantTestTimeout          = 30 * time.Second
	QdrantTestCollectionPrefix = "bifrost-test-collection"
	QdrantTestDefaultHost      = "localhost"
	QdrantTestDefaultPort      = "6334"
	QdrantTestDimension        = 384
)

// QdrantTestSetup holds a store and the collections one test created. Every
// collection name carries a suffix made for this setup, so two runs against the
// same Qdrant never share or delete each other's collections.
type QdrantTestSetup struct {
	Store      *QdrantStore
	Logger     schemas.Logger
	Config     QdrantConfig
	Collection string // the main collection of this setup
	created    []string
	ctx        context.Context
	cancel     context.CancelFunc
}

// NewQdrantTestSetup connects to the Qdrant named by QDRANT_HOST and QDRANT_PORT
// and creates a main collection only this setup uses.
func NewQdrantTestSetup(t *testing.T) *QdrantTestSetup {
	host := schemas.NewSecretVar(getEnvWithDefault("QDRANT_HOST", QdrantTestDefaultHost))
	port := schemas.NewSecretVar(getEnvWithDefault("QDRANT_PORT", QdrantTestDefaultPort))
	apiKey := schemas.NewSecretVar(os.Getenv("QDRANT_API_KEY"))
	useTLS := schemas.NewSecretVar(os.Getenv("QDRANT_USE_TLS"))

	config := QdrantConfig{
		Host:   *host,
		Port:   *port,
		APIKey: *apiKey,
		UseTLS: *useTLS,
	}

	logger := bifrost.NewDefaultLogger(schemas.LogLevelInfo)
	ctx, cancel := context.WithTimeout(context.Background(), QdrantTestTimeout)

	store, err := newQdrantStore(ctx, &config, logger)
	if err != nil {
		cancel()
		t.Fatalf("Failed to create Qdrant store: %v", err)
	}

	setup := &QdrantTestSetup{
		Store:  store,
		Logger: logger,
		Config: config,
		ctx:    ctx,
		cancel: cancel,
	}

	setup.Collection = setup.newCollectionName(QdrantTestCollectionPrefix)
	setup.ensureCollectionExists(t)

	return setup
}

// newCollectionName returns base with a suffix unique to this call and records
// it, so Cleanup deletes it and nothing else.
func (ts *QdrantTestSetup) newCollectionName(base string) string {
	name := base + "-" + generateUUID()
	ts.created = append(ts.created, name)
	return name
}

// Cleanup deletes every collection this setup named, and only those, then
// closes the store.
func (ts *QdrantTestSetup) Cleanup(t *testing.T) {
	defer ts.cancel()

	ctx, cancel := context.WithTimeout(context.Background(), QdrantTestTimeout)
	defer cancel()
	for _, name := range ts.created {
		if err := ts.Store.DeleteNamespace(ctx, name); err != nil {
			t.Logf("Warning: Failed to delete test collection %s: %v", name, err)
		}
	}

	if err := ts.Store.Close(ctx, ts.Collection); err != nil {
		t.Logf("Warning: Failed to close store: %v", err)
	}
}

// ensureCollectionExists creates the setup's main collection with the
// properties the tests filter on.
func (ts *QdrantTestSetup) ensureCollectionExists(t *testing.T) {
	properties := map[string]VectorStoreProperties{
		"key": {
			DataType: VectorStorePropertyTypeString,
		},
		"type": {
			DataType: VectorStorePropertyTypeString,
		},
		"test_type": {
			DataType: VectorStorePropertyTypeString,
		},
		"size": {
			DataType: VectorStorePropertyTypeInteger,
		},
		"public": {
			DataType: VectorStorePropertyTypeBoolean,
		},
		"author": {
			DataType: VectorStorePropertyTypeString,
		},
		"request_hash": {
			DataType: VectorStorePropertyTypeString,
		},
		"user": {
			DataType: VectorStorePropertyTypeString,
		},
		"lang": {
			DataType: VectorStorePropertyTypeString,
		},
		"category": {
			DataType: VectorStorePropertyTypeString,
		},
		"content": {
			DataType: VectorStorePropertyTypeString,
		},
		"response": {
			DataType: VectorStorePropertyTypeString,
		},
	}

	err := ts.Store.CreateNamespace(ts.ctx, ts.Collection, QdrantTestDimension, properties)
	if err != nil {
		t.Fatalf("Failed to create collection %q: %v", ts.Collection, err)
	}
	t.Logf("Created test collection: %s", ts.Collection)
}

func TestQdrantConfig_Validation(t *testing.T) {
	logger := bifrost.NewDefaultLogger(schemas.LogLevelInfo)
	ctx := context.Background()

	tests := []struct {
		name        string
		config      QdrantConfig
		expectError bool
		errorMsg    string
	}{
		{
			name: "valid config",
			config: QdrantConfig{
				Host: *schemas.NewSecretVar("localhost"),
				Port: *schemas.NewSecretVar("6334"),
			},
			expectError: false,
		},
		{
			name: "missing host",
			config: QdrantConfig{
				Port: *schemas.NewSecretVar("6334"),
			},
			expectError: true,
			errorMsg:    "qdrant host is required",
		},
		{
			name: "missing port uses default",
			config: QdrantConfig{
				Host: *schemas.NewSecretVar("localhost"),
			},
			expectError: false, // Port defaults to 6334 via CoerceInt fallback
		},
		{
			name: "with api key",
			config: QdrantConfig{
				Host:   *schemas.NewSecretVar("cluster.qdrant.io"),
				Port:   *schemas.NewSecretVar("6334"),
				APIKey: *schemas.NewSecretVar("test-key"),
			},
			expectError: false,
		},
		{
			name: "with tls",
			config: QdrantConfig{
				Host:   *schemas.NewSecretVar("localhost"),
				Port:   *schemas.NewSecretVar("6334"),
				UseTLS: *schemas.NewSecretVar("true"),
			},
			expectError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store, err := newQdrantStore(ctx, &tt.config, logger)

			if tt.expectError {
				assert.Error(t, err)
				assert.Nil(t, store)
				if tt.errorMsg != "" {
					assert.Contains(t, err.Error(), tt.errorMsg)
				}
			} else {
				if err != nil {
					assert.Contains(t, err.Error(), "failed to connect")
				}
			}
		})
	}
}

func TestParsePointID(t *testing.T) {
	tests := []struct {
		name        string
		id          string
		expectError bool
	}{
		{
			name:        "valid UUID",
			id:          "550e8400-e29b-41d4-a716-446655440000",
			expectError: false,
		},
		{
			name:        "invalid UUID",
			id:          "not-a-uuid",
			expectError: true,
		},
		{
			name:        "empty string",
			id:          "",
			expectError: true,
		},
		{
			name:        "numeric string",
			id:          "12345",
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pointID, err := parsePointID(tt.id)

			if tt.expectError {
				assert.Error(t, err)
				assert.Nil(t, pointID)
			} else {
				assert.NoError(t, err)
				assert.NotNil(t, pointID)
			}
		})
	}
}

func TestBuildQdrantFilter(t *testing.T) {
	tests := []struct {
		name     string
		queries  []Query
		expected bool
	}{
		{
			name:     "empty queries",
			queries:  []Query{},
			expected: false,
		},
		{
			name: "single string query",
			queries: []Query{
				{Field: "category", Operator: QueryOperatorEqual, Value: "tech"},
			},
			expected: true,
		},
		{
			name: "single numeric query",
			queries: []Query{
				{Field: "size", Operator: QueryOperatorGreaterThan, Value: 1000},
			},
			expected: true,
		},
		{
			name: "multiple queries (AND)",
			queries: []Query{
				{Field: "category", Operator: QueryOperatorEqual, Value: "tech"},
				{Field: "public", Operator: QueryOperatorEqual, Value: true},
			},
			expected: true,
		},
		{
			name: "null checks",
			queries: []Query{
				{Field: "author", Operator: QueryOperatorIsNull, Value: nil},
			},
			expected: true,
		},
		{
			name: "not null checks",
			queries: []Query{
				{Field: "author", Operator: QueryOperatorIsNotNull, Value: nil},
			},
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := buildQdrantFilter(tt.queries)

			if tt.expected {
				assert.NotNil(t, result)
			} else {
				assert.Nil(t, result)
			}
		})
	}
}

func TestQdrantStore_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration tests in short mode")
	}

	setup := NewQdrantTestSetup(t)
	defer setup.Cleanup(t)

	err := setup.Store.Ping(setup.ctx)
	require.NoError(t, err)

	key := generateUUID()
	err = setup.Store.Add(setup.ctx, setup.Collection, key, generateTestEmbedding(QdrantTestDimension), map[string]interface{}{"type": "document"})
	require.NoError(t, err)

	result, err := setup.Store.GetChunk(setup.ctx, setup.Collection, key)
	require.NoError(t, err)
	assert.Equal(t, "document", result.Properties["type"])

	keys := []string{generateUUID(), generateUUID()}
	for i, k := range keys {
		err = setup.Store.Add(setup.ctx, setup.Collection, k, generateTestEmbedding(QdrantTestDimension), map[string]interface{}{"type": i})
		require.NoError(t, err)
	}

	results, err := setup.Store.GetChunks(setup.ctx, setup.Collection, keys)
	require.NoError(t, err)
	assert.Len(t, results, 2)
}

func TestQdrantStore_Filtering(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration tests in short mode")
	}

	setup := NewQdrantTestSetup(t)
	defer setup.Cleanup(t)

	for i := 0; i < 3; i++ {
		metadata := map[string]interface{}{"type": "pdf", "public": true}
		if i == 1 {
			metadata["type"] = "docx"
			metadata["public"] = false
		}
		err := setup.Store.Add(setup.ctx, setup.Collection, generateUUID(), generateTestEmbedding(QdrantTestDimension), metadata)
		require.NoError(t, err)
	}

	queries := []Query{{Field: "type", Operator: QueryOperatorEqual, Value: "pdf"}}
	results, _, err := setup.Store.GetAll(setup.ctx, setup.Collection, queries, []string{"type"}, nil, 10)
	require.NoError(t, err)
	assert.Len(t, results, 2)

	multiQuery := []Query{
		{Field: "type", Operator: QueryOperatorEqual, Value: "pdf"},
		{Field: "public", Operator: QueryOperatorEqual, Value: true},
	}
	results, _, err = setup.Store.GetAll(setup.ctx, setup.Collection, multiQuery, []string{"type"}, nil, 10)
	require.NoError(t, err)
	assert.Len(t, results, 2)
}

func TestQdrantStore_VectorSearch(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration tests in short mode")
	}

	setup := NewQdrantTestSetup(t)
	defer setup.Cleanup(t)

	emb := generateTestEmbedding(QdrantTestDimension)
	err := setup.Store.Add(setup.ctx, setup.Collection, generateUUID(), emb, map[string]interface{}{"type": "tech"})
	require.NoError(t, err)

	err = setup.Store.Add(setup.ctx, setup.Collection, generateUUID(), generateTestEmbedding(QdrantTestDimension), map[string]interface{}{"type": "sports"})
	require.NoError(t, err)

	results, err := setup.Store.GetNearest(setup.ctx, setup.Collection, emb, nil, []string{"type"}, 0.1, 10)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, len(results), 1)
	require.NotNil(t, results[0].Score)

	queries := []Query{{Field: "type", Operator: QueryOperatorEqual, Value: "tech"}}
	results, err = setup.Store.GetNearest(setup.ctx, setup.Collection, emb, queries, []string{"type"}, 0.1, 10)
	require.NoError(t, err)
	for _, result := range results {
		assert.Equal(t, "tech", result.Properties["type"])
	}
}

func TestQdrantStore_InterfaceCompliance(t *testing.T) {
	var _ VectorStore = (*QdrantStore)(nil)
}

func TestVectorStoreFactory_Qdrant(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration tests in short mode")
	}

	logger := bifrost.NewDefaultLogger(schemas.LogLevelInfo)

	host := schemas.NewSecretVar(getEnvWithDefault("QDRANT_HOST", QdrantTestDefaultHost))
	port := schemas.NewSecretVar(getEnvWithDefault("QDRANT_PORT", QdrantTestDefaultPort))
	apiKey := schemas.NewSecretVar(os.Getenv("QDRANT_API_KEY"))

	config := &Config{
		Enabled: true,
		Type:    VectorStoreTypeQdrant,
		Config: QdrantConfig{
			Host:   *host,
			Port:   *port,
			APIKey: *apiKey,
		},
	}

	store, err := NewVectorStore(context.Background(), config, logger)
	if err != nil {
		t.Skipf("Could not create Qdrant store: %v", err)
	}
	defer store.Close(context.Background(), QdrantTestCollectionPrefix)

	qdrantStore, ok := store.(*QdrantStore)
	assert.True(t, ok)
	assert.NotNil(t, qdrantStore)
}

func TestQdrantStore_DimensionHandling(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration tests in short mode")
	}

	setup := NewQdrantTestSetup(t)
	defer setup.Cleanup(t)

	testCollection := setup.newCollectionName("TestDim")
	props := map[string]VectorStoreProperties{"type": {DataType: VectorStorePropertyTypeString}}

	err := setup.Store.CreateNamespace(setup.ctx, testCollection, 512, props)
	require.NoError(t, err)

	err = setup.Store.Add(setup.ctx, testCollection, generateUUID(), generateTestEmbedding(512), map[string]interface{}{"type": "test"})
	require.NoError(t, err)

	err = setup.Store.DeleteNamespace(setup.ctx, testCollection)
	require.NoError(t, err)

	err = setup.Store.CreateNamespace(setup.ctx, testCollection, QdrantTestDimension, props)
	require.NoError(t, err)

	emb := generateTestEmbedding(QdrantTestDimension)
	err = setup.Store.Add(setup.ctx, testCollection, generateUUID(), emb, map[string]interface{}{"type": "test"})
	require.NoError(t, err)

	results, err := setup.Store.GetNearest(setup.ctx, testCollection, emb, nil, []string{"type"}, 0.8, 10)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, len(results), 1)

	setup.Store.DeleteNamespace(setup.ctx, testCollection)
}

func TestQdrantStore_ErrorHandling(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration tests in short mode")
	}

	setup := NewQdrantTestSetup(t)
	defer setup.Cleanup(t)

	_, err := setup.Store.GetChunk(setup.ctx, setup.Collection, generateUUID())
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "not found")

	err = setup.Store.Add(setup.ctx, setup.Collection, "", generateTestEmbedding(QdrantTestDimension), map[string]interface{}{"type": "test"})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "id is required")

	err = setup.Store.Add(setup.ctx, setup.Collection, "not-a-uuid", generateTestEmbedding(QdrantTestDimension), map[string]interface{}{"type": "test"})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "invalid id format")

	err = setup.Store.Delete(setup.ctx, setup.Collection, "")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "id is required")

	err = setup.Store.Delete(setup.ctx, setup.Collection, "not-a-uuid")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "invalid id format")
}

// TestQdrantStore_CreateNamespaceRejectsDimensionChange pins the guard every store shares and the
// sentinel callers use to tell a configuration mistake apart from a store failure.
func TestQdrantStore_CreateNamespaceRejectsDimensionChange(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration tests in short mode")
	}

	setup := NewQdrantTestSetup(t)
	defer setup.Cleanup(t)

	collection := setup.newCollectionName("TestDimGuard")
	props := map[string]VectorStoreProperties{"type": {DataType: VectorStorePropertyTypeString}}

	require.NoError(t, setup.Store.CreateNamespace(setup.ctx, collection, 512, props))
	require.NoError(t, setup.Store.CreateNamespace(setup.ctx, collection, 512, props))

	err := setup.Store.CreateNamespace(setup.ctx, collection, 1024, props)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrDimensionMismatch)
	assert.Contains(t, err.Error(), "already exists with dimension 512 but config requires 1024")
}

// TestQdrantStore_GetNearestScoresCosineSimilarity pins GetNearest's threshold and score to cosine
// similarity, the scale every store uses.
func TestQdrantStore_GetNearestScoresCosineSimilarity(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration tests in short mode")
	}

	setup := NewQdrantTestSetup(t)
	defer setup.Cleanup(t)

	collection := setup.newCollectionName("TestCosineScore")
	props := map[string]VectorStoreProperties{"label": {DataType: VectorStorePropertyTypeString}}
	require.NoError(t, setup.Store.CreateNamespace(setup.ctx, collection, 2, props))

	require.NoError(t, setup.Store.Add(setup.ctx, collection, generateUUID(), unitVectorAtCosine(2, 0.9), map[string]interface{}{"label": "close"}))
	require.NoError(t, setup.Store.Add(setup.ctx, collection, generateUUID(), unitVectorAtCosine(2, 0.7), map[string]interface{}{"label": "far"}))

	results, err := setup.Store.GetNearest(setup.ctx, collection, unitVectorAtCosine(2, 1), nil, []string{"label"}, 0.8, 10)
	require.NoError(t, err)
	require.Len(t, results, 1, "only the vector at cosine 0.9 clears a 0.8 threshold")
	assert.Equal(t, "close", results[0].Properties["label"])
	require.NotNil(t, results[0].Score)
	assert.InDelta(t, 0.9, *results[0].Score, 1e-3)
}

// TestQdrantStore_DeleteMissingIDSucceeds pins deleting an id that was never written as a no-op,
// the contract every store shares so clearing an unknown cache entry is not a server error.
func TestQdrantStore_DeleteMissingIDSucceeds(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration tests in short mode")
	}

	setup := NewQdrantTestSetup(t)
	defer setup.Cleanup(t)

	props := map[string]VectorStoreProperties{"type": {DataType: VectorStorePropertyTypeString}}
	require.NoError(t, setup.Store.CreateNamespace(setup.ctx, setup.Collection, QdrantTestDimension, props))
	assert.NoError(t, setup.Store.Delete(setup.ctx, setup.Collection, generateUUID()))
}

// TestQdrantStore_DeleteFromMissingCollectionSucceeds pins deleting from a collection that does not
// exist as a no-op, as it is on every other store: the caller wanted the point absent, and it is.
func TestQdrantStore_DeleteFromMissingCollectionSucceeds(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration tests in short mode")
	}

	setup := NewQdrantTestSetup(t)
	defer setup.Cleanup(t)

	// A name no run has created, so the collection is missing without deleting anything.
	collection := setup.newCollectionName("TestDeleteFromMissingCollection")
	assert.NoError(t, setup.Store.Delete(setup.ctx, collection, generateUUID()))
}

// TestQdrantTestSetupNamesCollectionsPerSetup pins that each setup names its
// collections with a suffix of its own and that Cleanup's list holds only the
// names that setup made, so parallel runs against one Qdrant never delete each
// other's collections. Needs no Qdrant.
func TestQdrantTestSetupNamesCollectionsPerSetup(t *testing.T) {
	a, b := &QdrantTestSetup{}, &QdrantTestSetup{}
	aMain, bMain := a.newCollectionName(QdrantTestCollectionPrefix), b.newCollectionName(QdrantTestCollectionPrefix)
	aDim := a.newCollectionName("TestDim")

	assert.NotEqual(t, aMain, bMain, "two setups must never share a collection")
	assert.NotEqual(t, QdrantTestCollectionPrefix, aMain, "the shared fixed name must never be used")
	assert.True(t, strings.HasPrefix(aMain, QdrantTestCollectionPrefix+"-"), aMain)
	assert.True(t, strings.HasPrefix(aDim, "TestDim-"), aDim)
	assert.Equal(t, []string{aMain, aDim}, a.created, "a deletes only what it named")
	assert.Equal(t, []string{bMain}, b.created, "b deletes only what it named")
}
