package bedrock

import (
	"strings"
	"testing"
)

func TestBedrockDocumentEmptyS3URIFallsThroughToContent(t *testing.T) {
	text := "the quarterly numbers"
	doc := &BedrockDocumentSource{
		Name:   "notes",
		Format: "txt",
		Source: &BedrockDocumentSourceData{
			S3Location: &BedrockS3Location{URI: ""},
			Content:    []BedrockDocumentContentBlock{{Text: &text}},
		},
	}

	block := bedrockDocumentToFileBlock(doc)
	file := block.ResponsesInputMessageContentBlockFile
	if file == nil {
		t.Fatal("expected a file block")
	}
	if file.FileURL != nil {
		t.Fatalf("expected no URL from an S3 location with no URI, got %q", *file.FileURL)
	}
	if len(file.FileContent) == 0 || !strings.Contains(string(file.FileContent), text) {
		t.Fatalf("expected the custom content, got %s", string(file.FileContent))
	}
}
