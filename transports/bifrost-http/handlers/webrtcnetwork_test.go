package handlers

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"testing"

	"github.com/pion/webrtc/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type webrtcNetworkTestLogger struct {
	mockLogger
	warnings []string
}

func (l *webrtcNetworkTestLogger) Warn(msg string, args ...any) {
	l.warnings = append(l.warnings, fmt.Sprintf(msg, args...))
}

func freeWebRTCUDPPort(t *testing.T) int {
	t.Helper()
	conn, err := net.ListenUDP("udp", &net.UDPAddr{})
	require.NoError(t, err)
	port := conn.LocalAddr().(*net.UDPAddr).Port
	require.NoError(t, conn.Close())
	return port
}

func configureWebRTCNetwork(t *testing.T, address string, udpPort, publicPort int) {
	t.Helper()
	t.Setenv(webrtcFixedPortEnv, "true")
	t.Setenv(webrtcPublicAddressEnv, address)
	t.Setenv(webrtcUDPPortEnv, strconv.Itoa(udpPort))
	t.Setenv(webrtcPublicPortEnv, strconv.Itoa(publicPort))
}

func TestWebRTCNetworkFallback(t *testing.T) {
	port := freeWebRTCUDPPort(t)
	for _, tc := range []struct {
		name     string
		variable string
		value    string
		warning  string
	}{
		{"unset switch", webrtcFixedPortEnv, "", ""},
		{"disabled switch", webrtcFixedPortEnv, "false", ""},
		{"invalid switch", webrtcFixedPortEnv, "invalid", webrtcFixedPortEnv},
		{"missing listener", webrtcUDPPortEnv, "", webrtcUDPPortEnv},
		{"missing public address", webrtcPublicAddressEnv, "", webrtcPublicAddressEnv},
		{"invalid listener", webrtcUDPPortEnv, "65536", webrtcUDPPortEnv},
		{"invalid public port", webrtcPublicPortEnv, "0", webrtcPublicPortEnv},
		{"non-numeric public port", webrtcPublicPortEnv, "not-a-port", webrtcPublicPortEnv},
		{"invalid address format", webrtcPublicAddressEnv, "https://rtc.example.org", webrtcPublicAddressEnv},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configureWebRTCNetwork(t, "203.0.113.10", port, port)
			t.Setenv(tc.variable, tc.value)
			log := &webrtcNetworkTestLogger{}
			network := NewWebRTCNetwork(log)
			t.Cleanup(network.Close)
			require.Nil(t, network)
			require.Same(t, webrtcRelayAPI, network.downstreamAPI(context.Background()))
			if tc.warning == "" {
				assert.Empty(t, log.warnings)
			} else {
				require.Len(t, log.warnings, 1)
				assert.Contains(t, log.warnings[0], tc.warning)
				assert.Contains(t, log.warnings[0], "ordinary ICE")
			}
		})
	}

	t.Run("occupied port", func(t *testing.T) {
		conn, err := net.ListenUDP("udp", &net.UDPAddr{})
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })
		port := conn.LocalAddr().(*net.UDPAddr).Port
		configureWebRTCNetwork(t, "203.0.113.10", port, port)
		log := &webrtcNetworkTestLogger{}
		network := NewWebRTCNetwork(log)
		t.Cleanup(network.Close)
		require.Nil(t, network)
		require.Len(t, log.warnings, 1)
		assert.Contains(t, log.warnings[0], "cannot bind UDP port")
	})
}

func TestWebRTCNetworkDefaultPublicPort(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value string
	}{
		{"empty", ""},
		{"whitespace", " \t"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			port := freeWebRTCUDPPort(t)
			configureWebRTCNetwork(t, "203.0.113.10", port, port)
			t.Setenv(webrtcPublicPortEnv, tc.value)
			log := &webrtcNetworkTestLogger{}
			network := NewWebRTCNetwork(log)
			require.NotNil(t, network)
			t.Cleanup(network.Close)

			assert.Equal(t, port, network.publicPort)
			api := network.downstreamAPI(context.Background())
			require.NotSame(t, webrtcRelayAPI, api)
			pc := networkTestPeer(t, api)
			assertNetworkCandidate(t, pc, "203.0.113.10", port)
			assert.Empty(t, log.warnings)
		})
	}
}

