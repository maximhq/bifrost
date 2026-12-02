package logstore

import (
	"encoding/json"
	"strings"
	"testing"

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
	cases := []struct {
		name    string
		cfg     Config
		wantErr string
	}{
		{"no peers and no id", Config{ObjectStorage: &objectstore.Config{Type: objectstore.StoreTypeS3}}, ""},
		{"no object storage at all", Config{}, ""},
		{"valid", Config{ObjectStorage: local, ObjectStoragePeers: []*objectstore.Config{{ID: "eu"}, {ID: "ap"}}}, ""},
		{"peers without local", Config{ObjectStoragePeers: []*objectstore.Config{{ID: "eu"}}}, "needs object_storage"},
		{"local without id", Config{ObjectStorage: &objectstore.Config{}, ObjectStoragePeers: []*objectstore.Config{{ID: "eu"}}}, "object_storage.id is required"},
		{"peer without id", Config{ObjectStorage: local, ObjectStoragePeers: []*objectstore.Config{{ID: "eu"}, {}}}, "object_storage_peers[1].id"},
		{"nil peer", Config{ObjectStorage: local, ObjectStoragePeers: []*objectstore.Config{nil}}, "object_storage_peers[0].id"},
		{"peer reuses local id", Config{ObjectStorage: local, ObjectStoragePeers: []*objectstore.Config{{ID: "us"}}}, `"us" is used more than once`},
		{"duplicate peers", Config{ObjectStorage: local, ObjectStoragePeers: []*objectstore.Config{{ID: "eu"}, {ID: "eu"}}}, `"eu" is used more than once`},
		{"local id too long", Config{ObjectStorage: &objectstore.Config{ID: strings.Repeat("x", 65)}}, "object_storage.id is longer than 64"},
		{"peer id too long", Config{ObjectStorage: local, ObjectStoragePeers: []*objectstore.Config{{ID: strings.Repeat("x", 65)}}}, "object_storage_peers[0].id is longer than 64"},
		{"id at the limit", Config{ObjectStorage: &objectstore.Config{ID: strings.Repeat("x", 64)}}, ""},
		{"multibyte local id at the limit", Config{ObjectStorage: &objectstore.Config{ID: strings.Repeat("é", 64)}}, ""},
		{"multibyte peer id at the limit", Config{ObjectStorage: local, ObjectStoragePeers: []*objectstore.Config{{ID: strings.Repeat("é", 64)}}}, ""},
		{"multibyte local id over the limit", Config{ObjectStorage: &objectstore.Config{ID: strings.Repeat("é", 65)}}, "object_storage.id is longer than 64"},
		{"multibyte peer id over the limit", Config{ObjectStorage: local, ObjectStoragePeers: []*objectstore.Config{{ID: strings.Repeat("é", 65)}}}, "object_storage_peers[0].id is longer than 64"},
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
