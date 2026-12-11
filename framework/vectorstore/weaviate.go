package vectorstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/maximhq/bifrost/core/schemas"
	weaviate "github.com/weaviate/weaviate-go-client/v6"
	"github.com/weaviate/weaviate-go-client/v6/collections"
	"github.com/weaviate/weaviate-go-client/v6/collections/compression"
	"github.com/weaviate/weaviate-go-client/v6/collections/vectorindex"
	"github.com/weaviate/weaviate-go-client/v6/data"
	"github.com/weaviate/weaviate-go-client/v6/modules/selfprovided"
	"github.com/weaviate/weaviate-go-client/v6/query"
	"github.com/weaviate/weaviate-go-client/v6/query/filter"
	"github.com/weaviate/weaviate-go-client/v6/types"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/clientcredentials"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Default values for Weaviate vector index configuration
const (
	// Default class names (Weaviate prefers PascalCase)
	DefaultClassName = "BifrostStore"
)

const (
	// weaviateVectorName is the one named vector every collection this store
	// creates holds. Weaviate also maps it onto the unnamed vector of a class
	// created before named vectors, so reads and writes use it for both.
	weaviateVectorName = "default"
	// weaviateDefaultGRPCPort is Weaviate's gRPC port when grpc_config does not name one.
	weaviateDefaultGRPCPort = "50051"
	// weaviateDefaultStartupTimeout bounds the client's startup checks when no timeout is configured.
	weaviateDefaultStartupTimeout = 10 * time.Second
	// weaviateGetChunksBatch is the most ids GetChunks reads in one request.
	weaviateGetChunksBatch = 100
	// weaviateGRPCProbeClass is the collection the startup gRPC check reads. It
	// need not exist: any answer from the server shows gRPC is reachable.
	weaviateGRPCProbeClass = "BifrostGrpcProbe"
	// weaviateNotEqual is the server's not-equal operator (Filters_OPERATOR_NOT_EQUAL
	// in Weaviate's gRPC protocol), which the client does not export.
	weaviateNotEqual = filter.Operator(2)
)

// weaviateCloudDomains are the Weaviate Cloud domains, whose gRPC endpoint is
// "grpc-<host>" on port 443 rather than the REST host on 50051.
var weaviateCloudDomains = []string{"weaviate.cloud", "weaviate.network", "weaviate.io", "semi.technology"}

// WeaviateConfig represents the configuration for the Weaviate vector store.
type WeaviateConfig struct {
	// Connection settings
	Cloud      bool                `json:"cloud,omitempty"`       // Weaviate Cloud cluster: host is its REST endpoint, scheme and gRPC are derived
	Scheme     string              `json:"scheme,omitempty"`      // "http" or "https" - required unless cloud
	Host       *schemas.SecretVar  `json:"host"`                  // "localhost:8080", or the cloud REST endpoint - REQUIRED
	GrpcConfig *WeaviateGrpcConfig `json:"grpc_config,omitempty"` // gRPC endpoint (optional, defaults from host; not with cloud)

	// Authentication settings (optional)
	APIKey  *schemas.SecretVar  `json:"api_key,omitempty"` // API key for authentication
	Auth    *WeaviateAuthConfig `json:"auth,omitempty"`    // OIDC or bearer token authentication
	Headers map[string]string   `json:"headers,omitempty"` // Additional headers

	// Connection settings
	// Timeout accepts either a Go duration string (e.g. "5s", "30s") or an
	// integer nanosecond value for backward compatibility.
	Timeout schemas.Duration `json:"timeout,omitempty"` // Request timeout (optional)

	// Index settings for collections this store creates (optional)
	VectorIndex *WeaviateVectorIndexConfig `json:"vector_index,omitempty"`
	Compression *WeaviateCompressionConfig `json:"compression,omitempty"`
}

// WeaviateGrpcConfig names the gRPC endpoint. Every read and write goes over
// gRPC, so a store always has one: without this block it is the REST host on
// port 50051, or "grpc-<host>" on 443 for a Weaviate Cloud host.
type WeaviateGrpcConfig struct {
	// Host is the gRPC endpoint (host:port). A host without a port uses 443
	// when the scheme is https and 80 otherwise; an empty host uses the default.
	Host *schemas.SecretVar `json:"host"`
	// Secured must agree with the scheme: gRPC uses TLS exactly when the scheme is https.
	Secured bool `json:"secured"`
}

// WeaviateAuthConfig authenticates with a token instead of an API key. Set one
// of: bearer_token; username and password (OIDC resource owner password, with
// an optional client_secret); or client_secret alone (OIDC client credentials).
type WeaviateAuthConfig struct {
	BearerToken  *schemas.SecretVar `json:"bearer_token,omitempty"`  // Static access token
	ClientSecret *schemas.SecretVar `json:"client_secret,omitempty"` // OIDC client secret
	Username     *schemas.SecretVar `json:"username,omitempty"`      // OIDC username
	Password     *schemas.SecretVar `json:"password,omitempty"`      // OIDC password
	Scopes       []string           `json:"scopes,omitempty"`        // OIDC scopes
}

// WeaviateVectorIndexConfig tunes the vector index of new collections. The
// distance is always cosine, the scale GetNearest's threshold and scores use.
type WeaviateVectorIndexConfig struct {
	Type                  string `json:"type,omitempty"`                     // "hnsw" (default) or "flat"
	Ef                    int    `json:"ef,omitempty"`                       // HNSW query-time list size
	EfConstruction        int    `json:"ef_construction,omitempty"`          // HNSW build-time list size
	MaxConnections        int    `json:"max_connections,omitempty"`          // HNSW edges per node
	VectorCacheMaxObjects int64  `json:"vector_cache_max_objects,omitempty"` // Vectors kept in memory
}

// WeaviateCompressionConfig sets vector compression for new collections. An
// absent block leaves the choice to the server's default.
type WeaviateCompressionConfig struct {
	Type          string `json:"type"`                     // "none", "rq", "pq", "bq" or "sq"
	Bits          int    `json:"bits,omitempty"`           // RQ bits per dimension
	RescoreLimit  int    `json:"rescore_limit,omitempty"`  // RQ, BQ, SQ
	TrainingLimit int    `json:"training_limit,omitempty"` // PQ, SQ
	Segments      int    `json:"segments,omitempty"`       // PQ
	Centroids     int    `json:"centroids,omitempty"`      // PQ
}

// Redacted returns a copy safe to show: credentials are redacted, the host
// only when it comes from a secret reference, and nothing aliases c.
func (c WeaviateConfig) Redacted() WeaviateConfig {
	out := c
	out.Host = c.Host.RedactedIfSecret()
	out.APIKey = c.APIKey.Redacted()
	if c.GrpcConfig != nil {
		grpc := *c.GrpcConfig
		grpc.Host = c.GrpcConfig.Host.RedactedIfSecret()
		out.GrpcConfig = &grpc
	}
	if c.Auth != nil {
		auth := *c.Auth
		auth.BearerToken = c.Auth.BearerToken.Redacted()
		auth.ClientSecret = c.Auth.ClientSecret.Redacted()
		auth.Username = c.Auth.Username.RedactedIfSecret()
		auth.Password = c.Auth.Password.FullyRedacted()
		auth.Scopes = slices.Clone(c.Auth.Scopes)
		out.Auth = &auth
	}
	if c.Headers != nil {
		// Header values often carry credentials (provider keys for modules).
		out.Headers = make(map[string]string, len(c.Headers))
		for key := range c.Headers {
			out.Headers[key] = "<REDACTED>"
		}
	}
	if c.VectorIndex != nil {
		index := *c.VectorIndex
		out.VectorIndex = &index
	}
	if c.Compression != nil {
		comp := *c.Compression
		out.Compression = &comp
	}
	return out
}

