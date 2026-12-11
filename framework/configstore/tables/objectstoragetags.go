package tables

import (
	"encoding/json"
	"strings"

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

// storedObjectStorageTagSpec is ObjectStorageTagSpec as the database keeps it. Value is a plain string: the
// literal, or the reference for a value read from an env var or a secret. A literal that itself looks like a
// reference is stored in SecretVar's object form with an explicit plain_text type, since the string form
// would be read back as a reference.
type storedObjectStorageTagSpec struct {
	Key   string `json:"key"`
	Field string `json:"field,omitempty"`
	Value any    `json:"value,omitempty"`
}

// typedLiteral is the stored form of a literal value that the string form would misread as a reference.
type typedLiteral struct {
	Value string             `json:"value"`
	Type  schemas.SecretType `json:"type"`
}

func storedObjectTagValue(v *schemas.SecretVar) any {
	if v == nil {
		return nil
	}
	text := schemas.SecretVarAsString(v)
	if text == "" {
		return nil
	}
	if !v.IsFromSecret() && (strings.HasPrefix(text, "env.") || strings.HasPrefix(text, "vault.")) {
		return typedLiteral{Value: text, Type: schemas.SecretTypePlainText}
	}
	return text
}

// StorageJSON encodes the tags for the config database without the values that references resolve to.
func (t ObjectStorageTags) StorageJSON() (string, error) {
	stored := make(map[string][]storedObjectStorageTagSpec, len(t))
	for table, specs := range t {
		out := make([]storedObjectStorageTagSpec, len(specs))
		for i, spec := range specs {
			out[i] = storedObjectStorageTagSpec{Key: spec.Key, Field: spec.Field, Value: storedObjectTagValue(spec.Value)}
		}
		stored[table] = out
	}
	data, err := json.Marshal(stored)
	if err != nil {
		return "", err
	}
	return string(data), nil
}
