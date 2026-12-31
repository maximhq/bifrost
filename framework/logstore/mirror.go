package logstore

import (
	"context"
	"fmt"
	"hash/fnv"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/objectstore"
)

const (
	defaultMirrorWorkers       = 4
	defaultMirrorQueueSize     = 2000
	defaultMaxMirrorQueueBytes = 256 << 20 // 256 MiB
)

// mirrorRoute is one configured object storage route with its open store.
type mirrorRoute struct {
	name               string
	match              ObjectStorageRouteMatch
	store              objectstore.ObjectStore
	prefix             string
	ext                string // jsonObjectExt or parquetObjectExt
	parquetCompression string
	written            atomic.Int64
	dropped            atomic.Int64
}

// newMirrorRoute builds a route over an already opened store, taking the key
// prefix and encoding from the route's object storage config.
func newMirrorRoute(name string, match ObjectStorageRouteMatch, store objectstore.ObjectStore, cfg *objectstore.Config) *mirrorRoute {
	route := &mirrorRoute{name: name, match: match, store: store, prefix: cfg.GetPrefix(), ext: jsonObjectExt}
	if cfg.ResolvedFormat() == objectstore.FormatParquet {
		route.ext = parquetObjectExt
		route.parquetCompression = cfg.ResolvedCompression()
	}
	return route
}

// mirrorWork is one log payload to write to one route.
type mirrorWork struct {
	route   *mirrorRoute
	key     string
	logID   string
	payload []byte
	tags    map[string]string
}

// objectMirror copies the complete payload of logs that match a route into
// that route's bucket. Writes are asynchronous and best-effort, like the
// primary offload: a full queue or a failed Put drops the copy and counts it,
// so a slow route bucket never backs up log writes. Work is sharded by log id
// so a later, more complete copy of a log is always written after an earlier
// one and wins.
type objectMirror struct {
	routes       []*mirrorRoute
	logger       schemas.Logger
	queues       []chan *mirrorWork
	wg           sync.WaitGroup
	closed       atomic.Bool
	pendingBytes atomic.Int64
}

// newObjectMirror starts the mirror's workers. It returns nil when there are
// no routes, and every method treats a nil mirror as "no routes".
func newObjectMirror(routes []*mirrorRoute, logger schemas.Logger) *objectMirror {
	if len(routes) == 0 {
		return nil
	}
	m := &objectMirror{routes: routes, logger: logger, queues: make([]chan *mirrorWork, defaultMirrorWorkers)}
	for i := range m.queues {
		m.queues[i] = make(chan *mirrorWork, defaultMirrorQueueSize/defaultMirrorWorkers)
		m.wg.Add(1)
		go m.worker(m.queues[i])
	}
	return m
}

// matching returns the routes whose match l satisfies.
func (m *objectMirror) matching(l *Log) []*mirrorRoute {
	if m == nil {
		return nil
	}
	var matched []*mirrorRoute
	for _, route := range m.routes {
		if route.match.Matches(l) {
			matched = append(matched, route)
		}
	}
	return matched
}

// mayMatchType reports whether some route could match a log of this request
// type, whatever its other fields hold. A log's type does not change, so a
// false answer holds for the log's life. A route that names a passthrough
// type counts for every log: which passthrough type a log is depends on
// flags an update can still set.
func (m *objectMirror) mayMatchType(objectType string) bool {
	if m == nil {
		return false
	}
	for _, route := range m.routes {
		types := route.match.RequestTypes
		if len(types) == 0 || slices.Contains(types, objectType) || slices.ContainsFunc(types, IsPassthroughObjectType) {
			return true
		}
	}
	return false
}

