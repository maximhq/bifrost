package agent

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
	a2agrpc "github.com/a2aproject/a2a-go/v2/a2agrpc/v1"
	a2apb "github.com/a2aproject/a2a-go/v2/a2apb/v1"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
)

const (
	exchangedBearer = "Bearer exchanged-token"
	callerIdPToken  = "caller-idp-token"
)

// fakeTokenExchanger records every exchange and eviction and answers with a
// fixed token or error.
type fakeTokenExchanger struct {
	mu            sync.Mutex
	err           error
	exchanges     []schemas.TokenExchangeTarget
	subjects      []string
	evicted       []schemas.TokenExchangeTarget
	evictedAgents []string
}

func (f *fakeTokenExchanger) GetExchangedAccessToken(ctx *schemas.BifrostContext, target schemas.TokenExchangeTarget) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.exchanges = append(f.exchanges, target)
	subject, _ := ctx.Value(schemas.BifrostContextKeyExchangeSubjectToken).(string)
	f.subjects = append(f.subjects, subject)
	if f.err != nil {
		return "", f.err
	}
	return "exchanged-token", nil
}

func (f *fakeTokenExchanger) EvictExchangedToken(_ *schemas.BifrostContext, target schemas.TokenExchangeTarget) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.evicted = append(f.evicted, target)
}

func (f *fakeTokenExchanger) EvictUserTokensByAgent(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.evictedAgents = append(f.evictedAgents, name)
}

func (f *fakeTokenExchanger) setErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

// take returns and clears the exchanges, their subjects and the per-caller
// evictions recorded so far.
func (f *fakeTokenExchanger) take() ([]schemas.TokenExchangeTarget, []string, []schemas.TokenExchangeTarget) {
	f.mu.Lock()
	defer f.mu.Unlock()
	exchanges, subjects, evicted := f.exchanges, f.subjects, f.evicted
	f.exchanges, f.subjects, f.evicted = nil, nil, nil
	return exchanges, subjects, evicted
}

func (f *fakeTokenExchanger) agentEvictions() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.evictedAgents...)
}

func tokenExchangeAuth() *schemas.UpstreamAuth {
	return &schemas.UpstreamAuth{Type: schemas.MCPAuthTypeTokenExchange, TokenExchange: &schemas.TokenExchangeConfig{Audience: "api://agent", ClientID: schemas.NewSecretVar("exchange-app")}}
}

// upstreamCall is one protocol call an upstream agent received.
type upstreamCall struct {
	method        string
	authorization string
}

// exchangeUpstream is an upstream agent that records the Authorization of every
// protocol call and answers each with success, or with fail when it is set.
type exchangeUpstream struct {
	mu    sync.Mutex
	calls []upstreamCall
	fail  error
}

