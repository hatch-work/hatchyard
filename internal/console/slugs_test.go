package console

import (
	"html"
	"net/http"
	"net/url"
	"regexp"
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

// slugSequence makes the given addresses in turn, then random ones, for a
// Server's slugGen.
func slugSequence(slugs ...string) func() (string, error) {
	var mu sync.Mutex
	return func() (string, error) {
		mu.Lock()
		defer mu.Unlock()
		if len(slugs) == 0 {
			return randomSlug()
		}
		next := slugs[0]
		slugs = slugs[1:]
		return next, nil
	}
}

var madeSlug = regexp.MustCompile(`^[abcdefghjkmnpqrstuvwxyz][abcdefghjkmnpqrstuvwxyz23456789]{7}$`)

// A made address is 8 characters, a letter first, from the alphabet with
// no 0/o, 1/l or i, valid, never reserved, and different each time.
func TestRandomSlugShape(t *testing.T) {
	seen := map[string]bool{}
	firsts := map[byte]bool{}
	for i := 0; i < 5000; i++ {
		got, err := randomSlug()
		if err != nil {
			t.Fatal(err)
		}
		if !madeSlug.MatchString(got) {
			t.Fatalf("made address %q has the wrong shape", got)
		}
		if c, err := checkSlug(got); err != nil || c != got || reserved[got] {
			t.Fatalf("made address %q does not pass checkSlug: %v", got, err)
		}
		if seen[got] {
			t.Fatalf("made address %q twice", got)
		}
		seen[got] = true
		firsts[got[0]] = true
	}
	// Every letter turns up first, so the choice is not stuck.
	if len(firsts) != len(slugLetters) {
		t.Fatalf("only %d of %d letters came first", len(firsts), len(slugLetters))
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
	want := "Your workspace gets its own private address, like <code>yard.k7mq2xvp.example.com</code>. You can add your own domain later."
	if !strings.Contains(body, want) {
		t.Errorf("order form lacks %q", want)
	}
	if strings.Contains(body, `name="slug"`) || strings.Contains(body, "Workspace address") {
		t.Error("the order form still asks for an address")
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
	rec := b.do("POST", "/servers", url.Values{"csrf": {tok}, "name": {"Plain"},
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

// orderNamed orders a workspace called name for team from b, with any
// extra form values, and returns the status and the order id.
func orderNamed(b *browser, team, name string, extra url.Values) (int, string) {
	v := url.Values{"csrf": {b.csrf("/servers/new")}, "name": {name}, "team": {team}}
	for k, vs := range extra {
		v[k] = vs
	}
	rec := b.do("POST", "/servers", v)
	m := orderLink.FindStringSubmatch(rec.Header().Get("Location"))
	if m == nil {
		return rec.Code, ""
	}
	return rec.Code, m[1]
}

// Two orders with the same name both go through, each at its own made
// address; the name never becomes the address.
func TestOrderSameNameTwiceGetsTwoAddresses(t *testing.T) {
	e := newOrderEnv(t)
	withNames(e)
	b, acct := e.signedInSiteAdmin("ops@example.test", "192.0.2.70")
	team := strconv.FormatInt(teamOf(t, e.testEnv, acct), 10)
	var slugs []string
	for i := 0; i < 2; i++ {
		code, id := orderNamed(b, team, "Acme", nil)
		if code != http.StatusSeeOther || id == "" {
			t.Fatalf("order %d: %d", i, code)
		}
		o := e.order(acct, id)
		if !madeSlug.MatchString(o.Slug) || o.Name != "Acme" {
			t.Fatalf("order %d: name %q, address %q", i, o.Name, o.Slug)
		}
		if body := b.do("GET", "/servers/"+id, nil).Body.String(); !strings.Contains(body, o.Slug+".example.com") {
			t.Fatalf("order page lacks the address %s.example.com", o.Slug)
		}
		slugs = append(slugs, o.Slug)
	}
	if slugs[0] == slugs[1] {
		t.Fatalf("both orders got %q", slugs[0])
	}
	if n := e.do.createdCount(); n != 2 {
		t.Fatalf("%d droplets", n)
	}
	// The list tells them apart by their addresses.
	list := b.do("GET", "/servers", nil).Body.String()
	for _, sl := range slugs {
		if !strings.Contains(list, `<span class="short-id">`+sl+`</span>`) {
			t.Errorf("the servers list does not show %q beside the name", sl)
		}
	}
}

// An address sent with the form is ignored: the order gets a made one.
func TestOrderFormSlugIgnored(t *testing.T) {
	e := newOrderEnv(t)
	withNames(e)
	b, acct := e.signedInSiteAdmin("ops@example.test", "192.0.2.70")
	team := strconv.FormatInt(teamOf(t, e.testEnv, acct), 10)
	for _, sent := range []string{"acme", "admin", "!!"} {
		code, id := orderNamed(b, team, "Fine", url.Values{"slug": {sent}})
		if code != http.StatusSeeOther || id == "" {
			t.Fatalf("slug %q: %d", sent, code)
		}
		if o := e.order(acct, id); o.Slug == sent || !madeSlug.MatchString(o.Slug) {
			t.Fatalf("slug %q: the order got %q", sent, o.Slug)
		}
	}
}

// A made address that is taken or held is made again; after five that
// are not free, nothing is ordered and the form says so plainly.
func TestOrderRetriesTakenAddress(t *testing.T) {
	e := newOrderEnv(t)
	withNames(e)
	b, acct := e.signedInSiteAdmin("ops@example.test", "192.0.2.70")
	team := strconv.FormatInt(teamOf(t, e.testEnv, acct), 10)
	e.srv.slugGen = slugSequence("abcd2345")
	if code, _ := orderNamed(b, team, "First", nil); code != http.StatusSeeOther {
		t.Fatalf("first: %d", code)
	}
	e.srv.slugGen = slugSequence("abcd2345", "abcd2345", "wxyz6789")
	code, id := orderNamed(b, team, "Second", nil)
	if code != http.StatusSeeOther || e.order(acct, id).Slug != "wxyz6789" {
		t.Fatalf("second: %d %q", code, id)
	}
	calls := 0
	e.srv.slugGen = func() (string, error) { calls++; return "abcd2345", nil }
	rec := b.do("POST", "/servers", url.Values{"csrf": {b.csrf("/servers/new")}, "name": {"Third"}, "team": {team}})
	body := strings.ReplaceAll(rec.Body.String(), "&#39;", "'")
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(body, "We couldn't make a free address for this workspace, so nothing was ordered. Please try again.") {
		t.Fatalf("third: %d %s", rec.Code, body)
	}
	if calls != slugTries {
		t.Fatalf("%d addresses tried, want %d", calls, slugTries)
	}
	if n := e.do.createdCount(); n != 2 {
		t.Fatalf("%d droplets", n)
	}
}