// putRowFields adds to a route copy the columns of l that only the database
// row holds. A route's bucket is read without that row, so the copy carries
// them; ExtractPayload does not, since it also defines the primary object,
// which is read next to its row. Columns that describe the row's storage
// (inc_number, has_object, object_store_id, created_at) and the redaction
// mapping are left out. A text or optional column is written when it is set;
// a counter or flag is always written, since its zero is a value.
func putRowFields(payload map[string]string, l *Log) {
	payload["id"] = l.ID
	payload["object_type"] = l.Object
	putIfPresent(payload, "parent_request_id", l.ParentRequestID)
	putIfPresent(payload, "alias", l.Alias)
	putIfPresent(payload, "canonical_model_name", l.CanonicalModelName)
	putIfPresent(payload, "alias_model_family", l.AliasModelFamily)
	putIfPresent(payload, "server_side_fallback_model", l.ServerSideFallbackModel)
	putIfPresent(payload, "served_model", l.ServedModel)
	putIfPresent(payload, "routing_engines_used", l.RoutingEnginesUsedStr)
	putIfPresent(payload, "tool_call_names", l.ToolCallNamesStr)
	putIfPresent(payload, "routing_rule_id", l.RoutingRuleID)
	putIfPresent(payload, "routing_rule_name", l.RoutingRuleName)
	putIfPresent(payload, "model_router_id", l.ModelRouterID)
	putIfPresent(payload, "model_router_name", l.ModelRouterName)
	putIfPresent(payload, "complexity_tier", l.ComplexityTier)
	putIfPresent(payload, "complexity_mechanism", l.ComplexityMechanism)
	putIfPresent(payload, "session_id", l.SessionID)
	putIfPresent(payload, "agent_correlation_id", l.AgentCorrelationID)
	putIfPresent(payload, "selected_prompt_name", l.SelectedPromptName)
	putIfPresent(payload, "selected_prompt_version", l.SelectedPromptVersion)
	putIfPresent(payload, "selected_prompt_id", l.SelectedPromptID)
	putIfPresent(payload, "user_agent", l.UserAgent)
	putIfPresent(payload, "app", l.App)
	putIfPresent(payload, "stop_reason", l.StopReason)
	putIfPresent(payload, "cluster_node_id", l.ClusterNodeID)
	putIfPresent(payload, "budget_ids", l.BudgetIDs)
	putIfPresent(payload, "rate_limit_ids", l.RateLimitIDs)
	putIfPresent(payload, "service_tier", l.ServiceTier)
	putIfPresent(payload, "speed", l.Speed)
	putIfPresent(payload, "inference_geo", l.InferenceGeo)
	putIfPresent(payload, "attempt_trail", &l.AttemptTrail)
	putIfPresent(payload, "overhead_breakdown", &l.OverheadBreakdown)
	putIfPresent(payload, "content_summary", &l.ContentSummary)
	putIfPresent(payload, "batch_debug", &l.BatchDebug)
	putIfPresent(payload, "video_debug", &l.VideoDebug)
	putFloatIfPresent(payload, "complexity_score", l.ComplexityScore)
	putFloatIfPresent(payload, "upstream_latency", l.UpstreamLatency)
	putFloatIfPresent(payload, "overhead_latency", l.OverheadLatency)
	payload["input_cost"] = formatFloat(l.InputCost)
	payload["output_cost"] = formatFloat(l.OutputCost)
	payload["additional_cost"] = formatFloat(l.AdditionalCost)
	payload["number_of_retries"] = strconv.Itoa(l.NumberOfRetries)
	payload["fallback_index"] = strconv.Itoa(l.FallbackIndex)
	payload["prompt_tokens"] = strconv.Itoa(l.PromptTokens)
	payload["completion_tokens"] = strconv.Itoa(l.CompletionTokens)
	payload["total_tokens"] = strconv.Itoa(l.TotalTokens)
	payload["cached_read_tokens"] = strconv.Itoa(l.CachedReadTokens)
	payload["is_passthrough"] = strconv.FormatBool(l.IsPassthrough)
	payload["stream"] = strconv.FormatBool(l.Stream)
	payload["is_large_payload_request"] = strconv.FormatBool(l.IsLargePayloadRequest)
	payload["is_large_payload_response"] = strconv.FormatBool(l.IsLargePayloadResponse)
	payload["content_hidden"] = strconv.FormatBool(l.ContentHidden)
}

