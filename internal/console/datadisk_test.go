package console

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// subscribe gives team a billing subscription to the plan with id planID.
func (e *orderEnv) subscribe(team int64, planID string) {
	e.t.Helper()
	if _, err := e.store.db.Exec(`INSERT INTO billing_subscriptions (team_id, stripe_subscription_id, plan, interval, status,
			current_period_end, cancel_at_period_end, stripe_updated, updated_at) VALUES (?, ?, ?, 'month', 'active', ?, 0, 1, ?)`,
		team, "sub_"+planID, planID, ts(e.clock.Now().AddDate(0, 1, 0)), ts(e.clock.Now())); err != nil {
		e.t.Fatal(err)
	}
}

// volumeOf is the fake's volume named for order id, and whether there is one.
func (e *orderEnv) volumeOf(id string) (Volume, bool) {
	for _, v := range e.do.volumeList() {
		if v.Name == volumeName(id) {
			return v, true
		}
	}
	return Volume{}, false
}

func TestDataDiskSizes(t *testing.T) {
	if dataDiskGB["standard"] != 20 || dataDiskGB["plus"] != 50 || dataDiskGB[planEnterprise] != 100 {
		t.Fatalf("sizes %v", dataDiskGB)
	}
	// Every plan that can be paid for has a size.
	for _, p := range billingPlans {
		if dataDiskGB[p.ID] == 0 {
			t.Errorf("the %s plan has no data disk size", p.ID)
		}
	}
}

// A paid order's server is created with a blank data disk of the plan's
// size, in its region, attached at create, and the install takes it with
// --data-disk auto.
func TestPaidOrderCreatesAndAttachesItsDataDisk(t *testing.T) {
	e := newOrderEnv(t)
	cases := []struct {
		email, plan, tier string
		gb                int
	}{
		{"std@example.test", "standard", "", 20},
		{"plus@example.test", "plus", "", 50},
		{"ent@example.test", "", planEnterprise, 100},
		{"none@example.test", "", "", 20},
	}
	for i, c := range cases {
		acct, team := e.paidBuyer(c.email)
		if c.plan != "" {
			e.subscribe(team, c.plan)
		}
		if c.tier != "" {
			if _, err := e.store.db.Exec(`UPDATE teams SET plan = ? WHERE id = ?`, c.tier, team); err != nil {
				t.Fatal(err)
			}
		}
		o := e.mustPlacePaid(paidReq(acct, team, c.email, "cs_test_disk_"+c.email))
		v, ok := e.volumeOf(o.ID)
		if !ok || v.SizeGB != c.gb || v.Region != "nyc3" {
			t.Fatalf("%s: volume %+v (%t), want %d GB in nyc3", c.email, v, ok, c.gb)
		}
		e.do.mu.Lock()
		req := e.do.createdVolumes[i]
		created := e.do.created[i]
		e.do.mu.Unlock()
		if !slices.Equal(req.Tags, []string{orderTag(o.ID)}) {
			t.Errorf("%s: volume tags %v", c.email, req.Tags)
		}
		if !slices.Equal(created.Volumes, []string{v.ID}) || !slices.Equal(v.DropletIDs, []int64{e.anyOrder(o.ID).DropletID}) {
			t.Fatalf("%s: droplet volumes %v, volume attached to %v", c.email, created.Volumes, v.DropletIDs)
		}
		if !strings.Contains(created.UserData, "--data-disk auto ") {
			t.Errorf("%s: the install does not take the data disk", c.email)
		}
		if got := e.anyOrder(o.ID); got.VolumeID != v.ID || got.VolumeState != volumeWithServer || got.VolumeGB != c.gb || got.VolumeName != volumeName(o.ID) {
			t.Errorf("%s: order volume %q %q", c.email, got.VolumeID, got.VolumeState)
		}
	}
}

