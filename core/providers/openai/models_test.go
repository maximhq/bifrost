package openai

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// The OpenAI-compatible list keeps OpenAI's shape: Bifrost-only fields such as reasoning.supported stay off it.
func TestToOpenAIListModelsResponse_OmitsThinking(t *testing.T) {
	resp := ToOpenAIListModelsResponse(&schemas.BifrostListModelsResponse{Data: []schemas.Model{
		{ID: "gemini/gemini-2.5-pro", Reasoning: &schemas.ModelReasoning{Supported: schemas.Ptr(true)}},
	}})
	body, err := json.Marshal(resp)
	require.NoError(t, err)
	require.NotContains(t, string(body), "reasoning")
}

func TestListModelsByKeyResponseShapes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name             string
		body             string
		wantID           string
		wantOwnedBy      string
		wantContext      int
		wantArchitecture *schemas.Architecture
		wantPricing      *schemas.Pricing
		wantParams       []string
	}{
		{
			name:        "OpenAI envelope",
			body:        `{"object":"list","data":[{"id":"gpt-5","owned_by":"openai","context_window":128000}]}`,
			wantID:      "test/gpt-5",
			wantOwnedBy: "openai",
			wantContext: 128000,
		},
		{
			// Together's own numeric rate card is not the OpenRouter string shape: the list
			// still loads and the row carries no pricing, so the model catalog can price it.
			name:        "Together array",
			body:        `[{"id":"zai-org/GLM-5.2","organization":"Z.ai","context_length":131072,"pricing":{"hourly":0,"input":0.88,"output":0.88,"base":0,"finetune":0}}]`,
			wantID:      "test/zai-org/GLM-5.2",
			wantOwnedBy: "Z.ai",
			wantContext: 131072,
		},
		{
			name:        "OpenAI envelope with numeric rate card",
			body:        `{"object":"list","data":[{"id":"glm-5.2","owned_by":"z.ai","context_window":131072,"pricing":{"prompt":0.88,"completion":0.88}}]}`,
			wantID:      "test/glm-5.2",
			wantOwnedBy: "z.ai",
			wantContext: 131072,
		},
		{
			// An OpenAI-compatible gateway row in the OpenRouter shape. An explicit "0" rate is a
			// known price, not a missing one.
			name:        "OpenAI envelope with gateway catalog metadata",
			body:        `{"object":"list","data":[{"id":"vendor/model-x","owned_by":"vendor","context_window":256000,"architecture":{"modality":"text->text","input_modalities":["text","image"],"output_modalities":["text"]},"pricing":{"prompt":"0.000004","completion":"0.000012","input_cache_read":"0.000001","input_cache_write":"0"},"supported_parameters":["tools","reasoning","reasoning_effort:xhigh"]}]}`,
			wantID:      "test/vendor/model-x",
			wantOwnedBy: "vendor",
			wantContext: 256000,
			wantArchitecture: &schemas.Architecture{
				Modality:         schemas.Ptr("text->text"),
				InputModalities:  []string{"text", "image"},
				OutputModalities: []string{"text"},
			},
			wantPricing: &schemas.Pricing{
				Prompt:          schemas.Ptr("0.000004"),
				Completion:      schemas.Ptr("0.000012"),
				InputCacheRead:  schemas.Ptr("0.000001"),
				InputCacheWrite: schemas.Ptr("0"),
			},
			wantParams: []string{"tools", "reasoning", "reasoning_effort:xhigh"},
		},
		{
			// Another catalog's architecture and supported_parameters shapes drop those fields
			// instead of failing the whole list.
			name:        "OpenAI envelope with foreign architecture and parameters",
			body:        `{"object":"list","data":[{"id":"llama-x","owned_by":"meta","context_window":8192,"architecture":"llama","supported_parameters":17}]}`,
			wantID:      "test/llama-x",
			wantOwnedBy: "meta",
			wantContext: 8192,
		},
		{
			// Blocks whose every value is an empty string name no rate or architecture, so they
			// drop like absent ones and the model catalog can still fill them in.
			name:        "OpenAI envelope with blank pricing and architecture",
			body:        `{"object":"list","data":[{"id":"blank-x","owned_by":"vendor","context_window":4096,"architecture":{"modality":"","tokenizer":""},"pricing":{"prompt":"","completion":""}}]}`,
			wantID:      "test/blank-x",
			wantOwnedBy: "vendor",
			wantContext: 4096,
		},
		{
			// A "0" rate is a known price and keeps the block; blank values beside it drop.
			name:        "OpenAI envelope with a zero rate beside blank ones",
			body:        `{"object":"list","data":[{"id":"free-x","owned_by":"vendor","context_window":4096,"architecture":{"modality":"","tokenizer":"cl100k"},"pricing":{"prompt":"0","completion":""}}]}`,
			wantID:      "test/free-x",
			wantOwnedBy: "vendor",
			wantContext: 4096,
			wantArchitecture: &schemas.Architecture{
				Tokenizer: schemas.Ptr("cl100k"),
			},
			wantPricing: &schemas.Pricing{
				Prompt: schemas.Ptr("0"),
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(test.body))
			}))
			defer server.Close()

			response, bifrostErr := ListModelsByKey(
				schemas.NewBifrostContext(context.Background(), schemas.NoDeadline),
				&fasthttp.Client{},
				server.URL,
				schemas.Key{Models: schemas.WhiteList{"*"}},
				false,
				nil,
				schemas.ModelProvider("test"),
				false,
				false,
			)

			require.Nil(t, bifrostErr)
			require.Len(t, response.Data, 1)
			require.Equal(t, test.wantID, response.Data[0].ID)
			require.Equal(t, schemas.Ptr(test.wantOwnedBy), response.Data[0].OwnedBy)
			require.Equal(t, schemas.Ptr(test.wantContext), response.Data[0].ContextLength)
			require.Equal(t, test.wantArchitecture, response.Data[0].Architecture)
			require.Equal(t, test.wantPricing, response.Data[0].Pricing)
			require.Equal(t, test.wantParams, response.Data[0].SupportedParameters)
		})
	}
}

