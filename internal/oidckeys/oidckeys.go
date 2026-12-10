// Package oidckeys keeps the ES256 (P-256) keys the console's OpenID provider
// signs ID tokens with: it makes, seals, rotates and publishes them.
//
// The private half of every key is sealed by a Sealer the caller supplies
// (the console passes its master-key sealer), with additional data
// "oidc-key:<kid>", so a sealed key cannot be swapped onto another row. The
// package never sees the master key. The kid is the RFC 7638 thumbprint of
// the public key.
//
// A key moves through three states:
//
//   - pending: published in the JWKS but not signing yet. RotateIfDue makes
//     one PrePublish (24h) before the current key reaches MaxAge (30 days),
//     so clients that cache the JWKS already know it when it starts to sign.
//   - current: the one key that signs.
//   - retired: stopped signing; still published for KeepAfter (24h) so tokens
//     it signed keep verifying, then gone from the JWKS.
//
// RetireNow is for a compromised key: a fresh key signs at once and the old
// key (and any pending key) leaves the JWKS at once.
package oidckeys

import (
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
	KID       string // RFC 7638 thumbprint, base64url SHA-256
	PublicJWK []byte // the public key as a JWK (JSON); never holds "d"
	Sealed    []byte // the PKCS#8 private key, sealed with aad "oidc-key:<kid>"

	CreatedAt   time.Time // also when it was first published
	ActivatedAt time.Time // when it started to sign; zero while pending
	RetiredAt   time.Time // when it stopped signing (or was dropped unused)
	UnpublishAt time.Time // when a retired key leaves the JWKS
}

// KeyStore persists keys. Save inserts or replaces the row with the same KID.
type KeyStore interface {
	Load(ctx context.Context) ([]Sealed, error)
	Save(ctx context.Context, k Sealed) error
}

// Sealer seals and opens private keys. aad must match between Seal and Open.
// It has the same shape as the console's internal/seal.Sealer.
type Sealer interface {
	Seal(plaintext, aad []byte) ([]byte, error)
	Open(sealed, aad []byte) ([]byte, error)
}

// Options tune a Keys. Zero values take the defaults.
type Options struct {
	// PrePublish is how long before it signs a new key is in the JWKS.
	PrePublish time.Duration
	// KeepAfter is how long a key stays in the JWKS after it stops signing.
	KeepAfter time.Duration
	// MaxAge is how long a key signs before RotateIfDue replaces it.
	MaxAge time.Duration
	// Now is the clock used by JWKS and New. Default time.Now.
	Now func() time.Time
	// Rand is the entropy source for new keys. Default crypto/rand.Reader.
	Rand io.Reader
}

// SigningKey is a key with its private half opened.
type SigningKey struct {
	KID     string
	Private *ecdsa.PrivateKey
}

// Errors. None of them, nor any error this package returns, carries key
// material.
var (
	ErrNoStore   = errors.New("oidckeys: a key store and a sealer are needed")
	ErrOpenKey   = errors.New("oidckeys: a signing key could not be opened (wrong master key or damaged row)")
	ErrBadKeyRow = errors.New("oidckeys: a stored signing key is not valid")
)

// entry is a key held in memory. sk is set for the current and pending keys.
type entry struct {
	row Sealed
	pub jose.JSONWebKey
	sk  SigningKey
}

// Keys holds the signing keys. It is safe for concurrent use.
type Keys struct {
	store  KeyStore
	sealer Sealer
	opts   Options

	mu      sync.RWMutex
	current entry
	pending *entry
	retired []entry // newest first; may hold expired ones until pruned
}