func (u *exchangeUpstream) record(ctx context.Context, method string) error {
	authorization := ""
	if callCtx, ok := a2asrv.CallContextFrom(ctx); ok {
		if values, ok := callCtx.ServiceParams().Get("authorization"); ok && len(values) > 0 {
			authorization = values[0]
		}
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.calls = append(u.calls, upstreamCall{method: method, authorization: authorization})
	return u.fail
}

func (u *exchangeUpstream) take() []upstreamCall {
	u.mu.Lock()
	defer u.mu.Unlock()
	calls := u.calls
	u.calls = nil
	return calls
}

func (u *exchangeUpstream) GetTask(ctx context.Context, req *a2a.GetTaskRequest) (*a2a.Task, error) {
	if err := u.record(ctx, "GetTask"); err != nil {
		return nil, err
	}
	return &a2a.Task{ID: req.ID, ContextID: "context", Status: a2a.TaskStatus{State: a2a.TaskStateCompleted}}, nil
}

func (u *exchangeUpstream) ListTasks(ctx context.Context, _ *a2a.ListTasksRequest) (*a2a.ListTasksResponse, error) {
	if err := u.record(ctx, "ListTasks"); err != nil {
		return nil, err
	}
	return &a2a.ListTasksResponse{}, nil
}

func (u *exchangeUpstream) CancelTask(ctx context.Context, req *a2a.CancelTaskRequest) (*a2a.Task, error) {
	if err := u.record(ctx, "CancelTask"); err != nil {
		return nil, err
	}
	return &a2a.Task{ID: req.ID, ContextID: "context", Status: a2a.TaskStatus{State: a2a.TaskStateCanceled}}, nil
}

func (u *exchangeUpstream) SendMessage(ctx context.Context, _ *a2a.SendMessageRequest) (a2a.SendMessageResult, error) {
	if err := u.record(ctx, "SendMessage"); err != nil {
		return nil, err
	}
	return a2a.NewMessage(a2a.MessageRoleAgent, a2a.NewTextPart("ok")), nil
}

func (u *exchangeUpstream) stream(ctx context.Context, method string) iter.Seq2[a2a.Event, error] {
	err := u.record(ctx, method)
	return func(yield func(a2a.Event, error) bool) {
		if err != nil {
			yield(nil, err)
			return
		}
		yield(&a2a.Task{ID: "task", ContextID: "context", Status: a2a.TaskStatus{State: a2a.TaskStateCompleted}}, nil)
	}
}

func (u *exchangeUpstream) SendStreamingMessage(ctx context.Context, _ *a2a.SendMessageRequest) iter.Seq2[a2a.Event, error] {
	return u.stream(ctx, "SendStreamingMessage")
}

func (u *exchangeUpstream) SubscribeToTask(ctx context.Context, _ *a2a.SubscribeToTaskRequest) iter.Seq2[a2a.Event, error] {
	return u.stream(ctx, "SubscribeToTask")
}

func (u *exchangeUpstream) GetTaskPushConfig(ctx context.Context, _ *a2a.GetTaskPushConfigRequest) (*a2a.PushConfig, error) {
	return nil, u.record(ctx, "GetTaskPushConfig")
}

func (u *exchangeUpstream) ListTaskPushConfigs(ctx context.Context, _ *a2a.ListTaskPushConfigRequest) (*a2a.ListTaskPushConfigResponse, error) {
	return nil, u.record(ctx, "ListTaskPushConfigs")
}

func (u *exchangeUpstream) CreateTaskPushConfig(ctx context.Context, config *a2a.PushConfig) (*a2a.PushConfig, error) {
	if err := u.record(ctx, "CreateTaskPushConfig"); err != nil {
		return nil, err
	}
	created := *config
	return &created, nil
}

func (u *exchangeUpstream) DeleteTaskPushConfig(ctx context.Context, _ *a2a.DeleteTaskPushConfigRequest) error {
	return u.record(ctx, "DeleteTaskPushConfig")
}

func (u *exchangeUpstream) GetExtendedAgentCard(ctx context.Context, _ *a2a.GetExtendedAgentCardRequest) (*a2a.AgentCard, error) {
	if err := u.record(ctx, "GetExtendedAgentCard"); err != nil {
		return nil, err
	}
	return &a2a.AgentCard{
		Name: "extended", Description: "extended card", Version: "1",
		SupportedInterfaces: []*a2a.AgentInterface{a2a.NewAgentInterface("https://upstream.example/rpc", a2a.TransportProtocolJSONRPC)},
		DefaultInputModes:   []string{"text/plain"}, DefaultOutputModes: []string{"text/plain"},
		Skills: []a2a.AgentSkill{{ID: "skill", Name: "skill", Description: "skill", Tags: []string{"skill"}}},
	}, nil
}

// serveUpstreamAgent serves handler over one upstream transport and returns its
// card URL and the origin the runtime credential is sent to. wrap, when set,
// fronts the HTTP protocol endpoint.
func serveUpstreamAgent(t *testing.T, transport a2a.TransportProtocol, handler a2asrv.RequestHandler, wrap func(http.Handler) http.Handler) (string, string) {
	t.Helper()
	if wrap == nil {
		wrap = func(next http.Handler) http.Handler { return next }
	}
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	origin := server.URL
	var iface *a2a.AgentInterface
	switch transport {
	case a2a.TransportProtocolJSONRPC:
		mux.Handle("/rpc", wrap(a2asrv.NewJSONRPCHandler(handler)))
		iface = a2a.NewAgentInterface(server.URL+"/rpc", transport)
	case a2a.TransportProtocolHTTPJSON:
		mux.Handle("/rest/", wrap(http.StripPrefix("/rest", a2asrv.NewRESTHandler(handler))))
		iface = a2a.NewAgentInterface(server.URL+"/rest", transport)
	case a2a.TransportProtocolGRPC:
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		grpcServer := grpc.NewServer()
		a2apb.RegisterA2AServiceServer(grpcServer, a2agrpc.NewHandler(handler))
		go grpcServer.Serve(listener) //nolint:errcheck
		t.Cleanup(grpcServer.Stop)
		origin = "http://" + listener.Addr().String()
		iface = a2a.NewAgentInterface(origin, transport)
	}
	card := &a2a.AgentCard{Name: "upstream", Version: "1", SupportedInterfaces: []*a2a.AgentInterface{iface}, Capabilities: a2a.AgentCapabilities{Streaming: true, PushNotifications: true, ExtendedAgentCard: true}}
	mux.Handle(agentCardPath, a2asrv.NewStaticAgentCardHandler(card))
	return server.URL + agentCardPath, origin
}

// withCaller stamps what the transport's authentication leaves on a request
// authenticated with an identity-provider token: the token to exchange and the
// accepted credential.
func withCaller(ctx context.Context) context.Context {
	ctx = context.WithValue(ctx, schemas.BifrostContextKeyExchangeSubjectToken, callerIdPToken)
	return context.WithValue(ctx, schemas.BifrostContextKeyAcceptedCredential, schemas.AcceptedBifrostCredential{Header: "Authorization", Value: "Bearer " + callerIdPToken})
}

// gatewayBindings returns an SDK client for each downstream binding of the named
// agent, each request carrying the caller identity withCaller stamps.
func gatewayBindings(t *testing.T, m *Manager, name string) map[string]*a2aclient.Client {
	return gatewayBindingsAs(t, m, name, withCaller)
}

// gatewayBindingsAs is gatewayBindings with the caller identity caller stamps.
func gatewayBindingsAs(t *testing.T, m *Manager, name string, caller func(context.Context) context.Context) map[string]*a2aclient.Client {
	t.Helper()
	authenticated := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(caller(r.Context())))
		})
	}
	protocol, ok := m.ProtocolHandler(name)
	require.True(t, ok)
	jsonProxy := httptest.NewServer(authenticated(protocol))
	t.Cleanup(jsonProxy.Close)
	jsonClient, err := a2aclient.NewFromEndpoints(context.Background(), []*a2a.AgentInterface{a2a.NewAgentInterface(jsonProxy.URL, a2a.TransportProtocolJSONRPC)}, a2aclient.WithJSONRPCTransport(http.DefaultClient))
	require.NoError(t, err)
	t.Cleanup(func() { _ = jsonClient.Destroy() })

	rest, ok := m.RESTHandler(name)
	require.True(t, ok)
	restProxy := httptest.NewServer(authenticated(rest))
	t.Cleanup(restProxy.Close)
	restClient, err := a2aclient.NewFromEndpoints(context.Background(), []*a2a.AgentInterface{a2a.NewAgentInterface(restProxy.URL, a2a.TransportProtocolHTTPJSON)}, a2aclient.WithRESTTransport(http.DefaultClient))
	require.NoError(t, err)
	t.Cleanup(func() { _ = restClient.Destroy() })

	requestHandler, ok := m.A2ARequestHandler(name)
	require.True(t, ok)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	grpcProxy := grpc.NewServer(
		grpc.ChainUnaryInterceptor(func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
			return next(withGRPCCaller(ctx, caller), req)
		}),
		grpc.ChainStreamInterceptor(func(srv any, stream grpc.ServerStream, _ *grpc.StreamServerInfo, next grpc.StreamHandler) error {
			return next(srv, &callerStream{ServerStream: stream, caller: caller})
		}),
	)
	a2apb.RegisterA2AServiceServer(grpcProxy, a2agrpc.NewHandler(requestHandler))
	go grpcProxy.Serve(listener) //nolint:errcheck
	t.Cleanup(grpcProxy.Stop)
	grpcClient, err := a2aclient.NewFromEndpoints(context.Background(), []*a2a.AgentInterface{a2a.NewAgentInterface(listener.Addr().String(), a2a.TransportProtocolGRPC)}, a2agrpc.WithGRPCTransport(grpc.WithTransportCredentials(insecure.NewCredentials())))
	require.NoError(t, err)
	t.Cleanup(func() { _ = grpcClient.Destroy() })

	return map[string]*a2aclient.Client{"JSON-RPC": jsonClient, "HTTP+JSON": restClient, "gRPC": grpcClient}
}