func TestWebRTCNetworkDNSRefresh(t *testing.T) {
	localPort := freeWebRTCUDPPort(t)
	publicPort := 20000
	if localPort == publicPort {
		publicPort++
	}
	configureWebRTCNetwork(t, "rtc.example.org", localPort, publicPort)
	log := &webrtcNetworkTestLogger{}
	network := NewWebRTCNetwork(log)
	require.NotNil(t, network)
	t.Cleanup(network.Close)

	var ip = netip.MustParseAddr("203.0.113.10")
	var dnsErr error
	network.lookupIP = func(_ context.Context, family, host string) ([]netip.Addr, error) {
		require.Equal(t, "ip", family)
		require.Equal(t, "rtc.example.org", host)
		return []netip.Addr{ip}, dnsErr
	}
	ctx := context.Background()

	// Gather real SDP offers and inspect the advertised candidates on the same shared
	// listener. The public port is deliberately different from its local port.
	// 中文：使用真实 Pion SDP 候选验证端口映射，而不是只检查配置结构体。
	first := network.downstreamAPI(ctx)
	require.NotSame(t, webrtcRelayAPI, first)
	require.Same(t, first, network.downstreamAPI(ctx))
	firstPC := networkTestPeer(t, first)
	assertNetworkCandidate(t, firstPC, ip.String(), publicPort)

	ip = netip.MustParseAddr("203.0.113.20")
	second := network.downstreamAPI(ctx)
	require.NotSame(t, first, second)
	secondPC := networkTestPeer(t, second)
	assertNetworkCandidate(t, secondPC, ip.String(), publicPort)
	assert.Contains(t, firstPC.LocalDescription().SDP, " 203.0.113.10 "+strconv.Itoa(publicPort)+" typ host")
	assert.NotContains(t, firstPC.LocalDescription().SDP, " 203.0.113.20 ")
	assert.Same(t, second, network.downstreamAPI(ctx))
	for _, addr := range network.mux.GetListenAddresses() {
		assert.Equal(t, localPort, addr.(*net.UDPAddr).Port)
	}

	dnsErr = errors.New("DNS unavailable")
	assert.Same(t, webrtcRelayAPI, network.downstreamAPI(ctx))
	require.Len(t, log.warnings, 1)
	assert.Contains(t, log.warnings[0], "DNS unavailable")
	dnsErr = nil
	assert.Same(t, second, network.downstreamAPI(ctx))
}

func networkTestPeer(t *testing.T, api *webrtc.API) *webrtc.PeerConnection {
	t.Helper()
	pc, err := api.NewPeerConnection(webrtc.Configuration{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = pc.Close() })
	_, err = pc.CreateDataChannel("test", nil)
	require.NoError(t, err)
	return pc
}

func assertNetworkCandidate(t *testing.T, pc *webrtc.PeerConnection, ip string, port int) {
	t.Helper()
	offer, err := pc.CreateOffer(nil)
	require.NoError(t, err)
	sdp := gatheredSDP(t, pc, offer)
	assert.Contains(t, sdp, " "+ip+" "+strconv.Itoa(port)+" typ host")
}

// localWebRTCIPv4 returns an address on the host's real network rather than loopback,
// so the two ordinary peers can reach the relay's shared socket over ICE.
// 中文：用同一台测试机上的真实网卡地址，测试两个普通 WebRTC 对端与共享端口中继通信。
func localWebRTCIPv4(t *testing.T) string {
	t.Helper()
	addrs, err := net.InterfaceAddrs()
	require.NoError(t, err)
	for _, addr := range addrs {
		if ip, ok := addr.(*net.IPNet); ok && ip.IP.To4() != nil && ip.IP.IsGlobalUnicast() {
			return ip.IP.String()
		}
	}
	t.Skip("no non-loopback IPv4 interface available")
	return ""
}
