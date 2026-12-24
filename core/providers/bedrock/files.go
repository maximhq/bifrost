package bedrock

import (
	"bytes"
	"context"
	"fmt"
	"html"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/bytedance/sonic"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
)

// escapeS3KeyForURL escapes each segment of an S3 key path individually.
// This prevents signature and URL parsing failures with special characters.
// We can't use url.PathEscape on the full key as it escapes "/" to "%2F",
// but we need each segment properly escaped per RFC 3986 for AWS SigV4 signing.
func escapeS3KeyForURL(key string) string {
	if key == "" {
		return ""
	}
	parts := strings.Split(key, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return strings.Join(parts, "/")
}

// s3BucketRe matches the DNS-compatible bucket names a virtual-hosted S3 URL can carry.
var s3BucketRe = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)

// validateS3Bucket rejects bucket names that would change the request host, since the bucket is
// part of the URL (see s3URL), and names S3 never issues: adjacent dots and IP addresses.
func validateS3Bucket(bucket string) *schemas.BifrostError {
	if !s3BucketRe.MatchString(bucket) || strings.Contains(bucket, "..") || net.ParseIP(bucket) != nil {
		return providerUtils.NewBifrostBadRequestError(fmt.Sprintf("invalid s3 bucket name: %q", bucket))
	}
	return nil
}

// s3URL addresses path (an escaped object key, or "?" and a query) in bucket through the key's S3
// endpoint. A bucket with a dot is addressed path-style, as the AWS SDK does over HTTPS: as a host
// label it would fall outside the S3 certificate, which covers one label under the S3 host.
func s3URL(key schemas.Key, region, bucket, path string) string {
	host := resolveBedrockHost(bedrockEndpoints(key.BedrockKeyConfig), bedrockServiceS3, region)
	if strings.Contains(bucket, ".") {
		return "https://" + host + "/" + bucket + "/" + path
	}
	return "https://" + bucket + "." + host + "/" + path
}

// keyAllowsS3Object reports whether key may be used for objectKey in bucket. A key that
// lists buckets in batch_s3_config is limited to them: the bucket must be listed, and when
// the entry carries a prefix the object key must sit inside it. A key that lists no buckets
// is not limited for an unrestricted caller, which keeps deployments that name the bucket per
// request working. A restricted caller (see schemas.RestrictsCallerStorageLocations) gets
// nothing from such a key unless it sets allow_any_bucket, which never widens a key that lists
// buckets.
//
// The S3 request is signed with the key's own AWS credentials, so without this rule a
// caller could point a file or batch operation at any bucket those credentials can reach.
//
// Cost: O(listed buckets x object key length), no allocation.
func keyAllowsS3Object(key schemas.Key, bucket, objectKey string, restricted bool) bool {
	var cfg *schemas.BatchS3Config
	if key.BedrockKeyConfig != nil {
		cfg = key.BedrockKeyConfig.BatchS3Config
	}
	if cfg == nil || len(cfg.Buckets) == 0 {
		return !restricted || (cfg != nil && cfg.AllowAnyBucket)
	}
	for _, allowed := range cfg.Buckets {
		if allowed.BucketName != bucket {
			continue
		}
		prefix := strings.TrimPrefix(allowed.Prefix, "/")
		if prefix == "" {
			return true
		}
		// A prefix names a folder, so "jobs" and "jobs/" both mean keys under "jobs/".
		if !strings.HasSuffix(prefix, "/") {
			prefix += "/"
		}
		if !strings.HasPrefix(objectKey, prefix) {
			continue
		}
		// S3 keys are literal, but a ".." segment can be collapsed on the way to S3.
		if objectKey == ".." || strings.HasPrefix(objectKey, "../") || strings.HasSuffix(objectKey, "/..") || strings.Contains(objectKey, "/../") {
			continue
		}
		return true
	}
	return false
}

// keysAllowingS3Object returns the keys that may be used for objectKey in bucket, in their
// original order, for a caller restricted or not (see keyAllowsS3Object). When no key may be
// used the operation is refused with a 403, before any key signs a request.
//
// Cost: O(keys x listed buckets x object key length). The caller's slice is returned as it came
// until a key is refused, so when nothing is filtered this allocates nothing.
func keysAllowingS3Object(keys []schemas.Key, bucket, objectKey string, restricted bool) ([]schemas.Key, *schemas.BifrostError) {
	allowed := keys
	filtered := false
	for i := range keys {
		if keyAllowsS3Object(keys[i], bucket, objectKey, restricted) {
			if filtered {
				allowed = append(allowed, keys[i])
			}
			continue
		}
		if !filtered {
			allowed = append(make([]schemas.Key, 0, len(keys)), keys[:i]...)
			filtered = true
		}
	}
	if len(allowed) == 0 {
		return nil, s3LocationNotAllowedError(bucket, objectKey)
	}
	return allowed, nil
}

