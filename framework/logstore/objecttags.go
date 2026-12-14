package logstore

import (
	"fmt"
	"strings"
	"sync/atomic"
	"unicode"
	"unicode/utf16"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/objectstore"
)

// S3 limits for object tags. S3 stores tags as UTF-16, so lengths count UTF-16 positions: a character
// outside the Basic Multilingual Plane takes two.
const (
	MaxObjectTagsPerObject = 10
	maxObjectTagKeyLen     = 128
	maxObjectTagValueLen   = 256
)

// objectTagLen is s's length as S3 counts it, in UTF-16 positions.
func objectTagLen(s string) int {
	n := 0
	for _, r := range s {
		n += utf16.RuneLen(r)
	}
	return n
}

// truncateObjectTag cuts s to at most maxLen UTF-16 positions, never splitting a character.
func truncateObjectTag(s string, maxLen int) string {
	n := 0
	for i, r := range s {
		w := utf16.RuneLen(r)
		if n+w > maxLen {
			return s[:i]
		}
		n += w
	}
	return s
}

// objectTagField reads one tag value from a log row; "" leaves the tag off.
type objectTagField[T any] struct {
	name       string
	enterprise bool
	get        func(*T) string
}

// compiledObjectTag is a validated tag spec ready to apply to a row.
type compiledObjectTag[T any] struct {
	key    string
	static string
	get    func(*T) string
}

// ObjectTagSet holds the compiled tags for each log table.
type ObjectTagSet struct {
	logs  []compiledObjectTag[Log]
	mcp   []compiledObjectTag[MCPToolLog]
	agent []compiledObjectTag[AgentLog]
	relay []compiledObjectTag[RelayLog]
}

// ObjectTagFieldInfo describes a field a tag can read, for the settings UI.
type ObjectTagFieldInfo struct {
	Name       string `json:"name"`
	Enterprise bool   `json:"enterprise,omitempty"`
}

