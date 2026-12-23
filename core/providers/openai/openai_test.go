package openai_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/internal/llmtests"
	"github.com/maximhq/bifrost/core/providers/openai"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/require"
)

type oauthTestLogger struct{}

func (oauthTestLogger) Debug(string, ...any)                   {}
func (oauthTestLogger) Info(string, ...any)                    {}
func (oauthTestLogger) Warn(string, ...any)                    {}
func (oauthTestLogger) Error(string, ...any)                   {}
func (oauthTestLogger) Fatal(string, ...any)                   {}
func (oauthTestLogger) SetLevel(schemas.LogLevel)              {}
func (oauthTestLogger) SetOutputType(schemas.LoggerOutputType) {}
func (oauthTestLogger) LogHTTPRequest(schemas.LogLevel, string) schemas.LogEventBuilder {
	return schemas.NoopLogEvent
}

// oauthStub is one server playing both the token endpoint and the OpenAI-compatible upstream,
// which is the shape of a custom provider whose IdP and API share a host.
type oauthStub struct {
	*httptest.Server
	mu          sync.Mutex
	tokenHits   int
	tokenStatus int
	form        url.Values
	basicUser   string
	auths       []string
}

func newOAuthStub(t *testing.T) *oauthStub {
	t.Helper()
	st := &oauthStub{tokenStatus: http.StatusOK}
	st.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/oauth/token" {
			raw, _ := io.ReadAll(r.Body)
			form, _ := url.ParseQuery(string(raw))
			user, _, _ := r.BasicAuth()
			st.mu.Lock()
			st.tokenHits++
			st.form, st.basicUser = form, user
			status := st.tokenStatus
			st.mu.Unlock()
			w.WriteHeader(status)
			if status != http.StatusOK {
				_, _ = w.Write([]byte(`{"error":"invalid_client","error_description":"unknown client"}`))
				return
			}
			_, _ = w.Write([]byte(`{"access_token":"minted-token","token_type":"Bearer","expires_in":3600}`))
			return
		}
		st.mu.Lock()
		st.auths = append(st.auths, r.Header.Get("Authorization"))
		st.mu.Unlock()
		if strings.HasPrefix(r.URL.Path, "/v1/files/") {
			_, _ = w.Write([]byte(`{"id":"file-1","object":"file","bytes":1,"created_at":1700000000,"filename":"f.jsonl","purpose":"batch","status":"processed"}`))
			return
		}
		if r.URL.Path == "/v1/models" {
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"m","object":"model","created":1700000000,"owned_by":"acme"}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"chatcmpl-1","object":"chat.completion","created":1700000000,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
	}))
	t.Cleanup(st.Close)
	return st
}

func newOAuthProvider(t *testing.T, baseURL string) *openai.OpenAIProvider {
	t.Helper()
	return openai.NewOpenAIProvider(&schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{
			BaseURL:                        baseURL,
			DefaultRequestTimeoutInSeconds: 10,
			AllowPrivateNetwork:            true,
		},
		CustomProviderConfig: &schemas.CustomProviderConfig{BaseProviderType: schemas.OpenAI, CustomProviderKey: "acme"},
	}, oauthTestLogger{})
}

func oauthChat(t *testing.T, provider *openai.OpenAIProvider, key schemas.Key) *schemas.BifrostError {
	t.Helper()
	ctx, cancel := schemas.NewBifrostContextWithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, bErr := provider.ChatCompletion(ctx, key, &schemas.BifrostChatRequest{
		Provider: "acme",
		Model:    "m",
		Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}}},
	})
	return bErr
}

// TestOAuthKeyConfigMintsBearer pins the custom-provider OAuth path end to end through the
// provider: a key with no value and an oauth_key_config mints a bearer from the token
// endpoint, sends it as Authorization, and reuses it across requests.
// The provider reports the processing region its base URL sends requests to, so
// pricing applies the model's regional processing uplift.
func TestProcessingRegionFromBaseURL(t *testing.T) {
	t.Parallel()
	cases := []struct {
		baseURL string
		want    schemas.ProcessingRegion
	}{
		{"", schemas.ProcessingRegionNone},
		{"https://api.openai.com", schemas.ProcessingRegionNone},
		{"https://us.api.openai.com", schemas.ProcessingRegionUS},
		{"https://us.api.openai.com/", schemas.ProcessingRegionUS},
		{"https://US.API.OPENAI.COM/v1", schemas.ProcessingRegionUS},
		{"https://eu.api.openai.com", schemas.ProcessingRegionEU},
		{"https://eu.api.openai.com:443", schemas.ProcessingRegionEU},
		{"https://my-proxy.example.com/us.api.openai.com", schemas.ProcessingRegionNone},
		{"https://us.api.openai.com.example.com", schemas.ProcessingRegionNone},
	}
	for _, tc := range cases {
		t.Run(tc.baseURL, func(t *testing.T) {
			provider := openai.NewOpenAIProvider(&schemas.ProviderConfig{
				NetworkConfig: schemas.NetworkConfig{BaseURL: tc.baseURL},
			}, oauthTestLogger{})
			if got := provider.ProcessingRegion(); got != tc.want {
				t.Fatalf("ProcessingRegion() for %q = %d, want %d", tc.baseURL, got, tc.want)
			}
			if got := schemas.ProviderProcessingRegion(provider); got != tc.want {
				t.Fatalf("ProviderProcessingRegion() for %q = %d, want %d", tc.baseURL, got, tc.want)
			}
		})
	}
}

