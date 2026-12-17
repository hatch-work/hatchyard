package gateway

// The team's private network (design: 2026-12-14 private network
// connector, §3.5, §10, §11): its switch, its connectors in its offices,
// its people's VPN devices and the names of the office systems its apps
// may reach. Everything here applies at once; only an app's allow_mode
// (AllowTunnel) is a change-queue item.
//
//   - GET /api/network: the switch, the devices and the office systems'
//     names, with each device's live state read from the machine's tunnel
//     (never stored). Observers may read it.
//   - PUT /api/network {enabled}: team admins. Off (the default) refuses
//     every device of the team at the tunnel; nothing is revoked.
//   - POST/DELETE /api/network/connectors: team admins. A new connector
//     gets a single-use join code that lasts an hour, kept only as its
//     sha256, and the docker run line that uses it; both are answered once.
//   - POST /api/network/people: a VPN device for the member the call acts
//     for, never a member named in the body. The key is made here, its
//     setup answered once and never kept.
//   - DELETE /api/network/people/{id}: its owner or a team admin.
//     DELETE /api/network/people?member=: a team admin or the console's
//     own call, when a member leaves.
//   - PUT /api/network/office-targets/{connector}/{target}: team admins.
//
// The machine's tunnel reads the devices from PeersPath (network_peers.go)
// and connectors join at JoinPath (network_join.go).

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/time/rate"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
	"github.com/hatch-work/hatchyard/internal/netpeers"
	"github.com/hatch-work/hatchyard/internal/tunnel"
)

// Private network settings, in one place.
const (
	// DefaultTunnelURL is where every gateway reads the machine's tunnel
	// (netpeers.InfoPath, netpeers.StatusPath): its Service in
	// kube-system, on the cluster network only.
	DefaultTunnelURL = "http://hatchyard-tunnel.kube-system.svc:8081"
	// ConnectorImage is the connector's image (design §3.3).
	ConnectorImage = "ghcr.io/hatch-work/hatchyard-connector"
	// JoinPath is where a connector joins with its code; Traefik routes
	// https://connect.<slug>.<domain>/join here.
	JoinPath = "/join"
	// JoinCodeTTL is how long a join code works.
	JoinCodeTTL = time.Hour
	// MaxVPNPerMember is the most VPN devices one member may have, so no
	// one fills the team's block.
	MaxVPNPerMember = 10
	// MaxDeviceName is the longest name of a device or an office system,
	// in characters.
	MaxDeviceName = 60
	// networkPruneEvery is how often the VPN devices of members no longer
	// on the team are revoked; networkRetryEvery how soon the member list
	// is read again while it has not been read since start.
	networkPruneEvery = 10 * time.Minute
	networkRetryEvery = time.Minute
	// peopleReadyFor is how long a member list read stays good enough to
	// accept people's devices: after that none is accepted until it is
	// read again. The tunnel holds to the same window.
	peopleReadyFor = netpeers.PeopleFreshFor
	// tunnelReadTimeout bounds one read of the tunnel.
	tunnelReadTimeout = 5 * time.Second
	// joinCodeKeep is how long a used or expired join code's row is kept.
	joinCodeKeep = 24 * time.Hour
	// unjoinedConnectorKeep is how long a connector that never joined
	// stays listed after its join code ends; then it is removed.
	unjoinedConnectorKeep = 7 * 24 * time.Hour
)

// Transports of a connected device, as the console shows them.
const (
	NetworkTransportFast     = "fast"
	NetworkTransportFallback = "fallback"
)

// NetworkTunnel is the machine's tunnel as the gateway reads it
// (netpeers.TunnelClient).
type NetworkTunnel interface {
	Info(ctx context.Context, ws string) (netpeers.Info, error)
	Status(ctx context.Context, ws string) ([]netpeers.Status, error)
}

// networkTunnel is the tunnel and this gateway's workspace key in it.
type networkTunnel struct {
	t  NetworkTunnel
	ws string
}