// s3LocationNotAllowedError is the 403 for an S3 location no key available for the request
// allows. It names the bucket and both remedies, so an operator knows what to change.
func s3LocationNotAllowedError(bucket, objectKey string) *schemas.BifrostError {
	return providerUtils.StorageLocationNotAllowedError("s3://"+bucket+"/"+objectKey, bucket, "batch_s3_config.buckets", "batch_s3_config.allow_any_bucket")
}

// keysAllowingS3Folder is keysAllowingS3Object for a location that names a folder, such as
// a batch output location. "jobs" and "jobs/" name the same folder, so it is checked with
// its trailing slash: a key limited to "jobs/" accepts both spellings and still refuses
// "jobs-archive". The bucket root stays the empty key.
func keysAllowingS3Folder(keys []schemas.Key, bucket, folderKey string, restricted bool) ([]schemas.Key, *schemas.BifrostError) {
	if folderKey != "" && !strings.HasSuffix(folderKey, "/") {
		folderKey += "/"
	}
	return keysAllowingS3Object(keys, bucket, folderKey, restricted)
}

// bedrockBodyStorageFields are the members of a Bedrock request body that name an S3 location
// AWS reads or writes with the signing key's credentials: the s3Location source union (Converse
// images, documents and video, Nova embeddings, rerank sources, InvokeAgent files) and any s3Uri.
// Tool schemas and arguments, tool-result JSON, inline rerank documents (in Converse and in the
// Anthropic Messages records an inline batch can carry) and maps keyed by names the caller picks
// (request metadata, prompt variables, agent session attributes) are data AWS never reads a
// location from, so they are skipped.
var bedrockBodyStorageFields = providerUtils.StorageLocationFields{
	Strings: []string{"s3Uri"},
	Objects: []string{"s3Location"},
	Opaque: []string{"inputSchema", "toolUse.input", "json", "jsonDocument", "input_schema", "content.input",
		"requestMetadata", "promptVariables", "sessionAttributes", "promptSessionAttributes"},
}

// checkBodyS3Locations refuses a request body that names an S3 location key does not allow, for
// a restricted caller. It runs on the final Converse, embedding, rerank and InvokeModel body right
// before it is signed, so typed requests, raw bodies, streams, retries and fallbacks all pass
// through it with the key that signs. The body is the caller's own when the request asked for its
// raw body.
//
// Cost: one context read for an unrestricted caller; for a restricted one, an O(n) scan for "s3:"
// and, only when the body may spell one, CheckJSONStorageLocations. A body that names no location
// allocates nothing.
func checkBodyS3Locations(ctx *schemas.BifrostContext, key schemas.Key, body []byte) *schemas.BifrostError {
	return checkS3Locations(ctx, key, body, false)
}

// checkCallerBodyS3Locations is checkBodyS3Locations for a body forwarded as the caller wrote it.
func checkCallerBodyS3Locations(ctx *schemas.BifrostContext, key schemas.Key, body []byte) *schemas.BifrostError {
	return checkS3Locations(ctx, key, body, true)
}

// checkS3Locations checks every location body names against key, for a restricted caller. A key
// that lists no buckets and sets allow_any_bucket accepts every location, so nothing is read then.
// A caller-written body that may name a location but cannot be read is refused.
func checkS3Locations(ctx *schemas.BifrostContext, key schemas.Key, body []byte, callerWritten bool) *schemas.BifrostError {
	if !schemas.RestrictsCallerStorageLocations(ctx) || !mayNameS3Location(body) {
		return nil
	}
	if keyAllowsAnyS3Location(key) {
		return nil
	}
	if !callerWritten {
		callerWritten, _ = ctx.Value(schemas.BifrostContextKeyUseRawRequestBody).(bool)
	}
	return providerUtils.CheckJSONStorageLocations(body, bedrockBodyStorageFields, callerWritten, func(uri string) *schemas.BifrostError {
		if !keyAllowsS3URI(key, uri) {
			return s3LocationNotAllowedError(parseS3URI(uri))
		}
		return nil
	})
}

// keyAllowsAnyS3Location reports whether key lists no buckets and sets allow_any_bucket, so it
// accepts every location a restricted caller names.
func keyAllowsAnyS3Location(key schemas.Key) bool {
	cfg := key.BedrockKeyConfig
	return cfg != nil && cfg.BatchS3Config != nil && len(cfg.BatchS3Config.Buckets) == 0 && cfg.BatchS3Config.AllowAnyBucket
}

