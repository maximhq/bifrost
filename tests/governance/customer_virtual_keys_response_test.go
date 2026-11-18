package governance

import (
	"encoding/json"
	"testing"
	"time"
)

// Customer records report how many keys they own directly; the keys themselves are listed with
// the virtual-key owner filter, from the database and from memory.

func TestCustomerResponsesIncludeAssignedVirtualKeys(t *testing.T) {
	t.Parallel()
	testData := NewGlobalTestData()
	defer testData.Cleanup(t)

	customerName := "test-customer-vk-response-" + generateRandomID()
	createCustomerResp := MakeRequest(t, APIRequest{
		Method: "POST",
		Path:   customersPath,
		Body: CreateCustomerRequest{
			Name: customerName,
		},
	})

	if createCustomerResp.StatusCode != 201 {
		t.Fatalf("Failed to create customer: status %d", createCustomerResp.StatusCode)
	}

	customerID := ExtractIDFromResponse(t, createCustomerResp)
	testData.AddCustomer(customerID)

	customerData, ok := createCustomerResp.Body["entity"].(map[string]interface{})
	if !ok {
		t.Fatalf("Expected 'entity' in response body, got: %v", createCustomerResp.Body)
	}
	if count, _ := customerData["virtual_key_count"].(float64); count != 0 {
		t.Fatalf("Expected a new customer to own no virtual keys, got %v", count)
	}

	vkID := createCustomerVirtualKeyForTest(t, testData, customerID, "test-vk-customer-response-")
	waitForCustomerVirtualKeys(t, customerID, []string{vkID})
}

func TestVirtualKeyResponsesEmbedConsistentCustomerRelations(t *testing.T) {
	t.Parallel()
	testData := NewGlobalTestData()
	defer testData.Cleanup(t)

	customerName := "test-vk-embedded-customer-" + generateRandomID()
	createCustomerResp := MakeRequest(t, APIRequest{
		Method: "POST",
		Path:   customersPath,
		Body: CreateCustomerRequest{
			Name: customerName,
		},
	})

	if createCustomerResp.StatusCode != 201 {
		t.Fatalf("Failed to create customer: status %d", createCustomerResp.StatusCode)
	}

	customerID := ExtractIDFromResponse(t, createCustomerResp)
	testData.AddCustomer(customerID)

	vkID := createCustomerVirtualKeyForTest(t, testData, customerID, "test-vk-embedded-customer-")

	getVKReq := APIRequest{
		Method: "GET",
		Path:   "/api/governance/virtual-keys/" + vkID,
	}
	getVKMemoryReq := APIRequest{
		Method: "GET",
		Path:   "/api/governance/virtual-keys/" + vkID + "?from_memory=true",
	}

	if _, ok := WaitForAPICondition(t, getVKReq, func(resp *APIResponse) bool {
		return virtualKeyHasOwner(resp, vkID, "customer", customerID, customerName) && responseJSONIsMarshalable(resp)
	}, 5*time.Second, "db virtual key names its customer owner"); !ok {
		t.Fatalf("Virtual key detail never returned its customer owner")
	}

	if _, ok := WaitForAPICondition(t, getVKMemoryReq, func(resp *APIResponse) bool {
		return virtualKeyHasOwner(resp, vkID, "customer", customerID, customerName) && responseJSONIsMarshalable(resp)
	}, 5*time.Second, "in-memory virtual key names its customer owner"); !ok {
		t.Fatalf("In-memory virtual key detail never returned its customer owner")
	}
}

func TestCustomerResponsesIncludeMultipleAssignedVirtualKeys(t *testing.T) {
	t.Parallel()
	testData := NewGlobalTestData()
	defer testData.Cleanup(t)

	customerName := "test-customer-multi-vk-" + generateRandomID()
	createCustomerResp := MakeRequest(t, APIRequest{
		Method: "POST",
		Path:   customersPath,
		Body: CreateCustomerRequest{
			Name: customerName,
		},
	})

	if createCustomerResp.StatusCode != 201 {
		t.Fatalf("Failed to create customer: status %d", createCustomerResp.StatusCode)
	}

	customerID := ExtractIDFromResponse(t, createCustomerResp)
	testData.AddCustomer(customerID)

	vk1ID := createCustomerVirtualKeyForTest(t, testData, customerID, "test-customer-multi-vk-1-")
	vk2ID := createCustomerVirtualKeyForTest(t, testData, customerID, "test-customer-multi-vk-2-")

	waitForCustomerVirtualKeys(t, customerID, []string{vk1ID, vk2ID})
}

