package oidckeys

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"strings"
	"sync"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"

	"github.com/hatch-work/hatchyard/internal/seal"
)

// memStore is an in-memory KeyStore that enforces the forward-only rule and
// can be told to fail writes.
type memStore struct {
	mu    sync.Mutex
	rows  map[string]Sealed
	fail  int // fail this many writes...
	skip  int // ...after letting this many through
	saves int
}

func newMemStore() *memStore { return &memStore{rows: map[string]Sealed{}} }

func (m *memStore) Load(context.Context) ([]Sealed, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Sealed
	for _, r := range m.rows {
		r.Sealed = bytes.Clone(r.Sealed)
		out = append(out, r)
	}
	return out, nil
}

func (m *memStore) Save(ctx context.Context, k Sealed) error { return m.SaveAll(ctx, k) }

func (m *memStore) SaveAll(_ context.Context, rows ...Sealed) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail > 0 {
		if m.skip > 0 {
			m.skip--
		} else {
			m.fail--
			return errors.New("store is down")
		}
	}
	for _, r := range rows {
		if prev, ok := m.rows[r.KID]; ok {
			if err := CheckUpdate(prev, r); err != nil {
				return err
			}
		}
	}
	for _, r := range rows {
		r.Sealed = bytes.Clone(r.Sealed)
		m.rows[r.KID] = r
	}
	m.saves++
	return nil
}

func (m *memStore) Prune(_ context.Context, before time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for kid, r := range m.rows {
		retiredGone := !r.RetiredAt.IsZero() && !r.UnpublishAt.After(before)
		stalePending := r.RetiredAt.IsZero() && r.ActivatedAt.IsZero() && r.CreatedAt.Before(before)
		if stalePending {
			r.RetiredAt, r.UnpublishAt = before, before
		}
		if retiredGone || stalePending {
			r.PublicJWK, r.Sealed = nil, nil
			m.rows[kid] = r
		}
	}
	return nil
}

func (m *memStore) row(kid string) Sealed {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.rows[kid]
}

func (m *memStore) put(r Sealed) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rows[r.KID] = r
}

func testSealer(t *testing.T, b byte) Sealer {
	t.Helper()
	s, err := seal.New(bytes.Repeat([]byte{b}, seal.KeyLen))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

var (
	t0  = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ctx = context.Background()
)

type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *clock) Set(t time.Time)     { c.mu.Lock(); c.now = t; c.mu.Unlock() }
func (c *clock) Add(d time.Duration) { c.Set(c.Now().Add(d)) }

type fixture struct {
	st *memStore
	c  *clock
	s  Sealer
}

func newFixture(t *testing.T) *fixture {
	return &fixture{st: newMemStore(), c: &clock{now: t0}, s: testSealer(t, 7)}
}

func (f *fixture) keys(t *testing.T) *Keys {
	t.Helper()
	k, err := New(ctx, f.st, f.s, Options{Now: f.c.Now})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return k
}

func jwksKIDs(t *testing.T, k *Keys) []string {
	t.Helper()
	var set jose.JSONWebKeySet
	if err := json.Unmarshal(k.JWKS(), &set); err != nil {
		t.Fatalf("JWKS does not parse: %v", err)
	}
	var kids []string
	for _, key := range set.Keys {
		kids = append(kids, key.KeyID)
	}
	return kids
}

func signedKID(t *testing.T, k *Keys) string {
	t.Helper()
	tok, err := k.Sign(map[string]string{"sub": "1"})
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	obj, err := jose.ParseSignedCompact(tok, []jose.SignatureAlgorithm{jose.ES256})
	if err != nil {
		t.Fatal(err)
	}
	return obj.Signatures[0].Header.KeyID
}

func TestFirstStartGeneratesAndPersists(t *testing.T) {
	f := newFixture(t)
	k := f.keys(t)
	cur := k.Current()
	row, ok := f.st.rows[cur.KID]
	if cur.KID == "" || !ok {
		t.Fatal("key was not made and saved")
	}
	if !row.ActivatedAt.Equal(t0) || !row.RetiredAt.IsZero() {
		t.Fatal("unexpected row times")
	}
	if bytes.Contains(row.PublicJWK, []byte(`"d"`)) {
		t.Fatal("stored public JWK holds a private field")
	}
	if len(k.Warnings()) != 0 {
		t.Fatalf("warnings on first start: %v", k.Warnings())
	}
}

func TestReloadKeepsSameKID(t *testing.T) {
	f := newFixture(t)
	first := f.keys(t)
	f.c.Add(time.Hour)
	again := f.keys(t)
	if first.Current().KID != again.Current().KID || !first.st.current.sk.priv.Equal(again.st.current.sk.priv) {
		t.Fatal("reload gave a different key")
	}
	if len(f.st.rows) != 1 {
		t.Fatalf("reload saved extra keys: %d", len(f.st.rows))
	}
}

