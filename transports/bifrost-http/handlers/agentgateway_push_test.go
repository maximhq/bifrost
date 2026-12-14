package handlers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"iter"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/a2aproject/a2a-go/v2/a2asrv/push"
	"github.com/fasthttp/router"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/agent"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/encrypt"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib/libtest"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"github.com/valyala/fasthttp/fasthttputil"
	"gorm.io/gorm"
)

// agentPushStore is an in-memory push store, so the ingress route test runs
// against a push-enabled manager.
type agentPushStore struct {
	mu         sync.Mutex
	configs    []schemas.AgentPushConfig
	deliveries map[string]schemas.AgentPushDelivery
}

func (s *agentPushStore) SaveAgentPushConfig(_ context.Context, config *schemas.AgentPushConfig) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.configs = append(s.configs, *config)
	return nil
}

// PrepareAgentPushConfig returns a save that stores config as SaveAgentPushConfig does.
func (s *agentPushStore) PrepareAgentPushConfig(config *schemas.AgentPushConfig) (func(ctx context.Context) error, error) {
	return func(ctx context.Context) error { return s.SaveAgentPushConfig(ctx, config) }, nil
}

// BindAgentPushConfigTask moves the pending config the token authenticates onto taskID.
func (s *agentPushStore) BindAgentPushConfigTask(_ context.Context, agentID, ingressTokenHash, pendingTaskID, taskID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, config := range s.configs {
		if config.AgentID == agentID && config.IngressTokenHash == ingressTokenHash && config.TaskID == pendingTaskID {
			s.configs[i].TaskID = taskID
		}
	}
	return nil
}

// GetAgentPushConfig returns the agent's config for the task and config ID, or nil.
func (s *agentPushStore) GetAgentPushConfig(_ context.Context, agentID, taskID, configID string) (*schemas.AgentPushConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, config := range s.configs {
		if config.AgentID == agentID && config.TaskID == taskID && config.ConfigID == configID {
			result := config
			return &result, nil
		}
	}
	return nil, nil
}

// GetAgentPushConfigMetadata returns the config as GetAgentPushConfig does.
func (s *agentPushStore) GetAgentPushConfigMetadata(ctx context.Context, agentID, taskID, configID string) (*schemas.AgentPushConfig, error) {
	return s.GetAgentPushConfig(ctx, agentID, taskID, configID)
}

// GetAgentPushConfigByIngressTokenHash returns the agent's config the token hash authenticates, or
// nil.
func (s *agentPushStore) GetAgentPushConfigByIngressTokenHash(_ context.Context, agentID, hash string) (*schemas.AgentPushConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, config := range s.configs {
		if config.AgentID == agentID && config.IngressTokenHash == hash {
			result := config
			return &result, nil
		}
	}
	return nil, nil
}

// ListAgentPushConfigs lists no configuration.
func (s *agentPushStore) ListAgentPushConfigs(_ context.Context, agentID, taskID string) ([]schemas.AgentPushConfig, error) {
	return nil, nil
}

func (s *agentPushStore) ListAgentPushConfigsPaginated(context.Context, schemas.AgentPushConfigQuery) ([]schemas.AgentPushConfig, int64, error) {
	return nil, 0, nil
}

// ListAgentPushConfigAgentIDs lists no agent.
func (s *agentPushStore) ListAgentPushConfigAgentIDs(context.Context) ([]string, error) {
	return nil, nil
}

// DeleteAgentPushConfig deletes nothing.
func (s *agentPushStore) DeleteAgentPushConfig(_ context.Context, agentID, taskID, configID string) (bool, error) {
	return false, nil
}

// DeletePendingAgentPushConfig deletes nothing.
func (s *agentPushStore) DeletePendingAgentPushConfig(_ context.Context, agentID, ingressTokenHash, pendingTaskID string) (bool, error) {
	return false, nil
}

func (s *agentPushStore) CreateAgentPushDeliveryIfNotExists(_ context.Context, delivery *schemas.AgentPushDelivery) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.deliveries == nil {
		s.deliveries = map[string]schemas.AgentPushDelivery{}
	}
	if _, ok := s.deliveries[delivery.ID]; ok {
		return false, nil
	}
	s.deliveries[delivery.ID] = *delivery
	return true, nil
}

func (s *agentPushStore) ListDueAgentPushDeliveries(context.Context, time.Time, int) ([]schemas.AgentPushDelivery, error) {
	// The relay is exercised in core tests; the transport test only verifies
	// ingress acceptance, so nothing is ever handed to the relay here.
	return nil, nil
}

func (s *agentPushStore) ClaimAgentPushDelivery(context.Context, string, string, time.Time) (*schemas.AgentPushDelivery, error) {
	return nil, nil
}

func (s *agentPushStore) UpdateAgentPushDeliveryOutcome(_ context.Context, delivery *schemas.AgentPushDelivery, runnerID string, leaseUntil time.Time) error {
	return nil
}

func (s *agentPushStore) PruneAgentPushDeliveries(context.Context, time.Time) error {
	return nil
}

// TestAgentGatewayPushIngressRoute checks that the push callback route authenticates a push with
// its per-config token and queues it, whether the path names the agent by its ID, as every
// callback URL Bifrost builds does, or by its name, as a callback URL built before agents had IDs
// does; the same push through either path is one delivery, and a path naming no agent answers 404.
func TestAgentGatewayPushIngressRoute(t *testing.T) {
	card := &a2a.AgentCard{Name: "push-fixture", Version: "1", SupportedInterfaces: []*a2a.AgentInterface{a2a.NewAgentInterface("http://unused/rpc", a2a.TransportProtocolJSONRPC)}}
	upstream := httptest.NewServer(a2asrv.NewStaticAgentCardHandler(card))
	defer upstream.Close()

	token := "ingress-token"
	hash := sha256.Sum256([]byte(token))
	store := &agentPushStore{}
	config := agentTestConfig(t, libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{A2AExternalClientURL: schemas.NewSecretVar("http://gateway")}}))
	manager := newAgentTestClient(t, config, schemas.AgentsConfig{PrivateAllowlist: func() []string { return []string{"127.0.0.1"} }, ExternalURL: func() string { return "http://gateway" }, PushStore: store})
	registered, err := registerTestAgent(config, manager, "push-fixture", upstream.URL+a2asrv.WellKnownAgentCardPath, agentRegistrationFields{CredentialOrigins: []string{"http://unused"}})
	require.NoError(t, err)
	require.NotEqual(t, "push-fixture", registered.ID, "the agent's ID is not its name")
	store.configs = []schemas.AgentPushConfig{{
		AgentID:          registered.ID,
		TaskID:           "task-1",
		ConfigID:         "cfg-1",
		URL:              "http://client.example/callback",
		IngressTokenHash: hex.EncodeToString(hash[:]),
	}}

	h, err := NewAgentGatewayHandler(&liveAgentManager{config: config, runtime: manager}, config, pricingOverrideTestGovernanceManager{})
	require.NoError(t, err)
	r := router.New()
	// Registered without the Agent Gateway authentication middleware, exactly
	// as the server wires it: the per-config token is the only credential.
	h.RegisterPushIngressRoute(r)

	server := &fasthttp.Server{Handler: r.Handler}
	ln := fasthttputil.NewInmemoryListener()
	go server.Serve(ln) //nolint:errcheck
	defer ln.Close()
	defer server.Shutdown()
	client := &fasthttp.Client{
		Dial:         func(string) (net.Conn, error) { return ln.Dial() },
		ReadTimeout:  5 * time.Second,
		WriteTimeout: 5 * time.Second,
	}

	payload, err := json.Marshal(a2a.StreamResponse{Event: &a2a.TaskStatusUpdateEvent{
		TaskID:    "task-1",
		ContextID: "ctx-1",
		Status:    a2a.TaskStatus{State: a2a.TaskStateCompleted},
	}})
	require.NoError(t, err)

	post := func(agentName, token string) (int, string) {
		req := fasthttp.AcquireRequest()
		resp := fasthttp.AcquireResponse()
		defer fasthttp.ReleaseRequest(req)
		defer fasthttp.ReleaseResponse(resp)
		req.Header.SetMethod(fasthttp.MethodPost)
		req.SetRequestURI("http://test.local/agents/a2a/" + agentName + agent.GatewayPushCallbackPathSuffix)
		if token != "" {
			req.Header.Set(agent.PushNotificationTokenHeader, token)
		}
		req.SetBody(payload)
		require.NoError(t, client.Do(req, resp))
		return resp.StatusCode(), string(resp.Body())
	}

	status, body := post(registered.ID, token)
	require.Equal(t, fasthttp.StatusAccepted, status, body)
	status, body = post("push-fixture", token)
	require.Equal(t, fasthttp.StatusAccepted, status, "a callback URL naming the agent is accepted: %s", body)
	status, _ = post("push-fixture", "wrong-token")
	require.Equal(t, fasthttp.StatusUnauthorized, status)
	status, _ = post("push-fixture", "")
	require.Equal(t, fasthttp.StatusUnauthorized, status)
	status, _ = post("no-such-agent", token)
	require.Equal(t, fasthttp.StatusNotFound, status)

	store.mu.Lock()
	deliveryCount := len(store.deliveries)
	store.mu.Unlock()
	require.Equal(t, 1, deliveryCount)
}

