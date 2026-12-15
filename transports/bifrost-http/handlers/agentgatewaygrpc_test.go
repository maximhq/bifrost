package handlers

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	a2apb "github.com/a2aproject/a2a-go/v2/a2apb/v1"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/tracing"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib/libtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

// TestAgentGatewayGRPCTraceContext checks the shared trace setup used by unary and streaming RPCs.
func TestAgentGatewayGRPCTraceContext(t *testing.T) {
	for _, tc := range []struct {
		name, session, harness, parent, wantSession string
	}{
		{name: "explicit", session: " session-1 ", harness: "harness", parent: "00-0123456789abcdef0123456789abcdef-0123456789abcdef-01", wantSession: "session-1"},
		{name: "harness fallback", harness: "harness", wantSession: "harness"},
		{name: "oversized explicit", session: strings.Repeat("s", schemas.MaxSessionIDLength+1), harness: "harness"},
		{name: "invalid parent", parent: "invalid"},
		{name: "absent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := tracing.NewTraceStore(time.Minute, nil)
			defer store.Stop()
			tracer := tracing.NewTracer(store, nil, nil)
			defer tracer.Stop()
			server := &AgentGatewayGRPCServer{tracing: NewTracingMiddleware(tracer)}
			ctx, finish := server.startTrace(grpcTestContext(metadata.Pairs("x-bf-session-id", tc.session, "x-claude-code-session-id", tc.harness, "traceparent", tc.parent, "x-request-id", "grpc-test")), "/a2a.SendMessage")
			id := ctx.Value(schemas.BifrostContextKeyTraceID).(string)
			trace := store.GetTrace(id)
			require.NotNil(t, trace)
			require.Equal(t, tc.wantSession, schemas.TraceSessionID(trace.Attributes))
			require.Equal(t, "grpc-test", ctx.Value(schemas.BifrostContextKeyRequestID))
			if tc.name == "explicit" {
				require.Equal(t, "0123456789abcdef0123456789abcdef", trace.TraceID)
				require.Equal(t, "0123456789abcdef", trace.RootSpan.ParentID)
				require.Equal(t, trace.TraceID, ctx.Value(schemas.BifrostContextKeyExportTraceID))
			} else {
				require.Empty(t, trace.ParentID)
			}
			finish(nil)
		})
	}
}

// BenchmarkAgentGatewayGRPCTraceContext measures trace setup and completion with and without metadata.
func BenchmarkAgentGatewayGRPCTraceContext(b *testing.B) {
	for _, withMetadata := range []bool{false, true} {
		name := "empty"
		ctx := context.Background()
		if withMetadata {
			name = "correlated"
			ctx = metadata.NewIncomingContext(ctx, metadata.Pairs("x-bf-session-id", "benchmark", "traceparent", "00-0123456789abcdef0123456789abcdef-0123456789abcdef-01"))
		}
		b.Run(name, func(b *testing.B) {
			store := tracing.NewTraceStore(time.Minute, nil)
			defer store.Stop()
			tracer := tracing.NewTracer(store, nil, nil)
			defer tracer.Stop()
			server := &AgentGatewayGRPCServer{tracing: NewTracingMiddleware(tracer)}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				_, finish := server.startTrace(ctx, "/a2a.SendMessage")
				finish(nil)
			}
		})
	}
}

func grpcTestContext(md metadata.MD) context.Context {
	return metadata.NewIncomingContext(context.Background(), md)
}

