package lib

import (
	"context"
	"fmt"
	"strings"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/providers/gemini"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/jobaccounting"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/plugins/routing"
)

const (
	// GenAIUploadKeyPrefix starts every GenAI resumable upload ID, which is also its key in
	// SharedTables.GenAIUploads.
	GenAIUploadKeyPrefix = "genai_upload_session:"
	// RealtimeKeyPrefix starts the key of every realtime client secret mapping.
	RealtimeKeyPrefix = "realtime:ephemeral-key:"
	// RealtimeCallOwnerPrefix starts the key of every passthrough realtime call's owner, followed by
	// the provider name, "/" and the call ID the provider answered with.
	RealtimeCallOwnerPrefix = "realtime:call-owner:"
)

// SharedTables are the live-store tables that keep state one request leaves for later ones:
// session bindings, routing's warm coordination, poll leases, pending uploads, realtime client
// secrets and the owners of passthrough realtime calls. Every table keeps write times, and every
// key in one starts with the prefix its consumer writes under. All are created once at config
// load, before anything writes them, and outlive plugin reloads.
type SharedTables struct {
	// Sessions holds session state: core's route and key bindings and the routing plugin's
	// complexity tiers, all under bifrost.SessionStateKeyPrefix.
	Sessions *livestore.Table[string, string]
	// Warm holds the routing plugin's semantic exemplar warm claims and results.
	Warm *livestore.Table[string, string]
	// BatchPollLeases, VideoPollLeases, InteractionPollLeases and ResponsePollLeases hold each
	// job's poll lease, so one poller works a job at a time, one table per job kind.
	BatchPollLeases       *livestore.Table[string, jobaccounting.PollLease]
	VideoPollLeases       *livestore.Table[string, jobaccounting.PollLease]
	InteractionPollLeases *livestore.Table[string, jobaccounting.PollLease]
	ResponsePollLeases    *livestore.Table[string, jobaccounting.PollLease]
	// GenAIUploads holds a GenAI resumable upload between its start and its data, keyed by the
	// upload ID.
	GenAIUploads *livestore.Table[string, *gemini.GeminiResumableUploadSession]
	// RealtimeKeys maps the realtime client secrets Bifrost mints to what each stands for.
	RealtimeKeys *livestore.Table[string, RealtimeKeyMapping]
	// RealtimeCallOwners maps a passthrough realtime call to the caller that signaled it, so only
	// that caller may attach the call's sideband, on the provider key the call was opened with.
	RealtimeCallOwners *livestore.Table[string, RealtimeCallOwner]
	// RealtimeCallResponses holds the responses of passthrough realtime calls that were metered, keyed by
	// the call's owner key, "/" and the response ID, so a call's sidebands meter each response once. The
	// value is the refusal metering it ended in, nil for none, which every sideband of the call gets.
	RealtimeCallResponses *livestore.Table[string, *schemas.BifrostError]
}

// RealtimeKeyMapping is what a realtime client secret Bifrost minted stands for: the key it was
// minted on, the virtual key that asked for it and the provider's own secret.
type RealtimeKeyMapping struct {
	KeyID         string `json:"key_id,omitempty"`
	VirtualKey    string `json:"virtual_key,omitempty"`
	ProviderToken string `json:"provider_token,omitempty"`
}

// RealtimeCallOwner is who signaled a passthrough realtime call and what it was opened with. Caller is
// a virtual key, a user, the caller's own provider key, or the peer address when none is known. KeyID
// is the provider key, which the call's sideband must use, since the upstream accepts it only from the
// call's own project. Model is the model the caller named, which an attach must name too, and
// UpstreamModel what it stood for on that key: the call's sideband is dialed and metered on it even
// when an alias was changed since. Like a client secret's mapping it only names the caller, who is
// admitted again on every attach, so it carries no caller label: a change to the caller's key must not
// cut the caller off a call still running.
type RealtimeCallOwner struct {
	Caller        string `json:"caller"`
	KeyID         string `json:"key_id,omitempty"`
	Model         string `json:"model"`
	UpstreamModel string `json:"upstream_model"`
}

