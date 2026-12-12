package azure_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/internal/llmtests"
	"github.com/maximhq/bifrost/core/providers/azure"
	"github.com/maximhq/bifrost/core/providers/openai"
	"github.com/maximhq/bifrost/core/providers/typesafe"
	"github.com/maximhq/bifrost/core/schemas"
)

func TestAzure(t *testing.T) {
	t.Parallel()

	if strings.TrimSpace(os.Getenv("AZURE_API_KEY")) == "" {
		t.Skip("Skipping Azure tests because AZURE_API_KEY is not set")
	}
	if strings.TrimSpace(os.Getenv("AZURE_ENDPOINT")) == "" {
		t.Skip("Skipping Azure tests because AZURE_ENDPOINT is not set")
	}

	client, ctx, cancel, err := llmtests.SetupTest()
	if err != nil {
		t.Fatalf("Error initializing test setup: %v", err)
	}
	defer cancel()
	defer client.Shutdown()

	testConfig := llmtests.ComprehensiveTestConfig{
		Provider:           schemas.Azure,
		ChatModel:          "gpt-4o",
		PromptCachingModel: "gpt-4o",
		VisionModel:        "gpt-4o",
		ChatAudioModel:     "gpt-4o-mini-audio-preview",
		Fallbacks: []schemas.Fallback{
			{Provider: schemas.Azure, Model: "gpt-4o"},
		},
		TextModel:               "", // Azure doesn't support text completion in newer models
		EmbeddingModel:          "text-embedding-ada-002",
		ReasoningModel:          "claude-opus-4-5",
		SpeechSynthesisModel:    "gpt-4o-mini-tts",
		TranscriptionModel:      "gpt-4o-transcribe",
		ImageGenerationModel:    "gpt-image-2",
		ImageEditModel:          "gpt-image-2",
		VideoGenerationModel:    "sora-2",
		PassthroughModel:        "gpt-4o",
		ExternalCompactionModel: "gpt-4o",
		WebSearchChatModel:      "claude-sonnet-4-5",
		Scenarios: llmtests.TestScenarios{
			TextCompletion:               false, // Not supported
			SimpleChat:                   true,
			CompletionStream:             true,
			MultiTurnConversation:        true,
			ToolCalls:                    true,
			ToolCallsStreaming:           true,
			MultipleToolCalls:            true,
			MultipleToolCallsStreaming:   true,
			End2EndToolCalling:           true,
			AutomaticFunctionCall:        true,
			ImageURL:                     true,
			ImageBase64:                  true,
			MultipleImages:               true,
			CompleteEnd2End:              true,
			Embedding:                    true,
			ListModels:                   true,
			Reasoning:                    true,
			ChatAudio:                    false,
			Transcription:                false, // Disabled for azure because of 3 calls/minute quota
			TranscriptionStream:          false, // Not properly supported yet by Azure
			SpeechSynthesis:              false, // Disabled for azure because of 3 calls/minute quota
			SpeechSynthesisStream:        false, // Disabled for azure because of 3 calls/minute quota
			StructuredOutputs:            true,  // Structured outputs with nullable enum support
			PromptCaching:                true,
			ImageGeneration:              false, // Skipped for Azure
			ImageGenerationStream:        false, // Skipped for Azure
			ImageEdit:                    false, // Model not deployed on Azure endpoint
			ImageEditStream:              false, // Model not deployed on Azure endpoint
			ImageVariation:               false, // Not supported by Azure
			VideoGeneration:              false, // disabled for now because of long running operations
			VideoDownload:                false,
			VideoRetrieve:                false,
			VideoRemix:                   false,
			VideoList:                    false,
			VideoDelete:                  false,
			InterleavedThinking:          true,
			PassthroughAPI:               true,
			EagerInputStreaming:          true, // fine-grained-tool-streaming-2025-05-14 (Beta on Azure Foundry)
			ServerToolsViaOpenAIEndpoint: true, // web_search / web_fetch / code_execution on Azure per Table 20
			ContainerCreate:              true,
			ContainerList:                false, // not supported (hangs with 0 bytes)
			ContainerRetrieve:            true,
			ContainerDelete:              true,
			ContainerFileCreate:          true,
			ContainerFileList:            true,
			ContainerFileRetrieve:        true,
			ContainerFileContent:         true,
			ContainerFileDelete:          true,
			ExternalCompaction:           true,
		},
		DisableParallelFor: []string{"Transcription"}, // Azure Whisper has 3 calls/minute quota
	}

	t.Run("AzureTests", func(t *testing.T) {
		llmtests.RunAllComprehensiveTests(t, client, ctx, testConfig)
	})
}

// routingTestLogger is a no-op logger for provider construction in routing tests.
type routingTestLogger struct{}

func (routingTestLogger) Debug(msg string, args ...any)                     {}
func (routingTestLogger) Info(msg string, args ...any)                      {}
func (routingTestLogger) Warn(msg string, args ...any)                      {}
func (routingTestLogger) Error(msg string, args ...any)                     {}
func (routingTestLogger) Fatal(msg string, args ...any)                     {}
func (routingTestLogger) SetLevel(level schemas.LogLevel)                   {}
func (routingTestLogger) SetOutputType(outputType schemas.LoggerOutputType) {}
func (routingTestLogger) LogHTTPRequest(level schemas.LogLevel, msg string) schemas.LogEventBuilder {
	return schemas.NoopLogEvent
}

// azureRoutingUpstream is a fake Azure resource that records which OpenAI-compatible
// path each request hit and answers both shapes: a chat completion truncated by
// max_tokens (finish_reason "length"), and a completed Responses object.
type azureRoutingUpstream struct {
	*httptest.Server
	mu    sync.Mutex
	paths []string
}

func newAzureRoutingUpstream(t *testing.T) *azureRoutingUpstream {
	t.Helper()
	u := &azureRoutingUpstream{}
	u.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.mu.Lock()
		u.paths = append(u.paths, r.URL.Path)
		u.mu.Unlock()
		var body strings.Builder
		if r.Body != nil {
			buf := make([]byte, 1<<16)
			n, _ := r.Body.Read(buf)
			body.Write(buf[:n])
		}
		switch r.URL.Path {
		case "/openai/v1/chat/completions":
			if strings.Contains(body.String(), `"stream":true`) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"FW-GLM-5.2","choices":[{"index":0,"delta":{"role":"assistant","content":"1\n2\n3"},"finish_reason":null}]}` + "\n\n" +
					`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"FW-GLM-5.2","choices":[{"index":0,"delta":{},"finish_reason":"length"}],"usage":{"prompt_tokens":10,"completion_tokens":16,"total_tokens":26}}` + "\n\n" +
					"data: [DONE]\n\n"))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"chatcmpl-1","object":"chat.completion","created":1,"model":"FW-GLM-5.2","choices":[{"index":0,"message":{"role":"assistant","content":"1\n2\n3"},"finish_reason":"length"}],"usage":{"prompt_tokens":10,"completion_tokens":16,"total_tokens":26}}`))
		case "/openai/v1/responses":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"resp_1","object":"response","created_at":1,"status":"completed","model":"gpt-4o","output":[{"id":"msg_1","type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"hi","annotations":[]}]}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(u.Server.Close)
	return u
}

func (u *azureRoutingUpstream) hitPaths() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string(nil), u.paths...)
}