func TestAgentGatewayGRPCStopForcesActiveStreamsAfterDeadline(t *testing.T) {
	started := make(chan struct{})
	grpcServer := grpc.NewServer()
	grpcServer.RegisterService(&grpc.ServiceDesc{
		ServiceName: "test.Blocking",
		HandlerType: (*interface{})(nil),
		Streams: []grpc.StreamDesc{{
			StreamName:    "Stream",
			ServerStreams: true,
			Handler: func(_ any, stream grpc.ServerStream) error {
				close(started)
				<-stream.Context().Done()
				return stream.Context().Err()
			},
		}},
	}, struct{}{})

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go func() { _ = grpcServer.Serve(listener) }()

	conn, err := grpc.DialContext(t.Context(), listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	defer conn.Close()
	stream, err := conn.NewStream(t.Context(), &grpc.StreamDesc{ServerStreams: true}, "/test.Blocking/Stream")
	require.NoError(t, err)
	require.NoError(t, stream.SendMsg(&emptypb.Empty{}))
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for stream to start")
	}

	server := &AgentGatewayGRPCServer{server: grpcServer}
	stopped := make(chan struct{})
	go func() {
		server.stop(10 * time.Millisecond)
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("gRPC stop did not force-close the active stream")
	}
}

func TestAgentGatewayGRPCAuthorityRouting(t *testing.T) {
	server := &AgentGatewayGRPCServer{baseDomain: "a2a.bifrost.example"}
	for _, tc := range []struct {
		name      string
		authority string
		wantName  string
	}{
		{"host and port", "accounting-agent.a2a.bifrost.example:9090", "accounting-agent"},
		{"host only", "accounting-agent.a2a.bifrost.example", "accounting-agent"},
		{"uppercase host", "Accounting-Agent.A2A.Bifrost.Example:9090", "accounting-agent"},
		{"trailing dot", "accounting-agent.a2a.bifrost.example.:9090", "accounting-agent"},
		{"foreign domain", "accounting-agent.other.example:9090", ""},
		{"base domain itself", "a2a.bifrost.example:9090", ""},
		{"nested label", "x.accounting-agent.a2a.bifrost.example:9090", ""},
		{"missing authority", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			md := metadata.MD{}
			if tc.authority != "" {
				md.Set(":authority", tc.authority)
			}
			name, err := server.agentNameFromAuthority(grpcTestContext(md))
			if tc.wantName == "" {
				require.Equal(t, codes.NotFound, status.Code(err))
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.wantName, name)
		})
	}
}

func TestResolveVirtualKeyFromGRPCMetadata(t *testing.T) {
	for _, tc := range []struct {
		name     string
		md       metadata.MD
		wantKey  string
		wantFrom string
	}{
		{"canonical verbatim", metadata.Pairs("x-bf-vk", "anything"), "anything", "x-bf-vk"},
		{"bearer with prefix", metadata.Pairs("authorization", "Bearer sk-bf-one"), "sk-bf-one", "authorization"},
		{"bearer without prefix ignored", metadata.Pairs("authorization", "Bearer upstream-token"), "", ""},
		{"x-api-key with prefix", metadata.Pairs("x-api-key", "sk-bf-two"), "sk-bf-two", "x-api-key"},
		{"alias without prefix ignored", metadata.Pairs("x-api-key", "provider-key"), "", ""},
		{"canonical beats bearer", metadata.Pairs("x-bf-vk", "sk-bf-one", "authorization", "Bearer sk-bf-two"), "sk-bf-one", "x-bf-vk"},
		{"empty", metadata.MD{}, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key, from := resolveVirtualKeyFromGRPCMetadata(tc.md)
			require.Equal(t, tc.wantKey, key)
			require.Equal(t, tc.wantFrom, from)
		})
	}
}

func TestSanitizeGRPCMetadataDropsTransportAndCredentialKeys(t *testing.T) {
	md := metadata.MD{
		":authority":    {"agent.a2a.example:9090"},
		"grpc-timeout":  {"5S"},
		"x-bf-vk":       {"sk-bf-one"},
		"a2a-version":   {"1.0"},
		"authorization": {"Bearer upstream-token"},
		"x-custom":      {"kept"},
	}
	cleaned := sanitizeGRPCMetadata(md, "authorization")
	require.Equal(t, metadata.MD{"x-custom": {"kept"}}, cleaned)

	// When no credential was consumed, upstream credentials survive.
	cleaned = sanitizeGRPCMetadata(md, "")
	require.Equal(t, metadata.MD{"authorization": {"Bearer upstream-token"}, "x-custom": {"kept"}}, cleaned)
}