func TestJWKSHasNoPrivateFields(t *testing.T) {
	f := newFixture(t)
	k := f.keys(t)
	f.c.Add(time.Minute)
	if err := k.Rotate(ctx); err != nil {
		t.Fatal(err)
	}
	f.c.Set(t0.Add(DefaultMaxAge - DefaultPrePublish + time.Minute))
	if _, err := k.RotateIfDue(ctx); err != nil { // adds a pending key
		t.Fatal(err)
	}
	f.c.Set(t0.Add(2 * time.Minute)) // old key still published
	var raw struct {
		Keys []map[string]any `json:"keys"`
	}
	if err := json.Unmarshal(k.JWKS(), &raw); err != nil {
		t.Fatal(err)
	}
	if len(raw.Keys) != 3 {
		t.Fatalf("want current, pending and retired, got %d", len(raw.Keys))
	}
	for _, key := range raw.Keys {
		for _, fld := range []string{"d", "p", "q", "dp", "dq", "qi", "k"} {
			if _, ok := key[fld]; ok {
				t.Fatalf("JWKS holds private field %q", fld)
			}
		}
		if key["kty"] != "EC" || key["crv"] != "P-256" || key["alg"] != "ES256" || key["use"] != "sig" {
			t.Fatalf("unexpected key fields: %v", key)
		}
	}
}

func TestSignVerifiesAgainstJWKS(t *testing.T) {
	f := newFixture(t)
	k := f.keys(t)
	tok, err := k.Sign(map[string]any{"iss": "https://example.com", "sub": "42"})
	if err != nil {
		t.Fatal(err)
	}
	obj, err := jose.ParseSignedCompact(tok, []jose.SignatureAlgorithm{jose.ES256})
	if err != nil {
		t.Fatal(err)
	}
	h := obj.Signatures[0].Header
	if h.KeyID != k.Current().KID || h.Algorithm != "ES256" || h.ExtraHeaders["typ"] != "JWT" {
		t.Fatalf("bad header: kid=%q alg=%q typ=%v", h.KeyID, h.Algorithm, h.ExtraHeaders["typ"])
	}
	var set jose.JSONWebKeySet
	if err := json.Unmarshal(k.JWKS(), &set); err != nil {
		t.Fatal(err)
	}
	keys := set.Key(h.KeyID)
	if len(keys) != 1 {
		t.Fatal("kid not in JWKS")
	}
	payload, err := obj.Verify(keys[0])
	if err != nil || !strings.Contains(string(payload), `"sub":"42"`) {
		t.Fatalf("verify: %s %v", payload, err)
	}
	tok2, err := k.Sign([]byte(`{"a":1}`))
	if err != nil {
		t.Fatal(err)
	}
	obj2, _ := jose.ParseSignedCompact(tok2, []jose.SignatureAlgorithm{jose.ES256})
	if p, err := obj2.Verify(keys[0]); err != nil || string(p) != `{"a":1}` {
		t.Fatalf("raw payload: %s %v", p, err)
	}
}

// I1: nothing exported prints the private key.
func TestNothingExportedLeaksPrivateKey(t *testing.T) {
	f := newFixture(t)
	k := f.keys(t)
	f.c.Set(t0.Add(DefaultMaxAge - DefaultPrePublish))
	if _, err := k.RotateIfDue(ctx); err != nil {
		t.Fatal(err)
	}
	var secrets []string
	for _, e := range []entry{k.st.current, *k.st.pending} {
		raw, err := e.sk.priv.Bytes()
		if err != nil {
			t.Fatalf("private key bytes: %v", err)
		}
		d := new(big.Int).SetBytes(raw)
		secrets = append(secrets, d.String(), d.Text(16),
			base64.RawURLEncoding.EncodeToString(d.Bytes()), base64.StdEncoding.EncodeToString(d.Bytes()))
	}
	pend, _ := k.Pending()
	values := map[string]any{"keys": k, "current": k.Current(), "pending": pend, "warnings": k.Warnings()}

	var outs []string
	for name, v := range values {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("json %s: %v", name, err)
		}
		outs = append(outs, string(b), fmt.Sprintf("%v", v), fmt.Sprintf("%+v", v), fmt.Sprintf("%#v", v))
		var jb, tb bytes.Buffer
		slog.New(slog.NewJSONHandler(&jb, nil)).Info("x", name, v)
		slog.New(slog.NewTextHandler(&tb, nil)).Info("x", name, v)
		outs = append(outs, jb.String(), tb.String())
	}
	for _, out := range outs {
		for _, s := range secrets {
			if strings.Contains(out, s) {
				t.Fatalf("private key printed: %.80s", out)
			}
		}
	}
}

func TestRotateKeepsOldForKeepAfter(t *testing.T) {
	f := newFixture(t)
	k := f.keys(t)
	oldKID := k.Current().KID
	oldTok, _ := k.Sign(map[string]any{"sub": "1"})

	rot := t0.Add(time.Hour)
	f.c.Set(rot)
	if err := k.Rotate(ctx); err != nil {
		t.Fatal(err)
	}
	newKID := k.Current().KID
	if newKID == oldKID || signedKID(t, k) != newKID {
		t.Fatal("rotate did not change the signing key")
	}
	if got := jwksKIDs(t, k); len(got) != 2 || got[0] != newKID || got[1] != oldKID {
		t.Fatalf("after rotate: %v", got)
	}
	var set jose.JSONWebKeySet
	_ = json.Unmarshal(k.JWKS(), &set)
	obj, _ := jose.ParseSignedCompact(oldTok, []jose.SignatureAlgorithm{jose.ES256})
	if _, err := obj.Verify(set.Key(oldKID)[0]); err != nil {
		t.Fatalf("old token: %v", err)
	}
	f.c.Set(rot.Add(23 * time.Hour))
	if got := jwksKIDs(t, k); len(got) != 2 {
		t.Fatalf("old key gone before 24h: %v", got)
	}
	if got := jwksKIDs(t, f.keys(t)); len(got) != 2 {
		t.Fatalf("reload inside KeepAfter: %v", got)
	}
	f.c.Set(rot.Add(24 * time.Hour))
	if got := jwksKIDs(t, k); len(got) != 1 || got[0] != newKID {
		t.Fatalf("after 24h: %v", got)
	}
	if got := jwksKIDs(t, f.keys(t)); len(got) != 1 || got[0] != newKID {
		t.Fatalf("reload after 24h: %v", got)
	}
}

