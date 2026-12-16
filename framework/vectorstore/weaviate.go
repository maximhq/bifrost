package vectorstore

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/weaviate/weaviate-go-client/v5/weaviate"
	"github.com/weaviate/weaviate-go-client/v5/weaviate/auth"
	"github.com/weaviate/weaviate-go-client/v5/weaviate/fault"
	"github.com/weaviate/weaviate-go-client/v5/weaviate/filters"
	"github.com/weaviate/weaviate-go-client/v5/weaviate/graphql"
	"github.com/weaviate/weaviate-go-client/v5/weaviate/grpc"
	"github.com/weaviate/weaviate/entities/models"
)

// Default values for Weaviate vector index configuration
const (
	// Default class names (Weaviate prefers PascalCase)
	DefaultClassName = "BifrostStore"
)

// WeaviateConfig represents the configuration for the Weaviate vector store.
type WeaviateConfig struct {
	// Connection settings
	Scheme     string              `json:"scheme"`                // "http" or "https" - REQUIRED
	Host       *schemas.SecretVar  `json:"host"`                  // "localhost:8080" - REQUIRED
	GrpcConfig *WeaviateGrpcConfig `json:"grpc_config,omitempty"` // grpc config for weaviate (optional)

	// Authentication settings (optional)
	APIKey  *schemas.SecretVar `json:"api_key,omitempty"` // API key for authentication
	Headers map[string]string  `json:"headers,omitempty"` // Additional headers

	// Connection settings
	// Timeout accepts either a Go duration string (e.g. "5s", "30s") or an
	// integer nanosecond value for backward compatibility.
	Timeout schemas.Duration `json:"timeout,omitempty"` // Request timeout (optional)
}

type WeaviateGrpcConfig struct {
	// Host is the host of the weaviate server (host:port).
	// If host is without a port number then the 80 port for insecured and 443 port for secured connections will be used.
	Host *schemas.SecretVar `json:"host"`
	// Secured is a boolean flag indicating if the connection is secured
	Secured bool `json:"secured"`
}

// WeaviateStore represents the Weaviate vector store.
type WeaviateStore struct {
	client *weaviate.Client
	config *WeaviateConfig
	logger schemas.Logger
}

// Ping checks if the Weaviate server is reachable.
func (s *WeaviateStore) Ping(ctx context.Context) error {
	_, err := s.client.Misc().MetaGetter().Do(ctx)
	return err
}

// Add stores a new object (with or without embedding), replacing any object
// already stored under the same id.
//
// Weaviate is the only backend whose create path is not itself an upsert:
// Creator() is a POST, which Weaviate rejects with 422 when the id exists,
// while Qdrant, Pinecone and Redis all overwrite. Callers write deterministic,
// content-derived ids (the complexity router derives one per exemplar from its
// configuration fingerprint), so a repeated Add is an ordinary retry or a
// second writer racing on identical content, not a caller error. Falling back
// to a replacing update keeps that uniform across backends.
func (s *WeaviateStore) Add(ctx context.Context, className string, id string, embedding []float32, metadata map[string]interface{}) error {
	if strings.TrimSpace(id) == "" {
		return fmt.Errorf("id is required")
	}

	obj := &models.Object{
		Class:      className,
		Properties: metadata,
	}

	creator := s.client.Data().Creator().
		WithClassName(className).
		WithID(id).
		WithProperties(obj.Properties)
	if len(embedding) > 0 {
		creator = creator.WithVector(embedding)
	}

	_, err := creator.Do(ctx)
	if err == nil {
		return err
	}
	if !isWeaviateAlreadyExists(err) {
		return err
	}

	// PUT rather than PATCH: the object is replaced, so a rewritten record
	// cannot inherit properties from whatever it supersedes.
	updater := s.client.Data().Updater().
		WithClassName(className).
		WithID(id).
		WithProperties(obj.Properties)
	if len(embedding) > 0 {
		updater = updater.WithVector(embedding)
	}
	if updateErr := updater.Do(ctx); updateErr != nil {
		// Report both: the create is what the caller asked for, and losing its
		// error would hide the reason the update path was taken at all.
		return fmt.Errorf("failed to replace existing object %s: %w (create reported: %v)", id, updateErr, err)
	}
	return nil
}

