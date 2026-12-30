package subq_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/internal/llmtests"
	"github.com/maximhq/bifrost/core/providers/subq"
	"github.com/maximhq/bifrost/core/schemas"
)

func TestSubq(t *testing.T) {
	t.Parallel()
	if strings.TrimSpace(os.Getenv("SUBQ_API_KEY")) == "" {
		t.Skip("Skipping Subq tests because SUBQ_API_KEY is not set")
	}

	client, ctx, cancel, err := llmtests.SetupTest()
	if err != nil {
		t.Fatalf("Error initializing test setup: %v", err)
	}
	defer cancel()
	defer client.Shutdown()

	testConfig := llmtests.ComprehensiveTestConfig{
		Provider:      schemas.Subq,
		ChatModel:     "subq-savant-1.4",
		VisionModel:   "subq-savant-1.4",
		TextModel:     "",
		DecisionModel: "subq-snap-1.3",
		Scenarios: llmtests.TestScenarios{
			TextCompletion:        false,
			SimpleChat:            true,
			CompletionStream:      true,
			MultiTurnConversation: true,
			ToolCalls:             true,
			ToolCallsStreaming:    true,
			MultipleToolCalls:     false,
			End2EndToolCalling:    true,
			AutomaticFunctionCall: false, // Subq tool_choice is only auto/none
			ImageURL:              false, // Subq rejects image URLs
			ImageBase64:           true,
			MultipleImages:        false,
			CompleteEnd2End:       true,
			Embedding:             false,
			ListModels:            true,
			Decision:              true,
			FileUpload:            true,
			FileList:              true,
			FileRetrieve:          true,
			FileDelete:            true,
			FileContent:           false, // Subq has no download endpoint
		},
	}

	t.Run("SubqTests", func(t *testing.T) {
		llmtests.RunAllComprehensiveTests(t, client, ctx, testConfig)
	})
}

func TestToSubqDecisionRequest_ConvertsDataURI(t *testing.T) {
	imageURL := "data:image/png;base64,abc123"
	req := &schemas.BifrostDecisionRequest{
		Provider: schemas.Subq,
		Model:    "subq-snap-1.3",
		Input: schemas.DecisionInput{
			Messages: []schemas.DecisionInputMessage{
				{
					Role: "user",
					Content: schemas.DecisionInputContent{
						Parts: []schemas.DecisionInputPart{
							{Type: schemas.DecisionInputPartTypeText, Text: schemas.NewDecisionText("Is this a keyboard?")},
							{Type: schemas.DecisionInputPartTypeImage, ImageURL: &imageURL},
						},
					},
				},
			},
		},
		Questions: []schemas.DecisionQuestion{
			{Type: schemas.DecisionTypePredicate, Name: schemas.Ptr("is_keyboard"), Instructions: schemas.NewDecisionText("Is a keyboard visible?")},
		},
	}

	native, err := subq.ToSubqDecisionRequest(req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(native.Images) != 1 {
		t.Fatalf("expected 1 image, got %d", len(native.Images))
	}
	if native.Images[0].MediaType != "image/png" || native.Images[0].Base64 != "abc123" {
		t.Fatalf("unexpected image %#v", native.Images[0])
	}
}

func TestToSubqDecisionRequest_RejectsHTTPURL(t *testing.T) {
	url := "https://example.com/keyboard.png"
	req := &schemas.BifrostDecisionRequest{
		Provider: schemas.Subq,
		Model:    "subq-snap-1.3",
		Input: schemas.DecisionInput{
			Messages: []schemas.DecisionInputMessage{
				{
					Role: "user",
					Content: schemas.DecisionInputContent{
						Parts: []schemas.DecisionInputPart{
							{Type: schemas.DecisionInputPartTypeImage, ImageURL: &url},
						},
					},
				},
			},
		},
		Questions: []schemas.DecisionQuestion{
			{Type: schemas.DecisionTypePredicate, Name: schemas.Ptr("is_keyboard"), Instructions: schemas.NewDecisionText("Is a keyboard visible?")},
		},
	}
	_, err := subq.ToSubqDecisionRequest(req)
	if err == nil {
		t.Fatal("expected error for http image url")
	}
}

func TestSubqFileUploadForcesAssistantsPurpose(t *testing.T) {
	var gotPurpose, gotContentType string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Errorf("parse multipart: %v", err)
			http.Error(w, err.Error(), 400)
			return
		}
		gotPurpose = r.FormValue("purpose")
		_, header, err := r.FormFile("file")
		if err != nil {
			t.Errorf("form file: %v", err)
			http.Error(w, err.Error(), 400)
			return
		}
		gotContentType = header.Header.Get("Content-Type")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":         "file_test",
			"object":     "file",
			"bytes":      4,
			"created_at": 1,
			"filename":   "note.txt",
			"purpose":    "assistants",
			"status":     "processed",
		})
	}))
	defer server.Close()

	provider, err := subq.NewSubqProvider(&schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{BaseURL: server.URL, DefaultRequestTimeoutInSeconds: 5},
	}, bifrost.NewDefaultLogger(schemas.LogLevelError))
	if err != nil {
		t.Fatalf("new provider: %v", err)
	}
	ctx, cancel := schemas.NewBifrostContextWithCancel(nil)
	defer cancel()
	_, bifrostErr := provider.FileUpload(ctx, schemas.Key{Value: *schemas.NewSecretVar("test-key")}, &schemas.BifrostFileUploadRequest{
		File:     []byte("hi\n"),
		Filename: "note.txt",
		Purpose:  schemas.FilePurposeBatch, // ignored; Subq only accepts assistants
	})
	if bifrostErr != nil {
		t.Fatalf("upload failed: %v", bifrostErr.Error.Message)
	}
	if gotPurpose != "assistants" {
		t.Fatalf("expected purpose assistants, got %q", gotPurpose)
	}
	if gotContentType != "application/octet-stream" {
		t.Fatalf("expected content-type application/octet-stream, got %q", gotContentType)
	}
}