// pushStoreEnvVar names a gateway environment variable the config-store push
// tests plant; a caller secret spelled "env.<name>" must reach the caller's
// callback literally, never as this variable's contents.
const pushStoreEnvVar = "BIFROST_HTTP_PUSH_SECRET_PROBE"

// pushStoreEnvValue is the gateway-owned value behind pushStoreEnvVar.
const pushStoreEnvValue = "gateway-owned-http-env-secret"

// pushVaultTable is the push configuration table name as it appears in vault
// paths the generic vault writer builds.
const pushVaultTable = "config_agent_push_configs"

// pushSharedTokenPath is the vault reference earlier releases wrote for every
// push token of the "push-store" agent.
const pushSharedTokenPath = "vault.bifrost/" + pushVaultTable + "/push-store/token"

// pushSharedCredentialsPath is the matching shared callback credentials path.
const pushSharedCredentialsPath = "vault.bifrost/" + pushVaultTable + "/push-store/auth_credentials"

// pushKeyDiagnostic is the delivery error text for a secret that the current
// encryption key cannot open.
const pushKeyDiagnostic = "encryption key unavailable or wrong"

// realContractVault is an in-memory vault whose hooks follow the production
// contract: storing a value that already starts with "vault." succeeds without
// writing or rewriting it (the caller is routing to an existing secret), any
// other value is written at the requested path and rewritten to its
// "vault.<path>" reference, and resolving reads the entry. Every call is
// recorded by path.
type realContractVault struct {
	mu       sync.Mutex
	entries  map[string]string
	stores   []string
	resolves []string
	removes  []string
}

// installRealContractVault wires the vault hooks for one test and restores the
// previous hooks on cleanup. With write false only the resolver is wired, as on
// a deployment whose vault is read-only.
func installRealContractVault(t *testing.T, write bool) *realContractVault {
	t.Helper()
	v := &realContractVault{entries: map[string]string{}}
	prevResolve, prevStore, prevRemove := schemas.VaultResolveHook, schemas.VaultStoreHook, schemas.VaultRemoveHook
	t.Cleanup(func() {
		schemas.VaultResolveHook, schemas.VaultStoreHook, schemas.VaultRemoveHook = prevResolve, prevStore, prevRemove
	})
	schemas.VaultResolveHook = func(_ context.Context, value *string) error {
		path := strings.TrimPrefix(*value, "vault.")
		v.mu.Lock()
		defer v.mu.Unlock()
		v.resolves = append(v.resolves, path)
		stored, ok := v.entries[path]
		if !ok {
			return fmt.Errorf("vault: no secret at %s", path)
		}
		*value = stored
		return nil
	}
	schemas.VaultStoreHook, schemas.VaultRemoveHook = nil, nil
	if write {
		schemas.VaultStoreHook = func(_ context.Context, path string, value *string) error {
			v.mu.Lock()
			defer v.mu.Unlock()
			v.stores = append(v.stores, path)
			if strings.HasPrefix(*value, "vault.") {
				return nil
			}
			v.entries[path] = *value
			*value = "vault." + path
			return nil
		}
		schemas.VaultRemoveHook = func(_ context.Context, path string) error {
			v.mu.Lock()
			defer v.mu.Unlock()
			v.removes = append(v.removes, path)
			delete(v.entries, path)
			return nil
		}
	}
	return v
}

// seed writes one entry directly, as an earlier release's writer did.
func (v *realContractVault) seed(path, value string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.entries[strings.TrimPrefix(path, "vault.")] = value
}

// pushCalls counts the store, resolve and remove calls whose path is under
// the push configuration table.
func (v *realContractVault) pushCalls() (stores, resolves, removes int) {
	v.mu.Lock()
	defer v.mu.Unlock()
	count := func(paths []string) int {
		n := 0
		for _, p := range paths {
			if strings.Contains(p, pushVaultTable) {
				n++
			}
		}
		return n
	}
	return count(v.stores), count(v.resolves), count(v.removes)
}

// usePushEncryptionKey sets the process encryption key (empty disables it) and
// disables encryption again on cleanup.
func usePushEncryptionKey(t *testing.T, key string) {
	t.Helper()
	log := bifrost.NewDefaultLogger(schemas.LogLevelError)
	encrypt.Init(key, log)
	t.Cleanup(func() { encrypt.Init("", log) })
}

// pushFixtureExecutor is a minimal upstream agent: every message creates a
// task that completes immediately, so push configs can be attached to it. It
// counts the messages it receives.
type pushFixtureExecutor struct {
	executions *atomic.Int64
}

// Execute emits a submitted task and its completion.
func (e pushFixtureExecutor) Execute(_ context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	e.executions.Add(1)
	return func(yield func(a2a.Event, error) bool) {
		if execCtx.StoredTask == nil && !yield(a2a.NewSubmittedTask(execCtx, execCtx.Message), nil) {
			return
		}
		yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateCompleted, nil), nil)
	}
}

// Cancel is unsupported by the fixture.
func (pushFixtureExecutor) Cancel(context.Context, *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) { yield(nil, a2a.ErrUnsupportedOperation) }
}

// discardPushSender sends nothing: the test posts the upstream's pushes to the
// gateway ingress itself, with the minted token read from the upstream's push
// config store.
type discardPushSender struct{}

