package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/fasthttp/router"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/livestore/registry"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/handlers"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib/libtest"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"gorm.io/gorm"
)

// agentGatewayTestConfig is a config over a new config store and its live store, with the public
// A2A URL the protocol routes need and the loopback address allowed, so a test upstream on it can
// be registered.
func agentGatewayTestConfig(t *testing.T) *lib.Config {
	t.Helper()
	SetLogger(noopTestLogger{})
	handlers.SetLogger(noopTestLogger{})
	lib.SetLogger(noopTestLogger{})
	return libtest.WithProviders(t, libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{
		A2AExternalClientURL: schemas.NewSecretVar("https://bifrost.example.com"),
		A2APrivateAllowlist:  []string{"127.0.0.1"},
	}}), nil, nil)
}

// agentGatewayTestServer builds the agent gateway over config as boot does, with its routes on a
// router of their own, and shuts its client down when the test ends.
func agentGatewayTestServer(t *testing.T, config *lib.Config) *BifrostHTTPServer {
	t.Helper()
	s := &BifrostHTTPServer{Config: config, Router: router.New()}
	buildAgentClient(t, s)
	require.NoError(t, s.RegisterAgentGatewayRoutes(nil, nil, nil))
	return s
}

// buildAgentClient builds the server's client as Bootstrap does, with the agent runtime the server
// asks for (AgentsConfig), which builds the agents the live store holds, and shuts it down when the
// test ends.
func buildAgentClient(t *testing.T, server *BifrostHTTPServer) {
	t.Helper()
	client, err := bifrost.Init(context.Background(), schemas.BifrostConfig{
		Account:     lib.NewBaseAccount(server.Config),
		Logger:      bifrost.NewDefaultLogger(schemas.LogLevelError),
		AgentConfig: server.AgentsConfig(),
	})
	require.NoError(t, err)
	t.Cleanup(client.Shutdown)
	server.Client = client
}

// agentUpstream serves an Agent Card named name, with a JSON-RPC interface on the same host, and
// counts the card requests it answers.
func agentUpstream(t *testing.T, name string) (cardURL string, cardCalls *atomic.Int64) {
	t.Helper()
	cardCalls = &atomic.Int64{}
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	card := &a2a.AgentCard{Name: name, Version: "1", SupportedInterfaces: []*a2a.AgentInterface{a2a.NewAgentInterface(server.URL+"/rpc", a2a.TransportProtocolJSONRPC)}, DefaultInputModes: []string{"text/plain"}, DefaultOutputModes: []string{"text/plain"}}
	static := a2asrv.NewStaticAgentCardHandler(card)
	mux.Handle(a2asrv.WellKnownAgentCardPath, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cardCalls.Add(1)
		static.ServeHTTP(w, r)
	}))
	return server.URL + a2asrv.WellKnownAgentCardPath, cardCalls
}

// agentRoute serves one management request through the server's router and returns its status and
// body.
func agentRoute(s *BifrostHTTPServer, method, path, body string) (int, string) {
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod(method)
	ctx.Request.SetRequestURI(path)
	ctx.Request.SetBodyString(body)
	s.Router.Handler(ctx)
	return ctx.Response.StatusCode(), string(ctx.Response.Body())
}

// storedAgentID returns the ID of the stored agent registration named name, failing the test when
// there is none.
func storedAgentID(t *testing.T, config *lib.Config, name string) string {
	t.Helper()
	ids, err := config.ConfigStore.GetAgentIDsByName(context.Background(), []string{name})
	require.NoError(t, err)
	require.Contains(t, ids, name, "agent %q is stored", name)
	return ids[name]
}

