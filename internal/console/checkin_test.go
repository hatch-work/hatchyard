package console

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
)

// checkinSetup is a site admin's team with a workspace added by hand, its
// fake gateway at 127.0.0.1 (older than the console link).
func checkinSetup(t *testing.T) (*testEnv, *fakeGateway, Install) {
	t.Helper()
	e := newInstallEnv(t)
	g := newFakeGateway(t, gwKeyA, gwInstallID)
	acct := e.addAccount("owner@example.test", "a long test password", true)
	b := e.browser("192.0.2.180")
	b.mustSignIn("owner@example.test", "a long test password")
	id := b.mustAddInstall("Owner box", g.URL(), gwKeyA)
	in, err := e.store.Install(teamOf(t, e, acct), id)
	if err != nil {
		t.Fatal(err)
	}
	return e, g, in
}

func (e *testEnv) checkinOf(in Install) gateway.Checkin {
	return gateway.Checkin{InstallID: in.InstallID, ConsoleInstall: in.ID, GatewayURL: in.URL, Version: "v1.2.3", At: e.clock.Now().UTC()}
}

func (e *testEnv) sendCheckin(c gateway.Checkin, key string) *httptest.ResponseRecorder {
	e.t.Helper()
	body, err := json.Marshal(c)
	if err != nil {
		e.t.Fatal(err)
	}
	return e.sendCheckinBody(body, gateway.SignCheckin(key, body))
}

func (e *testEnv) sendCheckinBody(body []byte, sig string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", testPublicURL+checkinPath, bytes.NewReader(body))
	req.RemoteAddr = "198.51.100.7:50000"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(gateway.CheckinSignatureHeader, sig)
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec
}

func auditCount(t *testing.T, e *testEnv, action string) int {
	t.Helper()
	var n int
	if err := e.store.db.QueryRow(`SELECT count(*) FROM audit WHERE action = ?`, action).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// A good check-in is taken: when it came and the release are recorded,
// and nothing else changes.
func TestCheckinRecorded(t *testing.T) {
	e, _, in := checkinSetup(t)
	if rec := e.sendCheckin(e.checkinOf(in), gwKeyA); rec.Code != http.StatusNoContent {
		t.Fatalf("check-in: %d %s", rec.Code, rec.Body.String())
	}
	at, version, err := e.store.installCheckin(in.ID)
	if err != nil || !at.Equal(e.clock.Now()) || version != "v1.2.3" {
		t.Fatalf("recorded %v %q %v", at, version, err)
	}
	after, _ := e.store.Install(in.TeamID, in.ID)
	if after.URL != in.URL {
		t.Fatalf("the address changed: %q", after.URL)
	}
	// The same body again is taken once.
	if rec := e.sendCheckin(e.checkinOf(in), gwKeyA); rec.Code != http.StatusNoContent {
		t.Fatalf("again: %d", rec.Code)
	}
}

// An unknown install and a bad signature get the same answer; a check-in
// for another gateway, signed with another kind's signature, from a clock
// far off or with fields it does not take is refused, and nothing is
// recorded.
func TestCheckinRefusals(t *testing.T) {
	e, _, in := checkinSetup(t)
	unknown := e.checkinOf(in)
	unknown.ConsoleInstall = strings.Repeat("e", 32)
	recUnknown := e.sendCheckin(unknown, gwKeyA)
	recBadSig := e.sendCheckin(e.checkinOf(in), gwKeyB)
	if recUnknown.Code != http.StatusForbidden || recBadSig.Code != recUnknown.Code || recBadSig.Body.String() != recUnknown.Body.String() {
		t.Fatalf("unknown %d %q, bad signature %d %q", recUnknown.Code, recUnknown.Body.String(), recBadSig.Code, recBadSig.Body.String())
	}
	other := e.checkinOf(in)
	other.InstallID = strings.Repeat("9", 32)
	if rec := e.sendCheckin(other, gwKeyA); rec.Code != http.StatusForbidden {
		t.Errorf("another gateway's id: %d", rec.Code)
	}
	body, _ := json.Marshal(e.checkinOf(in))
	if rec := e.sendCheckinBody(body, gateway.SignParkReport(gwKeyA, body)); rec.Code != http.StatusForbidden {
		t.Errorf("a park report's signature: %d", rec.Code)
	}
	for name, at := range map[string]time.Time{"stale": e.clock.Now().Add(-11 * time.Minute), "future": e.clock.Now().Add(11 * time.Minute), "none": {}} {
		c := e.checkinOf(in)
		c.At = at
		if rec := e.sendCheckin(c, gwKeyA); rec.Code != http.StatusBadRequest {
			t.Errorf("%s time: %d", name, rec.Code)
		}
	}
	bad := e.checkinOf(in)
	bad.Version = "v1 <script>"
	if rec := e.sendCheckin(bad, gwKeyA); rec.Code != http.StatusBadRequest {
		t.Errorf("a bad version: %d", rec.Code)
	}
	extra := []byte(`{"install_id":"` + in.InstallID + `","console_install":"` + in.ID + `","extra":1}`)
	if rec := e.sendCheckinBody(extra, gateway.SignCheckin(gwKeyA, extra)); rec.Code != http.StatusBadRequest {
		t.Errorf("an unknown field: %d", rec.Code)
	}
	big := bytes.Repeat([]byte(" "), gateway.MaxCheckinBytes+10)
	if rec := e.sendCheckinBody(big, gateway.SignCheckin(gwKeyA, big)); rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("a large body: %d", rec.Code)
	}
	if at, _, _ := e.store.installCheckin(in.ID); !at.IsZero() {
		t.Fatalf("a refused check-in was recorded at %v", at)
	}
}

