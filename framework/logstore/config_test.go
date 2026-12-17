package logstore

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/objectstore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestConfig_UnmarshalCaptureClientIP keeps client IP capture opt-in: absent means off, and the flag survives a disabled store and a config-store round trip.
func TestConfig_UnmarshalCaptureClientIP(t *testing.T) {
	var cfg Config
	require.NoError(t, json.Unmarshal([]byte(`{"enabled":true,"type":"sqlite","config":{"path":"logs.db"}}`), &cfg))
	assert.False(t, cfg.CaptureClientIP, "client IP capture is off unless configured")

	cfg = Config{}
	require.NoError(t, json.Unmarshal([]byte(`{"enabled":false,"capture_client_ip":true}`), &cfg))
	assert.True(t, cfg.CaptureClientIP)

	cfg = Config{}
	require.NoError(t, json.Unmarshal([]byte(`{"enabled":true,"type":"sqlite","config":{"path":"logs.db"},"capture_client_ip":true}`), &cfg))
	data, err := json.Marshal(&cfg)
	require.NoError(t, err)
	var roundTripped Config
	require.NoError(t, json.Unmarshal(data, &roundTripped))
	assert.True(t, roundTripped.CaptureClientIP, "the flag persists through the config store's JSON column")
}

// The log database holds request and response content, so a database file the store creates is
// readable and writable by the process owner only. A file that already exists keeps its mode.
func TestSQLiteLogStoreCreatesOwnerOnlyDatabaseFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits")
	}
	ctx := context.Background()

	created := filepath.Join(t.TempDir(), "logs.db")
	store, err := newSqliteLogStore(ctx, &SQLiteConfig{Path: created}, asyncTestLogger{})
	require.NoError(t, err)
	t.Cleanup(func() { store.Close(ctx) })
	info, err := os.Stat(created)
	require.NoError(t, err)
	assert.Zero(t, info.Mode().Perm()&0o077, "no group or other access, whatever the umask: mode %o", info.Mode().Perm())

	existing := filepath.Join(t.TempDir(), "logs.db")
	require.NoError(t, os.WriteFile(existing, nil, 0o640))
	require.NoError(t, os.Chmod(existing, 0o640))
	kept, err := newSqliteLogStore(ctx, &SQLiteConfig{Path: existing}, asyncTestLogger{})
	require.NoError(t, err)
	t.Cleanup(func() { kept.Close(ctx) })
	info, err = os.Stat(existing)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o640), info.Mode().Perm())
}

