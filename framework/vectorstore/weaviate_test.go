package vectorstore

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	weaviate "github.com/weaviate/weaviate-go-client/v6"
	"github.com/weaviate/weaviate-go-client/v6/collections"
	"github.com/weaviate/weaviate-go-client/v6/collections/compression"
	"github.com/weaviate/weaviate-go-client/v6/collections/vectorindex"
	"github.com/weaviate/weaviate-go-client/v6/data"
	"github.com/weaviate/weaviate-go-client/v6/query/filter"
	"github.com/weaviate/weaviate-go-client/v6/types"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Test constants
const (
	TestTimeout        = 30 * time.Second
	TestClassName      = "TestWeaviate"
	TestEmbeddingDim   = 384
	DefaultTestScheme  = "http"
	DefaultTestHost    = "localhost:9000"
	DefaultTestTimeout = 10 * time.Second
)

// TestSetup provides common test infrastructure
type TestSetup struct {
	Store  *WeaviateStore
	Logger schemas.Logger
	Config WeaviateConfig
	ctx    context.Context
	cancel context.CancelFunc
}

// NewTestSetup creates a test setup with environment-driven configuration
func NewTestSetup(t testing.TB) *TestSetup {
	// Get configuration from environment variables
	scheme := getEnvWithDefault("WEAVIATE_SCHEME", DefaultTestScheme)
	host := schemas.NewSecretVar(getEnvWithDefault("WEAVIATE_HOST", DefaultTestHost))

	timeoutStr := getEnvWithDefault("WEAVIATE_TIMEOUT", "10s")
	timeout, err := time.ParseDuration(timeoutStr)
	if err != nil {
		timeout = DefaultTestTimeout
	}

	config := WeaviateConfig{
		Scheme:  scheme,
		Host:    host,
		APIKey:  schemas.NewSecretVar("env.WEAVIATE_API_KEY"),
		Timeout: schemas.Duration(timeout),
	}
	// Without WEAVIATE_GRPC_HOST the store derives the gRPC endpoint from the
	// host (port 50051), which the compose stack exposes.
	if grpcHost := getEnvWithDefault("WEAVIATE_GRPC_HOST", ""); grpcHost != "" {
		config.GrpcConfig = &WeaviateGrpcConfig{Host: schemas.NewSecretVar(grpcHost), Secured: scheme == "https"}
	}

	logger := bifrost.NewDefaultLogger(schemas.LogLevelInfo)
	ctx, cancel := context.WithTimeout(context.Background(), TestTimeout)

	store, err := newWeaviateStore(ctx, &config, logger)
	if err != nil {
		cancel()
		t.Fatalf("Failed to create Weaviate store: %v", err)
	}

	setup := &TestSetup{
		Store:  store,
		Logger: logger,
		Config: config,
		ctx:    ctx,
		cancel: cancel,
	}

	// Ensure class exists for integration tests
	if !testing.Short() {
		setup.ensureClassExists(t)
	}

	return setup
}

// Cleanup cleans up test resources
func (ts *TestSetup) Cleanup(t *testing.T) {
	defer ts.cancel()

	if !testing.Short() {
		// Clean up test data
		ts.cleanupTestData(t)
	}

	if err := ts.Store.Close(ts.ctx, TestClassName); err != nil {
		t.Logf("Warning: Failed to close store: %v", err)
	}
}

// ensureClassExists creates the test class in Weaviate. It is created through
// the REST schema API in the layout classes had before named vectors (one
// unnamed vector, word-tokenized text), so every integration test that uses it
// also checks that the store reads and writes classes created by earlier versions.
func (ts *TestSetup) ensureClassExists(t testing.TB) {
	exists, err := ts.Store.client.Collections.Exists(ts.ctx, TestClassName)
	if err == nil && exists {
		t.Logf("Class %s already exists", TestClassName)
		return
	}
	createLegacyWeaviateClass(t, ts.ctx, ts.Config, map[string]any{
		"class":           TestClassName,
		"vectorizer":      "none",
		"vectorIndexType": "hnsw",
		"vectorIndexConfig": map[string]any{
			"distance": "cosine",
		},
		"properties": []map[string]any{
			{"name": "key", "dataType": []string{"text"}},
			{"name": "test_type", "dataType": []string{"text"}},
			{"name": "size", "dataType": []string{"int"}},
			{"name": "public", "dataType": []string{"boolean"}},
		},
	})
}

// createLegacyWeaviateClass posts a class definition to the REST schema API.
// The v6 client creates only named-vector collections, so this is how a test
// builds a class the way earlier Bifrost versions did.
func createLegacyWeaviateClass(t testing.TB, ctx context.Context, cfg WeaviateConfig, class map[string]any) {
	t.Helper()
	body, err := json.Marshal(class)
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("%s://%s/v1/schema", cfg.Scheme, cfg.Host.GetValue()), bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	if key := secretValue(cfg.APIKey); key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK && !strings.Contains(string(respBody), "already exists") {
		t.Fatalf("create legacy class %v: %d %s", class["class"], resp.StatusCode, respBody)
	}
}

// cleanupTestData removes all test objects from the class
func (ts *TestSetup) cleanupTestData(t *testing.T) {
	// Delete all objects in the test class
	allTestKeys, _, err := ts.Store.GetAll(ts.ctx, TestClassName, []Query{}, []string{}, nil, 1000)
	if err != nil {
		t.Logf("Warning: Failed to get all test keys: %v", err)
		return
	}

	for _, key := range allTestKeys {
		err := ts.Store.Delete(ts.ctx, TestClassName, key.ID)
		if err != nil {
			t.Logf("Warning: Failed to delete test key %s: %v", key.ID, err)
		}
	}

	t.Logf("Cleaned up test class: %s", TestClassName)
}

// ============================================================================
// UNIT TESTS
// ============================================================================

// TestWeaviateConfig_Validation pins the configs the store refuses before it
// dials anything: each case fails in weaviateClientOptions or weaviateVectorConfig.
func TestWeaviateConfig_Validation(t *testing.T) {
	logger := bifrost.NewDefaultLogger(schemas.LogLevelError)
	ctx := context.Background()

	tests := []struct {
		name     string
		config   WeaviateConfig
		errorMsg string
	}{
		{"missing scheme", WeaviateConfig{Host: schemas.NewSecretVar("localhost:8080")}, "scheme is required"},
		{"missing host", WeaviateConfig{Scheme: "http"}, "host is required"},
		{"unknown scheme", WeaviateConfig{Scheme: "grpc", Host: schemas.NewSecretVar("localhost:8080")}, "scheme must be http or https"},
		{"invalid port", WeaviateConfig{Scheme: "http", Host: schemas.NewSecretVar("localhost:http")}, "invalid weaviate host"},
		{
			"secured gRPC over http",
			WeaviateConfig{Scheme: "http", Host: schemas.NewSecretVar("localhost:8080"), GrpcConfig: &WeaviateGrpcConfig{Host: schemas.NewSecretVar("localhost:50051"), Secured: true}},
			"requires scheme https",
		},
		{"negative timeout", WeaviateConfig{Scheme: "http", Host: schemas.NewSecretVar("localhost:8080"), Timeout: schemas.Duration(-time.Second)}, "must not be negative"},
		{
			"api key and auth",
			WeaviateConfig{Scheme: "http", Host: schemas.NewSecretVar("localhost:8080"), APIKey: schemas.NewSecretVar("key"), Auth: &WeaviateAuthConfig{BearerToken: schemas.NewSecretVar("token")}},
			"api_key and auth are exclusive",
		},
		{
			"bearer token with OIDC credentials",
			WeaviateConfig{Scheme: "http", Host: schemas.NewSecretVar("localhost:8080"), Auth: &WeaviateAuthConfig{BearerToken: schemas.NewSecretVar("token"), ClientSecret: schemas.NewSecretVar("secret")}},
			"cannot be combined",
		},
		{
			"username without password",
			WeaviateConfig{Scheme: "http", Host: schemas.NewSecretVar("localhost:8080"), Auth: &WeaviateAuthConfig{Username: schemas.NewSecretVar("user")}},
			"must be set together",
		},
		{"empty auth block", WeaviateConfig{Scheme: "http", Host: schemas.NewSecretVar("localhost:8080"), Auth: &WeaviateAuthConfig{}}, "auth needs"},
		{"unknown index type", WeaviateConfig{Scheme: "http", Host: schemas.NewSecretVar("localhost:8080"), VectorIndex: &WeaviateVectorIndexConfig{Type: "ivf"}}, "must be hnsw or flat"},
		{"hnsw settings on flat", WeaviateConfig{Scheme: "http", Host: schemas.NewSecretVar("localhost:8080"), VectorIndex: &WeaviateVectorIndexConfig{Type: "flat", Ef: 64}}, "apply to hnsw only"},
		{"negative ef_construction", WeaviateConfig{Scheme: "http", Host: schemas.NewSecretVar("localhost:8080"), VectorIndex: &WeaviateVectorIndexConfig{EfConstruction: -1}}, "must not be negative"},
		{"unknown compression", WeaviateConfig{Scheme: "http", Host: schemas.NewSecretVar("localhost:8080"), Compression: &WeaviateCompressionConfig{Type: "lz4"}}, "compression.type must be"},
		{"field of another compression", WeaviateConfig{Scheme: "http", Host: schemas.NewSecretVar("localhost:8080"), Compression: &WeaviateCompressionConfig{Type: "bq", Bits: 8}}, "compression.bits does not apply to bq"},
		{"pq on a flat index", WeaviateConfig{Scheme: "http", Host: schemas.NewSecretVar("localhost:8080"), VectorIndex: &WeaviateVectorIndexConfig{Type: "flat"}, Compression: &WeaviateCompressionConfig{Type: "pq"}}, "requires an hnsw index"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store, err := newWeaviateStore(ctx, &tt.config, logger)
			require.Error(t, err)
			assert.Nil(t, store)
			assert.Contains(t, err.Error(), tt.errorMsg)
		})
	}
}

// An unreachable server fails at startup, within the configured timeout.
func TestWeaviateConfig_UnreachableServerFailsAtStartup(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	host := strings.TrimPrefix(srv.URL, "http://")
	srv.Close()

	started := time.Now()
	_, err := newWeaviateStore(context.Background(), &WeaviateConfig{
		Scheme:  "http",
		Host:    schemas.NewSecretVar(host),
		Timeout: schemas.Duration(2 * time.Second),
	}, bifrost.NewDefaultLogger(schemas.LogLevelError))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to connect to weaviate")
	assert.Less(t, time.Since(started), 5*time.Second)
}

func TestWeaviateEndpoints(t *testing.T) {
	tests := []struct {
		name               string
		config             WeaviateConfig
		httpHost, httpPort string
		grpcHost, grpcPort string
	}{
		{
			name:     "self-hosted defaults gRPC to the REST host on 50051",
			config:   WeaviateConfig{Scheme: "http", Host: schemas.NewSecretVar("localhost:9000")},
			httpHost: "localhost", httpPort: "9000", grpcHost: "localhost", grpcPort: "50051",
		},
		{
			name:     "a host without a port uses the scheme's port",
			config:   WeaviateConfig{Scheme: "https", Host: schemas.NewSecretVar("weaviate.internal")},
			httpHost: "weaviate.internal", httpPort: "443", grpcHost: "weaviate.internal", grpcPort: "50051",
		},
		{
			name:     "Weaviate Cloud uses grpc-<host> on 443",
			config:   WeaviateConfig{Scheme: "https", Host: schemas.NewSecretVar("abc123.c0.europe-west3.gcp.weaviate.cloud")},
			httpHost: "abc123.c0.europe-west3.gcp.weaviate.cloud", httpPort: "443", grpcHost: "grpc-abc123.c0.europe-west3.gcp.weaviate.cloud", grpcPort: "443",
		},
		{
			name:     "legacy Weaviate Cloud domain",
			config:   WeaviateConfig{Scheme: "https", Host: schemas.NewSecretVar("cluster.weaviate.network")},
			httpHost: "cluster.weaviate.network", httpPort: "443", grpcHost: "grpc-cluster.weaviate.network", grpcPort: "443",
		},
		{
			name: "grpc_config host wins",
			config: WeaviateConfig{Scheme: "http", Host: schemas.NewSecretVar("localhost:8080"),
				GrpcConfig: &WeaviateGrpcConfig{Host: schemas.NewSecretVar("grpc.internal:6000")}},
			httpHost: "localhost", httpPort: "8080", grpcHost: "grpc.internal", grpcPort: "6000",
		},
		{
			name: "grpc_config host without a port uses the scheme's port",
			config: WeaviateConfig{Scheme: "https", Host: schemas.NewSecretVar("weaviate.internal"),
				GrpcConfig: &WeaviateGrpcConfig{Host: schemas.NewSecretVar("grpc.internal"), Secured: true}},
			httpHost: "weaviate.internal", httpPort: "443", grpcHost: "grpc.internal", grpcPort: "443",
		},
		{
			// Helm renders grpc_config with only secured when grpcHost is unset.
			name: "grpc_config without a host uses the default endpoint",
			config: WeaviateConfig{Scheme: "http", Host: schemas.NewSecretVar("weaviate:8080"),
				GrpcConfig: &WeaviateGrpcConfig{Secured: false}},
			httpHost: "weaviate", httpPort: "8080", grpcHost: "weaviate", grpcPort: "50051",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			secure := tt.config.Scheme == "https"
			httpHost, httpPort, err := splitWeaviateHost(tt.config.Host.GetValue(), secure)
			require.NoError(t, err)
			assert.Equal(t, tt.httpHost, httpHost)
			assert.Equal(t, tt.httpPort, httpPort)
			grpcHost, grpcPort, err := weaviateGRPCEndpoint(&tt.config, httpHost, secure, nil)
			require.NoError(t, err)
			assert.Equal(t, tt.grpcHost, grpcHost)
			assert.Equal(t, tt.grpcPort, grpcPort)
			_, _, err = weaviateClientOptions(context.Background(), &tt.config, "unknown", time.Second, nil)
			require.NoError(t, err)
		})
	}
}

