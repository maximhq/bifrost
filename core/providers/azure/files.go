package azure

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/maximhq/bifrost/core/providers/anthropic"
	"github.com/maximhq/bifrost/core/providers/openai"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/valyala/fasthttp"
)

// setAzureAuth sets the Azure authentication header on the request for OpenAI models.
// It handles authentication in order of priority:
// 1. Service Principal (client ID/secret/tenant ID) - uses Bearer token
// 2. Context token - uses Bearer token
// 3. API key - uses api-key header
// 4. DefaultAzureCredential auto-detection (managed identity, workload identity, env vars, CLI)
func (provider *AzureProvider) setAzureAuth(ctx context.Context, req *fasthttp.Request, key schemas.Key) *schemas.BifrostError {
	// Service Principal authentication
	if key.AzureKeyConfig != nil && key.AzureKeyConfig.ClientID != nil &&
		key.AzureKeyConfig.ClientSecret != nil && key.AzureKeyConfig.TenantID != nil && key.AzureKeyConfig.ClientID.GetValue() != "" && key.AzureKeyConfig.ClientSecret.GetValue() != "" && key.AzureKeyConfig.TenantID.GetValue() != "" {
		cred, err := provider.getOrCreateAuth(key.AzureKeyConfig.TenantID.GetValue(), key.AzureKeyConfig.ClientID.GetValue(), key.AzureKeyConfig.ClientSecret.GetValue())
		if err != nil {
			return providerUtils.NewBifrostOperationError("failed to get or create Azure authentication", err)
		}

		scopes := getAzureScopes(key.AzureKeyConfig.Scopes)

		token, err := cred.GetToken(ctx, policy.TokenRequestOptions{
			Scopes: scopes,
		})
		if err != nil {
			return providerUtils.NewBifrostOperationError("failed to get Azure access token", err)
		}

		if token.Token == "" {
			return providerUtils.NewBifrostOperationError("azure access token is empty", fmt.Errorf("token is empty"))
		}

		req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", token.Token))
		req.Header.Del("api-key")
		return nil
	}

	// Context token authentication
	if authToken, ok := ctx.Value(AzureAuthorizationTokenKey).(string); ok && authToken != "" {
		req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", authToken))
		req.Header.Del("api-key")
		return nil
	}

	// API key authentication
	value := key.Value.GetValue()
	if value != "" {
		req.Header.Del("Authorization")
		req.Header.Set("api-key", value)
		return nil
	}

	// No explicit credentials - attempt DefaultAzureCredential auto-detection.
	scopes := getAzureScopes(nil)
	if key.AzureKeyConfig != nil {
		scopes = getAzureScopes(key.AzureKeyConfig.Scopes)
	}

	cred, err := provider.getOrCreateDefaultAzureCredential()
	if err != nil {
		return providerUtils.NewBifrostOperationError("no credentials provided and DefaultAzureCredential unavailable", err)
	}

	token, err := cred.GetToken(ctx, policy.TokenRequestOptions{Scopes: scopes})
	if err != nil {
		return providerUtils.NewBifrostOperationError("no credentials provided and DefaultAzureCredential failed to get token", err)
	}

	if token.Token == "" {
		return providerUtils.NewBifrostOperationError("no credentials provided and DefaultAzureCredential returned empty token", fmt.Errorf("token is empty"))
	}

	req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", token.Token))
	req.Header.Del("api-key")
	return nil
}

// AzureFileResponse represents an Azure file response (same as OpenAI).
type AzureFileResponse struct {
	ID            string              `json:"id"`
	Object        string              `json:"object"`
	Bytes         int64               `json:"bytes"`
	CreatedAt     int64               `json:"created_at"`
	Filename      string              `json:"filename"`
	Purpose       schemas.FilePurpose `json:"purpose"`
	Status        string              `json:"status,omitempty"`
	StatusDetails *string             `json:"status_details,omitempty"`
}

