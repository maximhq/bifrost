package main

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// fakeScanner writes an executable shell script that stands in for
// govulncheck: it records its arguments and the GOWORK, GOARCH and GOOS it
// saw to a file next to it, prints body, and exits with code. It returns the
// script's path and the path of the record.
func fakeScanner(t *testing.T, body string, code int) (string, string) {
	t.Helper()
	dir := t.TempDir()
	record := filepath.Join(dir, "record.txt")
	out := filepath.Join(dir, "out.json")
	if err := os.WriteFile(out, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\n" +
		"printf 'args=%s\\nGOWORK=%s\\nGOARCH=%s\\nGOOS=%s\\n' \"$*\" \"$GOWORK\" \"$GOARCH\" \"$GOOS\" > '" + record + "'\n" +
		"cat '" + out + "'\n" +
		"exit " + strconv.Itoa(code) + "\n"
	path := filepath.Join(dir, "govulncheck")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path, record
}

// readRecord returns what a fake scanner recorded about its invocation.
func readRecord(t *testing.T, record string) string {
	t.Helper()
	data, err := os.ReadFile(record)
	if err != nil {
		t.Fatalf("the fake scanner did not run: %v", err)
	}
	return string(data)
}

// TestScannerCommandTargetsTheBuild verifies the scanner is told which
// packages, architecture and build tags to load, in module mode, with GOOS,
// CGO_ENABLED and CC left as the environment sets them.
func TestScannerCommandTargetsTheBuild(t *testing.T) {
	t.Setenv("GOVULNDB", "")
	env := []string{"PATH=/bin", "GOARCH=amd64", "GOOS=darwin", "CGO_ENABLED=1", "CC=oa64-clang"}
	cmd := scannerCommand(context.Background(), "/opt/govulncheck", target{arch: "arm64", tags: "netgo,osusergo,sqlite_static"}, []string{"./bifrost-http"}, env)
	if got := strings.Join(cmd.Args, " "); got != "/opt/govulncheck -format json -db https://vuln.go.dev -tags netgo,osusergo,sqlite_static ./bifrost-http" {
		t.Fatalf("args = %q", got)
	}
	joined := strings.Join(cmd.Env, " ")
	for _, want := range []string{"GOWORK=off", "GOOS=darwin", "CGO_ENABLED=1", "CC=oa64-clang"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("env = %q, want %s", joined, want)
		}
	}
	if !strings.HasSuffix(joined, "GOARCH=arm64") {
		t.Fatalf("env = %q, want a final GOARCH=arm64 overriding the environment's", joined)
	}
	host := scannerCommand(context.Background(), "/opt/govulncheck", target{}, []string{"./a", "./b"}, []string{"PATH=/bin"})
	if strings.Contains(strings.Join(host.Env, " "), "GOARCH=") || slices.Contains(host.Args, "-tags") {
		t.Fatalf("a host scan must not set GOARCH or tags: %v %v", host.Env, host.Args)
	}
	if got := strings.Join(host.Args[len(host.Args)-2:], " "); got != "./a ./b" {
		t.Fatalf("packages = %q, want every positional pattern passed through", got)
	}
}

// TestInstallEnvIsAHostEnvironment verifies the scanner is built for the
// machine running the gate, whatever target the job exported: no GOOS,
// GOARCH, CC, CXX, CGO_ENABLED or GOFLAGS, and GOBIN set to the install
// directory.
func TestInstallEnvIsAHostEnvironment(t *testing.T) {
	env := installEnv([]string{"PATH=/bin", "HOME=/home/runner", "GOOS=windows", "GOARCH=amd64", "CC=x86_64-w64-mingw32-gcc", "CXX=x86_64-w64-mingw32-g++", "CGO_ENABLED=1", "GOFLAGS=-tags=netgo", "GOBIN=/somewhere"}, "/tmp/vulngate-bin")
	for _, entry := range env {
		name, _, _ := strings.Cut(entry, "=")
		switch name {
		case "GOOS", "GOARCH", "CC", "CXX", "CGO_ENABLED", "GOFLAGS":
			t.Fatalf("install env keeps the target setting %s: %v", entry, env)
		}
	}
	if !slices.Contains(env, "GOBIN=/tmp/vulngate-bin") || slices.Contains(env, "GOBIN=/somewhere") {
		t.Fatalf("install env = %v, want only GOBIN=/tmp/vulngate-bin", env)
	}
	if !slices.Contains(env, "PATH=/bin") || !slices.Contains(env, "HOME=/home/runner") {
		t.Fatalf("install env = %v, want the rest of the environment kept", env)
	}
}