// GetChunk returns the "metadata" for a single key
func (s *WeaviateStore) GetChunk(ctx context.Context, className string, id string) (SearchResult, error) {
	obj, err := s.client.Data().ObjectsGetter().
		WithClassName(className).
		WithID(id).
		Do(ctx)
	if err != nil {
		if isWeaviateNotFound(err) {
			return SearchResult{}, fmt.Errorf("%w: %s", ErrNotFound, id)
		}
		return SearchResult{}, err
	}
	if len(obj) == 0 {
		return SearchResult{}, fmt.Errorf("%w: %s", ErrNotFound, id)
	}

	props, ok := obj[0].Properties.(map[string]interface{})
	if !ok {
		return SearchResult{}, fmt.Errorf("invalid properties")
	}

	return SearchResult{
		ID:         id,
		Score:      nil,
		Properties: props,
	}, nil
}

// isWeaviateNotFound reports whether err is the client's 404 for an object that
// does not exist. The client returns this as a normal error, so callers that
// treat "absent" differently from "failed" must unwrap it themselves.
func isWeaviateNotFound(err error) bool {
	var clientErr *fault.WeaviateClientError
	return errors.As(err, &clientErr) && clientErr.StatusCode == http.StatusNotFound
}

// isWeaviateAlreadyExists reports whether err is Weaviate's refusal to create an
// object whose id is taken. The message is matched as well as the status code
// because 422 is also how Weaviate reports a property that does not fit the
// class schema — retrying that as an update would replace a real validation
// failure with a second, less informative one.
func isWeaviateAlreadyExists(err error) bool {
	var clientErr *fault.WeaviateClientError
	if !errors.As(err, &clientErr) || clientErr.StatusCode != http.StatusUnprocessableEntity {
		return false
	}
	return strings.Contains(strings.ToLower(clientErr.Error()), "already exists")
}

// weaviateNoSchemaMessage is how Weaviate answers any GraphQL read while it
// holds no classes at all: it has no GraphQL provider yet, so it replies 422
// before resolving the query, and the class lookup in graphQLError never runs.
const weaviateNoSchemaMessage = "no graphql provider present"

// readError maps a GraphQL read's transport error. An empty schema is
// ErrNotFound, like a missing class; every other error, including other 422s,
// is returned unchanged. The GraphQL client wraps the 422 in a derived error
// (status -1) and its error type has no Unwrap, so DerivedFromError is walked.
func readError(className string, err error) error {
	var clientErr *fault.WeaviateClientError
	for e := err; errors.As(e, &clientErr); e = clientErr.DerivedFromError {
		if clientErr.StatusCode == http.StatusUnprocessableEntity &&
			strings.Contains(strings.ToLower(clientErr.Error()), weaviateNoSchemaMessage) {
			return fmt.Errorf("%w: class %s: %v", ErrNotFound, className, err)
		}
	}
	return err
}

// graphQLError reports a read's GraphQL errors. Weaviate answers a read of a
// class that does not exist (never created, or dropped) with a GraphQL error
// rather than a status, so on that error path the class is looked up: a
// missing one is ErrNotFound, as on Chromem, which callers treat as nothing
// stored yet. Successful reads pay nothing for it.
func (s *WeaviateStore) graphQLError(ctx context.Context, className string, errs []*models.GraphQLError) error {
	messages := make([]string, 0, len(errs))
	for _, e := range errs {
		if e != nil {
			messages = append(messages, e.Message)
		}
	}
	exists, checkErr := s.client.Schema().ClassExistenceChecker().WithClassName(className).Do(ctx)
	if checkErr == nil && !exists {
		return fmt.Errorf("%w: class %s: graphql errors: %v", ErrNotFound, className, messages)
	}
	return fmt.Errorf("graphql errors: %v", messages)
}