func TestWeaviateAuthOption(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  WeaviateConfig
		want bool
	}{
		{"anonymous", WeaviateConfig{}, false},
		{"api key", WeaviateConfig{APIKey: schemas.NewSecretVar("key")}, true},
		{"bearer token", WeaviateConfig{Auth: &WeaviateAuthConfig{BearerToken: schemas.NewSecretVar("token")}}, true},
		{"empty api key is anonymous", WeaviateConfig{APIKey: schemas.NewSecretVar("")}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opt, err := weaviateAuthOption(context.Background(), &tc.cfg, weaviateOIDCEndpoint{})
			require.NoError(t, err)
			assert.Equal(t, tc.want, opt != nil)
		})
	}
}

func TestWeaviateVectorConfig(t *testing.T) {
	t.Run("defaults to HNSW, cosine, self-provided vectors and the server's compression", func(t *testing.T) {
		vc, err := weaviateVectorConfig(&WeaviateConfig{})
		require.NoError(t, err)
		assert.Equal(t, vectorindex.HNSW{Distance: vectorindex.DistanceCosine}, vc.Index)
		assert.Nil(t, vc.Compression)
		assert.False(t, vc.SkipDefaultCompression)
		assert.Equal(t, "none", vc.Vectorizer.Name())
	})
	t.Run("HNSW settings and RQ", func(t *testing.T) {
		vc, err := weaviateVectorConfig(&WeaviateConfig{
			VectorIndex: &WeaviateVectorIndexConfig{Type: "HNSW", Ef: 128, EfConstruction: 256, MaxConnections: 32},
			Compression: &WeaviateCompressionConfig{Type: "rq", Bits: 8, RescoreLimit: 50},
		})
		require.NoError(t, err)
		assert.Equal(t, vectorindex.HNSW{Distance: vectorindex.DistanceCosine, Ef: 128, EfConstruction: 256, MaxConnections: 32}, vc.Index)
		assert.Equal(t, compression.RQ{Bits: 8, RescoreLimit: 50}, vc.Compression)
	})
	t.Run("flat with BQ", func(t *testing.T) {
		vc, err := weaviateVectorConfig(&WeaviateConfig{
			VectorIndex: &WeaviateVectorIndexConfig{Type: "flat", VectorCacheMaxObjects: 1000},
			Compression: &WeaviateCompressionConfig{Type: "bq", RescoreLimit: 10},
		})
		require.NoError(t, err)
		assert.Equal(t, vectorindex.Flat{VectorCacheMaxObjects: 1000}, vc.Index)
		assert.Equal(t, compression.BQ{RescoreLimit: 10}, vc.Compression)
	})
	t.Run("none skips the server's default compression", func(t *testing.T) {
		vc, err := weaviateVectorConfig(&WeaviateConfig{Compression: &WeaviateCompressionConfig{Type: "none"}})
		require.NoError(t, err)
		assert.True(t, vc.SkipDefaultCompression)
		assert.Nil(t, vc.Compression)
	})
	t.Run("PQ and SQ", func(t *testing.T) {
		vc, err := weaviateVectorConfig(&WeaviateConfig{Compression: &WeaviateCompressionConfig{Type: "pq", Segments: 96, Centroids: 256, TrainingLimit: 10000}})
		require.NoError(t, err)
		assert.Equal(t, compression.PQ{Segments: 96, Centroids: 256, TrainingLimit: 10000}, vc.Compression)
		vc, err = weaviateVectorConfig(&WeaviateConfig{Compression: &WeaviateCompressionConfig{Type: "sq", RescoreLimit: 20, TrainingLimit: 5000}})
		require.NoError(t, err)
		assert.Equal(t, compression.SQ{RescoreLimit: 20, TrainingLimit: 5000}, vc.Compression)
	})
}

// Redacted hides every credential and shares no pointer or map with the config.
func TestWeaviateConfigRedacted(t *testing.T) {
	cfg := WeaviateConfig{
		Scheme:     "https",
		Host:       schemas.NewSecretVar("abc.weaviate.cloud"),
		GrpcConfig: &WeaviateGrpcConfig{Host: schemas.NewSecretVar("grpc-abc.weaviate.cloud:443"), Secured: true},
		APIKey:     schemas.NewSecretVar("wcd-api-key-0123456789"),
		Auth: &WeaviateAuthConfig{
			BearerToken:  schemas.NewSecretVar("bearer-token-0123456789"),
			ClientSecret: schemas.NewSecretVar("client-secret-0123456789"),
			Username:     schemas.NewSecretVar("alice"),
			Password:     schemas.NewSecretVar("hunter2"),
			Scopes:       []string{"openid"},
		},
		Headers:     map[string]string{"X-OpenAI-Api-Key": "sk-provider-key"},
		VectorIndex: &WeaviateVectorIndexConfig{Ef: 64},
		Compression: &WeaviateCompressionConfig{Type: "rq", Bits: 8},
	}
	red := cfg.Redacted()

	assert.Equal(t, "abc.weaviate.cloud", red.Host.GetValue(), "a literal host is not a secret")
	assert.Equal(t, "grpc-abc.weaviate.cloud:443", red.GrpcConfig.Host.GetValue())
	for name, secret := range map[string]string{
		"api_key":       red.APIKey.GetValue(),
		"bearer_token":  red.Auth.BearerToken.GetValue(),
		"client_secret": red.Auth.ClientSecret.GetValue(),
		"password":      red.Auth.Password.GetValue(),
		"header":        red.Headers["X-OpenAI-Api-Key"],
	} {
		for _, plain := range []string{"api-key", "bearer-token", "client-secret", "hunter2", "sk-provider"} {
			assert.NotContains(t, secret, plain, name)
		}
	}
	assert.Equal(t, "alice", red.Auth.Username.GetValue())

	red.Auth.Scopes[0] = "changed"
	red.Headers["X-OpenAI-Api-Key"] = "changed"
	red.VectorIndex.Ef = 1
	red.GrpcConfig.Secured = false
	assert.Equal(t, "openid", cfg.Auth.Scopes[0])
	assert.Equal(t, "sk-provider-key", cfg.Headers["X-OpenAI-Api-Key"])
	assert.Equal(t, 64, cfg.VectorIndex.Ef)
	assert.True(t, cfg.GrpcConfig.Secured)
	assert.Equal(t, "wcd-api-key-0123456789", cfg.APIKey.GetValue())

	empty := WeaviateConfig{}.Redacted()
	assert.Nil(t, empty.APIKey)
	assert.Nil(t, empty.Auth)
}

func TestDefaultClassName(t *testing.T) {
	assert.NoError(t, validateClassName(DefaultClassName))
	assert.Error(t, validateClassName("bifrostStore"))
}

// The client removes the keys it encodes from the map it is given, so the
// caller's metadata must come back unchanged, and a []interface{} of strings
// is sent as a text array.
func TestWeaviateWritePropertiesLeavesTheCallerMapAlone(t *testing.T) {
	metadata := map[string]interface{}{
		"chunks": []interface{}{"a", "b"},
		"tags":   []string{"x"},
		"size":   3,
	}
	props := weaviateWriteProperties(metadata)
	assert.Equal(t, []string{"a", "b"}, props["chunks"])
	assert.Equal(t, []string{"x"}, props["tags"])
	props["tags"] = nil
	delete(props, "size")
	assert.Equal(t, []interface{}{"a", "b"}, metadata["chunks"])
	assert.Equal(t, []string{"x"}, metadata["tags"])
	assert.Equal(t, 3, metadata["size"])
	assert.Nil(t, weaviateWriteProperties(nil))
}

// Reads return values in the shapes the REST and GraphQL reads did.
func TestWeaviateReadPropertiesKeepsTheEarlierShapes(t *testing.T) {
	props := weaviateReadProperties(map[string]any{
		"size":   int64(1024),
		"chunks": []string{"a", "b"},
		"counts": []int64{1, 2},
		"public": true,
		"type":   "pdf",
	})
	assert.Equal(t, float64(1024), props["size"])
	assert.Equal(t, []interface{}{"a", "b"}, props["chunks"])
	assert.Equal(t, []interface{}{float64(1), float64(2)}, props["counts"])
	assert.Equal(t, true, props["public"])
	assert.Equal(t, "pdf", props["type"])
	assert.NotNil(t, weaviateReadProperties(nil))
}

// A copy of read properties shares nothing with the original: changing a
// value, an array element or a nested object in the copy leaves the original
// as it was, for every shape a read returns.
func TestCloneWeaviatePropertiesSharesNothing(t *testing.T) {
	original := weaviateReadProperties(map[string]any{
		"size":   int64(1024),
		"tags":   []string{"a", "b"},
		"counts": []int64{1, 2},
		"scores": []float64{0.5},
		"flags":  []bool{true},
		"blob":   []byte("xy"),
		"object": map[string]interface{}{"inner": []interface{}{"x"}},
		"type":   "pdf",
	})
	snapshot := map[string]interface{}{
		"size":   float64(1024),
		"tags":   []interface{}{"a", "b"},
		"counts": []interface{}{float64(1), float64(2)},
		"scores": []interface{}{0.5},
		"flags":  []interface{}{true},
		"blob":   []byte("xy"),
		"object": map[string]interface{}{"inner": []interface{}{"x"}},
		"type":   "pdf",
	}
	require.Equal(t, snapshot, original)

	cp := cloneWeaviateProperties(original)
	require.Equal(t, original, cp)
	cp["size"] = 1.0
	cp["tags"].([]interface{})[0] = "changed"
	cp["counts"].([]interface{})[0] = 9.0
	cp["scores"].([]interface{})[0] = 9.0
	cp["flags"].([]interface{})[0] = false
	cp["blob"].([]byte)[0] = 'z'
	cp["object"].(map[string]interface{})["inner"].([]interface{})[0] = "changed"
	cp["object"].(map[string]interface{})["added"] = 1
	assert.Equal(t, snapshot, original)
}

