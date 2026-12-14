package console

import (
	"bytes"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/registrar"
)

// domainStoreEnv is an env with two teams, A and B, each with one admin.
func domainStoreEnv(t *testing.T) (e *testEnv, teamA, acctA, teamB, acctB int64) {
	t.Helper()
	e = newEnv(t, "root@example.test")
	team := func(email string) (int64, int64) {
		acct := e.addAccount(email, "pw-pw-pw-pw", false)
		var id int64
		if err := e.store.db.QueryRow(`SELECT team_id FROM memberships WHERE account_id = ?`, acct).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id, acct
	}
	teamA, acctA = team("a@example.test")
	teamB, acctB = team("b@example.test")
	if teamA == teamB {
		t.Fatal("the two accounts share a team")
	}
	return e, teamA, acctA, teamB, acctB
}

// rawInstall stores a bare install row id of team, enough for a domain's
// target.
func rawInstall(t *testing.T, st *Store, id string, acct, team int64, at time.Time) {
	t.Helper()
	if _, err := st.db.Exec(`INSERT INTO installs (id, account_id, name, url, install_id, sealed_key, created_at, team_id)
		VALUES (?, ?, ?, 'https://yard.example.test', ?, x'00', ?, ?)`, id, acct, id, id, ts(at), team); err != nil {
		t.Fatal(err)
	}
}

func testDomainOrder(id string, team, acct int64, domain string, at time.Time) domainOrder {
	return domainOrder{ID: id, TeamID: team, AccountID: acct, Kind: domainKindBuy, Domain: domain, Years: 1,
		CostCents: 1099, PriceCents: 1500, State: domainPendingPayment, StackID: "inst1", AppID: "web",
		CreatedAt: at, UpdatedAt: at}
}