type callerStream struct {
	grpc.ServerStream
	caller func(context.Context) context.Context
}

func (s *callerStream) Context() context.Context {
	return withGRPCCaller(s.ServerStream.Context(), s.caller)
}

// withGRPCCaller stamps caller on a gRPC call, which the transport's
// authentication also strips of the transport-owned pseudo-headers.
func withGRPCCaller(ctx context.Context, caller func(context.Context) context.Context) context.Context {
	md, _ := metadata.FromIncomingContext(ctx)
	md = md.Copy()
	md.Delete(":authority")
	return caller(metadata.NewIncomingContext(ctx, md))
}

// saveFailingPushStore fails push-config saves while fail is set, so a create
// rolls the upstream registration back.
type saveFailingPushStore struct {
	*memoryPushStore
	fail atomic.Bool
}

func (s *saveFailingPushStore) SaveAgentPushConfig(ctx context.Context, config *schemas.AgentPushConfig) error {
	if s.fail.Load() {
		return errors.New("save failed")
	}
	return s.memoryPushStore.SaveAgentPushConfig(ctx, config)
}

// PrepareAgentPushConfig returns a save that fails while fail is set, so an
// explicit registration rolls its upstream create back.
func (s *saveFailingPushStore) PrepareAgentPushConfig(config *schemas.AgentPushConfig) (func(ctx context.Context) error, error) {
	return func(ctx context.Context) error { return s.SaveAgentPushConfig(ctx, config) }, nil
}

