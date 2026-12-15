package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// sampleModules is `go list -m -json all` output (a stream of objects, not an
// array) for a module whose selected graph has: a dependency replaced by a
// fork (selected at v1.6.0, above the v1.5.0 the main module requires), one
// replaced by a local directory, one replaced by another version of itself,
// and one whose go.mod replacement names a version the graph does not select,
// so go list reports no replacement for it.
const sampleModules = `{
	"Path": "example.com/app",
	"Main": true,
	"Dir": "/src/app",
	"GoMod": "/src/app/go.mod",
	"GoVersion": "1.27.4"
}
{
	"Path": "example.com/upstream",
	"Version": "v1.6.0",
	"Replace": {
		"Path": "example.com/fork",
		"Version": "v0.0.0-20261102181017-b7da3bc145a1",
		"Time": "2026-11-02T18:10:17Z"
	}
}
{
	"Path": "example.com/local",
	"Version": "v0.1.0",
	"Replace": {
		"Path": "../local",
		"Dir": "/src/local"
	}
}
{
	"Path": "example.com/pinned",
	"Version": "v1.0.0",
	"Replace": {
		"Path": "example.com/pinned",
		"Version": "v1.0.1"
	}
}
{
	"Path": "example.com/versioned",
	"Version": "v1.2.0",
	"Indirect": true
}
`

// advisoryDatabase is a vulnerability database held in memory, keyed by the
// path a lookup asks for.
type advisoryDatabase map[string]string

// fetch returns the stored document for path, or an error when there is none.
func (db advisoryDatabase) fetch(path string) ([]byte, error) {
	body, ok := db[path]
	if !ok {
		return nil, fmt.Errorf("no such document %s", path)
	}
	return []byte(body), nil
}

// serve answers database requests from db over HTTP, the way vuln.go.dev
// does, and 404 for anything else.
func (db advisoryDatabase) serve(w http.ResponseWriter, r *http.Request) {
	body, ok := db[strings.TrimPrefix(r.URL.Path, "/")]
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(body))
}

// sampleDatabase holds advisories for the upstream module and for the module
// whose replacement is not selected:
//   - GO-2026-0600 affects upstream v1.6.0 only (fixed in v1.6.1), so it is
//     found only when the selected version, not the required one, is checked;
//   - GO-2026-0100 was fixed in upstream v1.2.0, before either version;
//   - GO-2026-0700 affects example.com/versioned v1.2.0, which is not a fork
//     in the selected graph and must not be reported.
var sampleDatabase = advisoryDatabase{
	"index/modules.json": `[
	  {"path": "example.com/other", "vulns": [{"id": "GO-2026-0500"}]},
	  {"path": "example.com/upstream", "vulns": [{"id": "GO-2026-0600"}, {"id": "GO-2026-0100"}]},
	  {"path": "example.com/versioned", "vulns": [{"id": "GO-2026-0700"}]}
	]`,
	"ID/GO-2026-0600.json": `{"id": "GO-2026-0600", "affected": [{"package": {"name": "example.com/upstream", "ecosystem": "Go"},
	  "ranges": [{"type": "SEMVER", "events": [{"introduced": "1.6.0"}, {"fixed": "1.6.1"}]}]}]}`,
	"ID/GO-2026-0100.json": `{"id": "GO-2026-0100", "affected": [{"package": {"name": "example.com/upstream", "ecosystem": "Go"},
	  "ranges": [{"type": "SEMVER", "events": [{"introduced": "1.0.0"}, {"fixed": "1.2.0"}]}]}]}`,
	"ID/GO-2026-0700.json": `{"id": "GO-2026-0700", "affected": [{"package": {"name": "example.com/versioned", "ecosystem": "Go"},
	  "ranges": [{"type": "SEMVER", "events": [{"introduced": "0"}]}]}]}`,
}