// WeaviateStore represents the Weaviate vector store.
type WeaviateStore struct {
	client      *weaviate.Client
	config      *WeaviateConfig
	vectorIndex collections.VectorConfig
	logger      schemas.Logger
	closeOnce   sync.Once
}

// Ping checks if the Weaviate server is ready.
func (s *WeaviateStore) Ping(ctx context.Context) error {
	ready, err := s.client.IsReady(ctx)
	if err != nil {
		return err
	}
	if !ready {
		return fmt.Errorf("weaviate is not ready")
	}
	return nil
}

// Add stores an object (with or without embedding), replacing any object
// already stored under the same id. Weaviate's batch insert overwrites by id,
// so this is one round trip whether or not the id exists.
func (s *WeaviateStore) Add(ctx context.Context, className string, id string, embedding []float32, metadata map[string]interface{}) error {
	if strings.TrimSpace(id) == "" {
		return fmt.Errorf("id is required")
	}
	objectID, err := uuid.Parse(id)
	if err != nil {
		return fmt.Errorf("weaviate ids must be UUIDs: %q: %w", id, err)
	}

	obj := &data.Object{
		UUID:       &objectID,
		Properties: weaviateWriteProperties(metadata),
	}
	if len(embedding) > 0 {
		obj.Vectors = []types.Vector{{Name: weaviateVectorName, Single: embedding}}
	}

	_, err = s.client.Collections.Use(className).Data.Insert(ctx, obj)
	var insertErr data.InsertError
	if errors.As(err, &insertErr) {
		return fmt.Errorf("failed to add object %s: %s", id, insertErr.Errors[0])
	}
	return err
}

// weaviateWriteProperties copies metadata for an insert. The client removes
// the keys it encodes from the map it is given, so the caller's map is never
// passed, and a []interface{} of strings becomes []string, which the client
// sends as a text array instead of a generic list.
func weaviateWriteProperties(metadata map[string]interface{}) map[string]any {
	if len(metadata) == 0 {
		return nil
	}
	props := make(map[string]any, len(metadata))
	for key, value := range metadata {
		if list, ok := value.([]interface{}); ok {
			if strs, ok := stringSlice(list); ok {
				props[key] = strs
				continue
			}
		}
		props[key] = value
	}
	return props
}

// stringSlice returns list as []string when every element is a string.
func stringSlice(list []interface{}) ([]string, bool) {
	strs := make([]string, len(list))
	for i, item := range list {
		s, ok := item.(string)
		if !ok {
			return nil, false
		}
		strs[i] = s
	}
	return strs, true
}

// weaviateReadProperties returns the properties gRPC decoded in the shapes the
// REST and GraphQL reads returned: numbers as float64 and arrays as
// []interface{}, so callers see the same values on every Weaviate version.
func weaviateReadProperties(props map[string]any) map[string]interface{} {
	if props == nil {
		return map[string]interface{}{}
	}
	for key, value := range props {
		switch v := value.(type) {
		case int64:
			props[key] = float64(v)
		case []string:
			props[key] = toInterfaceSlice(v)
		case []int64:
			props[key] = toFloatInterfaceSlice(v)
		case []float64:
			props[key] = toInterfaceSlice(v)
		case []bool:
			props[key] = toInterfaceSlice(v)
		}
	}
	return props
}

// cloneWeaviateProperties deep-copies read properties: maps and slices are
// copied at every level, so a change to the copy, an element of an array
// property included, never reaches the original.
func cloneWeaviateProperties(props map[string]interface{}) map[string]interface{} {
	out := make(map[string]interface{}, len(props))
	for key, value := range props {
		out[key] = cloneWeaviateValue(value)
	}
	return out
}

func cloneWeaviateValue(value interface{}) interface{} {
	switch v := value.(type) {
	case map[string]interface{}:
		return cloneWeaviateProperties(v)
	case []interface{}:
		out := make([]interface{}, len(v))
		for i, item := range v {
			out[i] = cloneWeaviateValue(item)
		}
		return out
	case []map[string]interface{}:
		out := make([]map[string]interface{}, len(v))
		for i, item := range v {
			out[i] = cloneWeaviateProperties(item)
		}
		return out
	default:
		// Any other slice (bytes, dates, uuids, geo points) holds values, so
		// a shallow copy of its elements is enough.
		if rv := reflect.ValueOf(value); rv.Kind() == reflect.Slice && !rv.IsNil() {
			cp := reflect.MakeSlice(rv.Type(), rv.Len(), rv.Len())
			reflect.Copy(cp, rv)
			return cp.Interface()
		}
		return value
	}
}

func toInterfaceSlice[T any](values []T) []interface{} {
	out := make([]interface{}, len(values))
	for i, v := range values {
		out[i] = v
	}
	return out
}

func toFloatInterfaceSlice(values []int64) []interface{} {
	out := make([]interface{}, len(values))
	for i, v := range values {
		out[i] = float64(v)
	}
	return out
}

