package network

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestIsPublicIP guards the SSRF denylist used for dial-time validation. It
// locks in both the long-standing blocks (loopback / RFC 1918 / link-local /
// ULA) and the hardened cases: CGNAT, IPv6-transition-wrapped internal IPv4
// (6to4 / NAT64), and deprecated IPv6 site-local.
func TestIsPublicIP(t *testing.T) {
	tests := []struct {
		name string
		ip   string
		want bool
	}{
		// Legitimate public targets must still be dialable.
		{"public v4 google dns", "8.8.8.8", true},
		{"public v4 cloudflare", "1.1.1.1", true},
		{"public v6", "2606:4700:4700::1111", true},
		// 6to4 wrapping a *public* IPv4 is legitimately public.
		{"6to4 public 8.8.8.8", "2002:0808:0808::", true},

		// Baseline blocks — regression guard.
		{"loopback v4", "127.0.0.1", false},
		{"private 10/8", "10.0.0.1", false},
		{"private 172.16/12", "172.16.5.4", false},
		{"private 192.168/16", "192.168.1.1", false},
		{"link-local / IMDS", "169.254.169.254", false},
		{"loopback v6", "::1", false},
		{"ula v6", "fc00::1", false},
		{"link-local v6", "fe80::1", false},
		{"unspecified v4", "0.0.0.0", false},
		{"unspecified v6", "::", false},
		{"multicast v4", "224.0.0.1", false},
		{"broadcast v4", "255.255.255.255", false},
		{"interface-local multicast v6", "ff01::1", false},
		{"ipv4-mapped loopback", "::ffff:127.0.0.1", false},

		// CGNAT (RFC 6598).
		{"cgnat low", "100.64.0.1", false},
		{"cgnat high", "100.127.255.255", false},
		{"cgnat boundary just outside (public)", "100.128.0.1", true},

		// IPv4 metadata endpoint smuggled inside IPv6 transition forms.
		{"6to4-wrapped IMDS", "2002:a9fe:a9fe::", false},
		{"nat64 well-known-wrapped IMDS", "64:ff9b::a9fe:a9fe", false},
		{"nat64 local-use-wrapped IMDS", "64:ff9b:1:a9fe:a9:fe00::", false},

		// Deprecated IPv6 site-local (RFC 3879).
		{"site-local fec0::/10", "fec0::1", false},

		// Teredo (RFC 4380). The whole 2001:0000::/32 prefix is refused: the
		// embedded client IPv4 is XOR-obfuscated so none of the stdlib
		// predicates see through it, and the address carries a second,
		// separately attacker-chosen relay IPv4 in bits 32-63.
		// 2001:0000:4136:e378:8000:63bf:5601:5601 obfuscates 169.254.169.254
		// (0xa9fea9fe ^ 0xffffffff = 0x56015601) as the client address.
		{"teredo-wrapped IMDS", "2001:0000:4136:e378:8000:63bf:5601:5601", false},
		{"teredo prefix low", "2001:0::1", false},
		{"teredo prefix high", "2001:0:ffff:ffff:ffff:ffff:ffff:ffff", false},
		// The block is a /32, not a /16: ordinary global unicast that merely
		// starts with 2001: must stay reachable.
		{"global unicast 2001:4860 (Google) stays public", "2001:4860:4860::8888", true},
		{"global unicast 2001:1:: stays public", "2001:1::1", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ip := net.ParseIP(tt.ip)
			if ip == nil {
				t.Fatalf("could not parse IP %q", tt.ip)
			}
			if got := IsPublicIP(ip); got != tt.want {
				t.Errorf("IsPublicIP(%s) = %v, want %v", tt.ip, got, tt.want)
			}
		})
	}
}

// fakeResolver returns a fixed IP set (or error) and counts lookups so tests
// can assert that every dial triggers a fresh resolution.
type fakeResolver struct {
	ips     []net.IP
	err     error
	lookups int
}

func (f *fakeResolver) LookupIP(_ context.Context, _, _ string) ([]net.IP, error) {
	f.lookups++
	return f.ips, f.err
}

func TestSSRFSafeDialContextBlocksNonPublicResolution(t *testing.T) {
	// One public and one private A record: the private one must block the dial
	// entirely (an attacker controlling DNS can mix records).
	resolver := &fakeResolver{ips: []net.IP{net.ParseIP("93.184.216.34"), net.ParseIP("10.0.0.5")}}
	dial := ssrfSafeDialContext(resolver, func(_ context.Context, _, _ string) (net.Conn, error) {
		t.Fatal("dial must not be reached when a resolved IP is non-public")
		return nil, nil
	}, nil)

	_, err := dial(context.Background(), "tcp", "evil.example:443")
	if err == nil || !strings.Contains(err.Error(), "blocked connection to non-public address") {
		t.Fatalf("expected blocked-connection error, got %v", err)
	}
}

func TestSSRFSafeDialContextDialsValidatedIPDirectly(t *testing.T) {
	// The connection must go to the IP that passed validation, not through a
	// second hostname resolution — that closes the DNS-rebinding TOCTOU.
	resolver := &fakeResolver{ips: []net.IP{net.ParseIP("93.184.216.34"), net.ParseIP("93.184.216.35")}}
	var dialed string
	dialErr := errors.New("stop before real network")
	dial := ssrfSafeDialContext(resolver, func(_ context.Context, _, addr string) (net.Conn, error) {
		dialed = addr
		return nil, dialErr
	}, nil)

	_, err := dial(context.Background(), "tcp", "example.com:443")
	if !errors.Is(err, dialErr) {
		t.Fatalf("expected sentinel dial error, got %v", err)
	}
	if dialed != "93.184.216.34:443" {
		t.Fatalf("dialed %q, want first validated IP %q", dialed, "93.184.216.34:443")
	}
}

func TestSSRFSafeDialContextReResolvesPerDial(t *testing.T) {
	// Validation must run on every dial (redirects, pooled-connection re-dials),
	// so a record that turns private between attempts is caught.
	resolver := &fakeResolver{ips: []net.IP{net.ParseIP("127.0.0.1")}}
	dial := ssrfSafeDialContext(resolver, func(_ context.Context, _, _ string) (net.Conn, error) {
		t.Fatal("dial must not be reached")
		return nil, nil
	}, nil)

	for i := 0; i < 2; i++ {
		if _, err := dial(context.Background(), "tcp", "rebind.example:80"); err == nil {
			t.Fatal("expected blocked-connection error")
		}
	}
	if resolver.lookups != 2 {
		t.Fatalf("resolver invoked %d times, want one lookup per dial (2)", resolver.lookups)
	}
}

func TestSSRFSafeDialContextErrorPaths(t *testing.T) {
	t.Run("resolver error propagates", func(t *testing.T) {
		resolver := &fakeResolver{err: errors.New("nxdomain")}
		dial := ssrfSafeDialContext(resolver, nil, nil)
		if _, err := dial(context.Background(), "tcp", "gone.example:443"); err == nil || !strings.Contains(err.Error(), "DNS lookup failed") {
			t.Fatalf("expected DNS lookup error, got %v", err)
		}
	})

	t.Run("empty resolution rejected", func(t *testing.T) {
		resolver := &fakeResolver{}
		dial := ssrfSafeDialContext(resolver, nil, nil)
		if _, err := dial(context.Background(), "tcp", "empty.example:443"); err == nil || !strings.Contains(err.Error(), "no addresses") {
			t.Fatalf("expected no-addresses error, got %v", err)
		}
	})

	t.Run("address without port rejected", func(t *testing.T) {
		resolver := &fakeResolver{ips: []net.IP{net.ParseIP("93.184.216.34")}}
		dial := ssrfSafeDialContext(resolver, nil, nil)
		if _, err := dial(context.Background(), "tcp", "no-port.example"); err == nil || !strings.Contains(err.Error(), "invalid dial address") {
			t.Fatalf("expected invalid-address error, got %v", err)
		}
	})
}

func TestSSRFSafeDialContextBlocksLoopbackLiteral(t *testing.T) {
	// End-to-end through the exported constructor with the real resolver: an IP
	// literal resolves to itself and must be blocked before any connection.
	dial := SSRFSafeDialContext(time.Second)
	if _, err := dial(context.Background(), "tcp", "127.0.0.1:80"); err == nil || !strings.Contains(err.Error(), "blocked connection to non-public address") {
		t.Fatalf("expected blocked-connection error, got %v", err)
	}
}

