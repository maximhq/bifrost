package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"
)

// TestScanDefaultsToEveryPackageOfTheModule verifies a target that names no
// packages scans every package of the module.
func TestScanDefaultsToEveryPackageOfTheModule(t *testing.T) {
	cmd := scannerCommand(context.Background(), "/tmp/govulncheck", target{}, []string{"PATH=/bin"})
	if args := strings.Join(cmd.Args, " "); args != "/tmp/govulncheck -format json ./..." {
		t.Fatalf("args = %q", args)
	}
}

// TestModuleAllowFileIsTheDefault verifies the gate reads the allow file of
// the module it scans when -allow is not given.
func TestModuleAllowFileIsTheDefault(t *testing.T) {
	if defaultAllowFile != "vulnallow.txt" {
		t.Fatalf("defaultAllowFile = %q", defaultAllowFile)
	}
}

// TestScanAlwaysTurnsTheWorkspaceOff verifies every scan loads the module on
// its own, even when the environment names a workspace, for the host and for
// a named architecture.
func TestScanAlwaysTurnsTheWorkspaceOff(t *testing.T) {
	for _, tgt := range []target{{}, {arch: "arm64", tags: "wintun_embed"}} {
		cmd := scannerCommand(context.Background(), "/tmp/govulncheck", tgt, []string{"PATH=/bin", "GOWORK=/repo/go.work"})
		if got := lastValue(cmd.Env, "GOWORK"); got != "off" {
			t.Fatalf("target %+v: GOWORK = %q, want off", tgt, got)
		}
	}
}

// TestEveryArchitectureIsScannedWithTheReleaseTags verifies each -goarch value
// is one scan, and each scan carries the release build tags into the scanner.
func TestEveryArchitectureIsScannedWithTheReleaseTags(t *testing.T) {
	var scanned []target
	scan := func(tgt target) ([]byte, error) {
		scanned = append(scanned, tgt)
		return reportWith(), nil
	}
	opts := options{allowFile: writeAllowFile(t, ""), arches: []string{"amd64", "arm64"}, tags: "wintun_embed"}
	if err := run(opts, scan, func() time.Time { return time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC) }); err != nil {
		t.Fatalf("run: %v", err)
	}
	if len(scanned) != 2 {
		t.Fatalf("scanned = %+v, want amd64 and arm64", scanned)
	}
	for i, arch := range []string{"amd64", "arm64"} {
		if scanned[i].arch != arch || scanned[i].tags != "wintun_embed" {
			t.Fatalf("scan %d = %+v, want GOARCH=%s with the release tags", i, scanned[i], arch)
		}
		cmd := scannerCommand(context.Background(), "/tmp/govulncheck", scanned[i], []string{"PATH=/bin"})
		if !strings.Contains(strings.Join(cmd.Args, " "), "-tags wintun_embed") || lastValue(cmd.Env, "GOARCH") != arch {
			t.Fatalf("scanner command for %s: args=%v env=%v", arch, cmd.Args, cmd.Env)
		}
	}
}

// TestAllowEntryHoldsThroughItsExpiryDay verifies an accepted advisory passes
// on its expiry date and blocks from the next day on.
func TestAllowEntryHoldsThroughItsExpiryDay(t *testing.T) {
	allow := writeAllowFile(t, "GO-2026-0001 2026-12-15 waiting for the upstream release\n")
	scan := func(target) ([]byte, error) { return reportWith("GO-2026-0001"), nil }
	lastMinute := func() time.Time { return time.Date(2026, 12, 15, 23, 59, 0, 0, time.UTC) }
	if err := run(options{allowFile: allow}, scan, lastMinute); err != nil {
		t.Fatalf("on its expiry date the entry was not accepted: %v", err)
	}
	midnight := func() time.Time { return time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC) }
	if err := run(options{allowFile: allow}, scan, midnight); err == nil {
		t.Fatal("at the first instant of the day after its expiry date the entry was still accepted")
	}
	nextDay := func() time.Time { return time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC) }
	if err := run(options{allowFile: allow}, scan, nextDay); err == nil {
		t.Fatal("the day after its expiry date the entry was still accepted")
	}
}

// lastValue returns the value the last NAME= entry in env sets, as a process
// started with env sees it.
func lastValue(env []string, name string) string {
	value := ""
	for _, entry := range env {
		if key, v, ok := strings.Cut(entry, "="); ok && key == name {
			value = v
		}
	}
	return value
}

