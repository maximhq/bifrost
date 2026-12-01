package agent

import (
	"net/http"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/require"
)

// A caller header is forwarded when it passes the denylist, then the allowlist,
// then the global denylist, which only a plain allowlist entry lifts.
func TestCallerHeaderPolicyForwards(t *testing.T) {
	for _, test := range []struct {
		name      string
		allowed   schemas.WhiteList
		denied    schemas.BlackList
		forwarded []string
		blocked   []string
	}{
		{name: "defaults", allowed: schemas.WhiteList{"*"}, forwarded: []string{"X-Tenant", "Authorization"}, blocked: []string{"Cookie", "Proxy-Authorization"}},
		{name: "unset allowlist counts as the default", forwarded: []string{"X-Tenant"}, blocked: []string{"Cookie"}},
		{name: "allow all with a denylist", allowed: schemas.WhiteList{"*"}, denied: schemas.BlackList{"authorization", "regex:^x-user-.*$"}, forwarded: []string{"X-Tenant"}, blocked: []string{"Authorization", "X-User-Id", "Cookie"}},
		{name: "allowlist entries", allowed: schemas.WhiteList{"X-TENANT", "regex:^x-trace-.*$"}, forwarded: []string{"X-Tenant", "X-Trace-Id"}, blocked: []string{"Authorization", "X-Other"}},
		{name: "entries in both lists", allowed: schemas.WhiteList{"x-tenant", "x-trace"}, denied: schemas.BlackList{"regex:^x-t.*$"}, blocked: []string{"X-Tenant", "X-Trace"}},
		{name: "empty allowlist", allowed: schemas.WhiteList{}, blocked: []string{"X-Tenant", "Authorization"}},
		{name: "deny all", allowed: schemas.WhiteList{"*"}, denied: schemas.BlackList{"*"}, blocked: []string{"X-Tenant", "Authorization"}},
		{name: "a plain entry lifts the global denylist", allowed: schemas.WhiteList{"cookie", "Proxy-Authorization"}, forwarded: []string{"Cookie", "Proxy-Authorization"}},
		{name: "a regex entry does not lift it", allowed: schemas.WhiteList{"regex:^cookie$"}, blocked: []string{"Cookie"}},
		{name: "the denylist wins over a lift", allowed: schemas.WhiteList{"cookie"}, denied: schemas.BlackList{"Cookie"}, blocked: []string{"Cookie"}},
		{name: "extensions under an empty allowlist", allowed: schemas.WhiteList{}, forwarded: []string{http.CanonicalHeaderKey("A2A-Extensions")}},
		{name: "extensions under deny all", allowed: schemas.WhiteList{"*"}, denied: schemas.BlackList{"*"}, forwarded: []string{http.CanonicalHeaderKey("A2A-Extensions")}},
	} {
		t.Run(test.name, func(t *testing.T) {
			policy := newCallerHeaderPolicy(test.allowed, test.denied)
			for _, header := range test.forwarded {
				require.True(t, policy.forwards(header), "%s should be forwarded", header)
			}
			for _, header := range test.blocked {
				require.False(t, policy.forwards(header), "%s should be blocked", header)
			}
		})
	}
	require.Nil(t, newCallerHeaderPolicy(schemas.WhiteList{"*"}, nil), "the defaults compile to no policy")
}

func TestValidateCallerHeaderLists(t *testing.T) {
	for _, test := range []struct {
		name    string
		allowed schemas.WhiteList
		denied  schemas.BlackList
		want    string
	}{
		{name: "wildcard with entries", allowed: schemas.WhiteList{"*", "x-tenant"}, want: "allowed_caller_headers: wildcard '*' cannot be used with other values in the whitelist"},
		{name: "duplicate", denied: schemas.BlackList{"X-Tenant", "x-tenant"}, want: "denied_caller_headers: duplicate value 'x-tenant' in blacklist"},
		{name: "bad regex", allowed: schemas.WhiteList{"regex:("}, want: "allowed_caller_headers: regex entry \"regex:(\" does not compile: error parsing regexp: missing closing ): `(?i)^(?:()$`"},
		{name: "invalid allowed name", allowed: schemas.WhiteList{"x tenant"}, want: `allowed_caller_headers: "x tenant" is not a valid header name`},
		{name: "invalid denied name", denied: schemas.BlackList{"x:tenant"}, want: `denied_caller_headers: "x:tenant" is not a valid header name`},
		{name: "x-bf-vk", allowed: schemas.WhiteList{"X-BF-VK"}, want: "allowed_caller_headers cannot include x-bf-vk; use forward_accepted_credential to forward the caller's credential"},
		{name: "hop-by-hop", allowed: schemas.WhiteList{"transfer-encoding"}, want: `allowed_caller_headers cannot include the hop-by-hop header "transfer-encoding"`},
	} {
		t.Run(test.name, func(t *testing.T) {
			require.EqualError(t, ValidateCallerHeaderLists(test.allowed, test.denied), test.want)
		})
	}

	require.NoError(t, ValidateCallerHeaderLists(schemas.WhiteList{"cookie", "x-tenant", "regex:^x-trace-.*$"}, schemas.BlackList{"x-tenant", "connection", "x-bf-vk"}), "an entry may be in both lists, and the denylist may name any header")
	require.NoError(t, ValidateCallerHeaderLists(schemas.WhiteList{}, schemas.BlackList{"*"}))
}