func TestNewAllowlist_ParsesHostnamesIPsAndCIDRs(t *testing.T) {
	al, err := NewAllowlist([]string{"artifactory.internal.corp", "10.0.0.0/8", "192.168.1.5"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !al.Permits("artifactory.internal.corp", net.ParseIP("203.0.113.1")) {
		t.Fatal("expected hostname entry to permit its own name")
	}
	if !al.Permits("other.example", net.ParseIP("10.1.2.3")) {
		t.Fatal("expected CIDR entry to permit an IP inside the range")
	}
	if !al.Permits("other.example", net.ParseIP("192.168.1.5")) {
		t.Fatal("expected bare-IP entry to permit that exact IP")
	}
}

func TestNewAllowlist_RejectsInvalidEntry(t *testing.T) {
	for _, entry := range []string{"not a host!!", "10.0.0.0/999", "http://host", "host:9000", "999.168.1.1"} {
		t.Run(entry, func(t *testing.T) {
			if _, err := NewAllowlist([]string{entry}); err == nil {
				t.Fatalf("expected error for invalid entry %q", entry)
			}
		})
	}
}

// TestNewAllowlist_RejectsOutOfRangeIPOctetInsteadOfAcceptingAsHostname guards against a
// silent no-op: "999.168.1.1" is shaped like an IPv4 address (four dot-separated numeric
// labels) but fails to parse as one, and would otherwise be RFC-1123-valid as a hostname
// label, defeating the fail-loudly-on-typo goal NewAllowlist documents.
func TestNewAllowlist_RejectsOutOfRangeIPOctetInsteadOfAcceptingAsHostname(t *testing.T) {
	_, err := NewAllowlist([]string{"999.168.1.1"})
	if err == nil {
		t.Fatal("expected error for out-of-range IP octet, got none (silently accepted as hostname)")
	}
	if !strings.Contains(err.Error(), "looks like an IP address") {
		t.Fatalf("expected error to explain the IP-shaped rejection, got %v", err)
	}
}

func TestNewAllowlist_EmptyAndBlankEntriesSkipped(t *testing.T) {
	al, err := NewAllowlist([]string{"", "   ", "artifactory.internal.corp"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !al.Permits("artifactory.internal.corp", net.ParseIP("10.0.0.1")) {
		t.Fatal("expected the one real entry to still be parsed")
	}
}

func TestAllowlist_PermitsHostnameExactMatchCaseInsensitive(t *testing.T) {
	al, err := NewAllowlist([]string{"Artifactory.Internal.Corp"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !al.Permits("artifactory.internal.corp", net.ParseIP("10.0.0.1")) {
		t.Fatal("expected lowercased match")
	}
	if !al.Permits("ARTIFACTORY.INTERNAL.CORP", net.ParseIP("10.0.0.1")) {
		t.Fatal("expected uppercased match")
	}
	if al.Permits("other.internal.corp", net.ParseIP("10.0.0.1")) {
		t.Fatal("expected a different hostname to not match")
	}
}

func TestAllowlist_PermitsCIDRMatch(t *testing.T) {
	al, err := NewAllowlist([]string{"10.0.5.0/24"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !al.Permits("irrelevant.example", net.ParseIP("10.0.5.42")) {
		t.Fatal("expected IP inside allowlisted CIDR to be permitted")
	}
	if al.Permits("irrelevant.example", net.ParseIP("10.0.6.42")) {
		t.Fatal("expected IP outside allowlisted CIDR to be blocked")
	}
}

func TestAllowlist_PermitsBareIPAsSingleHostMatch(t *testing.T) {
	al, err := NewAllowlist([]string{"10.0.5.42"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !al.Permits("irrelevant.example", net.ParseIP("10.0.5.42")) {
		t.Fatal("expected the exact allowlisted IP to be permitted")
	}
	if al.Permits("irrelevant.example", net.ParseIP("10.0.5.43")) {
		t.Fatal("expected a neighboring IP to remain blocked")
	}
}

// TestAllowlist_PermitsIPv4MappedEntries pins that an IPv4-mapped IPv6 entry
// matches its IPv4 destination: Permits unmaps the dialed address, so a mapped
// entry left as an IPv6 prefix would be accepted and then never match.
func TestAllowlist_PermitsIPv4MappedEntries(t *testing.T) {
	al, err := NewAllowlist([]string{"::ffff:127.0.0.1", "::ffff:10.0.0.0/104"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	for _, ip := range []string{"127.0.0.1", "::ffff:127.0.0.1", "10.1.2.3"} {
		if !al.Permits("irrelevant.example", net.ParseIP(ip)) {
			t.Fatalf("expected %s to be permitted by its IPv4-mapped entry", ip)
		}
	}
	for _, ip := range []string{"127.0.0.2", "11.0.0.1"} {
		if al.Permits("irrelevant.example", net.ParseIP(ip)) {
			t.Fatalf("expected %s to remain blocked", ip)
		}
	}
}

func TestAllowlist_NilReceiverPermitsNothing(t *testing.T) {
	var al *Allowlist
	if al.Permits("anything.example", net.ParseIP("10.0.0.1")) {
		t.Fatal("expected nil allowlist to permit nothing")
	}
}

func TestAllowlist_UnwrapsEmbeddedIPv4ForCIDRMatch(t *testing.T) {
	al, err := NewAllowlist([]string{"169.254.169.254/32"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// 6to4-wrapped form of the allowlisted IPv4 must still match, mirroring
	// IsPublicIP's transition-address handling.
	if !al.Permits("irrelevant.example", net.ParseIP("2002:a9fe:a9fe::")) {
		t.Fatal("expected 6to4-wrapped allowlisted IPv4 to be permitted")
	}
}

func TestSSRFSafeDialContextWithAllowlist_PermitsAllowlistedPrivateHost(t *testing.T) {
	al, err := NewAllowlist([]string{"internal.example"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	resolver := &fakeResolver{ips: []net.IP{net.ParseIP("10.0.0.5")}}
	var dialed string
	dialErr := errors.New("stop before real network")
	dial := ssrfSafeDialContext(resolver, func(_ context.Context, _, addr string) (net.Conn, error) {
		dialed = addr
		return nil, dialErr
	}, al)

	_, err = dial(context.Background(), "tcp", "internal.example:443")
	if !errors.Is(err, dialErr) {
		t.Fatalf("expected sentinel dial error, got %v", err)
	}
	if dialed != "10.0.0.5:443" {
		t.Fatalf("dialed %q, want allowlisted private IP %q", dialed, "10.0.0.5:443")
	}
}

func TestSSRFSafeDialContextWithAllowlist_StillBlocksNonAllowlistedPrivateHost(t *testing.T) {
	al, err := NewAllowlist([]string{"internal.example"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	resolver := &fakeResolver{ips: []net.IP{net.ParseIP("10.0.0.5")}}
	dial := ssrfSafeDialContext(resolver, func(_ context.Context, _, _ string) (net.Conn, error) {
		t.Fatal("dial must not be reached for a non-allowlisted private host")
		return nil, nil
	}, al)

	_, err = dial(context.Background(), "tcp", "not-allowlisted.example:443")
	if err == nil || !strings.Contains(err.Error(), "blocked connection to non-public address") {
		t.Fatalf("expected blocked-connection error, got %v", err)
	}
}

func TestSSRFSafeDialContextWithAllowlist_ReResolvesPerDialEvenWhenAllowlisted(t *testing.T) {
	al, err := NewAllowlist([]string{"internal.example"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	resolver := &fakeResolver{ips: []net.IP{net.ParseIP("10.0.0.5")}}
	dial := ssrfSafeDialContext(resolver, func(_ context.Context, _, _ string) (net.Conn, error) {
		return nil, errors.New("stop before real network")
	}, al)

	for i := 0; i < 2; i++ {
		_, _ = dial(context.Background(), "tcp", "internal.example:443")
	}
	if resolver.lookups != 2 {
		t.Fatalf("resolver invoked %d times, want one lookup per dial (2)", resolver.lookups)
	}
}

func TestSSRFSafeDialContextWithAllowlist_NilAllowlistMatchesPlainDialContext(t *testing.T) {
	resolver := &fakeResolver{ips: []net.IP{net.ParseIP("10.0.0.5")}}
	dial := ssrfSafeDialContext(resolver, func(_ context.Context, _, _ string) (net.Conn, error) {
		t.Fatal("dial must not be reached")
		return nil, nil
	}, nil)

	_, err := dial(context.Background(), "tcp", "no-allowlist.example:443")
	if err == nil || !strings.Contains(err.Error(), "blocked connection to non-public address") {
		t.Fatalf("expected blocked-connection error, got %v", err)
	}
}

func TestPrivateNetworkDialContextBlocksLinkLocal(t *testing.T) {
	dial := PrivateNetworkDialContext(time.Second)
	if _, err := dial(context.Background(), "tcp", "169.254.169.254:80"); err == nil || !strings.Contains(err.Error(), "blocked connection to link-local address") {
		t.Fatalf("expected blocked link-local error, got %v", err)
	}
}

func TestPrivateNetworkDialContextBlocksUnspecified(t *testing.T) {
	dial := PrivateNetworkDialContext(time.Second)
	if _, err := dial(context.Background(), "tcp", "0.0.0.0:80"); err == nil || !strings.Contains(err.Error(), "blocked connection to unspecified address") {
		t.Fatalf("expected blocked unspecified error, got %v", err)
	}
}

// TestPrivateNetworkDialContextAllowsLoopback locks in the deliberate
// difference from SSRFSafeDialContext: a self-hosted MCP server on the same
// host is the documented primary use case, so loopback must stay dialable.
func TestPrivateNetworkDialContextAllowsLoopback(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to start test listener: %v", err)
	}
	defer ln.Close()
	go func() {
		conn, err := ln.Accept()
		if err == nil {
			conn.Close()
		}
	}()

	dial := PrivateNetworkDialContext(time.Second)
	conn, err := dial(context.Background(), "tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("expected loopback dial to succeed, got %v", err)
	}
	conn.Close()
}

// TestPrivateNetworkDialContextFallsBackAcrossResolvedAddresses locks in the
// multi-address behavior the MCP feature depends on: "localhost" resolves to
// [::1, 127.0.0.1] on a dual-stack host, and an MCP server bound only to IPv4
// must still be reachable. Pinning the first resolved address would make the
// documented http://localhost:PORT/mcp target undialable.
func TestPrivateNetworkDialContextFallsBackAcrossResolvedAddresses(t *testing.T) {
	ips, err := net.DefaultResolver.LookupIP(context.Background(), "ip", "localhost")
	if err != nil || len(ips) < 2 {
		t.Skipf("localhost does not resolve to multiple addresses here (%v, err=%v)", ips, err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to start test listener: %v", err)
	}
	defer ln.Close()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			conn.Close()
		}
	}()
	_, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatalf("failed to split listener address: %v", err)
	}

	dial := PrivateNetworkDialContext(2 * time.Second)
	conn, err := dial(context.Background(), "tcp", net.JoinHostPort("localhost", port))
	if err != nil {
		t.Fatalf("expected dial to fall back to the reachable resolved address, got %v", err)
	}
	conn.Close()
}

// TestResolvePrivateNetworkTargetPolicy locks in the destination policy that
// PrivateNetworkDialContext and the MCP proxy selector share: link-local and
// unspecified are refused, loopback is permitted, an IP literal resolves to
// itself, and an empty host (a request with no authority) is refused rather
// than passed through.
func TestResolvePrivateNetworkTargetPolicy(t *testing.T) {
	ctx := context.Background()
	if _, err := ResolvePrivateNetworkTarget(ctx, "169.254.169.254"); err == nil || !strings.Contains(err.Error(), "blocked connection to link-local address") {
		t.Fatalf("expected blocked link-local error, got %v", err)
	}
	if _, err := ResolvePrivateNetworkTarget(ctx, "0.0.0.0"); err == nil || !strings.Contains(err.Error(), "blocked connection to unspecified address") {
		t.Fatalf("expected blocked unspecified error, got %v", err)
	}
	ips, err := ResolvePrivateNetworkTarget(ctx, "127.0.0.1")
	if err != nil || len(ips) != 1 || !ips[0].Equal(net.IPv4(127, 0, 0, 1)) {
		t.Fatalf("expected loopback literal to resolve to itself, got %v, %v", ips, err)
	}
	if _, err := ResolvePrivateNetworkTarget(ctx, ""); err == nil {
		t.Fatal("expected an empty host to be refused")
	}
	// Cloud metadata endpoints outside link-local: Alibaba sits in CGNAT and
	// the AWS IPv6 IMDS in unique-local, both ranges this policy otherwise
	// permits, so they need their own block. The transition-wrapped forms
	// must be caught too, as they are for link-local in IsPublicIP.
	for _, host := range []string{
		"100.100.100.200",
		"fd00:ec2::254",
		"::ffff:100.100.100.200", // IPv4-mapped
		"2002:6464:64c8::",       // 6to4 wrapping 100.100.100.200
		"64:ff9b::6464:64c8",     // NAT64 wrapping 100.100.100.200
	} {
		if _, err := ResolvePrivateNetworkTarget(ctx, host); err == nil || !strings.Contains(err.Error(), "blocked connection to cloud metadata endpoint") {
			t.Fatalf("%s: expected blocked metadata endpoint error, got %v", host, err)
		}
	}
	if _, err := ResolvePrivateNetworkTarget(ctx, "2002:a9fe:a9fe::"); err == nil || !strings.Contains(err.Error(), "blocked connection to link-local address") {
		t.Fatalf("expected 6to4-wrapped link-local to be blocked, got %v", err)
	}
	// Neighbours of the blocked endpoints stay permitted: the block is on the
	// endpoints themselves, not on the CGNAT or unique-local ranges.
	for _, host := range []string{"100.100.100.201", "fd00:ec2::255", "10.0.0.5"} {
		if _, err := ResolvePrivateNetworkTarget(ctx, host); err != nil {
			t.Fatalf("%s: expected permitted private target, got %v", host, err)
		}
	}
}

// TestCheckPrivateNetworkLiteral locks in the DNS-free variant used on the
// proxied path: literals are judged by the same policy, bracketed IPv6 is
// accepted, and a hostname is passed through untouched with no lookup.
func TestCheckPrivateNetworkLiteral(t *testing.T) {
	for _, tc := range []struct {
		host string
		want string
	}{
		{"169.254.169.254", "blocked connection to link-local address"},
		{"[fe80::1]", "blocked connection to link-local address"},
		{"0.0.0.0", "blocked connection to unspecified address"},
		{"[64:ff9b::]", "blocked connection to unspecified address"},
		{"2002::", "blocked connection to unspecified address"},
		{"64:ff9b:1::", "blocked connection to unspecified address"},
		{"100.100.100.200", "blocked connection to cloud metadata endpoint"},
		{"[fd00:ec2::254]", "blocked connection to cloud metadata endpoint"},
		{"fd00:ec2::254", "blocked connection to cloud metadata endpoint"},
	} {
		if err := CheckPrivateNetworkLiteral(tc.host); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: expected %q, got %v", tc.host, tc.want, err)
		}
	}
	// 64:ff9b:0:1:: ends in 32 zero bits but lies outside the NAT64 /96: an ordinary address.
	for _, host := range []string{"127.0.0.1", "[::1]", "10.0.0.5", "100.100.100.201", "64:ff9b::a00:5", "2002:a00:5::", "64:ff9b:0:1::"} {
		if err := CheckPrivateNetworkLiteral(host); err != nil {
			t.Fatalf("%s: expected permitted literal, got %v", host, err)
		}
	}
	// A hostname is not resolved: .invalid never resolves (RFC 6761), and a
	// name that would resolve to a blocked address is the proxy's concern.
	for _, host := range []string{"mcp.invalid", "metadata.google.internal", ""} {
		if err := CheckPrivateNetworkLiteral(host); err != nil {
			t.Fatalf("%q: expected hostname to pass through without lookup, got %v", host, err)
		}
	}
}

// TestAllowlistedPrivateDialContextPermitsListedPrivateTargets pins the MCP
// OAuth allowlist policy: a private address passes only when the allowlist
// names it (by hostname or CIDR), public addresses always pass, and every
// validated address is tried in turn so a dual-stack "localhost" still reaches
// an IPv4-only server.
func TestAllowlistedPrivateDialContextPermitsListedPrivateTargets(t *testing.T) {
	al, err := NewAllowlist([]string{"mcp.internal", "10.1.0.0/16"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	allow := func() *Allowlist { return al }
	dialErr := errors.New("stop before real network")
	for _, tc := range []struct {
		host string
		ips  []string
		want []string
	}{
		{"mcp.internal", []string{"::1", "127.0.0.1"}, []string{"[::1]:443", "127.0.0.1:443"}},
		{"other.example", []string{"10.1.2.3"}, []string{"10.1.2.3:443"}},
		{"public.example", []string{"93.184.216.34"}, []string{"93.184.216.34:443"}},
	} {
		var resolved []net.IP
		for _, ip := range tc.ips {
			resolved = append(resolved, net.ParseIP(ip))
		}
		var dialed []string
		dial := allowlistedPrivateDialContext(&fakeResolver{ips: resolved}, func(_ context.Context, _, addr string) (net.Conn, error) {
			dialed = append(dialed, addr)
			return nil, dialErr
		}, allow)
		if _, err := dial(context.Background(), "tcp", net.JoinHostPort(tc.host, "443")); !errors.Is(err, dialErr) {
			t.Fatalf("%s: expected sentinel dial error, got %v", tc.host, err)
		}
		if strings.Join(dialed, ",") != strings.Join(tc.want, ",") {
			t.Fatalf("%s: dialed %v, want %v", tc.host, dialed, tc.want)
		}
	}
}

// TestAllowlistedPrivateDialContextRefusesUnlistedAndMetadata proves the
// allowlist only widens the public policy by the entries it names, and never
// reaches link-local or cloud metadata addresses even when an entry covers
// them (a hostname entry can resolve anywhere).
func TestAllowlistedPrivateDialContextRefusesUnlistedAndMetadata(t *testing.T) {
	al, err := NewAllowlist([]string{"mcp.internal"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	for _, tc := range []struct {
		name  string
		allow *Allowlist
		host  string
		ip    string
		want  string
	}{
		{"unlisted private", al, "other.internal", "10.0.0.5", "blocked connection to non-public address"},
		{"nil allowlist", nil, "mcp.internal", "127.0.0.1", "blocked connection to non-public address"},
		{"listed name resolving to link-local", al, "mcp.internal", "169.254.169.254", "blocked connection to link-local address"},
		{"listed name resolving to metadata", al, "mcp.internal", "100.100.100.200", "blocked connection to cloud metadata endpoint"},
		{"listed name resolving to unspecified", al, "mcp.internal", "0.0.0.0", "blocked connection to unspecified address"},
	} {
		allow := tc.allow
		dial := allowlistedPrivateDialContext(&fakeResolver{ips: []net.IP{net.ParseIP(tc.ip)}}, func(_ context.Context, _, _ string) (net.Conn, error) {
			t.Fatalf("%s: dial must not be reached", tc.name)
			return nil, nil
		}, func() *Allowlist { return allow })
		if _, err := dial(context.Background(), "tcp", net.JoinHostPort(tc.host, "443")); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: expected %q, got %v", tc.name, tc.want, err)
		}
	}
}

// TestAllowlistedPrivateDialContextReadsAllowlistPerDial proves a hot-reloaded
// allowlist applies to the next dial without rebuilding the dialer.
func TestAllowlistedPrivateDialContextReadsAllowlistPerDial(t *testing.T) {
	var current atomic.Pointer[Allowlist]
	dialErr := errors.New("stop before real network")
	dial := allowlistedPrivateDialContext(&fakeResolver{ips: []net.IP{net.ParseIP("10.0.0.5")}}, func(_ context.Context, _, _ string) (net.Conn, error) {
		return nil, dialErr
	}, current.Load)
	if _, err := dial(context.Background(), "tcp", "mcp.internal:443"); err == nil || errors.Is(err, dialErr) {
		t.Fatalf("expected refusal before the allowlist names the host, got %v", err)
	}
	al, err := NewAllowlist([]string{"mcp.internal"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	current.Store(al)
	if _, err := dial(context.Background(), "tcp", "mcp.internal:443"); !errors.Is(err, dialErr) {
		t.Fatalf("expected the reloaded allowlist to permit the dial, got %v", err)
	}
}

func TestCheckAllowlistedPrivateLiteral(t *testing.T) {
	al, err := NewAllowlist([]string{"127.0.0.1", "10.0.0.0/8", "169.254.169.254"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	for _, host := range []string{"127.0.0.1", "10.2.3.4", "93.184.216.34", "mcp.invalid"} {
		if err := CheckAllowlistedPrivateLiteral(host, al); err != nil {
			t.Fatalf("%s: expected permitted, got %v", host, err)
		}
	}
	for _, tc := range []struct {
		host  string
		allow *Allowlist
		want  string
	}{
		{"192.168.1.1", al, "blocked connection to non-public address"},
		{"127.0.0.1", nil, "blocked connection to non-public address"},
		{"169.254.169.254", al, "blocked connection to link-local address"},
	} {
		if err := CheckAllowlistedPrivateLiteral(tc.host, tc.allow); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: expected %q, got %v", tc.host, tc.want, err)
		}
	}
}

func TestValidatePrivateTargetAllowlist(t *testing.T) {
	al, err := ValidatePrivateTargetAllowlist([]string{"localhost", "127.0.0.1", "::1", "10.0.0.0/8", "mcp.corp.internal"})
	if err != nil {
		t.Fatalf("expected valid entries to pass, got %v", err)
	}
	if !al.Permits("localhost", net.ParseIP("127.0.0.1")) {
		t.Fatal("expected localhost to be permitted")
	}
	for _, entry := range []string{
		"169.254.169.254",
		"169.254.0.0/16",
		"fe80::1",
		"0.0.0.0",
		"0.0.0.0/0",
		"::/0",
		"100.100.100.200",
		"100.64.0.0/10",
		"fd00:ec2::254",
		"::ffff:169.254.169.254",
		"::ffff:100.100.100.200",
		"::ffff:0:0/96",
		"metadata.google.internal",
		"metadata",
		"http://localhost:3000",
	} {
		if _, err := ValidatePrivateTargetAllowlist([]string{entry}); err == nil {
			t.Fatalf("%s: expected the entry to be refused", entry)
		}
	}
}

// TestPrivateNetworkDialContextBlocksMetadataEndpoints proves the direct
// dialer refuses the non-link-local metadata endpoints before any dial.
func TestPrivateNetworkDialContextBlocksMetadataEndpoints(t *testing.T) {
	dial := PrivateNetworkDialContext(time.Second)
	for _, addr := range []string{"100.100.100.200:80", "[fd00:ec2::254]:80"} {
		if _, err := dial(context.Background(), "tcp", addr); err == nil || !strings.Contains(err.Error(), "blocked connection to cloud metadata endpoint") {
			t.Fatalf("%s: expected blocked metadata endpoint error, got %v", addr, err)
		}
	}
}

// TestIsLinkLocal pins the always-blocked link-local gate against IPv6
// transition forms: an IPv4 link-local address wrapped in 6to4 or NAT64 is
// still link-local, and the Teredo prefix is refused outright for the same
// reasons IsPublicIP refuses it.
func TestIsLinkLocal(t *testing.T) {
	tests := []struct {
		name string
		ip   string
		want bool
	}{
		{"ipv4 link-local / IMDS", "169.254.169.254", true},
		{"ipv4 link-local low", "169.254.0.1", true},
		{"ipv4-mapped link-local", "::ffff:169.254.169.254", true},
		{"ipv6 link-local", "fe80::1", true},
		{"6to4-wrapped IMDS", "2002:a9fe:a9fe::", true},
		{"nat64 well-known-wrapped IMDS", "64:ff9b::a9fe:a9fe", true},
		{"nat64 local-use-wrapped IMDS", "64:ff9b:1:a9fe:a9:fe00::", true},
		{"teredo-wrapped IMDS", "2001:0000:4136:e378:8000:63bf:5601:5601", true},
		{"teredo prefix low", "2001:0::1", true},

		{"public v4", "8.8.8.8", false},
		{"private v4 is not link-local", "10.0.0.1", false},
		{"loopback v4 is not link-local", "127.0.0.1", false},
		{"public v6", "2606:4700:4700::1111", false},
		{"ula v6 is not link-local", "fd00::1", false},
		{"6to4 public", "2002:0808:0808::", false},
		{"nat64 public", "64:ff9b::0808:0808", false},
		{"global unicast 2001:4860 stays public", "2001:4860:4860::8888", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ip := net.ParseIP(tt.ip)
			if ip == nil {
				t.Fatalf("could not parse IP %q", tt.ip)
			}
			if got := IsLinkLocal(ip); got != tt.want {
				t.Errorf("IsLinkLocal(%s) = %v, want %v", tt.ip, got, tt.want)
			}
		})
	}
}

// newRedirectingServer returns a loopback server whose every response is a
// 302 to target.
func newRedirectingServer(t *testing.T, target string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target, http.StatusFound)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// mustFailGet issues a GET through client and requires it to fail with an
// error mentioning want. A *successful* response is a test failure: it means
// the client reached a destination it must refuse.
func mustFailGet(t *testing.T, client *http.Client, rawURL, want string) {
	t.Helper()
	resp, err := client.Get(rawURL)
	if err == nil {
		resp.Body.Close()
		t.Fatalf("GET %s: expected refusal, got HTTP %d", rawURL, resp.StatusCode)
	}
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("GET %s: expected error containing %q, got %v", rawURL, want, err)
	}
}

// TestNewSSRFSafeHTTPClientRefusesLoopbackEntry: the strict client's dial
// gate refuses a loopback destination outright, so the handler is never
// reached.
func TestNewSSRFSafeHTTPClientRefusesLoopbackEntry(t *testing.T) {
	internal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("loopback target must never be reached through the strict client")
	}))
	defer internal.Close()
	mustFailGet(t, NewSSRFSafeHTTPClient(5*time.Second), internal.URL, "blocked connection to non-public address")
}

// TestGuardedClientRedirectToLoopbackRefusedEndToEnd drives a real redirect
// through http.Client with the strict redirect policy: the entry server
// answers 302 to a loopback target, and the target must never see a request.
// The strict dialer would refuse the loopback entry itself (see the test
// above), so the entry hop is dialed plainly here and only the redirect
// policy is strict - that isolates CheckRedirect as the layer under test.
func TestGuardedClientRedirectToLoopbackRefusedEndToEnd(t *testing.T) {
	internal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("redirect target must never be reached")
	}))
	defer internal.Close()
	for _, target := range []string{internal.URL, "http://169.254.169.254/latest/meta-data/"} {
		entry := newRedirectingServer(t, target)
		client := newGuardedHTTPClient(5*time.Second, (&net.Dialer{}).DialContext, func(ip net.IP, host string) error {
			if !IsPublicIP(ip) {
				return fmt.Errorf("blocked redirect to non-public address %s (host %s)", ip, host)
			}
			return nil
		})
		mustFailGet(t, client, entry.URL, "blocked redirect to non-public address")
	}
}

// TestNewSSRFSafeHTTPClientRefusesRedirectTargets exercises the strict
// client's CheckRedirect directly against loopback, link-local, NAT64-wrapped
// link-local, and non-http targets.
func TestNewSSRFSafeHTTPClientRefusesRedirectTargets(t *testing.T) {
	client := NewSSRFSafeHTTPClient(5 * time.Second)
	for _, target := range []string{
		"http://127.0.0.1:9/internal",
		"http://169.254.169.254/latest/meta-data/",
		"http://[64:ff9b::a9fe:a9fe]/latest/meta-data/",
		"file:///etc/passwd",
	} {
		req, err := http.NewRequest(http.MethodGet, target, nil)
		if err != nil {
			t.Fatalf("new request %s: %v", target, err)
		}
		via := []*http.Request{{URL: &url.URL{Scheme: "https", Host: "entry.example"}}}
		if err := client.CheckRedirect(req, via); err == nil {
			t.Fatalf("redirect to %s must be refused", target)
		}
	}
}

// TestGuardedRedirectHopCap proves the hop cap: the sixth redirect is refused
// even when every hop is otherwise acceptable.
func TestGuardedRedirectHopCap(t *testing.T) {
	client := NewSSRFSafeHTTPClient(5 * time.Second)
	req, _ := http.NewRequest(http.MethodGet, "https://public.example/next", nil)
	via := make([]*http.Request, maxRedirectHops)
	for i := range via {
		via[i] = &http.Request{URL: &url.URL{Scheme: "https", Host: "entry.example"}}
	}
	if err := client.CheckRedirect(req, via); err == nil || !strings.Contains(err.Error(), "redirects") {
		t.Fatalf("expected hop cap error, got %v", err)
	}
}

// TestNewPrivateNetworkHTTPClient locks in the private-network policy: a
// loopback entry is dialable (self-hosted targets are the point), but a
// redirect from it to a link-local or NAT64-wrapped metadata address is
// refused, and the redirect target is never contacted.
func TestNewPrivateNetworkHTTPClient(t *testing.T) {
	client := NewPrivateNetworkHTTPClient(5 * time.Second)

	ok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer ok.Close()
	resp, err := client.Get(ok.URL)
	if err != nil {
		t.Fatalf("loopback entry must be reachable through the private-network client: %v", err)
	}
	resp.Body.Close()

	for _, target := range []string{
		"http://169.254.169.254/latest/meta-data/",
		"http://[64:ff9b::a9fe:a9fe]/latest/meta-data/",
		"http://[2002:a9fe:a9fe::]/latest/meta-data/",
	} {
		mustFailGet(t, client, newRedirectingServer(t, target).URL, "link-local")
	}
	mustFailGet(t, client, newRedirectingServer(t, "http://100.100.100.200/latest/meta-data/").URL, "cloud metadata endpoint")
	mustFailGet(t, client, newRedirectingServer(t, "file:///etc/passwd").URL, "unsupported scheme")
	mustFailGet(t, client, "http://169.254.169.254/latest/meta-data/", "link-local")
}

// fixedProxy is a Transport proxy selector that routes every request through
// one proxy, standing in for HTTP(S)_PROXY in the process environment.
func fixedProxy(t *testing.T, raw string) func(*http.Request) (*url.URL, error) {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse proxy %q: %v", raw, err)
	}
	return func(*http.Request) (*url.URL, error) { return u, nil }
}

func redirectVia() []*http.Request {
	return []*http.Request{{URL: &url.URL{Scheme: "https", Host: "entry.example"}}}
}

// TestGuardedRedirectViaProxyToleratesProxyOnlyDNS: when the redirect hop is
// routed through a proxy, the proxy resolves the hostname on its own side, so a
// local resolver that cannot resolve it (a proxy-only egress deployment) must
// not block the hop. The direct path keeps failing closed on the same error.
func TestGuardedRedirectViaProxyToleratesProxyOnlyDNS(t *testing.T) {
	noDNS := &fakeResolver{err: errors.New("no route to resolver")}
	req, _ := http.NewRequest(http.MethodGet, "https://catalog.example/next", nil)

	proxied := newGuardedHTTPClientWith(5*time.Second, (&net.Dialer{}).DialContext, checkPrivateNetworkPolicy, fixedProxy(t, "http://proxy.internal:3128"), noDNS)
	if err := proxied.CheckRedirect(req, redirectVia()); err != nil {
		t.Fatalf("proxied redirect to an unresolvable hostname must be left to the proxy, got %v", err)
	}

	direct := newGuardedHTTPClientWith(5*time.Second, (&net.Dialer{}).DialContext, checkPrivateNetworkPolicy, nil, noDNS)
	if err := direct.CheckRedirect(req, redirectVia()); err == nil || !strings.Contains(err.Error(), "DNS lookup failed") {
		t.Fatalf("direct redirect with a failing resolver must be refused, got %v", err)
	}
}

// TestNewSSRFSafeHTTPClientReachesConfiguredPrivateProxy pins that the SSRF-safe client
// can use a global API proxy that sits on a private or loopback address, the normal
// self-hosted setup. The proxy is dialed with the private-network policy; direct
// destinations keep the public-only dialer, and the destination is still vetted before
// it is handed to the proxy.
func TestNewSSRFSafeHTTPClientReachesConfiguredPrivateProxy(t *testing.T) {
	var seen atomic.Value
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen.Store(r.URL.Host)
		_, _ = w.Write([]byte("via-proxy"))
	}))
	defer proxy.Close()
	SetDefaultHTTPClientFactory(NewHTTPClientFactory(&GlobalProxyConfig{
		Enabled: true, Type: GlobalProxyTypeHTTP, URL: proxy.URL, EnableForAPI: true,
	}, nil))
	t.Cleanup(func() { SetDefaultHTTPClientFactory(nil) })

	client := NewSSRFSafeHTTPClient(5 * time.Second)
	resp, err := client.Get("http://203.0.113.10/catalog.json")
	if err != nil {
		t.Fatalf("a loopback API proxy must be reachable, got %v", err)
	}
	resp.Body.Close()
	if got, _ := seen.Load().(string); got != "203.0.113.10" {
		t.Fatalf("proxy saw target %q, want 203.0.113.10", got)
	}

	if _, err := client.Get("http://10.0.0.5/catalog.json"); err == nil || !strings.Contains(err.Error(), "non-public") {
		t.Fatalf("a private destination must still be refused before the proxy, got %v", err)
	}
}

// TestGuardedRedirectViaProxyStillAppliesPolicyWhenResolvable: a proxied hop
// is not a policy bypass. When the local resolver does answer, a hostname that
// maps to a blocked address is refused before the proxy is asked for it.
func TestGuardedRedirectViaProxyStillAppliesPolicyWhenResolvable(t *testing.T) {
	metadata := &fakeResolver{ips: []net.IP{net.ParseIP("169.254.169.254")}}
	client := newGuardedHTTPClientWith(5*time.Second, (&net.Dialer{}).DialContext, checkPrivateNetworkPolicy, fixedProxy(t, "http://proxy.internal:3128"), metadata)
	req, _ := http.NewRequest(http.MethodGet, "http://metadata.internal/latest/meta-data/", nil)
	if err := client.CheckRedirect(req, redirectVia()); err == nil || !strings.Contains(err.Error(), "link-local") {
		t.Fatalf("proxied redirect to a hostname resolving to link-local must be refused, got %v", err)
	}
}

// TestGuardedProxySelectorAppliesPolicyToHostnames: on the proxied path the
// dialer only ever sees the proxy, so the selector is where the destination
// policy runs. A hostname that resolves locally to a blocked address is
// refused; one the local resolver cannot resolve is handed to the proxy, which
// resolves it on its own side; an IP literal is checked without DNS.
func TestGuardedProxySelectorAppliesPolicyToHostnames(t *testing.T) {
	proxy := fixedProxy(t, "http://proxy.internal:3128")
	cases := []struct {
		name     string
		target   string
		resolver *fakeResolver
		wantErr  string
	}{
		{"hostname resolving to metadata is refused", "http://metadata.internal/", &fakeResolver{ips: []net.IP{net.ParseIP("169.254.169.254")}}, "link-local"},
		{"hostname resolving to NAT64 metadata is refused", "http://metadata.internal/", &fakeResolver{ips: []net.IP{net.ParseIP("64:ff9b::a9fe:a9fe")}}, "link-local"},
		{"hostname resolving to a public address is proxied", "http://catalog.example/", &fakeResolver{ips: []net.IP{net.ParseIP("93.184.216.34")}}, ""},
		{"unresolvable hostname is left to the proxy", "http://only-the-proxy-knows.corp/", &fakeResolver{err: errors.New("no such host")}, ""},
		{"blocked IP literal is refused without DNS", "http://169.254.169.254/", &fakeResolver{err: errors.New("must not resolve")}, "link-local"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sel := guardedProxySelector(proxy, checkPrivateNetworkPolicy, tc.resolver)
			req, _ := http.NewRequest(http.MethodGet, tc.target, nil)
			got, err := sel(req)
			if tc.wantErr == "" {
				if err != nil || got == nil {
					t.Fatalf("expected the proxy to be selected, got url=%v err=%v", got, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected refusal containing %q, got url=%v err=%v", tc.wantErr, got, err)
			}
		})
	}
}

// TestProxyAwareTransportRoutesByEachRequestsProxyDecision: a request the
// selector routes through the proxy is served by ViaProxy (whose dialer only
// ever sees the proxy), one it does not goes through Direct, and the decision
// is made per request with nothing carried over - a direct request whose
// destination is the proxy's own address still gets the destination policy.
func TestProxyAwareTransportRoutesByEachRequestsProxyDecision(t *testing.T) {
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Served-By", "proxy")
		w.WriteHeader(http.StatusOK)
	}))
	defer proxy.Close()
	proxyURL, _ := url.Parse(proxy.URL)

	direct := &http.Transport{DialContext: SSRFSafeDialContext(5 * time.Second)}
	via := &http.Transport{Proxy: func(*http.Request) (*url.URL, error) { return proxyURL, nil }, DialContext: PrivateNetworkDialContext(5 * time.Second)}
	rt := &ProxyAwareTransport{
		Proxy: func(req *http.Request) (*url.URL, error) {
			if req.URL.Hostname() == "mcp.example" {
				return proxyURL, nil
			}
			return nil, nil
		},
		Direct:   direct,
		ViaProxy: via,
	}
	client := &http.Client{Transport: rt}

	resp, err := client.Get("http://mcp.example/mcp")
	if err != nil {
		t.Fatalf("proxied request: %v", err)
	}
	resp.Body.Close()
	if resp.Header.Get("X-Served-By") != "proxy" {
		t.Fatalf("proxied request must be answered by the proxy, got %q", resp.Header.Get("X-Served-By"))
	}

	mustFailGet(t, client, proxy.URL+"/mcp", "blocked connection to non-public address")

	if _, err := (&ProxyAwareTransport{Proxy: func(*http.Request) (*url.URL, error) { return nil, errors.New("selector failed") }, Direct: direct, ViaProxy: via}).RoundTrip(&http.Request{URL: &url.URL{Scheme: "http", Host: "x.example"}}); err == nil || err.Error() != "selector failed" {
		t.Fatalf("a selector error must be returned as is, got %v", err)
	}
	rt.CloseIdleConnections()
}

// TestCheckProxiedDestination pins the two policies on the proxied path.
func TestCheckProxiedDestination(t *testing.T) {
	cases := []struct {
		name     string
		host     string
		strict   bool
		resolver *fakeResolver
		wantErr  string
	}{
		{"strict refuses private answer", "mcp.corp", true, &fakeResolver{ips: []net.IP{net.ParseIP("10.0.0.5")}}, "non-public"},
		{"strict refuses loopback literal", "127.0.0.1", true, &fakeResolver{err: errors.New("no dns")}, "non-public"},
		{"strict accepts public answer", "mcp.example", true, &fakeResolver{ips: []net.IP{net.ParseIP("93.184.216.34")}}, ""},
		{"strict refuses an unresolvable name rather than trusting the proxy", "only.proxy.knows", true, &fakeResolver{err: errors.New("no dns")}, "DNS lookup failed"},
		{"permissive leaves an unresolvable name to the proxy", "only.proxy.knows", false, &fakeResolver{err: errors.New("no dns")}, ""},
		{"permissive accepts private answer", "mcp.corp", false, &fakeResolver{ips: []net.IP{net.ParseIP("10.0.0.5")}}, ""},
		{"permissive refuses metadata answer", "md.corp", false, &fakeResolver{ips: []net.IP{net.ParseIP("169.254.169.254")}}, "link-local"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckProxiedDestination(context.Background(), tc.host, tc.strict, tc.resolver)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("expected acceptance, got %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected refusal containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

// TestIsTemporaryLookupFailure pins which destination check errors a retry may
// fix: a lookup that ran out of time or failed temporarily, wrapped or not; never
// a name that does not exist, a refusal by policy, or another error.
func TestIsTemporaryLookupFailure(t *testing.T) {
	timedOut := CheckProxiedDestination(context.Background(), "slow.example", true, &fakeResolver{err: context.DeadlineExceeded})
	for _, err := range []error{
		timedOut,
		fmt.Errorf("x: %w", &net.DNSError{Err: "i/o timeout", Name: "slow.example", IsTimeout: true}),
		&net.DNSError{Err: "server misbehaving", Name: "slow.example", IsTemporary: true},
	} {
		if !IsTemporaryLookupFailure(err) {
			t.Fatalf("expected a temporary lookup failure: %v", err)
		}
	}
	notFound := CheckProxiedDestination(context.Background(), "gone.example", true, &fakeResolver{err: &net.DNSError{Err: "no such host", Name: "gone.example", IsNotFound: true}})
	private := CheckProxiedDestination(context.Background(), "mcp.corp", true, &fakeResolver{ips: []net.IP{net.ParseIP("10.0.0.5")}})
	for _, err := range []error{notFound, private, &net.DNSError{Err: "no such host", Name: "x", IsNotFound: true, IsTemporary: true}, errors.New("other"), nil} {
		if IsTemporaryLookupFailure(err) {
			t.Fatalf("expected a definitive failure: %v", err)
		}
	}
}

// TestProxiedDestinationChecksAnInternationalizedHostInItsASCIIForm pins that a
// hostname written in Unicode is looked up and judged in its ASCII (punycode)
// form, the name net/http sends to the proxy: it gets the same decision as that
// form under both proxied policies, including an allowlist entry spelled in it.
func TestProxiedDestinationChecksAnInternationalizedHostInItsASCIIForm(t *testing.T) {
	const unicodeHost, asciiHost = "bücher.example", "xn--bcher-kva.example"
	public := hostResolver{asciiHost: {net.ParseIP("93.184.216.34")}}
	private := hostResolver{asciiHost: {net.ParseIP("10.0.0.5")}}
	listed, err := NewAllowlist([]string{asciiHost})
	if err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{unicodeHost, asciiHost} {
		if err := CheckProxiedDestination(context.Background(), host, true, public); err != nil {
			t.Fatalf("%s: a public answer must pass the strict check, got %v", host, err)
		}
		if err := CheckProxiedDestination(context.Background(), host, true, private); err == nil || !strings.Contains(err.Error(), "non-public address 10.0.0.5 (host "+asciiHost+")") {
			t.Fatalf("%s: a private answer must be refused by the strict check, got %v", host, err)
		}
		if err := CheckAllowlistedProxiedDestination(context.Background(), host, private, listed); err != nil {
			t.Fatalf("%s: the allowlist entry in ASCII form must permit the private answer, got %v", host, err)
		}
		if err := CheckAllowlistedProxiedDestination(context.Background(), host, private, nil); err == nil {
			t.Fatalf("%s: a private answer must be refused without the allowlist entry", host)
		}
	}
}

// TestCheckAllowlistedProxiedDestination pins the allowlisted policy on the proxied
// path: public answers pass, a private answer passes only when the allowlist names the
// host or the address, link-local and metadata answers never pass, and a name the
// resolver cannot answer (a lookup that runs out of time included) is left to the proxy.
func TestCheckAllowlistedProxiedDestination(t *testing.T) {
	byHost, err := NewAllowlist([]string{"mcp.corp"})
	if err != nil {
		t.Fatal(err)
	}
	byAddr, err := NewAllowlist([]string{"10.0.0.0/8", "md.corp"})
	if err != nil {
		t.Fatal(err)
	}
	unspecified, err := NewAllowlist([]string{"0.0.0.0/32", "zero.corp"})
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name     string
		host     string
		resolver *fakeResolver
		allow    *Allowlist
		wantErr  string
	}{
		{"public answer passes", "mcp.example", &fakeResolver{ips: []net.IP{net.ParseIP("93.184.216.34")}}, nil, ""},
		{"private answer refused without an allowlist", "mcp.corp", &fakeResolver{ips: []net.IP{net.ParseIP("10.0.0.5")}}, nil, "non-public address 10.0.0.5"},
		{"private answer passes by hostname", "mcp.corp", &fakeResolver{ips: []net.IP{net.ParseIP("10.0.0.5")}}, byHost, ""},
		{"private answer passes by address", "other.corp", &fakeResolver{ips: []net.IP{net.ParseIP("10.0.0.5")}}, byAddr, ""},
		{"one unlisted answer refuses the name", "mcp.corp", &fakeResolver{ips: []net.IP{net.ParseIP("93.184.216.34"), net.ParseIP("192.168.1.1")}}, byAddr, "non-public address 192.168.1.1"},
		{"metadata answer refused even when the name is listed", "md.corp", &fakeResolver{ips: []net.IP{net.ParseIP("169.254.169.254")}}, byAddr, "link-local"},
		{"private literal refused without an allowlist", "10.0.0.5", &fakeResolver{err: errors.New("no dns")}, nil, "non-public address 10.0.0.5"},
		{"private literal passes when listed", "10.0.0.5", &fakeResolver{err: errors.New("no dns")}, byAddr, ""},
		{"an unresolvable name is left to the proxy", "only.proxy.knows", &fakeResolver{err: errors.New("no dns")}, nil, ""},
		{"a NAT64 literal of 0.0.0.0 is refused although 0.0.0.0/32 is listed", "64:ff9b::", &fakeResolver{err: errors.New("no dns")}, unspecified, "unspecified address"},
		{"a 6to4 literal of 0.0.0.0 is refused although 0.0.0.0/32 is listed", "2002::", &fakeResolver{err: errors.New("no dns")}, unspecified, "unspecified address"},
		{"a name answering a NAT64 form of 0.0.0.0 is refused although listed", "zero.corp", &fakeResolver{ips: []net.IP{net.ParseIP("64:ff9b::")}}, unspecified, "unspecified address"},
		{"a NAT64 literal of a listed private address passes", "64:ff9b::a00:5", &fakeResolver{err: errors.New("no dns")}, byAddr, ""},
		{"a 6to4 literal of a listed private address passes", "2002:a00:5::", &fakeResolver{err: errors.New("no dns")}, byAddr, ""},
		{"an address beside the NAT64 prefix ending in zero bits is not a form of 0.0.0.0", "64:ff9b:0:1::", &fakeResolver{err: errors.New("no dns")}, unspecified, ""},
		{"a lookup that runs out of time is left to the proxy", "only.proxy.knows", &fakeResolver{err: context.DeadlineExceeded}, nil, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckAllowlistedProxiedDestination(context.Background(), tc.host, tc.resolver, tc.allow)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("expected acceptance, got %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected refusal containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

// hostResolver answers per hostname, so a test can make the target public and
// everything else unreachable. IP literals resolve to themselves, like net.Resolver.
type hostResolver map[string][]net.IP

func (h hostResolver) LookupIP(_ context.Context, _, host string) ([]net.IP, error) {
	if ip := net.ParseIP(host); ip != nil {
		return []net.IP{ip}, nil
	}
	if ips, ok := h[host]; ok {
		return ips, nil
	}
	return nil, errors.New("no such host")
}

func TestPublicTargetCheck_PublicTargetReturnsItsAddresses(t *testing.T) {
	ips, err := publicTargetCheck(hostResolver{"files.example": {net.ParseIP("203.0.113.10")}}, nil)(context.Background(), "files.example")
	if err != nil {
		t.Fatalf("public target refused: %v", err)
	}
	if len(ips) != 1 || !ips[0].Equal(net.ParseIP("203.0.113.10")) {
		t.Fatalf("checked addresses = %v, want [203.0.113.10]: the caller tunnels to these", ips)
	}
}

func TestPublicTargetCheck_RefusesNonPublicTargets(t *testing.T) {
	tests := map[string]hostResolver{
		// One public and one private record: the private one blocks, as on the direct path.
		"internal.example": {"internal.example": {net.ParseIP("203.0.113.10"), net.ParseIP("10.0.0.5")}},
		"127.0.0.1":        {},
		"169.254.169.254":  {},
		"fd00:ec2::254":    {},
	}
	for host, resolver := range tests {
		ips, err := publicTargetCheck(resolver, nil)(context.Background(), host)
		if err == nil || !strings.Contains(err.Error(), "blocked connection to non-public address") {
			t.Errorf("%s: expected a non-public address error, got %v", host, err)
		}
		if ips != nil {
			t.Errorf("%s: a refused target must return no addresses to dial, got %v", host, ips)
		}
	}
}

func TestPublicTargetCheck_UnresolvableTargetIsRefused(t *testing.T) {
	_, err := publicTargetCheck(hostResolver{}, nil)(context.Background(), "only-the-proxy-knows.example")
	if err == nil || !strings.Contains(err.Error(), "DNS lookup failed") {
		t.Fatalf("expected a DNS failure, got %v", err)
	}
}

// TestStrictGuardedClientRefusesUnresolvedProxiedDestinations: a strict client fetches URLs an
// unauthenticated caller chose, so a destination the local resolver cannot answer is refused on
// the proxied path (selector and redirect) instead of being left to the proxy to resolve.
func TestStrictGuardedClientRefusesUnresolvedProxiedDestinations(t *testing.T) {
	var proxied atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		proxied.Add(1)
		_, _ = w.Write([]byte("via-proxy"))
	}))
	defer proxy.Close()
	noDNS := &fakeResolver{err: errors.New("no such host")}
	public := func(ip net.IP, host string) error {
		if !IsPublicIP(ip) {
			return fmt.Errorf("blocked connection to non-public address %s (host %s)", ip, host)
		}
		return nil
	}

	strict := newGuardedHTTPClientWithPolicy(5*time.Second, (&net.Dialer{}).DialContext, public, fixedProxy(t, proxy.URL), noDNS, false)
	if _, err := strict.Get("http://internal-only.example/client.json"); err == nil || !strings.Contains(err.Error(), "DNS lookup failed") {
		t.Fatalf("a strict client must refuse a destination it cannot resolve, got %v", err)
	}
	if proxied.Load() != 0 {
		t.Fatal("nothing may reach the proxy unvetted")
	}
	req, _ := http.NewRequest(http.MethodGet, "https://internal-only.example/next", nil)
	if err := strict.CheckRedirect(req, redirectVia()); err == nil || !strings.Contains(err.Error(), "DNS lookup failed") {
		t.Fatalf("a strict client must refuse a redirect it cannot resolve, got %v", err)
	}
}

// TestGuardedClientBoundsIdleConnections: every guarded transport caps and expires idle
// connections, so fetching from many hosts cannot hold sockets open indefinitely.
func TestGuardedClientBoundsIdleConnections(t *testing.T) {
	client := newGuardedHTTPClientWith(5*time.Second, (&net.Dialer{}).DialContext, checkPrivateNetworkPolicy, fixedProxy(t, "http://proxy.internal:3128"), &fakeResolver{})
	aware, ok := client.Transport.(*ProxyAwareTransport)
	if !ok {
		t.Fatalf("transport is %T", client.Transport)
	}
	for name, tr := range map[string]*http.Transport{"direct": aware.Direct, "via proxy": aware.ViaProxy} {
		if tr.MaxIdleConns == 0 || tr.IdleConnTimeout == 0 {
			t.Errorf("%s transport: MaxIdleConns=%d IdleConnTimeout=%v, want both bounded", name, tr.MaxIdleConns, tr.IdleConnTimeout)
		}
	}
	direct, ok := newGuardedHTTPClientWith(5*time.Second, (&net.Dialer{}).DialContext, checkPrivateNetworkPolicy, nil, &fakeResolver{}).Transport.(*http.Transport)
	if !ok || direct.MaxIdleConns == 0 || direct.IdleConnTimeout == 0 {
		t.Errorf("unproxied transport must bound idle connections too")
	}
}

// TestGuardedClientTrustsGlobalProxyTLS pins that the guarded clients (catalog, RSS,
// datasheet, MCP spec fetches) apply the global proxy's TLS settings on the proxied
// path, like the factory's own clients: skip_tls_verify covers only the https:// proxy's
// certificate, and ca_cert_pem is trusted for the proxy and for targets re-signed by a
// TLS-inspecting proxy. One client is built before the CA is saved, to pin that a later
// proxy config reaches a client built earlier.
func TestGuardedClientTrustsGlobalProxyTLS(t *testing.T) {
	targetAddr, targetCA := tlsTarget(t)
	proxyURL, proxyCA := tunnelingHTTPSProxy(t, targetAddr)
	_, targetPort, _ := net.SplitHostPort(targetAddr)
	targetURL := "https://upstream.test:" + targetPort + "/"

	previous := DefaultHTTPClientFactory()
	t.Cleanup(func() { SetDefaultHTTPClientFactory(previous) })
	factory := NewHTTPClientFactory(enabledFor(ClientPurposeAPI, GlobalProxyTypeHTTP, proxyURL), noopTestLogger{})
	SetDefaultHTTPClientFactory(factory)
	builtEarly := NewPrivateNetworkHTTPClient(5 * time.Second)

	for _, tc := range []struct {
		name    string
		skip    bool
		caPEM   string
		wantErr string
	}{
		{"no CA: the proxy hop is refused", false, "", "certificate"},
		{"skip covers the proxy hop only, not the target", true, "", "certificate"},
		{"skip for the hop, target verified by the proxy CA", true, targetCA, ""},
		{"no skip: the CA verifies the proxy and the target", false, proxyCA + targetCA, ""},
		{"no skip, CA for the target only: the proxy hop is verified and refused", false, targetCA, "certificate"},
	} {
		cfg := enabledFor(ClientPurposeAPI, GlobalProxyTypeHTTP, proxyURL)
		cfg.SkipTLSVerify = tc.skip
		cfg.CACertPEM = tc.caPEM
		factory.UpdateProxyConfig(cfg)
		for name, client := range map[string]*http.Client{
			"built before the config": builtEarly,
			"built after the config":  NewPrivateNetworkHTTPClient(5 * time.Second),
		} {
			t.Run(tc.name+"/"+name, func(t *testing.T) {
				r, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, targetURL, nil)
				resp, err := client.Do(r)
				if err == nil {
					resp.Body.Close()
				}
				assertTLSOutcome(t, err, tc.wantErr)
			})
		}
	}
}

// flippingProxy answers proxyURL on its first call and "direct" on every later
// one, standing in for a proxy configuration that changes while a request is in
// flight. It counts its calls.
type flippingProxy struct {
	proxyURL *url.URL
	calls    atomic.Int32
}

// pick implements the selector as described on flippingProxy.
func (f *flippingProxy) pick(*http.Request) (*url.URL, error) {
	if f.calls.Add(1) == 1 {
		return f.proxyURL, nil
	}
	return nil, nil
}

// TestGuardedClientPinsTheProxyDecisionForTheWholeRequest: a guarded client
// decides a request's route once. When the configuration says "proxy" for the
// route pick and "direct" by the time the proxied transport would ask again,
// the request still goes to the proxy and never dials the destination
// directly over the proxied side.
func TestGuardedClientPinsTheProxyDecisionForTheWholeRequest(t *testing.T) {
	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		w.Header().Set("X-Served-By", "target")
	}))
	defer target.Close()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Served-By", "proxy")
	}))
	defer proxy.Close()
	proxyURL, _ := url.Parse(proxy.URL)

	selector := &flippingProxy{proxyURL: proxyURL}
	directDials := atomic.Int32{}
	dial := func(ctx context.Context, netw, addr string) (net.Conn, error) {
		directDials.Add(1)
		return (&net.Dialer{}).DialContext(ctx, netw, addr)
	}
	allow := func(net.IP, string) error { return nil }
	client := newGuardedHTTPClientWith(5*time.Second, dial, allow, selector.pick, &fakeResolver{ips: []net.IP{net.ParseIP("127.0.0.1")}})
	defer client.CloseIdleConnections()

	resp, err := client.Get(target.URL + "/x")
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, "proxy", resp.Header.Get("X-Served-By"), "the request was not sent to the proxy it was routed to")
	require.Zero(t, targetHits.Load(), "the destination was dialed directly over the proxied side")
	require.Zero(t, directDials.Load(), "the direct dialer was used for a proxied request")
	require.EqualValues(t, 1, selector.calls.Load(), "the live configuration was read more than once for one request")
}

// TestGuardedClientNeverTrustsTheProxyCAOnADirectDialAfterAReload: with the
// global proxy CA trusted on the proxied side, a request routed to the proxy
// whose configuration turns "direct" mid-request is not dialed directly with
// those roots: the destination, whose certificate only the proxy CA signs, never
// completes a handshake, and the request fails at the proxy instead.
func TestGuardedClientNeverTrustsTheProxyCAOnADirectDialAfterAReload(t *testing.T) {
	targetAddr, proxyCA := caSignedTarget(t)
	refusing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer refusing.Close()
	proxyURL, _ := url.Parse(refusing.URL)

	cfg := enabledFor(ClientPurposeAPI, GlobalProxyTypeHTTP, refusing.URL)
	cfg.CACertPEM = proxyCA
	previous := DefaultHTTPClientFactory()
	SetDefaultHTTPClientFactory(NewHTTPClientFactory(cfg, noopTestLogger{}))
	t.Cleanup(func() { SetDefaultHTTPClientFactory(previous) })

	selector := &flippingProxy{proxyURL: proxyURL}
	allow := func(net.IP, string) error { return nil }
	client := newGuardedHTTPClientWith(5*time.Second, (&net.Dialer{}).DialContext, allow, selector.pick, &fakeResolver{ips: []net.IP{net.ParseIP("127.0.0.1")}})
	defer client.CloseIdleConnections()

	resp, err := client.Get("https://" + targetAddr + "/")
	if err == nil {
		resp.Body.Close()
		t.Fatalf("the request reached the destination (status %d): it was dialed directly and verified against the proxy CA", resp.StatusCode)
	}
	require.NotContains(t, err.Error(), "certificate", "the destination's certificate was checked, so it was dialed directly")
	require.EqualValues(t, 1, selector.calls.Load())
}

// TestProxyAwareTransportRefusesADirectAnswerOnTheProxiedSide: a ViaProxy whose
// own selector reads the live configuration again, and finds it turned off
// after RoundTrip chose the proxy, fails the request with errProxyRouteChanged
// instead of dialing the destination over the proxied side.
func TestProxyAwareTransportRefusesADirectAnswerOnTheProxiedSide(t *testing.T) {
	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { targetHits.Add(1) }))
	defer target.Close()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer proxy.Close()

	factory := NewHTTPClientFactory(enabledFor(ClientPurposeAPI, GlobalProxyTypeHTTP, proxy.URL), noopTestLogger{})
	previous := DefaultHTTPClientFactory()
	SetDefaultHTTPClientFactory(factory)
	t.Cleanup(func() { SetDefaultHTTPClientFactory(previous) })

	// A caller's own selector that reads the live factory (not the request's snapshot),
	// so its second read sees the configuration change.
	live := func(*http.Request) (*url.URL, error) { return factory.ProxyURLForPurpose(ClientPurposeAPI), nil }
	var once sync.Once
	turnOffAfterFirstRead := func(req *http.Request) (*url.URL, error) {
		u, err := live(req)
		once.Do(func() { factory.UpdateProxyConfig(&GlobalProxyConfig{}) })
		return u, err
	}
	// The proxied side's dialer reaches the target whatever address it is asked
	// for, so a direct dial over it would succeed and be seen.
	var dialed []string
	var mu sync.Mutex
	viaDial := func(ctx context.Context, netw, addr string) (net.Conn, error) {
		mu.Lock()
		dialed = append(dialed, addr)
		mu.Unlock()
		return (&net.Dialer{}).DialContext(ctx, netw, target.Listener.Addr().String())
	}
	rt := &ProxyAwareTransport{
		Proxy:    turnOffAfterFirstRead,
		Direct:   &http.Transport{},
		ViaProxy: &http.Transport{Proxy: turnOffAfterFirstRead, DialContext: viaDial},
	}
	defer rt.CloseIdleConnections()
	_, port, _ := net.SplitHostPort(target.Listener.Addr().String())
	_, err := (&http.Client{Transport: rt}).Get("http://upstream.test:" + port + "/x")
	mu.Lock()
	defer mu.Unlock()
	require.Empty(t, dialed, "the proxied side dialed although its selector answered direct")
	require.ErrorIs(t, err, errProxyRouteChanged)
	require.Zero(t, targetHits.Load(), "the destination was dialed directly over the proxied side")
}

// TestProxyAwareTransportUsesOneSettingsSnapshotPerRequest: when the global
// proxy endpoint and CA rotate while a request is being routed, the request
// keeps the proxy it was routed to and the CA of the same settings: the
// target, signed by the first CA and reached through the first proxy, is
// accepted.
func TestProxyAwareTransportUsesOneSettingsSnapshotPerRequest(t *testing.T) {
	firstCA, secondCA := newTestCA(t), newTestCA(t)
	target := serveSignedBy(t, firstCA, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Served-By", "target")
	}))
	firstProxy, firstTunnels := fixedTunnelProxy(t, target)
	secondProxy, secondTunnels := fixedTunnelProxy(t, target)
	_, port, _ := net.SplitHostPort(target)

	first := enabledFor(ClientPurposeAPI, GlobalProxyTypeHTTP, firstProxy)
	first.CACertPEM = firstCA.pem
	second := enabledFor(ClientPurposeAPI, GlobalProxyTypeHTTP, secondProxy)
	second.CACertPEM = secondCA.pem
	factory := NewHTTPClientFactory(first, noopTestLogger{})
	previous := DefaultHTTPClientFactory()
	SetDefaultHTTPClientFactory(factory)
	t.Cleanup(func() { SetDefaultHTTPClientFactory(previous) })

	live := DefaultProxyFunc(ClientPurposeAPI)
	var once sync.Once
	rotateAfterFirstRead := func(req *http.Request) (*url.URL, error) {
		u, err := live(req)
		once.Do(func() { factory.UpdateProxyConfig(second) })
		return u, err
	}
	rt := &ProxyAwareTransport{
		Proxy:    rotateAfterFirstRead,
		Direct:   &http.Transport{},
		ViaProxy: &http.Transport{Proxy: rotateAfterFirstRead, DialContext: PrivateNetworkDialContext(5 * time.Second)},
	}
	defer rt.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://upstream.test:"+port+"/", nil)
	resp, err := (&http.Client{Transport: rt}).Do(req)
	require.NoError(t, err, "the request was verified with a CA from another configuration than its proxy's")
	resp.Body.Close()
	require.Equal(t, "target", resp.Header.Get("X-Served-By"))
	require.EqualValues(t, 1, firstTunnels.Load(), "the request left its chosen proxy")
	require.Zero(t, secondTunnels.Load())
}