func TestBuildWeaviateFilter(t *testing.T) {
	t.Run("empty queries", func(t *testing.T) {
		expr, err := buildWeaviateFilter(nil)
		require.NoError(t, err)
		assert.Nil(t, expr)
	})
	t.Run("single query is a bare condition", func(t *testing.T) {
		expr, err := buildWeaviateFilter([]Query{{Field: "category", Operator: QueryOperatorEqual, Value: "tech"}})
		require.NoError(t, err)
		assert.Equal(t, filter.Cond{Target: "category", Operator: filter.Equal, Value: "tech"}, expr)
	})
	t.Run("several queries are joined with AND", func(t *testing.T) {
		expr, err := buildWeaviateFilter([]Query{
			{Field: "name", Operator: QueryOperatorLike, Value: "test*"},
			{Field: "count", Operator: QueryOperatorLessThan, Value: int64(100)},
			{Field: "active", Operator: QueryOperatorEqual, Value: true},
			{Field: "score", Operator: QueryOperatorGreaterThanOrEqual, Value: 95.5},
			{Field: "deleted_at", Operator: QueryOperatorIsNull},
			{Field: "owner", Operator: QueryOperatorIsNotNull},
			{Field: "provider", Operator: QueryOperatorNotEqual, Value: "openai"},
		})
		require.NoError(t, err)
		assert.Equal(t, filter.And{
			filter.Cond{Target: "name", Operator: filter.Like, Value: "test*"},
			filter.Cond{Target: "count", Operator: filter.LessThan, Value: int64(100)},
			filter.Cond{Target: "active", Operator: filter.Equal, Value: true},
			filter.Cond{Target: "score", Operator: filter.GreaterThanEqual, Value: 95.5},
			filter.Cond{Target: "deleted_at", Operator: filter.IsNull, Value: true},
			filter.Cond{Target: "owner", Operator: filter.IsNull, Value: false},
			filter.Cond{Target: "provider", Operator: weaviateNotEqual, Value: "openai"},
		}, expr)
	})
	t.Run("dotted paths use the client's separator", func(t *testing.T) {
		expr, err := buildWeaviateFilter([]Query{{Field: "ref.name", Operator: QueryOperatorEqual, Value: "x"}})
		require.NoError(t, err)
		assert.Equal(t, "ref/name", expr.(filter.Cond).Target)
	})
	t.Run("list values become typed slices", func(t *testing.T) {
		for _, tc := range []struct {
			in   []interface{}
			want any
		}{
			{[]interface{}{"a", "b"}, []string{"a", "b"}},
			{[]interface{}{1, int64(2), 3.0}, []int64{1, 2, 3}},
			{[]interface{}{int64(9007199254740993), 1}, []int64{9007199254740993, 1}},
			{[]interface{}{1, 2.5}, []float64{1, 2.5}},
			{[]interface{}{true, false}, []bool{true, false}},
		} {
			expr, err := buildWeaviateFilter([]Query{{Field: "f", Operator: QueryOperatorContainsAny, Value: tc.in}})
			require.NoError(t, err)
			assert.Equal(t, tc.want, expr.(filter.Cond).Value)
		}
	})
	t.Run("small integer types are sent as int64", func(t *testing.T) {
		for _, v := range []any{int8(-3), int16(300), uint8(7)} {
			expr, err := buildWeaviateFilter([]Query{{Field: "f", Operator: QueryOperatorEqual, Value: v}})
			require.NoError(t, err)
			assert.IsType(t, int64(0), expr.(filter.Cond).Value, "%T", v)
		}
	})
	t.Run("other values compare as strings", func(t *testing.T) {
		type label string
		expr, err := buildWeaviateFilter([]Query{{Field: "f", Operator: QueryOperatorEqual, Value: label("x")}})
		require.NoError(t, err)
		assert.Equal(t, "x", expr.(filter.Cond).Value)
	})
	t.Run("a mixed list or a missing value is a query error", func(t *testing.T) {
		_, err := buildWeaviateFilter([]Query{{Field: "f", Operator: QueryOperatorContainsAny, Value: []interface{}{true, "x"}}})
		assert.ErrorIs(t, err, ErrQuerySyntax)
		_, err = buildWeaviateFilter([]Query{{Field: "f", Operator: QueryOperatorEqual}})
		assert.ErrorIs(t, err, ErrQuerySyntax)
	})
}

func BenchmarkBuildWeaviateFilter(b *testing.B) {
	queries := []Query{
		{Field: "cache_key", Operator: QueryOperatorEqual, Value: "k"},
		{Field: "provider", Operator: QueryOperatorEqual, Value: "openai"},
		{Field: "model", Operator: QueryOperatorEqual, Value: "gpt-4o"},
		{Field: "params_hash", Operator: QueryOperatorEqual, Value: "abc"},
		{Field: "from_bifrost_semantic_cache_plugin", Operator: QueryOperatorEqual, Value: true},
	}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := buildWeaviateFilter(queries); err != nil {
			b.Fatal(err)
		}
	}
}

func TestConvertOperator(t *testing.T) {
	tests := []struct {
		input    QueryOperator
		expected filter.Operator
	}{
		{QueryOperatorEqual, filter.Equal},
		{QueryOperatorNotEqual, weaviateNotEqual},
		{QueryOperatorLessThan, filter.LessThan},
		{QueryOperatorLessThanOrEqual, filter.LessThanEqual},
		{QueryOperatorGreaterThan, filter.GreaterThan},
		{QueryOperatorGreaterThanOrEqual, filter.GreaterThanEqual},
		{QueryOperatorLike, filter.Like},
		{QueryOperatorContainsAny, filter.ContainsAny},
		{QueryOperatorContainsAll, filter.ContainsAll},
		{QueryOperatorIsNull, filter.IsNull},
		{QueryOperatorIsNotNull, filter.IsNull},
	}

	for _, tt := range tests {
		t.Run(string(tt.input), func(t *testing.T) {
			result := convertOperator(tt.input)
			assert.Equal(t, tt.expected, result)
		})
	}
}

// ============================================================================
// INTEGRATION TESTS (require real Weaviate instance)
// ============================================================================

func TestWeaviateStore_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration tests in short mode")
	}

	setup := NewTestSetup(t)
	defer setup.Cleanup(t)

	// Weaviate answers 404 for an id it does not have. Every other backend
	// treats that as nothing to do, and a caller clearing out an id it may
	// never have written cannot act on the difference.
	t.Run("Delete of a missing object is not an error", func(t *testing.T) {
		testKey := generateUUID()
		require.NoError(t, setup.Store.Delete(setup.ctx, TestClassName, testKey))

		require.NoError(t, setup.Store.Add(setup.ctx, TestClassName, testKey, generateTestEmbedding(TestEmbeddingDim), map[string]interface{}{"type": "document"}))
		require.NoError(t, setup.Store.Delete(setup.ctx, TestClassName, testKey))
		require.NoError(t, setup.Store.Delete(setup.ctx, TestClassName, testKey), "deleting it a second time")
	})

	t.Run("Add and GetChunk", func(t *testing.T) {
		testKey := generateUUID()
		embedding := generateTestEmbedding(TestEmbeddingDim)
		metadata := map[string]interface{}{
			"type":   "document",
			"size":   1024,
			"public": true,
		}

		// Add object
		err := setup.Store.Add(setup.ctx, TestClassName, testKey, embedding, metadata)
		require.NoError(t, err)

		// Small delay to ensure consistency
		time.Sleep(100 * time.Millisecond)

		// Get single chunk
		result, err := setup.Store.GetChunk(setup.ctx, TestClassName, testKey)
		require.NoError(t, err)
		assert.NotEmpty(t, result)
		assert.Equal(t, "document", result.Properties["type"]) // Should contain metadata
	})

	t.Run("Add without embedding", func(t *testing.T) {
		testKey := generateUUID()
		metadata := map[string]interface{}{
			"type": "metadata-only",
		}

		// Add object without embedding
		err := setup.Store.Add(setup.ctx, TestClassName, testKey, nil, metadata)
		require.NoError(t, err)

		time.Sleep(100 * time.Millisecond)

		// Retrieve it
		result, err := setup.Store.GetChunk(setup.ctx, TestClassName, testKey)
		require.NoError(t, err)
		assert.Equal(t, "metadata-only", result.Properties["type"])
	})
}

func TestWeaviateStore_FilteringScenarios(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration tests in short mode")
	}

	setup := NewTestSetup(t)
	defer setup.Cleanup(t)

	// Setup test data for filtering scenarios
	testData := []struct {
		key      string
		metadata map[string]interface{}
	}{
		{
			generateUUID(),
			map[string]interface{}{
				"type":   "pdf",
				"size":   1024,
				"public": true,
				"author": "alice",
			},
		},
		{
			generateUUID(),
			map[string]interface{}{
				"type":   "docx",
				"size":   2048,
				"public": false,
				"author": "bob",
			},
		},
		{
			generateUUID(),
			map[string]interface{}{
				"type":   "pdf",
				"size":   512,
				"public": true,
				"author": "alice",
			},
		},
		{
			generateUUID(),
			map[string]interface{}{
				"type":   "txt",
				"size":   256,
				"public": true,
				"author": "charlie",
			},
		},
	}

	filterFields := []string{"type", "size", "public", "author"}

	// Add all test data
	for _, item := range testData {
		embedding := generateTestEmbedding(TestEmbeddingDim)
		err := setup.Store.Add(setup.ctx, TestClassName, item.key, embedding, item.metadata)
		require.NoError(t, err)
	}

	time.Sleep(500 * time.Millisecond) // Wait for consistency

	t.Run("Filter by numeric comparison", func(t *testing.T) {
		queries := []Query{
			{Field: "size", Operator: "GreaterThan", Value: 1000},
		}

		results, _, err := setup.Store.GetAll(setup.ctx, TestClassName, queries, filterFields, nil, 10)
		require.NoError(t, err)
		assert.Len(t, results, 2) // doc1 (1024) and doc2 (2048)
	})

	t.Run("Filter by boolean", func(t *testing.T) {
		queries := []Query{
			{Field: "public", Operator: "Equal", Value: true},
		}

		results, _, err := setup.Store.GetAll(setup.ctx, TestClassName, queries, filterFields, nil, 10)
		require.NoError(t, err)
		assert.Len(t, results, 3) // doc1, doc3, doc4
	})

	t.Run("Multiple filters (AND)", func(t *testing.T) {
		queries := []Query{
			{Field: "type", Operator: "Equal", Value: "pdf"},
			{Field: "public", Operator: "Equal", Value: true},
		}

		results, _, err := setup.Store.GetAll(setup.ctx, TestClassName, queries, filterFields, nil, 10)
		require.NoError(t, err)
		assert.Len(t, results, 2) // doc1 and doc3
	})

	t.Run("Complex multi-condition filter", func(t *testing.T) {
		queries := []Query{
			{Field: "author", Operator: "Equal", Value: "alice"},
			{Field: "size", Operator: "LessThan", Value: 2000},
			{Field: "public", Operator: "Equal", Value: true},
		}

		results, _, err := setup.Store.GetAll(setup.ctx, TestClassName, queries, filterFields, nil, 10)
		require.NoError(t, err)
		assert.Len(t, results, 2) // doc1 and doc3 (both by alice, < 2000 size, public)
	})

	t.Run("Pagination test", func(t *testing.T) {
		// Test with limit of 2
		results, cursor, err := setup.Store.GetAll(setup.ctx, TestClassName, nil, filterFields, nil, 2)
		require.NoError(t, err)
		assert.Len(t, results, 2)

		if cursor != nil {
			// Get next page
			nextResults, _, err := setup.Store.GetAll(setup.ctx, TestClassName, nil, filterFields, cursor, 2)
			require.NoError(t, err)
			assert.LessOrEqual(t, len(nextResults), 2)
			t.Logf("First page: %d results, Next page: %d results", len(results), len(nextResults))
		}
	})
}

