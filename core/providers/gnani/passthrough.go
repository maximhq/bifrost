package gnani

import (
	"bytes"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/tidwall/gjson"
	"github.com/valyala/fasthttp"
)

const batchJobs = "/stt/v3/batch/jobs"
const batchUploads = "/stt/v3/batch/v2/jobs"

var batchRead = regexp.MustCompile(`^/stt/v3/batch/jobs(/[A-Za-z0-9_-]+(/files)?)?$`)
var batchAction = regexp.MustCompile(`^/stt/v3/batch/jobs/[A-Za-z0-9_-]+/(start|cancel)$`)

// PassthroughModel resolves the model before key selection. Job management is
// account-scoped and requires explicit passthrough access for virtual keys.
func PassthroughModel(r *schemas.BifrostPassthroughRequest) (string, error) {
	switch {
	case r.Method == http.MethodPost && r.Path == "/api/v1/tts/voice-clone/embeddings":
		if r.Form == nil || len(r.Form.File["audio_file"]) != 1 {
			return "", fmt.Errorf("expected one audio_file recording")
		}
		return "vachana-vc-v1", nil
	case r.Method == http.MethodGet && batchRead.MatchString(r.Path),
		r.Method == http.MethodPost && batchAction.MatchString(r.Path):
		return "", nil
	case r.Method == http.MethodPost && (r.Path == batchJobs || r.Path == batchUploads):
		var config gjson.Result
		if r.Form != nil {
			cfg := r.Form.Value["config"]
			if r.Path != batchJobs || len(cfg) != 1 || !gjson.Valid(cfg[0]) {
				return "", fmt.Errorf("expected one Prisma batch config field")
			}
			config = gjson.Parse(cfg[0])
		} else if gjson.ValidBytes(r.Body) {
			config = uniqueField(gjson.ParseBytes(r.Body), "config")
		}
		model := uniqueField(config, "model").Str
		if model != "prisma-v2.5" && model != "prisma-v3.0" {
			return "", fmt.Errorf("expected a Prisma batch config.model")
		}
		return model, nil
	default:
		return "", fmt.Errorf("unsupported Gnani operation")
	}
}

// Refuse ambiguous selectors before the gateway and upstream can interpret them differently.
func uniqueField(object gjson.Result, name string) gjson.Result {
	var field gjson.Result
	object.ForEach(func(k, v gjson.Result) bool {
		if strings.EqualFold(k.Str, name) {
			if k.Str != name || field.Exists() {
				field = gjson.Result{}
				return false
			}
			field = v
		}
		return true
	})
	return field
}

// SendsPassthroughBodySource keeps multipart recordings out of the in-memory request body.
func (*GnaniProvider) SendsPassthroughBodySource() {}

func (provider *GnaniProvider) Passthrough(ctx *schemas.BifrostContext, key schemas.Key, r *schemas.BifrostPassthroughRequest) (*schemas.BifrostPassthroughResponse, *schemas.BifrostError) {
	model, err := PassthroughModel(r)
	if err != nil {
		return nil, providerUtils.NewBifrostBadRequestError(err.Error())
	}
	if model != r.Model {
		return nil, providerUtils.NewBifrostBadRequestError("Gnani request model does not match its configuration")
	}
	url, err := providerUtils.BuildPassthroughURL(provider.networkConfig.BaseURL, r.Path, r.RawQuery)
	if err != nil {
		return nil, providerUtils.NewBifrostBadRequestError(err.Error())
	}
	req := fasthttp.AcquireRequest()
	defer fasthttp.ReleaseRequest(req)
	req.SetRequestURI(url)
	req.Header.SetMethod(r.Method)
	providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)
	for name, value := range r.SafeHeaders {
		if strings.EqualFold(name, "Content-Type") || strings.EqualFold(name, "Accept") {
			req.Header.Set(name, value)
		}
	}
	req.Header.Set("X-API-Key-ID", key.Value.GetValue())
	if err := providerUtils.SetPassthroughRequestBody(req, r); err != nil {
		return nil, providerUtils.NewBifrostOperationError("prepare Gnani upload", err)
	}
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseResponse(resp)
	latency, bErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
	defer wait()
	if bErr != nil {
		return nil, bErr
	}
	headers := providerUtils.ExtractPassthroughProviderResponseHeaders(resp)
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, headers)
	body, err := providerUtils.CheckAndDecodeBody(resp)
	if err != nil {
		return nil, providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseDecode, err)
	}
	return &schemas.BifrostPassthroughResponse{
		StatusCode: resp.StatusCode(), Headers: headers, Body: bytes.Clone(body),
		ExtraFields: schemas.BifrostResponseExtraFields{Latency: latency.Milliseconds(), ProviderResponseHeaders: headers, PassthroughPath: r.Path},
	}, nil
}
