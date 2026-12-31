package utils

import (
	"bytes"
	"strings"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/valyala/fasthttp"
)

// providerRequestIDHeaders are the response headers in which a provider names its own ID for a
// request, in the order logs print them: request-id (Anthropic, and Claude on Azure Foundry),
// x-request-id (OpenAI), apim-request-id (Azure's API gateway) and x-amzn-requestid (AWS).
var providerRequestIDHeaders = []string{"request-id", "x-request-id", "apim-request-id", "x-amzn-requestid"}

// ApplyProviderRequestIDs stamps the provider's own IDs for the request, read from the response
// headers, onto the error's ExtraFields.ProviderRequestIDs, so a log that names the error can name
// the upstream request too. It leaves the error alone when the headers carry none.
func ApplyProviderRequestIDs(bifrostErr *schemas.BifrostError, headers *fasthttp.ResponseHeader) {
	if bifrostErr == nil || headers == nil {
		return
	}
	for _, name := range providerRequestIDHeaders {
		value := bytes.TrimSpace(headers.Peek(name))
		if len(value) == 0 {
			continue
		}
		if bifrostErr.ExtraFields.ProviderRequestIDs == nil {
			bifrostErr.ExtraFields.ProviderRequestIDs = make(map[string]string, 2)
		}
		bifrostErr.ExtraFields.ProviderRequestIDs[name] = string(value)
	}
}

// FormatProviderRequestIDs renders the IDs ApplyProviderRequestIDs stamped as
// "upstream request-id=req_1 apim-request-id=a1", in header order, or "" when there are none.
func FormatProviderRequestIDs(ids map[string]string) string {
	if len(ids) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("upstream")
	for _, name := range providerRequestIDHeaders {
		if value, ok := ids[name]; ok {
			b.WriteString(" " + name + "=" + value)
		}
	}
	return b.String()
}
