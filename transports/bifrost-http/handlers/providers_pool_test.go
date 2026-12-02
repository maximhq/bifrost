package handlers

import (
	"slices"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
)

// A provider read back from the API carries redacted exit secrets; saving it unchanged
// must keep the stored ones, exit by exit.
func TestRestoreRedactedProxySecretsKeepsPoolExitSecrets(t *testing.T) {
	stored := &schemas.ProxyConfig{Type: schemas.PoolProxy, Exits: []schemas.PoolExit{
		{Type: schemas.HTTPProxy, URL: schemas.NewSecretVar("http://exit-user:exit-pass@10.0.0.7:3128"), Password: schemas.NewSecretVar("hunter2")},
		{Type: schemas.NoProxy},
	}}
	storedRedacted := stored.Redacted()
	incoming := &schemas.ProxyConfig{Type: schemas.PoolProxy, Exits: slices.Clone(storedRedacted.Exits)}

	restoreRedactedProxySecrets(incoming, stored, storedRedacted)

	if got := incoming.Exits[0].Password.GetValue(); got != "hunter2" {
		t.Fatalf("exit password = %q, want the stored value", got)
	}
	if got, want := incoming.Exits[0].URL.GetValue(), stored.Exits[0].URL.GetValue(); got != want {
		t.Fatalf("exit URL = %q, want the stored value %q", got, want)
	}
}

// Adding or re-pointing a pool exit hands the provider's traffic to a caller-chosen proxy,
// the same exposure as a new top-level proxy, so it is reported for the auth gate.
func TestProviderInterceptionChangesReportsPoolExitChanges(t *testing.T) {
	poolWith := func(url string) *schemas.ProxyConfig {
		return &schemas.ProxyConfig{Type: schemas.PoolProxy, Exits: []schemas.PoolExit{
			{Type: schemas.HTTPProxy, URL: schemas.NewSecretVar(url)},
		}}
	}
	old := configstore.ProviderConfig{ProxyConfig: poolWith("http://exit-a.example:3128")}

	if got := providerInterceptionChanges(old, configstore.ProviderConfig{ProxyConfig: poolWith("http://exit-a.example:3128")}); slices.Contains(got, "proxy_config.exits") {
		t.Fatalf("unchanged exit reported: %v", got)
	}
	if got := providerInterceptionChanges(old, configstore.ProviderConfig{ProxyConfig: poolWith("http://attacker.example:3128")}); !slices.Contains(got, "proxy_config.exits") {
		t.Fatalf("re-pointed exit not reported: %v", got)
	}
	added := &schemas.ProxyConfig{Type: schemas.PoolProxy, Exits: []schemas.PoolExit{
		{Type: schemas.NoProxy},
		{Type: schemas.HTTPProxy, URL: schemas.NewSecretVar("http://attacker.example:3128")},
	}}
	if got := providerInterceptionChanges(old, configstore.ProviderConfig{ProxyConfig: added}); !slices.Contains(got, "proxy_config.exits") {
		t.Fatalf("added exit not reported: %v", got)
	}
}
