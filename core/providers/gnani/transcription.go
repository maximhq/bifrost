package gnani

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"maps"
	"mime/multipart"
	"net/http"
	"slices"
	"strings"

	"github.com/bytedance/sonic"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/valyala/fasthttp"
)

func prismaLanguage(model, language string) (string, error) {
	if model != "prisma-v2.5" && model != "prisma-v3.0" {
		return "", fmt.Errorf("unsupported Prisma model %q", model)
	}
	language = strings.TrimSpace(language)
	if model == "prisma-v3.0" && (language == "" || language == "indic-auto") {
		return "indic-auto", nil
	}
	parts := strings.Split(language, ",")
	if len(parts) > 4 || (model == "prisma-v2.5" && len(parts) != 1) {
		return "", fmt.Errorf("invalid number of language hints for %s", model)
	}
	for i, part := range parts {
		code := strings.ToLower(strings.TrimSpace(part))
		code = strings.TrimSuffix(code, "-in")
		switch code {
		case "bn", "en", "gu", "hi", "kn", "ml", "mr", "pa", "ta", "te":
			parts[i] = code + "-IN"
		default:
			return "", fmt.Errorf("%s requires a supported language code, got %q", model, part)
		}
	}
	return strings.Join(parts, ","), nil
}

// PCM WAV carries enough information to check the 30-second limit before uploading.
// Compressed containers are duration-checked by Gnani after decoding.
func checkPrismaAudio(audio []byte) (float64, error) {
	if len(audio) == 0 {
		return 0, fmt.Errorf("audio file is required")
	}
	if !bytes.HasPrefix(audio, []byte("RIFF")) {
		return 0, nil
	}
	if len(audio) < 12 || string(audio[8:12]) != "WAVE" {
		return 0, fmt.Errorf("invalid WAV header")
	}
	var byteRate, size uint64
	var pcm, foundData bool
	for offset := uint64(12); offset+8 <= uint64(len(audio)); {
		tag := string(audio[offset : offset+4])
		n := uint64(binary.LittleEndian.Uint32(audio[offset+4 : offset+8]))
		offset += 8
		remaining := uint64(len(audio)) - offset
		// Writers on non-seekable outputs cannot backfill the data length.
		if tag == "data" && (n == 0 || n > remaining) {
			n = remaining
		} else if n > remaining {
			return 0, fmt.Errorf("truncated WAV chunk")
		}
		switch tag {
		case "fmt ":
			if n < 16 {
				return 0, fmt.Errorf("invalid WAV format chunk")
			}
			format := binary.LittleEndian.Uint16(audio[offset:])
			// WAVEFORMATEXTENSIBLE wraps the actual encoding in a subtype GUID.
			if format == 0xfffe && n >= 40 && binary.LittleEndian.Uint16(audio[offset+16:]) >= 22 &&
				bytes.Equal(audio[offset+26:offset+40], []byte{0, 0, 0, 0, 0x10, 0, 0x80, 0, 0, 0xaa, 0, 0x38, 0x9b, 0x71}) {
				format = binary.LittleEndian.Uint16(audio[offset+24:])
			}
			pcm = format == 1 || format == 3
			byteRate = uint64(binary.LittleEndian.Uint32(audio[offset+8:]))
		case "data":
			size += n
			foundData = true
		}
		offset += n + (n & 1)
	}
	if byteRate == 0 || !foundData || size == 0 {
		return 0, fmt.Errorf("WAV file has no playable audio")
	}
	if !pcm {
		return 0, nil
	}
	if size > 30*byteRate {
		return 0, fmt.Errorf("audio exceeds Prisma's 30-second file limit")
	}
	return float64(size) / float64(byteRate), nil
}

func prismaFields(request *schemas.BifrostTranscriptionRequest) (map[string]string, error) {
	p := request.Params
	if p == nil {
		p = &schemas.TranscriptionParameters{}
	}
	var language string
	if p.Language != nil {
		language = *p.Language
	}
	if v, ok := p.ExtraParams["language_code"]; ok {
		code, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("language_code must be a string")
		}
		if language != "" && language != code {
			return nil, fmt.Errorf("set either language or language_code")
		}
		language = code
	}
	lang, err := prismaLanguage(request.Model, language)
	if err != nil {
		return nil, err
	}
	fields := map[string]string{"language_code": lang}
	// The documented selector for v2.5 is an omitted model field.
	if request.Model == "prisma-v3.0" {
		fields["model"] = request.Model
	}
	if p.ResponseFormat != nil {
		switch *p.ResponseFormat {
		case "", "json", "verbose_json", "text":
		default:
			return nil, fmt.Errorf("unsupported Prisma response_format %q", *p.ResponseFormat)
		}
	}
	if len(p.TimestampGranularities) > 0 {
		return nil, fmt.Errorf("timestamps are unavailable for Prisma file transcription")
	}
	if p.Prompt != nil && *p.Prompt != "" {
		if request.Model != "prisma-v3.0" {
			return nil, fmt.Errorf("transcription prompts require prisma-v3.0")
		}
		fields["previous_text"] = *p.Prompt
	}
	opts, err := prismaOptionFields(request.Model, p.ExtraParams)
	if err != nil {
		return nil, err
	}
	maps.Copy(fields, opts)
	return fields, nil
}