func TestOAuthKeyConfigMintsBearer(t *testing.T) {
	t.Parallel()
	stub := newOAuthStub(t)
	provider := newOAuthProvider(t, stub.URL)
	key := schemas.Key{
		Models: []string{"*"},
		OAuthKeyConfig: &schemas.OAuthKeyConfig{
			GrantType:    schemas.OAuthGrantClientCredentials,
			TokenURL:     *schemas.NewSecretVar(stub.URL + "/oauth/token"),
			ClientID:     schemas.NewSecretVar("acme-id"),
			ClientSecret: schemas.NewSecretVar("acme-secret"),
			Scopes:       []string{"inference"},
		},
	}
	for i := range 3 {
		if bErr := oauthChat(t, provider, key); bErr != nil {
			t.Fatalf("ChatCompletion attempt %d: %v", i+1, bErr.Error.Message)
		}
	}

	stub.mu.Lock()
	defer stub.mu.Unlock()
	if stub.tokenHits != 1 {
		t.Fatalf("token mints = %d, want 1", stub.tokenHits)
	}
	if stub.form.Get("grant_type") != "client_credentials" || stub.form.Get("scope") != "inference" || stub.basicUser != "acme-id" {
		t.Fatalf("token request: grant=%q scope=%q user=%q", stub.form.Get("grant_type"), stub.form.Get("scope"), stub.basicUser)
	}
	if len(stub.auths) != 3 {
		t.Fatalf("upstream calls = %d, want 3", len(stub.auths))
	}
	for _, a := range stub.auths {
		if a != "Bearer minted-token" {
			t.Fatalf("Authorization = %q, want the minted bearer", a)
		}
	}
}

// TestOAuthKeyConfigStaticValueWins pins that a key value is sent verbatim and the token
// endpoint is never contacted, so adding oauth_key_config next to a value changes nothing.
func TestOAuthKeyConfigStaticValueWins(t *testing.T) {
	t.Parallel()
	stub := newOAuthStub(t)
	provider := newOAuthProvider(t, stub.URL)
	key := schemas.Key{
		Models: []string{"*"},
		Value:  *schemas.NewSecretVar("static-key"),
		OAuthKeyConfig: &schemas.OAuthKeyConfig{
			GrantType: schemas.OAuthGrantClientCredentials, TokenURL: *schemas.NewSecretVar(stub.URL + "/oauth/token"),
			ClientID: schemas.NewSecretVar("id"), ClientSecret: schemas.NewSecretVar("s"),
		},
	}
	if bErr := oauthChat(t, provider, key); bErr != nil {
		t.Fatalf("ChatCompletion: %v", bErr.Error.Message)
	}
	stub.mu.Lock()
	defer stub.mu.Unlock()
	if stub.tokenHits != 0 || len(stub.auths) != 1 || stub.auths[0] != "Bearer static-key" {
		t.Fatalf("mints=%d auths=%v, want no mint and the static bearer", stub.tokenHits, stub.auths)
	}
}

// TestOAuthKeyConfigRejectedCredential pins that a token-endpoint rejection comes back as a
// blocking error without an upstream call, and is answered from the negative cache after.
func TestOAuthKeyConfigRejectedCredential(t *testing.T) {
	t.Parallel()
	stub := newOAuthStub(t)
	stub.tokenStatus = http.StatusUnauthorized
	provider := newOAuthProvider(t, stub.URL)
	key := schemas.Key{
		Models: []string{"*"},
		OAuthKeyConfig: &schemas.OAuthKeyConfig{
			GrantType: schemas.OAuthGrantClientCredentials, TokenURL: *schemas.NewSecretVar(stub.URL + "/oauth/token"),
			ClientID: schemas.NewSecretVar("id"), ClientSecret: schemas.NewSecretVar("wrong"),
		},
	}
	for range 3 {
		bErr := oauthChat(t, provider, key)
		if bErr == nil {
			t.Fatal("expected the token rejection to fail the request")
		}
		if bErr.StatusCode == nil || *bErr.StatusCode != http.StatusUnauthorized {
			t.Fatalf("StatusCode = %v, want 401 from the token endpoint", bErr.StatusCode)
		}
		if bErr.AllowFallbacks == nil || *bErr.AllowFallbacks {
			t.Fatalf("AllowFallbacks = %v, want false", bErr.AllowFallbacks)
		}
		if !strings.Contains(bErr.Error.Message, "invalid_client unknown client") {
			t.Fatalf("message = %q", bErr.Error.Message)
		}
	}
	stub.mu.Lock()
	defer stub.mu.Unlock()
	if stub.tokenHits != 1 {
		t.Fatalf("token hits = %d, want 1 (negative cache)", stub.tokenHits)
	}
	if len(stub.auths) != 0 {
		t.Fatalf("upstream was called %d times with no credential", len(stub.auths))
	}
}

