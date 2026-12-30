// Command vulngate is the release gate for known vulnerabilities in the
// gateway's dependencies and Go standard library.
//
// It runs govulncheck on the module in the current directory for the current
// GOOS and GOARCH and fails when the scanned packages can reach a vulnerable
// function. It also fails
// when a dependency that go.mod replaces with a fork has an upstream advisory
// for the version the fork is based on, which the scanner cannot see (see
// forks.go), and when a dependency the scanned packages link has an advisory
// published on its own repository that the Go vulnerability database does not
// carry (see upstream.go). An advisory can
// be accepted for a limited time by listing it in the allow file with an expiry
// date and a reason, so a release is never blocked by an advisory that has no
// fix yet, and an accepted advisory cannot be forgotten.
//
// Usage, from the directory of the module to scan:
//
//	vulngate -allow vulnallow.txt -tags sqlite_static ./bifrost-http
//	vulngate -platform linux/amd64,linux/arm64,windows/amd64 ./bifrost-http
//	vulngate -goarch amd64,arm64 -scanner /path/to/govulncheck ./bifrost-http
//	vulngate -json report.json   (check a saved govulncheck report)
//
// Positional arguments are the package patterns to scan; the default is every
// package of the module (./...). -scanner runs an already installed
// govulncheck instead of installing the pinned version.
//
// -workspace scans with the Go workspace of the environment. Use it before a
// release has published the repository's own modules, when the module does
// not build on its own yet. The workspace must hold only modules the scanned
// packages link: any other module's requirements could raise a dependency
// above the version the release builds, so the run refuses such a workspace.
//
// The scan must describe what is shipped: name the packages the release
// builds, pass every platform it packages with -platform (or, for one
// operating system, every architecture with -goarch), the release build tags
// with -tags, and set CGO_ENABLED and CC in the environment as the release
// build does. A platform other than this machine's is scanned with cgo off,
// because a cgo scan needs a C compiler for the target. Such a scan does not
// load the files that need cgo. The ones every platform shares are loaded by
// the scan of this machine's platform, which keeps cgo on. A file that needs
// cgo and exists only for another platform is not scanned for reachable
// code; its module is still judged by the fork and linked-module checks,
// except for advisories the Go vulnerability database carries, which are
// left to the scans. A clean result counts only when the packages the
// scanner reports as its roots are exactly the packages `go list` loads for
// the same patterns and settings, so a scan of the wrong code cannot pass.
//
// The upstream advisory check reads the GitHub API. Set GITHUB_TOKEN so it is
// not held to the anonymous request limit.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

// govulncheckVersion pins the scanner, so a scanner release cannot change the
// result of a release build without a reviewed change here.
const govulncheckVersion = "v1.11.0"

// defaultAllowFile is the accepted-advisory list, relative to the module scanned.
const defaultAllowFile = "vulnallow.txt"

// frame is one step of a govulncheck call trace.
type frame struct {
	Module   string `json:"module"`
	Version  string `json:"version"`
	Package  string `json:"package"`
	Function string `json:"function"`
}

// finding is one govulncheck result. govulncheck reports an advisory at module,
// package and function level; only a finding whose first frame names a function
// means the scanned code can actually reach the vulnerable code.
type finding struct {
	OSV          string  `json:"osv"`
	FixedVersion string  `json:"fixed_version"`
	Trace        []frame `json:"trace"`
}

// message is one object of govulncheck's JSON output stream. Objects of other
// kinds (progress, osv) decode with every field nil and are skipped.
type message struct {
	Config  *scanConfig `json:"config"`
	SBOM    *scanSBOM   `json:"SBOM"`
	Finding *finding    `json:"finding"`
}

// scanSBOM is the record govulncheck writes about the code it loaded. Roots
// are the import paths of the packages the scan started from.
type scanSBOM struct {
	Roots []string `json:"roots"`
}