// TestAzureResponsesHonoursDatasheetSupportedEndpoints pins #6782: Azure Foundry
// deployments of Fireworks models (FW-GLM-5.2 and friends) hard-cap output at 4096
// tokens on /openai/v1/responses while /openai/v1/chat/completions honours
// max_tokens. Microsoft lists every Fireworks catalog model as a "Chat completions"
// model with Responses only via the Foundry Projects API. When the model's datasheet
// row lists supported_endpoints without /v1/responses, the azure provider must serve
// Responses (and ResponsesStream) through chat completions, mirroring the Bedrock
// Mantle gate. A row that lists /v1/responses, or no row at all, keeps today's route.
func TestAzureResponsesHonoursDatasheetSupportedEndpoints(t *testing.T) {
	// The capability resolver is process-global, so this test must not run in
	// parallel with anything that also installs one.
	schemas.SetCapabilityResolver(func(provider schemas.ModelProvider, model string) *schemas.ModelCapabilities {
		if provider != schemas.Azure {
			return nil
		}
		switch model {
		case "FW-GLM-5.2":
			return &schemas.ModelCapabilities{SupportedEndpoints: []string{"/v1/chat/completions"}}
		case "gpt-4o":
			return &schemas.ModelCapabilities{SupportedEndpoints: []string{"/v1/chat/completions", "/v1/batch", "/v1/responses"}}
		}
		return nil
	})
	t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })

	newProvider := func(t *testing.T) *azure.AzureProvider {
		t.Helper()
		provider, err := azure.NewAzureProvider(&schemas.ProviderConfig{
			NetworkConfig: schemas.NetworkConfig{DefaultRequestTimeoutInSeconds: 10},
		}, routingTestLogger{})
		if err != nil {
			t.Fatalf("NewAzureProvider: %v", err)
		}
		return provider
	}
	newKey := func(endpoint string) schemas.Key {
		return schemas.Key{
			Value:          *schemas.NewSecretVar("test-key"),
			Models:         []string{"*"},
			AzureKeyConfig: &schemas.AzureKeyConfig{Endpoint: *schemas.NewSecretVar(endpoint)},
		}
	}
	newRequest := func(model string) *schemas.BifrostResponsesRequest {
		return &schemas.BifrostResponsesRequest{
			Provider: schemas.Azure,
			Model:    model,
			Input: []schemas.ResponsesMessage{{
				Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("Count from 1 to 3000, one number per line.")},
			}},
			Params: &schemas.ResponsesParameters{MaxOutputTokens: schemas.Ptr(8000)},
		}
	}
	passthroughPostHook := func(_ *schemas.BifrostContext, resp *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
		return resp, err
	}
	assertOnlyPath := func(t *testing.T, upstream *azureRoutingUpstream, want string) {
		t.Helper()
		paths := upstream.hitPaths()
		if len(paths) != 1 || paths[0] != want {
			t.Fatalf("upstream paths = %v, want exactly [%s]", paths, want)
		}
	}

	t.Run("ChatOnlyRowRoutesResponsesToChatCompletions", func(t *testing.T) {
		upstream := newAzureRoutingUpstream(t)
		ctx, cancel := schemas.NewBifrostContextWithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		resp, bifrostErr := newProvider(t).Responses(ctx, newKey(upstream.URL), newRequest("FW-GLM-5.2"))
		if bifrostErr != nil {
			t.Fatalf("Responses: %+v", bifrostErr)
		}
		assertOnlyPath(t, upstream, "/openai/v1/chat/completions")
		if resp.Status == nil || *resp.Status != schemas.ResponsesResponseStatusIncomplete {
			t.Errorf("status = %v, want incomplete (finish_reason length must survive the conversion)", resp.Status)
		}
		if resp.IncompleteDetails == nil || resp.IncompleteDetails.Reason != schemas.ResponsesResponseIncompleteReasonMaxOutputTokens {
			t.Errorf("incomplete_details = %+v, want reason max_output_tokens", resp.IncompleteDetails)
		}
	})

	t.Run("ChatOnlyRowRoutesResponsesStreamToChatCompletions", func(t *testing.T) {
		upstream := newAzureRoutingUpstream(t)
		ctx, cancel := schemas.NewBifrostContextWithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		stream, bifrostErr := newProvider(t).ResponsesStream(ctx, passthroughPostHook, nil, newKey(upstream.URL), newRequest("FW-GLM-5.2"))
		if bifrostErr != nil {
			t.Fatalf("ResponsesStream: %+v", bifrostErr)
		}
		var last *schemas.BifrostStreamChunk
		var streamErr *schemas.BifrostError
		timeout := time.NewTimer(20 * time.Second)
		defer timeout.Stop()
	drain:
		for {
			select {
			case chunk, ok := <-stream:
				if !ok {
					break drain
				}
				if chunk != nil && chunk.BifrostError != nil && streamErr == nil {
					streamErr = chunk.BifrostError
				}
				if chunk != nil && chunk.BifrostResponsesStreamResponse != nil {
					last = chunk
				}
			case <-timeout.C:
				t.Fatal("timed out waiting for the provider stream to close")
			}
		}
		// Route first: a wrong path is the defect; whatever the fake answered there is noise.
		assertOnlyPath(t, upstream, "/openai/v1/chat/completions")
		if streamErr != nil {
			t.Fatalf("stream error: %+v", streamErr)
		}
		if last == nil {
			t.Fatal("no Responses stream events were re-assembled from the chat chunks")
		}
		if got := last.BifrostResponsesStreamResponse.Type; got != schemas.ResponsesStreamResponseTypeIncomplete {
			t.Errorf("terminal event = %q, want %q", got, schemas.ResponsesStreamResponseTypeIncomplete)
		}
	})

	t.Run("RowWithResponsesEndpointKeepsResponsesRoute", func(t *testing.T) {
		upstream := newAzureRoutingUpstream(t)
		ctx, cancel := schemas.NewBifrostContextWithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		if _, bifrostErr := newProvider(t).Responses(ctx, newKey(upstream.URL), newRequest("gpt-4o")); bifrostErr != nil {
			t.Fatalf("Responses: %+v", bifrostErr)
		}
		assertOnlyPath(t, upstream, "/openai/v1/responses")
	})

	t.Run("UnknownModelKeepsResponsesRoute", func(t *testing.T) {
		upstream := newAzureRoutingUpstream(t)
		ctx, cancel := schemas.NewBifrostContextWithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		if _, bifrostErr := newProvider(t).Responses(ctx, newKey(upstream.URL), newRequest("my-custom-deployment")); bifrostErr != nil {
			t.Fatalf("Responses: %+v", bifrostErr)
		}
		assertOnlyPath(t, upstream, "/openai/v1/responses")
	})

	t.Run("AliasModelNameResolvesTheDatasheetRow", func(t *testing.T) {
		// The reporter's deployment is named azure-glm-5.2; the key alias maps it to
		// the catalog ID, which is also how pricing finds the row.
		upstream := newAzureRoutingUpstream(t)
		ctx, cancel := schemas.NewBifrostContextWithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		ctx.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{
			Config: &schemas.AliasConfig{ModelID: "azure-glm-5.2", ModelName: schemas.Ptr("FW-GLM-5.2")},
		})

		if _, bifrostErr := newProvider(t).Responses(ctx, newKey(upstream.URL), newRequest("azure-glm-5.2")); bifrostErr != nil {
			t.Fatalf("Responses: %+v", bifrostErr)
		}
		assertOnlyPath(t, upstream, "/openai/v1/chat/completions")
	})
}

// Microsoft-Decision-1 bodies and errors below are as captured from a live Foundry
// deployment named "Decision-1".
const azureDecisionResponseBody = `{"model":"microsoft-decision-1","answers":{"team":{"choice":"engineering","confidence":0.99,"probabilities":{"billing":0.001,"engineering":0.998,"support":0.001},"type":"choice"}},"usage":{"input_tokens":64,"output_tokens":1}}`

func newAzureDecisionRequest(input schemas.DecisionInput) *schemas.BifrostDecisionRequest {
	return &schemas.BifrostDecisionRequest{
		Provider: schemas.Azure,
		Model:    "Decision-1",
		Input:    input,
		Questions: []schemas.DecisionQuestion{{
			Type:         schemas.DecisionTypeChoice,
			Name:         schemas.Ptr("team"),
			Instructions: schemas.NewDecisionText("Which team should handle this ticket?"),
			Choices: []schemas.DecisionChoice{
				{Value: schemas.DecisionScalar{Str: schemas.Ptr("billing")}, Description: schemas.NewDecisionText("Charges, invoices, and refunds")},
				{Value: schemas.DecisionScalar{Str: schemas.Ptr("engineering")}, Description: schemas.NewDecisionText("Bugs, errors, and outages")},
				{Value: schemas.DecisionScalar{Str: schemas.Ptr("support")}, Description: schemas.NewDecisionText("How-to and account questions")},
			},
		}},
	}
}

