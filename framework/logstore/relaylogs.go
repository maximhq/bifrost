package logstore

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/schemas"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// RelayLog records one call to a relay (/relay/{endpoint}/{path}),
// or the settlement of an async job one started. It is a table of its own, as MCP tool and Agent
// Gateway logs are, because a relay call has no provider or model: its cost is the
// endpoint's pricing formula, recorded here broken down.
type RelayLog struct {
	ID        string    `gorm:"primaryKey;type:varchar(255)" json:"id"`
	IncNumber *int64    `gorm:"column:inc_number;default:(-);<-:create" json:"inc_number,omitempty"` // Insert-order number from the table's own sequence on PostgreSQL; NULL on rows from before the column existed
	Timestamp time.Time `gorm:"index:idx_relay_logs_timestamp;not null" json:"timestamp"`
	CreatedAt time.Time `gorm:"index:idx_relay_logs_created_at;not null;autoCreateTime:false;default:CURRENT_TIMESTAMP" json:"created_at"`

	RelayName  string `gorm:"type:varchar(64);index:idx_relay_logs_relay_name;not null" json:"relay_name"`
	Kind       string `gorm:"type:varchar(16);index:idx_relay_logs_kind;not null;default:'call'" json:"kind"` // call | job
	Method     string `gorm:"type:varchar(10);index:idx_relay_logs_method" json:"method"`
	Path       string `gorm:"type:text" json:"path"`
	RoutePath  string `gorm:"type:text" json:"route_path,omitempty"`                               // matched route glob, "" for none
	Status     string `gorm:"type:varchar(32);index:idx_relay_logs_status;not null" json:"status"` // success | error | cancelled
	StatusCode int    `json:"status_code"`
	Streamed   bool   `json:"streamed"`
	// The reply passed the large-payload response threshold and was forwarded without being held,
	// so the row keeps only a preview of it, as is_large_payload_response marks an LLM row.
	IsLargePayloadResponse bool   `gorm:"default:false" json:"is_large_payload_response,omitempty"`
	Billable               bool   `json:"billable"`
	Model                  string `gorm:"type:varchar(255)" json:"model,omitempty"`

	Latency           *float64 `json:"latency,omitempty"`          // milliseconds, pre-hooks to the end of the reply
	UpstreamLatency   *float64 `json:"upstream_latency,omitempty"` // milliseconds blocked on the upstream socket; nil = unmeasured
	OverheadLatency   *float64 `json:"overhead_latency,omitempty"` // Bifrost overhead (total minus upstream), ms; nil = unmeasured
	OverheadBreakdown string   `gorm:"type:text" json:"-"`         // Name-keyed JSON object, mirroring Log.OverheadBreakdown
	BytesOut          int64    `json:"bytes_out"`

	// Cost is the figure charged to budgets; the rest explains it.
	Cost           *float64 `gorm:"index:idx_relay_logs_cost" json:"cost,omitempty"`
	CostPerRequest *float64 `json:"cost_per_request,omitempty"`
	CostPerUnit    *float64 `json:"cost_per_unit,omitempty"`
	ExtractedCost  *float64 `json:"extracted_cost,omitempty"`
	Units          *float64 `json:"units,omitempty"`
	BilledUnits    *float64 `json:"billed_units,omitempty"`
	InputTokens    int      `json:"input_tokens,omitempty"`
	OutputTokens   int      `json:"output_tokens,omitempty"`
	TotalTokens    int      `json:"total_tokens,omitempty"`

	JobID       *string `gorm:"type:text;index:idx_relay_logs_job_id" json:"job_id,omitempty"`                       // an upstream job id, of any length
	JobStatus   *string `gorm:"type:text" json:"job_status,omitempty"`                                               // an upstream's own status string, of any length
	ParentLogID *string `gorm:"type:varchar(255);index:idx_relay_logs_parent_log_id" json:"parent_log_id,omitempty"` // a job row's start call
	JobDebug    string  `gorm:"type:text" json:"-"`                                                                  // JSON serialized *RelayJobDebug, on job rows

	UserID             *string `gorm:"type:varchar(255);index:idx_relay_logs_user_id" json:"user_id,omitempty"`
	UserName           *string `gorm:"type:varchar(255)" json:"user_name,omitempty"`
	UserEmail          *string `gorm:"type:varchar(255)" json:"user_email,omitempty"`
	VirtualKeyID       *string `gorm:"type:varchar(255);index:idx_relay_logs_virtual_key_id" json:"virtual_key_id,omitempty"`
	VirtualKeyName     *string `gorm:"type:varchar(255)" json:"virtual_key_name,omitempty"`
	TeamID             *string `gorm:"type:varchar(255);index:idx_relay_logs_team_id" json:"team_id,omitempty"`
	TeamName           *string `gorm:"type:varchar(255)" json:"team_name,omitempty"`
	CustomerID         *string `gorm:"type:varchar(255);index:idx_relay_logs_customer_id" json:"customer_id,omitempty"`
	CustomerName       *string `gorm:"type:varchar(255)" json:"customer_name,omitempty"`
	BusinessUnitID     *string `gorm:"type:varchar(255);index:idx_relay_logs_business_unit_id" json:"business_unit_id,omitempty"`
	BusinessUnitName   *string `gorm:"type:varchar(255)" json:"business_unit_name,omitempty"`
	ProjectID          *string `gorm:"type:varchar(255);index:idx_relay_logs_project_id" json:"project_id,omitempty"`
	ProjectName        *string `gorm:"type:varchar(255)" json:"project_name,omitempty"`
	SessionID          *string `gorm:"type:varchar(255);index:idx_relay_logs_session_id,where:session_id IS NOT NULL" json:"session_id,omitempty"`                               // Opaque session identity resolved at ingress, as on logs and mcp_tool_logs
	ParentRequestID    *string `gorm:"type:varchar(255);index:idx_relay_logs_parent_request_id,where:parent_request_id IS NOT NULL" json:"parent_request_id,omitempty"`          // Caller-named parent (baggage session-id), as on logs
	AgentCorrelationID *string `gorm:"type:varchar(255);index:idx_relay_logs_agent_correlation_id,where:agent_correlation_id IS NOT NULL" json:"agent_correlation_id,omitempty"` // Caller-supplied correlation identity from x-bf-agent-correlation-id
	UserAgent          *string `gorm:"type:varchar(512);index:idx_relay_logs_user_agent" json:"user_agent,omitempty"`                                                            // Raw HTTP User-Agent of the calling client
	App                *string `gorm:"type:varchar(128);index:idx_relay_logs_app" json:"app,omitempty"`                                                                          // Backend-detected client app derived from user_agent
	ClientIP           *string `gorm:"type:varchar(45)" json:"client_ip,omitempty"`                                                                                              // Caller IP: leftmost X-Forwarded-For, else X-Real-IP, else the TCP peer
	// Every team, customer and business unit the call settled, as on logs and mcp_tool_logs: the
	// scalar columns keep the first, these keep them all, and the dimension filters read both.
	TeamIDs                 *string               `gorm:"type:text" json:"-"` // JSON serialized []string
	TeamNames               *string               `gorm:"type:text" json:"-"` // JSON serialized []string
	CustomerIDs             *string               `gorm:"type:text" json:"-"` // JSON serialized []string
	CustomerNames           *string               `gorm:"type:text" json:"-"` // JSON serialized []string
	BusinessUnitIDs         *string               `gorm:"type:text" json:"-"` // JSON serialized []string
	BusinessUnitNames       *string               `gorm:"type:text" json:"-"` // JSON serialized []string
	EntityIDs               *string               `gorm:"type:text" json:"-"` // JSON []string of "<entity_type>:<id>"
	BudgetIDs               *string               `gorm:"type:text" json:"-"`
	RateLimitIDs            *string               `gorm:"type:text" json:"-"`
	RequestID               string                `gorm:"type:varchar(255);index:idx_relay_logs_request_id;not null" json:"request_id"`
	Metadata                *string               `gorm:"type:text" json:"-"` // JSON map: logging headers, x-bf-lh-* labels, x-bf-dim-* dimensions and the key's metadata, as on LLM and MCP rows
	RequestHeaders          *string               `gorm:"type:text" json:"-"`
	RequestBody             *string               `gorm:"type:text" json:"request_body,omitempty"`
	ResponseBody            *string               `gorm:"type:text" json:"response_body,omitempty"`
	ErrorDetails            string                `gorm:"type:text" json:"-"`
	ContentHidden           bool                  `gorm:"default:false" json:"content_hidden"`
	PayloadReference        *string               `gorm:"type:varchar(1024)" json:"-"` // object key of the full bodies in hybrid mode
	HasObject               bool                  `gorm:"default:false" json:"-"`
	ObjectStoreID           *string               `gorm:"type:varchar(64)" json:"-"` // Which configured object store holds the payload; nil means the local one
	PluginLogs              string                `gorm:"type:text" json:"plugin_logs,omitempty"`
	BudgetIDsParsed         []string              `gorm:"-" json:"budget_ids,omitempty"`
	RateLimitIDsParsed      []string              `gorm:"-" json:"rate_limit_ids,omitempty"`
	MetadataParsed          map[string]any        `gorm:"-" json:"metadata,omitempty"`
	RequestHeadersParsed    map[string]string     `gorm:"-" json:"request_headers,omitempty"`
	ErrorDetailsParsed      *schemas.BifrostError `gorm:"-" json:"error_details,omitempty"`
	JobDebugParsed          *RelayJobDebug        `gorm:"-" json:"job_debug,omitempty"`
	OverheadBreakdownParsed []OverheadBucket      `gorm:"-" json:"overhead_breakdown,omitempty"`
	TeamIDsParsed           []string              `gorm:"-" json:"team_ids,omitempty"`
	TeamNamesParsed         []string              `gorm:"-" json:"team_names,omitempty"`
	CustomerIDsParsed       []string              `gorm:"-" json:"customer_ids,omitempty"`
	CustomerNamesParsed     []string              `gorm:"-" json:"customer_names,omitempty"`
	BusinessUnitIDsParsed   []string              `gorm:"-" json:"business_unit_ids,omitempty"`
	BusinessUnitNamesParsed []string              `gorm:"-" json:"business_unit_names,omitempty"`
	EntityIDsParsed         []string              `gorm:"-" json:"entity_ids,omitempty"`
	// Content retained as hidden (retain_content_in_object_storage with content logging off) that
	// has no body column: the full path with its query string, and the error with its raw request
	// and response. The hybrid store writes them to the row's object only; the database row keeps
	// the stripped path and the error without raw payloads, as an LLM row offloads error_details.
	RetainedPath         *string               `gorm:"-" json:"-"`
	RetainedErrorDetails *schemas.BifrostError `gorm:"-" json:"-"`
}