func TestPendingIsPublishedButDoesNotSign(t *testing.T) {
	f := newFixture(t)
	k := f.keys(t)
	curKID := k.Current().KID

	f.c.Set(t0.Add(DefaultMaxAge - DefaultPrePublish - time.Second))
	if rotated, err := k.RotateIfDue(ctx); err != nil || rotated {
		t.Fatalf("early: %v %v", rotated, err)
	}
	if _, ok := k.Pending(); ok {
		t.Fatal("pending key made too early")
	}
	pre := t0.Add(DefaultMaxAge - DefaultPrePublish)
	f.c.Set(pre)
	if rotated, err := k.RotateIfDue(ctx); err != nil || rotated {
		t.Fatalf("pre-publish: %v %v", rotated, err)
	}
	p, ok := k.Pending()
	if !ok || !p.ActivatedAt.IsZero() || !p.CreatedAt.Equal(pre) {
		t.Fatal("no pending key, or wrong times")
	}
	if _, saved := f.st.rows[p.KID]; !saved {
		t.Fatal("pending key not saved")
	}
	if got := jwksKIDs(t, k); len(got) != 2 || got[0] != curKID || got[1] != p.KID {
		t.Fatalf("JWKS with pending: %v", got)
	}
	if signedKID(t, k) != curKID {
		t.Fatal("signed with the pending key")
	}
	f.c.Add(time.Hour)
	_, _ = k.RotateIfDue(ctx)
	if p2, _ := k.Pending(); p2.KID != p.KID || len(f.st.rows) != 2 {
		t.Fatal("second pending key made")
	}
}

func TestActivationAtMaxAgeAndKeepAfter(t *testing.T) {
	f := newFixture(t)
	k := f.keys(t)
	oldKID := k.Current().KID
	f.c.Set(t0.Add(DefaultMaxAge - DefaultPrePublish))
	if _, err := k.RotateIfDue(ctx); err != nil {
		t.Fatal(err)
	}
	p, _ := k.Pending()

	due := t0.Add(DefaultMaxAge)
	f.c.Set(due.Add(-time.Second))
	if rotated, err := k.RotateIfDue(ctx); err != nil || rotated {
		t.Fatalf("rotated before MaxAge: %v %v", rotated, err)
	}
	f.c.Set(due)
	if rotated, err := k.RotateIfDue(ctx); err != nil || !rotated {
		t.Fatalf("did not rotate at MaxAge: %v %v", rotated, err)
	}
	if k.Current().KID != p.KID || signedKID(t, k) != p.KID {
		t.Fatal("the pending key did not become current")
	}
	if _, ok := k.Pending(); ok {
		t.Fatal("pending key still set after activation")
	}
	old := f.st.row(oldKID)
	if !old.RetiredAt.Equal(due) || !old.UnpublishAt.Equal(due.Add(DefaultKeepAfter)) {
		t.Fatal("old key retired with the wrong times")
	}
	f.c.Set(due.Add(23 * time.Hour))
	if got := jwksKIDs(t, k); len(got) != 2 || got[1] != oldKID {
		t.Fatalf("old key gone before 24h: %v", got)
	}
	f.c.Set(due.Add(24 * time.Hour))
	if got := jwksKIDs(t, k); len(got) != 1 || got[0] != p.KID {
		t.Fatalf("old key still published at 24h: %v", got)
	}
	if _, err := k.RotateIfDue(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok := k.Pending(); ok {
		t.Fatal("pending key made for a fresh key")
	}
}

// I3: a late sweep makes a pending key and waits PrePublish before it signs.
func TestLateSweepStillPrePublishes(t *testing.T) {
	f := newFixture(t)
	oldKID := f.keys(t).Current().KID
	late := t0.Add(DefaultMaxAge + 3*24*time.Hour) // no sweep ran in the window
	f.c.Set(late)
	k := f.keys(t) // restart
	rotated, err := k.RotateIfDue(ctx)
	if err != nil || rotated || k.Current().KID != oldKID {
		t.Fatalf("signed with an unpublished key: %v %v", rotated, err)
	}
	p, ok := k.Pending()
	if !ok || !p.CreatedAt.Equal(late) {
		t.Fatal("no pending key made late")
	}
	f.c.Set(late.Add(DefaultPrePublish - time.Second))
	if rotated, _ := k.RotateIfDue(ctx); rotated {
		t.Fatal("activated before PrePublish passed")
	}
	f.c.Set(late.Add(DefaultPrePublish))
	if rotated, err := k.RotateIfDue(ctx); err != nil || !rotated || k.Current().KID != p.KID {
		t.Fatalf("did not activate after PrePublish: %v %v", rotated, err)
	}
	if got := jwksKIDs(t, k); len(got) != 2 || got[1] != oldKID {
		t.Fatalf("old key should stay for KeepAfter: %v", got)
	}
}

func TestReloadWhilePending(t *testing.T) {
	f := newFixture(t)
	k := f.keys(t)
	f.c.Set(t0.Add(time.Hour))
	if err := k.Rotate(ctx); err != nil {
		t.Fatal(err)
	}
	f.c.Add(time.Minute)
	if err := k.Rotate(ctx); err != nil {
		t.Fatal(err)
	}
	base := k.Current().ActivatedAt
	f.c.Set(base.Add(DefaultMaxAge - DefaultPrePublish))
	if _, err := k.RotateIfDue(ctx); err != nil {
		t.Fatal(err)
	}
	f.c.Set(base.Add(2 * time.Hour)) // retired keys still inside KeepAfter
	want := jwksKIDs(t, k)
	if len(want) != 4 {
		t.Fatalf("want current + pending + 2 retired, got %v", want)
	}
	r := f.keys(t)
	if got := jwksKIDs(t, r); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("reload changed JWKS:\n got %v\nwant %v", got, want)
	}
	if err := k.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	if got := jwksKIDs(t, k); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("Reload changed JWKS: %v", got)
	}
	kp, _ := k.Pending()
	rp, ok := r.Pending()
	if !ok || rp.KID != kp.KID || r.Current().KID != k.Current().KID {
		t.Fatal("reload lost the pending or current key")
	}
	f.c.Set(base.Add(DefaultMaxAge))
	if rotated, err := r.RotateIfDue(ctx); err != nil || !rotated || signedKID(t, r) != kp.KID {
		t.Fatalf("reloaded pending key did not activate: %v %v", rotated, err)
	}
}

