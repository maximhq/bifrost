package bedrock

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/network/proxytest"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	schemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestConvertBedrockRequestsToJSONL_NoModelIDInModelInput guards against
// regressing the Bedrock batch bug where modelId was injected into each
// record's modelInput. Bedrock requires each JSONL line to be strictly
// {recordId, modelInput} with modelId only at the job level, otherwise it
// rejects records with "modelId: Extra inputs are not permitted".
func TestConvertBedrockRequestsToJSONL_NoModelIDInModelInput(t *testing.T) {
	modelID := "us.anthropic.claude-opus-4-6-v1"
	requests := []schemas.BatchRequestItem{
		{
			CustomID: "item-00043",
			Body: map[string]interface{}{
				"anthropic_version": "bedrock-2023-05-31",
				"max_tokens":        16,
				"messages": []map[string]interface{}{
					{"role": "user", "content": "Reply with the number 43."},
				},
				"model": modelID, // should be stripped, not leaked into modelInput
			},
		},
		{
			CustomID: "item-00044",
			Params: map[string]interface{}{
				"max_tokens": 8,
				"model":      modelID,
			},
		},
	}

	data, err := ConvertBedrockRequestsToJSONL(requests, &modelID)
	require.NoError(t, err)

	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	require.Len(t, lines, 2)

	for i, line := range lines {
		var record struct {
			RecordID   string                 `json:"recordId"`
			ModelInput map[string]interface{} `json:"modelInput"`
		}
		require.NoError(t, json.Unmarshal([]byte(line), &record), "line %d should be valid JSON", i)

		assert.NotEmpty(t, record.RecordID, "recordId should be set")

		// The core regression assertions: neither modelId nor model may appear
		// inside modelInput.
		_, hasModelID := record.ModelInput["modelId"]
		assert.False(t, hasModelID, "modelInput must not contain modelId (line %d)", i)
		_, hasModel := record.ModelInput["model"]
		assert.False(t, hasModel, "modelInput must not contain model (line %d)", i)
	}

	// First record's body should be carried through verbatim (minus model).
	var first struct {
		ModelInput map[string]interface{} `json:"modelInput"`
	}
	require.NoError(t, json.Unmarshal([]byte(lines[0]), &first))
	assert.Equal(t, "bedrock-2023-05-31", first.ModelInput["anthropic_version"])
	assert.Contains(t, first.ModelInput, "messages")
}

// TestConvertBedrockRequestsToJSONL_RequiresModelID confirms the job-level
// model is still mandatory.
func TestConvertBedrockRequestsToJSONL_RequiresModelID(t *testing.T) {
	requests := []schemas.BatchRequestItem{{CustomID: "item-1", Body: map[string]interface{}{"max_tokens": 16}}}

	_, err := ConvertBedrockRequestsToJSONL(requests, nil)
	assert.Error(t, err)

	empty := ""
	_, err = ConvertBedrockRequestsToJSONL(requests, &empty)
	assert.Error(t, err)
}

// TestValidateS3Bucket_RejectsHostInjection pins the fix for caller-supplied s3://
// file IDs choosing the request host: the bucket is the leading label of
// "https://{bucket}.{s3host}/", so "s3://evil.example#/x" reached evil.example.
func TestValidateS3Bucket_RejectsHostInjection(t *testing.T) {
	valid := []string{
		"test-ai-dev",
		"my.bucket.name",
		"abc",
		strings.Repeat("a", 63),
	}
	for _, bucket := range valid {
		assert.Nil(t, validateS3Bucket(bucket), "bucket %q should be accepted", bucket)
	}

	invalid := []string{
		"", "ab", strings.Repeat("a", 64),
		"evil.example#",   // truncates the authority, picks the host
		"127.0.0.1:8080#", // the live-verified SSRF payload
		"bucket/../other", // path delimiter
		"bucket?x", "bucket@evil", "bucket:1", "bucket\\x",
		"Bucket", "-bucket", "bucket-",
		"bucket name", "bucket\nname",
	}
	for _, bucket := range invalid {
		err := validateS3Bucket(bucket)
		require.NotNil(t, err, "bucket %q should be rejected", bucket)
		require.NotNil(t, err.StatusCode)
		assert.Equal(t, 400, *err.StatusCode, "bucket %q should be a 400", bucket)
	}
}

// TestParseS3URIBucketFeedsValidator walks the caller-controlled shapes through
// parseS3URI the way the file routes do, so a parser change cannot silently
// reintroduce a host-bearing bucket.
func TestParseS3URIBucketFeedsValidator(t *testing.T) {
	for _, uri := range []string{
		"s3://127.0.0.1:8080#/x",
		"s3://evil.example#/x",
		"s3://evil.example#",
	} {
		bucket, _ := parseS3URI(uri)
		assert.NotNil(t, validateS3Bucket(bucket), "uri %q yielded accepted bucket %q", uri, bucket)
	}

	bucket, key := parseS3URI("s3://test-ai-dev/path/to/file.jsonl")
	assert.Equal(t, "test-ai-dev", bucket)
	assert.Equal(t, "path/to/file.jsonl", key)
	assert.Nil(t, validateS3Bucket(bucket))
}

// regionTaggingTransport redirects every request to the test server, recording the host the
// provider built (which carries the key's region) so the handler can answer per region.
type regionTaggingTransport struct {
	target    *url.URL
	transport http.RoundTripper
}

func (r *regionTaggingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	cloned := req.Clone(req.Context())
	cloned.Header.Set("X-Test-Original-Host", req.URL.Host)
	cloned.URL.Scheme = r.target.Scheme
	cloned.URL.Host = r.target.Host
	cloned.Host = r.target.Host
	return r.transport.RoundTrip(cloned)
}

// newRegionalS3Provider serves the S3 bucket from bucketRegion: a key signed for that region
// gets 404 (the object does not exist), a key for any other region gets S3's 301 redirect
// with x-amz-bucket-region, as AWS answers when the regional endpoint is the wrong one.
func newRegionalS3Provider(t *testing.T, bucketRegion string) *BedrockProvider {
	t.Helper()
	return newRegionalS3ProviderAnswering(t, bucketRegion, http.StatusMovedPermanently)
}

// newRegionalS3ProviderAnswering is newRegionalS3Provider with the status S3 sends a key in another
// region: 301 for older regions, 400 for a bucket in a region launched after March 2019.
func newRegionalS3ProviderAnswering(t *testing.T, bucketRegion string, wrongRegionStatus int) *BedrockProvider {
	t.Helper()
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("X-Test-Original-Host"), ".s3."+bucketRegion+".") {
			w.Header().Set("x-amz-bucket-region", bucketRegion)
			w.WriteHeader(wrongRegionStatus)
			if r.Method != http.MethodHead {
				body := `<Error><Code>PermanentRedirect</Code><Message>The bucket you are attempting to access must be addressed using the specified endpoint.</Message></Error>`
				if wrongRegionStatus == http.StatusBadRequest {
					body = `<Error><Code>AuthorizationHeaderMalformed</Code><Message>The authorization header is malformed; the region is wrong.</Message></Error>`
				}
				_, _ = w.Write([]byte(body))
			}
			return
		}
		// S3 names the bucket's region on its own answers too; a matching region is the real answer.
		w.Header().Set("x-amz-bucket-region", bucketRegion)
		w.WriteHeader(http.StatusNotFound)
		if r.Method != http.MethodHead {
			_, _ = w.Write([]byte(`<Error><Code>NoSuchKey</Code><Message>The specified key does not exist.</Message></Error>`))
		}
	}))
	t.Cleanup(ts.Close)
	provider := newTestProviderWithServer(t, ts)
	target, err := url.Parse(ts.URL)
	require.NoError(t, err)
	provider.client = &http.Client{Transport: &regionTaggingTransport{target: target, transport: ts.Client().Transport}, Timeout: 5 * time.Second}
	return provider
}

func s3TestKey(region string) schemas.Key {
	return schemas.Key{
		Name: "key-" + region,
		BedrockKeyConfig: &schemas.BedrockKeyConfig{
			AccessKey: *schemas.NewSecretVar("AKIATESTKEY"),
			SecretKey: *schemas.NewSecretVar("test-secret"),
			Region:    schemas.NewSecretVar(region),
		},
	}
}

// s3FileOp runs one of the S3-backed file operations against fileID with keys.
func s3FileOp(t *testing.T, provider *BedrockProvider, op string, keys []schemas.Key, fileID string) *schemas.BifrostError {
	t.Helper()
	ctx := testBedrockCtx()
	var bifrostErr *schemas.BifrostError
	switch op {
	case "retrieve":
		_, bifrostErr = provider.FileRetrieve(ctx, keys, &schemas.BifrostFileRetrieveRequest{Provider: schemas.Bedrock, FileID: fileID})
	case "delete":
		_, bifrostErr = provider.FileDelete(ctx, keys, &schemas.BifrostFileDeleteRequest{Provider: schemas.Bedrock, FileID: fileID})
	case "content":
		_, bifrostErr = provider.FileContent(ctx, keys, &schemas.BifrostFileContentRequest{Provider: schemas.Bedrock, FileID: fileID})
	default:
		t.Fatalf("unknown op %q", op)
	}
	return bifrostErr
}

// TestS3FileOpsKeepTheBucketRegionAnswer guards the multi-key loop of the S3 file operations.
// File operations try every key, so a provider with a key in the bucket's region and a key in
// another region gets S3's real answer (404 here) from the first and a wrong-region 301 from the
// second. The loop kept the last error, so the caller saw "status 301" instead of the 404, and a
// 3xx is not a status a client can act on. Seen in the provider harness as
// "bedrock file retrieve: valid bucket, missing object reaches AWS" returning 301.
func TestS3FileOpsKeepTheBucketRegionAnswer(t *testing.T) {
	const fileID = "s3://bifrost-harness-bucket/no-such-object"
	for _, op := range []string{"retrieve", "delete", "content"} {
		t.Run(op+"/bucket region key first", func(t *testing.T) {
			provider := newRegionalS3Provider(t, "us-east-1")
			bifrostErr := s3FileOp(t, provider, op, []schemas.Key{s3TestKey("us-east-1"), s3TestKey("us-west-2")}, fileID)
			require.NotNil(t, bifrostErr)
			require.NotNil(t, bifrostErr.StatusCode, "no status on %+v", bifrostErr.Error)
			assert.Equal(t, http.StatusNotFound, *bifrostErr.StatusCode, "the wrong-region key's 301 replaced the bucket region's answer: %+v", bifrostErr.Error)
		})
		t.Run(op+"/bucket region key last", func(t *testing.T) {
			provider := newRegionalS3Provider(t, "us-east-1")
			bifrostErr := s3FileOp(t, provider, op, []schemas.Key{s3TestKey("us-west-2"), s3TestKey("us-east-1")}, fileID)
			require.NotNil(t, bifrostErr)
			require.NotNil(t, bifrostErr.StatusCode, "no status on %+v", bifrostErr.Error)
			assert.Equal(t, http.StatusNotFound, *bifrostErr.StatusCode)
		})
		// A bucket in a region launched after March 2019 answers a wrong-region request with 400, not a
		// redirect. That 400 is still the wrong key's answer, recognized by x-amz-bucket-region, and must
		// not replace the bucket region's 404.
		t.Run(op+"/new-region bucket answers other keys with 400", func(t *testing.T) {
			provider := newRegionalS3ProviderAnswering(t, "ap-southeast-5", http.StatusBadRequest)
			bifrostErr := s3FileOp(t, provider, op, []schemas.Key{s3TestKey("ap-southeast-5"), s3TestKey("us-east-1")}, fileID)
			require.NotNil(t, bifrostErr)
			require.NotNil(t, bifrostErr.StatusCode, "no status on %+v", bifrostErr.Error)
			assert.Equal(t, http.StatusNotFound, *bifrostErr.StatusCode, "the wrong-region key's 400 replaced the bucket region's answer: %+v", bifrostErr.Error)
		})
		t.Run(op+"/no key in the bucket region", func(t *testing.T) {
			provider := newRegionalS3Provider(t, "eu-west-1")
			bifrostErr := s3FileOp(t, provider, op, []schemas.Key{s3TestKey("us-east-1"), s3TestKey("us-west-2")}, fileID)
			require.NotNil(t, bifrostErr)
			require.NotNil(t, bifrostErr.StatusCode, "no status on %+v", bifrostErr.Error)
			assert.Equal(t, http.StatusBadRequest, *bifrostErr.StatusCode, "a 3xx must not reach the caller as the status")
			require.NotNil(t, bifrostErr.Error)
			assert.Contains(t, bifrostErr.Error.Message, "eu-west-1", "the error should name the bucket's region so the operator can add a key there")
		})
	}
}

// A key that lists buckets in batch_s3_config serves file and batch operations for
// those buckets only, and within a bucket's prefix when one is set. A key that
// lists none keeps accepting whichever bucket the request names.
func TestKeysAllowingS3Object(t *testing.T) {
	open := schemas.Key{ID: "open", BedrockKeyConfig: &schemas.BedrockKeyConfig{}}
	noConfig := schemas.Key{ID: "no-config"}
	listed := schemas.Key{ID: "listed", BedrockKeyConfig: &schemas.BedrockKeyConfig{BatchS3Config: &schemas.BatchS3Config{Buckets: []schemas.S3BucketConfig{
		{BucketName: "team-batch", Prefix: "jobs/"},
		{BucketName: "team-files"},
	}}}}

	tests := []struct {
		name      string
		keys      []schemas.Key
		bucket    string
		objectKey string
		wantIDs   []string
	}{
		{name: "a key with no list accepts any bucket", keys: []schemas.Key{open, noConfig}, bucket: "anything", objectKey: "a/b", wantIDs: []string{"open", "no-config"}},
		{name: "a listed bucket is accepted", keys: []schemas.Key{listed}, bucket: "team-files", objectKey: "a/b.jsonl", wantIDs: []string{"listed"}},
		{name: "an unlisted bucket is refused", keys: []schemas.Key{listed}, bucket: "someone-elses", objectKey: "a/b.jsonl"},
		{name: "the bucket name must match exactly", keys: []schemas.Key{listed}, bucket: "team-files-private", objectKey: "a"},
		{name: "inside the configured prefix is accepted", keys: []schemas.Key{listed}, bucket: "team-batch", objectKey: "jobs/input.jsonl", wantIDs: []string{"listed"}},
		{name: "the prefix itself is accepted", keys: []schemas.Key{listed}, bucket: "team-batch", objectKey: "jobs/", wantIDs: []string{"listed"}},
		{name: "outside the configured prefix is refused", keys: []schemas.Key{listed}, bucket: "team-batch", objectKey: "secrets/key.pem"},
		{name: "a sibling of the prefix is refused", keys: []schemas.Key{listed}, bucket: "team-batch", objectKey: "jobs-archive/x"},
		{name: "path traversal out of the prefix is refused", keys: []schemas.Key{listed}, bucket: "team-batch", objectKey: "jobs/../secrets/key.pem"},
		{name: "the bucket root is refused when a prefix is set", keys: []schemas.Key{listed}, bucket: "team-batch", objectKey: ""},
		{name: "only the keys that list the bucket are used", keys: []schemas.Key{listed, open}, bucket: "someone-elses", objectKey: "a", wantIDs: []string{"open"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, bifrostErr := keysAllowingS3Object(tt.keys, tt.bucket, tt.objectKey, false)
			if len(tt.wantIDs) == 0 {
				if bifrostErr == nil {
					t.Fatalf("expected a refusal, got keys %v", got)
				}
				if bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != 403 {
					t.Fatalf("expected status 403, got %v", bifrostErr.StatusCode)
				}
				return
			}
			if bifrostErr != nil {
				t.Fatalf("unexpected refusal: %v", bifrostErr.Error.Message)
			}
			ids := make([]string, 0, len(got))
			for _, k := range got {
				ids = append(ids, k.ID)
			}
			if strings.Join(ids, ",") != strings.Join(tt.wantIDs, ",") {
				t.Fatalf("keys = %v, want %v", ids, tt.wantIDs)
			}
		})
	}
}

// File and batch operations refuse a location outside the key's bucket list
// before any request is signed or sent.
func TestBedrockFileOperationsFollowTheKeyBucketList(t *testing.T) {
	provider := &BedrockProvider{}
	ctx := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)
	key := schemas.Key{ID: "listed", BedrockKeyConfig: &schemas.BedrockKeyConfig{
		BatchS3Config: &schemas.BatchS3Config{Buckets: []schemas.S3BucketConfig{{BucketName: "team-files", Prefix: "uploads/"}}},
	}}
	keys := []schemas.Key{key}
	requireForbidden := func(t *testing.T, bifrostErr *schemas.BifrostError) {
		t.Helper()
		require.NotNil(t, bifrostErr)
		require.NotNil(t, bifrostErr.StatusCode, "error: %+v", bifrostErr.Error)
		assert.Equal(t, http.StatusForbidden, *bifrostErr.StatusCode)
	}

	t.Run("retrieve", func(t *testing.T) {
		_, bifrostErr := provider.FileRetrieve(ctx, keys, &schemas.BifrostFileRetrieveRequest{Provider: schemas.Bedrock, FileID: "s3://other-bucket/uploads/a.jsonl"})
		requireForbidden(t, bifrostErr)
	})
	t.Run("content outside the prefix", func(t *testing.T) {
		_, bifrostErr := provider.FileContent(ctx, keys, &schemas.BifrostFileContentRequest{Provider: schemas.Bedrock, FileID: "s3://team-files/private/a.jsonl"})
		requireForbidden(t, bifrostErr)
	})
	t.Run("delete", func(t *testing.T) {
		_, bifrostErr := provider.FileDelete(ctx, keys, &schemas.BifrostFileDeleteRequest{Provider: schemas.Bedrock, FileID: "s3://other-bucket/uploads/a.jsonl"})
		requireForbidden(t, bifrostErr)
	})
	t.Run("list", func(t *testing.T) {
		_, bifrostErr := provider.FileList(ctx, keys, &schemas.BifrostFileListRequest{
			Provider:      schemas.Bedrock,
			StorageConfig: &schemas.FileStorageConfig{S3: &schemas.S3StorageConfig{Bucket: "other-bucket"}},
		})
		requireForbidden(t, bifrostErr)
	})
	t.Run("upload", func(t *testing.T) {
		_, bifrostErr := provider.FileUpload(ctx, key, &schemas.BifrostFileUploadRequest{
			Provider: schemas.Bedrock, Filename: "a.jsonl", File: []byte("{}"),
			StorageConfig: &schemas.FileStorageConfig{S3: &schemas.S3StorageConfig{Bucket: "other-bucket", Prefix: "uploads/"}},
		})
		requireForbidden(t, bifrostErr)
	})
}