// RelayJobDebug is how a job row's job was polled, as video_debug is on an LLM row. Poll replies
// themselves are never stored.
type RelayJobDebug struct {
	// Outcome is how the job ended: succeeded, failed (a $0 settlement) or unpriced. The upstream's
	// own statuses are free-form, so the UI reads this rather than job_status.
	Outcome        string `json:"outcome,omitempty"`
	Polls          int    `json:"polls"`                      // status checks Bifrost sent
	LastStatus     string `json:"last_status,omitempty"`      // the job status last read from a reply
	LastHTTPStatus int    `json:"last_http_status,omitempty"` // HTTP status of the poll that ended the job
	LastError      string `json:"last_error,omitempty"`       // why the job ended unpriced
	// SettledByRequestID is the caller's status check that found the job finished, as on
	// video_debug; Bifrost's own poll then priced it. "" when the sweeper's poll found it.
	SettledByRequestID string    `json:"settled_by_request_id,omitempty"`
	SettledAt          time.Time `json:"settled_at"`
}

// Relay job outcomes, for RelayJobDebug.Outcome.
const (
	RelayJobOutcomeSucceeded = "succeeded"
	RelayJobOutcomeFailed    = "failed"
	RelayJobOutcomeUnpriced  = "unpriced"
	// RelayJobOutcomeUntracked marks a start call whose reply named no usable job id, so only its
	// fee was charged; LastError says why.
	RelayJobOutcomeUntracked = "untracked"
)

