package lib

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newSelfSignedTLSServerWithExtraCA(t *testing.T) (upstream *httptest.Server, serverCAPEM string, bundledCAPEM string) {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+upstream.URL+`/prm"`)
		w.WriteHeader(http.StatusUnauthorized)
	})
	mux.HandleFunc("/prm", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"resource":              upstream.URL + "/mcp",
			"authorization_servers": []string{upstream.URL},
		})
	})
	mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                upstream.URL,
			"token_endpoint":        upstream.URL + "/token",
			"grant_types_supported": []string{"client_credentials"},
		})
	})
	upstream = httptest.NewTLSServer(mux)
	t.Cleanup(upstream.Close)

	serverCAPEM = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: upstream.Certificate().Raw}))

	// Build a second self-signed CA certificate so an explicit file tls_config bundle
	// (server CA + extra CA) still validates TLS discovery while remaining distinct from stored CA.
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(2),
		Subject:               pkix.Name{CommonName: "extra-root-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	require.NoError(t, err)
	extraPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	_ = tls.VersionTLS12
	return upstream, serverCAPEM, serverCAPEM + extraPEM
}

// TestMCPClientConfigToTable_CarriesTLSConfig verifies mcpClientConfigToTable retains TLSConfig
// so config hashing and row updates preserve tls_config_json.
func TestMCPClientConfigToTable_CarriesTLSConfig(t *testing.T) {
	tlsCfg := &schemas.MCPTLSConfig{CACertPEM: schemas.NewSecretVar("-----BEGIN CERTIFICATE-----\ntest\n-----END CERTIFICATE-----")}
	row, err := mcpClientConfigToTable(&schemas.MCPClientConfig{
		Name:           "tls-client",
		ConnectionType: schemas.MCPConnectionTypeHTTP,
		AuthType:       schemas.MCPAuthTypeOauth,
		TLSConfig:      tlsCfg,
	})
	require.NoError(t, err)
	require.NotNil(t, row.TLSConfig)
	assert.Equal(t, tlsCfg.CACertPEM.GetValue(), row.TLSConfig.CACertPEM.GetValue())
}

