package handlers

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/maximhq/bifrost/framework/traceingest"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// langfuseAuth is the header a Langfuse SDK sends: Basic public:secret, set to the dashboard
// username and password.
func langfuseAuth() map[string]string {
	return map[string]string{"Authorization": "Basic " + base64.StdEncoding.EncodeToString([]byte(traceTestUser+":"+traceTestPassword)), "Content-Type": "application/json"}
}

// getOK sends a GET and returns the response, requiring the 200 an SDK accepts.
func (e *traceIngestTestEnv) getOK(t *testing.T, path string, headers map[string]string) *fasthttp.RequestCtx {
	t.Helper()
	resp := e.do(fasthttp.MethodGet, path, headers, nil)
	require.Equal(t, fasthttp.StatusOK, resp.Response.StatusCode(), path+": "+string(resp.Response.Body()))
	return resp
}

// An observation event that reuses its trace id as its own id is reported as a per-event error and
// the events beside it are stored.
func TestLangfuseLegacyBatchRefusesAnObservationWithTheTraceID(t *testing.T) {
	ctx := context.Background()
	env := newTraceIngestTestEnv(t)
	batch := `{"batch":[
		{"id":"e1","type":"trace-create","timestamp":"2026-11-12T10:00:00Z","body":{"id":"tr-9","name":"chat-app"}},
		{"id":"e2","type":"generation-create","timestamp":"2026-11-12T10:00:00Z","body":{"id":"tr-9","traceId":"tr-9","name":"clash"}},
		{"id":"e3","type":"generation-create","timestamp":"2026-11-12T10:00:00Z","body":{"id":"gen-9","traceId":"tr-9","name":"llm"}}
	]}`
	resp := env.do(fasthttp.MethodPost, "/tracing/langfuse/api/public/ingestion", langfuseAuth(), []byte(batch))
	require.Equal(t, fasthttp.StatusMultiStatus, resp.Response.StatusCode(), string(resp.Response.Body()))
	var result struct {
		Errors []struct {
			ID     string `json:"id"`
			Status int    `json:"status"`
		} `json:"errors"`
	}
	require.NoError(t, sonic.Unmarshal(resp.Response.Body(), &result))
	require.Len(t, result.Errors, 1)
	assert.Equal(t, "e2", result.Errors[0].ID)
	assert.Equal(t, 400, result.Errors[0].Status)
	spans, err := env.store.ListTraceSpans(ctx, "p1", "tr-9")
	require.NoError(t, err)
	assert.Len(t, spans, 2, "the trace and the sibling observation are stored")
}

// TestLangfuseLegacyBatchAnswers207PerEvent pins POST /api/public/ingestion: each event gets its
// own result, a malformed event does not fail the good ones, and the trace, its observation, the
// update and the score all land.
func TestLangfuseLegacyBatchAnswers207PerEvent(t *testing.T) {
	ctx := context.Background()
	env := newTraceIngestTestEnv(t)
	batch := `{"batch":[
		{"id":"e1","type":"trace-create","timestamp":"2026-11-12T10:00:00Z","body":{"id":"tr-1","name":"chat-app","sessionId":"s1","userId":"u1","tags":["prod"]}},
		{"id":"e2","type":"generation-create","timestamp":"2026-11-12T10:00:00Z","body":{"id":"gen-1","traceId":"tr-1","name":"llm","model":"gpt-4o","startTime":"2026-11-12T10:00:00.100Z","input":[{"role":"user","content":"hi"}]}},
		{"id":"e3","type":"generation-update","timestamp":"2026-11-12T10:00:02Z","body":{"id":"gen-1","traceId":"tr-1","endTime":"2026-11-12T10:00:01.100Z","output":"hello","usage":{"input":9,"output":3,"total":12}}},
		{"id":"e4","type":"score-create","timestamp":"2026-11-12T10:00:03Z","body":{"traceId":"tr-1","name":"helpful","value":0.8}},
		{"id":"e5","type":"span-create","timestamp":"2026-11-12T10:00:03Z","body":{"name":"no ids"}},
		{"id":"e6","type":"sdk-log","timestamp":"2026-11-12T10:00:03Z","body":{"log":"debug"}}
	],"metadata":{"sdk_name":"python"}}`
	resp := env.do(fasthttp.MethodPost, "/tracing/langfuse/api/public/ingestion", langfuseAuth(), []byte(batch))
	require.Equal(t, fasthttp.StatusMultiStatus, resp.Response.StatusCode(), string(resp.Response.Body()))
	var result struct {
		Successes []struct {
			ID     string `json:"id"`
			Status int    `json:"status"`
		} `json:"successes"`
		Errors []struct {
			ID     string `json:"id"`
			Status int    `json:"status"`
		} `json:"errors"`
	}
	require.NoError(t, sonic.Unmarshal(resp.Response.Body(), &result))
	assert.Len(t, result.Successes, 5)
	assert.Equal(t, 201, result.Successes[0].Status)
	require.Len(t, result.Errors, 1)
	assert.Equal(t, "e5", result.Errors[0].ID)
	assert.Equal(t, 400, result.Errors[0].Status)

	spans, err := env.store.ListTraceSpans(ctx, "p1", "tr-1")
	require.NoError(t, err)
	require.Len(t, spans, 2)
	byID := map[string]*logstore.TraceSpan{}
	for _, span := range spans {
		byID[span.SpanID] = span
	}
	generation := byID["gen-1"]
	assert.Equal(t, "tr-1", generation.ParentSpanID)
	assert.Equal(t, "hello", generation.Output)
	assert.Equal(t, 12, generation.TotalTokens)
	assert.False(t, generation.Partial)

	require.NoError(t, env.service.FlushRollups(ctx))
	trace, err := env.store.FindTrace(ctx, "p1", "tr-1")
	require.NoError(t, err)
	assert.Equal(t, "chat-app", trace.Name)
	assert.Equal(t, "s1", trace.SessionID)
	assert.Equal(t, map[string]float64{"helpful": 0.8}, trace.ScoresParsed)
	assert.False(t, trace.InProgress, "the trace ends when its only generation has ended")
	require.NotNil(t, trace.DurationMs)
	assert.InDelta(t, 1100, *trace.DurationMs, 1)

	assert.Equal(t, fasthttp.StatusUnauthorized, env.do(fasthttp.MethodPost, "/tracing/langfuse/api/public/ingestion", map[string]string{"Authorization": "Basic " + base64.StdEncoding.EncodeToString([]byte("pk:sk-wrong"))}, []byte(batch)).Response.StatusCode())
}