// Relay log kinds and statuses.
const (
	RelayLogKindCall = "call"
	RelayLogKindJob  = "job"

	RelayLogStatusProcessing = "processing" // a row persisted at eviction before its call ended, as on LLM rows
	RelayLogStatusSuccess    = "success"
	RelayLogStatusError      = "error"
	RelayLogStatusCancelled  = "cancelled"

	// RelayLogObjectType is the request type name an operator uses to exclude relay rows from
	// object-storage offload (object_storage_exclude_request_types), beside the LLM object types.
	RelayLogObjectType = "relay"
)

func (RelayLog) TableName() string { return "relay_logs" }

func (l *RelayLog) BeforeCreate(_ *gorm.DB) error {
	// The database assigns inc_number. A number left on the entry by an insert that rolled back would be
	// written as is on a retry, below a usage cut that may have passed it, so it is never sent.
	l.IncNumber = nil
	if l.Timestamp.IsZero() {
		l.Timestamp = time.Now().UTC()
	}
	if l.CreatedAt.IsZero() {
		l.CreatedAt = l.Timestamp
	}
	if l.Kind == "" {
		l.Kind = RelayLogKindCall
	}
	return l.SerializeFields()
}

func (l *RelayLog) AfterFind(_ *gorm.DB) error {
	return l.DeserializeFields()
}

// SerializeFields writes the parsed fields into their stored columns.
func (l *RelayLog) SerializeFields() error {
	marshal := func(v any, stored **string) error {
		data, err := sonic.Marshal(v)
		if err != nil {
			return err
		}
		value := string(data)
		*stored = &value
		return nil
	}
	if len(l.BudgetIDsParsed) > 0 {
		if err := marshal(l.BudgetIDsParsed, &l.BudgetIDs); err != nil {
			return fmt.Errorf("failed to serialize relay budget ids: %w", err)
		}
	}
	if len(l.RateLimitIDsParsed) > 0 {
		if err := marshal(l.RateLimitIDsParsed, &l.RateLimitIDs); err != nil {
			return fmt.Errorf("failed to serialize relay rate limit ids: %w", err)
		}
	}
	for _, column := range []struct {
		name   string
		parsed []string
		stored **string
	}{
		{"team ids", l.TeamIDsParsed, &l.TeamIDs}, {"team names", l.TeamNamesParsed, &l.TeamNames},
		{"customer ids", l.CustomerIDsParsed, &l.CustomerIDs}, {"customer names", l.CustomerNamesParsed, &l.CustomerNames},
		{"business unit ids", l.BusinessUnitIDsParsed, &l.BusinessUnitIDs}, {"business unit names", l.BusinessUnitNamesParsed, &l.BusinessUnitNames},
		{"entity ids", l.EntityIDsParsed, &l.EntityIDs},
	} {
		if len(column.parsed) == 0 {
			continue
		}
		if err := marshal(column.parsed, column.stored); err != nil {
			return fmt.Errorf("failed to serialize relay %s: %w", column.name, err)
		}
	}
	if len(l.MetadataParsed) > 0 {
		if err := marshal(l.MetadataParsed, &l.Metadata); err != nil {
			return fmt.Errorf("failed to serialize relay metadata: %w", err)
		}
	}
	if len(l.RequestHeadersParsed) > 0 {
		if err := marshal(l.RequestHeadersParsed, &l.RequestHeaders); err != nil {
			return fmt.Errorf("failed to serialize relay request headers: %w", err)
		}
	}
	if l.ErrorDetailsParsed != nil {
		data, err := sonic.Marshal(l.ErrorDetailsParsed)
		if err != nil {
			return fmt.Errorf("failed to serialize relay error details: %w", err)
		}
		l.ErrorDetails = string(data)
	}
	if l.JobDebugParsed != nil {
		data, err := sonic.Marshal(l.JobDebugParsed)
		if err != nil {
			return fmt.Errorf("failed to serialize relay job debug: %w", err)
		}
		l.JobDebug = string(data)
	}
	if len(l.OverheadBreakdownParsed) > 0 {
		data, err := marshalOverheadBreakdown(l.OverheadBreakdownParsed)
		if err != nil {
			return fmt.Errorf("failed to serialize relay overhead breakdown: %w", err)
		}
		l.OverheadBreakdown = data
	}
	return nil
}

// DeserializeFields reads the stored columns back into their parsed fields. A malformed column is
// left unparsed rather than failing the read.
func (l *RelayLog) DeserializeFields() error {
	unmarshal := func(stored *string, v any) {
		if stored != nil && *stored != "" {
			_ = sonic.Unmarshal([]byte(*stored), v)
		}
	}
	unmarshal(l.BudgetIDs, &l.BudgetIDsParsed)
	unmarshal(l.RateLimitIDs, &l.RateLimitIDsParsed)
	unmarshal(l.TeamIDs, &l.TeamIDsParsed)
	unmarshal(l.TeamNames, &l.TeamNamesParsed)
	unmarshal(l.CustomerIDs, &l.CustomerIDsParsed)
	unmarshal(l.CustomerNames, &l.CustomerNamesParsed)
	unmarshal(l.BusinessUnitIDs, &l.BusinessUnitIDsParsed)
	unmarshal(l.BusinessUnitNames, &l.BusinessUnitNamesParsed)
	unmarshal(l.EntityIDs, &l.EntityIDsParsed)
	unmarshal(l.Metadata, &l.MetadataParsed)
	unmarshal(l.RequestHeaders, &l.RequestHeadersParsed)
	l.ErrorDetailsParsed = nil
	if l.ErrorDetails != "" {
		var details schemas.BifrostError
		if err := sonic.Unmarshal([]byte(l.ErrorDetails), &details); err == nil {
			l.ErrorDetailsParsed = &details
		}
	}
	l.JobDebugParsed = nil
	if l.JobDebug != "" {
		var debug RelayJobDebug
		if err := sonic.Unmarshal([]byte(l.JobDebug), &debug); err == nil {
			l.JobDebugParsed = &debug
		}
	}
	if l.OverheadBreakdown != "" {
		l.OverheadBreakdownParsed = unmarshalOverheadBreakdown(l.OverheadBreakdown)
	}
	return nil
}

