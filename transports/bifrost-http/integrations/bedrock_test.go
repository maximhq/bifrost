package integrations

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream"
	"github.com/bytedance/sonic"
	"github.com/fasthttp/router"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/providers/bedrock"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/maximhq/bifrost/framework/modelcatalog"
	"github.com/maximhq/bifrost/framework/modelcatalog/datasheet"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/valyala/fasthttp"
)

func TestDocumentCitationsConverseRouteRoundTrip(t *testing.T) {
	for _, route := range []RouteConfig{
		createBedrockConverseRouteConfig("/bedrock", &mockHandlerStore{}),
		createBedrockConverseStreamRouteConfig("/bedrock", &mockHandlerStore{}),
	} {
		t.Run(route.Path, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			in := &bedrock.BedrockConverseRequest{ModelID: "global.anthropic.claude-haiku-5-5"}
			require.NoError(t, sonic.Unmarshal([]byte(`{"messages":[{"role":"user","content":[{"document":{"name":"pack","source":{"content":[{"text":"Budget: $4.2M."}]},"citations":{"enabled":true}}},{"text":"Cite it."}]}]}`), in))
			req, err := route.RequestConverter(ctx, in)
			require.NoError(t, err)
			req.ResponsesRequest.Params.Reasoning = &schemas.ResponsesParametersReasoning{Effort: schemas.Ptr("none")}
			req.ResponsesRequest.Params.MaxOutputTokens = schemas.Ptr(128)
			out, err := bedrock.ToBedrockResponsesRequest(ctx, req.ResponsesRequest)
			require.NoError(t, err)
			wire, err := providerUtils.MarshalSorted(out)
			require.NoError(t, err)
			require.Equal(t, "Budget: $4.2M.", gjson.GetBytes(wire, "messages.0.content.0.document.source.content.0.text").Str)
			require.True(t, gjson.GetBytes(wire, "messages.0.content.0.document.citations.enabled").Bool())
		})
	}
}

// mockHandlerStore implements lib.HandlerStore for testing
type mockHandlerStore struct {
	headerMatcher              *lib.HeaderMatcher
	availableProviders         []schemas.ModelProvider
	mcpHeaderCombinedAllowlist schemas.WhiteList
	modelCatalog               *modelcatalog.ModelCatalog
	customProviders            map[schemas.ModelProvider]mockCustomProvider
}

// mockCustomProvider is what GetCustomProviderPassthrough reports for one custom provider.
type mockCustomProvider struct {
	base        schemas.ModelProvider
	passthrough bool
}

func (m *mockHandlerStore) GetHeaderMatcher() *lib.HeaderMatcher {
	return m.headerMatcher
}

func (m *mockHandlerStore) GetStreamChunkInterceptor() lib.StreamChunkInterceptor {
	return nil
}

func (m *mockHandlerStore) GetAsyncJobExecutor() *logstore.AsyncJobExecutor {
	return nil
}

func (m *mockHandlerStore) GetAsyncJobResultTTL() int {
	return 3600
}

func (m *mockHandlerStore) GetSharedTables() *lib.SharedTables {
	return nil
}

func (m *mockHandlerStore) GetMCPHeaderCombinedAllowlist() schemas.WhiteList {
	return m.mcpHeaderCombinedAllowlist
}

func (m *mockHandlerStore) ShouldAllowPerRequestStorageOverride() bool {
	return false
}

func (m *mockHandlerStore) ShouldAllowPerRequestRawOverride() bool {
	return false
}

func (m *mockHandlerStore) ShouldAllowDirectKeys() bool {
	return false
}

func (m *mockHandlerStore) ShouldSendExtraFieldsInHeaders() bool {
	return false
}

func (m *mockHandlerStore) ShouldCaptureClientIP() bool {
	return false
}

func (m *mockHandlerStore) IsProviderConfigured(provider schemas.ModelProvider) bool {
	for _, p := range m.availableProviders {
		if p == provider {
			return true
		}
	}
	return false
}

func (m *mockHandlerStore) GetCustomProviderPassthrough(provider schemas.ModelProvider) (schemas.ModelProvider, bool, bool) {
	custom, ok := m.customProviders[provider]
	return custom.base, custom.passthrough, ok
}

func (m *mockHandlerStore) GetMCPExternalServerURL() string {
	return ""
}

func (m *mockHandlerStore) GetMCPExternalClientURL() string {
	return ""
}

func (m *mockHandlerStore) GetModelCatalog() *modelcatalog.ModelCatalog {
	return m.modelCatalog
}

// Ensure mockHandlerStore implements lib.HandlerStore
var _ lib.HandlerStore = (*mockHandlerStore)(nil)

func TestGenericRouter_ModelCatalogMarksDeprecatedListModels(t *testing.T) {
	pricingPath := filepath.Join(t.TempDir(), "pricing.json")
	pricingJSON := []byte(`{
		"deprecated-model": {"provider":"openai","mode":"chat","base_model":"deprecated-model","is_deprecated":true},
		"current-model": {"provider":"openai","mode":"chat","base_model":"current-model"}
	}`)
	require.NoError(t, os.WriteFile(pricingPath, pricingJSON, 0o600))
	ds := datasheetForTest(t, nil, nil, datasheet.Config{URL: "file://" + pricingPath})
	require.NoError(t, ds.LoadFromURLIntoMemory(t.Context()))
	router := NewGenericRouter(nil, &mockHandlerStore{modelCatalog: catalogWithDatasheetForTest(t, ds)}, nil, nil, nil, nil)
	resp := &schemas.BifrostListModelsResponse{Data: []schemas.Model{
		{ID: "openai/deprecated-model"},
		{ID: "openai/current-model"},
		{ID: "openai/provider-deprecated", IsDeprecated: true},
	}}

	router.modelCatalog().EnrichListModelsResponse(resp)

	// No models are removed; deprecated ones are flagged instead.
	require.Len(t, resp.Data, 3)
	byID := map[string]schemas.Model{}
	for _, m := range resp.Data {
		byID[m.ID] = m
	}
	assert.True(t, byID["openai/deprecated-model"].IsDeprecated)
	assert.False(t, byID["openai/current-model"].IsDeprecated)
	assert.True(t, byID["openai/provider-deprecated"].IsDeprecated)
}

func Test_parseS3URI(t *testing.T) {
	tests := []struct {
		name       string
		uri        string
		wantBucket string
		wantKey    string
	}{
		{
			name:       "full S3 URI with key",
			uri:        "s3://my-bucket/path/to/file.jsonl",
			wantBucket: "my-bucket",
			wantKey:    "path/to/file.jsonl",
		},
		{
			name:       "S3 URI with bucket only",
			uri:        "s3://my-bucket/",
			wantBucket: "my-bucket",
			wantKey:    "",
		},
		{
			name:       "S3 URI with bucket no trailing slash",
			uri:        "s3://my-bucket",
			wantBucket: "my-bucket",
			wantKey:    "",
		},
		{
			name:       "plain bucket name",
			uri:        "my-bucket",
			wantBucket: "my-bucket",
			wantKey:    "",
		},
		{
			name:       "S3 URI with nested key",
			uri:        "s3://bucket-name/folder1/folder2/file.txt",
			wantBucket: "bucket-name",
			wantKey:    "folder1/folder2/file.txt",
		},
		{
			name:       "empty string",
			uri:        "",
			wantBucket: "",
			wantKey:    "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotBucket, gotKey := parseS3URI(tt.uri)
			assert.Equal(t, tt.wantBucket, gotBucket, "bucket mismatch")
			assert.Equal(t, tt.wantKey, gotKey, "key mismatch")
		})
	}
}

func Test_createBedrockRouteConfigs(t *testing.T) {
	handlerStore := &mockHandlerStore{}
	routes := CreateBedrockRouteConfigs("/bedrock", handlerStore)

	assert.Len(t, routes, 6, "should have 6 bedrock routes")

	expectedRoutes := []struct {
		path   string
		method string
	}{
		{"/bedrock/model/{modelId}/converse", "POST"},
		{"/bedrock/model/{modelId}/converse-stream", "POST"},
		{"/bedrock/model/{modelId}/invoke-with-response-stream", "POST"},
		{"/bedrock/model/{modelId}/invoke", "POST"},
		{"/bedrock/rerank", "POST"},
		{"/bedrock/model/{modelId}/count-tokens", "POST"},
	}

	for i, expected := range expectedRoutes {
		assert.Equal(t, expected.path, routes[i].Path, "route %d path mismatch", i)
		assert.Equal(t, expected.method, routes[i].Method, "route %d method mismatch", i)
		assert.Equal(t, RouteConfigTypeBedrock, routes[i].Type, "route %d type mismatch", i)
		assert.NotNil(t, routes[i].GetRequestTypeInstance, "route %d GetRequestTypeInstance should not be nil", i)
		assert.NotNil(t, routes[i].ErrorConverter, "route %d ErrorConverter should not be nil", i)
	}
}

func Test_createBedrockConverseRouteConfig(t *testing.T) {
	handlerStore := &mockHandlerStore{}
	route := createBedrockConverseRouteConfig("/bedrock", handlerStore)

	assert.Equal(t, "/bedrock/model/{modelId}/converse", route.Path)
	assert.Equal(t, "POST", route.Method)
	assert.Equal(t, RouteConfigTypeBedrock, route.Type)
	assert.NotNil(t, route.GetRequestTypeInstance)
	assert.NotNil(t, route.RequestConverter)
	assert.NotNil(t, route.ResponsesResponseConverter)
	assert.NotNil(t, route.ErrorConverter)
	assert.NotNil(t, route.PreCallback)

	// Verify request instance type
	reqInstance := route.GetRequestTypeInstance(context.Background())
	_, ok := reqInstance.(*bedrock.BedrockConverseRequest)
	assert.True(t, ok, "GetRequestTypeInstance should return *bedrock.BedrockConverseRequest")
}

func Test_createBedrockConverseStreamRouteConfig(t *testing.T) {
	handlerStore := &mockHandlerStore{}
	route := createBedrockConverseStreamRouteConfig("/bedrock", handlerStore)

	assert.Equal(t, "/bedrock/model/{modelId}/converse-stream", route.Path)
	assert.Equal(t, "POST", route.Method)
	assert.Equal(t, RouteConfigTypeBedrock, route.Type)
	assert.NotNil(t, route.StreamConfig)
	assert.NotNil(t, route.StreamConfig.ErrorConverter)
	assert.NotNil(t, route.StreamConfig.ResponsesStreamResponseConverter)

	// Verify request instance type
	reqInstance := route.GetRequestTypeInstance(context.Background())
	_, ok := reqInstance.(*bedrock.BedrockConverseRequest)
	assert.True(t, ok, "GetRequestTypeInstance should return *bedrock.BedrockConverseRequest")
}