func prismaOptionFields(model string, options map[string]any) (map[string]string, error) {
	fields := make(map[string]string, len(options))
	for name, value := range options {
		switch name {
		case "format":
			switch value {
			case "verbatim", "transcribe":
			case "transliterate", "codemix":
				if model != "prisma-v3.0" {
					return nil, fmt.Errorf("%v requires prisma-v3.0", value)
				}
			default:
				return nil, fmt.Errorf("unsupported Prisma format %v", value)
			}
		case "keyterms", "topic", "previous_text", "speaker_names":
			if model != "prisma-v3.0" {
				return nil, fmt.Errorf("%s requires prisma-v3.0", name)
			}
		case "bias_score":
			if model != "prisma-v2.5" {
				return nil, fmt.Errorf("bias_score requires prisma-v2.5")
			}
		case "bias_list", "enable_substitution", "substitution_map", "itn_native_numerals":
		default:
			continue
		}
		if str, ok := value.(string); ok {
			fields[name] = str
		} else {
			encoded, err := providerUtils.MarshalSorted(value)
			if err != nil {
				return nil, fmt.Errorf("invalid %s: %w", name, err)
			}
			fields[name] = string(encoded)
		}
	}
	return fields, nil
}

func (provider *GnaniProvider) Transcription(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostTranscriptionRequest) (*schemas.BifrostTranscriptionResponse, *schemas.BifrostError) {
	if request == nil || request.Input == nil {
		return nil, providerUtils.NewBifrostBadRequestError("audio file is required")
	}
	seconds, err := checkPrismaAudio(request.Input.File)
	if err != nil {
		return nil, providerUtils.NewBifrostBadRequestError(err.Error())
	}
	fields, err := prismaFields(request)
	if err != nil {
		return nil, providerUtils.NewBifrostBadRequestError(err.Error())
	}
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	name := request.Input.Filename
	if name == "" {
		name = providerUtils.AudioFilenameFromBytes(request.Input.File)
	}
	part, err := writer.CreateFormFile("audio_file", name)
	if err == nil {
		_, err = part.Write(request.Input.File)
	}
	for _, field := range slices.Sorted(maps.Keys(fields)) {
		if err != nil {
			break
		}
		err = writer.WriteField(field, fields[field])
	}
	if err == nil {
		err = writer.Close()
	}
	if err != nil {
		return nil, providerUtils.NewBifrostOperationError("encode Prisma multipart request", err)
	}
	req, resp := fasthttp.AcquireRequest(), fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)
	providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)
	req.SetRequestURI(provider.networkConfig.BaseURL + providerUtils.GetPathFromContext(ctx, "/stt/v3"))
	req.Header.SetMethod(http.MethodPost)
	req.Header.SetContentType(writer.FormDataContentType())
	req.Header.Set("X-API-Key-ID", key.Value.GetValue())
	req.SetBodyRaw(body.Bytes())
	latency, bErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
	defer wait()
	if bErr != nil {
		return nil, bErr
	}
	headers := providerUtils.ExtractProviderResponseHeaders(resp)
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, headers)
	if resp.StatusCode() != http.StatusOK {
		return nil, providerUtils.EnrichError(ctx, speechAPIError(resp), nil, nil, false, provider.sendBackRawResponse, latency)
	}
	data, err := providerUtils.CheckAndDecodeBody(resp)
	if err != nil {
		return nil, providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseDecode, err)
	}
	var result struct {
		Success    *bool   `json:"success"`
		Transcript *string `json:"transcript"`
		Truncated  bool    `json:"truncated"`
		Language   *string `json:"detected_language_code"`
	}
	if err = sonic.Unmarshal(data, &result); err != nil {
		return nil, providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseDecode, err)
	}
	if result.Success != nil && !*result.Success {
		bErr := speechAPIError(resp)
		bErr.StatusCode = new(http.StatusBadRequest)
		if bErr.Error.Message == "" {
			bErr.Error.Message = "Prisma did not return a successful transcript"
		}
		return nil, providerUtils.EnrichError(ctx, bErr, nil, nil, false, provider.sendBackRawResponse, latency)
	}
	if result.Success == nil || result.Transcript == nil {
		return nil, providerUtils.NewBifrostOperationError("Prisma did not return a successful transcript", nil)
	}
	if result.Truncated && request.Params != nil && schemas.IsPlainTextTranscriptionFormat(request.Params.ResponseFormat) {
		return nil, providerUtils.NewBifrostOperationError("Prisma reached its output limit; request JSON for the partial transcript or split the audio", nil)
	}
	response := &schemas.BifrostTranscriptionResponse{Text: *result.Transcript, Truncated: result.Truncated, Language: result.Language, ExtraFields: schemas.BifrostResponseExtraFields{Latency: latency.Milliseconds(), ProviderResponseHeaders: headers}}
	if seconds > 0 {
		response.Usage = &schemas.TranscriptionUsage{Type: "duration", Seconds: &seconds}
	}
	if request.Params != nil {
		response.ResponseFormat = request.Params.ResponseFormat
	}
	if providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse) {
		var raw any
		if sonic.Unmarshal(data, &raw) == nil {
			response.ExtraFields.RawResponse = raw
		}
	}
	return response, nil
}