// ToBifrostFileUploadResponse converts Azure file response to Bifrost response.
func (r *AzureFileResponse) ToBifrostFileUploadResponse(providerName schemas.ModelProvider, latency time.Duration, sendBackRawResponse bool, rawResponse interface{}) *schemas.BifrostFileUploadResponse {
	resp := &schemas.BifrostFileUploadResponse{
		ID:             r.ID,
		Object:         r.Object,
		Bytes:          r.Bytes,
		CreatedAt:      r.CreatedAt,
		Filename:       r.Filename,
		Purpose:        r.Purpose,
		Status:         openai.ToBifrostFileStatus(r.Status),
		StatusDetails:  r.StatusDetails,
		StorageBackend: schemas.FileStorageAPI,
		ExtraFields: schemas.BifrostResponseExtraFields{
			Latency: latency.Milliseconds(),
		},
	}

	if sendBackRawResponse {
		resp.ExtraFields.RawResponse = rawResponse
	}

	return resp
}

// Microsoft Foundry keeps Claude files in a store of their own at {endpoint}/anthropic/v1/files,
// apart from the Azure OpenAI files at /openai/v1/files: a file id from one store is not found in
// the other. The Claude store speaks Anthropic's Files API and takes x-api-key or an Entra bearer
// token, not api-key. A caller picks it with x-bf-file-store: anthropic
// (schemas.BifrostContextKeyFileStore), and the File* methods then hand over to the claudeFile*
// methods below. They send what the Anthropic provider sends, including the Files API beta, whose
// response shapes (a list paged with has_more and after_id) are the ones the Anthropic types read.

// claudeFileStoreCall sends one request to the Claude file store of key's Foundry resource and
// returns the decoded response body and its content type. setBody, when set, attaches the request
// body once authentication has succeeded, so an upload is only opened for a request that is sent.
func (provider *AzureProvider) claudeFileStoreCall(ctx *schemas.BifrostContext, key schemas.Key, method, path string, setBody func(req *fasthttp.Request) *schemas.BifrostError) ([]byte, string, time.Duration, *schemas.BifrostError) {
	endpoint := resolveAzureEndpoint(ctx, key, provider.networkConfig.BaseURL)
	if endpoint == "" {
		return nil, "", 0, providerUtils.NewConfigurationError("endpoint not set")
	}
	authHeaders, bifrostErr := provider.getAzureAuthHeaders(ctx, key, true)
	if bifrostErr != nil {
		return nil, "", 0, bifrostErr
	}

	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)

	providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)
	req.SetRequestURI(endpoint + "/anthropic/v1/files" + path)
	req.Header.SetMethod(method)
	for k, v := range authHeaders {
		req.Header.Set(k, v)
	}
	req.Header.Set("anthropic-version", resolveAnthropicVersion(ctx))
	// Keep the anthropic-beta values the extra headers set and add the Files API beta.
	beta := anthropic.AnthropicFilesAPIBetaHeader
	if existing := string(req.Header.Peek(anthropic.AnthropicBetaHeader)); existing != "" {
		beta = existing
		if !slices.ContainsFunc(strings.Split(existing, ","), func(b string) bool {
			return strings.TrimSpace(b) == anthropic.AnthropicFilesAPIBetaHeader
		}) {
			beta += "," + anthropic.AnthropicFilesAPIBetaHeader
		}
	}
	req.Header.Set(anthropic.AnthropicBetaHeader, beta)
	if setBody != nil {
		if bifrostErr := setBody(req); bifrostErr != nil {
			return nil, "", 0, bifrostErr
		}
	}

	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, "", latency, bifrostErr
	}
	if resp.StatusCode() < fasthttp.StatusOK || resp.StatusCode() >= fasthttp.StatusMultipleChoices {
		return nil, "", latency, providerUtils.SetErrorLatency(anthropic.ParseAnthropicError(resp), latency)
	}
	body, err := providerUtils.CheckAndDecodeBody(resp)
	if err != nil {
		return nil, "", latency, providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseDecode, err)
	}
	return append([]byte(nil), body...), string(resp.Header.ContentType()), latency, nil
}

