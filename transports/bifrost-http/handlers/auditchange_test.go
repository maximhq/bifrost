package handlers

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/scanner"
	"go/token"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/encrypt"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/objectstore"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib/libtest"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"gorm.io/gorm"
)

// auditChanges returns the audit changes a handler recorded on ctx.
func auditChanges(t *testing.T, ctx *fasthttp.RequestCtx) []configstore.AuditChange {
	t.Helper()
	changes, _ := ctx.UserValue(configstore.AuditChangesUserValueKey).([]configstore.AuditChange)
	return changes
}

// requireSingleAuditChange asserts exactly one change with the given event name and returns it.
func requireSingleAuditChange(t *testing.T, ctx *fasthttp.RequestCtx, eventName string) configstore.AuditChange {
	t.Helper()
	changes := auditChanges(t, ctx)
	if len(changes) != 1 {
		t.Fatalf("expected 1 audit change, got %d: %+v", len(changes), changes)
	}
	if changes[0].EventName != eventName {
		t.Fatalf("event name got %q, want %q", changes[0].EventName, eventName)
	}
	return changes[0]
}

// requireNoSecret fails when any snapshot of change contains secret.
func requireNoSecret(t *testing.T, change configstore.AuditChange, secret string) {
	t.Helper()
	if secret == "" {
		t.Fatal("secret under test must not be empty")
	}
	if strings.Contains(string(change.Before), secret) {
		t.Fatalf("before snapshot leaks the secret: %s", change.Before)
	}
	if strings.Contains(string(change.After), secret) {
		t.Fatalf("after snapshot leaks the secret: %s", change.After)
	}
}

// auditTestGovernanceManager is budgetOverrideTestGovernanceManager with a no-op RemoveVirtualKey.
type auditTestGovernanceManager struct {
	*budgetOverrideTestGovernanceManager
}

// RemoveVirtualKey does nothing; the tests only read the database.
func (auditTestGovernanceManager) RemoveVirtualKey(context.Context, string) error {
	return nil
}

// newAuditVKHandler builds a governance handler on a fresh SQLite store with one customer.
func newAuditVKHandler(t *testing.T) (*GovernanceHandler, configstore.ConfigStore) {
	t.Helper()
	SetLogger(&mockLogger{})
	store := setupPricingOverrideHandlerStore(t)
	if err := store.CreateEntity(context.Background(), &configstoreTables.TableEntity{EntityType: configstoreTables.EntityTypeCustomer, ID: "cust-audit", Name: "Audit Customer"}); err != nil {
		t.Fatalf("create customer: %v", err)
	}
	return &GovernanceHandler{configStore: store, manager: auditTestGovernanceManager{&budgetOverrideTestGovernanceManager{}}}, store
}

