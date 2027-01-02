package main

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// advisory builds a repository advisory with one Go entry per
// "package|range|patched" triple.
func advisory(ghsa, cve string, entries ...string) repoAdvisory {
	item := repoAdvisory{GHSA: ghsa, CVE: cve, Summary: "summary of " + ghsa}
	for _, entry := range entries {
		fields := strings.Split(entry, "|")
		var vulnerability struct {
			Package struct {
				Ecosystem string `json:"ecosystem"`
				Name      string `json:"name"`
			} `json:"package"`
			Range   string `json:"vulnerable_version_range"`
			Patched string `json:"patched_versions"`
		}
		vulnerability.Package.Ecosystem = "go"
		vulnerability.Package.Name = fields[0]
		vulnerability.Range = fields[1]
		vulnerability.Patched = fields[2]
		item.Vulnerabilities = append(item.Vulnerabilities, vulnerability)
	}
	return item
}

// repoFetch serves canned advisories by repository and records the calls.
func repoFetch(byRepo map[string][]repoAdvisory, calls *[]string) advisoryFetch {
	return func(repo string) ([]repoAdvisory, error) {
		*calls = append(*calls, repo)
		return byRepo[repo], nil
	}
}

// TestUpstreamAdvisoriesReportsWhatTheDatabaseDoesNotCarry verifies an advisory
// published on a dependency's repository blocks when it affects the linked
// version, and that one the database carries is left to the scanner.
func TestUpstreamAdvisoriesReportsWhatTheDatabaseDoesNotCarry(t *testing.T) {
	modules := []linkedModule{
		{Path: "github.com/jackc/pgx/v5", Version: "v5.9.2", Packages: []string{"github.com/jackc/pgx/v5", "github.com/jackc/pgx/v5/pgconn"}},
		{Path: "golang.org/x/net", Version: "v0.63.0", Packages: []string{"golang.org/x/net/idna"}},
	}
	var calls []string
	fetch := repoFetch(map[string][]repoAdvisory{
		"jackc/pgx": {
			advisory("GHSA-95fj-3fxw-g62g", "", "github.com/jackc/pgx/v5|>= 5.9.0, < 5.12.0|5.12.0"),
			advisory("GHSA-w9rp-vfrh-q8vv", "", "github.com/jackc/pgx/v5|<= 5.12.0|5.13.0"),
			advisory("GHSA-old0-old0-old0", "", "github.com/jackc/pgx/v5|< 5.5.4|5.5.4"),
			advisory("GHSA-v4v4-v4v4-v4v4", "", "github.com/jackc/pgx/v4|<= 4.18.3|"),
		},
		"golang/net": {
			advisory("GHSA-known-by-ghsa", "", "golang.org/x/net|< 0.64.0|0.64.0"),
			advisory("GHSA-known-by-cve0", "CVE-2026-97044", "golang.org/x/net|< 0.64.0|0.64.0"),
		},
	}, &calls)
	known := map[string]bool{"GHSA-known-by-ghsa": true, "CVE-2026-97044": true}

	found, err := upstreamAdvisories(modules, known, fetch)
	if err != nil {
		t.Fatalf("upstreamAdvisories: %v", err)
	}
	if len(found) != 2 || found[0].ID != "GHSA-95fj-3fxw-g62g" || found[1].ID != "GHSA-w9rp-vfrh-q8vv" {
		t.Fatalf("found = %+v, want the two pgx advisories for v5.9.2", found)
	}
	if found[0].Module != "github.com/jackc/pgx/v5" || found[0].Version != "v5.9.2" || found[0].Fixed != "5.12.0" {
		t.Fatalf("found[0] = %+v", found[0])
	}
	if !strings.Contains(found[0].Symbols[0], "jackc/pgx") || !strings.Contains(found[0].Symbols[0], "summary of GHSA-95fj-3fxw-g62g") {
		t.Fatalf("symbols = %q", found[0].Symbols)
	}
	if strings.Join(calls, ",") != "golang/net,jackc/pgx" {
		t.Fatalf("repositories read = %v, want each once in order", calls)
	}
}

// TestUpstreamAdvisoriesClearAfterTheUpgrade verifies the same advisories no
// longer apply once the build selects the patched version.
func TestUpstreamAdvisoriesClearAfterTheUpgrade(t *testing.T) {
	modules := []linkedModule{{Path: "github.com/jackc/pgx/v5", Version: "v5.13.0", Packages: []string{"github.com/jackc/pgx/v5"}}}
	var calls []string
	fetch := repoFetch(map[string][]repoAdvisory{"jackc/pgx": {
		advisory("GHSA-95fj-3fxw-g62g", "", "github.com/jackc/pgx/v5|>= 5.9.0, < 5.12.0|5.12.0"),
		advisory("GHSA-w9rp-vfrh-q8vv", "", "github.com/jackc/pgx/v5|<= 5.12.0|5.13.0"),
	}}, &calls)
	found, err := upstreamAdvisories(modules, map[string]bool{}, fetch)
	if err != nil || len(found) != 0 {
		t.Fatalf("found = %+v, err = %v; want nothing at v5.13.0", found, err)
	}
}