// TestLangfuseOTLPScoresMediaAndTraceURL pins the rest of the Langfuse surface an SDK touches: the
// OTLP route with Basic auth, the auth check, a score posted on its own, media upload with reuse
// of a file already held, trace deletion, and the redirect of the URL get_trace_url() prints.
func TestLangfuseOTLPScoresMediaAndTraceURL(t *testing.T) {
	ctx := context.Background()
	env := newTraceIngestTestEnv(t)
	auth := langfuseAuth()

	otlp := map[string]string{"Authorization": auth["Authorization"], "Content-Type": "application/x-protobuf"}
	resp := env.do(fasthttp.MethodPost, "/tracing/langfuse/api/public/otel/v1/traces", otlp, otlpTestExport(t, otlpString("service.name", "would-be-a-project")))
	require.Equal(t, fasthttp.StatusOK, resp.Response.StatusCode(), string(resp.Response.Body()))
	spans, err := env.store.ListTraceSpans(ctx, "p1", otlpTestTrace)
	require.NoError(t, err)
	require.Len(t, spans, 3, "the key decides the project: a resource attribute does not")
	assert.Equal(t, logstore.TraceSourceLangfuse, spans[0].Source)

	projects := env.do(fasthttp.MethodGet, "/tracing/langfuse/api/public/projects", auth, nil)
	require.Equal(t, fasthttp.StatusOK, projects.Response.StatusCode())
	// Langfuse 5 validates organization as a required field: without it auth_check() and get_trace_url() raise.
	assert.JSONEq(t, `{"data":[{"id":"p1","name":"agent","metadata":{},"organization":{"id":"bifrost","name":"Bifrost"}}]}`, string(projects.Response.Body()))
	assert.Equal(t, fasthttp.StatusUnauthorized, env.do(fasthttp.MethodGet, "/tracing/langfuse/api/public/projects", nil, nil).Response.StatusCode())
	assert.Equal(t, fasthttp.StatusOK, env.do(fasthttp.MethodGet, "/tracing/langfuse/api/public/health", nil, nil).Response.StatusCode())

	score := env.do(fasthttp.MethodPost, "/tracing/langfuse/api/public/scores", auth, []byte(`{"id":"sc-1","traceId":"`+otlpTestTrace+`","observationId":"`+otlpTestLLM+`","name":"quality","value":"good","dataType":"CATEGORICAL"}`))
	require.Equal(t, fasthttp.StatusOK, score.Response.StatusCode(), string(score.Response.Body()))
	assert.JSONEq(t, `{"id":"sc-1"}`, string(score.Response.Body()))
	scores, err := env.store.ListTraceScores(ctx, "p1", otlpTestTrace)
	require.NoError(t, err)
	require.Len(t, scores, 1)
	assert.Equal(t, "good", scores[0].StringValue)
	assert.Equal(t, fasthttp.StatusBadRequest, env.do(fasthttp.MethodPost, "/tracing/langfuse/api/public/scores", auth, []byte(`{"name":"quality"}`)).Response.StatusCode())

	// Langfuse 5 posts scores as an array: 202 when every one is taken, 207 with counts otherwise.
	batch := env.do(fasthttp.MethodPost, "/tracing/langfuse/api/public/scores", auth, []byte(`[{"traceId":"`+otlpTestTrace+`","name":"helpful","value":1,"dataType":"BOOLEAN"},{"traceId":"`+otlpTestTrace+`","name":"tone","value":"formal"}]`))
	require.Equal(t, fasthttp.StatusAccepted, batch.Response.StatusCode(), string(batch.Response.Body()))
	assert.JSONEq(t, `{"message":"Accepted"}`, string(batch.Response.Body()))
	partial := env.do(fasthttp.MethodPost, "/tracing/langfuse/api/public/scores", auth, []byte(`[{"traceId":"`+otlpTestTrace+`","name":"speed","value":0.5},{"name":"no trace"}]`))
	require.Equal(t, fasthttp.StatusMultiStatus, partial.Response.StatusCode())
	var counts struct {
		Accepted int              `json:"accepted"`
		Rejected int              `json:"rejected"`
		Errors   []map[string]any `json:"errors"`
	}
	require.NoError(t, sonic.Unmarshal(partial.Response.Body(), &counts))
	assert.Equal(t, 1, counts.Accepted)
	assert.Equal(t, 1, counts.Rejected)
	require.Len(t, counts.Errors, 1)
	assert.NotEmpty(t, counts.Errors[0]["message"])
	// An item that is not an object is rejected on its own; the rest of the batch is stored.
	mixed := env.do(fasthttp.MethodPost, "/tracing/langfuse/api/public/scores", auth, []byte(`[{"traceId":"`+otlpTestTrace+`","name":"mixed","value":1},42]`))
	require.Equal(t, fasthttp.StatusMultiStatus, mixed.Response.StatusCode(), string(mixed.Response.Body()))
	counts.Accepted, counts.Rejected, counts.Errors = 0, 0, nil
	require.NoError(t, sonic.Unmarshal(mixed.Response.Body(), &counts))
	assert.Equal(t, 1, counts.Accepted)
	assert.Equal(t, 1, counts.Rejected)
	require.Len(t, counts.Errors, 1)
	assert.NotEmpty(t, counts.Errors[0]["message"])
	scores, err = env.store.ListTraceScores(ctx, "p1", otlpTestTrace)
	require.NoError(t, err)
	assert.True(t, slices.ContainsFunc(scores, func(score *logstore.TraceScore) bool { return score.Name == "mixed" }), "the valid score of a mixed batch is stored")
	assert.Len(t, scores, 5, "the single score, both batch scores and the accepted half of each partial batch")

	mediaBody := []byte(`{"traceId":"` + otlpTestTrace + `","contentType":"image/png","contentLength":9,"sha256Hash":"6oAzQ2Pu0UXf7uUeuufcPxzX0MeHn4v9IHDAYdPDP1Y=","field":"input"}`)
	media := env.do(fasthttp.MethodPost, "/tracing/langfuse/api/public/media", auth, mediaBody)
	require.Equal(t, fasthttp.StatusCreated, media.Response.StatusCode(), string(media.Response.Body()))
	var created struct {
		MediaID   string  `json:"mediaId"`
		UploadURL *string `json:"uploadUrl"`
	}
	require.NoError(t, sonic.Unmarshal(media.Response.Body(), &created))
	// Langfuse 5 computes the id itself (url-safe base64 of the SHA-256, first 22 characters) and
	// cancels the upload when the server answers with another one.
	assert.Equal(t, "6oAzQ2Pu0UXf7uUeuufcPx", created.MediaID)
	require.NotNil(t, created.UploadURL)
	// The stored upload is scoped to the project, so one file in two projects is two uploads.
	storedID := "lf-p1-" + created.MediaID
	assert.True(t, strings.HasPrefix(*created.UploadURL, "http://bifrost.test/tracing/uploads/"+storedID+"?token="), *created.UploadURL)
	require.Equal(t, fasthttp.StatusOK, env.do(fasthttp.MethodPut, strings.TrimPrefix(*created.UploadURL, "http://bifrost.test"), map[string]string{"Content-Type": "image/png"}, []byte("png-bytes")).Response.StatusCode())
	assert.Equal(t, fasthttp.StatusNoContent, env.do(fasthttp.MethodPatch, "/tracing/langfuse/api/public/media/"+created.MediaID, auth, []byte(`{"uploadedAt":"2026-11-12T10:00:00Z","uploadHttpStatus":200}`)).Response.StatusCode())
	again := env.do(fasthttp.MethodPost, "/tracing/langfuse/api/public/media", auth, mediaBody)
	require.Equal(t, fasthttp.StatusCreated, again.Response.StatusCode())
	assert.JSONEq(t, `{"mediaId":"`+created.MediaID+`","uploadUrl":null}`, string(again.Response.Body()), "a file the project already holds is not uploaded again")
	assert.Equal(t, fasthttp.StatusOK, env.do(fasthttp.MethodGet, "/tracing/langfuse/api/public/media/"+created.MediaID, auth, nil).Response.StatusCode())

	// The dashboard serves the file back, never as a page that could run script.
	traces, err := NewTracesHandler(env.store, embeddedConfigStore{}, env.handler, logger)
	require.NoError(t, err)
	traces.RegisterRoutes(env.router)
	download := env.do(fasthttp.MethodGet, "/api/traces/uploads/"+storedID, nil, nil)
	require.Equal(t, fasthttp.StatusOK, download.Response.StatusCode())
	assert.Equal(t, "png-bytes", string(download.Response.Body()))
	assert.Equal(t, "nosniff", string(download.Response.Header.Peek("X-Content-Type-Options")))

	redirect := env.do(fasthttp.MethodGet, "/tracing/langfuse/project/p1/traces/"+otlpTestTrace, nil, nil)
	assert.Equal(t, fasthttp.StatusFound, redirect.Response.StatusCode())
	assert.Contains(t, string(redirect.Response.Header.Peek("Location")), "/workspace/tracing?project=p1&trace="+otlpTestTrace)

	require.Equal(t, fasthttp.StatusOK, env.do(fasthttp.MethodDelete, "/tracing/langfuse/api/public/traces/"+otlpTestTrace, auth, nil).Response.StatusCode())
	spans, err = env.store.ListTraceSpans(ctx, "p1", otlpTestTrace)
	require.NoError(t, err)
	assert.Empty(t, spans)
}

// A Langfuse upload id is derived from the file's SHA-256, so anyone who knows the file can compute
// the upload URL. The receiver checks the bytes against that hash, so only the file itself lands.
func TestLangfuseUploadAcceptsOnlyTheHashedBytes(t *testing.T) {
	env := newTraceIngestTestEnv(t)
	auth := langfuseAuth()
	real := []byte("the real image bytes")
	sum := sha256.Sum256(real)
	body := []byte(`{"traceId":"` + otlpTestTrace + `","contentType":"image/png","contentLength":20,"sha256Hash":"` + base64.StdEncoding.EncodeToString(sum[:]) + `","field":"input"}`)
	media := env.do(fasthttp.MethodPost, "/tracing/langfuse/api/public/media", auth, body)
	require.Equal(t, fasthttp.StatusCreated, media.Response.StatusCode(), string(media.Response.Body()))
	var created struct {
		UploadURL string `json:"uploadUrl"`
	}
	require.NoError(t, sonic.Unmarshal(media.Response.Body(), &created))
	uploadPath := strings.TrimPrefix(created.UploadURL, "http://bifrost.test")

	forged := env.do(fasthttp.MethodPut, uploadPath, map[string]string{"Content-Type": "image/png"}, []byte("something else entirely"))
	assert.Equal(t, fasthttp.StatusBadRequest, forged.Response.StatusCode(), "bytes that do not match the hash are refused")
	ok := env.do(fasthttp.MethodPut, uploadPath, map[string]string{"Content-Type": "image/png"}, real)
	assert.Equal(t, fasthttp.StatusOK, ok.Response.StatusCode(), string(ok.Response.Body()))
}

// A media request names the file by its SHA-256, which becomes part of the upload id and URL, so a
// hash that is not a base64 SHA-256 digest is refused and creates no upload.
func TestLangfuseMediaRefusesAHashThatIsNotASHA256Digest(t *testing.T) {
	ctx := context.Background()
	env := newTraceIngestTestEnv(t)
	auth := langfuseAuth()
	short := base64.StdEncoding.EncodeToString(make([]byte, 31))
	for _, hash := range []string{"A", "a?b#c", short} {
		body := []byte(`{"traceId":"` + otlpTestTrace + `","contentType":"image/png","contentLength":9,"sha256Hash":"` + hash + `","field":"input"}`)
		response := env.do(fasthttp.MethodPost, "/tracing/langfuse/api/public/media", auth, body)
		assert.Equal(t, fasthttp.StatusBadRequest, response.Response.StatusCode(), "hash %q: %s", hash, string(response.Response.Body()))
		_, err := env.store.FindTraceUpload(ctx, langfuseUploadID("p1", langfuseMediaID(hash)))
		assert.Error(t, err, "hash %q creates no upload", hash)
	}
	sum := sha256.Sum256([]byte("a real file"))
	body := []byte(`{"traceId":"` + otlpTestTrace + `","contentType":"image/png","contentLength":11,"sha256Hash":"` + base64.StdEncoding.EncodeToString(sum[:]) + `","field":"input"}`)
	assert.Equal(t, fasthttp.StatusCreated, env.do(fasthttp.MethodPost, "/tracing/langfuse/api/public/media", auth, body).Response.StatusCode())
}

// A file whose first upload never came is reopened under the same media id, and a later request for
// the same file finds that upload: it is reused while open and not uploaded again once done.
func TestLangfuseReopenedMediaIsFoundByItsHash(t *testing.T) {
	ctx := context.Background()
	env := newTraceIngestTestEnv(t)
	auth := langfuseAuth()
	real := []byte("an image whose first upload never came")
	sum := sha256.Sum256(real)
	hash := base64.StdEncoding.EncodeToString(sum[:])
	staleID := langfuseUploadID("p1", langfuseMediaID(hash))
	require.NoError(t, env.store.CreateTraceUpload(ctx, &logstore.TraceUpload{ID: staleID, ProjectID: "p1", Source: logstore.TraceSourceLangfuse,
		Status: logstore.TraceUploadStatusPending, CreatedAt: time.Now().UTC().Add(-time.Hour)}))
	body := []byte(`{"traceId":"` + otlpTestTrace + `","contentType":"image/png","contentLength":38,"sha256Hash":"` + hash + `","field":"input"}`)
	request := func() (string, *string) {
		response := env.do(fasthttp.MethodPost, "/tracing/langfuse/api/public/media", auth, body)
		require.Equal(t, fasthttp.StatusCreated, response.Response.StatusCode(), string(response.Response.Body()))
		var created struct {
			MediaID   string  `json:"mediaId"`
			UploadURL *string `json:"uploadUrl"`
		}
		require.NoError(t, sonic.Unmarshal(response.Response.Body(), &created))
		return created.MediaID, created.UploadURL
	}

	mediaID, uploadURL := request()
	assert.Equal(t, langfuseMediaID(hash), mediaID, "the SDK's media id is kept when a stale upload is reopened")
	require.NotNil(t, uploadURL)
	again, uploadURL := request()
	assert.Equal(t, mediaID, again, "the open reopened upload is reused")
	require.NotNil(t, uploadURL)
	uploadPath := strings.TrimPrefix(*uploadURL, "http://bifrost.test")
	require.Equal(t, fasthttp.StatusOK, env.do(fasthttp.MethodPut, uploadPath, map[string]string{"Content-Type": "image/png"}, real).Response.StatusCode())
	done, uploadURL := request()
	assert.Equal(t, mediaID, done, "a finished reopened upload is found by the file's hash")
	assert.Nil(t, uploadURL, "a file the project already holds is not uploaded again")
}

