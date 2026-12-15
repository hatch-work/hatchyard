package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/hatch-work/hatchyard/internal/connector"
	"github.com/hatch-work/hatchyard/internal/netpeers"
	"github.com/hatch-work/hatchyard/internal/tunnel"
)

func init() {
	Register(Command{Name: "connector", Summary: "Run the private network connector inside your office network (settings come from HATCHYARD_* variables)", Run: runConnector})
	Register(Command{Name: "tunnel", Summary: "Run the server side of the private network", Run: runTunnel})
}

// tunnelSignalContext ends on Ctrl-C or SIGTERM. Tests replace it.
var tunnelSignalContext = func() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

// connectorConfig reads the connector's settings: from its saved join in
// its data directory (HATCHYARD_DATA, default /data) when there is one;
// else it joins with HATCHYARD_JOIN at HATCHYARD_ENDPOINT, saves the
// answer there and uses it; else from the manual variables
// (HATCHYARD_SERVER_KEY, HATCHYARD_ADDR, HATCHYARD_KEY_FILE), for tests and
// hand setups.
//
// Once a join is saved it wins: HATCHYARD_JOIN, HATCHYARD_SERVER_KEY,
// HATCHYARD_ADDR and HATCHYARD_ENDPOINT are ignored. HATCHYARD_ALLOW_NAMES
// only adds names to the team's; HATCHYARD_ALLOW and HATCHYARD_TRANSPORT
// apply in every case. The key is HATCHYARD_KEY_FILE when set, else
// <data>/key. With createKey a missing key file is made (joining always
// may). joinHTTP nil means a plain HTTPS client.
func connectorConfig(ctx context.Context, getenv func(string) string, createKey bool, joinHTTP *http.Client) (connector.Config, error) {
	var cfg connector.Config
	dataDir := strings.TrimSpace(getenv("HATCHYARD_DATA"))
	if dataDir == "" {
		dataDir = connector.DefaultDataDir
	}
	keyFile := strings.TrimSpace(getenv("HATCHYARD_KEY_FILE"))
	if keyFile == "" {
		keyFile = filepath.Join(dataDir, connector.KeyFileName)
	}
	st, joined, err := connector.LoadState(dataDir)
	if err != nil {
		return cfg, err
	}
	if code := strings.TrimSpace(getenv("HATCHYARD_JOIN")); !joined && code != "" {
		endpoint := strings.TrimSpace(getenv("HATCHYARD_ENDPOINT"))
		if endpoint == "" {
			return cfg, errors.New("HATCHYARD_ENDPOINT is not set: it is the server's name, in the command Hatchyard showed for this connector")
		}
		if err := os.MkdirAll(dataDir, 0o700); err != nil {
			return cfg, fmt.Errorf("the connector's data directory %s could not be made: %w", dataDir, err)
		}
		if err := connector.CheckWritable(dataDir); err != nil {
			return cfg, err
		}
		key, err := tunnel.LoadKey(keyFile, true)
		if err != nil {
			return cfg, err
		}
		st, err = connector.Join(ctx, joinHTTP, endpoint, connector.JoinRequest{
			Code: code, PublicKey: key.Public().String(), Version: Version,
			LANAddress: connector.LANAddress(getenv("HATCHYARD_LAN_ADDR")),
		})
		if err != nil {
			return cfg, err
		}
		if err := connector.SaveState(dataDir, st); err != nil {
			return cfg, err
		}
		joined, cfg.Joined = true, true
	}
	switch {
	case joined:
		cfg.ServerKey, _ = tunnel.ParsePublicKey(st.ServerPublicKey)
		cfg.Addr, _ = netip.ParseAddr(st.Address)
		cfg.Endpoint = st.Endpoint
		cfg.AllowSuffixes = []string{st.Names}
		if cfg.PrivateKey, err = tunnel.LoadKey(keyFile, false); err != nil {
			return cfg, fmt.Errorf("%w; the key this connector joined with is gone, so make a new connector in Hatchyard, run its new command, and remove the old connector", err)
		}
	case strings.TrimSpace(getenv("HATCHYARD_SERVER_KEY")) == "":
		return cfg, fmt.Errorf(connector.NotJoinedWords+" (For a setup by hand, set HATCHYARD_SERVER_KEY, HATCHYARD_ADDR and HATCHYARD_KEY_FILE instead.)", dataDir)
	default:
		if err := manualConnectorConfig(getenv, createKey, &cfg); err != nil {
			return cfg, err
		}
	}
	for _, n := range strings.Split(getenv("HATCHYARD_ALLOW_NAMES"), ",") {
		if n = strings.TrimSpace(n); n != "" {
			cfg.AllowNames = append(cfg.AllowNames, n)
		}
	}
	for _, t := range strings.Split(getenv("HATCHYARD_ALLOW"), ",") {
		if t = strings.TrimSpace(t); t != "" {
			cfg.Allow = append(cfg.Allow, t)
		}
	}
	if cfg.Mode, err = connector.ParseMode(getenv("HATCHYARD_TRANSPORT")); err != nil {
		return cfg, err
	}
	cfg.Version = Version
	return cfg, nil
}