func Test_createBedrockInvokeRouteConfig(t *testing.T) {
	handlerStore := &mockHandlerStore{}
	route := createBedrockInvokeRouteConfig("/bedrock", handlerStore)

	assert.Equal(t, "/bedrock/model/{modelId}/invoke", route.Path)
	assert.Equal(t, "POST", route.Method)
	assert.Equal(t, RouteConfigTypeBedrock, route.Type)
	assert.NotNil(t, route.TextResponseConverter)
	assert.NotNil(t, route.ResponsesResponseConverter)

	// Verify request instance type
	reqInstance := route.GetRequestTypeInstance(context.Background())
	_, ok := reqInstance.(*bedrock.BedrockInvokeRequest)
	assert.True(t, ok, "GetRequestTypeInstance should return *bedrock.BedrockInvokeRequest")
}

func TestBedrockInvokeEmbeddingResponseLangChainCohereAlias(t *testing.T) {
	handlerStore := &mockHandlerStore{}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	response := &schemas.BifrostEmbeddingResponse{
		Model: "cohere.embed-english-v3",
		Data: []schemas.EmbeddingData{
			{
				Index:  0,
				Object: "embedding",
				Embedding: schemas.EmbeddingStruct{
					EmbeddingArray: []float64{0.25, 0.75},
				},
			},
		},
		Object: "list",
	}

	bedrockRoute := createBedrockInvokeRouteConfig("/bedrock", handlerStore)
	bedrockResult, err := bedrockRoute.EmbeddingResponseConverter(ctx, response)
	require.NoError(t, err)
	bedrockJSON, err := json.Marshal(bedrockResult)
	require.NoError(t, err)
	assert.JSONEq(t, `{
		"embeddings":[[0.25,0.75]],
		"response_type":"embeddings_floats"
	}`, string(bedrockJSON), "native Bedrock must retain the AWS Cohere envelope")

	langChainRoute := withLangChainBedrockEmbeddingCompatibility([]RouteConfig{createBedrockInvokeRouteConfig("/langchain", handlerStore)})[0]
	langChainResult, err := langChainRoute.EmbeddingResponseConverter(ctx, response)
	require.NoError(t, err)
	langChainJSON, err := json.Marshal(langChainResult)
	require.NoError(t, err)
	assert.JSONEq(t, `{
		"embedding":[0.25,0.75],
		"embeddings":[[0.25,0.75]],
		"response_type":"embeddings_floats"
	}`, string(langChainJSON), "LangChain needs singular embedding while native clients retain embeddings")
}

func TestBedrockInvokeTypedCohereResponseLangChainAlias(t *testing.T) {
	handlerStore := &mockHandlerStore{}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	response := &schemas.BifrostEmbeddingResponse{
		Model:  "cohere.embed-v4:0",
		Object: "list",
		Data: []schemas.EmbeddingData{
			{
				Index:          0,
				Object:         "embedding",
				Embedding:      schemas.EmbeddingStruct{EmbeddingArray: []float64{0.25, 0.75}},
				EncodingFormat: schemas.EmbeddingEncodingFloat,
			},
			{
				Index:          0,
				Object:         "embedding",
				Embedding:      schemas.EmbeddingStruct{EmbeddingInt8Array: []int8{1, -1}},
				EncodingFormat: schemas.EmbeddingEncodingInt8,
			},
		},
	}

	bedrockRoute := createBedrockInvokeRouteConfig("/bedrock", handlerStore)
	bedrockResult, err := bedrockRoute.EmbeddingResponseConverter(ctx, response)
	require.NoError(t, err)
	bedrockJSON, err := json.Marshal(bedrockResult)
	require.NoError(t, err)
	assert.JSONEq(t, `{
		"response_type":"embeddings_by_type",
		"embeddings":{"float":[[0.25,0.75]],"int8":[[1,-1]]}
	}`, string(bedrockJSON), "native Bedrock must retain the typed AWS envelope")

	langChainRoute := withLangChainBedrockEmbeddingCompatibility([]RouteConfig{createBedrockInvokeRouteConfig("/langchain", handlerStore)})[0]
	result, err := langChainRoute.EmbeddingResponseConverter(ctx, response)
	require.NoError(t, err)
	resultJSON, err := json.Marshal(result)
	require.NoError(t, err)
	assert.JSONEq(t, `{
		"response_type":"embeddings_by_type",
		"embedding":[0.25,0.75],
		"embeddings":{"float":[[0.25,0.75]],"int8":[[1,-1]]}
	}`, string(resultJSON), "the alias must expose the float representation LangChain expects")
}

func TestBedrockInvokeTypedCohereResponseWithoutFloatIsNotAliased(t *testing.T) {
	handlerStore := &mockHandlerStore{}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	response := &schemas.BifrostEmbeddingResponse{
		Model:  "cohere.embed-v4:0",
		Object: "list",
		Data: []schemas.EmbeddingData{
			{
				Index:          0,
				Object:         "embedding",
				Embedding:      schemas.EmbeddingStruct{EmbeddingInt8Array: []int8{1, -1}},
				EncodingFormat: schemas.EmbeddingEncodingInt8,
			},
		},
	}

	// LangChain's BedrockEmbeddings reads a number[] and never requests typed
	// encodings, so an int8-only envelope has nothing meaningful to alias.
	langChainRoute := withLangChainBedrockEmbeddingCompatibility([]RouteConfig{createBedrockInvokeRouteConfig("/langchain", handlerStore)})[0]
	result, err := langChainRoute.EmbeddingResponseConverter(ctx, response)
	require.NoError(t, err)
	resultJSON, err := json.Marshal(result)
	require.NoError(t, err)
	assert.JSONEq(t, `{
		"response_type":"embeddings_by_type",
		"embeddings":{"int8":[[1,-1]]}
	}`, string(resultJSON))
}

func TestBedrockInvokeEmbeddingResponseLangChainLeavesTitanUnchanged(t *testing.T) {
	handlerStore := &mockHandlerStore{}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	response := &schemas.BifrostEmbeddingResponse{
		Model: "amazon.titan-embed-text-v2:0",
		Data: []schemas.EmbeddingData{
			{
				Index:  0,
				Object: "embedding",
				Embedding: schemas.EmbeddingStruct{
					EmbeddingArray: []float64{0.25, 0.75},
				},
			},
		},
		Object: "list",
	}

	langChainRoute := withLangChainBedrockEmbeddingCompatibility([]RouteConfig{createBedrockInvokeRouteConfig("/langchain", handlerStore)})[0]
	result, err := langChainRoute.EmbeddingResponseConverter(ctx, response)
	require.NoError(t, err)
	_, ok := result.(*bedrock.BedrockInvokeEmbeddingResp)
	assert.True(t, ok)
}

func TestBedrockInvokeTypedTitanResponseLangChainLeavesEnvelopeUnchanged(t *testing.T) {
	handlerStore := &mockHandlerStore{}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	response := &schemas.BifrostEmbeddingResponse{
		Model:  "amazon.titan-embed-text-v2:0",
		Object: "list",
		Data: []schemas.EmbeddingData{
			{
				Index:          0,
				Object:         "embedding",
				Embedding:      schemas.EmbeddingStruct{EmbeddingArray: []float64{0.25, 0.75}},
				EncodingFormat: schemas.EmbeddingEncodingFloat,
			},
			{
				Index:          0,
				Object:         "embedding",
				Embedding:      schemas.EmbeddingStruct{EmbeddingInt8Array: []int8{1, 0}},
				EncodingFormat: schemas.EmbeddingEncodingBinary,
			},
		},
	}

	langChainRoute := withLangChainBedrockEmbeddingCompatibility([]RouteConfig{createBedrockInvokeRouteConfig("/langchain", handlerStore)})[0]
	result, err := langChainRoute.EmbeddingResponseConverter(ctx, response)
	require.NoError(t, err)
	resultJSON, err := json.Marshal(result)
	require.NoError(t, err)
	assert.JSONEq(t, `{
		"embedding":[0.25,0.75],
		"embeddingsByType":{"float":[0.25,0.75],"binary":[1,0]},
		"inputTextTokenCount":0
	}`, string(resultJSON), "Titan already carries the singular field AWS defines; the alias must not touch it")
}

func TestBedrockInvokeTypedCohereResponseUsesResolvedModelForAlias(t *testing.T) {
	handlerStore := &mockHandlerStore{}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	response := &schemas.BifrostEmbeddingResponse{
		Object: "list",
		ExtraFields: schemas.BifrostResponseExtraFields{
			ResolvedModelUsed: "cohere.embed-v4:0",
		},
		Data: []schemas.EmbeddingData{
			{
				Index:          0,
				Object:         "embedding",
				Embedding:      schemas.EmbeddingStruct{EmbeddingArray: []float64{0.25, 0.75}},
				EncodingFormat: schemas.EmbeddingEncodingFloat,
			},
		},
	}

	langChainRoute := withLangChainBedrockEmbeddingCompatibility([]RouteConfig{createBedrockInvokeRouteConfig("/langchain", handlerStore)})[0]
	result, err := langChainRoute.EmbeddingResponseConverter(ctx, response)
	require.NoError(t, err)
	resultJSON, err := json.Marshal(result)
	require.NoError(t, err)
	assert.JSONEq(t, `{
		"response_type":"embeddings_by_type",
		"embedding":[0.25,0.75],
		"embeddings":{"float":[[0.25,0.75]]}
	}`, string(resultJSON), "family resolution must fall back to the resolved model")
}

func Test_createBedrockInvokeWithResponseStreamRouteConfig(t *testing.T) {
	handlerStore := &mockHandlerStore{}
	route := createBedrockInvokeWithResponseStreamRouteConfig("/bedrock", handlerStore)

	assert.Equal(t, "/bedrock/model/{modelId}/invoke-with-response-stream", route.Path)
	assert.Equal(t, "POST", route.Method)
	assert.Equal(t, RouteConfigTypeBedrock, route.Type)
	assert.NotNil(t, route.StreamConfig)
	assert.NotNil(t, route.StreamConfig.ErrorConverter)
	assert.NotNil(t, route.StreamConfig.TextStreamResponseConverter)
	assert.NotNil(t, route.StreamConfig.ResponsesStreamResponseConverter)

	// Verify request instance type
	reqInstance := route.GetRequestTypeInstance(context.Background())
	_, ok := reqInstance.(*bedrock.BedrockInvokeRequest)
	assert.True(t, ok, "GetRequestTypeInstance should return *bedrock.BedrockInvokeRequest")
}

