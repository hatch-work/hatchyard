package gateway

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway/store"
)

// onAndSettled turns block name's sign-in on, has the agent apply it and
// sends the people, so the gateway knows who is in the block.
func (h *blockHarness) onAndSettled(t *testing.T, name string) {
	t.Helper()
	if code, _, raw := h.blockSignin(t, h.operator, name, true); code != http.StatusAccepted {
		t.Fatalf("%s on: %d %s", name, code, raw)
	}
	h.settle(t)
	h.push(t)
}

// runDrops sends the people and runs the queue.
func (h *blockHarness) runDrops(t *testing.T) {
	t.Helper()
	h.push(t)
	h.g.runAccountDrops(context.Background())
}

func (h *blockHarness) locked(t *testing.T, account int64) bool {
	t.Helper()
	accs, err := h.g.store.BundleAccounts("gitea")
	if err != nil {
		t.Fatal(err)
	}
	return accs[account].Locked
}

// I2: with sign-in off, the accounts it made stay in Gitea, so a leaver
// is still switched off; the block's row stays until the block goes.
func TestBundleOffStillSwitchesLeaversOff(t *testing.T) {
	h := newBlockHarness(t)
	h.install(t, "gitea", 7)
	h.onAndSettled(t, "gitea")
	if code, _, raw := h.blockSignin(t, h.operator, "gitea", false); code != http.StatusAccepted {
		t.Fatalf("off: %d %s", code, raw)
	}
	h.settle(t)
	h.g.DoorTick(context.Background())
	row, err := h.g.store.AppSignin("bundle:gitea")
	if err != nil || row.State != SigninOff {
		t.Fatalf("row: %+v %v", row, err)
	}
	if p := h.lastPeopleRaw(t); strings.Contains(p, "bundle:gitea") {
		t.Fatalf("listed while off: %s", p)
	}

	n := len(h.took())
	h.leave(3)
	h.runDrops(t)
	if got := h.since(n); !slices.Contains(got, "PATCH /api/v1/admin/users/cy") {
		t.Fatalf("calls: %v", got)
	}
	if !h.locked(t, 3) {
		t.Fatal("the lock is not recorded")
	}
	if ds := drops(t, h.doorHarness); len(ds) != 0 {
		t.Fatalf("left queued: %+v", ds)
	}

	// Gone with the block.
	if err := h.g.UnregisterBundle(context.Background(), "gitea"); err != nil {
		t.Fatal(err)
	}
	h.g.DoorTick(context.Background())
	if _, err := h.g.store.AppSignin("bundle:gitea"); err == nil {
		t.Fatal("the row outlived the block")
	}
	if accs, _ := h.g.store.BundleAccounts("gitea"); len(accs) != 0 {
		t.Fatalf("still kept: %v", accs)
	}
}

// I3: a role change reaches Gitea at once, through its API, without a
// restart: developer writes, reader reads, admin administers.
func TestGiteaRoleChangeAppliesNow(t *testing.T) {
	h := newBlockHarness(t)
	h.install(t, "gitea", 7)
	h.onAndSettled(t, "gitea") // Cy, a contributor, reads
	if accs, _ := h.g.store.BundleAccounts("gitea"); accs[3].Role != AppRoleReader {
		t.Fatalf("first seen: %+v", accs)
	}

	set := func(role string, want []string, admin bool) {
		t.Helper()
		if code, _, raw := h.do(t, h.operator, "PATCH", "/api/bundles/gitea", map[string]any{"roles": map[string]string{"cy@example.com": role}}); code != 200 {
			t.Fatalf("%s: %d %s", role, code, raw)
		}
		n := len(h.took())
		h.runDrops(t)
		got := h.since(n)
		if !slices.Equal(got, want) {
			t.Fatalf("%s calls:\n got %v\nwant %v", role, got, want)
		}
		if b := h.body(n + 1); b["admin"] != admin || b["login_name"] != "3" || b["source_id"] != float64(2) || b["prohibit_login"] != nil {
			t.Fatalf("%s edit: %v", role, b)
		}
		if accs, _ := h.g.store.BundleAccounts("gitea"); accs[3].Role != role {
			t.Fatalf("%s recorded: %+v", role, accs[3])
		}
	}
	set(AppRoleDeveloper, []string{
		"GET /api/v1/admin/users?limit=50&login_name=3",
		"PATCH /api/v1/admin/users/cy",
		"GET /api/v1/orgs/yard/teams?limit=50",
		"PUT /api/v1/teams/11/members/cy",
		"DELETE /api/v1/teams/12/members/cy",
	}, false)
	set(AppRoleAdmin, []string{
		"GET /api/v1/admin/users?limit=50&login_name=3",
		"PATCH /api/v1/admin/users/cy",
		"GET /api/v1/orgs/yard/teams?limit=50",
		"DELETE /api/v1/teams/11/members/cy",
		"DELETE /api/v1/teams/12/members/cy",
	}, true)
	set(AppRoleReader, []string{
		"GET /api/v1/admin/users?limit=50&login_name=3",
		"PATCH /api/v1/admin/users/cy",
		"GET /api/v1/orgs/yard/teams?limit=50",
		"DELETE /api/v1/teams/11/members/cy",
		"PUT /api/v1/teams/12/members/cy",
	}, false)
	// Nothing more to do: nothing queued, nothing called.
	n := len(h.took())
	h.runDrops(t)
	if got := h.since(n); len(got) != 0 {
		t.Fatalf("again: %v", got)
	}
	if reqs, _ := h.g.store.OpenInstallRequests(); len(reqs) != 0 {
		t.Fatalf("a role change restarted Gitea: %+v", reqs)
	}
}