// A retry finds the disk an earlier try made by its name and attaches that
// one: never a second.
func TestPaidOrderRetryReusesItsDataDisk(t *testing.T) {
	e := newOrderEnv(t)
	acct, team := e.paidBuyer("buyer@example.test")
	e.subscribe(team, "plus")
	ctx := context.Background()
	// The disk is made, then the droplet create is refused.
	e.do.createErr = refusedByDO()
	o := e.mustPlacePaid(paidReq(acct, team, "buyer@example.test", "cs_test_reuse"))
	v, ok := e.volumeOf(o.ID)
	if !ok || len(e.do.volumeList()) != 1 {
		t.Fatal("the first try made no data disk")
	}
	e.do.mu.Lock()
	e.do.createErr = nil
	e.do.mu.Unlock()
	e.clock.Advance(paidRetryAfter(1))
	e.srv.SweepBilling(ctx)
	got := e.anyOrder(o.ID)
	if got.State != orderBooting || got.CreateAttempts != 2 {
		t.Fatalf("after the retry: %+v", got)
	}
	e.do.mu.Lock()
	vols, created := len(e.do.createdVolumes), e.do.created[0].Volumes
	e.do.mu.Unlock()
	if vols != 1 || len(e.do.volumeList()) != 1 || !slices.Equal(created, []string{v.ID}) || got.VolumeID != v.ID {
		t.Fatalf("the retry made %d disks, attached %v, want %s", vols, created, v.ID)
	}
}

// A disk whose create answer was lost is still found by its name.
func TestPaidOrderDataDiskLostAnswerIsReused(t *testing.T) {
	e := newOrderEnv(t)
	acct, team := e.paidBuyer("buyer@example.test")
	e.do.lostVolumeAnswer = errors.New("DigitalOcean create volume: connection reset")
	o := e.mustPlacePaid(paidReq(acct, team, "buyer@example.test", "cs_test_lost"))
	if got := e.anyOrder(o.ID); got.State != orderCreating || got.DropletID != 0 || got.LastCreateOutcome != outcomeRefused {
		t.Fatalf("after a lost disk answer: %+v", got)
	}
	e.do.mu.Lock()
	e.do.lostVolumeAnswer = nil
	e.do.mu.Unlock()
	e.clock.Advance(paidRetryAfter(1))
	e.srv.SweepBilling(context.Background())
	if got := e.anyOrder(o.ID); got.State != orderBooting || len(e.do.volumeList()) != 1 || e.do.createdCount() != 1 {
		t.Fatalf("after the retry: %+v, %d disks", got, len(e.do.volumeList()))
	}
}

// A disk create that fails is a failed try like any other: no droplet, the
// customer sees setting up, and the usual retry makes both.
func TestPaidOrderDataDiskErrorRetries(t *testing.T) {
	e := newOrderEnv(t)
	acct, team := e.paidBuyer("buyer@example.test")
	e.do.createVolumeErr = &doError{op: "create volume", status: http.StatusUnprocessableEntity, msg: "region unavailable"}
	o := e.mustPlacePaid(paidReq(acct, team, "buyer@example.test", "cs_test_diskerr"))
	got := e.anyOrder(o.ID)
	if got.State != orderCreating || got.CreateAttempts != 1 || got.LastCreateOutcome != outcomeRefused || e.do.createdCount() != 0 {
		t.Fatalf("after the disk failed: %+v, %d droplets", got, e.do.createdCount())
	}
	if row := orderRowOf(got); !row.Waiting || row.State == orderFailed {
		t.Fatalf("the order shows %+v", row)
	}
	// Not due yet: nothing is tried.
	e.clock.Advance(time.Minute)
	e.srv.SweepBilling(context.Background())
	if e.anyOrder(o.ID).CreateAttempts != 1 {
		t.Fatal("tried again before the back-off")
	}
	e.do.mu.Lock()
	e.do.createVolumeErr = nil
	e.do.mu.Unlock()
	e.clock.Advance(paidRetryAfter(1))
	e.srv.SweepBilling(context.Background())
	got = e.anyOrder(o.ID)
	if _, ok := e.volumeOf(o.ID); !ok || got.State != orderBooting || got.CreateAttempts != 2 || e.do.createdCount() != 1 {
		t.Fatalf("after the retry: %+v", got)
	}
}

