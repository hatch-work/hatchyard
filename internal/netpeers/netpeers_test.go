package netpeers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func hashFile(t *testing.T, token string) string {
	t.Helper()
	sum := sha256.Sum256([]byte(token))
	p := filepath.Join(t.TempDir(), "hash")
	if err := os.WriteFile(p, []byte(hex.EncodeToString(sum[:])+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func sample() Snapshot {
	return Snapshot{
		Workspace: "team-a", Enabled: true, PeopleReady: true,
		Devices:       []Device{{PublicKey: strings.Repeat("A", 43) + "=", Addr: netip.MustParseAddr("100.96.1.1"), Kind: KindConnector, Name: "Front office", Version: "v1.2.3"}},
		OfficeTargets: []OfficeTarget{{Connector: strings.Repeat("A", 43) + "=", Target: "erp.lan:8080", Name: "ERP"}},
		PrivateNames:  []string{"wiki.team-a.example.test"},
		Rev:           7,
	}
}

// Every field of every JSON type has an explicit snake_case tag.
func TestJSONTagsAreSnakeCase(t *testing.T) {
	snake := regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
	for _, v := range []any{Snapshot{}, Device{}, OfficeTarget{}, Info{}, Status{}} {
		typ := reflect.TypeOf(v)
		for i := 0; i < typ.NumField(); i++ {
			f := typ.Field(i)
			if !f.IsExported() {
				continue
			}
			tag := strings.Split(f.Tag.Get("json"), ",")[0]
			if !snake.MatchString(tag) {
				t.Errorf("%s.%s has json tag %q, want snake_case", typ.Name(), f.Name, tag)
			}
		}
	}
}

func TestPeersHandlerToken(t *testing.T) {
	good := hashFile(t, "s3cret")
	empty := filepath.Join(t.TempDir(), "empty")
	_ = os.WriteFile(empty, nil, 0o600)
	snap := func(context.Context) (Snapshot, error) { return sample(), nil }
	cases := []struct {
		name, file, auth string
		want             int
	}{
		{"right token", good, "Bearer s3cret", 200},
		{"wrong token", good, "Bearer nope", 403},
		{"no token", good, "", 403},
		{"empty bearer", good, "Bearer ", 403},
		{"basic", good, "Basic s3cret", 403},
		{"missing file", filepath.Join(t.TempDir(), "none"), "Bearer s3cret", 403},
		{"empty file", empty, "Bearer s3cret", 403},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, PeersPath, nil)
			if c.auth != "" {
				req.Header.Set("Authorization", c.auth)
			}
			rec := httptest.NewRecorder()
			PeersHandler(snap, c.file).ServeHTTP(rec, req)
			if rec.Code != c.want {
				t.Fatalf("code %d, want %d", rec.Code, c.want)
			}
			if c.want == 403 && strings.Contains(rec.Body.String(), "team-a") {
				t.Fatal("refused answer carries data")
			}
		})
	}
}

func TestPeersHandlerOnlyGET(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, PeersPath, nil)
	req.Header.Set("Authorization", "Bearer s3cret")
	rec := httptest.NewRecorder()
	PeersHandler(func(context.Context) (Snapshot, error) { return sample(), nil }, hashFile(t, "s3cret")).ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("code %d", rec.Code)
	}
}

func TestPeersHandlerSnapshotError(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, PeersPath, nil)
	req.Header.Set("Authorization", "Bearer s3cret")
	rec := httptest.NewRecorder()
	PeersHandler(func(context.Context) (Snapshot, error) { return Snapshot{}, errors.New("db down") }, hashFile(t, "s3cret")).ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), "db down") {
		t.Fatalf("code %d body %q", rec.Code, rec.Body.String())
	}
}

