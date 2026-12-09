package store

import (
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// The sleep fields are written by UpdateApp and read back, and an app that
// runs has no sleep record.
func TestAppSleepRoundTrip(t *testing.T) {
	s := openTestStore(t)
	at := time.Date(2026, 12, 9, 9, 0, 0, 0, time.UTC)
	if err := s.InsertApp(model.App{ID: "a1", Name: "chat", Namespace: "app-chat", State: "running", CreatedAt: at, UpdatedAt: at}, "k"); err != nil {
		t.Fatal(err)
	}
	got, _, err := s.GetApp("a1")
	if err != nil || got.Asleep != nil || !got.LastRequest.IsZero() || got.SleepOverride != "" {
		t.Fatalf("new app: %+v %v", got, err)
	}
	_, err = s.UpdateApp("a1", func(a *model.App) error {
		a.SleepOverride = "2h"
		a.LastRequest = at.Add(time.Minute)
		a.Asleep = &model.AppAsleep{Phase: "sleeping", Since: at.Add(time.Hour), Replicas: map[string]int32{"Deployment/chat": 1, "StatefulSet/chat-d-db": 1}}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	got, _, _ = s.GetApp("a1")
	if got.SleepOverride != "2h" || !got.LastRequest.Equal(at.Add(time.Minute)) || got.Asleep == nil || got.Asleep.Phase != "sleeping" ||
		got.Asleep.Replicas["StatefulSet/chat-d-db"] != 1 || !got.Asleep.Since.Equal(at.Add(time.Hour)) {
		t.Fatalf("after update: %+v %+v", got, got.Asleep)
	}
	if _, err := s.UpdateApp("a1", func(a *model.App) error { a.Asleep = nil; return nil }); err != nil {
		t.Fatal(err)
	}
	if got, _, _ = s.GetApp("a1"); got.Asleep != nil {
		t.Fatalf("the sleep record stayed: %+v", got.Asleep)
	}
}

func TestActiveAppRequests(t *testing.T) {
	s := openTestStore(t)
	at := time.Date(2026, 12, 9, 9, 0, 0, 0, time.UTC)
	for i, r := range []model.InstallRequest{
		{ID: "r1", Kind: "recipe", App: "a1", State: "pending"},
		{ID: "r2", Kind: "recipe", App: "a2", State: "done"},
		{ID: "r3", Kind: "backup", Bundle: "backup", State: "running"},
	} {
		r.CreatedAt, r.UpdatedAt, r.Nonce, r.Set = at.Add(time.Duration(i)*time.Second), at, r.ID, map[string]string{}
		if err := s.InsertInstallRequest(r); err != nil {
			t.Fatal(err)
		}
	}
	apps, backups, err := s.ActiveRequests()
	if err != nil || !apps["a1"] || apps["a2"] || len(apps) != 1 || !backups {
		t.Fatalf("got %v %v %v", apps, backups, err)
	}
}