func TestRotateUsesPendingAndRetireNowDropsIt(t *testing.T) {
	f := newFixture(t)
	k := f.keys(t)
	f.c.Set(t0.Add(DefaultMaxAge - DefaultPrePublish))
	_, _ = k.RotateIfDue(ctx)
	p, _ := k.Pending()
	f.c.Add(time.Minute)
	if err := k.Rotate(ctx); err != nil || k.Current().KID != p.KID {
		t.Fatalf("manual Rotate did not use the pending key: %v", err)
	}

	g := newFixture(t)
	k2 := g.keys(t)
	oldKID := k2.Current().KID
	g.c.Set(t0.Add(DefaultMaxAge - DefaultPrePublish))
	_, _ = k2.RotateIfDue(ctx)
	p2, _ := k2.Pending()
	if err := k2.RetireNow(ctx); err != nil {
		t.Fatal(err)
	}
	cur := k2.Current().KID
	if cur == oldKID || cur == p2.KID {
		t.Fatal("RetireNow reused an existing key")
	}
	if got := jwksKIDs(t, k2); len(got) != 1 || got[0] != cur {
		t.Fatalf("after RetireNow: %v", got)
	}
	if got := jwksKIDs(t, g.keys(t)); len(got) != 1 || got[0] != cur {
		t.Fatalf("reload after RetireNow: %v", got)
	}
}

func TestSaveErrorChangesNothing(t *testing.T) {
	f := newFixture(t)
	k := f.keys(t)
	before, beforeJWKS := k.Current().KID, k.JWKS()
	rows := len(f.st.rows)

	f.st.fail = 1
	f.c.Add(time.Hour)
	if err := k.Rotate(ctx); err == nil || !strings.Contains(err.Error(), "store is down") {
		t.Fatalf("want store error, got %v", err)
	}
	f.c.Set(t0.Add(DefaultMaxAge - DefaultPrePublish))
	f.st.fail = 1
	if _, err := k.RotateIfDue(ctx); err == nil {
		t.Fatal("pending save error ignored")
	}
	if _, ok := k.Pending(); ok {
		t.Fatal("pending key kept after a failed save")
	}
	if k.Current().KID != before || !bytes.Equal(k.JWKS(), beforeJWKS) || len(f.st.rows) != rows {
		t.Fatal("a failed save changed something")
	}
	if signedKID(t, k) != before {
		t.Fatal("a failed Rotate stopped signing")
	}
	st := newMemStore()
	st.fail = 1
	if _, err := New(ctx, st, testSealer(t, 7), Options{}); err == nil {
		t.Fatal("New ignored a failed save")
	}
}

// I2: a failed RetireNow saves nothing and stops signing until a retry works.
func TestFailedRetireNowStopsSigning(t *testing.T) {
	f := newFixture(t)
	k := f.keys(t)
	oldKID := k.Current().KID
	f.c.Set(t0.Add(DefaultMaxAge - DefaultPrePublish))
	_, _ = k.RotateIfDue(ctx)
	p, _ := k.Pending()
	rows := len(f.st.rows)

	f.st.fail = 2 // the mark and the replacement
	if err := k.RetireNow(ctx); !errors.Is(err, ErrCompromised) || !strings.Contains(err.Error(), "mark key compromised") {
		t.Fatalf("want ErrCompromised joined with the mark error, got %v", err)
	}
	if len(f.st.rows) != rows || !f.st.row(oldKID).RetiredAt.IsZero() || !f.st.row(p.KID).RetiredAt.IsZero() {
		t.Fatal("a failed RetireNow saved part of the change")
	}
	if _, err := k.Sign(map[string]int{"a": 1}); !errors.Is(err, ErrCompromised) {
		t.Fatalf("signed with a compromised key: %v", err)
	}
	if got := jwksKIDs(t, k); len(got) != 0 {
		t.Fatalf("compromised or pending key published: %v", got)
	}
	if err := k.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := k.Sign(map[string]int{"a": 1}); !errors.Is(err, ErrCompromised) {
		t.Fatal("Reload unblocked a compromised key")
	}
	if err := k.RetireNow(ctx); err != nil {
		t.Fatal(err)
	}
	cur := signedKID(t, k)
	if cur == oldKID || cur == p.KID {
		t.Fatal("retry did not make a fresh key")
	}
	if got := jwksKIDs(t, f.keys(t)); len(got) != 1 || got[0] != cur {
		t.Fatalf("after retry: %v", got)
	}
}