func TestPeersHandlerEmptyListsNotNull(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, PeersPath, nil)
	req.Header.Set("Authorization", "Bearer s3cret")
	rec := httptest.NewRecorder()
	PeersHandler(func(context.Context) (Snapshot, error) { return Snapshot{Workspace: "w"}, nil }, hashFile(t, "s3cret")).ServeHTTP(rec, req)
	body := rec.Body.String()
	for _, k := range []string{`"devices":[]`, `"office_targets":[]`, `"private_names":[]`} {
		if !strings.Contains(body, k) {
			t.Errorf("body %s lacks %s", body, k)
		}
	}
}

func TestHTTPSourceETag(t *testing.T) {
	var cur atomic.Value
	cur.Store(sample())
	var full, notMod atomic.Int32
	h := PeersHandler(func(context.Context) (Snapshot, error) { return cur.Load().(Snapshot), nil }, hashFile(t, "s3cret"))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code == http.StatusNotModified {
			notMod.Add(1)
		} else {
			full.Add(1)
		}
		for k, v := range rec.Header() {
			w.Header()[k] = v
		}
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
	}))
	defer srv.Close()

	src := &HTTPSource{BaseURL: srv.URL + "/", Token: "s3cret", Client: srv.Client()}
	ctx := context.Background()
	got, err := src.Snapshot(ctx)
	if err != nil || !reflect.DeepEqual(got, sample()) {
		t.Fatalf("first: %+v %v", got, err)
	}
	got, err = src.Snapshot(ctx)
	if err != nil || !reflect.DeepEqual(got, sample()) || notMod.Load() != 1 {
		t.Fatalf("second: %+v %v (304s %d)", got, err, notMod.Load())
	}
	next := sample()
	next.Enabled = false
	next.Rev = 8
	cur.Store(next)
	got, err = src.Snapshot(ctx)
	if err != nil || got.Enabled || got.Rev != 8 || full.Load() != 2 {
		t.Fatalf("after change: %+v %v (full %d)", got, err, full.Load())
	}
}

func TestHTTPSourceRefusals(t *testing.T) {
	srv := httptest.NewServer(PeersHandler(func(context.Context) (Snapshot, error) { return sample(), nil }, hashFile(t, "s3cret")))
	defer srv.Close()
	_, err := (&HTTPSource{BaseURL: srv.URL, Token: "wrong", Client: srv.Client()}).Snapshot(context.Background())
	var se *StatusError
	if !errors.As(err, &se) || se.Code != 403 {
		t.Fatalf("wrong token: %v", err)
	}
	if _, err := (&HTTPSource{BaseURL: srv.URL, Client: srv.Client()}).Snapshot(context.Background()); err == nil {
		t.Fatal("no token was sent anyway")
	}
}

func TestHTTPSource304WithoutEarlierAnswer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNotModified) }))
	defer srv.Close()
	if _, err := (&HTTPSource{BaseURL: srv.URL, Token: "t", Client: srv.Client()}).Snapshot(context.Background()); err == nil {
		t.Fatal("a 304 with nothing kept gave a snapshot")
	}
}