func TestSubqDecisionPostsSystemOneBody(t *testing.T) {
	var gotBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/systemone" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		gotBody, _ = io.ReadAll(r.Body)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": "subq-snap-1.3",
			"answers": map[string]any{
				"is_frustrated": map[string]any{"type": "noul", "noul": 0.9},
			},
			"usage": map[string]any{"input_tokens": 10, "output_tokens": 0},
		})
	}))
	defer server.Close()

	provider, err := subq.NewSubqProvider(&schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{BaseURL: server.URL, DefaultRequestTimeoutInSeconds: 5},
	}, bifrost.NewDefaultLogger(schemas.LogLevelError))
	if err != nil {
		t.Fatalf("new provider: %v", err)
	}
	state := "Customer is yelling about a refund"
	ctx, cancel := schemas.NewBifrostContextWithCancel(nil)
	defer cancel()
	resp, bifrostErr := provider.Decision(ctx, schemas.Key{Value: *schemas.NewSecretVar("test-key")}, &schemas.BifrostDecisionRequest{
		Provider: schemas.Subq,
		Model:    "subq-snap-1.3",
		Input:    schemas.DecisionInput{Text: &state},
		Questions: []schemas.DecisionQuestion{
			{Type: schemas.DecisionTypePredicate, Name: schemas.Ptr("is_frustrated"), Instructions: schemas.NewDecisionText("Is the customer frustrated?")},
		},
	})
	if bifrostErr != nil {
		t.Fatalf("decision failed: %v", bifrostErr.Error.Message)
	}
	if resp == nil || len(resp.Answers) != 1 {
		t.Fatalf("unexpected response %#v", resp)
	}
	var body map[string]any
	if err := json.Unmarshal(gotBody, &body); err != nil {
		t.Fatalf("unmarshal body: %v", err)
	}
	if body["model"] != "subq-snap-1.3" {
		t.Fatalf("unexpected model %v", body["model"])
	}
}

