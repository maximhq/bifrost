//go:build stdio_lifecycle_test && !windows

package server

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fasthttp/router"
	sdk "github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	sdkmcp "github.com/mark3labs/mcp-go/mcp"
	bifrost "github.com/maximhq/bifrost/core"
	coremcp "github.com/maximhq/bifrost/core/mcp"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	tables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/mcp_headers"
	"github.com/maximhq/bifrost/framework/mcpdiscovery"
	"github.com/maximhq/bifrost/framework/oauth2"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/handlers"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib/libtest"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

func TestSTDIOWireChild(t *testing.T) {
	dir := os.Getenv("BIFROST_STDIO_WIRE_DIR")
	if dir == "" {
		return
	}
	pid := []byte(fmt.Sprint(os.Getpid()))
	if os.WriteFile(filepath.Join(dir, "pid"), pid, 0600) != nil {
		os.Exit(2)
	}
	scan := bufio.NewScanner(os.Stdin)
	for scan.Scan() {
		var r struct {
			ID     json.RawMessage
			Method string
			Params struct{ ProtocolVersion string }
		}
		if json.Unmarshal(scan.Bytes(), &r) != nil {
			os.Exit(3)
		}
		if len(r.ID) == 0 {
			continue
		}
		result := `{}`
		switch r.Method {
		case "initialize":
			result = fmt.Sprintf(`{"protocolVersion":%q,"capabilities":{"tools":{}},"serverInfo":{"name":"wire-fixture","version":"1"}}`, r.Params.ProtocolVersion)
		case "tools/list":
			result = `{"tools":[{"name":"marker","description":"fixture","inputSchema":{"type":"object","properties":{}}}]}`
		}
		fmt.Printf(`{"jsonrpc":"2.0","id":%s,"result":%s}`+"\n", r.ID, result)
	}
	if scan.Err() != nil || os.WriteFile(filepath.Join(dir, "eof"), pid, 0600) != nil {
		os.Exit(4)
	}
	os.Exit(0)
}