// SendPush drops the upstream's own push attempt.
func (discardPushSender) SendPush(context.Context, *a2a.PushConfig, a2a.Event) error { return nil }

// recordedPushDelivery holds the path and secret-bearing headers of one
// delivery the downstream callback received.
type recordedPushDelivery struct {
	path  string
	token string
	authz string
}

// statusRecordingTransport records the HTTP status of every response.
type statusRecordingTransport struct {
	mu       sync.Mutex
	statuses []int
}

// RoundTrip sends the request with the default transport and records the status.
func (s *statusRecordingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err == nil {
		s.mu.Lock()
		s.statuses = append(s.statuses, resp.StatusCode)
		s.mu.Unlock()
	}
	return resp, err
}

// last returns the most recent recorded status.
func (s *statusRecordingTransport) last() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.statuses) == 0 {
		return 0
	}
	return s.statuses[len(s.statuses)-1]
}

// configStorePushGateway is a push-enabled Agent Gateway backed by a real
// SQLite config store (production constructor, so the global vault callbacks
// are registered), a real A2A upstream and the real ingress route, with a
// recording downstream callback, a JSON-RPC client and a REST client.
type configStorePushGateway struct {
	store       *configstore.RDBConfigStore
	config      *lib.Config
	runtime     *bifrost.Bifrost
	clients     map[string]*a2aclient.Client
	restStatus  *statusRecordingTransport
	upstream    *push.InMemoryPushConfigStore
	executions  *atomic.Int64
	callbackURL string
	agentID     string
	mu          sync.Mutex
	received    []recordedPushDelivery
	post        func(token string, payload []byte) int
}

// startConfigStorePushGateway builds the gateway and registers the
// "push-store" agent, whose ID it keeps. Install vault hooks and the encryption key before
// calling it. Everything is closed on cleanup.
func startConfigStorePushGateway(t *testing.T) *configStorePushGateway {
	t.Helper()
	return startConfigStorePushGatewayWith(t, false)
}

// embeddedConfigStore wraps a config store by embedding the public
// configstore.ConfigStore interface, as a deployment's own store wrapper
// does: only methods declared on that interface are promoted.
type embeddedConfigStore struct {
	configstore.ConfigStore
}

// startConfigStorePushGatewayWith builds the gateway; with wrapped true the
// agent runtime receives the config store as its push store through
// embeddedConfigStore instead of the concrete store.
func startConfigStorePushGatewayWith(t *testing.T, wrapped bool) *configStorePushGateway {
	t.Helper()
	ctx := context.Background()
	g := &configStorePushGateway{upstream: push.NewInMemoryStore(), executions: &atomic.Int64{}, clients: map[string]*a2aclient.Client{}, restStatus: &statusRecordingTransport{}}

	cs, err := configstore.NewConfigStore(ctx, &configstore.Config{
		Enabled: true,
		Type:    configstore.ConfigStoreTypeSQLite,
		Config:  &configstore.SQLiteConfig{Path: filepath.Join(t.TempDir(), "config.db")},
	}, bifrost.NewDefaultLogger(schemas.LogLevelError))
	require.NoError(t, err)
	t.Cleanup(func() { _ = cs.Close(context.Background()) })
	rdb, ok := cs.(*configstore.RDBConfigStore)
	require.True(t, ok)
	g.store = rdb

	upstreamMux := http.NewServeMux()
	upstream := httptest.NewServer(upstreamMux)
	t.Cleanup(upstream.Close)
	card := &a2a.AgentCard{
		Name:                "push-store",
		Version:             "1",
		Capabilities:        a2a.AgentCapabilities{PushNotifications: true},
		SupportedInterfaces: []*a2a.AgentInterface{a2a.NewAgentInterface(upstream.URL+"/rpc", a2a.TransportProtocolJSONRPC)},
	}
	upstreamMux.Handle(a2asrv.WellKnownAgentCardPath, a2asrv.NewStaticAgentCardHandler(card))
	upstreamMux.Handle("/rpc", a2asrv.NewJSONRPCHandler(a2asrv.NewHandler(pushFixtureExecutor{executions: g.executions}, a2asrv.WithPushNotifications(g.upstream, discardPushSender{}))))

	callback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		g.mu.Lock()
		g.received = append(g.received, recordedPushDelivery{path: r.URL.Path, token: r.Header.Get(agent.PushNotificationTokenHeader), authz: r.Header.Get("Authorization")})
		g.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(callback.Close)
	g.callbackURL = callback.URL

	var pushStore schemas.AgentPushStore = rdb
	if wrapped {
		pushStore = embeddedConfigStore{ConfigStore: rdb}
	}
	g.config = libtest.WithSettings(t, &lib.Config{ConfigStore: rdb}, libtest.Settings{Client: &configstore.ClientConfig{A2AExternalClientURL: schemas.NewSecretVar("http://gateway")}})
	g.runtime = newAgentTestClient(t, g.config, schemas.AgentsConfig{
		PrivateAllowlist:          func() []string { return []string{"127.0.0.1"} },
		ExternalURL:               func() string { return "http://gateway" },
		AllowPrivatePushCallbacks: true,
		PushStore:                 pushStore,
	})
	registered, err := registerTestAgent(g.config, g.runtime, "push-store", upstream.URL+a2asrv.WellKnownAgentCardPath, agentRegistrationFields{AllowByDefault: true, CredentialOrigins: []string{upstream.URL}})
	require.NoError(t, err)
	g.agentID = registered.ID

	protocol, ok := g.runtime.AgentProtocolHandler(g.agentID)
	require.True(t, ok)
	rpcServer := httptest.NewServer(protocol)
	t.Cleanup(rpcServer.Close)
	g.clients["jsonrpc"], err = a2aclient.NewFromEndpoints(ctx, []*a2a.AgentInterface{a2a.NewAgentInterface(rpcServer.URL, a2a.TransportProtocolJSONRPC)}, a2aclient.WithJSONRPCTransport(rpcServer.Client()))
	require.NoError(t, err)
	rest, ok := g.runtime.AgentRESTHandler(g.agentID)
	require.True(t, ok)
	restServer := httptest.NewServer(rest)
	t.Cleanup(restServer.Close)
	g.clients["rest"], err = a2aclient.NewFromEndpoints(ctx, []*a2a.AgentInterface{a2a.NewAgentInterface(restServer.URL, a2a.TransportProtocolHTTPJSON)}, a2aclient.WithRESTTransport(&http.Client{Transport: g.restStatus}))
	require.NoError(t, err)
	for _, client := range g.clients {
		client := client
		t.Cleanup(func() { _ = client.Destroy() })
	}

	h, err := NewAgentGatewayHandler(&liveAgentManager{config: g.config, runtime: g.runtime}, g.config, pricingOverrideTestGovernanceManager{})
	require.NoError(t, err)
	r := router.New()
	h.RegisterPushIngressRoute(r)
	server := &fasthttp.Server{Handler: r.Handler}
	ln := fasthttputil.NewInmemoryListener()
	go server.Serve(ln) //nolint:errcheck
	t.Cleanup(func() { _ = server.Shutdown(); _ = ln.Close() })
	ingress := &fasthttp.Client{Dial: func(string) (net.Conn, error) { return ln.Dial() }, ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second}
	g.post = func(token string, payload []byte) int {
		req := fasthttp.AcquireRequest()
		resp := fasthttp.AcquireResponse()
		defer fasthttp.ReleaseRequest(req)
		defer fasthttp.ReleaseResponse(resp)
		req.Header.SetMethod(fasthttp.MethodPost)
		req.SetRequestURI("http://test.local/agents/a2a/" + g.agentID + agent.GatewayPushCallbackPathSuffix)
		req.Header.Set(agent.PushNotificationTokenHeader, token)
		req.SetBody(payload)
		require.NoError(t, ingress.Do(req, resp))
		return resp.StatusCode()
	}
	return g
}

