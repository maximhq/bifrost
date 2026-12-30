//go:build harness

package oauth2

import (
	"context"
	"errors"
	"net"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestFixtureResolverAnswersListedNamesOnly pins the harness fixture: a listed
// name gets its addresses whatever its case, a name listed with no address is
// not found without asking the next resolver, and any other name goes to the
// next resolver.
func TestFixtureResolverAnswersListedNamesOnly(t *testing.T) {
	next := fakeResolver{"other.example.com": {net.ParseIP("203.0.113.4")}, "chaos.proxy.test": {net.ParseIP("10.0.0.9")}}
	r := fixtureResolver{hosts: map[string][]net.IP{"private.proxy.test": {net.ParseIP("127.0.0.1")}, "chaos.proxy.test": nil}, next: next}

	ips, err := r.LookupIP(context.Background(), "ip", "Private.Proxy.Test")
	require.NoError(t, err)
	require.Equal(t, []net.IP{net.ParseIP("127.0.0.1")}, ips)

	_, err = r.LookupIP(context.Background(), "ip", "chaos.proxy.test")
	var dnsErr *net.DNSError
	require.True(t, errors.As(err, &dnsErr) && dnsErr.IsNotFound, "a name listed with no address is not found, got %v", err)

	ips, err = r.LookupIP(context.Background(), "ip", "other.example.com")
	require.NoError(t, err)
	require.Equal(t, []net.IP{net.ParseIP("203.0.113.4")}, ips)
}
