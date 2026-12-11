package console

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// refusedByDO is a create DigitalOcean answered with a 4xx: certainly
// nothing was made.
func refusedByDO() error {
	return &doError{op: "create droplet", status: http.StatusUnprocessableEntity, id: "unprocessable_entity", msg: "region unavailable"}
}

// paidBuyer is an account in its own team, as a team admin who paid.
func (e *orderEnv) paidBuyer(email string) (acct, team int64) {
	e.t.Helper()
	acct = e.addAccount(email, "a long test password", false)
	return acct, teamOf(e.t, e.testEnv, acct)
}

// paidReq is the order a payment with Checkout session ref places.
func paidReq(acct, team int64, email, ref string) orderRequest {
	return orderRequest{TeamID: team, AccountID: acct, Email: email, Name: "Paid workspace", PaidRef: ref}
}

// mustPlacePaid places a paid order, wanting no error.
func (e *orderEnv) mustPlacePaid(req orderRequest) Order {
	e.t.Helper()
	o, err := e.srv.placeOrder(context.Background(), req)
	if err != nil {
		e.t.Fatalf("placeOrder: %v", err)
	}
	return o
}

// problemOpen reports whether the console problem key is open.
func (e *testEnv) problemOpen(key string) bool {
	e.t.Helper()
	var n int
	if err := e.store.db.QueryRow(`SELECT count(*) FROM console_problems WHERE key = ? AND cleared_at IS NULL`, key).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n == 1
}

// queuedMail is how many emails are queued under key, and the first one's
// address, subject and body.
func (e *testEnv) queuedMail(key string) (n int, to, subject, body string) {
	e.t.Helper()
	if err := e.store.db.QueryRow(`SELECT count(*) FROM mail_outbox WHERE key = ?`, key).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	if n > 0 {
		if err := e.store.db.QueryRow(`SELECT to_addr, subject, body FROM mail_outbox WHERE key = ?`, key).Scan(&to, &subject, &body); err != nil {
			e.t.Fatal(err)
		}
	}
	return
}

func (e *orderEnv) anyOrder(id string) Order {
	e.t.Helper()
	o, err := e.store.AnyOrder(id)
	if err != nil {
		e.t.Fatal(err)
	}
	return o
}

func TestPaidOrderOnePerPayment(t *testing.T) {
	e := newOrderEnv(t)
	acct, team := e.paidBuyer("buyer@example.test")
	var wg sync.WaitGroup
	ids := make([]string, 8)
	errs := make([]error, 8)
	for i := range ids {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			o, err := e.srv.placeOrder(context.Background(), paidReq(acct, team, "buyer@example.test", "cs_test_1"))
			ids[i], errs[i] = o.ID, err
		}(i)
	}
	wg.Wait()
	for i := range ids {
		if errs[i] != nil {
			t.Fatalf("call %d: %v", i, errs[i])
		}
		if ids[i] == "" || ids[i] != ids[0] {
			t.Fatalf("the calls returned different orders: %v", ids)
		}
	}
	if n := e.do.createdCount(); n != 1 {
		t.Fatalf("%d droplets created for one payment, want 1", n)
	}
	if n := e.storedOrders(); n != 1 {
		t.Fatalf("%d orders stored for one payment, want 1", n)
	}
	o := e.anyOrder(ids[0])
	if o.PaidRef != "cs_test_1" || o.State != orderBooting || o.CreateAttempts != 1 || o.DropletID == 0 {
		t.Fatalf("paid order: %+v", o)
	}
	// Placing it again later changes nothing.
	again := e.mustPlacePaid(paidReq(acct, team, "buyer@example.test", "cs_test_1"))
	if again.ID != o.ID || e.do.createdCount() != 1 {
		t.Fatal("placing a payment again made another order or droplet")
	}
}

