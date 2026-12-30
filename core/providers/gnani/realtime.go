package gnani

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
)

var (
	_ schemas.RealtimeProvider           = (*GnaniProvider)(nil)
	_ schemas.RealtimeTranslatorProvider = (*GnaniProvider)(nil)
	_ schemas.RealtimeBootstrapConnector = (*GnaniProvider)(nil)
)

type prismaSettings struct {
	rate             int
	language         string
	requestedModel   string
	bootstrapUpdates int
	bootstrapOptions map[string]string
	options          map[string]any
}

type prismaHandshakeKey struct{}

type prismaUpdateFrame struct {
	Type    schemas.RealtimeEventType `json:"type"`
	Session struct {
		Turn             map[string]any `json:"turn_detection"`
		InputAudioFormat string         `json:"input_audio_format"`
		Transcription    map[string]any `json:"input_audio_transcription"`
		Audio            struct {
			Input struct {
				Turn   map[string]any `json:"turn_detection"`
				Format struct {
					Type string `json:"type"`
					Rate *int   `json:"rate"`
				} `json:"format"`
				Transcription map[string]any `json:"transcription"`
			} `json:"input"`
		} `json:"audio"`
	} `json:"session"`
}

// apply merges GA and legacy settings, including settings that arrive before the frame naming the model.
func (s *prismaSettings) apply(frame []byte, model string, headers map[string]string) (schemas.RealtimeEventType, error) {
	var update prismaUpdateFrame
	if err := schemas.Unmarshal(frame, &update); err != nil {
		return "", err
	}
	if update.Type != schemas.RTEventSessionUpdate && update.Type != "transcription_session.update" {
		return update.Type, nil
	}
	session := update.Session
	input := session.Audio.Input
	if (session.InputAudioFormat != "" && session.InputAudioFormat != "pcm16") || (input.Format.Type != "" && input.Format.Type != "audio/pcm") {
		return "", errors.New("expected mono signed 16-bit PCM audio for Prisma")
	}
	if input.Format.Rate != nil {
		switch *input.Format.Rate {
		case 8000, 16000, 44100, 48000:
			s.rate = *input.Format.Rate
		default:
			return "", errors.New("supported Prisma PCM rates are 8000, 16000, 44100 and 48000 Hz")
		}
	}
	options := input.Transcription
	if options == nil {
		options = session.Transcription
	}
	turn := input.Turn
	if turn == nil {
		turn = session.Turn
	}
	s.options = nil
	for name, value := range turn {
		if name == "type" {
			if value != "server_vad" {
				return "", errors.New("Prisma requires server_vad")
			}
			continue
		}
		if headers == nil {
			return "", errors.New("open a new Prisma connection to change voice activity detection")
		}
		v, ok := value.(float64)
		if !ok {
			return "", fmt.Errorf("invalid Prisma %s", name)
		}
		var header string
		switch {
		case name == "threshold" && v >= 0 && v <= 1:
			header = "x-vad-threshold"
		case name == "silence_duration_ms" && v >= 100 && v <= 2000 && v == float64(int(v)):
			header = "x-min-silence-ms"
		case name == "min_speech_ms" && v >= 50 && v <= 2000 && v == float64(int(v)):
			header = "x-min-speech-ms"
		case name == "min_segment_ms" && v >= 100 && v <= 1000 && v == float64(int(v)):
			header = "x-min-segment-ms"
		case name == "max_speech_s" && v >= 5 && v <= 120:
			header = "x-max-speech-s"
		default:
			return "", fmt.Errorf("invalid Prisma VAD option %s", name)
		}
		headers[header] = strconv.FormatFloat(v, 'f', -1, 64)
	}
	if raw, ok := options["model"]; ok {
		name, ok := raw.(string)
		if !ok {
			return "", errors.New("invalid Prisma model")
		}
		name = strings.TrimPrefix(name, string(schemas.Gnani)+"/")
		if s.requestedModel != "" && name != s.requestedModel {
			return "", errors.New("open a new Prisma session to change the model")
		}
		s.requestedModel = name
	}
	if raw, ok := options["language"]; ok {
		lang, ok := raw.(string)
		if !ok {
			return "", errors.New("invalid Prisma language")
		}
		s.language = lang
	}
	if _, ok := options["keyterms"]; ok {
		if _, both := options["bias_list"]; both {
			return "", errors.New("set either keyterms or bias_list")
		}
	}
	if prompt, ok := options["prompt"]; ok {
		if _, both := options["previous_text"]; both {
			return "", errors.New("set either prompt or previous_text")
		}
		options["previous_text"] = prompt
	}
	for name, value := range options {
		switch name {
		case "model", "language", "prompt":
			continue
		case "topic", "previous_text", "speaker_names":
			if headers == nil {
				return "", fmt.Errorf("open a new Prisma connection to change %s", name)
			}
		case "bias_list", "keyterms", "bias_score", "format", "itn_native_numerals", "enable_substitution", "substitution_map":
		default:
			return "", fmt.Errorf("unsupported Prisma option %s", name)
		}
		if s.options == nil {
			s.options = make(map[string]any)
		}
		s.options[name] = value
	}
	if len(s.options) > 0 {
		fields, err := prismaOptionFields(model, s.options)
		if err != nil {
			return "", err
		}
		for name, value := range fields {
			if strings.ContainsAny(value, "\r\n\x00") {
				return "", fmt.Errorf("invalid Prisma header %s", name)
			}
			if headers != nil {
				headers[name] = value
			}
		}
	}
	return update.Type, nil
}