// keyAllowsS3URI reports whether key allows a restricted caller the s3:// location uri. Signing
// and key selection share it, so both agree on what a key allows.
func keyAllowsS3URI(key schemas.Key, uri string) bool {
	bucket, objectKey := parseS3URI(uri)
	return strings.HasPrefix(uri, "s3://") && keyAllowsS3Object(key, bucket, objectKey, true)
}

// mayNameS3Location reports whether body could spell an s3:// URI: it holds "s3:" in any ASCII
// case, or a \u escape that could spell one of those bytes. AWS reads S3 only through such a URI,
// so a body with neither names no location and needs no walk. Cost: O(n), no allocation.
func mayNameS3Location(body []byte) bool {
	if bytes.Contains(body, []byte(`\u`)) {
		return true
	}
	for i := 1; i+1 < len(body); i++ {
		at := bytes.IndexByte(body[i:len(body)-1], '3')
		if at < 0 {
			return false
		}
		i += at
		if body[i+1] == ':' && body[i-1]|0x20 == 's' {
			return true
		}
	}
	return false
}

// CallerStorageKeys keeps the keys that allow every S3 location a restricted caller's request
// names, and for a batch job the role_arn it names (BatchCreate refuses another batch_role_arn),
// so the answer does not depend on the pick. Locations come from the body each key's alias builds
// (callerS3Locations). A pool whose keys allow the same locations stays, and so does a chat or
// Responses request that names none (read only after that check); a body whose locations
// cannot be read keeps only keys that allow any location; a key whose alias cannot build the body
// is dropped while another key builds it and allows its locations. Signing still checks the body.
// Cost: O(keys x buckets) and no allocation when the lists agree; otherwise one conversion per
// alias, an O(n) "s3:" scan of its body (walked only when it may name one) and O(keys x locations).
func (provider *BedrockProvider) CallerStorageKeys(ctx *schemas.BifrostContext, req *schemas.BifrostRequest, keys []schemas.Key) []schemas.Key {
	role := ""
	if req.BatchCreateRequest != nil {
		role, _ = req.BatchCreateRequest.ExtraParams["role_arn"].(string)
	}
	sameLocations := keysAllowSameS3Locations(keys)
	if sameLocations && role == "" || !providerUtils.MayNameStorageLocation(ctx, req) {
		return keys
	}
	var buf [2]callerS3View
	views := buf[:0]
	var kept []schemas.Key
	var built, unbuilt bool
	for i, key := range keys {
		allowed := role == "" || key.BedrockKeyConfig != nil && key.BedrockKeyConfig.BatchRoleARN != nil && key.BedrockKeyConfig.BatchRoleARN.GetValue() == role
		if allowed && !sameLocations && !keyAllowsAnyS3Location(key) {
			var view callerS3View
			view, views = provider.callerS3ViewFor(ctx, req, key, views)
			allowed = view.readable
			for j := 0; allowed && j < len(view.uris); j++ {
				allowed = keyAllowsS3URI(key, view.uris[j])
			}
			built, unbuilt = built || allowed && view.built, unbuilt || allowed && !view.built
		}
		if allowed && kept != nil {
			kept = append(kept, key)
		} else if !allowed && kept == nil {
			kept = append(make([]schemas.Key, 0, len(keys)), keys[:i]...)
		}
	}
	if kept == nil {
		kept = keys
	}
	if built && unbuilt { // views holds every alias, so nothing converts again
		kept = slices.DeleteFunc(slices.Clone(kept), func(key schemas.Key) bool {
			view, _ := provider.callerS3ViewFor(ctx, req, key, views)
			return !keyAllowsAnyS3Location(key) && !view.built
		})
	}
	return kept
}

// keysAllowSameS3Locations reports whether every key allows a restricted caller the same S3
// locations (the same opt-out and bucket list), so no location can tell them apart.
func keysAllowSameS3Locations(keys []schemas.Key) bool {
	buckets := func(key schemas.Key) []schemas.S3BucketConfig {
		if key.BedrockKeyConfig == nil || key.BedrockKeyConfig.BatchS3Config == nil {
			return nil
		}
		return key.BedrockKeyConfig.BatchS3Config.Buckets
	}
	for _, key := range keys[1:] {
		if keyAllowsAnyS3Location(key) != keyAllowsAnyS3Location(keys[0]) || !slices.Equal(buckets(key), buckets(keys[0])) {
			return false
		}
	}
	return true
}

// callerS3View is the set of S3 locations the body signed for one key alias names. Keys whose
// aliases resolve the requested model the same way share a body, so it is built once per alias.
type callerS3View struct {
	alias    *schemas.AliasConfig
	uris     []string
	readable bool
	built    bool // false when the request does not convert to a body with this alias
}

// bedrockSkipRemoteMedia marks a key-selection conversion: http(s) media, never a location, goes unfetched.
const bedrockSkipRemoteMedia schemas.BifrostContextKey = "bf-bedrock-skip-remote-media"

