package vectorstore

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/redis/go-redis/v9"
)

const (
	// BatchLimit is the default limit used for pagination and batch operations
	BatchLimit = 100
	// RedisMaxSearchResults is the maximum number of results Redis Search returns in a single query.
	// This is the default MAXSEARCHRESULTS configuration in Redis Search.
	RedisMaxSearchResults = 10000
	// redisCleanupTimeout bounds waiting for a connection for the DEL that
	// removes an entry written outside a transaction, independently of the
	// caller's context. Its socket I/O is bounded by the client's read and
	// write timeouts, like every other command.
	redisCleanupTimeout = 5 * time.Second
)

type RedisConfig struct {
	// Connection settings
	Addr     *schemas.SecretVar `json:"addr"`               // Redis server address (host:port) - REQUIRED
	Username *schemas.SecretVar `json:"username,omitempty"` // Username for Redis AUTH (optional)
	Password *schemas.SecretVar `json:"password,omitempty"` // Password for Redis AUTH (optional)
	DB       *schemas.SecretVar `json:"db,omitempty"`       // Redis database number (default: 0)

	// TLS settings
	UseTLS             *schemas.SecretVar `json:"use_tls,omitempty"`              // Enable TLS for connection (default: false)
	InsecureSkipVerify *schemas.SecretVar `json:"insecure_skip_verify,omitempty"` // Skip TLS cert verification (default: false)
	CACertPEM          *schemas.SecretVar `json:"ca_cert_pem,omitempty"`          // PEM-encoded CA certificate to trust for Redis/Valkey TLS

	// Cluster mode
	ClusterMode *schemas.SecretVar `json:"cluster_mode,omitempty"` // Use Redis Cluster client (default: false)

	// Connection pool and timeout settings (passed directly to Redis client).
	// All duration fields accept either a Go duration string (e.g. "5s", "500ms",
	// "1m30s") or a plain integer nanosecond value for backward compatibility.
	PoolSize        int              `json:"pool_size,omitempty"`          // Maximum number of socket connections (optional)
	MaxActiveConns  int              `json:"max_active_conns,omitempty"`   // Maximum number of active connections (optional)
	MinIdleConns    int              `json:"min_idle_conns,omitempty"`     // Minimum number of idle connections (optional)
	MaxIdleConns    int              `json:"max_idle_conns,omitempty"`     // Maximum number of idle connections (optional)
	ConnMaxLifetime schemas.Duration `json:"conn_max_lifetime,omitempty"`  // Connection maximum lifetime (optional)
	ConnMaxIdleTime schemas.Duration `json:"conn_max_idle_time,omitempty"` // Connection maximum idle time (optional)
	DialTimeout     schemas.Duration `json:"dial_timeout,omitempty"`       // Timeout for socket connection (optional)
	ReadTimeout     schemas.Duration `json:"read_timeout,omitempty"`       // Timeout for socket reads (optional)
	WriteTimeout    schemas.Duration `json:"write_timeout,omitempty"`      // Timeout for socket writes (optional)
	ContextTimeout  schemas.Duration `json:"context_timeout,omitempty"`    // Timeout for Redis operations (optional)
}

// RedisStore represents the Redis vector store.
type RedisStore struct {
	client redis.UniversalClient
	config RedisConfig
	logger schemas.Logger

	namespaceSchemasMu sync.RWMutex
	namespaceSchemas   map[string]redisNamespaceSchema

	recreateIndexMu sync.Mutex // serializes index recreation against itself and DeleteNamespace
}

// redisNamespaceSchema is what CreateNamespace recorded for a namespace: the
// field types encode and decode TAG values, and with the dimension they let a
// search recreate a lost index.
type redisNamespaceSchema struct {
	dimension  int
	properties map[string]VectorStoreProperties
	retryAfter time.Time // set when recreating the lost index failed
}

// recreateIndexBackoff is how long searches stop trying to recreate an index
// after a recreation failed.
const recreateIndexBackoff = 10 * time.Second

// Ping checks if the Redis server is reachable.
func (s *RedisStore) Ping(ctx context.Context) error {
	return s.client.Ping(ctx).Err()
}

// CreateNamespace creates a search index. Annotated schemas index only
// Filterable metadata; unannotated schemas retain legacy index-all behavior.
// Existing indexes and the hash payloads themselves are left unchanged: an
// existing index missing a field this schema filters on is logged, not rebuilt.
// The schema is recorded so searches can recreate the index if it is lost.
func (s *RedisStore) CreateNamespace(ctx context.Context, namespace string, dimension int, properties map[string]VectorStoreProperties) error {
	ctx, cancel := withTimeout(ctx, time.Duration(s.config.ContextTimeout))
	defer cancel()

	// Check if index already exists
	infoResult := s.client.Do(ctx, "FT.INFO", namespace)
	if infoResult.Err() == nil {
		return s.useExistingIndex(namespace, dimension, properties, infoResult.Val())
	}
	if err := infoResult.Err(); strings.Contains(strings.ToLower(err.Error()), "unknown command") {
		return fmt.Errorf("search module not available: please use Redis Stack or a Valkey bundle with search support (FT.* commands required). original error: %w", err)
	}

	// Payload-only fields are left out of the schema rather than declared
	// NOINDEX, which not every Valkey search module supports; searches read
	// them from the hash (see splitSelectFields).
	selectiveIndexing := hasFilterableProperties(properties)

	// Create index with VECTOR field + metadata fields
	keyPrefix := fmt.Sprintf("%s:", namespace)

	if dimension <= 0 {
		return fmt.Errorf("redis vector index %q: dimension must be > 0 (got %d)", namespace, dimension)
	}

	args := []interface{}{
		"FT.CREATE", namespace,
		"ON", "HASH",
		"PREFIX", "1", keyPrefix,
		"SCHEMA",
		// Native vector field with HNSW algorithm
		"embedding", "VECTOR", "HNSW", "6",
		"TYPE", "FLOAT32",
		"DIM", dimension,
		"DISTANCE_METRIC", "COSINE",
	}

	// Keep native NUMERIC range filters and exact-match TAG filters.
	for field, prop := range properties {
		if !isIndexedField(prop, selectiveIndexing) {
			continue
		}
		switch prop.DataType {
		case VectorStorePropertyTypeInteger:
			args = append(args, field, "NUMERIC")
		default:
			args = append(args, field, "TAG")
		}
	}

	if err := s.client.Do(ctx, args...).Err(); err != nil {
		if !isIndexExistsError(err) {
			return fmt.Errorf("failed to create semantic vector index %s: %w", namespace, err)
		}
		// Another process (a second Bifrost replica starting at the same time)
		// created the index after FT.INFO; check it like any existing index.
		reply, err := s.client.Do(ctx, "FT.INFO", namespace).Result()
		if err != nil {
			return fmt.Errorf("failed to inspect semantic vector index %s: %w", namespace, err)
		}
		return s.useExistingIndex(namespace, dimension, properties, reply)
	}

	s.recordNamespaceSchema(namespace, dimension, properties)
	return nil
}

// useExistingIndex checks an existing index against the requested dimension,
// logs filter fields it does not index, and records the schema.
func (s *RedisStore) useExistingIndex(namespace string, dimension int, properties map[string]VectorStoreProperties, info interface{}) error {
	// Read the dimension out of the raw reply rather than the typed FTInfo
	// helper. That helper refuses to decode while the client speaks RESP3
	// without UnstableResp3 — which is exactly how this store configures it
	// — so it always failed and the check below silently never ran.
	if existing, ok := vectorDimensionFromFTInfo(info); ok && existing != dimension {
		return dimensionMismatchError(namespace, existing, dimension, "index")
	}
	if missing := missingIndexedFields(info, properties); len(missing) > 0 {
		s.logger.Warn(fmt.Sprintf("redis index %s does not index %s; filters on these fields match nothing until the index is recreated (FT.DROPINDEX %s, without DD, then restart)", namespace, strings.Join(missing, ", "), namespace))
	}
	s.recordNamespaceSchema(namespace, dimension, properties)
	return nil
}

// search runs an FT.SEARCH. If the index is missing (a restart without
// persistence, FLUSHALL, FT.DROPINDEX) it is recreated from the recorded
// schema and the search retried once; the new index backfills from the hashes
// still under the namespace prefix. Only annotated schemas (the semantic
// cache) recover this way: other callers delete namespaces from other replicas
// on purpose, and a recreated index would outlive that delete. While one search
// recreates the index, and for recreateIndexBackoff after a failed attempt,
// other searches return the missing-index error instead of waiting.
func (s *RedisStore) search(ctx context.Context, namespace string, args ...interface{}) *redis.Cmd {
	result := s.client.Do(ctx, args...)
	if !isUnknownIndexError(result.Err()) || !s.recreateIndex(ctx, namespace) {
		return result
	}
	return s.client.Do(ctx, args...)
}

// recreateIndex recreates a namespace's missing index and reports whether it
// did; see search.
func (s *RedisStore) recreateIndex(ctx context.Context, namespace string) bool {
	if !s.recreateIndexMu.TryLock() {
		return false
	}
	defer s.recreateIndexMu.Unlock()
	// Read under the lock, so a namespace DeleteNamespace just forgot is not
	// brought back.
	schema, ok := s.namespaceSchema(namespace)
	if !ok || !hasFilterableProperties(schema.properties) || time.Now().Before(schema.retryAfter) {
		return false
	}
	if err := s.CreateNamespace(ctx, namespace, schema.dimension, schema.properties); err != nil {
		// A cancelled request says nothing about Redis, so the next search may
		// try again. A deadline still backs off: callers put ContextTimeout on
		// ctx, so an unresponsive Redis ends it too.
		if errors.Is(ctx.Err(), context.Canceled) {
			return false
		}
		s.namespaceSchemasMu.Lock()
		if current, ok := s.namespaceSchemas[namespace]; ok {
			current.retryAfter = time.Now().Add(recreateIndexBackoff)
			s.namespaceSchemas[namespace] = current
		}
		s.namespaceSchemasMu.Unlock()
		s.logger.Warn(fmt.Sprintf("redis index %s is missing and could not be recreated: %v", namespace, err))
		return false
	}
	s.logger.Warn(fmt.Sprintf("redis index %s was missing and has been recreated; entries reappear as it backfills", namespace))
	return true
}

// splitSelectFields splits a projection into indexed fields, projected with
// RETURN, and payload-only fields, read with HMGET because some engines
// (Amazon MemoryDB) RETURN only indexed fields. Without an annotated schema
// every field is indexed.
func (s *RedisStore) splitSelectFields(namespace string, selectFields []string) (indexed []string, payload []string) {
	fieldProps := s.getNamespaceFieldTypes(namespace)
	if !hasFilterableProperties(fieldProps) {
		return selectFields, nil
	}
	for _, field := range selectFields {
		if fieldProps[field].Filterable {
			indexed = append(indexed, field)
		} else {
			payload = append(payload, field)
		}
	}
	return indexed, payload
}