func newAzureDecisionProvider(t testing.TB) *azure.AzureProvider {
	t.Helper()
	provider, err := azure.NewAzureProvider(&schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{DefaultRequestTimeoutInSeconds: 10},
	}, routingTestLogger{})
	if err != nil {
		t.Fatalf("NewAzureProvider: %v", err)
	}
	return provider
}

func newAzureDecisionKey(endpoint string) schemas.Key {
	return schemas.Key{
		Value:          *schemas.NewSecretVar("test-key"),
		Models:         []string{"*"},
		AzureKeyConfig: &schemas.AzureKeyConfig{Endpoint: *schemas.NewSecretVar(endpoint)},
	}
}

// TestAzureDecisionSendsTypesafeBodyToSystemOne pins the native call: the body is exactly
// Typesafe's systemone request with the deployment name as the model, it goes to the
// resource's /providers/microsoft/v1/systemone with no api-version, and authenticates with
// the api-key header, or Bearer when a token is on the context.
func TestAzureDecisionSendsTypesafeBodyToSystemOne(t *testing.T) {
	request := newAzureDecisionRequest(schemas.DecisionInput{Text: schemas.Ptr("The API returns 500 on every call.")})
	native, err := typesafe.ToTypesafeDecisionRequest(request)
	if err != nil {
		t.Fatalf("ToTypesafeDecisionRequest: %v", err)
	}
	wantBody, err := json.Marshal(native)
	if err != nil {
		t.Fatal(err)
	}

	for name, token := range map[string]string{"api-key": "", "bearer": "entra-token"} {
		t.Run(name, func(t *testing.T) {
			type capturedRequest struct {
				path, query, apiKey, auth string
				body                      []byte
			}
			// The handler runs on the server's goroutine, so the request is handed over on a channel.
			captured := make(chan capturedRequest, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				captured <- capturedRequest{path: r.URL.Path, query: r.URL.RawQuery, apiKey: r.Header.Get("api-key"), auth: r.Header.Get("Authorization"), body: body}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, azureDecisionResponseBody)
			}))
			defer server.Close()

			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			if token != "" {
				ctx.SetValue(azure.AzureAuthorizationTokenKey, token)
			}
			resp, bifrostErr := newAzureDecisionProvider(t).Decision(ctx, newAzureDecisionKey(server.URL), request)
			if bifrostErr != nil {
				t.Fatalf("Decision: %+v", bifrostErr.Error)
			}
			sent := <-captured
			gotPath, gotQuery, gotAPIKey, gotAuth, gotBody := sent.path, sent.query, sent.apiKey, sent.auth, sent.body

			if gotPath != "/providers/microsoft/v1/systemone" || gotQuery != "" {
				t.Errorf("request = %s?%s, want /providers/microsoft/v1/systemone with no query", gotPath, gotQuery)
			}
			if token == "" && (gotAPIKey != "test-key" || gotAuth != "") {
				t.Errorf("auth = api-key %q, Authorization %q, want api-key test-key only", gotAPIKey, gotAuth)
			}
			if token != "" && (gotAuth != "Bearer "+token || gotAPIKey != "") {
				t.Errorf("auth = api-key %q, Authorization %q, want Bearer %s only", gotAPIKey, gotAuth, token)
			}
			var got, want any
			if err := json.Unmarshal(gotBody, &got); err != nil {
				t.Fatalf("body is not JSON: %s", gotBody)
			}
			_ = json.Unmarshal(wantBody, &want)
			if !reflect.DeepEqual(got, want) {
				t.Errorf("body =\n%s\nwant Typesafe's\n%s", gotBody, wantBody)
			}

			if len(resp.Answers) != 1 || resp.Answers[0].Choice == nil || resp.Answers[0].Choice.Str == nil || *resp.Answers[0].Choice.Str != "engineering" {
				t.Errorf("answers = %+v, want team=engineering", resp.Answers)
			}
			if resp.Usage == nil || resp.Usage.PromptTokens != 64 || resp.Usage.CompletionTokens != 1 {
				t.Errorf("usage = %+v, want 64 input and 1 output tokens", resp.Usage)
			}
		})
	}
}

// azureOpenAIDecisionResponseBody is OpenAI's decisions reply, the shape Azure documents
// for gpt-6-luna on /openai/v1/decisions; the values are synthetic.
const azureOpenAIDecisionResponseBody = `{"model":"gpt-6-luna","answers":[{"type":"choice","name":"team","choice":"engineering","probabilities":[{"value":"billing","probability":0.01},{"value":"engineering","probability":0.98},{"value":"support","probability":0.01}],"confidence":0.97}],"usage":{"input_tokens":162,"input_tokens_details":{"cached_tokens":0,"cache_write_tokens":0},"output_tokens":0,"output_tokens_details":{"reasoning_tokens":0},"total_tokens":162}}`

// TestAzureDecisionSendsOpenAIBodyToV1Decisions pins the gpt-6-luna route: a deployment of
// an OpenAI decisions model, named for it or behind an alias that is, sends OpenAI's
// decisions body (image parts included) to the resource's /openai/v1/decisions with no
// api-version and Azure's own auth, and reads OpenAI's reply.
func TestAzureDecisionSendsOpenAIBodyToV1Decisions(t *testing.T) {
	cases := map[string]struct {
		deployment string
		alias      *schemas.ResolvedAlias
		token      string
	}{
		"deployment named for the model":    {deployment: "gpt-6-luna"},
		"dated deployment":                  {deployment: "gpt-6-luna-2026-09-22"},
		"entra token":                       {deployment: "gpt-6-luna", token: "entra-token"},
		"opaque deployment behind an alias": {deployment: "luna-prod", alias: &schemas.ResolvedAlias{Key: "gpt-6-luna", Config: &schemas.AliasConfig{ModelID: "luna-prod"}}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			request := newAzureDecisionRequest(schemas.DecisionInput{Messages: []schemas.DecisionInputMessage{{
				Role: "user",
				Content: schemas.DecisionInputContent{Parts: []schemas.DecisionInputPart{
					{Type: schemas.DecisionInputPartTypeText, Text: schemas.NewDecisionText("Which team owns the error in this screenshot?")},
					{Type: schemas.DecisionInputPartTypeImage, ImageURL: schemas.Ptr("data:image/png;base64,AAAA")},
				}},
			}}})
			request.Model = tc.deployment
			native, err := openai.ToOpenAIDecisionRequest(request)
			if err != nil {
				t.Fatalf("ToOpenAIDecisionRequest: %v", err)
			}
			wantBody, err := json.Marshal(native)
			if err != nil {
				t.Fatal(err)
			}

			type capturedRequest struct {
				path, query, apiKey, auth string
				body                      []byte
			}
			// The handler runs on the server's goroutine, so the request is handed over on a channel.
			captured := make(chan capturedRequest, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				captured <- capturedRequest{path: r.URL.Path, query: r.URL.RawQuery, apiKey: r.Header.Get("api-key"), auth: r.Header.Get("Authorization"), body: body}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, azureOpenAIDecisionResponseBody)
			}))
			defer server.Close()

			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			if tc.token != "" {
				ctx.SetValue(azure.AzureAuthorizationTokenKey, tc.token)
			}
			if tc.alias != nil {
				ctx.SetValue(schemas.BifrostContextKeyResolvedAlias, tc.alias)
			}
			resp, bifrostErr := newAzureDecisionProvider(t).Decision(ctx, newAzureDecisionKey(server.URL), request)
			if bifrostErr != nil {
				t.Fatalf("Decision: %+v", bifrostErr.Error)
			}
			sent := <-captured

			if sent.path != "/openai/v1/decisions" || sent.query != "" {
				t.Errorf("request = %s?%s, want /openai/v1/decisions with no query", sent.path, sent.query)
			}
			if tc.token == "" && (sent.apiKey != "test-key" || sent.auth != "") {
				t.Errorf("auth = api-key %q, Authorization %q, want api-key test-key only", sent.apiKey, sent.auth)
			}
			if tc.token != "" && (sent.auth != "Bearer "+tc.token || sent.apiKey != "") {
				t.Errorf("auth = api-key %q, Authorization %q, want Bearer %s only", sent.apiKey, sent.auth, tc.token)
			}
			var got, want any
			if err := json.Unmarshal(sent.body, &got); err != nil {
				t.Fatalf("body is not JSON: %s", sent.body)
			}
			_ = json.Unmarshal(wantBody, &want)
			if !reflect.DeepEqual(got, want) {
				t.Errorf("body =\n%s\nwant OpenAI's\n%s", sent.body, wantBody)
			}

			if len(resp.Answers) != 1 || resp.Answers[0].Choice == nil || resp.Answers[0].Choice.Str == nil || *resp.Answers[0].Choice.Str != "engineering" {
				t.Errorf("answers = %+v, want team=engineering", resp.Answers)
			}
			if resp.Usage == nil || resp.Usage.PromptTokens != 162 {
				t.Errorf("usage = %+v, want 162 input tokens", resp.Usage)
			}
		})
	}
}