// TestUpstreamAdvisoryForAPackageNeedsThatPackageLinked verifies an advisory
// that names a package inside a module applies only when the build links it.
func TestUpstreamAdvisoryForAPackageNeedsThatPackageLinked(t *testing.T) {
	entry := advisory("GHSA-pkg0-pkg0-pkg0", "", "example.com/kit/exporter/grpc|< 2.0.0|2.0.0")
	for _, tc := range []struct {
		name     string
		packages []string
		want     int
	}{
		{"linked", []string{"example.com/kit", "example.com/kit/exporter/grpc"}, 1},
		{"a package below it linked", []string{"example.com/kit/exporter/grpc/internal"}, 1},
		{"only a sibling linked", []string{"example.com/kit/exporter/http", "example.com/kit/exporter/grpcx"}, 0},
	} {
		modules := []linkedModule{{Path: "example.com/kit", Version: "v1.4.0", Packages: tc.packages}}
		vanityHosts["example.com/kit"] = "example/kit"
		var calls []string
		found, err := upstreamAdvisories(modules, map[string]bool{}, repoFetch(map[string][]repoAdvisory{"example/kit": {entry}}, &calls))
		delete(vanityHosts, "example.com/kit")
		if err != nil || len(found) != tc.want {
			t.Fatalf("%s: found = %+v, err = %v, want %d", tc.name, found, err, tc.want)
		}
	}
}

// TestUpstreamAdvisoriesIgnoreOtherEcosystems verifies an entry for another
// package manager with the same name does not block a Go build.
func TestUpstreamAdvisoriesIgnoreOtherEcosystems(t *testing.T) {
	item := advisory("GHSA-npm0-npm0-npm0", "", "github.com/acme/lib|< 9.0.0|9.0.0")
	item.Vulnerabilities[0].Package.Ecosystem = "npm"
	modules := []linkedModule{{Path: "github.com/acme/lib", Version: "v1.0.0", Packages: []string{"github.com/acme/lib"}}}
	var calls []string
	found, err := upstreamAdvisories(modules, map[string]bool{}, repoFetch(map[string][]repoAdvisory{"acme/lib": {item}}, &calls))
	if err != nil || len(found) != 0 {
		t.Fatalf("found = %+v, err = %v", found, err)
	}
}

// TestUpstreamAdvisoriesFailClosed verifies a repository that cannot be read
// and a module with no known repository both fail the check.
func TestUpstreamAdvisoriesFailClosed(t *testing.T) {
	modules := []linkedModule{{Path: "github.com/acme/lib", Version: "v1.0.0", Packages: []string{"github.com/acme/lib"}}}
	_, err := upstreamAdvisories(modules, map[string]bool{}, func(string) ([]repoAdvisory, error) { return nil, errors.New("403 rate limited") })
	if err == nil || !strings.Contains(err.Error(), "acme/lib") || !strings.Contains(err.Error(), "403 rate limited") {
		t.Fatalf("err = %v, want the repository and the cause", err)
	}
	modules = append(modules, linkedModule{Path: "vanity.example/unmapped", Version: "v1.0.0"})
	_, err = upstreamAdvisories(modules, map[string]bool{}, func(string) ([]repoAdvisory, error) { return nil, nil })
	if err == nil || !strings.Contains(err.Error(), "vanity.example/unmapped") || !strings.Contains(err.Error(), "vanityHosts") {
		t.Fatalf("err = %v, want the unmapped module and where to add it", err)
	}
}

