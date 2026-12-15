package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// govulncheckVersion pins the scanner, so a scanner release cannot change the
// result of a release build without a reviewed change here.
const govulncheckVersion = "v1.9.0"

const (
	// installTimeout bounds downloading and building the scanner.
	installTimeout = 10 * time.Minute
	// scanTimeout bounds one scan, so a stalled scan fails the job instead of
	// holding it until the job's own limit.
	scanTimeout = 30 * time.Minute
)

// installScanner builds the pinned govulncheck for this machine into dir and
// returns the binary's path.
func installScanner(dir string) (string, error) {
	if _, err := runBounded(installTimeout, "installing govulncheck", func(ctx context.Context) *exec.Cmd {
		cmd := exec.CommandContext(ctx, "go", "install", "golang.org/x/vuln/cmd/govulncheck@"+govulncheckVersion)
		cmd.Env = installEnv(os.Environ(), dir)
		return cmd
	}); err != nil {
		return "", fmt.Errorf("install govulncheck %s: %w", govulncheckVersion, err)
	}
	name := "govulncheck"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return filepath.Join(dir, name), nil
}

// installEnv returns env as a host build environment with GOBIN set to dir:
// the target settings a release job exports (GOOS, GOARCH, CC, CXX,
// CGO_ENABLED, GOFLAGS) are dropped, because the scanner must run here and
// go install refuses to cross-compile into GOBIN.
func installEnv(env []string, dir string) []string {
	out := make([]string, 0, len(env)+1)
	for _, entry := range env {
		name, _, _ := strings.Cut(entry, "=")
		switch strings.ToUpper(name) {
		case "GOOS", "GOARCH", "CC", "CXX", "CGO_ENABLED", "GOFLAGS", "GOBIN":
			continue
		}
		out = append(out, entry)
	}
	return append(out, "GOBIN="+dir)
}

// resolveScanner returns the absolute path of the scanner -scanner names,
// which must be an executable regular file. The path is made absolute so the
// file checked here is the one that runs, not a program of the same name on
// PATH. A bad path is an error, never a fallback to another scanner.
func resolveScanner(path string) (string, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("scanner %s: %w", path, err)
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("scanner %s: %w", path, err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return "", fmt.Errorf("scanner %s is not an executable file", path)
	}
	return path, nil
}

// scannerCommand builds the govulncheck run for one target over packages, in
// module mode with the target's tags and architecture, against the database
// the fork check reads. GOOS, CGO_ENABLED and
// CC stay as env sets them.
func scannerCommand(ctx context.Context, binary string, tgt target, packages []string, env []string) *exec.Cmd {
	args := []string{"-format", "json", "-db", databaseBase()}
	if tgt.tags != "" {
		args = append(args, "-tags", tgt.tags)
	}
	cmd := exec.CommandContext(ctx, binary, append(args, packages...)...)
	cmd.Env = targetEnv(env, tgt)
	return cmd
}

// liveScanner returns a scanner that runs binary over packages in the current
// directory. With -format json govulncheck exits zero whatever it finds, so a
// non-zero exit means the scan did not finish and is an error.
func liveScanner(binary string, packages []string) scanner {
	return func(tgt target) ([]byte, error) {
		out, err := runBounded(scanTimeout, "govulncheck for "+targetLabel(tgt), func(ctx context.Context) *exec.Cmd {
			return scannerCommand(ctx, binary, tgt, packages, os.Environ())
		})
		if err != nil {
			return nil, fmt.Errorf("run govulncheck: %w", err)
		}
		return out, nil
	}
}