// TestAzureDecisionRejectsImageInputLocally pins that an image never reaches
// Microsoft-Decision-1: the model is text-only and answers an image part read as JSON
// text with a 200, so the request is a local 400 instead.
func TestAzureDecisionRejectsImageInputLocally(t *testing.T) {
	hit := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hit = true }))
	defer server.Close()

	request := newAzureDecisionRequest(schemas.DecisionInput{Messages: []schemas.DecisionInputMessage{{
		Role: "user",
		Content: schemas.DecisionInputContent{Parts: []schemas.DecisionInputPart{
			{Type: schemas.DecisionInputPartTypeImage, ImageURL: schemas.Ptr("data:image/png;base64,AAAA")},
		}},
	}}})
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	_, bifrostErr := newAzureDecisionProvider(t).Decision(ctx, newAzureDecisionKey(server.URL), request)
	if bifrostErr == nil {
		t.Fatal("expected an error for an image input")
	}
	if bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != http.StatusBadRequest {
		t.Errorf("status = %v, want 400", bifrostErr.StatusCode)
	}
	if bifrostErr.Error == nil || !strings.Contains(bifrostErr.Error.Message, "this provider cannot read") {
		t.Errorf("message = %+v, want the provider-neutral image rejection", bifrostErr.Error)
	}
	if hit {
		t.Error("the request reached Azure")
	}
}

