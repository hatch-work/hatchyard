// Package oidckeystest checks that a KeyStore keeps the oidckeys contract:
// SaveAll applies all rows or none, rows only move forward (CheckUpdate), and
// Prune removes or tombstones only rows that are no longer needed.
package oidckeystest

import (
	"bytes"
	"context"
	"errors"
	"sync"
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

	t.Run("TimesRoundTrip", func(t *testing.T) {
		s := newStore(t)
		zone := time.FixedZone("example", -(3*3600 + 1800))
		at := time.Date(2026, 3, 4, 5, 6, 7, 123456000, zone) // microseconds, not UTC
		a := row("a")
		a.CreatedAt, a.ActivatedAt, a.RetiredAt, a.UnpublishAt = at, at.Add(time.Microsecond), at.Add(time.Hour), at.Add(25*time.Hour)
		if err := s.Save(ctx, a); err != nil {
			t.Fatal(err)
		}
		if got := load(t, s)["a"]; !same(got, a) {
			t.Fatalf("times changed on the way through the store: %+v", got)
		}
		// Saving the same row again, as loaded, is not refused.
		if err := s.Save(ctx, load(t, s)["a"]); err != nil {
			t.Fatalf("saving a loaded row back refused: %v", err)
		}
	})

	t.Run("ConflictingWritesOneWins", func(t *testing.T) {
		for i := 0; i < 20; i++ {
			s := newStore(t)
			one, two := row("c"), row("c")
			one.Sealed, two.Sealed = []byte("one"), []byte("two")
			errs := make([]error, 2)
			var wg sync.WaitGroup
			start := make(chan struct{})
			for j, rows := range [][]oidckeys.Sealed{{one, row("d1")}, {two, row("d2")}} {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					errs[j] = s.SaveAll(ctx, rows...)
				}()
			}
			close(start)
			wg.Wait()
			got := load(t, s)
			switch {
			case errs[0] == nil && errors.Is(errs[1], oidckeys.ErrStaleUpdate):
				if !same(got["c"], one) || got["d2"].KID != "" || got["d1"].KID == "" {
					t.Fatal("loser's rows were written")
				}
			case errs[1] == nil && errors.Is(errs[0], oidckeys.ErrStaleUpdate):
				if !same(got["c"], two) || got["d1"].KID != "" || got["d2"].KID == "" {
					t.Fatal("loser's rows were written")
				}
			default:
				t.Fatalf("want exactly one winner and ErrStaleUpdate, got %v and %v", errs[0], errs[1])
			}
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
		edge := row("edge") // retired, UnpublishAt exactly the cutoff: pruned
		edge.ActivatedAt, edge.RetiredAt, edge.UnpublishAt = t0, cut.Add(-time.Hour), cut
		edgePending := row("edge-pending") // pending, CreatedAt exactly the cutoff: kept
		edgePending.CreatedAt = cut
		dropped := row("dropped") // pending that was dropped unused
		dropped.RetiredAt, dropped.UnpublishAt = t0.Add(time.Hour), t0.Add(time.Hour)
		if err := s.SaveAll(ctx, gone, kept, cur, marked, stale, fresh, edge, edgePending, dropped); err != nil {
			t.Fatal(err)
		}
		if err := s.Prune(ctx, cut); err != nil {
			t.Fatal(err)
		}
		got := load(t, s)
		for _, r := range []oidckeys.Sealed{kept, cur, marked, fresh, edgePending} {
			if !same(got[r.KID], r) {
				t.Errorf("Prune changed %s", r.KID)
			}
		}
		for _, orig := range []oidckeys.Sealed{gone, edge, dropped} {
			r, ok := got[orig.KID]
			if !ok {
				continue // deleted
			}
			if len(r.PublicJWK) != 0 || len(r.Sealed) != 0 || r.RetiredAt.IsZero() {
				t.Errorf("%s: pruned row kept its key or lost its retirement", orig.KID)
			}
			if err := s.Save(ctx, orig); !errors.Is(err, oidckeys.ErrStaleUpdate) {
				t.Errorf("%s: tombstone let the key be written back: %v", orig.KID, err)
			}
		}
		if r, ok := got["stale"]; ok {
			if len(r.PublicJWK) != 0 || len(r.Sealed) != 0 || r.RetiredAt.IsZero() || r.UnpublishAt.After(cut) {
				t.Error("pruned pending row is not a retired tombstone")
			}
		}
	})
}