// callerS3ViewFor returns the view for key's alias of the model, built and appended on first use.
func (provider *BedrockProvider) callerS3ViewFor(ctx *schemas.BifrostContext, req *schemas.BifrostRequest, key schemas.Key, views []callerS3View) (callerS3View, []callerS3View) {
	_, model, _ := req.GetRequestFields()
	alias := key.Aliases.ResolveConfig(model)
	for _, view := range views {
		if view.alias == alias || view.alias != nil && alias != nil && view.alias.ModelID == alias.ModelID &&
			equalPtr(view.alias.ModelName, alias.ModelName) && equalPtr(view.alias.ModelFamily, alias.ModelFamily) {
			return view, views
		}
	}
	uris, readable, built := provider.callerS3Locations(ctx, req, key, alias, nil)
	views = append(views, callerS3View{alias: alias, uris: uris, readable: readable, built: built})
	return views[len(views)-1], views
}

// equalPtr reports whether a and b are both nil or point to equal values.
func equalPtr[T comparable](a, b *T) bool {
	return a == b || a != nil && b != nil && *a == *b
}

// callerS3Locations appends to uris the S3 locations signing checks when key sends req: a
// passthrough body, a file upload's destination, a batch's output, input and records, or the body
// signedRequestBody builds. readable is false when a body's locations cannot be read; built is
// false when the request does not convert to a body with key's alias.
func (provider *BedrockProvider) callerS3Locations(ctx *schemas.BifrostContext, req *schemas.BifrostRequest, key schemas.Key, alias *schemas.AliasConfig, uris []string) (_ []string, readable, built bool) {
	readable, built = true, true
	walk := func(body []byte, callerWritten bool) { // the same gate as checkS3Locations
		readable = readable && (!mayNameS3Location(body) || providerUtils.CheckJSONStorageLocations(body, bedrockBodyStorageFields, callerWritten, func(uri string) *schemas.BifrostError {
			uris = append(uris, strings.Clone(uri))
			return nil
		}) == nil)
	}
	switch {
	case req.PassthroughRequest != nil:
		walk(req.PassthroughRequest.Body, true)
	case req.FileUploadRequest != nil:
		if bucket, objectKey, err := fileUploadS3Location(req.FileUploadRequest, req.FileUploadRequest.Filename); err == nil {
			uris = append(uris, "s3://"+bucket+"/"+objectKey)
		}
	case req.BatchCreateRequest != nil:
		batch := req.BatchCreateRequest
		if output, _ := batch.ExtraParams["output_s3_uri"].(string); output != "" {
			uris = append(uris, s3FolderURI(output))
		}
		if batch.InputFileID != "" { // BatchCreate then uploads no inline record
			uris = append(uris, batch.InputFileID)
			break
		}
		if len(batch.Requests) == 0 {
			break
		}
		model := batch.Model
		if alias != nil {
			model = &alias.ModelID
		}
		if jsonl, err := ConvertBedrockRequestsToJSONL(batch.Requests, model); err == nil {
			for line := range bytes.SplitSeq(bytes.TrimSuffix(jsonl, []byte("\n")), []byte("\n")) {
				walk(line, false)
			}
		}
	default:
		// A request that fails to convert is never signed, so it names nothing.
		var body []byte
		if body, built = provider.signedRequestBody(ctx, req, key, alias); built {
			raw, _ := ctx.Value(schemas.BifrostContextKeyUseRawRequestBody).(bool)
			walk(body, raw)
		}
	}
	return uris, readable, built
}

// signedRequestBody builds the body a Converse, token count, embedding or rerank request signs
// when key sends it, with key's alias set on a child of ctx as core sets it for the attempt.
// Chat and Responses take the Converse body (InvokeModel's names no more locations). ok is false
// for any other request or one that fails to convert.
func (provider *BedrockProvider) signedRequestBody(ctx *schemas.BifrostContext, req *schemas.BifrostRequest, key schemas.Key, alias *schemas.AliasConfig) (body []byte, ok bool) {
	view := schemas.NewBifrostContext(context.WithoutCancel(ctx), schemas.NoDeadline)
	view.SetValue(bedrockSkipRemoteMedia, true)
	_, model, _ := req.GetRequestFields()
	if alias != nil {
		view.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{Key: model, Config: alias})
		model = alias.ModelID
	} else {
		view.SetValue(schemas.BifrostContextKeyResolvedAlias, nil)
	}
	var bifrostErr *schemas.BifrostError
	switch {
	case req.ChatRequest != nil:
		r := *req.ChatRequest
		r.Model = model
		body, bifrostErr = providerUtils.CheckContextAndGetRequestBody(view, &r, func() (*BedrockConverseRequest, error) { return ToBedrockChatCompletionRequest(view, &r) })
	case req.ResponsesRequest != nil:
		r := *req.ResponsesRequest
		r.Model = model
		body, bifrostErr = providerUtils.CheckContextAndGetRequestBody(view, &r, func() (*BedrockConverseRequest, error) { return ToBedrockResponsesRequest(view, &r) })
	case req.CountTokensRequest != nil:
		r := *req.CountTokensRequest
		r.Model = model
		var err error
		body, err = provider.buildCountTokensBody(view, &r)
		return body, err == nil
	case req.EmbeddingRequest != nil:
		r := *req.EmbeddingRequest
		r.Model = model
		_, body, bifrostErr = bedrockEmbeddingBody(view, &r)
	case req.RerankRequest != nil:
		r := *req.RerankRequest
		r.Model = model
		modelARN := resolveBedrockRerankModelARN(view, key, model)
		body, bifrostErr = providerUtils.CheckContextAndGetRequestBody(view, &r, func() (*BedrockRerankRequest, error) { return ToBedrockRerankRequest(&r, modelARN) })
	default:
		return nil, false
	}
	return body, bifrostErr == nil
}

