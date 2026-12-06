// Package config loads the twsl edition's own settings.
//
// Edition settings live in twsl.json next to config.json instead of extending
// OSS lib.Config: OSS ConfigData has no extension point and
// transports/config.schema.json describes only OSS fields. Every twsl-only
// setting is a named section, decoded by the feature that owns it, so adding a
// feature never changes this struct or an OSS file.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

const (
	// FileName is the edition settings file, read next to config.json.
	FileName = "twsl.json"
	// EnvPath overrides the file location.
	EnvPath = "TWSL_CONFIG"
)

// Config is a decoded twsl.json. Section payloads stay raw until the feature
// that owns them decodes them.
type Config struct {
	// Version is the file's schema version, for future migrations.
	Version int
	// sections holds every top-level key except version.
	sections map[string]json.RawMessage
}

// PathFor returns the twsl.json path for an app config directory,
// honouring TWSL_CONFIG.
func PathFor(configDir string) string {
	if path := os.Getenv(EnvPath); path != "" {
		return path
	}
	return filepath.Join(configDir, FileName)
}

// LoadForDir loads twsl.json from an app config directory.
func LoadForDir(configDir string) (*Config, error) {
	return Load(PathFor(configDir))
}

// Load reads path. A missing file is an empty config, not an error: an
// edition without twsl.json boots with defaults. Invalid JSON or a
// non-numeric version fails startup.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return &Config{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	cfg := &Config{sections: raw}
	if version, ok := raw["version"]; ok {
		if err := json.Unmarshal(version, &cfg.Version); err != nil {
			return nil, fmt.Errorf("parse %s: version: %w", path, err)
		}
		delete(raw, "version")
	}
	return cfg, nil
}

// Decode unmarshals the named section into out. A missing section leaves out
// untouched, so a feature's defaults apply when twsl.json does not mention it.
func (c *Config) Decode(name string, out any) error {
	if c == nil || out == nil {
		return nil
	}
	raw, ok := c.sections[name]
	if !ok {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("twsl.json section %q: %w", name, err)
	}
	return nil
}

// Section returns a section's raw payload, for callers that decode it
// themselves or need to tell "absent" from "empty".
func (c *Config) Section(name string) (json.RawMessage, bool) {
	if c == nil {
		return nil, false
	}
	raw, ok := c.sections[name]
	return raw, ok
}
