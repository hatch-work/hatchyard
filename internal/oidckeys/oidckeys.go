// Package oidckeys keeps the ES256 (P-256) keys the console's OpenID provider
// signs ID tokens with: it makes, seals, rotates and publishes them.
//
// The private half of every key is sealed by a Sealer the caller supplies
// (the console passes its master-key sealer), with additional data
// "oidc-key:<kid>", so a sealed key cannot be swapped onto another row. The
// package never sees the master key, and never hands out a private key: only
// Sign uses it. The kid is the RFC 7638 thumbprint of the public key.
//
// A key moves through three states:
//
//   - pending: published in the JWKS but not signing yet. RotateIfDue makes
//     one PrePublish (24h) before the current key reaches MaxAge (30 days),
//     and lets it sign only once it has been published for PrePublish, so
//     clients that cache the JWKS already know it.
//   - current: the one key that signs.
//   - retired: stopped signing; still published for KeepAfter (24h) so tokens
//     it signed keep verifying, then gone from the JWKS.
//
// Rotate and RetireNow are the explicit, immediate paths. RetireNow is for a
// compromised key: a fresh key signs at once and the old key (and any pending
// key) leaves the JWKS at once. Another process (the command line) may change
// the store; Reload, which the console runs every minute, picks that up.
package oidckeys

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"sync"
	"time"

	jose "github.com/go-jose/go-jose/v4"
)

// Defaults for Options fields left zero.
const (
	DefaultPrePublish = 24 * time.Hour      // a new key is published this long before it signs
	DefaultKeepAfter  = 24 * time.Hour      // an old key stays published this long after it stops
	DefaultMaxAge     = 30 * 24 * time.Hour // a new key every 30 days
)

// Sealed is one key as the store keeps it. Only Sealed holds private key
// material, and only in sealed form.
//
// State: ActivatedAt and RetiredAt zero = pending; ActivatedAt set and
// RetiredAt zero = current; RetiredAt set = retired.
type Sealed struct {
	KID       string // Options.KIDPrefix + RFC 7638 thumbprint, base64url SHA-256
	PublicJWK []byte // the public key as a JWK (JSON); never holds "d"
	Sealed    []byte // the PKCS#8 private key, sealed with aad "oidc-key:<kid>"

	CreatedAt   time.Time // also when it was first published
	ActivatedAt time.Time // when it started to sign; zero while pending
	RetiredAt   time.Time // when it stopped signing (or was dropped unused)
	UnpublishAt time.Time // when a retired key leaves the JWKS
}

// KeyStore persists keys.
//
// Rows only move forward. Save and SaveAll insert a row or replace the row
// with the same KID, but must refuse (with an error wrapping ErrStaleUpdate)
// any update that CheckUpdate refuses: once a row is retired its RetiredAt
// and UnpublishAt are never cleared or moved later, an activated row is never
// made pending again, and a row's key never changes. This is what lets a
// RetireNow from the command line win over a running console that has not
// reloaded yet. SaveAll applies all rows or none. The store must apply
// CheckUpdate and write inside one write-locked transaction (for example
// SQLite BEGIN IMMEDIATE), so of two conflicting writes exactly one wins.
//
// Times are kept to the microsecond, in any zone: Load must return times
// Equal to the ones saved at microsecond precision. The package itself
// truncates every time it makes or reads to UTC microseconds.
//
// A current row (ActivatedAt set, RetiredAt zero) with UnpublishAt set is a
// key reported compromised whose replacement has not been saved yet: it
// never signs and is not published.
//
// Prune deletes or tombstones rows with RetiredAt set and UnpublishAt at or
// before before, and pending rows (ActivatedAt and RetiredAt zero) whose
// CreatedAt is before it; never a row with RetiredAt zero and ActivatedAt
// set. A tombstone keeps the KID and times and clears PublicJWK and Sealed
// (a pruned pending row also gets RetiredAt and UnpublishAt set to before),
// so CheckUpdate refuses a stale process that tries to write the key back;
// tombstones are preferred over deletes for that reason.
//
// Package oidckeystest has a conformance test for KeyStore implementations.
type KeyStore interface {
	Load(ctx context.Context) ([]Sealed, error)
	Save(ctx context.Context, k Sealed) error
	SaveAll(ctx context.Context, rows ...Sealed) error
	Prune(ctx context.Context, before time.Time) error
}

