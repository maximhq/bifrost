package main

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// gateDay is the clock the package and root tests run the gate at.
func gateDay() time.Time { return time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC) }

// TestParseArgsTakesPackagePatternsAndAScanner verifies the positional
// arguments are the package patterns to scan, defaulting to every package of
// the module, and that -scanner names an installed scanner.
func TestParseArgsTakesPackagePatternsAndAScanner(t *testing.T) {
	opts, err := parseArgs(nil)
	if err != nil {
		t.Fatalf("parseArgs: %v", err)
	}
	if strings.Join(opts.packages, " ") != "./..." || opts.scannerPath != "" {
		t.Fatalf("defaults: packages=%v scanner=%q, want [./...] and no scanner", opts.packages, opts.scannerPath)
	}
	opts, err = parseArgs([]string{"-allow", "../transports/vulnallow.txt", "-tags", "sqlite_static", "-scanner", "/opt/govulncheck", "./bifrost-http", "./cmd/other"})
	if err != nil {
		t.Fatalf("parseArgs: %v", err)
	}
	if strings.Join(opts.packages, " ") != "./bifrost-http ./cmd/other" {
		t.Fatalf("packages = %v", opts.packages)
	}
	if opts.scannerPath != "/opt/govulncheck" || opts.allowFile != "../transports/vulnallow.txt" || opts.tags != "sqlite_static" {
		t.Fatalf("options = %+v", opts)
	}
	if _, err := parseArgs([]string{"-no-such-flag"}); err == nil {
		t.Fatal("parseArgs accepted an unknown flag")
	}
}

// TestRunScansTheRequestedPackages verifies the package patterns reach every
// target the gate scans, so a scan of ./bifrost-http is not silently a scan
// of the whole module.
func TestRunScansTheRequestedPackages(t *testing.T) {
	var scanned []target
	scan := func(tgt target) ([]byte, error) {
		scanned = append(scanned, tgt)
		return reportWith(), nil
	}
	opts := options{allowFile: writeAllowFile(t, ""), arches: []string{"amd64", "arm64"}, packages: []string{"./bifrost-http"}}
	if err := run(opts, scan, gateDay); err != nil {
		t.Fatalf("run: %v", err)
	}
	if len(scanned) != 2 {
		t.Fatalf("scanned %d targets, want 2", len(scanned))
	}
	for _, tgt := range scanned {
		if strings.Join(tgt.packages, " ") != "./bifrost-http" {
			t.Fatalf("target %+v does not carry the requested packages", tgt)
		}
	}
}

// TestScannerCommandScansTheTargetPackages verifies the scanner process gets
// the package patterns as its last arguments.
func TestScannerCommandScansTheTargetPackages(t *testing.T) {
	cmd := scannerCommand(context.Background(), "/tmp/govulncheck", target{tags: "sqlite_static", packages: []string{"./bifrost-http"}}, []string{"PATH=/bin"})
	if args := strings.Join(cmd.Args, " "); args != "/tmp/govulncheck -format json -tags sqlite_static ./bifrost-http" {
		t.Fatalf("args = %q", args)
	}
}

// TestLiveScannerUsesTheGivenScannerWithoutInstalling verifies a scanner named
// with -scanner is run as it is: nothing is installed.
func TestLiveScannerUsesTheGivenScannerWithoutInstalling(t *testing.T) {
	binary, argsFile := fakeScanner(t, 0)
	install := func() (string, error) {
		t.Fatal("the scanner was installed although one was given")
		return "", nil
	}
	out, err := liveScanner(binary, install)(target{packages: []string{"./bifrost-http"}})
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if !strings.Contains(string(out), `"roots"`) {
		t.Fatalf("scanner output = %q", out)
	}
	args, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(args)); got != "-format json ./bifrost-http" {
		t.Fatalf("scanner args = %q", got)
	}
}

// TestLiveScannerInstallsWhenNoScannerIsGiven verifies the pinned scanner is
// installed once, on first use, when -scanner is not set.
func TestLiveScannerInstallsWhenNoScannerIsGiven(t *testing.T) {
	binary, _ := fakeScanner(t, 0)
	installs := 0
	scan := liveScanner("", func() (string, error) {
		installs++
		return binary, nil
	})
	for range 2 {
		if _, err := scan(target{}); err != nil {
			t.Fatalf("scan: %v", err)
		}
	}
	if installs != 1 {
		t.Fatalf("installed %d times, want once", installs)
	}
}

