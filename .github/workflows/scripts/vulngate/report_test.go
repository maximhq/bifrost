package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// selfPackage is the import path `go list ./...` reports for this module, so
// the fixture reports under testdata name the roots a scan of it would.
const selfPackage = "github.com/maximhq/bifrost/tools/vulngate"

// appRoot is the root package the synthetic reports in this file were scanned
// from.
const appRoot = "example.com/app/cmd/server"

// sampleReport is a synthetic govulncheck JSON stream in the order the scanner
// writes it: config, progress, the SBOM record with the roots, then osv and
// finding records. GO-2026-0001 is reported at module, package and function
// level; GO-2026-0002 only at module level.
const sampleReport = `
{"config":{"protocol_version":"v1.0.0","scanner_name":"govulncheck","scan_level":"symbol","scan_mode":"source"}}
{"progress":{"message":"Scanning your code and 312 packages across 41 dependent modules for known vulnerabilities..."}}
{"SBOM":{"go_version":"go1.27.4","modules":[{"path":"example.com/app"},{"path":"example.com/dep","version":"v1.2.2"}],"roots":["example.com/app/cmd/server"]}}
{"osv":{"id":"GO-2026-0001"}}
{"finding":{"osv":"GO-2026-0001","fixed_version":"v1.2.7","trace":[{"module":"example.com/dep","version":"v1.2.2"}]}}
{"finding":{"osv":"GO-2026-0001","fixed_version":"v1.2.7","trace":[{"module":"example.com/dep","version":"v1.2.2","package":"example.com/dep"}]}}
{"finding":{"osv":"GO-2026-0001","fixed_version":"v1.2.7","trace":[{"module":"example.com/dep","version":"v1.2.2","package":"example.com/dep","function":"Decode"},{"module":"example.com/app","package":"example.com/app/cmd/server","function":"main"}]}}
{"finding":{"osv":"GO-2026-0001","fixed_version":"v1.2.7","trace":[{"module":"example.com/dep","version":"v1.2.2","package":"example.com/dep","function":"Decode"},{"module":"example.com/app","package":"example.com/app/cmd/server","function":"other"}]}}
{"finding":{"osv":"GO-2026-0002","fixed_version":"v0.62.0","trace":[{"module":"example.com/unreached","version":"v0.61.0"}]}}
`

// reportWith builds a symbol-level source report scanned from roots that
// reaches the given advisories.
func reportWith(roots []string, ids ...string) []byte {
	var b strings.Builder
	b.WriteString(`{"config":{"scanner_name":"govulncheck","scan_level":"symbol","scan_mode":"source"}}` + "\n")
	b.WriteString(`{"SBOM":{"go_version":"go1.27.4","roots":["` + strings.Join(roots, `","`) + `"]}}` + "\n")
	for _, id := range ids {
		b.WriteString(`{"finding":{"osv":"` + id + `","trace":[{"module":"example.com/dep","version":"v1.0.0","package":"example.com/dep","function":"Decode"}]}}` + "\n")
	}
	return []byte(b.String())
}

// writeAllowFile writes an allow file for a test and returns its path.
func writeAllowFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "vulnallow.txt")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// listOf returns a lister that reports the same root packages for every
// target, as go list does when nothing in the module depends on GOARCH.
func listOf(roots ...string) lister {
	return func(target) ([]string, error) { return roots, nil }
}

// fixedClock returns a clock that always reads at.
func fixedClock(at time.Time) func() time.Time {
	return func() time.Time { return at }
}

