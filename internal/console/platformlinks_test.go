package console

import (
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestPlatformURLs(t *testing.T) {
	e := newInstallEnv(t)
	got := e.srv.platformURLs(Install{URL: "https://yard.example.com"})
	// The catalog's own manifests say which tools have a public host.
	for _, n := range e.srv.catalog.Names() {
		mf, _, err := e.srv.catalog.Get(n)
		if err != nil {
			t.Fatal(err)
		}
		var want []string
		if !mf.Internal() {
			for _, h := range mf.Hosts {
				want = append(want, "https://"+h.Name+".example.com")
			}
		}
		if !reflect.DeepEqual(got[n], want) {
			t.Errorf("%s: got %v, want %v", n, got[n], want)
		}
	}
	if !reflect.DeepEqual(got["gitea"], []string{"https://gitea.example.com"}) ||
		!reflect.DeepEqual(got["jenkins"], []string{"https://jenkins.example.com"}) {
		t.Errorf("gitea and jenkins: %v", got)
	}
	if _, ok := got["registry"]; ok {
		t.Errorf("the registry has no public address: %v", got["registry"])
	}

	// An ordered server's name carries its IP; the links use it all the same.
	ip := e.srv.platformURLs(Install{URL: "https://yard.203.0.113.7.sslip.io"})
	if !reflect.DeepEqual(ip["gitea"], []string{"https://gitea.203.0.113.7.sslip.io"}) {
		t.Errorf("sslip: %v", ip["gitea"])
	}

	for _, bad := range []string{"", "not a url", "http://127.0.0.1:9", "https://%zz"} {
		if m := e.srv.platformURLs(Install{URL: bad}); len(m) != 0 {
			t.Errorf("%q gave %v", bad, m)
		}
	}
}

// domainInstall stores an install whose address is yard.example.com but whose
// connection is pinned to the fake gateway on 127.0.0.1.
func domainInstall(t *testing.T, e *testEnv, acct int64, id string, g *fakeGateway, key string) {
	t.Helper()
	domainInstallAt(t, e, acct, id, "yard.example.com", g, key)
}

// domainInstallAt is domainInstall with the gateway's host name chosen.
func domainInstallAt(t *testing.T, e *testEnv, acct int64, id, host string, g *fakeGateway, key string) {
	t.Helper()
	sealed, err := e.srv.sealer.Seal(id, []byte(key))
	if err != nil {
		t.Fatal(err)
	}
	port := g.URL()[strings.LastIndex(g.URL(), ":"):]
	if err := e.store.CreateInstall(Install{ID: id, TeamID: teamOf(t, e, acct), AccountID: acct, Name: "Domain box", URL: "http://" + host + port,
		InstallID: g.installID, SealedKey: sealed, CreatedAt: e.clock.Now(), PinIP: "127.0.0.1"}); err != nil {
		t.Fatal(err)
	}
}

func TestMapLinksPlatform(t *testing.T) {
	e := newInstallEnv(t)
	g := newFakeGateway(t, gwKeyA, gwInstallID)
	g.bundles = toolBundles()
	acct := e.addAccount("map@example.test", "a long test password", false)
	id := strings.Repeat("c", 32)
	domainInstall(t, e, acct, id, g, gwKeyA)
	b := e.browser("192.0.2.150")
	b.mustSignIn("map@example.test", "a long test password")
	body := b.do("GET", "/installs/"+id+"/map", nil).Body.String()
	for _, want := range []string{`href="https://gitea.example.com" rel="noreferrer">https://gitea.example.com</a>`, `href="https://jenkins.example.com" rel="noreferrer">https://jenkins.example.com</a>`} {
		if !strings.Contains(body, want) {
			t.Errorf("the map lacks %q", want)
		}
	}
}

func TestMarketOpenTool(t *testing.T) {
	e := newInstallEnv(t)
	g := newFakeGateway(t, gwKeyA, gwInstallID) // gitea installed, not jenkins
	acct := e.addAccount("mk@example.test", "a long test password", false)
	id := strings.Repeat("d", 32)
	domainInstall(t, e, acct, id, g, gwKeyA)
	b := e.browser("192.0.2.151")
	b.mustSignIn("mk@example.test", "a long test password")
	rec := b.do("GET", "/installs/"+id+"/market", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `href="/installs/`+id+`/open/gitea" rel="noreferrer">Open Gitea</a>`) {
		t.Error("an installed Gitea has no Open link")
	}
	if strings.Contains(body, "Open Jenkins") || strings.Contains(body, "example.com") {
		t.Error("Jenkins is not installed but has an Open link")
	}
}

func TestOverviewStackListsToolLinks(t *testing.T) {
	e := newInstallEnv(t)
	g := stackFixture(t, gwKeyA, gwInstallID, "alpha", e.clock.Now())
	acct := e.addAccount("ov@example.test", "a long test password", false)
	id := strings.Repeat("e", 32)
	domainInstall(t, e, acct, id, g, gwKeyA)
	b := e.browser("192.0.2.152")
	b.mustSignIn("ov@example.test", "a long test password")
	e.clock.Advance(time.Second)
	body := b.do("GET", "/", nil).Body.String()
	for _, want := range []string{`<a href="/installs/` + id + `/open/gitea" rel="noreferrer">Gitea</a>`, `<a href="/installs/` + id + `/open/jenkins" rel="noreferrer">Jenkins</a>`} {
		if !strings.Contains(body, want) {
			t.Errorf("the Stacks card lacks %q", want)
		}
	}
}

// The stack is the team's: a teammate's overview lists it with the same
// tool links as the member who added it, and the links open.
func TestOverviewToolLinksForEveryTeamMember(t *testing.T) {
	e := newInstallEnv(t)
	g := stackFixture(t, gwKeyA, gwInstallID, "alpha", e.clock.Now())
	acct := e.addAccount("own@example.test", "a long test password", false)
	id := strings.Repeat("9", 32)
	domainInstall(t, e, acct, id, g, gwKeyA)
	owner := e.browser("192.0.2.160")
	owner.mustSignIn("own@example.test", "a long test password")
	dev, _ := joinTeam(t, owner, "mate@example.test", "developer", "", "192.0.2.161")
	e.clock.Advance(time.Second)
	if body := owner.do("GET", "/", nil).Body.String(); !strings.Contains(body, "/installs/"+id+"/open/gitea") {
		t.Error("the owner's overview lacks their own tool links")
	}
	body := dev.do("GET", "/", nil).Body.String()
	if !strings.Contains(body, "yard/alpha-web") {
		t.Fatal("the teammate does not see the team's stack")
	}
	if !strings.Contains(body, "/installs/"+id+"/open/gitea") {
		t.Error("the teammate is not offered the team stack's tool links")
	}
	if rec := dev.do("GET", "/installs/"+id+"/open/gitea", nil); rec.Code == http.StatusNotFound {
		t.Error("the teammate's tool link is a 404")
	}
}

// On a stack with no domain of its own the tools' hosts hold the server's IP.
// No page may show it (the test-wide scanner checks every response too); the
// links go through the console's /open/ route.
func TestPlatformLinksOnIPStackHideTheIP(t *testing.T) {
	e := newInstallEnv(t)
	g := stackFixture(t, gwKeyA, gwInstallID, "alpha", e.clock.Now())
	acct := e.addAccount("ip@example.test", "a long test password", false)
	id := strings.Repeat("f", 32)
	domainInstallAt(t, e, acct, id, "yard.127.0.0.1.sslip.io", g, gwKeyA)
	b := e.browser("192.0.2.153")
	b.mustSignIn("ip@example.test", "a long test password")
	for _, tc := range []struct{ path, want string }{
		{"/installs/" + id + "/map", `href="/installs/` + id + `/open/gitea"`},
		{"/installs/" + id + "/market", `href="/installs/` + id + `/open/jenkins" rel="noreferrer">Open Jenkins</a>`},
		{"/", `<a href="/installs/` + id + `/open/gitea" rel="noreferrer">Gitea</a>`},
	} {
		rec := b.do("GET", tc.path, nil)
		body := rec.Body.String()
		if rec.Code != http.StatusOK || !strings.Contains(body, tc.want) {
			t.Errorf("%s: %d, lacks %q", tc.path, rec.Code, tc.want)
		}
		if strings.Contains(body, "127.0.0.1") || strings.Contains(body, "sslip.io") {
			t.Errorf("%s shows the server's address", tc.path)
		}
	}
	// The route itself still reaches the tool, with the address only in the header.
	rec := b.do("GET", "/installs/"+id+"/open/gitea", nil)
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "https://gitea.127.0.0.1.sslip.io" {
		t.Errorf("open on an IP stack: %d %q", rec.Code, rec.Header().Get("Location"))
	}
}

func TestOpenToolRedirect(t *testing.T) {
	e := newInstallEnv(t)
	g := newFakeGateway(t, gwKeyA, gwInstallID)
	acct := e.addAccount("op@example.test", "a long test password", false)
	id := strings.Repeat("a", 32)
	domainInstall(t, e, acct, id, g, gwKeyA)
	b := e.browser("192.0.2.154")
	b.mustSignIn("op@example.test", "a long test password")

	rec := b.do("GET", "/installs/"+id+"/open/gitea", nil)
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "https://gitea.example.com" || rec.Body.Len() != 0 {
		t.Errorf("gitea: %d %q body %q", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}
	for _, bundle := range []string{"nothing-here", "rollouts", "registry"} {
		if rec := b.do("GET", "/installs/"+id+"/open/"+bundle, nil); rec.Code != http.StatusNotFound || rec.Header().Get("Location") != "" {
			t.Errorf("%s: %d", bundle, rec.Code)
		}
	}
	// A stack with no domain has nothing to open.
	g2 := newFakeGateway(t, gwKeyB, "b0000000000000000000000000000002")
	id2 := b.mustAddInstall("Plain", g2.URL(), gwKeyB)
	if rec := b.do("GET", "/installs/"+id2+"/open/gitea", nil); rec.Code != http.StatusNotFound {
		t.Errorf("no domain: %d", rec.Code)
	}
	// Another account's install answers as it does everywhere else.
	e.addAccount("other@example.test", "a long test password", false)
	ob := e.browser("192.0.2.155")
	ob.mustSignIn("other@example.test", "a long test password")
	want := ob.do("GET", "/installs/"+id+"/map", nil)
	got := ob.do("GET", "/installs/"+id+"/open/gitea", nil)
	if got.Code != want.Code || got.Code != http.StatusNotFound || got.Header().Get("Location") != "" || got.Body.String() != want.Body.String() {
		t.Errorf("stranger: %d vs %d", got.Code, want.Code)
	}
}