// TestLiveScannerBlocksOnANonZeroExit verifies a scanner that wrote a complete
// clean report and then exited non-zero fails the scan: the exit status says
// the scan did not finish as it should, whatever it printed.
func TestLiveScannerBlocksOnANonZeroExit(t *testing.T) {
	binary, _ := fakeScanner(t, 3)
	scan := liveScanner(binary, func() (string, error) { return "", nil })
	if _, err := scan(target{}); err == nil {
		t.Fatal("a scanner that exited non-zero passed")
	}
	opts := options{allowFile: writeAllowFile(t, "")}
	if err := run(opts, scan, gateDay); err == nil {
		t.Fatal("the gate passed although the scanner exited non-zero")
	}
}

// TestInstallEnvDropsTargetCompilers verifies the scanner is built for the
// machine running the gate: the target's C compilers, OS and architecture the
// release job exports are not used for it.
func TestInstallEnvDropsTargetCompilers(t *testing.T) {
	env := installEnv([]string{"PATH=/bin", "GOOS=windows", "GOARCH=amd64", "CC=x86_64-w64-mingw32-gcc", "CXX=x86_64-w64-mingw32-g++", "HOME=/home/runner"}, "/tmp/bin")
	for _, entry := range env {
		name, _, _ := strings.Cut(entry, "=")
		switch name {
		case "GOOS", "GOARCH", "CC", "CXX":
			t.Fatalf("install env keeps %s: %v", entry, env)
		}
	}
	joined := strings.Join(env, " ")
	if !strings.Contains(joined, "PATH=/bin") || !strings.Contains(joined, "HOME=/home/runner") || !strings.Contains(joined, "GOBIN=/tmp/bin") {
		t.Fatalf("install env = %v", env)
	}
}

// TestListCommandLoadsTheScanConfiguration verifies the package list the
// roots are checked against is loaded with the scan's own settings.
func TestListCommandLoadsTheScanConfiguration(t *testing.T) {
	cmd := listCommand(context.Background(), target{arch: "arm64", tags: "sqlite_static", packages: []string{"./bifrost-http"}}, []string{"PATH=/bin", "GOWORK=/x/go.work", "GOARCH=amd64"})
	args := cmd.Args
	if len(args) < 3 || filepath.Base(args[0]) != "go" || args[1] != "list" || args[len(args)-1] != "./bifrost-http" {
		t.Fatalf("args = %v, want go list ... ./bifrost-http", args)
	}
	if !strings.Contains(strings.Join(args, " "), "-tags sqlite_static") {
		t.Fatalf("args = %v, want the scan's tags", args)
	}
	if got := lastValue(cmd.Env, "GOWORK"); got != "off" {
		t.Fatalf("GOWORK = %q, want off", got)
	}
	if got := lastValue(cmd.Env, "GOARCH"); got != "arm64" {
		t.Fatalf("GOARCH = %q, want arm64", got)
	}
	all := listCommand(context.Background(), target{}, []string{"PATH=/bin"})
	if all.Args[len(all.Args)-1] != "./..." {
		t.Fatalf("default args = %v, want ./...", all.Args)
	}
}

// TestCheckRootsComparesTheScannedPackages verifies the scanned root packages
// must be exactly the packages the patterns name: none missing, none extra,
// in any order.
func TestCheckRootsComparesTheScannedPackages(t *testing.T) {
	want := []string{"example.com/app/a", "example.com/app/b", "example.com/app/c"}
	if err := checkRoots([]string{"example.com/app/c", "example.com/app/a", "example.com/app/b"}, want); err != nil {
		t.Fatalf("the same packages in another order: %v", err)
	}
	if err := checkRoots(nil, want); err == nil {
		t.Fatal("a scan with no roots passed")
	}
	err := checkRoots([]string{"example.com/app/a", "example.com/app/b"}, want)
	if err == nil || !strings.Contains(err.Error(), "example.com/app/c") {
		t.Fatalf("a missing root: err = %v, want it named", err)
	}
	err = checkRoots([]string{"example.com/app/a", "example.com/app/b", "example.com/app/c", "example.com/other"}, want)
	if err == nil || !strings.Contains(err.Error(), "example.com/other") {
		t.Fatalf("an unexpected root: err = %v, want it named", err)
	}
}