// scanConfig is the record govulncheck writes first, describing the scan.
type scanConfig struct {
	// ScanLevel is "symbol", "package" or "module". Empty means the default,
	// which is symbol.
	ScanLevel string `json:"scan_level"`
}

// target is one build configuration to scan.
type target struct {
	// os is the GOOS to load packages for; empty means the environment's.
	os string
	// arch is the GOARCH to load packages for; empty means the host's.
	arch string
	// tags are the build tags the release is built with, comma separated.
	tags string
	// packages are the package patterns to scan; empty means ./...
	packages []string
	// workspace keeps the Go workspace of the environment in use.
	workspace bool
}

// options are the gate's settings from the command line.
type options struct {
	reportFile string
	allowFile  string
	arches     []string
	// platforms are the os/arch pairs to scan, one scan each.
	platforms []string
	tags      string
	// packages are the package patterns to scan, from the positional
	// arguments.
	packages []string
	// workspace scans with the Go workspace of the environment instead of
	// the module on its own.
	workspace bool
	// scannerPath is an installed govulncheck to run; empty installs the
	// pinned version.
	scannerPath string
	// forks, when set, returns the upstream advisories that apply to the
	// module's forked dependencies (see forks.go). They are gated together
	// with what the scans found.
	forks func() ([]reachable, error)
	// upstream, when set, returns the advisories published on the
	// repositories of the modules the targets link that the Go vulnerability
	// database does not carry (see upstream.go). They are gated together
	// with what the scans found.
	upstream func([]target) ([]reachable, error)
	// members, when set, fails when the workspace holds a module the scanned
	// packages do not link (see liveWorkspaceCheck).
	members func([]target) error
	// snapshot, when set, reads the advisory index the upstream check
	// excludes by. It runs before the first scan (see liveUpstreamCheck).
	snapshot func() error
	// roots, when set, returns the import paths of the packages a target's
	// patterns load. Each scan's reported roots must be exactly that set.
	roots func(target) ([]string, error)
}

// scanner produces a govulncheck JSON report for one target.
type scanner func(target) ([]byte, error)

// reachable is one advisory the scanned code can reach.
type reachable struct {
	ID      string
	Module  string
	Version string
	Fixed   string
	Symbols []string
}

// allowance is one accepted advisory from the allow file.
type allowance struct {
	Expires time.Time
	Reason  string
}

// main runs the gate and exits non-zero when it fails.
func main() {
	opts, err := parseArgs(os.Args[1:])
	if errors.Is(err, flag.ErrHelp) {
		return
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "vulngate:", err)
		os.Exit(2)
	}
	opts, scan := configure(opts)
	if err := run(opts, scan, time.Now); err != nil {
		fmt.Fprintln(os.Stderr, "vulngate:", err)
		os.Exit(1)
	}
}

// configure returns opts with the checks a run makes, and the scanner it uses.
func configure(opts options) (options, scanner) {
	scan := liveScanner(opts.scannerPath, installScanner)
	opts.forks = liveForkCheck(opts.workspace)
	opts.roots = liveRoots
	opts.snapshot, opts.upstream = liveUpstreamCheck()
	if opts.workspace {
		opts.members = liveWorkspaceCheck()
	}
	if opts.reportFile != "" {
		scan = func(target) ([]byte, error) { return os.ReadFile(opts.reportFile) }
		opts.arches = nil
		// A saved report may come from another checkout; parseReport still
		// requires it to name its roots.
		opts.roots = nil
		// The fork and upstream checks read the modules of this checkout,
		// which a saved report need not describe.
		opts.forks = nil
		opts.members = nil
		opts.snapshot = nil
		opts.upstream = nil
		opts.platforms = nil
	}
	return opts, scan
}

// hostPlatform is the os/arch pair this process runs on.
var hostPlatform = runtime.GOOS + "/" + runtime.GOARCH