// TestForkedModulesReadsTheSelectedGraph verifies only a dependency whose
// active replacement is a different module counts as a fork, and that it
// carries the version the build selects.
func TestForkedModulesReadsTheSelectedGraph(t *testing.T) {
	forks, err := forkedModules([]byte(sampleModules))
	if err != nil {
		t.Fatalf("forkedModules: %v", err)
	}
	want := fork{Upstream: "example.com/upstream", Version: "v1.6.0", Replacement: "example.com/fork", ReplacementVersion: "v0.0.0-20261102181017-b7da3bc145a1"}
	if len(forks) != 1 || forks[0] != want {
		t.Fatalf("forks = %+v, want only %+v", forks, want)
	}
}

// TestForkedModulesRefusesBrokenInput verifies output that is not go list's
// JSON stream, or lists no module, is an error rather than "no forks".
func TestForkedModulesRefusesBrokenInput(t *testing.T) {
	for name, input := range map[string]string{
		"truncated": `{"Path": "example.com/app", "Main": true}` + "\n" + `{"Path": "example.com/upstream", "Replace": {`,
		"not json":  "go: updates to go.mod needed; to update it:\n\tgo mod tidy\n",
		"empty":     "",
	} {
		if _, err := forkedModules([]byte(input)); err == nil {
			t.Fatalf("%s: forkedModules accepted %q", name, input)
		}
	}
}

// TestForkAdvisoriesChecksTheSelectedVersion verifies an upstream advisory
// that affects the selected version is reported for the fork, one fixed
// before it is not, and an advisory for a module that is not a fork is never
// looked at.
func TestForkAdvisoriesChecksTheSelectedVersion(t *testing.T) {
	forks, err := forkedModules([]byte(sampleModules))
	if err != nil {
		t.Fatal(err)
	}
	found, err := forkAdvisories(forks, sampleDatabase.fetch)
	if err != nil {
		t.Fatalf("forkAdvisories: %v", err)
	}
	if len(found) != 1 || found[0].ID != "GO-2026-0600" || found[0].Module != "example.com/upstream" || found[0].Version != "v1.6.0" || found[0].Fixed != "v1.6.1" {
		t.Fatalf("advisories = %+v, want only GO-2026-0600 for upstream v1.6.0, fixed in v1.6.1", found)
	}
	forks[0].Version = "v1.5.0"
	if found, err := forkAdvisories(forks, sampleDatabase.fetch); err != nil || len(found) != 0 {
		t.Fatalf("a fork selected at a version the advisory does not affect: found=%+v err=%v", found, err)
	}
}

// TestForkAdvisoriesFailsWhenTheDatabaseCannotBeRead verifies a lookup that
// fails, or an index that is empty or not JSON, is an error. No answer must
// not read as "no advisories".
func TestForkAdvisoriesFailsWhenTheDatabaseCannotBeRead(t *testing.T) {
	forks, _ := forkedModules([]byte(sampleModules))
	for name, db := range map[string]advisoryDatabase{
		"nothing served":      {},
		"empty index":         {"index/modules.json": `[]`},
		"index not json":      {"index/modules.json": `<html>maintenance</html>`},
		"advisory not served": {"index/modules.json": sampleDatabase["index/modules.json"]},
	} {
		if _, err := forkAdvisories(forks, db.fetch); err == nil {
			t.Fatalf("%s: a database that cannot be read passed as no advisories", name)
		}
	}
}

// TestHTTPDatabaseFailureBlocks verifies a database that answers with an HTTP
// error fails the fork check, naming the status, and that a working one is
// read over HTTP.
func TestHTTPDatabaseFailureBlocks(t *testing.T) {
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "upstream unavailable", http.StatusServiceUnavailable)
	}))
	defer down.Close()
	forks, _ := forkedModules([]byte(sampleModules))
	_, err := forkAdvisories(forks, httpDatabase(down.URL))
	if err == nil || !strings.Contains(err.Error(), "503") {
		t.Fatalf("err = %v, want the 503 from the database", err)
	}
	up := httptest.NewServer(http.HandlerFunc(sampleDatabase.serve))
	defer up.Close()
	found, err := forkAdvisories(forks, httpDatabase(up.URL))
	if err != nil || len(found) != 1 || found[0].ID != "GO-2026-0600" {
		t.Fatalf("found=%+v err=%v, want GO-2026-0600 read over HTTP", found, err)
	}
}