// networkState is the private network's state in memory.
type networkState struct {
	tunnel atomic.Pointer[networkTunnel]
	// hashFile is the tunnel read token's hash file; "" means
	// netpeers.TokenHashFile (tests set their own).
	hashFile string
	// members reads the team's members fresh, with when it was read; nil
	// means networkMembers (tests set their own).
	members func(ctx context.Context) ([]DoorMember, time.Time, error)

	mu sync.Mutex
	// membersAt is when the member list was last read: zero until it has
	// been since start.
	membersAt time.Time

	joinMu  sync.Mutex
	joinLim map[string]*rate.Limiter
	// joinSeen is when each source's refused join was last audited.
	joinSeen map[string]time.Time

	// block is the workspace's block as the tunnel last said
	// (network_entry.go).
	block rangeCache

	// routes is what NetworkRoutesTick keeps (network_routes.go).
	routes networkRoutes
}

// SetNetworkTunnel gives the gateway the machine's tunnel and its own
// workspace key there (its namespace). Without it the network can be read
// and switched, but no device can be added or joined.
func (g *Gateway) SetNetworkTunnel(t NetworkTunnel, workspace string) {
	g.net.block.Store(nil)
	if t == nil || workspace == "" {
		g.net.tunnel.Store(nil)
		return
	}
	g.net.tunnel.Store(&networkTunnel{t: t, ws: workspace})
}

// NetworkWorkspace reads the gateway's own namespace from its service
// account (dir is the token's directory), as the workspace key the tunnel
// knows it by; "" when there is none.
func NetworkWorkspace(tokenFile string) string {
	if strings.TrimSpace(tokenFile) == "" {
		return ""
	}
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(tokenFile), "namespace"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

func (g *Gateway) networkLog() *slog.Logger { return slog.Default().With("kind", "network") }

// --- the API's shapes (the console's client.Network and friends) ---

// NetworkView is GET /api/network. It carries no keys.
type NetworkView struct {
	Enabled             bool                  `json:"enabled"`
	Connectors          []NetworkDevice       `json:"connectors"`
	People              []NetworkDevice       `json:"people"`
	OfficeTargets       []NetworkOfficeTarget `json:"office_targets"`
	RangeOverlapWarning string                `json:"range_overlap_warning,omitempty"`
	// TunnelReady is whether the machine's tunnel answered just now. False
	// on a server not yet set up for the network (hatchyard upgrade
	// --private-network), or whose tunnel is down.
	TunnelReady bool `json:"tunnel_ready"`
}

// NetworkDevice is one connector or VPN device.
type NetworkDevice struct {
	ID         string    `json:"id"`
	Name       string    `json:"name"`
	Kind       string    `json:"kind"`
	Member     string    `json:"member,omitempty"`
	Connected  bool      `json:"connected"`
	Transport  string    `json:"transport,omitempty"`
	LastSeen   time.Time `json:"last_seen,omitzero"`
	Version    string    `json:"version,omitempty"`
	CreatedAt  time.Time `json:"created_at,omitzero"`
	LANAddress string    `json:"lan_address,omitempty"`
}

// NetworkOfficeTarget is a named office system: Connector is the
// connector's id, Target its host:port.
type NetworkOfficeTarget struct {
	Connector string `json:"connector"`
	Target    string `json:"target"`
	Name      string `json:"name"`
}

// ConnectorJoin is a new connector's join, answered once.
type ConnectorJoin struct {
	ID        string    `json:"id"`
	JoinCode  string    `json:"join_code"`
	ExpiresAt time.Time `json:"expires_at"`
	DockerRun string    `json:"docker_run"`
}

// String never shows the code.
func (j ConnectorJoin) String() string { return "connector " + j.ID + " (join code hidden)" }

// LogValue is String for slog.
func (j ConnectorJoin) LogValue() slog.Value { return slog.StringValue(j.String()) }

// VPNSetup is a person's new VPN device with its setup file, answered once.
type VPNSetup struct {
	ID     string `json:"id"`
	Config string `json:"config"`
}

// String never shows the setup file.
func (v VPNSetup) String() string { return "VPN device " + v.ID + " (setup hidden)" }

// LogValue is String for slog.
func (v VPNSetup) LogValue() slog.Value { return slog.StringValue(v.String()) }

// --- routes ---

func (g *Gateway) registerNetworkRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/network", g.apiNetwork)
	mux.HandleFunc("PUT /api/network", g.withActing(g.apiSetNetwork, nil))
	mux.HandleFunc("POST /api/network/connectors", g.withActing(g.apiAddConnector, nil))
	mux.HandleFunc("DELETE /api/network/connectors/{id}", g.withActing(g.apiRemoveConnector, nil))
	mux.HandleFunc("POST /api/network/people", g.withActing(g.apiAddVPN, nil))
	mux.HandleFunc("DELETE /api/network/people/{id}", g.withActing(g.apiRemoveVPN, nil))
	mux.HandleFunc("DELETE /api/network/people", g.withActing(g.apiRemoveMemberVPNs, nil))
	mux.HandleFunc("PUT /api/network/office-targets/{connector}/{target}", g.withActing(g.apiNameOfficeTarget, nil))
}

