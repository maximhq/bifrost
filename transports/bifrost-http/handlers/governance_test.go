package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/encrypt"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/livestore/livestoretest"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/maximhq/bifrost/plugins/governance"
	"github.com/maximhq/bifrost/plugins/logging"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"gorm.io/gorm"
)

// mockGovernanceManagerForVK embeds the interface so unimplemented methods panic.
// Only GetGovernanceData is needed for the getVirtualKeys handler path.
type mockGovernanceManagerForVK struct {
	GovernanceManager
	getGovernanceDataCalls int
	data                   *governance.GovernanceData
}

func (m *mockGovernanceManagerForVK) GetGovernanceData(ctx context.Context) *governance.GovernanceData {
	m.getGovernanceDataCalls++
	return m.data
}

// OverlayLiveUsage changes nothing: the mock has no governance store.
func (m *mockGovernanceManagerForVK) OverlayLiveUsage(context.Context, [][]configstoreTables.TableBudget, []*configstoreTables.TableRateLimit) bool {
	return false
}

// mockConfigStoreForVK embeds the interface so unimplemented methods panic.
// Only GetVirtualKeysPaginated is called in the paginated path.
type mockConfigStoreForVK struct {
	configstore.ConfigStore
	getVirtualKeysCalls          int
	getVirtualKeysPaginatedCalls int
}

func (m *mockConfigStoreForVK) GetVirtualKeysPaginated(_ context.Context, _ configstore.VirtualKeyQueryParams) ([]configstoreTables.TableVirtualKey, int64, error) {
	m.getVirtualKeysPaginatedCalls++
	return nil, 0, nil
}

func (m *mockConfigStoreForVK) GetVirtualKeys(_ context.Context) ([]configstoreTables.TableVirtualKey, error) {
	m.getVirtualKeysCalls++
	return nil, nil
}

type mockRotateConfigStore struct {
	configstore.ConfigStore
	virtualKeys   map[string]*configstoreTables.TableVirtualKey
	modelConfigs  map[string]*configstoreTables.TableModelConfig
	clientConfig  configstore.ClientConfig // the client settings of the live store the test hands its handler
	updates       int
	updateErr     error
	revokedGrants []string // "<bf_mode>:<bf_sub>" per grant-revocation call
	revokeErr     error
}

// ExecuteTransaction runs fn directly: the mock has no database, and its writes are
// already all-or-nothing per call.
func (m *mockRotateConfigStore) ExecuteTransaction(_ context.Context, fn func(tx *gorm.DB) error) error {
	return fn(nil)
}

func (m *mockRotateConfigStore) RevokeOAuth2GrantsBySubject(_ context.Context, bfMode, bfSub string, _ ...*gorm.DB) (int64, error) {
	if m.revokeErr != nil {
		return 0, m.revokeErr
	}
	m.revokedGrants = append(m.revokedGrants, bfMode+":"+bfSub)
	return 1, nil
}

func cloneTestVirtualKey(vk *configstoreTables.TableVirtualKey) *configstoreTables.TableVirtualKey {
	if vk == nil {
		return nil
	}
	clone := *vk
	clone.Budgets = append([]configstoreTables.TableBudget(nil), vk.Budgets...)
	clone.ProviderConfigs = append([]configstoreTables.TableVirtualKeyProviderConfig(nil), vk.ProviderConfigs...)
	clone.MCPConfigs = append([]configstoreTables.TableVirtualKeyMCPConfig(nil), vk.MCPConfigs...)
	clone.AgentGrants = append([]configstoreTables.TableVirtualKeyAgentGrant(nil), vk.AgentGrants...)
	return &clone
}

func (m *mockRotateConfigStore) GetVirtualKey(_ context.Context, id string) (*configstoreTables.TableVirtualKey, error) {
	vk, ok := m.virtualKeys[id]
	if !ok {
		return nil, configstore.ErrNotFound
	}
	return cloneTestVirtualKey(vk), nil
}

func (m *mockRotateConfigStore) UpdateVirtualKey(_ context.Context, virtualKey *configstoreTables.TableVirtualKey, _ ...*gorm.DB) error {
	if m.updateErr != nil {
		return m.updateErr
	}
	existing, ok := m.virtualKeys[virtualKey.ID]
	if !ok {
		return configstore.ErrNotFound
	}
	updated := cloneTestVirtualKey(existing)
	updated.Value = virtualKey.Value
	// Mirror RDBConfigStore.UpdateVirtualKey: rotation fields are authoritative
	// when the caller performs a rotation (RotatedAt set), carried over otherwise.
	if virtualKey.RotatedAt != nil {
		updated.PreviousValue = virtualKey.PreviousValue
		updated.PreviousValueHash = virtualKey.PreviousValueHash
		updated.PreviousValueExpiresAt = virtualKey.PreviousValueExpiresAt
		updated.RotatedAt = virtualKey.RotatedAt
	}
	m.virtualKeys[virtualKey.ID] = updated
	m.updates++
	return nil
}

// lookupVKModelConfig resolves a VK-scoped wildcard model config from the provided
// map, mirroring the shape hydrateVKGovernance expects (scope=virtual_key,
// model_name='*'). Returns ErrNotFound when absent so callers exercise the
// "no governance" branch.
func lookupVKModelConfig(modelConfigs map[string]*configstoreTables.TableModelConfig, scope string, scopeID *string, modelName string, provider *string) (*configstoreTables.TableModelConfig, error) {
	if scope != configstoreTables.ModelConfigScopeVirtualKey || modelName != configstoreTables.ModelConfigAllModels || scopeID == nil {
		return nil, configstore.ErrNotFound
	}
	if mc, ok := modelConfigs[vkModelConfigIndexKey(*scopeID, provider)]; ok {
		return mc, nil
	}
	return nil, configstore.ErrNotFound
}

func (m *mockRotateConfigStore) GetModelConfig(_ context.Context, scope string, scopeID *string, modelName string, provider *string) (*configstoreTables.TableModelConfig, error) {
	return lookupVKModelConfig(m.modelConfigs, scope, scopeID, modelName, provider)
}

// GetModelConfigsByScopeAndScopeIDs returns the stored configs matching the scope and scope IDs,
// mirroring the bulk load hydrateVKGovernance performs.
func (m *mockRotateConfigStore) GetModelConfigsByScopeAndScopeIDs(_ context.Context, scope string, scopeIDs []string, _ ...*gorm.DB) ([]configstoreTables.TableModelConfig, error) {
	idset := make(map[string]bool, len(scopeIDs))
	for _, id := range scopeIDs {
		idset[id] = true
	}
	var out []configstoreTables.TableModelConfig
	for _, mc := range m.modelConfigs {
		if mc == nil || mc.Scope != scope || mc.ScopeID == nil || !idset[*mc.ScopeID] {
			continue
		}
		out = append(out, *mc)
	}
	return out, nil
}

type mockRotateGovernanceManager struct {
	GovernanceManager
	store     *mockRotateConfigStore
	reloadIDs []string
	reloadErr error
	// liveBudgetUsage stands in for a governance store's usage, by budget ID; nil means none is loaded.
	liveBudgetUsage map[string]float64
}

// OverlayLiveUsage gives each budget the usage liveBudgetUsage holds for its ID, as a governance
// store would, and changes nothing when liveBudgetUsage is nil.
func (m *mockRotateGovernanceManager) OverlayLiveUsage(_ context.Context, budgets [][]configstoreTables.TableBudget, _ []*configstoreTables.TableRateLimit) bool {
	for _, group := range budgets {
		for i := range group {
			if usage, ok := m.liveBudgetUsage[group[i].ID]; ok {
				group[i].CurrentUsage = usage
			}
		}
	}
	return m.liveBudgetUsage != nil
}

// budgetOverrideTestGovernanceManager records reloads after budget override mutations.
type budgetOverrideTestGovernanceManager struct {
	GovernanceManager
	store     configstore.ConfigStore
	reloadIDs []string
}

// OverlayLiveUsage changes nothing: the fake has no governance store.
func (*budgetOverrideTestGovernanceManager) OverlayLiveUsage(context.Context, [][]configstoreTables.TableBudget, []*configstoreTables.TableRateLimit) bool {
	return false
}

// ReloadVirtualKey records the reload and returns the current persisted virtual key.
func (m *budgetOverrideTestGovernanceManager) ReloadVirtualKey(ctx context.Context, id string, opts ...livestore.RefreshOption) (*configstoreTables.TableVirtualKey, error) {
	m.reloadIDs = append(m.reloadIDs, id)
	return m.store.GetVirtualKey(ctx, id)
}

func (m *mockRotateGovernanceManager) ReloadVirtualKey(ctx context.Context, id string, opts ...livestore.RefreshOption) (*configstoreTables.TableVirtualKey, error) {
	m.reloadIDs = append(m.reloadIDs, id)
	if m.reloadErr != nil {
		return nil, m.reloadErr
	}
	return m.store.GetVirtualKey(ctx, id)
}

func (m *budgetOverrideTestGovernanceManager) ReloadVirtualMCP(ctx context.Context, id uint, opts ...livestore.RefreshOption) error {
	return nil
}
func (m *budgetOverrideTestGovernanceManager) RemoveVirtualMCP(ctx context.Context, id uint) error {
	return nil
}
func (m *budgetOverrideTestGovernanceManager) ReloadVirtualMCPAssignment(ctx context.Context, vkID string, id uint, attached bool, opts ...livestore.RefreshOption) error {
	return nil
}
func (m *budgetOverrideTestGovernanceManager) ReloadVirtualKeys(ctx context.Context, ids []string, opts ...livestore.RefreshOption) error {
	return nil
}

func (m *mockRotateGovernanceManager) ReloadVirtualMCP(ctx context.Context, id uint, opts ...livestore.RefreshOption) error {
	return nil
}
func (m *mockRotateGovernanceManager) RemoveVirtualMCP(ctx context.Context, id uint) error {
	return nil
}
func (m *mockRotateGovernanceManager) ReloadVirtualMCPAssignment(ctx context.Context, vkID string, id uint, attached bool, opts ...livestore.RefreshOption) error {
	return nil
}
func (m *mockRotateGovernanceManager) ReloadVirtualKeys(ctx context.Context, ids []string, opts ...livestore.RefreshOption) error {
	return nil
}

func (m pricingOverrideTestGovernanceManager) ReloadVirtualMCP(ctx context.Context, id uint, opts ...livestore.RefreshOption) error {
	return nil
}
func (m pricingOverrideTestGovernanceManager) RemoveVirtualMCP(ctx context.Context, id uint) error {
	return nil
}
func (m pricingOverrideTestGovernanceManager) ReloadVirtualMCPAssignment(ctx context.Context, vkID string, id uint, attached bool, opts ...livestore.RefreshOption) error {
	return nil
}
func (m pricingOverrideTestGovernanceManager) ReloadVirtualKeys(ctx context.Context, ids []string, opts ...livestore.RefreshOption) error {
	return nil
}

func (m *providerGovernanceAdoptionManager) ReloadVirtualMCP(ctx context.Context, id uint, opts ...livestore.RefreshOption) error {
	return nil
}
func (m *providerGovernanceAdoptionManager) RemoveVirtualMCP(ctx context.Context, id uint) error {
	return nil
}
func (m *providerGovernanceAdoptionManager) ReloadVirtualMCPAssignment(ctx context.Context, vkID string, id uint, attached bool, opts ...livestore.RefreshOption) error {
	return nil
}
func (m *providerGovernanceAdoptionManager) ReloadVirtualKeys(ctx context.Context, ids []string, opts ...livestore.RefreshOption) error {
	return nil
}

type recordingAgentAuthorizationRefresher struct {
	calls []string
}

func (r *recordingAgentAuthorizationRefresher) RefreshAuthorization(_ context.Context, virtualKeyID string) error {
	r.calls = append(r.calls, virtualKeyID)
	return nil
}

func TestClassifyAgentGrantReplacementError(t *testing.T) {
	validationErr := fmt.Errorf("%w: duplicate agent name: alpha", configstore.ErrInvalidAgentGrant)
	var badReqErr *badRequestError
	require.ErrorAs(t, classifyAgentGrantReplacementError(validationErr), &badReqErr)
	require.ErrorIs(t, badReqErr, configstore.ErrInvalidAgentGrant)

	for _, err := range []error{configstore.ErrNotFound, errors.New("database unavailable")} {
		classified := classifyAgentGrantReplacementError(err)
		require.ErrorIs(t, classified, err)
		require.NotErrorAs(t, classified, &badReqErr)
	}
}

// A virtual key holds one config per provider, so create and update refuse provider_configs that name
// a provider twice, before anything is written.
func TestVirtualKeyProviderConfigsHoldOneConfigPerProvider(t *testing.T) {
	SetLogger(&mockLogger{})
	ctx := context.Background()
	store := setupPricingOverrideHandlerStore(t)
	handler := &GovernanceHandler{configStore: store, manager: &budgetOverrideTestGovernanceManager{store: store}}
	// Configured, so the only thing wrong with each request below is the repeated provider.
	require.NoError(t, store.AddProvider(ctx, schemas.OpenAI, configstore.ProviderConfig{}))

	duplicates := []string{
		`"provider_configs":[{"provider":"openai","allowed_models":["gpt-4o-mini"]},{"provider":"openai","allowed_models":["gpt-4.1-mini"]}]`,
		`"provider_configs":[{"provider":"openai","allowed_models":["*"]},{"provider":" openai ","allowed_models":["*"]}]`,
	}

	for _, configs := range duplicates {
		createCtx := newTestRequestCtx(`{"name":"two-openai",` + configs + `}`)
		handler.createVirtualKey(createCtx)
		require.Equal(t, fasthttp.StatusBadRequest, createCtx.Response.StatusCode(), string(createCtx.Response.Body()))
		assert.Contains(t, string(createCtx.Response.Body()), `provider_configs names provider \"openai\" more than once`)
	}
	keys, err := store.GetVirtualKeys(ctx)
	require.NoError(t, err)
	assert.Empty(t, keys, "a refused create writes nothing")

	createCtx := newTestRequestCtx(`{"name":"no-providers","description":"original"}`)
	handler.createVirtualKey(createCtx)
	require.Equal(t, fasthttp.StatusOK, createCtx.Response.StatusCode(), string(createCtx.Response.Body()))
	var created struct {
		VirtualKey struct {
			ID string `json:"id"`
		} `json:"virtual_key"`
	}
	require.NoError(t, json.Unmarshal(createCtx.Response.Body(), &created))

	for _, configs := range duplicates {
		updateCtx := newTestRequestCtx(`{"description":"changed",` + configs + `}`)
		updateCtx.SetUserValue("vk_id", created.VirtualKey.ID)
		handler.updateVirtualKey(updateCtx)
		require.Equal(t, fasthttp.StatusBadRequest, updateCtx.Response.StatusCode(), string(updateCtx.Response.Body()))
	}
	persisted, err := store.GetVirtualKey(ctx, created.VirtualKey.ID)
	require.NoError(t, err)
	assert.Equal(t, "original", persisted.Description, "a refused update changes nothing")
	assert.Empty(t, persisted.ProviderConfigs)
}

func TestValidateVirtualKeyProviders(t *testing.T) {
	assert.NoError(t, validateVirtualKeyProviders(nil))
	assert.NoError(t, validateVirtualKeyProviders([]string{"openai", "anthropic"}))
	assert.NoError(t, validateVirtualKeyProviders([]string{"", " "}), "blank names are the provider check's to refuse")
	assert.ErrorContains(t, validateVirtualKeyProviders([]string{"openai", "anthropic", "openai"}), `"openai"`)
	assert.ErrorContains(t, validateVirtualKeyProviders([]string{"openai", " openai"}), `"openai"`, "compared as stored, trimmed")
}

func TestVirtualKeyAgentAssignmentsHTTPContract(t *testing.T) {
	SetLogger(&mockLogger{})
	ctx := context.Background()
	store := setupPricingOverrideHandlerStore(t)
	manager := &budgetOverrideTestGovernanceManager{store: store}
	handler := &GovernanceHandler{configStore: store, manager: manager}
	agentStore, ok := store.(interface {
		CreateAgentRegistration(context.Context, *schemas.AgentRegistration) error
	})
	if !ok {
		t.Fatal("test config store does not support agent registrations")
	}
	for _, name := range []string{"alpha", "beta"} {
		now := time.Now().UTC()
		if err := agentStore.CreateAgentRegistration(ctx, &schemas.AgentRegistration{Name: name, AgentCardURL: "https://example.com/" + name, Enabled: true, CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatalf("create agent %s: %v", name, err)
		}
	}

	createCtx := newTestRequestCtx(`{"name":"agent-assigned","description":"original","agent_grants":[{"agent_name":"beta"},{"agent_name":"alpha"}]}`)
	handler.createVirtualKey(createCtx)
	if createCtx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("create status=%d body=%s", createCtx.Response.StatusCode(), createCtx.Response.Body())
	}
	var createResponse struct {
		VirtualKey struct {
			ID          string `json:"id"`
			AgentGrants []struct {
				VirtualKeyID string `json:"virtual_key_id"`
				AgentName    string `json:"agent_name"`
			} `json:"agent_grants"`
		} `json:"virtual_key"`
	}
	if err := json.Unmarshal(createCtx.Response.Body(), &createResponse); err != nil {
		t.Fatalf("decode create response: %v", err)
	}
	vkID := createResponse.VirtualKey.ID
	// The agent grant preload imposes no ordering, so assert set membership.
	createdGrantNames := make([]string, 0, len(createResponse.VirtualKey.AgentGrants))
	for _, grant := range createResponse.VirtualKey.AgentGrants {
		if grant.VirtualKeyID != vkID {
			t.Fatalf("create assignments=%#v", createResponse.VirtualKey.AgentGrants)
		}
		createdGrantNames = append(createdGrantNames, grant.AgentName)
	}
	sort.Strings(createdGrantNames)
	if !reflect.DeepEqual(createdGrantNames, []string{"alpha", "beta"}) {
		t.Fatalf("create assignments=%#v", createResponse.VirtualKey.AgentGrants)
	}

	updateCtx := newTestRequestCtx(`{"description":"omitted-preserves"}`)
	updateCtx.SetUserValue("vk_id", vkID)
	handler.updateVirtualKey(updateCtx)
	if updateCtx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("omitted update status=%d body=%s", updateCtx.Response.StatusCode(), updateCtx.Response.Body())
	}
	persistedVK, err := store.GetVirtualKey(ctx, vkID)
	if err != nil || len(persistedVK.AgentGrants) != 2 {
		t.Fatalf("omitted update assignments=%#v err=%v", persistedVK, err)
	}

	for _, invalid := range []string{
		`{"description":"must-rollback-duplicate","agent_grants":[{"agent_name":"alpha"},{"agent_name":"alpha"}]}`,
		`{"description":"must-rollback-unknown","agent_grants":[{"agent_name":"missing"}]}`,
	} {
		badCtx := newTestRequestCtx(invalid)
		badCtx.SetUserValue("vk_id", vkID)
		handler.updateVirtualKey(badCtx)
		if badCtx.Response.StatusCode() != fasthttp.StatusBadRequest {
			t.Fatalf("invalid update status=%d body=%s", badCtx.Response.StatusCode(), badCtx.Response.Body())
		}
		persisted, getErr := store.GetVirtualKey(ctx, vkID)
		if getErr != nil || persisted.Description != "omitted-preserves" {
			t.Fatalf("invalid update did not roll back VK fields: vk=%+v err=%v", persisted, getErr)
		}
		if grants := persisted.AgentGrants; len(grants) != 2 {
			t.Fatalf("invalid update did not preserve assignments: %#v", grants)
		}
	}

	clearCtx := newTestRequestCtx(`{"agent_grants":[]}`)
	clearCtx.SetUserValue("vk_id", vkID)
	handler.updateVirtualKey(clearCtx)
	if clearCtx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("clear status=%d body=%s", clearCtx.Response.StatusCode(), clearCtx.Response.Body())
	}
	// Clearing removes the grant rows themselves; because governance reads those
	// rows live, the change is effective immediately with no refresh call.
	clearedVK, clearedErr := store.GetVirtualKey(ctx, vkID)
	if clearedErr != nil || len(clearedVK.AgentGrants) != 0 {
		t.Fatalf("clear did not remove grants: vk=%#v err=%v", clearedVK, clearedErr)
	}
	if strings.Contains(string(clearCtx.Response.Body()), `"agent_grants":null`) || !strings.Contains(string(clearCtx.Response.Body()), `"agent_grants":[]`) {
		t.Fatalf("clear response must contain agent_grants:[]: %s", clearCtx.Response.Body())
	}

	getCtx := newTestRequestCtx("")
	getCtx.SetUserValue("vk_id", vkID)
	handler.getVirtualKey(getCtx)
	if getCtx.Response.StatusCode() != fasthttp.StatusOK || !strings.Contains(string(getCtx.Response.Body()), `"agent_grants":[]`) {
		t.Fatalf("get response status=%d body=%s", getCtx.Response.StatusCode(), getCtx.Response.Body())
	}
	listCtx := newTestRequestCtx("")
	handler.getVirtualKeys(listCtx)
	if listCtx.Response.StatusCode() != fasthttp.StatusOK || !strings.Contains(string(listCtx.Response.Body()), `"agent_grants":[]`) {
		t.Fatalf("list response status=%d body=%s", listCtx.Response.StatusCode(), listCtx.Response.Body())
	}
}

// TestVirtualKeyBudgetOverrideLifecycle verifies finite, replacement, and clear mutations preserve base budget state.
func TestVirtualKeyBudgetOverrideLifecycle(t *testing.T) {
	SetLogger(&mockLogger{})
	store := setupPricingOverrideHandlerStore(t)
	manager := &budgetOverrideTestGovernanceManager{store: store}
	handler := &GovernanceHandler{configStore: store, manager: manager}
	ctx := context.Background()

	active := true
	vk := &configstoreTables.TableVirtualKey{
		ID:       "vk-budget-override",
		Name:     "override-test",
		Value:    *schemas.NewSecretVar("sk-bf-override-test"),
		IsActive: &active,
	}
	if err := store.CreateVirtualKey(ctx, vk); err != nil {
		t.Fatalf("create virtual key: %v", err)
	}
	scopeID := vk.ID
	modelConfig := &configstoreTables.TableModelConfig{
		ID:        "mc-budget-override",
		ModelName: configstoreTables.ModelConfigAllModels,
		Scope:     configstoreTables.ModelConfigScopeVirtualKey,
		ScopeID:   &scopeID,
		Budgets: []configstoreTables.TableBudget{{
			ID:            "budget-override",
			MaxLimit:      100,
			CurrentUsage:  40,
			ResetDuration: "1d",
		}},
	}
	if err := store.CreateModelConfig(ctx, modelConfig); err != nil {
		t.Fatalf("create model config: %v", err)
	}

	putCtx := newTestRequestCtx(`{"amount":25,"mode":"cycles","cycles":4}`)
	putCtx.SetUserValue("vk_id", vk.ID)
	putCtx.SetUserValue("budget_id", "budget-override")
	handler.updateVirtualKeyBudgetOverride(putCtx)
	if putCtx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("finite override status=%d body=%s", putCtx.Response.StatusCode(), putCtx.Response.Body())
	}

	budget, err := store.GetBudget(ctx, "budget-override")
	if err != nil {
		t.Fatalf("get finite override budget: %v", err)
	}
	if budget.MaxLimit != 100 || budget.CurrentUsage != 40 || budget.OverrideAmount != 25 || budget.OverrideMode != configstoreTables.BudgetOverrideModeCycles || budget.OverrideCyclesRemaining != 4 {
		t.Fatalf("unexpected finite override budget: %+v", budget)
	}

	replaceCtx := newTestRequestCtx(`{"amount":50,"mode":"forever"}`)
	replaceCtx.SetUserValue("vk_id", vk.ID)
	replaceCtx.SetUserValue("budget_id", "budget-override")
	handler.updateVirtualKeyBudgetOverride(replaceCtx)
	if replaceCtx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("forever override status=%d body=%s", replaceCtx.Response.StatusCode(), replaceCtx.Response.Body())
	}

	deleteCtx := newTestRequestCtx("")
	deleteCtx.SetUserValue("vk_id", vk.ID)
	deleteCtx.SetUserValue("budget_id", "budget-override")
	handler.deleteVirtualKeyBudgetOverride(deleteCtx)
	if deleteCtx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("clear override status=%d body=%s", deleteCtx.Response.StatusCode(), deleteCtx.Response.Body())
	}
	budget, err = store.GetBudget(ctx, "budget-override")
	if err != nil {
		t.Fatalf("get cleared override budget: %v", err)
	}
	if budget.OverrideAmount != 0 || budget.OverrideMode != "" || budget.OverrideCyclesRemaining != 0 {
		t.Fatalf("override was not cleared: %+v", budget)
	}
	if len(manager.reloadIDs) != 3 {
		t.Fatalf("reload calls=%d, want 3", len(manager.reloadIDs))
	}
}

// TestVirtualKeyBudgetOverrideRejectsDirectMirrorBudget verifies AP-style direct VK budgets cannot be overridden through the OSS endpoint.
func TestVirtualKeyBudgetOverrideRejectsDirectMirrorBudget(t *testing.T) {
	SetLogger(&mockLogger{})
	store := setupPricingOverrideHandlerStore(t)
	manager := &budgetOverrideTestGovernanceManager{store: store}
	handler := &GovernanceHandler{configStore: store, manager: manager}
	ctx := context.Background()

	active := true
	vk := &configstoreTables.TableVirtualKey{
		ID:       "vk-ap-managed",
		Name:     "ap-managed",
		Value:    *schemas.NewSecretVar("sk-bf-ap-managed"),
		IsActive: &active,
	}
	if err := store.CreateVirtualKey(ctx, vk); err != nil {
		t.Fatalf("create virtual key: %v", err)
	}
	directBudget := &configstoreTables.TableBudget{
		ID:            "ap-mirror-budget",
		MaxLimit:      100,
		ResetDuration: "1d",
		VirtualKeyID:  &vk.ID,
	}
	if err := store.CreateBudget(ctx, directBudget); err != nil {
		t.Fatalf("create direct budget: %v", err)
	}

	putCtx := newTestRequestCtx(`{"amount":25,"mode":"forever"}`)
	putCtx.SetUserValue("vk_id", vk.ID)
	putCtx.SetUserValue("budget_id", directBudget.ID)
	handler.updateVirtualKeyBudgetOverride(putCtx)
	if putCtx.Response.StatusCode() != fasthttp.StatusNotFound {
		t.Fatalf("status=%d, want 404; body=%s", putCtx.Response.StatusCode(), putCtx.Response.Body())
	}
	stored, err := store.GetBudget(ctx, directBudget.ID)
	if err != nil {
		t.Fatalf("get direct budget: %v", err)
	}
	if stored.OverrideMode != "" {
		t.Fatalf("direct mirror override changed unexpectedly: %+v", stored)
	}
}

// The content-logging decision is tri-state on the wire: an omitted field keeps whatever the key
// says today, null clears it back to inheriting the client setting, and true/false set it. Each of
// the three must be distinguishable, which is why the update request carries OptionalJSON.
func TestApplyVirtualKeyContentLoggingUpdate(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		initial *bool
		want    *bool
	}{
		{name: "omitted keeps off", body: `{"name":"renamed"}`, initial: new(true), want: new(true)},
		{name: "omitted keeps inherit", body: `{"name":"renamed"}`, initial: nil, want: nil},
		{name: "true forces off", body: `{"disable_content_logging":true}`, initial: nil, want: new(true)},
		{name: "false forces on", body: `{"disable_content_logging":false}`, initial: new(true), want: new(false)},
		{name: "null clears to inherit", body: `{"disable_content_logging":null}`, initial: new(true), want: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			vk := &configstoreTables.TableVirtualKey{ID: "vk-1", DisableContentLogging: tt.initial}
			var req UpdateVirtualKeyRequest
			if err := json.Unmarshal([]byte(tt.body), &req); err != nil {
				t.Fatalf("unmarshal request: %v", err)
			}
			applyVirtualKeyContentLoggingUpdate(vk, &req)
			if tt.want == nil {
				if vk.DisableContentLogging != nil {
					t.Fatalf("want inherit (nil), got %v", *vk.DisableContentLogging)
				}
				return
			}
			if vk.DisableContentLogging == nil || *vk.DisableContentLogging != *tt.want {
				t.Fatalf("want %v, got %#v", *tt.want, vk.DisableContentLogging)
			}
		})
	}
}

// TestVirtualKeyContentLoggingRoundTrip drives the handlers end to end: a key created with the
// decision persists it, an update can flip it, and a null update clears it to inherit. This is
// what the UI's three-way control and a config-sync client both rely on.
func TestVirtualKeyContentLoggingRoundTrip(t *testing.T) {
	SetLogger(&mockLogger{})
	store := setupPricingOverrideHandlerStore(t)
	manager := &budgetOverrideTestGovernanceManager{store: store}
	handler := &GovernanceHandler{configStore: store, manager: manager}
	ctx := context.Background()

	createCtx := newTestRequestCtx(`{"name":"vk-content-off","disable_content_logging":true}`)
	handler.createVirtualKey(createCtx)
	require.Equal(t, fasthttp.StatusOK, createCtx.Response.StatusCode(), "create resp=%s", createCtx.Response.Body())
	var created struct {
		VirtualKey struct {
			ID                    string `json:"id"`
			DisableContentLogging *bool  `json:"disable_content_logging"`
		} `json:"virtual_key"`
	}
	require.NoError(t, json.Unmarshal(createCtx.Response.Body(), &created))
	require.NotEmpty(t, created.VirtualKey.ID)
	require.NotNil(t, created.VirtualKey.DisableContentLogging, "create response must echo the decision")
	assert.True(t, *created.VirtualKey.DisableContentLogging)

	stored, err := store.GetVirtualKey(ctx, created.VirtualKey.ID)
	require.NoError(t, err)
	require.NotNil(t, stored.DisableContentLogging, "create must persist the decision")
	assert.True(t, *stored.DisableContentLogging)

	putVK := func(t *testing.T, body string) {
		t.Helper()
		putCtx := newTestRequestCtx(body)
		putCtx.SetUserValue("vk_id", created.VirtualKey.ID)
		handler.updateVirtualKey(putCtx)
		require.Equal(t, fasthttp.StatusOK, putCtx.Response.StatusCode(), "PUT body=%s resp=%s", body, putCtx.Response.Body())
	}

	putVK(t, `{"description":"touched"}`)
	stored, err = store.GetVirtualKey(ctx, created.VirtualKey.ID)
	require.NoError(t, err)
	require.NotNil(t, stored.DisableContentLogging, "an update that omits the field must not clear it")
	assert.True(t, *stored.DisableContentLogging)

	putVK(t, `{"disable_content_logging":false}`)
	stored, err = store.GetVirtualKey(ctx, created.VirtualKey.ID)
	require.NoError(t, err)
	require.NotNil(t, stored.DisableContentLogging)
	assert.False(t, *stored.DisableContentLogging, "false is a decision to force content on, not an absence")

	putVK(t, `{"disable_content_logging":null}`)
	stored, err = store.GetVirtualKey(ctx, created.VirtualKey.ID)
	require.NoError(t, err)
	assert.Nil(t, stored.DisableContentLogging, "null clears the decision back to inherit")
}

// modelConfigTestGovernanceManager answers the two manager calls the model-config handlers make
// from the store, so create/update tests run against a real config store without a plugin.
type modelConfigTestGovernanceManager struct {
	GovernanceManager
	store configstore.ConfigStore
}

// OverlayLiveUsage changes nothing: the fake has no governance store.
func (*modelConfigTestGovernanceManager) OverlayLiveUsage(context.Context, [][]configstoreTables.TableBudget, []*configstoreTables.TableRateLimit) bool {
	return false
}

func (m *modelConfigTestGovernanceManager) ReloadModelConfig(ctx context.Context, id string, opts ...livestore.RefreshOption) (*configstoreTables.TableModelConfig, error) {
	return m.store.GetModelConfigByID(ctx, id)
}

func (m *modelConfigTestGovernanceManager) RemoveModelConfig(context.Context, string) error {
	return nil
}

// GetGovernanceData is the in-memory view the from_memory listing reads, built from the store.
func (m *modelConfigTestGovernanceManager) GetGovernanceData(ctx context.Context) *governance.GovernanceData {
	configs, err := m.store.GetModelConfigs(ctx)
	if err != nil {
		return nil
	}
	data := &governance.GovernanceData{}
	for i := range configs {
		data.ModelConfigs = append(data.ModelConfigs, &configs[i])
	}
	return data
}

// ModelConfigIndexKey mirrors the store: a provider-less config collapses to its base model
// (here a one-entry alias table stands in for the catalog), a provider-scoped one keeps its
// canonical spelling.
func (m *modelConfigTestGovernanceManager) ModelConfigIndexKey(model string, provider *string) string {
	name := governance.CanonicalModelConfigName(model, provider)
	if provider == nil && name == "gpt-4o-2024-08-06" {
		return "gpt-4o"
	}
	return name
}

// TestModelConfig_RejectsCanonicalNameCollision pins that two configs which only differ in
// spelling (case, whitespace, a provider prefix naming the config's own provider) cannot
// coexist in the same scope and provider: the in-memory index keys them identically and the
// later one would silently shadow the earlier one's limits. Create and rename both answer 409
// naming the existing config; a different provider is a different identity.
func TestModelConfig_RejectsCanonicalNameCollision(t *testing.T) {
	SetLogger(&mockLogger{})
	store := setupPricingOverrideHandlerStore(t)
	handler := &GovernanceHandler{configStore: store, manager: &modelConfigTestGovernanceManager{store: store}}

	create := func(body string) *fasthttp.RequestCtx {
		ctx := newTestRequestCtx(body)
		handler.createModelConfig(ctx)
		return ctx
	}
	first := create(`{"model_name":"gpt-4o","provider":"openai","budgets":[{"max_limit":1,"reset_duration":"1h"}]}`)
	require.Equal(t, fasthttp.StatusOK, first.Response.StatusCode(), "create resp=%s", first.Response.Body())
	var created struct {
		ModelConfig struct {
			ID string `json:"id"`
		} `json:"model_config"`
	}
	require.NoError(t, json.Unmarshal(first.Response.Body(), &created))
	require.NotEmpty(t, created.ModelConfig.ID)

	for _, spelling := range []string{"GPT-4O", " gpt-4o ", "openai/gpt-4o", "OpenAI/GPT-4o"} {
		ctx := create(`{"model_name":` + strconv.Quote(spelling) + `,"provider":"openai"}`)
		require.Equal(t, fasthttp.StatusConflict, ctx.Response.StatusCode(), "spelling %q resp=%s", spelling, ctx.Response.Body())
		assert.Contains(t, string(ctx.Response.Body()), created.ModelConfig.ID, "the refusal names the colliding config")
	}

	other := create(`{"model_name":"GPT-4O","provider":"azure"}`)
	require.Equal(t, fasthttp.StatusOK, other.Response.StatusCode(), "another provider is a distinct identity: %s", other.Response.Body())

	mini := create(`{"model_name":"gpt-4o-mini","provider":"openai"}`)
	require.Equal(t, fasthttp.StatusOK, mini.Response.StatusCode(), "resp=%s", mini.Response.Body())
	var miniCreated struct {
		ModelConfig struct {
			ID string `json:"id"`
		} `json:"model_config"`
	}
	require.NoError(t, json.Unmarshal(mini.Response.Body(), &miniCreated))

	rename := newTestRequestCtx(`{"model_name":"GPT-4O"}`)
	rename.SetUserValue("mc_id", miniCreated.ModelConfig.ID)
	handler.updateModelConfig(rename)
	require.Equal(t, fasthttp.StatusConflict, rename.Response.StatusCode(), "rename onto an existing canonical name resp=%s", rename.Response.Body())

	same := newTestRequestCtx(`{"model_name":"GPT-4O-MINI"}`)
	same.SetUserValue("mc_id", miniCreated.ModelConfig.ID)
	handler.updateModelConfig(same)
	require.Equal(t, fasthttp.StatusOK, same.Response.StatusCode(), "re-spelling a config's own name is not a collision: %s", same.Response.Body())
}

// TestModelConfig_RejectsProviderlessBaseAliasCollision: a provider-less config is indexed
// under its catalog base name, so a provider-less dated alias and its base model share one key.
// The collision check must use that same key, which only the governance store (with the
// catalog) knows, rather than the catalog-independent spelling.
func TestModelConfig_RejectsProviderlessBaseAliasCollision(t *testing.T) {
	SetLogger(&mockLogger{})
	store := setupPricingOverrideHandlerStore(t)
	handler := &GovernanceHandler{configStore: store, manager: &modelConfigTestGovernanceManager{store: store}}

	base := newTestRequestCtx(`{"model_name":"gpt-4o","budgets":[{"max_limit":1,"reset_duration":"1h"}]}`)
	handler.createModelConfig(base)
	require.Equal(t, fasthttp.StatusOK, base.Response.StatusCode(), "resp=%s", base.Response.Body())

	dated := newTestRequestCtx(`{"model_name":"gpt-4o-2024-08-06"}`)
	handler.createModelConfig(dated)
	require.Equal(t, fasthttp.StatusConflict, dated.Response.StatusCode(), "a provider-less dated alias shares the base model's key: %s", dated.Response.Body())
	assert.Contains(t, string(dated.Response.Body()), "gpt-4o")

	scoped := newTestRequestCtx(`{"model_name":"gpt-4o-2024-08-06","provider":"openai"}`)
	handler.createModelConfig(scoped)
	require.Equal(t, fasthttp.StatusOK, scoped.Response.StatusCode(), "a provider-scoped dated alias keeps its own key: %s", scoped.Response.Body())
}

// TestCreateVirtualKeyWithNullContentLoggingInherits pins the create contract the OpenAPI schema
// documents: an explicit null is accepted and means the same as omitting the field, inherit.
func TestCreateVirtualKeyWithNullContentLoggingInherits(t *testing.T) {
	SetLogger(&mockLogger{})
	store := setupPricingOverrideHandlerStore(t)
	handler := &GovernanceHandler{configStore: store, manager: &budgetOverrideTestGovernanceManager{store: store}}

	createCtx := newTestRequestCtx(`{"name":"vk-content-null","disable_content_logging":null}`)
	handler.createVirtualKey(createCtx)
	require.Equal(t, fasthttp.StatusOK, createCtx.Response.StatusCode(), "create resp=%s", createCtx.Response.Body())
	var created struct {
		VirtualKey struct {
			ID string `json:"id"`
		} `json:"virtual_key"`
	}
	require.NoError(t, json.Unmarshal(createCtx.Response.Body(), &created))
	stored, err := store.GetVirtualKey(context.Background(), created.VirtualKey.ID)
	require.NoError(t, err)
	assert.Nil(t, stored.DisableContentLogging, "null on create must store inherit, like omitting the field")
}

func TestApplyVirtualKeyOwnershipUpdatePreservesOmittedAssociation(t *testing.T) {
	teamID := "team-1"
	customerID := "customer-1"
	vk := &configstoreTables.TableVirtualKey{ID: "vk-1", TeamID: &teamID, CustomerID: &customerID}
	var req UpdateVirtualKeyRequest
	if err := json.Unmarshal([]byte(`{"name":"renamed"}`), &req); err != nil {
		t.Fatalf("unmarshal request: %v", err)
	}

	if err := applyVirtualKeyOwnershipUpdate(vk, &req); err != nil {
		t.Fatalf("apply ownership update: %v", err)
	}
	if vk.TeamID == nil || *vk.TeamID != teamID || vk.CustomerID == nil || *vk.CustomerID != customerID {
		t.Fatalf("omitted ownership fields changed association: %#v", vk)
	}
}

func TestApplyVirtualKeyOwnershipUpdateSwitchesAndClearsAssociation(t *testing.T) {
	tests := []struct {
		name         string
		body         string
		initialTeam  *string
		initialCust  *string
		wantTeam     *string
		wantCustomer *string
	}{
		{
			name:         "set team clears customer",
			body:         `{"team_id":"team-2"}`,
			initialCust:  schemas.Ptr("customer-1"),
			wantTeam:     schemas.Ptr("team-2"),
			wantCustomer: nil,
		},
		{
			name:         "set customer clears team",
			body:         `{"customer_id":"customer-2"}`,
			initialTeam:  schemas.Ptr("team-1"),
			wantTeam:     nil,
			wantCustomer: schemas.Ptr("customer-2"),
		},
		{
			name:         "null team clears both",
			body:         `{"team_id":null}`,
			initialTeam:  schemas.Ptr("team-1"),
			initialCust:  schemas.Ptr("customer-1"),
			wantTeam:     nil,
			wantCustomer: nil,
		},
		{
			name:         "empty customer clears both",
			body:         `{"customer_id":""}`,
			initialTeam:  schemas.Ptr("team-1"),
			initialCust:  schemas.Ptr("customer-1"),
			wantTeam:     nil,
			wantCustomer: nil,
		},
		{
			name:         "null team and customer clears both",
			body:         `{"team_id":null,"customer_id":null}`,
			initialTeam:  schemas.Ptr("team-1"),
			initialCust:  schemas.Ptr("customer-1"),
			wantTeam:     nil,
			wantCustomer: nil,
		},
		{
			name:         "empty team and customer clears both",
			body:         `{"team_id":"","customer_id":""}`,
			initialTeam:  schemas.Ptr("team-1"),
			initialCust:  schemas.Ptr("customer-1"),
			wantTeam:     nil,
			wantCustomer: nil,
		},
		{
			name:         "team with null customer sets team",
			body:         `{"team_id":"team-2","customer_id":null}`,
			initialCust:  schemas.Ptr("customer-1"),
			wantTeam:     schemas.Ptr("team-2"),
			wantCustomer: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			vk := &configstoreTables.TableVirtualKey{ID: "vk-1", TeamID: tt.initialTeam, CustomerID: tt.initialCust}
			var req UpdateVirtualKeyRequest
			if err := json.Unmarshal([]byte(tt.body), &req); err != nil {
				t.Fatalf("unmarshal request: %v", err)
			}
			if err := applyVirtualKeyOwnershipUpdate(vk, &req); err != nil {
				t.Fatalf("apply ownership update: %v", err)
			}
			assertStringPtrEqual(t, "team", vk.TeamID, tt.wantTeam)
			assertStringPtrEqual(t, "customer", vk.CustomerID, tt.wantCustomer)
		})
	}
}

func TestApplyVirtualKeyOwnershipUpdateRejectsDualAssociation(t *testing.T) {
	vk := &configstoreTables.TableVirtualKey{ID: "vk-1"}
	var req UpdateVirtualKeyRequest
	if err := json.Unmarshal([]byte(`{"team_id":"team-1","customer_id":"customer-1"}`), &req); err != nil {
		t.Fatalf("unmarshal request: %v", err)
	}
	if err := applyVirtualKeyOwnershipUpdate(vk, &req); !errors.Is(err, errVirtualKeyDualAssociation) {
		t.Fatalf("expected dual-association error, got %v", err)
	}
}

// A whitespace-only owner id names nothing, on the update path as on create: it clears the owner
// rather than counting as one, so an update that pairs it with a real owner is the real owner's.
func TestApplyVirtualKeyOwnershipUpdateTreatsBlankOwnerAsAbsent(t *testing.T) {
	for _, tt := range []struct {
		name         string
		body         string
		initialTeam  *string
		wantTeam     *string
		wantCustomer *string
	}{
		{
			name:         "whitespace beside a real owner is not a second owner",
			body:         `{"team_id":"  ","customer_id":"customer-1"}`,
			initialTeam:  schemas.Ptr("team-1"),
			wantTeam:     nil,
			wantCustomer: schemas.Ptr("customer-1"),
		},
		{
			name:        "whitespace alone clears the owner, like an empty string",
			body:        `{"team_id":" "}`,
			initialTeam: schemas.Ptr("team-1"),
			wantTeam:    nil,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			vk := &configstoreTables.TableVirtualKey{ID: "vk-1", TeamID: tt.initialTeam}
			var req UpdateVirtualKeyRequest
			if err := json.Unmarshal([]byte(tt.body), &req); err != nil {
				t.Fatalf("unmarshal request: %v", err)
			}
			if err := applyVirtualKeyOwnershipUpdate(vk, &req); err != nil {
				t.Fatalf("apply ownership: %v", err)
			}
			assertStringPtrEqual(t, "team", vk.TeamID, tt.wantTeam)
			assertStringPtrEqual(t, "customer", vk.CustomerID, tt.wantCustomer)
		})
	}
}

// A business unit is the third owner a key can have. Naming it clears a team or customer the key
// held before, and naming it alongside either is refused like any other pair.
func TestApplyVirtualKeyOwnershipUpdateBusinessUnit(t *testing.T) {
	team := "team-1"
	vk := &configstoreTables.TableVirtualKey{ID: "vk-1", TeamID: &team}
	var req UpdateVirtualKeyRequest
	if err := json.Unmarshal([]byte(`{"business_unit_id":"bu-1"}`), &req); err != nil {
		t.Fatalf("unmarshal request: %v", err)
	}
	if err := applyVirtualKeyOwnershipUpdate(vk, &req); err != nil {
		t.Fatalf("apply ownership update: %v", err)
	}
	bu := "bu-1"
	assertStringPtrEqual(t, "business unit", vk.BusinessUnitID, &bu)
	assertStringPtrEqual(t, "team", vk.TeamID, nil)

	var dual UpdateVirtualKeyRequest
	if err := json.Unmarshal([]byte(`{"business_unit_id":"bu-1","customer_id":"customer-1"}`), &dual); err != nil {
		t.Fatalf("unmarshal request: %v", err)
	}
	if err := applyVirtualKeyOwnershipUpdate(vk, &dual); !errors.Is(err, errVirtualKeyDualAssociation) {
		t.Fatalf("expected dual-association error, got %v", err)
	}
}

func assertStringPtrEqual(t *testing.T, label string, got *string, want *string) {
	t.Helper()
	if got == nil || want == nil {
		if got != want {
			t.Fatalf("%s pointer nil mismatch: got %v, want %v", label, got, want)
		}
		return
	}
	if *got != *want {
		t.Fatalf("%s value = %q, want %q", label, *got, *want)
	}
}

func TestFindExistingBudgetPrefersIDOverResetDuration(t *testing.T) {
	monthlyBudget := configstoreTables.TableBudget{
		ID:            "budget-monthly",
		MaxLimit:      100,
		ResetDuration: "1M",
		CurrentUsage:  75,
	}
	dailyBudget := configstoreTables.TableBudget{
		ID:            "budget-daily",
		MaxLimit:      20,
		ResetDuration: "1d",
		CurrentUsage:  3,
	}

	request := CreateBudgetRequest{
		ID:            "budget-monthly",
		MaxLimit:      120,
		ResetDuration: "1d",
	}
	byID, byDuration := buildBudgetLookup([]configstoreTables.TableBudget{monthlyBudget, dailyBudget}, []CreateBudgetRequest{request})
	matched, found, err := findExistingBudget(request, byID, byDuration)
	if err != nil {
		t.Fatalf("expected budget match, got error: %v", err)
	}
	if !found {
		t.Fatal("expected budget to be found")
	}
	if matched.ID != monthlyBudget.ID || matched.CurrentUsage != monthlyBudget.CurrentUsage {
		t.Fatalf("expected ID match to preserve the monthly budget, got %#v", matched)
	}
}

func TestFindExistingBudgetRejectsUnknownID(t *testing.T) {
	request := CreateBudgetRequest{
		ID:            "missing-budget",
		MaxLimit:      100,
		ResetDuration: "1d",
	}
	byID, byDuration := buildBudgetLookup([]configstoreTables.TableBudget{
		{ID: "budget-1", ResetDuration: "1d"},
	}, []CreateBudgetRequest{request})

	_, _, err := findExistingBudget(request, byID, byDuration)
	if err == nil {
		t.Fatal("expected unknown budget ID to fail")
	}
}

// TestBudgetFrequencyReplaceInheritsUsageFromOriginalBudgets exercises the
// scenario where the only existing shorter-duration budget is replaced (not
// renamed by ID) by a longer-duration budget in the same request. The usage
// from the original shorter budget must be inherited; if the inheritance
// source were the partially-built reconciled slice, it would be empty here
// (the shorter budget is being deleted, not reconciled) and usage would be
// lost.
func TestBudgetFrequencyReplaceInheritsUsageFromOriginalBudgets(t *testing.T) {
	originalLastReset := time.Now().Add(-3 * time.Hour)
	reconciled, err := reconcileBudgetRequestsForTest(
		[]configstoreTables.TableBudget{
			{
				ID:            "vk-budget-daily",
				MaxLimit:      100,
				ResetDuration: "1d",
				CurrentUsage:  42,
				LastReset:     originalLastReset,
			},
		},
		[]CreateBudgetRequest{
			{MaxLimit: 500, ResetDuration: "1w"},
		},
		false,
	)
	if err != nil {
		t.Fatalf("expected reconcile to succeed: %v", err)
	}
	if len(reconciled) != 1 {
		t.Fatalf("expected one reconciled budget, got %d: %#v", len(reconciled), reconciled)
	}
	if reconciled[0].ResetDuration != "1w" || reconciled[0].MaxLimit != 500 {
		t.Fatalf("expected new weekly@500 budget, got %#v", reconciled[0])
	}
	if reconciled[0].CurrentUsage != 42 {
		t.Fatalf("expected usage to be inherited from the daily budget (42), got %v", reconciled[0].CurrentUsage)
	}
}

// TestBudgetLookupConsumesMatchedRowsForDurationSwap exercises the scenario
// where the request renames an existing budget by ID to a longer duration
// while also adding a new budget reusing the old duration. The lookup must
// reserve the renamed row for the ID-specified entry so the duration-only
// entry creates a fresh budget instead of stealing the row.
func TestBudgetLookupConsumesMatchedRowsForDurationSwap(t *testing.T) {
	originalLastReset := time.Now().Add(-2 * time.Hour)
	reconciled, err := reconcileBudgetRequestsForTest(
		[]configstoreTables.TableBudget{
			{
				ID:            "vk-budget-1",
				MaxLimit:      100,
				ResetDuration: "1d",
				CurrentUsage:  42,
				LastReset:     originalLastReset,
			},
		},
		[]CreateBudgetRequest{
			{ID: "vk-budget-1", MaxLimit: 200, ResetDuration: "1w"},
			{MaxLimit: 50, ResetDuration: "1d"},
		},
		false,
	)
	if err != nil {
		t.Fatalf("expected reconcile to succeed: %v", err)
	}
	if len(reconciled) != 2 {
		t.Fatalf("expected two reconciled budgets, got %d: %#v", len(reconciled), reconciled)
	}

	var rename, fresh *configstoreTables.TableBudget
	for i := range reconciled {
		b := &reconciled[i]
		if b.ID == "vk-budget-1" {
			rename = b
		} else {
			fresh = b
		}
	}
	if rename == nil {
		t.Fatal("expected renamed budget to retain vk-budget-1 ID")
	}
	if rename.ResetDuration != "1w" || rename.MaxLimit != 200 {
		t.Fatalf("expected vk-budget-1 to become weekly@200, got %#v", rename)
	}
	if rename.CurrentUsage != 42 {
		t.Fatalf("expected rename to preserve usage 42, got %#v", rename)
	}
	if fresh == nil {
		t.Fatal("expected a new daily budget to be created alongside the rename")
	}
	if fresh.ResetDuration != "1d" || fresh.MaxLimit != 50 {
		t.Fatalf("expected fresh daily@50, got %#v", fresh)
	}
}

func TestResetBudgetUsageIfRequested(t *testing.T) {
	originalLastReset := time.Now().Add(-24 * time.Hour)
	budget := configstoreTables.TableBudget{
		ID:            "budget-1",
		MaxLimit:      100,
		ResetDuration: "1d",
		CurrentUsage:  42,
		LastReset:     originalLastReset,
	}

	resetBudgetUsageIfRequested(&budget, false, false)
	if budget.CurrentUsage != 42 || !budget.LastReset.Equal(originalLastReset) {
		t.Fatalf("expected usage to be preserved when reset is false, got %#v", budget)
	}

	resetBudgetUsageIfRequested(&budget, true, false)
	if budget.CurrentUsage != 0 {
		t.Fatalf("expected usage to reset, got %#v", budget)
	}
	if !budget.LastReset.After(originalLastReset) {
		t.Fatalf("expected last reset to advance, got %s", budget.LastReset)
	}
}

func reconcileBudgetRequestsForTest(existing []configstoreTables.TableBudget, requests []CreateBudgetRequest, resetUsage bool) ([]configstoreTables.TableBudget, error) {
	requestBudgets := append([]CreateBudgetRequest(nil), requests...)
	sort.Slice(requestBudgets, func(i, j int) bool {
		return compareBudgetRequestDurations(requestBudgets[i], requestBudgets[j])
	})

	byID, byDuration := buildBudgetLookup(existing, requestBudgets)
	reconciled := make([]configstoreTables.TableBudget, 0, len(requestBudgets))
	for _, request := range requestBudgets {
		budget, found, err := findExistingBudget(request, byID, byDuration)
		if err != nil {
			return nil, err
		}
		if !found {
			budget = configstoreTables.TableBudget{
				ID:            "new-budget",
				MaxLimit:      request.MaxLimit,
				CurrentUsage:  0,
				ResetDuration: request.ResetDuration,
				ResetConfig:   request.ResetConfig,
			}
			budget.LastReset = budgetLastReset(false, &budget)
			inheritUsageFromClosestShorterBudget(&budget, existing, resetUsage)
		}
		budget.MaxLimit = request.MaxLimit
		budget.ResetDuration = request.ResetDuration
		budget.ResetConfig = request.ResetConfig
		resetBudgetUsageIfRequested(&budget, resetUsage, false)
		reconciled = append(reconciled, budget)
	}
	return reconciled, nil
}

func TestTeamBudgetFrequencyChangePreservesUsageWhenRequested(t *testing.T) {
	originalLastReset := time.Now().Add(-2 * time.Hour)
	reconciled, err := reconcileBudgetRequestsForTest(
		[]configstoreTables.TableBudget{
			{
				ID:            "team-budget-1",
				MaxLimit:      100,
				ResetDuration: "1M",
				CurrentUsage:  100,
				LastReset:     originalLastReset,
			},
		},
		[]CreateBudgetRequest{
			{
				ID:            "team-budget-1",
				MaxLimit:      150,
				ResetDuration: "1d",
			},
		},
		false,
	)
	if err != nil {
		t.Fatalf("expected reconcile to succeed: %v", err)
	}
	if len(reconciled) != 1 {
		t.Fatalf("expected one budget, got %d", len(reconciled))
	}
	if reconciled[0].ID != "team-budget-1" || reconciled[0].ResetDuration != "1d" || reconciled[0].MaxLimit != 150 {
		t.Fatalf("expected same team budget to be updated, got %#v", reconciled[0])
	}
	if reconciled[0].CurrentUsage != 100 || !reconciled[0].LastReset.Equal(originalLastReset) {
		t.Fatalf("expected team usage and last reset to be preserved, got %#v", reconciled[0])
	}
}

func TestVirtualKeyBudgetFrequencyChangePreservesUsageWhenRequested(t *testing.T) {
	originalLastReset := time.Now().Add(-2 * time.Hour)
	reconciled, err := reconcileBudgetRequestsForTest(
		[]configstoreTables.TableBudget{
			{
				ID:            "vk-budget-1",
				MaxLimit:      100,
				ResetDuration: "1M",
				CurrentUsage:  100,
				LastReset:     originalLastReset,
			},
		},
		[]CreateBudgetRequest{
			{
				ID:            "vk-budget-1",
				MaxLimit:      150,
				ResetDuration: "1d",
			},
		},
		false,
	)
	if err != nil {
		t.Fatalf("expected reconcile to succeed: %v", err)
	}
	if len(reconciled) != 1 {
		t.Fatalf("expected one budget, got %d", len(reconciled))
	}
	if reconciled[0].ID != "vk-budget-1" || reconciled[0].ResetDuration != "1d" || reconciled[0].MaxLimit != 150 {
		t.Fatalf("expected same budget to be updated, got %#v", reconciled[0])
	}
	if reconciled[0].CurrentUsage != 100 || !reconciled[0].LastReset.Equal(originalLastReset) {
		t.Fatalf("expected usage and last reset to be preserved, got %#v", reconciled[0])
	}
}

func TestProviderBudgetFrequencyChangePreservesUsageWhenRequested(t *testing.T) {
	originalLastReset := time.Now().Add(-2 * time.Hour)
	providerConfigID := uint(7)
	reconciled, err := reconcileBudgetRequestsForTest(
		[]configstoreTables.TableBudget{
			{
				ID:               "provider-budget-1",
				MaxLimit:         100,
				ResetDuration:    "1M",
				CurrentUsage:     100,
				LastReset:        originalLastReset,
				ProviderConfigID: &providerConfigID,
			},
		},
		[]CreateBudgetRequest{
			{
				ID:            "provider-budget-1",
				MaxLimit:      150,
				ResetDuration: "1d",
			},
		},
		false,
	)
	if err != nil {
		t.Fatalf("expected reconcile to succeed: %v", err)
	}
	if len(reconciled) != 1 {
		t.Fatalf("expected one budget, got %d", len(reconciled))
	}
	if reconciled[0].ID != "provider-budget-1" || reconciled[0].ResetDuration != "1d" || reconciled[0].MaxLimit != 150 {
		t.Fatalf("expected same provider budget to be updated, got %#v", reconciled[0])
	}
	if reconciled[0].CurrentUsage != 100 || !reconciled[0].LastReset.Equal(originalLastReset) {
		t.Fatalf("expected provider usage and last reset to be preserved, got %#v", reconciled[0])
	}
}

func TestBudgetFrequencyChangeResetsUsageWhenRequested(t *testing.T) {
	originalLastReset := time.Now().Add(-2 * time.Hour)
	reconciled, err := reconcileBudgetRequestsForTest(
		[]configstoreTables.TableBudget{
			{
				ID:            "budget-1",
				MaxLimit:      100,
				ResetDuration: "1M",
				CurrentUsage:  100,
				LastReset:     originalLastReset,
			},
		},
		[]CreateBudgetRequest{
			{
				ID:            "budget-1",
				MaxLimit:      150,
				ResetDuration: "1d",
			},
		},
		true,
	)
	if err != nil {
		t.Fatalf("expected reconcile to succeed: %v", err)
	}
	if reconciled[0].CurrentUsage != 0 {
		t.Fatalf("expected usage to reset, got %#v", reconciled[0])
	}
	if !reconciled[0].LastReset.After(originalLastReset) {
		t.Fatalf("expected last reset to advance, got %s", reconciled[0].LastReset)
	}
}

func TestExistingVirtualKeyBudgetLoweredBelowPreservedUsageIsAllowed(t *testing.T) {
	reconciled, err := reconcileBudgetRequestsForTest(
		[]configstoreTables.TableBudget{
			{
				ID:            "monthly-budget",
				MaxLimit:      300,
				ResetDuration: "1M",
				CurrentUsage:  0.11,
			},
		},
		[]CreateBudgetRequest{
			{
				ID:            "monthly-budget",
				MaxLimit:      0.01,
				ResetDuration: "1M",
			},
		},
		false,
	)
	if err != nil {
		t.Fatalf("expected preserving usage above lowered budget to be allowed: %v", err)
	}
	if reconciled[0].CurrentUsage != 0.11 || reconciled[0].MaxLimit != 0.01 {
		t.Fatalf("expected usage to be preserved above lowered budget, got %#v", reconciled[0])
	}
}

func TestExistingProviderBudgetLoweredBelowPreservedUsageIsAllowed(t *testing.T) {
	reconciled, err := reconcileBudgetRequestsForTest(
		[]configstoreTables.TableBudget{
			{
				ID:            "provider-monthly-budget",
				MaxLimit:      300,
				ResetDuration: "1M",
				CurrentUsage:  0.11,
			},
		},
		[]CreateBudgetRequest{
			{
				ID:            "provider-monthly-budget",
				MaxLimit:      0.01,
				ResetDuration: "1M",
			},
		},
		false,
	)
	if err != nil {
		t.Fatalf("expected preserving provider usage above lowered budget to be allowed: %v", err)
	}
	if reconciled[0].CurrentUsage != 0.11 || reconciled[0].MaxLimit != 0.01 {
		t.Fatalf("expected provider usage to be preserved above lowered budget, got %#v", reconciled[0])
	}
}

func TestExistingBudgetLoweredBelowUsageSucceedsWhenResetRequested(t *testing.T) {
	reconciled, err := reconcileBudgetRequestsForTest(
		[]configstoreTables.TableBudget{
			{
				ID:            "monthly-budget",
				MaxLimit:      300,
				ResetDuration: "1M",
				CurrentUsage:  0.11,
			},
		},
		[]CreateBudgetRequest{
			{
				ID:            "monthly-budget",
				MaxLimit:      0.01,
				ResetDuration: "1M",
			},
		},
		true,
	)
	if err != nil {
		t.Fatalf("expected reset usage to allow lower budget: %v", err)
	}
	if reconciled[0].CurrentUsage != 0 {
		t.Fatalf("expected usage to reset, got %#v", reconciled[0])
	}
}

func TestNewVirtualKeyBudgetInheritsClosestShorterUsage(t *testing.T) {
	reconciled, err := reconcileBudgetRequestsForTest(
		[]configstoreTables.TableBudget{
			{
				ID:            "weekly-budget",
				MaxLimit:      100,
				ResetDuration: "1w",
				CurrentUsage:  100,
			},
		},
		[]CreateBudgetRequest{
			{
				ID:            "weekly-budget",
				MaxLimit:      100,
				ResetDuration: "1w",
			},
			{
				MaxLimit:      300,
				ResetDuration: "1M",
			},
		},
		false,
	)
	if err != nil {
		t.Fatalf("expected reconcile to succeed: %v", err)
	}
	if len(reconciled) != 2 {
		t.Fatalf("expected two budgets, got %d", len(reconciled))
	}
	monthly := reconciled[1]
	if monthly.ResetDuration != "1M" || monthly.CurrentUsage != 100 {
		t.Fatalf("expected monthly budget to inherit weekly usage, got %#v", monthly)
	}
}

func TestNewProviderBudgetInheritsClosestShorterUsage(t *testing.T) {
	reconciled, err := reconcileBudgetRequestsForTest(
		[]configstoreTables.TableBudget{
			{
				ID:            "weekly-budget",
				MaxLimit:      100,
				ResetDuration: "1w",
				CurrentUsage:  100,
			},
		},
		[]CreateBudgetRequest{
			{
				ID:            "weekly-budget",
				MaxLimit:      100,
				ResetDuration: "1w",
			},
			{
				MaxLimit:      300,
				ResetDuration: "1M",
			},
		},
		false,
	)
	if err != nil {
		t.Fatalf("expected reconcile to succeed: %v", err)
	}
	monthly := reconciled[1]
	if monthly.ResetDuration != "1M" || monthly.CurrentUsage != 100 {
		t.Fatalf("expected provider monthly budget to inherit weekly usage, got %#v", monthly)
	}
}

func TestNewVirtualKeyBudgetInheritanceAboveLimitIsAllowed(t *testing.T) {
	reconciled, err := reconcileBudgetRequestsForTest(
		[]configstoreTables.TableBudget{
			{
				ID:            "weekly-budget",
				MaxLimit:      300,
				ResetDuration: "1w",
				CurrentUsage:  100,
			},
		},
		[]CreateBudgetRequest{
			{
				ID:            "weekly-budget",
				MaxLimit:      300,
				ResetDuration: "1w",
			},
			{
				MaxLimit:      50,
				ResetDuration: "1M",
			},
		},
		false,
	)
	if err != nil {
		t.Fatalf("expected inherited usage above new budget limit to be allowed: %v", err)
	}
	monthly := reconciled[1]
	if monthly.CurrentUsage != 100 || monthly.MaxLimit != 50 {
		t.Fatalf("expected inherited usage above new budget limit, got %#v", monthly)
	}
}

func TestNewProviderBudgetInheritanceAtLimitIsAllowed(t *testing.T) {
	reconciled, err := reconcileBudgetRequestsForTest(
		[]configstoreTables.TableBudget{
			{
				ID:            "weekly-budget",
				MaxLimit:      300,
				ResetDuration: "1w",
				CurrentUsage:  100,
			},
		},
		[]CreateBudgetRequest{
			{
				ID:            "weekly-budget",
				MaxLimit:      300,
				ResetDuration: "1w",
			},
			{
				MaxLimit:      100,
				ResetDuration: "1M",
			},
		},
		false,
	)
	if err != nil {
		t.Fatalf("expected inherited provider usage equal to new budget limit to be allowed: %v", err)
	}
	monthly := reconciled[1]
	if monthly.CurrentUsage != 100 || monthly.MaxLimit != 100 {
		t.Fatalf("expected inherited provider usage at new budget limit, got %#v", monthly)
	}
}

func TestNewShorterBudgetDoesNotInheritFromLongerUsage(t *testing.T) {
	reconciled, err := reconcileBudgetRequestsForTest(
		[]configstoreTables.TableBudget{
			{
				ID:            "monthly-budget",
				MaxLimit:      300,
				ResetDuration: "1M",
				CurrentUsage:  100,
			},
		},
		[]CreateBudgetRequest{
			{
				MaxLimit:      100,
				ResetDuration: "1w",
			},
			{
				ID:            "monthly-budget",
				MaxLimit:      300,
				ResetDuration: "1M",
			},
		},
		false,
	)
	if err != nil {
		t.Fatalf("expected reconcile to succeed: %v", err)
	}
	if len(reconciled) != 2 {
		t.Fatalf("expected two budgets, got %d", len(reconciled))
	}
	weekly := reconciled[0]
	if weekly.ResetDuration != "1w" || weekly.CurrentUsage != 0 {
		t.Fatalf("expected weekly budget to start at zero, got %#v", weekly)
	}
}

func TestNewBudgetInheritsClosestShorterUsage(t *testing.T) {
	reconciled, err := reconcileBudgetRequestsForTest(
		[]configstoreTables.TableBudget{
			{
				ID:            "minute-budget",
				MaxLimit:      10,
				ResetDuration: "1m",
				CurrentUsage:  5,
			},
			{
				ID:            "weekly-budget",
				MaxLimit:      100,
				ResetDuration: "1w",
				CurrentUsage:  75,
			},
		},
		[]CreateBudgetRequest{
			{
				ID:            "minute-budget",
				MaxLimit:      10,
				ResetDuration: "1m",
			},
			{
				ID:            "weekly-budget",
				MaxLimit:      100,
				ResetDuration: "1w",
			},
			{
				MaxLimit:      300,
				ResetDuration: "1M",
			},
		},
		false,
	)
	if err != nil {
		t.Fatalf("expected reconcile to succeed: %v", err)
	}
	monthly := reconciled[2]
	if monthly.ResetDuration != "1M" || monthly.CurrentUsage != 75 {
		t.Fatalf("expected monthly budget to inherit closest shorter weekly usage, got %#v", monthly)
	}
}

func TestNewLongerBudgetDoesNotInheritUsageWhenResetRequested(t *testing.T) {
	reconciled, err := reconcileBudgetRequestsForTest(
		[]configstoreTables.TableBudget{
			{
				ID:            "weekly-budget",
				MaxLimit:      100,
				ResetDuration: "1w",
				CurrentUsage:  100,
			},
		},
		[]CreateBudgetRequest{
			{
				ID:            "weekly-budget",
				MaxLimit:      100,
				ResetDuration: "1w",
			},
			{
				MaxLimit:      300,
				ResetDuration: "1M",
			},
		},
		true,
	)
	if err != nil {
		t.Fatalf("expected reconcile to succeed: %v", err)
	}
	monthly := reconciled[1]
	if monthly.ResetDuration != "1M" || monthly.CurrentUsage != 0 {
		t.Fatalf("expected monthly budget to start at zero when reset is requested, got %#v", monthly)
	}
}

func TestRotateVirtualKey_OnlyChangesValueAndReloads(t *testing.T) {
	SetLogger(&mockLogger{})

	active := true
	teamID := "team-1"
	rateLimitID := "rate-limit-1"
	store := &mockRotateConfigStore{
		virtualKeys: map[string]*configstoreTables.TableVirtualKey{
			"vk-1": {
				ID:          "vk-1",
				Name:        "Production",
				Value:       *schemas.NewSecretVar("sk-bf-old"),
				Description: "existing description",
				TeamID:      &teamID,
				RateLimitID: &rateLimitID,
				IsActive:    &active,
				Budgets: []configstoreTables.TableBudget{
					{ID: "budget-1", MaxLimit: 100, CurrentUsage: 42, ResetDuration: "1d"},
				},
				ProviderConfigs: []configstoreTables.TableVirtualKeyProviderConfig{
					{ID: 7, VirtualKeyID: "vk-1", Provider: "openai"},
				},
				MCPConfigs: []configstoreTables.TableVirtualKeyMCPConfig{
					{ID: 9, VirtualKeyID: "vk-1", MCPClientID: 3},
				},
			},
		},
	}
	manager := &mockRotateGovernanceManager{store: store}
	h := &GovernanceHandler{configStore: store, manager: manager, live: livestoretest.WithClientSettings(t, store.clientConfig)}

	ctx := &fasthttp.RequestCtx{}
	ctx.SetUserValue("vk_id", "vk-1")

	h.rotateVirtualKey(ctx)

	if ctx.Response.StatusCode() != 200 {
		t.Fatalf("expected status 200, got %d: %s", ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}
	if len(store.revokedGrants) != 1 || store.revokedGrants[0] != "vk:vk-1" {
		t.Fatalf("expected the rotated key's vk-mode OAuth grants to be revoked, got %v", store.revokedGrants)
	}
	if store.updates != 1 {
		t.Fatalf("expected one update, got %d", store.updates)
	}
	if len(manager.reloadIDs) != 1 || manager.reloadIDs[0] != "vk-1" {
		t.Fatalf("expected reload for vk-1, got %#v", manager.reloadIDs)
	}

	updated := store.virtualKeys["vk-1"]
	if updated.Value.GetValue() == "sk-bf-old" {
		t.Fatal("expected virtual key value to rotate")
	}
	if !strings.HasPrefix(updated.Value.GetValue(), governance.VirtualKeyPrefix) {
		t.Fatalf("expected rotated value to use %q prefix, got %q", governance.VirtualKeyPrefix, updated.Value.GetValue())
	}
	if updated.ID != "vk-1" || updated.Name != "Production" || updated.Description != "existing description" {
		t.Fatalf("rotation changed non-value fields: %#v", updated)
	}
	if updated.TeamID == nil || *updated.TeamID != teamID || updated.RateLimitID == nil || *updated.RateLimitID != rateLimitID || updated.IsActive == nil || !*updated.IsActive {
		t.Fatalf("rotation changed relationship/status fields: %#v", updated)
	}
	if len(updated.Budgets) != 1 || updated.Budgets[0].CurrentUsage != 42 {
		t.Fatalf("rotation changed budgets: %#v", updated.Budgets)
	}
	if len(updated.ProviderConfigs) != 1 || updated.ProviderConfigs[0].ID != 7 {
		t.Fatalf("rotation changed provider configs: %#v", updated.ProviderConfigs)
	}
	if len(updated.MCPConfigs) != 1 || updated.MCPConfigs[0].ID != 9 {
		t.Fatalf("rotation changed MCP configs: %#v", updated.MCPConfigs)
	}

	var resp struct {
		Message    string                            `json:"message"`
		VirtualKey configstoreTables.TableVirtualKey `json:"virtual_key"`
	}
	if err := json.Unmarshal(ctx.Response.Body(), &resp); err != nil {
		t.Fatalf("failed to parse response: %v", err)
	}
	if resp.VirtualKey.Value.GetValue() != updated.Value.GetValue() {
		t.Fatalf("response value = %q, want %q", resp.VirtualKey.Value.GetValue(), updated.Value.GetValue())
	}
}

func TestRotateVirtualKey_CooldownStoresPreviousValue(t *testing.T) {
	SetLogger(&mockLogger{})

	store := &mockRotateConfigStore{
		virtualKeys: map[string]*configstoreTables.TableVirtualKey{
			"vk-1": {
				ID:    "vk-1",
				Name:  "Production",
				Value: *schemas.NewSecretVar("sk-bf-old"),
			},
		},
		clientConfig: configstore.ClientConfig{
			VKRotationCooldown: schemas.Duration(5 * time.Minute),
		},
	}
	manager := &mockRotateGovernanceManager{store: store}
	h := &GovernanceHandler{configStore: store, manager: manager, live: livestoretest.WithClientSettings(t, store.clientConfig)}

	ctx := &fasthttp.RequestCtx{}
	ctx.SetUserValue("vk_id", "vk-1")
	before := time.Now().UTC()

	h.rotateVirtualKey(ctx)

	if ctx.Response.StatusCode() != 200 {
		t.Fatalf("expected status 200, got %d: %s", ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}
	updated := store.virtualKeys["vk-1"]
	if updated.Value.GetValue() == "sk-bf-old" {
		t.Fatal("expected virtual key value to rotate")
	}
	if updated.PreviousValue.GetValue() != "sk-bf-old" {
		t.Fatalf("expected previous value to hold the retired value, got %q", updated.PreviousValue.GetValue())
	}
	if updated.RotatedAt == nil {
		t.Fatal("expected rotated_at to be set")
	}
	if updated.PreviousValueExpiresAt == nil {
		t.Fatal("expected previous_value_expires_at to be set")
	}
	wantExpiry := before.Add(5 * time.Minute)
	if updated.PreviousValueExpiresAt.Before(wantExpiry.Add(-time.Minute)) || updated.PreviousValueExpiresAt.After(wantExpiry.Add(time.Minute)) {
		t.Fatalf("expected expiry near %v, got %v", wantExpiry, updated.PreviousValueExpiresAt)
	}
}

func TestRotateVirtualKey_ZeroCooldownClearsPreviousValue(t *testing.T) {
	SetLogger(&mockLogger{})

	stale := time.Now().UTC().Add(10 * time.Minute)
	rotatedEarlier := time.Now().UTC().Add(-time.Hour)
	store := &mockRotateConfigStore{
		virtualKeys: map[string]*configstoreTables.TableVirtualKey{
			"vk-1": {
				ID:    "vk-1",
				Name:  "Production",
				Value: *schemas.NewSecretVar("sk-bf-old"),
				// In-flight grace state from an earlier rotation performed while
				// a cooldown was configured.
				PreviousValue:          *schemas.NewSecretVar("sk-bf-older"),
				PreviousValueExpiresAt: &stale,
				RotatedAt:              &rotatedEarlier,
			},
		},
		// No cooldown in the client settings: it resolves to 0 (immediate flip).
	}
	manager := &mockRotateGovernanceManager{store: store}
	h := &GovernanceHandler{configStore: store, manager: manager, live: livestoretest.WithClientSettings(t, store.clientConfig)}

	ctx := &fasthttp.RequestCtx{}
	ctx.SetUserValue("vk_id", "vk-1")

	h.rotateVirtualKey(ctx)

	if ctx.Response.StatusCode() != 200 {
		t.Fatalf("expected status 200, got %d: %s", ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}
	updated := store.virtualKeys["vk-1"]
	if updated.PreviousValue.IsSet() {
		t.Fatalf("expected previous value to be cleared at zero cooldown, got %q", updated.PreviousValue.GetValue())
	}
	if updated.PreviousValueExpiresAt != nil {
		t.Fatal("expected previous_value_expires_at to be cleared at zero cooldown")
	}
	if updated.RotatedAt == nil || !updated.RotatedAt.After(rotatedEarlier) {
		t.Fatal("expected rotated_at to advance on rotation")
	}
}

// rotateWithDefaultCooldownStore builds a VK that already carries an in-flight
// grace window, so each default-state test proves rotation both refuses to open
// a new window and revokes the existing one.
func rotateWithDefaultCooldownStore(store *mockRotateConfigStore, t *testing.T) *configstoreTables.TableVirtualKey {
	t.Helper()
	manager := &mockRotateGovernanceManager{store: store}
	h := &GovernanceHandler{configStore: store, manager: manager, live: livestoretest.WithClientSettings(t, store.clientConfig)}

	ctx := &fasthttp.RequestCtx{}
	ctx.SetUserValue("vk_id", "vk-1")
	h.rotateVirtualKey(ctx)

	if ctx.Response.StatusCode() != 200 {
		t.Fatalf("expected status 200, got %d: %s", ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}
	updated := store.virtualKeys["vk-1"]
	if updated.Value.GetValue() == "sk-bf-old" {
		t.Fatal("expected virtual key value to rotate")
	}
	if updated.PreviousValue.IsSet() {
		t.Fatalf("expected no grace value when the cooldown is unset, got %q", updated.PreviousValue.GetValue())
	}
	if updated.PreviousValueHash != "" {
		t.Fatalf("expected the retired hash to be cleared, got %q", updated.PreviousValueHash)
	}
	if updated.PreviousValueExpiresAt != nil {
		t.Fatalf("expected no grace window when the cooldown is unset, got %v", updated.PreviousValueExpiresAt)
	}
	return updated
}

func staleGraceVirtualKeys() map[string]*configstoreTables.TableVirtualKey {
	stale := time.Now().UTC().Add(10 * time.Minute)
	rotatedEarlier := time.Now().UTC().Add(-time.Hour)
	return map[string]*configstoreTables.TableVirtualKey{
		"vk-1": {
			ID:                     "vk-1",
			Name:                   "Production",
			Value:                  *schemas.NewSecretVar("sk-bf-old"),
			PreviousValue:          *schemas.NewSecretVar("sk-bf-older"),
			PreviousValueHash:      "stale-hash",
			PreviousValueExpiresAt: &stale,
			RotatedAt:              &rotatedEarlier,
		},
	}
}

// TestRotateVirtualKey_DefaultUnsetCooldownRevokesImmediately covers the state
// every install starts in: a client config exists but vk_rotation_cooldown was
// never configured. Rotation must take effect immediately - no grace window for
// the value being retired, and any window left over from an earlier rotation is
// revoked on the spot.
func TestRotateVirtualKey_DefaultUnsetCooldownRevokesImmediately(t *testing.T) {
	SetLogger(&mockLogger{})

	store := &mockRotateConfigStore{
		virtualKeys: staleGraceVirtualKeys(),
		// A real config row with other settings populated, but the cooldown
		// left at its zero value - the shape of a config saved by any UI page
		// that does not touch the rotation setting.
		clientConfig: configstore.ClientConfig{LogRetentionDays: 30},
	}
	rotateWithDefaultCooldownStore(store, t)
}

// TestRotateVirtualKey_NoClientConfigRevokesImmediately covers a brand-new
// install, whose client settings set no cooldown at all.
func TestRotateVirtualKey_NoClientConfigRevokesImmediately(t *testing.T) {
	SetLogger(&mockLogger{})

	store := &mockRotateConfigStore{virtualKeys: staleGraceVirtualKeys()}
	rotateWithDefaultCooldownStore(store, t)
}

// TestRotateVirtualKeys_BulkDefaultCooldownRevokesImmediately covers the bulk
// endpoint on the same default state.
func TestRotateVirtualKeys_BulkDefaultCooldownRevokesImmediately(t *testing.T) {
	SetLogger(&mockLogger{})

	store := &mockRotateConfigStore{
		virtualKeys:  staleGraceVirtualKeys(),
		clientConfig: configstore.ClientConfig{LogRetentionDays: 30},
	}
	manager := &mockRotateGovernanceManager{store: store}
	h := &GovernanceHandler{configStore: store, manager: manager, live: livestoretest.WithClientSettings(t, store.clientConfig)}

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetBody([]byte(`{"ids":["vk-1"]}`))
	h.rotateVirtualKeys(ctx)

	if ctx.Response.StatusCode() != 200 {
		t.Fatalf("expected status 200, got %d: %s", ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}
	updated := store.virtualKeys["vk-1"]
	if updated.PreviousValue.IsSet() || updated.PreviousValueExpiresAt != nil {
		t.Fatalf("expected bulk rotation at the default cooldown to revoke immediately, got %#v", updated)
	}
}

func TestRotateVirtualKey_NotFound(t *testing.T) {
	SetLogger(&mockLogger{})

	store := &mockRotateConfigStore{virtualKeys: map[string]*configstoreTables.TableVirtualKey{}}
	manager := &mockRotateGovernanceManager{store: store}
	h := &GovernanceHandler{configStore: store, manager: manager, live: livestoretest.WithClientSettings(t, store.clientConfig)}

	ctx := &fasthttp.RequestCtx{}
	ctx.SetUserValue("vk_id", "missing")

	h.rotateVirtualKey(ctx)

	if ctx.Response.StatusCode() != 404 {
		t.Fatalf("expected status 404, got %d: %s", ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}
	if store.updates != 0 {
		t.Fatalf("expected no updates, got %d", store.updates)
	}
	if len(manager.reloadIDs) != 0 {
		t.Fatalf("expected no reloads, got %#v", manager.reloadIDs)
	}
}

func TestRotateVirtualKey_UpdateFailureDoesNotReload(t *testing.T) {
	SetLogger(&mockLogger{})

	store := &mockRotateConfigStore{
		virtualKeys: map[string]*configstoreTables.TableVirtualKey{
			"vk-1": {ID: "vk-1", Name: "One", Value: *schemas.NewSecretVar("sk-bf-old")},
		},
		updateErr: errors.New("database unavailable"),
	}
	manager := &mockRotateGovernanceManager{store: store}
	h := &GovernanceHandler{configStore: store, manager: manager, live: livestoretest.WithClientSettings(t, store.clientConfig)}

	ctx := &fasthttp.RequestCtx{}
	ctx.SetUserValue("vk_id", "vk-1")

	h.rotateVirtualKey(ctx)

	if ctx.Response.StatusCode() != 500 {
		t.Fatalf("expected status 500, got %d: %s", ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}
	if store.virtualKeys["vk-1"].Value.GetValue() != "sk-bf-old" {
		t.Fatalf("expected value to remain unchanged, got %q", store.virtualKeys["vk-1"].Value.GetValue())
	}
	if len(manager.reloadIDs) != 0 {
		t.Fatalf("expected no reloads, got %#v", manager.reloadIDs)
	}
}

func TestRotateVirtualKey_ReloadFailureStillReturnsNewValue(t *testing.T) {
	SetLogger(&mockLogger{})

	store := &mockRotateConfigStore{
		virtualKeys: map[string]*configstoreTables.TableVirtualKey{
			"vk-1": {ID: "vk-1", Name: "One", Value: *schemas.NewSecretVar("sk-bf-old")},
		},
	}
	manager := &mockRotateGovernanceManager{store: store, reloadErr: errors.New("reload failed")}
	h := &GovernanceHandler{configStore: store, manager: manager, live: livestoretest.WithClientSettings(t, store.clientConfig)}

	ctx := &fasthttp.RequestCtx{}
	ctx.SetUserValue("vk_id", "vk-1")

	h.rotateVirtualKey(ctx)

	if ctx.Response.StatusCode() != 200 {
		t.Fatalf("expected status 200, got %d: %s", ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}
	newValue := store.virtualKeys["vk-1"].Value.GetValue()
	if store.updates != 1 || newValue == "sk-bf-old" {
		t.Fatalf("expected one update to a new value, got %d updates, value %q", store.updates, newValue)
	}
	body := string(ctx.Response.Body())
	if !strings.Contains(body, newValue) {
		t.Fatalf("expected the new value in the response, got %s", body)
	}
	if !strings.Contains(body, "in-memory reload failed") {
		t.Fatalf("expected the reload failure in the message, got %s", body)
	}
	changes, _ := ctx.UserValue(configstore.AuditChangesUserValueKey).([]configstore.AuditChange)
	if len(changes) != 1 || changes[0].EventName != "virtual_key.rotated" {
		t.Fatalf("expected a virtual_key.rotated audit change, got %#v", changes)
	}
}

// TestRotateVirtualKey_ReloadFailureReturnsPlaintext runs the save through the encryption hook, which rewrites the row's value in place.
func TestRotateVirtualKey_ReloadFailureReturnsPlaintext(t *testing.T) {
	SetLogger(&mockLogger{})
	encrypt.Init("rotation-reload-test-encryption-key", &mockLogger{})
	t.Cleanup(func() { encrypt.Init("", &mockLogger{}) })
	store := setupPricingOverrideHandlerStore(t)
	bg := context.Background()
	if err := store.CreateVirtualKey(bg, &configstoreTables.TableVirtualKey{ID: "vk-enc", Name: "enc", Value: *schemas.NewSecretVar("sk-bf-old")}); err != nil {
		t.Fatalf("create virtual key: %v", err)
	}
	scopeID := "vk-enc"
	if err := store.CreateModelConfig(bg, &configstoreTables.TableModelConfig{
		ID: "mc-enc", ModelName: configstoreTables.ModelConfigAllModels, Scope: configstoreTables.ModelConfigScopeVirtualKey, ScopeID: &scopeID,
		Budgets: []configstoreTables.TableBudget{{ID: "budget-enc", MaxLimit: 100, ResetDuration: "1d"}},
	}); err != nil {
		t.Fatalf("create model config: %v", err)
	}
	h := &GovernanceHandler{configStore: store, manager: &mockRotateGovernanceManager{reloadErr: errors.New("reload failed")}, live: livestoretest.Loaded(t)}

	ctx := newTestRequestCtx("")
	ctx.SetUserValue("vk_id", "vk-enc")
	h.rotateVirtualKey(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("expected status 200, got %d: %s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
	stored, err := store.GetVirtualKey(bg, "vk-enc")
	if err != nil {
		t.Fatalf("read virtual key: %v", err)
	}
	if stored.EncryptionStatus != configstoreTables.EncryptionStatusEncrypted {
		t.Fatalf("encryption status = %q, want the row encrypted", stored.EncryptionStatus)
	}
	var resp struct {
		Loaded     *bool `json:"loaded"`
		VirtualKey struct {
			Value   string                          `json:"value"`
			Budgets []configstoreTables.TableBudget `json:"budgets"`
		} `json:"virtual_key"`
	}
	if err := json.Unmarshal(ctx.Response.Body(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.VirtualKey.Value != stored.Value.GetValue() || resp.VirtualKey.Value == "sk-bf-old" || resp.Loaded == nil || *resp.Loaded {
		t.Fatalf("response = %s, want the new plaintext value and loaded false", ctx.Response.Body())
	}
	if len(resp.VirtualKey.Budgets) != 1 || resp.VirtualKey.Budgets[0].ID != "budget-enc" {
		t.Fatalf("response = %s, want the key's model config budget", ctx.Response.Body())
	}
}

func TestRotateVirtualKeys_ReloadFailureCountsAsRotated(t *testing.T) {
	SetLogger(&mockLogger{})

	store := &mockRotateConfigStore{
		virtualKeys: map[string]*configstoreTables.TableVirtualKey{
			"vk-1": {ID: "vk-1", Name: "One", Value: *schemas.NewSecretVar("sk-bf-old")},
		},
	}
	manager := &mockRotateGovernanceManager{store: store, reloadErr: errors.New("reload failed")}
	h := &GovernanceHandler{configStore: store, manager: manager, live: livestoretest.WithClientSettings(t, store.clientConfig)}

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetBody([]byte(`{"ids":["vk-1"]}`))
	h.rotateVirtualKeys(ctx)

	if ctx.Response.StatusCode() != 200 {
		t.Fatalf("expected status 200, got %d: %s", ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}
	var resp struct {
		VirtualKeys []json.RawMessage `json:"virtual_keys"`
		Errors      map[string]string `json:"errors"`
		Loaded      map[string]bool   `json:"loaded"`
	}
	if err := json.Unmarshal(ctx.Response.Body(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if loaded, ok := resp.Loaded["vk-1"]; len(resp.VirtualKeys) != 1 || len(resp.Errors) != 0 || !ok || loaded {
		t.Fatalf("expected vk-1 rotated with loaded false, got %s", string(ctx.Response.Body()))
	}
	changes, _ := ctx.UserValue(configstore.AuditChangesUserValueKey).([]configstore.AuditChange)
	if len(changes) != 1 {
		t.Fatalf("expected one audit change, got %#v", changes)
	}
}

// TestRotateVirtualKeys_ReloadFailureShowsLiveUsage checks that a bulk rotation whose reload fails
// still answers the key's budgets with the usage the governance store counts, not the stored usage.
func TestRotateVirtualKeys_ReloadFailureShowsLiveUsage(t *testing.T) {
	SetLogger(&mockLogger{})

	store := &mockRotateConfigStore{
		virtualKeys: map[string]*configstoreTables.TableVirtualKey{
			"vk-1": {
				ID: "vk-1", Name: "One", Value: *schemas.NewSecretVar("sk-bf-old"),
				Budgets: []configstoreTables.TableBudget{{ID: "budget-1", CurrentUsage: 1}},
			},
		},
	}
	manager := &mockRotateGovernanceManager{store: store, reloadErr: errors.New("reload failed"), liveBudgetUsage: map[string]float64{"budget-1": 7}}
	h := &GovernanceHandler{configStore: store, manager: manager, live: livestoretest.WithClientSettings(t, store.clientConfig)}

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetBody([]byte(`{"ids":["vk-1"]}`))
	h.rotateVirtualKeys(ctx)

	if ctx.Response.StatusCode() != 200 {
		t.Fatalf("expected status 200, got %d: %s", ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}
	var resp struct {
		VirtualKeys []struct {
			Budgets []struct {
				CurrentUsage float64 `json:"current_usage"`
			} `json:"budgets"`
		} `json:"virtual_keys"`
		Loaded map[string]bool `json:"loaded"`
	}
	if err := json.Unmarshal(ctx.Response.Body(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if loaded, ok := resp.Loaded["vk-1"]; !ok || loaded {
		t.Fatalf("expected vk-1 rotated with loaded false, got %s", string(ctx.Response.Body()))
	}
	if len(resp.VirtualKeys) != 1 || len(resp.VirtualKeys[0].Budgets) != 1 || resp.VirtualKeys[0].Budgets[0].CurrentUsage != 7 {
		t.Fatalf("expected the budget to show the live usage 7, got %s", string(ctx.Response.Body()))
	}
}

func TestRotateVirtualKeys_PartialSuccess(t *testing.T) {
	SetLogger(&mockLogger{})

	store := &mockRotateConfigStore{
		virtualKeys: map[string]*configstoreTables.TableVirtualKey{
			"vk-1": {ID: "vk-1", Name: "One", Value: *schemas.NewSecretVar("sk-bf-old-1")},
			"vk-2": {ID: "vk-2", Name: "Two", Value: *schemas.NewSecretVar("sk-bf-old-2")},
		},
	}
	manager := &mockRotateGovernanceManager{store: store}
	h := &GovernanceHandler{configStore: store, manager: manager, live: livestoretest.WithClientSettings(t, store.clientConfig)}

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetBodyString(`{"ids":["vk-1","missing","vk-2","vk-1"]}`)

	h.rotateVirtualKeys(ctx)

	if ctx.Response.StatusCode() != 200 {
		t.Fatalf("expected status 200, got %d: %s", ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}
	if store.updates != 2 {
		t.Fatalf("expected two updates, got %d", store.updates)
	}
	if len(manager.reloadIDs) != 2 || manager.reloadIDs[0] != "vk-1" || manager.reloadIDs[1] != "vk-2" {
		t.Fatalf("expected reloads for vk-1 and vk-2, got %#v", manager.reloadIDs)
	}
	if store.virtualKeys["vk-1"].Value.GetValue() == "sk-bf-old-1" || store.virtualKeys["vk-2"].Value.GetValue() == "sk-bf-old-2" {
		t.Fatalf("expected successful IDs to rotate: %#v", store.virtualKeys)
	}

	var resp struct {
		VirtualKeys []configstoreTables.TableVirtualKey `json:"virtual_keys"`
		Errors      map[string]string                   `json:"errors"`
	}
	if err := json.Unmarshal(ctx.Response.Body(), &resp); err != nil {
		t.Fatalf("failed to parse response: %v", err)
	}
	if len(resp.VirtualKeys) != 2 {
		t.Fatalf("expected two rotated keys in response, got %d", len(resp.VirtualKeys))
	}
	if resp.Errors["missing"] != "virtual key not found" {
		t.Fatalf("expected missing error, got %#v", resp.Errors)
	}
}

func TestRotateVirtualKeys_RejectsInvalidRequests(t *testing.T) {
	SetLogger(&mockLogger{})

	tests := []struct {
		name string
		body string
		want string
	}{
		{name: "invalid JSON", body: `{`, want: "Invalid JSON"},
		{name: "empty IDs", body: `{"ids":[]}`, want: "At least one virtual key ID is required"},
		{name: "blank ID", body: `{"ids":["vk-1"," "]}`, want: "Virtual key ID cannot be empty"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := &mockRotateConfigStore{
				virtualKeys: map[string]*configstoreTables.TableVirtualKey{
					"vk-1": {ID: "vk-1", Name: "One", Value: *schemas.NewSecretVar("sk-bf-old-1")},
				},
			}
			manager := &mockRotateGovernanceManager{store: store}
			h := &GovernanceHandler{configStore: store, manager: manager, live: livestoretest.WithClientSettings(t, store.clientConfig)}

			ctx := &fasthttp.RequestCtx{}
			ctx.Request.SetBodyString(tt.body)

			h.rotateVirtualKeys(ctx)

			if ctx.Response.StatusCode() != 400 {
				t.Fatalf("expected status 400, got %d: %s", ctx.Response.StatusCode(), string(ctx.Response.Body()))
			}
			if store.updates != 0 {
				t.Fatalf("expected no updates, got %d", store.updates)
			}
			if len(manager.reloadIDs) != 0 {
				t.Fatalf("expected no reloads, got %#v", manager.reloadIDs)
			}
			if !strings.Contains(string(ctx.Response.Body()), tt.want) {
				t.Fatalf("expected response to contain %q, got %s", tt.want, string(ctx.Response.Body()))
			}
		})
	}
}

func TestRotateVirtualKeys_TrimsAndDeduplicatesIDs(t *testing.T) {
	SetLogger(&mockLogger{})

	store := &mockRotateConfigStore{
		virtualKeys: map[string]*configstoreTables.TableVirtualKey{
			"vk-1": {ID: "vk-1", Name: "One", Value: *schemas.NewSecretVar("sk-bf-old-1")},
			"vk-2": {ID: "vk-2", Name: "Two", Value: *schemas.NewSecretVar("sk-bf-old-2")},
		},
	}
	manager := &mockRotateGovernanceManager{store: store}
	h := &GovernanceHandler{configStore: store, manager: manager, live: livestoretest.WithClientSettings(t, store.clientConfig)}

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetBodyString(`{"ids":[" vk-1 ","vk-1","vk-2"]}`)

	h.rotateVirtualKeys(ctx)

	if ctx.Response.StatusCode() != 200 {
		t.Fatalf("expected status 200, got %d: %s", ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}
	if store.updates != 2 {
		t.Fatalf("expected two updates, got %d", store.updates)
	}
	if len(manager.reloadIDs) != 2 || manager.reloadIDs[0] != "vk-1" || manager.reloadIDs[1] != "vk-2" {
		t.Fatalf("expected reloads for vk-1 and vk-2, got %#v", manager.reloadIDs)
	}
}

func TestRotateVirtualKeys_AllFailuresReturnsServerError(t *testing.T) {
	SetLogger(&mockLogger{})

	store := &mockRotateConfigStore{virtualKeys: map[string]*configstoreTables.TableVirtualKey{}}
	manager := &mockRotateGovernanceManager{store: store}
	h := &GovernanceHandler{configStore: store, manager: manager, live: livestoretest.WithClientSettings(t, store.clientConfig)}

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetBodyString(`{"ids":["missing-1","missing-2"]}`)

	h.rotateVirtualKeys(ctx)

	if ctx.Response.StatusCode() != 500 {
		t.Fatalf("expected status 500, got %d: %s", ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}
	if store.updates != 0 {
		t.Fatalf("expected no updates, got %d", store.updates)
	}

	var resp struct {
		Message     string                              `json:"message"`
		VirtualKeys []configstoreTables.TableVirtualKey `json:"virtual_keys"`
		Errors      map[string]string                   `json:"errors"`
	}
	if err := json.Unmarshal(ctx.Response.Body(), &resp); err != nil {
		t.Fatalf("failed to parse response: %v", err)
	}
	if resp.Message != "Failed to rotate virtual keys" {
		t.Fatalf("expected failure message, got %q", resp.Message)
	}
	if len(resp.VirtualKeys) != 0 {
		t.Fatalf("expected no rotated keys, got %#v", resp.VirtualKeys)
	}
	if resp.Errors["missing-1"] != "virtual key not found" || resp.Errors["missing-2"] != "virtual key not found" {
		t.Fatalf("expected not found errors, got %#v", resp.Errors)
	}
}

// mockQuotaConfigStore backs the self-service quota endpoint. It returns a VK from
// GetVirtualKeyQuotaByValue (whose direct Budgets/RateLimit are empty post-PR-#3939)
// and serves the VK-scoped model configs that own the governance via the bulk query the
// quota path uses — wildcard ("*") configs are reverse-mapped onto the VK/provider
// configs, and specific-model configs surface as the per-model usage breakdown.
type mockQuotaConfigStore struct {
	configstore.ConfigStore
	vk              *configstoreTables.TableVirtualKey
	vkErr           error
	modelConfigs    []configstoreTables.TableModelConfig
	modelConfigsErr error
	quotaCalls      int
}

func (m *mockQuotaConfigStore) GetVirtualKeyQuotaByValue(_ context.Context, _ string) (*configstoreTables.TableVirtualKey, error) {
	m.quotaCalls++
	if m.vkErr != nil {
		return nil, m.vkErr
	}
	return cloneTestVirtualKey(m.vk), nil
}

func (m *mockQuotaConfigStore) GetModelConfigsByScopeAndScopeIDs(_ context.Context, scope string, scopeIDs []string, _ ...*gorm.DB) ([]configstoreTables.TableModelConfig, error) {
	if m.modelConfigsErr != nil {
		return nil, m.modelConfigsErr
	}
	want := make(map[string]bool, len(scopeIDs))
	for _, id := range scopeIDs {
		want[id] = true
	}
	var out []configstoreTables.TableModelConfig
	for _, mc := range m.modelConfigs {
		if mc.Scope == scope && mc.ScopeID != nil && want[*mc.ScopeID] {
			out = append(out, mc)
		}
	}
	return out, nil
}

// mockQuotaLogManager backs the quota endpoint's actual per-model usage breakdown. It
// embeds the LogManager interface (so the dozens of unused methods are satisfied) and
// overrides only GetModelRankings, recording the filters it was called with so tests can
// assert the per-budget cycle window.
type mockQuotaLogManager struct {
	logging.LogManager
	rankings *logstore.ModelRankingResult
	rankErr  error
	calls    []logstore.SearchFilters
}

func (m *mockQuotaLogManager) GetModelRankings(_ context.Context, filters *logstore.SearchFilters) (*logstore.ModelRankingResult, error) {
	if filters != nil {
		m.calls = append(m.calls, *filters)
	}
	if m.rankErr != nil {
		return nil, m.rankErr
	}
	return m.rankings, nil
}

type quotaResponse struct {
	VirtualKeyName  string                                            `json:"virtual_key_name"`
	IsActive        bool                                              `json:"is_active"`
	Budgets         []quotaBudget                                     `json:"budgets"`
	RateLimit       *configstoreTables.TableRateLimit                 `json:"rate_limit"`
	RateLimits      []SourcedRateLimit                                `json:"rate_limits"`
	RequestLimits   []configstoreTables.TableRateLimit                `json:"request_limits"`
	ProviderConfigs []configstoreTables.TableVirtualKeyProviderConfig `json:"provider_configs"`
	Models          []quotaModelUsage                                 `json:"model_configs"`
}

// TestGetVirtualKeyQuota_HydratesBudgetsFromModelConfigs is the regression test for
// the 1.4.7 bug: after governance moved into VK-scoped model configs, the quota
// endpoint kept reading the now-empty direct VK/provider-config relationships and
// reported no budgets. The handler must hydrate from model configs.
func TestGetVirtualKeyQuota_HydratesBudgetsFromModelConfigs(t *testing.T) {
	SetLogger(&mockLogger{})

	active := true
	tokenMax := int64(1000)
	rlID := "rl-vk"
	modelTokenMax := int64(500)
	modelRLID := "rl-gpt4o"
	// Deterministic cycle start so the per-model usage query window is asserted exactly.
	cycleStart := time.Date(2026, time.January, 2, 15, 4, 5, 0, time.UTC)
	store := &mockQuotaConfigStore{
		vk: &configstoreTables.TableVirtualKey{
			ID:       "vk-1",
			Name:     "Production",
			IsActive: &active,
			// Direct relationships are empty post-migration — governance lives in model configs.
			ProviderConfigs: []configstoreTables.TableVirtualKeyProviderConfig{
				{ID: 7, VirtualKeyID: "vk-1", Provider: "openai"},
			},
		},
		modelConfigs: []configstoreTables.TableModelConfig{
			// VK top-level governance (wildcard, provider == nil).
			{
				ID:        "mc-vk",
				Scope:     configstoreTables.ModelConfigScopeVirtualKey,
				ScopeID:   schemas.Ptr("vk-1"),
				ModelName: configstoreTables.ModelConfigAllModels,
				Budgets: []configstoreTables.TableBudget{
					{ID: "b-vk", MaxLimit: 100, CurrentUsage: 30, ResetDuration: "1d", LastReset: cycleStart},
				},
				RateLimitID: &rlID,
				RateLimit:   &configstoreTables.TableRateLimit{ID: rlID, TokenMaxLimit: &tokenMax, TokenCurrentUsage: 250},
				RequestLimits: []configstoreTables.TableRateLimit{
					{ID: "rule-vk", RequestMaxLimit: schemas.Ptr(int64(60)), RequestResetDuration: schemas.Ptr("1m"), RequestCurrentUsage: 4, Scope: configstoreTables.LimitScopeShared},
					{ID: "rule-vk-mcp", RequestMaxLimit: schemas.Ptr(int64(10)), RequestResetDuration: schemas.Ptr("1h"), Scope: configstoreTables.LimitScopeMCP},
				},
			},
			// Per-provider governance (wildcard, provider == "openai").
			{
				ID:        "mc-openai",
				Scope:     configstoreTables.ModelConfigScopeVirtualKey,
				ScopeID:   schemas.Ptr("vk-1"),
				ModelName: configstoreTables.ModelConfigAllModels,
				Provider:  schemas.Ptr("openai"),
				Budgets: []configstoreTables.TableBudget{
					{ID: "b-openai", MaxLimit: 50, CurrentUsage: 10, ResetDuration: "1d"},
				},
				RequestLimits: []configstoreTables.TableRateLimit{
					{ID: "rule-openai", RequestMaxLimit: schemas.Ptr(int64(30)), RequestResetDuration: schemas.Ptr("1m"), Scope: configstoreTables.LimitScopeShared},
				},
			},
			// Per-model governance (specific model) — surfaces as the per-model usage breakdown.
			{
				ID:        "mc-gpt4o",
				Scope:     configstoreTables.ModelConfigScopeVirtualKey,
				ScopeID:   schemas.Ptr("vk-1"),
				ModelName: "gpt-4o",
				Provider:  schemas.Ptr("openai"),
				Budgets: []configstoreTables.TableBudget{
					{ID: "b-gpt4o", MaxLimit: 25, CurrentUsage: 7, ResetDuration: "1d"},
				},
				RateLimitID: &modelRLID,
				RateLimit:   &configstoreTables.TableRateLimit{ID: modelRLID, TokenMaxLimit: &modelTokenMax, TokenCurrentUsage: 120},
				RequestLimits: []configstoreTables.TableRateLimit{
					{ID: "rule-gpt4o", RequestMaxLimit: schemas.Ptr(int64(20)), RequestResetDuration: schemas.Ptr("1m"), RequestCurrentUsage: 2, Scope: configstoreTables.LimitScopeShared},
				},
			},
		},
	}
	logMgr := &mockQuotaLogManager{
		rankings: &logstore.ModelRankingResult{
			Rankings: []logstore.ModelRankingWithTrend{
				{ModelRankingEntry: logstore.ModelRankingEntry{Model: "gpt-4o", Provider: "openai", TotalRequests: 12, TotalTokens: 3400, TotalCost: 1.25}},
			},
		},
	}
	h := &GovernanceHandler{configStore: store, logManager: logMgr}

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.Set("x-bf-vk", "sk-bf-secret")

	h.getVirtualKeyQuota(ctx)

	if ctx.Response.StatusCode() != 200 {
		t.Fatalf("expected status 200, got %d: %s", ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}
	if store.quotaCalls != 1 {
		t.Fatalf("expected GetVirtualKeyQuotaByValue called once, got %d", store.quotaCalls)
	}

	var resp quotaResponse
	if err := json.Unmarshal(ctx.Response.Body(), &resp); err != nil {
		t.Fatalf("failed to parse response: %v", err)
	}
	if resp.VirtualKeyName != "Production" || !resp.IsActive {
		t.Fatalf("unexpected identity fields: name=%q active=%v", resp.VirtualKeyName, resp.IsActive)
	}
	if len(resp.Budgets) != 1 || resp.Budgets[0].ID != "b-vk" || resp.Budgets[0].CurrentUsage != 30 {
		t.Fatalf("expected hydrated VK budget b-vk (usage 30), got %#v", resp.Budgets)
	}
	if resp.RateLimit == nil || resp.RateLimit.ID != rlID || resp.RateLimit.TokenCurrentUsage != 250 {
		t.Fatalf("expected hydrated VK rate limit %q, got %#v", rlID, resp.RateLimit)
	}
	// rate_limit carries tokens only; the key's request limits (its model config's and its MCP
	// config's) are listed in rate_limits beside it and on their own in request_limits.
	rateLimitIDs := make([]string, 0, len(resp.RateLimits))
	for _, rl := range resp.RateLimits {
		rateLimitIDs = append(rateLimitIDs, rl.ID)
	}
	if !reflect.DeepEqual(rateLimitIDs, []string{rlID, "rule-vk", "rule-vk-mcp"}) {
		t.Fatalf("expected rate_limits [%s rule-vk rule-vk-mcp], got %v", rlID, rateLimitIDs)
	}
	if len(resp.RequestLimits) != 2 || resp.RequestLimits[0].ID != "rule-vk" || resp.RequestLimits[0].RequestCurrentUsage != 4 ||
		resp.RequestLimits[1].ID != "rule-vk-mcp" || resp.RequestLimits[1].Scope != configstoreTables.LimitScopeMCP {
		t.Fatalf("expected request_limits rule-vk (usage 4) and rule-vk-mcp (scope mcp), got %#v", resp.RequestLimits)
	}
	if len(resp.ProviderConfigs) != 1 {
		t.Fatalf("expected one provider config, got %#v", resp.ProviderConfigs)
	}
	pcBudgets := resp.ProviderConfigs[0].Budgets
	if len(pcBudgets) != 1 || pcBudgets[0].ID != "b-openai" || pcBudgets[0].CurrentUsage != 10 {
		t.Fatalf("expected hydrated provider budget b-openai (usage 10), got %#v", pcBudgets)
	}
	if pcRules := resp.ProviderConfigs[0].RequestLimits; len(pcRules) != 1 || pcRules[0].ID != "rule-openai" {
		t.Fatalf("expected hydrated provider request limit rule-openai, got %#v", pcRules)
	}
	// Per-model usage: only the specific-model config (gpt-4o) — wildcard configs feed the
	// VK/provider governance above and must not leak into the per-model list.
	if len(resp.Models) != 1 {
		t.Fatalf("expected one per-model usage entry, got %#v", resp.Models)
	}
	m := resp.Models[0]
	if m.ModelName != "gpt-4o" || m.Provider == nil || *m.Provider != "openai" {
		t.Fatalf("unexpected per-model identity: name=%q provider=%v", m.ModelName, m.Provider)
	}
	if len(m.Budgets) != 1 || m.Budgets[0].ID != "b-gpt4o" || m.Budgets[0].CurrentUsage != 7 {
		t.Fatalf("expected per-model budget b-gpt4o (usage 7), got %#v", m.Budgets)
	}
	if m.RateLimit == nil || m.RateLimit.ID != "rl-gpt4o" || m.RateLimit.TokenCurrentUsage != 120 {
		t.Fatalf("expected per-model rate limit rl-gpt4o (usage 120), got %#v", m.RateLimit)
	}
	if len(m.RequestLimits) != 1 || m.RequestLimits[0].ID != "rule-gpt4o" || m.RequestLimits[0].RequestCurrentUsage != 2 {
		t.Fatalf("expected per-model request limit rule-gpt4o (usage 2), got %#v", m.RequestLimits)
	}

	// Actual per-model spend from logs is now embedded in each budget. The VK has a single
	// budget (b-vk), whose models list breaks down spend over its current cycle.
	bu := resp.Budgets[0]
	if bu.ID != "b-vk" || bu.ResetDuration != "1d" || bu.CurrentUsage != 30 {
		t.Fatalf("unexpected budget envelope: %#v", bu)
	}
	if len(bu.Models) != 1 {
		t.Fatalf("expected one model spend entry, got %#v", bu.Models)
	}
	spend := bu.Models[0]
	if spend.Model != "gpt-4o" || spend.Provider != "openai" || spend.TotalRequests != 12 || spend.TotalTokens != 3400 || spend.TotalCost != 1.25 {
		t.Fatalf("unexpected model spend: %#v", spend)
	}
	// The usage query must be scoped to this VK and windowed to the budget's current cycle.
	if len(logMgr.calls) != 1 {
		t.Fatalf("expected GetModelRankings called once, got %d", len(logMgr.calls))
	}
	call := logMgr.calls[0]
	if len(call.VirtualKeyIDs) != 1 || call.VirtualKeyIDs[0] != "vk-1" {
		t.Fatalf("expected usage query scoped to vk-1, got %#v", call.VirtualKeyIDs)
	}
	if call.StartTime == nil || call.EndTime == nil {
		t.Fatalf("expected usage query to carry a cycle window, got start=%v end=%v", call.StartTime, call.EndTime)
	}
	// The window must start exactly at the budget's last reset and end at/after it.
	if !call.StartTime.Equal(cycleStart) {
		t.Fatalf("expected StartTime=%v (budget last reset), got %v", cycleStart, *call.StartTime)
	}
	if call.EndTime.Before(cycleStart) {
		t.Fatalf("expected EndTime >= StartTime, got start=%v end=%v", *call.StartTime, *call.EndTime)
	}
}

// TestGetVirtualKeyQuota_ExternalResolverReplacesWithAccessProfileBudgets verifies the
// AP-managed-VK path: when a registered ExternalQuotaBudgetResolver returns budgets
// (enterprise access-profile budgets, which carry the real usage), they REPLACE the VK's
// own budget rows in the quota response. Those rows are reset to current_usage=0 at
// adoption and never charged again, so reporting them would be a misleading $0 row.
func TestGetVirtualKeyQuota_ExternalResolverReplacesWithAccessProfileBudgets(t *testing.T) {
	SetLogger(&mockLogger{})

	active := true
	cycleStart := time.Date(2026, time.January, 2, 15, 4, 5, 0, time.UTC)
	store := &mockQuotaConfigStore{
		vk: &configstoreTables.TableVirtualKey{
			ID:       "vk-1",
			Name:     "AP Key",
			IsActive: &active,
		},
		modelConfigs: []configstoreTables.TableModelConfig{
			{
				ID:        "mc-vk",
				Scope:     configstoreTables.ModelConfigScopeVirtualKey,
				ScopeID:   schemas.Ptr("vk-1"),
				ModelName: configstoreTables.ModelConfigAllModels,
				// VK mirror row: zero usage, reset at adoption — must NOT appear in the response.
				Budgets: []configstoreTables.TableBudget{
					{ID: "b-vk", MaxLimit: 100, CurrentUsage: 0, ResetDuration: "1d", LastReset: cycleStart},
				},
			},
		},
	}
	// The AP user's inference is logged under user-1 (virtual_key_id is empty on SSO/AP
	// log rows), so the per-model usage query must be scoped to the user, not the VK.
	logMgr := &mockQuotaLogManager{
		rankings: &logstore.ModelRankingResult{
			Rankings: []logstore.ModelRankingWithTrend{
				{ModelRankingEntry: logstore.ModelRankingEntry{Model: "claude-opus-4-7", Provider: "anthropic", TotalRequests: 2, TotalTokens: 900, TotalCost: 42}},
			},
		},
	}
	h := &GovernanceHandler{
		configStore: store,
		logManager:  logMgr,
		externalQuotaBudgetResolver: func(_ context.Context, vk *configstoreTables.TableVirtualKey) (*ExternalQuotaBudgetResult, error) {
			if vk.ID != "vk-1" {
				return nil, nil
			}
			return &ExternalQuotaBudgetResult{
				// The access-profile budget that holds the real ongoing usage.
				Budgets: []SourcedBudget{
					{TableBudget: configstoreTables.TableBudget{ID: "b-ap", MaxLimit: 500, CurrentUsage: 42, ResetDuration: "1d", LastReset: cycleStart}},
				},
				Managed:     true,
				UsageUserID: "user-1",
			}, nil
		},
	}

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.Set("x-bf-vk", "sk-bf-secret")

	h.getVirtualKeyQuota(ctx)

	if ctx.Response.StatusCode() != 200 {
		t.Fatalf("expected status 200, got %d: %s", ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}
	var resp quotaResponse
	if err := json.Unmarshal(ctx.Response.Body(), &resp); err != nil {
		t.Fatalf("failed to parse response: %v", err)
	}
	// Only the access-profile budget — the VK's own b-vk row is replaced, not appended.
	if len(resp.Budgets) != 1 || resp.Budgets[0].ID != "b-ap" || resp.Budgets[0].CurrentUsage != 42 {
		t.Fatalf("expected only the access-profile budget b-ap (usage 42), got %#v", resp.Budgets)
	}
	// Per-model spend on that budget comes from the user-scoped log query and reconciles
	// with current_usage (both 42).
	if len(resp.Budgets[0].Models) != 1 || resp.Budgets[0].Models[0].Model != "claude-opus-4-7" || resp.Budgets[0].Models[0].TotalCost != 42 {
		t.Fatalf("expected per-model spend from user-scoped logs, got %#v", resp.Budgets[0].Models)
	}
	// The usage query must be scoped to the AP user, NOT the VK (whose logs are empty).
	if len(logMgr.calls) != 1 {
		t.Fatalf("expected GetModelRankings called once, got %d", len(logMgr.calls))
	}
	call := logMgr.calls[0]
	if len(call.UserIDs) != 1 || call.UserIDs[0] != "user-1" {
		t.Fatalf("expected usage query scoped to user-1, got UserIDs=%#v", call.UserIDs)
	}
	if len(call.VirtualKeyIDs) != 0 {
		t.Fatalf("expected no VK scoping on the AP usage query, got %#v", call.VirtualKeyIDs)
	}
}

// TestGetVirtualKeyQuota_ExternalResolverRateLimitOnly verifies a rate-limit-only
// external result (AP has a rate limit but no budget): the AP rate limit REPLACES the
// VK's own rate limit, and the VK's own budget mirror rows are dropped rather than
// reported — an AP-managed VK whose profile has no budget genuinely has no budget, and
// the VK's own rows are untracked $0 mirrors. Pins the empty-budget semantics shared by
// the quota and detail/list paths.
func TestGetVirtualKeyQuota_ExternalResolverRateLimitOnly(t *testing.T) {
	SetLogger(&mockLogger{})

	active := true
	cycleStart := time.Date(2026, time.January, 2, 15, 4, 5, 0, time.UTC)
	tokMax := int64(1000)
	store := &mockQuotaConfigStore{
		vk: &configstoreTables.TableVirtualKey{
			ID:       "vk-1",
			Name:     "AP Key",
			IsActive: &active,
			// Native mirror rate limit — must be replaced by the AP one below.
			RateLimit: &configstoreTables.TableRateLimit{ID: "rl-vk"},
		},
		modelConfigs: []configstoreTables.TableModelConfig{
			{
				ID:        "mc-vk",
				Scope:     configstoreTables.ModelConfigScopeVirtualKey,
				ScopeID:   schemas.Ptr("vk-1"),
				ModelName: configstoreTables.ModelConfigAllModels,
				// VK mirror budget: zero usage — must NOT appear once the VK is AP-managed.
				Budgets: []configstoreTables.TableBudget{
					{ID: "b-vk", MaxLimit: 100, CurrentUsage: 0, ResetDuration: "1d", LastReset: cycleStart},
				},
			},
		},
	}
	h := &GovernanceHandler{
		configStore: store,
		externalQuotaBudgetResolver: func(_ context.Context, vk *configstoreTables.TableVirtualKey) (*ExternalQuotaBudgetResult, error) {
			if vk.ID != "vk-1" {
				return nil, nil
			}
			// AP-managed VK whose profile carries a rate limit but no budget.
			return &ExternalQuotaBudgetResult{
				RateLimit:   &configstoreTables.TableRateLimit{ID: "ap-rl", TokenMaxLimit: &tokMax, TokenCurrentUsage: 250},
				Managed:     true,
				UsageUserID: "user-1",
			}, nil
		},
	}

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.Set("x-bf-vk", "sk-bf-secret")

	h.getVirtualKeyQuota(ctx)

	if ctx.Response.StatusCode() != 200 {
		t.Fatalf("expected status 200, got %d: %s", ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}
	var resp quotaResponse
	if err := json.Unmarshal(ctx.Response.Body(), &resp); err != nil {
		t.Fatalf("failed to parse response: %v", err)
	}
	// No AP budget → no budgets reported (the VK's own b-vk mirror is dropped, not surfaced).
	if len(resp.Budgets) != 0 {
		t.Fatalf("expected no budgets for a rate-limit-only AP-managed VK, got %#v", resp.Budgets)
	}
	// The AP rate limit replaces the VK's own rl-vk.
	if resp.RateLimit == nil || resp.RateLimit.ID != "ap-rl" || resp.RateLimit.TokenCurrentUsage != 250 {
		t.Fatalf("expected the access-profile rate limit ap-rl (usage 250), got %#v", resp.RateLimit)
	}
}

// TestApplyExternalBudgets_RateLimitOnlyDropsNativeBudgets pins the detail/list-path
// twin of the quota semantics: for an AP-managed VK whose external result carries a rate
// limit but no budget, applyExternalBudgets drops the VK's own mirror budgets (rather
// than preserving them) and swaps in the AP rate limit — so getVirtualKey/getVirtualKeys
// agree with getVirtualKeyQuota.
func TestApplyExternalBudgets_RateLimitOnlyDropsNativeBudgets(t *testing.T) {
	SetLogger(&mockLogger{})

	h := &GovernanceHandler{
		externalQuotaBudgetResolver: func(_ context.Context, _ *configstoreTables.TableVirtualKey) (*ExternalQuotaBudgetResult, error) {
			return &ExternalQuotaBudgetResult{
				RateLimit: &configstoreTables.TableRateLimit{ID: "ap-rl"},
				Managed:   true,
			}, nil
		},
	}
	vk := &configstoreTables.TableVirtualKey{
		ID: "vk-1",
		Budgets: []configstoreTables.TableBudget{
			{ID: "b-vk-mirror", MaxLimit: 100, CurrentUsage: 0},
		},
		RateLimit: &configstoreTables.TableRateLimit{ID: "rl-vk-mirror"},
	}

	h.applyExternalBudgets(context.Background(), vk)

	if len(vk.Budgets) != 0 {
		t.Fatalf("expected native mirror budgets dropped for a rate-limit-only AP result, got %#v", vk.Budgets)
	}
	if vk.RateLimit == nil || vk.RateLimit.ID != "ap-rl" {
		t.Fatalf("expected the AP rate limit ap-rl to replace the native rl-vk-mirror, got %#v", vk.RateLimit)
	}
	if !vk.IsAccessProfileManaged {
		t.Fatalf("expected IsAccessProfileManaged=true for an AP-managed VK")
	}
}

// TestApplyExternalBudgets_ManagedWithNoGovernanceFlagsAndClears verifies that a VK the
// resolver reports as managed but whose profile has NO budget and NO rate limit is still
// flagged managed (so the UI locks edits / shows the notice) and has its untracked mirror
// budget and rate-limit rows cleared rather than shown.
func TestApplyExternalBudgets_ManagedWithNoGovernanceFlagsAndClears(t *testing.T) {
	SetLogger(&mockLogger{})

	h := &GovernanceHandler{
		externalQuotaBudgetResolver: func(_ context.Context, _ *configstoreTables.TableVirtualKey) (*ExternalQuotaBudgetResult, error) {
			return &ExternalQuotaBudgetResult{Managed: true}, nil
		},
	}
	vk := &configstoreTables.TableVirtualKey{
		ID:        "vk-1",
		Budgets:   []configstoreTables.TableBudget{{ID: "b-vk-mirror", MaxLimit: 100, CurrentUsage: 0}},
		RateLimit: &configstoreTables.TableRateLimit{ID: "rl-vk-mirror"},
	}

	h.applyExternalBudgets(context.Background(), vk)

	if !vk.IsAccessProfileManaged {
		t.Fatalf("expected IsAccessProfileManaged=true")
	}
	if len(vk.Budgets) != 0 {
		t.Fatalf("expected mirror budgets cleared for a managed VK with no AP budget, got %#v", vk.Budgets)
	}
	if vk.RateLimit != nil {
		t.Fatalf("expected mirror rate limit cleared for a managed VK with no AP rate limit, got %#v", vk.RateLimit)
	}
}

// TestExternalResolverRequestLimits_ShownOnVKReadAndQuota verifies that request limits an
// external resolver reports for a managed key replace the key's own mirror rules on both the
// VK read path (applyExternalBudgets, behind getVirtualKey/getVirtualKeys) and the quota
// endpoint, with scope and live usage kept.
func TestExternalResolverRequestLimits_ShownOnVKReadAndQuota(t *testing.T) {
	SetLogger(&mockLogger{})

	reqMax := int64(10)
	apRules := []configstoreTables.TableRateLimit{
		{ID: "ap-rule", RequestMaxLimit: &reqMax, RequestCurrentUsage: 3, Scope: configstoreTables.LimitScopeShared},
		{ID: "ap-rule-mcp", RequestMaxLimit: &reqMax, RequestCurrentUsage: 1, Scope: configstoreTables.LimitScopeMCP},
	}
	active := true
	store := &mockQuotaConfigStore{
		vk: &configstoreTables.TableVirtualKey{ID: "vk-1", Name: "AP Key", IsActive: &active},
	}
	h := &GovernanceHandler{
		configStore: store,
		externalQuotaBudgetResolver: func(_ context.Context, _ *configstoreTables.TableVirtualKey) (*ExternalQuotaBudgetResult, error) {
			return &ExternalQuotaBudgetResult{RequestLimits: apRules, Managed: true}, nil
		},
	}
	assertRules := func(where string, got []configstoreTables.TableRateLimit) {
		t.Helper()
		if len(got) != 2 || got[0].ID != "ap-rule" || got[0].RequestCurrentUsage != 3 ||
			got[1].ID != "ap-rule-mcp" || got[1].Scope != configstoreTables.LimitScopeMCP {
			t.Fatalf("%s: expected request_limits ap-rule (usage 3) and ap-rule-mcp (scope mcp), got %#v", where, got)
		}
	}

	vk := &configstoreTables.TableVirtualKey{
		ID:            "vk-1",
		RequestLimits: []configstoreTables.TableRateLimit{{ID: "rule-vk-mirror", RequestMaxLimit: &reqMax}},
	}
	h.applyExternalBudgets(context.Background(), vk)
	assertRules("vk read", vk.RequestLimits)

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.Set("x-bf-vk", "sk-bf-secret")
	h.getVirtualKeyQuota(ctx)
	if ctx.Response.StatusCode() != 200 {
		t.Fatalf("expected status 200, got %d: %s", ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}
	var resp quotaResponse
	if err := json.Unmarshal(ctx.Response.Body(), &resp); err != nil {
		t.Fatalf("failed to parse response: %v", err)
	}
	assertRules("quota", resp.RequestLimits)
}

// TestGetVirtualKeyQuota_ExternalResolverErrorFailsClosed verifies the endpoint returns
// 500 (not a partial response) when the registered resolver errors — usage must not be
// silently under-reported.
func TestGetVirtualKeyQuota_ExternalResolverErrorFailsClosed(t *testing.T) {
	SetLogger(&mockLogger{})

	active := true
	store := &mockQuotaConfigStore{
		vk: &configstoreTables.TableVirtualKey{ID: "vk-1", Name: "AP Key", IsActive: &active},
	}
	h := &GovernanceHandler{
		configStore: store,
		externalQuotaBudgetResolver: func(_ context.Context, _ *configstoreTables.TableVirtualKey) (*ExternalQuotaBudgetResult, error) {
			return nil, errors.New("boom")
		},
	}

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.Set("x-bf-vk", "sk-bf-secret")

	h.getVirtualKeyQuota(ctx)

	if ctx.Response.StatusCode() != 500 {
		t.Fatalf("expected status 500 on resolver error, got %d: %s", ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}
}

// TestGetVirtualKeyQuota_NoGovernanceReturnsEmpty verifies that a VK without any
// VK-scoped model configs reports empty governance (not a stale direct-relationship
// read) and still returns 200 with identity fields.
func TestGetVirtualKeyQuota_NoGovernanceReturnsEmpty(t *testing.T) {
	SetLogger(&mockLogger{})

	active := true
	store := &mockQuotaConfigStore{
		vk: &configstoreTables.TableVirtualKey{
			ID:       "vk-2",
			Name:     "NoGov",
			IsActive: &active,
			ProviderConfigs: []configstoreTables.TableVirtualKeyProviderConfig{
				{ID: 1, VirtualKeyID: "vk-2", Provider: "openai"},
			},
		},
		// No model configs → nothing to hydrate.
	}
	h := &GovernanceHandler{configStore: store}

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.Set("x-bf-vk", "sk-bf-secret")

	h.getVirtualKeyQuota(ctx)

	if ctx.Response.StatusCode() != 200 {
		t.Fatalf("expected status 200, got %d: %s", ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}
	var resp quotaResponse
	if err := json.Unmarshal(ctx.Response.Body(), &resp); err != nil {
		t.Fatalf("failed to parse response: %v", err)
	}
	if resp.VirtualKeyName != "NoGov" || !resp.IsActive {
		t.Fatalf("unexpected identity fields: name=%q active=%v", resp.VirtualKeyName, resp.IsActive)
	}
	if len(resp.Budgets) != 0 {
		t.Fatalf("expected no budgets, got %#v", resp.Budgets)
	}
	if resp.RateLimit != nil {
		t.Fatalf("expected no rate limit, got %#v", resp.RateLimit)
	}
	if len(resp.ProviderConfigs) != 1 || len(resp.ProviderConfigs[0].Budgets) != 0 {
		t.Fatalf("expected provider config with no budgets, got %#v", resp.ProviderConfigs)
	}
	if resp.RateLimits == nil {
		t.Fatalf("expected rate_limits to serialize as [], got a nil slice (renders as null)")
	}
	if len(resp.RateLimits) != 0 {
		t.Fatalf("expected no rate limits, got %#v", resp.RateLimits)
	}
	if !bytes.Contains(ctx.Response.Body(), []byte(`"rate_limits":[]`)) {
		t.Fatalf("expected raw response to contain \"rate_limits\":[], got %s", string(ctx.Response.Body()))
	}
	if !bytes.Contains(ctx.Response.Body(), []byte(`"request_limits":[]`)) {
		t.Fatalf("expected raw response to contain \"request_limits\":[], got %s", string(ctx.Response.Body()))
	}
}

func TestGetVirtualKeyQuota_MissingHeaderReturns401(t *testing.T) {
	SetLogger(&mockLogger{})

	store := &mockQuotaConfigStore{}
	h := &GovernanceHandler{configStore: store}

	ctx := &fasthttp.RequestCtx{}
	h.getVirtualKeyQuota(ctx)

	if ctx.Response.StatusCode() != 401 {
		t.Fatalf("expected status 401, got %d: %s", ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}
	if !strings.Contains(string(ctx.Response.Body()), "api-key header") {
		t.Fatalf("expected missing VK message to include api-key header, got %s", string(ctx.Response.Body()))
	}
	if store.quotaCalls != 0 {
		t.Fatalf("expected store not queried without a VK, got %d calls", store.quotaCalls)
	}
}

func TestGetVirtualKeyQuota_NotFoundReturns401(t *testing.T) {
	SetLogger(&mockLogger{})

	store := &mockQuotaConfigStore{vkErr: configstore.ErrNotFound}
	h := &GovernanceHandler{configStore: store}

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.Set("x-bf-vk", "sk-bf-unknown")

	h.getVirtualKeyQuota(ctx)

	if ctx.Response.StatusCode() != 401 {
		t.Fatalf("expected status 401, got %d: %s", ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}
	if store.quotaCalls != 1 {
		t.Fatalf("expected one lookup attempt, got %d", store.quotaCalls)
	}
}

// TestGetVirtualKeyQuota_ModelConfigLoadErrorFailsClosed verifies the endpoint returns 500
// (not a 200 with silently-empty governance) when the model-config lookup fails. Failing
// open here would leave vk.Budgets un-hydrated and report "budgets": [], hiding configured
// limits from a client that reads len(budgets)==0 as "no limits".
func TestGetVirtualKeyQuota_ModelConfigLoadErrorFailsClosed(t *testing.T) {
	SetLogger(&mockLogger{})

	active := true
	store := &mockQuotaConfigStore{
		vk:              &configstoreTables.TableVirtualKey{ID: "vk-1", Name: "Prod", IsActive: &active},
		modelConfigsErr: errors.New("db down"),
	}
	h := &GovernanceHandler{configStore: store}

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.Set("x-bf-vk", "sk-bf-secret")

	h.getVirtualKeyQuota(ctx)

	if ctx.Response.StatusCode() != 500 {
		t.Fatalf("expected status 500 on model-config load error, got %d: %s", ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}
}

// TestGetVirtualKeyQuota_RankingsErrorFailsClosed verifies that a log-store failure fails
// closed (500) rather than returning per_model_usage: [], which is indistinguishable from a
// legitimately empty breakdown (logging disabled).
func TestGetVirtualKeyQuota_RankingsErrorFailsClosed(t *testing.T) {
	SetLogger(&mockLogger{})

	active := true
	store := &mockQuotaConfigStore{
		vk: &configstoreTables.TableVirtualKey{
			ID:       "vk-1",
			Name:     "Prod",
			IsActive: &active,
		},
		modelConfigs: []configstoreTables.TableModelConfig{
			{
				ID:        "mc-vk",
				Scope:     configstoreTables.ModelConfigScopeVirtualKey,
				ScopeID:   schemas.Ptr("vk-1"),
				ModelName: configstoreTables.ModelConfigAllModels,
				Budgets: []configstoreTables.TableBudget{
					{ID: "b-vk", MaxLimit: 100, CurrentUsage: 30, ResetDuration: "1d"},
				},
			},
		},
	}
	logMgr := &mockQuotaLogManager{rankErr: errors.New("log store down")}
	h := &GovernanceHandler{configStore: store, logManager: logMgr}

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.Set("x-bf-vk", "sk-bf-secret")

	h.getVirtualKeyQuota(ctx)

	if ctx.Response.StatusCode() != 500 {
		t.Fatalf("expected status 500 on rankings load error, got %d: %s", ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}
}

// TestGetVirtualKeyQuota_EndToEndWithRealStore exercises the full round-trip against
// a real (SQLite) config store: create a VK, write its top-level and per-provider
// governance as VK-scoped wildcard model configs (the same shape the create path
// produces via syncVKGovernanceToModelConfigs), then hit the quota endpoint and
// assert the budget values come back correct. This is the integration counterpart to
// the mocked tests above — it fails against the unpatched handler because
// GetVirtualKeyQuotaByValue reads the VK's now-empty direct Budgets relationship.
func TestGetVirtualKeyQuota_EndToEndWithRealStore(t *testing.T) {
	SetLogger(&mockLogger{})
	ctx := context.Background()
	// Deterministic cycle start so the per-model usage query window can be asserted exactly.
	cycleStart := time.Date(2026, time.January, 2, 15, 4, 5, 0, time.UTC)

	store, err := configstore.NewConfigStore(ctx, &configstore.Config{
		Enabled: true,
		Type:    configstore.ConfigStoreTypeSQLite,
		Config:  &configstore.SQLiteConfig{Path: filepath.Join(t.TempDir(), "quota_e2e.db")},
	}, &mockLogger{})
	if err != nil {
		t.Fatalf("failed to create config store: %v", err)
	}

	const vkID = "vk-e2e"
	active := true
	vk := &configstoreTables.TableVirtualKey{
		ID:       vkID,
		Name:     "Prod",
		Value:    *schemas.NewSecretVar("sk-bf-e2e-secret"),
		IsActive: &active,
		ProviderConfigs: []configstoreTables.TableVirtualKeyProviderConfig{
			{VirtualKeyID: vkID, Provider: "openai", AllowAllKeys: true, AllowedModels: schemas.WhiteList{"*"}},
		},
	}
	if err := store.CreateVirtualKey(ctx, vk); err != nil {
		t.Fatalf("failed to create VK: %v", err)
	}

	scopeID := vkID
	// VK top-level governance: (scope=virtual_key, model_name='*', provider=nil).
	vkMC := &configstoreTables.TableModelConfig{
		ID:        "mc-vk-e2e",
		ModelName: configstoreTables.ModelConfigAllModels,
		Scope:     configstoreTables.ModelConfigScopeVirtualKey,
		ScopeID:   &scopeID,
		Budgets: []configstoreTables.TableBudget{
			// CreatedAt precedes LastReset (the steady-state: budget has existed for
			// several cycles), so the window clamp keeps LastReset as the query start.
			{ID: "b-vk-e2e", MaxLimit: 100, CurrentUsage: 30, ResetDuration: "1d", LastReset: cycleStart, CreatedAt: cycleStart.Add(-24 * time.Hour)},
		},
	}
	if err := store.CreateModelConfig(ctx, vkMC); err != nil {
		t.Fatalf("failed to create VK-scoped model config: %v", err)
	}
	// Per-provider governance for openai: (scope=virtual_key, model_name='*', provider='openai').
	openai := "openai"
	provMC := &configstoreTables.TableModelConfig{
		ID:        "mc-openai-e2e",
		ModelName: configstoreTables.ModelConfigAllModels,
		Scope:     configstoreTables.ModelConfigScopeVirtualKey,
		ScopeID:   &scopeID,
		Provider:  &openai,
		Budgets: []configstoreTables.TableBudget{
			{ID: "b-openai-e2e", MaxLimit: 50, CurrentUsage: 10, ResetDuration: "1d"},
		},
	}
	if err := store.CreateModelConfig(ctx, provMC); err != nil {
		t.Fatalf("failed to create provider-scoped model config: %v", err)
	}
	// Per-model governance: (scope=virtual_key, model_name='gpt-4o', provider='openai').
	modelMC := &configstoreTables.TableModelConfig{
		ID:        "mc-gpt4o-e2e",
		ModelName: "gpt-4o",
		Scope:     configstoreTables.ModelConfigScopeVirtualKey,
		ScopeID:   &scopeID,
		Provider:  &openai,
		Budgets: []configstoreTables.TableBudget{
			{ID: "b-gpt4o-e2e", MaxLimit: 25, CurrentUsage: 7, ResetDuration: "1d"},
		},
	}
	if err := store.CreateModelConfig(ctx, modelMC); err != nil {
		t.Fatalf("failed to create model-scoped model config: %v", err)
	}

	// Exercise the log-manager path so per_model_usage and the cycle window are covered
	// against the real store (mirrors the mocked unit test).
	logMgr := &mockQuotaLogManager{
		rankings: &logstore.ModelRankingResult{
			Rankings: []logstore.ModelRankingWithTrend{
				{ModelRankingEntry: logstore.ModelRankingEntry{Model: "gpt-4o", Provider: "openai", TotalRequests: 3, TotalTokens: 900, TotalCost: 0.42}},
			},
		},
	}
	h := &GovernanceHandler{configStore: store, logManager: logMgr}

	// The real store query uses the RequestCtx as a context.Context (Done/Err), which
	// nil-derefs on a non-Init'd RequestCtx — so initialize it like a live request.
	var req fasthttp.Request
	req.Header.Set("x-bf-vk", "sk-bf-e2e-secret")
	reqCtx := &fasthttp.RequestCtx{}
	reqCtx.Init(&req, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 12345}, nil)
	h.getVirtualKeyQuota(reqCtx)

	if reqCtx.Response.StatusCode() != 200 {
		t.Fatalf("expected status 200, got %d: %s", reqCtx.Response.StatusCode(), string(reqCtx.Response.Body()))
	}

	var resp quotaResponse
	if err := json.Unmarshal(reqCtx.Response.Body(), &resp); err != nil {
		t.Fatalf("failed to parse response: %v", err)
	}
	if resp.VirtualKeyName != "Prod" || !resp.IsActive {
		t.Fatalf("unexpected identity fields: name=%q active=%v", resp.VirtualKeyName, resp.IsActive)
	}
	if len(resp.Budgets) != 1 {
		t.Fatalf("expected one VK budget, got %#v", resp.Budgets)
	}
	if b := resp.Budgets[0]; b.ID != "b-vk-e2e" || b.MaxLimit != 100 || b.CurrentUsage != 30 || b.ResetDuration != "1d" {
		t.Fatalf("unexpected VK budget values: %#v", b)
	}
	if len(resp.ProviderConfigs) != 1 {
		t.Fatalf("expected one provider config, got %#v", resp.ProviderConfigs)
	}
	pcBudgets := resp.ProviderConfigs[0].Budgets
	if len(pcBudgets) != 1 {
		t.Fatalf("expected one provider budget, got %#v", pcBudgets)
	}
	if b := pcBudgets[0]; b.ID != "b-openai-e2e" || b.MaxLimit != 50 || b.CurrentUsage != 10 {
		t.Fatalf("unexpected provider budget values: %#v", b)
	}
	// Per-model usage: only the specific-model config (gpt-4o), not the wildcard configs.
	if len(resp.Models) != 1 {
		t.Fatalf("expected one per-model usage entry, got %#v", resp.Models)
	}
	m := resp.Models[0]
	if m.ModelName != "gpt-4o" || m.Provider == nil || *m.Provider != "openai" {
		t.Fatalf("unexpected per-model identity: name=%q provider=%v", m.ModelName, m.Provider)
	}
	if len(m.Budgets) != 1 {
		t.Fatalf("expected one per-model budget, got %#v", m.Budgets)
	}
	if b := m.Budgets[0]; b.ID != "b-gpt4o-e2e" || b.MaxLimit != 25 || b.CurrentUsage != 7 {
		t.Fatalf("unexpected per-model budget values: %#v", b)
	}
	// per_model_usage: the VK budget carries the actual per-model spend from the log manager.
	if len(resp.Budgets[0].Models) != 1 {
		t.Fatalf("expected one per_model_usage entry on the VK budget, got %#v", resp.Budgets[0].Models)
	}
	if s := resp.Budgets[0].Models[0]; s.Model != "gpt-4o" || s.Provider != "openai" || s.TotalRequests != 3 || s.TotalTokens != 900 || s.TotalCost != 0.42 {
		t.Fatalf("unexpected per_model_usage spend: %#v", s)
	}
	// The usage query must be scoped to this VK and windowed at the budget's last
	// reset (the budget predates LastReset, so the creation-time clamp is a no-op here).
	if len(logMgr.calls) != 1 {
		t.Fatalf("expected GetModelRankings called once, got %d", len(logMgr.calls))
	}
	call := logMgr.calls[0]
	if len(call.VirtualKeyIDs) != 1 || call.VirtualKeyIDs[0] != vkID {
		t.Fatalf("expected usage query scoped to %q, got %#v", vkID, call.VirtualKeyIDs)
	}
	if call.StartTime == nil || !call.StartTime.Equal(cycleStart) {
		t.Fatalf("expected StartTime=%v (budget last reset), got %v", cycleStart, call.StartTime)
	}
	if call.EndTime == nil || call.EndTime.Before(cycleStart) {
		t.Fatalf("expected EndTime >= StartTime, got %v", call.EndTime)
	}
}

// newQuotaGraceTestStore creates a real SQLite-backed store holding one VK whose
// value was rotated from sk-bf-grace-old to sk-bf-grace-new with the given
// grace-window expiry.
func newQuotaGraceTestStore(t *testing.T, expiresAt time.Time) configstore.ConfigStore {
	t.Helper()
	ctx := context.Background()
	store, err := configstore.NewConfigStore(ctx, &configstore.Config{
		Enabled: true,
		Type:    configstore.ConfigStoreTypeSQLite,
		Config:  &configstore.SQLiteConfig{Path: filepath.Join(t.TempDir(), "quota_grace.db")},
	}, &mockLogger{})
	if err != nil {
		t.Fatalf("failed to create config store: %v", err)
	}

	active := true
	vk := &configstoreTables.TableVirtualKey{
		ID:       "vk-grace",
		Name:     "GraceProd",
		Value:    *schemas.NewSecretVar("sk-bf-grace-old"),
		IsActive: &active,
	}
	if err := store.CreateVirtualKey(ctx, vk); err != nil {
		t.Fatalf("failed to create VK: %v", err)
	}

	now := time.Now().UTC()
	vk.Value = *schemas.NewSecretVar("sk-bf-grace-new")
	vk.PreviousValue = *schemas.NewSecretVar("sk-bf-grace-old")
	vk.PreviousValueExpiresAt = &expiresAt
	vk.RotatedAt = &now
	if err := store.UpdateVirtualKey(ctx, vk); err != nil {
		t.Fatalf("failed to rotate VK: %v", err)
	}
	return store
}

// TestGetVirtualKeyQuota_GraceValueWithRealStore verifies the quota endpoint
// honors a rotated-out value that is still inside its rotation grace window,
// matching the in-memory governance store's grace-period authentication.
func TestGetVirtualKeyQuota_GraceValueWithRealStore(t *testing.T) {
	SetLogger(&mockLogger{})
	store := newQuotaGraceTestStore(t, time.Now().UTC().Add(5*time.Minute))
	h := &GovernanceHandler{configStore: store}

	var req fasthttp.Request
	req.Header.Set("x-bf-vk", "sk-bf-grace-old")
	reqCtx := &fasthttp.RequestCtx{}
	reqCtx.Init(&req, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 12345}, nil)
	h.getVirtualKeyQuota(reqCtx)

	if reqCtx.Response.StatusCode() != 200 {
		t.Fatalf("expected status 200 for in-window grace value, got %d: %s", reqCtx.Response.StatusCode(), string(reqCtx.Response.Body()))
	}
	var resp quotaResponse
	if err := json.Unmarshal(reqCtx.Response.Body(), &resp); err != nil {
		t.Fatalf("failed to parse response: %v", err)
	}
	if resp.VirtualKeyName != "GraceProd" || !resp.IsActive {
		t.Fatalf("unexpected identity fields: name=%q active=%v", resp.VirtualKeyName, resp.IsActive)
	}
}

// TestGetVirtualKeyQuota_ExpiredGraceValueUnauthorized verifies the quota
// endpoint rejects a rotated-out value once its grace window has closed.
func TestGetVirtualKeyQuota_ExpiredGraceValueUnauthorized(t *testing.T) {
	SetLogger(&mockLogger{})
	store := newQuotaGraceTestStore(t, time.Now().UTC().Add(-time.Minute))
	h := &GovernanceHandler{configStore: store}

	var req fasthttp.Request
	req.Header.Set("x-bf-vk", "sk-bf-grace-old")
	reqCtx := &fasthttp.RequestCtx{}
	reqCtx.Init(&req, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 12345}, nil)
	h.getVirtualKeyQuota(reqCtx)

	if reqCtx.Response.StatusCode() != 401 {
		t.Fatalf("expected status 401 for expired grace value, got %d: %s", reqCtx.Response.StatusCode(), string(reqCtx.Response.Body()))
	}
}

// TestGetVirtualKeyQuota_ExpiredVirtualKeyRejected verifies the quota endpoint
// refuses a virtual key past its expires_at. The VK value is the only credential
// on this route, so an expired key must stop reading its own governance data the
// same way it stops being able to make inference requests.
func TestGetVirtualKeyQuota_ExpiredVirtualKeyRejected(t *testing.T) {
	SetLogger(&mockLogger{})

	active := true
	expired := time.Now().UTC().Add(-time.Hour)
	store := &mockQuotaConfigStore{
		vk: &configstoreTables.TableVirtualKey{
			ID:        "vk-expired",
			Name:      "Expired",
			IsActive:  &active,
			ExpiresAt: &expired,
		},
	}
	h := &GovernanceHandler{configStore: store}

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.Set("x-bf-vk", "sk-bf-expired")
	h.getVirtualKeyQuota(ctx)

	if ctx.Response.StatusCode() != 403 {
		t.Fatalf("expected status 403 for an expired VK, got %d: %s", ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}
	if !strings.Contains(string(ctx.Response.Body()), "Virtual key has expired") {
		t.Fatalf("expected the expiry reason in the body, got %s", string(ctx.Response.Body()))
	}
}

// TestGetVirtualKeyQuota_UnexpiredVirtualKeyAllowed guards the boundary: a VK
// whose expiry is still in the future keeps working.
func TestGetVirtualKeyQuota_UnexpiredVirtualKeyAllowed(t *testing.T) {
	SetLogger(&mockLogger{})

	active := true
	future := time.Now().UTC().Add(time.Hour)
	store := &mockQuotaConfigStore{
		vk: &configstoreTables.TableVirtualKey{
			ID:        "vk-unexpired",
			Name:      "Unexpired",
			IsActive:  &active,
			ExpiresAt: &future,
		},
	}
	h := &GovernanceHandler{configStore: store}

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.Set("x-bf-vk", "sk-bf-unexpired")
	h.getVirtualKeyQuota(ctx)

	if ctx.Response.StatusCode() != 200 {
		t.Fatalf("expected status 200 for an unexpired VK, got %d: %s", ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}
}

// TestGetVirtualKeyQuota_InactiveVirtualKeyStillReadsQuota pins the deliberate
// asymmetry with expiry: an inactive key still gets its quota, because the
// response carries is_active so a dashboard can explain the state. Expiry is
// rejected instead because there is nothing left to act on.
func TestGetVirtualKeyQuota_InactiveVirtualKeyStillReadsQuota(t *testing.T) {
	SetLogger(&mockLogger{})

	inactive := false
	store := &mockQuotaConfigStore{
		vk: &configstoreTables.TableVirtualKey{
			ID:       "vk-inactive",
			Name:     "Inactive",
			IsActive: &inactive,
		},
	}
	h := &GovernanceHandler{configStore: store}

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.Set("x-bf-vk", "sk-bf-inactive")
	h.getVirtualKeyQuota(ctx)

	if ctx.Response.StatusCode() != 200 {
		t.Fatalf("expected status 200 for an inactive VK, got %d: %s", ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}
	var resp quotaResponse
	if err := json.Unmarshal(ctx.Response.Body(), &resp); err != nil {
		t.Fatalf("failed to parse response: %v", err)
	}
	if resp.IsActive {
		t.Fatalf("expected is_active false, got %#v", resp)
	}
}

// TestGetVirtualKeyQuota_WindowClampedToBudgetCreation verifies that when a budget's
// LastReset is backdated to a calendar period start that predates the budget's
// creation (e.g. a "1d" budget created mid-day with LastReset at midnight), the
// per_model_usage query window starts at CreatedAt rather than LastReset — so the
// breakdown does not report spend that occurred before the budget existed and stays
// consistent with current_usage (which only accrues from creation).
func TestGetVirtualKeyQuota_WindowClampedToBudgetCreation(t *testing.T) {
	SetLogger(&mockLogger{})
	ctx := context.Background()
	periodStart := time.Date(2026, time.June, 24, 0, 0, 0, 0, time.UTC)  // backdated "1d" boundary (midnight)
	createdAt := time.Date(2026, time.June, 24, 11, 56, 42, 0, time.UTC) // budget created mid-day

	store, err := configstore.NewConfigStore(ctx, &configstore.Config{
		Enabled: true,
		Type:    configstore.ConfigStoreTypeSQLite,
		Config:  &configstore.SQLiteConfig{Path: filepath.Join(t.TempDir(), "quota_clamp.db")},
	}, &mockLogger{})
	if err != nil {
		t.Fatalf("failed to create config store: %v", err)
	}

	const vkID = "vk-clamp"
	active := true
	vk := &configstoreTables.TableVirtualKey{
		ID:       vkID,
		Name:     "Clamp",
		Value:    *schemas.NewSecretVar("sk-bf-clamp-secret"),
		IsActive: &active,
	}
	if err := store.CreateVirtualKey(ctx, vk); err != nil {
		t.Fatalf("failed to create VK: %v", err)
	}

	scopeID := vkID
	vkMC := &configstoreTables.TableModelConfig{
		ID:        "mc-clamp",
		ModelName: configstoreTables.ModelConfigAllModels,
		Scope:     configstoreTables.ModelConfigScopeVirtualKey,
		ScopeID:   &scopeID,
		Budgets: []configstoreTables.TableBudget{
			{ID: "b-clamp", MaxLimit: 6, CurrentUsage: 0, ResetDuration: "1d", LastReset: periodStart, CreatedAt: createdAt},
		},
	}
	if err := store.CreateModelConfig(ctx, vkMC); err != nil {
		t.Fatalf("failed to create model config: %v", err)
	}

	logMgr := &mockQuotaLogManager{rankings: &logstore.ModelRankingResult{}}
	h := &GovernanceHandler{configStore: store, logManager: logMgr}

	var req fasthttp.Request
	req.Header.Set("x-bf-vk", "sk-bf-clamp-secret")
	reqCtx := &fasthttp.RequestCtx{}
	reqCtx.Init(&req, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 12345}, nil)
	h.getVirtualKeyQuota(reqCtx)

	if reqCtx.Response.StatusCode() != 200 {
		t.Fatalf("expected status 200, got %d: %s", reqCtx.Response.StatusCode(), string(reqCtx.Response.Body()))
	}
	if len(logMgr.calls) != 1 {
		t.Fatalf("expected GetModelRankings called once, got %d", len(logMgr.calls))
	}
	call := logMgr.calls[0]
	if call.StartTime == nil || !call.StartTime.Equal(createdAt) {
		t.Fatalf("expected StartTime=%v (budget creation, clamped above backdated last reset), got %v", createdAt, call.StartTime)
	}
}

// TestGetVirtualKeys_PaginatedEndpoint_ResponseShape verifies the JSON response
// from the paginated virtual keys endpoint contains all expected fields.
func TestGetVirtualKeys_PaginatedEndpoint_ResponseShape(t *testing.T) {
	SetLogger(&mockLogger{})

	h := &GovernanceHandler{
		configStore: &mockConfigStoreForVK{},
		manager:     &mockGovernanceManagerForVK{},
	}

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod("GET")
	ctx.Request.SetRequestURI("/api/governance/virtual-keys?limit=10&offset=0")

	h.getVirtualKeys(ctx)

	if ctx.Response.StatusCode() != 200 {
		t.Fatalf("expected status 200, got %d: %s", ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}

	var resp map[string]interface{}
	if err := json.Unmarshal(ctx.Response.Body(), &resp); err != nil {
		t.Fatalf("failed to parse JSON response: %v", err)
	}

	// Assert expected fields exist with correct types
	requiredFields := []struct {
		key      string
		wantType string
	}{
		{"virtual_keys", "array"},
		{"total_count", "number"},
		{"count", "number"},
		{"limit", "number"},
		{"offset", "number"},
	}

	for _, f := range requiredFields {
		val, ok := resp[f.key]
		if !ok {
			t.Errorf("response missing required field %q", f.key)
			continue
		}
		switch f.wantType {
		case "array":
			if _, ok := val.([]interface{}); !ok {
				// nil decodes as nil, which is fine — JSON null for empty array
				if val != nil {
					t.Errorf("field %q: expected array, got %T", f.key, val)
				}
			}
		case "number":
			if _, ok := val.(float64); !ok {
				t.Errorf("field %q: expected number, got %T", f.key, val)
			}
		}
	}

	// Verify no unexpected extra top-level fields
	allowedKeys := map[string]bool{
		"virtual_keys": true,
		"total_count":  true,
		"count":        true,
		"limit":        true,
		"offset":       true,
	}
	for key := range resp {
		if !allowedKeys[key] {
			t.Errorf("unexpected field %q in response", key)
		}
	}
}

// TestGetVirtualKeys_PaginatedEndpoint_QueryParams verifies query parameters are
// parsed and reflected in the response.
func TestGetVirtualKeys_PaginatedEndpoint_QueryParams(t *testing.T) {
	SetLogger(&mockLogger{})

	h := &GovernanceHandler{
		configStore: &mockConfigStoreForVK{},
		manager:     &mockGovernanceManagerForVK{},
	}

	tests := []struct {
		name       string
		uri        string
		wantLimit  float64
		wantOffset float64
	}{
		{
			name:       "explicit limit and offset",
			uri:        "/api/governance/virtual-keys?limit=10&offset=5",
			wantLimit:  10,
			wantOffset: 5,
		},
		{
			name:       "no params uses defaults",
			uri:        "/api/governance/virtual-keys",
			wantLimit:  0,
			wantOffset: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.Header.SetMethod("GET")
			ctx.Request.SetRequestURI(tt.uri)

			h.getVirtualKeys(ctx)

			if ctx.Response.StatusCode() != 200 {
				t.Fatalf("expected status 200, got %d", ctx.Response.StatusCode())
			}

			var resp map[string]interface{}
			if err := json.Unmarshal(ctx.Response.Body(), &resp); err != nil {
				t.Fatalf("failed to parse JSON: %v", err)
			}

			if got := resp["limit"].(float64); got != tt.wantLimit {
				t.Errorf("limit: got %v, want %v", got, tt.wantLimit)
			}
			if got := resp["offset"].(float64); got != tt.wantOffset {
				t.Errorf("offset: got %v, want %v", got, tt.wantOffset)
			}
		})
	}
}

// TestGetVirtualKeys_FromMemoryUsesGovernanceData verifies the from_memory
// flag serves virtual keys from the in-memory GovernanceData and bypasses the
// DB-backed ConfigStore entirely.
func TestGetVirtualKeys_FromMemoryUsesGovernanceData(t *testing.T) {
	SetLogger(&mockLogger{})

	store := &mockConfigStoreForVK{}
	manager := &mockGovernanceManagerForVK{
		data: &governance.GovernanceData{
			VirtualKeys: map[string]*configstoreTables.TableVirtualKey{
				"assigned": {ID: "assigned", Name: "Assigned", AgentGrants: []configstoreTables.TableVirtualKeyAgentGrant{
					{VirtualKeyID: "assigned", AgentName: "beta"},
					{VirtualKeyID: "assigned", AgentName: "alpha"},
				}},
				"empty": {ID: "empty", Name: "Empty"},
			},
		},
	}
	h := &GovernanceHandler{
		configStore: store,
		manager:     manager,
	}

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod("GET")
	ctx.Request.SetRequestURI("/api/governance/virtual-keys?from_memory=true")

	h.getVirtualKeys(ctx)

	if ctx.Response.StatusCode() != 200 {
		t.Fatalf("expected status 200, got %d: %s", ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}
	if manager.getGovernanceDataCalls != 1 {
		t.Fatalf("expected GetGovernanceData to be called once, got %d", manager.getGovernanceDataCalls)
	}
	if store.getVirtualKeysCalls != 0 {
		t.Fatalf("from_memory path called GetVirtualKeys %d times", store.getVirtualKeysCalls)
	}
	if store.getVirtualKeysPaginatedCalls != 0 {
		t.Fatalf("from_memory path called GetVirtualKeysPaginated %d times", store.getVirtualKeysPaginatedCalls)
	}
	var response struct {
		VirtualKeys []struct {
			ID          string `json:"id"`
			AgentGrants []struct {
				AgentName string `json:"agent_name"`
			} `json:"agent_grants"`
		} `json:"virtual_keys"`
	}
	if err := json.Unmarshal(ctx.Response.Body(), &response); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(response.VirtualKeys) != 2 {
		t.Fatalf("expected two virtual keys, got %#v", response.VirtualKeys)
	}
	byID := make(map[string][]string, len(response.VirtualKeys))
	for _, vk := range response.VirtualKeys {
		names := make([]string, 0, len(vk.AgentGrants))
		for _, grant := range vk.AgentGrants {
			names = append(names, grant.AgentName)
		}
		byID[vk.ID] = names
	}
	if got := byID["assigned"]; len(got) != 2 || got[0] != "beta" || got[1] != "alpha" {
		t.Fatalf("expected in-memory grants as stored, got %#v", got)
	}
	if got := byID["empty"]; len(got) != 0 {
		t.Fatalf("expected no grants, got %#v", got)
	}
}

// TestGetVirtualKeys_FromMemoryTakesPrecedenceOverLimit verifies the
// from_memory flag is honored even when pagination parameters are present, so
// the in-memory path is used and the paginated ConfigStore query is skipped.
func TestGetVirtualKeys_FromMemoryTakesPrecedenceOverLimit(t *testing.T) {
	SetLogger(&mockLogger{})

	store := &mockConfigStoreForVK{}
	manager := &mockGovernanceManagerForVK{
		data: &governance.GovernanceData{
			VirtualKeys: map[string]*configstoreTables.TableVirtualKey{},
		},
	}
	h := &GovernanceHandler{
		configStore: store,
		manager:     manager,
	}

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod("GET")
	ctx.Request.SetRequestURI("/api/governance/virtual-keys?limit=0&from_memory=true")

	h.getVirtualKeys(ctx)

	if ctx.Response.StatusCode() != 200 {
		t.Fatalf("expected status 200, got %d: %s", ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}
	if manager.getGovernanceDataCalls != 1 {
		t.Fatalf("expected GetGovernanceData to be called once, got %d", manager.getGovernanceDataCalls)
	}
	if store.getVirtualKeysPaginatedCalls != 0 {
		t.Fatalf("from_memory path called GetVirtualKeysPaginated %d times", store.getVirtualKeysPaginatedCalls)
	}
	if store.getVirtualKeysCalls != 0 {
		t.Fatalf("from_memory path called GetVirtualKeys %d times", store.getVirtualKeysCalls)
	}
}

// TestGetVirtualKeys_FromMemoryRejectsUserFilter locks in the fail-closed contract
// for the user filter. The in-memory GovernanceData carries no VK↔user assignments,
// so the filter cannot be applied there; silently ignoring it would return every
// cached key — the inverse of the DB path, which matches nothing it cannot resolve.
func TestGetVirtualKeys_FromMemoryRejectsUserFilter(t *testing.T) {
	SetLogger(&mockLogger{})

	store := &mockConfigStoreForVK{}
	manager := &mockGovernanceManagerForVK{
		data: &governance.GovernanceData{
			VirtualKeys: map[string]*configstoreTables.TableVirtualKey{},
		},
	}
	h := &GovernanceHandler{
		configStore: store,
		manager:     manager,
	}

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod("GET")
	ctx.Request.SetRequestURI("/api/governance/virtual-keys?from_memory=true&user_id=user-1")

	h.getVirtualKeys(ctx)

	if ctx.Response.StatusCode() != 400 {
		t.Fatalf("expected status 400, got %d: %s", ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}
	// Rejected before any data is read, so no key ever leaves the handler.
	if manager.getGovernanceDataCalls != 0 {
		t.Fatalf("expected GetGovernanceData not to be called, got %d", manager.getGovernanceDataCalls)
	}
	if store.getVirtualKeysCalls != 0 || store.getVirtualKeysPaginatedCalls != 0 {
		t.Fatalf("rejected request hit the config store: %d/%d", store.getVirtualKeysCalls, store.getVirtualKeysPaginatedCalls)
	}
}

// TestGetVirtualKeys_FromMemoryIgnoresOtherFilters pins the long-standing behaviour
// the user_id rejection deliberately does not extend to: customer_id/team_id are
// still silently ignored under from_memory, so existing consumers are unaffected.
func TestGetVirtualKeys_FromMemoryIgnoresOtherFilters(t *testing.T) {
	SetLogger(&mockLogger{})

	store := &mockConfigStoreForVK{}
	manager := &mockGovernanceManagerForVK{
		data: &governance.GovernanceData{
			VirtualKeys: map[string]*configstoreTables.TableVirtualKey{},
		},
	}
	h := &GovernanceHandler{
		configStore: store,
		manager:     manager,
	}

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod("GET")
	ctx.Request.SetRequestURI("/api/governance/virtual-keys?from_memory=true&customer_id=cust-1&team_id=team-1")

	h.getVirtualKeys(ctx)

	if ctx.Response.StatusCode() != 200 {
		t.Fatalf("expected status 200, got %d: %s", ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}
	if manager.getGovernanceDataCalls != 1 {
		t.Fatalf("expected GetGovernanceData to be called once, got %d", manager.getGovernanceDataCalls)
	}
}

// Ensure mockLogger satisfies schemas.Logger (already defined in middlewares_test.go
// but we reference it here — same package, so no redeclaration needed).
var _ schemas.Logger = (*mockLogger)(nil)

func TestBudgetRemovalRequestDetection(t *testing.T) {
	tests := []struct {
		name string
		req  *UpdateBudgetRequest
		want bool
	}{
		{
			name: "nil request is not removal",
			req:  nil,
			want: false,
		},
		{
			name: "empty object is removal",
			req:  &UpdateBudgetRequest{},
			want: true,
		},
		{
			name: "max limit present is not removal",
			req:  &UpdateBudgetRequest{MaxLimit: schemas.Ptr(10.0)},
			want: false,
		},
		{
			name: "reset duration only is not removal",
			req:  &UpdateBudgetRequest{ResetDuration: schemas.Ptr("1h")},
			want: false,
		},
		{
			// Only the window settings: still an edit of the budget that is there. Read as a removal it
			// would delete that budget, and - on a governed entity - do it without the governance check,
			// which only runs for a request that leaves a limit behind.
			name: "reset config only is not removal",
			req:  &UpdateBudgetRequest{ResetConfig: &configstoreTables.BudgetResetConfig{QuarterStartMonth: 4}},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isBudgetRemovalRequest(tt.req); got != tt.want {
				t.Fatalf("isBudgetRemovalRequest() = %v, want %v", got, tt.want)
			}
		})
	}
}

// A deprecated single-budget update merges into the budget already stored, so every field it does not
// name has to survive - the window settings included. Before, BudgetsFromSingleBudgetUpdate dropped them, which
// moved a quarterly budget's fiscal start back to the default on any unrelated edit.
func TestBudgetsFromSingleBudgetUpdateKeepsResetConfig(t *testing.T) {
	existing := &configstoreTables.TableBudget{
		ID:            "budget-1",
		MaxLimit:      100,
		ResetDuration: "1Q",
		ResetConfig:   &configstoreTables.BudgetResetConfig{QuarterStartMonth: 2},
	}

	t.Run("an edit that does not name it keeps the stored value", func(t *testing.T) {
		got := BudgetsFromSingleBudgetUpdate(&UpdateBudgetRequest{MaxLimit: schemas.Ptr(250.0)}, existing)
		if got == nil || len(*got) != 1 {
			t.Fatalf("expected one budget, got %v", got)
		}
		budget := (*got)[0]
		if budget.MaxLimit != 250 || budget.ResetDuration != "1Q" {
			t.Fatalf("expected the new maximum on the stored window, got %+v", budget)
		}
		if budget.ResetConfig == nil || budget.ResetConfig.QuarterStartMonth != 2 {
			t.Fatalf("expected the stored quarter start to survive, got %+v", budget.ResetConfig)
		}
	})

	t.Run("moving off the quarterly window drops the stored quarter start", func(t *testing.T) {
		got := BudgetsFromSingleBudgetUpdate(&UpdateBudgetRequest{ResetDuration: schemas.Ptr("1M")}, existing)
		if got == nil || len(*got) != 1 {
			t.Fatalf("expected one budget, got %v", got)
		}
		budget := (*got)[0]
		if budget.ResetDuration != "1M" || budget.MaxLimit != 100 {
			t.Fatalf("expected the stored maximum on the new window, got %+v", budget)
		}
		if budget.ResetConfig != nil {
			t.Fatalf("expected no quarter start on a monthly window, got %+v", budget.ResetConfig)
		}
	})

	t.Run("an edit that names it applies the requested value", func(t *testing.T) {
		got := BudgetsFromSingleBudgetUpdate(&UpdateBudgetRequest{ResetConfig: &configstoreTables.BudgetResetConfig{QuarterStartMonth: 4}}, existing)
		if got == nil || len(*got) != 1 {
			t.Fatalf("expected one budget, got %v", got)
		}
		budget := (*got)[0]
		if budget.ResetConfig == nil || budget.ResetConfig.QuarterStartMonth != 4 {
			t.Fatalf("expected the requested quarter start, got %+v", budget.ResetConfig)
		}
		if budget.MaxLimit != 100 {
			t.Fatalf("expected the stored maximum to survive, got %v", budget.MaxLimit)
		}
	})
}

func TestRateLimitRemovalRequestDetection(t *testing.T) {
	tests := []struct {
		name string
		req  *UpdateRateLimitRequest
		want bool
	}{
		{
			name: "nil request is not removal",
			req:  nil,
			want: false,
		},
		{
			name: "empty object is removal",
			req:  &UpdateRateLimitRequest{},
			want: true,
		},
		{
			name: "token limit present is not removal",
			req:  &UpdateRateLimitRequest{TokenMaxLimit: schemas.Ptr(int64(100))},
			want: false,
		},
		{
			name: "request limit present is not removal",
			req:  &UpdateRateLimitRequest{RequestMaxLimit: schemas.Ptr(int64(10))},
			want: false,
		},
		{
			name: "durations only is not removal",
			req: &UpdateRateLimitRequest{
				TokenResetDuration:   schemas.Ptr("1h"),
				RequestResetDuration: schemas.Ptr("1h"),
			},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isRateLimitRemovalRequest(tt.req); got != tt.want {
				t.Fatalf("isRateLimitRemovalRequest() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestCollectProviderConfigDeleteIDs(t *testing.T) {
	budgetID := "budget-1"
	rateLimitID := "rate-limit-1"

	tests := []struct {
		name             string
		config           configstoreTables.TableVirtualKeyProviderConfig
		initialBudgetIDs []string
		initialRateIDs   []string
		wantBudgetIDs    []string
		wantRateIDs      []string
	}{
		{
			name: "collects both IDs",
			config: configstoreTables.TableVirtualKeyProviderConfig{
				Budgets:     []configstoreTables.TableBudget{{ID: budgetID}},
				RateLimitID: &rateLimitID,
			},
			wantBudgetIDs: []string{budgetID},
			wantRateIDs:   []string{rateLimitID},
		},
		{
			name: "appends to existing slices",
			config: configstoreTables.TableVirtualKeyProviderConfig{
				Budgets:     []configstoreTables.TableBudget{{ID: budgetID}},
				RateLimitID: &rateLimitID,
			},
			initialBudgetIDs: []string{"budget-0"},
			initialRateIDs:   []string{"rate-limit-0"},
			wantBudgetIDs:    []string{"budget-0", budgetID},
			wantRateIDs:      []string{"rate-limit-0", rateLimitID},
		},
		{
			name:   "ignores missing IDs",
			config: configstoreTables.TableVirtualKeyProviderConfig{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotBudgetIDs, gotRateIDs := collectProviderConfigDeleteIDs(tt.config, tt.initialBudgetIDs, tt.initialRateIDs)

			if len(gotBudgetIDs) != len(tt.wantBudgetIDs) {
				t.Fatalf("budget IDs length = %d, want %d", len(gotBudgetIDs), len(tt.wantBudgetIDs))
			}
			for i := range gotBudgetIDs {
				if gotBudgetIDs[i] != tt.wantBudgetIDs[i] {
					t.Fatalf("budget IDs[%d] = %q, want %q", i, gotBudgetIDs[i], tt.wantBudgetIDs[i])
				}
			}

			if len(gotRateIDs) != len(tt.wantRateIDs) {
				t.Fatalf("rate limit IDs length = %d, want %d", len(gotRateIDs), len(tt.wantRateIDs))
			}
			for i := range gotRateIDs {
				if gotRateIDs[i] != tt.wantRateIDs[i] {
					t.Fatalf("rate limit IDs[%d] = %q, want %q", i, gotRateIDs[i], tt.wantRateIDs[i])
				}
			}
		})
	}
}

func TestBudgetsFromSingleBudgetUpdate(t *testing.T) {
	existing := &configstoreTables.TableBudget{ID: "bud-1", MaxLimit: 50, ResetDuration: "1d"}

	tests := []struct {
		name     string
		req      *UpdateBudgetRequest
		existing *configstoreTables.TableBudget
		// nil wantResult means coerce returns nil (no actionable change)
		wantNil    bool
		wantEmpty  bool // non-nil but empty slice (removal)
		wantID     string
		wantLimit  float64
		wantPeriod string
	}{
		{
			name:      "empty object → removal, returns empty slice",
			req:       &UpdateBudgetRequest{},
			existing:  nil,
			wantEmpty: true,
		},
		{
			name:       "both fields set, no existing → new budget entry, no ID",
			req:        &UpdateBudgetRequest{MaxLimit: schemas.Ptr(100.0), ResetDuration: schemas.Ptr("1w")},
			existing:   nil,
			wantLimit:  100,
			wantPeriod: "1w",
		},
		{
			name:       "update max_limit only, existing budget → merges ID and reset_duration",
			req:        &UpdateBudgetRequest{MaxLimit: schemas.Ptr(200.0)},
			existing:   existing,
			wantID:     "bud-1",
			wantLimit:  200,
			wantPeriod: "1d",
		},
		{
			name:       "update reset_duration only, existing budget → merges ID and max_limit",
			req:        &UpdateBudgetRequest{ResetDuration: schemas.Ptr("1w")},
			existing:   existing,
			wantID:     "bud-1",
			wantLimit:  50,
			wantPeriod: "1w",
		},
		{
			name:     "max_limit only, no existing → cannot build valid budget, returns nil",
			req:      &UpdateBudgetRequest{MaxLimit: schemas.Ptr(100.0)},
			existing: nil,
			wantNil:  true,
		},
		{
			name:     "reset_duration only, no existing → cannot build valid budget, returns nil",
			req:      &UpdateBudgetRequest{ResetDuration: schemas.Ptr("1d")},
			existing: nil,
			wantNil:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := BudgetsFromSingleBudgetUpdate(tt.req, tt.existing)
			if tt.wantNil {
				if got != nil {
					t.Fatalf("expected nil, got %+v", got)
				}
				return
			}
			if got == nil {
				t.Fatal("expected non-nil result")
			}
			if tt.wantEmpty {
				if len(*got) != 0 {
					t.Fatalf("expected empty slice, got %+v", *got)
				}
				return
			}
			if len(*got) != 1 {
				t.Fatalf("expected 1-element slice, got %d elements", len(*got))
			}
			b := (*got)[0]
			if b.ID != tt.wantID {
				t.Errorf("ID = %q, want %q", b.ID, tt.wantID)
			}
			if b.MaxLimit != tt.wantLimit {
				t.Errorf("MaxLimit = %v, want %v", b.MaxLimit, tt.wantLimit)
			}
			if b.ResetDuration != tt.wantPeriod {
				t.Errorf("ResetDuration = %q, want %q", b.ResetDuration, tt.wantPeriod)
			}
		})
	}
}

func TestModelConfigToProviderGovernanceNewFields(t *testing.T) {
	provider := "openai"
	base := configstoreTables.TableModelConfig{
		Scope:     configstoreTables.ModelConfigScopeGlobal,
		ModelName: configstoreTables.ModelConfigAllModels,
		Provider:  &provider,
	}

	t.Run("nil mc returns false", func(t *testing.T) {
		if _, ok := modelConfigToProviderGovernance(nil); ok {
			t.Fatal("expected false for nil mc")
		}
	})

	t.Run("wrong scope returns false", func(t *testing.T) {
		mc := base
		mc.Scope = "virtual_key"
		if _, ok := modelConfigToProviderGovernance(&mc); ok {
			t.Fatal("expected false for non-global scope")
		}
	})

	t.Run("no budgets: Budget nil, Budgets empty, CalendarAligned false", func(t *testing.T) {
		mc := base
		r, ok := modelConfigToProviderGovernance(&mc)
		if !ok {
			t.Fatal("expected ok")
		}
		if r.Budget != nil {
			t.Errorf("Budget should be nil, got %+v", r.Budget)
		}
		if len(r.Budgets) != 0 {
			t.Errorf("Budgets should be empty, got %+v", r.Budgets)
		}
		if r.CalendarAligned {
			t.Error("CalendarAligned should be false")
		}
	})

	t.Run("single budget: Budget points to first, Budgets has one entry", func(t *testing.T) {
		mc := base
		mc.Budgets = []configstoreTables.TableBudget{{ID: "b1", MaxLimit: 100, ResetDuration: "1d"}}
		r, ok := modelConfigToProviderGovernance(&mc)
		if !ok {
			t.Fatal("expected ok")
		}
		if r.Budget == nil || r.Budget.ID != "b1" {
			t.Errorf("Budget = %+v, want ID=b1", r.Budget)
		}
		if len(r.Budgets) != 1 || r.Budgets[0].ID != "b1" {
			t.Errorf("Budgets = %+v, want 1 entry with ID=b1", r.Budgets)
		}
	})

	t.Run("multiple budgets: Budget is first, Budgets contains all", func(t *testing.T) {
		mc := base
		mc.Budgets = []configstoreTables.TableBudget{
			{ID: "b1", MaxLimit: 100, ResetDuration: "1d"},
			{ID: "b2", MaxLimit: 500, ResetDuration: "1w"},
		}
		r, ok := modelConfigToProviderGovernance(&mc)
		if !ok {
			t.Fatal("expected ok")
		}
		if r.Budget == nil || r.Budget.ID != "b1" {
			t.Errorf("Budget should point to first budget, got %+v", r.Budget)
		}
		if len(r.Budgets) != 2 {
			t.Fatalf("Budgets len = %d, want 2", len(r.Budgets))
		}
		if r.Budgets[0].ID != "b1" || r.Budgets[1].ID != "b2" {
			t.Errorf("Budgets = %+v", r.Budgets)
		}
	})

	t.Run("calendar_aligned is propagated", func(t *testing.T) {
		mc := base
		mc.CalendarAligned = true
		r, ok := modelConfigToProviderGovernance(&mc)
		if !ok {
			t.Fatal("expected ok")
		}
		if !r.CalendarAligned {
			t.Error("CalendarAligned should be true")
		}
	})

	t.Run("Budgets slice is a copy, not a reference to mc.Budgets", func(t *testing.T) {
		mc := base
		mc.Budgets = []configstoreTables.TableBudget{{ID: "b1", MaxLimit: 100, ResetDuration: "1d"}}
		r, _ := modelConfigToProviderGovernance(&mc)
		r.Budgets[0].MaxLimit = 999
		if mc.Budgets[0].MaxLimit == 999 {
			t.Error("mutating response Budgets should not affect the original mc")
		}
	})
}

func TestUpdateProviderGovernance_BudgetMutualExclusion(t *testing.T) {
	SetLogger(&mockLogger{})

	h := &GovernanceHandler{}
	ctx := &fasthttp.RequestCtx{}
	ctx.SetUserValue("provider_name", "openai")
	ctx.Request.SetBodyString(`{
		"budget":  {"max_limit": 100, "reset_duration": "1d"},
		"budgets": [{"max_limit": 100, "reset_duration": "1d"}]
	}`)

	h.updateProviderGovernance(ctx)

	if ctx.Response.StatusCode() != 400 {
		t.Fatalf("expected 400, got %d: %s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
	var resp struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(ctx.Response.Body(), &resp); err != nil {
		t.Fatalf("failed to parse error response: %v", err)
	}
	if !strings.Contains(resp.Error.Message, "budget") {
		t.Errorf("error message should mention 'budget', got: %q", resp.Error.Message)
	}
}

func TestValidateRoutingFallbacks(t *testing.T) {

	// Inputs are raw JSON so each case also covers RoutingFallback decoding, which is where the
	// legacy "provider/model" string is split and an unknown prefix collapses to an empty provider.
	tests := []struct {
		name    string
		fbsJSON string
		wantErr bool
	}{
		{name: "nil", fbsJSON: `null`, wantErr: false},
		{name: "empty", fbsJSON: `[]`, wantErr: false},
		{name: "provider model", fbsJSON: `["openai/gpt-4o"]`, wantErr: false},
		{name: "provider slash incoming model", fbsJSON: `["azure/"]`, wantErr: false},
		{name: "bare known provider name rejected", fbsJSON: `["openrouter"]`, wantErr: true},
		{name: "bare model rejected", fbsJSON: `["gpt-4o"]`, wantErr: true},
		{name: "empty element", fbsJSON: `["openai/gpt-4o",""]`, wantErr: true},
		{name: "huggingface namespace not a provider prefix", fbsJSON: `["meta-llama/Llama-3.1-8B"]`, wantErr: true},
		{name: "object with pinned key", fbsJSON: `[{"provider":"azure","model":"gpt-4o","key_id":"k1"}]`, wantErr: false},
		{name: "object pinning a key for the incoming model", fbsJSON: `[{"provider":"azure","key_id":"k1"}]`, wantErr: false},
		{name: "key_id without provider rejected", fbsJSON: `[{"key_id":"k1"}]`, wantErr: true},
		{name: "provider_key_name rejected over the API", fbsJSON: `[{"provider":"azure","provider_key_name":"prod"}]`, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var fbs []configstoreTables.RoutingFallback
			if err := json.Unmarshal([]byte(tt.fbsJSON), &fbs); err != nil {
				t.Fatalf("failed to decode fallbacks: %v", err)
			}
			err := validateRoutingFallbacks(fbs)
			if tt.wantErr && err == nil {
				t.Fatal("expected error")
			}
			if !tt.wantErr && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

// --- customer calendar_aligned handler tests ---

type mockCustomerStore struct {
	configstore.ConfigStore
	customers      map[string]*configstoreTables.TableCustomer
	createdBudgets []*configstoreTables.TableBudget
	updatedBudgets []*configstoreTables.TableBudget
	updatedRLs     []*configstoreTables.TableRateLimit
}

func newMockCustomerStore() *mockCustomerStore {
	return &mockCustomerStore{customers: make(map[string]*configstoreTables.TableCustomer)}
}

// ExecuteTransaction runs fn with a placeholder transaction. The mock's methods ignore it, but a real
// store never hands fn a nil one, and code that requires a transaction refuses nil.
func (m *mockCustomerStore) ExecuteTransaction(_ context.Context, fn func(*gorm.DB) error) error {
	return fn(&gorm.DB{})
}
func (m *mockCustomerStore) GetCustomer(_ context.Context, id string, _ ...*gorm.DB) (*configstoreTables.TableCustomer, error) {
	c, ok := m.customers[id]
	if !ok {
		return nil, configstore.ErrNotFound
	}
	clone := *c
	if len(c.Budgets) > 0 {
		clonedBudgets := make([]configstoreTables.TableBudget, len(c.Budgets))
		copy(clonedBudgets, c.Budgets)
		clone.Budgets = clonedBudgets
	}
	if c.RateLimit != nil {
		rl := *c.RateLimit
		clone.RateLimit = &rl
	}
	return &clone, nil
}
func (m *mockCustomerStore) CreateCustomer(_ context.Context, customer *configstoreTables.TableCustomer, _ ...*gorm.DB) error {
	m.customers[customer.ID] = customer
	return nil
}
func (m *mockCustomerStore) UpdateCustomer(_ context.Context, customer *configstoreTables.TableCustomer, _ ...*gorm.DB) error {
	m.customers[customer.ID] = customer
	return nil
}
func (m *mockCustomerStore) CreateBudget(_ context.Context, budget *configstoreTables.TableBudget, _ ...*gorm.DB) error {
	m.createdBudgets = append(m.createdBudgets, budget)
	return nil
}

// UpdateBudget mirrors RDBConfigStore.UpdateBudget's contract: usage accounting is
// runtime-owned and is carried forward from the stored row, never authored by a
// configuration write. Without this the mock promises something the real store
// does not honour, and a handler test can assert a config write changed usage
// while production silently discards it - which is exactly how the dead
// calendar-alignment snap survived for so long.
func (m *mockCustomerStore) UpdateBudget(_ context.Context, budget *configstoreTables.TableBudget, _ ...*gorm.DB) error {
	for _, customer := range m.customers {
		for i := range customer.Budgets {
			if customer.Budgets[i].ID != budget.ID {
				continue
			}
			budget.CurrentUsage = customer.Budgets[i].CurrentUsage
			budget.LastReset = customer.Budgets[i].LastReset
		}
	}
	m.updatedBudgets = append(m.updatedBudgets, budget)
	return nil
}
func (m *mockCustomerStore) CreateRateLimit(_ context.Context, rl *configstoreTables.TableRateLimit, _ ...*gorm.DB) error {
	return nil
}
func (m *mockCustomerStore) UpdateRateLimit(_ context.Context, rl *configstoreTables.TableRateLimit, _ ...*gorm.DB) error {
	m.updatedRLs = append(m.updatedRLs, rl)
	return nil
}
func (m *mockCustomerStore) DeleteBudget(_ context.Context, _ string, _ ...*gorm.DB) error {
	return nil
}

type mockCustomerGovernanceManager struct {
	GovernanceManager
	// adoptedBudgetIDs records what the handler asked to be re-anchored onto the
	// calendar grid, so a test can tell "alignment was switched on" apart from
	// "alignment was already on and nothing needed adopting".
	adoptedBudgetIDs []string
	adoptCalls       int
}

// OverlayLiveUsage changes nothing: the fake has no governance store.
func (*mockCustomerGovernanceManager) OverlayLiveUsage(context.Context, [][]configstoreTables.TableBudget, []*configstoreTables.TableRateLimit) bool {
	return false
}

func (m *mockCustomerGovernanceManager) AdoptCalendarAlignmentInMemory(_ context.Context, _ BudgetUsageResetOwner, budgetIDs []string, _ []string) error {
	m.adoptCalls++
	m.adoptedBudgetIDs = append(m.adoptedBudgetIDs, budgetIDs...)
	return nil
}

func (m *mockCustomerGovernanceManager) ReloadCustomer(_ context.Context, _ string, opts ...livestore.RefreshOption) (*configstoreTables.TableCustomer, error) {
	return nil, nil
}

// TestCreateCustomer_CalendarAligned_SnapsBudgetLastReset verifies that when
// calendar_aligned=true is set on create, the budget's LastReset is snapped to
// the calendar period start rather than time.Now().
func TestCreateCustomer_CalendarAligned_SnapsBudgetLastReset(t *testing.T) {
	SetLogger(&mockLogger{})
	store := newMockCustomerStore()
	h := &GovernanceHandler{configStore: store, manager: &mockCustomerGovernanceManager{}}

	body, _ := json.Marshal(map[string]any{
		"name":             "ACME",
		"calendar_aligned": true,
		"budget": map[string]any{
			"max_limit":      100.0,
			"reset_duration": "1M",
		},
	})
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetBody(body)

	before := time.Now()
	h.createCustomer(ctx)

	if ctx.Response.StatusCode() != 200 {
		t.Fatalf("expected 200, got %d: %s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
	if len(store.createdBudgets) != 1 {
		t.Fatalf("expected 1 created budget, got %d", len(store.createdBudgets))
	}
	b := store.createdBudgets[0]
	// Calendar-aligned LastReset must be at the start of the calendar period,
	// which is always <= the beginning of the test, never a rolling time.Now().
	if b.LastReset.After(before) {
		t.Errorf("calendar-aligned budget LastReset %v should not be after test start %v (expected period start)", b.LastReset, before)
	}
	// Confirm the stored customer has CalendarAligned=true.
	var created *configstoreTables.TableCustomer
	for _, c := range store.customers {
		created = c
	}
	if created == nil || !created.CalendarAligned {
		t.Errorf("stored customer should have CalendarAligned=true")
	}
}

// TestCreateCustomer_CalendarAligned_False verifies that when calendar_aligned is
// not set, budget LastReset is a rolling time.Now() (not at a period boundary).
func TestCreateCustomer_CalendarAligned_False(t *testing.T) {
	SetLogger(&mockLogger{})
	store := newMockCustomerStore()
	h := &GovernanceHandler{configStore: store, manager: &mockCustomerGovernanceManager{}}

	body, _ := json.Marshal(map[string]any{
		"name": "Globex",
		"budget": map[string]any{
			"max_limit":      50.0,
			"reset_duration": "1M",
		},
	})
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetBody(body)

	before := time.Now()
	h.createCustomer(ctx)
	after := time.Now()

	if ctx.Response.StatusCode() != 200 {
		t.Fatalf("expected 200, got %d: %s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
	if len(store.createdBudgets) != 1 {
		t.Fatalf("expected 1 created budget, got %d", len(store.createdBudgets))
	}
	b := store.createdBudgets[0]
	// Rolling LastReset should be within the test window.
	if b.LastReset.Before(before) || b.LastReset.After(after) {
		t.Errorf("non-calendar-aligned budget LastReset %v should be between %v and %v", b.LastReset, before, after)
	}
}

// TestCreateCustomer_LegacyBudgetKeepsItsScope verifies the deprecated singular budget field keeps the
// scope it is sent with, as the budgets list does.
func TestCreateCustomer_LegacyBudgetKeepsItsScope(t *testing.T) {
	SetLogger(&mockLogger{})
	store := newMockCustomerStore()
	h := &GovernanceHandler{configStore: store, manager: &mockCustomerGovernanceManager{}}

	body, _ := json.Marshal(map[string]any{
		"name":   "tools",
		"budget": map[string]any{"max_limit": 10.0, "reset_duration": "1d", "scope": "mcp"},
	})
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetBody(body)
	h.createCustomer(ctx)

	require.Equal(t, 200, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	require.Len(t, store.createdBudgets, 1)
	assert.Equal(t, configstoreTables.LimitScopeMCP, store.createdBudgets[0].Scope.Normalize(), "the legacy budget was stored as shared")
}

// TestUpdateCustomer_CalendarAligned_DoesNotTouchBudgets verifies that enabling
// calendar alignment leaves existing budgets alone.
//
// This replaces a test that asserted the opposite - that the toggle snapped
// LastReset to the period start and zeroed CurrentUsage - and passed for years
// while the behaviour never happened. It asserted on what the handler passed to
// UpdateBudget, against a mock that simply recorded the argument. The real store
// copies CurrentUsage and LastReset back from the stored row on every config
// write (rdb.go:4758-4769), so both values were discarded one layer below the
// mock. The mock below now carries them forward the same way, which is what
// keeps this class of test honest.
//
// Alignment still takes effect: the budget aligns from its next period boundary.
func TestUpdateCustomer_CalendarAligned_DoesNotTouchBudgets(t *testing.T) {
	SetLogger(&mockLogger{})
	store := newMockCustomerStore()

	budgetID := "bud-snap"
	oldLastReset := time.Now().AddDate(0, -1, 0)
	store.customers["cust-snap"] = &configstoreTables.TableCustomer{
		ID:              "cust-snap",
		Name:            "Initech",
		CalendarAligned: false,
		Budgets: []configstoreTables.TableBudget{{
			ID:            budgetID,
			MaxLimit:      200.0,
			ResetDuration: "1M",
			LastReset:     oldLastReset,
			CurrentUsage:  99.0,
		}},
	}
	governanceManager := &mockCustomerGovernanceManager{}
	h := &GovernanceHandler{configStore: store, manager: governanceManager}

	body, _ := json.Marshal(map[string]any{"calendar_aligned": true})
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetBody(body)
	ctx.SetUserValue("customer_id", "cust-snap")

	h.updateCustomer(ctx)

	if ctx.Response.StatusCode() != 200 {
		t.Fatalf("expected 200, got %d: %s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
	if got := store.customers["cust-snap"].CalendarAligned; !got {
		t.Errorf("calendar_aligned should be enabled on the customer, got %v", got)
	}
	for _, b := range store.customers["cust-snap"].Budgets {
		if !b.LastReset.Equal(oldLastReset) {
			t.Errorf("budget %s LastReset moved to %v; enabling alignment must not re-anchor the window", b.ID, b.LastReset)
		}
		if b.CurrentUsage != 99.0 {
			t.Errorf("budget %s CurrentUsage changed to %v; enabling alignment must not clear usage", b.ID, b.CurrentUsage)
		}
	}
	// The config write leaves the window alone, but on its own that is exactly the
	// bug: the reset sweep would find the window overdue against the new boundary
	// and clear the 99.0 above. The handler must hand the budget to the in-memory
	// adoption, which re-anchors it forward instead.
	if governanceManager.adoptCalls != 1 {
		t.Errorf("expected exactly one calendar adoption call, got %d", governanceManager.adoptCalls)
	}
	if len(governanceManager.adoptedBudgetIDs) != 1 || governanceManager.adoptedBudgetIDs[0] != budgetID {
		t.Errorf("expected budget %s to be adopted onto its calendar boundary, got %v", budgetID, governanceManager.adoptedBudgetIDs)
	}
}

// TestUpdateCustomer_LegacyBudgetLeavesTheQuarterBehind pins the deprecated single-budget update that
// moves a quarterly budget to another window: the stored quarter start does not travel onto a window it
// is invalid for, so the request succeeds instead of failing validation with a 500.
func TestUpdateCustomer_LegacyBudgetLeavesTheQuarterBehind(t *testing.T) {
	SetLogger(&mockLogger{})
	store := newMockCustomerStore()
	store.customers["cust-q"] = &configstoreTables.TableCustomer{
		ID:   "cust-q",
		Name: "Quarterly",
		Budgets: []configstoreTables.TableBudget{{
			ID:            "bud-q",
			MaxLimit:      500,
			ResetDuration: "1Q",
			ResetConfig:   &configstoreTables.BudgetResetConfig{QuarterStartMonth: 4},
			LastReset:     time.Now(),
		}},
	}
	h := &GovernanceHandler{configStore: store, manager: &mockCustomerGovernanceManager{}}

	body, _ := json.Marshal(map[string]any{"budget": map[string]any{"reset_duration": "1M"}})
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetBody(body)
	ctx.SetUserValue("customer_id", "cust-q")

	h.updateCustomer(ctx)

	if ctx.Response.StatusCode() != 200 {
		t.Fatalf("expected 200, got %d: %s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
	budgets := store.customers["cust-q"].Budgets
	if len(budgets) != 1 || budgets[0].ResetDuration != "1M" || budgets[0].MaxLimit != 500 {
		t.Fatalf("expected the budget moved to 1M with its maximum, got %+v", budgets)
	}
	if budgets[0].ResetConfig != nil {
		t.Fatalf("expected no quarter start on a monthly budget, got %+v", budgets[0].ResetConfig)
	}
}

// TestUpdateCustomer_CalendarAligned_NoSnapWhenAlreadyEnabled verifies that if
// calendar_aligned is already true, no snap/UpdateBudget call occurs on update.
func TestUpdateCustomer_CalendarAligned_NoSnapWhenAlreadyEnabled(t *testing.T) {
	SetLogger(&mockLogger{})
	store := newMockCustomerStore()

	store.customers["cust-already"] = &configstoreTables.TableCustomer{
		ID:              "cust-already",
		Name:            "Umbrella",
		CalendarAligned: true, // already enabled
		Budgets: []configstoreTables.TableBudget{
			{
				ID:            "bud-already-1",
				MaxLimit:      300.0,
				ResetDuration: "1M",
				LastReset:     time.Now().AddDate(0, -1, 0),
				CurrentUsage:  42.0,
			},
			{
				ID:            "bud-already-2",
				MaxLimit:      800.0,
				ResetDuration: "1Y",
				LastReset:     time.Now().AddDate(-1, 0, 0),
				CurrentUsage:  10.0,
			},
		},
	}
	governanceManager := &mockCustomerGovernanceManager{}
	h := &GovernanceHandler{configStore: store, manager: governanceManager}

	body, _ := json.Marshal(map[string]any{"calendar_aligned": true})
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetBody(body)
	ctx.SetUserValue("customer_id", "cust-already")

	h.updateCustomer(ctx)

	if ctx.Response.StatusCode() != 200 {
		t.Fatalf("expected 200, got %d: %s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
	if len(store.updatedBudgets) != 0 {
		t.Errorf("expected no UpdateBudget call when calendar_aligned was already true, got %d", len(store.updatedBudgets))
	}
	// Adoption belongs to the switch-over only. A budget already on the calendar
	// grid must not be re-anchored on every unrelated config write, which would
	// keep pushing its boundary forward and stop it ever resetting.
	if governanceManager.adoptCalls != 0 {
		t.Errorf("alignment was already enabled, so no adoption should be requested; got %d calls", governanceManager.adoptCalls)
	}
}

// TestApplyVKGovernanceFromModelConfigs_PreservesDirectlyAttachedBudget is a
// regression test for BF-1497: VKs provisioned via an access profile / config.json
// carry their global budget directly (TableBudget.VirtualKeyID set, preloaded into
// vk.Budgets) and have no VK-scoped model config. Hydration must not wipe that
// budget when no model config matches.
func TestApplyVKGovernanceFromModelConfigs_PreservesDirectlyAttachedBudget(t *testing.T) {
	directBudget := configstoreTables.TableBudget{
		ID:            "bud-direct",
		MaxLimit:      2500.0,
		ResetDuration: "1M",
		VirtualKeyID:  schemas.Ptr("vk-ap"),
		CurrentUsage:  120.0,
	}
	directRL := &configstoreTables.TableRateLimit{ID: "rl-direct"}
	// A config.json-provisioned VK can also carry directly-attached per-provider
	// budgets (TableBudget.ProviderConfigID set), which must survive hydration too.
	pcBudget := configstoreTables.TableBudget{
		ID:               "bud-direct-pc",
		MaxLimit:         500.0,
		ResetDuration:    "1M",
		ProviderConfigID: schemas.Ptr(uint(7)),
	}
	vk := &configstoreTables.TableVirtualKey{
		ID:          "vk-ap",
		Budgets:     []configstoreTables.TableBudget{directBudget},
		RateLimit:   directRL,
		RateLimitID: schemas.Ptr("rl-direct"),
		ProviderConfigs: []configstoreTables.TableVirtualKeyProviderConfig{
			{Provider: "anthropic", Budgets: []configstoreTables.TableBudget{pcBudget}},
		},
	}

	// No VK-scoped model config exists for this VK.
	applyVKGovernanceFromModelConfigs(vk, map[string]*configstoreTables.TableModelConfig{}, nil)

	if len(vk.Budgets) != 1 || vk.Budgets[0].ID != "bud-direct" {
		t.Fatalf("directly attached budget was wiped: got %+v", vk.Budgets)
	}
	if vk.RateLimit != directRL || vk.RateLimitID == nil || *vk.RateLimitID != "rl-direct" {
		t.Errorf("directly attached rate limit was wiped: rl=%v id=%v", vk.RateLimit, vk.RateLimitID)
	}
	if len(vk.ProviderConfigs[0].Budgets) != 1 || vk.ProviderConfigs[0].Budgets[0].ID != "bud-direct-pc" {
		t.Errorf("directly attached per-provider budget was wiped: got %+v", vk.ProviderConfigs[0].Budgets)
	}
}

// TestUpdateVirtualKey_AdoptsStandaloneBudgetFromConfigJSON is a regression test for
// updating the budget of a VK provisioned from config.json. Such a VK carries its
// budget as a standalone row (TableBudget.VirtualKeyID set, no model config), and the
// first update adopts that row into a new VK-scoped model config. The adoption only
// moves the row to its new owner; it must not run TableBudget's BeforeSave hook,
// which validates a zero-value model and rejects it with
// "invalid reset duration format: ".
func TestUpdateVirtualKey_AdoptsStandaloneBudgetFromConfigJSON(t *testing.T) {
	SetLogger(&mockLogger{})
	ctx := context.Background()
	store := setupPricingOverrideHandlerStore(t)
	handler := &GovernanceHandler{configStore: store, manager: &budgetOverrideTestGovernanceManager{store: store}}

	const vkID = "vk-from-config"
	active := true
	vk := &configstoreTables.TableVirtualKey{
		ID:       vkID,
		Name:     "svc-from-config",
		Value:    *schemas.NewSecretVar("sk-bf-config-json-secret"),
		IsActive: &active,
	}
	require.NoError(t, store.CreateVirtualKey(ctx, vk))
	// The shape config.json provisioning writes: a budget owned directly by the VK.
	require.NoError(t, store.CreateBudget(ctx, &configstoreTables.TableBudget{
		ID:            "bud-from-config",
		MaxLimit:      100,
		ResetDuration: "1M",
		VirtualKeyID:  schemas.Ptr(vkID),
	}))

	updateCtx := newTestRequestCtx(`{"budgets":[{"max_limit":250,"reset_duration":"1M"}]}`)
	updateCtx.SetUserValue("vk_id", vkID)
	handler.updateVirtualKey(updateCtx)
	require.Equal(t, fasthttp.StatusOK, updateCtx.Response.StatusCode(), string(updateCtx.Response.Body()))

	persisted, err := store.GetVirtualKey(ctx, vkID)
	require.NoError(t, err)
	assert.Equal(t, "sk-bf-config-json-secret", persisted.Value.GetValue(), "the key value must not change")

	budgets, err := store.GetBudgets(ctx)
	require.NoError(t, err)
	var limits []float64
	for _, budget := range budgets {
		assert.Nil(t, budget.VirtualKeyID, "no budget is left owned directly by the VK after adoption: %+v", budget)
		limits = append(limits, budget.MaxLimit)
	}
	assert.Equal(t, []float64{250}, limits, "the VK keeps exactly one budget, at the new limit")
}

// TestApplyVKGovernanceFromModelConfigs_OverlaysModelConfigGovernance verifies the
// existing overlay path: when a VK-scoped model config owns the governance
// (TableBudget.ModelConfigID set, not preloaded onto the VK), hydration overlays it.
func TestApplyVKGovernanceFromModelConfigs_OverlaysModelConfigGovernance(t *testing.T) {
	mcBudget := configstoreTables.TableBudget{
		ID:            "bud-mc",
		MaxLimit:      999.0,
		ResetDuration: "1M",
		ModelConfigID: schemas.Ptr("mc-top"),
	}
	mcRL := &configstoreTables.TableRateLimit{ID: "rl-mc"}
	vk := &configstoreTables.TableVirtualKey{ID: "vk-sheet"}

	byKey := map[string]*configstoreTables.TableModelConfig{
		vkModelConfigIndexKey("vk-sheet", nil): {
			ID:          "mc-top",
			Budgets:     []configstoreTables.TableBudget{mcBudget},
			RateLimit:   mcRL,
			RateLimitID: schemas.Ptr("rl-mc"),
		},
	}

	applyVKGovernanceFromModelConfigs(vk, byKey, nil)

	if len(vk.Budgets) != 1 || vk.Budgets[0].ID != "bud-mc" {
		t.Fatalf("expected model-config budget overlaid, got %+v", vk.Budgets)
	}
	if vk.RateLimit != mcRL || vk.RateLimitID == nil || *vk.RateLimitID != "rl-mc" {
		t.Errorf("expected model-config rate limit overlaid, got rl=%v id=%v", vk.RateLimit, vk.RateLimitID)
	}
}

// newGovernanceProviderNameCtx builds a RequestCtx exactly as the fasthttp router
// would hand it to the handler: the {provider_name} path param is stored RAW
// (still percent-encoded), because the router does not decode path params. This
// is what exercises url.PathUnescape inside the handler.
func newGovernanceProviderNameCtx(encodedProviderName, body string) *fasthttp.RequestCtx {
	ctx := newTestRequestCtx(body)
	ctx.SetUserValue("provider_name", encodedProviderName)
	return ctx
}

// TestProviderGovernance_DecodesEncodedProviderName is a regression test for the
// 404 "Provider not found" that occurred when updating/deleting governance for a
// custom provider whose name contains a space (e.g. "OpenRouter Base"). The UI
// percent-encodes the name in the path ("OpenRouter%20Base"); the handler must
// url.PathUnescape it before matching against the stored provider name.
func TestProviderGovernance_DecodesEncodedProviderName(t *testing.T) {
	SetLogger(&mockLogger{})
	ctx := context.Background()
	store := setupPricingOverrideHandlerStore(t)
	handler := &GovernanceHandler{
		configStore: store,
		manager:     pricingOverrideTestGovernanceManager{},
	}

	// Seed a custom provider whose name contains a space.
	const providerName = "OpenRouter Base"
	const encodedName = "OpenRouter%20Base"
	if err := store.AddProvider(ctx, schemas.ModelProvider(providerName), configstore.ProviderConfig{}); err != nil {
		t.Fatalf("seed provider: %v", err)
	}

	// PUT a budget using the encoded name in the path param, exactly as the router
	// delivers it. Before the fix this returned 404 because "OpenRouter%20Base" was
	// compared raw against the stored name.
	putCtx := newGovernanceProviderNameCtx(encodedName, `{"budgets":[{"max_limit":10,"reset_duration":"1M"}],"calendar_aligned":false}`)
	handler.updateProviderGovernance(putCtx)
	if putCtx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("PUT status got %d, want 200; body=%s", putCtx.Response.StatusCode(), putCtx.Response.Body())
	}

	// The budget must be persisted against the decoded provider name.
	pn := providerName
	mc, err := store.GetModelConfig(ctx, configstoreTables.ModelConfigScopeGlobal, nil, configstoreTables.ModelConfigAllModels, &pn)
	if err != nil {
		t.Fatalf("expected persisted model config for %q, got err: %v", providerName, err)
	}
	if len(mc.Budgets) != 1 || mc.Budgets[0].MaxLimit != 10 {
		t.Fatalf("expected one budget with max_limit 10, got %+v", mc.Budgets)
	}

	// DELETE with the same encoded path param must also resolve and succeed.
	delCtx := newGovernanceProviderNameCtx(encodedName, "")
	handler.deleteProviderGovernance(delCtx)
	if delCtx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("DELETE status got %d, want 200; body=%s", delCtx.Response.StatusCode(), delCtx.Response.Body())
	}

	// The model config must actually be gone — a 200 alone could come from the
	// handler's idempotent ErrNotFound branch even if nothing was removed.
	if _, err := store.GetModelConfig(ctx, configstoreTables.ModelConfigScopeGlobal, nil, configstoreTables.ModelConfigAllModels, &pn); !errors.Is(err, configstore.ErrNotFound) {
		t.Fatalf("expected model config for %q to be removed (ErrNotFound), got err: %v", providerName, err)
	}
}

// TestProviderGovernance_UnknownProviderStill404 guards the inverse: a genuinely
// unknown provider must still 404, so the decode change didn't mask the check.
func TestProviderGovernance_UnknownProviderStill404(t *testing.T) {
	SetLogger(&mockLogger{})
	store := setupPricingOverrideHandlerStore(t)
	handler := &GovernanceHandler{
		configStore: store,
		manager:     pricingOverrideTestGovernanceManager{},
	}

	putCtx := newGovernanceProviderNameCtx("Nope%20Missing", `{"budgets":[{"max_limit":10,"reset_duration":"1M"}]}`)
	handler.updateProviderGovernance(putCtx)
	if putCtx.Response.StatusCode() != fasthttp.StatusNotFound {
		t.Fatalf("PUT unknown provider status got %d, want 404; body=%s", putCtx.Response.StatusCode(), putCtx.Response.Body())
	}
}

// providerGovernanceAdoptionManager records which budget IDs the provider
// governance handler asked to re-anchor onto the calendar grid. It reuses the
// pricing-override manager for everything else, including ReloadModelConfig,
// which returns no entity - the handler must not depend on the reload to know
// which windows to adopt.
type providerGovernanceAdoptionManager struct {
	pricingOverrideTestGovernanceManager
	adoptedBudgetIDs []string
	adoptCalls       int
}

func (m *providerGovernanceAdoptionManager) AdoptCalendarAlignmentInMemory(_ context.Context, _ BudgetUsageResetOwner, budgetIDs []string, _ []string) error {
	m.adoptCalls++
	m.adoptedBudgetIDs = append(m.adoptedBudgetIDs, budgetIDs...)
	return nil
}

// TestUpdateProviderGovernance_AdoptsReconciledBudgetsNotStaleOnes pins the
// contract that makes it safe for the adoption call to read mc.Budgets rather
// than a reloaded model config: reconcileModelConfigBudgets writes the
// reconciled set back onto mc, so by the time alignment is adopted, mc.Budgets
// holds the rows that actually exist.
//
// The switch-on request replaces a monthly budget with a quarterly one, so the
// same call deletes one row and creates another. Adoption must be addressed to
// the row that now exists. Addressed to the deleted one it is a silent no-op,
// and the newly created window is never anchored, so the next evaluation clears
// usage the operator was promised would carry over.
func TestUpdateProviderGovernance_AdoptsReconciledBudgetsNotStaleOnes(t *testing.T) {
	SetLogger(&mockLogger{})
	ctx := context.Background()
	store := setupPricingOverrideHandlerStore(t)
	manager := &providerGovernanceAdoptionManager{}
	handler := &GovernanceHandler{configStore: store, manager: manager}

	const providerName = "openai"
	require.NoError(t, store.AddProvider(ctx, schemas.ModelProvider(providerName), configstore.ProviderConfig{}))

	// A rolling monthly budget, alignment off.
	createCtx := newGovernanceProviderNameCtx(providerName, `{"budgets":[{"max_limit":10,"reset_duration":"1M"}],"calendar_aligned":false}`)
	handler.updateProviderGovernance(createCtx)
	require.Equal(t, fasthttp.StatusOK, createCtx.Response.StatusCode(),
		"seed PUT failed; body=%s", createCtx.Response.Body())
	require.Zero(t, manager.adoptCalls,
		"alignment was never switched on, so nothing should have been adopted yet")

	pn := providerName
	before, err := store.GetModelConfig(ctx, configstoreTables.ModelConfigScopeGlobal, nil, configstoreTables.ModelConfigAllModels, &pn)
	require.NoError(t, err)
	require.Len(t, before.Budgets, 1)
	staleBudgetID := before.Budgets[0].ID

	// Switch alignment on and swap the duration in the same request, so
	// reconciliation cannot match the existing row and must delete it and create
	// a replacement.
	switchCtx := newGovernanceProviderNameCtx(providerName, `{"budgets":[{"max_limit":25,"reset_duration":"1Q"}],"calendar_aligned":true}`)
	handler.updateProviderGovernance(switchCtx)
	require.Equal(t, fasthttp.StatusOK, switchCtx.Response.StatusCode(),
		"switch-on PUT failed; body=%s", switchCtx.Response.Body())

	after, err := store.GetModelConfig(ctx, configstoreTables.ModelConfigScopeGlobal, nil, configstoreTables.ModelConfigAllModels, &pn)
	require.NoError(t, err)
	require.Len(t, after.Budgets, 1)
	freshBudgetID := after.Budgets[0].ID
	require.NotEqual(t, staleBudgetID, freshBudgetID,
		"this test is only meaningful if reconciliation actually swapped the row")

	require.Equal(t, 1, manager.adoptCalls, "switching alignment on must adopt exactly once")
	assert.Equal(t, []string{freshBudgetID}, manager.adoptedBudgetIDs,
		"adoption must name the budget that survived reconciliation")
	assert.NotContains(t, manager.adoptedBudgetIDs, staleBudgetID,
		"adoption named the deleted budget, so the surviving window was left un-anchored")
}

// TestProviderGovernance_MalformedEncodingReturns400 locks in the fail-closed
// contract: when the provider name is not valid percent-encoding (e.g. a stray
// "%2"), url.PathUnescape fails and both handlers must respond 400 rather than
// matching against the raw string.
func TestProviderGovernance_MalformedEncodingReturns400(t *testing.T) {
	SetLogger(&mockLogger{})
	store := setupPricingOverrideHandlerStore(t)
	handler := &GovernanceHandler{
		configStore: store,
		manager:     pricingOverrideTestGovernanceManager{},
	}

	const malformedName = "OpenRouter%2"

	putCtx := newGovernanceProviderNameCtx(malformedName, `{"budgets":[{"max_limit":10,"reset_duration":"1M"}]}`)
	handler.updateProviderGovernance(putCtx)
	if putCtx.Response.StatusCode() != fasthttp.StatusBadRequest {
		t.Fatalf("PUT malformed encoding status got %d, want 400; body=%s", putCtx.Response.StatusCode(), putCtx.Response.Body())
	}

	delCtx := newGovernanceProviderNameCtx(malformedName, "")
	handler.deleteProviderGovernance(delCtx)
	if delCtx.Response.StatusCode() != fasthttp.StatusBadRequest {
		t.Fatalf("DELETE malformed encoding status got %d, want 400; body=%s", delCtx.Response.StatusCode(), delCtx.Response.Body())
	}
}

// newGovernanceTeamIDCtx builds a request whose team_id path param carries the
// raw (still percent-encoded) value, exactly as the fasthttp router delivers it
// (it matches on URI().PathOriginal(), so no decoding happens before the handler).
func newGovernanceTeamIDCtx(encodedTeamID, body string) *fasthttp.RequestCtx {
	ctx := newTestRequestCtx(body)
	ctx.SetUserValue("team_id", encodedTeamID)
	return ctx
}

// TestTeam_DecodesEncodedTeamID is a regression test for #3106: SCIM/IdP-synced
// team IDs containing spaces or other URL-sensitive characters are listable but
// individual GET/DELETE returned "404 Team not found". The router delivers the
// team_id path segment still percent-encoded, so the handler must url.PathUnescape
// it before the config-store lookup (mirrors the provider_name handling).
func TestTeam_DecodesEncodedTeamID(t *testing.T) {
	SetLogger(&mockLogger{})
	ctx := context.Background()
	store := setupPricingOverrideHandlerStore(t)
	handler := &GovernanceHandler{
		configStore: store,
		manager:     pricingOverrideTestGovernanceManager{},
	}

	cases := []struct {
		name    string
		teamID  string // stored (decoded) ID
		encoded string // what the router hands to the handler
	}{
		{"space", "SCIM Team Alpha", "SCIM%20Team%20Alpha"},
		{"punctuation", "Team (prod): eu-west", "Team%20%28prod%29%3A%20eu-west"},
		{"encoded-slash", "org/team/beta", "org%2Fteam%2Fbeta"},
		{"plus", "team+gamma", "team%2Bgamma"},
		{"unicode", "команда-δ", "%D0%BA%D0%BE%D0%BC%D0%B0%D0%BD%D0%B4%D0%B0-%CE%B4"},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			team := &configstoreTables.TableTeam{
				ID:   tc.teamID,
				Name: tc.name + "-" + string(rune('A'+i)), // Name has a unique index
			}
			if err := store.CreateTeam(ctx, team); err != nil {
				t.Fatalf("seed team %q: %v", tc.teamID, err)
			}

			// GET with the encoded path param must resolve the team.
			getCtx := newGovernanceTeamIDCtx(tc.encoded, "")
			handler.getTeam(getCtx)
			if getCtx.Response.StatusCode() != fasthttp.StatusOK {
				t.Fatalf("GET status got %d, want 200; body=%s", getCtx.Response.StatusCode(), getCtx.Response.Body())
			}
			var getResp struct {
				Team configstoreTables.TableTeam `json:"team"`
			}
			if err := json.Unmarshal(getCtx.Response.Body(), &getResp); err != nil {
				t.Fatalf("parse GET body: %v", err)
			}
			if getResp.Team.ID != tc.teamID {
				t.Fatalf("GET returned team id %q, want %q", getResp.Team.ID, tc.teamID)
			}

			// PUT with the encoded path param must resolve and apply the update.
			renamed := tc.name + "-renamed-" + string(rune('A'+i))
			putCtx := newGovernanceTeamIDCtx(tc.encoded, `{"name":"`+renamed+`"}`)
			handler.updateTeam(putCtx)
			if putCtx.Response.StatusCode() != fasthttp.StatusOK {
				t.Fatalf("PUT status got %d, want 200; body=%s", putCtx.Response.StatusCode(), putCtx.Response.Body())
			}
			updated, err := store.GetTeam(ctx, tc.teamID)
			if err != nil {
				t.Fatalf("re-fetch team %q after update: %v", tc.teamID, err)
			}
			if updated.Name != renamed {
				t.Fatalf("PUT did not apply: name %q, want %q", updated.Name, renamed)
			}

			// DELETE with the same encoded path param must resolve and succeed.
			delCtx := newGovernanceTeamIDCtx(tc.encoded, "")
			handler.deleteTeam(delCtx)
			if delCtx.Response.StatusCode() != fasthttp.StatusOK {
				t.Fatalf("DELETE status got %d, want 200; body=%s", delCtx.Response.StatusCode(), delCtx.Response.Body())
			}

			// The team must actually be gone — a 200 could otherwise come from an
			// idempotent ErrNotFound branch without deleting anything.
			if _, err := store.GetTeam(ctx, tc.teamID); !errors.Is(err, configstore.ErrNotFound) {
				t.Fatalf("expected team %q removed (ErrNotFound), got err: %v", tc.teamID, err)
			}
		})
	}
}

// TestTeam_MalformedEncodingReturns400 locks in the fail-closed contract: a team_id
// that is not valid percent-encoding (e.g. a stray "%2") must yield 400 rather than
// being matched raw against stored IDs.
func TestTeam_MalformedEncodingReturns400(t *testing.T) {
	SetLogger(&mockLogger{})
	store := setupPricingOverrideHandlerStore(t)
	handler := &GovernanceHandler{
		configStore: store,
		manager:     pricingOverrideTestGovernanceManager{},
	}

	const malformedID = "Team%2"

	getCtx := newGovernanceTeamIDCtx(malformedID, "")
	handler.getTeam(getCtx)
	if getCtx.Response.StatusCode() != fasthttp.StatusBadRequest {
		t.Fatalf("GET malformed encoding status got %d, want 400; body=%s", getCtx.Response.StatusCode(), getCtx.Response.Body())
	}

	putCtx := newGovernanceTeamIDCtx(malformedID, `{"name":"irrelevant"}`)
	handler.updateTeam(putCtx)
	if putCtx.Response.StatusCode() != fasthttp.StatusBadRequest {
		t.Fatalf("PUT malformed encoding status got %d, want 400; body=%s", putCtx.Response.StatusCode(), putCtx.Response.Body())
	}

	delCtx := newGovernanceTeamIDCtx(malformedID, "")
	handler.deleteTeam(delCtx)
	if delCtx.Response.StatusCode() != fasthttp.StatusBadRequest {
		t.Fatalf("DELETE malformed encoding status got %d, want 400; body=%s", delCtx.Response.StatusCode(), delCtx.Response.Body())
	}
}

// TestValidateBudgetResetConfig verifies the API layer rejects a quarter
// definition that cannot mean anything, rather than persisting a setting that
// silently does nothing.
func TestValidateBudgetResetConfig(t *testing.T) {
	testCases := []struct {
		name        string
		duration    string
		resetConfig *configstoreTables.BudgetResetConfig
		wantErr     string
	}{
		{
			name:     "quarterly with no config is valid",
			duration: "1Q",
		},
		{
			name:        "quarterly with a fiscal start is valid",
			duration:    "1Q",
			resetConfig: &configstoreTables.BudgetResetConfig{QuarterStartMonth: int(time.April)},
		},
		{
			name:        "monthly with a quarter config is rejected",
			duration:    "1M",
			resetConfig: &configstoreTables.BudgetResetConfig{QuarterStartMonth: int(time.April)},
			wantErr:     "reset_config is only valid on a quarterly reset duration",
		},
		{
			name:        "hourly with a quarter config is rejected",
			duration:    "1h",
			resetConfig: &configstoreTables.BudgetResetConfig{QuarterStartMonth: int(time.April)},
			wantErr:     "reset_config is only valid on a quarterly reset duration",
		},
		{
			name:        "month above december is rejected",
			duration:    "1Q",
			resetConfig: &configstoreTables.BudgetResetConfig{QuarterStartMonth: 13},
			wantErr:     "quarter_start_month must be between 1 and 12",
		},
		{
			name:        "negative month is rejected",
			duration:    "1Q",
			resetConfig: &configstoreTables.BudgetResetConfig{QuarterStartMonth: -3},
			wantErr:     "quarter_start_month must be between 1 and 12",
		},
		{
			name:        "zero month means unset and is accepted",
			duration:    "1Q",
			resetConfig: &configstoreTables.BudgetResetConfig{},
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			budget := &configstoreTables.TableBudget{
				MaxLimit:      100,
				ResetDuration: testCase.duration,
				ResetConfig:   testCase.resetConfig,
			}
			err := validateBudget(budget)
			if testCase.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), testCase.wantErr)
		})
	}
}

// TestNewBudgetFromRequestCarriesResetConfig guards the single constructor every
// reconciler shares. The field list is explicit, so a dropped field here is
// invisible: the row saves and the API returns it, and only the reset boundary
// is wrong.
func TestNewBudgetFromRequestCarriesResetConfig(t *testing.T) {
	req := CreateBudgetRequest{
		MaxLimit:      2500,
		ResetDuration: "1Q",
		ResetConfig:   &configstoreTables.BudgetResetConfig{QuarterStartMonth: int(time.February)},
	}

	budget := newBudgetFromRequest(req, false)
	require.NotNil(t, budget.ResetConfig)
	assert.Equal(t, int(time.February), budget.ResetConfig.QuarterStartMonth)
	assert.Equal(t, "1Q", budget.ResetDuration)
	assert.Equal(t, 2500.0, budget.MaxLimit)
	assert.Zero(t, budget.CurrentUsage)
	assert.NotEmpty(t, budget.ID)
}

// TestNewBudgetFromRequestSnapsToFiscalQuarter verifies a calendar-aligned
// quarterly budget starts its life on its own fiscal boundary rather than on
// plain calendar quarters.
func TestNewBudgetFromRequestSnapsToFiscalQuarter(t *testing.T) {
	req := CreateBudgetRequest{
		MaxLimit:      1000,
		ResetDuration: "1Q",
		ResetConfig:   &configstoreTables.BudgetResetConfig{QuarterStartMonth: int(time.February)},
	}

	budget := newBudgetFromRequest(req, true)

	want := configstoreTables.GetCalendarPeriodStart("1Q", time.Now(), time.February)
	assert.True(t, budget.LastReset.Equal(want),
		"got %s, want the February-start quarter boundary %s", budget.LastReset, want)
	assert.Equal(t, 1, budget.LastReset.Day(), "a quarter boundary is always the 1st")

	// Without calendar alignment the budget anchors on now, not on a boundary.
	rolling := newBudgetFromRequest(req, false)
	assert.False(t, rolling.LastReset.Equal(want))
}

// TestApplyResetConfigToExistingBudgetIsConfigOnly pins what this helper is and
// is not allowed to do.
//
// It copies the request's quarter definition onto the budget and touches nothing
// else. It must specifically NOT move LastReset onto the new fiscal boundary,
// even though that boundary has just changed: UpdateBudget carries LastReset and
// CurrentUsage forward from the stored row on every config write, so a boundary
// written here is silently discarded. An earlier version of this helper did move
// it, passed this file's unit tests, and still failed end to end.
//
// Convergence is the reset path's job instead. WindowStart reads the new quarter
// start as soon as this config lands, so a budget whose boundary has moved
// forward reads as due and the next reset tick stamps the new boundary through
// the runtime-owned path that is allowed to move it.
func TestApplyResetConfigToExistingBudgetIsConfigOnly(t *testing.T) {
	original := time.Date(2026, time.July, 1, 0, 0, 0, 0, time.UTC)
	budget := &configstoreTables.TableBudget{
		ID:                "budget-1",
		MaxLimit:          1000,
		ResetDuration:     "1Q",
		IsCalendarAligned: true,
		CurrentUsage:      400,
		LastReset:         original,
		ResetConfig:       &configstoreTables.BudgetResetConfig{QuarterStartMonth: int(time.January)},
	}

	applyResetConfigToExistingBudget(budget, CreateBudgetRequest{
		MaxLimit:      1000,
		ResetDuration: "1Q",
		ResetConfig:   &configstoreTables.BudgetResetConfig{QuarterStartMonth: int(time.February)},
	})

	require.NotNil(t, budget.ResetConfig)
	assert.Equal(t, int(time.February), budget.ResetConfig.QuarterStartMonth, "the quarter definition is config: the request wins")
	assert.True(t, budget.LastReset.Equal(original), "the config write must not move the reset boundary")
	assert.Equal(t, 400.0, budget.CurrentUsage, "the config write must not touch usage")
}

// TestApplyResetConfigToExistingBudgetClearsDefinition verifies dropping the
// quarter definition is propagated, so switching a budget off a quarterly window
// cannot leave a stale fiscal calendar behind.
func TestApplyResetConfigToExistingBudgetClearsDefinition(t *testing.T) {
	budget := &configstoreTables.TableBudget{
		ResetDuration: "1M",
		ResetConfig:   &configstoreTables.BudgetResetConfig{QuarterStartMonth: int(time.April)},
	}
	applyResetConfigToExistingBudget(budget, CreateBudgetRequest{ResetDuration: "1M"})
	assert.Nil(t, budget.ResetConfig)
}

// TestQuarterStartChangeMakesBudgetDue is the other half of the contract above:
// having declined to move the boundary, the change still has to take effect.
//
// Moving a January-start budget to a February start on 9 August leaves LastReset
// on 1 July while WindowStart becomes 1 August, so the budget reads as due and
// the next reset tick converges it. Without this the config write would be inert
// for up to three months.
func TestQuarterStartChangeMakesBudgetDue(t *testing.T) {
	now := time.Date(2026, time.August, 9, 12, 0, 0, 0, time.UTC)
	budget := &configstoreTables.TableBudget{
		ResetDuration:     "1Q",
		IsCalendarAligned: true,
		LastReset:         time.Date(2026, time.July, 1, 0, 0, 0, 0, time.UTC),
		ResetConfig:       &configstoreTables.BudgetResetConfig{QuarterStartMonth: int(time.January)},
	}
	require.False(t, budget.WindowStart(now).After(budget.LastReset), "not due before the change")

	applyResetConfigToExistingBudget(budget, CreateBudgetRequest{
		ResetDuration: "1Q",
		ResetConfig:   &configstoreTables.BudgetResetConfig{QuarterStartMonth: int(time.February)},
	})

	assert.Equal(t, time.Date(2026, time.August, 1, 0, 0, 0, 0, time.UTC), budget.WindowStart(now))
	assert.True(t, budget.WindowStart(now).After(budget.LastReset),
		"the budget must read as due so the reset path converges it onto the new fiscal boundary")
}

// TestBudgetLastResetUsesBudgetQuarterStart verifies the helper reads the
// budget's own definition. Passing a bare duration string, as it did before,
// would produce January quarters for every fiscal calendar.
func TestBudgetLastResetUsesBudgetQuarterStart(t *testing.T) {
	february := &configstoreTables.TableBudget{
		ResetDuration: "1Q",
		ResetConfig:   &configstoreTables.BudgetResetConfig{QuarterStartMonth: int(time.February)},
	}
	january := &configstoreTables.TableBudget{ResetDuration: "1Q"}

	got := budgetLastReset(true, february)
	assert.True(t, got.Equal(configstoreTables.GetCalendarPeriodStart("1Q", time.Now(), time.February)))

	// The two definitions disagree for eight months of the year; assert only that
	// each follows its own, since they coincide during the shared quarters.
	assert.True(t, budgetLastReset(true, january).Equal(
		configstoreTables.GetCalendarPeriodStart("1Q", time.Now(), time.January)))

	// A nil budget must not panic; callers reach this on the non-aligned path.
	assert.False(t, budgetLastReset(false, nil).IsZero())
	assert.False(t, budgetLastReset(true, nil).IsZero())
}

// TestApplyBusinessUnits covers the hook that names each virtual key's owning business unit on
// the read responses, the counterpart of the preloaded Team and Customer relations.
func TestApplyBusinessUnits(t *testing.T) {
	SetLogger(&mockLogger{})

	newVKs := func() []*configstoreTables.TableVirtualKey {
		return []*configstoreTables.TableVirtualKey{
			{ID: "vk-1", BusinessUnitID: new("bu-1")},
			{ID: "vk-2", BusinessUnitID: new("bu-1")},
			{ID: "vk-3", BusinessUnitID: new("bu-2")},
			{ID: "vk-4"},
		}
	}

	t.Run("names owners in one call over the distinct business units", func(t *testing.T) {
		var gotIDs [][]string
		h := &GovernanceHandler{
			virtualKeyBusinessUnitResolver: func(_ context.Context, ids []string) (map[string]*configstoreTables.VirtualKeyBusinessUnit, error) {
				gotIDs = append(gotIDs, ids)
				return map[string]*configstoreTables.VirtualKeyBusinessUnit{"bu-1": {ID: "bu-1", Name: "Payments"}}, nil
			},
		}
		vks := newVKs()
		h.applyBusinessUnits(context.Background(), vks)

		if len(gotIDs) != 1 || len(gotIDs[0]) != 2 || gotIDs[0][0] != "bu-1" || gotIDs[0][1] != "bu-2" {
			t.Fatalf("expected one call with the distinct business units, got %#v", gotIDs)
		}
		for _, vk := range vks[:2] {
			if vk.BusinessUnit == nil || vk.BusinessUnit.Name != "Payments" {
				t.Fatalf("expected %s to name its business unit, got %#v", vk.ID, vk.BusinessUnit)
			}
		}
		if vks[2].BusinessUnit != nil || vks[3].BusinessUnit != nil {
			t.Fatalf("expected unknown and unowned keys to carry no business unit, got %#v / %#v", vks[2].BusinessUnit, vks[3].BusinessUnit)
		}
	})

	t.Run("no-ops without a resolver or when the resolver fails", func(t *testing.T) {
		failing := &GovernanceHandler{
			virtualKeyBusinessUnitResolver: func(_ context.Context, _ []string) (map[string]*configstoreTables.VirtualKeyBusinessUnit, error) {
				return nil, errors.New("boom")
			},
		}
		for _, h := range []*GovernanceHandler{{}, failing} {
			vks := newVKs()
			h.applyBusinessUnits(context.Background(), vks)
			for _, vk := range vks {
				if vk.BusinessUnit != nil {
					t.Fatalf("expected no business unit, got %#v", vk.BusinessUnit)
				}
			}
		}
	})
}

// TestApplyAssignees covers the hook that puts each virtual key's assigned user on
// the read responses. Before it existed the assignee was only reachable through a
// per-key endpoint, so the CSV export - which cannot issue one request per row -
// left the "Assigned To" column blank for every user-assigned key.
func TestApplyAssignees(t *testing.T) {
	SetLogger(&mockLogger{})

	newVKs := func() []*configstoreTables.TableVirtualKey {
		return []*configstoreTables.TableVirtualKey{
			{ID: "vk-1", Name: "One"},
			{ID: "vk-2", Name: "Two"},
		}
	}

	t.Run("fills in assignees in one batched call", func(t *testing.T) {
		var gotIDs [][]string
		h := &GovernanceHandler{
			virtualKeyAssigneeResolver: func(_ context.Context, vkIDs []string) (map[string]*configstoreTables.AssignedUser, error) {
				gotIDs = append(gotIDs, vkIDs)
				return map[string]*configstoreTables.AssignedUser{
					"vk-1": {ID: "user-1", Name: "Ada", Email: "ada@example.com"},
				}, nil
			},
		}
		vks := newVKs()
		h.applyAssignees(context.Background(), vks)

		// One call for the whole page, not one per key.
		if len(gotIDs) != 1 {
			t.Fatalf("expected a single resolver call, got %d", len(gotIDs))
		}
		if len(gotIDs[0]) != 2 || gotIDs[0][0] != "vk-1" || gotIDs[0][1] != "vk-2" {
			t.Fatalf("expected both VK ids in one call, got %#v", gotIDs[0])
		}
		if vks[0].AssignedUser == nil || vks[0].AssignedUser.Email != "ada@example.com" {
			t.Fatalf("expected vk-1 to carry its assignee, got %#v", vks[0].AssignedUser)
		}
		// A key the resolver did not mention is unassigned, not stale.
		if vks[1].AssignedUser != nil {
			t.Fatalf("expected vk-2 to have no assignee, got %#v", vks[1].AssignedUser)
		}
		// Both keys carry a settled answer, so both serialize assigned_user.
		for _, vk := range vks {
			if !vk.AssigneeResolved {
				t.Fatalf("expected %s to be marked resolved after a successful lookup", vk.ID)
			}
		}
	})

	t.Run("no-ops without a resolver", func(t *testing.T) {
		h := &GovernanceHandler{}
		vks := newVKs()
		h.applyAssignees(context.Background(), vks)
		for _, vk := range vks {
			if vk.AssignedUser != nil {
				t.Fatalf("expected no assignee in OSS, got %#v", vk.AssignedUser)
			}
			// OSS has no VK-user link at all, so "nobody is assigned" is a settled
			// answer, not an unknown one: the UI must not refetch what cannot exist.
			if !vk.AssigneeResolved {
				t.Fatalf("expected %s to be marked resolved in OSS", vk.ID)
			}
		}
	})

	t.Run("degrades to no assignee when the resolver fails", func(t *testing.T) {
		h := &GovernanceHandler{
			virtualKeyAssigneeResolver: func(_ context.Context, _ []string) (map[string]*configstoreTables.AssignedUser, error) {
				return nil, errors.New("boom")
			},
		}
		vks := newVKs()
		h.applyAssignees(context.Background(), vks)
		// One degraded column beats a failed page.
		for _, vk := range vks {
			if vk.AssignedUser != nil {
				t.Fatalf("expected no assignee after a resolver error, got %#v", vk.AssignedUser)
			}
			// But the column degrades to "unknown", not to "unassigned": leaving these
			// marked resolved would serialize null and make the UI show "-" for a key
			// that does have an assignee, instead of falling back to a per-key lookup.
			if vk.AssigneeResolved {
				t.Fatalf("expected %s to stay unresolved after a resolver error", vk.ID)
			}
		}
	})

	t.Run("skips the resolver for an empty page", func(t *testing.T) {
		called := false
		h := &GovernanceHandler{
			virtualKeyAssigneeResolver: func(_ context.Context, _ []string) (map[string]*configstoreTables.AssignedUser, error) {
				called = true
				return nil, nil
			},
		}
		h.applyAssignees(context.Background(), nil)
		if called {
			t.Fatal("expected no resolver call for an empty page")
		}
	})
}

// TestUpdateVirtualKey_PutWithoutKeyIDsPreservesKeyAssociations is the regression
// for the GET -> edit -> PUT round-trip dropping key associations: the GET
// response carries allow_all_keys/keys but not key_ids, so a client that echoes
// the config back with only another field changed silently flips AllowAllKeys to
// false and detaches every key (issue #7347). An omitted key_ids must leave the
// existing associations untouched; only an explicit list (including []) changes
// them.
func TestUpdateVirtualKey_PutWithoutKeyIDsPreservesKeyAssociations(t *testing.T) {
	SetLogger(&mockLogger{})
	store := setupPricingOverrideHandlerStore(t)
	manager := &budgetOverrideTestGovernanceManager{store: store}
	handler := &GovernanceHandler{configStore: store, manager: manager}
	ctx := context.Background()

	const providerName = "openai"
	require.NoError(t, store.AddProvider(ctx, schemas.ModelProvider(providerName), configstore.ProviderConfig{}))

	// Seed one provider key so the explicit-list case has something to attach.
	require.NoError(t, store.CreateProviderKey(ctx, schemas.ModelProvider(providerName), schemas.Key{
		ID:    "key-a",
		Name:  "key-a",
		Value: *schemas.NewSecretVar("sk-test-a"),
	}))

	newVK := func(t *testing.T, id string, allowAll bool, keys []configstoreTables.TableKey) *configstoreTables.TableVirtualKey {
		t.Helper()
		active := true
		vk := &configstoreTables.TableVirtualKey{
			ID:       id,
			Name:     id,
			Value:    *schemas.NewSecretVar("sk-bf-" + id),
			IsActive: &active,
		}
		require.NoError(t, store.CreateVirtualKey(ctx, vk))
		pc := &configstoreTables.TableVirtualKeyProviderConfig{
			VirtualKeyID:  vk.ID,
			Provider:      providerName,
			AllowedModels: schemas.WhiteList{"*"},
			AllowAllKeys:  allowAll,
			Keys:          keys,
		}
		require.NoError(t, store.CreateVirtualKeyProviderConfig(ctx, pc))
		return vk
	}

	putVK := func(t *testing.T, vkID, body string) *fasthttp.RequestCtx {
		t.Helper()
		putCtx := newTestRequestCtx(body)
		putCtx.SetUserValue("vk_id", vkID)
		handler.updateVirtualKey(putCtx)
		require.Equal(t, fasthttp.StatusOK, putCtx.Response.StatusCode(), "PUT body=%s resp=%s", body, putCtx.Response.Body())
		return putCtx
	}

	providerConfigOf := func(t *testing.T, vkID string) *configstoreTables.TableVirtualKeyProviderConfig {
		t.Helper()
		vk, err := store.GetVirtualKey(ctx, vkID)
		require.NoError(t, err)
		require.Len(t, vk.ProviderConfigs, 1)
		return &vk.ProviderConfigs[0]
	}

	// Case 1: allow_all_keys=true survives a PUT that omits key_ids entirely.
	vk1 := newVK(t, "vk-roundtrip-allowall", true, nil)
	pc1 := providerConfigOf(t, vk1.ID)
	putVK(t, vk1.ID, fmt.Sprintf(
		`{"description":"edited via GET->PUT","is_active":true,"provider_configs":[{"id":%d,"provider":"%s","allowed_models":["*"]}]}`,
		pc1.ID, providerName))
	got := providerConfigOf(t, vk1.ID)
	require.True(t, got.AllowAllKeys, "omitted key_ids wiped allow_all_keys")

	// Case 2: explicit key list survives a PUT that omits key_ids.
	keys, err := store.GetKeysByIDs(ctx, []string{"key-a"})
	require.NoError(t, err)
	require.Len(t, keys, 1)
	vk2 := newVK(t, "vk-roundtrip-keys", false, keys)
	pc2 := providerConfigOf(t, vk2.ID)
	putVK(t, vk2.ID, fmt.Sprintf(
		`{"description":"edited via GET->PUT","is_active":true,"provider_configs":[{"id":%d,"provider":"%s","allowed_models":["*"]}]}`,
		pc2.ID, providerName))
	got2 := providerConfigOf(t, vk2.ID)
	require.False(t, got2.AllowAllKeys)
	require.Len(t, got2.Keys, 1, "omitted key_ids detached the existing key")
	require.Equal(t, "key-a", got2.Keys[0].KeyID)

	// Case 3: an explicit key_ids list still replaces the associations, and an
	// explicit empty list still clears them - omitted is not the same as empty.
	putVK(t, vk1.ID, fmt.Sprintf(
		`{"is_active":true,"provider_configs":[{"id":%d,"provider":"%s","allowed_models":["*"],"key_ids":[]}]}`,
		pc1.ID, providerName))
	got3 := providerConfigOf(t, vk1.ID)
	require.False(t, got3.AllowAllKeys, "explicit empty key_ids must still deny-all")
	require.Empty(t, got3.Keys)

	putVK(t, vk1.ID, fmt.Sprintf(
		`{"is_active":true,"provider_configs":[{"id":%d,"provider":"%s","allowed_models":["*"],"key_ids":["key-a"]}]}`,
		pc1.ID, providerName))
	got4 := providerConfigOf(t, vk1.ID)
	require.False(t, got4.AllowAllKeys)
	require.Len(t, got4.Keys, 1)
	require.Equal(t, "key-a", got4.Keys[0].KeyID)
}

// TestVirtualKeyProviderConfigWeight_RejectsNegative pins that no virtual key write path stores a
// negative provider-config weight. Load balancing draws a provider by its share of the summed
// weights, and a negative weight pulls the sum below the draw, so the pick fell through to the
// first configured provider whatever the weights said. A null weight opts the provider out of load
// balancing and zero is a weight that is never drawn; both stay accepted.
func TestVirtualKeyProviderConfigWeight_RejectsNegative(t *testing.T) {
	SetLogger(&mockLogger{})
	store := setupPricingOverrideHandlerStore(t)
	handler := &GovernanceHandler{configStore: store, manager: &budgetOverrideTestGovernanceManager{store: store}}
	ctx := context.Background()
	require.NoError(t, store.AddProvider(ctx, schemas.OpenAI, configstore.ProviderConfig{}))
	require.NoError(t, store.AddProvider(ctx, schemas.Anthropic, configstore.ProviderConfig{}))

	create := func(t *testing.T, name, weight string) *fasthttp.RequestCtx {
		t.Helper()
		c := newTestRequestCtx(fmt.Sprintf(`{"name":%q,"provider_configs":[{"provider":"openai","allowed_models":["*"],"weight":%s}]}`, name, weight))
		handler.createVirtualKey(c)
		return c
	}
	for _, tc := range []struct {
		weight     string
		wantStatus int
	}{
		{"-1", fasthttp.StatusBadRequest},
		{"0", fasthttp.StatusOK},
		{"0.5", fasthttp.StatusOK},
		{"null", fasthttp.StatusOK},
	} {
		c := create(t, "vk-weight-"+tc.weight, tc.weight)
		require.Equal(t, tc.wantStatus, c.Response.StatusCode(), "create with weight %s: resp=%s", tc.weight, c.Response.Body())
		if tc.wantStatus == fasthttp.StatusBadRequest {
			require.Contains(t, string(c.Response.Body()), "weight", "the error must name the weight")
		}
	}

	c := create(t, "vk-weight-update", "1")
	require.Equal(t, fasthttp.StatusOK, c.Response.StatusCode(), "create resp=%s", c.Response.Body())
	var created struct {
		VirtualKey struct {
			ID              string `json:"id"`
			ProviderConfigs []struct {
				ID uint `json:"id"`
			} `json:"provider_configs"`
		} `json:"virtual_key"`
	}
	require.NoError(t, json.Unmarshal(c.Response.Body(), &created))
	require.Len(t, created.VirtualKey.ProviderConfigs, 1)
	pcID := created.VirtualKey.ProviderConfigs[0].ID

	for name, body := range map[string]string{
		"an existing config to a negative weight": fmt.Sprintf(`{"provider_configs":[{"id":%d,"provider":"openai","allowed_models":["*"],"weight":-0.5}]}`, pcID),
		"a new config with a negative weight":     fmt.Sprintf(`{"provider_configs":[{"id":%d,"provider":"openai","allowed_models":["*"],"weight":1},{"provider":"anthropic","allowed_models":["*"],"weight":-1}]}`, pcID),
	} {
		put := newTestRequestCtx(body)
		put.SetUserValue("vk_id", created.VirtualKey.ID)
		handler.updateVirtualKey(put)
		require.Equal(t, fasthttp.StatusBadRequest, put.Response.StatusCode(), "update %s: resp=%s", name, put.Response.Body())
		require.Contains(t, string(put.Response.Body()), "weight", "update %s: the error must name the weight", name)
	}

	stored, err := store.GetVirtualKey(ctx, created.VirtualKey.ID)
	require.NoError(t, err)
	require.Len(t, stored.ProviderConfigs, 1, "a rejected update must not add a provider config")
	require.NotNil(t, stored.ProviderConfigs[0].Weight)
	require.Equal(t, 1.0, *stored.ProviderConfigs[0].Weight, "a rejected update must not change the stored weight")
}

// expiryCleanupTestStore backs the cleanup job tests with in-memory keys and
// records which ones were deleted.
type expiryCleanupTestStore struct {
	configstore.ConfigStore
	keys    map[string]*configstoreTables.TableVirtualKey
	listErr error
	// scanOverride, when set, replaces the scan result so a test can present a
	// stale candidate list.
	scanOverride []configstoreTables.TableVirtualKey
	// staleReads, when set, is what GetVirtualKey returns for an id: the row as it was
	// before an update committed, while keys holds the committed state.
	staleReads map[string]*configstoreTables.TableVirtualKey
	deleted    []string
	inFlight   *configstoreTables.TableSidekiqJob
}

func (s *expiryCleanupTestStore) ListExpiredVirtualKeysForDeletion(_ context.Context, now time.Time, includeUnset bool) ([]configstoreTables.TableVirtualKey, error) {
	if s.listErr != nil {
		return nil, s.listErr
	}
	if s.scanOverride != nil {
		return s.scanOverride, nil
	}
	var out []configstoreTables.TableVirtualKey
	for _, vk := range s.keys {
		if !vk.IsExpiredAt(now) {
			continue
		}
		if vk.DeletesAfterExpire(includeUnset) {
			out = append(out, configstoreTables.TableVirtualKey{ID: vk.ID, Name: vk.Name, ExpiresAt: vk.ExpiresAt, DeleteAfterExpire: vk.DeleteAfterExpire})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (s *expiryCleanupTestStore) GetVirtualKey(_ context.Context, id string) (*configstoreTables.TableVirtualKey, error) {
	if stale, ok := s.staleReads[id]; ok {
		copied := *stale
		return &copied, nil
	}
	vk, ok := s.keys[id]
	if !ok {
		return nil, configstore.ErrNotFound
	}
	copied := *vk
	return &copied, nil
}

// DeleteVirtualKey deletes the key and records it.
func (s *expiryCleanupTestStore) DeleteVirtualKey(_ context.Context, id string, _ ...*gorm.DB) error {
	if _, ok := s.keys[id]; !ok {
		return configstore.ErrNotFound
	}
	delete(s.keys, id)
	s.deleted = append(s.deleted, id)
	return nil
}

// DeleteExpiredVirtualKey deletes and records the key when it is expired and eligible, and returns a
// nil row otherwise.
func (s *expiryCleanupTestStore) DeleteExpiredVirtualKey(_ context.Context, id string, now time.Time, includeUnset bool) (*configstoreTables.TableVirtualKey, error) {
	vk, ok := s.keys[id]
	if !ok {
		return nil, configstore.ErrNotFound
	}
	if !vk.IsExpiredAt(now) || !vk.DeletesAfterExpire(includeUnset) {
		return nil, nil
	}
	delete(s.keys, id)
	s.deleted = append(s.deleted, id)
	copied := *vk
	return &copied, nil
}

func (s *expiryCleanupTestStore) GetInFlightSidekiqJobByKind(_ context.Context, _ string) (*configstoreTables.TableSidekiqJob, error) {
	return s.inFlight, nil
}

// expiryCleanupTestManager records in-memory removals.
type expiryCleanupTestManager struct {
	GovernanceManager
	removed []string
}

// RemoveVirtualKey records the removed key.
func (m *expiryCleanupTestManager) RemoveVirtualKey(_ context.Context, id string) error {
	m.removed = append(m.removed, id)
	return nil
}

func newExpiryCleanupHandler(t testing.TB, now time.Time, keys ...*configstoreTables.TableVirtualKey) (*GovernanceHandler, *expiryCleanupTestStore, *expiryCleanupTestManager, *[]schemas.NotificationInput) {
	store := &expiryCleanupTestStore{keys: map[string]*configstoreTables.TableVirtualKey{}}
	for _, vk := range keys {
		store.keys[vk.ID] = vk
	}
	manager := &expiryCleanupTestManager{}
	published := &[]schemas.NotificationInput{}
	h := &GovernanceHandler{
		configStore: store,
		manager:     manager,
		live:        livestoretest.Loaded(t),
		now:         func() time.Time { return now },
		notify: func(_ context.Context, input schemas.NotificationInput) (*schemas.Notification, error) {
			*published = append(*published, input)
			return &schemas.Notification{}, nil
		},
	}
	return h, store, manager, published
}

func TestVKExpiryCleanupJobID_OnePerUTCDay(t *testing.T) {
	morning := time.Date(2026, 9, 24, 1, 0, 0, 0, time.UTC)
	evening := time.Date(2026, 9, 24, 23, 59, 0, 0, time.UTC)
	nextDay := time.Date(2026, 9, 25, 0, 0, 0, 0, time.UTC)
	assert.Equal(t, vkExpiryCleanupJobID(morning), vkExpiryCleanupJobID(evening))
	assert.NotEqual(t, vkExpiryCleanupJobID(morning), vkExpiryCleanupJobID(nextDay))
	// Local zones must not shift the bucket.
	ist := time.FixedZone("IST", 5*3600+1800)
	assert.Equal(t, vkExpiryCleanupJobID(morning), vkExpiryCleanupJobID(morning.In(ist)))
}

func TestRunVKExpiryCleanupJob_DeletesFlaggedExpiredKeysAndNotifiesOnce(t *testing.T) {
	SetLogger(&mockLogger{})
	now := time.Date(2026, 9, 24, 12, 0, 0, 0, time.UTC)
	past := now.Add(-time.Hour)
	future := now.Add(time.Hour)
	inactive := false
	h, store, manager, published := newExpiryCleanupHandler(t, now,
		&configstoreTables.TableVirtualKey{ID: "vk-a", Name: "alpha", ExpiresAt: &past, DeleteAfterExpire: schemas.Ptr(true)},
		&configstoreTables.TableVirtualKey{ID: "vk-b", Name: "beta", ExpiresAt: &past, DeleteAfterExpire: schemas.Ptr(true), IsActive: &inactive},
		&configstoreTables.TableVirtualKey{ID: "vk-c", Name: "gamma", ExpiresAt: &past},
		&configstoreTables.TableVirtualKey{ID: "vk-d", Name: "delta", ExpiresAt: &future, DeleteAfterExpire: schemas.Ptr(true)},
	)

	var checkpoints []string
	meta, err := h.runVKExpiryCleanupJob(context.Background(), configstoreTables.TableSidekiqJob{Metadata: "{}"}, func(m string) error {
		checkpoints = append(checkpoints, m)
		return nil
	})
	require.NoError(t, err)

	assert.ElementsMatch(t, []string{"vk-a", "vk-b"}, store.deleted)
	assert.ElementsMatch(t, []string{"vk-a", "vk-b"}, manager.removed)
	assert.Len(t, checkpoints, 2, "one checkpoint per handled key")

	var final vkExpiryCleanupMeta
	require.NoError(t, json.Unmarshal([]byte(meta), &final))
	assert.ElementsMatch(t, []string{"alpha", "beta"}, final.Deleted)
	assert.Empty(t, final.Failed)
	assert.ElementsMatch(t, []string{"vk-a", "vk-b"}, final.HandledIDs)

	require.Len(t, *published, 1)
	n := (*published)[0]
	assert.Equal(t, schemas.NotificationSeveritySuccess, n.Severity)
	assert.Equal(t, schemas.NotificationAudienceAll, n.Audience)
	assert.Equal(t, "Expired virtual keys deleted", n.Title)
	assert.Equal(t, "Deleted 2 expired virtual keys.", n.Message)
	assert.Equal(t, vkExpiryCleanupActionPath, n.ActionPath)
	assert.NotEmpty(t, n.ActionLabel)
}

func TestRunVKExpiryCleanupJob_NothingToDeleteStaysSilent(t *testing.T) {
	SetLogger(&mockLogger{})
	now := time.Date(2026, 9, 24, 12, 0, 0, 0, time.UTC)
	past := now.Add(-time.Hour)
	h, store, manager, published := newExpiryCleanupHandler(t, now,
		&configstoreTables.TableVirtualKey{ID: "vk-unflagged", Name: "unflagged", ExpiresAt: &past},
	)

	_, err := h.runVKExpiryCleanupJob(context.Background(), configstoreTables.TableSidekiqJob{}, func(string) error { return nil })
	require.NoError(t, err)
	assert.Empty(t, store.deleted)
	assert.Empty(t, manager.removed)
	assert.Empty(t, *published, "no notification when nothing was deleted")
}

func TestRunVKExpiryCleanupJob_SkipsKeysChangedSinceScan(t *testing.T) {
	SetLogger(&mockLogger{})
	now := time.Date(2026, 9, 24, 12, 0, 0, 0, time.UTC)
	past := now.Add(-time.Hour)
	future := now.Add(time.Hour)
	h, store, manager, published := newExpiryCleanupHandler(t, now,
		&configstoreTables.TableVirtualKey{ID: "vk-extended", Name: "extended", ExpiresAt: &future, DeleteAfterExpire: schemas.Ptr(true)},
		&configstoreTables.TableVirtualKey{ID: "vk-unflagged", Name: "unflagged", ExpiresAt: &past},
	)
	// The scan ran before the user extended one key and cleared the other's flag.
	store.scanOverride = []configstoreTables.TableVirtualKey{
		{ID: "vk-extended", Name: "extended", ExpiresAt: &past, DeleteAfterExpire: schemas.Ptr(true)},
		{ID: "vk-unflagged", Name: "unflagged", ExpiresAt: &past, DeleteAfterExpire: schemas.Ptr(true)},
		{ID: "vk-gone", Name: "gone", ExpiresAt: &past, DeleteAfterExpire: schemas.Ptr(true)},
	}

	_, err := h.runVKExpiryCleanupJob(context.Background(), configstoreTables.TableSidekiqJob{}, func(string) error { return nil })
	require.NoError(t, err)
	assert.Empty(t, store.deleted)
	assert.Empty(t, manager.removed)
	assert.Empty(t, *published)
}

func TestRunVKExpiryCleanupJob_UpdateCommittedAfterRecheckKeepsKey(t *testing.T) {
	SetLogger(&mockLogger{})
	now := time.Date(2026, 9, 24, 12, 0, 0, 0, time.UTC)
	past := now.Add(-time.Hour)
	// The operator cleared the flag; the commit landed after the job's own read.
	h, store, manager, published := newExpiryCleanupHandler(t, now,
		&configstoreTables.TableVirtualKey{ID: "vk-kept", Name: "kept", ExpiresAt: &past, DeleteAfterExpire: schemas.Ptr(false)},
	)
	store.scanOverride = []configstoreTables.TableVirtualKey{
		{ID: "vk-kept", Name: "kept", ExpiresAt: &past, DeleteAfterExpire: schemas.Ptr(true)},
	}
	store.staleReads = map[string]*configstoreTables.TableVirtualKey{
		"vk-kept": {ID: "vk-kept", Name: "kept", ExpiresAt: &past, DeleteAfterExpire: schemas.Ptr(true)},
	}

	meta, err := h.runVKExpiryCleanupJob(context.Background(), configstoreTables.TableSidekiqJob{}, func(string) error { return nil })
	require.NoError(t, err)
	assert.Empty(t, store.deleted, "eligibility must be decided under the delete's row lock")
	assert.Empty(t, manager.removed)
	assert.Empty(t, *published)
	var final vkExpiryCleanupMeta
	require.NoError(t, json.Unmarshal([]byte(meta), &final))
	assert.Empty(t, final.Deleted)
}

func TestRunVKExpiryCleanupJob_CheckpointErrorFailsJobWithProgress(t *testing.T) {
	SetLogger(&mockLogger{})
	now := time.Date(2026, 9, 24, 12, 0, 0, 0, time.UTC)
	past := now.Add(-time.Hour)
	h, store, _, published := newExpiryCleanupHandler(t, now,
		&configstoreTables.TableVirtualKey{ID: "vk-a", Name: "alpha", ExpiresAt: &past, DeleteAfterExpire: schemas.Ptr(true)},
		&configstoreTables.TableVirtualKey{ID: "vk-b", Name: "beta", ExpiresAt: &past, DeleteAfterExpire: schemas.Ptr(true)},
	)
	checkpointErr := errors.New("lost ownership")

	meta, err := h.runVKExpiryCleanupJob(context.Background(), configstoreTables.TableSidekiqJob{}, func(string) error { return checkpointErr })
	require.ErrorIs(t, err, checkpointErr, "a failed checkpoint must fail the job so sidekiq persists the metadata")
	assert.Equal(t, []string{"vk-a"}, store.deleted, "no further keys after a failed checkpoint")
	assert.Empty(t, *published)
	// The returned metadata carries the deletion the checkpoint failed to persist.
	var final vkExpiryCleanupMeta
	require.NoError(t, json.Unmarshal([]byte(meta), &final))
	assert.Equal(t, []string{"alpha"}, final.Deleted)
	assert.Equal(t, []string{"vk-a"}, final.HandledIDs)
}

func TestRunVKExpiryCleanupJob_ResumesWithoutRepeatingHandledKeys(t *testing.T) {
	SetLogger(&mockLogger{})
	now := time.Date(2026, 9, 24, 12, 0, 0, 0, time.UTC)
	past := now.Add(-time.Hour)
	h, store, manager, published := newExpiryCleanupHandler(t, now,
		&configstoreTables.TableVirtualKey{ID: "vk-done", Name: "done", ExpiresAt: &past, DeleteAfterExpire: schemas.Ptr(true)},
		&configstoreTables.TableVirtualKey{ID: "vk-todo", Name: "todo", ExpiresAt: &past, DeleteAfterExpire: schemas.Ptr(true)},
	)
	// A re-claimed job carries the cursor from the crashed attempt.
	resume := vkExpiryCleanupMeta{Deleted: []string{"done"}, HandledIDs: []string{"vk-done"}}
	metaJSON, err := json.Marshal(resume)
	require.NoError(t, err)

	meta, err := h.runVKExpiryCleanupJob(context.Background(), configstoreTables.TableSidekiqJob{Metadata: string(metaJSON)}, func(string) error { return nil })
	require.NoError(t, err)
	assert.Equal(t, []string{"vk-todo"}, store.deleted, "already handled key must not be deleted again")
	assert.Equal(t, []string{"vk-todo"}, manager.removed)

	var final vkExpiryCleanupMeta
	require.NoError(t, json.Unmarshal([]byte(meta), &final))
	assert.Equal(t, []string{"done", "todo"}, final.Deleted)
	require.Len(t, *published, 1)
	assert.Contains(t, (*published)[0].Message, "Deleted 2 expired virtual keys")
}

func TestRunVKExpiryCleanupJob_ListErrorFailsJob(t *testing.T) {
	SetLogger(&mockLogger{})
	now := time.Date(2026, 9, 24, 12, 0, 0, 0, time.UTC)
	h, store, _, published := newExpiryCleanupHandler(t, now)
	store.listErr = errors.New("db down")

	_, err := h.runVKExpiryCleanupJob(context.Background(), configstoreTables.TableSidekiqJob{}, func(string) error { return nil })
	require.Error(t, err)
	assert.Empty(t, *published)
}

func TestVKExpiryCleanupNotification_CountsOnly(t *testing.T) {
	n := vkExpiryCleanupNotification(vkExpiryCleanupMeta{Deleted: []string{"alpha"}, Failed: []string{"stuck", "jammed"}})
	assert.Equal(t, schemas.NotificationSeverityWarning, n.Severity)
	assert.Equal(t, "Deleted 1 expired virtual key. 2 could not be deleted.", n.Message)
}

func TestVirtualKeyDeleteAfterExpire_APIValidation(t *testing.T) {
	SetLogger(&mockLogger{})
	store := setupPricingOverrideHandlerStore(t)
	manager := &budgetOverrideTestGovernanceManager{store: store}
	handler := &GovernanceHandler{configStore: store, manager: manager}
	ctx := context.Background()

	// Create: the flag without an expiry is rejected.
	postCtx := newTestRequestCtx(`{"name":"no-expiry","delete_after_expire":true}`)
	handler.createVirtualKey(postCtx)
	require.Equal(t, fasthttp.StatusBadRequest, postCtx.Response.StatusCode(), "body=%s", postCtx.Response.Body())
	assert.Contains(t, string(postCtx.Response.Body()), "delete_after_expire requires expires_at")

	// Create: the flag with an expiry is persisted.
	future := time.Now().UTC().Add(2 * time.Hour).Format(time.RFC3339)
	postCtx = newTestRequestCtx(fmt.Sprintf(`{"name":"with-expiry","expires_at":%q,"delete_after_expire":true}`, future))
	handler.createVirtualKey(postCtx)
	require.Equal(t, fasthttp.StatusOK, postCtx.Response.StatusCode(), "body=%s", postCtx.Response.Body())
	var created struct {
		VirtualKey configstoreTables.TableVirtualKey `json:"virtual_key"`
	}
	require.NoError(t, json.Unmarshal(postCtx.Response.Body(), &created))
	require.NotEmpty(t, created.VirtualKey.ID)
	stored, err := store.GetVirtualKey(ctx, created.VirtualKey.ID)
	require.NoError(t, err)
	require.NotNil(t, stored.DeleteAfterExpire)
	assert.True(t, *stored.DeleteAfterExpire)

	// Update: clearing the expiry resets the flag to inherit.
	putCtx := newTestRequestCtx(`{"expires_at":""}`)
	putCtx.SetUserValue("vk_id", stored.ID)
	handler.updateVirtualKey(putCtx)
	require.Equal(t, fasthttp.StatusOK, putCtx.Response.StatusCode(), "body=%s", putCtx.Response.Body())
	stored, err = store.GetVirtualKey(ctx, stored.ID)
	require.NoError(t, err)
	assert.Nil(t, stored.ExpiresAt)
	assert.Nil(t, stored.DeleteAfterExpire)

	// Update: setting the flag on a key without an expiry is rejected, false included.
	for _, body := range []string{`{"delete_after_expire":true}`, `{"delete_after_expire":false}`} {
		putCtx = newTestRequestCtx(body)
		putCtx.SetUserValue("vk_id", stored.ID)
		handler.updateVirtualKey(putCtx)
		require.Equal(t, fasthttp.StatusBadRequest, putCtx.Response.StatusCode(), "body=%s", putCtx.Response.Body())
	}

	// Update: setting expiry and an explicit false together works and is stored as false.
	putCtx = newTestRequestCtx(fmt.Sprintf(`{"expires_at":%q,"delete_after_expire":false}`, future))
	putCtx.SetUserValue("vk_id", stored.ID)
	handler.updateVirtualKey(putCtx)
	require.Equal(t, fasthttp.StatusOK, putCtx.Response.StatusCode(), "body=%s", putCtx.Response.Body())
	stored, err = store.GetVirtualKey(ctx, stored.ID)
	require.NoError(t, err)
	require.NotNil(t, stored.DeleteAfterExpire)
	assert.False(t, *stored.DeleteAfterExpire)

	// Update: null clears the override back to inherit while keeping the expiry.
	putCtx = newTestRequestCtx(`{"delete_after_expire":null}`)
	putCtx.SetUserValue("vk_id", stored.ID)
	handler.updateVirtualKey(putCtx)
	require.Equal(t, fasthttp.StatusOK, putCtx.Response.StatusCode(), "body=%s", putCtx.Response.Body())
	stored, err = store.GetVirtualKey(ctx, stored.ID)
	require.NoError(t, err)
	assert.NotNil(t, stored.ExpiresAt)
	assert.Nil(t, stored.DeleteAfterExpire)

	// Update: omitting the field leaves an explicit value alone.
	putCtx = newTestRequestCtx(`{"delete_after_expire":true}`)
	putCtx.SetUserValue("vk_id", stored.ID)
	handler.updateVirtualKey(putCtx)
	require.Equal(t, fasthttp.StatusOK, putCtx.Response.StatusCode(), "body=%s", putCtx.Response.Body())
	putCtx = newTestRequestCtx(`{"description":"touched"}`)
	putCtx.SetUserValue("vk_id", stored.ID)
	handler.updateVirtualKey(putCtx)
	require.Equal(t, fasthttp.StatusOK, putCtx.Response.StatusCode(), "body=%s", putCtx.Response.Body())
	stored, err = store.GetVirtualKey(ctx, stored.ID)
	require.NoError(t, err)
	require.NotNil(t, stored.DeleteAfterExpire)
	assert.True(t, *stored.DeleteAfterExpire)

	// Create: omitting the flag stores nil, which inherits the client default.
	postCtx = newTestRequestCtx(fmt.Sprintf(`{"name":"inherits","expires_at":%q}`, future))
	handler.createVirtualKey(postCtx)
	require.Equal(t, fasthttp.StatusOK, postCtx.Response.StatusCode(), "body=%s", postCtx.Response.Body())
	require.NoError(t, json.Unmarshal(postCtx.Response.Body(), &created))
	stored, err = store.GetVirtualKey(ctx, created.VirtualKey.ID)
	require.NoError(t, err)
	assert.Nil(t, stored.DeleteAfterExpire)
}

func TestRunVKExpiryCleanupJob_ClientDefaultAppliesToUnsetKeys(t *testing.T) {
	SetLogger(&mockLogger{})
	now := time.Date(2026, 9, 24, 12, 0, 0, 0, time.UTC)
	past := now.Add(-time.Hour)
	keys := func() []*configstoreTables.TableVirtualKey {
		return []*configstoreTables.TableVirtualKey{
			{ID: "vk-unset", Name: "unset", ExpiresAt: &past},
			{ID: "vk-opt-out", Name: "opt out", ExpiresAt: &past, DeleteAfterExpire: schemas.Ptr(false)},
			{ID: "vk-opt-in", Name: "opt in", ExpiresAt: &past, DeleteAfterExpire: schemas.Ptr(true)},
			{ID: "vk-unset-future", Name: "unset future", ExpiresAt: schemas.Ptr(now.Add(time.Hour))},
		}
	}

	// Client default on: unset keys go, explicit false stays.
	h, store, manager, published := newExpiryCleanupHandler(t, now, keys()...)
	h.live = livestoretest.WithClientSettings(t, configstore.ClientConfig{DeleteExpiredVirtualKeys: true})
	_, err := h.runVKExpiryCleanupJob(context.Background(), configstoreTables.TableSidekiqJob{}, func(string) error { return nil })
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"vk-unset", "vk-opt-in"}, store.deleted)
	assert.ElementsMatch(t, []string{"vk-unset", "vk-opt-in"}, manager.removed)
	require.Len(t, *published, 1)

	// Client default off: only explicit true goes.
	h, store, manager, published = newExpiryCleanupHandler(t, now, keys()...)
	_, err = h.runVKExpiryCleanupJob(context.Background(), configstoreTables.TableSidekiqJob{}, func(string) error { return nil })
	require.NoError(t, err)
	assert.Equal(t, []string{"vk-opt-in"}, store.deleted)
	assert.Equal(t, []string{"vk-opt-in"}, manager.removed)
	require.Len(t, *published, 1)
}

// TestVirtualKeyMetadataRoundTrip drives the handlers end to end: create stores metadata, an
// update that omits it leaves it alone, an object replaces it, {} clears it, and invalid metadata
// is refused with a 400 that names the problem on both create and update.
func TestVirtualKeyMetadataRoundTrip(t *testing.T) {
	SetLogger(&mockLogger{})
	store := setupPricingOverrideHandlerStore(t)
	handler := &GovernanceHandler{configStore: store, manager: &budgetOverrideTestGovernanceManager{store: store}}
	ctx := context.Background()

	createCtx := newTestRequestCtx(`{"name":"vk-metadata","metadata":{"cost_center":"cc-42","owner":"a@example.com"}}`)
	handler.createVirtualKey(createCtx)
	require.Equal(t, fasthttp.StatusOK, createCtx.Response.StatusCode(), "create resp=%s", createCtx.Response.Body())
	var created struct {
		VirtualKey struct {
			ID       string            `json:"id"`
			Metadata map[string]string `json:"metadata"`
		} `json:"virtual_key"`
	}
	require.NoError(t, json.Unmarshal(createCtx.Response.Body(), &created))
	assert.Equal(t, map[string]string{"cost_center": "cc-42", "owner": "a@example.com"}, created.VirtualKey.Metadata, "create response must echo the metadata")

	putVK := func(t *testing.T, body string, wantStatus int) []byte {
		t.Helper()
		putCtx := newTestRequestCtx(body)
		putCtx.SetUserValue("vk_id", created.VirtualKey.ID)
		handler.updateVirtualKey(putCtx)
		require.Equal(t, wantStatus, putCtx.Response.StatusCode(), "PUT body=%s resp=%s", body, putCtx.Response.Body())
		return putCtx.Response.Body()
	}
	metadataOf := func(t *testing.T) map[string]string {
		t.Helper()
		stored, err := store.GetVirtualKey(ctx, created.VirtualKey.ID)
		require.NoError(t, err)
		return stored.Metadata
	}

	putVK(t, `{"description":"touched"}`, fasthttp.StatusOK)
	assert.Equal(t, map[string]string{"cost_center": "cc-42", "owner": "a@example.com"}, metadataOf(t), "an update that omits metadata must not change it")

	putVK(t, `{"metadata":{"cost_center":"cc-7"}}`, fasthttp.StatusOK)
	assert.Equal(t, map[string]string{"cost_center": "cc-7"}, metadataOf(t), "metadata replaces as a whole")

	body := putVK(t, `{"metadata":{"bad key":"x"}}`, fasthttp.StatusBadRequest)
	assert.Contains(t, string(body), "invalid metadata key")
	assert.Equal(t, map[string]string{"cost_center": "cc-7"}, metadataOf(t), "a refused update must not change metadata")

	putVK(t, `{"metadata":{}}`, fasthttp.StatusOK)
	assert.Empty(t, metadataOf(t), "{} clears metadata")

	for _, bad := range []string{
		`{"name":"vk-bad-1","metadata":{"bifrost_alb_provider":"x"}}`,
		`{"name":"vk-bad-2","metadata":{"a/b":"x"}}`,
	} {
		badCtx := newTestRequestCtx(bad)
		handler.createVirtualKey(badCtx)
		assert.Equal(t, fasthttp.StatusBadRequest, badCtx.Response.StatusCode(), "create body=%s resp=%s", bad, badCtx.Response.Body())
		assert.Contains(t, string(badCtx.Response.Body()), "metadata key")
	}
}

// TestGetVirtualKeysMetadataFilter pins the list contract: metadata_<key>=<value> query params
// route to the filtered store path and AND together, and an invalid key is a 400 rather than an
// ignored filter that would return every key.
func TestGetVirtualKeysMetadataFilter(t *testing.T) {
	SetLogger(&mockLogger{})
	store := setupPricingOverrideHandlerStore(t)
	handler := &GovernanceHandler{configStore: store, manager: &budgetOverrideTestGovernanceManager{store: store}}

	for _, body := range []string{
		`{"name":"vk-a","metadata":{"cost_center":"cc-42","env":"prod"}}`,
		`{"name":"vk-b","metadata":{"cost_center":"cc-42","env":"dev"}}`,
		`{"name":"vk-c"}`,
	} {
		createCtx := newTestRequestCtx(body)
		handler.createVirtualKey(createCtx)
		require.Equal(t, fasthttp.StatusOK, createCtx.Response.StatusCode(), "create resp=%s", createCtx.Response.Body())
	}

	list := func(t *testing.T, query string) (int, []string) {
		t.Helper()
		listCtx := newTestRequestCtx("")
		listCtx.Request.SetRequestURI("/api/governance/virtual-keys?" + query)
		handler.getVirtualKeys(listCtx)
		if listCtx.Response.StatusCode() != fasthttp.StatusOK {
			return listCtx.Response.StatusCode(), nil
		}
		var resp struct {
			VirtualKeys []struct {
				Name string `json:"name"`
			} `json:"virtual_keys"`
		}
		require.NoError(t, json.Unmarshal(listCtx.Response.Body(), &resp))
		names := make([]string, 0, len(resp.VirtualKeys))
		for _, vk := range resp.VirtualKeys {
			names = append(names, vk.Name)
		}
		sort.Strings(names)
		return fasthttp.StatusOK, names
	}

	status, names := list(t, "metadata_cost_center=cc-42")
	require.Equal(t, fasthttp.StatusOK, status)
	assert.Equal(t, []string{"vk-a", "vk-b"}, names)

	status, names = list(t, "metadata_cost_center=cc-42&metadata_env=prod")
	require.Equal(t, fasthttp.StatusOK, status)
	assert.Equal(t, []string{"vk-a"}, names)

	status, names = list(t, "search=cc-42&limit=10")
	require.Equal(t, fasthttp.StatusOK, status)
	assert.Equal(t, []string{"vk-a", "vk-b"}, names, "search matches metadata values")

	status, _ = list(t, "metadata_bad%20key=x")
	assert.Equal(t, fasthttp.StatusBadRequest, status)

	// An empty key is invalid too: it must be refused, not dropped (which would list every key).
	status, _ = list(t, "metadata_=x")
	assert.Equal(t, fasthttp.StatusBadRequest, status)

	// from_memory serves the cached keys, and must apply the same filter and validation.
	keys, err := store.GetVirtualKeys(context.Background())
	require.NoError(t, err)
	cached := make(map[string]*configstoreTables.TableVirtualKey, len(keys))
	for i := range keys {
		cached[keys[i].ID] = &keys[i]
	}
	handler.manager = &mockGovernanceManagerForVK{data: &governance.GovernanceData{VirtualKeys: cached}}
	status, names = list(t, "from_memory=true&metadata_cost_center=cc-42&metadata_env=dev")
	require.Equal(t, fasthttp.StatusOK, status)
	assert.Equal(t, []string{"vk-b"}, names, "from_memory must apply metadata filters")
	status, names = list(t, "from_memory=true")
	require.Equal(t, fasthttp.StatusOK, status)
	assert.Equal(t, []string{"vk-a", "vk-b", "vk-c"}, names)
	status, _ = list(t, "from_memory=true&metadata_=x")
	assert.Equal(t, fasthttp.StatusBadRequest, status)
}

// TestVirtualKeyMCPConfigCallerErrorsAre400 pins that naming an MCP client that does not exist, or
// another key's config id, is the caller's error. Both came back as 500s: the client lookup's not-found
// and the ownership check were returned as plain errors, which the handler reports as server faults.
func TestVirtualKeyMCPConfigCallerErrorsAre400(t *testing.T) {
	SetLogger(&mockLogger{})
	ctx := context.Background()
	store := setupPricingOverrideHandlerStore(t)
	handler := &GovernanceHandler{configStore: store, manager: &budgetOverrideTestGovernanceManager{store: store}}
	require.NoError(t, store.CreateMCPClientConfig(ctx, &schemas.MCPClientConfig{
		ID:               "client-alpha",
		Name:             "alpha",
		ConnectionType:   schemas.MCPConnectionTypeHTTP,
		ConnectionString: schemas.NewSecretVar("http://127.0.0.1:0/mcp"),
		ToolsToExecute:   []string{"*"},
	}, nil))
	require.NoError(t, store.AddProvider(ctx, schemas.OpenAI, configstore.ProviderConfig{}))

	create := func(body string) *fasthttp.RequestCtx {
		c := newTestRequestCtx(body)
		handler.createVirtualKey(c)
		return c
	}
	update := func(vkID, body string) *fasthttp.RequestCtx {
		c := newTestRequestCtx(body)
		c.SetUserValue("vk_id", vkID)
		handler.updateVirtualKey(c)
		return c
	}
	created := func(name string) *configstoreTables.TableVirtualKey {
		c := create(`{"name":"` + name + `","mcp_configs":[{"mcp_client_name":"alpha","tools_to_execute":["echo"]}],"provider_configs":[{"provider":"openai","allowed_models":["*"],"key_ids":["*"]}]}`)
		require.Equal(t, fasthttp.StatusOK, c.Response.StatusCode(), "create %s: %s", name, c.Response.Body())
		var resp struct {
			VirtualKey struct {
				ID string `json:"id"`
			} `json:"virtual_key"`
		}
		require.NoError(t, json.Unmarshal(c.Response.Body(), &resp))
		vk, err := store.GetVirtualKey(ctx, resp.VirtualKey.ID)
		require.NoError(t, err)
		require.Len(t, vk.MCPConfigs, 1)
		require.Len(t, vk.ProviderConfigs, 1)
		return vk
	}
	assertBadRequest := func(t *testing.T, c *fasthttp.RequestCtx, message string) {
		t.Helper()
		assert.Equal(t, fasthttp.StatusBadRequest, c.Response.StatusCode(), "body: %s", c.Response.Body())
		assert.Contains(t, string(c.Response.Body()), message)
	}

	assertBadRequest(t, create(`{"name":"unknown-client","mcp_configs":[{"mcp_client_name":"no-such","tools_to_execute":["*"]}]}`), "unknown mcp_client_name: no-such")

	a := created("vk-a")
	b := created("vk-b")
	assertBadRequest(t, update(a.ID, `{"mcp_configs":[{"mcp_client_name":"no-such","tools_to_execute":["*"]}]}`), "unknown mcp_client_name: no-such")
	assertBadRequest(t, update(a.ID, fmt.Sprintf(`{"mcp_configs":[{"id":%d,"mcp_client_name":"alpha","tools_to_execute":["*"]}]}`, b.MCPConfigs[0].ID)),
		fmt.Sprintf("MCP config %d does not belong to this virtual key", b.MCPConfigs[0].ID))
	assertBadRequest(t, update(a.ID, fmt.Sprintf(`{"provider_configs":[{"id":%d,"provider":"openai","allowed_models":["*"],"key_ids":["*"]}]}`, b.ProviderConfigs[0].ID)),
		fmt.Sprintf("provider config %d does not belong to this virtual key", b.ProviderConfigs[0].ID))

	// The refused updates changed nothing.
	unchanged, err := store.GetVirtualKey(ctx, a.ID)
	require.NoError(t, err)
	require.Len(t, unchanged.MCPConfigs, 1)
	assert.Equal(t, a.MCPConfigs[0].ID, unchanged.MCPConfigs[0].ID)
	assert.Equal(t, []string{"echo"}, []string(unchanged.MCPConfigs[0].ToolsToExecute))
}

// newOwnedBudgetsStore opens a sqlite store holding one team for the budgets to belong to.

func newOwnedBudgetsStore(t *testing.T) configstore.ConfigStore {
	t.Helper()
	ctx := context.Background()
	store, err := configstore.NewConfigStore(ctx, &configstore.Config{
		Enabled: true,
		Type:    configstore.ConfigStoreTypeSQLite,
		Config:  &configstore.SQLiteConfig{Path: filepath.Join(t.TempDir(), "owned-budgets.db")},
	}, &mockLogger{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close(ctx) })
	require.NoError(t, store.CreateTeam(ctx, &configstoreTables.TableTeam{ID: "team-1", Name: "Team"}))
	return store
}
func ownedByTeam(b *configstoreTables.TableBudget) {
	teamID := "team-1"
	b.TeamID = &teamID
}
func reconcileOwned(t *testing.T, store configstore.ConfigStore, existing []configstoreTables.TableBudget, requests []CreateBudgetRequest, usageReset *BudgetUsageReset) ([]configstoreTables.TableBudget, error) {
	t.Helper()
	var out []configstoreTables.TableBudget
	err := store.ExecuteTransaction(context.Background(), func(tx *gorm.DB) error {
		var err error
		out, err = ReconcileOwnedBudgets(context.Background(), store, tx, existing, requests, false, ownedByTeam, usageReset, NewBudgetInheritsShorterWindow)
		return err
	})
	return out, err
}
func TestReconcileOwnedBudgets(t *testing.T) {
	store := newOwnedBudgetsStore(t)
	ctx := context.Background()

	first, err := reconcileOwned(t, store, nil, []CreateBudgetRequest{{MaxLimit: 100, ResetDuration: "1M"}, {MaxLimit: 1000, ResetDuration: "1Y"}}, nil)
	require.NoError(t, err)
	require.Len(t, first, 2)
	for _, b := range first {
		require.NotNil(t, b.TeamID, "a new row carries the owner setOwner stamped")
		assert.Equal(t, "team-1", *b.TeamID)
	}
	var monthly, yearly configstoreTables.TableBudget
	for _, b := range first {
		if b.ResetDuration == "1M" {
			monthly = b
		} else {
			yearly = b
		}
	}
	require.NoError(t, store.UpdateBudgetUsage(ctx, monthly.ID, 42))
	stored, err := store.GetBudget(ctx, monthly.ID)
	require.NoError(t, err)
	first = []configstoreTables.TableBudget{*stored, yearly}

	// Matched by window: the same row, a new limit, the spend it had.
	second, err := reconcileOwned(t, store, first, []CreateBudgetRequest{{MaxLimit: 200, ResetDuration: "1M"}, {ID: yearly.ID, MaxLimit: 1000, ResetDuration: "2Y"}}, nil)
	require.NoError(t, err)
	require.Len(t, second, 2)
	assert.Equal(t, monthly.ID, second[0].ID, "matched by window")
	assert.Equal(t, 200.0, second[0].MaxLimit)
	assert.Equal(t, 42.0, second[0].CurrentUsage, "usage survives an edit")
	assert.Equal(t, yearly.ID, second[1].ID, "matched by id")
	assert.Equal(t, "2Y", second[1].ResetDuration, "and moved onto the window the request names")

	// Left out: deleted. Reset: zeroed and reported.
	reset := NewBudgetUsageReset(true)
	third, err := reconcileOwned(t, store, second, []CreateBudgetRequest{{ID: monthly.ID, MaxLimit: 300, ResetDuration: "1M"}}, reset)
	require.NoError(t, err)
	require.Len(t, third, 1)
	assert.Zero(t, third[0].CurrentUsage)
	assert.Equal(t, []string{monthly.ID}, reset.BudgetIDs(), "the in-memory pass is told which rows were zeroed")
	persisted, err := store.GetBudget(ctx, monthly.ID)
	require.NoError(t, err)
	assert.Zero(t, persisted.CurrentUsage, "the reset reached the column the store owns")
	_, err = store.GetBudget(ctx, yearly.ID)
	assert.ErrorIs(t, err, configstore.ErrNotFound, "a row the request leaves out is deleted")

	// Nothing reset when nothing was asked for.
	quiet := NewBudgetUsageReset(false)
	_, err = reconcileOwned(t, store, third, []CreateBudgetRequest{{ID: monthly.ID, MaxLimit: 300, ResetDuration: "1M"}}, quiet)
	require.NoError(t, err)
	assert.Empty(t, quiet.BudgetIDs())
}
func TestReconcileOwnedBudgetsRefusesBadDeclarations(t *testing.T) {
	store := newOwnedBudgetsStore(t)
	for name, requests := range map[string][]CreateBudgetRequest{
		"shared window":  {{MaxLimit: 1, ResetDuration: "1M"}, {MaxLimit: 2, ResetDuration: "1M"}},
		"negative limit": {{MaxLimit: -1, ResetDuration: "1M"}},
		"zero limit":     {{MaxLimit: 0, ResetDuration: "1M"}},
		"bad window":     {{MaxLimit: 1, ResetDuration: "fortnight"}},
		"foreign id":     {{ID: "someone-elses", MaxLimit: 1, ResetDuration: "1M"}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := reconcileOwned(t, store, nil, requests, nil)
			require.Error(t, err)
			assert.True(t, IsBadRequestError(err), "%v should answer 400", err)
		})
	}
}
func TestReconcileOwnedBudgetsRefusesANilTransaction(t *testing.T) {
	store := newOwnedBudgetsStore(t)
	_, err := ReconcileOwnedBudgets(context.Background(), store, nil, nil, []CreateBudgetRequest{{MaxLimit: 1, ResetDuration: "1M"}}, false, nil, nil, NewBudgetStartsAtZero)
	require.Error(t, err)
	assert.False(t, IsBadRequestError(err), "a missing transaction is the caller's bug, not a bad request")
}
func TestReconcileOwnedBudgetsNewBudgetUsage(t *testing.T) {
	for _, tc := range []struct {
		name  string
		mode  NewBudgetUsage
		usage float64
	}{
		{"starts at zero", NewBudgetStartsAtZero, 0},
		{"inherits the shorter window", NewBudgetInheritsShorterWindow, 40},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newOwnedBudgetsStore(t)
			ctx := context.Background()
			teamID := "team-1"
			weekly := configstoreTables.TableBudget{ID: "weekly", MaxLimit: 100, ResetDuration: "1w", CurrentUsage: 40, TeamID: &teamID}
			require.NoError(t, store.CreateBudget(ctx, &weekly))
			var out []configstoreTables.TableBudget
			require.NoError(t, store.ExecuteTransaction(ctx, func(tx *gorm.DB) error {
				var err error
				out, err = ReconcileOwnedBudgets(ctx, store, tx, []configstoreTables.TableBudget{weekly},
					[]CreateBudgetRequest{{ID: "weekly", MaxLimit: 100, ResetDuration: "1w"}, {MaxLimit: 500, ResetDuration: "1M"}},
					false, ownedByTeam, nil, tc.mode)
				return err
			}))
			for _, b := range out {
				if b.ResetDuration == "1M" {
					assert.Equal(t, tc.usage, b.CurrentUsage)
					return
				}
			}
			t.Fatal("the monthly budget was not created")
		})
	}
}
func TestApplyRateLimitUpdate(t *testing.T) {
	hour, day := "1h", "1d"
	tokens, requests := int64(100), int64(10)
	stored := func() *configstoreTables.TableRateLimit {
		return &configstoreTables.TableRateLimit{TokenMaxLimit: &tokens, TokenResetDuration: &hour, RequestMaxLimit: &requests, RequestResetDuration: &hour}
	}

	keepWindow := stored()
	newTokens := int64(200)
	applyRateLimitUpdate(keepWindow, &UpdateRateLimitRequest{TokenMaxLimit: &newTokens, RequestMaxLimit: &requests})
	assert.Equal(t, int64(200), *keepWindow.TokenMaxLimit)
	require.NotNil(t, keepWindow.TokenResetDuration)
	assert.Equal(t, "1h", *keepWindow.TokenResetDuration, "a maximum sent alone keeps the stored window")
	require.NoError(t, validateRateLimit(keepWindow))

	newWindow := stored()
	applyRateLimitUpdate(newWindow, &UpdateRateLimitRequest{TokenMaxLimit: &tokens, TokenResetDuration: &day})
	assert.Equal(t, "1d", *newWindow.TokenResetDuration)
	assert.Nil(t, newWindow.RequestMaxLimit, "a maximum left out is cleared")
	assert.Nil(t, newWindow.RequestResetDuration, "with its window")
}
func TestReconcileOwnedBudgetsNewWindowFollowsTheResetChoice(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reset bool
		want  float64
	}{
		{name: "keep carries the spend over", reset: false, want: 5},
		{name: "reset starts it at zero", reset: true, want: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newOwnedBudgetsStore(t)
			ctx := context.Background()
			first, err := reconcileOwned(t, store, nil, []CreateBudgetRequest{{MaxLimit: 10, ResetDuration: "1d"}}, nil)
			require.NoError(t, err)
			require.NoError(t, store.UpdateBudgetUsage(ctx, first[0].ID, 5))
			daily, err := store.GetBudget(ctx, first[0].ID)
			require.NoError(t, err)

			out, err := reconcileOwned(t, store, []configstoreTables.TableBudget{*daily},
				[]CreateBudgetRequest{{ID: daily.ID, MaxLimit: 10, ResetDuration: "1d"}, {MaxLimit: 100, ResetDuration: "1M"}},
				NewBudgetUsageReset(tc.reset))
			require.NoError(t, err)
			require.Len(t, out, 2)
			for _, b := range out {
				if b.ResetDuration == "1M" {
					assert.Equal(t, tc.want, b.CurrentUsage)
				}
			}
		})
	}
}

// TestUpdateTeamNewBudgetStartsAtZero pins that a team's budgets go through the shared reconciler and
// keep the team behaviour: a window added on an edit starts at zero whether usage is preserved or
// reset, never with the spend counted in the team's shorter window. The existing window keeps its
// spend unless the operator resets it.
func TestUpdateTeamNewBudgetStartsAtZero(t *testing.T) {
	for _, tc := range []struct {
		name      string
		reset     bool
		wantDaily float64
	}{
		{name: "preserve keeps the existing spend", reset: false, wantDaily: 5},
		{name: "reset zeroes the existing spend", reset: true, wantDaily: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			SetLogger(&mockLogger{})
			store := setupPricingOverrideHandlerStore(t)
			handler := &GovernanceHandler{configStore: store, manager: pricingOverrideTestGovernanceManager{}}
			ctx := context.Background()
			teamID := "team-carry"
			require.NoError(t, store.CreateTeam(ctx, &configstoreTables.TableTeam{ID: teamID, Name: "Carry " + tc.name}))
			require.NoError(t, store.CreateBudget(ctx, &configstoreTables.TableBudget{ID: "team-daily", MaxLimit: 10, ResetDuration: "1d", TeamID: &teamID, LastReset: time.Now()}))
			require.NoError(t, store.UpdateBudgetUsage(ctx, "team-daily", 5))

			body := fmt.Sprintf(`{"budgets":[{"id":"team-daily","max_limit":10,"reset_duration":"1d"},{"max_limit":100,"reset_duration":"1M"}],"reset_budget_usage":%t}`, tc.reset)
			put := newGovernanceTeamIDCtx(teamID, body)
			handler.updateTeam(put)
			require.Equal(t, fasthttp.StatusOK, put.Response.StatusCode(), "body: %s", put.Response.Body())

			team, err := store.GetTeam(ctx, teamID)
			require.NoError(t, err)
			require.Len(t, team.Budgets, 2)
			for _, b := range team.Budgets {
				switch b.ResetDuration {
				case "1M":
					assert.Equal(t, 0.0, b.CurrentUsage, "the new monthly budget starts at zero")
				case "1d":
					assert.Equal(t, tc.wantDaily, b.CurrentUsage, "the existing daily budget")
				}
			}
		})
	}
}

// TestTeamContentLoggingRoundTrip drives the team handlers end to end: a team created with the
// decision persists it, an update that omits the field keeps it, false flips it to a decision to
// force content on, and null clears it back to inherit.
func TestTeamContentLoggingRoundTrip(t *testing.T) {
	SetLogger(&mockLogger{})
	store := setupPricingOverrideHandlerStore(t)
	handler := &GovernanceHandler{configStore: store, manager: pricingOverrideTestGovernanceManager{}}
	ctx := context.Background()

	createCtx := newTestRequestCtx(`{"name":"team-content-off","disable_content_logging":true}`)
	handler.createTeam(createCtx)
	require.Equal(t, fasthttp.StatusOK, createCtx.Response.StatusCode(), "create resp=%s", createCtx.Response.Body())
	teams, _, err := store.GetTeamsPaginated(ctx, configstore.TeamsQueryParams{Search: "team-content-off"})
	require.NoError(t, err)
	require.Len(t, teams, 1)
	teamID := teams[0].ID

	read := func(t *testing.T) *bool {
		t.Helper()
		stored, err := store.GetTeam(ctx, teamID)
		require.NoError(t, err)
		return stored.DisableContentLogging
	}
	require.NotNil(t, read(t), "create must persist the decision")
	assert.True(t, *read(t))

	putTeam := func(t *testing.T, body string) {
		t.Helper()
		putCtx := newGovernanceTeamIDCtx(teamID, body)
		handler.updateTeam(putCtx)
		require.Equal(t, fasthttp.StatusOK, putCtx.Response.StatusCode(), "PUT body=%s resp=%s", body, putCtx.Response.Body())
	}

	putTeam(t, `{"name":"team-content-renamed"}`)
	require.NotNil(t, read(t), "an update that omits the field must not clear it")
	assert.True(t, *read(t))

	putTeam(t, `{"disable_content_logging":false}`)
	require.NotNil(t, read(t))
	assert.False(t, *read(t), "false is a decision to force content on, not an absence")

	putTeam(t, `{"disable_content_logging":null}`)
	assert.Nil(t, read(t), "null clears the decision back to inherit")
}

// deleteOrderGovernanceManager records, for each team or customer removed from memory, what
// reading its row returned at that moment: ErrNotFound once the row is deleted, nil while it is
// still there, and any other error when the read itself failed.
type deleteOrderGovernanceManager struct {
	pricingOverrideTestGovernanceManager
	store   configstore.ConfigStore
	readErr map[string]error
}

// RemoveTeam records what reading the team's row returned.
func (m *deleteOrderGovernanceManager) RemoveTeam(ctx context.Context, id string) error {
	_, err := m.store.GetTeam(ctx, id)
	m.readErr["team:"+id] = err
	return nil
}

// RemoveCustomer records what reading the customer's row returned.
func (m *deleteOrderGovernanceManager) RemoveCustomer(ctx context.Context, id string) error {
	_, err := m.store.GetCustomer(ctx, id)
	m.readErr["customer:"+id] = err
	return nil
}

// TestDeleteTeamAndCustomerDeleteTheRowBeforeRemovingTheRecord checks that the delete routes
// delete the row before they remove the record, so the removal re-reads the keys and teams under it
// with the reference the delete cleared.
func TestDeleteTeamAndCustomerDeleteTheRowBeforeRemovingTheRecord(t *testing.T) {
	SetLogger(&mockLogger{})
	ctx := context.Background()
	store := setupPricingOverrideHandlerStore(t)
	manager := &deleteOrderGovernanceManager{store: store, readErr: map[string]error{}}
	handler := &GovernanceHandler{configStore: store, manager: manager}
	require.NoError(t, store.CreateCustomer(ctx, &configstoreTables.TableCustomer{ID: "cust-1", Name: "Acme"}))
	require.NoError(t, store.CreateTeam(ctx, &configstoreTables.TableTeam{ID: "team-1", Name: "Platform"}))

	teamCtx := newGovernanceTeamIDCtx("team-1", "")
	handler.deleteTeam(teamCtx)
	require.Equal(t, fasthttp.StatusOK, teamCtx.Response.StatusCode(), string(teamCtx.Response.Body()))
	readErr, removed := manager.readErr["team:team-1"]
	require.True(t, removed, "the team is removed from memory")
	require.ErrorIs(t, readErr, configstore.ErrNotFound, "the team's row is deleted before its record is removed")

	customerCtx := newTestRequestCtx("")
	customerCtx.SetUserValue("customer_id", "cust-1")
	handler.deleteCustomer(customerCtx)
	require.Equal(t, fasthttp.StatusOK, customerCtx.Response.StatusCode(), string(customerCtx.Response.Body()))
	readErr, removed = manager.readErr["customer:cust-1"]
	require.True(t, removed, "the customer is removed from memory")
	require.ErrorIs(t, readErr, configstore.ErrNotFound, "the customer's row is deleted before its record is removed")
}

// createReloadFailureGovernanceManager fails the in-memory reload of every created virtual key,
// team, customer and model config, recording each id it was asked to reload.
type createReloadFailureGovernanceManager struct {
	GovernanceManager
	reloadIDs []string
}

// OverlayLiveUsage changes nothing: the fake has no governance store.
func (*createReloadFailureGovernanceManager) OverlayLiveUsage(context.Context, [][]configstoreTables.TableBudget, []*configstoreTables.TableRateLimit) bool {
	return false
}

// errCreateReload is what every reload of createReloadFailureGovernanceManager answers.
var errCreateReload = errors.New("in-memory reload failed")

// ReloadVirtualKey records id and fails.
func (m *createReloadFailureGovernanceManager) ReloadVirtualKey(_ context.Context, id string, opts ...livestore.RefreshOption) (*configstoreTables.TableVirtualKey, error) {
	m.reloadIDs = append(m.reloadIDs, id)
	return nil, errCreateReload
}

// ReloadTeam records id and fails.
func (m *createReloadFailureGovernanceManager) ReloadTeam(_ context.Context, id string, opts ...livestore.RefreshOption) (*configstoreTables.TableTeam, error) {
	m.reloadIDs = append(m.reloadIDs, id)
	return nil, errCreateReload
}

// ReloadCustomer records id and fails.
func (m *createReloadFailureGovernanceManager) ReloadCustomer(_ context.Context, id string, opts ...livestore.RefreshOption) (*configstoreTables.TableCustomer, error) {
	m.reloadIDs = append(m.reloadIDs, id)
	return nil, errCreateReload
}

// ReloadModelConfig records id and fails.
func (m *createReloadFailureGovernanceManager) ReloadModelConfig(_ context.Context, id string, opts ...livestore.RefreshOption) (*configstoreTables.TableModelConfig, error) {
	m.reloadIDs = append(m.reloadIDs, id)
	return nil, errCreateReload
}

// ModelConfigIndexKey keys a model config by its canonical name, as the governance store does.
func (m *createReloadFailureGovernanceManager) ModelConfigIndexKey(model string, provider *string) string {
	return governance.CanonicalModelConfigName(model, provider)
}

// TestCreate_ReloadFailureAnswers500AfterTheWrite pins that a virtual key, team, customer or
// model config create whose in-memory reload fails answers 500 naming the saved write, and
// leaves the row in the database: the create is not rolled back, and the caller is not told
// the gateway serves an entity it has not loaded.
func TestCreate_ReloadFailureAnswers500AfterTheWrite(t *testing.T) {
	SetLogger(&mockLogger{})
	for _, tc := range []struct {
		entity string
		body   string
		create func(*GovernanceHandler, *fasthttp.RequestCtx)
		rowIDs func(context.Context, configstore.ConfigStore) ([]string, error)
	}{
		{"Virtual key", `{"name":"reload-fails"}`, (*GovernanceHandler).createVirtualKey,
			func(ctx context.Context, store configstore.ConfigStore) ([]string, error) {
				rows, err := store.GetVirtualKeys(ctx)
				ids := make([]string, 0, len(rows))
				for _, row := range rows {
					ids = append(ids, row.ID)
				}
				return ids, err
			}},
		{"Team", `{"name":"reload-fails"}`, (*GovernanceHandler).createTeam,
			func(ctx context.Context, store configstore.ConfigStore) ([]string, error) {
				rows, err := store.GetTeams(ctx, "")
				ids := make([]string, 0, len(rows))
				for _, row := range rows {
					ids = append(ids, row.ID)
				}
				return ids, err
			}},
		{"Customer", `{"name":"reload-fails"}`, (*GovernanceHandler).createCustomer,
			func(ctx context.Context, store configstore.ConfigStore) ([]string, error) {
				rows, err := store.GetCustomers(ctx)
				ids := make([]string, 0, len(rows))
				for _, row := range rows {
					ids = append(ids, row.ID)
				}
				return ids, err
			}},
		{"Model config", `{"model_name":"gpt-4o","provider":"openai"}`, (*GovernanceHandler).createModelConfig,
			func(ctx context.Context, store configstore.ConfigStore) ([]string, error) {
				rows, err := store.GetModelConfigs(ctx)
				ids := make([]string, 0, len(rows))
				for _, row := range rows {
					ids = append(ids, row.ID)
				}
				return ids, err
			}},
	} {
		t.Run(tc.entity, func(t *testing.T) {
			store := setupPricingOverrideHandlerStore(t)
			manager := &createReloadFailureGovernanceManager{}
			handler := &GovernanceHandler{configStore: store, manager: manager}

			ctx := newTestRequestCtx(tc.body)
			tc.create(handler, ctx)

			require.Equal(t, fasthttp.StatusInternalServerError, ctx.Response.StatusCode(), string(ctx.Response.Body()))
			assert.Contains(t, string(ctx.Response.Body()), tc.entity+" created in database but failed to reload in-memory state")
			ids, err := tc.rowIDs(context.Background(), store)
			require.NoError(t, err)
			require.Len(t, ids, 1, "the created row stays in the database")
			assert.Equal(t, ids, manager.reloadIDs, "the create reloads the row it wrote")
		})
	}
}

// TestRelayGrantRowsFollowAllowedModels checks the API reads relay_configs as allowed_models is
// read: an omitted or empty list allows no route, ["*"] every route, and a list only those. The
// deprecated relay_grants grants each relay on every route, and is ignored beside relay_configs.
func TestRelayGrantRowsFollowAllowedModels(t *testing.T) {
	const search = "11111111-1111-4111-8111-111111111111"
	rows, err := relayGrantRows([]relayConfigBody{
		{RelayName: "omitted"},
		{RelayName: "empty", Routes: schemas.WhiteList{}},
		{RelayName: "all", Routes: schemas.WhiteList{"*"}},
		{RelayName: "some", Routes: schemas.WhiteList{search}},
	}, []relayGrantBody{{RelayName: "legacy"}})
	require.NoError(t, err)
	got := map[string]schemas.WhiteList{}
	for _, r := range rows {
		got[r.RelayName] = r.Routes
	}
	assert.Empty(t, got["omitted"], "an omitted list allows no route")
	assert.Equal(t, schemas.WhiteList{}, got["empty"])
	assert.Equal(t, schemas.WhiteList{"*"}, got["all"])
	assert.Equal(t, schemas.WhiteList{search}, got["some"])
	assert.NotContains(t, got, "legacy", "relay_grants is ignored when relay_configs is sent")

	rows, err = relayGrantRows(nil, []relayGrantBody{{RelayName: "tavily"}})
	require.NoError(t, err)
	assert.Equal(t, []configstoreTables.TableVirtualKeyRelayGrant{{RelayName: "tavily", Routes: schemas.WhiteList{"*"}}}, rows, "relay_grants grants the whole relay")

	_, err = relayGrantRows([]relayConfigBody{{RelayName: "x"}, {RelayName: "x"}}, nil)
	assert.Error(t, err, "a relay given twice is refused")
	_, err = relayGrantRows(nil, []relayGrantBody{{RelayName: "x"}, {RelayName: "x"}})
	assert.Error(t, err, "a relay given twice in relay_grants is refused")
}

// rateLimitFlagTestGovernanceManager answers the reloads the virtual key, team and customer handlers
// make from the store, so rate limit round trips run against a real config store without a plugin.
// While failReloads is set every reload fails, as a re-read whose retries ran out does.
type rateLimitFlagTestGovernanceManager struct {
	budgetOverrideTestGovernanceManager
	failReloads bool
}

// errRateLimitFlagReload is what every reload answers while failReloads is set.
var errRateLimitFlagReload = errors.New("re-read failed after its retries")

// ReloadVirtualKey returns the persisted virtual key, or fails while failReloads is set.
func (m *rateLimitFlagTestGovernanceManager) ReloadVirtualKey(ctx context.Context, id string, opts ...livestore.RefreshOption) (*configstoreTables.TableVirtualKey, error) {
	if m.failReloads {
		return nil, errRateLimitFlagReload
	}
	return m.budgetOverrideTestGovernanceManager.ReloadVirtualKey(ctx, id, opts...)
}

// ReloadTeam returns the persisted team, or fails while failReloads is set.
func (m *rateLimitFlagTestGovernanceManager) ReloadTeam(ctx context.Context, id string, opts ...livestore.RefreshOption) (*configstoreTables.TableTeam, error) {
	if m.failReloads {
		return nil, errRateLimitFlagReload
	}
	return m.store.GetTeam(ctx, id)
}

// ReloadCustomer returns the persisted customer, or fails while failReloads is set.
func (m *rateLimitFlagTestGovernanceManager) ReloadCustomer(ctx context.Context, id string, opts ...livestore.RefreshOption) (*configstoreTables.TableCustomer, error) {
	if m.failReloads {
		return nil, errRateLimitFlagReload
	}
	return m.store.GetCustomer(ctx, id)
}

// ModelConfigIndexKey indexes a config by its canonical name, as the governance store does.
func (m *rateLimitFlagTestGovernanceManager) ModelConfigIndexKey(model string, provider *string) string {
	return governance.CanonicalModelConfigName(model, provider)
}

// ReloadModelConfig returns the persisted model config, or fails while failReloads is set.
func (m *rateLimitFlagTestGovernanceManager) ReloadModelConfig(ctx context.Context, id string, opts ...livestore.RefreshOption) (*configstoreTables.TableModelConfig, error) {
	if m.failReloads {
		return nil, errRateLimitFlagReload
	}
	return m.store.GetModelConfigByID(ctx, id)
}

// ResetBudgetUsageInMemory has nothing in memory to reset in these tests.
func (m *rateLimitFlagTestGovernanceManager) ResetBudgetUsageInMemory(context.Context, BudgetUsageResetOwner, []string) error {
	return nil
}

// AdoptCalendarAlignmentInMemory has nothing in memory to align in these tests.
func (m *rateLimitFlagTestGovernanceManager) AdoptCalendarAlignmentInMemory(context.Context, BudgetUsageResetOwner, []string, []string) error {
	return nil
}

// rateLimitFlagOwner is one place a rate limit is set through the API: how to create it with a given
// rate limit body, how to update it, how to read its stored rate limit back, and how to read the rate
// limit object a client gets from the owner's GET route (nil when the answer carries none).
type rateLimitFlagOwner struct {
	create   func(t *testing.T, rateLimit string) string
	update   func(t *testing.T, id, rateLimit string)
	stored   func(t *testing.T, id string) *configstoreTables.TableRateLimit
	requests func(t *testing.T, id string) []configstoreTables.TableRateLimit // the owner's request limits
	read     func(t *testing.T, id string) map[string]any
}

// rateLimitFlagOwners lists every route that saves a rate limit: the virtual key, a virtual key's
// provider config and per-model budget, a team, a customer, a model config and a provider's governance.
func rateLimitFlagOwners(t *testing.T) map[string]rateLimitFlagOwner {
	return rateLimitFlagOwnersWith(t, nil, nil)
}

// rateLimitFlagOwnersWith is rateLimitFlagOwners on a store wrap returns, when wrap is not nil, so a
// test can put a step in front of a store method the routes call. When managerOut is not nil it is
// set to the routes' manager, so a test can make its reloads fail; a route called while they fail
// must answer the saved-but-not-applied 500 rather than 200.
func rateLimitFlagOwnersWith(t *testing.T, wrap func(configstore.ConfigStore) configstore.ConfigStore, managerOut **rateLimitFlagTestGovernanceManager) map[string]rateLimitFlagOwner {
	SetLogger(&mockLogger{})
	store := setupPricingOverrideHandlerStore(t)
	if wrap != nil {
		store = wrap(store)
	}
	manager := &rateLimitFlagTestGovernanceManager{budgetOverrideTestGovernanceManager: budgetOverrideTestGovernanceManager{store: store}}
	if managerOut != nil {
		*managerOut = manager
	}
	handler := &GovernanceHandler{configStore: store, manager: manager}
	ctx := context.Background()
	require.NoError(t, store.AddProvider(ctx, schemas.OpenAI, configstore.ProviderConfig{}))
	call := func(t *testing.T, run func(*fasthttp.RequestCtx), body string, values map[string]string) []byte {
		t.Helper()
		rc := newTestRequestCtx(body)
		for k, v := range values {
			rc.SetUserValue(k, v)
		}
		run(rc)
		if manager.failReloads {
			require.Equal(t, fasthttp.StatusInternalServerError, rc.Response.StatusCode(), "body=%s resp=%s", body, rc.Response.Body())
			require.Contains(t, string(rc.Response.Body()), SavedNotAppliedCode, "the answer says the write was saved but not applied")
			return rc.Response.Body()
		}
		require.Equal(t, fasthttp.StatusOK, rc.Response.StatusCode(), "body=%s resp=%s", body, rc.Response.Body())
		return rc.Response.Body()
	}
	idOf := func(t *testing.T, body []byte, key string) string {
		t.Helper()
		var resp map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(body, &resp))
		var owner struct {
			ID string `json:"id"`
		}
		require.NoError(t, json.Unmarshal(resp[key], &owner), "resp=%s", body)
		require.NotEmpty(t, owner.ID, "resp=%s", body)
		return owner.ID
	}
	// answer decodes a GET answer into plain JSON values, as a client sees it.
	answer := func(t *testing.T, body []byte) map[string]any {
		t.Helper()
		var resp map[string]any
		require.NoError(t, json.Unmarshal(body, &resp), "resp=%s", body)
		return resp
	}
	// object walks a decoded answer along keys and returns the JSON object found there, or nil.
	object := func(t *testing.T, value any, keys ...string) map[string]any {
		t.Helper()
		for _, key := range keys {
			obj, ok := value.(map[string]any)
			if !ok {
				return nil
			}
			value = obj[key]
		}
		obj, _ := value.(map[string]any)
		return obj
	}
	// first returns the first element of a JSON array, or nil.
	first := func(value any) any {
		list, _ := value.([]any)
		if len(list) == 0 {
			return nil
		}
		return list[0]
	}
	readVirtualKey := func(t *testing.T, id string) map[string]any {
		t.Helper()
		return object(t, answer(t, call(t, handler.getVirtualKey, "", map[string]string{"vk_id": id})), "virtual_key")
	}
	name := func(prefix string) string { return fmt.Sprintf("%s-%d", prefix, time.Now().UnixNano()) }
	// Provider governance is one row per provider, so each create takes a provider of its own.
	providerGovernanceProviders := []schemas.ModelProvider{schemas.Anthropic, schemas.Gemini, schemas.Mistral, schemas.Groq, schemas.Cohere, schemas.Bedrock, schemas.Vertex, schemas.Ollama}
	return map[string]rateLimitFlagOwner{
		"virtual key": {
			create: func(t *testing.T, rl string) string {
				return idOf(t, call(t, handler.createVirtualKey, fmt.Sprintf(`{"name":%q,"rate_limit":%s}`, name("vk"), rl), nil), "virtual_key")
			},
			update: func(t *testing.T, id, rl string) {
				call(t, handler.updateVirtualKey, fmt.Sprintf(`{"rate_limit":%s}`, rl), map[string]string{"vk_id": id})
			},
			stored: func(t *testing.T, id string) *configstoreTables.TableRateLimit {
				return vkScopedRateLimit(t, store, id, nil)
			},
			requests: func(t *testing.T, id string) []configstoreTables.TableRateLimit {
				return vkScopedConfig(t, store, id, nil, configstoreTables.ModelConfigAllModels).RequestLimits
			},
			read: func(t *testing.T, id string) map[string]any {
				return object(t, readVirtualKey(t, id), "rate_limit")
			},
		},
		"virtual key provider config": {
			create: func(t *testing.T, rl string) string {
				return idOf(t, call(t, handler.createVirtualKey, fmt.Sprintf(`{"name":%q,"provider_configs":[{"provider":"openai","allowed_models":["*"],"rate_limit":%s}]}`, name("vk-pc"), rl), nil), "virtual_key")
			},
			update: func(t *testing.T, id, rl string) {
				vk, err := store.GetVirtualKey(ctx, id)
				require.NoError(t, err)
				require.Len(t, vk.ProviderConfigs, 1)
				call(t, handler.updateVirtualKey, fmt.Sprintf(`{"provider_configs":[{"id":%d,"provider":"openai","allowed_models":["*"],"rate_limit":%s}]}`, vk.ProviderConfigs[0].ID, rl), map[string]string{"vk_id": id})
			},
			stored: func(t *testing.T, id string) *configstoreTables.TableRateLimit {
				provider := "openai"
				return vkScopedRateLimit(t, store, id, &provider)
			},
			requests: func(t *testing.T, id string) []configstoreTables.TableRateLimit {
				provider := "openai"
				return vkScopedConfig(t, store, id, &provider, configstoreTables.ModelConfigAllModels).RequestLimits
			},
			read: func(t *testing.T, id string) map[string]any {
				return object(t, first(readVirtualKey(t, id)["provider_configs"]), "rate_limit")
			},
		},
		"team": {
			create: func(t *testing.T, rl string) string {
				return idOf(t, call(t, handler.createTeam, fmt.Sprintf(`{"name":%q,"rate_limit":%s}`, name("team"), rl), nil), "team")
			},
			update: func(t *testing.T, id, rl string) {
				call(t, handler.updateTeam, fmt.Sprintf(`{"rate_limit":%s}`, rl), map[string]string{"team_id": id})
			},
			stored: func(t *testing.T, id string) *configstoreTables.TableRateLimit {
				team, err := store.GetTeam(ctx, id)
				require.NoError(t, err)
				return team.RateLimit
			},
			requests: func(t *testing.T, id string) []configstoreTables.TableRateLimit {
				team, err := store.GetTeam(ctx, id)
				require.NoError(t, err)
				return team.RequestLimits
			},
			read: func(t *testing.T, id string) map[string]any {
				return object(t, answer(t, call(t, handler.getTeam, "", map[string]string{"team_id": id})), "team", "rate_limit")
			},
		},
		"customer": {
			create: func(t *testing.T, rl string) string {
				return idOf(t, call(t, handler.createCustomer, fmt.Sprintf(`{"name":%q,"rate_limit":%s}`, name("customer"), rl), nil), "customer")
			},
			update: func(t *testing.T, id, rl string) {
				call(t, handler.updateCustomer, fmt.Sprintf(`{"rate_limit":%s}`, rl), map[string]string{"customer_id": id})
			},
			stored: func(t *testing.T, id string) *configstoreTables.TableRateLimit {
				customer, err := store.GetCustomer(ctx, id)
				require.NoError(t, err)
				return customer.RateLimit
			},
			requests: func(t *testing.T, id string) []configstoreTables.TableRateLimit {
				customer, err := store.GetCustomer(ctx, id)
				require.NoError(t, err)
				return customer.RequestLimits
			},
			read: func(t *testing.T, id string) map[string]any {
				return object(t, answer(t, call(t, handler.getCustomer, "", map[string]string{"customer_id": id})), "customer", "rate_limit")
			},
		},
		"virtual key model budget": {
			create: func(t *testing.T, rl string) string {
				return idOf(t, call(t, handler.createVirtualKey, fmt.Sprintf(`{"name":%q,"provider_configs":[{"provider":"openai","allowed_models":["*"],"model_budgets":[{"model_name":"gpt-4o","rate_limit":%s}]}]}`, name("vk-mb"), rl), nil), "virtual_key")
			},
			update: func(t *testing.T, id, rl string) {
				vk, err := store.GetVirtualKey(ctx, id)
				require.NoError(t, err)
				require.Len(t, vk.ProviderConfigs, 1)
				call(t, handler.updateVirtualKey, fmt.Sprintf(`{"provider_configs":[{"id":%d,"provider":"openai","allowed_models":["*"],"model_budgets":[{"model_name":"gpt-4o","rate_limit":%s}]}]}`, vk.ProviderConfigs[0].ID, rl), map[string]string{"vk_id": id})
			},
			stored: func(t *testing.T, id string) *configstoreTables.TableRateLimit {
				return vkModelRateLimit(t, store, id, "openai", "gpt-4o")
			},
			requests: func(t *testing.T, id string) []configstoreTables.TableRateLimit {
				provider := "openai"
				return vkScopedConfig(t, store, id, &provider, "gpt-4o").RequestLimits
			},
			read: func(t *testing.T, id string) map[string]any {
				pc := object(t, first(readVirtualKey(t, id)["provider_configs"]))
				budgets, _ := pc["model_budgets"].([]any)
				for _, b := range budgets {
					if budget, _ := b.(map[string]any); budget["model_name"] == "gpt-4o" {
						return object(t, budget, "rate_limit")
					}
				}
				return nil
			},
		},
		"model config": {
			create: func(t *testing.T, rl string) string {
				return idOf(t, call(t, handler.createModelConfig, fmt.Sprintf(`{"model_name":%q,"rate_limit":%s}`, name("model"), rl), nil), "model_config")
			},
			update: func(t *testing.T, id, rl string) {
				call(t, handler.updateModelConfig, fmt.Sprintf(`{"rate_limit":%s}`, rl), map[string]string{"mc_id": id})
			},
			stored: func(t *testing.T, id string) *configstoreTables.TableRateLimit {
				mc, err := store.GetModelConfigByID(ctx, id)
				require.NoError(t, err)
				return storedRateLimitOf(t, store, mc.RateLimitID)
			},
			requests: func(t *testing.T, id string) []configstoreTables.TableRateLimit {
				mc, err := store.GetModelConfigByID(ctx, id)
				require.NoError(t, err)
				return mc.RequestLimits
			},
			read: func(t *testing.T, id string) map[string]any {
				return object(t, answer(t, call(t, handler.getModelConfig, "", map[string]string{"mc_id": id})), "model_config", "rate_limit")
			},
		},
		"provider governance": {
			create: func(t *testing.T, rl string) string {
				provider := providerGovernanceProviders[0]
				providerGovernanceProviders = providerGovernanceProviders[1:]
				require.NoError(t, store.AddProvider(ctx, provider, configstore.ProviderConfig{}))
				call(t, handler.updateProviderGovernance, fmt.Sprintf(`{"rate_limit":%s}`, rl), map[string]string{"provider_name": string(provider)})
				return string(provider)
			},
			update: func(t *testing.T, id, rl string) {
				call(t, handler.updateProviderGovernance, fmt.Sprintf(`{"rate_limit":%s}`, rl), map[string]string{"provider_name": id})
			},
			stored: func(t *testing.T, id string) *configstoreTables.TableRateLimit {
				mc, err := store.GetModelConfig(ctx, configstoreTables.ModelConfigScopeGlobal, nil, configstoreTables.ModelConfigAllModels, &id)
				require.NoError(t, err)
				return storedRateLimitOf(t, store, mc.RateLimitID)
			},
			requests: func(t *testing.T, id string) []configstoreTables.TableRateLimit {
				mc, err := store.GetModelConfig(ctx, configstoreTables.ModelConfigScopeGlobal, nil, configstoreTables.ModelConfigAllModels, &id)
				require.NoError(t, err)
				return mc.RequestLimits
			},
			read: func(t *testing.T, id string) map[string]any {
				providers, _ := answer(t, call(t, handler.getProviderGovernance, "", nil))["providers"].([]any)
				for _, p := range providers {
					if entry, _ := p.(map[string]any); entry["provider"] == id {
						return object(t, entry, "rate_limit")
					}
				}
				return nil
			},
		},
	}
}

// storedRateLimitOf reads the rate limit a model config names, or nil when it names none.
func storedRateLimitOf(t *testing.T, store configstore.ConfigStore, id *string) *configstoreTables.TableRateLimit {
	t.Helper()
	if id == nil {
		return nil
	}
	rl, err := store.GetRateLimit(context.Background(), *id)
	require.NoError(t, err)
	return rl
}

// vkModelRateLimit returns the rate limit stored on a virtual key's per-model config for one model of
// one provider.
func vkModelRateLimit(t *testing.T, store configstore.ConfigStore, vkID, provider, model string) *configstoreTables.TableRateLimit {
	t.Helper()
	configs, err := store.GetModelConfigsByScopeAndScopeIDs(context.Background(), configstoreTables.ModelConfigScopeVirtualKey, []string{vkID})
	require.NoError(t, err)
	for _, mc := range configs {
		if mc.ModelName == model && mc.Provider != nil && *mc.Provider == provider {
			return storedRateLimitOf(t, store, mc.RateLimitID)
		}
	}
	t.Fatalf("no key-scoped config for %s/%s on %s", provider, model, vkID)
	return nil
}

// TestVirtualKeyUpdateAddingAProviderWithOnlyTheFlagStoresNoLimit: a virtual key update that adds a
// provider config whose rate limit names only exclude_cached_read_tokens is a removal, as it is for
// a config the key already has, so no limit is stored and a cap added later counts cached reads
// unless it names the flag itself.
func TestVirtualKeyUpdateAddingAProviderWithOnlyTheFlagStoresNoLimit(t *testing.T) {
	SetLogger(&mockLogger{})
	store := setupPricingOverrideHandlerStore(t)
	handler := &GovernanceHandler{configStore: store, manager: &rateLimitFlagTestGovernanceManager{budgetOverrideTestGovernanceManager: budgetOverrideTestGovernanceManager{store: store}}}
	ctx := context.Background()
	require.NoError(t, store.AddProvider(ctx, schemas.OpenAI, configstore.ProviderConfig{}))
	call := func(run func(*fasthttp.RequestCtx), body string, values map[string]string) []byte {
		t.Helper()
		rc := newTestRequestCtx(body)
		for k, v := range values {
			rc.SetUserValue(k, v)
		}
		run(rc)
		require.Equal(t, fasthttp.StatusOK, rc.Response.StatusCode(), "body=%s resp=%s", body, rc.Response.Body())
		return rc.Response.Body()
	}
	var created struct {
		VirtualKey struct {
			ID string `json:"id"`
		} `json:"virtual_key"`
	}
	require.NoError(t, json.Unmarshal(call(handler.createVirtualKey, fmt.Sprintf(`{"name":"vk-flag-only-%d"}`, time.Now().UnixNano()), nil), &created))
	id := created.VirtualKey.ID

	call(handler.updateVirtualKey, `{"provider_configs":[{"provider":"openai","allowed_models":["*"],"rate_limit":{"exclude_cached_read_tokens":true}}]}`, map[string]string{"vk_id": id})
	configs, err := store.GetModelConfigsByScopeAndScopeIDs(ctx, configstoreTables.ModelConfigScopeVirtualKey, []string{id})
	require.NoError(t, err)
	for _, mc := range configs {
		if mc.Provider != nil && *mc.Provider == "openai" {
			assert.Nil(t, mc.RateLimitID, "a flag-only rate limit on a new provider config stores no limit")
		}
	}

	vk, err := store.GetVirtualKey(ctx, id)
	require.NoError(t, err)
	require.Len(t, vk.ProviderConfigs, 1)
	call(handler.updateVirtualKey, fmt.Sprintf(`{"provider_configs":[{"id":%d,"provider":"openai","allowed_models":["*"],"rate_limit":{"token_max_limit":5000,"token_reset_duration":"1h"}}]}`, vk.ProviderConfigs[0].ID), map[string]string{"vk_id": id})
	provider := "openai"
	rl := vkScopedRateLimit(t, store, id, &provider)
	require.NotNil(t, rl.TokenMaxLimit)
	assert.Equal(t, int64(5000), *rl.TokenMaxLimit)
	assert.False(t, storedExcludeCachedReads(t, rl), "the cap added later counts cached reads")
}

// TestRateLimitUpdateWithOnlyTheFlagStoresNoLimitOnAnyRoute: on every update that can create a rate
// limit for an owner that has none (a virtual key's own limit, an existing or new provider config,
// a model entry under an existing or new provider config, a team, a customer, a model config and a
// provider's governance), a rate limit body naming only exclude_cached_read_tokens stores no limit.
func TestRateLimitUpdateWithOnlyTheFlagStoresNoLimitOnAnyRoute(t *testing.T) {
	SetLogger(&mockLogger{})
	store := setupPricingOverrideHandlerStore(t)
	handler := &GovernanceHandler{configStore: store, manager: &rateLimitFlagTestGovernanceManager{budgetOverrideTestGovernanceManager: budgetOverrideTestGovernanceManager{store: store}}}
	ctx := context.Background()
	for _, provider := range []schemas.ModelProvider{schemas.OpenAI, schemas.Anthropic, schemas.Gemini} {
		require.NoError(t, store.AddProvider(ctx, provider, configstore.ProviderConfig{}))
	}
	call := func(t *testing.T, run func(*fasthttp.RequestCtx), body string, values map[string]string) []byte {
		t.Helper()
		rc := newTestRequestCtx(body)
		for k, v := range values {
			rc.SetUserValue(k, v)
		}
		run(rc)
		require.Equal(t, fasthttp.StatusOK, rc.Response.StatusCode(), "body=%s resp=%s", body, rc.Response.Body())
		return rc.Response.Body()
	}
	idOf := func(t *testing.T, body []byte, key string) string {
		t.Helper()
		var resp map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(body, &resp))
		var owner struct {
			ID string `json:"id"`
		}
		require.NoError(t, json.Unmarshal(resp[key], &owner), "resp=%s", body)
		require.NotEmpty(t, owner.ID, "resp=%s", body)
		return owner.ID
	}
	name := func(prefix string) string { return fmt.Sprintf("%s-%d", prefix, time.Now().UnixNano()) }
	// noVKLimit fails when the key-scoped config for model under provider (nil for the key's own)
	// names a rate limit.
	noVKLimit := func(t *testing.T, vkID string, provider *string, model string) {
		t.Helper()
		configs, err := store.GetModelConfigsByScopeAndScopeIDs(ctx, configstoreTables.ModelConfigScopeVirtualKey, []string{vkID})
		require.NoError(t, err)
		for _, mc := range configs {
			if mc.ModelName == model && (mc.Provider == nil) == (provider == nil) && (provider == nil || *mc.Provider == *provider) {
				label := "the key's own"
				if provider != nil {
					label = *provider
				}
				assert.Nil(t, mc.RateLimitID, "no rate limit is stored for %s/%s", label, model)
			}
		}
	}
	flagOnly := `{"exclude_cached_read_tokens":true}`
	openai, anthropic, gemini := "openai", "anthropic", "gemini"

	t.Run("virtual key own limit", func(t *testing.T) {
		vk := idOf(t, call(t, handler.createVirtualKey, fmt.Sprintf(`{"name":%q}`, name("vk")), nil), "virtual_key")
		call(t, handler.updateVirtualKey, `{"rate_limit":`+flagOnly+`}`, map[string]string{"vk_id": vk})
		noVKLimit(t, vk, nil, configstoreTables.ModelConfigAllModels)
	})
	t.Run("virtual key provider configs and model entries", func(t *testing.T) {
		vk := idOf(t, call(t, handler.createVirtualKey, fmt.Sprintf(`{"name":%q,"provider_configs":[{"provider":"openai","allowed_models":["*"]}]}`, name("vk")), nil), "virtual_key")
		stored, err := store.GetVirtualKey(ctx, vk)
		require.NoError(t, err)
		require.Len(t, stored.ProviderConfigs, 1)
		pcID := stored.ProviderConfigs[0].ID
		call(t, handler.updateVirtualKey, fmt.Sprintf(`{"provider_configs":[{"id":%d,"provider":"openai","allowed_models":["*"],"rate_limit":%s}]}`, pcID, flagOnly), map[string]string{"vk_id": vk})
		noVKLimit(t, vk, &openai, configstoreTables.ModelConfigAllModels)
		call(t, handler.updateVirtualKey, fmt.Sprintf(`{"provider_configs":[{"id":%d,"provider":"openai","allowed_models":["*"],"model_budgets":[{"model_name":"gpt-4o","rate_limit":%s}]},{"provider":"anthropic","allowed_models":["*"],"rate_limit":%s,"model_budgets":[{"model_name":"claude-sonnet-5","rate_limit":%s}]}]}`, pcID, flagOnly, flagOnly, flagOnly), map[string]string{"vk_id": vk})
		noVKLimit(t, vk, &openai, "gpt-4o")
		noVKLimit(t, vk, &anthropic, configstoreTables.ModelConfigAllModels)
		noVKLimit(t, vk, &anthropic, "claude-sonnet-5")
	})
	t.Run("team", func(t *testing.T) {
		team := idOf(t, call(t, handler.createTeam, fmt.Sprintf(`{"name":%q}`, name("team")), nil), "team")
		call(t, handler.updateTeam, `{"rate_limit":`+flagOnly+`}`, map[string]string{"team_id": team})
		stored, err := store.GetTeam(ctx, team)
		require.NoError(t, err)
		assert.Nil(t, stored.RateLimitID)
	})
	t.Run("customer", func(t *testing.T) {
		customer := idOf(t, call(t, handler.createCustomer, fmt.Sprintf(`{"name":%q}`, name("customer")), nil), "customer")
		call(t, handler.updateCustomer, `{"rate_limit":`+flagOnly+`}`, map[string]string{"customer_id": customer})
		stored, err := store.GetCustomer(ctx, customer)
		require.NoError(t, err)
		assert.Nil(t, stored.RateLimitID)
	})
	t.Run("model config", func(t *testing.T) {
		mc := idOf(t, call(t, handler.createModelConfig, fmt.Sprintf(`{"model_name":%q}`, name("model")), nil), "model_config")
		call(t, handler.updateModelConfig, `{"rate_limit":`+flagOnly+`}`, map[string]string{"mc_id": mc})
		stored, err := store.GetModelConfigByID(ctx, mc)
		require.NoError(t, err)
		assert.Nil(t, stored.RateLimitID)
	})
	t.Run("provider governance", func(t *testing.T) {
		call(t, handler.updateProviderGovernance, `{"rate_limit":`+flagOnly+`}`, map[string]string{"provider_name": gemini})
		stored, err := store.GetModelConfig(ctx, configstoreTables.ModelConfigScopeGlobal, nil, configstoreTables.ModelConfigAllModels, &gemini)
		if err == nil && stored != nil {
			assert.Nil(t, stored.RateLimitID)
		}
	})
}

// vkScopedRateLimit returns the rate limit a virtual key's governance is stored on: the key-scoped
// all-models config for its own limit (provider nil) or for one of its provider configs.
func vkScopedRateLimit(t *testing.T, store configstore.ConfigStore, vkID string, provider *string) *configstoreTables.TableRateLimit {
	t.Helper()
	configs, err := store.GetModelConfigsByScopeAndScopeIDs(context.Background(), configstoreTables.ModelConfigScopeVirtualKey, []string{vkID})
	require.NoError(t, err)
	for _, mc := range configs {
		if mc.ModelName != configstoreTables.ModelConfigAllModels || (mc.Provider == nil) != (provider == nil) || (provider != nil && *mc.Provider != *provider) {
			continue
		}
		require.NotNil(t, mc.RateLimitID, "the config names its rate limit")
		rl, err := store.GetRateLimit(context.Background(), *mc.RateLimitID)
		require.NoError(t, err)
		return rl
	}
	t.Fatalf("no key-scoped all-models config for provider %v on %s", provider, vkID)
	return nil
}

// vkScopedConfig returns a virtual key's config for provider (nil: the key's own) and model.
func vkScopedConfig(t *testing.T, store configstore.ConfigStore, vkID string, provider *string, model string) configstoreTables.TableModelConfig {
	t.Helper()
	configs, err := store.GetModelConfigsByScopeAndScopeIDs(context.Background(), configstoreTables.ModelConfigScopeVirtualKey, []string{vkID})
	require.NoError(t, err)
	for _, mc := range configs {
		if mc.ModelName == model && (mc.Provider == nil) == (provider == nil) && (provider == nil || *mc.Provider == *provider) {
			return mc
		}
	}
	t.Fatalf("no key-scoped config for %v/%s on %s", provider, model, vkID)
	return configstoreTables.TableModelConfig{}
}

// storedExcludeCachedReads reads whether the stored rate limit leaves cached reads out.
func storedExcludeCachedReads(t *testing.T, rl *configstoreTables.TableRateLimit) bool {
	t.Helper()
	require.NotNil(t, rl, "the rate limit is stored")
	return rl.ExcludeCachedReadTokens
}

// answeredExcludeCachedReads reads exclude_cached_read_tokens from the rate limit object an owner's
// GET route answers: the object must be there and carry the field as a JSON boolean.
func answeredExcludeCachedReads(t *testing.T, owner rateLimitFlagOwner, id string) bool {
	t.Helper()
	rl := owner.read(t, id)
	require.NotNil(t, rl, "the GET answer carries the rate limit")
	value, ok := rl["exclude_cached_read_tokens"]
	require.True(t, ok, "the GET answer names exclude_cached_read_tokens: %v", rl)
	flag, ok := value.(bool)
	require.True(t, ok, "exclude_cached_read_tokens is a boolean: %v", value)
	return flag
}

// TestRateLimitCapsRoundTripWithoutTheCachedReadFlag pins how a rate limit is saved today on every
// owner: a limit created without the flag stores its caps and does not leave cached reads out, and an
// update of its caps stores the new caps.
func TestRateLimitCapsRoundTripWithoutTheCachedReadFlag(t *testing.T) {
	for name, owner := range rateLimitFlagOwners(t) {
		t.Run(name, func(t *testing.T) {
			id := owner.create(t, `{"token_max_limit":5000,"token_reset_duration":"1h"}`)
			rl := owner.stored(t, id)
			require.NotNil(t, rl)
			require.NotNil(t, rl.TokenMaxLimit)
			assert.Equal(t, int64(5000), *rl.TokenMaxLimit)
			assert.False(t, storedExcludeCachedReads(t, rl), "cached reads count by default")

			owner.update(t, id, `{"token_max_limit":9000,"token_reset_duration":"1h"}`)
			rl = owner.stored(t, id)
			require.NotNil(t, rl.TokenMaxLimit)
			assert.Equal(t, int64(9000), *rl.TokenMaxLimit)
			assert.False(t, storedExcludeCachedReads(t, rl))
		})
	}
}

// TestRateLimitExcludeCachedReadTokensRoundTrip: a rate limit created with exclude_cached_read_tokens
// stores it, an update that omits the flag keeps it, an explicit false clears it and an explicit true
// sets it again, on every owner, and the owner's GET route answers the flag as stored at each step.
func TestRateLimitExcludeCachedReadTokensRoundTrip(t *testing.T) {
	for name, owner := range rateLimitFlagOwners(t) {
		t.Run(name, func(t *testing.T) {
			id := owner.create(t, `{"token_max_limit":5000,"token_reset_duration":"1h","exclude_cached_read_tokens":true}`)
			assert.True(t, storedExcludeCachedReads(t, owner.stored(t, id)), "create stores the flag")
			assert.True(t, answeredExcludeCachedReads(t, owner, id), "the GET answer shows the flag after create")

			owner.update(t, id, `{"token_max_limit":9000,"token_reset_duration":"1h"}`)
			rl := owner.stored(t, id)
			require.NotNil(t, rl.TokenMaxLimit)
			assert.Equal(t, int64(9000), *rl.TokenMaxLimit)
			assert.True(t, storedExcludeCachedReads(t, rl), "an update that omits the flag keeps it")
			assert.True(t, answeredExcludeCachedReads(t, owner, id), "the GET answer shows the flag kept")

			owner.update(t, id, `{"token_max_limit":9000,"token_reset_duration":"1h","exclude_cached_read_tokens":false}`)
			assert.False(t, storedExcludeCachedReads(t, owner.stored(t, id)), "an explicit false clears it")
			assert.False(t, answeredExcludeCachedReads(t, owner, id), "the GET answer shows the flag cleared")

			owner.update(t, id, `{"token_max_limit":9000,"token_reset_duration":"1h","exclude_cached_read_tokens":true}`)
			assert.True(t, storedExcludeCachedReads(t, owner.stored(t, id)), "an explicit true sets it again")
			assert.True(t, answeredExcludeCachedReads(t, owner, id), "the GET answer shows the flag set again")
		})
	}
}

// racingRateLimitStore runs race once, inside the next rate limit update's transaction and before
// the update reads the row: a save that lands after a route read the limit and before it saves.
type racingRateLimitStore struct {
	configstore.ConfigStore
	race func(tx *gorm.DB, rateLimitID string)
}

// UpdateRateLimit runs the pending race, if any, then the store's update.
func (s *racingRateLimitStore) UpdateRateLimit(ctx context.Context, rateLimit *configstoreTables.TableRateLimit, tx ...*gorm.DB) error {
	if race := s.race; race != nil && len(tx) > 0 {
		s.race = nil
		race(tx[0], rateLimit.ID)
	}
	return s.ConfigStore.UpdateRateLimit(ctx, rateLimit, tx...)
}

// TestRateLimitUpdateThatOmitsTheFlagKeepsAFlagSavedAfterItsRead: on every route, an update that
// changes only the caps, whose save runs after another save set exclude_cached_read_tokens and
// counted usage on the same limit, stores its caps and keeps that flag and that usage; an
// explicit false still clears the flag.
func TestRateLimitUpdateThatOmitsTheFlagKeepsAFlagSavedAfterItsRead(t *testing.T) {
	racing := &racingRateLimitStore{}
	owners := rateLimitFlagOwnersWith(t, func(store configstore.ConfigStore) configstore.ConfigStore {
		racing.ConfigStore = store
		return racing
	}, nil)
	for name, owner := range owners {
		t.Run(name, func(t *testing.T) {
			id := owner.create(t, `{"token_max_limit":5000,"token_reset_duration":"1h"}`)
			raced := false
			racing.race = func(tx *gorm.DB, rateLimitID string) {
				raced = true
				require.NoError(t, tx.Model(&configstoreTables.TableRateLimit{}).Where("id = ?", rateLimitID).
					Updates(map[string]any{"exclude_cached_read_tokens": true, "token_current_usage": 77}).Error)
			}
			owner.update(t, id, `{"token_max_limit":9000,"token_reset_duration":"1h"}`)
			require.True(t, raced, "the update saved the limit through UpdateRateLimit")
			rl := owner.stored(t, id)
			require.NotNil(t, rl)
			require.NotNil(t, rl.TokenMaxLimit)
			assert.Equal(t, int64(9000), *rl.TokenMaxLimit, "the update's caps are stored")
			assert.True(t, storedExcludeCachedReads(t, rl), "the flag saved after the update read the limit survives")
			assert.Equal(t, int64(77), rl.TokenCurrentUsage, "the usage counted in between survives")

			owner.update(t, id, `{"token_max_limit":9000,"token_reset_duration":"1h","exclude_cached_read_tokens":false}`)
			assert.False(t, storedExcludeCachedReads(t, owner.stored(t, id)), "an explicit false clears the flag")
		})
	}
}

// TestRateLimitFlagUpdateWhoseReloadFailsKeepsTheSavedFlag: on every route, an update that sets
// exclude_cached_read_tokens and whose re-read of the owner fails after its retries answers 500 with
// saved_not_applied, and the committed flag stays in the database: the write is not rolled back
// because only its re-read failed. Memory keeping the previous record is the manager's part.
func TestRateLimitFlagUpdateWhoseReloadFailsKeepsTheSavedFlag(t *testing.T) {
	var manager *rateLimitFlagTestGovernanceManager
	owners := rateLimitFlagOwnersWith(t, nil, &manager)
	for name, owner := range owners {
		t.Run(name, func(t *testing.T) {
			id := owner.create(t, `{"token_max_limit":5000,"token_reset_duration":"1h"}`)
			require.False(t, storedExcludeCachedReads(t, owner.stored(t, id)))

			manager.failReloads = true
			// Reset even when the update's checks fail, so one route's failure leaves the other
			// routes' reloads working.
			defer func() { manager.failReloads = false }()
			owner.update(t, id, `{"token_max_limit":5000,"token_reset_duration":"1h","exclude_cached_read_tokens":true}`)
			manager.failReloads = false
			assert.True(t, storedExcludeCachedReads(t, owner.stored(t, id)), "the committed flag stays in the database")
		})
	}
}

// TestRateLimitUpdateCapsFollowTheDocumentedRulesOnEveryRoute pins what UpdateRateLimitRequest
// documents for each route family: an update replaces the caps, so a cap left out is cleared on
// every route; team and customer updates keep the stored duration of a cap sent without one; and a
// body with reset durations but no caps removes the limit on team, customer and model config
// updates while virtual key and provider governance updates keep it, flag included.
func TestRateLimitUpdateCapsFollowTheDocumentedRulesOnEveryRoute(t *testing.T) {
	full := `{"token_max_limit":5000,"token_reset_duration":"1h","request_max_limit":50,"request_reset_duration":"1d","exclude_cached_read_tokens":true}`
	removesOnDurationsOnly := map[string]bool{"team": true, "customer": true, "model config": true}
	keepsStoredDuration := map[string]bool{"team": true, "customer": true}
	for name, owner := range rateLimitFlagOwners(t) {
		t.Run(name, func(t *testing.T) {
			id := owner.create(t, full)
			owner.update(t, id, `{"token_max_limit":6000,"token_reset_duration":"1h"}`)
			rl := owner.stored(t, id)
			require.NotNil(t, rl)
			require.NotNil(t, rl.TokenMaxLimit)
			assert.Equal(t, int64(6000), *rl.TokenMaxLimit)
			assert.Nil(t, rl.RequestMaxLimit, "a cap left out is cleared")
			assert.True(t, rl.ExcludeCachedReadTokens, "the omitted flag is kept")

			if keepsStoredDuration[name] {
				owner.update(t, id, `{"token_max_limit":7000,"request_max_limit":70,"request_reset_duration":"1d"}`)
				rl = owner.stored(t, id)
				require.NotNil(t, rl)
				require.NotNil(t, rl.TokenResetDuration)
				assert.Equal(t, "1h", *rl.TokenResetDuration, "a cap sent without its duration keeps the stored one")
				assert.Equal(t, int64(7000), *rl.TokenMaxLimit)
			}

			owner.update(t, id, `{"token_reset_duration":"2h","request_reset_duration":"2d"}`)
			rl = owner.stored(t, id)
			if removesOnDurationsOnly[name] {
				assert.Nil(t, rl, "reset durations with no caps remove the limit")
				return
			}
			require.NotNil(t, rl, "reset durations with no caps keep the limit")
			assert.Nil(t, rl.TokenMaxLimit)
			assert.Nil(t, rl.RequestMaxLimit)
			assert.True(t, rl.ExcludeCachedReadTokens)
		})
	}
}

// TestRateLimitExcludeCachedReadTokensWithoutATokenCap: a request-only limit sent with the flag stores
// one request limit and no token limit, since the flag applies to the token count, and an update naming
// the flag but no cap is a removal on routes where absent caps remove the limit.
func TestRateLimitExcludeCachedReadTokensWithoutATokenCap(t *testing.T) {
	owners := rateLimitFlagOwners(t)
	for _, name := range []string{"team", "customer"} {
		owner := owners[name]
		t.Run(name, func(t *testing.T) {
			id := owner.create(t, `{"request_max_limit":10,"request_reset_duration":"1h","exclude_cached_read_tokens":true}`)
			assert.Nil(t, owner.stored(t, id), "no token limit is stored")
			require.Len(t, owner.requests(t, id), 1)

			owner.update(t, id, `{"exclude_cached_read_tokens":false}`)
			assert.Nil(t, owner.stored(t, id))
			assert.Empty(t, owner.requests(t, id), "a body with no cap removes the limit")
		})
	}
}

// TestRequestOnlyRateLimitRoundTripsWithoutTheCachedReadFlag pins a request-only rate_limit sent by a
// client that knows nothing of cached reads or request_limits, on every owner: its request cap becomes
// one request limit and no token limit is stored, and an update of the cap updates that request limit.
func TestRequestOnlyRateLimitRoundTripsWithoutTheCachedReadFlag(t *testing.T) {
	for name, owner := range rateLimitFlagOwners(t) {
		t.Run(name, func(t *testing.T) {
			id := owner.create(t, `{"request_max_limit":10,"request_reset_duration":"1h"}`)
			assert.Nil(t, owner.read(t, id), "no token limit is stored")
			rules := owner.requests(t, id)
			require.Len(t, rules, 1)
			require.NotNil(t, rules[0].RequestMaxLimit)
			assert.Equal(t, int64(10), *rules[0].RequestMaxLimit)

			owner.update(t, id, `{"request_max_limit":20,"request_reset_duration":"1h"}`)
			assert.Nil(t, owner.read(t, id))
			updated := owner.requests(t, id)
			require.Len(t, updated, 1)
			assert.Equal(t, rules[0].ID, updated[0].ID, "the request limit is updated in place")
			assert.Equal(t, int64(20), *updated[0].RequestMaxLimit)
		})
	}
}

// vkAllModelsBudgets reads the budgets on a virtual key's all-models model config, which is where
// a key's own budgets live.
func vkAllModelsBudgets(t *testing.T, store configstore.ConfigStore, vkID string) []configstoreTables.TableBudget {
	t.Helper()
	configs, err := store.GetModelConfigs(context.Background())
	require.NoError(t, err)
	for _, mc := range configs {
		if mc.Scope == configstoreTables.ModelConfigScopeVirtualKey && mc.ScopeID != nil && *mc.ScopeID == vkID &&
			mc.ModelName == configstoreTables.ModelConfigAllModels && mc.Provider == nil {
			return mc.Budgets
		}
	}
	return nil
}

// TestVirtualKeyBudgetScopeDuplicateValidation pins the scope-aware reset-period rule on a virtual
// key: one reset period may be used once per scope, so a shared and an MCP budget over the same day
// coexist, while two MCP budgets over the same day are refused. Scope round-trips on create and is
// editable in place by ID without losing the row.
func TestVirtualKeyBudgetScopeDuplicateValidation(t *testing.T) {
	SetLogger(&mockLogger{})
	store := setupPricingOverrideHandlerStore(t)
	handler := &GovernanceHandler{configStore: store, manager: &budgetOverrideTestGovernanceManager{store: store}}

	dup := newTestRequestCtx(`{"name":"scoped-dup","budgets":[{"max_limit":5,"reset_duration":"1d","scope":"mcp"},{"max_limit":6,"reset_duration":"1d","scope":"mcp"}]}`)
	handler.createVirtualKey(dup)
	require.Equal(t, fasthttp.StatusBadRequest, dup.Response.StatusCode(), "resp=%s", dup.Response.Body())
	assert.Contains(t, string(dup.Response.Body()), "duplicate reset_duration 1d for scope mcp")

	// Omitted scope is the shared default, so it collides with an explicit "shared".
	dupDefault := newTestRequestCtx(`{"name":"scoped-dup-default","budgets":[{"max_limit":5,"reset_duration":"1d"},{"max_limit":6,"reset_duration":"1d","scope":"shared"}]}`)
	handler.createVirtualKey(dupDefault)
	require.Equal(t, fasthttp.StatusBadRequest, dupDefault.Response.StatusCode(), "resp=%s", dupDefault.Response.Body())

	invalid := newTestRequestCtx(`{"name":"scoped-invalid","budgets":[{"max_limit":5,"reset_duration":"1d","scope":"tools"}]}`)
	handler.createVirtualKey(invalid)
	require.Equal(t, fasthttp.StatusBadRequest, invalid.Response.StatusCode(), "resp=%s", invalid.Response.Body())

	create := newTestRequestCtx(`{"name":"scoped","budgets":[{"max_limit":10,"reset_duration":"1d"},{"max_limit":5,"reset_duration":"1d","scope":"mcp"},{"max_limit":8,"reset_duration":"1d","scope":"model"}]}`)
	handler.createVirtualKey(create)
	require.Equal(t, fasthttp.StatusOK, create.Response.StatusCode(), "resp=%s", create.Response.Body())
	var created struct {
		VirtualKey struct {
			ID string `json:"id"`
		} `json:"virtual_key"`
	}
	require.NoError(t, json.Unmarshal(create.Response.Body(), &created))

	budgets := vkAllModelsBudgets(t, store, created.VirtualKey.ID)
	require.Len(t, budgets, 3)
	byScope := map[configstoreTables.LimitScope]configstoreTables.TableBudget{}
	for _, b := range budgets {
		byScope[b.Scope] = b
	}
	require.Contains(t, byScope, configstoreTables.LimitScopeShared)
	require.Contains(t, byScope, configstoreTables.LimitScopeMCP)
	require.Contains(t, byScope, configstoreTables.LimitScopeModel)
	assert.Equal(t, 5.0, byScope[configstoreTables.LimitScopeMCP].MaxLimit)

	// Edit by ID: the MCP budget becomes a weekly one and the model budget moves to MCP over the
	// day the old MCP budget vacated. Both keep their rows.
	mcpID, modelID, sharedID := byScope[configstoreTables.LimitScopeMCP].ID, byScope[configstoreTables.LimitScopeModel].ID, byScope[configstoreTables.LimitScopeShared].ID
	update := newTestRequestCtx(fmt.Sprintf(`{"budgets":[{"id":%q,"max_limit":10,"reset_duration":"1d"},{"id":%q,"max_limit":5,"reset_duration":"1w","scope":"mcp"},{"id":%q,"max_limit":8,"reset_duration":"1d","scope":"mcp"}]}`, sharedID, mcpID, modelID))
	update.SetUserValue("vk_id", created.VirtualKey.ID)
	handler.updateVirtualKey(update)
	require.Equal(t, fasthttp.StatusOK, update.Response.StatusCode(), "resp=%s", update.Response.Body())
	updated := map[string]configstoreTables.TableBudget{}
	for _, b := range vkAllModelsBudgets(t, store, created.VirtualKey.ID) {
		updated[b.ID] = b
	}
	require.Len(t, updated, 3)
	assert.Equal(t, configstoreTables.LimitScopeMCP, updated[modelID].Scope)
	assert.Equal(t, "1w", updated[mcpID].ResetDuration)

	// An update that would leave two MCP budgets on the same day is refused.
	dupUpdate := newTestRequestCtx(fmt.Sprintf(`{"budgets":[{"id":%q,"max_limit":5,"reset_duration":"1d","scope":"mcp"},{"id":%q,"max_limit":8,"reset_duration":"1d","scope":"mcp"}]}`, mcpID, modelID))
	dupUpdate.SetUserValue("vk_id", created.VirtualKey.ID)
	handler.updateVirtualKey(dupUpdate)
	require.Equal(t, fasthttp.StatusBadRequest, dupUpdate.Response.StatusCode(), "resp=%s", dupUpdate.Response.Body())

	t.Run("teams follow the same rule", func(t *testing.T) {
		teamHandler := &GovernanceHandler{configStore: store, manager: pricingOverrideTestGovernanceManager{}}
		dup := newTestRequestCtx(`{"name":"team-dup","budgets":[{"max_limit":5,"reset_duration":"1M","scope":"model"},{"max_limit":6,"reset_duration":"1M","scope":"model"}]}`)
		teamHandler.createTeam(dup)
		require.Equal(t, fasthttp.StatusBadRequest, dup.Response.StatusCode(), "resp=%s", dup.Response.Body())

		ok := newTestRequestCtx(`{"name":"team-ok","budgets":[{"max_limit":5,"reset_duration":"1M"},{"max_limit":6,"reset_duration":"1M","scope":"mcp"}]}`)
		teamHandler.createTeam(ok)
		require.Equal(t, fasthttp.StatusOK, ok.Response.StatusCode(), "resp=%s", ok.Response.Body())
	})
}

// TestBudgetScopeRejectedWhereMCPCannotReach pins that the mcp scope is only accepted on a model
// config MCP tool executions are charged against (all models, no provider), and refused on a
// provider- or model-specific one where it could never take effect, while model stays accepted there.
func TestBudgetScopeRejectedWhereMCPCannotReach(t *testing.T) {
	SetLogger(&mockLogger{})
	store := setupPricingOverrideHandlerStore(t)
	handler := &GovernanceHandler{configStore: store, manager: &modelConfigTestGovernanceManager{store: store}}

	for _, body := range []string{
		`{"model_name":"gpt-4o","provider":"openai","budgets":[{"max_limit":1,"reset_duration":"1h","scope":"mcp"}]}`,
		`{"model_name":"gpt-4o","budgets":[{"max_limit":1,"reset_duration":"1h","scope":"mcp"}]}`,
		`{"model_name":"*","provider":"openai","budgets":[{"max_limit":1,"reset_duration":"1h","scope":"mcp"}]}`,
	} {
		ctx := newTestRequestCtx(body)
		handler.createModelConfig(ctx)
		require.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode(), "body=%s resp=%s", body, ctx.Response.Body())
	}

	for _, body := range []string{
		`{"model_name":"gpt-4o-mini","provider":"openai","budgets":[{"max_limit":1,"reset_duration":"1h","scope":"model"}]}`,
		`{"model_name":"gpt-4o-mini","budgets":[{"max_limit":1,"reset_duration":"1h","scope":"model"}]}`,
		`{"model_name":"*","provider":"openai","budgets":[{"max_limit":1,"reset_duration":"1h","scope":"model"}]}`,
	} {
		ctx := newTestRequestCtx(body)
		handler.createModelConfig(ctx)
		require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), "body=%s resp=%s", body, ctx.Response.Body())
		var modelScoped struct {
			ModelConfig configstoreTables.TableModelConfig `json:"model_config"`
		}
		require.NoError(t, json.Unmarshal(ctx.Response.Body(), &modelScoped))
		require.Len(t, modelScoped.ModelConfig.Budgets, 1, "body=%s", body)
		assert.Equal(t, configstoreTables.LimitScopeModel, modelScoped.ModelConfig.Budgets[0].Scope, "body=%s", body)
	}

	ok := newTestRequestCtx(`{"model_name":"*","budgets":[{"max_limit":1,"reset_duration":"1h"},{"max_limit":2,"reset_duration":"1h","scope":"mcp"}]}`)
	handler.createModelConfig(ok)
	require.Equal(t, fasthttp.StatusOK, ok.Response.StatusCode(), "resp=%s", ok.Response.Body())
	var created struct {
		ModelConfig struct {
			ID string `json:"id"`
		} `json:"model_config"`
	}
	require.NoError(t, json.Unmarshal(ok.Response.Body(), &created))

	// Narrowing the all-models limit without resending budgets would strand the MCP budget on a tier
	// MCP never reaches, so it is refused as a bad request.
	narrow := newTestRequestCtx(`{"model_name":"gpt-4o"}`)
	narrow.SetUserValue("mc_id", created.ModelConfig.ID)
	handler.updateModelConfig(narrow)
	require.Equal(t, fasthttp.StatusBadRequest, narrow.Response.StatusCode(), "resp=%s", narrow.Response.Body())

	// Sending an MCP budget to a specific-model limit on update is a 400, not a 500; a model one is kept.
	specific := newTestRequestCtx(`{"model_name":"gpt-4o","provider":"openai","budgets":[{"max_limit":1,"reset_duration":"1h"}]}`)
	handler.createModelConfig(specific)
	require.Equal(t, fasthttp.StatusOK, specific.Response.StatusCode(), "resp=%s", specific.Response.Body())
	require.NoError(t, json.Unmarshal(specific.Response.Body(), &created))
	update := newTestRequestCtx(`{"budgets":[{"max_limit":1,"reset_duration":"1h","scope":"mcp"}]}`)
	update.SetUserValue("mc_id", created.ModelConfig.ID)
	handler.updateModelConfig(update)
	require.Equal(t, fasthttp.StatusBadRequest, update.Response.StatusCode(), "resp=%s", update.Response.Body())
	modelUpdate := newTestRequestCtx(`{"budgets":[{"max_limit":1,"reset_duration":"1h","scope":"model"}]}`)
	modelUpdate.SetUserValue("mc_id", created.ModelConfig.ID)
	handler.updateModelConfig(modelUpdate)
	require.Equal(t, fasthttp.StatusOK, modelUpdate.Response.StatusCode(), "resp=%s", modelUpdate.Response.Body())
	stored, err := store.GetModelConfigByID(context.Background(), created.ModelConfig.ID)
	require.NoError(t, err)
	require.Len(t, stored.Budgets, 1)
	assert.Equal(t, configstoreTables.LimitScopeModel, stored.Budgets[0].Scope)
}

// listedModelConfigs lists model configs through the handler with the given query string.
func listedModelConfigs(t *testing.T, handler *GovernanceHandler, query string) []configstoreTables.TableModelConfig {
	t.Helper()
	ctx := newTestRequestCtx("")
	ctx.Request.SetRequestURI("/api/governance/model-configs?" + query)
	handler.getModelConfigs(ctx)
	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), "query=%s resp=%s", query, ctx.Response.Body())
	var resp struct {
		ModelConfigs []configstoreTables.TableModelConfig `json:"model_configs"`
		TotalCount   int64                                `json:"total_count"`
	}
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &resp))
	require.Equal(t, int64(len(resp.ModelConfigs)), resp.TotalCount)
	return resp.ModelConfigs
}

// TestModelConfigsAppliesToMCPListsHolderLevelRows pins the MCP Budgets & Limits page contract: with
// applies_to=mcp the model-config list returns the holder-level rows (model "*", no provider) of the
// deployment and of virtual keys that carry a shared or mcp budget, and nothing narrower. Saving MCP
// and shared lines on a key's holder-level row with the row's full budget list, as the page does,
// keeps the model-only lines the Models page set there, rows and usage included.
func TestModelConfigsAppliesToMCPListsHolderLevelRows(t *testing.T) {
	SetLogger(&mockLogger{})
	store := setupPricingOverrideHandlerStore(t)
	vkHandler := &GovernanceHandler{configStore: store, manager: &budgetOverrideTestGovernanceManager{store: store}}
	handler := &GovernanceHandler{configStore: store, manager: &modelConfigTestGovernanceManager{store: store}}

	createVK := newTestRequestCtx(`{"name":"mcp-page-key","budgets":[{"max_limit":8,"reset_duration":"1d","scope":"model"}]}`)
	vkHandler.createVirtualKey(createVK)
	require.Equal(t, fasthttp.StatusOK, createVK.Response.StatusCode(), "resp=%s", createVK.Response.Body())
	var createdVK struct {
		VirtualKey struct {
			ID string `json:"id"`
		} `json:"virtual_key"`
	}
	require.NoError(t, json.Unmarshal(createVK.Response.Body(), &createdVK))
	vkID := createdVK.VirtualKey.ID

	for _, body := range []string{
		`{"model_name":"*","budgets":[{"max_limit":5,"reset_duration":"1M"}]}`,
		`{"model_name":"gpt-4o","budgets":[{"max_limit":5,"reset_duration":"1M"}]}`,
		`{"model_name":"*","provider":"openai","budgets":[{"max_limit":5,"reset_duration":"1M"}]}`,
		fmt.Sprintf(`{"model_name":"*","provider":"openai","scope":"virtual_key","scope_id":%q,"budgets":[{"max_limit":5,"reset_duration":"1M"}]}`, vkID),
	} {
		ctx := newTestRequestCtx(body)
		handler.createModelConfig(ctx)
		require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), "body=%s resp=%s", body, ctx.Response.Body())
	}

	const mcpPage = "applies_to=mcp&scope=global,virtual_key"
	listed := listedModelConfigs(t, handler, mcpPage)
	require.Len(t, listed, 1, "the key's holder-level row has model-only lines, so only the deployment's row is listed")
	assert.Equal(t, configstoreTables.ModelConfigScopeGlobal, listed[0].Scope)
	assert.Equal(t, configstoreTables.ModelConfigAllModels, listed[0].ModelName)
	assert.Nil(t, listed[0].Provider)

	// The page finds the key's holder-level row among its all-models rows and saves it with every
	// line it read back, adding a shared and an MCP line beside the model-only one.
	var row *configstoreTables.TableModelConfig
	for _, mc := range listedModelConfigs(t, handler, "scope=virtual_key&scope_id="+vkID+"&search=*") {
		if mc.ModelName == configstoreTables.ModelConfigAllModels && mc.Provider == nil {
			row = &mc
		}
	}
	require.NotNil(t, row, "a key's own budgets live on its holder-level row")
	require.Len(t, row.Budgets, 1)
	// holder_level=true finds that row exactly, without the key's provider-wide row beside it.
	exact := listedModelConfigs(t, handler, "holder_level=true&scope=virtual_key&scope_id="+vkID)
	require.Len(t, exact, 1)
	assert.Equal(t, row.ID, exact[0].ID)
	modelLine := row.Budgets[0]
	require.Equal(t, configstoreTables.LimitScopeModel, modelLine.Scope)
	require.NoError(t, store.UpdateBudgetUsage(context.Background(), modelLine.ID, 3))

	update := newTestRequestCtx(fmt.Sprintf(`{"budgets":[{"id":%q,"max_limit":8,"reset_duration":"1d","scope":"model"},{"max_limit":2,"reset_duration":"1d","scope":"mcp"},{"max_limit":20,"reset_duration":"1M"}]}`, modelLine.ID))
	update.SetUserValue("mc_id", row.ID)
	handler.updateModelConfig(update)
	require.Equal(t, fasthttp.StatusOK, update.Response.StatusCode(), "resp=%s", update.Response.Body())

	byScope := map[configstoreTables.LimitScope]configstoreTables.TableBudget{}
	for _, b := range vkAllModelsBudgets(t, store, vkID) {
		byScope[b.Scope] = b
	}
	require.Len(t, byScope, 3)
	assert.Equal(t, modelLine.ID, byScope[configstoreTables.LimitScopeModel].ID, "the model-only line keeps its row")
	assert.Equal(t, 3.0, byScope[configstoreTables.LimitScopeModel].CurrentUsage, "and its usage")
	assert.Equal(t, 2.0, byScope[configstoreTables.LimitScopeMCP].MaxLimit)
	assert.Equal(t, 20.0, byScope[configstoreTables.LimitScopeShared].MaxLimit)

	listed = listedModelConfigs(t, handler, mcpPage)
	require.Len(t, listed, 2, "with shared and mcp lines the key's row joins the MCP page")
	ids := []string{listed[0].ID, listed[1].ID}
	assert.Contains(t, ids, row.ID)

	invalid := newTestRequestCtx("")
	invalid.Request.SetRequestURI("/api/governance/model-configs?applies_to=model")
	handler.getModelConfigs(invalid)
	assert.Equal(t, fasthttp.StatusBadRequest, invalid.Response.StatusCode(), "resp=%s", invalid.Response.Body())
}

// TestModelConfigsFromMemoryTakesACommaSeparatedScope: the in-memory listing reads scope as a list,
// as the database path does, so the MCP page's applies_to=mcp&scope=global,virtual_key returns both.
func TestModelConfigsFromMemoryTakesACommaSeparatedScope(t *testing.T) {
	SetLogger(&mockLogger{})
	store := setupPricingOverrideHandlerStore(t)
	vkHandler := &GovernanceHandler{configStore: store, manager: &budgetOverrideTestGovernanceManager{store: store}}
	handler := &GovernanceHandler{configStore: store, manager: &modelConfigTestGovernanceManager{store: store}}

	createVK := newTestRequestCtx(`{"name":"from-memory-key","budgets":[{"max_limit":8,"reset_duration":"1d","scope":"mcp"}]}`)
	vkHandler.createVirtualKey(createVK)
	require.Equal(t, fasthttp.StatusOK, createVK.Response.StatusCode(), "resp=%s", createVK.Response.Body())

	for _, body := range []string{
		`{"model_name":"*","budgets":[{"max_limit":5,"reset_duration":"1M","scope":"mcp"}]}`,
		`{"model_name":"*","provider":"openai","budgets":[{"max_limit":5,"reset_duration":"1M"}]}`,
	} {
		ctx := newTestRequestCtx(body)
		handler.createModelConfig(ctx)
		require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), "body=%s resp=%s", body, ctx.Response.Body())
	}

	for query, want := range map[string]int{
		"applies_to=mcp&scope=global,virtual_key&from_memory=true":    2,
		"applies_to=mcp&scope=global&from_memory=true":                1,
		"applies_to=mcp&scope=virtual_key&from_memory=true":           1,
		"holder_level=true&scope=global,virtual_key&from_memory=true": 2,
		"holder_level=true&scope=global&from_memory=true":             1,
	} {
		assert.Len(t, listedModelConfigs(t, handler, query), want, query)
	}
}

// TestModelConfigAppliesTo pins the in-memory listing's filter, which must agree with the store's.
func TestModelConfigAppliesTo(t *testing.T) {
	openai := "openai"
	budgets := func(scopes ...configstoreTables.LimitScope) []configstoreTables.TableBudget {
		out := make([]configstoreTables.TableBudget, 0, len(scopes))
		for _, scope := range scopes {
			out = append(out, configstoreTables.TableBudget{Scope: scope})
		}
		return out
	}
	assert.True(t, modelConfigAppliesTo(&configstoreTables.TableModelConfig{ModelName: "*", Budgets: budgets(configstoreTables.LimitScopeModel, configstoreTables.LimitScopeMCP)}, configstoreTables.LimitScopeMCP))
	assert.True(t, modelConfigAppliesTo(&configstoreTables.TableModelConfig{ModelName: "*", Budgets: budgets("")}, configstoreTables.LimitScopeMCP), "an unset scope reads as shared")
	assert.False(t, modelConfigAppliesTo(&configstoreTables.TableModelConfig{ModelName: "*", Budgets: budgets(configstoreTables.LimitScopeModel)}, configstoreTables.LimitScopeMCP))
	assert.False(t, modelConfigAppliesTo(&configstoreTables.TableModelConfig{ModelName: "*"}, configstoreTables.LimitScopeMCP))
	assert.True(t, modelConfigAppliesTo(&configstoreTables.TableModelConfig{ModelName: "*", RequestLimits: []configstoreTables.TableRateLimit{{Scope: configstoreTables.LimitScopeMCP}}}, configstoreTables.LimitScopeMCP), "an mcp request limit reaches MCP traffic")
	assert.False(t, modelConfigAppliesTo(&configstoreTables.TableModelConfig{ModelName: "*", RequestLimits: []configstoreTables.TableRateLimit{{Scope: configstoreTables.LimitScopeModel}}}, configstoreTables.LimitScopeMCP))
	assert.False(t, modelConfigAppliesTo(&configstoreTables.TableModelConfig{ModelName: "*", Provider: &openai, Budgets: budgets(configstoreTables.LimitScopeShared)}, configstoreTables.LimitScopeMCP))
	assert.False(t, modelConfigAppliesTo(&configstoreTables.TableModelConfig{ModelName: "gpt-4o", Budgets: budgets(configstoreTables.LimitScopeShared)}, configstoreTables.LimitScopeMCP))
	combined := int64(5)
	assert.True(t, modelConfigAppliesTo(&configstoreTables.TableModelConfig{ModelName: "*", RateLimit: &configstoreTables.TableRateLimit{RequestMaxLimit: &combined}}, configstoreTables.LimitScopeMCP),
		"a legacy combined rate limit's request limit is shared, so MCP traffic counts on it")
	assert.False(t, modelConfigAppliesTo(&configstoreTables.TableModelConfig{ModelName: "*", RateLimit: &configstoreTables.TableRateLimit{TokenMaxLimit: &combined}}, configstoreTables.LimitScopeMCP),
		"Max Tokens alone counts model traffic only")
	// Model traffic names a model, so a narrower row is charged by it as well.
	assert.True(t, modelConfigAppliesTo(&configstoreTables.TableModelConfig{ModelName: "gpt-4o", Budgets: budgets(configstoreTables.LimitScopeModel)}, configstoreTables.LimitScopeModel))
	assert.False(t, modelConfigAppliesTo(&configstoreTables.TableModelConfig{ModelName: "*", Budgets: budgets(configstoreTables.LimitScopeMCP)}, configstoreTables.LimitScopeModel))
}

// TestFindExistingBudgetMatchesOnDurationAndScope pins that a budget without an ID is matched to an
// existing row only when both its reset period and its scope agree, so an MCP budget can never take
// over the model budget of the same period, and that a new budget inherits usage only from its own
// scope.
func TestFindExistingBudgetMatchesOnDurationAndScope(t *testing.T) {
	existing := []configstoreTables.TableBudget{
		{ID: "model-daily", MaxLimit: 10, ResetDuration: "1d", Scope: configstoreTables.LimitScopeModel, CurrentUsage: 7},
	}
	request := CreateBudgetRequest{MaxLimit: 4, ResetDuration: "1d", Scope: configstoreTables.LimitScopeMCP}
	byID, byDuration := buildBudgetLookup(existing, []CreateBudgetRequest{request})
	_, found, err := findExistingBudget(request, byID, byDuration)
	require.NoError(t, err)
	assert.False(t, found, "an mcp request must not match the model row of the same period")

	sameScope := CreateBudgetRequest{MaxLimit: 4, ResetDuration: "1d", Scope: configstoreTables.LimitScopeModel}
	byID, byDuration = buildBudgetLookup(existing, []CreateBudgetRequest{sameScope})
	matched, found, err := findExistingBudget(sameScope, byID, byDuration)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, "model-daily", matched.ID)

	weeklyMCP := newBudgetFromRequest(CreateBudgetRequest{MaxLimit: 20, ResetDuration: "1w", Scope: configstoreTables.LimitScopeMCP}, false)
	inheritUsageFromClosestShorterBudget(&weeklyMCP, existing, false)
	assert.Zero(t, weeklyMCP.CurrentUsage, "mcp budget must not inherit model usage")
	weeklyModel := newBudgetFromRequest(CreateBudgetRequest{MaxLimit: 20, ResetDuration: "1w", Scope: configstoreTables.LimitScopeModel}, false)
	inheritUsageFromClosestShorterBudget(&weeklyModel, existing, false)
	assert.Equal(t, 7.0, weeklyModel.CurrentUsage)
}

// requestLimitTestGovernanceManager reloads teams, customers and model configs from the store, so a
// handler answers with the holder as persisted.
type requestLimitTestGovernanceManager struct {
	pricingOverrideTestGovernanceManager
	store configstore.ConfigStore
	live  map[string]*configstoreTables.TableRateLimit // the governance store's live rows, by id
}

func (m requestLimitTestGovernanceManager) LoadRateLimit(_ context.Context, id string) *configstoreTables.TableRateLimit {
	return m.live[id]
}

func (m requestLimitTestGovernanceManager) ReloadTeam(ctx context.Context, id string, _ ...livestore.RefreshOption) (*configstoreTables.TableTeam, error) {
	return m.store.GetTeam(ctx, id)
}
func (m requestLimitTestGovernanceManager) ReloadCustomer(ctx context.Context, id string, _ ...livestore.RefreshOption) (*configstoreTables.TableCustomer, error) {
	return m.store.GetCustomer(ctx, id)
}
func (m requestLimitTestGovernanceManager) ReloadModelConfig(ctx context.Context, id string, _ ...livestore.RefreshOption) (*configstoreTables.TableModelConfig, error) {
	return m.store.GetModelConfigByID(ctx, id)
}
func (m requestLimitTestGovernanceManager) ModelConfigIndexKey(model string, provider *string) string {
	return governance.CanonicalModelConfigName(model, provider)
}

// requestLimitByKey indexes request limits by "<reset duration>|<scope>".
func requestLimitByKey(t *testing.T, rules []configstoreTables.TableRateLimit) map[string]configstoreTables.TableRateLimit {
	t.Helper()
	out := make(map[string]configstoreTables.TableRateLimit, len(rules))
	for _, rl := range rules {
		require.NotNil(t, rl.RequestResetDuration, "request limit %s has no reset duration", rl.ID)
		require.NotNil(t, rl.RequestMaxLimit, "request limit %s has no maximum", rl.ID)
		require.Nil(t, rl.TokenMaxLimit, "request limit %s carries a token limit", rl.ID)
		key := configstoreTables.LimitPeriodKey(*rl.RequestResetDuration, rl.Scope)
		require.NotContains(t, out, key, "two request limits share reset duration and scope %s", key)
		out[key] = rl
	}
	return out
}

// TestRequestLimitsReconcileLikeBudgets pins the reconcile every holder shares: a request matches an
// existing request limit by ID, else by reset period and scope, keeps its usage when it does, creates
// a new one owned by the holder when it does not, and an existing one nothing matches is deleted.
func TestRequestLimitsReconcileLikeBudgets(t *testing.T) {
	SetLogger(&mockLogger{})
	ctx := context.Background()
	store := setupPricingOverrideHandlerStore(t)
	handler := &GovernanceHandler{configStore: store, manager: requestLimitTestGovernanceManager{store: store}}

	create := newTestRequestCtx(`{"name":"team-rl","request_limits":[{"max_limit":100,"reset_duration":"1h"},{"max_limit":5,"reset_duration":"1h","scope":"mcp"}]}`)
	handler.createTeam(create)
	require.Equal(t, fasthttp.StatusOK, create.Response.StatusCode(), "resp=%s", create.Response.Body())
	var created struct {
		Team struct {
			ID string `json:"id"`
		} `json:"team"`
	}
	require.NoError(t, json.Unmarshal(create.Response.Body(), &created))
	teamID := created.Team.ID
	team, err := store.GetTeam(ctx, teamID)
	require.NoError(t, err)
	byKey := requestLimitByKey(t, team.RequestLimits)
	require.Len(t, byKey, 2)
	require.Contains(t, byKey, "1h|shared")
	require.Contains(t, byKey, "1h|mcp")
	shared, mcp := byKey["1h|shared"], byKey["1h|mcp"]
	require.NotNil(t, shared.TeamID)
	assert.Equal(t, teamID, *shared.TeamID)
	assert.Nil(t, team.RateLimitID, "request limits alone create no rate limit")
	require.NoError(t, store.DB().WithContext(ctx).Model(&configstoreTables.TableRateLimit{}).Where("id = ?", shared.ID).Updates(map[string]any{"token_current_usage": 0, "request_current_usage": 42}).Error)

	update := func(body string) {
		t.Helper()
		req := newTestRequestCtx(body)
		req.SetUserValue("team_id", teamID)
		handler.updateTeam(req)
		require.Equal(t, fasthttp.StatusOK, req.Response.StatusCode(), "body=%s resp=%s", body, req.Response.Body())
	}
	// Matched by ID onto another period: the row moves with its ID and usage, as the ID says.
	update(fmt.Sprintf(`{"request_limits":[{"id":%q,"max_limit":100,"reset_duration":"1d"},{"id":%q,"max_limit":5,"reset_duration":"1h","scope":"mcp"}]}`, shared.ID, mcp.ID))
	team, err = store.GetTeam(ctx, teamID)
	require.NoError(t, err)
	byKey = requestLimitByKey(t, team.RequestLimits)
	require.Contains(t, byKey, "1d|shared")
	assert.Equal(t, shared.ID, byKey["1d|shared"].ID, "an ID match follows the ID, not the period")
	assert.Equal(t, int64(42), byKey["1d|shared"].RequestCurrentUsage)

	// Matched by ID back onto 1h (and renamed to a new maximum), the mcp one dropped, a daily one added.
	update(fmt.Sprintf(`{"request_limits":[{"id":%q,"max_limit":200,"reset_duration":"1h"},{"max_limit":10,"reset_duration":"1d"}]}`, shared.ID))
	team, err = store.GetTeam(ctx, teamID)
	require.NoError(t, err)
	byKey = requestLimitByKey(t, team.RequestLimits)
	require.Len(t, byKey, 2)
	require.Contains(t, byKey, "1h|shared")
	require.Contains(t, byKey, "1d|shared")
	assert.Equal(t, shared.ID, byKey["1h|shared"].ID)
	assert.Equal(t, schemas.Ptr(int64(200)), byKey["1h|shared"].RequestMaxLimit)
	assert.Equal(t, int64(42), byKey["1h|shared"].RequestCurrentUsage, "a matched request limit keeps its usage")
	_, err = store.GetRateLimit(ctx, mcp.ID)
	assert.ErrorIs(t, err, configstore.ErrNotFound, "a request limit the update no longer names is deleted")
	daily := byKey["1d|shared"]

	// Matched by period without an ID; the daily one is dropped.
	update(`{"request_limits":[{"max_limit":300,"reset_duration":"1h"}]}`)
	team, err = store.GetTeam(ctx, teamID)
	require.NoError(t, err)
	require.Len(t, team.RequestLimits, 1)
	assert.Equal(t, shared.ID, team.RequestLimits[0].ID)
	assert.Equal(t, int64(300), *team.RequestLimits[0].RequestMaxLimit)
	assert.Equal(t, int64(42), team.RequestLimits[0].RequestCurrentUsage)
	_, err = store.GetRateLimit(ctx, daily.ID)
	assert.ErrorIs(t, err, configstore.ErrNotFound)

	// Omitted leaves them alone; [] removes them.
	update(`{"name":"team-rl-renamed"}`)
	team, err = store.GetTeam(ctx, teamID)
	require.NoError(t, err)
	require.Len(t, team.RequestLimits, 1)
	update(`{"request_limits":[]}`)
	team, err = store.GetTeam(ctx, teamID)
	require.NoError(t, err)
	assert.Empty(t, team.RequestLimits)

	// An ID belonging to another holder, a non-positive maximum, a bad period or scope, and two limits
	// on one reset period and scope (an omitted scope is shared) are refused; the create above shows one
	// period may repeat across scopes.
	for _, body := range []string{
		`{"request_limits":[{"id":"not-this-teams","max_limit":1,"reset_duration":"1h"}]}`,
		`{"request_limits":[{"max_limit":0,"reset_duration":"1h"}]}`,
		`{"request_limits":[{"max_limit":1,"reset_duration":"soon"}]}`,
		`{"request_limits":[{"max_limit":1,"reset_duration":"1h","scope":"tools"}]}`,
		`{"request_limits":[{"max_limit":5,"reset_duration":"1h"},{"max_limit":6,"reset_duration":"1h","scope":"shared"}]}`,
	} {
		req := newTestRequestCtx(body)
		req.SetUserValue("team_id", teamID)
		handler.updateTeam(req)
		assert.Equal(t, fasthttp.StatusBadRequest, req.Response.StatusCode(), "body=%s resp=%s", body, req.Response.Body())
	}

	// A request limit another team owns is refused by its ID, and stays that team's, unchanged.
	other := newTestRequestCtx(`{"name":"team-rl-other","request_limits":[{"max_limit":7,"reset_duration":"1h"}]}`)
	handler.createTeam(other)
	require.Equal(t, fasthttp.StatusOK, other.Response.StatusCode(), "resp=%s", other.Response.Body())
	var otherCreated struct {
		Team struct {
			ID string `json:"id"`
		} `json:"team"`
	}
	require.NoError(t, json.Unmarshal(other.Response.Body(), &otherCreated))
	otherTeam, err := store.GetTeam(ctx, otherCreated.Team.ID)
	require.NoError(t, err)
	require.Len(t, otherTeam.RequestLimits, 1)
	foreign := otherTeam.RequestLimits[0]
	req := newTestRequestCtx(fmt.Sprintf(`{"request_limits":[{"id":%q,"max_limit":1,"reset_duration":"1h"}]}`, foreign.ID))
	req.SetUserValue("team_id", teamID)
	handler.updateTeam(req)
	require.Equal(t, fasthttp.StatusBadRequest, req.Response.StatusCode(), "resp=%s", req.Response.Body())
	assert.Contains(t, string(req.Response.Body()), "does not belong to this entity")
	stored, err := store.GetRateLimit(ctx, foreign.ID)
	require.NoError(t, err)
	assert.Equal(t, schemas.Ptr(int64(7)), stored.RequestMaxLimit)
	require.NotNil(t, stored.TeamID)
	assert.Equal(t, otherCreated.Team.ID, *stored.TeamID)
}

// TestRequestLimitScopesFollowWhatReachesTheHolder pins the scope classes, the same as budgets: MCP
// tool executions name no provider or model, so "mcp" means something only where they can reach (a
// team, a customer, a holder-level model config), and every narrower holder takes "shared" or "model".
func TestRequestLimitScopesFollowWhatReachesTheHolder(t *testing.T) {
	SetLogger(&mockLogger{})
	ctx := context.Background()
	store := setupPricingOverrideHandlerStore(t)
	require.NoError(t, store.AddProvider(ctx, schemas.ModelProvider("openai"), configstore.ProviderConfig{}))
	handler := &GovernanceHandler{configStore: store, manager: requestLimitTestGovernanceManager{store: store}}

	cases := []struct {
		name   string
		call   func(*fasthttp.RequestCtx)
		body   string
		status int
	}{
		{"all-models model config takes model and mcp", handler.createModelConfig, `{"model_name":"*","request_limits":[{"max_limit":1,"reset_duration":"1h","scope":"model"},{"max_limit":1,"reset_duration":"1h","scope":"mcp"}]}`, fasthttp.StatusOK},
		{"model config refuses mcp", handler.createModelConfig, `{"model_name":"gpt-4o","request_limits":[{"max_limit":1,"reset_duration":"1h","scope":"mcp"}]}`, fasthttp.StatusBadRequest},
		{"provider tier refuses mcp", handler.createModelConfig, `{"model_name":"*","provider":"openai","request_limits":[{"max_limit":1,"reset_duration":"1h","scope":"mcp"}]}`, fasthttp.StatusBadRequest},
		{"provider tier takes model", handler.createModelConfig, `{"model_name":"*","provider":"anthropic","request_limits":[{"max_limit":1,"reset_duration":"1h","scope":"model"}]}`, fasthttp.StatusOK},
		{"specific model takes model", handler.createModelConfig, `{"model_name":"gpt-4o","request_limits":[{"max_limit":1,"reset_duration":"1h","scope":"model"}]}`, fasthttp.StatusOK},
		{"specific model and provider takes model", handler.createModelConfig, `{"model_name":"gpt-4o","provider":"openai","request_limits":[{"max_limit":1,"reset_duration":"1h","scope":"model"}]}`, fasthttp.StatusOK},
		{"specific model and provider refuses mcp", handler.createModelConfig, `{"model_name":"gpt-4o-mini","provider":"openai","request_limits":[{"max_limit":1,"reset_duration":"1h","scope":"mcp"}]}`, fasthttp.StatusBadRequest},
		{"specific model takes both", handler.createModelConfig, `{"model_name":"gpt-4o-mini","request_limits":[{"max_limit":1,"reset_duration":"1h"}]}`, fasthttp.StatusOK},
		{"provider governance refuses mcp", func(c *fasthttp.RequestCtx) {
			c.SetUserValue("provider_name", "openai")
			handler.updateProviderGovernance(c)
		}, `{"request_limits":[{"max_limit":1,"reset_duration":"1h","scope":"mcp"}]}`, fasthttp.StatusBadRequest},
		{"team takes mcp", handler.createTeam, `{"name":"scoped-team","request_limits":[{"max_limit":1,"reset_duration":"1h","scope":"mcp"}]}`, fasthttp.StatusOK},
	}
	for _, tc := range cases {
		req := newTestRequestCtx(tc.body)
		tc.call(req)
		assert.Equal(t, tc.status, req.Response.StatusCode(), "%s: resp=%s", tc.name, req.Response.Body())
	}

	// An omitted scope means shared.
	providerTier := newTestRequestCtx(`{"model_name":"*","provider":"openai","request_limits":[{"max_limit":3,"reset_duration":"1m"}]}`)
	handler.createModelConfig(providerTier)
	require.Equal(t, fasthttp.StatusOK, providerTier.Response.StatusCode(), "resp=%s", providerTier.Response.Body())
	var created struct {
		ModelConfig configstoreTables.TableModelConfig `json:"model_config"`
	}
	require.NoError(t, json.Unmarshal(providerTier.Response.Body(), &created))
	require.Len(t, created.ModelConfig.RequestLimits, 1, "the response carries the config's request limits")
	assert.Equal(t, configstoreTables.LimitScopeShared, created.ModelConfig.RequestLimits[0].Scope)

	// Provider governance takes the default scope, and reports its request limits.
	providerReq := newGovernanceProviderNameCtx("openai", `{"request_limits":[{"max_limit":9,"reset_duration":"1h"}]}`)
	handler.updateProviderGovernance(providerReq)
	require.Equal(t, fasthttp.StatusOK, providerReq.Response.StatusCode(), "resp=%s", providerReq.Response.Body())
	var provider struct {
		Provider ProviderGovernanceResponse `json:"provider"`
	}
	require.NoError(t, json.Unmarshal(providerReq.Response.Body(), &provider))
	require.Len(t, provider.Provider.RequestLimits, 1, "request limits alone are provider governance")
	assert.Equal(t, schemas.Ptr(int64(9)), provider.Provider.RequestLimits[0].RequestMaxLimit)

	// It takes a model rule too, stored with that scope.
	providerModel := newGovernanceProviderNameCtx("openai", `{"request_limits":[{"max_limit":7,"reset_duration":"1h","scope":"model"}]}`)
	handler.updateProviderGovernance(providerModel)
	require.Equal(t, fasthttp.StatusOK, providerModel.Response.StatusCode(), "resp=%s", providerModel.Response.Body())
	require.NoError(t, json.Unmarshal(providerModel.Response.Body(), &provider))
	require.Len(t, provider.Provider.RequestLimits, 1)
	assert.Equal(t, configstoreTables.LimitScopeModel, provider.Provider.RequestLimits[0].Scope)
}

// TestVirtualKeyRequestLimitsLiveOnItsHolderLevelConfig pins that a key's own request limits follow
// its budgets: every scope lives on the key's holder-level model config (all models, no provider),
// the row MCP tool executions read for the key, and is listed on the key; a legacy rate_limit sets
// them as it always set the key's request limit; a provider config refuses the mcp scope only.
func TestVirtualKeyRequestLimitsLiveOnItsHolderLevelConfig(t *testing.T) {
	SetLogger(&mockLogger{})
	ctx := context.Background()
	store := setupPricingOverrideHandlerStore(t)
	handler := &GovernanceHandler{configStore: store, manager: &budgetOverrideTestGovernanceManager{store: store}}

	create := newTestRequestCtx(`{"name":"vk-rl-holder","request_limits":[{"max_limit":100,"reset_duration":"1h"},{"max_limit":5,"reset_duration":"1h","scope":"mcp"}]}`)
	handler.createVirtualKey(create)
	require.Equal(t, fasthttp.StatusOK, create.Response.StatusCode(), "resp=%s", create.Response.Body())
	var created struct {
		VirtualKey struct {
			ID string `json:"id"`
		} `json:"virtual_key"`
	}
	require.NoError(t, json.Unmarshal(create.Response.Body(), &created))
	vkID := created.VirtualKey.ID

	configs, err := store.GetModelConfigsByScopeAndScopeIDs(ctx, configstoreTables.ModelConfigScopeVirtualKey, []string{vkID})
	require.NoError(t, err)
	require.Len(t, configs, 1, "a key's own limits are one row")
	assert.Equal(t, configstoreTables.ModelConfigAllModels, configs[0].ModelName)
	assert.Nil(t, configs[0].Provider)
	byKey := requestLimitByKey(t, configs[0].RequestLimits)
	require.Len(t, byKey, 2)
	require.Contains(t, byKey, "1h|mcp")
	require.Contains(t, byKey, "1h|shared")
	assert.Equal(t, schemas.Ptr(int64(5)), byKey["1h|mcp"].RequestMaxLimit)
	assert.Equal(t, schemas.Ptr(int64(100)), byKey["1h|shared"].RequestMaxLimit)

	get := newTestRequestCtx("")
	get.SetUserValue("vk_id", vkID)
	handler.getVirtualKey(get)
	require.Equal(t, fasthttp.StatusOK, get.Response.StatusCode(), "resp=%s", get.Response.Body())
	var fetched struct {
		VirtualKey configstoreTables.TableVirtualKey `json:"virtual_key"`
	}
	require.NoError(t, json.Unmarshal(get.Response.Body(), &fetched))
	assert.Len(t, requestLimitByKey(t, fetched.VirtualKey.RequestLimits), 2, "the key lists its request limits")

	// A legacy rate_limit is the key's full request-limit state, as it is for a team.
	legacy := newTestRequestCtx(`{"rate_limit":{"request_max_limit":50,"request_reset_duration":"1h"}}`)
	legacy.SetUserValue("vk_id", vkID)
	handler.updateVirtualKey(legacy)
	require.Equal(t, fasthttp.StatusOK, legacy.Response.StatusCode(), "resp=%s", legacy.Response.Body())
	holder, err := store.GetModelConfigByID(ctx, configs[0].ID)
	require.NoError(t, err)
	require.Len(t, holder.RequestLimits, 1)
	assert.Equal(t, int64(50), *holder.RequestLimits[0].RequestMaxLimit)
	assert.Equal(t, configstoreTables.LimitScopeShared, holder.RequestLimits[0].Scope)

	// A provider config is reached by model requests only, so it refuses the mcp scope and takes model.
	require.NoError(t, store.AddProvider(ctx, schemas.ModelProvider("openai"), configstore.ProviderConfig{}))
	scoped := newTestRequestCtx(`{"provider_configs":[{"provider":"openai","allowed_models":["*"],"request_limits":[{"max_limit":1,"reset_duration":"1h","scope":"mcp"}]}]}`)
	scoped.SetUserValue("vk_id", vkID)
	handler.updateVirtualKey(scoped)
	require.Equal(t, fasthttp.StatusBadRequest, scoped.Response.StatusCode(), "resp=%s", scoped.Response.Body())
	modelScoped := newTestRequestCtx(`{"provider_configs":[{"provider":"openai","allowed_models":["*"],"request_limits":[{"max_limit":1,"reset_duration":"1h","scope":"model"}]}]}`)
	modelScoped.SetUserValue("vk_id", vkID)
	handler.updateVirtualKey(modelScoped)
	require.Equal(t, fasthttp.StatusOK, modelScoped.Response.StatusCode(), "resp=%s", modelScoped.Response.Body())
	configs, err = store.GetModelConfigsByScopeAndScopeIDs(ctx, configstoreTables.ModelConfigScopeVirtualKey, []string{vkID})
	require.NoError(t, err)
	var providerRow *configstoreTables.TableModelConfig
	for i := range configs {
		if configs[i].Provider != nil && *configs[i].Provider == "openai" {
			providerRow = &configs[i]
		}
	}
	require.NotNil(t, providerRow, "the provider config's request limits live on its VK-scoped model config")
	require.Len(t, providerRow.RequestLimits, 1)
	assert.Equal(t, configstoreTables.LimitScopeModel, providerRow.RequestLimits[0].Scope)
}

// TestVirtualKeyModelRequestLimitsKeptWhenAnEditOmitsThem pins the update contract for a per-model
// entry under a provider config: an entry that sends neither request_limits nor rate_limit (a budget-only
// edit, as the dashboard sends it) leaves the model's request limits as they are, and [] removes them.
func TestVirtualKeyModelRequestLimitsKeptWhenAnEditOmitsThem(t *testing.T) {
	SetLogger(&mockLogger{})
	ctx := context.Background()
	store := setupPricingOverrideHandlerStore(t)
	handler := &GovernanceHandler{configStore: store, manager: &budgetOverrideTestGovernanceManager{store: store}}
	require.NoError(t, store.AddProvider(ctx, schemas.ModelProvider("openai"), configstore.ProviderConfig{}))

	create := newTestRequestCtx(`{"name":"vk-model-rl","provider_configs":[{"provider":"openai","allowed_models":["*"],"model_budgets":[{"model_name":"gpt-4o","budgets":[{"max_limit":10,"reset_duration":"1M"}],"request_limits":[{"max_limit":100,"reset_duration":"1h"}]}]}]}`)
	handler.createVirtualKey(create)
	require.Equal(t, fasthttp.StatusOK, create.Response.StatusCode(), "resp=%s", create.Response.Body())
	var created struct {
		VirtualKey struct {
			ID string `json:"id"`
		} `json:"virtual_key"`
	}
	require.NoError(t, json.Unmarshal(create.Response.Body(), &created))
	vkID := created.VirtualKey.ID
	vk, err := store.GetVirtualKey(ctx, vkID)
	require.NoError(t, err)
	require.Len(t, vk.ProviderConfigs, 1)
	providerConfigID := vk.ProviderConfigs[0].ID

	modelRow := func() *configstoreTables.TableModelConfig {
		t.Helper()
		configs, err := store.GetModelConfigsByScopeAndScopeIDs(ctx, configstoreTables.ModelConfigScopeVirtualKey, []string{vkID})
		require.NoError(t, err)
		for i := range configs {
			if configs[i].ModelName == "gpt-4o" && configs[i].Provider != nil && *configs[i].Provider == "openai" {
				return &configs[i]
			}
		}
		return nil
	}
	update := func(modelEntry string) {
		t.Helper()
		req := newTestRequestCtx(fmt.Sprintf(`{"provider_configs":[{"id":%d,"provider":"openai","allowed_models":["*"],"model_budgets":[%s]}]}`, providerConfigID, modelEntry))
		req.SetUserValue("vk_id", vkID)
		handler.updateVirtualKey(req)
		require.Equal(t, fasthttp.StatusOK, req.Response.StatusCode(), "resp=%s", req.Response.Body())
	}
	row := modelRow()
	require.NotNil(t, row)
	require.Len(t, row.RequestLimits, 1)

	update(`{"model_name":"gpt-4o","budgets":[{"max_limit":20,"reset_duration":"1M"}]}`)
	row = modelRow()
	require.NotNil(t, row)
	require.Len(t, row.RequestLimits, 1, "a budget-only edit removed the model's request limit")
	assert.Equal(t, schemas.Ptr(int64(100)), row.RequestLimits[0].RequestMaxLimit)

	update(`{"model_name":"gpt-4o","budgets":[{"max_limit":20,"reset_duration":"1M"}],"request_limits":[]}`)
	row = modelRow()
	require.NotNil(t, row)
	assert.Empty(t, row.RequestLimits, "[] removes the model's request limits")
}

// TestLegacyRateLimitRequestFieldsBecomeARequestLimit pins backward compatibility: a client sending
// rate_limit.request_* without request_limits gets one request limit of the default scope, rate_limit
// keeps only the token limit, and sending both forms is refused.
func TestLegacyRateLimitRequestFieldsBecomeARequestLimit(t *testing.T) {
	SetLogger(&mockLogger{})
	ctx := context.Background()
	store := setupPricingOverrideHandlerStore(t)
	handler := &GovernanceHandler{configStore: store, manager: requestLimitTestGovernanceManager{store: store}}

	create := newTestRequestCtx(`{"name":"legacy-team","rate_limit":{"token_max_limit":1000,"token_reset_duration":"1h","request_max_limit":10,"request_reset_duration":"1m"}}`)
	handler.createTeam(create)
	require.Equal(t, fasthttp.StatusOK, create.Response.StatusCode(), "resp=%s", create.Response.Body())
	var created struct {
		Team struct {
			ID string `json:"id"`
		} `json:"team"`
	}
	require.NoError(t, json.Unmarshal(create.Response.Body(), &created))
	teamID := created.Team.ID
	team, err := store.GetTeam(ctx, teamID)
	require.NoError(t, err)
	require.NotNil(t, team.RateLimit)
	assert.Equal(t, int64(1000), *team.RateLimit.TokenMaxLimit)
	assert.Nil(t, team.RateLimit.RequestMaxLimit, "rate_limit keeps only the token limit")
	require.Len(t, team.RequestLimits, 1)
	rule := team.RequestLimits[0]
	assert.Equal(t, int64(10), *rule.RequestMaxLimit)
	assert.Equal(t, "1m", *rule.RequestResetDuration)
	assert.Equal(t, configstoreTables.LimitScopeShared, rule.Scope)
	tokenRowID := *team.RateLimitID

	update := func(body string, status int) {
		t.Helper()
		req := newTestRequestCtx(body)
		req.SetUserValue("team_id", teamID)
		handler.updateTeam(req)
		require.Equal(t, status, req.Response.StatusCode(), "body=%s resp=%s", body, req.Response.Body())
	}
	// Both forms at once disagree, so neither is applied.
	update(`{"rate_limit":{"request_max_limit":20,"request_reset_duration":"1m"},"request_limits":[{"max_limit":30,"reset_duration":"1m"}]}`, fasthttp.StatusBadRequest)

	// Only request fields left: the token limit goes, and the request limit is updated in place.
	update(`{"rate_limit":{"request_max_limit":20,"request_reset_duration":"1m"}}`, fasthttp.StatusOK)
	team, err = store.GetTeam(ctx, teamID)
	require.NoError(t, err)
	assert.Nil(t, team.RateLimitID, "a rate limit with no token limit left is removed")
	_, err = store.GetRateLimit(ctx, tokenRowID)
	assert.ErrorIs(t, err, configstore.ErrNotFound)
	require.Len(t, team.RequestLimits, 1)
	assert.Equal(t, rule.ID, team.RequestLimits[0].ID)
	assert.Equal(t, int64(20), *team.RequestLimits[0].RequestMaxLimit)

	// A rate limit naming no maximum removed the whole limit, request limits included.
	update(`{"rate_limit":{}}`, fasthttp.StatusOK)
	team, err = store.GetTeam(ctx, teamID)
	require.NoError(t, err)
	assert.Empty(t, team.RequestLimits)

	// A rate_limit without request_limits is the old combined state: tokens alone remove request limits,
	// and only a body naming neither leaves them untouched.
	update(`{"request_limits":[{"max_limit":5,"reset_duration":"1h"}]}`, fasthttp.StatusOK)
	update(`{"name":"legacy-team-renamed"}`, fasthttp.StatusOK)
	team, err = store.GetTeam(ctx, teamID)
	require.NoError(t, err)
	require.Len(t, team.RequestLimits, 1, "a body naming neither rate_limit nor request_limits keeps them")
	update(`{"rate_limit":{"token_max_limit":500,"token_reset_duration":"1h"}}`, fasthttp.StatusOK)
	team, err = store.GetTeam(ctx, teamID)
	require.NoError(t, err)
	assert.Empty(t, team.RequestLimits, "a token-only rate_limit is the full legacy state, with no request limit")
	require.NotNil(t, team.RateLimit)
	assert.Equal(t, int64(500), *team.RateLimit.TokenMaxLimit)

	// The same split applies to model configs, the VK tiers and provider governance.
	mcHandler := &GovernanceHandler{configStore: store, manager: requestLimitTestGovernanceManager{store: store}}
	mcCreate := newTestRequestCtx(`{"model_name":"gpt-4o","rate_limit":{"request_max_limit":7,"request_reset_duration":"1h"}}`)
	mcHandler.createModelConfig(mcCreate)
	require.Equal(t, fasthttp.StatusOK, mcCreate.Response.StatusCode(), "resp=%s", mcCreate.Response.Body())
	var mc struct {
		ModelConfig configstoreTables.TableModelConfig `json:"model_config"`
	}
	require.NoError(t, json.Unmarshal(mcCreate.Response.Body(), &mc))
	assert.Nil(t, mc.ModelConfig.RateLimitID, "a request-only rate limit creates no rate limit row")
	require.Len(t, mc.ModelConfig.RequestLimits, 1)
	assert.Equal(t, int64(7), *mc.ModelConfig.RequestLimits[0].RequestMaxLimit)
}

// TestSplitRateLimitRequest pins how a rate_limit payload divides between its token limit and request limits.
func TestSplitRateLimitRequest(t *testing.T) {
	tokens, dur := int64(100), "1h"
	requests, reqDur := int64(5), "1m"
	cases := []struct {
		name          string
		rl            *UpdateRateLimitRequest
		requestLimits []RequestLimitRequest
		wantTokens    *UpdateRateLimitRequest
		wantLimits    []RequestLimitRequest
		wantErr       bool
	}{
		{name: "nothing sent", rl: nil, wantTokens: nil, wantLimits: nil},
		{name: "request_limits only", requestLimits: []RequestLimitRequest{{MaxLimit: 1, ResetDuration: "1h"}}, wantLimits: []RequestLimitRequest{{MaxLimit: 1, ResetDuration: "1h"}}},
		// A rate_limit without request_limits is the old combined state: naming no request fields removes them.
		{name: "tokens only remove request limits", rl: &UpdateRateLimitRequest{TokenMaxLimit: &tokens, TokenResetDuration: &dur}, wantTokens: &UpdateRateLimitRequest{TokenMaxLimit: &tokens, TokenResetDuration: &dur}, wantLimits: []RequestLimitRequest{}},
		{name: "tokens with request_limits leave them as sent", rl: &UpdateRateLimitRequest{TokenMaxLimit: &tokens, TokenResetDuration: &dur}, requestLimits: []RequestLimitRequest{{MaxLimit: 1, ResetDuration: "1h"}}, wantTokens: &UpdateRateLimitRequest{TokenMaxLimit: &tokens, TokenResetDuration: &dur}, wantLimits: []RequestLimitRequest{{MaxLimit: 1, ResetDuration: "1h"}}},
		{name: "legacy request fields", rl: &UpdateRateLimitRequest{TokenMaxLimit: &tokens, TokenResetDuration: &dur, RequestMaxLimit: &requests, RequestResetDuration: &reqDur}, wantTokens: &UpdateRateLimitRequest{TokenMaxLimit: &tokens, TokenResetDuration: &dur}, wantLimits: []RequestLimitRequest{{MaxLimit: 5, ResetDuration: "1m"}}},
		{name: "request fields only", rl: &UpdateRateLimitRequest{RequestMaxLimit: &requests, RequestResetDuration: &reqDur}, wantTokens: &UpdateRateLimitRequest{}, wantLimits: []RequestLimitRequest{{MaxLimit: 5, ResetDuration: "1m"}}},
		{name: "removal", rl: &UpdateRateLimitRequest{}, wantTokens: &UpdateRateLimitRequest{}, wantLimits: []RequestLimitRequest{}},
		// A window naming no maximum is no limit, as it was before request limits: both parts are removed.
		{name: "request duration without max", rl: &UpdateRateLimitRequest{RequestResetDuration: &reqDur}, wantTokens: &UpdateRateLimitRequest{}, wantLimits: []RequestLimitRequest{}},
		{name: "both forms", rl: &UpdateRateLimitRequest{RequestMaxLimit: &requests, RequestResetDuration: &reqDur}, requestLimits: []RequestLimitRequest{}, wantErr: true},
		// The window is filled from the holder's stored one when the request limits are reconciled.
		{name: "request max without duration", rl: &UpdateRateLimitRequest{RequestMaxLimit: &requests}, wantTokens: &UpdateRateLimitRequest{}, wantLimits: []RequestLimitRequest{{MaxLimit: 5, keepStoredWindow: true}}},
	}
	for _, tc := range cases {
		gotTokens, gotLimits, err := splitLegacyRateLimitRequest(tc.rl, tc.requestLimits)
		if tc.wantErr {
			assert.Error(t, err, tc.name)
			continue
		}
		require.NoError(t, err, tc.name)
		assert.Equal(t, tc.wantTokens, gotTokens, tc.name)
		assert.Equal(t, tc.wantLimits, gotLimits, tc.name)
	}
}

// TestSplitLegacyCreateRateLimitRequestNeedsAWindow: a create has no stored window for a request
// maximum sent without its reset duration to keep, so it is refused.
func TestSplitLegacyCreateRateLimitRequestNeedsAWindow(t *testing.T) {
	requests := int64(5)
	_, _, err := splitLegacyCreateRateLimitRequest(&CreateRateLimitRequest{RequestMaxLimit: &requests}, nil)
	require.ErrorIs(t, err, errLegacyRequestWindowRequired)
}

// TestVirtualKeyUpdateWithAnIDlessProviderConfigRemovesAnEmptiedTokenLimit: a provider config sent without
// an id is a full statement of that provider's limits, so an empty rate_limit removes the token limit
// the key's tier for the provider already holds, as it does on a provider config sent with its id.
func TestVirtualKeyUpdateWithAnIDlessProviderConfigRemovesAnEmptiedTokenLimit(t *testing.T) {
	SetLogger(&mockLogger{})
	store := setupPricingOverrideHandlerStore(t)
	handler := &GovernanceHandler{configStore: store, manager: &budgetOverrideTestGovernanceManager{store: store}}
	ctx := context.Background()
	require.NoError(t, store.AddProvider(ctx, schemas.OpenAI, configstore.ProviderConfig{}))

	create := newTestRequestCtx(`{"name":"idless-pc","provider_configs":[{"provider":"openai","allowed_models":["*"],"rate_limit":{"token_max_limit":500,"token_reset_duration":"1h"}}]}`)
	handler.createVirtualKey(create)
	require.Equal(t, fasthttp.StatusOK, create.Response.StatusCode(), "resp=%s", create.Response.Body())
	var created struct {
		VirtualKey struct {
			ID string `json:"id"`
		} `json:"virtual_key"`
	}
	require.NoError(t, json.Unmarshal(create.Response.Body(), &created))
	tokenLimitOf := func() *configstoreTables.TableRateLimit {
		t.Helper()
		configs, err := store.GetModelConfigs(ctx)
		require.NoError(t, err)
		for _, mc := range configs {
			if mc.Scope == configstoreTables.ModelConfigScopeVirtualKey && mc.ScopeID != nil && *mc.ScopeID == created.VirtualKey.ID && mc.Provider != nil && *mc.Provider == "openai" {
				return mc.RateLimit
			}
		}
		return nil // a tier left with nothing is removed, taking its token limit with it
	}
	require.NotNil(t, tokenLimitOf(), "the key's openai tier holds the token limit")

	update := newTestRequestCtx(`{"provider_configs":[{"provider":"openai","allowed_models":["*"],"rate_limit":{}}]}`)
	update.SetUserValue("vk_id", created.VirtualKey.ID)
	handler.updateVirtualKey(update)
	require.Equal(t, fasthttp.StatusOK, update.Response.StatusCode(), "resp=%s", update.Response.Body())
	assert.Nil(t, tokenLimitOf(), "an emptied rate_limit removed the tier's token limit")
}

// TestLegacyRequestMaximumKeepsTheStoredWindow: an update in the shape that predates request_limits
// may send a request maximum without its reset duration, and it keeps the window the holder already
// has, as it did before; a holder with no stored window, and a create, are refused as before.
func TestLegacyRequestMaximumKeepsTheStoredWindow(t *testing.T) {
	SetLogger(&mockLogger{})
	ctx := context.Background()
	store := setupPricingOverrideHandlerStore(t)
	handler := &GovernanceHandler{configStore: store, manager: requestLimitTestGovernanceManager{store: store}}
	window, requests, tokens := "1h", int64(10), int64(1000)
	updateTeam := func(t *testing.T, teamID, body string, status int) {
		t.Helper()
		req := newTestRequestCtx(body)
		req.SetUserValue("team_id", teamID)
		handler.updateTeam(req)
		require.Equal(t, status, req.Response.StatusCode(), "body=%s resp=%s", body, req.Response.Body())
	}
	requestLimitsOf := func(t *testing.T, teamID string) []configstoreTables.TableRateLimit {
		t.Helper()
		var rules []configstoreTables.TableRateLimit
		require.NoError(t, store.DB().Where("team_id = ?", teamID).Find(&rules).Error)
		return rules
	}

	t.Run("a request limit of the holder keeps its window", func(t *testing.T) {
		team := configstoreTables.TableTeam{ID: "team-window", Name: "team-window"}
		require.NoError(t, store.CreateTeam(ctx, &team))
		rule := configstoreTables.TableRateLimit{ID: "team-window-rule", RequestMaxLimit: &requests, RequestResetDuration: &window, Scope: configstoreTables.LimitScopeShared, TeamID: &team.ID}
		require.NoError(t, store.CreateRateLimit(ctx, &rule))
		updateTeam(t, team.ID, `{"rate_limit":{"request_max_limit":20}}`, fasthttp.StatusOK)
		rules := requestLimitsOf(t, team.ID)
		require.Len(t, rules, 1)
		assert.Equal(t, int64(20), *rules[0].RequestMaxLimit)
		assert.Equal(t, window, *rules[0].RequestResetDuration, "the stored window was not kept")
	})

	t.Run("a combined row the holder leaves gives its window", func(t *testing.T) {
		row := configstoreTables.TableRateLimit{ID: "team-combined", TokenMaxLimit: &tokens, TokenResetDuration: &window, RequestMaxLimit: &requests, RequestResetDuration: &window}
		require.NoError(t, store.CreateRateLimit(ctx, &row))
		team := configstoreTables.TableTeam{ID: "team-combined-holder", Name: "team-combined-holder", RateLimitID: &row.ID}
		require.NoError(t, store.CreateTeam(ctx, &team))
		updateTeam(t, team.ID, `{"rate_limit":{"token_max_limit":500,"request_max_limit":20}}`, fasthttp.StatusOK)
		rules := requestLimitsOf(t, team.ID)
		require.Len(t, rules, 1)
		assert.Equal(t, int64(20), *rules[0].RequestMaxLimit)
		assert.Equal(t, window, *rules[0].RequestResetDuration)
	})

	t.Run("a holder with no stored window is refused", func(t *testing.T) {
		team := configstoreTables.TableTeam{ID: "team-no-window", Name: "team-no-window"}
		require.NoError(t, store.CreateTeam(ctx, &team))
		updateTeam(t, team.ID, `{"rate_limit":{"request_max_limit":20}}`, fasthttp.StatusBadRequest)
	})

	t.Run("a create is refused", func(t *testing.T) {
		req := newTestRequestCtx(`{"name":"team-created","rate_limit":{"request_max_limit":20}}`)
		handler.createTeam(req)
		require.Equal(t, fasthttp.StatusBadRequest, req.Response.StatusCode(), "resp=%s", req.Response.Body())
	})
}

// sharedRowReloadManager records the rate limits a handler re-reads, and fails each re-read when fail is set.
type sharedRowReloadManager struct {
	requestLimitTestGovernanceManager
	reloaded *[]string
	fail     bool
	resets   *[]string // budgets reset in memory, when set
}

func (m sharedRowReloadManager) ResetBudgetUsageInMemory(_ context.Context, _ BudgetUsageResetOwner, ids []string) error {
	if m.resets != nil {
		*m.resets = append(*m.resets, ids...)
	}
	return nil
}

func (m sharedRowReloadManager) ReloadRateLimit(_ context.Context, id string, _ ...livestore.RefreshOption) error {
	*m.reloaded = append(*m.reloaded, id)
	if m.fail {
		return errors.New("store unavailable")
	}
	return nil
}

// TestHolderLeavingASharedRateLimitReloadsIt: a holder (a model config, a team) that moves off a combined
// rate limit another holder shares has the row re-read into memory, which drops it once the holder stops
// naming it; a re-read that fails answers 500, the change saved but not loaded. Either way the change is
// saved and the other holder still names the shared row.
func TestHolderLeavingASharedRateLimitReloadsIt(t *testing.T) {
	for _, holder := range []string{"model config", "team"} {
		for _, tc := range []struct {
			name   string
			fail   bool
			status int
		}{{"the row is re-read", false, fasthttp.StatusOK}, {"a failed re-read answers 500", true, fasthttp.StatusInternalServerError}} {
			t.Run(holder+": "+tc.name, func(t *testing.T) {
				SetLogger(&mockLogger{})
				ctx := context.Background()
				store := setupPricingOverrideHandlerStore(t)
				var reloaded []string
				var resets []string
				handler := &GovernanceHandler{configStore: store, manager: sharedRowReloadManager{requestLimitTestGovernanceManager{store: store}, &reloaded, tc.fail, &resets}}
				tokens, window, requests := int64(1000), "1h", int64(40)
				row := configstoreTables.TableRateLimit{ID: "shared-row", TokenMaxLimit: &tokens, TokenResetDuration: &window, RequestMaxLimit: &requests, RequestResetDuration: &window}
				require.NoError(t, store.CreateRateLimit(ctx, &row))
				require.NoError(t, store.CreateTeam(ctx, &configstoreTables.TableTeam{ID: "team-sharing", Name: "team-sharing", RateLimitID: &row.ID}))
				mc := configstoreTables.TableModelConfig{ID: "mc-sharing", ModelName: "gpt-4o", Scope: configstoreTables.ModelConfigScopeGlobal, RateLimitID: &row.ID}
				require.NoError(t, store.CreateModelConfig(ctx, &mc))
				budget := configstoreTables.TableBudget{ID: "holder-budget", MaxLimit: 10, ResetDuration: "1d", CurrentUsage: 4}
				if holder == "team" {
					budget.TeamID = schemas.Ptr("team-sharing")
				} else {
					budget.ModelConfigID = &mc.ID
				}
				require.NoError(t, store.CreateBudget(ctx, &budget))

				// The model config moves off the row and the team keeps it, or the other way round, and asks for a
				// budget usage reset.
				req := newTestRequestCtx(`{"request_limits":[{"max_limit":60,"reset_duration":"1h"}],"budgets":[{"id":"holder-budget","max_limit":10,"reset_duration":"1d"}],"reset_budget_usage":true}`)
				failure := "Model config updated in database but failed to reload in-memory state"
				if holder == "team" {
					req.SetUserValue("team_id", "team-sharing")
					handler.updateTeam(req)
					failure = "Team updated in database but failed to reload in-memory state"
				} else {
					req.SetUserValue("mc_id", mc.ID)
					handler.updateModelConfig(req)
				}
				require.Equal(t, tc.status, req.Response.StatusCode(), "resp=%s", req.Response.Body())
				assert.Equal(t, []string{row.ID}, reloaded, "the shared row was not re-read")
				assert.Equal(t, []string{budget.ID}, resets, "the budget usage reset runs whether or not the shared row's re-read failed")
				if tc.fail {
					assert.Contains(t, string(req.Response.Body()), failure)
				}

				var saved []configstoreTables.TableRateLimit
				var keptBy *string
				if holder == "team" {
					team, err := store.GetTeam(ctx, "team-sharing")
					require.NoError(t, err)
					saved = team.RequestLimits
					stayed, err := store.GetModelConfigByID(ctx, mc.ID)
					require.NoError(t, err)
					keptBy = stayed.RateLimitID
				} else {
					moved, err := store.GetModelConfigByID(ctx, mc.ID)
					require.NoError(t, err)
					saved = moved.RequestLimits
					team, err := store.GetTeam(ctx, "team-sharing")
					require.NoError(t, err)
					keptBy = team.RateLimitID
				}
				require.Len(t, saved, 1, "the change is saved")
				assert.Equal(t, schemas.Ptr(int64(60)), saved[0].RequestMaxLimit)
				require.NotNil(t, keptBy)
				assert.Equal(t, row.ID, *keptBy, "the other holder still names the shared row")
			})
		}
	}
}

// TestVirtualKeyLeavingSharedRateLimitsReloadsEach: a key whose tiers move off two combined rate limits
// other holders share has each row re-read, the second too when the first re-read fails, and answers
// the saved-but-not-applied 500 once.
func TestVirtualKeyLeavingSharedRateLimitsReloadsEach(t *testing.T) {
	SetLogger(&mockLogger{})
	ctx := context.Background()
	store := setupPricingOverrideHandlerStore(t)
	require.NoError(t, store.AddProvider(ctx, schemas.OpenAI, configstore.ProviderConfig{}))
	var reloaded []string
	handler := &GovernanceHandler{configStore: store, manager: sharedRowReloadManager{requestLimitTestGovernanceManager{store: store}, &reloaded, true, nil}}
	tokens := `{"token_max_limit":1000,"token_reset_duration":"1h"}`
	create := newTestRequestCtx(fmt.Sprintf(`{"name":"vk-sharing","rate_limit":%s,"provider_configs":[{"provider":"openai","allowed_models":["*"],"rate_limit":%s}]}`, tokens, tokens))
	handler.createVirtualKey(create)
	require.Equal(t, fasthttp.StatusOK, create.Response.StatusCode(), "resp=%s", create.Response.Body())
	keys, err := store.GetVirtualKeys(ctx)
	require.NoError(t, err)
	require.Len(t, keys, 1)
	vk := keys[0]
	vkID := vk.ID
	require.Len(t, vk.ProviderConfigs, 1)

	// Each tier's row carries a request limit, as an earlier release stored it, and a team shares it,
	// so moving the key to request limits leaves both rows to the teams.
	var shared []string
	for i, provider := range []*string{nil, schemas.Ptr("openai")} {
		tier := vkScopedConfig(t, store, vkID, provider, configstoreTables.ModelConfigAllModels)
		require.NotNil(t, tier.RateLimitID)
		shared = append(shared, *tier.RateLimitID)
		require.NoError(t, store.DB().WithContext(ctx).Model(&configstoreTables.TableRateLimit{}).Where("id = ?", *tier.RateLimitID).
			Updates(map[string]any{"request_max_limit": 40, "request_reset_duration": "1h"}).Error)
		team := configstoreTables.TableTeam{ID: fmt.Sprintf("team-%d", i), Name: fmt.Sprintf("team-%d", i), RateLimitID: tier.RateLimitID}
		require.NoError(t, store.CreateTeam(ctx, &team))
	}

	reloaded = nil
	update := newTestRequestCtx(fmt.Sprintf(`{"request_limits":[{"max_limit":60,"reset_duration":"1h"}],"provider_configs":[{"id":%d,"provider":"openai","allowed_models":["*"],"request_limits":[{"max_limit":60,"reset_duration":"1h"}]}]}`, vk.ProviderConfigs[0].ID))
	update.SetUserValue("vk_id", vkID)
	handler.updateVirtualKey(update)
	require.Equal(t, fasthttp.StatusInternalServerError, update.Response.StatusCode(), "resp=%s", update.Response.Body())
	assert.Contains(t, string(update.Response.Body()), "Virtual key updated in database but failed to reload in-memory state")
	assert.ElementsMatch(t, shared, reloaded, "every shared row is re-read, though each re-read fails")
}

// TestHolderLeavingASharedCombinedRowKeepsAnUncappedCopy: a holder moving off a combined row other
// holders share gets the same answer as a sole holder when its update names only a token reset
// duration: a route that keeps uncapped rows gives it an uncapped copy, another route none, and an
// update naming nothing removes it either way.
func TestHolderLeavingASharedCombinedRowKeepsAnUncappedCopy(t *testing.T) {
	SetLogger(&mockLogger{})
	ctx := context.Background()
	store := setupPricingOverrideHandlerStore(t)
	handler := &GovernanceHandler{configStore: store, manager: requestLimitTestGovernanceManager{store: store}}
	require.NoError(t, store.CreateRateLimit(ctx, &configstoreTables.TableRateLimit{ID: "rl-shared",
		TokenMaxLimit: schemas.Ptr(int64(1000)), TokenResetDuration: schemas.Ptr("1h"), RequestMaxLimit: schemas.Ptr(int64(40)), RequestResetDuration: schemas.Ptr("1h")}))
	for _, id := range []string{"team-a", "team-b"} {
		require.NoError(t, store.CreateTeam(ctx, &configstoreTables.TableTeam{ID: id, Name: id, RateLimitID: schemas.Ptr("rl-shared")}))
	}
	durationOnly := &UpdateRateLimitRequest{TokenResetDuration: schemas.Ptr("1h")}
	for _, tc := range []struct {
		name          string
		tokens        *UpdateRateLimitRequest
		keepsUncapped bool
		wantCopy      bool
	}{
		{"duration only, uncapped rows kept", durationOnly, true, true},
		{"duration only, uncapped rows dropped", durationOnly, false, false},
		{"removal", &UpdateRateLimitRequest{}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx := store.DB().Begin()
			defer tx.Rollback()
			update, err := handler.updateHolderRateLimit(ctx, tx, "rl-shared", tc.tokens, tc.keepsUncapped)
			require.NoError(t, err)
			assert.Equal(t, "rl-shared", update.sharedID, "the shared row stays for its other holders")
			if !tc.wantCopy {
				assert.Nil(t, update.rateLimit)
				return
			}
			require.NotNil(t, update.rateLimit)
			assert.NotEqual(t, "rl-shared", update.rateLimit.ID)
			assert.Nil(t, update.rateLimit.TokenMaxLimit)
			assert.Equal(t, "1h", *update.rateLimit.TokenResetDuration)
		})
	}
}

// TestCombinedRateLimitGivesWayToRequestLimits pins how a holder whose rate_limit_id row an earlier
// release left combined (token and request limit on one row) moves to request limits: a row only it
// names drops its request fields, a shared row stays as it is for its other holders while the edited
// holder moves to a token-only copy, and a new request limit of the row's period takes over its
// counter. The holder then reads back exactly its request limits, so a save never trips the
// duplicate check on a request limit the row still carries.
func TestCombinedRateLimitGivesWayToRequestLimits(t *testing.T) {
	SetLogger(&mockLogger{})
	ctx := context.Background()
	store := setupPricingOverrideHandlerStore(t)
	handler := &GovernanceHandler{configStore: store, manager: requestLimitTestGovernanceManager{store: store}}
	createdAt := time.Now().UTC().Add(-49*time.Hour - 17*time.Minute).Truncate(time.Second)
	combinedRow := func(t *testing.T, id string, requestUsage int64) configstoreTables.TableRateLimit {
		t.Helper()
		tokens, tokenDur, requests, requestDur := int64(1000), "1h", int64(40), "1h"
		rl := configstoreTables.TableRateLimit{ID: id, TokenMaxLimit: &tokens, TokenResetDuration: &tokenDur, RequestMaxLimit: &requests, RequestResetDuration: &requestDur, CreatedAt: createdAt}
		require.NoError(t, store.CreateRateLimit(ctx, &rl))
		require.NoError(t, store.DB().WithContext(ctx).Model(&configstoreTables.TableRateLimit{}).Where("id = ?", id).Updates(map[string]any{"token_current_usage": 300, "request_current_usage": requestUsage}).Error)
		return rl
	}
	updateTeam := func(t *testing.T, teamID, body string) {
		t.Helper()
		req := newTestRequestCtx(body)
		req.SetUserValue("team_id", teamID)
		handler.updateTeam(req)
		require.Equal(t, fasthttp.StatusOK, req.Response.StatusCode(), "body=%s resp=%s", body, req.Response.Body())
	}
	getTeam := func(t *testing.T, teamID string) configstoreTables.TableTeam {
		t.Helper()
		req := newTestRequestCtx("")
		req.SetUserValue("team_id", teamID)
		handler.getTeam(req)
		require.Equal(t, fasthttp.StatusOK, req.Response.StatusCode(), "resp=%s", req.Response.Body())
		var resp struct {
			Team configstoreTables.TableTeam `json:"team"`
		}
		require.NoError(t, json.Unmarshal(req.Response.Body(), &resp))
		return resp.Team
	}

	t.Run("a row only this holder names drops its request fields", func(t *testing.T) {
		row := combinedRow(t, "single-combined", 12)
		team := configstoreTables.TableTeam{ID: "team-single", Name: "team-single", RateLimitID: &row.ID}
		require.NoError(t, store.CreateTeam(ctx, &team))

		updateTeam(t, team.ID, `{"rate_limit":{"token_max_limit":2000,"token_reset_duration":"1h"},"request_limits":[{"max_limit":50,"reset_duration":"1h"}]}`)
		stored, err := store.GetRateLimit(ctx, row.ID)
		require.NoError(t, err)
		assert.Equal(t, int64(2000), *stored.TokenMaxLimit)
		assert.Nil(t, stored.RequestMaxLimit, "the combined row kept speaking for the team's requests")
		assert.Equal(t, int64(300), stored.TokenCurrentUsage, "the token counter is kept")

		got := getTeam(t, team.ID)
		require.NotNil(t, got.RateLimit)
		assert.Nil(t, got.RateLimit.RequestMaxLimit)
		require.Len(t, got.RequestLimits, 1, "the team reads back exactly its request limits")
		assert.Equal(t, int64(50), *got.RequestLimits[0].RequestMaxLimit)
		assert.Equal(t, int64(12), got.RequestLimits[0].RequestCurrentUsage, "the new request limit takes over the row's counter")
		assert.True(t, got.RequestLimits[0].CreatedAt.Equal(createdAt), "the new request limit keeps the row's reset-window anchor")

		// Saving the same state again is not a duplicate.
		updateTeam(t, team.ID, `{"rate_limit":{"token_max_limit":2000,"token_reset_duration":"1h"},"request_limits":[{"max_limit":50,"reset_duration":"1h"}]}`)
		assert.Len(t, getTeam(t, team.ID).RequestLimits, 1)
	})

	t.Run("the live counters win over the stored ones", func(t *testing.T) {
		row := combinedRow(t, "live-combined", 3)
		live := row
		live.TokenCurrentUsage, live.RequestCurrentUsage = 450, 17
		// The token window opened later in memory than in the store; the request window, earlier.
		live.TokenLastReset, live.RequestLastReset = row.TokenLastReset.Add(time.Minute), row.RequestLastReset.Add(-time.Minute)
		require.NoError(t, store.DB().WithContext(ctx).Model(&configstoreTables.TableRateLimit{}).Where("id = ?", row.ID).Update("request_usage_reset_epoch", 3).Error)
		live.RequestUsageResetEpoch = 7
		liveHandler := &GovernanceHandler{configStore: store, manager: requestLimitTestGovernanceManager{store: store, live: map[string]*configstoreTables.TableRateLimit{row.ID: &live}}}
		team := configstoreTables.TableTeam{ID: "team-live", Name: "team-live", RateLimitID: &row.ID}
		require.NoError(t, store.CreateTeam(ctx, &team))

		req := newTestRequestCtx(`{"request_limits":[{"max_limit":50,"reset_duration":"1h"}]}`)
		req.SetUserValue("team_id", team.ID)
		liveHandler.updateTeam(req)
		require.Equal(t, fasthttp.StatusOK, req.Response.StatusCode(), "resp=%s", req.Response.Body())
		stored, err := store.GetRateLimit(ctx, row.ID)
		require.NoError(t, err)
		assert.Equal(t, int64(450), stored.TokenCurrentUsage, "the row keeps the live token counter")
		assert.True(t, stored.TokenLastReset.Equal(live.TokenLastReset), "and the live token window's start")
		assert.True(t, stored.RequestLastReset.Equal(row.RequestLastReset), "a stored window start is never moved backward")
		got := getTeam(t, team.ID)
		require.Len(t, got.RequestLimits, 1)
		assert.Equal(t, int64(17), got.RequestLimits[0].RequestCurrentUsage, "the new request limit takes over the live request counter")
		assert.True(t, got.RequestLimits[0].RequestLastReset.Equal(live.RequestLastReset), "the new request limit takes over the live request window's start")
		assert.Equal(t, live.RequestUsageResetEpoch, got.RequestLimits[0].RequestUsageResetEpoch, "the new request limit takes over the live request window's reset epoch")
	})

	t.Run("a model config carries the row's counter too", func(t *testing.T) {
		row := combinedRow(t, "mc-combined", 5)
		mc := configstoreTables.TableModelConfig{ID: "mc-combined-holder", ModelName: "gpt-4o", Scope: configstoreTables.ModelConfigScopeGlobal, RateLimitID: &row.ID}
		require.NoError(t, store.CreateModelConfig(ctx, &mc))
		req := newTestRequestCtx(`{"request_limits":[{"max_limit":60,"reset_duration":"1h"}]}`)
		req.SetUserValue("mc_id", mc.ID)
		handler.updateModelConfig(req)
		require.Equal(t, fasthttp.StatusOK, req.Response.StatusCode(), "resp=%s", req.Response.Body())
		got, err := store.GetModelConfigByID(ctx, mc.ID)
		require.NoError(t, err)
		require.NotNil(t, got.RateLimit, "request_limits alone keep the token limit")
		assert.Equal(t, int64(1000), *got.RateLimit.TokenMaxLimit)
		assert.Nil(t, got.RateLimit.RequestMaxLimit)
		require.Len(t, got.RequestLimits, 1)
		assert.Equal(t, int64(5), got.RequestLimits[0].RequestCurrentUsage)
	})

	t.Run("a shared row is left for its other holders", func(t *testing.T) {
		row := combinedRow(t, "shared-combined", 9)
		team := configstoreTables.TableTeam{ID: "team-shared", Name: "team-shared", RateLimitID: &row.ID}
		require.NoError(t, store.CreateTeam(ctx, &team))
		customer := configstoreTables.TableCustomer{ID: "customer-shared", Name: "customer-shared", RateLimitID: &row.ID}
		require.NoError(t, store.CreateCustomer(ctx, &customer))

		updateTeam(t, team.ID, `{"rate_limit":{"token_max_limit":500,"token_reset_duration":"1h"},"request_limits":[{"max_limit":20,"reset_duration":"1h"}]}`)
		shared, err := store.GetRateLimit(ctx, row.ID)
		require.NoError(t, err)
		require.NotNil(t, shared.RequestMaxLimit, "the shared row lost its request limit")
		assert.Equal(t, int64(40), *shared.RequestMaxLimit)
		assert.Equal(t, int64(1000), *shared.TokenMaxLimit)
		assert.Equal(t, int64(9), shared.RequestCurrentUsage)
		other, err := store.GetCustomer(ctx, customer.ID)
		require.NoError(t, err)
		require.NotNil(t, other.RateLimitID)
		assert.Equal(t, row.ID, *other.RateLimitID, "the other holder still names the shared row")

		got := getTeam(t, team.ID)
		require.NotNil(t, got.RateLimitID)
		assert.NotEqual(t, row.ID, *got.RateLimitID, "the team moved to a copy")
		require.NotNil(t, got.RateLimit)
		assert.Equal(t, int64(500), *got.RateLimit.TokenMaxLimit)
		assert.Nil(t, got.RateLimit.RequestMaxLimit, "the copy carries the token limit only")
		assert.Equal(t, int64(300), got.RateLimit.TokenCurrentUsage, "the copy keeps the token counter")
		require.Len(t, got.RequestLimits, 1)
		assert.Equal(t, int64(9), got.RequestLimits[0].RequestCurrentUsage, "the new request limit takes over the row's counter")
	})

	t.Run("a row a table outside OSS names is shared too", func(t *testing.T) {
		row := combinedRow(t, "other-combined", 4)
		team := configstoreTables.TableTeam{ID: "team-other", Name: "team-other", RateLimitID: &row.ID}
		require.NoError(t, store.CreateTeam(ctx, &team))
		require.NoError(t, store.DB().Exec(`CREATE TABLE other_holders (id VARCHAR(255) PRIMARY KEY, rate_limit_id VARCHAR(255) REFERENCES governance_rate_limits(id))`).Error)
		require.NoError(t, store.DB().Exec(`INSERT INTO other_holders (id, rate_limit_id) VALUES (?, ?)`, "other-1", row.ID).Error)

		updateTeam(t, team.ID, `{"rate_limit":{"token_max_limit":500,"token_reset_duration":"1h"},"request_limits":[{"max_limit":20,"reset_duration":"1h"}]}`)
		shared, err := store.GetRateLimit(ctx, row.ID)
		require.NoError(t, err)
		require.NotNil(t, shared.RequestMaxLimit, "the row the other table names lost its request limit")
		assert.Equal(t, int64(40), *shared.RequestMaxLimit)
		assert.Equal(t, int64(1000), *shared.TokenMaxLimit)

		got := getTeam(t, team.ID)
		require.NotNil(t, got.RateLimitID)
		assert.NotEqual(t, row.ID, *got.RateLimitID, "the team moved to a token-only copy")
		require.NotNil(t, got.RateLimit)
		assert.Equal(t, int64(500), *got.RateLimit.TokenMaxLimit)
		assert.Nil(t, got.RateLimit.RequestMaxLimit)
		assert.True(t, got.RateLimit.CreatedAt.Equal(shared.CreatedAt), "the token-only copy keeps the row's reset-window anchor")
		require.Len(t, got.RequestLimits, 1)
		assert.Equal(t, int64(4), got.RequestLimits[0].RequestCurrentUsage, "the new request limit takes over the row's counter")
	})
}
