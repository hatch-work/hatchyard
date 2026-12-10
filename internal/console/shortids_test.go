package console

import (
	"strings"
	"testing"
)

// Two of a team's workspaces may share a name. The switcher and the lists
// then show a short id beside each of them, and nothing beside a name no
// other workspace has.
func TestSwitcherTellsSameNamesApart(t *testing.T) {
	f := newAppTeam(t)
	second := newFakeGateway(t, gwKeyB, strings.Repeat("7", 32))
	twin := f.admin.mustAddInstall("Boss box", second.URL(), gwKeyB)
	third := newFakeGateway(t, gwKeyB, strings.Repeat("8", 32))
	f.admin.mustAddInstall("Other box", third.URL(), gwKeyB)
	sw := func(path string) string {
		return between(f.admin.do("GET", path, nil).Body.String(), `<details class="switcher"`, `</details>`)
	}
	short := func(id string) string { return `<span class="short-id">` + id + `</span>` }

	// No address: the start of each install's id.
	got := sw("/credentials")
	for _, id := range []string{f.adminIn, twin} {
		if !strings.Contains(got, "Boss box "+short(id[:6])) {
			t.Errorf("the switcher does not tell %s apart: %s", id, got)
		}
	}
	if !strings.Contains(got, ">Other box</a>") {
		t.Errorf("a name no other shares got a short id: %s", got)
	}

	// An install from an order shows its address instead.
	team := teamOf(t, f.e, f.adminID)
	o := slugOrder(strings.Repeat("a", 32), "hatch", team, f.adminID, f.e.clock.Now())
	if err := f.e.store.CreateOrder(o, orderLimits{99, 99, 99, 99}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.e.store.db.Exec(`UPDATE orders SET install_row = ? WHERE id = ?`, twin, o.ID); err != nil {
		t.Fatal(err)
	}
	got = sw("/installs/" + twin + "/apps")
	if !strings.Contains(got, "Boss box "+short("hatch")) || !strings.Contains(got, "Boss box "+short(f.adminIn[:6])) {
		t.Errorf("the switcher after ordering: %s", got)
	}
	name := between(f.admin.do("GET", "/installs/"+twin+"/apps", nil).Body.String(), `<span class="switcher-name">`, `</span></span>`)
	if !strings.Contains(name, short("hatch")) {
		t.Errorf("the switcher's current workspace is not told apart: %s", name)
	}
	// The pick-a-workspace list does the same.
	hub := f.admin.do("GET", "/apps", nil).Body.String()
	if !strings.Contains(hub, short("hatch")) || !strings.Contains(hub, short(f.adminIn[:6])) || strings.Contains(hub, "Other box "+`<span`) {
		t.Errorf("the workspace list does not tell them apart: %s", between(hub, `<ul class="stack-list">`, `</ul>`))
	}
}

// A workspace ordered before addresses were made at random keeps its
// address: ordering another, with the same name, changes nothing about it.
func TestExistingSlugUntouched(t *testing.T) {
	e := newOrderEnv(t)
	b, acct := e.signedInSiteAdmin("ops@example.test", "192.0.2.70")
	team := teamOf(t, e.testEnv, acct)
	old := slugOrder(strings.Repeat("a", 32), "hatch", team, acct, e.clock.Now())
	old.Name = "Hatch"
	if err := e.store.CreateOrder(old, orderLimits{99, 99, 99, 99}); err != nil {
		t.Fatal(err)
	}
	id := b.mustOrder("Hatch")
	if got := e.order(acct, old.ID); got.Slug != "hatch" {
		t.Fatalf("the existing workspace's address became %q", got.Slug)
	}
	if got := e.order(acct, id).Slug; got == "hatch" || !madeSlug.MatchString(got) {
		t.Fatalf("the new order got %q", got)
	}
}
