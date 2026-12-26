package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"sort"
	"strings"
	"time"

	"golang.org/x/mod/semver"
)

// A fork is a dependency that go.mod replaces with a different module.
//
// The scanner looks advisories up under the name of the module that is
// actually built. A fork has its own name, and no advisory is ever published
// under it, so an advisory for the upstream project never matches and the
// scan reports nothing. This file closes that gap: it asks the vulnerability
// database which advisories affect the upstream version go.mod requires, and
// reports each of them for the fork.
//
// The check works at module level. It does not know whether the fork already
// carries a fix, or whether the agent reaches the vulnerable code. An advisory
// it reports is cleared by rebasing the fork and raising the required
// upstream version, or by a dated entry in the allow file that says why the
// advisory does not apply. The required upstream version in go.mod must
// therefore name the upstream release the fork is based on.
type fork struct {
	// Upstream is the module path the code imports.
	Upstream string
	// Version is the upstream version go.mod requires.
	Version string
	// Replacement and ReplacementVersion name the module that is built.
	Replacement        string
	ReplacementVersion string
}

// goModFile is the part of `go mod edit -json` output the fork check reads.
type goModFile struct {
	Require []struct {
		Path    string
		Version string
	}
	Replace []struct {
		Old struct {
			Path    string
			Version string
		}
		New struct {
			Path    string
			Version string
		}
	}
}

// forkedModules returns the dependencies that goModJSON, the output of
// `go mod edit -json`, replaces with a different module. A replacement by a
// local directory has no version and is not a fork: it is this repository's
// own code. A replacement by another version of the same module is not a fork
// either, and the scanner matches it under its own name. A replacement that
// names a version of the old module other than the required one does not
// apply to the build at all.
func forkedModules(goModJSON []byte) ([]fork, error) {
	var file goModFile
	if err := json.Unmarshal(goModJSON, &file); err != nil {
		return nil, fmt.Errorf("decode go.mod: %w", err)
	}
	required := make(map[string]string, len(file.Require))
	for _, requirement := range file.Require {
		required[requirement.Path] = requirement.Version
	}
	var forks []fork
	for _, replace := range file.Replace {
		if replace.New.Version == "" || replace.New.Path == replace.Old.Path {
			continue
		}
		version, ok := required[replace.Old.Path]
		if replace.Old.Version != "" && replace.Old.Version != version {
			// The line names one version of the old module, and Go applies
			// it to that version only.
			continue
		}
		if !ok {
			return nil, fmt.Errorf("go.mod replaces %s with %s but does not require it, so the upstream version the fork is based on is unknown", replace.Old.Path, replace.New.Path)
		}
		forks = append(forks, fork{Upstream: replace.Old.Path, Version: version, Replacement: replace.New.Path, ReplacementVersion: replace.New.Version})
	}
	return forks, nil
}

// forkListCommand builds the command that names the replaced modules. A
// module scanned on its own is built with the replacements of its go.mod, so
// that file is read. A workspace scan applies the replacements of every
// module in the workspace, so the modules the workspace selects are listed:
// a dependency replaced only in another workspace module is a fork here too.
func forkListCommand(ctx context.Context, workspace bool, env []string) *exec.Cmd {
	if workspace {
		cmd := exec.CommandContext(ctx, "go", "list", "-m", "-json", "all")
		cmd.Env = append([]string{}, env...)
		return cmd
	}
	cmd := exec.CommandContext(ctx, "go", "mod", "edit", "-json")
	cmd.Env = append(append([]string{}, env...), "GOWORK=off")
	return cmd
}

// parseForks reads the output of forkListCommand.
func parseForks(workspace bool, out []byte) ([]fork, error) {
	if workspace {
		return forkedWorkspaceModules(out)
	}
	return forkedModules(out)
}

// listedModule is the part of one `go list -m -json` record the fork check
// reads.
type listedModule struct {
	Path    string
	Version string
	Replace *struct {
		Path    string
		Version string
	}
}

// forkedWorkspaceModules returns the forks among the modules listJSON, the
// output of `go list -m -json all`, names, by the rules of forkedModules.
// Version is the upstream version the build selects.
func forkedWorkspaceModules(listJSON []byte) ([]fork, error) {
	decoder := json.NewDecoder(bytes.NewReader(listJSON))
	var forks []fork
	for {
		var module listedModule
		err := decoder.Decode(&module)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("decode the module list: %w", err)
		}
		if module.Replace == nil || module.Replace.Version == "" || module.Replace.Path == module.Path {
			continue
		}
		forks = append(forks, fork{Upstream: module.Path, Version: module.Version, Replacement: module.Replace.Path, ReplacementVersion: module.Replace.Version})
	}
	sort.Slice(forks, func(i, j int) bool { return forks[i].Upstream < forks[j].Upstream })
	return forks, nil
}

// databaseFetch returns one document of the Go vulnerability database by its
// path, such as "index/modules.json" or "ID/GO-2026-0001.json".
type databaseFetch func(path string) ([]byte, error)

// databaseModule is one entry of the database's module index.
type databaseModule struct {
	Path  string `json:"path"`
	Vulns []struct {
		ID string `json:"id"`
	} `json:"vulns"`
}

