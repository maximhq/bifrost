package logstore

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The list projection and the billing projection answer different questions and must
// not converge.
//
// listSelectColumns serves /api/logs. Its comment records a real incident: including
// unbounded TEXT payloads pushed the response past Cloud Run's 32MB body limit and
// returned 500s. So it must stay free of the output blobs.
//
// billingSelectColumns serves cost recomputation, which reads those blobs to recover
// audio duration, TTS character counts, image counts and OCR pages — but it must carry
// nothing else, because a recompute holds a whole batch in memory at once.

// newProjectionTestStore builds a real sqlite-backed store so the projection tests
// can actually issue the queries. A temp file rather than ":memory:" because sqlite
// gives each connection its own in-memory database, and the store's pool uses more
// than one — the same reason newTestHybrid takes this approach.
func newProjectionTestStore(t *testing.T) *RDBLogStore {
	t.Helper()
	store, err := newSqliteLogStore(
		context.Background(),
		&SQLiteConfig{Path: filepath.Join(t.TempDir(), "projection.db")},
		testLogger{},
	)
	require.NoError(t, err)
	return store
}

func TestListProjectionExcludesOutputPayloadBlobs(t *testing.T) {
	cols := newProjectionTestStore(t).listSelectColumns()
	for blob := range billingPayloadColumns {
		if containsColumn(cols, blob) {
			t.Fatalf("listSelectColumns must not select %q: it serves /api/logs, where unbounded "+
				"payload columns reintroduce the Cloud Run 32MB body-limit failure", blob)
		}
	}
}

// TestListProjectionIncludesBillingScalars pins the columns whose absence produced the
// production overbill. cached_read_tokens gates the degraded-usage rebuild in
// DeserializeFields, and has_object / content_hidden decide whether a row can be
// hydrated at all. They are cheap scalars, so the list path carries them too.
func TestListProjectionIncludesBillingScalars(t *testing.T) {
	cols := newProjectionTestStore(t).listSelectColumns()
	for _, scalar := range []string{
		"cached_read_tokens",
		"has_object",
		"content_hidden",
		"service_tier",
		"speed",
		"inference_geo",
		"search_result_count",
	} {
		if !containsColumn(cols, scalar) {
			t.Fatalf("listSelectColumns is missing %q; cost recomputation cannot see it", scalar)
		}
	}
}

// TestBillingProjectionCarriesSearchResultCount is a Search-specific guard. The reprice rebuilds
// the response from the row instead of replaying it, so the result count is the only thing that
// tells a billed Search from a free no-match one. Dropping it from the projection silently makes
// every reprice treat both as empty and leave the row unpriced.
func TestBillingProjectionCarriesSearchResultCount(t *testing.T) {
	if cols := newProjectionTestStore(t).billingSelectColumns(); !containsColumn(cols, "search_result_count") {
		t.Fatal("billingSelectColumns is missing search_result_count; a Search reprice cannot tell a billed call from an empty one")
	}
	// The count is also not a payload column, so a large scalar page — which NULLs the payload
	// columns — must still carry it.
	if containsColumn(billingScalarSelectColumns(), "NULL AS search_result_count") {
		t.Fatal("the scalar projection NULLs search_result_count; it is a pricing input, not a payload")
	}
}

// listDetailOnlyColumns are the columns only the log detail sheet reads. The sheet
// renders from GET /api/logs/{id}, so /api/logs leaves them out.
var listDetailOnlyColumns = []string{
	"alias_model_family", "server_side_fallback_model", "served_model",
	"routing_engines_used", "complexity_mechanism",
	"model_router_id", "model_router_name",
	"video_generation_input", "cache_debug",
}

// TestListProjectionLeavesOutDetailOnlyColumns pins both sides of the trim: the
// detail-only columns stay out, and the ones a list reader still needs stay in.
func TestListProjectionLeavesOutDetailOnlyColumns(t *testing.T) {
	cols := newProjectionTestStore(t).listSelectColumns()
	for _, column := range listDetailOnlyColumns {
		assert.False(t, containsColumn(cols, column), "listSelectColumns must not select %q: only the detail sheet reads it", column)
	}
	for column, reader := range map[string]string{
		"is_passthrough":    "the logs table tags passthrough rows",
		"alias":             "Warp's log search tool reports it",
		"complexity_tier":   "Warp's log search tool reports it",
		"selected_key_name": "the handler attaches selected_key only when the name is set",
		"content_hidden":    "Warp skips hidden rows before hydrating them",
		"guardrail_debug":   "agent logs and the Guardrail Incidents view read it",
		"created_at":        "it is not omitempty, so a missing column serializes as the zero time",
	} {
		assert.True(t, containsColumn(cols, column), "listSelectColumns must select %q: %s", column, reader)
	}
}