func Test_bedrockStreamErrorConverterEncodesEventStreamException(t *testing.T) {
	errType := "PluginDenied"
	statusCode := fasthttp.StatusForbidden
	bifrostErr := &schemas.BifrostError{
		Type:       &errType,
		StatusCode: &statusCode,
		Error: &schemas.ErrorField{
			Message: "blocked by policy",
		},
	}

	converted := bedrockStreamErrorConverter(nil, bifrostErr)
	exception, ok := converted.(*bedrockEventStreamException)
	require.True(t, ok)

	reader := lib.NewSSEStreamReader()
	require.True(t, sendBedrockEventStreamException(reader, eventstream.NewEncoder(), exception, bifrost.NewNoOpLogger()))
	reader.Done()

	body, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.False(t, bytes.HasPrefix(body, []byte("data: ")), "Bedrock streaming errors must not be plain SSE")

	msg, err := eventstream.NewDecoder().Decode(bytes.NewReader(body), nil)
	require.NoError(t, err)
	assert.Equal(t, "exception", eventStreamHeaderString(t, msg.Headers, ":message-type"))
	assert.Equal(t, "PluginDenied", eventStreamHeaderString(t, msg.Headers, ":exception-type"))
	assert.JSONEq(t, `{"__type":"PluginDenied","message":"blocked by policy"}`, string(msg.Payload))
	assert.False(t, strings.Contains(string(body), "data:"), "AWS EventStream bytes must not contain SSE framing")
}

func Test_toBedrockEventStreamExceptionAcceptsBedrockError(t *testing.T) {
	exception, ok := toBedrockEventStreamException(&bedrock.BedrockError{
		Type:    "ValidationException",
		Message: "invalid request",
	})
	require.True(t, ok)

	reader := lib.NewSSEStreamReader()
	require.True(t, sendBedrockEventStreamException(reader, eventstream.NewEncoder(), exception, bifrost.NewNoOpLogger()))
	reader.Done()

	body, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.False(t, bytes.HasPrefix(body, []byte("data: ")), "Bedrock streaming errors must not be plain SSE")

	msg, err := eventstream.NewDecoder().Decode(bytes.NewReader(body), nil)
	require.NoError(t, err)
	assert.Equal(t, "exception", eventStreamHeaderString(t, msg.Headers, ":message-type"))
	assert.Equal(t, "ValidationException", eventStreamHeaderString(t, msg.Headers, ":exception-type"))
	assert.JSONEq(t, `{"__type":"ValidationException","message":"invalid request"}`, string(msg.Payload))
}

func Test_handleStreamingBedrockUnknownErrorResponseFallsBackToEventStreamException(t *testing.T) {
	stream := make(chan *schemas.BifrostStreamChunk, 1)
	statusCode := fasthttp.StatusInternalServerError
	stream <- &schemas.BifrostStreamChunk{
		BifrostError: &schemas.BifrostError{
			StatusCode: &statusCode,
			Error: &schemas.ErrorField{
				Message: "plugin returned an unsupported error envelope",
			},
		},
	}
	close(stream)

	router := NewGenericRouter(nil, &mockHandlerStore{}, nil, nil, nil, bifrost.NewNoOpLogger())
	ctx := &fasthttp.RequestCtx{}
	rec := newCancelRecorder()
	router.handleStreaming(ctx, nil, RouteConfig{
		Type: RouteConfigTypeBedrock,
		StreamConfig: &StreamConfig{
			ErrorConverter: func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
				return map[string]interface{}{
					"unexpected": "shape",
				}
			},
		},
	}, "", stream, rec.cancel)

	body, err := io.ReadAll(ctx.Response.BodyStream())
	require.NoError(t, err)
	require.NotEmpty(t, body)
	require.False(t, bytes.HasPrefix(body, []byte("data: ")), "Bedrock fallback errors must not be plain SSE")

	msg, err := eventstream.NewDecoder().Decode(bytes.NewReader(body), nil)
	require.NoError(t, err)
	assert.Equal(t, "exception", eventStreamHeaderString(t, msg.Headers, ":message-type"))
	assert.Equal(t, "InternalServerException", eventStreamHeaderString(t, msg.Headers, ":exception-type"))
	assert.JSONEq(t, `{"__type":"InternalServerException","message":"An error occurred while processing your request"}`, string(msg.Payload))
	// handleStreaming cancels the request context on every exit path, a clean end-of-stream
	// included, so the client-disconnect watcher goroutine ConvertToBifrostContext started
	// cannot outlive the request (see Test_handleStreaming_RetentionCancelsAndLeavesNoGoroutine).
	// The cancel therefore no longer distinguishes a successful fallback write from a real
	// client disconnect — the frame asserted above is what does: on a disconnect the producer
	// returns early and no InternalServerException is ever written.
	rec.requireCancelled(t, "handleStreaming did not cancel the request context after the stream ended")
}

func eventStreamHeaderString(t *testing.T, headers eventstream.Headers, name string) string {
	t.Helper()
	for _, header := range headers {
		if header.Name == name {
			value, ok := header.Value.Get().(string)
			require.True(t, ok, "%s header must be a string", name)
			return value
		}
	}
	t.Fatalf("missing EventStream header %s", name)
	return ""
}

func Test_createBedrockRerankRouteConfig(t *testing.T) {
	handlerStore := &mockHandlerStore{}
	route := createBedrockRerankRouteConfig("/bedrock", handlerStore)

	assert.Equal(t, "/bedrock/rerank", route.Path)
	assert.Equal(t, "POST", route.Method)
	assert.Equal(t, RouteConfigTypeBedrock, route.Type)
	assert.NotNil(t, route.GetHTTPRequestType)
	assert.Equal(t, schemas.RerankRequest, route.GetHTTPRequestType(nil))
	assert.NotNil(t, route.GetRequestTypeInstance)
	assert.NotNil(t, route.RequestConverter)
	assert.NotNil(t, route.RerankResponseConverter)
	assert.NotNil(t, route.ErrorConverter)
	assert.NotNil(t, route.PreCallback)

	// Verify request instance type
	reqInstance := route.GetRequestTypeInstance(context.Background())
	_, ok := reqInstance.(*bedrock.BedrockRerankRequest)
	assert.True(t, ok, "GetRequestTypeInstance should return *bedrock.BedrockRerankRequest")
}

func Test_createBedrockRerankResponseConverterEmitsBedrockShape(t *testing.T) {
	handlerStore := &mockHandlerStore{}
	route := createBedrockRerankRouteConfig("/bedrock", handlerStore)
	require.NotNil(t, route.RerankResponseConverter)

	resp := &schemas.BifrostRerankResponse{
		Results: []schemas.RerankResult{
			{Index: 1, RelevanceScore: 0.92, Document: &schemas.RerankDocument{Text: "Paris is capital of France"}},
			{Index: 0, RelevanceScore: 0.11, Document: &schemas.RerankDocument{Text: "Berlin is capital of Germany"}},
		},
		Model: "arn:aws:bedrock:us-east-1::foundation-model/cohere.rerank-v3-5:0",
		ExtraFields: schemas.BifrostResponseExtraFields{
			Provider: schemas.Bedrock,
		},
	}

	converted, err := route.RerankResponseConverter(nil, resp)
	require.NoError(t, err)

	bedrockResp, ok := converted.(*bedrock.BedrockRerankResponse)
	require.True(t, ok, "converter should emit *bedrock.BedrockRerankResponse")
	require.Len(t, bedrockResp.Results, 2)
	assert.Equal(t, 1, bedrockResp.Results[0].Index)
	assert.InDelta(t, 0.92, bedrockResp.Results[0].RelevanceScore, 1e-9)
	require.NotNil(t, bedrockResp.Results[0].Document)
	require.NotNil(t, bedrockResp.Results[0].Document.TextDocument)
	assert.Equal(t, "Paris is capital of France", bedrockResp.Results[0].Document.TextDocument.Text)
	assert.Equal(t, "Berlin is capital of Germany", bedrockResp.Results[1].Document.TextDocument.Text)

	// AWS SDKs key off camelCase relevanceScore; the Bifrost shape must not leak.
	encoded, err := sonic.Marshal(bedrockResp)
	require.NoError(t, err)
	var payload map[string]interface{}
	require.NoError(t, sonic.Unmarshal(encoded, &payload))
	assert.NotContains(t, payload, "model")
	assert.NotContains(t, payload, "extra_fields")
	results, ok := payload["results"].([]interface{})
	require.True(t, ok)
	first, ok := results[0].(map[string]interface{})
	require.True(t, ok)
	assert.Contains(t, first, "relevanceScore")
	assert.NotContains(t, first, "relevance_score")
}

func Test_createBedrockRerankResponseConverterUsesRawResponse(t *testing.T) {
	handlerStore := &mockHandlerStore{}
	route := createBedrockRerankRouteConfig("/bedrock", handlerStore)
	require.NotNil(t, route.RerankResponseConverter)

	raw := map[string]interface{}{"results": []interface{}{}}
	resp := &schemas.BifrostRerankResponse{
		ExtraFields: schemas.BifrostResponseExtraFields{
			Provider:    schemas.Bedrock,
			RawResponse: raw,
		},
	}
	converted, err := route.RerankResponseConverter(nil, resp)
	require.NoError(t, err)
	assert.Equal(t, raw, converted)
}

func Test_createBedrockRerankResponseConverterConvertsForCrossProvider(t *testing.T) {
	handlerStore := &mockHandlerStore{}
	route := createBedrockRerankRouteConfig("/bedrock", handlerStore)

	// A Cohere-shaped raw body must never reach a Bedrock client.
	resp := &schemas.BifrostRerankResponse{
		Results: []schemas.RerankResult{{Index: 0, RelevanceScore: 0.5}},
		ExtraFields: schemas.BifrostResponseExtraFields{
			Provider:    schemas.Cohere,
			RawResponse: map[string]interface{}{"id": "r-123"},
		},
	}
	converted, err := route.RerankResponseConverter(nil, resp)
	require.NoError(t, err)
	bedrockResp, ok := converted.(*bedrock.BedrockRerankResponse)
	require.True(t, ok, "cross-provider responses must be converted, not passed through")
	require.Len(t, bedrockResp.Results, 1)
}

