package network

import (
	"sync/atomic"

	"github.com/valyala/fasthttp"
)

// providerUserAgent is the User-Agent provider clients send when a request sets none.
// It is read once when a provider client is built, never per request. An empty value
// sends no Bifrost User-Agent, so the HTTP library default applies.
var providerUserAgent atomic.Pointer[string]

func init() {
	SetProviderUserAgent("dev", true)
}

// SetProviderUserAgent sets the User-Agent that provider clients built from now on send:
// "bifrost/<version>" when enabled, none when disabled. The transport calls it at startup
// with its version and the client config's disable_provider_user_agent; library users get
// "bifrost/dev". Clients that already exist keep the value they were built with.
func SetProviderUserAgent(version string, enabled bool) {
	ua := ""
	if enabled {
		ua = "bifrost/" + version
	}
	providerUserAgent.Store(&ua)
}

// ProviderUserAgent returns the User-Agent set by SetProviderUserAgent, or "" when it is off.
func ProviderUserAgent() string {
	return *providerUserAgent.Load()
}

// ApplyProviderUserAgent sets client.Name to ProviderUserAgent. fasthttp sends Name only
// when a request carries no User-Agent of its own, so a provider that sets its own value
// per request (GitHub Copilot) keeps it. A client that already chose a Name, or set
// NoDefaultUserAgentHeader to send none, is left alone.
func ApplyProviderUserAgent(client *fasthttp.Client) {
	if client == nil || client.Name != "" || client.NoDefaultUserAgentHeader {
		return
	}
	client.Name = ProviderUserAgent()
}