// registeringOrder creates an order and walks it to registering.
func registeringOrder(t *testing.T, st *Store, o domainOrder, at time.Time) domainOrder {
	t.Helper()
	if err := st.CreateDomainOrder(o); err != nil {
		t.Fatal(err)
	}
	if ok, err := st.MarkDomainPaid(o.ID, "pi_"+o.ID, at); err != nil || !ok {
		t.Fatalf("mark paid: %v %v", ok, err)
	}
	if ok, err := st.ClaimDomainRegister(o.ID, 0, at); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	got, err := st.DomainOrder(o.ID)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func sealedIsNull(t *testing.T, st *Store, id string) bool {
	t.Helper()
	var null bool
	if err := st.db.QueryRow(`SELECT sealed_contact IS NULL FROM domain_orders WHERE id = ?`, id).Scan(&null); err != nil {
		t.Fatal(err)
	}
	return null
}

func TestDomainOrderOneOpenPerName(t *testing.T) {
	e, teamA, acctA, teamB, acctB := domainStoreEnv(t)
	st, now := e.store, e.clock.Now()
	if err := st.CreateDomainOrder(testDomainOrder("oa", teamA, acctA, "example.com", now)); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateDomainOrder(testDomainOrder("ob", teamB, acctB, "example.com", now)); !errors.Is(err, ErrDomainBusy) {
		t.Fatalf("second open order: %v, want ErrDomainBusy", err)
	}
	if _, err := st.DomainOrder("ob"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("refused order stored: %v", err)
	}
	if ok, err := st.ExpireDomainOrder("oa", now); err != nil || !ok {
		t.Fatalf("expire: %v %v", ok, err)
	}
	if ok, err := st.ExpireDomainOrder("oa", now); err != nil || ok {
		t.Fatalf("second expire: %v %v", ok, err)
	}
	if err := st.CreateDomainOrder(testDomainOrder("ob", teamB, acctB, "example.com", now)); err != nil {
		t.Fatalf("order after expiry: %v", err)
	}
	got, err := st.DomainOrder("ob")
	if err != nil || got.TeamID != teamB || got.State != domainPendingPayment || got.Domain != "example.com" ||
		got.PriceCents != 1500 || got.CostCents != 1099 || got.StackID != "inst1" || got.AppID != "web" || !got.CreatedAt.Equal(now) {
		t.Fatalf("order %+v %v", got, err)
	}
}

func TestBoughtNameNeverOrderedAgain(t *testing.T) {
	e, teamA, acctA, teamB, acctB := domainStoreEnv(t)
	st, now := e.store, e.clock.Now()
	o := registeringOrder(t, st, testDomainOrder("oa", teamA, acctA, "example.org", now), now)
	if err := st.RecordBoughtDomain(o, now.AddDate(1, 0, 0), now); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateDomainOrder(testDomainOrder("ob", teamB, acctB, "example.org", now)); !errors.Is(err, ErrDomainBusy) {
		t.Fatalf("order for a bought name: %v, want ErrDomainBusy", err)
	}
	if err := st.CreateDomainOrder(testDomainOrder("oa2", teamA, acctA, "example.org", now)); !errors.Is(err, ErrDomainBusy) {
		t.Fatalf("owner's second buy: %v, want ErrDomainBusy", err)
	}
	if ok, err := st.BoughtDomainExists("example.org"); err != nil || !ok {
		t.Fatalf("exists: %v %v", ok, err)
	}
}

func TestClaimDomainRegisterOneWinner(t *testing.T) {
	e, teamA, acctA, _, _ := domainStoreEnv(t)
	st, now := e.store, e.clock.Now()
	if err := st.CreateDomainOrder(testDomainOrder("oa", teamA, acctA, "example.com", now)); err != nil {
		t.Fatal(err)
	}
	if ok, err := st.ClaimDomainRegister("oa", 0, now); err != nil || ok {
		t.Fatalf("claim while pending: %v %v", ok, err)
	}
	if ok, err := st.MarkDomainPaid("oa", "pi_1", now); err != nil || !ok {
		t.Fatalf("mark paid: %v %v", ok, err)
	}
	if ok, err := st.MarkDomainPaid("oa", "pi_1", now); err != nil || ok {
		t.Fatalf("second mark paid: %v %v", ok, err)
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	wins := 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, err := st.ClaimDomainRegister("oa", 0, now)
			if err != nil {
				t.Error(err)
			}
			if ok {
				mu.Lock()
				wins++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if wins != 1 {
		t.Fatalf("%d winners, want 1", wins)
	}
	got, err := st.DomainOrder("oa")
	if err != nil || got.State != domainRegistering || got.Attempts != 1 || got.PaymentIntentID != "pi_1" ||
		got.PaidAt == nil || !got.PaidAt.Equal(now) {
		t.Fatalf("order %+v %v", got, err)
	}
	if byPI, err := st.DomainOrderByPaymentIntent("pi_1"); err != nil || byPI.ID != "oa" {
		t.Fatalf("by payment intent %+v %v", byPI, err)
	}
	// A retry goes back to paid with the error and the next try, and the
	// next claim needs the new attempt count.
	next := now.Add(5 * time.Minute)
	if err := st.RetryDomainLater("oa", next, "registrar timed out", now); err != nil {
		t.Fatal(err)
	}
	if ok, err := st.ClaimDomainRegister("oa", 0, now); err != nil || ok {
		t.Fatalf("stale claim: %v %v", ok, err)
	}
	got, _ = st.DomainOrder("oa")
	if got.State != domainPaid || got.LastError != "registrar timed out" || got.NextTryAt == nil || !got.NextTryAt.Equal(next) {
		t.Fatalf("after retry %+v", got)
	}
	if paid, err := st.DomainOrdersIn(domainPaid, 10); err != nil || len(paid) != 1 || paid[0].ID != "oa" {
		t.Fatalf("paid orders %+v %v", paid, err)
	}
	if ok, err := st.ClaimDomainRegister("oa", 1, now); err != nil || !ok {
		t.Fatalf("claim with attempts 1: %v %v", ok, err)
	}
}

func TestRecordBoughtDomainRefusesSecondRow(t *testing.T) {
	e, teamA, acctA, teamB, acctB := domainStoreEnv(t)
	st, now := e.store, e.clock.Now()
	expires := now.AddDate(1, 0, 0)
	a := registeringOrder(t, st, testDomainOrder("oa", teamA, acctA, "example.com", now), now)
	if err := st.RecordBoughtDomain(a, expires, now); err != nil {
		t.Fatal(err)
	}
	// B's order got in before A's row existed (it is put straight into the
	// table, as the open index would refuse it now).
	later := now.Add(time.Hour)
	if _, err := st.db.Exec(`INSERT INTO domain_orders (id, team_id, account_id, kind, domain, years, cost_cents, price_cents,
		state, attempts, created_at, updated_at) VALUES ('ob', ?, ?, 'buy', 'example.com', 1, 1099, 1500, 'registering', 1, ?, ?)`,
		teamB, acctB, ts(now), ts(now)); err != nil {
		t.Fatal(err)
	}
	b, err := st.DomainOrder("ob")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.RecordBoughtDomain(b, later.AddDate(1, 0, 0), later); !errors.Is(err, ErrDomainBusy) {
		t.Fatalf("second row: %v, want ErrDomainBusy", err)
	}
	if got, _ := st.DomainOrder("ob"); got.State != domainRegistering {
		t.Fatalf("B's order is %s, want registering", got.State)
	}
	d, err := st.BoughtDomain(teamA, "example.com")
	if err != nil || d.TeamID != teamA || d.OrderID != "oa" || !d.ExpiresAt.Equal(expires) || !d.CreatedAt.Equal(now) ||
		d.StackID != "inst1" || d.AppID != "web" || d.PointedAt != nil || !d.AutoRenew || d.MailIdentity != "" {
		t.Fatalf("A's row %+v %v", d, err)
	}
	if got, _ := st.DomainOrder("oa"); got.State != domainRegistered {
		t.Fatalf("A's order is %s, want registered", got.State)
	}
	// Recording an order that is not registering changes nothing.
	if err := st.RecordBoughtDomain(a, expires, now); err == nil {
		t.Fatal("recorded a registered order twice")
	}
}

func TestContactSealedAndWiped(t *testing.T) {
	e, teamA, acctA, _, _ := domainStoreEnv(t)
	st, now := e.store, e.clock.Now()
	c := registrar.Contact{FirstName: "Ada", LastName: "Lovelace", Email: "ada@example.com", Phone: "+15555550100",
		Address1: "1 Example Road", City: "Example", State: "EX", PostalCode: "00000", Country: "US"}

	order := func(id, domain string) domainOrder {
		o := testDomainOrder(id, teamA, acctA, domain, now)
		sealed, err := e.srv.sealContact(id, c)
		if err != nil {
			t.Fatal(err)
		}
		o.SealedContact = sealed
		if err := st.CreateDomainOrder(o); err != nil {
			t.Fatal(err)
		}
		return o
	}

	o1 := order("o1", "example.com")
	var raw []byte
	if err := st.db.QueryRow(`SELECT sealed_contact FROM domain_orders WHERE id = 'o1'`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if len(raw) == 0 || bytes.Contains(raw, []byte(c.Email)) {
		t.Fatalf("sealed contact is empty or holds the email: %q", raw)
	}
	got, err := st.DomainOrder("o1")
	if err != nil {
		t.Fatal(err)
	}
	opened, err := e.srv.openContact("o1", got.SealedContact)
	if err != nil || opened != c {
		t.Fatalf("open: %+v %v", opened, err)
	}
	if _, err := e.srv.openContact("o2", got.SealedContact); err == nil {
		t.Fatal("contact opened under another order's id")
	}

	// Registered: wiped.
	if ok, err := st.MarkDomainPaid("o1", "pi_1", now); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if ok, err := st.ClaimDomainRegister("o1", 0, now); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if err := st.RecordBoughtDomain(o1, now.AddDate(1, 0, 0), now); err != nil {
		t.Fatal(err)
	}
	if !sealedIsNull(t, st, "o1") {
		t.Error("contact kept after registering")
	}

	// Refunded: wiped, with the reason.
	order("o2", "example.org")
	if ok, err := st.MarkDomainPaid("o2", "pi_2", now); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if err := st.StartDomainRefund("o2", "amount", now); err != nil {
		t.Fatal(err)
	}
	if !sealedIsNull(t, st, "o2") {
		t.Error("contact kept after a refund started")
	}
	next := now.Add(5 * time.Minute)
	if err := st.NoteRefundTry("o2", next, "stripe down", now); err != nil {
		t.Fatal(err)
	}
	if g, _ := st.DomainOrder("o2"); g.State != domainRefunding || g.RefundAttempts != 1 || g.LastError != "stripe down" ||
		g.NextTryAt == nil || !g.NextTryAt.Equal(next) {
		t.Fatalf("after a refund try %+v", g)
	}
	if err := st.FinishDomainRefund("o2", now); err != nil {
		t.Fatal(err)
	}
	if g, _ := st.DomainOrder("o2"); g.State != domainRefunded {
		t.Fatalf("refund finished: %s", g.State)
	}
	if err := st.StartDomainRefund("o2", "again", now); !errors.Is(err, ErrNotFound) {
		t.Fatalf("refund of a refunded order: %v", err)
	}

	// Expired: wiped.
	order("o3", "example.test")
	if err := st.SetDomainOrderSession("o3", "cs_test_3", now); err != nil {
		t.Fatal(err)
	}
	if bs, err := st.DomainOrderBySession("cs_test_3"); err != nil || bs.ID != "o3" {
		t.Fatalf("by session %+v %v", bs, err)
	}
	if ok, err := st.ExpireDomainOrder("o3", now); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if !sealedIsNull(t, st, "o3") {
		t.Error("contact kept after expiry")
	}

	orders, err := st.TeamDomainOrders(teamA, now.Add(-time.Hour))
	if err != nil || len(orders) != 1 || orders[0].ID != "o2" {
		t.Fatalf("team orders %+v %v", orders, err)
	}
}

func TestBoughtDomainOtherTeamNotFound(t *testing.T) {
	e, teamA, acctA, teamB, acctB := domainStoreEnv(t)
	st, now := e.store, e.clock.Now()
	o := registeringOrder(t, st, testDomainOrder("oa", teamA, acctA, "example.com", now), now)
	if err := st.RecordBoughtDomain(o, now.AddDate(1, 0, 0), now); err != nil {
		t.Fatal(err)
	}
	if _, err := st.BoughtDomain(teamB, "example.com"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("other team: %v, want ErrNotFound", err)
	}
	rawInstall(t, st, "inst2", acctA, teamA, now)
	rawInstall(t, st, "instB", acctB, teamB, now)
	if err := st.SetBoughtTarget(teamB, "example.com", "inst2", "api", 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("other team's target: %v, want ErrNotFound", err)
	}
	// Never at another team's install, nor half a target.
	for _, tgt := range [][2]string{{"instB", "api"}, {"nope", "api"}, {"inst2", ""}, {"", "api"}} {
		if err := st.SetBoughtTarget(teamA, "example.com", tgt[0], tgt[1], 0); !errors.Is(err, ErrNotFound) {
			t.Fatalf("target %v: %v, want ErrNotFound", tgt, err)
		}
	}
	if d, _ := st.BoughtDomain(teamA, "example.com"); d.StackID != "inst1" || d.AppID != "web" {
		t.Fatalf("a refused target changed the domain: %+v", d)
	}
	if ds, err := st.TeamBoughtDomains(teamB); err != nil || len(ds) != 0 {
		t.Fatalf("other team's list %+v %v", ds, err)
	}
	if ds, err := st.TeamBoughtDomains(teamA); err != nil || len(ds) != 1 || ds[0].Name != "example.com" {
		t.Fatalf("own list %+v %v", ds, err)
	}

	// Pointing: unpointed until marked; a new target clears it again.
	if un, err := st.UnpointedBought(10); err != nil || len(un) != 1 {
		t.Fatalf("unpointed %+v %v", un, err)
	}
	if err := st.NoteBoughtPointError("example.com", "records not saved"); err != nil {
		t.Fatal(err)
	}
	if d, _ := st.BoughtDomain(teamA, "example.com"); d.PointError != "records not saved" {
		t.Fatalf("point error %q", d.PointError)
	}
	if err := st.MarkBoughtPointed("example.com", "inst2", "api", now); !errors.Is(err, ErrNotFound) {
		t.Fatalf("pointed at a target it does not have: %v", err)
	}
	if err := st.MarkBoughtPointed("example.com", "inst1", "web", now); err != nil {
		t.Fatal(err)
	}
	if d, _ := st.BoughtDomain(teamA, "example.com"); d.PointedAt == nil || !d.PointedAt.Equal(now) || d.PointError != "" {
		t.Fatalf("pointed %+v", d)
	}
	if un, _ := st.UnpointedBought(10); len(un) != 0 {
		t.Fatalf("unpointed after pointing %+v", un)
	}
	if err := st.SetBoughtTarget(teamA, "example.com", "inst2", "api", 0); err != nil {
		t.Fatal(err)
	}
	if un, _ := st.UnpointedBought(10); len(un) != 1 || un[0].StackID != "inst2" || un[0].AppID != "api" {
		t.Fatalf("unpointed after a new target %+v", un)
	}
	// No app: nothing to point.
	if err := st.SetBoughtTarget(teamA, "example.com", "", "", 0); err != nil {
		t.Fatal(err)
	}
	if un, _ := st.UnpointedBought(10); len(un) != 0 {
		t.Fatalf("unpointed with no app %+v", un)
	}
}

func TestDomainMigrationIsLast(t *testing.T) {
	e, teamA, acctA, _, _ := domainStoreEnv(t)
	var version int
	if err := e.store.db.QueryRow(`SELECT version FROM schema_version`).Scan(&version); err != nil || version != len(migrations) {
		t.Fatalf("version %d (%v), want %d", version, err, len(migrations))
	}
	for _, name := range []string{"domain_orders_open", "domain_orders_state", "domain_orders_team", "bought_domains_team"} {
		var n int
		if err := e.store.db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type = 'index' AND name = ?`, name).Scan(&n); err != nil || n != 1 {
			t.Errorf("index %s: %d (%v)", name, n, err)
		}
	}
	now := e.clock.Now()
	o := registeringOrder(t, e.store, testDomainOrder("oa", teamA, acctA, "example.com", now), now)
	if err := e.store.RecordBoughtDomain(o, now.AddDate(1, 0, 0), now); err != nil {
		t.Fatal(err)
	}
	var mail string
	if err := e.store.db.QueryRow(`SELECT mail_identity FROM bought_domains WHERE name = 'example.com'`).Scan(&mail); err != nil || mail != "" {
		t.Fatalf("mail_identity %q (%v), want ''", mail, err)
	}
	if _, err := e.store.db.Exec(`UPDATE domain_orders SET state = 'lost' WHERE id = 'oa'`); err == nil {
		t.Fatal("the state CHECK took an unknown state")
	}
}