// TestRunBlocksOnAnUpstreamAdvisoryForAFork verifies the gate fails when a
// fork's upstream has an advisory nobody accepted, although the scan itself
// reports nothing, passes once the advisory is accepted with a date, and
// fails when the fork check itself fails.
func TestRunBlocksOnAnUpstreamAdvisoryForAFork(t *testing.T) {
	scan := func(target) ([]byte, error) { return reportWith([]string{appRoot}), nil }
	now := fixedClock(time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC))
	forkCheck := func() ([]reachable, error) {
		forks, err := forkedModules([]byte(sampleModules))
		if err != nil {
			return nil, err
		}
		return forkAdvisories(forks, sampleDatabase.fetch)
	}
	opts := options{allowFile: writeAllowFile(t, ""), packages: []string{"./cmd/server"}, forks: forkCheck}
	if err := run(opts, scan, listOf(appRoot), now); err == nil || !strings.Contains(err.Error(), "1 reachable") {
		t.Fatalf("err = %v, want the fork's upstream advisory to block", err)
	}
	opts.allowFile = writeAllowFile(t, "GO-2026-0600 2027-01-15 the fork carries the upstream fix\n")
	if err := run(opts, scan, listOf(appRoot), now); err != nil {
		t.Fatalf("an accepted fork advisory blocked the gate: %v", err)
	}
	opts.forks = func() ([]reachable, error) {
		forks, _ := forkedModules([]byte(sampleModules))
		return forkAdvisories(forks, advisoryDatabase{}.fetch)
	}
	if err := run(opts, scan, listOf(appRoot), now); err == nil {
		t.Fatal("a fork check that could not read the database passed the gate")
	}
}

// TestListModulesCommandReadsTheSelectedGraph verifies the fork check asks go
// for the selected module graph in module mode.
func TestListModulesCommandReadsTheSelectedGraph(t *testing.T) {
	cmd := listModulesCommand(t.Context(), []string{"PATH=/bin"})
	if got := strings.Join(cmd.Args[1:], " "); got != "list -m -e=false -json all" {
		t.Fatalf("args = %q", got)
	}
	if !strings.Contains(strings.Join(cmd.Env, " "), "GOWORK=off") {
		t.Fatalf("env = %v, want GOWORK=off", cmd.Env)
	}
}

// proxyModule is one module version served by a file proxy.
type proxyModule struct {
	path, version, goMod string
}