// TestParseReportKeepsOnlyReachableAdvisories verifies an advisory counts only
// when a vulnerable function is reached, and is reported once with its
// symbols deduplicated.
func TestParseReportKeepsOnlyReachableAdvisories(t *testing.T) {
	found, err := parseReport(strings.NewReader(sampleReport), []string{appRoot})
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

// TestParseReportRequiresRoots verifies a report without the SBOM record, or
// with an SBOM record that names no root, is refused. Without roots nothing
// shows which packages were loaded, and "no findings" proves nothing.
func TestParseReportRequiresRoots(t *testing.T) {
	for name, report := range map[string]string{
		"no SBOM record": `{"config":{"scanner_name":"govulncheck","scan_level":"symbol"}}`,
		"empty roots":    `{"config":{"scanner_name":"govulncheck"}}` + "\n" + `{"SBOM":{"go_version":"go1.27.4","roots":[]}}`,
	} {
		_, err := parseReport(strings.NewReader(report), []string{appRoot})
		if err == nil || !strings.Contains(err.Error(), "no roots") {
			t.Fatalf("%s: err = %v, want a refusal naming the missing roots", name, err)
		}
	}
}

// TestParseReportRejectsRootsThatDifferFromGoList verifies the roots the
// scanner loaded must be exactly the packages go list resolves for the same
// patterns and settings: a missing package, an extra one and a different one
// are all refused, and the error names both sets.
func TestParseReportRejectsRootsThatDifferFromGoList(t *testing.T) {
	want := []string{appRoot, "example.com/app/cmd/worker"}
	for name, scanned := range map[string][]string{
		"missing a package": {appRoot},
		"an extra package":  {appRoot, "example.com/app/cmd/worker", "example.com/app/internal/x"},
		"another package":   {"example.com/other/cmd/server", "example.com/app/cmd/worker"},
	} {
		_, err := parseReport(strings.NewReader(string(reportWith(scanned))), want)
		if err == nil || !strings.Contains(err.Error(), "differ") {
			t.Fatalf("%s: err = %v, want roots that differ from go list to be refused", name, err)
		}
		if !strings.Contains(err.Error(), "example.com/app/cmd/worker") {
			t.Fatalf("%s: err = %v, want the error to name the packages", name, err)
		}
	}
}

// TestParseReportAcceptsTheSameRootsInAnyOrder verifies roots are compared as
// a set: order and repeats do not matter.
func TestParseReportAcceptsTheSameRootsInAnyOrder(t *testing.T) {
	scanned := []string{"example.com/app/cmd/worker", appRoot, appRoot}
	found, err := parseReport(strings.NewReader(string(reportWith(scanned))), []string{appRoot, "example.com/app/cmd/worker"})
	if err != nil || len(found) != 0 {
		t.Fatalf("found=%v err=%v, want a clean pass", found, err)
	}
}

// TestParseReportAcceptsCleanSymbolScan verifies a symbol-level source report
// with the right roots and no findings passes, with the level and mode stated
// or left at their defaults.
func TestParseReportAcceptsCleanSymbolScan(t *testing.T) {
	sbom := `{"SBOM":{"roots":["` + appRoot + `"]}}`
	for _, config := range []string{
		`{"config":{"scanner_name":"govulncheck","scan_level":"symbol","scan_mode":"source"}}`,
		`{"config":{"scanner_name":"govulncheck"}}`,
	} {
		found, err := parseReport(strings.NewReader(config+"\n"+sbom), []string{appRoot})
		if err != nil || len(found) != 0 {
			t.Fatalf("clean report %s: found=%v err=%v", config, found, err)
		}
	}
}

// TestParseReportRejectsBrokenReports verifies a report that is not valid
// JSON, or has no config record, fails the gate instead of passing as
// "nothing found".
func TestParseReportRejectsBrokenReports(t *testing.T) {
	for name, report := range map[string]string{
		"truncated":         `{"config":{"scanner_name":"govulncheck"}}` + "\n" + `{"finding":{"osv":"GO-1"`,
		"not json":          "govulncheck: loading packages: exit status 1\n",
		"empty":             "",
		"only a newline":    "\n",
		"no config record":  `{"progress":{"message":"Scanning"}}` + "\n" + `{"SBOM":{"roots":["` + appRoot + `"]}}`,
		"only progress":     `{"progress":{"message":"Scanning"}}`,
		"roots and nothing": `{"SBOM":{"roots":["` + appRoot + `"]}}`,
	} {
		if _, err := parseReport(strings.NewReader(report), []string{appRoot}); err == nil {
			t.Fatalf("%s: parseReport accepted the report", name)
		}
	}
}

// TestParseReportRejectsScansThatCannotShowReachability verifies a module or
// package level report, and a report made from a binary instead of source,
// are refused: they never name the function reached, so every advisory in
// them would look unreachable.
func TestParseReportRejectsScansThatCannotShowReachability(t *testing.T) {
	sbom := `{"SBOM":{"roots":["` + appRoot + `"]}}`
	finding := `{"finding":{"osv":"GO-2026-0001","trace":[{"module":"example.com/dep","version":"v1.2.2","package":"example.com/dep"}]}}`
	for _, config := range []string{
		`{"config":{"scanner_name":"govulncheck","scan_level":"package"}}`,
		`{"config":{"scanner_name":"govulncheck","scan_level":"module"}}`,
		`{"config":{"scanner_name":"govulncheck","scan_level":"symbol","scan_mode":"binary"}}`,
	} {
		if _, err := parseReport(strings.NewReader(config+"\n"+sbom+"\n"+finding), []string{appRoot}); err == nil {
			t.Fatalf("parseReport accepted %s", config)
		}
	}
}

// TestLoadAllowFile verifies the file format: comments and blank lines are
// skipped, and each entry carries an advisory ID, an expiry date and a reason.
func TestLoadAllowFile(t *testing.T) {
	path := writeAllowFile(t, "# accepted advisories\n\nGO-2026-0001 2026-12-31 waiting for upstream fix\n")
	allowed, err := loadAllowFile(path)
	if err != nil {
		t.Fatalf("loadAllowFile: %v", err)
	}
	entry, ok := allowed["GO-2026-0001"]
	if !ok || entry.Reason != "waiting for upstream fix" || entry.Expires.Format("2006-01-02") != "2026-12-31" {
		t.Fatalf("unexpected entry: %+v ok=%t", entry, ok)
	}
	if len(allowed) != 1 {
		t.Fatalf("allowed = %+v, want one entry", allowed)
	}
}

// TestLoadAllowFileAcceptsCommentsOnly verifies a policy file with comments
// and no entry accepts nothing and is not an error.
func TestLoadAllowFileAcceptsCommentsOnly(t *testing.T) {
	allowed, err := loadAllowFile(writeAllowFile(t, "# no accepted advisories\n#\n\n"))
	if err != nil || len(allowed) != 0 {
		t.Fatalf("allowed=%v err=%v, want an empty policy", allowed, err)
	}
}

// TestLoadAllowFileRefusesMalformedEntries verifies an entry without a date or
// a reason, with a date that does not parse, or listed twice is an error, so
// an exception always carries both and is never silently shadowed.
func TestLoadAllowFileRefusesMalformedEntries(t *testing.T) {
	for name, content := range map[string]string{
		"no reason":    "GO-2026-0001 2026-12-31\n",
		"no date":      "GO-2026-0001\n",
		"bad date":     "GO-2026-0001 soon because upstream\n",
		"listed twice": "GO-2026-0001 2026-12-31 one\nGO-2026-0001 2027-06-30 two\n",
	} {
		if _, err := loadAllowFile(writeAllowFile(t, content)); err == nil {
			t.Fatalf("%s: loadAllowFile accepted %q", name, content)
		}
	}
}

// TestLoadAllowFileRefusesAMissingFile verifies the policy path passed on the
// command line must exist. A mistyped path would otherwise run the gate with
// a policy nobody reviewed.
func TestLoadAllowFileRefusesAMissingFile(t *testing.T) {
	if _, err := loadAllowFile(filepath.Join(t.TempDir(), "missing.txt")); err == nil {
		t.Fatal("a missing allow file was read as an empty policy")
	}
}

// TestGateAllowanceAndExpiry verifies the three outcomes: blocked, accepted,
// and blocked again after the acceptance expired.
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

// TestRunAcceptsUntilTheExpiryDateAndBlocksTheDayAfter verifies an allow entry
// accepts its advisory through the last second of its expiry date (UTC) and
// blocks it on the following day.
func TestRunAcceptsUntilTheExpiryDateAndBlocksTheDayAfter(t *testing.T) {
	allow := writeAllowFile(t, "GO-2026-0001 2026-12-31 no fix released yet\n")
	scan := func(target) ([]byte, error) { return reportWith([]string{appRoot}, "GO-2026-0001"), nil }
	opts := options{allowFile: allow, packages: []string{"./cmd/server"}}
	lastSecond := time.Date(2026, 12, 31, 23, 59, 59, 0, time.UTC)
	if err := run(opts, scan, listOf(appRoot), fixedClock(lastSecond)); err != nil {
		t.Fatalf("on its expiry date the entry blocked: %v", err)
	}
	dayAfter := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	err := run(opts, scan, listOf(appRoot), fixedClock(dayAfter))
	if err == nil || !strings.Contains(err.Error(), "1 reachable") {
		t.Fatalf("the day after its expiry date: err = %v, want the advisory to block", err)
	}
}

// TestRunBlocksAReachableFinding verifies a reachable advisory nobody accepted
// fails the gate and the error counts it.
func TestRunBlocksAReachableFinding(t *testing.T) {
	scan := func(target) ([]byte, error) {
		return reportWith([]string{appRoot}, "GO-2026-0001", "GO-2026-0002"), nil
	}
	err := run(options{allowFile: writeAllowFile(t, "# none\n"), packages: []string{"./cmd/server"}}, scan, listOf(appRoot), fixedClock(time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)))
	if err == nil || !strings.Contains(err.Error(), "2 reachable") {
		t.Fatalf("err = %v, want two reachable advisories to block", err)
	}
}

