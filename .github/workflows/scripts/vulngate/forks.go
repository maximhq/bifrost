package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"sort"
	"strings"
	"time"

	"golang.org/x/mod/semver"
)

// fork is a dependency whose selected version is replaced by a different
// module. The scanner looks advisories up under the name of the module that
// is built, and nothing is published under a fork's name, so this check asks
// the database for the upstream advisories that affect the selected upstream
// version and reports them for the fork. It works at module level: an
// advisory it reports is cleared by rebasing the fork and raising the
// upstream version, or by a dated allow entry that says why it does not apply.
type fork struct {
	Upstream           string
	Version            string
	Replacement        string
	ReplacementVersion string
}

// moduleInfo is the part of one `go list -m -json` object the check reads.
type moduleInfo struct {
	Path    string
	Version string
	Main    bool
	Replace *moduleInfo
	Error   *struct{ Err string }
}

// forkedModules returns the forks in listJSON, the stream `go list -m -json
// all` prints for the selected module graph. A replacement go.mod names for a
// version the graph does not select is not listed, so it is not a fork; a
// local directory (no version) and another version of the same module are
// not forks either.
func forkedModules(listJSON []byte) ([]fork, error) {
	decoder := json.NewDecoder(strings.NewReader(string(listJSON)))
	var forks []fork
	modules := 0
	for {
		var module *moduleInfo
		err := decoder.Decode(&module)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("decode the module graph: %w", err)
		}
		if module == nil || module.Path == "" {
			return nil, errors.New("the module graph has a record without a module path")
		}
		for _, listed := range []*moduleInfo{module, module.Replace} {
			if listed != nil && listed.Error != nil {
				return nil, fmt.Errorf("go list could not load %s: %s", module.Path, listed.Error.Err)
			}
		}
		modules++
		replace := module.Replace
		if module.Main || replace == nil || replace.Version == "" || replace.Path == module.Path {
			continue
		}
		forks = append(forks, fork{Upstream: module.Path, Version: module.Version, Replacement: replace.Path, ReplacementVersion: replace.Version})
	}
	if modules == 0 {
		return nil, errors.New("the module graph lists no module")
	}
	return forks, nil
}

// databaseFetch returns one document of the Go vulnerability database by its
// path, such as "index/modules.json" or "ID/GO-2026-0001.json".
type databaseFetch func(path string) ([]byte, error)

// databaseModule is one entry of the database's module index.
type databaseModule struct {
	Path  string           `json:"path"`
	Vulns []databaseVulnID `json:"vulns"`
}

// databaseVulnID names one advisory in the module index.
type databaseVulnID struct {
	ID string `json:"id"`
}

// databaseEvent is one point of an affected range.
type databaseEvent struct {
	Introduced string `json:"introduced"`
	Fixed      string `json:"fixed"`
}

// databaseRange is one range of affected versions.
type databaseRange struct {
	Type   string          `json:"type"`
	Events []databaseEvent `json:"events"`
}

// databaseAdvisory is the part of an advisory record the fork check reads.
type databaseAdvisory struct {
	ID        string             `json:"id"`
	Withdrawn *time.Time         `json:"withdrawn"`
	Affected  []databaseAffected `json:"affected"`
}

// databaseAffected is one module an advisory affects, with its ranges.
type databaseAffected struct {
	Package struct {
		Name string `json:"name"`
	} `json:"package"`
	Ranges []databaseRange `json:"ranges"`
}

// forkAdvisories returns the upstream advisories that affect each fork's
// selected version, sorted by ID. A database that cannot be read is an error:
// no answer must not read as "no advisories".
func forkAdvisories(forks []fork, fetch databaseFetch) ([]reachable, error) {
	if len(forks) == 0 {
		return nil, nil
	}
	data, err := fetch("index/modules.json")
	if err != nil {
		return nil, fmt.Errorf("read the vulnerability database index: %w", err)
	}
	var index []databaseModule
	if err := json.Unmarshal(data, &index); err != nil {
		return nil, fmt.Errorf("decode the vulnerability database index: %w", err)
	}
	if len(index) == 0 {
		return nil, errors.New("the vulnerability database index is empty")
	}
	for _, module := range index {
		if module.Path == "" || len(module.Vulns) == 0 || slices.Contains(module.Vulns, databaseVulnID{}) {
			return nil, errors.New("the vulnerability database index has a record without a module path or advisory IDs")
		}
	}
	var found []reachable
	for _, forked := range forks {
		if !semver.IsValid(forked.Version) {
			return nil, fmt.Errorf("%s is selected at %q, which is not a version", forked.Upstream, forked.Version)
		}
		for _, module := range index {
			if module.Path != forked.Upstream {
				continue
			}
			for _, listed := range module.Vulns {
				item, affected, err := forkAdvisory(forked, listed.ID, fetch)
				if err != nil {
					return nil, err
				}
				if affected {
					found = append(found, item)
				}
			}
		}
	}
	sort.Slice(found, func(i, j int) bool { return found[i].ID < found[j].ID })
	return found, nil
}