func Test_createBedrockRerankRouteRequestConverter(t *testing.T) {
	handlerStore := &mockHandlerStore{}
	route := createBedrockRerankRouteConfig("/bedrock", handlerStore)
	require.NotNil(t, route.RequestConverter)

	topN := 1
	req := &bedrock.BedrockRerankRequest{
		Queries: []bedrock.BedrockRerankQuery{
			{
				Type:      "TEXT",
				TextQuery: bedrock.BedrockRerankTextRef{Text: "capital of france"},
			},
		},
		Sources: []bedrock.BedrockRerankSource{
			{
				Type: "INLINE",
				InlineDocumentSource: bedrock.BedrockRerankInlineSource{
					Type:         "TEXT",
					TextDocument: &bedrock.BedrockRerankTextValue{Text: "Paris is capital of France"},
				},
			},
		},
		RerankingConfiguration: bedrock.BedrockRerankingConfiguration{
			Type: "BEDROCK_RERANKING_MODEL",
			BedrockRerankingConfiguration: bedrock.BedrockRerankingModelConfiguration{
				NumberOfResults: &topN,
				ModelConfiguration: bedrock.BedrockRerankModelConfiguration{
					ModelARN: "arn:aws:bedrock:us-east-1::foundation-model/cohere.rerank-v3-5:0",
				},
			},
		},
	}

	bifrostCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	bifrostReq, err := route.RequestConverter(bifrostCtx, req)
	require.NoError(t, err)
	require.NotNil(t, bifrostReq)
	require.NotNil(t, bifrostReq.RerankRequest)
	// Converters leave Provider empty; resolution happens later in the
	// modelcatalogresolver PreRequestHook.
	assert.Equal(t, schemas.ModelProvider(""), bifrostReq.RerankRequest.Provider)
	assert.Equal(t, "capital of france", bifrostReq.RerankRequest.Query)
	require.Len(t, bifrostReq.RerankRequest.Documents, 1)
	assert.Equal(t, "Paris is capital of France", bifrostReq.RerankRequest.Documents[0].Text)
	require.NotNil(t, bifrostReq.RerankRequest.Params)
	require.NotNil(t, bifrostReq.RerankRequest.Params.TopN)
	assert.Equal(t, 1, *bifrostReq.RerankRequest.Params.TopN)
	// The live Rerank API returns no document, so the route must not force documents on.
	assert.Nil(t, bifrostReq.RerankRequest.Params.ReturnDocuments)
}

func Test_createBedrockRouteConfigsIncludesRerankForCompositePrefixes(t *testing.T) {
	handlerStore := &mockHandlerStore{}
	prefixes := []string{"/litellm", "/langchain", "/pydanticai"}

	for _, prefix := range prefixes {
		routes := CreateBedrockRouteConfigs(prefix, handlerStore)
		found := false
		for _, route := range routes {
			if route.Path == prefix+"/rerank" && route.Method == "POST" {
				found = true
				break
			}
		}
		assert.Truef(t, found, "expected rerank route for prefix %s", prefix)
	}
}

func Test_createBedrockBatchRouteConfigs(t *testing.T) {
	handlerStore := &mockHandlerStore{}
	routes := createBedrockBatchRouteConfigs("/bedrock", handlerStore)

	assert.Len(t, routes, 4, "should have 4 batch routes")

	expectedRoutes := []struct {
		path   string
		method string
	}{
		{"/bedrock/model-invocation-job", "POST"},
		{"/bedrock/model-invocation-jobs", "GET"},
		{"/bedrock/model-invocation-job/{job_arn}", "GET"},
		{"/bedrock/model-invocation-job/{job_arn}/stop", "POST"},
	}

	for i, expected := range expectedRoutes {
		assert.Equal(t, expected.path, routes[i].Path, "batch route %d path mismatch", i)
		assert.Equal(t, expected.method, routes[i].Method, "batch route %d method mismatch", i)
		assert.Equal(t, RouteConfigTypeBedrock, routes[i].Type, "batch route %d type mismatch", i)
		assert.NotNil(t, routes[i].GetRequestTypeInstance, "batch route %d GetRequestTypeInstance should not be nil", i)
		assert.NotNil(t, routes[i].BatchRequestConverter, "batch route %d BatchCreateRequestConverter should not be nil", i)
		assert.NotNil(t, routes[i].ErrorConverter, "batch route %d ErrorConverter should not be nil", i)
		assert.NotNil(t, routes[i].PreCallback, "batch route %d PreCallback should not be nil", i)
	}
}

func Test_createBedrockFilesRouteConfigs(t *testing.T) {
	handlerStore := &mockHandlerStore{}
	routes := createBedrockFilesRouteConfigs("/bedrock/files", handlerStore)

	assert.Len(t, routes, 5, "should have 5 file routes")

	expectedRoutes := []struct {
		path   string
		method string
	}{
		{"/bedrock/files/{bucket}/{key:*}", "PUT"},
		{"/bedrock/files/{bucket}/{key:*}", "GET"},
		{"/bedrock/files/{bucket}/{key:*}", "HEAD"},
		{"/bedrock/files/{bucket}/{key:*}", "DELETE"},
		{"/bedrock/files/{bucket}", "GET"},
	}

	for i, expected := range expectedRoutes {
		assert.Equal(t, expected.path, routes[i].Path, "file route %d path mismatch", i)
		assert.Equal(t, expected.method, routes[i].Method, "file route %d method mismatch", i)
		assert.Equal(t, RouteConfigTypeBedrock, routes[i].Type, "file route %d type mismatch", i)
		assert.NotNil(t, routes[i].GetRequestTypeInstance, "file route %d GetRequestTypeInstance should not be nil", i)
		assert.NotNil(t, routes[i].ErrorConverter, "file route %d ErrorConverter should not be nil", i)
	}
}

func Test_parseS3PutObjectRequest(t *testing.T) {
	tests := []struct {
		name         string
		bucket       string
		key          string
		body         []byte
		wantErr      bool
		wantBucket   string
		wantKey      string
		wantFilename string
	}{
		{
			name:         "valid request",
			bucket:       "my-bucket",
			key:          "folder/file.jsonl",
			body:         []byte(`{"test": "data"}`),
			wantErr:      false,
			wantBucket:   "my-bucket",
			wantKey:      "folder/file.jsonl",
			wantFilename: "file.jsonl",
		},
		{
			name:         "simple key without folder",
			bucket:       "bucket",
			key:          "file.txt",
			body:         []byte("content"),
			wantErr:      false,
			wantBucket:   "bucket",
			wantKey:      "file.txt",
			wantFilename: "file.txt",
		},
		{
			name:    "missing bucket",
			bucket:  "",
			key:     "file.txt",
			body:    []byte("content"),
			wantErr: true,
		},
		{
			name:    "missing key",
			bucket:  "bucket",
			key:     "",
			body:    []byte("content"),
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.SetBody(tt.body)

			if tt.bucket != "" {
				ctx.SetUserValue("bucket", tt.bucket)
			}
			if tt.key != "" {
				ctx.SetUserValue("key", tt.key)
			}

			req := &bedrock.BedrockFileUploadRequest{}
			err := parseS3PutObjectRequest(ctx, req)

			if tt.wantErr {
				assert.Error(t, err)
				return
			}

			assert.NoError(t, err)
			assert.Equal(t, tt.wantBucket, req.Bucket)
			assert.Equal(t, tt.wantKey, req.Key)
			assert.Equal(t, tt.wantFilename, req.Filename)
			assert.Equal(t, "batch", req.Purpose)
			assert.Equal(t, tt.body, req.Body)
		})
	}
}

func Test_parseS3PutObjectRequest_invalidType(t *testing.T) {
	ctx := &fasthttp.RequestCtx{}
	ctx.SetUserValue("bucket", "bucket")
	ctx.SetUserValue("key", "key")

	// Pass wrong type
	err := parseS3PutObjectRequest(ctx, "invalid type")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "invalid request type")
}

func Test_s3PutObjectPostCallback(t *testing.T) {
	tests := []struct {
		name       string
		response   interface{}
		wantStatus int
		wantETag   string
	}{
		{
			name: "valid response with ID",
			response: &schemas.BifrostFileUploadResponse{
				ID: "file-123",
			},
			wantStatus: 200,
			wantETag:   "\"file-123\"",
		},
		{
			name:       "nil response",
			response:   nil,
			wantStatus: 200,
			wantETag:   "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := &fasthttp.RequestCtx{}
			err := s3PutObjectPostCallback(ctx, nil, tt.response)

			assert.NoError(t, err)
			assert.Equal(t, tt.wantStatus, ctx.Response.StatusCode())
			assert.Equal(t, "application/xml", string(ctx.Response.Header.ContentType()))
			assert.Equal(t, "bifrost", string(ctx.Response.Header.Peek("x-amz-request-id")))

			if tt.wantETag != "" {
				assert.Equal(t, tt.wantETag, string(ctx.Response.Header.Peek("ETag")))
			}
		})
	}
}

func Test_s3GetObjectPostCallback(t *testing.T) {
	tests := []struct {
		name            string
		response        interface{}
		wantContentType string
		wantLength      string
		wantETag        string
	}{
		{
			name: "valid response",
			response: &schemas.BifrostFileContentResponse{
				Content:     []byte("test content"),
				ContentType: "application/json",
				FileID:      "file-456",
			},
			wantContentType: "application/json",
			wantLength:      "12",
			wantETag:        "\"file-456\"",
		},
		{
			name:            "nil response",
			response:        nil,
			wantContentType: "",
			wantLength:      "",
			wantETag:        "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := &fasthttp.RequestCtx{}
			err := s3GetObjectPostCallback(ctx, nil, tt.response)

			assert.NoError(t, err)

			if tt.wantContentType != "" {
				assert.Equal(t, tt.wantContentType, string(ctx.Response.Header.Peek("Content-Type")))
				assert.Equal(t, tt.wantLength, string(ctx.Response.Header.Peek("Content-Length")))
				assert.Equal(t, "bifrost", string(ctx.Response.Header.Peek("x-amz-request-id")))
			}

			if tt.wantETag != "" {
				assert.Equal(t, tt.wantETag, string(ctx.Response.Header.Peek("ETag")))
			}
		})
	}
}

func Test_s3HeadObjectPostCallback(t *testing.T) {
	tests := []struct {
		name       string
		response   interface{}
		wantStatus int
		wantLength string
		wantETag   string
	}{
		{
			name: "valid response",
			response: &schemas.BifrostFileRetrieveResponse{
				ID:    "file-789",
				Bytes: 1024,
			},
			wantStatus: 200,
			wantLength: "1024",
			wantETag:   "\"file-789\"",
		},
		{
			name:       "nil response",
			response:   nil,
			wantStatus: 200,
			wantLength: "",
			wantETag:   "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := &fasthttp.RequestCtx{}
			err := s3HeadObjectPostCallback(ctx, nil, tt.response)

			assert.NoError(t, err)
			assert.Equal(t, tt.wantStatus, ctx.Response.StatusCode())

			if tt.wantLength != "" {
				assert.Equal(t, "application/octet-stream", string(ctx.Response.Header.Peek("Content-Type")))
				assert.Equal(t, tt.wantLength, string(ctx.Response.Header.Peek("Content-Length")))
				assert.Equal(t, "bifrost", string(ctx.Response.Header.Peek("x-amz-request-id")))
				assert.Equal(t, tt.wantETag, string(ctx.Response.Header.Peek("ETag")))
			}
		})
	}
}