func TestWeaviateStore_CompleteUseCases(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration tests in short mode")
	}

	setup := NewTestSetup(t)
	defer setup.Cleanup(t)

	t.Run("Document Storage & Retrieval Scenario", func(t *testing.T) {
		// Add documents with different types
		documents := []struct {
			key       string
			embedding []float32
			metadata  map[string]interface{}
		}{
			{
				generateUUID(),
				generateTestEmbedding(TestEmbeddingDim),
				map[string]interface{}{"type": "pdf", "size": 1024, "public": true},
			},
			{
				generateUUID(),
				generateTestEmbedding(TestEmbeddingDim),
				map[string]interface{}{"type": "docx", "size": 2048, "public": false},
			},
			{
				generateUUID(),
				generateTestEmbedding(TestEmbeddingDim),
				map[string]interface{}{"type": "pdf", "size": 512, "public": true},
			},
		}

		filterFields := []string{"type", "size", "public", "author"}

		for _, doc := range documents {
			err := setup.Store.Add(setup.ctx, TestClassName, doc.key, doc.embedding, doc.metadata)
			require.NoError(t, err)
		}

		time.Sleep(300 * time.Millisecond)

		// Test various retrieval patterns

		// Get PDF documents
		pdfQuery := []Query{{Field: "type", Operator: "Equal", Value: "pdf"}}
		results, _, err := setup.Store.GetAll(setup.ctx, TestClassName, pdfQuery, filterFields, nil, 10)
		require.NoError(t, err)
		assert.Len(t, results, 2) // doc1, doc3

		// Get large documents (size > 1000)
		sizeQuery := []Query{{Field: "size", Operator: "GreaterThan", Value: 1000}}
		results, _, err = setup.Store.GetAll(setup.ctx, TestClassName, sizeQuery, filterFields, nil, 10)
		require.NoError(t, err)
		assert.Len(t, results, 2) // doc1, doc2

		// Get public PDFs
		combinedQuery := []Query{
			{Field: "public", Operator: "Equal", Value: true},
			{Field: "type", Operator: "Equal", Value: "pdf"},
		}
		results, _, err = setup.Store.GetAll(setup.ctx, TestClassName, combinedQuery, filterFields, nil, 10)
		require.NoError(t, err)
		assert.Len(t, results, 2) // doc1, doc3

		// Vector similarity search
		queryEmbedding := documents[0].embedding // Similar to doc1
		vectorResults, err := setup.Store.GetNearest(setup.ctx, TestClassName, queryEmbedding, nil, filterFields, 0.8, 10)
		require.NoError(t, err)
		assert.GreaterOrEqual(t, len(vectorResults), 1)
	})

	t.Run("User Content Management Scenario", func(t *testing.T) {
		// Add user content with metadata
		userContent := []struct {
			key       string
			embedding []float32
			metadata  map[string]interface{}
		}{
			{
				generateUUID(),
				generateTestEmbedding(TestEmbeddingDim),
				map[string]interface{}{"user": "alice", "lang": "en", "category": "tech"},
			},
			{
				generateUUID(),
				generateTestEmbedding(TestEmbeddingDim),
				map[string]interface{}{"user": "bob", "lang": "es", "category": "tech"},
			},
			{
				generateUUID(),
				generateTestEmbedding(TestEmbeddingDim),
				map[string]interface{}{"user": "alice", "lang": "en", "category": "sports"},
			},
		}

		filterFields := []string{"user", "lang", "category"}

		for _, content := range userContent {
			err := setup.Store.Add(setup.ctx, TestClassName, content.key, content.embedding, content.metadata)
			require.NoError(t, err)
		}

		time.Sleep(300 * time.Millisecond)

		// Test user-specific filtering
		aliceQuery := []Query{{Field: "user", Operator: "Equal", Value: "alice"}}
		results, _, err := setup.Store.GetAll(setup.ctx, TestClassName, aliceQuery, filterFields, nil, 10)
		require.NoError(t, err)
		assert.Len(t, results, 2) // Alice's content

		// English tech content
		techEnQuery := []Query{
			{Field: "lang", Operator: "Equal", Value: "en"},
			{Field: "category", Operator: "Equal", Value: "tech"},
		}
		results, _, err = setup.Store.GetAll(setup.ctx, TestClassName, techEnQuery, filterFields, nil, 10)
		require.NoError(t, err)
		assert.Len(t, results, 1) // user1_content

		// Alice's similar content (semantic search with user filter). The embeddings are random, so
		// the threshold is -1, the loosest cosine similarity, and the user filter alone decides.
		aliceFilter := []Query{{Field: "user", Operator: "Equal", Value: "alice"}}
		queryEmbedding := userContent[0].embedding
		vectorResults, err := setup.Store.GetNearest(setup.ctx, TestClassName, queryEmbedding, aliceFilter, filterFields, -1, 10)
		require.NoError(t, err)
		assert.Len(t, vectorResults, 2) // Both of Alice's content
	})

	t.Run("Semantic Cache-like Workflow", func(t *testing.T) {
		// Add request-response pairs with parameters
		cacheEntries := []struct {
			key       string
			embedding []float32
			metadata  map[string]interface{}
		}{
			{
				generateUUID(),
				generateTestEmbedding(TestEmbeddingDim),
				map[string]interface{}{
					"request_hash": "abc123",
					"user":         "u1",
					"lang":         "en",
					"response":     "answer1",
				},
			},
			{
				generateUUID(),
				generateTestEmbedding(TestEmbeddingDim),
				map[string]interface{}{
					"request_hash": "def456",
					"user":         "u1",
					"lang":         "es",
					"response":     "answer2",
				},
			},
		}

		filterFields := []string{"request_hash", "user", "lang", "response"}

		for _, entry := range cacheEntries {
			err := setup.Store.Add(setup.ctx, TestClassName, entry.key, entry.embedding, entry.metadata)
			require.NoError(t, err)
		}

		time.Sleep(300 * time.Millisecond)

		// Test hash-based direct retrieval (exact match)
		hashQuery := []Query{{Field: "request_hash", Operator: "Equal", Value: "abc123"}}
		results, _, err := setup.Store.GetAll(setup.ctx, TestClassName, hashQuery, filterFields, nil, 10)
		require.NoError(t, err)
		assert.Len(t, results, 1)

		// Test semantic search with user and language filters
		userLangFilter := []Query{
			{Field: "user", Operator: "Equal", Value: "u1"},
			{Field: "lang", Operator: "Equal", Value: "en"},
		}
		similarEmbedding := generateSimilarEmbedding(cacheEntries[0].embedding, 0.9)
		vectorResults, err := setup.Store.GetNearest(setup.ctx, TestClassName, similarEmbedding, userLangFilter, filterFields, 0.7, 10)
		require.NoError(t, err)
		assert.Len(t, vectorResults, 1) // Should find English content for u1
	})
}

// ============================================================================
// INTERFACE COMPLIANCE TESTS
// ============================================================================

func TestWeaviateStore_InterfaceCompliance(t *testing.T) {
	// Verify that WeaviateStore implements VectorStore interface
	var _ VectorStore = (*WeaviateStore)(nil)
}

func TestVectorStoreFactory_Weaviate(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration tests in short mode")
	}

	logger := bifrost.NewDefaultLogger(schemas.LogLevelInfo)
	config := &Config{
		Enabled: true,
		Type:    VectorStoreTypeWeaviate,
		Config: WeaviateConfig{
			Scheme: getEnvWithDefault("WEAVIATE_SCHEME", DefaultTestScheme),
			Host:   schemas.NewSecretVar(getEnvWithDefault("WEAVIATE_HOST", DefaultTestHost)),
			APIKey: schemas.NewSecretVar("env.WEAVIATE_API_KEY"),
		},
	}

	store, err := NewVectorStore(context.Background(), config, logger)
	if err != nil {
		t.Skipf("Could not create Weaviate store: %v", err)
	}
	defer store.Close(context.Background(), TestClassName)

	// Verify it's actually a WeaviateStore
	weaviateStore, ok := store.(*WeaviateStore)
	assert.True(t, ok)
	assert.NotNil(t, weaviateStore)
}

func TestWeaviateStore_NamespaceDimensionHandling(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration tests in short mode")
	}

	setup := NewTestSetup(t)
	defer setup.Cleanup(t)

	testClassName := "TestDimensionHandling"

	t.Run("Recreate class with different dimension should not crash", func(t *testing.T) {
		properties := map[string]VectorStoreProperties{
			"type": {DataType: VectorStorePropertyTypeString},
			"test": {DataType: VectorStorePropertyTypeString},
		}

		// Step 1: Create class with dimension 512
		err := setup.Store.CreateNamespace(setup.ctx, testClassName, 512, properties)
		require.NoError(t, err)

		// Add a document with 512-dimensional embedding
		testKey512 := generateUUID()
		embedding512 := generateTestEmbedding(512)
		metadata := map[string]interface{}{
			"type": "test_doc",
			"test": "dimension_512",
		}

		err = setup.Store.Add(setup.ctx, testClassName, testKey512, embedding512, metadata)
		require.NoError(t, err)

		// Verify it was added
		result, err := setup.Store.GetChunk(setup.ctx, testClassName, testKey512)
		require.NoError(t, err)
		assert.Equal(t, "dimension_512", result.Properties["test"])

		// Step 2: Delete the class/namespace
		err = setup.Store.DeleteNamespace(setup.ctx, testClassName)
		require.NoError(t, err)

		// Step 3: Create class with same name but different dimension - should not crash
		err = setup.Store.CreateNamespace(setup.ctx, testClassName, 1024, properties)
		require.NoError(t, err)

		// Add a document with 1024-dimensional embedding
		testKey1024 := generateUUID()
		embedding1024 := generateTestEmbedding(1024)
		metadata1024 := map[string]interface{}{
			"type": "test_doc",
			"test": "dimension_1024",
		}

		err = setup.Store.Add(setup.ctx, testClassName, testKey1024, embedding1024, metadata1024)
		require.NoError(t, err)

		// Verify new document exists
		result, err = setup.Store.GetChunk(setup.ctx, testClassName, testKey1024)
		require.NoError(t, err)
		assert.Equal(t, "dimension_1024", result.Properties["test"])

		// Verify vector search works with new dimension
		vectorResults, err := setup.Store.GetNearest(setup.ctx, testClassName, embedding1024, nil, []string{"type", "test"}, 0.8, 10)
		require.NoError(t, err)
		assert.GreaterOrEqual(t, len(vectorResults), 1)
		assert.NotNil(t, vectorResults[0].Score)

		// Cleanup
		err = setup.Store.DeleteNamespace(setup.ctx, testClassName)
		if err != nil {
			t.Logf("Warning: Failed to cleanup class: %v", err)
		}
	})
}

// TestWeaviateStore_CreateNamespaceRejectsDimensionChange pins the guard every store shares: a
// class that already holds vectors of one size cannot be reopened at another, so a dimension
// change surfaces when the plugin loads rather than as failed writes and silent misses later.
// Weaviate keeps no dimension on the class, so the stored vectors are what is compared.
func TestWeaviateStore_CreateNamespaceRejectsDimensionChange(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration tests in short mode")
	}

	setup := NewTestSetup(t)
	defer setup.Cleanup(t)

	className := "TestDimensionGuard"
	properties := map[string]VectorStoreProperties{"type": {DataType: VectorStorePropertyTypeString}}
	_ = setup.Store.DeleteNamespace(setup.ctx, className)
	defer func() { _ = setup.Store.DeleteNamespace(setup.ctx, className) }()

	require.NoError(t, setup.Store.CreateNamespace(setup.ctx, className, 512, properties))
	// An empty class has no vectors to compare, so reopening it at another size is allowed.
	require.NoError(t, setup.Store.CreateNamespace(setup.ctx, className, 1024, properties))

	require.NoError(t, setup.Store.Add(setup.ctx, className, generateUUID(), generateTestEmbedding(512), map[string]interface{}{"type": "doc"}))

	// Reopening at the size it holds stays idempotent.
	require.NoError(t, setup.Store.CreateNamespace(setup.ctx, className, 512, properties))

	err := setup.Store.CreateNamespace(setup.ctx, className, 1024, properties)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrDimensionMismatch)
	assert.Contains(t, err.Error(), "already exists with dimension 512 but config requires 1024")
}

// TestWeaviateStore_GetNearestScoresCosineSimilarity pins GetNearest's threshold and score to
// cosine similarity, the scale every store uses. Weaviate's certainty is (1 + cosine) / 2, so
// filtering or scoring by it admits a vector at cosine 0.7 under a 0.8 threshold.
func TestWeaviateStore_GetNearestScoresCosineSimilarity(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration tests in short mode")
	}

	setup := NewTestSetup(t)
	defer setup.Cleanup(t)

	className := "TestCosineScore"
	properties := map[string]VectorStoreProperties{"label": {DataType: VectorStorePropertyTypeString}}
	_ = setup.Store.DeleteNamespace(setup.ctx, className)
	defer func() { _ = setup.Store.DeleteNamespace(setup.ctx, className) }()
	require.NoError(t, setup.Store.CreateNamespace(setup.ctx, className, 2, properties))

	require.NoError(t, setup.Store.Add(setup.ctx, className, generateUUID(), unitVectorAtCosine(2, 0.9), map[string]interface{}{"label": "close"}))
	require.NoError(t, setup.Store.Add(setup.ctx, className, generateUUID(), unitVectorAtCosine(2, 0.7), map[string]interface{}{"label": "far"}))

	results, err := setup.Store.GetNearest(setup.ctx, className, unitVectorAtCosine(2, 1), nil, []string{"label"}, 0.8, 10)
	require.NoError(t, err)
	require.Len(t, results, 1, "only the vector at cosine 0.9 clears a 0.8 threshold")
	assert.Equal(t, "close", results[0].Properties["label"])
	require.NotNil(t, results[0].Score)
	assert.InDelta(t, 0.9, *results[0].Score, 1e-3)
}