// forkAdvisory reads advisory id and reports whether it affects the fork's
// upstream at its selected version, as a reachable entry for the fork. An
// advisory withdrawn before now does not apply, as the scanner skips it. A
// record that is not the advisory asked for, or has no affected entry for the
// upstream the index listed it under, is an error.
func forkAdvisory(forked fork, id string, fetch databaseFetch) (reachable, bool, error) {
	data, err := fetch("ID/" + id + ".json")
	if err != nil {
		return reachable{}, false, fmt.Errorf("read advisory %s: %w", id, err)
	}
	var advisory *databaseAdvisory
	if err := json.Unmarshal(data, &advisory); err != nil {
		return reachable{}, false, fmt.Errorf("decode advisory %s: %w", id, err)
	}
	if advisory == nil || advisory.ID != id {
		return reachable{}, false, fmt.Errorf("the database answered advisory %s with another record", id)
	}
	if !slices.ContainsFunc(advisory.Affected, func(entry databaseAffected) bool {
		return entry.Package.Name == forked.Upstream
	}) {
		return reachable{}, false, fmt.Errorf("advisory %s has no affected entry for %s, which the index lists it under", id, forked.Upstream)
	}
	if err := checkEvents(*advisory, forked.Upstream); err != nil {
		return reachable{}, false, fmt.Errorf("advisory %s: %w", id, err)
	}
	if advisory.Withdrawn != nil && advisory.Withdrawn.Before(time.Now()) {
		return reachable{}, false, nil
	}
	affected, fixed := advisoryAffects(*advisory, forked.Upstream, forked.Version)
	return reachable{
		ID:      id,
		Module:  forked.Upstream,
		Version: forked.Version,
		Fixed:   fixed,
		Symbols: []string{fmt.Sprintf("the fork %s %s, which the scan cannot match to upstream advisories", forked.Replacement, forked.ReplacementVersion)},
	}, affected, nil
}

// advisoryAffects reports whether advisory affects module at version, and the
// first fixed version above it when the range names one. It reads versions
// as the pinned govulncheck does (internal/semver/affects.go): an entry with
// no ranges, or with no SEMVER range, affects every version.
func advisoryAffects(advisory databaseAdvisory, module, version string) (affected bool, fixed string) {
	for _, entry := range advisory.Affected {
		if entry.Package.Name != module {
			continue
		}
		if len(entry.Ranges) == 0 {
			return true, ""
		}
		semverRange := false
		for _, versions := range entry.Ranges {
			if versions.Type != "SEMVER" {
				continue
			}
			semverRange = true
			if inRange, rangeFixed := semverRangeContains(versions.Events, version); inRange {
				return true, rangeFixed
			}
		}
		if !semverRange {
			return true, ""
		}
	}
	return false, ""
}

// checkEvents refuses a SEMVER event of module's entries that the range walk
// could not read: one that is null or empty, names both an introduced and a
// fixed version, or names something other than a version ("0" may only be
// introduced).
func checkEvents(advisory databaseAdvisory, module string) error {
	for _, entry := range advisory.Affected {
		if entry.Package.Name != module {
			continue
		}
		for _, versions := range entry.Ranges {
			if versions.Type != "SEMVER" {
				continue
			}
			for _, event := range versions.Events {
				point := cmp.Or(event.Introduced, event.Fixed)
				if (event.Introduced == "") == (event.Fixed == "") ||
					(event.Introduced != "0" && !semver.IsValid(canonicalSemver(point))) {
					return fmt.Errorf("a SEMVER event of %s is not one version: %+v", module, event)
				}
			}
		}
	}
	return nil
}