// GetChunk returns the properties of a single object.
func (s *WeaviateStore) GetChunk(ctx context.Context, className string, id string) (SearchResult, error) {
	objectID, err := uuid.Parse(id)
	if err != nil {
		// A string that is not a UUID cannot name a Weaviate object.
		return SearchResult{}, fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	res, err := s.client.Collections.Use(className).Query.OverAll(ctx, query.OverAll{
		Filter: filter.Cond{Target: filter.UUID, Operator: filter.Equal, Value: objectID},
		Limit:  1,
	})
	if err != nil {
		return SearchResult{}, s.readError(ctx, className, err)
	}
	if len(res.Objects) == 0 {
		return SearchResult{}, fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	return SearchResult{
		ID:         id,
		Properties: weaviateReadProperties(res.Objects[0].Properties),
	}, nil
}

// GetChunks returns the objects with the given ids. Ids with no object are
// left out, as on the other backends. The ids are read in batches of
// weaviateGetChunksBatch, and each batch comes back as one gRPC message, which
// the server caps (GRPC_MAX_MESSAGE_SIZE, 100 MB by default): a batch whose
// objects do not fit is read again in halves, down to one id per read. A
// single object over the cap cannot be read.
func (s *WeaviateStore) GetChunks(ctx context.Context, className string, ids []string) ([]SearchResult, error) {
	// Requested ids, in the caller's order and with repeats; each distinct id
	// is read once.
	requested := make([]uuid.UUID, 0, len(ids))
	unique := make([]uuid.UUID, 0, len(ids))
	seen := make(map[uuid.UUID]struct{}, len(ids))
	for _, id := range ids {
		objectID, err := uuid.Parse(id)
		if err != nil {
			continue
		}
		requested = append(requested, objectID)
		if _, ok := seen[objectID]; !ok {
			seen[objectID] = struct{}{}
			unique = append(unique, objectID)
		}
	}
	if len(unique) == 0 {
		return []SearchResult{}, nil
	}

	handle := s.client.Collections.Use(className)
	byID := make(map[uuid.UUID]map[string]any, len(unique))
	for start := 0; start < len(unique); start += weaviateGetChunksBatch {
		batch := unique[start:min(start+weaviateGetChunksBatch, len(unique))]
		err := weaviateReadInHalves(batch, func(ids []uuid.UUID) error {
			res, err := handle.Query.OverAll(ctx, query.OverAll{
				Filter: filter.Cond{Target: filter.UUID, Operator: filter.ContainsAny, Value: ids},
				Limit:  len(ids),
			})
			if err != nil {
				return err
			}
			for _, obj := range res.Objects {
				byID[obj.UUID] = weaviateReadProperties(obj.Properties)
			}
			return nil
		})
		if err != nil {
			return nil, s.readError(ctx, className, err)
		}
	}

	// Keep the caller's order, which the filtered read does not preserve.
	// A repeated id gets its own copy of the properties.
	out := make([]SearchResult, 0, len(requested))
	returned := make(map[uuid.UUID]struct{}, len(byID))
	for _, objectID := range requested {
		props, ok := byID[objectID]
		if !ok {
			continue
		}
		if _, again := returned[objectID]; again {
			props = cloneWeaviateProperties(props)
		}
		returned[objectID] = struct{}{}
		out = append(out, SearchResult{ID: objectID.String(), Properties: props})
	}
	return out, nil
}

// weaviateReadInHalves reads ids with read. A read the server refuses with
// ResourceExhausted, as it does a reply over its gRPC message size, is made
// again as two reads of half the ids each, until a read holds one id; that
// read's error, like any other error, is returned.
func weaviateReadInHalves(ids []uuid.UUID, read func(ids []uuid.UUID) error) error {
	err := read(ids)
	if err == nil || len(ids) < 2 || status.Code(err) != codes.ResourceExhausted {
		return err
	}
	half := len(ids) / 2
	if err := weaviateReadInHalves(ids[:half], read); err != nil {
		return err
	}
	return weaviateReadInHalves(ids[half:], read)
}

// readError maps a read's error. Weaviate answers a read of a collection that
// does not exist (never created, or dropped) with a generic gRPC error, so on
// that path the collection is looked up: a missing one is ErrNotFound, as on
// Chromem, which callers treat as nothing stored yet. Successful reads pay
// nothing for it.
func (s *WeaviateStore) readError(ctx context.Context, className string, err error) error {
	exists, checkErr := s.client.Collections.Exists(ctx, className)
	if checkErr == nil && !exists {
		return fmt.Errorf("%w: class %s: %v", ErrNotFound, className, err)
	}
	return err
}

// returnProperties is the property projection for a read. An empty selection
// returns no properties, as the GraphQL reads did, rather than all of them.
func returnProperties(selectFields []string) []string {
	if selectFields == nil {
		return []string{}
	}
	return selectFields
}

// objectVector returns the store's vector from a read that asked for vectors.
func objectVector(vectors types.Vectors) []float32 {
	if v, ok := vectors[weaviateVectorName]; ok {
		return v.Single
	}
	if len(vectors) == 1 {
		for _, v := range vectors {
			return v.Single
		}
	}
	return nil
}

// GetAll with filtering + pagination
func (s *WeaviateStore) GetAll(ctx context.Context, className string, queries []Query, selectFields []string, cursor *string, limit int64) ([]SearchResult, *string, error) {
	where, err := buildWeaviateFilter(queries)
	if err != nil {
		return nil, nil, err
	}

	includeVectors := IncludeVectorsRequested(ctx)
	req := query.OverAll{
		Limit:            int(limit),
		ReturnProperties: returnProperties(selectFields),
	}
	if includeVectors {
		req.ReturnVectors = []string{}
	}

	// Weaviate's cursor walks a whole class and refuses a filter beside it, so
	// a filtered read pages by offset instead and its cursor says so. An offset
	// read cannot go past QUERY_MAXIMUM_RESULTS, 10,000 by default: a filter
	// that selects more than that has to be narrowed by the caller.
	offset := 0
	if where != nil {
		req.Filter = where
		if cursor != nil && *cursor != "" {
			if _, err := fmt.Sscanf(*cursor, weaviateOffsetCursorPrefix+"%d", &offset); err != nil || offset < 0 {
				return nil, nil, fmt.Errorf("%w: invalid cursor %q for a filtered read", ErrQuerySyntax, *cursor)
			}
			req.Offset = offset
		}
	} else if cursor != nil && *cursor != "" {
		after, err := uuid.Parse(*cursor)
		if err != nil {
			return nil, nil, fmt.Errorf("%w: invalid cursor %q", ErrQuerySyntax, *cursor)
		}
		req.After = after
	}

	res, err := s.client.Collections.Use(className).Query.OverAll(ctx, req)
	if err != nil {
		return nil, nil, s.readError(ctx, className, err)
	}

	results := make([]SearchResult, 0, len(res.Objects))
	var nextCursor *string
	for _, obj := range res.Objects {
		id := obj.UUID.String()
		result := SearchResult{ID: id, Properties: weaviateReadProperties(obj.Properties)}
		if includeVectors {
			result.Vector = objectVector(obj.Vectors)
		}
		results = append(results, result)
		nextCursor = &id
	}

	if where != nil {
		nextCursor = nil
		if limit > 0 && int64(len(results)) >= limit {
			next := fmt.Sprintf("%s%d", weaviateOffsetCursorPrefix, offset+len(results))
			nextCursor = &next
		}
	}
	return results, nextCursor, nil
}

// weaviateOffsetCursorPrefix marks the cursor of a filtered read, which is an
// offset, so it is never mistaken for the object id an unfiltered one carries.
const weaviateOffsetCursorPrefix = "offset:"

// FiltersVectorReadsOnServer reports that a filtered read is served by the
// class's own indexes.
func (s *WeaviateStore) FiltersVectorReadsOnServer() bool { return true }

// GetNearest with explicit filters only
func (s *WeaviateStore) GetNearest(
	ctx context.Context,
	className string,
	vector []float32,
	queries []Query,
	selectFields []string,
	threshold float64,
	limit int64,
) ([]SearchResult, error) {
	where, err := buildWeaviateFilter(queries)
	if err != nil {
		return nil, err
	}

	// threshold and the returned score are cosine similarity, the scale every store uses. Collections
	// use cosine distance, which is 1 - cosine similarity. Its certainty is (1 + cosine) / 2, so
	// filtering by certainty would admit cosine 0.6 under a 0.8 threshold.
	req := query.NearVector{
		Target:           types.Vector{Single: vector},
		Similarity:       query.Distance(1 - threshold),
		Limit:            int(limit),
		ReturnProperties: returnProperties(selectFields),
		ReturnMetadata:   query.ReturnMetadata{Distance: true},
	}
	if where != nil {
		req.Filter = where
	}

	res, err := s.client.Collections.Use(className).Query.NearVector(ctx, req)
	if err != nil {
		return nil, s.readError(ctx, className, err)
	}

	results := make([]SearchResult, 0, len(res.Objects))
	for _, obj := range res.Objects {
		// Score is cosine similarity, 1 - cosine distance; 0 if the distance is missing.
		var score float64
		if d := obj.Metadata.Distance; d != nil {
			score = 1 - float64(*d)
		}
		results = append(results, SearchResult{
			ID:         obj.UUID.String(),
			Score:      &score,
			Properties: weaviateReadProperties(obj.Properties),
		})
	}
	return results, nil
}

// isWeaviateNotFound reports whether err is Weaviate's 404 for an object or
// collection that does not exist.
func isWeaviateNotFound(err error) bool {
	var httpErr *weaviate.HTTPError
	return errors.As(err, &httpErr) && httpErr.Code == http.StatusNotFound
}

// Delete removes one object. Deleting one that is not there is not an error,
// as on the other backends: Weaviate answers 404, and a caller clearing out
// an id it may never have written has nothing to act on.
func (s *WeaviateStore) Delete(ctx context.Context, className string, id string) error {
	objectID, err := uuid.Parse(id)
	if err != nil {
		return nil // A string that is not a UUID names no object.
	}
	err = s.client.Collections.Use(className).Data.Delete(ctx, objectID)
	if isWeaviateNotFound(err) {
		return nil
	}
	return err
}

// DeleteAll removes every object matching queries and reports the objects it
// failed to delete. Weaviate refuses a delete without a filter, so queries is required.
func (s *WeaviateStore) DeleteAll(ctx context.Context, className string, queries []Query) ([]DeleteResult, error) {
	where, err := buildWeaviateFilter(queries)
	if err != nil {
		return nil, err
	}
	if where == nil {
		return nil, fmt.Errorf("%w: weaviate deletes require at least one query", ErrQuerySyntax)
	}

	// Check if class exists first: a delete in a missing class is an error, not nothing to do.
	exists, err := s.client.Collections.Exists(ctx, className)
	if err != nil {
		return nil, fmt.Errorf("failed to check class existence: %w", err)
	}
	if !exists {
		return []DeleteResult{}, nil
	}

	handle := s.client.Collections.Use(className)
	return weaviateDeleteUntilDone(ctx, func(ctx context.Context) (int64, map[uuid.UUID]error, error) {
		res, err := handle.Data.DeleteSelected(ctx, data.DeleteSelected{Filter: where, Verbose: true})
		var deleteErr data.DeleteError
		if errors.As(err, &deleteErr) {
			err = nil
		} else if err != nil {
			return 0, nil, err
		}
		if res == nil {
			return 0, deleteErr.Errors, nil
		}
		return res.Matches, deleteErr.Errors, nil
	})
}

// weaviateDeleteRound runs one filtered delete and returns the reply's match
// count and the objects it failed to delete.
type weaviateDeleteRound func(ctx context.Context) (matches int64, failed map[uuid.UUID]error, err error)

// weaviateDeleteUntilDone repeats a filtered delete until it is done and
// reports each object that failed, once, with its last error. One delete
// removes at most QUERY_MAXIMUM_RESULTS objects (limit); its match count is
// exact up to limit and limit+1 above it. Objects that fail match again in the
// next round, so the loop goes on only while a round removes something:
//   - matches <= failed: the round removed nothing and was not capped; done.
//   - matches == 1 and nothing failed: a capped round reports at least two
//     matches, so the count is exact and the one match is gone; done.
//   - matches == failed+1: either an uncapped round that removed one object
//     (the next round then has matches == failed and ends), or a capped round
//     that removed nothing, which leaves the same objects for the next round.
//     A second such round with the same match count is the capped case: done.
//   - otherwise the round removed at least one object; delete again.
func weaviateDeleteUntilDone(ctx context.Context, round weaviateDeleteRound) ([]DeleteResult, error) {
	failures := map[uuid.UUID]string{}
	prevMatches := int64(-1)
	for {
		matches, failedIDs, err := round(ctx)
		if err != nil {
			return weaviateDeleteFailures(failures), err
		}
		for id, failure := range failedIDs {
			failures[id] = failure.Error()
		}
		failed := int64(len(failedIDs))
		if matches <= failed || (matches == 1 && failed == 0) {
			return weaviateDeleteFailures(failures), nil
		}
		if matches == failed+1 {
			if matches == prevMatches {
				return weaviateDeleteFailures(failures), nil
			}
			prevMatches = matches
		} else {
			prevMatches = -1
		}
		if err := ctx.Err(); err != nil {
			return weaviateDeleteFailures(failures), err
		}
	}
}

// weaviateDeleteFailures lists the ids a delete could not remove, in id order.
func weaviateDeleteFailures(failures map[uuid.UUID]string) []DeleteResult {
	results := make([]DeleteResult, 0, len(failures))
	for id, msg := range failures {
		results = append(results, DeleteResult{ID: id.String(), Status: DeleteStatusError, Error: msg})
	}
	sort.Slice(results, func(i, j int) bool { return results[i].ID < results[j].ID })
	return results
}

// Close closes the client, as the other stores close theirs: its callers own
// the store. Closing again does nothing.
func (s *WeaviateStore) Close(ctx context.Context, className string) error {
	var err error
	s.closeOnce.Do(func() { err = s.client.Close() })
	return err
}

// RequiresVectors returns true because Weaviate's HNSW index
// requires vectors for proper object indexing and retrieval.
func (s *WeaviateStore) RequiresVectors() bool {
	return true
}

// newWeaviateStore creates a new Weaviate vector store.
func newWeaviateStore(ctx context.Context, config *WeaviateConfig, logger schemas.Logger) (*WeaviateStore, error) {
	vectorConfig, err := weaviateVectorConfig(config)
	if err != nil {
		return nil, err
	}

	// Building the client reads the server's metadata (and fetches a first
	// token for OIDC); gRPC connects on the first call, which
	// checkWeaviateGRPC makes before the store is returned.
	startupTimeout := weaviateDefaultStartupTimeout
	if config.Timeout > 0 {
		startupTimeout = time.Duration(config.Timeout)
	}
	startupCtx, cancel := context.WithTimeout(ctx, startupTimeout)
	defer cancel()

	endpoint, opts, err := weaviateClientOptions(startupCtx, config, weaviateRuntimeVersion(ctx), startupTimeout, logger)
	if err != nil {
		return nil, err
	}

	var client *weaviate.Client
	if config.Cloud {
		// The client's Weaviate Cloud constructor sets https, port 443 and the
		// cluster's "grpc-<host>" endpoint; the options add auth (an api_key
		// or the auth block), headers and the timeout.
		client, err = weaviate.NewWeaviateCloud(startupCtx, endpoint.httpHost, secretValue(config.APIKey), opts...)
	} else {
		client, err = weaviate.NewClient(startupCtx, append(endpoint.options(), opts...)...)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to connect to weaviate: %w", err)
	}
	meta, err := client.Metadata(startupCtx)
	if err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("failed to read weaviate metadata: %w", err)
	}
	if err := checkWeaviateServerVersion(meta.Version); err != nil {
		_ = client.Close()
		return nil, err
	}
	if err := checkWeaviateGRPC(startupCtx, client); err != nil {
		_ = client.Close()
		return nil, err
	}

	return &WeaviateStore{
		client:      client,
		config:      config,
		vectorIndex: vectorConfig,
		logger:      logger,
	}, nil
}

// checkWeaviateGRPC makes one gRPC read, so an endpoint that is wrong or
// unreachable fails startup instead of every later read and write. The
// metadata read is REST and does not show it. The read names a collection
// that need not exist: an answer from Weaviate, an error included, passes.
// No connection, no answer within the startup timeout, or an endpoint that
// does not serve Weaviate's gRPC API fails.
func checkWeaviateGRPC(ctx context.Context, client *weaviate.Client) error {
	_, err := client.Collections.Use(weaviateGRPCProbeClass).Query.OverAll(ctx, query.OverAll{
		Limit:            1,
		ReturnProperties: []string{},
	})
	if err == nil {
		return nil
	}
	switch status.Code(err) {
	case codes.Unavailable, codes.DeadlineExceeded, codes.Canceled, codes.Unimplemented:
		return fmt.Errorf("failed to reach weaviate over gRPC (check grpc_config and that the gRPC port is open): %w", err)
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return fmt.Errorf("failed to reach weaviate over gRPC (check grpc_config and that the gRPC port is open): %w", err)
	}
	return nil
}

// checkWeaviateServerVersion refuses servers that send some object ids over
// gRPC without their leading zero bytes, which the client cannot read:
// releases before 1.37.15, and 1.38 before 1.38.8. A version it cannot parse
// is accepted.
func checkWeaviateServerVersion(version string) error {
	major, minor, patch, ok := parseWeaviateVersion(version)
	if !ok {
		return nil
	}
	tooOld := major < 1 ||
		(major == 1 && minor < 37) ||
		(major == 1 && minor == 37 && patch < 15) ||
		(major == 1 && minor == 38 && patch < 8)
	if tooOld {
		return fmt.Errorf("weaviate %s is not supported: Bifrost needs 1.38.8 or later (or 1.37.15 or later on 1.37)", version)
	}
	return nil
}

// parseWeaviateVersion reads "major.minor.patch" from a version such as
// "1.41.1" or "v1.38.8-rc.0".
func parseWeaviateVersion(version string) (int, int, int, bool) {
	version = strings.TrimPrefix(strings.TrimSpace(version), "v")
	if i := strings.IndexAny(version, "-+"); i >= 0 {
		version = version[:i]
	}
	parts := strings.Split(version, ".")
	if len(parts) != 3 {
		return 0, 0, 0, false
	}
	nums := [3]int{}
	for i, part := range parts {
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 {
			return 0, 0, 0, false
		}
		nums[i] = n
	}
	return nums[0], nums[1], nums[2], true
}

// weaviateEndpoint is where the client connects.
type weaviateEndpoint struct {
	scheme, httpHost, httpPort, grpcHost, grpcPort string
}

// options returns the client options that set the endpoint.
func (e weaviateEndpoint) options() []weaviate.Option {
	return []weaviate.Option{
		weaviate.WithScheme(e.scheme),
		weaviate.WithHTTPHost(bracketIPv6(e.httpHost)),
		weaviate.WithHTTPPort(e.httpPort),
		weaviate.WithGRPCHost(bracketIPv6(e.grpcHost)),
		weaviate.WithGRPCPort(e.grpcPort),
	}
}

// weaviateClientOptions resolves the endpoint and returns the client options
// other than the endpoint ones (headers, auth, timeout), refusing a config the
// client cannot honour.
func weaviateClientOptions(ctx context.Context, config *WeaviateConfig, runtimeVersion string, tokenTimeout time.Duration, logger schemas.Logger) (weaviateEndpoint, []weaviate.Option, error) {
	endpoint, err := resolveWeaviateEndpoint(config, logger)
	if err != nil {
		return endpoint, nil, err
	}
	httpHost, httpPort, scheme := endpoint.httpHost, endpoint.httpPort, endpoint.scheme
	var opts []weaviate.Option

	// The client sends these headers on every REST request and as gRPC metadata.
	header := weaviateClientHeaders(config.Headers, runtimeVersion)
	opts = append(opts, weaviate.WithHeader(header))

	authOpt, err := weaviateAuthOption(ctx, config, weaviateOIDCEndpoint{
		restURL: fmt.Sprintf("%s://%s/v1", scheme, net.JoinHostPort(httpHost, httpPort)),
		header:  header,
		timeout: tokenTimeout,
	})
	if err != nil {
		return endpoint, nil, err
	}
	if authOpt != nil {
		opts = append(opts, authOpt)
	}

	// A zero timeout would give every call an expired deadline, so it is
	// passed only when set; otherwise the client's defaults apply.
	if config.Timeout < 0 {
		return endpoint, nil, fmt.Errorf("weaviate timeout must not be negative")
	}
	if config.Timeout > 0 {
		opts = append(opts, weaviate.WithTimeout(time.Duration(config.Timeout)))
	}
	return endpoint, opts, nil
}

// resolveWeaviateEndpoint returns the REST and gRPC endpoint for the config.
func resolveWeaviateEndpoint(config *WeaviateConfig, logger schemas.Logger) (weaviateEndpoint, error) {
	if config.Host == nil || strings.TrimSpace(config.Host.GetValue()) == "" {
		return weaviateEndpoint{}, fmt.Errorf("weaviate host is required")
	}
	if config.Cloud {
		return weaviateCloudEndpoint(config)
	}
	if config.Scheme == "" {
		return weaviateEndpoint{}, fmt.Errorf("weaviate scheme is required (or set cloud for a Weaviate Cloud cluster)")
	}
	scheme := strings.ToLower(config.Scheme)
	if scheme != "http" && scheme != "https" {
		return weaviateEndpoint{}, fmt.Errorf("weaviate scheme must be http or https, got %q", config.Scheme)
	}
	secure := scheme == "https"

	httpHost, httpPort, err := splitWeaviateHost(config.Host.GetValue(), secure)
	if err != nil {
		return weaviateEndpoint{}, fmt.Errorf("invalid weaviate host: %w", err)
	}
	grpcHost, grpcPort, err := weaviateGRPCEndpoint(config, httpHost, secure, logger)
	if err != nil {
		return weaviateEndpoint{}, err
	}
	return weaviateEndpoint{scheme: scheme, httpHost: httpHost, httpPort: httpPort, grpcHost: grpcHost, grpcPort: grpcPort}, nil
}

// weaviateCloudEndpoint reads a Weaviate Cloud cluster's REST endpoint, as the
// console shows it ("https://<cluster>.weaviate.cloud") or as a bare host. The
// cluster serves REST and gRPC ("grpc-<host>") on 443 over TLS, so the scheme
// can only be https and grpc_config does not apply. Cloud clusters need
// credentials: an api_key or the auth block.
func weaviateCloudEndpoint(config *WeaviateConfig) (weaviateEndpoint, error) {
	if config.Scheme != "" && !strings.EqualFold(config.Scheme, "https") {
		return weaviateEndpoint{}, fmt.Errorf("weaviate cloud uses https, got scheme %q", config.Scheme)
	}
	if config.GrpcConfig != nil {
		return weaviateEndpoint{}, fmt.Errorf("weaviate cloud derives the gRPC endpoint from the host: remove grpc_config")
	}
	if secretValue(config.APIKey) == "" && config.Auth == nil {
		return weaviateEndpoint{}, fmt.Errorf("weaviate cloud needs an api_key or the auth block")
	}

	// The host is a secret value and may carry credentials, so no error
	// below quotes any part of it.
	host := strings.TrimSpace(config.Host.GetValue())
	if scheme, rest, ok := strings.Cut(host, "://"); ok {
		if !strings.EqualFold(scheme, "https") {
			return weaviateEndpoint{}, fmt.Errorf("weaviate cloud host must be an https URL")
		}
		host = rest
	}
	host, _, _ = strings.Cut(host, "/")
	if strings.Contains(host, "@") {
		return weaviateEndpoint{}, fmt.Errorf("invalid weaviate cloud host: credentials in the URL are not allowed, use api_key or auth")
	}
	if h, port, err := net.SplitHostPort(host); err == nil {
		if port != "443" {
			return weaviateEndpoint{}, fmt.Errorf("weaviate cloud serves on port 443: remove the port or set 443")
		}
		host = h
	}
	if host == "" || strings.ContainsAny(host, " ?#:") {
		return weaviateEndpoint{}, fmt.Errorf("invalid weaviate cloud host: expected https://<cluster> or <cluster>")
	}
	return weaviateEndpoint{scheme: "https", httpHost: host, httpPort: "443", grpcHost: "grpc-" + host, grpcPort: "443"}, nil
}

// weaviateIntegrationHeader tells the Weaviate server which integration sent a request.
const weaviateIntegrationHeader = "X-Weaviate-Client-Integration"

// weaviateRuntimeVersion returns the build version the server puts on the
// bootstrap context, without a leading "v", or "unknown" when it is absent.
func weaviateRuntimeVersion(ctx context.Context) string {
	if ctx != nil {
		if v, ok := ctx.Value(schemas.BifrostContextKeyRuntimeVersion).(string); ok {
			if v = strings.TrimPrefix(strings.TrimSpace(v), "v"); v != "" {
				return v
			}
		}
	}
	return "unknown"
}

// weaviateClientHeaders returns a new header holding the configured headers
// and X-Weaviate-Client-Integration: bifrost/<version>. A configured header of
// that name, in any case, is kept as given. The configured map is not modified.
func weaviateClientHeaders(configured map[string]string, runtimeVersion string) http.Header {
	header := make(http.Header, len(configured)+1)
	for key, value := range configured {
		header.Set(key, value)
	}
	if header.Get(weaviateIntegrationHeader) == "" {
		header.Set(weaviateIntegrationHeader, "bifrost/"+runtimeVersion)
	}
	return header
}

// bracketIPv6 brackets an IPv6 literal: the client joins host and port as
// "host:port", which needs "[::1]:8080" for an IPv6 address.
func bracketIPv6(host string) string {
	if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
		return "[" + host + "]"
	}
	return host
}

