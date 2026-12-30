package gnani

import (
	"fmt"

	"github.com/bytedance/sonic"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
)

type timbreAudioConfig struct {
	Container   string `json:"container"`
	SampleRate  int    `json:"sample_rate,omitempty"`
	Encoding    string `json:"encoding,omitempty"`
	NumChannels *int   `json:"num_channels,omitempty"`
	SampleWidth *int   `json:"sample_width,omitempty"`
	Bitrate     string `json:"bitrate,omitempty"`
}
type timbreRequest struct {
	SpeakerEmbedding any               `json:"speaker_embedding,omitempty"`
	Text             string            `json:"text"`
	Model            string            `json:"model"`
	Voice            string            `json:"voice,omitempty"`
	Language         string            `json:"language,omitempty"`
	Speed            *float64          `json:"speed,omitempty"`
	AudioConfig      timbreAudioConfig `json:"audio_config"`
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
	if a.NumChannels != nil && (*a.NumChannels < 1 || *a.NumChannels > 8) {
		return fmt.Errorf("number of Timbre audio channels must be between 1 and 8")
	}
	if a.SampleWidth != nil && (*a.SampleWidth < 1 || *a.SampleWidth > 4) {
		return fmt.Errorf("sample width must be 1 to 4 bytes for Timbre")
	}
	switch a.Encoding {
	case "":
	case "linear_pcm", "pcm_s16le":
		if a.Container != "raw" && a.Container != "wav" {
			if a.Encoding != "linear_pcm" {
				return fmt.Errorf("pcm_s16le requires raw or wav")
			}
			a.Encoding = "" // compressed containers select their own codec
		}
	case "pcm_mulaw", "pcm_alaw":
		if a.Container != "raw" {
			return fmt.Errorf("%s requires the raw container", a.Encoding)
		}
		a.Container, a.Encoding = a.Encoding[4:], ""
	case "oggopus":
		if a.Container != "raw" && a.Container != "ogg" {
			return fmt.Errorf("oggopus requires raw or ogg")
		}
		a.Container, a.Encoding = "ogg", ""
	default:
		return fmt.Errorf("unsupported Timbre encoding %q", a.Encoding)
	}
	if a.Container == "mulaw" || a.Container == "alaw" {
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

	return nil
}

// timbreOptions builds the per-session synthesis options shared by all text segments.
func timbreOptions(req *schemas.BifrostSpeechRequest) (*timbreRequest, error) {
	if req == nil {
		return nil, fmt.Errorf("speech configuration is required")
	}
	p := req.Params
	if p == nil {
		return nil, fmt.Errorf("speech parameters are required")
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
	}
	if audio.Container == "" {
		return nil, fmt.Errorf("unsupported audio format")
	}
	if err := audio.validate(); err != nil {
		return nil, err
	}
	if p.ResponseFormat != "" && timbreContainer(p.ResponseFormat) != audio.Container {
		return nil, fmt.Errorf("response_format conflicts with the configured audio encoding")
	}
	embedding, provided := p.ExtraParams["speaker_embedding"]
	if req.Model == "vachana-vc-v1" {
		if p.VoiceConfig != nil || p.LanguageCode != nil || p.Speed != nil || p.ExtraParams["language"] != nil {
			return nil, fmt.Errorf("omit voice, language and speed for Vachana")
		}
		data, err := providerUtils.MarshalSorted(embedding)
		if err != nil || providerUtils.GetJSONField(data, "embedding").Str == "" || !providerUtils.GetJSONField(data, "shape").IsArray() || providerUtils.GetJSONField(data, "dtype").Str == "" {
			return nil, fmt.Errorf("provide the complete Vachana speaker_embedding object")
		}
		if audio.SampleRate > 44100 || audio.Container == "alaw" || audio.Bitrate == "32k" || audio.Bitrate == "64k" {
			return nil, fmt.Errorf("unsupported Vachana audio configuration")
		}
		return &timbreRequest{Model: req.Model, SpeakerEmbedding: embedding, AudioConfig: audio}, nil
	}
	if provided {
		return nil, fmt.Errorf("speaker_embedding requires vachana-vc-v1")
	}
	if req.Model != "timbre-v2.5" && req.Model != "timbre-v3.0" {
		return nil, fmt.Errorf("unsupported Timbre model %q", req.Model)
	}
	if p.VoiceConfig == nil || p.VoiceConfig.Voice == nil {
		return nil, fmt.Errorf("a Timbre voice is required")
	}
	v := *p.VoiceConfig.Voice
	if !isTimbreVoice(req.Model, v) {
		return nil, fmt.Errorf("voice %q is not available for %s", v, req.Model)
	}
	var speedParam *float64
	if p.Speed != nil {
		speed := *p.Speed
		if req.Model == "timbre-v3.0" && speed != 0.8 && speed != 1 && speed != 1.2 || req.Model == "timbre-v2.5" && (speed < 0.85 || speed > 1.15) {
			return nil, fmt.Errorf("unsupported speed for %s", req.Model)
		}
		speedParam = &speed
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
	return &timbreRequest{Model: req.Model, Voice: v, Language: language, Speed: speedParam, AudioConfig: audio}, nil
}