// createAuditVK creates a customer-owned VK through the handler and returns its id and plaintext value.
func createAuditVK(t *testing.T, h *GovernanceHandler, store configstore.ConfigStore) (*fasthttp.RequestCtx, string, string) {
	t.Helper()
	ctx := newTestRequestCtx(`{"name":"audit-vk","description":"first","owner":{"type":"customer","id":"cust-audit"}}`)
	h.createVirtualKey(ctx)
	if ctx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("create status=%d body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
	var resp struct {
		VirtualKey struct {
			ID string `json:"id"`
		} `json:"virtual_key"`
	}
	if err := json.Unmarshal(ctx.Response.Body(), &resp); err != nil {
		t.Fatalf("decode create response: %v", err)
	}
	vk, err := store.GetVirtualKey(context.Background(), resp.VirtualKey.ID)
	if err != nil {
		t.Fatalf("load created VK: %v", err)
	}
	return ctx, vk.ID, vk.Value.GetValue()
}

func TestAuditChange_VirtualKeyCreate(t *testing.T) {
	h, store := newAuditVKHandler(t)
	ctx, vkID, value := createAuditVK(t, h, store)

	change := requireSingleAuditChange(t, ctx, "virtual_key.created")
	if change.TargetType != "virtual_key" || change.TargetID != vkID || change.TargetName != "audit-vk" {
		t.Fatalf("unexpected target: %+v", change)
	}
	if change.Before != nil {
		t.Fatalf("create must have no before snapshot, got %s", change.Before)
	}
	if len(change.After) == 0 {
		t.Fatal("create must have an after snapshot")
	}
	requireNoSecret(t, change, value)
}

func TestAuditChange_VirtualKeyUpdate(t *testing.T) {
	h, store := newAuditVKHandler(t)
	_, vkID, value := createAuditVK(t, h, store)

	ctx := newTestRequestCtx(`{"description":"second"}`)
	ctx.SetUserValue("vk_id", vkID)
	h.updateVirtualKey(ctx)
	if ctx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("update status=%d body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
	}

	change := requireSingleAuditChange(t, ctx, "virtual_key.updated")
	if change.TargetID != vkID || change.TargetName != "audit-vk" {
		t.Fatalf("unexpected target: %+v", change)
	}
	if len(change.Before) == 0 || len(change.After) == 0 {
		t.Fatalf("update must carry both snapshots: before=%s after=%s", change.Before, change.After)
	}
	var before, after struct {
		Description string `json:"description"`
	}
	if err := json.Unmarshal(change.Before, &before); err != nil {
		t.Fatalf("decode before: %v", err)
	}
	if err := json.Unmarshal(change.After, &after); err != nil {
		t.Fatalf("decode after: %v", err)
	}
	if before.Description != "first" || after.Description != "second" {
		t.Fatalf("before/after descriptions got %q/%q, want first/second", before.Description, after.Description)
	}
	requireNoSecret(t, change, value)
}

// reloadFailingAuditGovernanceManager fails ReloadVirtualKey once failReload is set.
type reloadFailingAuditGovernanceManager struct {
	auditTestGovernanceManager
	failReload *bool
}

// ReloadVirtualKey fails after the test sets failReload, as a lost in-memory reload would.
func (m reloadFailingAuditGovernanceManager) ReloadVirtualKey(ctx context.Context, id string, opts ...livestore.RefreshOption) error {
	if *m.failReload {
		return errors.New("reload failed")
	}
	return m.auditTestGovernanceManager.ReloadVirtualKey(ctx, id, opts...)
}

// TestAuditChange_VirtualKeyUpdateRecordedWhenReloadFails pins that a committed key update is
// audited even when the in-memory reload after it fails and the handler answers 500.
func TestAuditChange_VirtualKeyUpdateRecordedWhenReloadFails(t *testing.T) {
	h, store := newAuditVKHandler(t)
	_, vkID, _ := createAuditVK(t, h, store)
	failReload := true
	h.manager = reloadFailingAuditGovernanceManager{auditTestGovernanceManager: h.manager.(auditTestGovernanceManager), failReload: &failReload}

	ctx := newTestRequestCtx(`{"description":"second"}`)
	ctx.SetUserValue("vk_id", vkID)
	h.updateVirtualKey(ctx)
	if code := ctx.Response.StatusCode(); code != fasthttp.StatusInternalServerError {
		t.Fatalf("expected 500 from the reload, got %d: %s", code, ctx.Response.Body())
	}
	change := requireSingleAuditChange(t, ctx, "virtual_key.updated")
	var after struct {
		Description string `json:"description"`
	}
	if err := json.Unmarshal(change.After, &after); err != nil {
		t.Fatalf("decode after: %v", err)
	}
	if after.Description != "second" {
		t.Fatalf("after snapshot got description %q, want the saved second", after.Description)
	}
}

func TestAuditChange_VirtualKeyUpdateRejectedRecordsNothing(t *testing.T) {
	h, store := newAuditVKHandler(t)
	_, vkID, _ := createAuditVK(t, h, store)

	ctx := newTestRequestCtx(`{"expires_at":"not-a-time"}`)
	ctx.SetUserValue("vk_id", vkID)
	h.updateVirtualKey(ctx)
	if ctx.Response.StatusCode() != fasthttp.StatusBadRequest {
		t.Fatalf("update status=%d body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
	if changes := auditChanges(t, ctx); len(changes) != 0 {
		t.Fatalf("a rejected update must record nothing, got %+v", changes)
	}
}

func TestAuditChange_VirtualKeyDelete(t *testing.T) {
	h, store := newAuditVKHandler(t)
	_, vkID, value := createAuditVK(t, h, store)

	ctx := newTestRequestCtx("")
	ctx.SetUserValue("vk_id", vkID)
	h.deleteVirtualKey(ctx)
	if ctx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("delete status=%d body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
	}

	change := requireSingleAuditChange(t, ctx, "virtual_key.deleted")
	if change.TargetID != vkID || change.TargetName != "audit-vk" {
		t.Fatalf("unexpected target: %+v", change)
	}
	if len(change.Before) == 0 || change.After != nil {
		t.Fatalf("delete must carry only a before snapshot: before=%s after=%s", change.Before, change.After)
	}
	requireNoSecret(t, change, value)
}

func TestAuditChange_ProviderKeyUpdate(t *testing.T) {
	SetLogger(&mockLogger{})
	lib.SetLogger(&mockLogger{})
	const storedValue = "sk-stored-audit-raw-0123456789abcdef"
	const newValue = "sk-updated-audit-raw-fedcba9876543210"

	h := withLiveProviders(&ProviderHandler{
		config: libtest.Config(t, map[schemas.ModelProvider]configstore.ProviderConfig{
			schemas.OpenAI: {},
		}, map[schemas.ModelProvider][]schemas.Key{
			schemas.OpenAI: {{
				ID:     "key-1",
				Name:   "openai-key",
				Value:  *schemas.NewSecretVar(storedValue),
				Weight: 1,
			}},
		}),
		manager: &mockProviderManager{},
	})
	attachBifrostClient(t, h.config)

	ctx := newTestRequestCtx(`{"name":"openai-key","value":"` + newValue + `","weight":2}`)
	ctx.SetUserValue("provider", string(schemas.OpenAI))
	ctx.SetUserValue("key_id", "key-1")
	h.updateProviderKey(ctx)
	if ctx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("update status=%d body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
	if got := h.config.GetProviderKeys(schemas.OpenAI)[0].Value.GetValue(); got != newValue {
		t.Fatalf("stored value not updated, got %q", got)
	}

	change := requireSingleAuditChange(t, ctx, "provider_key.updated")
	if change.TargetType != "provider_key" || change.TargetID != "key-1" || change.TargetName != "openai-key" {
		t.Fatalf("unexpected target: %+v", change)
	}
	if len(change.Before) == 0 || len(change.After) == 0 {
		t.Fatalf("update must carry both snapshots: before=%s after=%s", change.Before, change.After)
	}
	requireNoSecret(t, change, storedValue)
	requireNoSecret(t, change, newValue)
}

func TestAuditSkillOmitsFreeFormValues(t *testing.T) {
	snap := auditSkill(&configstoreTables.TableSkill{
		Name:             "s",
		Metadata:         configstoreTables.SkillStringMap{"api_key": "plaintext-secret"},
		ExtraFrontmatter: configstoreTables.SkillJSONMap{"token": "plaintext-secret"},
	})
	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "plaintext-secret") {
		t.Fatalf("skill snapshot leaks free-form values: %s", raw)
	}
	if !strings.Contains(string(raw), "api_key") || !strings.Contains(string(raw), "token") {
		t.Fatalf("skill snapshot should still list the keys: %s", raw)
	}
}

func TestAuditChange_VirtualKeyDeleteSnapshotIncludesBudgets(t *testing.T) {
	h, _ := newAuditVKHandler(t)
	createCtx := newTestRequestCtx(`{"name":"audit-vk","owner":{"type":"customer","id":"cust-audit"},"budgets":[{"max_limit":123.5,"reset_duration":"1d"}]}`)
	h.createVirtualKey(createCtx)
	if createCtx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("create status=%d body=%s", createCtx.Response.StatusCode(), createCtx.Response.Body())
	}
	var resp struct {
		VirtualKey struct {
			ID string `json:"id"`
		} `json:"virtual_key"`
	}
	if err := json.Unmarshal(createCtx.Response.Body(), &resp); err != nil {
		t.Fatalf("decode create response: %v", err)
	}

	ctx := newTestRequestCtx("")
	ctx.SetUserValue("vk_id", resp.VirtualKey.ID)
	h.deleteVirtualKey(ctx)
	if ctx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("delete status=%d body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
	change := requireSingleAuditChange(t, ctx, "virtual_key.deleted")
	if !strings.Contains(string(change.Before), "123.5") {
		t.Fatalf("deletion snapshot lost the key's budget: %s", change.Before)
	}
}

// auditVKUpdateStore serves the MCP update handler's VK assignment read with no rows.
// auditVKUpdateStore fails the VK assignment step's read, which runs after the
// client write has committed.
type auditVKUpdateStore struct {
	mockUpdateConfigStore
}

// GetVirtualKeyMCPConfigsByMCPClientID fails, as a store outage would.
func (s *auditVKUpdateStore) GetVirtualKeyMCPConfigsByMCPClientID(context.Context, uint) ([]configstoreTables.TableVirtualKeyMCPConfig, error) {
	return nil, errors.New("store unavailable")
}

// TestAuditChange_MCPClientUpdateRecordedWhenVKAssignmentFails pins that an
// update whose client write committed is audited even when the VK assignment
// step after it fails, and that the after snapshot keeps the fields the handler
// does not rebuild. Invalid vk_configs are refused before the client write, so
// the failure here is the store's.
func TestAuditChange_MCPClientUpdateRecordedWhenVKAssignmentFails(t *testing.T) {
	SetLogger(&mockLogger{})
	existing := &schemas.MCPClientConfig{
		ID:               "client-audit",
		Name:             "audit_mcp",
		EndpointSlug:     "audit-slug",
		ConnectionType:   schemas.MCPConnectionTypeHTTP,
		ConnectionString: schemas.NewSecretVar("https://example.invalid/mcp"),
		AuthType:         schemas.MCPAuthTypeNone,
	}
	store := libtest.WithSettings(t, &lib.Config{MCPConfig: &schemas.MCPConfig{}}, libtest.Settings{Client: &configstore.ClientConfig{}})
	libtest.MCPClients(t, store, existing)
	cfgStore := &auditVKUpdateStore{mockUpdateConfigStore{stored: mcpClientRow(existing)}}
	store.ConfigStore = cfgStore
	h := &MCPHandler{store: store, manager: &fakeMCPManagerVerifyOnly{}, governanceManager: pricingOverrideTestGovernanceManager{}}

	disabled := true
	body, err := json.Marshal(MCPClientUpdateRequest{
		Disabled:  &disabled,
		VKConfigs: &[]MCPVKConfigRequest{{VirtualKeyID: "vk-1", ToolsToExecute: schemas.WhiteList{"*"}}},
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	ctx := newBareRequestCtx()
	ctx.SetUserValue("id", existing.ID)
	ctx.Request.SetBody(body)
	h.updateMCPClient(ctx)

	if code := ctx.Response.StatusCode(); code != fasthttp.StatusInternalServerError {
		t.Fatalf("expected 500 from the VK assignment step, got %d: %s", code, ctx.Response.Body())
	}
	if cfgStore.updates != 1 {
		t.Fatalf("expected the client write to commit before the VK step, got %d writes", cfgStore.updates)
	}
	change := requireSingleAuditChange(t, ctx, "mcp_client.updated")
	if !strings.Contains(string(change.After), `"endpoint_slug":"audit-slug"`) {
		t.Fatalf("after snapshot dropped the unchanged endpoint slug: %s", change.After)
	}
}

// failingRemoveMCPManager fails the runtime removal after the row is deleted.
type failingRemoveMCPManager struct {
	MCPManager
}

func (failingRemoveMCPManager) RemoveMCPClient(context.Context, string) error {
	return errors.New("runtime removal failed")
}

// TestAuditChange_MCPClientDeleteRecordedWhenRuntimeRemovalFails pins that a
// delete is audited once the row is gone, even when the runtime removal fails.
func TestAuditChange_MCPClientDeleteRecordedWhenRuntimeRemovalFails(t *testing.T) {
	SetLogger(&mockLogger{})
	cfgStore := newRealOAuth2Store(t)
	if err := cfgStore.CreateMCPClientConfig(context.Background(), &schemas.MCPClientConfig{
		ID:               "mcp-audit-delete",
		Name:             "audit_delete",
		ConnectionType:   schemas.MCPConnectionTypeHTTP,
		ConnectionString: schemas.NewSecretVar("https://example.invalid/mcp"),
	}, nil); err != nil {
		t.Fatalf("create client: %v", err)
	}
	h := &MCPHandler{store: libtest.WithSettings(t, &lib.Config{LiveStore: liveStoreForTest(t), ConfigStore: cfgStore}, libtest.Settings{Client: &configstore.ClientConfig{}}), manager: failingRemoveMCPManager{}, governanceManager: pricingOverrideTestGovernanceManager{}}

	var req fasthttp.Request
	req.Header.SetMethod(fasthttp.MethodDelete)
	ctx := initCtx(&req)
	ctx.SetUserValue("id", "mcp-audit-delete")
	h.deleteMCPClient(ctx)

	if code := ctx.Response.StatusCode(); code != fasthttp.StatusInternalServerError {
		t.Fatalf("expected 500 from the runtime removal, got %d: %s", code, ctx.Response.Body())
	}
	change := requireSingleAuditChange(t, ctx, "mcp_client.deleted")
	if change.TargetID != "mcp-audit-delete" {
		t.Fatalf("unexpected target: %+v", change)
	}
}

// failingSettingsReloadManager fails the client and proxy reloads after the config is saved.
type failingSettingsReloadManager struct {
	stubConfigManager
}

// ReloadClientConfig fails as a re-read that still fails after its retries does.
func (failingSettingsReloadManager) ReloadClientConfig(context.Context, ...livestore.RefreshOption) error {
	return &lib.SavedNotAppliedError{Err: errors.New("reload failed")}
}

// ReloadProxyConfig fails as a re-read that still fails after its retries does.
func (failingSettingsReloadManager) ReloadProxyConfig(context.Context, ...livestore.RefreshOption) error {
	return &lib.SavedNotAppliedError{Err: errors.New("reload failed")}
}

// TestAuditChange_ProxyConfigRecordedWhenReloadFails pins that a saved proxy
// config is audited even when the live reload after it fails.
func TestAuditChange_ProxyConfigRecordedWhenReloadFails(t *testing.T) {
	SetLogger(&mockLogger{})
	h := &ConfigHandler{store: &lib.Config{ConfigStore: setupPricingOverrideHandlerStore(t)}, manager: failingSettingsReloadManager{}}

	ctx := newTestRequestCtx(`{"enabled":false,"type":"http","url":"http://proxy.example:8080"}`)
	h.updateProxyConfig(ctx)

	if code := ctx.Response.StatusCode(); code != fasthttp.StatusInternalServerError {
		t.Fatalf("expected 500 from the reload, got %d: %s", code, ctx.Response.Body())
	}
	change := requireSingleAuditChange(t, ctx, "proxy_config.updated")
	if !strings.Contains(string(change.After), "proxy.example") {
		t.Fatalf("after snapshot missing the saved URL: %s", change.After)
	}
}

// snapshotReadFailingStore fails the reads the proxy and metadata handlers
// take their before snapshots from, and counts the writes that follow.
type snapshotReadFailingStore struct {
	configstore.ConfigStore
	writes int
}

func (s *snapshotReadFailingStore) GetProxyConfig(context.Context) (*configstoreTables.GlobalProxyConfig, error) {
	return nil, errors.New("read failed")
}

func (s *snapshotReadFailingStore) UpdateProxyConfig(context.Context, *configstoreTables.GlobalProxyConfig) error {
	s.writes++
	return nil
}

func (s *snapshotReadFailingStore) GetClientMetadata(context.Context) (map[string]any, error) {
	return nil, errors.New("read failed")
}

func (s *snapshotReadFailingStore) UpdateClientMetadata(context.Context, map[string]any) error {
	s.writes++
	return nil
}

// TestAuditChange_SnapshotReadFailureBlocksWrite pins that a failed before
// read fails the request instead of writing and auditing an empty before.
func TestAuditChange_SnapshotReadFailureBlocksWrite(t *testing.T) {
	SetLogger(&mockLogger{})
	for name, run := range map[string]func(*ConfigHandler, *fasthttp.RequestCtx){
		"proxy":    (*ConfigHandler).updateProxyConfig,
		"metadata": (*ConfigHandler).updateMetadata,
	} {
		t.Run(name, func(t *testing.T) {
			cfgStore := &snapshotReadFailingStore{}
			h := &ConfigHandler{store: &lib.Config{ConfigStore: cfgStore}, manager: stubConfigManager{}}
			body := `{"theme":"dark"}`
			if name == "proxy" {
				body = `{"enabled":false,"type":"http","url":""}`
			}
			ctx := newTestRequestCtx(body)
			run(h, ctx)

			if code := ctx.Response.StatusCode(); code != fasthttp.StatusInternalServerError {
				t.Fatalf("expected 500, got %d: %s", code, ctx.Response.Body())
			}
			if cfgStore.writes != 0 {
				t.Fatalf("expected no write after a failed snapshot read, got %d", cfgStore.writes)
			}
			if changes := auditChanges(t, ctx); len(changes) != 0 {
				t.Fatalf("expected no audit change, got %+v", changes)
			}
		})
	}
}

func TestAuditDeletedIDsCapsTheList(t *testing.T) {
	ids := make([]string, auditDeletedIDsLimit+5)
	for i := range ids {
		ids[i] = "log-id"
	}
	snap := auditDeletedIDs(ids)
	if snap["count"] != len(ids) || snap["ids_truncated"] != true {
		t.Fatalf("expected full count and truncation flag, got %+v", snap)
	}
	if got := len(snap["ids"].([]string)); got != auditDeletedIDsLimit {
		t.Fatalf("expected %d ids, got %d", auditDeletedIDsLimit, got)
	}
	if small := auditDeletedIDs([]string{"a"}); small["ids_truncated"] != nil {
		t.Fatalf("a small delete must not be marked truncated: %+v", small)
	}
}

// TestAuditMCPClientMasksStdioCommandLine pins that an STDIO client's
// arguments and inline env values never reach the audit snapshot, while env
// names and the argument count stay so a change is still visible.
func TestAuditMCPClientMasksStdioCommandLine(t *testing.T) {
	cfg := &schemas.MCPClientConfig{
		ID:             "stdio-audit",
		Name:           "stdio_audit",
		ConnectionType: schemas.MCPConnectionTypeSTDIO,
		StdioConfig: &schemas.MCPStdioConfig{
			Command: "npx",
			Args:    []string{"server", "--token=arg-secret"},
			Envs:    []string{"API_TOKEN=env-secret", "HOME"},
		},
	}
	snap := string(auditMCPClient(&lib.Config{}, cfg))
	for _, secret := range []string{"arg-secret", "env-secret"} {
		if strings.Contains(snap, secret) {
			t.Fatalf("snapshot leaks %q: %s", secret, snap)
		}
	}
	var decoded struct {
		StdioConfig schemas.MCPStdioConfig `json:"stdio_config"`
	}
	if err := json.Unmarshal([]byte(snap), &decoded); err != nil {
		t.Fatalf("decode snapshot: %v", err)
	}
	got := decoded.StdioConfig
	if got.Command != "npx" || len(got.Args) != 2 || got.Args[1] != "<redacted>" {
		t.Fatalf("expected the command kept and every argument masked, got %+v", got)
	}
	if len(got.Envs) != 2 || got.Envs[0] != "API_TOKEN=<redacted>" || got.Envs[1] != "HOME" {
		t.Fatalf("expected env names kept and inline values masked, got %+v", got.Envs)
	}
	if cfg.StdioConfig.Args[1] != "--token=arg-secret" || cfg.StdioConfig.Envs[0] != "API_TOKEN=env-secret" {
		t.Fatalf("masking mutated the live config: %+v", cfg.StdioConfig)
	}
}

// TestAuditChange_ProxyURLPasswordMaskedWhenURLDoesNotParse pins that the audit snapshot
// masks a proxy URL's password even when the URL does not parse. A disabled update is not
// validated, so the restored password can be saved inside a malformed URL.
func TestAuditChange_ProxyURLPasswordMaskedWhenURLDoesNotParse(t *testing.T) {
	SetLogger(&mockLogger{})
	store := setupPricingOverrideHandlerStore(t)
	if err := store.UpdateProxyConfig(context.Background(), &configstoreTables.GlobalProxyConfig{
		Enabled: true, Type: "http", URL: "http://alice:secret@proxy.example:8080",
	}); err != nil {
		t.Fatalf("seed proxy config: %v", err)
	}
	h := &ConfigHandler{store: &lib.Config{ConfigStore: store}, manager: &proxyReloadRecorder{}}

	ctx := newTestRequestCtx(`{"enabled":false,"type":"http","url":"http://alice:<redacted>@proxy.example:bad"}`)
	h.updateProxyConfig(ctx)

	if code := ctx.Response.StatusCode(); code != fasthttp.StatusOK {
		t.Fatalf("expected 200, got %d: %s", code, ctx.Response.Body())
	}
	change := requireSingleAuditChange(t, ctx, "proxy_config.updated")
	if strings.Contains(string(change.Before), "secret") || strings.Contains(string(change.After), "secret") {
		t.Fatalf("audit snapshot carries the proxy password: before %s, after %s", change.Before, change.After)
	}
	if !strings.Contains(string(change.After), "proxy.example:bad") {
		t.Fatalf("after snapshot missing the saved URL: %s", change.After)
	}
}

// commitPointTestManager fails the method named in fail and reloads nothing otherwise.
type commitPointTestManager struct {
	pricingOverrideTestGovernanceManager
	fail string
}

var errCommitPointInjected = errors.New("injected failure after commit")

// ReloadVirtualKey fails when told to.
func (m *commitPointTestManager) ReloadVirtualKey(context.Context, string, ...livestore.RefreshOption) error {
	if m.fail == "ReloadVirtualKey" {
		return errCommitPointInjected
	}
	return nil
}

// RemoveVirtualKey does nothing.
func (m *commitPointTestManager) RemoveVirtualKey(context.Context, string) error {
	return nil
}

// RemoveModelConfig fails when fail names it.
func (m *commitPointTestManager) RemoveModelConfig(context.Context, string) error {
	if m.fail == "RemoveModelConfig" {
		return errCommitPointInjected
	}
	return nil
}

// ReloadEntity fails when told to.
func (m *commitPointTestManager) ReloadEntity(context.Context, string, string, ...livestore.RefreshOption) error {
	if m.fail == "ReloadEntity" {
		return errCommitPointInjected
	}
	return nil
}

// ReloadModelConfig fails when told to.
func (m *commitPointTestManager) ReloadModelConfig(context.Context, string, ...livestore.RefreshOption) error {
	if m.fail == "ReloadModelConfig" {
		return errCommitPointInjected
	}
	return nil
}

func (m *commitPointTestManager) ResetBudgetUsageInMemory(context.Context, BudgetUsageResetOwner, []string) error {
	if m.fail == "ResetBudgetUsageInMemory" {
		return errCommitPointInjected
	}
	return nil
}

func (m *commitPointTestManager) ReloadPricingOverride(context.Context, string, ...livestore.RefreshOption) error {
	if m.fail == "ReloadPricingOverride" {
		return errCommitPointInjected
	}
	return nil
}

// liveAuditChanges returns the recorded changes a handler did not discard.
func liveAuditChanges(ctx *fasthttp.RequestCtx) []configstore.AuditChange {
	changes, _ := ctx.UserValue(configstore.AuditChangesUserValueKey).([]configstore.AuditChange)
	out := make([]configstore.AuditChange, 0, len(changes))
	for _, c := range changes {
		if !c.Discarded {
			out = append(out, c)
		}
	}
	return out
}

// requireCommitPointChange asserts exactly one live change named eventName whose after
// snapshot has field equal to want.
func requireCommitPointChange(t *testing.T, ctx *fasthttp.RequestCtx, eventName, field string, want any) configstore.AuditChange {
	t.Helper()
	changes := liveAuditChanges(ctx)
	if len(changes) != 1 || changes[0].EventName != eventName {
		t.Fatalf("want one %s change, got %+v", eventName, changes)
	}
	var after map[string]any
	if err := json.Unmarshal(changes[0].After, &after); err != nil {
		t.Fatalf("decode after %s: %v", changes[0].After, err)
	}
	if field != "" && after[field] != want {
		t.Fatalf("after.%s = %v, want %v (after=%s)", field, after[field], want, changes[0].After)
	}
	return changes[0]
}

// requireRecordedOrNone asserts exactly one change named eventName when recorded, and none otherwise.
func requireRecordedOrNone(t *testing.T, changes []configstore.AuditChange, recorded bool, eventName string) {
	t.Helper()
	if recorded && (len(changes) != 1 || changes[0].EventName != eventName) {
		t.Fatalf("want one %s change, got %+v", eventName, changes)
	}
	if !recorded && len(changes) != 0 {
		t.Fatalf("want no changes, got %+v", changes)
	}
}

// requireSavedNotLoaded asserts the one answer for a saved write memory could not follow: a 500
// whose message is "<saved> in database but failed to reload in-memory state", carrying no error
// text, with the SavedNotAppliedCode code.
func requireSavedNotLoaded(t *testing.T, ctx *fasthttp.RequestCtx, saved string) {
	t.Helper()
	requireStatus(t, ctx, fasthttp.StatusInternalServerError)
	body := string(ctx.Response.Body())
	if !strings.Contains(body, saved+" in database but failed to reload in-memory state") || strings.Contains(body, errCommitPointInjected.Error()) {
		t.Fatalf("body = %s, want the saved-but-not-loaded answer for %q and no error text", body, saved)
	}
	if !strings.Contains(body, `"code":"`+SavedNotAppliedCode+`"`) {
		t.Fatalf("body = %s, want the %s code", body, SavedNotAppliedCode)
	}
}

func requireStatus(t *testing.T, ctx *fasthttp.RequestCtx, want int) {
	t.Helper()
	if got := ctx.Response.StatusCode(); got != want {
		t.Fatalf("status = %d, want %d: %s", got, want, ctx.Response.Body())
	}
}

func newCommitPointGovernanceHandler(t *testing.T) (*GovernanceHandler, *commitPointTestManager, configstore.ConfigStore) {
	t.Helper()
	SetLogger(&mockLogger{})
	store := setupPricingOverrideHandlerStore(t)
	if err := store.CreateEntity(context.Background(), &configstoreTables.TableEntity{EntityType: configstoreTables.EntityTypeCustomer, ID: "cust-audit", Name: "Audit Customer"}); err != nil {
		t.Fatalf("create customer: %v", err)
	}
	manager := &commitPointTestManager{}
	return &GovernanceHandler{configStore: store, manager: manager}, manager, store
}
func TestCommitPoint_VirtualKeyUpdateRecordedWhenReloadFails(t *testing.T) {
	h, manager, store := newCommitPointGovernanceHandler(t)
	_, vkID, value := createAuditVK(t, h, store)
	manager.fail = "ReloadVirtualKey"

	ctx := newTestRequestCtx(`{"description":"second"}`)
	ctx.SetUserValue("vk_id", vkID)
	h.updateVirtualKey(ctx)

	requireSavedNotLoaded(t, ctx, "Virtual key updated")
	change := requireCommitPointChange(t, ctx, "virtual_key.updated", "description", "second")
	requireNoSecret(t, change, value)
}

func TestCommitPoint_BudgetOverrideRecordedWhenReloadFails(t *testing.T) {
	h, manager, store := newCommitPointGovernanceHandler(t)
	ctx := context.Background()
	active := true
	vk := &configstoreTables.TableVirtualKey{ID: "vk-override", Name: "override", Value: *schemas.NewSecretVar("sk-bf-override"), IsActive: &active}
	if err := store.CreateVirtualKey(ctx, vk); err != nil {
		t.Fatalf("create virtual key: %v", err)
	}
	scopeID := vk.ID
	if err := store.CreateModelConfig(ctx, &configstoreTables.TableModelConfig{
		ID: "mc-override", ModelName: configstoreTables.ModelConfigAllModels, Scope: configstoreTables.ModelConfigScopeVirtualKey, ScopeID: &scopeID,
		Budgets: []configstoreTables.TableBudget{{ID: "budget-override", MaxLimit: 100, ResetDuration: "1d"}},
	}); err != nil {
		t.Fatalf("create model config: %v", err)
	}
	manager.fail = "ReloadVirtualKey"

	req := newTestRequestCtx(`{"amount":25,"mode":"cycles","cycles":4}`)
	req.SetUserValue("vk_id", vk.ID)
	req.SetUserValue("budget_id", "budget-override")
	h.updateVirtualKeyBudgetOverride(req)

	requireSavedNotLoaded(t, req, "Budget override updated")
	change := requireCommitPointChange(t, req, "virtual_key.budget_override_updated", "override_mode", "cycles")
	var after struct {
		Amount    *float64 `json:"override_amount"`
		Remaining *int     `json:"override_cycles_remaining"`
		Total     *int     `json:"override_cycles_total"`
		MaxLimit  float64  `json:"max_limit"`
	}
	if err := json.Unmarshal(change.After, &after); err != nil {
		t.Fatalf("decode after: %v", err)
	}
	if after.Amount == nil || *after.Amount != 25 || after.Remaining == nil || *after.Remaining != 4 || after.Total == nil || *after.Total != 4 || after.MaxLimit != 100 {
		t.Fatalf("after = %s, want amount 25, 4 of 4 cycles and max_limit 100", change.After)
	}
}

func TestCommitPoint_TeamUpdate(t *testing.T) {
	for _, tc := range []struct {
		name   string
		fail   string
		status int
	}{
		{"success records the row as stored", "", fasthttp.StatusOK},
		{"reload failure still records the write", "ReloadEntity", fasthttp.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, manager, store := newCommitPointGovernanceHandler(t)
			if err := store.CreateEntity(context.Background(), &configstoreTables.TableEntity{EntityType: configstoreTables.EntityTypeTeam, ID: "team-1", Name: "before"}); err != nil {
				t.Fatalf("create team: %v", err)
			}
			manager.fail = tc.fail
			ctx := newTestRequestCtx(`{"name":"after"}`)
			ctx.SetUserValue("entity_type", configstoreTables.EntityTypeTeam)
			ctx.SetUserValue("entity_id", "team-1")
			h.updateEntity(ctx)
			requireStatus(t, ctx, tc.status)
			if tc.status == fasthttp.StatusInternalServerError {
				requireSavedNotLoaded(t, ctx, "Team updated")
			}
			requireCommitPointChange(t, ctx, "team.updated", "name", "after")
		})
	}
}
func TestCommitPoint_CustomerUpdate(t *testing.T) {
	for _, tc := range []struct {
		name   string
		fail   string
		status int
	}{
		{"success records the row as stored", "", fasthttp.StatusOK},
		{"reload failure still records the write", "ReloadEntity", fasthttp.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, manager, _ := newCommitPointGovernanceHandler(t)
			manager.fail = tc.fail
			ctx := newTestRequestCtx(`{"name":"Renamed Customer"}`)
			ctx.SetUserValue("entity_type", configstoreTables.EntityTypeCustomer)
			ctx.SetUserValue("entity_id", "cust-audit")
			h.updateEntity(ctx)
			requireStatus(t, ctx, tc.status)
			if tc.status == fasthttp.StatusInternalServerError {
				requireSavedNotLoaded(t, ctx, "Customer updated")
			}
			requireCommitPointChange(t, ctx, "customer.updated", "name", "Renamed Customer")
		})
	}
}

// TestCommitPoint_GovernanceCreates pins both halves of a create's audit event: a successful
// create records the row as stored, which it reads after the reload, and a create whose reload
// fails still records the committed row; both carry the child rows saved in the same
// transaction, such as its rate limit.
func TestCommitPoint_GovernanceCreates(t *testing.T) {
	const rateLimit = `"rate_limit":{"request_max_limit":7,"request_reset_duration":"1m"}`
	for _, tc := range []struct {
		name      string
		fail      string
		body      string
		create    func(h *GovernanceHandler) fasthttp.RequestHandler
		event     string
		field     string
		want      string
		childRows bool
		created   int
	}{
		{"virtual key", "ReloadVirtualKey", `{"name":"audit-vk","owner":{"type":"customer","id":"cust-audit"},` + rateLimit + `,"budgets":[{"max_limit":5,"reset_duration":"1M"}]}`, func(h *GovernanceHandler) fasthttp.RequestHandler { return h.createVirtualKey }, "virtual_key.created", "name", "audit-vk", true, fasthttp.StatusOK},
		{"team", "ReloadEntity", `{"name":"audit-team",` + rateLimit + `}`, createEntityOfType(configstoreTables.EntityTypeTeam), "team.created", "name", "audit-team", true, fasthttp.StatusCreated},
		{"customer", "ReloadEntity", `{"name":"audit-customer",` + rateLimit + `}`, createEntityOfType(configstoreTables.EntityTypeCustomer), "customer.created", "name", "audit-customer", true, fasthttp.StatusCreated},
		{"model config", "ReloadModelConfig", `{"model_name":"gpt-4.1"}`, func(h *GovernanceHandler) fasthttp.RequestHandler { return h.createModelConfig }, "model_config.created", "model_name", "gpt-4.1", false, fasthttp.StatusOK},
	} {
		for _, fail := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s reload fails=%v", tc.name, fail), func(t *testing.T) {
				h, manager, _ := newCommitPointGovernanceHandler(t)
				status := tc.created
				if fail {
					manager.fail = tc.fail
					status = fasthttp.StatusInternalServerError
				}
				ctx := newTestRequestCtx(tc.body)
				tc.create(h)(ctx)
				requireStatus(t, ctx, status)
				if fail {
					requireSavedNotLoaded(t, ctx, map[string]string{
						"virtual_key.created":  "Virtual key created",
						"team.created":         "Team created",
						"customer.created":     "Customer created",
						"model_config.created": "Model config created",
					}[tc.event])
				}
				change := requireCommitPointChange(t, ctx, tc.event, tc.field, tc.want)
				if strings.Contains(string(change.After), `"value"`) {
					t.Fatalf("after snapshot carries a key value: %s", change.After)
				}
				var after map[string]any
				if err := json.Unmarshal(change.After, &after); err != nil {
					t.Fatalf("decode after %s: %v", change.After, err)
				}
				if !tc.childRows {
					return
				}
				rl, _ := after["rate_limit"].(map[string]any)
				if rl == nil || rl["request_max_limit"] != float64(7) {
					t.Fatalf("after snapshot missing the saved rate limit: %s", change.After)
				}
				if tc.name == "virtual key" {
					if budgets, _ := after["budgets"].([]any); len(budgets) != 1 {
						t.Fatalf("after snapshot missing the saved budget: %s", change.After)
					}
				}
			})
		}
	}
}