// loadPayloadFields reads payload-only fields of search results from their
// hashes in one pipeline, adding each field the hash holds.
func (s *RedisStore) loadPayloadFields(ctx context.Context, namespace string, results []SearchResult, fields []string) error {
	if len(results) == 0 || len(fields) == 0 {
		return nil
	}
	pipe := s.client.Pipeline()
	cmds := make([]*redis.SliceCmd, len(results))
	for i, result := range results {
		cmds[i] = pipe.HMGet(ctx, buildKey(namespace, result.ID), fields...)
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("failed to read payload fields: %w", err)
	}
	for i, cmd := range cmds {
		for j, value := range cmd.Val() {
			if value == nil {
				continue
			}
			if results[i].Properties == nil {
				results[i].Properties = make(map[string]interface{}, len(fields))
			}
			results[i].Properties[fields[j]] = value
		}
	}
	return nil
}

// isUnknownIndexError reports whether a search command failed because the
// index does not exist. Engines word it differently: RediSearch 2.6/2.8
// "<name>: no such index" and "Unknown Index name", RediSearch 2.10 and Redis 8
// "No such index <name>", valkey-search "Index with name '<name>' not found".
func isUnknownIndexError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "no such index") ||
		strings.Contains(msg, "unknown index name") ||
		(strings.Contains(msg, "index with name") && strings.Contains(msg, "not found"))
}

// isIndexExistsError reports whether FT.CREATE failed because the index
// exists: "Index already exists" (RediSearch, Redis 8), "Index <name> already
// exists." or "Index <name> in database 0 already exists." (valkey-search).
func isIndexExistsError(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "already exists")
}

// GetChunk retrieves a chunk from the Redis vector store.
func (s *RedisStore) GetChunk(ctx context.Context, namespace string, id string) (SearchResult, error) {
	ctx, cancel := withTimeout(ctx, time.Duration(s.config.ContextTimeout))
	defer cancel()

	if strings.TrimSpace(id) == "" {
		return SearchResult{}, fmt.Errorf("id is required")
	}

	// Create key with namespace
	key := buildKey(namespace, id)

	// Get all fields from the hash
	result := s.client.HGetAll(ctx, key)
	if result.Err() != nil {
		return SearchResult{}, fmt.Errorf("failed to get chunk: %w", result.Err())
	}

	fields := result.Val()
	if len(fields) == 0 {
		return SearchResult{}, fmt.Errorf("chunk not found: %s", id)
	}

	// Build SearchResult
	searchResult := SearchResult{
		ID:         id,
		Properties: make(map[string]interface{}),
	}

	// Parse fields
	for k, v := range fields {
		searchResult.Properties[k] = v
	}
	s.decodeFilterableProperties(namespace, []SearchResult{searchResult})

	return searchResult, nil
}

// GetChunks retrieves multiple chunks from the Redis vector store.
func (s *RedisStore) GetChunks(ctx context.Context, namespace string, ids []string) ([]SearchResult, error) {
	ctx, cancel := withTimeout(ctx, time.Duration(s.config.ContextTimeout))
	defer cancel()

	if len(ids) == 0 {
		return []SearchResult{}, nil
	}

	// Create keys with namespace
	keys := make([]string, len(ids))
	for i, id := range ids {
		if strings.TrimSpace(id) == "" {
			return nil, fmt.Errorf("id cannot be empty at index %d", i)
		}
		keys[i] = buildKey(namespace, id)
	}

	// Use pipeline for efficient batch retrieval
	pipe := s.client.Pipeline()
	cmds := make([]*redis.MapStringStringCmd, len(keys))

	for i, key := range keys {
		cmds[i] = pipe.HGetAll(ctx, key)
	}

	// Execute pipeline
	_, err := pipe.Exec(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to execute pipeline: %w", err)
	}

	// Process results
	var results []SearchResult
	for i, cmd := range cmds {
		if cmd.Err() != nil {
			// Log error but continue with other results
			s.logger.Debug(fmt.Sprintf("failed to get chunk %s: %v", ids[i], cmd.Err()))
			continue
		}

		fields := cmd.Val()
		if len(fields) == 0 {
			// Chunk not found, skip
			continue
		}

		// Build SearchResult
		searchResult := SearchResult{
			ID:         ids[i],
			Properties: make(map[string]interface{}),
		}

		// Parse fields
		for k, v := range fields {
			searchResult.Properties[k] = v
		}
		results = append(results, searchResult)
	}
	s.decodeFilterableProperties(namespace, results)

	return results, nil
}

// redisEmbeddingField is the hash field an entry's vector is stored in.
const redisEmbeddingField = "embedding"

// GetAll retrieves all chunks from the Redis vector store.
//
// A caller that asked for vectors gets each entry's stored one. The vector is
// a field of the entry's hash like any other, so it is read by asking for
// that field too and lifting it out of the properties afterwards.
//
// Unfiltered, that caller is reading the namespace out, so it is served by
// walking the keys rather than by search: a search stops at MAXSEARCHRESULTS,
// 10,000 by default, and answers a read past it with nothing - which looks
// exactly like the end of the namespace. Filtered, it is taking a slice, and
// search is what can find one without visiting every key; the slice has to
// fit under that ceiling, which is the caller's to arrange.
func (s *RedisStore) GetAll(ctx context.Context, namespace string, queries []Query, selectFields []string, cursor *string, limit int64) ([]SearchResult, *string, error) {
	if !IncludeVectorsRequested(ctx) {
		return s.getAll(ctx, namespace, queries, selectFields, cursor, limit)
	}
	fields := selectFields
	if len(fields) > 0 && !containsField(fields, redisEmbeddingField) {
		fields = append(append(make([]string, 0, len(fields)+1), fields...), redisEmbeddingField)
	}
	read := s.getAllByKeyWalk
	if len(queries) > 0 && (cursor == nil || !strings.HasPrefix(*cursor, redisWalkCursorPrefix)) {
		read = s.getAll
	}
	results, next, err := read(ctx, namespace, queries, fields, cursor, limit)
	if err != nil {
		return nil, nil, err
	}
	for index := range results {
		raw, present := results[index].Properties[redisEmbeddingField]
		if !present {
			continue
		}
		results[index].Vector = bytesToFloat32Slice(raw)
		if !containsField(selectFields, redisEmbeddingField) {
			delete(results[index].Properties, redisEmbeddingField)
		}
	}
	return results, next, nil
}

// FiltersVectorReadsOnServer reports that a filtered read is served by the
// search index.
func (s *RedisStore) FiltersVectorReadsOnServer() bool { return true }

// redisWalkCursorPrefix marks a cursor handed out by getAllByKeyWalk, so it
// is never mistaken for the offset a search cursor carries.
const redisWalkCursorPrefix = "walk:"

// getAllByKeyWalk pages a namespace by walking its keys with SCAN.
//
// The cursor is "walk:<node>:<scan cursor>": which node is being walked, in
// address order, and where SCAN has got to on it. A single server is node 0.
// SCAN returns about as many keys as it is asked for, sometimes none and, while
// the keyspace is being written to, occasionally the same key twice - so a
// page may be short or overfull, and a caller that cannot take a repeat has to
// look for one. Filters are applied here, since a walk has no query.
func (s *RedisStore) getAllByKeyWalk(ctx context.Context, namespace string, queries []Query, selectFields []string, cursor *string, limit int64) ([]SearchResult, *string, error) {
	ctx, cancel := withTimeout(ctx, time.Duration(s.config.ContextTimeout))
	defer cancel()

	node, scanCursor := 0, uint64(0)
	if cursor != nil && *cursor != "" {
		if _, err := fmt.Sscanf(*cursor, redisWalkCursorPrefix+"%d:%d", &node, &scanCursor); err != nil || node < 0 {
			return nil, nil, fmt.Errorf("%w: invalid cursor %q", ErrQuerySyntax, *cursor)
		}
	}
	nodes, err := s.walkNodes(ctx)
	if err != nil {
		return nil, nil, err
	}
	wanted := int(boundedPageLimit(limit, BatchLimit))
	pattern := buildKey(escapeSearchValue(namespace), "*") // escaped, so "a[1]" matches only "a[1]:" keys, not "a1:"
	results := make([]SearchResult, 0, wanted)
	for node < len(nodes) {
		keys, next, err := nodes[node].Scan(ctx, scanCursor, pattern, int64(wanted-len(results))).Result()
		if err != nil {
			return nil, nil, fmt.Errorf("failed to scan keys: %w", err)
		}
		matches, err := s.fetchMatchingSearchResults(ctx, nodes[node], namespace, keys, queries, selectFields)
		if err != nil {
			return nil, nil, err
		}
		results = append(results, matches...)
		scanCursor = next
		if scanCursor == 0 {
			node++
		}
		if len(results) >= wanted {
			break
		}
	}
	if node >= len(nodes) {
		return results, nil, nil
	}
	resume := fmt.Sprintf("%s%d:%d", redisWalkCursorPrefix, node, scanCursor)
	return results, &resume, nil
}

// walkNodes is the servers a key walk visits: the one server, or a cluster's
// masters in address order, which is what lets a cursor name one by position.
func (s *RedisStore) walkNodes(ctx context.Context) ([]redis.Cmdable, error) {
	cluster, ok := s.client.(*redis.ClusterClient)
	if !ok {
		return []redis.Cmdable{s.client}, nil
	}
	var mu sync.Mutex
	masters := map[string]*redis.Client{}
	if err := cluster.ForEachMaster(ctx, func(_ context.Context, client *redis.Client) error {
		mu.Lock()
		defer mu.Unlock()
		masters[client.Options().Addr] = client
		return nil
	}); err != nil {
		return nil, fmt.Errorf("failed to list cluster nodes: %w", err)
	}
	addrs := make([]string, 0, len(masters))
	for addr := range masters {
		addrs = append(addrs, addr)
	}
	sort.Strings(addrs)
	nodes := make([]redis.Cmdable, 0, len(addrs))
	for _, addr := range addrs {
		nodes = append(nodes, masters[addr])
	}
	return nodes, nil
}

