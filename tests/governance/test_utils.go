package governance

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

// ModelCost defines the cost structure for a model
type ModelCost struct {
	Provider           string
	InputCostPerToken  float64
	OutputCostPerToken float64
	MaxInputTokens     int
	MaxOutputTokens    int
}

// TestModels defines all models used for testing
var TestModels = map[string]ModelCost{
	"openai/gpt-4o": {
		Provider:           "openai",
		InputCostPerToken:  0.0000025,
		OutputCostPerToken: 0.00001,
		MaxInputTokens:     128000,
		MaxOutputTokens:    16384,
	},
	// claude-3-7-sonnet-20250219 was retired by Anthropic (the API now returns
	// 404 not_found_error for it); claude-sonnet-4-5 keeps the same $3/$15
	// per-MTok pricing.
	"anthropic/claude-sonnet-4-5": {
		Provider:           "anthropic",
		InputCostPerToken:  0.000003,
		OutputCostPerToken: 0.000015,
		MaxInputTokens:     200000,
		MaxOutputTokens:    64000,
	},
	"anthropic/claude-4-opus-20250514": {
		Provider:           "anthropic",
		InputCostPerToken:  0.000015,
		OutputCostPerToken: 0.000075,
		MaxInputTokens:     200000,
		MaxOutputTokens:    32000,
	},
	"openrouter/anthropic/claude-3.7-sonnet": {
		Provider:           "openrouter",
		InputCostPerToken:  0.000003,
		OutputCostPerToken: 0.000015,
		MaxInputTokens:     200000,
		MaxOutputTokens:    128000,
	},
	"openrouter/openai/gpt-4o": {
		Provider:           "openrouter",
		InputCostPerToken:  0.0000025,
		OutputCostPerToken: 0.00001,
		MaxInputTokens:     128000,
		MaxOutputTokens:    4096,
	},
}

// CalculateCost calculates the cost based on input and output tokens
func CalculateCost(model string, inputTokens, outputTokens int) (float64, error) {
	modelInfo, ok := TestModels[model]
	if !ok {
		return 0, fmt.Errorf("unknown model: %s", model)
	}

	inputCost := float64(inputTokens) * modelInfo.InputCostPerToken
	outputCost := float64(outputTokens) * modelInfo.OutputCostPerToken
	return inputCost + outputCost, nil
}

// APIRequest represents a request to the Bifrost API
type APIRequest struct {
	Method   string
	Path     string
	Body     interface{}
	VKHeader *string
}

// APIResponse represents a response from the Bifrost API
type APIResponse struct {
	StatusCode int
	Body       map[string]interface{}
	RawBody    []byte
	Headers    http.Header // response headers, e.g. x-request-id for follow-up log lookups
}

// MakeRequest makes an HTTP request to the Bifrost API
// baseURL is the gateway the governance suite exercises.
//
// Overridable so a run can target a gateway other than the default dev one, for
// example an instance started with provider credentials in scope while a
// developer's own gateway keeps port 8080. Defaults to the historical value, so
// nothing changes for an unconfigured run.
func baseURL() string {
	if override := os.Getenv("BIFROST_TEST_BASE_URL"); override != "" {
		return strings.TrimSuffix(override, "/")
	}
	return "http://localhost:8080"
}

// setupToken returns the OSS setup token the governance test server is configured with
// (tests/governance/config.json setup_token), overridable through the environment.
func setupToken() string {
	if v := os.Getenv("BIFROST_E2E_SETUP_TOKEN"); v != "" {
		return v
	}
	if v := os.Getenv("BIFROST_SETUP_TOKEN"); v != "" {
		return v
	}
	return "bifrost-e2e-setup-token"
}