// RelayLogFilters narrows a Relay Logs search. Slice fields match any of their
// values; every populated field must match.
type RelayLogFilters struct {
	EndpointNames      []string   `json:"relay_names,omitempty"`
	Methods            []string   `json:"methods,omitempty"`
	Statuses           []string   `json:"status,omitempty"`
	Kinds              []string   `json:"kinds,omitempty"`
	VirtualKeyIDs      []string   `json:"virtual_key_ids,omitempty"`
	UserIDs            []string   `json:"user_ids,omitempty"`
	TeamIDs            []string   `json:"team_ids,omitempty"`
	CustomerIDs        []string   `json:"customer_ids,omitempty"`
	BusinessUnitIDs    []string   `json:"business_unit_ids,omitempty"`
	EntityIDs          []string   `json:"entity_ids,omitempty"` // "<entity_type>:<id>" records the call must be attributed to, all of them
	ProjectIDs         []string   `json:"project_ids,omitempty"`
	Apps               []string   `json:"apps,omitempty"`
	Billable           *bool      `json:"billable,omitempty"`
	StartTime          *time.Time `json:"start_time,omitempty"`
	EndTime            *time.Time `json:"end_time,omitempty"`
	MinCost            *float64   `json:"min_cost,omitempty"`
	MaxCost            *float64   `json:"max_cost,omitempty"`
	MinLatency         *float64   `json:"min_latency,omitempty"` // milliseconds, as on the LLM logs filters
	MaxLatency         *float64   `json:"max_latency,omitempty"`
	RequestID          string     `json:"request_id,omitempty"`
	JobID              string     `json:"job_id,omitempty"`
	Unpriced           bool       `json:"unpriced,omitempty"` // job rows that ended without a price (cost NULL)
	SessionID          string     `json:"session_id,omitempty"`
	ParentRequestID    string     `json:"parent_request_id,omitempty"`
	AgentCorrelationID string     `json:"agent_correlation_id,omitempty"`
	// Search matches the path, route, model, request id and job id: metadata columns only, never bodies.
	Search string `json:"search,omitempty"`
	// ContentSearch matches the request and response bodies, as content_search matches an LLM
	// row's content and an MCP row's arguments and result. A hybrid store searches the previews
	// its rows keep, and a row whose content is hidden has none to match.
	ContentSearch string `json:"content_search,omitempty"`
}

// RelayLogSearchResult is one page of a Relay Logs search.
type RelayLogSearchResult struct {
	Logs       []*RelayLog       `json:"logs"`
	Pagination PaginationOptions `json:"pagination"`
	HasLogs    bool              `json:"has_logs"`
}

// RelayLogStats aggregates a Relay Logs search.
type RelayLogStats struct {
	TotalRequests  int64   `json:"total_requests"`
	SuccessCount   int64   `json:"success_count"`
	ErrorCount     int64   `json:"error_count"`
	CancelledCount int64   `json:"cancelled_count"`
	SuccessRate    float64 `json:"success_rate"`    // percentage of finished calls that succeeded, cancelled ones counted, as on the LLM logs stats
	AverageLatency float64 `json:"average_latency"` // milliseconds, over finished calls
	TotalCost      float64 `json:"total_cost"`
	TotalUnits     float64 `json:"total_units"`
	TotalBytesOut  int64   `json:"total_bytes_out"`
}

// RelayHistogramBucket is one time bucket of volume, latency, units and spend, so the page's
// metric strip can draw the same sparklines the LLM logs page draws.
type RelayHistogramBucket struct {
	Timestamp  time.Time `json:"timestamp"`
	Count      int64     `json:"count"`
	Success    int64     `json:"success"`
	Error      int64     `json:"error"`
	Cancelled  int64     `json:"cancelled"` // calls the caller hung up on, as in the LLM logs histogram
	Cost       float64   `json:"cost"`
	AvgLatency float64   `json:"avg_latency"` // milliseconds, 0 when nothing was timed
	Units      float64   `json:"units"`       // billed units
	BytesOut   int64     `json:"bytes_out"`
}

// RelayHistogramResult is a time-bucketed Relay Logs histogram.
type RelayHistogramResult struct {
	Buckets           []RelayHistogramBucket `json:"buckets"`
	BucketSizeSeconds int64                  `json:"bucket_size_seconds"`
}

// RelayTopResult is one endpoint's totals in a top-endpoints ranking.
type RelayTopResult struct {
	RelayName      string  `json:"relay_name"`
	Count          int64   `json:"count"`
	ErrorCount     int64   `json:"error_count"`
	Cost           float64 `json:"cost"`
	AverageLatency float64 `json:"average_latency"`
}

// RelayTopResults ranks endpoints by request count.
type RelayTopResults struct {
	Endpoints []RelayTopResult `json:"endpoints"`
}

// RelayFilterData lists the values the Relay Logs filters can offer.
// RelayFilterData is the subset of filter dimensions a caller asked for; a dimension not asked
// for is absent. Mirrors AgentFilterData and the MCP filter data.
type RelayFilterData struct {
	EndpointNames []string            `json:"relay_names,omitempty"`
	Methods       []string            `json:"methods,omitempty"`
	Apps          []string            `json:"apps,omitempty"`
	VirtualKeys   []RelayFilterOption `json:"virtual_keys,omitempty"`
	Users         []RelayFilterOption `json:"users,omitempty"`
	Teams         []RelayFilterOption `json:"teams,omitempty"`
	Customers     []RelayFilterOption `json:"customers,omitempty"`
	BusinessUnits []RelayFilterOption `json:"business_units,omitempty"`
	Projects      []RelayFilterOption `json:"projects,omitempty"`
}