func TestPaidOrderSkipsPerHourLimitKeepsLiveCaps(t *testing.T) {
	e := newOrderEnv(t)
	acct, team := e.paidBuyer("buyer@example.test")
	ctx := context.Background()
	// The account has made ordersPerHour orders this hour (deleted since,
	// so the live cap has room).
	for i := 0; i < ordersPerHour; i++ {
		o, err := e.srv.placeOrder(ctx, orderRequest{TeamID: team, AccountID: acct, Email: "buyer@example.test", Name: "Form " + strconv.Itoa(i)})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.store.db.Exec(`UPDATE orders SET state = 'deleted' WHERE id = ?`, o.ID); err != nil {
			t.Fatal(err)
		}
	}
	var limit *errOrderLimit
	if _, err := e.srv.placeOrder(ctx, orderRequest{TeamID: team, AccountID: acct, Email: "buyer@example.test", Name: "One more"}); !errors.As(err, &limit) || limit.which != limitAccountPerHour {
		t.Fatalf("a form order over the hourly limit: %v", err)
	}
	created := e.do.createdCount()
	paid := e.mustPlacePaid(paidReq(acct, team, "buyer@example.test", "cs_test_hour"))
	if paid.State != orderBooting || e.do.createdCount() != created+1 {
		t.Fatalf("a paid order over the hourly limit: %+v", paid)
	}

	// With the global live cap full, a paid order waits: stored, tried
	// once, no droplet, and nothing refused.
	e.srv.provision.MaxServers = 1
	acct2, team2 := e.paidBuyer("second@example.test")
	created = e.do.createdCount()
	o, err := e.srv.placeOrder(ctx, paidReq(acct2, team2, "second@example.test", "cs_test_full"))
	if err != nil {
		t.Fatalf("a paid order at the live cap was refused: %v", err)
	}
	o = e.anyOrder(o.ID)
	if o.State != orderCreating || o.DropletID != 0 || o.CreateAttempts != 1 || e.do.createdCount() != created {
		t.Fatalf("a paid order at the live cap: %+v", o)
	}
	// It leaves itself out of the count: with room for exactly one more,
	// its retry creates it.
	e.srv.provision.MaxServers = 2
	e.clock.Advance(paidRetryAfter(1))
	e.srv.SweepBilling(ctx)
	if o = e.anyOrder(o.ID); o.State != orderBooting || o.CreateAttempts != 2 || e.do.createdCount() != created+1 {
		t.Fatalf("a paid order with room for one: %+v", o)
	}
}