func Test_s3DeleteObjectPostCallback(t *testing.T) {
	ctx := &fasthttp.RequestCtx{}
	err := s3DeleteObjectPostCallback(ctx, nil, nil)

	assert.NoError(t, err)
	assert.Equal(t, 204, ctx.Response.StatusCode())
	assert.Equal(t, "bifrost", string(ctx.Response.Header.Peek("x-amz-request-id")))
}

func Test_s3ListObjectsV2PostCallback(t *testing.T) {
	ctx := &fasthttp.RequestCtx{}
	err := s3ListObjectsV2PostCallback(ctx, nil, nil)

	assert.NoError(t, err)
	assert.Equal(t, "application/xml", string(ctx.Response.Header.ContentType()))
	assert.Equal(t, "bifrost", string(ctx.Response.Header.Peek("x-amz-request-id")))
}

func Test_extractBedrockBatchListQueryParams(t *testing.T) {
	handlerStore := &mockHandlerStore{}

	tests := []struct {
		name           string
		queryParams    map[string]string
		wantMaxResults int
		wantNextToken  string
		wantStatus     string
		wantName       string
	}{
		{
			name: "all params",
			queryParams: map[string]string{
				"maxResults":   "50",
				"nextToken":    "token123",
				"statusEquals": "InProgress",
				"nameContains": "test-job",
			},
			wantMaxResults: 50,
			wantNextToken:  "token123",
			wantStatus:     "InProgress",
			wantName:       "test-job",
		},
		{
			name:           "no params",
			queryParams:    map[string]string{},
			wantMaxResults: 0,
			wantNextToken:  "",
			wantStatus:     "",
			wantName:       "",
		},
		{
			name: "invalid maxResults",
			queryParams: map[string]string{
				"maxResults": "invalid",
			},
			wantMaxResults: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := &fasthttp.RequestCtx{}
			for k, v := range tt.queryParams {
				ctx.QueryArgs().Add(k, v)
			}

			req := &bedrock.BedrockBatchListRequest{}
			callback := extractBedrockBatchListQueryParams(handlerStore)

			bifrostCtx := createTestBifrostContext()
			err := callback(ctx, bifrostCtx, req)

			assert.NoError(t, err)
			assert.Equal(t, tt.wantMaxResults, req.MaxResults)
			assert.Equal(t, tt.wantStatus, req.StatusEquals)
			assert.Equal(t, tt.wantName, req.NameContains)

			if tt.wantNextToken != "" {
				assert.NotNil(t, req.NextToken)
				assert.Equal(t, tt.wantNextToken, *req.NextToken)
			}
		})
	}
}

func Test_extractBedrockJobArnFromPath(t *testing.T) {
	handlerStore := &mockHandlerStore{}

	tests := []struct {
		name        string
		jobArn      interface{}
		provider    schemas.ModelProvider
		wantErr     bool
		wantJobArn  string
		errContains string
	}{
		{
			name:       "valid job ARN for Bedrock",
			jobArn:     "arn:aws:bedrock:us-east-1:123456789012:batch:job-123",
			provider:   schemas.Bedrock,
			wantErr:    false,
			wantJobArn: "arn:aws:bedrock:us-east-1:123456789012:batch:job-123",
		},
		{
			name:       "URL encoded job ARN",
			jobArn:     "arn%3Aaws%3Abedrock%3Aus-east-1%3A123456789012%3Abatch%3Ajob-123",
			provider:   schemas.Bedrock,
			wantErr:    false,
			wantJobArn: "arn:aws:bedrock:us-east-1:123456789012:batch:job-123",
		},
		{
			name:       "non-Bedrock provider strips ARN prefix",
			jobArn:     "arn:aws:bedrock:us-east-1:444444444444:batch:job-456",
			provider:   schemas.OpenAI,
			wantErr:    false,
			wantJobArn: "job-456",
		},
		{
			name:        "missing job_arn",
			jobArn:      nil,
			provider:    schemas.Bedrock,
			wantErr:     true,
			errContains: "job_arn is required",
		},
		{
			name:        "empty job_arn",
			jobArn:      "",
			provider:    schemas.Bedrock,
			wantErr:     true,
			errContains: "job_arn must be a non-empty string",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := &fasthttp.RequestCtx{}
			if tt.jobArn != nil {
				ctx.SetUserValue("job_arn", tt.jobArn)
			}

			req := &bedrock.BedrockBatchRetrieveRequest{}
			callback := extractBedrockJobArnFromPath(handlerStore)

			bifrostCtx := createTestBifrostContextWithProvider(tt.provider)
			err := callback(ctx, bifrostCtx, req)

			if tt.wantErr {
				assert.Error(t, err)
				if tt.errContains != "" {
					assert.Contains(t, err.Error(), tt.errContains)
				}
				return
			}

			assert.NoError(t, err)
			assert.Equal(t, tt.wantJobArn, req.JobIdentifier)
		})
	}
}

func Test_extractS3ListObjectsV2Params(t *testing.T) {
	handlerStore := &mockHandlerStore{}

	tests := []struct {
		name                  string
		bucket                string
		queryParams           map[string]string
		wantErr               bool
		wantBucket            string
		wantPrefix            string
		wantMaxKeys           int
		wantContinuationToken string
	}{
		{
			name:   "all params",
			bucket: "my-bucket",
			queryParams: map[string]string{
				"prefix":             "folder/",
				"max-keys":           "100",
				"continuation-token": "token-abc",
			},
			wantErr:               false,
			wantBucket:            "my-bucket",
			wantPrefix:            "folder/",
			wantMaxKeys:           100,
			wantContinuationToken: "token-abc",
		},
		{
			name:        "bucket only",
			bucket:      "simple-bucket",
			queryParams: map[string]string{},
			wantErr:     false,
			wantBucket:  "simple-bucket",
			wantPrefix:  "",
			wantMaxKeys: 1000,
		},
		{
			name:    "missing bucket",
			bucket:  "",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := &fasthttp.RequestCtx{}
			if tt.bucket != "" {
				ctx.SetUserValue("bucket", tt.bucket)
			}
			for k, v := range tt.queryParams {
				ctx.QueryArgs().Add(k, v)
			}

			req := &bedrock.BedrockFileListRequest{}
			callback := extractS3ListObjectsV2Params(handlerStore)

			bifrostCtx := createTestBifrostContext()
			err := callback(ctx, bifrostCtx, req)

			if tt.wantErr {
				assert.Error(t, err)
				return
			}

			assert.NoError(t, err)
			assert.Equal(t, tt.wantBucket, req.Bucket)
			assert.Equal(t, tt.wantPrefix, req.Prefix)
			assert.Equal(t, tt.wantMaxKeys, req.MaxKeys)
			assert.Equal(t, tt.wantContinuationToken, req.ContinuationToken)

			// Verify context values
			assert.Equal(t, tt.wantBucket, bifrostCtx.Value(s3ContextKeyBucket))
			assert.Equal(t, tt.wantPrefix, bifrostCtx.Value(s3ContextKeyPrefix))
			assert.Equal(t, tt.wantMaxKeys, bifrostCtx.Value(s3ContextKeyMaxKeys))
		})
	}
}

func Test_extractS3BucketKeyFromPath(t *testing.T) {
	handlerStore := &mockHandlerStore{}

	tests := []struct {
		name       string
		bucket     string
		key        string
		fileID     string
		opType     string
		wantErr    bool
		wantBucket string
		wantKey    string
		wantS3URI  string
	}{
		{
			name:       "content operation",
			bucket:     "my-bucket",
			key:        "path/to/file.txt",
			fileID:     "file-123",
			opType:     "content",
			wantErr:    false,
			wantBucket: "my-bucket",
			wantKey:    "path/to/file.txt",
			wantS3URI:  "s3://my-bucket/path/to/file.txt",
		},
		{
			name:    "missing bucket",
			bucket:  "",
			key:     "file.txt",
			opType:  "content",
			wantErr: true,
		},
		{
			name:    "missing key",
			bucket:  "bucket",
			key:     "",
			opType:  "content",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := &fasthttp.RequestCtx{}
			if tt.bucket != "" {
				ctx.SetUserValue("bucket", tt.bucket)
			}
			if tt.key != "" {
				ctx.SetUserValue("key", tt.key)
			}
			if tt.fileID != "" {
				ctx.Request.Header.Set("If-Match", tt.fileID)
			}

			callback := extractS3BucketKeyFromPath(handlerStore, tt.opType)
			bifrostCtx := createTestBifrostContext()

			var req interface{}
			switch tt.opType {
			case "content":
				req = &bedrock.BedrockFileContentRequest{}
			case "retrieve":
				req = &bedrock.BedrockFileRetrieveRequest{}
			case "delete":
				req = &bedrock.BedrockFileDeleteRequest{}
			}

			err := callback(ctx, bifrostCtx, req)

			if tt.wantErr {
				assert.Error(t, err)
				return
			}

			assert.NoError(t, err)

			switch r := req.(type) {
			case *bedrock.BedrockFileContentRequest:
				assert.Equal(t, tt.wantBucket, r.Bucket)
				assert.Equal(t, tt.wantKey, r.Prefix)
				assert.Equal(t, tt.wantS3URI, r.S3Uri)
				assert.Equal(t, tt.fileID, r.ETag)
			}
		})
	}
}

// Helper functions for creating test contexts

func createTestBifrostContext() *schemas.BifrostContext {
	bifrostCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	bifrostCtx.SetValue(bifrostContextKeyProvider, schemas.Bedrock)
	return bifrostCtx
}

func createTestBifrostContextWithProvider(provider schemas.ModelProvider) *schemas.BifrostContext {
	bifrostCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	bifrostCtx.SetValue(bifrostContextKeyProvider, provider)
	return bifrostCtx
}