// TestWeaviateStore_DeleteMissingIDSucceeds pins deleting an id that was never written as a
// no-op, the contract every store shares so clearing an unknown cache entry is not a server error.
func TestWeaviateStore_DeleteMissingIDSucceeds(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration tests in short mode")
	}

	setup := NewTestSetup(t)
	defer setup.Cleanup(t)

	properties := map[string]VectorStoreProperties{"type": {DataType: VectorStorePropertyTypeString}}
	require.NoError(t, setup.Store.CreateNamespace(setup.ctx, TestClassName, 384, properties))
	assert.NoError(t, setup.Store.Delete(setup.ctx, TestClassName, generateUUID()))
}

// TestWeaviateStore_MissingClassIsNotFound pins reading a class that was never
// created (or was dropped) as ErrNotFound, as on Chromem. Weaviate answers that
// read with a GraphQL error, which callers cannot tell from a real failure, so
// a capture namespace not yet written reads as a failed run instead of an
// empty one. A query error on a class that exists stays a plain error.
func TestWeaviateStore_MissingClassIsNotFound(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration tests in short mode")
	}

	setup := NewTestSetup(t)
	defer setup.Cleanup(t)

	missing := "BifrostMissingClass" + strconv.FormatInt(time.Now().UnixNano(), 10)
	_, _, err := setup.Store.GetAll(setup.ctx, missing, nil, []string{"type"}, nil, 10)
	require.ErrorIs(t, err, ErrNotFound)
	_, err = setup.Store.GetNearest(setup.ctx, missing, make([]float32, 384), nil, []string{"type"}, 0, 10)
	require.ErrorIs(t, err, ErrNotFound)

	properties := map[string]VectorStoreProperties{"type": {DataType: VectorStorePropertyTypeString}}
	require.NoError(t, setup.Store.CreateNamespace(setup.ctx, TestClassName, 384, properties))
	_, _, err = setup.Store.GetAll(setup.ctx, TestClassName, nil, []string{"not_a_property"}, nil, 10)
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrNotFound, "an unknown field on a class that exists is not a missing class")
}

// A read's error is ErrNotFound only when the collection is missing: Weaviate
// answers a gRPC read of a missing collection with a generic error, so the
// store looks the collection up on that path. A failed read of a collection
// that exists stays a plain error. The REST side is faked; no gRPC call is made.
func TestWeaviateStore_ReadErrorIsNotFoundOnlyForAMissingCollection(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/meta":
			_, _ = w.Write([]byte(`{"hostname":"http://[::]:8080","version":"1.41.1","modules":{},"grpcMaxMessageSize":104858000}`))
		case "/v1/schema/BifrostPresent":
			_, _ = w.Write([]byte(`{"class":"BifrostPresent","properties":[]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	store, err := newWeaviateStore(ctx, &WeaviateConfig{Scheme: "http", Host: schemas.NewSecretVar(strings.TrimPrefix(srv.URL, "http://")), GrpcConfig: weaviateStubGRPC(t)}, bifrost.NewDefaultLogger(schemas.LogLevelError))
	require.NoError(t, err)

	readErr := fmt.Errorf("could not find class in schema")
	assert.ErrorIs(t, store.readError(ctx, "BifrostMissing", readErr), ErrNotFound)
	err = store.readError(ctx, "BifrostPresent", readErr)
	assert.NotErrorIs(t, err, ErrNotFound)
	assert.Equal(t, readErr, err)
}

func TestIsWeaviateNotFound(t *testing.T) {
	assert.True(t, isWeaviateNotFound(fmt.Errorf("delete object: %w", &weaviate.HTTPError{Code: http.StatusNotFound})))
	assert.False(t, isWeaviateNotFound(&weaviate.HTTPError{Code: http.StatusUnprocessableEntity}))
	assert.False(t, isWeaviateNotFound(context.Canceled))
	assert.False(t, isWeaviateNotFound(nil))
}

// The store reads and writes a class created before named vectors (one
// unnamed vector) and creates its own collections with the "default" named
// vector, and both answer vector reads the same way.
func TestWeaviateStore_LegacyAndNamedVectorClasses(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration tests in short mode")
	}
	setup := NewTestSetup(t)
	defer setup.Cleanup(t)

	const legacyClass = "TestLegacyVectorClass"
	const namedClass = "TestNamedVectorClass"
	for _, name := range []string{legacyClass, namedClass} {
		_ = setup.Store.DeleteNamespace(setup.ctx, name)
		defer func() { _ = setup.Store.DeleteNamespace(context.Background(), name) }()
	}
	createLegacyWeaviateClass(t, setup.ctx, setup.Config, map[string]any{
		"class":             legacyClass,
		"vectorizer":        "none",
		"vectorIndexType":   "hnsw",
		"vectorIndexConfig": map[string]any{"distance": "cosine"},
		"properties":        []map[string]any{{"name": "label", "dataType": []string{"text"}}},
	})
	require.NoError(t, setup.Store.CreateNamespace(setup.ctx, namedClass, 4, map[string]VectorStoreProperties{"label": {DataType: VectorStorePropertyTypeString}}))

	config, err := setup.Store.client.Collections.GetConfig(setup.ctx, namedClass)
	require.NoError(t, err)
	require.Contains(t, config.Vectors, weaviateVectorName)
	assert.Equal(t, vectorindex.DistanceCosine, config.Vectors[weaviateVectorName].Index.(vectorindex.HNSW).Distance)

	for _, className := range []string{legacyClass, namedClass} {
		t.Run(className, func(t *testing.T) {
			id := generateUUID()
			vector := []float32{1, 0, 0, 0}
			require.NoError(t, setup.Store.Add(setup.ctx, className, id, vector, map[string]interface{}{"label": "first"}))
			// A second Add of the same id replaces the object.
			require.NoError(t, setup.Store.Add(setup.ctx, className, id, vector, map[string]interface{}{"label": "second"}))

			chunk, err := setup.Store.GetChunk(setup.ctx, className, id)
			require.NoError(t, err)
			assert.Equal(t, "second", chunk.Properties["label"])

			all, _, err := setup.Store.GetAll(WithIncludeVectors(setup.ctx), className, nil, []string{"label"}, nil, 10)
			require.NoError(t, err)
			require.Len(t, all, 1)
			assert.Equal(t, id, all[0].ID)
			assert.Equal(t, vector, all[0].Vector)

			nearest, err := setup.Store.GetNearest(setup.ctx, className, vector, nil, []string{"label"}, 0.99, 10)
			require.NoError(t, err)
			require.Len(t, nearest, 1)
			assert.InDelta(t, 1.0, *nearest[0].Score, 1e-4)

			require.NoError(t, setup.Store.CreateNamespace(setup.ctx, className, 4, nil), "reopening at the stored dimension")
			assert.ErrorIs(t, setup.Store.CreateNamespace(setup.ctx, className, 8, nil), ErrDimensionMismatch)
		})
	}
}

// Collections the store creates hold text with field tokenization, so Equal
// matches the whole value and never a token of it, and ints, booleans and text
// arrays come back in the shapes callers read.
func TestWeaviateStore_CreatedCollectionsMatchWholeValues(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration tests in short mode")
	}
	setup := NewTestSetup(t)
	defer setup.Cleanup(t)

	const className = "TestFieldTokenization"
	_ = setup.Store.DeleteNamespace(setup.ctx, className)
	defer func() { _ = setup.Store.DeleteNamespace(context.Background(), className) }()
	require.NoError(t, setup.Store.CreateNamespace(setup.ctx, className, 2, map[string]VectorStoreProperties{
		"model":      {DataType: VectorStorePropertyTypeString},
		"chunks":     {DataType: VectorStorePropertyTypeStringArray},
		"expires_at": {DataType: VectorStorePropertyTypeInteger},
		"stream":     {DataType: VectorStorePropertyTypeBoolean},
	}))

	full := generateUUID()
	require.NoError(t, setup.Store.Add(setup.ctx, className, full, []float32{1, 0}, map[string]interface{}{
		"model":      "openai/gpt-4o-mini",
		"chunks":     []interface{}{"a b", "c"},
		"expires_at": int64(1893456000),
		"stream":     true,
	}))
	require.NoError(t, setup.Store.Add(setup.ctx, className, generateUUID(), []float32{0, 1}, map[string]interface{}{"model": "gpt-4o"}))

	for _, value := range []string{"gpt", "gpt-4o-mini", "openai"} {
		res, _, err := setup.Store.GetAll(setup.ctx, className, []Query{{Field: "model", Operator: QueryOperatorEqual, Value: value}}, []string{"model"}, nil, 10)
		require.NoError(t, err)
		assert.Empty(t, res, "a token of a value is not the value: %q", value)
	}
	res, _, err := setup.Store.GetAll(setup.ctx, className, []Query{{Field: "model", Operator: QueryOperatorEqual, Value: "openai/gpt-4o-mini"}}, []string{"model", "chunks", "expires_at", "stream"}, nil, 10)
	require.NoError(t, err)
	require.Len(t, res, 1)
	assert.Equal(t, full, res[0].ID)
	assert.Equal(t, []interface{}{"a b", "c"}, res[0].Properties["chunks"])
	assert.Equal(t, float64(1893456000), res[0].Properties["expires_at"])
	assert.Equal(t, true, res[0].Properties["stream"])

	res, _, err = setup.Store.GetAll(setup.ctx, className, []Query{{Field: "model", Operator: QueryOperatorNotEqual, Value: "gpt-4o"}}, []string{"model"}, nil, 10)
	require.NoError(t, err)
	require.Len(t, res, 1)
	assert.Equal(t, full, res[0].ID)

	res, _, err = setup.Store.GetAll(setup.ctx, className, []Query{{Field: "chunks", Operator: QueryOperatorContainsAny, Value: []interface{}{"a b"}}}, []string{"model"}, nil, 10)
	require.NoError(t, err)
	assert.Len(t, res, 1, "a text array element matches whole")
}

// The configured index and compression reach the collections the store creates.
func TestWeaviateStore_CreateNamespaceAppliesIndexSettings(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration tests in short mode")
	}
	setup := NewTestSetup(t)
	defer setup.Cleanup(t)

	cfg := setup.Config
	cfg.VectorIndex = &WeaviateVectorIndexConfig{Ef: 96, EfConstruction: 192, MaxConnections: 24}
	cfg.Compression = &WeaviateCompressionConfig{Type: "rq", Bits: 8}
	store, err := newWeaviateStore(setup.ctx, &cfg, setup.Logger)
	require.NoError(t, err)

	const className = "TestIndexSettings"
	_ = store.DeleteNamespace(setup.ctx, className)
	defer func() { _ = store.DeleteNamespace(context.Background(), className) }()
	require.NoError(t, store.CreateNamespace(setup.ctx, className, 8, map[string]VectorStoreProperties{"label": {DataType: VectorStorePropertyTypeString}}))

	got, err := store.client.Collections.GetConfig(setup.ctx, className)
	require.NoError(t, err)
	vc := got.Vectors[weaviateVectorName]
	hnsw, ok := vc.Index.(vectorindex.HNSW)
	require.True(t, ok, "index is %T", vc.Index)
	assert.Equal(t, vectorindex.DistanceCosine, hnsw.Distance)
	assert.Equal(t, 96, hnsw.Ef)
	assert.Equal(t, 192, hnsw.EfConstruction)
	assert.Equal(t, 24, hnsw.MaxConnections)
	// The client decodes the first compression block in the config whether or
	// not it is enabled, so compression is read from the schema itself.
	req, err := http.NewRequestWithContext(setup.ctx, http.MethodGet, fmt.Sprintf("%s://%s/v1/schema/%s", cfg.Scheme, cfg.Host.GetValue(), className), nil)
	require.NoError(t, err)
	if key := secretValue(cfg.APIKey); key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode, "read schema of %s", className)
	var schema struct {
		VectorConfig map[string]struct {
			VectorIndexConfig map[string]json.RawMessage `json:"vectorIndexConfig"`
		} `json:"vectorConfig"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&schema))
	var rq struct {
		Enabled bool `json:"enabled"`
		Bits    int  `json:"bits"`
	}
	require.NoError(t, json.Unmarshal(schema.VectorConfig[weaviateVectorName].VectorIndexConfig["rq"], &rq))
	assert.True(t, rq.Enabled)
	assert.Equal(t, 8, rq.Bits)
	for _, p := range got.Properties {
		if p.Name == "label" {
			assert.Equal(t, collections.DataTypeText, p.DataType)
			assert.Equal(t, collections.TokenizationField, p.Tokenization)
		}
	}
}