// Batch locations follow the key's bucket list the way file operations do: the output
// folder in either spelling, the input Bifrost generates for an inline batch, and the
// manifest it reads back for a job's counts.
func TestBedrockBatchLocationsFollowTheKeyBucketList(t *testing.T) {
	listed := s3TestKey("us-east-1")
	listed.ID = "listed"
	listed.BedrockKeyConfig.BatchS3Config = &schemas.BatchS3Config{Buckets: []schemas.S3BucketConfig{
		{BucketName: "team-batch", Prefix: "jobs/"},
		{BucketName: "team-files"},
	}}
	open := s3TestKey("us-east-1")
	open.ID = "open"

	t.Run("an output folder is accepted with or without its trailing slash", func(t *testing.T) {
		for _, folder := range []string{"jobs", "jobs/", "jobs/out", "jobs/out/"} {
			_, bifrostErr := keysAllowingS3Folder([]schemas.Key{listed}, "team-batch", folder, false)
			assert.Nil(t, bifrostErr, "folder %q is inside the listed prefix", folder)
		}
		for _, folder := range []string{"jobs-archive", "jobsx/", "secrets/", ""} {
			_, bifrostErr := keysAllowingS3Folder([]schemas.Key{listed}, "team-batch", folder, false)
			require.NotNil(t, bifrostErr, "folder %q is outside the listed prefix", folder)
			assert.Equal(t, http.StatusForbidden, *bifrostErr.StatusCode)
		}
	})

	t.Run("generated inline input stays inside the prefix that covers the output", func(t *testing.T) {
		for _, output := range []string{"s3://team-batch/jobs/out/", "s3://team-batch/jobs/", "s3://team-batch/jobs"} {
			bucket, objectKey := batchInputS3Location(listed, output, "nightly")
			assert.Equal(t, "team-batch", bucket)
			assert.True(t, strings.HasPrefix(objectKey, "jobs/bifrost-batch-input/nightly-"), "output %q put the input at %q", output, objectKey)
			assert.True(t, keyAllowsS3Object(listed, bucket, objectKey, false), "the key must be allowed to write its own input at %q", objectKey)
		}
		// A listed bucket with no prefix, and a key with no list, keep the bucket-level folder.
		_, objectKey := batchInputS3Location(listed, "s3://team-files/out/", "nightly")
		assert.True(t, strings.HasPrefix(objectKey, "bifrost-batch-input/nightly-"), "got %q", objectKey)
		_, objectKey = batchInputS3Location(open, "s3://anything/out/", "nightly")
		assert.True(t, strings.HasPrefix(objectKey, "bifrost-batch-input/nightly-"), "got %q", objectKey)
	})

	t.Run("the manifest is read only from a location the key lists", func(t *testing.T) {
		var hits atomic.Int64
		ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusNotFound)
		}))
		t.Cleanup(ts.Close)
		provider := newTestProviderWithServer(t, ts)
		target, err := url.Parse(ts.URL)
		require.NoError(t, err)
		provider.client = &http.Client{Transport: &regionTaggingTransport{target: target, transport: ts.Client().Transport}, Timeout: 5 * time.Second}

		assert.Nil(t, provider.fetchBatchManifest(testBedrockCtx(), listed, "us-east-1", "s3://someone-elses/out/"))
		assert.EqualValues(t, 0, hits.Load(), "a manifest outside the bucket list was requested with the key's credentials")

		provider.fetchBatchManifest(testBedrockCtx(), listed, "us-east-1", "s3://team-batch/jobs/out/")
		assert.EqualValues(t, 1, hits.Load(), "a manifest inside the bucket list is still read")

		// The job ARN is caller input, so a restricted caller's key with no list reports no counts.
		assert.Nil(t, provider.fetchBatchManifest(restrictedStorageCtx(), open, "us-east-1", "s3://anything/out/"))
		assert.EqualValues(t, 1, hits.Load(), "a restricted caller's manifest was read through a key that lists no bucket")
		provider.fetchBatchManifest(testBedrockCtx(), open, "us-east-1", "s3://anything/out/")
		assert.EqualValues(t, 2, hits.Load(), "an unrestricted caller still reads the manifest through a key with no list")
	})

	// A job whose output sits outside the key's list is refused by the listing and by the direct
	// read alike. BatchResults keeps that refusal's 403 instead of a status-less error.
	t.Run("results of a job writing outside the bucket list are refused with 403", func(t *testing.T) {
		var s3Hits atomic.Int64
		ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !strings.HasPrefix(r.URL.Path, "/model-invocation-job/") {
				s3Hits.Add(1)
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"jobArn":"arn:aws:bedrock:us-east-1:123456789012:model-invocation-job/job1","status":"Completed",` +
				`"outputDataConfig":{"s3OutputDataConfig":{"s3Uri":"s3://someone-elses/out/"}}}`))
		}))
		t.Cleanup(ts.Close)
		provider := newTestProviderWithServer(t, ts)

		_, bifrostErr := provider.BatchResults(testBedrockCtx(), []schemas.Key{listed}, &schemas.BifrostBatchResultsRequest{
			Provider: schemas.Bedrock,
			BatchID:  "arn:aws:bedrock:us-east-1:123456789012:model-invocation-job/job1",
		})
		require.NotNil(t, bifrostErr)
		require.NotNil(t, bifrostErr.StatusCode, "the bucket-list refusal lost its status: %+v", bifrostErr.Error)
		assert.Equal(t, http.StatusForbidden, *bifrostErr.StatusCode)
		assert.Contains(t, bifrostErr.Error.Message, "batch_s3_config")
		assert.EqualValues(t, 0, s3Hits.Load(), "an unlisted output was requested with the key's credentials")
	})

	t.Run("generated input inside the output folder is not read back as a result", func(t *testing.T) {
		bucket, objectKey := batchInputS3Location(listed, "s3://team-batch/jobs/", "nightly")
		assert.False(t, isBatchResultFile("s3://"+bucket+"/"+objectKey), "the generated input %q would be parsed as batch results", objectKey)
		assert.True(t, isBatchResultFile("s3://team-batch/jobs/abc123/nightly.jsonl.out"))
		assert.False(t, isBatchResultFile("s3://team-batch/jobs/abc123/manifest.json.out"))
		// An output location can itself sit under a folder of that name. Its results are results.
		assert.True(t, isBatchResultFile("s3://team-batch/jobs/bifrost-batch-input/results/abc123/nightly.jsonl.out"))
		assert.True(t, isBatchResultFile("s3://team-batch/jobs/bifrost-batch-input/nightly.jsonl.out"))
		assert.True(t, isBatchResultFile("s3://team-batch/jobs/bifrost-batch-input/results/part.jsonl"))
		// A bucket can carry that name too. The folder is matched in the object key, never the bucket.
		assert.True(t, isBatchResultFile("s3://bifrost-batch-input/part.jsonl"))
		assert.True(t, isBatchResultFile("s3://bifrost-batch-input/out/part.jsonl.out"))
		assert.False(t, isBatchResultFile("s3://bifrost-batch-input/jobs/bifrost-batch-input/nightly-1.jsonl"))
	})

	// BatchCreate accepts an output written without its trailing slash as the folder it names.
	// BatchResults lists that folder, so it lists it in the same form the create accepted.
	t.Run("results are listed from the output as a folder", func(t *testing.T) {
		for output, want := range map[string]string{
			"s3://team-batch/jobs":     "s3://team-batch/jobs/",
			"s3://team-batch/jobs/":    "s3://team-batch/jobs/",
			"s3://team-batch/jobs/out": "s3://team-batch/jobs/out/",
			"s3://team-batch":          "s3://team-batch",
			"s3://team-batch/":         "s3://team-batch/",
		} {
			assert.Equal(t, want, s3FolderURI(output), "output %q", output)
		}
		bucket, prefix := parseS3URI(s3FolderURI("s3://team-batch/jobs"))
		_, bifrostErr := keysAllowingS3Object([]schemas.Key{listed}, bucket, prefix, false)
		assert.Nil(t, bifrostErr, "the listing of an accepted output folder is allowed")
	})

	t.Run("keys that list no bucket are returned as they came", func(t *testing.T) {
		keys := []schemas.Key{open, {ID: "no-config"}}
		got, bifrostErr := keysAllowingS3Object(keys, "anything", "a/b", false)
		require.Nil(t, bifrostErr)
		require.Len(t, got, 2)
		assert.Same(t, &keys[0], &got[0], "the caller's slice is reused when nothing is filtered")
		allocs := testing.AllocsPerRun(100, func() {
			_, _ = keysAllowingS3Object(keys, "anything", "a/b", false)
		})
		assert.Zero(t, allocs, "a deployment that lists no buckets pays no allocation for the check")
	})
}

// The bucket list check runs on every file and batch operation. A deployment that lists no
// buckets pays a nil check per key; one that does pays a prefix comparison per entry.
func BenchmarkKeysAllowingS3Object(b *testing.B) {
	open := []schemas.Key{{ID: "a", BedrockKeyConfig: &schemas.BedrockKeyConfig{}}, {ID: "b"}}
	listed := []schemas.Key{{ID: "listed", BedrockKeyConfig: &schemas.BedrockKeyConfig{BatchS3Config: &schemas.BatchS3Config{Buckets: []schemas.S3BucketConfig{
		{BucketName: "team-batch", Prefix: "jobs/"},
	}}}}}
	b.Run("no bucket list", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_, _ = keysAllowingS3Object(open, "anything", "a/b.jsonl", false)
		}
	})
	b.Run("listed bucket and prefix", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_, _ = keysAllowingS3Object(listed, "team-batch", "jobs/input.jsonl", false)
		}
	})
}

// restrictCallerStorageLocationsKey is the reserved context key governance sets from a settled
// virtual-key grant to say the caller may not name storage locations a key does not list.
// It mirrors schemas.BifrostContextKeyRestrictCallerStorageLocations (same string value).
const restrictCallerStorageLocationsKey = schemas.BifrostContextKey("bifrost-restrict-caller-storage-locations")

// restrictedStorageCtx returns a context carrying the storage restriction a virtual-key caller gets.
func restrictedStorageCtx() *schemas.BifrostContext {
	ctx := testBedrockCtx()
	ctx.RestrictCallerStorageLocations()
	return ctx
}

// s3KeyWithBatchConfig returns an IAM key for region whose batch_s3_config is decoded from
// configJSON the way a stored key is, so fields such as allow_any_bucket travel by their wire name.
// Its batch_role_arn is the role storageBatchRequest names, as a restricted caller must.
func s3KeyWithBatchConfig(t *testing.T, id, accessKey, configJSON string) schemas.Key {
	t.Helper()
	key := s3TestKey("us-east-1")
	key.ID = id
	key.BedrockKeyConfig.AccessKey = *schemas.NewSecretVar(accessKey)
	key.BedrockKeyConfig.BatchRoleARN = schemas.NewSecretVar("arn:aws:iam::123456789012:role/batch")
	if configJSON != "" {
		var cfg schemas.BatchS3Config
		require.NoError(t, sonic.Unmarshal([]byte(configJSON), &cfg))
		key.BedrockKeyConfig.BatchS3Config = &cfg
	}
	return key
}

// s3RecordingServer answers every S3 or Bedrock call with 404 and records the access key that
// signed each one, so a test can prove which key reached AWS, or that none did.
type s3RecordingServer struct {
	provider *BedrockProvider
	mu       sync.Mutex
	signers  []string
	requests []string
}

// newS3RecordingServer starts the recording server and a provider pointed at it.
func newS3RecordingServer(t *testing.T) *s3RecordingServer {
	t.Helper()
	rec := &s3RecordingServer{}
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		signer := r.Header.Get("Authorization")
		if i := strings.Index(signer, "Credential="); i >= 0 {
			signer = signer[i+len("Credential="):]
			if j := strings.Index(signer, "/"); j >= 0 {
				signer = signer[:j]
			}
		}
		rec.mu.Lock()
		rec.signers = append(rec.signers, signer)
		rec.requests = append(rec.requests, r.Method+" "+r.URL.Path)
		rec.mu.Unlock()
		w.Header().Set("x-amz-bucket-region", "us-east-1")
		w.WriteHeader(http.StatusNotFound)
		if r.Method != http.MethodHead {
			_, _ = w.Write([]byte(`<Error><Code>NoSuchKey</Code><Message>The specified key does not exist.</Message></Error>`))
		}
	}))
	t.Cleanup(ts.Close)
	rec.provider = newTestProviderWithServer(t, ts)
	return rec
}

// calls returns the access keys that signed each request so far.
func (r *s3RecordingServer) calls() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.signers...)
}

// sent returns the method and path of each request so far.
func (r *s3RecordingServer) sent() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.requests...)
}

// storageOp runs one Bedrock operation that names a caller location in bucket with keys.
type storageOp struct {
	name string
	run  func(ctx *schemas.BifrostContext, p *BedrockProvider, keys []schemas.Key, bucket string) *schemas.BifrostError
}

// bedrockStorageOps covers every Bedrock operation that takes a caller-named S3 location:
// file upload, list, retrieve, delete, content, and a batch job's input and output.
func bedrockStorageOps() []storageOp {
	return []storageOp{
		{"file upload", func(ctx *schemas.BifrostContext, p *BedrockProvider, keys []schemas.Key, bucket string) *schemas.BifrostError {
			_, err := p.FileUpload(ctx, keys[0], &schemas.BifrostFileUploadRequest{
				Provider: schemas.Bedrock, Filename: "a.jsonl", File: []byte("{}"),
				StorageConfig: &schemas.FileStorageConfig{S3: &schemas.S3StorageConfig{Bucket: bucket, Prefix: "uploads/"}},
			})
			return err
		}},
		{"file list", func(ctx *schemas.BifrostContext, p *BedrockProvider, keys []schemas.Key, bucket string) *schemas.BifrostError {
			_, err := p.FileList(ctx, keys, &schemas.BifrostFileListRequest{
				Provider:      schemas.Bedrock,
				StorageConfig: &schemas.FileStorageConfig{S3: &schemas.S3StorageConfig{Bucket: bucket, Prefix: "uploads/"}},
			})
			return err
		}},
		{"file retrieve", func(ctx *schemas.BifrostContext, p *BedrockProvider, keys []schemas.Key, bucket string) *schemas.BifrostError {
			_, err := p.FileRetrieve(ctx, keys, &schemas.BifrostFileRetrieveRequest{Provider: schemas.Bedrock, FileID: "s3://" + bucket + "/uploads/a.jsonl"})
			return err
		}},
		{"file delete", func(ctx *schemas.BifrostContext, p *BedrockProvider, keys []schemas.Key, bucket string) *schemas.BifrostError {
			_, err := p.FileDelete(ctx, keys, &schemas.BifrostFileDeleteRequest{Provider: schemas.Bedrock, FileID: "s3://" + bucket + "/uploads/a.jsonl"})
			return err
		}},
		{"file content", func(ctx *schemas.BifrostContext, p *BedrockProvider, keys []schemas.Key, bucket string) *schemas.BifrostError {
			_, err := p.FileContent(ctx, keys, &schemas.BifrostFileContentRequest{Provider: schemas.Bedrock, FileID: "s3://" + bucket + "/uploads/a.jsonl"})
			return err
		}},
		{"batch input and output", func(ctx *schemas.BifrostContext, p *BedrockProvider, keys []schemas.Key, bucket string) *schemas.BifrostError {
			_, err := p.BatchCreate(ctx, keys[0], storageBatchRequest("s3://"+bucket+"/uploads/in.jsonl", "s3://"+bucket+"/uploads/out/"))
			return err
		}},
	}
}

// storageBatchRequest is a batch create naming inputURI (empty for inline input) and outputURI.
func storageBatchRequest(inputURI, outputURI string) *schemas.BifrostBatchCreateRequest {
	return &schemas.BifrostBatchCreateRequest{
		Provider:    schemas.Bedrock,
		Model:       schemas.Ptr("anthropic.claude-3-haiku-20240307-v1:0"),
		InputFileID: inputURI,
		ExtraParams: map[string]any{
			"role_arn":      "arn:aws:iam::123456789012:role/batch",
			"output_s3_uri": outputURI,
		},
	}
}

// requireStorageRefusal asserts a 403 that names the bucket and both ways an operator can allow it.
func requireStorageRefusal(t *testing.T, bifrostErr *schemas.BifrostError, bucket string) {
	t.Helper()
	require.NotNil(t, bifrostErr, "a restricted caller reached a bucket the key does not list")
	require.NotNil(t, bifrostErr.StatusCode, "the refusal has no status: %+v", bifrostErr.Error)
	assert.Equal(t, http.StatusForbidden, *bifrostErr.StatusCode, "error: %+v", bifrostErr.Error)
	require.NotNil(t, bifrostErr.Error)
	msg := bifrostErr.Error.Message
	assert.Contains(t, msg, bucket, "the refusal must name the bucket")
	assert.Contains(t, msg, "batch_s3_config.buckets", "the refusal must name the bucket-list remedy")
	assert.Contains(t, msg, "allow_any_bucket", "the refusal must name the opt-out remedy")
}

// notStorageRefusal reports whether bifrostErr is anything but the 403 the bucket check returns.
func notStorageRefusal(bifrostErr *schemas.BifrostError) bool {
	return bifrostErr == nil || bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != http.StatusForbidden
}

// A virtual-key caller (the restriction flag governance sets from a settled grant) may name only
// the locations a key allows. A key with no bucket list allows none of them unless it sets
// allow_any_bucket. Callers without the flag (direct keys, no virtual key) keep today's behavior.
// Every refusal happens before any request is signed.
func TestBedrockRestrictedCallerStorageLocations(t *testing.T) {
	const callerBucket = "caller-bucket"

	for _, op := range bedrockStorageOps() {
		t.Run(op.name, func(t *testing.T) {
			t.Run("restricted caller, key lists no bucket, no opt-out: 403 before AWS", func(t *testing.T) {
				for name, cfg := range map[string]string{"no batch_s3_config": "", "empty bucket list": `{"buckets":[]}`, "opt-out false": `{"allow_any_bucket":false}`} {
					t.Run(name, func(t *testing.T) {
						rec := newS3RecordingServer(t)
						key := s3KeyWithBatchConfig(t, "open", "AKIAOPEN", cfg)
						requireStorageRefusal(t, op.run(restrictedStorageCtx(), rec.provider, []schemas.Key{key}, callerBucket), callerBucket)
						assert.Empty(t, rec.calls(), "a refused location was sent to AWS")
					})
				}
			})
			t.Run("restricted caller, key lists no bucket, allow_any_bucket: allowed", func(t *testing.T) {
				rec := newS3RecordingServer(t)
				key := s3KeyWithBatchConfig(t, "opt-out", "AKIAOPTOUT", `{"allow_any_bucket":true}`)
				bifrostErr := op.run(restrictedStorageCtx(), rec.provider, []schemas.Key{key}, callerBucket)
				assert.True(t, notStorageRefusal(bifrostErr), "the opt-out key was refused: %+v", bifrostErr)
				assert.NotEmpty(t, rec.calls(), "the opt-out key never reached AWS")
			})
			t.Run("restricted caller, listed bucket and prefix must match", func(t *testing.T) {
				for _, optOut := range []string{"false", "true"} {
					rec := newS3RecordingServer(t)
					key := s3KeyWithBatchConfig(t, "listed", "AKIALISTED", `{"buckets":[{"bucket_name":"team-files","prefix":"uploads/"}],"allow_any_bucket":`+optOut+`}`)
					bifrostErr := op.run(restrictedStorageCtx(), rec.provider, []schemas.Key{key}, callerBucket)
					require.NotNil(t, bifrostErr, "allow_any_bucket=%s widened a key that lists buckets", optOut)
					require.NotNil(t, bifrostErr.StatusCode)
					assert.Equal(t, http.StatusForbidden, *bifrostErr.StatusCode)
					assert.Empty(t, rec.calls(), "an unlisted bucket was sent to AWS")

					bifrostErr = op.run(restrictedStorageCtx(), rec.provider, []schemas.Key{key}, "team-files")
					assert.True(t, notStorageRefusal(bifrostErr), "the listed bucket and prefix were refused: %+v", bifrostErr)
					assert.NotEmpty(t, rec.calls(), "the listed bucket never reached AWS")
				}
			})
			t.Run("unrestricted caller, key lists no bucket: allowed", func(t *testing.T) {
				for name, ctx := range map[string]*schemas.BifrostContext{
					"no flag": testBedrockCtx(),
					"flag false": func() *schemas.BifrostContext {
						c := testBedrockCtx()
						c.SetValue(restrictCallerStorageLocationsKey, false)
						return c
					}(),
					// The raw x-bf-vk value is not a settled grant: only governance's flag restricts.
					"raw virtual key header only": func() *schemas.BifrostContext {
						c := testBedrockCtx()
						c.SetValue(schemas.BifrostContextKeyVirtualKey, "sk-bf-unresolved")
						return c
					}(),
				} {
					t.Run(name, func(t *testing.T) {
						rec := newS3RecordingServer(t)
						key := s3KeyWithBatchConfig(t, "open", "AKIAOPEN", "")
						bifrostErr := op.run(ctx, rec.provider, []schemas.Key{key}, callerBucket)
						assert.True(t, notStorageRefusal(bifrostErr), "an unrestricted caller was refused: %+v", bifrostErr)
						assert.NotEmpty(t, rec.calls(), "an unrestricted caller never reached AWS")
					})
				}
			})
		})
	}
}

// When several keys serve a file operation, a restricted caller's location is signed only by keys
// that allow it: a key with no bucket list and no opt-out is skipped, never tried first.
func TestBedrockRestrictedCallerLocationIsSignedOnlyByAKeyThatAllowsIt(t *testing.T) {
	for _, op := range []string{"retrieve", "delete", "content"} {
		t.Run(op, func(t *testing.T) {
			rec := newS3RecordingServer(t)
			open := s3KeyWithBatchConfig(t, "open", "AKIAOPEN", "")
			listed := s3KeyWithBatchConfig(t, "listed", "AKIALISTED", `{"buckets":[{"bucket_name":"team-files"}]}`)
			ctx := restrictedStorageCtx()
			fileID := "s3://team-files/uploads/a.jsonl"
			var bifrostErr *schemas.BifrostError
			switch op {
			case "retrieve":
				_, bifrostErr = rec.provider.FileRetrieve(ctx, []schemas.Key{open, listed}, &schemas.BifrostFileRetrieveRequest{Provider: schemas.Bedrock, FileID: fileID})
			case "delete":
				_, bifrostErr = rec.provider.FileDelete(ctx, []schemas.Key{open, listed}, &schemas.BifrostFileDeleteRequest{Provider: schemas.Bedrock, FileID: fileID})
			case "content":
				_, bifrostErr = rec.provider.FileContent(ctx, []schemas.Key{open, listed}, &schemas.BifrostFileContentRequest{Provider: schemas.Bedrock, FileID: fileID})
			}
			assert.True(t, notStorageRefusal(bifrostErr), "the listed key should serve the request: %+v", bifrostErr)
			calls := rec.calls()
			require.NotEmpty(t, calls, "the listed key never reached AWS")
			for _, signer := range calls {
				assert.Equal(t, "AKIALISTED", signer, "a key that does not allow the location signed a request for it")
			}
		})
	}
}

// A batch job reads its input and writes its output with one key, so both locations must pass on
// that key. A key listing only the output bucket cannot carry an input elsewhere, and a key with no
// list cannot carry either for a restricted caller.
func TestBedrockRestrictedCallerBatchInputAndOutputPassOnTheSigningKey(t *testing.T) {
	outputOnly := s3KeyWithBatchConfig(t, "output-only", "AKIAOUT", `{"buckets":[{"bucket_name":"team-out"}]}`)
	inputOnly := s3KeyWithBatchConfig(t, "input-only", "AKIAIN", `{"buckets":[{"bucket_name":"team-in"}]}`)
	both := s3KeyWithBatchConfig(t, "both", "AKIABOTH", `{"buckets":[{"bucket_name":"team-in"},{"bucket_name":"team-out"}]}`)
	open := s3KeyWithBatchConfig(t, "open", "AKIAOPEN", "")
	req := func() *schemas.BifrostBatchCreateRequest {
		return storageBatchRequest("s3://team-in/in.jsonl", "s3://team-out/out/")
	}

	for name, ctx := range map[string]func() *schemas.BifrostContext{"restricted": restrictedStorageCtx, "unrestricted": testBedrockCtx} {
		t.Run(name, func(t *testing.T) {
			for _, key := range []schemas.Key{outputOnly, inputOnly} {
				rec := newS3RecordingServer(t)
				_, bifrostErr := rec.provider.BatchCreate(ctx(), key, req())
				require.NotNil(t, bifrostErr, "key %s signed a job with a location it does not list", key.ID)
				require.NotNil(t, bifrostErr.StatusCode)
				assert.Equal(t, http.StatusForbidden, *bifrostErr.StatusCode)
				assert.Empty(t, rec.calls())
			}
			rec := newS3RecordingServer(t)
			_, bifrostErr := rec.provider.BatchCreate(ctx(), both, req())
			assert.True(t, notStorageRefusal(bifrostErr), "a key listing both buckets was refused: %+v", bifrostErr)
			assert.NotEmpty(t, rec.calls())
		})
	}

	t.Run("restricted caller on a key with no list", func(t *testing.T) {
		rec := newS3RecordingServer(t)
		_, bifrostErr := rec.provider.BatchCreate(restrictedStorageCtx(), open, req())
		requireStorageRefusal(t, bifrostErr, "team-")
		assert.Empty(t, rec.calls())
	})
}

// A retry with another key, and a fallback, run on the same request context (or one derived from
// it), so every attempt keeps the caller's restriction.
func TestBedrockRestrictedCallerStorageSurvivesRetriesAndDerivedContexts(t *testing.T) {
	rec := newS3RecordingServer(t)
	first := s3KeyWithBatchConfig(t, "first", "AKIAFIRST", "")
	second := s3KeyWithBatchConfig(t, "second", "AKIASECOND", `{"buckets":[]}`)
	ctx := restrictedStorageCtx()
	for attempt, key := range []schemas.Key{first, second, first} {
		_, bifrostErr := rec.provider.BatchCreate(ctx, key, storageBatchRequest("s3://caller-bucket/in.jsonl", "s3://caller-bucket/out/"))
		requireStorageRefusal(t, bifrostErr, "caller-bucket")
		assert.Empty(t, rec.calls(), "attempt %d reached AWS", attempt)
	}
	derived := schemas.NewBifrostContext(ctx, schemas.NoDeadline)
	_, bifrostErr := rec.provider.FileRetrieve(derived, []schemas.Key{first, second}, &schemas.BifrostFileRetrieveRequest{Provider: schemas.Bedrock, FileID: "s3://caller-bucket/a.jsonl"})
	requireStorageRefusal(t, bifrostErr, "caller-bucket")
	assert.Empty(t, rec.calls(), "a derived (fallback) context dropped the restriction")
}

// An inline batch has no caller-named input: Bifrost writes it next to the output the caller named,
// so the output decides. The upload goes through the AWS SDK rather than the provider's HTTP client,
// so the SDK's S3 endpoint is pinned to a closed local port: nothing leaves the machine, and an
// operation that got past the location check fails with "failed to upload to s3" instead.
func TestBedrockRestrictedCallerInlineBatchInput(t *testing.T) {
	run := func(ctx *schemas.BifrostContext, key schemas.Key, bucket string, records ...schemas.BatchRequestItem) (*s3RecordingServer, *schemas.BifrostError) {
		rec := newS3RecordingServer(t)
		req := storageBatchRequest("", "s3://"+bucket+"/uploads/out/")
		req.Requests = records
		if len(records) == 0 {
			req.Requests = []schemas.BatchRequestItem{{CustomID: "r1", Params: map[string]any{"max_tokens": 8}}}
		}
		_, bifrostErr := rec.provider.BatchCreate(ctx, key, req)
		return rec, bifrostErr
	}
	// The recording server answers the generated input's PUT with 404, so a request that passed
	// every check stops there: exactly one PUT, into the output's bucket, and no job.
	reachesTheUpload := func(t *testing.T, rec *s3RecordingServer, bifrostErr *schemas.BifrostError) {
		t.Helper()
		require.NotNil(t, bifrostErr)
		require.NotNil(t, bifrostErr.Error)
		assert.Contains(t, bifrostErr.Error.Message, "S3 upload failed", "the location check refused an allowed output: %+v", bifrostErr.Error)
		sent := rec.sent()
		require.Len(t, sent, 1, "want only the input upload, got %v", sent)
		assert.True(t, strings.HasPrefix(sent[0], "PUT /"), "got %v", sent)
	}
	refusedBeforeAnyCall := func(t *testing.T, rec *s3RecordingServer, bifrostErr *schemas.BifrostError, bucket string) {
		t.Helper()
		requireStorageRefusal(t, bifrostErr, bucket)
		assert.Empty(t, rec.sent(), "a refused batch uploaded its input or created a job")
	}
	// mediaRecord is a Nova record whose image AWS reads from bucket with the batch role.
	mediaRecord := func(id, bucket string) schemas.BatchRequestItem {
		return schemas.BatchRequestItem{CustomID: id, Body: map[string]any{"messages": []any{map[string]any{"role": "user", "content": []any{
			map[string]any{"image": map[string]any{"format": "png", "source": map[string]any{"s3Location": map[string]any{"uri": "s3://" + bucket + "/uploads/img.png"}}}},
		}}}}}
	}
	listed := func(t *testing.T) schemas.Key {
		return s3KeyWithBatchConfig(t, "listed", "AKIALISTED", `{"buckets":[{"bucket_name":"team-files","prefix":"uploads/"}]}`)
	}

	t.Run("restricted caller, key lists no bucket, no opt-out: 403 before the upload", func(t *testing.T) {
		rec, bifrostErr := run(restrictedStorageCtx(), s3KeyWithBatchConfig(t, "open", "AKIAOPEN", ""), "caller-bucket")
		refusedBeforeAnyCall(t, rec, bifrostErr, "caller-bucket")
	})
	t.Run("restricted caller, allow_any_bucket: reaches the upload", func(t *testing.T) {
		rec, bifrostErr := run(restrictedStorageCtx(), s3KeyWithBatchConfig(t, "opt-out", "AKIAOPTOUT", `{"allow_any_bucket":true}`), "caller-bucket", mediaRecord("r1", "anywhere"))
		reachesTheUpload(t, rec, bifrostErr)
	})
	t.Run("restricted caller, listed bucket and prefix", func(t *testing.T) {
		rec, bifrostErr := run(restrictedStorageCtx(), listed(t), "caller-bucket")
		refusedBeforeAnyCall(t, rec, bifrostErr, "caller-bucket")
		rec, bifrostErr = run(restrictedStorageCtx(), listed(t), "team-files")
		reachesTheUpload(t, rec, bifrostErr)
	})
	// The records' own model inputs are read by the batch job with the job's role, so a location
	// in any record follows the same rule. A disallowed record after an allowed one refuses the
	// whole batch before anything is uploaded or submitted.
	t.Run("restricted caller, a record names an unlisted bucket: 403, nothing uploaded", func(t *testing.T) {
		rec, bifrostErr := run(restrictedStorageCtx(), listed(t), "team-files", mediaRecord("ok", "team-files"), mediaRecord("bad", "secret-bucket"))
		refusedBeforeAnyCall(t, rec, bifrostErr, "secret-bucket")
	})
	t.Run("restricted caller, every record inside the list: reaches the upload", func(t *testing.T) {
		rec, bifrostErr := run(restrictedStorageCtx(), listed(t), "team-files", mediaRecord("a", "team-files"), mediaRecord("b", "team-files"))
		reachesTheUpload(t, rec, bifrostErr)
	})
	t.Run("unrestricted caller, key lists no bucket: reaches the upload", func(t *testing.T) {
		rec, bifrostErr := run(testBedrockCtx(), s3KeyWithBatchConfig(t, "open", "AKIAOPEN", ""), "caller-bucket", mediaRecord("r1", "anywhere"))
		reachesTheUpload(t, rec, bifrostErr)
	})
}

// The generated input of an inline batch is uploaded with the selected key's own credentials,
// as every other S3 call is: a key that assumes a role signs the upload with the role's session,
// not the process's default credentials, and the upload goes to the key's S3 endpoint.
func TestBedrockInlineBatchUploadSignsWithTheKeysRole(t *testing.T) {
	fakeContainerCredentials(t)
	stsCalls, _ := fakeSTS(t)
	t.Setenv("AWS_ENDPOINT_URL_S3", "http://localhost:1")
	rec := newS3RecordingServer(t)
	key := schemas.Key{ID: "role", BedrockKeyConfig: &schemas.BedrockKeyConfig{
		Region:  schemas.NewSecretVar(testRegion("inline-batch-role")),
		RoleARN: schemas.NewSecretVar("arn:aws:iam::123456789012:role/bedrock"),
	}}
	req := storageBatchRequest("", "s3://team-files/out/")
	req.Requests = []schemas.BatchRequestItem{{CustomID: "r1", Params: map[string]any{"max_tokens": 8}}}
	_, bifrostErr := rec.provider.BatchCreate(testBedrockCtx(), key, req)
	require.NotNil(t, bifrostErr, "the recording server refuses the upload")
	assert.Equal(t, []string{"ASIAASSUMED"}, rec.calls(), "the input must be uploaded once, signed with the key's assumed role")
	assert.NotZero(t, stsCalls.Load())
}

// The inline batch input goes to the bucket of the caller's output_s3_uri. A bucket that is not
// an S3 bucket name (URL delimiters, userinfo, a port, an IP, empty or doubled dots) could move
// the signed PUT and the records to another host, so it is refused before any credential is
// resolved or any request is sent: for every caller, opt-out keys and role keys included.
func TestBedrockInlineBatchUploadRefusesBucketsThatAreNotS3Names(t *testing.T) {
	fakeContainerCredentials(t)
	stsCalls, _ := fakeSTS(t)
	t.Setenv("AWS_ENDPOINT_URL_S3", "http://localhost:1")
	keys := map[string]schemas.Key{
		"static":  s3KeyWithBatchConfig(t, "static", "AKIASTATIC", ""),
		"opt-out": s3KeyWithBatchConfig(t, "opt-out", "AKIAOPTOUT", `{"allow_any_bucket":true}`),
		"role": {ID: "role", BedrockKeyConfig: &schemas.BedrockKeyConfig{
			Region:       schemas.NewSecretVar(testRegion("inline-batch-bucket")),
			RoleARN:      schemas.NewSecretVar("arn:aws:iam::123456789012:role/bedrock"),
			BatchRoleARN: schemas.NewSecretVar("arn:aws:iam::123456789012:role/batch"),
		}},
	}
	for _, bucket := range []string{"user@evil.example", "evil.example:8443", "evil.example#", "evil.example?a=1",
		"evil.example\\x", "", "ab", "Upper-Case", "1.2.3.4", "team..files", "-team", "team-", "team files"} {
		for name, key := range keys {
			for _, ctx := range []*schemas.BifrostContext{testBedrockCtx(), restrictedStorageCtx()} {
				rec := newS3RecordingServer(t)
				req := storageBatchRequest("", "s3://"+bucket+"/out/")
				req.Requests = []schemas.BatchRequestItem{{CustomID: "r1", Params: map[string]any{"max_tokens": 8}}}
				_, bifrostErr := rec.provider.BatchCreate(ctx, key, req)
				require.NotNil(t, bifrostErr, "%s %q", name, bucket)
				assert.Empty(t, rec.sent(), "%s %q: nothing may be sent", name, bucket)
			}
		}
	}
	assert.Zero(t, stsCalls.Load(), "no credential may be resolved for a bucket that is not an S3 name")
}

// newS3TLSServer serves a certificate for the public S3 host and its one-label wildcard, as AWS
// does, and returns a client that dials it for every host while still checking the certificate
// against the host in the URL. It records the host and path of each request and answers 200.
func newS3TLSServer(t *testing.T, s3Host string) (*http.Client, func() []string) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	caTemplate := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test ca"}, IsCA: true,
		BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	require.NoError(t, err)
	ca, err := x509.ParseCertificate(caDER)
	require.NoError(t, err)
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	leafDER, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{SerialNumber: big.NewInt(2), DNSNames: []string{s3Host, "*." + s3Host},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}, ca, &leafKey.PublicKey, caKey)
	require.NoError(t, err)
	var mu sync.Mutex
	var seen []string
	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Method+" "+r.Host+r.URL.Path)
		mu.Unlock()
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte("{}"))
		}
	}))
	ts.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{leafDER}, PrivateKey: leafKey}}}
	ts.StartTLS()
	t.Cleanup(ts.Close)
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: roots},
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, ts.Listener.Addr().String())
		},
	}}
	return client, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), seen...)
	}
}

// A bucket name with a dot cannot be a virtual-hosted label over HTTPS: the S3 certificate covers
// one label under the S3 host, so "my.bucket.s3..." fails verification. Such buckets are addressed
// path-style, as the AWS SDK does; other buckets stay virtual-hosted. Verification stays on.
func TestBedrockS3AddressingKeepsTLSValidForDottedBuckets(t *testing.T) {
	for _, tc := range []struct{ bucket, host, path string }{
		{"team.files", "s3.us-east-1.amazonaws.com", "/team.files/"},
		{"team-files", "team-files.s3.us-east-1.amazonaws.com", "/"},
	} {
		client, seen := newS3TLSServer(t, "s3.us-east-1.amazonaws.com")
		provider := &BedrockProvider{client: client, logger: noopLogger{}}
		key := s3KeyWithBatchConfig(t, "k", "AKIASTATIC", "")
		_, bifrostErr := provider.FileUpload(testBedrockCtx(), key, &schemas.BifrostFileUploadRequest{
			Provider: schemas.Bedrock, Filename: "a.jsonl", File: []byte("{}"),
			StorageConfig: &schemas.FileStorageConfig{S3: &schemas.S3StorageConfig{Bucket: tc.bucket, Prefix: "uploads/"}},
		})
		require.Nil(t, bifrostErr, "%s: %+v", tc.bucket, bifrostErr)
		_, bifrostErr = provider.FileContent(testBedrockCtx(), []schemas.Key{key}, &schemas.BifrostFileContentRequest{
			Provider: schemas.Bedrock, FileID: "s3://" + tc.bucket + "/uploads/a.jsonl"})
		require.Nil(t, bifrostErr, "%s: %+v", tc.bucket, bifrostErr)
		got := seen()
		require.Len(t, got, 2, "%s", tc.bucket)
		assert.Equal(t, "PUT "+tc.host+tc.path+"uploads/a.jsonl", got[0])
		assert.Equal(t, "GET "+tc.host+tc.path+"uploads/a.jsonl", got[1])
	}
}

// The batch input is stored as JSON Lines, and a plain file upload as an opaque object.
func TestBedrockS3UploadsKeepTheirContentType(t *testing.T) {
	var types []string
	var mu sync.Mutex
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			mu.Lock()
			types = append(types, r.Header.Get("Content-Type"))
			mu.Unlock()
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(ts.Close)
	provider := newTestProviderWithServer(t, ts)
	key := s3KeyWithBatchConfig(t, "k", "AKIASTATIC", "")
	_, _ = provider.FileUpload(testBedrockCtx(), key, &schemas.BifrostFileUploadRequest{Provider: schemas.Bedrock, Filename: "a.bin", File: []byte("x"),
		StorageConfig: &schemas.FileStorageConfig{S3: &schemas.S3StorageConfig{Bucket: "team-files"}}})
	req := storageBatchRequest("", "s3://team-files/out/")
	req.Requests = []schemas.BatchRequestItem{{CustomID: "r1", Params: map[string]any{"max_tokens": 8}}}
	_, _ = provider.BatchCreate(testBedrockCtx(), key, req)
	assert.Equal(t, []string{"application/octet-stream", "application/jsonl"}, types)
}

// The role a batch job runs as reads and writes S3 with its own permissions, so a restricted
// caller may not pick it: a role_arn in extra_params must equal the key's batch_role_arn, and a
// key without one refuses any caller role with a 403 naming batch_role_arn. A caller who sends
// none gets the key's role as before. Unrestricted callers keep choosing the role as before.
func TestBedrockBatchRoleIsTheKeysForRestrictedCallers(t *testing.T) {
	const keyRole, callerRole = "arn:aws:iam::123456789012:role/key-batch", "arn:aws:iam::123456789012:role/caller"
	listed := `{"buckets":[{"bucket_name":"team-files"}]}`
	withBatchRole := s3KeyWithBatchConfig(t, "with", "AKIAWITH", listed)
	withBatchRole.BedrockKeyConfig.BatchRoleARN = schemas.NewSecretVar(keyRole)
	withoutBatchRole := s3KeyWithBatchConfig(t, "without", "AKIAWITHOUT", listed)
	withoutBatchRole.BedrockKeyConfig.BatchRoleARN = nil
	run := func(ctx *schemas.BifrostContext, key schemas.Key, role string) (*s3RecordingServer, *schemas.BifrostError) {
		rec := newS3RecordingServer(t)
		req := storageBatchRequest("s3://team-files/in/a.jsonl", "s3://team-files/out/")
		delete(req.ExtraParams, "role_arn")
		if role != "" {
			req.ExtraParams["role_arn"] = role
		}
		_, bifrostErr := rec.provider.BatchCreate(ctx, key, req)
		return rec, bifrostErr
	}
	for name, tc := range map[string]struct {
		key  schemas.Key
		role string
	}{
		"other role on a key with batch_role_arn":  {withBatchRole, callerRole},
		"any role on a key without batch_role_arn": {withoutBatchRole, callerRole},
	} {
		rec, bifrostErr := run(restrictedStorageCtx(), tc.key, tc.role)
		require.NotNil(t, bifrostErr, name)
		require.NotNil(t, bifrostErr.StatusCode, name)
		assert.Equal(t, http.StatusForbidden, *bifrostErr.StatusCode, name)
		assert.Contains(t, bifrostErr.Error.Message, "batch_role_arn", name)
		assert.Empty(t, rec.sent(), name)
	}
	for name, tc := range map[string]struct {
		ctx  *schemas.BifrostContext
		key  schemas.Key
		role string
	}{
		"restricted, the key's own batch role": {restrictedStorageCtx(), withBatchRole, keyRole},
		"restricted, no caller role":           {restrictedStorageCtx(), withBatchRole, ""},
		"unrestricted, a caller role":          {testBedrockCtx(), withoutBatchRole, callerRole},
	} {
		rec, _ := run(tc.ctx, tc.key, tc.role)
		assert.NotEmpty(t, rec.sent(), "%s: the job reaches AWS", name)
	}
}

// converseRecordingServer answers Converse with a one-word reply and counts the requests it got.
func converseRecordingServer(t *testing.T) (*BedrockProvider, *atomic.Int64) {
	t.Helper()
	var hits atomic.Int64
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"output":{"message":{"role":"assistant","content":[{"text":"ok"}]}},"stopReason":"end_turn","usage":{"inputTokens":1,"outputTokens":1,"totalTokens":2}}`))
	}))
	t.Cleanup(ts.Close)
	return newTestProviderWithServer(t, ts), &hits
}

