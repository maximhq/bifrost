package config

import (
	"os"
	"path/filepath"
	"testing"
)

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), FileName)
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadMissingFileIsEmpty(t *testing.T) {
	cfg, err := Load(filepath.Join(t.TempDir(), FileName))
	if err != nil {
		t.Fatalf("missing file: %v", err)
	}
	if cfg.Version != 0 {
		t.Fatalf("version = %d, want 0", cfg.Version)
	}
	var section struct{ Enabled bool }
	if err := cfg.Decode("guardrails", &section); err != nil {
		t.Fatalf("decode on empty config: %v", err)
	}
	if section.Enabled {
		t.Fatal("missing section must leave the target untouched")
	}
	if _, ok := cfg.Section("guardrails"); ok {
		t.Fatal("missing section reported as present")
	}
}

func TestLoadAndDecodeSections(t *testing.T) {
	path := writeConfig(t, `{
		"version": 2,
		"guardrails": {"enabled": true, "block": ["pii"]},
		"unknown_feature": {"x": 1}
	}`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Version != 2 {
		t.Fatalf("version = %d, want 2", cfg.Version)
	}
	var guardrails struct {
		Enabled bool     `json:"enabled"`
		Block   []string `json:"block"`
	}
	if err := cfg.Decode("guardrails", &guardrails); err != nil {
		t.Fatal(err)
	}
	if !guardrails.Enabled || len(guardrails.Block) != 1 || guardrails.Block[0] != "pii" {
		t.Fatalf("guardrails = %+v", guardrails)
	}
	// A section no code claims yet stays readable, so an older binary does not
	// reject a config written for a newer one.
	if raw, ok := cfg.Section("unknown_feature"); !ok || string(raw) != `{"x": 1}` {
		t.Fatalf("unknown section = %s, %v", raw, ok)
	}
}

func TestLoadRejectsInvalidInput(t *testing.T) {
	for name, body := range map[string]string{
		"invalid json":        `{`,
		"non-numeric version": `{"version": "two"}`,
		"non-object":          `[1, 2]`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Load(writeConfig(t, body)); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestDecodeRejectsWrongSectionShape(t *testing.T) {
	cfg, err := Load(writeConfig(t, `{"guardrails": {"enabled": "yes"}}`))
	if err != nil {
		t.Fatal(err)
	}
	var guardrails struct{ Enabled bool }
	if err := cfg.Decode("guardrails", &guardrails); err == nil {
		t.Fatal("expected a decode error")
	}
}

func TestPathForHonoursEnv(t *testing.T) {
	t.Setenv(EnvPath, "/custom/twsl.json")
	if got := PathFor("/app"); got != "/custom/twsl.json" {
		t.Fatalf("path = %q", got)
	}
	t.Setenv(EnvPath, "")
	if got := PathFor("/app"); got != filepath.Join("/app", FileName) {
		t.Fatalf("path = %q", got)
	}
}