// TestUpstreamAdvisoriesClearsAPatchedVersion verifies an advisory whose range
// has no upper bound stops blocking once the linked version is the patched
// one, and still blocks below it.
func TestUpstreamAdvisoriesClearsAPatchedVersion(t *testing.T) {
	fetch := func(string) ([]repoAdvisory, error) {
		return []repoAdvisory{advisory("GHSA-9pr8-85xc-qhv7", "", "github.com/pion/webrtc/v4|>= 4.1.5| 4.2.28")}, nil
	}
	for _, tc := range []struct {
		version string
		blocks  bool
	}{
		{"v4.2.22", true},
		{"v4.2.28", false},
		{"v4.2.31", false},
	} {
		modules := []linkedModule{{Path: "github.com/pion/webrtc/v4", Version: tc.version, Packages: []string{"github.com/pion/webrtc/v4"}}}
		found, err := upstreamAdvisories(modules, map[string]bool{}, fetch)
		if err != nil {
			t.Fatalf("upstreamAdvisories at %s: %v", tc.version, err)
		}
		if got := len(found) == 1; got != tc.blocks {
			t.Errorf("pion/webrtc %s with range \">= 4.1.5\" patched in 4.2.28: blocks = %v, want %v", tc.version, got, tc.blocks)
		}
	}
}

// TestUpstreamAdvisoriesBlocksWhatItCannotPlace verifies an advisory whose
// entries do not say which Go package they are about counts against every
// linked module of its repository, with the range still deciding. Skipped,
// such an advisory would pass the gate unseen.
func TestUpstreamAdvisoriesBlocksWhatItCannotPlace(t *testing.T) {
	modules := []linkedModule{{Path: "github.com/jackc/pgx/v5", Version: "v5.9.2", Packages: []string{"github.com/jackc/pgx/v5", "github.com/jackc/pgx/v5/pgconn"}}}
	entry := func(ecosystem, name, vulnerable, patched string) repoAdvisory {
		item := advisory("GHSA-case-case-case", "", name+"|"+vulnerable+"|"+patched)
		item.Vulnerabilities[0].Package.Ecosystem = ecosystem
		return item
	}
	for _, tc := range []struct {
		name     string
		advisory repoAdvisory
		blocks   bool
	}{
		{"no package name", entry("go", "", "< 5.12.0", "5.12.0"), true},
		{"a package name of spaces", entry("go", "  ", "< 5.12.0", "5.12.0"), true},
		{"no package name, range below the linked version", entry("go", "", "< 5.5.0", ""), false},
		{"no package name, linked version patched", entry("go", "", ">= 5.0.0", "5.9.0"), false},
		{"spaces around the package name", entry("go", " github.com/jackc/pgx/v5 ", "< 5.12.0", ""), true},
		{"a package name in another letter case", entry("go", "github.com/Jackc/PGX/v5", "< 5.12.0", ""), true},
		{"a package below the module in another letter case", entry("go", "github.com/jackc/pgx/v5/PgConn", "< 5.12.0", ""), true},
		{"no ecosystem", entry("", "github.com/jackc/pgx/v5", "< 5.12.0", ""), true},
		{"no ecosystem and no package name", entry("", "", "", ""), true},
		{"spaces around the ecosystem", entry(" Go ", "github.com/jackc/pgx/v5", "< 5.12.0", ""), true},
		{"no entries", advisory("GHSA-case-case-case", ""), true},
		// Entries that say they are about something else stay skipped.
		{"another ecosystem", entry("npm", "github.com/jackc/pgx/v5", "< 5.12.0", ""), false},
		{"another ecosystem with no package name", entry("npm", "", "< 5.12.0", ""), false},
		{"another module of the repository", entry("go", "github.com/jackc/pgx/v4", "<= 4.18.3", ""), false},
		{"a package the build does not link", entry("go", "github.com/jackc/pgx/v5/pgxpool", "< 5.12.0", ""), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			found, err := upstreamAdvisories(modules, map[string]bool{}, func(string) ([]repoAdvisory, error) { return []repoAdvisory{tc.advisory}, nil })
			if err != nil {
				t.Fatalf("upstreamAdvisories: %v", err)
			}
			if got := len(found) == 1; got != tc.blocks {
				t.Errorf("advisory %+v: blocks = %v, want %v", tc.advisory.Vulnerabilities, got, tc.blocks)
			}
			if tc.blocks && len(found) == 1 && (found[0].Module != "github.com/jackc/pgx/v5" || found[0].Version != "v5.9.2") {
				t.Errorf("found = %+v, want it to name the linked module and version", found[0])
			}
		})
	}
}

