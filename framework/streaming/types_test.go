package streaming

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/require"
)

// TestToBifrostResponseCarriesProcessingRegion pins that the response rebuilt from a finished
// stream keeps the processing region the attempt was sent to. The llm.call span of a stream is
// priced from this response, so without the region it reports the base cost of a regional stream.
// The stream types are read from the StreamType constants in types.go, so a new stream type fails
// here until it has a row.
func TestToBifrostResponseCarriesProcessingRegion(t *testing.T) {
	noResponse := map[StreamType]string{
		StreamTypePassthrough: "ToBifrostResponse builds no typed response for a passthrough stream",
	}
	for _, streamType := range declaredStreamTypes(t) {
		if reason, ok := noResponse[streamType]; ok {
			t.Logf("%s: %s", streamType, reason)
			continue
		}
		processed := &ProcessedStreamResponse{
			StreamType:  streamType,
			Provider:    schemas.OpenAI,
			RoutingInfo: schemas.RoutingInfo{Provider: schemas.OpenAI, ProcessingRegion: schemas.ProcessingRegionEU},
			Data:        &AccumulatedData{},
		}
		resp := processed.ToBifrostResponse()
		require.NotNil(t, resp, "%s", streamType)
		extraFields := resp.GetExtraFields()
		require.NotNil(t, extraFields, "%s: no typed response was built", streamType)
		require.Equal(t, schemas.ProcessingRegionEU, extraFields.RoutingInfo.ProcessingRegion, "%s: rebuilt response lost the processing region", streamType)
	}
}

// TestToBifrostResponsePreservesStreamedSpeechUsage pins that the response rebuilt from a
// finished speech stream carries the final chunk's full usage. The llm.call span is priced
// from this response, and speech pricing reads InputChars, which the accumulated
// BifrostLLMUsage summary does not carry; without it the span reported cost 0 while the
// log recorded the correct cost.
func TestToBifrostResponsePreservesStreamedSpeechUsage(t *testing.T) {
	accumulator := &Accumulator{}
	complete := accumulator.buildCompleteMessageFromAudioStreamChunks([]*AudioStreamChunk{
		{ChunkIndex: 0, Delta: &schemas.BifrostSpeechStreamResponse{Audio: []byte{1, 2}}},
		{
			ChunkIndex: 1,
			Delta:      &schemas.BifrostSpeechStreamResponse{Audio: []byte{3}},
			TokenUsage: &schemas.SpeechUsage{InputTokens: 10, InputChars: 42, OutputTokens: 7, TotalTokens: 17},
		},
	})
	processed := &ProcessedStreamResponse{
		StreamType: StreamTypeAudio,
		Provider:   schemas.OpenAI,
		Data:       &AccumulatedData{AudioOutput: complete},
	}
	resp := processed.ToBifrostResponse()
	require.NotNil(t, resp.SpeechResponse)
	require.Equal(t, []byte{1, 2, 3}, resp.SpeechResponse.Audio)
	require.NotNil(t, resp.SpeechResponse.Usage, "rebuilt speech response lost the final chunk's usage")
	require.Equal(t, 42, resp.SpeechResponse.Usage.InputChars)
	require.Equal(t, 7, resp.SpeechResponse.Usage.OutputTokens)
}

// TestToBifrostResponsePreservesStreamedTranscriptionUsage pins the same for transcription:
// duration-billed pricing reads Usage.Seconds, which the accumulated BifrostLLMUsage
// summary does not carry, so dropping it made the span report cost 0.
func TestToBifrostResponsePreservesStreamedTranscriptionUsage(t *testing.T) {
	hello, world := "hello ", "world"
	seconds := 12.5
	accumulator := &Accumulator{}
	complete := accumulator.buildCompleteMessageFromTranscriptionStreamChunks([]*TranscriptionStreamChunk{
		{ChunkIndex: 0, Delta: &schemas.BifrostTranscriptionStreamResponse{Type: schemas.TranscriptionStreamResponseTypeDelta, Delta: &hello}},
		{
			ChunkIndex: 1,
			Delta:      &schemas.BifrostTranscriptionStreamResponse{Type: schemas.TranscriptionStreamResponseTypeDelta, Delta: &world},
			TokenUsage: &schemas.TranscriptionUsage{Type: "duration", Seconds: &seconds},
		},
	})
	processed := &ProcessedStreamResponse{
		StreamType: StreamTypeTranscription,
		Provider:   schemas.OpenAI,
		Data:       &AccumulatedData{TranscriptionOutput: complete},
	}
	resp := processed.ToBifrostResponse()
	require.NotNil(t, resp.TranscriptionResponse)
	require.Equal(t, "hello world", resp.TranscriptionResponse.Text)
	require.NotNil(t, resp.TranscriptionResponse.Usage, "rebuilt transcription response lost the final chunk's usage")
	require.NotNil(t, resp.TranscriptionResponse.Usage.Seconds)
	require.Equal(t, 12.5, *resp.TranscriptionResponse.Usage.Seconds)
	require.NotNil(t, resp.TranscriptionResponse.Duration)
	require.Equal(t, 12.5, *resp.TranscriptionResponse.Duration)
}

// declaredStreamTypes returns the values of the StreamType constants declared in types.go.
func declaredStreamTypes(t *testing.T) []StreamType {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), "types.go", nil, 0)
	require.NoError(t, err)
	var types []StreamType
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}
		for _, spec := range gen.Specs {
			value, ok := spec.(*ast.ValueSpec)
			if !ok || value.Type == nil {
				continue
			}
			if ident, ok := value.Type.(*ast.Ident); !ok || ident.Name != "StreamType" {
				continue
			}
			for i := range value.Names {
				lit, ok := value.Values[i].(*ast.BasicLit)
				require.True(t, ok, "StreamType constant %s is not a string literal", value.Names[i].Name)
				types = append(types, StreamType(lit.Value[1:len(lit.Value)-1]))
			}
		}
	}
	require.NotEmpty(t, types, "no StreamType constants found in types.go")
	return types
}