// GetChunks returns multiple objects by ID
func (s *WeaviateStore) GetChunks(ctx context.Context, className string, ids []string) ([]SearchResult, error) {
	out := make([]SearchResult, 0, len(ids))
	for _, id := range ids {
		obj, err := s.client.Data().ObjectsGetter().
			WithClassName(className).
			WithID(id).
			Do(ctx)
		if err != nil {
			// A missing object is an absent result, not a failure: Weaviate
			// answers 404 where Qdrant, Pinecone, and Redis simply return
			// nothing for the id. Surfacing it as an error breaks callers that
			// probe for an id before writing it.
			if isWeaviateNotFound(err) {
				continue
			}
			return nil, err
		}
		if len(obj) > 0 {
			props, ok := obj[0].Properties.(map[string]interface{})
			if !ok {
				return nil, fmt.Errorf("invalid properties")
			}
			out = append(out, SearchResult{
				ID:         id,
				Score:      nil,
				Properties: props,
			})
		}
	}
	return out, nil
}

// GetAll with filtering + pagination
func (s *WeaviateStore) GetAll(ctx context.Context, className string, queries []Query, selectFields []string, cursor *string, limit int64) ([]SearchResult, *string, error) {
	where := buildWeaviateFilter(queries)

	additional := []graphql.Field{{Name: "id"}}
	includeVectors := IncludeVectorsRequested(ctx)
	if includeVectors {
		additional = append(additional, graphql.Field{Name: "vector"})
	}
	fields := []graphql.Field{
		{Name: "_additional", Fields: additional},
	}
	for _, field := range selectFields {
		fields = append(fields, graphql.Field{Name: field})
	}

	search := s.client.GraphQL().Get().
		WithClassName(className).
		WithLimit(int(limit)).
		WithFields(fields...)

	// Weaviate's cursor walks a whole class and refuses a filter beside it, so
	// a filtered read pages by offset instead and its cursor says so. An offset
	// read cannot go past QUERY_MAXIMUM_RESULTS, 10,000 by default: a filter
	// that selects more than that has to be narrowed by the caller.
	offset := 0
	if where != nil {
		search = search.WithWhere(where)
		if cursor != nil && *cursor != "" {
			if _, err := fmt.Sscanf(*cursor, weaviateOffsetCursorPrefix+"%d", &offset); err != nil || offset < 0 {
				return nil, nil, fmt.Errorf("%w: invalid cursor %q for a filtered read", ErrQuerySyntax, *cursor)
			}
			search = search.WithOffset(offset)
		}
	} else if cursor != nil {
		search = search.WithAfter(*cursor)
	}

	resp, err := search.Do(ctx)
	if err != nil {
		return nil, nil, readError(className, err)
	}

	if len(resp.Errors) > 0 {
		return nil, nil, s.graphQLError(ctx, className, resp.Errors)
	}

	data, ok := resp.Data["Get"].(map[string]interface{})
	if !ok {
		return nil, nil, fmt.Errorf("invalid graphql response: missing 'Get' key, got: %+v", resp.Data)
	}

	objsRaw, exists := data[className]
	if !exists {
		// No results for this class - this is normal, not an error
		s.logger.Debug(fmt.Sprintf("No results found for class '%s', available classes: %+v", className, data))
		return nil, nil, nil
	}

	objs, ok := objsRaw.([]interface{})
	if !ok {
		s.logger.Debug(fmt.Sprintf("Class '%s' exists but data is not an array: %+v", className, objsRaw))
		return nil, nil, nil
	}

	results := make([]SearchResult, 0, len(objs))
	var nextCursor *string
	for _, o := range objs {
		obj, ok := o.(map[string]interface{})
		if !ok {
			continue
		}

		// Convert to SearchResult format for consistency
		searchResult := SearchResult{
			Properties: obj,
		}

		if additional, ok := obj["_additional"].(map[string]interface{}); ok {
			if id, ok := additional["id"].(string); ok {
				searchResult.ID = id
				nextCursor = &id
			}
			if includeVectors {
				searchResult.Vector = VectorFromAdditional(additional["vector"])
			}
		}

		results = append(results, searchResult)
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
	where := buildWeaviateFilter(queries)

	fields := []graphql.Field{
		{Name: "_additional", Fields: []graphql.Field{
			{Name: "id"},
			{Name: "distance"},
		}},
	}

	for _, field := range selectFields {
		fields = append(fields, graphql.Field{Name: field})
	}

	// threshold and the returned score are cosine similarity, the scale every store uses. Classes
	// use Weaviate's default cosine distance, which is 1 - cosine similarity. Its certainty is
	// (1 + cosine) / 2, so filtering by certainty would admit cosine 0.6 under a 0.8 threshold.
	nearVector := s.client.GraphQL().NearVectorArgBuilder().
		WithVector(vector).
		WithDistance(float32(1 - threshold))

	search := s.client.GraphQL().Get().
		WithClassName(className).
		WithNearVector(nearVector).
		WithLimit(int(limit)).
		WithFields(fields...)

	if where != nil {
		search = search.WithWhere(where)
	}

	resp, err := search.Do(ctx)
	if err != nil {
		return nil, readError(className, err)
	}

	if len(resp.Errors) > 0 {
		return nil, s.graphQLError(ctx, className, resp.Errors)
	}

	data, ok := resp.Data["Get"].(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("invalid graphql response: missing 'Get' key, got: %+v", resp.Data)
	}

	objsRaw, exists := data[className]
	if !exists {
		// No results for this class - this is normal, not an error
		s.logger.Debug(fmt.Sprintf("No results found for class '%s', available classes: %+v", className, data))
		return nil, nil
	}

	objs, ok := objsRaw.([]interface{})
	if !ok {
		s.logger.Debug(fmt.Sprintf("Class '%s' exists but data is not an array: %+v", className, objsRaw))
		return nil, nil
	}

	results := make([]SearchResult, 0, len(objs))
	for _, o := range objs {
		obj, ok := o.(map[string]interface{})
		if !ok {
			continue
		}

		additional, ok := obj["_additional"].(map[string]interface{})
		if !ok {
			continue
		}

		// Safely extract ID
		idRaw, exists := additional["id"]
		if !exists || idRaw == nil {
			continue
		}
		id, ok := idRaw.(string)
		if !ok {
			continue
		}

		// Score is cosine similarity, 1 - cosine distance; 0 if the distance is missing or unreadable.
		var score float64
		if distanceRaw, exists := additional["distance"]; exists && distanceRaw != nil {
			switch v := distanceRaw.(type) {
			case float64:
				score = 1 - v
			case float32:
				score = 1 - float64(v)
			case int:
				score = 1 - float64(v)
			case int64:
				score = 1 - float64(v)
			}
		}

		results = append(results, SearchResult{
			ID:         id,
			Score:      &score,
			Properties: obj,
		})
	}

	return results, nil
}

// Delete removes multiple objects by ID
// Delete removes one object. Deleting one that is not there is not an error,
// as on the other backends: Weaviate answers 404, and a caller clearing out
// an id it may never have written has nothing to act on.
func (s *WeaviateStore) Delete(ctx context.Context, className string, id string) error {
	err := s.client.Data().Deleter().
		WithClassName(className).
		WithID(id).
		Do(ctx)
	if isWeaviateNotFound(err) {
		return nil
	}
	return err
}

func (s *WeaviateStore) DeleteAll(ctx context.Context, className string, queries []Query) ([]DeleteResult, error) {
	// Check if class exists first to avoid 500 errors from Weaviate
	exists, err := s.client.Schema().ClassExistenceChecker().
		WithClassName(className).
		Do(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to check class existence: %w", err)
	}
	if !exists {
		return []DeleteResult{}, nil // Class doesn't exist, nothing to delete
	}

	where := buildWeaviateFilter(queries)

	// One batch delete removes at most QUERY_MAXIMUM_RESULTS objects (10,000
	// by default), so it is repeated while a batch fills that limit and still
	// deletes something. The counts decide it: Weaviate returns an empty
	// Results.Objects even on successful deletes.
	var results []DeleteResult
	for {
		res, err := s.client.Batch().ObjectsBatchDeleter().
			WithClassName(className).
			WithWhere(where).
			Do(ctx)
		if err != nil {
			return results, err
		}
		results = appendWeaviateDeleteResults(results, res)
		if res.Results == nil || res.Results.Successful == 0 || res.Results.Matches < res.Results.Limit {
			break
		}
		if err := ctx.Err(); err != nil {
			return results, err
		}
	}
	if results == nil {
		results = []DeleteResult{}
	}
	return results, nil
}

// appendWeaviateDeleteResults appends one batch delete's per-object results.
func appendWeaviateDeleteResults(results []DeleteResult, res *models.BatchDeleteResponse) []DeleteResult {
	if res == nil || res.Results == nil {
		return results
	}
	for _, obj := range res.Results.Objects {
		result := DeleteResult{
			ID: obj.ID.String(),
		}

		if obj.Status != nil {
			switch *obj.Status {
			case "SUCCESS":
				result.Status = DeleteStatusSuccess
			case "FAILED":
				result.Status = DeleteStatusError

				if obj.Errors != nil {
					var errorMsgs []string
					for _, err := range obj.Errors.Error {
						errorMsgs = append(errorMsgs, err.Message)
					}

					result.Error = strings.Join(errorMsgs, ", ")
				}
			}
		}

		results = append(results, result)
	}
	return results
}

func (s *WeaviateStore) Close(ctx context.Context, className string) error {
	// nothing to close
	return nil
}

// RequiresVectors returns true because Weaviate's HNSW index
// requires vectors for proper object indexing and retrieval.
func (s *WeaviateStore) RequiresVectors() bool {
	return true
}

// newWeaviateStore creates a new Weaviate vector store.
func newWeaviateStore(ctx context.Context, config *WeaviateConfig, logger schemas.Logger) (*WeaviateStore, error) {
	// Validate required config
	if config.Scheme == "" || (config.Host == nil || config.Host.GetValue() == "") {
		return nil, fmt.Errorf("weaviate scheme and host are required")
	}
	// Build client configuration
	cfg := weaviate.Config{
		Scheme: config.Scheme,
		Host:   config.Host.GetValue(),
	}

	// Add authentication if provided
	if config.APIKey != nil && config.APIKey.GetValue() != "" {
		cfg.AuthConfig = auth.ApiKey{Value: config.APIKey.GetValue()}
	}

	// Add grpc config if provided
	if config.GrpcConfig != nil {
		if config.GrpcConfig.Host == nil || config.GrpcConfig.Host.GetValue() == "" {
			return nil, fmt.Errorf("weaviate grpc host is required")
		}
		cfg.GrpcConfig = &grpc.Config{
			Host:    config.GrpcConfig.Host.GetValue(),
			Secured: config.GrpcConfig.Secured,
		}
	}

	// Add custom headers if provided
	if len(config.Headers) > 0 {
		cfg.Headers = config.Headers
	}

	// Create client
	client, err := weaviate.NewClient(cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to create weaviate client: %w", err)
	}

	// Test connection with meta endpoint
	testCtx := ctx
	if config.Timeout > 0 {
		var cancel context.CancelFunc
		testCtx, cancel = context.WithTimeout(ctx, time.Duration(config.Timeout))
		defer cancel()
	}

	_, err = client.Misc().MetaGetter().Do(testCtx)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to weaviate: %w", err)
	}

	store := &WeaviateStore{
		client: client,
		config: config,
		logger: logger,
	}

	return store, nil
}