// TestDetailOnlyFieldsServedByIDNotByList writes a row carrying every detail-only
// field and checks that the list row leaves the keys out while FindByID still
// returns each value.
func TestDetailOnlyFieldsServedByIDNotByList(t *testing.T) {
	ctx := context.Background()
	store := newProjectionTestStore(t)
	now := time.Now().UTC()
	family, fallback, served := "gpt-4o", "gpt-4o-2024-08-06", "gpt-4o-2024-11-20"
	mechanism, routerID, routerName := "llm", "router-1", "Support router"
	cacheID := "cache-1"
	entry := &Log{
		ID: "detail-only", Timestamp: now, Object: "chat_completion", Provider: "openai", Model: "gpt-4o", Status: "success",
		AliasModelFamily: &family, ServerSideFallbackModel: &fallback, ServedModel: &served,
		RoutingEnginesUsed: []string{"model-router"}, ComplexityMechanism: &mechanism,
		ModelRouterID: &routerID, ModelRouterName: &routerName,
		VideoGenerationInputParsed: &schemas.VideoGenerationInput{Prompt: "a cat"},
		CacheDebugParsed:           &schemas.BifrostCacheMetadata{CacheHit: true, CacheID: &cacheID},
	}
	require.NoError(t, entry.SerializeFields())
	require.NoError(t, store.Create(ctx, entry))

	list, err := store.SearchLogs(ctx, SearchFilters{RequestID: "detail-only"}, PaginationOptions{Limit: 1})
	require.NoError(t, err)
	require.Len(t, list.Logs, 1)
	body, err := sonic.Marshal(list.Logs[0])
	require.NoError(t, err)
	var row map[string]any
	require.NoError(t, sonic.Unmarshal(body, &row))
	for _, key := range listDetailOnlyColumns {
		assert.NotContains(t, row, key, "/api/logs must leave %q out of a list row", key)
	}
	createdAt, err := time.Parse(time.RFC3339Nano, row["created_at"].(string))
	require.NoError(t, err)
	assert.False(t, createdAt.IsZero(), "the list row must carry the real created_at")

	full, err := store.FindByID(ctx, "detail-only")
	require.NoError(t, err)
	require.NotNil(t, full.AliasModelFamily)
	assert.Equal(t, family, *full.AliasModelFamily)
	require.NotNil(t, full.ServerSideFallbackModel)
	assert.Equal(t, fallback, *full.ServerSideFallbackModel)
	require.NotNil(t, full.ServedModel)
	assert.Equal(t, served, *full.ServedModel)
	assert.Equal(t, []string{"model-router"}, full.RoutingEnginesUsed)
	require.NotNil(t, full.ComplexityMechanism)
	assert.Equal(t, mechanism, *full.ComplexityMechanism)
	require.NotNil(t, full.ModelRouterID)
	assert.Equal(t, routerID, *full.ModelRouterID)
	require.NotNil(t, full.ModelRouterName)
	assert.Equal(t, routerName, *full.ModelRouterName)
	require.NotNil(t, full.VideoGenerationInputParsed)
	assert.Equal(t, "a cat", full.VideoGenerationInputParsed.Prompt)
	require.NotNil(t, full.CacheDebugParsed)
	require.NotNil(t, full.CacheDebugParsed.CacheID)
	assert.Equal(t, cacheID, *full.CacheDebugParsed.CacheID)
}

func TestBillingProjectionSelectsEveryPricingInput(t *testing.T) {
	cols := newProjectionTestStore(t).billingSelectColumns()
	for _, scalar := range billingScalarColumns {
		if !containsColumn(cols, scalar) {
			t.Fatalf("billingSelectColumns is missing %q; pricing reads it", scalar)
		}
	}
}

// TestBillingProjectionGatesPayloadsByObjectType is the memory guard.
//
// image_generation_output serializes ImageData.B64JSON — full base64 image bytes,
// megabytes per image — while pricing only ever reads len(Data). Selecting these
// unconditionally would pull that for every row in a batch, including plain chat rows.
func TestBillingProjectionGatesPayloadsByObjectType(t *testing.T) {
	cols := newProjectionTestStore(t).billingSelectColumns()

	for blob, objectTypes := range billingPayloadColumns {
		if !strings.Contains(cols, "AS "+blob) {
			t.Fatalf("billingSelectColumns is missing %q; the modality patch-ins in "+
				"calculateCostForLog cannot restore per-second / per-page / per-image billing without it", blob)
		}
		if containsColumn(cols, blob) {
			t.Fatalf("%q is selected unconditionally; it must be gated on object_type so a "+
				"chat row never pulls an unrelated payload into memory", blob)
		}
		for _, objectType := range objectTypes {
			if !strings.Contains(cols, "'"+objectType+"'") {
				t.Fatalf("%q is not gated for object_type %q, so those rows would lose their billing payload", blob, objectType)
			}
		}
	}
}

