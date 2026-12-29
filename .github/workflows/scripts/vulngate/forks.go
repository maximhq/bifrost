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

// A fork is a dependency the build replaces with a different module.
//
// The scanner looks advisories up under the name of the module that is
// actually built. A fork has its own name, and no advisory is ever published
// under it, so an advisory for the upstream project never matches and the
// scan reports nothing. This file closes that gap: it asks the vulnerability
// database which advisories affect the upstream version the build selects, and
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
	// Version is the upstream version the build selects.
	Version string
	// Replacement and ReplacementVersion name the module that is built.
	Replacement        string
	ReplacementVersion string
}

// forkListCommand builds the `go list -m -json all` that names the modules
// the build selects, each with its replacement. The resolved list is read,
// not go.mod, because Go decides both the version of a module and whether a
// replace line applies to it over the whole module graph: another dependency
// can select a newer version than go.mod requires, and a workspace applies
// the replacements of every module in it.
func forkListCommand(ctx context.Context, workspace bool, env []string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "go", "list", "-m", "-json", "all")
	cmd.Env = append([]string{}, env...)
	if !workspace {
		cmd.Env = append(cmd.Env, "GOWORK=off")
	}
	return cmd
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

// forkedModules returns the dependencies that listJSON, the output of
// `go list -m -json all`, shows replaced by a different module, sorted.
// Version is the upstream version the build selects. A replacement by a local
// directory has no version and is not a fork: it is this repository's own
// code. A replacement by another version of the same module is not a fork
// either, and the scanner matches it under its own name.
func forkedModules(listJSON []byte) ([]fork, error) {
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
	ID        string `json:"id"`
	Withdrawn string `json:"withdrawn"`
	Affected  []struct {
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
			return nil, fmt.Errorf("the build selects %s at %q, which is not a version", forked.Upstream, forked.Version)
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
				if advisory.Withdrawn != "" {
					// Retracted by the database; the scanner ignores it too.
					continue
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
// version until the next "fixed" version. An entry for the module with no
// SEMVER range affects every version: the database means that by leaving the
// range out, and a range this check cannot read must not clear the advisory.
func advisoryAffects(advisory databaseAdvisory, module, version string) (affected bool, fixed string) {
	for _, entry := range advisory.Affected {
		if entry.Package.Name != module {
			continue
		}
		readable := 0
		for _, versions := range entry.Ranges {
			if versions.Type != "SEMVER" {
				continue
			}
			readable++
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
		if readable == 0 {
			return true, ""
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
		forks, err := forkedModules(listed)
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
