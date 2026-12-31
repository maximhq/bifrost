package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strings"

	"golang.org/x/mod/semver"
)

// The scanner only knows the advisories in the Go vulnerability database. A
// project can publish an advisory on its own repository long before the
// database carries it, or without it ever arriving, and a scan of a build that
// links the affected version then reports nothing. This file closes that gap:
// it reads the advisories published on the repository of every module the
// scanned packages link and reports the ones that affect the linked version.
//
// An advisory the database already carries is left to the scanner, which
// knows whether the vulnerable code is reached. The rest are judged without
// that knowledge. An advisory applies when it names a linked module, or a
// package the build links, at the version the build selects. It is cleared by
// raising the dependency to a patched version, or by a dated entry in the
// allow file under its GHSA ID that says why it does not apply.

// linkedModule is one third-party module the scanned packages link.
type linkedModule struct {
	Path    string
	Version string
	// Packages are the import paths of the module's packages that are linked.
	Packages []string
}

// repoAdvisory is the part of a repository security advisory the check reads.
type repoAdvisory struct {
	GHSA            string          `json:"ghsa_id"`
	CVE             string          `json:"cve_id"`
	Summary         string          `json:"summary"`
	Vulnerabilities []advisoryEntry `json:"vulnerabilities"`
}

// advisoryEntry is one package an advisory says it affects.
type advisoryEntry struct {
	Package struct {
		Ecosystem string `json:"ecosystem"`
		Name      string `json:"name"`
	} `json:"package"`
	Range   string `json:"vulnerable_version_range"`
	Patched string `json:"patched_versions"`
}

// advisoryFetch returns the published security advisories of one repository,
// named "owner/repo".
type advisoryFetch func(repo string) ([]repoAdvisory, error)

// vanityHosts maps an import path prefix that is not a github.com path to the
// repository that hosts it. The longest matching prefix wins. golang.org/x,
// go.uber.org and gopkg.in follow a rule and are handled in moduleRepo.
var vanityHosts = map[string]string{
	"cel.dev/expr":                "google/cel-spec",
	"cloud.google.com/go":         "googleapis/google-cloud-go",
	"dario.cat/mergo":             "darccio/mergo",
	"go.opentelemetry.io/auto":    "open-telemetry/opentelemetry-go-instrumentation",
	"go.opentelemetry.io/contrib": "open-telemetry/opentelemetry-go-contrib",
	"go.opentelemetry.io/otel":    "open-telemetry/opentelemetry-go",
	"go.opentelemetry.io/proto":   "open-telemetry/opentelemetry-proto-go",
	"go.yaml.in/yaml":             "yaml/go-yaml",
	"google.golang.org/api":       "googleapis/google-api-go-client",
	"google.golang.org/genproto":  "googleapis/go-genproto",
	"google.golang.org/grpc":      "grpc/grpc-go",
	"google.golang.org/protobuf":  "protocolbuffers/protobuf-go",
	"gorm.io/gorm":                "go-gorm/gorm",
}

// gopkgPath matches gopkg.in/pkg.v1 and gopkg.in/user/pkg.v1.
var gopkgPath = regexp.MustCompile(`^gopkg\.in/(?:([^/]+)/)?([^/]+?)\.v\d+(?:/|$)`)

// moduleRepo returns the GitHub repository, as "owner/repo", that hosts the
// module with this path. It reports false for a host it has no rule for, so a
// module is never passed over as if it had been checked.
func moduleRepo(path string) (string, bool) {
	parts := strings.Split(path, "/")
	switch {
	case parts[0] == "github.com" && len(parts) >= 3:
		return parts[1] + "/" + parts[2], true
	case strings.HasPrefix(path, "golang.org/x/") && len(parts) >= 3:
		return "golang/" + parts[2], true
	case strings.HasPrefix(path, "go.uber.org/") && len(parts) >= 2:
		return "uber-go/" + parts[1], true
	case strings.HasPrefix(path, "gorm.io/driver/") && len(parts) >= 3:
		return "go-gorm/" + parts[2], true
	}
	if match := gopkgPath.FindStringSubmatch(path); match != nil {
		if match[1] == "" {
			return "go-" + match[2] + "/" + match[2], true
		}
		return match[1] + "/" + match[2], true
	}
	best := ""
	for prefix := range vanityHosts {
		if (path == prefix || strings.HasPrefix(path, prefix+"/")) && len(prefix) > len(best) {
			best = prefix
		}
	}
	if best == "" {
		return "", false
	}
	return vanityHosts[best], true
}