// putFloatIfPresent sets the key only when v is non-nil.
func putFloatIfPresent(m map[string]string, key string, v *float64) {
	if v != nil {
		m[key] = formatFloat(*v)
	}
}

// formatFloat writes v as ExtractPayload writes cost and latency.
func formatFloat(v float64) string {
	return strconv.FormatFloat(v, 'f', -1, 64)
}

// enqueue writes payload, the complete payload of l, to each route, and takes
// ownership of the map. The columns only the database row holds are added to
// the copy first (see putRowFields).
func (m *objectMirror) enqueue(routes []*mirrorRoute, l *Log, payload map[string]string) {
	if m == nil || len(routes) == 0 {
		return
	}
	if m.closed.Load() {
		for _, route := range routes {
			route.dropped.Add(1)
		}
		return
	}
	putRowFields(payload, l)
	data, err := sonic.Marshal(payload)
	if err != nil {
		m.logger.Warn("objectstore mirror: failed to marshal payload for log %s: %v", l.ID, err)
		for _, route := range routes {
			route.dropped.Add(1)
		}
		return
	}
	tags := BuildTags(l)
	for _, route := range routes {
		m.submit(&mirrorWork{
			route:   route,
			key:     objectKey(route.prefix, "logs", l.Timestamp, l.ID, route.ext),
			logID:   l.ID,
			payload: data,
			tags:    tags,
		})
	}
}

// submit queues one copy, dropping it when the mirror is closed, over its
// byte budget or its shard is full. The bytes are reserved before the send,
// so concurrent submitters can never jointly overshoot the budget, and the
// reservation is released whenever the copy is not queued.
func (m *objectMirror) submit(work *mirrorWork) {
	size := int64(len(work.payload))
	reserved := false
	// Close may interleave between the closed check and the send.
	defer func() {
		if r := recover(); r != nil {
			if reserved {
				m.pendingBytes.Add(-size)
			}
			work.route.dropped.Add(1)
		}
	}()
	if m.closed.Load() {
		work.route.dropped.Add(1)
		return
	}
	if !m.reserveBytes(size) {
		work.route.dropped.Add(1)
		m.logger.Warn("objectstore mirror: queue memory limit reached, dropping copy of log %s for route %s", work.logID, work.route.name)
		return
	}
	reserved = true
	select {
	case m.shard(work.logID) <- work:
	default:
		m.pendingBytes.Add(-size)
		work.route.dropped.Add(1)
		m.logger.Warn("objectstore mirror: queue full, dropping copy of log %s for route %s", work.logID, work.route.name)
	}
}

// reserveBytes adds size to pendingBytes only while the total stays within
// the byte budget.
func (m *objectMirror) reserveBytes(size int64) bool {
	for {
		current := m.pendingBytes.Load()
		if current+size > defaultMaxMirrorQueueBytes {
			return false
		}
		if m.pendingBytes.CompareAndSwap(current, current+size) {
			return true
		}
	}
}

// shard picks the queue for a log id; one id always maps to one shard.
func (m *objectMirror) shard(logID string) chan *mirrorWork {
	hash := fnv.New32a()
	_, _ = hash.Write([]byte(logID))
	return m.queues[int(hash.Sum32()%uint32(len(m.queues)))]
}

// worker writes the copies of one shard in order.
func (m *objectMirror) worker(queue chan *mirrorWork) {
	defer m.wg.Done()
	for work := range queue {
		m.process(work)
	}
}