// RelayFilterDimensions are the dimensions GetRelayFilterData can list.
var RelayFilterDimensions = []string{"relay_names", "methods", "apps", "virtual_keys", "users", "teams", "customers", "business_units", "projects"}

// RelayFilterOption is an id with the name recorded for it.
type RelayFilterOption struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// relayLogSortColumns maps the sortable fields to their columns.
var relayLogSortColumns = map[string]string{
	"timestamp": "timestamp",
	"latency":   "latency",
	"cost":      "cost",
}

func (s *RDBLogStore) applyRelayLogFilters(query *gorm.DB, f RelayLogFilters) *gorm.DB {
	for column, values := range map[string][]string{
		"relay_name": f.EndpointNames, "method": f.Methods, "status": f.Statuses, "kind": f.Kinds, "app": f.Apps,
	} {
		if len(values) > 0 {
			query = query.Where(column+" IN ?", values)
		}
	}
	// Single-owner dimensions, where "unassigned" matches a call with no owner, as on logs.
	for column, values := range map[string][]string{
		"virtual_key_id": f.VirtualKeyIDs, "user_id": f.UserIDs, "project_id": f.ProjectIDs,
	} {
		if len(values) > 0 {
			sql, args := scalarDimensionFilterSQL(column, values)
			query = query.Where(sql, args...)
		}
	}
	// A call settled under several teams, customers or business units matches on any of them, as
	// on the logs and mcp_tool_logs tables.
	for _, dimension := range []struct {
		scalar, array string
		values        []string
	}{
		{"team_id", "team_ids", f.TeamIDs}, {"customer_id", "customer_ids", f.CustomerIDs}, {"business_unit_id", "business_unit_ids", f.BusinessUnitIDs},
	} {
		if len(dimension.values) > 0 {
			sql, args := dimensionMembershipFilterSQL(s.db.Dialector.Name(), dimension.scalar, dimension.array, dimension.values)
			query = query.Where(sql, args...)
		}
	}
	if len(f.EntityIDs) > 0 {
		sql, args := entityIDsFilterSQL(s.db.Dialector.Name(), f.EntityIDs)
		query = query.Where(sql, args...)
	}
	if f.Billable != nil {
		query = query.Where("billable = ?", *f.Billable)
	}
	// timestampBound keeps sub-second bounds on ClickHouse, whose driver drops them otherwise.
	if f.StartTime != nil {
		placeholder, arg := timestampBound(s.db.Dialector.Name(), *f.StartTime, lowerTimeBound)
		query = query.Where("timestamp >= "+placeholder, arg)
	}
	if f.EndTime != nil {
		placeholder, arg := timestampBound(s.db.Dialector.Name(), *f.EndTime, upperTimeBound)
		query = query.Where("timestamp <= "+placeholder, arg)
	}
	if f.MinCost != nil {
		query = query.Where("cost >= ?", *f.MinCost)
	}
	if f.MaxCost != nil {
		query = query.Where("cost <= ?", *f.MaxCost)
	}
	if f.MinLatency != nil {
		query = query.Where("latency >= ?", *f.MinLatency)
	}
	if f.MaxLatency != nil {
		query = query.Where("latency <= ?", *f.MaxLatency)
	}
	if f.RequestID != "" {
		query = query.Where("request_id = ?", f.RequestID)
	}
	if f.Unpriced {
		query = query.Where("kind = ? AND cost IS NULL", RelayLogKindJob)
	}
	if f.JobID != "" {
		query = query.Where("job_id = ?", f.JobID)
	}
	if f.SessionID != "" {
		query = query.Where("session_id = ?", f.SessionID)
	}
	if f.ParentRequestID != "" {
		query = query.Where("parent_request_id = ?", f.ParentRequestID)
	}
	if f.AgentCorrelationID != "" {
		query = query.Where("agent_correlation_id = ?", f.AgentCorrelationID)
	}
	if search := strings.TrimSpace(f.Search); search != "" {
		like := "%" + escapeLike(search) + "%"
		// Backslash is the default LIKE escape on Postgres, MySQL and ClickHouse, and ClickHouse
		// rejects an ESCAPE clause; only SQLite needs it declared.
		escape := ""
		if query.Dialector != nil && query.Dialector.Name() == "sqlite" {
			escape = ` ESCAPE '\'`
		}
		query = query.Where("(path LIKE ?"+escape+" OR route_path LIKE ?"+escape+" OR model LIKE ?"+escape+" OR request_id LIKE ?"+escape+" OR job_id LIKE ?"+escape+")", like, like, like, like, like)
	}
	if search := strings.TrimSpace(f.ContentSearch); search != "" {
		if query.Dialector != nil && query.Dialector.Name() == "postgres" {
			// Must match idx_relay_logs_request_body_fts / idx_relay_logs_response_body_fts exactly
			// (incl. the left() cap) so the planner uses the GIN expression indexes.
			query = query.Where(
				fmt.Sprintf("(to_tsvector('simple', left(request_body, %d)) @@ plainto_tsquery('simple', ?) OR to_tsvector('simple', left(response_body, %d)) @@ plainto_tsquery('simple', ?))", ftsInputCharLimit, ftsInputCharLimit),
				search, search,
			)
		} else {
			like := "%" + escapeLike(search) + "%"
			escape := ""
			if query.Dialector != nil && query.Dialector.Name() == "sqlite" {
				escape = ` ESCAPE '\'`
			}
			query = query.Where("(request_body LIKE ?"+escape+" OR response_body LIKE ?"+escape+")", like, like)
		}
	}
	return query
}

// escapeLike escapes the LIKE wildcards in a search term.
func escapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

// BatchCreateRelayLogsIfNotExists inserts the rows whose id is not stored yet and
// returns the ids it inserted.
func (s *RDBLogStore) BatchCreateRelayLogsIfNotExists(ctx context.Context, entries []*RelayLog) ([]string, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	inserted := make([]string, 0, len(entries))
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for _, entry := range entries {
			if entry == nil {
				continue
			}
			result := tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "id"}}, DoNothing: true}).Create(entry)
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected == 1 {
				inserted = append(inserted, entry.ID)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return inserted, nil
}