// newTask asks the upstream for a fresh completed task through the gateway.
func (g *configStorePushGateway) newTask(t *testing.T, transport string, config *a2a.SendMessageConfig) a2a.TaskID {
	t.Helper()
	result, err := g.send(transport, config)
	require.NoError(t, err)
	task, ok := result.(*a2a.Task)
	require.True(t, ok, "send returned %T, want task", result)
	return task.ID
}

// send sends one message through the gateway with the given config.
func (g *configStorePushGateway) send(transport string, config *a2a.SendMessageConfig) (a2a.SendMessageResult, error) {
	return g.clients[transport].SendMessage(context.Background(), &a2a.SendMessageRequest{Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("hi")), Config: config})
}

// upstreamToken returns the gateway-minted ingress token the upstream holds
// for one push config of the task, or "" when the upstream has none. The
// callback URL the upstream holds names the agent by its ID.
func (g *configStorePushGateway) upstreamToken(t *testing.T, taskID a2a.TaskID, configID string) string {
	t.Helper()
	configs, err := g.upstream.List(context.Background(), taskID)
	require.NoError(t, err)
	for _, config := range configs {
		if configID == "" || config.ID == configID {
			require.Equal(t, "http://gateway/agents/a2a/"+g.agentID+agent.GatewayPushCallbackPathSuffix, config.URL)
			return config.Token
		}
	}
	return ""
}

// pushEventStatus posts one completed-status push for the task to the ingress
// as the upstream would and returns the ingress status.
func (g *configStorePushGateway) pushEventStatus(t *testing.T, token string, taskID a2a.TaskID) int {
	t.Helper()
	payload, err := json.Marshal(a2a.StreamResponse{Event: &a2a.TaskStatusUpdateEvent{TaskID: taskID, ContextID: "ctx-1", Status: a2a.TaskStatus{State: a2a.TaskStateCompleted}}})
	require.NoError(t, err)
	return g.post(token, payload)
}

// pushEvent posts one push and requires the ingress to accept it.
func (g *configStorePushGateway) pushEvent(t *testing.T, token string, taskID a2a.TaskID) {
	t.Helper()
	require.Equal(t, fasthttp.StatusAccepted, g.pushEventStatus(t, token, taskID), "the ingress must accept the push")
}

// deliveriesTo returns the deliveries received on one callback path.
func (g *configStorePushGateway) deliveriesTo(path string) []recordedPushDelivery {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []recordedPushDelivery
	for _, d := range g.received {
		if d.path == path {
			out = append(out, d)
		}
	}
	return out
}

// waitForDeliveryTo waits for the first delivery on one callback path.
func (g *configStorePushGateway) waitForDeliveryTo(t *testing.T, path string) recordedPushDelivery {
	t.Helper()
	require.Eventually(t, func() bool { return len(g.deliveriesTo(path)) > 0 }, 10*time.Second, 10*time.Millisecond, "no delivery reached %s", path)
	return g.deliveriesTo(path)[0]
}

// pushDeliveryRow is the persisted outcome of one queued delivery.
type pushDeliveryRow struct {
	Status    string
	Attempts  int
	LastError string
}

// waitForFirstAttempt waits until the delivery queued for one task has been
// attempted at least once and returns its row.
func (g *configStorePushGateway) waitForFirstAttempt(t *testing.T, taskID a2a.TaskID) pushDeliveryRow {
	t.Helper()
	var row pushDeliveryRow
	require.Eventually(t, func() bool {
		row = pushDeliveryRow{}
		err := g.store.DB().Raw(`SELECT status, attempts, last_error FROM config_agent_push_deliveries WHERE agent_id = ? AND task_id = ?`, g.agentID, string(taskID)).Scan(&row).Error
		return err == nil && row.Attempts > 0
	}, 10*time.Second, 10*time.Millisecond, "the delivery for %s was never attempted", taskID)
	return row
}

// rawPushSecrets reads the persisted token and credentials bytes of one row.
func (g *configStorePushGateway) rawPushSecrets(t *testing.T, taskID, configID string) (token, credentials *string) {
	t.Helper()
	var row struct {
		Token           *string
		AuthCredentials *string
	}
	require.NoError(t, g.store.DB().Raw(`SELECT token, auth_credentials FROM config_agent_push_configs WHERE agent_id = ? AND task_id = ? AND config_id = ?`, g.agentID, taskID, configID).Scan(&row).Error)
	return row.Token, row.AuthCredentials
}

// pushRowCount counts the stored push configurations of the agent.
func (g *configStorePushGateway) pushRowCount(t *testing.T) int64 {
	t.Helper()
	var n int64
	require.NoError(t, g.store.DB().Table(pushVaultTable).Where("agent_id = ?", g.agentID).Count(&n).Error)
	return n
}

// registerPush registers one push callback in the explicit or embedded form
// and returns the task ID and the config ID the upstream knows it by.
func (g *configStorePushGateway) registerPush(t *testing.T, transport string, embedded bool, configID string, config a2a.PushConfig) (a2a.TaskID, string) {
	t.Helper()
	config.ID = configID
	if embedded {
		taskID := g.newTask(t, transport, &a2a.SendMessageConfig{PushConfig: &config})
		return taskID, configID
	}
	taskID := g.newTask(t, transport, nil)
	config.TaskID = taskID
	_, err := g.clients[transport].CreateTaskPushConfig(context.Background(), &config)
	require.NoError(t, err)
	return taskID, configID
}

// insertLegacyPushRow writes one push configuration row exactly as an earlier
// release stored it and returns the ingress token that authenticates it.
func (g *configStorePushGateway) insertLegacyPushRow(t *testing.T, taskID, configID, url string, token, credentials any, encryptionStatus string) string {
	t.Helper()
	ingressToken := "legacy-ingress-" + configID
	hash := sha256.Sum256([]byte(ingressToken))
	now := time.Now().UTC()
	require.NoError(t, g.store.DB().Exec(
		`INSERT INTO config_agent_push_configs (agent_id, task_id, config_id, url, tenant, token, auth_scheme, auth_credentials, ingress_token_hash, encryption_status, created_at, updated_at) VALUES (?, ?, ?, ?, '', ?, 'Bearer', ?, ?, ?, ?, ?)`,
		g.agentID, taskID, configID, url, token, credentials, hex.EncodeToString(hash[:]), encryptionStatus, now, now,
	).Error)
	return ingressToken
}

