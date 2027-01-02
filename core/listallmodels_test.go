package bifrost

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
)

// openAIStyleModelsHandler serves a minimal OpenAI-format GET /v1/models
// response listing the given model IDs.
func openAIStyleModelsHandler(ids ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		body := `{"object":"list","data":[`
		for i, id := range ids {
			if i > 0 {
				body += ","
			}
			body += `{"id":"` + id + `","object":"model","created":1700000000,"owned_by":"test"}`
		}
		body += `]}`
		_, _ = w.Write([]byte(body))
	}
}

// wildcardKey returns a key whose allowlist admits every model, so the
// filtered list-models path doesn't early-exit to an empty list.
func wildcardKey(provider schemas.ModelProvider) []schemas.Key {
	return []schemas.Key{{
		ID:     "test-key-" + string(provider),
		Value:  *schemas.NewSecretVar("sk-test-" + string(provider)),
		Models: schemas.WhiteList{"*"},
		Weight: 100,
	}}
}

// tuneProviderForTest shrinks the provider's HTTP budget so an abandoned
// in-flight call to a hanging test server releases its worker (and Shutdown)
// quickly, and disables retries for deterministic single-attempt behavior.
func tuneProviderForTest(t *testing.T, account *MockAccount, provider schemas.ModelProvider) {
	t.Helper()
	cfg, ok := account.configs[provider]
	if !ok {
		t.Fatalf("provider %s not configured on mock account", provider)
	}
	cfg.NetworkConfig.DefaultRequestTimeoutInSeconds = 2
	cfg.NetworkConfig.MaxRetries = 0
}

func newListModelsTestClient(t *testing.T, account *MockAccount, catalog schemas.ModelInfoProvider) *Bifrost {
	t.Helper()
	client, initErr := Init(context.Background(), schemas.BifrostConfig{
		Account:      account,
		Logger:       NewNoOpLogger(),
		ModelCatalog: catalog,
	})
	if initErr != nil {
		t.Fatalf("Init failed: %v", initErr)
	}
	t.Cleanup(client.Shutdown)
	return client
}

func modelIDs(resp *schemas.BifrostListModelsResponse) []string {
	if resp == nil {
		return nil
	}
	ids := make([]string, 0, len(resp.Data))
	for _, m := range resp.Data {
		ids = append(ids, m.ID)
	}
	return ids
}

func containsModelID(resp *schemas.BifrostListModelsResponse, id string) bool {
	if resp == nil {
		return false
	}
	for _, m := range resp.Data {
		if m.ID == id {
			return true
		}
	}
	return false
}

// A single unreachable provider must not block the aggregate list: the healthy
// provider's models should come back well under the unreachable provider's
// HTTP timeout (issue #6612: the fan-out previously ran with no deadline, so
// GET /v1/models hung for the full shared request timeout on every call).
func TestListAllModelsUnreachableProviderDoesNotBlockAggregate(t *testing.T) {
	healthySrv := httptest.NewServer(openAIStyleModelsHandler("gpt-4o"))
	t.Cleanup(healthySrv.Close)

	hang := make(chan struct{})
	hangingSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-hang
	}))
	// Release the hanging handler before closing the server so Close doesn't
	// wait on it. Registered before the client so Shutdown (registered later,
	// run earlier) still exercises the abandoned-call path first.
	t.Cleanup(func() {
		close(hang)
		hangingSrv.Close()
	})

	account := NewMockAccount()
	account.AddProviderWithBaseURL(schemas.OpenAI, 1, 10, healthySrv.URL)
	account.AddProviderWithBaseURL(schemas.Groq, 1, 10, hangingSrv.URL)
	account.SetKeysForProvider(schemas.OpenAI, wildcardKey(schemas.OpenAI))
	account.SetKeysForProvider(schemas.Groq, wildcardKey(schemas.Groq))
	tuneProviderForTest(t, account, schemas.OpenAI)
	tuneProviderForTest(t, account, schemas.Groq)

	// Shrink the per-provider poll deadline so the green path is fast; the
	// red path (no deadline honored) is still bounded by the 2s HTTP budget
	// above, which comfortably exceeds the assertion below.
	oldTimeout := listAllModelsProviderTimeout
	listAllModelsProviderTimeout = 400 * time.Millisecond
	t.Cleanup(func() { listAllModelsProviderTimeout = oldTimeout })

	client := newListModelsTestClient(t, account, nil)

	// No caller deadline, mirroring the HTTP handler: the aggregate itself
	// must bound the unreachable provider's poll.
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	defer ctx.Cancel()

	start := time.Now()
	resp, bfErr := client.ListAllModels(ctx, &schemas.BifrostListModelsRequest{})
	elapsed := time.Since(start)

	if bfErr != nil {
		t.Fatalf("ListAllModels returned error: %s", bfErr.GetErrorString())
	}
	if elapsed >= 1500*time.Millisecond {
		t.Fatalf("aggregate blocked for %v by the unreachable provider; want well under its 2s HTTP timeout", elapsed)
	}
	if !containsModelID(resp, "openai/gpt-4o") {
		t.Fatalf("healthy provider's models missing from aggregate; got %v", modelIDs(resp))
	}
}

// A provider whose catalog spans several internal pages must contribute every
// page to the aggregate even when the pages together take longer than the
// per-provider poll deadline (issue #8759: the deadline covered the whole page
// walk, so a later page timed out and the aggregate silently kept only the
// first 1,000 models while the provider-scoped listing returned all of them).
func TestListAllModelsIncludesEveryPageOfASlowLargeProvider(t *testing.T) {
	const totalModels = 2*schemas.DefaultPageSize + 500
	ids := make([]string, totalModels)
	for i := range ids {
		ids[i] = fmt.Sprintf("model-%05d", i)
	}
	listing := openAIStyleModelsHandler(ids...)
	// Each page re-fetches the upstream catalog; every fetch alone fits the
	// deadline below, but two of them back to back do not.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond)
		listing(w, r)
	}))
	t.Cleanup(srv.Close)

	account := NewMockAccount()
	account.AddProviderWithBaseURL(schemas.OpenAI, 1, 10, srv.URL)
	account.SetKeysForProvider(schemas.OpenAI, wildcardKey(schemas.OpenAI))
	tuneProviderForTest(t, account, schemas.OpenAI)

	oldTimeout := listAllModelsProviderTimeout
	listAllModelsProviderTimeout = 500 * time.Millisecond
	t.Cleanup(func() { listAllModelsProviderTimeout = oldTimeout })

	client := newListModelsTestClient(t, account, nil)

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	defer ctx.Cancel()

	resp, bfErr := client.ListAllModels(ctx, &schemas.BifrostListModelsRequest{})
	if bfErr != nil {
		t.Fatalf("ListAllModels returned error: %s", bfErr.GetErrorString())
	}
	if resp.NextPageToken != "" {
		t.Fatalf("unpaged aggregate returned next_page_token %q; want every row in one response", resp.NextPageToken)
	}
	if got := len(resp.Data); got != totalModels {
		t.Fatalf("aggregate returned %d of the provider's %d models with no continuation token", got, totalModels)
	}
	if last := "openai/" + ids[totalModels-1]; !containsModelID(resp, last) {
		t.Fatalf("aggregate is missing the provider's last page (no %s)", last)
	}
}

// The default per-page deadline must fit a slow but healthy page. A live HuggingFace page takes
// 3.5-4.8s on its own, so under a 5s default the aggregate dropped it (and Azure, Bedrock or
// OpenRouter at random) while the provider-scoped listing returned every model.
func TestListAllModelsDefaultDeadlineFitsASlowPage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(6 * time.Second)
		openAIStyleModelsHandler("slow-model")(w, r)
	}))
	t.Cleanup(srv.Close)

	account := NewMockAccount()
	account.AddProviderWithBaseURL(schemas.OpenAI, 1, 10, srv.URL)
	account.SetKeysForProvider(schemas.OpenAI, wildcardKey(schemas.OpenAI))
	tuneProviderForTest(t, account, schemas.OpenAI)
	account.configs[schemas.OpenAI].NetworkConfig.DefaultRequestTimeoutInSeconds = 30

	client := newListModelsTestClient(t, account, nil)

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	defer ctx.Cancel()

	resp, bfErr := client.ListAllModels(ctx, &schemas.BifrostListModelsRequest{})
	if bfErr != nil {
		t.Fatalf("ListAllModels returned error: %s", bfErr.GetErrorString())
	}
	if !containsModelID(resp, "openai/slow-model") {
		t.Fatalf("a 6s page was dropped under the default per-page deadline %v; got %v", listAllModelsProviderTimeout, modelIDs(resp))
	}
}

// A direct key is the caller's own credential for one provider. Listing every provider would send it
// to each of them, so the aggregate refuses a request carrying one before any provider is asked,
// while a listing that names its provider still uses the key there, and only there.
func TestListAllModelsRefusesADirectKey(t *testing.T) {
	const directKey = "sk-caller-direct-key"
	var openAIAuth, groqAuth []string
	recording := func(seen *[]string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			*seen = append(*seen, r.Header.Get("Authorization"))
			openAIStyleModelsHandler("model-a")(w, r)
		}
	}
	openAISrv := httptest.NewServer(recording(&openAIAuth))
	t.Cleanup(openAISrv.Close)
	groqSrv := httptest.NewServer(recording(&groqAuth))
	t.Cleanup(groqSrv.Close)

	account := NewMockAccount()
	account.AddProviderWithBaseURL(schemas.OpenAI, 1, 10, openAISrv.URL)
	account.AddProviderWithBaseURL(schemas.Groq, 1, 10, groqSrv.URL)
	account.SetKeysForProvider(schemas.OpenAI, wildcardKey(schemas.OpenAI))
	account.SetKeysForProvider(schemas.Groq, wildcardKey(schemas.Groq))
	tuneProviderForTest(t, account, schemas.OpenAI)
	tuneProviderForTest(t, account, schemas.Groq)
	client := newListModelsTestClient(t, account, nil)

	withDirectKey := func() *schemas.BifrostContext {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyDirectKey, schemas.Key{ID: "header-provided", Name: "header-provided", Value: *schemas.NewSecretVar(directKey), Weight: 1})
		return ctx
	}

	ctx := withDirectKey()
	defer ctx.Cancel()
	resp, bfErr := client.ListAllModels(ctx, &schemas.BifrostListModelsRequest{})
	if bfErr == nil {
		t.Fatalf("ListAllModels with a direct key returned %v; want a refusal naming the provider requirement (openai saw %v, groq saw %v)", modelIDs(resp), openAIAuth, groqAuth)
	}
	if bfErr.StatusCode == nil || *bfErr.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %v, want 400: %s", bfErr.StatusCode, bfErr.GetErrorString())
	}
	if len(openAIAuth) != 0 || len(groqAuth) != 0 {
		t.Fatalf("the direct key was sent to providers the caller never named: openai=%v groq=%v", openAIAuth, groqAuth)
	}

	named := withDirectKey()
	defer named.Cancel()
	if _, bfErr := client.ListModelsRequest(named, &schemas.BifrostListModelsRequest{Provider: schemas.OpenAI}); bfErr != nil {
		t.Fatalf("listing a named provider with a direct key failed: %s", bfErr.GetErrorString())
	}
	if len(openAIAuth) != 1 || openAIAuth[0] != "Bearer "+directKey {
		t.Fatalf("openai saw %v; want the direct key once", openAIAuth)
	}
	if len(groqAuth) != 0 {
		t.Fatalf("groq saw %v; a named listing must not reach another provider", groqAuth)
	}
}