// parseArgs reads the command line: flags, then the package patterns to scan.
// No pattern means every package of the module. A flag after the patterns
// and patterns named with a saved report are refused.
func parseArgs(args []string) (options, error) {
	flags := flag.NewFlagSet("vulngate", flag.ContinueOnError)
	report := flags.String("json", "", "check this saved govulncheck -format json report instead of running the scanner")
	allowFile := flags.String("allow", defaultAllowFile, "file listing accepted advisories")
	arches := flags.String("goarch", "", "comma-separated GOARCH values to scan, one scan each (default: this machine's)")
	platforms := flags.String("platform", "", "comma-separated os/arch pairs to scan, one scan each, such as linux/amd64,windows/amd64; a pair other than this machine's is scanned with cgo off")
	tags := flags.String("tags", "", "comma-separated build tags the release is built with")
	workspace := flags.Bool("workspace", false, "scan with the Go workspace of the environment, for code whose own modules are not released yet (default: the module on its own, as a release builds it)")
	scannerPath := flags.String("scanner", "", "run this installed govulncheck instead of installing "+govulncheckVersion)
	if err := flags.Parse(args); err != nil {
		return options{}, err
	}
	opts := options{reportFile: *report, allowFile: *allowFile, tags: *tags, workspace: *workspace, scannerPath: *scannerPath, packages: flags.Args()}
	for _, pattern := range opts.packages {
		if strings.HasPrefix(pattern, "-") {
			return options{}, fmt.Errorf("%q: flags must come before the packages", pattern)
		}
	}
	if opts.reportFile != "" && len(opts.packages) > 0 {
		// A saved report names the packages it scanned, and nothing here can
		// tell they are the ones named, so the combination is refused.
		return options{}, errors.New("-json checks a saved report as it is; do not name packages with it")
	}
	if len(opts.packages) == 0 {
		opts.packages = []string{"./..."}
	}
	for _, arch := range strings.Split(*arches, ",") {
		if arch = strings.TrimSpace(arch); arch != "" {
			opts.arches = append(opts.arches, arch)
		}
	}
	for _, platform := range strings.Split(*platforms, ",") {
		if platform = strings.TrimSpace(platform); platform == "" {
			continue
		}
		if goos, goarch, ok := strings.Cut(platform, "/"); !ok || goos == "" || goarch == "" || strings.Contains(goarch, "/") {
			return options{}, fmt.Errorf("-platform %q: want os/arch, such as linux/amd64", platform)
		}
		opts.platforms = append(opts.platforms, platform)
	}
	if len(opts.platforms) > 0 && len(opts.arches) > 0 {
		return options{}, errors.New("-platform names the architectures to scan; do not pass -goarch with it")
	}
	return opts, nil
}