// splitWeaviateHost splits "host:port"; a host without a port uses the
// scheme's default port. The host is a secret value, so no error quotes it.
func splitWeaviateHost(hostport string, secure bool) (string, string, error) {
	hostport = strings.TrimSpace(hostport)
	if strings.Contains(hostport, "@") {
		return "", "", fmt.Errorf("credentials in the host are not allowed")
	}
	defaultPort := "80"
	if secure {
		defaultPort = "443"
	}
	if !strings.Contains(hostport, ":") || (strings.HasPrefix(hostport, "[") && strings.HasSuffix(hostport, "]")) {
		return strings.Trim(hostport, "[]"), defaultPort, nil
	}
	host, port, err := net.SplitHostPort(hostport)
	if err != nil {
		return "", "", fmt.Errorf("expected host or host:port")
	}
	if host == "" {
		return "", "", fmt.Errorf("missing host")
	}
	if _, err := strconv.ParseUint(port, 10, 16); err != nil {
		return "", "", fmt.Errorf("invalid port")
	}
	return host, port, nil
}

// weaviateGRPCEndpoint returns the gRPC host and port: grpc_config's host when
// it names one, otherwise "grpc-<host>:443" for Weaviate Cloud and the REST
// host on 50051 for any other server. gRPC uses TLS exactly when the scheme is
// https: secured true over an http scheme is refused, and secured false (or
// unset) over https still uses TLS.
func weaviateGRPCEndpoint(config *WeaviateConfig, httpHost string, secure bool, logger schemas.Logger) (string, string, error) {
	if grpc := config.GrpcConfig; grpc != nil {
		if grpc.Secured && !secure {
			return "", "", fmt.Errorf("weaviate grpc_config.secured requires scheme https: gRPC uses TLS exactly when the scheme is https")
		}
		if grpc.Host != nil && strings.TrimSpace(grpc.Host.GetValue()) != "" {
			host, port, err := splitWeaviateHost(grpc.Host.GetValue(), secure)
			if err != nil {
				return "", "", fmt.Errorf("invalid weaviate grpc host: %w", err)
			}
			return host, port, nil
		}
	}
	if isWeaviateCloudHost(httpHost) {
		if strings.HasPrefix(httpHost, "grpc-") {
			return httpHost, "443", nil
		}
		return "grpc-" + httpHost, "443", nil
	}
	return httpHost, weaviateDefaultGRPCPort, nil
}

