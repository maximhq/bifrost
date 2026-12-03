package network

import (
	"net"
	"sync/atomic"
	"testing"

	"github.com/valyala/fasthttp"
)

// TestFactoryProviderUserAgent checks that the factory's inference client sends the
// provider User-Agent, like ConfigureDialer gives provider-built clients, and that
// the other purposes (not provider calls) keep the library default.
func TestFactoryProviderUserAgent(t *testing.T) {
	SetProviderUserAgent("v9.9.9", true)
	t.Cleanup(func() { SetProviderUserAgent("dev", true) })

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	// The handler runs on the server's goroutine, so the captured value is atomic.
	var got atomic.Value
	server := &fasthttp.Server{Handler: func(ctx *fasthttp.RequestCtx) {
		got.Store(string(ctx.Request.Header.Peek("User-Agent")))
	}}
	go server.Serve(ln) //nolint:errcheck
	t.Cleanup(func() { _ = server.Shutdown() })
	uri := "http://" + ln.Addr().String() + "/"

	factory := NewHTTPClientFactory(nil, noopTestLogger{})
	for _, tc := range []struct {
		purpose ClientPurpose
		want    string
	}{
		{ClientPurposeInference, "bifrost/v9.9.9"},
		{ClientPurposeAPI, "fasthttp"},
		{ClientPurposeSCIM, "fasthttp"},
	} {
		t.Run(string(tc.purpose), func(t *testing.T) {
			got.Store("")
			req := fasthttp.AcquireRequest()
			resp := fasthttp.AcquireResponse()
			defer fasthttp.ReleaseRequest(req)
			defer fasthttp.ReleaseResponse(resp)
			req.SetRequestURI(uri)
			if err := factory.GetFasthttpClient(tc.purpose).Do(req, resp); err != nil {
				t.Fatalf("request failed: %v", err)
			}
			if ua := got.Load().(string); ua != tc.want {
				t.Errorf("User-Agent = %q, want %q", ua, tc.want)
			}
		})
	}
}

// TestApplyProviderUserAgent checks which clients ApplyProviderUserAgent names.
func TestApplyProviderUserAgent(t *testing.T) {
	SetProviderUserAgent("v9.9.9", true)
	t.Cleanup(func() { SetProviderUserAgent("dev", true) })

	plain := &fasthttp.Client{}
	ApplyProviderUserAgent(plain)
	if plain.Name != "bifrost/v9.9.9" {
		t.Errorf("plain client Name = %q, want %q", plain.Name, "bifrost/v9.9.9")
	}
	named := &fasthttp.Client{Name: "provider-sdk/1.0"}
	ApplyProviderUserAgent(named)
	if named.Name != "provider-sdk/1.0" {
		t.Errorf("named client Name = %q, want it kept", named.Name)
	}
	optedOut := &fasthttp.Client{NoDefaultUserAgentHeader: true}
	ApplyProviderUserAgent(optedOut)
	if optedOut.Name != "" {
		t.Errorf("opted-out client Name = %q, want it empty", optedOut.Name)
	}
	ApplyProviderUserAgent(nil) // must not panic

	SetProviderUserAgent("v9.9.9", false)
	off := &fasthttp.Client{}
	ApplyProviderUserAgent(off)
	if off.Name != "" {
		t.Errorf("client Name with the setting off = %q, want it empty", off.Name)
	}
}
