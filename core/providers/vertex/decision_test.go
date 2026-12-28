package vertex

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/providers/gemini"
	"github.com/maximhq/bifrost/core/providers/openai"
	"github.com/maximhq/bifrost/core/providers/typesafe"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"golang.org/x/oauth2"
)

// vertexDecisionCall is what one Decisions request carried to Vertex.
type vertexDecisionCall struct{ host, path, query, auth, userProject, body string }

const vertexDecisionAnswer = `{"answers":{"is_damaged":{"type":"noul","noul":0.93,"confidence":0.93}},"usage":{"total_input_tokens":95,"total_output_tokens":0,"total_tokens":95,"input_tokens_by_modality":[{"modality":"text","tokens":95}]}}`

// newVertexDecisionTestProvider returns a provider whose requests reach handler
// whatever host they name, and a key in region carrying both an API key and
// credentials whose token source is a fixed token. Each request is recorded on
// the returned channel.
func newVertexDecisionTestProvider(t *testing.T, region string, status int, answer string) (*VertexProvider, schemas.Key, chan vertexDecisionCall) {
	t.Helper()
	calls := make(chan vertexDecisionCall, 4)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		calls <- vertexDecisionCall{r.Host, r.URL.Path, r.URL.RawQuery, r.Header.Get("Authorization"), r.Header.Get("X-Goog-User-Project"), string(raw)}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("x-request-id", "vertex-request-1")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, answer)
	}))
	t.Cleanup(server.Close)

	config := &schemas.ProviderConfig{NetworkConfig: schemas.NetworkConfig{DefaultRequestTimeoutInSeconds: 10}}
	config.CheckAndSetDefaults()
	provider, err := NewVertexProvider(config, nil)
	require.NoError(t, err)
	dial := func(string) (net.Conn, error) { return net.Dial("tcp", server.Listener.Addr().String()) }
	provider.client = &fasthttp.Client{Dial: dial, TLSConfig: &tls.Config{InsecureSkipVerify: true}}

	key := schemas.Key{Value: *schemas.NewSecretVar("must-not-send-api-key"), VertexKeyConfig: &schemas.VertexKeyConfig{
		ProjectID:       *schemas.NewSecretVar("test-project"),
		Region:          *schemas.NewSecretVar(region),
		AuthCredentials: *schemas.NewSecretVar(`{"type":"service_account"}`),
	}}
	provider.tokenSources.Store(getClientKey(vertexCredentialIdentity(key)), oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "test-token"}))
	return provider, key, calls
}

// receiveDecisionCall returns the request the test server recorded, failing the
// test with what Decision returned when no request reaches the server within 5s,
// as when the request fails before it is sent.
func receiveDecisionCall(t *testing.T, calls <-chan vertexDecisionCall, bifrostErr *schemas.BifrostError) vertexDecisionCall {
	t.Helper()
	select {
	case call := <-calls:
		return call
	case <-time.After(5 * time.Second):
		message := "<nil>"
		if bifrostErr != nil && bifrostErr.Error != nil {
			message = bifrostErr.Error.Message
		}
		t.Fatalf("no decisions request reached Vertex within 5s; Decision returned: %s", message)
		return vertexDecisionCall{}
	}
}

func vertexDecisionRequest(model string) *schemas.BifrostDecisionRequest {
	return &schemas.BifrostDecisionRequest{
		Provider: schemas.Vertex,
		Model:    model,
		Input:    schemas.DecisionInput{Text: schemas.Ptr("The vase arrived shattered.")},
		Questions: []schemas.DecisionQuestion{{
			Type: schemas.DecisionTypePredicate, Name: schemas.Ptr("is_damaged"), Instructions: schemas.NewDecisionText("Is the item damaged?"),
		}},
	}
}