// Sealer seals and opens private keys. aad must match between Seal and Open.
// It has the same shape as the console's internal/seal.Sealer.
type Sealer interface {
	Seal(plaintext, aad []byte) ([]byte, error)
	Open(sealed, aad []byte) ([]byte, error)
}

// Options tune a Keys. Zero values take the defaults.
type Options struct {
	// PrePublish is how long a new key is in the JWKS before it signs.
	PrePublish time.Duration
	// KeepAfter is how long a key stays in the JWKS after it stops signing.
	KeepAfter time.Duration
	// MaxAge is how long a key signs before RotateIfDue replaces it.
	MaxAge time.Duration
	// Now is the one clock for every decision. Default time.Now.
	Now func() time.Time
	// Rand is the entropy source for new keys. Default crypto/rand.Reader.
	Rand io.Reader
	// ReplaceUnopenable lets New repair a store whose keys this process
	// cannot open (a lost master key): the current key is retired (still
	// published for KeepAfter) and a new key made, pending keys that cannot
	// be opened are dropped. Only the console server sets it, at startup.
	// Without it New fails with ErrOpenKey, so a process with the wrong
	// master key cannot churn the keys. Reload never repairs.
	ReplaceUnopenable bool
	// KIDPrefix starts every key's kid: the kid is KIDPrefix followed by
	// the RFC 7638 thumbprint. A second key set, such as the console's
	// gateway access-token keys ("at-"), uses one so a verifier can tell
	// its keys from the ID-token keys by kid alone. At most 16 letters,
	// digits, dots, dashes or underscores; default none.
	KIDPrefix string
	// Typ is the typ header Sign puts on every token. Default JWT.
	Typ string
}

// Errors. None of them, nor any error or warning this package returns,
// carries key material.
var (
	ErrNoStore     = errors.New("oidckeys: a key store and a sealer are needed")
	ErrOpenKey     = errors.New("oidckeys: a signing key could not be opened (wrong master key or damaged row); restart the console with the current master key")
	ErrBadKeyRow   = errors.New("oidckeys: a stored signing key is not valid")
	ErrStaleUpdate = errors.New("oidckeys: refused to move a key row backwards; reload the keys and try again")
	ErrCompromised = errors.New("oidckeys: the signing key was reported compromised and replacing it failed; run the retire again")
	ErrKIDPrefix   = errors.New("oidckeys: the kid prefix must be at most 16 letters, digits, dots, dashes or underscores")
)