// TestPatchedCovers covers the patched wordings repositories publish.
func TestPatchedCovers(t *testing.T) {
	for _, tc := range []struct {
		patched, version string
		want             bool
	}{
		{"4.2.28", "v4.2.28", true},
		{" 4.2.28", "v4.2.31", true},
		{"v4.2.28", "v4.2.28", true},
		{"4.2.28", "v4.2.27", false},
		{"4.2.28", "v4.2.28-rc.1", false},
		{"4.2.28", "v0.0.0-20260101000000-abcdefabcdef", false},
		// Several patched lines: only the highest is taken as covering.
		{"4.1.9, 4.2.28", "v4.2.28", true},
		{"4.1.9, 4.2.28", "v4.2.0", false},
		{"4.1.9, 4.2.28", "v4.1.9", false},
		// Wording the check cannot read keeps the advisory.
		{"", "v9.0.0", false},
		{" , ", "v9.0.0", false},
		{">= 4.2.28", "v9.0.0", false},
		{"4.2.28, see notes", "v9.0.0", false},
		{"none", "v9.0.0", false},
		{"4.2.28", "not-a-version", false},
	} {
		if got := patchedCovers(tc.patched, tc.version); got != tc.want {
			t.Errorf("patchedCovers(%q, %q) = %v, want %v", tc.patched, tc.version, got, tc.want)
		}
	}
}

// TestRangeContains covers the range wordings repositories publish.
func TestRangeContains(t *testing.T) {
	for _, tc := range []struct {
		vulnerable, version string
		want                bool
	}{
		{"< 5.14.0", "v5.13.0", true},
		{"< 5.14.0", "v5.14.0", false},
		{">= 5.9.0, < 5.12.0", "v5.9.2", true},
		{">= 5.9.0, < 5.12.0", "v5.8.0", false},
		{">= 5.9.0, < 5.12.0", "v5.12.0", false},
		{"<= 0.33.4", "v0.33.4", true},
		{"<= 0.33.4", "v0.33.5", false},
		{"<v1.1.0", "v1.0.1", true},
		{"<v1.1.0", "v1.1.0", false},
		{">= v0.11.0, <= v1.45.0", "v1.47.0", false},
		{"= 1.2.3", "v1.2.3", true},
		{"= 1.2.3", "v1.2.4", false},
		{"> 1.0.0", "v1.0.0", false},
		{"< 0.64.0", "v0.0.0-20260101000000-abcdefabcdef", true},
		// Wording the check cannot read keeps the advisory.
		{"all versions", "v1.0.0", true},
		{"", "v1.0.0", true},
		{"~> 1.2", "v9.0.0", true},
		{"< 2.0.0", "not-a-version", true},
	} {
		if got := rangeContains(tc.vulnerable, tc.version); got != tc.want {
			t.Errorf("rangeContains(%q, %q) = %v, want %v", tc.vulnerable, tc.version, got, tc.want)
		}
	}
}

// TestModuleRepo covers the hosts the gateway's modules come from.
func TestModuleRepo(t *testing.T) {
	for path, want := range map[string]string{
		"github.com/jackc/pgx/v5":              "jackc/pgx",
		"github.com/go-openapi/swag/yamlutils": "go-openapi/swag",
		"golang.org/x/net":                     "golang/net",
		"go.uber.org/automaxprocs":             "uber-go/automaxprocs",
		"gorm.io/gorm":                         "go-gorm/gorm",
		"gorm.io/driver/postgres":              "go-gorm/postgres",
		"gopkg.in/warnings.v0":                 "go-warnings/warnings",
		"gopkg.in/natefinch/lumberjack.v2":     "natefinch/lumberjack",
		"go.yaml.in/yaml/v3":                   "yaml/go-yaml",
		"go.opentelemetry.io/otel":             "open-telemetry/opentelemetry-go",
		"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetricgrpc": "open-telemetry/opentelemetry-go",
		"go.opentelemetry.io/contrib/detectors/gcp":                         "open-telemetry/opentelemetry-go-contrib",
		"go.opentelemetry.io/proto/otlp":                                    "open-telemetry/opentelemetry-proto-go",
		"google.golang.org/genproto/googleapis/rpc":                         "googleapis/go-genproto",
		"cloud.google.com/go/storage":                                       "googleapis/google-cloud-go",
	} {
		if got, ok := moduleRepo(path); !ok || got != want {
			t.Errorf("moduleRepo(%q) = %q, %v; want %q", path, got, ok, want)
		}
	}
	for _, path := range []string{"vanity.example/pkg", "github.com/onlyowner", "go.opentelemetry.iox/otel"} {
		if got, ok := moduleRepo(path); ok {
			t.Errorf("moduleRepo(%q) = %q, want no repository", path, got)
		}
	}
}

// TestParseLinkedModules verifies packages are grouped by module and a
// malformed line is refused.
func TestParseLinkedModules(t *testing.T) {
	modules, err := parseLinkedModules([]byte("b.example/two\tv2.0.0\tb.example/two/x\na.example/one\tv1.0.0\ta.example/one\n\nb.example/two\tv2.0.0\tb.example/two/y\n"))
	if err != nil {
		t.Fatalf("parseLinkedModules: %v", err)
	}
	if len(modules) != 2 || modules[0].Path != "a.example/one" || modules[1].Version != "v2.0.0" || strings.Join(modules[1].Packages, ",") != "b.example/two/x,b.example/two/y" {
		t.Fatalf("modules = %+v", modules)
	}
	if _, err := parseLinkedModules([]byte("a.example/one v1.0.0\n")); err == nil {
		t.Fatal("a line without tab-separated fields was accepted")
	}
}

