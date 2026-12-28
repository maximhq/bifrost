package vertex

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/valyala/fasthttp"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"

	"github.com/bytedance/sonic"
	"github.com/google/uuid"
	"github.com/maximhq/bifrost/core/providers/anthropic"
	"github.com/maximhq/bifrost/core/providers/gemini"
	"github.com/maximhq/bifrost/core/providers/openai"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	schemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/tidwall/gjson"
)

type VertexError struct {
	Error struct {
		Code    int                                   `json:"code"`
		Message string                                `json:"message"`
		Status  string                                `json:"status"`
		Details []gemini.GeminiGenerationErrorDetails `json:"details"`
	} `json:"error"`
}

// vertexLocationsPathRe matches /locations/{region} in Vertex API paths for region replacement.
var vertexLocationsPathRe = regexp.MustCompile(`/locations/[^/]+`)

var vertexProjectsPathRe = regexp.MustCompile(`/projects/[^/]+`)

// vertexBodyProjectsRe matches projects/{project} inside one resource-name string, at its start or after a "/".
var vertexBodyProjectsRe = regexp.MustCompile(`(^|/)projects/[^/]+`)

// defaultCredentialsCacheKey is the sentinel pool key used when AuthCredentials
// is empty and we fall back to google.FindDefaultCredentials.
const defaultCredentialsCacheKey = "__default_credentials__"

// geminiImageURLSchemes is the image URL scheme allowlist Vertex applies when it
// routes a request through the Gemini converter. Vertex natively accepts gs://
// FileData URIs (in addition to http(s)), so we extend the Gemini-default list
// with "gs".
var geminiImageURLSchemes = []string{"http", "https", "gs"}

// urlSourceDisposition says what to do with one URL-sourced image or document
// before it is handed to a Vertex converter. The right answer is a function of
// both the scheme and the target model family, not the scheme alone -- see
// classifyURLSource.
type urlSourceDisposition int

const (
	// urlSourceForward hands the reference to the converter untouched.
	urlSourceForward urlSourceDisposition = iota
	// urlSourceFetchHTTP downloads over http(s) via providerUtils.FetchAndEncodeURL.
	urlSourceFetchHTTP
	// urlSourceFetchGCS downloads from Cloud Storage with the request key's Google
	// credentials and inlines the bytes.
	urlSourceFetchGCS
)

// classifyURLSource decides how a single URL source reaches Vertex.
//
// The scheme alone is not enough: the two model families served by this provider accept
// different source types, so the same URL is forwarded for one and downloaded for the
// other.
//
// http(s) -- always fetched, for both families. Vertex's FileData is documented as Cloud
// Storage only ("fileUri: Required. The URI of the file in Google Cloud Storage" -- the v1
// aiplatform discovery document), so an https URI has no supported form here. Forwarding
// one was measured against harness 47.10 and Vertex rejected all six endpoint shapes with
// "Cannot fetch content from the provided URL ... Status:
// URL_REJECTED-REJECTED_FC_TOO_MANY_PENDING" after ~59s each: the server-side crawler is
// undocumented best-effort and saturates. Inlining costs a download but is deterministic.
//
// YouTube -- forwarded for Gemini/Gemma. Vertex documents a YouTube video URL as a fileUri it
// reads itself, and downloading one yields only the watch page, never the video.
//
// gs:// -- forwarded for Gemini/Gemma as fileData.fileUri. This is the documented form, it
// resolves under the caller's own project IAM with no crawler involved, and it sidesteps
// the 25 MiB inline cap, which is what makes multi-hundred-MB video inputs viable at all.
//
// gs:// -- fetched from Cloud Storage for the Anthropic family, using the request key's own
// Google credentials. Anthropic lists "Input sources (URL sources for images and documents,
// Files API)" under "Features not supported" for Claude on Google Cloud, and the vision and
// PDF-support guides both state that "On Amazon Bedrock and Google Cloud, only
// base64-encoded sources are currently available". No URL form reaches Claude-on-Vertex, so
// forwarding the URI would be a guaranteed 400.
//
// data: -- forwarded. The Gemini converter turns it into an inlineData blob, and the
// Anthropic path already expects a data URI.
//
// Anything else -- s3://, scheme-less, unparseable -- is unsupported for both families.
// Vertex cannot resolve it and Bifrost has no credentials to fetch it: AWS credentials
// live only on BedrockKeyConfig, and core cannot reach framework/objectstore without a
// module cycle. Callers should presign to https instead.
func classifyURLSource(rawURL string, isAnthropicFamily bool) urlSourceDisposition {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return urlSourceForward
	}
	switch parsed.Scheme {
	case "http", "https":
		if !isAnthropicFamily && gemini.IsYouTubeHost(parsed.Hostname()) {
			return urlSourceForward
		}
		return urlSourceFetchHTTP
	case "data":
		return urlSourceForward
	case "gs":
		if isAnthropicFamily {
			return urlSourceFetchGCS
		}
		return urlSourceForward
	default:
		return urlSourceForward
	}
}

// vertexCredentialIdentity returns the string that identifies which credentials a key authenticates
// with: a canonical description of the AWS workload identity config when federation is configured,
// otherwise the raw auth credentials JSON, or "" for Application Default Credentials. It is the
// input to getClientKey, so keys with identical credentials share one cached token source.
func vertexCredentialIdentity(key schemas.Key) string {
	if key.VertexKeyConfig == nil {
		return ""
	}
	if key.VertexKeyConfig.AWSWorkloadIdentity.IsSet() {
		return awsWorkloadIdentityCacheIdentity(key.VertexKeyConfig.AWSWorkloadIdentity)
	}
	return key.VertexKeyConfig.AuthCredentials.GetValue()
}

// getClientKey generates a unique key for caching token sources.
// It uses a hash of the credential identity for security.
func getClientKey(credentialIdentity string) string {
	if credentialIdentity == "" {
		return defaultCredentialsCacheKey
	}
	hash := sha256.Sum256([]byte(credentialIdentity))
	return hex.EncodeToString(hash[:])
}

// removeVertexClient evicts a cached token source from the pool.
// This should be called when:
// - API returns authentication/authorization errors (401, 403)
// - Token acquisition fails (tokenSource.Token() error)
// This forces the next request to re-create the token source from scratch.
func (provider *VertexProvider) removeVertexClient(key schemas.Key) {
	clientKey := getClientKey(vertexCredentialIdentity(key))
	provider.tokenSources.Delete(clientKey)
}

// VertexProvider implements the Provider interface for Google's Vertex AI API.
type VertexProvider struct {
	logger              schemas.Logger        // Logger for provider operations
	client              *fasthttp.Client      // HTTP client for unary API requests (ReadTimeout bounds overall response)
	streamingClient     *fasthttp.Client      // HTTP client for streaming API requests (no ReadTimeout; idle governed by NewIdleTimeoutReader)
	authHTTPClient      *http.Client          // net/http client for OAuth token exchange and refresh, routed through proxy_config like the fasthttp clients
	networkConfig       schemas.NetworkConfig // Network configuration including extra headers
	sendBackRawRequest  bool                  // Whether to include raw request in BifrostResponse
	sendBackRawResponse bool                  // Whether to include raw response in BifrostResponse
	disableStore        bool                  // Whether to force store=false on publisher Responses API requests

	// tokenSources caches oauth2.TokenSource instances keyed by a hash of the auth
	// credentials. The Google TokenSource handles token refresh and expiry, so caching
	// the source avoids re-parsing credentials JSON on every request. It is per provider
	// because each source is bound to authHTTPClient: a config change rebuilds the
	// provider, and a source built for the old proxy must not outlive it.
	// Entries are evicted by removeVertexClient on 401/403 or token-acquisition errors.
	tokenSources sync.Map
}

// NewVertexProvider creates a new Vertex provider instance.
// It initializes the HTTP client with the provided configuration and sets up response pools.
// The client is configured with timeouts, concurrency limits, and optional proxy settings.
func NewVertexProvider(config *schemas.ProviderConfig, logger schemas.Logger) (*VertexProvider, error) {
	config.CheckAndSetDefaults()
	requestTimeout := time.Second * time.Duration(config.NetworkConfig.DefaultRequestTimeoutInSeconds)
	client := &fasthttp.Client{
		ReadTimeout:            requestTimeout,
		WriteTimeout:           requestTimeout,
		MaxConnsPerHost:        config.NetworkConfig.MaxConnsPerHost,
		MaxIdleConnDuration:    time.Second * time.Duration(config.NetworkConfig.KeepAliveTimeoutInSeconds),
		MaxConnWaitTimeout:     requestTimeout,
		MaxConnDuration:        time.Second * time.Duration(schemas.DefaultMaxConnDurationInSeconds),
		ConnPoolStrategy:       fasthttp.FIFO,
		DisablePathNormalizing: true,
	}
	client = providerUtils.ConfigureProxy(client, config.ProxyConfig, logger)
	client = providerUtils.ConfigureDialer(client, config.NetworkConfig.AllowPrivateNetwork)
	client = providerUtils.ConfigureTLS(client, config.NetworkConfig, logger)
	streamingClient := providerUtils.BuildStreamingClient(client)
	return &VertexProvider{
		logger:              logger,
		client:              client,
		streamingClient:     streamingClient,
		authHTTPClient:      providerUtils.NewProviderHTTPClient(config.ProxyConfig, config.NetworkConfig, logger),
		networkConfig:       config.NetworkConfig,
		sendBackRawRequest:  config.SendBackRawRequest,
		sendBackRawResponse: config.SendBackRawResponse,
		disableStore:        config.OpenAIConfig != nil && config.OpenAIConfig.DisableStore,
	}, nil
}

const cloudPlatformScope = "https://www.googleapis.com/auth/cloud-platform"

// getAuthTokenSource returns an authenticated token source for Vertex AI API requests.
// Token sources are cached in provider.tokenSources keyed by a hash of the credential
// identity (see vertexCredentialIdentity). The Google oauth2.TokenSource handles token
// refresh and expiry internally, so caching the source is safe and avoids re-parsing
// credentials on every request.
//
// Auth mode precedence: aws_workload_identity (AWS→GCP Workload Identity Federation),
// then auth_credentials JSON, then Application Default Credentials.
//
// Token exchange and refresh go through provider.authHTTPClient, carried on the
// context via oauth2.HTTPClient: the Google token sources keep that context for
// every refresh, so the proxy applies for the life of the source. Metadata-server
// credentials (GCE, GKE workload identity) use the metadata package's own client,
// which is right: link-local metadata traffic must never be proxied.
func (provider *VertexProvider) getAuthTokenSource(key schemas.Key) (oauth2.TokenSource, error) {
	authCredentials := key.VertexKeyConfig.AuthCredentials
	clientKey := getClientKey(vertexCredentialIdentity(key))

	// Fast path: return cached token source.
	if cached, ok := provider.tokenSources.Load(clientKey); ok {
		return cached.(oauth2.TokenSource), nil
	}

	// Slow path: create a new token source and cache it.
	authCtx := context.Background()
	if provider.authHTTPClient != nil {
		authCtx = context.WithValue(authCtx, oauth2.HTTPClient, provider.authHTTPClient)
	}
	var tokenSource oauth2.TokenSource
	if key.VertexKeyConfig.AWSWorkloadIdentity.IsSet() {
		ts, err := newAWSFederatedTokenSource(authCtx, key.VertexKeyConfig.AWSWorkloadIdentity)
		if err != nil {
			return nil, err
		}
		tokenSource = ts
	} else if authCredentials.GetValue() == "" {
		// GOOGLE_APPLICATION_CREDENTIALS may name a gcloud-generated AWS external_account JSON.
		// Route it through the SDK-backed federation so IRSA / Pod Identity work under ADC too.
		if ts, ok, err := awsFederatedTokenSourceFromADCFile(authCtx); err != nil {
			return nil, err
		} else if ok {
			tokenSource = ts
		} else {
			creds, err := google.FindDefaultCredentials(authCtx, cloudPlatformScope)
			if err != nil {
				return nil, fmt.Errorf("failed to find default credentials in environment: %w", err)
			}
			tokenSource = creds.TokenSource
		}
	} else {
		jsonData := []byte(authCredentials.GetValue())

		// Peek at the JSON to detect the "type" field
		var meta struct {
			Type string `json:"type"`
		}
		// sonic's syntax error quotes the input, so it must not reach the error text.
		if err := sonic.Unmarshal(jsonData, &meta); err != nil {
			return nil, fmt.Errorf("failed to parse auth credentials JSON: invalid JSON")
		}

		// Map string to google.CredentialsType with a security whitelist
		var credType google.CredentialsType
		switch meta.Type {
		case string(google.ServiceAccount):
			credType = google.ServiceAccount
		case string(google.ImpersonatedServiceAccount):
			credType = google.ImpersonatedServiceAccount
		case string(google.AuthorizedUser):
			credType = google.AuthorizedUser
		case string(google.ExternalAccount):
			credType = google.ExternalAccount
		case string(google.ExternalAccountAuthorizedUser):
			credType = google.ExternalAccountAuthorizedUser
		case "":
			return nil, fmt.Errorf("invalid google auth credentials: missing 'type'")
		default:
			return nil, fmt.Errorf("unsupported or restricted credential type: %s", meta.Type)
		}

		if credType == google.ExternalAccount && isAWSExternalAccountJSON(jsonData) {
			// Google's built-in AWS credential source ignores IRSA / Pod Identity; use the SDK chain.
			ts, err := newAWSFederatedTokenSourceFromJSON(authCtx, jsonData)
			if err != nil {
				return nil, err
			}
			tokenSource = ts
		} else {
			conf, err := google.CredentialsFromJSONWithType(authCtx, jsonData, credType, cloudPlatformScope)
			if err != nil {
				return nil, fmt.Errorf("failed to create credentials from auth credentials JSON: %w", err)
			}
			tokenSource = conf.TokenSource
		}
	}

	// Cache the token source. If another goroutine raced and stored first, use
	// that one — both are equally valid, but sharing maximises token reuse.
	actual, _ := provider.tokenSources.LoadOrStore(clientKey, &sanitizedTokenSource{tokenSource})
	return actual.(oauth2.TokenSource), nil
}

// sanitizedTokenSource strips raw token responses from oauth2 errors, which reach messages, logs and
// nested causes: the "\nResponse: <body>" suffix and an executable's own failure message (the code is
// kept). The error is always rebuilt so no RetrieveError body survives in the chain.
type sanitizedTokenSource struct{ oauth2.TokenSource }

func (s *sanitizedTokenSource) Token() (*oauth2.Token, error) {
	token, err := s.TokenSource.Token()
	if err == nil {
		return token, nil
	}
	msg, _, _ := strings.Cut(err.Error(), "\nResponse:")
	if prefix, rest, found := strings.Cut(msg, "unsuccessful response: ("); found {
		code, _, _ := strings.Cut(rest, ")")
		msg = prefix + "unsuccessful response: (" + code + ")"
	}
	return nil, errors.New(msg)
}

// GetProviderKey returns the provider identifier for Vertex.
func (provider *VertexProvider) GetProviderKey() schemas.ModelProvider {
	return schemas.Vertex
}

// listModelsByKey performs a list models request for a single key.
// Returns the response and latency, or an error if the request fails.
//
// The logic is:
//  1. An API-key-only key with deployments or a restricted allowlist returns its configuration
//     (no API call): Model Garden only accepts OAuth credentials.
//  2. Otherwise, fetch from the publishers.models.list API endpoint (Model Garden). The pipeline
//     filters the catalog through the allowlist, "*" and regex: entries included, and adds the
//     deployments and exact entries the catalog does not return.
func (provider *VertexProvider) listModelsByKey(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostListModelsRequest) (*schemas.BifrostListModelsResponse, *schemas.BifrostError) {
	region := resolveVertexRegion(ctx, key)
	if region == "" {
		return nil, providerUtils.NewConfigurationError("region is not set in key config")
	}

	deployments := key.Aliases
	allowedModels := key.Models

	if !request.Unfiltered && (allowedModels.IsEmpty() && len(deployments) == 0 || key.BlacklistedModels.IsBlockAll()) {
		return &schemas.BifrostListModelsResponse{Data: make([]schemas.Model, 0)}, nil
	}

	// An API-key-only key cannot list Model Garden, so it returns its deployments and allowlist directly.
	// Skip this fast path when Unfiltered is set so the full Vertex catalog can be retrieved
	if !request.Unfiltered && vertexKeyUsesAPIKeyOnly(key) && (len(deployments) > 0 || allowedModels.IsRestricted()) {
		return buildResponseFromConfig(deployments, allowedModels, key.BlacklistedModels), nil
	}

	// No deployments configured - fetch from Model Garden API
	host := getVertexAPIHost(region)

	// Credentials without a project of their own (gcloud user login, direct workload identity) get a
	// 403 on this project-less endpoint, so the key's project is sent as quota project only after one.
	// Sending it up front would require serviceusage.services.use from service accounts that list today.
	projectID := strings.TrimSpace(resolveVertexProjectID(ctx, key))
	useQuotaProject := false

	// Accumulate all publisher models from paginated requests
	var allPublisherModels []VertexPublisherModel
	var rawRequests []interface{}
	var rawResponses []interface{}
	pageToken := ""

	// Getting oauth2 token
	// An API-key-only key gets here only on an unfiltered listing; "not supported" keeps ListAllModels treating it as expected.
	authHint := " for list models"
	if vertexKeyUsesAPIKeyOnly(key) {
		authHint = " (api key auth not supported for list models)"
	}
	tokenSource, err := provider.getAuthTokenSource(key)
	if err != nil {
		return nil, providerUtils.NewBifrostOperationError(fmt.Sprintf("error creating auth token source%s: %v", authHint, err), err)
	}
	token, err := tokenSource.Token()
	if err != nil {
		return nil, providerUtils.NewBifrostOperationError(fmt.Sprintf("error getting auth token%s: %v", authHint, err), err)
	}

	// Iterate over all supported Vertex publishers to include Google, Anthropic, and Mistral models
	publishers := []string{"google", "anthropic", "mistralai"}
	for _, publisher := range publishers {
		pageToken = ""
		// Loop through all pages until no nextPageToken is returned
		for {
			// Build URL for publishers.models.list endpoint (Model Garden)
			// Format: https://{vertex-api-host}/v1beta1/publishers/{publisher}/models
			requestURL := fmt.Sprintf("https://%s/v1beta1/publishers/%s/models?pageSize=%d", host, publisher, MaxPageSize)
			if pageToken != "" {
				requestURL = fmt.Sprintf("%s&pageToken=%s", requestURL, url.QueryEscape(pageToken))
			}

			// Create HTTP request for listing models
			req := fasthttp.AcquireRequest()
			resp := fasthttp.AcquireResponse()

			req.Header.SetMethod(http.MethodGet)
			req.SetRequestURI(requestURL)
			req.Header.SetContentType("application/json")
			providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)
			req.Header.Set("Authorization", "Bearer "+token.AccessToken)
			if useQuotaProject {
				req.Header.Set("X-Goog-User-Project", projectID)
			}

			latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
			if bifrostErr != nil {
				wait()
				respBody := append([]byte(nil), resp.Body()...)
				fasthttp.ReleaseRequest(req)
				fasthttp.ReleaseResponse(resp)
				// Non-Google publishers may not be available in all regions; skip on error
				if publisher != "google" {
					break
				}
				return nil, providerUtils.EnrichError(ctx, bifrostErr, nil, respBody, provider.sendBackRawRequest, provider.sendBackRawResponse)
			}
			ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, providerUtils.ExtractProviderResponseHeaders(resp))

			// Handle error response
			if resp.StatusCode() != fasthttp.StatusOK {
				// Retry the same page once with the quota project; google is listed first, so this
				// settles it for the other publishers too.
				if resp.StatusCode() == fasthttp.StatusForbidden && publisher == "google" && !useQuotaProject && projectID != "" {
					wait()
					fasthttp.ReleaseRequest(req)
					fasthttp.ReleaseResponse(resp)
					useQuotaProject = true
					continue
				}
				if resp.StatusCode() == fasthttp.StatusUnauthorized || resp.StatusCode() == fasthttp.StatusForbidden {
					provider.removeVertexClient(key)
				}

				// Non-Google publishers may not be available in all regions;
				// skip only on 403/404 which indicate regional unavailability.
				// Surface other errors (401, 429, 5xx) so they aren't silently swallowed.
				if publisher != "google" && (resp.StatusCode() == fasthttp.StatusForbidden || resp.StatusCode() == fasthttp.StatusNotFound) {
					wait()
					fasthttp.ReleaseRequest(req)
					fasthttp.ReleaseResponse(resp)
					break
				}

				apiErr := parseVertexError(resp)
				respBody := append([]byte(nil), resp.Body()...)
				wait()
				fasthttp.ReleaseRequest(req)
				fasthttp.ReleaseResponse(resp)
				return nil, providerUtils.EnrichError(ctx, apiErr, nil, respBody, provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
			}

			// Parse Vertex's publisher models response
			var vertexResponse VertexListPublisherModelsResponse
			rawRequest, rawResponse, bifrostErr := providerUtils.HandleProviderResponse(resp.Body(), &vertexResponse, nil, providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest), providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse))
			if bifrostErr != nil {
				respBody := append([]byte(nil), resp.Body()...)
				wait()
				fasthttp.ReleaseRequest(req)
				fasthttp.ReleaseResponse(resp)
				return nil, providerUtils.EnrichError(ctx, bifrostErr, nil, respBody, provider.sendBackRawRequest, provider.sendBackRawResponse)
			}
			if providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest) {
				rawRequests = append(rawRequests, rawRequest)
			}
			if providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse) {
				rawResponses = append(rawResponses, rawResponse)
			}

			// Accumulate models from this page
			allPublisherModels = append(allPublisherModels, vertexResponse.PublisherModels...)

			wait()
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)

			// Check if there are more pages
			if vertexResponse.NextPageToken == "" {
				break
			}
			pageToken = vertexResponse.NextPageToken
		}
	}

	// Create aggregated response from all pages
	aggregatedResponse := &VertexListPublisherModelsResponse{
		PublisherModels: allPublisherModels,
	}

	response := aggregatedResponse.ToBifrostListModelsResponse(key.Models, key.BlacklistedModels, key.Aliases, request.Unfiltered)

	if providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest) {
		response.ExtraFields.RawRequest = rawRequests
	}

	if providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse) {
		response.ExtraFields.RawResponse = rawResponses
	}

	return response, nil
}

// ListModels performs a list models request to Vertex's API.
// Requests are made concurrently for improved performance.
func (provider *VertexProvider) ListModels(ctx *schemas.BifrostContext, keys []schemas.Key, request *schemas.BifrostListModelsRequest) (*schemas.BifrostListModelsResponse, *schemas.BifrostError) {
	finalResponse, bifrostErr := providerUtils.HandleMultipleListModelsRequests(
		ctx,
		keys,
		request,
		provider.listModelsByKey,
	)
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	return finalResponse, nil
}

// TextCompletion is not supported by the Vertex provider.
// Returns an error indicating that text completion is not available.
func (provider *VertexProvider) TextCompletion(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostTextCompletionRequest) (*schemas.BifrostTextCompletionResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.TextCompletionRequest, provider.GetProviderKey())
}

// TextCompletionStream performs a streaming text completion request to Vertex's API.
// It formats the request, sends it to Vertex, and processes the response.
// Returns a channel of BifrostStreamChunk objects or an error if the request fails.
func (provider *VertexProvider) TextCompletionStream(ctx *schemas.BifrostContext, postHookRunner schemas.PostHookRunner, postHookSpanFinalizer func(context.Context), key schemas.Key, request *schemas.BifrostTextCompletionRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.TextCompletionStreamRequest, provider.GetProviderKey())
}

// resolveURLSource turns one URL source into inline bytes, or reports that the reference
// should be forwarded to the converter untouched.
//
// forward=true means "leave this block exactly as it is" - the reference travels to the
// provider untouched. Otherwise the returned base64 payload replaces it; mediaType is
// best-effort and may be empty (the GCS path never reports one), so callers must keep
// their fallbacks to the declared file type or a sniffed value.
func (provider *VertexProvider) resolveURLSource(ctx *schemas.BifrostContext, key schemas.Key, rawURL string, isAnthropicFamily bool) (mediaType string, encoded string, forward bool, err error) {
	switch classifyURLSource(rawURL, isAnthropicFamily) {
	case urlSourceFetchHTTP:
		mediaType, encoded, err = providerUtils.FetchAndEncodeURL(ctx, rawURL)
	case urlSourceFetchGCS:
		encoded, err = provider.fetchGCSObjectEncoded(ctx, key, rawURL)
	default:
		// A gs:// reference that is forwarded is still read with this key's credentials, by
		// Vertex instead of by Bifrost, so it follows the key's bucket list like the one Bifrost
		// reads itself. Any other scheme, and a gs:// URI that does not parse, is not a location
		// the list speaks for and is left to the provider.
		if _, refusal := callerKeysAllowingGCSURI(ctx, []schemas.Key{key}, rawURL); refusal != nil {
			return "", "", false, &gcsLocationRefusedError{refusal: refusal}
		}
		forward = true
	}
	return mediaType, encoded, forward, err
}

// fetchGCSObjectEncoded reads a gs:// object with the request key's Google
// credentials and returns it base64-encoded. Used for model families that cannot
// take a Cloud Storage URI -- Claude-on-Vertex, which is base64-only. Reuses the
// same authenticated GCS surface as the Files API support on this provider.
func (provider *VertexProvider) fetchGCSObjectEncoded(ctx *schemas.BifrostContext, key schemas.Key, rawURL string) (string, error) {
	bucket, objectKey, err := parseGCSURI(rawURL)
	if err != nil {
		return "", err
	}
	if bucket == "" || objectKey == "" {
		return "", fmt.Errorf("invalid GCS URI %q: expected gs://bucket/object", providerUtils.RedactURLForError(rawURL))
	}
	// The object is read with the key's own credentials, so it follows the key's bucket list.
	if _, refusal := callerKeysAllowingGCSObject(ctx, []schemas.Key{key}, bucket, objectKey); refusal != nil {
		return "", &gcsLocationRefusedError{refusal: refusal}
	}
	authHeader, err := provider.gcsGetAuthHeader(key)
	if err != nil {
		return "", err
	}
	content, bifrostErr := provider.gcsDownloadObject(ctx, authHeader, bucket, objectKey)
	if bifrostErr != nil {
		// BifrostError is not an error value, so its message is carried across by hand.
		return "", fmt.Errorf("failed to read %q from Cloud Storage: %s", providerUtils.RedactURLForError(rawURL), bifrostErr.GetErrorString())
	}
	return base64.StdEncoding.EncodeToString(content), nil
}

// inlineRemoteURLSources rewrites document AND image content blocks carrying a URL
// source into whatever the target model family can actually accept, fetching bytes
// when the reference cannot be forwarded. Mutates the request in place; safe to call
// when no such blocks are present. The ctx is propagated to each fetch so request
// cancellation/deadlines abort in-flight downloads.
//
// classifyURLSource holds the per-scheme, per-family rules and cites the provider docs
// behind each one; the short version is that http(s) is always fetched, gs:// is forwarded
// to Gemini and fetched for Claude, and object-store URIs other than gs:// are resolvable
// by neither side.
func (provider *VertexProvider) inlineRemoteURLSources(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostChatRequest) error {
	if request == nil {
		return nil
	}
	// When the caller is bypassing the converter via a pre-built raw body,
	// the request struct isn't what gets sent — skip the fetch, but hold the
	// body's gs:// references to the key's bucket list.
	if useRawBody, ok := ctx.Value(schemas.BifrostContextKeyUseRawRequestBody).(bool); ok && useRawBody {
		return refuseCallerBodyGCSReferences(ctx, key, request.GetRawRequestBody())
	}
	if request.Input == nil {
		return nil
	}
	isAnthropicFamily := schemas.IsAnthropicModelFamily(ctx, request.Model)
	for mi := range request.Input {
		msg := &request.Input[mi]
		if msg.Content == nil || msg.Content.ContentBlocks == nil {
			continue
		}
		for bi := range msg.Content.ContentBlocks {
			block := &msg.Content.ContentBlocks[bi]

			// Inline url-source documents.
			if block.File != nil && block.File.FileURL != nil && *block.File.FileURL != "" {
				mediaType, encoded, forward, err := provider.resolveURLSource(ctx, key, *block.File.FileURL, isAnthropicFamily)
				if err != nil {
					return err
				}
				if !forward {
					block.File.FileData = &encoded
					if mediaType != "" && block.File.FileType == nil {
						block.File.FileType = &mediaType
					}
					block.File.FileURL = nil
				}
			}

			// Inline url-source images to a base64 data URI; Anthropic-on-Vertex
			// accepts base64 image sources only.
			if img := block.ImageURLStruct; img != nil && img.URL != "" {
				mediaType, encoded, forward, err := provider.resolveURLSource(ctx, key, img.URL, isAnthropicFamily)
				if err != nil {
					return err
				}
				if !forward {
					if mediaType != "" {
						img.URL = "data:" + mediaType + ";base64," + encoded
					} else {
						// No Content-Type to go on (absent header, or a GCS read, which
						// does not surface one); sniff the media type from the fetched
						// bytes so we never emit a malformed "data:;base64,..." URI,
						// which Anthropic-on-Vertex rejects.
						sanitized, sErr := schemas.SanitizeImageURL(encoded)
						if sErr != nil {
							return sErr
						}
						img.URL = sanitized
					}
				}
			}
		}
	}
	return nil
}

// inlineDocumentURLsResponses is the Responses-API analogue of inlineRemoteURLSources.
// File blocks live on ResponsesMessageContentBlock.ResponsesInputMessageContentBlockFile
// rather than the chat ContentBlock.File, so this walks the responses-shape input.
// Same per-scheme, per-family rules -- see classifyURLSource.
func (provider *VertexProvider) inlineDocumentURLsResponses(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostResponsesRequest) error {
	if request == nil {
		return nil
	}
	if useRawBody, ok := ctx.Value(schemas.BifrostContextKeyUseRawRequestBody).(bool); ok && useRawBody {
		return refuseCallerBodyGCSReferences(ctx, key, request.GetRawRequestBody())
	}
	if request.Input == nil {
		return nil
	}
	isAnthropicFamily := schemas.IsAnthropicModelFamily(ctx, request.Model)
	for mi := range request.Input {
		msg := &request.Input[mi]
		if msg.Content == nil || msg.Content.ContentBlocks == nil {
			continue
		}
		for bi := range msg.Content.ContentBlocks {
			block := &msg.Content.ContentBlocks[bi]

			// Inline url-source files.
			if f := block.ResponsesInputMessageContentBlockFile; f != nil && f.FileURL != nil && *f.FileURL != "" {
				mediaType, encoded, forward, err := provider.resolveURLSource(ctx, key, *f.FileURL, isAnthropicFamily)
				if err != nil {
					return err
				}
				if !forward {
					f.FileData = &encoded
					if mediaType != "" && f.FileType == nil {
						f.FileType = &mediaType
					}
					f.FileURL = nil
				}
			}

			// Inline url-source images to a base64 data URI; Anthropic-on-Vertex
			// accepts base64 image sources only.
			if img := block.ResponsesInputMessageContentBlockImage; img != nil && img.ImageURL != nil && *img.ImageURL != "" {
				mediaType, encoded, forward, err := provider.resolveURLSource(ctx, key, *img.ImageURL, isAnthropicFamily)
				if err != nil {
					return err
				}
				if !forward {
					if mediaType != "" {
						dataURI := "data:" + mediaType + ";base64," + encoded
						img.ImageURL = &dataURI
					} else {
						// No Content-Type to go on (absent header, or a GCS read, which
						// does not surface one); sniff the media type from the fetched
						// bytes so we never emit a malformed "data:;base64,..." URI,
						// which Anthropic-on-Vertex rejects.
						sanitized, sErr := schemas.SanitizeImageURL(encoded)
						if sErr != nil {
							return sErr
						}
						img.ImageURL = &sanitized
					}
				}
			}
		}
	}
	return nil
}