// TestProxiedSideTunnelsAnInternationalizedHostThroughTheHTTPSProxy: a request
// for an internationalized host routed through an https:// global proxy reaches
// its target through the proxy's tunnel; the proxied side dials only the proxy,
// never the destination directly, whatever form of the host net/http dials.
func TestProxiedSideTunnelsAnInternationalizedHostThroughTheHTTPSProxy(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Served-By", "target")
	}))
	defer target.Close()
	proxyURL, proxyCA := tunnelingHTTPSProxy(t, target.Listener.Addr().String())
	cfg := enabledFor(ClientPurposeAPI, GlobalProxyTypeHTTP, proxyURL)
	cfg.CACertPEM = proxyCA
	previous := DefaultHTTPClientFactory()
	SetDefaultHTTPClientFactory(NewHTTPClientFactory(cfg, noopTestLogger{}))
	t.Cleanup(func() { SetDefaultHTTPClientFactory(previous) })

	var mu sync.Mutex
	var dialed []string
	record := func(ctx context.Context, netw, addr string) (net.Conn, error) {
		mu.Lock()
		dialed = append(dialed, addr)
		mu.Unlock()
		return (&net.Dialer{}).DialContext(ctx, netw, addr)
	}
	rt := &ProxyAwareTransport{
		Proxy:    DefaultProxyFunc(ClientPurposeAPI),
		Direct:   &http.Transport{},
		ViaProxy: &http.Transport{Proxy: DefaultProxyFunc(ClientPurposeAPI), DialContext: record},
	}
	defer rt.CloseIdleConnections()
	_, port, _ := net.SplitHostPort(target.Listener.Addr().String())
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://bücher.test:"+port+"/", nil)
	resp, err := (&http.Client{Transport: rt}).Do(req)
	mu.Lock()
	defer mu.Unlock()
	proxyHost := strings.TrimPrefix(proxyURL, "https://")
	for _, addr := range dialed {
		require.Equal(t, proxyHost, addr, "the proxied side dialed %s directly", addr)
	}
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, "target", resp.Header.Get("X-Served-By"))
}