// servedCardName asks the runtime of the agent with ID id for its gateway card and returns the
// card's body, which names the upstream the runtime reaches; ok is false when no runtime serves the
// agent.
func servedCardName(t *testing.T, s *BifrostHTTPServer, id string) (body string, ok bool) {
	t.Helper()
	handler, ok := s.Client.AgentCardHandler(id, "")
	if !ok {
		return "", false
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/", nil))
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	return response.Body.String(), true
}

// TestAgentUpdateWhoseReloadFailsDoesNotGoLive checks that an agent update whose registration is
// saved but cannot be brought into memory answers the shared saved-but-not-loaded 500 and leaves the
// agent serving its previous registration: the runtime follows the live store, never the request.
// A live store holding only the settings records, with no database to read, fails every refresh,
// as a re-read that keeps failing does, while the settings the update is checked with still answer.
func TestAgentUpdateWhoseReloadFailsDoesNotGoLive(t *testing.T) {
	config := agentGatewayTestConfig(t)
	s := agentGatewayTestServer(t, config)
	first, _ := agentUpstream(t, "first-upstream")
	second, secondCalls := agentUpstream(t, "second-upstream")

	status, body := agentRoute(s, fasthttp.MethodPost, "/api/agents", `{"name":"alpha","agent_card_url":`+strconv.Quote(first)+`}`)
	require.Equal(t, fasthttp.StatusCreated, status, body)
	alpha := storedAgentID(t, config, "alpha")
	card, ok := servedCardName(t, s, alpha)
	require.True(t, ok)
	require.Contains(t, card, "first-upstream")

	loaded := config.LiveStore
	config.LiveStore = libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: config.ClientSettings()}).LiveStore
	status, body = agentRoute(s, fasthttp.MethodPut, "/api/agents/"+alpha, `{"agent_card_url":`+strconv.Quote(second)+`,"enabled":true}`)
	config.LiveStore = loaded
	require.Equal(t, fasthttp.StatusInternalServerError, status, body)
	require.Contains(t, body, "Agent updated in database but failed to reload in-memory state")
	require.Contains(t, body, handlers.SavedNotAppliedCode)
	require.Positive(t, secondCalls.Load(), "the update is validated against its upstream before the write")

	stored, err := config.ConfigStore.GetAgentRegistration(context.Background(), alpha)
	require.NoError(t, err)
	require.Equal(t, second, stored.AgentCardURL, "the update is saved")
	card, ok = servedCardName(t, s, alpha)
	require.True(t, ok)
	require.Contains(t, card, "first-upstream", "the agent keeps serving its previous registration")
}

// TestAgentGatewayBuildsAgentsFromTheLiveStore checks that the agent gateway builds its agents from
// the registrations the live store holds, not from the database: an agent the live store holds
// enabled is served though its row was disabled since, and a row the live store has not loaded is
// not served.
func TestAgentGatewayBuildsAgentsFromTheLiveStore(t *testing.T) {
	ctx := context.Background()
	config := agentGatewayTestConfig(t)
	db := config.ConfigStore.DB()
	cardURL, _ := agentUpstream(t, "upstream")
	now := time.Now().UTC()
	alpha := &schemas.AgentRegistration{Name: "alpha", AgentCardURL: cardURL, Enabled: true, CreatedAt: now, UpdatedAt: now}
	require.NoError(t, config.ConfigStore.CreateAgentRegistration(ctx, alpha))
	require.NoError(t, config.LiveStore.Refresh(ctx, []livestore.Ref{{Kind: livestore.KindAgent, ID: alpha.ID}}))
	require.NoError(t, db.Model(&configstoreTables.TableAgentRegistration{}).Where("id = ?", alpha.ID).Update("enabled", false).Error)
	beta := &schemas.AgentRegistration{Name: "beta", AgentCardURL: cardURL, Enabled: true, CreatedAt: now, UpdatedAt: now}
	require.NoError(t, config.ConfigStore.CreateAgentRegistration(ctx, beta))

	s := agentGatewayTestServer(t, config)
	_, ok := s.Client.AgentProtocolHandler(alpha.ID)
	require.True(t, ok, "the live store's registration is served")
	_, ok = s.Client.AgentProtocolHandler(beta.ID)
	require.False(t, ok, "a row the live store has not loaded is not served")
}