// TestWorkspaceScanKeepsTheWorkspace verifies -workspace leaves the
// environment's workspace in place for the scan, the package list and the
// linked-module list, and that the default still turns it off.
func TestWorkspaceScanKeepsTheWorkspace(t *testing.T) {
	opts, err := parseArgs([]string{"-workspace", "./bifrost-http"})
	if err != nil || !opts.workspace {
		t.Fatalf("parseArgs: opts = %+v, err = %v", opts, err)
	}
	var scanned []target
	scan := func(tgt target) ([]byte, error) {
		scanned = append(scanned, tgt)
		return reportWith(), nil
	}
	opts.allowFile = writeAllowFile(t, "")
	if err := run(opts, scan, time.Now); err != nil {
		t.Fatalf("run: %v", err)
	}
	if len(scanned) != 1 || !scanned[0].workspace {
		t.Fatalf("scanned = %+v, want one workspace target", scanned)
	}
	env := []string{"PATH=/bin", "GOWORK=/repo/go.work"}
	kept := target{workspace: true, packages: []string{"./bifrost-http"}}
	for name, cmd := range map[string]*exec.Cmd{
		"scan":   scannerCommand(context.Background(), "/tmp/govulncheck", kept, env),
		"list":   listCommand(context.Background(), kept, env),
		"linked": linkedCommand(context.Background(), kept, env),
	} {
		if got := lastValue(cmd.Env, "GOWORK"); got != "/repo/go.work" {
			t.Fatalf("%s: GOWORK = %q, want the environment's workspace", name, got)
		}
	}
	if got := lastValue(linkedCommand(context.Background(), target{}, env).Env, "GOWORK"); got != "off" {
		t.Fatalf("default linked-module list: GOWORK = %q, want off", got)
	}
}

// TestSavedReportIsJudgedOnItsOwn verifies -json turns off every check that
// reads the current checkout, which a saved report need not describe, and
// that a live run keeps them all.
func TestSavedReportIsJudgedOnItsOwn(t *testing.T) {
	saved, _ := configure(options{reportFile: "report.json", arches: []string{"arm64"}})
	if saved.forks != nil || saved.upstream != nil || saved.roots != nil || saved.arches != nil {
		t.Fatalf("saved report: forks set = %v, upstream set = %v, roots set = %v, arches = %v; want none", saved.forks != nil, saved.upstream != nil, saved.roots != nil, saved.arches)
	}
	live, _ := configure(options{})
	if live.forks == nil || live.upstream == nil || live.roots == nil {
		t.Fatalf("live run: forks set = %v, upstream set = %v, roots set = %v; want all", live.forks != nil, live.upstream != nil, live.roots != nil)
	}
}

// TestRunScansEveryShippedPlatform verifies -platform scans each os/arch pair
// once, and that an advisory reachable on only one of them blocks the gate.
func TestRunScansEveryShippedPlatform(t *testing.T) {
	opts, err := parseArgs([]string{"-platform", "linux/amd64, linux/arm64,darwin/arm64,windows/amd64", "-tags", "sqlite_static", "./bifrost-http"})
	if err != nil {
		t.Fatalf("parseArgs: %v", err)
	}
	var scanned []string
	scan := func(tgt target) ([]byte, error) {
		scanned = append(scanned, tgt.os+"/"+tgt.arch+" "+tgt.tags)
		if tgt.os == "windows" {
			return reportWith("GO-2026-0009"), nil
		}
		return reportWith(), nil
	}
	opts.allowFile = writeAllowFile(t, "")
	err = run(opts, scan, time.Now)
	if want := "linux/amd64 sqlite_static,linux/arm64 sqlite_static,darwin/arm64 sqlite_static,windows/amd64 sqlite_static"; strings.Join(scanned, ",") != want {
		t.Fatalf("scanned = %q, want %q", strings.Join(scanned, ","), want)
	}
	if err == nil {
		t.Fatal("an advisory reachable only on windows passed the gate")
	}
	for _, bad := range [][]string{{"-platform", "linux"}, {"-platform", "linux/"}, {"-platform", "linux/amd64", "-goarch", "arm64"}} {
		if _, err := parseArgs(bad); err == nil {
			t.Fatalf("parseArgs(%v) was accepted", bad)
		}
	}
}

