package lib

import (
	"encoding/json"
	"sync"
	"sync/atomic"
	"time"

	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/valyala/fasthttp"
)

// RecordAuditChange attaches an entity change to the in-flight request so an
// audit layer can record it with a before/after diff. before and after are
// snapshotted to JSON immediately; pass nil for the side that does not exist.
// It costs a JSON marshal per call and is otherwise inert in OSS builds.
// Call it from the request's own goroutine: the append is not synchronized.
func RecordAuditChange(ctx *fasthttp.RequestCtx, eventName, targetType, targetID, targetName string, before, after any) {
	if ctx == nil || eventName == "" {
		return
	}
	change := configstore.AuditChange{
		EventName:  eventName,
		TargetType: targetType,
		TargetID:   targetID,
		TargetName: targetName,
		Before:     AuditSnapshot(before),
		After:      AuditSnapshot(after),
	}
	changes, _ := ctx.UserValue(configstore.AuditChangesUserValueKey).([]configstore.AuditChange)
	ctx.SetUserValue(configstore.AuditChangesUserValueKey, append(changes, change))
}

// AuditSnapshot marshals v for RecordAuditChange, dropping the named top-level
// fields (use it to strip a secret a type's MarshalJSON would otherwise emit).
// Returns nil for nil input or anything that fails to marshal.
func AuditSnapshot(v any, dropFields ...string) json.RawMessage {
	if v == nil {
		return nil
	}
	var data []byte
	if raw, ok := v.(json.RawMessage); ok {
		data = raw
		if len(dropFields) == 0 {
			return raw
		}
	} else {
		var err error
		data, err = json.Marshal(v)
		if err != nil || string(data) == "null" {
			return nil
		}
	}
	if len(dropFields) == 0 {
		return data
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return data
	}
	for _, f := range dropFields {
		delete(fields, f)
	}
	out, err := json.Marshal(fields)
	if err != nil {
		return nil
	}
	return out
}

// startupAuditChanges collects the config.json sections LoadConfig applied over
// the stored config, for an audit layer to record once it is running.
var (
	startupAuditMu      sync.Mutex
	startupAuditChanges []configstore.AuditChange
)

// lastConfigFileAppliedNano is the wall clock (unix ns) of the latest markConfigFileApplied call in this
// process, 0 when LoadConfig has applied no section. It is kept after DrainStartupAuditChanges clears the list.
var lastConfigFileAppliedNano atomic.Int64

// LastConfigFileAppliedAt returns when LoadConfig last applied config.json over the stored config in this
// process, and false when it did not. A load without a config store has no stored config and never counts. With
// source_of_truth "config.json" every other load applies the file. In split mode it covers the client
// (mcp.tool_manager_config included), providers, mcp and governance sections, and a section whose hash still
// matches the store does not count.
func LastConfigFileAppliedAt() (time.Time, bool) {
	nano := lastConfigFileAppliedNano.Load()
	if nano == 0 {
		return time.Time{}, false
	}
	return time.Unix(0, nano), true
}

// markConfigFileApplied records now as the time LoadConfig last applied config.json over the stored config. Call
// it once the section is stored, so a section that validation or the store refused does not count.
func markConfigFileApplied() {
	lastConfigFileAppliedNano.Store(time.Now().UnixNano())
}

// noteConfigFileApplied records that LoadConfig synced a config.json section
// over the stored copy. section is e.g. "client", "provider", "mcp_client".
func noteConfigFileApplied(section, targetID string) {
	startupAuditMu.Lock()
	defer startupAuditMu.Unlock()
	startupAuditChanges = append(startupAuditChanges, configstore.AuditChange{
		EventName:  "config.file_applied",
		TargetType: section,
		TargetID:   targetID,
		TargetName: targetID,
	})
}

// DrainStartupAuditChanges returns and clears the config.json syncs recorded
// since the last call.
func DrainStartupAuditChanges() []configstore.AuditChange {
	startupAuditMu.Lock()
	defer startupAuditMu.Unlock()
	out := startupAuditChanges
	startupAuditChanges = nil
	return out
}