// The names of the shared tables this package owns. A process has one set, so the names are fixed.
const (
	sessionStateTable          = "session_state"
	genaiUploadSessionsTable   = "genai_upload_sessions"
	realtimeEphemeralKeysTable = "realtime_ephemeral_keys"
	realtimeCallOwnersTable    = "realtime_call_owners"
	realtimeCallResponsesTable = "realtime_call_responses"
)

// UnmarshalJSON reads a mapping from JSON: the object this version writes, each field trimmed, or
// the bare key ID string earlier versions wrote.
func (m *RealtimeKeyMapping) UnmarshalJSON(raw []byte) error {
	var keyID string
	if err := sonic.Unmarshal(raw, &keyID); err == nil {
		*m = RealtimeKeyMapping{KeyID: strings.TrimSpace(keyID)}
		return nil
	}
	type fields RealtimeKeyMapping
	var f fields
	if err := sonic.Unmarshal(raw, &f); err != nil {
		return err
	}
	*m = RealtimeKeyMapping{
		KeyID:         strings.TrimSpace(f.KeyID),
		VirtualKey:    strings.TrimSpace(f.VirtualKey),
		ProviderToken: strings.TrimSpace(f.ProviderToken),
	}
	return nil
}

// newSharedTables creates every shared table on live.
func newSharedTables(ctx context.Context, live *livestore.Store) (*SharedTables, error) {
	if live == nil {
		return nil, fmt.Errorf("shared tables: %w", livestore.ErrNoLiveStore)
	}
	t := &SharedTables{}
	var err error
	if t.Sessions, err = live.NewTable[string, string](ctx, sessionStateTable, livestore.WithWriteTimes()); err != nil {
		return nil, err
	}
	if t.Warm, err = live.NewTable[string, string](ctx, routing.ComplexityWarmTable, livestore.WithWriteTimes()); err != nil {
		return nil, err
	}
	if t.BatchPollLeases, err = live.NewTable[string, jobaccounting.PollLease](ctx, jobaccounting.PollLeaseTable(jobaccounting.ProviderJobKindBatch), livestore.WithWriteTimes()); err != nil {
		return nil, err
	}
	if t.VideoPollLeases, err = live.NewTable[string, jobaccounting.PollLease](ctx, jobaccounting.PollLeaseTable(jobaccounting.ProviderJobKindVideo), livestore.WithWriteTimes()); err != nil {
		return nil, err
	}
	if t.InteractionPollLeases, err = live.NewTable[string, jobaccounting.PollLease](ctx, jobaccounting.PollLeaseTable(jobaccounting.ProviderJobKindInteraction), livestore.WithWriteTimes()); err != nil {
		return nil, err
	}
	if t.ResponsePollLeases, err = live.NewTable[string, jobaccounting.PollLease](ctx, jobaccounting.PollLeaseTable(jobaccounting.ProviderJobKindResponse), livestore.WithWriteTimes()); err != nil {
		return nil, err
	}
	if t.GenAIUploads, err = live.NewTable[string, *gemini.GeminiResumableUploadSession](ctx, genaiUploadSessionsTable, livestore.WithWriteTimes()); err != nil {
		return nil, err
	}
	if t.RealtimeCallOwners, err = live.NewTable[string, RealtimeCallOwner](ctx, realtimeCallOwnersTable, livestore.WithWriteTimes()); err != nil {
		return nil, err
	}
	if t.RealtimeCallResponses, err = live.NewTable[string, *schemas.BifrostError](ctx, realtimeCallResponsesTable, livestore.WithWriteTimes()); err != nil {
		return nil, err
	}
	if t.RealtimeKeys, err = live.NewTable[string, RealtimeKeyMapping](ctx, realtimeEphemeralKeysTable, livestore.WithWriteTimes()); err != nil {
		return nil, err
	}
	return t, nil
}
