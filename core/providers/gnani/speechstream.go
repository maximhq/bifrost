package gnani

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/bytedance/sonic"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/valyala/fasthttp"
)

func readTimbreEvents(reader providerUtils.SSEEventReader, emit func([]byte)) error {
	started, received := false, false
	last := -1
	for {
		event, data, err := reader.ReadEvent()
		if errors.Is(err, io.EOF) {
			return io.ErrUnexpectedEOF
		}
		if err != nil {
			return err
		}
		switch event {
		case "start":
			if started {
				return fmt.Errorf("duplicate Timbre start event")
			}
			started = true
		case "chunk", "complete":
			if !started {
				return fmt.Errorf("received Timbre %s before start", event)
			}
			var frame struct {
				Index *int   `json:"chunk_index"`
				Audio []byte `json:"audio"`
				Final bool   `json:"is_final"`
			}
			if err = sonic.Unmarshal(data, &frame); err != nil {
				return fmt.Errorf("invalid Timbre %s: %w", event, err)
			}
			if frame.Index == nil || *frame.Index < 0 || (last < 0 && *frame.Index > 1) || (last >= 0 && *frame.Index != last+1) {
				return fmt.Errorf("out-of-order Timbre %s", event)
			}
			last = *frame.Index
			if event == "complete" {
				if !frame.Final || len(frame.Audio) != 0 || !received {
					return fmt.Errorf("invalid Timbre completion")
				}
				return nil
			}
			if frame.Final || len(frame.Audio) == 0 {
				return fmt.Errorf("empty Timbre audio chunk")
			}
			received = true
			emit(frame.Audio)
		case "error":
			var failure struct {
				Message string `json:"message"`
				Error   string `json:"error"`
			}
			_ = sonic.Unmarshal(data, &failure)
			return fmt.Errorf("speech synthesis failed: %s %s", failure.Message, failure.Error)
		}
	}
}

func (provider *GnaniProvider) SpeechStream(ctx *schemas.BifrostContext, hooks schemas.PostHookRunner, finalize func(context.Context), key schemas.Key, request *schemas.BifrostSpeechRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	req, _, bErr := provider.timbreHTTP(ctx, key, request, "/api/v1/tts/sse")
	if bErr != nil {
		return nil, bErr
	}
	defer fasthttp.ReleaseRequest(req)
	req.Header.Set("Accept", "text/event-stream")
	resp := fasthttp.AcquireResponse()
	resp.StreamBody = true
	providerUtils.SetStreamIdleTimeoutIfEmpty(ctx, provider.networkConfig.StreamIdleTimeoutInSeconds)
	start := time.Now()
	if err := providerUtils.DoStreamingRequest(ctx, provider.streamingClient, req, resp); err != nil {
		providerUtils.ReleaseStreamingResponse(ctx, resp)
		if ctx.Err() != nil {
			return nil, providerUtils.NewBifrostOperationError("Timbre stream cancelled", ctx.Err())
		}
		if errors.Is(err, fasthttp.ErrTimeout) {
			return nil, providerUtils.NewBifrostTimeoutError(schemas.ErrProviderRequestTimedOut, err)
		}
		return nil, providerUtils.NewBifrostUpstreamConnectionError(schemas.ErrProviderDoRequest, err)
	}
	headers := providerUtils.ExtractProviderResponseHeaders(resp)
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, headers)
	if resp.StatusCode() != fasthttp.StatusOK {
		defer providerUtils.ReleaseStreamingResponse(ctx, resp)
		if stream := resp.BodyStream(); stream != nil {
			stop := providerUtils.SetupStreamCancellation(ctx, stream, provider.logger)
			reader, stopIdle := providerUtils.NewIdleTimeoutReader(stream, stream, providerUtils.GetStreamIdleTimeout(ctx), ctx)
			body, readErr := io.ReadAll(io.LimitReader(reader, 512<<10))
			stopIdle()
			stop()
			if readErr != nil {
				return nil, providerUtils.NewBifrostUpstreamConnectionError("read Timbre error response", readErr)
			}
			// Keep stream ownership with ReleaseStreamingResponse, including on cancellation.
			var buffered fasthttp.Response
			resp.Header.CopyTo(&buffered.Header)
			buffered.SetBodyRaw(body)
			resp = &buffered
		}
		return nil, providerUtils.EnrichError(ctx, speechAPIError(resp), nil, nil, false, provider.sendBackRawResponse, time.Since(start))
	}
	ch := make(chan *schemas.BifrostStreamChunk, 1)
	go func() {
		defer providerUtils.CloseStream(ctx, ch)
		defer providerUtils.RecoverStreamPanic(ctx, hooks, ch, provider.logger, finalize)
		defer providerUtils.ReleaseStreamingResponse(ctx, resp)
		reader, release := providerUtils.DecompressStreamBody(resp)
		defer release()
		reader, stopIdle := providerUtils.NewIdleTimeoutReader(reader, resp.BodyStream(), providerUtils.GetStreamIdleTimeout(ctx), ctx)
		defer stopIdle()
		stop := providerUtils.SetupStreamCancellation(ctx, resp.BodyStream(), provider.logger)
		defer stop()
		defer providerUtils.EnsureStreamFinalizerCalled(ctx, finalize)
		previous := start
		i := 0
		send := func(kind schemas.SpeechStreamResponseType, audio []byte) {
			now := time.Now()
			chunk := &schemas.BifrostSpeechStreamResponse{Type: kind, Audio: audio, ExtraFields: schemas.BifrostResponseExtraFields{ChunkIndex: i, Latency: now.Sub(previous).Milliseconds(), ProviderResponseHeaders: headers}}
			if kind == schemas.SpeechStreamResponseTypeDone {
				chunk.ExtraFields.Latency = now.Sub(start).Milliseconds()
				chunk.BackfillParams(request)
			}
			providerUtils.ProcessAndSendResponse(ctx, hooks, providerUtils.GetBifrostResponseForStreamResponse(nil, nil, nil, chunk, nil, nil), ch, finalize)
			previous = now
			i++
		}
		err := readTimbreEvents(providerUtils.GetSSEEventReader(ctx, reader), func(audio []byte) { send(schemas.SpeechStreamResponseTypeDelta, audio) })
		if ctx.Err() != nil {
			providerUtils.HandleStreamCancellation(ctx, hooks, ch, provider.logger, finalize, nil)
			return
		}
		if errors.Is(err, io.ErrUnexpectedEOF) {
			providerUtils.SendStreamTruncatedError(ctx, hooks, ch, provider.logger, finalize, nil)
			return
		}
		ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
		if err != nil {
			providerUtils.ProcessAndSendError(ctx, hooks, err, ch, provider.logger, finalize)
			return
		}
		send(schemas.SpeechStreamResponseTypeDone, []byte{})
	}()
	return ch, nil
}
