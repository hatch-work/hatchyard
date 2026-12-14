package console

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/registrar"
	"github.com/hatch-work/hatchyard/internal/registrar/registrartest"
)

// The pointing tests buy pointName for a team whose workspace is
// yard.ws.example.test, with two running apps: site, at
// site.ws.example.test, and blog, at blog.ws.example.test. The env's
// workspace domain is example.com. pointName is not a reserved example
// name, because an app never takes one of those as its domain
// (recipes.CheckExtraHost); the custom domain tests use the same one.
const (
	pointName  = "acme.org"
	siteTarget = "site." + wsDomain
	blogTarget = "blog." + wsDomain
	blogApp    = "app-blog"
)

type pointEnv struct {
	*domainsEnv
	installID string
	certMu    sync.Mutex
	certs     map[string]bool
}

func newPointEnv(t *testing.T) *pointEnv {
	t.Helper()
	e := newDomainsEnv(t)
	e.reg.Now = e.clock.Now
	e.reg.SetPrice(pointName, registrartest.Price{Purchase: "10.99", Renewal: "12.99"})
	p := &pointEnv{domainsEnv: e, installID: e.place(), certs: map[string]bool{}}
	e.gw.mu.Lock()
	for i := range e.gw.apps {
		if e.gw.apps[i].ID == shopSiteApp {
			e.gw.apps[i].State, e.gw.apps[i].Placed, e.gw.apps[i].Hosts = "running", true, []string{siteTarget}
		}
	}
	e.gw.apps = append(e.gw.apps, gateway.App{ID: blogApp, Name: "blog", Recipe: "uptime-kuma", State: "running", Placed: true,
		Hosts: []string{blogTarget}})
	e.gw.mu.Unlock()
	e.srv.probeCert = func(_ context.Context, host string) bool {
		p.certMu.Lock()
		defer p.certMu.Unlock()
		return p.certs[host]
	}
	return p
}

func (p *pointEnv) issue(host string) {
	p.certMu.Lock()
	p.certs[host] = true
	p.certMu.Unlock()
}

func (p *pointEnv) appValue(app string) string { return p.installID + "/" + app }

// startBuyFor posts the buy form for pointName pointing at app ("" for none)
// and returns the pending order and its session.
func (p *pointEnv) startBuyFor(app string) (domainOrder, string) {
	p.t.Helper()
	b := p.admin()
	rec := p.buy(b, buyForm(b.csrf("/domains"), pointName, 1599, app))
	loc := rec.Header().Get("Location")
	if rec.Code != http.StatusSeeOther || !strings.HasPrefix(loc, p.stripe.URL+"/pay/") {
		p.t.Fatalf("checkout: %d %q %s", rec.Code, loc, plainText(rec.Body.String()))
	}
	sess := strings.TrimPrefix(loc, p.stripe.URL+"/pay/")
	o, err := p.store.DomainOrderBySession(sess)
	if err != nil {
		p.t.Fatal(err)
	}
	return o, sess
}

// payFor buys pointName pointing at app and pays for it.
func (p *pointEnv) payFor(app string) {
	p.t.Helper()
	_, sess := p.startBuyFor(app)
	if rec := p.pay(sess); rec.Code != http.StatusOK {
		p.t.Fatalf("webhook: %d %s", rec.Code, rec.Body.String())
	}
}

func (p *pointEnv) boughtNow() boughtDomain {
	p.t.Helper()
	_, team := p.adminTeam()
	d, err := p.store.BoughtDomain(team, pointName)
	if err != nil {
		p.t.Fatal(err)
	}
	return d
}

func (p *pointEnv) app(id string) gateway.App {
	p.t.Helper()
	p.gw.mu.Lock()
	defer p.gw.mu.Unlock()
	for _, a := range p.gw.apps {
		if a.ID == id {
			return a
		}
	}
	p.t.Fatalf("no app %s", id)
	return gateway.App{}
}

func (p *pointEnv) upgrades(app string) int {
	p.gw.mu.Lock()
	defer p.gw.mu.Unlock()
	n := 0
	for _, q := range p.gw.queued {
		if q.Action == "upgrade" && q.App == app {
			n++
		}
	}
	return n
}