// A media lookup is a read: it must not create the default project, which would be a write with no
// audit event. A project that does not exist answers 404.
func TestLangfuseGetMediaDoesNotCreateAProject(t *testing.T) {
	env := newTraceIngestTestEnvWith(t, traceingest.Config{DefaultProjectName: "fresh"})
	response := env.do(fasthttp.MethodGet, "/tracing/langfuse/api/public/media/6oAzQ2Pu0UXf7uUeuufcPx", langfuseAuth(), nil)
	assert.Equal(t, fasthttp.StatusNotFound, response.Response.StatusCode(), string(response.Response.Body()))
	env.config.mu.Lock()
	defer env.config.mu.Unlock()
	assert.Len(t, env.config.projects, 1, "only the seeded project exists: the read created nothing")
	assert.Empty(t, auditEvents(response))
}

// An uploaded file is shown in place only when its media type is a supported one, whatever
// parameters or case the SDK sent it with: SVG and types that do not parse are downloads.
func TestUploadDispositionReadsTheMediaType(t *testing.T) {
	ctx := context.Background()
	env := newTraceIngestTestEnv(t)
	traces, err := NewTracesHandler(env.store, embeddedConfigStore{}, env.handler, logger)
	require.NoError(t, err)
	traces.RegisterRoutes(env.router)
	for contentType, want := range map[string]string{
		"image/png":                    "inline",
		"image/png; charset=binary":    "inline",
		"IMAGE/JPEG":                   "inline",
		"audio/mpeg":                   "inline",
		"image/svg+xml":                "attachment",
		"image/svg+xml;charset=utf-8":  "attachment",
		"Image/SVG+XML ; charset=utf8": "attachment",
		"text/html":                    "attachment",
		"image/png; =broken":           "attachment",
		"":                             "attachment",
	} {
		id := "upload-" + strings.NewReplacer("/", "-", ";", "-", " ", "", "=", "-", "+", "-").Replace(contentType) + "-" + want
		require.NoError(t, env.store.CreateTraceUpload(ctx, &logstore.TraceUpload{ID: id, ProjectID: "p1", Source: logstore.TraceSourceLangfuse,
			ContentType: contentType, Status: logstore.TraceUploadStatusDone, Data: []byte("bytes")}))
		download := env.do(fasthttp.MethodGet, "/api/traces/uploads/"+id, nil, nil)
		require.Equal(t, fasthttp.StatusOK, download.Response.StatusCode(), contentType)
		assert.Equal(t, want, string(download.Response.Header.Peek("Content-Disposition")), "content type %q", contentType)
	}
}

// The trace URL the SDK prints redirects into the dashboard under the configured base path.
func TestLangfuseTraceURLRedirectKeepsTheBasePath(t *testing.T) {
	lib.SetBasePath("/bifrost")
	t.Cleanup(func() { lib.SetBasePath("") })
	env := newTraceIngestTestEnv(t)
	redirect := env.do(fasthttp.MethodGet, "/tracing/langfuse/project/p1/traces/"+otlpTestTrace, nil, nil)
	require.Equal(t, fasthttp.StatusFound, redirect.Response.StatusCode())
	assert.Contains(t, string(redirect.Response.Header.Peek("Location")), "/bifrost/workspace/tracing?project=p1&trace="+otlpTestTrace)
}

// Deleting a trace waits for commits already queued for it, so a commit that read the trace's
// parts before the delete does not write its spans back after it.
func TestLangfuseDeleteTraceWaitsForQueuedCommits(t *testing.T) {
	ctx := context.Background()
	blocking := &blockingSpanStore{entered: make(chan struct{}), release: make(chan struct{})}
	env := newTraceIngestTestEnvOver(t, traceingest.Config{}, func(store logstore.LogStore) logstore.LogStore {
		blocking.LogStore = store
		return blocking
	})
	batch := `{"batch":[{"id":"e1","type":"trace-create","timestamp":"2026-11-12T10:00:00Z","body":{"id":"late","name":"run"}}]}`
	ingested := make(chan int, 1)
	go func() {
		ingested <- env.do(fasthttp.MethodPost, "/tracing/langfuse/api/public/ingestion", langfuseAuth(), []byte(batch)).Response.StatusCode()
	}()
	blocking.awaitBlocked(t, ingested)
	go func() {
		time.Sleep(200 * time.Millisecond)
		blocking.unblock()
	}()
	resp := env.do(fasthttp.MethodDelete, "/tracing/langfuse/api/public/traces/late", langfuseAuth(), nil)
	require.Equal(t, fasthttp.StatusOK, resp.Response.StatusCode(), string(resp.Response.Body()))
	require.Equal(t, fasthttp.StatusMultiStatus, <-ingested)
	spans, err := env.store.ListTraceSpans(ctx, "p1", "late")
	require.NoError(t, err)
	assert.Empty(t, spans, "the queued commit is written before the delete, and deleted with the trace")
}

// changedSignature returns sig with its last character replaced by a different one, so the result
// never equals sig whatever characters it ends with.
func changedSignature(sig string) string {
	last := sig[len(sig)-1]
	replacement := byte('A')
	if last == 'A' {
		replacement = 'B'
	}
	return sig[:len(sig)-1] + string(replacement)
}

// The media URL a Langfuse SDK is given is fetched with no auth header, as SDKs fetch a presigned
// object-store URL: it is a signed /tracing download URL that works while dashboard auth guards the
// dashboard's own upload route, and a URL whose signature or expiry was changed, or that has
// expired, is refused.
func TestLangfuseMediaURLIsSignedAndWorksWithoutDashboardAuth(t *testing.T) {
	ctx := context.Background()
	env := newTraceIngestTestEnv(t)
	// The dashboard routes sit behind dashboard auth; this stand-in refuses every request to them.
	dashboardAuth := schemas.BifrostHTTPMiddleware(func(next fasthttp.RequestHandler) fasthttp.RequestHandler {
		return func(ctx *fasthttp.RequestCtx) { SendError(ctx, fasthttp.StatusUnauthorized, "dashboard auth required") }
	})
	traces, err := NewTracesHandler(env.store, embeddedConfigStore{}, env.handler, logger)
	require.NoError(t, err)
	traces.RegisterRoutes(env.router, dashboardAuth)
	const mediaID = "media-signed"
	id := langfuseUploadID("p1", mediaID)
	require.NoError(t, env.store.CreateTraceUpload(ctx, &logstore.TraceUpload{ID: id, ProjectID: "p1", Source: logstore.TraceSourceLangfuse,
		ContentType: "image/png", Status: logstore.TraceUploadStatusDone, Data: []byte("png-bytes")}))

	media := env.do(fasthttp.MethodGet, "/tracing/langfuse/api/public/media/"+mediaID, langfuseAuth(), nil)
	require.Equal(t, fasthttp.StatusOK, media.Response.StatusCode(), string(media.Response.Body()))
	var got struct {
		URL       string `json:"url"`
		URLExpiry string `json:"urlExpiry"`
	}
	require.NoError(t, sonic.Unmarshal(media.Response.Body(), &got))
	path, ok := strings.CutPrefix(got.URL, "http://bifrost.test")
	require.True(t, ok, got.URL)
	require.True(t, strings.HasPrefix(path, "/tracing/uploads/"+id+"?"), path)
	expiry, err := time.Parse(time.RFC3339Nano, got.URLExpiry)
	require.NoError(t, err)
	assert.WithinDuration(t, time.Now().Add(traceDownloadWindow), expiry, time.Minute)

	download := env.do(fasthttp.MethodGet, path, nil, nil)
	require.Equal(t, fasthttp.StatusOK, download.Response.StatusCode(), string(download.Response.Body()))
	assert.Equal(t, "png-bytes", string(download.Response.Body()))
	assert.Equal(t, "nosniff", string(download.Response.Header.Peek("X-Content-Type-Options")))
	assert.Equal(t, fasthttp.StatusUnauthorized, env.do(fasthttp.MethodGet, "/api/traces/uploads/"+id, nil, nil).Response.StatusCode(),
		"the dashboard route stays behind dashboard auth")

	expires := expiry.Unix()
	signed := func(expires int64, sig string) string {
		return "/tracing/uploads/" + id + "?exp=" + strconv.FormatInt(expires, 10) + "&sig=" + sig
	}
	valid := env.handler.signDownload(id, expires)
	past := time.Now().Add(-time.Minute).Unix()
	for name, uri := range map[string]string{
		"no signature":       "/tracing/uploads/" + id,
		"changed signature":  signed(expires, changedSignature(valid)),
		"extended expiry":    signed(expires+3600, valid),
		"another upload":     "/tracing/uploads/other" + strings.TrimPrefix(signed(expires, valid), "/tracing/uploads/"+id),
		"expired":            signed(past, env.handler.signDownload(id, past)),
		"unparseable expiry": "/tracing/uploads/" + id + "?exp=soon&sig=" + valid,
	} {
		assert.Equal(t, fasthttp.StatusForbidden, env.do(fasthttp.MethodGet, uri, nil, nil).Response.StatusCode(), name)
	}
}

// Deleting a score waits for commits already queued, so a score a queued span commit writes is
// found once the commit lands. Such a score is part of its span's data, which the span's next fold
// writes again, so its delete is refused and the score stays.
func TestLangfuseDeleteScoreWaitsForQueuedCommits(t *testing.T) {
	ctx := context.Background()
	blocking := &blockingSpanStore{entered: make(chan struct{}), release: make(chan struct{})}
	env := newTraceIngestTestEnvOver(t, traceingest.Config{}, func(store logstore.LogStore) logstore.LogStore {
		blocking.LogStore = store
		return blocking
	})
	rows := `{"rows":[{"id":"row-late","span_id":"s","root_span_id":"late","project_id":"p1","log_id":"g","span_attributes":{"name":"run","type":"task"},"metrics":{"start":1700000000},"scores":{"helpful":1}}],"api_version":2}`
	ingested := make(chan int, 1)
	go func() {
		ingested <- env.do(fasthttp.MethodPost, "/tracing/braintrust/logs3", braintrustAuth(), []byte(rows)).Response.StatusCode()
	}()
	blocking.awaitBlocked(t, ingested)
	go func() {
		time.Sleep(200 * time.Millisecond)
		blocking.unblock()
	}()
	id := traceingest.SpanScoreID("p1", "late", "s", "helpful")
	resp := env.do(fasthttp.MethodDelete, "/tracing/langfuse/api/public/scores/"+id, langfuseAuth(), nil)
	require.Equal(t, fasthttp.StatusConflict, resp.Response.StatusCode(), "the queued commit's score is found and refused: %s", string(resp.Response.Body()))
	require.Equal(t, fasthttp.StatusOK, <-ingested)
	scores, err := env.store.SearchTraceScores(ctx, logstore.TraceScoreFilters{ProjectID: "p1", IDs: []string{id}}, 1, 0)
	require.NoError(t, err)
	assert.Len(t, scores, 1, "a span's score stays")
}