func MakeRequest(t *testing.T, req APIRequest) *APIResponse {
	client := &http.Client{}
	url := fmt.Sprintf("%s%s", baseURL(), req.Path)

	var body io.Reader
	if req.Body != nil {
		bodyBytes, err := json.Marshal(req.Body)
		if err != nil {
			t.Fatalf("Failed to marshal request body: %v", err)
		}
		body = bytes.NewReader(bodyBytes)
	}

	httpReq, err := http.NewRequest(req.Method, url, body)
	if err != nil {
		t.Fatalf("Failed to create HTTP request: %v", err)
	}

	httpReq.Header.Set("Content-Type", "application/json")
	// OSS setup lock: /api needs the setup token while dashboard auth is not active.
	httpReq.Header.Set("X-Bifrost-Setup-Token", setupToken())

	// Add virtual key header if provided
	if req.VKHeader != nil {
		httpReq.Header.Set("x-bf-vk", *req.VKHeader)
	}

	resp, err := client.Do(httpReq)
	if err != nil {
		t.Fatalf("Failed to execute HTTP request: %v", err)
	}
	defer resp.Body.Close()

	rawBody, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("Failed to read response body: %v", err)
	}

	var responseBody map[string]interface{}
	if len(rawBody) > 0 {
		err = json.Unmarshal(rawBody, &responseBody)
		if err != nil {
			// If unmarshaling fails, store the raw response
			responseBody = map[string]interface{}{"raw": string(rawBody)}
		}
	}

	return &APIResponse{
		StatusCode: resp.StatusCode,
		Body:       responseBody,
		RawBody:    rawBody,
		Headers:    resp.Header,
	}
}

// MakeRequestWithCustomHeaders makes an HTTP request with custom headers
// Use this when you need to test specific header formats (e.g., Authorization, x-api-key)
func MakeRequestWithCustomHeaders(t *testing.T, req APIRequest, customHeaders map[string]string) *APIResponse {
	client := &http.Client{}
	url := fmt.Sprintf("%s%s", baseURL(), req.Path)

	var body io.Reader
	if req.Body != nil {
		bodyBytes, err := json.Marshal(req.Body)
		if err != nil {
			t.Fatalf("Failed to marshal request body: %v", err)
		}
		body = bytes.NewReader(bodyBytes)
	}

	httpReq, err := http.NewRequest(req.Method, url, body)
	if err != nil {
		t.Fatalf("Failed to create HTTP request: %v", err)
	}

	httpReq.Header.Set("Content-Type", "application/json")
	// OSS setup lock: /api needs the setup token while dashboard auth is not active.
	httpReq.Header.Set("X-Bifrost-Setup-Token", setupToken())

	// Add custom headers
	for key, value := range customHeaders {
		httpReq.Header.Set(key, value)
	}

	resp, err := client.Do(httpReq)
	if err != nil {
		t.Fatalf("Failed to execute HTTP request: %v", err)
	}
	defer resp.Body.Close()

	rawBody, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("Failed to read response body: %v", err)
	}

	var responseBody map[string]interface{}
	if len(rawBody) > 0 {
		err = json.Unmarshal(rawBody, &responseBody)
		if err != nil {
			// If unmarshaling fails, store the raw response
			responseBody = map[string]interface{}{"raw": string(rawBody)}
		}
	}

	return &APIResponse{
		StatusCode: resp.StatusCode,
		Body:       responseBody,
		RawBody:    rawBody,
	}
}

// generateRandomID generates a random ID for test resources
func generateRandomID() string {
	rand.Seed(time.Now().UnixNano())
	const letters = "abcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, 8)
	for i := range b {
		b[i] = letters[rand.Intn(len(letters))]
	}
	return string(b)
}

// CreateVirtualKeyRequest represents a request to create a virtual key
type CreateVirtualKeyRequest struct {
	Name              string                  `json:"name"`
	Description       string                  `json:"description,omitempty"`
	IsActive          *bool                   `json:"is_active,omitempty"`
	Owner             *OwnerRef               `json:"owner,omitempty"`
	Budgets           []BudgetRequest         `json:"budgets,omitempty"`
	RateLimit         *CreateRateLimitRequest `json:"rate_limit,omitempty"`
	ProviderConfigs   []ProviderConfigRequest `json:"provider_configs,omitempty"`
	CalendarAligned   bool                    `json:"calendar_aligned,omitempty"`
	AllowAllProviders bool                    `json:"allow_all_providers,omitempty"`
	// DisableContentLogging is tri-state: nil inherits the client setting, true forces content off.
	DisableContentLogging *bool `json:"disable_content_logging,omitempty"`
}

