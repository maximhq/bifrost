package logging

import (
	"reflect"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/logstore"
)

func TestSafeguardNativeVerdictCategories(t *testing.T) {
	raw := []byte(`[{"type":"dangerous_tool_use","status":{"type":"available","tool_uses":{"a":{"outcome":"flagged"},"b":{"type":"not_flagged"},"c":{"outcome":"free-form output"},"d":{"type":"unexpected type"}}}}]`)
	out, ok := nativeSafeguardOutcomes(&schemas.BifrostResponse{ResponsesResponse: &schemas.BifrostResponsesResponse{SafeguardResults: raw}})
	if !ok || !reflect.DeepEqual(out, map[string]string{"a": "flagged", "b": "not_flagged", "c": "unavailable", "d": "unavailable"}) {
		t.Fatalf("unexpected logged verdicts: %v", out)
	}
}

// TestSafeguardHeldRowSurvivesCleanup verifies a generation row waiting on gateway
// review is written when logging shuts down, and exactly once.
func TestSafeguardHeldRowSurvivesCleanup(t *testing.T) {
	held := func(plugin *LoggerPlugin) (*logstore.Log, *func(map[string]string)) {
		var verdict func(map[string]string)
		entry := &logstore.Log{ID: "generation", SafeguardsParsed: &logstore.LogSafeguards{Requested: true, Await: func(fn func(map[string]string)) { verdict = fn }}}
		plugin.enqueueLogEntry(entry, nil)
		if len(plugin.writeQueue) != 0 {
			t.Fatal("row must wait for its verdicts")
		}
		return entry, &verdict
	}
	t.Run("release while classifying", func(t *testing.T) {
		plugin := &LoggerPlugin{logger: testLogger{}, writeQueue: make(chan *writeQueueEntry, 2)}
		_, verdict := held(plugin)
		plugin.closed.Store(true)
		plugin.releaseHeldGuardrailRows()
		if len(plugin.writeQueue) != 1 {
			t.Fatalf("expected shutdown to write the held row, got %d writes", len(plugin.writeQueue))
		}
		(*verdict)(map[string]string{"call": "flagged"})
		if len(plugin.writeQueue) != 1 {
			t.Fatalf("a verdict after release must not write the row again, got %d writes", len(plugin.writeQueue))
		}
	})
	t.Run("verdict lands while closing", func(t *testing.T) {
		plugin := &LoggerPlugin{logger: testLogger{}, writeQueue: make(chan *writeQueueEntry, 2)}
		_, verdict := held(plugin)
		plugin.closed.Store(true)
		(*verdict)(map[string]string{"call": "flagged"})
		if len(plugin.writeQueue) != 1 {
			t.Fatalf("expected the row to be written after closing, got %d writes", len(plugin.writeQueue))
		}
		row := (<-plugin.writeQueue).log
		if row.SafeguardsParsed == nil || row.SafeguardsParsed.Outcome != "flagged" || row.SafeguardsParsed.ToolUses["call"] != "flagged" {
			t.Fatalf("expected the verdict in the safeguards column, got %+v", row.SafeguardsParsed)
		}
	})
}
