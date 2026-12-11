package console

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// searchTeam is a team admin and a developer who each added one of the
// team's two workspaces, and a contributor, after one overview read of
// both.
type searchTeam struct {
	e                   *testEnv
	lead, dev, con      *browser
	alphaID, bravoID    string
	leadEmail, devEmail string
}

func newSearchTeam(t *testing.T) *searchTeam {
	t.Helper()
	e := newInstallEnv(t)
	now := e.clock.Now()
	alpha := stackFixture(t, gwKeyA, "a0000000000000000000000000000001", "alpha", now)
	bravo := stackFixture(t, gwKeyB, "b0000000000000000000000000000002", "bravo", now)
	f := &searchTeam{e: e, leadEmail: "lead@example.test", devEmail: "dana.reed@example.test"}
	leadID := e.addAccount(f.leadEmail, "the lead's long password", false)
	f.lead = e.browser("192.0.2.180")
	f.lead.mustSignIn(f.leadEmail, "the lead's long password")
	var devID int64
	f.dev, devID = joinTeam(t, f.lead, f.devEmail, "developer", "", "192.0.2.181")
	f.con, _ = joinTeam(t, f.lead, "con@example.test", "contributor", "30", "192.0.2.182")
	f.alphaID = f.lead.mustAddInstall("Alpha", alpha.URL(), gwKeyA)
	// Only team admins connect workspaces now; this one was added by the
	// developer before that.
	f.bravoID = seedTeamInstall(t, e, teamOf(t, e, leadID), devID, "Bravo", bravo)
	// The team's overview reads both workspaces into the cache; search
	// only ever reads that cache.
	if rec := f.lead.do("GET", "/workspaces", nil); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "yard/bravo-web") {
		t.Fatalf("overview: %d", rec.Code)
	}
	return f
}

func search(b *browser, q string) (int, string) {
	b.e.t.Helper()
	rec := b.do("GET", "/search?q="+url.QueryEscape(q), nil)
	return rec.Code, rec.Body.String()
}

// group is the card of one group of results, or "" when there is none.
func group(body, id string) string {
	return between(body, `<section class="card" aria-labelledby="h-`+id+`">`, `</section>`)
}

// The query finds apps, templates and building blocks, repositories,
// people and workspaces, each in its own group and in that order.
func TestSearchFindsEachKindInItsGroup(t *testing.T) {
	f := newSearchTeam(t)
	alpha := "/installs/" + f.alphaID

	code, body := search(f.lead, "alpha")
	if code != http.StatusOK {
		t.Fatalf("search: %d", code)
	}
	for id, want := range map[string]string{
		"apps":       `href="` + alpha + `/apps/` + strings.Repeat("1", 32) + `"`,
		"repos":      `href="` + alpha + `/scans"`,
		"workspaces": `href="` + alpha + `"`,
	} {
		if g := group(body, id); !strings.Contains(g, want) {
			t.Errorf("group %s lacks %s:\n%s", id, want, g)
		}
	}
	for _, want := range []string{"alpha-status", "alpha-wiki", "yard/alpha-web", "yard/alpha-api", "<strong>Alpha</strong>", "Needs your input"} {
		if !strings.Contains(body, want) {
			t.Errorf("searching alpha does not find %q", want)
		}
	}
	apps, repos, spaces := strings.Index(body, `aria-labelledby="h-apps"`), strings.Index(body, `aria-labelledby="h-repos"`), strings.Index(body, `aria-labelledby="h-workspaces"`)
	if apps < 0 || apps > repos || repos > spaces {
		t.Errorf("the groups are out of order: %d %d %d", apps, repos, spaces)
	}

	// The catalog: templates and building blocks, linked to their pages.
	_, body = search(f.lead, "uptime")
	if g := group(body, "catalog"); !strings.Contains(g, `href="/marketplace/apps/uptime-kuma"`) || !strings.Contains(g, "Building block") {
		t.Errorf("searching uptime does not find the building block:\n%s", g)
	}
	if g := group(body, "apps"); !strings.Contains(g, "alpha-status") || !strings.Contains(g, "bravo-status") {
		t.Errorf("searching uptime: apps\n%s", g)
	}
	if len(f.e.srv.templates) == 0 {
		t.Fatal("the console has no templates to search")
	}
	tm := f.e.srv.templates[0]
	_, body = search(f.lead, tm.Title())
	if g := group(body, "catalog"); !strings.Contains(g, `href="`+publicHref(tm)+`"`) || !strings.Contains(g, "Template") {
		t.Errorf("searching %q does not find the template:\n%s", tm.Title(), g)
	}

	// Two words must both match.
	if _, body = search(f.lead, "alpha wiki"); !strings.Contains(group(body, "apps"), "alpha-wiki") || strings.Contains(group(body, "apps"), "alpha-status") {
		t.Errorf("two words: %s", group(body, "apps"))
	}
	// Upper case finds lower case.
	if _, body = search(f.lead, "ALPHA-STATUS"); !strings.Contains(group(body, "apps"), "alpha-status") {
		t.Error("search is case sensitive")
	}
}

