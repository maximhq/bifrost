package mcp

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// =============================================================================
// pending_verification is authoritative: it means a human still has to
// complete a one-time setup step, and nothing automatic may overwrite it with
// a state that hides the CTA the UI shows for it.
// =============================================================================

// newPendingClientConfig builds a client that AddClient would have parked in
// pending_verification: one recorded as still needing its admin step, here an
// OAuth-based client carrying the inline oauth_config block from config.json
// that no admin has authorized yet.
func newPendingClientConfig(id string, authType schemas.MCPAuthType) *schemas.MCPClientConfig {
	config := &schemas.MCPClientConfig{
		ID:                  id,
		Name:                "pending-" + id,
		AuthType:            authType,
		ConnectionType:      schemas.MCPConnectionTypeHTTP,
		ConnectionString:    schemas.NewSecretVar("http://127.0.0.1:0/mcp"),
		PendingOAuthConfig:  &schemas.OAuth2Config{},
		PendingVerification: true,
	}
	if authType == schemas.MCPAuthTypeTokenExchange {
		config.TokenExchange = &schemas.MCPTokenExchangeConfig{
			Audience: "https://example.invalid/api",
			ClientID: schemas.NewSecretVar("exchange-app"),
		}
	}
	if authType == schemas.MCPAuthTypePerUserHeaders {
		config.PerUserHeaderKeys = []string{"x-api-key"}
	}
	return config
}

// TestEnableClient_StillPendingVerification_KeepsThatState covers the path that
// loses the signal. AddClient's disabled branch runs before its
// pending_verification branch, so a client declared both disabled and
// unauthorized is registered as Disabled with its PendingVerification intact.
// Enabling it then took the ordinary route: the per-call branch marked it
// Healthy outright, and the sticky branch dialled with a credential that does
// not exist yet. Either way the "an admin must authorize this" state was gone,
// and with it the Verify CTA that is the only way to resolve it.
func TestEnableClient_StillPendingVerification_KeepsThatState(t *testing.T) {
	cases := []struct {
		name     string
		mutate   func(*schemas.MCPClientConfig)
		authType schemas.MCPAuthType
	}{
		{name: "per_user_oauth", authType: schemas.MCPAuthTypePerUserOauth},
		{name: "oauth", authType: schemas.MCPAuthTypeOauth},
		{
			// The record decides, not the absence of tools or a stash.
			name:     "per_user_headers with no discovery yet",
			authType: schemas.MCPAuthTypePerUserHeaders,
			mutate: func(c *schemas.MCPClientConfig) {
				c.PendingOAuthConfig = nil
			},
		},
		{
			name:     "token_exchange with no discovery yet",
			authType: schemas.MCPAuthTypeTokenExchange,
			mutate: func(c *schemas.MCPClientConfig) {
				c.PendingOAuthConfig = nil
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
			defer m.checkerManager.StopAll()

			config := newPendingClientConfig("client-enable-pending", tc.authType)
			if tc.mutate != nil {
				tc.mutate(config)
			}
			config.Name = "pendingclientenable" // UpdateClient refuses a hyphenated name
			config.Disabled = true
			putClient(m, &schemas.MCPClientState{
				Name:            config.Name,
				ExecutionConfig: config,
				State:           schemas.MCPConnectionStateDisabled,
				ConnectionInfo:  &schemas.MCPClientConnectionInfo{Type: config.ConnectionType},
			})

			require.NoError(t, editClient(m, config.ID, func(c *schemas.MCPClientConfig) { c.Disabled = false }),
				"enabling must succeed: the client is legitimately enabled, just not authorized yet")

			m.mu.RLock()
			state := m.clientMap[config.ID].State
			disabled := m.clientMap[config.ID].dialed.Disabled
			m.mu.RUnlock()

			assert.Equal(t, schemas.MCPConnectionStatePendingVerification, state,
				"an enabled but never-authorized client is awaiting an admin, not healthy and not broken")
			assert.False(t, disabled, "the enable itself still stands")
		})
	}
}

// TestPerformCheck_PendingVerification_StaysQuiet pins the checker half. A
// client awaiting its one-time admin flow has no credential to check with, so
// a check can only rediscover what is already known and would overwrite the
// state with Unstable, replacing an actionable "authorize this" with a generic
// "something is wrong". Same treatment NeedsReauth already gets.
func TestPerformCheck_PendingVerification_StaysQuiet(t *testing.T) {
	cred := &fakeAdminCredStore{err: errors.New("admin credential unavailable")}
	m := &MCPManager{ctx: context.Background(), credStore: cred, logger: &MockLogger{}, account: newTestAccount(), clientMap: map[string]*clientConn{}}

	config := newPendingClientConfig("client-check-pending", schemas.MCPAuthTypePerUserOauth)
	putClient(m, &schemas.MCPClientState{
		Name:            config.Name,
		ExecutionConfig: config,
		State:           schemas.MCPConnectionStatePendingVerification,
	})

	checker := NewClientConnectionChecker(m, config.ID, time.Minute, false, &MockLogger{})
	next, onSteady := checker.performCheck()

	assert.Equal(t, 0, cred.callCount(), "no discovery may be attempted without the credential the admin has yet to supply")
	assert.Equal(t, schemas.MCPConnectionStatePendingVerification, m.clientMap[config.ID].State)
	assert.True(t, onSteady, "and the timer stays on the relaxed cadence, like NeedsReauth")
	assert.Equal(t, time.Minute, next)
}