// M5: someone the gateway switched off is let in again when they come
// back; a lock the gateway did not set is never lifted.
func TestGiteaLiftsOnlyItsOwnLocks(t *testing.T) {
	h := newBlockHarness(t)
	h.blocks.users = append(h.blocks.users, map[string]any{"login": "ben", "login_name": "2", "source_id": 2, "email": "ben@example.com", "prohibit_login": true})
	h.install(t, "gitea", 7)
	h.onAndSettled(t, "gitea")

	h.leave(3)
	h.leave(2)
	n := len(h.took())
	h.runDrops(t)
	if got := h.since(n); slices.Contains(got, "PATCH /api/v1/admin/users/ben") || !slices.Contains(got, "PATCH /api/v1/admin/users/cy") {
		t.Fatalf("switch-off calls: %v", got)
	}
	if !h.locked(t, 3) || h.locked(t, 2) {
		t.Fatal("locks recorded wrong")
	}

	h.join(DoorMember{ID: 3, Name: "Cy", Email: "cy@example.com", Role: "contributor"})
	h.join(DoorMember{ID: 2, Name: "Ben", Email: "ben@example.com", Role: "developer"})
	n = len(h.took())
	h.runDrops(t)
	got := h.since(n)
	if slices.Contains(got, "PATCH /api/v1/admin/users/ben") {
		t.Fatalf("a lock the gateway did not set was lifted: %v", got)
	}
	i := slices.Index(got, "PATCH /api/v1/admin/users/cy")
	if i < 0 || h.body(n + i)["prohibit_login"] != false {
		t.Fatalf("Cy was not let in again: %v", got)
	}
	if h.locked(t, 3) {
		t.Fatal("the lifted lock is still recorded")
	}
}

// M4: only accounts of the hatchyard source are changed, and until its id
// is known (learnt from an account whose email is the person's) nothing
// is.
func TestGiteaSourcePinned(t *testing.T) {
	h := newBlockHarness(t)
	h.blocks.users = h.blocks.users[2:] // only another source's account
	h.install(t, "gitea", 7)
	h.onAndSettled(t, "gitea")
	h.leave(3)
	n := len(h.took())
	h.runDrops(t)
	if got := h.since(n); !slices.Equal(got, []string{"GET /api/v1/admin/users?limit=50&login_name=3"}) {
		t.Fatalf("calls: %v", got)
	}
	ds := drops(t, h.doorHarness)
	if len(ds) != 1 || ds[0].Tries != 1 {
		t.Fatalf("not retried: %+v", ds)
	}

	// Learnt and kept, then forgotten at the next turn-on.
	if err := h.g.store.SetBundleSource("gitea", 2); err != nil {
		t.Fatal(err)
	}
	if code, _, raw := h.blockSignin(t, h.operator, "gitea", false); code != http.StatusAccepted {
		t.Fatalf("off: %d %s", code, raw)
	}
	h.settle(t)
	h.onAndSettled(t, "gitea")
	if src, _ := h.g.store.BundleSource("gitea"); src != 0 {
		t.Fatalf("source kept across a turn-on: %d", src)
	}
}

// M8: yard teams that exist with other access are refused, plainly; a
// team Gitea refuses to make is an error, not reused.
func TestGiteaTeamsWithOtherAccessRefused(t *testing.T) {
	h := newBlockHarness(t)
	h.install(t, "gitea", 7)
	h.blocks.teams[0]["permission"] = "admin"
	code, _, raw := h.blockSignin(t, h.operator, "gitea", true)
	if code != http.StatusConflict || !strings.Contains(raw, "team readers already exists with other access") {
		t.Fatalf("admin team: %d %s", code, raw)
	}
	h.blocks.teams[0]["permission"] = "read"
	h.blocks.teams[0]["includes_all_repositories"] = false
	if code, _, raw := h.blockSignin(t, h.operator, "gitea", true); code != http.StatusConflict {
		t.Fatalf("some repositories: %d %s", code, raw)
	}
	h.blocks.teams = h.blocks.teams[:1] // developers made again
	h.blocks.teams[0]["includes_all_repositories"] = true
	h.blocks.teamPOST = http.StatusUnprocessableEntity
	if code, _, raw := h.blockSignin(t, h.operator, "gitea", true); code != http.StatusServiceUnavailable || !strings.Contains(raw, "422") {
		t.Fatalf("422: %d %s", code, raw)
	}
	h.acc.mu.Lock()
	asked := len(h.acc.clientPUT)
	h.acc.mu.Unlock()
	if asked != 0 {
		t.Fatalf("the console was asked %d times", asked)
	}
}