// People are for team admins, by name and role; never by email.
func TestSearchPeopleForTeamAdminsOnly(t *testing.T) {
	f := newSearchTeam(t)
	_, body := search(f.lead, "dana")
	g := group(body, "people")
	if !strings.Contains(g, "Dana Reed") || !strings.Contains(g, "Team developer") || !strings.Contains(g, `href="/team"`) {
		t.Errorf("a team admin does not find the developer:\n%s", g)
	}
	if strings.Contains(body, f.devEmail) || strings.Contains(body, "dana.reed") {
		t.Error("search shows a teammate's email address")
	}
	// The email's domain is not searched.
	if _, body = search(f.lead, "example.test"); group(body, "people") != "" {
		t.Error("search matches people by email address")
	}
	for name, b := range map[string]*browser{"developer": f.dev, "contributor": f.con} {
		_, body := search(b, "dana")
		if group(body, "people") != "" {
			t.Errorf("a %s finds people", name)
		}
		_, body = search(b, "lead")
		if group(body, "people") != "" {
			t.Errorf("a %s finds the team admin", name)
		}
	}
}

// A person finds what is on the team's workspaces, whoever added them;
// another team's member finds nothing of them, though the team's overview
// has read them.
func TestSearchOnlyOpenableWorkspaces(t *testing.T) {
	f := newSearchTeam(t)
	// The team admin finds the workspace the developer added.
	_, body := search(f.lead, "bravo")
	if !strings.Contains(group(body, "apps"), "/installs/"+f.bravoID+"/apps/") || !strings.Contains(group(body, "workspaces"), "Bravo") {
		t.Errorf("the team admin does not find the developer's workspace:\n%s", body)
	}
	// The developer finds the one the team admin added.
	_, body = search(f.dev, "alpha")
	if !strings.Contains(group(body, "apps"), "/installs/"+f.alphaID+"/apps/") || !strings.Contains(group(body, "workspaces"), "Alpha") {
		t.Errorf("the developer does not find the team admin's workspace:\n%s", body)
	}
	// A contributor finds the team's workspaces too.
	_, body = search(f.con, "bravo")
	if !strings.Contains(group(body, "workspaces"), "Bravo") {
		t.Errorf("the contributor does not find the team's workspace:\n%s", body)
	}
	// Another team finds nothing.
	outsider, _ := f.e.signedInBrowser("outsider@example.test", "192.0.2.183")
	for _, q := range []string{"alpha", "bravo"} {
		_, body = search(outsider, q)
		for _, bad := range []string{q + "-status", "yard/" + q + "-web", f.alphaID, f.bravoID} {
			if strings.Contains(body, bad) {
				t.Errorf("another team's member finds %q", bad)
			}
		}
		if !strings.Contains(body, "Nothing matches") {
			t.Errorf("searching %s from another team finds something", q)
		}
	}
}

// An empty query shows a hint; hostile input is cut to 100 characters,
// escaped, and never an error page.
func TestSearchQueryHintLimitAndEscaping(t *testing.T) {
	f := newSearchTeam(t)
	for _, q := range []string{"", "   ", "\x00\x01"} {
		code, body := search(f.lead, q)
		if code != http.StatusOK || !strings.Contains(body, "Search your workspaces") || !strings.Contains(body, "people on your team") {
			t.Errorf("query %q: %d, no hint", q, code)
		}
	}
	if _, body := search(f.dev, ""); strings.Contains(body, "people on your team") {
		t.Error("the hint offers people to a developer")
	}

	// 10 KB is cut to 100 characters, counted in characters.
	for _, c := range []string{"a", "é", "工"} {
		code, body := search(f.lead, strings.Repeat(c, 10*1024))
		if code != http.StatusOK {
			t.Fatalf("10 KB of %q: %d", c, code)
		}
		if !strings.Contains(body, `value="`+strings.Repeat(c, 100)+`"`) || strings.Contains(body, strings.Repeat(c, 101)) {
			t.Errorf("10 KB of %q is not cut to 100 characters", c)
		}
	}

	_, plain := search(f.lead, "alpha")
	emails := strings.Count(plain, f.leadEmail)
	for _, q := range []string{
		`<script>alert(1)</script>`,
		`"><img src=x onerror=alert(1)>`,
		`{{.Account.Email}} {{template "base" .}}`,
		`'; DROP TABLE accounts; --`,
		`alpha' OR '1'='1`,
		`%00 \u0000 ../../etc/passwd`,
	} {
		code, body := search(f.lead, q)
		if code != http.StatusOK {
			t.Errorf("%q: status %d", q, code)
			continue
		}
		low := strings.ToLower(withoutConsoleJS(body))
		if strings.Contains(low, "<script") || strings.Contains(low, "<img") || strings.Contains(low, " style=") {
			t.Errorf("%q is not escaped", q)
		}
		if strings.Count(body, f.leadEmail) != emails {
			t.Errorf("%q ran as a template", q)
		}
		if strings.Contains(body, "Something went wrong") {
			t.Errorf("%q gave an error page", q)
		}
	}
	// The store still works after the SQL-like text.
	if _, body := search(f.lead, "alpha"); !strings.Contains(group(body, "apps"), "alpha-status") {
		t.Error("search broke after hostile input")
	}
	// Signed out, search is the sign-in page.
	anon := f.e.browser("192.0.2.189")
	if rec := anon.do("GET", "/search?q=alpha", nil); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/signin?next=%2Fsearch%3Fq%3Dalpha" {
		t.Errorf("signed out: %d %q", rec.Code, rec.Header().Get("Location"))
	}
}