// checkStoredVectorDimension refuses to reopen a class at a dimension other than the one its
// vectors already have, as every store does. Weaviate keeps no dimension on the class itself (the
// HNSW config ignores a vectorDimensions key), so one stored vector is sampled instead. An empty
// class has nothing to compare and passes. A failed sample is logged and the check skipped, as
// Qdrant does when it cannot inspect a collection, so a transient read error never blocks startup.
func (s *WeaviateStore) checkStoredVectorDimension(ctx context.Context, className string, dimension int) error {
	if dimension <= 0 {
		return nil
	}
	objects, err := s.client.Data().ObjectsGetter().
		WithClassName(className).
		WithLimit(1).
		WithVector().
		Do(ctx)
	if err != nil {
		s.logger.Warn(fmt.Sprintf("could not sample class %q for dimension validation (check skipped): %v", className, err))
		return nil
	}
	if len(objects) == 0 || objects[0] == nil || len(objects[0].Vector) == 0 {
		return nil
	}
	if existing := len(objects[0].Vector); existing != dimension {
		return dimensionMismatchError(className, existing, dimension, "class")
	}
	return nil
}

// CheckNamespaceDimension runs the check CreateNamespace runs on
// an existing class.
func (s *WeaviateStore) CheckNamespaceDimension(ctx context.Context, className string, dimension int) error {
	exists, err := s.client.Schema().ClassExistenceChecker().
		WithClassName(className).
		Do(ctx)
	if err != nil {
		return fmt.Errorf("failed to check class existence: %w", err)
	}
	if !exists {
		return nil
	}
	return s.checkStoredVectorDimension(ctx, className, dimension)
}