func TestPaidOrderRetriesThenAlerts(t *testing.T) {
	e := newOrderEnv(t)
	c := &captureLog{}
	e.srv.capture = c.capture
	e.srv.adminEmail = "owner@example.org"
	acct, team := e.paidBuyer("buyer@example.test")
	ctx := context.Background()
	e.do.createErr = refusedByDO()
	t0 := e.clock.Now()
	o := e.mustPlacePaid(paidReq(acct, team, "buyer@example.test", "cs_test_retry"))
	key := paidOrderKey(o.ID)
	mailKey := paidRetryingMailKey(o.ID)
	at := func(d time.Duration, attempts int, problem bool) {
		t.Helper()
		e.clock.Advance(t0.Add(d).Sub(e.clock.Now()))
		e.srv.SweepBilling(ctx)
		got := e.anyOrder(o.ID)
		if got.State != orderCreating || got.DropletID != 0 || got.CreateAttempts != attempts {
			t.Fatalf("+%v: %+v, want creating after %d tries", d, got, attempts)
		}
		if e.problemOpen(key) != problem {
			t.Fatalf("+%v: problem open %v, want %v", d, !problem, problem)
		}
		if n, _, _, _ := e.queuedMail(mailKey); (n == 1) != problem {
			t.Fatalf("+%v: %d admin emails queued", d, n)
		}
		e.srv.sweepHealthOnce(ctx, e.clock.Now())
	}
	at(0, 1, false)
	at(4*time.Minute, 1, false)
	at(5*time.Minute, 2, false)
	at(20*time.Minute, 3, false)
	at(64*time.Minute, 3, false)
	at(65*time.Minute, 4, true)
	at(70*time.Minute, 4, true)
	at(124*time.Minute, 4, true)

	// The health sweep, run after each of those sweeps, alerted the
	// problem once, and never as a stuck order.
	c.mu.Lock()
	alerts := 0
	for _, k := range c.keys {
		if k == consoleProblemKey(key) {
			alerts++
		}
		if k == o.ID {
			t.Errorf("the paid order was alerted as stuck too")
		}
	}
	c.mu.Unlock()
	if alerts != 1 {
		t.Fatalf("the problem was alerted %d times, want 1 (%v)", alerts, c.keys)
	}
	n, to, subject, body := e.queuedMail(mailKey)
	if n != 1 || to != "owner@example.org" || subject != paidRetryingSubject {
		t.Fatalf("admin email: %d %q %q", n, to, subject)
	}
	for _, want := range []string{o.ID, "Team: " + strconv.FormatInt(team, 10), testPublicURL + "/admin/health"} {
		if !strings.Contains(body, want) {
			t.Errorf("the admin email lacks %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "buyer@example.test") {
		t.Error("the admin email names the customer's email")
	}

	// DigitalOcean works again: the next hourly try creates the server.
	e.do.mu.Lock()
	e.do.createErr = nil
	e.do.mu.Unlock()
	e.clock.Advance(t0.Add(125 * time.Minute).Sub(e.clock.Now()))
	e.srv.SweepBilling(ctx)
	got := e.anyOrder(o.ID)
	if got.State != orderBooting || got.DropletID == 0 || got.CreateAttempts != 5 || e.do.createdCount() != 1 {
		t.Fatalf("after DigitalOcean works: %+v, %d droplets", got, e.do.createdCount())
	}
	if e.problemOpen(key) {
		t.Fatal("the problem did not clear")
	}
	// The droplet carries the last try's token: it can register.
	if hashToken(e.do.tokenOf(t, 0)) != got.TokenHash || !got.TokenExpiresAt.Equal(e.clock.Now().Add(paidTokenTTL)) {
		t.Fatal("the droplet's token is not the order's")
	}
}

func TestPaidRetryAfter(t *testing.T) {
	for attempts, want := range map[int]time.Duration{0: 0, 1: 5 * time.Minute, 2: 15 * time.Minute, 3: 45 * time.Minute, 4: time.Hour, 9: time.Hour} {
		if got := paidRetryAfter(attempts); got != want {
			t.Errorf("paidRetryAfter(%d) = %v, want %v", attempts, got, want)
		}
	}
}

func TestPaidOrderNeverExpires(t *testing.T) {
	e := newOrderEnv(t)
	b, acct := e.signedInSiteAdmin("buyer@example.test", "192.0.2.71")
	team := teamOf(t, e.testEnv, acct)
	ctx := context.Background()
	o := e.mustPlacePaid(paidReq(acct, team, "buyer@example.test", "cs_test_slow"))
	if o.State != orderBooting {
		t.Fatalf("paid order: %+v", o)
	}
	e.clock.Advance(time.Hour)
	e.srv.SweepOrders(ctx)
	e.srv.SweepBilling(ctx)
	if e.problemOpen(paidSlowKey(o.ID)) {
		t.Fatal("slow after 1 hour")
	}
	e.clock.Advance(2 * time.Hour)
	e.srv.SweepOrders(ctx)
	e.srv.SweepBilling(ctx)
	if got := e.anyOrder(o.ID); got.State != orderBooting || got.Reason != "" {
		t.Fatalf("a paid order booting for 3 hours: %+v", got)
	}
	if !e.problemOpen(paidSlowKey(o.ID)) {
		t.Fatal("problemPaidOrderSlow is not open")
	}
	rec := b.do("GET", "/servers/"+o.ID, nil)
	if body := rec.Body.String(); rec.Code != http.StatusOK || !strings.Contains(body, lineTakingLonger) || strings.Contains(body, "Failed") {
		t.Fatalf("order page: %d\n%s", rec.Code, body)
	}
	// /api/workspace answers with teamWorkspace.
	st, err := e.srv.teamWorkspace(team, RoleAdmin)
	if err != nil {
		t.Fatal(err)
	}
	if st.Status != shownLabel(shownSettingUp) || st.Line != lineTakingLonger {
		t.Fatalf("workspace: %+v", st)
	}
	// Ready: the problem clears.
	if _, err := e.store.db.Exec(`UPDATE orders SET state = 'ready' WHERE id = ?`, o.ID); err != nil {
		t.Fatal(err)
	}
	e.srv.SweepBilling(ctx)
	if e.problemOpen(paidSlowKey(o.ID)) {
		t.Fatal("problemPaidOrderSlow did not clear once ready")
	}
}

func TestPaidOrderUsesTeamPlanAtFirstBoot(t *testing.T) {
	e := newOrderEnv(t)
	acct, team := e.paidBuyer("buyer@example.test")
	if _, err := e.store.db.Exec(`UPDATE teams SET plan = 'enterprise' WHERE id = ?`, team); err != nil {
		t.Fatal(err)
	}
	e.mustPlacePaid(paidReq(acct, team, "buyer@example.test", "cs_test_ent"))
	acct2, team2 := e.paidBuyer("standard@example.test")
	e.mustPlacePaid(paidReq(acct2, team2, "standard@example.test", "cs_test_std"))

	version := pinnedVersion(e.srv.provision.Version)
	userData := func(n int) string {
		e.do.mu.Lock()
		defer e.do.mu.Unlock()
		return e.do.created[n].UserData
	}
	retain, visible := callDaysFor(planEnterprise, version)
	ent := userData(0)
	if retain != 0 && !strings.Contains(ent, "--retain-days "+strconv.Itoa(retain)+" ") {
		t.Errorf("the enterprise user data lacks --retain-days %d", retain)
	}
	if visible != 0 && !strings.Contains(ent, "--visible-days "+strconv.Itoa(visible)+" ") {
		t.Errorf("the enterprise user data lacks --visible-days %d", visible)
	}
	if strings.Contains(ent, "--max-size") {
		t.Error("the enterprise user data caps the app size")
	}
	if !strings.Contains(userData(1), "--max-size "+maxSizeFor("standard")+" ") {
		t.Error("the standard user data does not cap the app size")
	}
}

func TestFormOrdersUnchanged(t *testing.T) {
	e := newOrderEnv(t)
	b, acct := e.signedInSiteAdmin("buyer@example.test", "192.0.2.72")
	e.do.createErr = errors.New("region unavailable")
	id := b.mustOrder("Form server")
	o := e.order(acct, id)
	if o.State != orderFailed || o.PaidRef != "" || o.CreateAttempts != 0 || !strings.Contains(o.Reason, "DigitalOcean did not create the server") {
		t.Fatalf("a form order whose create failed: %+v", o)
	}
	// The billing sweep never retries a form order.
	e.do.mu.Lock()
	e.do.createErr = nil
	e.do.mu.Unlock()
	e.clock.Advance(2 * time.Hour)
	e.srv.SweepBilling(context.Background())
	if e.do.createdCount() != 0 || e.order(acct, id).State != orderFailed {
		t.Fatal("the billing sweep touched a form order")
	}
	// A form order still expires after 2 hours.
	e.do.mu.Lock()
	e.do.createErr = nil
	e.do.mu.Unlock()
	id2 := b.mustOrder("Second server")
	e.clock.Advance(orderTokenTTL + time.Minute)
	e.srv.SweepOrders(context.Background())
	if e.order(acct, id2).State != orderFailed {
		t.Fatal("a form order did not expire")
	}
}

// Once DigitalOcean has created the droplet, placeOrder returns the order
// even when it cannot record it, and the next sweep finds the droplet by
// its tag instead of creating another.
func TestPaidOrderRecordDropletFailsOnce(t *testing.T) {
	e := newOrderEnv(t)
	acct, team := e.paidBuyer("buyer@example.test")
	if _, err := e.store.db.Exec(`CREATE TRIGGER no_droplet BEFORE UPDATE OF droplet_id ON orders BEGIN SELECT RAISE(ABORT, 'the disk is full'); END`); err != nil {
		t.Fatal(err)
	}
	o, err := e.srv.placeOrder(context.Background(), paidReq(acct, team, "buyer@example.test", "cs_test_record"))
	if err != nil {
		t.Fatalf("placeOrder returned an error after the droplet was created: %v", err)
	}
	if o.State != orderCreating || o.DropletID != 0 || e.do.createdCount() != 1 {
		t.Fatalf("after RecordDroplet failed: %+v, %d droplets", o, e.do.createdCount())
	}
	if !e.problemOpen(paidOrderKey(o.ID)) {
		t.Fatal("no problem was opened")
	}
	if _, err := e.store.db.Exec(`DROP TRIGGER no_droplet`); err != nil {
		t.Fatal(err)
	}
	e.srv.SweepBilling(context.Background())
	got := e.anyOrder(o.ID)
	if e.do.createdCount() != 1 || got.State != orderBooting || got.DropletID == 0 || got.CreateAttempts != 1 {
		t.Fatalf("after the sweep: %+v, %d droplets", got, e.do.createdCount())
	}
	if e.problemOpen(paidOrderKey(o.ID)) {
		t.Fatal("the problem did not clear")
	}
}

// DigitalOcean made the droplet but its answer was lost: the retry takes
// that droplet, and its token still registers.
func TestPaidOrderLostAnswerIsAdopted(t *testing.T) {
	e := newOrderEnv(t)
	acct, team := e.paidBuyer("buyer@example.test")
	e.do.lostAnswer = errors.New("connection reset")
	o := e.mustPlacePaid(paidReq(acct, team, "buyer@example.test", "cs_test_lost"))
	if o.State != orderCreating || o.CreateAttempts != 1 || e.do.createdCount() != 1 {
		t.Fatalf("after a lost answer: %+v", o)
	}
	e.do.mu.Lock()
	e.do.lostAnswer = nil
	e.do.mu.Unlock()
	e.clock.Advance(paidRetryAfter(1))
	e.srv.SweepBilling(context.Background())
	got := e.anyOrder(o.ID)
	if e.do.createdCount() != 1 || got.State != orderBooting || got.DropletID == 0 || got.CreateAttempts != 1 {
		t.Fatalf("after the sweep: %+v, %d droplets", got, e.do.createdCount())
	}
	if hashToken(e.do.tokenOf(t, 0)) != got.TokenHash {
		t.Fatal("the taken droplet's token is not the order's")
	}
}

// Sweeps running at once make one try between them.
func TestPaidOrderParallelSweepsTryOnce(t *testing.T) {
	e := newOrderEnv(t)
	acct, team := e.paidBuyer("buyer@example.test")
	e.do.createErr = refusedByDO()
	o := e.mustPlacePaid(paidReq(acct, team, "buyer@example.test", "cs_test_par"))
	e.do.mu.Lock()
	e.do.createErr = nil
	e.do.mu.Unlock()
	e.clock.Advance(paidRetryAfter(1))
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			e.srv.SweepBilling(context.Background())
		}()
	}
	wg.Wait()
	got := e.anyOrder(o.ID)
	if e.do.createdCount() != 1 || got.State != orderBooting || got.CreateAttempts != 2 {
		t.Fatalf("after parallel sweeps: %+v, %d droplets", got, e.do.createdCount())
	}
}

