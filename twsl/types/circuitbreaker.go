// Package types holds the wire contracts shared by the circuit breaker plugin
// and its admin API. It lives in the twsl edition; its seed document is a
// config.json plugin entry and its live document is the edition's config-store table.
package types

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ErrConfigUnreadable marks a stored policy document this version cannot run.
var ErrConfigUnreadable = errors.New("stored circuit breaker config is unreadable")

// CircuitBreakerDuration is a duration on the wire. Writes accept a Go
// duration string ("30s", "1m30s"); reads return an integer nanosecond count,
// matching the admin API contract.
type CircuitBreakerDuration struct {
	time.Duration
}

func (d CircuitBreakerDuration) MarshalJSON() ([]byte, error) {
	return json.Marshal(d.Duration.String())
}

func (d *CircuitBreakerDuration) UnmarshalJSON(data []byte) error {
	if string(data) == "null" || string(data) == `""` {
		d.Duration = 0
		return nil
	}
	var text string
	if err := json.Unmarshal(data, &text); err == nil {
		parsed, err := time.ParseDuration(strings.TrimSpace(text))
		if err != nil {
			return fmt.Errorf("invalid duration %q: %w", text, err)
		}
		if parsed < 0 {
			return fmt.Errorf("duration must not be negative")
		}
		d.Duration = parsed
		return nil
	}
	var nanos int64
	if err := json.Unmarshal(data, &nanos); err != nil {
		return fmt.Errorf("duration must be a Go duration string or nanoseconds: %w", err)
	}
	if nanos < 0 {
		return fmt.Errorf("duration must not be negative")
	}
	d.Duration = time.Duration(nanos)
	return nil
}

type CircuitBreakerSignal struct {
	Source         string `json:"source"`
	HeaderName     string `json:"header_name"`
	HeaderValue    string `json:"header_value,omitempty"`
	HeaderContains string `json:"header_contains,omitempty"`
}

type CircuitBreakerCondition struct {
	Operator string                 `json:"operator"`
	Signals  []CircuitBreakerSignal `json:"signals"`
}

type CircuitBreakerPolicy struct {
	Name             string                  `json:"name"`
	Enabled          bool                    `json:"enabled"`
	PrimaryProvider  string                  `json:"primary_provider"`
	PrimaryModel     string                  `json:"primary_model"`
	PrimaryKeyIDs    []string                `json:"primary_key_ids,omitempty"`
	FallbackProvider string                  `json:"fallback_provider"`
	FallbackModel    string                  `json:"fallback_model"`
	Condition        CircuitBreakerCondition `json:"condition"`
	DefaultCooldown  CircuitBreakerDuration  `json:"default_cooldown"`
	CooldownHeader   string                  `json:"cooldown_header,omitempty"`
}

type CircuitBreakerConfig struct {
	Policies []CircuitBreakerPolicy `json:"policies"`
}

func ValidateCircuitBreakerConfig(cfg *CircuitBreakerConfig) error {
	if cfg == nil {
		return fmt.Errorf("circuit breaker config is nil")
	}
	names := make(map[string]struct{}, len(cfg.Policies))
	for i := range cfg.Policies {
		p := &cfg.Policies[i]
		if err := ValidateCircuitBreakerPolicy(p); err != nil {
			return fmt.Errorf("%w: %w", ErrConfigUnreadable, err)
		}
		if _, exists := names[strings.ToLower(p.Name)]; exists {
			return fmt.Errorf("%w: duplicate policy name %q", ErrConfigUnreadable, p.Name)
		}
		names[strings.ToLower(p.Name)] = struct{}{}
	}
	return nil
}

func ValidateCircuitBreakerPolicy(p *CircuitBreakerPolicy) error {
	if p == nil {
		return fmt.Errorf("policy is nil")
	}
	p.Name = strings.TrimSpace(p.Name)
	p.PrimaryProvider = strings.TrimSpace(p.PrimaryProvider)
	p.PrimaryModel = strings.TrimSpace(p.PrimaryModel)
	p.FallbackProvider = strings.TrimSpace(p.FallbackProvider)
	p.FallbackModel = strings.TrimSpace(p.FallbackModel)
	p.CooldownHeader = strings.TrimSpace(p.CooldownHeader)
	if p.Name == "" {
		return fmt.Errorf("policy needs a name")
	}
	if p.PrimaryProvider == "" || p.PrimaryModel == "" || p.FallbackProvider == "" || p.FallbackModel == "" {
		return fmt.Errorf("policy %q needs a primary and a fallback provider and model", p.Name)
	}
	p.Condition.Operator = strings.ToUpper(strings.TrimSpace(p.Condition.Operator))
	if p.Condition.Operator == "" {
		p.Condition.Operator = "OR"
	}
	if p.Condition.Operator != "OR" && p.Condition.Operator != "AND" {
		return fmt.Errorf("policy %q has invalid operator %q", p.Name, p.Condition.Operator)
	}
	if len(p.Condition.Signals) == 0 {
		return fmt.Errorf("policy %q has no signals", p.Name)
	}
	for j := range p.Condition.Signals {
		s := &p.Condition.Signals[j]
		s.Source = strings.ToLower(strings.TrimSpace(s.Source))
		s.HeaderName = strings.TrimSpace(s.HeaderName)
		s.HeaderValue = strings.TrimSpace(s.HeaderValue)
		s.HeaderContains = strings.TrimSpace(s.HeaderContains)
		if s.Source != "" && s.Source != "response_header" {
			return fmt.Errorf("policy %q has unsupported signal source %q", p.Name, s.Source)
		}
		if s.Source == "" {
			s.Source = "response_header"
		}
		if s.HeaderName == "" {
			return fmt.Errorf("policy %q signal %d has no header name", p.Name, j)
		}
		if s.HeaderValue != "" && s.HeaderContains != "" {
			return fmt.Errorf("policy %q signal %d sets both header_value and header_contains", p.Name, j)
		}
	}
	if p.DefaultCooldown.Duration < 0 {
		return fmt.Errorf("policy %q has a negative cooldown", p.Name)
	}
	if p.DefaultCooldown.Duration == 0 {
		p.DefaultCooldown.Duration = 30 * time.Second
	}
	return nil
}