// TestKnownAdvisories verifies IDs and aliases are both known, and that an
// empty or unreadable index is an error.
func TestKnownAdvisories(t *testing.T) {
	known, err := knownAdvisories(func(path string) ([]byte, error) {
		if path != "index/vulns.json" {
			t.Fatalf("fetched %q", path)
		}
		return []byte(`[{"id":"GO-2026-7051","aliases":["CVE-2026-97044","GHSA-aaaa-bbbb-cccc"]},{"id":"GO-2026-7052"}]`), nil
	})
	if err != nil || !known["GO-2026-7051"] || !known["CVE-2026-97044"] || !known["GHSA-aaaa-bbbb-cccc"] || !known["GO-2026-7052"] || known["GHSA-zzzz-zzzz-zzzz"] {
		t.Fatalf("known = %v, err = %v", known, err)
	}
	if _, err := knownAdvisories(func(string) ([]byte, error) { return []byte(`[]`), nil }); err == nil {
		t.Fatal("an empty index was accepted")
	}
	if _, err := knownAdvisories(func(string) ([]byte, error) { return nil, errors.New("offline") }); err == nil {
		t.Fatal("an unreadable index was accepted")
	}
}

// TestRunGatesUpstreamAdvisories verifies an upstream advisory blocks the run
// like a reachable one, and that a dated allow entry under its GHSA ID
// accepts it.
func TestRunGatesUpstreamAdvisories(t *testing.T) {
	scan := func(target) ([]byte, error) { return reportWith(), nil }
	published := func([]target) ([]reachable, error) {
		return []reachable{{ID: "GHSA-95fj-3fxw-g62g", Module: "github.com/jackc/pgx/v5", Version: "v5.9.2", Fixed: "5.12.0", Symbols: []string{"the advisory published upstream"}}}, nil
	}
	now := func() time.Time { return time.Date(2026, 12, 26, 0, 0, 0, 0, time.UTC) }

	err := run(options{allowFile: writeAllowFile(t, ""), upstream: published}, scan, now)
	if err == nil || !strings.Contains(err.Error(), "1 reachable vulnerabilities block this release") {
		t.Fatalf("err = %v, want the upstream advisory to block", err)
	}
	allow := writeAllowFile(t, "GHSA-95fj-3fxw-g62g 2026-12-31 the gateway does not use require_auth\n")
	if err := run(options{allowFile: allow, upstream: published}, scan, now); err != nil {
		t.Fatalf("an accepted upstream advisory blocked: %v", err)
	}
	failing := func([]target) ([]reachable, error) { return nil, errors.New("api unreachable") }
	if err := run(options{allowFile: allow, upstream: failing}, scan, now); err == nil || !strings.Contains(err.Error(), "api unreachable") {
		t.Fatalf("err = %v, want a failed upstream check to fail the run", err)
	}
}

// TestGithubAdvisoriesReadsEveryPage verifies the reader asks for a
// repository's published advisories, sends the token, follows the next-page
// link, and returns the advisories of every page.
func TestGithubAdvisoriesReadsEveryPage(t *testing.T) {
	var requests []string
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.URL.RequestURI())
		if got := r.Header.Get("Authorization"); got != "Bearer test-token" {
			t.Errorf("Authorization = %q", got)
		}
		if got := r.Header.Get("Accept"); got != "application/vnd.github+json" {
			t.Errorf("Accept = %q", got)
		}
		if r.URL.Query().Get("page") == "2" {
			w.Header().Set("Link", fmt.Sprintf(`<%s/repos/acme/lib/security-advisories?state=published&per_page=100&page=1>; rel="prev"`, server.URL))
			fmt.Fprint(w, `[{"ghsa_id":"GHSA-page-two0-0000","summary":"second","vulnerabilities":[{"package":{"ecosystem":"go","name":"github.com/acme/lib"},"vulnerable_version_range":"< 2.0.0","patched_versions":"2.0.0"}]}]`)
			return
		}
		w.Header().Set("Link", fmt.Sprintf(`<%s/repos/acme/lib/security-advisories?state=published&per_page=100&page=2>; rel="next", <%s/last>; rel="last"`, server.URL, server.URL))
		fmt.Fprint(w, `[{"ghsa_id":"GHSA-page-one0-0000","cve_id":"CVE-2026-0001","summary":"first","vulnerabilities":[]}]`)
	}))
	defer server.Close()

	advisories, err := githubAdvisories(server.URL, "test-token")("acme/lib")
	if err != nil {
		t.Fatalf("githubAdvisories: %v", err)
	}
	if len(advisories) != 2 || advisories[0].GHSA != "GHSA-page-one0-0000" || advisories[0].CVE != "CVE-2026-0001" || advisories[1].GHSA != "GHSA-page-two0-0000" {
		t.Fatalf("advisories = %+v", advisories)
	}
	entry := advisories[1].Vulnerabilities[0]
	if entry.Package.Ecosystem != "go" || entry.Package.Name != "github.com/acme/lib" || entry.Range != "< 2.0.0" || entry.Patched != "2.0.0" {
		t.Fatalf("entry = %+v", entry)
	}
	if len(requests) != 2 || requests[0] != "/repos/acme/lib/security-advisories?state=published&per_page=100" || !strings.HasSuffix(requests[1], "&page=2") {
		t.Fatalf("requests = %v", requests)
	}
}

