package tables

import (
	"github.com/maximhq/bifrost/core/schemas"
)

// Log tables whose stored objects carry configurable tags.
const (
	ObjectTagTableLogs      = "logs"
	ObjectTagTableMCPLogs   = "mcp_logs"
	ObjectTagTableAgentLogs = "agent_logs"
	ObjectTagTableRelayLogs = "relay_logs"
)

// ObjectTagTables lists every table ObjectStorageTags accepts, in display order.
var ObjectTagTables = []string{ObjectTagTableLogs, ObjectTagTableMCPLogs, ObjectTagTableAgentLogs, ObjectTagTableRelayLogs}

// ObjectStorageTagSpec is one tag on a stored log object: its value comes from a log field or from Value.
type ObjectStorageTagSpec struct {
	Key   string             `json:"key"`
	Field string             `json:"field,omitempty"`
	Value *schemas.SecretVar `json:"value,omitempty"`
}

// ObjectStorageTags maps a log table to the tags its objects carry; a table left out keeps the default tags.
type ObjectStorageTags map[string][]ObjectStorageTagSpec
