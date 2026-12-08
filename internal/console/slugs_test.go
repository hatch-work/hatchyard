package console

import (
	"html"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestCheckSlug(t *testing.T) {
	long32 := "a" + strings.Repeat("b", 31)
	cases := []struct {
		in   string
		want string
		err  error
	}{
		{"acme", "acme", nil},
		{"a-1", "a-1", nil},
		{long32, long32, nil},
		{" Acme ", "acme", nil},
		{"ab", "", errSlugFormat},
		{"1abc", "", errSlugFormat},
		{"abc-", "", errSlugFormat},
		{"ABC_d", "", errSlugFormat},
		{long32 + "b", "", errSlugFormat},
		{"", "", errSlugFormat},
	}
	for _, r := range strings.Fields(reservedSlugs) {
		cases = append(cases, struct {
			in   string
			want string
			err  error
		}{r, "", errSlugReserved})
	}
	for _, c := range cases {
		got, err := checkSlug(c.in)
		if err != c.err || got != c.want {
			t.Errorf("checkSlug(%q) = %q, %v; want %q, %v", c.in, got, err, c.want, c.err)
		}
	}
	for err, text := range map[error]string{
		errSlugFormat:   "Use 3 to 32 lowercase letters, digits and dashes. Start with a letter and don't end with a dash.",
		errSlugReserved: "That name is reserved. Pick another.",
		errSlugTaken:    "That name is taken. Pick another.",
		errSlugHeld:     "That name was used recently and can't be reused for 30 days. Pick another.",
	} {
		if err.Error() != text {
			t.Errorf("error text %q, want %q", err.Error(), text)
		}
	}
}

func TestSlugFromName(t *testing.T) {
	for in, want := range map[string]string{
		"Acme Corp!": "acme-corp",
		"42 Labs":    "ws-42-labs",
		"!!":         "",
		"Admin":      "admin-ws",
		"ab":         "",
	} {
		if got := slugFromName(in); got != want {
			t.Errorf("slugFromName(%q) = %q, want %q", in, got, want)
		}
	}
	got := slugFromName(strings.Repeat("word ", 12))
	if len(got) < 3 || len(got) > 32 || strings.HasSuffix(got, "-") {
		t.Errorf("long name gave %q", got)
	}
	if _, err := checkSlug(got); err != nil {
		t.Errorf("long name suggestion %q is not valid: %v", got, err)
	}
}

func slugOrder(id, slug string, team, acct int64, at time.Time) Order {
	return Order{ID: id, TeamID: team, AccountID: acct, Name: "N", State: orderCreating, TokenHash: hashToken(id), Slug: slug,
		TokenExpiresAt: at.Add(orderTokenTTL), Region: "nyc3", Size: "s-2vcpu-8gb", Image: "ubuntu-24-04-x64", CreatedAt: at}
}

func TestOrderSlugTakenConcurrently(t *testing.T) {
	e := newOrderEnv(t)
	_, acct := e.signedInSiteAdmin("ops@example.test", "192.0.2.70")
	team := teamOf(t, e.testEnv, acct)
	now := e.clock.Now()
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = e.store.CreateOrder(slugOrder(strings.Repeat(strconv.Itoa(i+1), 32), "acme", team, acct, now), orderLimits{99, 99, 99, 99})
		}()
	}
	wg.Wait()
	ok, taken := 0, 0
	for _, err := range errs {
		switch err {
		case nil:
			ok++
		case errSlugTaken:
			taken++
		default:
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if ok != 1 || taken != 1 {
		t.Fatalf("ok %d taken %d", ok, taken)
	}
}

func TestSlugHeldFor30Days(t *testing.T) {
	e := newOrderEnv(t)
	_, acct := e.signedInSiteAdmin("ops@example.test", "192.0.2.70")
	team := teamOf(t, e.testEnv, acct)
	lim := orderLimits{99, 99, 99, 99}
	t0 := e.clock.Now()
	first := strings.Repeat("1", 32)
	if err := e.store.CreateOrder(slugOrder(first, "acme", team, acct, t0), lim); err != nil {
		t.Fatal(err)
	}
	// It was named: a record was made for it.
	if err := e.store.AddDNSRecord(first, DNSRecord{ID: 1, Type: "A", Name: "acme", Domain: "example.com"}, t0); err != nil {
		t.Fatal(err)
	}
	if err := e.store.ReleaseSlug(first, t0); err != nil {
		t.Fatal(err)
	}
	day := 24 * time.Hour
	if err := e.store.CreateOrder(slugOrder(strings.Repeat("2", 32), "acme", team, acct, t0.Add(29*day)), lim); err != errSlugHeld {
		t.Fatalf("at 29 days: %v", err)
	}
	if err := e.store.CreateOrder(slugOrder(strings.Repeat("3", 32), "acme", team, acct, t0.Add(30*day+time.Second)), lim); err != nil {
		t.Fatalf("after 30 days: %v", err)
	}
	// It is taken again by the new order.
	if err := e.store.CreateOrder(slugOrder(strings.Repeat("4", 32), "acme", team, acct, t0.Add(31*day)), lim); err != errSlugTaken {
		t.Fatalf("reused: %v", err)
	}
}

func withNames(e *orderEnv) {
	e.srv.useNames(&WorkspaceNames{DNS: &stubDNS{}, Domain: "example.com"})
}

func TestOrderFormShowsAddress(t *testing.T) {
	e := newOrderEnv(t)
	withNames(e)
	b, _ := e.signedInSiteAdmin("ops@example.test", "192.0.2.70")
	body := b.do("GET", "/servers/new", nil).Body.String()
	for _, want := range []string{`name="slug"`, ".example.com", "Workspace address", "Leave it empty to use one made from the name."} {
		if !strings.Contains(body, want) {
			t.Errorf("order form lacks %q", want)
		}
	}
}

// Every ordered server gets its own address: with ordering set up but
// workspace names not, nothing can be ordered, and the pages say so.
func TestOrderRefusedWithoutNames(t *testing.T) {
	e := newOrderEnv(t)
	e.namesUnset()
	b, acct := e.signedInSiteAdmin("ops@example.test", "192.0.2.70")
	tok := b.csrf("/servers")
	form := b.do("GET", "/servers/new", nil).Body.String()
	if strings.Contains(form, `name="slug"`) || strings.Contains(form, `action="/servers"`) || !strings.Contains(form, html.EscapeString(namesUnsetOrdering)) {
		t.Fatalf("the order form is not shown as unavailable:\n%s", form)
	}
	if list := b.do("GET", "/servers", nil).Body.String(); strings.Contains(list, `href="/servers/new"`) {
		t.Fatal("the servers page still offers ordering")
	}
	rec := b.do("POST", "/servers", url.Values{"csrf": {tok}, "name": {"Plain"}, "slug": {"acme"},
		"team": {strconv.FormatInt(teamOf(t, e.testEnv, acct), 10)}})
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), html.EscapeString(namesUnsetOrdering)) {
		t.Fatalf("order without names: %d %s", rec.Code, rec.Body.String())
	}
	if n := e.do.createdCount(); n != 0 {
		t.Fatalf("%d servers created", n)
	}
	list, err := e.store.ListOrders(acct)
	if err != nil || len(list) != 0 {
		t.Fatalf("orders: %v %v", list, err)
	}
}

