package bedrock

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestToBedrockBatchJobRetrieveResponse_SurfacesFailureMessage verifies the
// AWS job failure reason carried in the normalized Errors field is mapped back
// to Bedrock's native message field, so callers can see why a job failed
// without dropping to the AWS CLI.
func TestToBedrockBatchJobRetrieveResponse_SurfacesFailureMessage(t *testing.T) {
	const failure = "Batch job arn:... contains less records (1) than the required minimum of: 100"

	resp := &schemas.BifrostBatchRetrieveResponse{
		ID:     "arn:aws:bedrock:us-east-1:123:model-invocation-job/abc",
		Status: schemas.BatchStatusFailed,
		Errors: &schemas.BatchErrors{
			Object: "list",
			Data:   []schemas.BatchError{{Message: failure}},
		},
	}

	out := ToBedrockBatchJobRetrieveResponse(resp)
	assert.Equal(t, "Failed", out.Status)
	assert.Equal(t, failure, out.Message)
}

// TestToBedrockBatchJobRetrieveResponse_NoErrors confirms the message stays
// empty when there is no failure reason.
func TestToBedrockBatchJobRetrieveResponse_NoErrors(t *testing.T) {
	resp := &schemas.BifrostBatchRetrieveResponse{
		ID:     "arn:aws:bedrock:us-east-1:123:model-invocation-job/abc",
		Status: schemas.BatchStatusCompleted,
	}

	out := ToBedrockBatchJobRetrieveResponse(resp)
	assert.Empty(t, out.Message)
}

// TestResolveBedrockBatchModelID verifies the batch modelId carries the full
// inference profile ARN when one is configured, since CreateModelInvocationJob
// rejects a bare application inference profile ID.
func TestResolveBedrockBatchModelID(t *testing.T) {
	keyARN := "arn:aws:bedrock:us-east-1:123456789012:application-inference-profile"
	aliasARN := "arn:aws:bedrock:us-east-1:210987654321:application-inference-profile"
	withARN := schemas.Key{BedrockKeyConfig: &schemas.BedrockKeyConfig{ARN: schemas.NewSecretVar(keyARN)}}
	noARN := schemas.Key{BedrockKeyConfig: &schemas.BedrockKeyConfig{}}

	aliasCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	aliasCtx.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{
		Key: "batch-model",
		Config: &schemas.AliasConfig{
			ModelID:         "abc123profile",
			BedrockAliasCfg: &schemas.BedrockAliasCfg{InferenceProfileARN: schemas.NewSecretVar(aliasARN)},
		},
	})

	tests := []struct {
		name  string
		ctx   *schemas.BifrostContext
		key   schemas.Key
		model string
		want  string
	}{
		{"key ARN joined to bare profile ID", nil, withARN, "abc123profile", keyARN + "/abc123profile"},
		{"alias ARN overrides key ARN", aliasCtx, withARN, "abc123profile", aliasARN + "/abc123profile"},
		{"region prefix stripped before joining", nil, withARN, "us-east-1/abc123profile", keyARN + "/abc123profile"},
		{"full ARN passed through unchanged", nil, withARN, keyARN + "/abc123profile", keyARN + "/abc123profile"},
		{"no ARN configured leaves model unchanged", nil, noARN, "anthropic.claude-haiku-4-5-20251001-v1:0", "anthropic.claude-haiku-4-5-20251001-v1:0"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := resolveBedrockBatchModelID(tc.ctx, tc.key, &tc.model)
			assert.Equal(t, tc.want, *got)
			if tc.want == tc.model {
				assert.Same(t, &tc.model, got, "an unchanged model must be the caller's pointer, not a copy")
			}
		})
	}
}