// claudeFileUpload uploads a file to Foundry's Claude store, which takes the file alone: no purpose.
func (provider *AzureProvider) claudeFileUpload(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostFileUploadRequest) (*schemas.BifrostFileUploadResponse, *schemas.BifrostError) {
	if len(request.File) == 0 && request.FileSource == nil {
		return nil, providerUtils.NewBifrostOperationError("file content is required", nil)
	}
	filename := request.Filename
	if filename == "" {
		filename = "file"
	}
	contentType := ""
	if request.ContentType != nil {
		contentType = strings.TrimSpace(*request.ContentType)
	}

	body, _, latency, bifrostErr := provider.claudeFileStoreCall(ctx, key, http.MethodPost, "", func(req *fasthttp.Request) *schemas.BifrostError {
		// Streamed from its source while the request is written; ReleaseRequest closes it.
		upload, err := providerUtils.NewMultipartFileUploadWithType(nil, "file", filename, contentType, providerUtils.FileUploadSource(request))
		if err != nil {
			return providerUtils.NewBifrostOperationError("failed to build multipart upload body", err)
		}
		req.Header.SetContentType(upload.ContentType)
		req.SetBodyStream(upload.Body, upload.Size)
		return nil
	})
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	var fileResp anthropic.AnthropicFileResponse
	sendBackRawRequest := providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest)
	sendBackRawResponse := providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse)
	rawRequest, rawResponse, bifrostErr := providerUtils.HandleProviderResponse(body, &fileResp, nil, sendBackRawRequest, sendBackRawResponse)
	if bifrostErr != nil {
		return nil, bifrostErr
	}
	return fileResp.ToBifrostFileUploadResponse(latency, sendBackRawRequest, sendBackRawResponse, rawRequest, rawResponse), nil
}

// claudeFileList lists the Claude store of each key in turn, exhausting one key's pages before
// moving to the next, the way FileList pages the Azure OpenAI store.
func (provider *AzureProvider) claudeFileList(ctx *schemas.BifrostContext, keys []schemas.Key, request *schemas.BifrostFileListRequest) (*schemas.BifrostFileListResponse, *schemas.BifrostError) {
	if len(keys) == 0 {
		return nil, providerUtils.NewConfigurationError("no Azure keys available for file list operation")
	}
	helper, err := providerUtils.NewSerialListHelper(keys, request.After, provider.logger, true)
	if err != nil {
		return nil, providerUtils.NewBifrostOperationError("invalid pagination cursor", err)
	}
	key, nativeCursor, ok := helper.GetCurrentKey()
	if !ok {
		return &schemas.BifrostFileListResponse{Object: "list", Data: []schemas.FileObject{}}, nil
	}

	values := url.Values{}
	if request.Limit > 0 {
		values.Set("limit", strconv.Itoa(request.Limit))
	}
	if nativeCursor != "" {
		values.Set("after_id", nativeCursor)
	}
	query := ""
	if encoded := values.Encode(); encoded != "" {
		query = "?" + encoded
	}
	body, _, latency, bifrostErr := provider.claudeFileStoreCall(ctx, key, http.MethodGet, query, nil)
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	var listResp anthropic.AnthropicFileListResponse
	sendBackRawRequest := providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest)
	sendBackRawResponse := providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse)
	if _, _, bifrostErr := providerUtils.HandleProviderResponse(body, &listResp, nil, sendBackRawRequest, sendBackRawResponse); bifrostErr != nil {
		return nil, bifrostErr
	}
	files := make([]schemas.FileObject, 0, len(listResp.Data))
	var lastFileID string
	for i := range listResp.Data {
		files = append(files, listResp.Data[i].ToBifrostFileObject())
		lastFileID = listResp.Data[i].ID
	}

	nextCursor, hasMore := helper.BuildNextCursor(listResp.HasMore, lastFileID)
	bifrostResp := &schemas.BifrostFileListResponse{
		Object:      "list",
		Data:        files,
		HasMore:     hasMore,
		ExtraFields: schemas.BifrostResponseExtraFields{Latency: latency.Milliseconds()},
	}
	if nextCursor != "" {
		bifrostResp.After = &nextCursor
	}
	return bifrostResp, nil
}

// claudeFileRetrieve reads a file's metadata from the Claude store, trying each key until one finds it.
func (provider *AzureProvider) claudeFileRetrieve(ctx *schemas.BifrostContext, keys []schemas.Key, request *schemas.BifrostFileRetrieveRequest) (*schemas.BifrostFileRetrieveResponse, *schemas.BifrostError) {
	escapedFileID, bifrostErr := claudeFileStorePath(request.FileID, keys, "retrieve")
	if bifrostErr != nil {
		return nil, bifrostErr
	}
	sendBackRawRequest := providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest)
	sendBackRawResponse := providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse)

	var lastErr *schemas.BifrostError
	for _, key := range keys {
		body, _, latency, bifrostErr := provider.claudeFileStoreCall(ctx, key, http.MethodGet, "/"+escapedFileID, nil)
		if bifrostErr != nil {
			lastErr = bifrostErr
			continue
		}
		var fileResp anthropic.AnthropicFileResponse
		rawRequest, rawResponse, bifrostErr := providerUtils.HandleProviderResponse(body, &fileResp, nil, sendBackRawRequest, sendBackRawResponse)
		if bifrostErr != nil {
			lastErr = bifrostErr
			continue
		}
		return fileResp.ToBifrostFileRetrieveResponse(latency, sendBackRawRequest, sendBackRawResponse, rawRequest, rawResponse), nil
	}
	return nil, lastErr
}