func (s *RedisStore) getAll(ctx context.Context, namespace string, queries []Query, selectFields []string, cursor *string, limit int64) ([]SearchResult, *string, error) {
	ctx, cancel := withTimeout(ctx, time.Duration(s.config.ContextTimeout))
	defer cancel()

	// Set default limit if not provided
	if limit < 0 {
		limit = BatchLimit
	}

	// Build Redis query from the provided queries
	redisQuery := buildRedisQuery(queries, s.getNamespaceFieldTypes(namespace))

	// When limit=0 (get all), use internal pagination to avoid exceeding Redis MAXSEARCHRESULTS
	if limit == 0 {
		return s.getAllWithPagination(ctx, namespace, redisQuery, queries, selectFields)
	}

	// For explicit limit, cap to Redis maximum and use single query with cursor support
	searchLimit := limit
	if searchLimit > RedisMaxSearchResults {
		searchLimit = RedisMaxSearchResults
	}

	// Add OFFSET for pagination if cursor is provided
	offset, err := parseOffsetCursor(cursor)
	if err != nil {
		return nil, nil, err
	}

	results, err := s.executeSearch(ctx, namespace, redisQuery, queries, selectFields, offset, int(searchLimit))
	if err != nil {
		return nil, nil, err
	}

	// Implement cursor-based pagination using OFFSET
	var nextCursor *string = nil
	if cursor != nil && *cursor != "" {
		if len(results) == int(limit) && limit > 0 {
			offset, err := strconv.ParseInt(*cursor, 10, 64)
			if err == nil {
				nextOffset := offset + limit
				nextCursorStr := strconv.FormatInt(nextOffset, 10)
				nextCursor = &nextCursorStr
			}
		}
	} else if len(results) == int(limit) && limit > 0 {
		nextCursorStr := strconv.FormatInt(limit, 10)
		nextCursor = &nextCursorStr
	}

	return results, nextCursor, nil
}

// getAllWithPagination fetches all matching results using internal pagination to avoid
// exceeding Redis Search's MAXSEARCHRESULTS limit (default 10,000).
func (s *RedisStore) getAllWithPagination(ctx context.Context, namespace string, redisQuery string, queries []Query, selectFields []string) ([]SearchResult, *string, error) {
	var allResults []SearchResult
	offset := 0

	for {
		pageResults, err := s.executeSearch(ctx, namespace, redisQuery, queries, selectFields, offset, RedisMaxSearchResults)
		if err != nil {
			return nil, nil, err
		}

		if len(pageResults) == 0 {
			break
		}

		allResults = append(allResults, pageResults...)

		if len(pageResults) < RedisMaxSearchResults {
			break
		}
		offset += len(pageResults)
	}

	return allResults, nil, nil
}

// executeSearch performs a single FT.SEARCH query with the given offset and limit.
func (s *RedisStore) executeSearch(ctx context.Context, namespace string, redisQuery string, queries []Query, selectFields []string, offset int, searchLimit int) ([]SearchResult, error) {
	args := []interface{}{
		"FT.SEARCH", namespace,
		redisQuery,
	}

	returnFields, payloadFields := s.splitSelectFields(namespace, selectFields)
	// RETURN 0 would drop every attribute, so a projection of payload fields
	// only leaves RETURN out and filters while parsing.
	if len(returnFields) > 0 {
		args = append(args, "RETURN", len(returnFields))
		for _, field := range returnFields {
			args = append(args, field)
		}
	}

	args = append(args, "LIMIT", offset, searchLimit, "DIALECT", "2")

	result := s.search(ctx, namespace, args...)
	if result.Err() != nil {
		errMsg := strings.ToLower(result.Err().Error())
		if isQuerySyntaxError(errMsg) {
			s.logger.Debug(fmt.Sprintf("FT.SEARCH DIALECT fallback triggered for namespace %s: %s", namespace, result.Err()))
			compatArgs := make([]interface{}, 0, len(args)-2)
			for i := 0; i < len(args); i++ {
				if i+1 < len(args) && args[i] == "DIALECT" {
					i++
					continue
				}
				compatArgs = append(compatArgs, args[i])
			}
			result = s.search(ctx, namespace, compatArgs...)
		}
		if result.Err() != nil {
			errMsg = strings.ToLower(result.Err().Error())
			if isQuerySyntaxError(errMsg) {
				if IsScanFallbackDisabled(ctx) {
					return nil, fmt.Errorf("%w: %w", ErrQuerySyntax, result.Err())
				}
				s.logger.Debug(fmt.Sprintf("FT.SEARCH scan fallback triggered for namespace %s: %s", namespace, result.Err()))
				scanResults, _, scanErr := s.getAllByScan(ctx, namespace, queries, selectFields, nil, int64(searchLimit))
				if scanErr != nil {
					return nil, scanErr
				}
				return scanResults, nil
			}
			return nil, fmt.Errorf("failed to search: %w", result.Err())
		}
	}

	results, err := s.parseSearchResults(result.Val(), namespace, selectFields)
	if err != nil {
		return nil, fmt.Errorf("failed to parse search results: %w", err)
	}
	if err := s.loadPayloadFields(ctx, namespace, results, payloadFields); err != nil {
		return nil, err
	}
	s.decodeFilterableProperties(namespace, results)

	return results, nil
}

func (s *RedisStore) getAllByScan(ctx context.Context, namespace string, queries []Query, selectFields []string, cursor *string, limit int64) ([]SearchResult, *string, error) {
	// Parse offset for deterministic in-memory pagination after full scan.
	offset, err := parseOffsetCursor(cursor)
	if err != nil {
		return nil, nil, err
	}

	all, err := s.scanAllMatchingResults(ctx, namespace, queries, selectFields)
	if err != nil {
		return nil, nil, err
	}

	// Ensure stable pagination boundaries for offset cursors across calls.
	sort.Slice(all, func(i, j int) bool {
		return all[i].ID < all[j].ID
	})

	if offset > len(all) {
		offset = len(all)
	}

	if limit == 0 {
		return all[offset:], nil, nil
	}
	if limit < 0 {
		limit = BatchLimit
	}

	end := offset + int(limit)
	if end > len(all) {
		end = len(all)
	}

	results := all[offset:end]
	var next *string
	if end < len(all) {
		nextCursorStr := strconv.Itoa(end)
		next = &nextCursorStr
	}

	return results, next, nil
}

func (s *RedisStore) scanAllMatchingResults(ctx context.Context, namespace string, queries []Query, selectFields []string) ([]SearchResult, error) {
	if clusterClient, ok := s.client.(*redis.ClusterClient); ok {
		return s.scanAllMatchingResultsCluster(ctx, clusterClient, namespace, queries, selectFields)
	}
	return s.scanAllMatchingResultsSingle(ctx, s.client, namespace, queries, selectFields)
}

func (s *RedisStore) scanAllMatchingResultsSingle(ctx context.Context, client redis.Cmdable, namespace string, queries []Query, selectFields []string) ([]SearchResult, error) {
	pattern := buildKey(escapeSearchValue(namespace), "*") // escaped, so "a[1]" matches only "a[1]:" keys, not "a1:"
	var (
		scanCursor uint64
		all        []SearchResult
	)

	for {
		keys, nextCursor, err := client.Scan(ctx, scanCursor, pattern, BatchLimit).Result()
		if err != nil {
			return nil, fmt.Errorf("failed to scan keys: %w", err)
		}

		matches, err := s.fetchMatchingSearchResults(ctx, client, namespace, keys, queries, selectFields)
		if err != nil {
			return nil, err
		}
		all = append(all, matches...)

		scanCursor = nextCursor
		if scanCursor == 0 {
			break
		}
	}

	return all, nil
}

