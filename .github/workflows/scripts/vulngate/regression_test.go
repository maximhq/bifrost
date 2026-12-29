package main

import (
	"context"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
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
	built, err := builtPlatforms(string(build))
	if err != nil {
		t.Fatalf("build-executables.sh: %v", err)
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

// TestBuiltPlatformsStopsAtWhatItCannotRead verifies an all_platforms entry
// the reader cannot take as one platform fails the read. Skipped, a platform
// missing from both lists would ship unscanned.
func TestBuiltPlatformsStopsAtWhatItCannotRead(t *testing.T) {
	built, err := builtPlatforms("all_platforms=(\n  \"darwin/amd64\"\n\n  # the images\n  \"linux/arm64\"\n)\n")
	if err != nil || strings.Join(built, ",") != "darwin/amd64,linux/arm64" {
		t.Fatalf("built = %v, err = %v", built, err)
	}
	for _, tc := range []struct{ name, script, want string }{
		{"a single-quoted entry", "all_platforms=(\n  'darwin/amd64'\n  \"linux/arm64\"\n)\n", "'darwin/amd64'"},
		{"an entry with no quotes", "all_platforms=(\n  linux/amd64\n)\n", "linux/amd64"},
		{"two entries on a line", "all_platforms=(\n  \"linux/amd64\" \"linux/arm64\"\n)\n", "linux/arm64"},
		{"an entry with a comment", "all_platforms=(\n  \"linux/amd64\" # images\n)\n", "images"},
		{"a variable", "all_platforms=(\n  \"$EXTRA\"\n)\n", "EXTRA"},
		{"entries on the opening line", "all_platforms=(\"linux/amd64\"\n)\n", "linux/amd64"},
		{"no array", "platforms=()\n", "all_platforms"},
		{"an empty array", "all_platforms=(\n)\n", "empty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := builtPlatforms(tc.script); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("builtPlatforms(%q): err = %v, want one naming %q", tc.script, err, tc.want)
			}
		})
	}
}

// builtPlatforms reads the all_platforms array of the build script: one
// double-quoted os/arch entry per line. Any other line in the array is an
// error, so an entry written another way cannot drop out of the comparison.
func builtPlatforms(script string) ([]string, error) {
	list := regexp.MustCompile(`(?s)all_platforms=\(([^\n]*)\n(.*?)\n?\)`).FindStringSubmatch(script)
	if list == nil {
		return nil, errors.New("no all_platforms array that opens on its own line")
	}
	if strings.TrimSpace(list[1]) != "" {
		return nil, errors.New("all_platforms has entries on its opening line: " + list[1])
	}
	entry := regexp.MustCompile(`^"([a-z0-9]+/[a-z0-9]+)"$`)
	var built []string
	for _, line := range strings.Split(list[2], "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		match := entry.FindStringSubmatch(line)
		if match == nil {
			return nil, errors.New("all_platforms has an entry that is not one quoted os/arch: " + line)
		}
		built = append(built, match[1])
	}
	if len(built) == 0 {
		return nil, errors.New("all_platforms is empty")
	}
	return built, nil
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

// pipelineJob is the part of one release pipeline job the gate test reads.
type pipelineJob struct {
	needs     []string
	condition string
	body      string
}

// pipelineJobs reads the jobs of the release pipeline by its indentation:
// job names at two spaces, their keys at four.
func pipelineJobs(t *testing.T) map[string]pipelineJob {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "release-pipeline.yml"))
	if err != nil {
		t.Fatalf("read the release pipeline: %v", err)
	}
	jobs, err := readPipelineJobs(string(data))
	if err != nil {
		t.Fatalf("the release pipeline was not read as expected: %v", err)
	}
	return jobs
}

