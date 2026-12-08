package gnani

import (
	"bytes"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/bytedance/sonic"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/valyala/fasthttp"
)

type timbreAudioConfig struct {
	Container   string `json:"container"`
	SampleRate  int    `json:"sample_rate,omitempty"`
	Encoding    string `json:"encoding,omitempty"`
	NumChannels int    `json:"num_channels,omitempty"`
	SampleWidth int    `json:"sample_width,omitempty"`
	Bitrate     string `json:"bitrate,omitempty"`
}
type timbreRequest struct {
	Text        string            `json:"text"`
	Model       string            `json:"model"`
	Voice       string            `json:"voice"`
	Language    string            `json:"language"`
	Speed       *float64          `json:"speed,omitempty"`
	AudioConfig timbreAudioConfig `json:"audio_config"`
}

func timbreContainer(format string) string {
	switch format {
	case "", "mp3":
		return "mp3"
	case "pcm", "raw":
		return "raw"
	case "opus", "ogg":
		return "ogg"
	case "ulaw", "mulaw":
		return "mulaw"
	case "wav", "alaw":
		return format
	default:
		return ""
	}
}

func (a *timbreAudioConfig) validate() error {
	switch a.SampleRate {
	case 0, 8000, 16000, 22050, 24000, 44100, 48000:
	default:
		return fmt.Errorf("unsupported Timbre sample rate %d", a.SampleRate)
	}
	if a.NumChannels < 0 || a.NumChannels > 8 || a.SampleWidth < 0 || a.SampleWidth > 4 {
		return fmt.Errorf("invalid Timbre audio channel count or sample width")
	}
	if a.Container == "mulaw" || a.Container == "alaw" {
		if a.SampleRate != 0 && a.SampleRate != 8000 {
			return fmt.Errorf("%s requires 8000 Hz", a.Container)
		}
		a.SampleRate = 8000
	}
	if a.Bitrate != "" {
		if a.Container != "mp3" {
			return fmt.Errorf("bitrate requires mp3")
		}
		switch a.Bitrate {
		case "32k", "64k", "96k", "128k", "192k":
		default:
			return fmt.Errorf("unsupported mp3 bitrate %q", a.Bitrate)
		}
	}
	if a.Encoding != "" {
		switch a.Encoding {
		case "linear_pcm":
			if a.Container != "wav" && a.Container != "raw" {
				return fmt.Errorf("linear_pcm requires wav or raw")
			}
		default:
			return fmt.Errorf("use the container field to select a compressed encoding")
		}
	}
	return nil
}