func TestCustomerResponsesExcludeTeamScopedVirtualKeys(t *testing.T) {
	t.Parallel()
	testData := NewGlobalTestData()
	defer testData.Cleanup(t)

	customerName := "test-customer-team-vk-" + generateRandomID()
	createCustomerResp := MakeRequest(t, APIRequest{
		Method: "POST",
		Path:   customersPath,
		Body: CreateCustomerRequest{
			Name: customerName,
		},
	})

	if createCustomerResp.StatusCode != 201 {
		t.Fatalf("Failed to create customer: status %d", createCustomerResp.StatusCode)
	}

	customerID := ExtractIDFromResponse(t, createCustomerResp)
	testData.AddCustomer(customerID)

	teamName := "test-team-team-vk-" + generateRandomID()
	createTeamResp := MakeRequest(t, APIRequest{
		Method: "POST",
		Path:   teamsPath,
		Body: CreateTeamRequest{
			Name: teamName,
		},
	})

	if createTeamResp.StatusCode != 201 {
		t.Fatalf("Failed to create team: status %d", createTeamResp.StatusCode)
	}

	teamID := ExtractIDFromResponse(t, createTeamResp)
	testData.AddTeam(teamID)
	LinkTeamToCustomer(t, teamID, customerID)

	// The team record lists the customer it was linked into.
	team := GetEntity(t, "team", teamID)
	if !arrayFieldContainsID(team, "parents", customerID) {
		t.Fatalf("Team %s parents do not include customer %s: %v", teamID, customerID, team["parents"])
	}

	vkName := "test-team-scoped-vk-" + generateRandomID()
	createVKResp := MakeRequest(t, APIRequest{
		Method: "POST",
		Path:   "/api/governance/virtual-keys",
		Body: CreateVirtualKeyRequest{
			Name:            vkName,
			ProviderConfigs: defaultProviderConfigs(),
			Owner:           TeamOwner(teamID),
		},
	})

	if createVKResp.StatusCode != 200 {
		t.Fatalf("Failed to create team-scoped VK: status %d", createVKResp.StatusCode)
	}

	vkID := ExtractIDFromResponse(t, createVKResp)
	testData.AddVirtualKey(vkID)

	// A key owned by a team under the customer is not owned by the customer itself.
	waitForCustomerVirtualKeys(t, customerID, nil)

	getVKReq := APIRequest{
		Method: "GET",
		Path:   "/api/governance/virtual-keys/" + vkID,
	}
	getVKMemoryReq := APIRequest{
		Method: "GET",
		Path:   "/api/governance/virtual-keys/" + vkID + "?from_memory=true",
	}

	if _, ok := WaitForAPICondition(t, getVKReq, func(resp *APIResponse) bool {
		return virtualKeyHasOwner(resp, vkID, "team", teamID, teamName) && responseJSONIsMarshalable(resp)
	}, 5*time.Second, "db virtual key retains team owner"); !ok {
		t.Fatalf("DB virtual key detail never returned expected team owner")
	}

	if _, ok := WaitForAPICondition(t, getVKMemoryReq, func(resp *APIResponse) bool {
		return virtualKeyHasOwner(resp, vkID, "team", teamID, teamName) && responseJSONIsMarshalable(resp)
	}, 5*time.Second, "in-memory virtual key retains team owner"); !ok {
		t.Fatalf("In-memory virtual key detail never returned expected team owner")
	}
}

func createCustomerVirtualKeyForTest(t *testing.T, testData *GlobalTestData, customerID, namePrefix string) string {
	t.Helper()

	vkName := namePrefix + generateRandomID()
	createVKResp := MakeRequest(t, APIRequest{
		Method: "POST",
		Path:   "/api/governance/virtual-keys",
		Body: CreateVirtualKeyRequest{
			Name:            vkName,
			ProviderConfigs: defaultProviderConfigs(),
			Owner:           CustomerOwner(customerID),
		},
	})

	if createVKResp.StatusCode != 200 {
		t.Fatalf("Failed to create VK: status %d", createVKResp.StatusCode)
	}

	vkID := ExtractIDFromResponse(t, createVKResp)
	testData.AddVirtualKey(vkID)
	return vkID
}

