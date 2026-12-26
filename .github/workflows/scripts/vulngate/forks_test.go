package main

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

// sampleGoMod is `go mod edit -json` output for a module that replaces one
// dependency with a fork, one with a local directory, and one with another
// version of itself.
const sampleGoMod = `{
  "Require": [
    {"Path": "example.com/upstream", "Version": "v1.5.0"},
    {"Path": "example.com/local", "Version": "v0.1.0"},
    {"Path": "example.com/pinned", "Version": "v1.0.0"}
  ],
  "Replace": [
    {"Old": {"Path": "example.com/upstream"}, "New": {"Path": "example.com/fork", "Version": "v0.0.0-20261102181017-b7da3bc145a1"}},
    {"Old": {"Path": "example.com/local"}, "New": {"Path": "../local"}},
    {"Old": {"Path": "example.com/pinned"}, "New": {"Path": "example.com/pinned", "Version": "v1.0.1"}}
  ]
}`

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

// sampleDatabase lists two advisories for the upstream module. One is fixed
// in a commit made after v1.5.0, and one was fixed before it.
var sampleDatabase = advisoryDatabase{
	"index/modules.json": `[
	  {"path": "example.com/other", "vulns": [{"id": "GO-2026-0500"}]},
	  {"path": "example.com/upstream", "vulns": [{"id": "GO-2026-0600"}, {"id": "GO-2026-0100"}]}
	]`,
	"ID/GO-2026-0600.json": `{"id": "GO-2026-0600", "affected": [{"package": {"name": "example.com/upstream", "ecosystem": "Go"},
	  "ranges": [{"type": "SEMVER", "events": [{"introduced": "0"}, {"fixed": "1.5.1-0.20261109144041-2f5b9637ea84"}]}]}]}`,
	"ID/GO-2026-0100.json": `{"id": "GO-2026-0100", "affected": [{"package": {"name": "example.com/upstream", "ecosystem": "Go"},
	  "ranges": [{"type": "SEMVER", "events": [{"introduced": "1.0.0"}, {"fixed": "1.2.0"}]}]}]}`,
}

// TestForkedModulesFindsDependenciesReplacedByAnotherModule verifies only a
// dependency replaced by a different module counts as a fork, and that it
// carries the upstream version the module requires.
func TestForkedModulesFindsDependenciesReplacedByAnotherModule(t *testing.T) {
	forks, err := forkedModules([]byte(sampleGoMod))
	if err != nil {
		t.Fatalf("forkedModules: %v", err)
	}
	if len(forks) != 1 {
		t.Fatalf("forks = %+v, want only example.com/upstream", forks)
	}
	want := fork{Upstream: "example.com/upstream", Version: "v1.5.0", Replacement: "example.com/fork", ReplacementVersion: "v0.0.0-20261102181017-b7da3bc145a1"}
	if forks[0] != want {
		t.Fatalf("fork = %+v, want %+v", forks[0], want)
	}
}

// TestForkAdvisoriesReportsWhatAffectsTheUpstreamVersion verifies an upstream
// advisory that affects the required version is reported for the fork, and
// one fixed before that version is not.
func TestForkAdvisoriesReportsWhatAffectsTheUpstreamVersion(t *testing.T) {
	forks, _ := forkedModules([]byte(sampleGoMod))
	found, err := forkAdvisories(forks, sampleDatabase.fetch)
	if err != nil {
		t.Fatalf("forkAdvisories: %v", err)
	}
	if len(found) != 1 || found[0].ID != "GO-2026-0600" {
		t.Fatalf("advisories = %+v, want only GO-2026-0600", found)
	}
	if found[0].Module != "example.com/upstream" || found[0].Version != "v1.5.0" || found[0].Fixed != "v1.5.1-0.20261109144041-2f5b9637ea84" {
		t.Fatalf("unexpected advisory: %+v", found[0])
	}
	forks[0].Version = "v1.6.0"
	if found, err := forkAdvisories(forks, sampleDatabase.fetch); err != nil || len(found) != 0 {
		t.Fatalf("a fork based on a fixed upstream version: found=%+v err=%v", found, err)
	}
}

