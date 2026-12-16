package openai

import (
	"bytes"
	"encoding/json"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/schemas"
)

// serverToolRequest is the part of a wire Responses request that decides how server tools are billed.
type serverToolRequest struct {
	PreviousResponseID *string         `json:"previous_response_id"`
	Conversation       json.RawMessage `json:"conversation"`
	Input              json.RawMessage `json:"input"`
	Tools              []struct {
		Type        string          `json:"type"`
		Model       string          `json:"model"`
		Container   json.RawMessage `json:"container"`
		Environment *struct {
			Type        string `json:"type"`
			MemoryLimit string `json:"memory_limit"`
		} `json:"environment"`
	} `json:"tools"`
}

// containerSessionsInputItem is an earlier tool call replayed in the request input.
type containerSessionsInputItem struct {
	Type        string `json:"type"`
	ContainerID string `json:"container_id"`
	Environment *struct {
		ContainerID string `json:"container_id"`
	} `json:"environment"`
}

// responsesToolContext reads reqBody's server tool context, or nil when it has neither an auto container nor the image tool.
func responsesToolContext(reqBody []byte) *schemas.ResponsesToolContext {
	if len(reqBody) == 0 {
		return nil
	}
	var req serverToolRequest
	if err := sonic.Unmarshal(reqBody, &req); err != nil {
		return nil
	}
	var c schemas.ResponsesToolContext
	hasImageTool := false
	for i := range req.Tools {
		tool := &req.Tools[i]
		switch tool.Type {
		case string(schemas.ResponsesToolTypeCodeInterpreter):
			var container struct {
				Type        string `json:"type"`
				MemoryLimit string `json:"memory_limit"`
			}
			if sonic.Unmarshal(tool.Container, &container) == nil && container.Type == "auto" {
				c.CodeTier, c.CodeAuto = container.MemoryLimit, true
			}
		case string(schemas.ResponsesToolTypeShell):
			if tool.Environment != nil && tool.Environment.Type == "container_auto" {
				c.ShellTier, c.ShellAuto = tool.Environment.MemoryLimit, true
			}
		case string(schemas.ResponsesToolTypeImageGeneration):
			if !hasImageTool {
				c.ImageGenModel, hasImageTool = tool.Model, true
			}
		}
	}
	if !c.HasContainerTools() && !hasImageTool {
		return nil
	}
	if !c.HasContainerTools() {
		return &c
	}
	c.StoredContext = (req.PreviousResponseID != nil && *req.PreviousResponseID != "") ||
		(len(req.Conversation) > 0 && !bytes.Equal(req.Conversation, []byte("null")))
	var input []containerSessionsInputItem
	if sonic.Unmarshal(req.Input, &input) == nil {
		for i := range input {
			item := &input[i]
			switch item.Type {
			case string(schemas.ResponsesMessageTypeCodeInterpreterCall):
				c.ContainersInContext = append(c.ContainersInContext, item.ContainerID)
			case string(schemas.ResponsesMessageTypeShellCall):
				c.ShellInContext = true
				if item.Environment != nil {
					c.ContainersInContext = append(c.ContainersInContext, item.Environment.ContainerID)
				}
			}
		}
	}
	return &c
}

// recordResponsesServerToolUsage records what pricing needs from the request onto the response's usage.
func recordResponsesServerToolUsage(response *schemas.BifrostResponsesResponse, reqBody []byte) {
	if response == nil {
		return
	}
	if response.Background != nil && *response.Background {
		response.ToolContext = responsesToolContext(reqBody)
	}
	if response.Usage == nil {
		return
	}
	imageTokens := response.Usage.ToolUsage != nil && response.Usage.ToolUsage.ImageGen.HasTokens()
	if !imageTokens && !schemas.HasContainerToolCall(response.Output) {
		return
	}
	toolContext := response.ToolContext
	if toolContext == nil {
		toolContext = responsesToolContext(reqBody)
	}
	schemas.RecordServerToolUsage(&response.Usage.ToolUsage, toolContext, response.Output, int64(response.CreatedAt))
}

// recordImageGenToolModel saves the image tool's model for pricing. Absent means the API's default model.
func recordImageGenToolModel(toolUsage *schemas.ToolUsage, reqBody []byte) {
	if toolUsage == nil || !toolUsage.ImageGen.HasTokens() {
		return
	}
	if c := responsesToolContext(reqBody); c != nil {
		toolUsage.ImageGenModel = c.ImageGenModel
	}
}

// recordPassthroughContainerSessions counts container sessions from a raw body or SSE event.
func recordPassthroughContainerSessions(usage *schemas.BifrostPassthroughUsage, reqBody, body []byte) {
	if usage == nil || usage.LLMUsage == nil {
		return
	}
	if !bytes.Contains(body, []byte(`"code_interpreter_call"`)) && !bytes.Contains(body, []byte(`"shell_call"`)) {
		return
	}
	var w struct {
		CreatedAt float64                    `json:"created_at"`
		Output    []schemas.ResponsesMessage `json:"output"`
		Response  *struct {
			CreatedAt float64                    `json:"created_at"`
			Output    []schemas.ResponsesMessage `json:"output"`
		} `json:"response"`
	}
	if err := sonic.Unmarshal(body, &w); err != nil {
		return
	}
	output, createdAt := w.Output, w.CreatedAt
	if w.Response != nil {
		output, createdAt = w.Response.Output, w.Response.CreatedAt
	}
	schemas.SetContainerSessions(&usage.LLMUsage.ToolUsage, countContainerSessions(reqBody, output, int64(createdAt)))
}

// countContainerSessions counts the new auto containers in output against the request in reqBody.
func countContainerSessions(reqBody []byte, output []schemas.ResponsesMessage, responseCreatedAt int64) map[string]int {
	if !schemas.HasContainerToolCall(output) {
		return nil
	}
	return schemas.CountContainerSessions(responsesToolContext(reqBody), output, responseCreatedAt)
}