// converseKeyWithBatchConfig is testBedrockKey with batch_s3_config decoded from configJSON.
func converseKeyWithBatchConfig(t *testing.T, configJSON string) schemas.Key {
	t.Helper()
	key := testBedrockKey()
	if configJSON != "" {
		var cfg schemas.BatchS3Config
		require.NoError(t, sonic.Unmarshal([]byte(configJSON), &cfg))
		key.BedrockKeyConfig.BatchS3Config = &cfg
	}
	return key
}

// converseS3MediaRequest is a Nova chat request whose image and document are s3:// references
// in bucket, which Converse forwards as s3Location for AWS to read with the key's credentials.
func converseS3MediaRequest(bucket string) *schemas.BifrostChatRequest {
	return &schemas.BifrostChatRequest{
		Provider: schemas.Bedrock,
		Model:    "us.amazon.nova-pro-v1:0",
		Input: []schemas.ChatMessage{{
			Role: schemas.ChatMessageRoleUser,
			Content: &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{
				{Type: schemas.ChatContentBlockTypeText, Text: schemas.Ptr("describe these")},
				{Type: schemas.ChatContentBlockTypeImage, ImageURLStruct: &schemas.ChatInputImage{URL: "s3://" + bucket + "/uploads/img.png"}},
				{Type: schemas.ChatContentBlockTypeFile, File: &schemas.ChatInputFile{Filename: schemas.Ptr("doc.pdf"), FileURL: schemas.Ptr("s3://" + bucket + "/uploads/doc.pdf")}},
			}},
		}},
	}
}