// run scans every requested target, merges what is reachable, and applies the
// allow list. A release ships one binary per platform, and code selected by
// operating system, architecture or build tag differs between them, so each
// one is scanned.
//
// now is called after the scans finish. A scan takes minutes, and reading the
// clock before it would let an allowance that expired meanwhile be accepted.
func run(opts options, scan scanner, now func() time.Time) error {
	targets := []target{{tags: opts.tags, packages: opts.packages, workspace: opts.workspace}}
	if len(opts.arches) > 0 {
		targets = targets[:0]
		for _, arch := range opts.arches {
			targets = append(targets, target{arch: arch, tags: opts.tags, packages: opts.packages, workspace: opts.workspace})
		}
	}
	if len(opts.platforms) > 0 {
		targets = targets[:0]
		for _, platform := range opts.platforms {
			goos, goarch, _ := strings.Cut(platform, "/")
			targets = append(targets, target{os: goos, arch: goarch, tags: opts.tags, packages: opts.packages, workspace: opts.workspace})
		}
	}
	if opts.members != nil {
		if err := opts.members(targets); err != nil {
			return err
		}
	}
	if opts.snapshot != nil {
		if err := opts.snapshot(); err != nil {
			return fmt.Errorf("check upstream advisories: %w", err)
		}
	}
	byID := make(map[string]reachable)
	for _, tgt := range targets {
		data, err := scan(tgt)
		if err != nil {
			return err
		}
		found, err := parseReport(bytes.NewReader(data))
		if err != nil {
			return fmt.Errorf("%s: %w", targetLabel(tgt), err)
		}
		if opts.roots != nil {
			if err := verifyRoots(tgt, data, opts.roots); err != nil {
				return fmt.Errorf("%s: %w", targetLabel(tgt), err)
			}
		}
		fmt.Printf("vulngate: scanned %s: %d reachable advisories\n", targetLabel(tgt), len(found))
		for _, item := range found {
			if _, seen := byID[item.ID]; !seen {
				byID[item.ID] = item
			}
		}
	}
	if opts.forks != nil {
		forked, err := opts.forks()
		if err != nil {
			return fmt.Errorf("check forked dependencies: %w", err)
		}
		for _, item := range forked {
			if _, seen := byID[item.ID]; !seen {
				byID[item.ID] = item
			}
		}
	}
	if opts.upstream != nil {
		published, err := opts.upstream(targets)
		if err != nil {
			return fmt.Errorf("check upstream advisories: %w", err)
		}
		for _, item := range published {
			if _, seen := byID[item.ID]; !seen {
				byID[item.ID] = item
			}
		}
	}
	found := make([]reachable, 0, len(byID))
	for _, item := range byID {
		found = append(found, item)
	}
	sort.Slice(found, func(i, j int) bool { return found[i].ID < found[j].ID })
	allowed, err := loadAllowFile(opts.allowFile)
	if err != nil {
		return err
	}
	blocking, notes := gate(found, allowed, now())
	for _, note := range notes {
		fmt.Println(note)
	}
	if len(blocking) == 0 {
		fmt.Printf("vulngate: no reachable vulnerabilities (%d accepted)\n", len(found)-len(blocking))
		return nil
	}
	for _, item := range blocking {
		fmt.Printf("BLOCKING %s: %s %s, fixed in %s, reached through %s\n", item.ID, item.Module, item.Version, fixedText(item.Fixed), strings.Join(item.Symbols, ", "))
	}
	return fmt.Errorf("%d reachable vulnerabilities block this release; update the dependency or add a dated entry to %s", len(blocking), opts.allowFile)
}

// verifyRoots checks that the report scanned exactly the packages the
// target's patterns load. A clean report of other code proves nothing about
// the release.
func verifyRoots(tgt target, report []byte, list func(target) ([]string, error)) error {
	got, err := reportRoots(bytes.NewReader(report))
	if err != nil {
		return err
	}
	want, err := list(tgt)
	if err != nil {
		return fmt.Errorf("list the packages to scan: %w", err)
	}
	return checkRoots(got, want)
}

// reportRoots returns the root packages govulncheck's SBOM record names. A
// report without them is an error.
func reportRoots(r io.Reader) ([]string, error) {
	decoder := json.NewDecoder(r)
	var roots []string
	for {
		var msg message
		err := decoder.Decode(&msg)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("decode govulncheck report: %w", err)
		}
		if msg.SBOM != nil {
			roots = append(roots, msg.SBOM.Roots...)
		}
	}
	if len(roots) == 0 {
		return nil, errors.New("govulncheck report names no root packages, so it does not show which code was scanned")
	}
	return roots, nil
}