func newTestSubqProvider(t testing.TB, baseURL string) *subq.SubqProvider {
	t.Helper()
	provider, err := subq.NewSubqProvider(&schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{BaseURL: baseURL, DefaultRequestTimeoutInSeconds: 5},
	}, bifrost.NewDefaultLogger(schemas.LogLevelError))
	if err != nil {
		t.Fatalf("new provider: %v", err)
	}
	return provider
}

func TestSubqFileUploadEscapesFilename(t *testing.T) {
	for _, filename := range []string{`report"final.txt`, "a\r\nX-Injected: 1.txt"} {
		var gotFilename, gotInjected string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if err := r.ParseMultipartForm(1 << 20); err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			_, header, err := r.FormFile("file")
			if err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			gotFilename = header.Filename
			gotInjected = header.Header.Get("X-Injected")
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "file_test", "object": "file", "purpose": "assistants", "status": "processed"})
		}))
		ctx, cancel := schemas.NewBifrostContextWithCancel(nil)
		_, bifrostErr := newTestSubqProvider(t, server.URL).FileUpload(ctx, schemas.Key{Value: *schemas.NewSecretVar("test-key")}, &schemas.BifrostFileUploadRequest{
			File:     []byte("hi\n"),
			Filename: filename,
		})
		cancel()
		server.Close()
		if bifrostErr != nil {
			t.Fatalf("%q: upload failed: %v", filename, bifrostErr.Error.Message)
		}
		if gotInjected != "" {
			t.Fatalf("%q: filename injected a part header", filename)
		}
		if !strings.Contains(filename, "\r") && gotFilename != filename {
			t.Fatalf("expected filename %q, got %q", filename, gotFilename)
		}
	}
}

func TestSubqFileListPaginatesAcrossKeys(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data := []map[string]any{}
		if r.Header.Get("Authorization") == "Bearer key-b" {
			data = append(data, map[string]any{"id": "file_b", "object": "file", "purpose": "assistants", "status": "processed"})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": data, "has_more": false})
	}))
	defer server.Close()
	provider := newTestSubqProvider(t, server.URL)
	keys := []schemas.Key{{Value: *schemas.NewSecretVar("key-a")}, {Value: *schemas.NewSecretVar("key-b")}}

	ctx, cancel := schemas.NewBifrostContextWithCancel(nil)
	defer cancel()
	first, bifrostErr := provider.FileList(ctx, keys, &schemas.BifrostFileListRequest{})
	if bifrostErr != nil {
		t.Fatalf("first page: %v", bifrostErr.Error.Message)
	}
	if len(first.Data) != 0 || !first.HasMore || first.After == nil {
		t.Fatalf("expected empty first page pointing at the next key, got %#v", first)
	}
	second, bifrostErr := provider.FileList(ctx, keys, &schemas.BifrostFileListRequest{After: first.After})
	if bifrostErr != nil {
		t.Fatalf("second page: %v", bifrostErr.Error.Message)
	}
	if len(second.Data) != 1 || second.Data[0].ID != "file_b" || second.HasMore {
		t.Fatalf("expected file_b from the second key, got %#v", second)
	}
}

// imageInput is a user message carrying one input_image part.
func imageInput(part schemas.ResponsesMessageContentBlock) []schemas.ResponsesMessage {
	part.Type = schemas.ResponsesInputMessageContentBlockTypeImage
	return []schemas.ResponsesMessage{{
		Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
		Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{part}},
	}}
}

func inlineImage() schemas.ResponsesMessageContentBlock {
	return schemas.ResponsesMessageContentBlock{ResponsesInputMessageContentBlockImage: &schemas.ResponsesInputMessageContentBlockImage{ImageURL: schemas.Ptr("data:image/png;base64,iVBORw0KGgo=")}}
}