// Converse reads s3Location media with the key's credentials, so a caller-named s3:// image or
// document follows the same storage rule as file and batch operations.
func TestBedrockRestrictedCallerConverseS3Location(t *testing.T) {
	t.Run("restricted caller, key lists no bucket, no opt-out: 403 before Converse", func(t *testing.T) {
		provider, hits := converseRecordingServer(t)
		_, bifrostErr := provider.ChatCompletion(restrictedStorageCtx(), converseKeyWithBatchConfig(t, ""), converseS3MediaRequest("caller-bucket"))
		requireStorageRefusal(t, bifrostErr, "caller-bucket")
		assert.Zero(t, hits.Load(), "a refused s3Location was sent to Converse")
	})
	t.Run("restricted caller, allow_any_bucket: forwarded", func(t *testing.T) {
		provider, hits := converseRecordingServer(t)
		_, bifrostErr := provider.ChatCompletion(restrictedStorageCtx(), converseKeyWithBatchConfig(t, `{"allow_any_bucket":true}`), converseS3MediaRequest("caller-bucket"))
		require.Nil(t, bifrostErr, "%+v", bifrostErr)
		assert.EqualValues(t, 1, hits.Load())
	})
	t.Run("restricted caller, listed bucket and prefix must match", func(t *testing.T) {
		key := converseKeyWithBatchConfig(t, `{"buckets":[{"bucket_name":"team-files","prefix":"uploads/"}]}`)
		provider, hits := converseRecordingServer(t)
		_, bifrostErr := provider.ChatCompletion(restrictedStorageCtx(), key, converseS3MediaRequest("caller-bucket"))
		require.NotNil(t, bifrostErr)
		require.NotNil(t, bifrostErr.StatusCode)
		assert.Equal(t, http.StatusForbidden, *bifrostErr.StatusCode)
		assert.Zero(t, hits.Load())
		_, bifrostErr = provider.ChatCompletion(restrictedStorageCtx(), key, converseS3MediaRequest("team-files"))
		require.Nil(t, bifrostErr, "%+v", bifrostErr)
		assert.EqualValues(t, 1, hits.Load())
	})
	t.Run("unrestricted caller, key lists no bucket: forwarded", func(t *testing.T) {
		provider, hits := converseRecordingServer(t)
		_, bifrostErr := provider.ChatCompletion(testBedrockCtx(), converseKeyWithBatchConfig(t, ""), converseS3MediaRequest("caller-bucket"))
		require.Nil(t, bifrostErr, "%+v", bifrostErr)
		assert.EqualValues(t, 1, hits.Load())
	})
	t.Run("restricted caller, no s3 reference: forwarded", func(t *testing.T) {
		provider, hits := converseRecordingServer(t)
		req := converseS3MediaRequest("caller-bucket")
		req.Input[0].Content.ContentBlocks = req.Input[0].Content.ContentBlocks[:1]
		_, bifrostErr := provider.ChatCompletion(restrictedStorageCtx(), converseKeyWithBatchConfig(t, ""), req)
		require.Nil(t, bifrostErr, "a restricted caller with no storage location was refused: %+v", bifrostErr)
		assert.EqualValues(t, 1, hits.Load())
	})
}

// A raw request body is forwarded as the caller wrote it. For a restricted caller its storage
// locations are checked like typed ones, and a body whose locations cannot be checked is refused.
func TestBedrockRestrictedCallerConverseRawBody(t *testing.T) {
	rawCtx := func(restricted bool) *schemas.BifrostContext {
		ctx := testBedrockCtx()
		if restricted {
			ctx = restrictedStorageCtx()
		}
		ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, true)
		return ctx
	}
	rawRequest := func(body string) *schemas.BifrostChatRequest {
		return &schemas.BifrostChatRequest{Provider: schemas.Bedrock, Model: "us.amazon.nova-pro-v1:0", RawRequestBody: []byte(body)}
	}
	const withS3 = `{"messages":[{"role":"user","content":[{"text":"hi"},{"image":{"format":"png","source":{"s3Location":{"uri":"s3://caller-bucket/img.png"}}}}]}]}`
	const unparsable = `{"messages":[{"role":"user","content":[{"image":{"format":"png","source":{"s3Location":{"uri":"s3://caller-bucket/img.png"`
	const plain = `{"messages":[{"role":"user","content":[{"text":"hi"}]}]}`

	t.Run("restricted caller, raw s3Location on a key with no list: 403 before Converse", func(t *testing.T) {
		provider, hits := converseRecordingServer(t)
		_, bifrostErr := provider.ChatCompletion(rawCtx(true), converseKeyWithBatchConfig(t, ""), rawRequest(withS3))
		require.NotNil(t, bifrostErr, "a raw s3Location reached Converse for a restricted caller")
		require.NotNil(t, bifrostErr.StatusCode, "%+v", bifrostErr.Error)
		assert.Equal(t, http.StatusForbidden, *bifrostErr.StatusCode)
		assert.Zero(t, hits.Load())
	})
	t.Run("restricted caller, raw body whose locations cannot be checked: 403 before Converse", func(t *testing.T) {
		provider, hits := converseRecordingServer(t)
		_, bifrostErr := provider.ChatCompletion(rawCtx(true), converseKeyWithBatchConfig(t, `{"buckets":[{"bucket_name":"team-files"}]}`), rawRequest(unparsable))
		require.NotNil(t, bifrostErr, "an uncheckable raw body reached Converse for a restricted caller")
		require.NotNil(t, bifrostErr.StatusCode, "%+v", bifrostErr.Error)
		assert.Equal(t, http.StatusForbidden, *bifrostErr.StatusCode)
		assert.Contains(t, bifrostErr.Error.Message, "cannot be checked")
		assert.Zero(t, hits.Load())
	})
	t.Run("restricted caller, raw body with no location: forwarded", func(t *testing.T) {
		provider, hits := converseRecordingServer(t)
		_, bifrostErr := provider.ChatCompletion(rawCtx(true), converseKeyWithBatchConfig(t, ""), rawRequest(plain))
		require.Nil(t, bifrostErr, "%+v", bifrostErr)
		assert.EqualValues(t, 1, hits.Load())
	})
	t.Run("unrestricted caller, raw s3Location: forwarded", func(t *testing.T) {
		provider, hits := converseRecordingServer(t)
		_, bifrostErr := provider.ChatCompletion(rawCtx(false), converseKeyWithBatchConfig(t, ""), rawRequest(withS3))
		require.Nil(t, bifrostErr, "%+v", bifrostErr)
		assert.EqualValues(t, 1, hits.Load())
	})
}

// A key that lists no buckets and sets allow_any_bucket accepts every location, so a restricted
// caller's raw body needs no inspection on it: even one whose locations cannot be read is sent.
// Keys with a bucket list (or no list and no opt-out) still refuse it.
func TestBedrockRestrictedCallerUncheckableRawBodyOnAnOptOutKey(t *testing.T) {
	ctx := restrictedStorageCtx()
	ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, true)
	const unparsable = `{"messages":[{"role":"user","content":[{"image":{"format":"png","source":{"s3Location":{"uri":"s3://caller-bucket/img.png"`
	req := &schemas.BifrostChatRequest{Provider: schemas.Bedrock, Model: "us.amazon.nova-pro-v1:0", RawRequestBody: []byte(unparsable)}

	t.Run("allow_any_bucket with no list: forwarded", func(t *testing.T) {
		provider, hits := converseRecordingServer(t)
		_, bifrostErr := provider.ChatCompletion(ctx, converseKeyWithBatchConfig(t, `{"allow_any_bucket":true}`), req)
		assert.True(t, notStorageRefusal(bifrostErr), "an opt-out key refused a body it never needs to inspect: %+v", bifrostErr)
		assert.EqualValues(t, 1, hits.Load())
	})
	for name, cfg := range map[string]string{"no list, no opt-out": "", "listed with opt-out": `{"buckets":[{"bucket_name":"team-files"}],"allow_any_bucket":true}`} {
		t.Run(name+": 403 cannot be checked", func(t *testing.T) {
			provider, hits := converseRecordingServer(t)
			_, bifrostErr := provider.ChatCompletion(ctx, converseKeyWithBatchConfig(t, cfg), req)
			require.NotNil(t, bifrostErr)
			require.NotNil(t, bifrostErr.StatusCode, "%+v", bifrostErr.Error)
			assert.Equal(t, http.StatusForbidden, *bifrostErr.StatusCode)
			assert.Contains(t, bifrostErr.Error.Message, "cannot be checked")
			assert.Zero(t, hits.Load())
		})
	}
}

// A caller-written body can spell a member name with JSON escapes, in any case, or more than once,
// and AWS decodes all of those to the same s3Location. Each spelling is checked like the plain one.
func TestBedrockRestrictedCallerRawBodySpellingsOfS3Location(t *testing.T) {
	bodies := map[string]string{
		"escaped member name": `{"messages":[{"role":"user","content":[{"image":{"format":"png","source":{"s3Locatio\u006e":{"uri":"s3://caller-bucket/img.png"}}}}]}]}`,
		"other case":          `{"messages":[{"role":"user","content":[{"image":{"format":"png","source":{"S3LOCATION":{"uri":"s3://caller-bucket/img.png"}}}}]}]}`,
		"duplicate member":    `{"messages":[{"role":"user","content":[{"image":{"format":"png","source":{"s3Location":{"uri":"s3://team-files/ok.png"},"s3Location":{"uri":"s3://caller-bucket/img.png"}}}}]}]}`,
		"duplicate uri":       `{"messages":[{"role":"user","content":[{"image":{"format":"png","source":{"s3Location":{"uri":"s3://team-files/ok.png","uri":"s3://caller-bucket/img.png"}}}}]}]}`,
		"escaped uri value":   `{"messages":[{"role":"user","content":[{"image":{"format":"png","source":{"s3Location":{"uri":"s3:\/\/caller-bucket\/img.png"}}}}]}]}`,
		"s3Uri member":        `{"inputText":"x","s3Uri":"s3://caller-bucket/out/"}`,
	}
	for name, body := range bodies {
		t.Run(name, func(t *testing.T) {
			ctx := restrictedStorageCtx()
			ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, true)
			provider, hits := converseRecordingServer(t)
			key := converseKeyWithBatchConfig(t, `{"buckets":[{"bucket_name":"team-files"}]}`)
			_, bifrostErr := provider.ChatCompletion(ctx, key, &schemas.BifrostChatRequest{Provider: schemas.Bedrock, Model: "us.amazon.nova-pro-v1:0", RawRequestBody: []byte(body)})
			requireStorageRefusal(t, bifrostErr, "caller-bucket")
			assert.Zero(t, hits.Load())
		})
	}
	t.Run("listed location spelled with escapes: forwarded", func(t *testing.T) {
		ctx := restrictedStorageCtx()
		ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, true)
		provider, hits := converseRecordingServer(t)
		key := converseKeyWithBatchConfig(t, `{"buckets":[{"bucket_name":"team-files"}]}`)
		body := `{"messages":[{"role":"user","content":[{"text":"line\nbreak"},{"image":{"format":"png","source":{"s3Locatio\u006e":{"uri":"s3:\/\/team-files\/img.png"}}}}]}]}`
		_, bifrostErr := provider.ChatCompletion(ctx, key, &schemas.BifrostChatRequest{Provider: schemas.Bedrock, Model: "us.amazon.nova-pro-v1:0", RawRequestBody: []byte(body)})
		require.Nil(t, bifrostErr, "%+v", bifrostErr)
		assert.EqualValues(t, 1, hits.Load())
	})
}

// Streaming Converse sends the same s3Location sources as the unary call, so it follows the same
// rule and refuses before the stream is opened.
func TestBedrockRestrictedCallerConverseStreamS3Location(t *testing.T) {
	drain := func(stream chan *schemas.BifrostStreamChunk) {
		if stream == nil {
			return
		}
		timeout := time.After(5 * time.Second)
		for {
			select {
			case _, ok := <-stream:
				if !ok {
					return
				}
			case <-timeout:
				return
			}
		}
	}
	t.Run("restricted caller, key lists no bucket: 403 before the stream opens", func(t *testing.T) {
		provider, hits := converseRecordingServer(t)
		stream, bifrostErr := provider.ChatCompletionStream(restrictedStorageCtx(), noopPostHookRunner, nil, converseKeyWithBatchConfig(t, ""), converseS3MediaRequest("caller-bucket"))
		drain(stream)
		requireStorageRefusal(t, bifrostErr, "caller-bucket")
		assert.Zero(t, hits.Load())
	})
	t.Run("restricted caller, listed bucket: the stream opens", func(t *testing.T) {
		provider, hits := converseRecordingServer(t)
		stream, bifrostErr := provider.ChatCompletionStream(restrictedStorageCtx(), noopPostHookRunner, nil, converseKeyWithBatchConfig(t, `{"buckets":[{"bucket_name":"team-files","prefix":"uploads/"}]}`), converseS3MediaRequest("team-files"))
		drain(stream)
		assert.True(t, notStorageRefusal(bifrostErr), "%+v", bifrostErr)
		assert.EqualValues(t, 1, hits.Load())
	})
	t.Run("unrestricted caller, key lists no bucket: the stream opens", func(t *testing.T) {
		provider, hits := converseRecordingServer(t)
		stream, bifrostErr := provider.ChatCompletionStream(testBedrockCtx(), noopPostHookRunner, nil, converseKeyWithBatchConfig(t, ""), converseS3MediaRequest("caller-bucket"))
		drain(stream)
		assert.True(t, notStorageRefusal(bifrostErr), "%+v", bifrostErr)
		assert.EqualValues(t, 1, hits.Load())
	})
}

// novaS3ImageEmbeddingRequest is a Nova multimodal embedding of an s3:// image in bucket, which
// Bedrock sends as an s3Location source for AWS to read with the key's credentials.
func novaS3ImageEmbeddingRequest(bucket string) *schemas.BifrostEmbeddingRequest {
	return &schemas.BifrostEmbeddingRequest{
		Provider: schemas.Bedrock,
		Model:    "amazon.nova-2-multimodal-embeddings-v1:0",
		Input: []schemas.EmbeddingInputItem{{Content: schemas.EmbeddingContent{
			{Type: schemas.EmbeddingContentPartTypeImage, Image: &schemas.EmbeddingMediaPart{URL: schemas.Ptr("s3://" + bucket + "/uploads/img.png"), MIMEType: schemas.Ptr("image/png")}},
		}}},
	}
}