// The OpenAI-compatible /v1/models output re-exports the metadata, so a client behind
// Bifrost sees the same rate card and parameters the upstream gateway published.
func TestToOpenAIListModelsResponseKeepsCatalogMetadata(t *testing.T) {
	t.Parallel()

	response := ToOpenAIListModelsResponse(&schemas.BifrostListModelsResponse{Data: []schemas.Model{{
		ID:                  "test/vendor/model-x",
		Architecture:        &schemas.Architecture{InputModalities: []string{"text"}},
		Pricing:             &schemas.Pricing{Prompt: schemas.Ptr("0.000004")},
		SupportedParameters: []string{"tools"},
	}}})

	body, err := sonic.Marshal(response.Data[0])
	require.NoError(t, err)
	require.JSONEq(t, `{"id":"test/vendor/model-x","object":"model","owned_by":"","architecture":{"input_modalities":["text"]},"pricing":{"prompt":"0.000004"},"supported_parameters":["tools"]}`, string(body))
}

// Catalog enrichment can attach an empty pricing block (an entry without cost fields) or a blank
// architecture. Both OpenAI-compatible outputs omit them instead of emitting "pricing":{}, and
// keep populated blocks with explicit "0" rates.
func TestToOpenAIModelResponsesOmitBlankCatalogMetadata(t *testing.T) {
	t.Parallel()

	blank := schemas.Model{
		ID:           "test/blank-x",
		Architecture: &schemas.Architecture{Modality: schemas.Ptr("")},
		Pricing:      &schemas.Pricing{},
	}
	zero := schemas.Model{
		ID:           "test/free-x",
		Architecture: &schemas.Architecture{OutputModalities: []string{"text"}},
		Pricing:      &schemas.Pricing{Prompt: schemas.Ptr("0")},
	}

	list := ToOpenAIListModelsResponse(&schemas.BifrostListModelsResponse{Data: []schemas.Model{blank, zero}})
	body, err := sonic.Marshal(list.Data)
	require.NoError(t, err)
	require.JSONEq(t, `[{"id":"test/blank-x","object":"model","owned_by":""},{"id":"test/free-x","object":"model","owned_by":"","architecture":{"output_modalities":["text"]},"pricing":{"prompt":"0"}}]`, string(body))

	retrieved := ToOpenAIModelRetrieveResponse(&schemas.BifrostModelRetrieveResponse{Model: blank})
	body, err = sonic.Marshal(retrieved)
	require.NoError(t, err)
	require.JSONEq(t, `{"id":"test/blank-x","object":"model","owned_by":""}`, string(body))

	retrieved = ToOpenAIModelRetrieveResponse(&schemas.BifrostModelRetrieveResponse{Model: zero})
	body, err = sonic.Marshal(retrieved)
	require.NoError(t, err)
	require.JSONEq(t, `{"id":"test/free-x","object":"model","owned_by":"","architecture":{"output_modalities":["text"]},"pricing":{"prompt":"0"}}`, string(body))
}