// routing is the zone's routing records (A, AAAA, CNAME, ANAME).
func routingRecords(reg *registrartest.Server, zone string) [][3]string {
	var out [][3]string
	for _, r := range reg.Records(zone) {
		switch strings.ToUpper(r[1]) {
		case "A", "AAAA", "CNAME", "ANAME":
			out = append(out, r)
		}
	}
	return out
}

// recordWrites are the record changes the fake registrar received.
func recordWrites(reg *registrartest.Server) []registrartest.Request {
	var out []registrartest.Request
	for _, r := range reg.Requests() {
		if strings.Contains(r.URI, "/records") && r.Method != http.MethodGet {
			out = append(out, r)
		}
	}
	return out
}

func (p *pointEnv) problemOpen(key string) bool {
	p.t.Helper()
	ps, err := p.store.OpenProblems()
	if err != nil {
		p.t.Fatal(err)
	}
	return slices.ContainsFunc(ps, func(c consoleProblem) bool { return c.Key == key && c.Kind == problemDomainPointStuck })
}

func TestBoughtDomainPointedAtApp(t *testing.T) {
	p := newPointEnv(t)
	// Name.com parks a new domain with records of its own.
	p.reg.AddRecord(pointName, "", "A", "203.0.113.10")
	p.reg.AddRecord(pointName, "", "TXT", "parked")
	p.payFor(p.appValue(shopSiteApp))

	got := routingRecords(p.reg, pointName)
	if len(got) != 1 || got[0] != [3]string{"", "ANAME", siteTarget} {
		t.Fatalf("routing records %v, want one ANAME at the apex answered by %s", got, siteTarget)
	}
	_, team := p.adminTeam()
	if ok, err := p.store.DomainVerified(team, pointName); err != nil || !ok {
		t.Errorf("verified %v, %v", ok, err)
	}
	var kind string
	if err := p.store.db.QueryRow(`SELECT kind FROM verified_domains WHERE team_id = ? AND host = ?`, team, pointName).Scan(&kind); err != nil || kind != "host" {
		t.Errorf("verified kind %q, %v", kind, err)
	}
	if a := p.app(shopSiteApp); !slices.Equal(a.ExtraHosts, []string{pointName}) {
		t.Errorf("site's extra hosts %v", a.ExtraHosts)
	}
	if n := p.upgrades(shopSiteApp); n != 1 {
		t.Errorf("%d upgrades queued, want 1", n)
	}
	d := p.boughtNow()
	if d.PointedAt == nil || d.PointError != "" {
		t.Errorf("bought %+v", d)
	}
	// Running once the certificate answers.
	p.issue(pointName)
	body := plainText(p.admin().do("GET", "/domains", nil).Body.String())
	if !strings.Contains(body, pointName) || !strings.Contains(body, "Running") {
		t.Errorf("/domains: %s", body)
	}
	page := p.admin().do("GET", "/domains/"+pointName, nil)
	pb := plainText(page.Body.String())
	if page.Code != http.StatusOK || !strings.Contains(pb, "Running") || !strings.Contains(pb, "Points atsite") || !strings.Contains(pb, "WorkspaceShop box") ||
		!strings.Contains(pb, d.ExpiresAt.Format("2 Jan 2006")) {
		t.Errorf("domain page: %d %s", page.Code, pb)
	}
	// Pointing again changes nothing.
	writes := len(recordWrites(p.reg))
	if err := p.srv.pointBought(context.Background(), p.boughtNow()); err != nil {
		t.Fatal(err)
	}
	if n := len(recordWrites(p.reg)); n != writes {
		t.Errorf("pointing again wrote %d more records", n-writes)
	}
}