// createEntityOfType returns the entity create handler bound to one type, as the route would bind it.
func createEntityOfType(entityType string) func(h *GovernanceHandler) fasthttp.RequestHandler {
	return func(h *GovernanceHandler) fasthttp.RequestHandler {
		return func(ctx *fasthttp.RequestCtx) {
			ctx.SetUserValue("entity_type", entityType)
			h.createEntity(ctx)
		}
	}
}

func TestCommitPoint_ModelConfigUpdate(t *testing.T) {
	for _, tc := range []struct {
		name   string
		fail   string
		status int
	}{
		{"success records the row as stored", "", fasthttp.StatusOK},
		{"reload failure still records the write", "ReloadModelConfig", fasthttp.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, manager, store := newCommitPointGovernanceHandler(t)
			if err := store.CreateModelConfig(context.Background(), &configstoreTables.TableModelConfig{ID: "mc-1", ModelName: "gpt-4o", Scope: configstoreTables.ModelConfigScopeGlobal}); err != nil {
				t.Fatalf("create model config: %v", err)
			}
			manager.fail = tc.fail
			ctx := newTestRequestCtx(`{"model_name":"gpt-4.1"}`)
			ctx.SetUserValue("mc_id", "mc-1")
			h.updateModelConfig(ctx)
			requireStatus(t, ctx, tc.status)
			if tc.status == fasthttp.StatusInternalServerError {
				requireSavedNotLoaded(t, ctx, "Model config updated")
			}
			requireCommitPointChange(t, ctx, "model_config.updated", "model_name", "gpt-4.1")
		})
	}
}

func TestCommitPoint_ProviderGovernanceRecordedWhenUsageResetFails(t *testing.T) {
	h, manager, store := newCommitPointGovernanceHandler(t)
	if err := store.AddProvider(context.Background(), schemas.OpenAI, configstore.ProviderConfig{}); err != nil {
		t.Fatalf("add provider: %v", err)
	}
	seed := newTestRequestCtx(`{"budgets":[{"max_limit":10,"reset_duration":"1d"}]}`)
	seed.SetUserValue("provider_name", "openai")
	h.updateProviderGovernance(seed)
	requireStatus(t, seed, fasthttp.StatusOK)

	manager.fail = "ResetBudgetUsageInMemory"
	ctx := newTestRequestCtx(`{"budgets":[{"max_limit":20,"reset_duration":"1d"}],"reset_budget_usage":true}`)
	ctx.SetUserValue("provider_name", "openai")
	h.updateProviderGovernance(ctx)

	requireSavedNotLoaded(t, ctx, "Provider governance updated")
	change := requireCommitPointChange(t, ctx, "provider_governance.updated", "provider", "openai")
	var after ProviderGovernanceResponse
	if err := json.Unmarshal(change.After, &after); err != nil {
		t.Fatalf("decode after: %v", err)
	}
	if len(after.Budgets) != 1 || after.Budgets[0].MaxLimit != 20 {
		t.Fatalf("after = %s, want the new max_limit 20", change.After)
	}
}

// TestCommitPoint_ProviderGovernanceRemovalAnswersSavedNotLoadedWhenMemoryFails checks a provider
// governance update that removes every limit, which deletes the provider's model config, records
// the change and answers the saved-but-not-loaded 500 when the model config cannot leave memory.
func TestCommitPoint_ProviderGovernanceRemovalAnswersSavedNotLoadedWhenMemoryFails(t *testing.T) {
	h, manager, store := newCommitPointGovernanceHandler(t)
	if err := store.AddProvider(context.Background(), schemas.OpenAI, configstore.ProviderConfig{}); err != nil {
		t.Fatalf("add provider: %v", err)
	}
	seed := newTestRequestCtx(`{"budgets":[{"max_limit":10,"reset_duration":"1d"}]}`)
	seed.SetUserValue("provider_name", "openai")
	h.updateProviderGovernance(seed)
	requireStatus(t, seed, fasthttp.StatusOK)

	manager.fail = "RemoveModelConfig"
	ctx := newTestRequestCtx(`{"budgets":[]}`)
	ctx.SetUserValue("provider_name", "openai")
	h.updateProviderGovernance(ctx)

	requireSavedNotLoaded(t, ctx, "Provider governance updated")
	requireSingleAuditChange(t, ctx, "provider_governance.updated")
	if _, err := store.GetModelConfig(context.Background(), configstoreTables.ModelConfigScopeGlobal, nil, configstoreTables.ModelConfigAllModels, schemas.Ptr("openai")); !errors.Is(err, configstore.ErrNotFound) {
		t.Fatalf("model config read err = %v, want it deleted", err)
	}
}

// TestCommitPoint_ProviderGovernanceAnswersSavedNotLoadedWhenReloadFails checks a provider
// governance save whose in-memory reload fails records the change and answers the
// saved-but-not-loaded 500, instead of answering success with memory behind the database.
func TestCommitPoint_ProviderGovernanceAnswersSavedNotLoadedWhenReloadFails(t *testing.T) {
	h, manager, store := newCommitPointGovernanceHandler(t)
	if err := store.AddProvider(context.Background(), schemas.OpenAI, configstore.ProviderConfig{}); err != nil {
		t.Fatalf("add provider: %v", err)
	}
	manager.fail = "ReloadModelConfig"
	ctx := newTestRequestCtx(`{"budgets":[{"max_limit":10,"reset_duration":"1d"}]}`)
	ctx.SetUserValue("provider_name", "openai")
	h.updateProviderGovernance(ctx)

	requireSavedNotLoaded(t, ctx, "Provider governance updated")
	requireCommitPointChange(t, ctx, "provider_governance.updated", "provider", "openai")
}

// TestProviderGovernanceUpdateThatStoresNothingAnswersWhatIsStored checks that a provider
// governance update leaving a provider with no budget and no rate limit, which stores nothing,
// answers and records the provider as stored, with none of the request's settings.
func TestProviderGovernanceUpdateThatStoresNothingAnswersWhatIsStored(t *testing.T) {
	h, _, store := newCommitPointGovernanceHandler(t)
	if err := store.AddProvider(context.Background(), schemas.OpenAI, configstore.ProviderConfig{}); err != nil {
		t.Fatalf("add provider: %v", err)
	}
	ctx := newTestRequestCtx(`{"calendar_aligned":true}`)
	ctx.SetUserValue("provider_name", "openai")
	h.updateProviderGovernance(ctx)

	requireStatus(t, ctx, fasthttp.StatusOK)
	provider := "openai"
	if _, err := store.GetModelConfig(context.Background(), configstoreTables.ModelConfigScopeGlobal, nil, configstoreTables.ModelConfigAllModels, &provider); !errors.Is(err, configstore.ErrNotFound) {
		t.Fatalf("fixture check: expected nothing stored, got err=%v", err)
	}
	var body struct {
		Provider ProviderGovernanceResponse `json:"provider"`
	}
	if err := json.Unmarshal(ctx.Response.Body(), &body); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if want := (ProviderGovernanceResponse{Provider: "openai"}); !reflect.DeepEqual(body.Provider, want) {
		t.Fatalf("answer = %s, want the provider with no governance", ctx.Response.Body())
	}
	change := requireSingleAuditChange(t, ctx, "provider_governance.updated")
	var after ProviderGovernanceResponse
	if err := json.Unmarshal(change.After, &after); err != nil {
		t.Fatalf("decode after: %v", err)
	}
	if after.CalendarAligned {
		t.Fatalf("after = %s, want calendar_aligned false as stored", change.After)
	}
}

// failingVirtualMCPReloadManager fails every Virtual MCP reload, as a reload whose re-read ran out
// of retries does.
type failingVirtualMCPReloadManager struct{ GovernanceManager }

// ReloadVirtualMCP reports that the definition was saved but not loaded.
func (failingVirtualMCPReloadManager) ReloadVirtualMCP(context.Context, uint, ...livestore.RefreshOption) error {
	return &lib.SavedNotAppliedError{Err: errCommitPointInjected}
}

// TestCommitPoint_VirtualMCPWritesAnswerSavedNotLoadedWhenReloadFails checks a Virtual MCP create
// or update whose in-memory reload fails keeps the saved row, records the change and answers the
// saved-but-not-loaded 500, instead of answering success with memory behind the database.
func TestCommitPoint_VirtualMCPWritesAnswerSavedNotLoadedWhenReloadFails(t *testing.T) {
	SetLogger(&mockLogger{})
	store := setupPricingOverrideHandlerStore(t)
	h := &VirtualMCPHandler{store: &lib.Config{ConfigStore: store}, governanceManager: failingVirtualMCPReloadManager{}, logger: &mockLogger{}}

	create := newTestRequestCtx(`{"name":"research"}`)
	h.createVirtualMCP(create)
	requireSavedNotLoaded(t, create, "Virtual MCP created")
	requireCommitPointChange(t, create, "virtual_mcp.created", "name", "research")
	def, err := store.GetVirtualMCPByName(context.Background(), "research")
	if err != nil {
		t.Fatalf("the created definition is saved: %v", err)
	}

	update := runWithParams(h.updateVirtualMCP, `{"name":"renamed"}`, map[string]string{"id": strconv.FormatUint(uint64(def.ID), 10)})
	requireSavedNotLoaded(t, update, "Virtual MCP updated")
	requireCommitPointChange(t, update, "virtual_mcp.updated", "name", "renamed")
	if _, err := store.GetVirtualMCPByName(context.Background(), "renamed"); err != nil {
		t.Fatalf("the update is saved: %v", err)
	}
}

func TestCommitPoint_PricingOverrideRecordedWhenUpsertFails(t *testing.T) {
	h, manager, _ := newCommitPointGovernanceHandler(t)
	manager.fail = "ReloadPricingOverride"
	body := `{"name":"Override","scope_kind":"global","match_type":"exact","pattern":"gpt-4.1","request_types":["chat_completion"],"patch":{"input_cost_per_token":1}}`

	create := newTestRequestCtx(body)
	h.createPricingOverride(create)
	requireSavedNotLoaded(t, create, "Pricing override saved")
	created := requireCommitPointChange(t, create, "pricing_override.created", "name", "Override")

	update := newTestRequestCtx(`{"name":"Renamed","scope_kind":"global","match_type":"exact","pattern":"gpt-4.1","request_types":["chat_completion"],"patch":{"input_cost_per_token":2}}`)
	update.SetUserValue("id", created.TargetID)
	h.updatePricingOverride(update)
	requireSavedNotLoaded(t, update, "Pricing override saved")
	requireCommitPointChange(t, update, "pricing_override.updated", "name", "Renamed")
}

// keyReadBackFailingStore commits key writes but fails the read-back that follows them, with
// readErr when it is set and errCommitPointInjected otherwise.
type keyReadBackFailingStore struct {
	configstore.ConfigStore
	readErr error
}

// GetProviderKey fails every read of a key.
func (s *keyReadBackFailingStore) GetProviderKey(context.Context, schemas.ModelProvider, string) (*configstoreTables.TableKey, error) {
	if s.readErr != nil {
		return nil, s.readErr
	}
	return nil, errCommitPointInjected
}

func newKeyReadBackFailingHandler(t *testing.T, keys ...schemas.Key) (*ProviderHandler, configstore.ConfigStore) {
	t.Helper()
	SetLogger(&mockLogger{})
	lib.SetLogger(&mockLogger{})
	cfg := libtest.Config(t, map[schemas.ModelProvider]configstore.ProviderConfig{schemas.OpenAI: {}}, map[schemas.ModelProvider][]schemas.Key{schemas.OpenAI: keys})
	attachBifrostClient(t, cfg)
	store := cfg.ConfigStore
	h := withLiveProviders(&ProviderHandler{
		configStore: &keyReadBackFailingStore{ConfigStore: store},
		config:      cfg,
		manager:     &mockProviderManager{},
	})
	return h, store
}

func TestCommitPoint_ProviderKeyCreateRecordedWhenReadBackFails(t *testing.T) {
	h, store := newKeyReadBackFailingHandler(t)
	const secret = "sk-commit-point-create-0123456789abcdef"

	ctx := newTestRequestCtx(`{"name":"commit-key","value":"` + secret + `","weight":1}`)
	ctx.SetUserValue("provider", string(schemas.OpenAI))
	h.createProviderKey(ctx)

	requireSavedNotLoaded(t, ctx, "Provider key created")
	keys, err := store.GetProviderKeys(context.Background(), schemas.OpenAI)
	if err != nil || len(keys) != 1 {
		t.Fatalf("expected the key to be stored, got %+v %v", keys, err)
	}
	change := requireCommitPointChange(t, ctx, "provider_key.created", "name", "commit-key")
	requireNoSecret(t, change, secret)
}

// TestCommitPoint_ProviderKeyWritesAnswerAKeyGoneOnReadBackAsNotFound checks a key write whose
// read-back finds the key gone: it answers 404 as a read of the key does, after one read, and the
// write's change is recorded.
func TestCommitPoint_ProviderKeyWritesAnswerAKeyGoneOnReadBackAsNotFound(t *testing.T) {
	key := schemas.Key{ID: "key-1", Name: "commit-key", Value: *schemas.NewSecretVar("sk-commit-point-gone-0123456789abcdef"), Weight: 1}
	for _, tc := range []struct {
		event string
		body  string
		keyID string
	}{
		{"provider_key.created", `{"name":"new-key","value":"sk-commit-point-new-0123456789abcdef","weight":1}`, ""},
		{"provider_key.updated", `{"name":"renamed-key","weight":2}`, "key-1"},
	} {
		t.Run(tc.event, func(t *testing.T) {
			h, _ := newKeyReadBackFailingHandler(t, key)
			h.configStore.(*keyReadBackFailingStore).readErr = configstore.ErrNotFound
			ctx := newTestRequestCtx(tc.body)
			ctx.SetUserValue("provider", string(schemas.OpenAI))
			if tc.keyID == "" {
				h.createProviderKey(ctx)
			} else {
				ctx.SetUserValue("key_id", tc.keyID)
				h.updateProviderKey(ctx)
			}
			requireStatus(t, ctx, fasthttp.StatusNotFound)
			if body := string(ctx.Response.Body()); !strings.Contains(body, "Provider key not found") {
				t.Fatalf("body = %s, want the key's not-found answer", body)
			}
			if changes := liveAuditChanges(ctx); len(changes) != 1 || changes[0].EventName != tc.event {
				t.Fatalf("want one %s change, got %+v", tc.event, changes)
			}
		})
	}
}

func TestCommitPoint_ProviderKeyUpdateRecordedWhenReadBackFails(t *testing.T) {
	const oldSecret = "sk-commit-point-old-0123456789abcdef"
	const newSecret = "sk-commit-point-new-fedcba9876543210"
	key := schemas.Key{ID: "key-1", Name: "commit-key", Value: *schemas.NewSecretVar(oldSecret), Weight: 1}
	h, _ := newKeyReadBackFailingHandler(t, key)

	ctx := newTestRequestCtx(`{"name":"renamed-key","value":"` + newSecret + `","weight":2}`)
	ctx.SetUserValue("provider", string(schemas.OpenAI))
	ctx.SetUserValue("key_id", "key-1")
	h.updateProviderKey(ctx)

	requireSavedNotLoaded(t, ctx, "Provider key updated")
	change := requireCommitPointChange(t, ctx, "provider_key.updated", "name", "renamed-key")
	requireNoSecret(t, change, oldSecret)
	requireNoSecret(t, change, newSecret)
}