// ChatCompletion performs a chat completion request to the Vertex API.
// It supports both text and image content in messages.
// Returns a BifrostResponse containing the completion results or an error if the request fails.
func (provider *VertexProvider) ChatCompletion(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostChatRequest) (*schemas.BifrostChatResponse, *schemas.BifrostError) {
	if endpoint := schemas.GetVertexEndpoint(ctx); endpoint != nil {
		return provider.openAIChatCompletion(ctx, key, request, endpoint)
	}
	// Resolve URL sources the target model family cannot read for itself: http(s) is
	// downloaded for both families (Vertex's own crawler rejects forwarded URLs), while a
	// gs:// URI is forwarded to Gemini as fileData.fileUri and read from Cloud Storage for
	// Claude, which accepts base64 sources only. See classifyURLSource.
	if err := provider.inlineRemoteURLSources(ctx, key, request); err != nil {
		return nil, inlineURLSourcesError("failed to inline remote URL sources for vertex", err)
	}
	jsonBody, bifrostErr := provider.chatRequestBody(ctx, key, request)
	if bifrostErr != nil {
		return nil, bifrostErr
	}
	if refusal := callerBodyGCSRefusal(ctx, key, jsonBody); refusal != nil {
		return nil, refusal
	}

	projectID := resolveVertexProjectID(ctx, key)
	if projectID == "" {
		return nil, providerUtils.NewConfigurationError("project ID is not set")
	}

	region := resolveVertexRegion(ctx, key)
	if region == "" {
		return nil, providerUtils.NewConfigurationError("region is not set in key config")
	}

	// Remap unsupported tool versions for Vertex (handles raw passthrough bodies)
	if schemas.IsAnthropicModelFamily(ctx, request.Model) && jsonBody != nil {
		mt, mh := providerUtils.StartPhaseSpan(ctx, "request-marshal")
		capModel := schemas.ResolveCanonicalModel(ctx, request.Model)
		remappedBody, remapErr := anthropic.RemapRawToolVersionsForProvider(jsonBody, schemas.Vertex, capModel)
		if remapErr != nil {
			if mt != nil {
				mt.EndSpan(mh, schemas.SpanStatusError, remapErr.Error())
			}
			return nil, providerUtils.NewBifrostOperationError(remapErr.Error(), nil)
		}
		jsonBody = remappedBody

		// Strip unsupported body fields for Vertex — covers both structured and raw passthrough paths.
		var stripErr error
		jsonBody, stripErr = anthropic.StripUnsupportedFieldsFromRawBody(jsonBody, schemas.Vertex, capModel)
		if stripErr != nil {
			if mt != nil {
				mt.EndSpan(mh, schemas.SpanStatusError, stripErr.Error())
			}
			return nil, providerUtils.NewBifrostOperationError(stripErr.Error(), nil)
		}
		if mt != nil {
			mt.EndSpan(mh, schemas.SpanStatusOk, "")
		}
	}

	// Auth query is used for fine-tuned models to pass the API key in the query string
	authQuery := ""
	// Determine the URL based on model type
	var completeURL string
	if schemas.IsAllDigitsASCII(request.Model) {
		// Custom Fine-tuned models use OpenAPI endpoint
		projectNumber := resolveVertexProjectNumber(ctx, key)
		if projectNumber == "" {
			return nil, providerUtils.NewConfigurationError("project number is not set for fine-tuned models")
		}
		if key.Value.GetValue() != "" {
			authQuery = fmt.Sprintf("key=%s", url.QueryEscape(key.Value.GetValue()))
		}
		completeURL = getVertexEndpointURL(region, "v1beta1", projectNumber, request.Model, ":generateContent")
	} else if schemas.IsAnthropicModelFamily(ctx, request.Model) {
		// Claude models use Anthropic publisher — model-aware host for multi-region support
		completeURL = getVertexModelAwarePublisherModelURL(region, "v1", projectID, "anthropic", request.Model, ":rawPredict", resolveVertexForceSingleRegion(ctx, key), provider.logger)
	} else if schemas.IsMistralModelFamily(ctx, request.Model) {
		// Mistral models use mistralai publisher with rawPredict
		completeURL = getVertexPublisherModelURL(region, "v1", projectID, "mistralai", request.Model, ":rawPredict")
	} else if schemas.IsGeminiModelFamily(ctx, request.Model) || schemas.IsGemmaModelFamily(ctx, request.Model) {
		// Gemini models support api key
		if key.Value.GetValue() != "" {
			authQuery = fmt.Sprintf("key=%s", url.QueryEscape(key.Value.GetValue()))
		}
		completeURL = getVertexPublisherModelURL(region, "v1", projectID, "google", gemini.NormalizeModelName(request.Model), ":generateContent")
	} else {
		completeURL = getVertexEndpointURL(region, "v1beta1", projectID, "openapi/chat/completions", "")
	}

	// Create HTTP request for streaming
	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	respOwned := true
	defer func() {
		if respOwned {
			fasthttp.ReleaseResponse(resp)
		}
	}()

	req.Header.SetMethod(http.MethodPost)
	req.Header.SetContentType("application/json")
	if (schemas.IsGeminiModelFamily(ctx, request.Model) || schemas.IsAllDigitsASCII(request.Model)) &&
		request.Params != nil && request.Params.ServiceTier != nil {
		if v := vertexServiceTierHeaderValue(region, request.Model, *request.Params.ServiceTier); v != "" {
			req.Header.Set(VertexServiceTierHeader, v)
		}
	}
	// anthropic-beta is rebuilt from the filtered list for Anthropic models only, as in Responses;
	// other model families don't use it.
	providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, []string{anthropic.AnthropicBetaHeader})
	if schemas.IsAnthropicModelFamily(ctx, request.Model) {
		provider.setAnthropicBetaHeader(ctx, req)
	}

	// If auth query is set, add it to the URL
	// Otherwise, get the oauth2 token and set the Authorization header
	if authQuery != "" {
		completeURL = fmt.Sprintf("%s?%s", completeURL, authQuery)
	} else {
		// Getting oauth2 token
		tokenSource, err := provider.getAuthTokenSource(key)
		if err != nil {
			return nil, providerUtils.NewBifrostOperationError("error creating auth token source", err)
		}
		token, err := tokenSource.Token()
		if err != nil {
			return nil, providerUtils.NewBifrostOperationError("error getting token", err)
		}
		req.Header.Set("Authorization", "Bearer "+token.AccessToken)
	}

	req.SetRequestURI(completeURL)
	usedLargePayloadBody := providerUtils.ApplyLargePayloadRequestBody(ctx, req)
	if !usedLargePayloadBody {
		req.SetBody(jsonBody)
	}

	// Make the request with optional large response streaming
	activeClient := providerUtils.PrepareResponseStreaming(ctx, provider.client, resp)
	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, activeClient, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, providerUtils.EnrichError(ctx, bifrostErr, jsonBody, nil, provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
	}
	if usedLargePayloadBody {
		providerUtils.DrainLargePayloadRemainder(ctx)
	}
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, providerUtils.ExtractProviderResponseHeaders(resp))

	if resp.StatusCode() != fasthttp.StatusOK {
		providerUtils.MaterializeStreamErrorBody(ctx, resp)
		// Remove client from pool for authentication/authorization errors
		if resp.StatusCode() == fasthttp.StatusUnauthorized || resp.StatusCode() == fasthttp.StatusForbidden {
			provider.removeVertexClient(key)
		}
		vertexErr := parseVertexError(resp)
		markClaudeNativeSchemaRejection(ctx, jsonBody, vertexErr)
		return nil, providerUtils.EnrichError(ctx, vertexErr, jsonBody, nil, provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
	}

	responseBody, isLargeResp, decodeErr := providerUtils.FinalizeResponseWithLargeDetection(ctx, resp, provider.logger)
	if decodeErr != nil {
		return nil, providerUtils.EnrichError(ctx, decodeErr, jsonBody, nil, provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
	}
	if isLargeResp {
		respOwned = false
		return &schemas.BifrostChatResponse{
			Model: request.Model,
			ExtraFields: schemas.BifrostResponseExtraFields{
				Latency:                 latency.Milliseconds(),
				ProviderResponseHeaders: providerUtils.ExtractProviderResponseHeaders(resp),
			},
		}, nil
	}

	if schemas.IsAnthropicModelFamily(ctx, request.Model) {
		// Create response object from pool
		anthropicResponse := anthropic.AcquireAnthropicMessageResponse()
		defer anthropic.ReleaseAnthropicMessageResponse(anthropicResponse)

		rawRequest, rawResponse, bifrostErr := providerUtils.HandleProviderResponseCtx(ctx, responseBody, anthropicResponse, jsonBody, providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest), providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse))
		if bifrostErr != nil {
			return nil, providerUtils.EnrichError(ctx, bifrostErr, jsonBody, responseBody, provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
		}

		// Create final response
		response := anthropicResponse.ToBifrostChatResponse(ctx)

		response.ExtraFields = schemas.BifrostResponseExtraFields{
			Latency:                 latency.Milliseconds(),
			ProviderResponseHeaders: providerUtils.ExtractProviderResponseHeaders(resp),
		}

		// Set raw request if enabled
		if providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest) {
			response.ExtraFields.RawRequest = rawRequest
		}

		// Set raw response if enabled
		if providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse) {
			response.ExtraFields.RawResponse = rawResponse
		}

		return response, nil
	} else if schemas.IsGeminiModelFamily(ctx, request.Model) || schemas.IsAllDigitsASCII(request.Model) || schemas.IsGemmaModelFamily(ctx, request.Model) {
		geminiResponse := gemini.GenerateContentResponse{}

		rawRequest, rawResponse, bifrostErr := providerUtils.HandleProviderResponseCtx(ctx, responseBody, &geminiResponse, jsonBody, providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest), providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse))
		if bifrostErr != nil {
			return nil, providerUtils.EnrichError(ctx, bifrostErr, jsonBody, responseBody, provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
		}

		if malformedErr := geminiResponse.MalformedOutputError(); malformedErr != nil {
			return nil, providerUtils.EnrichError(ctx, malformedErr, jsonBody, responseBody, provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
		}

		response := geminiResponse.ToBifrostChatResponse()
		response.ExtraFields.Latency = latency.Milliseconds()
		response.ExtraFields.ProviderResponseHeaders = providerUtils.ExtractProviderResponseHeaders(resp)

		if providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest) {
			response.ExtraFields.RawRequest = rawRequest
		}

		if providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse) {
			response.ExtraFields.RawResponse = rawResponse
		}

		return response, nil
	} else {
		response := &schemas.BifrostChatResponse{}

		// Use enhanced response handler with pre-allocated response
		rawRequest, rawResponse, bifrostErr := providerUtils.HandleProviderResponseCtx(ctx, responseBody, response, jsonBody, providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest), providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse))
		if bifrostErr != nil {
			return nil, providerUtils.EnrichError(ctx, bifrostErr, jsonBody, responseBody, provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
		}

		response.ExtraFields.Latency = latency.Milliseconds()
		response.ExtraFields.ProviderResponseHeaders = providerUtils.ExtractProviderResponseHeaders(resp)

		// Set raw request if enabled
		if providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest) {
			response.ExtraFields.RawRequest = rawRequest
		}

		// Set raw response if enabled
		if providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse) {
			response.ExtraFields.RawResponse = rawResponse
		}

		return response, nil
	}
}

// chatRequestBody builds the body a chat completion sends for request with key: the Anthropic
// Messages body for a Claude model, the generateContent body for a Gemini or Gemma model, and the
// OpenAI chat body for any other, with extra_params merged and a raw body normalized as sending does.
// Key selection builds it too (CallerStorageKeys), so its locations are the ones sending checks.
func (provider *VertexProvider) chatRequestBody(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostChatRequest) ([]byte, *schemas.BifrostError) {
	var jsonBody []byte
	var bifrostErr *schemas.BifrostError
	if schemas.IsAnthropicModelFamily(ctx, request.Model) {
		jsonBody, bifrostErr = anthropic.BuildAnthropicChatRequestBody(ctx, request, anthropic.AnthropicRequestBuildConfig{
			Provider:                  schemas.Vertex,
			Model:                     request.Model,
			BetaHeaderOverrides:       provider.networkConfig.BetaHeaderOverrides,
			ProviderExtraHeaders:      provider.networkConfig.ExtraHeaders,
			ShouldSendBackRawRequest:  provider.sendBackRawRequest,
			ShouldSendBackRawResponse: provider.sendBackRawResponse,
			NativeStructuredOutput:    key.VertexKeyConfig != nil && key.VertexKeyConfig.UseNativeStructuredOutput,
		})
	} else {
		jsonBody, bifrostErr = providerUtils.CheckContextAndGetRequestBody(
			ctx,
			request,
			func() (*VertexRawRequestBody, error) {
				// Format messages for Vertex API, preserving key order for prompt caching
				var rawBody []byte
				var extraParams map[string]interface{}
				var err error

				if schemas.IsGeminiModelFamily(ctx, request.Model) || schemas.IsAllDigitsASCII(request.Model) || schemas.IsGemmaModelFamily(ctx, request.Model) {
					reqBody, err := gemini.ToGeminiChatCompletionRequestWithImageURLSchemes(ctx, request, geminiImageURLSchemes...)
					if err != nil {
						return nil, err
					}
					if reqBody == nil {
						return nil, fmt.Errorf("chat completion input is not provided")
					}
					extraParams = reqBody.GetExtraParams()
					// Strip unsupported fields for Vertex Gemini
					stripVertexGeminiUnsupportedFields(reqBody)
					if request.Params != nil {
						applyVertexSessionRouting(ctx, key, request.Model, request.Params.PromptCacheKey, reqBody)
					}
					// Marshal to JSON bytes
					rawBody, err = providerUtils.MarshalSorted(reqBody)
					if err != nil {
						return nil, fmt.Errorf("failed to marshal request body: %w", err)
					}
				} else {
					// Use centralized OpenAI converter for non-Claude models
					reqBody := openai.ToOpenAIChatRequest(ctx, request)
					if reqBody == nil {
						return nil, fmt.Errorf("chat completion input is not provided")
					}
					extraParams = reqBody.GetExtraParams()
					// Marshal to JSON bytes
					rawBody, err = providerUtils.MarshalSorted(reqBody)
					if err != nil {
						return nil, fmt.Errorf("failed to marshal request body: %w", err)
					}
				}
				// Remove region field if present
				rawBody, err = providerUtils.DeleteJSONField(rawBody, "region")
				if err != nil {
					return nil, fmt.Errorf("failed to delete region field: %w", err)
				}
				return &VertexRawRequestBody{RawBody: rawBody, ExtraParams: extraParams}, nil
			},
		)
	}
	if bifrostErr != nil {
		return nil, bifrostErr
	}
	if schemas.IsGeminiModelFamily(ctx, request.Model) || schemas.IsAllDigitsASCII(request.Model) || schemas.IsGemmaModelFamily(ctx, request.Model) {
		gt, gh := providerUtils.StartPhaseSpan(ctx, "request-marshal")
		if rawBody, ok := ctx.Value(schemas.BifrostContextKeyUseRawRequestBody).(bool); ok && rawBody {
			jsonBody = gemini.NormalizeRawGenerateContentRequestForCompatibility(ctx, jsonBody, provider.GetProviderKey(), request.Model)
		}
		jsonBody = stripVertexGeminiUnsupportedFieldsRaw(jsonBody)
		if gt != nil {
			gt.EndSpan(gh, schemas.SpanStatusOk, "")
		}
	}
	return jsonBody, nil
}

// ChatCompletionStream performs a streaming chat completion request to the Vertex API.
// It supports both OpenAI-style streaming (for non-Claude models) and Anthropic-style streaming (for Claude models).
// Returns a channel of BifrostStreamChunk objects for streaming results or an error if the request fails.
func (provider *VertexProvider) ChatCompletionStream(ctx *schemas.BifrostContext, postHookRunner schemas.PostHookRunner, postHookSpanFinalizer func(context.Context), key schemas.Key, request *schemas.BifrostChatRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	if endpoint := schemas.GetVertexEndpoint(ctx); endpoint != nil {
		return provider.openAIChatCompletionStream(ctx, postHookRunner, postHookSpanFinalizer, key, request, endpoint)
	}
	providerName := provider.GetProviderKey()
	projectID := resolveVertexProjectID(ctx, key)
	if projectID == "" {
		return nil, providerUtils.NewConfigurationError("project ID is not set")
	}

	region := resolveVertexRegion(ctx, key)
	if region == "" {
		return nil, providerUtils.NewConfigurationError("region is not set in key config")
	}

	// Resolve URL sources the target model family cannot read for itself: http(s) is
	// downloaded for both families (Vertex's own crawler rejects forwarded URLs), while a
	// gs:// URI is forwarded to Gemini as fileData.fileUri and read from Cloud Storage for
	// Claude, which accepts base64 sources only. See classifyURLSource.
	if err := provider.inlineRemoteURLSources(ctx, key, request); err != nil {
		return nil, inlineURLSourcesError("failed to inline remote URL sources for vertex", err)
	}
	if schemas.IsAnthropicModelFamily(ctx, request.Model) {
		// Use Anthropic-style streaming for Claude models.
		// Anthropic-on-Vertex doesn't accept URL-source document or image blocks; inline first.
		jsonData, bifrostErr := anthropic.BuildAnthropicChatRequestBody(ctx, request, anthropic.AnthropicRequestBuildConfig{
			Provider:                  schemas.Vertex,
			Model:                     request.Model,
			IsStreaming:               true,
			BetaHeaderOverrides:       provider.networkConfig.BetaHeaderOverrides,
			ProviderExtraHeaders:      provider.networkConfig.ExtraHeaders,
			ShouldSendBackRawRequest:  provider.sendBackRawRequest,
			ShouldSendBackRawResponse: provider.sendBackRawResponse,
			NativeStructuredOutput:    key.VertexKeyConfig != nil && key.VertexKeyConfig.UseNativeStructuredOutput,
		})
		if bifrostErr != nil {
			return nil, bifrostErr
		}

		// Remap unsupported tool versions for Vertex streaming (handles raw passthrough bodies)
		if jsonData != nil {
			mt, mh := providerUtils.StartPhaseSpan(ctx, "request-marshal")
			capModel := schemas.ResolveCanonicalModel(ctx, request.Model)
			var remapErr error
			jsonData, remapErr = anthropic.RemapRawToolVersionsForProvider(jsonData, schemas.Vertex, capModel)
			if remapErr != nil {
				if mt != nil {
					mt.EndSpan(mh, schemas.SpanStatusError, remapErr.Error())
				}
				return nil, providerUtils.NewBifrostOperationError(remapErr.Error(), nil)
			}

			// Strip unsupported body fields for Vertex — covers both structured and raw passthrough paths.
			var stripErr error
			jsonData, stripErr = anthropic.StripUnsupportedFieldsFromRawBody(jsonData, schemas.Vertex, capModel)
			if stripErr != nil {
				if mt != nil {
					mt.EndSpan(mh, schemas.SpanStatusError, stripErr.Error())
				}
				return nil, providerUtils.NewBifrostOperationError(stripErr.Error(), nil)
			}
			if mt != nil {
				mt.EndSpan(mh, schemas.SpanStatusOk, "")
			}
		}

		if refusal := callerBodyGCSRefusal(ctx, key, jsonData); refusal != nil {
			return nil, refusal
		}
		completeURL := getVertexModelAwarePublisherModelURL(region, "v1", projectID, "anthropic", request.Model, ":streamRawPredict", resolveVertexForceSingleRegion(ctx, key), provider.logger)

		// Prepare headers for Vertex Anthropic
		headers := map[string]string{
			"Content-Type":  "application/json",
			"Accept":        "text/event-stream",
			"Cache-Control": "no-cache",
		}

		// Adding authorization header
		tokenSource, err := provider.getAuthTokenSource(key)
		if err != nil {
			return nil, providerUtils.NewBifrostOperationError("error creating auth token source", err)
		}
		token, err := tokenSource.Token()
		if err != nil {
			return nil, providerUtils.NewBifrostOperationError("error getting token", err)
		}
		headers["Authorization"] = "Bearer " + token.AccessToken

		// Use shared Anthropic streaming logic
		stream, streamErr := anthropic.HandleAnthropicChatCompletionStreaming(
			ctx,
			provider.streamingClient,
			completeURL,
			jsonData,
			headers,
			provider.networkConfig.ExtraHeaders,
			provider.networkConfig.StreamIdleTimeoutInSeconds,
			provider.networkConfig.BetaHeaderOverrides,
			providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest),
			providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse),
			providerName,
			postHookRunner,
			nil,
			nil,
			provider.logger,
			postHookSpanFinalizer,
		)
		markClaudeNativeSchemaRejection(ctx, jsonData, streamErr)
		return stream, streamErr
	} else if schemas.IsGeminiModelFamily(ctx, request.Model) || schemas.IsAllDigitsASCII(request.Model) || schemas.IsGemmaModelFamily(ctx, request.Model) {
		// Use Gemini-style streaming for Gemini models
		jsonData, bifrostErr := providerUtils.CheckContextAndGetRequestBody(
			ctx,
			request,
			func() (*gemini.GeminiGenerationRequest, error) {
				reqBody, err := gemini.ToGeminiChatCompletionRequestWithImageURLSchemes(ctx, request, geminiImageURLSchemes...)
				if err != nil {
					return nil, err
				}
				if reqBody == nil {
					return nil, fmt.Errorf("chat completion input is not provided")
				}
				// Strip unsupported fields for Vertex Gemini
				stripVertexGeminiUnsupportedFields(reqBody)
				if request.Params != nil {
					applyVertexSessionRouting(ctx, key, request.Model, request.Params.PromptCacheKey, reqBody)
				}
				if len(reqBody.Tools) > 0 {
					// Off when every function tool sets eager_input_streaming false.
					eagerOff := false
					if request.Params != nil {
						for _, tool := range request.Params.Tools {
							if tool.Function == nil {
								continue
							}
							if eagerOff = tool.EagerInputStreaming != nil && !*tool.EagerInputStreaming; !eagerOff {
								break
							}
						}
					}
					capModel := gemini.NormalizeModelName(schemas.ResolveCanonicalModel(ctx, request.Model))
					gemini.ApplyStreamFunctionCallArguments(ctx, reqBody, schemas.ResolveModelCaps(schemas.Vertex, capModel), eagerOff)
				}
				return reqBody, nil
			},
		)
		if bifrostErr != nil {
			return nil, bifrostErr
		}
		if refusal := callerBodyGCSRefusal(ctx, key, jsonData); refusal != nil {
			return nil, refusal
		}

		// Auth query is used to pass the API key in the query string
		authQuery := ""
		if key.Value.GetValue() != "" {
			authQuery = fmt.Sprintf("key=%s", url.QueryEscape(key.Value.GetValue()))
		}

		// For custom/fine-tuned models, validate projectNumber is set
		projectNumber := resolveVertexProjectNumber(ctx, key)
		if schemas.IsAllDigitsASCII(request.Model) && projectNumber == "" {
			return nil, providerUtils.NewConfigurationError("project number is not set for fine-tuned models")
		}

		// Construct the URL for Gemini streaming
		completeURL := getCompleteURLForGeminiEndpoint(request.Model, region, projectID, projectNumber, ":streamGenerateContent")

		// Add alt=sse parameter
		if authQuery != "" {
			completeURL = fmt.Sprintf("%s?alt=sse&%s", completeURL, authQuery)
		} else {
			completeURL = fmt.Sprintf("%s?alt=sse", completeURL)
		}

		// Prepare headers for Vertex Gemini
		headers := map[string]string{
			"Accept":        "text/event-stream",
			"Cache-Control": "no-cache",
		}

		if schemas.IsGeminiModelFamily(ctx, request.Model) || schemas.IsAllDigitsASCII(request.Model) {
			if _, overridden := provider.networkConfig.ExtraHeaders[VertexServiceTierHeader]; !overridden {
				if request.Params != nil && request.Params.ServiceTier != nil {
					if v := vertexServiceTierHeaderValue(region, request.Model, *request.Params.ServiceTier); v != "" {
						headers[VertexServiceTierHeader] = v
					}
				}
			}
		}

		// If no auth query, use OAuth2 token
		if authQuery == "" {
			tokenSource, err := provider.getAuthTokenSource(key)
			if err != nil {
				return nil, providerUtils.NewBifrostOperationError("error creating auth token source", err)
			}
			token, err := tokenSource.Token()
			if err != nil {
				return nil, providerUtils.NewBifrostOperationError("error getting token", err)
			}
			headers["Authorization"] = "Bearer " + token.AccessToken
		}

		// Use shared streaming logic from Gemini
		return gemini.HandleGeminiChatCompletionStream(
			ctx,
			provider.streamingClient,
			completeURL,
			jsonData,
			headers,
			provider.networkConfig.ExtraHeaders,
			provider.networkConfig.StreamIdleTimeoutInSeconds,
			providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest),
			providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse),
			provider.GetProviderKey(),
			request.Model,
			postHookRunner,
			nil,
			provider.logger,
			postHookSpanFinalizer,
		)
	} else {
		var authHeader map[string]string
		// Auth query is used for fine-tuned models to pass the API key in the query string
		authQuery := ""
		// Determine the URL based on model type
		var completeURL string
		if schemas.IsMistralModelFamily(ctx, request.Model) {
			// Mistral models use mistralai publisher with streamRawPredict
			completeURL = getVertexPublisherModelURL(region, "v1", projectID, "mistralai", request.Model, ":streamRawPredict")
		} else {
			// Other models use OpenAPI endpoint for gemini models
			if key.Value.GetValue() != "" {
				authQuery = fmt.Sprintf("key=%s", url.QueryEscape(key.Value.GetValue()))
			}
			completeURL = getVertexEndpointURL(region, "v1beta1", projectID, "openapi/chat/completions", "")
		}

		if authQuery != "" {
			completeURL = fmt.Sprintf("%s?%s", completeURL, authQuery)
		} else {
			// Getting oauth2 token
			tokenSource, err := provider.getAuthTokenSource(key)
			if err != nil {
				return nil, providerUtils.NewBifrostOperationError("error creating auth token source", err)
			}
			token, err := tokenSource.Token()
			if err != nil {
				return nil, providerUtils.NewBifrostOperationError("error getting token", err)
			}
			authHeader = map[string]string{
				"Authorization": "Bearer " + token.AccessToken,
			}
		}

		// Use shared OpenAI streaming logic
		return openai.HandleOpenAIChatCompletionStreaming(
			ctx,
			provider.streamingClient,
			completeURL,
			request,
			authHeader,
			provider.networkConfig.ExtraHeaders,
			provider.networkConfig.StreamIdleTimeoutInSeconds,
			providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest),
			providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse),
			providerName,
			postHookRunner,
			nil,
			nil,
			nil,
			nil,
			nil,
			gcsBodyCheck(ctx, key),
			provider.logger,
			postHookSpanFinalizer,
		)
	}
}

// Responses performs a responses request to the Vertex API.
func (provider *VertexProvider) Responses(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostResponsesRequest) (*schemas.BifrostResponsesResponse, *schemas.BifrostError) {
	if endpoint := schemas.GetVertexEndpoint(ctx); endpoint != nil {
		response, err := provider.openAIChatCompletion(ctx, key, request.ToChatRequest(), endpoint)
		if err != nil {
			return nil, err
		}
		return response.ToBifrostResponsesResponse(), nil
	}
	// Resolve URL sources the target model family cannot read for itself: http(s) is
	// downloaded for both families (Vertex's own crawler rejects forwarded URLs), while a
	// gs:// URI is forwarded to Gemini as fileData.fileUri and read from Cloud Storage for
	// Claude, which accepts base64 sources only. See classifyURLSource.
	if err := provider.inlineDocumentURLsResponses(ctx, key, request); err != nil {
		return nil, inlineURLSourcesError("failed to inline document URLs for vertex", err)
	}
	if useVertexInteractions(ctx, request) {
		return provider.interactionsResponses(ctx, key, request)
	}
	if schemas.IsAnthropicModelFamily(ctx, request.Model) {
		jsonBody, bifrostErr := provider.anthropicResponsesBody(ctx, key, request)
		if bifrostErr != nil {
			return nil, bifrostErr
		}
		if refusal := callerBodyGCSRefusal(ctx, key, jsonBody); refusal != nil {
			return nil, refusal
		}
		projectID := resolveVertexProjectID(ctx, key)
		if projectID == "" {
			return nil, providerUtils.NewConfigurationError("project ID is not set")
		}

		region := resolveVertexRegion(ctx, key)
		if region == "" {
			return nil, providerUtils.NewConfigurationError("region is not set in key config")
		}

		// Claude models use Anthropic publisher — model-aware host for multi-region support
		url := getVertexModelAwarePublisherModelURL(region, "v1beta1", projectID, "anthropic", request.Model, ":rawPredict", resolveVertexForceSingleRegion(ctx, key), provider.logger)

		// Create HTTP request for streaming
		req := fasthttp.AcquireRequest()
		resp := fasthttp.AcquireResponse()
		defer fasthttp.ReleaseRequest(req)
		respOwned := true
		defer func() {
			if respOwned {
				fasthttp.ReleaseResponse(resp)
			}
		}()

		req.Header.SetMethod(http.MethodPost)
		req.Header.SetContentType("application/json")
		providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, []string{anthropic.AnthropicBetaHeader})
		provider.setAnthropicBetaHeader(ctx, req)

		// Getting oauth2 token
		tokenSource, err := provider.getAuthTokenSource(key)
		if err != nil {
			return nil, providerUtils.NewBifrostOperationError("error creating auth token source", err)
		}
		token, err := tokenSource.Token()
		if err != nil {
			return nil, providerUtils.NewBifrostOperationError("error getting token", err)
		}
		req.Header.Set("Authorization", "Bearer "+token.AccessToken)

		req.SetRequestURI(url)
		usedLargePayloadBody := providerUtils.ApplyLargePayloadRequestBody(ctx, req)
		if !usedLargePayloadBody {
			req.SetBody(jsonBody)
		}

		// Make the request with optional large response streaming
		activeClient := providerUtils.PrepareResponseStreaming(ctx, provider.client, resp)
		latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, activeClient, req, resp)
		defer wait()
		if bifrostErr != nil {
			return nil, providerUtils.EnrichError(ctx, bifrostErr, jsonBody, nil, provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
		}
		if usedLargePayloadBody {
			providerUtils.DrainLargePayloadRemainder(ctx)
		}
		ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, providerUtils.ExtractProviderResponseHeaders(resp))

		if resp.StatusCode() != fasthttp.StatusOK {
			providerUtils.MaterializeStreamErrorBody(ctx, resp)
			// Remove client from pool for authentication/authorization errors
			if resp.StatusCode() == fasthttp.StatusUnauthorized || resp.StatusCode() == fasthttp.StatusForbidden {
				provider.removeVertexClient(key)
			}
			vertexErr := parseVertexError(resp)
			markClaudeNativeSchemaRejection(ctx, jsonBody, vertexErr)
			return nil, providerUtils.EnrichError(ctx, vertexErr, jsonBody, nil, provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
		}

		responseBody, isLargeResp, decodeErr := providerUtils.FinalizeResponseWithLargeDetection(ctx, resp, provider.logger)
		if decodeErr != nil {
			return nil, providerUtils.EnrichError(ctx, decodeErr, jsonBody, nil, provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
		}
		if isLargeResp {
			respOwned = false
			return &schemas.BifrostResponsesResponse{
				ExtraFields: schemas.BifrostResponseExtraFields{
					Latency:                 latency.Milliseconds(),
					ProviderResponseHeaders: providerUtils.ExtractProviderResponseHeaders(resp),
				},
			}, nil
		}

		// Create response object from pool
		anthropicResponse := anthropic.AcquireAnthropicMessageResponse()
		defer anthropic.ReleaseAnthropicMessageResponse(anthropicResponse)

		rawRequest, rawResponse, bifrostErr := providerUtils.HandleProviderResponseCtx(ctx, responseBody, anthropicResponse, jsonBody, providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest), providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse))
		if bifrostErr != nil {
			return nil, providerUtils.EnrichError(ctx, bifrostErr, jsonBody, responseBody, provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
		}

		// Create final response
		response := anthropicResponse.ToBifrostResponsesResponse(ctx)

		response.ExtraFields = schemas.BifrostResponseExtraFields{
			Latency: latency.Milliseconds(),
		}

		response.ExtraFields.ProviderResponseHeaders = providerUtils.ExtractProviderResponseHeaders(resp)
		// Set raw request if enabled
		if providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest) {
			response.ExtraFields.RawRequest = rawRequest
		}

		// Set raw response if enabled
		if providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse) {
			response.ExtraFields.RawResponse = rawResponse
		}

		return response, nil
	} else if schemas.IsGeminiModelFamily(ctx, request.Model) || schemas.IsAllDigitsASCII(request.Model) || schemas.IsGemmaModelFamily(ctx, request.Model) {
		gemini.RecordGeminiClientToolSearch(ctx, request)
		jsonBody, bifrostErr := provider.geminiResponsesBody(ctx, key, request)
		if bifrostErr != nil {
			return nil, bifrostErr
		}
		if refusal := callerBodyGCSRefusal(ctx, key, jsonBody); refusal != nil {
			return nil, refusal
		}

		projectID := resolveVertexProjectID(ctx, key)
		if projectID == "" {
			return nil, providerUtils.NewConfigurationError("project ID is not set")
		}

		region := resolveVertexRegion(ctx, key)
		if region == "" {
			return nil, providerUtils.NewConfigurationError("region is not set in key config")
		}

		authQuery := ""
		if key.Value.GetValue() != "" {
			authQuery = fmt.Sprintf("key=%s", url.QueryEscape(key.Value.GetValue()))
		}

		// For custom/fine-tuned models, validate projectNumber is set
		projectNumber := resolveVertexProjectNumber(ctx, key)
		if schemas.IsAllDigitsASCII(request.Model) && projectNumber == "" {
			return nil, providerUtils.NewConfigurationError("project number is not set for fine-tuned models")
		}

		url := getCompleteURLForGeminiEndpoint(request.Model, region, projectID, projectNumber, ":generateContent")

		// Create HTTP request for streaming
		req := fasthttp.AcquireRequest()
		resp := fasthttp.AcquireResponse()
		defer fasthttp.ReleaseRequest(req)
		respOwned := true
		defer func() {
			if respOwned {
				fasthttp.ReleaseResponse(resp)
			}
		}()

		req.Header.SetMethod(http.MethodPost)
		req.Header.SetContentType("application/json")
		if (schemas.IsGeminiModelFamily(ctx, request.Model) || schemas.IsAllDigitsASCII(request.Model)) &&
			request.Params != nil && request.Params.ServiceTier != nil {
			if v := vertexServiceTierHeaderValue(region, request.Model, *request.Params.ServiceTier); v != "" {
				req.Header.Set(VertexServiceTierHeader, v)
			}
		}

		providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)

		// If auth query is set, add it to the URL
		// Otherwise, get the oauth2 token and set the Authorization header
		if authQuery != "" {
			url = fmt.Sprintf("%s?%s", url, authQuery)
		} else {
			// Getting oauth2 token
			tokenSource, err := provider.getAuthTokenSource(key)
			if err != nil {
				return nil, providerUtils.NewBifrostOperationError("error creating auth token source", err)
			}
			token, err := tokenSource.Token()
			if err != nil {
				return nil, providerUtils.NewBifrostOperationError("error getting token", err)
			}
			req.Header.Set("Authorization", "Bearer "+token.AccessToken)
		}

		req.SetRequestURI(url)
		usedLargePayloadBody := providerUtils.ApplyLargePayloadRequestBody(ctx, req)
		if !usedLargePayloadBody {
			req.SetBody(jsonBody)
		}

		// Make the request with optional large response streaming
		activeClient := providerUtils.PrepareResponseStreaming(ctx, provider.client, resp)
		latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, activeClient, req, resp)
		defer wait()
		if bifrostErr != nil {
			return nil, providerUtils.EnrichError(ctx, bifrostErr, jsonBody, nil, provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
		}
		if usedLargePayloadBody {
			providerUtils.DrainLargePayloadRemainder(ctx)
		}
		ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, providerUtils.ExtractProviderResponseHeaders(resp))

		if resp.StatusCode() != fasthttp.StatusOK {
			providerUtils.MaterializeStreamErrorBody(ctx, resp)
			// Remove client from pool for authentication/authorization errors
			if resp.StatusCode() == fasthttp.StatusUnauthorized || resp.StatusCode() == fasthttp.StatusForbidden {
				provider.removeVertexClient(key)
			}
			return nil, providerUtils.EnrichError(ctx, parseVertexError(resp), jsonBody, nil, provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
		}

		responseBody, isLargeResp, decodeErr := providerUtils.FinalizeResponseWithLargeDetection(ctx, resp, provider.logger)
		if decodeErr != nil {
			return nil, providerUtils.EnrichError(ctx, decodeErr, jsonBody, nil, provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
		}
		if isLargeResp {
			respOwned = false
			return &schemas.BifrostResponsesResponse{
				ExtraFields: schemas.BifrostResponseExtraFields{
					Latency:                 latency.Milliseconds(),
					ProviderResponseHeaders: providerUtils.ExtractProviderResponseHeaders(resp),
				},
			}, nil
		}

		geminiResponse := &gemini.GenerateContentResponse{}

		rawRequest, rawResponse, bifrostErr := providerUtils.HandleProviderResponseCtx(ctx, responseBody, geminiResponse, jsonBody, providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest), providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse))
		if bifrostErr != nil {
			return nil, providerUtils.EnrichError(ctx, bifrostErr, jsonBody, responseBody, provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
		}

		if malformedErr := geminiResponse.MalformedOutputError(); malformedErr != nil {
			return nil, providerUtils.EnrichError(ctx, malformedErr, jsonBody, responseBody, provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
		}

		response := geminiResponse.ToResponsesBifrostResponsesResponse()
		gemini.MarkGeminiClientToolSearchCalls(ctx, response)
		response.ExtraFields.Latency = latency.Milliseconds()
		response.ExtraFields.ProviderResponseHeaders = providerUtils.ExtractProviderResponseHeaders(resp)

		// Set raw response if enabled
		if providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse) {
			response.ExtraFields.RawResponse = rawResponse
		}

		if providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest) {
			response.ExtraFields.RawRequest = rawRequest
		}

		return response, nil
	} else if publisher := responsesPublisher(ctx, request.Model); publisher != "" {
		return provider.openAIPublisherResponses(ctx, key, publisher, request)
	} else {
		chatResponse, err := provider.ChatCompletion(ctx, key, request.ToChatRequest())
		if err != nil {
			return nil, err
		}

		response := chatResponse.ToBifrostResponsesResponse()
		return response, nil
	}
}