// TestLoadMCPConfig_PreservesAndOverridesTLSConfigInMemory exercises loadMCPConfig across both
// split ("") and source_of_truth=config.json modes against MockConfigStore (CGO-free) while
// discovering client_credentials metadata over a real self-signed TLS server.
func TestLoadMCPConfig_PreservesAndOverridesTLSConfigInMemory(t *testing.T) {
	for _, sourceOfTruth := range []string{"", SourceOfTruthConfigJSON} {
		t.Run("source_of_truth="+sourceOfTruth, func(t *testing.T) {
			initTestLogger()
			ctx := context.Background()
			upstream, serverCAPEM, bundledCAPEM := newSelfSignedTLSServerWithExtraCA(t)

			require.NoError(t, ApplyMCPOAuthPrivateAllowlist([]string{"127.0.0.1"}))
			t.Cleanup(func() { require.NoError(t, ApplyMCPOAuthPrivateAllowlist(nil)) })

			newSeededMock := func() *MockConfigStore {
				store := NewMockConfigStore()
				initial := &schemas.MCPClientConfig{
					ID:               "cc-tls-1",
					Name:             "cc_tls",
					ConnectionType:   schemas.MCPConnectionTypeHTTP,
					ConnectionString: schemas.NewSecretVar(upstream.URL + "/mcp"),
					AuthType:         schemas.MCPAuthTypeClientCredentials,
					ClientCredentials: &schemas.MCPClientCredentialsConfig{
						TokenURL:     upstream.URL + "/token",
						ClientID:     schemas.NewSecretVar("svc"),
						ClientSecret: schemas.NewSecretVar("old-secret"),
						AuthMethod:   schemas.ClientSecretBasic,
					},
					TLSConfig:      &schemas.MCPTLSConfig{CACertPEM: schemas.NewSecretVar(serverCAPEM)},
					ToolsToExecute: schemas.WhiteList{"old_tool"},
					ConfigHash:     "stale-initial-hash",
				}
				store.mcpConfig = &schemas.MCPConfig{}
				store.mcpClients = []*schemas.MCPClientConfig{initial}
				return store
			}

			// 1. Omitting tls_config in config.json preserves stored TLSConfig in merge/split mode,
			// while source_of_truth=config.json treats the file as authoritative and clears it.
			storePreserve := newSeededMock()
			cfgPreserve := &Config{ConfigStore: storePreserve, boot: &bootConfig{client: &configstore.ClientConfig{}}}
			if sourceOfTruth == SourceOfTruthConfigJSON {
				// Without tls_config in source_of_truth=config.json, discovery against a self-signed
				// server must not silently keep trusting the removed stored CA.
				loadMCPConfig(ctx, cfgPreserve, &ConfigData{
					SourceOfTruth: sourceOfTruth,
					MCP: &MCPFileConfig{ClientConfigs: []*schemas.MCPClientConfig{{
						Name:             "cc_tls",
						ConnectionType:   schemas.MCPConnectionTypeHTTP,
						ConnectionString: schemas.NewSecretVar(upstream.URL + "/mcp"),
						AuthType:         schemas.MCPAuthTypeClientCredentials,
						ClientCredentials: &schemas.MCPClientCredentialsConfig{
							ClientID:     schemas.NewSecretVar("svc"),
							ClientSecret: schemas.NewSecretVar("new-secret"),
						},
						ToolsToExecute: schemas.WhiteList{"new_tool"},
					}}},
				})
				require.Empty(t, storePreserve.mcpClientConfigUpdates, "omitting tls_config without token_url must not reuse the removed CA for self-signed discovery")

				// When the entry can be loaded without the removed CA (explicit token_url),
				// omitting tls_config clears the stored TLSConfig in both runtime and store.
				storeClear := newSeededMock()
				storeClear.mcpClients[0].TLSConfig.InsecureSkipVerify = true
				cfgClear := &Config{ConfigStore: storeClear, boot: &bootConfig{client: &configstore.ClientConfig{}}}
				loadMCPConfig(ctx, cfgClear, &ConfigData{
					SourceOfTruth: sourceOfTruth,
					MCP: &MCPFileConfig{ClientConfigs: []*schemas.MCPClientConfig{{
						Name:             "cc_tls",
						ConnectionType:   schemas.MCPConnectionTypeHTTP,
						ConnectionString: schemas.NewSecretVar(upstream.URL + "/mcp"),
						AuthType:         schemas.MCPAuthTypeClientCredentials,
						ClientCredentials: &schemas.MCPClientCredentialsConfig{
							TokenURL:     upstream.URL + "/token",
							ClientID:     schemas.NewSecretVar("svc"),
							ClientSecret: schemas.NewSecretVar("new-secret"),
						},
						ToolsToExecute: schemas.WhiteList{"new_tool"},
					}}},
				})
				require.Len(t, cfgClear.boot.mcpClients, 1)
				assert.Nil(t, cfgClear.boot.mcpClients[0].TLSConfig)
				require.Len(t, storeClear.mcpClientConfigUpdates, 1)
				assert.Nil(t, storeClear.mcpClientConfigUpdates[0].Config.TLSConfig)
			} else {
				loadMCPConfig(ctx, cfgPreserve, &ConfigData{
					SourceOfTruth: sourceOfTruth,
					MCP: &MCPFileConfig{ClientConfigs: []*schemas.MCPClientConfig{{
						Name:             "cc_tls",
						ConnectionType:   schemas.MCPConnectionTypeHTTP,
						ConnectionString: schemas.NewSecretVar(upstream.URL + "/mcp"),
						AuthType:         schemas.MCPAuthTypeClientCredentials,
						ClientCredentials: &schemas.MCPClientCredentialsConfig{
							ClientID:     schemas.NewSecretVar("svc"),
							ClientSecret: schemas.NewSecretVar("new-secret"),
						},
						ToolsToExecute: schemas.WhiteList{"new_tool"},
					}}},
				})

				require.Len(t, cfgPreserve.boot.mcpClients, 1)
				require.NotNil(t, cfgPreserve.boot.mcpClients[0].TLSConfig)
				assert.Equal(t, serverCAPEM, cfgPreserve.boot.mcpClients[0].TLSConfig.CACertPEM.GetValue())
				require.NotNil(t, cfgPreserve.boot.mcpClients[0].ClientCredentials)
				assert.Equal(t, upstream.URL+"/token", cfgPreserve.boot.mcpClients[0].ClientCredentials.TokenURL)
				require.Len(t, storePreserve.mcpClientConfigUpdates, 1)
				require.NotNil(t, storePreserve.mcpClientConfigUpdates[0].Config.TLSConfig)
				assert.Equal(t, serverCAPEM, storePreserve.mcpClientConfigUpdates[0].Config.TLSConfig.CACertPEM.GetValue())
			}

			// 2. Providing an explicit tls_config in config.json overrides stored TLSConfig in runtime and row updates.
			storeOverride := newSeededMock()
			cfgOverride := &Config{ConfigStore: storeOverride, boot: &bootConfig{client: &configstore.ClientConfig{}}}
			loadMCPConfig(ctx, cfgOverride, &ConfigData{
				SourceOfTruth: sourceOfTruth,
				MCP: &MCPFileConfig{ClientConfigs: []*schemas.MCPClientConfig{{
					Name:             "cc_tls",
					ConnectionType:   schemas.MCPConnectionTypeHTTP,
					ConnectionString: schemas.NewSecretVar(upstream.URL + "/mcp"),
					AuthType:         schemas.MCPAuthTypeClientCredentials,
					ClientCredentials: &schemas.MCPClientCredentialsConfig{
						ClientID:     schemas.NewSecretVar("svc"),
						ClientSecret: schemas.NewSecretVar("new-secret"),
					},
					TLSConfig:      &schemas.MCPTLSConfig{CACertPEM: schemas.NewSecretVar(bundledCAPEM)},
					ToolsToExecute: schemas.WhiteList{"new_tool"},
				}}},
			})

			require.Len(t, cfgOverride.boot.mcpClients, 1)
			require.NotNil(t, cfgOverride.boot.mcpClients[0].TLSConfig)
			assert.Equal(t, bundledCAPEM, cfgOverride.boot.mcpClients[0].TLSConfig.CACertPEM.GetValue())
			require.Len(t, storeOverride.mcpClientConfigUpdates, 1)
			require.NotNil(t, storeOverride.mcpClientConfigUpdates[0].Config.TLSConfig)
			assert.Equal(t, bundledCAPEM, storeOverride.mcpClientConfigUpdates[0].Config.TLSConfig.CACertPEM.GetValue())
		})
	}
}