// TestOAuthKeyConfigListModelsKeyStatuses pins that a key whose token cannot be minted still
// reports its own status from ListModels. The server persists these statuses as key health, so a
// key dropped before the per-key fan-out would keep showing its last healthy status.
func TestOAuthKeyConfigListModelsKeyStatuses(t *testing.T) {
	t.Parallel()
	good := newOAuthStub(t)
	bad := newOAuthStub(t)
	bad.tokenStatus = http.StatusUnauthorized
	provider := newOAuthProvider(t, good.URL)
	oauthKey := func(id, tokenURL string) schemas.Key {
		return schemas.Key{ID: id, Models: []string{"*"}, OAuthKeyConfig: &schemas.OAuthKeyConfig{
			GrantType: schemas.OAuthGrantClientCredentials, TokenURL: *schemas.NewSecretVar(tokenURL + "/oauth/token"),
			ClientID: schemas.NewSecretVar("id-" + id), ClientSecret: schemas.NewSecretVar("secret-" + id),
		}}
	}
	list := func(keys ...schemas.Key) (*schemas.BifrostListModelsResponse, *schemas.BifrostError) {
		ctx, cancel := schemas.NewBifrostContextWithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return provider.ListModels(ctx, keys, &schemas.BifrostListModelsRequest{Provider: "acme"})
	}
	statusOf := func(statuses []schemas.KeyStatus) map[string]schemas.KeyStatusType {
		m := map[string]schemas.KeyStatusType{}
		for _, s := range statuses {
			m[s.KeyID] = s.Status
		}
		return m
	}

	t.Run("a failed mint is reported next to the key that listed", func(t *testing.T) {
		resp, bErr := list(oauthKey("good", good.URL), oauthKey("bad", bad.URL))
		if bErr != nil {
			t.Fatalf("one usable key must be enough: %v", bErr.Error.Message)
		}
		got := statusOf(resp.KeyStatuses)
		if got["good"] != schemas.KeyStatusSuccess || got["bad"] != schemas.KeyStatusListModelsFailed {
			t.Fatalf("key statuses = %v, want good=success and bad=list_models_failed", got)
		}
	})

	t.Run("when every mint fails the error still carries each key's status", func(t *testing.T) {
		_, bErr := list(oauthKey("bad-1", bad.URL), oauthKey("bad-2", bad.URL))
		if bErr == nil {
			t.Fatal("expected an error when no key can be minted")
		}
		got := statusOf(bErr.ExtraFields.KeyStatuses)
		if got["bad-1"] != schemas.KeyStatusListModelsFailed || got["bad-2"] != schemas.KeyStatusListModelsFailed {
			t.Fatalf("error key statuses = %v, want both keys list_models_failed", got)
		}
	})
}

// TestOAuthKeyConfigMultiKeyOperationsMintLazily pins that the per-key loops behind multi-key
// operations (file, batch and container retrieval) mint a key's token only when the loop reaches
// that key. A working first key must answer without waiting on another key's token endpoint,
// which can take the whole exchange timeout when that endpoint is slow or down.
func TestOAuthKeyConfigMultiKeyOperationsMintLazily(t *testing.T) {
	t.Parallel()
	upstream := newOAuthStub(t)
	var slowHits atomic.Int64
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		slowHits.Add(1)
		<-release
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(func() { close(release); slow.Close() })

	provider := newOAuthProvider(t, upstream.URL)
	static := schemas.Key{ID: "static", Models: []string{"*"}, Value: *schemas.NewSecretVar("sk-static")}
	cold := schemas.Key{ID: "cold", Models: []string{"*"}, OAuthKeyConfig: &schemas.OAuthKeyConfig{
		GrantType: schemas.OAuthGrantClientCredentials, TokenURL: *schemas.NewSecretVar(slow.URL + "/oauth/token"),
		ClientID: schemas.NewSecretVar("id"), ClientSecret: schemas.NewSecretVar("secret"),
	}}

	ctx, cancel := schemas.NewBifrostContextWithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	start := time.Now()
	resp, bErr := provider.FileRetrieve(ctx, []schemas.Key{static, cold}, &schemas.BifrostFileRetrieveRequest{Provider: "acme", FileID: "file-1"})
	if bErr != nil {
		t.Fatalf("the static key should have served the request: %v", bErr.Error.Message)
	}
	if resp == nil || resp.ID != "file-1" {
		t.Fatalf("unexpected response: %+v", resp)
	}
	if hits := slowHits.Load(); hits != 0 {
		t.Fatalf("the unused key's token endpoint was called %d times before the first key answered", hits)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("FileRetrieve took %s; it waited on an unused key", elapsed)
	}
}

