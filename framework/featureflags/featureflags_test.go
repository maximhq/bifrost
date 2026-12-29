package featureflags

import (
	"context"
	"errors"
	"testing"

	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/livestore/livestoretest"
	liveregistry "github.com/maximhq/bifrost/framework/livestore/registry"
)

// newTestStore returns a flag store for one build over a live store loaded with these saved
// overrides, with an empty registry.
func newTestStore(t *testing.T, cfg Config, saved ...tables.TableFeatureFlag) *Store {
	t.Helper()
	resetRegistryForTest()
	live := livestoretest.New(t)
	s, err := New(live, cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	recs := make([]livestore.Record, len(saved))
	for i, row := range saved {
		recs[i] = livestore.Rec(live.Collections.FeatureFlags, &liveregistry.FeatureFlag{TableFeatureFlag: row})
	}
	if err := live.LoadRecords(context.Background(), recs); err != nil {
		t.Fatalf("LoadRecords: %v", err)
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
	s := newTestStore(t, Config{})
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

	oss := newTestStore(t, Config{})
	register()
	if !oss.IsEnabled("oss-on") || oss.IsEnabled("ent-on") || !oss.IsEnabled("shared") {
		t.Errorf("OSS: oss-on=%v ent-on=%v shared=%v, want true false true",
			oss.IsEnabled("oss-on"), oss.IsEnabled("ent-on"), oss.IsEnabled("shared"))
	}
	if st, _ := oss.Status("oss-on"); !st.Default || !st.Enabled || st.Source != SourceDefault {
		t.Errorf("OSS status = %+v, want default=true enabled=true source=default", st)
	}

	ent := newTestStore(t, Config{IsEnterprise: true})
	register()
	if ent.IsEnabled("oss-on") || !ent.IsEnabled("ent-on") || !ent.IsEnabled("shared") {
		t.Errorf("enterprise: oss-on=%v ent-on=%v shared=%v, want false true true",
			ent.IsEnabled("oss-on"), ent.IsEnabled("ent-on"), ent.IsEnabled("shared"))
	}
	if st, _ := ent.Status("oss-on"); st.Default || st.Enabled || st.Source != SourceDefault {
		t.Errorf("enterprise status = %+v, want default=false enabled=false source=default", st)
	}

	// A saved override still beats either default, in both directions.
	ent = newTestStore(t, Config{IsEnterprise: true}, tables.TableFeatureFlag{ID: "oss-on", Enabled: true})
	register()
	if !ent.IsEnabled("oss-on") {
		t.Error("enterprise: an operator turning oss-on on must win over the build default")
	}
	oss = newTestStore(t, Config{}, tables.TableFeatureFlag{ID: "oss-on", Enabled: false})
	register()
	if oss.IsEnabled("oss-on") {
		t.Error("OSS: an operator turning oss-on off must win over the build default")
	}
}

// TestSavedOverrideBeatsTheDefaultAndAPinBeatsBoth checks the order of the three layers and what a status
// says of the one that applies.
func TestSavedOverrideBeatsTheDefaultAndAPinBeatsBoth(t *testing.T) {
	s := newTestStore(t, Config{}, tables.TableFeatureFlag{ID: "feat.a", Enabled: true, UpdatedAt: 42})
	if err := Register(FlagDef{ID: "feat.a", DisplayName: "Feature A", Default: false}); err != nil {
		t.Fatal(err)
	}
	st, err := s.Status("feat.a")
	if err != nil {
		t.Fatal(err)
	}
	if !s.IsEnabled("feat.a") || !st.Enabled || st.Source != SourceDB || st.Locked || st.DisplayName != "Feature A" || st.UpdatedAt != 42 {
		t.Errorf("saved override: status = %+v, want enabled=true source=db locked=false updated_at=42", st)
	}

	s.ApplyFile("feat.a", false)
	if st, err = s.Status("feat.a"); err != nil {
		t.Fatal(err)
	}
	if s.IsEnabled("feat.a") || st.Enabled || st.Source != SourceFile || !st.Locked {
		t.Errorf("pinned: status = %+v, want enabled=false source=file locked=true", st)
	}
}

// TestValidate checks which toggles are refused: of a flag no code registers, of an enterprise-only
// flag in OSS and of a flag config.json pins.
func TestValidate(t *testing.T) {
	s := newTestStore(t, Config{})
	_ = Register(FlagDef{ID: "feat.open"})
	_ = Register(FlagDef{ID: "feat.pinned"})
	_ = Register(FlagDef{ID: "ent.gated", EnterpriseOnly: true})
	s.ApplyFile("feat.pinned", true)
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
}

func TestList_IncludesUnregisteredOverrides(t *testing.T) {
	s := newTestStore(t, Config{}, tables.TableFeatureFlag{ID: "feat.orphan", Enabled: true, UpdatedAt: 42})
	_ = Register(FlagDef{ID: "feat.known", DisplayName: "Known", Description: "known", Default: false})
	s.ApplyFile("feat.pinned-orphan", true)
	s.ApplyFile("feat.orphan", true)

	list := s.List()
	if len(list) != 3 {
		t.Fatalf("list len = %d, want 3 (known + two orphans, each once)", len(list))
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
		t.Error("feat.orphan: want enabled")
	}
}

func TestEnterpriseOnly_InertInOSS(t *testing.T) {
	s := newTestStore(t, Config{})
	_ = Register(FlagDef{ID: "ent.only", DisplayName: "Enterprise Only", EnterpriseOnly: true, Default: true})

	// IsEnabled is forced false in OSS even though Default is true.
	if s.IsEnabled("ent.only") {
		t.Error("EnterpriseOnly flag must be inert in OSS")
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
	s := newTestStore(t, Config{IsEnterprise: true}, tables.TableFeatureFlag{ID: "ent.only", Enabled: true})
	_ = Register(FlagDef{ID: "ent.only", EnterpriseOnly: true, Default: false})

	if err := s.Validate("ent.only"); err != nil {
		t.Fatalf("Validate on enterprise-only in enterprise: %v", err)
	}
	if !s.IsEnabled("ent.only") {
		t.Error("enterprise-only flag in enterprise build should toggle normally")
	}
}
