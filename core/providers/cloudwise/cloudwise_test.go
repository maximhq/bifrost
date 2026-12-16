package cloudwise_test

import (
	"os"
	"strings"
	"testing"

	"github.com/maximhq/bifrost/core/internal/llmtests"

	"github.com/maximhq/bifrost/core/schemas"
)

func TestCloudWise(t *testing.T) {
	t.Parallel()
	if strings.TrimSpace(os.Getenv("CLOUDWISE_API_KEY")) == "" {
		t.Skip("Skipping CloudWise tests because CLOUDWISE_API_KEY is not set")
	}

	client, ctx, cancel, err := llmtests.SetupTest()
	if err != nil {
		t.Fatalf("Error initializing test setup: %v", err)
	}
	defer cancel()
	defer client.Shutdown()

	testConfig := llmtests.ComprehensiveTestConfig{
		Provider:       schemas.CloudWise,
		ChatModel:      "glm-5.3",
		TextModel:      "", // CloudWise doesn't support text completion
		EmbeddingModel: "", // CloudWise doesn't serve embeddings
		Scenarios: llmtests.TestScenarios{
			TextCompletion:        false, // Not supported
			SimpleChat:            true,
			CompletionStream:      true,
			MultiTurnConversation: true,
			ToolCalls:             true,
			ToolCallsStreaming:    true,
			MultipleToolCalls:     true,
			End2EndToolCalling:    true,
			AutomaticFunctionCall: true,
			ImageURL:              false, // glm-5.3 accepts text only
			ImageBase64:           false,
			MultipleImages:        false,
			CompleteEnd2End:       true,
			Embedding:             false, // /v1/embeddings is not served
			ListModels:            true,
		},
	}

	t.Run("CloudWiseTests", func(t *testing.T) {
		llmtests.RunAllComprehensiveTests(t, client, ctx, testConfig)
	})
}
