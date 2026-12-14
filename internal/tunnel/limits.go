package tunnel

import "time"

// Every timing and size of the tunnel's two sides is here, in one place.
const (
	// UDPPort is the tunnel's UDP port. 51820 and 51821 are flannel's.
	UDPPort = 51830

	// WebSocketPath is where the fallback listens, behind the server's
	// HTTPS entrypoint: wss://connect.<workspace domain>/tunnel.
	WebSocketPath = "/tunnel"

	// DefaultFallbackListen is where `hatchyard tunnel` serves the fallback
	// by default: plain HTTP, meant to sit behind the HTTPS entrypoint.
	DefaultFallbackListen = ":8080"

	// MTU of the tunnel's interfaces on both sides.
	MTU = 1420

	// MaxDatagram is the largest UDP datagram read.
	MaxDatagram = 65535

	// MaxWebSocketMessage is the largest fallback message: one encrypted
	// packet is at most MTU plus 32 bytes of header and tag, and the
	// handshake messages are smaller.
	MaxWebSocketMessage = MTU + 64

	// WebSocketQueue is how many datagrams wait for a device before new ones
	// are dropped, as a full UDP socket would.
	WebSocketQueue = 1024

	// MaxWebSocketConns caps fallback connections on one server, and
	// MaxWebSocketConnsPerSource the share one source address may hold.
	MaxWebSocketConns          = 4096
	MaxWebSocketConnsPerSource = 32

	// SourceBitsIPv6: IPv6 clients are counted per network of this size
	// for the per-source cap.
	SourceBitsIPv6 = 64

	// FallbackHandshakeDeadline: a fallback connection the server has not
	// answered (that is, with no valid handshake) within this is closed.
	FallbackHandshakeDeadline = 10 * time.Second

	// WebSocketIdle closes a fallback connection when the server has sent
	// nothing on it for this long. The server sends only to a connection
	// that carried authenticated traffic, so only that keeps it open.
	WebSocketIdle = 3 * time.Minute

	// WriteTimeout bounds one write of a datagram to a WebSocket.
	WriteTimeout = 10 * time.Second

	// HTTPSPort and HTTPPort are the two ports the server's address answers.
	HTTPSPort = 443
	HTTPPort  = 80

	// ConnectedWindow: a device whose last handshake is younger than this
	// counts as connected. Devices re-handshake every two minutes while
	// they keep the tunnel alive.
	ConnectedWindow = 3 * time.Minute

	// KeepaliveSeconds is how often a connector sends a keepalive, so its
	// NAT mapping and the fallback connection stay open.
	KeepaliveSeconds = 25

	// UpstreamDialTimeout bounds the dial to the upstream for each stream.
	UpstreamDialTimeout = 10 * time.Second

	// MaxStreams caps the TCP streams open through one server, and
	// MaxStreamsPerDevice the share one device may hold, so one device
	// can't starve the others on a shared server.
	MaxStreams          = 8192
	MaxStreamsPerDevice = 256

	// StreamIdle ends a stream that carried nothing either way for this
	// long.
	StreamIdle = 10 * time.Minute

	// AcceptBackoff is the pause after a failed accept, and ReceiveBackoff
	// after a failed UDP read other than a close.
	AcceptBackoff  = 100 * time.Millisecond
	ReceiveBackoff = 10 * time.Millisecond

	// OfficePort is where a connector listens on its own private address
	// for the server's requests to reach office systems.
	OfficePort = 7000

	// MaxOfficeTarget is the longest host:port a request may name, and
	// MaxOfficeList the longest list of targets a connector reports.
	MaxOfficeTarget = 260
	MaxOfficeList   = 16 << 10

	// OfficeRequestTimeout bounds reading a request and its answer, and
	// OfficeDialTimeout each dial: server to connector, connector to target.
	OfficeRequestTimeout = 10 * time.Second
	OfficeDialTimeout    = 5 * time.Second

	// OfficeAttemptTimeout bounds one connector's try at a target; it
	// outlasts the connector's own dial, so its "unreachable" gets back.
	// When the caller's time is shorter, it is shared between the
	// connectors still to try. OfficeConnectBudget is a listener's whole
	// time to find a connector that reaches the target.
	OfficeAttemptTimeout = OfficeDialTimeout + 3*time.Second

	// OfficeAttemptMargin is added to the connector's dial time for the
	// least a connector's try gets; when the time can't give every
	// connector that much, fewer are tried, the most recently heard first.
	OfficeAttemptMargin = time.Second
	OfficeConnectBudget = 20 * time.Second

	// OfficeRefusedLogEvery limits the log line for a caller refused at an
	// office listener: once per workspace and source in this time.
	OfficeRefusedLogEvery = time.Minute
	officeRefusedLogKeys  = 1024

	// MaxOfficeStreamsPerWorkspace caps the streams one workspace's apps
	// hold open to its office systems.
	MaxOfficeStreamsPerWorkspace = 256

	// DNSPort is the tunnel resolver's port on ServerAddr. DNSTTL is the
	// time to live of its private answers, DNSForwardTimeout bounds each
	// forwarded query, and DNSRatePerSecond with DNSBurst limit the queries
	// one device may have forwarded.
	DNSPort           = 53
	DNSTTL            = 60
	DNSForwardTimeout = 3 * time.Second
	DNSRatePerSecond  = 50
	DNSBurst          = 200
	DNSMaxMessage     = 65535
	dnsTCPIdle        = 10 * time.Second
	maxDNSLimiters    = 4096 // per-device limiters kept; the map starts over past it

	// MaxDNSConnsPerDevice caps one device's open TCP connections to the
	// resolver, and DNSUDPWorkers the UDP queries answered at once; more
	// are dropped, and the device's resolver asks again.
	MaxDNSConnsPerDevice = 8
	DNSUDPWorkers        = 256

	// MaxDNSForwardsPerDevice caps one device's queries in flight, taken
	// before a shared worker; past it the device gets REFUSED at once, so
	// one device can't hold the workers every other device needs.
	MaxDNSForwardsPerDevice = 16
	// MaxDNSForwardsPerWorkspace is the same for all of one workspace's
	// devices together, so one workspace can't hold every shared worker.
	MaxDNSForwardsPerWorkspace = 64

	// ResolvConf is where the pod's own resolver is found when no DNS
	// upstream is set.
	ResolvConf = "/etc/resolv.conf"
	// ReadHeaderTimeout and HTTPIdleTimeout are for the plain HTTP
	// listeners: the :80 redirect and the fallback's listener.
	ReadHeaderTimeout = 10 * time.Second
	HTTPIdleTimeout   = time.Minute
)

// NoForwardBuiltIn are never forwarded, whatever is configured: the
// cluster's default domain and the special-use names (RFC 6761, 6762,
// 7686, 8375, 9476 and the internal TLD) that mean nothing upstream.
var NoForwardBuiltIn = []string{
	"cluster.local", "localhost", "local", "internal", "invalid", "test", "onion", "alt", "home.arpa",
}