// staticListerCatalog is a schemas.ModelInfoProvider that also implements the
// optional per-provider model listing the aggregate falls back on, mimicking
// the framework's ModelCatalog.
type staticListerCatalog struct {
	modelsByProvider map[schemas.ModelProvider][]string
}

func (c *staticListerCatalog) GetModelInfo(provider schemas.ModelProvider, model string) *schemas.Model {
	return nil
}

func (c *staticListerCatalog) CalculateRequestCost(ctx *schemas.BifrostContext, resp *schemas.BifrostResponse) float64 {
	return 0
}

func (c *staticListerCatalog) CalculateRequestCostBreakdown(ctx *schemas.BifrostContext, resp *schemas.BifrostResponse) *schemas.BifrostCost {
	return nil
}

func (c *staticListerCatalog) GetModelsForProvider(provider schemas.ModelProvider) []string {
	return c.modelsByProvider[provider]
}

func (c *staticListerCatalog) GetUnfilteredModelsForProvider(provider schemas.ModelProvider) []string {
	return c.modelsByProvider[provider]
}

// When a provider's live poll fails and a model catalog is configured, the
// aggregate should serve that provider's last-known models instead of
// dropping the provider from the response.
func TestListAllModelsServesLastKnownModelsWhenPollFails(t *testing.T) {
	healthySrv := httptest.NewServer(openAIStyleModelsHandler("gpt-4o"))
	t.Cleanup(healthySrv.Close)

	account := NewMockAccount()
	account.AddProviderWithBaseURL(schemas.OpenAI, 1, 10, healthySrv.URL)
	// Nothing listens here: the poll fails fast with connection refused.
	account.AddProviderWithBaseURL(schemas.Groq, 1, 10, "http://127.0.0.1:1")
	account.SetKeysForProvider(schemas.OpenAI, wildcardKey(schemas.OpenAI))
	account.SetKeysForProvider(schemas.Groq, wildcardKey(schemas.Groq))
	tuneProviderForTest(t, account, schemas.OpenAI)
	tuneProviderForTest(t, account, schemas.Groq)

	catalog := &staticListerCatalog{modelsByProvider: map[schemas.ModelProvider][]string{
		schemas.Groq: {"llama-3.3-70b-versatile"},
	}}
	client := newListModelsTestClient(t, account, catalog)

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	defer ctx.Cancel()

	resp, bfErr := client.ListAllModels(ctx, &schemas.BifrostListModelsRequest{})
	if bfErr != nil {
		t.Fatalf("ListAllModels returned error: %s", bfErr.GetErrorString())
	}
	if !containsModelID(resp, "openai/gpt-4o") {
		t.Fatalf("healthy provider's models missing from aggregate; got %v", modelIDs(resp))
	}
	if !containsModelID(resp, "groq/llama-3.3-70b-versatile") {
		t.Fatalf("last-known models for the failed provider missing from aggregate; got %v", modelIDs(resp))
	}
}

// With no catalog to fall back on, an aggregate where every poll failed must
// keep returning the first error rather than an empty success.
func TestListAllModelsAllPollsFailWithoutCatalogReturnsError(t *testing.T) {
	account := NewMockAccount()
	account.AddProviderWithBaseURL(schemas.Groq, 1, 10, "http://127.0.0.1:1")
	account.SetKeysForProvider(schemas.Groq, wildcardKey(schemas.Groq))
	tuneProviderForTest(t, account, schemas.Groq)

	client := newListModelsTestClient(t, account, nil)

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	defer ctx.Cancel()

	resp, bfErr := client.ListAllModels(ctx, &schemas.BifrostListModelsRequest{})
	if bfErr == nil {
		t.Fatalf("expected an error when every provider poll fails with no catalog fallback; got %v", modelIDs(resp))
	}
}

// modelDenyPlugin drops every listed model whose bare name is in deny, in
// PostLLMHook, the way the governance plugin narrows a listing to what a
// virtual key may see.
type modelDenyPlugin struct {
	deny map[string]bool
}

func (p *modelDenyPlugin) GetName() string { return "model-deny" }
func (p *modelDenyPlugin) Cleanup() error  { return nil }
func (p *modelDenyPlugin) PreRequestHook(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) error {
	return nil
}
func (p *modelDenyPlugin) PreLLMHook(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) (*schemas.BifrostRequest, *schemas.LLMPluginShortCircuit, error) {
	return req, nil, nil
}
func (p *modelDenyPlugin) PostLLMHook(ctx *schemas.BifrostContext, resp *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError, error) {
	if resp == nil || resp.ListModelsResponse == nil {
		return resp, bifrostErr, nil
	}
	kept := make([]schemas.Model, 0, len(resp.ListModelsResponse.Data))
	for _, m := range resp.ListModelsResponse.Data {
		if _, name := schemas.ParseModelString(m.ID, ""); !p.deny[name] {
			kept = append(kept, m)
		}
	}
	resp.ListModelsResponse.Data = kept
	return resp, bifrostErr, nil
}

// The last-known models served for a failed poll must pass through the plugin
// post-hooks like a live listing does; otherwise a virtual key's model
// allow/block lists are skipped whenever its provider is unreachable.
func TestListAllModelsLastKnownModelsPassThroughPostHooks(t *testing.T) {
	account := NewMockAccount()
	// Nothing listens here: the poll fails fast with connection refused.
	account.AddProviderWithBaseURL(schemas.Groq, 1, 10, "http://127.0.0.1:1")
	account.SetKeysForProvider(schemas.Groq, wildcardKey(schemas.Groq))
	tuneProviderForTest(t, account, schemas.Groq)

	catalog := &staticListerCatalog{modelsByProvider: map[schemas.ModelProvider][]string{
		schemas.Groq: {"llama-3.3-70b-versatile", "llama-guard-4"},
	}}
	client, initErr := Init(context.Background(), schemas.BifrostConfig{
		Account:      account,
		Logger:       NewNoOpLogger(),
		ModelCatalog: catalog,
		LLMPlugins:   []schemas.LLMPlugin{&modelDenyPlugin{deny: map[string]bool{"llama-guard-4": true}}},
	})
	if initErr != nil {
		t.Fatalf("Init failed: %v", initErr)
	}
	t.Cleanup(client.Shutdown)

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	defer ctx.Cancel()

	resp, bfErr := client.ListAllModels(ctx, &schemas.BifrostListModelsRequest{})
	if bfErr != nil {
		t.Fatalf("ListAllModels returned error: %s", bfErr.GetErrorString())
	}
	if !containsModelID(resp, "groq/llama-3.3-70b-versatile") {
		t.Fatalf("last-known model the plugin allows is missing; got %v", modelIDs(resp))
	}
	if containsModelID(resp, "groq/llama-guard-4") {
		t.Fatalf("last-known model the plugin's PostLLMHook drops leaked into the aggregate; got %v", modelIDs(resp))
	}
}

// A plugin narrows each listed page after the provider paginates it, so a page can come back
// empty while the provider still has more. The aggregate must keep following NextPageToken past
// such pages, and stop when the token runs out rather than at MaxPaginationRequests.
func TestListAllModelsContinuesPastPagesAPluginEmptied(t *testing.T) {
	const totalModels = 4*schemas.DefaultPageSize + 1
	ids := make([]string, totalModels)
	for i := range ids {
		ids[i] = fmt.Sprintf("model-%05d", i)
	}
	// Pages 1, 2 and 4 hold only denied models; the two allowed ones are on pages 3 and 5.
	allowed := []string{ids[2*schemas.DefaultPageSize], ids[4*schemas.DefaultPageSize]}
	deny := make(map[string]bool, totalModels)
	for _, id := range ids {
		deny[id] = true
	}
	for _, id := range allowed {
		delete(deny, id)
	}

	var fetches atomic.Int32
	listing := openAIStyleModelsHandler(ids...)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetches.Add(1)
		listing(w, r)
	}))
	t.Cleanup(srv.Close)

	account := NewMockAccount()
	account.AddProviderWithBaseURL(schemas.OpenAI, 1, 10, srv.URL)
	account.SetKeysForProvider(schemas.OpenAI, wildcardKey(schemas.OpenAI))
	tuneProviderForTest(t, account, schemas.OpenAI)
	client, initErr := Init(context.Background(), schemas.BifrostConfig{
		Account:    account,
		Logger:     NewNoOpLogger(),
		LLMPlugins: []schemas.LLMPlugin{&modelDenyPlugin{deny: deny}},
	})
	if initErr != nil {
		t.Fatalf("Init failed: %v", initErr)
	}
	t.Cleanup(client.Shutdown)

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	defer ctx.Cancel()

	resp, bfErr := client.ListAllModels(ctx, &schemas.BifrostListModelsRequest{})
	if bfErr != nil {
		t.Fatalf("ListAllModels returned error: %s", bfErr.GetErrorString())
	}
	want := []string{"openai/" + allowed[0], "openai/" + allowed[1]}
	if got := modelIDs(resp); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("aggregate listed %v; want exactly %v", got, want)
	}
	// One upstream fetch per page: five pages, then the token runs out.
	if got := fetches.Load(); got != 5 {
		t.Fatalf("upstream fetched %d times; want 5, one per page of %d models", got, totalModels)
	}
}

// cancelOnPagePlugin is modelDenyPlugin that also cancels the aggregate's context once it has
// seen page listings.
type cancelOnPagePlugin struct {
	modelDenyPlugin
	page   int32
	seen   atomic.Int32
	cancel func()
}

func (p *cancelOnPagePlugin) GetName() string { return "cancel-on-page" }
func (p *cancelOnPagePlugin) PostLLMHook(ctx *schemas.BifrostContext, resp *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError, error) {
	if resp != nil && resp.ListModelsResponse != nil && p.seen.Add(1) == p.page {
		p.cancel()
	}
	return p.modelDenyPlugin.PostLLMHook(ctx, resp, bifrostErr)
}

// A cancellation that lands after a page a plugin emptied must still return the models earlier
// pages collected, not an empty successful listing.
func TestListAllModelsKeepsCollectedModelsOnCancellation(t *testing.T) {
	ids := make([]string, 2*schemas.DefaultPageSize+1)
	for i := range ids {
		ids[i] = fmt.Sprintf("model-%05d", i)
	}
	// Only the first model is allowed, so page 2 comes back empty with a token for page 3.
	deny := make(map[string]bool, len(ids))
	for _, id := range ids[1:] {
		deny[id] = true
	}
	srv := httptest.NewServer(openAIStyleModelsHandler(ids...))
	t.Cleanup(srv.Close)

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	defer ctx.Cancel()
	plugin := &cancelOnPagePlugin{modelDenyPlugin: modelDenyPlugin{deny: deny}, page: 2, cancel: ctx.Cancel}

	account := NewMockAccount()
	account.AddProviderWithBaseURL(schemas.OpenAI, 1, 10, srv.URL)
	account.SetKeysForProvider(schemas.OpenAI, wildcardKey(schemas.OpenAI))
	tuneProviderForTest(t, account, schemas.OpenAI)
	client, initErr := Init(context.Background(), schemas.BifrostConfig{
		Account:    account,
		Logger:     NewNoOpLogger(),
		LLMPlugins: []schemas.LLMPlugin{plugin},
	})
	if initErr != nil {
		t.Fatalf("Init failed: %v", initErr)
	}
	t.Cleanup(client.Shutdown)

	resp, bfErr := client.ListAllModels(ctx, &schemas.BifrostListModelsRequest{})
	if bfErr != nil {
		t.Fatalf("ListAllModels returned error: %s", bfErr.GetErrorString())
	}
	want := []string{"openai/" + ids[0]}
	if got := modelIDs(resp); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("aggregate listed %v; want %v collected before the cancellation", got, want)
	}
}

