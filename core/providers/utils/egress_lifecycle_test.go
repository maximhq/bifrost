package utils

import (
	"testing"

	"github.com/maximhq/bifrost/core/network/proxytest"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/valyala/fasthttp"
)

// fasthttp deletes an outer HostClient that holds no connection, and an egress outer never
// holds one. Exit clients must therefore be shared by settings: a new outer HostClient with
// the same settings gets the same exits, so their connections survive the cleanup.
func TestPoolExitClientsSurviveOuterHostClientReplacement(t *testing.T) {
	exits := []*proxytest.Recorder{
		proxytest.NewHTTPRecorder(t, "a", "tcp4"),
		proxytest.NewHTTPRecorder(t, "b", "tcp4"),
	}
	client := poolClient(httpExitPool(schemas.PoolRoundRobin, exits...))
	tr, ok := client.Transport.(*egressTransport)
	if !ok {
		t.Fatalf("pool client transport is %T, want *egressTransport", client.Transport)
	}

	first := tr.hostClientsFor(settingsOf(&fasthttp.HostClient{Addr: "pool-target.example:80"}))
	replaced := tr.hostClientsFor(settingsOf(&fasthttp.HostClient{Addr: "pool-target.example:80"}))
	for i := range first {
		if first[i] != replaced[i] {
			t.Fatalf("exit %d was rebuilt for an identical outer client", i)
		}
	}

	other := tr.hostClientsFor(settingsOf(&fasthttp.HostClient{Addr: "other.example:80"}))
	if other[0] == first[0] {
		t.Fatal("exits for a different host must not be shared")
	}
}