// isWeaviateCloudHost reports whether host is a Weaviate Cloud cluster.
func isWeaviateCloudHost(host string) bool {
	host = strings.ToLower(host)
	for _, domain := range weaviateCloudDomains {
		if host == domain || strings.HasSuffix(host, "."+domain) {
			return true
		}
	}
	return false
}

// weaviateOIDCEndpoint is what an OIDC grant needs to find the server's token
// endpoint: the REST base URL, the headers sent with every request, and the
// timeout each token request gets.
type weaviateOIDCEndpoint struct {
	restURL string
	header  http.Header
	timeout time.Duration
}

// weaviateAuthOption returns the client's authentication: an API key, a
// static bearer token, or an OIDC grant (client credentials, or username and
// password). An empty config is anonymous and returns nil.
func weaviateAuthOption(ctx context.Context, config *WeaviateConfig, oidc weaviateOIDCEndpoint) (weaviate.Option, error) {
	apiKey := secretValue(config.APIKey)
	a := config.Auth
	if a == nil {
		if apiKey != "" {
			return weaviate.WithAPIKey(apiKey), nil
		}
		return nil, nil
	}

	bearer := secretValue(a.BearerToken)
	clientSecret := secretValue(a.ClientSecret)
	username := secretValue(a.Username)
	// The password is used exactly as resolved; only the presence check trims it.
	password := ""
	if a.Password != nil {
		password = a.Password.GetValue()
	}
	hasPassword := strings.TrimSpace(password) != ""

	if apiKey != "" && (bearer != "" || clientSecret != "" || username != "" || hasPassword) {
		return nil, fmt.Errorf("weaviate api_key and auth are exclusive: set one")
	}
	switch {
	case bearer != "":
		if clientSecret != "" || username != "" || hasPassword {
			return nil, fmt.Errorf("weaviate auth.bearer_token cannot be combined with OIDC credentials")
		}
		return weaviate.WithTokenSource(oauth2.StaticTokenSource(&oauth2.Token{AccessToken: bearer, TokenType: "Bearer"})), nil
	case username != "" || hasPassword:
		if username == "" || !hasPassword {
			return nil, fmt.Errorf("weaviate auth.username and auth.password must be set together")
		}
		src, err := weaviateOIDCTokenSource(ctx, oidc, clientSecret, a.Scopes, username, password)
		if err != nil {
			return nil, err
		}
		return weaviate.WithTokenSource(src), nil
	case clientSecret != "":
		src, err := weaviateOIDCTokenSource(ctx, oidc, clientSecret, a.Scopes, "", "")
		if err != nil {
			return nil, err
		}
		return weaviate.WithTokenSource(src), nil
	case apiKey != "":
		return weaviate.WithAPIKey(apiKey), nil
	default:
		return nil, fmt.Errorf("weaviate auth needs bearer_token, client_secret, or username and password")
	}
}