func TestCommitPoint_DeleteProvider(t *testing.T) {
	for _, tc := range []struct {
		name       string
		gone       bool  // the row is deleted elsewhere first
		failDelete bool  // the database delete fails
		removeErr  error // the memory step after the commit fails
		status     int
		recorded   bool
	}{
		{name: "success", status: fasthttp.StatusOK, recorded: true},
		{name: "already deleted", gone: true, status: fasthttp.StatusNotFound},
		{name: "nothing deleted", failDelete: true, status: fasthttp.StatusInternalServerError},
		{name: "deleted, cleanup failed", removeErr: &lib.SavedNotAppliedError{Err: errors.New("governance plugin not found")}, status: fasthttp.StatusInternalServerError, recorded: true},
		{name: "deleted, memory did not follow", removeErr: errCommitPointInjected, status: fasthttp.StatusInternalServerError, recorded: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			SetLogger(&mockLogger{})
			cfg := libtest.Config(t, map[schemas.ModelProvider]configstore.ProviderConfig{schemas.OpenAI: {}}, nil)
			if tc.gone {
				if err := cfg.ConfigStore.DeleteProvider(context.Background(), schemas.OpenAI); err != nil {
					t.Fatalf("delete elsewhere: %v", err)
				}
			}
			cfg.ConfigStore = &providerDeleteFailStore{ConfigStore: cfg.ConfigStore, failDelete: tc.failDelete}
			removed := 0
			h := withLiveProviders(&ProviderHandler{
				config: cfg,
				manager: &mockProviderManager{remove: func(context.Context, schemas.ModelProvider) error {
					removed++
					return tc.removeErr
				}},
			})
			ctx := newTestRequestCtx("")
			ctx.Request.Header.SetMethod(fasthttp.MethodDelete)
			ctx.SetUserValue("provider", string(schemas.OpenAI))
			h.deleteProvider(ctx)

			requireStatus(t, ctx, tc.status)
			if tc.removeErr != nil {
				requireSavedNotLoaded(t, ctx, "Provider deleted")
			}
			if tc.recorded != (removed == 1) {
				t.Fatalf("manager calls = %d, want one exactly when the delete committed", removed)
			}
			changes := liveAuditChanges(ctx)
			requireRecordedOrNone(t, changes, tc.recorded, "provider.deleted")
		})
	}
}

// failingRuntimeUpdateMCPManager reports the runtime as refusing the client once its row is
// written, as a runtime whose connect fails does, and leaves memory to the test's fixture.
type failingRuntimeUpdateMCPManager struct {
	fakeMCPManagerVerifyOnly
}

// ReloadMCPClient answers as a build that fails after memory took the change does.
func (*failingRuntimeUpdateMCPManager) ReloadMCPClient(_ context.Context, id string, _ ...livestore.RefreshOption) error {
	return lib.NotApplied(livestore.KindMCPClient, id, errors.New("runtime update failed"))
}

// rollbackStore counts the client writes and fails every one after the first when failRollback is
// set, so a write of the old row back after the first would show.
type rollbackStore struct {
	mockUpdateConfigStore
	failRollback bool
}

func (s *rollbackStore) UpdateMCPClientConfig(ctx context.Context, id string, row *configstoreTables.TableMCPClient) error {
	s.updates++
	if s.updates > 1 && s.failRollback {
		return errors.New("rollback write failed")
	}
	return nil
}

// TestCommitPoint_MCPClientUpdateRuntimeFailureKeepsTheEdit checks that an MCP client update the
// runtime refuses once its row is written keeps the saved edit instead of writing the old row back,
// records the change and answers the saved-but-not-loaded 500.
func TestCommitPoint_MCPClientUpdateRuntimeFailureKeepsTheEdit(t *testing.T) {
	SetLogger(&mockLogger{})
	existing := &schemas.MCPClientConfig{ID: "client-rb", Name: "rb_mcp", EndpointSlug: "rb-slug", ConnectionType: schemas.MCPConnectionTypeHTTP, ConnectionString: schemas.NewSecretVar("https://example.invalid/mcp"), AuthType: schemas.MCPAuthTypeNone}
	store := libtest.MCPClients(t, libtest.WithSettings(t, &lib.Config{MCPConfig: &schemas.MCPConfig{}}, libtest.Settings{Client: &configstore.ClientConfig{}}), existing)
	cfgStore := &rollbackStore{mockUpdateConfigStore: mockUpdateConfigStore{stored: mcpClientRow(existing)}}
	store.ConfigStore = cfgStore
	h := &MCPHandler{store: store, manager: &failingRuntimeUpdateMCPManager{}, governanceManager: pricingOverrideTestGovernanceManager{}}

	disabled := true
	body, err := json.Marshal(MCPClientUpdateRequest{Disabled: &disabled})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	ctx := &fasthttp.RequestCtx{}
	ctx.SetUserValue("id", existing.ID)
	ctx.Request.SetBody(body)
	h.updateMCPClient(ctx)

	requireSavedNotLoaded(t, ctx, "MCP client updated")
	if cfgStore.updates != 1 {
		t.Fatalf("expected the write alone, with no rollback write, got %d writes", cfgStore.updates)
	}
	requireRecordedOrNone(t, liveAuditChanges(ctx), true, "mcp_client.updated")
}

// notLoadedUpdateMCPManager reports an MCP client update as saved but not loaded into memory, as an
// update whose re-read ran out of retries does.
type notLoadedUpdateMCPManager struct {
	fakeMCPManagerVerifyOnly
}

// ReloadMCPClient reports the saved edit as not loaded.
func (*notLoadedUpdateMCPManager) ReloadMCPClient(context.Context, string, ...livestore.RefreshOption) error {
	return &lib.SavedNotAppliedError{Err: errCommitPointInjected}
}

// TestCommitPoint_MCPClientUpdateKeepsTheEditWhenOnlyTheReloadFails checks an MCP client update
// whose re-read into memory fails keeps the saved edit instead of writing the old row back, records
// the change and answers the saved-but-not-loaded 500.
func TestCommitPoint_MCPClientUpdateKeepsTheEditWhenOnlyTheReloadFails(t *testing.T) {
	SetLogger(&mockLogger{})
	existing := &schemas.MCPClientConfig{ID: "client-nl", Name: "nl_mcp", EndpointSlug: "nl-slug", ConnectionType: schemas.MCPConnectionTypeHTTP, AuthType: schemas.MCPAuthTypeNone, ConnectionString: schemas.NewSecretVar("http://upstream.invalid/mcp")}
	store := libtest.MCPClients(t, libtest.WithSettings(t, &lib.Config{MCPConfig: &schemas.MCPConfig{}}, libtest.Settings{Client: &configstore.ClientConfig{}}), existing)
	cfgStore := &rollbackStore{mockUpdateConfigStore: mockUpdateConfigStore{stored: mcpClientRow(existing)}}
	store.ConfigStore = cfgStore
	h := &MCPHandler{store: store, manager: &notLoadedUpdateMCPManager{}, governanceManager: pricingOverrideTestGovernanceManager{}}

	disabled := true
	body, err := json.Marshal(MCPClientUpdateRequest{Disabled: &disabled})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	ctx := &fasthttp.RequestCtx{}
	ctx.SetUserValue("id", existing.ID)
	ctx.Request.SetBody(body)
	h.updateMCPClient(ctx)

	requireSavedNotLoaded(t, ctx, "MCP client updated")
	if cfgStore.updates != 1 {
		t.Fatalf("expected the write alone, with no rollback write, got %d writes", cfgStore.updates)
	}
	requireRecordedOrNone(t, liveAuditChanges(ctx), true, "mcp_client.updated")
}

// storedDiscoveryRollbackStore holds per_user_discovery on in the stored row and fails the rollback write.
type storedDiscoveryRollbackStore struct {
	rollbackStore
}

// GetMCPClientByID returns the stored row with per_user_discovery on.
func (s *storedDiscoveryRollbackStore) GetMCPClientByID(ctx context.Context, id string) (*configstoreTables.TableMCPClient, error) {
	row, err := s.rollbackStore.GetMCPClientByID(ctx, id)
	if err != nil {
		return nil, err
	}
	on := true
	row.PerUserDiscovery = &on
	return row, nil
}

// TestCommitPoint_MCPClientUpdateRuntimeFailureKeepsStoredDiscovery: the stored row has
// per_user_discovery on while the running client has it off. An update that omits the flag merges
// onto the stored row, so it brings the runtime up to the stored value; when the runtime refuses
// it, the write stands, the change is recorded with the stored value, and the handler leaves memory
// to its manager, which did not take the edit here.
func TestCommitPoint_MCPClientUpdateRuntimeFailureKeepsStoredDiscovery(t *testing.T) {
	SetLogger(&mockLogger{})
	off := false
	existing := &schemas.MCPClientConfig{ID: "client-pud", Name: "pud_mcp", EndpointSlug: "pud-slug", ConnectionType: schemas.MCPConnectionTypeHTTP, ConnectionString: schemas.NewSecretVar("https://example.invalid/mcp"), AuthType: schemas.MCPAuthTypePerUserHeaders, PerUserHeaderKeys: []string{"X-Api-Key"}, PerUserDiscovery: &off}
	store := libtest.MCPClients(t, libtest.WithSettings(t, &lib.Config{MCPConfig: &schemas.MCPConfig{}}, libtest.Settings{Client: &configstore.ClientConfig{}}), existing)
	store.ConfigStore = &storedDiscoveryRollbackStore{rollbackStore{mockUpdateConfigStore: mockUpdateConfigStore{stored: mcpClientRow(existing)}, failRollback: true}}
	h := &MCPHandler{store: store, manager: withEvictions(&failingRuntimeUpdateMCPManager{}, &evictionLog{}), governanceManager: pricingOverrideTestGovernanceManager{}}

	disabled := true
	body, err := json.Marshal(MCPClientUpdateRequest{Disabled: &disabled})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	ctx := &fasthttp.RequestCtx{}
	ctx.SetUserValue("id", existing.ID)
	ctx.Request.SetBody(body)
	h.updateMCPClient(ctx)

	requireStatus(t, ctx, fasthttp.StatusInternalServerError)
	change := requireCommitPointChange(t, ctx, "mcp_client.updated", "per_user_discovery", true)
	live, ok := store.LiveStore.Collections.MCPClients.Get(existing.ID)
	if !ok || live.Config.PerUserDiscovery == nil || *live.Config.PerUserDiscovery {
		t.Fatalf("live config must keep its own value, live = %+v, after = %s", live, change.After)
	}
}

// readBackFailingMCPStore commits the client update and fails the read-back after it, with readErr
// when it is set and errCommitPointInjected otherwise.
type readBackFailingMCPStore struct {
	configstore.ConfigStore
	updated bool
	readErr error
}

// UpdateMCPClientConfig commits the update and arms the failing read-back.
func (s *readBackFailingMCPStore) UpdateMCPClientConfig(ctx context.Context, id string, row *configstoreTables.TableMCPClient) error {
	s.updated = true
	return s.ConfigStore.UpdateMCPClientConfig(ctx, id, row)
}

// GetMCPClientByID fails every read of a client once the update committed.
func (s *readBackFailingMCPStore) GetMCPClientByID(ctx context.Context, id string) (*configstoreTables.TableMCPClient, error) {
	if s.updated {
		if s.readErr != nil {
			return nil, s.readErr
		}
		return nil, errCommitPointInjected
	}
	return s.ConfigStore.GetMCPClientByID(ctx, id)
}

// TestCommitPoint_MCPClientDiscoveryFlipReadBackFindsTheClientGone checks a committed
// per_user_discovery flip whose read-back finds the client gone: it answers 404 as a read of the
// client does, and the flip's change is recorded.
func TestCommitPoint_MCPClientDiscoveryFlipReadBackFindsTheClientGone(t *testing.T) {
	h, _ := newOpenAPITestHandler(t)
	h.manager = withEvictions(h.manager, &evictionLog{})
	client := headersNotesClient()
	createSignInClient(t, h.store.ConfigStore, client, false)
	loadMCPClient(t, h, client.ID)
	h.store.ConfigStore = &readBackFailingMCPStore{ConfigStore: h.store.ConfigStore, readErr: configstore.ErrNotFound}

	var req fasthttp.Request
	req.Header.SetMethod(fasthttp.MethodPut)
	req.Header.SetContentType("application/json")
	req.SetBodyString(`{"per_user_discovery":true}`)
	ctx := initCtx(&req)
	ctx.SetUserValue("id", client.ID)
	h.updateMCPClient(ctx)

	requireStatus(t, ctx, fasthttp.StatusNotFound)
	if body := string(ctx.Response.Body()); !strings.Contains(body, "MCP client not found") {
		t.Fatalf("body = %s, want the client's not-found answer", body)
	}
	requireCommitPointChange(t, ctx, "mcp_client.updated", "per_user_discovery", true)
}

func TestCommitPoint_MCPClientDiscoveryFlipReadBackFailure(t *testing.T) {
	h, _ := newOpenAPITestHandler(t)
	h.manager = withEvictions(h.manager, &evictionLog{})
	client := headersNotesClient()
	createSignInClient(t, h.store.ConfigStore, client, false)
	loadMCPClient(t, h, client.ID)
	h.store.ConfigStore = &readBackFailingMCPStore{ConfigStore: h.store.ConfigStore}

	var req fasthttp.Request
	req.Header.SetMethod(fasthttp.MethodPut)
	req.Header.SetContentType("application/json")
	req.SetBodyString(`{"per_user_discovery":true,"disabled":true}`)
	ctx := initCtx(&req)
	ctx.SetUserValue("id", client.ID)
	h.updateMCPClient(ctx)

	requireSavedNotLoaded(t, ctx, "MCP client updated")
	change := requireCommitPointChange(t, ctx, "mcp_client.updated", "per_user_discovery", true)
	var after map[string]any
	if err := json.Unmarshal(change.After, &after); err != nil {
		t.Fatalf("decode after: %v", err)
	}
	if after["disabled"] != true {
		t.Fatalf("after.disabled = %v, want the committed true (after=%s)", after["disabled"], change.After)
	}
}

// providerDeleteFailStore fails a provider delete before it commits when failDelete is set.
type providerDeleteFailStore struct {
	configstore.ConfigStore
	failDelete bool
}

// DeleteProvider fails when failDelete is set, and deletes through the store otherwise.
func (s *providerDeleteFailStore) DeleteProvider(ctx context.Context, provider schemas.ModelProvider, tx ...*gorm.DB) error {
	if s.failDelete {
		return errCommitPointInjected
	}
	return s.ConfigStore.DeleteProvider(ctx, provider, tx...)
}

const commitPointProxySecret = "proxy-secret-commit-point"

func commitPointProviderBody(t *testing.T) []byte {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"provider":               "audit-openai",
		"custom_provider_config": map[string]any{"base_provider_type": "openai", "is_key_less": true},
		"proxy_config":           map[string]any{"type": "http", "url": "http://proxy.internal:3128", "username": "proxy-user", "password": commitPointProxySecret},
	})
	if err != nil {
		t.Fatalf("marshal provider body: %v", err)
	}
	return body
}

// TestCommitPoint_ProviderCreateKeepsTheRowItCouldNotApply checks a provider create whose instance
// cannot be built after the write keeps the row, records the change once and answers the
// saved-but-not-applied 500: nothing deletes what the create saved.
func TestCommitPoint_ProviderCreateKeepsTheRowItCouldNotApply(t *testing.T) {
	SetLogger(&mockLogger{})
	lib.SetLogger(&mockLogger{})
	cfg := libtest.WithProviders(t, libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{}}), nil, nil)
	h := withLiveProviders(&ProviderHandler{
		config:  cfg,
		client:  newProviderTestClient(t, cfg),
		manager: &mockProviderManager{reloadErr: &lib.NotAppliedError{Kind: livestore.KindProvider, ID: "audit-openai", Err: errCommitPointInjected}},
	})
	ctx := newTestRequestCtx(string(commitPointProviderBody(t)))
	ctx.Request.Header.SetMethod(fasthttp.MethodPost)
	h.addProvider(ctx)

	requireSavedNotLoaded(t, ctx, "Provider created")
	stored, err := cfg.ConfigStore.GetProvidersConfig(context.Background())
	if err != nil {
		t.Fatalf("read providers: %v", err)
	}
	if _, kept := stored["audit-openai"]; !kept {
		t.Fatal("the created provider is kept")
	}
	changes := liveAuditChanges(ctx)
	requireRecordedOrNone(t, changes, true, "provider.created")
	requireNoSecret(t, changes[0], commitPointProxySecret)
}

// TestCommitPoint_ProviderCreateKeepsTheRowWhenOnlyTheReloadFails checks a provider create whose
// follow-up reload fails to load the saved row into memory keeps the provider instead of rolling
// it back, records the change and answers the saved-but-not-loaded 500.
func TestCommitPoint_ProviderCreateKeepsTheRowWhenOnlyTheReloadFails(t *testing.T) {
	SetLogger(&mockLogger{})
	lib.SetLogger(&mockLogger{})
	cfg := libtest.WithProviders(t, libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{}}), nil, nil)
	h := withLiveProviders(&ProviderHandler{
		config:  cfg,
		manager: &mockProviderManager{reloadErr: &lib.SavedNotAppliedError{Err: errCommitPointInjected}},
	})
	ctx := newTestRequestCtx(string(commitPointProviderBody(t)))
	ctx.Request.Header.SetMethod(fasthttp.MethodPost)
	h.addProvider(ctx)

	requireSavedNotLoaded(t, ctx, "Provider created")
	requireCreatedProviderRecorded(t, ctx, cfg)
}

// newProviderRefreshFailingConfig saves providers to sqlite while its live store has no database to re-read them from.
func newProviderRefreshFailingConfig(t *testing.T) *lib.Config {
	t.Helper()
	SetLogger(&mockLogger{})
	lib.SetLogger(&mockLogger{})
	store := libtest.WithProviders(t, &lib.Config{}, nil, nil).ConfigStore
	cfg := libtest.FileOnly(t, libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{}}), nil, nil)
	cfg.ConfigStore = store
	return cfg
}

func requireCreatedProviderRecorded(t *testing.T, ctx *fasthttp.RequestCtx, cfg *lib.Config) {
	t.Helper()
	requireStatus(t, ctx, fasthttp.StatusInternalServerError)
	stored, err := cfg.ConfigStore.GetProvidersConfig(context.Background())
	if err != nil {
		t.Fatalf("read providers: %v", err)
	}
	if _, ok := stored["audit-openai"]; !ok {
		t.Fatal("the provider must be stored although the request failed")
	}
	changes := liveAuditChanges(ctx)
	requireRecordedOrNone(t, changes, true, "provider.created")
	requireNoSecret(t, changes[0], commitPointProxySecret)
}