// geminiDecisionBodyFor is the Gemini API's Decisions body for request, encoded
// as the providers encode it.
func geminiDecisionBodyFor(t *testing.T, request *schemas.BifrostDecisionRequest) string {
	t.Helper()
	native, err := gemini.ToGeminiDecisionRequest(request)
	require.NoError(t, err)
	body, err := providerUtils.MarshalSorted(native)
	require.NoError(t, err)
	return string(body)
}

// TestVertexDecisionCallsTheLocationsDecisionsEndpoint pins the endpoint a
// decision goes to for each kind of location: the global host, the us and eu
// multi-region hosts, and a single region's own host, which is sent as it is
// for Vertex to answer. The call carries the OAuth token only: no API key and
// no quota project.
func TestVertexDecisionCallsTheLocationsDecisionsEndpoint(t *testing.T) {
	for _, tc := range []struct{ region, host string }{
		{"global", "aiplatform.googleapis.com"},
		{"us", "aiplatform.us.rep.googleapis.com"},
		{"eu", "aiplatform.eu.rep.googleapis.com"},
		{"us-central1", "us-central1-aiplatform.googleapis.com"},
	} {
		t.Run(tc.region, func(t *testing.T) {
			provider, key, calls := newVertexDecisionTestProvider(t, tc.region, http.StatusOK, vertexDecisionAnswer)
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			resp, bifrostErr := provider.Decision(ctx, key, vertexDecisionRequest("gemini-decision-2"))
			call := receiveDecisionCall(t, calls, bifrostErr)
			require.Nil(t, bifrostErr)

			assert.Equal(t, tc.host, call.host)
			assert.Equal(t, "/v1beta1/projects/test-project/locations/"+tc.region+"/decisions", call.path)
			assert.Empty(t, call.query, "the key's API key is never sent")
			assert.Equal(t, "Bearer test-token", call.auth)
			assert.Empty(t, call.userProject)

			require.Len(t, resp.Answers, 1)
			assert.Equal(t, "is_damaged", *resp.Answers[0].Name)
			assert.Equal(t, 0.93, *resp.Answers[0].Probability)
			assert.Equal(t, 95, resp.Usage.PromptTokens)
			assert.Equal(t, "gemini-decision-2", resp.Model)
		})
	}
}

