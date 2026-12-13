package bedrock

import (
	"bytes"
	"fmt"
	"time"

	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
)

// generateBatchInputS3Key generates a unique S3 key for batch input files.
func generateBatchInputS3Key(jobName string) string {
	timestamp := time.Now().UnixNano()
	return fmt.Sprintf("%s%s-%d.jsonl", batchInputFolder, jobName, timestamp)
}

// ConvertBedrockRequestsToJSONL converts batch request items to JSONL format for Bedrock.
// Bedrock uses a specific format for batch inference requests.
func ConvertBedrockRequestsToJSONL(requests []schemas.BatchRequestItem, modelID *string) ([]byte, error) {
	// Model ID is required for Bedrock batch JSONL conversion
	if modelID == nil || *modelID == "" {
		return nil, fmt.Errorf("modelID is required for Bedrock batch JSONL conversion")
	}
	// Initialize the buffer
	var buf bytes.Buffer

	// Iterate over the requests
	for _, req := range requests {
		// Build the Bedrock batch request format. modelId belongs at the job
		// level, not inside modelInput, so the record only carries recordId and
		// the raw model invocation body.
		modelInput := map[string]interface{}{}
		bedrockReq := map[string]interface{}{
			"recordId":   req.CustomID,
			"modelInput": modelInput,
		}

		// If the request has a body, use it as the model input parameters
		if req.Body != nil {
			for k, v := range req.Body {
				if k != "model" { // model is set at the job level, not per-record
					modelInput[k] = v
				}
			}
		} else if req.Params != nil {
			for k, v := range req.Params {
				if k != "model" {
					modelInput[k] = v
				}
			}
		}

		// Marshal the request as a JSON line
		line, err := providerUtils.MarshalSorted(bedrockReq)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal batch request item %s: %w", req.CustomID, err)
		}
		buf.Write(line)
		buf.WriteByte('\n')
	}

	return buf.Bytes(), nil
}