// M3: Jenkins: a user Jenkins does not know never signed in; once it
// does, a failed revoke is retried.
func TestJenkinsRevokeChecksTheUser(t *testing.T) {
	h := newBlockHarness(t)
	h.install(t, "jenkins", 9)
	h.onAndSettled(t, "jenkins")
	h.blocks.revoke = http.StatusNotFound
	h.leave(2) // never signed in to Jenkins
	h.leave(3)
	n := len(h.took())
	h.runDrops(t)
	got := h.since(n)
	slices.Sort(got)
	if !slices.Equal(got, []string{
		"GET /user/ben@example.com/api/json?tree=id",
		"GET /user/cy@example.com/api/json?tree=id",
		"POST /user/cy@example.com/descriptorByName/jenkins.security.ApiTokenProperty/revokeAll",
	}) {
		t.Fatalf("calls: %v", got)
	}
	ds := drops(t, h.doorHarness)
	if len(ds) != 1 || ds[0].AccountID != 3 || ds[0].Tries != 1 {
		t.Fatalf("queue: %+v", ds)
	}
}

// M2: the Secret is cleared only once the block runs without it; after a
// failed turn-off it may still read it.
func TestBundleSecretClearedOnlyWhenOff(t *testing.T) {
	h := newBlockHarness(t)
	h.install(t, "gitea", 7)
	h.onAndSettled(t, "gitea")
	if code, _, raw := h.blockSignin(t, h.operator, "gitea", false); code != http.StatusAccepted {
		t.Fatalf("off: %d %s", code, raw)
	}
	reqs, _ := h.g.store.OpenInstallRequests()
	if len(reqs) != 1 {
		t.Fatalf("queued: %+v", reqs)
	}
	h.take(t, reqs[0].ID)
	if _, err := h.g.ReportInstall(context.Background(), AgentKeyName, reqs[0].ID, InstallUpdate{State: "failed", Message: "the chart did not install"}); err != nil {
		t.Fatal(err)
	}
	if row, _ := h.g.store.AppSignin("bundle:gitea"); row.State != SigninFailed || row.WantOn {
		t.Fatalf("row: %+v", row)
	}
	h.g.DoorTick(context.Background())
	if len(h.sec.clears) != 0 || len(h.acc.clientDEL) != 0 {
		t.Fatalf("cleared after a failed turn-off: %v %v", h.sec.clears, h.acc.clientDEL)
	}
}

// M6: the note on Gitea names clashes by email, for operators only.
func TestBundleObserverMessageHasNoEmails(t *testing.T) {
	h := newBlockHarness(t)
	h.join(DoorMember{ID: 4, Name: "Root", Email: "admin@example.com", Role: "developer"})
	h.install(t, "gitea", 7)
	h.onAndSettled(t, "gitea")
	_, m, raw := h.do(t, h.operator, "GET", "/api/bundles/gitea", nil)
	if !strings.Contains(signinOf(t, m)["message"].(string), "admin@example.com") {
		t.Fatalf("operator: %s", raw)
	}
	observer, _, err := h.g.CreateKey(context.Background(), "overview", []string{ObserverGrant})
	if err != nil {
		t.Fatal(err)
	}
	code, _, raw := h.do(t, observer, "GET", "/api/bundles/gitea", nil)
	if code != 200 || strings.Contains(raw, "@") {
		t.Fatalf("observer: %d %s", code, raw)
	}
}

// M7: only a plain https issuer reaches a template.
func TestBundleIssuerMustBePlainHTTPS(t *testing.T) {
	for issuer, ok := range map[string]bool{
		"https://console.example.com":                   true,
		"https://console.example.com:8443/oidc/hatch-1": true,
		"http://console.example.com":                    false,
		"https://console.example.com/a b":               false,
		`https://console.example.com/"$(id)"`:           false,
		"https://console.example.com/?x=1":              false,
		"https://user@console.example.com":              false,
		"https://console.example.com\nx":                false,
		"":                                              false,
	} {
		if IssuerOK(issuer) != ok {
			t.Errorf("%q: %t", issuer, !ok)
		}
	}

	h := newBlockHarness(t)
	h.install(t, "gitea", 7)
	h.onAndSettled(t, "gitea")
	if _, err := h.g.store.UpdateAppSignin("bundle:gitea", func(s *store.AppSignin) error {
		s.Issuer = `https://console.example.com/"$(id)"`
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if code, _, raw := h.do(t, h.operator, "GET", "/api/bundles/gitea/signin-settings", nil); code != http.StatusBadGateway || strings.Contains(raw, "$(id)") {
		t.Fatalf("settings: %d %s", code, raw)
	}

}