// ProviderConfigRequest represents a provider configuration for a virtual key
type ProviderConfigRequest struct {
	ID            *uint                   `json:"id,omitempty"`
	Provider      string                  `json:"provider"`
	Weight        *float64                `json:"weight,omitempty"`
	AllowedModels []string                `json:"allowed_models,omitempty"`
	KeyIDs        []string                `json:"key_ids,omitempty"`
	Budgets       []BudgetRequest         `json:"budgets,omitempty"`
	RateLimit     *CreateRateLimitRequest `json:"rate_limit,omitempty"`
}

// float64Ptr returns a pointer to a float64 value
func float64Ptr(v float64) *float64 {
	return &v
}

// BudgetRequest represents a budget request
type BudgetRequest struct {
	MaxLimit      float64 `json:"max_limit"`
	ResetDuration string  `json:"reset_duration"`
	// ResetConfig carries window settings the duration cannot express, currently
	// the fiscal quarter start. Only valid on a quarterly ("1Q") duration.
	ResetConfig *BudgetResetConfigRequest `json:"reset_config,omitempty"`
}

// BudgetResetConfigRequest mirrors tables.BudgetResetConfig on the wire.
type BudgetResetConfigRequest struct {
	QuarterStartMonth int `json:"quarter_start_month,omitempty"`
}

// OwnerRef names the entity record that owns a virtual key.
type OwnerRef struct {
	Type string `json:"type"`
	ID   string `json:"id"`
}

// TeamOwner returns an owner reference to a team record.
func TeamOwner(id string) *OwnerRef { return &OwnerRef{Type: "team", ID: id} }

// CustomerOwner returns an owner reference to a customer record.
func CustomerOwner(id string) *OwnerRef { return &OwnerRef{Type: "customer", ID: id} }

// Entity API paths for the built-in team and customer types.
const (
	teamsPath     = "/api/governance/entities/team"
	customersPath = "/api/governance/entities/customer"
)

// CreateTeamRequest represents a request to create a team record. A team joins a customer
// through a link, see LinkTeamToCustomer.
type CreateTeamRequest struct {
	Name            string                  `json:"name"`
	Budgets         []BudgetRequest         `json:"budgets,omitempty"`
	RateLimit       *CreateRateLimitRequest `json:"rate_limit,omitempty"`
	CalendarAligned bool                    `json:"calendar_aligned,omitempty"`
}

// CreateCustomerRequest represents a request to create a customer
type CreateCustomerRequest struct {
	Name            string                  `json:"name"`
	Budgets         []BudgetRequest         `json:"budgets,omitempty"`
	RateLimit       *CreateRateLimitRequest `json:"rate_limit,omitempty"`
	CalendarAligned bool                    `json:"calendar_aligned,omitempty"`
}

// UpdateBudgetRequest represents a request to update a budget
type UpdateBudgetRequest struct {
	MaxLimit      *float64 `json:"max_limit,omitempty"`
	ResetDuration *string  `json:"reset_duration,omitempty"`
}

// CreateRateLimitRequest represents a request to create a rate limit
type CreateRateLimitRequest struct {
	TokenMaxLimit        *int64  `json:"token_max_limit,omitempty"`
	TokenResetDuration   *string `json:"token_reset_duration,omitempty"`
	RequestMaxLimit      *int64  `json:"request_max_limit,omitempty"`
	RequestResetDuration *string `json:"request_reset_duration,omitempty"`
}

// UpdateVirtualKeyRequest represents a request to update a virtual key
type UpdateVirtualKeyRequest struct {
	Name            *string                 `json:"name,omitempty"`
	Owner           *OwnerRef               `json:"owner,omitempty"`
	Budgets         []BudgetRequest         `json:"budgets,omitempty"`
	RateLimit       *CreateRateLimitRequest `json:"rate_limit,omitempty"`
	IsActive        *bool                   `json:"is_active,omitempty"`
	ProviderConfigs []ProviderConfigRequest `json:"provider_configs,omitempty"`
	CalendarAligned *bool                   `json:"calendar_aligned,omitempty"`
	// ResetBudgetUsage zeroes accumulated spend on the reconciled budgets.
	ResetBudgetUsage *bool `json:"reset_budget_usage,omitempty"`
}