// TestVertexDecisionSendsTheGeminiBodyOnEveryRoute drives each route's own
// request type into the Vertex call: the neutral request /v1/decisions and the
// Go SDK build, /openai/v1/decisions' OpenAI request, and
// /typesafe/v1/systemone's Typesafe request. Each reaches Vertex as the Gemini
// API's Decisions body for the same request, media, Cloud Storage URIs and
// processing options included.
func TestVertexDecisionSendsTheGeminiBodyOnEveryRoute(t *testing.T) {
	neutral := &schemas.BifrostDecisionRequest{
		Provider: schemas.Vertex,
		Model:    "gemini-decision-2",
		Input: schemas.DecisionInput{Messages: []schemas.DecisionInputMessage{{Role: "user", Content: schemas.DecisionInputContent{Parts: []schemas.DecisionInputPart{
			{Type: schemas.DecisionInputPartTypeText, Text: schemas.NewDecisionText("Return request 8821: photo, voicemail and invoice.")},
			{Type: schemas.DecisionInputPartTypeImage, ImageURL: schemas.Ptr("gs://bucket/photo.jpg"), Detail: schemas.Ptr("low")},
			{Type: schemas.DecisionInputPartTypeFile, URL: schemas.Ptr("gs://bucket/voicemail.mp3"), MimeType: schemas.Ptr("audio/mpeg"),
				Processing: &schemas.DecisionMediaProcessing{VideoMetadata: &schemas.VideoMetadata{StartOffset: schemas.Ptr("0s"), EndOffset: schemas.Ptr("10s")}}},
			{Type: schemas.DecisionInputPartTypeFile, Data: schemas.DecisionData{File: []byte("%PDF-1.4 invoice")}, MimeType: schemas.Ptr("application/pdf"),
				Processing: &schemas.DecisionMediaProcessing{PageOptions: &schemas.DecisionPageOptions{StartPage: schemas.Ptr(2), EndPage: schemas.Ptr(2)}}},
		}}}}},
		Questions: []schemas.DecisionQuestion{
			{Type: schemas.DecisionTypePredicate, Name: schemas.Ptr("is_damaged"), Instructions: schemas.NewDecisionText("Is the item damaged?")},
			{Type: schemas.DecisionTypeChoice, Name: schemas.Ptr("next_action"), Instructions: schemas.NewDecisionText("What next?"),
				Choices: []schemas.DecisionChoice{{Value: schemas.DecisionScalar{Str: schemas.Ptr("refund")}}, {Value: schemas.DecisionScalar{Str: schemas.Ptr("replace")}}}},
			{Type: schemas.DecisionTypeScore, Name: schemas.Ptr("severity"), Instructions: schemas.NewDecisionText("How severe?"),
				Levels: []schemas.DecisionLevel{{Label: "0", Description: schemas.NewDecisionText("none")}, {Label: "1", Description: schemas.NewDecisionText("major")}}},
		},
	}

	fromOpenAI := func(t *testing.T) *schemas.BifrostDecisionRequest {
		var native openai.OpenAIDecisionRequest
		require.NoError(t, schemas.Unmarshal([]byte(`{"model":"vertex/gemini-decision-2","input":[{"role":"user","content":[
			{"type":"input_text","text":"Customer photo for return request 8821."},
			{"type":"input_image","image_url":"https://example.com/photo.jpg","detail":"high"}]}],
			"questions":[{"type":"predicate","name":"is_damaged","instructions":"Is the item damaged?"}]}`), &native))
		request, err := native.ToBifrostDecisionRequest()
		require.NoError(t, err)
		return request
	}
	fromTypesafe := func(t *testing.T) *schemas.BifrostDecisionRequest {
		var native typesafe.TypesafeDecisionRequest
		require.NoError(t, schemas.Unmarshal([]byte(`{"model":"vertex/gemini-decision-2","state":{"order":8821,"note":"The vase arrived shattered."},
			"questions":{"is_damaged":{"type":"noul","instructions":"Is the item damaged?","criteria":{"true":"The item is broken.","false":"Only the box is marked."}},
			"next_action":{"type":"choice","instructions":"What next?","criteria":{"refund":"Refund it.","replace":"Replace it."}}}}`), &native))
		request, err := native.ToBifrostDecisionRequest(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline))
		require.NoError(t, err)
		return request
	}

	for _, tc := range []struct {
		route   string
		request func(*testing.T) *schemas.BifrostDecisionRequest
		has     []string
	}{
		{"/v1/decisions", func(*testing.T) *schemas.BifrostDecisionRequest { return neutral }, []string{
			`"uri":"gs://bucket/photo.jpg"`, `"uri":"gs://bucket/voicemail.mp3"`, `"page_options":{"start_page":2,"end_page":2}`, `"end_offset":"10s"`,
		}},
		{"/openai/v1/decisions", fromOpenAI, []string{`"uri":"https://example.com/photo.jpg"`, `"resolution":"high"`}},
		{"/typesafe/v1/systemone", fromTypesafe, []string{`"true_description":"The item is broken."`, `"criteria":{"refund":"Refund it.","replace":"Replace it."}`}},
	} {
		t.Run(tc.route, func(t *testing.T) {
			request := tc.request(t)
			require.Equal(t, schemas.Vertex, request.Provider)
			require.Equal(t, "gemini-decision-2", request.Model)

			provider, key, calls := newVertexDecisionTestProvider(t, "global", http.StatusOK, `{"answers":{}}`)
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			_, bifrostErr := provider.Decision(ctx, key, request)
			call := receiveDecisionCall(t, calls, bifrostErr)
			// The server answers no question, so the call ends in the missing-answer
			// error after the request was sent, and in no other error.
			require.NotNil(t, bifrostErr)
			assert.Contains(t, bifrostErr.Error.Message, "returned no answer")
			assert.JSONEq(t, geminiDecisionBodyFor(t, request), call.body)
			for _, fragment := range tc.has {
				assert.Contains(t, call.body, fragment)
			}
		})
	}
}

