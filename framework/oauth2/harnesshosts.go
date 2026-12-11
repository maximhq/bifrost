//go:build harness

package oauth2

import (
	"context"
	"fmt"
	"net"
	"os"
	"strings"

	"github.com/maximhq/bifrost/core/network"
)

// harnessOAuthHostsEnv maps fixture hostnames to addresses for the lookup that
// vets a proxied OAuth destination, as name=ip pairs separated by commas (the
// MCP harness maps a *.proxy.test name to its loopback fleet). An empty address
// (name=) makes the name unresolvable, the answer of a proxy-only network, so a
// fixture name never reaches the host's resolver. Release builds lack this
// file, so their lookups always go to the system resolver.
const harnessOAuthHostsEnv = "BIFROST_HARNESS_OAUTH_HOSTS"

// init installs the fixture mapping named by harnessOAuthHostsEnv, if any.
func init() {
	raw := strings.TrimSpace(os.Getenv(harnessOAuthHostsEnv))
	if raw == "" {
		return
	}
	hosts := make(map[string][]net.IP)
	for _, entry := range strings.Split(raw, ",") {
		name, addr, ok := strings.Cut(strings.TrimSpace(entry), "=")
		addr = strings.TrimSpace(addr)
		ip := net.ParseIP(addr)
		if !ok || (ip == nil && addr != "") || strings.TrimSpace(name) == "" {
			panic(fmt.Sprintf("%s: entry %q is not name=ip or name=", harnessOAuthHostsEnv, entry))
		}
		key := strings.ToLower(strings.TrimSpace(name))
		if ip == nil {
			if _, listed := hosts[key]; !listed {
				hosts[key] = nil // listed with no address: not found
			}
			continue
		}
		hosts[key] = append(hosts[key], ip)
	}
	proxiedDestinationResolver = fixtureResolver{hosts: hosts, next: net.DefaultResolver}
}

// fixtureResolver answers the hostnames in hosts, a name with no address as not
// found, and asks next for every other.
type fixtureResolver struct {
	hosts map[string][]net.IP
	next  network.IPLookuper
}

// LookupIP implements network.IPLookuper.
func (r fixtureResolver) LookupIP(ctx context.Context, netw, host string) ([]net.IP, error) {
	if ips, ok := r.hosts[strings.ToLower(host)]; ok {
		if len(ips) == 0 {
			return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
		}
		return ips, nil
	}
	return r.next.LookupIP(ctx, netw, host)
}