func TestRegistrarNeverWritesWorkspaceZoneOrCAA(t *testing.T) {
	p := newPointEnv(t)
	p.payFor(p.appValue(shopSiteApp))
	ws := p.srv.workspaceDomain()
	if ws == "" {
		t.Fatal("no workspace domain")
	}
	under := func(zone, d string) bool { return zone == d || strings.HasSuffix(zone, "."+d) }
	check := func(reqs []registrartest.Request) {
		t.Helper()
		for _, r := range reqs {
			rest, ok := strings.CutPrefix(r.URI, "/core/v1/domains/")
			if !ok {
				continue
			}
			zone, _, _ := strings.Cut(rest, "/")
			zone, _, _ = strings.Cut(zone, ":")
			zone, _, _ = strings.Cut(zone, "?")
			if under(zone, ws) || under(zone, wsDomain) {
				t.Errorf("a request on the zone %q: %s %s", zone, r.Method, r.URI)
			}
			if typ, _ := r.Body["type"].(string); strings.EqualFold(typ, "CAA") {
				t.Errorf("a CAA record was written: %v", r.Body)
			}
			if host, has := r.Body["host"]; has && host != "" {
				t.Errorf("a record on host %q was written", host)
			}
		}
	}
	check(p.reg.Requests())

	// A bought row under the workspace domain (it can only be seeded):
	// pointing it writes nothing at all.
	_, team := p.adminTeam()
	name := "shop." + ws
	p.bought(team, name)
	if err := p.store.SetBoughtTarget(team, name, p.installID, shopSiteApp, 0); err != nil {
		t.Fatal(err)
	}
	before := len(p.reg.Requests())
	d, err := p.store.BoughtDomain(team, name)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.srv.pointBought(context.Background(), d); err == nil || errors.Is(err, errPointLater) {
		t.Fatalf("pointing a workspace name: %v", err)
	}
	if after := p.reg.Requests(); len(after) != before {
		t.Fatalf("pointing a workspace name sent %d requests: %+v", len(after)-before, after[before:])
	}
	if slices.Contains(p.app(shopSiteApp).ExtraHosts, name) {
		t.Error("the workspace name was added to the app")
	}
	if err := p.srv.writeBoughtRecords(context.Background(), ws, siteTarget); err == nil {
		t.Error("the workspace domain's records were written")
	}
	check(p.reg.Requests())
}

func TestBoughtRecordsSeam(t *testing.T) {
	got := boughtRecords("example.com", "shop.ws.example.org")
	if len(got) != 1 || got[0] != (registrar.Record{Host: "", Type: "ANAME", Answer: "shop.ws.example.org"}) {
		t.Fatalf("boughtRecords = %+v", got)
	}
}

func TestPointWaitsOnDomainLimit(t *testing.T) {
	p := newPointEnv(t)
	now := p.clock.Now()
	for i := 0; i < maxDomainAddsPerDay; i++ {
		if err := p.store.RecordDomainChange(gwInstallID, "x"+string(rune('a'+i))+".example.net", "add", now); err != nil {
			t.Fatal(err)
		}
	}
	p.payFor(p.appValue(shopSiteApp))
	if d := p.boughtNow(); d.PointedAt != nil || !strings.Contains(d.PointError, "24 hours") {
		t.Fatalf("bought %+v", d)
	}
	if w := recordWrites(p.reg); len(w) != 0 {
		t.Fatalf("records written while the limit holds: %+v", w)
	}
	if slices.Contains(p.app(shopSiteApp).ExtraHosts, pointName) {
		t.Fatal("added to the app while the limit holds")
	}
	body := plainText(p.admin().do("GET", "/domains", nil).Body.String())
	if !strings.Contains(body, "Setting up") || !strings.Contains(body, domainSettingUpLine(pointName)) {
		t.Errorf("/domains: %s", body)
	}
	p.sweep()
	if d := p.boughtNow(); d.PointedAt != nil {
		t.Fatal("pointed while the limit holds")
	}
	// The next day's sweep points it.
	p.clock.Advance(25 * time.Hour)
	p.sweep()
	if d := p.boughtNow(); d.PointedAt == nil {
		t.Fatalf("not pointed the next day: %+v", d)
	}
	if got := routingRecords(p.reg, pointName); len(got) != 1 || got[0][2] != siteTarget {
		t.Fatalf("records %v", got)
	}
}