// paidCheckout records a paid checkout of the team, with an active
// subscription, as the webhook does.
func (e *orderEnv) paidCheckout(acct, team int64, id, session string) billingCheckout {
	e.t.Helper()
	c := billingCheckout{ID: id, TeamID: team, AccountID: acct, Plan: "standard", Interval: intervalMonth, SessionID: session, CreatedAt: e.clock.Now()}
	if err := e.store.CreateCheckout(c); err != nil {
		e.t.Fatal(err)
	}
	sub := billingSub{TeamID: team, SubscriptionID: "sub_" + id, Plan: "standard", Interval: intervalMonth, Status: subActive,
		PeriodEnd: e.clock.Now().Add(30 * 24 * time.Hour), StripeUpdated: e.clock.Now().Unix()}
	if applied, err := e.store.ApplyPaidCheckout(c, "cus_"+id, sub, "standard", e.clock.Now()); err != nil || !applied {
		e.t.Fatalf("apply checkout: %v %v", applied, err)
	}
	return c
}

func TestSweepBillingPlacesPaidCheckouts(t *testing.T) {
	e := newOrderEnv(t)
	acct, team := e.paidBuyer("buyer@example.test")
	ctx := context.Background()
	c := e.paidCheckout(acct, team, "chk1", "cs_test_sweep")
	// Names are down: nothing is placed, and the problem waits 15 minutes.
	names := e.srv.names.Load()
	e.namesDown()
	e.srv.SweepBilling(ctx)
	if e.storedOrders() != 0 || e.problemOpen(paidUnplacedKey(c.ID)) {
		t.Fatal("a checkout was placed, or reported at once, while names were down")
	}
	e.clock.Advance(paidUnplacedAfter)
	e.srv.SweepBilling(ctx)
	if !e.problemOpen(paidUnplacedKey(c.ID)) {
		t.Fatal("problemPaidUnplaced is not open after 15 minutes")
	}
	e.srv.names.Store(names)
	e.srv.SweepBilling(ctx)
	o, err := e.store.OrderByPaidRef("cs_test_sweep")
	if err != nil {
		t.Fatal(err)
	}
	if o.TeamID != team || o.AccountID != acct || o.State != orderBooting || e.do.createdCount() != 1 {
		t.Fatalf("placed order: %+v", o)
	}
	if e.problemOpen(paidUnplacedKey(c.ID)) {
		t.Fatal("problemPaidUnplaced did not clear")
	}
	e.srv.SweepBilling(ctx)
	if e.storedOrders() != 1 || e.do.createdCount() != 1 {
		t.Fatal("a second sweep ordered again")
	}
}