// Test_createBedrockInvokeRouteConfig_MarksAnthropicInvokeIngress is the transport half of
// #7649. AWS Converse never reports a thinking-token breakdown, so a request that arrives on
// the InvokeModel-shaped ingress with thinking requested has to be served by InvokeModel
// upstream to keep usage.output_tokens_details.thinking_tokens. The ingress cannot pick the
// upstream API itself (that is the provider's call), so it marks the context and the Bedrock
// provider's routing predicate keys on the marker. Both invoke routes must set it.
func Test_createBedrockInvokeRouteConfig_MarksAnthropicInvokeIngress(t *testing.T) {
	marker := schemas.BifrostContextKey("bedrock-anthropic-invoke-ingress")
	body := `{"anthropic_version":"bedrock-2023-05-31","max_tokens":64,"messages":[{"role":"user","content":"hi"}],"thinking":{"type":"adaptive"}}`

	for _, tc := range []struct {
		name  string
		route RouteConfig
	}{
		{name: "invoke", route: createBedrockInvokeRouteConfig("/bedrock", &mockHandlerStore{})},
		{name: "invoke-with-response-stream", route: createBedrockInvokeWithResponseStreamRouteConfig("/bedrock", &mockHandlerStore{})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := &bedrock.BedrockInvokeRequest{}
			require.NoError(t, sonic.Unmarshal([]byte(body), req))
			req.ModelID = "bedrock/global.anthropic.claude-sonnet-5"

			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			ctx.SetValue(schemas.BifrostContextKeyHTTPRequestType, schemas.ResponsesRequest)

			bifrostReq, err := tc.route.RequestConverter(ctx, req)
			require.NoError(t, err)
			require.NotNil(t, bifrostReq.ResponsesRequest)
			require.NotNil(t, bifrostReq.ResponsesRequest.Params)
			require.NotNil(t, bifrostReq.ResponsesRequest.Params.Reasoning, "thinking must survive the ingress conversion")

			marked, _ := ctx.Value(marker).(bool)
			assert.True(t, marked, "the InvokeModel-shaped ingress must mark the context so the Bedrock provider can route thinking requests to InvokeModel upstream")
		})
	}
}

