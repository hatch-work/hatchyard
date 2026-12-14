package console

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

// domainChangeFor is a change to the domain team's one app, as an admin
// of the team, with no page request.
// domainActing is a context carrying acting for f's admin, as the domain
// pages and the bought-domain sweep give applyDomainChange.
func domainActing(f *appTeam) context.Context {
	return client.WithActing(context.Background(), &client.Acting{Who: gateway.ChangeActing{Member: subjectOf(f.adminID), Role: string(RoleAdmin)}})
}

func domainChangeFor(t *testing.T, f *appTeam) domainChange {
	t.Helper()
	in, err := f.e.store.Install(f.team(t), f.adminIn)
	if err != nil {
		t.Fatal(err)
	}
	c, ok := f.e.srv.installClient(&in)
	if !ok {
		t.Fatal("the install's key does not open")
	}
	f.g.mu.Lock()
	a := f.g.apps[0]
	f.g.mu.Unlock()
	return domainChange{TeamID: f.team(t), AccountID: f.adminID, Email: "admin@example.com", In: &in, C: c, App: a}
}

func domainChangeRows(t *testing.T, f *appTeam, action string) int {
	t.Helper()
	var n int
	if err := f.e.store.db.QueryRow(`SELECT COUNT(*) FROM domain_changes WHERE action = ?`, action).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestApplyDomainChangeWithoutRequest(t *testing.T) {
	f, _, appID := newDomainTeam(t)
	// Its callers put who the change is for on ctx (acting.go).
	ctx := domainActing(f)
	queued := len(f.g.queued)

	ch := domainChangeFor(t, f)
	ch.Hosts, ch.Host, ch.Change = []string{"shop.example.com"}, "shop.example.com", "add"
	a, ok, err := f.e.srv.applyDomainChange(ctx, ch)
	if err != nil || !ok {
		t.Fatalf("add: queued %v, %v", ok, err)
	}
	if !slices.Equal(a.ExtraHosts, []string{"shop.example.com"}) {
		t.Fatalf("extra hosts %v", a.ExtraHosts)
	}
	f.g.mu.Lock()
	gotHosts := slices.Clone(f.g.apps[0].ExtraHosts)
	gotQueued := slices.Clone(f.g.queued)
	f.g.mu.Unlock()
	if !slices.Equal(gotHosts, []string{"shop.example.com"}) {
		t.Fatalf("the gateway's extra hosts %v", gotHosts)
	}
	if n := domainChangeRows(t, f, "add"); n != 1 {
		t.Fatalf("%d add rows", n)
	}
	if len(gotQueued) != queued+1 {
		t.Fatalf("%d queued, want %d", len(gotQueued), queued+1)
	}
	last := gotQueued[len(gotQueued)-1]
	if last.Action != "upgrade" || last.App != appID || last.RequestedBy != "console:admin@example.com" {
		t.Fatalf("queued %+v", last)
	}

	// The credential push runs before the deploy: an app whose recipe is
	// gone stops there, with its hosts saved and nothing queued.
	rec := f.e.srv.recipes[a.Recipe]
	delete(f.e.srv.recipes, a.Recipe)
	ch.App, ch.Hosts, ch.Host = a, []string{"shop.example.com", "www.example.com"}, "www.example.com"
	a, ok, err = f.e.srv.applyDomainChange(ctx, ch)
	var step *domainStepError
	if !errors.As(err, &step) || step.Step != "push" || !errors.Is(err, errRecipeGone) || ok {
		t.Fatalf("push: queued %v, %v", ok, err)
	}
	if !slices.Equal(a.ExtraHosts, ch.Hosts) || len(f.g.queued) != queued+1 {
		t.Fatalf("after the push failed: hosts %v, %d queued", a.ExtraHosts, len(f.g.queued))
	}
	f.e.srv.recipes[a.Recipe] = rec

	// Remove: the host's verified mark is gone.
	if err := f.e.store.SetDomainVerified(ch.TeamID, "shop.example.com", "host", f.e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	ch.App, ch.Hosts, ch.Host, ch.Change = a, []string{"www.example.com"}, "shop.example.com", "remove"
	if _, ok, err = f.e.srv.applyDomainChange(ctx, ch); err != nil || !ok {
		t.Fatalf("remove: queued %v, %v", ok, err)
	}
	if v, _ := f.e.store.DomainVerified(ch.TeamID, "shop.example.com"); v {
		t.Fatal("the verified mark outlived the removal")
	}
	if n := domainChangeRows(t, f, "remove"); n != 1 {
		t.Fatalf("%d remove rows", n)
	}
}

func TestApplyDomainChangeSaveErrorChangesNothing(t *testing.T) {
	f, _, _ := newDomainTeam(t)
	queued := len(f.g.queued)
	ch := domainChangeFor(t, f)
	// The gateway has no such app, so it refuses the hosts.
	ch.App = gateway.App{ID: "0123456789abcdef0123456789abcdef", Name: "gone", Recipe: ch.App.Recipe}
	ch.Hosts, ch.Host, ch.Change = []string{"shop.example.com"}, "shop.example.com", "add"
	_, ok, err := f.e.srv.applyDomainChange(domainActing(f), ch)
	var step *domainStepError
	if !errors.As(err, &step) || step.Step != "save" || ok {
		t.Fatalf("queued %v, %v", ok, err)
	}
	if n := domainChangeRows(t, f, "add"); n != 0 {
		t.Fatalf("%d domain_changes rows after a refused save", n)
	}
	if len(f.g.queued) != queued {
		t.Fatal("a refused save queued a deploy")
	}
}