func TestPointedAppRemovedNeedsInput(t *testing.T) {
	p := newPointEnv(t)
	_, sess := p.startBuyFor(p.appValue(shopSiteApp))
	p.gw.mu.Lock()
	p.gw.apps = slices.DeleteFunc(p.gw.apps, func(a gateway.App) bool { return a.ID == shopSiteApp })
	p.gw.mu.Unlock()
	if rec := p.pay(sess); rec.Code != http.StatusOK {
		t.Fatalf("webhook: %d", rec.Code)
	}
	d := p.boughtNow()
	if d.StackID != "" || d.AppID != "" {
		t.Fatalf("bought %+v, want no app", d)
	}
	if w := recordWrites(p.reg); len(w) != 0 {
		t.Fatalf("records written for a gone app: %+v", w)
	}
	body := plainText(p.admin().do("GET", "/domains", nil).Body.String())
	if !strings.Contains(body, "Needs your input") || !strings.Contains(body, pointName+" isn't pointing at an app") {
		t.Errorf("/domains: %s", body)
	}
	page := plainText(p.admin().do("GET", "/domains/"+pointName, nil).Body.String())
	if !strings.Contains(page, "Needs your input") || !strings.Contains(page, "No app") {
		t.Errorf("domain page: %s", page)
	}
}

func TestPointStuckProblemAfterAnHour(t *testing.T) {
	p := newPointEnv(t)
	_, sess := p.startBuyFor(p.appValue(shopSiteApp))
	p.gw.mu.Lock()
	p.gw.down = http.StatusServiceUnavailable
	p.gw.mu.Unlock()
	if rec := p.pay(sess); rec.Code != http.StatusOK {
		t.Fatalf("webhook: %d", rec.Code)
	}
	key := domainPointKey(pointName)
	p.clock.Advance(30 * time.Minute)
	p.sweep()
	if p.problemOpen(key) {
		t.Fatal("stuck after 30 minutes")
	}
	p.clock.Advance(31 * time.Minute)
	p.sweep()
	if !p.problemOpen(key) {
		t.Fatal("no problem after 61 minutes")
	}
	if d := p.boughtNow(); d.PointedAt != nil {
		t.Fatal("pointed while the workspace is down")
	}
	p.gw.mu.Lock()
	p.gw.down = 0
	p.gw.mu.Unlock()
	p.sweep()
	if d := p.boughtNow(); d.PointedAt == nil {
		t.Fatalf("not pointed once the workspace answers: %+v", d)
	}
	if p.problemOpen(key) {
		t.Fatal("the problem outlived the pointing")
	}
}

func TestMoveDomainToAnotherApp(t *testing.T) {
	p := newPointEnv(t)
	p.payFor(p.appValue(shopSiteApp))
	b := p.admin()
	path := "/domains/" + pointName
	move := func(app string) (int, string) {
		t.Helper()
		rec := b.do("POST", path+"/app", url.Values{"csrf": {b.csrf(path)}, "app": {app}})
		return rec.Code, plainText(rec.Body.String())
	}
	removes := func() int { return p.count("domain_changes", "action = 'remove' AND host = ?", pointName) }

	code, body := move(p.appValue(blogApp))
	if code != http.StatusOK || !strings.Contains(body, pointName+" points at blog (Shop box)") {
		t.Fatalf("move: %d %s", code, body)
	}
	if removes() != 1 || slices.Contains(p.app(shopSiteApp).ExtraHosts, pointName) {
		t.Fatalf("site keeps it: %d removes, %v", removes(), p.app(shopSiteApp).ExtraHosts)
	}
	if !slices.Equal(p.app(blogApp).ExtraHosts, []string{pointName}) {
		t.Fatalf("blog's extra hosts %v", p.app(blogApp).ExtraHosts)
	}
	if got := routingRecords(p.reg, pointName); len(got) != 1 || got[0] != [3]string{"", "ANAME", blogTarget} {
		t.Fatalf("records %v", got)
	}
	if d := p.boughtNow(); d.AppID != blogApp || d.PointedAt == nil {
		t.Fatalf("bought %+v", d)
	}
	// The same app again does nothing.
	sets := len(p.gw.hostSets)
	if code, body = move(p.appValue(blogApp)); code != http.StatusOK || !strings.Contains(body, "Nothing was changed.") || len(p.gw.hostSets) != sets {
		t.Fatalf("same app: %d %s", code, body)
	}
	// Not one of the team's apps: nothing changes.
	if code, _ = move("0123456789abcdef0123456789abcdef/" + blogApp); code != http.StatusBadRequest || p.boughtNow().AppID != blogApp {
		t.Fatalf("foreign app: %d", code)
	}

	// No app, a day later (each name may change 3 times a day): off blog,
	// with the records left as they are (D12).
	if _, err := p.store.db.Exec(`UPDATE domain_changes SET at = ?`, ts(p.clock.Now().Add(-25*time.Hour))); err != nil {
		t.Fatal(err)
	}
	if code, body = move(""); code != http.StatusOK || !strings.Contains(body, "isn't pointing at an app") {
		t.Fatalf("no app: %d %s", code, body)
	}
	if removes() != 2 || slices.Contains(p.app(blogApp).ExtraHosts, pointName) {
		t.Fatalf("blog keeps it: %d removes, %v", removes(), p.app(blogApp).ExtraHosts)
	}
	if got := routingRecords(p.reg, pointName); len(got) != 1 || got[0][2] != blogTarget {
		t.Fatalf("records after No app %v", got)
	}
	if d := p.boughtNow(); d.StackID != "" || d.AppID != "" {
		t.Fatalf("bought %+v", d)
	}
}

