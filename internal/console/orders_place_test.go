package console

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// userDataWithout is the n-th droplet's user data with the order's own id,
// token and slug taken out.
func (f *fakeDO) userDataWithout(t *testing.T, n int, o Order) string {
	t.Helper()
	tok := f.tokenOf(t, n)
	f.mu.Lock()
	ud := f.created[n].UserData
	f.mu.Unlock()
	for _, s := range []string{o.ID, tok, o.Slug} {
		if s == "" || !strings.Contains(ud, s) {
			t.Fatalf("the user data does not hold %q", s)
		}
		ud = strings.ReplaceAll(ud, s, "<x>")
	}
	return ud
}

func (e *testEnv) accountAudits(acct int64, action string) int {
	e.t.Helper()
	var n int
	if err := e.store.db.QueryRow(`SELECT count(*) FROM audit WHERE account_id = ? AND action = ?`, acct, action).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func TestPlaceOrderIsWhatTheFormDoes(t *testing.T) {
	// Two consoles on one fake DigitalOcean. One orders through the form, the
	// other calls placeOrder with the same team, account, email, name and DSN.
	form := newOrderEnv(t)
	direct := newOrderEnv(t)
	direct.srv.provision.DO = form.do

	b, formAcct := form.signedInSiteAdmin("buyer@example.test", "192.0.2.70")
	tok := b.csrf("/servers/new")
	rec := b.do("POST", "/servers", url.Values{"csrf": {tok}, "team": {b.ownTeamOption()}, "name": {"Team server"}, "sentry_dsn": {testDSN}})
	m := orderLink.FindStringSubmatch(rec.Header().Get("Location"))
	if rec.Code != http.StatusSeeOther || m == nil {
		t.Fatalf("form order: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	viaForm := form.order(formAcct, m[1])

	acct := direct.addAccount("buyer@example.test", "a long test password", true)
	team := teamOf(t, direct.testEnv, acct)
	if acct != formAcct || team != viaForm.TeamID {
		t.Fatalf("the two consoles' accounts differ: %d/%d and %d/%d", acct, team, formAcct, viaForm.TeamID)
	}
	placed, err := direct.srv.placeOrder(context.Background(), orderRequest{TeamID: team, AccountID: acct, Email: "buyer@example.test", Name: "Team server", SentryDSN: testDSN})
	if err != nil {
		t.Fatal(err)
	}
	viaCall := direct.order(acct, placed.ID)
	if placed.ID != viaCall.ID || placed.State != viaCall.State {
		t.Fatalf("placeOrder returned %+v, stored %+v", placed, viaCall)
	}

	type shape struct {
		State, Region, Size, Image, Name string
		Team, Account                    int64
		Droplet                          bool
	}
	shapeOf := func(o Order) shape {
		return shape{o.State, o.Region, o.Size, o.Image, o.Name, o.TeamID, o.AccountID, o.DropletID != 0}
	}
	if a, b := shapeOf(viaForm), shapeOf(viaCall); a != b {
		t.Fatalf("form order %+v, placeOrder order %+v", a, b)
	}
	if viaCall.State != orderBooting || viaCall.Slug == "" || viaCall.Slug == viaForm.Slug || viaCall.ID == viaForm.ID {
		t.Fatalf("placeOrder order: %+v", viaCall)
	}
	for _, e := range []*orderEnv{form, direct} {
		if n, _ := e.store.CountLiveOrders(acct); n != 1 {
			t.Fatalf("%d live orders, want 1", n)
		}
		if e.accountAudits(acct, "order_created") != 1 {
			t.Fatal("order_created was not audited once")
		}
	}
	if form.do.createdCount() != 2 {
		t.Fatalf("%d droplets created, want 2", form.do.createdCount())
	}
	if a, b := form.do.userDataWithout(t, 0, viaForm), form.do.userDataWithout(t, 1, viaCall); a != b {
		t.Fatalf("the user data differs:\n%s\n---\n%s", a, b)
	}
}

func TestPlaceOrderFailedCreateIsAFailedOrder(t *testing.T) {
	e := newOrderEnv(t)
	acct := e.addAccount("buyer@example.test", "a long test password", true)
	e.do.createErr = errors.New("region unavailable")
	o, err := e.srv.placeOrder(context.Background(), orderRequest{TeamID: teamOf(t, e.testEnv, acct), AccountID: acct, Email: "buyer@example.test", Name: "Unlucky"})
	if err != nil {
		t.Fatal(err)
	}
	if o.State != orderFailed || !strings.Contains(o.Reason, "DigitalOcean did not create the server") {
		t.Fatalf("order after a failed create: %+v", o)
	}
	if e.accountAudits(acct, "order_create_failed") != 1 {
		t.Fatal("order_create_failed was not audited")
	}
}

func TestPlaceOrderRefusalsAreTheFormsRefusals(t *testing.T) {
	cases := map[string]struct {
		set  func(e *orderEnv, acct int64)
		want func(error) bool
	}{
		"ordering off": {func(e *orderEnv, _ int64) { e.srv.provision = nil }, func(err error) bool { return errors.Is(err, errOrderingOff) }},
		"names unset":  {func(e *orderEnv, _ int64) { e.namesUnset() }, func(err error) bool { return errors.Is(err, errNamesUnset) }},
		"names down":   {func(e *orderEnv, _ int64) { e.namesDown() }, func(err error) bool { return errors.Is(err, errNamesDown) }},
		"account full": {func(e *orderEnv, acct int64) {
			for i := 0; i < maxLiveOrders; i++ {
				if _, err := e.srv.placeOrder(context.Background(), orderRequest{TeamID: teamOf(e.t, e.testEnv, acct), AccountID: acct, Email: "buyer@example.test", Name: "Full"}); err != nil {
					e.t.Fatal(err)
				}
			}
		}, func(err error) bool {
			var limit *errOrderLimit
			return errors.As(err, &limit) && limit.which == limitAccountLive
		}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			e := newOrderEnv(t)
			acct := e.addAccount("buyer@example.test", "a long test password", true)
			c.set(e, acct)
			orders, droplets := e.storedOrders(), e.do.createdCount()
			_, err := e.srv.placeOrder(context.Background(), orderRequest{TeamID: teamOf(t, e.testEnv, acct), AccountID: acct, Email: "buyer@example.test", Name: "Refused"})
			if !c.want(err) {
				t.Fatalf("placeOrder: %v", err)
			}
			if e.storedOrders() != orders || e.do.createdCount() != droplets {
				t.Fatal("a refused order stored something or created a droplet")
			}
		})
	}
}

func (e *orderEnv) storedOrders() int {
	e.t.Helper()
	var n int
	if err := e.store.db.QueryRow(`SELECT count(*) FROM orders`).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}
