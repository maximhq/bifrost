package handlers

import (
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/livestore/livestoretest"
	"github.com/maximhq/bifrost/framework/livestore/registry"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestHandlerCallerKeyedCachesFollowTheirOwners holds the rows of the caller-keyed cache contract for
// the stores handlers own; each subtest is named after its store.
func TestHandlerCallerKeyedCachesFollowTheirOwners(t *testing.T) {
	t.Run("verified gateway tokens", gatewayTokensLeaveWithTheirCaller)
	t.Run("logs filter data", filterDataLeavesWithItsUserAndRole)
	t.Run("live tickets", liveTicketsLeaveWithTheirCaller)
}

// gatewayTokensLeaveWithTheirCaller checks that the verified gateway tokens are indexed by the
// caller each names: removing one caller drops its tokens and keeps another caller's, and a full
// cache counts its size again when it sweeps, so tokens a removal dropped free their room.
func gatewayTokensLeaveWithTheirCaller(t *testing.T) {
	live := livestoretest.New(t)
	cache, err := newGatewayTokenCache(live, 2)
	require.NoError(t, err)
	now := time.Now()
	claims := func(mode schemas.MCPAuthMode, subject string) *jwtMCPClaims {
		return &jwtMCPClaims{BfMode: string(mode), RegisteredClaims: jwt.RegisteredClaims{Subject: subject, ExpiresAt: jwt.NewNumericDate(now.Add(time.Hour))}}
	}
	cache.put("token-vk", "https://gw/mcp", claims(schemas.MCPAuthModeVK, "vk-1"), now)
	cache.put("token-user", "https://gw/mcp", claims(schemas.MCPAuthModeUser, "alice"), now)

	live.DeleteByLabel(registry.CallerLabel(schemas.MCPAuthModeVK, "vk-1"))

	assert.Nil(t, cache.get("token-vk", "https://gw/mcp", now), "the removed caller's token is verified again")
	assert.NotNil(t, cache.get("token-user", "https://gw/mcp", now), "another caller's token stays")
	cache.put("token-next", "https://gw/mcp", claims(schemas.MCPAuthModeVK, "vk-2"), now)
	assert.NotNil(t, cache.get("token-next", "https://gw/mcp", now), "the dropped token's room is used again")
}

// filterDataLeavesWithItsUserAndRole checks that the logs filter data cached for a user is indexed by
// the user and the user's role: removing the user, or changing the role, drops it, and the shared
// anonymous partition belongs to no caller.
func filterDataLeavesWithItsUserAndRole(t *testing.T) {
	live := livestoretest.New(t)
	cache, err := newFilterDataCache(live, logsFilterDataTable)
	require.NoError(t, err)
	payload := map[string]interface{}{"models": []string{"gpt-4o"}}
	cache.payloads.Put("who=alice/3|hide_deleted=false|dims=models", payload)
	cache.payloads.Put("who=bob/3|hide_deleted=false|dims=models", payload)
	cache.payloads.Put("who=carol/4|hide_deleted=false|dims=models", payload)
	cache.payloads.Put("who=anon|hide_deleted=false|dims=models", payload)

	live.DeleteByLabel(registry.CallerLabel(schemas.MCPAuthModeUser, "alice"))
	_, alice := cache.payloads.Get("who=alice/3|hide_deleted=false|dims=models")
	assert.False(t, alice, "the removed user's data is built again")

	live.DeleteByLabel(lib.RoleLabel(3))
	_, bob := cache.payloads.Get("who=bob/3|hide_deleted=false|dims=models")
	assert.False(t, bob, "a role change drops what its users were served")
	_, carol := cache.payloads.Get("who=carol/4|hide_deleted=false|dims=models")
	assert.True(t, carol, "another role's user keeps hers")
	_, anon := cache.payloads.Get("who=anon|hide_deleted=false|dims=models")
	assert.True(t, anon, "the anonymous partition belongs to no caller")
}

func liveTicketsLeaveWithTheirCaller(t *testing.T) {
	live := livestoretest.New(t)
	tickets, err := newLiveTicketTable(live)
	require.NoError(t, err)
	h := &WebRTCLiveHandler{tickets: tickets}
	h.watchTicketEviction()
	closed := make(chan struct{})
	relay := &webrtcRelay{onClose: func() { close(closed) }}
	ticket := &liveConnectionTicket{id: "ticket-a", owner: "vk-1"}
	tickets.Put(ticket.id, ticket)
	tickets.Put("ticket-b", &liveConnectionTicket{id: "ticket-b", owner: "vk-2"})
	h.registerRelay("ticket:"+ticket.id, relay)
	live.DeleteByLabel(registry.CallerLabel(schemas.MCPAuthModeVK, "vk-1"))
	_, ok := tickets.Get(ticket.id)
	assert.False(t, ok)
	_, ok = tickets.Get("ticket-b")
	assert.True(t, ok)
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("waiting relay was not closed on caller eviction")
	}
}