// readPipelineJobs reads the jobs section of a workflow by its indentation:
// job names at two spaces, their keys at four, and anything deeper belongs to
// the key above it. A line at any other indentation, a job name or key
// written another way, or a job whose keys do not start at four spaces is an
// error, so no job and no condition can be skipped unread. A comment on a
// needs line is dropped before the names are read, as YAML drops it.
func readPipelineJobs(text string) (map[string]pipelineJob, error) {
	_, body, ok := strings.Cut(text, "\njobs:\n")
	if !ok {
		return nil, errors.New("no jobs section")
	}
	jobName := regexp.MustCompile(`^  ([A-Za-z0-9_-]+):\s*$`)
	jobKey := regexp.MustCompile(`^    ([a-z-]+):(.*)$`)
	word := regexp.MustCompile(`[A-Za-z0-9_][A-Za-z0-9_-]*`)
	comment := regexp.MustCompile(`(^|\s)#.*$`)
	jobs := map[string]pipelineJob{}
	name, key := "", ""
	for _, line := range strings.Split(body, "\n") {
		if strings.TrimSpace(line) == "" || strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		indent := len(line) - len(strings.TrimLeft(line, " "))
		if strings.HasPrefix(line[indent:], "\t") {
			return nil, errors.New("a line is indented with a tab: " + line)
		}
		if indent == 0 {
			// The next top-level key ends the jobs section.
			break
		}
		if indent == 2 {
			match := jobName.FindStringSubmatch(line)
			if match == nil {
				return nil, errors.New("cannot read the job name in: " + line)
			}
			name, key = match[1], ""
			jobs[name] = pipelineJob{}
			continue
		}
		rest := line
		if match := jobKey.FindStringSubmatch(line); match != nil {
			key, rest = match[1], match[2]
		} else if indent < 4 || key == "" || (indent == 4 && !strings.HasPrefix(line[4:], "- ")) {
			return nil, errors.New("cannot read the job key in: " + line)
		}
		job := jobs[name]
		job.body += line + "\n"
		switch key {
		case "needs":
			names := comment.ReplaceAllString(rest, "")
			if strings.Contains(names, "#") {
				return nil, errors.New("cannot read the needs in: " + line)
			}
			job.needs = append(job.needs, word.FindAllString(names, -1)...)
		case "if":
			job.condition += rest + "\n"
		}
		jobs[name] = job
	}
	return jobs, nil
}