// TestForkAdvisoriesFailsWhenTheDatabaseCannotBeRead verifies a lookup that
// fails is an error. No answer must not read as "no advisories".
func TestForkAdvisoriesFailsWhenTheDatabaseCannotBeRead(t *testing.T) {
	forks, _ := forkedModules([]byte(sampleGoMod))
	if _, err := forkAdvisories(forks, advisoryDatabase{}.fetch); err == nil {
		t.Fatal("a database that cannot be read passed as no advisories")
	}
}

// TestRunBlocksOnAnUpstreamAdvisoryForAFork verifies the gate fails when a
// fork's upstream has an advisory nobody accepted, although the scan itself
// reports nothing, and passes once the advisory is accepted with a date.
func TestRunBlocksOnAnUpstreamAdvisoryForAFork(t *testing.T) {
	scan := func(target) ([]byte, error) { return reportWith(), nil }
	now := func() time.Time { return time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC) }
	forkCheck := func() ([]reachable, error) {
		forks, err := forkedModules([]byte(sampleGoMod))
		if err != nil {
			return nil, err
		}
		return forkAdvisories(forks, sampleDatabase.fetch)
	}
	err := run(options{allowFile: writeAllowFile(t, ""), forks: forkCheck}, scan, now)
	if err == nil || !strings.Contains(err.Error(), "1 reachable") {
		t.Fatalf("err = %v, want the fork's upstream advisory to block", err)
	}
	accepted := writeAllowFile(t, "GO-2026-0600 2027-01-15 the fork carries the fix\n")
	if err := run(options{allowFile: accepted, forks: forkCheck}, scan, now); err != nil {
		t.Fatalf("an accepted fork advisory blocked the gate: %v", err)
	}
}

// sampleWorkspaceModules is `go list -m -json all` output for a workspace: a
// workspace module, a plain dependency, one replaced by a fork, one replaced
// by a directory, and one replaced by another version of itself.
const sampleWorkspaceModules = `{"Path": "example.com/app", "Main": true, "Dir": "/src/app"}
{"Path": "example.com/plain", "Version": "v1.0.0"}
{"Path": "example.com/upstream", "Version": "v1.5.0", "Replace": {"Path": "example.com/fork", "Version": "v0.0.0-20261102181017-b7da3bc145a1"}}
{"Path": "example.com/local", "Version": "v0.1.0", "Replace": {"Path": "../local"}}
{"Path": "example.com/pinned", "Version": "v1.0.0", "Replace": {"Path": "example.com/pinned", "Version": "v1.0.1"}}
`

// TestWorkspaceForkCheckReadsEveryWorkspaceModule verifies a workspace scan
// takes its forks from the modules the workspace selects, so a dependency
// replaced only in another workspace module's go.mod is still checked, and
// that a scan of the module on its own keeps reading its go.mod.
func TestWorkspaceForkCheckReadsEveryWorkspaceModule(t *testing.T) {
	env := []string{"PATH=/bin", "GOWORK=/repo/go.work"}
	cmd := forkListCommand(context.Background(), true, env)
	if args := strings.Join(cmd.Args, " "); args != "go list -m -json all" {
		t.Fatalf("workspace: args = %q", args)
	}
	if got := lastValue(cmd.Env, "GOWORK"); got != "/repo/go.work" {
		t.Fatalf("workspace: GOWORK = %q, want the environment's workspace", got)
	}
	forks, err := parseForks(true, []byte(sampleWorkspaceModules))
	if err != nil {
		t.Fatalf("parseForks: %v", err)
	}
	if len(forks) != 1 || forks[0].Upstream != "example.com/upstream" || forks[0].Version != "v1.5.0" || forks[0].Replacement != "example.com/fork" || forks[0].ReplacementVersion != "v0.0.0-20261102181017-b7da3bc145a1" {
		t.Fatalf("forks = %+v, want the one module replaced by another module", forks)
	}
	if _, err := parseForks(true, []byte(`{"Path": "example.com/app"`)); err == nil {
		t.Fatal("a truncated module list was accepted")
	}

	alone := forkListCommand(context.Background(), false, env)
	if args := strings.Join(alone.Args, " "); args != "go mod edit -json" {
		t.Fatalf("module on its own: args = %q", args)
	}
	if got := lastValue(alone.Env, "GOWORK"); got != "off" {
		t.Fatalf("module on its own: GOWORK = %q, want off", got)
	}
	if forks, err := parseForks(false, []byte(sampleGoMod)); err != nil || len(forks) != 1 || forks[0].Upstream != "example.com/upstream" {
		t.Fatalf("module on its own: forks = %+v, err = %v", forks, err)
	}
}