// TestProxiedSideReachesAnInternationalizedHTTPProxy: a plain http proxy whose
// host is an internationalized name is recorded in the form net/http dials (ASCII),
// so the proxied side reaches it and the request is served through it.
func TestProxiedSideReachesAnInternationalizedHTTPProxy(t *testing.T) {
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Served-By", "proxy")
	}))
	defer proxy.Close()
	_, proxyPort, _ := net.SplitHostPort(proxy.Listener.Addr().String())
	cfg := enabledFor(ClientPurposeAPI, GlobalProxyTypeHTTP, "http://bücher.example:"+proxyPort)
	cfg.CACertPEM = newTestCA(t).pem
	previous := DefaultHTTPClientFactory()
	SetDefaultHTTPClientFactory(NewHTTPClientFactory(cfg, noopTestLogger{}))
	t.Cleanup(func() { SetDefaultHTTPClientFactory(previous) })

	var mu sync.Mutex
	var dialed []string
	// The proxy's name does not resolve here: every dial reaches the local proxy
	// listener, and the address net/http asked for is recorded.
	toProxy := func(ctx context.Context, netw, addr string) (net.Conn, error) {
		mu.Lock()
		dialed = append(dialed, addr)
		mu.Unlock()
		return (&net.Dialer{}).DialContext(ctx, netw, proxy.Listener.Addr().String())
	}
	rt := &ProxyAwareTransport{
		Proxy:    DefaultProxyFunc(ClientPurposeAPI),
		Direct:   &http.Transport{},
		ViaProxy: &http.Transport{Proxy: DefaultProxyFunc(ClientPurposeAPI), DialContext: toProxy},
	}
	defer rt.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://api.example/v1", nil)
	resp, err := (&http.Client{Transport: rt}).Do(req)
	require.NoError(t, err, "the proxied side refused to dial the proxy it routed the request to")
	resp.Body.Close()
	require.Equal(t, "proxy", resp.Header.Get("X-Served-By"))
	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, []string{"xn--bcher-kva.example:" + proxyPort}, dialed, "only the proxy, in its ASCII form, is dialed")
}