func TestMoveFromGoneAppOrQuietWorkspace(t *testing.T) {
	p := newPointEnv(t)
	p.payFor(p.appValue(shopSiteApp))
	b := p.admin()
	path := "/domains/" + pointName
	tok := b.csrf(path)
	// The old app is no longer on the workspace.
	p.gw.mu.Lock()
	for i := range p.gw.apps {
		if p.gw.apps[i].ID == shopSiteApp {
			p.gw.apps[i].ID = shopSiteApp + "-renamed"
		}
	}
	p.gw.mu.Unlock()
	// With the app gone from the list, nothing holds the name: the move
	// goes ahead.
	rec := b.do("POST", path+"/app", url.Values{"csrf": {tok}, "app": {p.appValue(blogApp)}})
	if rec.Code != http.StatusOK || p.boughtNow().AppID != blogApp {
		t.Fatalf("move from a gone app: %d %s", rec.Code, plainText(rec.Body.String()))
	}
	// The workspace not answering: nothing changes.
	p.gw.mu.Lock()
	p.gw.down = http.StatusServiceUnavailable
	p.gw.mu.Unlock()
	rec = b.do("POST", path+"/app", url.Values{"csrf": {tok}, "app": {""}})
	if rec.Code == http.StatusOK || p.boughtNow().AppID != blogApp {
		t.Fatalf("move while the workspace is down: %d, app %q", rec.Code, p.boughtNow().AppID)
	}
}

func TestDomainWords(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	name := "example.com"
	setting := domainSettingUpLine(name)
	for i, c := range []struct {
		o            *domainOrder
		d            *boughtDomain
		issued       bool
		status, line string
	}{
		{o: &domainOrder{Domain: name, State: domainPaid}, status: "Setting up", line: setting},
		{o: &domainOrder{Domain: name, State: domainRegistering}, status: "Setting up", line: setting},
		{d: &boughtDomain{Name: name, StackID: "s", AppID: "a"}, issued: true, status: "Setting up", line: setting},
		{d: &boughtDomain{Name: name, StackID: "s", AppID: "a", PointedAt: &now}, status: "Setting up", line: setting},
		{d: &boughtDomain{Name: name, StackID: "s", AppID: "a", PointedAt: &now}, issued: true, status: "Running"},
		{d: &boughtDomain{Name: name}, status: "Needs your input", line: "example.com isn't pointing at an app. Choose one."},
		{o: &domainOrder{Domain: name, State: domainRefunding}},
		{o: &domainOrder{Domain: name, State: domainRefunded}},
		{o: &domainOrder{Domain: name, State: domainPendingPayment}},
	} {
		status, line := domainWords(c.o, c.d, c.issued)
		if status != c.status || line != c.line {
			t.Errorf("row %d: %q %q, want %q %q", i, status, line, c.status, c.line)
		}
		checkCustomerWords(t, status+" "+line)
	}
	if setting != "We're registering example.com and pointing it at your app. This usually takes a few minutes." {
		t.Errorf("setting up line %q", setting)
	}

	// /domains: a pointed domain, an open order and a refund.
	p := newPointEnv(t)
	p.payFor(p.appValue(shopSiteApp))
	_, team := p.adminTeam()
	p.order(team, "example.net", domainPaid)
	ref := p.order(team, "example.info", domainPaid)
	if err := p.store.StartDomainRefund(ref.ID, "invalid", p.clock.Now()); err != nil {
		t.Fatal(err)
	}
	rec := p.admin().do("GET", "/domains", nil)
	body := plainText(rec.Body.String())
	for _, want := range []string{pointName, "example.net", "Setting up", domainRefundedNotice("example.info")} {
		if !strings.Contains(body, want) {
			t.Errorf("/domains lacks %q: %s", want, body)
		}
	}
	if domainRefundedNotice("example.info") != "We couldn't register example.info, so we refunded your payment in full. Refunds take 5 to 10 days to show on your card." {
		t.Error("refund notice words")
	}
	checkCustomerWords(t, body)
	checkCustomerWords(t, plainText(p.admin().do("GET", "/domains/"+pointName, nil).Body.String()))
}