func TestSTDIORetirementOverHTTP(t *testing.T) {
	for _, operation := range []string{"disable", "delete"} {
		t.Run(operation, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			log := noopTestLogger{}
			previous := logger
			logger = log
			defer func() { logger = previous }()
			handlers.SetLogger(log)
			lib.SetLogger(log)
			path := filepath.Join(t.TempDir(), "config.db")
			openDB := func() configstore.ConfigStore {
				store, err := configstore.NewConfigStore(ctx, &configstore.Config{Enabled: true, Type: configstore.ConfigStoreTypeSQLite, Config: &configstore.SQLiteConfig{Path: path}}, log)
				require.NoError(t, err)
				return store
			}
			config := func(store configstore.ConfigStore) *lib.Config {
				return libtest.FromStore(t, &lib.Config{ConfigStore: store, ClientConfig: &configstore.ClientConfig{}, MCPConfig: &schemas.MCPConfig{}})
			}
			store := openDB()
			defer func() { require.NoError(t, store.Close(context.Background())) }()
			cfg := config(store)
			var err error
			cfg.OAuthProvider, err = oauth2.NewOAuth2Provider(store, cfg.LiveStore, log)
			require.NoError(t, err)
			cfg.MCPHeadersProvider, err = mcp_headers.NewProvider(store, cfg.LiveStore, log)
			require.NoError(t, err)
			cfg.MCPPerUserDiscoveryStore, err = mcpdiscovery.NewPerUserStore(store, cfg.LiveStore, log)
			require.NoError(t, err)
			cfg.MCPSharedDiscoveryStore, err = mcpdiscovery.NewSharedStore(store, cfg.LiveStore, log)
			require.NoError(t, err)
			account := lib.NewBaseAccount(cfg)
			client, err := bifrost.Init(ctx, schemas.BifrostConfig{Account: account, Logger: log, MCPConfig: cfg.MCPConfig})
			require.NoError(t, err)
			defer client.Shutdown()
			cfg.SetBifrostClient(client)
			gateway := &BifrostHTTPServer{Config: cfg, Client: client}
			gateway.MCPServerHandler, err = handlers.NewMCPServerHandler(ctx, cfg, gateway, nil, nil)
			require.NoError(t, err)
			routes := router.New()
			handlers.NewMCPHandler(gateway, nil, client, cfg, nil, gateway).RegisterRoutes(routes)
			gateway.MCPServerHandler.RegisterRoutes(routes)
			socket, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			httpServer := &fasthttp.Server{Handler: routes.Handler, DisableKeepalive: true, ReadTimeout: 10 * time.Second}
			done := make(chan error, 1)
			go func() { done <- httpServer.Serve(socket) }()
			defer func() {
				// Do not call fasthttp Shutdown concurrently with database/sql's last
				// RequestCtx.Done reads: v1.74.0 writes the Server.done pointer in it.
				// No keep-alives; join Serve and wait for its short-lived connections.
				require.NoError(t, socket.Close())
				require.NoError(t, <-done)
				require.Eventually(t, func() bool { return httpServer.GetCurrentConcurrency() == 0 }, 2*time.Second, 10*time.Millisecond)
			}()
			base := "http://" + socket.Addr().String()
			httpClient := &http.Client{Timeout: 10 * time.Second}
			defer httpClient.CloseIdleConnections()
			request := func(method, path, body string, status int, want string) {
				t.Helper()
				req, err := http.NewRequestWithContext(ctx, method, base+path, strings.NewReader(body))
				require.NoError(t, err)
				req.Header.Set("Content-Type", "application/json")
				res, err := httpClient.Do(req)
				require.NoError(t, err)
				defer func() { _ = res.Body.Close() }()
				data, err := io.ReadAll(res.Body)
				require.NoError(t, err)
				require.Equal(t, status, res.StatusCode, string(data))
				require.Contains(t, string(data), want)
			}
			toolNames := func() []string {
				t.Helper()
				tr, err := transport.NewStreamableHTTP(base + "/mcp")
				require.NoError(t, err)
				peer := sdk.NewClient(tr)
				defer func() { _ = peer.Close() }()
				require.NoError(t, peer.Start(ctx))
				_, err = peer.Initialize(ctx, sdkmcp.InitializeRequest{})
				require.NoError(t, err)
				tools, err := peer.ListTools(ctx, sdkmcp.ListToolsRequest{})
				require.NoError(t, err)
				names := make([]string, 0, len(tools.Tools))
				for _, tool := range tools.Tools {
					names = append(names, tool.Name)
				}
				return names
			}
			dir := t.TempDir()
			bin, err := os.Executable()
			require.NoError(t, err)
			const id = "wire-stdio"
			const route = "/api/mcp/client/" + id
			body, err := json.Marshal(map[string]any{"client_id": id, "name": "wire_fixture", "connection_type": "stdio", "auth_type": "none", "allow_by_default": true, "tools_to_execute": []string{"*"}, "stdio_config": schemas.MCPStdioConfig{Command: bin, Args: []string{"-test.run=^TestSTDIOWireChild$"}, Envs: []string{"BIFROST_STDIO_WIRE_DIR=" + dir, "GORACE=atexit_sleep_ms=0"}}})
			require.NoError(t, err)
			request(http.MethodPost, "/api/mcp/client", string(body), 200, "success")
			require.Contains(t, toolNames(), "wire_fixture-marker")
			pid, err := os.ReadFile(filepath.Join(dir, "pid"))
			require.NoError(t, err)
			manager, ok := client.MCPManager.(*coremcp.MCPManager)
			require.True(t, ok)
			release, err := manager.HoldSTDIOReapForTest(id)
			require.NoError(t, err)
			defer release()
			if operation == "delete" {
				// Seed stale per-user rows and caches directly, as if inherited from a
				// previously configured client. The STDIO wire fixture itself uses no auth.
				user := "fixture-user"
				mode := schemas.MCPAuthModeUser
				require.NoError(t, store.CreateOauthToken(ctx, &tables.TableMCPOauthToken{ID: "fixture-token", AuthMode: string(mode), UserID: &user, MCPClientID: id, AccessToken: "fixture-value"}))
				require.NoError(t, store.UpsertMCPPerUserHeaderCredential(ctx, &tables.TableMCPPerUserHeaderCredential{ID: "fixture-header", AuthMode: string(mode), UserID: &user, MCPClientID: id, HeadersJSON: `{"X-Fixture":"test"}`}))
				caller := schemas.NewBifrostContext(context.WithoutCancel(ctx), schemas.NoDeadline)
				//nolint:staticcheck // MCPAuthMode and per-user discovery still resolve identity from this key.
				caller.SetValue(schemas.BifrostContextKeyUserID, user)
				record, err := account.GetConfigForMCPClient(id)
				require.NoError(t, err)
				require.NoError(t, cfg.MCPPerUserDiscoveryStore.SetDiscovery(caller, record, &schemas.MCPDiscovery{Instructions: "fixture"}))
				_, err = cfg.OAuthProvider.GetUserAccessTokenByMode(ctx, mode, user, id)
				require.NoError(t, err)
				_, err = cfg.MCPHeadersProvider.GetCredentialByMode(ctx, mode, user, id)
				require.NoError(t, err)
				require.NotNil(t, cfg.MCPPerUserDiscoveryStore.GetDiscovery(caller, record))
				request(http.MethodDelete, route, "", 200, "partial_success")
				_, err = cfg.OAuthProvider.GetUserAccessTokenByMode(ctx, mode, user, id)
				require.ErrorIs(t, err, schemas.ErrOAuth2TokenNotFound)
				_, err = cfg.MCPHeadersProvider.GetCredentialByMode(ctx, mode, user, id)
				require.ErrorIs(t, err, schemas.ErrHeadersCredentialNotFound)
				require.Nil(t, cfg.MCPPerUserDiscoveryStore.GetDiscovery(caller, record))
				_, err = account.GetConfigForMCPClient(id)
				require.ErrorIs(t, err, lib.ErrNotFound)
				request(http.MethodPost, "/api/mcp/client", string(body), 409, "unconfirmed")
				request(http.MethodDelete, route, "", 404, "not found")
			} else {
				request(http.MethodPut, route, `{"disabled":true}`, 200, "partial_success")
				request(http.MethodPut, route, `{"disabled":false}`, 409, "unconfirmed")
				record, err := account.GetConfigForMCPClient(id)
				require.NoError(t, err)
				require.True(t, record.Disabled)
			}
			eof, err := os.ReadFile(filepath.Join(dir, "eof"))
			require.NoError(t, err)
			require.Equal(t, pid, eof)
			require.NotContains(t, toolNames(), "wire_fixture-marker")
			// Reopen the persisted SQLite file through a fresh store, live store and
			// core. The disabled/absent client must not spawn on boot. The first
			// runtime stays up so we can then test the retry of its reserved ID.
			reopened := openDB()
			defer func() { require.NoError(t, reopened.Close(context.Background())) }()
			fresh := config(reopened)
			freshAccount := lib.NewBaseAccount(fresh)
			restarted, err := bifrost.Init(ctx, schemas.BifrostConfig{Account: freshAccount, Logger: log, MCPConfig: fresh.MCPConfig})
			require.NoError(t, err)
			defer restarted.Shutdown()
			restarted.ConnectConfiguredMCPClients(ctx, nil)
			record, err := freshAccount.GetConfigForMCPClient(id)
			clients, listErr := restarted.GetMCPClients()
			require.NoError(t, listErr)
			if operation == "disable" {
				require.NoError(t, err)
				require.True(t, record.Disabled)
				require.Len(t, clients, 1)
				require.Equal(t, schemas.MCPConnectionStateDisabled, clients[0].State)
			} else {
				require.ErrorIs(t, err, lib.ErrNotFound)
				require.Empty(t, clients)
			}
			same, err := os.ReadFile(filepath.Join(dir, "pid"))
			require.NoError(t, err)
			require.Equal(t, pid, same)
			release()
			if operation == "delete" {
				request(http.MethodPost, "/api/mcp/client", string(body), 200, "success")
			} else {
				request(http.MethodPut, route, `{"disabled":false}`, 200, "success")
			}
			replacement, err := os.ReadFile(filepath.Join(dir, "pid"))
			require.NoError(t, err)
			require.NotEqual(t, pid, replacement)
			require.Contains(t, toolNames(), "wire_fixture-marker")
		})
	}
}
