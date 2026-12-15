package gateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
	"github.com/hatch-work/hatchyard/internal/netpeers"
	"github.com/hatch-work/hatchyard/internal/tunnel"
)

// fakeTunnel is the machine's tunnel for one workspace.
type fakeTunnel struct {
	mu        sync.Mutex
	info      netpeers.Info
	infoErr   error
	status    []netpeers.Status
	statusErr error
}

func (f *fakeTunnel) Info(_ context.Context, ws string) (netpeers.Info, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if ws != "team-a" {
		return netpeers.Info{}, errors.New("unknown workspace")
	}
	return f.info, f.infoErr
}

func (f *fakeTunnel) Status(_ context.Context, ws string) ([]netpeers.Status, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.status, f.statusErr
}

type netHarness struct {
	g        *Gateway
	srv      *httptest.Server
	op       string // operator key
	observer string
	tun      *fakeTunnel
	server   tunnel.PrivateKey
	token    string
	now      time.Time
	nowMu    sync.Mutex
	members  []DoorMember
	membErr  error
	membAt   time.Time
	dbPath   string
	// joinFrom is the address joins come from; "" gives each its own.
	joinFrom string
	joins    int
}

// dbBytes is everything the database files hold, raw.
func (h *netHarness) dbBytes(t *testing.T) string {
	t.Helper()
	var b strings.Builder
	for _, f := range []string{h.dbPath, h.dbPath + "-wal"} {
		raw, err := os.ReadFile(f)
		if err == nil {
			b.Write(raw)
		}
	}
	return b.String()
}

func newNetHarness(t *testing.T) *netHarness {
	t.Helper()
	h := &netHarness{now: time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC), token: "tunnel-read-token"}
	h.dbPath = filepath.Join(t.TempDir(), "gateway.db")
	s, err := store.Open(h.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	h.g, err = New(s, Options{Domain: "team-a.example.test", Now: func() time.Time { h.nowMu.Lock(); defer h.nowMu.Unlock(); return h.now }})
	if err != nil {
		t.Fatal(err)
	}
	h.server, _ = tunnel.GenerateKey()
	h.tun = &fakeTunnel{info: netpeers.Info{PublicKey: h.server.Public().String(), Range: netip.MustParsePrefix("100.96.5.0/24"), Endpoint: "connect.team-a.example.test"}}
	h.g.SetNetworkTunnel(h.tun, "team-a")
	sum := sha256.Sum256([]byte(h.token))
	h.g.net.hashFile = filepath.Join(t.TempDir(), "hash")
	if err := os.WriteFile(h.g.net.hashFile, []byte(hex.EncodeToString(sum[:])), 0o600); err != nil {
		t.Fatal(err)
	}
	h.g.net.members = func(context.Context) ([]DoorMember, time.Time, error) {
		h.nowMu.Lock()
		defer h.nowMu.Unlock()
		if h.membErr != nil {
			return nil, time.Time{}, h.membErr
		}
		at := h.membAt
		if at.IsZero() {
			at = h.now
		}
		return h.members, at, nil
	}
	// The harness's handler is built after the hash file is set.
	h.g.api = h.g.newAPI()
	h.op, _, err = h.g.CreateKey(context.Background(), "operator", []string{OperatorGrant})
	if err != nil {
		t.Fatal(err)
	}
	h.observer, _, err = h.g.CreateKey(context.Background(), "overview", []string{ObserverGrant})
	if err != nil {
		t.Fatal(err)
	}
	h.srv = httptest.NewServer(h.g.Handler())
	t.Cleanup(h.srv.Close)
	return h
}

func (h *netHarness) advance(d time.Duration) {
	h.nowMu.Lock()
	h.now = h.now.Add(d)
	h.nowMu.Unlock()
}

var (
	admin5 = map[string]any{"member": "5", "role": "admin"}
	dev7   = map[string]any{"member": "7", "role": "developer"}
	dev8   = map[string]any{"member": "8", "role": "developer"}
)

// call makes a request with the operator key (or key), acting as acting
// when it is not nil. It answers the status, the headers and the body.
func (h *netHarness) call(t *testing.T, key, method, path string, acting map[string]any, body map[string]any) (int, http.Header, string) {
	t.Helper()
	if key == "" {
		key = h.op
	}
	var rd io.Reader
	if body != nil || acting != nil {
		if body == nil {
			body = map[string]any{}
		}
		if acting != nil {
			body["acting"] = acting
		}
		raw, _ := json.Marshal(body)
		rd = bytes.NewReader(raw)
	}
	req, _ := http.NewRequest(method, h.srv.URL+path, rd)
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := h.srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, string(raw)
}