// checkCustomerWords fails on words a customer never sees.
func checkCustomerWords(t *testing.T, text string) {
	t.Helper()
	low := strings.ToLower(text)
	for _, bad := range []string{"failed", "down", "sleeping", "droplet", "bundle"} {
		if strings.Contains(low, bad) {
			t.Errorf("customer text says %q: %s", bad, text)
		}
	}
	if ipv4Re.MatchString(text) {
		t.Errorf("customer text shows an IP: %s", text)
	}
}

func TestDomainPageOtherTeam404(t *testing.T) {
	p := newPointEnv(t)
	p.payFor(p.appValue(shopSiteApp))
	before := p.boughtNow()
	other, _ := p.otherAdmin()
	path := "/domains/" + pointName
	tok := other.csrf("/domains")
	for i, code := range []int{
		other.do("GET", path, nil).Code,
		other.do("POST", path+"/app", url.Values{"csrf": {tok}, "app": {""}}).Code,
		other.do("POST", path+"/app", url.Values{"csrf": {tok}, "app": {p.appValue(blogApp)}}).Code,
	} {
		if code != http.StatusNotFound {
			t.Errorf("request %d: %d, want 404", i, code)
		}
	}
	if body := other.do("GET", path, nil).Body.String(); !strings.Contains(body, "There is no page at this address") || strings.Contains(body, pointName) {
		t.Errorf("other team's page: %s", plainText(body))
	}
	// A developer of the owning team gets the same 404.
	dev := p.memberAs(RoleDeveloper)
	if rec := dev.do("GET", path, nil); rec.Code != http.StatusNotFound {
		t.Errorf("developer: %d", rec.Code)
	}
	after := p.boughtNow()
	if after.AppID != before.AppID || after.StackID != before.StackID || (after.PointedAt == nil) != (before.PointedAt == nil) {
		t.Errorf("changed: %+v -> %+v", before, after)
	}
	if slices.Contains(p.app(blogApp).ExtraHosts, pointName) {
		t.Error("another team moved the domain")
	}
}

// ownApp records app as the team's own, made through the placed
// workspace's connection, so the console lets the team remove it.
func (p *pointEnv) ownApp(app string) {
	p.t.Helper()
	acct, team := p.adminTeam()
	in, err := p.store.Install(team, p.installID)
	if err != nil {
		p.t.Fatal(err)
	}
	fp, ok := p.srv.keyFingerprint(&in)
	if !ok {
		p.t.Fatal("the install's key does not open")
	}
	if err := p.store.InsertStackApp(stackApp{TeamID: team, StackID: in.InstallID, AppID: app, URL: in.URL, KeySHA256: fp,
		AppName: app, Recipe: "uptime-kuma", CreatedBy: acct, CreatedAt: p.clock.Now()}); err != nil {
		p.t.Fatal(err)
	}
}