// validKIDPrefix reports whether p may start a kid.
func validKIDPrefix(p string) bool {
	if len(p) > 16 {
		return false
	}
	for _, c := range p {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// CheckUpdate reports whether a store may replace prev with next (same KID).
// Stores call it inside their write; see KeyStore.
func CheckUpdate(prev, next Sealed) error {
	if prev.KID != next.KID || !bytes.Equal(prev.PublicJWK, next.PublicJWK) || !bytes.Equal(prev.Sealed, next.Sealed) {
		return fmt.Errorf("%w (key %s changed)", ErrStaleUpdate, prev.KID)
	}
	if !prev.ActivatedAt.IsZero() && next.ActivatedAt.IsZero() {
		return fmt.Errorf("%w (key %s made pending again)", ErrStaleUpdate, prev.KID)
	}
	if !prev.RetiredAt.IsZero() && (next.RetiredAt.IsZero() || next.RetiredAt.After(prev.RetiredAt)) {
		return fmt.Errorf("%w (key %s already retired)", ErrStaleUpdate, prev.KID)
	}
	if !prev.UnpublishAt.IsZero() && (next.UnpublishAt.IsZero() || next.UnpublishAt.After(prev.UnpublishAt)) {
		return fmt.Errorf("%w (key %s already set to leave the key set)", ErrStaleUpdate, prev.KID)
	}
	return nil
}

// signingKey is a private key. It is never exported.
type signingKey struct {
	priv *ecdsa.PrivateKey
}

// entry is a key held in memory. sk is set for the current and pending keys.
type entry struct {
	row Sealed
	pub jose.JSONWebKey
	sk  signingKey
}

type state struct {
	current entry
	pending *entry
	retired []entry // newest first; may hold expired ones until the next change
}

// Keys holds the signing keys. It is safe for concurrent use.
type Keys struct {
	store  KeyStore
	sealer Sealer
	opts   Options

	mu       sync.RWMutex
	st       state
	gen      uint64 // bumped on every change of st
	blocked  string // kid that must not sign: a RetireNow for it failed
	warnings []string
}

// New loads the keys from store. On a first start (no current key) it
// activates the pending key or makes a new one. A current key it cannot open
// makes it fail with ErrOpenKey, unless opts.ReplaceUnopenable is set (see
// Options and Warnings).
func New(ctx context.Context, store KeyStore, sealer Sealer, opts Options) (*Keys, error) {
	if store == nil || sealer == nil {
		return nil, ErrNoStore
	}
	if opts.PrePublish <= 0 {
		opts.PrePublish = DefaultPrePublish
	}
	if opts.KeepAfter <= 0 {
		opts.KeepAfter = DefaultKeepAfter
	}
	if opts.MaxAge <= 0 {
		opts.MaxAge = DefaultMaxAge
	}
	base := opts.Now
	if base == nil {
		base = time.Now
	}
	opts.Now = func() time.Time { return normTime(base()) }
	if opts.Rand == nil {
		opts.Rand = rand.Reader
	}
	if opts.Typ == "" {
		opts.Typ = "JWT"
	}
	if !validKIDPrefix(opts.KIDPrefix) {
		return nil, ErrKIDPrefix
	}
	k := &Keys{store: store, sealer: sealer, opts: opts}
	rows, err := store.Load(ctx)
	if err != nil {
		return nil, fmt.Errorf("oidckeys: load keys: %w", err)
	}
	normRows(rows)
	ls, err := k.loadState(ctx, rows, true)
	if err != nil {
		return nil, err
	}
	k.st, k.warnings, k.blocked = ls.st, ls.warns, ls.marked
	return k, nil
}

// Reload rebuilds the keys from the store, so a change made by another
// process (a RetireNow from the command line) reaches this one. The console
// runs it every minute. It never writes: if the stored current key cannot be
// opened it keeps the keys it has and returns ErrOpenKey, but still applies
// what the store says about them: if its current key was retired or marked
// compromised there, Sign stops (ErrCompromised) and the key leaves the
// JWKS, and keys the store has unpublished leave the JWKS. A local change
// made while it ran wins; the next Reload catches up.
func (k *Keys) Reload(ctx context.Context) error {
	k.mu.RLock()
	gen := k.gen
	k.mu.RUnlock()
	rows, err := k.store.Load(ctx)
	if err != nil {
		return fmt.Errorf("oidckeys: load keys: %w", err)
	}
	normRows(rows)
	ls, err := k.loadState(ctx, rows, false)
	if err != nil {
		if errors.Is(err, ErrOpenKey) {
			k.applyStoreView(rows, gen)
		}
		return err
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.gen != gen {
		return nil
	}
	blocked := ls.marked
	if k.blocked != "" && k.blocked == ls.st.current.row.KID {
		blocked = k.blocked // a failed RetireNow here stays in force
	}
	k.st, k.warnings, k.blocked = ls.st, ls.warns, blocked
	k.gen++
	return nil
}

// normTime is the one precision the package works in: UTC microseconds.
func normTime(t time.Time) time.Time {
	if t.IsZero() {
		return t
	}
	return t.UTC().Truncate(time.Microsecond)
}

func normRows(rows []Sealed) {
	for i := range rows {
		r := &rows[i]
		r.CreatedAt, r.ActivatedAt = normTime(r.CreatedAt), normTime(r.ActivatedAt)
		r.RetiredAt, r.UnpublishAt = normTime(r.RetiredAt), normTime(r.UnpublishAt)
	}
}

// applyStoreView tightens the in-memory keys to what the store says about
// them, without writing: used when Reload cannot open the new current key.
// A current key the store retired or marked stops signing at once; one
// retired normally stays published until its UnpublishAt.
func (k *Keys) applyStoreView(rows []Sealed, gen uint64) {
	now := k.opts.Now()
	byKID := make(map[string]Sealed, len(rows))
	for _, r := range rows {
		byKID[r.KID] = r
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.gen != gen {
		return // a local change won; the next Reload catches up
	}
	cur := k.st.current
	var stillPublished *entry
	if r, ok := byKID[cur.row.KID]; ok && (!r.RetiredAt.IsZero() || !r.UnpublishAt.IsZero()) {
		k.blocked = cur.row.KID
		if !r.RetiredAt.IsZero() && now.Before(r.UnpublishAt) {
			stillPublished = &entry{row: r, pub: cur.pub}
		}
	}
	if p := k.st.pending; p != nil {
		if r, ok := byKID[p.row.KID]; !ok || !r.RetiredAt.IsZero() || !r.ActivatedAt.IsZero() {
			k.st.pending = nil
		}
	}
	var kept []entry
	for _, e := range k.st.retired {
		r, ok := byKID[e.row.KID]
		if !ok || (stillPublished != nil && e.row.KID == cur.row.KID) {
			continue // deleted by Prune, or re-added below
		}
		if !r.UnpublishAt.IsZero() && r.UnpublishAt.Before(e.row.UnpublishAt) {
			e.row.UnpublishAt = r.UnpublishAt
		}
		if now.Before(e.row.UnpublishAt) {
			kept = append(kept, e)
		}
	}
	if stillPublished != nil {
		kept = append([]entry{*stillPublished}, kept...)
	}
	k.st.retired = kept
	k.gen++
}

// Warnings lists what the last New or Reload found wrong, by kid: keys that
// could not be opened or were damaged, and what was done about them. The
// console logs them at Error. They never hold key material.
func (k *Keys) Warnings() []string {
	k.mu.RLock()
	defer k.mu.RUnlock()
	return append([]string(nil), k.warnings...)
}

type loaded struct {
	st     state
	warns  []string
	marked string // kid of a current key marked compromised in the store
}

// loadState reads the store and builds a state. Only New (initial) writes:
// first-start keys and tidy-ups always, repairs of keys it cannot open only
// with ReplaceUnopenable.
func (k *Keys) loadState(ctx context.Context, rows []Sealed, initial bool) (loaded, error) {
	now := k.opts.Now()
	repair := initial && k.opts.ReplaceUnopenable
	var (
		out                   loaded
		fixes                 []Sealed
		active, pend, retired []Sealed
		haveCurrent           bool
	)
	for _, r := range rows {
		switch {
		case !r.RetiredAt.IsZero():
			retired = append(retired, r)
		case r.ActivatedAt.IsZero():
			pend = append(pend, r)
		default:
			active = append(active, r)
		}
	}
	retire := func(r Sealed, at, unpublish time.Time) Sealed {
		r.RetiredAt = at
		if r.UnpublishAt.IsZero() || unpublish.Before(r.UnpublishAt) {
			r.UnpublishAt = unpublish
		}
		fixes = append(fixes, r)
		return r
	}

	// The newest active key is current. Any older active key counts as
	// retired when the next key started to sign, with the normal KeepAfter.
	sort.SliceStable(active, func(i, j int) bool { return active[i].ActivatedAt.After(active[j].ActivatedAt) })
	for i := 1; i < len(active); i++ {
		at := minTime(active[i-1].ActivatedAt, now)
		retired = append(retired, retire(active[i], at, at.Add(k.opts.KeepAfter)))
	}
	if len(active) > 0 {
		r := active[0]
		if r.ActivatedAt.After(now) { // a clock that ran ahead must not stop rotation
			r.ActivatedAt = now
			fixes = append(fixes, r)
		}
		e, err := k.load(r)
		switch {
		case err == nil:
			out.st.current, haveCurrent = e, true
			if !r.UnpublishAt.IsZero() {
				out.marked = r.KID
			}
		case !repair:
			if !initial {
				return loaded{}, fmt.Errorf("%w (key %s)", ErrOpenKey, r.KID)
			}
			return loaded{}, fmt.Errorf("%w (key %s); check the master key; if it is lost, run `hatchyard console oidc rotate --now`", ErrOpenKey, r.KID)
		default:
			// Its public half is still good: tokens it signed keep verifying
			// for KeepAfter.
			out.warns = append(out.warns, fmt.Sprintf("signing key %s could not be opened; it was retired and a new key made", r.KID))
			retired = append(retired, retire(r, now, now.Add(k.opts.KeepAfter)))
		}
	}

	// Only one pending key is ever made at a time; use the newest that opens.
	sort.SliceStable(pend, func(i, j int) bool { return pend[i].CreatedAt.After(pend[j].CreatedAt) })
	for _, r := range pend {
		if out.st.pending != nil {
			if repair {
				retired = append(retired, retire(r, now, now))
			}
			continue
		}
		if r.CreatedAt.After(now) {
			r.CreatedAt = now
			fixes = append(fixes, r)
		}
		e, err := k.load(r)
		if err != nil {
			if repair {
				out.warns = append(out.warns, fmt.Sprintf("pending signing key %s could not be opened; it was dropped", r.KID))
				retired = append(retired, retire(r, now, now))
			} else {
				out.warns = append(out.warns, fmt.Sprintf("pending signing key %s could not be opened; it is not used", r.KID))
			}
			continue
		}
		out.st.pending = &e
	}

	if !haveCurrent {
		if !initial {
			return loaded{}, fmt.Errorf("%w: the store has no signing key", ErrOpenKey)
		}
		if out.st.pending != nil {
			e := *out.st.pending
			e.row.ActivatedAt = now
			out.st.current, out.st.pending = e, nil
		} else {
			e, err := k.generate(now)
			if err != nil {
				return loaded{}, err
			}
			e.row.ActivatedAt = now
			out.st.current = e
		}
		fixes = append(fixes, out.st.current.row)
	}

	sort.SliceStable(retired, func(i, j int) bool { return retired[i].RetiredAt.After(retired[j].RetiredAt) })
	for _, r := range retired {
		if !now.Before(r.UnpublishAt) {
			continue // no longer published (tombstones too)
		}
		pub, err := parsePublic(r, k.opts.KIDPrefix)
		if err != nil {
			out.warns = append(out.warns, fmt.Sprintf("retired signing key %s is damaged; it was taken out of the key set", r.KID))
			r.UnpublishAt = now
			fixes = append(fixes, r)
			continue
		}
		out.st.retired = append(out.st.retired, entry{row: r, pub: pub})
	}

	if initial && len(fixes) > 0 {
		if err := k.store.SaveAll(ctx, dedupe(fixes)...); err != nil {
			return loaded{}, fmt.Errorf("oidckeys: save keys: %w", err)
		}
	}
	return out, nil
}

// dedupe keeps the last version of each row.
func dedupe(rows []Sealed) []Sealed {
	idx := map[string]int{}
	var out []Sealed
	for _, r := range rows {
		if i, ok := idx[r.KID]; ok {
			out[i] = r
			continue
		}
		idx[r.KID] = len(out)
		out = append(out, r)
	}
	return out
}

func minTime(a, b time.Time) time.Time {
	if a.After(b) {
		return b
	}
	return a
}

// Current returns the stored row of the current key (sealed form only).
func (k *Keys) Current() Sealed {
	k.mu.RLock()
	defer k.mu.RUnlock()
	return k.st.current.row
}

// Pending returns the stored row of the pending key, if there is one.
func (k *Keys) Pending() (Sealed, bool) {
	k.mu.RLock()
	defer k.mu.RUnlock()
	if k.st.pending == nil {
		return Sealed{}, false
	}
	return k.st.pending.row, true
}

// blockedLocked reports whether the current key was reported compromised
// and not yet replaced.
func (k *Keys) blockedLocked() bool {
	return k.blocked != "" && k.blocked == k.st.current.row.KID
}

// Sign makes a compact JWS (alg ES256, kid, typ Options.Typ) over claims with the
// current key. A []byte or json.RawMessage is used as the payload as is;
// anything else is marshalled to JSON. It fails with ErrCompromised while a
// RetireNow of the current key has not succeeded.
func (k *Keys) Sign(claims any) (string, error) {
	var payload []byte
	switch c := claims.(type) {
	case []byte:
		payload = c
	case json.RawMessage:
		payload = c
	default:
		b, err := json.Marshal(claims)
		if err != nil {
			return "", fmt.Errorf("oidckeys: encode claims: %w", err)
		}
		payload = b
	}
	k.mu.RLock()
	kid, sk, blocked := k.st.current.row.KID, k.st.current.sk, k.blockedLocked()
	k.mu.RUnlock()
	if blocked {
		return "", ErrCompromised
	}
	signer, err := jose.NewSigner(
		jose.SigningKey{Algorithm: jose.ES256, Key: jose.JSONWebKey{Key: sk.priv, KeyID: kid}},
		(&jose.SignerOptions{}).WithType(jose.ContentType(k.opts.Typ)),
	)
	if err != nil {
		return "", fmt.Errorf("oidckeys: make signer: %w", err)
	}
	obj, err := signer.Sign(payload)
	if err != nil {
		return "", fmt.Errorf("oidckeys: sign: %w", err)
	}
	tok, err := obj.CompactSerialize()
	if err != nil {
		return "", fmt.Errorf("oidckeys: serialize: %w", err)
	}
	return tok, nil
}

// JWKS returns the public key set as JSON: the current key, then the pending
// key, then every retired key still inside KeepAfter. While the current key
// is reported compromised and not yet replaced, it and the pending key are
// left out. It never holds private fields.
func (k *Keys) JWKS() []byte {
	now := k.opts.Now()
	k.mu.RLock()
	set := jose.JSONWebKeySet{Keys: []jose.JSONWebKey{}}
	if !k.blockedLocked() {
		set.Keys = append(set.Keys, k.st.current.pub)
		if k.st.pending != nil {
			set.Keys = append(set.Keys, k.st.pending.pub)
		}
	}
	for _, e := range k.st.retired {
		if now.Before(e.row.UnpublishAt) {
			set.Keys = append(set.Keys, e.pub)
		}
	}
	k.mu.RUnlock()
	b, err := json.Marshal(set)
	if err != nil {
		// Public EC keys always marshal; keep the endpoint answering anyway.
		return []byte(`{"keys":[]}`)
	}
	return b
}

// RotateIfDue is for the hourly sweep. Once the current key is MaxAge minus
// PrePublish old and no key is pending, it makes a pending key (published,
// not signing). The pending key starts to sign once the current key is
// MaxAge old AND the pending key has been published for PrePublish; the old
// key then stays published for KeepAfter. A late sweep delays rotation by
// at most PrePublish and never skips the pre-publish. While the current key
// is reported compromised it does what RetireNow does. It reports whether
// the signing key changed. An error that Is ErrStaleUpdate means another
// process changed the keys first: Reload and try again, no alert needed.
func (k *Keys) RotateIfDue(ctx context.Context) (bool, error) {
	now := k.opts.Now()
	k.mu.RLock()
	needFresh := k.blockedLocked() ||
		(k.st.pending == nil && now.Sub(k.st.current.row.ActivatedAt) >= k.opts.MaxAge-k.opts.PrePublish)
	k.mu.RUnlock()
	var fresh *entry
	var genErr error
	if needFresh {
		e, err := k.generate(now) // outside the lock
		fresh, genErr = &e, err
	}

	k.mu.Lock()
	defer k.mu.Unlock()
	if k.blockedLocked() {
		if err := k.replaceCompromisedLocked(ctx, now, fresh, genErr); err != nil {
			return false, err
		}
		return true, nil
	}
	age := now.Sub(k.st.current.row.ActivatedAt)
	if k.st.pending == nil {
		if age < k.opts.MaxAge-k.opts.PrePublish {
			return false, nil
		}
		if genErr != nil {
			return false, genErr
		}
		if fresh == nil {
			return false, nil // the state changed meanwhile; the next sweep makes it
		}
		if err := k.store.SaveAll(ctx, fresh.row); err != nil {
			return false, fmt.Errorf("oidckeys: save pending key: %w", err)
		}
		k.st.pending = fresh
		k.gen++
		return false, nil
	}
	if age < k.opts.MaxAge || now.Sub(k.st.pending.row.CreatedAt) < k.opts.PrePublish {
		return false, nil
	}
	if err := k.activateLocked(ctx, now, *k.st.pending, false, k.opts.KeepAfter, false); err != nil {
		return false, err
	}
	return true, nil
}

// Rotate changes the signing key now: the pending key if there is one,
// otherwise a new key. The old key stays published for KeepAfter. While the
// current key is reported compromised it does what RetireNow does. On any
// store error nothing changes.
func (k *Keys) Rotate(ctx context.Context) error {
	now := k.opts.Now()
	fresh, genErr := k.generate(now) // outside the lock; unused if a key is pending
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.blockedLocked() {
		return k.replaceCompromisedLocked(ctx, now, &fresh, genErr)
	}
	if k.st.pending != nil {
		return k.activateLocked(ctx, now, *k.st.pending, false, k.opts.KeepAfter, false)
	}
	if genErr != nil {
		return genErr
	}
	return k.activateLocked(ctx, now, fresh, false, k.opts.KeepAfter, false)
}

// RetireNow is for a compromised key: a new key signs at once, and the old
// key and any pending key leave the JWKS at once, so tokens the old key
// signed stop verifying. It first marks the old key in the store, so the
// block survives a restart; until the replacement is saved (by a retry, or
// by the next Rotate or RotateIfDue), Sign refuses with ErrCompromised.
func (k *Keys) RetireNow(ctx context.Context) error {
	now := k.opts.Now()
	fresh, genErr := k.generate(now)
	k.mu.Lock()
	defer k.mu.Unlock()
	cur := k.st.current.row
	k.blocked = cur.KID
	var markErr error
	if cur.UnpublishAt.IsZero() || cur.UnpublishAt.After(now) {
		m := cur
		m.UnpublishAt = now
		if markErr = k.store.Save(ctx, m); markErr == nil {
			k.st.current.row = m
			k.gen++
		} else {
			markErr = fmt.Errorf("oidckeys: mark key compromised: %w", markErr)
		}
		// On error go on: the replacement below may still work, and the
		// block in memory holds either way.
	}
	if err := k.replaceCompromisedLocked(ctx, now, &fresh, genErr); err != nil {
		return errors.Join(err, markErr)
	}
	return nil
}

// replaceCompromisedLocked makes fresh current, drops any pending key and
// takes the old key, and every older key still published, out of the JWKS
// at once. On failure the block stays.
func (k *Keys) replaceCompromisedLocked(ctx context.Context, now time.Time, fresh *entry, genErr error) error {
	if genErr != nil {
		return fmt.Errorf("%w: %w", ErrCompromised, genErr)
	}
	if fresh == nil {
		return ErrCompromised
	}
	if err := k.activateLocked(ctx, now, *fresh, true, 0, true); err != nil {
		return fmt.Errorf("%w: %w", ErrCompromised, err)
	}
	k.blocked = ""
	return nil
}

// activateLocked makes next current in one SaveAll: next activated, any
// pending key dropped (when dropPending, or unless next is it), and the old
// key retired with keep (never later than an UnpublishAt it already has).
// With unpublishAll every retired key still published leaves the JWKS now.
// Memory changes only when the save worked.
func (k *Keys) activateLocked(ctx context.Context, now time.Time, next entry, dropPending bool, keep time.Duration, unpublishAll bool) error {
	next.row.ActivatedAt = now
	rows := []Sealed{next.row}
	if p := k.st.pending; p != nil && (dropPending || p.row.KID != next.row.KID) {
		d := p.row
		d.RetiredAt, d.UnpublishAt = now, now
		rows = append(rows, d)
	}
	old := k.st.current
	old.row.RetiredAt = now
	if until := now.Add(keep); old.row.UnpublishAt.IsZero() || until.Before(old.row.UnpublishAt) {
		old.row.UnpublishAt = until
	}
	rows = append(rows, old.row)
	if unpublishAll {
		for _, e := range k.st.retired {
			if now.Before(e.row.UnpublishAt) {
				r := e.row
				r.UnpublishAt = now
				rows = append(rows, r)
			}
		}
	}
	// The package refuses what it can already see is backwards; the store
	// checks again against what is really stored.
	prevs := map[string]Sealed{old.row.KID: k.st.current.row}
	if p := k.st.pending; p != nil {
		prevs[p.row.KID] = p.row
	}
	for _, e := range k.st.retired {
		prevs[e.row.KID] = e.row
	}
	for _, r := range rows {
		if prev, ok := prevs[r.KID]; ok {
			if err := CheckUpdate(prev, r); err != nil {
				return err
			}
		}
	}
	if err := k.store.SaveAll(ctx, dedupe(rows)...); err != nil {
		return fmt.Errorf("oidckeys: save key change: %w", err)
	}

	old.sk = signingKey{} // a retired key never signs again; drop the private half
	kept := []entry{old}
	for _, e := range k.st.retired {
		if !unpublishAll && now.Before(e.row.UnpublishAt) {
			kept = append(kept, e)
		}
	}
	k.st = state{current: next, retired: kept}
	k.gen++
	return nil
}

// Prune turns rows the provider no longer needs into tombstones (see
// KeyStore): retired keys unpublished more than PrePublish+KeepAfter ago,
// and pending rows older than that (a working pending key signs within
// PrePublish of being made). The console's sweep calls it.
func (k *Keys) Prune(ctx context.Context) error {
	before := k.opts.Now().Add(-(k.opts.PrePublish + k.opts.KeepAfter))
	if err := k.store.Prune(ctx, before); err != nil {
		return fmt.Errorf("oidckeys: prune keys: %w", err)
	}
	return nil
}

// String, GoString, LogValue and MarshalJSON keep a Keys printed by mistake
// down to its kids.
func (k *Keys) String() string {
	c := k.Current()
	return "oidckeys.Keys{current: " + c.KID + "}"
}

// GoString implements fmt.GoStringer.
func (k *Keys) GoString() string { return k.String() }

// LogValue implements slog.LogValuer.
func (k *Keys) LogValue() slog.Value {
	return slog.GroupValue(slog.String("current", k.Current().KID))
}

// MarshalJSON implements json.Marshaler.
func (k *Keys) MarshalJSON() ([]byte, error) {
	return json.Marshal(map[string]string{"current": k.Current().KID})
}

// generate makes and seals a new P-256 key (pending: not activated). It does
// not save it.
func (k *Keys) generate(now time.Time) (entry, error) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), k.opts.Rand)
	if err != nil {
		return entry{}, errors.New("oidckeys: could not make a key")
	}
	pub := jose.JSONWebKey{Key: &priv.PublicKey, Algorithm: string(jose.ES256), Use: "sig"}
	kid, err := thumbprint(pub)
	if err != nil {
		return entry{}, err
	}
	kid = k.opts.KIDPrefix + kid
	pub.KeyID = kid
	pubJSON, err := pub.MarshalJSON()
	if err != nil {
		return entry{}, errors.New("oidckeys: could not encode the public key")
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return entry{}, errors.New("oidckeys: could not encode the key")
	}
	sealed, err := k.sealer.Seal(der, aad(kid))
	clear(der)
	if err != nil {
		return entry{}, fmt.Errorf("oidckeys: seal key: %w", err)
	}
	return entry{
		row: Sealed{KID: kid, PublicJWK: pubJSON, Sealed: sealed, CreatedAt: now},
		pub: pub,
		sk:  signingKey{priv: priv},
	}, nil
}

// load checks a stored row and opens its private half.
func (k *Keys) load(r Sealed) (entry, error) {
	pub, err := parsePublic(r, k.opts.KIDPrefix)
	if err != nil {
		return entry{}, err
	}
	der, err := k.sealer.Open(r.Sealed, aad(r.KID))
	if err != nil {
		return entry{}, ErrOpenKey
	}
	parsed, err := x509.ParsePKCS8PrivateKey(der)
	clear(der)
	if err != nil {
		return entry{}, ErrOpenKey
	}
	priv, ok := parsed.(*ecdsa.PrivateKey)
	if !ok || priv.Curve != elliptic.P256() {
		return entry{}, ErrOpenKey
	}
	want, _ := pub.Key.(*ecdsa.PublicKey)
	if want == nil || !priv.PublicKey.Equal(want) {
		return entry{}, ErrOpenKey
	}
	return entry{row: r, pub: pub, sk: signingKey{priv: priv}}, nil
}

// parsePublic reads a row's public JWK and checks it is public, P-256 and
// matches the kid.
func parsePublic(r Sealed, prefix string) (jose.JSONWebKey, error) {
	var pub jose.JSONWebKey
	if err := pub.UnmarshalJSON(r.PublicJWK); err != nil || !pub.IsPublic() || !pub.Valid() {
		return jose.JSONWebKey{}, ErrBadKeyRow
	}
	ec, ok := pub.Key.(*ecdsa.PublicKey)
	if !ok || ec.Curve != elliptic.P256() {
		return jose.JSONWebKey{}, ErrBadKeyRow
	}
	tp, err := thumbprint(pub)
	if err != nil || prefix+tp != r.KID || pub.KeyID != r.KID {
		return jose.JSONWebKey{}, ErrBadKeyRow
	}
	pub.Algorithm, pub.Use = string(jose.ES256), "sig"
	return pub, nil
}

func thumbprint(pub jose.JSONWebKey) (string, error) {
	tp, err := pub.Thumbprint(crypto.SHA256)
	if err != nil {
		return "", errors.New("oidckeys: could not compute the key thumbprint")
	}
	return base64.RawURLEncoding.EncodeToString(tp), nil
}

func aad(kid string) []byte {
	return []byte("oidc-key:" + kid)
}
