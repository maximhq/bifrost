package handlers

import (
	"context"
	"errors"
	"testing"

	"github.com/fasthttp/router"
	cliproxyapi "github.com/twsl/bifrost/twsl/plugins/cliproxyapi"
	"github.com/valyala/fasthttp"
)

type fakeCliproxyManager struct {
	credentialsErr error
	modelsErr      error
	apiCallErr     error
	resetErr       error
}

func (f *fakeCliproxyManager) Credentials(context.Context) (cliproxyapi.CredentialsResponse, error) {
	if f.credentialsErr != nil {
		return cliproxyapi.CredentialsResponse{}, f.credentialsErr
	}
	return cliproxyapi.CredentialsResponse{Files: []cliproxyapi.CredentialFile{{
		ID: "vk-1", AuthIndex: "vk-1", Name: "primary", Provider: "openai", Status: "ready",
	}}}, nil
}

func (f *fakeCliproxyManager) CredentialModels(_ context.Context, id string) (cliproxyapi.ModelsResponse, error) {
	if f.modelsErr != nil {
		return cliproxyapi.ModelsResponse{}, f.modelsErr
	}
	return cliproxyapi.ModelsResponse{Models: []cliproxyapi.Model{{ID: id}}}, nil
}

func (f *fakeCliproxyManager) APICall(context.Context, cliproxyapi.APICallRequest) (cliproxyapi.APICallResponse, error) {
	if f.apiCallErr != nil {
		return cliproxyapi.APICallResponse{}, f.apiCallErr
	}
	return cliproxyapi.APICallResponse{StatusCode: 200, Body: `{"ok":true}`}, nil
}

func (f *fakeCliproxyManager) ResetCooldown(context.Context, string) (cliproxyapi.ResetResponse, error) {
	if f.resetErr != nil {
		return cliproxyapi.ResetResponse{}, f.resetErr
	}
	return cliproxyapi.ResetResponse{}, cliproxyapi.ErrUnsupportedReset
}

func newTestHandler(t *testing.T, manager *fakeCliproxyManager) (*CliproxyAPIHandler, *router.Router) {
	t.Helper()
	h, err := NewCliproxyAPIHandler(manager)
	if err != nil {
		t.Fatalf("constructor: %v", err)
	}
	r := router.New()
	h.RegisterRoutes(r)
	return h, r
}

func TestNewCliproxyAPIHandlerRequiresManager(t *testing.T) {
	if _, err := NewCliproxyAPIHandler(nil); err == nil {
		t.Fatal("expected an error for a missing manager")
	}
}

func TestCliproxyRoutesCoverBothFormats(t *testing.T) {
	_, r := newTestHandler(t, &fakeCliproxyManager{})
	registered := r.List()
	for _, route := range []struct{ method, path string }{
		{"GET", "/v8/management/credentials"},
		{"GET", "/v8/management/credentials/models"},
		{"POST", "/v8/management/requests/api-call"},
		{"POST", "/v8/management/routing/cooldown/reset"},
		{"GET", "/v0/management/auth-files"},
		{"GET", "/v0/management/auth-files/models"},
		{"POST", "/v0/management/api-call"},
		{"POST", "/v0/management/reset-quota"},
	} {
		found := false
		for _, path := range registered[route.method] {
			if path == route.path {
				found = true
			}
		}
		if !found {
			t.Errorf("route %s %s not registered", route.method, route.path)
		}
	}
}

func TestCliproxyDoesNotShadowExistingRoute(t *testing.T) {
	h, err := NewCliproxyAPIHandler(&fakeCliproxyManager{})
	if err != nil {
		t.Fatalf("constructor: %v", err)
	}
	r := router.New()
	r.GET(cliproxyapi.RouteCredentials, func(ctx *fasthttp.RequestCtx) {
		ctx.Response.SetBodyString("owned")
	})
	h.RegisterRoutes(r)

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetRequestURI(cliproxyapi.RouteCredentials)
	handler, _ := r.Lookup("GET", cliproxyapi.RouteCredentials, ctx)
	if handler == nil {
		t.Fatal("existing route disappeared")
	}
	handler(ctx)
	if body := string(ctx.Response.Body()); body != "owned" {
		t.Fatalf("body = %q, want the existing route's handler", body)
	}
}

func TestCliproxyResponses(t *testing.T) {
	h, _ := newTestHandler(t, &fakeCliproxyManager{})

	ctx := &fasthttp.RequestCtx{}
	h.credentials(ctx)
	if ctx.Response.StatusCode() != fasthttp.StatusOK || !containsStr(string(ctx.Response.Body()), `"auth_index":"vk-1"`) {
		t.Fatalf("auth-files: status %d, body %s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
	if string(ctx.Response.Header.Peek("Cache-Control")) != "no-store" {
		t.Error("missing no-store header")
	}

	ctx = &fasthttp.RequestCtx{}
	ctx.Request.SetRequestURI("/v8/management/credentials/models?name=vk-1")
	h.credentialModels(ctx)
	if ctx.Response.StatusCode() != fasthttp.StatusOK || !containsStr(string(ctx.Response.Body()), `"id":"vk-1"`) {
		t.Fatalf("models: status %d, body %s", ctx.Response.StatusCode(), ctx.Response.Body())
	}

	ctx = &fasthttp.RequestCtx{}
	ctx.Request.SetBody([]byte(`{"auth_index":"vk-1"}`))
	h.cooldownReset(ctx)
	if ctx.Response.StatusCode() != fasthttp.StatusNotImplemented || !containsStr(string(ctx.Response.Body()), "unsupported") {
		t.Fatalf("reset: status %d, body %s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
}

func TestCliproxyErrorMapping(t *testing.T) {
	h, _ := newTestHandler(t, &fakeCliproxyManager{modelsErr: cliproxyapi.ErrNotFound})
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetRequestURI("/v0/management/auth-files/models?name=missing")
	h.credentialModels(ctx)
	if ctx.Response.StatusCode() != fasthttp.StatusNotFound {
		t.Fatalf("not found: status %d", ctx.Response.StatusCode())
	}

	h, _ = newTestHandler(t, &fakeCliproxyManager{apiCallErr: errors.New("db down")})
	ctx = &fasthttp.RequestCtx{}
	ctx.Request.SetBody([]byte(`{"auth_index":"vk-1","url":"https://chatgpt.com/backend-api/wham/usage"}`))
	h.apiCall(ctx)
	if ctx.Response.StatusCode() != fasthttp.StatusInternalServerError {
		t.Fatalf("db failure: status %d", ctx.Response.StatusCode())
	}
}

func containsStr(haystack, needle string) bool {
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if haystack[i:i+len(needle)] == needle {
			return true
		}
	}
	return false
}