// GetChunks reads every id in one call and leaves out the ones with no object.
func TestWeaviateStore_GetChunksSkipsMissingIDs(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration tests in short mode")
	}
	setup := NewTestSetup(t)
	defer setup.Cleanup(t)

	a, b := generateUUID(), generateUUID()
	require.NoError(t, setup.Store.Add(setup.ctx, TestClassName, a, generateTestEmbedding(TestEmbeddingDim), map[string]interface{}{"key": "a", "tags": []string{"x", "y"}}))
	require.NoError(t, setup.Store.Add(setup.ctx, TestClassName, b, generateTestEmbedding(TestEmbeddingDim), map[string]interface{}{"key": "b"}))

	got, err := setup.Store.GetChunks(setup.ctx, TestClassName, []string{b, generateUUID(), "not-a-uuid", a})
	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.Equal(t, b, got[0].ID)
	assert.Equal(t, "b", got[0].Properties["key"])
	assert.Equal(t, a, got[1].ID)

	// A repeated id is returned once per request, each with its own properties.
	got, err = setup.Store.GetChunks(setup.ctx, TestClassName, []string{a, b, a})
	require.NoError(t, err)
	require.Len(t, got, 3)
	assert.Equal(t, []string{a, b, a}, []string{got[0].ID, got[1].ID, got[2].ID})
	got[0].Properties["key"] = "changed"
	assert.Equal(t, "a", got[2].Properties["key"])
	got[0].Properties["tags"].([]interface{})[0] = "changed"
	assert.Equal(t, []interface{}{"x", "y"}, got[2].Properties["tags"])

	_, err = setup.Store.GetChunk(setup.ctx, TestClassName, generateUUID())
	assert.ErrorIs(t, err, ErrNotFound)
	_, err = setup.Store.GetChunk(setup.ctx, TestClassName, "not-a-uuid")
	assert.ErrorIs(t, err, ErrNotFound)
}

// newWeaviateBenchSetup gives a benchmark its own collection, removed when the
// benchmark ends, so its writes never reach the shared test class or later runs.
func newWeaviateBenchSetup(b *testing.B, className string) (*TestSetup, string) {
	b.Helper()
	if testing.Short() {
		b.Skip("Skipping integration benchmark in short mode")
	}
	setup := NewTestSetup(b)
	_ = setup.Store.DeleteNamespace(setup.ctx, className)
	properties := map[string]VectorStoreProperties{
		"key":       {DataType: VectorStorePropertyTypeString},
		"test_type": {DataType: VectorStorePropertyTypeString},
		"size":      {DataType: VectorStorePropertyTypeInteger},
	}
	if err := setup.Store.CreateNamespace(setup.ctx, className, TestEmbeddingDim, properties); err != nil {
		setup.cancel()
		b.Fatalf("create benchmark collection: %v", err)
	}
	b.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = setup.Store.DeleteNamespace(ctx, className)
		_ = setup.Store.Close(ctx, className)
		setup.cancel()
	})
	return setup, className
}

func BenchmarkWeaviateGetChunks(b *testing.B) {
	setup, className := newWeaviateBenchSetup(b, "BenchWeaviateGetChunks")
	ids := make([]string, 20)
	for i := range ids {
		ids[i] = generateUUID()
		if err := setup.Store.Add(setup.ctx, className, ids[i], generateTestEmbedding(TestEmbeddingDim), map[string]interface{}{"key": "bench"}); err != nil {
			b.Skipf("weaviate unavailable: %v", err)
		}
	}
	ctx := context.Background()
	b.ReportAllocs()
	for b.Loop() {
		if _, err := setup.Store.GetChunks(ctx, className, ids); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkWeaviateGetNearest(b *testing.B) {
	setup, className := newWeaviateBenchSetup(b, "BenchWeaviateGetNearest")
	embedding := generateTestEmbedding(TestEmbeddingDim)
	for i := 0; i < 200; i++ {
		if err := setup.Store.Add(setup.ctx, className, generateUUID(), generateTestEmbedding(TestEmbeddingDim), map[string]interface{}{"key": "bench", "test_type": "nearest"}); err != nil {
			b.Skipf("weaviate unavailable: %v", err)
		}
	}
	queries := []Query{{Field: "test_type", Operator: QueryOperatorEqual, Value: "nearest"}}
	ctx := context.Background()
	b.ReportAllocs()
	for b.Loop() {
		if _, err := setup.Store.GetNearest(ctx, className, embedding, queries, []string{"key"}, 0.0, 5); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkWeaviateAdd(b *testing.B) {
	setup, className := newWeaviateBenchSetup(b, "BenchWeaviateAdd")
	id := generateUUID()
	embedding := generateTestEmbedding(TestEmbeddingDim)
	metadata := map[string]interface{}{"key": "bench", "size": 1}
	ctx := context.Background()
	b.ReportAllocs()
	for b.Loop() {
		// The same id every time: the second and later writes replace it.
		if err := setup.Store.Add(ctx, className, id, embedding, metadata); err != nil {
			b.Fatal(err)
		}
	}
}

// The delete loop goes on while a round removes something and stops on a
// round that removes nothing, capped or not, reporting each failed id once.
// A capped round's match count is limit+1 (limit 4 here: 5).
func TestWeaviateDeleteUntilDone(t *testing.T) {
	ids := make([]uuid.UUID, 6)
	for i := range ids {
		ids[i] = uuid.New()
	}
	fail := func(idx ...int) map[uuid.UUID]error {
		out := map[uuid.UUID]error{}
		for _, i := range idx {
			out[ids[i]] = fmt.Errorf("failed %d", i)
		}
		return out
	}
	type reply struct {
		matches int64
		failed  map[uuid.UUID]error
	}
	for name, tc := range map[string]struct {
		replies    []reply
		wantRounds int
		wantFailed []int
	}{
		"one clean round":                     {[]reply{{3, nil}, {0, nil}}, 2, nil},
		"nothing matches":                     {[]reply{{0, nil}}, 1, nil},
		"a single match is exact":             {[]reply{{1, nil}}, 1, nil},
		"one match that fails":                {[]reply{{1, fail(0)}}, 1, []int{0}},
		"two matches need a second round":     {[]reply{{2, nil}, {0, nil}}, 2, nil},
		"every object fails uncapped":         {[]reply{{3, fail(0, 1, 2)}}, 1, []int{0, 1, 2}},
		"uncapped round removes one":          {[]reply{{3, fail(0, 1)}, {2, fail(0, 1)}}, 2, []int{0, 1}},
		"every capped round fails everything": {[]reply{{5, fail(0, 1, 2, 3)}, {5, fail(0, 1, 2, 3)}, {5, fail(0, 1, 2, 3)}}, 2, []int{0, 1, 2, 3}},
		"capped round partly succeeds":        {[]reply{{5, fail(0)}, {5, fail(0, 1)}, {2, fail(0, 1)}}, 3, []int{0, 1}},
		"capped, then stuck at the cap":       {[]reply{{5, fail(0)}, {5, fail(0, 1, 2, 3)}, {5, fail(0, 1, 2, 3)}, {5, nil}}, 3, []int{0, 1, 2, 3}},
		"capped all fail, then a new set":     {[]reply{{5, fail(0, 1, 2, 3)}, {4, fail(0, 1, 2)}, {3, fail(0, 1, 2)}}, 3, []int{0, 1, 2, 3}},
	} {
		t.Run(name, func(t *testing.T) {
			rounds := 0
			got, err := weaviateDeleteUntilDone(context.Background(), func(context.Context) (int64, map[uuid.UUID]error, error) {
				require.Less(t, rounds, len(tc.replies), "the loop ran past the last reply")
				r := tc.replies[rounds]
				rounds++
				return r.matches, r.failed, nil
			})
			require.NoError(t, err)
			assert.Equal(t, tc.wantRounds, rounds)
			want := make([]string, 0, len(tc.wantFailed))
			for _, i := range tc.wantFailed {
				want = append(want, ids[i].String())
			}
			gotIDs := make([]string, 0, len(got))
			for _, r := range got {
				gotIDs = append(gotIDs, r.ID)
				assert.Equal(t, DeleteStatusError, r.Status)
			}
			assert.ElementsMatch(t, want, gotIDs)
		})
	}

	t.Run("a round error stops the loop with the failures so far", func(t *testing.T) {
		rounds := 0
		got, err := weaviateDeleteUntilDone(context.Background(), func(context.Context) (int64, map[uuid.UUID]error, error) {
			rounds++
			if rounds == 1 {
				return 5, fail(0), nil
			}
			return 0, nil, fmt.Errorf("boom")
		})
		assert.EqualError(t, err, "boom")
		require.Len(t, got, 1)
		assert.Equal(t, ids[0].String(), got[0].ID)
	})
}

// DeleteAll removes every match, not only the first batch: Weaviate deletes
// at most QUERY_MAXIMUM_RESULTS objects (10,000 by default) per batch delete,
// and a sweep that stopped there would fall behind for good.
func TestWeaviateStore_DeleteAllPastTheBatchLimit(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration tests in short mode")
	}
	setup := NewTestSetup(t)
	defer setup.Cleanup(t)
	const className = "TestDeleteAllPastTheBatchLimit"
	ctx := setup.ctx
	_ = setup.Store.DeleteNamespace(ctx, className)
	require.NoError(t, setup.Store.CreateNamespace(ctx, className, 4, map[string]VectorStoreProperties{"kind": {DataType: VectorStorePropertyTypeString}}))
	defer func() { _ = setup.Store.DeleteNamespace(context.Background(), className) }()

	const n = 10_050
	handle := setup.Store.client.Collections.Use(className)
	for start := 0; start < n; start += 1000 {
		objects := make([]*data.Object, 0, 1000)
		for i := start; i < min(start+1000, n); i++ {
			id := uuid.New()
			objects = append(objects, &data.Object{
				UUID:       &id,
				Properties: map[string]any{"kind": "sweep"},
				Vectors:    []types.Vector{{Name: weaviateVectorName, Single: []float32{1, 0, 0, 0}}},
			})
		}
		_, err := handle.Data.Insert(ctx, objects...)
		require.NoError(t, err, "batch insert")
	}

	query := []Query{{Field: "kind", Operator: QueryOperatorEqual, Value: "sweep"}}
	_, err := setup.Store.DeleteAll(ctx, className, query)
	require.NoError(t, err)
	left, _, err := setup.Store.GetAll(ctx, className, query, nil, nil, 10)
	require.NoError(t, err)
	assert.Empty(t, left, "every match is deleted, past the first batch")
}

// TestWeaviateStoreSendsIntegrationHeader pins the X-Weaviate-Client-Integration
// header the store sends, and that a configured header of that name wins.
func TestWeaviateStoreSendsIntegrationHeader(t *testing.T) {
	logger := bifrost.NewDefaultLogger(schemas.LogLevelInfo)
	withVersion := context.WithValue(context.Background(), schemas.BifrostContextKeyRuntimeVersion, "v2.3.1")

	tests := []struct {
		name    string
		ctx     context.Context
		headers map[string]string
		want    string
	}{
		{name: "runtime version from the bootstrap context", ctx: withVersion, want: "bifrost/2.3.1"},
		{name: "no runtime version", ctx: context.Background(), want: "bifrost/unknown"},
		{name: "configured header wins", ctx: withVersion, headers: map[string]string{"x-weaviate-client-integration": "custom/1.0"}, want: "custom/1.0"},
		{name: "other configured headers are kept", ctx: withVersion, headers: map[string]string{"X-Custom": "value"}, want: "bifrost/2.3.1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got, custom string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got = r.Header.Get(weaviateIntegrationHeader)
				custom = r.Header.Get("X-Custom")
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"version":"1.41.1"}`))
			}))
			defer server.Close()

			config := WeaviateConfig{
				Scheme:     "http",
				Host:       schemas.NewSecretVar(strings.TrimPrefix(server.URL, "http://")),
				GrpcConfig: weaviateStubGRPC(t),
				Headers:    tt.headers,
			}
			var before map[string]string
			if tt.headers != nil {
				before = maps.Clone(tt.headers)
			}
			_, err := newWeaviateStore(tt.ctx, &config, logger)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.headers["X-Custom"], custom)
			assert.Equal(t, before, config.Headers, "configured headers must not be modified")
		})
	}
}

func TestCheckWeaviateServerVersion(t *testing.T) {
	for version, ok := range map[string]bool{
		"1.41.1": true, "1.39.0": true, "1.38.8": true, "1.38.7": false, "1.38.0": false,
		"1.37.15": true, "1.37.14": false, "1.36.9": false, "1.27.0": false, "2.0.0": true,
		"v1.38.8": true, "1.38.8-rc.0": true, "1.38.7-rc.1": false, "unknown": true, "": true,
	} {
		err := checkWeaviateServerVersion(version)
		assert.Equal(t, ok, err == nil, "version %q: %v", version, err)
	}
}

// weaviateStubServer answers /v1/meta with the given version and passes every
// other request to next, when set.
func weaviateStubServer(t *testing.T, listen string, version string, next http.HandlerFunc) *httptest.Server {
	t.Helper()
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if next != nil && r.URL.Path != "/v1/meta" {
			next(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"version":%q}`, version)
	})
	if listen == "" {
		return httptest.NewServer(handler)
	}
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		t.Skipf("cannot listen on %s: %v", listen, err)
	}
	server := httptest.NewUnstartedServer(handler)
	server.Listener = ln
	server.Start()
	return server
}