// tokenExchangeGateway registers agent "tasks" with token_exchange runtime auth
// in front of upstream, served over transport.
func tokenExchangeGateway(t *testing.T, transport a2a.TransportProtocol, upstream a2asrv.RequestHandler, exchanger TokenExchanger, req CreateRequest, configs ...ManagerConfig) (*Manager, *saveFailingPushStore) {
	t.Helper()
	cardURL, origin := serveUpstreamAgent(t, transport, upstream, nil)
	store := &saveFailingPushStore{memoryPushStore: newMemoryPushStore()}
	config := ManagerConfig{PrivateAllowlistProvider: func() []string { return []string{"127.0.0.1"} }, TokenExchanger: exchanger}
	if len(configs) > 0 {
		config.PluginPipelineAcquire, config.PluginPipelineRelease = configs[0].PluginPipelineAcquire, configs[0].PluginPipelineRelease
	}
	m, err := NewManager(context.Background(), store, nil, "http://gateway", nil, config)
	require.NoError(t, err)
	t.Cleanup(m.Close)
	req.Name, req.AgentCardURL, req.CredentialOrigins = "tasks", cardURL, []string{origin}
	if req.RuntimeAuth == nil {
		req.RuntimeAuth = tokenExchangeAuth()
	}
	_, err = m.Create(context.Background(), req)
	require.NoError(t, err)
	return m, store
}

// The exchanged token is the target's: kind agent, the agent's name as both ID
// and label, its token_exchange block, and its public-target restriction.
func TestTokenExchangeTargetIsTheAgent(t *testing.T) {
	auth := tokenExchangeAuth()
	for _, requirePublic := range []bool{false, true} {
		config := runtimeConfigFromRegistration(schemas.AgentRegistration{Name: "billing", RuntimeAuth: auth, RequirePublicTarget: requirePublic})

		require.Equal(t, schemas.TokenExchangeTarget{
			Kind: schemas.UpstreamKindAgent, ID: "billing", Name: "billing", Config: auth.TokenExchange, RequirePublicTarget: requirePublic,
		}, config.tokenExchangeTarget())
	}
}

// Every proxied operation, on every downstream binding and upstream transport,
// sends the caller's exchanged token upstream and never the caller's own
// identity-provider token, with the default and a restrictive caller header
// allowlist and with the accepted credential forwarded. Push-config reads are
// answered locally and exchange nothing; a push create rolled back after a
// failed save deletes upstream with the exchanged token too.
func TestTokenExchangeAuthorizesEveryOperationOnEveryBinding(t *testing.T) {
	for _, upstreamTransport := range []a2a.TransportProtocol{a2a.TransportProtocolJSONRPC, a2a.TransportProtocolHTTPJSON, a2a.TransportProtocolGRPC} {
		for listName, lists := range map[string]CreateRequest{
			"default lists":     {},
			"restrictive lists": {AllowedCallerHeaders: schemas.WhiteList{"authorization", "x-tenant"}},
		} {
			upstream := &exchangeUpstream{}
			exchanger := &fakeTokenExchanger{}
			lists.ForwardAcceptedCredential = true
			m, store := tokenExchangeGateway(t, upstreamTransport, upstream, exchanger, lists)
			exchanges, _, _ := exchanger.take()
			require.Empty(t, exchanges, "discovery never exchanges")
			for binding, client := range gatewayBindings(t, m, "tasks") {
				t.Run(fmt.Sprintf("%s to %s with %s", binding, upstreamTransport, listName), func(t *testing.T) {
					upstream.take()
					exchanger.take()
					ctx := a2aclient.AttachServiceParams(context.Background(), a2aclient.ServiceParams{"authorization": {"Bearer " + callerIdPToken}, "x-tenant": {"acme"}})
					drain := func(events iter.Seq2[a2a.Event, error]) {
						for _, err := range events {
							require.NoError(t, err)
						}
					}
					operations := []struct {
						name     string
						upstream []string
						run      func() error
					}{
						{"SendMessage", []string{"SendMessage"}, func() error {
							_, err := client.SendMessage(ctx, &a2a.SendMessageRequest{Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("hi"))})
							return err
						}},
						{"SendStreamingMessage", []string{"SendStreamingMessage"}, func() error {
							drain(client.SendStreamingMessage(ctx, &a2a.SendMessageRequest{Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("hi"))}))
							return nil
						}},
						{"SubscribeToTask", []string{"SubscribeToTask"}, func() error {
							drain(client.SubscribeToTask(ctx, &a2a.SubscribeToTaskRequest{ID: "task"}))
							return nil
						}},
						{"GetTask", []string{"GetTask"}, func() error { _, err := client.GetTask(ctx, &a2a.GetTaskRequest{ID: "task"}); return err }},
						{"ListTasks", []string{"ListTasks"}, func() error { _, err := client.ListTasks(ctx, &a2a.ListTasksRequest{}); return err }},
						{"CancelTask", []string{"CancelTask"}, func() error { _, err := client.CancelTask(ctx, &a2a.CancelTaskRequest{ID: "task"}); return err }},
						{"GetExtendedAgentCard", []string{"GetExtendedAgentCard"}, func() error {
							_, err := client.GetExtendedAgentCard(ctx, &a2a.GetExtendedAgentCardRequest{})
							return err
						}},
						{"CreateTaskPushConfig", []string{"CreateTaskPushConfig"}, func() error {
							_, err := client.CreateTaskPushConfig(ctx, &a2a.PushConfig{TaskID: "task", ID: "cfg", URL: "http://client.example/callback"})
							return err
						}},
						{"GetTaskPushConfig", nil, func() error {
							_, err := client.GetTaskPushConfig(ctx, &a2a.GetTaskPushConfigRequest{TaskID: "task", ID: "cfg"})
							return err
						}},
						{"ListTaskPushConfigs", nil, func() error {
							_, err := client.ListTaskPushConfigs(ctx, &a2a.ListTaskPushConfigRequest{TaskID: "task"})
							return err
						}},
						{"DeleteTaskPushConfig", []string{"DeleteTaskPushConfig"}, func() error {
							return client.DeleteTaskPushConfig(ctx, &a2a.DeleteTaskPushConfigRequest{TaskID: "task", ID: "cfg"})
						}},
						{"CreateTaskPushConfig rolled back", []string{"CreateTaskPushConfig", "DeleteTaskPushConfig"}, func() error {
							store.fail.Store(true)
							defer store.fail.Store(false)
							_, err := client.CreateTaskPushConfig(ctx, &a2a.PushConfig{TaskID: "task", ID: "rolled-back", URL: "http://client.example/callback"})
							require.Error(t, err)
							return nil
						}},
					}
					for _, operation := range operations {
						require.NoError(t, operation.run(), operation.name)
						calls := upstream.take()
						exchanges, subjects, _ := exchanger.take()
						methods := make([]string, 0, len(calls))
						for _, call := range calls {
							methods = append(methods, call.method)
							require.Equal(t, exchangedBearer, call.authorization, "%s %s carries the exchanged token, never the caller's", operation.name, call.method)
						}
						require.Equal(t, operation.upstream, nilIfEmpty(methods), operation.name)
						if operation.upstream == nil {
							require.Empty(t, exchanges, "%s is answered locally and exchanges nothing", operation.name)
							continue
						}
						require.NotEmpty(t, exchanges, operation.name)
						for i := range exchanges {
							require.Equal(t, "tasks", exchanges[i].ID)
							require.Equal(t, callerIdPToken, subjects[i], "the caller's identity-provider token is the subject")
						}
					}
				})
			}
		}
	}
}

