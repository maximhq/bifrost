// Command vulngate fails a release when the shipped Go code can reach a
// function with a known vulnerability. An advisory is accepted only by a
// dated entry with a reason in the allow file.
//
// Usage, from the module to scan:
//
//	vulngate -allow <file> [-tags t] [-goarch a,b] [-scanner path] [-json report] [packages]
//
// Packages default to ./... . GOOS, CGO_ENABLED and CC come from the
// environment. -scanner names an installed govulncheck; without it the
// pinned version is installed for this machine. A scan counts only when its root packages are exactly the
// packages go list resolves for the same patterns and settings.
package main

import (
	"bytes"
	"cmp"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"sort"
	"strings"
	"time"
)

// target is one build configuration to scan. GOOS comes from the environment.
type target struct {
	arch string
	tags string
}

// options are the gate's settings from the command line.
type options struct {
	reportFile  string
	allowFile   string
	arches      []string
	tags        string
	packages    []string
	scannerPath string
	checkForks  bool
	forks       func() ([]reachable, error) // upstream advisories of forked dependencies, gated with the scans
}

// scanner produces a govulncheck JSON report for one target.
type scanner func(target) ([]byte, error)

// lister returns the packages a scan of one target must report as its roots.
type lister func(target) ([]string, error)

// main runs the gate and exits non-zero when it fails.
func main() {
	if err := execute(os.Args[1:], time.Now); err != nil {
		fmt.Fprintln(os.Stderr, "vulngate:", err)
		os.Exit(1)
	}
}

// execute parses the command line, builds the scanner and the package lister
// for the current directory, and runs the gate.
func execute(args []string, now func() time.Time) error {
	opts, err := parseArgs(args)
	if err != nil {
		return err
	}
	scan, cleanup, err := newScanner(opts)
	if err != nil {
		return err
	}
	defer cleanup()
	if opts.checkForks {
		opts.forks = liveForkCheck()
	}
	return run(opts, scan, liveLister(opts.packages), now)
}

// parseArgs reads the flags and the positional package patterns; -allow is
// required so the policy is always named explicitly.
func parseArgs(args []string) (options, error) {
	flags := flag.NewFlagSet("vulngate", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	report := flags.String("json", "", "check this saved govulncheck -format json report instead of running the scanner; go list still resolves the packages and the fork check still runs")
	allowFile := flags.String("allow", "", "file listing accepted advisories (required)")
	arches := flags.String("goarch", "", "comma-separated GOARCH values to scan, one scan each (default: the environment's)")
	tags := flags.String("tags", "", "comma-separated build tags the release is built with")
	checkForks := flags.Bool("forks", true, "check forked dependencies against upstream advisories (one run per module graph is enough)")
	scannerPath := flags.String("scanner", "", "installed govulncheck to run (default: install the pinned version)")
	if err := flags.Parse(args); err != nil {
		return options{}, err
	}
	if *allowFile == "" {
		return options{}, errors.New("-allow is required: name the allow file of the product being released")
	}
	opts := options{reportFile: *report, allowFile: *allowFile, tags: *tags, packages: flags.Args(), scannerPath: *scannerPath, checkForks: *checkForks}
	for _, pattern := range opts.packages {
		if strings.HasPrefix(pattern, "-") {
			return options{}, fmt.Errorf("%s: flags must come before the packages", pattern)
		}
	}
	if len(opts.packages) == 0 {
		opts.packages = []string{"./..."}
	}
	for _, arch := range strings.Split(*arches, ",") {
		if arch = strings.TrimSpace(arch); arch != "" {
			opts.arches = append(opts.arches, arch)
		}
	}
	if opts.reportFile != "" && len(opts.arches) > 1 {
		return options{}, errors.New("a saved report is one scan: give at most one -goarch with -json")
	}
	return opts, nil
}

// newScanner returns a scanner that reads the saved report, or one that runs
// govulncheck: the binary -scanner names, else the pinned version installed
// for this run into a temporary directory. The returned cleanup removes that
// directory; the caller runs it when the run ends.
func newScanner(opts options) (scanner, func(), error) {
	if opts.reportFile != "" {
		return func(target) ([]byte, error) { return os.ReadFile(opts.reportFile) }, func() {}, nil
	}
	if opts.scannerPath != "" {
		binary, err := resolveScanner(opts.scannerPath)
		if err != nil {
			return nil, nil, err
		}
		return liveScanner(binary, opts.packages), func() {}, nil
	}
	dir, err := os.MkdirTemp("", "vulngate-")
	if err != nil {
		return nil, nil, err
	}
	cleanup := func() { os.RemoveAll(dir) }
	binary, err := installScanner(dir)
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	return liveScanner(binary, opts.packages), cleanup, nil
}

// run lists and scans every target, one per architecture, merges what is
// reachable and applies the allow file. now is read once, after the scans, so
// an allowance that expires during a scan is not accepted.
func run(opts options, scan scanner, list lister, now func() time.Time) error {
	targets := []target{{tags: opts.tags}}
	if len(opts.arches) > 0 {
		targets = targets[:0]
		for _, arch := range opts.arches {
			targets = append(targets, target{arch: arch, tags: opts.tags})
		}
	}
	var found []reachable
	for _, tgt := range targets {
		roots, err := list(tgt)
		if err != nil {
			return fmt.Errorf("%s: list %s: %w", targetLabel(tgt), strings.Join(opts.packages, " "), err)
		}
		data, err := scan(tgt)
		if err != nil {
			return fmt.Errorf("%s: %w", targetLabel(tgt), err)
		}
		items, err := parseReport(bytes.NewReader(data), roots)
		if err != nil {
			return fmt.Errorf("%s: %w", targetLabel(tgt), err)
		}
		fmt.Printf("vulngate: scanned %s (%d root packages): %d reachable advisories\n", targetLabel(tgt), len(roots), len(items))
		found = append(found, items...)
	}
	if opts.forks != nil {
		forked, err := opts.forks()
		if err != nil {
			return fmt.Errorf("check forked dependencies: %w", err)
		}
		found = append(found, forked...)
	}
	return decide(opts, found, now)
}

// decide applies the allow file to the advisories found, each counted once,
// and returns an error counting those that block the release.
func decide(opts options, found []reachable, now func() time.Time) error {
	sort.SliceStable(found, func(i, j int) bool { return found[i].ID < found[j].ID })
	found = slices.CompactFunc(found, func(a, b reachable) bool { return a.ID == b.ID })
	allowed, err := loadAllowFile(opts.allowFile)
	if err != nil {
		return err
	}
	blocking, notes := gate(found, allowed, now())
	for _, note := range notes {
		fmt.Println(note)
	}
	if len(blocking) == 0 {
		fmt.Printf("vulngate: no blocking vulnerabilities (%d accepted)\n", len(found))
		return nil
	}
	for _, item := range blocking {
		fmt.Printf("BLOCKING %s: %s %s, fixed in %s, reached through %s\n", item.ID, item.Module, item.Version, fixedText(item.Fixed), strings.Join(item.Symbols, ", "))
	}
	return fmt.Errorf("%d reachable vulnerabilities block this release; update the dependency or add a dated entry to %s", len(blocking), opts.allowFile)
}

// targetLabel names a target for output.
func targetLabel(tgt target) string {
	return fmt.Sprintf("GOOS=%s GOARCH=%s tags=%q", os.Getenv("GOOS"), cmp.Or(tgt.arch, os.Getenv("GOARCH")), tgt.tags)
}

// fixedText renders a missing fixed version as plain words.
func fixedText(version string) string {
	if version == "" {
		return "no released version"
	}
	return version
}