// FindRelayLog loads one row, ErrNotFound when it does not exist or is out of scope.
func (s *RDBLogStore) FindRelayLog(ctx context.Context, id string) (*RelayLog, error) {
	var entry RelayLog
	if err := s.ScopedDB(ctx).Where("id = ?", id).First(&entry).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &entry, nil
}

// SearchRelayLogs returns one page of rows matching the filters, newest first by default.
func (s *RDBLogStore) SearchRelayLogs(ctx context.Context, filters RelayLogFilters, pagination PaginationOptions) (*RelayLogSearchResult, error) {
	query := s.applyRelayLogFilters(s.ScopedDB(ctx).Model(&RelayLog{}), filters)
	if !pagination.SkipCount {
		if err := query.Session(&gorm.Session{}).Count(&pagination.TotalCount).Error; err != nil {
			return nil, fmt.Errorf("failed to count relay logs: %w", err)
		}
	}
	column, ok := relayLogSortColumns[pagination.SortBy]
	if !ok {
		column = "timestamp"
	}
	direction := "DESC"
	if strings.EqualFold(pagination.Order, "asc") {
		direction = "ASC"
	}
	if pagination.Limit <= 0 || pagination.Limit > 1000 {
		pagination.Limit = 50
	}
	var logs []*RelayLog
	// A job row has no latency and an unpriced one no cost; a missing value is neither the largest nor
	// the smallest, so it sorts last, as on the LLM logs.
	order := column + " " + direction
	if column != "timestamp" {
		order += " NULLS LAST"
	}
	if err := query.Order(order).Order("id " + direction).Limit(pagination.Limit).Offset(pagination.Offset).Find(&logs).Error; err != nil {
		return nil, fmt.Errorf("failed to search relay logs: %w", err)
	}
	hasLogs := len(logs) > 0
	if !hasLogs {
		var probe []string
		if err := s.ScopedDB(ctx).Model(&RelayLog{}).Limit(1).Pluck("id", &probe).Error; err == nil {
			hasLogs = len(probe) > 0
		}
	}
	return &RelayLogSearchResult{Logs: logs, Pagination: pagination, HasLogs: hasLogs}, nil
}

// GetRelayLogStats aggregates the rows matching the filters. total counts every row; the rate,
// counts and latency are measured over finished calls only (success, error, cancelled), as
// GetStats measures LLM rows, so a row still processing never skews them.
func (s *RDBLogStore) GetRelayLogStats(ctx context.Context, filters RelayLogFilters) (*RelayLogStats, error) {
	query := s.applyRelayLogFilters(s.ScopedDB(ctx).Model(&RelayLog{}), filters)
	var row struct {
		Total          int64   `gorm:"column:total"`
		Completed      int64   `gorm:"column:completed_count"`
		SuccessCount   int64   `gorm:"column:success_count"`
		ErrorCount     int64   `gorm:"column:error_count"`
		CancelledCount int64   `gorm:"column:cancelled_count"`
		AverageLatency float64 `gorm:"column:average_latency"`
		TotalCost      float64 `gorm:"column:total_cost"`
		TotalUnits     float64 `gorm:"column:total_units"`
		TotalBytesOut  int64   `gorm:"column:total_bytes_out"`
	}
	if err := query.Select(`
			COUNT(*) as total,
			SUM(CASE WHEN status IN ('success', 'error', 'cancelled') THEN 1 ELSE 0 END) as completed_count,
			SUM(CASE WHEN status = 'success' THEN 1 ELSE 0 END) as success_count,
			SUM(CASE WHEN status = 'error' THEN 1 ELSE 0 END) as error_count,
			SUM(CASE WHEN status = 'cancelled' THEN 1 ELSE 0 END) as cancelled_count,
			COALESCE(AVG(CASE WHEN status IN ('success', 'error', 'cancelled') THEN latency END), 0) as average_latency,
			COALESCE(SUM(cost), 0) as total_cost,
			COALESCE(SUM(billed_units), 0) as total_units,
			COALESCE(SUM(bytes_out), 0) as total_bytes_out
		`).Scan(&row).Error; err != nil {
		return nil, fmt.Errorf("failed to get relay log stats: %w", err)
	}
	stats := &RelayLogStats{
		TotalRequests: row.Total, SuccessCount: row.SuccessCount, ErrorCount: row.ErrorCount, CancelledCount: row.CancelledCount,
		AverageLatency: row.AverageLatency, TotalCost: row.TotalCost, TotalUnits: row.TotalUnits, TotalBytesOut: row.TotalBytesOut,
	}
	if row.Completed > 0 {
		stats.SuccessRate = float64(row.SuccessCount) / float64(row.Completed) * 100
	}
	return stats, nil
}

