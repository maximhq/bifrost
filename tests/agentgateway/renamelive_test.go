package agentgateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/maximhq/bifrost/tests/agentgateway/driver"
	"github.com/maximhq/bifrost/tests/agentgateway/fixture"
)

// missingAgentID is a well-formed agent ID no agent holds: the gateway assigns
// random v4 UUIDs, never this one.
const missingAgentID = "00000000-0000-4000-8000-0000000004a4"

// renameAgentView is the part of a management API agent answer the rename case reads.
type renameAgentView struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// renameAgentBody is the ordered body that replaces a deny-by-default Agent; ID is sent
// only to show an update keeps the stored ID whatever the body names.
type renameAgentBody struct {
	ID             string `json:"id,omitempty"`
	Name           string `json:"name"`
	AgentCardURL   string `json:"agent_card_url"`
	Enabled        bool   `json:"enabled"`
	AllowByDefault bool   `json:"allow_by_default"`
}

// renameAgentGrant names an Agent granted to a virtual key by its ID.
type renameAgentGrant struct {
	AgentID string `json:"agent_id"`
}

// renameVirtualKeyBody is the ordered body for the virtual key the rename case grants.
type renameVirtualKeyBody struct {
	Name        string             `json:"name"`
	IsActive    bool               `json:"is_active"`
	AgentGrants []renameAgentGrant `json:"agent_grants"`
}

// renameVirtualKeyAnswer is the part of a virtual key answer the rename case reads; its
// value is a string or an object holding one, depending on how the key was stored.
type renameVirtualKeyAnswer struct {
	VirtualKey struct {
		ID          string             `json:"id"`
		Value       json.RawMessage    `json:"value"`
		AgentGrants []renameAgentGrant `json:"agent_grants"`
	} `json:"virtual_key"`
}

// keyValue returns the secret of a virtual key answer, whether it is sent as a string or
// as an object with a value field.
func (a renameVirtualKeyAnswer) keyValue() string {
	var s string
	if json.Unmarshal(a.VirtualKey.Value, &s) == nil {
		return s
	}
	var wrapped struct {
		Value string `json:"value"`
	}
	_ = json.Unmarshal(a.VirtualKey.Value, &wrapped)
	return wrapped.Value
}

// grantedIDs lists the agent IDs a virtual key answer's grants name.
func (a renameVirtualKeyAnswer) grantedIDs() []string {
	ids := make([]string, 0, len(a.VirtualKey.AgentGrants))
	for _, g := range a.VirtualKey.AgentGrants {
		ids = append(ids, g.AgentID)
	}
	return ids
}