// TestToBifrostBatchStatus verifies every Bedrock job status maps to the
// OpenAI-compatible batch status. A PartiallyCompleted job has output for the
// records it ran, so it is a completed batch whose unfinished records count as
// failed, not a failed batch.
func TestToBifrostBatchStatus(t *testing.T) {
	cases := map[string]schemas.BatchStatus{
		"Submitted":          schemas.BatchStatusValidating,
		"Validating":         schemas.BatchStatusValidating,
		"Scheduled":          schemas.BatchStatusValidating,
		"InProgress":         schemas.BatchStatusInProgress,
		"Completed":          schemas.BatchStatusCompleted,
		"PartiallyCompleted": schemas.BatchStatusCompleted,
		"Failed":             schemas.BatchStatusFailed,
		"Stopping":           schemas.BatchStatusCancelling,
		"Stopped":            schemas.BatchStatusCancelled,
		"Expired":            schemas.BatchStatusExpired,
	}
	for bedrockStatus, want := range cases {
		t.Run(bedrockStatus, func(t *testing.T) {
			assert.Equal(t, want, ToBifrostBatchStatus(bedrockStatus))
		})
	}
}

// TestToBifrostBatchRequestCounts verifies the request counts read from a
// job's manifest. A PartiallyCompleted job never runs the records it did not
// reach, so they count as failed and completed plus failed equals the total.
// Other jobs count only the records that errored as failed.
func TestToBifrostBatchRequestCounts(t *testing.T) {
	tests := []struct {
		name     string
		status   string
		manifest BedrockBatchManifest
		want     schemas.BatchRequestCounts
	}{
		{
			name:     "partially completed counts unreached records as failed",
			status:   "PartiallyCompleted",
			manifest: BedrockBatchManifest{TotalRecordCount: 1000, ProcessedRecordCount: 700, ErrorRecordCount: 20},
			want:     schemas.BatchRequestCounts{Total: 1000, Completed: 680, Failed: 320},
		},
		{
			name:     "partially completed with no errors",
			status:   "PartiallyCompleted",
			manifest: BedrockBatchManifest{TotalRecordCount: 500, ProcessedRecordCount: 400},
			want:     schemas.BatchRequestCounts{Total: 500, Completed: 400, Failed: 100},
		},
		{
			name:     "completed counts errored records as failed",
			status:   "Completed",
			manifest: BedrockBatchManifest{TotalRecordCount: 1000, ProcessedRecordCount: 1000, ErrorRecordCount: 5},
			want:     schemas.BatchRequestCounts{Total: 1000, Completed: 995, Failed: 5},
		},
		{
			name:     "in progress does not count pending records as failed",
			status:   "InProgress",
			manifest: BedrockBatchManifest{TotalRecordCount: 1000, ProcessedRecordCount: 300, ErrorRecordCount: 2},
			want:     schemas.BatchRequestCounts{Total: 1000, Completed: 298, Failed: 2},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			manifest := tt.manifest
			assert.Equal(t, tt.want, toBifrostBatchRequestCounts(tt.status, &manifest))
		})
	}
}