// Nova embeddings read s3:// media through s3Location, so they follow the storage rule too.
func TestBedrockRestrictedCallerNovaEmbeddingS3Location(t *testing.T) {
	t.Run("restricted caller, key lists no bucket: 403 before AWS", func(t *testing.T) {
		provider, hits := converseRecordingServer(t)
		_, bifrostErr := provider.Embedding(restrictedStorageCtx(), converseKeyWithBatchConfig(t, ""), novaS3ImageEmbeddingRequest("caller-bucket"))
		requireStorageRefusal(t, bifrostErr, "caller-bucket")
		assert.Zero(t, hits.Load())
	})
	t.Run("restricted caller, listed bucket outside the prefix: 403", func(t *testing.T) {
		provider, hits := converseRecordingServer(t)
		key := converseKeyWithBatchConfig(t, `{"buckets":[{"bucket_name":"team-files","prefix":"other/"}]}`)
		_, bifrostErr := provider.Embedding(restrictedStorageCtx(), key, novaS3ImageEmbeddingRequest("team-files"))
		requireStorageRefusal(t, bifrostErr, "team-files")
		assert.Zero(t, hits.Load())
	})
	for name, cfg := range map[string]string{"listed bucket and prefix": `{"buckets":[{"bucket_name":"team-files","prefix":"uploads/"}]}`, "allow_any_bucket": `{"allow_any_bucket":true}`} {
		t.Run("restricted caller, "+name+": sent", func(t *testing.T) {
			provider, hits := converseRecordingServer(t)
			bucket := "team-files"
			if name == "allow_any_bucket" {
				bucket = "caller-bucket"
			}
			_, bifrostErr := provider.Embedding(restrictedStorageCtx(), converseKeyWithBatchConfig(t, cfg), novaS3ImageEmbeddingRequest(bucket))
			assert.True(t, notStorageRefusal(bifrostErr), "%+v", bifrostErr)
			assert.EqualValues(t, 1, hits.Load())
		})
	}
	t.Run("unrestricted caller, key lists no bucket: sent", func(t *testing.T) {
		provider, hits := converseRecordingServer(t)
		_, bifrostErr := provider.Embedding(testBedrockCtx(), converseKeyWithBatchConfig(t, ""), novaS3ImageEmbeddingRequest("caller-bucket"))
		assert.True(t, notStorageRefusal(bifrostErr), "%+v", bifrostErr)
		assert.EqualValues(t, 1, hits.Load())
	})
}

