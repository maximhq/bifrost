package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// sampleReport is a synthetic govulncheck JSON stream: one advisory reported at
// module, package and function level, and one reported at module level only.
const sampleReport = `
{"config":{"scanner_name":"govulncheck"}}
{"SBOM":{"go_version":"go1.27.5","roots":["example.com/app"]}}
{"progress":{"message":"Scanning"}}
{"osv":{"id":"GO-2026-0001"}}
{"finding":{"osv":"GO-2026-0001","fixed_version":"v1.2.7","trace":[{"module":"example.com/dep","version":"v1.2.2"}]}}
{"finding":{"osv":"GO-2026-0001","fixed_version":"v1.2.7","trace":[{"module":"example.com/dep","version":"v1.2.2","package":"example.com/dep"}]}}
{"finding":{"osv":"GO-2026-0001","fixed_version":"v1.2.7","trace":[{"module":"example.com/dep","version":"v1.2.2","package":"example.com/dep","function":"Decode"},{"module":"example.com/app","package":"example.com/app","function":"main"}]}}
{"finding":{"osv":"GO-2026-0001","fixed_version":"v1.2.7","trace":[{"module":"example.com/dep","version":"v1.2.2","package":"example.com/dep","function":"Decode"},{"module":"example.com/app","package":"example.com/app","function":"other"}]}}
{"finding":{"osv":"GO-2026-0002","fixed_version":"v0.62.0","trace":[{"module":"example.com/unreached","version":"v0.61.0"}]}}
`

// TestParseReportKeepsOnlyReachableAdvisories checks that an advisory counts
// only when a vulnerable function is reached, and is reported once.
func TestParseReportKeepsOnlyReachableAdvisories(t *testing.T) {
	found, err := parseReport(strings.NewReader(sampleReport))
	if err != nil {
		t.Fatalf("parseReport: %v", err)
	}
	if len(found) != 1 {
		t.Fatalf("got %d reachable advisories, want 1: %+v", len(found), found)
	}
	got := found[0]
	if got.ID != "GO-2026-0001" || got.Module != "example.com/dep" || got.Version != "v1.2.2" || got.Fixed != "v1.2.7" {
		t.Fatalf("unexpected advisory: %+v", got)
	}
	if len(got.Symbols) != 1 || got.Symbols[0] != "example.com/dep.Decode" {
		t.Fatalf("unexpected symbols: %v", got.Symbols)
	}
}

// TestParseReportRejectsTruncatedStream checks that a broken report fails the
// gate instead of passing as "nothing found".
func TestParseReportRejectsTruncatedStream(t *testing.T) {
	if _, err := parseReport(strings.NewReader(`{"finding":{"osv":"GO-1"`)); err == nil {
		t.Fatal("parseReport accepted a truncated report")
	}
}

// TestGateAllowanceAndExpiry checks the three outcomes: blocked, accepted, and
// blocked again after the acceptance expired.
func TestGateAllowanceAndExpiry(t *testing.T) {
	now := time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)
	found := []reachable{{ID: "GO-A"}, {ID: "GO-B"}, {ID: "GO-C"}}
	allowed := map[string]allowance{
		"GO-B": {Expires: time.Date(2026, 11, 23, 0, 0, 0, 0, time.UTC), Reason: "no fix yet"},
		"GO-C": {Expires: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), Reason: "old"},
	}
	blocking, notes := gate(found, allowed, now)
	if len(blocking) != 2 || blocking[0].ID != "GO-A" || blocking[1].ID != "GO-C" {
		t.Fatalf("unexpected blocking set: %+v", blocking)
	}
	if len(notes) != 2 || !strings.HasPrefix(notes[0], "ACCEPTED GO-B") || !strings.HasPrefix(notes[1], "EXPIRED GO-C") {
		t.Fatalf("unexpected notes: %v", notes)
	}
}