func newTimbreRequest(req *schemas.BifrostSpeechRequest) (*timbreRequest, error) {
	if req == nil || req.Input == nil || strings.TrimSpace(req.Input.Input) == "" {
		return nil, fmt.Errorf("speech input is required")
	}
	if utf8.RuneCountInString(req.Input.Input) > 2048 {
		return nil, fmt.Errorf("Timbre accepts at most 2048 characters per request")
	}
	if req.Model != "timbre-v2.5" && req.Model != "timbre-v3.0" {
		return nil, fmt.Errorf("unsupported Timbre model %q", req.Model)
	}
	p := req.Params
	if p == nil || p.VoiceConfig == nil || p.VoiceConfig.Voice == nil {
		return nil, fmt.Errorf("a Timbre voice is required")
	}
	v := *p.VoiceConfig.Voice
	if !isTimbreVoice(req.Model, v) {
		return nil, fmt.Errorf("voice %q is not available for %s", v, req.Model)
	}
	if p.Speed != nil {
		speed := *p.Speed
		if req.Model == "timbre-v3.0" && speed != 0.8 && speed != 1 && speed != 1.2 || req.Model == "timbre-v2.5" && (speed < 0.85 || speed > 1.15) {
			return nil, fmt.Errorf("unsupported speed for %s", req.Model)
		}
	}
	language := "auto"
	if p.LanguageCode != nil {
		language = *p.LanguageCode
	}
	if raw, ok := p.ExtraParams["language"]; ok {
		var valid bool
		language, valid = raw.(string)
		if !valid {
			return nil, fmt.Errorf("language must be a string")
		}
	}
	switch language {
	case "auto", "hi-en", "hi-IN", "en-IN", "ta-IN", "te-IN", "kn-IN", "ml-IN", "mr-IN", "pa-IN", "bn-IN", "gu-IN":
	default:
		return nil, fmt.Errorf("unsupported Timbre language %q", language)
	}
	audio := timbreAudioConfig{}
	if raw, ok := p.ExtraParams["audio_config"]; ok {
		data, e := providerUtils.MarshalSorted(raw)
		if e != nil {
			return nil, e
		}
		if e = sonic.Unmarshal(data, &audio); e != nil {
			return nil, fmt.Errorf("invalid audio_config: %w", e)
		}
	}
	if audio.Container == "" {
		audio.Container = timbreContainer(p.ResponseFormat)
	} else {
		audio.Container = timbreContainer(audio.Container)
		if p.ResponseFormat != "" && timbreContainer(p.ResponseFormat) != audio.Container {
			return nil, fmt.Errorf("response_format conflicts with audio_config.container")
		}
	}
	if audio.Container == "" {
		return nil, fmt.Errorf("unsupported audio format")
	}
	if err := audio.validate(); err != nil {
		return nil, err
	}
	return &timbreRequest{Text: req.Input.Input, Model: req.Model, Voice: v, Language: language, Speed: p.Speed, AudioConfig: audio}, nil
}

func (provider *GnaniProvider) timbreHTTP(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostSpeechRequest, path string) (*fasthttp.Request, *schemas.BifrostError) {
	payload, err := newTimbreRequest(request)
	if err != nil {
		return nil, providerUtils.NewBifrostBadRequestError(err.Error())
	}
	data, err := providerUtils.MarshalProviderRequest(payload)
	if err != nil {
		return nil, providerUtils.NewBifrostOperationError("encode Timbre request", err)
	}
	req := fasthttp.AcquireRequest()
	providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)
	req.SetRequestURI(provider.networkConfig.BaseURL + providerUtils.GetPathFromContext(ctx, path))
	req.Header.SetMethod(http.MethodPost)
	req.Header.SetContentType("application/json")
	req.Header.Set("X-API-Key-ID", key.Value.GetValue())
	req.SetBodyRaw(data)
	return req, nil
}

func (provider *GnaniProvider) Speech(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostSpeechRequest) (*schemas.BifrostSpeechResponse, *schemas.BifrostError) {
	req, bErr := provider.timbreHTTP(ctx, key, request, "/api/v1/tts/inference")
	if bErr != nil {
		return nil, bErr
	}
	defer fasthttp.ReleaseRequest(req)
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseResponse(resp)
	latency, bErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
	defer wait()
	if bErr != nil {
		return nil, bErr
	}
	headers := providerUtils.ExtractProviderResponseHeaders(resp)
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, headers)
	if resp.StatusCode() != http.StatusOK {
		return nil, speechAPIError(resp)
	}
	audio, err := providerUtils.CheckAndDecodeBody(resp)
	if err != nil {
		return nil, providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseDecode, err)
	}
	if len(audio) == 0 || bytes.HasPrefix(resp.Header.ContentType(), []byte("application/json")) {
		return nil, providerUtils.NewBifrostOperationError("Timbre returned no audio", nil)
	}
	result := &schemas.BifrostSpeechResponse{Audio: bytes.Clone(audio), ExtraFields: schemas.BifrostResponseExtraFields{Latency: latency.Milliseconds(), ProviderResponseHeaders: headers}}
	if providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest) {
		providerUtils.ParseAndSetRawRequest(&result.ExtraFields, req.Body())
	}
	return result, nil
}