// Subq's Responses API reads inline and uploaded images itself, so they stay on
// /v1/responses together with the stored conversation they continue.
func TestSubqResponsesSendsImagesNatively(t *testing.T) {
	var gotPath string
	var gotBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotBody, _ = io.ReadAll(r.Body)
		const response = `{"id":"resp_1","object":"response","status":"completed","model":"subq-savant-1.4","output":[]}`
		if strings.Contains(string(gotBody), `"stream":true`) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":0,\"response\":"+response+"}\n\n")
			return
		}
		_, _ = io.WriteString(w, response)
	}))
	defer server.Close()
	provider := newTestSubqProvider(t, server.URL)
	key := schemas.Key{Value: *schemas.NewSecretVar("test-key")}
	postHookRunner := func(_ *schemas.BifrostContext, result *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
		return result, err
	}

	for _, tc := range []struct {
		name     string
		part     schemas.ResponsesMessageContentBlock
		previous *string
		want     string
	}{
		{name: "inline", part: inlineImage(), want: "data:image/png;base64,iVBORw0KGgo="},
		{name: "uploaded", part: schemas.ResponsesMessageContentBlock{FileID: schemas.Ptr("file_img456")}, want: "file_img456"},
		{name: "continued", part: inlineImage(), previous: schemas.Ptr("resp_prev"), want: "resp_prev"},
	} {
		for _, stream := range []bool{false, true} {
			gotPath, gotBody = "", nil
			request := &schemas.BifrostResponsesRequest{
				Provider: schemas.Subq, Model: "subq-savant-1.4", Input: imageInput(tc.part),
				Params: &schemas.ResponsesParameters{PreviousResponseID: tc.previous},
			}
			ctx, cancel := schemas.NewBifrostContextWithCancel(nil)
			if stream {
				chunks, bifrostErr := provider.ResponsesStream(ctx, postHookRunner, nil, key, request)
				if bifrostErr != nil {
					t.Errorf("%s stream: %v", tc.name, bifrostErr.Error.Message)
				} else {
					completed := false
					for chunk := range chunks {
						if chunk.BifrostError != nil {
							t.Errorf("%s stream: %v", tc.name, chunk.BifrostError.Error.Message)
						} else if chunk.BifrostResponsesStreamResponse != nil && chunk.BifrostResponsesStreamResponse.Type == schemas.ResponsesStreamResponseTypeCompleted {
							completed = true
						}
					}
					if !completed {
						t.Errorf("%s stream: no response.completed event", tc.name)
					}
				}
			} else if _, bifrostErr := provider.Responses(ctx, key, request); bifrostErr != nil {
				t.Errorf("%s: %v", tc.name, bifrostErr.Error.Message)
			}
			cancel()
			if gotPath != "/v1/responses" {
				t.Errorf("%s (stream=%v): expected /v1/responses, got %q", tc.name, stream, gotPath)
			}
			if !strings.Contains(string(gotBody), tc.want) || !strings.Contains(string(gotBody), `"input_image"`) {
				t.Errorf("%s (stream=%v): expected an input_image request with %q, got %s", tc.name, stream, tc.want, gotBody)
			}
		}
	}
}

func TestSubqFileUploadStreamsSourceWithExplicitContentType(t *testing.T) {
	var gotContentType, gotBody string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		file, header, err := r.FormFile("file")
		if err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		data, _ := io.ReadAll(file)
		gotBody = string(data)
		gotContentType = header.Header.Get("Content-Type")
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "file_test", "object": "file", "purpose": "assistants", "status": "processed"})
	}))
	defer server.Close()
	ctx, cancel := schemas.NewBifrostContextWithCancel(nil)
	defer cancel()
	_, bifrostErr := newTestSubqProvider(t, server.URL).FileUpload(ctx, schemas.Key{Value: *schemas.NewSecretVar("test-key")}, &schemas.BifrostFileUploadRequest{
		FileSource:  schemas.NewBytesBodySource([]byte("%PDF-1.7")),
		Filename:    "report",
		ContentType: schemas.Ptr("application/pdf"),
	})
	if bifrostErr != nil {
		t.Fatalf("upload failed: %v", bifrostErr.Error.Message)
	}
	if gotContentType != "application/pdf" {
		t.Fatalf("expected explicit content type application/pdf, got %q", gotContentType)
	}
	if gotBody != "%PDF-1.7" {
		t.Fatalf("expected streamed file bytes, got %q", gotBody)
	}
}