// parseLinkedModules reads `go list -deps` output with one
// "module<TAB>version<TAB>package" line per linked third-party package and
// groups the packages by module, sorted by module path.
func parseLinkedModules(out []byte) ([]linkedModule, error) {
	byPath := make(map[string]*linkedModule)
	for _, line := range strings.Split(string(out), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		fields := strings.Split(line, "\t")
		if len(fields) != 3 || fields[0] == "" || fields[2] == "" {
			return nil, fmt.Errorf("unexpected go list line %q", line)
		}
		module, ok := byPath[fields[0]]
		if !ok {
			module = &linkedModule{Path: fields[0], Version: fields[1]}
			byPath[fields[0]] = module
		}
		module.Packages = append(module.Packages, fields[2])
	}
	modules := make([]linkedModule, 0, len(byPath))
	for _, module := range byPath {
		modules = append(modules, *module)
	}
	sort.Slice(modules, func(i, j int) bool { return modules[i].Path < modules[j].Path })
	return modules, nil
}

// upstreamAdvisories returns the repository advisories that affect the linked
// modules and that known, the IDs and aliases the Go vulnerability database
// carries, does not contain. Any failure to read a repository's advisories is
// an error, and so is a module whose repository is unknown: no answer must not
// be read as "no advisories".
func upstreamAdvisories(modules []linkedModule, known map[string]bool, fetch advisoryFetch) ([]reachable, error) {
	byRepo := make(map[string][]linkedModule)
	var unknown []string
	for _, module := range modules {
		repo, ok := moduleRepo(module.Path)
		if !ok {
			unknown = append(unknown, module.Path)
			continue
		}
		byRepo[repo] = append(byRepo[repo], module)
	}
	if len(unknown) > 0 {
		return nil, fmt.Errorf("no repository is known for %s; add the host to vanityHosts in upstream.go", strings.Join(unknown, ", "))
	}
	repos := make([]string, 0, len(byRepo))
	for repo := range byRepo {
		repos = append(repos, repo)
	}
	sort.Strings(repos)
	byID := make(map[string]reachable)
	for _, repo := range repos {
		advisories, err := fetch(repo)
		if err != nil {
			return nil, fmt.Errorf("read the advisories of %s: %w", repo, err)
		}
		for _, advisory := range advisories {
			if advisory.GHSA == "" {
				return nil, fmt.Errorf("%s published an advisory with no ID, so the answer cannot be trusted", repo)
			}
			if known[advisory.GHSA] || (advisory.CVE != "" && known[advisory.CVE]) {
				continue
			}
			// An advisory that does not say what it affects is read as one
			// entry about every linked module of the repository, and so is an
			// entry with no ecosystem or no package name. Skipped, it would
			// pass unseen; reported, it can be accepted in the allow file.
			entries := advisory.Vulnerabilities
			if len(entries) == 0 {
				entries = []advisoryEntry{{}}
			}
			for _, entry := range entries {
				if ecosystem := strings.TrimSpace(entry.Package.Ecosystem); ecosystem != "" && !strings.EqualFold(ecosystem, "go") {
					continue
				}
				name := strings.TrimSpace(entry.Package.Name)
				named := name
				if named == "" {
					named = "no named package"
				}
				for _, module := range affectedModules(byRepo[repo], name) {
					if !rangeContains(entry.Range, module.Version) || patchedCovers(entry.Patched, module.Version) {
						continue
					}
					if _, seen := byID[advisory.GHSA]; seen {
						continue
					}
					byID[advisory.GHSA] = reachable{
						ID:      advisory.GHSA,
						Module:  module.Path,
						Version: module.Version,
						Fixed:   strings.TrimSpace(entry.Patched),
						Symbols: []string{fmt.Sprintf("the advisory %q published on %s for %s %s, which the Go vulnerability database does not carry", advisory.Summary, repo, named, entry.Range)},
					}
				}
			}
		}
	}
	found := make([]reachable, 0, len(byID))
	for _, item := range byID {
		found = append(found, item)
	}
	sort.Slice(found, func(i, j int) bool { return found[i].ID < found[j].ID })
	return found, nil
}

// majorSuffix matches the /vN ending of a module path at major version 2 or
// later.
var majorSuffix = regexp.MustCompile(`/v[1-9][0-9]*$`)

// isMajorSegment reports whether rest starts with a path element such as v4.
func isMajorSegment(rest string) bool {
	element, _, _ := strings.Cut(rest, "/")
	return majorSuffix.MatchString("/" + element)
}