// TestSetState_PendingVerification_NotOverwritten guards the same invariant at
// the single writer, so a check already in flight when a client is parked in
// pending_verification cannot land on it afterwards.
func TestSetState_PendingVerification_NotOverwritten(t *testing.T) {
	m := &MCPManager{ctx: context.Background(), logger: &MockLogger{}, account: newTestAccount(), clientMap: map[string]*clientConn{}}
	config := newPendingClientConfig("client-setstate-pending", schemas.MCPAuthTypeOauth)
	putClient(m, &schemas.MCPClientState{
		Name:            config.Name,
		ExecutionConfig: config,
		State:           schemas.MCPConnectionStatePendingVerification,
	})

	checker := NewClientConnectionChecker(m, config.ID, time.Minute, false, &MockLogger{})

	checker.setState(schemas.MCPConnectionStateUnstable, 0, schemas.MCPConnectionFailureStageListTools, errors.New("late failure"))
	assert.Equal(t, schemas.MCPConnectionStatePendingVerification, m.clientMap[config.ID].State)
	assert.Nil(t, m.clientMap[config.ID].LastFailure, "a dropped write must not leave a failure record behind either")

	checker.setState(schemas.MCPConnectionStateHealthy, 0, "", nil)
	assert.Equal(t, schemas.MCPConnectionStatePendingVerification, m.clientMap[config.ID].State,
		"a synthetic success must not silently promote an unauthorized client either")
}

// TestAddClient_TokenExchange_VerifiedWithZeroTools_IsNotReParked pins that a
// verified token-exchange client whose server exposes no tools is not sent
// back through admin verification on reload: the client's record of its admin
// step decides, not how many tools it stored.
func TestAddClient_TokenExchange_VerifiedWithZeroTools_IsNotReParked(t *testing.T) {
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
	t.Cleanup(func() { _ = m.Cleanup() })
	defer m.checkerManager.StopAll()

	config := newPendingClientConfig("client-tokenexchange-zero-tools", schemas.MCPAuthTypeTokenExchange)
	// AddClient validates the name; the sibling tests here bypass it by writing
	// into clientMap directly, so they never needed a conforming one.
	config.Name = "tokenexchangezerotools"
	config.PendingOAuthConfig = nil
	config.PendingVerification = false
	config.TokenExchange = &schemas.MCPTokenExchangeConfig{
		Audience: "https://example.invalid/api",
		ClientID: schemas.NewSecretVar("exchange-app"),
	}
	// What the discovery store holds for a verified server with no tools.
	require.NoError(t, m.discoveryStore.SetDiscovery(context.Background(), config, &schemas.MCPDiscovery{Tools: map[string]schemas.ChatTool{}}))

	require.NoError(t, addClient(context.Background(), m, config))

	m.mu.RLock()
	state := m.clientMap[config.ID].State
	m.mu.RUnlock()

	assert.NotEqual(t, schemas.MCPConnectionStatePendingVerification, state,
		"a verified token-exchange client that simply exposes no tools must not be sent back through admin verification")
}

// TestAwaitsAdminVerification_ReadsTheClientsRecord states the rule directly,
// for every auth type: the client's record of its admin step decides, and
// neither its tools nor an OAuth stash stands in for it.
func TestAwaitsAdminVerification_ReadsTheClientsRecord(t *testing.T) {
	for _, authType := range []schemas.MCPAuthType{
		schemas.MCPAuthTypeOauth, schemas.MCPAuthTypePerUserOauth,
		schemas.MCPAuthTypePerUserHeaders, schemas.MCPAuthTypeTokenExchange,
		schemas.MCPAuthTypeHeaders,
	} {
		t.Run(string(authType), func(t *testing.T) {
			pending := &schemas.MCPClientConfig{AuthType: authType, PendingVerification: true}
			assert.True(t, awaitsAdminVerification(pending), "recorded as pending")

			verified := &schemas.MCPClientConfig{AuthType: authType, PendingOAuthConfig: &schemas.OAuth2Config{}}
			assert.False(t, awaitsAdminVerification(verified), "no tools and a stash do not make a verified client pending")
		})
	}
	assert.False(t, awaitsAdminVerification(nil))
}

// newVerifiedClientConfig builds a client whose one-time admin verification has
// already run: PendingVerification is false, which is the whole of what
// awaitsAdminVerification reads for these auth types.
func newVerifiedClientConfig(id string, authType schemas.MCPAuthType) *schemas.MCPClientConfig {
	config := &schemas.MCPClientConfig{
		ID:               id,
		Name:             "verified" + id,
		AuthType:         authType,
		ConnectionType:   schemas.MCPConnectionTypeHTTP,
		ConnectionString: schemas.NewSecretVar("http://127.0.0.1:0/mcp"),
	}
	if authType == schemas.MCPAuthTypeTokenExchange {
		config.TokenExchange = &schemas.MCPTokenExchangeConfig{
			Audience: "https://example.invalid/api",
			ClientID: schemas.NewSecretVar("exchange-app"),
		}
	}
	if authType == schemas.MCPAuthTypePerUserHeaders {
		config.PerUserHeaderKeys = []string{"x-api-key"}
	}
	return config
}