// weaviateStubGRPC starts a gRPC server that answers every call with an
// error, as Weaviate answers a read of a collection it does not hold, and
// returns the grpc_config naming it. A stub REST server has no gRPC port of
// its own, and the store checks gRPC at startup.
func weaviateStubGRPC(t *testing.T) *WeaviateGrpcConfig {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := grpc.NewServer(grpc.UnknownServiceHandler(func(any, grpc.ServerStream) error {
		return status.Error(codes.Unknown, "could not find class in schema")
	}))
	go func() { _ = server.Serve(ln) }()
	t.Cleanup(server.Stop)
	return &WeaviateGrpcConfig{Host: schemas.NewSecretVar(ln.Addr().String())}
}

// A gRPC endpoint that cannot serve Weaviate's reads and writes fails at
// startup, although the REST endpoint answers: a closed port, a port that
// does not speak gRPC, and a gRPC server that is not Weaviate.
func TestWeaviateStoreChecksGRPCAtStartup(t *testing.T) {
	logger := bifrost.NewDefaultLogger(schemas.LogLevelError)
	rest := weaviateStubServer(t, "", "1.41.1", nil)
	defer rest.Close()
	restHost := strings.TrimPrefix(rest.URL, "http://")

	closed, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	closedAddr := closed.Addr().String()
	require.NoError(t, closed.Close())

	other, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	otherServer := grpc.NewServer()
	go func() { _ = otherServer.Serve(other) }()
	defer otherServer.Stop()

	for name, grpcHost := range map[string]string{
		"closed port":           closedAddr,
		"not a gRPC port":       restHost,
		"gRPC but not Weaviate": other.Addr().String(),
	} {
		t.Run(name, func(t *testing.T) {
			started := time.Now()
			store, err := newWeaviateStore(context.Background(), &WeaviateConfig{
				Scheme:     "http",
				Host:       schemas.NewSecretVar(restHost),
				Timeout:    schemas.Duration(2 * time.Second),
				GrpcConfig: &WeaviateGrpcConfig{Host: schemas.NewSecretVar(grpcHost)},
			}, logger)
			require.ErrorContains(t, err, "failed to reach weaviate over gRPC")
			assert.Nil(t, store)
			assert.Less(t, time.Since(started), 5*time.Second)
		})
	}

	t.Run("an answering gRPC endpoint passes", func(t *testing.T) {
		store, err := newWeaviateStore(context.Background(), &WeaviateConfig{
			Scheme:     "http",
			Host:       schemas.NewSecretVar(restHost),
			GrpcConfig: weaviateStubGRPC(t),
		}, logger)
		require.NoError(t, err)
		require.NoError(t, store.Close(context.Background(), ""))
	})
}

// A read the server refuses for its size is made again in halves, down to
// one id; any other error, and a refused read of one id, is returned.
func TestWeaviateReadInHalves(t *testing.T) {
	ids := make([]uuid.UUID, 10)
	for i := range ids {
		ids[i] = uuid.New()
	}
	tooLarge := status.Error(codes.ResourceExhausted, "trying to send message larger than max")

	for name, tc := range map[string]struct {
		fits      int
		wantReads []int
	}{
		"everything fits":     {10, []int{10}},
		"half fits":           {5, []int{10, 5, 5}},
		"three fit":           {3, []int{10, 5, 2, 3, 5, 2, 3}},
		"only single ids fit": {1, []int{10, 5, 2, 1, 1, 3, 1, 2, 1, 1, 5, 2, 1, 1, 3, 1, 2, 1, 1}},
	} {
		t.Run(name, func(t *testing.T) {
			var reads []int
			var read []uuid.UUID
			err := weaviateReadInHalves(ids, func(batch []uuid.UUID) error {
				reads = append(reads, len(batch))
				if len(batch) > tc.fits {
					return fmt.Errorf("over all: grpc: %w", tooLarge)
				}
				read = append(read, batch...)
				return nil
			})
			require.NoError(t, err)
			assert.Equal(t, tc.wantReads, reads)
			assert.Equal(t, ids, read, "every id is read once, in order")
		})
	}

	t.Run("one id that does not fit is an error", func(t *testing.T) {
		reads := 0
		err := weaviateReadInHalves(ids[:4], func(batch []uuid.UUID) error {
			reads++
			return tooLarge
		})
		assert.ErrorIs(t, err, tooLarge)
		assert.Equal(t, 3, reads, "4 ids, 2, then 1: the first single id ends the read")
	})

	t.Run("another error is not retried", func(t *testing.T) {
		reads := 0
		err := weaviateReadInHalves(ids, func([]uuid.UUID) error {
			reads++
			return status.Error(codes.Unavailable, "down")
		})
		assert.Equal(t, codes.Unavailable, status.Code(err))
		assert.Equal(t, 1, reads)
	})
}

func TestWeaviateStoreRefusesUnsupportedServerVersions(t *testing.T) {
	logger := bifrost.NewDefaultLogger(schemas.LogLevelInfo)
	for version, ok := range map[string]bool{"1.38.7": false, "1.32.4": false, "1.38.8": true} {
		server := weaviateStubServer(t, "", version, nil)
		config := WeaviateConfig{Scheme: "http", Host: schemas.NewSecretVar(strings.TrimPrefix(server.URL, "http://")), GrpcConfig: weaviateStubGRPC(t)}
		_, err := newWeaviateStore(context.Background(), &config, logger)
		server.Close()
		if ok {
			assert.NoError(t, err, version)
		} else {
			assert.ErrorContains(t, err, "is not supported", version)
		}
	}
}