// Subq detects the type of a part sent as application/octet-stream from its
// bytes and filename, and rejects declared types it does not support.
func TestSubqFileUploadLeavesUnknownTypeToSubq(t *testing.T) {
	var gotContentType string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		_, header, err := r.FormFile("file")
		if err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		gotContentType = header.Header.Get("Content-Type")
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "file_test", "object": "file", "purpose": "assistants", "status": "processed"})
	}))
	defer server.Close()
	provider := newTestSubqProvider(t, server.URL)
	for _, tc := range []struct {
		filename    string
		contentType *string
	}{
		{filename: "rows.jsonl"},
		{filename: "report"},
		{filename: "note.txt", contentType: schemas.Ptr("application/octet-stream")},
	} {
		gotContentType = ""
		ctx, cancel := schemas.NewBifrostContextWithCancel(nil)
		_, bifrostErr := provider.FileUpload(ctx, schemas.Key{Value: *schemas.NewSecretVar("test-key")}, &schemas.BifrostFileUploadRequest{
			File: []byte(`{"a":1}`), Filename: tc.filename, ContentType: tc.contentType,
		})
		cancel()
		if bifrostErr != nil {
			t.Errorf("%s: upload failed: %v", tc.filename, bifrostErr.Error.Message)
			continue
		}
		if gotContentType != "application/octet-stream" {
			t.Errorf("%s: expected application/octet-stream, got %q", tc.filename, gotContentType)
		}
	}
}

func decisionWithImages(imageURL string, count int) *schemas.BifrostDecisionRequest {
	parts := []schemas.DecisionInputPart{{Type: schemas.DecisionInputPartTypeText, Text: schemas.NewDecisionText("Is this a keyboard?")}}
	for range count {
		parts = append(parts, schemas.DecisionInputPart{Type: schemas.DecisionInputPartTypeImage, ImageURL: &imageURL})
	}
	return &schemas.BifrostDecisionRequest{
		Provider: schemas.Subq,
		Model:    "subq-snap-1.3",
		Input:    schemas.DecisionInput{Messages: []schemas.DecisionInputMessage{{Role: "user", Content: schemas.DecisionInputContent{Parts: parts}}}},
		Questions: []schemas.DecisionQuestion{
			{Type: schemas.DecisionTypePredicate, Name: schemas.Ptr("is_keyboard"), Instructions: schemas.NewDecisionText("Is a keyboard visible?")},
		},
	}
}

// Snap 1.3 takes up to 16 images and 2,500 options per choice question.
func TestToSubqDecisionRequest_SnapLimits(t *testing.T) {
	native, err := subq.ToSubqDecisionRequest(decisionWithImages("DATA:Image/PNG;BASE64,abc123", 16))
	if err != nil {
		t.Fatalf("16 images: unexpected error: %v", err)
	}
	if len(native.Images) != 16 || native.Images[15].MediaType != "image/png" || native.Images[15].Base64 != "abc123" {
		t.Fatalf("unexpected images %#v", native.Images)
	}
	if _, err := subq.ToSubqDecisionRequest(decisionWithImages("data:image/png;base64,abc123", 17)); err == nil {
		t.Fatal("expected an error for 17 images")
	}

	withChoices := func(count int) *schemas.BifrostDecisionRequest {
		req := decisionWithImages("", 0)
		choices := make([]schemas.DecisionChoice, count)
		for i := range choices {
			choices[i].Value = schemas.DecisionScalar{Str: schemas.Ptr("option-" + strconv.Itoa(i))}
		}
		req.Questions = []schemas.DecisionQuestion{{Type: schemas.DecisionTypeChoice, Name: schemas.Ptr("pick"), Choices: choices}}
		return req
	}
	if _, err := subq.ToSubqDecisionRequest(withChoices(2500)); err != nil {
		t.Fatalf("2500 choices: unexpected error: %v", err)
	}
	if _, err := subq.ToSubqDecisionRequest(withChoices(2501)); err == nil {
		t.Fatal("expected an error for 2501 choices")
	}
}

