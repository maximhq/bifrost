//go:build !windows

package mcp

import "os/exec"

// applyStdioCmdLine is unreachable off Windows, where no stdio command is
// started through cmd.exe and resolveStdioExecCommand returns no command
// line. It exists so the caller compiles on every platform.
func applyStdioCmdLine(_ *exec.Cmd, _ string) {}