// N1: after a failed RetireNow, the next sweep or Rotate replaces the key the
// RetireNow way, never by promoting the pending key.
func TestRotationAfterFailedRetireNowRetires(t *testing.T) {
	for _, name := range []string{"RotateIfDue", "Rotate"} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			k := f.keys(t)
			oldKID := k.Current().KID
			f.c.Set(t0.Add(DefaultMaxAge - DefaultPrePublish))
			_, _ = k.RotateIfDue(ctx)
			p, _ := k.Pending()
			f.st.fail = 2
			_ = k.RetireNow(ctx)

			f.c.Set(t0.Add(DefaultMaxAge + time.Hour)) // past due, pending published long enough
			f.st.fail = 1
			var err error
			if name == "RotateIfDue" {
				_, err = k.RotateIfDue(ctx)
			} else {
				err = k.Rotate(ctx)
			}
			if !errors.Is(err, ErrCompromised) {
				t.Fatalf("failed replacement: want ErrCompromised, got %v", err)
			}
			if _, err := k.Sign(map[string]int{"a": 1}); !errors.Is(err, ErrCompromised) {
				t.Fatal("block lifted by a failed rotation")
			}
			if name == "RotateIfDue" {
				_, err = k.RotateIfDue(ctx)
			} else {
				err = k.Rotate(ctx)
			}
			if err != nil {
				t.Fatal(err)
			}
			cur := signedKID(t, k)
			if cur == oldKID || cur == p.KID {
				t.Fatal("signed with the compromised or the old pending key")
			}
			for _, kk := range []*Keys{k, f.keys(t)} {
				if got := jwksKIDs(t, kk); len(got) != 1 || got[0] != cur {
					t.Fatalf("old or pending key still published: %v", got)
				}
			}
		})
	}
}

// N3: the block survives a restart when only the mark was saved.
func TestCompromiseMarkSurvivesRestart(t *testing.T) {
	f := newFixture(t)
	k := f.keys(t)
	oldKID := k.Current().KID
	f.c.Add(time.Hour)
	f.st.fail, f.st.skip = 1, 1 // the mark saves, the replacement fails
	if err := k.RetireNow(ctx); !errors.Is(err, ErrCompromised) {
		t.Fatalf("want ErrCompromised, got %v", err)
	}
	if r := f.st.row(oldKID); !r.UnpublishAt.Equal(f.c.Now()) || !r.RetiredAt.IsZero() {
		t.Fatal("compromise mark not saved")
	}
	r := f.keys(t) // restart
	if _, err := r.Sign(map[string]int{"a": 1}); !errors.Is(err, ErrCompromised) {
		t.Fatalf("restart signs with a compromised key: %v", err)
	}
	if got := jwksKIDs(t, r); len(got) != 0 {
		t.Fatalf("restart publishes a compromised key: %v", got)
	}
	if rotated, err := r.RotateIfDue(ctx); err != nil || !rotated {
		t.Fatalf("sweep did not replace the key: %v %v", rotated, err)
	}
	if cur := signedKID(t, r); cur == oldKID {
		t.Fatal("still the compromised key")
	}
	if got := jwksKIDs(t, r); len(got) != 1 {
		t.Fatalf("after replacement: %v", got)
	}
}

// I4: a RetireNow from another process reaches the console on Reload, and the
// console's stale view cannot undo it.
func TestRetireNowFromCLIReachesConsole(t *testing.T) {
	f := newFixture(t)
	console := f.keys(t)
	oldKID := console.Current().KID
	f.c.Add(time.Hour)

	cli := f.keys(t)
	if err := cli.RetireNow(ctx); err != nil {
		t.Fatal(err)
	}
	newKID := cli.Current().KID

	// Before its reload the console tries a rotation: the store refuses to
	// bring the retired key back.
	if err := console.Rotate(ctx); !errors.Is(err, ErrStaleUpdate) {
		t.Fatalf("want ErrStaleUpdate, got %v", err)
	}
	if r := f.st.row(oldKID); !r.UnpublishAt.Equal(r.RetiredAt) {
		t.Fatal("console extended a retired key")
	}
	if err := console.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	if signedKID(t, console) != newKID {
		t.Fatal("console did not pick up the new key")
	}
	if got := jwksKIDs(t, console); len(got) != 1 || got[0] != newKID {
		t.Fatalf("console still publishes the retired key: %v", got)
	}
}