// TestAgentWriteRefusedByValidationWritesNothing checks that an agent create or update the runtime
// refuses is answered 400 before anything is written: no row, no record and no runtime for a
// refused create, and the stored row unchanged for a refused update.
func TestAgentWriteRefusedByValidationWritesNothing(t *testing.T) {
	ctx := context.Background()
	config := agentGatewayTestConfig(t)
	s := agentGatewayTestServer(t, config)
	unreachable := "http://127.0.0.1:1" + a2asrv.WellKnownAgentCardPath

	for _, tc := range []struct{ name, body string }{
		{name: "invalid name", body: `{"name":"Not A Slug","agent_card_url":"https://agent.example.com/card","enabled":false}`},
		{name: "unreachable upstream", body: `{"name":"alpha","agent_card_url":` + strconv.Quote(unreachable) + `}`},
	} {
		status, body := agentRoute(s, fasthttp.MethodPost, "/api/agents", tc.body)
		require.Equal(t, fasthttp.StatusBadRequest, status, "%s: %s", tc.name, body)
	}
	ids, err := config.ConfigStore.GetAgentIDsByName(ctx, []string{"alpha"})
	require.NoError(t, err)
	require.Empty(t, ids, "a refused create writes no row")
	_, ok := config.LiveStore.Collections.Agents.GetBy(registry.AgentByName, "alpha")
	require.False(t, ok, "a refused create loads no record, so no runtime is built")

	status, body := agentRoute(s, fasthttp.MethodPost, "/api/agents", `{"name":"beta","agent_card_url":"https://agent.example.com/card","enabled":false}`)
	require.Equal(t, fasthttp.StatusCreated, status, body)
	beta := storedAgentID(t, config, "beta")
	before, err := config.ConfigStore.GetAgentRegistration(ctx, beta)
	require.NoError(t, err)
	for _, tc := range []struct{ name, body string }{
		{name: "incomplete body", body: `{"agent_card_url":"https://agent.example.com/v2/card"}`},
		{name: "unreachable upstream", body: `{"agent_card_url":` + strconv.Quote(unreachable) + `,"enabled":true}`},
	} {
		status, body := agentRoute(s, fasthttp.MethodPut, "/api/agents/"+beta, tc.body)
		require.Equal(t, fasthttp.StatusBadRequest, status, "%s: %s", tc.name, body)
	}
	after, err := config.ConfigStore.GetAgentRegistration(ctx, beta)
	require.NoError(t, err)
	require.Equal(t, before.AgentCardURL, after.AgentCardURL, "a refused update writes nothing")
	require.Equal(t, before.Enabled, after.Enabled, "a refused update writes nothing")
	require.True(t, before.UpdatedAt.Equal(after.UpdatedAt), "a refused update writes nothing")
}

// failAgentReads makes every read of the agent registration table on db fail while fail is set.
func failAgentReads(t *testing.T, db *gorm.DB, fail *atomic.Bool) {
	t.Helper()
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register("test:fail_agent_reads", func(tx *gorm.DB) {
		if fail.Load() && tx.Statement.Table == "config_agent_registrations" {
			_ = tx.AddError(errors.New("sql: database is closed"))
		}
	}))
}