// networkCaller is who makes a call, under the change policy.
func (g *Gateway) networkCaller(ctx context.Context) (model.ChangeActor, model.ChangePolicy, error) {
	pol, err := g.ChangePolicy()
	if err != nil {
		return model.ChangeActor{}, pol, err
	}
	a, _ := g.changeCaller(ctx, "", pol)
	return a, pol, nil
}

// networkAdmin refuses a caller who is not a team admin.
func (g *Gateway) networkAdmin(ctx context.Context, what string) (model.ChangeActor, error) {
	a, pol, err := g.networkCaller(ctx)
	if err != nil {
		return a, err
	}
	if !isAdmin(a, pol) {
		return a, refuse(http.StatusForbidden, "only a team admin can %s", what)
	}
	return a, nil
}

// networkKeyName is the key a call came with, for the audit row.
func networkKeyName(ctx context.Context) string {
	k, _ := keyFrom(ctx)
	return k.Name
}

// auditNetwork records a change to the network: names and ids only, never
// a code, a key or a setup file.
func (g *Gateway) auditNetwork(ctx context.Context, tool string, fields map[string]any, err error) {
	b, _ := json.Marshal(fields)
	status, text := StatusOK, ""
	if err != nil {
		status, text = StatusRefused, "refused"
		var qe *queueError
		if errors.As(err, &qe) {
			text = qe.msg
		}
	}
	g.audit(ctx, networkKeyName(ctx), tool, string(b), status, text)
}

