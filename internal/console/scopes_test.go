package console

import (
	"html"
	"net/http"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

const (
	proposeLabel = "Propose changes (on a branch; cannot change the main branch)"
	mergeLabel   = "Merge changes into the main branch"
)

// inOrder fails unless every want is in s, each after the one before.
func inOrder(t *testing.T, what, s string, want ...string) {
	t.Helper()
	at := 0
	for _, w := range want {
		i := strings.Index(s[at:], w)
		if i < 0 {
			t.Errorf("%s: %q is missing or out of order", what, w)
			return
		}
		at += i + len(w)
	}
}

// gitea's propose and merge rights each get a group of their own, with a
// plain label, both counted as write, in the order read, propose, write,
// merge, admin.
func TestGiteaProposeAndMergeGroups(t *testing.T) {
	e := newEnv(t, "")
	groups, err := e.srv.bundleToolGroups("gitea", nil)
	if err != nil {
		t.Fatal(err)
	}
	var scopes []string
	by := map[string]toolGroup{}
	for _, g := range groups {
		scopes = append(scopes, g.Scope)
		by[g.Scope] = g
	}
	if got := strings.Join(scopes, ","); got != "read,propose,write,merge,admin" {
		t.Fatalf("group order %s", got)
	}
	if g := by["propose"]; g.Label != proposeLabel || !g.Write || g.Grant != "gitea:propose" || len(g.Tools) == 0 {
		t.Errorf("propose group %+v", g)
	}
	if g := by["merge"]; g.Label != mergeLabel || !g.Write || g.Grant != "gitea:merge" || len(g.Tools) != 2 {
		t.Errorf("merge group %+v", g)
	}
	if by["read"].Label != "" || by["write"].Label != "" {
		t.Error("read or write has a label")
	}
	tv := toolsViewOf(groups)
	write := len(by["propose"].Tools) + len(by["write"].Tools) + len(by["merge"].Tools) + len(by["admin"].Tools)
	if tv.Read != len(by["read"].Tools) || tv.Write != write || tv.Total != tv.Read+tv.Write {
		t.Errorf("counts: %d read, %d write of %d; want %d write", tv.Read, tv.Write, tv.Total, write)
	}

	// The markdown doc.
	it, ok := e.srv.marketItemAny(kindTool, "gitea")
	if !ok {
		t.Fatal("no gitea")
	}
	doc := e.srv.marketDoc(it)
	inOrder(t, "gitea doc", doc,
		"### Gitea read (read)",
		"### Gitea propose (write)\n\n"+proposeLabel+".\n\nNeeds the right `gitea:propose`.",
		"### Gitea write (write)",
		"### Gitea merge (write)\n\n"+mergeLabel+".\n\nNeeds the right `gitea:merge`.",
		"### Gitea admin (write)")

	// The marketplace page.
	body := e.browser("192.0.2.82").do("GET", "/marketplace/tools/gitea", nil).Body.String()
	inOrder(t, "gitea page", body,
		`<span class="muted">propose</span> <span class="mkt-group-label">`+html.EscapeString(proposeLabel)+`</span></span><span class="mkt-rw mkt-rw-w">write</span>`,
		`<span class="muted">write</span></span><span class="mkt-rw mkt-rw-w">write</span>`,
		`<span class="muted">merge</span> <span class="mkt-group-label">`+mergeLabel+`</span></span><span class="mkt-rw mkt-rw-w">write</span>`)

	// A template's key with gitea:write may call what propose and merge
	// open, and says so; it holds no admin right.
	tg, err := e.srv.bundleToolGroups("gitea", templateInstallGrants)
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range tg {
		if want := g.Scope != "admin"; g.KeyHas != want {
			t.Errorf("template key on %s: %v", g.Scope, g.KeyHas)
		}
	}
}

// Connect your AI offers propose and merge with their labels beside the
// building block's name, and its grants from least to most power.
func TestKeysPageOffersProposeAndMerge(t *testing.T) {
	_, a, g, id := keysSetup(t)
	g.bundles = []gateway.Bundle{
		{Name: "gitea", Revision: 6, Scopes: map[string][]string{"read": {"gitea.list"}, "write": {"gitea.make", "gitea.merge"},
			"propose": {"gitea.make"}, "merge": {"gitea.merge"}, "admin": {"gitea.drop"}, "operator": {}}},
	}
	body := a.do("GET", "/installs/"+id+"/keys", nil).Body.String()
	inOrder(t, "keys page", body,
		`<b>propose</b>: `+html.EscapeString(proposeLabel)+`</p>`,
		`<b>merge</b>: `+mergeLabel+`</p>`,
		`value="gitea:read"> <span class="sr-only">gitea:</span>read</label>`,
		`value="gitea:propose"> <span class="sr-only">gitea:</span>propose</label>`,
		`value="gitea:write"> <span class="sr-only">gitea:</span>write</label>`,
		`value="gitea:merge"> <span class="sr-only">gitea:</span>merge</label>`,
		`value="gitea:admin"> <span class="sr-only">gitea:</span>admin</label>`,
		`value="scans:report"`)
	if rec := a.createKey(id, "proposer", "gitea:read", "gitea:propose"); rec.Code != http.StatusOK {
		t.Fatalf("create with propose: %d", rec.Code)
	}
	if k := g.keyReqs[len(g.keyReqs)-1]; strings.Join(k.Grants, ",") != "gitea:read,gitea:propose" {
		t.Errorf("grants sent %v", k.Grants)
	}
}

// The workspace map groups propose and merge with their labels too, each
// tool under the narrowest right that opens it.
func TestMapToolGroupsProposeAndMerge(t *testing.T) {
	b := gateway.Bundle{Name: "gitea",
		Tools:  []gateway.Tool{{Name: "gitea.list"}, {Name: "gitea.make"}, {Name: "gitea.merge"}, {Name: "gitea.fork"}, {Name: "gitea.drop"}},
		Scopes: map[string][]string{"read": {"gitea.list"}, "write": {"gitea.make", "gitea.merge", "gitea.fork"}, "propose": {"gitea.make"}, "merge": {"gitea.merge"}, "admin": {"gitea.drop"}}}
	var got []string
	for _, g := range toolGroups(b) {
		got = append(got, g.Label+"="+strings.Join(g.Names, " "))
	}
	want := "Read=gitea.list|" + proposeLabel + "=gitea.make|Write=gitea.fork|" + mergeLabel + "=gitea.merge|Admin=gitea.drop"
	if strings.Join(got, "|") != want {
		t.Errorf("map groups\n got %s\nwant %s", strings.Join(got, "|"), want)
	}
}