// manualConnectorConfig reads the hand-set variables.
func manualConnectorConfig(getenv func(string) string, createKey bool, cfg *connector.Config) error {
	pub, err := tunnel.ParsePublicKey(strings.TrimSpace(getenv("HATCHYARD_SERVER_KEY")))
	if err != nil {
		return fmt.Errorf("HATCHYARD_SERVER_KEY is not a server key: %w", err)
	}
	cfg.ServerKey = pub
	cfg.Endpoint = strings.TrimSpace(getenv("HATCHYARD_ENDPOINT"))
	keyFile := strings.TrimSpace(getenv("HATCHYARD_KEY_FILE"))
	if keyFile == "" {
		return errors.New("HATCHYARD_KEY_FILE is not set: it is where this connector keeps its own key, on a volume that survives restarts")
	}
	if cfg.PrivateKey, err = tunnel.LoadKey(keyFile, createKey); err != nil {
		return err
	}
	addr := strings.TrimSpace(getenv("HATCHYARD_ADDR"))
	if addr == "" {
		return errors.New("HATCHYARD_ADDR is not set: it is this connector's private address, shown when it joined")
	}
	if cfg.Addr, err = netip.ParseAddr(addr); err != nil {
		return fmt.Errorf("HATCHYARD_ADDR %q is not an address", addr)
	}
	return nil
}

// runConnector runs the connector until it is stopped, joining first when
// it has a code and no saved join (connectorConfig).
func runConnector(args []string, io IO) int {
	fs := newFlagSet("connector", io)
	httpsListen := fs.String("https-listen", ":443", "where office browsers reach private apps")
	httpListen := fs.String("http-listen", ":80", "where plain http is answered with a redirect to https")
	createKey := fs.Bool("create-key", false, "make the key file (HATCHYARD_KEY_FILE) when it doesn't exist")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	ctx, stop := tunnelSignalContext()
	defer stop()
	cfg, err := connectorConfig(ctx, os.Getenv, *createKey, nil)
	if err != nil {
		return fail(io, err)
	}
	cfg.HTTPSListen, cfg.HTTPListen = *httpsListen, *httpListen
	cfg.Logger = slog.New(slog.NewTextHandler(io.Stderr, nil))
	c, err := connector.New(cfg)
	if err != nil {
		return fail(io, err)
	}
	cfg.Logger.Info("connector started", "public_key", cfg.PrivateKey.Public().String(), "office_https", c.HTTPSAddr().String(), "names", strings.Join(append(append([]string{}, cfg.AllowSuffixes...), cfg.AllowNames...), ","), "office_systems", strings.Join(c.AllowedTargets(), ","), "transport", string(cfg.Mode))
	if err := c.Run(ctx); err != nil {
		return fail(io, err)
	}
	return 0
}

// peerFlags collects --peer <public key>=<address>.
type peerFlags map[tunnel.PublicKey]netip.Addr

func (p peerFlags) String() string { return "" }
func (p peerFlags) Set(v string) error {
	// A base64 key ends in "=", so the address follows the last "=".
	i := strings.LastIndex(v, "=")
	if i < 0 {
		return errors.New("--peer must look like <public key>=<address>")
	}
	pub, err := tunnel.ParsePublicKey(v[:i])
	if err != nil {
		return fmt.Errorf("--peer: %w", err)
	}
	addr, err := netip.ParseAddr(v[i+1:])
	if err != nil {
		return fmt.Errorf("--peer: %q is not an address", v[i+1:])
	}
	if err := tunnel.ValidPeerAddr(addr); err != nil {
		return fmt.Errorf("--peer: %w", err)
	}
	p[pub] = addr
	return nil
}