func nilIfEmpty(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	return values
}

// An exchange failure reaches every binding as its native A2A error, the
// upstream is never called, and nothing is evicted.
func TestTokenExchangeFailuresMapToNativeErrors(t *testing.T) {
	upstream := &exchangeUpstream{}
	exchanger := &fakeTokenExchanger{}
	m, _ := tokenExchangeGateway(t, a2a.TransportProtocolJSONRPC, upstream, exchanger, CreateRequest{})
	for _, test := range []struct {
		name string
		err  error
		want error
	}{
		{"missing subject", schemas.ErrExchangeSubjectTokenMissing, a2a.ErrUnauthenticated},
		{"expired stored sign-in", schemas.ErrStoredSignInExpired, a2a.ErrUnauthenticated},
		{"subject rejected", &schemas.TokenExchangeRejectedError{Detail: "invalid_grant", SubjectRejected: true}, a2a.ErrUnauthenticated},
		{"exchange client refused", &schemas.TokenExchangeRejectedError{Detail: "unauthorized_client"}, a2a.ErrUnauthorized},
		{"request refused", fmt.Errorf("exchange: %w", schemas.ErrTokenExchangeRefused), a2a.ErrUnauthorized},
		{"identity provider unavailable", schemas.ErrTokenExchangeUnavailable, a2a.ErrInternalError},
		{"transient failure", errors.New("connection reset"), a2a.ErrInternalError},
	} {
		exchanger.setErr(test.err)
		for binding, client := range gatewayBindings(t, m, "tasks") {
			t.Run(test.name+" on "+binding, func(t *testing.T) {
				_, err := client.SendMessage(context.Background(), &a2a.SendMessageRequest{Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("hi"))})
				require.ErrorIs(t, err, test.want)
				var streamErr error
				for _, err := range client.SendStreamingMessage(context.Background(), &a2a.SendMessageRequest{Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("hi"))}) {
					if err != nil {
						streamErr = err
					}
				}
				require.ErrorIs(t, streamErr, test.want, "the stream ends with the exchange failure")
				require.Empty(t, upstream.take(), "no token, no upstream call")
				_, _, evicted := exchanger.take()
				require.Empty(t, evicted, "an exchange failure evicts nothing")
			})
		}
	}
}