func TestCheckUpdate(t *testing.T) {
	retired := Sealed{KID: "a", ActivatedAt: t0, RetiredAt: t0.Add(time.Hour), UnpublishAt: t0.Add(time.Hour)}
	bad := []Sealed{
		{KID: "a", ActivatedAt: t0}, // un-retire
		{KID: "a", ActivatedAt: t0, RetiredAt: t0.Add(2 * time.Hour), UnpublishAt: t0.Add(time.Hour)},                // later retire
		{KID: "a", ActivatedAt: t0, RetiredAt: t0.Add(time.Hour), UnpublishAt: t0.Add(25 * time.Hour)},               // extend
		{KID: "a", ActivatedAt: t0, RetiredAt: t0.Add(time.Hour), UnpublishAt: t0.Add(time.Hour), Sealed: []byte{1}}, // key change
	}
	for i, n := range bad {
		if err := CheckUpdate(retired, n); !errors.Is(err, ErrStaleUpdate) {
			t.Errorf("case %d: want ErrStaleUpdate, got %v", i, err)
		}
	}
	if err := CheckUpdate(Sealed{KID: "a", ActivatedAt: t0}, Sealed{KID: "a"}); !errors.Is(err, ErrStaleUpdate) {
		t.Error("made an active key pending again")
	}
	marked := Sealed{KID: "a", ActivatedAt: t0, UnpublishAt: t0.Add(time.Hour)}
	if err := CheckUpdate(marked, Sealed{KID: "a", ActivatedAt: t0}); !errors.Is(err, ErrStaleUpdate) {
		t.Error("cleared a compromise mark")
	}
	if err := CheckUpdate(marked, Sealed{KID: "a", ActivatedAt: t0, RetiredAt: t0.Add(2 * time.Hour), UnpublishAt: t0.Add(25 * time.Hour)}); !errors.Is(err, ErrStaleUpdate) {
		t.Error("extended a compromise mark")
	}
	if err := CheckUpdate(retired, retired); err != nil {
		t.Errorf("same row refused: %v", err)
	}
	shorter := retired
	shorter.UnpublishAt = retired.RetiredAt.Add(-time.Minute)
	if err := CheckUpdate(retired, shorter); err != nil {
		t.Errorf("shortening refused: %v", err)
	}
}

// I5: with ReplaceUnopenable a key that cannot be opened is replaced, with a
// warning; its public half stays published for KeepAfter.
func TestWrongMasterKeyMeansNewKey(t *testing.T) {
	f := newFixture(t)
	k := f.keys(t)
	oldKID := k.Current().KID
	f.c.Set(t0.Add(DefaultMaxAge - DefaultPrePublish))
	_, _ = k.RotateIfDue(ctx)
	p, _ := k.Pending()
	f.c.Add(time.Hour)

	other, err := New(ctx, f.st, testSealer(t, 9), Options{Now: f.c.Now, ReplaceUnopenable: true})
	if err != nil {
		t.Fatalf("New with a lost master key: %v", err)
	}
	w := strings.Join(other.Warnings(), "\n")
	if !strings.Contains(w, oldKID) || !strings.Contains(w, p.KID) {
		t.Fatalf("warnings do not name the keys: %q", w)
	}
	cur := signedKID(t, other)
	if cur == oldKID || cur == p.KID {
		t.Fatal("signed with an unopenable key")
	}
	if got := jwksKIDs(t, other); len(got) != 2 || got[0] != cur || got[1] != oldKID {
		t.Fatalf("want new key and the old public key: %v", got)
	}
	if r := f.st.row(oldKID); !r.UnpublishAt.Equal(f.c.Now().Add(DefaultKeepAfter)) {
		t.Fatal("unopenable current key not retired with KeepAfter")
	}
	if r := f.st.row(p.KID); r.RetiredAt.IsZero() {
		t.Fatal("unopenable pending key not dropped in the store")
	}
	if err := other.Reload(ctx); err != nil || len(other.Warnings()) != 0 {
		t.Fatalf("repairs not saved: %v %v", err, other.Warnings())
	}
}

// N2: without the opt-in, New fails closed and says what to do.
func TestNewWithoutOptInFailsClosed(t *testing.T) {
	f := newFixture(t)
	kid := f.keys(t).Current().KID
	before := len(f.st.rows)
	_, err := New(ctx, f.st, testSealer(t, 9), Options{Now: f.c.Now})
	if !errors.Is(err, ErrOpenKey) || !strings.Contains(err.Error(), "check the master key; if it is lost, run `hatchyard console oidc rotate --now`") {
		t.Fatalf("want ErrOpenKey with the remedy, got %v", err)
	}
	if len(f.st.rows) != before || !f.st.row(kid).RetiredAt.IsZero() {
		t.Fatal("New without the opt-in changed the store")
	}
}

// N2: two processes with different master keys must not churn the keys.
func TestTwoMasterKeysDoNotFlap(t *testing.T) {
	f := newFixture(t)
	a := f.keys(t)
	f.c.Add(time.Minute)
	b, err := New(ctx, f.st, testSealer(t, 9), Options{Now: f.c.Now, ReplaceUnopenable: true})
	if err != nil {
		t.Fatal(err)
	}
	aKID, bKID := a.Current().KID, b.Current().KID
	rows := len(f.st.rows)
	for range 5 {
		f.c.Add(time.Minute)
		if err := a.Reload(ctx); !errors.Is(err, ErrOpenKey) {
			t.Fatalf("a: want ErrOpenKey, got %v", err)
		}
		if err := b.Reload(ctx); err != nil {
			t.Fatalf("b: %v", err)
		}
		// a's sweep cannot replace a key the store has retired.
		_, _ = a.RotateIfDue(ctx)
		_ = a.Rotate(ctx)
	}
	if len(f.st.rows) != rows || a.Current().KID != aKID || b.Current().KID != bKID {
		t.Fatalf("keys churned: %d rows, was %d", len(f.st.rows), rows)
	}
	// The store retired a's key, so a stops signing with it.
	if _, err := a.Sign(map[string]int{"a": 1}); !errors.Is(err, ErrCompromised) {
		t.Fatalf("a signs with a key the store retired: %v", err)
	}
	// a's key is still published (KeepAfter), so its tokens keep verifying.
	if got := jwksKIDs(t, b); len(got) != 2 || got[1] != aKID {
		t.Fatalf("b's key set: %v", got)
	}
	// a too keeps publishing its normally retired key until UnpublishAt.
	if got := jwksKIDs(t, a); len(got) != 1 || got[0] != aKID {
		t.Fatalf("a's key set: %v", got)
	}
	f.c.Set(f.st.row(aKID).UnpublishAt)
	if got := jwksKIDs(t, a); len(got) != 0 {
		t.Fatalf("a's key set after UnpublishAt: %v", got)
	}
}