// TestUpdateClient_VerifiedClientStaysVerified pins that editing a client does
// not un-verify it.
//
// An ordinary edit (renaming the server, changing a timeout) once left a
// verified, healthy client reading as never verified: enabling it parked it
// back in pending_verification, taking away a working client until an admin
// re-verified something they had already verified. The edit is the client's
// record as the caller stores it, and only the admin step changes whether the
// client awaits that step.
func TestUpdateClient_VerifiedClientStaysVerified(t *testing.T) {
	cases := []struct {
		name       string
		authType   schemas.MCPAuthType
		discovered map[string]schemas.ChatTool
	}{
		{
			name:       "per_user_headers",
			authType:   schemas.MCPAuthTypePerUserHeaders,
			discovered: map[string]schemas.ChatTool{"verifiedclient-lookup": {}},
		},
		{
			name:       "token_exchange",
			authType:   schemas.MCPAuthTypeTokenExchange,
			discovered: map[string]schemas.ChatTool{"verifiedclient-lookup": {}},
		},
		{
			// Verified, and the server exposes nothing. Still verified: the
			// record of the admin step decides, not the tools.
			name:       "verified with zero tools",
			authType:   schemas.MCPAuthTypePerUserHeaders,
			discovered: map[string]schemas.ChatTool{},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
			defer m.checkerManager.StopAll()

			config := newVerifiedClientConfig("client", tc.authType)
			putClient(m, &schemas.MCPClientState{
				Name:            config.Name,
				ExecutionConfig: config,
				State:           schemas.MCPConnectionStateHealthy,
				ConnectionInfo:  &schemas.MCPClientConnectionInfo{Type: config.ConnectionType},
			})
			require.NoError(t, m.discoveryStore.SetDiscovery(context.Background(), config, &schemas.MCPDiscovery{Tools: tc.discovered}))
			require.False(t, awaitsAdminVerification(config), "fixture check: the client starts out verified")

			// An ordinary edit: the editable fields change, nothing else.
			require.NoError(t, editClient(m, config.ID, func(c *schemas.MCPClientConfig) { c.ToolExecutionTimeout = 45 * time.Second }))

			m.mu.RLock()
			entry := m.clientMap[config.ID]
			updated := entry.dialed
			pending := entry.pendingVerification
			awaiting := m.awaitingVerification(config.ID, entry)
			m.mu.RUnlock()
			assert.Equal(t, 45*time.Second, updated.ToolExecutionTimeout, "fixture check: the edit itself applied")
			assert.False(t, pending, "an edit must not discard the record that verification ran")
			assert.False(t, awaitsAdminVerification(updated))
			assert.False(t, awaiting, "an edited client is still a verified client")

			// The symptom on this path: disable it, enable it, and it must come
			// back as the working client it was.
			require.NoError(t, editClient(m, config.ID, func(c *schemas.MCPClientConfig) { c.Disabled = true }))
			require.NoError(t, editClient(m, config.ID, func(c *schemas.MCPClientConfig) { c.Disabled = false }))
			m.mu.RLock()
			state := m.clientMap[config.ID].State
			m.mu.RUnlock()
			assert.NotEqual(t, schemas.MCPConnectionStatePendingVerification, state,
				"enabling an edited, verified client must not send it back through admin verification")
		})
	}
}

// TestUpdateClient_ReverifiedToolsReplaceTheOldOnes is the other half of the
// same rule. An update whose request re-ran verification is followed by the
// discovery that run produced, and that is the current truth: the entry is
// built from the updated record, not from the one it replaces, and the new
// discovery replaces the stored one, so no stale tool list is pinned to the
// client.
func TestUpdateClient_ReverifiedToolsReplaceTheOldOnes(t *testing.T) {
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
	defer m.checkerManager.StopAll()

	config := newVerifiedClientConfig("client", schemas.MCPAuthTypePerUserHeaders)
	putClient(m, &schemas.MCPClientState{
		Name:            config.Name,
		ExecutionConfig: config,
		State:           schemas.MCPConnectionStateHealthy,
		ConnectionInfo:  &schemas.MCPClientConnectionInfo{Type: config.ConnectionType},
	})
	require.NoError(t, m.discoveryStore.SetDiscovery(context.Background(), config, &schemas.MCPDiscovery{
		Tools: map[string]schemas.ChatTool{"verifiedclient-old": {}},
	}))

	require.NoError(t, editClient(m, config.ID, func(c *schemas.MCPClientConfig) { c.ToolsToExecute = []string{"*"} }))
	m.SetClientDiscovery(config.ID, &schemas.MCPDiscovery{Tools: map[string]schemas.ChatTool{"verifiedclient-new": {}}})

	m.mu.RLock()
	updated := m.clientMap[config.ID].dialed
	m.mu.RUnlock()
	assert.Same(t, m.config(config.ID), updated, "the entry is built from the record the update carried")
	assert.Equal(t, []string{"verifiedclient-new"}, slices.Sorted(maps.Keys(storedTools(m, config.ID))))
}