// GetRelayHistogram returns time-bucketed volume and spend for the filters.
func (s *RDBLogStore) GetRelayHistogram(ctx context.Context, filters RelayLogFilters, bucketSizeSeconds int64) (*RelayHistogramResult, error) {
	if bucketSizeSeconds <= 0 {
		bucketSizeSeconds = 3600
	}
	query := s.applyRelayLogFilters(s.ScopedDB(ctx).Model(&RelayLog{}), filters)
	var results []struct {
		BucketTimestamp int64   `gorm:"column:bucket_timestamp"`
		Count           int64   `gorm:"column:count"`
		Success         int64   `gorm:"column:success"`
		Error           int64   `gorm:"column:error"`
		Cancelled       int64   `gorm:"column:cancelled_count"`
		Cost            float64 `gorm:"column:total_cost"`
		AvgLatency      float64 `gorm:"column:avg_latency"`
		Units           float64 `gorm:"column:total_units"`
		BytesOut        int64   `gorm:"column:total_bytes_out"`
	}
	selectClause := fmt.Sprintf(`
			%s as bucket_timestamp,
			COUNT(*) as count,
			SUM(CASE WHEN status = 'success' THEN 1 ELSE 0 END) as success,
			SUM(CASE WHEN status = 'error' THEN 1 ELSE 0 END) as error,
			SUM(CASE WHEN status = 'cancelled' THEN 1 ELSE 0 END) as cancelled_count,
			COALESCE(SUM(cost), 0) as total_cost,
			COALESCE(AVG(latency), 0) as avg_latency,
			COALESCE(SUM(billed_units), 0) as total_units,
			COALESCE(SUM(bytes_out), 0) as total_bytes_out
		`, newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).expr(s.db.Dialector.Name(), "timestamp"))
	if err := query.Select(selectClause).Group("bucket_timestamp").Order("bucket_timestamp ASC").Find(&results).Error; err != nil {
		return nil, fmt.Errorf("failed to get relay histogram: %w", err)
	}
	byTimestamp := make(map[int64]RelayHistogramBucket, len(results))
	for _, r := range results {
		byTimestamp[r.BucketTimestamp] = RelayHistogramBucket{
			Timestamp: time.Unix(r.BucketTimestamp, 0).UTC(), Count: r.Count, Success: r.Success, Error: r.Error, Cancelled: r.Cancelled,
			Cost: r.Cost, AvgLatency: r.AvgLatency, Units: r.Units, BytesOut: r.BytesOut,
		}
	}
	all := newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).timestamps(filters.StartTime, filters.EndTime)
	if len(all) == 0 {
		buckets := make([]RelayHistogramBucket, 0, len(results))
		for _, r := range results {
			buckets = append(buckets, byTimestamp[r.BucketTimestamp])
		}
		return &RelayHistogramResult{Buckets: buckets, BucketSizeSeconds: bucketSizeSeconds}, nil
	}
	buckets := make([]RelayHistogramBucket, len(all))
	for i, ts := range all {
		if bucket, ok := byTimestamp[ts]; ok {
			buckets[i] = bucket
			continue
		}
		buckets[i] = RelayHistogramBucket{Timestamp: time.Unix(ts, 0).UTC()}
	}
	return &RelayHistogramResult{Buckets: buckets, BucketSizeSeconds: bucketSizeSeconds}, nil
}

// GetRelayLatencyHistogram returns time-bucketed latency and overhead percentiles (avg, p90, p95,
// p99) for the filters, as GetLatencyHistogram does for LLM rows and through the same dialect
// queries: finished calls with a latency only.
func (s *RDBLogStore) GetRelayLatencyHistogram(ctx context.Context, filters RelayLogFilters, bucketSizeSeconds int64) (*LatencyHistogramResult, error) {
	if bucketSizeSeconds <= 0 {
		bucketSizeSeconds = 3600
	}
	query := s.applyRelayLogFilters(s.ScopedDB(ctx).Model(&RelayLog{}), filters).
		Where("status IN ?", terminalLogStatuses).
		Where("latency IS NOT NULL")
	// The dialect queries read only the window from the LLM filters, to lay out empty buckets.
	window := SearchFilters{StartTime: filters.StartTime, EndTime: filters.EndTime}
	switch s.db.Dialector.Name() {
	case "sqlite":
		return s.getLatencyHistogramSQLite(ctx, query, window, bucketSizeSeconds)
	case "mysql":
		return s.getLatencyHistogramMySQL(ctx, query, window, bucketSizeSeconds)
	case "clickhouse":
		return s.getLatencyHistogramClickHouse(ctx, query, window, bucketSizeSeconds)
	default:
		return s.getLatencyHistogramPercentileCont(ctx, query, window, bucketSizeSeconds)
	}
}

// GetRelayTopEndpoints ranks endpoints by request count for the filters.
func (s *RDBLogStore) GetRelayTopEndpoints(ctx context.Context, filters RelayLogFilters, limit int) (*RelayTopResults, error) {
	if limit <= 0 {
		limit = 10
	}
	query := s.applyRelayLogFilters(s.ScopedDB(ctx).Model(&RelayLog{}), filters)
	// total_cost, not cost: ClickHouse resolves a SELECT alias in WHERE, and the cost filters would
	// then name an aggregate.
	var rows []struct {
		RelayName      string  `gorm:"column:relay_name"`
		Count          int64   `gorm:"column:count"`
		ErrorCount     int64   `gorm:"column:error_count"`
		TotalCost      float64 `gorm:"column:total_cost"`
		AverageLatency float64 `gorm:"column:average_latency"`
	}
	if err := query.
		Select("relay_name, COUNT(*) as count, SUM(CASE WHEN status = 'error' THEN 1 ELSE 0 END) as error_count, COALESCE(SUM(cost), 0) as total_cost, COALESCE(AVG(CASE WHEN status IN ('success', 'error', 'cancelled') THEN latency END), 0) as average_latency").
		Group("relay_name").
		Order("count DESC, relay_name ASC").
		Limit(limit).
		Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("failed to get top relays: %w", err)
	}
	results := make([]RelayTopResult, 0, len(rows))
	for _, r := range rows {
		results = append(results, RelayTopResult{RelayName: r.RelayName, Count: r.Count, ErrorCount: r.ErrorCount, Cost: r.TotalCost, AverageLatency: r.AverageLatency})
	}
	return &RelayTopResults{Endpoints: results}, nil
}

