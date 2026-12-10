package console

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// roleRequest is one request of the role matrix, and what each role gets.
type roleRequest struct {
	method, path string
	form         url.Values
	// want is the status for admin, developer and contributor: the
	// handler's success status, or 403.
	want [3]int
}

func TestWorkspaceRoleMatrix(t *testing.T) {
	const id = "{id}"
	rows := []roleRequest{
		{"GET", "/installs/new", nil, [3]int{http.StatusOK, 403, 403}},
		{"POST", "/installs", url.Values{"name": {"Second box"}, "url": {"{gw2}"}, "key": {gwKeyB}}, [3]int{http.StatusSeeOther, 403, 403}},
		{"GET", "/installs/" + id + "/remove", nil, [3]int{http.StatusOK, 403, 403}},
		{"POST", "/installs/" + id + "/edit", url.Values{"name": {"Renamed"}}, [3]int{http.StatusSeeOther, 403, 403}},
		{"POST", "/installs/" + id + "/remove", nil, [3]int{http.StatusSeeOther, 403, 403}},
		{"POST", "/installs/" + id + "/domain", url.Values{"base": {"apps.acme.org"}}, [3]int{http.StatusOK, 403, 403}},
		{"POST", "/installs/" + id + "/keys", url.Values{"name": {"laptop"}, "grant": {"scans:report"}}, [3]int{http.StatusOK, 403, 403}},
		{"POST", "/installs/" + id + "/keys/old-laptop/revoke", nil, [3]int{http.StatusOK, 403, 403}},
		{"POST", "/installs/" + id + "/requests", url.Values{"action": {"remove"}, "bundle": {"gitea"}}, [3]int{http.StatusSeeOther, 403, 403}},
		{"POST", "/installs/" + id + "/requests", url.Values{"action": {"remove"}, "bundle": {"gitea"}, "purge": {"1"}, "confirm": {"gitea"}}, [3]int{http.StatusSeeOther, 403, 403}},
		{"POST", "/installs/" + id + "/requests", url.Values{"action": {"add"}, "bundle": {"argocd"}}, [3]int{http.StatusSeeOther, http.StatusSeeOther, 403}},
		{"POST", "/installs/" + id + "/requests", url.Values{"action": {"upgrade"}, "bundle": {"gitea"}}, [3]int{http.StatusSeeOther, http.StatusSeeOther, 403}},
		{"POST", "/installs/" + id + "/apps", url.Values{"recipe": {"uptime-kuma"}, "name": {"{role}"}, "size": {"small"}}, [3]int{http.StatusSeeOther, http.StatusSeeOther, 403}},
	}
	roles := []string{"admin", "developer", "contributor"}
	for _, row := range rows {
		f := newWorkspaceTeam(t)
		nameWorkspace(t, f.e, f.g)
		// No name resolves: setting a base domain must not reach real DNS.
		(&fakeNames{names: map[string][]string{}, txts: map[string][]string{}, certs: map[string]bool{}}).install(f.e.srv)
		f.g.mu.Lock()
		f.g.keys = append(f.g.keys, gateway.Key{Name: "old-laptop", Grants: []string{"scans:report"}})
		f.g.mu.Unlock()
		// A second server, so that connecting one can succeed.
		gw2 := newFakeGateway(t, gwKeyB, "fedcba9876543210fedcba9876543210")
		path := strings.Replace(row.path, id, f.id, 1)
		// Developer and contributor go first: the admin's request may
		// remove the workspace.
		for _, i := range []int{1, 2, 0} {
			b := []*browser{f.admin, f.dev, f.con}[i]
			var form url.Values
			if row.method == "POST" {
				form = url.Values{"csrf": {b.csrf("/account")}}
				for k, v := range row.form {
					switch v[0] {
					case "{gw2}":
						v = []string{gw2.URL()}
					case "{role}":
						v = []string{"kuma-" + roles[i]}
					}
					form[k] = v
				}
			}
			before := f.g.hits.Load()
			rec := b.do(row.method, path, form)
			if want := row.want[i]; rec.Code != want {
				t.Errorf("%s: %s %s %v: %d, want %d", roles[i], row.method, path, row.form, rec.Code, want)
			}
			if rec.Code != http.StatusForbidden {
				continue
			}
			if f.g.hits.Load() != before {
				t.Errorf("%s: %s %s: refused, but the gateway was called", roles[i], row.method, path)
			}
			ins, err := f.e.store.ListInstalls(f.team)
			if err != nil || len(ins) != 1 || ins[0].ID != f.id || ins[0].Name != "Team box" || ins[0].BaseDomain != "" {
				t.Errorf("%s: %s %s: refused, but the team's workspaces changed: %+v %v", roles[i], row.method, path, ins, err)
			}
		}
	}
}

func TestNonAdminsSeeNoAdminControls(t *testing.T) {
	f := newWorkspaceTeam(t)
	nameWorkspace(t, f.e, f.g)
	(&fakeNames{names: map[string][]string{"yard." + wsDomain: {serverIP}}, txts: map[string][]string{}, certs: map[string]bool{}}).install(f.e.srv)
	// An unchecked base domain puts a "Check DNS" to-do on the overview.
	if err := f.e.store.SetInstallBaseDomain(f.team, f.id, "apps.example.test", false); err != nil {
		t.Fatal(err)
	}
	base := "/installs/" + f.id
	pages := []string{"/workspaces", base, base + "/edit", base + "/keys", base + "/market", base + "/apps"}
	controls := []string{
		`action="/installs"`,
		`href="` + base + `/remove"`,
		`action="` + base + `/edit"`,
		`action="` + base + `/keys"`,
		`action="` + base + `/domain"`,
		`/revoke"`,
		`name="action" value="remove"`,
		"Check DNS",
	}
	f.g.mu.Lock()
	f.g.keys = append(f.g.keys, gateway.Key{Name: "laptop", Grants: []string{"scans:report"}})
	f.g.mu.Unlock()
	all := func(b *browser) string {
		var sb strings.Builder
		for _, p := range pages {
			rec := b.do("GET", p, nil)
			if rec.Code != http.StatusOK {
				t.Errorf("GET %s: %d", p, rec.Code)
			}
			sb.WriteString(rec.Body.String())
		}
		return sb.String()
	}
	admin := all(f.admin)
	for _, c := range controls {
		if !strings.Contains(admin, c) {
			t.Errorf("the admin's pages lack %q", c)
		}
	}
	for who, b := range map[string]*browser{"developer": f.dev, "contributor": f.con} {
		body := all(b)
		for _, c := range controls {
			if strings.Contains(body, c) {
				t.Errorf("the %s's pages carry %q", who, c)
			}
		}
	}
	// With no workspace, only the admin is offered to connect one.
	if err := f.e.store.DeleteInstall(f.team, f.id); err != nil {
		t.Fatal(err)
	}
	if body := f.admin.do("GET", "/workspaces", nil).Body.String(); !strings.Contains(body, `href="/installs/new"`) {
		t.Error("the admin is not offered to connect a workspace")
	}
	for who, b := range map[string]*browser{"developer": f.dev, "contributor": f.con} {
		if body := b.do("GET", "/workspaces", nil).Body.String(); strings.Contains(body, `href="/installs/new"`) {
			t.Errorf("the %s is offered to connect a workspace", who)
		}
	}
}