// TestVertexDecisionNamesTheModelByItsBareID pins that the model reaches Vertex
// without the models/ prefix the Gemini API and the name gate accept, since
// Vertex refuses it.
func TestVertexDecisionNamesTheModelByItsBareID(t *testing.T) {
	for _, model := range []string{"gemini-decision-2", "models/gemini-decision-2", "Models/gemini-decision-2"} {
		t.Run(model, func(t *testing.T) {
			native, err := toVertexDecisionRequest(vertexDecisionRequest(model))
			require.NoError(t, err)
			assert.Equal(t, "gemini-decision-2", native.Model)
		})
	}
}

// TestVertexDecisionServesDecisionModelsOnly pins that a model the name gate
// does not take is reported as unsupported without a call, so the compat
// plugin can emulate it, and that a datasheet row saying so serves it natively.
func TestVertexDecisionServesDecisionModelsOnly(t *testing.T) {
	provider, key, calls := newVertexDecisionTestProvider(t, "global", http.StatusOK, vertexDecisionAnswer)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	_, bifrostErr := provider.Decision(ctx, key, vertexDecisionRequest("gemini-3-flash"))
	require.NotNil(t, bifrostErr)
	require.NotNil(t, bifrostErr.Error.Code)
	assert.Equal(t, "unsupported_operation", *bifrostErr.Error.Code)
	assert.Empty(t, calls, "a chat model is not sent to the decisions endpoint")

	yes := true
	schemas.SetCapabilityResolver(func(provider schemas.ModelProvider, model string) *schemas.ModelCapabilities {
		if provider == schemas.Vertex && model == "my-decider" {
			return &schemas.ModelCapabilities{SupportsDecisions: &yes}
		}
		return nil
	})
	t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })
	_, bifrostErr = provider.Decision(ctx, key, vertexDecisionRequest("my-decider"))
	require.Nil(t, bifrostErr)
	assert.Len(t, calls, 1)
}

