package gnani

import (
	"encoding/json"
	"errors"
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
}

type prismaHandshakeKey struct{}

type prismaTranscriptionOptions struct {
	Model    string  `json:"model"`
	Language *string `json:"language"`
}

type prismaUpdateFrame struct {
	Type    schemas.RealtimeEventType `json:"type"`
	Session struct {
		InputAudioFormat string                     `json:"input_audio_format"`
		Transcription    prismaTranscriptionOptions `json:"input_audio_transcription"`
		Audio            struct {
			Input struct {
				Format struct {
					Type string `json:"type"`
					Rate *int   `json:"rate"`
				} `json:"format"`
				Transcription *prismaTranscriptionOptions `json:"transcription"`
			} `json:"input"`
		} `json:"audio"`
	} `json:"session"`
}

// apply merges GA and legacy settings, including settings that arrive before the frame naming the model.
func (s *prismaSettings) apply(frame []byte) (schemas.RealtimeEventType, error) {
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
		options = &session.Transcription
	}
	if options.Model != "" {
		// The translator sees the original JSON even after the gateway pins the routing model.
		model := strings.TrimPrefix(options.Model, string(schemas.Gnani)+"/")
		if s.requestedModel != "" && model != s.requestedModel {
			return "", errors.New("open a new Prisma session to change the model")
		}
		s.requestedModel = model
	}
	if options.Language != nil {
		s.language = *options.Language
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
	var audioRate int
	for _, frame := range frames {
		kind, err := settings.apply(frame)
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
		}
	}
	lang, err := prismaLanguage(model, settings.language)
	if err != nil {
		return nil, providerUtils.NewBifrostBadRequestError(err.Error())
	}
	settings.language = lang
	headers, _ := provider.RealtimeHeaders(ctx, key)
	headers["model"], headers["language_code"], headers["x-sample-rate"] = model, settings.language, strconv.Itoa(settings.rate)
	socket, bErr := dial(ctx, url, headers)
	if bErr != nil {
		return nil, bErr
	}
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