// UpdateTeamRequest represents a request to update a team
type UpdateTeamRequest struct {
	Name *string `json:"name,omitempty"`
	// Pointer-to-slice so tests can distinguish:
	//   nil                  → field omitted (budgets untouched by server)
	//   &[]BudgetRequest{}   → explicit empty array (server clears all budgets)
	//   &[]BudgetRequest{…}  → replace with the provided budgets
	Budgets *[]BudgetRequest `json:"budgets,omitempty"`
	// CalendarAligned toggles calendar-aligned resets for the team's budgets and
	// rate limit. Pointer so a test can distinguish "leave unchanged" from an
	// explicit false.
	CalendarAligned *bool `json:"calendar_aligned,omitempty"`
	// ResetBudgetUsage zeroes accumulated spend on the reconciled budgets.
	ResetBudgetUsage *bool `json:"reset_budget_usage,omitempty"`
}

// UpdateCustomerRequest represents a request to update a customer
type UpdateCustomerRequest struct {
	Name            *string         `json:"name,omitempty"`
	Budgets         []BudgetRequest `json:"budgets,omitempty"`
	CalendarAligned *bool           `json:"calendar_aligned,omitempty"`
	// ResetBudgetUsage zeroes accumulated spend on the reconciled budgets.
	ResetBudgetUsage *bool `json:"reset_budget_usage,omitempty"`
}

// CreateModelConfigRequest represents a request to create a model-scoped limit.
type CreateModelConfigRequest struct {
	ModelName string                  `json:"model_name"`
	Provider  *string                 `json:"provider,omitempty"`
	Scope     string                  `json:"scope,omitempty"`
	ScopeID   *string                 `json:"scope_id,omitempty"`
	Budgets   []BudgetRequest         `json:"budgets,omitempty"`
	RateLimit *CreateRateLimitRequest `json:"rate_limit,omitempty"`
}

// UpdateModelConfigRequest represents a request to update a model-scoped limit.
type UpdateModelConfigRequest struct {
	ModelName *string         `json:"model_name,omitempty"`
	Provider  *string         `json:"provider,omitempty"`
	Budgets   []BudgetRequest `json:"budgets,omitempty"`
	// ResetBudgetUsage zeroes accumulated spend on the reconciled budgets.
	ResetBudgetUsage *bool `json:"reset_budget_usage,omitempty"`
}

// UpdateProviderGovernanceRequest represents a request to update provider-level governance.
type UpdateProviderGovernanceRequest struct {
	Budgets         *[]BudgetRequest `json:"budgets,omitempty"`
	CalendarAligned *bool            `json:"calendar_aligned,omitempty"`
	// ResetBudgetUsage zeroes accumulated spend on the reconciled budgets.
	ResetBudgetUsage *bool `json:"reset_budget_usage,omitempty"`
}

// ChatCompletionRequest represents an OpenAI-compatible chat completion request
type ChatCompletionRequest struct {
	Model       string        `json:"model"`
	Messages    []ChatMessage `json:"messages"`
	Temperature *float64      `json:"temperature,omitempty"`
	MaxTokens   *int          `json:"max_tokens,omitempty"`
	TopP        *float64      `json:"top_p,omitempty"`
}

// ChatMessage represents a chat message in OpenAI format
type ChatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// ExtractIDFromResponse extracts the ID from a creation response
func ExtractIDFromResponse(t *testing.T, resp *APIResponse) string {
	if resp.StatusCode >= 400 {
		t.Fatalf("Request failed with status %d: %v", resp.StatusCode, resp.Body)
	}

	// Navigate through the response to find the ID
	data := resp.Body
	parts := []string{"virtual_key", "entity"}
	for _, part := range parts {
		if val, ok := data[part]; ok {
			if nested, ok := val.(map[string]interface{}); ok {
				if id, ok := nested["id"].(string); ok {
					return id
				}
			}
		}
	}

	t.Fatalf("Could not extract ID from response: %v", resp.Body)
	return ""
}

