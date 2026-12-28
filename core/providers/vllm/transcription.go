package vllm

import (
	"github.com/bytedance/sonic"
	schemas "github.com/maximhq/bifrost/core/schemas"
)

// parseVLLMTranscriptionStreamChunk parses vLLM's transcription stream JSON and returns
// a BifrostTranscriptionStreamResponse. It returns (nil, false) if the payload is not
// valid vLLM format or has no content to emit.
func parseVLLMTranscriptionStreamChunk(jsonData []byte) (*schemas.BifrostTranscriptionStreamResponse, bool) {
	var chunk vLLMTranscriptionStreamChunk
	if err := sonic.Unmarshal(jsonData, &chunk); err != nil {
		return nil, false
	}
	// Done chunk: has usage (e.g. final event)
	if chunk.Usage != nil {
		return &schemas.BifrostTranscriptionStreamResponse{
			Type:  schemas.TranscriptionStreamResponseTypeDone,
			Usage: chunk.Usage,
		}, true
	}
	// Delta chunk: has choices[].delta.content
	if len(chunk.Choices) == 0 || chunk.Choices[0].Delta.Content == nil {
		return nil, false
	}
	// vLLM splits long audio into chunks and sends finish_reason "stop" on the last
	// delta of each one, so a stop is not the end of the stream: that is the usage
	// event or [DONE].
	return &schemas.BifrostTranscriptionStreamResponse{
		Type:  schemas.TranscriptionStreamResponseTypeDelta,
		Delta: chunk.Choices[0].Delta.Content,
	}, true
}