// An IPv6 literal host reaches the server: the client joins host and port
// without adding brackets itself.
func TestWeaviateStoreReachesIPv6Hosts(t *testing.T) {
	var got string
	server := weaviateStubServer(t, "[::1]:0", "1.41.1", nil)
	defer server.Close()
	server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Host
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"version":"1.41.1"}`))
	})
	config := WeaviateConfig{Scheme: "http", Host: schemas.NewSecretVar(strings.TrimPrefix(server.URL, "http://")), GrpcConfig: weaviateStubGRPC(t)}
	_, err := newWeaviateStore(context.Background(), &config, bifrost.NewDefaultLogger(schemas.LogLevelInfo))
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(got, "[::1]:"), "host %q", got)
}

// OIDC grants find the token endpoint through the server's configuration and
// the issuer's discovery document, send the password exactly as configured,
// and give up on a token endpoint that does not answer within the timeout.
func TestWeaviateStoreOIDCGrants(t *testing.T) {
	logger := bifrost.NewDefaultLogger(schemas.LogLevelInfo)
	// newOIDCServerWithIssuer serves Weaviate's OIDC configuration, whose href
	// names the issuer's discovery document at /issuer/...; issuer answers it.
	newOIDCServerWithIssuer := func(t *testing.T, token, issuer func(w http.ResponseWriter, r *http.Request, base string)) *httptest.Server {
		var server *httptest.Server
		server = weaviateStubServer(t, "", "1.41.1", func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/.well-known/openid-configuration":
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(w, `{"href":%q,"clientId":"bifrost-client","scopes":["openid"]}`, server.URL+"/issuer/.well-known/openid-configuration")
			case "/issuer/.well-known/openid-configuration":
				issuer(w, r, server.URL)
			case "/token":
				token(w, r, server.URL)
			default:
				http.NotFound(w, r)
			}
		})
		return server
	}
	serveTokenEndpoint := func(w http.ResponseWriter, _ *http.Request, base string) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"issuer":%q,"token_endpoint":%q}`, base+"/issuer", base+"/token")
	}
	newOIDCServer := func(t *testing.T, token http.HandlerFunc) *httptest.Server {
		return newOIDCServerWithIssuer(t, func(w http.ResponseWriter, r *http.Request, _ string) { token(w, r) }, serveTokenEndpoint)
	}
	issue := func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"tok","token_type":"Bearer","expires_in":3600}`))
	}

	t.Run("password grant keeps the password exactly", func(t *testing.T) {
		var form url.Values
		var clientID string
		server := newOIDCServer(t, func(w http.ResponseWriter, r *http.Request) {
			require.NoError(t, r.ParseForm())
			form = r.PostForm
			// oauth2 sends the client id as basic auth or as a form field.
			clientID = form.Get("client_id")
			if id, _, ok := r.BasicAuth(); ok {
				clientID = id
			}
			issue(w)
		})
		defer server.Close()
		config := WeaviateConfig{
			Scheme:     "http",
			Host:       schemas.NewSecretVar(strings.TrimPrefix(server.URL, "http://")),
			GrpcConfig: weaviateStubGRPC(t),
			Auth:       &WeaviateAuthConfig{Username: schemas.NewSecretVar("user"), Password: schemas.NewSecretVar(" pass word ")},
		}
		store, err := newWeaviateStore(context.Background(), &config, logger)
		require.NoError(t, err)
		defer store.Close(context.Background(), "")
		assert.Equal(t, "password", form.Get("grant_type"))
		assert.Equal(t, "user", form.Get("username"))
		assert.Equal(t, " pass word ", form.Get("password"))
		assert.Equal(t, "bifrost-client", clientID)
		assert.Equal(t, "offline_access openid", form.Get("scope"))
	})

	t.Run("client credentials give up on a stalled token endpoint", func(t *testing.T) {
		release := make(chan struct{})
		server := newOIDCServer(t, func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-release:
			case <-time.After(10 * time.Second):
			}
			issue(w)
		})
		defer server.Close()
		defer close(release)
		config := WeaviateConfig{
			Scheme:     "http",
			Host:       schemas.NewSecretVar(strings.TrimPrefix(server.URL, "http://")),
			GrpcConfig: weaviateStubGRPC(t),
			Timeout:    schemas.Duration(300 * time.Millisecond),
			Auth:       &WeaviateAuthConfig{ClientSecret: schemas.NewSecretVar("secret")},
		}
		start := time.Now()
		_, err := newWeaviateStore(context.Background(), &config, logger)
		require.Error(t, err)
		assert.Less(t, time.Since(start), 5*time.Second)
	})

	t.Run("client credentials send the secret and scopes", func(t *testing.T) {
		var form url.Values
		server := newOIDCServer(t, func(w http.ResponseWriter, r *http.Request) {
			require.NoError(t, r.ParseForm())
			form = r.PostForm
			issue(w)
		})
		defer server.Close()
		config := WeaviateConfig{
			Scheme:     "http",
			Host:       schemas.NewSecretVar(strings.TrimPrefix(server.URL, "http://")),
			GrpcConfig: weaviateStubGRPC(t),
			Auth:       &WeaviateAuthConfig{ClientSecret: schemas.NewSecretVar("secret"), Scopes: []string{"extra"}},
		}
		store, err := newWeaviateStore(context.Background(), &config, logger)
		require.NoError(t, err)
		defer store.Close(context.Background(), "")
		assert.Equal(t, "client_credentials", form.Get("grant_type"))
		assert.Equal(t, "secret", form.Get("client_secret"))
		assert.Equal(t, "offline_access extra openid", form.Get("scope"))
	})

	t.Run("the issuer discovery gets none of the configured headers", func(t *testing.T) {
		var issuerHeader string
		server := newOIDCServerWithIssuer(t,
			func(w http.ResponseWriter, _ *http.Request, _ string) { issue(w) },
			func(w http.ResponseWriter, r *http.Request, base string) {
				issuerHeader = r.Header.Get("X-Module-Key")
				serveTokenEndpoint(w, r, base)
			})
		defer server.Close()
		config := WeaviateConfig{
			Scheme:     "http",
			Host:       schemas.NewSecretVar(strings.TrimPrefix(server.URL, "http://")),
			GrpcConfig: weaviateStubGRPC(t),
			Headers:    map[string]string{"X-Module-Key": "module-secret"},
			Auth:       &WeaviateAuthConfig{ClientSecret: schemas.NewSecretVar("secret")},
		}
		store, err := newWeaviateStore(context.Background(), &config, logger)
		require.NoError(t, err)
		defer store.Close(context.Background(), "")
		assert.Empty(t, issuerHeader)
	})

	t.Run("the configured headers follow no redirect to another origin", func(t *testing.T) {
		var elsewhereHeader string
		elsewhereCalled := false
		elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			elsewhereCalled = true
			elsewhereHeader = r.Header.Get("X-Module-Key")
			http.NotFound(w, r)
		}))
		defer elsewhere.Close()

		for name, tc := range map[string]struct {
			location func(base string) string
			err      string
		}{
			"another host": {func(string) string { return elsewhere.URL + "/v1/.well-known/openid-configuration" }, "openid configuration: HTTP 307"},
			"same origin":  {func(base string) string { return base + "/moved/openid-configuration" }, ""},
		} {
			t.Run(name, func(t *testing.T) {
				elsewhereCalled, elsewhereHeader = false, ""
				var movedHeader string
				var server *httptest.Server
				server = weaviateStubServer(t, "", "1.41.1", func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/v1/.well-known/openid-configuration":
						http.Redirect(w, r, tc.location(server.URL), http.StatusTemporaryRedirect)
					case "/moved/openid-configuration":
						movedHeader = r.Header.Get("X-Module-Key")
						w.Header().Set("Content-Type", "application/json")
						_, _ = fmt.Fprintf(w, `{"href":%q,"clientId":"bifrost-client"}`, server.URL+"/issuer/.well-known/openid-configuration")
					case "/issuer/.well-known/openid-configuration":
						serveTokenEndpoint(w, r, server.URL)
					case "/token":
						issue(w)
					default:
						http.NotFound(w, r)
					}
				})
				defer server.Close()
				config := WeaviateConfig{
					Scheme:     "http",
					Host:       schemas.NewSecretVar(strings.TrimPrefix(server.URL, "http://")),
					GrpcConfig: weaviateStubGRPC(t),
					Headers:    map[string]string{"X-Module-Key": "module-secret"},
					Auth:       &WeaviateAuthConfig{ClientSecret: schemas.NewSecretVar("secret")},
				}
				store, err := newWeaviateStore(context.Background(), &config, logger)
				if tc.err != "" {
					require.ErrorContains(t, err, tc.err)
				} else {
					require.NoError(t, err)
					defer store.Close(context.Background(), "")
					assert.Equal(t, "module-secret", movedHeader)
				}
				assert.False(t, elsewhereCalled, "the other origin is never requested")
				assert.Empty(t, elsewhereHeader)
			})
		}
	})

	for name, tc := range map[string]struct {
		issuer func(w http.ResponseWriter, r *http.Request, base string)
		err    string
	}{
		"issuer document without token_endpoint": {
			issuer: func(w http.ResponseWriter, _ *http.Request, base string) {
				_, _ = fmt.Fprintf(w, `{"issuer":%q}`, base+"/issuer")
			},
			err: "has no token_endpoint",
		},
		"issuer document not found": {
			issuer: func(w http.ResponseWriter, r *http.Request, _ string) { http.NotFound(w, r) },
			err:    "issuer discovery: HTTP 404",
		},
	} {
		t.Run(name, func(t *testing.T) {
			tokenCalled := false
			server := newOIDCServerWithIssuer(t, func(w http.ResponseWriter, _ *http.Request, _ string) {
				tokenCalled = true
				issue(w)
			}, tc.issuer)
			defer server.Close()
			for grant, auth := range map[string]*WeaviateAuthConfig{
				"client credentials": {ClientSecret: schemas.NewSecretVar("secret")},
				"password":           {Username: schemas.NewSecretVar("user"), Password: schemas.NewSecretVar("pass")},
			} {
				config := WeaviateConfig{
					Scheme:     "http",
					Host:       schemas.NewSecretVar(strings.TrimPrefix(server.URL, "http://")),
					GrpcConfig: weaviateStubGRPC(t),
					Auth:       auth,
				}
				_, err := newWeaviateStore(context.Background(), &config, logger)
				assert.ErrorContains(t, err, tc.err, grant)
			}
			assert.False(t, tokenCalled, "no token request without a token endpoint")
		})
	}
}

func TestWeaviateCloudEndpoint(t *testing.T) {
	key := schemas.NewSecretVar("key")
	cluster := "abc123.c0.europe-west3.gcp.weaviate.cloud"
	want := weaviateEndpoint{scheme: "https", httpHost: cluster, httpPort: "443", grpcHost: "grpc-" + cluster, grpcPort: "443"}
	for name, host := range map[string]string{
		"console URL":        "https://" + cluster,
		"URL with a slash":   "https://" + cluster + "/",
		"bare host":          cluster,
		"host with port 443": cluster + ":443",
		"URL with spaces":    "  https://" + cluster + "  ",
		"uppercase scheme":   "HTTPS://" + cluster,
		"URL with a v1 path": "https://" + cluster + "/v1",
	} {
		t.Run(name, func(t *testing.T) {
			got, err := resolveWeaviateEndpoint(&WeaviateConfig{Cloud: true, Host: schemas.NewSecretVar(host), APIKey: key}, nil)
			require.NoError(t, err)
			assert.Equal(t, want, got)
		})
	}

	t.Run("scheme may be omitted or https", func(t *testing.T) {
		for _, scheme := range []string{"", "https", "HTTPS"} {
			_, err := resolveWeaviateEndpoint(&WeaviateConfig{Cloud: true, Scheme: scheme, Host: schemas.NewSecretVar(cluster), APIKey: key}, nil)
			assert.NoError(t, err, scheme)
		}
	})
	t.Run("auth block instead of an api key", func(t *testing.T) {
		_, err := resolveWeaviateEndpoint(&WeaviateConfig{Cloud: true, Host: schemas.NewSecretVar(cluster),
			Auth: &WeaviateAuthConfig{BearerToken: schemas.NewSecretVar("token")}}, nil)
		assert.NoError(t, err)
	})

	for name, tc := range map[string]struct {
		config WeaviateConfig
		err    string
	}{
		"http URL":       {WeaviateConfig{Cloud: true, Host: schemas.NewSecretVar("http://" + cluster), APIKey: key}, "https URL"},
		"http scheme":    {WeaviateConfig{Cloud: true, Scheme: "http", Host: schemas.NewSecretVar(cluster), APIKey: key}, "uses https"},
		"other port":     {WeaviateConfig{Cloud: true, Host: schemas.NewSecretVar(cluster + ":8080"), APIKey: key}, "port 443"},
		"grpc_config":    {WeaviateConfig{Cloud: true, Host: schemas.NewSecretVar(cluster), APIKey: key, GrpcConfig: &WeaviateGrpcConfig{Host: schemas.NewSecretVar("x:1")}}, "remove grpc_config"},
		"no credentials": {WeaviateConfig{Cloud: true, Host: schemas.NewSecretVar(cluster)}, "api_key or the auth block"},
		"empty api key":  {WeaviateConfig{Cloud: true, Host: schemas.NewSecretVar(cluster), APIKey: schemas.NewSecretVar("")}, "api_key or the auth block"},
		"no host":        {WeaviateConfig{Cloud: true, APIKey: key}, "host is required"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := resolveWeaviateEndpoint(&tc.config, nil)
			assert.ErrorContains(t, err, tc.err)
		})
	}

	t.Run("without cloud the scheme is required", func(t *testing.T) {
		_, err := resolveWeaviateEndpoint(&WeaviateConfig{Host: schemas.NewSecretVar(cluster), APIKey: key}, nil)
		assert.ErrorContains(t, err, "scheme is required")
	})
}

// A host is a secret value and may carry credentials: no endpoint error, on
// the cloud path, the REST host or the gRPC host, quotes any part of it.
func TestWeaviateEndpointErrorsDoNotQuoteTheHost(t *testing.T) {
	const secret = "s3cr3tMARK"
	key := schemas.NewSecretVar("key")
	cluster := "abc123.c0.europe-west3.gcp.weaviate.cloud"
	for name, config := range map[string]WeaviateConfig{
		"cloud URL with user and password":  {Cloud: true, Host: schemas.NewSecretVar("https://user:" + secret + "@" + cluster), APIKey: key},
		"cloud URL with a user":             {Cloud: true, Host: schemas.NewSecretVar("https://" + secret + "@" + cluster), APIKey: key},
		"cloud host with user and password": {Cloud: true, Host: schemas.NewSecretVar("user:" + secret + "@" + cluster), APIKey: key},
		"cloud non-https scheme":            {Cloud: true, Host: schemas.NewSecretVar(secret + "://" + cluster), APIKey: key},
		"cloud other port":                  {Cloud: true, Host: schemas.NewSecretVar(cluster + ":" + secret), APIKey: key},
		"cloud invalid host":                {Cloud: true, Host: schemas.NewSecretVar("https://" + secret + "?x=1"), APIKey: key},
		"host with user and password":       {Scheme: "https", Host: schemas.NewSecretVar("user:" + secret + "@weaviate.example.com")},
		"host with a user and no port":      {Scheme: "https", Host: schemas.NewSecretVar(secret + "@weaviate.example.com")},
		"host with a bad port":              {Scheme: "https", Host: schemas.NewSecretVar("weaviate.example.com:" + secret)},
		"host with no host part":            {Scheme: "https", Host: schemas.NewSecretVar(":" + secret)},
		"host with too many colons":         {Scheme: "https", Host: schemas.NewSecretVar("a:b:" + secret)},
		"grpc host with credentials": {Scheme: "https", Host: schemas.NewSecretVar("weaviate.example.com"),
			GrpcConfig: &WeaviateGrpcConfig{Host: schemas.NewSecretVar("user:" + secret + "@grpc.example.com:443")}},
		"grpc host with a bad port": {Scheme: "https", Host: schemas.NewSecretVar("weaviate.example.com"),
			GrpcConfig: &WeaviateGrpcConfig{Host: schemas.NewSecretVar("grpc.example.com:" + secret)}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := resolveWeaviateEndpoint(&config, nil)
			require.Error(t, err)
			assert.NotContains(t, err.Error(), secret)
		})
	}
}

// TestWeaviateStoreConnectsToCloud runs against a real Weaviate Cloud cluster
// when WEAVIATE_CLOUD_URL and WEAVIATE_CLOUD_API_KEY are set.
func TestWeaviateStoreConnectsToCloud(t *testing.T) {
	url, key := getEnvWithDefault("WEAVIATE_CLOUD_URL", ""), getEnvWithDefault("WEAVIATE_CLOUD_API_KEY", "")
	if url == "" || key == "" {
		t.Skip("WEAVIATE_CLOUD_URL and WEAVIATE_CLOUD_API_KEY are not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	config := WeaviateConfig{Cloud: true, Host: schemas.NewSecretVar(url), APIKey: schemas.NewSecretVar(key)}
	store, err := newWeaviateStore(ctx, &config, bifrost.NewDefaultLogger(schemas.LogLevelInfo))
	require.NoError(t, err)
	defer store.Close(ctx, "")

	// A collection of this run's own, so a concurrent run on the same cluster
	// is never touched; it is removed only once this run created it.
	className := "BifrostCloudConnectionTest" + strings.ReplaceAll(uuid.NewString(), "-", "")
	require.NoError(t, store.CreateNamespace(ctx, className, 4, map[string]VectorStoreProperties{"key": {DataType: VectorStorePropertyTypeString}}))
	defer store.DeleteNamespace(ctx, className)

	// A write and a read go over gRPC, so they prove the derived gRPC endpoint.
	id := generateUUID()
	require.NoError(t, store.Add(ctx, className, id, []float32{0.1, 0.2, 0.3, 0.4}, map[string]interface{}{"key": "cloud"}))
	got, err := store.GetChunks(ctx, className, []string{id})
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "cloud", got[0].Properties["key"])
}