func TestAgentGatewayGRPCAuthenticate(t *testing.T) {
	active := true
	vk := &tables.TableVirtualKey{ID: "vk-1", Value: *schemas.NewSecretVar("sk-bf-one"), IsActive: &active}
	store := &agentAuthStore{
		byID:    map[string]*tables.TableVirtualKey{"vk-1": vk},
		byValue: map[string]*tables.TableVirtualKey{"sk-bf-one": vk},
	}
	newServer := func(enforce bool) *AgentGatewayGRPCServer {
		return &AgentGatewayGRPCServer{
			config:     libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{EnforceAuthOnInference: enforce}}),
			validator:  &agentAuthCache{store: store},
			baseDomain: "a2a.example",
		}
	}

	for _, tc := range []struct {
		name   string
		header string
		value  string
	}{
		{"canonical", "x-bf-vk", "sk-bf-one"},
		{"authorization alias", "authorization", "Bearer sk-bf-one"},
		{"x-api-key alias", "x-api-key", "sk-bf-one"},
		{"x-goog-api-key alias", "x-goog-api-key", "sk-bf-one"},
		{"api-key alias", "api-key", "sk-bf-one"},
	} {
		t.Run("accepted virtual key via "+tc.name+" is captured and stripped", func(t *testing.T) {
			authedCtx, cancel, err := newServer(true).authenticate(grpcTestContext(metadata.Pairs(tc.header, tc.value, "x-custom", "kept")))
			require.NoError(t, err)
			defer cancel()
			require.Equal(t, "sk-bf-one", authedCtx.Value(schemas.BifrostContextKeyVirtualKey))
			require.Equal(t, schemas.AcceptedBifrostCredential{Header: tc.header, Value: tc.value}, authedCtx.Value(schemas.BifrostContextKeyAcceptedCredential))
			require.Nil(t, authedCtx.Value(schemas.BifrostContextKeyExchangeSubjectToken), "a virtual key is never an identity to exchange")
			md, ok := metadata.FromIncomingContext(authedCtx)
			require.True(t, ok)
			require.Empty(t, md.Get(tc.header))
			require.Equal(t, []string{"kept"}, md.Get("x-custom"))
		})
	}

	t.Run("invalid selected credential never falls back", func(t *testing.T) {
		ctx := grpcTestContext(metadata.Pairs("x-bf-vk", "sk-bf-wrong"))
		_, _, err := newServer(false).authenticate(ctx)
		require.Equal(t, codes.Unauthenticated, status.Code(err))
	})

	t.Run("validated user authorization is captured and stripped", func(t *testing.T) {
		server := newServer(true)
		server.identityResolver = func(_ context.Context, credential string) (AgentGatewayIdentity, bool) {
			return AgentGatewayIdentity{UserID: "user-1"}, credential == "Bearer valid-jwt"
		}
		authedCtx, cancel, err := server.authenticate(grpcTestContext(metadata.Pairs("authorization", "Bearer valid-jwt")))
		require.NoError(t, err)
		defer cancel()
		require.Equal(t, "user-1", authedCtx.Value(schemas.BifrostContextKeyUserID))
		require.Equal(t, schemas.AcceptedBifrostCredential{Header: "authorization", Value: "Bearer valid-jwt"}, authedCtx.Value(schemas.BifrostContextKeyAcceptedCredential))
		require.Equal(t, "valid-jwt", authedCtx.Value(schemas.BifrostContextKeyExchangeSubjectToken), "the accepted identity token is the token-exchange subject")
		md, ok := metadata.FromIncomingContext(authedCtx)
		require.True(t, ok)
		require.Empty(t, md.Get("authorization"))
		require.Nil(t, authedCtx.Value(schemas.BifrostContextKeyUserName))
		require.Nil(t, authedCtx.Value(schemas.BifrostContextKeyCallingAgentClientID))
		require.Nil(t, authedCtx.Value(schemas.BifrostContextKeyCallingAgentName))
	})

	for _, tc := range []struct {
		name     string
		linkedTo string
		wantName any
	}{
		{"linked calling agent", "client-a", "planner"},
		{"calling client no agent links", "client-b", nil},
	} {
		t.Run("user with a "+tc.name+" records it", func(t *testing.T) {
			server := newServer(true)
			server.config.LiveStore = liveStoreWithLinkedAgent(t, "planner", tc.linkedTo, server.config.ClientSettings())
			server.identityResolver = func(context.Context, string) (AgentGatewayIdentity, bool) {
				return AgentGatewayIdentity{UserID: "user-1", UserName: "User One", CallingClientID: "client-a"}, true
			}
			authedCtx, cancel, err := server.authenticate(grpcTestContext(metadata.Pairs("authorization", "Bearer valid-jwt")))
			require.NoError(t, err)
			defer cancel()
			require.Equal(t, "user-1", authedCtx.Value(schemas.BifrostContextKeyUserID))
			require.Equal(t, "User One", authedCtx.Value(schemas.BifrostContextKeyUserName))
			require.Equal(t, "client-a", authedCtx.Value(schemas.BifrostContextKeyCallingAgentClientID))
			require.Equal(t, tc.wantName, authedCtx.Value(schemas.BifrostContextKeyCallingAgentName))
		})
	}

	t.Run("virtual key with an identity token exchanges nothing", func(t *testing.T) {
		server := newServer(true)
		server.identityResolver = func(context.Context, string) (AgentGatewayIdentity, bool) {
			return AgentGatewayIdentity{UserID: "user-1", CallingClientID: "client-a"}, true
		}
		authedCtx, cancel, err := server.authenticate(grpcTestContext(metadata.Pairs("x-bf-vk", "sk-bf-one", "authorization", "Bearer valid-jwt")))
		require.NoError(t, err)
		defer cancel()
		require.Equal(t, "sk-bf-one", authedCtx.Value(schemas.BifrostContextKeyVirtualKey))
		require.Nil(t, authedCtx.Value(schemas.BifrostContextKeyExchangeSubjectToken))
		require.Nil(t, authedCtx.Value(schemas.BifrostContextKeyUserName))
		require.Nil(t, authedCtx.Value(schemas.BifrostContextKeyCallingAgentClientID))
		require.Nil(t, authedCtx.Value(schemas.BifrostContextKeyCallingAgentName))
	})

	t.Run("explicit invalid virtual key never falls back to resolver", func(t *testing.T) {
		server := newServer(false)
		server.identityResolver = func(context.Context, string) (AgentGatewayIdentity, bool) {
			return AgentGatewayIdentity{UserID: "user-1", CallingClientID: "client-a"}, true
		}
		ctx := grpcTestContext(metadata.Pairs("x-bf-vk", "sk-bf-wrong", "authorization", "Bearer valid-jwt"))
		_, _, err := server.authenticate(ctx)
		require.Equal(t, codes.Unauthenticated, status.Code(err))
	})

	t.Run("anonymous rejected while enforcement is on", func(t *testing.T) {
		_, _, err := newServer(true).authenticate(grpcTestContext(metadata.MD{}))
		require.Equal(t, codes.Unauthenticated, status.Code(err))
	})

	t.Run("anonymous allowed while enforcement is off", func(t *testing.T) {
		authedCtx, cancel, err := newServer(false).authenticate(grpcTestContext(metadata.MD{}))
		require.NoError(t, err)
		defer cancel()
		require.Nil(t, authedCtx.Value(schemas.BifrostContextKeyVirtualKey))
	})
}

