package network

import (
	"strconv"
	"strings"
	"testing"
)

func TestDialAddrHost(t *testing.T) {
	tests := []struct {
		addr string
		want string
	}{
		{"example.com:443", "example.com"},
		{"127.0.0.1:8080", "127.0.0.1"},
		{"[::1]:8080", "::1"},
		{"[2001:db8::1]:443", "2001:db8::1"},
		{"example.com", "example.com"}, // no port
		{"[::1]", "::1"},               // bracketed, no port
	}
	for _, tt := range tests {
		if got := DialAddrHost(tt.addr); got != tt.want {
			t.Errorf("DialAddrHost(%q) = %q, want %q", tt.addr, got, tt.want)
		}
	}
}

func TestNoProxyBypassIPv6(t *testing.T) {
	// An IPv6 literal listed in no_proxy must match after host extraction
	if !shouldBypassProxy(DialAddrHost("[::1]:8080"), "::1") {
		t.Error("[::1]:8080 should bypass proxy when no_proxy contains ::1")
	}
	if shouldBypassProxy(DialAddrHost("[2001:db8::1]:443"), "::1") {
		t.Error("non-listed IPv6 target must not bypass proxy")
	}
}

// TestMatchesNoProxyList pins that every entry of a comma-separated no_proxy list is
// honoured. The fasthttp factory path used to hand the whole list to shouldBypassProxy
// as one pattern, so "a.example,b.example" bypassed neither host.
func TestMatchesNoProxyList(t *testing.T) {
	list := "bedrock-runtime.us-east-1.amazonaws.com, .vpce.amazonaws.com,*.internal.corp"
	tests := map[string]bool{
		"bedrock-runtime.us-east-1.amazonaws.com":                true,
		"vpce-0abc.bedrock-runtime.us-east-1.vpce.amazonaws.com": true,
		"svc.internal.corp":                     true,
		"internal.corp":                         false,
		"us-central1-aiplatform.googleapis.com": false,
	}
	for host, want := range tests {
		if got := MatchesNoProxy(host, list); got != want {
			t.Errorf("MatchesNoProxy(%q) = %v, want %v", host, got, want)
		}
	}
	if MatchesNoProxy("anything.example", "") {
		t.Error("an empty list must match nothing")
	}
}

// TestMatchesNoProxyNormalizesTheHost: a host and a no_proxy entry are
// compared in one form (the ASCII form of an internationalized name, lower
// case, no trailing dot), so the route picked from a request URL (Unicode
// host) and the route a dialer picks from the address net/http dials (ASCII
// host) agree whichever spelling the entry uses.
func TestMatchesNoProxyNormalizesTheHost(t *testing.T) {
	for _, tc := range []struct{ host, noProxy string }{
		{"bücher.example", "xn--bcher-kva.example"},
		{"xn--bcher-kva.example", "bücher.example"},
		{"bücher.example", "bücher.example"},
		{"BÜCHER.example.", "xn--bcher-kva.example"},
		{"api.bücher.example", ".xn--bcher-kva.example"},
		{"api.xn--bcher-kva.example", "*.bücher.example"},
		{"Example.COM.", "example.com"},
		{"example.com", "EXAMPLE.com."},
	} {
		if !MatchesNoProxy(tc.host, tc.noProxy) {
			t.Errorf("MatchesNoProxy(%q, %q) = false, want true", tc.host, tc.noProxy)
		}
	}
	if MatchesNoProxy("bücher.example", "xn--bcher-kva.other") {
		t.Error("an internationalized host matched another name's entry")
	}
	if allocs := testing.AllocsPerRun(100, func() { MatchesNoProxy("api.example.com", "a.example,.vpce.amazonaws.com") }); allocs != 0 {
		t.Errorf("a lowercase ASCII host and list allocate %v times per match, want 0", allocs)
	}
}

// TestNoProxyPatternEndingInAUnicodeFullStopMatches: a no_proxy entry whose last
// separator is a Unicode full stop is the same name as its ASCII spelling (the root
// dot is removed after the IDNA conversion), as an exact and as a suffix entry.
func TestNoProxyPatternEndingInAUnicodeFullStopMatches(t *testing.T) {
	for _, tc := range []struct{ host, noProxy string }{
		{"bücher.example", "bücher.example。"},
		{"xn--bcher-kva.example", "bücher.example。"},
		{"api.bücher.example", ".bücher.example。"},
		{"api.example.com", "*.example．com。"},
	} {
		if !MatchesNoProxy(tc.host, tc.noProxy) {
			t.Errorf("MatchesNoProxy(%q, %q) = false, want true", tc.host, tc.noProxy)
		}
		cfg := installedProxyConfig(&GlobalProxyConfig{NoProxy: tc.noProxy})
		if !connectDirect(tc.host, cfg) {
			t.Errorf("connectDirect(%q) with no_proxy %q = false, want true", tc.host, tc.noProxy)
		}
	}
}

// BenchmarkConnectDirectMiss measures the route pick for an ASCII host that matches
// no entry, with an empty, a short and a long no_proxy list as the factory installs
// them (ASCII and internationalized entries): no allocation per request.
func BenchmarkConnectDirectMiss(b *testing.B) {
	long := make([]string, 0, 64)
	for i := 0; i < 32; i++ {
		long = append(long, "svc"+strconv.Itoa(i)+".internal.corp", ".bücher"+strconv.Itoa(i)+".example")
	}
	for _, bc := range []struct{ name, noProxy string }{
		{"empty", ""},
		{"short", "localhost,.internal.corp,bücher.example"},
		{"long", strings.Join(long, ",")},
	} {
		cfg := installedProxyConfig(&GlobalProxyConfig{NoProxy: bc.noProxy})
		b.Run(bc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if connectDirect("api.openai.com", cfg) {
					b.Fatal("an unlisted host connected directly")
				}
			}
		})
	}
}