// ObjectTagTableCatalog lists a table's tag fields and its default tags.
type ObjectTagTableCatalog struct {
	Fields   []ObjectTagFieldInfo          `json:"fields"`
	Defaults []tables.ObjectStorageTagSpec `json:"defaults"`
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func boolTag(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

func hasErrorTag(status string) string {
	return boolTag(status == "error")
}

const objectTagDateLayout = "2006-01-02"

var logTagFields = []objectTagField[Log]{
	{name: "provider", get: func(l *Log) string { return l.Provider }},
	{name: "model", get: func(l *Log) string { return l.Model }},
	{name: "status", get: func(l *Log) string { return l.Status }},
	{name: "object_type", get: func(l *Log) string { return l.Object }},
	{name: "virtual_key_id", get: func(l *Log) string { return deref(l.VirtualKeyID) }},
	{name: "virtual_key_name", get: func(l *Log) string { return deref(l.VirtualKeyName) }},
	{name: "selected_key_id", get: func(l *Log) string { return l.SelectedKeyID }},
	{name: "selected_key_name", get: func(l *Log) string { return l.SelectedKeyName }},
	{name: "routing_rule_id", get: func(l *Log) string { return deref(l.RoutingRuleID) }},
	{name: "routing_rule_name", get: func(l *Log) string { return deref(l.RoutingRuleName) }},
	{name: "model_router_id", get: func(l *Log) string { return deref(l.ModelRouterID) }},
	{name: "model_router_name", get: func(l *Log) string { return deref(l.ModelRouterName) }},
	{name: "alias", get: func(l *Log) string { return deref(l.Alias) }},
	{name: "app", get: func(l *Log) string { return deref(l.App) }},
	{name: "stream", get: func(l *Log) string { return boolTag(l.Stream) }},
	{name: "has_error", get: func(l *Log) string { return hasErrorTag(l.Status) }},
	{name: "date", get: func(l *Log) string { return l.Timestamp.UTC().Format(objectTagDateLayout) }},
	{name: "team_id", get: func(l *Log) string { return deref(l.TeamID) }},
	{name: "team_name", get: func(l *Log) string { return deref(l.TeamName) }},
	{name: "customer_id", get: func(l *Log) string { return deref(l.CustomerID) }},
	{name: "customer_name", get: func(l *Log) string { return deref(l.CustomerName) }},
	{name: "user_id", enterprise: true, get: func(l *Log) string { return deref(l.UserID) }},
	{name: "user_name", enterprise: true, get: func(l *Log) string { return deref(l.UserName) }},
	{name: "business_unit_id", enterprise: true, get: func(l *Log) string { return deref(l.BusinessUnitID) }},
	{name: "business_unit_name", enterprise: true, get: func(l *Log) string { return deref(l.BusinessUnitName) }},
	{name: "project_id", enterprise: true, get: func(l *Log) string { return deref(l.ProjectID) }},
	{name: "project_name", enterprise: true, get: func(l *Log) string { return deref(l.ProjectName) }},
}

var mcpTagFields = []objectTagField[MCPToolLog]{
	{name: "tool_name", get: func(l *MCPToolLog) string { return l.ToolName }},
	{name: "server_label", get: func(l *MCPToolLog) string { return l.ServerLabel }},
	{name: "status", get: func(l *MCPToolLog) string { return l.Status }},
	{name: "virtual_key_id", get: func(l *MCPToolLog) string { return deref(l.VirtualKeyID) }},
	{name: "virtual_key_name", get: func(l *MCPToolLog) string { return deref(l.VirtualKeyName) }},
	{name: "app", get: func(l *MCPToolLog) string { return deref(l.App) }},
	{name: "has_error", get: func(l *MCPToolLog) string { return hasErrorTag(l.Status) }},
	{name: "date", get: func(l *MCPToolLog) string { return l.Timestamp.UTC().Format(objectTagDateLayout) }},
	{name: "team_id", get: func(l *MCPToolLog) string { return deref(l.TeamID) }},
	{name: "team_name", get: func(l *MCPToolLog) string { return deref(l.TeamName) }},
	{name: "customer_id", get: func(l *MCPToolLog) string { return deref(l.CustomerID) }},
	{name: "customer_name", get: func(l *MCPToolLog) string { return deref(l.CustomerName) }},
	{name: "user_id", enterprise: true, get: func(l *MCPToolLog) string { return deref(l.UserID) }},
	{name: "user_name", enterprise: true, get: func(l *MCPToolLog) string { return deref(l.UserName) }},
	{name: "business_unit_id", enterprise: true, get: func(l *MCPToolLog) string { return deref(l.BusinessUnitID) }},
	{name: "business_unit_name", enterprise: true, get: func(l *MCPToolLog) string { return deref(l.BusinessUnitName) }},
	{name: "project_id", enterprise: true, get: func(l *MCPToolLog) string { return deref(l.ProjectID) }},
	{name: "project_name", enterprise: true, get: func(l *MCPToolLog) string { return deref(l.ProjectName) }},
}

var agentTagFields = []objectTagField[AgentLog]{
	{name: "agent_name", get: func(l *AgentLog) string { return l.AgentName }},
	{name: "operation", get: func(l *AgentLog) string { return l.Operation }},
	{name: "record_kind", get: func(l *AgentLog) string { return l.RecordKind }},
	{name: "status", get: func(l *AgentLog) string { return l.Status }},
	{name: "virtual_key_id", get: func(l *AgentLog) string { return deref(l.VirtualKeyID) }},
	{name: "virtual_key_name", get: func(l *AgentLog) string { return deref(l.VirtualKeyName) }},
	{name: "has_error", get: func(l *AgentLog) string { return hasErrorTag(l.Status) }},
	{name: "date", get: func(l *AgentLog) string { return l.Timestamp.UTC().Format(objectTagDateLayout) }},
	{name: "team_id", get: func(l *AgentLog) string { return deref(l.TeamID) }},
	{name: "team_name", get: func(l *AgentLog) string { return deref(l.TeamName) }},
	{name: "customer_id", get: func(l *AgentLog) string { return deref(l.CustomerID) }},
	{name: "customer_name", get: func(l *AgentLog) string { return deref(l.CustomerName) }},
	{name: "user_id", enterprise: true, get: func(l *AgentLog) string { return deref(l.UserID) }},
	{name: "user_name", enterprise: true, get: func(l *AgentLog) string { return deref(l.UserName) }},
	{name: "business_unit_id", enterprise: true, get: func(l *AgentLog) string { return deref(l.BusinessUnitID) }},
	{name: "business_unit_name", enterprise: true, get: func(l *AgentLog) string { return deref(l.BusinessUnitName) }},
	{name: "project_id", enterprise: true, get: func(l *AgentLog) string { return deref(l.ProjectID) }},
	{name: "project_name", enterprise: true, get: func(l *AgentLog) string { return deref(l.ProjectName) }},
}

var relayTagFields = []objectTagField[RelayLog]{
	{name: "relay_name", get: func(l *RelayLog) string { return l.RelayName }},
	{name: "kind", get: func(l *RelayLog) string { return l.Kind }},
	{name: "status", get: func(l *RelayLog) string { return l.Status }},
	{name: "method", get: func(l *RelayLog) string { return l.Method }},
	{name: "model", get: func(l *RelayLog) string { return l.Model }},
	{name: "app", get: func(l *RelayLog) string { return deref(l.App) }},
	{name: "virtual_key_id", get: func(l *RelayLog) string { return deref(l.VirtualKeyID) }},
	{name: "virtual_key_name", get: func(l *RelayLog) string { return deref(l.VirtualKeyName) }},
	{name: "has_error", get: func(l *RelayLog) string { return hasErrorTag(l.Status) }},
	{name: "date", get: func(l *RelayLog) string { return l.Timestamp.UTC().Format(objectTagDateLayout) }},
	{name: "team_id", get: func(l *RelayLog) string { return deref(l.TeamID) }},
	{name: "team_name", get: func(l *RelayLog) string { return deref(l.TeamName) }},
	{name: "customer_id", get: func(l *RelayLog) string { return deref(l.CustomerID) }},
	{name: "customer_name", get: func(l *RelayLog) string { return deref(l.CustomerName) }},
	{name: "user_id", enterprise: true, get: func(l *RelayLog) string { return deref(l.UserID) }},
	{name: "user_name", enterprise: true, get: func(l *RelayLog) string { return deref(l.UserName) }},
	{name: "business_unit_id", enterprise: true, get: func(l *RelayLog) string { return deref(l.BusinessUnitID) }},
	{name: "business_unit_name", enterprise: true, get: func(l *RelayLog) string { return deref(l.BusinessUnitName) }},
	{name: "project_id", enterprise: true, get: func(l *RelayLog) string { return deref(l.ProjectID) }},
	{name: "project_name", enterprise: true, get: func(l *RelayLog) string { return deref(l.ProjectName) }},
}

// Default tags per table: the fixed set every object carried before tags were configurable.
var defaultObjectTagFields = map[string][]string{
	tables.ObjectTagTableLogs:      {"provider", "model", "status", "object_type", "virtual_key_id", "selected_key_id", "model_router_id", "stream", "has_error", "date"},
	tables.ObjectTagTableMCPLogs:   {"tool_name", "server_label", "status", "virtual_key_id", "has_error", "date"},
	tables.ObjectTagTableAgentLogs: {"agent_name", "operation", "record_kind", "status", "virtual_key_id", "has_error", "date"},
	tables.ObjectTagTableRelayLogs: {"relay_name", "kind", "status", "virtual_key_id", "has_error", "date"},
}

// DefaultObjectStorageTags returns a table's default tag specs.
func DefaultObjectStorageTags(table string) []tables.ObjectStorageTagSpec {
	fields := defaultObjectTagFields[table]
	specs := make([]tables.ObjectStorageTagSpec, len(fields))
	for i, f := range fields {
		specs[i] = tables.ObjectStorageTagSpec{Key: f, Field: f}
	}
	return specs
}

func fieldInfos[T any](fields []objectTagField[T]) []ObjectTagFieldInfo {
	out := make([]ObjectTagFieldInfo, len(fields))
	for i, f := range fields {
		out[i] = ObjectTagFieldInfo{Name: f.name, Enterprise: f.enterprise}
	}
	return out
}

// ObjectStorageTagCatalog returns, per table, the fields a tag can read and the default tags.
func ObjectStorageTagCatalog() map[string]ObjectTagTableCatalog {
	return map[string]ObjectTagTableCatalog{
		tables.ObjectTagTableLogs:      {Fields: fieldInfos(logTagFields), Defaults: DefaultObjectStorageTags(tables.ObjectTagTableLogs)},
		tables.ObjectTagTableMCPLogs:   {Fields: fieldInfos(mcpTagFields), Defaults: DefaultObjectStorageTags(tables.ObjectTagTableMCPLogs)},
		tables.ObjectTagTableAgentLogs: {Fields: fieldInfos(agentTagFields), Defaults: DefaultObjectStorageTags(tables.ObjectTagTableAgentLogs)},
		tables.ObjectTagTableRelayLogs: {Fields: fieldInfos(relayTagFields), Defaults: DefaultObjectStorageTags(tables.ObjectTagTableRelayLogs)},
	}
}

// isObjectTagRune reports whether r is allowed in an S3 tag: letters, digits, spaces and + - = . _ : / @.
func isObjectTagRune(r rune) bool {
	if unicode.IsLetter(r) || unicode.IsDigit(r) || r == ' ' {
		return true
	}
	return strings.ContainsRune("+-=._:/@", r)
}

// sanitizeObjectTagValue replaces characters S3 rejects and caps the length, so a log field never fails an upload.
func sanitizeObjectTagValue(s string) string {
	clean := strings.Map(func(r rune) rune {
		if isObjectTagRune(r) {
			return r
		}
		return '_'
	}, s)
	return truncateObjectTag(clean, maxObjectTagValueLen)
}

func validateObjectTagText(what, s string, maxLen int) error {
	if n := objectTagLen(s); n > maxLen {
		return fmt.Errorf("%s is %d characters, the limit is %d (S3 counts characters outside the Basic Multilingual Plane twice)", what, n, maxLen)
	}
	for _, r := range s {
		if !isObjectTagRune(r) {
			return fmt.Errorf("%s contains %q; only letters, digits, spaces and + - = . _ : / @ are allowed", what, r)
		}
	}
	return nil
}

// objectTagValueRef is the reference a static value was written as, for messages.
func objectTagValueRef(v *schemas.SecretVar) string {
	if v.IsFromEnv() {
		return v.GetRawRef()
	}
	return v.GetValue()
}

func compileTable[T any](table string, specs []tables.ObjectStorageTagSpec, fields []objectTagField[T], strict bool, warn func(string)) ([]compiledObjectTag[T], error) {
	if len(specs) > MaxObjectTagsPerObject {
		return nil, fmt.Errorf("%s has %d tags, the limit is %d", table, len(specs), MaxObjectTagsPerObject)
	}
	byName := make(map[string]func(*T) string, len(fields))
	for _, f := range fields {
		byName[f.name] = f.get
	}
	seen := make(map[string]struct{}, len(specs))
	azureNames := make(map[string]string, len(specs))
	out := make([]compiledObjectTag[T], 0, len(specs))
	for i, spec := range specs {
		key := strings.TrimSpace(spec.Key)
		where := fmt.Sprintf("%s tag %d", table, i+1)
		if key == "" {
			return nil, fmt.Errorf("%s has no key", where)
		}
		where = fmt.Sprintf("%s tag %q", table, key)
		if err := validateObjectTagText(where+" key", key, maxObjectTagKeyLen); err != nil {
			return nil, err
		}
		if strings.HasPrefix(strings.ToLower(key), "aws:") {
			return nil, fmt.Errorf("%s: keys starting with aws: are reserved by AWS", where)
		}
		if _, dup := seen[key]; dup {
			return nil, fmt.Errorf("%s is listed more than once", where)
		}
		seen[key] = struct{}{}
		// Azure stores tags as metadata, whose names allow fewer characters and ignore case, so two keys
		// that map to one name there would leave one tag off the blob.
		azureName := strings.ToLower(objectstore.AzureMetadataName(key))
		if other, clash := azureNames[azureName]; clash {
			return nil, fmt.Errorf("%s: %q and %q become the same Azure metadata name %q; rename one", where, key, other, azureName)
		}
		azureNames[azureName] = key

		hasValue := spec.Value != nil && (spec.Value.GetValue() != "" || spec.Value.GetRawRef() != "")
		switch {
		case spec.Field != "" && hasValue:
			return nil, fmt.Errorf("%s sets both field and value; set one", where)
		case spec.Field != "":
			get, ok := byName[spec.Field]
			if !ok {
				return nil, fmt.Errorf("%s: unknown field %q", where, spec.Field)
			}
			out = append(out, compiledObjectTag[T]{key: key, get: get})
		case hasValue:
			if spec.Value.IsFromVault() {
				return nil, fmt.Errorf("%s: vault references are not supported, use a literal or env.VAR", where)
			}
			value := spec.Value.GetValue()
			if value == "" {
				// The env var is unset on this node.
				if strict {
					return nil, fmt.Errorf("%s: %s is not set", where, spec.Value.GetRawRef())
				}
				warn(fmt.Sprintf("%s: %s is not set on this node, the tag is left off", where, spec.Value.GetRawRef()))
				continue
			}
			if err := validateObjectTagText(fmt.Sprintf("%s value %q", where, objectTagValueRef(spec.Value)), value, maxObjectTagValueLen); err != nil {
				if strict || !spec.Value.IsFromEnv() {
					return nil, err
				}
				warn(err.Error() + "; invalid characters are replaced with _")
				value = sanitizeObjectTagValue(value)
			}
			out = append(out, compiledObjectTag[T]{key: key, static: value})
		default:
			return nil, fmt.Errorf("%s needs a field or a value", where)
		}
	}
	return out, nil
}

func compileTableOrDefault[T any](cfg tables.ObjectStorageTags, table string, fields []objectTagField[T], strict bool, warn func(string)) ([]compiledObjectTag[T], error) {
	specs, ok := cfg[table]
	if !ok {
		specs = DefaultObjectStorageTags(table)
	}
	return compileTable(table, specs, fields, strict, warn)
}

func compileObjectTags(cfg tables.ObjectStorageTags, strict bool, warn func(string)) (*ObjectTagSet, error) {
	for table := range cfg {
		if _, ok := defaultObjectTagFields[table]; !ok {
			return nil, fmt.Errorf("unknown table %q; use one of %s", table, strings.Join(tables.ObjectTagTables, ", "))
		}
	}
	set := &ObjectTagSet{}
	var err error
	if set.logs, err = compileTableOrDefault(cfg, tables.ObjectTagTableLogs, logTagFields, strict, warn); err != nil {
		return nil, err
	}
	if set.mcp, err = compileTableOrDefault(cfg, tables.ObjectTagTableMCPLogs, mcpTagFields, strict, warn); err != nil {
		return nil, err
	}
	if set.agent, err = compileTableOrDefault(cfg, tables.ObjectTagTableAgentLogs, agentTagFields, strict, warn); err != nil {
		return nil, err
	}
	if set.relay, err = compileTableOrDefault(cfg, tables.ObjectTagTableRelayLogs, relayTagFields, strict, warn); err != nil {
		return nil, err
	}
	return set, nil
}

// ValidateObjectStorageTags checks a tag config as a save would, including that every env.VAR is set on this node.
func ValidateObjectStorageTags(cfg tables.ObjectStorageTags) error {
	_, err := compileObjectTags(cfg, true, func(string) {})
	return err
}

// CheckObjectStorageTags checks a tag config as ApplyObjectStorageTags would, without applying it: an env.VAR
// unset on this node passes, since another node may hold it, while everything Apply rejects is rejected here.
func CheckObjectStorageTags(cfg tables.ObjectStorageTags) error {
	_, err := compileObjectTags(cfg, false, func(string) {})
	return err
}

var (
	defaultObjectTagSet = mustCompileDefaults()
	activeObjectTags    atomic.Pointer[ObjectTagSet]
)

func mustCompileDefaults() *ObjectTagSet {
	set, err := compileObjectTags(nil, true, func(string) {})
	if err != nil {
		panic(err)
	}
	return set
}

// ApplyObjectStorageTags makes cfg live for later uploads; an env.VAR unset on this node drops its tag with a warning.
func ApplyObjectStorageTags(cfg tables.ObjectStorageTags, logger schemas.Logger) error {
	set, err := compileObjectTags(cfg, false, func(msg string) {
		if logger != nil {
			logger.Warn("object storage tags: %s", msg)
		}
	})
	if err != nil {
		return err
	}
	activeObjectTags.Store(set)
	return nil
}

func currentObjectTags() *ObjectTagSet {
	if set := activeObjectTags.Load(); set != nil {
		return set
	}
	return defaultObjectTagSet
}

func applyObjectTags[T any](specs []compiledObjectTag[T], row *T) map[string]string {
	tags := make(map[string]string, len(specs))
	for _, spec := range specs {
		value := spec.static
		if spec.get != nil {
			value = sanitizeObjectTagValue(spec.get(row))
		}
		if value != "" {
			tags[spec.key] = value
		}
	}
	return tags
}