// TestAgentGatewayPushCallerSecretsRoundTripExactBytes pins, over the A2A wire
// and the real config store on a deployment without an encryption key or vault
// writes, that a new caller's push token and credentials reach the callback as
// the caller's exact bytes for both registration forms and both transports,
// however they are spelled, with no env lookup and no vault resolver call (a
// read-only vault resolver is wired and holds the referenced path).
func TestAgentGatewayPushCallerSecretsRoundTripExactBytes(t *testing.T) {
	t.Setenv(pushStoreEnvVar, pushStoreEnvValue)
	usePushEncryptionKey(t, "")
	vault := installRealContractVault(t, false)
	vault.seed("vault.client/chosen/secret", "gateway-owned-vault-secret")
	vault.seed(pushSharedTokenPath, "gateway-owned-shared-secret")
	g := startConfigStorePushGateway(t)
	forms := map[string]string{
		"env":           "env." + pushStoreEnvVar,
		"vault":         "vault.client/chosen/secret",
		"vault-shared":  pushSharedTokenPath,
		"quoted":        `"quoted-secret"`,
		"quoted-env":    `"env.` + pushStoreEnvVar + `"`,
		"upper-env":     "ENV." + pushStoreEnvVar,
		"mixed-vault":   "Vault.client/chosen/secret",
		"leading-space": " env." + pushStoreEnvVar,
		"plain":         "plain-client-secret",
	}
	i := 0
	for name, secret := range forms {
		for _, transport := range []string{"jsonrpc", "rest"} {
			for _, embedded := range []bool{false, true} {
				i++
				path := fmt.Sprintf("/cb-%d", i)
				t.Run(fmt.Sprintf("%s/%s/embedded=%v", name, transport, embedded), func(t *testing.T) {
					taskID, configID := g.registerPush(t, transport, embedded, fmt.Sprintf("cfg-%d", i), a2a.PushConfig{URL: g.callbackURL + path, Token: secret, Auth: &a2a.PushAuthInfo{Scheme: "Bearer", Credentials: secret}})
					g.pushEvent(t, g.upstreamToken(t, taskID, configID), taskID)
					got := g.waitForDeliveryTo(t, path)
					// HTTP header values drop leading whitespace; the store-level test keeps the exact bytes.
					require.Equal(t, strings.TrimLeft(secret, " "), got.token, "token must be the caller's exact bytes")
					require.Equal(t, "Bearer "+secret, got.authz, "credentials must be the caller's exact bytes")
				})
			}
		}
	}
	t.Run("no secrets", func(t *testing.T) {
		taskID, configID := g.registerPush(t, "jsonrpc", false, "cfg-none", a2a.PushConfig{URL: g.callbackURL + "/cb-none"})
		g.pushEvent(t, g.upstreamToken(t, taskID, configID), taskID)
		got := g.waitForDeliveryTo(t, "/cb-none")
		require.Equal(t, "", got.token)
		require.Equal(t, "", got.authz)
	})
	_, resolves, _ := vault.pushCalls()
	require.Zero(t, resolves, "caller push secrets must never reach the vault resolver")
	vault.mu.Lock()
	allResolves := len(vault.resolves)
	vault.mu.Unlock()
	require.Zero(t, allResolves, "caller push secrets must never reach the vault resolver, whatever path they name")
}

// TestAgentGatewayPushVaultPathTokenCannotReadAnotherCallersToken reproduces
// the cross-caller disclosure on a deployment with vault writes and an
// encryption key: a caller who registers a token and credentials equal to the
// agent's shared push vault paths must receive their own exact strings, never
// another caller's secrets, in both registration forms.
func TestAgentGatewayPushVaultPathTokenCannotReadAnotherCallersToken(t *testing.T) {
	usePushEncryptionKey(t, "push-secret-test-encryption-key")
	installRealContractVault(t, true)
	g := startConfigStorePushGateway(t)
	firstTask, firstConfig := g.registerPush(t, "jsonrpc", false, "cfg-first", a2a.PushConfig{URL: g.callbackURL + "/first", Token: "first-token", Auth: &a2a.PushAuthInfo{Scheme: "Bearer", Credentials: "first-credentials"}})
	for _, embedded := range []bool{false, true} {
		path := fmt.Sprintf("/other-caller-embedded-%v", embedded)
		t.Run(fmt.Sprintf("embedded=%v", embedded), func(t *testing.T) {
			taskID, configID := g.registerPush(t, "jsonrpc", embedded, "cfg-other-caller", a2a.PushConfig{URL: g.callbackURL + path, Token: pushSharedTokenPath, Auth: &a2a.PushAuthInfo{Scheme: "Bearer", Credentials: pushSharedCredentialsPath}})
			g.pushEvent(t, g.upstreamToken(t, taskID, configID), taskID)
			got := g.waitForDeliveryTo(t, path)
			require.NotContains(t, got.token, "first", "the first caller's token reached the other caller's callback")
			require.NotContains(t, got.authz, "first", "the first caller's credentials reached the other caller's callback")
			require.Equal(t, pushSharedTokenPath, got.token)
			require.Equal(t, "Bearer "+pushSharedCredentialsPath, got.authz)
		})
	}
	g.pushEvent(t, g.upstreamToken(t, firstTask, firstConfig), firstTask)
	got := g.waitForDeliveryTo(t, "/first")
	require.Equal(t, "first-token", got.token)
	require.Equal(t, "Bearer first-credentials", got.authz)
}

// TestAgentGatewayPushRegistrationsOnOneAgentKeepTheirOwnSecrets pins that two
// ordinary registrations on one agent, on a deployment with vault writes and
// an encryption key, each receive their own secrets.
func TestAgentGatewayPushRegistrationsOnOneAgentKeepTheirOwnSecrets(t *testing.T) {
	usePushEncryptionKey(t, "push-secret-test-encryption-key")
	installRealContractVault(t, true)
	g := startConfigStorePushGateway(t)
	for _, embedded := range []bool{false, true} {
		t.Run(fmt.Sprintf("embedded=%v", embedded), func(t *testing.T) {
			type registration struct {
				path, secret string
				taskID       a2a.TaskID
				configID     string
			}
			regs := []*registration{
				{path: fmt.Sprintf("/a-%v", embedded), secret: fmt.Sprintf("secret-a-%v", embedded)},
				{path: fmt.Sprintf("/b-%v", embedded), secret: fmt.Sprintf("secret-b-%v", embedded)},
			}
			for _, reg := range regs {
				reg.taskID, reg.configID = g.registerPush(t, "jsonrpc", embedded, "cfg"+reg.path, a2a.PushConfig{URL: g.callbackURL + reg.path, Token: reg.secret, Auth: &a2a.PushAuthInfo{Scheme: "Bearer", Credentials: reg.secret}})
			}
			for _, reg := range regs {
				g.pushEvent(t, g.upstreamToken(t, reg.taskID, reg.configID), reg.taskID)
				got := g.waitForDeliveryTo(t, reg.path)
				require.Equal(t, reg.secret, got.token, "registration %s received another registration's token", reg.path)
				require.Equal(t, "Bearer "+reg.secret, got.authz, "registration %s received another registration's credentials", reg.path)
			}
		})
	}
}