// writeFileProxy lays out a GOPROXY=file:// directory serving the go.mod of
// each module version, which is all `go list -m` needs, and returns its URL.
func writeFileProxy(t *testing.T, modules []proxyModule) string {
	t.Helper()
	dir := t.TempDir()
	versions := map[string][]string{}
	for _, m := range modules {
		base := filepath.Join(dir, filepath.FromSlash(m.path), "@v")
		if err := os.MkdirAll(base, 0o755); err != nil {
			t.Fatal(err)
		}
		info := fmt.Sprintf(`{"Version":%q,"Time":"2026-11-02T18:10:17Z"}`, m.version)
		if err := os.WriteFile(filepath.Join(base, m.version+".info"), []byte(info), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(base, m.version+".mod"), []byte(m.goMod), 0o600); err != nil {
			t.Fatal(err)
		}
		versions[m.path] = append(versions[m.path], m.version)
	}
	for path, list := range versions {
		if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(path), "@v", "list"), []byte(strings.Join(list, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return "file://" + filepath.ToSlash(dir)
}

// TestLiveForkCheckUsesTheSelectedModuleGraph runs the real fork check on a
// module built offline against a file proxy and a local database:
//   - go.mod requires upstream v1.5.0, but a dependency raises it to v1.6.0,
//     and only v1.6.0 has an advisory: it must be reported;
//   - go.mod replaces example.com/versioned only at v0.9.0, while v1.2.0 is
//     selected, so the replacement is inactive and its advisory must not be
//     reported, although go.mod names a fork for it.
func TestLiveForkCheckUsesTheSelectedModuleGraph(t *testing.T) {
	proxy := writeFileProxy(t, []proxyModule{
		{"example.com/lib", "v1.0.0", "module example.com/lib\n\ngo 1.21\n\nrequire example.com/upstream v1.6.0\n"},
		{"example.com/fork", "v0.1.0", "module example.com/upstream\n\ngo 1.21\n"},
		{"example.com/versioned", "v1.2.0", "module example.com/versioned\n\ngo 1.21\n"},
	})
	app := writeModule(t, map[string]string{
		"go.mod": "module example.com/app\n\ngo 1.27\n\n" +
			"require (\n\texample.com/upstream v1.5.0\n\texample.com/lib v1.0.0\n\texample.com/versioned v1.2.0\n)\n\n" +
			"replace example.com/upstream => example.com/fork v0.1.0\n\n" +
			"replace example.com/versioned v0.9.0 => example.com/otherfork v0.1.0\n",
		"main.go": "package main\n\nfunc main() {}\n",
	})
	db := httptest.NewServer(http.HandlerFunc(sampleDatabase.serve))
	defer db.Close()
	t.Chdir(app)
	t.Setenv("GOPROXY", proxy)
	t.Setenv("GOSUMDB", "off")
	t.Setenv("GONOSUMDB", "")
	t.Setenv("GOFLAGS", "-mod=mod -modcacherw")
	t.Setenv("GOMODCACHE", t.TempDir())
	t.Setenv("GOVULNDB", db.URL)
	found, err := liveForkCheck()()
	if err != nil {
		t.Fatalf("liveForkCheck: %v", err)
	}
	if len(found) != 1 || found[0].ID != "GO-2026-0600" || found[0].Version != "v1.6.0" {
		t.Fatalf("found = %+v, want only GO-2026-0600 for the selected upstream v1.6.0", found)
	}
}

// TestLiveForkCheckFailsWhenTheDatabaseIsDown verifies the real fork check
// fails when the database named by GOVULNDB answers with an error, so a
// database outage blocks the release instead of passing it.
func TestLiveForkCheckFailsWhenTheDatabaseIsDown(t *testing.T) {
	proxy := writeFileProxy(t, []proxyModule{
		{"example.com/fork", "v0.1.0", "module example.com/upstream\n\ngo 1.21\n"},
	})
	app := writeModule(t, map[string]string{
		"go.mod":  "module example.com/app\n\ngo 1.27\n\nrequire example.com/upstream v1.6.0\n\nreplace example.com/upstream => example.com/fork v0.1.0\n",
		"main.go": "package main\n\nfunc main() {}\n",
	})
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer down.Close()
	t.Chdir(app)
	t.Setenv("GOPROXY", proxy)
	t.Setenv("GOSUMDB", "off")
	t.Setenv("GOFLAGS", "-mod=mod -modcacherw")
	t.Setenv("GOMODCACHE", t.TempDir())
	t.Setenv("GOVULNDB", down.URL)
	if _, err := liveForkCheck()(); err == nil || !strings.Contains(err.Error(), "503") {
		t.Fatalf("err = %v, want the database outage to fail the check", err)
	}
}

// TestLiveForkCheckFailsWhenTheGraphCannotLoad verifies the module graph is
// listed strictly: when Go cannot load every module (here one the proxy does
// not serve), the check fails instead of reading the modules it could list.
func TestLiveForkCheckFailsWhenTheGraphCannotLoad(t *testing.T) {
	proxy := writeFileProxy(t, []proxyModule{
		{"example.com/fork", "v0.1.0", "module example.com/upstream\n\ngo 1.21\n"},
	})
	app := writeModule(t, map[string]string{
		"go.mod": "module example.com/app\n\ngo 1.27\n\n" +
			"require (\n\texample.com/upstream v1.6.0\n\texample.com/missing v1.0.0\n)\n\n" +
			"replace example.com/upstream => example.com/fork v0.1.0\n",
		"main.go": "package main\n\nfunc main() {}\n",
	})
	db := httptest.NewServer(http.HandlerFunc(sampleDatabase.serve))
	defer db.Close()
	t.Chdir(app)
	t.Setenv("GOPROXY", proxy)
	t.Setenv("GOSUMDB", "off")
	t.Setenv("GOFLAGS", "-mod=mod -modcacherw")
	t.Setenv("GOMODCACHE", t.TempDir())
	t.Setenv("GOVULNDB", db.URL)
	if _, err := liveForkCheck()(); err == nil || !strings.Contains(err.Error(), "list the module graph") {
		t.Fatalf("err = %v, want an incomplete module graph to fail the check", err)
	}
}

// TestPositiveControlWithForkCheckStillBlocks runs the whole command, fork
// check included, on the reachable fixture. This module has no fork, so the
// fork check reads only the local module graph, and the fixture's advisory
// must still block.
func TestPositiveControlWithForkCheckStillBlocks(t *testing.T) {
	t.Setenv("GOVULNDB", "http://127.0.0.1:1")
	err := execute([]string{"-allow", "testdata/emptyallow.txt", "-json", "testdata/reachable.json"}, fixedClock(time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)))
	if err == nil || !strings.Contains(err.Error(), "1 reachable") {
		t.Fatalf("err = %v, want the fixture's reachable advisory to block", err)
	}
}

// upstreamDatabase is a database whose index lists one advisory for
// example.com/upstream, served as advisory.
func upstreamDatabase(advisory string) advisoryDatabase {
	return advisoryDatabase{
		"index/modules.json":   `[{"path": "example.com/upstream", "vulns": [{"id": "GO-2026-0900"}]}]`,
		"ID/GO-2026-0900.json": advisory,
	}
}

// forkRun runs the gate with a clean scan, an empty allow file and the fork
// check of sampleModules against db, and returns its result.
func forkRun(t *testing.T, db advisoryDatabase) error {
	t.Helper()
	scan := func(target) ([]byte, error) { return reportWith([]string{appRoot}), nil }
	check := func() ([]reachable, error) {
		forks, err := forkedModules([]byte(sampleModules))
		if err != nil {
			return nil, err
		}
		return forkAdvisories(forks, db.fetch)
	}
	opts := options{allowFile: writeAllowFile(t, ""), packages: []string{"./cmd/server"}, forks: check}
	return run(opts, scan, listOf(appRoot), fixedClock(time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)))
}