func TestOrderCreateWithNamesStoresAndShowsSlug(t *testing.T) {
	e := newOrderEnv(t)
	withNames(e)
	b, acct := e.signedInSiteAdmin("ops@example.test", "192.0.2.70")
	team := strconv.FormatInt(teamOf(t, e.testEnv, acct), 10)
	order := func(name, slug string) (int, string) {
		rec := b.do("POST", "/servers", url.Values{"csrf": {b.csrf("/servers/new")}, "name": {name}, "slug": {slug}, "team": {team}})
		return rec.Code, rec.Header().Get("Location")
	}
	code, loc := order("Acme Corp!", "")
	m := orderLink.FindStringSubmatch(loc)
	if code != http.StatusSeeOther || m == nil {
		t.Fatalf("order: %d %q", code, loc)
	}
	if o := e.order(acct, m[1]); o.Slug != "acme-corp" {
		t.Fatalf("slug %q", o.Slug)
	}
	if body := b.do("GET", loc, nil).Body.String(); !strings.Contains(body, "acme-corp.example.com") {
		t.Fatalf("order page lacks the address: %s", body)
	}
	rec := b.do("POST", "/servers", url.Values{"csrf": {b.csrf("/servers/new")}, "name": {"Other"}, "slug": {"acme-corp"}, "team": {team}})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "That name is taken. Pick another.") {
		t.Fatalf("taken: %d %s", rec.Code, rec.Body.String())
	}
	if rec = b.do("POST", "/servers", url.Values{"csrf": {b.csrf("/servers/new")}, "name": {"!!"}, "team": {team}}); rec.Code != http.StatusBadRequest ||
		!strings.Contains(rec.Body.String(), "Use 3 to 32 lowercase letters") {
		t.Fatalf("no suggestion: %d %s", rec.Code, rec.Body.String())
	}
	if n := e.do.createdCount(); n != 1 {
		t.Fatalf("%d droplets", n)
	}
}

func TestOrderCreateBadSlugCreatesNoDroplet(t *testing.T) {
	e := newOrderEnv(t)
	withNames(e)
	b, acct := e.signedInSiteAdmin("ops@example.test", "192.0.2.70")
	custTeam := teamOf(t, e.testEnv, e.addAccount("customer@example.test", "a long test password", false))
	own := teamOf(t, e.testEnv, acct)
	rec := b.do("POST", "/servers", url.Values{"csrf": {b.csrf("/servers/new")}, "name": {"Fine"}, "slug": {"admin"}, "team": {strconv.FormatInt(custTeam, 10)}})
	body := rec.Body.String()
	// The same status the other order-form errors use.
	if rec.Code != http.StatusBadRequest || !strings.Contains(body, errSlugReserved.Error()) {
		t.Fatalf("%d %s", rec.Code, body)
	}
	if n := e.do.createdCount(); n != 0 {
		t.Fatalf("%d droplets created", n)
	}
	if !strings.Contains(body, `value="`+strconv.FormatInt(custTeam, 10)+`" selected`) || strings.Contains(body, `value="`+strconv.FormatInt(own, 10)+`" selected`) {
		t.Fatal("the chosen team is not kept")
	}
	if !strings.Contains(body, `value="admin"`) {
		t.Fatal("the typed address is not kept")
	}
}