// TestAzureDecisionForwardsAssets pins that images sent by reference reach Azure as
// Typesafe's assets rather than being refused locally, and that Azure's own verdict
// comes back: Microsoft-Decision-1 rejects the field today.
func TestAzureDecisionForwardsAssets(t *testing.T) {
	bodies := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		bodies <- body
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"code":"unrecognized_request_argument","message":"Unrecognized request argument supplied: assets"}}`)
	}))
	defer server.Close()

	request := newAzureDecisionRequest(schemas.DecisionInput{Messages: []schemas.DecisionInputMessage{{
		Role: "user",
		Content: schemas.DecisionInputContent{Parts: []schemas.DecisionInputPart{
			{Type: schemas.DecisionInputPartTypeText, Text: schemas.NewDecisionText("Is r-a a red square?")},
			{Type: schemas.DecisionInputPartTypeImage, ID: schemas.Ptr("r-a"), Data: schemas.DecisionData{File: []byte("\x89PNG\r\n\x1a\n")}},
		}},
	}}})
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	_, bifrostErr := newAzureDecisionProvider(t).Decision(ctx, newAzureDecisionKey(server.URL), request)
	if body := <-bodies; !strings.Contains(string(body), `"assets":{"r-a":{"type":"image","format":"png"`) {
		t.Errorf("body sent to Azure = %s, want the asset", body)
	}
	if bifrostErr == nil || bifrostErr.Error == nil || bifrostErr.Error.Message != "Unrecognized request argument supplied: assets" {
		t.Errorf("error = %+v, want Azure's own message", bifrostErr)
	}
}

// TestAzureDecisionPassesAzureErrorsThrough pins that Azure's own errors reach the caller
// with their status and message, and that the reply's headers stay on the context.
func TestAzureDecisionPassesAzureErrorsThrough(t *testing.T) {
	cases := map[string]struct {
		status      int
		body        string
		wantMessage string
	}{
		"deployment not found": {
			status:      http.StatusNotFound,
			body:        `{"error":{"code":"DeploymentNotFound","message":"The API deployment no-such-deployment does not exist.","details":"The API deployment no-such-deployment does not exist."}}`,
			wantMessage: "The API deployment no-such-deployment does not exist.",
		},
		"unrecognized argument": {
			status:      http.StatusBadRequest,
			body:        `{"error":{"code":"unrecognized_request_argument","message":"Unrecognized request argument supplied: foo","details":"Unrecognized request argument supplied: foo"}}`,
			wantMessage: "Unrecognized request argument supplied: foo",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("apim-request-id", "req-"+name)
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()

			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			_, bifrostErr := newAzureDecisionProvider(t).Decision(ctx, newAzureDecisionKey(server.URL), newAzureDecisionRequest(schemas.DecisionInput{Text: schemas.Ptr("hi")}))
			if bifrostErr == nil {
				t.Fatal("expected an error")
			}
			if bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != tc.status {
				t.Errorf("status = %v, want %d", bifrostErr.StatusCode, tc.status)
			}
			if bifrostErr.Error == nil || bifrostErr.Error.Message != tc.wantMessage {
				t.Errorf("message = %+v, want %q", bifrostErr.Error, tc.wantMessage)
			}
			headers, _ := ctx.Value(schemas.BifrostContextKeyProviderResponseHeaders).(map[string]string)
			found := false
			for k, v := range headers {
				if strings.EqualFold(k, "apim-request-id") && v == "req-"+name {
					found = true
				}
			}
			if !found {
				t.Errorf("context headers = %v, want apim-request-id from the error reply", headers)
			}
		})
	}
}

// Azure Whisper bodies below are as captured from a live "whisper" deployment for a 4.24s clip.
const (
	azureWhisperJSONBody        = `{"text":"Hello, this is a sample test. Respond with hello for my Bifrost."}`
	azureWhisperVerboseJSONBody = `{"text":"Hello, this is a sample test. Respond with hello for my Bifrost.","segments":[{"temperature":0,"avg_logprob":-0.35184234380722046,"no_speech_prob":0.00458449125289917,"seek":0,"end":4.400000095367432,"tokens":[50364,2425,11,341,307,257,6889,1500,13,22480,684,365,7751,337,452,363,351,27494,13,50584],"compression_ratio":0.9552238583564758,"id":0,"start":0,"text":" Hello, this is a sample test. Respond with hello for my Bifrost."}],"task":"transcribe","language":"english","duration":4.239999771118164}`
)

// TestAzureWhisperTranscriptionReportsDurationUsage pins Whisper billing on Azure, which returns no
// usage block: the seconds in Azure's Csp-Billing-Usage header are the usage for every format, and
// without the header json is fetched as verbose_json and returned as text only, verbose_json is
// returned whole, and both carry the duration rounded up to the second. text without the header
// carries no duration and is left unbilled, and other transcription models keep the format asked for.
func TestAzureWhisperTranscriptionReportsDurationUsage(t *testing.T) {
	const text = "Hello, this is a sample test. Respond with hello for my Bifrost."
	cases := []struct {
		name, model  string
		format       *string
		billing      string
		wantUpstream string
		wantSeconds  *float64
		wantVerbose  bool
	}{
		{name: "default json", model: "whisper", wantUpstream: "verbose_json", wantSeconds: new(5.0)},
		{name: "json", model: "whisper", format: new("json"), wantUpstream: "verbose_json", wantSeconds: new(5.0)},
		{name: "verbose_json", model: "whisper", format: new("verbose_json"), wantUpstream: "verbose_json", wantSeconds: new(5.0), wantVerbose: true},
		{name: "text", model: "whisper", format: new("text"), wantUpstream: "text"},
		{name: "text billed from the header", model: "whisper", format: new("text"), billing: "CognitiveServices.OpenAI.Whisper=5", wantUpstream: "text", wantSeconds: new(5.0)},
		{name: "header wins over the duration", model: "whisper", format: new("verbose_json"), billing: "CognitiveServices.OpenAI.Whisper=7", wantUpstream: "verbose_json", wantSeconds: new(7.0), wantVerbose: true},
		{name: "infinite header falls back to the duration", model: "whisper", format: new("verbose_json"), billing: "CognitiveServices.OpenAI.Whisper=+Inf", wantUpstream: "verbose_json", wantSeconds: new(5.0), wantVerbose: true},
		{name: "other model", model: "gpt-4o-transcribe", wantUpstream: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			type capturedRequest struct{ path, format string }
			captured := make(chan capturedRequest, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = r.ParseMultipartForm(1 << 20)
				format := r.FormValue("response_format")
				captured <- capturedRequest{path: r.URL.Path, format: format}
				if tc.billing != "" {
					w.Header().Set("Csp-Billing-Usage", tc.billing)
				}
				switch format {
				case "verbose_json":
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, azureWhisperVerboseJSONBody)
				case "text":
					w.Header().Set("Content-Type", "text/plain; charset=utf-8")
					_, _ = io.WriteString(w, text+"\n")
				default:
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, azureWhisperJSONBody)
				}
			}))
			defer server.Close()

			request := &schemas.BifrostTranscriptionRequest{
				Provider: schemas.Azure,
				Model:    tc.model,
				Input:    &schemas.TranscriptionInput{File: []byte("ID3 audio"), Filename: "sample.mp3"},
				Params:   &schemas.TranscriptionParameters{ResponseFormat: tc.format},
			}
			// Saved by value, since a write through the caller's pointer would also change tc.format.
			var callerFormat string
			if tc.format != nil {
				callerFormat = *tc.format
			}
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			resp, bifrostErr := newAzureDecisionProvider(t).Transcription(ctx, newAzureDecisionKey(server.URL), request)
			if bifrostErr != nil {
				t.Fatalf("Transcription: %+v", bifrostErr.Error)
			}
			sent := <-captured

			if want := "/openai/deployments/" + tc.model + "/audio/transcriptions"; sent.path != want {
				t.Errorf("path = %s, want %s", sent.path, want)
			}
			if sent.format != tc.wantUpstream {
				t.Errorf("upstream response_format = %q, want %q", sent.format, tc.wantUpstream)
			}
			switch got := request.Params.ResponseFormat; {
			case (got == nil) != (tc.format == nil):
				t.Errorf("caller's response_format set = %v, want %v", got != nil, tc.format != nil)
			case got != nil && *got != callerFormat:
				t.Errorf("caller's response_format changed to %q, want %q", *got, callerFormat)
			}
			if strings.TrimSpace(resp.Text) != text {
				t.Errorf("text = %q, want %q", resp.Text, text)
			}
			switch {
			case tc.wantSeconds == nil && resp.Usage != nil:
				t.Errorf("usage = %+v, want none", resp.Usage)
			case tc.wantSeconds != nil && (resp.Usage == nil || resp.Usage.Type != "duration" || resp.Usage.Seconds == nil || *resp.Usage.Seconds != *tc.wantSeconds):
				t.Errorf("usage = %+v, want %v duration seconds", resp.Usage, *tc.wantSeconds)
			}
			if gotVerbose := resp.Duration != nil || resp.Language != nil || resp.Task != nil || len(resp.Segments) > 0; gotVerbose != tc.wantVerbose {
				t.Errorf("verbose fields present = %v, want %v (duration %v, segments %d)", gotVerbose, tc.wantVerbose, resp.Duration, len(resp.Segments))
			}
		})
	}
}

// TestAzureWhisperLargePayloadKeepsVerboseFields pins a large upload, which streams to Azure as sent:
// Bifrost cannot switch its response_format, so a verbose_json upload keeps its fields and is billed
// from the duration Azure returns.
func TestAzureWhisperLargePayloadKeepsVerboseFields(t *testing.T) {
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	_ = writer.WriteField("model", "whisper")
	_ = writer.WriteField("response_format", "verbose_json")
	part, _ := writer.CreateFormFile("file", "sample.mp3")
	_, _ = part.Write([]byte("ID3 audio"))
	_ = writer.Close()

	sent := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseMultipartForm(1 << 20)
		sent <- r.FormValue("response_format")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, azureWhisperVerboseJSONBody)
	}))
	defer server.Close()

	// Large-payload mode leaves the multipart unparsed, so the request carries no params.
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyLargePayloadMode, true)
	ctx.SetValue(schemas.BifrostContextKeyLargePayloadReader, io.Reader(bytes.NewReader(body.Bytes())))
	ctx.SetValue(schemas.BifrostContextKeyLargePayloadContentType, writer.FormDataContentType())
	ctx.SetValue(schemas.BifrostContextKeyLargePayloadContentLength, body.Len())
	request := &schemas.BifrostTranscriptionRequest{Provider: schemas.Azure, Model: "whisper"}
	resp, bifrostErr := newAzureDecisionProvider(t).Transcription(ctx, newAzureDecisionKey(server.URL), request)
	if bifrostErr != nil {
		t.Fatalf("Transcription: %+v", bifrostErr.Error)
	}

	if got := <-sent; got != "verbose_json" {
		t.Errorf("upstream response_format = %q, want the body's verbose_json", got)
	}
	if resp.Duration == nil || len(resp.Segments) == 0 {
		t.Errorf("verbose_json fields stripped: duration %v, segments %d", resp.Duration, len(resp.Segments))
	}
	if resp.Usage == nil || resp.Usage.Seconds == nil || *resp.Usage.Seconds != 5 {
		t.Errorf("usage = %+v, want 5 duration seconds", resp.Usage)
	}
}

// TestAzureWhisperLargePayloadBilledFromHeader pins a large json upload, whose reply carries no
// duration: it is billed from the seconds in Azure's Csp-Billing-Usage header.
func TestAzureWhisperLargePayloadBilledFromHeader(t *testing.T) {
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	_ = writer.WriteField("model", "whisper")
	part, _ := writer.CreateFormFile("file", "sample.mp3")
	_, _ = part.Write([]byte("ID3 audio"))
	_ = writer.Close()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Csp-Billing-Usage", "CognitiveServices.OpenAI.Whisper=5")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, azureWhisperJSONBody)
	}))
	defer server.Close()

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyLargePayloadMode, true)
	ctx.SetValue(schemas.BifrostContextKeyLargePayloadReader, io.Reader(bytes.NewReader(body.Bytes())))
	ctx.SetValue(schemas.BifrostContextKeyLargePayloadContentType, writer.FormDataContentType())
	ctx.SetValue(schemas.BifrostContextKeyLargePayloadContentLength, body.Len())
	request := &schemas.BifrostTranscriptionRequest{Provider: schemas.Azure, Model: "whisper"}
	resp, bifrostErr := newAzureDecisionProvider(t).Transcription(ctx, newAzureDecisionKey(server.URL), request)
	if bifrostErr != nil {
		t.Fatalf("Transcription: %+v", bifrostErr.Error)
	}
	if resp.Usage == nil || resp.Usage.Type != "duration" || resp.Usage.Seconds == nil || *resp.Usage.Seconds != 5 {
		t.Errorf("usage = %+v, want 5 duration seconds from the billing header", resp.Usage)
	}
}

// BenchmarkAzureWhisperTranscription measures a json transcription round trip to a local server:
// Whisper pays the verbose_json fetch and strip, other models only the model check.
func BenchmarkAzureWhisperTranscription(b *testing.B) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseMultipartForm(1 << 20)
		w.Header().Set("Content-Type", "application/json")
		if r.FormValue("response_format") == "verbose_json" {
			_, _ = io.WriteString(w, azureWhisperVerboseJSONBody)
			return
		}
		_, _ = io.WriteString(w, azureWhisperJSONBody)
	}))
	defer server.Close()

	provider := newAzureDecisionProvider(b)
	key := newAzureDecisionKey(server.URL)
	for _, model := range []string{"whisper", "gpt-4o-transcribe"} {
		b.Run(model, func(b *testing.B) {
			request := &schemas.BifrostTranscriptionRequest{
				Provider: schemas.Azure,
				Model:    model,
				Input:    &schemas.TranscriptionInput{File: []byte("ID3 audio"), Filename: "sample.mp3"},
				Params:   &schemas.TranscriptionParameters{ResponseFormat: new("json")},
			}
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			b.ReportAllocs()
			for b.Loop() {
				if _, bifrostErr := provider.Transcription(ctx, key, request); bifrostErr != nil {
					b.Fatalf("Transcription: %+v", bifrostErr.Error)
				}
			}
		})
	}
}

// azureOnYourDataContext is the citation context Azure On Your Data returns with an answer:
// on choices[].message.context for a unary reply and on the first delta.context of a stream.
const azureOnYourDataContext = `{"citations":[{"content":"Bifrost routes requests across providers.","title":"overview.md","url":"https://example.com/overview.md","filepath":"overview.md","chunk_id":"0"}],"intent":"[\"what does bifrost do\"]"}`

func newAzureOnYourDataRequest() *schemas.BifrostChatRequest {
	text := "What does Bifrost do?"
	return &schemas.BifrostChatRequest{
		Provider: schemas.Azure,
		Model:    "gpt-4o",
		Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: &text}}},
		Params: &schemas.ChatParameters{ExtraParams: map[string]interface{}{
			"data_sources": []interface{}{map[string]interface{}{"type": "azure_search", "parameters": map[string]interface{}{"endpoint": "https://search.example.com", "index_name": "docs"}}},
		}},
	}
}

// TestAzureOnYourDataKeepsCitationContext pins that the citations Azure On Your Data returns
// reach the caller. The deployments route answers with choices[].message.context (unary) and
// delta.context (streaming); Bifrost's chat message had no such field, so the answer came back
// without its sources once data_sources requests started reaching On Your Data.
func TestAzureOnYourDataKeepsCitationContext(t *testing.T) {
	var wantContext any
	if err := json.Unmarshal([]byte(azureOnYourDataContext), &wantContext); err != nil {
		t.Fatal(err)
	}

	t.Run("unary", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/openai/deployments/gpt-4o/chat/completions" {
				t.Errorf("path = %s, want the deployments route", r.URL.Path)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"chatcmpl-oyd","object":"chat.completion","created":1,"model":"gpt-4o","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"Bifrost routes requests [doc1].","context":`+azureOnYourDataContext+`}}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`)
		}))
		defer server.Close()

		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		resp, bifrostErr := newAzureDecisionProvider(t).ChatCompletion(ctx, newAzureDecisionKey(server.URL), newAzureOnYourDataRequest())
		if bifrostErr != nil {
			t.Fatalf("ChatCompletion: %+v", bifrostErr.Error)
		}
		encoded, err := json.Marshal(resp)
		if err != nil {
			t.Fatal(err)
		}
		var decoded struct {
			Choices []struct {
				Message struct {
					Content string `json:"content"`
					Context any    `json:"context"`
				} `json:"message"`
			} `json:"choices"`
		}
		if err := json.Unmarshal(encoded, &decoded); err != nil {
			t.Fatal(err)
		}
		if len(decoded.Choices) != 1 || decoded.Choices[0].Message.Content != "Bifrost routes requests [doc1]." {
			t.Fatalf("unexpected response: %s", encoded)
		}
		if !reflect.DeepEqual(decoded.Choices[0].Message.Context, wantContext) {
			t.Errorf("message.context = %v, want Azure's citation context; response: %s", decoded.Choices[0].Message.Context, encoded)
		}
	})

	t.Run("streaming", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/openai/deployments/gpt-4o/chat/completions" {
				t.Errorf("path = %s, want the deployments route", r.URL.Path)
			}
			w.Header().Set("Content-Type", "text/event-stream")
			frames := []string{
				`{"id":"chatcmpl-oyd","object":"chat.completion.chunk","created":1,"model":"gpt-4o","choices":[{"index":0,"delta":{"role":"assistant","context":` + azureOnYourDataContext + `}}]}`,
				`{"id":"chatcmpl-oyd","object":"chat.completion.chunk","created":1,"model":"gpt-4o","choices":[{"index":0,"delta":{"content":"Bifrost routes requests [doc1]."}}]}`,
				`{"id":"chatcmpl-oyd","object":"chat.completion.chunk","created":1,"model":"gpt-4o","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`,
			}
			for _, f := range frames {
				_, _ = io.WriteString(w, "data: "+f+"\n\n")
			}
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		}))
		defer server.Close()

		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		passThrough := func(_ *schemas.BifrostContext, result *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
			return result, err
		}
		stream, bifrostErr := newAzureDecisionProvider(t).ChatCompletionStream(ctx, passThrough, nil, newAzureDecisionKey(server.URL), newAzureOnYourDataRequest())
		if bifrostErr != nil {
			t.Fatalf("ChatCompletionStream: %+v", bifrostErr.Error)
		}
		var contexts []any
		var chunks []string
		for chunk := range stream {
			if chunk.BifrostError != nil {
				t.Fatalf("stream error: %+v", chunk.BifrostError.Error)
			}
			if chunk.BifrostChatResponse == nil {
				continue
			}
			encoded, err := json.Marshal(chunk.BifrostChatResponse)
			if err != nil {
				t.Fatal(err)
			}
			chunks = append(chunks, string(encoded))
			var decoded struct {
				Choices []struct {
					Delta struct {
						Context any `json:"context"`
					} `json:"delta"`
				} `json:"choices"`
			}
			if err := json.Unmarshal(encoded, &decoded); err != nil {
				t.Fatal(err)
			}
			for _, c := range decoded.Choices {
				if c.Delta.Context != nil {
					contexts = append(contexts, c.Delta.Context)
				}
			}
		}
		if len(contexts) != 1 || !reflect.DeepEqual(contexts[0], wantContext) {
			t.Errorf("delta.context seen %d times, want Azure's citation context once; chunks:\n%s", len(contexts), strings.Join(chunks, "\n"))
		}
	})
}