// TestLoadAllowFile checks the file format: comments are skipped, a missing
// file accepts nothing, and an entry without a date or reason is an error.
func TestLoadAllowFile(t *testing.T) {
	dir := t.TempDir()
	if allowed, err := loadAllowFile(filepath.Join(dir, "missing.txt")); err != nil || len(allowed) != 0 {
		t.Fatalf("missing file: allowed=%v err=%v", allowed, err)
	}
	good := filepath.Join(dir, "good.txt")
	if err := os.WriteFile(good, []byte("# comment\n\nGO-2026-0001 2026-12-31 waiting for upstream fix\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	allowed, err := loadAllowFile(good)
	if err != nil {
		t.Fatalf("loadAllowFile: %v", err)
	}
	entry, ok := allowed["GO-2026-0001"]
	if !ok || entry.Reason != "waiting for upstream fix" || entry.Expires.Format("2006-01-02") != "2026-12-31" {
		t.Fatalf("unexpected entry: %+v ok=%t", entry, ok)
	}
	for name, content := range map[string]string{"noreason.txt": "GO-1 2026-12-31\n", "baddate.txt": "GO-1 soon because\n"} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := loadAllowFile(path); err == nil {
			t.Fatalf("%s: loadAllowFile accepted a malformed entry", name)
		}
	}
}

// TestShippedAllowFileParses checks the committed allow file stays well formed.
func TestShippedAllowFileParses(t *testing.T) {
	const shipped = "../../../../transports/vulnallow.txt"
	if _, err := os.Stat(shipped); err != nil {
		t.Fatalf("the gateway allow file is missing: %v", err)
	}
	if _, err := loadAllowFile(shipped); err != nil {
		t.Fatalf("%s: %v", shipped, err)
	}
}

// TestParseReportRejectsEmptyReport verifies an empty report is not read as
// "nothing found": it proves nothing about the code.
func TestParseReportRejectsEmptyReport(t *testing.T) {
	for _, report := range []string{"", "\n", `{"progress":{"message":"Scanning"}}`} {
		if _, err := parseReport(strings.NewReader(report)); err == nil {
			t.Fatalf("parseReport accepted a report without a config record: %q", report)
		}
	}
}

// TestParseReportRejectsScansThatCannotShowReachability verifies a module or
// package level report is refused. Such a report never names a function, so
// every advisory in it would look unreachable.
func TestParseReportRejectsScansThatCannotShowReachability(t *testing.T) {
	for _, level := range []string{"package", "module"} {
		// The report names its roots, so the scan level is the only thing
		// wrong with it.
		report := `{"config":{"scanner_name":"govulncheck","scan_level":"` + level + `"}}` + "\n" +
			`{"SBOM":{"go_version":"go1.27.5","roots":["example.com/app"]}}` + "\n" +
			`{"finding":{"osv":"GO-2026-0001","trace":[{"module":"example.com/dep","version":"v1.2.2","package":"example.com/dep"}]}}`
		_, err := parseReport(strings.NewReader(report))
		if err == nil {
			t.Fatalf("parseReport accepted a %s-level report", level)
		}
		if !strings.Contains(err.Error(), `"`+level+`" level`) {
			t.Fatalf("%s-level report: err = %v, want the scan level named", level, err)
		}
	}
}

// TestParseReportAcceptsCleanSymbolScan verifies a symbol-level report with no
// findings passes when it names the packages it scanned, with the level stated
// or left at its default, and that a report with a config record but no root
// packages is refused: it does not show which code was loaded.
func TestParseReportAcceptsCleanSymbolScan(t *testing.T) {
	roots := "\n" + `{"SBOM":{"go_version":"go1.27.5","roots":["example.com/app"]}}`
	for _, report := range []string{
		`{"config":{"scanner_name":"govulncheck","scan_level":"symbol"}}` + roots,
		`{"config":{"scanner_name":"govulncheck"}}` + roots,
	} {
		found, err := parseReport(strings.NewReader(report))
		if err != nil || len(found) != 0 {
			t.Fatalf("clean symbol report: found=%v err=%v", found, err)
		}
	}
	for _, report := range []string{
		`{"config":{"scanner_name":"govulncheck","scan_level":"symbol"}}`,
		`{"config":{"scanner_name":"govulncheck"}}`,
		`{"config":{"scanner_name":"govulncheck"}}` + "\n" + `{"SBOM":{"go_version":"go1.27.5"}}`,
	} {
		if _, err := parseReport(strings.NewReader(report)); err == nil || !strings.Contains(err.Error(), "root") {
			t.Fatalf("a report without root packages was not refused for its roots: %q err=%v", report, err)
		}
	}
}

// reportRoot is the root package every report from reportWith names.
const reportRoot = "example.com/app"

// reportWith builds a symbol-level report that scanned reportRoot and reaches
// the given advisories.
func reportWith(ids ...string) []byte {
	return reportWithRoots([]string{reportRoot}, ids...)
}

// reportWithRoots builds a symbol-level report that scanned roots and reaches
// the given advisories. No roots leaves the SBOM record out.
func reportWithRoots(roots []string, ids ...string) []byte {
	var b strings.Builder
	b.WriteString(`{"config":{"scanner_name":"govulncheck","scan_level":"symbol"}}` + "\n")
	if len(roots) > 0 {
		b.WriteString(`{"SBOM":{"go_version":"go1.27.5","roots":["` + strings.Join(roots, `","`) + `"]}}` + "\n")
	}
	for _, id := range ids {
		b.WriteString(`{"finding":{"osv":"` + id + `","trace":[{"module":"example.com/dep","version":"v1.0.0","package":"example.com/dep","function":"Decode"}]}}` + "\n")
	}
	return []byte(b.String())
}

// writeAllowFile writes an allow file for a test and returns its path.
func writeAllowFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "allow.txt")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestRunReadsClockAfterScan verifies an allowance that expires while the scan
// is running is not accepted. The allowance is good through 2026-11-23. The
// scan starts at 23:59 UTC on that day, when it is still valid, and ends ten
// minutes later, after it expired. Only a clock read after the scan sees that.
func TestRunReadsClockAfterScan(t *testing.T) {
	clock := time.Date(2026, 11, 23, 23, 59, 0, 0, time.UTC)
	if blocking, _ := gate([]reachable{{ID: "GO-2026-0001"}}, map[string]allowance{"GO-2026-0001": {Expires: time.Date(2026, 11, 23, 0, 0, 0, 0, time.UTC)}}, clock); len(blocking) != 0 {
		t.Fatal("precondition: the allowance must still be valid when the scan starts")
	}
	scan := func(target) ([]byte, error) {
		clock = clock.Add(10 * time.Minute)
		return reportWith("GO-2026-0001"), nil
	}
	allow := writeAllowFile(t, "GO-2026-0001 2026-11-23 no fix yet\n")
	err := run(options{allowFile: allow}, scan, func() time.Time { return clock })
	if err == nil {
		t.Fatal("an allowance that expired during the scan was accepted")
	}
}