// TestPlatformScanSetsTheTarget verifies every command for a platform target
// loads that platform, with cgo off unless it is the platform this process
// runs on: a cgo scan needs a C compiler for the target.
func TestPlatformScanSetsTheTarget(t *testing.T) {
	previous := hostPlatform
	hostPlatform = "linux/amd64"
	t.Cleanup(func() { hostPlatform = previous })
	env := []string{"PATH=/bin", "GOOS=linux", "GOARCH=amd64", "CGO_ENABLED=1"}
	for _, tc := range []struct{ os, arch, cgo string }{
		{"linux", "amd64", "1"},
		{"linux", "arm64", "0"},
		{"darwin", "amd64", "0"},
		{"darwin", "arm64", "0"},
		{"windows", "amd64", "0"},
	} {
		tgt := target{os: tc.os, arch: tc.arch, packages: []string{"./bifrost-http"}}
		for name, cmd := range map[string]*exec.Cmd{
			"scan":   scannerCommand(context.Background(), "/tmp/govulncheck", tgt, env),
			"list":   listCommand(context.Background(), tgt, env),
			"linked": linkedCommand(context.Background(), tgt, env),
		} {
			if os, arch, cgo := lastValue(cmd.Env, "GOOS"), lastValue(cmd.Env, "GOARCH"), lastValue(cmd.Env, "CGO_ENABLED"); os != tc.os || arch != tc.arch || cgo != tc.cgo {
				t.Fatalf("%s for %s/%s: GOOS=%q GOARCH=%q CGO_ENABLED=%q, want cgo %s", name, tc.os, tc.arch, os, arch, cgo, tc.cgo)
			}
		}
		if label := targetLabel(tgt); label != tc.os+"/"+tc.arch {
			t.Fatalf("label = %q", label)
		}
	}
}

// TestGateScansEveryPlatformTheReleaseBuilds verifies the platforms the gate
// script scans are exactly the ones build-executables.sh builds, so a platform
// added to the release cannot ship unscanned.
func TestGateScansEveryPlatformTheReleaseBuilds(t *testing.T) {
	build, err := os.ReadFile("../build-executables.sh")
	if err != nil {
		t.Fatalf("read the build script: %v", err)
	}
	gate, err := os.ReadFile("../run-vuln-gate.sh")
	if err != nil {
		t.Fatalf("read the gate script: %v", err)
	}
	list := regexp.MustCompile(`(?s)all_platforms=\((.*?)\)`).FindSubmatch(build)
	if list == nil {
		t.Fatal("build-executables.sh no longer lists all_platforms")
	}
	var built []string
	for _, match := range regexp.MustCompile(`"([a-z0-9]+/[a-z0-9]+)"`).FindAllSubmatch(list[1], -1) {
		built = append(built, string(match[1]))
	}
	scanned := regexp.MustCompile(`VULNGATE_PLATFORMS:-([a-z0-9/,]+)\}`).FindSubmatch(gate)
	if scanned == nil {
		t.Fatal("run-vuln-gate.sh no longer sets its default platforms")
	}
	gated := strings.Split(string(scanned[1]), ",")
	sort.Strings(built)
	sort.Strings(gated)
	if len(built) == 0 || strings.Join(built, ",") != strings.Join(gated, ",") {
		t.Fatalf("the release builds %v but the gate scans %v", built, gated)
	}
}

// TestRunSnapshotsTheIndexBeforeScanning verifies the advisory index the
// upstream check excludes by is read before the first scan. Read afterwards,
// an advisory added while the scans ran would be excluded as known although
// no scan had seen it.
func TestRunSnapshotsTheIndexBeforeScanning(t *testing.T) {
	var order []string
	opts := options{
		allowFile: writeAllowFile(t, ""),
		snapshot:  func() error { order = append(order, "snapshot"); return nil },
		upstream:  func([]target) ([]reachable, error) { order = append(order, "upstream"); return nil, nil },
	}
	scan := func(target) ([]byte, error) { order = append(order, "scan"); return reportWith(), nil }
	if err := run(opts, scan, time.Now); err != nil {
		t.Fatalf("run: %v", err)
	}
	if strings.Join(order, ",") != "snapshot,scan,upstream" {
		t.Fatalf("order = %v, want the snapshot first", order)
	}
	failing := options{allowFile: opts.allowFile, snapshot: func() error { return errors.New("index unreachable") }}
	scanned := false
	err := run(failing, func(target) ([]byte, error) { scanned = true; return reportWith(), nil }, time.Now)
	if err == nil || !strings.Contains(err.Error(), "index unreachable") || scanned {
		t.Fatalf("err = %v, scanned = %v; want the failed snapshot to stop the run before any scan", err, scanned)
	}
	live, _ := configure(options{})
	if live.snapshot == nil {
		t.Fatal("a live run reads no index snapshot")
	}
	if saved, _ := configure(options{reportFile: "report.json"}); saved.snapshot != nil {
		t.Fatal("a saved report must not read the index")
	}
}