// A single-provider list call keeps returning the poll error: the last-known

// When the post-hooks filter every last-known model out, the failed poll must still show up as
// a failed key status instead of the provider silently vanishing from the aggregate.
func TestListAllModelsAllFilteredLastKnownKeepsFailedStatus(t *testing.T) {
	healthySrv := httptest.NewServer(openAIStyleModelsHandler("gpt-4o"))
	t.Cleanup(healthySrv.Close)

	account := NewMockAccount()
	account.AddProviderWithBaseURL(schemas.OpenAI, 1, 10, healthySrv.URL)
	// Nothing listens here: the poll fails fast with connection refused.
	account.AddProviderWithBaseURL(schemas.Groq, 1, 10, "http://127.0.0.1:1")
	account.SetKeysForProvider(schemas.OpenAI, wildcardKey(schemas.OpenAI))
	account.SetKeysForProvider(schemas.Groq, wildcardKey(schemas.Groq))
	tuneProviderForTest(t, account, schemas.OpenAI)
	tuneProviderForTest(t, account, schemas.Groq)

	catalog := &staticListerCatalog{modelsByProvider: map[schemas.ModelProvider][]string{
		schemas.Groq: {"llama-guard-4"},
	}}
	client, initErr := Init(context.Background(), schemas.BifrostConfig{
		Account:      account,
		Logger:       NewNoOpLogger(),
		ModelCatalog: catalog,
		LLMPlugins:   []schemas.LLMPlugin{&modelDenyPlugin{deny: map[string]bool{"llama-guard-4": true}}},
	})
	if initErr != nil {
		t.Fatalf("Init failed: %v", initErr)
	}
	t.Cleanup(client.Shutdown)

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	defer ctx.Cancel()

	resp, bfErr := client.ListAllModels(ctx, &schemas.BifrostListModelsRequest{})
	if bfErr != nil {
		t.Fatalf("ListAllModels returned error: %s", bfErr.GetErrorString())
	}
	if containsModelID(resp, "groq/llama-guard-4") {
		t.Fatalf("last-known model the plugin's PostLLMHook drops leaked into the aggregate; got %v", modelIDs(resp))
	}
	failed := false
	for _, ks := range resp.KeyStatuses {
		if ks.Provider == schemas.Groq && ks.Status == schemas.KeyStatusListModelsFailed {
			failed = true
		}
	}
	if !failed {
		t.Fatalf("no %s key status for the failed provider whose last-known models were all filtered; got %+v", schemas.KeyStatusListModelsFailed, resp.KeyStatuses)
	}
}

// BenchmarkLastKnownListModelsShortCircuit measures the guard tryRequest now runs after the
// pre-hooks: on an ordinary request it is one request-type comparison, on a list-models request
// without the last-known key one context lookup; neither should allocate.
func BenchmarkLastKnownListModelsShortCircuit(b *testing.B) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	defer ctx.Cancel()
	bifrost := &Bifrost{}
	chat := &schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest}
	list := &schemas.BifrostRequest{RequestType: schemas.ListModelsRequest, ListModelsRequest: &schemas.BifrostListModelsRequest{Provider: schemas.Groq}}
	b.Run("chat", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if bifrost.lastKnownListModelsShortCircuit(ctx, chat) != nil {
				b.Fatal("chat request short-circuited")
			}
		}
	})
	b.Run("list_models", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if bifrost.lastKnownListModelsShortCircuit(ctx, list) != nil {
				b.Fatal("live list-models request short-circuited")
			}
		}
	})
}

// A provider whose first-page poll outlives listAllModelsProviderTimeout is dropped by the page
// deadline before its worker can answer from the catalog. The aggregate must still carry that
// provider's last-known models, narrowed by the post-hooks like a live listing, plus a failed
// key status so clients can tell the listing is partial.
func TestListAllModelsServesLastKnownModelsWhenPollTimesOut(t *testing.T) {
	healthySrv := httptest.NewServer(openAIStyleModelsHandler("gpt-4o"))
	t.Cleanup(healthySrv.Close)

	hang := make(chan struct{})
	hangingSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-hang
	}))
	t.Cleanup(func() {
		close(hang)
		hangingSrv.Close()
	})

	account := NewMockAccount()
	account.AddProviderWithBaseURL(schemas.OpenAI, 1, 10, healthySrv.URL)
	account.AddProviderWithBaseURL(schemas.Groq, 1, 10, hangingSrv.URL)
	account.SetKeysForProvider(schemas.OpenAI, wildcardKey(schemas.OpenAI))
	account.SetKeysForProvider(schemas.Groq, wildcardKey(schemas.Groq))
	tuneProviderForTest(t, account, schemas.OpenAI)
	tuneProviderForTest(t, account, schemas.Groq)

	oldTimeout := listAllModelsProviderTimeout
	listAllModelsProviderTimeout = 400 * time.Millisecond
	t.Cleanup(func() { listAllModelsProviderTimeout = oldTimeout })

	catalog := &staticListerCatalog{modelsByProvider: map[schemas.ModelProvider][]string{
		schemas.Groq: {"llama-3.3-70b-versatile", "llama-guard-4"},
	}}
	client, initErr := Init(context.Background(), schemas.BifrostConfig{
		Account:      account,
		Logger:       NewNoOpLogger(),
		ModelCatalog: catalog,
		LLMPlugins:   []schemas.LLMPlugin{&modelDenyPlugin{deny: map[string]bool{"llama-guard-4": true}}},
	})
	if initErr != nil {
		t.Fatalf("Init failed: %v", initErr)
	}
	t.Cleanup(client.Shutdown)

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	defer ctx.Cancel()

	start := time.Now()
	resp, bfErr := client.ListAllModels(ctx, &schemas.BifrostListModelsRequest{})
	elapsed := time.Since(start)
	if bfErr != nil {
		t.Fatalf("ListAllModels returned error: %s", bfErr.GetErrorString())
	}
	// Under the 2s HTTP budget: the provider was cut off by the page deadline, not answered by its worker.
	if elapsed >= 1500*time.Millisecond {
		t.Fatalf("aggregate took %v; want the page deadline, well under the provider's 2s HTTP timeout", elapsed)
	}
	if !containsModelID(resp, "openai/gpt-4o") {
		t.Fatalf("healthy provider's models missing from aggregate; got %v", modelIDs(resp))
	}
	if !containsModelID(resp, "groq/llama-3.3-70b-versatile") {
		t.Fatalf("last-known models for the timed-out provider missing from aggregate; got %v", modelIDs(resp))
	}
	if containsModelID(resp, "groq/llama-guard-4") {
		t.Fatalf("last-known model the plugin's PostLLMHook drops leaked into the aggregate; got %v", modelIDs(resp))
	}
	var failed *schemas.KeyStatus
	for i := range resp.KeyStatuses {
		if ks := &resp.KeyStatuses[i]; ks.Provider == schemas.Groq && ks.Status == schemas.KeyStatusListModelsFailed {
			failed = ks
		}
	}
	if failed == nil {
		t.Fatalf("no %s key status for the timed-out provider; got %+v", schemas.KeyStatusListModelsFailed, resp.KeyStatuses)
	}
	if failed.Error == nil || failed.Error.Error == nil || failed.Error.Error.Message == "" {
		t.Fatalf("failed key status for the timed-out provider carries no error: %+v", failed)
	}
}

// listModelsRequestIDRecorder records, per provider, the request ID every list-models pre-hook
// sees (the key the logging plugin writes its row under) and the parent request ID it names, and
// what each post-hook saw.
type listModelsRequestIDRecorder struct {
	mu      sync.Mutex
	ids     map[schemas.ModelProvider][]string
	parents map[string]string
	posts   []listModelsPost
}

// listModelsPost is one list-models post-hook call: the request ID, the listed model IDs (nil
// for an error), and whether a key status error still carried a raw response.
type listModelsPost struct {
	requestID  string
	models     []string
	rawInError bool
}

func (p *listModelsRequestIDRecorder) GetName() string { return "list-models-request-id-recorder" }
func (p *listModelsRequestIDRecorder) Cleanup() error  { return nil }
func (p *listModelsRequestIDRecorder) PreRequestHook(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) error {
	return nil
}
func (p *listModelsRequestIDRecorder) PreLLMHook(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) (*schemas.BifrostRequest, *schemas.LLMPluginShortCircuit, error) {
	if req.RequestType == schemas.ListModelsRequest && req.ListModelsRequest != nil {
		id, _ := ctx.Value(schemas.BifrostContextKeyRequestID).(string)
		parent, _ := ctx.Value(schemas.BifrostContextKeyParentRequestID).(string)
		p.mu.Lock()
		p.ids[req.ListModelsRequest.Provider] = append(p.ids[req.ListModelsRequest.Provider], id)
		if p.parents != nil {
			p.parents[id] = parent
		}
		p.mu.Unlock()
	}
	return req, nil, nil
}
func (p *listModelsRequestIDRecorder) PostLLMHook(ctx *schemas.BifrostContext, resp *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError, error) {
	post := listModelsPost{}
	post.requestID, _ = ctx.Value(schemas.BifrostContextKeyRequestID).(string)
	var statuses []schemas.KeyStatus
	if resp != nil && resp.ListModelsResponse != nil {
		post.models = modelIDs(resp.ListModelsResponse)
		statuses = resp.ListModelsResponse.KeyStatuses
	} else if bifrostErr != nil {
		statuses = bifrostErr.ExtraFields.KeyStatuses
	}
	for _, ks := range statuses {
		if ks.Error != nil && ks.Error.ExtraFields.RawResponse != nil {
			post.rawInError = true
		}
	}
	p.mu.Lock()
	p.posts = append(p.posts, post)
	p.mu.Unlock()
	return resp, bifrostErr, nil
}

// A single-provider list call keeps returning the poll error: the last-known
// fallback belongs to the aggregate only.
func TestListModelsRequestDoesNotServeLastKnownModels(t *testing.T) {
	account := NewMockAccount()
	account.AddProviderWithBaseURL(schemas.Groq, 1, 10, "http://127.0.0.1:1")
	account.SetKeysForProvider(schemas.Groq, wildcardKey(schemas.Groq))
	tuneProviderForTest(t, account, schemas.Groq)

	catalog := &staticListerCatalog{modelsByProvider: map[schemas.ModelProvider][]string{
		schemas.Groq: {"llama-3.3-70b-versatile"},
	}}
	client := newListModelsTestClient(t, account, catalog)

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	defer ctx.Cancel()

	resp, bfErr := client.ListModelsRequest(ctx, &schemas.BifrostListModelsRequest{Provider: schemas.Groq})
	if bfErr == nil {
		t.Fatalf("expected the poll error from a single-provider list call; got %v", modelIDs(resp))
	}
}