// A score that arrived on its own is deleted, while a score carried in a span's data is refused
// with 409, which the span's next fold would write back.
func TestLangfuseDeleteScoreRefusesAScoreFromSpanData(t *testing.T) {
	ctx := context.Background()
	env := newTraceIngestTestEnv(t)
	rows := `{"rows":[{"id":"row-1","span_id":"s","root_span_id":"tr","project_id":"p1","log_id":"g","span_attributes":{"name":"run","type":"task"},"metrics":{"start":1700000000},"scores":{"helpful":1}}],"api_version":2}`
	require.Equal(t, fasthttp.StatusOK, env.do(fasthttp.MethodPost, "/tracing/braintrust/logs3", braintrustAuth(), []byte(rows)).Response.StatusCode())
	standalone := `{"batch":[{"id":"e1","type":"score-create","timestamp":"2026-11-12T10:00:01Z","body":{"id":"sc-own","traceId":"tr","name":"tone","value":1}}]}`
	require.Equal(t, fasthttp.StatusMultiStatus, env.do(fasthttp.MethodPost, "/tracing/langfuse/api/public/ingestion", langfuseAuth(), []byte(standalone)).Response.StatusCode())

	spanScore := traceingest.SpanScoreID("p1", "tr", "s", "helpful")
	assert.Equal(t, fasthttp.StatusConflict, env.do(fasthttp.MethodDelete, "/tracing/langfuse/api/public/scores/"+spanScore, langfuseAuth(), nil).Response.StatusCode())
	assert.Equal(t, fasthttp.StatusNoContent, env.do(fasthttp.MethodDelete, "/tracing/langfuse/api/public/scores/sc-own", langfuseAuth(), nil).Response.StatusCode())
	scores, err := env.store.SearchTraceScores(ctx, logstore.TraceScoreFilters{ProjectID: "p1", IDs: []string{spanScore, "sc-own"}}, 10, 0)
	require.NoError(t, err)
	require.Len(t, scores, 1)
	assert.Equal(t, spanScore, scores[0].ID, "only the standalone score is deleted")
}

// TestLangfuseReadAPI pins the read routes of Langfuse's current API, in the shapes its SDK models
// require: every required ObservationV2 field is present (as null when Bifrost holds no value),
// paging is by cursor, and a score carries its data type with a value of the matching JSON type.
func TestLangfuseReadAPI(t *testing.T) {
	ctx := context.Background()
	env := newTraceIngestTestEnv(t)
	auth := langfuseAuth()
	batch := `{"batch":[
		{"id":"e1","type":"trace-create","timestamp":"2026-11-12T10:00:00Z","body":{"id":"tr-1","name":"chat-app"}},
		{"id":"e2","type":"generation-create","timestamp":"2026-11-12T10:00:00Z","body":{"id":"gen-1","traceId":"tr-1","name":"llm","model":"gpt-4o","startTime":"2026-11-12T10:00:00.100Z","endTime":"2026-11-12T10:00:01.100Z","input":[{"role":"user","content":"hi"}],"output":"hello","usage":{"input":9,"output":3,"total":12},"costDetails":{"total":0.0004}}},
		{"id":"e3","type":"span-create","timestamp":"2026-11-12T10:00:00Z","body":{"id":"sp-1","traceId":"tr-1","name":"retrieve","parentObservationId":"gen-1","startTime":"2026-11-12T10:00:00.200Z","level":"ERROR","statusMessage":"timeout"}},
		{"id":"e4","type":"score-create","timestamp":"2026-11-12T10:00:03Z","body":{"id":"sc-num","traceId":"tr-1","observationId":"gen-1","name":"helpful","value":0.8}},
		{"id":"e5","type":"score-create","timestamp":"2026-11-12T10:00:04Z","body":{"id":"sc-cat","traceId":"tr-1","name":"tone","value":"formal"}}
	]}`
	require.Equal(t, fasthttp.StatusMultiStatus, env.do(fasthttp.MethodPost, "/tracing/langfuse/api/public/ingestion", auth, []byte(batch)).Response.StatusCode())

	type observationPage struct {
		Data []map[string]any `json:"data"`
		Meta map[string]any   `json:"meta"`
	}
	var observations observationPage
	resp := env.do(fasthttp.MethodGet, "/tracing/langfuse/api/public/v2/observations?traceId=tr-1&type=GENERATION&fields=core,basic,io,usage,metrics", auth, nil)
	require.Equal(t, fasthttp.StatusOK, resp.Response.StatusCode(), string(resp.Response.Body()))
	require.NoError(t, sonic.Unmarshal(resp.Response.Body(), &observations))
	require.Len(t, observations.Data, 1)
	generation := observations.Data[0]
	for _, required := range []string{"id", "traceId", "startTime", "endTime", "projectId", "parentObservationId", "type", "modelId", "inputPrice", "outputPrice", "totalPrice"} {
		assert.Contains(t, generation, required, "ObservationV2 requires %s", required)
	}
	assert.Equal(t, "GENERATION", generation["type"])
	assert.Nil(t, generation["parentObservationId"], "an observation under the trace root has no parent observation")
	assert.Equal(t, "2026-11-12T10:00:00.100Z", generation["startTime"])
	assert.Equal(t, map[string]any{"input": 9.0, "output": 3.0, "total": 12.0}, generation["usageDetails"])
	assert.InDelta(t, 1.0, generation["latency"], 1e-9, "latency is in seconds")
	require.IsType(t, "", generation["input"], "IO is always returned as the raw string")
	assert.JSONEq(t, `[{"role":"user","content":"hi"}]`, generation["input"].(string))
	assert.Equal(t, "hello", generation["output"])

	// Field groups: core and basic by default; core (and the schema's always-present nullable
	// fields) whatever is asked for.
	bare := observationPage{}
	require.NoError(t, sonic.Unmarshal(env.getOK(t, "/tracing/langfuse/api/public/v2/observations?traceId=tr-1&type=GENERATION", auth).Response.Body(), &bare))
	require.Len(t, bare.Data, 1)
	assert.Equal(t, "llm", bare.Data[0]["name"], "basic is a default group")
	for _, absent := range []string{"input", "output", "usageDetails", "latency", "metadata"} {
		assert.NotContains(t, bare.Data[0], absent, "%s is not in the default groups", absent)
	}
	coreOnly := observationPage{}
	require.NoError(t, sonic.Unmarshal(env.getOK(t, "/tracing/langfuse/api/public/v2/observations?traceId=tr-1&type=GENERATION&fields=core", auth).Response.Body(), &coreOnly))
	require.Len(t, coreOnly.Data, 1)
	assert.NotContains(t, coreOnly.Data[0], "name")
	assert.Contains(t, coreOnly.Data[0], "modelId", "the schema's required nullable fields are always present")
	assert.Equal(t, fasthttp.StatusBadRequest, env.do(fasthttp.MethodGet, "/tracing/langfuse/api/public/v2/observations?parseIoAsJson=true", auth, nil).Response.StatusCode(), "parseIoAsJson=true is refused")
	assert.Equal(t, fasthttp.StatusOK, env.do(fasthttp.MethodGet, "/tracing/langfuse/api/public/v2/observations?parseIoAsJson=false", auth, nil).Response.StatusCode())
	assert.Equal(t, fasthttp.StatusBadRequest, env.do(fasthttp.MethodGet, "/tracing/langfuse/api/public/v2/observations?parseIoAsJson=maybe", auth, nil).Response.StatusCode(), "a value that is not a boolean is refused")
	assert.Equal(t, fasthttp.StatusOK, env.do(fasthttp.MethodGet, "/tracing/langfuse/api/public/v2/observations", auth, nil).Response.StatusCode(), "an absent parseIoAsJson is accepted")

	all := env.getOK(t, "/tracing/langfuse/api/public/v2/observations?traceId=tr-1", auth)
	observations = observationPage{}
	require.NoError(t, sonic.Unmarshal(all.Response.Body(), &observations))
	assert.Len(t, observations.Data, 2, "the span that stands for the trace object is not an observation")
	paged := env.getOK(t, "/tracing/langfuse/api/public/v2/observations?traceId=tr-1&limit=1", auth)
	observations = observationPage{}
	require.NoError(t, sonic.Unmarshal(paged.Response.Body(), &observations))
	require.Len(t, observations.Data, 1)
	require.Equal(t, "1", observations.Meta["cursor"])
	errors := env.getOK(t, "/tracing/langfuse/api/public/v2/observations?level=ERROR", auth)
	observations = observationPage{}
	require.NoError(t, sonic.Unmarshal(errors.Response.Body(), &observations))
	require.Len(t, observations.Data, 1)
	assert.Equal(t, "sp-1", observations.Data[0]["id"])
	assert.NotContains(t, observations.Meta, "cursor", "the last page carries no cursor")
	assert.Equal(t, fasthttp.StatusBadRequest, env.do(fasthttp.MethodGet, "/tracing/langfuse/api/public/v2/observations?limit=5000", auth, nil).Response.StatusCode())
	assert.Equal(t, fasthttp.StatusUnauthorized, env.do(fasthttp.MethodGet, "/tracing/langfuse/api/public/v2/observations", nil, nil).Response.StatusCode())

	var scores struct {
		Data []map[string]any `json:"data"`
		Meta map[string]any   `json:"meta"`
	}
	listed := env.do(fasthttp.MethodGet, "/tracing/langfuse/api/public/v3/scores?traceId=tr-1", auth, nil)
	require.Equal(t, fasthttp.StatusOK, listed.Response.StatusCode(), string(listed.Response.Body()))
	require.NoError(t, sonic.Unmarshal(listed.Response.Body(), &scores))
	require.Len(t, scores.Data, 2)
	assert.EqualValues(t, 50, scores.Meta["limit"])
	byID := map[string]map[string]any{}
	for _, score := range scores.Data {
		byID[score["id"].(string)] = score
		for _, required := range []string{"id", "projectId", "name", "source", "timestamp", "environment", "createdAt", "updatedAt", "dataType", "value"} {
			assert.Contains(t, score, required)
		}
	}
	assert.Equal(t, "NUMERIC", byID["sc-num"]["dataType"])
	assert.Equal(t, 0.8, byID["sc-num"]["value"])
	assert.Equal(t, "API", byID["sc-num"]["source"])
	assert.Equal(t, "CATEGORICAL", byID["sc-cat"]["dataType"])
	assert.Equal(t, "formal", byID["sc-cat"]["value"])

	// A page shorter than the result carries a cursor, and following it reaches the rest.
	var seen []string
	next := ""
	for page := 0; page < 3; page++ {
		url := "/tracing/langfuse/api/public/v3/scores?traceId=tr-1&limit=1"
		if next != "" {
			url += "&cursor=" + next
		}
		var paged struct {
			Data []map[string]any `json:"data"`
			Meta map[string]any   `json:"meta"`
		}
		resp := env.do(fasthttp.MethodGet, url, auth, nil)
		require.Equal(t, fasthttp.StatusOK, resp.Response.StatusCode(), string(resp.Response.Body()))
		require.NoError(t, sonic.Unmarshal(resp.Response.Body(), &paged))
		require.Len(t, paged.Data, 1)
		seen = append(seen, paged.Data[0]["id"].(string))
		cursor, more := paged.Meta["cursor"].(string)
		if !more {
			break
		}
		next = cursor
	}
	assert.ElementsMatch(t, []string{"sc-num", "sc-cat"}, seen, "the cursor of page one leads to the other score, and the last page has none")

	require.Equal(t, fasthttp.StatusNoContent, env.do(fasthttp.MethodDelete, "/tracing/langfuse/api/public/scores/sc-cat", auth, nil).Response.StatusCode())
	assert.Equal(t, fasthttp.StatusNotFound, env.do(fasthttp.MethodDelete, "/tracing/langfuse/api/public/scores/sc-cat", auth, nil).Response.StatusCode())
	start := time.Now().UTC().Add(-time.Minute)
	require.NoError(t, env.store.UpsertTraceSpans(ctx, []*logstore.TraceSpan{
		{ProjectID: "p1", TraceID: "tr-2", SpanID: "tr-2-root", Source: logstore.TraceSourceLangfuse, Name: "second", StartTime: start},
		{ProjectID: "p1", TraceID: "tr-keep", SpanID: "tr-keep-root", Source: logstore.TraceSourceLangfuse, Name: "kept", StartTime: start},
	}))
	require.Equal(t, fasthttp.StatusOK, env.do(fasthttp.MethodDelete, "/tracing/langfuse/api/public/traces", auth, []byte(`{"traceIds":["tr-1","tr-2"]}`)).Response.StatusCode())
	for _, deleted := range []string{"tr-1", "tr-2"} {
		spans, err := env.store.ListTraceSpans(ctx, "p1", deleted)
		require.NoError(t, err)
		assert.Empty(t, spans, "every requested trace is deleted: %s", deleted)
	}
	kept, err := env.store.ListTraceSpans(ctx, "p1", "tr-keep")
	require.NoError(t, err)
	assert.Len(t, kept, 1, "a trace the request did not name is kept")
}

