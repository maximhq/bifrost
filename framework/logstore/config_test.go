package logstore

import (
	"encoding/json"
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