// A last-known listing carries the failed poll's error in its key statuses. When raw capture is
// on only for storage, that nested error's raw response must not reach the client either.
func TestListAllModelsLastKnownKeyStatusDropsRawFromClient(t *testing.T) {
	failingSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"message":"upstream exploded","type":"server_error"}}`))
	}))
	t.Cleanup(failingSrv.Close)

	account := NewMockAccount()
	account.AddProviderWithBaseURL(schemas.Groq, 1, 10, failingSrv.URL)
	account.SetKeysForProvider(schemas.Groq, wildcardKey(schemas.Groq))
	tuneProviderForTest(t, account, schemas.Groq)
	account.configs[schemas.Groq].StoreRawRequestResponse = true

	recorder := &listModelsRequestIDRecorder{ids: map[schemas.ModelProvider][]string{}}
	client, initErr := Init(context.Background(), schemas.BifrostConfig{
		Account:      account,
		Logger:       NewNoOpLogger(),
		ModelCatalog: &staticListerCatalog{modelsByProvider: map[schemas.ModelProvider][]string{schemas.Groq: {"llama-3.3-70b-versatile"}}},
		LLMPlugins:   []schemas.LLMPlugin{recorder},
	})
	if initErr != nil {
		t.Fatalf("Init failed: %v", initErr)
	}
	t.Cleanup(client.Shutdown)

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	defer ctx.Cancel()
	resp, bfErr := client.ListAllModels(ctx, &schemas.BifrostListModelsRequest{})
	if bfErr != nil {
		t.Fatalf("ListAllModels returned error: %s", bfErr.GetErrorString())
	}
	if !containsModelID(resp, "groq/llama-3.3-70b-versatile") {
		t.Fatalf("last-known models for the failed provider missing from aggregate; got %v", modelIDs(resp))
	}

	recorder.mu.Lock()
	posts := append([]listModelsPost(nil), recorder.posts...)
	recorder.mu.Unlock()
	captured := false
	for _, post := range posts {
		captured = captured || post.rawInError
	}
	if !captured {
		t.Fatalf("the post-hooks saw no raw response on the poll error, so the test proves nothing; got %+v", posts)
	}

	body, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("marshal aggregate: %v", err)
	}
	for _, field := range []string{`"raw_response"`, `"raw_request"`} {
		if strings.Contains(string(body), field) {
			t.Fatalf("aggregate sent %s to the client with store-only raw capture: %s", field, body)
		}
	}
}

// The last-known pass for a timed-out poll runs under its own request ID, naming the poll as its
// parent, so the logs show it as that poll's last-known pass in its own row. The poll's late reply
// then reaches only the poll's own request ID and leaves the delivered listing alone.
func TestListAllModelsLastKnownPassHasItsOwnLabelledRequestID(t *testing.T) {
	release := make(chan struct{})
	var releaseOnce sync.Once
	lateSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
		openAIStyleModelsHandler("late-model")(w, r)
	}))
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(release) })
		lateSrv.Close()
	})

	account := NewMockAccount()
	account.AddProviderWithBaseURL(schemas.Groq, 1, 10, lateSrv.URL)
	account.SetKeysForProvider(schemas.Groq, wildcardKey(schemas.Groq))
	tuneProviderForTest(t, account, schemas.Groq)

	oldTimeout := listAllModelsProviderTimeout
	listAllModelsProviderTimeout = 400 * time.Millisecond
	t.Cleanup(func() { listAllModelsProviderTimeout = oldTimeout })

	recorder := &listModelsRequestIDRecorder{ids: map[schemas.ModelProvider][]string{}, parents: map[string]string{}}
	client, initErr := Init(context.Background(), schemas.BifrostConfig{
		Account:      account,
		Logger:       NewNoOpLogger(),
		ModelCatalog: &staticListerCatalog{modelsByProvider: map[schemas.ModelProvider][]string{schemas.Groq: {"llama-3.3-70b-versatile"}}},
		LLMPlugins:   []schemas.LLMPlugin{recorder},
	})
	if initErr != nil {
		t.Fatalf("Init failed: %v", initErr)
	}
	// Release the hung provider before shutting down, also when an assertion below fails, so
	// Shutdown never waits on the abandoned worker.
	var shutdownOnce sync.Once
	shutdown := func() {
		shutdownOnce.Do(func() {
			releaseOnce.Do(func() { close(release) })
			client.Shutdown()
		})
	}
	t.Cleanup(shutdown)

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	defer ctx.Cancel()
	resp, bfErr := client.ListAllModels(ctx, &schemas.BifrostListModelsRequest{})
	if bfErr != nil {
		t.Fatalf("ListAllModels returned error: %s", bfErr.GetErrorString())
	}
	delivered := modelIDs(resp)
	if !containsModelID(resp, "groq/llama-3.3-70b-versatile") {
		t.Fatalf("last-known models for the timed-out provider missing from aggregate; got %v", delivered)
	}

	// The provider answers the abandoned poll now; Shutdown waits for its worker to settle it.
	shutdown()

	recorder.mu.Lock()
	ids := append([]string(nil), recorder.ids[schemas.Groq]...)
	parents := maps.Clone(recorder.parents)
	posts := append([]listModelsPost(nil), recorder.posts...)
	recorder.mu.Unlock()
	if len(ids) != 2 {
		t.Fatalf("want the timed-out poll and the last-known pass to reach the pre-hooks; got request IDs %v", ids)
	}
	poll, pass := ids[0], ids[1]
	if poll == "" || pass == "" || poll == pass {
		t.Fatalf("the last-known pass must run under its own request ID; poll %q, pass %q", poll, pass)
	}
	if parents[pass] != poll {
		t.Fatalf("the last-known pass names parent request %q; want the timed-out poll %q", parents[pass], poll)
	}
	passPosts := 0
	for _, post := range posts {
		if post.requestID != pass {
			continue
		}
		passPosts++
		if slices.Contains(post.models, "groq/late-model") {
			t.Fatalf("the poll's late reply reached the last-known pass's request ID: %+v", posts)
		}
	}
	if passPosts != 1 {
		t.Fatalf("want one post-hook under the last-known pass's request ID; got %+v", posts)
	}
	if after := modelIDs(resp); !slices.Equal(after, delivered) {
		t.Fatalf("the poll's late reply changed the delivered listing from %v to %v", delivered, after)
	}
}

// rejectingListModelsPlugin turns every list-models reply into an error whose key statuses carry
// a nested error with raw bytes, the shape a post-hook rejection hands back to the client.
type rejectingListModelsPlugin struct {
	mu          sync.Mutex
	sawRawReply bool
}

func (p *rejectingListModelsPlugin) GetName() string { return "reject-list-models" }
func (p *rejectingListModelsPlugin) Cleanup() error  { return nil }
func (p *rejectingListModelsPlugin) PreRequestHook(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) error {
	return nil
}
func (p *rejectingListModelsPlugin) PreLLMHook(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) (*schemas.BifrostRequest, *schemas.LLMPluginShortCircuit, error) {
	return req, nil, nil
}
func (p *rejectingListModelsPlugin) PostLLMHook(ctx *schemas.BifrostContext, resp *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError, error) {
	if resp == nil || resp.ListModelsResponse == nil {
		return resp, bifrostErr, nil
	}
	raw := resp.GetExtraFields().RawResponse
	p.mu.Lock()
	p.sawRawReply = raw != nil
	p.mu.Unlock()
	rejection := &schemas.BifrostError{
		Error: &schemas.ErrorField{Message: "listing rejected by plugin"},
		ExtraFields: schemas.BifrostErrorExtraFields{
			RawResponse: raw,
			KeyStatuses: []schemas.KeyStatus{{
				Provider: schemas.OpenAI,
				Status:   schemas.KeyStatusListModelsFailed,
				Error:    &schemas.BifrostError{Error: &schemas.ErrorField{Message: "rejected"}, ExtraFields: schemas.BifrostErrorExtraFields{RawResponse: raw}},
			}},
		},
	}
	return nil, rejection, nil
}

// A post-hook that rejects a reply returns an error to the client. With raw capture on only for
// storage, neither that error nor the errors nested in its key statuses may carry raw bytes.
func TestListModelsPostHookRejectionDropsRawFromClient(t *testing.T) {
	srv := httptest.NewServer(openAIStyleModelsHandler("gpt-4o"))
	t.Cleanup(srv.Close)

	account := NewMockAccount()
	account.AddProviderWithBaseURL(schemas.OpenAI, 1, 10, srv.URL)
	account.SetKeysForProvider(schemas.OpenAI, wildcardKey(schemas.OpenAI))
	tuneProviderForTest(t, account, schemas.OpenAI)
	account.configs[schemas.OpenAI].StoreRawRequestResponse = true

	plugin := &rejectingListModelsPlugin{}
	client, initErr := Init(context.Background(), schemas.BifrostConfig{
		Account:    account,
		Logger:     NewNoOpLogger(),
		LLMPlugins: []schemas.LLMPlugin{plugin},
	})
	if initErr != nil {
		t.Fatalf("Init failed: %v", initErr)
	}
	t.Cleanup(client.Shutdown)

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	defer ctx.Cancel()
	resp, bfErr := client.ListModelsRequest(ctx, &schemas.BifrostListModelsRequest{Provider: schemas.OpenAI})
	if bfErr == nil {
		t.Fatalf("expected the post-hook rejection; got %v", modelIDs(resp))
	}
	plugin.mu.Lock()
	sawRaw := plugin.sawRawReply
	plugin.mu.Unlock()
	if !sawRaw {
		t.Fatal("the post-hook saw no raw response on the reply, so the test proves nothing")
	}
	body, err := json.Marshal(bfErr)
	if err != nil {
		t.Fatalf("marshal error: %v", err)
	}
	if strings.Contains(string(body), `"raw_response"`) {
		t.Fatalf("post-hook rejection sent raw_response to the client with store-only raw capture: %s", body)
	}
}

// passRequestWriter writes the list request the last-known pass's pre-hook receives, as the
// LLMPlugin contract allows; the pass is the list call that names a parent request.
type passRequestWriter struct{}

func (p *passRequestWriter) GetName() string { return "pass-request-writer" }
func (p *passRequestWriter) Cleanup() error  { return nil }
func (p *passRequestWriter) PreRequestHook(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) error {
	return nil
}
func (p *passRequestWriter) PreLLMHook(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) (*schemas.BifrostRequest, *schemas.LLMPluginShortCircuit, error) {
	if parent, _ := ctx.Value(schemas.BifrostContextKeyParentRequestID).(string); parent != "" && req.ListModelsRequest != nil {
		req.ListModelsRequest.Provider = schemas.Groq
		req.ListModelsRequest.PageSize = schemas.DefaultPageSize
		req.ListModelsRequest.PageToken = ""
	}
	return req, nil, nil
}
func (p *passRequestWriter) PostLLMHook(ctx *schemas.BifrostContext, resp *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError, error) {
	return resp, bifrostErr, nil
}

// The abandoned poll's worker still reads the poll's list request after the page deadline, so the
// last-known pass must not hand that same request to its pre-hooks, which may write it. This test
// only fails under -race (the shared request is a data race, not a wrong result).
func TestListAllModelsLastKnownPassDoesNotShareThePollRequest(t *testing.T) {
	release := make(chan struct{})
	var releaseOnce sync.Once
	lateSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
		openAIStyleModelsHandler("late-model")(w, r)
	}))
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(release) })
		lateSrv.Close()
	})

	account := NewMockAccount()
	account.AddProviderWithBaseURL(schemas.Groq, 1, 10, lateSrv.URL)
	account.SetKeysForProvider(schemas.Groq, wildcardKey(schemas.Groq))
	tuneProviderForTest(t, account, schemas.Groq)

	oldTimeout := listAllModelsProviderTimeout
	listAllModelsProviderTimeout = 400 * time.Millisecond
	t.Cleanup(func() { listAllModelsProviderTimeout = oldTimeout })

	client, initErr := Init(context.Background(), schemas.BifrostConfig{
		Account:      account,
		Logger:       NewNoOpLogger(),
		ModelCatalog: &staticListerCatalog{modelsByProvider: map[schemas.ModelProvider][]string{schemas.Groq: {"llama-3.3-70b-versatile"}}},
		LLMPlugins:   []schemas.LLMPlugin{&passRequestWriter{}},
	})
	if initErr != nil {
		t.Fatalf("Init failed: %v", initErr)
	}
	// Release the hung provider before shutting down, also when an assertion below fails, so
	// Shutdown never waits on the abandoned worker.
	var shutdownOnce sync.Once
	shutdown := func() {
		shutdownOnce.Do(func() {
			releaseOnce.Do(func() { close(release) })
			client.Shutdown()
		})
	}
	t.Cleanup(shutdown)

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	defer ctx.Cancel()
	resp, bfErr := client.ListAllModels(ctx, &schemas.BifrostListModelsRequest{})
	if bfErr != nil {
		t.Fatalf("ListAllModels returned error: %s", bfErr.GetErrorString())
	}
	if !containsModelID(resp, "groq/llama-3.3-70b-versatile") {
		t.Fatalf("last-known models for the timed-out provider missing from aggregate; got %v", modelIDs(resp))
	}
	// Let the abandoned worker finish reading its request before the race detector's verdict.
	shutdown()
}

// passProviderRouter is a PreRequestHook that sends the last-known pass (the list call that names
// a parent request) to another provider, handing the pipeline a fresh request as routing plugins do.
type passProviderRouter struct{ to schemas.ModelProvider }

func (p *passProviderRouter) GetName() string { return "pass-provider-router" }
func (p *passProviderRouter) Cleanup() error  { return nil }
func (p *passProviderRouter) PreRequestHook(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) error {
	if parent, _ := ctx.Value(schemas.BifrostContextKeyParentRequestID).(string); parent != "" && req.ListModelsRequest != nil {
		routed := *req.ListModelsRequest
		routed.Provider = p.to
		req.ListModelsRequest = &routed
	}
	return nil
}
func (p *passProviderRouter) PreLLMHook(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) (*schemas.BifrostRequest, *schemas.LLMPluginShortCircuit, error) {
	return req, nil, nil
}
func (p *passProviderRouter) PostLLMHook(ctx *schemas.BifrostContext, resp *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError, error) {
	return resp, bifrostErr, nil
}

// When a hook routes the last-known pass to another provider, the pass answers from that
// provider's catalog listing, the provider the request is admitted for, not from the listing of
// the provider the timed-out poll named, also when the catalog lists nothing for the polled
// provider. The list_models_failed status still names the polled provider, whose poll failed.
func TestListAllModelsLastKnownPassAnswersForTheProviderTheHooksSelect(t *testing.T) {
	for name, groqCatalog := range map[string][]string{
		"polled provider listed":   {"llama-3.3-70b-versatile"},
		"polled provider unlisted": nil,
	} {
		t.Run(name, func(t *testing.T) {
			release := make(chan struct{})
			var releaseOnce sync.Once
			hangingSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				<-release
			}))
			t.Cleanup(func() {
				releaseOnce.Do(func() { close(release) })
				hangingSrv.Close()
			})

			healthySrv := httptest.NewServer(openAIStyleModelsHandler("gpt-4o"))
			t.Cleanup(healthySrv.Close)

			account := NewMockAccount()
			account.AddProviderWithBaseURL(schemas.Groq, 1, 10, hangingSrv.URL)
			account.AddProviderWithBaseURL(schemas.OpenAI, 1, 10, healthySrv.URL)
			account.SetKeysForProvider(schemas.Groq, wildcardKey(schemas.Groq))
			account.SetKeysForProvider(schemas.OpenAI, wildcardKey(schemas.OpenAI))
			tuneProviderForTest(t, account, schemas.Groq)
			tuneProviderForTest(t, account, schemas.OpenAI)

			oldTimeout := listAllModelsProviderTimeout
			listAllModelsProviderTimeout = 400 * time.Millisecond
			t.Cleanup(func() { listAllModelsProviderTimeout = oldTimeout })

			catalog := map[schemas.ModelProvider][]string{schemas.OpenAI: {"gpt-4o-catalog"}}
			if groqCatalog != nil {
				catalog[schemas.Groq] = groqCatalog
			}
			client, initErr := Init(context.Background(), schemas.BifrostConfig{
				Account:      account,
				Logger:       NewNoOpLogger(),
				ModelCatalog: &staticListerCatalog{modelsByProvider: catalog},
				LLMPlugins:   []schemas.LLMPlugin{&passProviderRouter{to: schemas.OpenAI}},
			})
			if initErr != nil {
				t.Fatalf("Init failed: %v", initErr)
			}
			var shutdownOnce sync.Once
			shutdown := func() {
				shutdownOnce.Do(func() {
					releaseOnce.Do(func() { close(release) })
					client.Shutdown()
				})
			}
			t.Cleanup(shutdown)

			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			defer ctx.Cancel()
			resp, bfErr := client.ListAllModels(ctx, &schemas.BifrostListModelsRequest{})
			if bfErr != nil {
				t.Fatalf("ListAllModels returned error: %s", bfErr.GetErrorString())
			}
			if containsModelID(resp, "groq/llama-3.3-70b-versatile") {
				t.Fatalf("the pass the hook routed to openai answered with groq's catalog listing; got %v", modelIDs(resp))
			}
			if !containsModelID(resp, "openai/gpt-4o-catalog") {
				t.Fatalf("the pass the hook routed to openai is missing openai's catalog listing; got %v", modelIDs(resp))
			}
			var failedProviders []schemas.ModelProvider
			for _, ks := range resp.KeyStatuses {
				if ks.Status == schemas.KeyStatusListModelsFailed {
					failedProviders = append(failedProviders, ks.Provider)
				}
			}
			if len(failedProviders) != 1 || failedProviders[0] != schemas.Groq {
				t.Fatalf("want one list_models_failed status naming groq, the provider whose poll failed; got %v (%+v)", failedProviders, resp.KeyStatuses)
			}
			shutdown()
		})
	}
}

// A last-known pass a hook routes to a provider whose live poll also succeeded can list a model
// that live poll returned. The aggregate lists each model ID once, with the live entry's metadata.
func TestListAllModelsReroutedLastKnownPassDoesNotDuplicateLiveModels(t *testing.T) {
	release := make(chan struct{})
	var releaseOnce sync.Once
	hangingSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(release) })
		hangingSrv.Close()
	})
	healthySrv := httptest.NewServer(openAIStyleModelsHandler("gpt-4o"))
	t.Cleanup(healthySrv.Close)

	account := NewMockAccount()
	account.AddProviderWithBaseURL(schemas.Groq, 1, 10, hangingSrv.URL)
	account.AddProviderWithBaseURL(schemas.OpenAI, 1, 10, healthySrv.URL)
	account.SetKeysForProvider(schemas.Groq, wildcardKey(schemas.Groq))
	account.SetKeysForProvider(schemas.OpenAI, wildcardKey(schemas.OpenAI))
	tuneProviderForTest(t, account, schemas.Groq)
	tuneProviderForTest(t, account, schemas.OpenAI)

	oldTimeout := listAllModelsProviderTimeout
	listAllModelsProviderTimeout = 400 * time.Millisecond
	t.Cleanup(func() { listAllModelsProviderTimeout = oldTimeout })

	client, initErr := Init(context.Background(), schemas.BifrostConfig{
		Account:      account,
		Logger:       NewNoOpLogger(),
		ModelCatalog: &staticListerCatalog{modelsByProvider: map[schemas.ModelProvider][]string{schemas.OpenAI: {"gpt-4o", "gpt-4o-catalog"}}},
		LLMPlugins:   []schemas.LLMPlugin{&passProviderRouter{to: schemas.OpenAI}},
	})
	if initErr != nil {
		t.Fatalf("Init failed: %v", initErr)
	}
	var shutdownOnce sync.Once
	shutdown := func() {
		shutdownOnce.Do(func() {
			releaseOnce.Do(func() { close(release) })
			client.Shutdown()
		})
	}
	t.Cleanup(shutdown)

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	defer ctx.Cancel()
	resp, bfErr := client.ListAllModels(ctx, &schemas.BifrostListModelsRequest{})
	if bfErr != nil {
		t.Fatalf("ListAllModels returned error: %s", bfErr.GetErrorString())
	}
	var listed []schemas.Model
	for _, m := range resp.Data {
		if m.ID == "openai/gpt-4o" {
			listed = append(listed, m)
		}
	}
	if len(listed) != 1 {
		t.Fatalf("want openai/gpt-4o listed once, got %d times in %v", len(listed), modelIDs(resp))
	}
	if listed[0].OwnedBy == nil {
		t.Fatalf("the listed openai/gpt-4o lost the live poll's metadata: %+v", listed[0])
	}
	if !containsModelID(resp, "openai/gpt-4o-catalog") {
		t.Fatalf("the rerouted pass's catalog-only model is missing; got %v", modelIDs(resp))
	}
	shutdown()
}

// pollProviderRouter is a PreRequestHook that sends every list call naming from to to, the
// first-page poll included, handing the pipeline a fresh request as routing plugins do.
type pollProviderRouter struct{ from, to schemas.ModelProvider }

func (p *pollProviderRouter) GetName() string { return "poll-provider-router" }
func (p *pollProviderRouter) Cleanup() error  { return nil }
func (p *pollProviderRouter) PreRequestHook(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) error {
	if req.ListModelsRequest != nil && req.ListModelsRequest.Provider == p.from {
		routed := *req.ListModelsRequest
		routed.Provider = p.to
		req.ListModelsRequest = &routed
	}
	return nil
}
func (p *pollProviderRouter) PreLLMHook(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) (*schemas.BifrostRequest, *schemas.LLMPluginShortCircuit, error) {
	return req, nil, nil
}
func (p *pollProviderRouter) PostLLMHook(ctx *schemas.BifrostContext, resp *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError, error) {
	return resp, bifrostErr, nil
}

// When a hook routes a first-page poll to another provider and that poll times out, the
// list_models_failed status names the provider the poll was sent to, not the one the aggregate
// asked for, whose upstream was never called.
func TestListAllModelsTimedOutPollStatusNamesTheProviderPolled(t *testing.T) {
	release := make(chan struct{})
	var releaseOnce sync.Once
	var openAICalls atomic.Int32
	hangingSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(release) })
		hangingSrv.Close()
	})
	healthySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		openAICalls.Add(1)
		openAIStyleModelsHandler("gpt-4o")(w, r)
	}))
	t.Cleanup(healthySrv.Close)

	account := NewMockAccount()
	account.AddProviderWithBaseURL(schemas.Groq, 1, 10, hangingSrv.URL)
	account.AddProviderWithBaseURL(schemas.OpenAI, 1, 10, healthySrv.URL)
	account.SetKeysForProvider(schemas.Groq, wildcardKey(schemas.Groq))
	account.SetKeysForProvider(schemas.OpenAI, wildcardKey(schemas.OpenAI))
	tuneProviderForTest(t, account, schemas.Groq)
	tuneProviderForTest(t, account, schemas.OpenAI)

	oldTimeout := listAllModelsProviderTimeout
	listAllModelsProviderTimeout = 400 * time.Millisecond
	t.Cleanup(func() { listAllModelsProviderTimeout = oldTimeout })

	client, initErr := Init(context.Background(), schemas.BifrostConfig{
		Account:      account,
		Logger:       NewNoOpLogger(),
		ModelCatalog: &staticListerCatalog{modelsByProvider: map[schemas.ModelProvider][]string{schemas.Groq: {"llama-3.3-70b-versatile"}}},
		LLMPlugins:   []schemas.LLMPlugin{&pollProviderRouter{from: schemas.OpenAI, to: schemas.Groq}},
	})
	if initErr != nil {
		t.Fatalf("Init failed: %v", initErr)
	}
	var shutdownOnce sync.Once
	shutdown := func() {
		shutdownOnce.Do(func() {
			releaseOnce.Do(func() { close(release) })
			client.Shutdown()
		})
	}
	t.Cleanup(shutdown)

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	defer ctx.Cancel()
	resp, bfErr := client.ListAllModels(ctx, &schemas.BifrostListModelsRequest{})
	if bfErr != nil {
		t.Fatalf("ListAllModels returned error: %s", bfErr.GetErrorString())
	}
	if openAICalls.Load() != 0 {
		t.Fatalf("the openai poll was routed to groq, yet openai's upstream was called %d times", openAICalls.Load())
	}
	var failedProviders []schemas.ModelProvider
	for _, ks := range resp.KeyStatuses {
		if ks.Status == schemas.KeyStatusListModelsFailed {
			failedProviders = append(failedProviders, ks.Provider)
		}
	}
	if len(failedProviders) == 0 {
		t.Fatalf("want list_models_failed statuses for the timed-out polls; got %+v", resp.KeyStatuses)
	}
	for _, p := range failedProviders {
		if p != schemas.Groq {
			t.Fatalf("want every list_models_failed status to name groq, the provider polled; got %v", failedProviders)
		}
	}
	shutdown()
}

// errorRetainer keeps the error pointer its post-hook receives, the way the logging plugin keeps
// it as error_details and serializes it later, and notes whether it carried raw bytes then.
type errorRetainer struct {
	mu        sync.Mutex
	retained  *schemas.BifrostError
	rawAtHook bool
}

func (p *errorRetainer) GetName() string { return "error-retainer" }
func (p *errorRetainer) Cleanup() error  { return nil }
func (p *errorRetainer) PreRequestHook(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) error {
	return nil
}
func (p *errorRetainer) PreLLMHook(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) (*schemas.BifrostRequest, *schemas.LLMPluginShortCircuit, error) {
	return req, nil, nil
}
func (p *errorRetainer) PostLLMHook(ctx *schemas.BifrostContext, resp *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError, error) {
	if bifrostErr != nil {
		p.mu.Lock()
		p.retained = bifrostErr
		p.rawAtHook = errorCarriesRaw(bifrostErr)
		p.mu.Unlock()
	}
	return resp, bifrostErr, nil
}

// errorCarriesRaw reports whether err, or an error nested in its key statuses, has raw bytes.
func errorCarriesRaw(err *schemas.BifrostError) bool {
	if err.ExtraFields.RawRequest != nil || err.ExtraFields.RawResponse != nil {
		return true
	}
	for _, ks := range err.ExtraFields.KeyStatuses {
		if ks.Error != nil && (ks.Error.ExtraFields.RawRequest != nil || ks.Error.ExtraFields.RawResponse != nil) {
			return true
		}
	}
	return false
}

// Stripping store-only raw bytes for the client must not touch the error a post-hook kept: the
// logging plugin stores that one, raw fields included, after the client already got its copy.
func TestListModelsClientRawStripLeavesRetainedErrorIntact(t *testing.T) {
	failingSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"message":"upstream exploded","type":"server_error"}}`))
	}))
	t.Cleanup(failingSrv.Close)

	account := NewMockAccount()
	account.AddProviderWithBaseURL(schemas.Groq, 1, 10, failingSrv.URL)
	account.SetKeysForProvider(schemas.Groq, wildcardKey(schemas.Groq))
	tuneProviderForTest(t, account, schemas.Groq)
	account.configs[schemas.Groq].StoreRawRequestResponse = true

	retainer := &errorRetainer{}
	client, initErr := Init(context.Background(), schemas.BifrostConfig{
		Account:    account,
		Logger:     NewNoOpLogger(),
		LLMPlugins: []schemas.LLMPlugin{retainer},
	})
	if initErr != nil {
		t.Fatalf("Init failed: %v", initErr)
	}
	t.Cleanup(client.Shutdown)

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	defer ctx.Cancel()
	resp, bfErr := client.ListModelsRequest(ctx, &schemas.BifrostListModelsRequest{Provider: schemas.Groq})
	if bfErr == nil {
		t.Fatalf("expected the provider error; got %v", modelIDs(resp))
	}
	retainer.mu.Lock()
	retained, rawAtHook := retainer.retained, retainer.rawAtHook
	retainer.mu.Unlock()
	if retained == nil || !rawAtHook {
		t.Fatal("the post-hook saw no error with raw bytes, so the test proves nothing")
	}
	if errorCarriesRaw(bfErr) {
		t.Fatalf("the client error still carries raw bytes with store-only raw capture: %+v", bfErr.ExtraFields)
	}
	if !errorCarriesRaw(retained) {
		t.Fatal("stripping the client error removed the raw bytes from the error the post-hook kept")
	}
}