func (s *RedisStore) scanAllMatchingResultsCluster(ctx context.Context, client *redis.ClusterClient, namespace string, queries []Query, selectFields []string) ([]SearchResult, error) {
	var (
		all       []SearchResult
		allMu     sync.Mutex
		seenIDs   = make(map[string]struct{})
		seenIDsMu sync.Mutex
	)

	err := client.ForEachMaster(ctx, func(ctx context.Context, nodeClient *redis.Client) error {
		matches, err := s.scanAllMatchingResultsSingle(ctx, nodeClient, namespace, queries, selectFields)
		if err != nil {
			return err
		}

		unique := make([]SearchResult, 0, len(matches))
		seenIDsMu.Lock()
		for _, match := range matches {
			if _, ok := seenIDs[match.ID]; ok {
				continue
			}
			seenIDs[match.ID] = struct{}{}
			unique = append(unique, match)
		}
		seenIDsMu.Unlock()

		if len(unique) == 0 {
			return nil
		}

		allMu.Lock()
		all = append(all, unique...)
		allMu.Unlock()
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("failed to scan cluster nodes: %w", err)
	}

	return all, nil
}

func (s *RedisStore) fetchMatchingSearchResults(ctx context.Context, client redis.Cmdable, namespace string, keys []string, queries []Query, selectFields []string) ([]SearchResult, error) {
	if len(keys) == 0 {
		return nil, nil
	}

	pipe := client.Pipeline()
	cmds := make([]*redis.MapStringStringCmd, len(keys))
	for i, key := range keys {
		cmds[i] = pipe.HGetAll(ctx, key)
	}

	if _, err := pipe.Exec(ctx); err != nil {
		return nil, fmt.Errorf("failed to fetch scanned keys: %w", err)
	}

	results := make([]SearchResult, 0, len(keys))
	for i, cmd := range cmds {
		if cmd.Err() != nil {
			continue
		}
		fields := cmd.Val()
		if len(fields) == 0 {
			continue
		}

		key := keys[i]
		id := strings.TrimPrefix(key, namespace+":")
		if id == key {
			continue
		}

		properties := make(map[string]interface{}, len(fields))
		for k, v := range fields {
			properties[k] = v
		}
		// Filters hold the caller's values, so TAG values are decoded before
		// matching; scan results are returned decoded, like search results.
		s.decodeFilterableProperties(namespace, []SearchResult{{Properties: properties}})

		if !matchesQueriesForScan(properties, queries) {
			continue
		}

		searchResult := SearchResult{
			ID:         id,
			Properties: make(map[string]interface{}),
		}

		if len(selectFields) == 0 {
			searchResult.Properties = properties
		} else {
			for _, field := range selectFields {
				if val, ok := properties[field]; ok {
					searchResult.Properties[field] = val
				}
			}
		}

		results = append(results, searchResult)
	}

	return results, nil
}

func matchesQueriesForScan(properties map[string]interface{}, queries []Query) bool {
	for _, q := range queries {
		raw, exists := properties[q.Field]

		// NOTE: missing fields are treated as non-matching for most operators
		// (Equal, Like, GreaterThan, etc.) but pass NotEqual — i.e. a document
		// without the field is considered "not equal" to any value. This differs
		// from SQL NULL semantics where NULL != value evaluates to NULL/unknown.
		// Change this if scan results need to match FT.SEARCH behavior exactly.

		rawStr := fmt.Sprintf("%v", raw)
		queryStr := fmt.Sprintf("%v", q.Value)

		switch q.Operator {
		case QueryOperatorEqual:
			if !exists || rawStr != queryStr {
				return false
			}
		case QueryOperatorNotEqual:
			if exists && rawStr == queryStr {
				return false
			}
		case QueryOperatorIsNull:
			if exists {
				return false
			}
		case QueryOperatorIsNotNull:
			if !exists {
				return false
			}
		case QueryOperatorLike:
			if !exists || !strings.Contains(strings.ToLower(rawStr), strings.ToLower(queryStr)) {
				return false
			}
		case QueryOperatorGreaterThan:
			if !exists {
				return false
			}
			rawF, errR := strconv.ParseFloat(rawStr, 64)
			queryF, errQ := strconv.ParseFloat(queryStr, 64)
			if errR != nil || errQ != nil || rawF <= queryF {
				return false
			}
		case QueryOperatorGreaterThanOrEqual:
			if !exists {
				return false
			}
			rawF, errR := strconv.ParseFloat(rawStr, 64)
			queryF, errQ := strconv.ParseFloat(queryStr, 64)
			if errR != nil || errQ != nil || rawF < queryF {
				return false
			}
		case QueryOperatorLessThan:
			if !exists {
				return false
			}
			rawF, errR := strconv.ParseFloat(rawStr, 64)
			queryF, errQ := strconv.ParseFloat(queryStr, 64)
			if errR != nil || errQ != nil || rawF >= queryF {
				return false
			}
		case QueryOperatorLessThanOrEqual:
			if !exists {
				return false
			}
			rawF, errR := strconv.ParseFloat(rawStr, 64)
			queryF, errQ := strconv.ParseFloat(queryStr, 64)
			if errR != nil || errQ != nil || rawF > queryF {
				return false
			}
		case QueryOperatorContainsAny:
			if !exists {
				return false
			}
			propertyValues, ok := parseStringValuesForContains(raw)
			if !ok {
				return false
			}
			queryValues, ok := parseQueryContainsValues(q.Value)
			if !ok {
				return false
			}
			if !containsAnyString(propertyValues, queryValues) {
				return false
			}
		case QueryOperatorContainsAll:
			if !exists {
				return false
			}
			propertyValues, ok := parseStringValuesForContains(raw)
			if !ok {
				return false
			}
			queryValues, ok := parseQueryContainsValues(q.Value)
			if !ok {
				return false
			}
			if !containsAllStrings(propertyValues, queryValues) {
				return false
			}
		default:
			// Conservative fallback: require exact match semantics for unsupported operators.
			if !exists || rawStr != queryStr {
				return false
			}
		}
	}
	return true
}

// parseSearchResults parses FT.SEARCH results into SearchResult slice.
func (s *RedisStore) parseSearchResults(result interface{}, namespace string, selectFields []string) ([]SearchResult, error) {
	results := []SearchResult{}

	// RESP3 style in Redis/Valkey:
	// map{ "results": [ { "id": "...", "extra_attributes": {...} } ] }
	switch typed := result.(type) {
	case map[interface{}]interface{}:
		rawResults, ok := typed["results"]
		if !ok {
			return results, nil
		}
		resultItems, ok := rawResults.([]interface{})
		if !ok {
			return results, nil
		}
		for _, item := range resultItems {
			if parsed, ok := parseSearchResultDocument(item, namespace, selectFields); ok {
				results = append(results, parsed)
			}
		}
		return results, nil
	case map[string]interface{}:
		rawResults, ok := typed["results"]
		if !ok {
			return results, nil
		}
		resultItems, ok := rawResults.([]interface{})
		if !ok {
			return results, nil
		}
		for _, item := range resultItems {
			if parsed, ok := parseSearchResultDocument(item, namespace, selectFields); ok {
				results = append(results, parsed)
			}
		}
		return results, nil
	case []interface{}:
		// RESP2 style in Redis/Valkey:
		// [total, "namespace:id", ["field", "value", ...], ...]
		if len(typed) < 3 {
			return results, nil
		}
		for i := 1; i+1 < len(typed); i += 2 {
			idValue := typed[i]
			attrsValue := typed[i+1]
			doc := map[string]interface{}{
				"id":               idValue,
				"extra_attributes": attrsValue,
			}
			if parsed, ok := parseSearchResultDocument(doc, namespace, selectFields); ok {
				results = append(results, parsed)
			}
		}
		return results, nil
	default:
		return results, nil
	}
}

func parseSearchResultIDs(result interface{}, namespace string) []string {
	ids := make([]string, 0)
	appendID := func(value interface{}) {
		id, ok := toString(value)
		if !ok {
			return
		}
		id = strings.TrimSpace(id)
		if id == "" {
			return
		}
		if namespace != "" {
			prefix := namespace + ":"
			if strings.HasPrefix(id, prefix) {
				id = strings.TrimPrefix(id, prefix)
			}
		}
		if id == "" {
			return
		}
		ids = append(ids, id)
	}

	extractRESP3IDs := func(rawResults interface{}) {
		resultItems, ok := rawResults.([]interface{})
		if !ok {
			return
		}
		for _, item := range resultItems {
			switch doc := item.(type) {
			case map[string]interface{}:
				appendID(doc["id"])
			case map[interface{}]interface{}:
				appendID(doc["id"])
			default:
				appendID(item)
			}
		}
	}

	switch typed := result.(type) {
	case map[interface{}]interface{}:
		extractRESP3IDs(typed["results"])
	case map[string]interface{}:
		extractRESP3IDs(typed["results"])
	case []interface{}:
		if len(typed) < 2 {
			return ids
		}
		for i := 1; i < len(typed); i++ {
			appendID(typed[i])

			// RESP2 payloads can be [total, id, attrs, id, attrs, ...].
			if i+1 < len(typed) {
				switch typed[i+1].(type) {
				case []interface{}, map[string]interface{}, map[interface{}]interface{}:
					i++
				}
			}
		}
	}

	return ids
}

func parseSearchResultDocument(resultItem interface{}, namespace string, selectFields []string) (SearchResult, bool) {
	var docMap map[string]interface{}

	switch item := resultItem.(type) {
	case map[string]interface{}:
		docMap = item
	case map[interface{}]interface{}:
		docMap = make(map[string]interface{}, len(item))
		for k, v := range item {
			docMap[fmt.Sprintf("%v", k)] = v
		}
	default:
		return SearchResult{}, false
	}

	idRaw, ok := docMap["id"]
	if !ok {
		return SearchResult{}, false
	}

	id, ok := toString(idRaw)
	if !ok {
		return SearchResult{}, false
	}

	docID := id
	if namespace != "" {
		prefix := namespace + ":"
		if strings.HasPrefix(id, prefix) {
			docID = strings.TrimPrefix(id, prefix)
		}
	}

	attrsRaw, ok := docMap["extra_attributes"]
	if !ok {
		return SearchResult{}, false
	}

	attrs := attributesToMap(attrsRaw)
	if attrs == nil {
		return SearchResult{}, false
	}

	searchResult := SearchResult{
		ID:         docID,
		Properties: make(map[string]interface{}, len(attrs)),
	}

	for fieldName, fieldValue := range attrs {
		if fieldName == "score" {
			searchResult.Properties[fieldName] = fieldValue
			if scoreFloat, ok := toFloat64(fieldValue); ok {
				searchResult.Score = &scoreFloat
			}
			continue
		}

		if len(selectFields) > 0 && !containsField(selectFields, fieldName) {
			continue
		}

		searchResult.Properties[fieldName] = fieldValue
	}

	return searchResult, true
}

func attributesToMap(value interface{}) map[string]interface{} {
	switch attrs := value.(type) {
	case map[string]interface{}:
		return attrs
	case map[interface{}]interface{}:
		out := make(map[string]interface{}, len(attrs))
		for k, v := range attrs {
			out[fmt.Sprintf("%v", k)] = v
		}
		return out
	case []interface{}:
		// RESP2 attribute pairs: ["field", "value", "field2", "value2", ...]
		if len(attrs)%2 != 0 {
			return nil
		}
		out := make(map[string]interface{}, len(attrs)/2)
		for i := 0; i+1 < len(attrs); i += 2 {
			key, ok := toString(attrs[i])
			if !ok {
				continue
			}
			out[key] = attrs[i+1]
		}
		return out
	default:
		return nil
	}
}

// vectorDimensionFromFTInfo reads the declared dimension of an index's VECTOR
// attribute out of a raw FT.INFO reply, returning false when the reply carries
// no such attribute. Shape depends on the protocol the client negotiated: the
// top level is a map under RESP3 and a flat key/value sequence under RESP2,
// and each entry of "attributes" varies the same way.
func vectorDimensionFromFTInfo(reply interface{}) (int, bool) {
	attributes, ok := ftInfoField(reply, "attributes")
	if !ok {
		return 0, false
	}
	entries, ok := attributes.([]interface{})
	if !ok {
		return 0, false
	}
	for _, entry := range entries {
		entryType, ok := ftInfoField(entry, "type")
		if !ok {
			continue
		}
		typeText, ok := toString(entryType)
		if !ok || !strings.EqualFold(typeText, "VECTOR") {
			continue
		}
		// RediSearch reports "dim" on the attribute; valkey-search nests
		// "dimensions" under the attribute's "index".
		rawDimension, ok := ftInfoField(entry, "dim")
		if !ok {
			vectorIndex, hasIndex := ftInfoField(entry, "index")
			if !hasIndex {
				continue
			}
			if rawDimension, ok = ftInfoField(vectorIndex, "dimensions"); !ok {
				continue
			}
		}
		if value, ok := toFloat64(rawDimension); ok && value > 0 {
			return int(value), true
		}
	}
	return 0, false
}

// missingIndexedFields returns, sorted, the properties CreateNamespace would
// index that an existing index's FT.INFO reply does not list as attributes.
// It returns nothing when the reply has no attribute list to compare against.
func missingIndexedFields(reply interface{}, properties map[string]VectorStoreProperties) []string {
	attributes, ok := ftInfoField(reply, "attributes")
	if !ok {
		return nil
	}
	entries, ok := attributes.([]interface{})
	if !ok {
		return nil
	}
	indexed := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		for _, key := range []string{"attribute", "identifier"} {
			if raw, ok := ftInfoField(entry, key); ok {
				if name, ok := toString(raw); ok {
					indexed[name] = struct{}{}
				}
			}
		}
	}
	selectiveIndexing := hasFilterableProperties(properties)
	var missing []string
	for field, prop := range properties {
		if !isIndexedField(prop, selectiveIndexing) {
			continue
		}
		if _, ok := indexed[field]; !ok {
			missing = append(missing, field)
		}
	}
	sort.Strings(missing)
	return missing
}

// ftInfoField looks up one field of an FT.INFO reply across both protocol
// shapes. Used for the top level and for individual attribute entries, which
// are maps under RESP3 and flat key/value sequences under RESP2.
func ftInfoField(reply interface{}, name string) (interface{}, bool) {
	switch typed := reply.(type) {
	case map[interface{}]interface{}:
		for key, value := range typed {
			if keyText, ok := toString(key); ok && strings.EqualFold(keyText, name) {
				return value, true
			}
		}
	case map[string]interface{}:
		for key, value := range typed {
			if strings.EqualFold(key, name) {
				return value, true
			}
		}
	case []interface{}:
		for i := 0; i+1 < len(typed); i += 2 {
			if keyText, ok := toString(typed[i]); ok && strings.EqualFold(keyText, name) {
				return typed[i+1], true
			}
		}
	}
	return nil, false
}

func toString(value interface{}) (string, bool) {
	switch v := value.(type) {
	case string:
		return v, true
	case []byte:
		return string(v), true
	default:
		return "", false
	}
}