// TestOAuthKeyConfigMultiKeyOperationsSkipAKeyThatCannotMint pins that one key whose token
// endpoint is down does not fail a multi-key operation: its mint failure is that key's error and
// the loop moves on to the next key. Only when no key works does an error surface.
func TestOAuthKeyConfigMultiKeyOperationsSkipAKeyThatCannotMint(t *testing.T) {
	t.Parallel()
	stub := newOAuthStub(t)
	provider := newOAuthProvider(t, stub.URL)
	oauthKey := func(id, tokenURL string) schemas.Key {
		return schemas.Key{ID: id, Models: []string{"*"}, OAuthKeyConfig: &schemas.OAuthKeyConfig{
			GrantType: schemas.OAuthGrantClientCredentials, TokenURL: *schemas.NewSecretVar(tokenURL),
			ClientID: schemas.NewSecretVar("id-" + id), ClientSecret: schemas.NewSecretVar("secret-" + id),
		}}
	}
	retrieve := func(keys ...schemas.Key) (*schemas.BifrostFileRetrieveResponse, *schemas.BifrostError) {
		ctx, cancel := schemas.NewBifrostContextWithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return provider.FileRetrieve(ctx, keys, &schemas.BifrostFileRetrieveRequest{Provider: "acme", FileID: "file-1"})
	}

	resp, bErr := retrieve(oauthKey("down", "http://127.0.0.1:1/token"), oauthKey("up", stub.URL+"/oauth/token"))
	if bErr != nil {
		t.Fatalf("one key that cannot mint must not fail the operation: %v", bErr.Error.Message)
	}
	if resp == nil || resp.ID != "file-1" {
		t.Fatalf("unexpected response: %+v", resp)
	}
	stub.mu.Lock()
	auths := append([]string(nil), stub.auths...)
	stub.mu.Unlock()
	if len(auths) != 1 || auths[0] != "Bearer minted-token" {
		t.Fatalf("upstream authorizations = %v, want one request with the minted token", auths)
	}

	if _, bErr := retrieve(oauthKey("down-1", "http://127.0.0.1:1/token"), oauthKey("down-2", "http://127.0.0.1:1/token")); bErr == nil {
		t.Fatal("when no key can be minted the error must surface")
	}
}

// TestOAuthKeyConfigBlankValueMints pins that a whitespace-only value counts as no value, as it
// does in key validation and selection: the key mints from its oauth_key_config instead of
// sending a blank bearer upstream.
func TestOAuthKeyConfigBlankValueMints(t *testing.T) {
	t.Parallel()
	stub := newOAuthStub(t)
	provider := newOAuthProvider(t, stub.URL)
	key := schemas.Key{
		Models: []string{"*"},
		Value:  *schemas.NewSecretVar("   "),
		OAuthKeyConfig: &schemas.OAuthKeyConfig{
			GrantType: schemas.OAuthGrantClientCredentials, TokenURL: *schemas.NewSecretVar(stub.URL + "/oauth/token"),
			ClientID: schemas.NewSecretVar("id"), ClientSecret: schemas.NewSecretVar("secret"),
		},
	}
	if bErr := oauthChat(t, provider, key); bErr != nil {
		t.Fatalf("chat failed: %v", bErr.Error.Message)
	}
	stub.mu.Lock()
	defer stub.mu.Unlock()
	if len(stub.auths) != 1 || stub.auths[0] != "Bearer minted-token" {
		t.Fatalf("upstream authorizations = %q, want the minted token, not the blank value", stub.auths)
	}
}

