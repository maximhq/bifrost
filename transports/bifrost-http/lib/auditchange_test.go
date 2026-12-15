package lib

import (
	"encoding/json"
	"testing"

	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/valyala/fasthttp"
)

func TestAuditSnapshotAppliesDropFieldsToRawMessage(t *testing.T) {
	raw := json.RawMessage(`{"name":"a","secret":"s3cret"}`)
	got := AuditSnapshot(raw, "secret")
	if string(got) != `{"name":"a"}` {
		t.Fatalf("got %s, want secret dropped", got)
	}
}

func TestAuditSnapshotRawMessagePassthroughWithoutDropFields(t *testing.T) {
	raw := json.RawMessage(`{"name":"a"}`)
	if got := AuditSnapshot(raw); string(got) != `{"name":"a"}` {
		t.Fatalf("got %s", got)
	}
}

func TestAuditRecordKeyDoesNotCollideWithString(t *testing.T) {
	ctx := &fasthttp.RequestCtx{}
	const otherKey = "bifrost-audit-changes"
	ctx.SetUserValue(otherKey, "unrelated")
	RecordAuditChange(ctx, "pricing.synced", "pricing", "pricing", "Pricing", nil, nil)
	if ctx.UserValue(otherKey) != "unrelated" {
		t.Fatal("audit record overwrote a string key with the same spelling")
	}
	changes, _ := ctx.Value(configstore.AuditChangesUserValueKey).([]configstore.AuditChange)
	if len(changes) != 1 || changes[0].EventName != "pricing.synced" {
		t.Fatalf("unexpected audit changes: %+v", changes)
	}
}

func TestAuditRecordSetAfterAndDiscard(t *testing.T) {
	ctx := &fasthttp.RequestCtx{}
	first := RecordAuditChange(ctx, "team.created", "team", "t1", "Team", nil, map[string]any{"name": "as written"})
	second := RecordAuditChange(ctx, "team.updated", "team", "t2", "Team 2", nil, map[string]any{"name": "b"})
	first.SetAfter(map[string]any{"name": "reloaded"})
	second.Discard()
	changes := ctx.UserValue(configstore.AuditChangesUserValueKey).([]configstore.AuditChange)
	if len(changes) != 2 {
		t.Fatalf("got %d changes, want 2", len(changes))
	}
	if string(changes[0].After) != `{"name":"reloaded"}` || changes[0].Discarded {
		t.Fatalf("first change = %+v", changes[0])
	}
	if !changes[1].Discarded {
		t.Fatal("second change should be discarded")
	}
}

func TestAuditChangeSurvivesRawMessageMutation(t *testing.T) {
	ctx := &fasthttp.RequestCtx{}
	before, after := json.RawMessage(`{"name":"a"}`), json.RawMessage(`{"name":"b"}`)
	rec := RecordAuditChange(ctx, "team.updated", "team", "t1", "Team", before, after)
	before[2], after[2] = 'X', 'X'
	changes := ctx.UserValue(configstore.AuditChangesUserValueKey).([]configstore.AuditChange)
	if string(changes[0].Before) != `{"name":"a"}` || string(changes[0].After) != `{"name":"b"}` {
		t.Fatalf("recorded change was altered: before=%s after=%s", changes[0].Before, changes[0].After)
	}
	refined := json.RawMessage(`{"name":"c"}`)
	rec.SetAfter(refined)
	refined[2] = 'X'
	changes = ctx.UserValue(configstore.AuditChangesUserValueKey).([]configstore.AuditChange)
	if string(changes[0].After) != `{"name":"c"}` {
		t.Fatalf("refined after was altered: %s", changes[0].After)
	}
}

func TestAuditRecordNilIsNoop(t *testing.T) {
	rec := RecordAuditChange(nil, "team.created", "team", "t1", "Team", nil, nil)
	encoded := false
	rec.SetAfter(marshalSpy{&encoded})
	rec.SetOutcome("team.updated", marshalSpy{&encoded})
	rec.Discard()
	if encoded {
		t.Fatal("a nil record must not encode the after state")
	}
}

// marshalSpy reports whether it was encoded.
type marshalSpy struct{ encoded *bool }

func (s marshalSpy) MarshalJSON() ([]byte, error) {
	*s.encoded = true
	return []byte("{}"), nil
}

// BenchmarkRecordAuditChange measures a management write's audit record, for callers that ignore the handle.
func BenchmarkRecordAuditChange(b *testing.B) {
	before := map[string]any{"name": "before", "description": "d"}
	after := map[string]any{"name": "after", "description": "d"}
	ctx := &fasthttp.RequestCtx{}
	b.ReportAllocs()
	for b.Loop() {
		ctx.ResetUserValues()
		RecordAuditChange(ctx, "team.updated", "team", "t1", "Team", before, after)
	}
}

func TestAuditRecordSetAfterKeepsSnapshotOnEncodeFailure(t *testing.T) {
	ctx := &fasthttp.RequestCtx{}
	rec := RecordAuditChange(ctx, "team.created", "team", "t1", "Team", nil, map[string]any{"name": "t"})
	rec.SetAfter(make(chan int))
	rec.SetOutcome("team.updated", make(chan int))
	changes := ctx.UserValue(configstore.AuditChangesUserValueKey).([]configstore.AuditChange)
	if changes[0].EventName != "team.created" {
		t.Fatalf("an unencodable result changed the original event to %q", changes[0].EventName)
	}
	if string(changes[0].After) != `{"name":"t"}` {
		t.Fatalf("after = %s, want the commit-time snapshot", changes[0].After)
	}
	rec.SetAfter(nil)
	changes = ctx.UserValue(configstore.AuditChangesUserValueKey).([]configstore.AuditChange)
	if changes[0].After != nil {
		t.Fatalf("after = %s, want nil", changes[0].After)
	}
	for name, typedNil := range map[string]any{"raw message": json.RawMessage(nil), "pointer": (*struct{ Name string })(nil)} {
		rec.SetAfter(map[string]any{"name": "t"})
		rec.SetAfter(typedNil)
		changes = ctx.UserValue(configstore.AuditChangesUserValueKey).([]configstore.AuditChange)
		if changes[0].After != nil {
			t.Fatalf("typed nil %s: after = %s, want nil", name, changes[0].After)
		}
	}
}