// keptDisk checks that order id's disk is still at DigitalOcean, recorded
// kept on the order with when, and that the operators' problem names the
// order, team, size and region and tells nobody to delete it.
func (e *orderEnv) keptDisk(acct int64, id string) {
	e.t.Helper()
	v, ok := e.volumeOf(id)
	if !ok {
		e.t.Fatal("the data disk was deleted")
	}
	if len(v.DropletIDs) != 0 {
		e.t.Fatalf("the kept disk is still attached to %v", v.DropletIDs)
	}
	o := e.order(acct, id)
	if o.VolumeState != volumeKept || o.VolumeDetachedAt == nil || o.VolumeID != v.ID {
		e.t.Fatalf("order disk %q %q detached %v", o.VolumeID, o.VolumeState, o.VolumeDetachedAt)
	}
	var kind, detail string
	var team int64
	if err := e.store.db.QueryRow(`SELECT kind, team_id, detail FROM console_problems WHERE key = ? AND cleared_at IS NULL`, diskKeptKey(id)).Scan(&kind, &team, &detail); err != nil {
		e.t.Fatalf("no open problem for the kept disk: %v", err)
	}
	if kind != problemDiskKept || team != o.TeamID || problemLabels[kind] != "Data disk kept without a server" {
		e.t.Fatalf("problem %q team %d", kind, team)
	}
	for _, want := range []string{id, strconv.FormatInt(o.TeamID, 10), strconv.Itoa(v.SizeGB) + " GB", "nyc3"} {
		if !strings.Contains(detail, want) {
			e.t.Errorf("the problem lacks %q: %s", want, detail)
		}
	}
	if strings.Contains(strings.ToLower(detail), "delete") {
		e.t.Errorf("the problem tells someone to delete the disk: %s", detail)
	}
}