// R8: a team that pays again while it has a live server gets no second one.
func TestSweepBillingTeamWithServerGetsNoSecond(t *testing.T) {
	e := newOrderEnv(t)
	acct, team := e.paidBuyer("buyer@example.test")
	if _, err := e.srv.placeOrder(context.Background(), orderRequest{TeamID: team, AccountID: acct, Email: "buyer@example.test", Name: "Existing"}); err != nil {
		t.Fatal(err)
	}
	if need, err := e.srv.teamNeedsServer(team); err != nil || need {
		t.Fatalf("teamNeedsServer with a live order: %v %v", need, err)
	}
	e.paidCheckout(acct, team, "chk2", "cs_test_again")
	e.srv.SweepBilling(context.Background())
	if e.storedOrders() != 1 || e.do.createdCount() != 1 {
		t.Fatal("a team with a server got a second one")
	}
}

// A second droplet with a live order's tag is reported on Health, never
// deleted, and the problem clears once it is gone.
func TestSweepOrdersReportsSecondServerForOneOrder(t *testing.T) {
	e := newOrderEnv(t)
	acct, team := e.paidBuyer("buyer@example.test")
	o := e.mustPlacePaid(paidReq(acct, team, "buyer@example.test", "cs_test_extra"))
	ctx := context.Background()
	e.srv.SweepOrders(ctx)
	if e.problemOpen(extraServerKey(o.ID)) {
		t.Fatal("a problem with one droplet")
	}
	extra := e.do.addDroplet(orderTag(o.ID))
	e.srv.SweepOrders(ctx)
	if !e.problemOpen(extraServerKey(o.ID)) {
		t.Fatal("the second server was not reported")
	}
	var detail string
	if err := e.store.db.QueryRow(`SELECT detail FROM console_problems WHERE key = ?`, extraServerKey(o.ID)).Scan(&detail); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(detail, "A second server was made for one order; check it and delete the extra one.") || !strings.Contains(detail, o.ID) {
		t.Fatalf("detail: %q", detail)
	}
	if e.do.dropletCount() != 2 || len(e.do.deletedTags) != 0 {
		t.Fatal("the sweep deleted a droplet")
	}
	if got := e.anyOrder(o.ID); got.State != orderBooting {
		t.Fatalf("order: %+v", got)
	}
	e.do.mu.Lock()
	delete(e.do.droplets, extra)
	e.do.mu.Unlock()
	e.srv.SweepOrders(ctx)
	if e.problemOpen(extraServerKey(o.ID)) {
		t.Fatal("the problem did not clear once the extra server was gone")
	}
}

