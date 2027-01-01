package handlers

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/pion/ice/v4"
	"github.com/pion/webrtc/v4"
)

const (
	webrtcFixedPortEnv     = "BIFROST_WEBRTC_FIXED_PORT_ENABLED"
	webrtcUDPPortEnv       = "BIFROST_WEBRTC_UDP_PORT"
	webrtcPublicAddressEnv = "BIFROST_WEBRTC_PUBLIC_ADDRESS"
	webrtcPublicPortEnv    = "BIFROST_WEBRTC_PUBLIC_PORT"
	webrtcDNSLookupTimeout = 3 * time.Second
)

// WebRTCNetwork owns the optional shared browser-facing UDP listener for Live and Realtime.
// A nil network means ordinary ICE gathering, just as before.
// 中文：Live 和 Realtime 的客户端连接共用一个 UDP 监听器；nil 表示保持原有的动态端口 ICE 模式。
type WebRTCNetwork struct {
	mux           ice.UDPMux
	udpPort       int
	publicAddress string
	publicPort    int
	logger        schemas.Logger
	lookupIP      func(context.Context, string, string) ([]netip.Addr, error)

	mu        sync.Mutex
	addresses []string
	api       *webrtc.API
}

// NewWebRTCNetwork reads deployment settings once and binds the listener. Invalid or
// missing settings must not prevent HTTP, WebSocket, or ordinary WebRTC from starting.
// 中文：启动时读取部署配置并绑定监听端口；配置缺失、无效或端口被占用时，只关闭固定端口模式。
func NewWebRTCNetwork(logger schemas.Logger) *WebRTCNetwork {
	raw := strings.TrimSpace(os.Getenv(webrtcFixedPortEnv))
	if raw == "" {
		return nil
	}
	enabled, err := strconv.ParseBool(raw)
	if err != nil {
		logger.Warn("WebRTC fixed-port mode disabled: invalid %s; using ordinary ICE", webrtcFixedPortEnv)
		return nil
	}
	if !enabled {
		return nil
	}

	var missing []string
	for _, name := range []string{webrtcUDPPortEnv, webrtcPublicAddressEnv} {
		if strings.TrimSpace(os.Getenv(name)) == "" {
			missing = append(missing, name)
		}
	}
	if len(missing) != 0 {
		logger.Warn("WebRTC fixed-port mode disabled: missing environment variables %s; using ordinary ICE", strings.Join(missing, ", "))
		return nil
	}

	udpPort, err := webrtcEnvPort(webrtcUDPPortEnv)
	if err != nil {
		logger.Warn("WebRTC fixed-port mode disabled: %v; using ordinary ICE", err)
		return nil
	}
	// Most deployments publish the same UDP port as the listener. Only override it
	// when NAT or a UDP proxy maps a different external port.
	// 中文：内外端口相同时只需配置监听端口；仅当 NAT 或 UDP 反代转换端口时才单独配置公网端口。
	publicPort := udpPort
	if strings.TrimSpace(os.Getenv(webrtcPublicPortEnv)) != "" {
		publicPort, err = webrtcEnvPort(webrtcPublicPortEnv)
		if err != nil {
			logger.Warn("WebRTC fixed-port mode disabled: %v; using ordinary ICE", err)
			return nil
		}
	}
	address := strings.TrimSpace(os.Getenv(webrtcPublicAddressEnv))
	if _, err := netip.ParseAddr(address); err != nil && strings.ContainsAny(address, ":/ \t\r\n") {
		logger.Warn("WebRTC fixed-port mode disabled: %s must be an IP address or hostname without scheme or port; using ordinary ICE", webrtcPublicAddressEnv)
		return nil
	}

	// Bind all interfaces, not the advertised public address: a container or a VM behind
	// NAT usually does not own that address. One wildcard socket also avoids picking a
	// single interface when several interfaces map to the same external candidate.
	// 中文：监听实际本地接口，而不是公网 IP。容器桥接或 NAT 后的机器通常没有该公网 IP；
	// 通配监听也避免多网卡映射至同一公网候选地址时选错接口。
	conn, err := net.ListenUDP("udp", &net.UDPAddr{Port: udpPort})
	if err != nil {
		logger.Warn("WebRTC fixed-port mode disabled: cannot bind UDP port %d: %v; using ordinary ICE", udpPort, err)
		return nil
	}

	network := &WebRTCNetwork{
		mux:           webrtc.NewICEUDPMux(nil, conn),
		udpPort:       udpPort,
		publicAddress: address,
		publicPort:    publicPort,
		logger:        logger,
		lookupIP:      net.DefaultResolver.LookupNetIP,
	}
	logger.Info("WebRTC fixed-port mode enabled: listening on UDP %d, advertising %s (DNS resolved per session)", udpPort, net.JoinHostPort(address, strconv.Itoa(publicPort)))
	return network
}