// TestVertexDecisionErrors pins how each error Vertex answers is reported: a
// Decisions error keeps its string code, its message and the provider's request
// ID, a 429's Retry-After is kept, a blocked input (answered 200) becomes a 400 carrying its block reason,
// and an error Google answers before Decisions, such as a refused credential,
// is parsed as Vertex's usual error and drops the cached token source.
func TestVertexDecisionErrors(t *testing.T) {
	t.Run("decisions error", func(t *testing.T) {
		provider, key, _ := newVertexDecisionTestProvider(t, "global", http.StatusNotFound,
			`{"error":{"message":"Publisher model gemini-decision-1 was not found or your project does not have access to it.","code":"not_found"}}`)
		_, bifrostErr := provider.Decision(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), key, vertexDecisionRequest("gemini-decision-1"))
		require.NotNil(t, bifrostErr)
		assert.Equal(t, http.StatusNotFound, *bifrostErr.StatusCode)
		assert.Equal(t, "not_found", *bifrostErr.Error.Code)
		assert.True(t, strings.HasPrefix(bifrostErr.Error.Message, "Publisher model gemini-decision-1 was not found"), bifrostErr.Error.Message)
		assert.Equal(t, "vertex-request-1", bifrostErr.ExtraFields.ProviderRequestIDs["x-request-id"], "the provider's request ID is kept")
	})

	t.Run("rate limited", func(t *testing.T) {
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"message":"Resource exhausted. Please try again later.","code":"too_many_requests"}}`)
		}))
		t.Cleanup(server.Close)
		provider, key, _ := newVertexDecisionTestProvider(t, "global", http.StatusOK, vertexDecisionAnswer)
		provider.client = &fasthttp.Client{Dial: func(string) (net.Conn, error) { return net.Dial("tcp", server.Listener.Addr().String()) }, TLSConfig: &tls.Config{InsecureSkipVerify: true}}
		_, bifrostErr := provider.Decision(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), key, vertexDecisionRequest("gemini-decision-2"))
		require.NotNil(t, bifrostErr)
		assert.Equal(t, http.StatusTooManyRequests, *bifrostErr.StatusCode)
		assert.Equal(t, "too_many_requests", *bifrostErr.Error.Code)
		assert.Equal(t, int64(7000), bifrostErr.ExtraFields.RetryAfter)
	})

	t.Run("blocked input", func(t *testing.T) {
		provider, key, _ := newVertexDecisionTestProvider(t, "global", http.StatusOK,
			`{"answers":{},"prompt_feedback":{"block_reason":"prohibited_content","block_reason_message":"The input was blocked."},"usage":{"total_input_tokens":12}}`)
		_, bifrostErr := provider.Decision(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), key, vertexDecisionRequest("gemini-decision-2"))
		require.NotNil(t, bifrostErr)
		assert.Equal(t, http.StatusBadRequest, *bifrostErr.StatusCode)
		assert.Equal(t, "prohibited_content", *bifrostErr.Error.Code)
		assert.Equal(t, "The input was blocked.", bifrostErr.Error.Message)
	})

	t.Run("refused credential", func(t *testing.T) {
		provider, key, _ := newVertexDecisionTestProvider(t, "global", http.StatusUnauthorized,
			`{"error":{"code":401,"message":"Request had invalid authentication credentials.","status":"UNAUTHENTICATED"}}`)
		_, bifrostErr := provider.Decision(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), key, vertexDecisionRequest("gemini-decision-2"))
		require.NotNil(t, bifrostErr)
		assert.Equal(t, http.StatusUnauthorized, *bifrostErr.StatusCode)
		assert.Equal(t, "Request had invalid authentication credentials.", bifrostErr.Error.Message)
		require.NotNil(t, bifrostErr.Error.Type)
		assert.Equal(t, "UNAUTHENTICATED", *bifrostErr.Error.Type)
		_, cached := provider.tokenSources.Load(getClientKey(vertexCredentialIdentity(key)))
		assert.False(t, cached, "a refused credential's token source is dropped")
	})
}

// BenchmarkToVertexDecisionRequest measures building and encoding a decision's
// Vertex body with text, an inline image and a 1 MB inline video: the Gemini
// conversion plus the model name check, the work a Vertex decision adds before
// the call.
func BenchmarkToVertexDecisionRequest(b *testing.B) {
	request := &schemas.BifrostDecisionRequest{
		Provider: schemas.Vertex,
		Model:    "models/gemini-decision-2",
		Input: schemas.DecisionInput{Messages: []schemas.DecisionInputMessage{{Role: "user", Content: schemas.DecisionInputContent{Parts: []schemas.DecisionInputPart{
			{Type: schemas.DecisionInputPartTypeText, Text: schemas.NewDecisionText("Return request #8821.")},
			{Type: schemas.DecisionInputPartTypeImage, ImageURL: schemas.Ptr("data:image/jpeg;base64," + strings.Repeat("A", 64<<10))},
			{Type: schemas.DecisionInputPartTypeFile, Data: schemas.DecisionData{File: make([]byte, 1<<20)}, MimeType: schemas.Ptr("video/mp4")},
		}}}}},
		Questions: []schemas.DecisionQuestion{{Type: schemas.DecisionTypePredicate, Name: schemas.Ptr("is_damaged"), Instructions: schemas.NewDecisionText("Is the item damaged?")}},
	}
	b.ReportAllocs()
	for b.Loop() {
		native, err := toVertexDecisionRequest(request)
		if err != nil {
			b.Fatal(err)
		}
		if _, err := providerUtils.MarshalSorted(native); err != nil {
			b.Fatal(err)
		}
	}
}