// Test_createBedrockInvokeRoutes_CarrySafeguards checks that both invoke routes hand a
// top-level safeguards array (Claude Code's auto-mode classifier request in Bedrock mode)
// to the provider and return the verdicts.
func Test_createBedrockInvokeRoutes_CarrySafeguards(t *testing.T) {
	body := `{"anthropic_version":"bedrock-2023-05-31","max_tokens":64,` +
		`"anthropic_beta":["dangerous-tool-use-2026-09-03"],` +
		`"safeguards":[{"type":"dangerous_tool_use","classifier_context":{}}],` +
		`"messages":[{"role":"user","content":"hi"}]}`
	verdicts := json.RawMessage(`[{"type":"dangerous_tool_use","status":{"type":"available","tool_uses":{}}}]`)

	invoke := createBedrockInvokeRouteConfig("/bedrock", &mockHandlerStore{})
	stream := createBedrockInvokeWithResponseStreamRouteConfig("/bedrock", &mockHandlerStore{})
	for _, tc := range []struct {
		name  string
		route RouteConfig
	}{
		{name: "invoke", route: invoke},
		{name: "invoke-with-response-stream", route: stream},
	} {
		t.Run(tc.name+" request keeps safeguards", func(t *testing.T) {
			req := &bedrock.BedrockInvokeRequest{}
			require.NoError(t, sonic.Unmarshal([]byte(body), req))
			req.ModelID = "bedrock/global.anthropic.claude-sonnet-5"
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			ctx.SetValue(schemas.BifrostContextKeyHTTPRequestType, schemas.ResponsesRequest)

			bifrostReq, err := tc.route.RequestConverter(ctx, req)
			require.NoError(t, err)
			require.NotNil(t, bifrostReq.ResponsesRequest)
			require.NotNil(t, bifrostReq.ResponsesRequest.Params)
			assert.Contains(t, bifrostReq.ResponsesRequest.Params.ExtraParams, "safeguards", "safeguards must reach the provider")
		})
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	t.Run("invoke response carries safeguard_results", func(t *testing.T) {
		out, err := invoke.ResponsesResponseConverter(ctx, &schemas.BifrostResponsesResponse{
			Model:            "global.anthropic.claude-sonnet-5",
			SafeguardResults: verdicts,
		})
		require.NoError(t, err)
		raw, err := sonic.Marshal(out)
		require.NoError(t, err)
		assert.JSONEq(t, string(verdicts), gjson.GetBytes(raw, "safeguard_results").Raw, "body=%s", raw)
	})
	t.Run("invoke-with-response-stream message_delta carries safeguard_results", func(t *testing.T) {
		_, out, err := stream.StreamConfig.ResponsesStreamResponseConverter(ctx, &schemas.BifrostResponsesStreamResponse{
			Type:     schemas.ResponsesStreamResponseTypeCompleted,
			Response: &schemas.BifrostResponsesResponse{Model: "global.anthropic.claude-sonnet-5", SafeguardResults: verdicts},
		})
		require.NoError(t, err)
		event, ok := out.(*bedrock.BedrockStreamEvent)
		require.True(t, ok, "got %T", out)
		require.NotEmpty(t, event.InvokeModelRawChunks)
		assert.JSONEq(t, string(verdicts), gjson.GetBytes(event.InvokeModelRawChunks[0], "delta.safeguard_results").Raw, "chunk=%s", event.InvokeModelRawChunks[0])
	})
}

// Test_createBedrockCountTokensRouteConfig_AcceptsBothInputForms: AWS CountTokens takes a
// converse or an invokeModel input. Claude Code sends invokeModel (an InvokeModel body,
// base64), which the route used to refuse with "input.converse is required".
func Test_createBedrockCountTokensRouteConfig_AcceptsBothInputForms(t *testing.T) {
	marker := schemas.BifrostContextKey("bedrock-anthropic-invoke-ingress")
	route := createBedrockCountTokensRouteConfig("/bedrock", &mockHandlerStore{})
	invokeBody := `{"anthropic_version":"bedrock-2023-05-31","max_tokens":1,"system":[{"type":"text","text":"You are Claude Code."}],` +
		`"tools":[{"name":"Bash","description":"Run a shell command","input_schema":{"type":"object","properties":{"command":{"type":"string"}},"required":["command"]}}],` +
		`"thinking":{"type":"adaptive"},"messages":[{"role":"user","content":"Hello there"}]}`
	invokeEnvelope := func(body string) string {
		return `{"input":{"invokeModel":{"body":"` + base64.StdEncoding.EncodeToString([]byte(body)) + `"}}}`
	}
	convert := func(t *testing.T, envelope string) (*schemas.BifrostContext, *schemas.BifrostRequest, error) {
		t.Helper()
		httpCtx := &fasthttp.RequestCtx{}
		httpCtx.SetUserValue("modelId", "global.anthropic.claude-sonnet-4-6")
		req, ok := route.GetRequestTypeInstance(context.Background()).(*bedrock.BedrockCountTokensRequest)
		require.True(t, ok)
		require.NoError(t, sonic.Unmarshal([]byte(envelope), req))
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		require.NoError(t, route.PreCallback(httpCtx, ctx, req))
		bifrostReq, err := route.RequestConverter(ctx, req)
		return ctx, bifrostReq, err
	}

	t.Run("invokeModel input", func(t *testing.T) {
		ctx, bifrostReq, err := convert(t, invokeEnvelope(invokeBody))
		require.NoError(t, err)
		countReq := bifrostReq.CountTokensRequest
		require.NotNil(t, countReq)
		assert.Equal(t, schemas.Bedrock, countReq.Provider)
		assert.Equal(t, "global.anthropic.claude-sonnet-4-6", countReq.Model)
		input, err := sonic.Marshal(countReq.Input)
		require.NoError(t, err)
		assert.Equal(t, "system", gjson.GetBytes(input, "0.role").String(), "the system prompt is counted: %s", input)
		assert.Equal(t, "You are Claude Code.", gjson.GetBytes(input, "0.content.0.text").String(), "input=%s", input)
		assert.Equal(t, "user", gjson.GetBytes(input, "1.role").String(), "input=%s", input)
		require.NotNil(t, countReq.Params)
		require.Len(t, countReq.Params.Tools, 1)
		assert.Equal(t, "Bash", *countReq.Params.Tools[0].Name)
		assert.NotNil(t, countReq.Params.Reasoning, "thinking is counted")
		marked, _ := ctx.Value(marker).(bool)
		assert.True(t, marked, "an invokeModel count is built for the upstream API the InvokeModel route would use")
	})

	t.Run("converse input", func(t *testing.T) {
		ctx, bifrostReq, err := convert(t, `{"input":{"converse":{"messages":[{"role":"user","content":[{"text":"Hello there"}]}]}}}`)
		require.NoError(t, err)
		require.NotNil(t, bifrostReq.CountTokensRequest)
		assert.Equal(t, "global.anthropic.claude-sonnet-4-6", bifrostReq.CountTokensRequest.Model)
		require.Len(t, bifrostReq.CountTokensRequest.Input, 1)
		marked, _ := ctx.Value(marker).(bool)
		assert.False(t, marked, "a converse count keeps Converse routing")
	})

	for _, tc := range []struct {
		name     string
		envelope string
		wantErr  string
	}{
		{"neither input form", `{"input":{}}`, "input.converse or input.invokeModel is required"},
		{"invokeModel body that is not a Messages request", invokeEnvelope(`{"inputText":"hi"}`), "input.invokeModel.body must be a Messages request"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := convert(t, tc.envelope)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

// Test_bedrockPreCallback_ReadsInvokeGuardrailHeaders pins the InvokeModel ingress half of
// #7696's follow-up: the X-Amzn-Bedrock-Guardrail* request headers, the AWS-native way to
// name a guardrail on InvokeModel, reach the canonical guardrailConfig extra param.
func Test_bedrockPreCallback_ReadsInvokeGuardrailHeaders(t *testing.T) {
	body := `{"anthropic_version":"bedrock-2023-05-31","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`
	for _, tc := range []struct {
		name  string
		route RouteConfig
	}{
		{name: "invoke", route: createBedrockInvokeRouteConfig("/bedrock", &mockHandlerStore{})},
		{name: "invoke-with-response-stream", route: createBedrockInvokeWithResponseStreamRouteConfig("/bedrock", &mockHandlerStore{})},
	} {
		t.Run(tc.name+"/headers present", func(t *testing.T) {
			httpCtx := &fasthttp.RequestCtx{}
			httpCtx.SetUserValue("modelId", "global.anthropic.claude-haiku-4-5-20251001-v1:0")
			httpCtx.Request.Header.Set("X-Amzn-Bedrock-GuardrailIdentifier", "gr-header")
			httpCtx.Request.Header.Set("X-Amzn-Bedrock-GuardrailVersion", "3")
			httpCtx.Request.Header.Set("X-Amzn-Bedrock-Trace", "enabled")

			req := &bedrock.BedrockInvokeRequest{}
			require.NoError(t, sonic.Unmarshal([]byte(body), req))
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			ctx.SetValue(schemas.BifrostContextKeyHTTPRequestType, schemas.ResponsesRequest)
			require.NoError(t, tc.route.PreCallback(httpCtx, ctx, req))

			bifrostReq, err := tc.route.RequestConverter(ctx, req)
			require.NoError(t, err)
			require.NotNil(t, bifrostReq.ResponsesRequest)
			require.NotNil(t, bifrostReq.ResponsesRequest.Params)
			config, ok := bifrostReq.ResponsesRequest.Params.ExtraParams["guardrailConfig"].(map[string]interface{})
			require.True(t, ok, "guardrail headers must reach the canonical guardrailConfig extra param: %v", bifrostReq.ResponsesRequest.Params.ExtraParams)
			assert.Equal(t, "gr-header", config["guardrailIdentifier"])
			assert.Equal(t, "3", config["guardrailVersion"])
			assert.Equal(t, "enabled", config["trace"])
		})
		t.Run(tc.name+"/headers absent", func(t *testing.T) {
			httpCtx := &fasthttp.RequestCtx{}
			httpCtx.SetUserValue("modelId", "global.anthropic.claude-haiku-4-5-20251001-v1:0")
			req := &bedrock.BedrockInvokeRequest{}
			require.NoError(t, sonic.Unmarshal([]byte(body), req))
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			ctx.SetValue(schemas.BifrostContextKeyHTTPRequestType, schemas.ResponsesRequest)
			require.NoError(t, tc.route.PreCallback(httpCtx, ctx, req))
			bifrostReq, err := tc.route.RequestConverter(ctx, req)
			require.NoError(t, err)
			if bifrostReq.ResponsesRequest.Params != nil {
				_, has := bifrostReq.ResponsesRequest.Params.ExtraParams["guardrailConfig"]
				assert.False(t, has, "no guardrail must be invented without headers")
			}
		})
	}
}

// The Bedrock control-plane listings match their own routes ahead of a dashboard catch-all, next to the
// /bedrock runtime routes, and nothing else under /bedrock changes owner.
func TestBedrockControlPlaneRouterRegistersOnlyTheListings(t *testing.T) {
	r := router.New()
	const dashboard = 299
	r.GET("/{filepath:*}", func(ctx *fasthttp.RequestCtx) { ctx.SetStatusCode(dashboard) })
	NewBedrockRouter(nil, &mockHandlerStore{}, nil, &testLogger{}).RegisterRoutes(r)
	NewBedrockControlPlaneRouter(nil, &mockHandlerStore{}, nil, &testLogger{}).RegisterRoutes(r, func(next fasthttp.RequestHandler) fasthttp.RequestHandler {
		return func(ctx *fasthttp.RequestCtx) { ctx.SetStatusCode(fasthttp.StatusNoContent) }
	})

	cases := []struct {
		method, uri string
		want        int
	}{
		{fasthttp.MethodGet, "/bedrock/inference-profiles?type=SYSTEM_DEFINED&maxResults=2", fasthttp.StatusNoContent},
		{fasthttp.MethodGet, "/bedrock/inference-profiles/us.anthropic.claude-sonnet-4-6", fasthttp.StatusNoContent},
		{fasthttp.MethodGet, "/bedrock/foundation-models", fasthttp.StatusNoContent},
		{fasthttp.MethodGet, "/bedrock/foundation-models/anthropic.claude-3-haiku-20240307-v1:0", fasthttp.StatusNoContent},
		// An ARN, percent-encoded as AWS SDKs send it or with a raw "/": both reach the passthrough, which
		// answers with a JSON 400, not the dashboard.
		{fasthttp.MethodGet, "/bedrock/inference-profiles/arn%3Aaws%3Abedrock%3Aus-east-1%3A123456789012%3Aapplication-inference-profile%2Fabc", fasthttp.StatusNoContent},
		{fasthttp.MethodGet, "/bedrock/foundation-models/arn%3Aaws%3Abedrock%3Aus-east-1%3A%3Afoundation-model%2Fanthropic.claude-v2", fasthttp.StatusNoContent},
		{fasthttp.MethodGet, "/bedrock/inference-profiles/arn:aws:bedrock:us-east-1:123456789012:application-inference-profile/abc", fasthttp.StatusNoContent},
		// Only the listings are claimed: other control-plane paths keep their previous owner.
		{fasthttp.MethodGet, "/bedrock/custom-models", dashboard},
	}
	for _, tc := range cases {
		t.Run(tc.method+" "+tc.uri, func(t *testing.T) {
			var ctx fasthttp.RequestCtx
			ctx.Request.Header.SetMethod(tc.method)
			ctx.Request.SetRequestURI(tc.uri)
			r.Handler(&ctx)
			require.Equal(t, tc.want, ctx.Response.StatusCode())
		})
	}
}

// The control-plane operations are governed the same way under /bedrock and /bedrock_passthrough: a list
// reaches core with the prefix stripped and the query kept, names no model, skips model allowlists and
// carries the filter that trims it to the caller's access; a get addresses its id as the request's model,
// so model allowlists apply to it. They take no body: one sent anyway names no model, sets no stream flag
// and is not forwarded.
func TestBedrockControlPlaneOperationsReachCoreGoverned(t *testing.T) {
	routers := map[string]func(*bifrost.Bifrost) *PassthroughRouter{
		"/bedrock": func(c *bifrost.Bifrost) *PassthroughRouter {
			return NewBedrockControlPlaneRouter(c, &mockHandlerStore{}, nil, &testLogger{})
		},
		"/bedrock_passthrough": func(c *bifrost.Bifrost) *PassthroughRouter {
			return NewBedrockPassthroughRouter(c, &mockHandlerStore{}, nil, &testLogger{})
		},
	}
	cases := []struct {
		name, path, query, wantModel string
		list                         bool
	}{
		{"ListInferenceProfiles", "/inference-profiles", "type=SYSTEM_DEFINED&maxResults=2", "", true},
		{"ListFoundationModels", "/foundation-models", "byProvider=Anthropic", "", true},
		{"GetInferenceProfile", "/inference-profiles/us.anthropic.claude-sonnet-4-6", "", "us.anthropic.claude-sonnet-4-6", false},
		{"GetFoundationModel", "/foundation-models/anthropic.claude-3-haiku-20240307-v1:0", "", "anthropic.claude-3-haiku-20240307-v1:0", false},
	}
	for prefix, newRouter := range routers {
		for _, tc := range cases {
			t.Run(prefix+" "+tc.name, func(t *testing.T) {
				plugin := &codexPassthroughReceipt{}
				client, err := bifrost.Init(context.Background(), schemas.BifrostConfig{Account: codexPassthroughAccount{}, LLMPlugins: []schemas.LLMPlugin{plugin}, Logger: bifrost.NewNoOpLogger()})
				require.NoError(t, err)
				defer client.Shutdown()
				r := router.New()
				newRouter(client).RegisterRoutes(r)

				uri := prefix + tc.path
				if tc.query != "" {
					uri += "?" + tc.query
				}
				var ctx fasthttp.RequestCtx
				ctx.Request.Header.SetMethod(fasthttp.MethodGet)
				ctx.Request.SetRequestURI(uri)
				ctx.Request.Header.SetContentType("application/json")
				ctx.Request.SetBodyString(`{"model":"not-supported","stream":true}`)
				r.Handler(&ctx)

				require.Equal(t, 403, ctx.Response.StatusCode())
				require.NotNil(t, plugin.request)
				require.Equal(t, schemas.PassthroughRequest, plugin.request.RequestType, "the control plane answers with plain JSON")
				pt := plugin.request.PassthroughRequest
				require.Equal(t, schemas.Bedrock, pt.Provider)
				require.Equal(t, fasthttp.MethodGet, pt.Method)
				require.Equal(t, tc.path, pt.Path)
				require.Equal(t, tc.query, pt.RawQuery)
				require.Equal(t, tc.wantModel, pt.Model, "a body never names the model")
				require.Empty(t, pt.Body, "a control-plane GET forwards no body")
				require.Equal(t, tc.list, plugin.skipModelCheck, "only a list skips model allowlists")
				require.Equal(t, tc.list, plugin.modelListFilter != nil, "only a list is trimmed to the caller's access")
				require.True(t, plugin.literalModel, "the ids are forwarded as written, so key aliases must not widen the check")
			})
		}
	}
}

// bedrockControlPlaneAccount serves one Bedrock key whose control-plane endpoint is a local TLS server.
type bedrockControlPlaneAccount struct {
	codexPassthroughAccount
	controlPlane string // host:port of the stand-in for AWS
}

// GetConfiguredProviders configures Bedrock alone.
func (bedrockControlPlaneAccount) GetConfiguredProviders() ([]schemas.ModelProvider, error) {
	return []schemas.ModelProvider{schemas.Bedrock}, nil
}

// GetKeysForProvider returns a throwaway key pointed at the local control plane.
func (a bedrockControlPlaneAccount) GetKeysForProvider(context.Context, schemas.ModelProvider) ([]schemas.Key, error) {
	return []schemas.Key{{ID: "k1", Name: "k1", Models: schemas.WhiteList{"*"}, Weight: 1, BedrockKeyConfig: &schemas.BedrockKeyConfig{
		AccessKey: *schemas.NewSecretVar("AKIAIOSFODNN7EXAMPLE"),
		SecretKey: *schemas.NewSecretVar("synthetic-secret"),
		Region:    schemas.NewSecretVar("us-west-2"),
		Endpoints: &schemas.BedrockEndpoints{ControlPlane: schemas.NewSecretVar(a.controlPlane)},
	}}}, nil
}

// GetConfigForProvider accepts the local server's self-signed certificate.
func (bedrockControlPlaneAccount) GetConfigForProvider(schemas.ModelProvider) (*schemas.ProviderConfig, error) {
	return &schemas.ProviderConfig{
		NetworkConfig:            schemas.NetworkConfig{DefaultRequestTimeoutInSeconds: 10, InsecureSkipVerify: true},
		ConcurrencyAndBufferSize: schemas.ConcurrencyAndBufferSize{Concurrency: 1, BufferSize: 1},
	}, nil
}

// An error the gateway raises on a control-plane route under /bedrock has the shape of every other
// /bedrock route, with the message at the top level where AWS SDK clients read it. /bedrock_passthrough
// answers the same refusal in the shape every passthrough prefix uses. The status is the same on both.
func TestBedrockControlPlaneGatewayErrorShape(t *testing.T) {
	const profile = "/inference-profiles/us.anthropic.claude-sonnet-4-6"
	bedrockRouter := func(c *bifrost.Bifrost) *PassthroughRouter {
		return NewBedrockControlPlaneRouter(c, &mockHandlerStore{}, nil, &testLogger{})
	}
	passthroughRouter := func(c *bifrost.Bifrost) *PassthroughRouter {
		return NewBedrockPassthroughRouter(c, &mockHandlerStore{}, nil, &testLogger{})
	}
	// Serves the same operations through the streaming handler, which resolves its errors the same way.
	streamingRouter := func(c *bifrost.Bifrost) *PassthroughRouter {
		r := bedrockRouter(c)
		r.passthroughCfg.StreamingPath = func(string, string) bool { return true }
		return r
	}
	const arn = "/inference-profiles/arn%3Aaws%3Abedrock%3Aus-west-2%3A123456789012%3Aapplication-inference-profile%2Fabc"
	bedrockError := func(message string) string { return `{"__type":"InternalServerError","message":"` + message + `"}` }
	denied := bedrockError("synthetic policy denial")
	cases := []struct {
		name       string
		newRouter  func(*bifrost.Bifrost) *PassthroughRouter
		uri        string
		refuse     bool
		wantStatus int
		wantBody   string
	}{
		{"refusal on a get under /bedrock", bedrockRouter, "/bedrock" + profile, true, 403, denied},
		{"refusal on a list under /bedrock", bedrockRouter, "/bedrock/foundation-models", true, 403, denied},
		{"refusal on a streamed request under /bedrock", streamingRouter, "/bedrock" + profile, true, 403, denied},
		{"ARN id under /bedrock", bedrockRouter, "/bedrock" + arn, false, 400, bedrockError("bedrock passthrough only forwards POST InvokeAgent, Retrieve and ApplyGuardrail, and GET ListInferenceProfiles, GetInferenceProfile, ListFoundationModels and GetFoundationModel requests")},
		{"path refused by the router under /bedrock", bedrockRouter, "/bedrock/inference-profiles/a%5Cb", false, 400, bedrockError("invalid passthrough path: must not contain backslashes")},
		{"refusal under /bedrock_passthrough", passthroughRouter, "/bedrock_passthrough" + profile, true, 403, `{"is_bifrost_error":false,"status_code":403,"error":{"message":"synthetic policy denial"},"extra_fields":{"routing_info":{},"provider":"bedrock","original_model_requested":"us.anthropic.claude-sonnet-4-6","resolved_model_used":"us.anthropic.claude-sonnet-4-6","request_type":"passthrough"}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := schemas.BifrostConfig{Account: bedrockControlPlaneAccount{controlPlane: "127.0.0.1:1"}, Logger: bifrost.NewNoOpLogger()}
			if tc.refuse {
				cfg.LLMPlugins = []schemas.LLMPlugin{&codexPassthroughReceipt{}}
			}
			client, err := bifrost.Init(context.Background(), cfg)
			require.NoError(t, err)
			defer client.Shutdown()
			r := router.New()
			tc.newRouter(client).RegisterRoutes(r)
			var ctx fasthttp.RequestCtx
			ctx.Request.Header.SetMethod(fasthttp.MethodGet)
			ctx.Request.SetRequestURI(tc.uri)
			r.Handler(&ctx)

			body := ctx.Response.Body()
			require.Equal(t, tc.wantStatus, ctx.Response.StatusCode(), string(body))
			require.Equal(t, "application/json", string(ctx.Response.Header.ContentType()))
			require.Empty(t, ctx.Response.Header.Peek("X-Amzn-Errortype"), "the native /bedrock routes set no AWS error header")
			require.Equal(t, tc.wantBody, string(body))
		})
	}
}

// An error AWS returns is a passthrough answer, not a gateway error: its body and headers reach the
// client as sent, under /bedrock too.
func TestBedrockControlPlaneForwardsAWSErrorsVerbatim(t *testing.T) {
	const awsBody = `{"message":"inference profile not found",  "detail":{"kept":"as sent"}}`
	aws := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		w.Header().Set("X-Amzn-Errortype", "ResourceNotFoundException")
		w.Header().Set("X-Amzn-Requestid", "req-missing")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(awsBody))
	}))
	defer aws.Close()
	client, err := bifrost.Init(context.Background(), schemas.BifrostConfig{Account: bedrockControlPlaneAccount{controlPlane: strings.TrimPrefix(aws.URL, "https://")}, Logger: bifrost.NewNoOpLogger()})
	require.NoError(t, err)
	defer client.Shutdown()
	r := router.New()
	NewBedrockControlPlaneRouter(client, &mockHandlerStore{}, nil, &testLogger{}).RegisterRoutes(r)

	var ctx fasthttp.RequestCtx
	ctx.Request.Header.SetMethod(fasthttp.MethodGet)
	ctx.Request.SetRequestURI("/bedrock/inference-profiles/us.missing.profile")
	r.Handler(&ctx)

	require.Equal(t, 404, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	require.Equal(t, awsBody, string(ctx.Response.Body()))
	require.Equal(t, "application/x-amz-json-1.1", string(ctx.Response.Header.ContentType()))
	require.Equal(t, "ResourceNotFoundException", string(ctx.Response.Header.Peek("X-Amzn-Errortype")))
	require.Equal(t, "req-missing", string(ctx.Response.Header.Peek("X-Amzn-Requestid")))
}

// A list is trimmed to the profiles and foundation models the caller may run; nextToken and every other
// field come back as AWS sent them.
func TestBedrockControlPlaneListFilterKeepsAllowedEntries(t *testing.T) {
	allowed := func(model string) bool {
		return model == "us.anthropic.claude-sonnet-4-6" || model == "anthropic.claude-3-haiku-20240307-v1:0"
	}

	profiles := bedrock.ControlPlaneListFilter(fasthttp.MethodGet, "/inference-profiles")
	require.NotNil(t, profiles)
	got, err := profiles([]byte(`{"inferenceProfileSummaries":[{"inferenceProfileId":"us.anthropic.claude-sonnet-4-6","inferenceProfileArn":"arn:a"},{"inferenceProfileId":"us.meta.llama3-70b","inferenceProfileArn":"arn:b"}],"nextToken":"t1"}`), allowed)
	require.NoError(t, err)
	require.JSONEq(t, `{"inferenceProfileSummaries":[{"inferenceProfileId":"us.anthropic.claude-sonnet-4-6","inferenceProfileArn":"arn:a"}],"nextToken":"t1"}`, string(got))

	models := bedrock.ControlPlaneListFilter(fasthttp.MethodGet, "/foundation-models")
	require.NotNil(t, models)
	got, err = models([]byte(`{"modelSummaries":[{"modelId":"amazon.titan-text-express-v1"},{"modelId":"anthropic.claude-3-haiku-20240307-v1:0"}]}`), allowed)
	require.NoError(t, err)
	require.JSONEq(t, `{"modelSummaries":[{"modelId":"anthropic.claude-3-haiku-20240307-v1:0"}]}`, string(got))

	// An allowlist may name a profile by its ARN: the entry is kept when either name is allowed.
	byARN := func(model string) bool {
		return model == "arn:aws:bedrock:us-east-1:123456789012:application-inference-profile/abc"
	}
	got, err = profiles([]byte(`{"inferenceProfileSummaries":[{"inferenceProfileId":"abc","inferenceProfileArn":"arn:aws:bedrock:us-east-1:123456789012:application-inference-profile/abc"},{"inferenceProfileId":"def","inferenceProfileArn":"arn:aws:bedrock:us-east-1:123456789012:application-inference-profile/def"}]}`), byARN)
	require.NoError(t, err)
	require.JSONEq(t, `{"inferenceProfileSummaries":[{"inferenceProfileId":"abc","inferenceProfileArn":"arn:aws:bedrock:us-east-1:123456789012:application-inference-profile/abc"}]}`, string(got))

	require.Nil(t, bedrock.ControlPlaneListFilter(fasthttp.MethodGet, "/foundation-models/anthropic.claude-v2"), "a get is checked against the allowlist, not trimmed")
	require.Nil(t, bedrock.ControlPlaneListFilter(fasthttp.MethodPost, "/knowledgebases/KB12345678/retrieve"))
}

func TestStreamDisconnectBeforeTerminalUsage(t *testing.T) {
	for _, route := range []string{"bedrock", "review waiting", "review write"} {
		for _, keep := range []bool{false, true} {
			mode := "cancel"
			if keep {
				mode = "complete"
			}
			t.Run(route+"/"+mode, func(t *testing.T) {
				bctx, cancel := schemas.NewBifrostContextWithCancel(t.Context())
				defer cancel()
				bctx.SetValue(schemas.BifrostContextKeyCompleteOnClientDisconnect, keep)
				config := RouteConfig{Type: RouteConfigTypeAnthropic, StreamConfig: &StreamConfig{}}
				if route == "bedrock" {
					config.Type = RouteConfigTypeBedrock
				} else {
					config.review = &safeguardReview{settings: reviewStore{}}
				}
				config.StreamConfig.ResponsesStreamResponseConverter = func(*schemas.BifrostContext, *schemas.BifrostResponsesStreamResponse) (string, interface{}, error) {
					if route == "bedrock" {
						return "", &bedrock.BedrockStreamEvent{Role: schemas.Ptr("assistant")}, nil
					}
					return "message_start", []byte(`{"type":"message_start"}`), nil
				}
				upstream := make(chan *schemas.BifrostStreamChunk, 1)
				finished := make(chan struct{})
				ctx := &fasthttp.RequestCtx{}
				ctx.SetUserValue(schemas.BifrostContextKeyTraceCompleter, func([]schemas.PluginLogEntry) { close(finished) })
				router := NewGenericRouter(nil, &mockHandlerStore{}, nil, nil, nil, bifrost.NewNoOpLogger())
				router.handleStreaming(ctx, bctx, config, schemas.ResponsesStreamRequest, upstream, cancel)
				closed := false
				defer func() {
					if !closed {
						close(upstream)
					}
				}()
				first := &schemas.BifrostStreamChunk{BifrostResponsesStreamResponse: &schemas.BifrostResponsesStreamResponse{}}
				reader := ctx.Response.BodyStream().(*lib.SSEStreamReader)
				if route == "review waiting" {
					upstream <- first
					_, err := reader.Read(make([]byte, 512))
					require.NoError(t, err)
				}
				require.NoError(t, reader.Close())
				if route != "review waiting" {
					upstream <- first
				}
				require.Eventually(t, func() bool {
					return bctx.Err() != nil || bctx.Value(schemas.BifrostContextKeyClientDisconnected) == true
				}, time.Second, time.Millisecond)
				if keep {
					require.NoError(t, bctx.Err())
					require.Equal(t, true, bctx.Value(schemas.BifrostContextKeyClientDisconnected))
				} else {
					require.ErrorIs(t, bctx.Err(), context.Canceled)
				}
				select {
				case <-finished:
					t.Fatal("trace finished before upstream drained")
				default:
				}
				upstream <- &schemas.BifrostStreamChunk{
					BifrostResponsesStreamResponse: &schemas.BifrostResponsesStreamResponse{
						Type:     schemas.ResponsesStreamResponseTypeCompleted,
						Response: &schemas.BifrostResponsesResponse{Usage: &schemas.ResponsesResponseUsage{TotalTokens: 42}},
					},
				}
				close(upstream)
				closed = true
				select {
				case <-finished:
				case <-time.After(time.Second):
					t.Fatal("stream did not finish")
				}
				require.Empty(t, upstream)
			})
		}
	}
}