// TestPipelineReaderStopsAtWhatItCannotRead verifies the reader behind the
// gate tests fails on a job header or a job key it cannot read. Skipped, such
// a line would hide a job, or its condition, from every check.
func TestPipelineReaderStopsAtWhatItCannotRead(t *testing.T) {
	base := "name: release\n\njobs:\n  vuln-gate:\n    needs: [check-skip]\n    # the gate\n    if: always()\n    steps:\n      - run: echo\n\n  notify:\n    needs:\n    - vuln-gate\n      - detect-changes\n"
	jobs, err := readPipelineJobs(base)
	if err != nil {
		t.Fatalf("readPipelineJobs: %v", err)
	}
	if len(jobs) != 2 || strings.Join(jobs["vuln-gate"].needs, ",") != "check-skip" || strings.TrimSpace(jobs["vuln-gate"].condition) != "always()" || strings.Join(jobs["notify"].needs, ",") != "vuln-gate,detect-changes" {
		t.Fatalf("jobs = %+v", jobs)
	}
	for _, tc := range []struct{ name, added, want string }{
		{"a job header with a comment", "  test-extra: # extra tests\n    needs: [check-skip, detect-changes]\n", "test-extra"},
		{"a quoted job header", "  \"test-extra\":\n    needs: [check-skip]\n", "test-extra"},
		{"a job header with a value", "  test-extra: {needs: [check-skip]}\n", "test-extra"},
		{"a quoted job key", "  test-extra:\n    needs: [vuln-gate]\n    'if': always()\n", "'if'"},
		{"a job key with a space before the colon", "  test-extra:\n    needs: [vuln-gate]\n    if : always()\n", "if :"},
		{"job keys at six spaces", "  test-extra:\n      needs: [vuln-gate]\n      if: always()\n", "needs"},
		{"a line at three spaces", "  test-extra:\n    needs: [vuln-gate]\n   if: always()\n", "if: always()"},
		{"a line at one space", " test-extra:\n", "test-extra"},
		{"a tab", "  test-extra:\n\tneeds: [vuln-gate]\n", "needs"},
		{"a # with no space before it on a needs line", "  test-extra:\n    needs: [check-skip]#vuln-gate\n", "needs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := readPipelineJobs(base + tc.added)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("readPipelineJobs with %q: err = %v, want one naming %q", tc.added, err, tc.want)
			}
		})
	}
	// A comment is not part of the list it follows, on any form of needs.
	for _, tc := range []struct{ name, added, want string }{
		{"a comment after a flow list", "  test-extra:\n    needs: [check-skip, detect-changes] # vuln-gate\n", "check-skip,detect-changes"},
		{"a comment after a list item", "  test-extra:\n    needs:\n      - check-skip # vuln-gate\n      - detect-changes\n", "check-skip,detect-changes"},
		{"a comment after a single name", "  test-extra:\n    needs: check-skip # vuln-gate\n", "check-skip"},
		{"a comment after an empty needs key", "  test-extra:\n    needs: # vuln-gate\n      - check-skip\n", "check-skip"},
		{"a comment line inside a list", "  test-extra:\n    needs:\n      # vuln-gate\n      - check-skip\n", "check-skip"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			jobs, err := readPipelineJobs(base + tc.added)
			if err != nil {
				t.Fatalf("readPipelineJobs with %q: %v", tc.added, err)
			}
			if got := strings.Join(jobs["test-extra"].needs, ","); got != tc.want {
				t.Errorf("readPipelineJobs with %q: needs = %q, want %q", tc.added, got, tc.want)
			}
		})
	}
	if jobs, err := readPipelineJobs(base + "\non:\n  push:\n"); err != nil || len(jobs) != 2 {
		t.Errorf("a key after the jobs section: jobs = %v, err = %v, want the two jobs", len(jobs), err)
	}
}

// TestEveryJobAfterTheGateWaitsForIt reads the release pipeline and verifies
// no job can run after a failed gate, except to report it. It does not match
// text: jobsThatRunAfterAFailedGate fails the gate and evaluates every job's
// condition, so a new job, or a changed condition, that survives a failed
// gate fails here by name. The notify job is the one that reports: it runs
// after a failed gate on purpose, and must read the gate's result to say so.
func TestEveryJobAfterTheGateWaitsForIt(t *testing.T) {
	jobs := pipelineJobs(t)
	for _, name := range []string{"vuln-gate", "notify", "core-release", "test-core"} {
		if _, ok := jobs[name]; !ok {
			t.Fatalf("the release pipeline has no %s job, so it was not read as expected", name)
		}
	}
	running, unreadable := jobsThatRunAfterAFailedGate(jobs)
	for _, problem := range unreadable {
		t.Errorf("the release pipeline was not read as expected: %s", problem)
	}
	notify := jobs["notify"]
	if !strings.Contains(strings.Join(notify.needs, " ")+" ", "vuln-gate ") || !strings.Contains(notify.body, "needs.vuln-gate.result") {
		t.Errorf("job notify must need vuln-gate and read needs.vuln-gate.result, or a release the gate stopped is reported as complete")
	}
	if !slices.Contains(running, "notify") {
		t.Errorf("job notify does not run after a failed vuln-gate, so nothing reports the stopped release")
	}
	for _, name := range running {
		if name != "notify" {
			t.Errorf("job %s can run after a failed vuln-gate", name)
		}
	}
}

