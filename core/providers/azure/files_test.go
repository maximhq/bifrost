package azure

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
)

// fileStoreCall is one request the fake Foundry resource received.
type fileStoreCall struct {
	method, path, rawQuery                          string
	apiKey, xAPIKey, authorization, version, beta   string
	formFields                                      []string
	filePartContentType, filePartName, filePartBody string
}

// newFakeFoundryFileStores serves both Foundry file stores: Claude files under /anthropic/v1/files
// in Anthropic's Files API shapes (the beta shapes, which files-api-2025-04-14 selects), and Azure
// OpenAI files under /openai/v1/files in OpenAI's shapes. It records every request.
func newFakeFoundryFileStores(t *testing.T) (*httptest.Server, func() []fileStoreCall) {
	t.Helper()
	var mu sync.Mutex
	var calls []fileStoreCall
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call := fileStoreCall{
			method: r.Method, path: r.URL.Path, rawQuery: r.URL.RawQuery,
			apiKey: r.Header.Get("api-key"), xAPIKey: r.Header.Get("x-api-key"), authorization: r.Header.Get("Authorization"),
			version: r.Header.Get("anthropic-version"), beta: r.Header.Get("anthropic-beta"),
		}
		if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
			if err := r.ParseMultipartForm(1 << 20); err != nil {
				t.Errorf("parse multipart upload: %v", err)
			} else {
				for name := range r.MultipartForm.Value {
					call.formFields = append(call.formFields, name)
				}
				if files := r.MultipartForm.File["file"]; len(files) == 1 {
					call.filePartName = files[0].Filename
					call.filePartContentType = files[0].Header.Get("Content-Type")
					f, _ := files[0].Open()
					b, _ := io.ReadAll(f)
					call.filePartBody = string(b)
				}
			}
		}
		mu.Lock()
		calls = append(calls, call)
		mu.Unlock()

		const claudeFile = `{"id":"file_01abc","type":"file","filename":"report.pdf","mime_type":"application/pdf","size_bytes":5,"created_at":"2026-12-21T10:00:00Z","downloadable":true}`
		const openAIFile = `{"id":"file-abc","object":"file","bytes":5,"created_at":1766311200,"filename":"batch.jsonl","purpose":"batch","status":"processed"}`
		json := func(body string) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, body)
		}
		switch p := r.URL.Path; {
		case p == "/anthropic/v1/files" && r.Method == http.MethodPost:
			json(`{"id":"file_01up","type":"file","filename":"report.pdf","mime_type":"application/pdf","size_bytes":5,"created_at":"2026-12-21T10:00:00Z","downloadable":false}`)
		case p == "/anthropic/v1/files" && r.Method == http.MethodGet:
			if r.URL.Query().Get("after_id") == "file_01b" {
				json(`{"data":[{"id":"file_01c","type":"file","filename":"c.txt","mime_type":"text/plain","size_bytes":1,"created_at":"2026-12-21T08:00:00Z","downloadable":false}],"has_more":false,"first_id":"file_01c","last_id":"file_01c"}`)
				return
			}
			json(`{"data":[{"id":"file_01a","type":"file","filename":"a.txt","mime_type":"text/plain","size_bytes":1,"created_at":"2026-12-21T10:00:00Z","downloadable":true},{"id":"file_01b","type":"file","filename":"b.txt","mime_type":"text/plain","size_bytes":2,"created_at":"2026-12-21T09:00:00Z","downloadable":false}],"has_more":true,"first_id":"file_01a","last_id":"file_01b"}`)
		case p == "/anthropic/v1/files/file_01abc" && r.Method == http.MethodGet:
			json(claudeFile)
		case p == "/anthropic/v1/files/file_01abc" && r.Method == http.MethodDelete:
			json(`{"id":"file_01abc","type":"file_deleted"}`)
		case p == "/anthropic/v1/files/file_01abc/content":
			w.Header().Set("Content-Type", "text/csv")
			_, _ = io.WriteString(w, "a,b\n1,2\n")
		case p == "/anthropic/v1/files/file_01up/content":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"type":"error","error":{"type":"invalid_request_error","message":"File file_01up is not downloadable."}}`)
		case p == "/openai/v1/files" && r.Method == http.MethodPost:
			json(openAIFile)
		case p == "/openai/v1/files" && r.Method == http.MethodGet:
			json(`{"object":"list","data":[` + openAIFile + `],"has_more":false}`)
		case p == "/openai/v1/files/file-abc" && r.Method == http.MethodGet:
			json(openAIFile)
		case p == "/openai/v1/files/file-abc" && r.Method == http.MethodDelete:
			json(`{"id":"file-abc","object":"file","deleted":true}`)
		case p == "/openai/v1/files/file-abc/content":
			w.Header().Set("Content-Type", "application/jsonl")
			_, _ = io.WriteString(w, "{}\n")
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":{"code":"404","message":"Resource not found"}}`)
		}
	}))
	t.Cleanup(server.Close)
	return server, func() []fileStoreCall {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(calls)
	}
}