// An upstream 401 evicts the caller's exchanged token for the agent once and
// is not retried, on every upstream transport and for streams.
func TestUpstreamUnauthorizedEvictsTheExchangedTokenWithoutRetry(t *testing.T) {
	unauthorized := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusUnauthorized) })
	}
	for _, test := range []struct {
		name      string
		transport a2a.TransportProtocol
		wrap      func(http.Handler) http.Handler
	}{
		{"JSON-RPC error", a2a.TransportProtocolJSONRPC, nil},
		{"JSON-RPC HTTP 401", a2a.TransportProtocolJSONRPC, unauthorized},
		{"HTTP+JSON error", a2a.TransportProtocolHTTPJSON, nil},
		{"gRPC", a2a.TransportProtocolGRPC, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &exchangeUpstream{}
			exchanger := &fakeTokenExchanger{}
			cardURL, origin := serveUpstreamAgent(t, test.transport, upstream, test.wrap)
			m, err := NewManager(context.Background(), &memoryStore{regs: map[string]schemas.AgentRegistration{}}, nil, "http://gateway", nil, ManagerConfig{PrivateAllowlistProvider: func() []string { return []string{"127.0.0.1"} }, TokenExchanger: exchanger})
			require.NoError(t, err)
			t.Cleanup(m.Close)
			_, err = m.Create(context.Background(), CreateRequest{Name: "tasks", AgentCardURL: cardURL, CredentialOrigins: []string{origin}, RuntimeAuth: tokenExchangeAuth()})
			require.NoError(t, err)
			upstream.fail = a2a.ErrUnauthenticated
			client := gatewayBindings(t, m, "tasks")["JSON-RPC"]

			_, err = client.SendMessage(context.Background(), &a2a.SendMessageRequest{Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("hi"))})
			require.Error(t, err)
			exchanges, _, evicted := exchanger.take()
			require.Len(t, exchanges, 1, "the request is not retried")
			require.Len(t, evicted, 1)
			require.Equal(t, schemas.TokenExchangeTarget{Kind: schemas.UpstreamKindAgent, ID: "tasks", Name: "tasks", Config: evicted[0].Config}, evicted[0])
			require.Equal(t, "api://agent", evicted[0].Config.Audience)
			if test.wrap == nil {
				require.Len(t, upstream.take(), 1)
			}

			var streamErr error
			for _, err := range client.SendStreamingMessage(context.Background(), &a2a.SendMessageRequest{Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("hi"))}) {
				streamErr = err
			}
			require.Error(t, streamErr)
			exchanges, _, evicted = exchanger.take()
			require.Len(t, exchanges, 1)
			require.Len(t, evicted, 1, "a stream ending in 401 evicts once")
		})
	}
}

// A request governance denies never exchanges.
func TestGovernanceDenialMakesNoExchange(t *testing.T) {
	var order []string
	denier := &recordingA2APlugin{name: "governance", order: &order, shortCircuit: &schemas.A2APluginShortCircuit{Error: &schemas.BifrostError{StatusCode: schemas.Ptr(http.StatusForbidden), Error: &schemas.ErrorField{Message: "denied"}}}}
	pipeline := &fakePipeline{plugins: []*recordingA2APlugin{denier}}
	upstream := &exchangeUpstream{}
	exchanger := &fakeTokenExchanger{}
	m, _ := tokenExchangeGateway(t, a2a.TransportProtocolJSONRPC, upstream, exchanger, CreateRequest{}, ManagerConfig{
		PluginPipelineAcquire: func() PluginPipeline { return pipeline },
		PluginPipelineRelease: func(PluginPipeline) {},
	})
	client := gatewayBindings(t, m, "tasks")["JSON-RPC"]
	_, err := client.SendMessage(context.Background(), &a2a.SendMessageRequest{Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("hi"))})
	require.ErrorIs(t, err, a2a.ErrUnauthorized)
	exchanges, _, _ := exchanger.take()
	require.Empty(t, exchanges)
	require.Empty(t, upstream.take())
}

// Without a token exchanger a token_exchange agent fails closed with Internal.
func TestTokenExchangeWithoutExchangerFailsClosed(t *testing.T) {
	upstream := &exchangeUpstream{}
	m, _ := tokenExchangeGateway(t, a2a.TransportProtocolJSONRPC, upstream, nil, CreateRequest{})
	for binding, client := range gatewayBindings(t, m, "tasks") {
		t.Run(binding, func(t *testing.T) {
			_, err := client.SendMessage(context.Background(), &a2a.SendMessageRequest{Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("hi"))})
			require.ErrorIs(t, err, a2a.ErrInternalError)
		})
	}
	require.Empty(t, upstream.take())
}