// TestGateCheckIgnoresACommentedNeed adds a job to the real pipeline text whose
// only mention of the gate is in a comment, and verifies the check reports it
// as running after a failed gate.
func TestGateCheckIgnoresACommentedNeed(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "release-pipeline.yml"))
	if err != nil {
		t.Fatalf("read the release pipeline: %v", err)
	}
	for _, needs := range []string{
		"    needs: [check-skip, detect-changes] # vuln-gate\n",
		"    needs:\n      - check-skip # vuln-gate\n      - detect-changes\n",
		"    needs: check-skip # vuln-gate\n",
	} {
		text := strings.Replace(string(data), "\njobs:\n", "\njobs:\n  new-job:\n"+needs+"    runs-on: ubuntu-latest\n", 1)
		jobs, err := readPipelineJobs(text)
		if err != nil {
			t.Fatalf("readPipelineJobs with %q: %v", needs, err)
		}
		running, unreadable := jobsThatRunAfterAFailedGate(jobs)
		if !slices.Contains(running, "new-job") || len(unreadable) > 0 {
			t.Errorf("new-job with %q: running = %v, unreadable = %v, want it reported as running after a failed gate", needs, running, unreadable)
		}
	}
}

// TestGateCheckJudgesWhatAConditionDoes changes one job of the real pipeline
// at a time and verifies the check behind TestEveryJobAfterTheGateWaitsForIt
// reports each condition that survives a failed gate, and accepts the ones
// that do not.
func TestGateCheckJudgesWhatAConditionDoes(t *testing.T) {
	real := pipelineJobs(t)
	gateClause := " && needs.vuln-gate.result == 'success'"
	if !strings.Contains(real["core-release"].condition, gateClause) {
		t.Fatalf("core-release does not read the gate as expected: %s", real["core-release"].condition)
	}
	cases := []struct {
		name      string
		job       string
		needs     []string
		condition string
		runs      bool
		unread    bool
	}{
		{"a release job that trusts only its tests", "core-release", real["core-release"].needs, strings.Replace(real["core-release"].condition, gateClause, "", 1), true, false},
		{"a gate result that only excludes cancelled", "test-core-unit", real["test-core-unit"].needs, "always() && needs.vuln-gate.result != 'cancelled'", true, false},
		{"failure() without always()", "test-plugins", real["test-plugins"].needs, "failure()", true, false},
		{"a job that only excludes cancelled", "test-framework", real["test-framework"].needs, "${{ !cancelled() }}", true, false},
		{"a job that waits for nothing after the gate", "new-job", []string{"check-skip", "detect-changes"}, "", true, false},
		{"always() beside a skipped upstream", "new-job", []string{"test-core"}, "always() && needs.test-core.result != 'failure'", true, false},
		{"a job that needs the gate and no status function", "new-job", []string{"check-skip", "vuln-gate"}, "needs.check-skip.outputs.should-skip != 'true'", false, false},
		{"a job behind a job that needs the gate", "new-job", []string{"test-core"}, "", false, false},
		{"an approval that needs a failed test", "new-job", []string{"test-core"}, "always() && needs.test-core.result == 'failure'", false, false},
		{"always() with the gate required", "new-job", []string{"vuln-gate", "test-core"}, "always() && needs.vuln-gate.result == 'success' && (needs.test-core.result == 'success' || needs.test-core.result == 'skipped')", false, false},
		{"a job disabled with false", "new-job", []string{"vuln-gate"}, "${{ always() && false }}", false, false},
		{"a job disabled with !true", "new-job", []string{"vuln-gate"}, "always() && !true", false, false},
		{"a job disabled with null", "new-job", []string{"vuln-gate"}, "always() && null", false, false},
		{"the string 'false', which is true", "new-job", []string{"vuln-gate"}, "always() && 'false'", true, false},
		{"always() beside true", "new-job", []string{"vuln-gate"}, "always() && true", true, false},
		{"a single-quoted condition", "new-job", []string{"vuln-gate"}, "'${{ always() }}'", true, false},
		{"a single-quoted condition that reads the gate", "new-job", []string{"vuln-gate"}, "'${{ always() && needs.vuln-gate.result == ''success'' }}'", false, false},
		{"a single quote that is not closed", "new-job", []string{"vuln-gate"}, "'always()", true, true},
		{"a double-quoted condition", "new-job", []string{"vuln-gate"}, `"${{ always() }}"`, true, false},
		{"a folded condition", "new-job", []string{"vuln-gate"}, ">-\n      always()\n", true, false},
		{"! beside !=", "new-job", []string{"vuln-gate"}, "always() && !needs.vuln-gate.result != 'success'", true, true},
		{"! beside ==", "new-job", []string{"vuln-gate"}, "always() && !needs.vuln-gate.result == 'failure'", true, true},
		{"! before a bracketed comparison", "new-job", []string{"vuln-gate"}, "always() && !(needs.vuln-gate.result == 'success')", true, false},
		{"! twice", "new-job", []string{"vuln-gate"}, "always() && !!needs.vuln-gate.result", true, false},
		{"the < operator", "new-job", []string{"vuln-gate"}, "always() && needs.vuln-gate.result < 'success'", true, true},
		{"the <= operator", "new-job", []string{"vuln-gate"}, "always() && needs.vuln-gate.result <= 'success'", true, true},
		{"the > operator", "new-job", []string{"vuln-gate"}, "always() && needs.vuln-gate.result > 'success'", true, true},
		{"the >= operator", "new-job", []string{"vuln-gate"}, "always() && needs.vuln-gate.result >= 'success'", true, true},
		{"an index", "new-job", []string{"vuln-gate"}, "always() && needs['vuln-gate'].result == 'success'", true, true},
		{"a number", "new-job", []string{"vuln-gate"}, "always() && 1", true, true},
		{"a function the check does not know", "new-job", []string{"vuln-gate"}, "always() && hashFiles('go.mod') != ''", true, true},
		{"a condition that ends early", "new-job", []string{"vuln-gate"}, "always() &&", true, true},
		{"a need that is not a job", "new-job", []string{"vuln-gate", "no-such-job"}, "", false, true},
		{"a mixed-case need that reads a failed gate", "new-job", []string{"vuln-gate"}, "always() && needs.VULN-GATE.result == 'failure'", true, false},
		{"a mixed-case context that reads a failed gate", "new-job", []string{"vuln-gate"}, "always() && NEEDS.Vuln-Gate.RESULT == 'failure'", true, false},
		{"a mixed-case need that requires the gate", "new-job", []string{"vuln-gate"}, "always() && needs.Vuln-Gate.result == 'success'", false, false},
		{"a mixed-case context that requires the gate", "new-job", []string{"vuln-gate"}, "always() && NEEDS.vuln-gate.RESULT == 'success'", false, false},
		{"a mixed-case function", "new-job", []string{"vuln-gate"}, "ALWAYS()", true, false},
		{"a mixed-case result value", "new-job", []string{"vuln-gate"}, "always() && needs.vuln-gate.result == 'FAILURE'", true, false},
		{"a comment after the condition", "new-job", []string{"vuln-gate"}, "always() # needs.vuln-gate.result == 'success'", true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			jobs := maps.Clone(real)
			jobs[tc.job] = pipelineJob{needs: tc.needs, condition: tc.condition}
			running, unreadable := jobsThatRunAfterAFailedGate(jobs)
			if got := slices.Contains(running, tc.job); got != tc.runs {
				t.Errorf("job %s with needs %v and condition %q: runs after a failed gate = %v, want %v", tc.job, tc.needs, tc.condition, got, tc.runs)
			}
			if got := len(unreadable) > 0; got != tc.unread {
				t.Errorf("job %s with needs %v and condition %q: reported as unreadable = %v (%v), want %v", tc.job, tc.needs, tc.condition, got, unreadable, tc.unread)
			}
		})
	}
}