func toFloat64(value interface{}) (float64, bool) {
	switch v := value.(type) {
	case float64:
		return v, true
	case float32:
		return float64(v), true
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	case string:
		parsed, err := strconv.ParseFloat(v, 64)
		if err != nil {
			return 0, false
		}
		return parsed, true
	case []byte:
		parsed, err := strconv.ParseFloat(string(v), 64)
		if err != nil {
			return 0, false
		}
		return parsed, true
	default:
		return 0, false
	}
}

func containsField(fields []string, candidate string) bool {
	for _, field := range fields {
		if field == candidate {
			return true
		}
	}
	return false
}

func (s *RedisStore) recordNamespaceSchema(namespace string, dimension int, properties map[string]VectorStoreProperties) {
	if strings.TrimSpace(namespace) == "" {
		return
	}

	var fieldProps map[string]VectorStoreProperties
	if len(properties) > 0 {
		fieldProps = make(map[string]VectorStoreProperties, len(properties))
		for field, prop := range properties {
			fieldProps[field] = prop
		}
	}

	s.namespaceSchemasMu.Lock()
	defer s.namespaceSchemasMu.Unlock()
	if fieldProps == nil {
		// A call without properties keeps the field types already recorded.
		fieldProps = s.namespaceSchemas[namespace].properties
	}
	if s.namespaceSchemas == nil {
		s.namespaceSchemas = make(map[string]redisNamespaceSchema)
	}
	s.namespaceSchemas[namespace] = redisNamespaceSchema{dimension: dimension, properties: fieldProps}
}

func (s *RedisStore) forgetNamespaceSchema(namespace string) {
	s.namespaceSchemasMu.Lock()
	defer s.namespaceSchemasMu.Unlock()
	delete(s.namespaceSchemas, namespace)
}

func (s *RedisStore) namespaceSchema(namespace string) (redisNamespaceSchema, bool) {
	s.namespaceSchemasMu.RLock()
	defer s.namespaceSchemasMu.RUnlock()
	schema, ok := s.namespaceSchemas[namespace]
	return schema, ok
}

func (s *RedisStore) getNamespaceFieldTypes(namespace string) map[string]VectorStoreProperties {
	if strings.TrimSpace(namespace) == "" {
		return nil
	}

	// Safe to hand out directly: recordNamespaceSchema always publishes a
	// freshly built map, so an entry is never mutated after it is stored.
	schema, _ := s.namespaceSchema(namespace)
	return schema.properties
}

// buildRedisQuery converts []Query to Redis query syntax
func buildRedisQuery(queries []Query, fieldProps map[string]VectorStoreProperties) string {
	if len(queries) == 0 {
		return "*"
	}

	var conditions []string
	for _, query := range queries {
		condition := buildRedisQueryCondition(query, fieldProps)
		if condition != "" {
			conditions = append(conditions, condition)
		}
	}

	if len(conditions) == 0 {
		return "*"
	}

	// Join conditions with space (AND operation in Redis)
	return strings.Join(conditions, " ")
}

func shouldUseNumericEquality(field string, value interface{}, fieldProps map[string]VectorStoreProperties) (string, bool) {
	if fieldProps != nil {
		if prop, ok := fieldProps[field]; ok {
			if prop.DataType == VectorStorePropertyTypeInteger {
				return normalizeNumericQueryValue(value)
			}
			return "", false
		}
	}
	return normalizeNumericQueryValue(value)
}

func normalizeNumericQueryValue(value interface{}) (string, bool) {
	switch v := value.(type) {
	case int:
		return strconv.FormatInt(int64(v), 10), true
	case int8:
		return strconv.FormatInt(int64(v), 10), true
	case int16:
		return strconv.FormatInt(int64(v), 10), true
	case int32:
		return strconv.FormatInt(int64(v), 10), true
	case int64:
		return strconv.FormatInt(v, 10), true
	case uint:
		return strconv.FormatUint(uint64(v), 10), true
	case uint8:
		return strconv.FormatUint(uint64(v), 10), true
	case uint16:
		return strconv.FormatUint(uint64(v), 10), true
	case uint32:
		return strconv.FormatUint(uint64(v), 10), true
	case uint64:
		return strconv.FormatUint(v, 10), true
	case float32:
		return strconv.FormatFloat(float64(v), 'f', -1, 32), true
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64), true
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return "", false
		}
		if _, err := strconv.ParseFloat(trimmed, 64); err != nil {
			return "", false
		}
		return trimmed, true
	default:
		return "", false
	}
}

// buildRedisQueryCondition builds a single Redis query condition
func buildRedisQueryCondition(query Query, fieldProps map[string]VectorStoreProperties) string {
	field := query.Field
	operator := query.Operator
	value := query.Value

	// Convert value to string
	var stringValue string
	switch val := value.(type) {
	case string:
		stringValue = val
	case int, int64, float64, bool:
		stringValue = fmt.Sprintf("%v", val)
	default:
		jsonData, _ := json.Marshal(val)
		stringValue = string(jsonData)
	}

	// Filterable TAG values are stored hex-encoded, so they need no escaping;
	// everything else is escaped for the query parser.
	var tagValue string
	if isFilterableTag(field, fieldProps) {
		tagValue = encodeTagValue(stringValue)
	} else {
		tagValue = escapeSearchValue(stringValue)
	}

	switch operator {
	case QueryOperatorEqual:
		if numericValue, useNumeric := shouldUseNumericEquality(field, value, fieldProps); useNumeric {
			return fmt.Sprintf("@%s:[%s %s]", field, numericValue, numericValue)
		}
		// TAG exact match
		return fmt.Sprintf("@%s:{%s}", field, tagValue)
	case QueryOperatorNotEqual:
		if numericValue, useNumeric := shouldUseNumericEquality(field, value, fieldProps); useNumeric {
			return fmt.Sprintf("-@%s:[%s %s]", field, numericValue, numericValue)
		}
		// TAG negation
		return fmt.Sprintf("-@%s:{%s}", field, tagValue)
	case QueryOperatorLike:
		// Cannot do LIKE with TAGs directly; fallback to exact match
		return fmt.Sprintf("@%s:{%s}", field, tagValue)
	case QueryOperatorGreaterThan, QueryOperatorGreaterThanOrEqual,
		QueryOperatorLessThan, QueryOperatorLessThanOrEqual:
		// Range bounds are compared, not matched, so they keep plain escaping.
		bound := escapeSearchValue(stringValue)
		switch operator {
		case QueryOperatorGreaterThan:
			return fmt.Sprintf("@%s:[(%s +inf]", field, bound)
		case QueryOperatorGreaterThanOrEqual:
			return fmt.Sprintf("@%s:[%s +inf]", field, bound)
		case QueryOperatorLessThan:
			return fmt.Sprintf("@%s:[-inf (%s]", field, bound)
		default:
			return fmt.Sprintf("@%s:[-inf %s]", field, bound)
		}
	case QueryOperatorIsNull:
		// Field not present
		return fmt.Sprintf("-@%s:*", field)
	case QueryOperatorIsNotNull:
		// Field exists
		return fmt.Sprintf("@%s:*", field)
	case QueryOperatorContainsAny:
		if values, ok := value.([]interface{}); ok {
			var orConditions []string
			for _, v := range values {
				vStr := fmt.Sprintf("%v", v)
				encoded := escapeSearchValue(vStr)
				if isFilterableTag(field, fieldProps) {
					encoded = encodeTagValue(vStr)
				}
				orConditions = append(orConditions, fmt.Sprintf("@%s:{%s}", field, encoded))
			}
			return fmt.Sprintf("(%s)", strings.Join(orConditions, " | "))
		}
		return fmt.Sprintf("@%s:{%s}", field, tagValue)
	case QueryOperatorContainsAll:
		if values, ok := value.([]interface{}); ok {
			var andConditions []string
			for _, v := range values {
				vStr := fmt.Sprintf("%v", v)
				encoded := escapeSearchValue(vStr)
				if isFilterableTag(field, fieldProps) {
					encoded = encodeTagValue(vStr)
				}
				andConditions = append(andConditions, fmt.Sprintf("@%s:{%s}", field, encoded))
			}
			return strings.Join(andConditions, " ")
		}
		return fmt.Sprintf("@%s:{%s}", field, tagValue)
	default:
		return fmt.Sprintf("@%s:{%s}", field, tagValue)
	}
}

// GetNearest retrieves the nearest chunks from the Redis vector store.
func (s *RedisStore) GetNearest(ctx context.Context, namespace string, vector []float32, queries []Query, selectFields []string, threshold float64, limit int64) ([]SearchResult, error) {
	ctx, cancel := withTimeout(ctx, time.Duration(s.config.ContextTimeout))
	defer cancel()

	// Build Redis query from the provided queries
	redisQuery := buildRedisQuery(queries, s.getNamespaceFieldTypes(namespace))

	// Convert query embedding to binary format
	queryBytes := float32SliceToBytes(vector)

	// Build hybrid FT.SEARCH query: metadata filters + KNN vector search
	// The correct syntax is: (metadata_filter)=>[KNN k @embedding $vec AS score]
	var hybridQuery string
	if len(queries) > 0 {
		// Wrap metadata query in parentheses for hybrid syntax
		hybridQuery = fmt.Sprintf("(%s)", redisQuery)
	} else {
		// Wildcard for pure vector search
		hybridQuery = "*"
	}

	// Execute FT.SEARCH with KNN
	// Use large limit for "all" (limit=0) in KNN query
	knnLimit := limit
	if limit == 0 {
		knnLimit = math.MaxInt32
	}

	args := []interface{}{
		"FT.SEARCH", namespace,
		fmt.Sprintf("%s=>[KNN %d @embedding $vec AS score]", hybridQuery, knnLimit),
		"PARAMS", "2", "vec", queryBytes,
	}

	// Add RETURN clause - always include score for vector search
	// For vector search, we need to include the score field generated by KNN
	indexedFields, payloadFields := s.splitSelectFields(namespace, selectFields)
	returnFields := append([]string{"score"}, indexedFields...)

	args = append(args, "RETURN", len(returnFields))
	for _, field := range returnFields {
		args = append(args, field)
	}

	// Add LIMIT clause and DIALECT 2 for better query parsing
	searchLimit := limit
	if limit == 0 {
		searchLimit = math.MaxInt32
	}
	args = append(args, "LIMIT", 0, int(searchLimit), "DIALECT", "2")

	result := s.search(ctx, namespace, args...)
	if result.Err() != nil {
		return nil, fmt.Errorf("native vector search failed: %w", result.Err())
	}

	// Parse search results
	results, err := s.parseSearchResults(result.Val(), namespace, selectFields)
	if err != nil {
		return nil, err
	}
	s.decodeFilterableProperties(namespace, results)

	// Apply threshold filter and extract scores
	var filteredResults []SearchResult
	for _, result := range results {
		// Extract score from the result
		if scoreValue, exists := result.Properties["score"]; exists {
			score, ok := toFloat64(scoreValue)
			if !ok {
				continue
			}

			// Convert cosine distance to similarity: similarity = 1 - distance
			similarity := 1.0 - score
			result.Score = &similarity

			// Apply threshold filter
			if similarity >= threshold {
				filteredResults = append(filteredResults, result)
			}
		} else {
			// If no score, include the result (shouldn't happen with KNN queries)
			filteredResults = append(filteredResults, result)
		}
	}

	// Order client-side: SORTBY is not portable across search backends.
	sort.SliceStable(filteredResults, func(i, j int) bool {
		si, sj := filteredResults[i].Score, filteredResults[j].Score
		if si == nil || sj == nil {
			return si != nil && sj == nil
		}
		return *si > *sj
	})

	// Payload fields are read only for the results that cleared the threshold.
	if err := s.loadPayloadFields(ctx, namespace, filteredResults, payloadFields); err != nil {
		return nil, err
	}

	return filteredResults, nil
}