// CheckErrorMessage checks if the response error contains expected text
// Returns true if error found, false otherwise. Asserts fail if status is not >= 400.
func CheckErrorMessage(t *testing.T, resp *APIResponse, expectedText string) bool {
	if resp.StatusCode < 400 {
		t.Fatalf("Expected error response but got status %d. Response: %v", resp.StatusCode, resp.Body)
	}

	// Check in various fields where errors might appear
	if msg, ok := resp.Body["message"].(string); ok && contains(msg, expectedText) {
		return true
	}

	if err, ok := resp.Body["error"].(string); ok && contains(err, expectedText) {
		return true
	}

	// Check raw body as fallback
	if contains(string(resp.RawBody), expectedText) {
		return true
	}

	return false
}

// contains checks if a string contains a substring (case-insensitive)
func contains(haystack, needle string) bool {
	return strings.Contains(strings.ToLower(haystack), strings.ToLower(needle))
}

// GlobalTestData stores IDs of created resources for cleanup
type GlobalTestData struct {
	VirtualKeys []string
	Teams       []string
	Customers   []string
}

// NewGlobalTestData creates a new test data holder
func NewGlobalTestData() *GlobalTestData {
	return &GlobalTestData{
		VirtualKeys: make([]string, 0),
		Teams:       make([]string, 0),
		Customers:   make([]string, 0),
	}
}

// AddVirtualKey adds a virtual key ID to the test data
func (g *GlobalTestData) AddVirtualKey(id string) {
	g.VirtualKeys = append(g.VirtualKeys, id)
}

// AddTeam adds a team ID to the test data
func (g *GlobalTestData) AddTeam(id string) {
	g.Teams = append(g.Teams, id)
}

// AddCustomer adds a customer ID to the test data
func (g *GlobalTestData) AddCustomer(id string) {
	g.Customers = append(g.Customers, id)
}

// deleteWithRetry performs a DELETE request with retry logic
// Retries up to 5 times if the response status is not 200 or 204
// Delete requests don't require VK headers
func deleteWithRetry(t *testing.T, path string, resourceType string, resourceID string) bool {
	maxRetries := 5
	for attempt := 1; attempt <= maxRetries; attempt++ {
		resp := MakeRequest(t, APIRequest{
			Method: "DELETE",
			Path:   path,
			// Note: VKHeader is intentionally not set for DELETE requests
		})

		// Success: 200 or 204 means the resource was deleted successfully
		if resp.StatusCode == 200 || resp.StatusCode == 204 {
			if attempt > 1 {
				t.Logf("Successfully deleted %s %s after %d attempts", resourceType, resourceID, attempt)
			}
			return true
		}

		// 404 means resource doesn't exist, which is fine for cleanup
		if resp.StatusCode == 404 {
			t.Logf("%s %s not found (already deleted or never existed)", resourceType, resourceID)
			return true
		}

		// If this is not the last attempt, log and retry
		if attempt < maxRetries {
			t.Logf("Attempt %d/%d: Failed to delete %s %s: status %d, retrying...", attempt, maxRetries, resourceType, resourceID, resp.StatusCode)
			// Progressive backoff: 100ms, 200ms, 300ms, 400ms
			time.Sleep(time.Duration(100*attempt) * time.Millisecond)
		} else {
			// Last attempt failed
			t.Logf("Warning: Failed to delete %s %s after %d attempts: status %d", resourceType, resourceID, maxRetries, resp.StatusCode)
			return false
		}
	}

	return false
}

// Cleanup deletes all created resources
// Retries up to 5 times for each delete operation if status is not 200 or 204
// Delete requests don't require VK headers
func (g *GlobalTestData) Cleanup(t *testing.T) {
	// Delete virtual keys
	for _, vkID := range g.VirtualKeys {
		deleteWithRetry(t, fmt.Sprintf("/api/governance/virtual-keys/%s", vkID), "virtual key", vkID)
	}

	// Delete teams
	for _, teamID := range g.Teams {
		deleteWithRetry(t, teamsPath+"/"+teamID, "team", teamID)
	}

	// Delete customers
	for _, customerID := range g.Customers {
		deleteWithRetry(t, customersPath+"/"+customerID, "customer", customerID)
	}

	t.Logf("Cleanup completed: deleted %d VKs, %d teams, %d customers",
		len(g.VirtualKeys), len(g.Teams), len(g.Customers))
}