// process writes one copy, counting it as written or dropped.
func (m *objectMirror) process(work *mirrorWork) {
	defer m.pendingBytes.Add(-int64(len(work.payload)))
	defer func() {
		if r := recover(); r != nil {
			m.logger.Error("objectstore mirror: panic writing log %s to route %s (recovered): %v", work.logID, work.route.name, r)
			work.route.dropped.Add(1)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := putEncodedPayload(ctx, work.route.store, work.key, work.payload, work.route.parquetCompression, work.tags); err != nil {
		m.logger.Warn("objectstore mirror: failed to write log %s to route %s: %v", work.logID, work.route.name, err)
		work.route.dropped.Add(1)
		return
	}
	work.route.written.Add(1)
}

// ObjectStorageRouteStats counts the copies one route has written and
// dropped since startup.
type ObjectStorageRouteStats struct {
	Name    string `json:"name"`
	Written int64  `json:"written"`
	Dropped int64  `json:"dropped"`
}

// stats returns every route's counters in configuration order.
func (m *objectMirror) stats() []ObjectStorageRouteStats {
	if m == nil {
		return nil
	}
	out := make([]ObjectStorageRouteStats, 0, len(m.routes))
	for _, route := range m.routes {
		out = append(out, ObjectStorageRouteStats{Name: route.name, Written: route.written.Load(), Dropped: route.dropped.Load()})
	}
	return out
}

// close drains the queued copies, waiting even past ctx so no store is
// closed under an in-flight write, then closes every route's store.
func (m *objectMirror) close(ctx context.Context) {
	if m == nil || !m.closed.CompareAndSwap(false, true) {
		return
	}
	for _, q := range m.queues {
		close(q)
	}
	done := make(chan struct{})
	go func() {
		m.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
		m.logger.Warn("objectstore mirror: shutdown cancelled before queue drained: %v", ctx.Err())
		<-done
	}
	for _, route := range m.routes {
		if dropped := route.dropped.Load(); dropped > 0 {
			m.logger.Warn("objectstore mirror: route %s dropped %d of %d copies since startup", route.name, dropped, dropped+route.written.Load())
		}
		if err := route.store.Close(); err != nil {
			m.logger.Warn("objectstore mirror: error closing store for route %s: %v", route.name, err)
		}
	}
}

// openMirrorRoutes opens and pings each route's store. A route whose bucket
// cannot be reached fails startup, as the primary object store does, and
// closes the stores already opened.
func openMirrorRoutes(ctx context.Context, routes []ObjectStorageRoute, logger schemas.Logger) ([]*mirrorRoute, error) {
	opened := make([]*mirrorRoute, 0, len(routes))
	closeOpened := func() {
		for _, route := range opened {
			_ = route.store.Close()
		}
	}
	for _, cfg := range routes {
		store, err := objectstore.NewObjectStore(ctx, cfg.ObjectStorage, logger)
		if err != nil {
			closeOpened()
			return nil, fmt.Errorf("object storage route %q: %w", cfg.Name, err)
		}
		if err := store.Ping(ctx); err != nil {
			_ = store.Close()
			closeOpened()
			return nil, fmt.Errorf("object storage route %q: ping: %w", cfg.Name, err)
		}
		opened = append(opened, newMirrorRoute(cfg.Name, cfg.Match, store, cfg.ObjectStorage))
	}
	return opened, nil
}

// validateRouteDestinations rejects a route that writes where the primary
// object store or a peer's does: same store type, bucket, service and key
// prefix. Both would use the same object keys on separate queues, so a route
// copy could replace a newer primary object, this node's or, for a row whose
// object is still in a peer's store, that node's. The object format is not
// compared: reads fall back to the other format's key, so the two would still
// collide.
func validateRouteDestinations(primary *objectstore.Config, peers []*objectstore.Config, routes []ObjectStorageRoute) error {
	if primary == nil {
		return nil
	}
	for _, route := range routes {
		if route.ObjectStorage == nil {
			continue
		}
		if sameDestination(route.ObjectStorage, primary) {
			return fmt.Errorf("object storage route %q uses the same bucket and prefix as object_storage; give the route its own prefix or bucket", route.Name)
		}
		for _, peer := range peers {
			// A missing peer is reported by ValidateObjectStoragePeers.
			if peer != nil && sameDestination(route.ObjectStorage, peer) {
				return fmt.Errorf("object storage route %q uses the same bucket and prefix as object_storage_peers store %q; give the route its own prefix or bucket", route.Name, peer.ID)
			}
		}
	}
	return nil
}

// sameDestination reports whether two stores write the same object keys. Each
// field is compared the way the store that writes with it uses it, no more
// loosely: a looser match would reject two destinations that never collide.
// The prefix goes into the key as written, slashes included.
func sameDestination(a, b *objectstore.Config) bool {
	return storeAPI(a) == storeAPI(b) &&
		storeBucket(a) == storeBucket(b) &&
		storeService(a) == storeService(b) &&
		a.GetPrefix() == b.GetPrefix()
}

// storeAPI returns the API a store writes through. An r2 store and an s3 store
// both speak the S3 API, so the two name the same bucket when their endpoint,
// bucket and prefix match.
func storeAPI(cfg *objectstore.Config) objectstore.StoreType {
	if cfg.Type == objectstore.StoreTypeR2 {
		return objectstore.StoreTypeS3
	}
	return cfg.Type
}

// storeBucket returns the bucket name a store uses. Only Azure trims it.
func storeBucket(cfg *objectstore.Config) string {
	if cfg.Type == objectstore.StoreTypeAzure {
		return strings.TrimSpace(cfg.Bucket.GetValue())
	}
	return cfg.Bucket.GetValue()
}

// storeService identifies the service a store's bucket lives in, so two
// spellings of one service compare equal. For Azure that is the storage
// account: a container name is unique only inside one account, and a
// connection string names the account without an endpoint.
func storeService(cfg *objectstore.Config) string {
	if cfg.Type == objectstore.StoreTypeAzure && cfg.ConnectionString != nil {
		connectionString := cfg.ConnectionString.GetValue()
		serviceURL, err := objectstore.AzureServiceURL(connectionString)
		if err != nil {
			// Startup rejects this string later; until then it only equals itself.
			return "connection_string:" + connectionString
		}
		return normalizeEndpoint(serviceURL)
	}
	if cfg.Type == objectstore.StoreTypeGCS {
		// The GCS store never reads endpoint: every GCS bucket is in the one service.
		return ""
	}
	endpoint := cfg.Endpoint.GetValue()
	if storeAPI(cfg) == objectstore.StoreTypeS3 && isAWSS3Endpoint(endpoint) {
		// AWS bucket names are unique across its regions and endpoint kinds, so
		// every AWS S3 endpoint, like no endpoint at all, is the one service. An
		// r2 store pointed at one writes to that same service.
		return ""
	}
	return normalizeEndpoint(endpoint)
}

// isAWSS3Endpoint reports whether an endpoint URL names Amazon S3 itself: a
// regional, dual-stack, FIPS, accelerate or VPC endpoint. A bucket name on two
// of them is the same bucket. Every such host is under amazonaws.com and has
// a label that is "s3" or starts with "s3-"; other AWS hosts, such as an EC2
// instance's public name running an S3-compatible service, are custom
// endpoints. The China and GovCloud partitions have their own bucket
// namespaces and are not told apart: a route that shares a bucket name and
// prefix with the primary across partitions is rejected too, and is fixed
// with its own prefix.
func isAWSS3Endpoint(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	host, aws := strings.CutSuffix(strings.TrimSuffix(host, ".cn"), ".amazonaws.com")
	if !aws {
		return false
	}
	for label := range strings.SplitSeq(host, ".") {
		if label == "s3" || strings.HasPrefix(label, "s3-") {
			return true
		}
	}
	return false
}

// normalizeEndpoint writes an endpoint URL one way: scheme and host in lower
// case, without the scheme's default port, a trailing slash, or a query (an
// Azure SAS token rides there). A value that is not an absolute URL is
// compared as written.
func normalizeEndpoint(raw string) string {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return strings.TrimRight(raw, "/")
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if (scheme == "https" && port == "443") || (scheme == "http" && port == "80") {
		port = ""
	}
	switch {
	case port != "":
		host = net.JoinHostPort(host, port)
	case strings.Contains(host, ":"):
		host = "[" + host + "]" // an IPv6 literal keeps its brackets
	}
	return scheme + "://" + host + strings.TrimRight(u.Path, "/")
}