// Deleting traces waits for commits already queued for them, so a commit that read the trace's
// parts before the delete does not write its spans back after it.
func TestLangfuseDeleteTracesWaitsForQueuedCommits(t *testing.T) {
	ctx := context.Background()
	blocking := &blockingSpanStore{entered: make(chan struct{}), release: make(chan struct{})}
	env := newTraceIngestTestEnvOver(t, traceingest.Config{}, func(store logstore.LogStore) logstore.LogStore {
		blocking.LogStore = store
		return blocking
	})
	batch := `{"batch":[{"id":"e1","type":"trace-create","timestamp":"2026-11-12T10:00:00Z","body":{"id":"late","name":"run"}}]}`
	ingested := make(chan int, 1)
	go func() {
		ingested <- env.do(fasthttp.MethodPost, "/tracing/langfuse/api/public/ingestion", langfuseAuth(), []byte(batch)).Response.StatusCode()
	}()
	blocking.awaitBlocked(t, ingested)
	go func() {
		time.Sleep(200 * time.Millisecond)
		blocking.unblock()
	}()
	resp := env.do(fasthttp.MethodDelete, "/tracing/langfuse/api/public/traces", langfuseAuth(), []byte(`{"traceIds":["late"]}`))
	require.Equal(t, fasthttp.StatusOK, resp.Response.StatusCode(), string(resp.Response.Body()))
	require.Equal(t, fasthttp.StatusMultiStatus, <-ingested)
	spans, err := env.store.ListTraceSpans(ctx, "p1", "late")
	require.NoError(t, err)
	assert.Empty(t, spans, "the queued commit is written before the delete, and deleted with the trace")
}

// Observation filters follow Langfuse's definitions: an empty parentObservationId means roots only,
// environment may repeat, and every level filters by the level the observation is rendered with.
func TestLangfuseObservationFilters(t *testing.T) {
	ctx := context.Background()
	env := newTraceIngestTestEnv(t)
	auth := langfuseAuth()
	start := time.Now().UTC().Add(-time.Minute)
	span := func(id, parent, environment, status string) *logstore.TraceSpan {
		return &logstore.TraceSpan{ProjectID: "p1", TraceID: "tf", SpanID: id, ParentSpanID: parent, Source: logstore.TraceSourceLangfuse, Name: id, Kind: logstore.TraceSpanKindTask, StartTime: start, Environment: environment, Status: status}
	}
	require.NoError(t, env.store.UpsertTraceSpans(ctx, []*logstore.TraceSpan{
		span("a", "", "prod", logstore.TraceSpanStatusOK),
		span("b", "a", "staging", logstore.TraceSpanStatusError),
		span("c", "a", "dev", logstore.TraceSpanStatusOK),
	}))
	ids := func(query string) []string {
		resp := env.do(fasthttp.MethodGet, "/tracing/langfuse/api/public/v2/observations?traceId=tf&"+query, auth, nil)
		require.Equal(t, fasthttp.StatusOK, resp.Response.StatusCode(), query+": "+string(resp.Response.Body()))
		var page struct {
			Data []map[string]any `json:"data"`
		}
		require.NoError(t, sonic.Unmarshal(resp.Response.Body(), &page))
		found := make([]string, 0, len(page.Data))
		for _, observation := range page.Data {
			found = append(found, observation["id"].(string))
		}
		slices.Sort(found)
		return found
	}
	assert.Equal(t, []string{"a"}, ids("parentObservationId="), "an empty parent means roots only")
	assert.Equal(t, []string{"b", "c"}, ids("parentObservationId=a"))
	assert.Equal(t, []string{"a", "b"}, ids("environment=prod&environment=staging"), "every environment occurrence counts")
	assert.Equal(t, []string{"a", "c"}, ids("environment=prod,dev"))
	assert.Equal(t, []string{"a", "c"}, ids("level=DEFAULT"), "DEFAULT excludes what renders as ERROR")
	assert.Equal(t, []string{"b"}, ids("level=ERROR"))
	assert.Empty(t, ids("level=WARNING"), "Bifrost stores no WARNING or DEBUG observations")
	assert.Equal(t, fasthttp.StatusBadRequest, env.do(fasthttp.MethodGet, "/tracing/langfuse/api/public/v2/observations?level=LOUD", auth, nil).Response.StatusCode())
}

// Page sizes up to Langfuse's maximum of 1000 keep every observation reachable through the cursor.
func TestLangfuseObservationPagingAboveFiveHundred(t *testing.T) {
	ctx := context.Background()
	env := newTraceIngestTestEnv(t)
	auth := langfuseAuth()
	start := time.Now().UTC().Add(-time.Hour)
	const total = 1001
	spans := make([]*logstore.TraceSpan, total)
	for i := range spans {
		spans[i] = &logstore.TraceSpan{ProjectID: "p1", TraceID: "big", SpanID: fmt.Sprintf("s%04d", i), ParentSpanID: "root", Source: logstore.TraceSourceLangfuse, Name: "n", Kind: logstore.TraceSpanKindTask, StartTime: start.Add(time.Duration(i) * time.Millisecond)}
	}
	require.NoError(t, env.store.UpsertTraceSpans(ctx, spans))
	for _, limit := range []int{499, 500, 1000} {
		seen := map[string]struct{}{}
		cursor := ""
		for pages := 0; pages < 10; pages++ {
			url := fmt.Sprintf("/tracing/langfuse/api/public/v2/observations?traceId=big&fields=core&limit=%d", limit)
			if cursor != "" {
				url += "&cursor=" + cursor
			}
			resp := env.do(fasthttp.MethodGet, url, auth, nil)
			require.Equal(t, fasthttp.StatusOK, resp.Response.StatusCode(), string(resp.Response.Body()))
			var page struct {
				Data []map[string]any `json:"data"`
				Meta map[string]any   `json:"meta"`
			}
			require.NoError(t, sonic.Unmarshal(resp.Response.Body(), &page))
			assert.LessOrEqual(t, len(page.Data), limit)
			for _, observation := range page.Data {
				id := observation["id"].(string)
				require.NotContains(t, seen, id, "limit %d returned %s on two pages", limit, id)
				seen[id] = struct{}{}
			}
			next, _ := page.Meta["cursor"].(string)
			if next == "" {
				break
			}
			cursor = next
		}
		assert.Len(t, seen, total, "limit %d reaches every observation", limit)
	}
}

// Scores v3 filters by data type and value, and refuses the combinations Langfuse refuses.
func TestLangfuseScoreTypeAndValueFilters(t *testing.T) {
	ctx := context.Background()
	env := newTraceIngestTestEnv(t)
	auth := langfuseAuth()
	require.NoError(t, env.store.UpsertTraceScores(ctx, []*logstore.TraceScore{
		{ID: "low", ProjectID: "p1", TraceID: "t", Name: "n", Value: new(0.1), Source: logstore.TraceAuthorSDK},
		{ID: "high", ProjectID: "p1", TraceID: "t", Name: "n", Value: new(0.5), Source: logstore.TraceAuthorSDK},
		{ID: "yes", ProjectID: "p1", TraceID: "t", Name: "n", Value: new(1.0), DataType: "boolean", Source: logstore.TraceAuthorSDK},
		{ID: "cat", ProjectID: "p1", TraceID: "t", Name: "n", StringValue: "formal", Source: logstore.TraceAuthorSDK},
		{ID: "txt", ProjectID: "p1", TraceID: "t", Name: "n", StringValue: "long note", DataType: "text", Source: logstore.TraceAuthorSDK},
		{ID: "fix", ProjectID: "p1", TraceID: "t", Name: "n", StringValue: "the right answer", DataType: "correction", Source: logstore.TraceAuthorSDK},
	}))
	ids := func(query string) []string {
		resp := env.do(fasthttp.MethodGet, "/tracing/langfuse/api/public/v3/scores?"+query, auth, nil)
		require.Equal(t, fasthttp.StatusOK, resp.Response.StatusCode(), query+": "+string(resp.Response.Body()))
		var page struct {
			Data []map[string]any `json:"data"`
		}
		require.NoError(t, sonic.Unmarshal(resp.Response.Body(), &page))
		found := make([]string, 0, len(page.Data))
		for _, score := range page.Data {
			found = append(found, score["id"].(string))
		}
		slices.Sort(found)
		return found
	}
	assert.Equal(t, []string{"low"}, ids("dataType=NUMERIC&valueMax=0.2"))
	assert.Equal(t, []string{"high"}, ids("dataType=numeric&valueMin=0.2"))
	assert.Equal(t, []string{"high", "low"}, ids("dataType=NUMERIC"))
	assert.Equal(t, []string{"yes"}, ids("dataType=BOOLEAN&value=true"))
	assert.Equal(t, []string{"cat"}, ids("dataType=CATEGORICAL&value=formal"))
	assert.Equal(t, []string{"cat", "txt"}, ids("dataType=CATEGORICAL,TEXT"), "a correction is not categorical")
	assert.Equal(t, []string{"fix"}, ids("dataType=CORRECTION"))
	assert.Equal(t, []string{"fix", "txt"}, ids("dataType=correction,text"))
	listed := env.getOK(t, "/tracing/langfuse/api/public/v3/scores?dataType=CORRECTION", auth)
	assert.Contains(t, string(listed.Response.Body()), `"dataType":"CORRECTION"`, "the score reads back as a correction")
	assert.Equal(t, []string{"low"}, ids("dataType=NUMERIC&value=0.1"))
	for _, refused := range []string{
		"valueMax=0.2", "dataType=BOOLEAN&valueMin=0", "dataType=NUMERIC,BOOLEAN&valueMin=0",
		"dataType=TEXT&value=x", "dataType=NUMERIC&value=abc", "dataType=BOOLEAN&value=maybe", "dataType=LOUD", "valueMin=x&dataType=NUMERIC",
	} {
		assert.Equal(t, fasthttp.StatusBadRequest, env.do(fasthttp.MethodGet, "/tracing/langfuse/api/public/v3/scores?"+refused, auth, nil).Response.StatusCode(), refused)
	}
}