// Updating, reloading or removing an agent evicts every caller's exchanged
// token for it.
func TestAgentChangesEvictExchangedTokens(t *testing.T) {
	exchanger := &fakeTokenExchanger{}
	m, _ := tokenExchangeGateway(t, a2a.TransportProtocolJSONRPC, &exchangeUpstream{}, exchanger, CreateRequest{})
	view, err := m.Get(context.Background(), "tasks")
	require.NoError(t, err)
	require.Empty(t, exchanger.agentEvictions())

	// Each change evicts before it returns; the runtime it replaced is evicted
	// once more after it drains, so a request it was still serving cannot leave
	// a token from the old settings behind.
	evicts := func(step string, change func() error) {
		t.Helper()
		before := len(exchanger.agentEvictions())
		require.NoError(t, change(), step)
		require.Greater(t, len(exchanger.agentEvictions()), before, step)
		// The drain may already have run, so count both evictions from before.
		require.Eventually(t, func() bool { return len(exchanger.agentEvictions()) >= before+2 }, 5*time.Second, 10*time.Millisecond,
			"%s: the replaced runtime is evicted again once drained", step)
		for _, name := range exchanger.agentEvictions()[before:] {
			require.Equal(t, "tasks", name, step)
		}
	}
	evicts("update", func() error {
		_, err := m.Update(context.Background(), "tasks", UpdateRequest{AgentCardURL: &view.AgentCardURL, Enabled: boolPtr(true), RuntimeAuth: view.RuntimeAuth, CredentialOrigins: view.CredentialOrigins})
		return err
	})
	evicts("reload of one registration", func() error {
		_, err := m.ReloadRegistration(context.Background(), "tasks")
		return err
	})
	evicts("full reload", func() error { return m.Reload(context.Background()) })
	evicts("runtime removal", func() error { m.RemoveRuntime("tasks"); return nil })

	before := len(exchanger.agentEvictions())
	_, err = m.ReloadRegistration(context.Background(), "missing")
	require.Error(t, err)
	require.Equal(t, []string{"missing"}, exchanger.agentEvictions()[before:], "a reload whose read fails still evicts")

	before = len(exchanger.agentEvictions())
	require.NoError(t, m.Delete(context.Background(), "tasks"))
	require.Equal(t, []string{"tasks"}, exchanger.agentEvictions()[before:], "delete of a registration with no runtime left")
}

// token_exchange is a runtime auth only, needs a valid block, and cannot be
// overridden by the accepted credential; the block is refused on other types.
func TestTokenExchangeRegistrationValidation(t *testing.T) {
	base := CreateRequest{Name: "tasks", AgentCardURL: "https://agent.example/card"}
	for _, test := range []struct {
		name string
		edit func(*CreateRequest)
		want string
	}{
		{"discovery", func(r *CreateRequest) { r.DiscoveryAuth = tokenExchangeAuth() }, "discovery_auth cannot use token_exchange: agent card discovery has no caller identity to exchange"},
		{"missing block", func(r *CreateRequest) { r.RuntimeAuth = &schemas.UpstreamAuth{Type: schemas.MCPAuthTypeTokenExchange} }, "token_exchange.audience is required"},
		{"missing client", func(r *CreateRequest) {
			r.RuntimeAuth = &schemas.UpstreamAuth{Type: schemas.MCPAuthTypeTokenExchange, TokenExchange: &schemas.TokenExchangeConfig{Audience: "api://agent"}}
		}, "token_exchange.client_id is required unless use_idp_credentials is set"},
		{"override", func(r *CreateRequest) {
			r.RuntimeAuth = tokenExchangeAuth()
			r.ForwardAcceptedCredential, r.ForwardAcceptedCredentialOverridesAuth = true, true
		}, "forward_accepted_credential_overrides_auth cannot be used with token_exchange runtime auth: the caller's credential would replace the exchanged token"},
		{"block on another type", func(r *CreateRequest) {
			r.RuntimeAuth = &schemas.UpstreamAuth{Type: schemas.MCPAuthTypeNone, TokenExchange: tokenExchangeAuth().TokenExchange}
		}, "token_exchange can only be set when the auth type is token_exchange"},
	} {
		t.Run(test.name, func(t *testing.T) {
			req := base
			test.edit(&req)
			_, err := normalize(req)
			require.EqualError(t, err, test.want)
		})
	}
	req := base
	req.RuntimeAuth = tokenExchangeAuth()
	req.ForwardAcceptedCredential = true
	_, err := normalize(req)
	require.NoError(t, err, "forwarding the accepted credential alongside the exchanged token is allowed")

	_, err = (&Manager{}).Inspect(context.Background(), "", InspectRequest{AgentCardURL: "https://agent.example/card", DiscoveryAuth: tokenExchangeAuth()})
	require.ErrorIs(t, err, ErrInvalidRegistration)
}