// TestReloadAgentRegistrationFollowsTheRowOnlyOnceItIsRead checks the reload a write's manager
// runs: a re-read that keeps failing returns the saved-but-not-loaded error and leaves both the
// record and the runtime as they were, a re-read that fails once is read again, and a read that
// succeeds brings the row into the live store before the runtime is rebuilt from it.
func TestReloadAgentRegistrationFollowsTheRowOnlyOnceItIsRead(t *testing.T) {
	ctx := context.Background()
	config := agentGatewayTestConfig(t)
	s := agentGatewayTestServer(t, config)
	db := config.ConfigStore.DB()
	now := time.Now().UTC()
	reg := &schemas.AgentRegistration{Name: "alpha", AgentCardURL: "https://alpha.example/card", Enabled: true, CreatedAt: now, UpdatedAt: now}
	require.NoError(t, config.ConfigStore.CreateAgentRegistration(ctx, reg))
	alpha := reg.ID
	require.NoError(t, s.ReloadAgentRegistration(ctx, alpha))
	_, ok := s.Client.AgentProtocolHandler(alpha)
	require.True(t, ok, "a reloaded enabled registration is served")

	require.NoError(t, db.Model(&configstoreTables.TableAgentRegistration{}).Where("id = ?", alpha).Update("enabled", false).Error)
	readsFail := &atomic.Bool{}
	failAgentReads(t, db, readsFail)
	readsFail.Store(true)
	shortCtx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	err := s.ReloadAgentRegistration(shortCtx, alpha)
	cancel()
	require.Error(t, err)
	require.True(t, lib.IsSavedNotApplied(err), "a failed re-read is the saved-but-not-loaded error: %v", err)
	record, ok := config.LiveStore.Collections.Agents.Get(alpha)
	require.True(t, ok)
	require.True(t, record.Enabled, "a failed re-read keeps the record")
	_, ok = s.Client.AgentProtocolHandler(alpha)
	require.True(t, ok, "a failed re-read keeps the runtime")

	// The first read fails and the retry reads the row.
	var failures atomic.Int64
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register("test:fail_first_agent_read", func(tx *gorm.DB) {
		if tx.Statement.Table == "config_agent_registrations" && failures.Add(1) == 1 {
			_ = tx.AddError(errors.New("sql: database is closed"))
		}
	}))
	readsFail.Store(false)
	require.NoError(t, s.ReloadAgentRegistration(ctx, alpha))
	require.Equal(t, int64(2), failures.Load(), "the failed read is read again")
	record, ok = config.LiveStore.Collections.Agents.Get(alpha)
	require.True(t, ok)
	require.False(t, record.Enabled, "the disable is in memory")
	_, ok = s.Client.AgentProtocolHandler(alpha)
	require.False(t, ok, "the disabled agent is no longer served")
}

// TestReloadAgentRegistrationWaitsForARowNotYetVisible checks that a reload with lib.RefreshRetry
// waits for a row this node cannot read yet and holds no record for, instead of dropping the agent,
// then serves it.
func TestReloadAgentRegistrationWaitsForARowNotYetVisible(t *testing.T) {
	ctx := context.Background()
	config := agentGatewayTestConfig(t)
	s := agentGatewayTestServer(t, config)
	// The row is written only once the reload's first read has run, so that read misses. The
	// writer's own reads carry writerCtx and are not counted.
	type writerKey struct{}
	writerCtx := context.WithValue(ctx, writerKey{}, true)
	var reads atomic.Int64
	firstRead := make(chan struct{})
	require.NoError(t, config.ConfigStore.DB().Callback().Query().After("gorm:query").Register("test:first_agent_read", func(tx *gorm.DB) {
		if tx.Statement.Table != (configstoreTables.TableAgentRegistration{}).TableName() || tx.Statement.Context.Value(writerKey{}) != nil {
			return
		}
		if reads.Add(1) == 1 {
			close(firstRead)
		}
	}))
	created := make(chan error, 1)
	go func() {
		<-firstRead
		// The row is written with the ID the reload names, which a create through the store, assigning
		// a new ID, could not give it before it is written.
		created <- config.ConfigStore.DB().WithContext(writerCtx).Create(&configstoreTables.TableAgentRegistration{ID: "agent-alpha", Name: "alpha", AgentCardURL: "https://alpha.example/card", Enabled: true}).Error
	}()
	require.NoError(t, s.ReloadAgentRegistration(ctx, "agent-alpha", lib.RefreshRetry()...))
	require.NoError(t, <-created)
	require.GreaterOrEqual(t, reads.Load(), int64(2), "the reload reads the row again after its first read missed")
	_, ok := config.LiveStore.Collections.Agents.Get("agent-alpha")
	require.True(t, ok, "the row is in memory once it is read")
	_, ok = s.Client.AgentProtocolHandler("agent-alpha")
	require.True(t, ok, "the agent is served once its row is read")
}