// anthropicResponsesBody builds the Anthropic Messages body a Responses request to a Claude model
// sends with key. Key selection builds it too (CallerStorageKeys).
func (provider *VertexProvider) anthropicResponsesBody(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostResponsesRequest) ([]byte, *schemas.BifrostError) {
	return anthropic.BuildAnthropicResponsesRequestBody(ctx, request, anthropic.AnthropicRequestBuildConfig{
		Provider:                  schemas.Vertex,
		Model:                     request.Model,
		BetaHeaderOverrides:       provider.networkConfig.BetaHeaderOverrides,
		ProviderExtraHeaders:      provider.networkConfig.ExtraHeaders,
		ValidateTools:             true,
		ShouldSendBackRawRequest:  provider.sendBackRawRequest,
		ShouldSendBackRawResponse: provider.sendBackRawResponse,
		NativeStructuredOutput:    key.VertexKeyConfig != nil && key.VertexKeyConfig.UseNativeStructuredOutput,
	})
}

// geminiResponsesBody builds the generateContent body a Responses request to a Gemini or Gemma model
// sends with key, with extra_params merged and a raw body normalized as sending does. Key selection
// builds it too (CallerStorageKeys).
func (provider *VertexProvider) geminiResponsesBody(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostResponsesRequest) ([]byte, *schemas.BifrostError) {
	jsonBody, bifrostErr := providerUtils.CheckContextAndGetRequestBody(
		ctx,
		request,
		func() (*gemini.GeminiGenerationRequest, error) {
			reqBody, err := gemini.ToGeminiResponsesRequestWithImageURLSchemes(ctx, request, geminiImageURLSchemes...)
			if err != nil {
				return nil, err
			}
			if reqBody == nil {
				return nil, fmt.Errorf("responses input is not provided")
			}
			// Strip unsupported fields for Vertex Gemini
			stripVertexGeminiUnsupportedFields(reqBody)
			if request.Params != nil {
				applyVertexSessionRouting(ctx, key, request.Model, request.Params.PromptCacheKey, reqBody)
			}
			return reqBody, nil
		},
	)
	if bifrostErr != nil {
		return nil, bifrostErr
	}
	gt, gh := providerUtils.StartPhaseSpan(ctx, "request-marshal")
	if rawBody, ok := ctx.Value(schemas.BifrostContextKeyUseRawRequestBody).(bool); ok && rawBody {
		jsonBody = gemini.NormalizeRawGenerateContentRequestForCompatibility(ctx, jsonBody, provider.GetProviderKey(), request.Model)
	}
	jsonBody = stripVertexGeminiUnsupportedFieldsRaw(jsonBody)
	if gt != nil {
		gt.EndSpan(gh, schemas.SpanStatusOk, "")
	}
	return jsonBody, nil
}

// ResponsesStream performs a streaming responses request to the Vertex API.
func (provider *VertexProvider) ResponsesStream(ctx *schemas.BifrostContext, postHookRunner schemas.PostHookRunner, postHookSpanFinalizer func(context.Context), key schemas.Key, request *schemas.BifrostResponsesRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	if endpoint := schemas.GetVertexEndpoint(ctx); endpoint != nil {
		ctx.SetValue(schemas.BifrostContextKeyIsResponsesToChatCompletionFallback, true)
		return provider.openAIChatCompletionStream(ctx, postHookRunner, postHookSpanFinalizer, key, request.ToChatRequest(), endpoint)
	}
	// Resolve URL sources the target model family cannot read for itself: http(s) is
	// downloaded for both families (Vertex's own crawler rejects forwarded URLs), while a
	// gs:// URI is forwarded to Gemini as fileData.fileUri and read from Cloud Storage for
	// Claude, which accepts base64 sources only. See classifyURLSource.
	if err := provider.inlineDocumentURLsResponses(ctx, key, request); err != nil {
		return nil, inlineURLSourcesError("failed to inline document URLs for vertex", err)
	}
	if useVertexInteractions(ctx, request) {
		return provider.interactionsResponsesStream(ctx, postHookRunner, postHookSpanFinalizer, key, request)
	}
	if schemas.IsAnthropicModelFamily(ctx, request.Model) {
		region := resolveVertexRegion(ctx, key)
		if region == "" {
			return nil, providerUtils.NewConfigurationError("region is not set in key config")
		}

		projectID := resolveVertexProjectID(ctx, key)
		if projectID == "" {
			return nil, providerUtils.NewConfigurationError("project ID is not set")
		}

		jsonBody, bifrostErr := anthropic.BuildAnthropicResponsesRequestBody(ctx, request, anthropic.AnthropicRequestBuildConfig{
			Provider:                  schemas.Vertex,
			Model:                     request.Model,
			IsStreaming:               true,
			BetaHeaderOverrides:       provider.networkConfig.BetaHeaderOverrides,
			ProviderExtraHeaders:      provider.networkConfig.ExtraHeaders,
			ValidateTools:             true,
			ShouldSendBackRawRequest:  provider.sendBackRawRequest,
			ShouldSendBackRawResponse: provider.sendBackRawResponse,
			NativeStructuredOutput:    key.VertexKeyConfig != nil && key.VertexKeyConfig.UseNativeStructuredOutput,
		})
		if bifrostErr != nil {
			return nil, bifrostErr
		}

		if refusal := callerBodyGCSRefusal(ctx, key, jsonBody); refusal != nil {
			return nil, refusal
		}

		url := getVertexModelAwarePublisherModelURL(region, "v1", projectID, "anthropic", request.Model, ":streamRawPredict", resolveVertexForceSingleRegion(ctx, key), provider.logger)

		// Prepare headers for Vertex Anthropic
		headers := map[string]string{
			"Content-Type":  "application/json",
			"Accept":        "text/event-stream",
			"Cache-Control": "no-cache",
		}

		// Adding authorization header
		tokenSource, err := provider.getAuthTokenSource(key)
		if err != nil {
			return nil, providerUtils.NewBifrostOperationError("error creating auth token source", err)
		}
		token, err := tokenSource.Token()
		if err != nil {
			return nil, providerUtils.NewBifrostOperationError("error getting token", err)
		}
		headers["Authorization"] = "Bearer " + token.AccessToken

		// Use shared streaming logic from Anthropic
		stream, streamErr := anthropic.HandleAnthropicResponsesStream(
			ctx,
			provider.streamingClient,
			url,
			jsonBody,
			headers,
			provider.networkConfig.ExtraHeaders,
			provider.networkConfig.StreamIdleTimeoutInSeconds,
			provider.networkConfig.BetaHeaderOverrides,
			providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest),
			providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse),
			provider.GetProviderKey(),
			postHookRunner,
			nil,
			nil,
			provider.logger,
			postHookSpanFinalizer,
		)
		markClaudeNativeSchemaRejection(ctx, jsonBody, streamErr)
		return stream, streamErr
	} else if schemas.IsGeminiModelFamily(ctx, request.Model) || schemas.IsAllDigitsASCII(request.Model) || schemas.IsGemmaModelFamily(ctx, request.Model) {
		region := resolveVertexRegion(ctx, key)
		if region == "" {
			return nil, providerUtils.NewConfigurationError("region is not set in key config")
		}

		projectID := resolveVertexProjectID(ctx, key)
		if projectID == "" {
			return nil, providerUtils.NewConfigurationError("project ID is not set")
		}

		// Use Gemini-style streaming for Gemini models
		gemini.RecordGeminiClientToolSearch(ctx, request)
		jsonData, bifrostErr := providerUtils.CheckContextAndGetRequestBody(
			ctx,
			request,
			func() (*gemini.GeminiGenerationRequest, error) {
				reqBody, err := gemini.ToGeminiResponsesRequestWithImageURLSchemes(ctx, request, geminiImageURLSchemes...)
				if err != nil {
					return nil, err
				}
				if reqBody == nil {
					return nil, fmt.Errorf("responses input is not provided")
				}
				// Strip unsupported fields for Vertex Gemini
				stripVertexGeminiUnsupportedFields(reqBody)
				if request.Params != nil {
					applyVertexSessionRouting(ctx, key, request.Model, request.Params.PromptCacheKey, reqBody)
				}
				if len(reqBody.Tools) > 0 {
					// Off when every function tool sets eager_input_streaming false.
					eagerOff := false
					if request.Params != nil {
						for _, tool := range request.Params.Tools {
							// The tools Gemini declares: a function tool with no schema is still declared.
							if tool.Type != schemas.ResponsesToolTypeFunction || tool.Name == nil {
								continue
							}
							if eagerOff = tool.EagerInputStreaming != nil && !*tool.EagerInputStreaming; !eagerOff {
								break
							}
						}
					}
					capModel := gemini.NormalizeModelName(schemas.ResolveCanonicalModel(ctx, request.Model))
					gemini.ApplyStreamFunctionCallArguments(ctx, reqBody, schemas.ResolveModelCaps(schemas.Vertex, capModel), eagerOff)
				}
				return reqBody, nil
			},
		)
		if bifrostErr != nil {
			return nil, bifrostErr
		}
		if rawBody, ok := ctx.Value(schemas.BifrostContextKeyUseRawRequestBody).(bool); ok && rawBody {
			jsonData = gemini.NormalizeRawGenerateContentRequestForCompatibility(ctx, jsonData, provider.GetProviderKey(), request.Model)
		}
		jsonData = stripVertexGeminiUnsupportedFieldsRaw(jsonData)
		if refusal := callerBodyGCSRefusal(ctx, key, jsonData); refusal != nil {
			return nil, refusal
		}

		// Auth query is used to pass the API key in the query string
		authQuery := ""
		if key.Value.GetValue() != "" {
			authQuery = fmt.Sprintf("key=%s", url.QueryEscape(key.Value.GetValue()))
		}

		// For custom/fine-tuned models, validate projectNumber is set
		projectNumber := resolveVertexProjectNumber(ctx, key)
		if schemas.IsAllDigitsASCII(request.Model) && projectNumber == "" {
			return nil, providerUtils.NewConfigurationError("project number is not set for fine-tuned models")
		}

		// Construct the URL for Gemini streaming
		completeURL := getCompleteURLForGeminiEndpoint(request.Model, region, projectID, projectNumber, ":streamGenerateContent")
		// Add alt=sse parameter
		if authQuery != "" {
			completeURL = fmt.Sprintf("%s?alt=sse&%s", completeURL, authQuery)
		} else {
			completeURL = fmt.Sprintf("%s?alt=sse", completeURL)
		}

		// Prepare headers for Vertex Gemini
		headers := map[string]string{
			"Accept":        "text/event-stream",
			"Cache-Control": "no-cache",
		}

		if schemas.IsGeminiModelFamily(ctx, request.Model) || schemas.IsAllDigitsASCII(request.Model) {
			if _, overridden := provider.networkConfig.ExtraHeaders[VertexServiceTierHeader]; !overridden {
				if request.Params != nil && request.Params.ServiceTier != nil {
					if v := vertexServiceTierHeaderValue(region, request.Model, *request.Params.ServiceTier); v != "" {
						headers[VertexServiceTierHeader] = v
					}
				}
			}
		}

		// If no auth query, use OAuth2 token
		if authQuery == "" {
			tokenSource, err := provider.getAuthTokenSource(key)
			if err != nil {
				return nil, providerUtils.NewBifrostOperationError("error creating auth token source", err)
			}
			token, err := tokenSource.Token()
			if err != nil {
				return nil, providerUtils.NewBifrostOperationError("error getting token", err)
			}
			headers["Authorization"] = "Bearer " + token.AccessToken
		}

		// Use shared streaming logic from Gemini
		return gemini.HandleGeminiResponsesStream(
			ctx,
			provider.streamingClient,
			completeURL,
			jsonData,
			headers,
			provider.networkConfig.ExtraHeaders,
			provider.networkConfig.StreamIdleTimeoutInSeconds,
			providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest),
			providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse),
			provider.GetProviderKey(),
			request.Model,
			postHookRunner,
			nil,
			provider.logger,
			postHookSpanFinalizer,
		)
	} else if publisher := responsesPublisher(ctx, request.Model); publisher != "" {
		return provider.openAIPublisherResponsesStream(ctx, postHookRunner, postHookSpanFinalizer, key, publisher, request)
	} else {
		ctx.SetValue(schemas.BifrostContextKeyIsResponsesToChatCompletionFallback, true)
		return provider.ChatCompletionStream(
			ctx,
			postHookRunner,
			postHookSpanFinalizer,
			key,
			request.ToChatRequest(),
		)
	}
}

// embeddingRequestBody builds the body an embedding request sends for its model: a Gemini embedding
// (batched for more than one input), a native multimodal embedding, or a text embedding. Key
// selection builds it too (CallerStorageKeys).
func embeddingRequestBody(ctx *schemas.BifrostContext, request *schemas.BifrostEmbeddingRequest) ([]byte, *schemas.BifrostError) {
	isGeminiEmbedding2Request := isVertexGeminiEmbeddingModel(request.Model)
	isGeminiBatchEmbedRequest := isGeminiEmbedding2Request && len(request.Input) > 1
	isNativeMultimodalRequest := isVertexNativeMultimodalEmbeddingModel(request.Model)

	// Branch before the call so each converter keeps its concrete body type.
	var jsonBody []byte
	var bifrostErr *schemas.BifrostError
	switch {
	case isGeminiBatchEmbedRequest:
		jsonBody, bifrostErr = providerUtils.CheckContextAndGetRequestBody(ctx, request, func() (*VertexGeminiBatchEmbeddingRequest, error) {
			return ToVertexGeminiBatchEmbeddingRequest(ctx, request)
		})
	case isGeminiEmbedding2Request:
		jsonBody, bifrostErr = providerUtils.CheckContextAndGetRequestBody(ctx, request, func() (*VertexGeminiEmbeddingRequest, error) {
			return ToVertexGeminiEmbeddingRequest(ctx, request)
		})
	case isNativeMultimodalRequest:
		jsonBody, bifrostErr = providerUtils.CheckContextAndGetRequestBody(ctx, request, func() (*VertexEmbeddingRequest, error) {
			return ToVertexMultimodalEmbeddingRequest(request)
		})
	default:
		jsonBody, bifrostErr = providerUtils.CheckContextAndGetRequestBody(ctx, request, func() (*VertexEmbeddingRequest, error) {
			return ToVertexEmbeddingRequest(request)
		})
	}
	return jsonBody, bifrostErr
}

// Embedding generates embeddings for the given input text(s) using Vertex AI.
// All Vertex AI embedding models use the same response format regardless of the model type.
// Returns a BifrostResponse containing the embedding(s) and any error that occurred.
func (provider *VertexProvider) Embedding(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostEmbeddingRequest) (*schemas.BifrostEmbeddingResponse, *schemas.BifrostError) {
	projectID := resolveVertexProjectID(ctx, key)
	if projectID == "" {
		return nil, providerUtils.NewConfigurationError("project ID is not set")
	}

	region := resolveVertexRegion(ctx, key)
	if region == "" {
		return nil, providerUtils.NewConfigurationError("region is not set in key config")
	}

	isGeminiEmbedding2Request := isVertexGeminiEmbeddingModel(request.Model)
	isGeminiBatchEmbedRequest := isGeminiEmbedding2Request && len(request.Input) > 1

	jsonBody, bifrostErr := embeddingRequestBody(ctx, request)
	if bifrostErr != nil {
		return nil, bifrostErr
	}
	// A gs:// media input on a Gemini embedding is sent as fileData.fileUri.
	if refusal := callerBodyGCSRefusal(ctx, key, jsonBody); refusal != nil {
		return nil, refusal
	}

	authQuery := ""
	if key.Value.GetValue() != "" {
		authQuery = fmt.Sprintf("key=%s", url.QueryEscape(key.Value.GetValue()))
	}

	// For custom/fine-tuned models, validate projectNumber is set
	projectNumber := resolveVertexProjectNumber(ctx, key)
	if schemas.IsAllDigitsASCII(request.Model) && projectNumber == "" {
		return nil, providerUtils.NewConfigurationError("project number is not set for fine-tuned models")
	}

	// Gemini embedding models use :embedContent for single embeddings and
	// :batchEmbedContents for several inputs, all others use :predict.
	endpointSuffix := ":predict"
	if isGeminiBatchEmbedRequest {
		endpointSuffix = ":batchEmbedContents"
	} else if isGeminiEmbedding2Request {
		endpointSuffix = ":embedContent"
	}
	completeURL := getCompleteURLForGeminiEndpoint(request.Model, region, projectID, projectNumber, endpointSuffix)

	// Create HTTP request for streaming
	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	respOwned := true
	defer func() {
		if respOwned {
			fasthttp.ReleaseResponse(resp)
		}
	}()

	req.Header.SetMethod(http.MethodPost)
	req.Header.SetContentType("application/json")

	// Set any extra headers from network config
	providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)

	// If auth query is set, add it to the URL
	// Otherwise, get the oauth2 token and set the Authorization header
	if authQuery != "" {
		completeURL = fmt.Sprintf("%s?%s", completeURL, authQuery)
	} else {
		tokenSource, err := provider.getAuthTokenSource(key)
		if err != nil {
			return nil, providerUtils.NewBifrostOperationError("error creating auth token source", err)
		}
		token, err := tokenSource.Token()
		if err != nil {
			return nil, providerUtils.NewBifrostOperationError("error getting token", err)
		}
		req.Header.Set("Authorization", "Bearer "+token.AccessToken)
	}

	req.SetRequestURI(completeURL)

	usedLargePayloadBody := providerUtils.ApplyLargePayloadRequestBody(ctx, req)
	if !usedLargePayloadBody {
		req.SetBody(jsonBody)
	}

	// Make the request with optional large response streaming
	activeClient := providerUtils.PrepareResponseStreaming(ctx, provider.client, resp)
	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, activeClient, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, providerUtils.EnrichError(ctx, bifrostErr, jsonBody, nil, provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
	}
	if usedLargePayloadBody {
		providerUtils.DrainLargePayloadRemainder(ctx)
	}
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, providerUtils.ExtractProviderResponseHeaders(resp))

	if resp.StatusCode() != fasthttp.StatusOK {
		providerUtils.MaterializeStreamErrorBody(ctx, resp)
		// Remove client from pool for authentication/authorization errors
		if resp.StatusCode() == fasthttp.StatusUnauthorized || resp.StatusCode() == fasthttp.StatusForbidden {
			provider.removeVertexClient(key)
		}

		return nil, providerUtils.EnrichError(ctx, parseVertexError(resp), jsonBody, resp.Body(), provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
	}

	responseBody, isLargeResp, decodeErr := providerUtils.FinalizeResponseWithLargeDetection(ctx, resp, provider.logger)
	if decodeErr != nil {
		return nil, providerUtils.EnrichError(ctx, decodeErr, jsonBody, nil, provider.sendBackRawRequest, provider.sendBackRawResponse)
	}
	if isLargeResp {
		respOwned = false
		return &schemas.BifrostEmbeddingResponse{
			Model: request.Model,
			ExtraFields: schemas.BifrostResponseExtraFields{
				Latency:                 latency.Milliseconds(),
				ProviderResponseHeaders: providerUtils.ExtractProviderResponseHeaders(resp),
			},
		}, nil
	}

	// Parse the provider's embedding response using the matching typed response
	var vertexResponse VertexEmbeddingResponse
	var geminiResponse gemini.GeminiEmbeddingResponse
	var umErr error
	pt, ph := providerUtils.StartResponseParseSpan(ctx)
	if isGeminiEmbedding2Request {
		umErr = sonic.Unmarshal(responseBody, &geminiResponse)
	} else {
		umErr = sonic.Unmarshal(responseBody, &vertexResponse)
	}
	if pt != nil {
		if umErr != nil {
			pt.EndSpan(ph, schemas.SpanStatusError, "response parse failed")
		} else {
			pt.EndSpan(ph, schemas.SpanStatusOk, "")
		}
	}
	if umErr != nil {
		return nil, providerUtils.EnrichError(ctx, providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseUnmarshal, umErr), jsonBody, responseBody, provider.sendBackRawRequest, provider.sendBackRawResponse)
	}

	// Use centralized Vertex converter
	var bifrostResponse *schemas.BifrostEmbeddingResponse
	ct, ch := providerUtils.StartResponseConvertorSpan(ctx)
	if isGeminiEmbedding2Request {
		bifrostResponse = gemini.ToBifrostEmbeddingResponse(&geminiResponse, request.Model)
	} else {
		bifrostResponse = vertexResponse.ToBifrostEmbeddingResponse()
	}
	if ct != nil {
		ct.EndSpan(ch, schemas.SpanStatusOk, "")
	}

	if bifrostResponse == nil {
		return nil, providerUtils.EnrichError(
			ctx,
			providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseUnmarshal, fmt.Errorf("provider returned empty embedding response")),
			jsonBody,
			responseBody,
			provider.sendBackRawRequest,
			provider.sendBackRawResponse,
		)
	}

	// Set ExtraFields
	bifrostResponse.ExtraFields.Latency = latency.Milliseconds()
	bifrostResponse.ExtraFields.ProviderResponseHeaders = providerUtils.ExtractProviderResponseHeaders(resp)
	bifrostResponse.Model = request.Model

	// Set raw request if enabled
	if providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest) {
		providerUtils.ParseAndSetRawRequest(&bifrostResponse.ExtraFields, jsonBody)
	}

	// Set raw response if enabled
	if providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse) {
		var rawResponseMap map[string]interface{}
		if err := sonic.Unmarshal(resp.Body(), &rawResponseMap); err != nil {
			return nil, providerUtils.EnrichError(ctx, providerUtils.NewBifrostOperationError(schemas.ErrProviderRawResponseUnmarshal, err), jsonBody, resp.Body(), provider.sendBackRawRequest, provider.sendBackRawResponse)
		}
		bifrostResponse.ExtraFields.RawResponse = rawResponseMap
	}

	return bifrostResponse, nil
}

// Speech synthesizes audio. Gemini TTS models go through generateContent, which reports the token usage billing reads.
// Every other model is served by Cloud Text-to-Speech (Chirp 3 HD and the other Google voices), authenticated with the
// key's Google credentials but sent to texttospeech.googleapis.com, not Vertex AI.
func (provider *VertexProvider) Speech(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostSpeechRequest) (*schemas.BifrostSpeechResponse, *schemas.BifrostError) {
	if schemas.IsGeminiModelFamily(ctx, request.Model) {
		return provider.geminiSpeech(ctx, key, request)
	}
	if key.VertexKeyConfig == nil {
		return nil, providerUtils.NewConfigurationError("vertex speech needs Google credentials in the key's vertex config; Cloud Text-to-Speech does not accept API keys")
	}

	jsonBody, bifrostErr := providerUtils.CheckContextAndGetRequestBody(
		ctx,
		request,
		func() (*VertexSpeechRequest, error) {
			return ToVertexSpeechRequest(request)
		},
	)
	if bifrostErr != nil {
		return nil, bifrostErr
	}
	if refusal := callerBodyGCSRefusal(ctx, key, jsonBody); refusal != nil {
		return nil, refusal
	}

	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)

	req.Header.SetMethod(http.MethodPost)
	req.SetRequestURI(vertexTextToSpeechURL)
	req.Header.SetContentType("application/json")
	if projectID := strings.TrimSpace(resolveVertexProjectID(ctx, key)); projectID != "" {
		req.Header.Set("X-Goog-User-Project", projectID)
	}

	providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)

	tokenSource, err := provider.getAuthTokenSource(key)
	if err != nil {
		return nil, providerUtils.NewBifrostOperationError("error creating auth token source", err)
	}
	token, err := tokenSource.Token()
	if err != nil {
		return nil, providerUtils.NewBifrostOperationError("error getting token", err)
	}
	req.Header.Set("Authorization", "Bearer "+token.AccessToken)

	if !providerUtils.ApplyLargePayloadRequestBody(ctx, req) {
		req.SetBody(jsonBody)
	}

	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, providerUtils.EnrichError(ctx, bifrostErr, jsonBody, nil, provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
	}
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, providerUtils.ExtractProviderResponseHeaders(resp))

	if resp.StatusCode() != fasthttp.StatusOK {
		if resp.StatusCode() == fasthttp.StatusUnauthorized || resp.StatusCode() == fasthttp.StatusForbidden {
			provider.removeVertexClient(key)
		}
		return nil, providerUtils.EnrichError(ctx, parseVertexError(resp), jsonBody, nil, provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
	}

	body, err := providerUtils.CheckAndDecodeBody(resp)
	if err != nil {
		return nil, providerUtils.EnrichError(ctx, providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseDecode, err), jsonBody, nil, provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
	}

	speechResponse := &VertexSpeechResponse{}
	rawRequest, rawResponse, bifrostErr := providerUtils.HandleProviderResponse(body, speechResponse, jsonBody, providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest), providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse))
	if bifrostErr != nil {
		return nil, providerUtils.EnrichError(ctx, bifrostErr, jsonBody, body, provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
	}
	audio, err := base64.StdEncoding.DecodeString(speechResponse.AudioContent)
	if err != nil {
		return nil, providerUtils.EnrichError(ctx, providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseDecode, err), jsonBody, body, provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
	}

	bifrostResponse := &schemas.BifrostSpeechResponse{
		Audio: audio,
		ExtraFields: schemas.BifrostResponseExtraFields{
			Latency:                 latency.Milliseconds(),
			ProviderResponseHeaders: providerUtils.ExtractProviderResponseHeaders(resp),
		},
	}
	if providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest) {
		bifrostResponse.ExtraFields.RawRequest = rawRequest
	}
	if providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse) {
		bifrostResponse.ExtraFields.RawResponse = rawResponse
	}
	return bifrostResponse, nil
}

// geminiSpeech synthesizes with a Gemini TTS model through the Vertex generateContent endpoint.
func (provider *VertexProvider) geminiSpeech(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostSpeechRequest) (*schemas.BifrostSpeechResponse, *schemas.BifrostError) {
	jsonBody, bifrostErr := providerUtils.CheckContextAndGetRequestBody(
		ctx,
		request,
		func() (*gemini.GeminiGenerationRequest, error) {
			return toVertexGeminiSpeechRequest(request)
		},
	)
	if bifrostErr != nil {
		return nil, bifrostErr
	}
	if refusal := callerBodyGCSRefusal(ctx, key, jsonBody); refusal != nil {
		return nil, refusal
	}

	projectID := resolveVertexProjectID(ctx, key)
	if projectID == "" {
		return nil, providerUtils.NewConfigurationError("project ID is not set")
	}

	region := resolveVertexRegion(ctx, key)
	if region == "" {
		return nil, providerUtils.NewConfigurationError("region is not set in key config")
	}

	completeURL := getCompleteURLForGeminiEndpoint(request.Model, region, projectID, "", ":generateContent")

	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)

	req.Header.SetMethod(http.MethodPost)
	req.Header.SetContentType("application/json")
	providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)

	if value := key.Value.GetValue(); value != "" {
		completeURL = fmt.Sprintf("%s?key=%s", completeURL, url.QueryEscape(value))
	} else {
		tokenSource, err := provider.getAuthTokenSource(key)
		if err != nil {
			return nil, providerUtils.NewBifrostOperationError("error creating auth token source", err)
		}
		token, err := tokenSource.Token()
		if err != nil {
			return nil, providerUtils.NewBifrostOperationError("error getting token", err)
		}
		req.Header.Set("Authorization", "Bearer "+token.AccessToken)
	}
	req.SetRequestURI(completeURL)

	if !providerUtils.ApplyLargePayloadRequestBody(ctx, req) {
		req.SetBody(jsonBody)
	}

	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, providerUtils.EnrichError(ctx, bifrostErr, jsonBody, nil, provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
	}
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, providerUtils.ExtractProviderResponseHeaders(resp))

	if resp.StatusCode() != fasthttp.StatusOK {
		if resp.StatusCode() == fasthttp.StatusUnauthorized || resp.StatusCode() == fasthttp.StatusForbidden {
			provider.removeVertexClient(key)
		}
		return nil, providerUtils.EnrichError(ctx, parseVertexError(resp), jsonBody, nil, provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
	}

	body, err := providerUtils.CheckAndDecodeBody(resp)
	if err != nil {
		return nil, providerUtils.EnrichError(ctx, providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseDecode, err), jsonBody, nil, provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
	}

	geminiResponse := &gemini.GenerateContentResponse{}
	rawRequest, rawResponse, bifrostErr := providerUtils.HandleProviderResponse(body, geminiResponse, jsonBody, providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest), providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse))
	if bifrostErr != nil {
		return nil, providerUtils.EnrichError(ctx, bifrostErr, jsonBody, body, provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
	}

	responseFormat := ""
	if request.Params != nil {
		responseFormat = request.Params.ResponseFormat
	}
	ctx.SetValue(gemini.BifrostContextKeyResponseFormat, responseFormat)
	bifrostResponse, err := geminiResponse.ToBifrostSpeechResponse(ctx)
	if err != nil {
		return nil, providerUtils.EnrichError(ctx, providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseDecode, err), jsonBody, body, provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
	}

	bifrostResponse.ExtraFields.Latency = latency.Milliseconds()
	bifrostResponse.ExtraFields.ProviderResponseHeaders = providerUtils.ExtractProviderResponseHeaders(resp)
	if providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest) {
		bifrostResponse.ExtraFields.RawRequest = rawRequest
	}
	if providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse) {
		bifrostResponse.ExtraFields.RawResponse = rawResponse
	}
	return bifrostResponse, nil
}

