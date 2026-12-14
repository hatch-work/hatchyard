package gateway

import (
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// The team in these tests: 1 is an admin, 2 a developer who approves, 3 a
// developer who doesn't, 4 a contributor marked as approver (a mark that never counts).
var testPolicy = model.ChangePolicy{Version: 3, ContentHash: "h", TimeZone: "UTC", AnyTime: true, Members: []model.ChangeMember{
	{Account: "1", Role: model.RoleAdmin},
	{Account: "2", Role: model.RoleDeveloper, Approver: true},
	{Account: "3", Role: model.RoleDeveloper},
	{Account: "4", Role: model.RoleContributor, Approver: true},
}}

func person(member, role string) model.ChangeActor {
	return model.ChangeActor{Member: member, Role: role}
}

func waiting(requester model.ChangeActor, set string) model.Change {
	return model.Change{Number: 9, Kind: model.ChangeKindSettings, State: model.ChangeWaitingApproval, RequestedBy: requester, ApprovalNeeded: true, ApproverSet: set}
}

func TestMayApprove(t *testing.T) {
	none := model.DefaultChangePolicy()
	dev3 := person("3", model.RoleDeveloper)
	byDev := waiting(dev3, model.ChangeApproversAny)
	byApprover := waiting(person("2", model.RoleDeveloper), model.ChangeApproversAny)
	adminsOnly := waiting(dev3, model.ChangeApproversAdmins)
	adminKey := model.ChangeActor{Member: "1", Role: model.RoleAdmin, Key: "claude", Mode: model.ChangeModeAdmin, Grants: []string{"env:write"}}
	adminKeyMay := adminKey
	adminKeyMay.MayApprove = true
	boxKeyMay := model.ChangeActor{Role: model.RoleAdmin, Key: "ci", Mode: model.ChangeModeAdmin, MayApprove: true, Grants: []string{"apps:deploy"}}
	removal := byDev
	removal.Kind = model.ChangeKindRemove
	requestKeyMay := adminKeyMay
	requestKeyMay.Mode = model.ChangeModeRequest
	devKeyMay := model.ChangeActor{Member: "2", Role: model.RoleDeveloper, Key: "dev", Mode: model.ChangeModeAdmin, MayApprove: true}
	adminToken := model.ChangeActor{Member: "1", Role: model.RoleAdmin, Key: "member:1", Client: "hatch", Mode: model.ChangeModeAdmin}
	for _, tc := range []struct {
		name  string
		actor model.ChangeActor
		ch    model.Change
		p     model.ChangePolicy
		want  string // "" allowed, else part of the refusal
	}{
		{"the operator", model.ChangeActor{Operator: true}, byDev, testPolicy, ""},
		{"an admin", person("1", model.RoleAdmin), byDev, testPolicy, ""},
		{"an approver", person("2", model.RoleDeveloper), byDev, testPolicy, ""},
		{"a contributor marked as approver: contributors never approve", person("4", model.RoleContributor), byDev, testPolicy, "aren't an approver"},
		{"a developer who doesn't approve", dev3, byApprover, testPolicy, "aren't an approver"},
		{"self-approval", person("2", model.RoleDeveloper), byApprover, testPolicy, "someone else decides"},
		{"an admin approves their own", person("1", model.RoleAdmin), waiting(person("1", model.RoleAdmin), model.ChangeApproversAny), testPolicy, ""},
		{"an approver for an admins-only change", person("2", model.RoleDeveloper), adminsOnly, testPolicy, "Only an admin"},
		{"an admin for an admins-only change", person("1", model.RoleAdmin), adminsOnly, testPolicy, ""},
		{"no policy: an admin", person("1", model.RoleAdmin), byDev, none, ""},
		{"no policy: no approvers yet", person("2", model.RoleDeveloper), byDev, none, "hasn't reached this server"},
		{"an admin the policy demoted", person("3", model.RoleAdmin), byDev, testPolicy, "aren't an approver"},
		{"an admin the policy doesn't list", person("9", model.RoleAdmin), byDev, testPolicy, "aren't an approver"},
		{"an admin's key without may_approve", adminKey, byDev, testPolicy, "may not approve"},
		{"an admin's key with may_approve", adminKeyMay, byDev, testPolicy, ""},
		{"a box key with may_approve", boxKeyMay, byDev, none, ""},
		{"a key without the grant for the kind", adminKeyMay, removal, testPolicy, "needs the grant apps:admin"},
		{"a request-mode key with may_approve", requestKeyMay, byDev, testPolicy, "may not approve"},
		{"an approver's key with may_approve", devKeyMay, byDev, testPolicy, "may not approve"},
		{"an admin's key whose owner was demoted", adminKeyMay, byDev, model.ChangePolicy{Version: 4, ContentHash: "h", Members: []model.ChangeMember{{Account: "1", Role: model.RoleDeveloper, Approver: true}}}, "may not approve"},
		{"an admin's token", adminToken, byDev, testPolicy, "AI client"},
		{"not waiting", person("1", model.RoleAdmin), model.Change{Number: 9, State: model.ChangeScheduled}, testPolicy, "isn't waiting"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := mayApprove(tc.actor, tc.ch, tc.p)
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("refused: %v", err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("got %v, want a refusal with %q", err, tc.want)
			}
		})
	}
}