// TestAgentGatewayPushLegacyReferenceRowsAreSuspended pins that rows an
// earlier release wrote with a reference-shaped secret (env., the agent's
// shared vault paths, any other vault. path, or one such column beside a
// literal sibling) are never resolved or sent: no delivery reaches their
// callback and the delivery dead-letters at once with a message telling the
// caller to register again, carrying no secret.
func TestAgentGatewayPushLegacyReferenceRowsAreSuspended(t *testing.T) {
	t.Setenv(pushStoreEnvVar, pushStoreEnvValue)
	usePushEncryptionKey(t, "push-secret-test-encryption-key")
	vault := installRealContractVault(t, true)
	vault.seed(pushSharedTokenPath, "shared-entry-token")
	vault.seed(pushSharedCredentialsPath, "shared-entry-credentials")
	vault.seed("vault.other/secret", "other-entry-secret")
	g := startConfigStorePushGateway(t)
	rows := []struct {
		name               string
		token, credentials any
	}{
		{"env", "env." + pushStoreEnvVar, "env." + pushStoreEnvVar},
		{"vault-shared", pushSharedTokenPath, pushSharedCredentialsPath},
		{"vault-other", "vault.other/secret", nil},
		{"env-credentials-beside-literal-token", "literal-token", "env." + pushStoreEnvVar},
		{"vault-token-beside-literal-credentials", pushSharedTokenPath, "literal-credentials"},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			path := "/legacy-" + row.name
			taskID := a2a.TaskID("task-" + row.name)
			ingress := g.insertLegacyPushRow(t, string(taskID), "cfg-"+row.name, g.callbackURL+path, row.token, row.credentials, "plain_text")
			g.pushEvent(t, ingress, taskID)
			outcome := g.waitForFirstAttempt(t, taskID)
			require.Empty(t, g.deliveriesTo(path), "a legacy reference-shaped row must never be delivered")
			require.Equal(t, schemas.AgentPushDeliveryStatusDead, outcome.Status, "a suspended row dead-letters at once")
			require.Contains(t, strings.ToLower(outcome.LastError), "register", "the error must tell the caller to register again")
			require.NotContains(t, outcome.LastError, pushKeyDiagnostic, "a legacy reference is not a key problem")
			for _, secret := range []string{pushStoreEnvValue, "shared-entry-token", "shared-entry-credentials", "other-entry-secret", "literal-token", "literal-credentials"} {
				require.NotContains(t, outcome.LastError, secret)
			}
		})
	}
	_, resolves, _ := vault.pushCalls()
	require.Zero(t, resolves, "legacy push rows must never reach the vault resolver")
}

// TestAgentGatewayPushLegacyLiteralAndEncryptedRowsStillDeliver pins that rows
// an earlier release wrote as literals or as ciphertext keep working, and that
// an encrypted value whose plaintext starts with a reference prefix is sent as
// the caller's bytes.
func TestAgentGatewayPushLegacyLiteralAndEncryptedRowsStillDeliver(t *testing.T) {
	t.Setenv(pushStoreEnvVar, pushStoreEnvValue)
	usePushEncryptionKey(t, "push-secret-test-encryption-key")
	g := startConfigStorePushGateway(t)
	cipherEnv, err := encrypt.Encrypt("env." + pushStoreEnvVar)
	require.NoError(t, err)
	cipherVault, err := encrypt.Encrypt(pushSharedTokenPath)
	require.NoError(t, err)
	cipherPlain, err := encrypt.Encrypt("encrypted-legacy-secret")
	require.NoError(t, err)
	rows := []struct {
		name               string
		token, credentials string
		status             string
		wantToken, wantCrd string
	}{
		{"literal", "legacy-literal-token", "legacy-literal-credentials", "plain_text", "legacy-literal-token", "legacy-literal-credentials"},
		{"literal-upper-case-prefix", "ENV.NOT_A_REFERENCE", "Vault.not-a-reference", "plain_text", "ENV.NOT_A_REFERENCE", "Vault.not-a-reference"},
		{"literal-surrounding-quotes", `"legacy-quoted-token"`, `"legacy-quoted-credentials"`, "plain_text", "legacy-quoted-token", "legacy-quoted-credentials"},
		{"literal-interior-quotes", `legacy-"inner"-token`, `legacy-"inner"-credentials`, "plain_text", `legacy-"inner"-token`, `legacy-"inner"-credentials`},
		{"encrypted", cipherPlain, cipherPlain, "encrypted", "encrypted-legacy-secret", "encrypted-legacy-secret"},
		{"encrypted-reference-plaintext", cipherEnv, cipherVault, "encrypted", "env." + pushStoreEnvVar, pushSharedTokenPath},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			path := "/legacy-" + row.name
			taskID := a2a.TaskID("task-" + row.name)
			ingress := g.insertLegacyPushRow(t, string(taskID), "cfg-"+row.name, g.callbackURL+path, row.token, row.credentials, row.status)
			g.pushEvent(t, ingress, taskID)
			got := g.waitForDeliveryTo(t, path)
			require.Equal(t, row.wantToken, got.token)
			require.Equal(t, "Bearer "+row.wantCrd, got.authz)
		})
	}
}

// TestAgentGatewayPushStrictEncryptionStoresCiphertext pins that on a
// deployment with vault writes and an encryption key, push secrets are stored
// as ciphertext of the caller's exact bytes (never a vault reference or the
// plaintext), in both registration forms, and are delivered as those bytes.
func TestAgentGatewayPushStrictEncryptionStoresCiphertext(t *testing.T) {
	usePushEncryptionKey(t, "push-secret-test-encryption-key")
	installRealContractVault(t, true)
	g := startConfigStorePushGateway(t)
	for _, embedded := range []bool{false, true} {
		t.Run(fmt.Sprintf("embedded=%v", embedded), func(t *testing.T) {
			path := fmt.Sprintf("/strict-%v", embedded)
			token, credentials := "strict-token-"+path, "strict-credentials-"+path
			taskID, configID := g.registerPush(t, "jsonrpc", embedded, "cfg"+path, a2a.PushConfig{URL: g.callbackURL + path, Token: token, Auth: &a2a.PushAuthInfo{Scheme: "Bearer", Credentials: credentials}})
			var rawToken, rawCredentials *string
			if embedded {
				var row struct {
					Token           *string
					AuthCredentials *string
				}
				require.NoError(t, g.store.DB().Raw(`SELECT token, auth_credentials FROM config_agent_push_configs WHERE agent_id = ? AND config_id = ?`, g.agentID, configID).Scan(&row).Error)
				rawToken, rawCredentials = row.Token, row.AuthCredentials
			} else {
				rawToken, rawCredentials = g.rawPushSecrets(t, string(taskID), configID)
			}
			for want, raw := range map[string]*string{token: rawToken, credentials: rawCredentials} {
				require.NotNil(t, raw)
				require.NotEqual(t, want, *raw, "the secret is stored as plaintext")
				require.False(t, strings.HasPrefix(*raw, "vault."), "the secret is stored as a vault reference %q", *raw)
				plain, err := encrypt.Decrypt(*raw)
				require.NoError(t, err, "the stored bytes must be ciphertext under the configured key")
				require.Equal(t, want, plain)
			}
			g.pushEvent(t, g.upstreamToken(t, taskID, configID), taskID)
			got := g.waitForDeliveryTo(t, path)
			require.Equal(t, token, got.token)
			require.Equal(t, "Bearer "+credentials, got.authz)
		})
	}
}