// Rerank performs a rerank request using Vertex Discovery Engine ranking API.
func (provider *VertexProvider) Rerank(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostRerankRequest) (*schemas.BifrostRerankResponse, *schemas.BifrostError) {
	projectID := strings.TrimSpace(resolveVertexProjectID(ctx, key))
	if projectID == "" {
		return nil, providerUtils.NewConfigurationError("project ID is not set")
	}

	options, err := getVertexRerankOptions(projectID, request.Params)
	if err != nil {
		return nil, providerUtils.NewConfigurationError(err.Error())
	}

	jsonBody, bifrostErr := providerUtils.CheckContextAndGetRequestBody(
		ctx,
		request,
		func() (*VertexRankRequest, error) {
			return ToVertexRankRequest(request, options)
		},
	)
	if bifrostErr != nil {
		return nil, bifrostErr
	}
	if refusal := callerBodyGCSRefusal(ctx, key, jsonBody); refusal != nil {
		return nil, refusal
	}

	completeURL := fmt.Sprintf("https://discoveryengine.googleapis.com/v1/%s:rank", options.RankingConfig)

	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	respOwned := true
	defer func() {
		if respOwned {
			fasthttp.ReleaseResponse(resp)
		}
	}()

	req.Header.SetMethod(http.MethodPost)
	req.SetRequestURI(completeURL)
	req.Header.SetContentType("application/json")
	req.Header.Set("X-Goog-User-Project", projectID)

	providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)

	tokenSource, err := provider.getAuthTokenSource(key)
	if err != nil {
		return nil, providerUtils.NewBifrostOperationError("error creating auth token source", err)
	}
	token, err := tokenSource.Token()
	if err != nil {
		return nil, providerUtils.NewBifrostOperationError("error getting token", err)
	}
	req.Header.Set("Authorization", "Bearer "+token.AccessToken)

	usedLargePayloadBody := providerUtils.ApplyLargePayloadRequestBody(ctx, req)
	if !usedLargePayloadBody {
		req.SetBody(jsonBody)
	}

	// Make the request with optional large response streaming
	activeClient := providerUtils.PrepareResponseStreaming(ctx, provider.client, resp)
	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, activeClient, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, providerUtils.EnrichError(ctx, bifrostErr, jsonBody, nil, provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
	}
	if usedLargePayloadBody {
		providerUtils.DrainLargePayloadRemainder(ctx)
	}
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, providerUtils.ExtractProviderResponseHeaders(resp))

	if resp.StatusCode() != fasthttp.StatusOK {
		providerUtils.MaterializeStreamErrorBody(ctx, resp)
		if resp.StatusCode() == fasthttp.StatusUnauthorized || resp.StatusCode() == fasthttp.StatusForbidden {
			provider.removeVertexClient(key)
		}

		errorMessage := parseDiscoveryEngineErrorMessage(resp.Body())
		parsedError := parseVertexError(resp)

		if strings.TrimSpace(errorMessage) != "" {
			shouldOverride := parsedError == nil ||
				parsedError.Error == nil ||
				strings.TrimSpace(parsedError.Error.Message) == "" ||
				parsedError.Error.Message == "Unknown error" ||
				parsedError.Error.Message == schemas.ErrProviderResponseUnmarshal

			if shouldOverride {
				overridden := providerUtils.NewProviderAPIError(errorMessage, nil, resp.StatusCode(), nil, nil)
				if parsedError != nil {
					// Keep the retry hint parseVertexError read from the response.
					overridden.ExtraFields.RetryAfter = parsedError.ExtraFields.RetryAfter
				}
				parsedError = overridden
			}
		}

		return nil, providerUtils.EnrichError(ctx, parsedError, jsonBody, resp.Body(), provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
	}

	responseBody, isLargeResp, decodeErr := providerUtils.FinalizeResponseWithLargeDetection(ctx, resp, provider.logger)
	if decodeErr != nil {
		return nil, providerUtils.EnrichError(ctx, decodeErr, jsonBody, nil, provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
	}
	if isLargeResp {
		respOwned = false
		return &schemas.BifrostRerankResponse{
			Model: request.Model,
			ExtraFields: schemas.BifrostResponseExtraFields{
				Latency:                 latency.Milliseconds(),
				ProviderResponseHeaders: providerUtils.ExtractProviderResponseHeaders(resp),
			},
		}, nil
	}

	vertexResponse := &VertexRankResponse{}
	rawRequest, rawResponse, bifrostErr := providerUtils.HandleProviderResponse(responseBody, vertexResponse, jsonBody, providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest), providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse))
	if bifrostErr != nil {
		return nil, providerUtils.EnrichError(ctx, bifrostErr, jsonBody, responseBody, provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
	}

	returnDocuments := request.Params != nil && request.Params.ReturnDocuments != nil && *request.Params.ReturnDocuments
	bifrostResponse, err := vertexResponse.ToBifrostRerankResponse(request.Documents, returnDocuments)
	if err != nil {
		return nil, providerUtils.EnrichError(ctx, providerUtils.NewBifrostOperationError("error converting rerank response", err), jsonBody, responseBody, provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
	}

	bifrostResponse.ExtraFields.Latency = latency.Milliseconds()
	bifrostResponse.ExtraFields.ProviderResponseHeaders = providerUtils.ExtractProviderResponseHeaders(resp)

	if providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest) {
		bifrostResponse.ExtraFields.RawRequest = rawRequest
	}

	if providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse) {
		bifrostResponse.ExtraFields.RawResponse = rawResponse
	}

	return bifrostResponse, nil
}

// Decision is not supported by the Vertex provider.
func (provider *VertexProvider) Decision(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.DecisionRequest, provider.GetProviderKey())
}

// OCR is not supported by the Vertex provider.
func (provider *VertexProvider) OCR(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostOCRRequest) (*schemas.BifrostOCRResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.OCRRequest, provider.GetProviderKey())
}

// SpeechStream streams Gemini TTS models through streamGenerateContent. Cloud Text-to-Speech only streams over gRPC,
// so every other model is unsupported.
func (provider *VertexProvider) SpeechStream(ctx *schemas.BifrostContext, postHookRunner schemas.PostHookRunner, postHookSpanFinalizer func(context.Context), key schemas.Key, request *schemas.BifrostSpeechRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	if !schemas.IsGeminiModelFamily(ctx, request.Model) {
		unsupported := providerUtils.NewUnsupportedOperationError(schemas.SpeechStreamRequest, provider.GetProviderKey())
		unsupported.Error.Message = fmt.Sprintf("%s is not supported for model %s on the %s provider; only Gemini TTS models can stream there", schemas.SpeechStreamRequest, request.Model, provider.GetProviderKey())
		return nil, unsupported
	}

	jsonBody, bifrostErr := providerUtils.CheckContextAndGetRequestBody(
		ctx,
		request,
		func() (*gemini.GeminiGenerationRequest, error) {
			return toVertexGeminiSpeechRequest(request)
		},
	)
	if bifrostErr != nil {
		return nil, bifrostErr
	}
	if refusal := callerBodyGCSRefusal(ctx, key, jsonBody); refusal != nil {
		return nil, refusal
	}

	projectID := resolveVertexProjectID(ctx, key)
	if projectID == "" {
		return nil, providerUtils.NewConfigurationError("project ID is not set")
	}

	region := resolveVertexRegion(ctx, key)
	if region == "" {
		return nil, providerUtils.NewConfigurationError("region is not set in key config")
	}

	completeURL := getCompleteURLForGeminiEndpoint(request.Model, region, projectID, "", ":streamGenerateContent")
	headers := map[string]string{
		"Accept":        "text/event-stream",
		"Cache-Control": "no-cache",
	}
	if value := key.Value.GetValue(); value != "" {
		completeURL = fmt.Sprintf("%s?alt=sse&key=%s", completeURL, url.QueryEscape(value))
	} else {
		completeURL = fmt.Sprintf("%s?alt=sse", completeURL)
		tokenSource, err := provider.getAuthTokenSource(key)
		if err != nil {
			return nil, providerUtils.NewBifrostOperationError("error creating auth token source", err)
		}
		token, err := tokenSource.Token()
		if err != nil {
			return nil, providerUtils.NewBifrostOperationError("error getting token", err)
		}
		headers["Authorization"] = "Bearer " + token.AccessToken
	}

	return gemini.HandleGeminiSpeechStream(
		ctx,
		provider.streamingClient,
		completeURL,
		jsonBody,
		headers,
		provider.networkConfig.ExtraHeaders,
		provider.networkConfig.StreamIdleTimeoutInSeconds,
		providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest),
		providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse),
		request,
		postHookRunner,
		provider.logger,
		postHookSpanFinalizer,
	)
}

// Transcription is not supported by the Vertex provider.
func (provider *VertexProvider) Transcription(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostTranscriptionRequest) (*schemas.BifrostTranscriptionResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.TranscriptionRequest, provider.GetProviderKey())
}

// TranscriptionStream is not supported by the Vertex provider.
func (provider *VertexProvider) TranscriptionStream(ctx *schemas.BifrostContext, postHookRunner schemas.PostHookRunner, postHookSpanFinalizer func(context.Context), key schemas.Key, request *schemas.BifrostTranscriptionRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.TranscriptionStreamRequest, provider.GetProviderKey())
}

func (provider *VertexProvider) ImageGeneration(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostImageGenerationRequest) (*schemas.BifrostImageGenerationResponse, *schemas.BifrostError) {
	// Validate model type before processing
	if !schemas.IsGeminiModelFamily(ctx, request.Model) && !schemas.IsAllDigitsASCII(request.Model) && !schemas.IsImagenModelFamily(ctx, request.Model) {
		return nil, providerUtils.NewConfigurationError(fmt.Sprintf("image generation is only supported for Gemini and Imagen models, got: %s", request.Model))
	}

	jsonBody, bifrostErr := providerUtils.CheckContextAndGetRequestBody(
		ctx,
		request,
		func() (*VertexRawRequestBody, error) {
			var rawBody []byte
			var extraParams map[string]interface{}
			var err error

			if schemas.IsGeminiModelFamily(ctx, request.Model) || schemas.IsAllDigitsASCII(request.Model) {
				reqBody := gemini.ToGeminiImageGenerationRequest(request)
				if reqBody == nil {
					return nil, fmt.Errorf("image generation input is not provided")
				}
				extraParams = reqBody.GetExtraParams()
				// Strip unsupported fields for Vertex Gemini
				stripVertexGeminiUnsupportedFields(reqBody)
				// Marshal to JSON bytes, preserving key order
				rawBody, err = providerUtils.MarshalSorted(reqBody)
				if err != nil {
					return nil, fmt.Errorf("failed to marshal request body: %w", err)
				}
			} else if schemas.IsImagenModelFamily(ctx, request.Model) {
				reqBody := gemini.ToImagenImageGenerationRequest(request)
				if reqBody == nil {
					return nil, fmt.Errorf("image generation input is not provided")
				}
				extraParams = reqBody.GetExtraParams()
				// Marshal to JSON bytes, preserving key order
				rawBody, err = providerUtils.MarshalSorted(reqBody)
				if err != nil {
					return nil, fmt.Errorf("failed to marshal request body: %w", err)
				}
			}

			// Remove region field if present
			rawBody, err = providerUtils.DeleteJSONField(rawBody, "region")
			if err != nil {
				return nil, fmt.Errorf("failed to delete region field: %w", err)
			}
			return &VertexRawRequestBody{RawBody: rawBody, ExtraParams: extraParams}, nil
		},
	)
	if bifrostErr != nil {
		return nil, bifrostErr
	}
	if refusal := callerBodyGCSRefusal(ctx, key, jsonBody); refusal != nil {
		return nil, refusal
	}

	projectID := resolveVertexProjectID(ctx, key)
	if projectID == "" {
		return nil, providerUtils.NewConfigurationError("project ID is not set")
	}

	region := resolveVertexRegion(ctx, key)
	if region == "" {
		return nil, providerUtils.NewConfigurationError("region is not set in key config")
	}

	// Auth query is used for fine-tuned models to pass the API key in the query string
	authQuery := ""
	// Determine the URL based on model type
	var completeURL string
	if schemas.IsAllDigitsASCII(request.Model) {
		// Custom Fine-tuned models use OpenAPI endpoint
		projectNumber := resolveVertexProjectNumber(ctx, key)
		if projectNumber == "" {
			return nil, providerUtils.NewConfigurationError("project number is not set for fine-tuned models")
		}
		if value := key.Value.GetValue(); value != "" {
			authQuery = fmt.Sprintf("key=%s", url.QueryEscape(value))
		}
		completeURL = getVertexEndpointURL(region, "v1beta1", projectNumber, request.Model, ":generateContent")

	} else if schemas.IsImagenModelFamily(ctx, request.Model) {
		// Imagen models are published models, use publishers/google/models path
		if value := key.Value.GetValue(); value != "" {
			authQuery = fmt.Sprintf("key=%s", url.QueryEscape(value))
		}
		completeURL = getVertexPublisherModelURL(region, "v1", projectID, "google", gemini.NormalizeModelName(request.Model), ":predict")
	} else if schemas.IsGeminiModelFamily(ctx, request.Model) {
		if value := key.Value.GetValue(); value != "" {
			authQuery = fmt.Sprintf("key=%s", url.QueryEscape(value))
		}
		completeURL = getVertexPublisherModelURL(region, "v1", projectID, "google", gemini.NormalizeModelName(request.Model), ":generateContent")
	}

	// Create HTTP request for image generation
	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	respOwned := true
	defer func() {
		if respOwned {
			fasthttp.ReleaseResponse(resp)
		}
	}()

	req.Header.SetMethod(http.MethodPost)
	req.Header.SetContentType("application/json")
	providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)

	// If auth query is set, add it to the URL
	// Otherwise, get the oauth2 token and set the Authorization header
	if authQuery != "" {
		completeURL = fmt.Sprintf("%s?%s", completeURL, authQuery)
	} else {
		// Getting oauth2 token
		tokenSource, err := provider.getAuthTokenSource(key)
		if err != nil {
			return nil, providerUtils.NewBifrostOperationError("error creating auth token source", err)
		}
		token, err := tokenSource.Token()
		if err != nil {
			return nil, providerUtils.NewBifrostOperationError("error getting token", err)
		}
		req.Header.Set("Authorization", "Bearer "+token.AccessToken)
	}

	req.SetRequestURI(completeURL)
	usedLargePayloadBody := providerUtils.ApplyLargePayloadRequestBody(ctx, req)
	if !usedLargePayloadBody {
		req.SetBody(jsonBody)
	}

	// Make the request with optional large response streaming
	activeClient := providerUtils.PrepareResponseStreaming(ctx, provider.client, resp)
	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, activeClient, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, providerUtils.EnrichError(ctx, bifrostErr, jsonBody, nil, provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
	}
	if usedLargePayloadBody {
		providerUtils.DrainLargePayloadRemainder(ctx)
	}
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, providerUtils.ExtractProviderResponseHeaders(resp))

	if resp.StatusCode() != fasthttp.StatusOK {
		providerUtils.MaterializeStreamErrorBody(ctx, resp)
		// Remove client from pool for authentication/authorization errors
		if resp.StatusCode() == fasthttp.StatusUnauthorized || resp.StatusCode() == fasthttp.StatusForbidden {
			provider.removeVertexClient(key)
		}
		return nil, providerUtils.EnrichError(ctx, parseVertexError(resp), jsonBody, nil, provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
	}

	responseBody, isLargeResp, decodeErr := providerUtils.FinalizeResponseWithLargeDetection(ctx, resp, provider.logger)
	if decodeErr != nil {
		return nil, providerUtils.EnrichError(ctx, decodeErr, jsonBody, nil, provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
	}
	if isLargeResp {
		respOwned = false
		return &schemas.BifrostImageGenerationResponse{
			ExtraFields: schemas.BifrostResponseExtraFields{
				Latency:                 latency.Milliseconds(),
				ProviderResponseHeaders: providerUtils.ExtractProviderResponseHeaders(resp),
			},
		}, nil
	}

	if schemas.IsGeminiModelFamily(ctx, request.Model) || schemas.IsAllDigitsASCII(request.Model) {
		geminiResponse := gemini.GenerateContentResponse{}

		rawRequest, rawResponse, bifrostErr := providerUtils.HandleProviderResponseCtx(ctx, responseBody, &geminiResponse, jsonBody, providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest), providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse))
		if bifrostErr != nil {
			return nil, providerUtils.EnrichError(ctx, bifrostErr, jsonBody, responseBody, provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
		}

		response, err := geminiResponse.ToBifrostImageGenerationResponse()
		if err != nil {
			return nil, providerUtils.EnrichError(ctx, err, jsonBody, responseBody, provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
		}

		response.ExtraFields.Latency = latency.Milliseconds()
		response.ExtraFields.ProviderResponseHeaders = providerUtils.ExtractProviderResponseHeaders(resp)

		if providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest) {
			response.ExtraFields.RawRequest = rawRequest
		}

		if providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse) {
			response.ExtraFields.RawResponse = rawResponse
		}

		return response, nil
	} else {
		// Handle Imagen responses
		imagenResponse := gemini.GeminiImagenResponse{}

		rawRequest, rawResponse, bifrostErr := providerUtils.HandleProviderResponseCtx(ctx, responseBody, &imagenResponse, jsonBody, providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest), providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse))
		if bifrostErr != nil {
			return nil, providerUtils.EnrichError(ctx, bifrostErr, jsonBody, responseBody, provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
		}

		response := imagenResponse.ToBifrostImageGenerationResponse()
		response.ExtraFields.Latency = latency.Milliseconds()
		response.ExtraFields.ProviderResponseHeaders = providerUtils.ExtractProviderResponseHeaders(resp)

		if providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest) {
			response.ExtraFields.RawRequest = rawRequest
		}

		if providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse) {
			response.ExtraFields.RawResponse = rawResponse
		}

		return response, nil
	}
}

// ImageGenerationStream is not supported by the Vertex provider.
func (provider *VertexProvider) ImageGenerationStream(ctx *schemas.BifrostContext, postHookRunner schemas.PostHookRunner, postHookSpanFinalizer func(context.Context), key schemas.Key, request *schemas.BifrostImageGenerationRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.ImageGenerationStreamRequest, provider.GetProviderKey())
}

// ImageEdit edits images for the given input text(s) using Vertex AI.
// Returns a BifrostResponse containing the images and any error that occurred.
func (provider *VertexProvider) ImageEdit(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostImageEditRequest) (*schemas.BifrostImageGenerationResponse, *schemas.BifrostError) {
	// Validate model type before processing
	if !schemas.IsGeminiModelFamily(ctx, request.Model) && !schemas.IsAllDigitsASCII(request.Model) && !schemas.IsImagenModelFamily(ctx, request.Model) {
		return nil, providerUtils.NewConfigurationError(fmt.Sprintf("image edit is only supported for Gemini and Imagen models, got: %s", request.Model))
	}

	jsonBody, bifrostErr := providerUtils.CheckContextAndGetRequestBody(
		ctx,
		request,
		func() (*VertexRawRequestBody, error) {
			var rawBody []byte
			var extraParams map[string]interface{}
			var err error

			if schemas.IsGeminiModelFamily(ctx, request.Model) || schemas.IsAllDigitsASCII(request.Model) {
				reqBody := gemini.ToGeminiImageEditRequest(request)
				if reqBody == nil {
					return nil, fmt.Errorf("image edit input is not provided")
				}
				extraParams = reqBody.GetExtraParams()
				// Strip unsupported fields for Vertex Gemini
				stripVertexGeminiUnsupportedFields(reqBody)
				// Marshal to JSON bytes, preserving key order
				rawBody, err = providerUtils.MarshalSorted(reqBody)
				if err != nil {
					return nil, fmt.Errorf("failed to marshal request body: %w", err)
				}
			} else if schemas.IsImagenModelFamily(ctx, request.Model) {
				reqBody := gemini.ToImagenImageEditRequest(request)
				if reqBody == nil {
					return nil, fmt.Errorf("image edit input is not provided")
				}
				extraParams = reqBody.GetExtraParams()
				// Marshal to JSON bytes, preserving key order
				rawBody, err = providerUtils.MarshalSorted(reqBody)
				if err != nil {
					return nil, fmt.Errorf("failed to marshal request body: %w", err)
				}
			}

			// Remove region field if present
			rawBody, err = providerUtils.DeleteJSONField(rawBody, "region")
			if err != nil {
				return nil, fmt.Errorf("failed to delete region field: %w", err)
			}
			return &VertexRawRequestBody{RawBody: rawBody, ExtraParams: extraParams}, nil
		},
	)
	if bifrostErr != nil {
		return nil, bifrostErr
	}
	if refusal := callerBodyGCSRefusal(ctx, key, jsonBody); refusal != nil {
		return nil, refusal
	}

	projectID := resolveVertexProjectID(ctx, key)
	if projectID == "" {
		return nil, providerUtils.NewConfigurationError("project ID is not set")
	}

	region := resolveVertexRegion(ctx, key)
	if region == "" {
		return nil, providerUtils.NewConfigurationError("region is not set in key config")
	}

	authQuery := ""
	if value := key.Value.GetValue(); value != "" {
		authQuery = fmt.Sprintf("key=%s", url.QueryEscape(value))
	}

	var completeURL string
	if schemas.IsAllDigitsASCII(request.Model) {
		projectNumber := resolveVertexProjectNumber(ctx, key)
		if projectNumber == "" {
			return nil, providerUtils.NewConfigurationError("project number is not set for fine-tuned models")
		}
		completeURL = getVertexEndpointURL(region, "v1beta1", projectNumber, gemini.NormalizeModelName(request.Model), ":generateContent")
	} else if schemas.IsImagenModelFamily(ctx, request.Model) {
		completeURL = getVertexPublisherModelURL(region, "v1", projectID, "google", gemini.NormalizeModelName(request.Model), ":predict")
	} else if schemas.IsGeminiModelFamily(ctx, request.Model) {
		completeURL = getVertexPublisherModelURL(region, "v1", projectID, "google", gemini.NormalizeModelName(request.Model), ":generateContent")
	}

	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	respOwned := true
	defer func() {
		if respOwned {
			fasthttp.ReleaseResponse(resp)
		}
	}()

	req.Header.SetMethod(http.MethodPost)
	req.Header.SetContentType("application/json")
	providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)

	// If auth query is set, add it to the URL
	// Otherwise, get the oauth2 token and set the Authorization header
	if authQuery != "" {
		completeURL = fmt.Sprintf("%s?%s", completeURL, authQuery)
	} else {
		// Getting oauth2 token
		tokenSource, err := provider.getAuthTokenSource(key)
		if err != nil {
			return nil, providerUtils.NewBifrostOperationError("error creating auth token source", err)
		}
		token, err := tokenSource.Token()
		if err != nil {
			return nil, providerUtils.NewBifrostOperationError("error getting token", err)
		}
		req.Header.Set("Authorization", "Bearer "+token.AccessToken)
	}

	req.SetRequestURI(completeURL)
	usedLargePayloadBody := providerUtils.ApplyLargePayloadRequestBody(ctx, req)
	if !usedLargePayloadBody {
		req.SetBody(jsonBody)
	}

	// Make the request with optional large response streaming
	activeClient := providerUtils.PrepareResponseStreaming(ctx, provider.client, resp)
	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, activeClient, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, providerUtils.EnrichError(ctx, bifrostErr, jsonBody, nil, provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
	}
	if usedLargePayloadBody {
		providerUtils.DrainLargePayloadRemainder(ctx)
	}
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, providerUtils.ExtractProviderResponseHeaders(resp))

	if resp.StatusCode() != fasthttp.StatusOK {
		providerUtils.MaterializeStreamErrorBody(ctx, resp)
		if resp.StatusCode() == fasthttp.StatusUnauthorized || resp.StatusCode() == fasthttp.StatusForbidden {
			provider.removeVertexClient(key)
		}
		return nil, providerUtils.EnrichError(ctx, parseVertexError(resp), jsonBody, nil, provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
	}

	responseBody, isLargeResp, decodeErr := providerUtils.FinalizeResponseWithLargeDetection(ctx, resp, provider.logger)
	if decodeErr != nil {
		return nil, providerUtils.EnrichError(ctx, decodeErr, jsonBody, nil, provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
	}
	if isLargeResp {
		respOwned = false
		return &schemas.BifrostImageGenerationResponse{
			ExtraFields: schemas.BifrostResponseExtraFields{
				Latency:                 latency.Milliseconds(),
				ProviderResponseHeaders: providerUtils.ExtractProviderResponseHeaders(resp),
			},
		}, nil
	}

	if schemas.IsGeminiModelFamily(ctx, request.Model) || schemas.IsAllDigitsASCII(request.Model) {
		geminiResponse := gemini.GenerateContentResponse{}

		rawRequest, rawResponse, bifrostErr := providerUtils.HandleProviderResponseCtx(ctx, responseBody, &geminiResponse, jsonBody, providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest), providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse))
		if bifrostErr != nil {
			return nil, providerUtils.EnrichError(ctx, bifrostErr, jsonBody, responseBody, provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
		}

		response, err := geminiResponse.ToBifrostImageGenerationResponse()
		if err != nil {
			return nil, providerUtils.EnrichError(ctx, err, jsonBody, responseBody, provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
		}

		response.ExtraFields.Latency = latency.Milliseconds()
		response.ExtraFields.ProviderResponseHeaders = providerUtils.ExtractProviderResponseHeaders(resp)

		if providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest) {
			response.ExtraFields.RawRequest = rawRequest
		}

		if providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse) {
			response.ExtraFields.RawResponse = rawResponse
		}

		return response, nil
	} else {
		// Handle Imagen responses
		imagenResponse := gemini.GeminiImagenResponse{}

		rawRequest, rawResponse, bifrostErr := providerUtils.HandleProviderResponseCtx(ctx, responseBody, &imagenResponse, jsonBody, providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest), providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse))
		if bifrostErr != nil {
			return nil, providerUtils.EnrichError(ctx, bifrostErr, jsonBody, responseBody, provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
		}

		response := imagenResponse.ToBifrostImageGenerationResponse()
		response.ExtraFields.Latency = latency.Milliseconds()
		response.ExtraFields.ProviderResponseHeaders = providerUtils.ExtractProviderResponseHeaders(resp)

		if providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest) {
			response.ExtraFields.RawRequest = rawRequest
		}
		if providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse) {
			response.ExtraFields.RawResponse = rawResponse
		}

		return response, nil
	}
}

// ImageEditStream is not supported by the Vertex provider.
func (provider *VertexProvider) ImageEditStream(ctx *schemas.BifrostContext, postHookRunner schemas.PostHookRunner, postHookSpanFinalizer func(context.Context), key schemas.Key, request *schemas.BifrostImageEditRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.ImageEditStreamRequest, provider.GetProviderKey())
}

// ImageVariation is not supported by the Vertex provider.
func (provider *VertexProvider) ImageVariation(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostImageVariationRequest) (*schemas.BifrostImageGenerationResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.ImageVariationRequest, provider.GetProviderKey())
}

// VideoGeneration generates a video using Vertex AI's Gemini models.
// Only Gemini models support video generation in Vertex AI.
// Uses the predictLongRunning endpoint for async video generation.
func (provider *VertexProvider) VideoGeneration(ctx *schemas.BifrostContext, key schemas.Key, bifrostReq *schemas.BifrostVideoGenerationRequest) (*schemas.BifrostVideoGenerationResponse, *schemas.BifrostError) {
	providerName := provider.GetProviderKey()

	// Only Gemini models support video generation in Vertex
	if !schemas.IsVeoModelFamily(ctx, bifrostReq.Model) && !schemas.IsAllDigitsASCII(bifrostReq.Model) {
		return nil, providerUtils.NewConfigurationError(fmt.Sprintf("video generation is only supported for Veo models in Vertex, got: %s", bifrostReq.Model))
	}

	// Convert Bifrost request to Gemini format (reusing Gemini converters)
	jsonData, bifrostErr := providerUtils.CheckContextAndGetRequestBody(
		ctx,
		bifrostReq,
		func() (*gemini.GeminiVideoGenerationRequest, error) {
			return gemini.ToGeminiVideoGenerationRequest(bifrostReq)
		},
	)
	if bifrostErr != nil {
		return nil, bifrostErr
	}
	// The inputs (image.gcsUri, video.uri) are read and storageUri is written with the key's
	// credentials, so all of them follow its bucket list.
	if refusal := callerBodyGCSRefusal(ctx, key, jsonData); refusal != nil {
		return nil, refusal
	}

	projectID := resolveVertexProjectID(ctx, key)
	if projectID == "" {
		return nil, providerUtils.NewConfigurationError("project ID is not set")
	}

	region := resolveVertexRegion(ctx, key)
	if region == "" {
		return nil, providerUtils.NewConfigurationError("region is not set in key config")
	}

	// Auth query is used to pass the API key in the query string
	authQuery := ""
	if key.Value.GetValue() != "" {
		authQuery = fmt.Sprintf("key=%s", url.QueryEscape(key.Value.GetValue()))
	}

	// For custom/fine-tuned models, validate projectNumber is set
	projectNumber := resolveVertexProjectNumber(ctx, key)
	if schemas.IsAllDigitsASCII(bifrostReq.Model) && projectNumber == "" {
		return nil, providerUtils.NewConfigurationError("project number is not set for fine-tuned models")
	}

	// Construct the URL for Gemini video generation using predictLongRunning
	completeURL := getCompleteURLForGeminiEndpoint(bifrostReq.Model, region, projectID, projectNumber, ":predictLongRunning")

	// Create HTTP request
	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)

	req.Header.SetMethod(http.MethodPost)
	req.Header.SetContentType("application/json")
	providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)

	// If auth query is set, add it to the URL
	// Otherwise, get the oauth2 token and set the Authorization header
	if authQuery != "" {
		completeURL = fmt.Sprintf("%s?%s", completeURL, authQuery)
	} else {
		tokenSource, err := provider.getAuthTokenSource(key)
		if err != nil {
			return nil, providerUtils.NewBifrostOperationError("error creating auth token source", err)
		}
		token, err := tokenSource.Token()
		if err != nil {
			return nil, providerUtils.NewBifrostOperationError("error getting token", err)
		}
		req.Header.Set("Authorization", "Bearer "+token.AccessToken)
	}

	req.SetRequestURI(completeURL)
	req.SetBody(jsonData)

	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, providerUtils.EnrichError(ctx, bifrostErr, jsonData, nil, provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
	}
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, providerUtils.ExtractProviderResponseHeaders(resp))

	// Handle error response
	if resp.StatusCode() != fasthttp.StatusOK {
		if resp.StatusCode() == fasthttp.StatusUnauthorized || resp.StatusCode() == fasthttp.StatusForbidden {
			provider.removeVertexClient(key)
		}
		return nil, providerUtils.EnrichError(ctx, parseVertexError(resp), jsonData, nil, provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
	}

	// Parse response
	body, err := providerUtils.CheckAndDecodeBody(resp)
	if err != nil {
		return nil, providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseDecode, err)
	}

	var operation gemini.GenerateVideosOperation
	rawRequest, rawResponse, bifrostErr := providerUtils.HandleProviderResponse(body, &operation, jsonData, providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest), providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse))
	if bifrostErr != nil {
		return nil, bifrostErr
	}
	// Convert to Bifrost response using Gemini converter
	bifrostResp, bifrostErr := gemini.ToBifrostVideoGenerationResponse(&operation, bifrostReq.Model)
	if bifrostErr != nil {
		return nil, bifrostErr
	}
	bifrostResp.ID = providerUtils.AddVideoIDProviderSuffix(bifrostResp.ID, providerName)

	bifrostResp.ExtraFields.Latency = latency.Milliseconds()
	bifrostResp.ExtraFields.ProviderResponseHeaders = providerUtils.ExtractProviderResponseHeaders(resp)

	if providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest) {
		bifrostResp.ExtraFields.RawRequest = rawRequest
	}
	if providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse) {
		bifrostResp.ExtraFields.RawResponse = rawResponse
	}

	return bifrostResp, nil
}

// vertexVideoOperationURL returns the fetchPredictOperation URL for a video operation name, on the operation's own region.
func vertexVideoOperationURL(taskID string) (string, *schemas.BifrostError) {
	parts, bifrostErr := parseVertexResourceName(taskID, "video_id", "projects", "", "locations", "", "publishers", "", "models", "", "operations", "")
	if bifrostErr != nil {
		return "", bifrostErr
	}
	return getVertexAPIBaseURL(parts[3], "v1") + "/" + strings.Join(parts[:8], "/") + ":fetchPredictOperation", nil
}

