// Package netpeers is the seam between a workspace's gateway and the
// machine's tunnel (design: 2026-12-14 private network connector, §10
// "Shared servers"). It imports neither side.
//
//   - Each gateway serves its workspace's devices at PeersPath; the tunnel
//     reads them with HTTPSource, a bearer token whose sha256 (lowercase
//     hex) the gateway reads from TokenHashFile.
//   - The tunnel serves its own key, a workspace's address block and the
//     endpoint at InfoPath, and its devices' live state at StatusPath; the
//     gateway reads both with TunnelClient.
//
// Nothing here carries a private key or a join code.
//
// The tunnel's side of the contract:
//   - It keys each snapshot by the gateway it read it from (the namespace
//     in that gateway's address), and refuses a snapshot whose Workspace
//     differs from it, "" included.
//   - A public key in more than one workspace's snapshot is refused for all
//     of them, and logged; never last-wins. The tunnel's own key is never
//     a device's.
//   - It notices changes by the ETag (or the body), never by Rev alone:
//     PeopleReady and PrivateNames change without a write.
package netpeers

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// Paths and the token hash file.
const (
	// PeersPath is served by each gateway and read by the tunnel.
	PeersPath = "/internal/network/peers"
	// InfoPath is served by the tunnel and read by gateways.
	InfoPath = "/internal/network/info"
	// StatusPath is served by the tunnel and read by gateways.
	StatusPath = "/internal/network/status"
	// TokenHashFile holds the lowercase hex sha256 of the tunnel's read
	// token, on each gateway.
	TokenHashFile = "/etc/hatchyard/tunnel-read/hash"
)

// PollEvery is how often the machine's tunnel reads each gateway's devices.
// A device added at the gateway (a connector that just joined) is unknown
// to the tunnel until its next read, so a just-joined connector waits this
// much longer for its first handshake.
const PollEvery = 10 * time.Second

// PeopleFreshFor is how long a member list read stays good enough to
// accept people's VPN devices. The gateway reports PeopleReady false once
// its last read of the team's members is older; the tunnel drops a
// workspace's people itself once it has had no good read of that
// workspace's gateway for as long, so a gateway that stays unreadable
// cannot keep people in. Connectors are unaffected.
const PeopleFreshFor = 7 * 24 * time.Hour

// The entry a request came in by. Traefik's tunnel entrypoint sets
// EntryHeader to EntryTunnel on every request it passes on; every other
// entrypoint (websecure) deletes the header, so a visitor can't set it.
// The gateway lets a tunnel-only app's waker and door answer only requests
// that carry it and come from the workspace's own block.
const (
	EntryHeader = "X-Hatchyard-Entry"
	EntryTunnel = TunnelEntryPoint
)

// TunnelEntryPoint is Traefik's entry point for streams from the tunnel
// (internal/cluster sets it up). An app reached only through the private
// network is routed on it alone (internal/engine/generate).
const TunnelEntryPoint = "tunnel"

// tunnelAllowListPrefix starts the name of a workspace's tunnel allow
// list Middleware.
const tunnelAllowListPrefix = "tunnel-only-"

// TunnelAllowListName is the name of a workspace's tunnel allow list
// Middleware: "tunnel-only-<workspace>", or a shortened name with a hash
// when that would pass the 63 characters a name may have. The cluster
// makes one in the workspace's namespace; the engine makes a copy in each
// tunnel-only app's namespace under the same name.
func TunnelAllowListName(workspace string) string {
	name := tunnelAllowListPrefix + workspace
	if len(name) <= 63 {
		return name
	}
	sum := sha256.Sum256([]byte(workspace))
	return name[:54] + "-" + hex.EncodeToString(sum[:4])
}

// MaxBody is the most any answer here may be. A workspace has at most 254
// devices, so this is far above any real answer.
const MaxBody = 4 << 20

// Device kinds, as the gateway stores them.
const (
	KindConnector = "connector"
	KindPerson    = "person"
)