// TestUpdateClient_RenameRebindsTheVerifiedTools pins that a per-call client's
// stored discovery follows a rename, keys and all. UpdateClient rebinds that
// discovery to the new name, so the tools are served under the name the client
// has now, and a disable and enable (which keeps a per-call client's discovery)
// does not bring them back under a name the client no longer has.
func TestUpdateClient_RenameRebindsTheVerifiedTools(t *testing.T) {
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
	defer m.checkerManager.StopAll()

	lookup := schemas.ChatTool{Function: &schemas.ChatToolFunction{Name: "verifiedclient-lookup"}}
	config := newVerifiedClientConfig("client", schemas.MCPAuthTypePerUserHeaders)
	putClient(m, &schemas.MCPClientState{
		Name:            config.Name,
		ExecutionConfig: config,
		State:           schemas.MCPConnectionStateHealthy,
		ConnectionInfo:  &schemas.MCPClientConnectionInfo{Type: config.ConnectionType},
	})
	m.discoveryStore.SetDiscovery(context.Background(), config, &schemas.MCPDiscovery{
		Tools: map[string]schemas.ChatTool{"verifiedclient-lookup": lookup},
	})

	require.NoError(t, editClient(m, config.ID, func(c *schemas.MCPClientConfig) { c.Name = "renamedclient" }))

	updated := storedTools(m, config.ID)
	require.Contains(t, updated, "renamedclient-lookup", "the stored discovery follows the rename")
	assert.NotContains(t, updated, "verifiedclient-lookup")
	assert.Equal(t, "renamedclient-lookup", updated["renamedclient-lookup"].Function.Name)
	assert.Equal(t, "verifiedclient-lookup", lookup.Function.Name, "the tool the old config still points at is left as it was")

	// And a disable and enable keeps the tool under the current name.
	require.NoError(t, editClient(m, config.ID, func(c *schemas.MCPClientConfig) { c.Disabled = true }))
	require.NoError(t, editClient(m, config.ID, func(c *schemas.MCPClientConfig) { c.Disabled = false }))
	toolMap := m.discoveryStore.GetDiscovery(context.Background(), config).GetTools()
	assert.Contains(t, toolMap, "renamedclient-lookup")
	assert.NotContains(t, toolMap, "verifiedclient-lookup")
}

// TestSetClientDiscovery_RecordsTheVerificationOnTheConfig pins that a client
// verified while the process is running reads as verified while the process is
// running.
//
// SetClientDiscovery is what the admin verification handlers call once the admin's
// credential has been checked against the upstream: it installs the tools,
// marks the client healthy, and fires the callback that persists those same
// tools to the client's row. The handler records the verification on the row;
// until that row is loaded, the record still says pending, so SetClientDiscovery
// must record the verification on the client's entry, or a server verified a
// moment ago went on reading as never verified: healthy, serving tools, refused
// by every path that consults the predicate, and parked back in
// pending_verification by a disable and enable.
//
// Nothing automatic reaches SetClientDiscovery for a client still awaiting its
// admin (the checker stays quiet for one and a refresh refuses it), so the only
// callers that ever move a pending client here are the admin's own.
func TestSetClientDiscovery_RecordsTheVerificationOnTheConfig(t *testing.T) {
	cases := []struct {
		name     string
		authType schemas.MCPAuthType
		tools    map[string]schemas.ChatTool
		// wantNames is compared rather than the tools themselves: an installed tool
		// carries its cached serialization, which a literal never has.
		wantNames []string
	}{
		{
			name:      "per_user_headers",
			authType:  schemas.MCPAuthTypePerUserHeaders,
			tools:     map[string]schemas.ChatTool{"verifiedclient-lookup": {}},
			wantNames: []string{"verifiedclient-lookup"},
		},
		{
			name:      "token_exchange",
			authType:  schemas.MCPAuthTypeTokenExchange,
			tools:     map[string]schemas.ChatTool{"verifiedclient-lookup": {}},
			wantNames: []string{"verifiedclient-lookup"},
		},
		{
			// A verification that found nothing is still a verification.
			name:      "verified with zero tools",
			authType:  schemas.MCPAuthTypePerUserHeaders,
			tools:     nil,
			wantNames: []string{},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
			defer m.checkerManager.StopAll()

			config := newVerifiedClientConfig("client", tc.authType)
			config.PendingVerification = true
			require.True(t, awaitsAdminVerification(config), "fixture check: the client starts out awaiting its admin")
			putClient(m, &schemas.MCPClientState{
				Name:            config.Name,
				ExecutionConfig: config,
				State:           schemas.MCPConnectionStatePendingVerification,
				ConnectionInfo:  &schemas.MCPClientConnectionInfo{Type: config.ConnectionType},
			})

			// What the verify handlers do once the admin's credential checks out.
			m.SetClientDiscovery(config.ID, &schemas.MCPDiscovery{Tools: tc.tools})

			m.mu.RLock()
			entry := m.clientMap[config.ID]
			state := entry.State
			pending := entry.pendingVerification
			awaiting := m.awaitingVerification(config.ID, entry)
			m.mu.RUnlock()
			require.Equal(t, schemas.MCPConnectionStateHealthy, state, "fixture check: verification marks the client healthy")
			installed := storedTools(m, config.ID)
			require.NotNil(t, installed, "a verification that just ran installs its discovery")
			assert.Equal(t, tc.wantNames, slices.AppendSeq([]string{}, maps.Keys(installed)))
			assert.False(t, pending, "the verification is recorded on the entry the predicate reads")
			assert.False(t, awaiting, "a client verified in this process is verified in this process")

			// Recorded on the entry, never by writing into the record: the record
			// is the caller's, and readers may still hold it.
			assert.True(t, config.PendingVerification, "the record a concurrent reader may still hold is left as it was")

			// The symptom on this path: disable it, enable it, and it must come
			// back as the working client it was.
			require.NoError(t, editClient(m, config.ID, func(c *schemas.MCPClientConfig) { c.Disabled = true }))
			require.NoError(t, editClient(m, config.ID, func(c *schemas.MCPClientConfig) { c.Disabled = false }))
			m.mu.RLock()
			state = m.clientMap[config.ID].State
			m.mu.RUnlock()
			assert.NotEqual(t, schemas.MCPConnectionStatePendingVerification, state,
				"enabling a client verified moments ago must not send it back through admin verification")
		})
	}
}