// checkRoots compares the scanned root packages with the packages the patterns
// load, as sets. The error names every missing and every unexpected package.
func checkRoots(got, want []string) error {
	if len(got) == 0 {
		return errors.New("the scan reported no root packages")
	}
	scanned := make(map[string]bool, len(got))
	for _, pkg := range got {
		scanned[pkg] = true
	}
	listed := make(map[string]bool, len(want))
	var missing, extra []string
	for _, pkg := range want {
		listed[pkg] = true
		if !scanned[pkg] {
			missing = append(missing, pkg)
		}
	}
	for pkg := range scanned {
		if !listed[pkg] {
			extra = append(extra, pkg)
		}
	}
	if len(missing) == 0 && len(extra) == 0 {
		return nil
	}
	sort.Strings(missing)
	sort.Strings(extra)
	return fmt.Errorf("the scan's root packages differ from the packages to scan (not scanned: %s; scanned but not asked for: %s)", listText(missing), listText(extra))
}

// listText renders a package list for an error, with "none" for an empty one.
func listText(items []string) string {
	if len(items) == 0 {
		return "none"
	}
	return strings.Join(items, ", ")
}

// liveRoots lists the import paths of the packages tgt's patterns load, with
// the scan's own settings, one per line of go list's output.
func liveRoots(tgt target) ([]string, error) {
	out, err := runBounded(listTimeout, "go list for "+targetLabel(tgt), func(ctx context.Context) *exec.Cmd {
		return listCommand(ctx, tgt, os.Environ())
	})
	if err != nil {
		return nil, err
	}
	return strings.Fields(string(out)), nil
}

// listCommand builds `go list` for the target's packages with the settings a
// scan of it uses: the target's tags and architecture, and no workspace.
func listCommand(ctx context.Context, tgt target, env []string) *exec.Cmd {
	args := []string{"list"}
	if tgt.tags != "" {
		args = append(args, "-tags", tgt.tags)
	}
	cmd := exec.CommandContext(ctx, "go", append(args, targetPackages(tgt)...)...)
	cmd.Env = targetEnv(tgt, env)
	return cmd
}

// targetPackages returns the target's package patterns, or ./... when it
// names none.
func targetPackages(tgt target) []string {
	if len(tgt.packages) == 0 {
		return []string{"./..."}
	}
	return tgt.packages
}

// targetEnv returns env with the workspace turned off, unless the target
// keeps it, and with the target's architecture when it names one. Later
// entries win, so these override env.
//
// A release builds the module on its own, against the released versions of
// the repository's other modules, and that is the default. Before those
// versions exist, the same code only loads through the workspace, which
// resolves the other modules to the sources beside it.
func targetEnv(tgt target, env []string) []string {
	out := append([]string{}, env...)
	if !tgt.workspace {
		out = append(out, "GOWORK=off")
	}
	if tgt.arch != "" {
		out = append(out, "GOARCH="+tgt.arch)
	}
	if tgt.os != "" {
		out = append(out, "GOOS="+tgt.os)
		if tgt.os+"/"+tgt.arch != hostPlatform {
			// Loading cgo packages runs the C compiler for the target, and
			// only this machine's own is sure to be installed. With cgo off
			// the scan skips the files that need cgo (see the package doc
			// for what that leaves unscanned).
			out = append(out, "CGO_ENABLED=0")
		}
	}
	return out
}

// targetLabel names a target for output.
func targetLabel(tgt target) string {
	if tgt.os != "" {
		return tgt.os + "/" + tgt.arch
	}
	if tgt.arch == "" {
		return "host architecture"
	}
	return "GOARCH=" + tgt.arch
}

// fixedText renders a missing fixed version as plain words.
func fixedText(version string) string {
	if version == "" {
		return "no released version"
	}
	return version
}

// liveScanner returns a scanner that runs govulncheck. binary names an
// installed scanner; when it is empty, install is called once, on first use,
// and the binary it returns is reused for every target.
func liveScanner(binary string, install func() (string, error)) scanner {
	return func(tgt target) ([]byte, error) {
		if binary == "" {
			installed, err := install()
			if err != nil {
				return nil, err
			}
			binary = installed
		}
		// Exit status is not used to decide the result: with -format json
		// govulncheck exits zero even when it finds vulnerabilities, so a
		// non-zero exit is a scanner failure.
		out, err := runBounded(scanTimeout, "govulncheck for "+targetLabel(tgt), func(ctx context.Context) *exec.Cmd {
			return scannerCommand(ctx, binary, tgt, os.Environ())
		})
		if err != nil {
			return nil, fmt.Errorf("run govulncheck for %s: %w", targetLabel(tgt), err)
		}
		return out, nil
	}
}