func TestHTTPSourceTooLarge(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"workspace":"` + strings.Repeat("a", MaxBody) + `"}`))
	}))
	defer srv.Close()
	if _, err := (&HTTPSource{BaseURL: srv.URL, Token: "t", Client: srv.Client()}).Snapshot(context.Background()); err == nil {
		t.Fatal("a too-large answer was taken")
	}
}

func allowFrom(addr string, ws string) func(netip.AddrPort, string) bool {
	return func(remote netip.AddrPort, w string) bool { return remote.Addr().String() == addr && w == ws }
}

func TestInfoHandler(t *testing.T) {
	in := Info{PublicKey: "k", Range: netip.MustParsePrefix("100.96.1.0/24"), Endpoint: "connect.team-a.example.test"}
	info := func(ws string) (Info, error) {
		if ws != "team-a" {
			return Info{}, errors.New("unknown")
		}
		return in, nil
	}
	cases := []struct {
		name, target, remote string
		allowed              func(netip.AddrPort, string) bool
		want                 int
	}{
		{"allowed", "/x?ws=team-a", "192.0.2.5:4000", allowFrom("192.0.2.5", "team-a"), 200},
		{"other workspace", "/x?ws=team-b", "192.0.2.5:4000", allowFrom("192.0.2.5", "team-a"), 403},
		{"other caller", "/x?ws=team-a", "192.0.2.6:4000", allowFrom("192.0.2.5", "team-a"), 403},
		{"no ws", "/x", "192.0.2.5:4000", func(netip.AddrPort, string) bool { return true }, 403},
		{"nil allowed", "/x?ws=team-a", "192.0.2.5:4000", nil, 403},
		{"bad remote", "/x?ws=team-a", "pipe", func(netip.AddrPort, string) bool { return true }, 403},
		{"info error", "/x?ws=team-c", "192.0.2.5:4000", func(netip.AddrPort, string) bool { return true }, 503},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, c.target, nil)
			req.RemoteAddr = c.remote
			rec := httptest.NewRecorder()
			InfoHandler(info, c.allowed).ServeHTTP(rec, req)
			if rec.Code != c.want {
				t.Fatalf("code %d, want %d", rec.Code, c.want)
			}
		})
	}
}

func TestStatusHandlerOnlyGET(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/x?ws=a", nil)
	rec := httptest.NewRecorder()
	StatusHandler(func(string) ([]Status, error) { return nil, nil }, func(netip.AddrPort, string) bool { return true }).ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("code %d", rec.Code)
	}
}

func TestTunnelClient(t *testing.T) {
	seen := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	in := Info{PublicKey: "k", Range: netip.MustParsePrefix("100.96.1.0/24"), Endpoint: "connect.team-a.example.test"}
	st := []Status{{Name: "Front office", Address: "100.96.1.1", Workspace: "team-a", Kind: KindConnector, Connected: true, Transport: "fast path", LastSeen: &seen, RxBytes: 1, TxBytes: 2, Version: "v1"}}
	allow := func(remote netip.AddrPort, ws string) bool { return remote.Addr().IsLoopback() && ws == "team-a" }
	mux := http.NewServeMux()
	mux.Handle(InfoPath, InfoHandler(func(string) (Info, error) { return in, nil }, allow))
	mux.Handle(StatusPath, StatusHandler(func(string) ([]Status, error) { return st, nil }, allow))
	srv := httptest.NewServer(mux)
	defer srv.Close()
	c := &TunnelClient{BaseURL: srv.URL, Client: srv.Client()}
	ctx := context.Background()
	gotInfo, err := c.Info(ctx, "team-a")
	if err != nil || gotInfo != in {
		t.Fatalf("info %+v %v", gotInfo, err)
	}
	gotSt, err := c.Status(ctx, "team-a")
	if err != nil || len(gotSt) != 1 || !gotSt[0].LastSeen.Equal(seen) || gotSt[0].Transport != "fast path" {
		t.Fatalf("status %+v %v", gotSt, err)
	}
	if _, err := c.Info(ctx, "team-b"); err == nil {
		t.Fatal("another workspace's info was given")
	}
	if _, err := c.Status(ctx, ""); err == nil {
		t.Fatal("no workspace was accepted")
	}
}

// Status mirrors the tunnel's DeviceStatus JSON; this pins the field names
// the tunnel writes.
func TestStatusJSONNames(t *testing.T) {
	raw := `{"name":"n","address":"100.96.1.2","workspace":"w","kind":"person","connected":true,"transport":"fallback","last_seen":"2026-12-14T10:00:00Z","rx_bytes":3,"tx_bytes":4,"version":"v"}`
	var s Status
	if err := json.Unmarshal([]byte(raw), &s); err != nil {
		t.Fatal(err)
	}
	if s.Name != "n" || s.Address != "100.96.1.2" || s.Workspace != "w" || s.Kind != "person" || !s.Connected ||
		s.Transport != "fallback" || s.LastSeen == nil || s.RxBytes != 3 || s.TxBytes != 4 || s.Version != "v" {
		t.Fatalf("%+v", s)
	}
}