// affectedModules returns the linked modules an advisory entry for the
// package named name applies to, in the order given. The name is a module
// path, or the path of a package inside a module, and then the entry applies
// only when the build links that package or one below it. Advisories often
// name a module without its /vN suffix, so such a name is matched against
// the /vN module too and the entry's version range decides. A name with
// another major version's suffix never matches.
//
// An empty name affects every module given. Names are compared without
// regard to letter case, because advisories are written by hand: that can
// only add a match, never drop one.
func affectedModules(modules []linkedModule, name string) []linkedModule {
	if name == "" {
		return modules
	}
	name = strings.ToLower(name)
	linksPackage := func(module linkedModule, path string) bool {
		for _, pkg := range module.Packages {
			pkg = strings.ToLower(pkg)
			if pkg == path || strings.HasPrefix(pkg, path+"/") {
				return true
			}
		}
		return false
	}
	var affected []linkedModule
	for _, module := range modules {
		path := strings.ToLower(module.Path)
		base := majorSuffix.ReplaceAllString(path, "")
		switch {
		case name == path, name == base:
			affected = append(affected, module)
		case strings.HasPrefix(name, path+"/"):
			if linksPackage(module, name) {
				affected = append(affected, module)
			}
		case base != path && strings.HasPrefix(name, base+"/"):
			rest := strings.TrimPrefix(name, base+"/")
			if !isMajorSegment(rest) && linksPackage(module, path+"/"+rest) {
				affected = append(affected, module)
			}
		}
	}
	return affected
}

// rangeContains reports whether version is inside an advisory's vulnerable
// range, such as ">= 5.9.0, < 5.12.0" or "<= v1.0.0". Every comma-separated
// comparison must hold. A range or version that cannot be read, in any part,
// counts as containing the version, so an advisory is never dropped for its
// wording.
func rangeContains(vulnerable, version string) bool {
	version = canonicalVersion(version)
	if !semver.IsValid(version) || strings.TrimSpace(vulnerable) == "" {
		return true
	}
	// Every part is read before any is compared: an unreadable part keeps
	// the advisory even when an earlier part does not hold.
	type bound struct{ operator, version string }
	var bounds []bound
	for _, part := range strings.Split(vulnerable, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		match := comparison.FindStringSubmatch(part)
		if match == nil {
			return true
		}
		limit := canonicalVersion(match[2])
		if !semver.IsValid(limit) {
			return true
		}
		bounds = append(bounds, bound{match[1], limit})
	}
	for _, limit := range bounds {
		order := semver.Compare(version, limit.version)
		var holds bool
		switch limit.operator {
		case "<":
			holds = order < 0
		case "<=":
			holds = order <= 0
		case ">":
			holds = order > 0
		case ">=":
			holds = order >= 0
		default:
			holds = order == 0
		}
		if !holds {
			return false
		}
	}
	return true
}

// patchedCovers reports whether version is at or above every patched version
// an advisory lists, such as "4.2.28" or "4.1.9, 4.2.28". Repositories often
// publish a range with no upper bound, such as ">= 4.1.5", beside the patched
// version, and the range alone would block the patched version too. An empty
// list, or a part or version that cannot be read, covers nothing, so the
// advisory keeps blocking.
func patchedCovers(patched, version string) bool {
	version = canonicalVersion(version)
	if !semver.IsValid(version) {
		return false
	}
	covered := false
	for _, part := range strings.Split(patched, ",") {
		if part = canonicalVersion(part); part == "" {
			continue
		}
		if !semver.IsValid(part) || semver.Compare(version, part) < 0 {
			return false
		}
		covered = true
	}
	return covered
}

// comparison matches one part of a vulnerable range: an optional operator and
// a version.
var comparison = regexp.MustCompile(`^(<=|>=|==|<|>|=)?\s*(\S+)$`)

// canonicalVersion gives a version the leading "v" semver comparison needs.
func canonicalVersion(version string) string {
	version = strings.TrimSpace(version)
	if version != "" && !strings.HasPrefix(version, "v") {
		return "v" + version
	}
	return version
}

// databaseEntry is one entry of the Go vulnerability database's advisory index.
type databaseEntry struct {
	ID      string   `json:"id"`
	Aliases []string `json:"aliases"`
}