func (g *Gateway) apiNetwork(w http.ResponseWriter, r *http.Request) {
	v, err := g.Network(r.Context())
	if err != nil {
		writeQueueError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// Network is the team's private network now. Live state comes from the
// tunnel; when it can't be read every device shows as not connected.
func (g *Gateway) Network(ctx context.Context) (NetworkView, error) {
	on, _, err := g.store.NetworkSettings()
	if err != nil {
		return NetworkView{}, asServerError("the private network could not be read", err)
	}
	peers, err := g.store.TunnelPeers()
	if err != nil {
		return NetworkView{}, asServerError("the private network's devices could not be read", err)
	}
	names, err := g.store.OfficeTargetNames()
	if err != nil {
		return NetworkView{}, asServerError("the office systems could not be read", err)
	}
	live, ready := g.tunnelStatus(ctx)
	v := NetworkView{Enabled: on, TunnelReady: ready, Connectors: []NetworkDevice{}, People: []NetworkDevice{}, OfficeTargets: []NetworkOfficeTarget{}}
	for _, p := range peers {
		d := NetworkDevice{ID: p.ID, Name: p.Name, Kind: p.Kind, Version: p.Version, CreatedAt: p.CreatedAt}
		if st, ok := live[p.Address]; ok && p.Address != "" && st.Kind == p.Kind {
			d.Connected = st.Connected
			if st.Connected {
				d.Transport = transportWord(st.Transport)
			}
			if st.LastSeen != nil {
				d.LastSeen = st.LastSeen.UTC()
			}
		}
		switch p.Kind {
		case store.PeerConnector:
			d.LANAddress = p.LANAddress
			v.Connectors = append(v.Connectors, d)
		case store.PeerPerson:
			d.Member = p.Member
			v.People = append(v.People, d)
		}
	}
	for _, t := range names {
		v.OfficeTargets = append(v.OfficeTargets, NetworkOfficeTarget(t))
	}
	return v, nil
}

// transportWord is the tunnel's transport in the console's words.
func transportWord(t string) string {
	switch t {
	case tunnel.TransportWordsFast:
		return NetworkTransportFast
	case tunnel.TransportWordsFallback:
		return NetworkTransportFallback
	}
	return ""
}

// tunnelStatus is the live state of the workspace's devices, by address,
// and whether the tunnel answered; empty and false when it can't be read.
func (g *Gateway) tunnelStatus(ctx context.Context) (map[string]netpeers.Status, bool) {
	out := map[string]netpeers.Status{}
	t := g.net.tunnel.Load()
	if t == nil {
		return out, false
	}
	cctx, cancel := context.WithTimeout(ctx, tunnelReadTimeout)
	defer cancel()
	list, err := t.t.Status(cctx, t.ws)
	if err != nil {
		g.networkLog().WarnContext(ctx, "network: the tunnel's device state could not be read; devices show as not connected", "err", err.Error())
		return out, false
	}
	for _, s := range list {
		if s.Workspace == t.ws {
			out[s.Address] = s
		}
	}
	return out, true
}

func (g *Gateway) apiSetNetwork(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Enabled *bool `json:"enabled"`
	}
	if !decodeStrict(w, r, &in, `{"enabled": true|false}`) {
		return
	}
	if in.Enabled == nil {
		writeError(w, http.StatusBadRequest, "send enabled: true to turn the private network on, or false to turn it off")
		return
	}
	if err := g.SetNetwork(r.Context(), *in.Enabled); err != nil {
		writeQueueError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// SetNetwork turns the team's private network on or off (team admins).
func (g *Gateway) SetNetwork(ctx context.Context, on bool) error {
	_, err := g.networkAdmin(ctx, "turn the private network on or off")
	if err == nil {
		if serr := g.store.SetNetworkEnabled(on); serr != nil {
			err = asServerError("the private network could not be switched", serr)
		}
	}
	g.auditNetwork(ctx, "network.switch", map[string]any{"enabled": on}, err)
	return err
}

// deviceName checks a device's or an office system's name.
func deviceName(s string, empty bool) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		if empty {
			return "", nil
		}
		return "", refuse(http.StatusBadRequest, "give it a name, such as Front office or Ana's laptop")
	}
	if utf8.RuneCountInString(s) > MaxDeviceName {
		return "", refuse(http.StatusBadRequest, "a name is at most %d characters", MaxDeviceName)
	}
	for _, r := range s {
		if !unicode.IsPrint(r) {
			return "", refuse(http.StatusBadRequest, "the name holds a character that cannot be shown")
		}
	}
	return s, nil
}

// newDeviceID is a new device's id: 24 hex digits.
func newDeviceID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// endpointRe is a host name the tunnel may give as its endpoint: never
// an IP address, nothing a shell or a config line would read as more.
var endpointRe = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z][a-z0-9-]{0,61}[a-z0-9]$`)

// tunnelInfo reads what the tunnel says about this workspace, checked.
func (g *Gateway) tunnelInfo(ctx context.Context) (netpeers.Info, tunnel.PublicKey, error) {
	const notReady = "the private network isn't ready on this server yet; try again in a few minutes"
	t := g.net.tunnel.Load()
	if t == nil {
		return netpeers.Info{}, tunnel.PublicKey{}, refuse(http.StatusServiceUnavailable, "%s", notReady)
	}
	cctx, cancel := context.WithTimeout(ctx, tunnelReadTimeout)
	defer cancel()
	in, err := t.t.Info(cctx, t.ws)
	if err != nil {
		g.networkLog().WarnContext(ctx, "network: the tunnel could not be read", "err", err.Error())
		return in, tunnel.PublicKey{}, refuse(http.StatusServiceUnavailable, "%s", notReady)
	}
	key, kerr := tunnel.ParsePublicKey(in.PublicKey)
	in.Endpoint = strings.ToLower(strings.TrimSpace(in.Endpoint))
	_, ipErr := netip.ParseAddr(in.Endpoint)
	if kerr != nil || key == (tunnel.PublicKey{}) || !endpointRe.MatchString(in.Endpoint) || ipErr == nil ||
		!in.Range.IsValid() || in.Range.Bits() != tunnel.WorkspaceBits || !tunnel.Range.Contains(in.Range.Addr()) {
		g.networkLog().ErrorContext(ctx, "network: the tunnel's details for this workspace are not usable", "endpoint", in.Endpoint, "range", in.Range.String())
		return in, tunnel.PublicKey{}, refuse(http.StatusServiceUnavailable, "%s", notReady)
	}
	in.Range = in.Range.Masked()
	return in, key, nil
}

// pickAddr chooses the lowest free device address of block.
func pickAddr(block netip.Prefix) func(used []string) (string, error) {
	return func(used []string) (string, error) {
		var taken []netip.Addr
		for _, u := range used {
			if a, err := netip.ParseAddr(u); err == nil {
				taken = append(taken, a)
			}
		}
		a, err := tunnel.NextDeviceAddr(block, taken)
		if err != nil {
			return "", refuse(http.StatusConflict, "the private network has no room for another device: it holds %d; remove one first", tunnel.MaxDevicesPerWorkspace)
		}
		return a.String(), nil
	}
}

// ConnectorDockerRun is the line that starts a connector with its join
// code, on a Linux machine of the office (design §10 "Names and joining").
// The image is pinned to version, the gateway's own release, so an
// office runs the connector built with this gateway; a local build (not
// vX.Y.Z) names the image without a tag.
func ConnectorDockerRun(endpoint, code, version string) string {
	image := ConnectorImage
	if releaseTag.MatchString(version) {
		image += ":" + version
	}
	return "docker run -d --name hatchyard-connector --restart unless-stopped --network host" +
		" -v hatchyard-connector:/data" +
		" -e HATCHYARD_ENDPOINT=" + endpoint +
		" -e HATCHYARD_JOIN=" + code +
		" " + image
}

// releaseTag is a release's version, such as v0.3.40.
var releaseTag = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+$`)