func TestCreateRefusedClassifies(t *testing.T) {
	for err, want := range map[error]bool{
		refusedByDO(): true,
		&doError{op: "create droplet", status: http.StatusTooManyRequests}:                true,
		fmt.Errorf("%w: %w", errDropletGone, &doError{op: "create droplet", status: 404}): true,
		fmt.Errorf("%w: the DigitalOcean API address must be https", errNotSent):          true,
		&doError{op: "create droplet", status: http.StatusInternalServerError}:            false,
		errors.New("DigitalOcean create droplet: context deadline exceeded"):              false,
		errors.New("DigitalOcean create droplet: the answer could not be read"):           false,
		errors.New("DigitalOcean create droplet: read tcp: connection reset by peer"):     false,
	} {
		if got := createRefused(err); got != want {
			t.Errorf("createRefused(%v) = %v, want %v", err, got, want)
		}
	}
}

// sweepEvery5 runs SweepBilling every 5 minutes from t0 up to t0+until, and
// returns the order after each sweep's time.
func (e *orderEnv) sweepEvery5(t0 time.Time, until time.Duration, check func(d time.Duration)) {
	for d := 5 * time.Minute; d <= until; d += 5 * time.Minute {
		e.clock.Advance(t0.Add(d).Sub(e.clock.Now()))
		e.srv.SweepBilling(context.Background())
		check(d)
	}
}

// A lost answer whose droplet the tag lookup does not show for two sweeps:
// nothing is created again before the unknown wait, and the droplet is
// taken once it shows.
func TestPaidOrderUnknownOutcomeWaitsForTheTag(t *testing.T) {
	e := newOrderEnv(t)
	acct, team := e.paidBuyer("buyer@example.test")
	e.do.lostAnswer = errors.New("DigitalOcean create droplet: context deadline exceeded")
	t0 := e.clock.Now()
	o := e.mustPlacePaid(paidReq(acct, team, "buyer@example.test", "cs_test_lag"))
	if got := e.anyOrder(o.ID); got.LastCreateOutcome != outcomeUnknown || got.CreateAttempts != 1 || e.do.createdCount() != 1 {
		t.Fatalf("after a lost answer: %+v", got)
	}
	e.do.mu.Lock()
	e.do.lostAnswer = nil
	e.do.hideTagged = 2
	e.do.mu.Unlock()
	e.sweepEvery5(t0, 15*time.Minute, func(d time.Duration) {
		got := e.anyOrder(o.ID)
		if e.do.createdCount() != 1 {
			t.Fatalf("+%v: %d droplets created, want 1", d, e.do.createdCount())
		}
		if d < 15*time.Minute && (got.State != orderCreating || got.CreateAttempts != 1) {
			t.Fatalf("+%v: %+v", d, got)
		}
	})
	if got := e.anyOrder(o.ID); got.State != orderBooting || got.DropletID == 0 || got.CreateAttempts != 1 {
		t.Fatalf("once the tag shows: %+v", got)
	}
}