func BenchmarkToSubqDecisionRequest(b *testing.B) {
	req := decisionWithImages("data:image/png;base64,"+strings.Repeat("iVBORw0KGgo", 10000), 1)
	b.ReportAllocs()
	for b.Loop() {
		if _, err := subq.ToSubqDecisionRequest(req); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkSubqResponses covers the Subq Responses request path, with and
// without an image, against a local server.
func BenchmarkSubqResponses(b *testing.B) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if r.URL.Path == "/v1/responses" {
			_, _ = io.WriteString(w, `{"id":"resp_1","object":"response","model":"subq-savant-1.4","output":[]}`)
			return
		}
		_, _ = io.WriteString(w, `{"id":"chatcmpl_1","object":"chat.completion","model":"subq-savant-1.4","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"ok"}}]}`)
	}))
	defer server.Close()
	provider := newTestSubqProvider(b, server.URL)
	key := schemas.Key{Value: *schemas.NewSecretVar("test-key")}
	text := []schemas.ResponsesMessage{{
		Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
		Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")},
	}}
	for _, bc := range []struct {
		name  string
		input []schemas.ResponsesMessage
	}{{name: "native", input: text}, {name: "image", input: imageInput(inlineImage())}} {
		b.Run(bc.name, func(b *testing.B) {
			ctx, cancel := schemas.NewBifrostContextWithCancel(nil)
			defer cancel()
			request := &schemas.BifrostResponsesRequest{Provider: schemas.Subq, Model: "subq-savant-1.4", Input: bc.input}
			b.ReportAllocs()
			for b.Loop() {
				if _, bifrostErr := provider.Responses(ctx, key, request); bifrostErr != nil {
					b.Fatal(bifrostErr.Error.Message)
				}
			}
		})
	}
}

func TestSubqFileResponsesKeepUpstreamMetadata(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Request-Id", "req_1")
		body := map[string]any{"id": "file_a", "object": "file", "purpose": "assistants", "status": "processed", "deleted": true}
		if r.URL.Path == "/v1/files" {
			body = map[string]any{"object": "list", "data": []map[string]any{body}, "has_more": false}
		}
		_ = json.NewEncoder(w).Encode(body)
	}))
	defer server.Close()
	provider := newTestSubqProvider(t, server.URL)
	keys := []schemas.Key{{Value: *schemas.NewSecretVar("key-a")}}
	ctx, cancel := schemas.NewBifrostContextWithCancel(nil)
	defer cancel()
	ctx.SetValue(schemas.BifrostContextKeyCaptureRawResponse, true)

	list, bifrostErr := provider.FileList(ctx, keys, &schemas.BifrostFileListRequest{})
	if bifrostErr != nil {
		t.Fatalf("list: %v", bifrostErr.Error.Message)
	}
	if list.ExtraFields.RawResponse == nil {
		t.Error("list dropped the raw response")
	}
	retrieved, bifrostErr := provider.FileRetrieve(ctx, keys, &schemas.BifrostFileRetrieveRequest{FileID: "file_a"})
	if bifrostErr != nil {
		t.Fatalf("retrieve: %v", bifrostErr.Error.Message)
	}
	deleted, bifrostErr := provider.FileDelete(ctx, keys, &schemas.BifrostFileDeleteRequest{FileID: "file_a"})
	if bifrostErr != nil {
		t.Fatalf("delete: %v", bifrostErr.Error.Message)
	}
	for name, headers := range map[string]map[string]string{"retrieve": retrieved.ExtraFields.ProviderResponseHeaders, "delete": deleted.ExtraFields.ProviderResponseHeaders} {
		if headers["X-Request-Id"] != "req_1" {
			t.Errorf("%s dropped the provider response headers: %v", name, headers)
		}
	}
}