// Snapshot is one workspace's devices as its gateway knows them.
type Snapshot struct {
	// Workspace is the workspace's key, its namespace.
	Workspace string `json:"workspace"`
	// Enabled is false while the team's private network is off: the
	// devices are still listed, and the tunnel accepts none of them.
	Enabled bool `json:"enabled"`
	// PeopleReady is false until the gateway has a fresh member list: the
	// tunnel then accepts no person device. Connectors are unaffected.
	PeopleReady bool `json:"people_ready"`
	// Devices are the workspace's devices that are not revoked.
	Devices       []Device       `json:"devices"`
	OfficeTargets []OfficeTarget `json:"office_targets"`
	// PrivateNames are the host names of the workspace's apps reached
	// only through the private network.
	PrivateNames []string `json:"private_names"`
	// Rev changes on every write to the workspace's network.
	Rev int64 `json:"rev"`
}

// Device is one connector or VPN device: public key and address only.
type Device struct {
	// PublicKey is the device's key in base64.
	PublicKey string     `json:"public_key"`
	Addr      netip.Addr `json:"addr"`
	// Kind is KindConnector or KindPerson.
	Kind    string `json:"kind"`
	Name    string `json:"name"`
	Version string `json:"version"`
}

// OfficeTarget is an office system named by the team.
type OfficeTarget struct {
	// Connector is the connector's public key in base64.
	Connector string `json:"connector"`
	// Target is the system's host:port.
	Target string `json:"target"`
	Name   string `json:"name"`
}

// Source gives the tunnel a workspace's devices.
type Source interface {
	Snapshot(ctx context.Context) (Snapshot, error)
}

// Info is what the tunnel says about one workspace.
type Info struct {
	// PublicKey is the tunnel's own key in base64.
	PublicKey string `json:"public_key"`
	// Range is the workspace's address block.
	Range netip.Prefix `json:"range"`
	// Endpoint is the name devices connect to (connect.<slug>.<domain>),
	// never an IP address.
	Endpoint string `json:"endpoint"`
}

// Status is one device's live state, as the tunnel's DeviceStatus gives it.
type Status struct {
	Name      string     `json:"name"`
	Address   string     `json:"address"`
	Workspace string     `json:"workspace"`
	Kind      string     `json:"kind"`
	Connected bool       `json:"connected"`
	Transport string     `json:"transport,omitempty"`
	LastSeen  *time.Time `json:"last_seen,omitempty"`
	RxBytes   uint64     `json:"rx_bytes"`
	TxBytes   uint64     `json:"tx_bytes"`
	Version   string     `json:"version,omitempty"`
}

// writeWords answers with plain words rather than JSON data.
func writeWords(w http.ResponseWriter, code int, words string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_, _ = io.WriteString(w, words+"\n")
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(v)
}

// wsHandler is InfoHandler and StatusHandler's shared check: GET only, a
// non-empty ws, and allowed says yes for the caller. A nil allowed refuses
// everyone.
func wsHandler(allowed func(remote netip.AddrPort, ws string) bool, answer func(w http.ResponseWriter, ws string)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			writeWords(w, http.StatusMethodNotAllowed, "only GET is answered here")
			return
		}
		ws := r.URL.Query().Get("ws")
		remote, err := netip.ParseAddrPort(r.RemoteAddr)
		if ws == "" || err != nil || allowed == nil || !allowed(netip.AddrPortFrom(remote.Addr().Unmap(), remote.Port()), ws) {
			writeWords(w, http.StatusForbidden, "this caller may not read that workspace's private network")
			return
		}
		answer(w, ws)
	})
}

// InfoHandler serves InfoPath: info for the workspace named by the ws
// query, to callers allowed says may read it.
func InfoHandler(info func(ws string) (Info, error), allowed func(remote netip.AddrPort, ws string) bool) http.Handler {
	return wsHandler(allowed, func(w http.ResponseWriter, ws string) {
		in, err := info(ws)
		if err != nil {
			writeWords(w, http.StatusServiceUnavailable, "the private network's details could not be read")
			return
		}
		writeJSON(w, in)
	})
}

