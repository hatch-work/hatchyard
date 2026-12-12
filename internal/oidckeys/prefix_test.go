package oidckeys

import (
	"errors"
	"strings"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
)

// A key set with a kid prefix and a typ: every kid starts with the prefix,
// tokens carry the typ, the keys load again from the store, survive a
// rotation, and a key set without the prefix refuses the rows.
func TestKIDPrefixAndTyp(t *testing.T) {
	f := newFixture(t)
	opts := Options{Now: f.c.Now, KIDPrefix: "at-", Typ: "at+jwt"}
	k, err := New(ctx, f.st, f.s, opts)
	if err != nil {
		t.Fatal(err)
	}
	for _, kid := range jwksKIDs(t, k) {
		if !strings.HasPrefix(kid, "at-") {
			t.Fatalf("kid %q has no prefix", kid)
		}
	}
	tok, err := k.Sign(map[string]string{"sub": "1"})
	if err != nil {
		t.Fatal(err)
	}
	obj, err := jose.ParseSignedCompact(tok, []jose.SignatureAlgorithm{jose.ES256})
	if err != nil {
		t.Fatal(err)
	}
	h := obj.Signatures[0].Header
	if typ, _ := h.ExtraHeaders[jose.HeaderType].(string); typ != "at+jwt" || !strings.HasPrefix(h.KeyID, "at-") {
		t.Fatalf("header typ %v kid %q", h.ExtraHeaders[jose.HeaderType], h.KeyID)
	}
	// Loaded again from the store, the same key signs.
	k2, err := New(ctx, f.st, f.s, opts)
	if err != nil {
		t.Fatal(err)
	}
	if signedKID(t, k2) != h.KeyID {
		t.Fatal("the key changed on reload")
	}
	f.c.Add(31 * 24 * time.Hour)
	if err := k2.Rotate(ctx); err != nil {
		t.Fatal(err)
	}
	if kid := signedKID(t, k2); kid == h.KeyID || !strings.HasPrefix(kid, "at-") {
		t.Fatalf("rotated kid %q", kid)
	}
	// The ID-token key set (no prefix) does not take these rows as its own.
	if _, err := New(ctx, f.st, f.s, Options{Now: f.c.Now}); err == nil {
		t.Fatal("a key set without the prefix loaded prefixed rows")
	}
	if _, err := New(ctx, newMemStore(), f.s, Options{KIDPrefix: "a b"}); !errors.Is(err, ErrKIDPrefix) {
		t.Fatalf("bad prefix: %v", err)
	}
}

// Without options, tokens keep typ JWT.
func TestDefaultTypIsJWT(t *testing.T) {
	f := newFixture(t)
	k := f.keys(t)
	tok, err := k.Sign(map[string]string{"sub": "1"})
	if err != nil {
		t.Fatal(err)
	}
	obj, _ := jose.ParseSignedCompact(tok, []jose.SignatureAlgorithm{jose.ES256})
	if typ, _ := obj.Signatures[0].Header.ExtraHeaders[jose.HeaderType].(string); typ != "JWT" {
		t.Fatalf("typ %q", typ)
	}
}
