package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/server"
)

// TestHTTPHandlerServesOnlyTheEndpointPath checks that the streamable HTTP
// listener answers an initialize request at httpEndpointPath and 404 elsewhere.
func TestHTTPHandlerServesOnlyTheEndpointPath(t *testing.T) {
	h := newHTTPHandler(server.NewStreamableHTTPServer(newMCPServer(defaultInstructions),
		server.WithEndpointPath(httpEndpointPath)))
	initialize := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`
	for _, tc := range []struct {
		path string
		want int
	}{
		{path: httpEndpointPath, want: http.StatusOK},
		{path: "/wrong", want: http.StatusNotFound},
		{path: httpEndpointPath + "/extra", want: http.StatusNotFound},
	} {
		req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(initialize))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Errorf("POST %s: status %d, want %d: %s", tc.path, rec.Code, tc.want, rec.Body.String())
		}
	}
}

// TestParseRequiredHeader checks how an MCP_SSE_REQUIRED_HEADER setting is split
// into a header name and value.
func TestParseRequiredHeader(t *testing.T) {
	cases := []struct {
		setting   string
		wantName  string
		wantValue string
		wantErr   bool
	}{
		{setting: "", wantName: "", wantValue: ""},
		{setting: "   ", wantName: "", wantValue: ""},
		{setting: "X-Test: abc", wantName: "X-Test", wantValue: "abc"},
		{setting: "X-Test: abc:def", wantName: "X-Test", wantValue: "abc:def"},
		{setting: "  X-Test  :  abc  ", wantName: "X-Test", wantValue: "abc"},
		{setting: "X-Test", wantErr: true},
		{setting: ": abc", wantErr: true},
		{setting: "X-Test:", wantErr: true},
		{setting: "X-Test:   ", wantErr: true},
	}
	for _, tc := range cases {
		name, value, err := parseRequiredHeader(tc.setting)
		if tc.wantErr {
			if err == nil {
				t.Errorf("parseRequiredHeader(%q) = %q, %q, nil; want an error", tc.setting, name, value)
			} else if want := `invalid MCP_SSE_REQUIRED_HEADER: expected "Name: value"`; err.Error() != want {
				t.Errorf("parseRequiredHeader(%q) error %q, want %q", tc.setting, err.Error(), want)
			}
			continue
		}
		if err != nil || name != tc.wantName || value != tc.wantValue {
			t.Errorf("parseRequiredHeader(%q) = %q, %q, %v; want %q, %q, nil", tc.setting, name, value, err, tc.wantName, tc.wantValue)
		}
	}
}

// TestRequireHeader checks that only a request carrying the exact header value
// reaches the wrapped handler; every other request gets 401.
func TestRequireHeader(t *testing.T) {
	cases := []struct {
		label  string
		header []string // values sent for X-Test; nil sends none
		want   int
		called bool
	}{
		{label: "missing header", header: nil, want: http.StatusUnauthorized},
		{label: "wrong value", header: []string{"other"}, want: http.StatusUnauthorized},
		{label: "value with a prefix of the token", header: []string{"tok"}, want: http.StatusUnauthorized},
		{label: "value longer than the token", header: []string{"token-and-more"}, want: http.StatusUnauthorized},
		{label: "empty value", header: []string{""}, want: http.StatusUnauthorized},
		{label: "exact value", header: []string{"token"}, want: http.StatusOK, called: true},
	}
	for _, tc := range cases {
		called := false
		next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			called = true
			w.WriteHeader(http.StatusOK)
		})
		req := httptest.NewRequest(http.MethodGet, "/sse", nil)
		for _, v := range tc.header {
			req.Header.Add("X-Test", v)
		}
		rec := httptest.NewRecorder()
		requireHeader("X-Test", "token", next).ServeHTTP(rec, req)
		if rec.Code != tc.want || called != tc.called {
			t.Errorf("%s: status %d, next called %v; want %d, %v", tc.label, rec.Code, called, tc.want, tc.called)
		}
	}
}