// TestLoadMCPConfig_PreservesAndOverridesTLSConfigAcrossReconciliationModes checks that:
//   - in split/merge mode, omitting tls_config keeps the stored CA for discovery, runtime, and SQLite;
//   - in source_of_truth=config.json mode, omitting tls_config clears the stored TLSConfig in both runtime and SQLite;
//   - an explicit file tls_config overrides the stored CA in both modes.
func TestLoadMCPConfig_PreservesAndOverridesTLSConfigAcrossReconciliationModes(t *testing.T) {
	for _, sourceOfTruth := range []string{"", SourceOfTruthConfigJSON} {
		t.Run("source_of_truth="+sourceOfTruth, func(t *testing.T) {
			initTestLogger()
			ctx := context.Background()
			upstream, serverCAPEM, bundledCAPEM := newSelfSignedTLSServerWithExtraCA(t)

			require.NoError(t, ApplyMCPOAuthPrivateAllowlist([]string{"127.0.0.1"}))
			t.Cleanup(func() { require.NoError(t, ApplyMCPOAuthPrivateAllowlist(nil)) })

			store := createTestSQLiteConfigStore(t, t.TempDir())
			initial := &schemas.MCPClientConfig{
				ID:               "cc-tls-1",
				Name:             "cc_tls",
				ConnectionType:   schemas.MCPConnectionTypeHTTP,
				ConnectionString: schemas.NewSecretVar(upstream.URL + "/mcp"),
				AuthType:         schemas.MCPAuthTypeClientCredentials,
				ClientCredentials: &schemas.MCPClientCredentialsConfig{
					TokenURL:     upstream.URL + "/token",
					ClientID:     schemas.NewSecretVar("svc"),
					ClientSecret: schemas.NewSecretVar("old-secret"),
					AuthMethod:   schemas.ClientSecretBasic,
				},
				TLSConfig:      &schemas.MCPTLSConfig{CACertPEM: schemas.NewSecretVar(serverCAPEM), InsecureSkipVerify: sourceOfTruth == SourceOfTruthConfigJSON},
				ToolsToExecute: schemas.WhiteList{"old_tool"},
				ConfigHash:     "stale-initial-hash",
			}
			require.NoError(t, store.CreateMCPClientConfig(ctx, initial, nil))

			// 1. config.json omits tls_config while updating tools_to_execute and secret:
			// in split mode, stored TLSConfig is preserved for discovery, runtime, and SQLite;
			// in source_of_truth=config.json mode, omitting tls_config clears it in both runtime and SQLite.
			cfg := &Config{ConfigStore: store, boot: &bootConfig{client: &configstore.ClientConfig{}}}
			cc := &schemas.MCPClientCredentialsConfig{
				ClientID:     schemas.NewSecretVar("svc"),
				ClientSecret: schemas.NewSecretVar("new-secret"),
			}
			if sourceOfTruth == SourceOfTruthConfigJSON {
				cc.TokenURL = upstream.URL + "/token"
			}
			loadMCPConfig(ctx, cfg, &ConfigData{
				SourceOfTruth: sourceOfTruth,
				MCP: &MCPFileConfig{ClientConfigs: []*schemas.MCPClientConfig{{
					Name:              "cc_tls",
					ConnectionType:    schemas.MCPConnectionTypeHTTP,
					ConnectionString:  schemas.NewSecretVar(upstream.URL + "/mcp"),
					AuthType:          schemas.MCPAuthTypeClientCredentials,
					ClientCredentials: cc,
					ToolsToExecute:    schemas.WhiteList{"new_tool"},
				}}},
			})

			require.Len(t, cfg.boot.mcpClients, 1)
			persisted, err := store.GetMCPClientByName(ctx, "cc_tls")
			require.NoError(t, err)
			assert.Equal(t, schemas.WhiteList{"new_tool"}, persisted.ToolsToExecute)
			if sourceOfTruth == SourceOfTruthConfigJSON {
				assert.Nil(t, cfg.boot.mcpClients[0].TLSConfig, "source_of_truth=config.json must clear runtime TLSConfig when file omits tls_config")
				assert.Nil(t, persisted.TLSConfig, "source_of_truth=config.json must clear SQLite tls_config_json when file omits tls_config")
			} else {
				require.NotNil(t, cfg.boot.mcpClients[0].TLSConfig, "runtime client must keep stored TLSConfig")
				assert.Equal(t, serverCAPEM, cfg.boot.mcpClients[0].TLSConfig.CACertPEM.GetValue())
				require.NotNil(t, cfg.boot.mcpClients[0].ClientCredentials)
				assert.Equal(t, upstream.URL+"/token", cfg.boot.mcpClients[0].ClientCredentials.TokenURL)
				require.NotNil(t, persisted.TLSConfig, "SQLite tls_config_json must not be cleared when file omits tls_config")
				assert.Equal(t, serverCAPEM, persisted.TLSConfig.CACertPEM.GetValue())
			}

			// 2. An explicit tls_config in config.json overrides the stored CA in both runtime and SQLite.
			cfgOverride := &Config{ConfigStore: store, boot: &bootConfig{client: &configstore.ClientConfig{}}}
			loadMCPConfig(ctx, cfgOverride, &ConfigData{
				SourceOfTruth: sourceOfTruth,
				MCP: &MCPFileConfig{ClientConfigs: []*schemas.MCPClientConfig{{
					Name:             "cc_tls",
					ConnectionType:   schemas.MCPConnectionTypeHTTP,
					ConnectionString: schemas.NewSecretVar(upstream.URL + "/mcp"),
					AuthType:         schemas.MCPAuthTypeClientCredentials,
					ClientCredentials: &schemas.MCPClientCredentialsConfig{
						ClientID:     schemas.NewSecretVar("svc"),
						ClientSecret: schemas.NewSecretVar("new-secret"),
					},
					TLSConfig:      &schemas.MCPTLSConfig{CACertPEM: schemas.NewSecretVar(bundledCAPEM)},
					ToolsToExecute: schemas.WhiteList{"new_tool"},
				}}},
			})

			require.Len(t, cfgOverride.boot.mcpClients, 1)
			require.NotNil(t, cfgOverride.boot.mcpClients[0].TLSConfig)
			assert.Equal(t, bundledCAPEM, cfgOverride.boot.mcpClients[0].TLSConfig.CACertPEM.GetValue())

			overridden, err := store.GetMCPClientByName(ctx, "cc_tls")
			require.NoError(t, err)
			require.NotNil(t, overridden.TLSConfig)
			assert.Equal(t, bundledCAPEM, overridden.TLSConfig.CACertPEM.GetValue(), "explicit file tls_config override must persist to SQLite")
		})
	}
}