// databaseAdvisory is the part of an advisory record the fork check reads.
type databaseAdvisory struct {
	ID       string `json:"id"`
	Affected []struct {
		Package struct {
			Name string `json:"name"`
		} `json:"package"`
		Ranges []struct {
			Type   string `json:"type"`
			Events []struct {
				Introduced string `json:"introduced"`
				Fixed      string `json:"fixed"`
			} `json:"events"`
		} `json:"ranges"`
	} `json:"affected"`
}

// forkAdvisories returns the upstream advisories that affect the version each
// fork is based on, sorted by ID. Any failure to read the database is an
// error: no answer must not be read as "no advisories".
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
		return nil, fmt.Errorf("the vulnerability database index is empty")
	}
	var found []reachable
	for _, forked := range forks {
		if !semver.IsValid(forked.Version) {
			return nil, fmt.Errorf("go.mod requires %s at %q, which is not a version", forked.Upstream, forked.Version)
		}
		for _, module := range index {
			if module.Path == "" {
				return nil, errors.New("the vulnerability database index has an entry with no module path")
			}
			if module.Path != forked.Upstream {
				continue
			}
			for _, listed := range module.Vulns {
				if listed.ID == "" {
					return nil, fmt.Errorf("the vulnerability database index lists an advisory with no ID for %s", module.Path)
				}
				data, err := fetch("ID/" + listed.ID + ".json")
				if err != nil {
					return nil, fmt.Errorf("read advisory %s: %w", listed.ID, err)
				}
				var advisory databaseAdvisory
				if err := json.Unmarshal(data, &advisory); err != nil {
					return nil, fmt.Errorf("decode advisory %s: %w", listed.ID, err)
				}
				if advisory.ID != listed.ID {
					// null and {} decode without an error. A document that
					// is not this advisory says nothing about the fork.
					return nil, fmt.Errorf("advisory %s: the database answered with a document for %q", listed.ID, advisory.ID)
				}
				affected, fixed := advisoryAffects(advisory, forked.Upstream, forked.Version)
				if !affected {
					continue
				}
				found = append(found, reachable{
					ID:      listed.ID,
					Module:  forked.Upstream,
					Version: forked.Version,
					Fixed:   fixed,
					Symbols: []string{fmt.Sprintf("the fork %s %s, which the scan cannot match to upstream advisories", forked.Replacement, forked.ReplacementVersion)},
				})
			}
		}
	}
	sort.Slice(found, func(i, j int) bool { return found[i].ID < found[j].ID })
	return found, nil
}

// advisoryAffects reports whether advisory affects module at version, and the
// version that fixes it when the advisory names one. Each range is a list of
// events in version order: the module is affected from an "introduced"
// version until the next "fixed" version.
func advisoryAffects(advisory databaseAdvisory, module, version string) (affected bool, fixed string) {
	for _, entry := range advisory.Affected {
		if entry.Package.Name != module {
			continue
		}
		for _, versions := range entry.Ranges {
			if versions.Type != "SEMVER" {
				continue
			}
			inRange, rangeFixed := false, ""
			for _, event := range versions.Events {
				switch {
				case event.Introduced == "0":
					inRange = true
				case event.Introduced != "":
					if semver.Compare(version, "v"+event.Introduced) >= 0 {
						inRange = true
					}
				case event.Fixed != "":
					if semver.Compare(version, "v"+event.Fixed) >= 0 {
						inRange = false
					} else if inRange && rangeFixed == "" {
						rangeFixed = "v" + event.Fixed
					}
				}
			}
			if inRange {
				return true, rangeFixed
			}
		}
	}
	return false, ""
}

// defaultDatabase is the Go vulnerability database the scanner itself uses.
const defaultDatabase = "https://vuln.go.dev"

// databaseTimeout bounds one database request.
const databaseTimeout = 30 * time.Second

// maxDatabaseDocument bounds one database document. The module index is the
// largest, at a few hundred kilobytes.
const maxDatabaseDocument = 32 << 20

// liveForkCheck returns the fork check for the module in the current
// directory, against the database named by GOVULNDB or the public one.
func liveForkCheck(workspace bool) func() ([]reachable, error) {
	return func() ([]reachable, error) {
		listed, err := runBounded(listTimeout, "reading the replaced modules", func(ctx context.Context) *exec.Cmd {
			return forkListCommand(ctx, workspace, os.Environ())
		})
		if err != nil {
			return nil, fmt.Errorf("read the replaced modules: %w", err)
		}
		forks, err := parseForks(workspace, listed)
		if err != nil {
			return nil, err
		}
		base := strings.TrimRight(os.Getenv("GOVULNDB"), "/")
		if base == "" {
			base = defaultDatabase
		}
		found, err := forkAdvisories(forks, httpDatabase(base))
		if err != nil {
			return nil, err
		}
		fmt.Printf("vulngate: checked %d forked dependencies against upstream advisories: %d apply\n", len(forks), len(found))
		return found, nil
	}
}

// httpDatabase returns a fetch that reads database documents under base.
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
