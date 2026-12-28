package huggingface_test

import (
	"maps"
	"os"
	"reflect"
	"testing"

	"github.com/maximhq/bifrost/core/internal/llmtests"
	"github.com/maximhq/bifrost/core/providers/huggingface"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHuggingface(t *testing.T) {
	t.Parallel()
	if os.Getenv("HUGGING_FACE_API_KEY") == "" {
		t.Skip("Skipping HuggingFace tests because HUGGING_FACE_API_KEY is not set")
	}

	client, ctx, cancel, err := llmtests.SetupTest()
	if err != nil {
		t.Fatalf("Error initializing test setup: %v", err)
	}
	defer cancel()
	defer client.Shutdown()

	testConfig := llmtests.ComprehensiveTestConfig{
		Provider:             schemas.HuggingFace,
		ChatModel:            "novita/meta-llama/Llama-3.3-70B-Instruct",
		VisionModel:          "novita/meta-llama/Llama-4-Scout-17B-16E-Instruct",
		EmbeddingModel:       "sambanova/intfloat/e5-mistral-7b-instruct",
		TranscriptionModel:   "fal-ai/openai/whisper-large-v3",
		SpeechSynthesisModel: "fal-ai/hexgrad/Kokoro-82M",
		SpeechSynthesisFallbacks: []schemas.Fallback{
			{Provider: schemas.HuggingFace, Model: "fal-ai/ResembleAI/chatterbox"},
		},
		ReasoningModel:       "groq/openai/gpt-oss-120b",
		ImageGenerationModel: "fal-ai/fal-ai/flux/dev",
		ImageEditModel:       "fal-ai/fal-ai/flux-2/edit",
		Scenarios: llmtests.TestScenarios{
			TextCompletion:        false,
			TextCompletionStream:  false,
			SimpleChat:            true,
			CompletionStream:      true,
			MultiTurnConversation: true,
			ToolCalls:             true,
			ToolCallsStreaming:    true,
			MultipleToolCalls:     false,
			End2EndToolCalling:    true,
			AutomaticFunctionCall: true,
			ImageURL:              true,
			ImageBase64:           true,
			MultipleImages:        true,
			CompleteEnd2End:       true,
			Embedding:             false,
			Transcription:         false,
			TranscriptionStream:   false,
			SpeechSynthesis:       false,
			SpeechSynthesisStream: false,
			Reasoning:             true,
			ListModels:            true,
			BatchCreate:           false,
			BatchList:             false,
			BatchRetrieve:         false,
			BatchCancel:           false,
			BatchResults:          false,
			FileUpload:            false,
			FileList:              false,
			FileRetrieve:          false,
			FileDelete:            false,
			FileContent:           false,
			FileBatchInput:        false,
			ImageGeneration:       false,
			ImageGenerationStream: false,
			ImageEdit:             false,
			ImageEditStream:       false,
		},
	}

	t.Run("HuggingFaceTests", func(t *testing.T) {
		llmtests.RunAllComprehensiveTests(t, client, ctx, testConfig)
	})
}

func TestUnmarshalHuggingFaceEmbeddingResponsePreservesPrecision(t *testing.T) {
	const want = 0.12345678901234568

	resp, err := huggingface.UnmarshalHuggingFaceEmbeddingResponse([]byte(`[[0.12345678901234568]]`), "test-model")
	if err != nil {
		t.Fatalf("UnmarshalHuggingFaceEmbeddingResponse failed: %v", err)
	}

	if resp == nil || len(resp.Data) != 1 {
		t.Fatalf("expected single embedding response, got %#v", resp)
	}
	if len(resp.Data[0].Embedding.EmbeddingArray) != 1 {
		t.Fatalf("expected single embedding value, got %#v", resp.Data[0].Embedding.EmbeddingArray)
	}

	got := resp.Data[0].Embedding.EmbeddingArray[0]
	if got != want {
		t.Fatalf("expected %0.18f, got %0.18f", want, got)
	}

	if got == float64(float32(want)) {
		t.Fatalf("expected preserved precision, got float32-rounded value %0.18f", got)
	}
}

func TestUnmarshalHuggingFaceEmbeddingResponse1DPreservesPrecision(t *testing.T) {
	const want = 0.12345678901234568

	resp, err := huggingface.UnmarshalHuggingFaceEmbeddingResponse([]byte(`[0.12345678901234568]`), "test-model")
	if err != nil {
		t.Fatalf("UnmarshalHuggingFaceEmbeddingResponse failed: %v", err)
	}

	if resp == nil || len(resp.Data) != 1 {
		t.Fatalf("expected single embedding response, got %#v", resp)
	}
	if len(resp.Data[0].Embedding.EmbeddingArray) != 1 {
		t.Fatalf("expected single embedding value, got %#v", resp.Data[0].Embedding.EmbeddingArray)
	}

	got := resp.Data[0].Embedding.EmbeddingArray[0]
	if got != want {
		t.Fatalf("expected %0.18f, got %0.18f", want, got)
	}

	if got == float64(float32(want)) {
		t.Fatalf("expected preserved precision, got float32-rounded value %0.18f", got)
	}
}

func TestToHuggingFaceEmbeddingRequest_DoesNotMutateCallerExtraParams(t *testing.T) {
	newExtra := func() map[string]interface{} {
		return map[string]interface{}{"normalize": true, "prompt_name": "query", "custom": "kept"}
	}
	text := "hello"
	req := &schemas.BifrostEmbeddingRequest{
		Model: "hf-inference/sentence-transformers/all-MiniLM-L6-v2",
		Input: []schemas.EmbeddingInputItem{
			{Content: schemas.EmbeddingContent{{Type: schemas.EmbeddingContentPartTypeText, Text: &text}}},
		},
		Params: &schemas.EmbeddingParameters{ExtraParams: newExtra()},
	}

	out, err := huggingface.ToHuggingFaceEmbeddingRequest(req)

	require.NoError(t, err)
	assert.True(t, reflect.DeepEqual(newExtra(), req.Params.ExtraParams), "caller's ExtraParams was modified: %v", req.Params.ExtraParams)
	require.NotNil(t, out.Normalize)
	assert.True(t, *out.Normalize)
	require.NotNil(t, out.PromptName)
	assert.Equal(t, "query", *out.PromptName)
	assert.Equal(t, "kept", out.ExtraParams["custom"])
}

func TestToHuggingFaceSpeechRequest_DoesNotMutateCallerExtraParams(t *testing.T) {
	newExtra := func() map[string]interface{} {
		return map[string]interface{}{"do_sample": true, "max_new_tokens": 64, "custom": "kept"}
	}
	req := &schemas.BifrostSpeechRequest{
		Model:  "hf-inference/facebook/mms-tts-eng",
		Input:  &schemas.SpeechInput{Input: "hello"},
		Params: &schemas.SpeechParameters{ExtraParams: newExtra()},
	}

	out, err := huggingface.ToHuggingFaceSpeechRequest(req)

	require.NoError(t, err)
	assert.True(t, reflect.DeepEqual(newExtra(), req.Params.ExtraParams), "caller's ExtraParams was modified: %v", req.Params.ExtraParams)
	require.NotNil(t, out.Parameters.GenerationParameters)
	require.NotNil(t, out.Parameters.GenerationParameters.DoSample)
	assert.True(t, *out.Parameters.GenerationParameters.DoSample)
	assert.Equal(t, "kept", out.ExtraParams["custom"])
}

func TestToHuggingFaceSpeechRequest_WithoutParamsDoesNotPanic(t *testing.T) {
	req := &schemas.BifrostSpeechRequest{
		Model: "hf-inference/facebook/mms-tts-eng",
		Input: &schemas.SpeechInput{Input: "hello"},
	}

	out, err := huggingface.ToHuggingFaceSpeechRequest(req)

	require.NoError(t, err)
	assert.Nil(t, out.ExtraParams)
}

func TestToHuggingFaceImageGenerationRequest_HFInferenceDoesNotMutateCallerExtraParams(t *testing.T) {
	newExtra := func() map[string]interface{} {
		return map[string]interface{}{"custom": "kept"}
	}
	req := &schemas.BifrostImageGenerationRequest{
		Model:  "hf-inference/black-forest-labs/FLUX.1-dev",
		Input:  &schemas.ImageGenerationInput{Prompt: "a cat"},
		Params: &schemas.ImageGenerationParameters{ExtraParams: newExtra()},
	}

	out, err := huggingface.ToHuggingFaceImageGenerationRequest(req)

	require.NoError(t, err)
	require.NotNil(t, out)
	assert.True(t, reflect.DeepEqual(newExtra(), req.Params.ExtraParams))
}

func TestHuggingFaceFalAIImageRequests_PreserveExtraParams(t *testing.T) {
	t.Run("generation", func(t *testing.T) {
		extra := map[string]any{"guidance_scale": 4.5, "acceleration": "fast", "custom": "kept"}
		req := &schemas.BifrostImageGenerationRequest{
			Model:  "fal-ai/fal-ai/flux/dev",
			Input:  &schemas.ImageGenerationInput{Prompt: "a cat"},
			Params: &schemas.ImageGenerationParameters{ExtraParams: maps.Clone(extra)},
		}
		for i := 0; i < 2; i++ {
			out, err := huggingface.ToHuggingFaceImageGenerationRequest(req)
			require.NoError(t, err)
			fal, ok := out.(*huggingface.HuggingFaceFalAIImageGenerationRequest)
			require.True(t, ok)
			require.Equal(t, schemas.Ptr(4.5), fal.GuidanceScale)
			require.Equal(t, schemas.Ptr("fast"), fal.Acceleration)
			require.Equal(t, map[string]any{"custom": "kept"}, fal.ExtraParams)

			stream, err := huggingface.ToHuggingFaceImageStreamRequest(req)
			require.NoError(t, err)
			require.Equal(t, schemas.Ptr(4.5), stream.GuidanceScale)
			require.Equal(t, schemas.Ptr("fast"), stream.Acceleration)
			require.Equal(t, map[string]any{"custom": "kept"}, stream.ExtraParams)
		}
		require.Equal(t, extra, req.Params.ExtraParams)
	})

	t.Run("edit", func(t *testing.T) {
		extra := map[string]any{"guidance_scale": 4.5, "use_image_urls": true, "custom": "kept"}
		req := &schemas.BifrostImageEditRequest{
			Model:  "fal-ai/fal-ai/flux/dev/image-to-image",
			Input:  &schemas.ImageEditInput{Prompt: "a cat", Images: []schemas.ImageInput{{Image: []byte("image")}}},
			Params: &schemas.ImageEditParameters{ExtraParams: maps.Clone(extra)},
		}
		for i := 0; i < 2; i++ {
			out, err := huggingface.ToHuggingFaceImageEditRequest(req)
			require.NoError(t, err)
			require.Equal(t, schemas.Ptr(4.5), out.GuidanceScale)
			require.Len(t, out.ImageURLs, 1)
			require.Nil(t, out.ImageURL)
			require.Equal(t, map[string]any{"custom": "kept"}, out.ExtraParams)
		}
		require.Equal(t, extra, req.Params.ExtraParams)
	})
}

func TestToHuggingFaceTranscriptionRequest_DoesNotMutateCallerExtraParams(t *testing.T) {
	newExtra := func() map[string]interface{} {
		return map[string]interface{}{
			"do_sample":         true,
			"num_beams":         4,
			"return_timestamps": true,
			"custom":            "kept",
		}
	}
	req := &schemas.BifrostTranscriptionRequest{
		Model:  "hf-inference/openai/whisper-large-v3",
		Input:  &schemas.TranscriptionInput{File: []byte("audio-bytes")},
		Params: &schemas.TranscriptionParameters{ExtraParams: newExtra()},
	}

	out, err := huggingface.ToHuggingFaceTranscriptionRequest(req)

	require.NoError(t, err)
	assert.True(t, reflect.DeepEqual(newExtra(), req.Params.ExtraParams), "caller's ExtraParams was modified: %v", req.Params.ExtraParams)
	require.NotNil(t, out.Parameters)
	require.NotNil(t, out.Parameters.GenerationParameters)
	require.NotNil(t, out.Parameters.GenerationParameters.DoSample)
	assert.True(t, *out.Parameters.GenerationParameters.DoSample)
	require.NotNil(t, out.Parameters.GenerationParameters.NumBeams)
	assert.Equal(t, 4, *out.Parameters.GenerationParameters.NumBeams)
	require.NotNil(t, out.Parameters.ReturnTimestamps)
	assert.True(t, *out.Parameters.ReturnTimestamps)
	assert.Equal(t, map[string]interface{}{"custom": "kept"}, out.ExtraParams)
}