// serviceTierUpstream is a fake Azure resource that records the headers each
// request arrives with and answers the OpenAI-compatible chat and responses
// shapes (plain and SSE).
type serviceTierUpstream struct {
	*httptest.Server
	mu      sync.Mutex
	calls   int
	headers []map[string]string
}

func newServiceTierUpstream(t *testing.T) *serviceTierUpstream {
	t.Helper()
	u := &serviceTierUpstream{}
	u.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.mu.Lock()
		u.calls++
		h := map[string]string{}
		for k, v := range r.Header {
			if len(v) > 0 {
				h[strings.ToLower(k)] = v[0]
			}
		}
		u.headers = append(u.headers, h)
		u.mu.Unlock()

		switch {
		case strings.Contains(r.URL.Path, "chat/completions"):
			body := readBodyForTierTest(r)
			if strings.Contains(body, `"stream":true`) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(
					`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"my-deployment","choices":[{"index":0,"delta":{"role":"assistant","content":"hi"},"finish_reason":null}]}` + "\n\n" +
						`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"my-deployment","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}` + "\n\n" +
						"data: [DONE]\n\n"))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"chatcmpl-1","object":"chat.completion","created":1,"model":"my-deployment","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`))
		case strings.Contains(r.URL.Path, "responses"):
			body := readBodyForTierTest(r)
			if strings.Contains(body, `"stream":true`) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(
					`data: {"type":"response.completed","response":{"id":"resp_1","object":"response","created_at":1,"status":"completed","model":"my-deployment","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}` + "\n\n" +
						"data: [DONE]\n\n"))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"resp_1","object":"response","created_at":1,"status":"completed","model":"my-deployment","output":[{"id":"msg_1","type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"hi","annotations":[]}]}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(u.Server.Close)
	return u
}

func readBodyForTierTest(r *http.Request) string {
	if r.Body == nil {
		return ""
	}
	b, _ := io.ReadAll(r.Body)
	return string(b)
}

func (u *serviceTierUpstream) callCount() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.calls
}

