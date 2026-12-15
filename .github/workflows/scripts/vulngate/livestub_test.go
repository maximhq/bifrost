package main

import (
	"strings"
	"testing"
)

// TestLiveModeIsRefusedUntilTheScannerShips verifies that, while the tool can
// only check saved reports, asking for a live scan fails with a message that
// says to pass a saved report, instead of passing with nothing scanned. This
// file goes away when the live scanner lands.
func TestLiveModeIsRefusedUntilTheScannerShips(t *testing.T) {
	_, err := newScanner(options{allowFile: "vulnallow.txt", packages: []string{"./bifrost-http"}})
	if err == nil || !strings.Contains(err.Error(), "-json") {
		t.Fatalf("err = %v, want a live scan to be refused with a pointer to -json", err)
	}
	scan, err := newScanner(options{allowFile: "vulnallow.txt", reportFile: "testdata/clean.json", packages: []string{"./..."}})
	if err != nil {
		t.Fatalf("saved report mode: %v", err)
	}
	data, err := scan(target{})
	if err != nil || !strings.Contains(string(data), `"roots"`) {
		t.Fatalf("saved report mode read %q, err %v", data, err)
	}
}