// langfuseIDs reads the ids of one page of a Langfuse list route, sorted.
func langfuseIDs(t *testing.T, env *traceIngestTestEnv, path string) []string {
	t.Helper()
	resp := env.do(fasthttp.MethodGet, "/tracing/langfuse/api/public/"+path, langfuseAuth(), nil)
	require.Equal(t, fasthttp.StatusOK, resp.Response.StatusCode(), path+": "+string(resp.Response.Body()))
	var page struct {
		Data []map[string]any `json:"data"`
	}
	require.NoError(t, sonic.Unmarshal(resp.Response.Body(), &page))
	found := make([]string, 0, len(page.Data))
	for _, row := range page.Data {
		found = append(found, row["id"].(string))
	}
	slices.Sort(found)
	return found
}

// A generation's completionStartTime is in the time group: its start plus the stored offset, and
// absent when the generation reported none.
func TestLangfuseObservationsReturnCompletionStartTimeInTheTimeGroup(t *testing.T) {
	env := newTraceIngestTestEnv(t)
	batch := `{"batch":[
		{"id":"e1","type":"generation-create","timestamp":"2026-11-12T10:00:00Z","body":{"id":"gen-ttft","traceId":"tr-ttft","name":"llm","startTime":"2026-11-12T10:00:00Z","completionStartTime":"2026-11-12T10:00:00.250Z"}},
		{"id":"e2","type":"generation-create","timestamp":"2026-11-12T10:00:00Z","body":{"id":"gen-none","traceId":"tr-ttft","name":"llm","startTime":"2026-11-12T10:00:01Z"}}
	]}`
	require.Equal(t, fasthttp.StatusMultiStatus, env.do(fasthttp.MethodPost, "/tracing/langfuse/api/public/ingestion", langfuseAuth(), []byte(batch)).Response.StatusCode())
	fetch := func(fields string) map[string]map[string]any {
		resp := env.do(fasthttp.MethodGet, "/tracing/langfuse/api/public/v2/observations?traceId=tr-ttft&fields="+fields, langfuseAuth(), nil)
		require.Equal(t, fasthttp.StatusOK, resp.Response.StatusCode(), string(resp.Response.Body()))
		var page struct {
			Data []map[string]any `json:"data"`
		}
		require.NoError(t, sonic.Unmarshal(resp.Response.Body(), &page))
		byID := map[string]map[string]any{}
		for _, row := range page.Data {
			byID[row["id"].(string)] = row
		}
		return byID
	}
	timed := fetch("core,time")
	require.Contains(t, timed, "gen-ttft")
	require.Contains(t, timed, "gen-none")
	assert.Equal(t, "2026-11-12T10:00:00.250Z", timed["gen-ttft"]["completionStartTime"])
	assert.NotContains(t, timed["gen-none"], "completionStartTime")
	assert.NotContains(t, timed["gen-ttft"], "timeToFirstToken", "the metrics group is not requested")
	metricsOnly := fetch("core,metrics")
	require.Contains(t, metricsOnly, "gen-ttft")
	assert.NotContains(t, metricsOnly["gen-ttft"], "completionStartTime")
}

// The upper time bounds of both list routes are exclusive, so adjacent windows never return the
// same row twice.
func TestLangfuseReadUpperTimeBoundsAreExclusive(t *testing.T) {
	ctx := context.Background()
	env := newTraceIngestTestEnv(t)
	edge := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	before := edge.Add(-time.Second)
	span := func(id string, start time.Time) *logstore.TraceSpan {
		return &logstore.TraceSpan{ProjectID: "p1", TraceID: "tb", SpanID: id, ParentSpanID: "tb", Source: logstore.TraceSourceLangfuse, Name: id, Kind: logstore.TraceSpanKindTask, StartTime: start}
	}
	require.NoError(t, env.store.UpsertTraceSpans(ctx, []*logstore.TraceSpan{span("before", before), span("edge", edge)}))
	require.NoError(t, env.store.UpsertTraceScores(ctx, []*logstore.TraceScore{
		{ID: "before", ProjectID: "p1", TraceID: "tb", Name: "n", Value: new(1.0), Source: logstore.TraceAuthorSDK, CreatedAt: before},
		{ID: "edge", ProjectID: "p1", TraceID: "tb", Name: "n", Value: new(1.0), Source: logstore.TraceAuthorSDK, CreatedAt: edge},
	}))
	window := "=" + before.Format(time.RFC3339)
	end := "=" + edge.Format(time.RFC3339)
	assert.Equal(t, []string{"before"}, langfuseIDs(t, env, "v2/observations?traceId=tb&fromStartTime"+window+"&toStartTime"+end))
	assert.Equal(t, []string{"edge"}, langfuseIDs(t, env, "v2/observations?traceId=tb&fromStartTime"+end), "the lower bound stays inclusive")
	assert.Equal(t, []string{"before"}, langfuseIDs(t, env, "v3/scores?fromTimestamp"+window+"&toTimestamp"+end))
	assert.Equal(t, []string{"edge"}, langfuseIDs(t, env, "v3/scores?fromTimestamp"+end))

	// The same instants written with an offset select the same rows.
	offset := func(at time.Time) string {
		return "=" + url.QueryEscape(at.In(time.FixedZone("", 2*3600)).Format(time.RFC3339))
	}
	assert.Equal(t, []string{"before"}, langfuseIDs(t, env, "v2/observations?traceId=tb&fromStartTime"+offset(before)+"&toStartTime"+offset(edge)))
	assert.Equal(t, []string{"edge"}, langfuseIDs(t, env, "v2/observations?traceId=tb&fromStartTime"+offset(edge)))
	assert.Equal(t, []string{"before"}, langfuseIDs(t, env, "v3/scores?fromTimestamp"+offset(before)+"&toTimestamp"+offset(edge)))
	assert.Equal(t, []string{"edge"}, langfuseIDs(t, env, "v3/scores?fromTimestamp"+offset(edge)))
}

// Observation filters Bifrost cannot apply are refused, never ignored, and the ones it applies
// select what the response renders.
func TestLangfuseObservationFiltersAreAppliedOrRefused(t *testing.T) {
	ctx := context.Background()
	env := newTraceIngestTestEnv(t)
	start := time.Now().UTC().Add(-time.Minute)
	span := func(id, parent, kind string) *logstore.TraceSpan {
		return &logstore.TraceSpan{ProjectID: "p1", TraceID: "tr", SpanID: id, ParentSpanID: parent, Source: logstore.TraceSourceLangfuse, Name: id, Kind: kind, StartTime: start}
	}
	child := span("child", "root", logstore.TraceSpanKindLLM)
	child.AttributesParsed = map[string]any{"langfuse.model_parameters": map[string]any{"temperature": 0.2}}
	// A Braintrust root can share its id with its trace; a Langfuse trace row always does. A span
	// under that Braintrust root has the trace id as its parent and is not a root.
	braintrustRoot := &logstore.TraceSpan{ProjectID: "p1", TraceID: "bt", SpanID: "bt", Source: logstore.TraceSourceBraintrust, Name: "bt", Kind: logstore.TraceSpanKindTask, StartTime: start}
	braintrustChild := &logstore.TraceSpan{ProjectID: "p1", TraceID: "bt", SpanID: "bt-child", ParentSpanID: "bt", Source: logstore.TraceSourceBraintrust, Name: "bt-child", Kind: logstore.TraceSpanKindLLM, StartTime: start}
	require.NoError(t, env.store.UpsertTraceSpans(ctx, []*logstore.TraceSpan{
		span("tr", "", logstore.TraceSpanKindTask),
		span("root", "tr", logstore.TraceSpanKindTask),
		child,
		braintrustRoot,
		braintrustChild,
	}))
	assert.Equal(t, []string{"child", "root"}, langfuseIDs(t, env, "v2/observations?traceId=tr"), "the Langfuse trace row is not an observation")
	assert.Equal(t, []string{"bt", "bt-child"}, langfuseIDs(t, env, "v2/observations?traceId=bt"), "a real root that shares the trace id is")
	assert.Equal(t, []string{"bt"}, langfuseIDs(t, env, "v2/observations?traceId=bt&isRootObservation=true"))
	assert.Equal(t, []string{"bt-child"}, langfuseIDs(t, env, "v2/observations?traceId=bt&isRootObservation=false"))
	assert.Equal(t, []string{"bt"}, langfuseIDs(t, env, "v2/observations?traceId=bt&parentObservationId="))
	assert.Equal(t, []string{"bt-child"}, langfuseIDs(t, env, "v2/observations?traceId=bt&parentObservationId=bt"), "a Braintrust root is a real parent")
	assert.Equal(t, []string{"child"}, langfuseIDs(t, env, "v2/observations?traceId=tr&parentObservationId=root"))
	assert.Empty(t, langfuseIDs(t, env, "v2/observations?traceId=tr&parentObservationId=tr"), "the Langfuse trace row is not a parent observation, and the response never names it")
	btChild := env.do(fasthttp.MethodGet, "/tracing/langfuse/api/public/v2/observations?traceId=bt&isRootObservation=false", langfuseAuth(), nil)
	require.Equal(t, fasthttp.StatusOK, btChild.Response.StatusCode(), string(btChild.Response.Body()))
	var btPage struct {
		Data []map[string]any `json:"data"`
	}
	require.NoError(t, sonic.Unmarshal(btChild.Response.Body(), &btPage))
	require.Len(t, btPage.Data, 1)
	assert.Equal(t, "bt", btPage.Data[0]["parentObservationId"], "the Braintrust root is a real parent")
	assert.Equal(t, false, btPage.Data[0]["isRootObservation"])
	assert.Equal(t, []string{"child"}, langfuseIDs(t, env, "v2/observations?traceId=tr&isRootObservation=false"))
	assert.Equal(t, []string{"root"}, langfuseIDs(t, env, "v2/observations?traceId=tr&isRootObservation=true"))
	assert.Equal(t, []string{"root"}, langfuseIDs(t, env, "v2/observations?traceId=tr&type=SPAN"))
	assert.Equal(t, []string{"child"}, langfuseIDs(t, env, "v2/observations?traceId=tr&type=generation"))
	for _, refused := range []string{"type=GENRATON", "type=GENRATON&level=WARNING", "isRootObservation=maybe", "version=v2", `filter=[{"type":"string","column":"name","operator":"=","value":"beta"}]`} {
		assert.Equal(t, fasthttp.StatusBadRequest, env.do(fasthttp.MethodGet, "/tracing/langfuse/api/public/v2/observations?"+refused, langfuseAuth(), nil).Response.StatusCode(), refused)
	}

	page := func(query string) map[string]any {
		resp := env.do(fasthttp.MethodGet, "/tracing/langfuse/api/public/v2/observations?traceId=tr&type=SPAN&"+query, langfuseAuth(), nil)
		require.Equal(t, fasthttp.StatusOK, resp.Response.StatusCode(), string(resp.Response.Body()))
		var body struct {
			Data []map[string]any `json:"data"`
		}
		require.NoError(t, sonic.Unmarshal(resp.Response.Body(), &body))
		require.Len(t, body.Data, 1)
		return body.Data[0]
	}
	assert.NotContains(t, page(""), "createdAt", "time fields are left out by default")
	timed := page("fields=core,time")
	assert.Contains(t, timed, "createdAt")
	assert.Contains(t, timed, "updatedAt")

	generation := func(query string) map[string]any {
		resp := env.do(fasthttp.MethodGet, "/tracing/langfuse/api/public/v2/observations?traceId=tr&type=GENERATION&"+query, langfuseAuth(), nil)
		require.Equal(t, fasthttp.StatusOK, resp.Response.StatusCode(), string(resp.Response.Body()))
		var body struct {
			Data []map[string]any `json:"data"`
		}
		require.NoError(t, sonic.Unmarshal(resp.Response.Body(), &body))
		require.Len(t, body.Data, 1)
		return body.Data[0]
	}
	assert.NotContains(t, generation(""), "modelParameters", "model parameters are in the model group")
	assert.Equal(t, map[string]any{"temperature": 0.2}, generation("fields=core,model")["modelParameters"])
}