// Add stores a new chunk. A non-nil expires_at is an absolute Unix-second
// deadline, applied to the hash itself as well as stored in its metadata.
func (s *RedisStore) Add(ctx context.Context, namespace string, id string, embedding []float32, metadata map[string]interface{}) error {
	ctx, cancel := withTimeout(ctx, time.Duration(s.config.ContextTimeout))
	defer cancel()

	if strings.TrimSpace(id) == "" {
		return fmt.Errorf("id is required")
	}

	var expiresAt int64
	rawExpiry, hasExpiry := metadata["expires_at"]
	hasExpiry = hasExpiry && rawExpiry != nil
	if hasExpiry {
		var err error
		expiresAt, err = redisExpirySeconds(rawExpiry)
		if err != nil {
			return err
		}
	}

	// Create key with namespace
	key := buildKey(namespace, id)

	// Prepare hash fields: binary embedding + metadata
	fields := make(map[string]interface{})

	// Only add embedding if it's not empty
	if len(embedding) > 0 {
		// Convert float32 slice to bytes for Redis storage
		embeddingBytes := float32SliceToBytes(embedding)
		fields["embedding"] = embeddingBytes
	}

	fieldProps := s.getNamespaceFieldTypes(namespace)

	// Add metadata fields directly (no prefix needed with proper indexing)
	for k, v := range metadata {
		if hasExpiry && k == "expires_at" {
			// Store the parsed deadline: a float64 would otherwise be written
			// in scientific notation.
			v = expiresAt
		}
		switch val := v.(type) {
		case string:
			fields[k] = val
		case int, int64, float64, bool:
			fields[k] = fmt.Sprintf("%v", val)
		case []interface{}:
			// Preserve arrays as JSON to support round-trips (e.g., stream_chunks)
			b, err := json.Marshal(val)
			if err != nil {
				return fmt.Errorf("failed to marshal array metadata %s: %w", k, err)
			}
			fields[k] = string(b)
		default:
			// JSON encode complex types
			jsonData, err := json.Marshal(val)
			if err != nil {
				return fmt.Errorf("failed to marshal metadata field %s: %w", k, err)
			}
			fields[k] = string(jsonData)
		}

		// TAG filter values are stored hex-encoded so queries need no escaping.
		if isFilterableTag(k, fieldProps) {
			if str, ok := fields[k].(string); ok {
				fields[k] = encodeTagValue(str)
			}
		}
	}

	if hasExpiry {
		// Write the hash and its native deadline in one MULTI/EXEC transaction.
		// Once MULTI is accepted, Redis checks every queued command before EXEC
		// runs any of them, so a denied or unavailable EXPIREAT discards the
		// whole write instead of leaving a hash that never expires. If MULTI
		// itself is refused, Redis runs HSET (and EXPIREAT, if allowed) as plain
		// commands, so Add deletes the key afterwards. A deadline already in the
		// past deletes the key immediately.
		// Transactions do not roll back: if a non-hash key already occupies
		// this key, HSET fails with WRONGTYPE but EXPIREAT still applies to it.
		cmds, err := s.client.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
			pipe.HSet(ctx, key, fields)
			pipe.ExpireAt(ctx, key, time.Unix(expiresAt, 0))
			return nil
		})
		if err != nil {
			err = redisTransactionError(err, cmds)
			if redisMultiRefused(cmds) {
				// The entry may have been written without its deadline. Removing
				// it only costs a cache miss. The caller's context may already be
				// done, so the cleanup gets its own bounded one.
				cleanupCtx, cancelCleanup := context.WithTimeout(context.WithoutCancel(ctx), redisCleanupTimeout)
				delErr := s.client.Del(cleanupCtx, key).Err()
				cancelCleanup()
				if delErr != nil {
					err = errors.Join(err, fmt.Errorf("failed to delete entry written outside a transaction: %w", delErr))
				}
			}
			return fmt.Errorf("failed to store semantic cache entry with expiry: %w", err)
		}
		return nil
	}

	// Store as hash for efficient native vector search
	if err := s.client.HSet(ctx, key, fields).Err(); err != nil {
		return fmt.Errorf("failed to store semantic cache entry: %w", err)
	}

	return nil
}

// redisTransactionError returns the error of the command Redis refused, such
// as NOPERM or OOM. A refused command makes EXEC fail with a generic EXECABORT
// that go-redis copies to the other commands, and that standalone clients (but
// not cluster clients) also return as err.
func redisTransactionError(err error, cmds []redis.Cmder) error {
	for _, cmd := range cmds {
		if cmdErr := cmd.Err(); cmdErr != nil && !strings.HasPrefix(cmdErr.Error(), "EXECABORT") {
			return cmdErr
		}
	}
	return err
}

// redisMultiRefused reports whether Redis refused MULTI itself, in which case
// it ran the queued commands outside a transaction. go-redis then reports
// MULTI's error on every command. Other transaction failures usually leave
// different errors (a refused command next to EXECABORT, or WRONGTYPE next to
// a successful EXPIREAT) or EXECABORT on all of them (a refused EXEC). A
// server state that refuses every write alike, such as READONLY, also matches;
// the extra DEL then costs at most a cache miss. The shared error must be a
// Redis reply: a cancelled context or a broken connection also sets one error
// on every command, and does not show whether MULTI was refused.
func redisMultiRefused(cmds []redis.Cmder) bool {
	var reply redis.Error
	if len(cmds) == 0 || !errors.As(cmds[0].Err(), &reply) {
		return false
	}
	first := cmds[0].Err().Error()
	if strings.HasPrefix(first, "EXECABORT") {
		return false
	}
	for _, cmd := range cmds[1:] {
		if cmd.Err() == nil || cmd.Err().Error() != first {
			return false
		}
	}
	return true
}

// redisExpirySeconds parses expires_at as Unix seconds and rejects values
// Redis cannot convert to milliseconds. Redis reports that range error only
// when EXPIREAT runs, after HSET has already written the hash, so it must be
// caught here.
func redisExpirySeconds(value interface{}) (int64, error) {
	var seconds int64
	switch v := value.(type) {
	case int:
		seconds = int64(v)
	case int64:
		seconds = v
	case string:
		parsed, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return 0, fmt.Errorf("invalid expires_at: expected integer Unix seconds: %w", err)
		}
		seconds = parsed
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || math.Trunc(v) != v || v < math.MinInt64/1000 || v > math.MaxInt64/1000 {
			return 0, fmt.Errorf("invalid expires_at: expected integer Unix seconds in Redis range")
		}
		seconds = int64(v)
	default:
		return 0, fmt.Errorf("invalid expires_at: expected integer Unix seconds, got %T", value)
	}
	if seconds < math.MinInt64/1000 || seconds > math.MaxInt64/1000 {
		return 0, fmt.Errorf("invalid expires_at: Unix seconds outside Redis range")
	}
	return seconds, nil
}

// Delete deletes a chunk from the Redis vector store.
func (s *RedisStore) Delete(ctx context.Context, namespace string, id string) error {
	ctx, cancel := withTimeout(ctx, time.Duration(s.config.ContextTimeout))
	defer cancel()

	if strings.TrimSpace(id) == "" {
		return fmt.Errorf("id is required")
	}

	// Create key with namespace
	key := buildKey(namespace, id)

	// Delete the hash key
	result := s.client.Del(ctx, key)
	// Deleting a key that is already gone is a no-op, as it is on every other store: the caller
	// wanted the entry absent, and it is.
	if result.Err() != nil {
		return fmt.Errorf("failed to delete chunk %s: %w", id, result.Err())
	}
	return nil
}

// DeleteAll deletes all chunks from the Redis vector store.
func (s *RedisStore) DeleteAll(ctx context.Context, namespace string, queries []Query) ([]DeleteResult, error) {
	ctx, cancel := withTimeout(ctx, time.Duration(s.config.ContextTimeout))
	defer cancel()

	return s.deleteAllBySnapshot(ctx, namespace, queries)
}

// deleteAllBySnapshot snapshots matching ids before deleting to avoid
// offset/cursor drift while mutating the dataset.
func (s *RedisStore) deleteAllBySnapshot(ctx context.Context, namespace string, queries []Query) ([]DeleteResult, error) {
	ids, err := s.getAllMatchingIDs(ctx, namespace, queries)
	if err != nil {
		return nil, fmt.Errorf("failed to find documents to delete: %w", err)
	}

	if len(ids) == 0 {
		return []DeleteResult{}, nil
	}

	// Delete this batch of documents
	var deleteResults []DeleteResult
	batchSize := BatchLimit // Process in batches to avoid overwhelming Redis

	for i := 0; i < len(ids); i += batchSize {
		end := i + batchSize
		if end > len(ids) {
			end = len(ids)
		}
		batch := ids[i:end]

		// Create pipeline for batch deletion
		pipe := s.client.Pipeline()
		cmds := make([]*redis.IntCmd, len(batch))

		for j, id := range batch {
			key := buildKey(namespace, id)
			cmds[j] = pipe.Del(ctx, key)
		}

		// Execute pipeline
		_, execErr := pipe.Exec(ctx)

		// Process results for this batch
		for j, cmd := range cmds {
			result := DeleteResult{ID: batch[j], Status: DeleteStatusSuccess}
			if err := cmd.Err(); err != nil {
				result.Status, result.Error = DeleteStatusError, err.Error()
			} else if execErr != nil && cmd.Val() == 0 {
				// When Redis is unreachable, only Exec returns the error, so a
				// command without one counts only if its key was removed.
				result.Status, result.Error = DeleteStatusError, fmt.Sprintf("pipeline execution failed: %v", execErr)
			}
			// Otherwise a key that expired since the snapshot is gone too, as in Delete.
			deleteResults = append(deleteResults, result)
		}
	}

	return deleteResults, nil
}