// TestBatchRetrievePartiallyCompletedJob verifies BatchRetrieve end to end for
// a job that ended PartiallyCompleted: the job is reported as completed and the
// request counts read from its output manifest count the records it never
// reached as failed.
func TestBatchRetrievePartiallyCompletedJob(t *testing.T) {
	const jobARN = "arn:aws:bedrock:us-east-1:123456789012:model-invocation-job/partial"
	var manifestReads atomic.Int64
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasPrefix(r.URL.Path, "/model-invocation-job/"):
			_, _ = w.Write([]byte(`{"jobArn":"` + jobARN + `","status":"PartiallyCompleted",` +
				`"outputDataConfig":{"s3OutputDataConfig":{"s3Uri":"s3://job-output/out/"}}}`))
		case strings.HasSuffix(r.URL.Path, "/out/manifest.json.out"):
			manifestReads.Add(1)
			_, _ = w.Write([]byte(`{"totalRecordCount":1000,"processedRecordCount":700,"errorRecordCount":20}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(ts.Close)
	provider := newTestProviderWithServer(t, ts)

	resp, bifrostErr := provider.BatchRetrieve(testBedrockCtx(), []schemas.Key{s3KeyWithBatchConfig(t, "open", "AKIAOPEN", "")}, &schemas.BifrostBatchRetrieveRequest{
		Provider: schemas.Bedrock,
		BatchID:  jobARN,
	})
	require.Nil(t, bifrostErr, "%+v", bifrostErr)
	require.NotNil(t, resp)
	require.EqualValues(t, 1, manifestReads.Load(), "the job's manifest was never read")

	assert.Equal(t, schemas.BatchStatusCompleted, resp.Status)
	assert.Equal(t, schemas.BatchRequestCounts{Total: 1000, Completed: 680, Failed: 320}, resp.RequestCounts)
}

// TestBatchCreateSendsInferenceProfileARNAsModelID verifies BatchCreate posts the
// full application inference profile ARN as modelId when the key or the
// resolved alias configures one. CreateModelInvocationJob rejects the bare
// profile ID that the runtime path joins into its URL.
func TestBatchCreateSendsInferenceProfileARNAsModelID(t *testing.T) {
	const (
		keyARN   = "arn:aws:bedrock:us-east-1:123456789012:application-inference-profile"
		aliasARN = "arn:aws:bedrock:us-east-1:210987654321:application-inference-profile"
		jobARN   = "arn:aws:bedrock:us-east-1:123456789012:model-invocation-job/profile"
	)
	aliasCtx := func() *schemas.BifrostContext {
		ctx := testBedrockCtx()
		ctx.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{
			Key: "batch-model",
			Config: &schemas.AliasConfig{
				ModelID:         "abc123profile",
				BedrockAliasCfg: &schemas.BedrockAliasCfg{InferenceProfileARN: schemas.NewSecretVar(aliasARN)},
			},
		})
		return ctx
	}
	tests := []struct {
		name   string
		ctx    func() *schemas.BifrostContext
		keyARN string
		model  string
		want   string
	}{
		{"key ARN joined to bare profile ID", testBedrockCtx, keyARN, "abc123profile", keyARN + "/abc123profile"},
		{"alias ARN joined to bare profile ID", aliasCtx, "", "abc123profile", aliasARN + "/abc123profile"},
		{"region prefix stripped before joining", testBedrockCtx, keyARN, "us-east-1/abc123profile", keyARN + "/abc123profile"},
		{"no ARN leaves the model as sent", testBedrockCtx, "", "anthropic.claude-haiku-4-5-20251001-v1:0", "anthropic.claude-haiku-4-5-20251001-v1:0"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var posted atomic.Value
			ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/model-invocation-job":
					var body struct {
						ModelID string `json:"modelId"`
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					posted.Store(body.ModelID)
					_, _ = w.Write([]byte(`{"jobArn":"` + jobARN + `"}`))
				case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/model-invocation-job/"):
					_, _ = w.Write([]byte(`{"jobArn":"` + jobARN + `","status":"Submitted"}`))
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(ts.Close)
			provider := newTestProviderWithServer(t, ts)

			key := s3KeyWithBatchConfig(t, "profile", "AKIAPROFILE", "")
			if tc.keyARN != "" {
				key.BedrockKeyConfig.ARN = schemas.NewSecretVar(tc.keyARN)
			}
			model := tc.model
			resp, bifrostErr := provider.BatchCreate(tc.ctx(), key, &schemas.BifrostBatchCreateRequest{
				Provider:    schemas.Bedrock,
				Model:       &model,
				InputFileID: "s3://batch-input/in.jsonl",
				ExtraParams: map[string]any{"output_s3_uri": "s3://batch-output/out/"},
			})
			require.Nil(t, bifrostErr, "%+v", bifrostErr)
			require.NotNil(t, resp)
			assert.Equal(t, jobARN, resp.ID)
			assert.Equal(t, tc.want, posted.Load())
		})
	}
}

// BenchmarkBatchCreateModelID measures the BatchCreate request build and marshal
// for each way the modelId can be resolved.
func BenchmarkBatchCreateModelID(b *testing.B) {
	const (
		keyARN   = "arn:aws:bedrock:us-east-1:123456789012:application-inference-profile"
		aliasARN = "arn:aws:bedrock:us-east-1:210987654321:application-inference-profile"
	)
	withARN := schemas.Key{BedrockKeyConfig: &schemas.BedrockKeyConfig{ARN: schemas.NewSecretVar(keyARN)}}
	noARN := schemas.Key{BedrockKeyConfig: &schemas.BedrockKeyConfig{}}
	aliasCtx := testBedrockCtx()
	aliasCtx.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{
		Key: "batch-model",
		Config: &schemas.AliasConfig{
			ModelID:         "abc123profile",
			BedrockAliasCfg: &schemas.BedrockAliasCfg{InferenceProfileARN: schemas.NewSecretVar(aliasARN)},
		},
	})
	cases := []struct {
		name  string
		ctx   *schemas.BifrostContext
		key   schemas.Key
		model string
	}{
		{"no ARN, bare model", testBedrockCtx(), noARN, "anthropic.claude-haiku-4-5-20251001-v1:0"},
		{"no ARN, region prefix", testBedrockCtx(), noARN, "us-east-1/anthropic.claude-haiku-4-5-20251001-v1:0"},
		{"key ARN", testBedrockCtx(), withARN, "abc123profile"},
		{"key ARN, region prefix", testBedrockCtx(), withARN, "us-east-1/abc123profile"},
		{"alias ARN", aliasCtx, withARN, "abc123profile"},
		{"full ARN passthrough", testBedrockCtx(), withARN, keyARN + "/abc123profile"},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			model := tc.model
			b.ReportAllocs()
			for b.Loop() {
				req := &BedrockBatchJobRequest{
					JobName: "bifrost-batch",
					ModelID: resolveBedrockBatchModelID(tc.ctx, tc.key, &model),
					RoleArn: "arn:aws:iam::123456789012:role/batch",
					InputDataConfig: BedrockInputDataConfig{S3InputDataConfig: BedrockS3InputDataConfig{
						S3Uri: "s3://batch-input/in.jsonl", S3InputFormat: "JSONL",
					}},
					OutputDataConfig: BedrockOutputDataConfig{S3OutputDataConfig: BedrockS3OutputDataConfig{
						S3Uri: "s3://batch-output/out/",
					}},
				}
				if _, err := providerUtils.MarshalSorted(req); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// TestFetchBatchManifestReadsJobFolder verifies that the manifest is read from the folder
// Bedrock names after the job ID, whatever the shape of the job's output URI.
func TestFetchBatchManifestReadsJobFolder(t *testing.T) {
	for outputURI, wantKey := range map[string]string{
		"s3://job-output/team/out/": "team/out/job1/manifest.json.out",
		"s3://job-output/team/out":  "team/out/job1/manifest.json.out",
		"s3://job-output/":          "job1/manifest.json.out",
	} {
		t.Run(outputURI, func(t *testing.T) {
			var gotPath atomic.Value
			ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotPath.Store(r.URL.Path)
				_, _ = w.Write([]byte(`{"totalRecordCount":100,"processedRecordCount":100}`))
			}))
			t.Cleanup(ts.Close)
			provider := newTestProviderWithServer(t, ts)

			manifest := provider.fetchBatchManifest(testBedrockCtx(), s3KeyWithBatchConfig(t, "open", "AKIAOPEN", ""), "us-east-1",
				outputURI, "arn:aws:bedrock:us-east-1:123456789012:model-invocation-job/job1")

			require.NotNil(t, manifest)
			assert.Equal(t, 100, manifest.TotalRecordCount)
			assert.Equal(t, "/"+wantKey, gotPath.Load())
		})
	}
}