// Score filters Bifrost cannot apply are refused or match nothing, never ignored.
func TestLangfuseScoreFiltersAreAppliedOrRefused(t *testing.T) {
	ctx := context.Background()
	env := newTraceIngestTestEnv(t)
	require.NoError(t, env.store.UpsertTraceScores(ctx, []*logstore.TraceScore{
		{ID: "on-obs", ProjectID: "p1", TraceID: "t1", SpanID: "obs-1", Name: "n", Value: new(1.0), Source: logstore.TraceAuthorSDK},
		{ID: "other-trace", ProjectID: "p1", TraceID: "t2", SpanID: "obs-1", Name: "n", Value: new(1.0), Source: logstore.TraceAuthorSDK},
	}))
	assert.Equal(t, []string{"on-obs"}, langfuseIDs(t, env, "v3/scores?traceId=t1&observationId=obs-1"))
	assert.Equal(t, []string{"on-obs", "other-trace"}, langfuseIDs(t, env, "v3/scores?environment=default"))
	assert.Empty(t, langfuseIDs(t, env, "v3/scores?environment=prod"), "every score is in the default environment")
	assert.Equal(t, []string{"on-obs", "other-trace"}, langfuseIDs(t, env, "v3/scores?source=api"))
	require.NoError(t, env.store.UpsertTraceScores(ctx, []*logstore.TraceScore{
		{ID: "spaced", ProjectID: "p1", TraceID: "t3", Name: "tone", StringValue: " formal ", DataType: logstore.TraceScoreTypeCategorical, Source: logstore.TraceAuthorSDK},
		{ID: "two", ProjectID: "p1", TraceID: "t3", Name: "ok", Value: new(2.0), DataType: logstore.TraceScoreTypeBoolean, Source: logstore.TraceAuthorSDK},
		{ID: "zero", ProjectID: "p1", TraceID: "t3", Name: "ok", Value: new(0.0), DataType: logstore.TraceScoreTypeBoolean, Source: logstore.TraceAuthorSDK},
	}))
	assert.Equal(t, []string{"spaced"}, langfuseIDs(t, env, "v3/scores?dataType=CATEGORICAL&value=%20formal%20"), "a categorical value matches as sent, spaces included")
	assert.Empty(t, langfuseIDs(t, env, "v3/scores?dataType=CATEGORICAL&value=formal"))
	assert.Equal(t, []string{"two"}, langfuseIDs(t, env, "v3/scores?dataType=BOOLEAN&value=true"), "a boolean score matches the value it is rendered as")
	assert.Equal(t, []string{"zero"}, langfuseIDs(t, env, "v3/scores?dataType=BOOLEAN&value=false"))
	for _, refused := range []string{"observationId=obs-1", "source=EVALUTOR", "sessionId=s1", "experimentId=e1", "configId=cfg-1", "queueId=q-1", "authorUserId=u-1"} {
		assert.Equal(t, fasthttp.StatusBadRequest, env.do(fasthttp.MethodGet, "/tracing/langfuse/api/public/v3/scores?"+refused, langfuseAuth(), nil).Response.StatusCode(), refused)
	}

	// A score on a real root whose id is its trace's keeps its observation id.
	require.NoError(t, env.store.UpsertTraceScores(ctx, []*logstore.TraceScore{
		{ID: "on-root", ProjectID: "p1", TraceID: "root-trace", SpanID: "root-trace", Name: "n", Value: new(1.0), Source: logstore.TraceAuthorSDK},
	}))
	onRoot := env.do(fasthttp.MethodGet, "/tracing/langfuse/api/public/v3/scores?traceId=root-trace&observationId=root-trace", langfuseAuth(), nil)
	require.Equal(t, fasthttp.StatusOK, onRoot.Response.StatusCode(), string(onRoot.Response.Body()))
	var rootScores struct {
		Data []map[string]any `json:"data"`
	}
	require.NoError(t, sonic.Unmarshal(onRoot.Response.Body(), &rootScores))
	require.Len(t, rootScores.Data, 1)
	assert.Equal(t, "root-trace", rootScores.Data[0]["observationId"])
}

// undercountingSpanStore answers every span search with a count that stops at the page it
// returns, as a count read before a concurrent insert does.
type undercountingSpanStore struct {
	logstore.LogStore
}

// SearchTraceSpans runs the search and then sets the count to the rows of the page.
func (s undercountingSpanStore) SearchTraceSpans(ctx context.Context, filters logstore.TraceFilters, pagination logstore.PaginationOptions) (*logstore.TraceSpanSearchResult, error) {
	result, err := s.LogStore.SearchTraceSpans(ctx, filters, pagination)
	if err != nil {
		return nil, err
	}
	result.Pagination.TotalCount = int64(pagination.Offset + len(result.Spans))
	return result, nil
}

// A full page of observations carries a cursor even when the count, read apart from the page,
// does not reach past it, so a span written between the two cannot end the listing early.
func TestLangfuseObservationsCursorSurvivesACountTakenBeforeAnInsert(t *testing.T) {
	ctx := context.Background()
	env := newTraceIngestTestEnvOver(t, traceingest.Config{}, func(store logstore.LogStore) logstore.LogStore {
		return undercountingSpanStore{LogStore: store}
	})
	start := time.Now().UTC().Add(-time.Minute)
	require.NoError(t, env.store.UpsertTraceSpans(ctx, []*logstore.TraceSpan{
		{ProjectID: "p1", TraceID: "tc", SpanID: "older", ParentSpanID: "tc", Source: logstore.TraceSourceLangfuse, Name: "older", Kind: logstore.TraceSpanKindLLM, StartTime: start},
		{ProjectID: "p1", TraceID: "tc", SpanID: "newer", ParentSpanID: "tc", Source: logstore.TraceSourceLangfuse, Name: "newer", Kind: logstore.TraceSpanKindLLM, StartTime: start.Add(time.Second)},
	}))
	page := func(cursor string) ([]string, string) {
		url := "/tracing/langfuse/api/public/v2/observations?traceId=tc&limit=1"
		if cursor != "" {
			url += "&cursor=" + cursor
		}
		resp := env.do(fasthttp.MethodGet, url, langfuseAuth(), nil)
		require.Equal(t, fasthttp.StatusOK, resp.Response.StatusCode(), string(resp.Response.Body()))
		var body struct {
			Data []map[string]any `json:"data"`
			Meta map[string]any   `json:"meta"`
		}
		require.NoError(t, sonic.Unmarshal(resp.Response.Body(), &body))
		ids := make([]string, 0, len(body.Data))
		for _, observation := range body.Data {
			ids = append(ids, observation["id"].(string))
		}
		next, _ := body.Meta["cursor"].(string)
		return ids, next
	}
	first, cursor := page("")
	require.Len(t, first, 1)
	require.Equal(t, "1", cursor, "a full page carries a cursor")
	second, _ := page(cursor)
	require.Len(t, second, 1)
	assert.ElementsMatch(t, []string{"older", "newer"}, append(first, second...), "following the cursor reaches the other observation")
}