// TestRunPassesACleanReportWithTheRightRoots verifies the gate passes when the
// scanner loaded exactly the listed packages and reached nothing.
func TestRunPassesACleanReportWithTheRightRoots(t *testing.T) {
	scan := func(target) ([]byte, error) { return reportWith([]string{appRoot}), nil }
	if err := run(options{allowFile: writeAllowFile(t, ""), packages: []string{"./cmd/server"}}, scan, listOf(appRoot), fixedClock(time.Now())); err != nil {
		t.Fatalf("a clean report failed the gate: %v", err)
	}
}

// TestRunFailsWhenTheScanLoadedOtherPackages verifies the gate fails when the
// report's roots are not the packages go list resolves for the same target.
func TestRunFailsWhenTheScanLoadedOtherPackages(t *testing.T) {
	scan := func(target) ([]byte, error) { return reportWith([]string{"example.com/app/cmd/other"}), nil }
	err := run(options{allowFile: writeAllowFile(t, ""), packages: []string{"./cmd/server"}}, scan, listOf(appRoot), fixedClock(time.Now()))
	if err == nil || !strings.Contains(err.Error(), "differ") {
		t.Fatalf("err = %v, want the scan of other packages to fail", err)
	}
}

// TestRunFailsWhenGoListFails verifies a failure to list the packages fails
// the gate: without the list the roots cannot be checked.
func TestRunFailsWhenGoListFails(t *testing.T) {
	scan := func(target) ([]byte, error) { return reportWith([]string{appRoot}), nil }
	list := func(target) ([]string, error) { return nil, errors.New("pattern ./cmd/server: directory not found") }
	err := run(options{allowFile: writeAllowFile(t, ""), packages: []string{"./cmd/server"}}, scan, list, fixedClock(time.Now()))
	if err == nil || !strings.Contains(err.Error(), "directory not found") {
		t.Fatalf("err = %v, want the go list failure", err)
	}
}