// BenchmarkOpenAIListModelsConversion measures decoding a /v1/models body and converting it to
// Bifrost models, for rows without catalog metadata and for rows carrying architecture, pricing
// and supported_parameters.
func BenchmarkOpenAIListModelsConversion(b *testing.B) {
	rows := func(row string) []byte {
		var sb strings.Builder
		sb.WriteString(`{"object":"list","data":[`)
		for i := range 200 {
			if i > 0 {
				sb.WriteByte(',')
			}
			fmt.Fprintf(&sb, row, i)
		}
		sb.WriteString(`]}`)
		return []byte(sb.String())
	}
	cases := []struct {
		name string
		body []byte
	}{
		{"plain", rows(`{"id":"model-%d","object":"model","owned_by":"vendor","created":1700000000}`)},
		{"metadata", rows(`{"id":"model-%d","object":"model","owned_by":"vendor","created":1700000000,"architecture":{"modality":"text->text","input_modalities":["text","image"],"output_modalities":["text"]},"pricing":{"prompt":"0.000004","completion":"0.000012"},"supported_parameters":["tools","reasoning","temperature"]}`)},
	}
	for _, c := range cases {
		b.Run(c.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				var resp OpenAIListModelsResponse
				if err := sonic.Unmarshal(c.body, &resp); err != nil {
					b.Fatal(err)
				}
				if out := resp.ToBifrostListModelsResponse("test", schemas.WhiteList{"*"}, nil, nil, false); len(out.Data) != 200 {
					b.Fatalf("converted %d models", len(out.Data))
				}
			}
		})
	}
}

func TestModelRetrieveKeepsCatalogMetadata(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"id":"model-x","object":"model","owned_by":"vendor","architecture":{"output_modalities":["text"]},"pricing":{"prompt":"0.000004"},"supported_parameters":["tools"]}`))
	}))
	defer server.Close()

	response, bifrostErr := HandleOpenAIModelRetrieveRequest(
		schemas.NewBifrostContext(context.Background(), schemas.NoDeadline),
		&fasthttp.Client{},
		server.URL+"/v1/models/model-x",
		schemas.Key{},
		nil,
		schemas.ModelProvider("test"),
		false,
		false,
	)

	require.Nil(t, bifrostErr)
	require.Equal(t, &schemas.Architecture{OutputModalities: []string{"text"}}, response.Architecture)
	require.Equal(t, &schemas.Pricing{Prompt: schemas.Ptr("0.000004")}, response.Pricing)
	require.Equal(t, []string{"tools"}, response.SupportedParameters)
}

func TestModelRetrieveResponseShape(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"id":"gpt-6-astra","object":"model","created":1686935002,"owned_by":"openai","shutdown_date":"2026-10-23"}`))
	}))
	defer server.Close()

	response, bifrostErr := HandleOpenAIModelRetrieveRequest(
		schemas.NewBifrostContext(context.Background(), schemas.NoDeadline),
		&fasthttp.Client{},
		server.URL+"/v1/models/gpt-6-astra",
		schemas.Key{},
		nil,
		schemas.ModelProvider("test"),
		false,
		false,
	)

	require.Nil(t, bifrostErr)
	require.Equal(t, "test/gpt-6-astra", response.ID)
	require.Equal(t, schemas.Ptr("openai"), response.OwnedBy)
	require.Equal(t, schemas.Ptr(int64(1686935002)), response.Created)
	require.Equal(t, schemas.Ptr("2026-10-23"), response.ShutdownDate)
}

func TestModelRetrieveUpstreamErrorIsPropagated(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"message":"The model 'nope' does not exist","type":"invalid_request_error","code":"model_not_found"}}`))
	}))
	defer server.Close()

	response, bifrostErr := HandleOpenAIModelRetrieveRequest(
		schemas.NewBifrostContext(context.Background(), schemas.NoDeadline),
		&fasthttp.Client{},
		server.URL+"/v1/models/nope",
		schemas.Key{},
		nil,
		schemas.ModelProvider("test"),
		false,
		false,
	)

	require.Nil(t, response)
	require.NotNil(t, bifrostErr)
	require.Equal(t, schemas.Ptr(http.StatusNotFound), bifrostErr.StatusCode)
	require.Contains(t, bifrostErr.Error.Message, "does not exist")
}

func TestToOpenAIListModelsResponseObject(t *testing.T) {
	t.Parallel()

	empty := ToOpenAIListModelsResponse(&schemas.BifrostListModelsResponse{})
	require.Equal(t, "list", empty.Object)
	require.NotNil(t, empty.Data)
	require.Empty(t, empty.Data)

	response := ToOpenAIListModelsResponse(&schemas.BifrostListModelsResponse{
		Data: []schemas.Model{{ID: "openai/gpt-4o"}},
	})
	require.Equal(t, "list", response.Object)
	require.Len(t, response.Data, 1)
	require.Equal(t, "model", response.Data[0].Object)
	require.Equal(t, "openai/gpt-4o", response.Data[0].ID)
}