// TestAnAgentRemovedWhileARebuildRunsIsNotServed checks that removing a deleted registration leaves
// no runtime serving it when a rebuild of the agent, the last step of an update that read the row
// before it was deleted, runs at the same time: whichever finishes last, the runtime follows the
// record, which the removal dropped. Each round starts the two together, so a removal that retires
// the runtime before it drops the record lets a rebuild landing in between serve the deleted agent.
func TestAnAgentRemovedWhileARebuildRunsIsNotServed(t *testing.T) {
	ctx := context.Background()
	config := agentGatewayTestConfig(t)
	s := agentGatewayTestServer(t, config)
	for round := range 300 {
		now := time.Now().UTC()
		reg := &schemas.AgentRegistration{Name: "alpha", AgentCardURL: "https://alpha.example/card", Enabled: true, CreatedAt: now, UpdatedAt: now}
		require.NoError(t, config.ConfigStore.CreateAgentRegistration(ctx, reg))
		alpha := reg.ID
		require.NoError(t, s.ReloadAgentRegistration(ctx, alpha))
		require.NoError(t, config.ConfigStore.DeleteAgentRegistration(ctx, alpha))
		start := make(chan struct{})
		var wg sync.WaitGroup
		var reloadErr, removeErr error
		wg.Go(func() {
			<-start
			reloadErr = s.Client.ReloadAgentRegistration(alpha)
		})
		wg.Go(func() {
			<-start
			removeErr = s.RemoveAgentRegistration(ctx, alpha)
		})
		close(start)
		wg.Wait()
		require.NoError(t, reloadErr, "round %d", round)
		require.NoError(t, removeErr, "round %d", round)
		_, ok := s.Client.AgentProtocolHandler(alpha)
		require.False(t, ok, "round %d: the deleted agent is not served", round)
	}
}

// TestRemoveAgentRegistrationRetiresTheAgent checks that removing a deleted registration retires its
// runtime and drops its record, and that when a key that granted the agent cannot be re-read the
// record still goes and the runtime is still retired, the key keeps its previous record, and the
// error says the delete is saved but not loaded.
func TestRemoveAgentRegistrationRetiresTheAgent(t *testing.T) {
	ctx := context.Background()
	config := agentGatewayTestConfig(t)
	s := agentGatewayTestServer(t, config)
	reads := &readFailures{table: configstoreTables.TableVirtualKey{}.TableName()}
	reads.install(t, config.ConfigStore.DB())
	var registrationReads atomic.Int64
	require.NoError(t, config.ConfigStore.DB().Callback().Query().Before("gorm:query").Register("test:count_registration_reads", func(tx *gorm.DB) {
		if tx.Statement.Table == (configstoreTables.TableAgentRegistration{}).TableName() {
			registrationReads.Add(1)
		}
	}))
	now := time.Now().UTC()
	ids := map[string]string{}
	for _, name := range []string{"alpha", "beta"} {
		reg := &schemas.AgentRegistration{Name: name, AgentCardURL: "https://" + name + ".example/card", Enabled: true, CreatedAt: now, UpdatedAt: now}
		require.NoError(t, config.ConfigStore.CreateAgentRegistration(ctx, reg))
		ids[name] = reg.ID
		require.NoError(t, s.ReloadAgentRegistration(ctx, reg.ID))
	}

	require.NoError(t, config.ConfigStore.DeleteAgentRegistration(ctx, ids["alpha"]))
	registrationReads.Store(0)
	require.NoError(t, s.RemoveAgentRegistration(ctx, ids["alpha"]))
	require.Zero(t, registrationReads.Load(), "the removal reads no registration row")
	_, ok := config.LiveStore.Collections.Agents.Get(ids["alpha"])
	require.False(t, ok, "the record is dropped")
	_, ok = s.Client.AgentProtocolHandler(ids["alpha"])
	require.False(t, ok, "the runtime is retired")

	require.NoError(t, config.ConfigStore.CreateVirtualKey(ctx, &configstoreTables.TableVirtualKey{
		ID: "vk-1", Name: "app", Value: *schemas.NewSecretVar("sk-bf-app"), IsActive: schemas.Ptr(true),
		AgentGrants: []configstoreTables.TableVirtualKeyAgentGrant{{VirtualKeyID: "vk-1", AgentID: ids["beta"], CreatedAt: now}},
	}))
	require.NoError(t, s.refreshRow(ctx, livestore.KindVirtualKey, "vk-1"))
	require.NoError(t, config.ConfigStore.DeleteAgentRegistration(ctx, ids["beta"]))
	reads.left.Store(-1)
	registrationReads.Store(0)
	err := s.RemoveAgentRegistration(shortDeadline(t), ids["beta"])
	reads.left.Store(0)
	require.Zero(t, registrationReads.Load(), "the removal reads no registration row")
	require.Error(t, err)
	require.True(t, lib.IsSavedNotApplied(err), "the delete is saved but not loaded: %v", err)
	_, ok = config.LiveStore.Collections.Agents.Get(ids["beta"])
	require.False(t, ok, "the record is dropped whatever the key's re-read returns")
	_, ok = s.Client.AgentProtocolHandler(ids["beta"])
	require.False(t, ok, "the runtime is retired whatever the key's re-read returns")
	key, ok := config.LiveStore.Collections.VirtualKeys.Get("vk-1")
	require.True(t, ok)
	require.Equal(t, []string{ids["beta"]}, registry.GrantedAgents(key.Grants), "the key keeps its previous record")
}