// LinkTeamToCustomer links a team record under a customer record, failing the test on error.
func LinkTeamToCustomer(t *testing.T, teamID, customerID string) {
	t.Helper()
	resp := MakeRequest(t, APIRequest{
		Method: "PUT",
		Path:   teamsPath + "/" + teamID + "/links",
		Body:   map[string]any{"parent_type": "customer", "parent_id": customerID, "is_primary": true},
	})
	if resp.StatusCode != 200 {
		t.Fatalf("Failed to link team %s to customer %s: status %d, body %v", teamID, customerID, resp.StatusCode, resp.Body)
	}
}

// GetEntity reads one entity record from the database, or nil when it does not exist.
func GetEntity(t *testing.T, entityType, id string) map[string]interface{} {
	t.Helper()
	resp := MakeRequest(t, APIRequest{Method: "GET", Path: "/api/governance/entities/" + entityType + "/" + id})
	if resp.StatusCode == 404 {
		return nil
	}
	if resp.StatusCode != 200 {
		t.Fatalf("Failed to get %s %s: status %d, body %v", entityType, id, resp.StatusCode, resp.Body)
	}
	entity, _ := resp.Body["entity"].(map[string]interface{})
	return entity
}

// VKOwnerID returns the id of a virtual key's owner when it is of ownerType, or "".
func VKOwnerID(vk map[string]interface{}, ownerType string) string {
	owner, ok := vk["owner"].(map[string]interface{})
	if !ok || owner["type"] != ownerType {
		return ""
	}
	id, _ := owner["id"].(string)
	return id
}

// WaitForCondition polls a condition function until it returns true or times out
// Useful for waiting for async updates to propagate to in-memory store
func WaitForCondition(t *testing.T, checkFunc func() bool, timeout time.Duration, description string) bool {
	deadline := time.Now().Add(timeout)
	attempt := 0

	for time.Now().Before(deadline) {
		attempt++
		if checkFunc() {
			if attempt > 1 {
				t.Logf("Condition '%s' met after %d attempts", description, attempt)
			}
			return true
		}

		// Progressive backoff: start with 50ms, max 500ms
		sleepDuration := time.Duration(50*attempt) * time.Millisecond
		if sleepDuration > 500*time.Millisecond {
			sleepDuration = 500 * time.Millisecond
		}
		time.Sleep(sleepDuration)
	}

	t.Logf("Timeout waiting for condition '%s' after %d attempts (%.1fs)", description, attempt, timeout.Seconds())
	return false
}

// WaitForAPICondition makes repeated API requests until a condition is satisfied or times out
// Useful for verifying async updates in API responses
func WaitForAPICondition(t *testing.T, req APIRequest, condition func(*APIResponse) bool, timeout time.Duration, description string) (*APIResponse, bool) {
	deadline := time.Now().Add(timeout)
	attempt := 0
	var lastResp *APIResponse

	for time.Now().Before(deadline) {
		attempt++
		lastResp = MakeRequest(t, req)

		if condition(lastResp) {
			if attempt > 1 {
				t.Logf("API condition '%s' met after %d attempts", description, attempt)
			}
			return lastResp, true
		}

		// Progressive backoff: start with 100ms, max 500ms
		sleepDuration := time.Duration(100*attempt) * time.Millisecond
		if sleepDuration > 500*time.Millisecond {
			sleepDuration = 500 * time.Millisecond
		}
		time.Sleep(sleepDuration)
	}

	t.Logf("Timeout waiting for API condition '%s' after %d attempts (%.1fs)", description, attempt, timeout.Seconds())
	return lastResp, false
}