// BatchResults takes a job ARN from the caller, and BatchList shows every job in the account, so
// the output location it resolves is caller input like any other. A restricted caller reads it only
// through a key that lists the location or allows any bucket; a key with no list refuses it before
// any S3 request is signed. Callers without the flag keep reading through any key.
func TestBedrockRestrictedCallerBatchResultsFollowsTheBucketList(t *testing.T) {
	const jobARN = "arn:aws:bedrock:us-east-1:123456789012:model-invocation-job/abc"
	newServer := func(t *testing.T) (*BedrockProvider, *atomic.Int64) {
		t.Helper()
		var s3Requests atomic.Int64
		ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.URL.Path, "/model-invocation-job/") {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"jobArn":"` + jobARN + `","status":"Completed","outputDataConfig":{"s3OutputDataConfig":{"s3Uri":"s3://job-output/out/"}},"inputDataConfig":{"s3InputDataConfig":{"s3Uri":"s3://job-output/in.jsonl"}}}`))
				return
			}
			s3Requests.Add(1)
			w.Header().Set("x-amz-bucket-region", "us-east-1")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`<Error><Code>NoSuchKey</Code><Message>none</Message></Error>`))
		}))
		t.Cleanup(ts.Close)
		return newTestProviderWithServer(t, ts), &s3Requests
	}
	request := &schemas.BifrostBatchResultsRequest{Provider: schemas.Bedrock, BatchID: jobARN}

	t.Run("restricted caller, key lists no bucket: refused, nothing read", func(t *testing.T) {
		provider, s3Requests := newServer(t)
		_, bifrostErr := provider.BatchResults(restrictedStorageCtx(), []schemas.Key{s3KeyWithBatchConfig(t, "open", "AKIAOPEN", "")}, request)
		requireStorageRefusal(t, bifrostErr, "job-output")
		assert.Zero(t, s3Requests.Load(), "the job's output was read with the key's credentials")
	})
	t.Run("restricted caller, key lists another bucket: refused, nothing read", func(t *testing.T) {
		provider, s3Requests := newServer(t)
		_, bifrostErr := provider.BatchResults(restrictedStorageCtx(), []schemas.Key{s3KeyWithBatchConfig(t, "listed", "AKIALIST", `{"buckets":[{"bucket_name":"team-batch"}]}`)}, request)
		requireStorageRefusal(t, bifrostErr, "job-output")
		assert.Zero(t, s3Requests.Load())
	})
	for name, cfg := range map[string]string{"key lists the output bucket": `{"buckets":[{"bucket_name":"job-output","prefix":"out/"}]}`, "key allows any bucket": `{"allow_any_bucket":true}`} {
		t.Run("restricted caller, "+name+": read", func(t *testing.T) {
			provider, s3Requests := newServer(t)
			_, bifrostErr := provider.BatchResults(restrictedStorageCtx(), []schemas.Key{s3KeyWithBatchConfig(t, "k", "AKIAKEY", cfg)}, request)
			assert.True(t, notStorageRefusal(bifrostErr), "%+v", bifrostErr)
			assert.NotZero(t, s3Requests.Load(), "the job's output was never read")
		})
	}
	t.Run("unrestricted caller, key lists no bucket: read", func(t *testing.T) {
		provider, s3Requests := newServer(t)
		_, bifrostErr := provider.BatchResults(testBedrockCtx(), []schemas.Key{s3KeyWithBatchConfig(t, "open", "AKIAOPEN", "")}, request)
		assert.True(t, notStorageRefusal(bifrostErr), "%+v", bifrostErr)
		assert.NotZero(t, s3Requests.Load(), "the job's output was never read")
	})
}

// Core asks the provider which keys allow a restricted caller's request before it picks one, so a
// request is not refused or served by the luck of a weighted pick. Every key kept allows every
// S3 location the request names; a request naming none keeps every key.
func TestBedrockCallerStorageKeys(t *testing.T) {
	provider := &BedrockProvider{}
	keys := []schemas.Key{
		s3KeyWithBatchConfig(t, "open", "AKIAOPEN", ""),
		s3KeyWithBatchConfig(t, "listed", "AKIALISTED", `{"buckets":[{"bucket_name":"team-files","prefix":"uploads/"}]}`),
		s3KeyWithBatchConfig(t, "opt-out", "AKIAOPTOUT", `{"allow_any_bucket":true}`),
	}
	ids := func(kept []schemas.Key) []string {
		var out []string
		for _, key := range kept {
			out = append(out, key.ID)
		}
		return out
	}
	chat := func(bucket string) *schemas.BifrostRequest {
		return &schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest, ChatRequest: converseS3MediaRequest(bucket)}
	}
	batch := &schemas.BifrostBatchCreateRequest{Provider: schemas.Bedrock, Model: schemas.Ptr("us.amazon.nova-pro-v1:0"), ExtraParams: map[string]any{"output_s3_uri": "s3://team-files/uploads/out/"},
		Requests: []schemas.BatchRequestItem{{CustomID: "r", Body: map[string]any{"image": map[string]any{"source": map[string]any{"s3Location": map[string]any{"uri": "s3://secret-bucket/img.png"}}}}}}}
	withInputFile := *batch
	withInputFile.InputFileID = "s3://team-files/uploads/in.jsonl"
	raw := converseS3MediaRequest("unused")
	raw.Input = nil
	raw.RawRequestBody = []byte(`{"messages":[{"role":"user","content":[{"image":{"format":"png","source":{"s3Location":{"uri":"s3://team-files/uploads/img.png"}}}}]}]}`)
	rawCtx := restrictedStorageCtx()
	rawCtx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, true)
	cases := map[string]struct {
		req  *schemas.BifrostRequest
		want []string
		ctx  *schemas.BifrostContext
	}{
		"chat naming a listed bucket":     {chat("team-files"), []string{"listed", "opt-out"}, nil},
		"chat naming an unlisted bucket":  {chat("caller-bucket"), []string{"opt-out"}, nil},
		"raw body naming a listed bucket": {&schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest, ChatRequest: raw}, []string{"listed", "opt-out"}, rawCtx},
		"raw body kept but not sent":      {&schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest, ChatRequest: raw}, []string{"open", "listed", "opt-out"}, nil},
		"file upload into the list": {&schemas.BifrostRequest{RequestType: schemas.FileUploadRequest, FileUploadRequest: &schemas.BifrostFileUploadRequest{Filename: "a.jsonl",
			StorageConfig: &schemas.FileStorageConfig{S3: &schemas.S3StorageConfig{Bucket: "team-files", Prefix: "uploads"}}}}, []string{"listed", "opt-out"}, nil},
		"batch whose record names an unlisted bucket": {&schemas.BifrostRequest{RequestType: schemas.BatchCreateRequest, BatchCreateRequest: batch}, []string{"opt-out"}, nil},
		"chat naming no location":                     {&schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest, ChatRequest: &schemas.BifrostChatRequest{Model: "m"}}, []string{"open", "listed", "opt-out"}, nil},
		// BatchCreate reads no inline record when input_file_id is set, so neither does selection.
		"batch with an input file ignores its records": {&schemas.BifrostRequest{RequestType: schemas.BatchCreateRequest, BatchCreateRequest: &withInputFile}, []string{"listed", "opt-out"}, nil},
		// The output is a folder: an output equal to the listed prefix without its slash keeps the key.
		"batch output equal to the listed prefix": {&schemas.BifrostRequest{RequestType: schemas.BatchCreateRequest, BatchCreateRequest: &schemas.BifrostBatchCreateRequest{Provider: schemas.Bedrock,
			InputFileID: "s3://team-files/uploads/in.jsonl", ExtraParams: map[string]any{"output_s3_uri": "s3://team-files/uploads"}}}, []string{"listed", "opt-out"}, nil},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx := tc.ctx
			if ctx == nil {
				ctx = restrictedStorageCtx()
			}
			assert.Equal(t, tc.want, ids(provider.CallerStorageKeys(ctx, tc.req, keys)))
		})
	}
}

// Key selection reads a request's locations the way signing does, so the pick never decides the
// answer: text and tool data that merely mention an s3:// URI choose nothing, while passthrough
// bodies, extra params merged into the body and media in tool results do. A body whose locations
// cannot be read keeps only the keys that allow any location, as signing would.
func TestBedrockCallerStorageKeysReadsWhatSigningReads(t *testing.T) {
	provider := &BedrockProvider{}
	keyA := s3KeyWithBatchConfig(t, "a", "AKIAA", `{"buckets":[{"bucket_name":"bucket-a"}]}`)
	keyB := s3KeyWithBatchConfig(t, "b", "AKIAB", `{"buckets":[{"bucket_name":"bucket-b"}]}`)
	optOut := s3KeyWithBatchConfig(t, "opt-out", "AKIAOPTOUT", `{"allow_any_bucket":true}`)
	keys := []schemas.Key{keyA, keyB, optOut}
	ids := func(kept []schemas.Key) []string {
		var out []string
		for _, key := range kept {
			out = append(out, key.ID)
		}
		return out
	}
	chat := func(blocks ...schemas.ChatContentBlock) *schemas.BifrostChatRequest {
		return &schemas.BifrostChatRequest{Provider: schemas.Bedrock, Model: "us.amazon.nova-pro-v1:0", Input: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentBlocks: blocks}}}}
	}
	text := func(t string) schemas.ChatContentBlock {
		return schemas.ChatContentBlock{Type: schemas.ChatContentBlockTypeText, Text: schemas.Ptr(t)}
	}
	image := func(url string) schemas.ChatContentBlock {
		return schemas.ChatContentBlock{Type: schemas.ChatContentBlockTypeImage, ImageURLStruct: &schemas.ChatInputImage{URL: url}}
	}
	toolResult := chat(image("s3://bucket-b/y.png"))
	toolResult.Input = append(toolResult.Input,
		schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant, ChatAssistantMessage: &schemas.ChatAssistantMessage{ToolCalls: []schemas.ChatAssistantMessageToolCall{{
			ID: schemas.Ptr("call-1"), Type: schemas.Ptr("function"), Function: schemas.ChatAssistantMessageToolCallFunction{Name: schemas.Ptr("save"), Arguments: "{}"}}}}},
		schemas.ChatMessage{Role: schemas.ChatMessageRoleTool, ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: schemas.Ptr("call-1")}, Content: &schemas.ChatMessageContent{
			ContentBlocks: []schemas.ChatContentBlock{text(`{"saved":"s3://bucket-a/x"}`)}}})
	withExtra := chat(text("hi"))
	withExtra.Params = &schemas.ChatParameters{ExtraParams: map[string]interface{}{"additionalModelRequestFields": map[string]interface{}{
		"video": map[string]interface{}{"source": map[string]interface{}{"s3Location": map[string]interface{}{"uri": "s3://bucket-a/v.mp4"}}}}}}
	rawCtx := restrictedStorageCtx()
	rawCtx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, true)
	mergeCtx := restrictedStorageCtx()
	mergeCtx.SetValue(schemas.BifrostContextKeyPassthroughExtraParams, true)
	unreadable := chat()
	unreadable.RawRequestBody = []byte(`{"messages":[{"content":[{"image":{"source":{"s3Location":"not-an-object"}}}]}]}`)
	cases := map[string]struct {
		ctx  *schemas.BifrostContext
		req  *schemas.BifrostRequest
		want []string
	}{
		"text that starts with an s3 uri chooses nothing":     {nil, &schemas.BifrostRequest{ChatRequest: chat(text("s3://bucket-a/x is where it lives"))}, []string{"a", "b", "opt-out"}},
		"a tool result mentioning a uri next to a real image": {nil, &schemas.BifrostRequest{ChatRequest: toolResult}, []string{"b", "opt-out"}},
		"a location in extra params merged into the body":     {mergeCtx, &schemas.BifrostRequest{ChatRequest: withExtra}, []string{"a", "opt-out"}},
		"a location in extra params that are not merged":      {nil, &schemas.BifrostRequest{ChatRequest: withExtra}, []string{"a", "b", "opt-out"}},
		"a passthrough agent file": {nil, &schemas.BifrostRequest{PassthroughRequest: &schemas.BifrostPassthroughRequest{Method: http.MethodPost,
			Body: []byte(`{"sessionState":{"files":[{"name":"f","source":{"sourceType":"S3","s3Location":{"uri":"s3://bucket-b/f.csv"}},"useCase":"CHAT"}]}}`)}}, []string{"b", "opt-out"}},
		"an unreadable raw body keeps the opt-out key only": {rawCtx, &schemas.BifrostRequest{ChatRequest: unreadable}, []string{"opt-out"}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx := tc.ctx
			if ctx == nil {
				ctx = restrictedStorageCtx()
			}
			assert.Equal(t, tc.want, ids(provider.CallerStorageKeys(ctx, tc.req, keys)))
		})
	}
}

// Selection reads exactly the media URLs the converters turn into s3Location: walking the
// converted body with the signing rule finds the same locations, for chat (messages and tool
// results), Responses (content and tool output) and Nova embeddings.
func TestBedrockTypedS3LocationsMatchTheConvertedBody(t *testing.T) {
	ctx := restrictedStorageCtx()
	walked := func(body any) []string {
		encoded, err := providerUtils.MarshalSorted(body)
		require.NoError(t, err)
		var uris []string
		require.Nil(t, providerUtils.CheckJSONStorageLocations(encoded, bedrockBodyStorageFields, false, func(uri string) *schemas.BifrostError {
			uris = append(uris, uri)
			return nil
		}))
		slices.Sort(uris)
		return uris
	}
	scanned := func(req *schemas.BifrostRequest) []string {
		uris, readable, _ := (&BedrockProvider{}).callerS3Locations(ctx, req, schemas.Key{}, nil, nil)
		require.True(t, readable)
		uris = slices.Clone(uris)
		slices.Sort(uris)
		return uris
	}
	chatReq := converseS3MediaRequest("team-files")
	chatReq.Input = append(chatReq.Input,
		schemas.ChatMessage{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{
			{Type: schemas.ChatContentBlockTypeText, Text: schemas.Ptr("s3://team-files/text-only")},
			{Type: schemas.ChatContentBlockTypeImage, ImageURLStruct: &schemas.ChatInputImage{URL: "s3://other/b.png"}},
			{Type: schemas.ChatContentBlockTypeImage, ImageURLStruct: &schemas.ChatInputImage{URL: "data:image/png;base64,iVBORw0KGgo="}},
		}}})
	converted, err := ToBedrockChatCompletionRequest(ctx, chatReq)
	require.NoError(t, err)
	assert.Equal(t, walked(converted), scanned(&schemas.BifrostRequest{ChatRequest: chatReq}), "chat")
	assert.NotEmpty(t, walked(converted))

	responsesReq := &schemas.BifrostResponsesRequest{Provider: schemas.Bedrock, Model: "us.amazon.nova-pro-v1:0", Input: []schemas.ResponsesMessage{{
		Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
		Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{
			{Type: schemas.ResponsesInputMessageContentBlockTypeText, Text: schemas.Ptr("s3://team-files/text-only")},
			{Type: schemas.ResponsesInputMessageContentBlockTypeImage, ResponsesInputMessageContentBlockImage: &schemas.ResponsesInputMessageContentBlockImage{ImageURL: schemas.Ptr("s3://team-files/r.png")}},
			{Type: schemas.ResponsesInputMessageContentBlockTypeFile, ResponsesInputMessageContentBlockFile: &schemas.ResponsesInputMessageContentBlockFile{FileURL: schemas.Ptr("s3://team-files/r.pdf"), Filename: schemas.Ptr("r.pdf")}},
		}},
	}}}
	convertedResponses, err := ToBedrockResponsesRequest(ctx, responsesReq)
	require.NoError(t, err)
	assert.Equal(t, walked(convertedResponses), scanned(&schemas.BifrostRequest{ResponsesRequest: responsesReq}), "responses")
	assert.Len(t, walked(convertedResponses), 2)

	embeddingReq := &schemas.BifrostEmbeddingRequest{Provider: schemas.Bedrock, Model: "amazon.nova-2-multimodal-embeddings-v1:0", Input: []schemas.EmbeddingInputItem{{
		Content: schemas.EmbeddingContent{{Type: schemas.EmbeddingContentPartTypeImage, Image: &schemas.EmbeddingMediaPart{URL: schemas.Ptr("s3://team-files/e.png"), MIMEType: schemas.Ptr("image/png")}}},
	}}}
	convertedEmbedding, err := ToBedrockNovaEmbeddingRequest(embeddingReq)
	require.NoError(t, err)
	assert.Equal(t, walked(convertedEmbedding), scanned(&schemas.BifrostRequest{EmbeddingRequest: embeddingReq}), "embedding")
	assert.Len(t, walked(convertedEmbedding), 1)
}

// Selection reads the locations of the body signing checks, built by the same code: token counts
// (the CountTokens envelope), tool-result media restored from the Bedrock envelope, chat blocks
// dispatched by their type, extra params merged by the passthrough rules (a merged value replaces
// the typed field it lands on, and an entry that cannot be encoded is skipped on its own), and
// request field paths promoted with or without the merge. Every case compares selection with a
// walk of the real body, then checks the keys kept.
func TestBedrockCallerStorageKeysReadTheSignedBody(t *testing.T) {
	provider := &BedrockProvider{}
	keys := []schemas.Key{
		s3KeyWithBatchConfig(t, "a", "AKIAA", `{"buckets":[{"bucket_name":"bucket-a"}]}`),
		s3KeyWithBatchConfig(t, "b", "AKIAB", `{"buckets":[{"bucket_name":"bucket-b"}]}`),
		s3KeyWithBatchConfig(t, "opt-out", "AKIAOPTOUT", `{"allow_any_bucket":true}`),
	}
	merging := func() *schemas.BifrostContext {
		ctx := restrictedStorageCtx()
		ctx.SetValue(schemas.BifrostContextKeyPassthroughExtraParams, true)
		return ctx
	}
	walked := func(body []byte) []string {
		var uris []string
		require.Nil(t, providerUtils.CheckJSONStorageLocations(body, bedrockBodyStorageFields, false, func(uri string) *schemas.BifrostError {
			uris = append(uris, strings.Clone(uri))
			return nil
		}))
		slices.Sort(uris)
		return uris
	}
	image := func(bucket string) map[string]any {
		return map[string]any{"image": map[string]any{"format": "png", "source": map[string]any{"s3Location": map[string]any{"uri": "s3://" + bucket + "/i.png"}}}}
	}
	responses := func(input ...schemas.ResponsesMessage) *schemas.BifrostResponsesRequest {
		return &schemas.BifrostResponsesRequest{Provider: schemas.Bedrock, Model: "us.amazon.nova-pro-v1:0", Input: input}
	}
	imageMessage := responses(schemas.ResponsesMessage{Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
		Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{
			{Type: schemas.ResponsesInputMessageContentBlockTypeImage, ResponsesInputMessageContentBlockImage: &schemas.ResponsesInputMessageContentBlockImage{ImageURL: schemas.Ptr("s3://bucket-a/i.png")}}}}})
	envelope := `{"` + bedrockToolResultEnvelopeKey + `":[{"video":{"format":"mp4","source":{"s3Location":{"uri":"s3://bucket-b/v.mp4"}}}}]}`
	toolVideo := responses(
		schemas.ResponsesMessage{Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("look")}},
		schemas.ResponsesMessage{Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall), Status: schemas.Ptr("completed"),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{CallID: schemas.Ptr("call-1"), Name: schemas.Ptr("fetch"), Arguments: schemas.Ptr("{}")}},
		schemas.ResponsesMessage{Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput), Status: schemas.Ptr("completed"),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{CallID: schemas.Ptr("call-1"), Output: &schemas.ResponsesToolMessageOutputStruct{ResponsesToolCallOutputStr: schemas.Ptr(envelope)}}},
	)
	chat := func(extra map[string]any) *schemas.BifrostChatRequest {
		req := converseS3MediaRequest("bucket-a")
		req.Params = &schemas.ChatParameters{ExtraParams: extra}
		return req
	}
	chatBody := func(ctx *schemas.BifrostContext, req *schemas.BifrostChatRequest) []byte {
		body, bifrostErr := providerUtils.CheckContextAndGetRequestBody(ctx, req, func() (*BedrockConverseRequest, error) { return ToBedrockChatCompletionRequest(ctx, req) })
		require.Nil(t, bifrostErr)
		return body
	}
	embedding := func(extra map[string]any) *schemas.BifrostEmbeddingRequest {
		return &schemas.BifrostEmbeddingRequest{Provider: schemas.Bedrock, Model: "amazon.nova-2-multimodal-embeddings-v1:0", Params: &schemas.EmbeddingParameters{ExtraParams: extra},
			Input: []schemas.EmbeddingInputItem{{Content: schemas.EmbeddingContent{{Type: schemas.EmbeddingContentPartTypeImage,
				Image: &schemas.EmbeddingMediaPart{URL: schemas.Ptr("s3://bucket-a/e.png"), MIMEType: schemas.Ptr("image/png")}}}}}}
	}
	embeddingBody := func(ctx *schemas.BifrostContext, req *schemas.BifrostEmbeddingRequest) []byte {
		body, bifrostErr := providerUtils.CheckContextAndGetRequestBody(ctx, req, func() (*BedrockNovaEmbeddingRequest, error) { return ToBedrockNovaEmbeddingRequest(req) })
		require.Nil(t, bifrostErr)
		return body
	}
	countBody := func(ctx *schemas.BifrostContext, req *schemas.BifrostResponsesRequest) []byte {
		body, err := provider.buildCountTokensBody(ctx, req)
		require.NoError(t, err)
		return body
	}
	responsesBody := func(ctx *schemas.BifrostContext, req *schemas.BifrostResponsesRequest) []byte {
		body, bifrostErr := providerUtils.CheckContextAndGetRequestBody(ctx, req, func() (*BedrockConverseRequest, error) { return ToBedrockResponsesRequest(ctx, req) })
		require.Nil(t, bifrostErr)
		return body
	}
	withSystem := func(role schemas.ChatMessageRole, bucket string, at int, req *schemas.BifrostChatRequest) *schemas.BifrostChatRequest {
		system := schemas.ChatMessage{Role: role, Content: &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{
			{Type: schemas.ChatContentBlockTypeText, Text: schemas.Ptr("be brief")},
			{Type: schemas.ChatContentBlockTypeImage, ImageURLStruct: &schemas.ChatInputImage{URL: "s3://" + bucket + "/system.png"}},
		}}}
		req.Input = slices.Insert(req.Input, at, system)
		return req
	}
	responsesSystem := func(bucket string, input ...schemas.ResponsesMessage) *schemas.BifrostResponsesRequest {
		system := schemas.ResponsesMessage{Role: schemas.Ptr(schemas.ResponsesInputMessageRoleSystem), Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{
			{Type: schemas.ResponsesInputMessageContentBlockTypeText, Text: schemas.Ptr("be brief")},
			{Type: schemas.ResponsesInputMessageContentBlockTypeImage, ResponsesInputMessageContentBlockImage: &schemas.ResponsesInputMessageContentBlockImage{ImageURL: schemas.Ptr("s3://" + bucket + "/system.png")}},
		}}}
		return responses(append([]schemas.ResponsesMessage{system}, input...)...)
	}
	rerank := func(extra map[string]any) *schemas.BifrostRerankRequest {
		return &schemas.BifrostRerankRequest{Provider: schemas.Bedrock, Model: "cohere.rerank-v3-5:0", Query: "q",
			Documents: []schemas.RerankDocument{{Text: "d"}}, Params: &schemas.RerankParameters{ExtraParams: extra}}
	}
	rerankBody := func(ctx *schemas.BifrostContext, req *schemas.BifrostRerankRequest) []byte {
		body, bifrostErr := providerUtils.CheckContextAndGetRequestBody(ctx, req, func() (*BedrockRerankRequest, error) {
			return ToBedrockRerankRequest(req, "arn:aws:bedrock:us-east-1::foundation-model/cohere.rerank-v3-5:0")
		})
		require.Nil(t, bifrostErr)
		return body
	}
	rerankSource := func(bucket string) map[string]any {
		return map[string]any{"source": map[string]any{"s3Location": map[string]any{"uri": "s3://" + bucket + "/r.json"}}}
	}
	type tc struct {
		ctx    *schemas.BifrostContext
		req    *schemas.BifrostRequest
		signed func(*schemas.BifrostContext) []byte
		want   []string
	}
	cases := map[string]func() tc{
		"a raw merged embedding setting keeps the typed source": func() tc {
			req := embedding(map[string]any{"singleEmbeddingParams": json.RawMessage(`{"embeddingDimension":256}`)})
			return tc{merging(), &schemas.BifrostRequest{EmbeddingRequest: req}, func(ctx *schemas.BifrostContext) []byte { return embeddingBody(ctx, req) }, []string{"a", "opt-out"}}
		},
		"a raw merged embedding source replaces the typed one": func() tc {
			req := embedding(map[string]any{"singleEmbeddingParams": json.RawMessage(`{"image":{"source":{"s3Location":{"uri":"s3://bucket-b/e.png"}}}}`)})
			return tc{merging(), &schemas.BifrostRequest{EmbeddingRequest: req}, func(ctx *schemas.BifrostContext) []byte { return embeddingBody(ctx, req) }, []string{"b", "opt-out"}}
		},
		"a merged embedding image holding a raw source replaces the typed one": func() tc {
			req := embedding(map[string]any{"singleEmbeddingParams": map[string]any{"image": json.RawMessage(`{"source":{"s3Location":{"uri":"s3://bucket-b/e.png"}}}`)}})
			return tc{merging(), &schemas.BifrostRequest{EmbeddingRequest: req}, func(ctx *schemas.BifrostContext) []byte { return embeddingBody(ctx, req) }, []string{"b", "opt-out"}}
		},
		"a raw embedding setting is not sent without the merge": func() tc {
			req := embedding(map[string]any{"singleEmbeddingParams": json.RawMessage(`{"image":{"source":{"s3Location":{"uri":"s3://bucket-b/e.png"}}}}`)})
			return tc{restrictedStorageCtx(), &schemas.BifrostRequest{EmbeddingRequest: req}, func(ctx *schemas.BifrostContext) []byte { return embeddingBody(ctx, req) }, []string{"a", "opt-out"}}
		},
		"a leading system image is not sent": func() tc {
			req := withSystem(schemas.ChatMessageRoleSystem, "bucket-b", 0, converseS3MediaRequest("bucket-a"))
			return tc{restrictedStorageCtx(), &schemas.BifrostRequest{ChatRequest: req}, func(ctx *schemas.BifrostContext) []byte { return chatBody(ctx, req) }, []string{"a", "opt-out"}}
		},
		"a mid-conversation developer image is not sent": func() tc {
			req := withSystem(schemas.ChatMessageRoleDeveloper, "bucket-b", 1, converseS3MediaRequest("bucket-a"))
			return tc{restrictedStorageCtx(), &schemas.BifrostRequest{ChatRequest: req}, func(ctx *schemas.BifrostContext) []byte { return chatBody(ctx, req) }, []string{"a", "opt-out"}}
		},
		"a sole system message is sent as a user turn with its image": func() tc {
			req := converseS3MediaRequest("bucket-a")
			req.Input = nil
			req = withSystem(schemas.ChatMessageRoleSystem, "bucket-b", 0, req)
			return tc{restrictedStorageCtx(), &schemas.BifrostRequest{ChatRequest: req}, func(ctx *schemas.BifrostContext) []byte { return chatBody(ctx, req) }, []string{"b", "opt-out"}}
		},
		"a tool result image is sent": func() tc {
			req := converseS3MediaRequest("bucket-a")
			req.Input = append(req.Input,
				schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant, ChatAssistantMessage: &schemas.ChatAssistantMessage{ToolCalls: []schemas.ChatAssistantMessageToolCall{{
					ID: schemas.Ptr("call-1"), Type: schemas.Ptr("function"), Function: schemas.ChatAssistantMessageToolCallFunction{Name: schemas.Ptr("fetch"), Arguments: "{}"}}}}},
				schemas.ChatMessage{Role: schemas.ChatMessageRoleTool, ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: schemas.Ptr("call-1")},
					Content: &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{
						{Type: schemas.ChatContentBlockTypeImage, ImageURLStruct: &schemas.ChatInputImage{URL: "s3://bucket-b/tool.png"}},
					}}})
			return tc{restrictedStorageCtx(), &schemas.BifrostRequest{ChatRequest: req}, func(ctx *schemas.BifrostContext) []byte { return chatBody(ctx, req) }, []string{"opt-out"}}
		},
		"a tool result file is not sent": func() tc {
			req := converseS3MediaRequest("bucket-a")
			req.Input = append(req.Input,
				schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant, ChatAssistantMessage: &schemas.ChatAssistantMessage{ToolCalls: []schemas.ChatAssistantMessageToolCall{{
					ID: schemas.Ptr("call-1"), Type: schemas.Ptr("function"), Function: schemas.ChatAssistantMessageToolCallFunction{Name: schemas.Ptr("fetch"), Arguments: "{}"}}}}},
				schemas.ChatMessage{Role: schemas.ChatMessageRoleTool, ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: schemas.Ptr("call-1")},
					Content: &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{
						{Type: schemas.ChatContentBlockTypeText, Text: schemas.Ptr("done")},
						{Type: schemas.ChatContentBlockTypeFile, File: &schemas.ChatInputFile{Filename: schemas.Ptr("t.pdf"), FileURL: schemas.Ptr("s3://bucket-b/t.pdf")}},
					}}})
			return tc{restrictedStorageCtx(), &schemas.BifrostRequest{ChatRequest: req}, func(ctx *schemas.BifrostContext) []byte { return chatBody(ctx, req) }, []string{"a", "opt-out"}}
		},
		"a leading responses system image is not sent": func() tc {
			req := responsesSystem("bucket-b", imageMessage.Input...)
			return tc{restrictedStorageCtx(), &schemas.BifrostRequest{ResponsesRequest: req}, func(ctx *schemas.BifrostContext) []byte { return responsesBody(ctx, req) }, []string{"a", "opt-out"}}
		},
		"a leading token count system image is not sent": func() tc {
			req := responsesSystem("bucket-b", imageMessage.Input...)
			return tc{restrictedStorageCtx(), &schemas.BifrostRequest{RequestType: schemas.CountTokensRequest, CountTokensRequest: req},
				func(ctx *schemas.BifrostContext) []byte { return countBody(ctx, req) }, []string{"a", "opt-out"}}
		},
		"a sole responses system message is sent with its image": func() tc {
			req := responsesSystem("bucket-b")
			return tc{restrictedStorageCtx(), &schemas.BifrostRequest{ResponsesRequest: req}, func(ctx *schemas.BifrostContext) []byte { return responsesBody(ctx, req) }, []string{"b", "opt-out"}}
		},
		"rerank extras are sent without the merge": func() tc {
			req := rerank(map[string]any{"source": rerankSource("bucket-b")["source"]})
			return tc{restrictedStorageCtx(), &schemas.BifrostRequest{RerankRequest: req}, func(ctx *schemas.BifrostContext) []byte { return rerankBody(ctx, req) }, []string{"b", "opt-out"}}
		},
		"rerank extras are sent with the merge": func() tc {
			req := rerank(rerankSource("bucket-a"))
			return tc{merging(), &schemas.BifrostRequest{RerankRequest: req}, func(ctx *schemas.BifrostContext) []byte { return rerankBody(ctx, req) }, []string{"a", "opt-out"}}
		},
		"rerank with no extras names no location": func() tc {
			req := rerank(nil)
			return tc{restrictedStorageCtx(), &schemas.BifrostRequest{RerankRequest: req}, func(ctx *schemas.BifrostContext) []byte { return rerankBody(ctx, req) }, []string{"a", "b", "opt-out"}}
		},
		"a token count with a listed image": func() tc {
			return tc{restrictedStorageCtx(), &schemas.BifrostRequest{RequestType: schemas.CountTokensRequest, CountTokensRequest: imageMessage},
				func(ctx *schemas.BifrostContext) []byte { return countBody(ctx, imageMessage) }, []string{"a", "opt-out"}}
		},
		"a token count with tool-result video restored from the envelope": func() tc {
			return tc{restrictedStorageCtx(), &schemas.BifrostRequest{RequestType: schemas.CountTokensRequest, CountTokensRequest: toolVideo},
				func(ctx *schemas.BifrostContext) []byte { return countBody(ctx, toolVideo) }, []string{"b", "opt-out"}}
		},
		"a response with tool-result video restored from the envelope": func() tc {
			return tc{restrictedStorageCtx(), &schemas.BifrostRequest{RequestType: schemas.ResponsesRequest, ResponsesRequest: toolVideo},
				func(ctx *schemas.BifrostContext) []byte { return responsesBody(ctx, toolVideo) }, []string{"b", "opt-out"}}
		},
		"merged messages replace the typed image with text": func() tc {
			req := chat(map[string]any{"messages": []any{map[string]any{"role": "user", "content": []any{map[string]any{"text": "hi"}}}}})
			return tc{merging(), &schemas.BifrostRequest{ChatRequest: req}, func(ctx *schemas.BifrostContext) []byte { return chatBody(ctx, req) }, []string{"a", "b", "opt-out"}}
		},
		"merged messages replace the typed image with their own": func() tc {
			req := chat(map[string]any{"messages": []any{map[string]any{"role": "user", "content": []any{image("bucket-b")}}}})
			return tc{merging(), &schemas.BifrostRequest{ChatRequest: req}, func(ctx *schemas.BifrostContext) []byte { return chatBody(ctx, req) }, []string{"b", "opt-out"}}
		},
		"extra params are not sent without the merge": func() tc {
			req := chat(map[string]any{"messages": []any{map[string]any{"role": "user", "content": []any{image("bucket-b")}}}})
			return tc{restrictedStorageCtx(), &schemas.BifrostRequest{ChatRequest: req}, func(ctx *schemas.BifrostContext) []byte { return chatBody(ctx, req) }, []string{"a", "opt-out"}}
		},
		"a merged embedding source replaces the typed one": func() tc {
			req := embedding(map[string]any{"singleEmbeddingParams": map[string]any{"image": map[string]any{"source": map[string]any{"s3Location": map[string]any{"uri": "s3://bucket-b/e.png"}}}}})
			return tc{merging(), &schemas.BifrostRequest{EmbeddingRequest: req}, func(ctx *schemas.BifrostContext) []byte { return embeddingBody(ctx, req) }, []string{"b", "opt-out"}}
		},
		"a merged embedding setting keeps the typed source": func() tc {
			req := embedding(map[string]any{"singleEmbeddingParams": map[string]any{"embeddingDimension": 256}})
			return tc{merging(), &schemas.BifrostRequest{EmbeddingRequest: req}, func(ctx *schemas.BifrostContext) []byte { return embeddingBody(ctx, req) }, []string{"a", "opt-out"}}
		},
		"merged messages that cannot be encoded keep the typed image": func() tc {
			req := chat(map[string]any{"messages": func() {}})
			return tc{merging(), &schemas.BifrostRequest{ChatRequest: req}, func(ctx *schemas.BifrostContext) []byte { return chatBody(ctx, req) }, []string{"a", "opt-out"}}
		},
		"merged messages are sent next to an extra that cannot be encoded": func() tc {
			req := chat(map[string]any{"messages": []any{map[string]any{"role": "user", "content": []any{image("bucket-b")}}}, "callback": func() {}})
			return tc{merging(), &schemas.BifrostRequest{ChatRequest: req}, func(ctx *schemas.BifrostContext) []byte { return chatBody(ctx, req) }, []string{"b", "opt-out"}}
		},
		"a file block sends its file even when an image field is set": func() tc {
			req := converseS3MediaRequest("bucket-a")
			req.Input[0].Content.ContentBlocks = []schemas.ChatContentBlock{{Type: schemas.ChatContentBlockTypeFile,
				File:           &schemas.ChatInputFile{Filename: schemas.Ptr("doc.pdf"), FileURL: schemas.Ptr("s3://bucket-a/f.pdf")},
				ImageURLStruct: &schemas.ChatInputImage{URL: "s3://bucket-b/unused.png"}}}
			return tc{restrictedStorageCtx(), &schemas.BifrostRequest{ChatRequest: req}, func(ctx *schemas.BifrostContext) []byte { return chatBody(ctx, req) }, []string{"a", "opt-out"}}
		},
		"additional model request field paths are sent without the merge": func() tc {
			req := converseS3MediaRequest("bucket-a")
			req.Params = &schemas.ChatParameters{ExtraParams: map[string]any{"additionalModelRequestFieldPaths": map[string]any{"reference": rerankSource("bucket-b")}}}
			return tc{restrictedStorageCtx(), &schemas.BifrostRequest{ChatRequest: req}, func(ctx *schemas.BifrostContext) []byte { return chatBody(ctx, req) }, []string{"opt-out"}}
		},
	}
	for name, build := range cases {
		t.Run(name, func(t *testing.T) {
			c := build()
			uris, readable, built := provider.callerS3Locations(c.ctx, c.req, keys[0], nil, nil)
			require.True(t, readable)
			require.True(t, built, "the request converts to a body")
			slices.Sort(uris)
			assert.Equal(t, walked(c.signed(c.ctx)), uris, "selection and signing read different locations")
			var kept []string
			for _, key := range provider.CallerStorageKeys(c.ctx, c.req, keys) {
				kept = append(kept, key.ID)
			}
			assert.Equal(t, c.want, kept)
		})
	}
}

// Two keys that list the same buckets but run batch jobs as different roles are told apart by the
// role a restricted caller names, so the pick never draws the key whose role refuses the job. With
// no role named both stay; a role neither key runs keeps none, and signing refuses the request.
func TestBedrockCallerStorageKeysMatchTheRequestedBatchRole(t *testing.T) {
	provider := &BedrockProvider{}
	withRole := func(id, role string) schemas.Key {
		key := s3KeyWithBatchConfig(t, id, "AKIA"+strings.ToUpper(id), `{"buckets":[{"bucket_name":"team-batch"}]}`)
		key.BedrockKeyConfig.BatchRoleARN = schemas.NewSecretVar(role)
		return key
	}
	keys := []schemas.Key{withRole("first", "arn:aws:iam::123456789012:role/first"), withRole("second", "arn:aws:iam::123456789012:role/second")}
	batch := func(role string) *schemas.BifrostRequest {
		extra := map[string]any{"output_s3_uri": "s3://team-batch/out/"}
		if role != "" {
			extra["role_arn"] = role
		}
		return &schemas.BifrostRequest{RequestType: schemas.BatchCreateRequest, BatchCreateRequest: &schemas.BifrostBatchCreateRequest{
			Provider: schemas.Bedrock, Model: schemas.Ptr("us.amazon.nova-pro-v1:0"), InputFileID: "s3://team-batch/in.jsonl", ExtraParams: extra}}
	}
	cases := map[string]struct {
		role string
		want []string
	}{
		"the first key's role":  {"arn:aws:iam::123456789012:role/first", []string{"first"}},
		"the second key's role": {"arn:aws:iam::123456789012:role/second", []string{"second"}},
		"no role named":         {"", []string{"first", "second"}},
		"a role no key runs":    {"arn:aws:iam::123456789012:role/other", nil},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			var kept []string
			for _, key := range provider.CallerStorageKeys(restrictedStorageCtx(), batch(c.role), keys) {
				kept = append(kept, key.ID)
			}
			assert.Equal(t, c.want, kept)
		})
	}
}

// Selection builds no body when it cannot change the pool: keys that allow the same locations,
// however large the inline input. Otherwise it converts the request once per distinct key alias
// for the keys that do not allow any location (see BenchmarkBedrockCallerStorageKeys).
func TestBedrockCallerStorageKeysAllocatesNothingWhenThePoolStays(t *testing.T) {
	provider := &BedrockProvider{}
	listed := `{"buckets":[{"bucket_name":"team-files"}]}`
	same := []schemas.Key{s3KeyWithBatchConfig(t, "a", "AKIAA", listed), s3KeyWithBatchConfig(t, "b", "AKIAB", listed)}
	big := "data:image/png;base64," + strings.Repeat("A", 512<<10)
	inline := &schemas.BifrostRequest{ChatRequest: &schemas.BifrostChatRequest{Model: "us.amazon.nova-pro-v1:0", Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser,
		Content: &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{{Type: schemas.ChatContentBlockTypeImage, ImageURLStruct: &schemas.ChatInputImage{URL: big}}}}}}}}
	ctx := restrictedStorageCtx()
	assert.Zero(t, testing.AllocsPerRun(20, func() { provider.CallerStorageKeys(ctx, inline, same) }), "large inline input, every key allows the same")
	located := &schemas.BifrostRequest{ChatRequest: converseS3MediaRequest("team-files")}
	assert.Zero(t, testing.AllocsPerRun(20, func() { provider.CallerStorageKeys(ctx, located, same) }), "a location, every key allows the same")
}

// Keys whose aliases resolve the requested model differently send different bodies, so each alias
// gets its own view: two keys aliasing the model to Nova embeddings share one, and a key with no
// alias sends a model no converter takes. That key cannot build the body, so while another key
// builds it and allows its locations, the pick keeps only the keys that can.
func TestBedrockCallerStorageKeysReadEachAliasBody(t *testing.T) {
	provider := &BedrockProvider{}
	aliased := func(id, buckets string, alias bool) schemas.Key {
		key := s3KeyWithBatchConfig(t, id, "AKIA"+strings.ToUpper(id), buckets)
		if alias {
			key.Aliases = schemas.KeyAliases{"team-embed": {ModelID: "amazon.nova-2-multimodal-embeddings-v1:0"}}
		}
		return key
	}
	keys := []schemas.Key{
		aliased("a", `{"buckets":[{"bucket_name":"bucket-a"}]}`, true),
		aliased("b", `{"buckets":[{"bucket_name":"bucket-b"}]}`, true),
		aliased("c", `{"buckets":[{"bucket_name":"bucket-b"}]}`, false),
	}
	req := &schemas.BifrostRequest{EmbeddingRequest: &schemas.BifrostEmbeddingRequest{Provider: schemas.Bedrock, Model: "team-embed",
		Input: []schemas.EmbeddingInputItem{{Content: schemas.EmbeddingContent{{Type: schemas.EmbeddingContentPartTypeImage,
			Image: &schemas.EmbeddingMediaPart{URL: schemas.Ptr("s3://bucket-a/e.png"), MIMEType: schemas.Ptr("image/png")}}}}}}}
	var kept []string
	for _, key := range provider.CallerStorageKeys(restrictedStorageCtx(), req, keys) {
		kept = append(kept, key.ID)
	}
	assert.Equal(t, []string{"a"}, kept)
}

// Two keys can alias one model to different embedding families, so the same request builds a body
// for one and fails to convert for the other (a URL-only S3 image is read by Nova, while Titan
// takes only inline bytes). A key that cannot build the body would fail the attempt with a local
// 400 no other key retries, so while some key builds the body and allows its locations, the keys
// that cannot are dropped. When no key both builds and allows the body, the pool is narrowed by
// locations alone, as before, and the provider's own error answers the request.
func TestBedrockCallerStorageKeysPreferKeysThatBuildTheBody(t *testing.T) {
	provider := &BedrockProvider{}
	aliased := func(id, bucket, modelID string) schemas.Key {
		key := s3KeyWithBatchConfig(t, id, "AKIA"+strings.ToUpper(id), `{"buckets":[{"bucket_name":"`+bucket+`"}]}`)
		key.Aliases = schemas.KeyAliases{"team-embed": {ModelID: modelID}}
		return key
	}
	const nova, titan = "amazon.nova-2-multimodal-embeddings-v1:0", "amazon.titan-embed-image-v1"
	// A key that allows any location is never converted for, so its alias (a third family) is not
	// previewed and the key stays whether or not that alias could build the body.
	anyBucket := s3KeyWithBatchConfig(t, "any", "AKIAANY", `{"allow_any_bucket":true}`)
	anyBucket.Aliases = schemas.KeyAliases{"team-embed": {ModelID: "cohere.embed-v4:0"}}
	s3Image := []schemas.EmbeddingInputItem{{Content: schemas.EmbeddingContent{{Type: schemas.EmbeddingContentPartTypeImage,
		Image: &schemas.EmbeddingMediaPart{URL: schemas.Ptr("s3://bucket-a/e.png"), MIMEType: schemas.Ptr("image/png")}}}}}
	text := []schemas.EmbeddingInputItem{{Content: schemas.EmbeddingContent{{Type: schemas.EmbeddingContentPartTypeText, Text: schemas.Ptr("hello")}}}}
	cases := map[string]struct {
		keys  []schemas.Key
		input []schemas.EmbeddingInputItem
		want  []string
	}{
		"one key builds and allows, the other cannot build": {
			[]schemas.Key{aliased("nova", "bucket-a", nova), aliased("titan", "bucket-z", titan)}, s3Image, []string{"nova"}},
		"the key that cannot build comes first": {
			[]schemas.Key{aliased("titan", "bucket-z", titan), aliased("nova", "bucket-a", nova)}, s3Image, []string{"nova"}},
		"no key builds the body": {
			[]schemas.Key{aliased("titan-a", "bucket-a", titan), aliased("titan-z", "bucket-z", titan)}, s3Image, []string{"titan-a", "titan-z"}},
		"the key that builds refuses the location": {
			[]schemas.Key{aliased("nova", "bucket-z", nova), aliased("titan", "bucket-a", titan)}, s3Image, []string{"titan"}},
		"a key that allows any location stays without a preview of its alias": {
			[]schemas.Key{aliased("nova", "bucket-a", nova), anyBucket, aliased("titan", "bucket-z", titan)}, s3Image, []string{"nova", "any"}},
		"every key builds a body that names no location": {
			[]schemas.Key{aliased("nova", "bucket-a", nova), aliased("titan", "bucket-z", titan)}, text, []string{"nova", "titan"}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			req := &schemas.BifrostRequest{EmbeddingRequest: &schemas.BifrostEmbeddingRequest{Provider: schemas.Bedrock, Model: "team-embed", Input: c.input}}
			var kept []string
			for _, key := range provider.CallerStorageKeys(restrictedStorageCtx(), req, c.keys) {
				kept = append(kept, key.ID)
			}
			assert.Equal(t, c.want, kept)
		})
	}
}

// Key selection reads the storage locations of the body each key would sign, but an http(s) image
// or document is never a storage location, so selection does not download it: the fetch happens
// once, in the attempt, under the request's context. The s3:// sources beside it are still read.
func TestBedrockCallerStorageKeysFetchNoRemoteMedia(t *testing.T) {
	var hits atomic.Int32
	proxy := proxytest.ForwardProxy(t, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if strings.HasSuffix(r.URL.Path, ".pdf") {
			w.Header().Set("Content-Type", "application/pdf")
		} else {
			w.Header().Set("Content-Type", "image/png")
		}
		_, _ = w.Write([]byte("DATA"))
	})
	ctx := restrictedStorageCtx()
	ctx.SetValue(schemas.BifrostContextKeyProviderProxyConfig, &schemas.ProxyConfig{Type: schemas.HTTPProxy, URL: schemas.NewSecretVar(proxy.URL)})
	listed := converseKeyWithBatchConfig(t, `{"buckets":[{"bucket_name":"team-files"}]}`)
	listed.ID = "listed"
	keys := []schemas.Key{{ID: "open", BedrockKeyConfig: &schemas.BedrockKeyConfig{}}, listed}
	remote := []schemas.ChatContentBlock{
		{Type: schemas.ChatContentBlockTypeImage, ImageURLStruct: &schemas.ChatInputImage{URL: "http://203.0.113.10/img.png"}},
		{Type: schemas.ChatContentBlockTypeFile, File: &schemas.ChatInputFile{Filename: schemas.Ptr("remote.pdf"), FileURL: schemas.Ptr("http://203.0.113.10/doc.pdf")}},
	}
	chat := converseS3MediaRequest("team-files")
	chat.Input[0].Content.ContentBlocks = append(chat.Input[0].Content.ContentBlocks, remote...)
	responses := &schemas.BifrostResponsesRequest{Provider: schemas.Bedrock, Model: "us.amazon.nova-pro-v1:0", Input: []schemas.ResponsesMessage{{
		Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{
			{Type: schemas.ResponsesInputMessageContentBlockTypeImage, ResponsesInputMessageContentBlockImage: &schemas.ResponsesInputMessageContentBlockImage{ImageURL: schemas.Ptr("http://203.0.113.10/img.png")}},
			{Type: schemas.ResponsesInputMessageContentBlockTypeImage, ResponsesInputMessageContentBlockImage: &schemas.ResponsesInputMessageContentBlockImage{ImageURL: schemas.Ptr("s3://caller-bucket/img.png")}},
		}}}}}
	for name, c := range map[string]struct {
		req  *schemas.BifrostRequest
		want []string
	}{
		"chat":      {&schemas.BifrostRequest{ChatRequest: chat}, []string{"listed"}},
		"responses": {&schemas.BifrostRequest{ResponsesRequest: responses}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			hits.Store(0)
			var kept []string
			for _, key := range (&BedrockProvider{}).CallerStorageKeys(ctx, c.req, keys) {
				kept = append(kept, key.ID)
			}
			assert.Equal(t, c.want, kept, "the s3:// sources still decide the pool")
			assert.Zero(t, hits.Load(), "key selection downloaded remote media")
		})
	}
	t.Run("the attempt fetches each remote source once", func(t *testing.T) {
		hits.Store(0)
		provider, upstream := converseRecordingServer(t)
		_, bifrostErr := provider.ChatCompletion(ctx, listed, chat)
		require.Nil(t, bifrostErr, "%+v", bifrostErr)
		assert.EqualValues(t, 2, hits.Load())
		assert.EqualValues(t, 1, upstream.Load())
	})
}

// AWS reads locations only from real media and storage members. A tool's JSON schema, a tool's
// arguments and result JSON, and an inline rerank document are passed to the model as data, so a
// property that happens to be named s3Uri or s3Location there is not refused, even on a key no
// bucket list could fix. A real location in the same request is still checked.
func TestBedrockOpaqueMembersAreNotStorageLocations(t *testing.T) {
	listed := converseKeyWithBatchConfig(t, `{"buckets":[{"bucket_name":"team-files","prefix":"uploads/"}]}`)
	withTool := func(bucket string) *schemas.BifrostChatRequest {
		req := converseS3MediaRequest(bucket)
		req.Params = &schemas.ChatParameters{Tools: []schemas.ChatTool{{Type: schemas.ChatToolTypeFunction, Function: &schemas.ChatToolFunction{
			Name: "fetch_object", Parameters: &schemas.ToolFunctionParameters{Type: "object", Properties: schemas.NewOrderedMapFromPairs(
				schemas.KV("s3Uri", map[string]any{"type": "string"}), schemas.KV("s3Location", map[string]any{"type": "object"}))},
		}}}}
		return req
	}
	t.Run("tool schema property named s3Uri next to a listed image: sent", func(t *testing.T) {
		provider, hits := converseRecordingServer(t)
		_, bifrostErr := provider.ChatCompletion(restrictedStorageCtx(), listed, withTool("team-files"))
		require.Nil(t, bifrostErr, "%+v", bifrostErr)
		assert.EqualValues(t, 1, hits.Load())
	})
	t.Run("tool schema property named s3Uri next to an unlisted image: refused", func(t *testing.T) {
		provider, hits := converseRecordingServer(t)
		_, bifrostErr := provider.ChatCompletion(restrictedStorageCtx(), listed, withTool("caller-bucket"))
		requireStorageRefusal(t, bifrostErr, "caller-bucket")
		assert.Zero(t, hits.Load())
	})
	for name, body := range map[string]string{
		"tool use arguments":     `{"messages":[{"role":"assistant","content":[{"toolUse":{"toolUseId":"t","name":"f","input":{"s3Uri":"s3://caller-bucket/x"}}}]}]}`,
		"tool result json":       `{"messages":[{"role":"user","content":[{"toolResult":{"toolUseId":"t","content":[{"json":{"s3Location":{"uri":"s3://caller-bucket/x"}}}]}}]}]}`,
		"rerank inline document": `{"queries":[{"type":"TEXT","textQuery":{"text":"q"}}],"sources":[{"type":"INLINE","inlineDocumentSource":{"type":"JSON","jsonDocument":{"s3Uri":"s3://caller-bucket/x"}}}]}`,
		"anthropic tool schema":  `{"tools":[{"name":"f","input_schema":{"properties":{"s3Uri":{"type":"string"}}}}],"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t","name":"f","input":{"s3Uri":"s3://caller-bucket/x"}}]}]}`,
	} {
		t.Run(name+": not a location", func(t *testing.T) {
			assert.Nil(t, checkBodyS3Locations(restrictedStorageCtx(), listed, []byte(body)))
		})
	}
}

// Caller-keyed maps (Converse requestMetadata and promptVariables, InvokeAgent session and prompt
// session attributes) hold names the caller chose, which AWS never reads as a location. An entry
// named s3Location or s3Uri there is data, while the image and document sources beside it are
// still checked.
func TestBedrockCallerKeyedMapsAreNotStorageLocations(t *testing.T) {
	listed := converseKeyWithBatchConfig(t, `{"buckets":[{"bucket_name":"team-files","prefix":"uploads/"}]}`)
	withMaps := func(bucket string) *schemas.BifrostChatRequest {
		req := converseS3MediaRequest(bucket)
		req.Params = &schemas.ChatParameters{ExtraParams: map[string]interface{}{
			"requestMetadata": map[string]interface{}{"s3Location": "label", "s3Uri": "s3://caller-bucket/x"},
			"promptVariables": map[string]interface{}{"s3Location": map[string]interface{}{"text": "v"}},
		}}
		return req
	}
	t.Run("metadata entries named like locations next to listed sources: sent", func(t *testing.T) {
		provider, hits := converseRecordingServer(t)
		_, bifrostErr := provider.ChatCompletion(restrictedStorageCtx(), listed, withMaps("team-files"))
		require.Nil(t, bifrostErr, "%+v", bifrostErr)
		assert.EqualValues(t, 1, hits.Load())
	})
	t.Run("metadata entries next to unlisted sources: the sources are refused", func(t *testing.T) {
		provider, hits := converseRecordingServer(t)
		_, bifrostErr := provider.ChatCompletion(restrictedStorageCtx(), listed, withMaps("caller-bucket"))
		requireStorageRefusal(t, bifrostErr, "caller-bucket")
		assert.Zero(t, hits.Load())
	})
	for name, body := range map[string]string{
		"invoke agent session attributes": `{"sessionState":{"sessionAttributes":{"s3Location":"a"},"promptSessionAttributes":{"s3Uri":"b"}}}`,
		"inline session state":            `{"inlineSessionState":{"sessionAttributes":{"s3Location":"a"}}}`,
	} {
		t.Run(name+": not a location", func(t *testing.T) {
			assert.Nil(t, checkCallerBodyS3Locations(restrictedStorageCtx(), listed, []byte(body)))
		})
	}
}

// A body Bifrost encodes can still carry caller bytes as written (a json.RawMessage field), with
// a member name spelled through \u escapes. Such a body is walked like a caller's own.
func TestBedrockTypedBodyWithAnEscapedMemberNameIsWalked(t *testing.T) {
	listed := converseKeyWithBatchConfig(t, `{"buckets":[{"bucket_name":"team-files"}]}`)
	body := []byte(`{"messages":[],"additionalModelRequestFields":{"media":{"s3Locatio\u006e":{"uri":"s3://caller-bucket/x"}}}}`)
	requireStorageRefusal(t, checkBodyS3Locations(restrictedStorageCtx(), listed, body), "caller-bucket")
}

// A restricted caller with several keys filters the list: keys that list no bucket and do not opt
// out are dropped, which is the one case keysAllowingS3Object copies the slice.
func BenchmarkKeysAllowingS3ObjectRestricted(b *testing.B) {
	keys := []schemas.Key{
		{ID: "open-a", BedrockKeyConfig: &schemas.BedrockKeyConfig{}},
		{ID: "open-b", BedrockKeyConfig: &schemas.BedrockKeyConfig{}},
		{ID: "listed", BedrockKeyConfig: &schemas.BedrockKeyConfig{BatchS3Config: &schemas.BatchS3Config{Buckets: []schemas.S3BucketConfig{{BucketName: "team-batch", Prefix: "jobs/"}}}}},
		{ID: "opt-out", BedrockKeyConfig: &schemas.BedrockKeyConfig{BatchS3Config: &schemas.BatchS3Config{AllowAnyBucket: true}}},
	}
	b.Run("multi-key, two filtered", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_, _ = keysAllowingS3Object(keys, "team-batch", "jobs/input.jsonl", true)
		}
	})
	b.Run("multi-key, nothing filtered", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_, _ = keysAllowingS3Object(keys[2:], "team-batch", "jobs/input.jsonl", true)
		}
	})
}

// checkBodyS3Locations runs on every Converse, embedding and rerank body right before it is signed,
// through the same entry point production calls. An unrestricted caller pays one context read
// (the raw-body flag is read only after the restriction); a restricted one pays a scan of the
// body, and a validation and walk when the body may name a location or is the caller's own.
func BenchmarkCheckBodyS3Locations(b *testing.B) {
	listed := schemas.Key{BedrockKeyConfig: &schemas.BedrockKeyConfig{BatchS3Config: &schemas.BatchS3Config{Buckets: []schemas.S3BucketConfig{{BucketName: "team-files", Prefix: "uploads/"}}}}}
	text := strings.Repeat("a typical prompt sentence with some words. ", 100)
	plain := []byte(`{"messages":[{"role":"user","content":[{"text":"` + text + `"}]}],"inferenceConfig":{"maxTokens":256}}`)
	withS3 := []byte(`{"messages":[{"role":"user","content":[{"text":"` + text + `"},{"image":{"format":"png","source":{"s3Location":{"uri":"s3://team-files/uploads/img.png"}}}}]}],"inferenceConfig":{"maxTokens":256}}`)
	rawNewlines := []byte(`{"messages":[{"role":"user","content":[{"text":"` + text + `\n"}]}]}`)
	rawUnicodeKey := []byte(`{"messages":[{"role":"user","content":[{"text":"` + text + `\n"},{"image":{"format":"png","source":{"s3Locatio\u006e":{"uri":"s3://team-files/uploads/img.png"}}}}]}]}`)

	off := testBedrockCtx()
	restricted := restrictedStorageCtx()
	restrictedRaw := restrictedStorageCtx()
	restrictedRaw.SetValue(schemas.BifrostContextKeyUseRawRequestBody, true)

	offRaw := testBedrockCtx()
	offRaw.SetValue(schemas.BifrostContextKeyUseRawRequestBody, true)
	cases := []struct {
		name string
		ctx  *schemas.BifrostContext
		body []byte
	}{
		{"feature off, inline typed location", off, withS3},
		{"feature off, raw body requested", offRaw, withS3},
		{"restricted, typed body, no location", restricted, plain},
		{"restricted, inline typed location", restricted, withS3},
		{"restricted, raw body, newline escapes, no location", restrictedRaw, rawNewlines},
		{"restricted, raw body, unicode-escaped location", restrictedRaw, rawUnicodeKey},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(tc.body)))
			for b.Loop() {
				if bifrostErr := checkBodyS3Locations(tc.ctx, listed, tc.body); bifrostErr != nil {
					b.Fatal(bifrostErr.Error.Message)
				}
			}
		})
	}
}

// BenchmarkBedrockCallerStorageKeys measures the key narrowing a restricted caller with several
// keys pays before a key is picked: a bucket-list comparison, then one build and walk of the
// request body for a pool whose keys allow different locations.
func BenchmarkBedrockCallerStorageKeys(b *testing.B) {
	provider := &BedrockProvider{}
	listed := schemas.Key{ID: "listed", BedrockKeyConfig: &schemas.BedrockKeyConfig{BatchS3Config: &schemas.BatchS3Config{Buckets: []schemas.S3BucketConfig{{BucketName: "team-files", Prefix: "uploads/"}}}}}
	mixed := []schemas.Key{{ID: "open", BedrockKeyConfig: &schemas.BedrockKeyConfig{}}, listed}
	same := []schemas.Key{listed, listed, listed}
	inline := "data:image/png;base64," + strings.Repeat("A", 512<<10)
	large := &schemas.BifrostRequest{ChatRequest: &schemas.BifrostChatRequest{Model: "us.amazon.nova-pro-v1:0", Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser,
		Content: &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{
			{Type: schemas.ChatContentBlockTypeText, Text: schemas.Ptr(strings.Repeat("words ", 300))},
			{Type: schemas.ChatContentBlockTypeImage, ImageURLStruct: &schemas.ChatInputImage{URL: inline}},
		}}}}}}
	located := &schemas.BifrostRequest{ChatRequest: converseS3MediaRequest("team-files")}
	remote := &schemas.BifrostRequest{ChatRequest: converseS3MediaRequest("team-files")}
	remote.ChatRequest.Input[0].Content.ContentBlocks = append(remote.ChatRequest.Input[0].Content.ContentBlocks,
		schemas.ChatContentBlock{Type: schemas.ChatContentBlockTypeImage, ImageURLStruct: &schemas.ChatInputImage{URL: "https://203.0.113.10/img.png"}})
	aliased := func(id, modelID string, buckets ...schemas.S3BucketConfig) schemas.Key {
		return schemas.Key{ID: id, Aliases: schemas.KeyAliases{"team-embed": {ModelID: modelID}},
			BedrockKeyConfig: &schemas.BedrockKeyConfig{BatchS3Config: &schemas.BatchS3Config{Buckets: buckets}}}
	}
	families := []schemas.Key{
		aliased("nova", "amazon.nova-2-multimodal-embeddings-v1:0", schemas.S3BucketConfig{BucketName: "team-files"}),
		aliased("titan", "amazon.titan-embed-image-v1", schemas.S3BucketConfig{BucketName: "other-files"}),
	}
	embedding := &schemas.BifrostRequest{EmbeddingRequest: &schemas.BifrostEmbeddingRequest{Provider: schemas.Bedrock, Model: "team-embed",
		Input: []schemas.EmbeddingInputItem{{Content: schemas.EmbeddingContent{{Type: schemas.EmbeddingContentPartTypeImage,
			Image: &schemas.EmbeddingMediaPart{URL: schemas.Ptr("s3://team-files/e.png"), MIMEType: schemas.Ptr("image/png")}}}}}}}
	ctx := restrictedStorageCtx()
	for _, tc := range []struct {
		name string
		req  *schemas.BifrostRequest
		keys []schemas.Key
	}{
		{"512 KiB inline input, no location, mixed pool", large, mixed},
		{"two locations, every key allows the same", located, same},
		{"two locations, mixed pool", located, mixed},
		{"two locations and an https image, mixed pool", remote, mixed},
		{"one alias cannot build the body", embedding, families},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = provider.CallerStorageKeys(ctx, tc.req, tc.keys)
			}
		})
	}
}

// A body sent as the caller wrote it that can spell a location but is not one JSON value (a byte
// order mark, binary, leading text) is refused for a restricted caller on every key that checks
// locations, and reaches AWS only on a key that lists none and sets allow_any_bucket. Vertex runs
// the same rows (TestVertexRestrictedCallerBodiesThatAreNotJSON).
func TestBedrockRestrictedCallerBodiesThatAreNotJSON(t *testing.T) {
	const location = `{"messages":[{"role":"user","content":[{"image":{"format":"png","source":{"s3Location":{"uri":"s3://caller-bucket/img.png"}}}}]}]}`
	bodies := map[string]string{
		"byte order mark": "\xef\xbb\xbf" + location,
		"binary":          "\x00\x01s3://caller-bucket/img.png\xff",
		"leading text":    "x" + location,
	}
	for name, body := range bodies {
		for cfgName, cfg := range map[string]string{"listed": `{"buckets":[{"bucket_name":"team-files"}]}`, "no list": ""} {
			t.Run(name+", "+cfgName+": 403", func(t *testing.T) {
				ctx := restrictedStorageCtx()
				ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, true)
				provider, hits := converseRecordingServer(t)
				_, bifrostErr := provider.ChatCompletion(ctx, converseKeyWithBatchConfig(t, cfg), &schemas.BifrostChatRequest{Provider: schemas.Bedrock, Model: "us.amazon.nova-pro-v1:0", RawRequestBody: []byte(body)})
				require.NotNil(t, bifrostErr)
				require.NotNil(t, bifrostErr.StatusCode, "%+v", bifrostErr.Error)
				assert.Equal(t, http.StatusForbidden, *bifrostErr.StatusCode)
				assert.Contains(t, bifrostErr.Error.Message, "cannot be checked")
				assert.Zero(t, hits.Load())
			})
		}
		t.Run(name+", allow_any_bucket: forwarded", func(t *testing.T) {
			ctx := restrictedStorageCtx()
			ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, true)
			provider, hits := converseRecordingServer(t)
			_, bifrostErr := provider.ChatCompletion(ctx, converseKeyWithBatchConfig(t, `{"allow_any_bucket":true}`), &schemas.BifrostChatRequest{Provider: schemas.Bedrock, Model: "us.amazon.nova-pro-v1:0", RawRequestBody: []byte(body)})
			assert.True(t, notStorageRefusal(bifrostErr), "%+v", bifrostErr)
			assert.EqualValues(t, 1, hits.Load())
		})
	}
}

// BenchmarkS3URL measures the URL every S3 file and batch call builds for its request.
func BenchmarkS3URL(b *testing.B) {
	key := s3TestKey("us-east-1")
	for _, bucket := range []string{"team-files", "team.files"} {
		b.Run(bucket, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = s3URL(key, "us-east-1", bucket, "uploads/a.jsonl")
			}
		})
	}
}

// scriptedTransport records the method and URL of each request and answers from answer (called
// with the request and how many requests with the same method came before it), with no network.
type scriptedTransport struct {
	mu     sync.Mutex
	seen   []string
	counts map[string]int
	answer func(r *http.Request, n int) (int, string)
}

// RoundTrip records r and returns the scripted answer.
func (s *scriptedTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	s.mu.Lock()
	if s.counts == nil {
		s.counts = map[string]int{}
	}
	n := s.counts[r.Method]
	s.counts[r.Method]++
	s.seen = append(s.seen, r.Method+" "+r.URL.String())
	s.mu.Unlock()
	status, body := s.answer(r, n)
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}, Request: r}, nil
}

// requests returns the recorded "METHOD URL" lines.
func (s *scriptedTransport) requests() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.seen)
}

// scriptedProvider returns a Bedrock provider whose every request goes to transport.
func scriptedProvider(t *testing.T, transport *scriptedTransport) *BedrockProvider {
	t.Helper()
	config := &schemas.ProviderConfig{NetworkConfig: schemas.NetworkConfig{DefaultRequestTimeoutInSeconds: 5}}
	config.CheckAndSetDefaults()
	provider, err := NewBedrockProvider(config, noopLogger{})
	require.NoError(t, err)
	provider.client = &http.Client{Transport: transport}
	return provider
}

// The inline batch input goes to the same S3 endpoint as every other S3 call the key makes (file
// reads, deletes, batch result reads): the key's own S3 endpoint when it sets one, else the
// public host of its region. The AWS endpoint environment variables are not read, so the input is
// never written somewhere the key's reads do not look.
func TestBedrockInlineBatchUploadGoesWhereTheKeysReadsGo(t *testing.T) {
	for name, tc := range map[string]struct {
		env      map[string]string
		endpoint string
		want     string
	}{
		"AWS_ENDPOINT_URL_S3 is not read": {env: map[string]string{"AWS_ENDPOINT_URL_S3": "http://127.0.0.1:9"}, want: "https://team-files.s3.us-east-1.amazonaws.com/"},
		"AWS_ENDPOINT_URL is not read":    {env: map[string]string{"AWS_ENDPOINT_URL": "https://s3.internal.example/"}, want: "https://team-files.s3.us-east-1.amazonaws.com/"},
		"the key's S3 endpoint":           {env: map[string]string{"AWS_ENDPOINT_URL_S3": "http://127.0.0.1:9"}, endpoint: "s3.vpce.example", want: "https://team-files.s3.vpce.example/"},
	} {
		t.Run(name, func(t *testing.T) {
			for _, v := range []string{"AWS_ENDPOINT_URL_S3", "AWS_ENDPOINT_URL", "AWS_IGNORE_CONFIGURED_ENDPOINT_URLS"} {
				t.Setenv(v, tc.env[v])
			}
			transport := &scriptedTransport{answer: func(*http.Request, int) (int, string) {
				return http.StatusForbidden, "<Error><Code>AccessDenied</Code></Error>"
			}}
			key := s3KeyWithBatchConfig(t, "k", "AKIASTATIC", "")
			if tc.endpoint != "" {
				key.BedrockKeyConfig.Endpoints = &schemas.BedrockEndpoints{S3: schemas.NewSecretVar(tc.endpoint)}
			}
			req := storageBatchRequest("", "s3://team-files/out/")
			req.Requests = []schemas.BatchRequestItem{{CustomID: "r1", Params: map[string]any{"max_tokens": 8}}}
			_, bifrostErr := scriptedProvider(t, transport).BatchCreate(testBedrockCtx(), key, req)
			require.NotNil(t, bifrostErr)
			sent := transport.requests()
			require.Len(t, sent, 1, "a 403 is not retried")
			assert.True(t, strings.HasPrefix(sent[0], "PUT "+tc.want), "upload went to %s, want %s...", sent[0], tc.want)
			assert.True(t, strings.HasPrefix(sent[0], "PUT "+s3URL(key, "us-east-1", "team-files", "")), "the upload and the key's reads use one endpoint: %s", sent[0])
		})
	}
}

// The AWS SDK retried a temporary S3 failure; the inline batch input keeps that: a 503 then a 200
// uploads the same object twice and creates exactly one job. A failure that is not temporary is
// not retried, and three temporary failures stop before any job is created.
func TestBedrockInlineBatchUploadRetriesATemporaryFailure(t *testing.T) {
	delay := s3UploadRetryDelay
	s3UploadRetryDelay = time.Millisecond
	t.Cleanup(func() { s3UploadRetryDelay = delay })
	t.Setenv("AWS_ENDPOINT_URL_S3", "")
	t.Setenv("AWS_ENDPOINT_URL", "")
	type answer struct {
		status int
		body   string
	}
	runAnswers := func(puts ...answer) ([]string, *schemas.BifrostError) {
		transport := &scriptedTransport{answer: func(r *http.Request, n int) (int, string) {
			if r.Method == http.MethodPut {
				a := puts[min(n, len(puts)-1)]
				return a.status, a.body
			}
			return http.StatusOK, `{"jobArn":"arn:aws:bedrock:us-east-1:123456789012:model-invocation-job/abc"}`
		}}
		req := storageBatchRequest("", "s3://team-files/out/")
		req.Requests = []schemas.BatchRequestItem{{CustomID: "r1", Params: map[string]any{"max_tokens": 8}}}
		_, bifrostErr := scriptedProvider(t, transport).BatchCreate(testBedrockCtx(), s3KeyWithBatchConfig(t, "k", "AKIASTATIC", ""), req)
		return transport.requests(), bifrostErr
	}
	run := func(putStatuses ...int) ([]string, *schemas.BifrostError) {
		puts := make([]answer, len(putStatuses))
		for i, status := range putStatuses {
			puts[i] = answer{status: status}
		}
		return runAnswers(puts...)
	}
	count := func(sent []string, prefix string) int {
		n := 0
		for _, line := range sent {
			if strings.HasPrefix(line, prefix) {
				n++
			}
		}
		return n
	}
	sent, bifrostErr := run(http.StatusServiceUnavailable, http.StatusOK)
	require.Nil(t, bifrostErr, "%+v", bifrostErr)
	assert.Equal(t, 2, count(sent, "PUT "), "%v", sent)
	assert.Equal(t, 1, count(sent, "POST "), "exactly one job: %v", sent)

	sent, bifrostErr = run(http.StatusForbidden)
	require.NotNil(t, bifrostErr)
	assert.Equal(t, []int{1, 0}, []int{count(sent, "PUT "), count(sent, "POST ")}, "%v", sent)

	sent, bifrostErr = run(http.StatusInternalServerError)
	require.NotNil(t, bifrostErr)
	assert.Equal(t, []int{s3UploadAttempts, 0}, []int{count(sent, "PUT "), count(sent, "POST ")}, "%v", sent)

	// S3 answers a slow upload with 400 RequestTimeout, which the AWS SDK retries by its code; any
	// other 400 is not retried.
	sent, bifrostErr = runAnswers(answer{http.StatusBadRequest, "<Error><Code>RequestTimeout</Code><Message>Your socket connection to the server was not read from or written to within the timeout period.</Message></Error>"}, answer{status: http.StatusOK})
	require.Nil(t, bifrostErr, "%+v", bifrostErr)
	assert.Equal(t, []int{2, 1}, []int{count(sent, "PUT "), count(sent, "POST ")}, "%v", sent)

	sent, bifrostErr = runAnswers(answer{http.StatusBadRequest, "<Error><Code>InvalidArgument</Code></Error>"})
	require.NotNil(t, bifrostErr)
	assert.Equal(t, []int{1, 0}, []int{count(sent, "PUT "), count(sent, "POST ")}, "%v", sent)
}

// A caller who cancels while the upload waits to retry gets RequestCancelled, not the S3 failure
// that started the wait, and no further PUT is sent.
func TestBedrockInlineBatchUploadCancelledDuringItsRetryWait(t *testing.T) {
	delay := s3UploadRetryDelay
	s3UploadRetryDelay = time.Minute
	t.Cleanup(func() { s3UploadRetryDelay = delay })
	parent, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx := schemas.NewBifrostContext(parent, schemas.NoDeadline)
	transport := &scriptedTransport{answer: func(r *http.Request, _ int) (int, string) {
		if r.Method == http.MethodPut {
			time.AfterFunc(10*time.Millisecond, cancel)
		}
		return http.StatusServiceUnavailable, "<Error><Code>SlowDown</Code></Error>"
	}}
	req := storageBatchRequest("", "s3://team-files/out/")
	req.Requests = []schemas.BatchRequestItem{{CustomID: "r1", Params: map[string]any{"max_tokens": 8}}}
	done := make(chan *schemas.BifrostError, 1)
	go func() {
		_, bifrostErr := scriptedProvider(t, transport).BatchCreate(ctx, s3KeyWithBatchConfig(t, "k", "AKIASTATIC", ""), req)
		done <- bifrostErr
	}()
	var bifrostErr *schemas.BifrostError
	select {
	case bifrostErr = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the upload kept waiting after its request was cancelled")
	}
	require.NotNil(t, bifrostErr)
	require.NotNil(t, bifrostErr.Error)
	require.NotNil(t, bifrostErr.Error.Type)
	assert.Equal(t, schemas.RequestCancelled, *bifrostErr.Error.Type)
	assert.ErrorIs(t, bifrostErr.Error.Error, context.Canceled)
	sent := transport.requests()
	require.Len(t, sent, 1, "no PUT after the cancel: %v", sent)
	assert.True(t, strings.HasPrefix(sent[0], "PUT "), sent[0])
}

// Every S3 upload carries a SHA-256 checksum of its body and names the algorithm, both signed, as
// the AWS SDK sent them: S3 requires one on a bucket with Object Lock default retention.
func TestBedrockS3UploadsCarryASignedChecksum(t *testing.T) {
	type put struct{ checksum, algorithm, signed, body string }
	var puts []put
	var mu sync.Mutex
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			puts = append(puts, put{r.Header.Get("x-amz-checksum-sha256"), r.Header.Get("x-amz-sdk-checksum-algorithm"), r.Header.Get("Authorization"), string(body)})
			mu.Unlock()
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(ts.Close)
	provider := newTestProviderWithServer(t, ts)
	key := s3KeyWithBatchConfig(t, "k", "AKIASTATIC", "")
	_, _ = provider.FileUpload(testBedrockCtx(), key, &schemas.BifrostFileUploadRequest{Provider: schemas.Bedrock, Filename: "a.bin", File: []byte("file body"),
		StorageConfig: &schemas.FileStorageConfig{S3: &schemas.S3StorageConfig{Bucket: "team-files"}}})
	req := storageBatchRequest("", "s3://team-files/out/")
	req.Requests = []schemas.BatchRequestItem{{CustomID: "r1", Params: map[string]any{"max_tokens": 8}}}
	_, _ = provider.BatchCreate(testBedrockCtx(), key, req)
	require.Len(t, puts, 2)
	for _, p := range puts {
		sum := sha256.Sum256([]byte(p.body))
		assert.Equal(t, base64.StdEncoding.EncodeToString(sum[:]), p.checksum)
		assert.Equal(t, "SHA256", p.algorithm)
		assert.Contains(t, p.signed, "x-amz-checksum-sha256")
		assert.Contains(t, p.signed, "x-amz-sdk-checksum-algorithm")
	}
}