func TestCommitPoint_ProviderCreateRefreshFailure(t *testing.T) {
	cfg := newProviderRefreshFailingConfig(t)
	h := withLiveProviders(&ProviderHandler{config: cfg, manager: &mockProviderManager{}})
	ctx := newTestRequestCtx(string(commitPointProviderBody(t)))
	ctx.Request.Header.SetMethod(fasthttp.MethodPost)
	h.addProvider(ctx)
	requireSavedNotLoaded(t, ctx, "Provider created")
	requireCreatedProviderRecorded(t, ctx, cfg)
}

func TestCommitPoint_ProviderUpsertRefreshFailure(t *testing.T) {
	cfg := newProviderRefreshFailingConfig(t)
	h := withLiveProviders(&ProviderHandler{config: cfg, manager: &mockProviderManager{}})
	body := strings.Replace(string(commitPointProviderBody(t)), "{", `{"concurrency_and_buffer_size":{"concurrency":1,"buffer_size":10},`, 1)
	ctx := newTestRequestCtx(body)
	ctx.Request.Header.SetMethod(fasthttp.MethodPut)
	ctx.SetUserValue("provider", "audit-openai")
	h.updateProvider(ctx)
	requireSavedNotLoaded(t, ctx, "Provider created")
	requireCreatedProviderRecorded(t, ctx, cfg)
}

func TestCommitPoint_ProviderUpsertUpdateRejectedAfterAdd(t *testing.T) {
	SetLogger(&mockLogger{})
	lib.SetLogger(&mockLogger{})
	cfg := libtest.WithProviders(t, libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{}}), nil, nil)
	cfg.ConfigStore = providerUpdateRejectingStore{ConfigStore: cfg.ConfigStore}
	h := withLiveProviders(&ProviderHandler{config: cfg, manager: &mockProviderManager{}})
	body := strings.Replace(string(commitPointProviderBody(t)), "{", `{"concurrency_and_buffer_size":{"concurrency":1,"buffer_size":10},`, 1)
	ctx := newTestRequestCtx(body)
	ctx.Request.Header.SetMethod(fasthttp.MethodPut)
	ctx.SetUserValue("provider", "audit-openai")
	h.updateProvider(ctx)
	requireCreatedProviderRecorded(t, ctx, cfg)
	if !cfg.IsProviderConfigured("audit-openai") {
		t.Fatal("memory must follow the committed add although the update was rejected")
	}
}

// providerUpdateRejectingStore refuses the provider update write.
type providerUpdateRejectingStore struct {
	configstore.ConfigStore
}

func (providerUpdateRejectingStore) UpdateProvider(context.Context, schemas.ModelProvider, configstore.ProviderConfig, ...*gorm.DB) error {
	return errCommitPointInjected
}

func TestCommitPoint_ProviderUpdateRejectedWriteRecordsNothing(t *testing.T) {
	SetLogger(&mockLogger{})
	lib.SetLogger(&mockLogger{})
	cfg := libtest.WithProviders(t, libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{}}), nil, nil)
	store := cfg.ConfigStore
	h := withLiveProviders(&ProviderHandler{
		config:  cfg,
		manager: &mockProviderManager{},
	})
	addCtx := newTestRequestCtx(string(commitPointProviderBody(t)))
	addCtx.Request.Header.SetMethod(fasthttp.MethodPost)
	h.addProvider(addCtx)
	requireStatus(t, addCtx, fasthttp.StatusOK)
	before, err := store.GetProvidersConfig(context.Background())
	if err != nil {
		t.Fatalf("read providers: %v", err)
	}
	cfg.ConfigStore = providerUpdateRejectingStore{ConfigStore: store}

	ctx := newTestRequestCtx(`{"concurrency_and_buffer_size":{"concurrency":3,"buffer_size":6},"custom_provider_config":{"base_provider_type":"openai","is_key_less":true}}`)
	ctx.Request.Header.SetMethod(fasthttp.MethodPut)
	ctx.SetUserValue("provider", "audit-openai")
	h.updateProvider(ctx)

	requireStatus(t, ctx, fasthttp.StatusInternalServerError)
	after, err := store.GetProvidersConfig(context.Background())
	if err != nil {
		t.Fatalf("read providers: %v", err)
	}
	if !reflect.DeepEqual(before["audit-openai"].ConcurrencyAndBufferSize, after["audit-openai"].ConcurrencyAndBufferSize) {
		t.Fatalf("stored concurrency changed from %+v to %+v after a rejected write", before["audit-openai"].ConcurrencyAndBufferSize, after["audit-openai"].ConcurrencyAndBufferSize)
	}
	requireRecordedOrNone(t, liveAuditChanges(ctx), false, "provider.updated")
}

func TestCommitPoint_ProviderUpdateRecordedWhenRuntimeRebuildFails(t *testing.T) {
	SetLogger(&mockLogger{})
	lib.SetLogger(&mockLogger{})
	cfg := libtest.WithProviders(t, libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{}}), nil, nil)
	store := cfg.ConfigStore
	manager := &mockProviderManager{}
	h := withLiveProviders(&ProviderHandler{
		config:  cfg,
		manager: manager,
	})
	addCtx := newTestRequestCtx(string(commitPointProviderBody(t)))
	addCtx.Request.Header.SetMethod(fasthttp.MethodPost)
	h.addProvider(addCtx)
	requireStatus(t, addCtx, fasthttp.StatusOK)

	// The manager's rebuild of the provider's instance fails once the update is stored.
	manager.reloadErr = &lib.SavedNotAppliedError{Err: errCommitPointInjected}

	ctx := newTestRequestCtx(`{"concurrency_and_buffer_size":{"concurrency":3,"buffer_size":6},"custom_provider_config":{"base_provider_type":"openai","is_key_less":true},"proxy_config":{"type":"http","url":"http://proxy.internal:3128","username":"proxy-user","password":"` + commitPointProxySecret + `"}}`)
	ctx.Request.Header.SetMethod(fasthttp.MethodPut)
	ctx.SetUserValue("provider", "audit-openai")
	h.updateProvider(ctx)

	requireStatus(t, ctx, fasthttp.StatusInternalServerError)
	stored, err := store.GetProvidersConfig(context.Background())
	if err != nil {
		t.Fatalf("read providers: %v", err)
	}
	if got := stored["audit-openai"].ConcurrencyAndBufferSize; got == nil || got.Concurrency != 3 {
		t.Fatalf("stored concurrency = %+v, want the committed update", got)
	}
	changes := liveAuditChanges(ctx)
	requireRecordedOrNone(t, changes, true, "provider.updated")
	requireNoSecret(t, changes[0], commitPointProxySecret)
}

// runWithParams runs handler on a fresh request and returns its context.
func runWithParams(handler fasthttp.RequestHandler, body string, params map[string]string) *fasthttp.RequestCtx {
	ctx := newTestRequestCtx(body)
	for key, value := range params {
		ctx.SetUserValue(key, value)
	}
	handler(ctx)
	return ctx
}

func TestCommitPoint_ModelRouterWritesRecordedWhenServingFails(t *testing.T) {
	h, manager, _ := modelRouterHandler(t)
	modelRouterOK(t, h.createModelRouter, routerBody("support", "Support"), nil)
	manager.serveErr = errors.New("plugin is restarting")
	support := modelRouterPath("support")

	for _, step := range []struct {
		event   string
		handler fasthttp.RequestHandler
		body    string
		params  map[string]string
		saved   string // the change the saved-but-not-loaded answer names; deletes answer their own way
	}{
		{"model_router.created", h.createModelRouter, routerBody("late", "Late"), nil, "Model router created"},
		{"model_router.updated", h.updateModelRouter, `{"name":"Renamed"}`, support, "Model router updated"},
		{"model_router.targets_updated", h.setModelRouterTargets, `{"targets":[{"tier":"SIMPLE","provider":"openai","model":"gpt-4o-mini","weight":1}]}`, support, "Model router targets updated"},
		{"model_router.routing_updated", h.setModelRouterRouting, `{"enabled":true,"priority":5}`, support, "Model router routing updated"},
		{"model_router.reset", h.resetModelRouter, "", support, "Model router reset"},
		{"model_router.deleted", h.deleteModelRouter, "", support, ""},
	} {
		t.Run(step.event, func(t *testing.T) {
			ctx := runWithParams(step.handler, step.body, step.params)
			requireStatus(t, ctx, fasthttp.StatusInternalServerError)
			if step.saved != "" {
				requireSavedNotLoaded(t, ctx, step.saved)
				if strings.Contains(string(ctx.Response.Body()), manager.serveErr.Error()) {
					t.Fatalf("body = %s, want no error text", ctx.Response.Body())
				}
			}
			changes := liveAuditChanges(ctx)
			if len(changes) != 1 || changes[0].EventName != step.event {
				t.Fatalf("want one %s change, got %+v", step.event, changes)
			}
		})
	}
}

func TestCommitPoint_ModelRouterUpdateFallbackKeepsStoredTargets(t *testing.T) {
	h, manager, _ := modelRouterHandler(t)
	modelRouterOK(t, h.createModelRouter, routerBody("support", "Support"), nil)
	support := modelRouterPath("support")
	modelRouterOK(t, h.setModelRouterTargets, `{"targets":[{"tier":"SIMPLE","provider":"openai","model":"gpt-4o-mini","weight":1}]}`, support)
	manager.serveErr = errors.New("plugin is restarting")

	ctx := runWithParams(h.updateModelRouter, `{"name":"Renamed"}`, support)
	requireStatus(t, ctx, fasthttp.StatusInternalServerError)
	change := requireCommitPointChange(t, ctx, "model_router.updated", "name", "Renamed")
	if !strings.Contains(string(change.After), "gpt-4o-mini") {
		t.Fatalf("after = %s, want the stored targets kept", change.After)
	}
}

func TestCommitPoint_ModelRouterCreateFallbackHasDefaultRouting(t *testing.T) {
	h, manager, store := modelRouterHandler(t)
	manager.serveErr = errors.New("plugin is restarting")

	ctx := runWithParams(h.createModelRouter, routerBody("support", "Support"), nil)
	requireStatus(t, ctx, fasthttp.StatusInternalServerError)
	change := requireCommitPointChange(t, ctx, "model_router.created", "name", "Support")
	saved, err := store.GetModelRouter(context.Background(), "support")
	if err != nil || saved.Routing == nil {
		t.Fatalf("stored router = %+v, %v", saved, err)
	}
	var after configstore.ModelRouter
	if err := json.Unmarshal(change.After, &after); err != nil {
		t.Fatalf("decode after: %v", err)
	}
	if !reflect.DeepEqual(after.Routing, saved.Routing) {
		t.Fatalf("after = %s, want the stored routing %+v", change.After, *saved.Routing)
	}
}

func TestCommitPoint_ModelRouterResetFallbackKeepsTargetsAndRouting(t *testing.T) {
	h, manager, _ := modelRouterHandler(t)
	modelRouterOK(t, h.createModelRouter, routerBody("support", "Support"), nil)
	support := modelRouterPath("support")
	modelRouterOK(t, h.setModelRouterTargets, `{"targets":[{"tier":"SIMPLE","provider":"openai","model":"gpt-4o-mini","weight":1}]}`, support)
	modelRouterOK(t, h.setModelRouterRouting, `{"enabled":true,"priority":5}`, support)
	manager.serveErr = errors.New("plugin is restarting")

	ctx := runWithParams(h.resetModelRouter, "", support)
	requireStatus(t, ctx, fasthttp.StatusInternalServerError)
	change := requireCommitPointChange(t, ctx, "model_router.reset", "", nil)
	if !strings.Contains(string(change.After), "gpt-4o-mini") || !strings.Contains(string(change.After), `"priority":5`) {
		t.Fatalf("after = %s, want the stored targets and routing kept", change.After)
	}
}

// routingRaceStore changes the router's routing right after the handler's first read of it.
type routingRaceStore struct {
	configstore.ConfigStore
	raced bool
}

func (s *routingRaceStore) GetModelRouter(ctx context.Context, id string) (*configstore.ModelRouter, error) {
	router, err := s.ConfigStore.GetModelRouter(ctx, id)
	if err != nil || s.raced {
		return router, err
	}
	s.raced = true
	routing := *router.Routing
	routing.Priority = 9
	return router, s.ConfigStore.SetModelRouterRouting(ctx, id, routing)
}

func TestCommitPoint_ModelRouterResetFallbackHasTheRoutingCommitted(t *testing.T) {
	h, manager, store := modelRouterHandler(t)
	modelRouterOK(t, h.createModelRouter, routerBody("support", "Support"), nil)
	support := modelRouterPath("support")
	modelRouterOK(t, h.setModelRouterRouting, `{"enabled":true,"priority":5}`, support)
	h.configStore = &routingRaceStore{ConfigStore: store}
	manager.serveErr = errors.New("plugin is restarting")

	ctx := runWithParams(h.resetModelRouter, "", support)
	requireStatus(t, ctx, fasthttp.StatusInternalServerError)
	change := requireCommitPointChange(t, ctx, "model_router.reset", "", nil)
	if !strings.Contains(string(change.After), `"priority":9`) {
		t.Fatalf("after = %s, want the routing stored when the reset committed", change.After)
	}
}

func TestCommitPoint_ModelRouterUpdateSuccessRecordsReadBack(t *testing.T) {
	h, _, _ := modelRouterHandler(t)
	modelRouterOK(t, h.createModelRouter, routerBody("support", "Support"), nil)
	ctx := runWithParams(h.updateModelRouter, `{"name":"Renamed"}`, modelRouterPath("support"))
	requireStatus(t, ctx, fasthttp.StatusOK)
	requireCommitPointChange(t, ctx, "model_router.updated", "name", "Renamed")
}

// failingReloadPluginsLoader answers every plugin reload with err.
type failingReloadPluginsLoader struct {
	noopPluginManager
	err error
}

// ReloadPlugin answers err.
func (l failingReloadPluginsLoader) ReloadPlugin(context.Context, string, ...livestore.RefreshOption) error {
	return l.err
}

// pluginNotLoaded is a plugin this node could not load; pluginNotInMemory one memory did not take.
var (
	pluginNotLoaded   = failingReloadPluginsLoader{err: &lib.NotAppliedError{Kind: livestore.KindPlugin, ID: "otel", Err: errors.New("plugin failed to load")}}
	pluginNotInMemory = failingReloadPluginsLoader{err: &lib.SavedNotAppliedError{Err: errors.New("config store unreachable")}}
)

// A plugin update is saved whatever its reload returns, so it is recorded either way, and a reload
// that fails answers the saved-but-not-applied 500.
func TestCommitPoint_PluginUpdateReloadFailure(t *testing.T) {
	for _, tc := range []struct {
		name    string
		manager PluginManager
	}{
		{"a plugin this node cannot load", pluginNotLoaded},
		{"a row memory did not take", pluginNotInMemory},
	} {
		t.Run(tc.name, func(t *testing.T) {
			SetLogger(&mockLogger{})
			store := setupPricingOverrideHandlerStore(t)
			if err := store.CreatePlugin(context.Background(), &configstoreTables.TablePlugin{Name: "otel", Enabled: true, Config: map[string]any{}}); err != nil {
				t.Fatalf("seed plugin: %v", err)
			}
			h := &PluginsHandler{manager: tc.manager, configStore: store}
			ctx := newTestRequestCtx(`{"enabled":true,"config":{}}`)
			ctx.Request.Header.SetMethod("PUT")
			ctx.SetUserValue("name", "otel")
			h.updatePlugin(ctx)

			requireSavedNotLoaded(t, ctx, "Plugin updated")
			requireRecordedOrNone(t, liveAuditChanges(ctx), true, "plugin.updated")
		})
	}
}

// marshallerOnLoadPluginsLoader can redact a plugin's config only after loading it.
type marshallerOnLoadPluginsLoader struct {
	noopPluginManager
	loaded bool
}

func (l *marshallerOnLoadPluginsLoader) ReloadPlugin(context.Context, string, ...livestore.RefreshOption) error {
	l.loaded = true
	return nil
}

func (l *marshallerOnLoadPluginsLoader) ExpandPluginConfigForAPI(string, map[string]any) (map[string]any, error) {
	if !l.loaded {
		return nil, nil
	}
	return map[string]any{"token": "redacted"}, nil
}

func TestCommitPoint_PluginEnableRecordsConfigRedactedByTheLoadedPlugin(t *testing.T) {
	SetLogger(&mockLogger{})
	const secret = "plugin-secret-commit-point"
	store := setupPricingOverrideHandlerStore(t)
	if err := store.CreatePlugin(context.Background(), &configstoreTables.TablePlugin{Name: "otel", Config: map[string]any{"token": secret}}); err != nil {
		t.Fatalf("seed plugin: %v", err)
	}
	h := &PluginsHandler{manager: &marshallerOnLoadPluginsLoader{}, configStore: store}
	ctx := newTestRequestCtx(`{"enabled":true,"config":{"token":"` + secret + `"}}`)
	ctx.Request.Header.SetMethod("PUT")
	ctx.SetUserValue("name", "otel")
	h.updatePlugin(ctx)

	requireStatus(t, ctx, fasthttp.StatusOK)
	change := requireCommitPointChange(t, ctx, "plugin.updated", "enabled", true)
	requireNoSecret(t, change, secret)
	if !strings.Contains(string(change.After), `"token":"redacted"`) {
		t.Fatalf("after = %s, want the redacted config", change.After)
	}
}

// skillReadBackFailStore commits skill writes and fails every read-back after the write, or only
// the first one when failOnce is set.
type skillReadBackFailStore struct {
	configstore.ConfigStore
	skill    *configstoreTables.TableSkill
	getCalls int
	failRead bool
	failOnce bool
}

func (s *skillReadBackFailStore) GetSkillLean(context.Context, string) (*configstoreTables.TableSkill, error) {
	copied := *s.skill
	return &copied, nil
}

func (s *skillReadBackFailStore) GetSkill(context.Context, string) (*configstoreTables.TableSkill, error) {
	s.getCalls++
	if (s.failRead && s.getCalls > 1) || (s.failOnce && s.getCalls == 2) {
		return nil, errCommitPointInjected
	}
	copied := *s.skill
	return &copied, nil
}

func (s *skillReadBackFailStore) ShiftSkillVersion(_ context.Context, _ string, version string, _ objectstore.ObjectStore) error {
	s.getCalls++ // the shift has no pre-read GetSkill, so the next GetSkill is the read-back
	return nil
}

func (s *skillReadBackFailStore) UpdateSkill(_ context.Context, skill *configstoreTables.TableSkill, _ string, _ bool, _ objectstore.ObjectStore) error {
	s.skill.Description = skill.Description
	return nil
}

