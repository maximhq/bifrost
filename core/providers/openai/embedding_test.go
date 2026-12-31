package openai_test

import (
	"testing"

	"github.com/maximhq/bifrost/core/providers/openai"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/require"
)

// The OpenAI converter is shared by OpenAI-compatible providers, so its errors must not name openai.
func TestToOpenAIEmbeddingRequestErrorsDoNotNameOpenAI(t *testing.T) {
	text := "hello"
	dims := 8
	cases := map[string][]schemas.EmbeddingInputItem{
		"audio input": {
			{Content: schemas.EmbeddingContent{{Type: schemas.EmbeddingContentPartTypeAudio, Audio: &schemas.EmbeddingMediaPart{URL: schemas.Ptr("https://example.com/a.mp3")}}}},
		},
		"mixed text and tokens": {
			{Content: schemas.EmbeddingContent{{Type: schemas.EmbeddingContentPartTypeText, Text: &text}, {Type: schemas.EmbeddingContentPartTypeTokens, Tokens: []int{1, 2}}}},
		},
		"per-item params": {
			{Content: schemas.EmbeddingContent{{Type: schemas.EmbeddingContentPartTypeText, Text: &text}}, Params: &schemas.EmbeddingParameters{Dimensions: &dims}},
		},
	}
	for name, input := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := openai.ToOpenAIEmbeddingRequest(&schemas.BifrostEmbeddingRequest{
				Provider: schemas.Azure,
				Model:    "text-embedding-3-small",
				Input:    input,
			}, schemas.Azure)
			require.Error(t, err)
			require.Contains(t, err.Error(), "this provider")
			require.NotContains(t, err.Error(), "openai")
		})
	}
}

// task_type/title/auto_truncate are not OpenAI wire fields; strict OpenAI-compatible
// providers (Mistral) reject them with 422, so only encoding_format and dimensions go out.
func TestToOpenAIEmbeddingRequestSendsOnlyOpenAIParams(t *testing.T) {
	text := "hello"
	dims := 8
	format := "float"
	req, err := openai.ToOpenAIEmbeddingRequest(&schemas.BifrostEmbeddingRequest{
		Provider: schemas.Mistral,
		Model:    "mistral-embed",
		Input:    []schemas.EmbeddingInputItem{{Content: schemas.EmbeddingContent{{Type: schemas.EmbeddingContentPartTypeText, Text: &text}}}},
		Params: &schemas.EmbeddingParameters{
			EncodingFormat: &format,
			Dimensions:     &dims,
			TaskType:       schemas.Ptr("RETRIEVAL_QUERY"),
			Title:          schemas.Ptr("t"),
			AutoTruncate:   schemas.Ptr(true),
		},
	}, schemas.Mistral)
	require.NoError(t, err)

	body, err := schemas.MarshalSorted(req)
	require.NoError(t, err)
	require.JSONEq(t, `{"model":"mistral-embed","input":"hello","encoding_format":"float","dimensions":8}`, string(body))
}

// Image parts go out in the content-array shape multimodal OpenAI-compatible
// embedding servers (llama-server) accept, fused per input item.
func TestToOpenAIEmbeddingRequestImageParts(t *testing.T) {
	req, err := openai.ToOpenAIEmbeddingRequest(&schemas.BifrostEmbeddingRequest{
		Provider: schemas.OpenAI,
		Model:    "embeddinggemma-2",
		Input: []schemas.EmbeddingInputItem{
			{Content: schemas.EmbeddingContent{
				{Type: schemas.EmbeddingContentPartTypeText, Text: schemas.Ptr("a red test square")},
				{Type: schemas.EmbeddingContentPartTypeImage, Image: &schemas.EmbeddingMediaPart{Data: schemas.Ptr("data:image/png;base64,iVBORw0KGgo=")}},
			}},
			{Content: schemas.EmbeddingContent{
				{Type: schemas.EmbeddingContentPartTypeImage, Image: &schemas.EmbeddingMediaPart{URL: schemas.Ptr("https://example.com/cat.png")}},
			}},
			{Content: schemas.EmbeddingContent{
				{Type: schemas.EmbeddingContentPartTypeText, Text: schemas.Ptr("text only item")},
			}},
		},
	}, schemas.OpenAI)
	require.NoError(t, err)

	body, err := schemas.MarshalSorted(req)
	require.NoError(t, err)
	require.JSONEq(t, `{"model":"embeddinggemma-2","input":[
		{"content":[{"type":"text","text":"a red test square"},{"type":"image_url","image_url":{"url":"data:image/png;base64,iVBORw0KGgo="}}]},
		{"content":[{"type":"image_url","image_url":{"url":"https://example.com/cat.png"}}]},
		{"content":[{"type":"text","text":"text only item"}]}
	]}`, string(body))
}

