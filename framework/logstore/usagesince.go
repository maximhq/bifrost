package logstore

// Metadata keys that mark a log row whose request or tokens governance did not charge. The usage rules
// leave a marked row out of the count it is marked for. They are reserved: writers set them through
// Log.GovernanceSkipRequests and Log.GovernanceSkipTokens, and a caller's key of the same name is dropped.
const (
	// MetadataSkipRequests marks a settlement row of a job whose create already counted as a request.
	MetadataSkipRequests = "governance_skip_requests"
	// MetadataSkipTokens marks a read of a stored run that repeats the usage its settlement charged once.
	// It is a key in the metadata JSON, not a column, and the object column cannot replace it: governance
	// skips tokens only for a read whose response carries a provider job, while a plain retrieve of an
	// ordinary response has the same object and is charged.
	MetadataSkipTokens = "governance_skip_tokens"
)

// MetadataUsageNotCharged marks a log row whose request governance charged to no budget or rate limit
// because it was paid outside the gateway (a ChatGPT sign-in passthrough call on a deployment that leaves
// those out of limits). Unlike the markers above it is shown: the log view badges it. The row's cost is
// still recorded; its empty budget and rate-limit ids are what keep it out of the counters.
const MetadataUsageNotCharged = "usage_not_charged"

// metadataWithMarkers is the metadata a log row stores: the caller's, without any key that takes a marker's
// name, plus each marker that is set. Only Log.GovernanceSkipRequests and Log.GovernanceSkipTokens set the
// markers, so a label or virtual key metadata of the same name cannot, and DeserializeFields takes them back
// out, so the log API never shows them. The caller's map is not changed, so one shared by several rows stays as
// it was.
func metadataWithMarkers(metadata map[string]any, skipRequests, skipTokens bool) map[string]any {
	_, hasRequests := metadata[MetadataSkipRequests]
	_, hasTokens := metadata[MetadataSkipTokens]
	if !hasRequests && !hasTokens && !skipRequests && !skipTokens {
		return metadata
	}
	out := make(map[string]any, len(metadata)+2)
	for key, value := range metadata {
		if key != MetadataSkipRequests && key != MetadataSkipTokens {
			out[key] = value
		}
	}
	if skipRequests {
		out[MetadataSkipRequests] = true
	}
	if skipTokens {
		out[MetadataSkipTokens] = true
	}
	return out
}

// takeMetadataMarker removes a marker from metadata read back from a row and reports whether it was set,
// which only a JSON true is.
func takeMetadataMarker(metadata map[string]any, key string) bool {
	value, ok := metadata[key]
	if !ok {
		return false
	}
	delete(metadata, key)
	set, _ := value.(bool)
	return set
}

// usageSource is one log table that carries budget and rate-limit attribution. Add any new such table
// here. agent_logs is left out because A2A calls are not billed, and jobs settle through rows in logs.
// A row counts as a request when requestColumn holds requestValue; cost is summed over every row.
type usageSource struct {
	table                  string
	hasTokens              bool
	requestColumn          string
	requestValue           string
	markers                bool
	processingUnattributed bool // read processing rows that name no counter yet (see usageRowCondition)
}

var usageSources = []usageSource{
	// Inference. Tokens and cost are charged for billed failures too; a request only on success.
	// A request idle past the logging plugin's pending TTL is written as a processing row with no ids yet.
	{table: "logs", hasTokens: true, requestColumn: "status", requestValue: "success", markers: true, processingUnattributed: true},
	// Tool calls. A failed call is charged nothing (no usage, so the tracker skips it), and only
	// a success carries a cost on its row.
	{table: "mcp_tool_logs", requestColumn: "status", requestValue: "success"},
	// Relay calls. Governance counts every relay reply as a request, whatever its status, and
	// only a reply gets budget and rate limit ids on its row, so status is not a filter. A job
	// row (kind job) is a later settlement that adds cost only, so it is not a request. Relays
	// charge no tokens.
	{table: "relay_logs", requestColumn: "kind", requestValue: "call"},
}