// fileUploadS3Location returns the bucket and object key a file upload writes filename to: the
// bucket and prefix from storage_config.s3 or extra_params, with a prefix the bucket URI carries.
func fileUploadS3Location(request *schemas.BifrostFileUploadRequest, filename string) (string, string, *schemas.BifrostError) {
	s3Bucket, s3Prefix := "", ""
	if request.StorageConfig != nil && request.StorageConfig.S3 != nil {
		s3Bucket, s3Prefix = request.StorageConfig.S3.Bucket, request.StorageConfig.S3.Prefix
	} else if request.ExtraParams != nil {
		s3Bucket, _ = request.ExtraParams["s3_bucket"].(string)
		s3Prefix, _ = request.ExtraParams["s3_prefix"].(string)
	}
	if s3Bucket == "" {
		return "", "", providerUtils.NewBifrostOperationError("s3_bucket is required for Bedrock file operations (provide in storage_config.s3 or extra_params)", nil)
	}
	// The bucket may be written "bucket-name" or "s3://bucket-name/prefix/".
	bucketName, bucketPrefix := parseS3URI(s3Bucket)
	if bucketErr := validateS3Bucket(bucketName); bucketErr != nil {
		return "", "", bucketErr
	}
	if cleaned := strings.Trim(bucketPrefix+s3Prefix, "/"); cleaned != "" {
		return bucketName, cleaned + "/" + filename, nil
	}
	return bucketName, filename, nil
}

// batchInputFolder is the folder the input generated for an inline batch is written to.
const batchInputFolder = "bifrost-batch-input/"

// batchInputS3Location returns where the input generated for an inline batch is written:
// the output bucket, in batchInputFolder. A key limited to a prefix of that bucket gets the
// folder inside the prefix that covers the output, so the key can write its own input and
// read or delete it afterwards. When the output is the prefix itself the input folder sits
// inside the output folder; BatchResults skips it by name.
func batchInputS3Location(key schemas.Key, outputS3URI, jobName string) (bucket, objectKey string) {
	bucket, outputKey := parseS3URI(outputS3URI)
	objectKey = generateBatchInputS3Key(jobName)
	if key.BedrockKeyConfig == nil || key.BedrockKeyConfig.BatchS3Config == nil {
		return bucket, objectKey
	}
	if outputKey != "" && !strings.HasSuffix(outputKey, "/") {
		outputKey += "/"
	}
	for _, allowed := range key.BedrockKeyConfig.BatchS3Config.Buckets {
		if allowed.BucketName != bucket {
			continue
		}
		prefix := strings.TrimPrefix(allowed.Prefix, "/")
		if prefix == "" {
			return bucket, objectKey
		}
		if !strings.HasSuffix(prefix, "/") {
			prefix += "/"
		}
		if strings.HasPrefix(outputKey, prefix) {
			return bucket, prefix + objectKey
		}
	}
	return bucket, objectKey
}

// s3FolderURI returns an s3:// URI in the form that names a folder: with a trailing slash on
// its key. "s3://b/jobs" and "s3://b/jobs/" name the same folder; listing the first as written
// would list the prefix "jobs", which is not inside a key's "jobs/". A URI with no key (the
// bucket itself) is returned unchanged.
func s3FolderURI(uri string) string {
	_, objectKey := parseS3URI(uri)
	if objectKey == "" || strings.HasSuffix(objectKey, "/") {
		return uri
	}
	return uri + "/"
}