// TestRunFailsWhenTheScannerFails verifies a scanner error fails the gate.
func TestRunFailsWhenTheScannerFails(t *testing.T) {
	scan := func(target) ([]byte, error) {
		return nil, errors.New("fetching vulnerabilities: 503 Service Unavailable")
	}
	err := run(options{allowFile: writeAllowFile(t, ""), packages: []string{"./cmd/server"}}, scan, listOf(appRoot), fixedClock(time.Now()))
	if err == nil || !strings.Contains(err.Error(), "503") {
		t.Fatalf("err = %v, want the scanner failure", err)
	}
}

// TestRunReadsClockAfterScan verifies an allowance that expires while the
// scan is running is not accepted. The allowance is good through 2026-11-23.
// The scan starts at 23:59 UTC that day and ends ten minutes later, after it
// expired; only a clock read after the scan sees that.
func TestRunReadsClockAfterScan(t *testing.T) {
	clock := time.Date(2026, 11, 23, 23, 59, 0, 0, time.UTC)
	scan := func(target) ([]byte, error) {
		clock = clock.Add(10 * time.Minute)
		return reportWith([]string{appRoot}, "GO-2026-0001"), nil
	}
	allow := writeAllowFile(t, "GO-2026-0001 2026-11-23 no fix yet\n")
	if err := run(options{allowFile: allow, packages: []string{"./cmd/server"}}, scan, listOf(appRoot), func() time.Time { return clock }); err == nil {
		t.Fatal("an allowance that expired during the scan was accepted")
	}
}