// TestAgentChangesReachMemoryBeforeTheAgentRuntimeIsBuilt checks a registration change applied
// before the agent runtime is built: the record still follows the row (a reload loads it, a removal
// drops it and re-reads the keys that granted the agent), so the runtime built afterwards from the
// account serves what the database holds, and each call still says the runtime did not follow.
func TestAgentChangesReachMemoryBeforeTheAgentRuntimeIsBuilt(t *testing.T) {
	ctx := context.Background()
	config := agentGatewayTestConfig(t)
	s := &BifrostHTTPServer{Config: config, Router: router.New()}
	now := time.Now().UTC()
	reg := &schemas.AgentRegistration{Name: "alpha", AgentCardURL: "https://alpha.example/card", Enabled: true, CreatedAt: now, UpdatedAt: now}
	require.NoError(t, config.ConfigStore.CreateAgentRegistration(ctx, reg))
	alpha := reg.ID

	require.ErrorIs(t, s.ReloadAgentRegistration(ctx, alpha), errAgentGatewayNotInitialized, "the call says the runtime did not follow")
	_, ok := config.LiveStore.Collections.Agents.Get(alpha)
	require.True(t, ok, "the record follows the row before the runtime exists")

	require.NoError(t, config.ConfigStore.CreateVirtualKey(ctx, &configstoreTables.TableVirtualKey{
		ID: "vk-1", Name: "app", Value: *schemas.NewSecretVar("sk-bf-app"), IsActive: schemas.Ptr(true),
		AgentGrants: []configstoreTables.TableVirtualKeyAgentGrant{{VirtualKeyID: "vk-1", AgentID: alpha, CreatedAt: now}},
	}))
	require.NoError(t, s.refreshRow(ctx, livestore.KindVirtualKey, "vk-1"))
	require.NoError(t, config.ConfigStore.DeleteAgentRegistration(ctx, alpha))

	require.ErrorIs(t, s.RemoveAgentRegistration(ctx, alpha), errAgentGatewayNotInitialized, "the call says the runtime did not follow")
	_, ok = config.LiveStore.Collections.Agents.Get(alpha)
	require.False(t, ok, "the record is dropped before the runtime exists")
	key, ok := config.LiveStore.Collections.VirtualKeys.Get("vk-1")
	require.True(t, ok)
	require.Empty(t, registry.GrantedAgents(key.Grants), "the key that granted the agent is re-read")

	buildAgentClient(t, s)
	_, ok = s.Client.AgentProtocolHandler(alpha)
	require.False(t, ok, "the runtime built afterwards does not serve the removed agent")
}