// After an unknown outcome the next try waits paidUnknownWait, and needs
// two sweeps that found no droplet; after a refused one it waits only
// paidRetryAfter. A claimed try counts as unknown until it says otherwise.
func TestPaidOrderNoCreateBeforeUnknownDelay(t *testing.T) {
	e := newOrderEnv(t)
	acct, team := e.paidBuyer("buyer@example.test")
	e.do.createErr = errors.New("DigitalOcean create droplet: read tcp: connection reset by peer")
	t0 := e.clock.Now()
	o := e.mustPlacePaid(paidReq(acct, team, "buyer@example.test", "cs_test_unknown"))
	e.sweepEvery5(t0, 25*time.Minute, func(d time.Duration) {
		if got := e.anyOrder(o.ID); got.CreateAttempts != 1 {
			t.Fatalf("+%v: tried again before the unknown wait: %+v", d, got)
		}
	})
	calls := e.do.byTagCalls
	e.sweepEvery5(t0, 30*time.Minute, func(time.Duration) {})
	if got := e.anyOrder(o.ID); got.CreateAttempts != 2 || got.LastCreateOutcome != outcomeUnknown {
		t.Fatalf("+30m: %+v", got)
	}
	if e.do.byTagCalls == calls {
		t.Fatal("the retry did not look the tag up first")
	}

	// A refused try: the next comes after paidRetryAfter.
	e2 := newOrderEnv(t)
	acct2, team2 := e2.paidBuyer("buyer@example.test")
	e2.do.createErr = refusedByDO()
	t1 := e2.clock.Now()
	o2 := e2.mustPlacePaid(paidReq(acct2, team2, "buyer@example.test", "cs_test_refused"))
	if got := e2.anyOrder(o2.ID); got.LastCreateOutcome != outcomeRefused {
		t.Fatalf("after a refused try: %+v", got)
	}
	e2.sweepEvery5(t1, 5*time.Minute, func(time.Duration) {})
	if got := e2.anyOrder(o2.ID); got.CreateAttempts != 2 {
		t.Fatalf("a refused try was not retried after 5 minutes: %+v", got)
	}

	// A try claimed and never finished (a crash) is unknown.
	if _, err := e2.store.NoteCreateAttempt(o2.ID, 2, "crashed-try-hash", t1.Add(paidTokenTTL), e2.clock.Now()); err != nil {
		t.Fatal(err)
	}
	if got := e2.anyOrder(o2.ID); got.LastCreateOutcome != outcomeUnknown || got.CreateAttempts != 3 {
		t.Fatalf("after a claim with no end: %+v", got)
	}
}

// The droplet of an earlier try is taken after a later try claimed: it
// registers with its own token, and every try's token is void after.
func TestPaidOrderEarlierTryRegisters(t *testing.T) {
	e := newOrderEnv(t)
	acct, team := e.paidBuyer("buyer@example.test")
	e.do.lostAnswer = errors.New("DigitalOcean create droplet: context deadline exceeded")
	t0 := e.clock.Now()
	o := e.mustPlacePaid(paidReq(acct, team, "buyer@example.test", "cs_test_early"))
	first := e.do.tokenOf(t, 0)
	// The listing hides the droplet past the unknown wait, and the second
	// try is refused.
	e.do.mu.Lock()
	e.do.lostAnswer = nil
	e.do.createErr = refusedByDO()
	e.do.hideTagged = 100
	e.do.mu.Unlock()
	e.sweepEvery5(t0, 30*time.Minute, func(time.Duration) {})
	second := e.anyOrder(o.ID)
	if second.CreateAttempts != 2 || second.TokenHash == hashToken(first) {
		t.Fatalf("the second try did not claim: %+v", second)
	}
	e.do.mu.Lock()
	e.do.hideTagged = 0
	e.do.mu.Unlock()
	e.clock.Advance(5 * time.Minute)
	e.srv.SweepBilling(context.Background())
	if got := e.anyOrder(o.ID); got.State != orderBooting || got.DropletID == 0 || e.do.createdCount() != 1 {
		t.Fatalf("the first try's droplet was not taken: %+v", got)
	}
	if rec := e.register(first, e.gw.URL(), gwKeyA); rec.Code != http.StatusOK {
		t.Fatalf("register with the first try's token: %d %s", rec.Code, rec.Body.String())
	}
	if got := e.anyOrder(o.ID); got.State != orderReady || got.InstallRow == "" {
		t.Fatalf("after registering: %+v", got)
	}
	for _, h := range []string{hashToken(first), second.TokenHash} {
		if _, err := e.store.OrderByTokenHash(h); !errors.Is(err, ErrNotFound) {
			t.Fatalf("a token still finds the order after registering: %v", err)
		}
	}
	var left int
	if err := e.store.db.QueryRow(`SELECT count(*) FROM order_tokens WHERE order_id = ?`, o.ID).Scan(&left); err != nil || left != 0 {
		t.Fatalf("%d try tokens left (%v)", left, err)
	}
}