// jobsThatRunAfterAFailedGate names the jobs after the gate that can run when
// vuln-gate failed. It sets the jobs before the gate to success and the gate
// to failure, then evaluates each job's condition as the runner does: one
// with no status function gets an implicit success(). A value the pipeline
// does not fix, such as a job output, is taken both ways, so a job is named
// when any outcome lets it run. A condition or a need it cannot read is
// returned as a problem and the job is named, so new syntax cannot pass
// unjudged.
func jobsThatRunAfterAFailedGate(jobs map[string]pipelineJob) (running, problems []string) {
	results := map[string][]string{"check-skip": {"success"}, "approve-run": {"success"}, "detect-changes": {"success"}, "vuln-gate": {"failure"}}
	behind := map[string]bool{"check-skip": false, "approve-run": false, "detect-changes": false, "vuln-gate": true}
	visiting := map[string]bool{}
	var resultOf func(name string) []string
	resultOf = func(name string) []string {
		if result, ok := results[name]; ok {
			return result
		}
		job, ok := jobs[name]
		if !ok || visiting[name] {
			return nil
		}
		visiting[name] = true
		allCanSucceed, anyCanFail, anyCanMiss := true, false, false
		for _, need := range job.needs {
			if _, ok := jobs[need]; !ok {
				problems = append(problems, "job "+name+" needs "+need+", which is not a job")
				continue
			}
			result := resultOf(need)
			behind[name] = behind[name] || behind[need]
			allCanSucceed = allCanSucceed && (result == nil || slices.Contains(result, "success"))
			anyCanFail = anyCanFail || result == nil || slices.Contains(result, "failure")
			anyCanMiss = anyCanMiss || result == nil || len(result) > 1 || result[0] != "success"
		}
		reader := conditionReader{
			value: func(context string) []string {
				// GitHub reads context and job names without regard to case.
				context = strings.ToLower(context)
				need, isResult := strings.CutSuffix(strings.TrimPrefix(context, "needs."), ".result")
				if !strings.HasPrefix(context, "needs.") || !isResult {
					return nil
				}
				for _, declared := range job.needs {
					if strings.EqualFold(declared, need) {
						return resultOf(declared)
					}
				}
				return []string{""}
			},
			call: map[string]outcome{
				"always":    {yes: true},
				"cancelled": {no: true},
				"success":   {yes: allCanSucceed, no: anyCanMiss},
				"failure":   {yes: behind[name] || anyCanFail, no: !behind[name]},
			},
		}
		verdict, err := reader.read(job.condition)
		if err != nil {
			problems = append(problems, "job "+name+": "+err.Error())
			verdict.yes = true
		}
		results[name] = []string{"skipped"}
		if verdict.yes {
			results[name] = nil
			running = append(running, name)
		}
		return results[name]
	}
	for name := range jobs {
		resultOf(name)
	}
	sort.Strings(running)
	sort.Strings(problems)
	return running, problems
}

