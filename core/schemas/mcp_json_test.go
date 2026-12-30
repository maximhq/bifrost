package schemas

import (
	"strings"
	"testing"
	"time"

	"github.com/bytedance/sonic"
)

func TestMCPConfigUnmarshalToolSyncIntervalString(t *testing.T) {
	raw := []byte(`{"tool_sync_interval":"10m"}`)
	var cfg MCPConfig
	if err := sonic.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("unexpected unmarshal error: %v", err)
	}
	if cfg.ToolSyncInterval != 10*time.Minute {
		t.Fatalf("expected 10m, got %v", cfg.ToolSyncInterval)
	}
}

func TestMCPClientConfigUnmarshalToolSyncIntervalString(t *testing.T) {
	raw := []byte(`{"name":"demo","connection_type":"stdio","tool_sync_interval":"30s"}`)
	var cfg MCPClientConfig
	if err := sonic.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("unexpected unmarshal error: %v", err)
	}
	if cfg.ToolSyncInterval != 30*time.Second {
		t.Fatalf("expected 30s, got %v", cfg.ToolSyncInterval)
	}
}

func TestMCPConfigUnmarshalToolSyncIntervalInvalidString(t *testing.T) {
	raw := []byte(`{"tool_sync_interval":"not-a-duration"}`)
	var cfg MCPConfig
	if err := sonic.Unmarshal(raw, &cfg); err == nil {
		t.Fatal("expected unmarshal error for invalid duration, got nil")
	}
}

func TestMCPConfigUnmarshalToolSyncIntervalIntegerNumber(t *testing.T) {
	raw := []byte(`{"tool_sync_interval":60000000000}`)
	var cfg MCPConfig
	if err := sonic.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("unexpected unmarshal error: %v", err)
	}
	if cfg.ToolSyncInterval != time.Minute {
		t.Fatalf("expected 1m, got %v", cfg.ToolSyncInterval)
	}
}

func TestMCPConfigUnmarshalToolSyncIntervalRejectsFractionalNumber(t *testing.T) {
	raw := []byte(`{"tool_sync_interval":1.5}`)
	var cfg MCPConfig
	err := sonic.Unmarshal(raw, &cfg)
	if err == nil {
		t.Fatal("expected error for fractional numeric duration, got nil")
	}
	if !strings.Contains(err.Error(), "fractional numeric values are not allowed") {
		t.Fatalf("expected fractional-value error, got: %v", err)
	}
}

func TestMCPClientConfigUnmarshalToolExecutionTimeoutString(t *testing.T) {
	raw := []byte(`{"name":"demo","connection_type":"http","tool_execution_timeout":"45s"}`)
	var cfg MCPClientConfig
	if err := sonic.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("unexpected unmarshal error: %v", err)
	}
	if cfg.ToolExecutionTimeout != 45*time.Second {
		t.Fatalf("expected 45s, got %v", cfg.ToolExecutionTimeout)
	}
}

func TestMCPClientConfigUnmarshalToolExecutionTimeoutInteger(t *testing.T) {
	raw := []byte(`{"name":"demo","connection_type":"http","tool_execution_timeout":60}`)
	var cfg MCPClientConfig
	if err := sonic.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("unexpected unmarshal error: %v", err)
	}
	if cfg.ToolExecutionTimeout != 60*time.Second {
		t.Fatalf("expected 60s, got %v", cfg.ToolExecutionTimeout)
	}
}

func TestMCPClientConfigUnmarshalToolExecutionTimeoutNotSet(t *testing.T) {
	raw := []byte(`{"name":"demo","connection_type":"http"}`)
	var cfg MCPClientConfig
	if err := sonic.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("unexpected unmarshal error: %v", err)
	}
	if cfg.ToolExecutionTimeout != 0 {
		t.Fatalf("expected 0 (use global), got %v", cfg.ToolExecutionTimeout)
	}
}

func TestMCPClientConfigUnmarshalToolExecutionTimeoutExplicitZero(t *testing.T) {
	raw := []byte(`{"name":"demo","connection_type":"http","tool_execution_timeout":0}`)
	var cfg MCPClientConfig
	if err := sonic.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("unexpected unmarshal error: %v", err)
	}
	if cfg.ToolExecutionTimeout != 0 {
		t.Fatalf("expected 0 (use global), got %v", cfg.ToolExecutionTimeout)
	}
}