// TestWorkspaceHoldsOnlyLinkedModules verifies a workspace scan refuses a
// workspace with a module the scanned packages do not link. Go selects one
// version of each dependency across the whole workspace, so such a module can
// raise a version above the one the release builds, and the scan would then
// judge code the release does not ship.
func TestWorkspaceHoldsOnlyLinkedModules(t *testing.T) {
	workspace := []string{"example.test/app", "example.test/lib", "example.test/cli", "example.test/tests/seed"}
	linked := []string{"example.test/lib", "example.test/app", "example.test/app"}
	if got := unlinkedWorkspaceModules(workspace, linked); strings.Join(got, ",") != "example.test/cli,example.test/tests/seed" {
		t.Fatalf("unlinked = %v, want the two modules nothing links, sorted", got)
	}
	if got := unlinkedWorkspaceModules(linked, workspace); len(got) != 0 {
		t.Fatalf("a workspace of only linked modules: unlinked = %v", got)
	}

	// The check stops the run before any scan.
	scanned := false
	opts := options{allowFile: writeAllowFile(t, ""), members: func([]target) error { return errors.New("example.test/cli is not linked") }}
	err := run(opts, func(target) ([]byte, error) { scanned = true; return reportWith(), nil }, time.Now)
	if err == nil || !strings.Contains(err.Error(), "example.test/cli is not linked") || scanned {
		t.Fatalf("err = %v, scanned = %v; want the workspace refused before any scan", err, scanned)
	}

	// Only a live workspace scan makes it.
	if live, _ := configure(options{workspace: true}); live.members == nil {
		t.Fatal("a workspace scan does not check the workspace's modules")
	}
	if single, _ := configure(options{}); single.members != nil {
		t.Fatal("a scan with the workspace off has no workspace to check")
	}
	if saved, _ := configure(options{workspace: true, reportFile: "report.json"}); saved.members != nil {
		t.Fatal("a saved report must not read this checkout's workspace")
	}
}

// TestWorkspaceCheckReadsTheRealWorkspace runs the real `go list` commands of
// the workspace check over a workspace with a linked module, the scanned
// module and one nothing links, and verifies only the last is reported.
func TestWorkspaceCheckReadsTheRealWorkspace(t *testing.T) {
	// Resolved, because go matches the working directory against the
	// workspace's own real path.
	work, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	write := func(path, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(work, "app", "go.mod"), "module example.test/app\n\ngo 1.21\n\nrequire example.test/lib v0.0.0\n")
	write(filepath.Join(work, "app", "main.go"), "package main\n\nimport \"example.test/lib\"\n\nfunc main() { _ = lib.Name() }\n")
	write(filepath.Join(work, "lib", "go.mod"), "module example.test/lib\n\ngo 1.21\n")
	write(filepath.Join(work, "lib", "lib.go"), "package lib\n\nfunc Name() string { return \"lib\" }\n")
	write(filepath.Join(work, "cli", "go.mod"), "module example.test/cli\n\ngo 1.21\n")
	write(filepath.Join(work, "cli", "main.go"), "package main\n\nfunc main() {}\n")
	write(filepath.Join(work, "go.work"), "go 1.21\n\nuse (\n\t./app\n\t./cli\n\t./lib\n)\n")

	env := append(os.Environ(), "GOWORK="+filepath.Join(work, "go.work"), "GOFLAGS=", "GOPROXY=off", "GOTOOLCHAIN=local")
	output := func(cmd *exec.Cmd) []string {
		t.Helper()
		cmd.Dir = filepath.Join(work, "app")
		var stderr strings.Builder
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%v: %v\n%s", cmd.Args, err, stderr.String())
		}
		return strings.Fields(string(out))
	}
	tgt := target{packages: []string{"."}, workspace: true}
	members := output(workspaceModulesCommand(context.Background(), env))
	linked := output(linkedMainCommand(context.Background(), tgt, env))
	if got := unlinkedWorkspaceModules(members, linked); strings.Join(got, ",") != "example.test/cli" {
		t.Fatalf("workspace %v, linked %v: unlinked = %v, want only example.test/cli", members, linked, got)
	}
}