// Bare base64 image data with a MIME type becomes a data URI.
func TestToOpenAIEmbeddingRequestImageBareBase64(t *testing.T) {
	req, err := openai.ToOpenAIEmbeddingRequest(&schemas.BifrostEmbeddingRequest{
		Provider: schemas.OpenAI,
		Model:    "embeddinggemma-2",
		Input: []schemas.EmbeddingInputItem{
			{Content: schemas.EmbeddingContent{
				{Type: schemas.EmbeddingContentPartTypeImage, Image: &schemas.EmbeddingMediaPart{Data: schemas.Ptr("aGVsbG8="), MIMEType: schemas.Ptr("image/png")}},
			}},
		},
	}, schemas.OpenAI)
	require.NoError(t, err)

	body, err := schemas.MarshalSorted(req)
	require.NoError(t, err)
	require.JSONEq(t, `{"model":"embeddinggemma-2","input":[{"content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,aGVsbG8="}}]}]}`, string(body))
}

func TestToOpenAIEmbeddingRequestImageErrors(t *testing.T) {
	cases := map[string][]schemas.EmbeddingInputItem{
		"image with both data and url": {
			{Content: schemas.EmbeddingContent{{Type: schemas.EmbeddingContentPartTypeImage, Image: &schemas.EmbeddingMediaPart{Data: schemas.Ptr("aGVsbG8="), URL: schemas.Ptr("https://example.com/a.png")}}}},
		},
		"image without payload": {
			{Content: schemas.EmbeddingContent{{Type: schemas.EmbeddingContentPartTypeImage}}},
		},
		"tokens mixed with image": {
			{Content: schemas.EmbeddingContent{{Type: schemas.EmbeddingContentPartTypeTokens, Tokens: []int{1, 2}}}},
			{Content: schemas.EmbeddingContent{{Type: schemas.EmbeddingContentPartTypeImage, Image: &schemas.EmbeddingMediaPart{URL: schemas.Ptr("https://example.com/a.png")}}}},
		},
	}
	for name, input := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := openai.ToOpenAIEmbeddingRequest(&schemas.BifrostEmbeddingRequest{
				Provider: schemas.OpenAI,
				Model:    "embeddinggemma-2",
				Input:    input,
			}, schemas.OpenAI)
			require.Error(t, err)
		})
	}
}

// The content-array shape also parses back into Bifrost image parts.
func TestOpenAIEmbeddingRequestContentItemsRoundTrip(t *testing.T) {
	var req openai.OpenAIEmbeddingRequest
	require.NoError(t, schemas.Unmarshal([]byte(`{"model":"embeddinggemma-2","input":[{"content":[{"type":"text","text":"a red test square"},{"type":"image_url","image_url":{"url":"data:image/png;base64,iVBORw0KGgo="}}]}]}`), &req))

	bifrostReq, err := req.ToBifrostEmbeddingRequest(nil)
	require.NoError(t, err)
	require.Len(t, bifrostReq.Input, 1)
	require.Len(t, bifrostReq.Input[0].Content, 2)
	require.Equal(t, schemas.EmbeddingContentPartTypeText, bifrostReq.Input[0].Content[0].Type)
	require.Equal(t, "a red test square", *bifrostReq.Input[0].Content[0].Text)
	require.Equal(t, schemas.EmbeddingContentPartTypeImage, bifrostReq.Input[0].Content[1].Type)
	require.Equal(t, "data:image/png;base64,iVBORw0KGgo=", *bifrostReq.Input[0].Content[1].Image.URL)
}