func TestMCPClientConfigUnmarshalToolExecutionTimeoutInvalidString(t *testing.T) {
	raw := []byte(`{"name":"demo","connection_type":"http","tool_execution_timeout":"not-a-duration"}`)
	var cfg MCPClientConfig
	if err := sonic.Unmarshal(raw, &cfg); err == nil {
		t.Fatal("expected unmarshal error for invalid duration, got nil")
	}
}

func TestMCPClientConfigUnmarshalToolExecutionTimeoutNegativeInteger(t *testing.T) {
	raw := []byte(`{"name":"demo","connection_type":"http","tool_execution_timeout":-30}`)
	var cfg MCPClientConfig
	if err := sonic.Unmarshal(raw, &cfg); err == nil {
		t.Fatal("expected unmarshal error for negative timeout, got nil")
	}
}

func TestMCPClientConfigUnmarshalToolExecutionTimeoutNegativeString(t *testing.T) {
	raw := []byte(`{"name":"demo","connection_type":"http","tool_execution_timeout":"-30s"}`)
	var cfg MCPClientConfig
	if err := sonic.Unmarshal(raw, &cfg); err == nil {
		t.Fatal("expected unmarshal error for negative duration string, got nil")
	}
}

// TestMCPClientConfigMarshalToolSyncIntervalEmitsNanoseconds pins the wire unit of
// tool_sync_interval. MarshalJSON overrides tool_execution_timeout into a duration
// string but lets tool_sync_interval fall through to time.Duration's default
// nanosecond encoding, so the two fields leave in different units. Callers that echo
// this value back into a PUT (which reads minutes) corrupt it — see issue #5026.
// Change this test deliberately, together with the UI readers, never incidentally.
func TestMCPClientConfigMarshalToolSyncIntervalEmitsNanoseconds(t *testing.T) {
	cfg := MCPClientConfig{
		Name:                 "demo",
		ConnectionType:       MCPConnectionTypeHTTP,
		ToolSyncInterval:     10 * time.Minute,
		ToolExecutionTimeout: 30 * time.Second,
	}
	raw, err := sonic.Marshal(cfg)
	if err != nil {
		t.Fatalf("unexpected marshal error: %v", err)
	}
	if !strings.Contains(string(raw), `"tool_sync_interval":600000000000`) {
		t.Fatalf("expected tool_sync_interval as nanoseconds, got: %s", raw)
	}
	if !strings.Contains(string(raw), `"tool_execution_timeout":"30s"`) {
		t.Fatalf("expected tool_execution_timeout as duration string, got: %s", raw)
	}
}

// TestMCPClientConfigToolSyncIntervalRoundTrips guards the marshal/unmarshal pair
// against drifting apart: UnmarshalJSON reads bare integers as nanoseconds, which is
// only correct while MarshalJSON keeps emitting them.
func TestMCPClientConfigToolSyncIntervalRoundTrips(t *testing.T) {
	for _, interval := range []time.Duration{0, time.Minute, 10 * time.Minute, time.Hour} {
		cfg := MCPClientConfig{Name: "demo", ConnectionType: MCPConnectionTypeHTTP, ToolSyncInterval: interval}
		raw, err := sonic.Marshal(cfg)
		if err != nil {
			t.Fatalf("unexpected marshal error for %v: %v", interval, err)
		}
		var got MCPClientConfig
		if err := sonic.Unmarshal(raw, &got); err != nil {
			t.Fatalf("unexpected unmarshal error for %v: %v", interval, err)
		}
		if got.ToolSyncInterval != interval {
			t.Fatalf("round-trip changed tool_sync_interval: want %v, got %v (wire: %s)", interval, got.ToolSyncInterval, raw)
		}
	}
}