// TestInstallScannerFailureBlocks verifies a scanner that cannot be installed
// is an error naming the pinned version, not a skipped scan. GOPROXY=off and
// an empty module cache make the install fail without the network.
func TestInstallScannerFailureBlocks(t *testing.T) {
	t.Setenv("GOPROXY", "off")
	t.Setenv("GOMODCACHE", t.TempDir())
	t.Setenv("GOFLAGS", "-modcacherw")
	_, err := installScanner(t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "install govulncheck "+govulncheckVersion) {
		t.Fatalf("err = %v, want the failed install of the pinned version", err)
	}
}

// TestResolveScannerUsesTheGivenBinary verifies -scanner names an installed
// govulncheck that is used as is, and that a path that is missing or not an
// executable file is an error, never a fallback to another scanner.
func TestResolveScannerUsesTheGivenBinary(t *testing.T) {
	path, _ := fakeScanner(t, "", 0)
	got, err := resolveScanner(path)
	if abs, _ := filepath.Abs(path); err != nil || got != abs {
		t.Fatalf("got=%q err=%v, want %q", got, err, path)
	}
	missing := filepath.Join(t.TempDir(), "govulncheck")
	if _, err := resolveScanner(missing); err == nil || !strings.Contains(err.Error(), missing) {
		t.Fatalf("err = %v, want a missing scanner named in the error", err)
	}
	plain := filepath.Join(t.TempDir(), "govulncheck")
	if err := os.WriteFile(plain, []byte("not a program"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveScanner(plain); err == nil {
		t.Fatal("a file that is not executable was accepted as the scanner")
	}
	if _, err := resolveScanner(t.TempDir()); err == nil {
		t.Fatal("a directory was accepted as the scanner")
	}
}

// TestParseArgsTakesTheScannerPath verifies -scanner is read with the other
// flags and the positional packages.
func TestParseArgsTakesTheScannerPath(t *testing.T) {
	opts, err := parseArgs([]string{"-allow", "../vulnallow.txt", "-scanner", "/opt/bin/govulncheck", "-tags", "sqlite_static", "./bifrost-http"})
	if err != nil {
		t.Fatalf("parseArgs: %v", err)
	}
	if opts.scannerPath != "/opt/bin/govulncheck" || !slices.Equal(opts.packages, []string{"./bifrost-http"}) {
		t.Fatalf("opts = %+v", opts)
	}
}

// TestLiveScannerRunsTheGivenBinary verifies a live scan runs the binary
// -scanner names, over the requested packages, in module mode with the
// target's GOARCH, and returns its report.
func TestLiveScannerRunsTheGivenBinary(t *testing.T) {
	report := string(reportWith([]string{appRoot}))
	path, record := fakeScanner(t, report, 0)
	t.Setenv("GOOS", "linux")
	t.Setenv("GOWORK", "")
	scan, _, err := newScanner(options{allowFile: "vulnallow.txt", scannerPath: path, packages: []string{"./cmd/server"}})
	if err != nil {
		t.Fatalf("newScanner: %v", err)
	}
	data, err := scan(target{arch: "arm64", tags: "sqlite_static"})
	if err != nil || string(data) != report {
		t.Fatalf("data=%q err=%v", data, err)
	}
	got := readRecord(t, record)
	for _, want := range []string{"args=-format json -db https://vuln.go.dev -tags sqlite_static ./cmd/server", "GOWORK=off", "GOARCH=arm64", "GOOS=linux"} {
		if !strings.Contains(got, want) {
			t.Fatalf("the scanner saw %q, want %s", got, want)
		}
	}
}

// TestNewScannerRefusesAMissingScannerPath verifies a -scanner path that does
// not exist fails before any scan, instead of installing another scanner.
func TestNewScannerRefusesAMissingScannerPath(t *testing.T) {
	t.Setenv("GOPROXY", "off")
	missing := filepath.Join(t.TempDir(), "govulncheck")
	if _, _, err := newScanner(options{allowFile: "vulnallow.txt", scannerPath: missing, packages: []string{"./..."}}); err == nil || !strings.Contains(err.Error(), missing) {
		t.Fatalf("err = %v, want the missing scanner path named", err)
	}
}

// TestLiveScannerFailsOnANonZeroExit verifies a scanner that exits non-zero
// fails the scan even when it already printed a config record and roots: with
// -format json govulncheck exits zero whether or not it finds anything, so a
// non-zero exit means the scan did not finish (a database error, a package
// that did not load).
func TestLiveScannerFailsOnANonZeroExit(t *testing.T) {
	path, _ := fakeScanner(t, string(reportWith([]string{appRoot})), 1)
	scan := liveScanner(path, []string{"./cmd/server"})
	if data, err := scan(target{}); err == nil {
		t.Fatalf("a scanner that exited 1 passed with %q", data)
	}
	if err := runWithScanner(t, scan); err == nil {
		t.Fatal("the gate passed although the scanner exited non-zero")
	}
}

// runWithScanner runs the gate over one target with an empty policy and the
// fixture roots, and returns its result.
func runWithScanner(t *testing.T, scan scanner) error {
	t.Helper()
	return run(options{allowFile: writeAllowFile(t, ""), packages: []string{"./cmd/server"}}, scan, listOf(appRoot), fixedClock(time.Now()))
}

// TestLiveScannerPassesACleanScan verifies a scanner that exits zero with a
// clean report for the listed roots passes the whole gate.
func TestLiveScannerPassesACleanScan(t *testing.T) {
	path, _ := fakeScanner(t, string(reportWith([]string{appRoot})), 0)
	if err := runWithScanner(t, liveScanner(path, []string{"./cmd/server"})); err != nil {
		t.Fatalf("a clean live scan failed the gate: %v", err)
	}
}

// TestExecuteLiveModeUsesTheScannerPath runs the whole command in live mode
// with -scanner pointing at a fake scanner over this module. The fake reports
// a reachable advisory, so the gate must fail, and it must have run the fake.
func TestExecuteLiveModeUsesTheScannerPath(t *testing.T) {
	reachable, err := os.ReadFile("testdata/reachable.json")
	if err != nil {
		t.Fatal(err)
	}
	path, record := fakeScanner(t, string(reachable), 0)
	err = execute([]string{"-allow", "testdata/emptyallow.txt", "-scanner", path, "./..."}, fixedClock(time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)))
	if err == nil || !strings.Contains(err.Error(), "1 reachable") {
		t.Fatalf("err = %v, want the fake scanner's advisory to block", err)
	}
	if got := readRecord(t, record); !strings.Contains(got, "args=-format json -db https://vuln.go.dev ./...") {
		t.Fatalf("the scanner saw %q", got)
	}
}

// fakeGo puts a go command on PATH that installs a fake scanner printing
// report into GOBIN (or fails the install when installCode is not zero) and
// answers go list with this module's package.
func fakeGo(t *testing.T, report string, installCode int) {
	t.Helper()
	dir := t.TempDir()
	out := filepath.Join(dir, "report.json")
	if err := os.WriteFile(out, []byte(report), 0o600); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\n" +
		"case \"$1\" in\n" +
		"install)\n" +
		"  [ " + strconv.Itoa(installCode) + " -eq 0 ] || exit " + strconv.Itoa(installCode) + "\n" +
		"  printf '#!/bin/sh\\ncat %s\\n' '" + out + "' > \"$GOBIN/govulncheck\"\n" +
		"  chmod +x \"$GOBIN/govulncheck\" ;;\n" +
		"list) if [ \"$2\" = -m ]; then echo '{\"Path\": \"github.com/maximhq/bifrost/tools/vulngate\", \"Main\": true}'; else echo github.com/maximhq/bifrost/tools/vulngate; fi ;;\n" +
		"esac\n"
	if err := os.WriteFile(filepath.Join(dir, "go"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// TestExecuteRemovesTheScannerItInstalled verifies the scanner the command
// installs for itself lives in a temporary directory the run removes, after a
// scan and after a failed install.
func TestExecuteRemovesTheScannerItInstalled(t *testing.T) {
	clean, err := os.ReadFile("testdata/clean.json")
	if err != nil {
		t.Fatal(err)
	}
	for name, code := range map[string]int{"installed": 0, "install failed": 1} {
		tmp := t.TempDir()
		t.Setenv("TMPDIR", tmp)
		fakeGo(t, string(clean), code)
		err := execute([]string{"-allow", "testdata/emptyallow.txt", "./..."}, fixedClock(time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)))
		if (err == nil) != (code == 0) {
			t.Fatalf("%s: err = %v", name, err)
		}
		if left, _ := os.ReadDir(tmp); len(left) != 0 {
			t.Fatalf("%s: the run left %v in the temporary directory", name, left)
		}
	}
}

// TestResolveScannerRunsTheNamedFile verifies a bare -scanner file name runs
// the file in the working directory that was checked, not a program of the
// same name found on PATH.
func TestResolveScannerRunsTheNamedFile(t *testing.T) {
	local, _ := fakeScanner(t, "local", 0)
	other, _ := fakeScanner(t, "from PATH", 0)
	t.Chdir(filepath.Dir(local))
	t.Setenv("PATH", filepath.Dir(other)+string(os.PathListSeparator)+os.Getenv("PATH"))
	binary, err := resolveScanner("govulncheck")
	if err != nil {
		t.Fatalf("resolveScanner: %v", err)
	}
	data, err := liveScanner(binary, []string{"./..."})(target{})
	if err != nil || string(data) != "local" {
		t.Fatalf("data=%q err=%v, want the checked file in the working directory to run", data, err)
	}
}