func newFileStoreTestProvider(t *testing.T, endpoint string) (*AzureProvider, schemas.Key) {
	t.Helper()
	provider, err := NewAzureProvider(&schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{DefaultRequestTimeoutInSeconds: 10},
	}, &authTestLogger{})
	if err != nil {
		t.Fatalf("NewAzureProvider: %v", err)
	}
	return provider, schemas.Key{
		Value:          *schemas.NewSecretVar("test-key"),
		Models:         []string{"*"},
		AzureKeyConfig: &schemas.AzureKeyConfig{Endpoint: *schemas.NewSecretVar(endpoint)},
	}
}

func newFileStoreTestContext(t *testing.T, store schemas.FileStore) *schemas.BifrostContext {
	t.Helper()
	ctx, cancel := schemas.NewBifrostContextWithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	if store != "" {
		ctx.SetValue(schemas.BifrostContextKeyFileStore, store)
	}
	return ctx
}

// TestAzureFileOpsFollowFileStore pins which Foundry file store each Azure file operation
// addresses. With no store chosen, or openai, every operation keeps going to the Azure OpenAI
// store with the api-key header, as before. With anthropic, it goes to the Claude store at
// /anthropic/v1/files with what that store accepts: x-api-key (api-key gets 401 there), an
// anthropic-version, and the Files API beta, whose response shapes the Anthropic types parse.
func TestAzureFileOpsFollowFileStore(t *testing.T) {
	t.Parallel()

	ops := []struct {
		name     string
		openAIID string
		claudeID string
		run      func(p *AzureProvider, ctx *schemas.BifrostContext, key schemas.Key, fileID string) *schemas.BifrostError
	}{
		{"upload", "", "", func(p *AzureProvider, ctx *schemas.BifrostContext, key schemas.Key, _ string) *schemas.BifrostError {
			_, err := p.FileUpload(ctx, key, &schemas.BifrostFileUploadRequest{File: []byte("hello"), Filename: "report.pdf", Purpose: schemas.FilePurposeBatch})
			return err
		}},
		{"list", "", "", func(p *AzureProvider, ctx *schemas.BifrostContext, key schemas.Key, _ string) *schemas.BifrostError {
			_, err := p.FileList(ctx, []schemas.Key{key}, &schemas.BifrostFileListRequest{})
			return err
		}},
		{"retrieve", "file-abc", "file_01abc", func(p *AzureProvider, ctx *schemas.BifrostContext, key schemas.Key, id string) *schemas.BifrostError {
			_, err := p.FileRetrieve(ctx, []schemas.Key{key}, &schemas.BifrostFileRetrieveRequest{FileID: id})
			return err
		}},
		{"delete", "file-abc", "file_01abc", func(p *AzureProvider, ctx *schemas.BifrostContext, key schemas.Key, id string) *schemas.BifrostError {
			_, err := p.FileDelete(ctx, []schemas.Key{key}, &schemas.BifrostFileDeleteRequest{FileID: id})
			return err
		}},
		{"content", "file-abc", "file_01abc", func(p *AzureProvider, ctx *schemas.BifrostContext, key schemas.Key, id string) *schemas.BifrostError {
			_, err := p.FileContent(ctx, []schemas.Key{key}, &schemas.BifrostFileContentRequest{FileID: id})
			return err
		}},
	}
	stores := []struct {
		name   string
		store  schemas.FileStore
		claude bool
	}{
		{"no store chosen", "", false},
		{"openai", schemas.FileStoreOpenAI, false},
		{"anthropic", schemas.FileStoreAnthropic, true},
	}

	for _, op := range ops {
		for _, st := range stores {
			t.Run(op.name+"/"+st.name, func(t *testing.T) {
				t.Parallel()
				server, calls := newFakeFoundryFileStores(t)
				provider, key := newFileStoreTestProvider(t, server.URL)
				fileID := op.openAIID
				if st.claude {
					fileID = op.claudeID
				}

				if err := op.run(provider, newFileStoreTestContext(t, st.store), key, fileID); err != nil {
					t.Fatalf("%s: %+v", op.name, err.Error)
				}
				got := calls()
				if len(got) != 1 {
					t.Fatalf("upstream got %d requests, want 1: %+v", len(got), got)
				}
				c := got[0]
				if st.claude {
					if !strings.HasPrefix(c.path, "/anthropic/v1/files") {
						t.Errorf("path %q, want the Claude store under /anthropic/v1/files", c.path)
					}
					if c.xAPIKey != "test-key" || c.apiKey != "" {
						t.Errorf("x-api-key=%q api-key=%q, want the key in x-api-key only", c.xAPIKey, c.apiKey)
					}
					if c.version == "" {
						t.Error("anthropic-version header missing")
					}
					if !strings.Contains(c.beta, "files-api-2025-04-14") {
						t.Errorf("anthropic-beta %q lacks files-api-2025-04-14", c.beta)
					}
					if strings.Contains(c.rawQuery, "api-version") {
						t.Errorf("query %q carries api-version, which the Claude store does not take", c.rawQuery)
					}
					return
				}
				if !strings.HasPrefix(c.path, "/openai/v1/files") {
					t.Errorf("path %q, want the Azure OpenAI store under /openai/v1/files", c.path)
				}
				if c.apiKey != "test-key" || c.xAPIKey != "" {
					t.Errorf("api-key=%q x-api-key=%q, want the key in api-key only", c.apiKey, c.xAPIKey)
				}
				if c.version != "" || c.beta != "" {
					t.Errorf("anthropic-version=%q anthropic-beta=%q sent to the Azure OpenAI store", c.version, c.beta)
				}
			})
		}
	}
}