func TestCommitPoint_SkillWritesRecordedWhenReadBackFails(t *testing.T) {
	SetLogger(&mockLogger{})
	newStore := func(failRead bool) *skillReadBackFailStore {
		return &skillReadBackFailStore{skill: &configstoreTables.TableSkill{ID: "sk-1", Name: "audit-skill", Description: "old", LatestVersion: "1.0.0"}, failRead: failRead}
	}
	params := map[string]string{"id": "sk-1"}
	updateBody := `{"description":"new","skill_md_body":"# body","version":"1.0.1"}`

	t.Run("version shift", func(t *testing.T) {
		h := &SkillsHandler{store: newStore(true)}
		ctx := runWithParams(h.shiftVersion, `{"version":"1.0.1"}`, params)
		requireStatus(t, ctx, fasthttp.StatusInternalServerError)
		change := requireCommitPointChange(t, ctx, "skill.version_shifted", "latest_version", "1.0.1")
		var after map[string]any
		if err := json.Unmarshal(change.After, &after); err != nil {
			t.Fatalf("decode after: %v", err)
		}
		if len(after) != 3 || after["id"] != "sk-1" || after["name"] != "audit-skill" {
			t.Fatalf("after = %s, want only id, name and latest_version", change.After)
		}
		var prev map[string]any
		if err := json.Unmarshal(change.Before, &prev); err != nil {
			t.Fatalf("decode before: %v", err)
		}
		if len(prev) != 3 || prev["latest_version"] != "1.0.0" {
			t.Fatalf("before = %s, want the same three fields as after", change.Before)
		}
	})
	t.Run("version shift success records the read-back", func(t *testing.T) {
		h := &SkillsHandler{store: newStore(false)}
		ctx := runWithParams(h.shiftVersion, `{"version":"1.0.1"}`, params)
		requireStatus(t, ctx, fasthttp.StatusOK)
		change := requireCommitPointChange(t, ctx, "skill.version_shifted", "description", "old")
		if !strings.Contains(string(change.Before), `"description":"old"`) {
			t.Fatalf("before = %s, want the full snapshot", change.Before)
		}
	})
	t.Run("update", func(t *testing.T) {
		h := &SkillsHandler{store: newStore(true)}
		ctx := runWithParams(h.updateSkill, updateBody, params)
		requireStatus(t, ctx, fasthttp.StatusInternalServerError)
		requireCommitPointChange(t, ctx, "skill.updated", "description", "new")
	})
	t.Run("update success records the read-back", func(t *testing.T) {
		h := &SkillsHandler{store: newStore(false)}
		ctx := runWithParams(h.updateSkill, updateBody, params)
		requireStatus(t, ctx, fasthttp.StatusOK)
		requireCommitPointChange(t, ctx, "skill.updated", "description", "new")
	})
}

// virtualMCPKeysFailStore commits the virtual MCP update and fails the key assignment read.
type virtualMCPKeysFailStore struct {
	configstore.ConfigStore
}

func (virtualMCPKeysFailStore) GetVirtualMCPByID(context.Context, uint) (*configstoreTables.TableVirtualMCP, error) {
	return &configstoreTables.TableVirtualMCP{ID: 7, Name: "old-name", Enabled: true}, nil
}

func (virtualMCPKeysFailStore) UpdateVirtualMCP(context.Context, *configstoreTables.TableVirtualMCP) error {
	return nil
}

func (virtualMCPKeysFailStore) GetVirtualKeyIDsForVirtualMCP(context.Context, uint) ([]string, error) {
	return nil, errCommitPointInjected
}

func TestCommitPoint_VirtualMCPUpdateRecordedWhenKeyReadFails(t *testing.T) {
	SetLogger(&mockLogger{})
	h := &VirtualMCPHandler{store: &lib.Config{ConfigStore: virtualMCPKeysFailStore{}}, logger: &mockLogger{}, governanceManager: pricingOverrideTestGovernanceManager{}}
	ctx := runWithParams(h.updateVirtualMCP, `{"name":"new-name"}`, map[string]string{"id": "7"})
	requireStatus(t, ctx, fasthttp.StatusInternalServerError)
	requireCommitPointChange(t, ctx, "virtual_mcp.updated", "name", "new-name")
}

// pluginCreateFailStore fails the read-back after a plugin write commits: every read-back with
// failReadBack, only the first with failReadBackOnce.
type pluginCreateFailStore struct {
	configstore.ConfigStore
	failReadBack     bool
	failReadBackOnce bool
	getCalls         int
}

func (s *pluginCreateFailStore) GetPlugin(ctx context.Context, name string) (*configstoreTables.TablePlugin, error) {
	s.getCalls++
	if (s.failReadBack && s.getCalls > 1) || (s.failReadBackOnce && s.getCalls == 2) {
		return nil, errCommitPointInjected
	}
	return s.ConfigStore.GetPlugin(ctx, name)
}

func TestCommitPoint_PluginCreate(t *testing.T) {
	path := "/opt/bifrost/plugins/trusted.so"
	for _, tc := range []struct {
		name         string
		loader       PluginManager
		enabled      bool
		failReadBack bool
		notLoaded    bool
	}{
		{"a plugin this node cannot load", pluginNotLoaded, true, false, true},
		{"a row memory did not take", pluginNotInMemory, true, false, true},
		{"read-back fails", noopPluginManager{}, false, true, false},
		{"success", noopPluginManager{}, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			SetLogger(&mockLogger{})
			store := &pluginCreateFailStore{ConfigStore: setupPricingOverrideHandlerStore(t), failReadBack: tc.failReadBack}
			h := &PluginsHandler{manager: tc.loader, configStore: store}
			body, err := json.Marshal(map[string]any{"name": "audit-plugin", "enabled": tc.enabled, "path": path})
			if err != nil {
				t.Fatalf("marshal body: %v", err)
			}
			ctx := newTestRequestCtx(string(body))
			ctx.Request.Header.SetMethod("POST")
			h.createPlugin(ctx)

			if tc.notLoaded {
				requireSavedNotLoaded(t, ctx, "Plugin created")
			}
			requireRecordedOrNone(t, liveAuditChanges(ctx), true, "plugin.created")
		})
	}
}

// TestCommitPoint_ReadBacksRetryAReadThatFailsOnce checks that a write whose read-back of the row it
// committed fails once reads it again and answers as when the first read succeeds: a skill update or
// version shift, and a plugin create or update.
func TestCommitPoint_ReadBacksRetryAReadThatFailsOnce(t *testing.T) {
	SetLogger(&mockLogger{})
	params := map[string]string{"id": "sk-1"}
	skillStore := func() *skillReadBackFailStore {
		return &skillReadBackFailStore{skill: &configstoreTables.TableSkill{ID: "sk-1", Name: "audit-skill", Description: "old", LatestVersion: "1.0.0"}, failOnce: true}
	}
	pluginBody := func(t *testing.T, body map[string]any) string {
		encoded, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		return string(encoded)
	}
	for _, tc := range []struct {
		name       string
		run        func(t *testing.T) *fasthttp.RequestCtx
		wantStatus int
	}{
		{"skill update", func(t *testing.T) *fasthttp.RequestCtx {
			h := &SkillsHandler{store: skillStore()}
			return runWithParams(h.updateSkill, `{"description":"new","skill_md_body":"# body","version":"1.0.1"}`, params)
		}, fasthttp.StatusOK},
		{"skill version shift", func(t *testing.T) *fasthttp.RequestCtx {
			h := &SkillsHandler{store: skillStore()}
			return runWithParams(h.shiftVersion, `{"version":"1.0.1"}`, params)
		}, fasthttp.StatusOK},
		{"plugin create", func(t *testing.T) *fasthttp.RequestCtx {
			store := &pluginCreateFailStore{ConfigStore: setupPricingOverrideHandlerStore(t), failReadBackOnce: true}
			h := &PluginsHandler{manager: noopPluginManager{}, configStore: store}
			ctx := newTestRequestCtx(pluginBody(t, map[string]any{"name": "audit-plugin", "enabled": false, "path": "/opt/bifrost/plugins/trusted.so"}))
			ctx.Request.Header.SetMethod("POST")
			h.createPlugin(ctx)
			return ctx
		}, fasthttp.StatusCreated},
		{"plugin update", func(t *testing.T) *fasthttp.RequestCtx {
			base := setupPricingOverrideHandlerStore(t)
			if err := base.CreatePlugin(context.Background(), &configstoreTables.TablePlugin{Name: "otel", Enabled: true, Config: map[string]any{}}); err != nil {
				t.Fatalf("seed plugin: %v", err)
			}
			h := &PluginsHandler{manager: noopPluginManager{}, configStore: &pluginCreateFailStore{ConfigStore: base, failReadBackOnce: true}}
			ctx := newTestRequestCtx(`{"enabled":false,"config":{}}`)
			ctx.Request.Header.SetMethod("PUT")
			ctx.SetUserValue("name", "otel")
			h.updatePlugin(ctx)
			return ctx
		}, fasthttp.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requireStatus(t, tc.run(t), tc.wantStatus)
		})
	}
}

// governanceReadBackFailingStore fails, with errCommitPointInjected, every read of a virtual key,
// team, customer or model config made once it is armed; with failOnce it disarms after the first.
type governanceReadBackFailingStore struct {
	configstore.ConfigStore
	armed    atomic.Bool
	failOnce bool
	// firstArmedRead, when set, runs once, on the first read made after the store is armed, so a
	// test sees what the handler had done before its read-back started.
	firstArmedRead     func()
	firstArmedReadOnce sync.Once
}

// readErr is the error an armed read returns, nil while the store is not armed.
func (s *governanceReadBackFailingStore) readErr() error {
	if !s.armed.Load() {
		return nil
	}
	if s.firstArmedRead != nil {
		s.firstArmedReadOnce.Do(s.firstArmedRead)
	}
	if s.failOnce {
		s.armed.Store(false)
	}
	return errCommitPointInjected
}

// GetVirtualKey fails while armed.
func (s *governanceReadBackFailingStore) GetVirtualKey(ctx context.Context, id string) (*configstoreTables.TableVirtualKey, error) {
	if err := s.readErr(); err != nil {
		return nil, err
	}
	return s.ConfigStore.GetVirtualKey(ctx, id)
}

// GetEntity fails while armed.
func (s *governanceReadBackFailingStore) GetEntity(ctx context.Context, entityType, id string, tx ...*gorm.DB) (*configstoreTables.TableEntity, error) {
	if err := s.readErr(); err != nil {
		return nil, err
	}
	return s.ConfigStore.GetEntity(ctx, entityType, id, tx...)
}

// GetModelConfigByID fails while armed.
func (s *governanceReadBackFailingStore) GetModelConfigByID(ctx context.Context, id string) (*configstoreTables.TableModelConfig, error) {
	if err := s.readErr(); err != nil {
		return nil, err
	}
	return s.ConfigStore.GetModelConfigByID(ctx, id)
}

// readBackArmingManager reloads cleanly and arms the store, so only the reads after the reload fail.
// It counts its in-memory usage resets in resets when that is set.
type readBackArmingManager struct {
	*commitPointTestManager
	store     *governanceReadBackFailingStore
	resets    *atomic.Int32
	adoptions *atomic.Int32
}

// ResetBudgetUsageInMemory counts the reset, then resets as the embedded manager does.
func (m readBackArmingManager) ResetBudgetUsageInMemory(ctx context.Context, owner BudgetUsageResetOwner, budgetIDs []string) error {
	if m.resets != nil {
		m.resets.Add(1)
	}
	return m.commitPointTestManager.ResetBudgetUsageInMemory(ctx, owner, budgetIDs)
}

// AdoptCalendarAlignmentInMemory counts the adoption, then adopts as the embedded manager does.
func (m readBackArmingManager) AdoptCalendarAlignmentInMemory(ctx context.Context, owner BudgetUsageResetOwner, budgetIDs []string, rateLimitIDs []string) error {
	if m.adoptions != nil {
		m.adoptions.Add(1)
	}
	return m.commitPointTestManager.AdoptCalendarAlignmentInMemory(ctx, owner, budgetIDs, rateLimitIDs)
}

// ReloadVirtualKey arms the store.
func (m readBackArmingManager) ReloadVirtualKey(context.Context, string, ...livestore.RefreshOption) error {
	m.store.armed.Store(true)
	return nil
}

// ReloadEntity arms the store.
func (m readBackArmingManager) ReloadEntity(context.Context, string, string, ...livestore.RefreshOption) error {
	m.store.armed.Store(true)
	return nil
}

// ReloadModelConfig arms the store.
func (m readBackArmingManager) ReloadModelConfig(context.Context, string, ...livestore.RefreshOption) error {
	m.store.armed.Store(true)
	return nil
}

// TestGovernanceWritesAnswerAFailedReadBackAsSavedNotApplied checks the governance writes that
// answer with the row they read back after the reload: a read that fails once is retried and the
// write answers 200, and a read that keeps failing answers the saved-but-not-loaded 500, never the
// row as written. Either way the write's change is recorded.
func TestGovernanceWritesAnswerAFailedReadBackAsSavedNotApplied(t *testing.T) {
	SetLogger(&mockLogger{})
	request := func(body string, params map[string]string, route func(h *GovernanceHandler) fasthttp.RequestHandler) func(h *GovernanceHandler) *fasthttp.RequestCtx {
		return func(h *GovernanceHandler) *fasthttp.RequestCtx {
			ctx := newTestRequestCtx(body)
			for k, v := range params {
				ctx.SetUserValue(k, v)
			}
			route(h)(ctx)
			return ctx
		}
	}
	for _, tc := range []struct {
		name  string
		seed  func(t *testing.T, store configstore.ConfigStore)
		run   func(h *GovernanceHandler) *fasthttp.RequestCtx
		saved string
		event string
		ok    int // the status of a success, 200 when zero
	}{
		{"virtual key create", nil, request(`{"name":"read-back-vk","owner":{"type":"customer","id":"cust-audit"}}`, nil, func(h *GovernanceHandler) fasthttp.RequestHandler { return h.createVirtualKey }), "Virtual key created", "virtual_key.created", 0},
		{"team create", nil, request(`{"name":"read-back-team"}`, map[string]string{"entity_type": "team"}, func(h *GovernanceHandler) fasthttp.RequestHandler { return h.createEntity }), "Team created", "team.created", fasthttp.StatusCreated},
		{"team update", func(t *testing.T, store configstore.ConfigStore) {
			require.NoError(t, store.CreateEntity(context.Background(), &configstoreTables.TableEntity{EntityType: configstoreTables.EntityTypeTeam, ID: "team-1", Name: "before"}))
		}, request(`{"name":"after"}`, map[string]string{"entity_type": "team", "entity_id": "team-1"}, func(h *GovernanceHandler) fasthttp.RequestHandler { return h.updateEntity }), "Team updated", "team.updated", 0},
		{"customer create", nil, request(`{"name":"read-back-customer"}`, map[string]string{"entity_type": "customer"}, func(h *GovernanceHandler) fasthttp.RequestHandler { return h.createEntity }), "Customer created", "customer.created", fasthttp.StatusCreated},
		{"customer update", nil, request(`{"name":"Renamed Customer"}`, map[string]string{"entity_type": "customer", "entity_id": "cust-audit"}, func(h *GovernanceHandler) fasthttp.RequestHandler { return h.updateEntity }), "Customer updated", "customer.updated", 0},
		{"model config create", nil, request(`{"model_name":"gpt-4.1"}`, nil, func(h *GovernanceHandler) fasthttp.RequestHandler { return h.createModelConfig }), "Model config created", "model_config.created", 0},
		{"model config update", func(t *testing.T, store configstore.ConfigStore) {
			require.NoError(t, store.CreateModelConfig(context.Background(), &configstoreTables.TableModelConfig{ID: "mc-1", ModelName: "gpt-4o", Scope: configstoreTables.ModelConfigScopeGlobal}))
		}, request(`{"model_name":"gpt-4.1"}`, map[string]string{"mc_id": "mc-1"}, func(h *GovernanceHandler) fasthttp.RequestHandler { return h.updateModelConfig }), "Model config updated", "model_config.updated", 0},
		{"provider governance update", func(t *testing.T, store configstore.ConfigStore) {
			require.NoError(t, store.AddProvider(context.Background(), schemas.OpenAI, configstore.ProviderConfig{}))
		}, request(`{"budgets":[{"max_limit":10,"reset_duration":"1d"}]}`, map[string]string{"provider_name": "openai"}, func(h *GovernanceHandler) fasthttp.RequestHandler { return h.updateProviderGovernance }), "Provider governance updated", "provider_governance.updated", 0},
	} {
		for _, failOnce := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s fails once=%v", tc.name, failOnce), func(t *testing.T) {
				t.Parallel()
				store := setupPricingOverrideHandlerStore(t)
				require.NoError(t, store.CreateEntity(context.Background(), &configstoreTables.TableEntity{EntityType: configstoreTables.EntityTypeCustomer, ID: "cust-audit", Name: "Audit Customer"}))
				if tc.seed != nil {
					tc.seed(t, store)
				}
				failing := &governanceReadBackFailingStore{ConfigStore: store, failOnce: failOnce}
				h := &GovernanceHandler{configStore: failing, manager: readBackArmingManager{commitPointTestManager: &commitPointTestManager{}, store: failing}}
				ctx := tc.run(h)
				if failOnce {
					requireStatus(t, ctx, cmp.Or(tc.ok, fasthttp.StatusOK))
				} else {
					requireSavedNotLoaded(t, ctx, tc.saved)
				}
				if changes := liveAuditChanges(ctx); len(changes) != 1 || changes[0].EventName != tc.event {
					t.Fatalf("want one %s change, got %+v", tc.event, changes)
				}
			})
		}
	}
}

