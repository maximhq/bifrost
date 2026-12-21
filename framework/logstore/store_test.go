package logstore

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/maximhq/bifrost/framework/objectstore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewLogStoreRejectsInvalidPeersBeforeOpening(t *testing.T) {
	path := filepath.Join(t.TempDir(), "logs.db")
	_, err := NewLogStore(context.Background(), &Config{
		Enabled: true, Type: LogStoreTypeSQLite, Config: &SQLiteConfig{Path: path},
		ObjectStorage:      &objectstore.Config{Type: objectstore.StoreTypeS3},
		ObjectStoragePeers: []*objectstore.Config{{ID: "eu", Type: objectstore.StoreTypeS3}},
	}, hybridTestLogger{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "object_storage.id is required")
	_, statErr := os.Stat(path)
	assert.True(t, os.IsNotExist(statErr), "no logs database is opened for a config that fails validation")
}

func peerConfig(t *testing.T, raw string) *objectstore.Config {
	t.Helper()
	var cfg objectstore.Config
	require.NoError(t, json.Unmarshal([]byte(raw), &cfg))
	return &cfg
}

func TestNewPeerObjectTargets(t *testing.T) {
	t.Run("an unreachable peer is kept so the node still starts", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		peers, err := newPeerObjectTargets(ctx, []*objectstore.Config{peerConfig(t, `{
			"id": "eu", "type": "s3", "bucket": "eu-bucket", "region": "eu-west-1", "prefix": "eu-logs", "format": "parquet",
			"endpoint": "http://127.0.0.1:1", "force_path_style": true, "access_key_id": "a", "secret_access_key": "b"
		}`)}, hybridTestLogger{})
		require.NoError(t, err)
		require.Contains(t, peers, "eu")
		eu := peers["eu"]
		assert.Equal(t, "eu", eu.id)
		assert.Equal(t, "eu-logs", eu.prefix, "keys are built with the peer's own prefix")
		assert.Equal(t, parquetObjectExt, eu.objectExt, "and its own format")
		assert.False(t, eu.singleFormat)
		require.NoError(t, eu.objects.Close())
	})

	t.Run("the reachability probe never writes to a peer", func(t *testing.T) {
		peer := &pingWritesObjectStore{InMemoryObjectStore: objectstore.NewInMemoryObjectStore()}
		require.NoError(t, probePeerObjectStore(context.Background(), peer, "eu-logs", time.Second))
		assert.Equal(t, 0, peer.puts, "peers are read and delete only; a probe that uploads fails credentials scoped that way")
	})

	t.Run("the probe gives up on a peer that never answers", func(t *testing.T) {
		started := time.Now()
		err := probePeerObjectStore(context.Background(), hangingObjectStore{objectstore.NewInMemoryObjectStore()}, "eu-logs", 50*time.Millisecond)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Less(t, time.Since(started), 5*time.Second, "startup waits for the probe only as long as its deadline")
	})

	t.Run("a peer with an unknown backend fails before any database is opened", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "logs.db")
		_, err := NewLogStore(context.Background(), &Config{
			Enabled: true, Type: LogStoreTypeSQLite, Config: &SQLiteConfig{Path: path},
			ObjectStorage:      &objectstore.Config{ID: "us", Type: objectstore.StoreTypeS3},
			ObjectStoragePeers: []*objectstore.Config{{ID: "eu", Type: "nope"}},
		}, hybridTestLogger{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), `unsupported type "nope"`)
		_, statErr := os.Stat(path)
		assert.True(t, os.IsNotExist(statErr), "no logs database is opened for a peer config that fails validation")
	})

	t.Run("an invalid peer config fails startup", func(t *testing.T) {
		_, err := newPeerObjectTargets(context.Background(), []*objectstore.Config{{ID: "eu", Type: "nope"}}, hybridTestLogger{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), `peer object store "eu"`)
	})

	t.Run("no peers", func(t *testing.T) {
		peers, err := newPeerObjectTargets(context.Background(), nil, hybridTestLogger{})
		require.NoError(t, err)
		assert.Nil(t, peers)
	})
}

// hangingObjectStore answers a Get only once the context is done, like a peer that accepts connections and
// never responds.
type hangingObjectStore struct {
	*objectstore.InMemoryObjectStore
}

func (hangingObjectStore) Get(ctx context.Context, _ string) ([]byte, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// pingWritesObjectStore mirrors the GCS and Azure stores, whose Ping proves write access by uploading a probe object.
type pingWritesObjectStore struct {
	*objectstore.InMemoryObjectStore
	puts int
}

func (p *pingWritesObjectStore) Put(ctx context.Context, key string, data []byte, tags map[string]string) error {
	p.puts++
	return p.InMemoryObjectStore.Put(ctx, key, data, tags)
}

func (p *pingWritesObjectStore) Ping(ctx context.Context) error {
	return p.Put(ctx, "__bifrost_ping__/probe", []byte("ping"), nil)
}