// wantNeedsInput fails unless the bought domain points at no app and both
// pages ask the team to choose one.
func (p *pointEnv) wantNeedsInput() {
	p.t.Helper()
	if d := p.boughtNow(); d.StackID != "" || d.AppID != "" || d.PointedAt != nil {
		p.t.Fatalf("bought %+v, want no app", d)
	}
	body := plainText(p.admin().do("GET", "/domains", nil).Body.String())
	if !strings.Contains(body, "Needs your input") || !strings.Contains(body, pointName+" isn't pointing at an app. Choose one.") {
		p.t.Errorf("/domains: %s", body)
	}
	page := plainText(p.admin().do("GET", "/domains/"+pointName, nil).Body.String())
	if !strings.Contains(page, "Needs your input") || !strings.Contains(page, "Points atNo app") {
		p.t.Errorf("domain page: %s", page)
	}
}

func TestRemovingPointedAppNeedsInput(t *testing.T) {
	p := newPointEnv(t)
	// An app the console made, with an app id as the gateway gives one.
	const shop = "0123456789abcdef0123456789abcdef"
	p.gw.mu.Lock()
	p.gw.apps = append(p.gw.apps, gateway.App{ID: shop, Name: "shop", Recipe: "uptime-kuma", State: "running", Placed: true,
		Hosts: []string{"shop." + wsDomain}})
	p.gw.mu.Unlock()
	p.ownApp(shop)
	p.payFor(p.appValue(shop))
	p.issue(pointName)
	if d := p.boughtNow(); d.PointedAt == nil {
		t.Fatalf("not pointed: %+v", d)
	}
	b := p.admin()
	base := "/installs/" + p.installID + "/apps/" + shop
	rec := b.do("POST", base+"/requests", url.Values{"csrf": {b.csrf(base)}, "action": {"remove"}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("remove: %d %s", rec.Code, plainText(rec.Body.String()))
	}
	p.wantNeedsInput()
}

func TestRemovingWorkspaceNeedsInput(t *testing.T) {
	p := newPointEnv(t)
	p.payFor(p.appValue(shopSiteApp))
	b := p.admin()
	rec := b.do("POST", "/installs/"+p.installID+"/remove", url.Values{"csrf": {b.csrf("/installs/" + p.installID + "/remove")}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("remove workspace: %d %s", rec.Code, plainText(rec.Body.String()))
	}
	p.wantNeedsInput()
}

func TestSweepClearsPointedDomainOfGoneWorkspace(t *testing.T) {
	p := newPointEnv(t)
	p.payFor(p.appValue(shopSiteApp))
	_, team := p.adminTeam()
	// The workspace goes some other way than its remove page.
	if err := p.store.DeleteInstall(team, p.installID); err != nil {
		t.Fatal(err)
	}
	if d := p.boughtNow(); d.PointedAt == nil || d.AppID == "" {
		t.Fatalf("cleared before the sweep: %+v", d)
	}
	p.sweep()
	p.wantNeedsInput()
}

func TestMoveShowsNoRegistrarWords(t *testing.T) {
	p := newPointEnv(t)
	p.payFor(p.appValue(shopSiteApp))
	// The registrar refuses the records with its own words.
	p.reg.FailAlways("/records", http.StatusBadRequest, `{"message":"Bad Request","details":"zone xyzzy rejected"}`)
	b := p.admin()
	path := "/domains/" + pointName
	rec := b.do("POST", path+"/app", url.Values{"csrf": {b.csrf(path)}, "app": {p.appValue(blogApp)}})
	body := plainText(rec.Body.String())
	if rec.Code != http.StatusOK || !strings.Contains(body, "Your choice is saved, but "+pointName+" can't point at blog (Shop box) yet. We try again every few minutes.") {
		t.Fatalf("move: %d %s", rec.Code, body)
	}
	for _, bad := range []string{"xyzzy", "Bad Request", "400", "registrar"} {
		if strings.Contains(body, bad) {
			t.Errorf("the page shows %q", bad)
		}
	}
	if !strings.Contains(p.log.String(), "xyzzy") {
		t.Error("the registrar's words were not logged")
	}
}

// appLists counts the apps lists the fake gateway answered or refused.
func (p *pointEnv) appLists() int {
	p.gw.mu.Lock()
	defer p.gw.mu.Unlock()
	n := 0
	for _, path := range p.gw.paths {
		if path == "/api/apps" {
			n++
		}
	}
	return n
}

func TestSweepClearsDomainOfAppRemovedElsewhere(t *testing.T) {
	p := newPointEnv(t)
	p.payFor(p.appValue(shopSiteApp))
	// A second pointed domain on the same workspace, at blog.
	_, team := p.adminTeam()
	p.bought(team, "acme.net")
	if err := p.store.SetBoughtTarget(team, "acme.net", p.installID, blogApp, 0); err != nil {
		t.Fatal(err)
	}
	if err := p.store.MarkBoughtPointed("acme.net", p.installID, blogApp, p.clock.Now()); err != nil {
		t.Fatal(err)
	}
	// site is removed through MCP or the command line: the console is
	// not told.
	p.gw.mu.Lock()
	p.gw.apps = slices.DeleteFunc(p.gw.apps, func(a gateway.App) bool { return a.ID == shopSiteApp })
	p.gw.mu.Unlock()

	// The workspace not answering clears nothing.
	p.gw.mu.Lock()
	p.gw.down = http.StatusServiceUnavailable
	p.gw.mu.Unlock()
	p.sweep()
	if d := p.boughtNow(); d.AppID != shopSiteApp || d.PointedAt == nil {
		t.Fatalf("cleared on a failed apps list: %+v", d)
	}

	p.gw.mu.Lock()
	p.gw.down = 0
	p.gw.mu.Unlock()
	before := p.appLists()
	p.sweep()
	if n := p.appLists() - before; n != 1 {
		t.Errorf("%d apps lists for one workspace in one sweep, want 1", n)
	}
	// One miss clears nothing; a second, too soon, neither.
	if d := p.boughtNow(); d.AppID != shopSiteApp || d.PointedAt == nil {
		t.Fatalf("cleared after one miss: %+v", d)
	}
	p.clock.Advance(time.Minute)
	p.sweep()
	if d := p.boughtNow(); d.AppID != shopSiteApp {
		t.Fatalf("cleared a minute after the first miss: %+v", d)
	}
	// Missing again 5 minutes after the first miss: cleared.
	p.clock.Advance(4 * time.Minute)
	p.sweep()
	p.wantNeedsInput()
	// blog is still there: its domain keeps pointing at it.
	if d, err := p.store.BoughtDomain(team, "acme.net"); err != nil || d.AppID != blogApp || d.PointedAt == nil {
		t.Fatalf("acme.net %+v, %v", d, err)
	}
}

func TestSweepKeepsDomainsOnEmptyAppsList(t *testing.T) {
	p := newPointEnv(t)
	p.payFor(p.appValue(shopSiteApp))
	// A rebuilt server answers with no apps at all, sweep after sweep.
	p.gw.mu.Lock()
	p.gw.apps = nil
	p.gw.mu.Unlock()
	for i := 0; i < 3; i++ {
		p.sweep()
		p.clock.Advance(10 * time.Minute)
	}
	if d := p.boughtNow(); d.AppID != shopSiteApp || d.PointedAt == nil {
		t.Fatalf("cleared on an empty apps list: %+v", d)
	}
}

func TestSweepAppBackStartsOver(t *testing.T) {
	p := newPointEnv(t)
	p.payFor(p.appValue(shopSiteApp))
	site := p.app(shopSiteApp)
	drop := func() {
		p.gw.mu.Lock()
		p.gw.apps = slices.DeleteFunc(p.gw.apps, func(a gateway.App) bool { return a.ID == shopSiteApp })
		p.gw.mu.Unlock()
	}
	drop()
	p.sweep() // first miss
	p.gw.mu.Lock()
	p.gw.apps = append(p.gw.apps, site)
	p.gw.mu.Unlock()
	p.clock.Advance(3 * time.Minute)
	p.sweep() // listed again: starts over
	drop()
	p.clock.Advance(3 * time.Minute)
	p.sweep() // a first miss again, 6 minutes after the old one
	if d := p.boughtNow(); d.AppID != shopSiteApp || d.PointedAt == nil {
		t.Fatalf("cleared though the app came back between misses: %+v", d)
	}
}
