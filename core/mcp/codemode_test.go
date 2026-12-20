package mcp

import "testing"

// TestIsCodeModeTool: the code mode tools (execution and its list, read and docs
// tools) are recognized by name; any other tool is not.
func TestIsCodeModeTool(t *testing.T) {
	for _, name := range []string{ToolTypeExecuteToolCode, ToolTypeListToolFiles, ToolTypeReadToolFile, ToolTypeGetToolDocs} {
		if !IsCodeModeTool(name) {
			t.Errorf("%s is a code mode tool", name)
		}
	}
	for _, name := range []string{"", "lookup", "test-client-executeToolCode", "executetoolcode"} {
		if IsCodeModeTool(name) {
			t.Errorf("%q is not a code mode tool", name)
		}
	}
}