// New loads the keys from store. With no usable current key it makes one,
// saves it and uses it. It fails when the current or pending key cannot be
// opened: the provider never runs without a key it can sign with.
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
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Rand == nil {
		opts.Rand = rand.Reader
	}
	k := &Keys{store: store, sealer: sealer, opts: opts}

	rows, err := store.Load(ctx)
	if err != nil {
		return nil, fmt.Errorf("oidckeys: load keys: %w", err)
	}
	now := opts.Now()

	var active, pending, retired []Sealed
	for _, r := range rows {
		switch {
		case !r.RetiredAt.IsZero():
			retired = append(retired, r)
		case r.ActivatedAt.IsZero():
			pending = append(pending, r)
		default:
			active = append(active, r)
		}
	}

	// The newest active key is current. Any older active key (left by an
	// activation whose second save failed) counts as retired when the next
	// key started to sign, with the normal KeepAfter.
	sort.SliceStable(active, func(i, j int) bool { return active[i].ActivatedAt.After(active[j].ActivatedAt) })
	for i := 1; i < len(active); i++ {
		r := active[i]
		r.RetiredAt = active[i-1].ActivatedAt
		r.UnpublishAt = r.RetiredAt.Add(opts.KeepAfter)
		retired = append(retired, r)
	}
	sort.SliceStable(retired, func(i, j int) bool { return retired[i].RetiredAt.After(retired[j].RetiredAt) })
	for _, r := range retired {
		if !now.Before(r.UnpublishAt) {
			continue // no longer published
		}
		pub, err := parsePublic(r)
		if err != nil {
			return nil, err
		}
		k.retired = append(k.retired, entry{row: r, pub: pub})
	}

	// Only one pending key is ever made at a time; keep the newest.
	if len(pending) > 0 {
		sort.SliceStable(pending, func(i, j int) bool { return pending[i].CreatedAt.After(pending[j].CreatedAt) })
		e, err := k.load(pending[0])
		if err != nil {
			return nil, err
		}
		k.pending = &e
	}

	if len(active) == 0 {
		e, err := k.generate(now)
		if err != nil {
			return nil, err
		}
		e.row.ActivatedAt = now
		if err := store.Save(ctx, e.row); err != nil {
			return nil, fmt.Errorf("oidckeys: save new key: %w", err)
		}
		k.current = e
		return k, nil
	}
	cur, err := k.load(active[0])
	if err != nil {
		return nil, err
	}
	k.current = cur
	return k, nil
}

// Current returns the key that signs now.
func (k *Keys) Current() SigningKey {
	k.mu.RLock()
	defer k.mu.RUnlock()
	return k.current.sk
}

// CurrentInfo returns the stored row of the current key (sealed form only).
func (k *Keys) CurrentInfo() Sealed {
	k.mu.RLock()
	defer k.mu.RUnlock()
	return k.current.row
}

// PendingInfo returns the stored row of the pending key, if there is one.
func (k *Keys) PendingInfo() (Sealed, bool) {
	k.mu.RLock()
	defer k.mu.RUnlock()
	if k.pending == nil {
		return Sealed{}, false
	}
	return k.pending.row, true
}

// Sign makes a compact JWS (alg ES256, kid, typ JWT) over claims with the
// current key. A []byte or json.RawMessage is used as the payload as is;
// anything else is marshalled to JSON.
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
	cur := k.Current()
	signer, err := jose.NewSigner(
		jose.SigningKey{Algorithm: jose.ES256, Key: jose.JSONWebKey{Key: cur.Private, KeyID: cur.KID}},
		(&jose.SignerOptions{}).WithType("JWT"),
	)
	if err != nil {
		return "", errors.New("oidckeys: could not make a signer")
	}
	obj, err := signer.Sign(payload)
	if err != nil {
		return "", errors.New("oidckeys: signing failed")
	}
	return obj.CompactSerialize()
}