// TestUpdateClient_KeepsTheClientsVerificationRecord: an edit is not the admin
// step, so it neither clears nor sets the entry's record of it, whatever the
// edited record says. Taking an edit as "verified" un-parked a client still
// waiting for its admin.
func TestUpdateClient_KeepsTheClientsVerificationRecord(t *testing.T) {
	for _, pending := range []bool{true, false} {
		t.Run(fmt.Sprintf("pending=%v", pending), func(t *testing.T) {
			m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
			defer m.checkerManager.StopAll()

			config := newVerifiedClientConfig("client-edit", schemas.MCPAuthTypePerUserHeaders)
			config.Name = "clientedit"
			config.PerUserHeaderKeys = []string{"x-api-key"}
			config.PendingVerification = pending
			state := schemas.MCPConnectionStateHealthy
			if pending {
				state = schemas.MCPConnectionStatePendingVerification
			}
			putClient(m, &schemas.MCPClientState{
				Name:            config.Name,
				ExecutionConfig: config,
				State:           state,
				ConnectionInfo:  &schemas.MCPClientConnectionInfo{Type: config.ConnectionType},
			})

			require.NoError(t, editClient(m, config.ID, func(c *schemas.MCPClientConfig) {
				c.ToolsToExecute = []string{"*"}
				c.PendingVerification = !pending
			}))

			m.mu.RLock()
			updated := m.clientMap[config.ID].dialed
			recorded := m.clientMap[config.ID].pendingVerification
			m.mu.RUnlock()
			assert.Equal(t, []string{"*"}, []string(updated.ToolsToExecute), "fixture check: the edit applied")
			assert.Equal(t, pending, recorded, "only the admin step changes the record")
		})
	}
}

// TestUpdateClientCredentials_RecordsACompletedAdminStep: the config recording
// a client's completed admin step is handed over through the credential update
// (a client with per_user_discovery on has no tools to set instead). A pending
// client moves out of pending_verification. A disabled one stays disabled, but
// is no longer read as pending, so enabling it connects it instead of parking
// it again behind the step it already passed.
func TestUpdateClientCredentials_RecordsACompletedAdminStep(t *testing.T) {
	for _, tc := range []struct {
		name     string
		authType schemas.MCPAuthType
		perUser  bool
		state    schemas.MCPConnectionState
	}{
		{"per_user_discovery pending", schemas.MCPAuthTypePerUserOauth, true, schemas.MCPConnectionStatePendingVerification},
		{"per_user_discovery disabled", schemas.MCPAuthTypePerUserOauth, true, schemas.MCPConnectionStateDisabled},
		{"shared oauth disabled", schemas.MCPAuthTypeOauth, false, schemas.MCPConnectionStateDisabled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
			defer m.checkerManager.StopAll()

			config := newPendingClientConfig("client-verified", tc.authType)
			config.Name = "pendingclientverified" // UpdateClient refuses a hyphenated name
			config.PerUserDiscovery = schemas.Ptr(tc.perUser)
			config.Disabled = tc.state == schemas.MCPConnectionStateDisabled
			putClient(m, &schemas.MCPClientState{
				Name:            config.Name,
				ExecutionConfig: config,
				State:           tc.state,
				ConnectionInfo:  &schemas.MCPClientConnectionInfo{Type: config.ConnectionType},
			})

			require.NoError(t, editClientCredentials(m, config.ID, func(c *schemas.MCPClientConfig) {
				c.PendingOAuthConfig = nil
				c.PendingVerification = false
			}))

			m.mu.RLock()
			entry := m.clientMap[config.ID]
			state := entry.State
			awaiting := m.awaitingVerification(config.ID, entry)
			recorded := entry.pendingVerification
			dialed := entry.dialed
			m.mu.RUnlock()
			assert.False(t, awaiting)
			assert.False(t, recorded, "the entry takes the completed step from the record")
			assert.NotSame(t, config, dialed, "the entry is built from the record that carries the step")
			assert.True(t, config.PendingVerification, "the old record is not written into: readers may still hold it")
			if tc.state == schemas.MCPConnectionStateDisabled {
				assert.Equal(t, schemas.MCPConnectionStateDisabled, state, "the step does not enable it")
				require.NoError(t, editClient(m, config.ID, func(c *schemas.MCPClientConfig) { c.Disabled = false }))
				m.mu.RLock()
				state = m.clientMap[config.ID].State
				m.mu.RUnlock()
			}
			assert.Equal(t, schemas.MCPConnectionStateHealthy, state)
			if tc.perUser {
				assert.Empty(t, storedTools(m, config.ID), "nothing is stored for a client that keeps a discovery per caller")
			}
		})
	}
}