// TestBillingProjectionOmitsColumnsPricingNeverReads enforces "only what is absolutely
// required". A recompute batch is held entirely in memory, so anything pricing does not
// read is pure ballast — and these are the expensive ones.
func TestBillingProjectionOmitsColumnsPricingNeverReads(t *testing.T) {
	cols := newProjectionTestStore(t).billingSelectColumns()
	for _, unused := range []string{
		"input_history",
		"responses_input_history",
		"output_message",
		"content_summary",
		"metadata",
		"speech_input",
		"transcription_input",
		"image_generation_input",
		"video_generation_input",
	} {
		if strings.Contains(cols, unused) {
			t.Fatalf("billingSelectColumns pulls %q, which pricing never reads; a recompute "+
				"holds the whole batch at once so this is wasted memory", unused)
		}
	}
}

// TestBillingProjectionDeliversModalityOutputsEndToEnd is the query-level counterpart
// to the string assertions above.
//
// calculateCostForLog patches audio duration, TTS character counts, image counts, and
// OCR pages back onto the reconstructed response by reading these Parsed fields. Since
// listSelectColumns never selected the underlying columns, those patch-ins were dead
// code on the recompute path and every one of those request types was priced off
// aggregate token counts alone.
func TestBillingProjectionDeliversModalityOutputsEndToEnd(t *testing.T) {
	store := newProjectionTestStore(t)
	ctx := context.Background()

	annotation := "annotated"
	seconds := "8"
	// object_type drives the CASE gate, so each payload needs a row of its own type.
	rows := []*Log{
		{
			ID: "speech-1", Object: "speech", Provider: "openai", Model: "gpt-4o-mini-tts",
			SpeechOutputParsed: &schemas.BifrostSpeechResponse{
				Usage: &schemas.SpeechUsage{InputTokens: 40, InputChars: 512, TotalTokens: 40},
			},
		},
		{
			ID: "transcription-1", Object: "transcription", Provider: "openai", Model: "whisper-1",
			TranscriptionOutputParsed: &schemas.BifrostTranscriptionResponse{
				Usage: &schemas.TranscriptionUsage{Seconds: new(float64(31))},
			},
		},
		{
			ID: "video-1", Object: "video_generation", Provider: "openai", Model: "sora",
			VideoGenerationOutputParsed: &schemas.BifrostVideoGenerationResponse{Seconds: &seconds},
		},
		{
			ID: "ocr-1", Object: "ocr", Provider: "mistral", Model: "mistral-ocr",
			OCROutputParsed: &schemas.BifrostOCRResponse{
				Pages:              []schemas.OCRPage{{}, {}, {}},
				UsageInfo:          &schemas.OCRUsageInfo{PagesProcessed: 3},
				DocumentAnnotation: &annotation,
			},
		},
	}
	for i, r := range rows {
		r.Timestamp = time.Now().UTC().Add(time.Duration(i) * time.Second)
		r.Status = "success"
		require.NoError(t, r.SerializeFields())
		require.NoError(t, store.Create(ctx, r))
	}

	listResult, err := store.SearchLogs(ctx, SearchFilters{}, PaginationOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, listResult.Logs, len(rows))
	for _, got := range listResult.Logs {
		assert.Nil(t, got.OCROutputParsed,
			"the list projection must keep omitting the output blobs; /api/logs has a body-size limit to respect")
		assert.Nil(t, got.SpeechOutputParsed)
	}

	billingResult, err := store.SearchLogsForBilling(ctx, SearchFilters{}, PaginationOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, billingResult.Logs, len(rows))

	byID := make(map[string]*Log, len(billingResult.Logs))
	for i := range billingResult.Logs {
		byID[billingResult.Logs[i].ID] = &billingResult.Logs[i]
	}

	speech := byID["speech-1"]
	require.NotNil(t, speech.SpeechOutputParsed, "TTS per-character billing needs speech_output")
	assert.Equal(t, 512, speech.SpeechOutputParsed.Usage.InputChars)
	assert.Nil(t, speech.OCROutputParsed, "a speech row must not pull the OCR payload")

	transcription := byID["transcription-1"]
	require.NotNil(t, transcription.TranscriptionOutputParsed, "per-second audio billing needs transcription_output")
	require.NotNil(t, transcription.TranscriptionOutputParsed.Usage.Seconds)
	assert.Equal(t, float64(31), *transcription.TranscriptionOutputParsed.Usage.Seconds)

	video := byID["video-1"]
	require.NotNil(t, video.VideoGenerationOutputParsed, "per-second video billing needs video_generation_output")
	assert.Equal(t, "8", *video.VideoGenerationOutputParsed.Seconds)

	ocr := byID["ocr-1"]
	require.NotNil(t, ocr.OCROutputParsed, "per-page OCR billing needs ocr_output")
	assert.Equal(t, 3, ocr.OCROutputParsed.UsageInfo.PagesProcessed)
	require.NotNil(t, ocr.OCROutputParsed.DocumentAnnotation, "the annotation surcharge is keyed off this field")
}