// VideoRetrieve retrieves the status of a video generation operation.
// Uses the fetchPredictOperation endpoint for Vertex AI.
func (provider *VertexProvider) VideoRetrieve(ctx *schemas.BifrostContext, key schemas.Key, bifrostReq *schemas.BifrostVideoRetrieveRequest) (*schemas.BifrostVideoGenerationResponse, *schemas.BifrostError) {
	sendBackRawResponse := providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse)
	sendBackRawRequest := providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest)

	// The operation name (bifrostReq.ID) already contains the full path:
	// projects/PROJECT_ID/locations/REGION/publishers/google/models/MODEL_ID/operations/OPERATION_ID
	// Its region, not the selected key's, decides the host: keys rotate across regions on model-less polls.
	taskID := providerUtils.StripVideoIDProviderSuffix(bifrostReq.ID, provider.GetProviderKey())
	completeURL, idErr := vertexVideoOperationURL(taskID)
	if idErr != nil {
		return nil, idErr
	}

	// Auth query is used to pass the API key in the query string
	authQuery := ""
	if key.Value.GetValue() != "" {
		authQuery = fmt.Sprintf("key=%s", url.QueryEscape(key.Value.GetValue()))
	}

	// Create request body with operation name (using sjson to avoid map marshaling)
	jsonBody, err := providerUtils.SetJSONField([]byte(`{}`), "operationName", taskID)
	if err != nil {
		return nil, providerUtils.NewBifrostOperationError("failed to marshal request", err)
	}

	// Create HTTP request
	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)

	req.Header.SetMethod(http.MethodPost)
	req.Header.SetContentType("application/json")
	providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)

	// If auth query is set, add it to the URL
	// Otherwise, get the oauth2 token and set the Authorization header
	if authQuery != "" {
		completeURL = fmt.Sprintf("%s?%s", completeURL, authQuery)
	} else {
		tokenSource, err := provider.getAuthTokenSource(key)
		if err != nil {
			return nil, providerUtils.NewBifrostOperationError("error creating auth token source", err)
		}
		token, err := tokenSource.Token()
		if err != nil {
			return nil, providerUtils.NewBifrostOperationError("error getting token", err)
		}
		req.Header.Set("Authorization", "Bearer "+token.AccessToken)
	}

	req.SetRequestURI(completeURL)
	req.SetBody(jsonBody)

	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, providerUtils.EnrichError(ctx, bifrostErr, jsonBody, nil, sendBackRawRequest, sendBackRawResponse, latency)
	}
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, providerUtils.ExtractProviderResponseHeaders(resp))

	// Handle error response
	if resp.StatusCode() != fasthttp.StatusOK {
		if resp.StatusCode() == fasthttp.StatusUnauthorized || resp.StatusCode() == fasthttp.StatusForbidden {
			provider.removeVertexClient(key)
		}
		return nil, providerUtils.EnrichError(ctx, parseVertexError(resp), jsonBody, nil, sendBackRawRequest, sendBackRawResponse, latency)
	}

	// Parse response
	var operation gemini.GenerateVideosOperation
	_, rawResponse, bifrostErr := providerUtils.HandleProviderResponse(resp.Body(), &operation, jsonBody, sendBackRawRequest, sendBackRawResponse)
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	bifrostResp, bifrostErr := gemini.ToBifrostVideoGenerationResponse(&operation, "")
	if bifrostErr != nil {
		return nil, bifrostErr
	}
	bifrostResp.ID = providerUtils.AddVideoIDProviderSuffix(bifrostResp.ID, provider.GetProviderKey())
	bifrostResp.ExtraFields.Latency = latency.Milliseconds()
	bifrostResp.ExtraFields.ProviderResponseHeaders = providerUtils.ExtractProviderResponseHeaders(resp)

	if sendBackRawResponse {
		bifrostResp.ExtraFields.RawResponse = rawResponse
	}

	return bifrostResp, nil
}

// VideoDownload downloads the generated video content.
// First retrieves the video status to get the URL, then downloads the content.
// Handles both regular URLs and data URLs (base64-encoded videos).
func (provider *VertexProvider) VideoDownload(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostVideoDownloadRequest) (*schemas.BifrostVideoDownloadResponse, *schemas.BifrostError) {
	if request == nil || request.ID == "" {
		return nil, providerUtils.NewBifrostOperationError("video_id is required", nil)
	}
	// Retrieve operation first to get the video URL
	bifrostVideoRetrieveRequest := &schemas.BifrostVideoRetrieveRequest{
		Provider: request.Provider,
		ID:       request.ID,
	}
	videoResp, bifrostErr := provider.VideoRetrieve(ctx, key, bifrostVideoRetrieveRequest)
	if bifrostErr != nil {
		return nil, bifrostErr
	}
	if videoResp.Status != schemas.VideoStatusCompleted {
		return nil, providerUtils.NewBifrostOperationError(
			fmt.Sprintf("video not ready, current status: %s", videoResp.Status),
			nil)
	}
	if len(videoResp.Videos) == 0 {
		return nil, providerUtils.NewBifrostOperationError("video URL not available", nil)
	}
	var content []byte
	var latency time.Duration
	var providerResponseHeaders map[string]string
	contentType := "video/mp4"
	// Check if it's a data URL (base64-encoded video)
	if videoResp.Videos[0].Type == schemas.VideoOutputTypeBase64 && videoResp.Videos[0].Base64Data != nil {
		// Decode base64 content
		startTime := time.Now()
		decoded, err := base64.StdEncoding.DecodeString(*videoResp.Videos[0].Base64Data)
		if err != nil {
			return nil, providerUtils.NewBifrostOperationError("failed to decode base64 video data", err)
		}
		content = decoded
		contentType = videoResp.Videos[0].ContentType
		latency = time.Since(startTime)
	} else if videoResp.Videos[0].Type == schemas.VideoOutputTypeURL && videoResp.Videos[0].URL != nil {
		// Regular URL - fetch from HTTP endpoint
		req := fasthttp.AcquireRequest()
		resp := fasthttp.AcquireResponse()
		defer fasthttp.ReleaseRequest(req)
		defer fasthttp.ReleaseResponse(resp)
		providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)
		req.SetRequestURI(*videoResp.Videos[0].URL)
		req.Header.SetMethod(http.MethodGet)
		// Add authentication for Vertex video downloads
		authQuery := ""
		if key.Value.GetValue() != "" {
			authQuery = fmt.Sprintf("key=%s", url.QueryEscape(key.Value.GetValue()))
		}
		if authQuery != "" {
			uri := *videoResp.Videos[0].URL
			if strings.Contains(uri, "?") {
				uri += "&" + authQuery
			} else {
				uri += "?" + authQuery
			}
			req.SetRequestURI(uri)
		} else {
			tokenSource, err := provider.getAuthTokenSource(key)
			if err != nil {
				return nil, providerUtils.NewBifrostOperationError("error creating auth token source", err)
			}
			token, err := tokenSource.Token()
			if err != nil {
				return nil, providerUtils.NewBifrostOperationError("error getting token", err)
			}
			req.Header.Set("Authorization", "Bearer "+token.AccessToken)
		}
		var bifrostErr *schemas.BifrostError
		var wait func()
		latency, bifrostErr, wait = providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
		defer wait()
		if bifrostErr != nil {
			return nil, bifrostErr
		}
		ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, providerUtils.ExtractProviderResponseHeaders(resp))
		if resp.StatusCode() != fasthttp.StatusOK {
			return nil, providerUtils.SetErrorLatency(providerUtils.NewBifrostOperationError(
				fmt.Sprintf("failed to download video: HTTP %d", resp.StatusCode()),
				nil), latency)
		}
		body, err := providerUtils.CheckAndDecodeBody(resp)
		if err != nil {
			return nil, providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseDecode, err)
		}
		contentType = string(resp.Header.ContentType())
		content = append([]byte(nil), body...)
		providerResponseHeaders = providerUtils.ExtractProviderResponseHeaders(resp)
	} else {
		return nil, providerUtils.NewBifrostOperationError("invalid video output type", nil)
	}

	bifrostResp := &schemas.BifrostVideoDownloadResponse{
		VideoID:     request.ID,
		Content:     content,
		ContentType: contentType,
	}

	bifrostResp.ExtraFields.Latency = latency.Milliseconds()
	bifrostResp.ExtraFields.ProviderResponseHeaders = providerResponseHeaders

	return bifrostResp, nil
}

// VideoDelete is not supported by the Vertex provider.
func (provider *VertexProvider) VideoDelete(_ *schemas.BifrostContext, _ schemas.Key, _ *schemas.BifrostVideoDeleteRequest) (*schemas.BifrostVideoDeleteResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.VideoDeleteRequest, provider.GetProviderKey())
}

// VideoList is not supported by the Vertex provider.
func (provider *VertexProvider) VideoList(_ *schemas.BifrostContext, _ schemas.Key, _ *schemas.BifrostVideoListRequest) (*schemas.BifrostVideoListResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.VideoListRequest, provider.GetProviderKey())
}

// VideoEdit is not supported by the Vertex provider.
func (provider *VertexProvider) VideoEdit(_ *schemas.BifrostContext, _ schemas.Key, _ *schemas.BifrostVideoEditRequest) (*schemas.BifrostVideoEditResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.VideoEditRequest, provider.GetProviderKey())
}

// VideoRemix is not supported by the Vertex provider.
func (provider *VertexProvider) VideoRemix(_ *schemas.BifrostContext, _ schemas.Key, _ *schemas.BifrostVideoRemixRequest) (*schemas.BifrostVideoGenerationResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.VideoRemixRequest, provider.GetProviderKey())
}

// stripVertexGeminiUnsupportedFields removes fields that are not supported by Vertex AI's Gemini API.
// Specifically, it removes the "id" field from function_call and function_response objects in contents.
func stripVertexGeminiUnsupportedFields(requestBody *gemini.GeminiGenerationRequest) {
	// Strip service tier — Vertex uses HTTP headers for this, not the request body.
	requestBody.ServiceTier = ""
	for _, content := range requestBody.Contents {
		for _, part := range content.Parts {
			if part == nil {
				continue
			}
			// Remove id from function_call
			if part.FunctionCall != nil {
				part.FunctionCall.ID = ""
			}
			// Remove id from function_response
			if part.FunctionResponse != nil {
				part.FunctionResponse.ID = ""
			}
		}
	}
}

// applyVertexSessionRouting sends prompt_cache_key as session_id when the Vertex key enables session routing.
func applyVertexSessionRouting(ctx *schemas.BifrostContext, key schemas.Key, model string, promptCacheKey *string, reqBody *gemini.GeminiGenerationRequest) {
	if key.VertexKeyConfig == nil || !key.VertexKeyConfig.UseSessionRouting || promptCacheKey == nil || *promptCacheKey == "" || !schemas.IsGeminiModelFamily(ctx, model) {
		return
	}
	// A session ID the caller passes through as an extra param wins; sending both spellings would conflict.
	if ctx.Value(schemas.BifrostContextKeyPassthroughExtraParams) == true {
		if _, ok := reqBody.ExtraParams["session_id"]; ok {
			return
		}
		if _, ok := reqBody.ExtraParams["sessionId"]; ok {
			return
		}
	}
	reqBody.SessionID = &gemini.GeminiSessionID{Value: *promptCacheKey}
}

func stripVertexGeminiUnsupportedFieldsRaw(jsonBody []byte) []byte {
	if len(jsonBody) == 0 {
		return jsonBody
	}

	contents := gjson.GetBytes(jsonBody, "contents")
	if !contents.IsArray() {
		return jsonBody
	}

	out := jsonBody
	contentIndex := 0
	contents.ForEach(func(_, content gjson.Result) bool {
		parts := content.Get("parts")
		if !parts.IsArray() {
			contentIndex++
			return true
		}
		partIndex := 0
		parts.ForEach(func(_, part gjson.Result) bool {
			if part.Get("functionCall.id").Exists() {
				if updated, err := providerUtils.DeleteJSONField(out, fmt.Sprintf("contents.%d.parts.%d.functionCall.id", contentIndex, partIndex)); err == nil {
					out = updated
				}
			}
			if part.Get("functionResponse.id").Exists() {
				if updated, err := providerUtils.DeleteJSONField(out, fmt.Sprintf("contents.%d.parts.%d.functionResponse.id", contentIndex, partIndex)); err == nil {
					out = updated
				}
			}
			partIndex++
			return true
		})
		contentIndex++
		return true
	})

	// Strip top-level serviceTier — Vertex uses HTTP headers for this, not the request body.
	if providerUtils.JSONFieldExists(out, "serviceTier") {
		if updated, err := providerUtils.DeleteJSONField(out, "serviceTier"); err == nil {
			out = updated
		}
	}

	return out
}

// BatchCreate creates a Vertex AI batch prediction job.
//
// Input modes (mutually exclusive, mirroring the Gemini provider):
//   - InputFileID: a gs:// URI of an existing Vertex-format JSONL file.
//   - Requests: inline items converted to JSONL and uploaded to GCS via FileUpload.
//
// The output destination is taken from the typed output_folder.url (a gs:// prefix).
func (provider *VertexProvider) BatchCreate(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostBatchCreateRequest) (*schemas.BifrostBatchCreateResponse, *schemas.BifrostError) {
	baseURL, cfgErr := vertexBatchJobsBaseURL(key)
	if cfgErr != nil {
		return nil, cfgErr
	}

	rawBody, hasRawBody := providerUtils.CheckAndGetRawRequestBody(ctx, request)
	hasRawBody = hasRawBody && len(rawBody) > 0
	// replacedInput is set when extra_params point an inline batch at another manifest. That
	// manifest is checked before the upload would have happened, and nothing is uploaded.
	replacedInput := false

	inputFileID := request.InputFileID
	jobName := ""
	outputURI := ""
	if !hasRawBody {
		if request.Model == nil || *request.Model == "" {
			return nil, providerUtils.NewBifrostOperationError("model is required for Vertex batch API", nil)
		}
		hasFileInput := request.InputFileID != ""
		hasInlineRequests := len(request.Requests) > 0
		if hasFileInput && hasInlineRequests {
			return nil, providerUtils.NewBifrostOperationError("cannot specify both input_file_id and requests", nil)
		}
		if !hasFileInput && !hasInlineRequests {
			return nil, providerUtils.NewBifrostOperationError("either input_file_id (gs:// JSONL URI) or requests is required for Vertex batch API", nil)
		}

		// Output destination is the typed output_folder.url (a gs:// prefix). Vertex writes
		// results into its own subdirectory under this prefix.
		if request.OutputFolder != nil {
			outputURI = strings.TrimSpace(request.OutputFolder.URL)
		}
		if outputURI == "" {
			return nil, providerUtils.NewBifrostOperationError("output_folder.url (gs:// prefix) is required for Vertex batch API", nil)
		}

		// The job's input and output locations follow the key's bucket list. They are checked on
		// the job body that is sent, below, because extra_params can replace the typed values.

		jobName = fmt.Sprintf("bifrost-batch-%d", time.Now().Unix())
		if request.DisplayName != nil && *request.DisplayName != "" {
			jobName = *request.DisplayName
		} else if request.Metadata != nil {
			// Back-compat: OpenAI-compatible clients may pass the job name via metadata.
			if name, ok := request.Metadata["job_name"]; ok && name != "" {
				jobName = name
			}
		}

		// Inline mode: convert to JSONL and upload next to the output location (Bedrock pattern).
		if inputFileID == "" {
			jsonlData, err := vertexConvertRequestsToJSONL(ctx, request.Requests, *request.Model)
			if err != nil {
				return nil, providerUtils.NewBifrostOperationError("failed to convert requests to Vertex JSONL", err)
			}
			outBucket, outKey, parseErr := parseGCSURI(outputURI)
			if parseErr != nil {
				return nil, providerUtils.NewBifrostOperationError(parseErr.Error(), nil)
			}
			inputPrefix := vertexBatchInputPrefix(key, outBucket, outKey)
			inputFilename := jobName + "-input.jsonl"
			plannedInputURI := "gs://" + outBucket + "/" + gcsObjectKey(inputPrefix, inputFilename)
			// Nothing is written to Cloud Storage for a job that would be refused: the job body,
			// built the way it is sent (extra_params included) with the input's planned location,
			// and every generated input line are checked before the upload.
			if keyListsGCSBuckets(key) || refusesCallerGCS(ctx, key) {
				plannedBody, bodyErr := providerUtils.CheckContextAndGetRequestBody(
					ctx,
					request,
					func() (*VertexBatchCreateRequest, error) {
						return ToVertexBatchCreateRequest(ctx, request, jobName, plannedInputURI, outputURI), nil
					},
				)
				if bodyErr != nil {
					return nil, bodyErr
				}
				if bucketErr := callerBatchJobLocationsRefusal(ctx, key, plannedBody); bucketErr != nil {
					return nil, bucketErr
				}
				if inputs, _ := vertexBatchJobGCSLocations(plannedBody); !slices.Contains(inputs, plannedInputURI) {
					// extra_params replaced the generated input, so the job reads the manifest it
					// names. That manifest is checked now, and the generated input, which the job
					// would never read, is not written.
					if refusal := provider.vertexBatchManifestsRefusal(ctx, key, plannedBody, ""); refusal != nil {
						return nil, refusal
					}
					replacedInput = true
				} else if refusal := vertexBatchInputLinesRefusal(ctx, key, jsonlData); refusal != nil {
					return nil, refusal
				}
			}
			if replacedInput {
				// The body is built with the planned URI, which extra_params replace.
				inputFileID = plannedInputURI
			} else {
				uploadResp, uploadErr := provider.FileUpload(ctx, key, &schemas.BifrostFileUploadRequest{
					Provider:    schemas.Vertex,
					File:        jsonlData,
					Filename:    inputFilename,
					Purpose:     schemas.FilePurposeBatch,
					ContentType: new("application/jsonl"),
					StorageConfig: &schemas.FileStorageConfig{
						GCS: &schemas.GCSStorageConfig{Bucket: outBucket, Prefix: inputPrefix},
					},
				})
				if uploadErr != nil {
					return nil, uploadErr
				}
				inputFileID = uploadResp.ID
			}
		}
	}

	jsonData, bodyErr := providerUtils.CheckContextAndGetRequestBody(
		ctx,
		request,
		func() (*VertexBatchCreateRequest, error) {
			return ToVertexBatchCreateRequest(ctx, request, jobName, inputFileID, outputURI), nil
		},
	)
	if bodyErr != nil {
		return nil, bodyErr
	}

	if bucketErr := callerBatchJobLocationsRefusal(ctx, key, jsonData); bucketErr != nil {
		return nil, bucketErr
	}
	// The input Bifrost generated for an inline batch was checked line by line before upload.
	generatedInput := ""
	if !hasRawBody && request.InputFileID == "" {
		generatedInput = inputFileID
	}
	// A replacement manifest was already checked, on this same body, before the upload step.
	if !replacedInput {
		if refusal := provider.vertexBatchManifestsRefusal(ctx, key, jsonData, generatedInput); refusal != nil {
			return nil, refusal
		}
	}

	authHeader, authErr := provider.gcsGetAuthHeader(key)
	if authErr != nil {
		return nil, providerUtils.NewBifrostOperationError(authErr.Error(), nil)
	}

	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)

	req.SetRequestURI(baseURL + "/batchPredictionJobs")
	req.Header.SetMethod(http.MethodPost)
	req.Header.SetContentType("application/json")
	providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)
	req.Header.Set("Authorization", authHeader)
	req.SetBody(jsonData)

	sendBackRawRequest := providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest)
	sendBackRawResponse := providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse)

	startTime := time.Now()
	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, providerUtils.EnrichError(ctx, bifrostErr, jsonData, nil, provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
	}

	if resp.StatusCode() != fasthttp.StatusOK {
		if resp.StatusCode() == fasthttp.StatusUnauthorized || resp.StatusCode() == fasthttp.StatusForbidden {
			provider.removeVertexClient(key)
		}
		return nil, providerUtils.EnrichError(ctx, parseVertexJobAPIError(resp, "batch create"), jsonData, resp.Body(), provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
	}

	var created VertexBatchPredictionJob
	rawRequest, rawResponse, parseErr := providerUtils.HandleProviderResponse(resp.Body(), &created, jsonData, sendBackRawRequest, sendBackRawResponse)
	if parseErr != nil {
		return nil, providerUtils.EnrichError(ctx, parseErr, jsonData, resp.Body(), provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
	}

	// In raw-passthrough mode inputFileID may be empty (e.g. BigQuery or multi-URI inputs the
	// typed path never sees); fall back to the GCS source the created job echoes back.
	if inputFileID == "" && created.InputConfig.GcsSource != nil && len(created.InputConfig.GcsSource.Uris) > 0 {
		inputFileID = created.InputConfig.GcsSource.Uris[0]
	}

	result := &schemas.BifrostBatchCreateResponse{
		ID:          created.Name,
		Object:      "batch",
		InputFileID: inputFileID,
		Status:      vertexJobStateToBatchStatus(created.State),
		CreatedAt:   gcsParseTime(created.CreateTime),
		Metadata:    request.Metadata,
		ExtraFields: schemas.BifrostResponseExtraFields{
			Latency: time.Since(startTime).Milliseconds(),
		},
	}
	if created.DisplayName != "" {
		result.DisplayName = schemas.Ptr(created.DisplayName)
	}
	if sendBackRawRequest {
		result.ExtraFields.RawRequest = rawRequest
	}
	if sendBackRawResponse {
		result.ExtraFields.RawResponse = rawResponse
	}
	return result, nil
}

// BatchList lists Vertex AI batch prediction jobs across all keys, paginating one key
// at a time. Each Vertex key carries its own project/region, and batch jobs are scoped to
// that project/region, so the serial helper walks every key (exhausting all of its pages
// before advancing) to avoid hiding jobs created under any key but the first.
func (provider *VertexProvider) BatchList(ctx *schemas.BifrostContext, keys []schemas.Key, request *schemas.BifrostBatchListRequest) (*schemas.BifrostBatchListResponse, *schemas.BifrostError) {
	if len(keys) == 0 {
		return nil, providerUtils.NewBifrostOperationError("no keys provided for Vertex BatchList", nil)
	}

	// The OpenAI-compatible /v1/batches route feeds the cursor back via After.
	helper, err := providerUtils.NewSerialListHelper(keys, request.After, provider.logger, true)
	if err != nil {
		return nil, providerUtils.NewBifrostOperationError("invalid pagination cursor", err)
	}

	key, nativeCursor, ok := helper.GetCurrentKey()
	if !ok {
		// All keys exhausted.
		return &schemas.BifrostBatchListResponse{
			Object: "list",
			Data:   []schemas.BifrostBatchRetrieveResponse{},
		}, nil
	}

	// Query the current key with its native Vertex page token.
	modifiedRequest := *request
	if nativeCursor != "" {
		modifiedRequest.PageToken = &nativeCursor
	} else {
		modifiedRequest.PageToken = nil
	}

	resp, latency, bifrostErr := provider.batchListByKey(ctx, key, &modifiedRequest)
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	nativeNextCursor := ""
	if resp.NextCursor != nil {
		nativeNextCursor = *resp.NextCursor
	}
	nextCursor, hasMore := helper.BuildNextCursor(resp.HasMore, nativeNextCursor)

	resp.HasMore = hasMore
	if nextCursor != "" {
		resp.NextCursor = &nextCursor
	} else {
		resp.NextCursor = nil
	}
	resp.ExtraFields.Latency = latency.Milliseconds()
	return resp, nil
}

// batchListByKey lists batch prediction jobs for a single Vertex key/project/region.
// The native Vertex page token (if any) is taken from request.PageToken; the returned
// NextCursor carries Vertex's nextPageToken verbatim for the caller to re-encode.
func (provider *VertexProvider) batchListByKey(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostBatchListRequest) (*schemas.BifrostBatchListResponse, time.Duration, *schemas.BifrostError) {
	baseURL, cfgErr := vertexBatchJobsBaseURL(key)
	if cfgErr != nil {
		return nil, 0, cfgErr
	}

	params := url.Values{}
	pageSize := request.PageSize
	if pageSize <= 0 {
		pageSize = request.Limit
	}
	if pageSize <= 0 {
		pageSize = 20
	}
	params.Set("pageSize", fmt.Sprintf("%d", pageSize))
	if request.PageToken != nil && *request.PageToken != "" {
		params.Set("pageToken", *request.PageToken)
	}

	authHeader, authErr := provider.gcsGetAuthHeader(key)
	if authErr != nil {
		return nil, 0, providerUtils.NewBifrostOperationError(authErr.Error(), nil)
	}

	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)

	req.SetRequestURI(baseURL + "/batchPredictionJobs?" + params.Encode())
	req.Header.SetMethod(http.MethodGet)
	providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)
	req.Header.Set("Authorization", authHeader)

	sendBackRawResponse := providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse)

	startTime := time.Now()
	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, 0, providerUtils.EnrichError(ctx, bifrostErr, nil, nil, provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
	}

	if resp.StatusCode() != fasthttp.StatusOK {
		if resp.StatusCode() == fasthttp.StatusUnauthorized || resp.StatusCode() == fasthttp.StatusForbidden {
			provider.removeVertexClient(key)
		}
		return nil, 0, providerUtils.EnrichError(ctx, parseVertexJobAPIError(resp, "batch list"), nil, resp.Body(), provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
	}

	// GET request: no request body, so raw request capture is skipped by HandleProviderResponse.
	var listResp VertexBatchJobListResponse
	_, rawResponse, parseErr := providerUtils.HandleProviderResponse(resp.Body(), &listResp, nil, false, sendBackRawResponse)
	if parseErr != nil {
		return nil, 0, providerUtils.EnrichError(ctx, parseErr, nil, resp.Body(), provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
	}

	data := make([]schemas.BifrostBatchRetrieveResponse, 0, len(listResp.BatchPredictionJobs))
	for i := range listResp.BatchPredictionJobs {
		data = append(data, vertexBatchJobToBifrost(&listResp.BatchPredictionJobs[i]))
	}

	var nextCursor *string
	if listResp.NextPageToken != "" {
		nextCursor = &listResp.NextPageToken
	}

	result := &schemas.BifrostBatchListResponse{
		Object:     "list",
		Data:       data,
		HasMore:    listResp.NextPageToken != "",
		NextCursor: nextCursor,
	}
	if sendBackRawResponse {
		result.ExtraFields.RawResponse = rawResponse
	}
	return result, time.Since(startTime), nil
}

// BatchRetrieve fetches a Vertex AI batch prediction job by ID (bare or full resource name).
func (provider *VertexProvider) BatchRetrieve(ctx *schemas.BifrostContext, keys []schemas.Key, request *schemas.BifrostBatchRetrieveRequest) (*schemas.BifrostBatchRetrieveResponse, *schemas.BifrostError) {
	if len(keys) == 0 {
		return nil, providerUtils.NewBifrostOperationError("no keys provided for Vertex BatchRetrieve", nil)
	}

	// A job ID is scoped to the project/region of the key that created it, so try each key
	// until one resolves the job; return the last error only if all keys fail.
	var lastErr *schemas.BifrostError
	for _, key := range keys {
		startTime := time.Now()
		job, rawResponse, bifrostErr := provider.vertexGetBatchJob(ctx, key, request.BatchID)
		if bifrostErr != nil {
			lastErr = bifrostErr
			continue
		}

		result := vertexBatchJobToBifrost(job)
		result.ExtraFields = schemas.BifrostResponseExtraFields{
			Latency: time.Since(startTime).Milliseconds(),
		}
		if providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse) {
			result.ExtraFields.RawResponse = rawResponse
		}
		return &result, nil
	}

	return nil, lastErr
}

// vertexGetBatchJob fetches a BatchPredictionJob resource. The returned rawResponse is
// the raw response payload when raw-response capture is enabled (nil otherwise); it is a
// GET, so there is no raw request to capture.
func (provider *VertexProvider) vertexGetBatchJob(ctx *schemas.BifrostContext, key schemas.Key, batchID string) (*VertexBatchPredictionJob, interface{}, *schemas.BifrostError) {
	jobURL, cfgErr := vertexBatchJobURL(key, batchID)
	if cfgErr != nil {
		return nil, nil, cfgErr
	}

	authHeader, authErr := provider.gcsGetAuthHeader(key)
	if authErr != nil {
		return nil, nil, providerUtils.NewBifrostOperationError(authErr.Error(), nil)
	}

	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)

	req.SetRequestURI(jobURL)
	req.Header.SetMethod(http.MethodGet)
	providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)
	req.Header.Set("Authorization", authHeader)

	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, nil, providerUtils.EnrichError(ctx, bifrostErr, nil, nil, provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
	}

	if resp.StatusCode() != fasthttp.StatusOK {
		if resp.StatusCode() == fasthttp.StatusUnauthorized || resp.StatusCode() == fasthttp.StatusForbidden {
			provider.removeVertexClient(key)
		}
		return nil, nil, providerUtils.EnrichError(ctx, parseVertexJobAPIError(resp, "batch retrieve"), nil, resp.Body(), provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
	}

	var job VertexBatchPredictionJob
	_, rawResponse, parseErr := providerUtils.HandleProviderResponse(resp.Body(), &job, nil, false, providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse))
	if parseErr != nil {
		return nil, nil, providerUtils.EnrichError(ctx, parseErr, nil, resp.Body(), provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
	}
	return &job, rawResponse, nil
}

// BatchCancel cancels a running Vertex AI batch prediction job.
func (provider *VertexProvider) BatchCancel(ctx *schemas.BifrostContext, keys []schemas.Key, request *schemas.BifrostBatchCancelRequest) (*schemas.BifrostBatchCancelResponse, *schemas.BifrostError) {
	if len(keys) == 0 {
		return nil, providerUtils.NewBifrostOperationError("no keys provided for Vertex BatchCancel", nil)
	}

	// A job ID is scoped to the project/region of the key that created it, so try each key
	// until the cancel succeeds; return the last error only if all keys fail.
	var lastErr *schemas.BifrostError
	for _, key := range keys {
		resp, bifrostErr := provider.batchCancelByKey(ctx, key, request)
		if bifrostErr == nil {
			return resp, nil
		}
		lastErr = bifrostErr
	}
	return nil, lastErr
}

// batchCancelByKey cancels a batch prediction job using a single Vertex key.
func (provider *VertexProvider) batchCancelByKey(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostBatchCancelRequest) (*schemas.BifrostBatchCancelResponse, *schemas.BifrostError) {
	jobURL, cfgErr := vertexBatchJobURL(key, request.BatchID)
	if cfgErr != nil {
		return nil, cfgErr
	}

	authHeader, authErr := provider.gcsGetAuthHeader(key)
	if authErr != nil {
		return nil, providerUtils.NewBifrostOperationError(authErr.Error(), nil)
	}

	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)

	req.SetRequestURI(jobURL + ":cancel")
	req.Header.SetMethod(http.MethodPost)
	req.Header.SetContentType("application/json")
	providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)
	req.Header.Set("Authorization", authHeader)

	startTime := time.Now()
	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, providerUtils.EnrichError(ctx, bifrostErr, nil, nil, provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
	}

	if resp.StatusCode() != fasthttp.StatusOK {
		if resp.StatusCode() == fasthttp.StatusUnauthorized || resp.StatusCode() == fasthttp.StatusForbidden {
			provider.removeVertexClient(key)
		}
		return nil, providerUtils.EnrichError(ctx, parseVertexJobAPIError(resp, "batch cancel"), nil, resp.Body(), provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
	}

	return &schemas.BifrostBatchCancelResponse{
		// Echo the caller's id so it stays stable across create/retrieve/cancel.
		ID:           request.BatchID,
		Object:       "batch",
		Status:       schemas.BatchStatusCancelling,
		CancellingAt: schemas.Ptr(startTime.Unix()),
		ExtraFields: schemas.BifrostResponseExtraFields{
			Latency: time.Since(startTime).Milliseconds(),
		},
	}, nil
}

// BatchDelete deletes a finished Vertex AI batch prediction job.
func (provider *VertexProvider) BatchDelete(ctx *schemas.BifrostContext, keys []schemas.Key, request *schemas.BifrostBatchDeleteRequest) (*schemas.BifrostBatchDeleteResponse, *schemas.BifrostError) {
	if len(keys) == 0 {
		return nil, providerUtils.NewBifrostOperationError("no keys provided for Vertex BatchDelete", nil)
	}

	// A job ID is scoped to the project/region of the key that created it, so try each key
	// until the delete succeeds; return the last error only if all keys fail.
	var lastErr *schemas.BifrostError
	for _, key := range keys {
		resp, bifrostErr := provider.batchDeleteByKey(ctx, key, request)
		if bifrostErr == nil {
			return resp, nil
		}
		lastErr = bifrostErr
	}
	return nil, lastErr
}

// batchDeleteByKey deletes a batch prediction job using a single Vertex key.
func (provider *VertexProvider) batchDeleteByKey(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostBatchDeleteRequest) (*schemas.BifrostBatchDeleteResponse, *schemas.BifrostError) {
	jobURL, cfgErr := vertexBatchJobURL(key, request.BatchID)
	if cfgErr != nil {
		return nil, cfgErr
	}

	authHeader, authErr := provider.gcsGetAuthHeader(key)
	if authErr != nil {
		return nil, providerUtils.NewBifrostOperationError(authErr.Error(), nil)
	}

	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)

	req.SetRequestURI(jobURL)
	req.Header.SetMethod(http.MethodDelete)
	providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)
	req.Header.Set("Authorization", authHeader)

	startTime := time.Now()
	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, providerUtils.EnrichError(ctx, bifrostErr, nil, nil, provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
	}

	if resp.StatusCode() != fasthttp.StatusOK {
		if resp.StatusCode() == fasthttp.StatusUnauthorized || resp.StatusCode() == fasthttp.StatusForbidden {
			provider.removeVertexClient(key)
		}
		return nil, providerUtils.EnrichError(ctx, parseVertexJobAPIError(resp, "batch delete"), nil, resp.Body(), provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
	}

	return &schemas.BifrostBatchDeleteResponse{
		// Echo the caller's id so it stays stable across create/retrieve/delete.
		ID:     request.BatchID,
		Object: "batch",
		Status: schemas.BatchStatusDeleted,
		ExtraFields: schemas.BifrostResponseExtraFields{
			Latency: time.Since(startTime).Milliseconds(),
		},
	}, nil
}

// BatchResults reads the predictions-*.jsonl files a finished job wrote to its GCS
// output directory and maps each line to a Bifrost batch result item. The custom_id
// is recovered from the echoed request labels.
func (provider *VertexProvider) BatchResults(ctx *schemas.BifrostContext, keys []schemas.Key, request *schemas.BifrostBatchResultsRequest) (*schemas.BifrostBatchResultsResponse, *schemas.BifrostError) {
	if len(keys) == 0 {
		return nil, providerUtils.NewBifrostOperationError("no keys provided for Vertex BatchResults", nil)
	}

	// A job ID is scoped to the project/region of the key that created it, so try each key
	// until one resolves the job and reads its results. When no key succeeds, the error from the
	// furthest stage wins: a key that may read the output but failed to says the most, then a
	// key that found the job but may not read its output, then the last key that could not find
	// the job at all. Within a stage the first key's error is kept.
	var lastErr, refusal, readErr *schemas.BifrostError
	for _, key := range keys {
		resp, bifrostErr, stage := provider.batchResultsByKey(ctx, key, request)
		if bifrostErr == nil {
			return resp, nil
		}
		switch stage {
		case vertexBatchResultsReadFailed:
			if readErr == nil {
				readErr = bifrostErr
			}
		case vertexBatchResultsOutsideBucketList:
			if refusal == nil {
				refusal = bifrostErr
			}
		}
		lastErr = bifrostErr
	}
	if readErr != nil {
		return nil, readErr
	}
	if refusal != nil {
		return nil, refusal
	}
	return nil, lastErr
}

