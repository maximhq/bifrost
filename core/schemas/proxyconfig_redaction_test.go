package schemas

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestProxyConfig_Redacted_PasswordFullyOpaque ensures proxy passwords never use
// partial masking in API-style redaction output.
func TestProxyConfig_Redacted_PasswordFullyOpaque(t *testing.T) {
	literal := "mysecretpassword-should-not-leak-substrings"
	pc := &ProxyConfig{
		Type:     HTTPProxy,
		URL:      NewSecretVar("http://proxy.example.com:8080"),
		Username: NewSecretVar("proxyuser"),
		Password: NewSecretVar(literal),
	}

	red := pc.Redacted()
	if red == nil || red.Password == nil {
		t.Fatalf("expected redacted password, got red=%v", red)
	}
	if red.Password.Val != "<REDACTED>" {
		t.Errorf("password Val: want %q, got %q", "<REDACTED>", red.Password.Val)
	}
	if strings.Contains(red.Password.Val, "mysecret") || strings.Contains(red.Password.Val, "substring") {
		t.Errorf("password redaction leaked substring: %q", red.Password.Val)
	}

	data, err := json.Marshal(red.Password)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(data), literal) {
		t.Errorf("JSON leaked literal password: %s", data)
	}
}

func TestProxyPoolStorageRoundTripKeepsExitSecrets(t *testing.T) {
	t.Setenv("BIFROST_TEST_EXIT_URL", "http://10.0.0.7:3128")
	pool := &ProxyConfig{
		Type:     PoolProxy,
		Strategy: PoolSessionSticky,
		Exits: []PoolExit{
			{Type: HTTPProxy, URL: NewSecretVar("env.BIFROST_TEST_EXIT_URL"), Username: NewSecretVar("exit-user"), Password: NewSecretVar("hunter2")},
			{Type: NoProxy},
		},
	}
	data, err := pool.MarshalForStorage()
	if err != nil {
		t.Fatal(err)
	}
	var got ProxyConfig
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if got.Type != PoolProxy || got.Strategy != PoolSessionSticky || len(got.Exits) != 2 {
		t.Fatalf("restored pool = %+v", got)
	}
	if got.Exits[0].URL.GetValue() != "http://10.0.0.7:3128" {
		t.Fatalf("exit URL = %q, want the env value", got.Exits[0].URL.GetValue())
	}
	if got.Exits[0].Password.GetValue() != "hunter2" {
		t.Fatal("exit password was not persisted")
	}
	if got.Exits[1].Type != NoProxy {
		t.Fatalf("second exit type = %q, want none", got.Exits[1].Type)
	}
}

func TestProxyPoolRedactedMasksExitSecrets(t *testing.T) {
	pool := &ProxyConfig{Type: PoolProxy, Strategy: PoolRoundRobin, Exits: []PoolExit{
		{Type: HTTPProxy, URL: NewSecretVar("http://exit.example:3128"), Password: NewSecretVar("hunter2")},
	}}
	redacted := pool.Redacted()
	if len(redacted.Exits) != 1 || redacted.Strategy != PoolRoundRobin {
		t.Fatalf("redacted pool = %+v", redacted)
	}
	if redacted.Exits[0].Password.GetValue() == "hunter2" {
		t.Fatal("exit password leaked through Redacted")
	}
}

func TestValidatePool(t *testing.T) {
	direct := PoolExit{Type: NoProxy}
	tests := []struct {
		name    string
		pool    *ProxyConfig
		wantErr string
	}{
		{name: "nil", pool: nil},
		{name: "not a pool", pool: &ProxyConfig{Type: HTTPProxy}},
		{name: "one direct exit", pool: &ProxyConfig{Type: PoolProxy, Exits: []PoolExit{direct}}},
		{name: "sticky strategy", pool: &ProxyConfig{Type: PoolProxy, Strategy: PoolSessionSticky, Exits: []PoolExit{direct}}},
		{name: "no exits", pool: &ProxyConfig{Type: PoolProxy}, wantErr: "at least one exit"},
		{name: "unknown strategy", pool: &ProxyConfig{Type: PoolProxy, Strategy: "random", Exits: []PoolExit{direct}}, wantErr: "unknown pool strategy"},
		{name: "nested pool", pool: &ProxyConfig{Type: PoolProxy, Exits: []PoolExit{{Type: PoolProxy}}}, wantErr: "exits must be none"},
		{name: "exit without type", pool: &ProxyConfig{Type: PoolProxy, Exits: []PoolExit{{}}}, wantErr: "exits must be none"},
		{name: "url on the pool itself", pool: &ProxyConfig{Type: PoolProxy, URL: NewSecretVar("http://10.0.0.7:3128"), Exits: []PoolExit{direct}}, wantErr: "on its exits, not on the pool"},
		{name: "password on the pool itself", pool: &ProxyConfig{Type: PoolProxy, Password: NewSecretVar("hunter2"), Exits: []PoolExit{direct}}, wantErr: "on its exits, not on the pool"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.pool.ValidatePool()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want one containing %q", err, tc.wantErr)
			}
		})
	}
}