// trustWarning explains, in plain words, why a fallback listener reachable
// from other machines needs a trusted proxy, or is empty when there's
// nothing to say.
func trustWarning(proxies []netip.Prefix, listen net.Addr) string {
	if len(proxies) > 0 {
		return ""
	}
	if ta, ok := listen.(*net.TCPAddr); ok && ta.IP.IsLoopback() {
		return ""
	}
	return "no trusted proxy is set (--trusted-proxy), so every fallback connection counts as coming from the proxy in front " +
		"of this listener, and the per-source limit of " + strconv.Itoa(tunnel.MaxWebSocketConnsPerSource) +
		" connections applies to all offices together. Set it to the pod network, and only when a NetworkPolicy lets nothing but Traefik reach this port."
}

// runTunnel runs the server side: the UDP transport, the fallback's
// WebSocket listener (for Traefik to route to), and the two forwards.
func runTunnel(args []string, io IO) int {
	fs := newFlagSet("tunnel", io)
	keyFile := fs.String("key-file", envOr("HATCHYARD_TUNNEL_KEY_FILE", ""), "file holding the tunnel's private key (or HATCHYARD_TUNNEL_KEY_FILE)")
	createKey := fs.Bool("create-key", false, "make the key file when it doesn't exist")
	udp := fs.String("udp", envOr("HATCHYARD_TUNNEL_UDP", ":"+strconv.Itoa(tunnel.UDPPort)), "UDP listen address (or HATCHYARD_TUNNEL_UDP)")
	upstream := fs.String("upstream", envOr("HATCHYARD_TUNNEL_UPSTREAM", ""), "host:port that receives the HTTPS streams, behind a PROXY v2 header (or HATCHYARD_TUNNEL_UPSTREAM)")
	listen := fs.String("listen", envOr("HATCHYARD_TUNNEL_LISTEN", tunnel.DefaultFallbackListen),
		"where the fallback's WebSocket is served, at "+tunnel.WebSocketPath+", over plain HTTP (or HATCHYARD_TUNNEL_LISTEN). "+
			"Put it behind the HTTPS entrypoint; never expose it directly on a public address")
	trusted := fs.String("trusted-proxy", envOr("HATCHYARD_TUNNEL_TRUSTED_PROXY", ""),
		"comma-separated networks whose X-Forwarded-For names the client, for the per-source cap (or HATCHYARD_TUNNEL_TRUSTED_PROXY). "+
			"Example: the pod network, such as 10.42.0.0/16, only when a NetworkPolicy lets nothing but Traefik reach this port")
	dnsUpstream := fs.String("dns-upstream", envOr("HATCHYARD_TUNNEL_DNS_UPSTREAM", ""),
		"host:port of the resolver that answers names other than the workspace's own, for VPN devices (or HATCHYARD_TUNNEL_DNS_UPSTREAM). "+
			"Empty: the first nameserver in "+tunnel.ResolvConf+", the pod's own resolver. "+
			"Needed where there is no "+tunnel.ResolvConf+", such as on Windows, or the tunnel won't start")
	peers := peerFlags{}
	fs.Var(peers, "peer", "<public key>=<address>: a device allowed in, for testing by hand; repeatable. Devices normally come from the gateway")
	var workspaces workspaceFlags
	fs.Var(&workspaces, "workspace", "name=<namespace>,gateway=<url>,range=<block>: a workspace whose devices are read from its gateway; repeatable")
	readTokenFile := fs.String("read-token-file", envOr("HATCHYARD_TUNNEL_READ_TOKEN_FILE", ""), "file holding the token the gateways' device lists are read with (or HATCHYARD_TUNNEL_READ_TOKEN_FILE); needed with --workspace")
	infoListen := fs.String("info-listen", envOr("HATCHYARD_TUNNEL_INFO_LISTEN", ""), "where the gateways read the tunnel's details and device state, over plain HTTP (or HATCHYARD_TUNNEL_INFO_LISTEN). Empty: not served")
	endpoint := fs.String("endpoint", envOr("HATCHYARD_TUNNEL_ENDPOINT", ""), "the name devices reach this server by, such as connect.example.com (or HATCHYARD_TUNNEL_ENDPOINT)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *keyFile == "" {
		return fail(io, errors.New("tell me where the tunnel's key is: --key-file or HATCHYARD_TUNNEL_KEY_FILE"))
	}
	var readToken string
	if len(workspaces) > 0 {
		if *readTokenFile == "" {
			return fail(io, errors.New("--workspace needs the read token: --read-token-file or HATCHYARD_TUNNEL_READ_TOKEN_FILE"))
		}
		raw, err := os.ReadFile(*readTokenFile)
		if err != nil {
			return fail(io, fmt.Errorf("the read token file %s could not be read: %w", *readTokenFile, err))
		}
		if readToken = strings.TrimSpace(string(raw)); readToken == "" {
			return fail(io, fmt.Errorf("the read token file %s is empty", *readTokenFile))
		}
	}
	if *infoListen != "" && *endpoint == "" {
		return fail(io, errors.New("--info-listen needs --endpoint: the name devices reach this server by"))
	}
	key, err := tunnel.LoadKey(*keyFile, *createKey)
	if err != nil {
		return fail(io, err)
	}
	var proxies []netip.Prefix
	for _, p := range strings.Split(*trusted, ",") {
		if p = strings.TrimSpace(p); p == "" {
			continue
		}
		pfx, err := netip.ParsePrefix(p)
		if err != nil {
			return fail(io, fmt.Errorf("--trusted-proxy %q is not a network such as 10.42.0.0/16", p))
		}
		proxies = append(proxies, pfx)
	}
	log := slog.New(slog.NewTextHandler(io.Stderr, nil))
	srv, err := tunnel.New(tunnel.Config{PrivateKey: key, UDPAddr: *udp, Upstream: *upstream, TrustedProxies: proxies, Logger: log,
		DNSUpstream: *dnsUpstream})
	if err != nil {
		return fail(io, err)
	}
	defer srv.Close()
	for pub, addr := range peers {
		if err := srv.SetPeer(pub, addr); err != nil {
			return fail(io, err)
		}
	}
	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		return fail(io, fmt.Errorf("the tunnel could not listen on %s: %w", *listen, err))
	}
	if w := trustWarning(proxies, ln.Addr()); w != "" {
		log.Warn(w)
	}
	mux := http.NewServeMux()
	mux.Handle(tunnel.WebSocketPath, srv.WebSocketHandler())
	hs := &http.Server{Handler: mux, ReadHeaderTimeout: tunnel.ReadHeaderTimeout, IdleTimeout: tunnel.HTTPIdleTimeout}
	go func() { _ = hs.Serve(ln) }()
	defer hs.Close()

	if *infoListen != "" {
		iln, err := net.Listen("tcp", *infoListen)
		if err != nil {
			return fail(io, fmt.Errorf("the tunnel could not listen on %s: %w", *infoListen, err))
		}
		is := &http.Server{Handler: tunnelInfoMux(srv, workspaces, *endpoint), ReadHeaderTimeout: tunnel.ReadHeaderTimeout, IdleTimeout: tunnel.HTTPIdleTimeout}
		go func() { _ = is.Serve(iln) }()
		defer is.Close()
	}

	udpAddr, _ := srv.UDPAddr()
	log.Info("tunnel started", "public_key", srv.PublicKey().String(), "udp", fmt.Sprint(udpAddr), "fallback", ln.Addr().String()+tunnel.WebSocketPath, "upstream", *upstream, "devices", len(peers), "workspaces", len(workspaces))
	ctx, stop := tunnelSignalContext()
	defer stop()
	peerSync := newTunnelPeers(srv, srv.PublicKey(), log, workspaces)
	for _, w := range workspaces {
		src := &netpeers.HTTPSource{BaseURL: w.gateway, Token: readToken}
		go peerSync.poll(ctx, w.name, src, netpeers.PollEvery)
	}
	<-ctx.Done()
	return 0
}