const (
	// installTimeout bounds downloading and building the scanner.
	installTimeout = 10 * time.Minute
	// listTimeout bounds listing the packages a scan should report as roots.
	// It may download modules, like the scan.
	listTimeout = 10 * time.Minute
	// scanTimeout bounds one scan. A scan of this module takes a few minutes,
	// so this leaves room for a slow runner without letting a stalled scan
	// hold the release job until the job's own limit.
	scanTimeout = 30 * time.Minute
)

// runBounded runs the command build returns and gives back its standard
// output, stopping it when timeout passes. The command's errors go to this
// process's standard error. step names the work in the timeout error, because
// "signal: killed" alone does not say what stalled.
func runBounded(timeout time.Duration, step string, build func(context.Context) *exec.Cmd) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := build(ctx)
	cmd.Stderr = os.Stderr
	// Without a wait delay, a child that left a grandchild holding the output
	// pipe would keep Output blocked after the deadline killed the child.
	cmd.WaitDelay = 5 * time.Second
	out, err := cmd.Output()
	if ctx.Err() == context.DeadlineExceeded {
		return nil, fmt.Errorf("%s timed out after %s", step, timeout)
	}
	return out, err
}

// installScanner builds the pinned govulncheck for this machine into a
// temporary directory and returns the binary's path. It is built separately
// from the scans because a scan sets the target's GOARCH, and a scanner built
// with that setting could not run here.
func installScanner() (string, error) {
	dir, err := os.MkdirTemp("", "vulngate-")
	if err != nil {
		return "", err
	}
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

// installEnv returns env without the settings that select a build target
// (GOOS, GOARCH, GOFLAGS, and the C compilers CC and CXX), with GOBIN set to
// dir. go install refuses to cross-compile into GOBIN, and the scanner must
// run on this machine, built with its own compilers.
func installEnv(env []string, dir string) []string {
	out := make([]string, 0, len(env)+1)
	for _, entry := range env {
		name, _, _ := strings.Cut(entry, "=")
		switch strings.ToUpper(name) {
		case "GOOS", "GOARCH", "GOFLAGS", "GOBIN", "CC", "CXX":
			continue
		}
		out = append(out, entry)
	}
	return append(out, "GOBIN="+dir)
}

// scannerCommand builds the govulncheck invocation for one target over its
// packages (every package of the module when it names none). The target's
// architecture and tags decide which files are loaded, so they must match how
// the release is built. GOOS, CGO_ENABLED and CC are taken from env, where the
// release job sets them.
func scannerCommand(ctx context.Context, binary string, tgt target, env []string) *exec.Cmd {
	args := []string{"-format", "json"}
	if tgt.tags != "" {
		args = append(args, "-tags", tgt.tags)
	}
	cmd := exec.CommandContext(ctx, binary, append(args, targetPackages(tgt)...)...)
	cmd.Env = targetEnv(tgt, env)
	return cmd
}

// parseReport reads govulncheck's JSON stream and returns the advisories the
// scanned code can reach, one entry per advisory, sorted by ID. It fails for a
// report that cannot establish reachability: one without govulncheck's config
// record, one scanned at module or package level, or one that names no root
// packages and so does not show which code was loaded.
func parseReport(r io.Reader) ([]reachable, error) {
	decoder := json.NewDecoder(r)
	byID := make(map[string]*reachable)
	symbols := make(map[string]map[string]bool)
	configured, rooted := false, false
	for {
		var msg message
		err := decoder.Decode(&msg)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("decode govulncheck report: %w", err)
		}
		if msg.Config != nil {
			// Only a symbol-level scan names the functions reached. A module
			// or package level report has no function in any finding, so
			// every advisory in it would be read as unreachable.
			if level := msg.Config.ScanLevel; level != "" && level != "symbol" {
				return nil, fmt.Errorf("govulncheck report was made at %q level; the gate needs a symbol-level scan", level)
			}
			configured = true
		}
		if msg.SBOM != nil && len(msg.SBOM.Roots) > 0 {
			rooted = true
		}
		f := msg.Finding
		if f == nil || len(f.Trace) == 0 || f.Trace[0].Function == "" {
			continue
		}
		top := f.Trace[0]
		item, ok := byID[f.OSV]
		if !ok {
			item = &reachable{ID: f.OSV, Module: top.Module, Version: top.Version, Fixed: f.FixedVersion}
			byID[f.OSV] = item
			symbols[f.OSV] = make(map[string]bool)
		}
		symbol := top.Package + "." + top.Function
		if !symbols[f.OSV][symbol] {
			symbols[f.OSV][symbol] = true
			item.Symbols = append(item.Symbols, symbol)
		}
	}
	if !configured {
		// govulncheck always writes its config record first. Without it the
		// input is empty, truncated, or not a govulncheck report, and "no
		// findings" would mean nothing.
		return nil, errors.New("govulncheck report has no config record; it is empty or not a govulncheck report")
	}
	if !rooted {
		return nil, errors.New("govulncheck report names no root packages, so it does not show which code was scanned")
	}
	found := make([]reachable, 0, len(byID))
	for _, item := range byID {
		sort.Strings(item.Symbols)
		found = append(found, *item)
	}
	sort.Slice(found, func(i, j int) bool { return found[i].ID < found[j].ID })
	return found, nil
}