// isBatchResultFile reports whether an object listed under a batch output folder holds
// results: the JSONL files, not the manifest. A ".jsonl.out" file is always a result. A plain
// ".jsonl" file sitting directly in a batchInputFolder is the input generated for an inline
// batch, which lands inside the output folder when the output is the key's prefix itself.
func isBatchResultFile(fileID string) bool {
	if strings.HasSuffix(fileID, ".jsonl.out") {
		return true
	}
	if !strings.HasSuffix(fileID, ".jsonl") {
		return false
	}
	// The folder is matched in the object key: a bucket can carry the same name.
	_, objectKey := parseS3URI(fileID)
	dir := objectKey[:strings.LastIndexByte(objectKey, '/')+1]
	return dir != batchInputFolder && !strings.HasSuffix(dir, "/"+batchInputFolder)
}

// s3KeyErrors collects the failures of an S3 file operation that tries every key in turn.
// Only a key in the bucket's region gets S3's real answer (404, 403, ...); the others get a
// redirect to the bucket's regional endpoint. The real answer is what the caller needs, so it
// wins over a wrong-region redirect, which in turn wins over a key that never reached S3.
type s3KeyErrors struct {
	answer      *schemas.BifrostError // S3's answer from the bucket's region
	wrongRegion *schemas.BifrostError // S3 redirected: the key's region is not the bucket's
	local       *schemas.BifrostError // the request never got an S3 answer
}

// status records a non-success S3 status. The key's regional endpoint is not the bucket's when S3
// answers with a 3xx, or names another region in x-amz-bucket-region: a bucket in a region launched
// after March 2019 answers a wrong-region request with 400 instead of a redirect. Such a response is
// reported as a 400 that names the bucket's region, because a redirect status is nothing a client can
// act on. Any other status is S3's answer from the bucket's region, passed in already built.
func (e *s3KeyErrors) status(statusCode int, header http.Header, bucket, keyRegion string, answer *schemas.BifrostError) {
	bucketRegion := header.Get("x-amz-bucket-region")
	redirected := statusCode >= 300 && statusCode < 400
	if !redirected && (bucketRegion == "" || strings.EqualFold(bucketRegion, keyRegion)) {
		e.answer = answer
		return
	}
	msg := fmt.Sprintf("s3 bucket %q is not in the key's region %s (S3 answered %d)", bucket, keyRegion, statusCode)
	if bucketRegion != "" {
		msg = fmt.Sprintf("s3 bucket %q is in region %s, not the key's region %s; add a bedrock key for %s", bucket, bucketRegion, keyRegion, bucketRegion)
	}
	e.wrongRegion = providerUtils.NewProviderAPIError(msg, nil, http.StatusBadRequest, nil, nil)
}

// result is the error to return once every key has failed.
func (e *s3KeyErrors) result() *schemas.BifrostError {
	if e.answer != nil {
		return e.answer
	}
	if e.wrongRegion != nil {
		return e.wrongRegion
	}
	return e.local
}

// parseS3URI parses an S3 URI (s3://bucket/key or bucket-name) and returns bucket name and key.
func parseS3URI(uri string) (bucket, key string) {
	if rest, ok := strings.CutPrefix(uri, "s3://"); ok {
		bucket, key, _ = strings.Cut(rest, "/")
	} else {
		// Assume it's just a bucket name
		bucket = uri
	}
	return
}

// bedrockS3LocationFromURL converts an s3:// content URL into the s3Location member of
// a Converse source union, so the object reference travels with the request instead of
// its bytes.
//
// Converse resolves S3 objects itself -- s3Location is a documented member of both
// DocumentSource and ImageSource -- which means Bifrost neither has to download the
// object nor squeeze it through the 25 MiB inline cap. ok is false for anything that is
// not an s3:// URI, leaving the caller's existing http(s) fetch path in charge.
//
// A bucket-only URI ("s3://bucket") is rejected: Converse needs an object, and parseS3URI
// happily returns an empty key for it.
func bedrockS3LocationFromURL(rawURL string) (*BedrockS3Location, bool) {
	if !strings.HasPrefix(rawURL, "s3://") {
		return nil, false
	}
	bucket, key := parseS3URI(rawURL)
	if bucket == "" || key == "" {
		return nil, false
	}
	return &BedrockS3Location{URI: rawURL}, true
}

// bedrockS3LocationUnsupportedError refuses an s3:// reference bound for a model whose
// Converse backend cannot read it. See schemas.BedrockModelSupportsS3Location for why the
// alternative is not "let Bedrock reject it": Bedrock does not reject it, it drops the
// source member and lets the model fail on the resulting empty source, several layers
// away from anything the caller wrote.
//
// inlineHint names the working alternative for this content kind, because the two differ:
// a document travels as base64 file_data, an image as a data: URL. Presigning is offered as
// the other way out for the same reason Vertex's classifyURLSource offers it: Bifrost cannot
// fetch the object on the caller's behalf here, since AWS credentials live on
// BedrockKeyConfig and never reach a request converter.
func bedrockS3LocationUnsupportedError(model, kind, rawURL, inlineHint string) error {
	return providerUtils.InvalidRequestErrorf(
		"model %q does not support s3:// references on Bedrock Converse (%s %s): the s3Location source is dropped for this model and the request then fails inside the model itself. Send the %s %s, or presign the object to an https:// URL",
		model, kind, rawURL, kind, inlineHint,
	)
}