// TestOAuthKeyConfigResolvesAfterOperationCheck pins the order at method entry: a disallowed
// operation is reported as not allowed, never as a token-mint failure, so an operator who
// turned chat off sees the real reason even when the identity provider is also down.
func TestOAuthKeyConfigResolvesAfterOperationCheck(t *testing.T) {
	t.Parallel()
	provider := openai.NewOpenAIProvider(&schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{BaseURL: "https://llm.example", DefaultRequestTimeoutInSeconds: 10, AllowPrivateNetwork: true},
		CustomProviderConfig: &schemas.CustomProviderConfig{
			BaseProviderType:  schemas.OpenAI,
			CustomProviderKey: "acme",
			AllowedRequests:   &schemas.AllowedRequests{Embedding: true},
		},
	}, oauthTestLogger{})
	key := schemas.Key{
		Models: []string{"*"},
		OAuthKeyConfig: &schemas.OAuthKeyConfig{
			GrantType: schemas.OAuthGrantClientCredentials, TokenURL: *schemas.NewSecretVar("http://127.0.0.1:1/token"),
			ClientID: schemas.NewSecretVar("id"), ClientSecret: schemas.NewSecretVar("s"),
		},
	}
	bErr := oauthChat(t, provider, key)
	if bErr == nil {
		t.Fatal("chat is not allowed on this provider")
	}
	if strings.Contains(bErr.Error.Message, "oauth token request") {
		t.Fatalf("the mint ran before the operation check: %q", bErr.Error.Message)
	}
	if !strings.Contains(strings.ToLower(bErr.Error.Message), "not allowed") && !strings.Contains(strings.ToLower(bErr.Error.Message), "not supported") {
		t.Fatalf("message = %q, want the operation-not-allowed error", bErr.Error.Message)
	}
}

// TestKeylessCustomProviderUnchanged pins that a key with neither value nor oauth_key_config
// still reaches the upstream with no Authorization header, as keyless custom providers rely on.
func TestKeylessCustomProviderUnchanged(t *testing.T) {
	t.Parallel()
	stub := newOAuthStub(t)
	provider := newOAuthProvider(t, stub.URL)
	if bErr := oauthChat(t, provider, schemas.Key{Models: []string{"*"}}); bErr != nil {
		t.Fatalf("ChatCompletion: %v", bErr.Error.Message)
	}
	stub.mu.Lock()
	defer stub.mu.Unlock()
	if stub.tokenHits != 0 || len(stub.auths) != 1 || stub.auths[0] != "" {
		t.Fatalf("mints=%d auths=%v, want no mint and no Authorization", stub.tokenHits, stub.auths)
	}
}

func TestOpenAI(t *testing.T) {
	t.Parallel()
	if strings.TrimSpace(os.Getenv("OPENAI_API_KEY")) == "" {
		t.Skip("Skipping OpenAI tests because OPENAI_API_KEY is not set")
	}

	client, ctx, cancel, err := llmtests.SetupTest()
	if err != nil {
		t.Fatalf("Error initializing test setup: %v", err)
	}
	defer cancel()
	defer client.Shutdown()

	testConfig := llmtests.ComprehensiveTestConfig{
		Provider:           schemas.OpenAI,
		ChatModel:          "gpt-4o",
		PromptCachingModel: "gpt-4.1",
		Fallbacks: []schemas.Fallback{
			{Provider: schemas.OpenAI, Model: "gpt-4o"},
		},
		VisionModel:        "gpt-4o",
		EmbeddingModel:     "text-embedding-3-small",
		TranscriptionModel: "gpt-4o-transcribe",
		TranscriptionFallbacks: []schemas.Fallback{
			{Provider: schemas.OpenAI, Model: "whisper-1"},
		},
		SpeechSynthesisModel:    "gpt-4o-mini-tts",
		ReasoningModel:          "gpt-5-mini", // o4-mini was retired; gpt-5-mini returns both reasoning items and message output
		ImageGenerationModel:    "gpt-image-1.5",
		ImageEditModel:          "gpt-image-1.5",
		ImageVariationModel:     "", // dall-e-2 is deprecated and no other OpenAI model supports image variations
		VideoGenerationModel:    "sora-2",
		ChatAudioModel:          "gpt-audio-mini",
		PassthroughModel:        "gpt-4o",
		ExternalCompactionModel: "gpt-4o",
		DecisionEmulationModel:  "gpt-4o-mini",
		Scenarios: llmtests.TestScenarios{
			DecisionEmulation:          true,
			TextCompletion:             false,
			TextCompletionStream:       false,
			SimpleChat:                 true,
			CompletionStream:           true,
			MultiTurnConversation:      true,
			ToolCalls:                  true,
			ToolCallsStreaming:         true,
			MultipleToolCalls:          true,
			MultipleToolCallsStreaming: true,
			End2EndToolCalling:         true,
			AutomaticFunctionCall:      true,
			WebSearchTool:              true,
			ImageURL:                   true,
			ImageBase64:                true,
			MultipleImages:             true,
			FileBase64:                 true,
			FileURL:                    true,
			CompleteEnd2End:            true,
			SpeechSynthesis:            true,
			SpeechSynthesisStream:      true,
			Transcription:              true,
			TranscriptionStream:        true,
			Embedding:                  true,
			Reasoning:                  true,
			ListModels:                 true,
			ImageGeneration:            true,
			ImageGenerationStream:      true,
			ImageEdit:                  true,
			ImageEditStream:            true,
			ImageVariation:             false, // dall-e-2 is deprecated and no other OpenAI model supports image variations
			VideoGeneration:            false, // disabled for now because of long running operations
			VideoRetrieve:              false,
			VideoRemix:                 false,
			VideoDownload:              false,
			VideoList:                  false,
			VideoDelete:                false,
			BatchCreate:                true,
			BatchList:                  true,
			BatchRetrieve:              true,
			BatchCancel:                true,
			BatchResults:               true,
			FileUpload:                 true,
			FileList:                   true,
			FileRetrieve:               true,
			FileDelete:                 true,
			FileContent:                true,
			FileBatchInput:             true,
			CountTokens:                true,
			ResponsesLifecycle:         true,
			ExternalCompaction:         true,
			ChatAudio:                  true,
			StructuredOutputs:          true, // Structured outputs with nullable enum support
			ContainerCreate:            true,
			ContainerList:              true,
			ContainerRetrieve:          true,
			ContainerDelete:            true,
			ContainerFileCreate:        true,
			ContainerFileList:          true,
			ContainerFileRetrieve:      true,
			ContainerFileContent:       true,
			ContainerFileDelete:        true,
			PromptCaching:              true,
			PassthroughAPI:             true,
			WebSocketResponses:         true,
			Realtime:                   false,
		},
		RealtimeModel: "gpt-4o-realtime-preview",
	}

	t.Run("OpenAITests", func(t *testing.T) {
		llmtests.RunAllComprehensiveTests(t, client, ctx, testConfig)
	})
}