// TestForkAdvisoryRangesFollowTheScanner verifies the affected versions are
// read as the pinned govulncheck reads them (internal/semver/affects.go): an
// entry with no ranges, with no SEMVER range, or with a SEMVER range with no
// events affects every version, and events are sorted before they are read.
// Each case is a versioned fork run against an empty allow file.
func TestForkAdvisoryRangesFollowTheScanner(t *testing.T) {
	entry := func(ranges string) string {
		return `{"id": "GO-2026-0900", "affected": [{"package": {"name": "example.com/upstream", "ecosystem": "Go"}` + ranges + `}]}`
	}
	for name, ranges := range map[string]string{
		"no ranges":           ``,
		"no SEMVER range":     `, "ranges": [{"type": "ECOSYSTEM", "events": [{"introduced": "0"}]}]`,
		"SEMVER, no events":   `, "ranges": [{"type": "SEMVER"}]`,
		"events out of order": `, "ranges": [{"type": "SEMVER", "events": [{"introduced": "1.5.0"}, {"introduced": "0"}, {"fixed": "1.2.0"}]}]`,
	} {
		if err := forkRun(t, upstreamDatabase(entry(ranges))); err == nil || !strings.Contains(err.Error(), "1 reachable") {
			t.Fatalf("%s: err = %v, want the advisory to block the fork at v1.6.0", name, err)
		}
	}
	fixed := entry(`, "ranges": [{"type": "SEMVER", "events": [{"fixed": "1.6.0"}, {"introduced": "0"}]}]`)
	if err := forkRun(t, upstreamDatabase(fixed)); err != nil {
		t.Fatalf("an advisory fixed at the selected version blocked: %v", err)
	}
}

