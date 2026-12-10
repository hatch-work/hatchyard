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

	c.Set(rot.Add(DefaultPublishWindow - time.Second))
	if got := jwksKIDs(t, k); len(got) != 2 {
		t.Fatalf("old key gone too early: %v", got)
	}
	// A restart inside the window still publishes both.
	if got := jwksKIDs(t, newKeys(t, st, s, c)); len(got) != 2 {
		t.Fatalf("reload inside window: %v", got)
	}
	c.Set(rot.Add(DefaultPublishWindow))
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
	c.Set(rot.Add(DefaultPublishWindow))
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