// TestGithubAdvisoriesFailsOnABadAnswer verifies an error status, a body that
// is not the expected JSON, a failure on a later page, and endless paging are
// all errors: none may be read as "no advisories".
func TestGithubAdvisoriesFailsOnABadAnswer(t *testing.T) {
	for name, handler := range map[string]func(server **httptest.Server) http.HandlerFunc{
		"rate limited": func(**httptest.Server) http.HandlerFunc {
			return func(w http.ResponseWriter, r *http.Request) {
				http.Error(w, `{"message":"rate limit"}`, http.StatusForbidden)
			}
		},
		"not found": func(**httptest.Server) http.HandlerFunc {
			return func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) }
		},
		"malformed": func(**httptest.Server) http.HandlerFunc {
			return func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `[{"ghsa_id":`) }
		},
		"an object, not a list": func(**httptest.Server) http.HandlerFunc {
			return func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"message":"moved"}`) }
		},
		"second page fails": func(server **httptest.Server) http.HandlerFunc {
			return func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("page") == "2" {
					http.Error(w, "boom", http.StatusBadGateway)
					return
				}
				w.Header().Set("Link", fmt.Sprintf(`<%s/x?page=2>; rel="next"`, (*server).URL))
				fmt.Fprint(w, `[]`)
			}
		},
		"paging never ends": func(server **httptest.Server) http.HandlerFunc {
			return func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Link", fmt.Sprintf(`<%s/x?page=again>; rel="next"`, (*server).URL))
				fmt.Fprint(w, `[]`)
			}
		},
	} {
		var server *httptest.Server
		server = httptest.NewServer(handler(&server))
		advisories, err := githubAdvisories(server.URL, "")("acme/lib")
		server.Close()
		if err == nil {
			t.Errorf("%s: no error, advisories = %+v", name, advisories)
		}
	}
}

// TestGithubAdvisoriesSendsNoEmptyToken verifies a run without a token makes
// an anonymous request instead of sending an empty credential.
func TestGithubAdvisoriesSendsNoEmptyToken(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, sent := r.Header["Authorization"]; sent {
			t.Errorf("Authorization sent without a token: %q", r.Header.Get("Authorization"))
		}
		fmt.Fprint(w, `[]`)
	}))
	defer server.Close()
	if advisories, err := githubAdvisories(server.URL, "")("acme/lib"); err != nil || len(advisories) != 0 {
		t.Fatalf("advisories = %+v, err = %v", advisories, err)
	}
}

// TestBadAdvisoryAnswersAreErrors verifies answers that decode but are not
// the expected records fail the check: an index entry with no ID, a null
// advisory list, and a repository advisory with no ID. An empty list of
// repository advisories stays a valid answer.
func TestBadAdvisoryAnswersAreErrors(t *testing.T) {
	for name, index := range map[string]string{"entry with no ID": `[{}]`, "null": `null`, "ID missing beside a good entry": `[{"id":"GO-2026-0001"},{"aliases":["CVE-2026-0001"]}]`} {
		if known, err := knownAdvisories(func(string) ([]byte, error) { return []byte(index), nil }); err == nil {
			t.Errorf("index %s: known = %v, no error", name, known)
		}
	}
	answer := func(body string) (*httptest.Server, advisoryFetch) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, body) }))
		return server, githubAdvisories(server.URL, "")
	}
	server, fetch := answer(`null`)
	if advisories, err := fetch("acme/lib"); err == nil {
		t.Errorf("a null advisory list: advisories = %+v, no error", advisories)
	}
	server.Close()
	server, fetch = answer(`[]`)
	if advisories, err := fetch("acme/lib"); err != nil || len(advisories) != 0 {
		t.Errorf("an empty advisory list: advisories = %+v, err = %v; want a valid empty answer", advisories, err)
	}
	server.Close()

	modules := []linkedModule{{Path: "github.com/acme/lib", Version: "v1.0.0", Packages: []string{"github.com/acme/lib"}}}
	unnamed := advisory("", "", "github.com/acme/lib|< 9.0.0|9.0.0")
	var calls []string
	found, err := upstreamAdvisories(modules, map[string]bool{}, repoFetch(map[string][]repoAdvisory{"acme/lib": {unnamed}}, &calls))
	if err == nil || !strings.Contains(err.Error(), "acme/lib") {
		t.Errorf("a repository advisory with no ID: found = %+v, err = %v; want an error naming the repository", found, err)
	}
}

// proxyModule writes one module version into a file-based module proxy.
func proxyModule(t *testing.T, proxy, servedPath, declaredPath, version, pkg string, requires ...string) {
	t.Helper()
	dir := filepath.Join(proxy, servedPath, "@v")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	goMod := "module " + declaredPath + "\n\ngo 1.21\n"
	for _, requirement := range requires {
		goMod += "\nrequire " + requirement + "\n"
	}
	source := "package " + pkg + "\n\nfunc Name() string { return \"" + version + "\" }\n"
	for name, body := range map[string]string{
		version + ".mod":  goMod,
		version + ".info": `{"Version":"` + version + `","Time":"2026-01-01T00:00:00Z"}`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	archive, err := os.Create(filepath.Join(dir, version+".zip"))
	if err != nil {
		t.Fatal(err)
	}
	defer archive.Close()
	writer := zip.NewWriter(archive)
	for name, body := range map[string]string{"go.mod": goMod, pkg + ".go": source} {
		entry, err := writer.Create(servedPath + "@" + version + "/" + name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := entry.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestLinkedModulesReportTheVersionThatIsBuilt runs the real `go list` over a
// module with every kind of replacement, offline, and verifies the version
// the upstream check judges is the one whose code is built: the replacement
// version for a module replaced by another version of itself, and the
// required version for an unreplaced module and for a fork, whose advisories
// are published against the upstream version it is based on.
func TestLinkedModulesReportTheVersionThatIsBuilt(t *testing.T) {
	work := t.TempDir()
	proxy := filepath.Join(work, "proxy")
	proxyModule(t, proxy, "example.test/down", "example.test/down", "v1.0.0", "down")
	proxyModule(t, proxy, "example.test/up", "example.test/up", "v1.5.0", "up")
	proxyModule(t, proxy, "example.test/plain", "example.test/plain", "v1.2.0", "plain")
	proxyModule(t, proxy, "example.test/fork", "example.test/orig", "v0.9.0", "orig")
	app := filepath.Join(work, "app")
	if err := os.MkdirAll(app, 0o755); err != nil {
		t.Fatal(err)
	}
	goMod := `module example.test/app

