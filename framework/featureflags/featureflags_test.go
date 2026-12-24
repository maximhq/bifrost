package featureflags

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/maximhq/bifrost/framework/livestore"
)

// recordingDelegate captures OnSet invocations so tests can assert delegate
// fire counts and arguments.
type recordingDelegate struct {
	mu    sync.Mutex
	calls []recordedCall
}

type recordedCall struct {
	id        string
	enabled   bool
	writtenAt int64
}

func (d *recordingDelegate) OnSet(id string, enabled bool, writtenAt int64) {
	d.mu.Lock()
	d.calls = append(d.calls, recordedCall{id, enabled, writtenAt})
	d.mu.Unlock()
}

func (d *recordingDelegate) Calls() []recordedCall {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]recordedCall, len(d.calls))
	copy(out, d.calls)
	return out
}

// newTestStore returns an OSS flag store over a new live store, with an empty registry.
func newTestStore(t *testing.T) *Store {
	t.Helper()
	resetRegistryForTest()
	live, err := livestore.New()
	if err != nil {
		t.Fatalf("live store: %v", err)
	}
	t.Cleanup(live.Close)
	s, err := New(live, Config{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s
}

// newEnterpriseTestStore returns an enterprise flag store over a new live store, with an empty
// registry.
func newEnterpriseTestStore(t *testing.T) *Store {
	t.Helper()
	resetRegistryForTest()
	live, err := livestore.New()
	if err != nil {
		t.Fatalf("live store: %v", err)
	}
	t.Cleanup(live.Close)
	s, err := New(live, Config{IsEnterprise: true})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s
}

func TestRegister_RejectsBadIDs(t *testing.T) {
	resetRegistryForTest()
	bad := []string{"", "UPPERCASE", "has space", "_leading", "trailing_", "dou--ble"}
	for _, id := range bad {
		if err := Register(FlagDef{ID: id}); !errors.Is(err, ErrFlagIDInvalid) {
			t.Errorf("Register(%q): want ErrFlagIDInvalid, got %v", id, err)
		}
	}
}

func TestRegister_AcceptsValidIDs(t *testing.T) {
	resetRegistryForTest()
	good := []string{"simple", "dot.namespace", "with-dash", "a1.b2-c3"}
	for _, id := range good {
		if err := Register(FlagDef{ID: id}); err != nil {
			t.Errorf("Register(%q): %v", id, err)
		}
	}
}

func TestRegister_DuplicateFails(t *testing.T) {
	resetRegistryForTest()
	if err := Register(FlagDef{ID: "foo"}); err != nil {
		t.Fatal(err)
	}
	if err := Register(FlagDef{ID: "foo"}); !errors.Is(err, ErrFlagAlreadyRegistered) {
		t.Errorf("duplicate Register: want ErrFlagAlreadyRegistered, got %v", err)
	}
}

func TestIsEnabled_UsesDefault(t *testing.T) {
	s := newTestStore(t)
	if err := Register(FlagDef{ID: "on-by-default", Default: true}); err != nil {
		t.Fatal(err)
	}
	if err := Register(FlagDef{ID: "off-by-default", Default: false}); err != nil {
		t.Fatal(err)
	}
	if !s.IsEnabled("on-by-default") {
		t.Errorf("on-by-default: want true")
	}
	if s.IsEnabled("off-by-default") {
		t.Errorf("off-by-default: want false")
	}
	if s.IsEnabled("unknown") {
		t.Errorf("unknown flag: want false")
	}
}

// A flag can ship with a different default per build. EnterpriseDefault wins
// in the enterprise store, is ignored in the OSS store, and nil leaves both
// builds on Default - and Status reports the default the running binary
// actually uses, so the UI's "default" label and a reset agree with IsEnabled.
func TestIsEnabled_EnterpriseDefaultIsPerBuild(t *testing.T) {
	register := func() {
		_ = Register(FlagDef{ID: "oss-on", Default: true, EnterpriseDefault: new(false)})
		_ = Register(FlagDef{ID: "ent-on", Default: false, EnterpriseDefault: new(true)})
		_ = Register(FlagDef{ID: "shared", Default: true})
	}

	oss := newTestStore(t)
	register()
	if !oss.IsEnabled("oss-on") || oss.IsEnabled("ent-on") || !oss.IsEnabled("shared") {
		t.Errorf("OSS: oss-on=%v ent-on=%v shared=%v, want true false true",
			oss.IsEnabled("oss-on"), oss.IsEnabled("ent-on"), oss.IsEnabled("shared"))
	}
	if st, _ := oss.Status("oss-on"); !st.Default || !st.Enabled || st.Source != SourceDefault {
		t.Errorf("OSS status = %+v, want default=true enabled=true source=default", st)
	}

	ent := newEnterpriseTestStore(t)
	register()
	if ent.IsEnabled("oss-on") || !ent.IsEnabled("ent-on") || !ent.IsEnabled("shared") {
		t.Errorf("enterprise: oss-on=%v ent-on=%v shared=%v, want false true true",
			ent.IsEnabled("oss-on"), ent.IsEnabled("ent-on"), ent.IsEnabled("shared"))
	}
	if st, _ := ent.Status("oss-on"); st.Default || st.Enabled || st.Source != SourceDefault {
		t.Errorf("enterprise status = %+v, want default=false enabled=false source=default", st)
	}

	// An override still beats either default, in both directions.
	if _, err := ent.Set(context.Background(), "oss-on", true, 1); err != nil {
		t.Fatal(err)
	}
	if !ent.IsEnabled("oss-on") {
		t.Error("enterprise: an operator turning oss-on on must win over the build default")
	}
	if _, err := oss.Set(context.Background(), "oss-on", false, 1); err != nil {
		t.Fatal(err)
	}
	if oss.IsEnabled("oss-on") {
		t.Error("OSS: an operator turning oss-on off must win over the build default")
	}
}

func TestSet_OverridesDefaultAndFiresDelegate(t *testing.T) {
	s := newTestStore(t)
	if err := Register(FlagDef{ID: "feat.a", DisplayName: "Feature A", Default: false}); err != nil {
		t.Fatal(err)
	}
	d := &recordingDelegate{}
	s.SetDelegate(d)

	status, err := s.Set(context.Background(), "feat.a", true, 42)
	if err != nil {
		t.Fatalf("Set: %v", err)
	}
	if !status.Enabled || status.Source != SourceDB || status.DisplayName != "Feature A" || status.UpdatedAt != 42 {
		t.Errorf("status = %+v, want enabled=true source=db display_name=Feature A updated_at=42", status)
	}
	if !s.IsEnabled("feat.a") {
		t.Error("IsEnabled after Set: want true")
	}

	calls := d.Calls()
	if len(calls) != 1 {
		t.Fatalf("delegate calls = %d, want 1", len(calls))
	}
	if calls[0].id != "feat.a" || !calls[0].enabled || calls[0].writtenAt != 42 {
		t.Errorf("delegate call = %+v, want feat.a/true written at 42, the caller's database write time", calls[0])
	}
}

func TestSet_UnregisteredRejected(t *testing.T) {
	s := newTestStore(t)
	_, err := s.Set(context.Background(), "unknown", true, 1)
	if !errors.Is(err, ErrFlagUnregistered) {
		t.Errorf("Set(unknown): want ErrFlagUnregistered, got %v", err)
	}
}

func TestApplyRemote_DoesNotFireDelegate(t *testing.T) {
	s := newTestStore(t)
	if err := Register(FlagDef{ID: "feat.b"}); err != nil {
		t.Fatal(err)
	}
	d := &recordingDelegate{}
	s.SetDelegate(d)

	s.ApplyRemote("feat.b", true, time.Now().UnixNano())
	if !s.IsEnabled("feat.b") {
		t.Error("after ApplyRemote: want enabled")
	}
	if calls := d.Calls(); len(calls) != 0 {
		t.Errorf("delegate calls = %d, want 0 (echo-loop guard)", len(calls))
	}
}

func TestApplyRemote_LastWriteWins(t *testing.T) {
	s := newTestStore(t)
	_ = Register(FlagDef{ID: "feat.lww"})

	s.ApplyRemote("feat.lww", true, 100)
	s.ApplyRemote("feat.lww", false, 50) // older write, must be ignored
	if !s.IsEnabled("feat.lww") {
		t.Errorf("older write must not override newer (LWW)")
	}

	s.ApplyRemote("feat.lww", false, 200) // newer write, applied
	if s.IsEnabled("feat.lww") {
		t.Errorf("newer write must override older")
	}
}

func TestFileLock_RejectsSetAndIgnoresRemote(t *testing.T) {
	s := newTestStore(t)
	_ = Register(FlagDef{ID: "feat.locked", Default: false})

	s.ApplyFile("feat.locked", true)
	if !s.IsEnabled("feat.locked") {
		t.Error("ApplyFile did not take effect")
	}

	_, err := s.Set(context.Background(), "feat.locked", false, 1)
	if !errors.Is(err, ErrFlagLocked) {
		t.Errorf("Set on file-locked: want ErrFlagLocked, got %v", err)
	}

	// Gossip from a peer must be silently ignored: the node trusts its own
	// config.json. No error returned (gossip is fire-and-forget); value
	// stays at the file-pinned setting.
	s.ApplyRemote("feat.locked", false, time.Now().UnixNano())
	if !s.IsEnabled("feat.locked") {
		t.Error("file-locked flag must ignore remote gossip")
	}
}

func TestHydrate_ThenApplyFile_FileWins(t *testing.T) {
	s := newTestStore(t)
	_ = Register(FlagDef{ID: "feat.pri"})

	s.Hydrate([]HydrationRow{{ID: "feat.pri", Enabled: false, UpdatedAt: 1}})
	s.ApplyFile("feat.pri", true)

	st, err := s.Status("feat.pri")
	if err != nil {
		t.Fatal(err)
	}
	if !st.Enabled || st.Source != SourceFile || !st.Locked {
		t.Errorf("status = %+v, want enabled=true source=file locked=true", st)
	}
}

func TestList_IncludesUnregisteredOverrides(t *testing.T) {
	s := newTestStore(t)
	_ = Register(FlagDef{ID: "feat.known", DisplayName: "Known", Description: "known", Default: false})
	s.Hydrate([]HydrationRow{{ID: "feat.orphan", Enabled: true, UpdatedAt: 42}})

	list := s.List()
	if len(list) != 2 {
		t.Fatalf("list len = %d, want 2 (known + orphan)", len(list))
	}
	byID := map[string]FlagStatus{}
	for _, st := range list {
		byID[st.ID] = st
	}
	if !byID["feat.known"].Registered {
		t.Error("feat.known: want registered=true")
	}
	if byID["feat.known"].DisplayName != "Known" {
		t.Errorf("feat.known: display_name = %q, want Known", byID["feat.known"].DisplayName)
	}
	if byID["feat.orphan"].Registered {
		t.Error("feat.orphan: want registered=false")
	}
	if !byID["feat.orphan"].Enabled {
		t.Error("feat.orphan: want enabled (came from hydrate)")
	}
}

// Validate refuses what Set would refuse (an unregistered flag, an enterprise-only flag in OSS, a
// flag config.json pins) and accepts a toggle Set would take, changing nothing and announcing
// nothing either way.
func TestValidate_RefusesWhatSetRefusesAndChangesNothing(t *testing.T) {
	s := newTestStore(t)
	_ = Register(FlagDef{ID: "feat.open", Default: false})
	_ = Register(FlagDef{ID: "feat.pinned", Default: false})
	_ = Register(FlagDef{ID: "ent.gated", EnterpriseOnly: true})
	s.ApplyFile("feat.pinned", true)
	d := &recordingDelegate{}
	s.SetDelegate(d)

	for id, want := range map[string]error{
		"unknown":     ErrFlagUnregistered,
		"ent.gated":   ErrFlagEnterpriseOnly,
		"feat.pinned": ErrFlagLocked,
		"feat.open":   nil,
	} {
		if err := s.Validate(id); !errors.Is(err, want) {
			t.Errorf("Validate(%q) = %v, want %v", id, err, want)
		}
	}
	if st, _ := s.Status("feat.open"); st.Source != SourceDefault || st.Enabled {
		t.Errorf("feat.open after Validate: %+v, want the code default with no override", st)
	}
	if calls := d.Calls(); len(calls) != 0 {
		t.Errorf("Validate announced %d toggles, want none", len(calls))
	}
}

func TestEnterpriseOnly_InertInOSS(t *testing.T) {
	s := newTestStore(t)
	_ = Register(FlagDef{ID: "ent.only", DisplayName: "Enterprise Only", EnterpriseOnly: true, Default: true})

	// IsEnabled is forced false in OSS even though Default is true.
	if s.IsEnabled("ent.only") {
		t.Error("EnterpriseOnly flag must be inert in OSS")
	}

	// Set is rejected.
	if _, err := s.Set(context.Background(), "ent.only", true, 1); !errors.Is(err, ErrFlagEnterpriseOnly) {
		t.Errorf("Set on enterprise-only in OSS: want ErrFlagEnterpriseOnly, got %v", err)
	}

	// Status surfaces both enterprise_only and locked so the UI can render
	// a disabled toggle with the right badge.
	st, err := s.Status("ent.only")
	if err != nil {
		t.Fatal(err)
	}
	if !st.EnterpriseOnly || !st.Locked || st.Enabled {
		t.Errorf("status = %+v, want enterprise_only=true locked=true enabled=false", st)
	}
}

func TestEnterpriseOnly_ActiveInEnterprise(t *testing.T) {
	s := newEnterpriseTestStore(t)
	_ = Register(FlagDef{ID: "ent.only", EnterpriseOnly: true, Default: false})

	if _, err := s.Set(context.Background(), "ent.only", true, 1); err != nil {
		t.Fatalf("Set on enterprise-only in enterprise: %v", err)
	}
	if !s.IsEnabled("ent.only") {
		t.Error("enterprise-only flag in enterprise build should toggle normally")
	}
}
