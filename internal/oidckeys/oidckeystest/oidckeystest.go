// Package oidckeystest checks that a KeyStore keeps the oidckeys contract:
// SaveAll applies all rows or none, rows only move forward (CheckUpdate), and
// Prune removes or tombstones only rows that are no longer needed.
package oidckeystest

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/oidckeys"
)

var t0 = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

// row makes a test row. The key bytes are placeholders: stores never read them.
func row(kid string) oidckeys.Sealed {
	return oidckeys.Sealed{
		KID:       kid,
		PublicJWK: []byte(`{"kid":"` + kid + `"}`),
		Sealed:    []byte("sealed-" + kid),
		CreatedAt: t0,
	}
}

func load(t *testing.T, s oidckeys.KeyStore) map[string]oidckeys.Sealed {
	t.Helper()
	rows, err := s.Load(context.Background())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	m := map[string]oidckeys.Sealed{}
	for _, r := range rows {
		m[r.KID] = r
	}
	return m
}

func same(a, b oidckeys.Sealed) bool {
	return a.KID == b.KID && bytes.Equal(a.PublicJWK, b.PublicJWK) && bytes.Equal(a.Sealed, b.Sealed) &&
		a.CreatedAt.Equal(b.CreatedAt) && a.ActivatedAt.Equal(b.ActivatedAt) &&
		a.RetiredAt.Equal(b.RetiredAt) && a.UnpublishAt.Equal(b.UnpublishAt)
}

// StoreConformance runs the KeyStore contract against stores made by
// newStore. Each subtest gets a fresh, empty store.
func StoreConformance(t *testing.T, newStore func(t *testing.T) oidckeys.KeyStore) {
	ctx := context.Background()

	t.Run("SaveLoadReplace", func(t *testing.T) {
		s := newStore(t)
		a := row("a")
		if err := s.Save(ctx, a); err != nil {
			t.Fatal(err)
		}
		if got := load(t, s); len(got) != 1 || !same(got["a"], a) {
			t.Fatalf("Load after Save: %+v", got)
		}
		a.ActivatedAt = t0.Add(time.Hour)
		if err := s.Save(ctx, a); err != nil {
			t.Fatal(err)
		}
		if got := load(t, s); len(got) != 1 || !same(got["a"], a) {
			t.Fatal("Save did not replace the row with the same KID")
		}
	})

	t.Run("SaveAllIsAtomic", func(t *testing.T) {
		s := newStore(t)
		a := row("a")
		a.ActivatedAt, a.RetiredAt, a.UnpublishAt = t0, t0.Add(time.Hour), t0.Add(time.Hour)
		if err := s.SaveAll(ctx, a, row("b")); err != nil {
			t.Fatal(err)
		}
		back := a
		back.RetiredAt, back.UnpublishAt = time.Time{}, time.Time{} // refused
		err := s.SaveAll(ctx, row("c"), back)
		if !errors.Is(err, oidckeys.ErrStaleUpdate) {
			t.Fatalf("want ErrStaleUpdate, got %v", err)
		}
		got := load(t, s)
		if _, ok := got["c"]; ok || !same(got["a"], a) {
			t.Fatal("a refused SaveAll applied part of its rows")
		}
	})

	t.Run("ForwardOnly", func(t *testing.T) {
		retired := row("a")
		retired.ActivatedAt, retired.RetiredAt, retired.UnpublishAt = t0, t0.Add(time.Hour), t0.Add(2*time.Hour)
		marked := row("m")
		marked.ActivatedAt, marked.UnpublishAt = t0, t0.Add(time.Hour)
		active := row("x")
		active.ActivatedAt = t0

		type change struct {
			name string
			prev oidckeys.Sealed
			edit func(r *oidckeys.Sealed)
		}
		for _, c := range []change{
			{"un-retire", retired, func(r *oidckeys.Sealed) { r.RetiredAt, r.UnpublishAt = time.Time{}, time.Time{} }},
			{"retire later", retired, func(r *oidckeys.Sealed) { r.RetiredAt = r.RetiredAt.Add(time.Hour) }},
			{"extend", retired, func(r *oidckeys.Sealed) { r.UnpublishAt = r.UnpublishAt.Add(time.Hour) }},
			{"clear mark", marked, func(r *oidckeys.Sealed) { r.UnpublishAt = time.Time{} }},
			{"pending again", active, func(r *oidckeys.Sealed) { r.ActivatedAt = time.Time{} }},
			{"key changed", active, func(r *oidckeys.Sealed) { r.Sealed = []byte("other") }},
		} {
			s := newStore(t)
			if err := s.Save(ctx, c.prev); err != nil {
				t.Fatal(err)
			}
			next := c.prev
			c.edit(&next)
			if err := s.Save(ctx, next); !errors.Is(err, oidckeys.ErrStaleUpdate) {
				t.Errorf("%s: want ErrStaleUpdate, got %v", c.name, err)
			}
			if got := load(t, s); !same(got[c.prev.KID], c.prev) {
				t.Errorf("%s: refused update changed the row", c.name)
			}
		}
		// Moving UnpublishAt earlier is allowed.
		s := newStore(t)
		if err := s.Save(ctx, retired); err != nil {
			t.Fatal(err)
		}
		earlier := retired
		earlier.UnpublishAt = retired.RetiredAt
		if err := s.Save(ctx, earlier); err != nil {
			t.Fatalf("moving UnpublishAt earlier refused: %v", err)
		}
	})

	t.Run("Prune", func(t *testing.T) {
		s := newStore(t)
		cut := t0.Add(48 * time.Hour)
		gone := row("gone") // retired, unpublished before the cutoff
		gone.ActivatedAt, gone.RetiredAt, gone.UnpublishAt = t0, t0.Add(time.Hour), t0.Add(2*time.Hour)
		kept := row("kept") // retired, still needed
		kept.ActivatedAt, kept.RetiredAt, kept.UnpublishAt = t0, cut.Add(-time.Hour), cut.Add(time.Hour)
		cur := row("cur") // current, old
		cur.ActivatedAt = t0
		marked := row("marked") // current, marked compromised long ago
		marked.ActivatedAt, marked.UnpublishAt = t0.Add(time.Minute), t0.Add(time.Hour)
		stale := row("stale") // pending, old
		fresh := row("fresh") // pending, new
		fresh.CreatedAt = cut.Add(time.Hour)
		if err := s.SaveAll(ctx, gone, kept, cur, marked, stale, fresh); err != nil {
			t.Fatal(err)
		}
		if err := s.Prune(ctx, cut); err != nil {
			t.Fatal(err)
		}
		got := load(t, s)
		for _, r := range []oidckeys.Sealed{kept, cur, marked, fresh} {
			if !same(got[r.KID], r) {
				t.Errorf("Prune changed %s", r.KID)
			}
		}
		if r, ok := got["gone"]; ok {
			if len(r.PublicJWK) != 0 || len(r.Sealed) != 0 || r.RetiredAt.IsZero() {
				t.Error("pruned retired row kept its key or lost its retirement")
			}
			if err := s.Save(ctx, gone); !errors.Is(err, oidckeys.ErrStaleUpdate) {
				t.Errorf("tombstone let the key be written back: %v", err)
			}
		}
		if r, ok := got["stale"]; ok {
			if len(r.PublicJWK) != 0 || len(r.Sealed) != 0 || r.RetiredAt.IsZero() || r.UnpublishAt.After(cut) {
				t.Error("pruned pending row is not a retired tombstone")
			}
		}
	})
}