// TestAgentGatewayPushRefusesSecretsWithoutKeyOnVaultWriteDeployment pins that
// on a deployment with vault writes and no encryption key, a secret-bearing
// registration is refused (a REST 4xx or a JSON-RPC error naming the
// encryption key), nothing is persisted, the upstream receives nothing and no
// vault write happens; a secretless registration is still allowed.
func TestAgentGatewayPushRefusesSecretsWithoutKeyOnVaultWriteDeployment(t *testing.T) {
	usePushEncryptionKey(t, "")
	vault := installRealContractVault(t, true)
	g := startConfigStorePushGateway(t)
	for _, transport := range []string{"jsonrpc", "rest"} {
		for _, embedded := range []bool{false, true} {
			for _, which := range []string{"token", "credentials"} {
				t.Run(fmt.Sprintf("%s/embedded=%v/%s", transport, embedded, which), func(t *testing.T) {
					config := a2a.PushConfig{ID: "cfg-refused", URL: g.callbackURL + "/refused"}
					if which == "token" {
						config.Token = "refused-token"
					} else {
						config.Auth = &a2a.PushAuthInfo{Scheme: "Bearer", Credentials: "refused-credentials"}
					}
					rowsBefore := g.pushRowCount(t)
					var err error
					var taskID a2a.TaskID
					if embedded {
						executionsBefore := g.executions.Load()
						_, err = g.send(transport, &a2a.SendMessageConfig{PushConfig: &config})
						require.Error(t, err, "a secret-bearing embedded registration must be refused without an encryption key")
						require.Equal(t, executionsBefore, g.executions.Load(), "a refused embedded registration must not reach the upstream")
					} else {
						taskID = g.newTask(t, transport, nil)
						config.TaskID = taskID
						_, err = g.clients[transport].CreateTaskPushConfig(context.Background(), &config)
						require.Error(t, err, "a secret-bearing registration must be refused without an encryption key")
						require.Empty(t, g.upstreamToken(t, taskID, ""), "a refused registration must not create upstream state")
					}
					require.Contains(t, strings.ToLower(err.Error()), "encryption key", "the error must name the remedy")
					require.ErrorIs(t, err, a2a.ErrInvalidParams, "the refusal must be reported as invalid params")
					if transport == "rest" {
						require.Equal(t, http.StatusBadRequest, g.restStatus.last(), "REST refusal must be a 400")
					}
					require.Equal(t, rowsBefore, g.pushRowCount(t), "nothing may be persisted")
				})
			}
		}
	}
	t.Run("secretless allowed", func(t *testing.T) {
		taskID, configID := g.registerPush(t, "jsonrpc", false, "cfg-secretless", a2a.PushConfig{URL: g.callbackURL + "/secretless"})
		g.pushEvent(t, g.upstreamToken(t, taskID, configID), taskID)
		got := g.waitForDeliveryTo(t, "/secretless")
		require.Equal(t, "", got.token)
	})
	stores, _, _ := vault.pushCalls()
	require.Zero(t, stores, "push secrets must never be written to the vault")
}

// TestAgentGatewayPushRefusedReplacementKeepsExistingRegistration pins the
// preflight: on a deployment with vault writes and no encryption key, a
// refused secret-bearing replacement of an existing registration changes
// neither the upstream registration nor the local row, and pushes with the
// existing upstream token keep being delivered.
func TestAgentGatewayPushRefusedReplacementKeepsExistingRegistration(t *testing.T) {
	for _, wrapped := range []bool{false, true} {
		t.Run(fmt.Sprintf("store-wrapper=%v", wrapped), func(t *testing.T) {
			testRefusedReplacementKeepsExistingRegistration(t, wrapped)
		})
	}
}

// testRefusedReplacementKeepsExistingRegistration runs the refused-replacement
// check with the manager given the concrete store or an embedding wrapper.
func testRefusedReplacementKeepsExistingRegistration(t *testing.T, wrapped bool) {
	usePushEncryptionKey(t, "")
	installRealContractVault(t, true)
	g := startConfigStorePushGatewayWith(t, wrapped)
	ctx := context.Background()
	for _, transport := range []string{"jsonrpc", "rest"} {
		t.Run(transport, func(t *testing.T) {
			path := "/existing-" + transport
			taskID, configID := g.registerPush(t, transport, false, "cfg-existing", a2a.PushConfig{URL: g.callbackURL + path})
			before := g.upstreamToken(t, taskID, configID)
			require.NotEmpty(t, before)
			_, err := g.clients[transport].CreateTaskPushConfig(ctx, &a2a.PushConfig{TaskID: taskID, ID: configID, URL: g.callbackURL + "/replacement", Token: "replacement-token"})
			require.Error(t, err, "the secret-bearing replacement must be refused without an encryption key")
			require.Equal(t, before, g.upstreamToken(t, taskID, configID), "a refused replacement must leave the upstream registration unchanged")
			stored, err := g.store.GetAgentPushConfig(ctx, g.agentID, string(taskID), configID)
			require.NoError(t, err)
			require.NotNil(t, stored)
			require.Equal(t, g.callbackURL+path, stored.URL, "a refused replacement must leave the local row unchanged")
			g.pushEvent(t, before, taskID)
			g.waitForDeliveryTo(t, path)
		})
	}
}

// TestAgentGatewayPushWrongKeySuspendsWithKeyDiagnostic pins that a row whose
// ciphertext the current key cannot open (key replaced or removed) is never
// sent: the push is accepted, and the delivery dead-letters at once with the
// key diagnostic, distinct from the legacy-reference message.
func TestAgentGatewayPushWrongKeySuspendsWithKeyDiagnostic(t *testing.T) {
	for name, nextKey := range map[string]string{"replaced": "another-push-secret-test-key", "removed": ""} {
		t.Run(name, func(t *testing.T) {
			usePushEncryptionKey(t, "push-secret-test-encryption-key")
			g := startConfigStorePushGateway(t)
			taskID, configID := g.registerPush(t, "jsonrpc", false, "cfg-key", a2a.PushConfig{URL: g.callbackURL + "/key", Token: "key-token", Auth: &a2a.PushAuthInfo{Scheme: "Bearer", Credentials: "key-credentials"}})
			upstream := g.upstreamToken(t, taskID, configID)
			usePushEncryptionKey(t, nextKey)
			require.Equal(t, fasthttp.StatusAccepted, g.pushEventStatus(t, upstream, taskID), "the ingress must accept a push for a row whose secrets cannot be opened")
			outcome := g.waitForFirstAttempt(t, taskID)
			require.Empty(t, g.deliveriesTo("/key"))
			require.Equal(t, schemas.AgentPushDeliveryStatusDead, outcome.Status)
			require.Contains(t, outcome.LastError, pushKeyDiagnostic)
		})
	}
}