// weaviateOIDCTokenSource reads the server's OIDC configuration and returns a
// token source for the client credentials grant, or for the password grant
// when username is set. Weaviate's configuration names the issuer's discovery
// document (href); the token endpoint is that document's token_endpoint, as in
// the Weaviate clients. Every request, the discovery reads, the first token
// and each refresh, goes through an HTTP client bounded by the endpoint's
// timeout. The configured headers go to Weaviate only, never to the issuer,
// and the request that carries them follows no redirect to another origin.
// Scopes follow the Weaviate clients: offline_access, the configured scopes,
// the server's scopes, and "<client id>/.default" for Microsoft Entra.
func weaviateOIDCTokenSource(ctx context.Context, oidc weaviateOIDCEndpoint, clientSecret string, scopes []string, username, password string) (oauth2.TokenSource, error) {
	httpClient := &http.Client{Timeout: oidc.timeout}

	var discovered struct {
		Href     string   `json:"href"`
		ClientID string   `json:"clientId"`
		Scopes   []string `json:"scopes"`
	}
	if err := weaviateGetJSON(ctx, httpClient, oidc.restURL+"/.well-known/openid-configuration", oidc.header, &discovered); err != nil {
		return nil, fmt.Errorf("weaviate openid configuration: %w (is OIDC enabled on the server?)", err)
	}
	if discovered.Href == "" {
		return nil, fmt.Errorf("weaviate openid configuration names no issuer discovery document (href)")
	}
	var issuer struct {
		TokenEndpoint string `json:"token_endpoint"`
	}
	if err := weaviateGetJSON(ctx, httpClient, discovered.Href, nil, &issuer); err != nil {
		return nil, fmt.Errorf("weaviate oidc issuer discovery: %w", err)
	}
	if issuer.TokenEndpoint == "" {
		return nil, fmt.Errorf("weaviate oidc issuer discovery has no token_endpoint")
	}
	tokenURL := issuer.TokenEndpoint

	allScopes := append([]string{"offline_access"}, scopes...)
	allScopes = append(allScopes, discovered.Scopes...)
	if strings.HasPrefix(discovered.Href, "https://login.microsoftonline.com") || strings.HasPrefix(tokenURL, "https://login.microsoftonline.com") {
		allScopes = append(allScopes, discovered.ClientID+"/.default")
	}

	// oauth2 makes token requests with the client found in the context.
	refreshCtx := context.WithValue(context.Background(), oauth2.HTTPClient, httpClient)
	if username == "" {
		cc := clientcredentials.Config{
			TokenURL:     tokenURL,
			ClientID:     discovered.ClientID,
			ClientSecret: clientSecret,
			Scopes:       allScopes,
			AuthStyle:    oauth2.AuthStyleInParams,
		}
		return cc.TokenSource(refreshCtx), nil
	}
	cfg := oauth2.Config{
		ClientID:     discovered.ClientID,
		ClientSecret: clientSecret,
		Endpoint:     oauth2.Endpoint{TokenURL: tokenURL},
		Scopes:       allScopes,
	}
	token, err := cfg.PasswordCredentialsToken(context.WithValue(ctx, oauth2.HTTPClient, httpClient), username, password)
	if err != nil {
		return nil, fmt.Errorf("weaviate oidc password grant: %w", err)
	}
	return cfg.TokenSource(refreshCtx, token), nil
}