// TestRunScansEveryArchitecture verifies each requested architecture is listed
// and scanned with the same tags, and that an advisory reachable on only one
// of them blocks the gate.
func TestRunScansEveryArchitecture(t *testing.T) {
	var scanned, listed []target
	scan := func(tgt target) ([]byte, error) {
		scanned = append(scanned, tgt)
		if tgt.arch == "arm64" {
			return reportWith([]string{appRoot}, "GO-2026-0009"), nil
		}
		return reportWith([]string{appRoot}), nil
	}
	list := func(tgt target) ([]string, error) {
		listed = append(listed, tgt)
		return []string{appRoot}, nil
	}
	opts := options{allowFile: writeAllowFile(t, ""), arches: []string{"amd64", "arm64"}, tags: "sqlite_static", packages: []string{"./cmd/server"}}
	if err := run(opts, scan, list, fixedClock(time.Now())); err == nil {
		t.Fatal("an advisory reachable only on arm64 passed the gate")
	}
	want := []target{{arch: "amd64", tags: "sqlite_static"}, {arch: "arm64", tags: "sqlite_static"}}
	if !slices.Equal(scanned, want) || !slices.Equal(listed, want) {
		t.Fatalf("scanned=%+v listed=%+v, want %+v for both", scanned, listed, want)
	}
	scanned = nil
	if err := run(options{allowFile: opts.allowFile, packages: opts.packages}, func(tgt target) ([]byte, error) {
		scanned = append(scanned, tgt)
		return reportWith([]string{appRoot}), nil
	}, listOf(appRoot), fixedClock(time.Now())); err != nil || len(scanned) != 1 || scanned[0].arch != "" {
		t.Fatalf("default run: err=%v scanned=%+v, want one scan for the environment's GOARCH", err, scanned)
	}
}

// TestParseArgs verifies the command line: -allow is required, packages are
// positional and default to ./..., and -goarch is a comma-separated list.
func TestParseArgs(t *testing.T) {
	opts, err := parseArgs([]string{"-allow", "../vulnallow.txt", "-tags", "netgo,osusergo,sqlite_static", "-goarch", "amd64, arm64", "./bifrost-http", "./other"})
	if err != nil {
		t.Fatalf("parseArgs: %v", err)
	}
	if opts.allowFile != "../vulnallow.txt" || opts.tags != "netgo,osusergo,sqlite_static" || opts.reportFile != "" {
		t.Fatalf("opts = %+v", opts)
	}
	if !slices.Equal(opts.arches, []string{"amd64", "arm64"}) || !slices.Equal(opts.packages, []string{"./bifrost-http", "./other"}) {
		t.Fatalf("arches=%v packages=%v", opts.arches, opts.packages)
	}
	opts, err = parseArgs([]string{"-allow", "a.txt", "-json", "report.json"})
	if err != nil || opts.reportFile != "report.json" || !slices.Equal(opts.packages, []string{"./..."}) {
		t.Fatalf("saved report: opts=%+v err=%v, want report.json and the ./... default", opts, err)
	}
	if _, err := parseArgs([]string{"./bifrost-http"}); err == nil || !strings.Contains(err.Error(), "-allow") {
		t.Fatalf("err = %v, want -allow to be required", err)
	}
	if _, err := parseArgs([]string{"-allow", "a.txt", "-nosuchflag"}); err == nil {
		t.Fatal("an unknown flag was accepted")
	}
	// Flag parsing stops at the first package, so a flag after it would be
	// read as a package pattern and silently not applied.
	if _, err := parseArgs([]string{"-allow", "a.txt", "./bifrost-http", "-tags", "sqlite_static"}); err == nil || !strings.Contains(err.Error(), "flags must come before the packages") {
		t.Fatalf("err = %v, want a flag after the packages to be refused", err)
	}
}

