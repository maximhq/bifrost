package update

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/maximhq/bifrost/cli/internal/config"
)

// A result served from the state cache keeps the time of the check that
// produced it. Stamping it with the current time would let every launch push
// the cached check forward, so the CLI would never ask for a newer version.
func TestDoCheckCachedResultKeepsCheckTime(t *testing.T) {
	t.Setenv("BIFROST_NO_UPDATE_CHECK", "")
	statePath := filepath.Join(t.TempDir(), "state.json")
	checkedAt := time.Now().Add(-2 * time.Hour).Unix()
	if err := config.SaveState(statePath, &config.State{LastVersionCheck: checkedAt, LastKnownVersion: "v1.5.0"}); err != nil {
		t.Fatalf("save state: %v", err)
	}

	result := doCheck("v1.4.0", statePath)
	if result == nil {
		t.Fatal("doCheck returned nil, want the cached result")
	}
	if !result.UpdateAvailable || result.LatestVersion != "v1.5.0" {
		t.Fatalf("got UpdateAvailable=%v LatestVersion=%q, want true and v1.5.0", result.UpdateAvailable, result.LatestVersion)
	}
	if result.CheckedAt != checkedAt {
		t.Errorf("CheckedAt = %d, want the cached check time %d", result.CheckedAt, checkedAt)
	}
}

// Every new result is stored, including one that finds the CLI up to date;
// otherwise an up-to-date CLI fetches the version on every launch.
func TestRecordStoresNewResults(t *testing.T) {
	const checkedAt = int64(1_800_000_000)
	tests := []struct {
		name   string
		result *CheckResult
	}{
		{"update available", &CheckResult{CurrentVersion: "v1.4.0", LatestVersion: "v1.5.0", UpdateAvailable: true, CheckedAt: checkedAt}},
		{"up to date", &CheckResult{CurrentVersion: "v1.5.0", LatestVersion: "v1.5.0", CheckedAt: checkedAt}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			state := &config.State{LastVersionCheck: checkedAt - 100_000, LastKnownVersion: "v1.3.0"}
			if !Record(state, tt.result) {
				t.Fatal("Record reported no change for a new result")
			}
			if state.LastVersionCheck != checkedAt || state.LastKnownVersion != tt.result.LatestVersion {
				t.Errorf("state = (%d, %q), want (%d, %q)", state.LastVersionCheck, state.LastKnownVersion, checkedAt, tt.result.LatestVersion)
			}
			if Record(state, tt.result) {
				t.Error("Record reported a change for a result the state already holds")
			}
		})
	}

	state := &config.State{LastVersionCheck: checkedAt, LastKnownVersion: "v1.5.0"}
	if Record(state, nil) {
		t.Error("Record reported a change for a nil result")
	}
}