// TestVersionScopedReplaceAppliesOnlyToThatVersion verifies a replace line
// that names one version of the old module makes a fork only when that is the
// version go.mod requires. Go ignores the line for every other version.
func TestVersionScopedReplaceAppliesOnlyToThatVersion(t *testing.T) {
	goMod := func(replaced string) []byte {
		return []byte(`{"Require": [{"Path": "example.com/upstream", "Version": "v1.5.0"}],
  "Replace": [{"Old": {"Path": "example.com/upstream", "Version": "` + replaced + `"}, "New": {"Path": "example.com/fork", "Version": "v0.9.0"}}]}`)
	}
	forks, err := forkedModules(goMod("v1.0.0"))
	if err != nil || len(forks) != 0 {
		t.Fatalf("a replace of v1.0.0 with v1.5.0 required: forks = %+v, err = %v; want none", forks, err)
	}
	forks, err = forkedModules(goMod("v1.5.0"))
	if err != nil || len(forks) != 1 || forks[0].Version != "v1.5.0" || forks[0].Replacement != "example.com/fork" {
		t.Fatalf("a replace of the required version: forks = %+v, err = %v; want the fork", forks, err)
	}
	// A line for a version nothing requires is inert too, and is not an error.
	unrequired := []byte(`{"Require": [], "Replace": [{"Old": {"Path": "example.com/gone", "Version": "v1.0.0"}, "New": {"Path": "example.com/fork", "Version": "v0.9.0"}}]}`)
	if forks, err := forkedModules(unrequired); err != nil || len(forks) != 0 {
		t.Fatalf("a version-scoped replace of a module that is not required: forks = %+v, err = %v", forks, err)
	}
}

// TestForkAdvisoriesFailsOnADocumentThatIsNotTheAdvisory verifies an advisory
// document that decodes but is not the advisory asked for is an error, and so
// is an index entry with no path or ID. None may be read as "does not apply".
func TestForkAdvisoriesFailsOnADocumentThatIsNotTheAdvisory(t *testing.T) {
	forks := []fork{{Upstream: "example.com/upstream", Version: "v1.5.0", Replacement: "example.com/fork", ReplacementVersion: "v0.9.0"}}
	index := `[{"path":"example.com/upstream","vulns":[{"id":"GO-2026-0001"}]}]`
	for name, document := range map[string]string{
		"null":         `null`,
		"empty object": `{}`,
		"another ID":   `{"id":"GO-2026-0002","affected":[]}`,
	} {
		db := advisoryDatabase{"index/modules.json": index, "ID/GO-2026-0001.json": document}
		if found, err := forkAdvisories(forks, db.fetch); err == nil || !strings.Contains(err.Error(), "GO-2026-0001") {
			t.Errorf("%s: found = %+v, err = %v; want an error naming the advisory", name, found, err)
		}
	}
	for name, badIndex := range map[string]string{
		"null index":          `null`,
		"empty index":         `[]`,
		"entry with no path":  `[{"vulns":[{"id":"GO-2026-0001"}]}]`,
		"advisory with no ID": `[{"path":"example.com/upstream","vulns":[{}]}]`,
	} {
		db := advisoryDatabase{"index/modules.json": badIndex}
		if found, err := forkAdvisories(forks, db.fetch); err == nil {
			t.Errorf("%s: found = %+v, no error", name, found)
		}
	}
}