// joinCodeHash is the sha256 of a join code, in hex: all that is kept.
func joinCodeHash(code string) string {
	sum := sha256.Sum256([]byte(code))
	return hex.EncodeToString(sum[:])
}

func (g *Gateway) apiAddConnector(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name string `json:"name"`
	}
	if !decodeStrict(w, r, &in, `{"name": "..."}`) {
		return
	}
	j, err := g.AddConnector(r.Context(), in.Name)
	if err != nil {
		writeQueueError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, j)
}

// AddConnector adds a connector named name (team admins) and returns its
// join: the code is answered here once and kept only as its hash.
func (g *Gateway) AddConnector(ctx context.Context, name string) (ConnectorJoin, error) {
	fields := map[string]any{"name": strings.TrimSpace(name)}
	j, err := g.addConnector(ctx, name)
	if err == nil {
		fields["connector"] = j.ID
	}
	g.auditNetwork(ctx, "network.connector.add", fields, err)
	return j, err
}

func (g *Gateway) addConnector(ctx context.Context, name string) (ConnectorJoin, error) {
	if _, err := g.networkAdmin(ctx, "add a connector"); err != nil {
		return ConnectorJoin{}, err
	}
	name, err := deviceName(name, false)
	if err != nil {
		return ConnectorJoin{}, err
	}
	info, _, err := g.tunnelInfo(ctx)
	if err != nil {
		return ConnectorJoin{}, err
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return ConnectorJoin{}, errors.New("a join code could not be made")
	}
	code := base64.RawURLEncoding.EncodeToString(raw)
	now := g.now().UTC()
	j := ConnectorJoin{ID: newDeviceID(), JoinCode: code, ExpiresAt: now.Add(JoinCodeTTL).Truncate(time.Second),
		DockerRun: ConnectorDockerRun(info.Endpoint, code, g.opts.Version)}
	if err := g.store.AddConnector(j.ID, name, now, joinCodeHash(code), j.ExpiresAt); err != nil {
		return ConnectorJoin{}, asServerError("the connector could not be saved", err)
	}
	return j, nil
}

