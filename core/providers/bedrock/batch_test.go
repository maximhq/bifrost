package bedrock

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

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
		case strings.HasSuffix(r.URL.Path, "/out/partial/manifest.json.out"):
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
