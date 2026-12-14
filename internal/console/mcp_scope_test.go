package console

import (
	"slices"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// env:read goes to every role; env:write, which saves an app's
// environment, to admins and developers only.
func TestEnvRoleGrants(t *testing.T) {
	bundles := []gateway.Bundle{gateway.EnvBundle(nil)}
	for role, write := range map[Role]bool{RoleAdmin: true, RoleDeveloper: true, RoleContributor: false} {
		got := roleGrants(role, bundles)
		if !slices.Contains(got, "env:read") || slices.Contains(got, "env:write") != write {
			t.Errorf("%s: %v", role, got)
		}
	}
}

// sites:publish commits to a site's main branch and starts its build: an
// admin's and a developer's token carry it, a contributor's never does.
func TestSitesPublishRoleGrants(t *testing.T) {
	bundles := []gateway.Bundle{
		gateway.SitesBundle(nil),
		{Name: "gitea", Scopes: map[string][]string{"read": {"gitea.repo_get"}, "propose": {"gitea.repo_change_files"}, "write": {"gitea.repo_change_files"}}},
		{Name: "builds", Scopes: map[string][]string{"read": {"builds.list"}, "build": {"builds.start"}}},
	}
	for role, want := range map[Role]bool{RoleAdmin: true, RoleDeveloper: true, RoleContributor: false} {
		got := roleGrants(role, bundles)
		if slices.Contains(got, "sites:publish") != want {
			t.Errorf("%s: %v", role, got)
		}
		if role == RoleContributor && (slices.Contains(got, "gitea:write") || slices.Contains(got, "builds:build")) {
			t.Errorf("contributor: %v", got)
		}
	}
	if roleAllowsGrant(RoleContributor, "sites:publish") || !roleAllowsGrant(RoleDeveloper, "sites:publish") {
		t.Fatal("roleAllowsGrant for sites:publish")
	}
	if a, ok := parseGatewayScope("sites:publish apps:read"); !ok || len(a.give(roleGrants(RoleContributor, bundles))) != 0 {
		t.Fatalf("a contributor asking for sites:publish: %+v %v", a, ok)
	}
}

// The change queue's grants: every role reads, admins and developers and
// contributors propose, and only an admin's token may approve. A
// non-admin approver approves as a person in the console, never through
// their AI. changes:report is a pipeline's, never in a token.
func TestChangesRoleGrants(t *testing.T) {
	bundles := []gateway.Bundle{gateway.ChangesBundle(nil)}
	approve := model.ChangesBundleName + ":" + model.ChangesApproveScope
	for role, want := range map[Role]bool{RoleAdmin: true, RoleDeveloper: false, RoleContributor: false} {
		got := roleGrants(role, bundles)
		for _, g := range []string{"changes:read", "changes:propose"} {
			if !slices.Contains(got, g) {
				t.Errorf("%s lacks %s: %v", role, g, got)
			}
		}
		if slices.Contains(got, approve) != want || roleAllowsGrant(role, approve) != want {
			t.Errorf("%s and %s: %v", role, approve, got)
		}
		if slices.Contains(got, model.ChangesReportGrant) || roleAllowsGrant(role, model.ChangesReportGrant) {
			t.Errorf("%s may hold %s", role, model.ChangesReportGrant)
		}
	}
	// A refresh drops approve from a member who is no longer an admin.
	if got := stillAllowed(RoleDeveloper, "changes:read "+approve); !slices.Equal(got, []string{"changes:read"}) {
		t.Fatalf("still allowed: %v", got)
	}
}
