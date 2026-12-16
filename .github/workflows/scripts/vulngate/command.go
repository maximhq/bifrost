package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

// listTimeout bounds one go list run, which may download the module graph.
const listTimeout = 10 * time.Minute

// runBounded runs the command build returns, stops it after timeout and
// returns its standard output; step names the work in a timeout error.
func runBounded(timeout time.Duration, step string, build func(context.Context) *exec.Cmd) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := build(ctx)
	cmd.Stderr = os.Stderr
	// A grandchild holding the pipe must not keep Output blocked.
	cmd.WaitDelay = 5 * time.Second
	out, err := cmd.Output()
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return nil, fmt.Errorf("%s timed out after %s", step, timeout)
	}
	return out, err
}

// targetEnv returns env with GOWORK=off, as the release build resolves
// modules, and the target's GOARCH last so it overrides the environment's.
func targetEnv(env []string, tgt target) []string {
	out := append(append(make([]string, 0, len(env)+2), env...), "GOWORK=off")
	if tgt.arch != "" {
		out = append(out, "GOARCH="+tgt.arch)
	}
	return out
}

// listCommand builds the go list run for one target's packages.
func listCommand(ctx context.Context, tgt target, packages []string, env []string) *exec.Cmd {
	args := []string{"list"}
	if tgt.tags != "" {
		args = append(args, "-tags", tgt.tags)
	}
	cmd := exec.CommandContext(ctx, "go", append(args, packages...)...)
	cmd.Env = targetEnv(env, tgt)
	return cmd
}

// parseList reads go list output; output naming no package is an error.
func parseList(out []byte) ([]string, error) {
	var packages []string
	for _, line := range strings.Split(string(out), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			packages = append(packages, line)
		}
	}
	if len(packages) == 0 {
		return nil, errors.New("go list matched no package")
	}
	return packages, nil
}

// liveLister returns a lister that runs go list for the patterns in the
// current directory.
func liveLister(packages []string) lister {
	return func(tgt target) ([]string, error) {
		out, err := runBounded(listTimeout, "go list for "+targetLabel(tgt), func(ctx context.Context) *exec.Cmd {
			return listCommand(ctx, tgt, packages, os.Environ())
		})
		if err != nil {
			return nil, err
		}
		return parseList(out)
	}
}