// Discovery never uses a caller's credential: resolving discovery auth of type
// token_exchange or per_user_oauth is refused without calling the provider,
// and an unknown auth type is an error rather than a panic.
func TestResolveAuthHeadersRefusesExchangeOutsideRuntimeAndUnknownTypes(t *testing.T) {
	exchanger := &fakeTokenExchanger{}
	m := &Manager{tokenExchanger: exchanger}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	_, err := m.resolveAuthHeaders(ctx, tokenExchangeAuth(), upstreamCredentialID("tasks", "discovery"), runtimeCall{})
	require.EqualError(t, err, "token_exchange upstream auth applies only to runtime auth")
	exchanges, _, _ := exchanger.take()
	require.Empty(t, exchanges)

	_, err = m.resolveAuthHeaders(ctx, &schemas.UpstreamAuth{Type: schemas.MCPAuthTypePerUserOauth}, upstreamCredentialID("tasks", "discovery"), runtimeCall{})
	require.EqualError(t, err, "per_user_oauth upstream auth applies only to runtime auth")

	_, err = m.resolveAuthHeaders(ctx, &schemas.UpstreamAuth{Type: schemas.MCPAuthTypePerUserHeaders}, upstreamCredentialID("tasks", "runtime"), runtimeCall{})
	require.EqualError(t, err, `unsupported Agent Gateway upstream auth type "per_user_headers"`)
}

// An update that echoes masked token_exchange secrets keeps the stored ones, a
// masked secret with nothing stored is refused, and a changed resource target
// needs the resource credential resent.
func TestUpdatePreservesMaskedTokenExchangeSecrets(t *testing.T) {
	upstream, _, _ := fixture(t, nil, nil)
	t.Cleanup(upstream.Close)
	store := &memoryStore{regs: map[string]schemas.AgentRegistration{}}
	m, err := NewManager(context.Background(), store, nil, "http://gateway", nil, ManagerConfig{PrivateAllowlistProvider: func() []string { return []string{"127.0.0.1"} }})
	require.NoError(t, err)
	t.Cleanup(m.Close)
	cardURL := upstream.URL + agentCardPath
	idjag := &schemas.UpstreamAuth{Type: schemas.MCPAuthTypeTokenExchange, TokenExchange: &schemas.TokenExchangeConfig{
		Audience: "https://as.example", Profile: schemas.TokenExchangeProfileIDJAG, ClientID: schemas.NewSecretVar("exchange-app"), ClientSecret: schemas.NewSecretVar("exchange-secret"),
		ResourceClientID: schemas.NewSecretVar("resource-app"), ResourceClientSecret: schemas.NewSecretVar("resource-secret"),
	}}
	_, err = m.Create(context.Background(), CreateRequest{Name: "tasks", AgentCardURL: cardURL, RuntimeAuth: idjag})
	require.NoError(t, err)
	view, err := m.Get(context.Background(), "tasks")
	require.NoError(t, err)
	require.True(t, view.RuntimeAuth.TokenExchange.HasMaskedSecrets())

	update := func(auth *schemas.UpstreamAuth) error {
		_, err := m.Update(context.Background(), "tasks", UpdateRequest{AgentCardURL: &cardURL, Enabled: boolPtr(true), RuntimeAuth: auth})
		return err
	}
	require.NoError(t, update(view.RuntimeAuth.Redacted()))
	stored := store.regs["tasks"].RuntimeAuth.TokenExchange
	require.Equal(t, "exchange-app", stored.ClientID.GetValue())
	require.Equal(t, "exchange-secret", stored.ClientSecret.GetValue())
	require.Equal(t, "resource-app", stored.ResourceClientID.GetValue())
	require.Equal(t, "resource-secret", stored.ResourceClientSecret.GetValue())

	moved := view.RuntimeAuth.Redacted()
	moved.TokenExchange.Audience = "https://other-as.example"
	require.ErrorContains(t, update(moved), "token_exchange.resource_client_secret and resource_private_key must be resent explicitly when audience, resource_token_endpoint or resource_assertion_audience changes")
	moved.TokenExchange.ResourceClientSecret = schemas.NewSecretVar("new-resource-secret")
	require.NoError(t, update(moved))
	require.Equal(t, "new-resource-secret", store.regs["tasks"].RuntimeAuth.TokenExchange.ResourceClientSecret.GetValue())
	require.Equal(t, "resource-app", store.regs["tasks"].RuntimeAuth.TokenExchange.ResourceClientID.GetValue())

	_, err = m.Create(context.Background(), CreateRequest{Name: "plain", AgentCardURL: cardURL})
	require.NoError(t, err)
	_, err = m.Update(context.Background(), "plain", UpdateRequest{AgentCardURL: &cardURL, Enabled: boolPtr(true), RuntimeAuth: tokenExchangeAuth().Redacted()})
	require.ErrorContains(t, err, "cannot preserve missing upstream token_exchange credentials")
}
