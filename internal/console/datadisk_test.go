package console

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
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
		if got := e.anyOrder(o.ID); got.VolumeID != v.ID || got.VolumeState != volumeKept {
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

// A server deleted on purpose takes its data disk with it.
func TestOrderDeleteRemovesItsDataDisk(t *testing.T) {
	e := newOrderEnv(t)
	b, acct := e.signedInSiteAdmin("buyer@example.test", "192.0.2.78")
	id := b.mustOrder("Team server")
	if _, ok := e.volumeOf(id); !ok {
		t.Fatal("the form order has no data disk")
	}
	e.do.mu.Lock()
	ud := e.do.created[0].UserData
	e.do.mu.Unlock()
	if !strings.Contains(ud, "--data-disk auto ") {
		t.Error("the form order's install does not take the data disk")
	}
	if rec := e.register(e.do.tokenOf(t, 0), e.gw.URL(), gwKeyA); rec.Code != http.StatusOK {
		t.Fatalf("register: %d", rec.Code)
	}
	csrf := b.csrf("/servers/" + id + "/delete")
	if rec := b.do("POST", "/servers/"+id+"/delete", url.Values{"csrf": {csrf}, "confirm": {"Team server"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("delete: %d", rec.Code)
	}
	if _, ok := e.volumeOf(id); ok || len(e.do.deletedVolumes) != 1 {
		t.Fatalf("the data disk is still there; deleted %v", e.do.deletedVolumes)
	}
	if o := e.order(acct, id); o.State != orderDeleted || o.VolumeState != volumeDeleted {
		t.Fatalf("order %s, disk %q", o.State, o.VolumeState)
	}
}

// A disk still attached right after the delete (DigitalOcean is still
// removing the droplet) is deleted by the sweep.
func TestOrderDeleteLeavesAnAttachedDiskToTheSweep(t *testing.T) {
	e := newOrderEnv(t)
	b, acct := e.signedInSiteAdmin("buyer@example.test", "192.0.2.79")
	id := b.mustOrder("Team server")
	if rec := e.register(e.do.tokenOf(t, 0), e.gw.URL(), gwKeyA); rec.Code != http.StatusOK {
		t.Fatalf("register: %d", rec.Code)
	}
	e.srv.provision.DO = &slowDetachDO{fakeDO: e.do}
	csrf := b.csrf("/servers/" + id + "/delete")
	if rec := b.do("POST", "/servers/"+id+"/delete", url.Values{"csrf": {csrf}, "confirm": {"Team server"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("delete: %d", rec.Code)
	}
	if _, ok := e.volumeOf(id); !ok {
		t.Fatal("the disk went though it was still attached")
	}
	if o := e.order(acct, id); o.State != orderDeleted || o.VolumeState != volumeDelete {
		t.Fatalf("order %s, disk %q", o.State, o.VolumeState)
	}
	e.srv.provision.DO = e.do
	e.srv.SweepOrders(context.Background())
	if _, ok := e.volumeOf(id); ok {
		t.Fatal("the sweep did not delete the disk")
	}
	if o := e.order(acct, id); o.VolumeState != volumeDeleted {
		t.Fatalf("disk %q", o.VolumeState)
	}
}

// slowDetachDO is a DigitalOcean whose deleted droplets keep their volumes
// attached for a while, so a volume delete right after is refused.
type slowDetachDO struct{ *fakeDO }

func (s *slowDetachDO) DeleteVolume(context.Context, Volume) error {
	return &doError{op: "delete volume", status: http.StatusConflict, msg: "the volume is attached"}
}

// A delete asked for while the droplet was being made (deleting) takes the
// disk too.
func TestDeletingOrderRemovesItsDataDisk(t *testing.T) {
	e := newOrderEnv(t)
	b, acct := e.signedInSiteAdmin("buyer@example.test", "192.0.2.80")
	e.do.createErr = errors.New("region unavailable")
	id := b.mustOrder("Team server")
	// Put the order back to creating, as if DigitalOcean were still at it.
	if _, err := e.store.db.Exec(`UPDATE orders SET state = 'creating', failed_at = NULL WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	csrf := b.csrf("/servers/" + id + "/delete")
	if rec := b.do("POST", "/servers/"+id+"/delete", url.Values{"csrf": {csrf}, "confirm": {"Team server"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("delete: %d", rec.Code)
	}
	if o := e.order(acct, id); o.State != orderDeleting || o.VolumeState != volumeDelete {
		t.Fatalf("order %s, disk %q", o.State, o.VolumeState)
	}
	e.clock.Advance(3 * doTimeout)
	e.srv.SweepOrders(context.Background())
	if o := e.order(acct, id); o.State != orderDeleted || o.VolumeState != volumeDeleted {
		t.Fatalf("after the sweep: order %s, disk %q", o.State, o.VolumeState)
	}
	if _, ok := e.volumeOf(id); ok {
		t.Fatal("the disk is still there")
	}
}

// The clean-up of a failed server deletes its droplet and keeps its disk,
// and so does the orphan sweep.
func TestFailedServerCleanupKeepsItsDataDisk(t *testing.T) {
	e := newOrderEnv(t)
	b, acct := e.signedInSiteAdmin("buyer@example.test", "192.0.2.81")
	id := b.mustOrder("Team server")
	if rec := e.progress(e.do.tokenOf(t, 0), "installing_hatchyard", true); rec.Code != http.StatusNoContent {
		t.Fatalf("progress: %d", rec.Code)
	}
	if o := e.order(acct, id); o.State != orderFailed {
		t.Fatalf("order %s", o.State)
	}
	e.clock.Advance(defaultFailedRetention + time.Minute)
	e.srv.SweepOrders(context.Background())
	o := e.order(acct, id)
	if o.State != orderDeleted || e.do.dropletCount() != 0 {
		t.Fatalf("the failed server was not cleaned up: %s, %d droplets", o.State, e.do.dropletCount())
	}
	if _, ok := e.volumeOf(id); !ok || len(e.do.deletedVolumes) != 0 || o.VolumeState != volumeKept {
		t.Fatalf("the clean-up deleted the disk: %q, deleted %v", o.VolumeState, e.do.deletedVolumes)
	}
	// Later sweeps keep it too.
	e.clock.Advance(defaultFailedRetention)
	e.srv.SweepOrders(context.Background())
	if _, ok := e.volumeOf(id); !ok {
		t.Fatal("a later sweep deleted the disk")
	}

	// An orphan droplet's sweep keeps the disk of the order it was made
	// for.
	orphanID := strings.Repeat("ab", 16)
	e.do.mu.Lock()
	e.do.volumes["6e1b2c3d-0000-4000-8000-0000000000aa"] = &Volume{ID: "6e1b2c3d-0000-4000-8000-0000000000aa", Name: volumeName(orphanID), Region: "nyc3", SizeGB: 20}
	e.do.mu.Unlock()
	e.do.addDroplet(orderTag(orphanID))
	e.srv.SweepOrders(context.Background())
	e.clock.Advance(defaultFailedRetention + time.Minute)
	e.srv.SweepOrders(context.Background())
	if _, ok := e.volumeOf(orphanID); !ok || len(e.do.deletedVolumes) != 0 {
		t.Fatalf("the orphan sweep deleted a disk: %v", e.do.deletedVolumes)
	}
}

// A form order whose disk could not be made fails like any other create,
// keeps whatever disk there is, and nothing is made without one.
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