// JWKS returns the public key set as JSON: the current key, then the pending
// key, then every retired key still inside KeepAfter. It never holds private
// fields.
func (k *Keys) JWKS() []byte {
	now := k.opts.Now()
	k.mu.RLock()
	set := jose.JSONWebKeySet{Keys: []jose.JSONWebKey{k.current.pub}}
	if k.pending != nil {
		set.Keys = append(set.Keys, k.pending.pub)
	}
	for _, e := range k.retired {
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
// PrePublish old it makes a pending key (published, not signing). Once the
// current key is MaxAge old the pending key starts to sign and the old key
// stays published for KeepAfter. If no pending key exists by then (the
// console was down), a new key signs at once. It reports whether the signing
// key changed.
func (k *Keys) RotateIfDue(ctx context.Context, now time.Time) (bool, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	age := now.Sub(k.current.row.ActivatedAt)
	if age >= k.opts.MaxAge {
		return true, k.activateLocked(ctx, now, k.opts.KeepAfter, true)
	}
	if age >= k.opts.MaxAge-k.opts.PrePublish && k.pending == nil {
		e, err := k.generate(now)
		if err != nil {
			return false, err
		}
		if err := k.store.Save(ctx, e.row); err != nil {
			return false, fmt.Errorf("oidckeys: save pending key: %w", err)
		}
		k.pending = &e
	}
	return false, nil
}

// Rotate changes the signing key now: the pending key if there is one,
// otherwise a new key. The old key stays published for KeepAfter. On any
// store error the current key is unchanged.
func (k *Keys) Rotate(ctx context.Context, now time.Time) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.activateLocked(ctx, now, k.opts.KeepAfter, true)
}

// RetireNow is for a compromised key: a new key signs at once, and the old
// key and any pending key leave the JWKS at once, so tokens the old key
// signed stop verifying.
func (k *Keys) RetireNow(ctx context.Context, now time.Time) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.activateLocked(ctx, now, 0, false)
}

// activateLocked makes a key current. With usePending it takes the pending
// key when there is one; without, it makes a fresh key and drops any
// pending key. The old key stays published for keep. Memory changes only
// when every save worked.
func (k *Keys) activateLocked(ctx context.Context, now time.Time, keep time.Duration, usePending bool) error {
	var next entry
	if usePending && k.pending != nil {
		next = *k.pending
	} else {
		e, err := k.generate(now)
		if err != nil {
			return err
		}
		next = e
	}
	next.row.ActivatedAt = now
	// Save the new current key first: if that fails nothing changed anywhere.
	if err := k.store.Save(ctx, next.row); err != nil {
		return fmt.Errorf("oidckeys: save new key: %w", err)
	}
	if !usePending && k.pending != nil {
		// Stored as retired with UnpublishAt = now: never published again.
		d := k.pending.row
		d.RetiredAt, d.UnpublishAt = now, now
		if err := k.store.Save(ctx, d); err != nil {
			return fmt.Errorf("oidckeys: drop pending key: %w", err)
		}
	}
	old := k.current
	old.row.RetiredAt = now
	old.row.UnpublishAt = now.Add(keep)
	if err := k.store.Save(ctx, old.row); err != nil {
		// The new key is stored but the old one is not marked retired. Keep
		// signing with the old key; the next load treats it as retired when
		// the new key started, with the normal KeepAfter.
		return fmt.Errorf("oidckeys: retire previous key: %w", err)
	}

	old.sk = SigningKey{} // a retired key never signs again; drop the private half
	kept := []entry{old}
	for _, e := range k.retired {
		if now.Before(e.row.UnpublishAt) {
			kept = append(kept, e)
		}
	}
	k.retired = kept
	k.current = next
	k.pending = nil
	return nil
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
		sk:  SigningKey{KID: kid, Private: priv},
	}, nil
}

// load checks a stored row and opens its private half.
func (k *Keys) load(r Sealed) (entry, error) {
	pub, err := parsePublic(r)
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
	return entry{row: r, pub: pub, sk: SigningKey{KID: r.KID, Private: priv}}, nil
}

// parsePublic reads a row's public JWK and checks it is public, P-256 and
// matches the kid.
func parsePublic(r Sealed) (jose.JSONWebKey, error) {
	var pub jose.JSONWebKey
	if err := pub.UnmarshalJSON(r.PublicJWK); err != nil || !pub.IsPublic() || !pub.Valid() {
		return jose.JSONWebKey{}, ErrBadKeyRow
	}
	ec, ok := pub.Key.(*ecdsa.PublicKey)
	if !ok || ec.Curve != elliptic.P256() {
		return jose.JSONWebKey{}, ErrBadKeyRow
	}
	tp, err := thumbprint(pub)
	if err != nil || tp != r.KID || pub.KeyID != r.KID {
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