func (s *RedisStore) getAllMatchingIDs(ctx context.Context, namespace string, queries []Query) ([]string, error) {
	// Cluster shards answer in no fixed order, so pages repeat some ids and
	// miss others, and each shard backfills its index separately. SCAN reads
	// every primary.
	if _, ok := s.client.(*redis.ClusterClient); ok {
		return s.scanMatchingIDs(ctx, namespace, queries, errors.New("search pages are not stable across cluster shards"))
	}

	// An index answers from the keys indexed so far, so while it backfills
	// (just created or recreated) an empty or short answer would let DeleteAll
	// report success while matching hashes survive. Until FT.INFO confirms the
	// index is ready, match the hashes with SCAN instead. A missing index is an
	// error; only a semantic search recreates it.
	ready, err := s.indexReady(ctx, namespace)
	if err != nil {
		return nil, err
	}
	if !ready {
		return s.scanMatchingIDs(ctx, namespace, queries, fmt.Errorf("index %s is not confirmed ready", namespace))
	}

	redisQuery := buildRedisQuery(queries, s.getNamespaceFieldTypes(namespace))
	offset, total := 0, 0
	ids := make([]string, 0)

	for {
		args := []interface{}{
			"FT.SEARCH", namespace,
			redisQuery,
			"RETURN", 0,
			"LIMIT", offset, BatchLimit,
			"DIALECT", "2",
		}

		result := s.client.Do(ctx, args...)
		if result.Err() != nil {
			errMsg := strings.ToLower(result.Err().Error())
			if isQuerySyntaxError(errMsg) {
				s.logger.Debug(fmt.Sprintf("FT.SEARCH DIALECT fallback triggered for namespace %s while collecting ids: %s", namespace, result.Err()))
				compatArgs := make([]interface{}, 0, len(args)-2)
				for i := 0; i < len(args); i++ {
					if i+1 < len(args) && args[i] == "DIALECT" {
						i++
						continue
					}
					compatArgs = append(compatArgs, args[i])
				}
				result = s.client.Do(ctx, compatArgs...)
			}
			if result.Err() != nil {
				errMsg = strings.ToLower(result.Err().Error())
				if isQuerySyntaxError(errMsg) {
					return s.scanMatchingIDs(ctx, namespace, queries, result.Err())
				}
				return nil, fmt.Errorf("failed to search for matching ids: %w", result.Err())
			}
		}

		if offset == 0 {
			var ok bool
			if total, ok = searchResultTotal(result.Val()); !ok {
				return s.scanMatchingIDs(ctx, namespace, queries, errors.New("search reply has no total"))
			}
		}
		pageIDs := parseSearchResultIDs(result.Val(), namespace)
		if len(pageIDs) == 0 {
			break
		}
		ids = append(ids, pageIDs...)

		if len(pageIDs) < BatchLimit {
			break
		}
		offset += len(pageIDs)
	}

	// Redis answers pages past its MAXSEARCHRESULTS (10,000 on Redis Stack)
	// with nothing, which looks like the end of the matches.
	if len(ids) < total {
		return s.scanMatchingIDs(ctx, namespace, queries, fmt.Errorf("search returned %d of %d matches", len(ids), total))
	}

	// The index may have been lost and recreated since the first check, in
	// which case the search read one that was still backfilling.
	ready, err = s.indexReady(ctx, namespace)
	if err != nil {
		return nil, err
	}
	if !ready {
		return s.scanMatchingIDs(ctx, namespace, queries, fmt.Errorf("index %s was recreated during the search", namespace))
	}
	return ids, nil
}

// indexReady reports whether FT.INFO confirms the index has finished
// indexing; see redisIndexReady.
func (s *RedisStore) indexReady(ctx context.Context, namespace string) (bool, error) {
	info, err := s.client.Do(ctx, "FT.INFO", namespace).Result()
	if err != nil {
		return false, fmt.Errorf("failed to inspect index %s: %w", namespace, err)
	}
	return redisIndexReady(info), nil
}

// searchResultTotal reads the number of matches an FT.SEARCH reply reports,
// which can exceed the results it returns.
func searchResultTotal(reply interface{}) (int, bool) {
	value, ok := ftInfoField(reply, "total_results")
	if !ok {
		// RESP2 replies are [total, id, ...].
		items, isList := reply.([]interface{})
		if !isList || len(items) == 0 {
			return 0, false
		}
		value = items[0]
	}
	total, ok := toFloat64(value)
	return int(total), ok
}

// scanMatchingIDs collects matching ids with SCAN when the index cannot be
// trusted to answer, unless the caller disabled the scan fallback.
func (s *RedisStore) scanMatchingIDs(ctx context.Context, namespace string, queries []Query, reason error) ([]string, error) {
	if IsScanFallbackDisabled(ctx) {
		return nil, fmt.Errorf("failed to collect matching ids without scan fallback: %w", reason)
	}
	s.logger.Debug(fmt.Sprintf("scan fallback triggered for namespace %s while collecting ids: %s", namespace, reason))
	// No field is named "", so the scan keeps only ids instead of every matching
	// hash with its embedding. Filters still see all fields.
	scanResults, _, err := s.getAllByScan(ctx, namespace, queries, []string{""}, nil, 0)
	if err != nil {
		return nil, fmt.Errorf("failed to collect matching ids via scan fallback: %w", err)
	}
	ids := make([]string, 0, len(scanResults))
	for _, result := range scanResults {
		ids = append(ids, result.ID)
	}
	return ids, nil
}

// redisIndexReady reports whether an FT.INFO reply shows the index has
// indexed every key that existed when it was created. Engines name this
// differently: indexing (Redis, Dragonfly), backfill_in_progress
// (valkey-search) and backfill_status (Amazon MemoryDB). A reply with none of
// them is not confirmed ready.
func redisIndexReady(info interface{}) bool {
	if value, ok := ftInfoField(info, "backfill_status"); ok {
		status, _ := toString(value)
		return strings.EqualFold(status, "Completed")
	}
	for _, field := range []string{"indexing", "backfill_in_progress"} {
		if value, ok := ftInfoField(info, field); ok {
			flag, ok := toFloat64(value)
			return ok && flag == 0
		}
	}
	return false
}

// DeleteNamespace deletes a namespace from the Redis vector store.
// ListNamespaces returns the search indices beginning with prefix. A namespace
// here is an FT index, so FT._LIST is the enumeration; the keys it owns live
// under the index's own "<namespace>:" prefix and are not separately listed.
func (s *RedisStore) ListNamespaces(ctx context.Context, prefix string) ([]string, error) {
	ctx, cancel := withTimeout(ctx, time.Duration(s.config.ContextTimeout))
	defer cancel()

	result, err := s.client.Do(ctx, "FT._LIST").Result()
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unknown command") {
			return nil, fmt.Errorf("search module not available: please use Redis Stack or a Valkey bundle with search support (FT.* commands required). original error: %w", err)
		}
		return nil, fmt.Errorf("failed to list search indices: %w", err)
	}

	entries, ok := result.([]interface{})
	if !ok {
		return nil, fmt.Errorf("unexpected FT._LIST reply type %T", result)
	}
	namespaces := make([]string, 0, len(entries))
	for _, entry := range entries {
		name, ok := entry.(string)
		if !ok || !strings.HasPrefix(name, prefix) {
			continue
		}
		namespaces = append(namespaces, name)
	}
	sort.Strings(namespaces)
	return namespaces, nil
}

func (s *RedisStore) DeleteNamespace(ctx context.Context, namespace string) error {
	ctx, cancel := withTimeout(ctx, time.Duration(s.config.ContextTimeout))
	defer cancel()

	// Held across the drop so a concurrent search cannot recreate the index
	// mid-delete.
	s.recreateIndexMu.Lock()
	defer s.recreateIndexMu.Unlock()

	// FT.DROPINDEX ... DD drops the index and the hashes under its prefix, so
	// a recreated namespace starts empty. valkey-search and the AWS engines take
	// no DD, and a missing index cannot reach its hashes: in both cases the
	// hashes are swept directly.
	err := s.client.Do(ctx, "FT.DROPINDEX", namespace, "DD").Err()
	sweep := isUnknownIndexError(err)
	if err != nil && strings.Contains(strings.ToLower(err.Error()), "wrong number of arguments") {
		// valkey-search checks arity before existence, so a missing index
		// only shows up here.
		err = s.client.Do(ctx, "FT.DROPINDEX", namespace).Err()
		sweep = err == nil || isUnknownIndexError(err)
	}
	if err != nil && !sweep {
		return fmt.Errorf("failed to drop semantic index %s: %w", namespace, err)
	}
	// The index is gone. Forget the schema before the sweep, so a search cannot
	// recreate the index over hashes a failed sweep leaves; a retried delete
	// finishes the sweep.
	s.forgetNamespaceSchema(namespace)
	if sweep {
		if err := s.deleteNamespaceKeys(ctx, namespace); err != nil {
			return fmt.Errorf("failed to drop semantic index %s: %w", namespace, err)
		}
	}
	return nil
}

// deleteNamespaceKeys removes every hash stored under the "<namespace>:" prefix.
//
// DeleteNamespace uses it when FT.DROPINDEX ... DD could not delete the
// documents (no DD support, or no index left), since orphaned hashes would be
// re-indexed (and surface as stale cache hits) the next time the namespace is
// created. On a Redis Cluster the work is fanned
// out across every master so all hash slots are covered; on a single node it
// runs directly against the client.
func (s *RedisStore) deleteNamespaceKeys(ctx context.Context, namespace string) error {
	if clusterClient, ok := s.client.(*redis.ClusterClient); ok {
		return clusterClient.ForEachMaster(ctx, func(ctx context.Context, nodeClient *redis.Client) error {
			return s.deleteNamespaceKeysSingle(ctx, nodeClient, namespace)
		})
	}
	return s.deleteNamespaceKeysSingle(ctx, s.client, namespace)
}

// deleteNamespaceKeysSingle SCANs a single Redis node for keys matching the
// "<namespace>:*" pattern and DELs them in cursor-sized batches until the scan
// cursor wraps to 0. It operates on one node only; callers handle cluster
// fan-out. A missing key set is not an error - the loop simply deletes nothing.
func (s *RedisStore) deleteNamespaceKeysSingle(ctx context.Context, client redis.Cmdable, namespace string) error {
	pattern := buildKey(escapeSearchValue(namespace), "*") // escaped, so "a[1]" matches only "a[1]:" keys, not "a1:"
	var scanCursor uint64
	for {
		keys, nextCursor, err := client.Scan(ctx, scanCursor, pattern, BatchLimit).Result()
		if err != nil {
			return fmt.Errorf("failed to scan keys for namespace %s: %w", namespace, err)
		}
		if len(keys) > 0 {
			// One DEL per key: a cluster rejects a DEL whose keys span slots.
			pipe := client.Pipeline()
			for _, key := range keys {
				pipe.Del(ctx, key)
			}
			if _, err := pipe.Exec(ctx); err != nil {
				return fmt.Errorf("failed to delete keys for namespace %s: %w", namespace, err)
			}
		}
		scanCursor = nextCursor
		if scanCursor == 0 {
			break
		}
	}
	return nil
}