func (g *Gateway) apiRemoveConnector(w http.ResponseWriter, r *http.Request) {
	if err := g.RemoveConnector(r.Context(), r.PathValue("id")); err != nil {
		writeQueueError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// RemoveConnector revokes connector id (team admins) and drops its office
// systems' names.
func (g *Gateway) RemoveConnector(ctx context.Context, id string) error {
	err := g.removeConnector(ctx, id)
	g.auditNetwork(ctx, "network.connector.remove", map[string]any{"connector": id}, err)
	return err
}

func (g *Gateway) removeConnector(ctx context.Context, id string) error {
	if _, err := g.networkAdmin(ctx, "remove a connector"); err != nil {
		return err
	}
	_, err := g.store.RevokeTunnelPeer(id, store.PeerConnector, g.now())
	if errors.Is(err, store.ErrNotFound) {
		return refuse(http.StatusNotFound, "there is no such connector")
	}
	if err != nil {
		return asServerError("the connector could not be removed", err)
	}
	return nil
}

func (g *Gateway) apiAddVPN(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
	if err != nil {
		writeError(w, http.StatusBadRequest, "the request body could not be read")
		return
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		writeError(w, http.StatusBadRequest, `the body takes {"name": "..."}`)
		return
	}
	if _, ok := fields["member"]; ok {
		writeError(w, http.StatusBadRequest, "a VPN device is always made for the member the call is made for (acting), never for a member named in the body")
		return
	}
	var name string
	for k, v := range fields {
		if k != "name" || json.Unmarshal(v, &name) != nil {
			writeError(w, http.StatusBadRequest, `the body takes {"name": "..."}`)
			return
		}
	}
	setup, err := g.AddVPN(r.Context(), name)
	if err != nil {
		writeQueueError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, setup)
}

// AddVPN makes a VPN device named name for the member ctx acts for. Its
// private key is made here, answered in the setup once and never kept.
func (g *Gateway) AddVPN(ctx context.Context, name string) (VPNSetup, error) {
	setup, member, err := g.addVPN(ctx, name)
	fields := map[string]any{"name": strings.TrimSpace(name), "member": member}
	if err == nil {
		fields["device"] = setup.ID
	}
	g.auditNetwork(ctx, "network.vpn.add", fields, err)
	return setup, err
}

func (g *Gateway) addVPN(ctx context.Context, name string) (VPNSetup, string, error) {
	a, pol, err := g.networkCaller(ctx)
	if err != nil {
		return VPNSetup{}, "", err
	}
	if a.Operator || a.Member == "" || !memberSubRe.MatchString(a.Member) {
		return VPNSetup{}, "", refuse(http.StatusBadRequest, "a VPN device is made for a member: make the call for the member who will use it (acting), not as the server's operator")
	}
	if pol.Version >= 1 {
		if _, ok := pol.Member(a.Member); !ok {
			return VPNSetup{}, a.Member, refuse(http.StatusForbidden, "only the team's members can have a VPN device, and this member is not on the team's list")
		}
	}
	name, err = deviceName(name, false)
	if err != nil {
		return VPNSetup{}, a.Member, err
	}
	if n, err := g.store.CountMemberPeers(a.Member); err != nil {
		return VPNSetup{}, a.Member, asServerError("the member's VPN devices could not be read", err)
	} else if n >= MaxVPNPerMember {
		return VPNSetup{}, a.Member, refuse(http.StatusConflict, "a member can have at most %d VPN devices; revoke one you no longer use first", MaxVPNPerMember)
	}
	info, serverKey, err := g.tunnelInfo(ctx)
	if err != nil {
		return VPNSetup{}, a.Member, err
	}
	var config string
	pick := pickAddr(info.Range)
	p, err := g.store.AddPersonPeer(store.TunnelPeer{ID: newDeviceID(), Member: a.Member, Name: name, CreatedAt: g.now().UTC()},
		func(used []string) (string, string, error) {
			addr, err := pick(used)
			if err != nil {
				return "", "", err
			}
			text, pub, err := tunnel.PersonConfig(serverKey, netip.MustParseAddr(addr), info.Endpoint)
			if err != nil {
				return "", "", fmt.Errorf("the VPN setup could not be made: %w", err)
			}
			if pub == serverKey {
				return "", "", refuse(http.StatusConflict, "%s", serverKeyText)
			}
			config = text
			return addr, pub.String(), nil
		})
	if err != nil {
		var qe *queueError
		if errors.As(err, &qe) {
			return VPNSetup{}, a.Member, err
		}
		return VPNSetup{}, a.Member, asServerError("the VPN device could not be saved", err)
	}
	return VPNSetup{ID: p.ID, Config: config}, a.Member, nil
}

func (g *Gateway) apiRemoveVPN(w http.ResponseWriter, r *http.Request) {
	if err := g.RemoveVPN(r.Context(), r.PathValue("id")); err != nil {
		writeQueueError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// RemoveVPN revokes VPN device id: its owner's own, or any for a team
// admin.
func (g *Gateway) RemoveVPN(ctx context.Context, id string) error {
	err := g.removeVPN(ctx, id)
	g.auditNetwork(ctx, "network.vpn.revoke", map[string]any{"device": id}, err)
	return err
}

func (g *Gateway) removeVPN(ctx context.Context, id string) error {
	a, pol, err := g.networkCaller(ctx)
	if err != nil {
		return err
	}
	p, err := g.store.TunnelPeer(id)
	if errors.Is(err, store.ErrNotFound) || (err == nil && p.Kind != store.PeerPerson) {
		return refuse(http.StatusNotFound, "there is no such VPN device")
	}
	if err != nil {
		return asServerError("the VPN device could not be read", err)
	}
	if !isAdmin(a, pol) && (a.Member == "" || a.Member != p.Member) {
		return refuse(http.StatusForbidden, "only the person whose VPN device it is, or a team admin, can revoke it")
	}
	_, err = g.store.RevokeTunnelPeer(id, store.PeerPerson, g.now())
	if errors.Is(err, store.ErrNotFound) {
		return refuse(http.StatusNotFound, "there is no such VPN device")
	}
	if err != nil {
		return asServerError("the VPN device could not be revoked", err)
	}
	return nil
}

func (g *Gateway) apiRemoveMemberVPNs(w http.ResponseWriter, r *http.Request) {
	member := r.URL.Query().Get("member")
	if member == "" {
		writeError(w, http.StatusBadRequest, "say whose VPN devices to revoke: ?member=<account id>")
		return
	}
	if err := g.RemoveMemberVPNs(r.Context(), member); err != nil {
		writeQueueError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// RemoveMemberVPNs revokes every VPN device of member: a team admin's or
// the console's own call when a member leaves.
func (g *Gateway) RemoveMemberVPNs(ctx context.Context, member string) error {
	n, err := g.removeMemberVPNs(ctx, member)
	g.auditNetwork(ctx, "network.vpn.revoke_member", map[string]any{"member": member, "devices": n}, err)
	return err
}

func (g *Gateway) removeMemberVPNs(ctx context.Context, member string) (int, error) {
	if _, err := g.networkAdmin(ctx, "revoke another member's VPN devices"); err != nil {
		return 0, err
	}
	if !memberSubRe.MatchString(member) {
		return 0, refuse(http.StatusBadRequest, "member is the person's account id, a number")
	}
	list, err := g.store.RevokeMemberPeers(member, g.now())
	if err != nil {
		return 0, asServerError("the member's VPN devices could not be revoked", err)
	}
	return len(list), nil
}

func (g *Gateway) apiNameOfficeTarget(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name string `json:"name"`
	}
	if !decodeStrict(w, r, &in, `{"name": "..."}`) {
		return
	}
	if err := g.NameOfficeTarget(r.Context(), r.PathValue("connector"), r.PathValue("target"), in.Name); err != nil {
		writeQueueError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// NameOfficeTarget names office system target (host:port) of connector
// (team admins); an empty name removes it.
func (g *Gateway) NameOfficeTarget(ctx context.Context, connector, target, name string) error {
	err := g.nameOfficeTarget(ctx, connector, target, name)
	g.auditNetwork(ctx, "network.office_target.name", map[string]any{"connector": connector, "target": target, "name": strings.TrimSpace(name)}, err)
	return err
}

func (g *Gateway) nameOfficeTarget(ctx context.Context, connector, target, name string) error {
	if _, err := g.networkAdmin(ctx, "name an office system"); err != nil {
		return err
	}
	t, err := tunnel.NormalTarget(target)
	if err != nil {
		return refuse(http.StatusBadRequest, "an office system is host:port, such as 10.0.0.5:1433 or erp.lan:8080")
	}
	name, err = deviceName(name, true)
	if err != nil {
		return err
	}
	err = g.store.SetOfficeTargetName(connector, t, name)
	if errors.Is(err, store.ErrNotFound) {
		return refuse(http.StatusNotFound, "there is no such connector")
	}
	if err != nil {
		return asServerError("the office system's name could not be saved", err)
	}
	return nil
}