// TestGovernanceUpdatesResetUsageAndAdoptTheCalendarBeforeTheirReadBack checks that an update asking
// for a usage reset and switching calendar alignment on clears the usage and adopts its windows in
// memory even when the row it reads back for its answer cannot be read: both are part of memory
// following the write, and the read-back only builds the answer. A model config update adopts inside
// its reload, so its handler adopts nothing.
func TestGovernanceUpdatesResetUsageAndAdoptTheCalendarBeforeTheirReadBack(t *testing.T) {
	SetLogger(&mockLogger{})
	for _, tc := range []struct {
		name      string
		seed      func(t *testing.T, store configstore.ConfigStore)
		params    map[string]string
		route     func(h *GovernanceHandler) fasthttp.RequestHandler
		saved     string
		adoptions int32
	}{
		{"team update", func(t *testing.T, store configstore.ConfigStore) {
			require.NoError(t, store.CreateEntity(context.Background(), &configstoreTables.TableEntity{EntityType: configstoreTables.EntityTypeTeam, ID: "team-1", Name: "Team"}))
		}, map[string]string{"entity_type": "team", "entity_id": "team-1"}, func(h *GovernanceHandler) fasthttp.RequestHandler { return h.updateEntity }, "Team updated", 0},
		{"customer update", func(t *testing.T, store configstore.ConfigStore) {
			require.NoError(t, store.CreateEntity(context.Background(), &configstoreTables.TableEntity{EntityType: configstoreTables.EntityTypeCustomer, ID: "cust-1", Name: "Customer"}))
		}, map[string]string{"entity_type": "customer", "entity_id": "cust-1"}, func(h *GovernanceHandler) fasthttp.RequestHandler { return h.updateEntity }, "Customer updated", 0},
		{"model config update", func(t *testing.T, store configstore.ConfigStore) {
			require.NoError(t, store.CreateModelConfig(context.Background(), &configstoreTables.TableModelConfig{ID: "mc-1", ModelName: "gpt-4o", Scope: configstoreTables.ModelConfigScopeGlobal}))
		}, map[string]string{"mc_id": "mc-1"}, func(h *GovernanceHandler) fasthttp.RequestHandler { return h.updateModelConfig }, "Model config updated", 0},
		{"provider governance update", func(t *testing.T, store configstore.ConfigStore) {
			require.NoError(t, store.AddProvider(context.Background(), schemas.OpenAI, configstore.ProviderConfig{}))
		}, map[string]string{"provider_name": "openai"}, func(h *GovernanceHandler) fasthttp.RequestHandler { return h.updateProviderGovernance }, "Provider governance updated", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store := setupPricingOverrideHandlerStore(t)
			tc.seed(t, store)
			send := func(h *GovernanceHandler, body string) *fasthttp.RequestCtx {
				ctx := newTestRequestCtx(body)
				for k, v := range tc.params {
					ctx.SetUserValue(k, v)
				}
				tc.route(h)(ctx)
				return ctx
			}
			seeded := send(&GovernanceHandler{configStore: store, manager: &commitPointTestManager{}}, `{"budgets":[{"max_limit":10,"reset_duration":"1d"}]}`)
			requireStatus(t, seeded, fasthttp.StatusOK)

			failing := &governanceReadBackFailingStore{ConfigStore: store}
			var resets, adoptions atomic.Int32
			// The counts when the read-back makes its first read, so a handler that reads first and
			// runs the follow-ups only once that read has failed does not pass.
			resetsAtRead, adoptionsAtRead := int32(-1), int32(-1)
			failing.firstArmedRead = func() { resetsAtRead, adoptionsAtRead = resets.Load(), adoptions.Load() }
			h := &GovernanceHandler{configStore: failing, manager: readBackArmingManager{commitPointTestManager: &commitPointTestManager{}, store: failing, resets: &resets, adoptions: &adoptions}}
			ctx := send(h, `{"budgets":[{"max_limit":20,"reset_duration":"1d"}],"reset_budget_usage":true,"calendar_aligned":true}`)
			requireSavedNotLoaded(t, ctx, tc.saved)
			if resetsAtRead != 1 || adoptionsAtRead != tc.adoptions {
				t.Fatalf("when the read-back started: usage resets = %d, calendar adoptions = %d; want 1 and %d (-1: no read-back)", resetsAtRead, adoptionsAtRead, tc.adoptions)
			}
			if got := resets.Load(); got != 1 {
				t.Fatalf("in-memory usage resets = %d, want 1 before the failed read-back", got)
			}
			if got := adoptions.Load(); got != tc.adoptions {
				t.Fatalf("in-memory calendar adoptions = %d, want %d before the failed read-back", got, tc.adoptions)
			}
		})
	}
}

// droppingReloadWebhookManager reports a clean reload but leaves the endpoint out of memory.
type droppingReloadWebhookManager struct{ configWebhookManager }

func (m droppingReloadWebhookManager) ReloadWebhookEndpoint(ctx context.Context, id string, opts ...livestore.RefreshOption) error {
	return m.RemoveWebhookEndpoint(ctx, id)
}

func TestCommitPoint_WebhookUpdate(t *testing.T) {
	handler, config := newWebhookTestHandler(t)
	id, _ := createTestWebhookEndpoint(t, handler, "audit-hook")
	body := func(name string) string {
		return `{"name":"` + name + `","url":"https://93.184.216.34/hook","events":["async_job.completed"]}`
	}

	okCtx := newWebhookRequestCtx(body("audit-hook-renamed"), map[string]string{"id": id})
	handler.updateWebhookEndpoint(okCtx)
	requireStatus(t, okCtx, fasthttp.StatusOK)
	requireCommitPointChange(t, okCtx, "webhook.updated", "name", "audit-hook-renamed")

	dropping, err := NewWebhookHandler(droppingReloadWebhookManager{configWebhookManager{config}}, config, nil)
	if err != nil {
		t.Fatal(err)
	}
	missingCtx := newWebhookRequestCtx(body("audit-hook-missing"), map[string]string{"id": id})
	dropping.updateWebhookEndpoint(missingCtx)
	requireSavedNotLoaded(t, missingCtx, "Webhook endpoint updated")
	requireCommitPointChange(t, missingCtx, "webhook.updated", "name", "audit-hook-missing")
}

// flushFailingStore saves auth config but fails to flush sessions after it.
type flushFailingStore struct {
	configstore.ConfigStore
}

func (flushFailingStore) FlushSessions(context.Context) error {
	return errCommitPointInjected
}

// restartNoticeFailingStore saves settings but fails to save the notice that a restart is needed.
type restartNoticeFailingStore struct {
	configstore.ConfigStore
}

// SetRestartRequiredConfig fails with the injected error.
func (restartNoticeFailingStore) SetRestartRequiredConfig(context.Context, *configstoreTables.RestartRequiredConfig) error {
	return errCommitPointInjected
}

// TestASettingsSaveReportsARestartNoticeItCouldNotSave checks a settings write that needs a restart
// answers a 500 telling the caller to restart when the notice could not be saved, with the settings
// saved and recorded, whether or not the reload after it worked, and with the saved-not-applied code
// exactly when it did not.
func TestASettingsSaveReportsARestartNoticeItCouldNotSave(t *testing.T) {
	for _, tc := range []struct {
		name, body, event string
		save              func(h *ConfigHandler) func(*fasthttp.RequestCtx)
	}{
		{"client settings", `{"client_config":{"log_retention_days":7,"max_request_body_size_mb":77}}`, "config.updated", func(h *ConfigHandler) func(*fasthttp.RequestCtx) { return h.updateConfig }},
		{"proxy settings", `{"enabled":false}`, "proxy_config.updated", func(h *ConfigHandler) func(*fasthttp.RequestCtx) { return h.updateProxyConfig }},
	} {
		for _, reloadFails := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, reload fails %v", tc.name, reloadFails), func(t *testing.T) {
				SetLogger(&mockLogger{})
				store := newRealOAuth2Store(t)
				cfg := newTestOAuth2Config(t, store, configstoreTables.MCPServerAuthModeHeaders, false)
				cfg.ConfigStore = restartNoticeFailingStore{store}
				h := &ConfigHandler{store: cfg, manager: stubConfigManager{config: cfg}}
				if reloadFails {
					h.manager = failingSettingsReloadManager{}
				}

				ctx := putConfigCtx(tc.body)
				tc.save(h)(ctx)

				requireStatus(t, ctx, fasthttp.StatusInternalServerError)
				require.Contains(t, string(ctx.Response.Body()), "Restart Bifrost")
				if reloadFails {
					require.Contains(t, string(ctx.Response.Body()), SavedNotAppliedCode, "the answer still says memory did not follow")
				} else {
					require.NotContains(t, string(ctx.Response.Body()), SavedNotAppliedCode)
				}
				changeNamed(t, ctx, tc.event)
			})
		}
	}
}

// authWriteFailingStore fails every auth config write; the rest goes to the real store.
type authWriteFailingStore struct {
	configstore.ConfigStore
}

// UpdateAuthConfig fails with the injected error.
func (authWriteFailingStore) UpdateAuthConfig(context.Context, *configstore.AuthConfig) error {
	return errCommitPointInjected
}

// changeNamed returns the one live change named eventName.
func changeNamed(t *testing.T, ctx *fasthttp.RequestCtx, eventName string) configstore.AuditChange {
	t.Helper()
	var found []configstore.AuditChange
	for _, c := range liveAuditChanges(ctx) {
		if c.EventName == eventName {
			found = append(found, c)
		}
	}
	if len(found) != 1 {
		t.Fatalf("want one %s change, got %+v", eventName, liveAuditChanges(ctx))
	}
	return found[0]
}

func seedStoredAdmin(t *testing.T, store configstore.ConfigStore, password string) string {
	t.Helper()
	hash, err := encrypt.Hash(password)
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	if err := store.UpdateAuthConfig(context.Background(), &configstore.AuthConfig{AdminUserName: schemas.NewSecretVar("admin"), AdminPassword: schemas.NewSecretVar(hash), IsEnabled: false}); err != nil {
		t.Fatalf("seed auth config: %v", err)
	}
	return hash
}

// TestAuthChangeClosesEveryDashboardSocket checks a save that changes the dashboard credentials
// closes every open dashboard socket along with the session flush, and that a save which leaves
// them alone closes none.
func TestAuthChangeClosesEveryDashboardSocket(t *testing.T) {
	SetLogger(&mockLogger{})
	store := newRealOAuth2Store(t)
	seedStoredAdmin(t, store, "Current-Pass-1234!")
	cfg := newTestOAuth2Config(t, store, configstoreTables.MCPServerAuthModeHeaders, false)
	sockets := &recordingDashboardSockets{}
	h := &ConfigHandler{store: cfg, manager: authConfigTestManager{store: store}}
	h.SetDashboardSockets(sockets)

	unchanged := putConfigCtx(`{"client_config":{"log_retention_days":7}}`)
	h.updateConfig(unchanged)
	requireStatus(t, unchanged, fasthttp.StatusOK)
	require.Zero(t, sockets.closedAll, "a save that leaves the credentials alone keeps sockets open")

	changed := putConfigCtx(`{"client_config":{"log_retention_days":7},"auth_config":{"is_enabled":true,"admin_username":"admin","admin_password":"Replacement-Pass-5678!"}}`)
	h.updateConfig(changed)
	requireStatus(t, changed, fasthttp.StatusOK)
	require.Equal(t, 1, sockets.closedAll, "a credential change closes every dashboard socket")
	require.Empty(t, sockets.closedSessions)
}

func TestCommitPoint_AuthConfigRecordedWhenSessionFlushFails(t *testing.T) {
	SetLogger(&mockLogger{})
	const newPass = "Replacement-Pass-5678!"
	store := newRealOAuth2Store(t)
	storedHash := seedStoredAdmin(t, store, "Current-Pass-1234!")
	cfg := newTestOAuth2Config(t, flushFailingStore{store}, configstoreTables.MCPServerAuthModeHeaders, false)
	h := &ConfigHandler{store: cfg, manager: authConfigTestManager{store: store}}

	ctx := putConfigCtx(`{"client_config":{"log_retention_days":7},"auth_config":{"is_enabled":true,"admin_username":"admin","admin_password":"` + newPass + `"}}`)
	h.updateConfig(ctx)

	requireStatus(t, ctx, fasthttp.StatusInternalServerError)
	stored, err := store.GetAuthConfig(context.Background())
	if err != nil || stored == nil || !stored.IsEnabled {
		t.Fatalf("auth config should be saved before the flush fails: %+v %v", stored, err)
	}
	change := changeNamed(t, ctx, "auth_config.updated")
	if string(change.Before) != `{"is_enabled":false}` || string(change.After) != `{"admin_password_changed":true,"is_enabled":true}` {
		t.Fatalf("before=%s after=%s", change.Before, change.After)
	}
	for _, secret := range []string{newPass, storedHash, stored.AdminPassword.GetValue(), `"admin"`} {
		if strings.Contains(string(change.Before)+string(change.After), secret) {
			t.Fatalf("snapshot carries a credential %q", secret)
		}
	}
}

func TestCommitPoint_FrameworkConfigRecordedWhenAuthWriteFails(t *testing.T) {
	SetLogger(&mockLogger{})
	store := newRealOAuth2Store(t)
	seedStoredAdmin(t, store, "Current-Pass-1234!")
	cfg := newTestOAuth2Config(t, store, configstoreTables.MCPServerAuthModeHeaders, false)
	cfg.ConfigStore = authWriteFailingStore{store}
	h := &ConfigHandler{store: cfg, manager: stubConfigManager{}}

	ctx := putConfigCtx(`{"client_config":{"log_retention_days":7},"framework_config":{"pricing_sync_interval":7200},"auth_config":{"is_enabled":true,"admin_username":"admin","admin_password":"Replacement-Pass-5678!"}}`)
	h.updateConfig(ctx)

	requireStatus(t, ctx, fasthttp.StatusInternalServerError)
	change := changeNamed(t, ctx, "framework_config.updated")
	var after map[string]any
	if err := json.Unmarshal(change.After, &after); err != nil {
		t.Fatalf("decode after: %v", err)
	}
	if after["pricing_sync_interval"] != float64(7200) {
		t.Fatalf("after = %s, want the saved interval", change.After)
	}
	for _, c := range liveAuditChanges(ctx) {
		if c.EventName == "auth_config.updated" {
			t.Fatalf("a failed auth write must not be recorded: %+v", c)
		}
	}
}

// TestAuditFrameworkConfigUnparseableURLRedacted pins that a stored URL whose credentials the
// redactor cannot locate (one url.Parse rejects, or an opaque one it accepts) never reaches the
// framework_config.updated snapshots verbatim, even on a save that changes only an interval.
func TestAuditFrameworkConfigUnparseableURLRedacted(t *testing.T) {
	for name, stored := range map[string]string{
		"unparseable": "https://operator:p%zzsecret@catalog.example/pricing.json",
		"opaque":      "https:operator:secret@catalog.example/pricing.json",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := url.Parse(stored); (err != nil) != (name == "unparseable") {
				t.Fatalf("fixture %q: url.Parse error = %v", stored, err)
			}
			SetLogger(&mockLogger{})
			store := newRealOAuth2Store(t)
			seedStoredAdmin(t, store, "Current-Pass-1234!")
			pricingURL, interval := stored, int64(3600)
			if err := store.UpdateFrameworkConfig(context.Background(), &configstoreTables.TableFrameworkConfig{PricingURL: &pricingURL, PricingSyncInterval: &interval}); err != nil {
				t.Fatalf("seed framework config: %v", err)
			}
			cfg := newTestOAuth2Config(t, store, configstoreTables.MCPServerAuthModeHeaders, false)
			h := &ConfigHandler{store: cfg, manager: authConfigTestManager{store: store}}

			ctx := putConfigCtx(`{"client_config":{"log_retention_days":7},"framework_config":{"pricing_sync_interval":7200}}`)
			h.updateConfig(ctx)

			requireStatus(t, ctx, fasthttp.StatusOK)
			change := changeNamed(t, ctx, "framework_config.updated")
			for _, snap := range []json.RawMessage{change.Before, change.After} {
				if strings.Contains(string(snap), "secret") || strings.Contains(string(snap), "operator") {
					t.Fatalf("snapshot carries the stored URL's credentials: before=%s after=%s", change.Before, change.After)
				}
			}
			var after map[string]any
			if err := json.Unmarshal(change.After, &after); err != nil {
				t.Fatalf("decode after: %v", err)
			}
			if after["pricing_sync_interval"] != float64(7200) || after["pricing_url"] == nil {
				t.Fatalf("after = %s, want the saved interval and a placeholder pricing_url", change.After)
			}
		})
	}
}

// TestRecordAuthConfigChangeComparesReferences pins that swapping the admin username to another
// reference records a change even when both resolve to the same value, as the handler saves it.
func TestRecordAuthConfigChangeComparesReferences(t *testing.T) {
	t.Setenv("BF_AUDIT_ADMIN_A", "admin")
	t.Setenv("BF_AUDIT_ADMIN_B", "admin")
	pass := schemas.NewSecretVar("Current-Pass-1234!")
	before := &configstore.AuthConfig{IsEnabled: true, AdminUserName: schemas.NewSecretVar("env.BF_AUDIT_ADMIN_A"), AdminPassword: pass}

	ctx := newTestRequestCtx("")
	recordAuthConfigChange(ctx, before, &configstore.AuthConfig{IsEnabled: true, AdminUserName: schemas.NewSecretVar("env.BF_AUDIT_ADMIN_B"), AdminPassword: pass})
	change := requireSingleAuditChange(t, ctx, "auth_config.updated")
	if !strings.Contains(string(change.After), `"admin_username_changed":true`) || strings.Contains(string(change.After), "BF_AUDIT_ADMIN") {
		t.Fatalf("after = %s, want admin_username_changed and no reference", change.After)
	}

	ctx = newTestRequestCtx("")
	recordAuthConfigChange(ctx, before, &configstore.AuthConfig{IsEnabled: true, AdminUserName: schemas.NewSecretVar("env.BF_AUDIT_ADMIN_A"), AdminPassword: pass})
	if changes := liveAuditChanges(ctx); len(changes) != 0 {
		t.Fatalf("resubmitting the same reference must record nothing, got %+v", changes)
	}
}

func TestCommitPoint_AuthConfigUnchangedSaveRecordsNothing(t *testing.T) {
	SetLogger(&mockLogger{})
	store := newRealOAuth2Store(t)
	seedStoredAdmin(t, store, "Current-Pass-1234!")
	cfg := newTestOAuth2Config(t, store, configstoreTables.MCPServerAuthModeHeaders, false)
	h := &ConfigHandler{store: cfg, manager: authConfigTestManager{store: store}}

	ctx := putConfigCtx(`{"client_config":{"log_retention_days":7},"auth_config":{"is_enabled":false}}`)
	h.updateConfig(ctx)

	requireStatus(t, ctx, fasthttp.StatusOK)
	for _, c := range liveAuditChanges(ctx) {
		if c.EventName == "auth_config.updated" {
			t.Fatalf("a save that resubmits the stored auth config must not record: %+v", c)
		}
	}
}