// Close closes the Redis vector store.
func (s *RedisStore) Close(ctx context.Context, namespace string) error {
	// Close the Redis client connection
	return s.client.Close()
}

// RequiresVectors returns false because Redis can store hash data with or without vectors.
func (s *RedisStore) RequiresVectors() bool {
	return false
}

// isFilterableTag reports whether a field is matched as a TAG filter and so
// is stored hex-encoded.
func isFilterableTag(field string, fieldProps map[string]VectorStoreProperties) bool {
	prop, ok := fieldProps[field]
	return ok && prop.Filterable && prop.DataType != VectorStorePropertyTypeInteger
}

// encodeTagValue hex-encodes a TAG value so no query escaping is needed.
// Engines disagree on backslash handling inside {}, but agree on [0-9a-f].
func encodeTagValue(value string) string {
	return hex.EncodeToString([]byte(value))
}

// decodeTagValue reverses encodeTagValue, passing through values written
// before encoding was introduced.
func decodeTagValue(value string) string {
	decoded, err := hex.DecodeString(value)
	if err != nil || !utf8.Valid(decoded) {
		return value
	}
	return string(decoded)
}

// decodeFilterableProperties restores hex-encoded TAG values on read so
// callers see what they wrote.
func (s *RedisStore) decodeFilterableProperties(namespace string, results []SearchResult) {
	fieldProps := s.getNamespaceFieldTypes(namespace)
	if len(fieldProps) == 0 {
		return
	}
	for _, result := range results {
		for field, value := range result.Properties {
			if !isFilterableTag(field, fieldProps) {
				continue
			}
			if str, ok := value.(string); ok {
				result.Properties[field] = decodeTagValue(str)
			}
		}
	}
}

// escapeSearchValue escapes special characters in search values.
// RediSearch treats every punctuation character as special inside a TAG query
// (@field:{value}, DIALECT 2), so escape all non-alphanumeric ASCII characters
// instead of enumerating specials: an unescaped character either fails the
// query with a syntax error (e.g. ":" in "gemma31b-q6:latest") or silently
// matches nothing (e.g. "/" in "openai/gpt-4o").
// Iterates bytes, not runes, so non-ASCII and even malformed UTF-8 pass
// through byte-for-byte, matching the raw bytes Redis stored.
func escapeSearchValue(value string) string {
	var b strings.Builder
	b.Grow(len(value) * 2)
	for i := 0; i < len(value); i++ {
		c := value[i]
		isSafe := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') || c == '_' || c >= utf8.RuneSelf
		if !isSafe {
			b.WriteByte('\\')
		}
		b.WriteByte(c)
	}
	return b.String()
}

// bytesToFloat32Slice reads a vector back from the binary form
// float32SliceToBytes writes. The client hands a binary field over as a
// string or as bytes depending on the protocol; anything else, or a length
// that is not whole floats, is not a vector.
func bytesToFloat32Slice(raw interface{}) []float32 {
	var data []byte
	switch value := raw.(type) {
	case string:
		data = []byte(value)
	case []byte:
		data = value
	default:
		return nil
	}
	if len(data) == 0 || len(data)%4 != 0 {
		return nil
	}
	floats := make([]float32, len(data)/4)
	for index := range floats {
		floats[index] = math.Float32frombits(binary.LittleEndian.Uint32(data[index*4:]))
	}
	return floats
}

// Binary embedding conversion helpers
func float32SliceToBytes(floats []float32) []byte {
	bytes := make([]byte, len(floats)*4)
	for i, f := range floats {
		binary.LittleEndian.PutUint32(bytes[i*4:], math.Float32bits(f))
	}
	return bytes
}

// isQuerySyntaxError checks whether a lowercased error message indicates an
// incompatible search query syntax. It covers error strings from Redis Stack,
// Valkey Search, and other compatible engines.
func isQuerySyntaxError(errMsg string) bool {
	return strings.Contains(errMsg, "missing `=>`") ||
		strings.Contains(errMsg, "invalid filter") ||
		strings.Contains(errMsg, "invalid query") ||
		strings.Contains(errMsg, "vector query clause is missing")
}

func parseOffsetCursor(cursor *string) (int, error) {
	offset := 0
	if cursor == nil || *cursor == "" {
		return offset, nil
	}

	parsedOffset, err := strconv.ParseInt(*cursor, 10, 64)
	if err != nil {
		// Keep existing behavior: malformed cursor is treated as offset 0.
		return offset, nil
	}
	if parsedOffset > math.MaxInt32 {
		return 0, fmt.Errorf("offset value %d exceeds maximum allowed value", parsedOffset)
	}
	if parsedOffset < 0 {
		return 0, fmt.Errorf("offset value %d cannot be negative", parsedOffset)
	}
	if parsedOffset > 0 {
		offset = int(parsedOffset)
	}
	return offset, nil
}

func parseStringValuesForContains(value interface{}) ([]string, bool) {
	switch v := value.(type) {
	case []string:
		return v, true
	case []interface{}:
		out := make([]string, 0, len(v))
		for _, item := range v {
			out = append(out, fmt.Sprintf("%v", item))
		}
		return out, true
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return []string{}, true
		}
		// Redis scan fallback values may be JSON-encoded arrays.
		if strings.HasPrefix(trimmed, "[") {
			var arr []interface{}
			if err := json.Unmarshal([]byte(trimmed), &arr); err == nil {
				out := make([]string, 0, len(arr))
				for _, item := range arr {
					out = append(out, fmt.Sprintf("%v", item))
				}
				return out, true
			}
		}
		return []string{v}, true
	default:
		return []string{fmt.Sprintf("%v", v)}, true
	}
}

func parseQueryContainsValues(value interface{}) ([]string, bool) {
	switch v := value.(type) {
	case []interface{}:
		out := make([]string, 0, len(v))
		for _, item := range v {
			out = append(out, fmt.Sprintf("%v", item))
		}
		return out, true
	case []string:
		return v, true
	default:
		return nil, false
	}
}

func containsAnyString(haystack []string, needles []string) bool {
	if len(needles) == 0 {
		return false
	}
	index := make(map[string]struct{}, len(haystack))
	for _, item := range haystack {
		index[item] = struct{}{}
	}
	for _, needle := range needles {
		if _, ok := index[needle]; ok {
			return true
		}
	}
	return false
}

func containsAllStrings(haystack []string, needles []string) bool {
	if len(needles) == 0 {
		return false
	}
	index := make(map[string]struct{}, len(haystack))
	for _, item := range haystack {
		index[item] = struct{}{}
	}
	for _, needle := range needles {
		if _, ok := index[needle]; !ok {
			return false
		}
	}
	return true
}

// buildKey creates a Redis key by combining namespace and id.
func buildKey(namespace, id string) string {
	return fmt.Sprintf("%s:%s", namespace, id)
}

// newRedisStore creates a new Redis vector store.
func newRedisStore(_ context.Context, config RedisConfig, logger schemas.Logger) (*RedisStore, error) {
	// Validate required fields
	if config.Addr == nil || config.Addr.GetValue() == "" {
		return nil, fmt.Errorf("redis addr is required")
	}
	if config.Username == nil {
		config.Username = schemas.NewSecretVar("")
	}
	if config.Password == nil {
		config.Password = schemas.NewSecretVar("")
	}
	db := 0
	if config.DB != nil {
		db = config.DB.CoerceInt(0)
	}

	// TLS configuration
	var tlsConfig *tls.Config
	if config.UseTLS.CoerceBool(false) {
		tlsConfig = &tls.Config{
			MinVersion:         tls.VersionTLS12,
			InsecureSkipVerify: config.InsecureSkipVerify.CoerceBool(false),
		}
		if config.CACertPEM != nil && config.CACertPEM.GetValue() != "" {
			rootCAs, err := systemCertPoolWithCA(config.CACertPEM.GetValue())
			if err != nil {
				return nil, fmt.Errorf("failed to configure Redis TLS CA certificate: %w", err)
			}
			tlsConfig.RootCAs = rootCAs
		}
	}

	clusterMode := config.ClusterMode.CoerceBool(false)

	var client redis.UniversalClient
	if clusterMode {
		// Redis Cluster does not support database selection
		if db != 0 {
			return nil, fmt.Errorf("redis cluster mode does not support database selection (DB must be 0)")
		}
		client = redis.NewClusterClient(&redis.ClusterOptions{
			Addrs:           []string{config.Addr.GetValue()},
			Username:        config.Username.GetValue(),
			Password:        config.Password.GetValue(),
			Protocol:        3, // Explicitly use RESP3 protocol
			TLSConfig:       tlsConfig,
			PoolSize:        config.PoolSize,
			MaxActiveConns:  config.MaxActiveConns,
			MinIdleConns:    config.MinIdleConns,
			MaxIdleConns:    config.MaxIdleConns,
			ConnMaxLifetime: time.Duration(config.ConnMaxLifetime),
			ConnMaxIdleTime: time.Duration(config.ConnMaxIdleTime),
			DialTimeout:     time.Duration(config.DialTimeout),
			ReadTimeout:     time.Duration(config.ReadTimeout),
			WriteTimeout:    time.Duration(config.WriteTimeout),
		})
	} else {
		client = redis.NewClient(&redis.Options{
			Addr:            config.Addr.GetValue(),
			Username:        config.Username.GetValue(),
			Password:        config.Password.GetValue(),
			DB:              db,
			Protocol:        3, // Explicitly use RESP3 protocol
			TLSConfig:       tlsConfig,
			PoolSize:        config.PoolSize,
			MaxActiveConns:  config.MaxActiveConns,
			MinIdleConns:    config.MinIdleConns,
			MaxIdleConns:    config.MaxIdleConns,
			ConnMaxLifetime: time.Duration(config.ConnMaxLifetime),
			ConnMaxIdleTime: time.Duration(config.ConnMaxIdleTime),
			DialTimeout:     time.Duration(config.DialTimeout),
			ReadTimeout:     time.Duration(config.ReadTimeout),
			WriteTimeout:    time.Duration(config.WriteTimeout),
		})
	}

	// Creating store connection
	store := &RedisStore{
		client:           client,
		config:           config,
		logger:           logger,
		namespaceSchemas: make(map[string]redisNamespaceSchema),
	}
	// Eagerly verify connectivity, consistent with other store constructors (e.g. Qdrant)
	if err := store.Ping(context.Background()); err != nil {
		return nil, fmt.Errorf("failed to connect to redis: %w", err)
	}
	return store, nil
}

func systemCertPoolWithCA(caCertPEM string) (*x509.CertPool, error) {
	rootCAs, err := x509.SystemCertPool()
	if err != nil {
		rootCAs = x509.NewCertPool()
	}
	if !rootCAs.AppendCertsFromPEM([]byte(caCertPEM)) {
		return nil, fmt.Errorf("failed to parse CA certificate PEM")
	}
	return rootCAs, nil
}