// S3ListObjectsResponse represents S3 ListObjectsV2 response.
type S3ListObjectsResponse struct {
	Contents              []S3Object `json:"contents"`
	IsTruncated           bool       `json:"isTruncated"`
	NextContinuationToken string     `json:"nextContinuationToken,omitempty"`
}

// S3Object represents an S3 object in list response.
type S3Object struct {
	Key          string    `json:"key"`
	Size         int64     `json:"size"`
	LastModified time.Time `json:"lastModified"`
}

// parseS3ListResponse parses S3 ListObjectsV2 XML response.
func parseS3ListResponse(body []byte, resp *S3ListObjectsResponse) error {
	// S3 returns XML, so we need to parse it
	// Try JSON first (some S3-compatible services return JSON)
	if err := sonic.Unmarshal(body, resp); err == nil && len(resp.Contents) > 0 {
		return nil
	}

	// Parse XML using simple string matching for key fields
	// This is a lightweight approach that doesn't require encoding/xml
	bodyStr := string(body)

	// Parse IsTruncated
	if strings.Contains(bodyStr, "<IsTruncated>true</IsTruncated>") {
		resp.IsTruncated = true
	}

	// Parse NextContinuationToken
	if start := strings.Index(bodyStr, "<NextContinuationToken>"); start >= 0 {
		start += len("<NextContinuationToken>")
		if end := strings.Index(bodyStr[start:], "</NextContinuationToken>"); end >= 0 {
			resp.NextContinuationToken = bodyStr[start : start+end]
		}
	}

	// Parse Contents
	contents := bodyStr
	for {
		start := strings.Index(contents, "<Contents>")
		if start < 0 {
			break
		}
		end := strings.Index(contents[start:], "</Contents>")
		if end < 0 {
			break
		}

		contentBlock := contents[start : start+end+len("</Contents>")]
		contents = contents[start+end+len("</Contents>"):]

		obj := S3Object{}

		// Parse Key
		if keyStart := strings.Index(contentBlock, "<Key>"); keyStart >= 0 {
			keyStart += len("<Key>")
			if keyEnd := strings.Index(contentBlock[keyStart:], "</Key>"); keyEnd >= 0 {
				obj.Key = html.UnescapeString(contentBlock[keyStart : keyStart+keyEnd])
			}
		}

		// Parse Size
		if sizeStart := strings.Index(contentBlock, "<Size>"); sizeStart >= 0 {
			sizeStart += len("<Size>")
			if sizeEnd := strings.Index(contentBlock[sizeStart:], "</Size>"); sizeEnd >= 0 {
				sizeStr := contentBlock[sizeStart : sizeStart+sizeEnd]
				fmt.Sscanf(sizeStr, "%d", &obj.Size)
			}
		}

		// Parse LastModified
		if lmStart := strings.Index(contentBlock, "<LastModified>"); lmStart >= 0 {
			lmStart += len("<LastModified>")
			if lmEnd := strings.Index(contentBlock[lmStart:], "</LastModified>"); lmEnd >= 0 {
				lmStr := contentBlock[lmStart : lmStart+lmEnd]
				if t, err := time.Parse(time.RFC3339Nano, lmStr); err == nil {
					obj.LastModified = t
				}
			}
		}

		if obj.Key != "" {
			resp.Contents = append(resp.Contents, obj)
		}
	}

	return nil
}

// ==================== BEDROCK FILE TYPE CONVERTERS ====================

// ToBedrockFileUploadResponse converts a Bifrost file upload response to Bedrock format.
func ToBedrockFileUploadResponse(resp *schemas.BifrostFileUploadResponse) *BedrockFileUploadResponse {
	if resp == nil {
		return nil
	}

	// Parse S3 URI to get bucket and key
	bucket, key := parseS3URI(resp.ID)

	return &BedrockFileUploadResponse{
		S3Uri:       resp.ID,
		Bucket:      bucket,
		Key:         key,
		SizeBytes:   resp.Bytes,
		ContentType: "application/jsonl",
		CreatedAt:   resp.CreatedAt,
	}
}