// The driver treats everything after a "?" in the path as options, so such a path would open a
// different file from the one created here. It is refused instead of silently using another file.
func TestSQLiteLogStoreRefusesAPathWithAQueryMarker(t *testing.T) {
	dir := t.TempDir()
	_, err := newSqliteLogStore(context.Background(), &SQLiteConfig{Path: filepath.Join(dir, "logs.db?x")}, asyncTestLogger{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "?")
	entries, readErr := os.ReadDir(dir)
	require.NoError(t, readErr)
	assert.Empty(t, entries, "no file is created for a refused path")
}

// A path written as a SQLite URI ("file:logs.db") names two different files: the one created
// here would be literally "file:logs.db", while the driver opens "logs.db" and creates it with
// its own default mode. It is refused, so the database is always the file made owner-only.
func TestSQLiteLogStoreRefusesAFileURIPath(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	for _, path := range []string{"file:logs.db", "FILE:logs.db", "file:" + filepath.Join(dir, "logs.db")} {
		_, err := newSqliteLogStore(context.Background(), &SQLiteConfig{Path: path}, asyncTestLogger{})
		require.Error(t, err, "path %q", path)
		require.Contains(t, err.Error(), "file:", "path %q", path)
	}
	entries, readErr := os.ReadDir(dir)
	require.NoError(t, readErr)
	require.Empty(t, entries, "no file is created for a refused path")
}

func TestValidateObjectStoragePeers(t *testing.T) {
	local := &objectstore.Config{ID: "us", Type: objectstore.StoreTypeS3}
	bucket := schemas.SecretVar{Val: "logs"}
	endpoint := schemas.NewSecretVar("https://acct.blob.core.windows.net")
	cases := []struct {
		name    string
		cfg     Config
		wantErr string
	}{
		{"no peers and no id", Config{ObjectStorage: &objectstore.Config{Type: objectstore.StoreTypeS3}}, ""},
		{"no object storage at all", Config{}, ""},
		{"valid", Config{ObjectStorage: local, ObjectStoragePeers: []*objectstore.Config{{ID: "eu", Type: objectstore.StoreTypeS3, Bucket: bucket}, {ID: "ap", Type: objectstore.StoreTypeAzure, Bucket: bucket, Endpoint: endpoint}}}, ""},
		{"azure peer without an auth mode", Config{ObjectStorage: local, ObjectStoragePeers: []*objectstore.Config{{ID: "ap", Type: objectstore.StoreTypeAzure, Bucket: bucket}}}, "object_storage_peers[0]: objectstore: azure needs connection_string, or endpoint"},
		{"azure peer with a blank endpoint", Config{ObjectStorage: local, ObjectStoragePeers: []*objectstore.Config{{ID: "ap", Type: objectstore.StoreTypeAzure, Bucket: bucket, Endpoint: schemas.NewSecretVar(" ")}}}, "object_storage_peers[0]: objectstore: azure endpoint must resolve to a non-empty"},
		{"azure peer with a blank connection string", Config{ObjectStorage: local, ObjectStoragePeers: []*objectstore.Config{{ID: "ap", Type: objectstore.StoreTypeAzure, Bucket: bucket, ConnectionString: schemas.NewSecretVar(" ")}}}, "object_storage_peers[0]: objectstore: azure connection_string must resolve to a non-empty"},
		{"azure peer with a malformed connection string", Config{ObjectStorage: local, ObjectStoragePeers: []*objectstore.Config{{ID: "ap", Type: objectstore.StoreTypeAzure, Bucket: bucket, ConnectionString: schemas.NewSecretVar("invalid")}}}, "object_storage_peers[0]: objectstore: azure connection_string is invalid"},
		{"azure peer with a relative endpoint", Config{ObjectStorage: local, ObjectStoragePeers: []*objectstore.Config{{ID: "ap", Type: objectstore.StoreTypeAzure, Bucket: bucket, Endpoint: schemas.NewSecretVar("not-a-url")}}}, "object_storage_peers[0]: objectstore: azure endpoint \"not-a-url\" must be an absolute Blob service URL"},
		{"azure peer with both auth modes", Config{ObjectStorage: local, ObjectStoragePeers: []*objectstore.Config{{ID: "ap", Type: objectstore.StoreTypeAzure, Bucket: bucket, Endpoint: endpoint, ConnectionString: schemas.NewSecretVar("x")}}}, "object_storage_peers[0]: objectstore: azure connection_string and endpoint are mutually exclusive"},
		{"peers without local", Config{ObjectStoragePeers: []*objectstore.Config{{ID: "eu", Type: objectstore.StoreTypeS3, Bucket: bucket}}}, "needs object_storage"},
		{"local without id", Config{ObjectStorage: &objectstore.Config{}, ObjectStoragePeers: []*objectstore.Config{{ID: "eu", Type: objectstore.StoreTypeS3, Bucket: bucket}}}, "object_storage.id is required"},
		{"peer without id", Config{ObjectStorage: local, ObjectStoragePeers: []*objectstore.Config{{ID: "eu", Type: objectstore.StoreTypeS3, Bucket: bucket}, {}}}, "object_storage_peers[1].id"},
		{"nil peer", Config{ObjectStorage: local, ObjectStoragePeers: []*objectstore.Config{nil}}, "object_storage_peers[0].id"},
		{"peer reuses local id", Config{ObjectStorage: local, ObjectStoragePeers: []*objectstore.Config{{ID: "us", Type: objectstore.StoreTypeS3, Bucket: bucket}}}, `"us" is used more than once`},
		{"duplicate peers", Config{ObjectStorage: local, ObjectStoragePeers: []*objectstore.Config{{ID: "eu", Type: objectstore.StoreTypeS3, Bucket: bucket}, {ID: "eu", Type: objectstore.StoreTypeS3, Bucket: bucket}}}, `"eu" is used more than once`},
		{"local id too long", Config{ObjectStorage: &objectstore.Config{ID: strings.Repeat("x", 65)}}, "object_storage.id is longer than 64"},
		{"peer id too long", Config{ObjectStorage: local, ObjectStoragePeers: []*objectstore.Config{{ID: strings.Repeat("x", 65), Type: objectstore.StoreTypeS3, Bucket: bucket}}}, "object_storage_peers[0].id is longer than 64"},
		{"id at the limit", Config{ObjectStorage: &objectstore.Config{ID: strings.Repeat("x", 64)}}, ""},
		{"multibyte local id at the limit", Config{ObjectStorage: &objectstore.Config{ID: strings.Repeat("é", 64)}}, ""},
		{"multibyte peer id at the limit", Config{ObjectStorage: local, ObjectStoragePeers: []*objectstore.Config{{ID: strings.Repeat("é", 64), Type: objectstore.StoreTypeS3, Bucket: bucket}}}, ""},
		{"multibyte local id over the limit", Config{ObjectStorage: &objectstore.Config{ID: strings.Repeat("é", 65)}}, "object_storage.id is longer than 64"},
		{"multibyte peer id over the limit", Config{ObjectStorage: local, ObjectStoragePeers: []*objectstore.Config{{ID: strings.Repeat("é", 65), Type: objectstore.StoreTypeS3, Bucket: bucket}}}, "object_storage_peers[0].id is longer than 64"},
		{"peer with an unknown backend", Config{ObjectStorage: local, ObjectStoragePeers: []*objectstore.Config{{ID: "eu", Type: "nope"}}}, `object_storage_peers[0]: unsupported type "nope"`},
		{"peer without a bucket", Config{ObjectStorage: local, ObjectStoragePeers: []*objectstore.Config{{ID: "eu", Type: objectstore.StoreTypeS3}}}, "object_storage_peers[0]: bucket is required"},
		{"peer with a format its backend cannot hold", Config{ObjectStorage: local, ObjectStoragePeers: []*objectstore.Config{{ID: "eu", Type: objectstore.StoreTypeGCS, Format: objectstore.FormatParquet, Bucket: bucket}}}, "object_storage_peers[0]: objectstore: parquet format is not supported for gcs"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.cfg.ValidateObjectStoragePeers()
			if tc.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

func TestConfig_UnmarshalObjectStoragePeers(t *testing.T) {
	var cfg Config
	require.NoError(t, json.Unmarshal([]byte(`{
		"enabled": true, "type": "sqlite", "config": {"path": "logs.db"},
		"object_storage": {"id": "us", "type": "s3", "bucket": "us-bucket"},
		"object_storage_peers": [{"id": "eu", "type": "s3", "bucket": "eu-bucket", "region": "eu-west-1", "prefix": "eu-logs", "format": "parquet"}]
	}`), &cfg))
	require.Len(t, cfg.ObjectStoragePeers, 1)
	assert.Equal(t, "us", cfg.ObjectStorage.ID)
	peer := cfg.ObjectStoragePeers[0]
	assert.Equal(t, "eu", peer.ID)
	assert.Equal(t, "eu-bucket", peer.Bucket.Val)
	assert.Equal(t, "eu-logs", peer.GetPrefix())
	assert.Equal(t, objectstore.FormatParquet, peer.ResolvedFormat())

	// The peers survive a config-store round trip, as the rest of the section does.
	data, err := json.Marshal(&cfg)
	require.NoError(t, err)
	var again Config
	require.NoError(t, json.Unmarshal(data, &again))
	require.Len(t, again.ObjectStoragePeers, 1)
	assert.Equal(t, "eu", again.ObjectStoragePeers[0].ID)

	var disabled Config
	require.NoError(t, json.Unmarshal([]byte(`{"enabled": false, "object_storage_peers": [{"id": "eu", "type": "s3", "bucket": "b"}]}`), &disabled))
	assert.Len(t, disabled.ObjectStoragePeers, 1, "a disabled store keeps its peers")
}

// TestConfigObjectStorageRoutesRoundTrip checks that routes survive the
// custom UnmarshalJSON and a marshal/unmarshal cycle, which is how the
// config store persists the logs store config.
func TestConfigObjectStorageRoutesRoundTrip(t *testing.T) {
	raw := `{
		"enabled": true,
		"type": "sqlite",
		"config": {"path": "./logs.db"},
		"object_storage_routes": [{
			"name": "guardrail-flagged",
			"match": {"guardrail_outcomes": ["blocked"], "guardrail_phases": ["input"], "status_codes": [400]},
			"object_storage": {"type": "s3", "bucket": "quarantine", "prefix": "flagged"}
		}]
	}`
	var cfg Config
	require.NoError(t, json.Unmarshal([]byte(raw), &cfg))
	require.Len(t, cfg.ObjectStorageRoutes, 1)
	route := cfg.ObjectStorageRoutes[0]
	assert.Equal(t, "guardrail-flagged", route.Name)
	assert.Equal(t, []string{"blocked"}, route.Match.GuardrailOutcomes)
	assert.Equal(t, []int{400}, route.Match.StatusCodes)
	require.NotNil(t, route.ObjectStorage)
	assert.Equal(t, "flagged", route.ObjectStorage.GetPrefix())

	encoded, err := json.Marshal(&cfg)
	require.NoError(t, err)
	var again Config
	require.NoError(t, json.Unmarshal(encoded, &again))
	assert.Equal(t, cfg.ObjectStorageRoutes[0].Match, again.ObjectStorageRoutes[0].Match)
	assert.Equal(t, "quarantine", again.ObjectStorageRoutes[0].ObjectStorage.Bucket.GetValue())
}

// TestConfigValidateRoutes checks each startup rejection.
func TestConfigValidateRoutes(t *testing.T) {
	bucket := func() *objectstore.Config {
		return &objectstore.Config{Type: objectstore.StoreTypeS3, Bucket: *schemas.NewSecretVar("b")}
	}
	match := ObjectStorageRouteMatch{GuardrailOutcomes: []string{GuardrailOutcomeBlocked}}
	cases := map[string][]ObjectStorageRoute{
		"missing name":       {{Match: match, ObjectStorage: bucket()}},
		"invalid name":       {{Name: "Flagged", Match: match, ObjectStorage: bucket()}},
		"duplicate name":     {{Name: "a", Match: match, ObjectStorage: bucket()}, {Name: "a", Match: match, ObjectStorage: bucket()}},
		"empty match":        {{Name: "a", ObjectStorage: bucket()}},
		"unknown outcome":    {{Name: "a", Match: ObjectStorageRouteMatch{GuardrailOutcomes: []string{"flagged"}}, ObjectStorage: bucket()}},
		"missing store":      {{Name: "a", Match: match}},
		"missing bucket":     {{Name: "a", Match: match, ObjectStorage: &objectstore.Config{Type: objectstore.StoreTypeS3}}},
		"missing type":       {{Name: "a", Match: match, ObjectStorage: &objectstore.Config{Bucket: *schemas.NewSecretVar("b")}}},
		"unknown type":       {{Name: "a", Match: match, ObjectStorage: &objectstore.Config{Type: "ftp", Bucket: *schemas.NewSecretVar("b")}}},
		"parquet on gcs":     {{Name: "a", Match: match, ObjectStorage: &objectstore.Config{Type: objectstore.StoreTypeGCS, Bucket: *schemas.NewSecretVar("b"), Format: objectstore.FormatParquet}}},
		"azure without auth": {{Name: "a", Match: match, ObjectStorage: &objectstore.Config{Type: objectstore.StoreTypeAzure, Bucket: *schemas.NewSecretVar("b")}}},
	}
	for name, routes := range cases {
		t.Run(name, func(t *testing.T) {
			assert.Error(t, (&Config{ObjectStorageRoutes: routes}).ValidateRoutes())
		})
	}
	assert.NoError(t, (&Config{ObjectStorageRoutes: []ObjectStorageRoute{
		{Name: "a", Match: match, ObjectStorage: bucket()},
		{Name: "b-2", Match: ObjectStorageRouteMatch{StatusCodes: []int{429}}, ObjectStorage: bucket()},
		{Name: "gcs", Match: match, ObjectStorage: &objectstore.Config{Type: objectstore.StoreTypeGCS, Bucket: *schemas.NewSecretVar("b")}},
		{Name: "azure", Match: match, ObjectStorage: &objectstore.Config{Type: objectstore.StoreTypeAzure, Bucket: *schemas.NewSecretVar("b"), Endpoint: schemas.NewSecretVar("https://acct.blob.core.windows.net")}},
	}}).ValidateRoutes())
}

// TestNewLogStoreRejectsInvalidRoute checks that a bad route fails startup
// before any store is opened.
func TestNewLogStoreRejectsInvalidRoute(t *testing.T) {
	cfg := &Config{
		Enabled:             true,
		Type:                LogStoreTypeSQLite,
		Config:              &SQLiteConfig{Path: filepath.Join(t.TempDir(), "logs.db")},
		ObjectStorageRoutes: []ObjectStorageRoute{{Name: "a", Match: ObjectStorageRouteMatch{}}},
	}
	_, err := NewLogStore(context.Background(), cfg, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "object_storage_routes")
}

// TestWriterConfigWithoutQueueMaxBytesKeepsItsDefaults guards writer blocks
// that set none of the newer keys: they unmarshal, every earlier field keeps
// its default value, and a config that never set the byte limit marshals
// without it, so a stored writer block reads back unchanged.
func TestWriterConfigWithoutQueueMaxBytesKeepsItsDefaults(t *testing.T) {
	for raw, wantCapacity := range map[string]int{`{}`: 10000, `{"write_queue_capacity":2000}`: 2000} {
		var cfg WriterConfig
		require.NoError(t, json.Unmarshal([]byte(raw), &cfg))
		got := cfg.WithDefaults()
		assert.Equal(t, 1000, got.MaxBatchSize, raw)
		assert.Equal(t, "5s", got.BatchInterval, raw)
		assert.Equal(t, 300*1024*1024, got.MaxBatchBytes, raw)
		assert.Equal(t, wantCapacity, got.WriteQueueCapacity, raw)
		assert.Equal(t, 5, got.DeferredUsageConcurrency, raw)
	}
	data, err := json.Marshal(WriterConfig{MaxBatchSize: 500, WriteQueueCapacity: 2000})
	require.NoError(t, err)
	assert.JSONEq(t, `{"max_batch_size":500,"write_queue_capacity":2000}`, string(data))
}