// TestRunScansEveryArchitecture verifies each requested architecture is
// scanned and that an advisory reachable on only one of them blocks the gate.
func TestRunScansEveryArchitecture(t *testing.T) {
	var scanned []target
	scan := func(tgt target) ([]byte, error) {
		scanned = append(scanned, tgt)
		if tgt.arch == "arm64" {
			return reportWith("GO-2026-0009"), nil
		}
		return reportWith(), nil
	}
	now := func() time.Time { return time.Date(2026, 11, 23, 0, 0, 0, 0, time.UTC) }
	opts := options{allowFile: writeAllowFile(t, ""), arches: []string{"amd64", "arm64"}, tags: "wintun_embed"}
	if err := run(opts, scan, now); err == nil {
		t.Fatal("an advisory reachable only on arm64 passed the gate")
	}
	if len(scanned) != 2 || scanned[0].arch != "amd64" || scanned[1].arch != "arm64" || scanned[1].tags != "wintun_embed" {
		t.Fatalf("scanned targets = %+v", scanned)
	}
	scanned = nil
	if err := run(options{allowFile: opts.allowFile}, func(tgt target) ([]byte, error) {
		scanned = append(scanned, tgt)
		return reportWith(), nil
	}, now); err != nil || len(scanned) != 1 || scanned[0].arch != "" {
		t.Fatalf("default run: err=%v scanned=%+v, want one host scan", err, scanned)
	}
}

