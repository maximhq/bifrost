package mcp

import (
	"os/exec"
	"syscall"
)

// applyStdioCmdLine starts process with cmdLine as its Windows command line
// instead of a command line os/exec builds from argv, which cmd.exe would
// parse by different rules (see resolveStdioExecCommand). Args is left empty,
// as os/exec asks for when CmdLine is set.
func applyStdioCmdLine(process *exec.Cmd, cmdLine string) {
	process.Args = nil
	process.SysProcAttr = &syscall.SysProcAttr{CmdLine: cmdLine}
}