// TestPerUserDiscoveryClient_GetsNoAdminDiscoveryOrChecker: a client with
// per_user_discovery on keeps no admin credential, so nothing may try to
// discover or health-check with one. Enabling it and completing its first
// connection start no checker and run no admin discovery.
func TestPerUserDiscoveryClient_GetsNoAdminDiscoveryOrChecker(t *testing.T) {
	newManager := func(t *testing.T) (*MCPManager, *fakeAdminCredStore, *schemas.MCPClientConfig) {
		cred := &fakeAdminCredStore{err: errors.New("no admin credential is kept")}
		m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), cred, &MockLogger{}, nil)
		t.Cleanup(m.checkerManager.StopAll)
		config := newVerifiedClientConfig("client-per-user", schemas.MCPAuthTypePerUserOauth)
		config.Name = "verifiedclientperuser" // UpdateClient refuses a hyphenated name
		config.PerUserDiscovery = schemas.Ptr(true)
		return m, cred, config
	}
	hasChecker := func(m *MCPManager, id string) bool {
		m.checkerManager.mu.RLock()
		defer m.checkerManager.mu.RUnlock()
		_, ok := m.checkerManager.checkers[id]
		return ok
	}

	t.Run("enable", func(t *testing.T) {
		m, cred, config := newManager(t)
		config.Disabled = true
		putClient(m, &schemas.MCPClientState{Name: config.Name, ExecutionConfig: config, State: schemas.MCPConnectionStateDisabled, ConnectionInfo: &schemas.MCPClientConnectionInfo{Type: config.ConnectionType}})

		require.NoError(t, editClient(m, config.ID, func(c *schemas.MCPClientConfig) { c.Disabled = false }))
		assert.False(t, hasChecker(m, config.ID))
		assert.Zero(t, cred.callCount())
	})

	t.Run("first connection after the admin step", func(t *testing.T) {
		m, cred, config := newManager(t)
		config.PendingVerification = true
		putClient(m, &schemas.MCPClientState{Name: config.Name, ExecutionConfig: config, State: schemas.MCPConnectionStatePendingVerification, ConnectionInfo: &schemas.MCPClientConnectionInfo{Type: config.ConnectionType}})

		require.NoError(t, editClientCredentials(m, config.ID, func(c *schemas.MCPClientConfig) { c.PendingVerification = false }))
		assert.False(t, hasChecker(m, config.ID))
		assert.Zero(t, cred.callCount())
	})

	t.Run("a client without the flag still gets a checker", func(t *testing.T) {
		m, _, config := newManager(t)
		config.PerUserDiscovery = nil
		config.Disabled = true
		putClient(m, &schemas.MCPClientState{Name: config.Name, ExecutionConfig: config, State: schemas.MCPConnectionStateDisabled, ConnectionInfo: &schemas.MCPClientConnectionInfo{Type: config.ConnectionType}})

		require.NoError(t, editClient(m, config.ID, func(c *schemas.MCPClientConfig) { c.Disabled = false }))
		assert.True(t, hasChecker(m, config.ID))
	})
}