// The userId and sessionId filters match an observation by its trace's user and session, which
// Langfuse sets on the trace, and the observation reports them.
func TestLangfuseObservationsFilterByTheTracesUserAndSession(t *testing.T) {
	env := newTraceIngestTestEnv(t)
	auth := langfuseAuth()
	batch := `{"batch":[
		{"id":"e1","type":"trace-create","timestamp":"2026-11-12T10:00:00Z","body":{"id":"tr-u","name":"run","userId":"U","sessionId":"S"}},
		{"id":"e2","type":"generation-create","timestamp":"2026-11-12T10:00:00Z","body":{"id":"gen-u","traceId":"tr-u","name":"llm","startTime":"2026-11-12T10:00:00.100Z"}},
		{"id":"e3","type":"trace-create","timestamp":"2026-11-12T10:00:00Z","body":{"id":"tr-other","name":"run","userId":"V","sessionId":"T"}},
		{"id":"e4","type":"generation-create","timestamp":"2026-11-12T10:00:00Z","body":{"id":"gen-other","traceId":"tr-other","name":"llm","startTime":"2026-11-12T10:00:00.100Z"}}
	]}`
	require.Equal(t, fasthttp.StatusMultiStatus, env.do(fasthttp.MethodPost, "/tracing/langfuse/api/public/ingestion", auth, []byte(batch)).Response.StatusCode())
	list := func(query string) []map[string]any {
		resp := env.do(fasthttp.MethodGet, "/tracing/langfuse/api/public/v2/observations?fields=basic&"+query, auth, nil)
		require.Equal(t, fasthttp.StatusOK, resp.Response.StatusCode(), query+": "+string(resp.Response.Body()))
		var page struct {
			Data []map[string]any `json:"data"`
		}
		require.NoError(t, sonic.Unmarshal(resp.Response.Body(), &page))
		return page.Data
	}
	for _, query := range []string{"userId=U", "sessionId=S", "userId=U&sessionId=S"} {
		found := list(query)
		require.Len(t, found, 1, query)
		assert.Equal(t, "gen-u", found[0]["id"], query)
		assert.Equal(t, "U", found[0]["userId"], "the observation reports its trace's user")
		assert.Equal(t, "S", found[0]["sessionId"], "the observation reports its trace's session")
	}
	assert.Empty(t, list("userId=nobody"))
	assert.Empty(t, list("userId=U&sessionId=T"), "both filters must match")
}

// An observation that holds its own user and session is matched by them, not by its trace's, so a
// filter never selects an observation the response then renders with other values.
func TestLangfuseObservationsFilterPrefersTheirOwnUserAndSession(t *testing.T) {
	env := newTraceIngestTestEnv(t)
	auth := langfuseAuth()
	batch := `{"batch":[
		{"id":"e1","type":"trace-create","timestamp":"2026-11-12T10:00:00Z","body":{"id":"tr-u","name":"run","userId":"U","sessionId":"S"}},
		{"id":"e2","type":"generation-create","timestamp":"2026-11-12T10:00:00Z","body":{"id":"gen-u","traceId":"tr-u","name":"llm","startTime":"2026-11-12T10:00:00.100Z"}}
	]}`
	require.Equal(t, fasthttp.StatusMultiStatus, env.do(fasthttp.MethodPost, "/tracing/langfuse/api/public/ingestion", auth, []byte(batch)).Response.StatusCode())
	require.NoError(t, env.store.UpsertTraceSpans(context.Background(), []*logstore.TraceSpan{
		{ProjectID: "p1", TraceID: "tr-u", SpanID: "gen-own", ParentSpanID: "tr-u", Source: logstore.TraceSourceLangfuse, Name: "own", Kind: logstore.TraceSpanKindLLM, StartTime: time.Now().UTC().Add(-time.Minute), UserID: "V", SessionID: "T"},
	}))
	ids := func(query string) []string {
		resp := env.do(fasthttp.MethodGet, "/tracing/langfuse/api/public/v2/observations?fields=basic&"+query, auth, nil)
		require.Equal(t, fasthttp.StatusOK, resp.Response.StatusCode(), query+": "+string(resp.Response.Body()))
		var page struct {
			Data []map[string]any `json:"data"`
		}
		require.NoError(t, sonic.Unmarshal(resp.Response.Body(), &page))
		found := []string{}
		for _, observation := range page.Data {
			found = append(found, observation["id"].(string))
		}
		return found
	}
	assert.ElementsMatch(t, []string{"gen-u"}, ids("userId=U&traceId=tr-u"), "an observation with its own user is not matched by its trace's")
	assert.ElementsMatch(t, []string{"gen-own"}, ids("userId=V&traceId=tr-u"))
	assert.ElementsMatch(t, []string{"gen-u"}, ids("sessionId=S&traceId=tr-u"))
	assert.ElementsMatch(t, []string{"gen-own"}, ids("sessionId=T&traceId=tr-u"))
}

// spanLookupCountingStore counts the span lookups a request makes.
type spanLookupCountingStore struct {
	logstore.LogStore
	lookups atomic.Int32
}

// FindTraceSpans counts the call and reads through to the wrapped store.
func (s *spanLookupCountingStore) FindTraceSpans(ctx context.Context, projectID string, keys []logstore.TraceSpanKey) ([]*logstore.TraceSpan, error) {
	s.lookups.Add(1)
	return s.LogStore.FindTraceSpans(ctx, projectID, keys)
}

// An observation reports its trace's tags, name and release in the trace_context group, which a
// generation never carries itself, and the trace row is read only when a requested group needs it.
func TestLangfuseObservationsReportTheirTraceContext(t *testing.T) {
	counting := &spanLookupCountingStore{}
	env := newTraceIngestTestEnvOver(t, traceingest.Config{}, func(store logstore.LogStore) logstore.LogStore {
		counting.LogStore = store
		return counting
	})
	auth := langfuseAuth()
	batch := `{"batch":[
		{"id":"e1","type":"trace-create","timestamp":"2026-11-12T10:00:00Z","body":{"id":"tr-ctx","name":"checkout","release":"v7","tags":["prod","eu"],"userId":"U"}},
		{"id":"e2","type":"generation-create","timestamp":"2026-11-12T10:00:00Z","body":{"id":"gen-ctx","traceId":"tr-ctx","name":"llm","startTime":"2026-11-12T10:00:00.100Z"}}
	]}`
	require.Equal(t, fasthttp.StatusMultiStatus, env.do(fasthttp.MethodPost, "/tracing/langfuse/api/public/ingestion", auth, []byte(batch)).Response.StatusCode())
	fetch := func(fields string) map[string]any {
		resp := env.do(fasthttp.MethodGet, "/tracing/langfuse/api/public/v2/observations?traceId=tr-ctx&fields="+fields, auth, nil)
		require.Equal(t, fasthttp.StatusOK, resp.Response.StatusCode(), string(resp.Response.Body()))
		var page struct {
			Data []map[string]any `json:"data"`
		}
		require.NoError(t, sonic.Unmarshal(resp.Response.Body(), &page))
		require.Len(t, page.Data, 1)
		return page.Data[0]
	}
	withContext := fetch("core,trace_context")
	assert.ElementsMatch(t, []any{"prod", "eu"}, withContext["tags"])
	assert.Equal(t, "checkout", withContext["traceName"])
	assert.Equal(t, "v7", withContext["release"])
	without := fetch("core,basic")
	for _, field := range []string{"tags", "traceName", "release"} {
		assert.NotContains(t, without, field, "the trace_context group is not requested")
	}
	assert.Equal(t, "U", without["userId"])

	before := counting.lookups.Load()
	fetch("core,io")
	assert.Equal(t, before, counting.lookups.Load(), "no requested group reads the trace row")
}

// A score is dated at the timestamp the client gave it, which the time filters and the rendered
// timestamp use; a batch score without one takes its event's timestamp.
func TestLangfuseScoreKeepsItsTimestamp(t *testing.T) {
	env := newTraceIngestTestEnv(t)
	auth := langfuseAuth()
	created := env.do(fasthttp.MethodPost, "/tracing/langfuse/api/public/scores", auth, []byte(`{"id":"sc-ts","traceId":"tr-1","name":"x","value":1,"timestamp":"2026-11-12T10:00:00Z"}`))
	require.Equal(t, fasthttp.StatusOK, created.Response.StatusCode(), string(created.Response.Body()))
	batch := `{"batch":[{"id":"e1","type":"score-create","timestamp":"2026-11-12T10:00:03Z","body":{"id":"sc-event","traceId":"tr-1","name":"y","value":1}}]}`
	require.Equal(t, fasthttp.StatusMultiStatus, env.do(fasthttp.MethodPost, "/tracing/langfuse/api/public/ingestion", auth, []byte(batch)).Response.StatusCode())
	list := func(query string) map[string]string {
		resp := env.do(fasthttp.MethodGet, "/tracing/langfuse/api/public/v3/scores?"+query, auth, nil)
		require.Equal(t, fasthttp.StatusOK, resp.Response.StatusCode(), query+": "+string(resp.Response.Body()))
		var page struct {
			Data []map[string]any `json:"data"`
		}
		require.NoError(t, sonic.Unmarshal(resp.Response.Body(), &page))
		found := map[string]string{}
		for _, score := range page.Data {
			found[score["id"].(string)] = score["timestamp"].(string)
		}
		return found
	}
	assert.Equal(t, map[string]string{"sc-ts": "2026-11-12T10:00:00.000Z"}, list("fromTimestamp=2026-11-12T10:00:00Z&toTimestamp=2026-11-12T10:00:01Z"))
	assert.Equal(t, map[string]string{"sc-event": "2026-11-12T10:00:03.000Z"}, list("fromTimestamp=2026-11-12T10:00:02Z&toTimestamp=2026-11-12T10:00:04Z"))
}

// A score posted with an id is stored once however often it is retried, and two scores posted
// without ids are two scores, each with a fresh id, as Langfuse itself stores them.
func TestLangfuseScoreIDsKeepRetriesOnceAndIDlessScoresApart(t *testing.T) {
	ctx := context.Background()
	env := newTraceIngestTestEnv(t)
	post := func(body string) string {
		t.Helper()
		resp := env.do(fasthttp.MethodPost, "/tracing/langfuse/api/public/scores", langfuseAuth(), []byte(body))
		require.Equal(t, fasthttp.StatusOK, resp.Response.StatusCode(), string(resp.Response.Body()))
		var created struct {
			ID string `json:"id"`
		}
		require.NoError(t, sonic.Unmarshal(resp.Response.Body(), &created))
		return created.ID
	}
	withID := `{"id":"score-1","traceId":"retry-trace","name":"helpful","value":1}`
	assert.Equal(t, "score-1", post(withID))
	assert.Equal(t, "score-1", post(withID), "the retry is answered with the same id")
	scores, err := env.store.ListTraceScores(ctx, "p1", "retry-trace")
	require.NoError(t, err)
	assert.Len(t, scores, 1, "a retried score replaces its first copy")

	idless := `{"traceId":"idless-trace","name":"helpful","value":1}`
	first, second := post(idless), post(idless)
	assert.NotEmpty(t, first)
	assert.NotEqual(t, first, second, "each score sent without an id gets its own")
	scores, err = env.store.ListTraceScores(ctx, "p1", "idless-trace")
	require.NoError(t, err)
	assert.Len(t, scores, 2, "two scores sent without ids are both kept")
}