// extraParamsWriter gives the first-page Cohere poll an ExtraParams map in its PreRequestHook,
// keeping that map, and writes a key into the map the last-known pass's PreLLMHook receives (the
// pass is the list call that names a parent request), as the LLMPlugin contract allows.
type extraParamsWriter struct {
	mu         sync.Mutex
	pollParams map[string]interface{}
}

func (p *extraParamsWriter) GetName() string { return "extra-params-writer" }
func (p *extraParamsWriter) Cleanup() error  { return nil }
func (p *extraParamsWriter) PreRequestHook(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) error {
	if parent, _ := ctx.Value(schemas.BifrostContextKeyParentRequestID).(string); parent == "" && req.ListModelsRequest != nil && req.ListModelsRequest.Provider == schemas.Cohere {
		params := map[string]interface{}{"endpoint": "chat"}
		p.mu.Lock()
		p.pollParams = params
		p.mu.Unlock()
		req.ListModelsRequest.ExtraParams = params
	}
	return nil
}
func (p *extraParamsWriter) PreLLMHook(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) (*schemas.BifrostRequest, *schemas.LLMPluginShortCircuit, error) {
	if parent, _ := ctx.Value(schemas.BifrostContextKeyParentRequestID).(string); parent != "" && req.ListModelsRequest != nil && req.ListModelsRequest.ExtraParams != nil {
		req.ListModelsRequest.ExtraParams["endpoint"] = "embed"
	}
	return req, nil, nil
}
func (p *extraParamsWriter) PostLLMHook(ctx *schemas.BifrostContext, resp *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError, error) {
	return resp, bifrostErr, nil
}

