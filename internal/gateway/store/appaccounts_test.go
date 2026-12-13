package store

import (
	"errors"
	"path/filepath"
	"testing"
	"time"
)

// A building block's roles: empty at first, replaced whole by the change,
// and a refused change saves nothing.
func TestBundleRoles(t *testing.T) {
	s := openTestStore(t)
	if r, err := s.BundleRoles("gitea"); err != nil || len(r) != 0 {
		t.Fatalf("empty: %v %v", r, err)
	}
	set := func(next map[string]string, fail error) (map[string]string, error) {
		return s.UpdateBundleRoles("gitea", func(map[string]string) (map[string]string, error) { return next, fail })
	}
	if _, err := set(map[string]string{"ana@example.com": "admin", "ben@example.com": "reader"}, nil); err != nil {
		t.Fatal(err)
	}
	refused := errors.New("refused")
	if _, err := set(nil, refused); !errors.Is(err, refused) {
		t.Fatalf("refused: %v", err)
	}
	if r, _ := s.BundleRoles("gitea"); len(r) != 2 || r["ben@example.com"] != "reader" {
		t.Fatalf("after a refused change: %v", r)
	}
	if r, _ := s.BundleRoles("jenkins"); len(r) != 0 {
		t.Fatalf("another block: %v", r)
	}
	if _, err := set(map[string]string{}, nil); err != nil {
		t.Fatal(err)
	}
	if r, _ := s.BundleRoles("gitea"); len(r) != 0 {
		t.Fatalf("cleared: %v", r)
	}
}

// The people version only goes up, and survives a restart.
func TestPeopleVersionSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "model.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if v, err := s.NextPeopleVersion(0); err != nil || v != 1 {
		t.Fatalf("first: %d %v", v, err)
	}
	if v, _ := s.NextPeopleVersion(10); v != 10 {
		t.Fatalf("at least 10: %d", v)
	}
	if v, _ := s.NextPeopleVersion(3); v != 11 {
		t.Fatalf("never back: %d", v)
	}
	s.Close()
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if v, _ := s.NextPeopleVersion(0); v != 12 {
		t.Fatalf("after restart: %d", v)
	}
}

func TestAppSigninAndDrops(t *testing.T) {
	s := open(t)
	if _, err := s.AppSignin("a1"); err != ErrNotFound {
		t.Fatalf("none yet: %v", err)
	}
	now := time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)
	got, err := s.UpdateAppSignin("a1", func(a *AppSignin) error {
		if a.State != "off" {
			t.Fatalf("a new one starts off: %+v", a)
		}
		a.State, a.WantOn, a.ClientID, a.Secret, a.ClientLive, a.UpdatedAt = "on", true, "a10", []byte{1, 2}, true, now
		a.People = map[int64]string{3: "cy@example.com"}
		return nil
	})
	if err != nil || got.ClientID != "a10" {
		t.Fatalf("update: %+v %v", got, err)
	}
	back, err := s.AppSignin("a1")
	if err != nil || !back.WantOn || !back.ClientLive || back.People[3] != "cy@example.com" || !back.UpdatedAt.Equal(now) || len(back.Secret) != 2 {
		t.Fatalf("read back: %+v %v", back, err)
	}

	// Queued once; a later add keeps the tries and fills a missing email.
	if err := s.AddAccountDrop("a1", 3, ""); err != nil {
		t.Fatal(err)
	}
	ds, _ := s.AccountDrops(now, 10)
	if len(ds) != 1 {
		t.Fatalf("due: %+v", ds)
	}
	if err := s.AccountDropFailed(ds[0], now, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := s.AddAccountDrop("a1", 3, "cy@example.com"); err != nil {
		t.Fatal(err)
	}
	if ds, _ := s.AccountDrops(now, 10); len(ds) != 0 {
		t.Fatalf("due before its time: %+v", ds)
	}
	ds, _ = s.AccountDrops(now.Add(time.Minute), 10)
	if len(ds) != 1 || ds[0].Tries != 1 || ds[0].Email != "cy@example.com" || !ds[0].SeenAt.Equal(now) {
		t.Fatalf("after a failure: %+v", ds)
	}
	if err := s.DeleteAppSignin("a1"); err != nil {
		t.Fatal(err)
	}
	if ds, _ := s.AllAccountDrops(); len(ds) != 0 {
		t.Fatalf("the app's drops stay: %+v", ds)
	}
}