// ParseDuration function to parse duration strings
// Copied from framework/configstore/tables/utils.go
func ParseDuration(duration string) (time.Duration, error) {
	if duration == "" {
		return 0, fmt.Errorf("duration is empty")
	}

	// Handle special cases for days, weeks, months, years
	switch {
	case duration[len(duration)-1:] == "d":
		days := duration[:len(duration)-1]
		if d, err := time.ParseDuration(days + "h"); err == nil {
			return d * 24, nil
		}
		return 0, fmt.Errorf("invalid day duration: %s", duration)
	case duration[len(duration)-1:] == "w":
		weeks := duration[:len(duration)-1]
		if w, err := time.ParseDuration(weeks + "h"); err == nil {
			return w * 24 * 7, nil
		}
		return 0, fmt.Errorf("invalid week duration: %s", duration)
	case duration[len(duration)-1:] == "M":
		months := duration[:len(duration)-1]
		if m, err := time.ParseDuration(months + "h"); err == nil {
			return m * 24 * 30, nil // Approximate month as 30 days
		}
		return 0, fmt.Errorf("invalid month duration: %s", duration)
	case duration[len(duration)-1:] == "Y":
		years := duration[:len(duration)-1]
		if y, err := time.ParseDuration(years + "h"); err == nil {
			return y * 24 * 365, nil // Approximate year as 365 days
		}
		return 0, fmt.Errorf("invalid year duration: %s", duration)
	default:
		return time.ParseDuration(duration)
	}
}

// ListItemsFromResponse extracts a paginated list field (e.g. "virtual_keys",
// "entities", "budgets", "rate_limits") from a list-endpoint
// response. The governance list endpoints return arrays plus pagination
// metadata (count/limit/offset/total_count), not maps keyed by id/value.
func ListItemsFromResponse(t *testing.T, body map[string]interface{}, field string) []map[string]interface{} {
	t.Helper()
	raw, ok := body[field]
	if !ok || raw == nil {
		return nil
	}
	list, ok := raw.([]interface{})
	if !ok {
		t.Fatalf("expected %q to be a list in response, got %T", field, raw)
	}
	items := make([]map[string]interface{}, 0, len(list))
	for _, entry := range list {
		if item, ok := entry.(map[string]interface{}); ok {
			items = append(items, item)
		}
	}
	return items
}

// FindListItem returns the first item in the named list field whose key
// equals value, or nil when absent. Typical keys: "value" for virtual keys,
// "id" for entity records, budgets and rate limits.
func FindListItem(t *testing.T, body map[string]interface{}, field, key, value string) map[string]interface{} {
	t.Helper()
	for _, item := range ListItemsFromResponse(t, body, field) {
		if got, ok := item[key].(string); ok && got == value {
			return item
		}
	}
	return nil
}

// FirstBudgetID returns the ID of the first embedded budget on a governance
// entity or provider config (VK, team, customer, provider config), or ""
// when it has none. Entities moved from a singular budget_id field to a
// budgets array; the legacy budget_id JSON field is no longer populated.
func FirstBudgetID(item map[string]interface{}) string {
	budgets, ok := item["budgets"].([]interface{})
	if !ok || len(budgets) == 0 {
		return ""
	}
	b, ok := budgets[0].(map[string]interface{})
	if !ok {
		return ""
	}
	id, _ := b["id"].(string)
	return id
}

// defaultProviderConfigs returns the minimal provider config for test VKs.
// Governance is deny-by-default: a VK with no provider configs blocks every
// provider, so tests that exercise budgets/rate limits (not provider
// filtering) must attach at least one allowed provider.
func defaultProviderConfigs() []ProviderConfigRequest {
	weight := 1.0
	return []ProviderConfigRequest{{
		Provider:      "openai",
		Weight:        &weight,
		AllowedModels: []string{"*"},
		KeyIDs:        []string{"*"},
	}}
}

// InMemoryBudget returns a budget from the in-memory governance store, or nil when absent.
func InMemoryBudget(t *testing.T, budgetID string) map[string]interface{} {
	t.Helper()
	if budgetID == "" {
		return nil
	}
	resp := MakeRequest(t, APIRequest{Method: "GET", Path: "/api/governance/budgets?from_memory=true"})
	if resp.StatusCode != 200 {
		return nil
	}
	return FindListItem(t, resp.Body, "budgets", "id", budgetID)
}