// vertexBatchResultsStage is how far batchResultsByKey got with one key before it failed.
type vertexBatchResultsStage int

const (
	// vertexBatchResultsLookupFailed: the key did not find the job or its output location.
	vertexBatchResultsLookupFailed vertexBatchResultsStage = iota
	// vertexBatchResultsOutsideBucketList: the key found the job, but its bucket list does not
	// cover the output.
	vertexBatchResultsOutsideBucketList
	// vertexBatchResultsReadFailed: the key may read the output, but reading it failed.
	vertexBatchResultsReadFailed
)

// batchResultsByKey reads a finished job's GCS output using a single Vertex key. The last
// value reports how far the key got when it fails.
func (provider *VertexProvider) batchResultsByKey(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostBatchResultsRequest) (*schemas.BifrostBatchResultsResponse, *schemas.BifrostError, vertexBatchResultsStage) {
	startTime := time.Now()
	job, _, bifrostErr := provider.vertexGetBatchJob(ctx, key, request.BatchID)
	if bifrostErr != nil {
		return nil, bifrostErr, vertexBatchResultsLookupFailed
	}
	if job.OutputInfo == nil || job.OutputInfo.GcsOutputDirectory == "" {
		return nil, providerUtils.NewBifrostOperationError(fmt.Sprintf("batch output is not available yet (job state: %s)", job.State), nil), vertexBatchResultsLookupFailed
	}

	bucket, dirKey, parseErr := parseGCSURI(job.OutputInfo.GcsOutputDirectory)
	if parseErr != nil {
		return nil, providerUtils.NewBifrostOperationError(parseErr.Error(), nil), vertexBatchResultsLookupFailed
	}
	// The results are read with the key's credentials, so the job's output follows the key's
	// bucket list like any other read. This covers a job created before the list was set, or
	// outside Bifrost.
	if _, bucketErr := callerKeysAllowingGCSFolderURI(ctx, []schemas.Key{key}, job.OutputInfo.GcsOutputDirectory); bucketErr != nil {
		return nil, bucketErr, vertexBatchResultsOutsideBucketList
	}

	authHeader, authErr := provider.gcsGetAuthHeader(key)
	if authErr != nil {
		return nil, providerUtils.NewBifrostOperationError(authErr.Error(), nil), vertexBatchResultsReadFailed
	}

	// The listing is asked for under the directory the job reports, as written: an object name
	// may begin with a slash, and trimming trailing separators would widen uploads// to uploads/
	// and bring in other jobs' output. Only the separator a directory needs is added.
	listPrefix := dirKey
	if listPrefix != "" && !strings.HasSuffix(listPrefix, "/") {
		listPrefix += "/"
	}
	objects, listErr := provider.gcsListAllObjects(ctx, authHeader, bucket, listPrefix)
	if listErr != nil {
		return nil, listErr, vertexBatchResultsReadFailed
	}

	results := []schemas.BatchResultItem{}
	for _, obj := range objects {
		name := obj.Name
		if idx := strings.LastIndexByte(name, '/'); idx >= 0 {
			name = name[idx+1:]
		}
		if !strings.HasPrefix(name, "predictions") {
			continue
		}
		// The folder check above covered the directory, not what a listing returns under it. Each
		// object is checked before it is read.
		if !keyAllowsGCSObject(key, bucket, obj.Name) {
			continue
		}

		content, downloadErr := provider.gcsDownloadObject(ctx, authHeader, bucket, obj.Name)
		if downloadErr != nil {
			return nil, downloadErr, vertexBatchResultsReadFailed
		}

		for _, rawLine := range bytes.Split(content, []byte("\n")) {
			if len(bytes.TrimSpace(rawLine)) == 0 {
				continue
			}
			var line VertexBatchOutputLine
			if err := sonic.Unmarshal(rawLine, &line); err != nil {
				continue // skip malformed lines rather than failing the whole result set
			}
			// Anthropic/Claude jobs echo a native top-level custom_id; Gemini jobs carry it in labels.
			customID := line.CustomID
			if customID == "" {
				customID = line.Request.Labels[vertexBatchCustomIDLabel]
			}
			item := schemas.BatchResultItem{
				CustomID: customID,
			}
			if line.Response != nil {
				item.Response = &schemas.BatchResultResponse{
					StatusCode: 200,
					Body:       vertexNormalizeBatchUsage(line.Response),
				}
			} else {
				item.Error = &schemas.BatchResultError{Message: line.Status}
			}
			results = append(results, item)
		}
	}

	batchResultsResp := &schemas.BifrostBatchResultsResponse{
		BatchID:  request.BatchID,
		Endpoint: schemas.BatchEndpointChatCompletions,
		Results:  results,
		ExtraFields: schemas.BifrostResponseExtraFields{
			Latency: time.Since(startTime).Milliseconds(),
		},
	}
	if providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse) {
		batchResultsResp.ExtraFields.RawResponse = results
	}
	// The stage is read only when the key fails.
	return batchResultsResp, nil, vertexBatchResultsLookupFailed
}

// vertexNormalizeBatchUsage normalizes Vertex usageMetadata into OpenAI-compatible
// usage, ensuring reasoning tokens from thoughtsTokenCount are included in completion_tokens.
func vertexNormalizeBatchUsage(body map[string]any) map[string]any {
	raw, ok := body["usageMetadata"]
	if !ok {
		return body
	}
	metaBytes, err := sonic.Marshal(raw)
	if err != nil {
		return body
	}
	var meta gemini.GenerateContentResponseUsageMetadata
	if err := sonic.Unmarshal(metaBytes, &meta); err != nil {
		return body
	}
	usage := map[string]any{
		"prompt_tokens":     meta.PromptTokenCount,
		"completion_tokens": meta.CandidatesTokenCount + meta.ThoughtsTokenCount,
		"total_tokens":      meta.TotalTokenCount,
	}
	if meta.ThoughtsTokenCount > 0 {
		usage["completion_tokens_details"] = map[string]any{
			"reasoning_tokens": meta.ThoughtsTokenCount,
		}
	}
	if meta.CachedContentTokenCount > 0 {
		usage["prompt_tokens_details"] = map[string]any{
			"cached_tokens": meta.CachedContentTokenCount,
		}
	}
	body["usage"] = usage
	return body
}

// gcsListAllObjects lists every object under a prefix, following pagination.
func (provider *VertexProvider) gcsListAllObjects(ctx *schemas.BifrostContext, authHeader, bucket, prefix string) ([]gcsObjectMetadata, *schemas.BifrostError) {
	var objects []gcsObjectMetadata
	pageToken := ""
	for {
		params := url.Values{}
		params.Set("prefix", prefix)
		params.Set("maxResults", "1000")
		if pageToken != "" {
			params.Set("pageToken", pageToken)
		}

		req := fasthttp.AcquireRequest()
		resp := fasthttp.AcquireResponse()

		req.SetRequestURI(fmt.Sprintf("%s/b/%s/o?%s", gcsStorageBase, url.PathEscape(bucket), params.Encode()))
		req.Header.SetMethod(http.MethodGet)
		providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)
		req.Header.Set("Authorization", authHeader)

		_, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
		if bifrostErr != nil {
			wait()
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)
			return nil, bifrostErr
		}

		statusCode := resp.StatusCode()
		var listResp gcsObjectListResponse
		var unmarshalErr error
		if statusCode == fasthttp.StatusOK {
			unmarshalErr = sonic.Unmarshal(resp.Body(), &listResp)
		}
		var apiErr *schemas.BifrostError
		if statusCode != fasthttp.StatusOK {
			apiErr = parseGCSAPIError(resp.Body(), statusCode, "list")
		}
		wait()
		fasthttp.ReleaseRequest(req)
		fasthttp.ReleaseResponse(resp)

		if apiErr != nil {
			return nil, apiErr
		}
		if unmarshalErr != nil {
			return nil, providerUtils.NewBifrostOperationError("failed to parse GCS list response", unmarshalErr)
		}

		objects = append(objects, listResp.Items...)
		if listResp.NextPageToken == "" {
			return objects, nil
		}
		pageToken = listResp.NextPageToken
	}
}

// gcsDownloadObject downloads the raw bytes of a GCS object.
func (provider *VertexProvider) gcsDownloadObject(ctx *schemas.BifrostContext, authHeader, bucket, objectKey string) ([]byte, *schemas.BifrostError) {
	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)

	req.SetRequestURI(fmt.Sprintf("%s/b/%s/o/%s?alt=media", gcsStorageBase, url.PathEscape(bucket), gcsEncodeObjectName(objectKey)))
	req.Header.SetMethod(http.MethodGet)
	providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)
	req.Header.Set("Authorization", authHeader)

	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	if resp.StatusCode() != fasthttp.StatusOK {
		return nil, providerUtils.SetErrorLatency(parseGCSAPIError(resp.Body(), resp.StatusCode(), "content download"), latency)
	}

	content := make([]byte, len(resp.Body()))
	copy(content, resp.Body())
	return content, nil
}

const (
	gcsStorageBase = "https://storage.googleapis.com/storage/v1"
	gcsUploadBase  = "https://storage.googleapis.com/upload/storage/v1"
)

// --- GCS helpers ---

func gcsObjectKey(prefix, filename string) string {
	key := "vertex-files/" + uuid.New().String() + "/" + filename
	if prefix != "" {
		key = strings.Trim(prefix, "/") + "/" + key
	}
	return key
}

// gcsEncodeObjectName percent-encodes a GCS object name for the URL path,
// encoding slashes as %2F (url.PathEscape preserves them).
func gcsEncodeObjectName(name string) string {
	return strings.ReplaceAll(url.PathEscape(name), "/", "%2F")
}

func parseGCSURI(uri string) (bucket, objectKey string, err error) {
	if !strings.HasPrefix(uri, "gs://") {
		return "", "", fmt.Errorf("invalid GCS URI %q: must start with gs://", uri)
	}
	rest := strings.TrimPrefix(uri, "gs://")
	idx := strings.IndexByte(rest, '/')
	if idx < 0 {
		return rest, "", nil
	}
	return rest[:idx], rest[idx+1:], nil
}

// keyAllowsGCSObject reports whether key may be used for objectKey in bucket. A key that
// lists buckets in batch_gcs_config is limited to them: the bucket must be listed, and when
// the entry carries a prefix the object key must sit inside it. A key that lists no buckets
// is not limited here, which keeps deployments that name the bucket per request working; a
// restricted caller is held to allow_any_bucket on such a key first (callerGCSKeys).
//
// The Cloud Storage request carries the key's own Google credentials, so the list is what
// ties a file or batch operation to the buckets the key was set up for.
func keyAllowsGCSObject(key schemas.Key, bucket, objectKey string) bool {
	if key.VertexKeyConfig == nil || key.VertexKeyConfig.BatchGCSConfig == nil || len(key.VertexKeyConfig.BatchGCSConfig.Buckets) == 0 {
		return true
	}
	for _, allowed := range key.VertexKeyConfig.BatchGCSConfig.Buckets {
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
		// Object names are literal, but a ".." segment can be collapsed on the way to Cloud Storage.
		if slices.Contains(strings.Split(objectKey, "/"), "..") {
			continue
		}
		return true
	}
	return false
}

// keysAllowingGCSObject returns the keys that may be used for objectKey in bucket, in their
// original order. When no key may be used the operation is refused with a 403.
func keysAllowingGCSObject(keys []schemas.Key, bucket, objectKey string) ([]schemas.Key, *schemas.BifrostError) {
	// A key with no bucket list allows every object, so with none listed the keys are
	// returned as they are: the filter costs nothing while the feature is off.
	if len(keys) > 0 && !slices.ContainsFunc(keys, keyListsGCSBuckets) {
		return keys, nil
	}
	allowed := make([]schemas.Key, 0, len(keys))
	for _, key := range keys {
		if keyAllowsGCSObject(key, bucket, objectKey) {
			allowed = append(allowed, key)
		}
	}
	if len(allowed) == 0 {
		return nil, gcsLocationNotAllowedError(bucket, objectKey)
	}
	return allowed, nil
}

// keysAllowingGCSURI is keysAllowingGCSObject for a gs:// URI. A URI that does not parse is
// left to the operation, which reports it as malformed.
func keysAllowingGCSURI(keys []schemas.Key, uri string) ([]schemas.Key, *schemas.BifrostError) {
	bucket, objectKey, parseErr := parseGCSURI(uri)
	if parseErr != nil {
		return keys, nil
	}
	return keysAllowingGCSObject(keys, bucket, objectKey)
}

// keyListsGCSBuckets reports whether key is limited to a list of buckets.
func keyListsGCSBuckets(key schemas.Key) bool {
	return key.VertexKeyConfig != nil && key.VertexKeyConfig.BatchGCSConfig != nil && len(key.VertexKeyConfig.BatchGCSConfig.Buckets) > 0
}

// keyAllowsAnyGCSLocation reports whether key accepts every Cloud Storage location for a restricted
// caller: it lists no buckets and sets allow_any_bucket. Nothing a request names needs inspecting then.
func keyAllowsAnyGCSLocation(key schemas.Key) bool {
	cfg := key.VertexKeyConfig
	return cfg != nil && cfg.BatchGCSConfig != nil && len(cfg.BatchGCSConfig.Buckets) == 0 && cfg.BatchGCSConfig.AllowAnyBucket
}

// keyAllowsNoCallerGCS reports whether key allows a restricted caller no Cloud Storage location: it
// lists no buckets and does not set allow_any_bucket.
func keyAllowsNoCallerGCS(key schemas.Key) bool {
	return !keyListsGCSBuckets(key) && !keyAllowsAnyGCSLocation(key)
}

// refusesCallerGCS reports whether key refuses every Cloud Storage location the request's caller
// names: the caller is restricted (schemas.RestrictsCallerStorageLocations, a virtual-key caller) and
// key lists no buckets without allow_any_bucket. A key that lists buckets keeps its list for every
// caller, and allow_any_bucket never widens it. A caller that is not restricted may name any bucket on
// a key with no list. Cost: one context read for a key that lists no buckets, no allocation.
func refusesCallerGCS(ctx *schemas.BifrostContext, key schemas.Key) bool {
	return keyAllowsNoCallerGCS(key) && schemas.RestrictsCallerStorageLocations(ctx)
}

// callerGCSKeys returns keys without those that allow the request's caller no Cloud Storage location
// (refusesCallerGCS), in their original order. Cost: O(keys) and one context read when a key lists no
// buckets; the caller's slice is returned as it came unless a key is dropped.
func callerGCSKeys(ctx *schemas.BifrostContext, keys []schemas.Key) []schemas.Key {
	if !slices.ContainsFunc(keys, keyAllowsNoCallerGCS) || !schemas.RestrictsCallerStorageLocations(ctx) {
		return keys
	}
	return slices.DeleteFunc(slices.Clone(keys), keyAllowsNoCallerGCS)
}

// gcsLocationNotAllowedError is the 403 for a Cloud Storage location no key available for the request
// allows. It names the bucket and both remedies, so an operator knows what to change.
func gcsLocationNotAllowedError(bucket, objectKey string) *schemas.BifrostError {
	return providerUtils.StorageLocationNotAllowedError("gs://"+bucket+"/"+objectKey, bucket, "batch_gcs_config.buckets", "batch_gcs_config.allow_any_bucket")
}

// callerKeysAllowingGCSObject is keysAllowingGCSObject for the request's caller: the keys that allow
// it no location (callerGCSKeys) are dropped first, and with none left the operation is refused.
func callerKeysAllowingGCSObject(ctx *schemas.BifrostContext, keys []schemas.Key, bucket, objectKey string) ([]schemas.Key, *schemas.BifrostError) {
	if kept := callerGCSKeys(ctx, keys); len(kept) < len(keys) {
		if len(kept) == 0 {
			return nil, gcsLocationNotAllowedError(bucket, objectKey)
		}
		keys = kept
	}
	return keysAllowingGCSObject(keys, bucket, objectKey)
}

// callerKeysAllowingGCSURI is callerKeysAllowingGCSObject for a gs:// URI. A URI that does not parse
// is left to the operation, which reports it as malformed.
func callerKeysAllowingGCSURI(ctx *schemas.BifrostContext, keys []schemas.Key, uri string) ([]schemas.Key, *schemas.BifrostError) {
	bucket, objectKey, parseErr := parseGCSURI(uri)
	if parseErr != nil {
		return keys, nil
	}
	return callerKeysAllowingGCSObject(ctx, keys, bucket, objectKey)
}

// callerKeysAllowingGCSFolderURI is keysAllowingGCSFolderURI for the request's caller (see
// callerKeysAllowingGCSObject).
func callerKeysAllowingGCSFolderURI(ctx *schemas.BifrostContext, keys []schemas.Key, uri string) ([]schemas.Key, *schemas.BifrostError) {
	bucket, folderKey, parseErr := parseGCSURI(uri)
	if parseErr != nil {
		return keys, nil
	}
	if kept := callerGCSKeys(ctx, keys); len(kept) < len(keys) {
		if len(kept) == 0 {
			return nil, gcsLocationNotAllowedError(bucket, folderKey)
		}
		keys = kept
	}
	return keysAllowingGCSFolderURI(keys, uri)
}

// keysAllowingGCSFolderURI is keysAllowingGCSURI for a location that names a folder, such as
// a batch output location. "uploads" and "uploads/" name the same folder, so it is checked
// with its trailing slash: a key limited to "uploads/" accepts both spellings and still
// refuses "uploads-archive". The bucket root stays the empty key.
func keysAllowingGCSFolderURI(keys []schemas.Key, uri string) ([]schemas.Key, *schemas.BifrostError) {
	bucket, folderKey, parseErr := parseGCSURI(uri)
	if parseErr != nil {
		return keys, nil
	}
	if folderKey != "" && !strings.HasSuffix(folderKey, "/") {
		folderKey += "/"
	}
	return keysAllowingGCSObject(keys, bucket, folderKey)
}

// CallerStorageKeys keeps the keys that allow every Cloud Storage location a restricted caller's
// request names, so the answer does not depend on the pick. Locations come from what each key's
// alias sends (callerGCSLocations): the body built for it, a file upload's target, or a batch job's
// locations and records. A pool whose keys allow the same locations stays; a body whose locations
// cannot be read keeps only keys that allow any location; a key whose alias cannot build the body is
// dropped while another key builds it and allows its locations. The raw passthrough and a
// large-payload body are sent unchecked, so they keep the pool. Sending still checks the body.
// Cost: O(keys x buckets), then one conversion per alias and O(keys x locations x buckets) when the
// keys allow different locations.
func (provider *VertexProvider) CallerStorageKeys(ctx *schemas.BifrostContext, req *schemas.BifrostRequest, keys []schemas.Key) []schemas.Key {
	if keysAllowSameGCSLocations(keys) || req.PassthroughRequest != nil || providerUtils.IsLargePayloadPassthroughEnabled(ctx) ||
		!providerUtils.MayNameStorageLocation(ctx, req) {
		return keys
	}
	var buf [2]callerGCSView
	views := buf[:0]
	var kept []schemas.Key
	var built, unbuilt bool
	for i, key := range keys {
		allowed := true
		if !keyAllowsAnyGCSLocation(key) {
			var view callerGCSView
			view, views = provider.callerGCSViewFor(ctx, req, key, views)
			allowed = view.readable
			for j := 0; allowed && j < len(view.locations); j++ {
				allowed = keyAllowsCallerGCSLocation(key, view.locations[j])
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
			if keyAllowsAnyGCSLocation(key) {
				return false
			}
			view, _ := provider.callerGCSViewFor(ctx, req, key, views)
			return !view.built
		})
	}
	return kept
}

// keysAllowSameGCSLocations reports whether every key allows a restricted caller the same Cloud
// Storage locations (the same opt-out and bucket list), so no location can tell them apart.
func keysAllowSameGCSLocations(keys []schemas.Key) bool {
	buckets := func(key schemas.Key) []schemas.GCSBucketConfig {
		if key.VertexKeyConfig == nil || key.VertexKeyConfig.BatchGCSConfig == nil {
			return nil
		}
		return key.VertexKeyConfig.BatchGCSConfig.Buckets
	}
	for _, key := range keys[1:] {
		if keyAllowsAnyGCSLocation(key) != keyAllowsAnyGCSLocation(keys[0]) || !slices.Equal(buckets(key), buckets(keys[0])) {
			return false
		}
	}
	return true
}

// gcsLocation is one gs:// location a request names, and whether Vertex writes into it as a folder.
type gcsLocation struct {
	uri    string
	folder bool
}

// keyAllowsCallerGCSLocation reports whether key allows a restricted caller the location loc.
func keyAllowsCallerGCSLocation(key schemas.Key, loc gcsLocation) bool {
	if keyAllowsNoCallerGCS(key) {
		return false
	}
	bucket, objectKey, parseErr := parseGCSURI(loc.uri)
	if parseErr != nil {
		return true
	}
	if loc.folder && objectKey != "" && !strings.HasSuffix(objectKey, "/") {
		objectKey += "/"
	}
	return keyAllowsGCSObject(key, bucket, objectKey)
}

// callerGCSView is the set of Cloud Storage locations the request sent with one key alias names.
// Keys whose aliases resolve the requested model the same way share it, so it is built once per alias.
type callerGCSView struct {
	alias     *schemas.AliasConfig
	locations []gcsLocation
	readable  bool
	built     bool // false when the request does not convert to a body with this alias
}

// callerGCSViewFor returns the view for key's alias of the model, built and appended on first use.
func (provider *VertexProvider) callerGCSViewFor(ctx *schemas.BifrostContext, req *schemas.BifrostRequest, key schemas.Key, views []callerGCSView) (callerGCSView, []callerGCSView) {
	_, model, _ := req.GetRequestFields()
	alias := key.Aliases.ResolveConfig(model)
	samePtr := func(a, b *string) bool { return a == nil && b == nil || a != nil && b != nil && *a == *b }
	for _, view := range views {
		if view.alias == nil && alias == nil || view.alias != nil && alias != nil && view.alias.ModelID == alias.ModelID &&
			samePtr(view.alias.ModelName, alias.ModelName) && (view.alias.ModelFamily == nil) == (alias.ModelFamily == nil) &&
			(alias.ModelFamily == nil || *view.alias.ModelFamily == *alias.ModelFamily) {
			return view, views
		}
	}
	locations, readable, built := provider.callerGCSLocations(ctx, req, alias)
	views = append(views, callerGCSView{alias: alias, locations: locations, readable: readable, built: built})
	return views[len(views)-1], views
}

// callerGCSLocations returns the Cloud Storage locations sending checks when a key with alias sends
// req: a file upload's target folder, the locations of the batch job body BatchCreate sends and the
// inline records it uploads, or the body
// selectionRequestBody builds. readable is false when a body's locations cannot be read; built is
// false when the request does not convert to a body with alias.
func (provider *VertexProvider) callerGCSLocations(ctx *schemas.BifrostContext, req *schemas.BifrostRequest, alias *schemas.AliasConfig) (locations []gcsLocation, readable, built bool) {
	readable, built = true, true
	walk := func(body []byte) {
		if walkGCSReferences(body, func(uri string, folder bool) *schemas.BifrostError {
			locations = append(locations, gcsLocation{uri: uri, folder: folder})
			return nil
		}) != nil {
			readable = false
		}
	}
	switch {
	case req.FileUploadRequest != nil:
		// FileUpload writes under <prefix>/vertex-files/, so that folder is the location.
		if cfg := req.FileUploadRequest.StorageConfig; cfg != nil && cfg.GCS != nil && cfg.GCS.Bucket != "" {
			folder := "vertex-files/"
			if prefix := strings.Trim(cfg.GCS.Prefix, "/"); prefix != "" {
				folder = prefix + "/" + folder
			}
			locations = append(locations, gcsLocation{uri: "gs://" + cfg.GCS.Bucket + "/" + folder, folder: true})
		}
	case req.BatchCreateRequest != nil:
		// The job body is built as BatchCreate sends it: a raw body as written, extra_params
		// merged when they are sent. An inline batch's generated input is placed inside the key's
		// list, so it is left out; the records it holds are read below, unless the body names an
		// input of its own, which BatchCreate then reads instead of uploading them.
		batch := req.BatchCreateRequest
		output := ""
		if batch.OutputFolder != nil {
			output = strings.TrimSpace(batch.OutputFolder.URL)
		}
		jobBody, bodyErr := providerUtils.CheckContextAndGetRequestBody(ctx, batch, func() (*VertexBatchCreateRequest, error) {
			return ToVertexBatchCreateRequest(ctx, batch, "", batch.InputFileID, output), nil
		})
		if bodyErr != nil {
			return nil, true, false
		}
		if !gjson.ValidBytes(jobBody) {
			return nil, false, true
		}
		inputs, outputs := vertexBatchJobGCSLocations(jobBody)
		for _, uri := range outputs {
			if uri = strings.TrimSpace(uri); uri != "" {
				locations = append(locations, gcsLocation{uri: uri, folder: true})
			}
		}
		namesInput := false
		for _, uri := range inputs {
			if uri != "" {
				namesInput = true
				locations = append(locations, gcsLocation{uri: uri})
			}
		}
		if _, raw := providerUtils.CheckAndGetRawRequestBody(ctx, batch); raw || namesInput || len(batch.Requests) == 0 || batch.Model == nil {
			break
		}
		model := *batch.Model
		if alias != nil {
			model = alias.ModelID
		}
		if jsonl, err := vertexConvertRequestsToJSONL(ctx, batch.Requests, model); err == nil {
			for line := range bytes.SplitSeq(bytes.TrimSuffix(jsonl, []byte("\n")), []byte("\n")) {
				walk(line)
			}
		}
	default:
		// A request that fails to convert is never sent, so it names nothing.
		var body []byte
		if body, built = provider.selectionRequestBody(ctx, req, alias); built {
			walk(body)
		}
	}
	return locations, readable, built
}

// selectionRequestBody builds the body a chat completion, Responses, token count or embedding request sends
// with a key whose alias is alias, on a child of ctx carrying the alias as core sets it for the
// attempt. http(s) media is left as the request names it (sending downloads it, and it is never a
// Cloud Storage location). ok is false for any other request, a Responses request sent through
// Interactions or a partner publisher, and one that fails to convert.
func (provider *VertexProvider) selectionRequestBody(ctx *schemas.BifrostContext, req *schemas.BifrostRequest, alias *schemas.AliasConfig) (body []byte, ok bool) {
	view := schemas.NewBifrostContext(context.WithoutCancel(ctx), schemas.NoDeadline)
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
		body, bifrostErr = provider.chatRequestBody(view, schemas.Key{}, &r)
	case req.ResponsesRequest != nil:
		r := *req.ResponsesRequest
		r.Model = model
		switch {
		case useVertexInteractions(view, &r) || responsesPublisher(view, r.Model) != "" && !schemas.IsAnthropicModelFamily(view, r.Model) &&
			!schemas.IsGeminiModelFamily(view, r.Model) && !schemas.IsAllDigitsASCII(r.Model) && !schemas.IsGemmaModelFamily(view, r.Model):
			return nil, false
		case schemas.IsAnthropicModelFamily(view, r.Model):
			body, bifrostErr = provider.anthropicResponsesBody(view, schemas.Key{}, &r)
		case schemas.IsGeminiModelFamily(view, r.Model) || schemas.IsAllDigitsASCII(r.Model) || schemas.IsGemmaModelFamily(view, r.Model):
			body, bifrostErr = provider.geminiResponsesBody(view, schemas.Key{}, &r)
		default:
			body, bifrostErr = provider.chatRequestBody(view, schemas.Key{}, r.ToChatRequest())
		}
	case req.CountTokensRequest != nil:
		r := *req.CountTokensRequest
		r.Model = model
		body, bifrostErr = provider.countTokensRequestBody(view, &r)
	case req.EmbeddingRequest != nil:
		r := *req.EmbeddingRequest
		r.Model = model
		body, bifrostErr = embeddingRequestBody(view, &r)
	default:
		return nil, false
	}
	return body, bifrostErr == nil
}

// vertexBatchInputFolder holds the input generated for an inline batch when the output's
// sibling folder is outside the key's bucket list.
const vertexBatchInputFolder = "bifrost-batch-input"

// vertexBatchInputPrefix returns the folder the input generated for an inline batch is
// written to. It is a sibling of the output folder, not a child, so the generated JSONL does
// not live inside the directory Vertex writes results to. A key limited to a prefix cannot
// write that sibling when the output is the prefix itself; the input then goes into
// vertexBatchInputFolder inside the prefix. BatchResults reads only predictions files, so an
// input folder inside the output is never read back as results.
func vertexBatchInputPrefix(key schemas.Key, outBucket, outKey string) string {
	inputPrefix := "vertex-batches-input"
	trimmed := strings.Trim(outKey, "/")
	if trimmed != "" {
		if idx := strings.LastIndexByte(trimmed, '/'); idx >= 0 {
			inputPrefix = trimmed[:idx] + "/input"
		} else {
			inputPrefix = "input"
		}
	}
	if !keyListsGCSBuckets(key) || keyAllowsGCSObject(key, outBucket, inputPrefix+"/") {
		return inputPrefix
	}
	// The output folder and the prefix are compared the way keyAllowsGCSObject and
	// keysAllowingGCSFolderURI compare them: trailing separators are kept, so a prefix of
	// "uploads//" stays "uploads//" and the input lands inside it.
	folderKey := strings.TrimLeft(outKey, "/")
	if !strings.HasSuffix(folderKey, "/") {
		folderKey += "/"
	}
	for _, allowed := range key.VertexKeyConfig.BatchGCSConfig.Buckets {
		if allowed.BucketName != outBucket {
			continue
		}
		prefix := strings.TrimPrefix(allowed.Prefix, "/")
		if prefix == "" {
			continue
		}
		if !strings.HasSuffix(prefix, "/") {
			prefix += "/"
		}
		if strings.HasPrefix(folderKey, prefix) {
			return prefix + vertexBatchInputFolder
		}
	}
	return inputPrefix
}

// vertexBatchJobLocationsRefusal checks the locations the job body names against key's bucket
// list and returns the 403 for the first one outside it. The body that is sent is checked
// because a raw request body or extra_params can name locations the typed fields never see.
// A key that lists no buckets is not limited, so its body is not read at all.
func vertexBatchJobLocationsRefusal(key schemas.Key, body []byte) *schemas.BifrostError {
	if !keyListsGCSBuckets(key) {
		return nil
	}
	inputs, outputs := vertexBatchJobGCSLocations(body)
	for _, location := range inputs {
		if _, bucketErr := keysAllowingGCSURI([]schemas.Key{key}, location); bucketErr != nil {
			return bucketErr
		}
	}
	for _, location := range outputs {
		if _, bucketErr := keysAllowingGCSFolderURI([]schemas.Key{key}, location); bucketErr != nil {
			return bucketErr
		}
	}
	return nil
}

// callerBatchJobLocationsRefusal is vertexBatchJobLocationsRefusal for the request's caller: on a key
// that allows it no location (refusesCallerGCS) the job's first input or output is refused.
func callerBatchJobLocationsRefusal(ctx *schemas.BifrostContext, key schemas.Key, body []byte) *schemas.BifrostError {
	if !refusesCallerGCS(ctx, key) {
		return vertexBatchJobLocationsRefusal(key, body)
	}
	inputs, outputs := vertexBatchJobGCSLocations(body)
	for _, location := range append(inputs, outputs...) {
		if bucket, objectKey, parseErr := parseGCSURI(location); parseErr == nil {
			return gcsLocationNotAllowedError(bucket, objectKey)
		}
	}
	return nil
}

// gcsLocationRefusedError carries a bucket list refusal through the error-returning URL
// inlining helpers, so the caller still answers with the 403.
type gcsLocationRefusedError struct {
	refusal *schemas.BifrostError
}

func (e *gcsLocationRefusedError) Error() string {
	return e.refusal.Error.Message
}

// inlineURLSourcesError turns a URL inlining failure into the operation's error. A bucket
// list refusal keeps its 403; anything else is reported as an operation error.
func inlineURLSourcesError(message string, err error) *schemas.BifrostError {
	var refused *gcsLocationRefusedError
	if errors.As(err, &refused) {
		return refused.refusal
	}
	return providerUtils.NewBifrostOperationError(message, err)
}

// vertexGCSFolderFields are the fields, compared without case or underscores, whose gs:// value
// names a folder Vertex writes into rather than an object it reads: a Veo or Imagen output
// (storageUri, outputGcsUri) and a batch output (outputUriPrefix, gcsOutputDirectory). A folder
// is checked the way a batch output is, so "uploads" and "uploads/" both sit inside a prefix
// of "uploads/".
var vertexGCSFolderFields = map[string]struct{}{
	"storageuri":         {},
	"outputgcsuri":       {},
	"outputuriprefix":    {},
	"gcsoutputdirectory": {},
}