func (u *serviceTierUpstream) firstHeaders() map[string]string {
	u.mu.Lock()
	defer u.mu.Unlock()
	if len(u.headers) == 0 {
		return nil
	}
	return u.headers[0]
}

func newTierTestProvider(tb testing.TB) *azure.AzureProvider {
	tb.Helper()
	provider, err := azure.NewAzureProvider(&schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{DefaultRequestTimeoutInSeconds: 10},
	}, routingTestLogger{})
	if err != nil {
		tb.Fatalf("NewAzureProvider: %v", err)
	}
	return provider
}

func newTierTestKey(endpoint string) schemas.Key {
	return schemas.Key{
		Value:          *schemas.NewSecretVar("test-key"),
		Models:         []string{"*"},
		AzureKeyConfig: &schemas.AzureKeyConfig{Endpoint: *schemas.NewSecretVar(endpoint)},
	}
}

func tierTestChatRequest(tier *schemas.BifrostServiceTier) *schemas.BifrostChatRequest {
	return &schemas.BifrostChatRequest{
		Provider: schemas.Azure,
		Model:    "my-deployment",
		Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}}},
		Params:   &schemas.ChatParameters{ServiceTier: tier},
	}
}

func tierTestResponsesRequest(tier *schemas.BifrostServiceTier) *schemas.BifrostResponsesRequest {
	return &schemas.BifrostResponsesRequest{
		Provider: schemas.Azure,
		Model:    "my-deployment",
		Input: []schemas.ResponsesMessage{{
			Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")},
		}},
		Params: &schemas.ResponsesParameters{ServiceTier: tier},
	}
}

// tierTestCtx builds a context carrying governed extra headers (as populated by
// the HTTP transport via x-bf-eh- or header_filter_config allowlist).
func tierTestCtx(t *testing.T, extraHeaders map[string][]string) *schemas.BifrostContext {
	t.Helper()
	ctx, cancel := schemas.NewBifrostContextWithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	if extraHeaders != nil {
		ctx.SetValue(schemas.BifrostContextKeyExtraHeaders, extraHeaders)
	}
	return ctx
}

func passthroughTierPostHook(_ *schemas.BifrostContext, resp *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
	return resp, err
}

func drainTierStream(t *testing.T, stream chan *schemas.BifrostStreamChunk) {
	t.Helper()
	timeout := time.NewTimer(20 * time.Second)
	defer timeout.Stop()
	for {
		select {
		case _, ok := <-stream:
			if !ok {
				return
			}
		case <-timeout.C:
			t.Fatal("timed out waiting for the provider stream to close")
		}
	}
}