// TestSavedReportUsesTheGivenArchitecture verifies a saved report checked
// with one -goarch resolves its roots for that architecture, and that more
// than one architecture for one report is refused.
func TestSavedReportUsesTheGivenArchitecture(t *testing.T) {
	var listed []string
	list := func(tgt target) ([]string, error) {
		listed = append(listed, tgt.arch)
		if tgt.arch == "arm64" {
			return []string{appRoot}, nil
		}
		return []string{"example.com/app/cmd/amd64only"}, nil
	}
	scan := func(target) ([]byte, error) { return reportWith([]string{appRoot}), nil }
	opts := options{reportFile: "saved.json", allowFile: writeAllowFile(t, ""), packages: []string{"./cmd/server"}, arches: []string{"arm64"}}
	if err := run(opts, scan, list, fixedClock(time.Now())); err != nil || !slices.Equal(listed, []string{"arm64"}) {
		t.Fatalf("err = %v, listed for %v, want the arm64 roots to be used", err, listed)
	}
	if _, err := parseArgs([]string{"-allow", "a.txt", "-json", "r.json", "-goarch", "amd64,arm64"}); err == nil || !strings.Contains(err.Error(), "one -goarch") {
		t.Fatalf("err = %v, want two architectures for one saved report to be refused", err)
	}
}

// TestRunComparesASavedReportWithTheNamedPackages verifies a saved report
// given with explicit packages is checked against the packages go list
// resolves for them, so a report of other packages does not pass.
func TestRunComparesASavedReportWithTheNamedPackages(t *testing.T) {
	scan := func(target) ([]byte, error) { return reportWith([]string{"example.com/app/cmd/other"}), nil }
	opts := options{reportFile: "saved.json", allowFile: writeAllowFile(t, ""), packages: []string{"./cmd/server"}}
	if err := run(opts, scan, listOf(appRoot), fixedClock(time.Now())); err == nil || !strings.Contains(err.Error(), "differ") {
		t.Fatalf("err = %v, want a saved report of other packages to be refused", err)
	}
}

// TestListCommandMatchesTheScan verifies go list runs in module mode
// (GOWORK=off) with the target's architecture and tags and the requested
// patterns, the same way the scanner loads them.
func TestListCommandMatchesTheScan(t *testing.T) {
	cmd := listCommand(context.Background(), target{arch: "arm64", tags: "sqlite_static"}, []string{"./bifrost-http"}, []string{"PATH=/bin", "GOARCH=amd64", "GOOS=linux"})
	if got := strings.Join(cmd.Args[1:], " "); got != "list -tags sqlite_static ./bifrost-http" {
		t.Fatalf("args = %q", got)
	}
	env := strings.Join(cmd.Env, " ")
	if !strings.Contains(env, "GOWORK=off") || !strings.HasSuffix(env, "GOARCH=arm64") || !strings.Contains(env, "GOOS=linux") {
		t.Fatalf("env = %q, want GOWORK=off, the environment's GOOS and a final GOARCH=arm64", env)
	}
	host := listCommand(context.Background(), target{}, []string{"./..."}, []string{"PATH=/bin"})
	if strings.Contains(strings.Join(host.Env, " "), "GOARCH=") || slices.Contains(host.Args, "-tags") {
		t.Fatalf("a host listing must not set GOARCH or tags: %v %v", host.Env, host.Args)
	}
}

// TestParseList verifies go list output becomes the set of root packages, and
// that output naming no package is an error.
func TestParseList(t *testing.T) {
	got, err := parseList([]byte("example.com/app/cmd/server\nexample.com/app/cmd/worker\n"))
	if err != nil || !slices.Equal(got, []string{"example.com/app/cmd/server", "example.com/app/cmd/worker"}) {
		t.Fatalf("got=%v err=%v", got, err)
	}
	if _, err := parseList([]byte("\n")); err == nil {
		t.Fatal("output with no package was accepted")
	}
}