// TestWithdrawnForkAdvisoryIsSkipped verifies an advisory withdrawn before
// now is ignored, as the scanner ignores it, while an active one still blocks.
func TestWithdrawnForkAdvisoryIsSkipped(t *testing.T) {
	db := advisoryDatabase{
		"index/modules.json": `[{"path": "example.com/upstream", "vulns": [{"id": "GO-2026-0901"}, {"id": "GO-2026-0902"}]}]`,
		"ID/GO-2026-0901.json": `{"id": "GO-2026-0901", "withdrawn": "2026-01-02T00:00:00Z",
		  "affected": [{"package": {"name": "example.com/upstream"}}]}`,
		"ID/GO-2026-0902.json": `{"id": "GO-2026-0902", "affected": [{"package": {"name": "example.com/upstream"}}]}`,
	}
	forks, _ := forkedModules([]byte(sampleModules))
	found, err := forkAdvisories(forks, db.fetch)
	if err != nil || len(found) != 1 || found[0].ID != "GO-2026-0902" {
		t.Fatalf("found=%+v err=%v, want only the active GO-2026-0902", found, err)
	}
}

// TestForkAdvisoriesRefuseUnusableDocuments verifies database documents that
// are valid JSON but cannot be used are errors, never "does not apply": an
// index that is null, empty or has a record without a path, and an advisory
// that is null, has no or another ID, or has no affected entry for the
// indexed upstream module. A module record with a missing, null or empty
// advisory list is an error too: the index lists only modules with advisories.
// So is a SEMVER event that is null, empty, of two kinds, or not a version.
func TestForkAdvisoriesRefuseUnusableDocuments(t *testing.T) {
	forks, _ := forkedModules([]byte(sampleModules))
	index := `[{"path": "example.com/upstream", "vulns": [{"id": "GO-2026-0900"}]}]`
	for name, db := range map[string]advisoryDatabase{
		"null index":             {"index/modules.json": `null`},
		"index of empty":         {"index/modules.json": `[{}]`},
		"record without path":    {"index/modules.json": `[{"path": "", "vulns": [{"id": "GO-2026-0900"}]}]`},
		"null advisory":          upstreamDatabase(`null`),
		"advisory without id":    upstreamDatabase(`{"affected": [{"package": {"name": "example.com/upstream"}}]}`),
		"another advisory":       upstreamDatabase(`{"id": "GO-2026-0999", "affected": [{"package": {"name": "example.com/upstream"}}]}`),
		"no affected":            upstreamDatabase(`{"id": "GO-2026-0900"}`),
		"other module only":      upstreamDatabase(`{"id": "GO-2026-0900", "affected": [{"package": {"name": "example.com/other"}}]}`),
		"index id empty":         {"index/modules.json": strings.Replace(index, "GO-2026-0900", "", 1)},
		"vulns missing":          {"index/modules.json": `[{"path": "example.com/upstream"}]`},
		"null event":             upstreamDatabase(`{"id": "GO-2026-0900", "affected": [{"package": {"name": "example.com/upstream"}, "ranges": [{"type": "SEMVER", "events": [null]}]}]}`),
		"empty event":            upstreamDatabase(`{"id": "GO-2026-0900", "affected": [{"package": {"name": "example.com/upstream"}, "ranges": [{"type": "SEMVER", "events": [{"introduced": "0"}, {}]}]}]}`),
		"empty version":          upstreamDatabase(`{"id": "GO-2026-0900", "affected": [{"package": {"name": "example.com/upstream"}, "ranges": [{"type": "SEMVER", "events": [{"introduced": ""}]}]}]}`),
		"not a version":          upstreamDatabase(`{"id": "GO-2026-0900", "affected": [{"package": {"name": "example.com/upstream"}, "ranges": [{"type": "SEMVER", "events": [{"introduced": "0"}, {"fixed": "soon"}]}]}]}`),
		"two kinds in one event": upstreamDatabase(`{"id": "GO-2026-0900", "affected": [{"package": {"name": "example.com/upstream"}, "ranges": [{"type": "SEMVER", "events": [{"introduced": "1.0.0", "fixed": "1.1.0"}]}]}]}`),
		"vulns null":             {"index/modules.json": `[{"path": "example.com/upstream", "vulns": null}]`},
		"vulns empty":            {"index/modules.json": `[{"path": "example.com/upstream", "vulns": []}]`},
	} {
		if found, err := forkAdvisories(forks, db.fetch); err == nil {
			t.Fatalf("%s: an unusable database document passed with %+v", name, found)
		}
	}
}