// ToBedrockFileListResponse converts a Bifrost file list response to Bedrock format.
func ToBedrockFileListResponse(resp *schemas.BifrostFileListResponse) *BedrockFileListResponse {
	if resp == nil {
		return nil
	}

	files := make([]BedrockFileInfo, len(resp.Data))
	for i, f := range resp.Data {
		_, key := parseS3URI(f.ID)
		files[i] = BedrockFileInfo{
			S3Uri:        f.ID,
			Key:          key,
			SizeBytes:    f.Bytes,
			LastModified: f.CreatedAt,
		}
	}

	return &BedrockFileListResponse{
		Files:       files,
		IsTruncated: resp.HasMore,
	}
}

// ToBedrockFileRetrieveResponse converts a Bifrost file retrieve response to Bedrock format.
func ToBedrockFileRetrieveResponse(resp *schemas.BifrostFileRetrieveResponse) *BedrockFileRetrieveResponse {
	if resp == nil {
		return nil
	}

	_, key := parseS3URI(resp.ID)

	return &BedrockFileRetrieveResponse{
		S3Uri:        resp.ID,
		Key:          key,
		SizeBytes:    resp.Bytes,
		LastModified: resp.CreatedAt,
		ContentType:  "application/jsonl",
	}
}

// ToBedrockFileDeleteResponse converts a Bifrost file delete response to Bedrock format.
func ToBedrockFileDeleteResponse(resp *schemas.BifrostFileDeleteResponse) *BedrockFileDeleteResponse {
	if resp == nil {
		return nil
	}

	return &BedrockFileDeleteResponse{
		S3Uri:   resp.ID,
		Deleted: resp.Deleted,
	}
}

// ToBedrockFileContentResponse converts a Bifrost file content response to Bedrock format.
func ToBedrockFileContentResponse(resp *schemas.BifrostFileContentResponse) *BedrockFileContentResponse {
	if resp == nil {
		return nil
	}

	return &BedrockFileContentResponse{
		S3Uri:       resp.FileID,
		Content:     resp.Content,
		ContentType: resp.ContentType,
		SizeBytes:   int64(len(resp.Content)),
	}
}

// ==================== S3 API XML FORMATTERS ====================

// ToS3ListObjectsV2XML converts a Bifrost file list response to S3 ListObjectsV2 XML format.
func ToS3ListObjectsV2XML(resp *schemas.BifrostFileListResponse, bucket, prefix string, maxKeys int) []byte {
	if resp == nil {
		return []byte(`<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"></ListBucketResult>`)
	}

	var sb strings.Builder
	sb.WriteString(`<?xml version="1.0" encoding="UTF-8"?>`)
	sb.WriteString(`<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">`)
	sb.WriteString(fmt.Sprintf("<Name>%s</Name>", bucket))
	sb.WriteString(fmt.Sprintf("<Prefix>%s</Prefix>", prefix))
	sb.WriteString(fmt.Sprintf("<KeyCount>%d</KeyCount>", len(resp.Data)))
	sb.WriteString(fmt.Sprintf("<MaxKeys>%d</MaxKeys>", maxKeys))
	if resp.HasMore {
		sb.WriteString("<IsTruncated>true</IsTruncated>")
		if resp.After != nil && *resp.After != "" {
			sb.WriteString(fmt.Sprintf("<NextContinuationToken>%s</NextContinuationToken>", *resp.After))
		}
	} else {
		sb.WriteString("<IsTruncated>false</IsTruncated>")
	}

	for _, f := range resp.Data {
		// Extract key from S3 URI
		_, key := parseS3URI(f.ID)
		sb.WriteString("<Contents>")
		sb.WriteString(fmt.Sprintf("<Key>%s</Key>", key))
		sb.WriteString(fmt.Sprintf("<Size>%d</Size>", f.Bytes))
		if f.CreatedAt > 0 {
			sb.WriteString(fmt.Sprintf("<LastModified>%s</LastModified>", time.Unix(f.CreatedAt, 0).UTC().Format(time.RFC3339)))
		}
		sb.WriteString("<StorageClass>STANDARD</StorageClass>")
		sb.WriteString("</Contents>")
	}

	sb.WriteString("</ListBucketResult>")
	return []byte(sb.String())
}

// ToS3ErrorXML converts an error to S3 error XML format.
func ToS3ErrorXML(code, message, resource, requestID string) []byte {
	var sb strings.Builder
	sb.WriteString(`<?xml version="1.0" encoding="UTF-8"?>`)
	sb.WriteString("<Error>")
	sb.WriteString(fmt.Sprintf("<Code>%s</Code>", code))
	sb.WriteString(fmt.Sprintf("<Message>%s</Message>", message))
	sb.WriteString(fmt.Sprintf("<Resource>%s</Resource>", resource))
	sb.WriteString(fmt.Sprintf("<RequestId>%s</RequestId>", requestID))
	sb.WriteString("</Error>")
	return []byte(sb.String())
}