// loadAllowFile reads the accepted advisories. Each line is
// "<advisory ID> <expiry YYYY-MM-DD> <reason>". Blank lines and lines starting
// with # are ignored. A missing file means nothing is accepted. A line without
// an expiry date or a reason is an error, so an exception always carries both.
func loadAllowFile(path string) (map[string]allowance, error) {
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]allowance{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()
	allowed := make(map[string]allowance)
	scanner := bufio.NewScanner(file)
	for line := 1; scanner.Scan(); line++ {
		text := strings.TrimSpace(scanner.Text())
		if text == "" || strings.HasPrefix(text, "#") {
			continue
		}
		fields := strings.Fields(text)
		if len(fields) < 3 {
			return nil, fmt.Errorf("%s:%d: want \"<advisory ID> <expiry YYYY-MM-DD> <reason>\"", path, line)
		}
		expires, err := time.Parse("2006-01-02", fields[1])
		if err != nil {
			return nil, fmt.Errorf("%s:%d: bad expiry date %q: %w", path, line, fields[1], err)
		}
		allowed[fields[0]] = allowance{Expires: expires, Reason: strings.Join(fields[2:], " ")}
	}
	return allowed, scanner.Err()
}

// gate splits the reachable advisories into those that block the release and
// notes about the accepted ones. An accepted advisory stops being accepted the
// day after its expiry date.
func gate(found []reachable, allowed map[string]allowance, now time.Time) (blocking []reachable, notes []string) {
	for _, item := range found {
		entry, ok := allowed[item.ID]
		if !ok {
			blocking = append(blocking, item)
			continue
		}
		if !now.Before(entry.Expires.Add(24 * time.Hour)) {
			notes = append(notes, fmt.Sprintf("EXPIRED %s: accepted until %s (%s)", item.ID, entry.Expires.Format("2006-01-02"), entry.Reason))
			blocking = append(blocking, item)
			continue
		}
		notes = append(notes, fmt.Sprintf("ACCEPTED %s until %s: %s", item.ID, entry.Expires.Format("2006-01-02"), entry.Reason))
	}
	return blocking, notes
}