// TestScannerCommandTargetsArchitecture verifies the scanner process is told
// which architecture and build tags to load packages for, and that the host
// default is left alone when no architecture is named.
func TestScannerCommandTargetsArchitecture(t *testing.T) {
	cmd := scannerCommand(context.Background(), "/tmp/govulncheck", target{arch: "arm64", tags: "wintun_embed"}, []string{"PATH=/bin", "GOARCH=amd64"})
	args := strings.Join(cmd.Args, " ")
	if args != "/tmp/govulncheck -format json -tags wintun_embed ./..." {
		t.Fatalf("args = %q", args)
	}
	env := strings.Join(cmd.Env, " ")
	if !strings.Contains(env, "GOWORK=off") || !strings.HasSuffix(env, "GOARCH=arm64") {
		t.Fatalf("env = %q, want GOWORK=off and a final GOARCH=arm64", env)
	}
	host := scannerCommand(context.Background(), "/tmp/govulncheck", target{}, []string{"PATH=/bin"})
	if strings.Contains(strings.Join(host.Env, " "), "GOARCH=") || strings.Contains(strings.Join(host.Args, " "), "-tags") {
		t.Fatalf("host scan must not set GOARCH or tags: %v %v", host.Env, host.Args)
	}
}

// TestInstallEnvDropsCrossCompileSettings verifies the scanner itself is built
// for the machine running the gate, whatever target the job has exported.
func TestInstallEnvDropsCrossCompileSettings(t *testing.T) {
	env := installEnv([]string{"PATH=/bin", "GOOS=linux", "GOARCH=arm64", "GOFLAGS=-tags=x", "CGO_ENABLED=0"}, "/tmp/bin")
	joined := strings.Join(env, " ")
	if strings.Contains(joined, "GOOS=") || strings.Contains(joined, "GOARCH=") || strings.Contains(joined, "GOFLAGS=") {
		t.Fatalf("install env keeps target settings: %q", joined)
	}
	if !strings.Contains(joined, "GOBIN=/tmp/bin") || !strings.Contains(joined, "PATH=/bin") {
		t.Fatalf("install env = %q", joined)
	}
}

// TestHelperProcessSleeps is not a test. It is the slow child process for
// TestRunBoundedStopsAStalledCommand, started from this same test binary.
func TestHelperProcessSleeps(t *testing.T) {
	if os.Getenv("VULNGATE_TEST_SLEEP") != "1" {
		return
	}
	time.Sleep(30 * time.Second)
}

// TestRunBoundedStopsAStalledCommand verifies a command that does not finish
// is stopped at the deadline and reported as a timeout, so a stalled install
// or scan fails the release job instead of hanging it.
func TestRunBoundedStopsAStalledCommand(t *testing.T) {
	started := time.Now()
	_, err := runBounded(200*time.Millisecond, "the stalled step", func(ctx context.Context) *exec.Cmd {
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=TestHelperProcessSleeps")
		cmd.Env = append(os.Environ(), "VULNGATE_TEST_SLEEP=1")
		return cmd
	})
	if err == nil || !strings.Contains(err.Error(), "the stalled step timed out after 200ms") {
		t.Fatalf("err = %v, want a timeout naming the step", err)
	}
	if elapsed := time.Since(started); elapsed > 10*time.Second {
		t.Fatalf("the stalled command ran for %s", elapsed)
	}
}

// TestRunBoundedReturnsOutput verifies a command that finishes in time is
// unaffected by the deadline.
func TestRunBoundedReturnsOutput(t *testing.T) {
	out, err := runBounded(time.Minute, "go version", func(ctx context.Context) *exec.Cmd {
		return exec.CommandContext(ctx, "go", "version")
	})
	if err != nil || !strings.HasPrefix(string(out), "go version") {
		t.Fatalf("out = %q err = %v", out, err)
	}
}
