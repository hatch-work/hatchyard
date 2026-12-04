package vault

import (
	"errors"
	"testing"
)

// The install form's lists: Askable gives others' personal credentials of
// a type, by owner and without a label; Waiting gives the owner the
// requests on theirs; Release takes a binding away for any non-contributor.
func TestAskableWaitingRelease(t *testing.T) {
	e := newEnv(t)
	adminP := e.create(admin, true, "Admin's")
	devP := e.create(dev, true, "Dev's")
	e.create(admin, false, "Team's")
	e.create(other, true, "Other team's")

	got := func(m Member) []string {
		as, err := e.v.Askable(e.ctx, m, "github.token")
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, a := range as {
			ids = append(ids, a.ID)
		}
		return ids
	}
	if ids := got(dev); len(ids) != 1 || ids[0] != adminP.ID {
		t.Fatalf("developer may ask for %v, want only the admin's", ids)
	}
	if ids := got(admin); len(ids) != 1 || ids[0] != devP.ID {
		t.Fatalf("admin may ask for %v, want only the developer's", ids)
	}
	if ids := got(con); len(ids) != 0 {
		t.Fatalf("contributor may ask for %v", ids)
	}
	if as, _ := e.v.Askable(e.ctx, dev, "openai.api_key"); len(as) != 0 {
		t.Fatal("another type is askable")
	}

	const ref = "install/a/app/b"
	if err := e.v.RequestBind(e.ctx, dev, adminP.ID, ref); err != nil {
		t.Fatal(err)
	}
	ws, err := e.v.Waiting(e.ctx, admin)
	if err != nil || len(ws) != 1 || ws[0].CredentialID != adminP.ID || ws[0].RequestedBy != dev.AccountID || ws[0].AppRef != ref {
		t.Fatalf("waiting %+v %v", ws, err)
	}
	if ws, _ := e.v.Waiting(e.ctx, dev); len(ws) != 0 {
		t.Fatal("the asker sees the request as theirs to approve")
	}
	if b, err := e.v.BindingOf(e.ctx, team1, adminP.ID, ref); err != nil || b.State != BindingRequested {
		t.Fatalf("binding %+v %v", b, err)
	}
	if _, err := e.v.BindingOf(e.ctx, team2, adminP.ID, ref); !errors.Is(err, ErrNotFound) {
		t.Fatal("another team reads the binding")
	}
	// A contributor and another team cannot release; the developer can,
	// though they cannot see the credential.
	if err := e.v.Release(e.ctx, con, adminP.ID, ref); !errors.Is(err, ErrForbidden) {
		t.Fatalf("contributor release: %v", err)
	}
	if err := e.v.Release(e.ctx, other, adminP.ID, ref); !errors.Is(err, ErrNotFound) {
		t.Fatalf("other team release: %v", err)
	}
	if err := e.v.Release(e.ctx, dev, adminP.ID, ref); err != nil {
		t.Fatal(err)
	}
	if _, err := e.v.BindingOf(e.ctx, team1, adminP.ID, ref); !errors.Is(err, ErrNotFound) {
		t.Fatal("the binding is still there")
	}
	if ws, _ := e.v.Waiting(e.ctx, admin); len(ws) != 0 {
		t.Fatal("a released request still waits")
	}
}