func TestFreeRein(t *testing.T) {
	for _, tc := range []struct {
		name  string
		actor model.ChangeActor
		p     model.ChangePolicy
		want  bool
	}{
		{"the operator", model.ChangeActor{Operator: true}, testPolicy, true},
		{"an admin person", person("1", model.RoleAdmin), testPolicy, true},
		{"a developer", person("2", model.RoleDeveloper), testPolicy, false},
		{"an admin's token", model.ChangeActor{Member: "1", Role: model.RoleAdmin, Key: "member:1", Client: "hatch", Mode: model.ChangeModeAdmin}, testPolicy, true},
		{"an admin's token narrowed by chg", model.ChangeActor{Member: "1", Role: model.RoleAdmin, Key: "member:1", Client: "hatch", Mode: model.ChangeModeRequest}, testPolicy, false},
		{"a developer's token", model.ChangeActor{Member: "2", Role: model.RoleDeveloper, Key: "member:2", Client: "hatch", Mode: model.ChangeModeRequest}, testPolicy, false},
		{"a box key", model.ChangeActor{Role: model.RoleAdmin, Key: "ci", Mode: model.ChangeModeAdmin}, model.DefaultChangePolicy(), true},
		{"an owned key with no policy yet", model.ChangeActor{Member: "1", Key: "k", Mode: model.ChangeModeAdmin}, model.DefaultChangePolicy(), false},
		{"a key whose owner is no admin", model.ChangeActor{Member: "2", Role: model.RoleDeveloper, Key: "k", Mode: model.ChangeModeAdmin}, testPolicy, false},
	} {
		if got := freeRein(tc.actor, tc.p); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestKeyActor(t *testing.T) {
	box := keyActor(Key{Name: "ci", ChangeMode: model.ChangeModeAdmin}, "shop", testPolicy)
	if box.Role != model.RoleAdmin || box.Mode != model.ChangeModeAdmin || box.Member != "" || !freeRein(box, testPolicy) {
		t.Fatalf("box key: %+v", box)
	}
	owned := keyActor(Key{Name: "dev", Owner: "2", ChangeMode: model.ChangeModeAdmin, MayApprove: true}, "shop", testPolicy)
	if owned.Member != "2" || owned.Role != model.RoleDeveloper || freeRein(owned, testPolicy) {
		t.Fatalf("a developer's key: %+v", owned)
	}
	some := Key{Name: "k", Owner: "1", ChangeMode: model.ChangeModeAdmin, ChangeApps: []string{"blog"}}
	if a := keyActor(some, "blog", testPolicy); a.Mode != model.ChangeModeAdmin {
		t.Fatalf("listed app: %+v", a)
	}
	if a := keyActor(some, "shop", testPolicy); a.Mode != model.ChangeModeRequest || freeRein(a, testPolicy) {
		t.Fatalf("another app: %+v", a)
	}
	tok := keyActor(Key{Name: "member:1", Member: "1", ClientID: "hatch", Role: model.RoleAdmin, ChangeMode: model.ChangeModeAdmin}, "shop", testPolicy)
	if tok.Client != "hatch" || tok.Mode != model.ChangeModeAdmin || !tok.AI() {
		t.Fatalf("token: %+v", tok)
	}
}

func TestMayCancel(t *testing.T) {
	ch := waiting(person("3", model.RoleDeveloper), model.ChangeApproversAny)
	keyCh := waiting(model.ChangeActor{Key: "ci", KeyID: 5, Role: model.RoleAdmin}, model.ChangeApproversAny)
	devKey := model.ChangeActor{Member: "3", Role: model.RoleDeveloper, Key: "dev", KeyID: 6, Mode: model.ChangeModeRequest}
	devKeyCh := waiting(devKey, model.ChangeApproversAny)
	adminRequestKey := model.ChangeActor{Member: "1", Role: model.RoleAdmin, Key: "claude", KeyID: 7, Mode: model.ChangeModeRequest}
	adminKey := adminRequestKey
	adminKey.Mode = model.ChangeModeAdmin
	for _, tc := range []struct {
		name  string
		actor model.ChangeActor
		ch    model.Change
		ok    bool
	}{
		{"its requester", person("3", model.RoleDeveloper), ch, true},
		{"its requester's AI", model.ChangeActor{Member: "3", Key: "member:3", Client: "hatch"}, ch, true},
		{"an approver", person("2", model.RoleDeveloper), ch, true},
		{"an admin", person("1", model.RoleAdmin), ch, true},
		{"another developer", person("9", model.RoleDeveloper), ch, false},
		{"an approver's AI", model.ChangeActor{Member: "2", Key: "member:2", Client: "hatch", Role: model.RoleDeveloper}, ch, false},
		{"the same box key", model.ChangeActor{Key: "ci", KeyID: 5, Role: model.RoleAdmin, Mode: model.ChangeModeAdmin}, keyCh, true},
		{"a new key given the old key's name", model.ChangeActor{Key: "ci", KeyID: 8, Mode: model.ChangeModeRequest}, keyCh, false},
		{"a request-mode key, its own", devKey, devKeyCh, true},
		{"a request-mode key, its owner's other change", devKey, ch, false},
		{"an admin's request-mode key, another's change", adminRequestKey, ch, false},
		{"an admin's admin-mode key, another's change", adminKey, ch, true},
		{"an admin's narrowed token, another's change", model.ChangeActor{Member: "1", Role: model.RoleAdmin, Key: "member:1", Client: "hatch", Mode: model.ChangeModeRequest}, ch, false},
		{"an admin's narrowed token, its member's change", model.ChangeActor{Member: "1", Role: model.RoleAdmin, Key: "member:1", Client: "hatch", Mode: model.ChangeModeRequest}, waiting(person("1", model.RoleAdmin), model.ChangeApproversAny), true},
		{"once going live", person("3", model.RoleDeveloper), model.Change{State: model.ChangeGoingLive, RequestedBy: person("3", "")}, false},
	} {
		if err := mayCancel(tc.actor, tc.ch, testPolicy); (err == nil) != tc.ok {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}

func TestMayGoLiveNow(t *testing.T) {
	sched := model.Change{Number: 4, State: model.ChangeScheduled, Kind: model.ChangeKindCode}
	freeze := &model.ChangeFreeze{ID: "x", From: "2026-12-24", To: "2026-12-26", Reason: "Christmas"}
	if err := mayGoLiveNow(person("1", model.RoleAdmin), sched, testPolicy, nil); err != nil {
		t.Fatal(err)
	}
	if err := mayGoLiveNow(person("1", model.RoleAdmin), sched, testPolicy, freeze); err == nil || !strings.Contains(err.Error(), "Christmas") {
		t.Fatalf("in a freeze: %v", err)
	}
	lock := sched
	lock.Kind = model.ChangeKindLockdown
	if err := mayGoLiveNow(person("1", model.RoleAdmin), lock, testPolicy, freeze); err != nil {
		t.Fatalf("a lock-down in a freeze: %v", err)
	}
	if err := mayGoLiveNow(person("2", model.RoleDeveloper), sched, testPolicy, nil); err == nil {
		t.Fatal("an approver puts it live now")
	}
	if err := mayGoLiveNow(model.ChangeActor{Role: model.RoleAdmin, Key: "ci", Mode: model.ChangeModeAdmin}, sched, testPolicy, nil); err == nil {
		t.Fatal("an AI puts it live now")
	}
	if err := mayGoLiveNow(model.ChangeActor{Operator: true}, model.Change{State: model.ChangeWaitingApproval}, testPolicy, nil); err == nil {
		t.Fatal("an unapproved change goes live now")
	}
}

// At go-live the approval is checked again: a demoted approver's approval
// no longer holds, nor a free-rein requester who is no admin any more.
func TestStillApproved(t *testing.T) {
	approved := model.Change{State: model.ChangeScheduled, ApprovalNeeded: true, RequestedBy: person("3", model.RoleDeveloper)}
	if err := stillApproved(approved, person("2", model.RoleDeveloper), testPolicy); err != nil {
		t.Fatal(err)
	}
	demoted := model.ChangePolicy{Version: 4, ContentHash: "h", Members: []model.ChangeMember{{Account: "2", Role: model.RoleDeveloper}}}
	if err := stillApproved(approved, person("2", model.RoleDeveloper), demoted); err == nil {
		t.Fatal("a demoted approver's approval holds")
	}
	auto := model.Change{State: model.ChangeScheduled, RequestedBy: person("1", model.RoleAdmin)}
	if err := stillApproved(auto, person("1", model.RoleAdmin), testPolicy); err != nil {
		t.Fatal(err)
	}
	if err := stillApproved(auto, person("1", model.RoleAdmin), demoted); err == nil {
		t.Fatal("a demoted admin's own change holds")
	}
	// A box key's own change holds while the key holds the kind's grant.
	byKey := model.Change{State: model.ChangeScheduled, Kind: model.ChangeKindRemove}
	key := model.ChangeActor{Role: model.RoleAdmin, Key: "ci", KeyID: 3, Mode: model.ChangeModeAdmin, Grants: []string{"apps:admin"}}
	if err := stillApproved(byKey, key, testPolicy); err != nil {
		t.Fatal(err)
	}
	key.Grants = []string{"apps:deploy"}
	if err := stillApproved(byKey, key, testPolicy); err == nil || !strings.Contains(err.Error(), "apps:admin") {
		t.Fatalf("a key that lost the grant: %v", err)
	}
}