// weaviateGetJSON GETs url with the given headers (nil sends none) and decodes
// a JSON body of at most 1 MiB into out. Anything but 200 is an error. A
// request with headers follows redirects within its own scheme and host only;
// a redirect elsewhere is not followed, so it ends as that HTTP status.
func weaviateGetJSON(ctx context.Context, client *http.Client, url string, header http.Header, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	if header != nil {
		req.Header = header.Clone()
		sameOrigin := *client
		sameOrigin.CheckRedirect = func(next *http.Request, via []*http.Request) error {
			if next.URL.Scheme != via[0].URL.Scheme || next.URL.Host != via[0].URL.Host {
				return http.ErrUseLastResponse
			}
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			return nil
		}
		client = &sameOrigin
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out)
}

func secretValue(v *schemas.SecretVar) string {
	if v == nil {
		return ""
	}
	return strings.TrimSpace(v.GetValue())
}

// weaviateVectorConfig builds the vector config new collections get: self
// provided vectors, cosine distance, and the configured index and compression.
func weaviateVectorConfig(config *WeaviateConfig) (collections.VectorConfig, error) {
	vc := collections.VectorConfig{Vectorizer: selfprovided.Vectorizer}

	idx := config.VectorIndex
	indexType := "hnsw"
	if idx != nil && idx.Type != "" {
		indexType = strings.ToLower(idx.Type)
	}
	switch indexType {
	case "hnsw":
		hnsw := vectorindex.HNSW{Distance: vectorindex.DistanceCosine}
		if idx != nil {
			if idx.Ef < -1 || idx.EfConstruction < 0 || idx.MaxConnections < 0 || idx.VectorCacheMaxObjects < 0 {
				return vc, fmt.Errorf("weaviate vector_index values must not be negative (ef may be -1 for dynamic)")
			}
			hnsw.Ef = idx.Ef
			hnsw.EfConstruction = idx.EfConstruction
			hnsw.MaxConnections = idx.MaxConnections
			hnsw.VectorCacheMaxObjects = idx.VectorCacheMaxObjects
		}
		vc.Index = hnsw
	case "flat":
		if idx.Ef != 0 || idx.EfConstruction != 0 || idx.MaxConnections != 0 {
			return vc, fmt.Errorf("weaviate vector_index ef, ef_construction and max_connections apply to hnsw only")
		}
		if idx.VectorCacheMaxObjects < 0 {
			return vc, fmt.Errorf("weaviate vector_index.vector_cache_max_objects must not be negative")
		}
		// Flat has no distance field of its own; the server defaults it to cosine.
		vc.Index = vectorindex.Flat{VectorCacheMaxObjects: idx.VectorCacheMaxObjects}
	default:
		return vc, fmt.Errorf("weaviate vector_index.type must be hnsw or flat, got %q", idx.Type)
	}

	c := config.Compression
	if c == nil {
		return vc, nil
	}
	if c.Bits < 0 || c.RescoreLimit < 0 || c.TrainingLimit < 0 || c.Segments < 0 || c.Centroids < 0 {
		return vc, fmt.Errorf("weaviate compression values must not be negative")
	}
	only := func(name string, allowed ...string) error {
		set := map[string]bool{
			"bits":           c.Bits != 0,
			"rescore_limit":  c.RescoreLimit != 0,
			"training_limit": c.TrainingLimit != 0,
			"segments":       c.Segments != 0,
			"centroids":      c.Centroids != 0,
		}
		for _, field := range allowed {
			delete(set, field)
		}
		for field, isSet := range set {
			if isSet {
				return fmt.Errorf("weaviate compression.%s does not apply to %s", field, name)
			}
		}
		return nil
	}
	var err error
	switch strings.ToLower(c.Type) {
	case "none":
		err = only("none")
		vc.SkipDefaultCompression = true
	case "rq":
		err = only("rq", "bits", "rescore_limit")
		vc.Compression = compression.RQ{Bits: c.Bits, RescoreLimit: c.RescoreLimit}
	case "bq":
		err = only("bq", "rescore_limit")
		vc.Compression = compression.BQ{RescoreLimit: c.RescoreLimit}
	case "sq":
		if indexType != "hnsw" {
			return vc, fmt.Errorf("weaviate compression sq requires an hnsw index")
		}
		err = only("sq", "rescore_limit", "training_limit")
		vc.Compression = compression.SQ{RescoreLimit: c.RescoreLimit, TrainingLimit: c.TrainingLimit}
	case "pq":
		if indexType != "hnsw" {
			return vc, fmt.Errorf("weaviate compression pq requires an hnsw index")
		}
		err = only("pq", "training_limit", "segments", "centroids")
		vc.Compression = compression.PQ{TrainingLimit: c.TrainingLimit, Segments: c.Segments, Centroids: c.Centroids}
	default:
		return vc, fmt.Errorf("weaviate compression.type must be none, rq, pq, bq or sq, got %q", c.Type)
	}
	return vc, err
}

// checkStoredVectorDimension refuses to reopen a class at a dimension other than the one its
// vectors already have, as every store does. Weaviate keeps no dimension on the class itself, so
// one stored vector is sampled instead. An empty class has nothing to compare and passes. A failed
// sample is logged and the check skipped, as Qdrant does when it cannot inspect a collection, so a
// transient read error never blocks startup.
func (s *WeaviateStore) checkStoredVectorDimension(ctx context.Context, className string, dimension int) error {
	if dimension <= 0 {
		return nil
	}
	res, err := s.client.Collections.Use(className).Query.OverAll(ctx, query.OverAll{
		Limit:            1,
		ReturnProperties: []string{},
		ReturnVectors:    []string{},
	})
	if err != nil {
		s.logger.Warn(fmt.Sprintf("could not sample class %q for dimension validation (check skipped): %v", className, err))
		return nil
	}
	if len(res.Objects) == 0 {
		return nil
	}
	vector := objectVector(res.Objects[0].Vectors)
	if len(vector) == 0 {
		return nil
	}
	if existing := len(vector); existing != dimension {
		return dimensionMismatchError(className, existing, dimension, "class")
	}
	return nil
}