// TestAgentGatewayPushOneBadColumnNeverSendsItsSibling pins that when one
// secret column cannot be decrypted, the other is never sent alone: no
// delivery reaches the callback and the delivery dead-letters with the key
// diagnostic.
func TestAgentGatewayPushOneBadColumnNeverSendsItsSibling(t *testing.T) {
	usePushEncryptionKey(t, "push-secret-test-encryption-key")
	g := startConfigStorePushGateway(t)
	for _, column := range []string{"token", "auth_credentials"} {
		t.Run(column, func(t *testing.T) {
			path := "/bad-" + column
			taskID, configID := g.registerPush(t, "jsonrpc", false, "cfg-bad-"+column, a2a.PushConfig{URL: g.callbackURL + path, Token: "sibling-token", Auth: &a2a.PushAuthInfo{Scheme: "Bearer", Credentials: "sibling-credentials"}})
			require.NoError(t, g.store.DB().Exec("UPDATE config_agent_push_configs SET "+column+" = ? WHERE agent_id = ? AND task_id = ? AND config_id = ?", "bm90LXRoZS1jaXBoZXJ0ZXh0LW9mLWFueXRoaW5n", g.agentID, string(taskID), configID).Error)
			require.Equal(t, fasthttp.StatusAccepted, g.pushEventStatus(t, g.upstreamToken(t, taskID, configID), taskID), "the ingress must accept the push")
			outcome := g.waitForFirstAttempt(t, taskID)
			require.Empty(t, g.deliveriesTo(path), "the readable sibling must never be sent alone")
			require.Equal(t, schemas.AgentPushDeliveryStatusDead, outcome.Status)
			require.Contains(t, outcome.LastError, pushKeyDiagnostic)
			require.NotContains(t, outcome.LastError, "sibling-")
		})
	}
}

// TestAgentGatewayPushMakesNoVaultCallsForPushColumns pins that on a
// deployment with vault writes and an encryption key, the whole push lifecycle
// (explicit and embedded registration, delivery, protocol get, list and
// delete, management list, agent delete) makes zero vault store, resolve and
// remove calls for push configuration paths.
func TestAgentGatewayPushMakesNoVaultCallsForPushColumns(t *testing.T) {
	usePushEncryptionKey(t, "push-secret-test-encryption-key")
	vault := installRealContractVault(t, true)
	g := startConfigStorePushGateway(t)
	ctx := context.Background()
	explicitTask, explicitConfig := g.registerPush(t, "jsonrpc", false, "cfg-explicit", a2a.PushConfig{URL: g.callbackURL + "/explicit", Token: "explicit-token", Auth: &a2a.PushAuthInfo{Scheme: "Bearer", Credentials: "explicit-credentials"}})
	embeddedTask, embeddedConfig := g.registerPush(t, "rest", true, "cfg-embedded", a2a.PushConfig{URL: g.callbackURL + "/embedded", Token: "embedded-token", Auth: &a2a.PushAuthInfo{Scheme: "Basic", Credentials: "embedded-credentials"}})
	g.pushEvent(t, g.upstreamToken(t, explicitTask, explicitConfig), explicitTask)
	g.pushEvent(t, g.upstreamToken(t, embeddedTask, embeddedConfig), embeddedTask)
	g.waitForDeliveryTo(t, "/explicit")
	g.waitForDeliveryTo(t, "/embedded")
	_, err := g.clients["jsonrpc"].GetTaskPushConfig(ctx, &a2a.GetTaskPushConfigRequest{TaskID: explicitTask, ID: explicitConfig})
	require.NoError(t, err)
	_, err = g.clients["jsonrpc"].ListTaskPushConfigs(ctx, &a2a.ListTaskPushConfigRequest{TaskID: explicitTask})
	require.NoError(t, err)
	_, _, err = g.runtime.ListAgentPushConfigs(ctx, schemas.AgentPushConfigQuery{AgentIDs: []string{g.agentID}, Limit: 25})
	require.NoError(t, err)
	require.NoError(t, g.clients["jsonrpc"].DeleteTaskPushConfig(ctx, &a2a.DeleteTaskPushConfigRequest{TaskID: explicitTask, ID: explicitConfig}))
	require.NoError(t, g.config.ConfigStore.DeleteAgentRegistration(ctx, g.agentID))
	require.NoError(t, (&liveAgentManager{config: g.config, runtime: g.runtime}).RemoveAgentRegistration(ctx, g.agentID))
	stores, resolves, removes := vault.pushCalls()
	require.Zero(t, stores, "push secrets must never be written to the vault")
	require.Zero(t, resolves, "push secrets must never be read from the vault")
	require.Zero(t, removes, "push secrets must never be removed from the vault")
}

// pushSecretColumnRead matches a SELECT that loads every column or a push
// secret column.
var pushSecretColumnRead = regexp.MustCompile("(?i)select\\s+\\*|\\btoken\\b|auth_credentials")

// TestAgentGatewayPushMetadataReadsLoadNoSecretColumns pins that protocol get
// and list, the management list and the ingress lookup read push
// configuration metadata only: none of their queries selects the token or
// callback credentials columns.
func TestAgentGatewayPushMetadataReadsLoadNoSecretColumns(t *testing.T) {
	for _, wrapped := range []bool{false, true} {
		t.Run(fmt.Sprintf("store-wrapper=%v", wrapped), func(t *testing.T) {
			testMetadataReadsLoadNoSecretColumns(t, wrapped)
		})
	}
}

// testMetadataReadsLoadNoSecretColumns runs the metadata projection check with
// the manager given the concrete store or an embedding wrapper.
func testMetadataReadsLoadNoSecretColumns(t *testing.T, wrapped bool) {
	usePushEncryptionKey(t, "push-secret-test-encryption-key")
	g := startConfigStorePushGatewayWith(t, wrapped)
	ctx := context.Background()
	taskID, configID := g.registerPush(t, "jsonrpc", false, "cfg-meta", a2a.PushConfig{URL: g.callbackURL + "/meta", Token: "meta-token", Auth: &a2a.PushAuthInfo{Scheme: "Bearer", Credentials: "meta-credentials"}})
	upstream := g.upstreamToken(t, taskID, configID)

	var mu sync.Mutex
	var phase string
	captured := map[string][]string{}
	require.NoError(t, g.store.DB().Callback().Query().After("gorm:query").Register("test:capture_push_selects", func(tx *gorm.DB) {
		if tx.Statement == nil || tx.Statement.Table != pushVaultTable {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if phase != "" {
			captured[phase] = append(captured[phase], tx.Statement.SQL.String())
		}
	}))
	setPhase := func(p string) {
		mu.Lock()
		phase = p
		mu.Unlock()
	}

	setPhase("protocol get")
	_, err := g.clients["jsonrpc"].GetTaskPushConfig(ctx, &a2a.GetTaskPushConfigRequest{TaskID: taskID, ID: configID})
	require.NoError(t, err)
	setPhase("protocol list")
	_, err = g.clients["jsonrpc"].ListTaskPushConfigs(ctx, &a2a.ListTaskPushConfigRequest{TaskID: taskID})
	require.NoError(t, err)
	setPhase("management list")
	_, _, err = g.runtime.ListAgentPushConfigs(ctx, schemas.AgentPushConfigQuery{AgentIDs: []string{g.agentID}, Limit: 25})
	require.NoError(t, err)
	setPhase("ingress")
	g.pushEvent(t, upstream, taskID)
	setPhase("")
	g.waitForDeliveryTo(t, "/meta")

	mu.Lock()
	defer mu.Unlock()
	for _, p := range []string{"protocol get", "protocol list", "management list", "ingress"} {
		require.NotEmpty(t, captured[p], "%s: no push configuration query was captured", p)
		for _, sql := range captured[p] {
			if p == "ingress" && !strings.Contains(sql, "ingress_token_hash") {
				continue // the relay's delivery read may overlap the ingress phase
			}
			require.False(t, pushSecretColumnRead.MatchString(sql), "%s loads secret columns: %s", p, sql)
		}
	}
}