// outcome is what a condition can come to: true, false, or either.
type outcome struct{ yes, no bool }

// conditionProblem is how conditionReader stops at text it cannot read.
type conditionProblem string

// conditionReader evaluates a job condition. value gives the values a context
// can hold, nil for any; call gives the outcome of each status function.
type conditionReader struct {
	value   func(context string) []string
	call    map[string]outcome
	tokens  []string
	status  bool
	negated int
}

var conditionToken = regexp.MustCompile(`^(&&|\|\||==|!=|!|\(|\)|'[^']*'|[A-Za-z_][A-Za-z0-9_.-]*)`)

// read evaluates the text of an if key: a plain, quoted or block scalar,
// with or without the expression braces.
func (r *conditionReader) read(text string) (result outcome, err error) {
	text = strings.TrimSpace(text)
	if strings.HasPrefix(text, "|") || strings.HasPrefix(text, ">") {
		_, text, _ = strings.Cut(text, "\n")
	}
	text = strings.TrimSpace(text)
	if len(text) > 1 && strings.HasPrefix(text, `"`) && strings.HasSuffix(text, `"`) {
		text = text[1 : len(text)-1]
	} else if strings.HasPrefix(text, "'") {
		// A plain YAML scalar cannot start with a quote, so this one is quoted.
		if len(text) < 2 || !strings.HasSuffix(text, "'") {
			return outcome{}, errors.New("cannot read the condition: a quote is not closed: " + text)
		}
		text = strings.ReplaceAll(text[1:len(text)-1], "''", "'")
	}
	text = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(text), "${{"), "}}"))
	r.tokens, r.status, r.negated = nil, false, 0
	for rest := text; rest != ""; rest = strings.TrimSpace(rest) {
		token := conditionToken.FindString(rest)
		if token == "" {
			return outcome{}, errors.New("cannot read the condition at: " + rest)
		}
		r.tokens, rest = append(r.tokens, token), rest[len(token):]
	}
	defer func() {
		recovered := recover()
		if problem, ok := recovered.(conditionProblem); ok {
			result, err = outcome{}, errors.New("cannot read the condition: "+string(problem))
		} else if recovered != nil {
			panic(recovered)
		}
	}()
	result = outcome{yes: true}
	if len(r.tokens) > 0 {
		result = r.either()
		if len(r.tokens) > 0 {
			panic(conditionProblem("unexpected " + r.tokens[0]))
		}
	}
	if !r.status {
		succeeded := r.call["success"]
		result = outcome{yes: succeeded.yes && result.yes, no: succeeded.no || result.no}
	}
	return result, nil
}