// A check-in naming a new address moves the workspace there only when the
// gateway answers there with the stored key and the same install id.
func TestCheckinMovesAddress(t *testing.T) {
	e, g, in := checkinSetup(t)
	c := e.checkinOf(in)
	c.GatewayURL = "https://yard.box.example.test"
	e.gatewaysGoTo(g)
	if rec := e.sendCheckin(c, gwKeyA); rec.Code != http.StatusNoContent {
		t.Fatalf("check-in: %d %s", rec.Code, rec.Body.String())
	}
	after, _ := e.store.Install(in.TeamID, in.ID)
	if after.URL != "https://yard.box.example.test" {
		t.Fatalf("the address is %q", after.URL)
	}
	if auditCount(t, e, "gateway_address_updated") != 1 || auditCount(t, e, "install_moved") != 1 {
		t.Fatal("the move was not audited")
	}
	// The same address again changes nothing.
	e.clock.Advance(time.Minute)
	c.At = e.clock.Now().UTC()
	if rec := e.sendCheckin(c, gwKeyA); rec.Code != http.StatusNoContent || auditCount(t, e, "gateway_address_updated") != 1 {
		t.Fatalf("again: %d", rec.Code)
	}
}

// An address made from an IP, plain http, another gateway at the new
// name or one that refuses the key: the stored address is kept. Tries
// are capped per install.
func TestCheckinMoveRefused(t *testing.T) {
	e, _, in := checkinSetup(t)
	send := func(to string) {
		t.Helper()
		e.clock.Advance(time.Second)
		c := e.checkinOf(in)
		c.GatewayURL = to
		if rec := e.sendCheckin(c, gwKeyA); rec.Code != http.StatusNoContent {
			t.Fatalf("check-in naming %s: %d %s", to, rec.Code, rec.Body.String())
		}
		if after, _ := e.store.Install(in.TeamID, in.ID); after.URL != in.URL {
			t.Fatalf("moved to %q on the word of a check-in naming %s", after.URL, to)
		}
	}
	other := newFakeGateway(t, gwKeyA, strings.Repeat("9", 32))
	e.gatewaysGoTo(other)
	for _, to := range []string{"https://yard.203.0.113.9.sslip.io", "http://yard.box.example.test", "https://gw.box.example.test"} {
		send(to)
	}
	if n := other.hits.Load(); n != 0 {
		t.Fatalf("an address that is not taken was called: %d", n)
	}
	send("https://yard.box.example.test")
	if auditCount(t, e, "gateway_address_refused") != 1 {
		t.Fatal("the refused move was not audited")
	}
	refuser := newFakeGateway(t, gwKeyB, in.InstallID)
	e.gatewaysGoTo(refuser)
	send("https://yard.box.example.test")
	for range addressTriesPerHour {
		send("https://yard.box.example.test")
	}
	if n := auditCount(t, e, "gateway_address_refused"); n != addressTriesPerHour {
		t.Fatalf("%d address changes tried in an hour, want at most %d", n, addressTriesPerHour)
	}
}

// startRealGateway starts a gateway with its own store over TLS and
// returns it and its operator key.
func startRealGateway(t *testing.T, f *mcpFix) (*realGateway, string) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "gateway.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	g, err := gateway.New(st, gateway.Options{Now: f.e.clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	if err := g.RegisterBundle(context.Background(), toolsBundle("apps", "read")); err != nil {
		t.Fatal(err)
	}
	op, _, err := g.CreateKey(context.Background(), "ops", []string{gateway.OperatorGrant})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewTLSServer(g.Handler())
	t.Cleanup(srv.Close)
	return &realGateway{g: g, srv: srv}, op
}