// vertexGCSURIValue returns value as a gs:// URI when it is one. The scheme is matched in any
// case and returned lower-cased, so "GS://bucket/x" is checked as the location it names.
func vertexGCSURIValue(value string) (string, bool) {
	const scheme = "gs://"
	if len(value) < len(scheme) || !strings.EqualFold(value[:len(scheme)], scheme) {
		return "", false
	}
	return scheme + value[len(scheme):], true
}

// vertexGCSOpaqueMembers are the members of a Vertex request body (Gemini, Imagen, Veo and
// Anthropic on Vertex) that hold caller data Vertex never reads a Cloud Storage location from:
// text, a tool call's arguments and result, tool and response schemas, an image or video prompt
// and caller-keyed labels. A gs:// value inside them is data, so the body check skips them;
// "parent.name" matches only inside parent (see providerUtils.StorageLocationFields.Opaque), which
// keeps an Imagen or Veo parameters.storageUri checked.
var vertexGCSOpaqueMembers = []string{
	"text", "labels", "input_schema", "content.input", "instances.prompt",
	"functionCall.args", "functionResponse.response",
	"functionDeclarations.parameters", "functionDeclarations.parametersJsonSchema",
	"functionDeclarations.response", "functionDeclarations.responseJsonSchema",
	"generationConfig.responseSchema", "generationConfig.responseJsonSchema",
}

// refuseRawBodyGCSReferences holds a request body to the key's bucket list. Vertex reads or
// writes every gs:// URI in the body with this key's credentials, so every string value that
// is a gs:// URI is checked, at any depth and whatever field carries it: a fileUri, a gcsUri,
// a Veo or Imagen output folder, or a field only extra_params name. A folder field (see
// vertexGCSFolderFields) is checked as a folder, anything else as an object. A value that is
// not a gs:// URI is left to the provider, and so are the members Vertex never reads a location
// from (vertexGCSOpaqueMembers). A body that can spell "gs:" but is not one JSON value,
// or nests deeper than the shared walker reads, cannot be checked and is refused. A key that
// lists no buckets, and a body that cannot spell "gs:", are not read at all. O(body) time and
// bounded depth (providerUtils.CheckJSONStrings) when the key lists buckets.
func refuseRawBodyGCSReferences(key schemas.Key, body []byte) error {
	if !keyListsGCSBuckets(key) {
		return nil
	}
	return walkGCSReferences(body, func(uri string, folder bool) *schemas.BifrostError {
		var refusal *schemas.BifrostError
		if folder {
			_, refusal = keysAllowingGCSFolderURI([]schemas.Key{key}, uri)
		} else {
			_, refusal = keysAllowingGCSURI([]schemas.Key{key}, uri)
		}
		return refusal
	})
}

// refuseCallerBodyGCSReferences is refuseRawBodyGCSReferences for the request's caller: on a key that
// allows it no location (refusesCallerGCS), every gs:// URI the body names is refused, read the same
// way, and a body that cannot be read is refused too.
func refuseCallerBodyGCSReferences(ctx *schemas.BifrostContext, key schemas.Key, body []byte) error {
	if !refusesCallerGCS(ctx, key) {
		return refuseRawBodyGCSReferences(key, body)
	}
	return walkGCSReferences(body, refuseGCSLocation)
}

// refuseGCSLocation refuses the gs:// location uri, for a key that allows the caller none.
func refuseGCSLocation(uri string, _ bool) *schemas.BifrostError {
	bucket, objectKey, _ := parseGCSURI(uri)
	return gcsLocationNotAllowedError(bucket, objectKey)
}

// walkGCSReferences calls check with every gs:// URI body names, at any depth and whatever field
// carries it, and whether that field names a folder (vertexGCSFolderFields), and returns the first
// refusal. A body that can spell "gs:" but is not one JSON value, or nests deeper than the shared
// walker reads, cannot be checked and is refused. A body that cannot spell "gs:" is not read.
func walkGCSReferences(body []byte, check func(uri string, folder bool) *schemas.BifrostError) error {
	if !mayNameGCSLocation(body) {
		return nil
	}
	refusal := providerUtils.CheckJSONStrings(body, vertexGCSOpaqueMembers, func(field, value string) *schemas.BifrostError {
		uri, ok := vertexGCSURIValue(value)
		if !ok {
			return nil
		}
		_, folder := vertexGCSFolderFields[strings.ToLower(strings.ReplaceAll(field, "_", ""))]
		return check(uri, folder)
	})
	if refusal != nil {
		return &gcsLocationRefusedError{refusal: refusal}
	}
	return nil
}

// mayNameGCSLocation reports whether body could spell a gs:// URI: it holds "gs:" in any ASCII
// case, or a \u escape that could spell one of those bytes. O(n), no allocation.
func mayNameGCSLocation(body []byte) bool {
	if bytes.Contains(body, []byte(`\u`)) {
		return true
	}
	for i := 2; i < len(body); i++ {
		at := bytes.IndexByte(body[i:], ':')
		if at < 0 {
			return false
		}
		i += at
		if body[i-1]|0x20 == 's' && body[i-2]|0x20 == 'g' {
			return true
		}
	}
	return false
}

// gcsBodyCheck is a signer that adds no header and runs callerBodyGCSRefusal on a shared handler's final body.
func gcsBodyCheck(ctx *schemas.BifrostContext, key schemas.Key) providerUtils.BodySigner {
	return func(body []byte) (map[string]string, *schemas.BifrostError) {
		return nil, callerBodyGCSRefusal(ctx, key, body)
	}
}

// sentBodyGCSRefusal holds the body Bifrost is about to send to the key's bucket list. It runs
// after extra_params are merged and the body is normalized, so a gs:// URI that only the merge
// adds is checked too. A key that lists no buckets is not limited.
func sentBodyGCSRefusal(key schemas.Key, body []byte) *schemas.BifrostError {
	if err := refuseRawBodyGCSReferences(key, body); err != nil {
		return inlineURLSourcesError("failed to check the Cloud Storage references in the vertex request body", err)
	}
	return nil
}

// callerBodyGCSRefusal is sentBodyGCSRefusal for the request's caller: on a key that allows a
// restricted caller no location (refusesCallerGCS), every gs:// URI the body names is refused. A body
// that cannot spell "gs:" is not read, so a large-payload body (streamed unread, empty here) passes.
// Cost for a caller that is not restricted: one context read on a key with no list, no allocation.
func callerBodyGCSRefusal(ctx *schemas.BifrostContext, key schemas.Key, body []byte) *schemas.BifrostError {
	if !refusesCallerGCS(ctx, key) {
		return sentBodyGCSRefusal(key, body)
	}
	if err := walkGCSReferences(body, refuseGCSLocation); err != nil {
		return inlineURLSourcesError("failed to check the Cloud Storage references in the vertex request body", err)
	}
	return nil
}

// vertexBatchInputLinesRefusal holds every line of a generated batch input to the key's bucket
// list. Vertex reads each line as its own request, with the key's credentials, so each one is
// checked on its own: a JSON parse of the whole file would stop at the first line.
func vertexBatchInputLinesRefusal(ctx *schemas.BifrostContext, key schemas.Key, jsonl []byte) *schemas.BifrostError {
	if !keyListsGCSBuckets(key) && !refusesCallerGCS(ctx, key) {
		return nil
	}
	for line := range bytes.SplitSeq(jsonl, []byte("\n")) {
		if refusal := callerBodyGCSRefusal(ctx, key, line); refusal != nil {
			return refusal
		}
	}
	return nil
}

// vertexBatchManifestMaxBytes is the largest batch input manifest Bifrost reads to check its lines
// against a key's bucket list. Vertex sets no size limit on the input, so this is Bifrost's own.
const vertexBatchManifestMaxBytes = 100 << 20

// vertexBatchManifestsRefusal holds every line of every manifest a job body reads to the key's
// bucket list. Vertex reads each file a line names with the key's credentials, so a manifest
// inside the list could otherwise reach outside it. Each manifest is read once, after its size
// is checked; skip names a manifest whose lines were already checked. A wildcard input names
// files Bifrost cannot read ahead of Vertex and is refused. A key that lists no buckets reads
// nothing.
func (provider *VertexProvider) vertexBatchManifestsRefusal(ctx *schemas.BifrostContext, key schemas.Key, body []byte, skip string) *schemas.BifrostError {
	if !keyListsGCSBuckets(key) {
		return nil
	}
	inputs, _ := vertexBatchJobGCSLocations(body)
	if len(inputs) == 0 {
		return nil
	}
	badRequest := func(message string) *schemas.BifrostError {
		return &schemas.BifrostError{IsBifrostError: true, StatusCode: new(http.StatusBadRequest), Error: &schemas.ErrorField{Message: message}}
	}
	var authHeader string
	for _, uri := range inputs {
		if uri == skip {
			continue
		}
		if strings.ContainsAny(uri, "*?[") {
			return badRequest(fmt.Sprintf("batch input %q uses a wildcard; a key with a bucket list (batch_gcs_config) needs each input file named, so its lines can be checked", uri))
		}
		bucket, objectKey, parseErr := parseGCSURI(uri)
		if parseErr != nil {
			return providerUtils.NewBifrostOperationError(parseErr.Error(), nil)
		}
		if authHeader == "" {
			header, authErr := provider.gcsGetAuthHeader(key)
			if authErr != nil {
				return providerUtils.NewBifrostOperationError(authErr.Error(), nil)
			}
			authHeader = header
		}
		meta, metaErr := provider.gcsGetObjectMetadata(ctx, authHeader, bucket, objectKey)
		if metaErr != nil {
			return metaErr
		}
		tooLarge := func() *schemas.BifrostError {
			return badRequest(fmt.Sprintf("batch input %q is over %d MiB, the most Bifrost reads to check a manifest against the key's bucket list (batch_gcs_config)", uri, vertexBatchManifestMaxBytes>>20))
		}
		size, convErr := strconv.ParseInt(meta.Size, 10, 64)
		if convErr != nil || size > vertexBatchManifestMaxBytes {
			return tooLarge()
		}
		if size == 0 {
			continue // an empty manifest names no file
		}
		content, readErr := provider.gcsDownloadManifest(ctx, authHeader, bucket, objectKey, meta.Generation)
		if readErr != nil {
			return readErr
		}
		if len(content) > vertexBatchManifestMaxBytes {
			return tooLarge()
		}
		if refusal := vertexBatchInputLinesRefusal(ctx, key, content); refusal != nil {
			return refusal
		}
	}
	return nil
}

// gcsDownloadManifest reads a batch manifest whose size was checked from its metadata. The read
// names the generation that metadata reported, so an object replaced after the check is not read
// (GCS answers 404 for a generation that is gone). It asks GCS for at most one byte past the
// manifest limit, and the caller refuses a body longer than the limit. Batch results are read with
// gcsDownloadObject, without this limit.
func (provider *VertexProvider) gcsDownloadManifest(ctx *schemas.BifrostContext, authHeader, bucket, objectKey, generation string) ([]byte, *schemas.BifrostError) {
	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)

	uri := fmt.Sprintf("%s/b/%s/o/%s?alt=media", gcsStorageBase, url.PathEscape(bucket), gcsEncodeObjectName(objectKey))
	if generation != "" {
		uri += "&generation=" + url.QueryEscape(generation)
	}
	req.SetRequestURI(uri)
	req.Header.SetMethod(http.MethodGet)
	providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)
	req.Header.Set("Authorization", authHeader)
	req.Header.Set("Range", "bytes=0-"+strconv.Itoa(vertexBatchManifestMaxBytes))

	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, bifrostErr
	}
	if status := resp.StatusCode(); status != fasthttp.StatusOK && status != fasthttp.StatusPartialContent {
		return nil, providerUtils.SetErrorLatency(parseGCSAPIError(resp.Body(), status, "manifest download"), latency)
	}
	return append([]byte(nil), resp.Body()...), nil
}

// gcsGetObjectMetadata reads a GCS object's metadata.
func (provider *VertexProvider) gcsGetObjectMetadata(ctx *schemas.BifrostContext, authHeader, bucket, objectKey string) (*gcsObjectMetadata, *schemas.BifrostError) {
	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)

	req.SetRequestURI(fmt.Sprintf("%s/b/%s/o/%s", gcsStorageBase, url.PathEscape(bucket), gcsEncodeObjectName(objectKey)))
	req.Header.SetMethod(http.MethodGet)
	providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)
	req.Header.Set("Authorization", authHeader)

	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, bifrostErr
	}
	if resp.StatusCode() != fasthttp.StatusOK {
		return nil, providerUtils.SetErrorLatency(parseGCSAPIError(resp.Body(), resp.StatusCode(), "retrieve"), latency)
	}
	var obj gcsObjectMetadata
	if err := sonic.Unmarshal(resp.Body(), &obj); err != nil {
		return nil, providerUtils.NewBifrostOperationError("failed to parse GCS object metadata", err)
	}
	return &obj, nil
}

// vertexBatchJobGCSLocations returns the gs:// locations a BatchPredictionJob body names:
// every inputConfig.gcsSource.uris entry (objects) and outputConfig.gcsDestination.outputUriPrefix
// (a folder).
// Vertex accepts both the camelCase and the snake_case spelling of a field, and a repeated
// field is read here every time it appears, so the result covers whichever one Vertex uses.
func vertexBatchJobGCSLocations(body []byte) (inputs, outputs []string) {
	var locations []string
	fieldName := func(name string) string {
		return strings.ToLower(strings.ReplaceAll(name, "_", ""))
	}
	var walk func(value gjson.Result, path []string)
	walk = func(value gjson.Result, path []string) {
		if len(path) == 0 {
			if value.IsArray() {
				value.ForEach(func(_, item gjson.Result) bool {
					if item.Type == gjson.String {
						locations = append(locations, item.String())
					}
					return true
				})
			} else if value.Type == gjson.String {
				locations = append(locations, value.String())
			}
			return
		}
		if !value.IsObject() {
			return
		}
		value.ForEach(func(name, child gjson.Result) bool {
			if fieldName(name.String()) == path[0] {
				walk(child, path[1:])
			}
			return true
		})
	}
	root := gjson.ParseBytes(body)
	walk(root, []string{"inputconfig", "gcssource", "uris"})
	inputs, locations = locations, nil
	walk(root, []string{"outputconfig", "gcsdestination", "outputuriprefix"})
	return inputs, locations
}

func gcsParseTime(s string) int64 {
	if s == "" {
		return 0
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return 0
	}
	return t.Unix()
}

func gcsParseSize(s string) int64 {
	var n int64
	fmt.Sscanf(s, "%d", &n)
	return n
}

func gcsMetadataToFileObject(bucket string, obj gcsObjectMetadata) schemas.FileObject {
	filename := obj.Metadata["bifrost_filename"]
	if filename == "" {
		// Fall back to last path segment of the object key.
		if idx := strings.LastIndexByte(obj.Name, '/'); idx >= 0 {
			filename = obj.Name[idx+1:]
		} else {
			filename = obj.Name
		}
	}
	return schemas.FileObject{
		ID:        "gs://" + bucket + "/" + obj.Name,
		Object:    "file",
		Bytes:     gcsParseSize(obj.Size),
		CreatedAt: gcsParseTime(obj.TimeCreated),
		UpdatedAt: gcsParseTime(obj.Updated),
		Filename:  filename,
		Purpose:   schemas.FilePurpose(obj.Metadata["bifrost_purpose"]),
		Status:    schemas.FileStatusProcessed,
	}
}

func (provider *VertexProvider) gcsGetAuthHeader(key schemas.Key) (string, error) {
	tokenSrc, err := provider.getAuthTokenSource(key)
	if err != nil {
		return "", fmt.Errorf("failed to get GCS auth token source: %w", err)
	}
	tok, err := tokenSrc.Token()
	if err != nil {
		provider.removeVertexClient(key)
		return "", fmt.Errorf("failed to acquire GCS access token: %w", err)
	}
	return "Bearer " + tok.AccessToken, nil
}

func parseGCSAPIError(body []byte, statusCode int, op string) *schemas.BifrostError {
	var gcsErr gcsErrorBody
	_ = sonic.Unmarshal(body, &gcsErr)
	msg := gcsErr.Error.Message
	if msg == "" {
		msg = fmt.Sprintf("GCS %s failed with HTTP %d", op, statusCode)
	}
	return providerUtils.NewProviderAPIError(msg, nil, statusCode, nil, nil)
}

// FileUpload uploads a file to GCS for use with Vertex AI inference.
//
// Two modes based on whether file bytes are provided:
//   - Direct (request.File non-empty): uploads bytes via GCS multipart upload.
//   - Resumable (request.File empty): mints a GCS resumable upload session URL.
//     The client uploads bytes directly to GCS; Bifrost stays out of the data path.
func (provider *VertexProvider) FileUpload(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostFileUploadRequest) (*schemas.BifrostFileUploadResponse, *schemas.BifrostError) {
	var bucket, prefix string
	if request.StorageConfig != nil && request.StorageConfig.GCS != nil {
		bucket = request.StorageConfig.GCS.Bucket
		prefix = request.StorageConfig.GCS.Prefix
	}
	if bucket == "" {
		return nil, providerUtils.NewBifrostOperationError("gcs_bucket is required for Vertex FileUpload (provide in storage_config.gcs)", nil)
	}

	filename := request.Filename
	if filename == "" {
		filename = "file-" + uuid.New().String()
	}

	objectKey := gcsObjectKey(prefix, filename)
	gcsURI := "gs://" + bucket + "/" + objectKey

	if _, bucketErr := callerKeysAllowingGCSObject(ctx, []schemas.Key{key}, bucket, objectKey); bucketErr != nil {
		return nil, bucketErr
	}

	contentType := "application/octet-stream"
	if request.ContentType != nil && *request.ContentType != "" {
		contentType = *request.ContentType
	}

	authHeader, authErr := provider.gcsGetAuthHeader(key)
	if authErr != nil {
		return nil, providerUtils.NewBifrostOperationError(authErr.Error(), nil)
	}

	gcsMeta := map[string]string{
		"bifrost_filename":     filename,
		"bifrost_purpose":      string(request.Purpose),
		"bifrost_content_type": contentType,
	}

	// GCS object metadata JSON, shared by both upload modes (multipart part 1
	// for direct uploads, session body for resumable uploads).
	metaJSON, err := sonic.Marshal(map[string]interface{}{
		"name":        objectKey,
		"contentType": contentType,
		"metadata":    gcsMeta,
	})
	if err != nil {
		return nil, providerUtils.NewBifrostOperationError("failed to marshal GCS object metadata", err)
	}

	startTime := time.Now()

	if len(request.File) == 0 {
		return provider.gcsFileUploadResumable(ctx, key, authHeader, bucket, contentType, gcsURI, metaJSON, request, filename, startTime)
	}
	return provider.gcsFileUploadDirect(ctx, key, authHeader, bucket, contentType, gcsURI, metaJSON, request, filename, startTime)
}

func (provider *VertexProvider) gcsFileUploadDirect(
	ctx *schemas.BifrostContext,
	key schemas.Key,
	authHeader, bucket, contentType, gcsURI string,
	metaJSON []byte,
	request *schemas.BifrostFileUploadRequest,
	filename string,
	startTime time.Time,
) (*schemas.BifrostFileUploadResponse, *schemas.BifrostError) {
	// Build GCS multipart/related body: part 1 = JSON object metadata, part 2 = file bytes.
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)

	metaPartHeader := textproto.MIMEHeader{}
	metaPartHeader.Set("Content-Type", "application/json; charset=UTF-8")
	metaPart, err := mw.CreatePart(metaPartHeader)
	if err != nil {
		return nil, providerUtils.NewBifrostOperationError("failed to create GCS metadata part", err)
	}
	if _, err := metaPart.Write(metaJSON); err != nil {
		return nil, providerUtils.NewBifrostOperationError("failed to write GCS metadata part", err)
	}

	filePartHeader := textproto.MIMEHeader{}
	filePartHeader.Set("Content-Type", contentType)
	filePart, err := mw.CreatePart(filePartHeader)
	if err != nil {
		return nil, providerUtils.NewBifrostOperationError("failed to create GCS file part", err)
	}
	if _, err := filePart.Write(request.File); err != nil {
		return nil, providerUtils.NewBifrostOperationError("failed to write file bytes", err)
	}
	if err := mw.Close(); err != nil {
		return nil, providerUtils.NewBifrostOperationError("failed to finalise GCS multipart body", err)
	}

	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)

	req.SetRequestURI(fmt.Sprintf("%s/b/%s/o?uploadType=multipart", gcsUploadBase, url.PathEscape(bucket)))
	req.Header.SetMethod(http.MethodPost)
	req.Header.SetContentType("multipart/related; boundary=" + mw.Boundary())
	providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)
	req.Header.Set("Authorization", authHeader)
	req.SetBody(buf.Bytes())

	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	if resp.StatusCode() != fasthttp.StatusOK && resp.StatusCode() != fasthttp.StatusCreated {
		if resp.StatusCode() == fasthttp.StatusUnauthorized || resp.StatusCode() == fasthttp.StatusForbidden {
			provider.removeVertexClient(key)
		}
		return nil, providerUtils.SetErrorLatency(parseGCSAPIError(resp.Body(), resp.StatusCode(), "upload"), latency)
	}

	return &schemas.BifrostFileUploadResponse{
		ID:             gcsURI,
		Object:         "file",
		Bytes:          int64(len(request.File)),
		CreatedAt:      startTime.Unix(),
		Filename:       filename,
		Purpose:        request.Purpose,
		Status:         schemas.FileStatusProcessed,
		StorageBackend: schemas.FileStorageGCS,
		StorageURI:     gcsURI,
		ExtraFields: schemas.BifrostResponseExtraFields{
			Latency:                 time.Since(startTime).Milliseconds(),
			ProviderResponseHeaders: providerUtils.ExtractProviderResponseHeaders(resp),
		},
	}, nil
}

func (provider *VertexProvider) gcsFileUploadResumable(
	ctx *schemas.BifrostContext,
	key schemas.Key,
	authHeader, bucket, contentType, gcsURI string,
	metaJSON []byte,
	request *schemas.BifrostFileUploadRequest,
	filename string,
	startTime time.Time,
) (*schemas.BifrostFileUploadResponse, *schemas.BifrostError) {
	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)

	req.SetRequestURI(fmt.Sprintf("%s/b/%s/o?uploadType=resumable", gcsUploadBase, url.PathEscape(bucket)))
	req.Header.SetMethod(http.MethodPost)
	req.Header.SetContentType("application/json; charset=UTF-8")
	providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)
	req.Header.Set("Authorization", authHeader)
	req.Header.Set("X-Upload-Content-Type", contentType)
	req.SetBody(metaJSON)

	// content_length is optional but helps GCS validate the upload size. Depending
	// on the transport it may arrive as a JSON number (float64) or a form-field
	// string, so accept both numeric and string forms.
	if request.ExtraParams != nil {
		var contentLength int64
		switch cl := request.ExtraParams["content_length"].(type) {
		case float64:
			contentLength = int64(cl)
		case int:
			contentLength = int64(cl)
		case int64:
			contentLength = cl
		case string:
			if parsed, err := strconv.ParseInt(strings.TrimSpace(cl), 10, 64); err == nil {
				contentLength = parsed
			}
		}
		if contentLength > 0 {
			req.Header.Set("X-Upload-Content-Length", fmt.Sprintf("%d", contentLength))
		}
	}

	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	if resp.StatusCode() != fasthttp.StatusOK {
		if resp.StatusCode() == fasthttp.StatusUnauthorized || resp.StatusCode() == fasthttp.StatusForbidden {
			provider.removeVertexClient(key)
		}
		return nil, providerUtils.SetErrorLatency(parseGCSAPIError(resp.Body(), resp.StatusCode(), "resumable session initiation"), latency)
	}

	sessionURL := string(resp.Header.Peek("Location"))
	if sessionURL == "" {
		return nil, providerUtils.NewBifrostOperationError("GCS did not return a Location header for the resumable session", nil)
	}

	return &schemas.BifrostFileUploadResponse{
		ID:             gcsURI,
		Object:         "file",
		Bytes:          0,
		CreatedAt:      startTime.Unix(),
		Filename:       filename,
		Purpose:        request.Purpose,
		Status:         schemas.FileStatusPendingUpload,
		StorageBackend: schemas.FileStorageGCS,
		StorageURI:     gcsURI,
		UploadURL:      &sessionURL,
		ExtraFields: schemas.BifrostResponseExtraFields{
			Latency:                 time.Since(startTime).Milliseconds(),
			ProviderResponseHeaders: providerUtils.ExtractProviderResponseHeaders(resp),
		},
	}, nil
}

// FileList lists GCS objects under the configured prefix.
// Bucket must be provided via storage_config.gcs.
// Pagination is serial across keys: each key's GCS pages are exhausted (via the
// native pageToken) before moving to the next key.
func (provider *VertexProvider) FileList(ctx *schemas.BifrostContext, keys []schemas.Key, request *schemas.BifrostFileListRequest) (*schemas.BifrostFileListResponse, *schemas.BifrostError) {
	if len(keys) == 0 {
		return nil, providerUtils.NewBifrostOperationError("no keys provided for Vertex FileList", nil)
	}
	var bucket, prefix string
	if request.StorageConfig != nil && request.StorageConfig.GCS != nil {
		bucket = request.StorageConfig.GCS.Bucket
		prefix = request.StorageConfig.GCS.Prefix
	}
	if bucket == "" {
		return nil, providerUtils.NewBifrostOperationError("gcs_bucket is required for Vertex FileList (provide in storage_config.gcs)", nil)
	}
	keys, bucketErr := callerKeysAllowingGCSObject(ctx, keys, bucket, prefix)
	if bucketErr != nil {
		return nil, bucketErr
	}

	// Serial pagination across keys: exhaust one key's pages before moving to the next.
	helper, err := providerUtils.NewSerialListHelper(keys, request.After, provider.logger, true)
	if err != nil {
		return nil, providerUtils.NewBifrostOperationError("invalid pagination cursor", err)
	}

	key, nativeCursor, ok := helper.GetCurrentKey()
	if !ok {
		// All keys exhausted
		return &schemas.BifrostFileListResponse{
			Object:  "list",
			Data:    []schemas.FileObject{},
			HasMore: false,
		}, nil
	}

	authHeader, authErr := provider.gcsGetAuthHeader(key)
	if authErr != nil {
		return nil, providerUtils.NewBifrostOperationError(authErr.Error(), nil)
	}

	params := url.Values{}
	if prefix != "" {
		params.Set("prefix", prefix)
	}
	limit := request.Limit
	if limit <= 0 {
		limit = 20
	}
	params.Set("maxResults", fmt.Sprintf("%d", limit))
	if nativeCursor != "" {
		params.Set("pageToken", nativeCursor)
	}

	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)

	req.SetRequestURI(fmt.Sprintf("%s/b/%s/o?%s", gcsStorageBase, url.PathEscape(bucket), params.Encode()))
	req.Header.SetMethod(http.MethodGet)
	providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)
	req.Header.Set("Authorization", authHeader)

	startTime := time.Now()
	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	if resp.StatusCode() != fasthttp.StatusOK {
		if resp.StatusCode() == fasthttp.StatusUnauthorized || resp.StatusCode() == fasthttp.StatusForbidden {
			provider.removeVertexClient(key)
		}
		return nil, providerUtils.SetErrorLatency(parseGCSAPIError(resp.Body(), resp.StatusCode(), "list"), latency)
	}

	var listResp gcsObjectListResponse
	if err := sonic.Unmarshal(resp.Body(), &listResp); err != nil {
		return nil, providerUtils.NewBifrostOperationError("failed to parse GCS list response", err)
	}

	files := make([]schemas.FileObject, 0, len(listResp.Items))
	for _, item := range listResp.Items {
		files = append(files, gcsMetadataToFileObject(bucket, item))
	}

	// Build cursor for next request: stay on this key while it has more pages,
	// then advance to the next key.
	nextCursor, hasMore := helper.BuildNextCursor(listResp.NextPageToken != "", listResp.NextPageToken)

	result := &schemas.BifrostFileListResponse{
		Object:  "list",
		Data:    files,
		HasMore: hasMore,
		ExtraFields: schemas.BifrostResponseExtraFields{
			Latency: time.Since(startTime).Milliseconds(),
		},
	}
	if nextCursor != "" {
		result.After = &nextCursor
	}
	return result, nil
}

// FileRetrieve fetches GCS object metadata, trying each key until one succeeds.
// FileID must be a gs:// URI.
func (provider *VertexProvider) FileRetrieve(ctx *schemas.BifrostContext, keys []schemas.Key, request *schemas.BifrostFileRetrieveRequest) (*schemas.BifrostFileRetrieveResponse, *schemas.BifrostError) {
	if len(keys) == 0 {
		return nil, providerUtils.NewBifrostOperationError("no keys provided for Vertex FileRetrieve", nil)
	}
	keys, bucketErr := callerKeysAllowingGCSURI(ctx, keys, request.FileID)
	if bucketErr != nil {
		return nil, bucketErr
	}

	var lastErr *schemas.BifrostError
	for _, key := range keys {
		resp, err := provider.fileRetrieveByKey(ctx, key, request)
		if err == nil {
			return resp, nil
		}
		lastErr = err
		provider.logger.Debug("Vertex FileRetrieve failed for key %s: %v", key.Name, err.Error)
	}
	return nil, lastErr
}

// fileRetrieveByKey fetches GCS object metadata for a single key.
func (provider *VertexProvider) fileRetrieveByKey(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostFileRetrieveRequest) (*schemas.BifrostFileRetrieveResponse, *schemas.BifrostError) {
	bucket, objectKey, parseErr := parseGCSURI(request.FileID)
	if parseErr != nil {
		return nil, providerUtils.NewBifrostOperationError(parseErr.Error(), nil)
	}

	authHeader, authErr := provider.gcsGetAuthHeader(key)
	if authErr != nil {
		return nil, providerUtils.NewBifrostOperationError(authErr.Error(), nil)
	}

	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)

	req.SetRequestURI(fmt.Sprintf("%s/b/%s/o/%s", gcsStorageBase, url.PathEscape(bucket), gcsEncodeObjectName(objectKey)))
	req.Header.SetMethod(http.MethodGet)
	providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)
	req.Header.Set("Authorization", authHeader)

	startTime := time.Now()
	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	if resp.StatusCode() != fasthttp.StatusOK {
		if resp.StatusCode() == fasthttp.StatusUnauthorized || resp.StatusCode() == fasthttp.StatusForbidden {
			provider.removeVertexClient(key)
		}
		return nil, providerUtils.SetErrorLatency(parseGCSAPIError(resp.Body(), resp.StatusCode(), "retrieve"), latency)
	}

	var obj gcsObjectMetadata
	if err := sonic.Unmarshal(resp.Body(), &obj); err != nil {
		return nil, providerUtils.NewBifrostOperationError("failed to parse GCS object metadata", err)
	}

	filename := obj.Metadata["bifrost_filename"]
	if filename == "" {
		if idx := strings.LastIndexByte(obj.Name, '/'); idx >= 0 {
			filename = obj.Name[idx+1:]
		} else {
			filename = obj.Name
		}
	}

	return &schemas.BifrostFileRetrieveResponse{
		ID:             request.FileID,
		Object:         "file",
		Bytes:          gcsParseSize(obj.Size),
		CreatedAt:      gcsParseTime(obj.TimeCreated),
		UpdatedAt:      gcsParseTime(obj.Updated),
		Filename:       filename,
		Purpose:        schemas.FilePurpose(obj.Metadata["bifrost_purpose"]),
		Status:         schemas.FileStatusProcessed,
		StorageBackend: schemas.FileStorageGCS,
		StorageURI:     request.FileID,
		ExtraFields: schemas.BifrostResponseExtraFields{
			Latency: time.Since(startTime).Milliseconds(),
		},
	}, nil
}

// FileDelete deletes a GCS object, trying each key until one succeeds.
// FileID must be a gs:// URI. Deleting a non-existent object is treated as
// success (idempotent).
func (provider *VertexProvider) FileDelete(ctx *schemas.BifrostContext, keys []schemas.Key, request *schemas.BifrostFileDeleteRequest) (*schemas.BifrostFileDeleteResponse, *schemas.BifrostError) {
	if len(keys) == 0 {
		return nil, providerUtils.NewBifrostOperationError("no keys provided for Vertex FileDelete", nil)
	}
	keys, bucketErr := callerKeysAllowingGCSURI(ctx, keys, request.FileID)
	if bucketErr != nil {
		return nil, bucketErr
	}

	var lastErr *schemas.BifrostError
	for _, key := range keys {
		resp, err := provider.fileDeleteByKey(ctx, key, request)
		if err == nil {
			return resp, nil
		}
		lastErr = err
		provider.logger.Debug("Vertex FileDelete failed for key %s: %v", key.Name, err.Error)
	}
	return nil, lastErr
}

// fileDeleteByKey deletes a GCS object for a single key.
func (provider *VertexProvider) fileDeleteByKey(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostFileDeleteRequest) (*schemas.BifrostFileDeleteResponse, *schemas.BifrostError) {
	bucket, objectKey, parseErr := parseGCSURI(request.FileID)
	if parseErr != nil {
		return nil, providerUtils.NewBifrostOperationError(parseErr.Error(), nil)
	}

	authHeader, authErr := provider.gcsGetAuthHeader(key)
	if authErr != nil {
		return nil, providerUtils.NewBifrostOperationError(authErr.Error(), nil)
	}

	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)

	req.SetRequestURI(fmt.Sprintf("%s/b/%s/o/%s", gcsStorageBase, url.PathEscape(bucket), gcsEncodeObjectName(objectKey)))
	req.Header.SetMethod(http.MethodDelete)
	providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)
	req.Header.Set("Authorization", authHeader)

	startTime := time.Now()
	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	// 204 = deleted; 404 = already gone — both succeed for an idempotent delete.
	if resp.StatusCode() != fasthttp.StatusNoContent && resp.StatusCode() != fasthttp.StatusNotFound {
		if resp.StatusCode() == fasthttp.StatusUnauthorized || resp.StatusCode() == fasthttp.StatusForbidden {
			provider.removeVertexClient(key)
		}
		return nil, providerUtils.SetErrorLatency(parseGCSAPIError(resp.Body(), resp.StatusCode(), "delete"), latency)
	}

	return &schemas.BifrostFileDeleteResponse{
		ID:      request.FileID,
		Object:  "file",
		Deleted: true,
		ExtraFields: schemas.BifrostResponseExtraFields{
			Latency: time.Since(startTime).Milliseconds(),
		},
	}, nil
}