// c0: an unknown try's wait survives a later try that was claimed before
// any tag lookup had run since it, even when that later try is refused: the
// unknown try's droplet may still show up, so the refused try's short retry
// does not apply.
func TestPaidOrderUnknownWaitSurvivesRefusedTry(t *testing.T) {
	e := newOrderEnv(t)
	acct, team := e.paidBuyer("buyer@example.test")
	e.do.lostAnswer = errors.New("DigitalOcean create droplet: context deadline exceeded")
	t0 := e.clock.Now()
	o := e.mustPlacePaid(paidReq(acct, team, "buyer@example.test", "cs_test_held"))
	e.do.mu.Lock()
	e.do.lostAnswer = nil
	e.do.createErr = refusedByDO()
	e.do.hideTagged = 3 // the listing lags behind the lost try's droplet
	e.do.mu.Unlock()
	cur := e.anyOrder(o.ID)
	e.srv.tryCreatePaid(context.Background(), &cur, "buyer@example.test")
	if got := e.anyOrder(o.ID); got.CreateAttempts != 2 || got.LastCreateOutcome != outcomeUnknownHeld {
		t.Fatalf("a refused try right after an unknown one: %+v", got)
	}
	e.do.mu.Lock()
	e.do.createErr = nil
	e.do.mu.Unlock()
	// A refused try alone would be retried at +15 minutes, into a second
	// droplet; this one waits until the tag shows (the 4th sweep).
	e.sweepEvery5(t0, 20*time.Minute, func(d time.Duration) {
		if n := e.do.createdCount(); n != 1 {
			t.Fatalf("+%v: %d droplets created, want 1", d, n)
		}
	})
	if got := e.anyOrder(o.ID); got.State != orderBooting || got.DropletID == 0 || got.CreateAttempts != 2 {
		t.Fatalf("once the tag shows: %+v", got)
	}

	// With a lookup in between, a refused try is refused again.
	e2 := newOrderEnv(t)
	acct2, team2 := e2.paidBuyer("buyer@example.test")
	e2.do.createErr = errors.New("DigitalOcean create droplet: read tcp: connection reset by peer")
	t1 := e2.clock.Now()
	o2 := e2.mustPlacePaid(paidReq(acct2, team2, "buyer@example.test", "cs_test_after"))
	e2.do.mu.Lock()
	e2.do.createErr = refusedByDO()
	e2.do.mu.Unlock()
	e2.sweepEvery5(t1, 30*time.Minute, func(time.Duration) {})
	if got := e2.anyOrder(o2.ID); got.CreateAttempts != 2 || got.LastCreateOutcome != outcomeRefused {
		t.Fatalf("a refused try after lookups: %+v", got)
	}
}

// c0: failing or deleting an order voids every try's token with it.
func TestFailAndDeleteOrderDropTryTokens(t *testing.T) {
	e := newOrderEnv(t)
	acct, team := e.paidBuyer("buyer@example.test")
	e.do.createErr = refusedByDO()
	tokens := func(id string) int {
		t.Helper()
		var n int
		if err := e.store.db.QueryRow(`SELECT count(*) FROM order_tokens WHERE order_id = ?`, id).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	failed := e.mustPlacePaid(paidReq(acct, team, "buyer@example.test", "cs_test_fail"))
	deleted := e.mustPlacePaid(paidReq(acct, team, "buyer@example.test", "cs_test_delete"))
	if tokens(failed.ID) != 1 || tokens(deleted.ID) != 1 {
		t.Fatalf("try tokens before: %d %d", tokens(failed.ID), tokens(deleted.ID))
	}
	now := e.clock.Now()
	if err := e.store.FailOrder(acct, failed.ID, "test", now); err != nil {
		t.Fatal(err)
	}
	if err := e.store.DeleteOrder(acct, deleted.ID, "test", now); err != nil {
		t.Fatal(err)
	}
	if tokens(failed.ID) != 0 || tokens(deleted.ID) != 0 {
		t.Fatalf("try tokens left: failed %d, deleted %d", tokens(failed.ID), tokens(deleted.ID))
	}
	// A refused FailOrder (the order is no longer waiting) changes nothing.
	if err := e.store.FailOrder(acct, failed.ID, "again", now); !errors.Is(err, ErrNotFound) {
		t.Fatalf("failing a failed order: %v", err)
	}
}