// The abandoned Cohere poll's provider reads its request's ExtraParams, so a pre-hook writing a
// key into the last-known pass's ExtraParams must write a map of the pass's own, not the poll's.
func TestListAllModelsLastKnownPassDoesNotShareThePollExtraParams(t *testing.T) {
	release := make(chan struct{})
	var releaseOnce sync.Once
	hangingSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(release) })
		hangingSrv.Close()
	})

	account := NewMockAccount()
	account.AddProviderWithBaseURL(schemas.Cohere, 1, 10, hangingSrv.URL)
	account.SetKeysForProvider(schemas.Cohere, wildcardKey(schemas.Cohere))
	tuneProviderForTest(t, account, schemas.Cohere)

	oldTimeout := listAllModelsProviderTimeout
	listAllModelsProviderTimeout = 400 * time.Millisecond
	t.Cleanup(func() { listAllModelsProviderTimeout = oldTimeout })

	writer := &extraParamsWriter{}
	client, initErr := Init(context.Background(), schemas.BifrostConfig{
		Account:      account,
		Logger:       NewNoOpLogger(),
		ModelCatalog: &staticListerCatalog{modelsByProvider: map[schemas.ModelProvider][]string{schemas.Cohere: {"command-r"}}},
		LLMPlugins:   []schemas.LLMPlugin{writer},
	})
	if initErr != nil {
		t.Fatalf("Init failed: %v", initErr)
	}
	var shutdownOnce sync.Once
	shutdown := func() {
		shutdownOnce.Do(func() {
			releaseOnce.Do(func() { close(release) })
			client.Shutdown()
		})
	}
	t.Cleanup(shutdown)

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	defer ctx.Cancel()
	resp, bfErr := client.ListAllModels(ctx, &schemas.BifrostListModelsRequest{})
	if bfErr != nil {
		t.Fatalf("ListAllModels returned error: %s", bfErr.GetErrorString())
	}
	if !containsModelID(resp, "cohere/command-r") {
		t.Fatalf("last-known models for the timed-out provider missing from aggregate; got %v", modelIDs(resp))
	}
	// The abandoned worker is done with the poll's request once the client has shut down.
	shutdown()
	writer.mu.Lock()
	pollParams := writer.pollParams
	writer.mu.Unlock()
	if pollParams == nil {
		t.Fatal("the cohere poll never reached the PreRequestHook")
	}
	if got := pollParams["endpoint"]; got != "chat" {
		t.Fatalf("the last-known pass's pre-hook wrote the timed-out poll's ExtraParams: endpoint = %v, want chat", got)
	}
}

// llmProviderRouter is a PreLLMHook that hands the pipeline a fresh list request naming to for a
// list call naming from: the last-known pass (the call naming a parent request) when pass is set,
// the live poll otherwise. Its post-hook records the provider each pass response names.
type llmProviderRouter struct {
	from, to schemas.ModelProvider
	pass     bool

	mu            sync.Mutex
	passProviders []schemas.ModelProvider
}

