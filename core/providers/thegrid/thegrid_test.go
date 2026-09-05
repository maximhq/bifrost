package thegrid_test

import (
	"os"
	"strings"
	"testing"

	"github.com/maximhq/bifrost/core/internal/llmtests"

	"github.com/maximhq/bifrost/core/schemas"
)

func TestTheGrid(t *testing.T) {
	t.Parallel()
	if strings.TrimSpace(os.Getenv("THEGRID_API_KEY")) == "" {
		t.Skip("Skipping The Grid tests because THEGRID_API_KEY is not set")
	}

	client, ctx, cancel, err := llmtests.SetupTest()
	if err != nil {
		t.Fatalf("Error initializing test setup: %v", err)
	}
	defer cancel()
	defer client.Shutdown()

	testConfig := llmtests.ComprehensiveTestConfig{
		Provider:       schemas.TheGrid,
		ChatModel:      "text-prime",
		TextModel:      "", // The Grid does not serve /v1/completions
		EmbeddingModel: "", // The Grid does not serve /v1/embeddings
		Scenarios: llmtests.TestScenarios{
			TextCompletion:        false, // /v1/completions returns 404
			SimpleChat:            true,
			CompletionStream:      true,
			MultiTurnConversation: true,
			ToolCalls:             true,
			ToolCallsStreaming:    true,
			MultipleToolCalls:     true,
			End2EndToolCalling:    true,
			AutomaticFunctionCall: true,
			// Image input is available on the max tier and on most lab-scoped
			// instruments, but not on text-prime, which this suite runs
			// against. Enabling these here would test the instrument rather
			// than the provider.
			ImageURL:        false,
			ImageBase64:     false,
			MultipleImages:  false,
			CompleteEnd2End: true,
			Embedding:       false, // /v1/embeddings returns 404
			ListModels:      true,
		},
	}

	t.Run("TheGridTests", func(t *testing.T) {
		llmtests.RunAllComprehensiveTests(t, client, ctx, testConfig)
	})
}