// TestUpdateClient_TurningPerUserDiscoveryOnOrOff: an update that turns the flag
// on or off takes the record of the admin step it carries, read back from the
// store, instead of keeping the old one. On, the client keeps no shared tools
// and no checker; off, it is parked for its admin step or, when the record says
// it is verified, checked with an admin credential again. A disabled client
// stays disabled. Turning the flag on takes the shared tools the client had
// published away, so the discovery-change callback hears of it; turning it off
// publishes nothing new, since the client has no shared tools yet.
func TestUpdateClient_TurningPerUserDiscoveryOnOrOff(t *testing.T) {
	hasChecker := func(m *MCPManager, id string) bool {
		m.checkerManager.mu.RLock()
		defer m.checkerManager.mu.RUnlock()
		_, ok := m.checkerManager.checkers[id]
		return ok
	}
	for _, tc := range []struct {
		name        string
		authType    schemas.MCPAuthType
		from, to    bool
		state       schemas.MCPConnectionState
		pending     bool
		wantState   schemas.MCPConnectionState
		wantChecker bool
	}{
		{"on", schemas.MCPAuthTypePerUserHeaders, false, true, schemas.MCPConnectionStateUnstable, false, schemas.MCPConnectionStateHealthy, false},
		{"on, still pending", schemas.MCPAuthTypePerUserHeaders, false, true, schemas.MCPConnectionStatePendingVerification, true, schemas.MCPConnectionStatePendingVerification, false},
		{"on, disabled", schemas.MCPAuthTypePerUserHeaders, false, true, schemas.MCPConnectionStateDisabled, false, schemas.MCPConnectionStateDisabled, false},
		{"off, back to the admin step", schemas.MCPAuthTypePerUserHeaders, true, false, schemas.MCPConnectionStateHealthy, true, schemas.MCPConnectionStatePendingVerification, false},
		{"off, verified", schemas.MCPAuthTypePerUserOauth, true, false, schemas.MCPConnectionStateHealthy, false, schemas.MCPConnectionStateHealthy, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), &fakeAdminCredStore{err: errors.New("no admin credential")}, &MockLogger{}, nil)
			defer m.checkerManager.StopAll()
			config := newVerifiedClientConfig("flip", tc.authType)
			config.PerUserDiscovery = schemas.Ptr(tc.from)
			config.Disabled = tc.state == schemas.MCPConnectionStateDisabled
			var tools map[string]schemas.ChatTool
			if !tc.from {
				tools = map[string]schemas.ChatTool{config.Name + "-search": {Type: schemas.ChatToolTypeFunction, Function: &schemas.ChatToolFunction{Name: config.Name + "-search"}}}
			}
			putClient(m, &schemas.MCPClientState{Name: config.Name, ExecutionConfig: config, State: tc.state, ConnectionInfo: &schemas.MCPClientConnectionInfo{Type: config.ConnectionType}})
			var published []*schemas.MCPDiscovery
			m.SetDiscoveryChangeCallback(func(_, _ string, discovery *schemas.MCPDiscovery) { published = append(published, discovery) })
			shared := *config
			shared.PerUserDiscovery = nil
			if !tc.from {
				require.NoError(t, m.discoveryStore.SetDiscovery(m.ctx, &shared, &schemas.MCPDiscovery{Tools: tools}))
				if tc.state != schemas.MCPConnectionStateDisabled && tc.state != schemas.MCPConnectionStatePendingVerification {
					m.startPerCallChecker(config)
					require.True(t, hasChecker(m, config.ID), "fixture check: a client without the flag is checked")
				}
			}

			// What the manager last published for the client, as it records it.
			m.mu.Lock()
			m.clientMap[config.ID].LastDiscoveryHash = computeDiscoveryHash(m.installedDiscovery(config))
			m.mu.Unlock()

			// As read back from the store.
			require.NoError(t, editClient(m, config.ID, func(c *schemas.MCPClientConfig) {
				c.PerUserDiscovery = schemas.Ptr(tc.to)
				c.PendingVerification = tc.pending
			}))

			m.mu.RLock()
			state := m.clientMap[config.ID].State
			recorded := m.clientMap[config.ID].pendingVerification
			m.mu.RUnlock()
			assert.Equal(t, tc.wantState, state)
			assert.Equal(t, tc.pending, recorded, "the record the update carried")
			assert.Equal(t, tc.wantChecker, hasChecker(m, config.ID))
			assert.Nil(t, m.discoveryStore.GetDiscovery(m.ctx, &shared), "no shared tools are left behind")
			if tc.to {
				require.Len(t, published, 1, "turning the flag on withdraws the published tools")
				assert.Empty(t, published[0].GetTools())
			} else {
				assert.Empty(t, published, "turning the flag off publishes nothing new")
			}
		})
	}
}

// TestReconnectClient_RefusesAClientStillPendingVerification: a client recorded
// as still needing its admin sign-in has no credential to connect with, so a
// reconnect is refused rather than flipping it out of pending_verification.
func TestReconnectClient_RefusesAClientStillPendingVerification(t *testing.T) {
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
	defer m.checkerManager.StopAll()

	config := newPendingClientConfig("client-reconnect-pending", schemas.MCPAuthTypeOauth)
	config.PendingOAuthConfig = nil
	config.NeedsSessionStickiness = schemas.Ptr(true)
	putClient(m, &schemas.MCPClientState{
		Name:            config.Name,
		ExecutionConfig: config,
		State:           schemas.MCPConnectionStatePendingVerification,
		ConnectionInfo:  &schemas.MCPClientConnectionInfo{Type: config.ConnectionType},
	})

	err := m.ReconnectClient(config.ID)
	require.ErrorIs(t, err, schemas.ErrMCPReconnectNotApplicable)
	m.mu.RLock()
	state := m.clientMap[config.ID].State
	m.mu.RUnlock()
	assert.Equal(t, schemas.MCPConnectionStatePendingVerification, state)
}

// TestSetClientDiscovery_VerifyingAPendingClientStartsItsChecker pins that a client
// leaving pending_verification gets the connection checker every other per-call
// client has. AddClient and EnableClient start none for a pending client, since
// there is nothing to check until the admin acts, and the verify handlers
// (verify-headers, verify-exchange, the OAuth bootstrap) only call UpdateClient
// and SetClientDiscovery. Nothing started one there either, so a verified client
// served the tools it was verified with and never synced again until a restart.
func TestSetClientDiscovery_VerifyingAPendingClientStartsItsChecker(t *testing.T) {
	cases := []struct {
		name     string
		authType schemas.MCPAuthType
		pending  func(*schemas.MCPClientConfig)
	}{
		{name: "per_user_headers", authType: schemas.MCPAuthTypePerUserHeaders},
		{name: "token_exchange", authType: schemas.MCPAuthTypeTokenExchange},
		{
			name:     "per_user_oauth",
			authType: schemas.MCPAuthTypePerUserOauth,
			pending:  func(c *schemas.MCPClientConfig) { c.PendingOAuthConfig = &schemas.OAuth2Config{} },
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
			defer m.checkerManager.StopAll()

			config := newVerifiedClientConfig("client", tc.authType)
			config.ToolSyncInterval = 42 * time.Minute
			config.PendingVerification = true
			if tc.pending != nil {
				tc.pending(config)
			}
			require.True(t, awaitsAdminVerification(config), "fixture check: the client starts out awaiting its admin")
			putClient(m, &schemas.MCPClientState{
				Name:            config.Name,
				ExecutionConfig: config,
				State:           schemas.MCPConnectionStatePendingVerification,
				ConnectionInfo:  &schemas.MCPClientConnectionInfo{Type: config.ConnectionType},
			})
			require.Nil(t, registeredChecker(m, config.ID), "fixture check: a pending client has no checker")

			// What the verify handlers do once the admin's credential checks out:
			// hand UpdateClient the reloaded config, then install the discovery.
			tools := map[string]schemas.ChatTool{"verifiedclient-lookup": {}}
			require.NoError(t, editClient(m, config.ID, func(c *schemas.MCPClientConfig) {
				c.PendingOAuthConfig = nil
			}))
			m.SetClientDiscovery(config.ID, &schemas.MCPDiscovery{Tools: tools})

			checker := registeredChecker(m, config.ID)
			require.NotNil(t, checker, "a verified client must get a checker, or its tools never sync again")
			assert.True(t, checkerRunning(checker))
			interval, onSteady := checkerState(checker)
			assert.Equal(t, 42*time.Minute, interval, "the checker syncs on the client's own tool_sync_interval")
			assert.True(t, onSteady, "a client verified a moment ago starts on the steady cadence")
		})
	}
}