func webrtcEnvPort(name string) (int, error) {
	port, err := strconv.Atoi(strings.TrimSpace(os.Getenv(name)))
	if err != nil || port < 1 || port > 65535 {
		return 0, fmt.Errorf("%s must be set to a UDP port between 1 and 65535", name)
	}
	return port, nil
}

// Close releases the shared listener after the gateway has closed its active relays.
// 中文：关闭中继会话后由网关释放共享端口，单个会话结束不能关闭其他会话的监听器。
func (n *WebRTCNetwork) Close() {
	if n != nil {
		_ = n.mux.Close()
	}
}

func newWebRTCSettingEngine() webrtc.SettingEngine {
	var se webrtc.SettingEngine
	se.SetICETimeouts(webrtcICEDisconnectedTimeout, webrtcICEFailedTimeout, webrtcICEKeepaliveInterval)
	return se
}

// downstreamAPI resolves the advertised hostname for each new browser-facing connection.
// Existing sessions keep their original ICE state; DNS changes require neither a listener
// restart nor modification of a live PeerConnection. Upstream connections use ordinary ICE.
// 中文：每次新建客户端连接时重新解析域名；已建立会话的 ICE 状态不变，
// 不必重启监听器或修改正在运行的 PeerConnection。上游保持原有的 ICE 连接方式。
func (n *WebRTCNetwork) downstreamAPI(ctx context.Context, ticket ...bool) *webrtc.API {
	preparing := len(ticket) > 0 && ticket[0]
	fallback := webrtcRelayAPI
	if preparing {
		fallback = webrtcTicketAPI
	}
	if n == nil {
		return fallback
	}

	addresses, err := n.resolveAddresses(ctx)
	if err != nil {
		n.logger.Warn("WebRTC fixed-port mode unavailable for this session: cannot resolve %s: %v; using ordinary ICE", n.publicAddress, err)
		return fallback
	}

	n.mu.Lock()
	defer n.mu.Unlock()
	if !preparing && n.api != nil && slices.Equal(n.addresses, addresses) {
		return n.api
	}

	// Pion rewrites advertised ICE candidates, not packets or the local socket.
	// The external UDP port may therefore differ from the container's listening port.
	// 中文：Pion 只改写 SDP 中对外公告的 ICE 地址和端口，不修改媒体数据，
	// 因此宿主机的端口映射与容器内监听端口可以不同。
	se := newWebRTCSettingEngine()
	if preparing {
		se.SetICETimeouts(webrtcICEDisconnectedTimeout, 0, webrtcICEKeepaliveInterval)
	}
	se.SetICEUDPMux(n.mux)
	if err := se.SetICEAddressRewriteRules(webrtc.ICEAddressRewriteRule{
		External:        addresses,
		AsCandidateType: webrtc.ICECandidateTypeHost,
		Mode:            webrtc.ICEAddressRewriteReplace,
		OriginalPort:    n.udpPort,
		NewPort:         n.publicPort,
	}); err != nil {
		n.logger.Warn("WebRTC fixed-port mode unavailable for this session: %v; using ordinary ICE", err)
		return fallback
	}
	api := webrtc.NewAPI(webrtc.WithSettingEngine(se))
	if preparing {
		return api
	}
	n.api = api
	n.addresses = addresses
	n.logger.Info("WebRTC fixed-port ICE addresses for %s updated to %v, public UDP port %d", n.publicAddress, addresses, n.publicPort)
	return n.api
}

func (n *WebRTCNetwork) resolveAddresses(ctx context.Context) ([]string, error) {
	var ips []netip.Addr
	if ip, err := netip.ParseAddr(n.publicAddress); err == nil {
		ips = []netip.Addr{ip}
	} else {
		ctx, cancel := context.WithTimeout(ctx, webrtcDNSLookupTimeout)
		defer cancel()
		var err error
		ips, err = n.lookupIP(ctx, "ip", n.publicAddress)
		if err != nil {
			return nil, err
		}
	}

	// Only advertise address families the listener can actually serve, for example
	// when a dual-stack hostname is configured in an IPv4-only Docker bridge.
	// 中文：仅公告监听器实际可服务的地址族，例如 IPv4-only 容器不公告域名的 AAAA 记录。
	var ipv4, ipv6 bool
	for _, addr := range n.mux.GetListenAddresses() {
		if udpAddr, ok := addr.(*net.UDPAddr); ok && udpAddr.IP.IsGlobalUnicast() {
			if udpAddr.IP.To4() != nil {
				ipv4 = true
			} else if udpAddr.IP.To16() != nil {
				ipv6 = true
			}
		}
	}
	var addresses []string
	for _, ip := range ips {
		ip = ip.Unmap()
		if !ip.IsValid() || ip.IsUnspecified() || ip.Zone() != "" {
			continue
		}
		if (ip.Is4() && ipv4) || (ip.Is6() && ipv6) {
			addresses = append(addresses, ip.String())
		}
	}
	if len(addresses) == 0 {
		return nil, fmt.Errorf("no usable IP address for the UDP listener")
	}
	slices.Sort(addresses)
	return slices.Compact(addresses), nil
}
