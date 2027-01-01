package console

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// memberOf is the policy's entry for the account with email, if any.
func memberOf(p model.ChangePolicy, email string) (model.ChangeMember, bool) {
	for _, m := range p.Members {
		if m.Email == email {
			return m, true
		}
	}
	return model.ChangeMember{}, false
}

// The day-1 policy: any time, in UTC until the team chooses a zone, every
// member with their role, and no extra approvers. Sent again unchanged,
// it keeps its version.
func TestChangePolicyDayOne(t *testing.T) {
	f := newAppTeam(t)
	f.e.srv.syncChangePolicies(context.Background())
	puts := f.g.policyPuts()
	if len(puts) != 1 {
		t.Fatalf("%d puts", len(puts))
	}
	p := puts[0]
	if p.Version != 1 || !p.AnyTime || p.TimeZone != defaultChangeZone || len(p.Windows) != 0 || len(p.Freezes) != 0 || len(p.ContentHash) != 64 {
		t.Fatalf("day one: %+v", p)
	}
	for email, role := range map[string]string{"boss@example.test": model.RoleAdmin, "dev@example.test": model.RoleDeveloper, "con@example.test": model.RoleContributor} {
		m, ok := memberOf(p, email)
		if !ok || m.Role != role || m.Approver || m.Account == "" {
			t.Errorf("%s: %+v %v", email, m, ok)
		}
	}
	f.e.srv.syncChangePolicies(context.Background())
	if puts := f.g.policyPuts(); len(puts) != 2 || puts[1].Version != 1 || puts[1].ContentHash != p.ContentHash {
		t.Fatalf("again: %+v", puts)
	}
}

// Marking a developer an approver changes what the policy says, so it
// goes out at the next version with them as an approver; an admin is
// never listed as one (admins approve by role).
func TestChangePolicyApproverTakesNextVersion(t *testing.T) {
	f := newAppTeam(t)
	ctx := context.Background()
	f.e.srv.syncChangePolicies(ctx)
	team := settingsTeam(t, f)
	for _, id := range []int64{f.devID, f.adminID} {
		if did, err := f.e.store.SetChangeApprover(team, id, f.adminID, true, f.e.srv.now()); err != nil || !did {
			t.Fatalf("set: %v %v", did, err)
		}
	}
	f.e.srv.syncChangePolicies(ctx)
	puts := f.g.policyPuts()
	last := puts[len(puts)-1]
	if last.Version != 2 {
		t.Fatalf("version %d", last.Version)
	}
	if m, _ := memberOf(last, "dev@example.test"); !m.Approver {
		t.Errorf("developer: %+v", m)
	}
	if m, _ := memberOf(last, "boss@example.test"); m.Approver {
		t.Errorf("admin listed as an approver: %+v", m)
	}
	if n := f.auditCount("change_approver_set", "team "+itoa(team)+" account "+itoa(f.devID)+" on"); n != 1 {
		t.Fatalf("%d audit rows", n)
	}
	// Marking again changes nothing.
	if did, err := f.e.store.SetChangeApprover(team, f.devID, f.adminID, true, f.e.srv.now()); err != nil || did {
		t.Fatalf("again: %v %v", did, err)
	}
}

// A server with a newer version (the console's database came back from an
// older backup) refuses as stale: the console takes the version after it
// and sends once more.
func TestChangePolicyStaleRetry(t *testing.T) {
	f := newAppTeam(t)
	f.g.mu.Lock()
	f.g.chg.policy = &model.ChangePolicy{Version: 9, ContentHash: "other", TimeZone: "UTC", AnyTime: true}
	f.g.mu.Unlock()
	if err := f.e.srv.pushChangePolicy(context.Background(), installOf(t, f)); err != nil {
		t.Fatal(err)
	}
	puts := f.g.policyPuts()
	if len(puts) != 2 || puts[0].Version != 1 || puts[1].Version != 10 {
		t.Fatalf("puts: %+v", puts)
	}
	// The next send keeps 10: nothing changed since.
	if err := f.e.srv.pushChangePolicy(context.Background(), installOf(t, f)); err != nil {
		t.Fatal(err)
	}
	if puts := f.g.policyPuts(); len(puts) != 3 || puts[2].Version != 10 {
		t.Fatalf("after: %+v", puts)
	}
}

// A server older than the change queue answers 404: logged once, never a
// failure.
func TestChangePolicyOldServer(t *testing.T) {
	f := newAppTeam(t)
	f.g.mu.Lock()
	f.g.chg.none = true
	f.g.mu.Unlock()
	f.e.srv.syncChangePolicies(context.Background())
	f.e.srv.syncChangePolicies(context.Background())
	if n := strings.Count(f.e.log.String(), "a server takes no change policy yet"); n != 1 {
		t.Fatalf("logged %d times", n)
	}
	if strings.Contains(f.e.log.String(), "could not be sent its team's change policy") {
		t.Fatal("a 404 is logged as a failure")
	}
}

// The issuer sweep sends it too.
func TestChangePolicyOnSweep(t *testing.T) {
	f := newAppTeam(t)
	f.e.srv.SweepIssuers(context.Background())
	if n := len(f.g.policyPuts()); n != 1 {
		t.Fatalf("%d puts", n)
	}
}

// A role change reaches every server at once; a member who leaves is
// dropped from the policy, and from the approvers, at once.
func TestChangePolicyFollowsMembers(t *testing.T) {
	f := newAppTeam(t)
	team := settingsTeam(t, f)
	if _, err := f.e.store.SetChangeApprover(team, f.devID, f.adminID, true, f.e.srv.now()); err != nil {
		t.Fatal(err)
	}
	rec := f.admin.do("POST", "/team/members/"+itoa(f.devID)+"/role", url.Values{"confirm": {"yes"}, "csrf": {f.admin.csrf("/team")}, "role": {"admin"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("role: %d", rec.Code)
	}
	puts := f.g.policyPuts()
	if len(puts) != 1 {
		t.Fatalf("%d puts", len(puts))
	}
	if m, _ := memberOf(puts[0], "dev@example.test"); m.Role != model.RoleAdmin {
		t.Fatalf("after the role change: %+v", m)
	}
	rec = f.admin.do("POST", "/team/members/"+itoa(f.devID)+"/remove", url.Values{"csrf": {f.admin.csrf("/team")}})
	if rec.Code != http.StatusOK {
		t.Fatalf("remove: %d", rec.Code)
	}
	puts = f.g.policyPuts()
	if last := puts[len(puts)-1]; len(puts) != 2 || last.Version != 2 {
		t.Fatalf("after removal: %+v", puts)
	} else if _, ok := memberOf(last, "dev@example.test"); ok {
		t.Fatal("a removed member is still in the policy")
	}
	if ap, err := f.e.store.ChangeApprovers(team); err != nil || ap[f.devID] {
		t.Fatalf("approvers: %v %v", ap, err)
	}
}
