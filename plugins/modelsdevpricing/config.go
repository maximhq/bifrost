package modelsdevpricing

import (
	"strings"
	"time"
)

const (
	// DefaultURL is the public models.dev catalog. The payload is a map of
	// provider IDs to provider records, each with a map of model IDs.
	DefaultURL = "https://models.dev/api.json"

	// DefaultIntervalSeconds is the background refresh cadence.
	DefaultIntervalSeconds int64 = 86400

	// DefaultInitialDelaySeconds gives the gateway time to seed its live model
	// catalog before the first sync enumerates enabled models.
	DefaultInitialDelaySeconds int64 = 30

	// DefaultMode is the pricing mode written when no modes are configured.
	DefaultMode = "chat"
)

// Config is the plugin configuration carried in plugins[].config.
type Config struct {
	URL                 string   `json:"url,omitempty"`
	IntervalSeconds     int64    `json:"interval_seconds,omitempty"`
	InitialDelaySeconds int64    `json:"initial_delay_seconds,omitempty"`
	Modes               []string `json:"modes,omitempty"`
}

// resolved fills unset fields with defaults and trims the mode list. Unknown
// modes are dropped by the sync step against datasheet.PricingLookupModes.
func (c Config) resolved() Config {
	if strings.TrimSpace(c.URL) == "" {
		c.URL = DefaultURL
	} else {
		c.URL = strings.TrimSpace(c.URL)
	}
	if c.IntervalSeconds <= 0 {
		c.IntervalSeconds = DefaultIntervalSeconds
	}
	if c.InitialDelaySeconds < 0 {
		c.InitialDelaySeconds = DefaultInitialDelaySeconds
	}
	if len(c.Modes) == 0 {
		c.Modes = []string{DefaultMode}
	}
	return c
}

func (c Config) interval() time.Duration {
	return time.Duration(c.IntervalSeconds) * time.Second
}

func (c Config) initialDelay() time.Duration {
	return time.Duration(c.InitialDelaySeconds) * time.Second
}