// TestSetClientDiscovery_VerifiedClientKeepsItsChecker is the other half: a client
// already past verification keeps the checker it has. SetClientDiscovery also runs
// for a credential update and for AddClient's first discovery, and replacing a
// running checker there would restart its timer for nothing.
func TestSetClientDiscovery_VerifiedClientKeepsItsChecker(t *testing.T) {
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
	defer m.checkerManager.StopAll()

	config := newVerifiedClientConfig("client", schemas.MCPAuthTypePerUserHeaders)
	putClient(m, &schemas.MCPClientState{
		Name:            config.Name,
		ExecutionConfig: config,
		State:           schemas.MCPConnectionStateHealthy,
		ConnectionInfo:  &schemas.MCPClientConnectionInfo{Type: config.ConnectionType},
	})
	running := NewClientConnectionChecker(m, config.ID, time.Hour, true, m.logger)
	m.checkerManager.StartChecking(running)

	m.SetClientDiscovery(config.ID, &schemas.MCPDiscovery{Tools: map[string]schemas.ChatTool{"verifiedclient-lookup": {}}})

	assert.Same(t, running, registeredChecker(m, config.ID))
	assert.True(t, checkerRunning(running))
}

// TestSetClientDiscovery_StartsTheCheckerFromTheClientAsItIsThen: the checker a verified
// client gets is built when it starts, from the client as it is then. The discovery
// callback runs between installing the discovery and starting the checker, and it
// persists, so an edit can land meanwhile: it must not be lost, and a client removed
// and added again in that window keeps the checker it got.
func TestSetClientDiscovery_StartsTheCheckerFromTheClientAsItIsThen(t *testing.T) {
	tools := map[string]schemas.ChatTool{"verifiedclient-lookup": {}}
	discovery := &schemas.MCPDiscovery{Tools: tools}
	// setup registers a pending per_user_headers client with a 42 minute sync interval
	// and hands UpdateClient its reloaded config, as the verify handlers do.
	setup := func(t *testing.T) (*MCPManager, *schemas.MCPClientConfig) {
		m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
		t.Cleanup(m.checkerManager.StopAll)
		config := newVerifiedClientConfig("client", schemas.MCPAuthTypePerUserHeaders)
		config.ToolSyncInterval = 42 * time.Minute
		config.PendingVerification = true
		putClient(m, &schemas.MCPClientState{
			Name:            config.Name,
			ExecutionConfig: config,
			State:           schemas.MCPConnectionStatePendingVerification,
			ConnectionInfo:  &schemas.MCPClientConnectionInfo{Type: config.ConnectionType},
		})
		require.NoError(t, editClient(m, config.ID, func(*schemas.MCPClientConfig) {}))
		return m, config
	}

	t.Run("an edit while the discovery is persisted", func(t *testing.T) {
		m, config := setup(t)
		m.discoveryChangeCallback = func(string, string, *schemas.MCPDiscovery) {
			require.NoError(t, editClient(m, config.ID, func(c *schemas.MCPClientConfig) { c.ToolSyncInterval = 7 * time.Minute }))
		}
		m.SetClientDiscovery(config.ID, discovery)

		checker := registeredChecker(m, config.ID)
		require.NotNil(t, checker)
		interval, _ := checkerState(checker)
		assert.Equal(t, 7*time.Minute, interval, "the checker syncs on the interval the edit set")
	})

	t.Run("the client replaced while the discovery is persisted", func(t *testing.T) {
		m, config := setup(t)
		var replacement *ClientConnectionChecker
		m.discoveryChangeCallback = func(string, string, *schemas.MCPDiscovery) {
			current := m.config(config.ID)
			putClient(m, &schemas.MCPClientState{
				Name:            current.Name,
				ExecutionConfig: current,
				State:           schemas.MCPConnectionStateHealthy,
				ConnectionInfo:  &schemas.MCPClientConnectionInfo{Type: current.ConnectionType},
			})
			replacement = NewClientConnectionChecker(m, config.ID, time.Hour, true, m.logger)
			m.checkerManager.StartChecking(replacement)
		}
		m.SetClientDiscovery(config.ID, discovery)

		assert.Same(t, replacement, registeredChecker(m, config.ID), "the new client keeps its own checker")
		assert.True(t, checkerRunning(replacement))
	})
}
