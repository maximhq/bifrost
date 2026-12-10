package handlers

import (
	"context"
	"encoding/base64"
	"errors"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bytedance/sonic"
	"github.com/fasthttp/router"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/maximhq/bifrost/framework/traceingest"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

func braintrustAuth() map[string]string {
	return map[string]string{"Authorization": "Bearer " + traceTestKey}
}

// auditEvents lists the audit events a request recorded.
func auditEvents(ctx *fasthttp.RequestCtx) []string {
	changes, _ := ctx.UserValue(configstore.AuditChangesUserValueKey).([]configstore.AuditChange)
	var events []string
	for _, change := range changes {
		events = append(events, change.EventName)
	}
	return events
}

func decodeJSON(t *testing.T, ctx *fasthttp.RequestCtx) map[string]any {
	t.Helper()
	var body map[string]any
	require.NoError(t, sonic.Unmarshal(ctx.Response.Body(), &body), string(ctx.Response.Body()))
	return body
}

// TestBraintrustSDKFlow walks the calls a Braintrust SDK makes with BRAINTRUST_APP_URL pointed at
// Bifrost: login, project register, version, a log flush whose merge row arrives in its own
// request, then feedback and a comment addressed by row id.
func TestBraintrustSDKFlow(t *testing.T) {
	ctx := context.Background()
	env := newTraceIngestTestEnv(t)
	auth := braintrustAuth()

	assert.Equal(t, fasthttp.StatusUnauthorized, env.do(fasthttp.MethodPost, "/tracing/braintrust/api/apikey/login", nil, nil).Response.StatusCode())
	login := env.do(fasthttp.MethodPost, "/tracing/braintrust/api/apikey/login", auth, nil)
	require.Equal(t, fasthttp.StatusOK, login.Response.StatusCode(), string(login.Response.Body()))
	org := decodeJSON(t, login)["org_info"].([]any)[0].(map[string]any)
	assert.Equal(t, "http://bifrost.test/tracing/braintrust", org["api_url"], "every later SDK call comes back to this adapter")

	register := env.do(fasthttp.MethodPost, "/tracing/braintrust/api/project/register", auth, []byte(`{"project_name":"My first project","org_id":"bifrost"}`))
	require.Equal(t, fasthttp.StatusOK, register.Response.StatusCode(), string(register.Response.Body()))
	projectID := decodeJSON(t, register)["project"].(map[string]any)["id"].(string)
	require.NotEmpty(t, projectID)
	assert.Equal(t, []string{"trace_project.created"}, auditEvents(register), "a project a key creates is recorded")
	again := env.do(fasthttp.MethodPost, "/tracing/braintrust/v1/project", auth, []byte(`{"name":"My first project"}`))
	assert.Equal(t, projectID, decodeJSON(t, again)["id"], "registering the same name returns the same project")
	assert.Empty(t, auditEvents(again), "an existing project is not recorded again")
	assert.Equal(t, fasthttp.StatusOK, env.do(fasthttp.MethodGet, "/tracing/braintrust/v1/project/"+projectID, auth, nil).Response.StatusCode())

	version := decodeJSON(t, env.do(fasthttp.MethodGet, "/tracing/braintrust/version", nil, nil))
	assert.EqualValues(t, braintrustMaxPayloadBytes, version["logs3_payload_max_bytes"])

	// The SDK flushes the span start and its end as separate rows, and here the end lands first.
	end := `{"rows":[{"id":"row-llm","span_id":"span-llm","root_span_id":"span-root","project_id":"` + projectID + `","log_id":"g","_is_merge":true,
		"output":[{"message":{"role":"assistant","content":"Paris"}}],"metrics":{"end":1700000001.5,"prompt_tokens":12,"completion_tokens":5,"tokens":17}}],"api_version":2}`
	flushed := env.do(fasthttp.MethodPost, "/tracing/braintrust/logs3", auth, []byte(end))
	require.Equal(t, fasthttp.StatusOK, flushed.Response.StatusCode(), string(flushed.Response.Body()))
	assert.Equal(t, []any{"row-llm"}, decodeJSON(t, flushed)["row_ids"])
	start := `{"rows":[
		{"id":"row-root","span_id":"span-root","root_span_id":"span-root","project_id":"` + projectID + `","log_id":"g","span_attributes":{"name":"Bifrost agent","type":"task"},"input":"capital of France?","output":"Paris","metrics":{"start":1700000000,"end":1700000002},"tags":["demo"]},
		{"id":"row-llm","span_id":"span-llm","root_span_id":"span-root","span_parents":["span-root"],"project_id":"` + projectID + `","log_id":"g","span_attributes":{"name":"Chat Completion","type":"llm"},
		 "input":[{"role":"user","content":"capital of France?"}],"metadata":{"model":"gpt-4o"},"metrics":{"start":1700000000.5}}
	],"api_version":2}`
	require.Equal(t, fasthttp.StatusOK, env.do(fasthttp.MethodPost, "/tracing/braintrust/logs3", auth, []byte(start)).Response.StatusCode())

	spans, err := env.store.ListTraceSpans(ctx, projectID, "span-root")
	require.NoError(t, err)
	require.Len(t, spans, 2)
	byID := map[string]*logstore.TraceSpan{}
	for _, span := range spans {
		byID[span.SpanID] = span
	}
	llm := byID["span-llm"]
	assert.False(t, llm.Partial, "the base row completed the span whose merge row came first")
	assert.Equal(t, "Chat Completion", llm.Name)
	assert.Equal(t, logstore.TraceSpanKindLLM, llm.Kind)
	assert.Equal(t, 17, llm.TotalTokens)
	assert.InDelta(t, 1000, *llm.DurationMs, 1e-6)
	assert.Equal(t, "gpt-4o", llm.Model)

	feedback := `{"rows":[
		{"id":"row-llm","project_id":"` + projectID + `","log_id":"g","_is_merge":true,"scores":{"correctness":1},"expected":"Paris"},
		{"id":"comment-1","project_id":"` + projectID + `","log_id":"g","origin":{"id":"row-llm"},"comment":{"text":"good answer"}},
		{"id":"row-unknown","project_id":"` + projectID + `","_is_merge":true,"scores":{"x":1}}
	],"api_version":2}`
	require.Equal(t, fasthttp.StatusOK, env.do(fasthttp.MethodPost, "/tracing/braintrust/logs3", auth, []byte(feedback)).Response.StatusCode())
	require.NoError(t, env.service.FlushRollups(ctx))
	trace, err := env.store.FindTrace(ctx, projectID, "span-root")
	require.NoError(t, err)
	assert.Equal(t, "Bifrost agent", trace.Name)
	assert.Equal(t, map[string]float64{"correctness": 1}, trace.ScoresParsed, "feedback addressed by row id reached its span")
	assert.Equal(t, []string{"demo"}, trace.TagsParsed)
	comments, err := env.store.ListTraceComments(ctx, projectID, "span-root")
	require.NoError(t, err)
	require.Len(t, comments, 1)
	assert.Equal(t, "span-llm", comments[0].SpanID)
	llmAfter, err := env.store.FindTraceSpansByRowIDs(ctx, projectID, []string{"row-llm"})
	require.NoError(t, err)
	assert.Equal(t, "Paris", llmAfter[0].Expected)

	// span.link() and the project URL land on the Bifrost dashboard.
	link := env.do(fasthttp.MethodGet, "/tracing/braintrust/app/bifrost/object?object_type=project_logs&object_id="+projectID+"&id=row-llm", nil, nil)
	assert.Equal(t, fasthttp.StatusFound, link.Response.StatusCode())
	assert.Contains(t, string(link.Response.Header.Peek("Location")), "trace=span-root&span=span-llm")
	projectLink := env.do(fasthttp.MethodGet, "/tracing/braintrust/app/bifrost/p/My%20first%20project/logs", nil, nil)
	assert.Equal(t, fasthttp.StatusFound, projectLink.Response.StatusCode())
	assert.Contains(t, string(projectLink.Response.Header.Peek("Location")), "project=My+first+project")

	btql := env.do(fasthttp.MethodPost, "/tracing/braintrust/btql", auth, []byte(`{"query":"select: *"}`))
	assert.Equal(t, fasthttp.StatusNotImplemented, btql.Response.StatusCode())
	assert.Contains(t, string(btql.Response.Body()), "BTQL is not supported")
}

// TestBraintrustExperimentOverflowAndAttachments pins the rest: an experiment's rows land in its
// project, a payload too large to post inline goes through the overflow upload, an attachment is
// uploaded to the URL the SDK is handed, and the eval summary calls end cleanly.
func TestBraintrustExperimentOverflowAndAttachments(t *testing.T) {
	ctx := context.Background()
	env := newTraceIngestTestEnv(t)
	auth := braintrustAuth()

	registered := decodeJSON(t, env.do(fasthttp.MethodPost, "/tracing/braintrust/api/experiment/register", auth, []byte(`{"project_name":"agent","experiment_name":"baseline"}`)))
	experimentID := registered["experiment"].(map[string]any)["id"].(string)
	assert.Equal(t, "p1", registered["project"].(map[string]any)["id"])

	overflow := decodeJSON(t, env.do(fasthttp.MethodPost, "/tracing/braintrust/logs3/overflow", auth, []byte(`{"content_type":"application/json","size_bytes":9000000}`)))
	key, signedURL := overflow["key"].(string), overflow["signedUrl"].(string)
	assert.Equal(t, "http://bifrost.test/tracing/uploads/"+key, signedURL)
	payload := `{"rows":[{"id":"row-e","span_id":"case-1","root_span_id":"case-1","experiment_id":"` + experimentID + `","span_attributes":{"name":"eval","type":"eval"},"input":"2+2","output":"4","expected":"4","scores":{"exact":1},"metrics":{"start":1700000000,"end":1700000001}}],"api_version":2}`
	require.Equal(t, fasthttp.StatusOK, env.do(fasthttp.MethodPut, "/tracing/uploads/"+key, nil, []byte(payload)).Response.StatusCode())
	reference := env.do(fasthttp.MethodPost, "/tracing/braintrust/logs3", auth, []byte(`{"rows":{"type":"logs3_overflow","key":"`+key+`"},"api_version":2}`))
	require.Equal(t, fasthttp.StatusOK, reference.Response.StatusCode(), string(reference.Response.Body()))
	spans, err := env.store.ListTraceSpans(ctx, "p1", "case-1")
	require.NoError(t, err)
	require.Len(t, spans, 1, "an experiment's rows are spans of its project")
	assert.Equal(t, experimentID, spans[0].ExperimentID)
	assert.Equal(t, logstore.TraceSpanKindEval, spans[0].Kind)
	assert.Equal(t, fasthttp.StatusBadRequest, env.do(fasthttp.MethodPost, "/tracing/braintrust/logs3", auth, []byte(`{"rows":{"type":"logs3_overflow","key":"nope"}}`)).Response.StatusCode())

	attachment := decodeJSON(t, env.do(fasthttp.MethodPost, "/tracing/braintrust/attachment", auth, []byte(`{"key":"7c9e6679-7425-40de-944b-e07fc1f90ae7","filename":"shot.png","content_type":"image/png","org_id":"bifrost"}`)))
	uploadURL := attachment["signedUrl"].(string)
	uploadPath := strings.TrimPrefix(uploadURL, "http://bifrost.test")
	uploadID, _, _ := strings.Cut(strings.TrimPrefix(uploadPath, "/tracing/uploads/"), "?")
	// The attachment's id is derived from its key, so the URL also carries a random token.
	assert.Equal(t, fasthttp.StatusNotFound, env.do(fasthttp.MethodPut, "/tracing/uploads/"+uploadID, map[string]string{"Content-Type": "image/png"}, []byte("forged")).Response.StatusCode(), "the computable path alone is not enough")
	require.Equal(t, fasthttp.StatusOK, env.do(fasthttp.MethodPut, uploadPath, map[string]string{"Content-Type": "image/png"}, []byte("png")).Response.StatusCode())
	assert.Equal(t, fasthttp.StatusOK, env.do(fasthttp.MethodPost, "/tracing/braintrust/attachment/status", auth, []byte(`{"key":"7c9e6679-7425-40de-944b-e07fc1f90ae7","status":{"upload_status":"done"}}`)).Response.StatusCode())
	stored, data, err := env.store.ReadTraceUploadBytes(ctx, uploadID)
	require.NoError(t, err)
	assert.Equal(t, []byte("png"), data)
	assert.Equal(t, "shot.png", stored.Filename)

	summary := env.do(fasthttp.MethodGet, "/tracing/braintrust/v1/experiment/"+experimentID+"/summarize?summarize_scores=true", auth, nil)
	require.Equal(t, fasthttp.StatusOK, summary.Response.StatusCode())
	summarized := decodeJSON(t, summary)
	assert.Equal(t, "baseline", summarized["experiment_name"], "the summary names the experiment as it was registered")
	exact := summarized["scores"].(map[string]any)["exact"].(map[string]any)
	assert.Equal(t, 1.0, exact["score"], "the summary is the mean of the experiment's own scores")
	assert.Nil(t, exact["diff"], "there is no base experiment to compare against")
	assert.InDelta(t, 1.0, summarized["metrics"].(map[string]any)["duration"].(map[string]any)["metric"], 1e-9, "duration is reported in seconds")
	assert.Equal(t, fasthttp.StatusBadRequest, env.do(fasthttp.MethodPost, "/tracing/braintrust/api/base_experiment/get_id", auth, []byte(`{"id":"`+experimentID+`"}`)).Response.StatusCode())
	assert.Equal(t, fasthttp.StatusOK, env.do(fasthttp.MethodGet, "/tracing/braintrust/experiment-comparison2?experiment_id="+experimentID, auth, nil).Response.StatusCode())

	// OTLP through Braintrust's endpoint: x-bt-parent names the project.
	headers := map[string]string{"Authorization": auth["Authorization"], "Content-Type": "application/x-protobuf", "x-bt-parent": "project_name:agent"}
	require.Equal(t, fasthttp.StatusOK, env.do(fasthttp.MethodPost, "/tracing/braintrust/otel/v1/traces", headers, otlpTestExport(t)).Response.StatusCode())
	otlpSpans, err := env.store.ListTraceSpans(ctx, "p1", otlpTestTrace)
	require.NoError(t, err)
	assert.Len(t, otlpSpans, 3)
	exported := base64.StdEncoding.EncodeToString(append([]byte{4, 2, 0}, `{"object_id":"p1"}`...))
	headers["x-bt-parent"] = exported
	assert.Equal(t, fasthttp.StatusOK, env.do(fasthttp.MethodPost, "/tracing/braintrust/otel/v1/traces", headers, otlpTestExport(t)).Response.StatusCode(), "an exported span names its project too")
}

// Feedback names its span by row id, which is unique only inside one experiment. A comment for
// experiment E1 lands on E1's span even when E2 holds a row with the same id.
func TestBraintrustFeedbackRowIDsAreScopedToTheirExperiment(t *testing.T) {
	ctx := context.Background()
	env := newTraceIngestTestEnv(t)
	auth := braintrustAuth()
	register := func(name string) string {
		registered := decodeJSON(t, env.do(fasthttp.MethodPost, "/tracing/braintrust/api/experiment/register", auth, []byte(`{"project_name":"agent","experiment_name":"`+name+`"}`)))
		return registered["experiment"].(map[string]any)["id"].(string)
	}
	e1, e2 := register("first"), register("second")
	rows := `{"rows":[
		{"id":"shared","span_id":"s1","root_span_id":"t1","experiment_id":"` + e1 + `","span_attributes":{"name":"case","type":"eval"},"metrics":{"start":1700000000,"end":1700000001}},
		{"id":"shared","span_id":"s2","root_span_id":"t2","experiment_id":"` + e2 + `","span_attributes":{"name":"case","type":"eval"},"metrics":{"start":1700000000,"end":1700000001}}
	],"api_version":2}`
	require.Equal(t, fasthttp.StatusOK, env.do(fasthttp.MethodPost, "/tracing/braintrust/logs3", auth, []byte(rows)).Response.StatusCode())
	comment := `{"rows":[{"id":"c1","experiment_id":"` + e1 + `","origin":{"id":"shared"},"comment":{"text":"on e1"}}],"api_version":2}`
	require.Equal(t, fasthttp.StatusOK, env.do(fasthttp.MethodPost, "/tracing/braintrust/logs3", auth, []byte(comment)).Response.StatusCode())

	onE1, err := env.store.ListTraceComments(ctx, "p1", "t1")
	require.NoError(t, err)
	onE2, err := env.store.ListTraceComments(ctx, "p1", "t2")
	require.NoError(t, err)
	assert.Len(t, onE1, 1, "the comment reaches E1's span")
	assert.Empty(t, onE2, "not E2's span with the same row id")
}

// x-bt-parent can name an experiment. Spans sent on Braintrust's OTLP route under it belong to that
// experiment, as rows logged to it through logs3 do.
func TestBraintrustOTLPKeepsTheExperiment(t *testing.T) {
	env := newTraceIngestTestEnv(t)
	auth := braintrustAuth()
	registered := decodeJSON(t, env.do(fasthttp.MethodPost, "/tracing/braintrust/api/experiment/register", auth, []byte(`{"project_name":"agent","experiment_name":"otel"}`)))
	experimentID := registered["experiment"].(map[string]any)["id"].(string)
	headers := map[string]string{"Content-Type": "application/x-protobuf", "x-bt-parent": "experiment_id:" + experimentID}
	for name, value := range auth {
		headers[name] = value
	}
	resp := env.do(fasthttp.MethodPost, "/tracing/braintrust/otel/v1/traces", headers, otlpTestExport(t))
	require.Equal(t, fasthttp.StatusOK, resp.Response.StatusCode(), string(resp.Response.Body()))
	spans, err := env.store.ListTraceSpans(context.Background(), "p1", otlpTestTrace)
	require.NoError(t, err)
	require.NotEmpty(t, spans)
	for _, span := range spans {
		assert.Equal(t, experimentID, span.ExperimentID, span.SpanID)
	}
}

// An x-bt-parent that is neither a typed reference nor an exported span is refused, not routed to
// the key's default project. A typed reference of a kind this adapter does not know keeps the
// default project, and no header at all keeps it too.
func TestBraintrustOTLPRefusesAnUndecodableParent(t *testing.T) {
	env := newTraceIngestTestEnv(t)
	post := func(parent string) int {
		headers := map[string]string{"Content-Type": "application/x-protobuf"}
		if parent != "" {
			headers["x-bt-parent"] = parent
		}
		for name, value := range braintrustAuth() {
			headers[name] = value
		}
		return env.do(fasthttp.MethodPost, "/tracing/braintrust/otel/v1/traces", headers, otlpTestExport(t)).Response.StatusCode()
	}
	assert.Equal(t, fasthttp.StatusBadRequest, post("not-base64"))
	assert.Equal(t, fasthttp.StatusOK, post("playground_id:abc"))
	assert.Equal(t, fasthttp.StatusOK, post(""))
}

// registerBraintrustExperiments registers one experiment per name in project "agent" and returns their ids.
func registerBraintrustExperiments(t *testing.T, env *traceIngestTestEnv, names ...string) []string {
	t.Helper()
	ids := make([]string, 0, len(names))
	for _, name := range names {
		registered := decodeJSON(t, env.do(fasthttp.MethodPost, "/tracing/braintrust/api/experiment/register", braintrustAuth(), []byte(`{"project_name":"agent","experiment_name":"`+name+`"}`)))
		ids = append(ids, registered["experiment"].(map[string]any)["id"].(string))
	}
	return ids
}

// braintrustSharedRowFlush logs one span per experiment, each with row id "shared" and trace "t<n>".
func braintrustSharedRowFlush(experiments []string) string {
	rows := make([]string, 0, len(experiments))
	for i, experiment := range experiments {
		n := string(rune('1' + i))
		rows = append(rows, `{"id":"shared","span_id":"s`+n+`","root_span_id":"t`+n+`","experiment_id":"`+experiment+`","span_attributes":{"name":"case","type":"eval"},"metrics":{"start":1700000000,"end":1700000001}}`)
	}
	return `{"rows":[` + strings.Join(rows, ",") + `],"api_version":2}`
}

// Feedback finds its span however many experiments hold a row with the same id.
func TestBraintrustFeedbackFindsItsSpanAmongManyExperiments(t *testing.T) {
	ctx := context.Background()
	env := newTraceIngestTestEnv(t)
	auth := braintrustAuth()
	experiments := registerBraintrustExperiments(t, env, "first", "second", "third")
	require.Equal(t, fasthttp.StatusOK, env.do(fasthttp.MethodPost, "/tracing/braintrust/logs3", auth, []byte(braintrustSharedRowFlush(experiments))).Response.StatusCode())
	comment := `{"rows":[{"id":"c1","experiment_id":"` + experiments[2] + `","origin":{"id":"shared"},"comment":{"text":"on the third"}}],"api_version":2}`
	require.Equal(t, fasthttp.StatusOK, env.do(fasthttp.MethodPost, "/tracing/braintrust/logs3", auth, []byte(comment)).Response.StatusCode())
	onThird, err := env.store.ListTraceComments(ctx, "p1", "t3")
	require.NoError(t, err)
	assert.Len(t, onThird, 1, "the comment reaches the third experiment's span")
}

// span.link() names the experiment as object_id: the redirect opens that experiment's span, not
// another experiment's span with the same row id.
func TestBraintrustObjectRedirectOpensTheNamedExperiment(t *testing.T) {
	env := newTraceIngestTestEnv(t)
	experiments := registerBraintrustExperiments(t, env, "first", "second")
	require.Equal(t, fasthttp.StatusOK, env.do(fasthttp.MethodPost, "/tracing/braintrust/logs3", braintrustAuth(), []byte(braintrustSharedRowFlush(experiments))).Response.StatusCode())
	for i, experiment := range experiments {
		n := string(rune('1' + i))
		link := env.do(fasthttp.MethodGet, "/tracing/braintrust/app/bifrost/object?object_type=experiment&object_id="+experiment+"&id=shared", nil, nil)
		require.Equal(t, fasthttp.StatusFound, link.Response.StatusCode())
		assert.Contains(t, string(link.Response.Header.Peek("Location")), "trace=t"+n+"&span=s"+n, experiment)
	}
	logs := env.do(fasthttp.MethodGet, "/tracing/braintrust/app/bifrost/object?object_type=project_logs&object_id=p1&id=shared", nil, nil)
	assert.NotContains(t, string(logs.Response.Header.Peek("Location")), "trace=", "project logs hold no row with this id, only experiments do")
}

// The span rate is charged once for a whole flush. Charged per project group, a retried flush would
// store the first group again and be refused on the second, every time. With a cap of three, a
// two-span flush split across two projects leaves room for exactly one more span in the same second.
func TestBraintrustFlushRateIsChargedOnce(t *testing.T) {
	env := newTraceIngestTestEnvWith(t, traceingest.Config{MaxSpansPerSecond: 3})
	startInFreshSecond()
	body := `{"rows":[
		{"id":"r1","span_id":"s1","root_span_id":"t1","project_id":"alpha","metrics":{"start":1700000000,"end":1700000001}},
		{"id":"r2","span_id":"s2","root_span_id":"t2","project_id":"beta","metrics":{"start":1700000000,"end":1700000001}}
	],"api_version":2}`
	resp := env.do(fasthttp.MethodPost, "/tracing/braintrust/logs3", braintrustAuth(), []byte(body))
	require.Equal(t, fasthttp.StatusOK, resp.Response.StatusCode(), string(resp.Response.Body()))
	one := func(id string) []byte {
		return []byte(`{"rows":[{"id":"` + id + `","span_id":"` + id + `","root_span_id":"t3","project_id":"alpha","metrics":{"start":1700000000,"end":1700000001}}],"api_version":2}`)
	}
	resp = env.do(fasthttp.MethodPost, "/tracing/braintrust/logs3", braintrustAuth(), one("r3"))
	assert.Equal(t, fasthttp.StatusOK, resp.Response.StatusCode(), "the flush was charged two spans, not more: "+string(resp.Response.Body()))
	resp = env.do(fasthttp.MethodPost, "/tracing/braintrust/logs3", braintrustAuth(), one("r4"))
	assert.Equal(t, fasthttp.StatusTooManyRequests, resp.Response.StatusCode(), "the flush was charged two spans, not fewer: "+string(resp.Response.Body()))
}

// Two comment rows with the same text on one span are two comments. A resent row stays one.
func TestBraintrustCommentsKeepTheirOwnRowIDs(t *testing.T) {
	ctx := context.Background()
	env := newTraceIngestTestEnv(t)
	auth := braintrustAuth()
	span := `{"rows":[{"id":"row-1","span_id":"s1","root_span_id":"t1","project_id":"p1","metrics":{"start":1700000000,"end":1700000001}}],"api_version":2}`
	require.Equal(t, fasthttp.StatusOK, env.do(fasthttp.MethodPost, "/tracing/braintrust/logs3", auth, []byte(span)).Response.StatusCode())
	comments := `{"rows":[
		{"id":"c1","project_id":"p1","origin":{"id":"row-1"},"comment":{"text":"+1"}},
		{"id":"c2","project_id":"p1","origin":{"id":"row-1"},"comment":{"text":"+1"}}
	],"api_version":2}`
	for range 2 {
		require.Equal(t, fasthttp.StatusOK, env.do(fasthttp.MethodPost, "/tracing/braintrust/logs3", auth, []byte(comments)).Response.StatusCode())
	}
	stored, err := env.store.ListTraceComments(ctx, "p1", "t1")
	require.NoError(t, err)
	assert.Len(t, stored, 2)
}

// braintrustRequestAttachment asks for an attachment upload URL and returns the path to PUT to.
func braintrustRequestAttachment(t *testing.T, env *traceIngestTestEnv, auth map[string]string, key string) string {
	t.Helper()
	resp := env.do(fasthttp.MethodPost, "/tracing/braintrust/attachment", auth, []byte(`{"key":"`+key+`","filename":"f.bin","content_type":"application/octet-stream"}`))
	require.Equal(t, fasthttp.StatusOK, resp.Response.StatusCode(), string(resp.Response.Body()))
	return strings.TrimPrefix(decodeJSON(t, resp)["signedUrl"].(string), "http://bifrost.test")
}

// Attachment keys that differ only in punctuation are different attachments.
func TestBraintrustAttachmentKeysDoNotCollide(t *testing.T) {
	env := newTraceIngestTestEnv(t)
	auth := braintrustAuth()
	dotted := braintrustRequestAttachment(t, env, auth, "a.b")
	slashed := braintrustRequestAttachment(t, env, auth, "a/b")
	assert.NotEqual(t, strings.Split(dotted, "?")[0], strings.Split(slashed, "?")[0])
	assert.Equal(t, fasthttp.StatusOK, env.do(fasthttp.MethodPut, dotted, nil, []byte("dot")).Response.StatusCode(), "the first URL still works")
	assert.Equal(t, fasthttp.StatusOK, env.do(fasthttp.MethodPut, slashed, nil, []byte("slash")).Response.StatusCode())
}

// A credential of another project asking for the same attachment key gets its own upload and cannot take
// over the first project's pending one.
func TestBraintrustAttachmentsAreScopedToTheirProject(t *testing.T) {
	ctx := context.Background()
	env := newTraceIngestTestEnv(t)
	env.config.projects["p2"] = &tables.TableTraceProject{ID: "p2", Name: "other"}

	mine := braintrustRequestAttachment(t, env, braintrustAuth(), "shared-key")
	env.handler.SetAuthenticator(scopedTraceAuthenticator{projectIDs: []string{"p2"}})
	theirs := braintrustRequestAttachment(t, env, braintrustAuth(), "shared-key")
	assert.NotEqual(t, strings.Split(mine, "?")[0], strings.Split(theirs, "?")[0])
	require.Equal(t, fasthttp.StatusOK, env.do(fasthttp.MethodPut, mine, nil, []byte("mine")).Response.StatusCode(), "the first project's URL still works")
	require.Equal(t, fasthttp.StatusOK, env.do(fasthttp.MethodPut, theirs, nil, []byte("theirs")).Response.StatusCode())
	upload, data, err := env.store.ReadTraceUploadBytes(ctx, strings.TrimPrefix(strings.Split(mine, "?")[0], "/tracing/uploads/"))
	require.NoError(t, err)
	assert.Equal(t, "p1", upload.ProjectID)
	assert.Equal(t, []byte("mine"), data)
}

// Asking again for an attachment that finished uploading returns a URL that still answers success,
// so an SDK that lost the first answer can finish. The stored file is never replaced.
func TestBraintrustAttachmentReissuedAfterUploadStillSucceeds(t *testing.T) {
	ctx := context.Background()
	env := newTraceIngestTestEnv(t)
	auth := braintrustAuth()
	first := braintrustRequestAttachment(t, env, auth, "done-key")
	require.Equal(t, fasthttp.StatusOK, env.do(fasthttp.MethodPut, first, nil, []byte("original")).Response.StatusCode())
	again := braintrustRequestAttachment(t, env, auth, "done-key")
	resp := env.do(fasthttp.MethodPut, again, nil, []byte("replacement"))
	assert.Equal(t, fasthttp.StatusOK, resp.Response.StatusCode(), string(resp.Response.Body()))
	_, data, err := env.store.ReadTraceUploadBytes(ctx, strings.TrimPrefix(strings.Split(first, "?")[0], "/tracing/uploads/"))
	require.NoError(t, err)
	assert.Equal(t, []byte("original"), data, "a finished upload keeps its bytes")
}

// The project GET routes only look a project up: a key that may create projects gets a 404 for
// an unknown id and an empty list for an unknown name, and no project is made.
func TestBraintrustProjectLookupsCreateNothing(t *testing.T) {
	env := newTraceIngestTestEnv(t)
	auth := braintrustAuth()
	missing := env.do(fasthttp.MethodGet, "/tracing/braintrust/v1/project/no-such-project", auth, nil)
	assert.Equal(t, fasthttp.StatusNotFound, missing.Response.StatusCode(), string(missing.Response.Body()))
	listed := env.do(fasthttp.MethodGet, "/tracing/braintrust/api/project?project_name=typo", auth, nil)
	require.Equal(t, fasthttp.StatusOK, listed.Response.StatusCode(), string(listed.Response.Body()))
	assert.JSONEq(t, `[]`, string(listed.Response.Body()))
	for _, name := range []string{"no-such-project", "typo"} {
		_, err := env.config.GetTraceProjectByName(context.Background(), name)
		assert.Error(t, err, "no project %q is made by a lookup", name)
	}

	found := env.do(fasthttp.MethodGet, "/tracing/braintrust/api/project?project_name=agent", auth, nil)
	require.Equal(t, fasthttp.StatusOK, found.Response.StatusCode(), string(found.Response.Body()))
	assert.Contains(t, string(found.Response.Body()), `"id":"p1"`)
}

// An attachment issued twice before either upload keeps one token while its window is open,
// so the URL handed out first still takes the file.
func TestBraintrustAttachmentIssuedTwiceKeepsTheFirstURLOpen(t *testing.T) {
	env := newTraceIngestTestEnv(t)
	auth := braintrustAuth()
	first := braintrustRequestAttachment(t, env, auth, "twice-key")
	again := braintrustRequestAttachment(t, env, auth, "twice-key")
	assert.Equal(t, first, again)
	resp := env.do(fasthttp.MethodPut, first, nil, []byte("file"))
	assert.Equal(t, fasthttp.StatusOK, resp.Response.StatusCode(), string(resp.Response.Body()))
}

// unreadableUploads is a log store whose overflow uploads cannot be read, as when the object
// store times out.
type unreadableUploads struct {
	logstore.LogStore
}

func (unreadableUploads) ReadTraceUploadBytes(context.Context, string) (*logstore.TraceUpload, []byte, error) {
	return nil, nil, errors.New("object store timed out")
}

// An overflow payload the store fails to read is a retryable failure, not a bad reference; a
// reference to no upload stays a bad request.
func TestBraintrustOverflowReadFailureIsRetryable(t *testing.T) {
	env := newTraceIngestTestEnvOver(t, traceingest.Config{}, func(store logstore.LogStore) logstore.LogStore { return unreadableUploads{store} })
	failed := env.do(fasthttp.MethodPost, "/tracing/braintrust/logs3", braintrustAuth(), []byte(`{"rows":{"type":"logs3_overflow","key":"some-key"},"api_version":2}`))
	assert.Equal(t, fasthttp.StatusServiceUnavailable, failed.Response.StatusCode(), string(failed.Response.Body()))

	plain := newTraceIngestTestEnv(t)
	missing := plain.do(fasthttp.MethodPost, "/tracing/braintrust/logs3", braintrustAuth(), []byte(`{"rows":{"type":"logs3_overflow","key":"no-such-key"},"api_version":2}`))
	assert.Equal(t, fasthttp.StatusBadRequest, missing.Response.StatusCode(), string(missing.Response.Body()))
	assert.Contains(t, string(missing.Response.Body()), "overflow payload not found")
}

// A logs3 body must carry a row array, inline or in its overflow upload; an empty one is valid.
func TestBraintrustLogs3NeedsARowArray(t *testing.T) {
	env := newTraceIngestTestEnv(t)
	auth := braintrustAuth()
	for _, body := range []string{`{"api_version":2}`, `{"rows":42}`, `{"rows":"x"}`} {
		resp := env.do(fasthttp.MethodPost, "/tracing/braintrust/logs3", auth, []byte(body))
		assert.Equal(t, fasthttp.StatusBadRequest, resp.Response.StatusCode(), body)
	}
	empty := env.do(fasthttp.MethodPost, "/tracing/braintrust/logs3", auth, []byte(`{"rows":[]}`))
	require.Equal(t, fasthttp.StatusOK, empty.Response.StatusCode(), string(empty.Response.Body()))

	overflow := decodeJSON(t, env.do(fasthttp.MethodPost, "/tracing/braintrust/logs3/overflow", auth, []byte(`{"content_type":"application/json","size_bytes":10}`)))
	key := overflow["key"].(string)
	require.Equal(t, fasthttp.StatusOK, env.do(fasthttp.MethodPut, "/tracing/uploads/"+key, nil, []byte(`{"api_version":2}`)).Response.StatusCode())
	noRows := env.do(fasthttp.MethodPost, "/tracing/braintrust/logs3", auth, []byte(`{"rows":{"type":"logs3_overflow","key":"`+key+`"},"api_version":2}`))
	assert.Equal(t, fasthttp.StatusBadRequest, noRows.Response.StatusCode(), string(noRows.Response.Body()))
}

// Rows that name their project differently (by id, or not at all for the key's default) but
// resolve to the same project are one group: a comment finds a span sent earlier in the flush.
func TestBraintrustFlushGroupsRowsByTheProjectTheyResolveTo(t *testing.T) {
	env := newTraceIngestTestEnv(t)
	flush := `{"rows":[
		{"id":"row-a","span_id":"span-a","root_span_id":"span-a","project_id":"p1","span_attributes":{"name":"a","type":"task"},"metrics":{"start":1700000000}},
		{"id":"c-a","origin":{"id":"row-a"},"comment":{"text":"on a"}},
		{"id":"row-a","_is_merge":true,"scores":{"good":1}}
	],"api_version":2}`
	resp := env.do(fasthttp.MethodPost, "/tracing/braintrust/logs3", braintrustAuth(), []byte(flush))
	require.Equal(t, fasthttp.StatusOK, resp.Response.StatusCode(), string(resp.Response.Body()))
	comments, err := env.store.ListTraceComments(context.Background(), "p1", "span-a")
	require.NoError(t, err)
	assert.Len(t, comments, 1, "the comment reaches the span sent with it")
	scores, err := env.store.ListTraceScores(context.Background(), "p1", "span-a")
	require.NoError(t, err)
	assert.Len(t, scores, 1, "the feedback reaches the span sent with it")
}

// An x-bt-parent that names an experiment Bifrost cannot place in a project is refused, rather
// than sending the spans to the key's default project.
func TestBraintrustOTLPRefusesAnUnknownExperimentParent(t *testing.T) {
	env := newTraceIngestTestEnv(t)
	headers := map[string]string{"Content-Type": "application/x-protobuf", "x-bt-parent": "experiment_id:not-a-bifrost-experiment"}
	for name, value := range braintrustAuth() {
		headers[name] = value
	}
	resp := env.do(fasthttp.MethodPost, "/tracing/braintrust/otel/v1/traces", headers, otlpTestExport(t))
	assert.Equal(t, fasthttp.StatusBadRequest, resp.Response.StatusCode(), string(resp.Response.Body()))
	spans, err := env.store.ListTraceSpans(context.Background(), "p1", otlpTestTrace)
	require.NoError(t, err)
	assert.Empty(t, spans)
}

// The dashboard redirects carry server.base_path, also when a proxy stripped it before
// forwarding the request.
func TestBraintrustRedirectsKeepTheBasePath(t *testing.T) {
	lib.SetBasePath("/bifrost")
	t.Cleanup(func() { lib.SetBasePath("") })
	env := newTraceIngestTestEnv(t)
	for _, uri := range []string{
		"/tracing/braintrust/app/bifrost/object?object_type=project_logs&object_id=p1&id=unknown",
		"/tracing/braintrust/app/bifrost/p/agent",
		"/tracing/braintrust/app/bifrost/p/agent/experiments/baseline",
	} {
		resp := env.do(fasthttp.MethodGet, uri, nil, nil)
		require.Equal(t, fasthttp.StatusFound, resp.Response.StatusCode(), uri)
		assert.Contains(t, string(resp.Response.Header.Peek("Location")), "/bifrost/workspace/tracing?project=", uri)
	}
}

// A key reads the summary only of an experiment in a project it may use.
func TestBraintrustSummaryChecksTheProject(t *testing.T) {
	env := newTraceIngestTestEnv(t)
	// The dashboard credential may use every project; an enterprise scoped key may not.
	env.handler.SetAuthenticator(scopedTraceAuthenticator{projectIDs: []string{"p1"}})
	foreign := traceingest.BraintrustObjectID("exp", "p2", "theirs")
	resp := env.do(fasthttp.MethodGet, "/tracing/braintrust/v1/experiment/"+foreign+"/summarize", braintrustAuth(), nil)
	assert.Equal(t, fasthttp.StatusForbidden, resp.Response.StatusCode(), string(resp.Response.Body()))
}

// dirtyListFailingStore is a trace store whose dirty-trace listing fails once failing is set, so
// rolling traces up fails while every other read works.
type dirtyListFailingStore struct {
	logstore.LogStore
	failing atomic.Bool
}

func (s *dirtyListFailingStore) ListDirtyTraces(ctx context.Context, limit int) ([]logstore.DirtyTrace, error) {
	if s.failing.Load() {
		return nil, errors.New("connection refused")
	}
	return s.LogStore.ListDirtyTraces(ctx, limit)
}

// The summary is built from the experiment's rolled-up traces, so a roll-up that fails fails the
// summary instead of answering from older rollups.
func TestBraintrustSummaryFailsWhenTheRollupFails(t *testing.T) {
	env := newTraceIngestTestEnv(t)
	failing := &dirtyListFailingStore{LogStore: env.store}
	service := traceingest.NewService(failing, env.config, traceingest.Config{}, logger)
	t.Cleanup(service.Close)
	handler := mustTraceIngestHandler(t, service)
	rt := router.New()
	handler.RegisterRoutes(rt)
	env.router = rt
	auth := braintrustAuth()
	registered := decodeJSON(t, env.do(fasthttp.MethodPost, "/tracing/braintrust/api/experiment/register", auth, []byte(`{"project_name":"agent","experiment_name":"rollup"}`)))
	experimentID := registered["experiment"].(map[string]any)["id"].(string)
	require.Equal(t, fasthttp.StatusOK, env.do(fasthttp.MethodGet, "/tracing/braintrust/v1/experiment/"+experimentID+"/summarize", auth, nil).Response.StatusCode())

	failing.failing.Store(true)
	resp := env.do(fasthttp.MethodGet, "/tracing/braintrust/v1/experiment/"+experimentID+"/summarize", auth, nil)
	assert.NotEqual(t, fasthttp.StatusOK, resp.Response.StatusCode(), "a summary is not served from rollups that could not be brought up to date")
}

// scopedTraceAuthenticator stands in for enterprise scoped API keys: every request acts as a
// principal limited to projectIDs.
type scopedTraceAuthenticator struct{ projectIDs []string }

func (a scopedTraceAuthenticator) AuthenticateTraceIngest(*fasthttp.RequestCtx) (*traceingest.Principal, error) {
	return &traceingest.Principal{ProjectIDs: a.projectIDs, LogContent: true}, nil
}

// A scoped principal cannot store dataset records, so a flush that carries them is refused rather
// than acknowledged for rows that were dropped. A flush of spans only is stored as before.
func TestBraintrustDatasetRowsNeedAPrincipalThatMayStoreThem(t *testing.T) {
	env := newTraceIngestTestEnv(t)
	env.handler.SetAuthenticator(scopedTraceAuthenticator{projectIDs: []string{"p1"}})
	withDataset := `{"rows":[{"id":"rec-1","dataset_id":"ds-1","input":"q","expected":"a"}],"api_version":2}`
	resp := env.do(fasthttp.MethodPost, "/tracing/braintrust/logs3", braintrustAuth(), []byte(withDataset))
	assert.Equal(t, fasthttp.StatusForbidden, resp.Response.StatusCode(), string(resp.Response.Body()))
	assert.NotContains(t, string(resp.Response.Body()), "rec-1", "a refused row is never acknowledged")
	spans := `{"rows":[{"id":"row-1","project_id":"p1","span_id":"s1","root_span_id":"s1","span_attributes":{"name":"task","type":"task"},"metrics":{"start":1700000000,"end":1700000001}}],"api_version":2}`
	resp = env.do(fasthttp.MethodPost, "/tracing/braintrust/logs3", braintrustAuth(), []byte(spans))
	assert.Equal(t, fasthttp.StatusOK, resp.Response.StatusCode(), string(resp.Response.Body()))
}

// BenchmarkBraintrustLogs3 measures one acknowledged logs3 flush through the router: a task row and
// a model-call row of a new trace, as the SDK sends them.
func BenchmarkBraintrustLogs3(b *testing.B) {
	env := newTraceIngestTestEnv(b)
	auth := braintrustAuth()
	b.ReportAllocs()
	i := 0
	for b.Loop() {
		i++
		id := strconv.Itoa(i)
		body := `{"rows":[
			{"id":"row-root-` + id + `","span_id":"root-` + id + `","root_span_id":"root-` + id + `","project_id":"p1","span_attributes":{"name":"agent","type":"task"},
			 "input":{"question":"capital of France?"},"output":{"answer":"Paris"},"metrics":{"start":1700000000,"end":1700000002},"tags":["demo"],"scores":{"correct":1}},
			{"id":"row-llm-` + id + `","span_id":"llm-` + id + `","root_span_id":"root-` + id + `","span_parents":["root-` + id + `"],"project_id":"p1","span_attributes":{"name":"Chat Completion","type":"llm"},
			 "input":[{"role":"user","content":"capital of France?"}],"output":[{"message":{"role":"assistant","content":"Paris"}}],
			 "metadata":{"model":"gpt-4o"},"metrics":{"start":1700000000.5,"end":1700000001.5,"prompt_tokens":12,"completion_tokens":5,"tokens":17}}
		],"api_version":2}`
		resp := env.do(fasthttp.MethodPost, "/tracing/braintrust/logs3", auth, []byte(body))
		if resp.Response.StatusCode() != fasthttp.StatusOK {
			b.Fatal(string(resp.Response.Body()))
		}
	}
}