func linkOf(t *testing.T, g *realGateway) gateway.ConsoleLink {
	t.Helper()
	l, err := g.g.ConsoleLinkNow()
	if err != nil {
		t.Fatal(err)
	}
	if l == nil {
		return gateway.ConsoleLink{}
	}
	return *l
}

// Adding a workspace by hand gives its gateway the link at once.
func TestAddInstallPushesLink(t *testing.T) {
	f := newMCPFix(t)
	g, op := startRealGateway(t, f)
	id := f.admin.mustAddInstall("Home lab", g.srv.URL, op)
	if l := linkOf(t, g); l.CheckinURL != testPublicURL+checkinPath || l.ConsoleInstall != id {
		t.Fatalf("link after adding: %+v", l)
	}
}

// The sweep gives every gateway the link, ordered and hand-added; it
// leaves a hand-added gateway linked to another console alone but takes
// an ordered one back, and skips a gateway that checked in lately.
func TestSweepLinks(t *testing.T) {
	f := newMCPFix(t)
	e := f.e
	h := f.newHandGateway(t, "Home lab", "c", true)
	e.srv.SweepLinks(context.Background())
	for _, g := range []*realGateway{f.a, f.b, h} {
		if l := linkOf(t, g); l.CheckinURL != testPublicURL+checkinPath || l.ConsoleInstall != g.row {
			t.Fatalf("link of %s after the sweep: %+v", g.row, l)
		}
	}
	foreign := &gateway.ConsoleLink{CheckinURL: "https://other.example.test" + checkinPath, ConsoleInstall: strings.Repeat("d", 32)}
	for _, g := range []*realGateway{f.a, h} {
		if err := g.g.SetConsoleLink(foreign); err != nil {
			t.Fatal(err)
		}
	}
	e.srv.SweepLinks(context.Background())
	if l := linkOf(t, h); l != *foreign {
		t.Fatalf("the sweep took a hand-added gateway from another console: %+v", l)
	}
	if l := linkOf(t, f.a); l.ConsoleInstall != f.a.row {
		t.Fatalf("the sweep left an ordered server linked elsewhere: %+v", l)
	}
	// A recent check-in: the link works, so it is not asked.
	in, _ := e.store.Install(f.team, f.b.row)
	if err := e.store.recordCheckin(in.InstallID, "v1", e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	if err := f.b.g.SetConsoleLink(nil); err != nil {
		t.Fatal(err)
	}
	e.srv.SweepLinks(context.Background())
	if l := linkOf(t, f.b); l.CheckinURL != "" {
		t.Fatalf("a server that checked in lately was asked: %+v", l)
	}
}

// A gateway older than the link is skipped quietly: one read, no write,
// no warning.
func TestSweepLinksSkipsOldGateway(t *testing.T) {
	e, g, _ := checkinSetup(t)
	count := func() int {
		g.mu.Lock()
		defer g.mu.Unlock()
		n := 0
		for _, p := range g.paths {
			if p == "/api/admin/console-link" {
				n++
			}
		}
		return n
	}
	before := count()
	if before != 1 {
		t.Fatalf("adding asked the link %d times, want 1", before)
	}
	e.srv.SweepLinks(context.Background())
	if n := count(); n != before+1 {
		t.Fatalf("the sweep asked the link %d times, want 1", n-before)
	}
	if auditCount(t, e, "gateway_console_link_set") != 0 || strings.Contains(e.log.String(), "check in") {
		t.Fatalf("an old gateway was not skipped quietly:\n%s", e.log.String())
	}
}

// When the console cannot reach a workspace, a site admin reads when its
// server last checked in.
func TestCheckinShownWhenUnreachable(t *testing.T) {
	e, g, in := checkinSetup(t)
	if rec := e.sendCheckin(e.checkinOf(in), gwKeyA); rec.Code != http.StatusNoContent {
		t.Fatal(rec.Code)
	}
	g.srv.Close()
	e.clock.Advance(3 * time.Minute)
	r := httptest.NewRequest("GET", "/", nil)
	n := e.srv.reachNoteOf(r, &in, errUnreachableForTest)
	if !strings.Contains(n.Detail, "the server last checked in 3 minutes ago, running hatchyard v1.2.3") || n.Text != settingUpProblem {
		t.Fatalf("note %+v", n)
	}
}

var errUnreachableForTest = errors.New("dial tcp: connection refused")