// TestReportRootsReadsTheScannedPackages verifies the root packages come from
// the report's SBOM record, and a report without them is an error.
func TestReportRootsReadsTheScannedPackages(t *testing.T) {
	roots, err := reportRoots(strings.NewReader(string(reportWithRoots([]string{"example.com/app/b", "example.com/app/a"}))))
	if err != nil {
		t.Fatalf("reportRoots: %v", err)
	}
	if strings.Join(roots, " ") != "example.com/app/a example.com/app/b" && strings.Join(roots, " ") != "example.com/app/b example.com/app/a" {
		t.Fatalf("roots = %v", roots)
	}
	if _, err := reportRoots(strings.NewReader(string(reportWithRoots(nil)))); err == nil {
		t.Fatal("a report without roots gave roots")
	}
}

// TestRunRequiresTheScannedRootsToMatchThePackages verifies a clean report
// proves nothing unless it scanned exactly the requested packages: missing or
// different roots fail, the right roots pass, and several roots for ./...
// pass.
func TestRunRequiresTheScannedRootsToMatchThePackages(t *testing.T) {
	allow := writeAllowFile(t, "")
	cases := []struct {
		name     string
		packages []string
		scanned  []string
		listed   []string
		pass     bool
	}{
		{name: "missing roots", packages: []string{"./bifrost-http"}, scanned: nil, listed: []string{"example.com/app/bifrost-http"}},
		{name: "wrong roots", packages: []string{"./bifrost-http"}, scanned: []string{"example.com/app/cmd/other"}, listed: []string{"example.com/app/bifrost-http"}},
		{name: "right roots", packages: []string{"./bifrost-http"}, scanned: []string{"example.com/app/bifrost-http"}, listed: []string{"example.com/app/bifrost-http"}, pass: true},
		{name: "every package", packages: []string{"./..."}, scanned: []string{"example.com/app/b", "example.com/app", "example.com/app/a"}, listed: []string{"example.com/app", "example.com/app/a", "example.com/app/b"}, pass: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var asked []target
			opts := options{allowFile: allow, packages: tc.packages, roots: func(tgt target) ([]string, error) {
				asked = append(asked, tgt)
				return tc.listed, nil
			}}
			err := run(opts, func(target) ([]byte, error) { return reportWithRoots(tc.scanned), nil }, gateDay)
			if tc.pass && err != nil {
				t.Fatalf("run: %v", err)
			}
			if !tc.pass && err == nil {
				t.Fatal("the gate passed a report that did not scan the requested packages")
			}
			if tc.scanned != nil && (len(asked) != 1 || strings.Join(asked[0].packages, " ") != strings.Join(tc.packages, " ")) {
				t.Fatalf("roots were listed for %+v, want one target with the requested packages", asked)
			}
		})
	}
}

// fakeScanner writes a stand-in scanner that records its arguments, prints a
// clean report that names its root package and exits with status. It returns
// the scanner's path and the file its arguments are written to.
func fakeScanner(t *testing.T, status int) (binary, argsFile string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in scanner is a shell script")
	}
	dir := t.TempDir()
	argsFile = filepath.Join(dir, "args.txt")
	binary = filepath.Join(dir, "govulncheck")
	script := "#!/bin/sh\n" +
		"echo \"$@\" > '" + argsFile + "'\n" +
		"echo '{\"config\":{\"scanner_name\":\"govulncheck\",\"scan_level\":\"symbol\"}}'\n" +
		"echo '{\"SBOM\":{\"go_version\":\"go1.27.5\",\"roots\":[\"" + reportRoot + "\"]}}'\n" +
		"exit " + string(rune('0'+status)) + "\n"
	if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return binary, argsFile
}

// TestParseArgsRefusesAFlagAfterThePackages verifies a flag written after the
// package patterns is refused with a message that says why, instead of being
// read as a package pattern while the flag is silently not applied.
func TestParseArgsRefusesAFlagAfterThePackages(t *testing.T) {
	_, err := parseArgs([]string{"./bifrost-http", "-tags", "sqlite_static"})
	if err == nil || !strings.Contains(err.Error(), "flags must come before the packages") {
		t.Fatalf("err = %v, want flags must come before the packages", err)
	}
}

// TestParseArgsRefusesPackagesWithASavedReport verifies a saved report cannot
// be checked against named packages: the report names the packages it
// scanned, and nothing here could tell they are the ones asked for.
func TestParseArgsRefusesPackagesWithASavedReport(t *testing.T) {
	_, err := parseArgs([]string{"-json", "report.json", "./bifrost-http"})
	if err == nil || !strings.Contains(err.Error(), "-json") {
		t.Fatalf("err = %v, want the combination refused", err)
	}
	if _, err := parseArgs([]string{"-json", "report.json"}); err != nil {
		t.Fatalf("a saved report alone was refused: %v", err)
	}
}