// TestAzureClaudeFileStore pins what the Claude store operations send and how its Anthropic-shaped
// answers become Bifrost responses: an upload carries no purpose and keeps the file's content type,
// a list pages with after_id, metadata keeps mime_type and downloadable, a delete reports deleted,
// a download returns the bytes and their type, and an error keeps Anthropic's type and message.
func TestAzureClaudeFileStore(t *testing.T) {
	t.Parallel()

	t.Run("upload", func(t *testing.T) {
		t.Parallel()
		server, calls := newFakeFoundryFileStores(t)
		provider, key := newFileStoreTestProvider(t, server.URL)
		resp, err := provider.FileUpload(newFileStoreTestContext(t, schemas.FileStoreAnthropic), key, &schemas.BifrostFileUploadRequest{
			File: []byte("%PDF-"), Filename: "report.pdf", ContentType: new("application/pdf"),
		})
		if err != nil {
			t.Fatalf("FileUpload: %+v", err.Error)
		}
		c := calls()[0]
		if c.method != http.MethodPost || c.path != "/anthropic/v1/files" {
			t.Errorf("request %s %s, want POST /anthropic/v1/files", c.method, c.path)
		}
		if len(c.formFields) != 0 {
			t.Errorf("upload sent form fields %v; the Claude store takes the file alone", c.formFields)
		}
		if c.filePartName != "report.pdf" || c.filePartContentType != "application/pdf" || c.filePartBody != "%PDF-" {
			t.Errorf("file part %q (%s) %q, want report.pdf (application/pdf) %q", c.filePartName, c.filePartContentType, c.filePartBody, "%PDF-")
		}
		if resp.ID != "file_01up" || resp.ContentType != "application/pdf" || resp.Downloadable == nil || *resp.Downloadable {
			t.Errorf("response %+v, want file_01up, application/pdf, downloadable false", resp)
		}
		if resp.CreatedAt != time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC).Unix() {
			t.Errorf("created_at %d, want the RFC 3339 time as Unix seconds", resp.CreatedAt)
		}
	})

	t.Run("list pages with after_id", func(t *testing.T) {
		t.Parallel()
		server, calls := newFakeFoundryFileStores(t)
		provider, key := newFileStoreTestProvider(t, server.URL)
		ctx := newFileStoreTestContext(t, schemas.FileStoreAnthropic)
		first, err := provider.FileList(ctx, []schemas.Key{key}, &schemas.BifrostFileListRequest{Limit: 2, Purpose: schemas.FilePurposeBatch})
		if err != nil {
			t.Fatalf("FileList: %+v", err.Error)
		}
		if q := calls()[0].rawQuery; q != "limit=2" {
			t.Errorf("first page query %q, want limit=2 (no purpose: the Claude store has none)", q)
		}
		if len(first.Data) != 2 || first.Data[0].ID != "file_01a" || first.Data[0].ContentType != "text/plain" || first.Data[0].Downloadable == nil || !*first.Data[0].Downloadable {
			t.Fatalf("first page %+v, want file_01a (text/plain, downloadable) and file_01b", first.Data)
		}
		if !first.HasMore || first.After == nil {
			t.Fatalf("first page has_more=%v after=%v, want a cursor to the next page", first.HasMore, first.After)
		}
		second, err := provider.FileList(ctx, []schemas.Key{key}, &schemas.BifrostFileListRequest{Limit: 2, After: first.After})
		if err != nil {
			t.Fatalf("FileList page 2: %+v", err.Error)
		}
		if q := calls()[1].rawQuery; !strings.Contains(q, "after_id=file_01b") {
			t.Errorf("second page query %q, want after_id=file_01b", q)
		}
		if len(second.Data) != 1 || second.Data[0].ID != "file_01c" || second.HasMore {
			t.Errorf("second page %+v has_more=%v, want file_01c and no more", second.Data, second.HasMore)
		}
	})

	t.Run("retrieve", func(t *testing.T) {
		t.Parallel()
		server, _ := newFakeFoundryFileStores(t)
		provider, key := newFileStoreTestProvider(t, server.URL)
		resp, err := provider.FileRetrieve(newFileStoreTestContext(t, schemas.FileStoreAnthropic), []schemas.Key{key}, &schemas.BifrostFileRetrieveRequest{FileID: "file_01abc"})
		if err != nil {
			t.Fatalf("FileRetrieve: %+v", err.Error)
		}
		if resp.ID != "file_01abc" || resp.Filename != "report.pdf" || resp.ContentType != "application/pdf" || resp.Downloadable == nil || !*resp.Downloadable {
			t.Errorf("response %+v, want file_01abc report.pdf application/pdf downloadable", resp)
		}
	})

	t.Run("delete", func(t *testing.T) {
		t.Parallel()
		server, _ := newFakeFoundryFileStores(t)
		provider, key := newFileStoreTestProvider(t, server.URL)
		resp, err := provider.FileDelete(newFileStoreTestContext(t, schemas.FileStoreAnthropic), []schemas.Key{key}, &schemas.BifrostFileDeleteRequest{FileID: "file_01abc"})
		if err != nil {
			t.Fatalf("FileDelete: %+v", err.Error)
		}
		if resp.ID != "file_01abc" || !resp.Deleted {
			t.Errorf("response %+v, want file_01abc deleted", resp)
		}
	})

	t.Run("content", func(t *testing.T) {
		t.Parallel()
		server, _ := newFakeFoundryFileStores(t)
		provider, key := newFileStoreTestProvider(t, server.URL)
		resp, err := provider.FileContent(newFileStoreTestContext(t, schemas.FileStoreAnthropic), []schemas.Key{key}, &schemas.BifrostFileContentRequest{FileID: "file_01abc"})
		if err != nil {
			t.Fatalf("FileContent: %+v", err.Error)
		}
		if string(resp.Content) != "a,b\n1,2\n" || resp.ContentType != "text/csv" || resp.FileID != "file_01abc" {
			t.Errorf("response %q (%s) for %s, want the CSV bytes as text/csv", resp.Content, resp.ContentType, resp.FileID)
		}
	})

	t.Run("an Anthropic error keeps its type and message", func(t *testing.T) {
		t.Parallel()
		server, _ := newFakeFoundryFileStores(t)
		provider, key := newFileStoreTestProvider(t, server.URL)
		_, err := provider.FileContent(newFileStoreTestContext(t, schemas.FileStoreAnthropic), []schemas.Key{key}, &schemas.BifrostFileContentRequest{FileID: "file_01up"})
		if err == nil || err.Error == nil {
			t.Fatal("want an error for a file that is not downloadable")
		}
		if err.StatusCode == nil || *err.StatusCode != http.StatusBadRequest {
			t.Errorf("status %v, want 400", err.StatusCode)
		}
		if err.Error.Type == nil || *err.Error.Type != "invalid_request_error" || !strings.Contains(err.Error.Message, "not downloadable") {
			t.Errorf("error %+v, want invalid_request_error saying the file is not downloadable", err.Error)
		}
	})

	t.Run("a bearer token replaces the key", func(t *testing.T) {
		t.Parallel()
		server, calls := newFakeFoundryFileStores(t)
		provider, key := newFileStoreTestProvider(t, server.URL)
		ctx := newFileStoreTestContext(t, schemas.FileStoreAnthropic)
		ctx.SetValue(AzureAuthorizationTokenKey, "entra-token")
		if _, err := provider.FileRetrieve(ctx, []schemas.Key{key}, &schemas.BifrostFileRetrieveRequest{FileID: "file_01abc"}); err != nil {
			t.Fatalf("FileRetrieve: %+v", err.Error)
		}
		c := calls()[0]
		if c.authorization != "Bearer entra-token" || c.xAPIKey != "" || c.apiKey != "" {
			t.Errorf("Authorization=%q x-api-key=%q api-key=%q, want the bearer token alone", c.authorization, c.xAPIKey, c.apiKey)
		}
	})
}