// TestOpenAIDisableStoreForcesStoreFalse verifies that openai_config.disable_store forces store=false on chat and
// responses requests, including a passthrough extra_params store, without rewriting the caller's request that fallbacks share.
func TestOpenAIDisableStoreForcesStoreFalse(t *testing.T) {
	for _, api := range []string{"chat", "responses"} {
		for _, streaming := range []bool{false, true} {
			for _, mode := range []string{"typed", "passthrough"} {
				t.Run(fmt.Sprintf("%s/stream=%v/%s", api, streaming, mode), func(t *testing.T) {
					var body []byte
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						body, _ = io.ReadAll(r.Body)
						switch {
						case api == "chat" && streaming:
							w.Header().Set("Content-Type", "text/event-stream")
							_, _ = w.Write([]byte("data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
						case api == "chat":
							w.Header().Set("Content-Type", "application/json")
							_, _ = w.Write([]byte(`{"id":"c1","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
						case streaming:
							w.Header().Set("Content-Type", "text/event-stream")
							_, _ = w.Write([]byte("data: {\"type\":\"response.completed\",\"sequence_number\":0,\"response\":{\"id\":\"resp_1\",\"object\":\"response\",\"created_at\":1,\"status\":\"completed\",\"model\":\"m\",\"output\":[]}}\n\n"))
						default:
							w.Header().Set("Content-Type", "application/json")
							_, _ = w.Write([]byte(`{"id":"resp_1","object":"response","created_at":1,"status":"completed","model":"m","output":[]}`))
						}
					}))
					defer server.Close()

					provider := openai.NewOpenAIProvider(&schemas.ProviderConfig{
						NetworkConfig: schemas.NetworkConfig{BaseURL: server.URL, DefaultRequestTimeoutInSeconds: 10, AllowPrivateNetwork: true},
						OpenAIConfig:  &schemas.OpenAIConfig{DisableStore: true},
					}, oauthTestLogger{})
					ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
					var extraParams map[string]interface{}
					if mode == "passthrough" {
						ctx.SetValue(schemas.BifrostContextKeyPassthroughExtraParams, true)
						extraParams = map[string]interface{}{"store": true}
					}
					key := schemas.Key{Value: *schemas.NewSecretVar("test-key")}
					postHookRunner := func(_ *schemas.BifrostContext, result *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
						return result, err
					}

					var callerStore *bool
					var callerExtra map[string]interface{}
					if api == "chat" {
						req := &schemas.BifrostChatRequest{
							Provider: schemas.OpenAI,
							Model:    "gpt-4o-mini",
							Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hello")}}},
							Params:   &schemas.ChatParameters{Store: schemas.Ptr(true), ExtraParams: extraParams},
						}
						if streaming {
							stream, bErr := provider.ChatCompletionStream(ctx, postHookRunner, nil, key, req)
							if bErr != nil {
								t.Fatalf("ChatCompletionStream returned error: %v", llmtests.GetErrorMessage(bErr))
							}
							for range stream {
							}
						} else if _, bErr := provider.ChatCompletion(ctx, key, req); bErr != nil {
							t.Fatalf("ChatCompletion returned error: %v", llmtests.GetErrorMessage(bErr))
						}
						callerStore, callerExtra = req.Params.Store, req.Params.ExtraParams
					} else {
						req := &schemas.BifrostResponsesRequest{
							Provider: schemas.OpenAI,
							Model:    "gpt-4o-mini",
							Input:    []schemas.ResponsesMessage{llmtests.CreateBasicResponsesMessage("hello")},
							Params:   &schemas.ResponsesParameters{Store: schemas.Ptr(true), ExtraParams: extraParams},
						}
						if streaming {
							stream, bErr := provider.ResponsesStream(ctx, postHookRunner, nil, key, req)
							if bErr != nil {
								t.Fatalf("ResponsesStream returned error: %v", llmtests.GetErrorMessage(bErr))
							}
							for range stream {
							}
						} else if _, bErr := provider.Responses(ctx, key, req); bErr != nil {
							t.Fatalf("Responses returned error: %v", llmtests.GetErrorMessage(bErr))
						}
						callerStore, callerExtra = req.Params.Store, req.Params.ExtraParams
					}

					if !strings.Contains(string(body), `"store":false`) || strings.Count(string(body), `"store":`) != 1 {
						t.Fatalf("expected upstream body to contain exactly one \"store\":false, got %s", body)
					}
					if !*callerStore {
						t.Fatalf("caller's Params.Store was rewritten to false")
					}
					if v, ok := callerExtra["store"]; ok && v != true {
						t.Fatalf("caller's ExtraParams store was rewritten to %v", v)
					}
				})
			}
		}
	}
}

// TestContainerFileListFindsTheContainersKey pins that a container's file listing asks each key until
// one owns the container, keeps later pages on that key, and never continues into the next key.
func TestContainerFileListFindsTheContainersKey(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		mu.Lock()
		seen = append(seen, auth+" after="+r.URL.Query().Get("after"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if auth != "Bearer key-b" {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"message":"Container not found","type":"invalid_request_error"}}`))
			return
		}
		if r.URL.Query().Get("after") == "" {
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"cfile-1","object":"container.file"}],"has_more":true}`))
			return
		}
		_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"cfile-2","object":"container.file"}],"has_more":false}`))
	}))
	t.Cleanup(server.Close)

	provider := openai.NewOpenAIProvider(&schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{BaseURL: server.URL, DefaultRequestTimeoutInSeconds: 10, AllowPrivateNetwork: true},
	}, nil)
	keys := []schemas.Key{
		{ID: "a", Value: *schemas.NewSecretVar("key-a")},
		{ID: "b", Value: *schemas.NewSecretVar("key-b")},
		{ID: "c", Value: *schemas.NewSecretVar("key-c")},
	}
	ctx := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)

	first, err := provider.ContainerFileList(ctx, keys, &schemas.BifrostContainerFileListRequest{Provider: schemas.OpenAI, ContainerID: "cntr_1"})
	if err != nil {
		t.Fatalf("first page: %v", err.Error.Message)
	}
	if len(first.Data) != 1 || first.Data[0].ID != "cfile-1" || !first.HasMore || first.After == nil {
		t.Fatalf("first page = %+v", first)
	}

	second, err := provider.ContainerFileList(ctx, keys, &schemas.BifrostContainerFileListRequest{Provider: schemas.OpenAI, ContainerID: "cntr_1", After: first.After})
	if err != nil {
		t.Fatalf("second page: %v", err.Error.Message)
	}
	if len(second.Data) != 1 || second.Data[0].ID != "cfile-2" || second.HasMore || second.After != nil {
		t.Fatalf("second page = %+v", second)
	}

	want := []string{"Bearer key-a after=", "Bearer key-b after=", "Bearer key-b after=cfile-1"}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != len(want) {
		t.Fatalf("upstream calls = %v, want %v", seen, want)
	}
	for i := range want {
		if seen[i] != want[i] {
			t.Fatalf("upstream calls = %v, want %v", seen, want)
		}
	}
}