// knownAdvisories returns every ID and alias the Go vulnerability database
// carries. An empty index is an error: it would make every upstream advisory
// look new, or hide that the database could not be read.
func knownAdvisories(fetch databaseFetch) (map[string]bool, error) {
	data, err := fetch("index/vulns.json")
	if err != nil {
		return nil, fmt.Errorf("read the vulnerability database index: %w", err)
	}
	var index []databaseEntry
	if err := json.Unmarshal(data, &index); err != nil {
		return nil, fmt.Errorf("decode the vulnerability database index: %w", err)
	}
	if len(index) == 0 {
		return nil, errors.New("the vulnerability database index is empty")
	}
	known := make(map[string]bool, len(index)*3)
	for _, entry := range index {
		if entry.ID == "" {
			return nil, errors.New("the vulnerability database index has an entry with no ID")
		}
		known[entry.ID] = true
		for _, alias := range entry.Aliases {
			known[alias] = true
		}
	}
	return known, nil
}

// linkedCommand builds the `go list -deps` that names every third-party
// package the target links, with the settings a scan of it uses. The version
// is the one whose code is built: for a module replaced by another version of
// itself that is the replacement's. A fork keeps the required version, the
// upstream release it is based on, because upstream advisories are published
// against that.
func linkedCommand(ctx context.Context, tgt target, env []string) *exec.Cmd {
	args := []string{"list", "-deps"}
	if tgt.tags != "" {
		args = append(args, "-tags", tgt.tags)
	}
	args = append(args, "-f", `{{if .Module}}{{if not .Module.Main}}{{.Module.Path}}{{"\t"}}{{if and .Module.Replace (eq .Module.Replace.Path .Module.Path)}}{{.Module.Replace.Version}}{{else}}{{.Module.Version}}{{end}}{{"\t"}}{{.ImportPath}}{{end}}{{end}}`)
	cmd := exec.CommandContext(ctx, "go", append(args, targetPackages(tgt)...)...)
	cmd.Env = targetEnv(tgt, env)
	return cmd
}

// defaultAdvisoryAPI is the GitHub API the repository advisories are read from.
const defaultAdvisoryAPI = "https://api.github.com"

// maxAdvisoryPages bounds the pages read for one repository, at 100
// advisories a page.
const maxAdvisoryPages = 20

// liveUpstreamCheck returns the upstream advisory check for the module in the
// current directory, in two steps. snapshot reads the IDs the Go vulnerability
// database carries, and must run before the scans: an advisory the database
// gains while they run is then not in the snapshot, so the check reports it
// instead of leaving it to a scan that never saw it. check then judges the
// modules of every target together, since the linked set differs by platform
// and build tag.
func liveUpstreamCheck() (snapshot func() error, check func([]target) ([]reachable, error)) {
	var known map[string]bool
	snapshot = func() error {
		base := strings.TrimRight(os.Getenv("GOVULNDB"), "/")
		if base == "" {
			base = defaultDatabase
		}
		read, err := knownAdvisories(httpDatabase(base))
		if err != nil {
			return err
		}
		known = read
		return nil
	}
	check = func(targets []target) ([]reachable, error) {
		if known == nil {
			return nil, errors.New("the vulnerability database index was not read before the scans")
		}
		var lines []byte
		for _, tgt := range targets {
			out, err := runBounded(listTimeout, "listing linked modules for "+targetLabel(tgt), func(ctx context.Context) *exec.Cmd {
				return linkedCommand(ctx, tgt, os.Environ())
			})
			if err != nil {
				return nil, fmt.Errorf("list linked modules for %s: %w", targetLabel(tgt), err)
			}
			lines = append(append(lines, out...), '\n')
		}
		modules, err := parseLinkedModules(lines)
		if err != nil {
			return nil, err
		}
		if len(modules) == 0 {
			return nil, errors.New("the packages to scan link no third-party module, so nothing was checked")
		}
		token := os.Getenv("GITHUB_TOKEN")
		if token == "" {
			token = os.Getenv("GH_TOKEN")
		}
		found, err := upstreamAdvisories(modules, known, githubAdvisories(defaultAdvisoryAPI, token))
		if err != nil {
			return nil, err
		}
		fmt.Printf("vulngate: checked %d linked modules against the advisories their repositories publish: %d apply\n", len(modules), len(found))
		return found, nil
	}
	return snapshot, check
}

// nextPage matches the next-page link of a GitHub API Link header.
var nextPage = regexp.MustCompile(`<([^>]+)>;\s*rel="next"`)