go 1.21

require (
	example.test/down v1.5.0
	example.test/up v1.0.0
	example.test/plain v1.2.0
	example.test/orig v1.5.0
)

replace example.test/down => example.test/down v1.0.0

replace example.test/up => example.test/up v1.5.0

replace example.test/orig => example.test/fork v0.9.0
`
	source := `package main

import (
	"example.test/down"
	"example.test/orig"
	"example.test/plain"
	"example.test/up"
)

func main() { _ = down.Name() + up.Name() + plain.Name() + orig.Name() }
`
	for name, body := range map[string]string{"go.mod": goMod, "main.go": source} {
		if err := os.WriteFile(filepath.Join(app, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	env := append(os.Environ(), "GOPROXY=file://"+filepath.ToSlash(proxy), "GOSUMDB=off", "GOFLAGS=-mod=mod -modcacherw", "GOMODCACHE="+filepath.Join(work, "modcache"), "GOTOOLCHAIN=local")
	cmd := linkedCommand(context.Background(), target{packages: []string{"."}}, env)
	cmd.Dir = app
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list: %v\n%s", err, stderr.String())
	}
	modules, err := parseLinkedModules(out)
	if err != nil {
		t.Fatalf("parseLinkedModules: %v\n%s", err, out)
	}
	got := map[string]string{}
	for _, module := range modules {
		got[module.Path] = module.Version
	}
	want := map[string]string{
		"example.test/down":  "v1.0.0", // replaced by an older version of itself
		"example.test/up":    "v1.5.0", // replaced by a newer version of itself
		"example.test/plain": "v1.2.0", // not replaced
		"example.test/orig":  "v1.5.0", // a fork: judged at the upstream version
	}
	for path, version := range want {
		if got[path] != version {
			t.Errorf("%s is judged at %q, want %q", path, got[path], version)
		}
	}
	if len(got) != len(want) {
		t.Errorf("modules = %v, want exactly %v", got, want)
	}
}

// TestUnreadableRangePartKeepsTheAdvisory verifies wording the check cannot
// read keeps the advisory wherever it stands in the range, also after a part
// that the version does not satisfy.
func TestUnreadableRangePartKeepsTheAdvisory(t *testing.T) {
	for _, tc := range []struct {
		vulnerable, version string
		want                bool
	}{
		{">= 2.0.0, < 2.3.0 || < 1.5.0", "v1.4.0", true},
		{">= 2.0.0, about 1.x", "v1.4.0", true},
		{">= 2.0.0, < not-a-version", "v1.4.0", true},
		{">= 2.0.0, ~> 1.4", "v1.4.0", true},
		// Readable parts still have to hold together.
		{">= 2.0.0, < 2.3.0", "v1.4.0", false},
		{">= 2.0.0, < 2.3.0", "v2.1.0", true},
	} {
		if got := rangeContains(tc.vulnerable, tc.version); got != tc.want {
			t.Errorf("rangeContains(%q, %q) = %v, want %v", tc.vulnerable, tc.version, got, tc.want)
		}
	}
}

// TestAdvisoryNamedWithoutTheMajorSuffixMatchesTheModule verifies an advisory
// that names a module without its /vN suffix, as GitHub advisories often do,
// is judged against the linked /vN module, and that an advisory for another
// major version's path is not.
func TestAdvisoryNamedWithoutTheMajorSuffixMatchesTheModule(t *testing.T) {
	v5 := linkedModule{Path: "github.com/acme/lib/v5", Version: "v5.1.0", Packages: []string{"github.com/acme/lib/v5", "github.com/acme/lib/v5/conn"}}
	v1 := linkedModule{Path: "github.com/acme/lib", Version: "v1.9.0", Packages: []string{"github.com/acme/lib"}}
	paths := func(modules []linkedModule) string {
		var out []string
		for _, module := range modules {
			out = append(out, module.Path)
		}
		return strings.Join(out, ",")
	}
	for _, tc := range []struct {
		name   string
		linked []linkedModule
		want   string
	}{
		{"github.com/acme/lib", []linkedModule{v5}, "github.com/acme/lib/v5"},
		{"github.com/acme/lib/v5", []linkedModule{v5}, "github.com/acme/lib/v5"},
		{"github.com/acme/lib/v4", []linkedModule{v5}, ""},
		// A package named without the suffix applies when the build links it.
		{"github.com/acme/lib/conn", []linkedModule{v5}, "github.com/acme/lib/v5"},
		{"github.com/acme/lib/v5/conn", []linkedModule{v5}, "github.com/acme/lib/v5"},
		{"github.com/acme/lib/unlinked", []linkedModule{v5}, ""},
		// Both majors are linked: the bare name can mean either, so the
		// range is checked against each.
		{"github.com/acme/lib", []linkedModule{v1, v5}, "github.com/acme/lib,github.com/acme/lib/v5"},
		{"github.com/acme/libother", []linkedModule{v1, v5}, ""},
	} {
		if got := paths(affectedModules(tc.linked, tc.name)); got != tc.want {
			t.Errorf("affectedModules(%q) = %q, want %q", tc.name, got, tc.want)
		}
	}

	var calls []string
	bare := advisory("GHSA-bare-0000-0001", "", "github.com/acme/lib|< 5.2.0|5.2.0")
	found, err := upstreamAdvisories([]linkedModule{v5}, map[string]bool{}, repoFetch(map[string][]repoAdvisory{"acme/lib": {bare}}, &calls))
	if err != nil || len(found) != 1 || found[0].Module != "github.com/acme/lib/v5" || found[0].Version != "v5.1.0" {
		t.Fatalf("a bare-path advisory whose range holds the linked version: found = %+v, err = %v; want it to block", found, err)
	}
	old := advisory("GHSA-bare-0000-0002", "", "github.com/acme/lib|< 4.3.0|4.3.0")
	found, err = upstreamAdvisories([]linkedModule{v5}, map[string]bool{}, repoFetch(map[string][]repoAdvisory{"acme/lib": {old}}, &calls))
	if err != nil || len(found) != 0 {
		t.Fatalf("a bare-path advisory fixed before the linked version: found = %+v, err = %v; want none", found, err)
	}
}