// TestARenamedAgentKeepsItsIDAndGrantsAndServesOnlyUnderItsNewName checks the management
// API's rename: a PUT to an agent's ID with a new name answers 200 with the same ID,
// whatever ID the body sends, and a read by that ID shows the new name. Callers reach the
// agent only under its new name: the card under the old name answers 404, and the virtual
// key granted the agent by agent_id before the rename fetches its card and sends a message
// under the new name. Renaming a second agent to the first one's new name answers 409 and
// leaves the second agent as it was. Both agents and the key are deleted by ID.
//
// Environment: as TestLifecycle.
func TestARenamedAgentKeepsItsIDAndGrantsAndServesOnlyUnderItsNewName(t *testing.T) {
	gwURL := os.Getenv("AGENTGATEWAY_URL")
	if gwURL == "" {
		t.Skip("AGENTGATEWAY_URL is not set")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	token := os.Getenv("AGENTGATEWAY_ADMIN_TOKEN")
	if user := os.Getenv("AGENTGATEWAY_ADMIN_USER"); token == "" && user != "" {
		var err error
		if token, err = driver.Login(ctx, gwURL, user, os.Getenv("AGENTGATEWAY_ADMIN_PASS")); err != nil {
			t.Fatal(err)
		}
	}
	gw := driver.NewGateway(gwURL, token)
	bind, host := envOr("AGENTGATEWAY_BIND", "127.0.0.1")+":0", envOr("AGENTGATEWAY_HOST", "127.0.0.1")
	fx, err := fixture.Start(bind, host)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fx.Close() })

	// call sends one management request and decodes a 2xx answer into out when it is set.
	call := func(method, path string, body, out any) (int, string) {
		t.Helper()
		status, raw, err := gw.Do(ctx, method, path, body, nil)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		if out != nil && status/100 == 2 {
			if err := json.Unmarshal(raw, out); err != nil {
				t.Fatalf("%s %s: decode %.300s: %v", method, path, raw, err)
			}
		}
		return status, string(raw)
	}
	// register creates a deny-by-default agent and returns its ID, which cleanup deletes it by.
	register := func(name string) string {
		t.Helper()
		id, err := gw.RegisterAgent(ctx, name, fx.CardURL, false)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			c, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			if err := gw.DeleteAgent(c, id); err != nil {
				t.Errorf("cleanup agent %s (%s): %v", name, id, err)
			}
		})
		return id
	}

	stamp := time.Now().UnixNano()
	oldName := fmt.Sprintf("rename-fixture-%d", stamp)
	newName := fmt.Sprintf("renamed-fixture-%d", stamp)
	otherName := fmt.Sprintf("rename-other-fixture-%d", stamp)
	id := register(oldName)
	otherID := register(otherName)

	var key renameVirtualKeyAnswer
	if status, raw := call(http.MethodPost, "/api/governance/virtual-keys", renameVirtualKeyBody{Name: fmt.Sprintf("rename-key-%d", stamp), IsActive: true, AgentGrants: []renameAgentGrant{{AgentID: id}}}, &key); status != http.StatusOK {
		t.Fatalf("create key: HTTP %d: %.300s", status, raw)
	}
	t.Cleanup(func() {
		c, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if status, raw, err := gw.Do(c, http.MethodDelete, "/api/governance/virtual-keys/"+key.VirtualKey.ID, nil, nil); err != nil || status != http.StatusOK {
			t.Errorf("cleanup key %s: HTTP %d err=%v body=%.300s", key.VirtualKey.ID, status, err, raw)
		}
	})
	if got := key.grantedIDs(); len(got) != 1 || got[0] != id {
		t.Fatalf("create key: grants name %v, want [%s]", got, id)
	}
	vk := key.keyValue()
	if vk == "" {
		t.Fatal("create key: the answer carries no key value")
	}
	if _, err := gw.WaitForCard(ctx, oldName, vk, ""); err != nil {
		t.Fatalf("before the rename the granted key fetches the card under %s: %v", oldName, err)
	}

	var renamed renameAgentView
	if status, raw := call(http.MethodPut, "/api/agents/"+id, renameAgentBody{ID: missingAgentID, Name: newName, AgentCardURL: fx.CardURL, Enabled: true}, &renamed); status != http.StatusOK {
		t.Fatalf("rename: HTTP %d: %.300s", status, raw)
	}
	if renamed.ID != id || renamed.Name != newName {
		t.Fatalf("rename: answer carries id %q and name %q, want %q and %q", renamed.ID, renamed.Name, id, newName)
	}
	var read renameAgentView
	if status, raw := call(http.MethodGet, "/api/agents/"+id, nil, &read); status != http.StatusOK || read.ID != id || read.Name != newName {
		t.Fatalf("read by id after the rename: HTTP %d id %q name %q, want %q and %q: %.300s", status, read.ID, read.Name, id, newName, raw)
	}

	header := http.Header{"X-Bf-Vk": {vk}}
	if status, raw, err := gw.WithoutCredentials().Do(ctx, http.MethodGet, "/agents/a2a/"+oldName+"/.well-known/agent-card.json", nil, header); err != nil || status != http.StatusNotFound {
		t.Fatalf("card under the old name: HTTP %d err=%v, want 404: %.300s", status, err, raw)
	}
	card, err := gw.FetchCard(ctx, newName, vk, "")
	if err != nil {
		t.Fatalf("card under the new name with the key granted before the rename: %v", err)
	}
	for _, iface := range card.SupportedInterfaces {
		if !strings.Contains(iface.URL, "/agents/a2a/"+newName) {
			t.Errorf("the served card advertises %s, not the new name's address", iface.URL)
		}
	}
	if err := gw.Probe(ctx, newName, vk, ""); err != nil {
		t.Fatalf("a call under the new name with the key granted before the rename: %v", err)
	}
	var after renameVirtualKeyAnswer
	if status, raw := call(http.MethodGet, "/api/governance/virtual-keys/"+key.VirtualKey.ID, nil, &after); status != http.StatusOK {
		t.Fatalf("read key: HTTP %d: %.300s", status, raw)
	}
	if got := after.grantedIDs(); len(got) != 1 || got[0] != id {
		t.Fatalf("after the rename the key's grants name %v, want [%s]", got, id)
	}

	if status, raw := call(http.MethodPut, "/api/agents/"+otherID, renameAgentBody{Name: newName, AgentCardURL: fx.CardURL, Enabled: true}, nil); status != http.StatusConflict {
		t.Fatalf("renaming a second agent to %s: HTTP %d, want 409: %.300s", newName, status, raw)
	}
	var other renameAgentView
	if status, raw := call(http.MethodGet, "/api/agents/"+otherID, nil, &other); status != http.StatusOK || other.Name != otherName {
		t.Fatalf("the second agent after the refused rename: HTTP %d name %q, want %q: %.300s", status, other.Name, otherName, raw)
	}
}