func (s *WeaviateStore) CreateNamespace(ctx context.Context, className string, dimension int, properties map[string]VectorStoreProperties) error {
	// Reject names Weaviate would silently auto-capitalize: writes via REST
	// route fine, but the GraphQL read path is case-strict and breaks.
	if err := validateClassName(className); err != nil {
		return err
	}

	// Check if class exists
	exists, err := s.client.Schema().ClassExistenceChecker().
		WithClassName(className).
		Do(ctx)
	if err != nil {
		return fmt.Errorf("failed to check class existence: %w", err)
	}

	if exists {
		if err := s.checkStoredVectorDimension(ctx, className, dimension); err != nil {
			return err
		}
		return s.addMissingProperties(ctx, className, properties)
	}

	// Create properties
	weaviateProperties := make([]*models.Property, 0, len(properties))
	for name, prop := range properties {
		weaviateProperties = append(weaviateProperties, weaviateProperty(name, prop))
	}

	// Create class schema with all fields we need
	classSchema := &models.Class{
		Class:           className,
		Properties:      weaviateProperties,
		VectorIndexType: "hnsw",
		Vectorizer:      "none", // We provide our own vectors
	}

	if dimension > 0 {
		classSchema.VectorIndexConfig = map[string]interface{}{
			"vectorDimensions": dimension,
		}
	}

	err = s.client.Schema().ClassCreator().
		WithClass(classSchema).
		Do(ctx)
	if err != nil {
		return fmt.Errorf("failed to create class schema: %w", err)
	}

	return nil
}