func (h *netHarness) network(t *testing.T) NetworkView {
	t.Helper()
	code, _, raw := h.call(t, "", "GET", "/api/network", nil, nil)
	if code != 200 {
		t.Fatalf("GET /api/network: %d %s", code, raw)
	}
	var v NetworkView
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func (h *netHarness) join(t *testing.T, in map[string]any) (int, string) {
	t.Helper()
	raw, _ := json.Marshal(in)
	req, _ := http.NewRequest("POST", h.srv.URL+JoinPath, bytes.NewReader(raw))
	h.joins++
	from := h.joinFrom
	if from == "" {
		from = "198.51.100." + strconv.Itoa(h.joins%250+1)
	}
	req.Header.Set("X-Forwarded-For", from)
	resp, err := h.srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func (h *netHarness) addConnector(t *testing.T, name string) ConnectorJoin {
	t.Helper()
	code, hdr, raw := h.call(t, "", "POST", "/api/network/connectors", admin5, map[string]any{"name": name})
	if code != http.StatusCreated {
		t.Fatalf("add connector: %d %s", code, raw)
	}
	if hdr.Get("Cache-Control") != "no-store" {
		t.Fatalf("the join is cacheable: %q", hdr.Get("Cache-Control"))
	}
	var j ConnectorJoin
	if err := json.Unmarshal([]byte(raw), &j); err != nil {
		t.Fatal(err)
	}
	return j
}

func newPub(t *testing.T) string {
	t.Helper()
	k, err := tunnel.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return k.Public().String()
}

func (h *netHarness) auditText(t *testing.T) string {
	t.Helper()
	calls, err := h.g.Calls(context.Background(), CallFilter{})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(calls)
	return string(raw)
}

func TestNetworkOffByDefault(t *testing.T) {
	h := newNetHarness(t)
	_, _, raw := h.call(t, "", "GET", "/api/network", nil, nil)
	for _, want := range []string{`"enabled":false`, `"connectors":[]`, `"people":[]`, `"office_targets":[]`} {
		if !strings.Contains(raw, want) {
			t.Fatalf("%s lacks %s", raw, want)
		}
	}
}

func TestNetworkSwitchRoles(t *testing.T) {
	h := newNetHarness(t)
	if code, _, raw := h.call(t, "", "PUT", "/api/network", dev7, map[string]any{"enabled": true}); code != http.StatusForbidden || !strings.Contains(raw, "team admin") {
		t.Fatalf("developer: %d %s", code, raw)
	}
	if code, _, raw := h.call(t, h.observer, "PUT", "/api/network", nil, map[string]any{"enabled": true}); code != http.StatusForbidden {
		t.Fatalf("observer: %d %s", code, raw)
	}
	if code, _, _ := h.call(t, "", "PUT", "/api/network", admin5, map[string]any{}); code != http.StatusBadRequest {
		t.Fatalf("no enabled: %d", code)
	}
	if code, _, raw := h.call(t, "", "PUT", "/api/network", admin5, map[string]any{"enabled": true}); code != http.StatusNoContent {
		t.Fatalf("admin: %d %s", code, raw)
	}
	if !h.network(t).Enabled {
		t.Fatal("not on")
	}
	// The box's operator (no acting, no console linked) may too.
	if code, _, raw := h.call(t, "", "PUT", "/api/network", nil, map[string]any{"enabled": false}); code != http.StatusNoContent {
		t.Fatalf("operator: %d %s", code, raw)
	}
	// Observers read.
	if code, _, raw := h.call(t, h.observer, "GET", "/api/network", nil, nil); code != 200 || !strings.Contains(raw, `"enabled":false`) {
		t.Fatalf("observer read: %d %s", code, raw)
	}
	if !strings.Contains(h.auditText(t), "network.switch") {
		t.Fatal("the switch was not audited")
	}
}

var urlSafe = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)

func TestAddConnectorAndJoin(t *testing.T) {
	h := newNetHarness(t)
	if code, _, _ := h.call(t, "", "POST", "/api/network/connectors", dev7, map[string]any{"name": "Front office"}); code != http.StatusForbidden {
		t.Fatalf("developer added a connector: %d", code)
	}
	if code, _, _ := h.call(t, "", "POST", "/api/network/connectors", admin5, map[string]any{"name": " "}); code != http.StatusBadRequest {
		t.Fatalf("no name: %d", code)
	}
	j := h.addConnector(t, "Front office")
	if !urlSafe.MatchString(j.JoinCode) {
		t.Fatalf("code %q", j.JoinCode)
	}
	if !j.ExpiresAt.Equal(h.now.Add(time.Hour)) {
		t.Fatalf("expires %v", j.ExpiresAt)
	}
	for _, want := range []string{"HATCHYARD_JOIN=" + j.JoinCode, "HATCHYARD_ENDPOINT=connect.team-a.example.test", ConnectorImage, "--network host"} {
		if !strings.Contains(j.DockerRun, want) {
			t.Fatalf("docker run %q lacks %q", j.DockerRun, want)
		}
	}
	if regexp.MustCompile(`\d+\.\d+\.\d+\.\d+`).MatchString(j.DockerRun) {
		t.Fatalf("docker run names an IP: %s", j.DockerRun)
	}
	// Only the code's hash is kept, and it is never audited.
	if db := h.dbBytes(t); !strings.Contains(db, joinCodeHash(j.JoinCode)) || strings.Contains(db, j.JoinCode) {
		t.Fatal("the join code is in the database, or its hash is not")
	}
	if strings.Contains(h.auditText(t), j.JoinCode) {
		t.Fatal("the join code is in the audit log")
	}

	// Joining.
	key := newPub(t)
	if code, raw := h.join(t, map[string]any{"code": "nope", "public_key": key}); code != http.StatusForbidden || !strings.Contains(raw, "not one this server gave") {
		t.Fatalf("unknown code: %d %s", code, raw)
	}
	if code, _ := h.join(t, map[string]any{"code": j.JoinCode, "public_key": "short"}); code != http.StatusBadRequest {
		t.Fatalf("bad key: %d", code)
	}
	code, raw := h.join(t, map[string]any{"code": j.JoinCode, "public_key": key, "version": "v0.4.0", "lan_address": "192.168.10.4"})
	if code != 200 {
		t.Fatalf("join: %d %s", code, raw)
	}
	var ans JoinAnswer
	_ = json.Unmarshal([]byte(raw), &ans)
	if ans.ServerPublicKey != h.server.Public().String() || ans.Address != "100.96.5.1" || ans.Endpoint != "connect.team-a.example.test" || ans.Names != ".team-a.example.test" {
		t.Fatalf("answer %+v", ans)
	}
	if code, raw := h.join(t, map[string]any{"code": j.JoinCode, "public_key": newPub(t)}); code != http.StatusGone || !strings.Contains(raw, "already used") {
		t.Fatalf("reused code: %d %s", code, raw)
	}
	// Another connector with the first one's key: 409, its code kept.
	j2 := h.addConnector(t, "Back office")
	if code, _ := h.join(t, map[string]any{"code": j2.JoinCode, "public_key": key}); code != http.StatusConflict {
		t.Fatalf("taken key: %d", code)
	}
	// A public LAN address is not kept.
	if code, raw := h.join(t, map[string]any{"code": j2.JoinCode, "public_key": newPub(t), "lan_address": "203.0.113.5", "version": "v1; rm -rf"}); code != 200 {
		t.Fatalf("second join: %d %s", code, raw)
	}
	// Expired.
	j3 := h.addConnector(t, "Warehouse")
	h.advance(time.Hour)
	if code, raw := h.join(t, map[string]any{"code": j3.JoinCode, "public_key": newPub(t)}); code != http.StatusGone || !strings.Contains(raw, "expired") {
		t.Fatalf("expired: %d %s", code, raw)
	}

	v := h.network(t)
	if len(v.Connectors) != 3 {
		t.Fatalf("%+v", v.Connectors)
	}
	c := v.Connectors[0]
	if c.ID != j.ID || c.Name != "Front office" || c.Version != "v0.4.0" || c.LANAddress != "192.168.10.4" || c.Kind != "connector" || c.Connected {
		t.Fatalf("first: %+v", c)
	}
	if v.Connectors[1].LANAddress != "" || v.Connectors[1].Version != "" {
		t.Fatalf("second kept what it should not: %+v", v.Connectors[1])
	}
	audit := h.auditText(t)
	if !strings.Contains(audit, "network.join") || strings.Contains(audit, key) {
		t.Fatalf("join audit: %s", audit)
	}
}

func TestJoinIsRateLimited(t *testing.T) {
	h := newNetHarness(t)
	h.joinFrom = "203.0.113.50"
	got := 0
	for range joinBurst + 3 {
		code, _ := h.join(t, map[string]any{"code": "nope", "public_key": newPub(t)})
		if code == http.StatusTooManyRequests {
			got++
		}
	}
	if got == 0 {
		t.Fatal("never limited")
	}
}

func TestAddConnectorNeedsTheTunnel(t *testing.T) {
	h := newNetHarness(t)
	h.g.SetNetworkTunnel(nil, "")
	if code, _, raw := h.call(t, "", "POST", "/api/network/connectors", admin5, map[string]any{"name": "Front office"}); code != http.StatusServiceUnavailable || !strings.Contains(raw, "isn't ready") {
		t.Fatalf("%d %s", code, raw)
	}
	// An endpoint that is an address is refused too: never an IP.
	h.g.SetNetworkTunnel(h.tun, "team-a")
	h.tun.info.Endpoint = "203.0.113.9"
	if code, _, _ := h.call(t, "", "POST", "/api/network/connectors", admin5, map[string]any{"name": "Front office"}); code != http.StatusServiceUnavailable {
		t.Fatalf("an IP endpoint was used: %d", code)
	}
}

func TestNetworkLiveState(t *testing.T) {
	h := newNetHarness(t)
	j := h.addConnector(t, "Front office")
	if code, raw := h.join(t, map[string]any{"code": j.JoinCode, "public_key": newPub(t)}); code != 200 {
		t.Fatalf("%d %s", code, raw)
	}
	seen := h.now.Add(-time.Minute)
	h.tun.status = []netpeers.Status{{Name: "Front office", Address: "100.96.5.1", Workspace: "team-a", Kind: "connector", Connected: true, Transport: tunnel.TransportWordsFallback, LastSeen: &seen}}
	v := h.network(t)
	c := v.Connectors[0]
	if !c.Connected || c.Transport != NetworkTransportFallback || !c.LastSeen.Equal(seen) {
		t.Fatalf("%+v", c)
	}
	if !v.TunnelReady {
		t.Fatal("the tunnel answered, but the network says it is not ready")
	}
	// The tunnel can't be read: shown as not connected, never an error, and
	// the network says the tunnel isn't ready.
	h.tun.statusErr = errors.New("down")
	v = h.network(t)
	c = v.Connectors[0]
	if c.Connected || c.Transport != "" || v.TunnelReady {
		t.Fatalf("%+v ready=%v", c, v.TunnelReady)
	}
	// No tunnel on this machine at all (no hatchyard upgrade --private-network).
	h.g.SetNetworkTunnel(nil, "")
	if h.network(t).TunnelReady {
		t.Fatal("a machine with no tunnel says it is ready")
	}
}

var cfgKeyRe = regexp.MustCompile(`PrivateKey = (\S+)`)

func TestVPNDevices(t *testing.T) {
	h := newNetHarness(t)
	// The operator is no member.
	if code, _, raw := h.call(t, "", "POST", "/api/network/people", nil, map[string]any{"name": "Laptop"}); code != http.StatusBadRequest || !strings.Contains(raw, "made for a member") {
		t.Fatalf("operator: %d %s", code, raw)
	}
	// A member in the body is refused.
	if code, _, raw := h.call(t, "", "POST", "/api/network/people", dev7, map[string]any{"name": "Laptop", "member": "8"}); code != http.StatusBadRequest || !strings.Contains(raw, "never for a member named") {
		t.Fatalf("member field: %d %s", code, raw)
	}
	code, hdr, raw := h.call(t, "", "POST", "/api/network/people", dev7, map[string]any{"name": "Ana's laptop"})
	if code != http.StatusCreated || hdr.Get("Cache-Control") != "no-store" {
		t.Fatalf("add: %d %v %s", code, hdr, raw)
	}
	var setup VPNSetup
	_ = json.Unmarshal([]byte(raw), &setup)
	m := cfgKeyRe.FindStringSubmatch(setup.Config)
	if m == nil || !strings.Contains(setup.Config, "Address = 100.96.5.1/32") || !strings.Contains(setup.Config, "Endpoint = connect.team-a.example.test:") ||
		!strings.Contains(setup.Config, "PublicKey = "+h.server.Public().String()) {
		t.Fatalf("config %q", setup.Config)
	}
	priv, _ := base64.StdEncoding.DecodeString(m[1])
	// The private key is nowhere in the store or the audit log.
	if strings.Contains(h.dbBytes(t), m[1]) || strings.Contains(h.auditText(t), m[1]) || len(priv) != 32 {
		t.Fatal("the private key was kept")
	}
	v := h.network(t)
	if len(v.People) != 1 || v.People[0].Member != "7" || v.People[0].Name != "Ana's laptop" || v.People[0].Kind != "person" {
		t.Fatalf("%+v", v.People)
	}
	id := setup.ID
	// Another developer may not revoke it; its owner may.
	if code, _, _ := h.call(t, "", "DELETE", "/api/network/people/"+id, dev8, nil); code != http.StatusForbidden {
		t.Fatalf("other member: %d", code)
	}
	if code, _, _ := h.call(t, "", "DELETE", "/api/network/people/"+id, dev7, nil); code != http.StatusNoContent {
		t.Fatalf("owner: %d", code)
	}
	if code, _, _ := h.call(t, "", "DELETE", "/api/network/people/"+id, dev7, nil); code != http.StatusNotFound {
		t.Fatalf("again: %d", code)
	}
	// An admin may revoke anyone's.
	_, _, raw = h.call(t, "", "POST", "/api/network/people", dev8, map[string]any{"name": "Phone"})
	_ = json.Unmarshal([]byte(raw), &setup)
	if code, _, _ := h.call(t, "", "DELETE", "/api/network/people/"+setup.ID, admin5, nil); code != http.StatusNoContent {
		t.Fatalf("admin: %d", code)
	}
	// A connector is not a VPN device.
	j := h.addConnector(t, "Front office")
	if code, _, _ := h.call(t, "", "DELETE", "/api/network/people/"+j.ID, admin5, nil); code != http.StatusNotFound {
		t.Fatalf("connector as VPN: %d", code)
	}
}

func TestRemoveMemberVPNs(t *testing.T) {
	h := newNetHarness(t)
	for range 2 {
		if code, _, raw := h.call(t, "", "POST", "/api/network/people", dev7, map[string]any{"name": "Laptop"}); code != http.StatusCreated {
			t.Fatalf("%d %s", code, raw)
		}
	}
	h.call(t, "", "POST", "/api/network/people", dev8, map[string]any{"name": "Laptop"})
	if code, _, _ := h.call(t, "", "DELETE", "/api/network/people?member=7", dev8, nil); code != http.StatusForbidden {
		t.Fatalf("developer: %d", code)
	}
	if code, _, _ := h.call(t, "", "DELETE", "/api/network/people?member=x", map[string]any{"operator": true}, nil); code != http.StatusBadRequest {
		t.Fatalf("bad member: %d", code)
	}
	if code, _, raw := h.call(t, "", "DELETE", "/api/network/people?member=7", map[string]any{"operator": true}, nil); code != http.StatusNoContent {
		t.Fatalf("operator: %d %s", code, raw)
	}
	v := h.network(t)
	if len(v.People) != 1 || v.People[0].Member != "8" {
		t.Fatalf("%+v", v.People)
	}
}

func TestOfficeTargetNamesAndConnectorRemoval(t *testing.T) {
	h := newNetHarness(t)
	j := h.addConnector(t, "Front office")
	path := "/api/network/office-targets/" + j.ID + "/erp.lan:8080"
	if code, _, _ := h.call(t, "", "PUT", path, dev7, map[string]any{"name": "ERP"}); code != http.StatusForbidden {
		t.Fatalf("developer: %d", code)
	}
	if code, _, _ := h.call(t, "", "PUT", "/api/network/office-targets/"+j.ID+"/erp.lan", admin5, map[string]any{"name": "ERP"}); code != http.StatusBadRequest {
		t.Fatalf("no port: %d", code)
	}
	if code, _, _ := h.call(t, "", "PUT", "/api/network/office-targets/nope/erp.lan:8080", admin5, map[string]any{"name": "ERP"}); code != http.StatusNotFound {
		t.Fatalf("no connector: %d", code)
	}
	if code, _, raw := h.call(t, "", "PUT", "/api/network/office-targets/"+j.ID+"/ERP.lan:8080", admin5, map[string]any{"name": "Old SOAP service"}); code != http.StatusNoContent {
		t.Fatalf("name: %d %s", code, raw)
	}
	v := h.network(t)
	if len(v.OfficeTargets) != 1 || v.OfficeTargets[0] != (NetworkOfficeTarget{Connector: j.ID, Target: "erp.lan:8080", Name: "Old SOAP service"}) {
		t.Fatalf("%+v", v.OfficeTargets)
	}
	if code, _, _ := h.call(t, "", "DELETE", "/api/network/connectors/"+j.ID, dev7, nil); code != http.StatusForbidden {
		t.Fatalf("developer removed: %d", code)
	}
	if code, _, _ := h.call(t, "", "DELETE", "/api/network/connectors/"+j.ID, admin5, nil); code != http.StatusNoContent {
		t.Fatalf("remove: %d", code)
	}
	if code, _, _ := h.call(t, "", "DELETE", "/api/network/connectors/"+j.ID, admin5, nil); code != http.StatusNotFound {
		t.Fatalf("again: %d", code)
	}
	v = h.network(t)
	if len(v.Connectors) != 0 || len(v.OfficeTargets) != 0 {
		t.Fatalf("%+v", v)
	}
	// Its code no longer joins.
	if code, _ := h.join(t, map[string]any{"code": j.JoinCode, "public_key": newPub(t)}); code != http.StatusForbidden && code != http.StatusGone {
		t.Fatalf("removed connector joined: %d", code)
	}
}

func (h *netHarness) peers(t *testing.T, token string) (int, netpeers.Snapshot) {
	t.Helper()
	req, _ := http.NewRequest("GET", h.srv.URL+netpeers.PeersPath, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := h.srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var s netpeers.Snapshot
	_ = json.NewDecoder(resp.Body).Decode(&s)
	return resp.StatusCode, s
}

func TestPeersSnapshot(t *testing.T) {
	h := newNetHarness(t)
	if code, _ := h.peers(t, "wrong"); code != http.StatusForbidden {
		t.Fatalf("wrong token: %d", code)
	}
	if code, _ := h.peers(t, h.op); code != http.StatusForbidden {
		t.Fatalf("operator key: %d", code)
	}
	j := h.addConnector(t, "Front office")
	h.addConnector(t, "Not joined yet")
	ck := newPub(t)
	h.join(t, map[string]any{"code": j.JoinCode, "public_key": ck})
	h.call(t, "", "PUT", "/api/network/office-targets/"+j.ID+"/erp.lan:8080", admin5, map[string]any{"name": "ERP"})
	h.call(t, "", "POST", "/api/network/people", dev7, map[string]any{"name": "Laptop"})
	// A tunnel-only app's names are the workspace's private names.
	app := model.App{ID: strings.Repeat("a", 32), Name: "wiki", Recipe: "wiki", Namespace: "app-wiki", State: "running",
		Hosts: []string{"wiki.team-a.example.test"}, AllowMode: model.AllowTunnel, CreatedAt: h.now, UpdatedAt: h.now}
	if err := h.g.store.InsertApp(app, ""); err != nil {
		t.Fatal(err)
	}
	pub := model.App{ID: strings.Repeat("b", 32), Name: "blog", Recipe: "blog", Namespace: "app-blog", State: "running",
		Hosts: []string{"blog.team-a.example.test"}, AllowMode: model.AllowAnyone, CreatedAt: h.now, UpdatedAt: h.now}
	if err := h.g.store.InsertApp(pub, ""); err != nil {
		t.Fatal(err)
	}

	code, s := h.peers(t, h.token)
	if code != 200 || s.Workspace != "team-a" || s.Enabled || s.PeopleReady {
		t.Fatalf("%d %+v", code, s)
	}
	if len(s.Devices) != 2 {
		t.Fatalf("devices %+v", s.Devices)
	}
	if s.Devices[0].PublicKey != ck || s.Devices[0].Kind != "connector" || s.Devices[1].Kind != "person" || s.Devices[1].Addr != netip.MustParseAddr("100.96.5.2") {
		t.Fatalf("devices %+v", s.Devices)
	}
	if len(s.OfficeTargets) != 1 || s.OfficeTargets[0].Connector != ck {
		t.Fatalf("targets %+v", s.OfficeTargets)
	}
	if len(s.PrivateNames) != 1 || s.PrivateNames[0] != "wiki.team-a.example.test" {
		t.Fatalf("names %+v", s.PrivateNames)
	}
	rev := s.Rev
	h.call(t, "", "PUT", "/api/network", admin5, map[string]any{"enabled": true})
	h.members = []DoorMember{{ID: 7}}
	if !h.g.NetworkTick(context.Background()) {
		t.Fatal("tick failed")
	}
	_, s = h.peers(t, h.token)
	if !s.Enabled || !s.PeopleReady || s.Rev <= rev {
		t.Fatalf("%+v", s)
	}
}

func TestPruneAndPeopleReady(t *testing.T) {
	h := newNetHarness(t)
	h.call(t, "", "POST", "/api/network/people", dev7, map[string]any{"name": "Laptop"})
	h.call(t, "", "POST", "/api/network/people", dev8, map[string]any{"name": "Laptop"})
	if h.g.peopleReady() {
		t.Fatal("ready before any read")
	}
	// While the network is off nothing is read.
	h.members = []DoorMember{{ID: 5}}
	if h.g.NetworkTick(context.Background()) || h.g.peopleReady() || len(h.network(t).People) != 2 {
		t.Fatal("the members were read while the network is off")
	}
	h.call(t, "", "PUT", "/api/network", admin5, map[string]any{"enabled": true})
	// A failed read revokes nothing and stays not ready.
	h.membErr = errors.New("console down")
	h.advance(time.Minute)
	if h.g.NetworkTick(context.Background()) || h.g.peopleReady() || len(h.network(t).People) != 2 {
		t.Fatal("a failed read changed something")
	}
	// An empty list is a fault, not everyone leaving.
	h.membErr, h.members = nil, nil
	if h.g.NetworkTick(context.Background()) || len(h.network(t).People) != 2 {
		t.Fatal("an empty list revoked devices")
	}
	// 8 left. A device 8 made after the list was read is not judged by it.
	h.members = []DoorMember{{ID: 7}, {ID: 5}}
	h.membAt = h.now
	h.advance(time.Minute)
	h.call(t, "", "POST", "/api/network/people", dev8, map[string]any{"name": "New phone"})
	if !h.g.NetworkTick(context.Background()) || !h.g.peopleReady() {
		t.Fatal("tick")
	}
	v := h.network(t)
	if len(v.People) != 2 || v.People[0].Member != "7" || v.People[1].Name != "New phone" {
		t.Fatalf("%+v", v.People)
	}
	if !strings.Contains(h.auditText(t), "network.vpn.prune") {
		t.Fatal("the prune was not audited")
	}
	// Seven days without a good read: not ready.
	h.membErr = errors.New("console down")
	h.advance(peopleReadyFor)
	h.g.NetworkTick(context.Background())
	if h.g.peopleReady() {
		t.Fatal("still ready after 7 days")
	}
}

// Allow mode tunnel: Docker refuses it, and an app with domains of its
// own can't have it.
func TestTunnelModeRefusals(t *testing.T) {
	h := newNetHarness(t)
	app := model.App{ID: strings.Repeat("c", 32), Name: "wiki", Recipe: "wiki", Namespace: "app-wiki", State: "new",
		Hosts: []string{}, ExtraHosts: []string{"wiki.example.com"}, CreatedAt: h.now, UpdatedAt: h.now}
	if err := h.g.store.InsertApp(app, ""); err != nil {
		t.Fatal(err)
	}
	_, err := h.g.planAllow(context.Background(), "op", app.ID, AllowTunnel, nil)
	if err == nil || !strings.Contains(err.Error(), "Hatchyard name only") {
		t.Fatalf("own domains: %v", err)
	}
	h.g.opts.Runtime = RuntimeDocker
	_, err = h.g.planAllow(context.Background(), "op", app.ID, AllowTunnel, nil)
	if err == nil || !strings.Contains(err.Error(), "Docker") {
		t.Fatalf("docker: %v", err)
	}
}

// Without a domain for its apps there are no names to give a connector.
func TestJoinNeedsTheAppDomain(t *testing.T) {
	h := newNetHarness(t)
	j := h.addConnector(t, "Front office")
	h.g.opts.Domain = ""
	if code, raw := h.join(t, map[string]any{"code": j.JoinCode, "public_key": newPub(t)}); code != http.StatusServiceUnavailable {
		t.Fatalf("%d %s", code, raw)
	}
}

// The server's own key is no device's.
func TestServerKeyIsRefused(t *testing.T) {
	h := newNetHarness(t)
	j := h.addConnector(t, "Front office")
	if code, raw := h.join(t, map[string]any{"code": j.JoinCode, "public_key": h.server.Public().String()}); code != http.StatusConflict || !strings.Contains(raw, "server's own") {
		t.Fatalf("%d %s", code, raw)
	}
	// The code still works with the connector's own key.
	if code, raw := h.join(t, map[string]any{"code": j.JoinCode, "public_key": newPub(t)}); code != 200 {
		t.Fatalf("%d %s", code, raw)
	}
}

// An unknown code is refused without asking the tunnel.
func TestUnknownCodeSkipsTheTunnel(t *testing.T) {
	h := newNetHarness(t)
	h.tun.infoErr = errors.New("down")
	if code, _ := h.join(t, map[string]any{"code": "nope", "public_key": newPub(t)}); code != http.StatusForbidden {
		t.Fatalf("%d", code)
	}
}

func TestVPNCapPerMember(t *testing.T) {
	h := newNetHarness(t)
	for i := range MaxVPNPerMember {
		if code, _, raw := h.call(t, "", "POST", "/api/network/people", dev7, map[string]any{"name": "Device " + strconv.Itoa(i)}); code != http.StatusCreated {
			t.Fatalf("%d: %d %s", i, code, raw)
		}
	}
	if code, _, raw := h.call(t, "", "POST", "/api/network/people", dev7, map[string]any{"name": "One more"}); code != http.StatusConflict || !strings.Contains(raw, "at most") {
		t.Fatalf("%d %s", code, raw)
	}
	if code, _, _ := h.call(t, "", "POST", "/api/network/people", dev8, map[string]any{"name": "Laptop"}); code != http.StatusCreated {
		t.Fatalf("another member: %d", code)
	}
}

// The peers read comes straight from the tunnel, never through Traefik.
func TestPeersRefusedThroughTraefik(t *testing.T) {
	h := newNetHarness(t)
	req, _ := http.NewRequest("GET", h.srv.URL+netpeers.PeersPath, nil)
	req.Header.Set("Authorization", "Bearer "+h.token)
	req.Header.Set("X-Forwarded-For", "198.51.100.7")
	resp, err := h.srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("%d", resp.StatusCode)
	}
}

// A domain of its own added between the plan and the save never ends up
// on a tunnel app.
func TestTunnelModeRechecksDomainsOnSave(t *testing.T) {
	h := newNetHarness(t)
	app := model.App{ID: strings.Repeat("d", 32), Name: "wiki", Recipe: "wiki", Namespace: "app-wiki", State: "new",
		Hosts: []string{}, ExtraHosts: []string{}, CreatedAt: h.now, UpdatedAt: h.now}
	if err := h.g.store.InsertApp(app, ""); err != nil {
		t.Fatal(err)
	}
	p, err := h.g.planAllow(context.Background(), "op", app.ID, AllowTunnel, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.g.store.UpdateApp(app.ID, func(a *App) error { a.ExtraHosts = []string{"wiki.example.com"}; return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := h.g.applyAllow(context.Background(), p); err == nil || !strings.Contains(err.Error(), "Hatchyard name only") {
		t.Fatalf("%v", err)
	}
	got, _ := h.g.GetApp(context.Background(), app.ID)
	if got.AllowMode == AllowTunnel {
		t.Fatal("a tunnel app with a domain of its own")
	}
}

func TestNetworkWorkspaceNoTokenFile(t *testing.T) {
	if got := NetworkWorkspace(""); got != "" {
		t.Fatalf("%q", got)
	}
}

func TestJoinSource(t *testing.T) {
	for in, want := range map[string]string{
		"203.0.113.5":          "203.0.113.5",
		"::ffff:203.0.113.5":   "203.0.113.5",
		"2001:db8:1:2:3:4:5:6": "2001:db8:1:2::/64",
		"2001:db8:1:2:ffff::1": "2001:db8:1:2::/64",
		"not an address":       "not an address",
	} {
		if got := joinSource(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

// The memory of refused joins' sources is bounded: old entries go first,
// then the oldest.
func TestJoinRefusalSamplerIsBounded(t *testing.T) {
	g := newTestGateway(t)
	t0 := time.Unix(1_800_000_000, 0)
	if !g.joinRefusalSampled("a", t0) || g.joinRefusalSampled("a", t0.Add(time.Second)) {
		t.Fatal("not sampled once per window")
	}
	if !g.joinRefusalSampled("a", t0.Add(anonWindow)) {
		t.Fatal("not audited again after the window")
	}
	for i := range joinSeenMax + 100 {
		g.joinRefusalSampled("src-"+strconv.Itoa(i), t0.Add(anonWindow+time.Duration(i)*time.Millisecond))
	}
	if n := len(g.net.joinSeen); n > joinSeenMax {
		t.Fatalf("%d sources kept", n)
	}
	// The newest is kept, the oldest went.
	if _, ok := g.net.joinSeen["src-"+strconv.Itoa(joinSeenMax+99)]; !ok {
		t.Fatal("the newest source was dropped")
	}
	if _, ok := g.net.joinSeen["src-0"]; ok {
		t.Fatal("the oldest source was kept")
	}
	// Once the window has passed for everyone, a new source clears them.
	g.joinRefusalSampled("late", t0.Add(time.Hour))
	if n := len(g.net.joinSeen); n != 1 {
		t.Fatalf("%d sources kept after they all aged out", n)
	}
}

// A connector added and never started is removed a week after its code
// ends, whether the network is on or not; one that joined stays.
func TestNetworkTickRemovesConnectorsThatNeverJoined(t *testing.T) {
	h := newNetHarness(t)
	never := h.addConnector(t, "Never started")
	used := h.addConnector(t, "Front office")
	if code, raw := h.join(t, map[string]any{"code": used.JoinCode, "public_key": newPub(t)}); code != 200 {
		t.Fatalf("join: %d %s", code, raw)
	}
	h.advance(JoinCodeTTL + unjoinedConnectorKeep - time.Minute)
	h.g.NetworkTick(context.Background())
	if v := h.network(t); len(v.Connectors) != 2 {
		t.Fatalf("removed too early: %+v", v.Connectors)
	}
	h.advance(2 * time.Minute)
	h.g.NetworkTick(context.Background())
	v := h.network(t)
	if len(v.Connectors) != 1 || v.Connectors[0].ID != used.ID {
		t.Fatalf("left %+v", v.Connectors)
	}
	if a := h.auditText(t); !strings.Contains(a, "network.connector.prune") || !strings.Contains(a, never.ID) {
		t.Fatalf("no audit of the removal: %s", a)
	}
}

// The docker run line pins the connector to the gateway's own release;
// a local build names the image without a tag. Never :latest.
func TestConnectorDockerRunPinsTheRelease(t *testing.T) {
	for v, want := range map[string]string{
		"v0.3.40":     " " + ConnectorImage + ":v0.3.40",
		"dev":         " " + ConnectorImage,
		"":            " " + ConnectorImage,
		"v0.3.40-rc1": " " + ConnectorImage,
	} {
		got := ConnectorDockerRun("connect.team-a.example.test", "CODE", v)
		if !strings.HasSuffix(got, want) || strings.Contains(got, ":latest") {
			t.Errorf("%q: %s", v, got)
		}
	}
}