func (s *WeaviateStore) CreateNamespace(ctx context.Context, className string, dimension int, properties map[string]VectorStoreProperties) error {
	// Reject names Weaviate would silently auto-capitalize: writes via REST
	// route fine, but reads are case-strict and break.
	if err := validateClassName(className); err != nil {
		return err
	}

	exists, err := s.client.Collections.Exists(ctx, className)
	if err != nil {
		return fmt.Errorf("failed to check class existence: %w", err)
	}
	if exists {
		return s.checkStoredVectorDimension(ctx, className, dimension)
	}

	names := make([]string, 0, len(properties))
	for name := range properties {
		names = append(names, name)
	}
	sort.Strings(names)

	weaviateProperties := make([]collections.Property, 0, len(properties))
	for _, name := range names {
		prop := properties[name]
		p := collections.Property{Name: name, Description: prop.Description}
		switch prop.DataType {
		case VectorStorePropertyTypeString:
			// Field tokenization keeps Equal an exact match on the whole value.
			p.DataType, p.Tokenization = collections.DataTypeText, collections.TokenizationField
		case VectorStorePropertyTypeStringArray:
			p.DataType, p.Tokenization = collections.DataTypeTextArray, collections.TokenizationField
		case VectorStorePropertyTypeInteger:
			p.DataType = collections.DataTypeInt
		case VectorStorePropertyTypeBoolean:
			p.DataType = collections.DataTypeBool
		default:
			return fmt.Errorf("unsupported property type %q for %s", prop.DataType, name)
		}
		weaviateProperties = append(weaviateProperties, p)
	}

	_, err = s.client.Collections.Create(ctx, collections.Collection{
		Name:       className,
		Properties: weaviateProperties,
		Vectors:    map[string]collections.VectorConfig{weaviateVectorName: s.vectorIndex},
	})
	if err != nil {
		// Another writer may have created it between the check and the create.
		if exists, checkErr := s.client.Collections.Exists(ctx, className); checkErr == nil && exists {
			return s.checkStoredVectorDimension(ctx, className, dimension)
		}
		return fmt.Errorf("failed to create class schema: %w", err)
	}
	return nil
}

// ListNamespaces returns the Weaviate classes beginning with prefix. Weaviate
// serves the whole schema in one read and has no server-side name filter, so
// the prefix is applied here.
func (s *WeaviateStore) ListNamespaces(ctx context.Context, prefix string) ([]string, error) {
	all, err := s.client.Collections.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get schema: %w", err)
	}
	namespaces := make([]string, 0, len(all))
	for _, collection := range all {
		if strings.HasPrefix(collection.Name, prefix) {
			namespaces = append(namespaces, collection.Name)
		}
	}
	sort.Strings(namespaces)
	return namespaces, nil
}

func (s *WeaviateStore) DeleteNamespace(ctx context.Context, className string) error {
	exists, err := s.client.Collections.Exists(ctx, className)
	if err != nil {
		return fmt.Errorf("failed to check class existence: %w", err)
	}
	if !exists {
		return nil // Schema already does not exist
	}
	err = s.client.Collections.Delete(ctx, className)
	if isWeaviateNotFound(err) {
		return nil
	}
	return err
}

// buildWeaviateFilter converts []Query into a filter expression; nil when
// there are no queries.
func buildWeaviateFilter(queries []Query) (filter.Expr, error) {
	if len(queries) == 0 {
		return nil, nil
	}

	operands := make(filter.And, 0, len(queries))
	for _, q := range queries {
		// Paths are written with dots by callers; the client separates with slashes.
		target := strings.ReplaceAll(q.Field, ".", "/")
		cond := filter.Cond{Target: target, Operator: convertOperator(q.Operator)}

		switch q.Operator {
		case QueryOperatorIsNull:
			cond.Value = true
		case QueryOperatorIsNotNull:
			// Weaviate has no IsNotNull: IsNull with false matches the set values.
			cond.Value = false
		default:
			value, err := weaviateFilterValue(q.Value)
			if err != nil {
				return nil, fmt.Errorf("%w: field %s: %v", ErrQuerySyntax, q.Field, err)
			}
			cond.Value = value
		}
		operands = append(operands, cond)
	}

	if len(operands) == 1 {
		return operands[0], nil
	}
	return operands, nil
}

// weaviateFilterValue converts a query value to a type the client encodes.
// Lists become typed slices; any other type is compared as its string form.
func weaviateFilterValue(v interface{}) (any, error) {
	switch value := v.(type) {
	case string, bool, int, int32, int64, uint, uint16, uint32, uint64, float32, float64,
		[]string, []bool, []int, []int64, []float64, uuid.UUID, time.Time:
		return value, nil
	case int8:
		return int64(value), nil
	case int16:
		return int64(value), nil
	case uint8:
		return int64(value), nil
	case []interface{}:
		if len(value) == 0 {
			return []string{}, nil
		}
		if strs, ok := stringSlice(value); ok {
			return strs, nil
		}
		switch value[0].(type) {
		case bool:
			out := make([]bool, len(value))
			for i, item := range value {
				b, ok := item.(bool)
				if !ok {
					return nil, fmt.Errorf("mixed types in list value")
				}
				out[i] = b
			}
			return out, nil
		case int, int64, float64:
			return weaviateNumberList(value)
		}
		return nil, fmt.Errorf("unsupported list element type %T", value[0])
	case nil:
		return nil, fmt.Errorf("value is required")
	default:
		return fmt.Sprintf("%v", value), nil
	}
}

// weaviateNumberList converts a list of int, int64 and float64 items. A list
// whose items are all whole numbers becomes []int64, with int and int64 items
// kept exactly; a list with a fractional item becomes []float64.
func weaviateNumberList(value []interface{}) (any, error) {
	ints := make([]int64, len(value))
	for i, item := range value {
		switch n := item.(type) {
		case int:
			ints[i] = int64(n)
		case int64:
			ints[i] = n
		case float64:
			if n != math.Trunc(n) || n < math.MinInt64 || n >= math.MaxInt64 {
				return weaviateFloatList(value)
			}
			ints[i] = int64(n)
		default:
			return nil, fmt.Errorf("mixed types in list value")
		}
	}
	return ints, nil
}

// weaviateFloatList converts a list of int, int64 and float64 items to []float64.
func weaviateFloatList(value []interface{}) (any, error) {
	out := make([]float64, len(value))
	for i, item := range value {
		switch n := item.(type) {
		case int:
			out[i] = float64(n)
		case int64:
			out[i] = float64(n)
		case float64:
			out[i] = n
		default:
			return nil, fmt.Errorf("mixed types in list value")
		}
	}
	return out, nil
}

// convertOperator converts a query operator to Weaviate's.
func convertOperator(op QueryOperator) filter.Operator {
	switch op {
	case QueryOperatorEqual:
		return filter.Equal
	case QueryOperatorNotEqual:
		return weaviateNotEqual
	case QueryOperatorLessThan:
		return filter.LessThan
	case QueryOperatorLessThanOrEqual:
		return filter.LessThanEqual
	case QueryOperatorGreaterThan:
		return filter.GreaterThan
	case QueryOperatorGreaterThanOrEqual:
		return filter.GreaterThanEqual
	case QueryOperatorLike:
		return filter.Like
	case QueryOperatorContainsAny:
		return filter.ContainsAny
	case QueryOperatorContainsAll:
		return filter.ContainsAll
	case QueryOperatorIsNull, QueryOperatorIsNotNull: // IsNotNull is IsNull with a false value.
		return filter.IsNull
	default:
		// Default to Equal if unknown
		return filter.Equal
	}
}

// validateClassName enforces Weaviate's class-name rule that the first
// character must be an uppercase ASCII letter. Weaviate's REST endpoints
// silently auto-capitalize a lowercase first character on class creation,
// which means writes appear to succeed under the user-supplied name but
// reads (which are case-strict) then fail. Surface this at config-save time instead.
func validateClassName(name string) error {
	if name == "" {
		return nil
	}
	first := name[0]
	if first < 'A' || first > 'Z' {
		return fmt.Errorf("Weaviate requires class names to start with an uppercase letter (A-Z); got %q. Try %q", name, strings.ToUpper(name[:1])+name[1:])
	}
	return nil
}