// StatusHandler serves StatusPath: the live state of the ws query's
// workspace's devices, to callers allowed says may read it.
func StatusHandler(status func(ws string) ([]Status, error), allowed func(remote netip.AddrPort, ws string) bool) http.Handler {
	return wsHandler(allowed, func(w http.ResponseWriter, ws string) {
		st, err := status(ws)
		if err != nil {
			writeWords(w, http.StatusServiceUnavailable, "the private network's device state could not be read")
			return
		}
		if st == nil {
			st = []Status{}
		}
		writeJSON(w, st)
	})
}

// TokenAllowed reports whether the request's bearer token hashes (sha256,
// lowercase hex) to the hash kept in hashFile. The file is read on every
// call, so a new token applies at once. A missing or empty file, or a
// request with no token, is always refused.
func TokenAllowed(hashFile string, r *http.Request) bool {
	raw, err := os.ReadFile(hashFile)
	if err != nil {
		return false
	}
	want := strings.ToLower(strings.TrimSpace(string(raw)))
	if len(want) != sha256.Size*2 {
		return false
	}
	auth := r.Header.Get("Authorization")
	tok, ok := strings.CutPrefix(auth, "Bearer ")
	tok = strings.TrimSpace(tok)
	if !ok || tok == "" {
		return false
	}
	sum := sha256.Sum256([]byte(tok))
	return subtle.ConstantTimeCompare([]byte(want), []byte(hex.EncodeToString(sum[:]))) == 1
}

// PeersHandler serves PeersPath on a gateway: snapshot's answer, to the
// holder of the token whose hash is in hashFile (TokenAllowed). The answer
// carries an ETag over its body; an If-None-Match naming it gets 304.
func PeersHandler(snapshot func(ctx context.Context) (Snapshot, error), hashFile string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			writeWords(w, http.StatusMethodNotAllowed, "only GET is answered here")
			return
		}
		if !TokenAllowed(hashFile, r) {
			writeWords(w, http.StatusForbidden, "this caller may not read the private network's devices")
			return
		}
		s, err := snapshot(r.Context())
		if err != nil {
			writeWords(w, http.StatusServiceUnavailable, "the private network's devices could not be read")
			return
		}
		body, err := json.Marshal(normal(s))
		if err != nil {
			writeWords(w, http.StatusInternalServerError, "the private network's devices could not be written")
			return
		}
		sum := sha256.Sum256(body)
		etag := `"` + hex.EncodeToString(sum[:16]) + `"`
		w.Header().Set("ETag", etag)
		w.Header().Set("Cache-Control", "no-cache")
		if etagMatches(r.Header.Get("If-None-Match"), etag) {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	})
}

// normal gives empty lists rather than null, so every answer has the same
// shape.
func normal(s Snapshot) Snapshot {
	if s.Devices == nil {
		s.Devices = []Device{}
	}
	if s.OfficeTargets == nil {
		s.OfficeTargets = []OfficeTarget{}
	}
	if s.PrivateNames == nil {
		s.PrivateNames = []string{}
	}
	return s
}

// etagMatches reports whether an If-None-Match header names etag.
func etagMatches(header, etag string) bool {
	for _, t := range strings.Split(header, ",") {
		t = strings.TrimPrefix(strings.TrimSpace(t), "W/")
		if t == etag || t == "*" {
			return true
		}
	}
	return false
}

// defaultClient is used when a caller gives no client.
var defaultClient = &http.Client{Timeout: 10 * time.Second}

func clientOr(c *http.Client) *http.Client {
	if c != nil {
		return c
	}
	return defaultClient
}