// semverRangeContains reports whether version is in the left-closed,
// right-open range the events describe, with the fixed version that ends it.
// A range with no events contains every version. The events are sorted first,
// with "introduced: 0" leading, as the scanner sorts them.
func semverRangeContains(events []databaseEvent, version string) (bool, string) {
	if len(events) == 0 {
		return true, ""
	}
	sorted := slices.Clone(events)
	point := func(e databaseEvent) string { return cmp.Or(e.Fixed, e.Introduced) }
	sort.SliceStable(sorted, func(i, j int) bool {
		if sorted[i].Introduced == "0" {
			return true
		}
		if sorted[j].Introduced == "0" {
			return false
		}
		return semverLess(point(sorted[i]), point(sorted[j]))
	})
	affected, fixed := false, ""
	for _, event := range sorted {
		if !affected && event.Introduced != "" {
			affected = event.Introduced == "0" || !semverLess(version, event.Introduced)
		} else if affected && event.Fixed != "" {
			affected = semverLess(version, event.Fixed)
			if affected && fixed == "" {
				fixed = canonicalSemver(event.Fixed)
			}
		}
	}
	return affected, fixed
}

// canonicalSemver returns v with the "v" prefix semver expects, for bare
// ("1.2.3"), Go-style ("go1.2.3") and canonical ("v1.2.3") versions.
func canonicalSemver(v string) string {
	return "v" + strings.TrimPrefix(strings.TrimPrefix(v, "v"), "go")
}

// semverLess reports whether version a is below version b.
func semverLess(a, b string) bool {
	return semver.Compare(canonicalSemver(a), canonicalSemver(b)) < 0
}

const (
	// defaultDatabase is the database the scanner itself uses.
	defaultDatabase = "https://vuln.go.dev"
	// databaseTimeout bounds one database request.
	databaseTimeout = 30 * time.Second
	// maxDatabaseDocument bounds one document; the module index is the largest.
	maxDatabaseDocument = 32 << 20
)

// listModulesCommand builds the go run that prints the selected module graph,
// in module mode as the release build resolves it. -e=false keeps the listing
// strict when GOFLAGS asks go list to tolerate errors.
func listModulesCommand(ctx context.Context, env []string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "go", "list", "-m", "-e=false", "-json", "all")
	cmd.Env = append(append(make([]string, 0, len(env)+1), env...), "GOWORK=off")
	return cmd
}

// databaseBase returns the vulnerability database both halves of a run read:
// the one GOVULNDB names, else the public one. The scanner is given it with
// -db, since govulncheck reads no environment variable for it.
func databaseBase() string {
	return cmp.Or(strings.TrimRight(os.Getenv("GOVULNDB"), "/"), defaultDatabase)
}

// liveForkCheck returns the fork check for the module in the current
// directory, against the database databaseBase names.
func liveForkCheck() func() ([]reachable, error) {
	return func() ([]reachable, error) {
		graph, err := runBounded(listTimeout, "listing the module graph", func(ctx context.Context) *exec.Cmd {
			return listModulesCommand(ctx, os.Environ())
		})
		if err != nil {
			return nil, fmt.Errorf("list the module graph: %w", err)
		}
		forks, err := forkedModules(graph)
		if err != nil {
			return nil, err
		}
		found, err := forkAdvisories(forks, httpDatabase(databaseBase()))
		if err != nil {
			return nil, err
		}
		fmt.Printf("vulngate: checked %d forked dependencies against upstream advisories: %d apply\n", len(forks), len(found))
		return found, nil
	}
}

// httpDatabase returns a fetch that reads database documents under base; an
// answer other than 200 is an error naming the status.
func httpDatabase(base string) databaseFetch {
	client := &http.Client{Timeout: databaseTimeout}
	return func(path string) ([]byte, error) {
		response, err := client.Get(base + "/" + path)
		if err != nil {
			return nil, err
		}
		defer response.Body.Close()
		if response.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("%s/%s answered %s", base, path, response.Status)
		}
		return io.ReadAll(io.LimitReader(response.Body, maxDatabaseDocument))
	}
}
