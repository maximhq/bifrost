package handlers

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/plugins/governance"
	"github.com/valyala/fasthttp"
)

const redactTestValue = "sk-bf-redact-values-test-1234"
const redactTestMasked = "sk-b************************1234"

func newRedactTestCtx(uri string) *fasthttp.RequestCtx {
	ctx := newTestRequestCtx("")
	ctx.Request.Header.SetMethod("GET")
	ctx.Request.SetRequestURI(uri)
	return ctx
}

func decodeVKListValues(t *testing.T, ctx *fasthttp.RequestCtx) []string {
	t.Helper()
	if ctx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("status=%d body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
	var resp struct {
		VirtualKeys []struct {
			Value string `json:"value"`
		} `json:"virtual_keys"`
	}
	if err := json.Unmarshal(ctx.Response.Body(), &resp); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	values := make([]string, len(resp.VirtualKeys))
	for i, vk := range resp.VirtualKeys {
		values[i] = vk.Value
	}
	return values
}

func decodeVKGetValue(t *testing.T, ctx *fasthttp.RequestCtx) string {
	t.Helper()
	if ctx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("status=%d body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
	var resp struct {
		VirtualKey struct {
			Value string `json:"value"`
		} `json:"virtual_key"`
	}
	if err := json.Unmarshal(ctx.Response.Body(), &resp); err != nil {
		t.Fatalf("decode get: %v", err)
	}
	return resp.VirtualKey.Value
}

// TestVirtualKeyRedactValues_Database covers redact_values on the plain list, the paginated list and the single get.
func TestVirtualKeyRedactValues_Database(t *testing.T) {
	SetLogger(&mockLogger{})
	store := setupPricingOverrideHandlerStore(t)
	handler := &GovernanceHandler{configStore: store, manager: &budgetOverrideTestGovernanceManager{store: store}}
	handler := &GovernanceHandler{configStore: store, governanceManager: &budgetOverrideTestGovernanceManager{store: store}}
	active := true
	if err := store.CreateVirtualKey(context.Background(), &configstoreTables.TableVirtualKey{
		ID: "vk-redact", Name: "redact", Value: *schemas.NewSecretVar(redactTestValue), IsActive: &active,
	}); err != nil {
		t.Fatalf("create virtual key: %v", err)
	}

	for _, tc := range []struct{ uri, want string }{
		{"/api/governance/virtual-keys", redactTestValue},
		{"/api/governance/virtual-keys?redact_values=true", redactTestMasked},
		{"/api/governance/virtual-keys?limit=10&redact_values=true", redactTestMasked},
		{"/api/governance/virtual-keys?redact_values=false", redactTestValue},
	} {
		ctx := newRedactTestCtx(tc.uri)
		handler.getVirtualKeys(ctx)
		if got := decodeVKListValues(t, ctx); len(got) != 1 || got[0] != tc.want {
			t.Fatalf("%s: values=%v, want [%s]", tc.uri, got, tc.want)
		}
	}

	for _, tc := range []struct{ uri, want string }{
		{"/api/governance/virtual-keys/vk-redact", redactTestValue},
		{"/api/governance/virtual-keys/vk-redact?redact_values=true", redactTestMasked},
	} {
		ctx := newRedactTestCtx(tc.uri)
		ctx.SetUserValue("vk_id", "vk-redact")
		handler.getVirtualKey(ctx)
		if got := decodeVKGetValue(t, ctx); got != tc.want {
			t.Fatalf("%s: value=%q, want %q", tc.uri, got, tc.want)
		}
	}
}

// TestVirtualKeyRedactValues_FromMemoryLeavesCacheIntact checks the in-memory paths mask a copy, never the cached key.
func TestVirtualKeyRedactValues_FromMemoryLeavesCacheIntact(t *testing.T) {
	SetLogger(&mockLogger{})
	cached := &configstoreTables.TableVirtualKey{ID: "vk-redact", Name: "redact", Value: *schemas.NewSecretVar(redactTestValue)}
	manager := &mockGovernanceManagerForVK{data: &governance.GovernanceData{
		VirtualKeys: map[string]*configstoreTables.TableVirtualKey{"vk-redact": cached},
	}}
	h := &GovernanceHandler{configStore: &mockConfigStoreForVK{}, manager: manager}
	h := &GovernanceHandler{configStore: &mockConfigStoreForVK{}, governanceManager: manager}

	listCtx := newRedactTestCtx("/api/governance/virtual-keys?from_memory=true&redact_values=true")
	h.getVirtualKeys(listCtx)
	if got := decodeVKListValues(t, listCtx); len(got) != 1 || got[0] != redactTestMasked {
		t.Fatalf("list values=%v, want [%s]", got, redactTestMasked)
	}

	getCtx := newRedactTestCtx("/api/governance/virtual-keys/vk-redact?from_memory=true&redact_values=true")
	getCtx.SetUserValue("vk_id", "vk-redact")
	h.getVirtualKey(getCtx)
	if got := decodeVKGetValue(t, getCtx); got != redactTestMasked {
		t.Fatalf("get value=%q, want %q", got, redactTestMasked)
	}

	if cached.Value.GetValue() != redactTestValue {
		t.Fatalf("cached key was mutated: %q", cached.Value.GetValue())
	}
}
