package oidckeys

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"

	"github.com/hatch-work/hatchyard/internal/seal"
)

// memStore is an in-memory KeyStore that can be told to fail saves.
type memStore struct {
	mu       sync.Mutex
	rows     map[string]Sealed
	saves    int
	failFrom int // fail every Save numbered >= failFrom (1-based); 0 = never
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

func (m *memStore) Save(_ context.Context, k Sealed) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.saves++
	if m.failFrom > 0 && m.saves >= m.failFrom {
		return errors.New("store is down")
	}
	k.Sealed = bytes.Clone(k.Sealed)
	m.rows[k.KID] = k
	return nil
}

func testSealer(t *testing.T) Sealer {
	t.Helper()
	s, err := seal.New(bytes.Repeat([]byte{7}, seal.KeyLen))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

var t0 = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time  { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *clock) Set(t time.Time) { c.mu.Lock(); c.now = t; c.mu.Unlock() }

func newKeys(t *testing.T, st *memStore, s Sealer, c *clock) *Keys {
	t.Helper()
	k, err := New(context.Background(), st, s, Options{Now: c.Now})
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

func TestFirstStartGeneratesAndPersists(t *testing.T) {
	st, c := newMemStore(), &clock{now: t0}
	k := newKeys(t, st, testSealer(t), c)
	cur := k.Current()
	if cur.KID == "" || cur.Private == nil {
		t.Fatal("no current key")
	}
	row, ok := st.rows[cur.KID]
	if !ok {
		t.Fatal("key was not saved")
	}
	if !row.ActivatedAt.Equal(t0) || !row.RetiredAt.IsZero() {
		t.Fatalf("unexpected row times: %+v", row.ActivatedAt)
	}
	if bytes.Contains(row.PublicJWK, []byte(`"d"`)) {
		t.Fatal("stored public JWK holds a private field")
	}
}

func TestReloadKeepsSameKID(t *testing.T) {
	st, c, s := newMemStore(), &clock{now: t0}, testSealer(t)
	first := newKeys(t, st, s, c).Current()
	c.Set(t0.Add(time.Hour))
	again := newKeys(t, st, s, c).Current()
	if first.KID != again.KID || !first.Private.Equal(again.Private) {
		t.Fatal("reload gave a different key")
	}
	if len(st.rows) != 1 {
		t.Fatalf("reload saved extra keys: %d", len(st.rows))
	}
}

func TestJWKSHasNoPrivateFields(t *testing.T) {
	st, c := newMemStore(), &clock{now: t0}
	k := newKeys(t, st, testSealer(t), c)
	if err := k.Rotate(context.Background(), t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	var raw struct {
		Keys []map[string]any `json:"keys"`
	}
	if err := json.Unmarshal(k.JWKS(), &raw); err != nil {
		t.Fatal(err)
	}
	if len(raw.Keys) != 2 {
		t.Fatalf("want 2 keys, got %d", len(raw.Keys))
	}
	for _, key := range raw.Keys {
		for _, f := range []string{"d", "p", "q", "dp", "dq", "qi", "k"} {
			if _, ok := key[f]; ok {
				t.Fatalf("JWKS holds private field %q", f)
			}
		}
		if key["kty"] != "EC" || key["crv"] != "P-256" || key["alg"] != "ES256" || key["use"] != "sig" {
			t.Fatalf("unexpected key fields: %v", key)
		}
	}
}

func TestSignVerifiesAgainstJWKS(t *testing.T) {
	st, c := newMemStore(), &clock{now: t0}
	k := newKeys(t, st, testSealer(t), c)
	tok, err := k.Sign(map[string]any{"iss": "https://example.com", "sub": "42"})
	if err != nil {
		t.Fatal(err)
	}
	obj, err := jose.ParseSigned(tok, []jose.SignatureAlgorithm{jose.ES256})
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
		t.Fatalf("kid not in JWKS")
	}
	payload, err := obj.Verify(keys[0])
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if !strings.Contains(string(payload), `"sub":"42"`) {
		t.Fatalf("payload: %s", payload)
	}
	// Raw bytes are signed as given.
	tok2, err := k.Sign([]byte(`{"a":1}`))
	if err != nil {
		t.Fatal(err)
	}
	obj2, _ := jose.ParseSigned(tok2, []jose.SignatureAlgorithm{jose.ES256})
	if p, err := obj2.Verify(keys[0]); err != nil || string(p) != `{"a":1}` {
		t.Fatalf("raw payload: %s %v", p, err)
	}
}

func TestRotateKeepsOldUntilWindowPasses(t *testing.T) {
	st, c, s := newMemStore(), &clock{now: t0}, testSealer(t)
	k := newKeys(t, st, s, c)
	oldKID := k.Current().KID
	oldTok, _ := k.Sign(map[string]any{"sub": "1"})

	rot := t0.Add(time.Hour)
	c.Set(rot)
	if err := k.Rotate(context.Background(), rot); err != nil {
		t.Fatal(err)
	}
	newKID := k.Current().KID
	if newKID == oldKID {
		t.Fatal("rotate kept the same key")
	}
	if got := jwksKIDs(t, k); len(got) != 2 || got[0] != newKID || got[1] != oldKID {
		t.Fatalf("after rotate: %v", got)
	}
	// A token from before the rotation still verifies.
	var set jose.JSONWebKeySet
	_ = json.Unmarshal(k.JWKS(), &set)
	obj, _ := jose.ParseSigned(oldTok, []jose.SignatureAlgorithm{jose.ES256})
	if _, err := obj.Verify(set.Key(oldKID)[0]); err != nil {
		t.Fatalf("old token: %v", err)
	}

	c.Set(rot.Add(DefaultKeepAfter - time.Second))
	if got := jwksKIDs(t, k); len(got) != 2 {
		t.Fatalf("old key gone too early: %v", got)
	}
	// A restart inside the window still publishes both.
	if got := jwksKIDs(t, newKeys(t, st, s, c)); len(got) != 2 {
		t.Fatalf("reload inside window: %v", got)
	}
	c.Set(rot.Add(DefaultKeepAfter))
	if got := jwksKIDs(t, k); len(got) != 1 || got[0] != newKID {
		t.Fatalf("after window: %v", got)
	}
	reloaded := newKeys(t, st, s, c)
	if reloaded.Current().KID != newKID {
		t.Fatal("reload picked the wrong current key")
	}
	if got := jwksKIDs(t, reloaded); len(got) != 1 {
		t.Fatalf("reload after window: %v", got)
	}
}

func TestRetireNowDropsOldAtOnce(t *testing.T) {
	st, c, s := newMemStore(), &clock{now: t0}, testSealer(t)
	k := newKeys(t, st, s, c)
	oldKID := k.Current().KID
	if err := k.RetireNow(context.Background(), t0); err != nil {
		t.Fatal(err)
	}
	got := jwksKIDs(t, k)
	if len(got) != 1 || got[0] == oldKID || got[0] != k.Current().KID {
		t.Fatalf("after RetireNow: %v", got)
	}
	if got := jwksKIDs(t, newKeys(t, st, s, c)); len(got) != 1 || got[0] == oldKID {
		t.Fatalf("reload after RetireNow: %v", got)
	}
}

func TestRotateIfDue(t *testing.T) {
	st, c := newMemStore(), &clock{now: t0}
	k := newKeys(t, st, testSealer(t), c)
	kid := k.Current().KID
	rotated, err := k.RotateIfDue(context.Background(), t0.Add(DefaultMaxAge-time.Second))
	if err != nil || rotated || k.Current().KID != kid {
		t.Fatalf("rotated too early: %v %v", rotated, err)
	}
	due := t0.Add(DefaultMaxAge)
	rotated, err = k.RotateIfDue(context.Background(), due)
	if err != nil || !rotated || k.Current().KID == kid {
		t.Fatalf("did not rotate when due: %v %v", rotated, err)
	}
	// The new key is young again.
	rotated, _ = k.RotateIfDue(context.Background(), due.Add(time.Hour))
	if rotated {
		t.Fatal("rotated the fresh key")
	}
}

func TestSaveErrorLeavesCurrentUnchanged(t *testing.T) {
	for _, failFrom := range []int{2, 3} { // 2: saving the new key; 3: retiring the old
		st, c := newMemStore(), &clock{now: t0}
		k := newKeys(t, st, testSealer(t), c) // save #1
		before := k.Current().KID
		beforeJWKS := k.JWKS()
		st.failFrom = failFrom
		err := k.Rotate(context.Background(), t0.Add(time.Hour))
		if err == nil || !strings.Contains(err.Error(), "store is down") {
			t.Fatalf("failFrom %d: want store error, got %v", failFrom, err)
		}
		if k.Current().KID != before || !bytes.Equal(k.JWKS(), beforeJWKS) {
			t.Fatalf("failFrom %d: current key changed after a failed save", failFrom)
		}
		if err := k.RetireNow(context.Background(), t0.Add(time.Hour)); err == nil || k.Current().KID != before {
			t.Fatalf("failFrom %d: RetireNow changed the key on a failed save", failFrom)
		}
	}
	// New with a failing store reports the error.
	st := newMemStore()
	st.failFrom = 1
	if _, err := New(context.Background(), st, testSealer(t), Options{}); err == nil {
		t.Fatal("New ignored a failed save")
	}
}

func TestHalfDoneRotationReloadsSafely(t *testing.T) {
	st, c, s := newMemStore(), &clock{now: t0}, testSealer(t)
	k := newKeys(t, st, s, c)
	oldKID := k.Current().KID
	st.failFrom = 3 // the new key saves, the old one is not marked retired
	rot := t0.Add(time.Hour)
	_ = k.Rotate(context.Background(), rot)
	st.failFrom = 0
	c.Set(rot)
	r := newKeys(t, st, s, c)
	if r.Current().KID == oldKID {
		t.Fatal("reload kept the old key current")
	}
	c.Set(rot.Add(DefaultKeepAfter))
	if got := jwksKIDs(t, r); len(got) != 1 {
		t.Fatalf("old key stays published forever: %v", got)
	}
}

func TestTamperedSealedBlobFails(t *testing.T) {
	st, c, s := newMemStore(), &clock{now: t0}, testSealer(t)
	kid := newKeys(t, st, s, c).Current().KID
	row := st.rows[kid]
	row.Sealed[len(row.Sealed)-1] ^= 1
	st.rows[kid] = row
	_, err := New(context.Background(), st, s, Options{Now: c.Now})
	if !errors.Is(err, ErrOpenKey) {
		t.Fatalf("want ErrOpenKey, got %v", err)
	}
}

func TestWrongMasterKeyOrSwappedRowFails(t *testing.T) {
	st, c, s := newMemStore(), &clock{now: t0}, testSealer(t)
	newKeys(t, st, s, c)
	other, _ := seal.New(bytes.Repeat([]byte{9}, seal.KeyLen))
	if _, err := New(context.Background(), st, other, Options{Now: c.Now}); !errors.Is(err, ErrOpenKey) {
		t.Fatalf("wrong master key: %v", err)
	}

	// A sealed blob moved onto another kid's row fails: the aad binds the kid.
	st2 := newMemStore()
	a := newKeys(t, st2, s, c)
	if err := a.Rotate(context.Background(), t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	var cur, prev Sealed
	for _, r := range st2.rows {
		if r.RetiredAt.IsZero() {
			cur = r
		} else {
			prev = r
		}
	}
	cur.Sealed = prev.Sealed
	st2.rows[cur.KID] = cur
	if _, err := New(context.Background(), st2, s, Options{Now: c.Now}); !errors.Is(err, ErrOpenKey) {
		t.Fatalf("swapped row: %v", err)
	}
}

func TestBadPublicJWKFails(t *testing.T) {
	st, c, s := newMemStore(), &clock{now: t0}, testSealer(t)
	kid := newKeys(t, st, s, c).Current().KID
	row := st.rows[kid]
	row.KID = "not-the-thumbprint"
	delete(st.rows, kid)
	st.rows[row.KID] = row
	if _, err := New(context.Background(), st, s, Options{Now: c.Now}); !errors.Is(err, ErrBadKeyRow) {
		t.Fatalf("want ErrBadKeyRow, got %v", err)
	}
}

func TestConcurrentUse(t *testing.T) {
	st, c := newMemStore(), &clock{now: t0}
	k := newKeys(t, st, testSealer(t), c)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range 20 {
				if i == 0 && j%5 == 0 {
					_ = k.Rotate(context.Background(), t0.Add(time.Duration(j)*time.Second))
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

// ageOf is t0 plus d: the first key is activated at t0.
func ageOf(d time.Duration) time.Time { return t0.Add(d) }

func TestPendingIsPublishedButDoesNotSign(t *testing.T) {
	st, c, s := newMemStore(), &clock{now: t0}, testSealer(t)
	k := newKeys(t, st, s, c)
	curKID := k.Current().KID

	// Not yet: one second before MaxAge - PrePublish.
	early := ageOf(DefaultMaxAge - DefaultPrePublish - time.Second)
	c.Set(early)
	if rotated, err := k.RotateIfDue(context.Background(), early); err != nil || rotated {
		t.Fatalf("early: %v %v", rotated, err)
	}
	if _, ok := k.PendingInfo(); ok {
		t.Fatal("pending key made too early")
	}

	pre := ageOf(DefaultMaxAge - DefaultPrePublish)
	c.Set(pre)
	if rotated, err := k.RotateIfDue(context.Background(), pre); err != nil || rotated {
		t.Fatalf("pre-publish: %v %v", rotated, err)
	}
	p, ok := k.PendingInfo()
	if !ok || !p.ActivatedAt.IsZero() || !p.CreatedAt.Equal(pre) {
		t.Fatalf("no pending key, or wrong times: %v", ok)
	}
	if _, saved := st.rows[p.KID]; !saved {
		t.Fatal("pending key not saved")
	}
	if got := jwksKIDs(t, k); len(got) != 2 || got[0] != curKID || got[1] != p.KID {
		t.Fatalf("JWKS with pending: %v", got)
	}
	tok, err := k.Sign(map[string]string{"sub": "1"})
	if err != nil {
		t.Fatal(err)
	}
	obj, _ := jose.ParseSigned(tok, []jose.SignatureAlgorithm{jose.ES256})
	if obj.Signatures[0].Header.KeyID != curKID {
		t.Fatal("signed with the pending key")
	}
	// A second sweep does not make another pending key.
	_, _ = k.RotateIfDue(context.Background(), pre.Add(time.Hour))
	if p2, _ := k.PendingInfo(); p2.KID != p.KID || len(st.rows) != 2 {
		t.Fatal("second pending key made")
	}
}

func TestActivationAtMaxAgeAndKeepAfter(t *testing.T) {
	st, c, s := newMemStore(), &clock{now: t0}, testSealer(t)
	k := newKeys(t, st, s, c)
	oldKID := k.Current().KID
	pre := ageOf(DefaultMaxAge - DefaultPrePublish)
	if _, err := k.RotateIfDue(context.Background(), pre); err != nil {
		t.Fatal(err)
	}
	p, _ := k.PendingInfo()

	due := ageOf(DefaultMaxAge)
	if rotated, err := k.RotateIfDue(context.Background(), due.Add(-time.Second)); err != nil || rotated {
		t.Fatalf("rotated before MaxAge: %v %v", rotated, err)
	}
	c.Set(due)
	if rotated, err := k.RotateIfDue(context.Background(), due); err != nil || !rotated {
		t.Fatalf("did not rotate at MaxAge: %v %v", rotated, err)
	}
	if k.Current().KID != p.KID {
		t.Fatal("the pending key did not become current")
	}
	if _, ok := k.PendingInfo(); ok {
		t.Fatal("pending key still set after activation")
	}
	old := st.rows[oldKID]
	if !old.RetiredAt.Equal(due) || !old.UnpublishAt.Equal(due.Add(DefaultKeepAfter)) {
		t.Fatal("old key retired with the wrong times")
	}
	c.Set(due.Add(23 * time.Hour))
	if got := jwksKIDs(t, k); len(got) != 2 || got[1] != oldKID {
		t.Fatalf("old key gone before 24h: %v", got)
	}
	c.Set(due.Add(24 * time.Hour))
	if got := jwksKIDs(t, k); len(got) != 1 || got[0] != p.KID {
		t.Fatalf("old key still published at 24h: %v", got)
	}
	// The new key is young: no new pending key yet.
	if _, err := k.RotateIfDue(context.Background(), due.Add(24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, ok := k.PendingInfo(); ok {
		t.Fatal("pending key made for a fresh key")
	}
}

func TestCatchUpWhenServerWasDown(t *testing.T) {
	st, c, s := newMemStore(), &clock{now: t0}, testSealer(t)
	k := newKeys(t, st, s, c)
	oldKID := k.Current().KID
	late := ageOf(DefaultMaxAge + 3*24*time.Hour) // no sweep ran in the pre-publish window
	c.Set(late)
	k = newKeys(t, st, s, c) // restart
	rotated, err := k.RotateIfDue(context.Background(), late)
	if err != nil || !rotated {
		t.Fatalf("no catch-up rotation: %v %v", rotated, err)
	}
	cur := k.CurrentInfo()
	if cur.KID == oldKID || !cur.ActivatedAt.Equal(late) || !cur.CreatedAt.Equal(late) {
		t.Fatal("catch-up key not activated at once")
	}
	if got := jwksKIDs(t, k); len(got) != 2 || got[1] != oldKID {
		t.Fatalf("old key should stay for KeepAfter: %v", got)
	}
}

func TestReloadWhilePending(t *testing.T) {
	st, c, s := newMemStore(), &clock{now: t0}, testSealer(t)
	k := newKeys(t, st, s, c)
	// Make a retired key too, so all three sets are present.
	r1 := t0.Add(time.Hour)
	if err := k.Rotate(context.Background(), r1); err != nil {
		t.Fatal(err)
	}
	if err := k.Rotate(context.Background(), r1.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	// Two retired keys now; make a pending one.
	base := k.CurrentInfo().ActivatedAt
	pre := base.Add(DefaultMaxAge - DefaultPrePublish)
	c.Set(base.Add(2 * time.Hour)) // retired keys still inside KeepAfter
	if _, err := k.RotateIfDue(context.Background(), pre); err != nil {
		t.Fatal(err)
	}
	want := jwksKIDs(t, k)
	if len(want) != 4 {
		t.Fatalf("want current + pending + 2 retired, got %v", want)
	}
	r := newKeys(t, st, s, c)
	if got := jwksKIDs(t, r); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("reload changed JWKS:\n got %v\nwant %v", got, want)
	}
	if r.Current().KID != k.Current().KID {
		t.Fatal("reload changed the current key")
	}
	kp, _ := k.PendingInfo()
	rp, ok := r.PendingInfo()
	if !ok || rp.KID != kp.KID {
		t.Fatal("reload lost the pending key")
	}
	// After reload the pending key activates and signs.
	due := base.Add(DefaultMaxAge)
	if rotated, err := r.RotateIfDue(context.Background(), due); err != nil || !rotated || r.Current().KID != kp.KID {
		t.Fatalf("reloaded pending key did not activate: %v %v", rotated, err)
	}
	if r.Current().Private == nil {
		t.Fatal("reloaded pending key has no private half")
	}
}

func TestRotateUsesPendingAndRetireNowDropsIt(t *testing.T) {
	st, c, s := newMemStore(), &clock{now: t0}, testSealer(t)
	k := newKeys(t, st, s, c)
	pre := ageOf(DefaultMaxAge - DefaultPrePublish)
	if _, err := k.RotateIfDue(context.Background(), pre); err != nil {
		t.Fatal(err)
	}
	p, _ := k.PendingInfo()
	if err := k.Rotate(context.Background(), pre.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if k.Current().KID != p.KID {
		t.Fatal("manual Rotate did not use the pending key")
	}

	// A new pending key, then a compromise: the fresh key is neither.
	k2 := newKeys(t, newMemStore(), s, c)
	st2 := k2.store.(*memStore)
	oldKID := k2.Current().KID
	_, _ = k2.RotateIfDue(context.Background(), pre)
	p2, _ := k2.PendingInfo()
	c.Set(pre)
	if err := k2.RetireNow(context.Background(), pre); err != nil {
		t.Fatal(err)
	}
	cur := k2.Current().KID
	if cur == oldKID || cur == p2.KID {
		t.Fatal("RetireNow reused an existing key")
	}
	if got := jwksKIDs(t, k2); len(got) != 1 || got[0] != cur {
		t.Fatalf("after RetireNow: %v", got)
	}
	if got := jwksKIDs(t, newKeys(t, st2, s, c)); len(got) != 1 || got[0] != cur {
		t.Fatalf("reload after RetireNow: %v", got)
	}
}