// TestBillingProjectionStripsGeneratedImageBytes pins the OOM guard. Pricing needs the
// image count, never the images: extractCostInput passes len(Data) to
// populateOutputImageCount and nothing reads B64JSON, which can be megabytes per image.
func TestBillingProjectionStripsGeneratedImageBytes(t *testing.T) {
	store := newProjectionTestStore(t)
	ctx := context.Background()

	size := "1024x1024"
	entry := &Log{
		ID:        "image-1",
		Timestamp: time.Now().UTC(),
		Object:    "image_generation",
		Provider:  "openai",
		Model:     "gpt-image-1",
		Status:    "success",
		ImageGenerationOutputParsed: &schemas.BifrostImageGenerationResponse{
			Data: []schemas.ImageData{
				{B64JSON: strings.Repeat("A", 4096), RevisedPrompt: "a cat"},
				{B64JSON: strings.Repeat("B", 4096)},
			},
			ImageGenerationResponseParameters: &schemas.ImageGenerationResponseParameters{Size: size},
		},
	}
	require.NoError(t, entry.SerializeFields())
	require.NoError(t, store.Create(ctx, entry))

	result, err := store.SearchLogsForBilling(ctx, SearchFilters{}, PaginationOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, result.Logs, 1)
	got := result.Logs[0]

	require.NotNil(t, got.ImageGenerationOutputParsed)
	assert.Len(t, got.ImageGenerationOutputParsed.Data, 2,
		"the image count drives per-image pricing and must survive")
	require.NotNil(t, got.ImageGenerationOutputParsed.ImageGenerationResponseParameters)
	assert.Equal(t, size, got.ImageGenerationOutputParsed.Size, "size drives per-pixel pricing")

	for i, img := range got.ImageGenerationOutputParsed.Data {
		assert.Empty(t, img.B64JSON, "generated image bytes must be released at index %d; pricing never reads them", i)
	}
	assert.Empty(t, got.ImageGenerationOutput,
		"the serialized column still holds the base64 and must be released once parsed")
}

// containsColumn matches a bare column name in a SELECT clause. It deliberately does
// not match a name that only appears inside a CASE expression, so the gating tests can
// tell "selected unconditionally" from "selected for its own object_type".
func containsColumn(clause, column string) bool {
	for _, part := range strings.Split(clause, ",") {
		if strings.TrimSpace(part) == column {
			return true
		}
	}
	return false
}

// TestBillingProjectionDeliversSearchResultCountEndToEnd is the query-level counterpart for Search.
//
// A Search row's result pages are never stored (see rawResponseIsLoggable in the logging plugin),
// so search_result_count is the only pricing input the row carries for it: an empty result set is
// free, a matching one owes the configured per-request fee. This pins that the column survives a
// real write and a billing read, is unaffected by a row whose payload was offloaded, and is absent
// on a row written before it existed.
func TestBillingProjectionDeliversSearchResultCountEndToEnd(t *testing.T) {
	store := newProjectionTestStore(t)
	ctx := context.Background()

	base := time.Now().UTC()
	matched := &Log{
		ID: "search-matched", Timestamp: base, Object: "search", Provider: "deepseek",
		Model: "deepseek-search", Status: "success", SearchResultCount: new(3),
	}
	empty := &Log{
		ID: "search-empty", Timestamp: base.Add(time.Second), Object: "search", Provider: "deepseek",
		Model: "deepseek-search", Status: "success", SearchResultCount: new(0),
	}
	// Offloaded payloads are NULL on the row; the count must survive that, or every hybrid-store
	// Search reprices as if it had no results.
	offloaded := &Log{
		ID: "search-offloaded", Timestamp: base.Add(2 * time.Second), Object: "search", Provider: "deepseek",
		Model: "deepseek-search", Status: "success", HasObject: true, SearchResultCount: new(7),
	}
	legacy := &Log{
		ID: "search-legacy", Timestamp: base.Add(3 * time.Second), Object: "search", Provider: "deepseek",
		Model: "deepseek-search", Status: "success",
	}
	for _, r := range []*Log{matched, empty, offloaded, legacy} {
		require.NoError(t, r.SerializeFields())
		require.NoError(t, store.Create(ctx, r))
	}

	for name, columns := range map[string]bool{"full": false, "scalar": true} {
		t.Run(name, func(t *testing.T) {
			result, err := store.SearchLogsForBilling(ctx, SearchFilters{}, PaginationOptions{Limit: 10, OmitBillingPayloads: columns})
			require.NoError(t, err)
			byID := make(map[string]*Log, len(result.Logs))
			for i := range result.Logs {
				byID[result.Logs[i].ID] = &result.Logs[i]
			}

			require.NotNil(t, byID["search-matched"].SearchResultCount)
			assert.Equal(t, 3, *byID["search-matched"].SearchResultCount)
			require.NotNil(t, byID["search-empty"].SearchResultCount, "an empty result set is 0, not absent")
			assert.Zero(t, *byID["search-empty"].SearchResultCount)
			require.NotNil(t, byID["search-offloaded"].SearchResultCount, "the count is not a payload field")
			assert.Equal(t, 7, *byID["search-offloaded"].SearchResultCount)
			assert.Nil(t, byID["search-legacy"].SearchResultCount, "a row written before the column stays NULL")
		})
	}
}