// githubAdvisories returns a fetch that reads a repository's published
// security advisories from the GitHub API under base, following its pages.
func githubAdvisories(base, token string) advisoryFetch {
	client := &http.Client{Timeout: databaseTimeout}
	return func(repo string) ([]repoAdvisory, error) {
		var all []repoAdvisory
		url := base + "/repos/" + repo + "/security-advisories?state=published&per_page=100"
		for page := 0; url != ""; page++ {
			if page == maxAdvisoryPages {
				return nil, fmt.Errorf("more than %d pages of advisories", maxAdvisoryPages)
			}
			request, err := http.NewRequest(http.MethodGet, url, nil)
			if err != nil {
				return nil, err
			}
			request.Header.Set("Accept", "application/vnd.github+json")
			request.Header.Set("X-GitHub-Api-Version", "2022-11-28")
			if token != "" {
				request.Header.Set("Authorization", "Bearer "+token)
			}
			response, err := client.Do(request)
			if err != nil {
				return nil, err
			}
			body, err := io.ReadAll(io.LimitReader(response.Body, maxDatabaseDocument))
			response.Body.Close()
			if err != nil {
				return nil, err
			}
			if response.StatusCode != http.StatusOK {
				return nil, fmt.Errorf("%s answered %s", url, response.Status)
			}
			var batch []repoAdvisory
			if err := json.Unmarshal(body, &batch); err != nil {
				return nil, fmt.Errorf("decode the advisories: %w", err)
			}
			if batch == nil {
				// null decodes without an error. A repository with no
				// advisories answers with an empty list.
				return nil, fmt.Errorf("%s answered with no advisory list", url)
			}
			all = append(all, batch...)
			url = ""
			if match := nextPage.FindStringSubmatch(response.Header.Get("Link")); match != nil {
				url = match[1]
			}
		}
		return all, nil
	}
}

// unlinkedWorkspaceModules returns the workspace modules that are not among
// the linked ones, sorted.
func unlinkedWorkspaceModules(workspace, linked []string) []string {
	isLinked := make(map[string]bool, len(linked))
	for _, module := range linked {
		isLinked[module] = true
	}
	var unlinked []string
	for _, module := range workspace {
		if !isLinked[module] {
			unlinked = append(unlinked, module)
		}
	}
	sort.Strings(unlinked)
	return unlinked
}

// liveWorkspaceCheck returns the check a workspace scan makes of the
// workspace itself. Go selects one version of each dependency across every
// module of a workspace, so a module the scanned packages do not link (a
// command-line tool, a test helper) can raise a version above the one the
// release builds. The scan would then judge code the release does not ship,
// so such a workspace is refused, by module name.
func liveWorkspaceCheck() func([]target) error {
	return func(targets []target) error {
		out, err := runBounded(listTimeout, "listing the workspace modules", func(ctx context.Context) *exec.Cmd {
			return workspaceModulesCommand(ctx, os.Environ())
		})
		if err != nil {
			return fmt.Errorf("list the workspace modules: %w", err)
		}
		workspace := strings.Fields(string(out))
		if len(workspace) == 0 {
			return errors.New("the workspace names no module")
		}
		var linked []string
		for _, tgt := range targets {
			out, err := runBounded(listTimeout, "listing linked workspace modules for "+targetLabel(tgt), func(ctx context.Context) *exec.Cmd {
				return linkedMainCommand(ctx, tgt, os.Environ())
			})
			if err != nil {
				return fmt.Errorf("list linked workspace modules for %s: %w", targetLabel(tgt), err)
			}
			linked = append(linked, strings.Fields(string(out))...)
		}
		if unlinked := unlinkedWorkspaceModules(workspace, linked); len(unlinked) > 0 {
			return fmt.Errorf("the workspace holds modules the scanned packages do not link, and their requirements can raise a dependency above the version the release builds: %s; scan in a workspace of only the linked modules", strings.Join(unlinked, ", "))
		}
		return nil
	}
}

// workspaceModulesCommand builds the `go list -m` that names every module of
// the environment's workspace.
func workspaceModulesCommand(ctx context.Context, env []string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "go", "list", "-m", "-f", "{{.Path}}")
	cmd.Env = append([]string{}, env...)
	return cmd
}

// linkedMainCommand builds the `go list -deps` that names the workspace
// module of every package the target links.
func linkedMainCommand(ctx context.Context, tgt target, env []string) *exec.Cmd {
	args := []string{"list", "-deps"}
	if tgt.tags != "" {
		args = append(args, "-tags", tgt.tags)
	}
	args = append(args, "-f", `{{with .Module}}{{if .Main}}{{.Path}}{{end}}{{end}}`)
	cmd := exec.CommandContext(ctx, "go", append(args, targetPackages(tgt)...)...)
	cmd.Env = targetEnv(tgt, env)
	return cmd
}