// writeModule writes a Go module with no dependencies under a temporary
// directory, from a map of relative file names to contents, and returns it.
func writeModule(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// TestLiveListerReturnsThePackagesTheBuildSelects verifies the real go list
// run returns the import paths the patterns match under the target's tags,
// in module mode even when a go.work file sits above the module.
func TestLiveListerReturnsThePackagesTheBuildSelects(t *testing.T) {
	dir := writeModule(t, map[string]string{
		"go.mod":             "module example.com/app\n\ngo 1.27\n",
		"cmd/server/main.go": "package main\n\nfunc main() {}\n",
		"cmd/tagged/main.go": "//go:build vulngatetest\n\npackage main\n\nfunc main() {}\n",
	})
	// A workspace that does not include the module would make go list fail
	// unless GOWORK=off is set.
	if err := os.WriteFile(filepath.Join(dir, "go.work"), []byte("go 1.27\n\nuse ./nothing\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	got, err := liveLister([]string{"./..."})(target{})
	if err != nil || !slices.Equal(got, []string{"example.com/app/cmd/server"}) {
		t.Fatalf("untagged: got=%v err=%v", got, err)
	}
	got, err = liveLister([]string{"./..."})(target{tags: "vulngatetest"})
	if err != nil || !slices.Equal(got, []string{"example.com/app/cmd/server", "example.com/app/cmd/tagged"}) {
		t.Fatalf("tagged: got=%v err=%v", got, err)
	}
	if _, err := liveLister([]string{"./missing"})(target{}); err == nil {
		t.Fatal("a pattern matching nothing was accepted")
	}
}

// TestRunBoundedStopsAStalledCommand verifies a command that does not finish
// is stopped at the deadline and reported as a timeout naming the step, so a
// stalled install, listing or scan fails the release job instead of hanging.
func TestRunBoundedStopsAStalledCommand(t *testing.T) {
	started := time.Now()
	_, err := runBounded(200*time.Millisecond, "the stalled step", func(ctx context.Context) *exec.Cmd {
		return exec.CommandContext(ctx, "sleep", "30")
	})
	if err == nil || !strings.Contains(err.Error(), "the stalled step timed out after 200ms") {
		t.Fatalf("err = %v, want a timeout naming the step", err)
	}
	if elapsed := time.Since(started); elapsed > 10*time.Second {
		t.Fatalf("the stalled command ran for %s", elapsed)
	}
}

// TestRunBoundedReturnsOutput verifies a command that finishes in time is
// unaffected by the deadline, and a non-zero exit is an error.
func TestRunBoundedReturnsOutput(t *testing.T) {
	out, err := runBounded(time.Minute, "go version", func(ctx context.Context) *exec.Cmd {
		return exec.CommandContext(ctx, "go", "version")
	})
	if err != nil || !strings.HasPrefix(string(out), "go version") {
		t.Fatalf("out = %q err = %v", out, err)
	}
	if _, err := runBounded(time.Minute, "false", func(ctx context.Context) *exec.Cmd {
		return exec.CommandContext(ctx, "false")
	}); err == nil {
		t.Fatal("a command that exited non-zero was reported as a success")
	}
}

// TestPositiveControlBlocksAReachableFixture runs the whole command on a saved
// report of this module that reaches an advisory, with an empty policy. It
// must fail: if it passes, the gate cannot block anything.
func TestPositiveControlBlocksAReachableFixture(t *testing.T) {
	err := execute([]string{"-allow", "testdata/emptyallow.txt", "-json", "testdata/reachable.json"}, fixedClock(time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)))
	if err == nil || !strings.Contains(err.Error(), "1 reachable") {
		t.Fatalf("err = %v, want the fixture's reachable advisory to block", err)
	}
}

// TestSavedCleanReportOfThisModulePasses runs the whole command on a saved
// clean report whose roots are this module's packages. It passes only when go
// list, run for real, agrees with the report's roots.
func TestSavedCleanReportOfThisModulePasses(t *testing.T) {
	if err := execute([]string{"-allow", "testdata/emptyallow.txt", "-json", "testdata/clean.json"}, fixedClock(time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC))); err != nil {
		t.Fatalf("a clean saved report failed the gate: %v", err)
	}
	if err := execute([]string{"-allow", "testdata/emptyallow.txt", "-json", "testdata/clean.json", "./nosuchpackage"}, fixedClock(time.Now())); err == nil {
		t.Fatal("a saved report was accepted for packages it does not cover")
	}
}
