package console

import (
	"slices"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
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