// TestForkedModulesRefusesErrorRecords verifies a module record without a
// path, or a record or replacement go list marked with an error, fails the
// read instead of counting toward a clean graph.
func TestForkedModulesRefusesErrorRecords(t *testing.T) {
	for name, input := range map[string]string{
		"empty object":      `{"Path": "example.com/app", "Main": true}` + "\n{}\n",
		"null":              `{"Path": "example.com/app", "Main": true}` + "\nnull\n",
		"module error":      `{"Path": "example.com/missing", "Version": "v1.0.0", "Error": {"Err": "not found"}}`,
		"replacement error": `{"Path": "example.com/upstream", "Version": "v1.6.0", "Replace": {"Path": "example.com/fork", "Version": "v0.1.0", "Error": {"Err": "not found"}}}`,
	} {
		if _, err := forkedModules([]byte(input)); err == nil {
			t.Fatalf("%s: forkedModules accepted %q", name, input)
		}
	}
}

// TestLiveForkCheckIgnoresAnInheritedErrorFlag verifies the module listing
// stays strict when GOFLAGS asks go list to tolerate errors.
func TestLiveForkCheckIgnoresAnInheritedErrorFlag(t *testing.T) {
	proxy := writeFileProxy(t, []proxyModule{{"example.com/fork", "v0.1.0", "module example.com/upstream\n\ngo 1.21\n"}})
	app := writeModule(t, map[string]string{
		"go.mod": "module example.com/app\n\ngo 1.27\n\nrequire (\n\texample.com/upstream v1.6.0\n\texample.com/missing v1.0.0\n)\n\n" +
			"replace example.com/upstream => example.com/fork v0.1.0\n",
		"main.go": "package main\n\nfunc main() {}\n",
	})
	db := httptest.NewServer(http.HandlerFunc(sampleDatabase.serve))
	defer db.Close()
	t.Chdir(app)
	t.Setenv("GOPROXY", proxy)
	t.Setenv("GOSUMDB", "off")
	t.Setenv("GOFLAGS", "-e -mod=mod -modcacherw")
	t.Setenv("GOMODCACHE", t.TempDir())
	t.Setenv("GOVULNDB", db.URL)
	if _, err := liveForkCheck()(); err == nil || !strings.Contains(err.Error(), "list the module graph") {
		t.Fatalf("err = %v, want GOFLAGS=-e not to make the listing tolerate a missing module", err)
	}
}

// TestScannerReadsTheForkCheckDatabase verifies the scanner is given the
// database the fork check reads, so both halves of a run see the same one.
func TestScannerReadsTheForkCheckDatabase(t *testing.T) {
	t.Setenv("GOVULNDB", "https://mirror.example.com/vulndb/")
	cmd := scannerCommand(t.Context(), "govulncheck", target{}, []string{"./..."}, nil)
	if got := strings.Join(cmd.Args[1:], " "); !strings.Contains(got, "-db https://mirror.example.com/vulndb") || databaseBase() != "https://mirror.example.com/vulndb" {
		t.Fatalf("args = %q, base = %q, want the fork check's database passed with -db", got, databaseBase())
	}
	t.Setenv("GOVULNDB", "")
	if databaseBase() != "https://vuln.go.dev" {
		t.Fatalf("base = %q, want the public database by default", databaseBase())
	}
}

// TestForksFlagTurnsTheForkCheckOff verifies -forks=false runs no fork check,
// for the scans of a leg after the one that checked the module graph, and
// that the check is on by default.
func TestForksFlagTurnsTheForkCheckOff(t *testing.T) {
	on, err := parseArgs([]string{"-allow", "a.txt", "./..."})
	if err != nil || !on.checkForks {
		t.Fatalf("opts=%+v err=%v, want the fork check on by default", on, err)
	}
	off, err := parseArgs([]string{"-allow", "a.txt", "-forks=false", "./..."})
	if err != nil || off.checkForks {
		t.Fatalf("opts=%+v err=%v, want -forks=false to turn it off", off, err)
	}
}