// waitForCustomerVirtualKeys waits until the customer record's key count, the database owner filter
// and the in-memory keys all agree the customer owns exactly expectedVKIDs.
func waitForCustomerVirtualKeys(t *testing.T, customerID string, expectedVKIDs []string) {
	t.Helper()

	customerDetailReq := APIRequest{Method: "GET", Path: customersPath + "/" + customerID}
	if _, ok := WaitForAPICondition(t, customerDetailReq, func(resp *APIResponse) bool {
		entity, _ := resp.Body["entity"].(map[string]interface{})
		count, _ := entity["virtual_key_count"].(float64)
		return resp.StatusCode == 200 && int(count) == len(expectedVKIDs)
	}, 5*time.Second, "db customer detail counts its virtual keys"); !ok {
		t.Fatalf("Customer detail never counted %d virtual keys", len(expectedVKIDs))
	}

	customerListReq := APIRequest{Method: "GET", Path: customersPath + "?limit=1000"}
	if _, ok := WaitForAPICondition(t, customerListReq, func(resp *APIResponse) bool {
		entity := FindListItem(t, resp.Body, "entities", "id", customerID)
		count, _ := entity["virtual_key_count"].(float64)
		return entity != nil && int(count) == len(expectedVKIDs)
	}, 5*time.Second, "db customer list counts its virtual keys"); !ok {
		t.Fatalf("Customer list never counted %d virtual keys", len(expectedVKIDs))
	}

	ownedReq := APIRequest{Method: "GET", Path: "/api/governance/virtual-keys?owner_type=customer&owner_id=" + customerID}
	if _, ok := WaitForAPICondition(t, ownedReq, func(resp *APIResponse) bool {
		return resp.StatusCode == 200 && listHasExactIDs(ListItemsFromResponse(t, resp.Body, "virtual_keys"), expectedVKIDs)
	}, 5*time.Second, "db owner filter lists the customer's virtual keys"); !ok {
		t.Fatalf("Owner-filtered virtual key list never matched %v", expectedVKIDs)
	}

	memoryReq := APIRequest{Method: "GET", Path: "/api/governance/virtual-keys?from_memory=true"}
	if _, ok := WaitForAPICondition(t, memoryReq, func(resp *APIResponse) bool {
		if resp.StatusCode != 200 {
			return false
		}
		var owned []map[string]interface{}
		for _, vk := range ListItemsFromResponse(t, resp.Body, "virtual_keys") {
			if VKOwnerID(vk, "customer") == customerID {
				owned = append(owned, vk)
			}
		}
		return listHasExactIDs(owned, expectedVKIDs)
	}, 5*time.Second, "in-memory virtual keys owned by the customer"); !ok {
		t.Fatalf("In-memory virtual keys never matched %v for customer %s", expectedVKIDs, customerID)
	}
}

// listHasExactIDs reports whether items hold exactly the given ids.
func listHasExactIDs(items []map[string]interface{}, ids []string) bool {
	if len(items) != len(ids) {
		return false
	}
	seen := map[string]bool{}
	for _, item := range items {
		id, _ := item["id"].(string)
		seen[id] = true
	}
	for _, id := range ids {
		if !seen[id] {
			return false
		}
	}
	return true
}

// virtualKeyHasOwner reports whether a virtual key response names the expected owner.
func virtualKeyHasOwner(resp *APIResponse, vkID, ownerType, ownerID, ownerName string) bool {
	if resp.StatusCode != 200 {
		return false
	}
	virtualKey, ok := resp.Body["virtual_key"].(map[string]interface{})
	if !ok {
		return false
	}
	if id, _ := virtualKey["id"].(string); id != vkID {
		return false
	}
	owner, ok := virtualKey["owner"].(map[string]interface{})
	if !ok {
		return false
	}
	return owner["type"] == ownerType && owner["id"] == ownerID && owner["name"] == ownerName
}

func arrayFieldContainsID(parent map[string]interface{}, field, id string) bool {
	values, ok := parent[field].([]interface{})
	if !ok {
		return false
	}
	for _, item := range values {
		entry, ok := item.(map[string]interface{})
		if !ok {
			continue
		}
		entryID, _ := entry["id"].(string)
		if entryID == id {
			return true
		}
	}
	return false
}

func responseJSONIsMarshalable(resp *APIResponse) bool {
	if !json.Valid(resp.RawBody) {
		return false
	}
	_, err := json.Marshal(resp.Body)
	return err == nil
}