func (p *llmProviderRouter) GetName() string { return "llm-provider-router" }
func (p *llmProviderRouter) Cleanup() error  { return nil }
func (p *llmProviderRouter) PreRequestHook(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) error {
	return nil
}
func (p *llmProviderRouter) PreLLMHook(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) (*schemas.BifrostRequest, *schemas.LLMPluginShortCircuit, error) {
	parent, _ := ctx.Value(schemas.BifrostContextKeyParentRequestID).(string)
	if (parent != "") != p.pass || req.ListModelsRequest == nil || req.ListModelsRequest.Provider != p.from {
		return req, nil, nil
	}
	routedList := *req.ListModelsRequest
	routedList.Provider = p.to
	routed := *req
	routed.ListModelsRequest = &routedList
	return &routed, nil, nil
}
func (p *llmProviderRouter) PostLLMHook(ctx *schemas.BifrostContext, resp *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError, error) {
	if parent, _ := ctx.Value(schemas.BifrostContextKeyParentRequestID).(string); parent != "" && resp != nil && resp.ListModelsResponse != nil {
		p.mu.Lock()
		p.passProviders = append(p.passProviders, resp.ListModelsResponse.ExtraFields.Provider)
		p.mu.Unlock()
	}
	return resp, bifrostErr, nil
}

// When a PreLLMHook routes the last-known pass to another provider, the pass answers with that
// provider's catalog listing, so the response the post-hooks see names that provider.
func TestListAllModelsLLMRoutedLastKnownPassNamesTheSelectedProvider(t *testing.T) {
	release := make(chan struct{})
	var releaseOnce sync.Once
	hangingSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(release) })
		hangingSrv.Close()
	})

	account := NewMockAccount()
	account.AddProviderWithBaseURL(schemas.Groq, 1, 10, hangingSrv.URL)
	account.SetKeysForProvider(schemas.Groq, wildcardKey(schemas.Groq))
	tuneProviderForTest(t, account, schemas.Groq)

	oldTimeout := listAllModelsProviderTimeout
	listAllModelsProviderTimeout = 400 * time.Millisecond
	t.Cleanup(func() { listAllModelsProviderTimeout = oldTimeout })

	router := &llmProviderRouter{from: schemas.Groq, to: schemas.OpenAI, pass: true}
	client, initErr := Init(context.Background(), schemas.BifrostConfig{
		Account:      account,
		Logger:       NewNoOpLogger(),
		ModelCatalog: &staticListerCatalog{modelsByProvider: map[schemas.ModelProvider][]string{schemas.OpenAI: {"gpt-4o-catalog"}}},
		LLMPlugins:   []schemas.LLMPlugin{router},
	})
	if initErr != nil {
		t.Fatalf("Init failed: %v", initErr)
	}
	var shutdownOnce sync.Once
	shutdown := func() {
		shutdownOnce.Do(func() {
			releaseOnce.Do(func() { close(release) })
			client.Shutdown()
		})
	}
	t.Cleanup(shutdown)

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	defer ctx.Cancel()
	resp, bfErr := client.ListAllModels(ctx, &schemas.BifrostListModelsRequest{})
	if bfErr != nil {
		t.Fatalf("ListAllModels returned error: %s", bfErr.GetErrorString())
	}
	if !containsModelID(resp, "openai/gpt-4o-catalog") {
		t.Fatalf("the pass the hook routed to openai is missing openai's catalog listing; got %v", modelIDs(resp))
	}
	router.mu.Lock()
	passProviders := slices.Clone(router.passProviders)
	router.mu.Unlock()
	if len(passProviders) != 1 || passProviders[0] != schemas.OpenAI {
		t.Fatalf("want the pass response the post-hook sees to name openai, whose catalog it lists; got %v", passProviders)
	}
	shutdown()
}

// listModelsErrorPoll is a PreLLMHook that answers the live first-page poll (the list call that
// names no parent request) for one provider with an error, so that poll never reaches a worker.
type listModelsErrorPoll struct{ provider schemas.ModelProvider }

func (p *listModelsErrorPoll) GetName() string { return "list-models-error-poll" }
func (p *listModelsErrorPoll) Cleanup() error  { return nil }
func (p *listModelsErrorPoll) PreRequestHook(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) error {
	return nil
}
func (p *listModelsErrorPoll) PreLLMHook(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) (*schemas.BifrostRequest, *schemas.LLMPluginShortCircuit, error) {
	parent, _ := ctx.Value(schemas.BifrostContextKeyParentRequestID).(string)
	if parent != "" || req.ListModelsRequest == nil || req.ListModelsRequest.Provider != p.provider {
		return req, nil, nil
	}
	return req, &schemas.LLMPluginShortCircuit{Error: &schemas.BifrostError{Error: &schemas.ErrorField{Message: "poll refused by plugin"}}}, nil
}
func (p *listModelsErrorPoll) PostLLMHook(ctx *schemas.BifrostContext, resp *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError, error) {
	return resp, bifrostErr, nil
}

// The last-known pass runs only for a first-page poll whose worker did not already try the
// catalog. When the worker answered the failed poll and the catalog had nothing for the provider
// (a bad key on a provider the catalog does not know), the pass would end in the same error and
// log a second failed list-models row on every aggregate call, so it must not run. A poll the page
// deadline cut off, or one a pre-hook answered before it reached a worker, still gets the pass.
func TestListAllModelsLastKnownPassRunsOnlyWhenTheWorkerDidNotTryTheCatalog(t *testing.T) {
	badKey := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"invalid api key","type":"invalid_request_error"}}`))
	}
	cases := []struct {
		name       string
		hang       bool     // groq's upstream never answers, so the page deadline cuts the poll off
		refusePoll bool     // a pre-hook answers groq's poll with an error before it reaches a worker
		catalog    []string // the catalog's listing for groq
		wantRows   int      // groq list-models requests reaching the pre-hooks: the poll, plus any pass
	}{
		{name: "worker answered with an empty catalog", wantRows: 1},
		{name: "poll cut off by the page deadline", hang: true, catalog: []string{"llama-3.3-70b-versatile"}, wantRows: 2},
		{name: "poll never reached the worker", refusePoll: true, catalog: []string{"llama-3.3-70b-versatile"}, wantRows: 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			release := make(chan struct{})
			var releaseOnce sync.Once
			var handler http.HandlerFunc = badKey
			if tc.hang {
				handler = func(w http.ResponseWriter, r *http.Request) { <-release }
			}
			groqSrv := httptest.NewServer(handler)
			t.Cleanup(func() {
				releaseOnce.Do(func() { close(release) })
				groqSrv.Close()
			})
			healthySrv := httptest.NewServer(openAIStyleModelsHandler("gpt-4o"))
			t.Cleanup(healthySrv.Close)

			account := NewMockAccount()
			account.AddProviderWithBaseURL(schemas.OpenAI, 1, 10, healthySrv.URL)
			account.AddProviderWithBaseURL(schemas.Groq, 1, 10, groqSrv.URL)
			account.SetKeysForProvider(schemas.OpenAI, wildcardKey(schemas.OpenAI))
			account.SetKeysForProvider(schemas.Groq, wildcardKey(schemas.Groq))
			tuneProviderForTest(t, account, schemas.OpenAI)
			tuneProviderForTest(t, account, schemas.Groq)

			oldTimeout := listAllModelsProviderTimeout
			listAllModelsProviderTimeout = 400 * time.Millisecond
			t.Cleanup(func() { listAllModelsProviderTimeout = oldTimeout })

			recorder := &listModelsRequestIDRecorder{ids: map[schemas.ModelProvider][]string{}}
			plugins := []schemas.LLMPlugin{recorder}
			if tc.refusePoll {
				plugins = append(plugins, &listModelsErrorPoll{provider: schemas.Groq})
			}
			catalog := map[schemas.ModelProvider][]string{schemas.OpenAI: {"gpt-4o"}}
			if tc.catalog != nil {
				catalog[schemas.Groq] = tc.catalog
			}
			client, initErr := Init(context.Background(), schemas.BifrostConfig{
				Account:      account,
				Logger:       NewNoOpLogger(),
				ModelCatalog: &staticListerCatalog{modelsByProvider: catalog},
				LLMPlugins:   plugins,
			})
			if initErr != nil {
				t.Fatalf("Init failed: %v", initErr)
			}
			var shutdownOnce sync.Once
			shutdown := func() {
				shutdownOnce.Do(func() {
					releaseOnce.Do(func() { close(release) })
					client.Shutdown()
				})
			}
			t.Cleanup(shutdown)

			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			defer ctx.Cancel()
			resp, bfErr := client.ListAllModels(ctx, &schemas.BifrostListModelsRequest{})
			if bfErr != nil {
				t.Fatalf("ListAllModels returned error: %s", bfErr.GetErrorString())
			}
			if !containsModelID(resp, "openai/gpt-4o") {
				t.Fatalf("healthy provider's models missing from aggregate; got %v", modelIDs(resp))
			}
			for _, name := range tc.catalog {
				if !containsModelID(resp, "groq/"+name) {
					t.Fatalf("last-known model groq/%s missing from aggregate; got %v", name, modelIDs(resp))
				}
			}
			if !slices.ContainsFunc(resp.KeyStatuses, func(ks schemas.KeyStatus) bool {
				return ks.Provider == schemas.Groq && ks.Status == schemas.KeyStatusListModelsFailed && ks.Error != nil
			}) {
				t.Fatalf("want groq's list_models_failed status with the poll's error; got %+v", resp.KeyStatuses)
			}
			recorder.mu.Lock()
			rows := len(recorder.ids[schemas.Groq])
			recorder.mu.Unlock()
			if rows != tc.wantRows {
				t.Fatalf("groq list-models requests reaching the pre-hooks = %d, want %d", rows, tc.wantRows)
			}
			shutdown()
		})
	}
}

// hangingListModelsClient returns a client whose only provider, groq, never answers its poll while
// the catalog knows a groq model. The server signals started when the poll reaches it.
func hangingListModelsClient(t *testing.T, plugins ...schemas.LLMPlugin) (client *Bifrost, started chan struct{}) {
	t.Helper()
	release := make(chan struct{})
	started = make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		<-release
	}))
	t.Cleanup(srv.Close)
	account := NewMockAccount()
	account.AddProviderWithBaseURL(schemas.Groq, 1, 10, srv.URL)
	account.SetKeysForProvider(schemas.Groq, wildcardKey(schemas.Groq))
	tuneProviderForTest(t, account, schemas.Groq)
	client, initErr := Init(context.Background(), schemas.BifrostConfig{
		Account:      account,
		Logger:       NewNoOpLogger(),
		ModelCatalog: &staticListerCatalog{modelsByProvider: map[schemas.ModelProvider][]string{schemas.Groq: {"llama-3.3-70b-versatile"}}},
		LLMPlugins:   plugins,
	})
	if initErr != nil {
		t.Fatalf("Init failed: %v", initErr)
	}
	t.Cleanup(func() {
		close(release)
		client.Shutdown()
	})
	return client, started
}

// When the caller's own context ends during a poll, the aggregate returns that error: it neither
// runs a last-known pass nor answers with catalog models.
func TestListAllModelsRunsNoLastKnownPassAfterTheCallersContextEnds(t *testing.T) {
	for name, tc := range map[string]struct {
		deadline   time.Duration
		wantStatus int
	}{
		"cancelled":       {wantStatus: 499},
		"deadline passed": {deadline: 200 * time.Millisecond, wantStatus: 504},
	} {
		t.Run(name, func(t *testing.T) {
			recorder := &listModelsRequestIDRecorder{ids: map[schemas.ModelProvider][]string{}}
			client, started := hangingListModelsClient(t, recorder)

			deadline := schemas.NoDeadline
			if tc.deadline > 0 {
				deadline = time.Now().Add(tc.deadline)
			}
			ctx := schemas.NewBifrostContext(context.Background(), deadline)
			defer ctx.Cancel()
			if tc.deadline == 0 {
				go func() {
					<-started
					ctx.Cancel()
				}()
			}
			resp, bfErr := client.ListAllModels(ctx, &schemas.BifrostListModelsRequest{})
			if bfErr == nil {
				t.Fatalf("want the context error; got models %v", modelIDs(resp))
			}
			if bfErr.StatusCode == nil || *bfErr.StatusCode != tc.wantStatus {
				t.Fatalf("status = %v, want %d: %s", bfErr.StatusCode, tc.wantStatus, bfErr.GetErrorString())
			}
			recorder.mu.Lock()
			defer recorder.mu.Unlock()
			if rows := len(recorder.ids[schemas.Groq]); rows != 1 {
				t.Fatalf("groq list-models requests reaching the pre-hooks = %d, want only the poll", rows)
			}
		})
	}
}

// A caller that cancels while the last-known pass runs gets the poll's error, not catalog models.
func TestListAllModelsDropsTheLastKnownPassWhenTheCallerCancelsDuringIt(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	defer ctx.Cancel()
	client, _ := hangingListModelsClient(t, &passAnswerPlugin{listModelsErrorPoll: listModelsErrorPoll{provider: schemas.Groq}, onPass: ctx.Cancel})
	resp, bfErr := client.ListAllModels(ctx, &schemas.BifrostListModelsRequest{})
	if bfErr == nil {
		t.Fatalf("want the poll's error; got models %v", modelIDs(resp))
	}
	if got := bfErr.GetErrorString(); got != "poll refused by plugin" {
		t.Fatalf("error = %q, want the poll's", got)
	}
}

// lookupSignalCatalog records that groq's listing was read.
type lookupSignalCatalog struct {
	staticListerCatalog
	groqRead atomic.Bool
}

func (c *lookupSignalCatalog) GetModelsForProvider(provider schemas.ModelProvider) []string {
	if provider == schemas.Groq {
		c.groqRead.Store(true)
	}
	return c.staticListerCatalog.GetModelsForProvider(provider)
}

// handoffBlockingTracer holds the worker in the span it opens between reading groq's catalog
// listing and handing its answer to the caller.
type handoffBlockingTracer struct {
	schemas.NoOpTracer
	catalog *lookupSignalCatalog
	held    atomic.Bool
	release chan struct{}
}

func (tr *handoffBlockingTracer) StartSpanID(ctx context.Context, name string, kind schemas.SpanKind) (string, schemas.SpanHandle) {
	if name == "miscellaneous" && tr.catalog.groqRead.Load() && tr.held.CompareAndSwap(false, true) {
		<-tr.release
	}
	return tr.NoOpTracer.StartSpanID(ctx, name, kind)
}

// A worker that found the catalog empty but lost the handoff to the page deadline has not answered
// the poll, so the last-known pass still runs and a hook can route it to a provider the catalog knows.
func TestListAllModelsRunsTheLastKnownPassWhenTheWorkersCatalogMissWasNotDelivered(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"invalid api key","type":"invalid_request_error"}}`))
	}))
	t.Cleanup(srv.Close)
	account := NewMockAccount()
	account.AddProviderWithBaseURL(schemas.Groq, 1, 10, srv.URL)
	account.SetKeysForProvider(schemas.Groq, wildcardKey(schemas.Groq))
	tuneProviderForTest(t, account, schemas.Groq)

	oldTimeout := listAllModelsProviderTimeout
	listAllModelsProviderTimeout = 400 * time.Millisecond
	t.Cleanup(func() { listAllModelsProviderTimeout = oldTimeout })

	catalog := &lookupSignalCatalog{staticListerCatalog: staticListerCatalog{modelsByProvider: map[schemas.ModelProvider][]string{schemas.OpenAI: {"gpt-4o-catalog"}}}}
	tracer := &handoffBlockingTracer{catalog: catalog, release: make(chan struct{})}
	client, initErr := Init(context.Background(), schemas.BifrostConfig{
		Account:      account,
		Logger:       NewNoOpLogger(),
		ModelCatalog: catalog,
		Tracer:       tracer,
		LLMPlugins:   []schemas.LLMPlugin{&llmProviderRouter{from: schemas.Groq, to: schemas.OpenAI, pass: true}},
	})
	if initErr != nil {
		t.Fatalf("Init failed: %v", initErr)
	}
	t.Cleanup(func() {
		close(tracer.release)
		client.Shutdown()
	})

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	defer ctx.Cancel()
	resp, bfErr := client.ListAllModels(ctx, &schemas.BifrostListModelsRequest{})
	if !tracer.held.Load() {
		t.Fatal("the worker was not held between the catalog lookup and the handoff, so the test proves nothing")
	}
	if bfErr != nil {
		t.Fatalf("ListAllModels returned error: %s", bfErr.GetErrorString())
	}
	if !containsModelID(resp, "openai/gpt-4o-catalog") {
		t.Fatalf("the pass routed to openai is missing openai's catalog listing; got %v", modelIDs(resp))
	}
}