// Invalid content parts are rejected, not silently dropped: a valid sibling
// part must not let an unsupported or empty part slip through.
func TestOpenAIEmbeddingRequestContentItemsRejectInvalidParts(t *testing.T) {
	cases := map[string]string{
		"unsupported type":  `{"model":"m","input":[{"content":[{"type":"text","text":"hello"},{"type":"audio","audio":{"url":"https://example.com/a.mp3"}}]}]}`,
		"empty image url":   `{"model":"m","input":[{"content":[{"type":"text","text":"hello"},{"type":"image_url","image_url":{"url":""}}]}]}`,
		"missing image url": `{"model":"m","input":[{"content":[{"type":"image_url"}]}]}`,
		"missing text":      `{"model":"m","input":[{"content":[{"type":"text"}]}]}`,
		"empty text":        `{"model":"m","input":[{"content":[{"type":"text","text":""}]}]}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			var req openai.OpenAIEmbeddingRequest
			require.NoError(t, schemas.Unmarshal([]byte(body), &req))
			_, err := req.ToBifrostEmbeddingRequest(nil)
			require.Error(t, err)
		})
	}
}

var benchmarkEmbeddingSink interface{}

// Request-path conversion cost for the three embedding input shapes, inbound
// (OpenAI wire -> Bifrost, including the content-part validation) and
// outbound (Bifrost -> OpenAI wire).
func BenchmarkToBifrostEmbeddingRequest(b *testing.B) {
	text := "a small red square"
	imageURL := "data:image/png;base64,iVBORw0KGgo="
	cases := map[string]*openai.OpenAIEmbeddingRequest{
		"text": {
			Model: "text-embedding-3-small",
			Input: &openai.OpenAIEmbeddingInput{Texts: []string{"hello world", "a small red square"}},
		},
		"tokens": {
			Model: "text-embedding-3-small",
			Input: &openai.OpenAIEmbeddingInput{Embeddings: [][]int{{1, 2, 3, 4}, {5, 6, 7, 8}}},
		},
		"image": {
			Model: "embeddinggemma-2",
			Input: &openai.OpenAIEmbeddingInput{ContentItems: []openai.OpenAIEmbeddingContentItem{
				{Content: []openai.OpenAIEmbeddingContentPart{
					{Type: "text", Text: &text},
					{Type: "image_url", ImageURL: &openai.OpenAIEmbeddingImageURL{URL: imageURL}},
				}},
			}},
		},
	}
	for name, req := range cases {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				converted, err := req.ToBifrostEmbeddingRequest(nil)
				if err != nil {
					b.Fatal(err)
				}
				benchmarkEmbeddingSink = converted
			}
		})
	}
}

func BenchmarkToOpenAIEmbeddingRequest(b *testing.B) {
	cases := map[string][]schemas.EmbeddingInputItem{
		"text": {
			{Content: schemas.EmbeddingContent{{Type: schemas.EmbeddingContentPartTypeText, Text: schemas.Ptr("hello world")}}},
			{Content: schemas.EmbeddingContent{{Type: schemas.EmbeddingContentPartTypeText, Text: schemas.Ptr("a small red square")}}},
		},
		"tokens": {
			{Content: schemas.EmbeddingContent{{Type: schemas.EmbeddingContentPartTypeTokens, Tokens: []int{1, 2, 3, 4}}}},
			{Content: schemas.EmbeddingContent{{Type: schemas.EmbeddingContentPartTypeTokens, Tokens: []int{5, 6, 7, 8}}}},
		},
		"image": {
			{Content: schemas.EmbeddingContent{
				{Type: schemas.EmbeddingContentPartTypeText, Text: schemas.Ptr("a small red square")},
				{Type: schemas.EmbeddingContentPartTypeImage, Image: &schemas.EmbeddingMediaPart{URL: schemas.Ptr("data:image/png;base64,iVBORw0KGgo=")}},
			}},
		},
	}
	for name, input := range cases {
		req := &schemas.BifrostEmbeddingRequest{Provider: schemas.OpenAI, Model: "embeddinggemma-2", Input: input}
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				converted, err := openai.ToOpenAIEmbeddingRequest(req, schemas.OpenAI)
				if err != nil {
					b.Fatal(err)
				}
				benchmarkEmbeddingSink = converted
			}
		})
	}
}
