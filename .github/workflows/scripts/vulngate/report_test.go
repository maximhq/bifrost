package main

import (
	"os"
	"path/filepath"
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