// passAnswerPlugin answers the last-known pass itself, with one model and the given statuses.
type passAnswerPlugin struct {
	listModelsErrorPoll
	statuses []schemas.KeyStatus
	onPass   func() // runs before the answer, when set
}

func (p *passAnswerPlugin) PreLLMHook(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) (*schemas.BifrostRequest, *schemas.LLMPluginShortCircuit, error) {
	if parent, _ := ctx.Value(schemas.BifrostContextKeyParentRequestID).(string); parent == "" {
		return p.listModelsErrorPoll.PreLLMHook(ctx, req)
	}
	if p.onPass != nil {
		p.onPass()
	}
	return req, &schemas.LLMPluginShortCircuit{Response: &schemas.BifrostResponse{ListModelsResponse: &schemas.BifrostListModelsResponse{
		Data:        []schemas.Model{{ID: "groq/plugin-model"}},
		KeyStatuses: p.statuses,
	}}}, nil
}

// A plugin may answer the last-known pass itself. Its models are listed, and the aggregate reports
// the failed poll once, whether or not the plugin's answer does.
func TestListAllModelsReportsTheFailedPollWhenAPluginAnswersTheLastKnownPass(t *testing.T) {
	own := schemas.KeyStatus{Provider: schemas.Groq, Status: schemas.KeyStatusListModelsFailed, Error: &schemas.BifrostError{Error: &schemas.ErrorField{Message: "reported by plugin"}}}
	for name, tc := range map[string]struct {
		statuses    []schemas.KeyStatus
		wantMessage string
	}{
		"answer without statuses":         {wantMessage: "poll refused by plugin"},
		"answer that reports the failure": {statuses: []schemas.KeyStatus{own}, wantMessage: "reported by plugin"},
	} {
		t.Run(name, func(t *testing.T) {
			client, _ := hangingListModelsClient(t, &passAnswerPlugin{listModelsErrorPoll: listModelsErrorPoll{provider: schemas.Groq}, statuses: tc.statuses})
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			defer ctx.Cancel()
			resp, bfErr := client.ListAllModels(ctx, &schemas.BifrostListModelsRequest{})
			if bfErr != nil {
				t.Fatalf("ListAllModels returned error: %s", bfErr.GetErrorString())
			}
			if ids := modelIDs(resp); !slices.Equal(ids, []string{"groq/plugin-model"}) {
				t.Fatalf("models = %v, want the plugin's", ids)
			}
			if len(resp.KeyStatuses) != 1 {
				t.Fatalf("want one key status for the failed poll; got %+v", resp.KeyStatuses)
			}
			ks := resp.KeyStatuses[0]
			if ks.Provider != schemas.Groq || ks.Status != schemas.KeyStatusListModelsFailed || ks.Error == nil || ks.Error.GetErrorString() != tc.wantMessage {
				t.Fatalf("key status = %+v, want groq's list_models_failed with %q", ks, tc.wantMessage)
			}
		})
	}
}

// Two polls can reach one provider when a hook routes one there. If the worker answers one of them
// from the catalog, a model the other returned live is listed once, with the live metadata.
func TestListAllModelsWorkerCatalogAnswerDoesNotDuplicateLiveModels(t *testing.T) {
	var polls atomic.Int32
	live := openAIStyleModelsHandler("llama-live")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if polls.Add(1) == 1 {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"invalid api key","type":"invalid_request_error"}}`))
			return
		}
		live(w, r)
	}))
	t.Cleanup(srv.Close)

	account := NewMockAccount()
	for _, provider := range []schemas.ModelProvider{schemas.Groq, schemas.Cohere} {
		account.AddProviderWithBaseURL(provider, 1, 10, srv.URL)
		account.SetKeysForProvider(provider, wildcardKey(provider))
		tuneProviderForTest(t, account, provider)
	}
	client, initErr := Init(context.Background(), schemas.BifrostConfig{
		Account:      account,
		Logger:       NewNoOpLogger(),
		ModelCatalog: &staticListerCatalog{modelsByProvider: map[schemas.ModelProvider][]string{schemas.Groq: {"llama-live", "llama-catalog"}}},
		LLMPlugins:   []schemas.LLMPlugin{&pollProviderRouter{from: schemas.Cohere, to: schemas.Groq}},
	})
	if initErr != nil {
		t.Fatalf("Init failed: %v", initErr)
	}
	t.Cleanup(client.Shutdown)

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	defer ctx.Cancel()
	resp, bfErr := client.ListAllModels(ctx, &schemas.BifrostListModelsRequest{})
	if bfErr != nil {
		t.Fatalf("ListAllModels returned error: %s", bfErr.GetErrorString())
	}
	if ids := modelIDs(resp); !slices.Equal(ids, []string{"groq/llama-catalog", "groq/llama-live"}) {
		t.Fatalf("models = %v, want each groq model once", ids)
	}
	if resp.Data[1].OwnedBy == nil {
		t.Fatalf("groq/llama-live lost the live poll's metadata: %+v", resp.Data[1])
	}
}

// BenchmarkListAllModelsBadKeyProviderUnknownToCatalog measures one aggregate list call whose only
// provider answers the poll with an auth error and is unknown to the catalog: the worker tries the
// catalog and finds nothing, so ListAllModels runs no last-known pass for it.
func BenchmarkListAllModelsBadKeyProviderUnknownToCatalog(b *testing.B) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"invalid api key","type":"invalid_request_error"}}`))
	}))
	b.Cleanup(srv.Close)
	account := NewMockAccount()
	account.AddProviderWithBaseURL(schemas.Groq, 1, 10, srv.URL)
	account.SetKeysForProvider(schemas.Groq, wildcardKey(schemas.Groq))
	account.configs[schemas.Groq].NetworkConfig.MaxRetries = 0
	client, initErr := Init(context.Background(), schemas.BifrostConfig{
		Account:      account,
		Logger:       NewNoOpLogger(),
		ModelCatalog: &staticListerCatalog{modelsByProvider: map[schemas.ModelProvider][]string{}},
	})
	if initErr != nil {
		b.Fatalf("Init failed: %v", initErr)
	}
	b.Cleanup(client.Shutdown)
	req := &schemas.BifrostListModelsRequest{}
	b.ReportAllocs()
	for b.Loop() {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		if _, bfErr := client.ListAllModels(ctx, req); bfErr == nil {
			b.Fatal("want the bad-key poll's error")
		}
		ctx.Cancel()
	}
}