func (r *conditionReader) next() string {
	if len(r.tokens) == 0 {
		panic(conditionProblem("it ends early"))
	}
	token := r.tokens[0]
	r.tokens = r.tokens[1:]
	return token
}

func (r *conditionReader) peek(token string) bool {
	return len(r.tokens) > 0 && r.tokens[0] == token
}

func (r *conditionReader) either() outcome {
	left := r.both()
	for r.peek("||") {
		r.next()
		right := r.both()
		left = outcome{yes: left.yes || right.yes, no: left.no && right.no}
	}
	return left
}

func (r *conditionReader) both() outcome {
	left := r.unary()
	for r.peek("&&") {
		r.next()
		right := r.unary()
		left = outcome{yes: left.yes && right.yes, no: left.no || right.no}
	}
	return left
}

func (r *conditionReader) unary() outcome {
	if r.peek("!") {
		r.next()
		r.negated++
		inner := r.unary()
		r.negated--
		return outcome{yes: inner.no, no: inner.yes}
	}
	if r.peek("(") {
		r.next()
		outside := r.negated
		r.negated = 0
		inner := r.either()
		r.negated = outside
		if r.next() != ")" {
			panic(conditionProblem("a bracket is not closed"))
		}
		return inner
	}
	token := r.next()
	if r.peek("(") {
		r.next()
		result, known := r.call[strings.ToLower(token)]
		if !known || r.next() != ")" {
			panic(conditionProblem("unknown function " + token))
		}
		r.status = true
		return result
	}
	left := r.operand(token)
	if !r.peek("==") && !r.peek("!=") {
		switch strings.ToLower(token) {
		case "true":
			return outcome{yes: true}
		case "false", "null":
			return outcome{no: true}
		}
		return outcome{yes: left == nil || slices.ContainsFunc(left, func(v string) bool { return v != "" }), no: left == nil || slices.Contains(left, "")}
	}
	if r.negated > 0 {
		// GitHub applies ! before == and !=, and compares the boolean it gives.
		panic(conditionProblem("! beside " + r.tokens[0] + " without brackets"))
	}
	negate := r.next() == "!="
	right := r.operand(r.next())
	result := outcome{yes: left == nil || right == nil, no: left == nil || right == nil}
	for _, a := range left {
		for _, b := range right {
			same := strings.EqualFold(a, b)
			result.yes, result.no = result.yes || same, result.no || !same
		}
	}
	if negate {
		result.yes, result.no = result.no, result.yes
	}
	return result
}

// operand gives the values a literal or a context can hold, nil for any.
func (r *conditionReader) operand(token string) []string {
	if strings.HasPrefix(token, "'") {
		return []string{strings.Trim(token, "'")}
	}
	if strings.ContainsAny(token[:1], "&|=!()") {
		panic(conditionProblem("unexpected " + token))
	}
	return r.value(token)
}
