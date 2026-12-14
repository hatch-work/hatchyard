package gateway

import (
	"context"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// The approver mark counts for developers only: a contributor marked as an
// approver never approves, an admin approves by role, and a policy that
// marks a non-developer is saved without the mark.
func TestApproverMarkCountsForDevelopersOnly(t *testing.T) {
	asker := person("3", model.RoleDeveloper)
	for _, tc := range []struct {
		name   string
		member model.ChangeMember
		actor  model.ChangeActor
		may    bool
	}{
		{"a developer marked", model.ChangeMember{Account: "5", Role: model.RoleDeveloper, Approver: true}, person("5", model.RoleDeveloper), true},
		{"a developer not marked", model.ChangeMember{Account: "5", Role: model.RoleDeveloper}, person("5", model.RoleDeveloper), false},
		{"a contributor marked", model.ChangeMember{Account: "5", Role: model.RoleContributor, Approver: true}, person("5", model.RoleContributor), false},
		{"a contributor not marked", model.ChangeMember{Account: "5", Role: model.RoleContributor}, person("5", model.RoleContributor), false},
		{"an admin marked", model.ChangeMember{Account: "5", Role: model.RoleAdmin, Approver: true}, person("5", model.RoleAdmin), true},
		{"an admin not marked", model.ChangeMember{Account: "5", Role: model.RoleAdmin}, person("5", model.RoleAdmin), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := model.ChangePolicy{Version: 1, TimeZone: "UTC", AnyTime: true, Members: []model.ChangeMember{
				{Account: "3", Role: model.RoleDeveloper}, tc.member}}
			ch := waiting(asker, model.ChangeApproversAny)
			if err := mayApprove(tc.actor, ch, p); (err == nil) != tc.may {
				t.Fatalf("mayApprove: %v, want may %v", err, tc.may)
			}
			// At go-live the same rule holds for whoever approved it.
			ch.State, ch.DecidedBy = model.ChangeScheduled, &tc.actor
			if err := stillApproved(ch, tc.actor, p); (err == nil) != tc.may {
				t.Fatalf("stillApproved: %v, want may %v", err, tc.may)
			}
		})
	}

	// A policy PUT that marks a contributor or an admin as approver is
	// accepted, without the mark.
	h := newAPIHarness(t)
	in := model.ChangePolicy{Version: 1, ContentHash: "h1", TimeZone: "UTC", AnyTime: true, Members: []model.ChangeMember{
		{Account: "1", Role: model.RoleAdmin, Approver: true},
		{Account: "2", Role: model.RoleDeveloper, Approver: true},
		{Account: "4", Role: model.RoleContributor, Approver: true},
	}}
	if _, err := h.g.PutChangePolicy(context.Background(), "console", in); err != nil {
		t.Fatal(err)
	}
	got, err := h.g.ChangePolicy()
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range got.Members {
		if m.Approver != (m.Role == model.RoleDeveloper) {
			t.Fatalf("member %s (%s) kept approver %v", m.Account, m.Role, m.Approver)
		}
	}
}