// weaviateProperty converts a property definition to Weaviate's schema form.
func weaviateProperty(name string, prop VectorStoreProperties) *models.Property {
	var dataType []string
	switch prop.DataType {
	case VectorStorePropertyTypeString:
		dataType = []string{"string"}
	case VectorStorePropertyTypeInteger:
		dataType = []string{"int"}
	case VectorStorePropertyTypeBoolean:
		dataType = []string{"boolean"}
	case VectorStorePropertyTypeStringArray:
		dataType = []string{"string[]"}
	}
	return &models.Property{
		Name:        name,
		DataType:    dataType,
		Description: prop.Description,
	}
}

// addMissingProperties adds to an existing class every requested property it
// does not declare yet, so a property added to a caller's schema after the
// class was created can be written and filtered on. Objects written before
// carry no value for it. Properties the class already declares are left as
// they are. Weaviate matches property names case-insensitively on the first
// letter, so the comparison ignores case.
func (s *WeaviateStore) addMissingProperties(ctx context.Context, className string, properties map[string]VectorStoreProperties) error {
	if len(properties) == 0 {
		return nil
	}
	class, err := s.client.Schema().ClassGetter().WithClassName(className).Do(ctx)
	if err != nil {
		return fmt.Errorf("failed to read class schema %s: %w", className, err)
	}
	declared := make(map[string]struct{}, len(class.Properties))
	for _, property := range class.Properties {
		if property != nil {
			declared[strings.ToLower(property.Name)] = struct{}{}
		}
	}
	names := make([]string, 0, len(properties))
	for name := range properties {
		if _, ok := declared[strings.ToLower(name)]; !ok {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	for _, name := range names {
		err := s.client.Schema().PropertyCreator().
			WithClassName(className).
			WithProperty(weaviateProperty(name, properties[name])).
			Do(ctx)
		if err != nil {
			// Another process may have added it first; that is not a failure.
			if added, readErr := s.classDeclaresProperty(ctx, className, name); readErr == nil && added {
				continue
			}
			return fmt.Errorf("failed to add property %s to class %s: %w", name, className, err)
		}
	}
	return nil
}

// classDeclaresProperty reports whether the class declares the named property.
func (s *WeaviateStore) classDeclaresProperty(ctx context.Context, className, name string) (bool, error) {
	class, err := s.client.Schema().ClassGetter().WithClassName(className).Do(ctx)
	if err != nil {
		return false, err
	}
	for _, property := range class.Properties {
		if property != nil && strings.EqualFold(property.Name, name) {
			return true, nil
		}
	}
	return false, nil
}

// ListNamespaces returns the Weaviate classes beginning with prefix. Weaviate
// serves the whole schema in one read and has no server-side name filter, so
// the prefix is applied here.
func (s *WeaviateStore) ListNamespaces(ctx context.Context, prefix string) ([]string, error) {
	schema, err := s.client.Schema().Getter().Do(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get schema: %w", err)
	}
	if schema == nil {
		return []string{}, nil
	}
	namespaces := make([]string, 0, len(schema.Classes))
	for _, class := range schema.Classes {
		if class == nil {
			continue
		}
		if strings.HasPrefix(class.Class, prefix) {
			namespaces = append(namespaces, class.Class)
		}
	}
	sort.Strings(namespaces)
	return namespaces, nil
}

func (s *WeaviateStore) DeleteNamespace(ctx context.Context, className string) error {
	exists, err := s.client.Schema().ClassExistenceChecker().
		WithClassName(className).
		Do(ctx)
	if err != nil {
		return fmt.Errorf("failed to check class existence: %w", err)
	}
	if !exists {
		return nil // Schema already does not exist
	} else {
		return s.client.Schema().ClassDeleter().
			WithClassName(className).
			Do(ctx)
	}
}

// buildWeaviateFilter converts []Query → Weaviate WhereFilter
func buildWeaviateFilter(queries []Query) *filters.WhereBuilder {
	if len(queries) == 0 {
		return nil
	}

	var operands []*filters.WhereBuilder
	for _, q := range queries {
		// Convert string operator to filters operator
		operator := convertOperator(q.Operator)

		fieldPath := strings.Split(q.Field, ".")

		whereClause := filters.Where().
			WithPath(fieldPath).
			WithOperator(operator)

		// Special handling for IsNull and IsNotNull
		switch q.Operator {
		case QueryOperatorIsNull:
			whereClause = whereClause.WithValueBoolean(true)
		case QueryOperatorIsNotNull:
			whereClause = whereClause.WithValueBoolean(false)
		default:
			// Set value based on type
			switch v := q.Value.(type) {
			case string:
				whereClause = whereClause.WithValueString(v)
			case int:
				whereClause = whereClause.WithValueInt(int64(v))
			case int64:
				whereClause = whereClause.WithValueInt(v)
			case float32:
				whereClause = whereClause.WithValueNumber(float64(v))
			case float64:
				whereClause = whereClause.WithValueNumber(v)
			case bool:
				whereClause = whereClause.WithValueBoolean(v)
			default:
				// Fallback to string conversion
				whereClause = whereClause.WithValueString(fmt.Sprintf("%v", v))
			}
		}

		operands = append(operands, whereClause)
	}

	if len(operands) == 1 {
		return operands[0]
	}

	// Create AND filter for multiple operands
	return filters.Where().
		WithOperator(filters.And).
		WithOperands(operands)
}

// convertOperator converts string operator to filters operator
func convertOperator(op QueryOperator) filters.WhereOperator {
	switch op {
	case QueryOperatorEqual:
		return filters.Equal
	case QueryOperatorNotEqual:
		return filters.NotEqual
	case QueryOperatorLessThan:
		return filters.LessThan
	case QueryOperatorLessThanOrEqual:
		return filters.LessThanEqual
	case QueryOperatorGreaterThan:
		return filters.GreaterThan
	case QueryOperatorGreaterThanOrEqual:
		return filters.GreaterThanEqual
	case QueryOperatorLike:
		return filters.Like
	case QueryOperatorContainsAny:
		return filters.ContainsAny
	case QueryOperatorContainsAll:
		return filters.ContainsAll
	case QueryOperatorIsNull:
		return filters.IsNull
	case QueryOperatorIsNotNull: // IsNotNull is not supported by Weaviate, so we use IsNull and negate it.
		return filters.IsNull
	default:
		// Default to Equal if unknown
		return filters.Equal
	}
}

// validateClassName enforces Weaviate's class-name rule that the first
// character must be an uppercase ASCII letter. Weaviate's REST endpoints
// silently auto-capitalize a lowercase first character on class creation,
// which means writes appear to succeed under the user-supplied name but
// GraphQL reads (which are case-strict) then fail with "Did you mean
// <Capitalized>?". Surface this at config-save time instead.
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