// deleteServer deletes order id through its page, as its owner.
func deleteServer(t *testing.T, b *browser, id, name string) {
	t.Helper()
	csrf := b.csrf("/servers/" + id + "/delete")
	if rec := b.do("POST", "/servers/"+id+"/delete", url.Values{"csrf": {csrf}, "confirm": {name}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("delete: %d", rec.Code)
	}
}

// A server deleted on purpose keeps its data disk, detached, and the
// operators see it. Sweeps never delete it.
func TestOrderDeleteKeepsItsDataDisk(t *testing.T) {
	e := newOrderEnv(t)
	b, acct := e.signedInSiteAdmin("buyer@example.test", "192.0.2.78")
	id := b.mustOrder("Team server")
	e.do.mu.Lock()
	ud := e.do.created[0].UserData
	e.do.mu.Unlock()
	if !strings.Contains(ud, "--data-disk auto ") {
		t.Error("the form order's install does not take the data disk")
	}
	if rec := e.register(e.do.tokenOf(t, 0), e.gw.URL(), gwKeyA); rec.Code != http.StatusOK {
		t.Fatalf("register: %d", rec.Code)
	}
	deleteServer(t, b, id, "Team server")
	if o := e.order(acct, id); o.State != orderDeleted || e.do.dropletCount() != 0 {
		t.Fatalf("order %s, %d droplets", o.State, e.do.dropletCount())
	}
	e.keptDisk(acct, id)
	for range 3 {
		e.clock.Advance(defaultFailedRetention + time.Hour)
		e.srv.SweepOrders(context.Background())
	}
	e.keptDisk(acct, id)
}

// A delete asked for while the droplet was being made (deleting) keeps the
// disk too.
func TestDeletingOrderKeepsItsDataDisk(t *testing.T) {
	e := newOrderEnv(t)
	b, acct := e.signedInSiteAdmin("buyer@example.test", "192.0.2.80")
	id := b.mustOrder("Team server")
	// Put the order back to creating, as if DigitalOcean were still at it.
	if _, err := e.store.db.Exec(`UPDATE orders SET state = 'creating' WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	deleteServer(t, b, id, "Team server")
	if o := e.order(acct, id); o.State != orderDeleting || o.VolumeState != volumeWithServer {
		t.Fatalf("order %s, disk %q", o.State, o.VolumeState)
	}
	e.clock.Advance(3 * doTimeout)
	e.srv.SweepOrders(context.Background())
	if o := e.order(acct, id); o.State != orderDeleted || e.do.dropletCount() != 0 {
		t.Fatalf("after the sweep: order %s, %d droplets", o.State, e.do.dropletCount())
	}
	e.keptDisk(acct, id)
}

// A failed server keeps its disk attached while it exists, and once the
// sweep removes the server the disk is kept on its own. The orphan sweep
// never touches a disk.
func TestFailedServerCleanupKeepsItsDataDisk(t *testing.T) {
	e := newOrderEnv(t)
	b, acct := e.signedInSiteAdmin("buyer@example.test", "192.0.2.81")
	id := b.mustOrder("Team server")
	if rec := e.progress(e.do.tokenOf(t, 0), "installing_hatchyard", true); rec.Code != http.StatusNoContent {
		t.Fatalf("progress: %d", rec.Code)
	}
	e.clock.Advance(time.Hour)
	e.srv.SweepOrders(context.Background())
	if o := e.order(acct, id); o.State != orderFailed || o.VolumeState != volumeWithServer || e.problemOpen(diskKeptKey(id)) {
		t.Fatalf("before the retention time: %s, disk %q", o.State, o.VolumeState)
	}
	e.clock.Advance(defaultFailedRetention)
	e.srv.SweepOrders(context.Background())
	if o := e.order(acct, id); o.State != orderDeleted || e.do.dropletCount() != 0 {
		t.Fatalf("the failed server was not cleaned up: %s, %d droplets", o.State, e.do.dropletCount())
	}
	e.keptDisk(acct, id)

	orphanID := strings.Repeat("ab", 16)
	e.do.mu.Lock()
	e.do.volumes["6e1b2c3d-0000-4000-8000-0000000000aa"] = &Volume{ID: "6e1b2c3d-0000-4000-8000-0000000000aa", Name: volumeName(orphanID), Region: "nyc3", SizeGB: 20}
	e.do.mu.Unlock()
	e.do.addDroplet(orderTag(orphanID))
	e.srv.SweepOrders(context.Background())
	e.clock.Advance(defaultFailedRetention + time.Minute)
	e.srv.SweepOrders(context.Background())
	if _, ok := e.volumeOf(orphanID); !ok {
		t.Fatal("the orphan sweep deleted a disk")
	}
}

// A form order whose create failed, with no server for it, keeps its disk
// on its own at once. One whose server exists (a lost answer) keeps it with
// that server, and raises nothing yet.
func TestFailedFormOrderKeepsItsDataDisk(t *testing.T) {
	e := newOrderEnv(t)
	b, acct := e.signedInSiteAdmin("buyer@example.test", "192.0.2.83")
	e.do.createErr = errors.New("region unavailable")
	id := b.mustOrder("Team server")
	if o := e.order(acct, id); o.State != orderFailed || e.do.dropletCount() != 0 {
		t.Fatalf("order %s, %d droplets", o.State, e.do.dropletCount())
	}
	e.keptDisk(acct, id)

	e.do.mu.Lock()
	e.do.createErr = nil
	e.do.lostAnswer = errors.New("DigitalOcean create droplet: connection reset")
	e.do.mu.Unlock()
	acct2 := e.addAccount("second@example.test", "a long test password", false)
	team2 := teamOf(t, e.testEnv, acct2)
	o2, err := e.srv.placeOrder(context.Background(), orderRequest{TeamID: team2, AccountID: acct2, Email: "second@example.test", Name: "Lost"})
	if err != nil {
		t.Fatal(err)
	}
	e.srv.SweepOrders(context.Background())
	if got := e.anyOrder(o2.ID); got.State != orderFailed || got.VolumeState != volumeWithServer || e.problemOpen(diskKeptKey(o2.ID)) {
		t.Fatalf("lost answer: %s, disk %q", got.State, got.VolumeState)
	}
	if _, ok := e.volumeOf(o2.ID); !ok {
		t.Fatal("the disk of an order whose server exists is gone")
	}
}

// The team's next server, for example after it pays again, takes the disk
// kept from its removed server, by that disk's name, and the problem
// clears. A retry of that order keeps taking the same disk. A release
// before recovery keys takes it whatever its address (recoverykey_test.go
// has the rule with keys).
func TestNextServerReusesTheKeptDisk(t *testing.T) {
	e := newOrderEnv(t)
	e.srv.provision.Version = "v0.3.21"
	acct, team := e.paidBuyer("buyer@example.test")
	first := e.mustPlacePaid(paidReq(acct, team, "buyer@example.test", "cs_test_first"))
	v, ok := e.volumeOf(first.ID)
	if !ok {
		t.Fatal("no disk")
	}
	// The server is removed (deleted on purpose).
	if _, err := e.store.db.Exec(`UPDATE orders SET state = 'deleting' WHERE id = ?`, first.ID); err != nil {
		t.Fatal(err)
	}
	cur := e.anyOrder(first.ID)
	if !e.srv.finishDeleting(context.Background(), &cur) {
		t.Fatal("the server was not removed")
	}
	e.keptDisk(acct, first.ID)

	// The team pays again; the first try of the new order is refused after
	// it took the disk, and the retry takes the same one.
	e.do.mu.Lock()
	e.do.createErr = refusedByDO()
	e.do.mu.Unlock()
	second := e.mustPlacePaid(paidReq(acct, team, "buyer@example.test", "cs_test_second"))
	e.do.mu.Lock()
	e.do.createErr = nil
	e.do.mu.Unlock()
	e.clock.Advance(paidRetryAfter(1))
	e.srv.SweepBilling(context.Background())
	got := e.anyOrder(second.ID)
	if got.State != orderBooting || got.VolumeID != v.ID || got.VolumeName != volumeName(first.ID) {
		t.Fatalf("the next server: %+v", got)
	}
	e.do.mu.Lock()
	made := len(e.do.createdVolumes)
	attached := e.do.created[len(e.do.created)-1].Volumes
	e.do.mu.Unlock()
	if made != 1 || !slices.Equal(attached, []string{v.ID}) || len(e.do.volumeList()) != 1 {
		t.Fatalf("disks made %d, attached %v", made, attached)
	}
	if old := e.anyOrder(first.ID); old.VolumeState != volumeMoved {
		t.Fatalf("the first order's disk is %q", old.VolumeState)
	}
	e.srv.SweepOrders(context.Background())
	if e.problemOpen(diskKeptKey(first.ID)) {
		t.Fatal("the problem stayed open after the disk was taken again")
	}

	// Another team never takes a team's disk.
	acct3, team3 := e.paidBuyer("other@example.test")
	third := e.mustPlacePaid(paidReq(acct3, team3, "other@example.test", "cs_test_other"))
	if e.anyOrder(third.ID).VolumeID == v.ID {
		t.Fatal("another team took the disk")
	}
}

// A form order whose disk could not be made fails like any other create,
// and nothing is made without one.
func TestFormOrderDataDiskErrorFails(t *testing.T) {
	e := newOrderEnv(t)
	b, acct := e.signedInSiteAdmin("buyer@example.test", "192.0.2.82")
	e.do.createVolumeErr = errors.New("region unavailable")
	id := b.mustOrder("Team server")
	if o := e.order(acct, id); o.State != orderFailed || e.do.createdCount() != 0 {
		t.Fatalf("order %s, %d droplets", o.State, e.do.createdCount())
	}
}

// A server pinned to a release before --data-disk gets no disk and no flag.
func TestOlderReleaseGetsNoDataDisk(t *testing.T) {
	e := newOrderEnv(t)
	e.srv.provision.Version = "v0.3.18"
	acct, team := e.paidBuyer("buyer@example.test")
	e.mustPlacePaid(paidReq(acct, team, "buyer@example.test", "cs_test_old"))
	e.do.mu.Lock()
	created := e.do.created[0]
	e.do.mu.Unlock()
	if len(e.do.volumeList()) != 0 || len(created.Volumes) != 0 || strings.Contains(created.UserData, "--data-disk") {
		t.Fatalf("an older release got a data disk: %v", created.Volumes)
	}
}

// forbiddenVolumes is DigitalOcean's answer to a token without the block
// storage scope.
func forbiddenVolumes() error {
	return &doError{op: "list volumes", status: http.StatusForbidden, id: "forbidden", msg: "You are not authorized to perform this operation"}
}

// setAccess sets the fake's answer to the volume access check.
func (e *orderEnv) setAccess(err error) {
	e.do.mu.Lock()
	e.do.accessErr = err
	e.do.mu.Unlock()
}

// accessChecks is how many volume access checks reached the fake.
func (e *orderEnv) accessChecks() int {
	e.do.mu.Lock()
	defer e.do.mu.Unlock()
	return e.do.accessChecks
}

// noAccessProblem is the open problemDiskNoAccess's detail, and whether it
// is open.
func (e *orderEnv) noAccessProblem() (string, bool) {
	e.t.Helper()
	var kind, detail string
	var team sql.NullInt64
	err := e.store.db.QueryRow(`SELECT kind, team_id, detail FROM console_problems WHERE key = ? AND cleared_at IS NULL`, diskNoAccessKey).Scan(&kind, &team, &detail)
	if err != nil {
		return "", false
	}
	if kind != problemDiskNoAccess || team.Valid {
		e.t.Fatalf("problem %q for team %v", kind, team)
	}
	return detail, true
}

// lastCreated is the newest droplet request, checked so its volumes and its
// --data-disk flag agree.
func (e *orderEnv) lastCreated() DropletRequest {
	e.t.Helper()
	e.do.mu.Lock()
	defer e.do.mu.Unlock()
	if len(e.do.created) == 0 {
		e.t.Fatal("no server was created")
	}
	r := e.do.created[len(e.do.created)-1]
	if disk, flag := len(r.Volumes) > 0, strings.Contains(r.UserData, "--data-disk"); disk != flag {
		e.t.Fatalf("volumes %v but --data-disk %t", r.Volumes, flag)
	}
	return r
}

// A token DigitalOcean refuses for block storage gives servers made as
// before data disks: no volume, no --data-disk, and the operators see why.
func TestNoDiskAccessMakesServerWithoutDisk(t *testing.T) {
	e := newOrderEnv(t)
	e.setAccess(forbiddenVolumes())
	acct, team := e.paidBuyer("buyer@example.test")
	o := e.mustPlacePaid(paidReq(acct, team, "buyer@example.test", "cs_test_noaccess"))
	if got := e.anyOrder(o.ID); got.State != orderBooting || got.VolumeID != "" {
		t.Fatalf("paid order: %+v", got)
	}
	if r := e.lastCreated(); len(r.Volumes) != 0 {
		t.Fatalf("paid order volumes %v", r.Volumes)
	}
	b, facct := e.signedInSiteAdmin("form@example.test", "192.0.2.83")
	id := b.mustOrder("Team server")
	if got := e.order(facct, id); got.State == orderFailed || got.VolumeID != "" {
		t.Fatalf("form order: %+v", got)
	}
	if r := e.lastCreated(); len(r.Volumes) != 0 {
		t.Fatalf("form order volumes %v", r.Volumes)
	}
	if len(e.do.volumeList()) != 0 {
		t.Fatal("a volume was made")
	}
	detail, ok := e.noAccessProblem()
	if !ok || !strings.Contains(detail, "block storage read and write scope") {
		t.Fatalf("problem open %t: %s", ok, detail)
	}
	if problemLabels[problemDiskNoAccess] != "New servers get no data disk: the DigitalOcean token cannot use block storage" {
		t.Fatalf("label %q", problemLabels[problemDiskNoAccess])
	}
	// "No access" is kept for diskRecheck: the second order asked nothing.
	if n := e.accessChecks(); n != 1 {
		t.Fatalf("%d access checks", n)
	}
}

// With access, the server gets its disk and the flag, and the check is
// made once.
func TestDiskAccessGivesDiskAndFlag(t *testing.T) {
	e := newOrderEnv(t)
	for i, email := range []string{"a@example.test", "b@example.test"} {
		acct, team := e.paidBuyer(email)
		o := e.mustPlacePaid(paidReq(acct, team, email, "cs_test_access_"+strconv.Itoa(i)))
		v, ok := e.volumeOf(o.ID)
		if r := e.lastCreated(); !ok || !slices.Equal(r.Volumes, []string{v.ID}) {
			t.Fatalf("%s: volumes %v", email, r.Volumes)
		}
	}
	if _, open := e.noAccessProblem(); open || e.accessChecks() != 1 {
		t.Fatalf("problem open %t, %d checks", open, e.accessChecks())
	}
}

// When DigitalOcean does not answer the check, the try is refused like a
// data disk error, and the retry makes the server with its disk.
func TestUnknownDiskAccessRefusesAndRetries(t *testing.T) {
	for _, fail := range []error{errors.New("context deadline exceeded"), &doError{op: "list volumes", status: http.StatusInternalServerError}} {
		e := newOrderEnv(t)
		e.setAccess(fail)
		acct, team := e.paidBuyer("buyer@example.test")
		o := e.mustPlacePaid(paidReq(acct, team, "buyer@example.test", "cs_test_unknown"))
		got := e.anyOrder(o.ID)
		if got.State != orderCreating || got.CreateAttempts != 1 || got.LastCreateOutcome != outcomeRefused || e.do.createdCount() != 0 {
			t.Fatalf("%v: after the try: %+v, %d droplets", fail, got, e.do.createdCount())
		}
		if _, open := e.noAccessProblem(); open {
			t.Fatalf("%v: an unknown answer opened the problem", fail)
		}
		e.setAccess(nil)
		e.clock.Advance(paidRetryAfter(1))
		e.srv.SweepBilling(context.Background())
		v, ok := e.volumeOf(o.ID)
		if got := e.anyOrder(o.ID); !ok || got.State != orderBooting || !slices.Equal(e.lastCreated().Volumes, []string{v.ID}) {
			t.Fatalf("%v: after the retry: %+v", fail, got)
		}
		// A form order fails, as with any data disk error.
		e.setAccess(fail)
		e.srv.diskAccess = diskAccessState{}
		b, facct := e.signedInSiteAdmin("form@example.test", "192.0.2.84")
		id := b.mustOrder("Team server")
		if got := e.order(facct, id); got.State != orderFailed || e.do.createdCount() != 1 {
			t.Fatalf("%v: form order %s, %d droplets", fail, got.State, e.do.createdCount())
		}
	}
}

// Once the scope is added, the next check (after diskRecheck, from the
// sweep) clears the problem and new servers get their disk again, with no
// restart.
func TestDiskAccessAddedLaterTurnsDisksOn(t *testing.T) {
	e := newOrderEnv(t)
	ctx := context.Background()
	e.setAccess(forbiddenVolumes())
	e.srv.SweepOrders(ctx) // the startup check
	if _, open := e.noAccessProblem(); !open {
		t.Fatal("no problem after a refused check")
	}
	e.setAccess(nil)
	// Within diskRecheck the refusal is kept.
	e.clock.Advance(diskRecheck - time.Minute)
	e.srv.SweepOrders(ctx)
	acct, team := e.paidBuyer("a@example.test")
	e.mustPlacePaid(paidReq(acct, team, "a@example.test", "cs_test_later_a"))
	if r := e.lastCreated(); len(r.Volumes) != 0 {
		t.Fatalf("volumes %v before the recheck", r.Volumes)
	}
	if _, open := e.noAccessProblem(); !open || e.accessChecks() != 1 {
		t.Fatalf("problem open %t, %d checks", open, e.accessChecks())
	}
	e.clock.Advance(2 * time.Minute)
	e.srv.SweepOrders(ctx)
	if _, open := e.noAccessProblem(); open {
		t.Fatal("the problem is still open with access")
	}
	acct, team = e.paidBuyer("b@example.test")
	o := e.mustPlacePaid(paidReq(acct, team, "b@example.test", "cs_test_later_b"))
	v, ok := e.volumeOf(o.ID)
	if r := e.lastCreated(); !ok || !slices.Equal(r.Volumes, []string{v.ID}) {
		t.Fatalf("volumes %v after access", r.Volumes)
	}
	// Access is kept: later sweeps ask nothing.
	n := e.accessChecks()
	e.clock.Advance(time.Hour)
	e.srv.SweepOrders(ctx)
	if e.accessChecks() != n {
		t.Fatal("access was checked again")
	}
}

// A scope taken away after the check refuses that try, opens the problem,
// and the retry makes the server without a disk.
func TestDiskAccessTakenAwayTurnsDisksOff(t *testing.T) {
	e := newOrderEnv(t)
	acct, team := e.paidBuyer("buyer@example.test")
	e.srv.SweepOrders(context.Background()) // access
	e.do.mu.Lock()
	e.do.createVolumeErr = forbiddenVolumes()
	e.do.mu.Unlock()
	o := e.mustPlacePaid(paidReq(acct, team, "buyer@example.test", "cs_test_taken"))
	if got := e.anyOrder(o.ID); got.State != orderCreating || e.do.createdCount() != 0 {
		t.Fatalf("after the refused disk: %+v", got)
	}
	if _, open := e.noAccessProblem(); !open {
		t.Fatal("no problem after the refused disk")
	}
	e.clock.Advance(paidRetryAfter(1))
	e.srv.SweepBilling(context.Background())
	if got := e.anyOrder(o.ID); got.State != orderBooting || len(e.lastCreated().Volumes) != 0 {
		t.Fatalf("after the retry: %+v", got)
	}
}

// A token that lists and creates volumes but may not attach them
// (block_storage_action:create) has its droplet create refused: that try
// is refused, disks turn off, and the retry makes the server without one.
// A 403 for another reason leaves disks on.
func TestAttachRefusedTurnsDisksOff(t *testing.T) {
	e := newOrderEnv(t)
	acct, team := e.paidBuyer("buyer@example.test")
	e.srv.SweepOrders(context.Background()) // access
	e.do.mu.Lock()
	e.do.createErr = &doError{op: "create droplet", status: http.StatusForbidden, msg: "You are missing the required permission block_storage_action:create."}
	e.do.mu.Unlock()
	o := e.mustPlacePaid(paidReq(acct, team, "buyer@example.test", "cs_test_attach"))
	if got := e.anyOrder(o.ID); got.State != orderCreating || e.do.createdCount() != 0 {
		t.Fatalf("after the refused create: %+v", got)
	}
	if _, open := e.noAccessProblem(); !open {
		t.Fatal("no problem after the refused attach")
	}
	e.do.mu.Lock()
	e.do.createErr = nil
	e.do.mu.Unlock()
	e.clock.Advance(paidRetryAfter(1))
	e.srv.SweepBilling(context.Background())
	if got := e.anyOrder(o.ID); got.State != orderBooting || len(e.lastCreated().Volumes) != 0 {
		t.Fatalf("after the retry: %+v, volumes %v", got, e.lastCreated().Volumes)
	}

	e2 := newOrderEnv(t)
	acct, team = e2.paidBuyer("other@example.test")
	e2.srv.SweepOrders(context.Background())
	e2.do.mu.Lock()
	e2.do.createErr = &doError{op: "create droplet", status: http.StatusForbidden, msg: "You are missing the required permission droplet:create."}
	e2.do.mu.Unlock()
	e2.mustPlacePaid(paidReq(acct, team, "other@example.test", "cs_test_other403"))
	if _, open := e2.noAccessProblem(); open {
		t.Fatal("a 403 for another permission turned disks off")
	}
}

// The volume list and the --data-disk flag agree for every answer and
// release.
func TestDataDiskFlagMatchesVolumes(t *testing.T) {
	for _, version := range []string{"v0.3.18", "v0.3.19", "v1.2.3"} {
		for _, access := range []error{nil, forbiddenVolumes(), &doError{op: "list volumes", status: http.StatusUnauthorized}} {
			e := newOrderEnv(t)
			e.srv.provision.Version = version
			e.setAccess(access)
			acct, team := e.paidBuyer("buyer@example.test")
			e.mustPlacePaid(paidReq(acct, team, "buyer@example.test", "cs_test_agree"))
			r := e.lastCreated()
			if want := access == nil && version != "v0.3.18"; (len(r.Volumes) > 0) != want {
				t.Errorf("%s, %v: volumes %v", version, access, r.Volumes)
			}
		}
	}
}