// TestClientIPRoundTripsThroughListQueries pins that client_ip reaches the list views of LLM, MCP and relay logs.
func TestClientIPRoundTripsThroughListQueries(t *testing.T) {
	ctx := context.Background()
	store := newProjectionTestStore(t)
	now := time.Now().UTC()
	ip, email := "2001:db8::7", "ada@example.com"

	llm := &Log{ID: "llm-ip", Timestamp: now, Object: "chat_completion", Provider: "openai", Model: "gpt-4o", Status: "success", ClientIP: &ip, UserEmail: &email}
	require.NoError(t, llm.SerializeFields())
	require.NoError(t, store.Create(ctx, llm))
	noIP := &Log{ID: "llm-no-ip", Timestamp: now.Add(-time.Second), Object: "chat_completion", Provider: "openai", Model: "gpt-4o", Status: "success"}
	require.NoError(t, noIP.SerializeFields())
	require.NoError(t, store.Create(ctx, noIP))
	list, err := store.SearchLogs(ctx, SearchFilters{}, PaginationOptions{Limit: 10})
	require.NoError(t, err)
	byID := map[string]Log{}
	for _, l := range list.Logs {
		byID[l.ID] = l
	}
	require.NotNil(t, byID["llm-ip"].ClientIP, "the list projection must select client_ip")
	assert.Equal(t, ip, *byID["llm-ip"].ClientIP)
	require.NotNil(t, byID["llm-ip"].UserEmail, "the list projection must select user_email")
	assert.Equal(t, email, *byID["llm-ip"].UserEmail)
	assert.Nil(t, byID["llm-no-ip"].UserEmail)
	assert.Nil(t, byID["llm-no-ip"].ClientIP, "an absent IP stays NULL")

	require.NoError(t, store.CreateMCPToolLog(ctx, &MCPToolLog{ID: "mcp-ip", Timestamp: now, ToolName: "search", ServerLabel: "srv", Status: "success", CreatedAt: now, ClientIP: &ip, UserEmail: &email}))
	mcp, err := store.SearchMCPToolLogs(ctx, MCPToolLogSearchFilters{}, PaginationOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, mcp.Logs, 1)
	require.NotNil(t, mcp.Logs[0].ClientIP)
	assert.Equal(t, ip, *mcp.Logs[0].ClientIP)
	require.NotNil(t, mcp.Logs[0].UserEmail)
	assert.Equal(t, email, *mcp.Logs[0].UserEmail)

	_, err = store.BatchCreateRelayLogsIfNotExists(ctx, []*RelayLog{{ID: "relay-ip", RequestID: "relay-ip", Timestamp: now, RelayName: "docs", Status: RelayLogStatusSuccess, ClientIP: &ip, UserEmail: &email}})
	require.NoError(t, err)
	relay, err := store.SearchRelayLogs(ctx, RelayLogFilters{}, PaginationOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, relay.Logs, 1)
	require.NotNil(t, relay.Logs[0].ClientIP)
	assert.Equal(t, ip, *relay.Logs[0].ClientIP)
	require.NotNil(t, relay.Logs[0].UserEmail)
	assert.Equal(t, email, *relay.Logs[0].UserEmail)
}