// savedThenFailedMessage matches the messages handlers send when a write is saved but a later step fails.
var savedThenFailedMessage = regexp.MustCompile(`(in database but|in the database but|saved but|committed but|stored but)`)

// funcDeclName captures a function or method name from its declaration line.
var funcDeclName = regexp.MustCompile(`^func (?:\([^)]*\) )?([A-Za-z0-9_]+)\(`)

// commitPointFunc is one top-level function of the handlers package.
type commitPointFunc struct {
	file, name string
	start      int
	body       []string
}

// handlerSignature marks a route handler, which is never treated as a helper.
const handlerSignature = "(ctx *fasthttp.RequestCtx) {"

// sendsSavedThenFailed reports whether body[i] starts a call that answers a saved-then-failed 500
// inline. The call is read through to its closing parenthesis, so a message on a later line counts.
func sendsSavedThenFailed(body []string, i int) bool {
	line := body[i]
	if isCommentLine(line) {
		return false
	}
	if !strings.Contains(line, "SendError(") && !strings.Contains(line, "sendAgentGatewayError(") {
		return false
	}
	call := line
	for depth, j := strings.Count(line, "(")-strings.Count(line, ")"), i+1; depth > 0 && j < len(body); j++ {
		call += " " + strings.TrimSpace(body[j])
		depth += strings.Count(body[j], "(") - strings.Count(body[j], ")")
	}
	compact := strings.Join(strings.Fields(call), "")
	is500 := strings.Contains(compact, "StatusInternalServerError") || strings.Contains(compact, "(ctx,500,")
	return is500 && savedThenFailedMessage.MatchString(call)
}

// stripGoComments blanks every // and /* */ comment in src, keeping newlines so line numbers
// hold, so text inside a comment never reads as a call. String literals are left as they are.
func stripGoComments(src string) string {
	out := []byte(src)
	fset := token.NewFileSet()
	var sc scanner.Scanner
	sc.Init(fset.AddFile("", fset.Base(), len(out)), out, nil, scanner.ScanComments)
	for {
		pos, tok, lit := sc.Scan()
		if tok == token.EOF {
			return string(out)
		}
		if tok != token.COMMENT {
			continue
		}
		// The scanner drops \r from a comment's text, so the span is measured in the source.
		start := fset.Position(pos).Offset
		end := len(out)
		if strings.HasPrefix(lit, "//") {
			if nl := bytes.IndexByte(out[start:], '\n'); nl >= 0 {
				end = start + nl
			}
		} else if close := bytes.Index(out[start+2:], []byte("*/")); close >= 0 {
			end = start + 2 + close + 2
		}
		for i := start; i < end; i++ {
			if out[i] != '\n' && out[i] != '\r' {
				out[i] = ' '
			}
		}
	}
}

// isCommentLine reports whether line is a // comment, which calls nothing.
func isCommentLine(line string) bool { return strings.HasPrefix(strings.TrimSpace(line), "//") }

// recordsAudit reports whether line records an audit change, directly or through a wrapper in recorders.
func recordsAudit(line string, recorders map[string]bool) bool {
	return !isCommentLine(line) && (strings.Contains(line, "RecordAuditChange(") || callsAny(line, recorders) != "")
}

// callsAny returns the first helper in names that line calls, or "".
func callsAny(line string, names map[string]bool) string {
	if isCommentLine(line) {
		return ""
	}
	for name := range names {
		if strings.Contains(line, "."+name+"(") || strings.Contains(line, " "+name+"(") || strings.Contains(line, "\t"+name+"(") || strings.Contains(line, "!"+name+"(") || strings.Contains(line, "("+name+"(") {
			return name
		}
	}
	return ""
}

// TestCommitPointRule fails when a handler answers a saved-then-failed 500 before its first audit
// record, which means the change it saved reaches the audit log only as a failed request. A 500
// sent through a helper (reloadPrompts, sendMCPClientReloadError) counts, and so does a record
// made through a wrapper (recordMCPClientAction).
func TestCommitPointRule(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read handlers dir: %v", err)
	}
	files := map[string]string{}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		files[name] = string(data)
	}
	for _, v := range commitPointViolations(files) {
		t.Error(v)
	}
}

// TestCommitPointRuleFixtures runs the rule over small sources, so a guard that stops finding
// helpers, wrappers, or calls split across lines fails here even while every real handler is right.
func TestCommitPointRuleFixtures(t *testing.T) {
	const helpers = `func refreshThing(ctx *fasthttp.RequestCtx) bool {
	SendError(ctx, fasthttp.StatusInternalServerError, "Thing saved but reload failed")
	return false
}

func recordThing(ctx *fasthttp.RequestCtx, id string) {
	lib.RecordAuditChange(ctx, "thing.updated", "thing", "id", "name", nil, nil)
}
`
	for _, tc := range []struct {
		name, src string
		flagged   bool
	}{
		{"error helper before a record wrapper", helpers + `
func (h *H) save(ctx *fasthttp.RequestCtx) {
	if !refreshThing(ctx) {
		return
	}
	recordThing(ctx, "id")
}
`, true},
		{"record wrapper before an error helper", helpers + `
func (h *H) save(ctx *fasthttp.RequestCtx) {
	recordThing(ctx, "id")
	if !refreshThing(ctx) {
		return
	}
}
`, false},
		{"helper that sends before it records is checked itself", `func saveAndRecord(ctx *fasthttp.RequestCtx, err error) {
	if err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, "Thing saved but reload failed")
		return
	}
	lib.RecordAuditChange(ctx, "thing.updated", "thing", "id", "name", nil, nil)
}
`, true},
		{"multiline saved-then-failed error before the record", `func (h *H) save(ctx *fasthttp.RequestCtx) {
	if err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError,
			"Thing saved but reload failed")
		return
	}
	lib.RecordAuditChange(ctx, "thing.updated", "thing", "id", "name", nil, nil)
}
`, true},
		{"multiline saved-then-failed error after the record", `func (h *H) save(ctx *fasthttp.RequestCtx) {
	lib.RecordAuditChange(ctx, "thing.updated", "thing", "id", "name", nil, nil)
	if err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError,
			"Thing saved but reload failed")
		return
	}
}
`, false},
		{"multiline numeric 500 before the record", `func (h *H) save(ctx *fasthttp.RequestCtx) {
	if err != nil {
		SendError(
			ctx,
			500,
			"Thing saved but reload failed",
		)
		return
	}
	lib.RecordAuditChange(ctx, "thing.updated", "thing", "id", "name", nil, nil)
}
`, true},
		{"multiline numeric 503 before the record", `func (h *H) save(ctx *fasthttp.RequestCtx) {
	if err != nil {
		SendError(
			ctx,
			503,
			"Thing saved but reload failed",
		)
		return
	}
	lib.RecordAuditChange(ctx, "thing.updated", "thing", "id", "name", nil, nil)
}
`, false},
		{"free sender with a ctx-only signature before the record", `func sendReloadError(ctx *fasthttp.RequestCtx) {
	SendError(ctx, fasthttp.StatusInternalServerError, "Thing saved but reload failed")
}

func (h *H) save(ctx *fasthttp.RequestCtx) {
	if err != nil {
		sendReloadError(ctx)
		return
	}
	lib.RecordAuditChange(ctx, "thing.updated", "thing", "id", "name", nil, nil)
}
`, true},
		{"handler that answers a saved-then-failed error and never records", `func (h *H) save(ctx *fasthttp.RequestCtx) {
	if err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, "Thing saved but reload failed")
		return
	}
	SendJSON(ctx, nil)
}
`, true},
		{"commented-out error helper before the record", helpers + `
func (h *H) save(ctx *fasthttp.RequestCtx) {
	// refreshThing(ctx)
	recordThing(ctx, "id")
}
`, false},
		{"commented-out record before an error helper", helpers + `
func (h *H) save(ctx *fasthttp.RequestCtx) {
	// recordThing(ctx, "id")
	if !refreshThing(ctx) {
		return
	}
	recordThing(ctx, "id")
}
`, true},
		{"error helper inside the record's own arguments", helpers + `
func (h *H) save(ctx *fasthttp.RequestCtx) {
	recordThing(ctx, fmt.Sprint(refreshThing(ctx)))
}
`, true},
		{"record in a trailing comment before an error helper", helpers + `
func (h *H) save(ctx *fasthttp.RequestCtx) {
	doWork() // recordThing(ctx, "id")
	if !refreshThing(ctx) {
		return
	}
	recordThing(ctx, "id")
}
`, true},
		{"error helper in a block comment before the record", helpers + `
func (h *H) save(ctx *fasthttp.RequestCtx) {
	/* refreshThing(ctx)
	   refreshThing(ctx) */
	recordThing(ctx, "id")
}
`, false},
		{"error helper in a long CRLF block comment before the record", strings.ReplaceAll(helpers+`
func (h *H) save(ctx *fasthttp.RequestCtx) {
	/* A long comment: the scanner drops each \r from its text, so blanking by
	   that text's length would stop one byte short per line and leave the
	   call on the last line visible.`+strings.Repeat("\n\t   filler", 30)+`
	   refreshThing(ctx) */
	recordThing(ctx, "id")
}
`, "\n", "\r\n"), false},
		{"error helper in a later argument line of the record", helpers + `
func (h *H) save(ctx *fasthttp.RequestCtx) {
	recordThing(
		ctx,
		fmt.Sprint(refreshThing(ctx)),
	)
}
`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := commitPointViolations(map[string]string{"fixture.go": tc.src})
			if tc.flagged && len(got) == 0 {
				t.Fatalf("want a violation, got none")
			}
			if !tc.flagged && len(got) != 0 {
				t.Fatalf("want none, got %v", got)
			}
		})
	}
}

// commitPointViolations runs the commit-point rule over Go sources keyed by file name and
// returns one message per saved-then-failed 500 answered before the function's first record.
func commitPointViolations(files map[string]string) []string {
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	var funcs []commitPointFunc
	for _, name := range names {
		lines := strings.Split(stripGoComments(files[name]), "\n")
		start := -1
		for i := 0; i <= len(lines); i++ {
			if i < len(lines) && !strings.HasPrefix(lines[i], "func ") {
				continue
			}
			if start >= 0 {
				if m := funcDeclName.FindStringSubmatch(lines[start]); m != nil {
					funcs = append(funcs, commitPointFunc{file: name, name: m[1], start: start, body: lines[start:i]})
				}
			}
			start = i
		}
	}
	// Helpers are non-handler functions. Recorders are settled first, so a helper that both
	// records and sends (completePerUserOAuthAdminRepair) is a recorder and is checked itself.
	// A route handler is a method; a free function with the same ctx-only signature is a helper.
	isHandler := func(f commitPointFunc) bool {
		return strings.HasPrefix(f.body[0], "func (") && strings.HasSuffix(strings.TrimSpace(f.body[0]), handlerSignature)
	}
	recorders, senders := map[string]bool{}, map[string]bool{}
	grow := func(set map[string]bool, joins func(f commitPointFunc) bool) {
		for changed := true; changed; {
			changed = false
			for _, f := range funcs {
				if !isHandler(f) && !set[f.name] && joins(f) {
					set[f.name], changed = true, true
				}
			}
		}
	}
	grow(recorders, func(f commitPointFunc) bool {
		for _, line := range f.body[1:] {
			if recordsAudit(line, recorders) {
				return true
			}
		}
		return false
	})
	grow(senders, func(f commitPointFunc) bool {
		if recorders[f.name] {
			return false
		}
		for i, line := range f.body[1:] {
			if sendsSavedThenFailed(f.body, i+1) || callsAny(line, senders) != "" {
				return true
			}
		}
		return false
	})

	var violations []string
	for _, f := range funcs {
		if senders[f.name] {
			continue
		}
		firstRecord := -1
		for i, line := range f.body[1:] {
			i++
			if recordsAudit(line, recorders) {
				firstRecord = i
				break
			}
		}
		if firstRecord < 0 {
			if !isHandler(f) {
				continue
			}
			// A handler that answers a saved-then-failed error and never records loses the change.
			for i, line := range f.body[1:] {
				if via := callsAny(line, senders); sendsSavedThenFailed(f.body, i+1) || via != "" {
					violations = append(violations, fmt.Sprintf("%s:%d: %s answers a saved-then-failed error but never records the change; record right after the write commits (AGENTS.md)", f.file, f.start+i+2, strings.TrimSpace(f.body[0])))
					break
				}
			}
			continue
		}
		// The record call is scanned through its closing parenthesis: a sender in its arguments
		// runs before the record does.
		recordEnd := firstRecord
		for depth := strings.Count(f.body[firstRecord], "(") - strings.Count(f.body[firstRecord], ")"); depth > 0 && recordEnd+1 < len(f.body); {
			recordEnd++
			depth += strings.Count(f.body[recordEnd], "(") - strings.Count(f.body[recordEnd], ")")
		}
		for i, line := range f.body[:recordEnd+1] {
			via := callsAny(line, senders)
			if sendsSavedThenFailed(f.body, i) || via != "" {
				if via != "" {
					via = " (through " + via + ")"
				}
				violations = append(violations, fmt.Sprintf("%s:%d: %s answers a saved-then-failed error%s before recording the change; record right after the write commits (AGENTS.md)", f.file, f.start+i+1, strings.TrimSpace(f.body[0]), via))
			}
		}
	}
	return violations
}

// stepFailingManager reloads through the embedded manager, except the settings re-reads its flags
// fail, as a re-read that still fails after its retries does.
type stepFailingManager struct {
	stubConfigManager
	client, framework, auth bool
}

// ReloadClientConfig fails when client is set.
func (m stepFailingManager) ReloadClientConfig(ctx context.Context, opts ...livestore.RefreshOption) error {
	if m.client {
		return &lib.SavedNotAppliedError{Err: errors.New("reload failed")}
	}
	return m.stubConfigManager.ReloadClientConfig(ctx, opts...)
}

// ReloadFrameworkConfig fails when framework is set.
func (m stepFailingManager) ReloadFrameworkConfig(ctx context.Context, opts ...livestore.RefreshOption) error {
	if m.framework {
		return &lib.SavedNotAppliedError{Err: errors.New("reload failed")}
	}
	return m.stubConfigManager.ReloadFrameworkConfig(ctx, opts...)
}

// ReloadAuthConfig fails when auth is set.
func (m stepFailingManager) ReloadAuthConfig(ctx context.Context, opts ...livestore.RefreshOption) error {
	if m.auth {
		return &lib.SavedNotAppliedError{Err: errors.New("reload failed")}
	}
	return m.stubConfigManager.ReloadAuthConfig(ctx, opts...)
}

// TestASettingsSaveWritesEverySectionAndNamesEachFailure checks a save of the client, framework and
// auth settings in one request writes and records every section when a step after a section's
// commit fails (a re-read, the restart notice, the session flush), and answers one 500 naming each
// failure, with the saved-not-applied code exactly when a re-read failed.
func TestASettingsSaveWritesEverySectionAndNamesEachFailure(t *testing.T) {
	const body = `{"client_config":{"log_retention_days":7,"max_request_body_size_mb":77},"framework_config":{"pricing_sync_interval":7200},"auth_config":{"is_enabled":true,"admin_username":"admin","admin_password":"Replacement-Pass-5678!"}}`
	for _, tc := range []struct {
		name                    string
		client, framework, auth bool
		notice, flush           bool
		want                    []string
	}{
		{name: "client re-read fails", client: true, want: []string{"Client config updated in database but failed to reload in-memory state"}},
		{name: "restart notice fails", notice: true, want: []string{"Client config updated, but the restart notice could not be saved", "Restart Bifrost"}},
		{name: "framework re-read fails", framework: true, want: []string{"Framework config updated in database but failed to reload in-memory state"}},
		{name: "auth re-read and session flush fail", auth: true, flush: true, want: []string{"Auth config updated in database but failed to reload in-memory state", "failed to flush existing sessions"}},
		{name: "every step fails", client: true, framework: true, auth: true, notice: true, flush: true, want: []string{
			"Client config updated in database", "restart notice could not be saved", "Framework config updated in database",
			"Auth config updated in database", "failed to flush existing sessions",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			SetLogger(&mockLogger{})
			store := newRealOAuth2Store(t)
			oldHash := seedStoredAdmin(t, store, "Current-Pass-1234!")
			cfg := newTestOAuth2Config(t, store, configstoreTables.MCPServerAuthModeHeaders, false)
			wrapped := configstore.ConfigStore(store)
			if tc.notice {
				wrapped = restartNoticeFailingStore{wrapped}
			}
			if tc.flush {
				wrapped = flushFailingStore{wrapped}
			}
			cfg.ConfigStore = wrapped
			h := &ConfigHandler{store: cfg, manager: stepFailingManager{stubConfigManager: stubConfigManager{config: cfg}, client: tc.client, framework: tc.framework, auth: tc.auth}}

			ctx := putConfigCtx(body)
			h.updateConfig(ctx)

			requireStatus(t, ctx, fasthttp.StatusInternalServerError)
			answer := string(ctx.Response.Body())
			for _, want := range tc.want {
				require.Contains(t, answer, want)
			}
			if tc.client || tc.framework || tc.auth {
				require.Contains(t, answer, SavedNotAppliedCode, "a re-read failed")
			} else {
				require.NotContains(t, answer, SavedNotAppliedCode)
			}
			framework, err := store.GetFrameworkConfig(context.Background())
			require.NoError(t, err)
			require.NotNil(t, framework, "the framework section is written")
			require.Equal(t, int64(7200), *framework.PricingSyncInterval, "the framework section is written")
			auth, err := store.GetAuthConfig(context.Background())
			require.NoError(t, err)
			require.True(t, auth.IsEnabled, "the auth section is written")
			require.NotEqual(t, oldHash, auth.AdminPassword.GetValue(), "the auth section is written")
			for _, event := range []string{"config.updated", "framework_config.updated", "auth_config.updated"} {
				changeNamed(t, ctx, event)
			}
		})
	}
}

// RemoveEntity is a no-op: these tests delete no entity records.
func (m *commitPointTestManager) RemoveEntity(context.Context, string, string) error { return nil }
