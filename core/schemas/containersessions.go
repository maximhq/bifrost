package schemas

import (
	"strconv"
	"strings"
)

// ResponsesToolContext is what a Responses request decides about server tools billed outside its tokens.
type ResponsesToolContext struct {
	CodeAuto            bool     `json:"code_auto,omitempty"`             // code interpreter starts its own container
	CodeTier            string   `json:"code_tier,omitempty"`             // that container's memory limit
	ShellAuto           bool     `json:"shell_auto,omitempty"`            // shell starts its own container
	ShellTier           string   `json:"shell_tier,omitempty"`            // that container's memory limit
	StoredContext       bool     `json:"stored_context,omitempty"`        // previous_response_id or conversation set
	ContainersInContext []string `json:"containers_in_context,omitempty"` // container ids already in input
	ShellInContext      bool     `json:"shell_in_context,omitempty"`      // input already has a shell call
	ImageGenModel       string   `json:"image_gen_model,omitempty"`       // image tool's model, empty for the default
}

// HasContainerTools reports whether c starts any containers itself.
func (c *ResponsesToolContext) HasContainerTools() bool {
	return c != nil && (c.CodeAuto || c.ShellAuto)
}

// CountContainerSessions returns the new auto containers in output by memory tier. Only tool calls count,
// since unused containers are free. Explicit containers were billed at create. A request we cannot read
// (nil c) is treated as reuse, and context stored upstream counts only containers started during this
// response: under-billing beats billing a session twice.
func CountContainerSessions(c *ResponsesToolContext, output []ResponsesMessage, responseCreatedAt int64) map[string]int {
	if !c.HasContainerTools() || !HasContainerToolCall(output) {
		return nil
	}
	seen := make(map[string]struct{}, len(c.ContainersInContext))
	for _, id := range c.ContainersInContext {
		seen[id] = struct{}{}
	}

	var sessions map[string]int
	add := func(id, tier string) {
		if _, ok := seen[id]; ok {
			return
		}
		if c.StoredContext && !containerStartedDuring(id, responseCreatedAt) {
			return
		}
		seen[id] = struct{}{}
		if tier == "" {
			tier = ContainerTierDefault
		}
		if sessions == nil {
			sessions = make(map[string]int, 1)
		}
		sessions[tier]++
	}
	for i := range output {
		msg := &output[i]
		if msg.Type == nil || msg.ResponsesToolMessage == nil {
			continue
		}
		switch *msg.Type {
		case ResponsesMessageTypeCodeInterpreterCall:
			if call := msg.ResponsesToolMessage.ResponsesCodeInterpreterToolCall; c.CodeAuto && call != nil && call.ContainerID != "" {
				add(call.ContainerID, c.CodeTier)
			}
		case ResponsesMessageTypeShellCall:
			if !c.ShellAuto {
				continue
			}
			call := msg.ResponsesToolMessage.ResponsesShellCall
			if call != nil && call.Environment != nil && call.Environment.ContainerID != nil && *call.Environment.ContainerID != "" {
				add(*call.Environment.ContainerID, c.ShellTier)
			} else if !c.ShellInContext {
				// The shell guide's example shows no container id; every such call shares one session.
				add("", c.ShellTier)
			}
		}
	}
	return sessions
}

// RecordServerToolUsage records the container sessions output started and the image tool's model on *t.
func RecordServerToolUsage(t **ToolUsage, c *ResponsesToolContext, output []ResponsesMessage, responseCreatedAt int64) {
	SetContainerSessions(t, CountContainerSessions(c, output, responseCreatedAt))
	if c != nil && *t != nil && (*t).ImageGen.HasTokens() {
		(*t).ImageGenModel = c.ImageGenModel
	}
}

// ContainerToolCalls returns the code interpreter and shell calls in output, or nil.
func ContainerToolCalls(output []ResponsesMessage) []ResponsesMessage {
	var calls []ResponsesMessage
	for i := range output {
		if isContainerToolCall(&output[i]) {
			calls = append(calls, output[i])
		}
	}
	return calls
}

// HasContainerToolCall keeps request parsing off responses that used no container tool.
func HasContainerToolCall(output []ResponsesMessage) bool {
	for i := range output {
		if isContainerToolCall(&output[i]) {
			return true
		}
	}
	return false
}

func isContainerToolCall(msg *ResponsesMessage) bool {
	return msg.Type != nil && (*msg.Type == ResponsesMessageTypeCodeInterpreterCall || *msg.Type == ResponsesMessageTypeShellCall)
}

// maxContainerStartDelaySeconds bounds a container's start after its response's, so an id format change bills nothing.
const maxContainerStartDelaySeconds = 24 * 60 * 60

// containerStartedDuring reads the creation time OpenAI encodes as the first 8 hex digits of a container id.
func containerStartedDuring(id string, responseCreatedAt int64) bool {
	hex, ok := strings.CutPrefix(id, "cntr_")
	if !ok || len(hex) < 8 || responseCreatedAt <= 0 {
		return false
	}
	startedAt, err := strconv.ParseInt(hex[:8], 16, 64)
	return err == nil && startedAt >= responseCreatedAt && startedAt-responseCreatedAt <= maxContainerStartDelaySeconds
}