// rotatingProxyAwareTransport is a ProxyAwareTransport whose route pick first
// applies next to the factory, standing in for an UpdateProxyConfig that lands
// after the transport read the settings and before the route is picked.
func rotatingProxyAwareTransport(factory *HTTPClientFactory, next *GlobalProxyConfig) *ProxyAwareTransport {
	live := DefaultProxyFunc(ClientPurposeAPI)
	var once sync.Once
	pick := func(req *http.Request) (*url.URL, error) {
		once.Do(func() { factory.UpdateProxyConfig(next) })
		return live(req)
	}
	return &ProxyAwareTransport{
		Proxy:    pick,
		Direct:   &http.Transport{},
		ViaProxy: &http.Transport{Proxy: pick, DialContext: PrivateNetworkDialContext(5 * time.Second)},
	}
}

// TestProxyAwareTransportRoutesFromItsOneSettingsRead: when the global proxy
// settings change after the transport read them for a request and before the
// route is picked, the request is routed, verified and pooled with the settings
// of that one read: on an endpoint rotation it stays on the first proxy and its
// CA, and on a CA-only rotation it keeps the CA it read.
func TestProxyAwareTransportRoutesFromItsOneSettingsRead(t *testing.T) {
	firstCA, secondCA := newTestCA(t), newTestCA(t)
	target := serveSignedBy(t, firstCA, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Served-By", "target")
	}))
	_, port, _ := net.SplitHostPort(target)
	get := func(t *testing.T, rt *ProxyAwareTransport) error {
		t.Helper()
		defer rt.CloseIdleConnections()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://upstream.test:"+port+"/", nil)
		resp, err := (&http.Client{Transport: rt}).Do(req)
		if err == nil {
			resp.Body.Close()
		}
		return err
	}
	register := func(t *testing.T, cfg *GlobalProxyConfig) *HTTPClientFactory {
		factory := NewHTTPClientFactory(cfg, noopTestLogger{})
		previous := DefaultHTTPClientFactory()
		SetDefaultHTTPClientFactory(factory)
		t.Cleanup(func() { SetDefaultHTTPClientFactory(previous) })
		return factory
	}

	t.Run("endpoint rotation", func(t *testing.T) {
		firstProxy, firstTunnels := fixedTunnelProxy(t, target)
		secondProxy, secondTunnels := fixedTunnelProxy(t, target)
		first := enabledFor(ClientPurposeAPI, GlobalProxyTypeHTTP, firstProxy)
		first.CACertPEM = firstCA.pem
		second := enabledFor(ClientPurposeAPI, GlobalProxyTypeHTTP, secondProxy)
		second.CACertPEM = secondCA.pem
		factory := register(t, first)
		require.NoError(t, get(t, rotatingProxyAwareTransport(factory, second)), "the request was routed with one read's proxy and verified with another's CA")
		require.EqualValues(t, 1, firstTunnels.Load(), "the request left the proxy of the settings it read")
		require.Zero(t, secondTunnels.Load())
	})
	t.Run("CA-only rotation", func(t *testing.T) {
		proxy, tunnels := fixedTunnelProxy(t, target)
		first := enabledFor(ClientPurposeAPI, GlobalProxyTypeHTTP, proxy)
		first.CACertPEM = firstCA.pem
		second := enabledFor(ClientPurposeAPI, GlobalProxyTypeHTTP, proxy)
		second.CACertPEM = secondCA.pem
		factory := register(t, first)
		require.NoError(t, get(t, rotatingProxyAwareTransport(factory, second)), "the request did not keep the CA of the settings it read")
		require.EqualValues(t, 1, tunnels.Load())
	})
}