func (provider *GnaniProvider) SupportsRealtimeAPI() bool { return true }

func (provider *GnaniProvider) RealtimeWebSocketURL(_ *schemas.BifrostContext, _ schemas.Key, model, intent string) (string, *schemas.BifrostError) {
	if intent != "transcription" {
		return "", providerUtils.NewUnsupportedOperationError(schemas.RealtimeRequest, provider.GetProviderKey())
	}
	if model != "prisma-v2.5" && model != "prisma-v3.0" {
		return "", providerUtils.NewBifrostBadRequestError("unknown Prisma transcription model: " + model)
	}
	return "ws" + strings.TrimPrefix(provider.networkConfig.BaseURL, "http") + "/stt/v3/stream", nil
}

func (provider *GnaniProvider) RealtimeHeaders(_ *schemas.BifrostContext, key schemas.Key) (map[string]string, *schemas.BifrostError) {
	headers := make(map[string]string, len(provider.networkConfig.ExtraHeaders)+1)
	for name, value := range provider.networkConfig.ExtraHeaders {
		headers[strings.ToLower(name)] = value.GetValue()
	}
	headers["x-api-key-id"] = key.Value.GetValue()
	return headers, nil
}

func (provider *GnaniProvider) ConnectRealtimeWithBootstrap(ctx *schemas.BifrostContext, key schemas.Key, model, intent string, frames [][]byte, dial schemas.RealtimeDialer) (schemas.RealtimeUpstream, *schemas.BifrostError) {
	url, bErr := provider.RealtimeWebSocketURL(ctx, key, model, intent)
	if bErr != nil {
		return nil, bErr
	}
	settings := prismaSettings{rate: 16000}
	headers, _ := provider.RealtimeHeaders(ctx, key)
	var audioRate int
	for _, frame := range frames {
		kind, err := settings.apply(frame, model, headers)
		if err != nil {
			return nil, providerUtils.NewBifrostBadRequestError(err.Error())
		}
		switch kind {
		case schemas.RTEventInputAudioAppend:
			audioRate = settings.rate
		case schemas.RTEventSessionUpdate, "transcription_session.update":
			if audioRate != 0 && settings.rate != audioRate {
				return nil, providerUtils.NewBifrostBadRequestError("cannot change the Prisma sample rate after appending audio")
			}
			settings.bootstrapUpdates++
			for name := range settings.options {
				if settings.bootstrapOptions == nil {
					settings.bootstrapOptions = make(map[string]string)
				}
				settings.bootstrapOptions[name] = headers[name]
			}
		}
	}
	lang, err := prismaLanguage(model, settings.language)
	if err != nil {
		return nil, providerUtils.NewBifrostBadRequestError(err.Error())
	}
	settings.language = lang
	headers["model"], headers["language_code"], headers["x-sample-rate"] = model, settings.language, strconv.Itoa(settings.rate)
	socket, bErr := dial(ctx, url, headers)
	if bErr != nil {
		return nil, bErr
	}
	settings.options = nil
	ctx.SetValue(prismaHandshakeKey{}, settings)
	return newPrismaAudioWriter(ctx, socket, settings.rate), nil
}

func (*prismaTranslator) PacesRealtimeInput() bool { return true }

func (provider *GnaniProvider) NewRealtimeTranslator(ctx *schemas.BifrostContext, _ schemas.Key, model string) (schemas.RealtimeTranslator, *schemas.BifrostError) {
	if model != "prisma-v2.5" && model != "prisma-v3.0" {
		return nil, providerUtils.NewBifrostBadRequestError("unknown Prisma transcription model: " + model)
	}
	return &prismaTranslator{ctx: ctx, model: model}, nil
}

func (provider *GnaniProvider) SupportsRealtimeWebRTC() bool {
	return false
}

// ExchangeRealtimeWebRTCSDP is not supported by Prisma.
func (provider *GnaniProvider) ExchangeRealtimeWebRTCSDP(_ *schemas.BifrostContext, _ schemas.Key, _ string, _ string, _ json.RawMessage) (string, *schemas.BifrostError) {
	return "", providerUtils.NewUnsupportedOperationError(schemas.RealtimeRequest, provider.GetProviderKey())
}

var errRealtimeTranslated = errors.New("realtime transcription requires the Prisma translator")

// ToBifrostRealtimeEvent is never used: a Prisma session is translated, not relayed.
func (provider *GnaniProvider) ToBifrostRealtimeEvent(json.RawMessage) (*schemas.BifrostRealtimeEvent, error) {
	return nil, errRealtimeTranslated
}

// ToProviderRealtimeEvent is never used: a Prisma session is translated, not relayed.
func (provider *GnaniProvider) ToProviderRealtimeEvent(*schemas.BifrostRealtimeEvent) (json.RawMessage, error) {
	return nil, errRealtimeTranslated
}

func (provider *GnaniProvider) ShouldStartRealtimeTurn(*schemas.BifrostRealtimeEvent) bool {
	return false
}

func (provider *GnaniProvider) RealtimeTurnFinalEvent() schemas.RealtimeEventType {
	return schemas.RTEventInputAudioTransCompleted
}

func (provider *GnaniProvider) RealtimeWebRTCDataChannelLabel() string {
	return ""
}

func (provider *GnaniProvider) RealtimeWebSocketSubprotocol() string {
	return ""
}

func (provider *GnaniProvider) ShouldForwardRealtimeEvent(*schemas.BifrostRealtimeEvent) bool {
	return true
}

func (provider *GnaniProvider) ShouldAccumulateRealtimeOutput(schemas.RealtimeEventType) bool {
	return false
}