// TestAgentGatewayGRPCRequiresExternalURL rejects unary and streaming traffic before routing or authentication.
func TestAgentGatewayGRPCRequiresExternalURL(t *testing.T) {
	s := &AgentGatewayGRPCServer{config: libtest.WithSettings(t, &lib.Config{}, libtest.Settings{})}
	called := false
	_, err := s.unaryAuth(context.Background(), nil, &grpc.UnaryServerInfo{}, func(context.Context, any) (any, error) { called = true; return nil, nil })
	require.Equal(t, codes.Unavailable, status.Code(err))
	require.False(t, called)
	err = s.streamAuth(nil, &authenticatedServerStream{ctx: context.Background()}, &grpc.StreamServerInfo{}, func(any, grpc.ServerStream) error {
		called = true
		return nil
	})
	require.Equal(t, codes.Unavailable, status.Code(err))
	require.False(t, called)
	_, cancel, err := s.intercept(context.Background(), "/a2a.v1.A2AService/SendMessage")
	require.Nil(t, cancel)
	require.Equal(t, codes.Unavailable, status.Code(err))
}

func TestAgentGatewayGRPCRecordsAuthenticationRefusals(t *testing.T) {
	active := true
	vk := &tables.TableVirtualKey{ID: "vk-1", Value: *schemas.NewSecretVar("sk-bf-one"), IsActive: &active}
	store := &agentAuthStore{
		byID:    map[string]*tables.TableVirtualKey{"vk-1": vk},
		byValue: map[string]*tables.TableVirtualKey{"sk-bf-one": vk},
	}
	gateway := newRefusalGateway(t, false, nil)
	traceStore := tracing.NewTraceStore(time.Minute, nil)
	t.Cleanup(traceStore.Stop)
	tracer := tracing.NewTracer(traceStore, nil, nil)
	t.Cleanup(tracer.Stop)
	newServer := func(validator AgentGatewayVirtualKeyValidator) *AgentGatewayGRPCServer {
		return &AgentGatewayGRPCServer{
			runtime:    gateway.manager,
			config:     gateway.config,
			validator:  validator,
			baseDomain: "a2a.example",
			tracing:    NewTracingMiddleware(tracer),
		}
	}
	call := func(s *AgentGatewayGRPCServer, agentName, fullMethod string, pairs ...string) error {
		md := metadata.Pairs(append([]string{":authority", agentName + ".a2a.example:9090", "x-request-id", "grpc-req"}, pairs...)...)
		called := false
		_, err := s.unaryAuth(grpcTestContext(md), nil, &grpc.UnaryServerInfo{FullMethod: fullMethod}, func(context.Context, any) (any, error) {
			called = true
			return nil, nil
		})
		require.False(t, called, "a refused RPC never reaches the handler")
		return err
	}
	requireRefusal := func(t *testing.T, err error, requestType schemas.A2ARequestType, reason schemas.AuthenticationRefusalReason) {
		t.Helper()
		assert.Equal(t, codes.Unauthenticated, status.Code(err))
		assert.Equal(t, "authentication required", status.Convert(err).Message())
		refusals := gateway.pipeline.takeRefusals()
		require.Len(t, refusals, 1)
		refusal := refusals[0]
		assert.Equal(t, requestType, refusal.requestType)
		assert.Equal(t, refusalGatewayAgent, refusal.agentName)
		require.NotNil(t, refusal.err.StatusCode)
		assert.Equal(t, fasthttp.StatusUnauthorized, *refusal.err.StatusCode)
		require.NotNil(t, refusal.err.Type)
		assert.Equal(t, string(reason), *refusal.err.Type)
		assert.Equal(t, string(a2a.TransportProtocolGRPC), refusal.values[schemas.BifrostContextKeyA2ADownstreamTransport])
		assert.Equal(t, "grpc-req", refusal.values[schemas.BifrostContextKeyRequestID])
		assert.NotNil(t, refusal.values[schemas.BifrostContextKeyTraceID], "the refusal is recorded in the RPC's trace")
		for _, key := range identityKeys {
			assert.Nil(t, refusal.values[key], key)
		}
	}

	t.Run("missing credential under enforcement is recorded for each method", func(t *testing.T) {
		for fullMethod, requestType := range map[string]schemas.A2ARequestType{
			a2apb.A2AService_SendMessage_FullMethodName:                      schemas.A2ARequestTypeSendMessage,
			a2apb.A2AService_SendStreamingMessage_FullMethodName:             schemas.A2ARequestTypeSendStreamingMessage,
			a2apb.A2AService_GetTask_FullMethodName:                          schemas.A2ARequestTypeGetTask,
			a2apb.A2AService_ListTasks_FullMethodName:                        schemas.A2ARequestTypeListTasks,
			a2apb.A2AService_CancelTask_FullMethodName:                       schemas.A2ARequestTypeCancelTask,
			a2apb.A2AService_SubscribeToTask_FullMethodName:                  schemas.A2ARequestTypeSubscribeToTask,
			a2apb.A2AService_CreateTaskPushNotificationConfig_FullMethodName: schemas.A2ARequestTypeCreateTaskPushConfig,
			a2apb.A2AService_GetTaskPushNotificationConfig_FullMethodName:    schemas.A2ARequestTypeGetTaskPushConfig,
			a2apb.A2AService_ListTaskPushNotificationConfigs_FullMethodName:  schemas.A2ARequestTypeListTaskPushConfigs,
			a2apb.A2AService_GetExtendedAgentCard_FullMethodName:             schemas.A2ARequestTypeGetExtendedAgentCard,
			a2apb.A2AService_DeleteTaskPushNotificationConfig_FullMethodName: schemas.A2ARequestTypeDeleteTaskPushConfig,
		} {
			t.Run(fullMethod, func(t *testing.T) {
				requireRefusal(t, call(newServer(&agentAuthCache{store: store}), refusalGatewayAgent, fullMethod), requestType, schemas.AuthenticationRefusalCredentialRequired)
			})
		}
	})

	t.Run("invalid key is recorded as credential_invalid", func(t *testing.T) {
		err := call(newServer(&agentAuthCache{store: store}), refusalGatewayAgent, a2apb.A2AService_SendMessage_FullMethodName, "x-bf-vk", "sk-bf-wrong")
		requireRefusal(t, err, schemas.A2ARequestTypeSendMessage, schemas.AuthenticationRefusalCredentialInvalid)
	})

	t.Run("a key without a validator is recorded as authentication_unavailable", func(t *testing.T) {
		err := call(newServer(nil), refusalGatewayAgent, a2apb.A2AService_SendMessage_FullMethodName, "x-bf-vk", "sk-bf-one")
		requireRefusal(t, err, schemas.A2ARequestTypeSendMessage, schemas.AuthenticationRefusalAuthenticationUnavailable)
	})

	t.Run("unknown agent is NotFound and records nothing", func(t *testing.T) {
		err := call(newServer(&agentAuthCache{store: store}), "no-such-agent", a2apb.A2AService_SendMessage_FullMethodName)
		assert.Equal(t, codes.NotFound, status.Code(err))
		assert.Empty(t, gateway.pipeline.takeRefusals())
	})

	t.Run("unknown method records nothing", func(t *testing.T) {
		err := call(newServer(&agentAuthCache{store: store}), refusalGatewayAgent, "/lf.a2a.v1.A2AService/NoSuchMethod")
		assert.Equal(t, codes.Unauthenticated, status.Code(err))
		assert.Empty(t, gateway.pipeline.takeRefusals())
	})

	t.Run("an admitted RPC records no refusal", func(t *testing.T) {
		md := metadata.Pairs(":authority", refusalGatewayAgent+".a2a.example:9090", "x-bf-vk", "sk-bf-one")
		authedCtx, cancel, err := newServer(&agentAuthCache{store: store}).intercept(grpcTestContext(md), a2apb.A2AService_SendMessage_FullMethodName)
		require.NoError(t, err)
		require.NotNil(t, authedCtx)
		cancel()
		assert.Empty(t, gateway.pipeline.takeRefusals())
	})
}