// lossyStore keeps times to the microsecond in another zone, like a SQL
// store might.
type lossyStore struct {
	*memStore
	zone *time.Location
}

func (l lossyStore) conv(rows []Sealed) []Sealed {
	out := make([]Sealed, len(rows))
	for i, r := range rows {
		for _, tp := range []*time.Time{&r.CreatedAt, &r.ActivatedAt, &r.RetiredAt, &r.UnpublishAt} {
			if !tp.IsZero() {
				*tp = tp.Truncate(time.Microsecond).In(l.zone)
			}
		}
		out[i] = r
	}
	return out
}

func (l lossyStore) Save(ctx context.Context, r Sealed) error { return l.SaveAll(ctx, r) }
func (l lossyStore) SaveAll(ctx context.Context, rows ...Sealed) error {
	return l.memStore.SaveAll(ctx, l.conv(rows)...)
}

// C1: nanosecond clocks and a store in another zone still let RetireNow and
// Rotate work on the first try.
func TestTimesRoundTripThroughLossyStore(t *testing.T) {
	st := lossyStore{memStore: newMemStore(), zone: time.FixedZone("example", 5*3600+1800)}
	c := &clock{now: t0.Add(123456789 * time.Nanosecond).In(time.FixedZone("other", -7*3600))}
	opts := Options{Now: c.Now}
	k, err := New(ctx, st, testSealer(t, 7), opts)
	if err != nil {
		t.Fatal(err)
	}
	c.Add(time.Hour + 987*time.Nanosecond)
	if err := k.Rotate(ctx); err != nil {
		t.Fatalf("Rotate: %v", err)
	}
	c.Add(time.Minute + 1)
	if err := k.RetireNow(ctx); err != nil {
		t.Fatalf("RetireNow: %v", err)
	}
	c.Add(time.Minute + 1)
	r, err := New(ctx, st, testSealer(t, 7), opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Rotate(ctx); err != nil {
		t.Fatalf("Rotate after reload: %v", err)
	}
	if loc := r.Current().ActivatedAt.Location(); loc != time.UTC {
		t.Fatalf("times not normalised to UTC: %v", loc)
	}
}

// A1: rotate --now on a lost master key leaves only the fresh key published.
func TestRetireNowAfterRepairUnpublishesEverything(t *testing.T) {
	f := newFixture(t)
	k := f.keys(t)
	f.c.Add(time.Minute)
	if err := k.Rotate(ctx); err != nil { // an older key, retired normally
		t.Fatal(err)
	}
	f.c.Add(time.Hour)
	cli, err := New(ctx, f.st, testSealer(t, 9), Options{Now: f.c.Now, ReplaceUnopenable: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := jwksKIDs(t, cli); len(got) != 3 {
		t.Fatalf("before RetireNow: %v", got)
	}
	if err := cli.RetireNow(ctx); err != nil {
		t.Fatal(err)
	}
	cur := cli.Current().KID
	if got := jwksKIDs(t, cli); len(got) != 1 || got[0] != cur {
		t.Fatalf("after RetireNow: %v", got)
	}
	r, err := New(ctx, f.st, testSealer(t, 9), Options{Now: f.c.Now})
	if err != nil {
		t.Fatal(err)
	}
	if got := jwksKIDs(t, r); len(got) != 1 || got[0] != cur {
		t.Fatalf("reload after RetireNow: %v", got)
	}
}

// A2: a console on the old master key stops signing with a key the command
// line retired, though it cannot open the new one.
func TestConsoleOnOldMasterKeyStopsSigning(t *testing.T) {
	f := newFixture(t)
	console := f.keys(t)
	leaked := console.Current().KID
	f.c.Add(time.Hour)
	cli, err := New(ctx, f.st, testSealer(t, 9), Options{Now: f.c.Now, ReplaceUnopenable: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := cli.RetireNow(ctx); err != nil {
		t.Fatal(err)
	}
	if err := console.Reload(ctx); !errors.Is(err, ErrOpenKey) {
		t.Fatalf("want ErrOpenKey, got %v", err)
	}
	if _, err := console.Sign(map[string]int{"a": 1}); !errors.Is(err, ErrCompromised) {
		t.Fatalf("console still signs with the retired key: %v", err)
	}
	for _, kid := range jwksKIDs(t, console) {
		if kid == leaked {
			t.Fatal("console still publishes the retired key")
		}
	}
}

func TestTamperedOrSwappedRow(t *testing.T) {
	f := newFixture(t)
	k := f.keys(t)
	kid := k.Current().KID
	row := f.st.row(kid)
	row.Sealed = bytes.Clone(row.Sealed)
	row.Sealed[len(row.Sealed)-1] ^= 1
	f.st.put(row)
	if err := k.Reload(ctx); !errors.Is(err, ErrOpenKey) || signedKID(t, k) != kid {
		t.Fatalf("Reload: want ErrOpenKey and the key kept, got %v", err)
	}
	if _, err := New(ctx, f.st, f.s, Options{Now: f.c.Now}); !errors.Is(err, ErrOpenKey) {
		t.Fatalf("New: want ErrOpenKey, got %v", err)
	}
	r, err := New(ctx, f.st, f.s, Options{Now: f.c.Now, ReplaceUnopenable: true})
	if err != nil || r.Current().KID == kid || !strings.Contains(strings.Join(r.Warnings(), ""), kid) {
		t.Fatalf("tampered key not replaced with a warning: %v", err)
	}

	// A sealed blob moved onto another kid's row: the aad binds the kid.
	g := newFixture(t)
	a := g.keys(t)
	g.c.Add(time.Minute)
	if err := a.Rotate(ctx); err != nil {
		t.Fatal(err)
	}
	cur, prev := g.st.row(a.Current().KID), Sealed{}
	for _, r := range g.st.rows {
		if !r.RetiredAt.IsZero() {
			prev = r
		}
	}
	cur.Sealed = prev.Sealed
	g.st.put(cur)
	if _, err := New(ctx, g.st, g.s, Options{Now: g.c.Now}); !errors.Is(err, ErrOpenKey) {
		t.Fatalf("swapped row: %v", err)
	}
}

func TestDamagedRetiredRowIsSkipped(t *testing.T) {
	f := newFixture(t)
	k := f.keys(t)
	oldKID := k.Current().KID
	f.c.Add(time.Minute)
	if err := k.Rotate(ctx); err != nil {
		t.Fatal(err)
	}
	r := f.st.row(oldKID)
	r.PublicJWK = []byte(`{"kty":"EC"}`)
	f.st.put(r)
	if err := k.Reload(ctx); err != nil || !strings.Contains(strings.Join(k.Warnings(), ""), oldKID) {
		t.Fatalf("no warning for a damaged retired key: %v", err)
	}
	if got := jwksKIDs(t, k); len(got) != 1 {
		t.Fatalf("damaged key published: %v", got)
	}
	k2 := f.keys(t) // New takes it out of the set in the store
	if len(k2.Warnings()) != 1 {
		t.Fatalf("New warnings: %v", k2.Warnings())
	}
	if err := k2.Reload(ctx); err != nil || len(k2.Warnings()) != 0 {
		t.Fatalf("damaged key warned again: %v", k2.Warnings())
	}
}

func TestFutureActivatedAtIsClamped(t *testing.T) {
	f := newFixture(t)
	kid := f.keys(t).Current().KID
	r := f.st.row(kid)
	r.ActivatedAt = t0.Add(10 * 365 * 24 * time.Hour)
	f.st.put(r)
	k := f.keys(t)
	if !k.Current().ActivatedAt.Equal(t0) || !f.st.row(kid).ActivatedAt.Equal(t0) {
		t.Fatal("future ActivatedAt not clamped")
	}
	f.c.Set(t0.Add(DefaultMaxAge - DefaultPrePublish))
	if _, err := k.RotateIfDue(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok := k.Pending(); !ok {
		t.Fatal("clamped key does not rotate")
	}
}

// M1
func TestPrune(t *testing.T) {
	f := newFixture(t)
	k := f.keys(t)
	oldKID := k.Current().KID
	f.c.Add(time.Minute)
	if err := k.Rotate(ctx); err != nil {
		t.Fatal(err)
	}
	oldRow := f.st.row(oldKID)
	stale := Sealed{KID: "stale-pending", CreatedAt: t0.Add(-time.Hour)}
	f.st.put(stale)
	retiredAt := f.c.Now()

	// Unpublished too recently: kept whole.
	f.c.Set(retiredAt.Add(DefaultKeepAfter + DefaultPrePublish - time.Second))
	if err := k.Prune(ctx); err != nil {
		t.Fatal(err)
	}
	if len(f.st.row(oldKID).Sealed) == 0 {
		t.Fatal("pruned too early")
	}
	// A live pending key made now is kept.
	f.c.Set(t0.Add(DefaultMaxAge))
	if _, err := k.RotateIfDue(ctx); err != nil {
		t.Fatal(err)
	}
	live, _ := k.Pending()
	if err := k.Prune(ctx); err != nil {
		t.Fatal(err)
	}
	if r := f.st.row(oldKID); r.KID == "" || len(r.Sealed) != 0 || len(r.PublicJWK) != 0 {
		t.Fatal("old retired key not turned into a tombstone")
	}
	if r := f.st.row(stale.KID); r.RetiredAt.IsZero() {
		t.Fatal("stale pending row not pruned")
	}
	if len(f.st.row(live.KID).Sealed) == 0 || len(f.st.row(k.Current().KID).Sealed) == 0 {
		t.Fatal("live keys pruned")
	}
	// A stale process cannot write a pruned key back.
	if err := f.st.Save(ctx, oldRow); !errors.Is(err, ErrStaleUpdate) {
		t.Fatalf("pruned key written back: %v", err)
	}
	if err := k.Reload(ctx); err != nil || len(k.Warnings()) != 0 {
		t.Fatalf("tombstones upset Reload: %v %v", err, k.Warnings())
	}
}

func TestConcurrentUse(t *testing.T) {
	f := newFixture(t)
	k := f.keys(t)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range 20 {
				switch {
				case i == 0 && j%5 == 0:
					f.c.Add(time.Second)
					_ = k.Rotate(ctx)
				case i == 1 && j%5 == 0:
					_ = k.Reload(ctx)
				case i == 2 && j%7 == 0:
					_, _ = k.RotateIfDue(ctx)
				}
				if _, err := k.Sign(map[string]int{"n": j}); err != nil {
					t.Error(err)
				}
				_ = k.JWKS()
			}
		}()
	}
	wg.Wait()
}