// HTTPSource reads a gateway's PeersPath with a bearer token. It remembers
// the last answer and its ETag, so an unchanged workspace costs a 304. It
// is safe for concurrent use.
type HTTPSource struct {
	// BaseURL is the gateway's address, such as
	// http://hatchyard-gateway.team-a.svc:8080.
	BaseURL string
	Token   string
	Client  *http.Client

	mu   sync.Mutex
	etag string
	last Snapshot
}

// Snapshot reads the gateway's devices now.
func (s *HTTPSource) Snapshot(ctx context.Context) (Snapshot, error) {
	if s.Token == "" {
		return Snapshot{}, errors.New("netpeers: no read token")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(s.BaseURL, "/")+PeersPath, nil)
	if err != nil {
		return Snapshot{}, fmt.Errorf("netpeers: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+s.Token)
	s.mu.Lock()
	etag := s.etag
	s.mu.Unlock()
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	resp, err := clientOr(s.Client).Do(req)
	if err != nil {
		return Snapshot{}, fmt.Errorf("netpeers: the gateway could not be reached: %w", err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusNotModified:
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.etag == "" {
			return Snapshot{}, errors.New("netpeers: the gateway said nothing changed, but no earlier answer is kept")
		}
		return s.last, nil
	case http.StatusOK:
	default:
		return Snapshot{}, statusError("the gateway", resp)
	}
	var out Snapshot
	if err := decode(resp.Body, &out); err != nil {
		return Snapshot{}, err
	}
	s.mu.Lock()
	s.etag = resp.Header.Get("ETag")
	s.last = out
	s.mu.Unlock()
	return out, nil
}

// TunnelClient reads the tunnel's InfoPath and StatusPath.
type TunnelClient struct {
	// BaseURL is the tunnel's address, such as
	// http://hatchyard-tunnel.kube-system.svc:8081.
	BaseURL string
	Client  *http.Client
}

// Info reads what the tunnel says about workspace ws.
func (c *TunnelClient) Info(ctx context.Context, ws string) (Info, error) {
	var out Info
	err := c.get(ctx, InfoPath, ws, &out)
	return out, err
}

// Status reads the live state of workspace ws's devices.
func (c *TunnelClient) Status(ctx context.Context, ws string) ([]Status, error) {
	var out []Status
	err := c.get(ctx, StatusPath, ws, &out)
	return out, err
}

func (c *TunnelClient) get(ctx context.Context, path, ws string, out any) error {
	if ws == "" {
		return errors.New("netpeers: no workspace named")
	}
	u := strings.TrimSuffix(c.BaseURL, "/") + path + "?ws=" + url.QueryEscape(ws)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return fmt.Errorf("netpeers: %w", err)
	}
	resp, err := clientOr(c.Client).Do(req)
	if err != nil {
		return fmt.Errorf("netpeers: the tunnel could not be reached: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return statusError("the tunnel", resp)
	}
	return decode(resp.Body, out)
}

func decode(body io.Reader, out any) error {
	raw, err := io.ReadAll(io.LimitReader(body, MaxBody+1))
	if err != nil {
		return fmt.Errorf("netpeers: the answer could not be read: %w", err)
	}
	if len(raw) > MaxBody {
		return errors.New("netpeers: the answer is too large")
	}
	if err := json.Unmarshal(bytes.TrimSpace(raw), out); err != nil {
		return fmt.Errorf("netpeers: the answer is not valid: %w", err)
	}
	return nil
}

// statusError is an answer that is not 200, with its plain words.
func statusError(who string, resp *http.Response) error {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	words := strings.TrimSpace(string(raw))
	if words == "" {
		words = http.StatusText(resp.StatusCode)
	}
	return &StatusError{Code: resp.StatusCode, Msg: fmt.Sprintf("%s answered %d: %s", who, resp.StatusCode, words)}
}

// StatusError is an answer other than 200 (or 304 where that is expected).
type StatusError struct {
	Code int
	Msg  string
}

func (e *StatusError) Error() string { return "netpeers: " + e.Msg }
