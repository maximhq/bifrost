package network

import (
	"sync/atomic"

	"github.com/valyala/fasthttp"
)

// bifrostUserAgent is the User-Agent provider requests send when they set none.
// fasthttp provider clients read it once when they are built (ApplyBifrostUserAgent);
// net/http requests read it on each call (SetUserAgentHTTP in providers/utils). An empty
// value sends no Bifrost User-Agent, so the HTTP library default applies.
var bifrostUserAgent atomic.Pointer[string]

func init() {
	SetBifrostUserAgent("dev", true)
}

// SetBifrostUserAgent sets the Bifrost User-Agent: "bifrost/<version>" when enabled,
// none when disabled. fasthttp clients built from now on use it, while clients that already
// exist keep the value they were built with; net/http requests use it from their next call.
// The transport calls it once at startup with its version and the client config's
// disable_bifrost_user_agent, so a change takes a restart; library users get "bifrost/dev".
func SetBifrostUserAgent(version string, enabled bool) {
	ua := ""
	if enabled {
		ua = "bifrost/" + version
	}
	bifrostUserAgent.Store(&ua)
}

// BifrostUserAgent returns the User-Agent set by SetBifrostUserAgent, or "" when it is off.
func BifrostUserAgent() string {
	return *bifrostUserAgent.Load()
}

// ApplyBifrostUserAgent sets client.Name to BifrostUserAgent. fasthttp sends Name only
// when a request carries no User-Agent of its own, so a provider that sets its own value
// per request (GitHub Copilot) keeps it. A client that already chose a Name, or set
// NoDefaultUserAgentHeader to send none, is left alone.
func ApplyBifrostUserAgent(client *fasthttp.Client) {
	if client == nil || client.Name != "" || client.NoDefaultUserAgentHeader {
		return
	}
	client.Name = BifrostUserAgent()
}
