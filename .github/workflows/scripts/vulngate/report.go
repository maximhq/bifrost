package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"sort"
	"strings"
	"time"
)

// frame is one step of a govulncheck call trace.
type frame struct {
	Module   string `json:"module"`
	Version  string `json:"version"`
	Package  string `json:"package"`
	Function string `json:"function"`
}

// finding is one govulncheck result; only a first frame naming a function
// means the vulnerable code is reachable.
type finding struct {
	OSV          string  `json:"osv"`
	FixedVersion string  `json:"fixed_version"`
	Trace        []frame `json:"trace"`
}

// scanConfig is the record govulncheck writes first, describing the scan.
type scanConfig struct {
	ScanLevel string `json:"scan_level"`
	ScanMode  string `json:"scan_mode"`
}

// sbom is the record naming the packages the scan started from.
type sbom struct {
	Roots []string `json:"roots"`
}

// message is one object of govulncheck's JSON stream; other kinds are skipped.
type message struct {
	Config  *scanConfig `json:"config"`
	SBOM    *sbom       `json:"SBOM"`
	Finding *finding    `json:"finding"`
}

// reachable is one advisory the shipped code can reach.
type reachable struct {
	ID      string
	Module  string
	Version string
	Fixed   string
	Symbols []string
}

// allowance is one accepted advisory from the allow file.
type allowance struct {
	Expires time.Time
	Reason  string
}

// parseReport returns the advisories a govulncheck JSON stream shows as
// reachable, sorted by ID. It refuses a report that cannot show reachability
// and one whose roots are not exactly wantRoots, compared as sets.
func parseReport(r io.Reader, wantRoots []string) ([]reachable, error) {
	decoder := json.NewDecoder(r)
	byID := make(map[string]*reachable)
	configured := false
	var roots []string
	for {
		var msg message
		err := decoder.Decode(&msg)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("decode govulncheck report: %w", err)
		}
		if msg.Config != nil {
			if err := checkConfig(*msg.Config); err != nil {
				return nil, err
			}
			configured = true
		}
		if msg.SBOM != nil {
			roots = append(roots, msg.SBOM.Roots...)
		}
		addFinding(byID, msg.Finding)
	}
	if !configured {
		return nil, errors.New("govulncheck report has no config record; it is empty or not a govulncheck report")
	}
	if err := checkRoots(roots, wantRoots); err != nil {
		return nil, err
	}
	found := make([]reachable, 0, len(byID))
	for _, item := range byID {
		sort.Strings(item.Symbols)
		found = append(found, *item)
	}
	sort.Slice(found, func(i, j int) bool { return found[i].ID < found[j].ID })
	return found, nil
}

// checkConfig refuses a scan that cannot name the functions reached: a module
// or package level scan, or a scan of a binary.
func checkConfig(config scanConfig) error {
	if level := config.ScanLevel; level != "" && level != "symbol" {
		return fmt.Errorf("govulncheck report was made at %q level; the gate needs a symbol-level scan", level)
	}
	if mode := config.ScanMode; mode != "" && mode != "source" {
		return fmt.Errorf("govulncheck report was made in %q mode; the gate needs a source scan", mode)
	}
	return nil
}

// addFinding records f in byID when its first frame names a function.
func addFinding(byID map[string]*reachable, f *finding) {
	if f == nil || len(f.Trace) == 0 || f.Trace[0].Function == "" {
		return
	}
	top := f.Trace[0]
	item, ok := byID[f.OSV]
	if !ok {
		item = &reachable{ID: f.OSV, Module: top.Module, Version: top.Version, Fixed: f.FixedVersion}
		byID[f.OSV] = item
	}
	if symbol := top.Package + "." + top.Function; !slices.Contains(item.Symbols, symbol) {
		item.Symbols = append(item.Symbols, symbol)
	}
}

// checkRoots compares a report's roots with go list's packages as sets.
func checkRoots(roots, want []string) error {
	if len(roots) == 0 {
		return errors.New("govulncheck report has no roots; nothing shows which packages were scanned")
	}
	got, expected := uniqueSorted(roots), uniqueSorted(want)
	if !slices.Equal(got, expected) {
		return fmt.Errorf("the scanned root packages differ from go list: scanned [%s], go list [%s]", strings.Join(got, " "), strings.Join(expected, " "))
	}
	return nil
}

// uniqueSorted returns the distinct values of list in sorted order.
func uniqueSorted(list []string) []string {
	out := slices.Clone(list)
	slices.Sort(out)
	return slices.Compact(out)
}

// loadAllowFile reads the accepted advisories, one
// "<advisory ID> <expiry YYYY-MM-DD> <reason>" per line; blank lines and #
// comments are skipped. A missing file, an incomplete entry and an advisory
// listed twice are errors.
func loadAllowFile(path string) (map[string]allowance, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("read the allow file: %w", err)
	}
	defer file.Close()
	allowed := make(map[string]allowance)
	lines := bufio.NewScanner(file)
	for line := 1; lines.Scan(); line++ {
		text := strings.TrimSpace(lines.Text())
		if text == "" || strings.HasPrefix(text, "#") {
			continue
		}
		fields := strings.Fields(text)
		if len(fields) < 3 {
			return nil, fmt.Errorf("%s:%d: want \"<advisory ID> <expiry YYYY-MM-DD> <reason>\"", path, line)
		}
		expires, err := time.Parse("2006-01-02", fields[1])
		if err != nil {
			return nil, fmt.Errorf("%s:%d: bad expiry date %q: %w", path, line, fields[1], err)
		}
		if _, dup := allowed[fields[0]]; dup {
			return nil, fmt.Errorf("%s:%d: %s is listed more than once", path, line, fields[0])
		}
		allowed[fields[0]] = allowance{Expires: expires, Reason: strings.Join(fields[2:], " ")}
	}
	return allowed, lines.Err()
}

// gate returns the advisories that block and notes on the accepted ones. An
// entry accepts its advisory through its expiry date (UTC).
func gate(found []reachable, allowed map[string]allowance, now time.Time) (blocking []reachable, notes []string) {
	for _, item := range found {
		entry, ok := allowed[item.ID]
		if !ok {
			blocking = append(blocking, item)
			continue
		}
		if !now.Before(entry.Expires.Add(24 * time.Hour)) {
			notes = append(notes, fmt.Sprintf("EXPIRED %s: accepted until %s (%s)", item.ID, entry.Expires.Format("2006-01-02"), entry.Reason))
			blocking = append(blocking, item)
			continue
		}
		notes = append(notes, fmt.Sprintf("ACCEPTED %s until %s: %s", item.ID, entry.Expires.Format("2006-01-02"), entry.Reason))
	}
	return blocking, notes
}