// claudeFileDelete deletes a file from the Claude store, trying each key until one deletes it.
func (provider *AzureProvider) claudeFileDelete(ctx *schemas.BifrostContext, keys []schemas.Key, request *schemas.BifrostFileDeleteRequest) (*schemas.BifrostFileDeleteResponse, *schemas.BifrostError) {
	escapedFileID, bifrostErr := claudeFileStorePath(request.FileID, keys, "delete")
	if bifrostErr != nil {
		return nil, bifrostErr
	}
	sendBackRawRequest := providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest)
	sendBackRawResponse := providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse)

	var lastErr *schemas.BifrostError
	for _, key := range keys {
		body, _, latency, bifrostErr := provider.claudeFileStoreCall(ctx, key, http.MethodDelete, "/"+escapedFileID, nil)
		if bifrostErr != nil {
			lastErr = bifrostErr
			continue
		}
		result := &schemas.BifrostFileDeleteResponse{
			ID:          request.FileID,
			Object:      "file",
			Deleted:     true,
			ExtraFields: schemas.BifrostResponseExtraFields{Latency: latency.Milliseconds()},
		}
		if len(body) == 0 { // 204 No Content
			return result, nil
		}
		var deleteResp anthropic.AnthropicFileDeleteResponse
		rawRequest, rawResponse, bifrostErr := providerUtils.HandleProviderResponse(body, &deleteResp, nil, sendBackRawRequest, sendBackRawResponse)
		if bifrostErr != nil {
			lastErr = bifrostErr
			continue
		}
		result.ID = deleteResp.ID
		result.Deleted = deleteResp.Type == "file_deleted"
		if sendBackRawRequest {
			result.ExtraFields.RawRequest = rawRequest
		}
		if sendBackRawResponse {
			result.ExtraFields.RawResponse = rawResponse
		}
		return result, nil
	}
	return nil, lastErr
}

// claudeFileContent downloads a file from the Claude store, trying each key until one finds it.
// Only files that code execution or skills created can be downloaded; the store refuses the rest
// with a 400 that keeps its Anthropic error type and message.
func (provider *AzureProvider) claudeFileContent(ctx *schemas.BifrostContext, keys []schemas.Key, request *schemas.BifrostFileContentRequest) (*schemas.BifrostFileContentResponse, *schemas.BifrostError) {
	escapedFileID, bifrostErr := claudeFileStorePath(request.FileID, keys, "content")
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	var lastErr *schemas.BifrostError
	for _, key := range keys {
		body, contentType, latency, bifrostErr := provider.claudeFileStoreCall(ctx, key, http.MethodGet, "/"+escapedFileID+"/content", nil)
		if bifrostErr != nil {
			lastErr = bifrostErr
			continue
		}
		if contentType == "" {
			contentType = "application/octet-stream"
		}
		return &schemas.BifrostFileContentResponse{
			FileID:      request.FileID,
			Content:     body,
			ContentType: contentType,
			ExtraFields: schemas.BifrostResponseExtraFields{Latency: latency.Milliseconds()},
		}, nil
	}
	return nil, lastErr
}

// claudeFileStorePath checks a by-id Claude store operation's input and returns the escaped file id.
func claudeFileStorePath(fileID string, keys []schemas.Key, operation string) (string, *schemas.BifrostError) {
	if fileID == "" {
		return "", providerUtils.NewBifrostOperationError("file_id is required", nil)
	}
	if len(keys) == 0 {
		return "", providerUtils.NewConfigurationError("no Azure keys available for file " + operation + " operation")
	}
	return providerUtils.EscapeResourceID(fileID, "file_id")
}