// FileContent downloads the raw bytes of a GCS object, trying each key until one
// succeeds. FileID must be a gs:// URI.
func (provider *VertexProvider) FileContent(ctx *schemas.BifrostContext, keys []schemas.Key, request *schemas.BifrostFileContentRequest) (*schemas.BifrostFileContentResponse, *schemas.BifrostError) {
	if len(keys) == 0 {
		return nil, providerUtils.NewBifrostOperationError("no keys provided for Vertex FileContent", nil)
	}
	keys, bucketErr := callerKeysAllowingGCSURI(ctx, keys, request.FileID)
	if bucketErr != nil {
		return nil, bucketErr
	}

	var lastErr *schemas.BifrostError
	for _, key := range keys {
		resp, err := provider.fileContentByKey(ctx, key, request)
		if err == nil {
			return resp, nil
		}
		lastErr = err
		provider.logger.Debug("Vertex FileContent failed for key %s: %v", key.Name, err.Error)
	}
	return nil, lastErr
}

// fileContentByKey downloads the raw bytes of a GCS object for a single key.
func (provider *VertexProvider) fileContentByKey(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostFileContentRequest) (*schemas.BifrostFileContentResponse, *schemas.BifrostError) {
	bucket, objectKey, parseErr := parseGCSURI(request.FileID)
	if parseErr != nil {
		return nil, providerUtils.NewBifrostOperationError(parseErr.Error(), nil)
	}

	authHeader, authErr := provider.gcsGetAuthHeader(key)
	if authErr != nil {
		return nil, providerUtils.NewBifrostOperationError(authErr.Error(), nil)
	}

	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)

	req.SetRequestURI(fmt.Sprintf("%s/b/%s/o/%s?alt=media", gcsStorageBase, url.PathEscape(bucket), gcsEncodeObjectName(objectKey)))
	req.Header.SetMethod(http.MethodGet)
	providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)
	req.Header.Set("Authorization", authHeader)

	startTime := time.Now()
	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	if resp.StatusCode() != fasthttp.StatusOK {
		if resp.StatusCode() == fasthttp.StatusUnauthorized || resp.StatusCode() == fasthttp.StatusForbidden {
			provider.removeVertexClient(key)
		}
		return nil, providerUtils.SetErrorLatency(parseGCSAPIError(resp.Body(), resp.StatusCode(), "content download"), latency)
	}

	// Copy body before deferred ReleaseResponse invalidates the buffer.
	content := make([]byte, len(resp.Body()))
	copy(content, resp.Body())

	contentType := string(resp.Header.Peek("Content-Type"))
	if contentType == "" {
		contentType = "application/octet-stream"
	}

	return &schemas.BifrostFileContentResponse{
		FileID:      request.FileID,
		Content:     content,
		ContentType: contentType,
		ExtraFields: schemas.BifrostResponseExtraFields{
			Latency: time.Since(startTime).Milliseconds(),
		},
	}, nil
}

// vertexCountTokensUnsupportedFields lists generateContent fields that Vertex's
// CountTokensRequest does not define, and which it rejects with a 400.
var vertexCountTokensUnsupportedFields = []string{
	"toolConfig",
	"safetySettings",
	"cachedContent",
	"serviceTier",
	"labels",
}

// stripVertexCountTokensUnsupportedFields drops fields the countTokens endpoint rejects.
// systemInstruction, tools and generationConfig are supported there and must survive —
// they contribute to the token count.
func stripVertexCountTokensUnsupportedFields(jsonBody []byte) []byte {
	if len(jsonBody) == 0 {
		return jsonBody
	}

	out := jsonBody
	for _, field := range vertexCountTokensUnsupportedFields {
		if updated, err := providerUtils.DeleteJSONField(out, field); err == nil {
			out = updated
		}
	}
	return out
}

// setAnthropicBetaHeader sends the filtered betas as anthropic-beta, the only place Vertex reads them.
func (provider *VertexProvider) setAnthropicBetaHeader(ctx *schemas.BifrostContext, req *fasthttp.Request) {
	if betaHeaders := anthropic.FilterBetaHeadersForProvider(anthropic.MergeBetaHeaders(ctx, provider.networkConfig.ExtraHeaders), schemas.Vertex, provider.networkConfig.BetaHeaderOverrides); len(betaHeaders) > 0 {
		req.Header.Set(anthropic.AnthropicBetaHeader, strings.Join(betaHeaders, ","))
	} else {
		req.Header.Del(anthropic.AnthropicBetaHeader)
	}
}

// countTokensRequestBody builds the body a token count sends for request: the Anthropic count body
// for a Claude model, otherwise the generateContent body (a raw body normalized) without the
// fields countTokens refuses. URL sources are left as request holds them; CountTokens inlines them
// first, and key selection (selectionRequestBody) builds the body without fetching anything.
func (provider *VertexProvider) countTokensRequestBody(ctx *schemas.BifrostContext, request *schemas.BifrostResponsesRequest) (jsonBody []byte, bifrostErr *schemas.BifrostError) {
	if schemas.IsAnthropicModelFamily(ctx, request.Model) {
		jsonBody, bifrostErr = anthropic.BuildAnthropicResponsesRequestBody(ctx, request, anthropic.AnthropicRequestBuildConfig{
			Provider:                  schemas.Vertex,
			Model:                     request.Model,
			IsCountTokens:             true,
			BetaHeaderOverrides:       provider.networkConfig.BetaHeaderOverrides,
			ProviderExtraHeaders:      provider.networkConfig.ExtraHeaders,
			ValidateTools:             true,
			ShouldSendBackRawRequest:  provider.sendBackRawRequest,
			ShouldSendBackRawResponse: provider.sendBackRawResponse,
		})
		if bifrostErr != nil {
			return nil, bifrostErr
		}
		return jsonBody, nil
	}
	jsonBody, bifrostErr = providerUtils.CheckContextAndGetRequestBody(
		ctx,
		request,
		func() (*gemini.GeminiGenerationRequest, error) {
			return gemini.ToGeminiResponsesRequestWithImageURLSchemes(ctx, request, geminiImageURLSchemes...)
		},
	)
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	if rawBody, ok := ctx.Value(schemas.BifrostContextKeyUseRawRequestBody).(bool); ok && rawBody {
		jsonBody = gemini.NormalizeRawGenerateContentRequestForCompatibility(ctx, jsonBody, provider.GetProviderKey(), request.Model)
	}

	// Skip field-stripping when large payload mode is active: jsonBody is nil
	// and the raw body will stream directly from the ingress reader.
	if jsonBody != nil {
		jsonBody = stripVertexCountTokensUnsupportedFields(jsonBody)
	}
	return jsonBody, nil
}

// CountTokens counts the number of tokens in the provided content using Vertex AI's countTokens endpoint.
// Supports Gemini models with both text and image content.
func (provider *VertexProvider) CountTokens(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostResponsesRequest) (*schemas.BifrostCountTokensResponse, *schemas.BifrostError) {
	var (
		jsonBody   []byte
		bifrostErr *schemas.BifrostError
	)

	// Resolve URL sources the target model family cannot read for itself: http(s) is
	// downloaded for both families (Vertex's own crawler rejects forwarded URLs), while a
	// gs:// URI is forwarded to Gemini as fileData.fileUri and read from Cloud Storage for
	// Claude, which accepts base64 sources only. See classifyURLSource.
	if err := provider.inlineDocumentURLsResponses(ctx, key, request); err != nil {
		return nil, inlineURLSourcesError("failed to inline document URLs for vertex", err)
	}
	jsonBody, bifrostErr = provider.countTokensRequestBody(ctx, request)
	if bifrostErr != nil {
		return nil, bifrostErr
	}
	if refusal := callerBodyGCSRefusal(ctx, key, jsonBody); refusal != nil {
		return nil, refusal
	}

	projectID := resolveVertexProjectID(ctx, key)
	if projectID == "" {
		return nil, providerUtils.NewConfigurationError("project ID is not set")
	}

	region := resolveVertexRegion(ctx, key)
	if region == "" {
		return nil, providerUtils.NewConfigurationError("region is not set in key config")
	}

	authQuery := ""
	var completeURL string

	if schemas.IsAnthropicModelFamily(ctx, request.Model) {
		// Use model-aware host based on request.Model, but URL path uses "count-tokens"
		forceSingleRegion := resolveVertexForceSingleRegion(ctx, key)
		effectiveRegion := getVertexEffectiveRegion(region, request.Model, forceSingleRegion)
		baseURL := getVertexModelAwareAPIBaseURL(region, "v1", request.Model, forceSingleRegion, provider.logger)
		completeURL = fmt.Sprintf("%s/projects/%s/locations/%s/publishers/%s/models/%s%s", baseURL, projectID, effectiveRegion, "anthropic", "count-tokens", ":rawPredict")
	} else if schemas.IsGeminiModelFamily(ctx, request.Model) || schemas.IsAllDigitsASCII(request.Model) || schemas.IsGemmaModelFamily(ctx, request.Model) {
		if key.Value.GetValue() != "" {
			authQuery = fmt.Sprintf("key=%s", url.QueryEscape(key.Value.GetValue()))
		}

		projectNumber := resolveVertexProjectNumber(ctx, key)
		if schemas.IsAllDigitsASCII(request.Model) && projectNumber == "" {
			return nil, providerUtils.NewConfigurationError("project number is not set for fine-tuned models")
		}

		completeURL = getCompleteURLForGeminiEndpoint(request.Model, region, projectID, projectNumber, ":countTokens")
	}

	if completeURL == "" {
		return nil, providerUtils.NewConfigurationError(fmt.Sprintf("count tokens is not supported for model: %s", request.Model))
	}

	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	respOwned := true
	defer func() {
		if respOwned {
			fasthttp.ReleaseResponse(resp)
		}
	}()

	req.Header.SetMethod(http.MethodPost)
	req.Header.SetContentType("application/json")
	providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, []string{anthropic.AnthropicBetaHeader})
	if schemas.IsAnthropicModelFamily(ctx, request.Model) {
		provider.setAnthropicBetaHeader(ctx, req)
	}

	if authQuery != "" {
		completeURL = fmt.Sprintf("%s?%s", completeURL, authQuery)
	} else {
		tokenSource, err := provider.getAuthTokenSource(key)
		if err != nil {
			return nil, providerUtils.NewBifrostOperationError("error creating auth token source", err)
		}
		token, err := tokenSource.Token()
		if err != nil {
			return nil, providerUtils.NewBifrostOperationError("error getting token", err)
		}
		req.Header.Set("Authorization", "Bearer "+token.AccessToken)
	}

	req.SetRequestURI(completeURL)
	usedLargePayloadBody := providerUtils.ApplyLargePayloadRequestBody(ctx, req)
	if !usedLargePayloadBody {
		req.SetBody(jsonBody)
	}

	// Make the request with optional large response streaming
	activeClient := providerUtils.PrepareResponseStreaming(ctx, provider.client, resp)
	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, activeClient, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, providerUtils.EnrichError(ctx, bifrostErr, jsonBody, nil, provider.sendBackRawRequest, provider.sendBackRawResponse)
	}
	if usedLargePayloadBody {
		providerUtils.DrainLargePayloadRemainder(ctx)
	}
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, providerUtils.ExtractProviderResponseHeaders(resp))

	if resp.StatusCode() != fasthttp.StatusOK {
		providerUtils.MaterializeStreamErrorBody(ctx, resp)
		if resp.StatusCode() == fasthttp.StatusUnauthorized || resp.StatusCode() == fasthttp.StatusForbidden {
			provider.removeVertexClient(key)
		}
		return nil, providerUtils.EnrichError(ctx, parseVertexError(resp), jsonBody, nil, provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
	}

	responseBody, isLargeResp, decodeErr := providerUtils.FinalizeResponseWithLargeDetection(ctx, resp, provider.logger)
	if decodeErr != nil {
		return nil, providerUtils.EnrichError(ctx, decodeErr, jsonBody, nil, provider.sendBackRawRequest, provider.sendBackRawResponse)
	}
	if isLargeResp {
		respOwned = false
		return &schemas.BifrostCountTokensResponse{
			ExtraFields: schemas.BifrostResponseExtraFields{
				Latency:                 latency.Milliseconds(),
				ProviderResponseHeaders: providerUtils.ExtractProviderResponseHeaders(resp),
			},
		}, nil
	}

	if schemas.IsAnthropicModelFamily(ctx, request.Model) {
		anthropicResponse := &anthropic.AnthropicCountTokensResponse{}

		rawRequest, rawResponse, bifrostErr := providerUtils.HandleProviderResponse(responseBody, anthropicResponse, jsonBody, providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest), providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse))
		if bifrostErr != nil {
			return nil, providerUtils.EnrichError(ctx, bifrostErr, jsonBody, responseBody, provider.sendBackRawRequest, provider.sendBackRawResponse)
		}

		response := anthropicResponse.ToBifrostCountTokensResponse(request.Model)
		response.ExtraFields.Latency = latency.Milliseconds()
		response.ExtraFields.ProviderResponseHeaders = providerUtils.ExtractProviderResponseHeaders(resp)

		if providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest) {
			response.ExtraFields.RawRequest = rawRequest
		}

		if providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse) {
			response.ExtraFields.RawResponse = rawResponse
		}

		return response, nil
	}

	vertexResponse := VertexCountTokensResponse{}

	rawRequest, rawResponse, bifrostErr := providerUtils.HandleProviderResponse(responseBody, &vertexResponse, jsonBody, providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest), providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse))
	if bifrostErr != nil {
		return nil, providerUtils.EnrichError(ctx, bifrostErr, jsonBody, responseBody, provider.sendBackRawRequest, provider.sendBackRawResponse)
	}

	response := vertexResponse.ToBifrostCountTokensResponse(request.Model)
	response.ExtraFields.Latency = latency.Milliseconds()
	response.ExtraFields.ProviderResponseHeaders = providerUtils.ExtractProviderResponseHeaders(resp)

	if providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest) {
		response.ExtraFields.RawRequest = rawRequest
	}

	if providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse) {
		response.ExtraFields.RawResponse = rawResponse
	}

	return response, nil
}

// ModelRetrieve is not supported by the Vertex provider.
func (provider *VertexProvider) ModelRetrieve(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostModelRetrieveRequest) (*schemas.BifrostModelRetrieveResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.ModelRetrieveRequest, provider.GetProviderKey())
}

// Compaction is served for openai publisher models only; Gemini and Claude have no compact endpoint on Vertex.
func (provider *VertexProvider) Compaction(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostCompactionRequest) (*schemas.BifrostCompactionResponse, *schemas.BifrostError) {
	if request != nil && isOpenAIPublisherModel(ctx, request.Model) {
		return provider.openAIPublisherCompaction(ctx, key, request)
	}
	return nil, providerUtils.NewUnsupportedOperationError(schemas.CompactionRequest, provider.GetProviderKey())
}

// ContainerCreate is not supported by the Vertex provider.
func (provider *VertexProvider) ContainerCreate(_ *schemas.BifrostContext, _ schemas.Key, _ *schemas.BifrostContainerCreateRequest) (*schemas.BifrostContainerCreateResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.ContainerCreateRequest, provider.GetProviderKey())
}

// ContainerList is not supported by the Vertex provider.
func (provider *VertexProvider) ContainerList(_ *schemas.BifrostContext, _ []schemas.Key, _ *schemas.BifrostContainerListRequest) (*schemas.BifrostContainerListResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.ContainerListRequest, provider.GetProviderKey())
}

// ContainerRetrieve is not supported by the Vertex provider.
func (provider *VertexProvider) ContainerRetrieve(_ *schemas.BifrostContext, _ []schemas.Key, _ *schemas.BifrostContainerRetrieveRequest) (*schemas.BifrostContainerRetrieveResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.ContainerRetrieveRequest, provider.GetProviderKey())
}

// ContainerDelete is not supported by the Vertex provider.
func (provider *VertexProvider) ContainerDelete(_ *schemas.BifrostContext, _ []schemas.Key, _ *schemas.BifrostContainerDeleteRequest) (*schemas.BifrostContainerDeleteResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.ContainerDeleteRequest, provider.GetProviderKey())
}

// ContainerFileCreate is not supported by the Vertex provider.
func (provider *VertexProvider) ContainerFileCreate(_ *schemas.BifrostContext, _ schemas.Key, _ *schemas.BifrostContainerFileCreateRequest) (*schemas.BifrostContainerFileCreateResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.ContainerFileCreateRequest, provider.GetProviderKey())
}

// ContainerFileList is not supported by the Vertex provider.
func (provider *VertexProvider) ContainerFileList(_ *schemas.BifrostContext, _ []schemas.Key, _ *schemas.BifrostContainerFileListRequest) (*schemas.BifrostContainerFileListResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.ContainerFileListRequest, provider.GetProviderKey())
}

// ContainerFileRetrieve is not supported by the Vertex provider.
func (provider *VertexProvider) ContainerFileRetrieve(_ *schemas.BifrostContext, _ []schemas.Key, _ *schemas.BifrostContainerFileRetrieveRequest) (*schemas.BifrostContainerFileRetrieveResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.ContainerFileRetrieveRequest, provider.GetProviderKey())
}

// ContainerFileContent is not supported by the Vertex provider.
func (provider *VertexProvider) ContainerFileContent(_ *schemas.BifrostContext, _ []schemas.Key, _ *schemas.BifrostContainerFileContentRequest) (*schemas.BifrostContainerFileContentResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.ContainerFileContentRequest, provider.GetProviderKey())
}

// ContainerFileDelete is not supported by the Vertex provider.
func (provider *VertexProvider) ContainerFileDelete(_ *schemas.BifrostContext, _ []schemas.Key, _ *schemas.BifrostContainerFileDeleteRequest) (*schemas.BifrostContainerFileDeleteResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.ContainerFileDeleteRequest, provider.GetProviderKey())
}

func (provider *VertexProvider) Passthrough(
	ctx *schemas.BifrostContext,
	key schemas.Key,
	req *schemas.BifrostPassthroughRequest,
) (*schemas.BifrostPassthroughResponse, *schemas.BifrostError) {
	// A stored run created through an alias lives where the alias sent it, which a read of it does not name.
	if resp, bifrostErr, ok := provider.pollInteraction(ctx, key, req); ok {
		return resp, bifrostErr
	}
	return provider.passthroughOnce(ctx, key, req)
}

func (provider *VertexProvider) passthroughOnce(
	ctx *schemas.BifrostContext,
	key schemas.Key,
	req *schemas.BifrostPassthroughRequest,
) (*schemas.BifrostPassthroughResponse, *schemas.BifrostError) {
	projectID := strings.TrimSpace(resolveVertexProjectID(ctx, key))
	if projectID == "" {
		return nil, providerUtils.NewConfigurationError("project ID is not set")
	}

	keyRegion := resolveVertexRegion(ctx, key)
	if keyRegion == "" {
		keyRegion = "global"
	}

	// Model calls stay on v1 as they always have; other resources (interactions) use the client's version.
	apiVersion := "v1"
	if req.APIVersion != "" && req.APIVersion != "v1beta" && !strings.Contains(req.Path, "/models/") {
		apiVersion = req.APIVersion
	}
	baseURL := getVertexAPIBaseURL(keyRegion, apiVersion)

	// Normalize path: remove leading /v1 or /v1/ to avoid duplicate version segments (e.g. /v1/v1/...)
	path := req.Path
	for strings.HasPrefix(path, "/v1/") || path == "/v1" {
		path = strings.TrimPrefix(path, "/v1/")
		path = strings.TrimPrefix(path, "/v1")
		if path != "" && !strings.HasPrefix(path, "/") {
			path = "/" + path
		}
	}

	// Replace region in path with key's configured region (client path may have different region)
	if strings.Contains(path, "/locations/") {
		path = vertexLocationsPathRe.ReplaceAllString(path, "/locations/"+keyRegion)
		if strings.Contains(path, "/projects/") {
			path = vertexProjectsPathRe.ReplaceAllString(path, "/projects/"+projectID)
		}
	} else {
		// add projects/%s/locations/%s/publishers/google to path
		path = fmt.Sprintf("/projects/%s/locations/%s%s", projectID, keyRegion, path)
	}

	requestURL, err := providerUtils.BuildPassthroughURL(baseURL, path, req.RawQuery)
	if err != nil {
		return nil, providerUtils.NewBifrostBadRequestError(err.Error())
	}

	// Only use API key for Google publisher endpoints; Anthropic/Mistral/OpenAPI-style paths require OAuth.
	authQuery := ""
	if key.Value.GetValue() != "" && strings.Contains(path, "publishers/google") {
		authQuery = fmt.Sprintf("key=%s", url.QueryEscape(key.Value.GetValue()))
	}

	// Prepare fasthttp request
	fasthttpReq := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseResponse(resp)
	defer fasthttp.ReleaseRequest(fasthttpReq)

	fasthttpReq.Header.SetMethod(req.Method)

	// If auth query is set, add it to the URL; otherwise use OAuth2
	if authQuery != "" {
		if strings.Contains(requestURL, "?") {
			requestURL += "&" + authQuery
		} else {
			requestURL += "?" + authQuery
		}
	} else {
		tokenSource, err := provider.getAuthTokenSource(key)
		if err != nil {
			provider.removeVertexClient(key)
			return nil, providerUtils.NewBifrostOperationError("error creating auth token source", err)
		}
		token, err := tokenSource.Token()
		if err != nil {
			provider.removeVertexClient(key)
			return nil, providerUtils.NewBifrostOperationError("error getting token", err)
		}
		fasthttpReq.Header.Set("Authorization", "Bearer "+token.AccessToken)
	}

	fasthttpReq.SetRequestURI(requestURL)

	// Set extra headers from provider network config
	providerUtils.SetExtraHeaders(ctx, fasthttpReq, provider.networkConfig.ExtraHeaders, nil)

	// Set safe headers from client request
	for k, v := range req.SafeHeaders {
		if strings.EqualFold(k, "authorization") || strings.EqualFold(k, "proxy-authorization") {
			continue
		}
		fasthttpReq.Header.Set(k, v)
	}

	if len(req.Body) > 0 && strings.Contains(strings.ToLower(string(fasthttpReq.Header.ContentType())), "application/json") {
		// Replace placeholder project/location and expand short-form model names.
		if rewritten, changed := rewritePassthroughBody(req.Body, projectID, keyRegion); changed {
			fasthttpReq.SetBodyRaw(rewritten)
		} else {
			fasthttpReq.SetBody(req.Body)
		}
	} else if len(req.Body) > 0 {
		fasthttpReq.SetBody(req.Body)
	}

	// Execute request
	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, fasthttpReq, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	// Remove client from pool for authentication/authorization errors
	if resp.StatusCode() == fasthttp.StatusUnauthorized || resp.StatusCode() == fasthttp.StatusForbidden {
		provider.removeVertexClient(key)
	}

	headers := providerUtils.ExtractPassthroughProviderResponseHeaders(resp)
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, headers)

	body, err := providerUtils.CheckAndDecodeBody(resp)
	if err != nil {
		return nil, providerUtils.NewBifrostOperationError("failed to decode response body", err)
	}

	var passthroughUsage *schemas.BifrostPassthroughUsage
	var servedModel string
	var providerJob *schemas.BifrostPassthroughJob
	if resp.StatusCode() >= 200 && resp.StatusCode() < 300 {
		switch PassthroughWireFormat(req.Path) {
		case schemas.Anthropic:
			passthroughUsage = anthropic.ExtractAnthropicMessagesUsage(body)
		case schemas.Mistral:
			passthroughUsage = openai.ExtractOAIChatUsage(body)
		case schemas.OpenAI:
			passthroughUsage = openai.ExtractOpenAIPassthroughUsage(req.Method, req.Path, req.Body, body)
		default:
			if gemini.IsInteractionsPassthroughPath(req.Path) {
				passthroughUsage, servedModel, providerJob = gemini.InteractionsPassthroughResult(req, body)
			} else {
				passthroughUsage = gemini.ExtractGeminiPassthroughUsage(req.Path, req.Body, body)
			}
		}
	}

	bifrostResponse := &schemas.BifrostPassthroughResponse{
		StatusCode: resp.StatusCode(),
		Headers:    headers,
		Body:       body,
		ExtraFields: schemas.BifrostResponseExtraFields{
			Latency:                 latency.Milliseconds(),
			ProviderResponseHeaders: headers,
			PassthroughPath:         req.Path,
			RawRequest:              req.Body,
		},
		PassthroughUsage: passthroughUsage,
		ServedModel:      servedModel,
		ProviderJob:      providerJob,
	}

	return bifrostResponse, nil
}

func (provider *VertexProvider) PassthroughStream(
	ctx *schemas.BifrostContext,
	postHookRunner schemas.PostHookRunner,
	postHookSpanFinalizer func(context.Context),
	key schemas.Key,
	req *schemas.BifrostPassthroughRequest,
) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	projectID := strings.TrimSpace(resolveVertexProjectID(ctx, key))
	if projectID == "" {
		return nil, providerUtils.NewConfigurationError("project ID is not set")
	}

	keyRegion := resolveVertexRegion(ctx, key)
	if keyRegion == "" {
		keyRegion = "global"
	}

	apiVersion := "v1"
	if req.APIVersion != "" && req.APIVersion != "v1beta" && !strings.Contains(req.Path, "/models/") {
		apiVersion = req.APIVersion
	}
	baseURL := getVertexAPIBaseURL(keyRegion, apiVersion)

	// Normalize path: remove leading /v1 or /v1/ to avoid duplicate version segments.
	path := req.Path
	for strings.HasPrefix(path, "/v1/") || path == "/v1" {
		path = strings.TrimPrefix(path, "/v1/")
		path = strings.TrimPrefix(path, "/v1")
		if path != "" && !strings.HasPrefix(path, "/") {
			path = "/" + path
		}
	}

	// Replace region and project in path with key's configured values.
	if strings.Contains(path, "/locations/") {
		path = vertexLocationsPathRe.ReplaceAllString(path, "/locations/"+keyRegion)
		if strings.Contains(path, "/projects/") {
			path = vertexProjectsPathRe.ReplaceAllString(path, "/projects/"+projectID)
		}
	} else {
		path = fmt.Sprintf("/projects/%s/locations/%s%s", projectID, keyRegion, path)
	}

	requestURL, err := providerUtils.BuildPassthroughURL(baseURL, path, req.RawQuery)
	if err != nil {
		return nil, providerUtils.NewBifrostBadRequestError(err.Error())
	}

	fasthttpReq := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	resp.StreamBody = true
	defer fasthttp.ReleaseRequest(fasthttpReq)

	fasthttpReq.Header.SetMethod(req.Method)

	// Only use API key for Google publisher endpoints; Anthropic/Mistral/OpenAPI-style paths require OAuth.
	authQuery := ""
	if key.Value.GetValue() != "" && strings.Contains(path, "publishers/google") {
		authQuery = fmt.Sprintf("key=%s", url.QueryEscape(key.Value.GetValue()))
	}

	if authQuery != "" {
		if strings.Contains(requestURL, "?") {
			requestURL += "&" + authQuery
		} else {
			requestURL += "?" + authQuery
		}
	} else {
		tokenSource, err := provider.getAuthTokenSource(key)
		if err != nil {
			provider.removeVertexClient(key)
			providerUtils.ReleaseStreamingResponse(ctx, resp)
			return nil, providerUtils.NewBifrostOperationError("error creating auth token source", err)
		}
		token, err := tokenSource.Token()
		if err != nil {
			provider.removeVertexClient(key)
			providerUtils.ReleaseStreamingResponse(ctx, resp)
			return nil, providerUtils.NewBifrostOperationError("error getting token", err)
		}
		fasthttpReq.Header.Set("Authorization", "Bearer "+token.AccessToken)
	}

	fasthttpReq.SetRequestURI(requestURL)

	providerUtils.SetExtraHeaders(ctx, fasthttpReq, provider.networkConfig.ExtraHeaders, nil)

	for k, v := range req.SafeHeaders {
		if strings.EqualFold(k, "authorization") || strings.EqualFold(k, "proxy-authorization") {
			continue
		}
		fasthttpReq.Header.Set(k, v)
	}

	if len(req.Body) > 0 && strings.Contains(strings.ToLower(string(fasthttpReq.Header.ContentType())), "application/json") {
		body := req.Body
		if withUsage, changed := vertexPassthroughStreamBody(req.Method, path, body); changed {
			body = withUsage
		}
		if rewritten, changed := rewritePassthroughBody(body, projectID, keyRegion); changed {
			fasthttpReq.SetBodyRaw(rewritten)
		} else {
			fasthttpReq.SetBody(body)
		}
	} else if len(req.Body) > 0 {
		fasthttpReq.SetBody(req.Body)
	}

	activeClient := providerUtils.PrepareResponseStreaming(ctx, provider.streamingClient, resp)
	startTime := time.Now()
	err = providerUtils.DoStreamingRequest(ctx, activeClient, fasthttpReq, resp)
	latency := time.Since(startTime)
	if err != nil {
		providerUtils.ReleaseStreamingResponse(ctx, resp)
		if errors.Is(err, context.Canceled) {
			return nil, providerUtils.SetErrorLatency(&schemas.BifrostError{
				IsBifrostError: false,
				Error: &schemas.ErrorField{
					Type:    schemas.Ptr(schemas.RequestCancelled),
					Message: schemas.ErrRequestCancelled,
					Error:   err,
				},
			}, latency)
		}
		if errors.Is(err, fasthttp.ErrTimeout) || errors.Is(err, context.DeadlineExceeded) {
			return nil, providerUtils.SetErrorLatency(providerUtils.NewBifrostTimeoutError(schemas.ErrProviderRequestTimedOut, err), latency)
		}
		// Request failed before the first response byte (server closed an idle/pooled connection,
		// broken pipe, connection refused, DNS failure, etc.). Surface as a retriable upstream
		// connection error (502) so executeRequestWithRetries honors max_retries, matching the
		// non-streaming path - see https://github.com/maximhq/bifrost/issues/4496.
		return nil, providerUtils.SetErrorLatency(providerUtils.NewBifrostUpstreamConnectionError(schemas.ErrProviderDoRequest, err), latency)
	}

	if resp.StatusCode() == fasthttp.StatusUnauthorized || resp.StatusCode() == fasthttp.StatusForbidden {
		provider.removeVertexClient(key)
	}

	headers := providerUtils.ExtractPassthroughProviderResponseHeaders(resp)
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, headers)

	bodyStream := resp.BodyStream()
	if bodyStream == nil {
		providerUtils.ReleaseStreamingResponse(ctx, resp)
		return nil, providerUtils.NewBifrostOperationError(
			"provider returned an empty stream body",
			fmt.Errorf("provider returned an empty stream body"))
	}

	providerUtils.SetStreamIdleTimeoutIfEmpty(ctx, provider.networkConfig.StreamIdleTimeoutInSeconds)

	// Anthropic on Vertex streams Anthropic Messages events, so usage is merged across
	// by the Anthropic accumulator instead of the Gemini parser.
	hasUsage := gemini.HasGeminiPassthroughUsage
	observe := func(event []byte) *schemas.BifrostPassthroughUsage {
		return gemini.ExtractGeminiPassthroughUsage(req.Path, req.Body, event)
	}
	var finalize func(*schemas.BifrostPassthroughResponse)
	switch PassthroughWireFormat(req.Path) {
	case schemas.Anthropic:
		messagesUsage := &anthropic.AnthropicPassthroughStreamUsage{}
		hasUsage = anthropic.HasAnthropicPassthroughUsage
		observe = messagesUsage.ObserveEvent
	case schemas.Mistral:
		hasUsage = openai.HasOpenAIPassthroughUsage
		observe = func(event []byte) *schemas.BifrostPassthroughUsage {
			return openai.ExtractOAIChatUsage(event)
		}
	case schemas.OpenAI:
		hasUsage = openai.HasOpenAIPassthroughUsage
		observe = func(event []byte) *schemas.BifrostPassthroughUsage {
			return openai.ExtractOpenAIPassthroughUsage(req.Method, req.Path, req.Body, event)
		}
	default:
		if gemini.IsInteractionsPassthroughPath(req.Path) {
			observer := gemini.NewInteractionsStreamObserver(req)
			observe, finalize = observer.Observe, observer.Finalize
			hasUsage = gemini.HasInteractionsStreamInfo
		}
	}

	return providerUtils.StreamPassthrough(
		ctx, postHookRunner, postHookSpanFinalizer, resp, bodyStream,
		providerUtils.PassthroughStreamParams{
			StatusCode:          resp.StatusCode(),
			Headers:             headers,
			Path:                req.Path,
			RawRequest:          req.Body,
			CancellationBody:    providerUtils.PassthroughJSONBody(fasthttpReq, req.Body),
			StartTime:           time.Now(),
			UseTerminalDetector: true,
			Logger:              provider.logger,
			HasUsage:            hasUsage,
			Observe:             observe,
			Finalize:            finalize,
		},
	), nil
}