// TestContainerFileListNotFoundOnEveryKey pins that a container no key owns comes back as the provider's 404.
func TestContainerFileListNotFoundOnEveryKey(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"message":"Container not found","type":"invalid_request_error"}}`))
	}))
	t.Cleanup(server.Close)

	provider := openai.NewOpenAIProvider(&schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{BaseURL: server.URL, DefaultRequestTimeoutInSeconds: 10, AllowPrivateNetwork: true},
	}, nil)
	keys := []schemas.Key{{ID: "a", Value: *schemas.NewSecretVar("key-a")}, {ID: "b", Value: *schemas.NewSecretVar("key-b")}}
	ctx := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)

	_, err := provider.ContainerFileList(ctx, keys, &schemas.BifrostContainerFileListRequest{Provider: schemas.OpenAI, ContainerID: "cntr_missing"})
	if err == nil || err.StatusCode == nil || *err.StatusCode != http.StatusNotFound {
		t.Fatalf("error = %+v, want 404", err)
	}
}

// TestSpeechStreamUnsupportedModelIsBadRequest pins that streaming speech on tts-1 / tts-1-hd
// is rejected before reaching upstream as a caller error (400), not an internal 500.
func TestSpeechStreamUnsupportedModelIsBadRequest(t *testing.T) {
	for _, model := range []string{"tts-1", "tts-1-hd"} {
		t.Run(model, func(t *testing.T) {
			var hits atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				w.WriteHeader(http.StatusOK)
			}))
			defer server.Close()

			provider := openai.NewOpenAIProvider(&schemas.ProviderConfig{
				NetworkConfig: schemas.NetworkConfig{BaseURL: server.URL, DefaultRequestTimeoutInSeconds: 10, AllowPrivateNetwork: true},
			}, oauthTestLogger{})
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			postHookRunner := func(_ *schemas.BifrostContext, result *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
				return result, err
			}
			stream, bErr := provider.SpeechStream(ctx, postHookRunner, nil, schemas.Key{Value: *schemas.NewSecretVar("test-key")}, &schemas.BifrostSpeechRequest{
				Provider: schemas.OpenAI,
				Model:    model,
				Input:    &schemas.SpeechInput{Input: "hello"},
				Params:   &schemas.SpeechParameters{VoiceConfig: &schemas.SpeechVoiceInput{Voice: schemas.Ptr("alloy")}},
			})
			if stream != nil || bErr == nil {
				t.Fatalf("expected an error and no stream, got stream=%v err=%v", stream, bErr)
			}
			if got := bErr.EffectiveHTTPStatus(); got != http.StatusBadRequest {
				t.Fatalf("expected HTTP status 400, got %d: %s", got, bErr)
			}
			if bErr.Error == nil || bErr.Error.Type == nil || *bErr.Error.Type != "invalid_request_error" {
				t.Fatalf("expected error type invalid_request_error, got %s", bErr)
			}
			if hits.Load() != 0 {
				t.Fatalf("expected no upstream call, got %d", hits.Load())
			}
		})
	}
}

// batchResultsUpstream serves a completed batch whose result file holds one
// good line and one malformed line carrying marker, logging every path it is asked for.
func batchResultsUpstream(t *testing.T, marker string) *httptest.Server {
	t.Helper()
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/content") || strings.HasSuffix(r.URL.Path, "/results"):
			_, _ = w.Write([]byte(`{"id":"r1","custom_id":"a","response":{"status_code":200,"body":{}},"result":{"type":"succeeded"}}` + "\n" + `{"custom_id": ` + marker + ` not json` + "\n"))
		case strings.Contains(r.URL.Path, "/batches/"):
			_, _ = w.Write([]byte(`{"id":"b1","object":"batch","type":"message_batch","endpoint":"/v1/chat/completions","status":"completed","processing_status":"ended","output_file_id":"file-1","results_url":"` + server.URL + `/v1/messages/batches/b1/results","request_counts":{"total":2,"completed":2,"failed":0}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

// requireParseErrorsNameNoPayload checks that a batch results response reports
// the malformed line as a parse error whose message holds no part of it.
func requireParseErrorsNameNoPayload(t *testing.T, resp *schemas.BifrostBatchResultsResponse, bifrostErr *schemas.BifrostError, marker string) {
	t.Helper()
	require.Nil(t, bifrostErr)
	require.NotNil(t, resp)
	require.NotEmpty(t, resp.ExtraFields.ParseErrors, "the malformed line is reported")
	for _, parseErr := range resp.ExtraFields.ParseErrors {
		require.NotContains(t, parseErr.Message, marker, "the parse error returned to the caller and the post-hooks quotes the line")
		require.Contains(t, parseErr.Message, "failed to parse a provider payload")
	}
}

// TestOpenAIBatchResultsParseErrorsNameNoPayload: a malformed result line is
// reported by its kind and length, never quoted.
func TestOpenAIBatchResultsParseErrorsNameNoPayload(t *testing.T) {
	const marker = "batch-marker-71"
	server := batchResultsUpstream(t, marker)
	provider := openai.NewOpenAIProvider(&schemas.ProviderConfig{NetworkConfig: schemas.NetworkConfig{BaseURL: server.URL, DefaultRequestTimeoutInSeconds: 10, AllowPrivateNetwork: true}}, oauthTestLogger{})
	resp, bifrostErr := provider.BatchResults(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), []schemas.Key{{Value: *schemas.NewSecretVar("sk-test")}}, &schemas.BifrostBatchResultsRequest{Provider: schemas.OpenAI, BatchID: "b1"})
	requireParseErrorsNameNoPayload(t, resp, bifrostErr, marker)
}