// TestMCPClientConfigAllowByDefaultReadsBothKeys pins the compatibility rule for the flag's two wire
// names: allow_by_default decides when present, and allow_on_all_virtual_keys is read in its absence.
// The last case carries a duration string so the second decode path is exercised as well.
func TestMCPClientConfigAllowByDefaultReadsBothKeys(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want bool
	}{
		{"current key only", `{"name":"demo","allow_by_default":true}`, true},
		{"earlier key only", `{"name":"demo","allow_on_all_virtual_keys":true}`, true},
		{"both sent, current wins when false", `{"name":"demo","allow_by_default":false,"allow_on_all_virtual_keys":true}`, false},
		{"both sent, current wins when true", `{"name":"demo","allow_by_default":true,"allow_on_all_virtual_keys":false}`, true},
		{"neither sent", `{"name":"demo"}`, false},
		{"earlier key with duration string", `{"name":"demo","tool_sync_interval":"10m","allow_on_all_virtual_keys":true}`, true},
		{"both sent with duration string", `{"name":"demo","tool_sync_interval":"10m","allow_by_default":false,"allow_on_all_virtual_keys":true}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var cfg MCPClientConfig
			if err := sonic.Unmarshal([]byte(tc.raw), &cfg); err != nil {
				t.Fatalf("unexpected unmarshal error: %v", err)
			}
			if cfg.AllowByDefault != tc.want {
				t.Fatalf("allow_by_default: want %v, got %v (wire: %s)", tc.want, cfg.AllowByDefault, tc.raw)
			}
		})
	}
}

// TestMCPClientConfigMarshalMirrorsAllowOnAllVirtualKeys pins that the earlier wire name is still
// written with the same value, and that what is written reads back to the same flag.
func TestMCPClientConfigMarshalMirrorsAllowOnAllVirtualKeys(t *testing.T) {
	for _, value := range []bool{true, false} {
		cfg := MCPClientConfig{Name: "demo", ConnectionType: MCPConnectionTypeHTTP, AllowByDefault: value}
		raw, err := sonic.Marshal(cfg)
		if err != nil {
			t.Fatalf("unexpected marshal error: %v", err)
		}
		for _, key := range []string{"allow_by_default", "allow_on_all_virtual_keys"} {
			want := `"` + key + `":` + map[bool]string{true: "true", false: "false"}[value]
			if !strings.Contains(string(raw), want) {
				t.Fatalf("expected %s in output, got: %s", want, raw)
			}
		}
		var got MCPClientConfig
		if err := sonic.Unmarshal(raw, &got); err != nil {
			t.Fatalf("unexpected unmarshal error: %v", err)
		}
		if got.AllowByDefault != value {
			t.Fatalf("round-trip changed allow_by_default: want %v, got %v (wire: %s)", value, got.AllowByDefault, raw)
		}
	}
}

// TestMCPClientConfigServerTypeOnSlug pins the wire mapping of server_type_on_slug on both decode paths,
// "inherit" read as the empty value, and that Validate refuses an unknown value.
func TestMCPClientConfigServerTypeOnSlug(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want MCPServerTypeOnSlug
	}{
		{"absent inherits", `{"name":"demo"}`, MCPServerTypeOnSlugInherit},
		{"inherit", `{"name":"demo","server_type_on_slug":"inherit"}`, MCPServerTypeOnSlugInherit},
		{"enabled", `{"name":"demo","server_type_on_slug":"enabled"}`, MCPServerTypeOnSlugEnabled},
		{"disabled", `{"name":"demo","server_type_on_slug":"disabled"}`, MCPServerTypeOnSlugDisabled},
		{"disabled with duration string", `{"name":"demo","tool_sync_interval":"10m","server_type_on_slug":"disabled"}`, MCPServerTypeOnSlugDisabled},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var cfg MCPClientConfig
			if err := sonic.Unmarshal([]byte(tc.raw), &cfg); err != nil {
				t.Fatalf("unexpected unmarshal error: %v", err)
			}
			if cfg.ServerTypeOnSlug != tc.want {
				t.Fatalf("server_type_on_slug: want %q, got %q (wire: %s)", tc.want, cfg.ServerTypeOnSlug, tc.raw)
			}
		})
	}

	// An unknown value decodes as written; Validate refuses it.
	for _, raw := range []string{
		`{"name":"demo","server_type_on_slug":"on"}`,
		`{"name":"demo","tool_sync_interval":"10m","server_type_on_slug":"true"}`,
	} {
		var cfg MCPClientConfig
		if err := sonic.Unmarshal([]byte(raw), &cfg); err != nil {
			t.Fatalf("unexpected unmarshal error for %s: %v", raw, err)
		}
		if err := cfg.ServerTypeOnSlug.Validate(); err == nil || !strings.Contains(err.Error(), `must be one of "inherit", "enabled", "disabled"`) {
			t.Fatalf("expected a server_type_on_slug error for %s, got %v", raw, err)
		}
	}
	for _, mode := range []MCPServerTypeOnSlug{MCPServerTypeOnSlugInherit, MCPServerTypeOnSlugEnabled, MCPServerTypeOnSlugDisabled} {
		if err := mode.Validate(); err != nil {
			t.Fatalf("%q must be valid: %v", mode, err)
		}
	}
	if err := sonic.Unmarshal([]byte(`{"name":"demo","server_type_on_slug":true}`), &MCPClientConfig{}); err == nil {
		t.Fatal("expected a non-string server_type_on_slug to be refused")
	}
}

// TestMCPClientConfigMarshalServerTypeOnSlug pins that the setting is always written as its wire value,
// "inherit" included, and reads back to the same value.
func TestMCPClientConfigMarshalServerTypeOnSlug(t *testing.T) {
	for _, mode := range []MCPServerTypeOnSlug{MCPServerTypeOnSlugInherit, MCPServerTypeOnSlugEnabled, MCPServerTypeOnSlugDisabled} {
		cfg := MCPClientConfig{Name: "demo", ConnectionType: MCPConnectionTypeHTTP, ServerTypeOnSlug: mode}
		raw, err := sonic.Marshal(cfg)
		if err != nil {
			t.Fatalf("unexpected marshal error: %v", err)
		}
		want := `"server_type_on_slug":"` + mode.String() + `"`
		if !strings.Contains(string(raw), want) {
			t.Fatalf("expected %s in output, got: %s", want, raw)
		}
		var got MCPClientConfig
		if err := sonic.Unmarshal(raw, &got); err != nil {
			t.Fatalf("unexpected unmarshal error: %v", err)
		}
		if got.ServerTypeOnSlug != mode {
			t.Fatalf("round-trip changed server_type_on_slug: want %q, got %q", mode, got.ServerTypeOnSlug)
		}
	}
}

// TestMCPClientConfig_LastUserCredentialRoundTrips pins the wire form of
// last_user_credential: the three values round-trip, an unset one is written
// and read as "inherit", and Validate refuses an unknown one.
func TestMCPClientConfig_LastUserCredentialRoundTrips(t *testing.T) {
	for mode, wire := range map[MCPLastUserCredential]string{
		MCPLastUserCredentialInherit:  `"last_user_credential":"inherit"`,
		MCPLastUserCredentialEnabled:  `"last_user_credential":"enabled"`,
		MCPLastUserCredentialDisabled: `"last_user_credential":"disabled"`,
	} {
		raw, err := sonic.Marshal(MCPClientConfig{Name: "notes", AuthType: MCPAuthTypePerUserOauth, LastUserCredential: mode})
		if err != nil {
			t.Fatalf("marshal %q: %v", mode, err)
		}
		if !strings.Contains(string(raw), wire) {
			t.Fatalf("expected %s in %s", wire, raw)
		}
		var decoded MCPClientConfig
		if err := sonic.Unmarshal(raw, &decoded); err != nil {
			t.Fatalf("unmarshal %q: %v", mode, err)
		}
		if decoded.LastUserCredential != mode {
			t.Fatalf("last_user_credential %q read back as %q", mode, decoded.LastUserCredential)
		}
	}

	var omitted MCPClientConfig
	if err := sonic.Unmarshal([]byte(`{"name":"notes"}`), &omitted); err != nil || omitted.LastUserCredential != MCPLastUserCredentialInherit {
		t.Fatalf("an omitted last_user_credential must read as inherit: %q, %v", omitted.LastUserCredential, err)
	}
	if err := sonic.Unmarshal([]byte(`{"last_user_credential":true}`), &MCPClientConfig{}); err == nil {
		t.Fatal("expected a non-string last_user_credential to be refused")
	}
	// An unknown value decodes as written; Validate refuses it.
	var unknown MCPClientConfig
	if err := sonic.Unmarshal([]byte(`{"last_user_credential":"on"}`), &unknown); err != nil {
		t.Fatalf("unexpected unmarshal error: %v", err)
	}
	if err := unknown.LastUserCredential.Validate(); err == nil || !strings.Contains(err.Error(), `invalid last_user_credential "on"`) {
		t.Fatalf("expected an unknown last_user_credential to be refused, got %v", err)
	}
	for _, mode := range []MCPLastUserCredential{MCPLastUserCredentialInherit, MCPLastUserCredentialEnabled, MCPLastUserCredentialDisabled} {
		if err := mode.Validate(); err != nil {
			t.Fatalf("%q must be valid: %v", mode, err)
		}
	}

	// On resolves the setting against the global one it inherits.
	for _, tc := range []struct {
		mode   MCPLastUserCredential
		global bool
		want   bool
	}{
		{MCPLastUserCredentialInherit, false, false},
		{MCPLastUserCredentialInherit, true, true},
		{MCPLastUserCredentialEnabled, false, true},
		{MCPLastUserCredentialDisabled, true, false},
	} {
		if got := tc.mode.On(tc.global); got != tc.want {
			t.Errorf("%q.On(%v) = %v, want %v", tc.mode, tc.global, got, tc.want)
		}
	}
}