// GetRelayFilterData lists the distinct values of the asked-for dimensions (every dimension when
// none is named), each narrowed by search and bounded by limit, so a sidebar section loads only
// what it shows, as the Agent and MCP filter data do. Names are searched, ids are returned.
func (s *RDBLogStore) GetRelayFilterData(ctx context.Context, dimensions []string, limit int, search string) (*RelayFilterData, error) {
	if limit <= 0 {
		limit = 100
	}
	wanted := make(map[string]struct{}, len(dimensions))
	for _, dimension := range dimensions {
		wanted[dimension] = struct{}{}
	}
	if len(wanted) == 0 {
		for _, dimension := range RelayFilterDimensions {
			wanted[dimension] = struct{}{}
		}
	}
	search = strings.TrimSpace(search)
	like := func(q *gorm.DB, column string) *gorm.DB {
		if search == "" {
			return q
		}
		switch s.db.Dialector.Name() {
		case "postgres":
			return q.Where(column+" ILIKE ?", "%"+escapeLike(search)+"%")
		case "clickhouse":
			return q.Where("lowerUTF8("+column+") LIKE ?", "%"+strings.ToLower(escapeLike(search))+"%")
		default:
			return q.Where("LOWER("+column+") LIKE ? ESCAPE '\\'", "%"+strings.ToLower(escapeLike(search))+"%")
		}
	}
	out := &RelayFilterData{}
	// Bounded to recent rows like the LLM and MCP filter data, so opening the page does not scan
	// every relay row ever logged.
	cutoff := time.Now().UTC().AddDate(0, 0, -defaultFilterDataCutoffDays)
	values := func(column string) ([]string, error) {
		rows := []string{}
		q := s.ScopedDB(ctx).Model(&RelayLog{}).Distinct().
			Where(column+" IS NOT NULL AND "+column+" <> ''").
			Where("timestamp >= ?", cutoff)
		if err := like(q, column).Order(column).Limit(limit).Pluck(column, &rows).Error; err != nil {
			return nil, err
		}
		return rows, nil
	}
	options := func(idColumn, nameColumn string) ([]RelayFilterOption, error) {
		var rows []struct {
			ID   string `gorm:"column:id"`
			Name string `gorm:"column:name"`
		}
		queryID, queryName := idColumn, nameColumn
		q := s.ScopedDB(ctx).Model(&RelayLog{})
		var src dimensionReadSource
		// Teams, customers and business units fan out over the JSON-array columns, so a call
		// settled under several of them lists every one, as the Agent Logs choices do.
		if from, ok := relayDimensionFanoutFrom(s.db.Dialector.Name(), idColumn); ok {
			q = s.ScopedDB(ctx).Table("?", gorm.Expr(from))
			q.Statement.Table = "logs"
			queryID, queryName = "dim_id", "dim_name"
			src.FannedOut = true
		}
		q = q.Select(queryID+" AS id, MAX("+queryName+") AS name").
			Where(queryID+" IS NOT NULL AND "+queryID+" <> ''").
			Where("timestamp >= ?", cutoff)
		q = applyDimensionCeiling(ctx, q, src, idColumn)
		q = like(q, queryName)
		if err := q.Group(queryID).Order("name").Limit(limit).Scan(&rows).Error; err != nil {
			return nil, err
		}
		result := make([]RelayFilterOption, 0, len(rows))
		for _, row := range rows {
			result = append(result, RelayFilterOption{ID: row.ID, Name: row.Name})
		}
		return result, nil
	}
	var err error
	for _, dimension := range RelayFilterDimensions {
		if _, ok := wanted[dimension]; !ok {
			continue
		}
		switch dimension {
		case "relay_names":
			out.EndpointNames, err = values("relay_name")
		case "methods":
			out.Methods, err = values("method")
		case "apps":
			out.Apps, err = values("app")
		case "virtual_keys":
			out.VirtualKeys, err = options("virtual_key_id", "virtual_key_name")
		case "users":
			out.Users, err = options("user_id", "user_name")
		case "teams":
			out.Teams, err = options("team_id", "team_name")
		case "customers":
			out.Customers, err = options("customer_id", "customer_name")
		case "business_units":
			out.BusinessUnits, err = options("business_unit_id", "business_unit_name")
		case "projects":
			out.Projects, err = options("project_id", "project_name")
		}
		if err != nil {
			return nil, fmt.Errorf("failed to get relay %s filter data: %w", dimension, err)
		}
	}
	return out, nil
}

// FindRelayLogsForDeletion loads the rows DeleteRelayLogs removes for these ids: the rows
// themselves and the job rows that settle them.
func (s *RDBLogStore) FindRelayLogsForDeletion(ctx context.Context, ids []string) ([]*RelayLog, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	var entries []*RelayLog
	if err := s.ScopedDB(ctx).Where("id IN ? OR parent_log_id IN ?", ids, ids).Find(&entries).Error; err != nil {
		return nil, err
	}
	return entries, nil
}

// UpdateRelayLog applies column updates to one row, ErrNotFound when it does not exist.
func (s *RDBLogStore) UpdateRelayLog(ctx context.Context, id string, updates map[string]any) error {
	_, _, updates = takeRelayRetainedUpdates(updates)
	result := s.db.WithContext(ctx).Model(&RelayLog{}).Where("id = ?", id).Updates(updates)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteRelayLogs deletes the identified rows, with the job rows that settle them.
func (s *RDBLogStore) DeleteRelayLogs(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	return s.ScopedDB(ctx).Where("id IN ? OR parent_log_id IN ?", ids, ids).Delete(&RelayLog{}).Error
}

// DeleteRelayLogsBatch deletes up to batchSize rows older than cutoff, oldest first,
// for the retention cleaner.
func (s *RDBLogStore) DeleteRelayLogsBatch(ctx context.Context, cutoff time.Time, batchSize int) (int64, error) {
	if s.db.Dialector.Name() == "clickhouse" {
		return 0, nil // ClickHouseLogStore overrides this with a lightweight delete
	}
	return s.deleteExpiredBatch(ctx, "relay_logs", "timestamp", cutoff, batchSize)
}

// FlushRelayLogs deletes rows still marked processing after since, as Flush does for LLM rows: a
// partial row persisted at eviction whose call never finished.
func (s *RDBLogStore) FlushRelayLogs(ctx context.Context, since time.Time) error {
	if err := s.db.WithContext(ctx).Where("status = ? AND created_at < ?", RelayLogStatusProcessing, since).Delete(&RelayLog{}).Error; err != nil {
		return fmt.Errorf("failed to cleanup old processing relay logs: %w", err)
	}
	return nil
}

// HasRelayLogs reports whether any row is stored, for the empty state.
func (s *RDBLogStore) HasRelayLogs(ctx context.Context) (bool, error) {
	var ids []string
	if err := s.ScopedDB(ctx).Model(&RelayLog{}).Limit(1).Pluck("id", &ids).Error; err != nil {
		return false, err
	}
	return len(ids) > 0, nil
}