// TestAzureServiceTierHeader covers x-ms-service-tier header validation and
// forwarding via BifrostContextKeyExtraHeaders (governed by header_filter_config
// allowlist or the x-bf-eh- prefix). Valid values pass through SetExtraHeaders
// to Azure (which applies the header in preference to the body's service_tier);
// invalid values are rejected with 400 before the request reaches Azure.
func TestAzureServiceTierHeader(t *testing.T) {
	flex := schemas.BifrostServiceTierFlex
	priority := schemas.BifrostServiceTierPriority
	defaultTier := schemas.BifrostServiceTierDefault

	t.Run("ChatForwardsFlexHeader", func(t *testing.T) {
		upstream := newServiceTierUpstream(t)
		ctx := tierTestCtx(t, map[string][]string{"x-ms-service-tier": {"flex"}})

		if _, bifrostErr := newTierTestProvider(t).ChatCompletion(ctx, newTierTestKey(upstream.URL), tierTestChatRequest(nil)); bifrostErr != nil {
			t.Fatalf("ChatCompletion: %+v", bifrostErr)
		}
		if got := upstream.firstHeaders()["x-ms-service-tier"]; got != "flex" {
			t.Fatalf("upstream x-ms-service-tier = %q, want flex (headers: %v)", got, upstream.firstHeaders())
		}
	})

	t.Run("ChatForwardsPriorityHeader", func(t *testing.T) {
		upstream := newServiceTierUpstream(t)
		ctx := tierTestCtx(t, map[string][]string{"x-ms-service-tier": {"priority"}})

		if _, bifrostErr := newTierTestProvider(t).ChatCompletion(ctx, newTierTestKey(upstream.URL), tierTestChatRequest(nil)); bifrostErr != nil {
			t.Fatalf("ChatCompletion: %+v", bifrostErr)
		}
		if got := upstream.firstHeaders()["x-ms-service-tier"]; got != "priority" {
			t.Fatalf("upstream x-ms-service-tier = %q, want priority", got)
		}
	})

	t.Run("ChatForwardsDefaultAndAutoHeaders", func(t *testing.T) {
		for _, want := range []string{"default", "auto"} {
			upstream := newServiceTierUpstream(t)
			ctx := tierTestCtx(t, map[string][]string{"x-ms-service-tier": {want}})

			if _, bifrostErr := newTierTestProvider(t).ChatCompletion(ctx, newTierTestKey(upstream.URL), tierTestChatRequest(nil)); bifrostErr != nil {
				t.Fatalf("ChatCompletion (%s): %+v", want, bifrostErr)
			}
			if got := upstream.firstHeaders()["x-ms-service-tier"]; got != want {
				t.Fatalf("upstream x-ms-service-tier = %q, want %s", got, want)
			}
		}
	})

	t.Run("ChatStreamForwardsFlexHeader", func(t *testing.T) {
		upstream := newServiceTierUpstream(t)
		ctx := tierTestCtx(t, map[string][]string{"x-ms-service-tier": {"flex"}})

		stream, bifrostErr := newTierTestProvider(t).ChatCompletionStream(ctx, passthroughTierPostHook, nil, newTierTestKey(upstream.URL), tierTestChatRequest(nil))
		if bifrostErr != nil {
			t.Fatalf("ChatCompletionStream: %+v", bifrostErr)
		}
		drainTierStream(t, stream)
		if got := upstream.firstHeaders()["x-ms-service-tier"]; got != "flex" {
			t.Fatalf("upstream x-ms-service-tier = %q, want flex", got)
		}
	})

	t.Run("ResponsesForwardsFlexHeader", func(t *testing.T) {
		upstream := newServiceTierUpstream(t)
		ctx := tierTestCtx(t, map[string][]string{"x-ms-service-tier": {"flex"}})

		if _, bifrostErr := newTierTestProvider(t).Responses(ctx, newTierTestKey(upstream.URL), tierTestResponsesRequest(nil)); bifrostErr != nil {
			t.Fatalf("Responses: %+v", bifrostErr)
		}
		if got := upstream.firstHeaders()["x-ms-service-tier"]; got != "flex" {
			t.Fatalf("upstream x-ms-service-tier = %q, want flex", got)
		}
	})

	t.Run("ResponsesStreamForwardsFlexHeader", func(t *testing.T) {
		upstream := newServiceTierUpstream(t)
		ctx := tierTestCtx(t, map[string][]string{"x-ms-service-tier": {"flex"}})

		stream, bifrostErr := newTierTestProvider(t).ResponsesStream(ctx, passthroughTierPostHook, nil, newTierTestKey(upstream.URL), tierTestResponsesRequest(nil))
		if bifrostErr != nil {
			t.Fatalf("ResponsesStream: %+v", bifrostErr)
		}
		drainTierStream(t, stream)
		if got := upstream.firstHeaders()["x-ms-service-tier"]; got != "flex" {
			t.Fatalf("upstream x-ms-service-tier = %q, want flex", got)
		}
	})

	t.Run("HeaderTakesPrecedenceOverBodyTier", func(t *testing.T) {
		upstream := newServiceTierUpstream(t)
		ctx := tierTestCtx(t, map[string][]string{"x-ms-service-tier": {"flex"}})

		// Body asks for Standard; the header asks for Flex. Azure applies the
		// header, so Bifrost forwards it unchanged and leaves the body tier for
		// Azure to ignore.
		if _, bifrostErr := newTierTestProvider(t).ChatCompletion(ctx, newTierTestKey(upstream.URL), tierTestChatRequest(&defaultTier)); bifrostErr != nil {
			t.Fatalf("ChatCompletion: %+v", bifrostErr)
		}
		if got := upstream.firstHeaders()["x-ms-service-tier"]; got != "flex" {
			t.Fatalf("upstream x-ms-service-tier = %q, want flex", got)
		}
	})

	t.Run("BodyTierStillWorksWithoutHeader", func(t *testing.T) {
		upstream := newServiceTierUpstream(t)
		ctx := tierTestCtx(t, nil)

		if _, bifrostErr := newTierTestProvider(t).ChatCompletion(ctx, newTierTestKey(upstream.URL), tierTestChatRequest(&flex)); bifrostErr != nil {
			t.Fatalf("ChatCompletion: %+v", bifrostErr)
		}
		if got := upstream.firstHeaders()["x-ms-service-tier"]; got != "" {
			t.Fatalf("upstream x-ms-service-tier = %q, want absent", got)
		}
	})

	t.Run("RawHeaderWithoutExtraHeadersIsNotForwarded", func(t *testing.T) {
		upstream := newServiceTierUpstream(t)
		ctx := tierTestCtx(t, nil)
		// Simulate a client header that was NOT permitted by header_filter_config
		// (so it is present in raw request headers, but absent from ExtraHeaders).
		ctx.SetValue(schemas.BifrostContextKeyRequestHeaders, map[string]string{"x-ms-service-tier": "priority"})

		if _, bifrostErr := newTierTestProvider(t).ChatCompletion(ctx, newTierTestKey(upstream.URL), tierTestChatRequest(nil)); bifrostErr != nil {
			t.Fatalf("ChatCompletion: %+v", bifrostErr)
		}
		if got := upstream.firstHeaders()["x-ms-service-tier"]; got != "" {
			t.Fatalf("upstream x-ms-service-tier = %q, want absent when not in BifrostContextKeyExtraHeaders", got)
		}
	})

	t.Run("InvalidHeaderValueIsRejected", func(t *testing.T) {
		upstream := newServiceTierUpstream(t)
		ctx := tierTestCtx(t, map[string][]string{"x-ms-service-tier": {"turbo"}})

		_, bifrostErr := newTierTestProvider(t).ChatCompletion(ctx, newTierTestKey(upstream.URL), tierTestChatRequest(&priority))
		if bifrostErr == nil {
			t.Fatal("ChatCompletion: want error for invalid x-ms-service-tier value, got nil")
		}
		if bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != 400 {
			t.Fatalf("error status = %v, want 400 (message: %s)", bifrostErr.StatusCode, bifrostErr.Error.Message)
		}
		if upstream.callCount() != 0 {
			t.Fatalf("upstream calls = %d, want 0 (invalid tier must not reach Azure)", upstream.callCount())
		}
	})

	t.Run("InvalidHeaderValueRejectedOnStream", func(t *testing.T) {
		upstream := newServiceTierUpstream(t)
		ctx := tierTestCtx(t, map[string][]string{"x-ms-service-tier": {"ultrafast"}})

		stream, bifrostErr := newTierTestProvider(t).ChatCompletionStream(ctx, passthroughTierPostHook, nil, newTierTestKey(upstream.URL), tierTestChatRequest(nil))
		if bifrostErr == nil {
			t.Fatal("ChatCompletionStream: want error for invalid x-ms-service-tier value, got nil")
		}
		if bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != 400 {
			t.Fatalf("error status = %v, want 400", bifrostErr.StatusCode)
		}
		if stream != nil {
			drainTierStream(t, stream)
		}
		if upstream.callCount() != 0 {
			t.Fatalf("upstream calls = %d, want 0", upstream.callCount())
		}
	})

	t.Run("InvalidHeaderValueRejectedOnResponses", func(t *testing.T) {
		upstream := newServiceTierUpstream(t)
		ctx := tierTestCtx(t, map[string][]string{"x-ms-service-tier": {"turbo"}})

		_, bifrostErr := newTierTestProvider(t).Responses(ctx, newTierTestKey(upstream.URL), tierTestResponsesRequest(nil))
		if bifrostErr == nil {
			t.Fatal("Responses: want error for invalid x-ms-service-tier value, got nil")
		}
		if bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != 400 {
			t.Fatalf("error status = %v, want 400", bifrostErr.StatusCode)
		}
		if upstream.callCount() != 0 {
			t.Fatalf("upstream calls = %d, want 0", upstream.callCount())
		}
	})

	t.Run("InvalidHeaderValueRejectedOnResponsesStream", func(t *testing.T) {
		upstream := newServiceTierUpstream(t)
		ctx := tierTestCtx(t, map[string][]string{"x-ms-service-tier": {"turbo"}})

		stream, bifrostErr := newTierTestProvider(t).ResponsesStream(ctx, passthroughTierPostHook, nil, newTierTestKey(upstream.URL), tierTestResponsesRequest(nil))
		if bifrostErr == nil {
			t.Fatal("ResponsesStream: want error for invalid x-ms-service-tier value, got nil")
		}
		if bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != 400 {
			t.Fatalf("error status = %v, want 400", bifrostErr.StatusCode)
		}
		if stream != nil {
			drainTierStream(t, stream)
		}
		if upstream.callCount() != 0 {
			t.Fatalf("upstream calls = %d, want 0", upstream.callCount())
		}
	})
}

// BenchmarkAzureServiceTierHeader measures end-to-end AzureProvider.ChatCompletion
// overhead against a local httptest upstream with and without x-ms-service-tier
// in BifrostContextKeyExtraHeaders.
func BenchmarkAzureServiceTierHeader(b *testing.B) {
	chatResp := []byte(`{"id":"chatcmpl-1","object":"chat.completion","created":1,"model":"my-deployment","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(chatResp)
	}))
	defer server.Close()

	provider := newTierTestProvider(b)
	key := newTierTestKey(server.URL)
	req := tierTestChatRequest(nil)

	twentyHeaders := make(map[string][]string, 20)
	for i := range 20 {
		twentyHeaders["x-custom-header-"+strconv.Itoa(i)] = []string{"value-" + strconv.Itoa(i)}
	}
	twentyWithFlex := make(map[string][]string, 21)
	for k, v := range twentyHeaders {
		twentyWithFlex[k] = v
	}
	twentyWithFlex["x-ms-service-tier"] = []string{"flex"}

	cases := []struct {
		name         string
		extraHeaders map[string][]string
	}{
		{name: "NoExtraHeaders", extraHeaders: nil},
		{name: "TwentyHeadersNoTier", extraHeaders: twentyHeaders},
		{name: "FlexHeader", extraHeaders: map[string][]string{"x-ms-service-tier": {"flex"}}},
		{name: "TwentyHeadersWithFlex", extraHeaders: twentyWithFlex},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			if tc.extraHeaders != nil {
				ctx.SetValue(schemas.BifrostContextKeyExtraHeaders, tc.extraHeaders)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				if _, bifrostErr := provider.ChatCompletion(ctx, key, req); bifrostErr != nil {
					b.Fatalf("ChatCompletion: %+v", bifrostErr)
				}
			}
		})
	}
}
