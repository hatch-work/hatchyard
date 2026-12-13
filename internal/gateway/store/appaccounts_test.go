package store

import (
	"path/filepath"
	"testing"
	"time"
)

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
