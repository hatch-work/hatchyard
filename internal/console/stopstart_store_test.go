package console

import (
	"errors"
	"net/http"
	"testing"
	"time"
)

// keyedVersion is the first release that keeps a recovery key, and so the
// first whose server can be stopped and started again.
const keyedVersion = "v0.3.22"

// setGatewayVersion makes the fake gateway report release v.
func (e *orderEnv) setGatewayVersion(v string) {
	e.gw.mu.Lock()
	e.gw.info.Version = v
	e.gw.mu.Unlock()
}

// readyKeyedServer orders a server through the form on a console pinned to
// keyedVersion, names it and registers it, so it is ready with a data disk,
// a recovery key and its DNS records. It returns the ordering site admin's
// browser (a team admin too), the account and the order.
func (e *orderEnv) readyKeyedServer() (*browser, int64, Order) {
	t := e.t
	t.Helper()
	e.srv.provision.Version = keyedVersion
	e.setGatewayVersion(keyedVersion)
	b, acct := e.signedInSiteAdmin("buyer@example.test", "192.0.2.90")
	id := b.mustOrder("Team server")
	tok := e.do.tokenOf(t, 0)
	if rec := e.progress(tok, "naming", false); rec.Code != http.StatusOK {
		t.Fatalf("naming: %d %s", rec.Code, rec.Body.String())
	}
	if rec := e.register(tok, e.gw.URL(), gwKeyA); rec.Code != http.StatusOK {
		t.Fatalf("register: %d %s", rec.Code, rec.Body.String())
	}
	o := e.order(acct, id)
	if o.State != orderReady || o.VolumeID == "" || o.VolumeState != volumeWithServer || o.InstallRow == "" {
		t.Fatalf("not a ready server with a disk: %+v", o)
	}
	if _, err := e.store.OrderRecoveryKey(id); err != nil {
		t.Fatalf("no recovery key: %v", err)
	}
	if len(e.storedRecords(id)) != 2 {
		t.Fatalf("records: %v", e.storedRecords(id))
	}
	return b, acct, o
}

// The order's stop and start columns round-trip, and each step changes
// the order only from the state it expects, once.
func TestStopStartStoreSteps(t *testing.T) {
	e := newOrderEnv(t)
	_, acct, o := e.readyKeyedServer()
	at := e.clock.Now()

	if err := e.store.MarkStopped(o.ID, "req1", at); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a ready order was marked stopped: %v", err)
	}
	if err := e.store.StartStopping(o.ID, "req1", keyedVersion, at); err != nil {
		t.Fatal(err)
	}
	if err := e.store.StartStopping(o.ID, "req2", keyedVersion, at); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a second stop was recorded: %v", err)
	}
	got := e.order(acct, o.ID)
	if got.State != orderStopping || got.ParkRequestID != "req1" || got.ParkRequestedAt == nil || !got.ParkRequestedAt.Equal(at) ||
		got.ParkReportedAt != nil || got.StoppedVersion != keyedVersion {
		t.Fatalf("stopping: %+v", got)
	}
	if byReq, err := e.store.OrderByParkRequest("req1"); err != nil || byReq.ID != o.ID {
		t.Fatalf("by request: %v %v", byReq.ID, err)
	}
	if _, err := e.store.OrderByParkRequest(""); !errors.Is(err, ErrNotFound) {
		t.Fatal("an empty request id found an order")
	}
	if err := e.store.MarkParkSafe(o.ID, "other", at); !errors.Is(err, ErrNotFound) {
		t.Fatal("another request's report was recorded")
	}
	if err := e.store.MarkStopped(o.ID, "req1", at); !errors.Is(err, ErrNotFound) {
		t.Fatal("stopped before a safe report")
	}
	later := at.Add(time.Minute)
	if err := e.store.MarkParkSafe(o.ID, "req1", later); err != nil {
		t.Fatal(err)
	}
	if err := e.store.MarkParkSafe(o.ID, "req1", later); !errors.Is(err, ErrNotFound) {
		t.Fatal("the same report was recorded twice")
	}
	if err := e.store.MarkStopped(o.ID, "other", at); !errors.Is(err, ErrNotFound) {
		t.Fatal("another request's report stopped the order")
	}
	if err := e.store.MarkStopped(o.ID, "req1", later); err != nil {
		t.Fatal(err)
	}
	if err := e.store.MarkStopped(o.ID, "req1", later); !errors.Is(err, ErrNotFound) {
		t.Fatal("the same report was handled twice")
	}
	got = e.order(acct, o.ID)
	if got.State != orderStopped || got.StoppedAt == nil || got.ParkReportedAt == nil || got.DropletID != 0 ||
		got.VolumeState != volumeKept || got.VolumeDetachedAt == nil || !got.VolumeDetachedAt.Equal(later) || got.InstallRow != o.InstallRow {
		t.Fatalf("stopped: %+v", got)
	}
	if !got.holdsServer() {
		t.Fatal("a stopped order holds no server")
	}

	if err := e.store.StartRestart(o.ID, "hash1", later.Add(orderTokenTTL), later); err != nil {
		t.Fatal(err)
	}
	if err := e.store.StartRestart(o.ID, "hash2", later.Add(orderTokenTTL), later); !errors.Is(err, ErrNotFound) {
		t.Fatal("a start was recorded twice")
	}
	got = e.order(acct, o.ID)
	if got.State != orderCreating || !got.Restarting || got.TokenHash != "hash1" || got.ParkRequestID != "" || got.ParkReportedAt != nil ||
		got.VolumeState != volumeWithServer || got.VolumeDetachedAt != nil {
		t.Fatalf("restarting: %+v", got)
	}
	if err := e.store.ReturnToStopped(o.ID, later); err != nil {
		t.Fatal(err)
	}
	got = e.order(acct, o.ID)
	if got.State != orderStopped || got.Restarting || got.TokenHash != "" || got.VolumeState != volumeKept {
		t.Fatalf("back to stopped: %+v", got)
	}
}

// A failed park that left the server running puts the order back to
// ready; one that left it stopped keeps it stopping. Either is recorded
// once.
func TestStopStoreFailedReports(t *testing.T) {
	e := newOrderEnv(t)
	_, acct, o := e.readyKeyedServer()
	at := e.clock.Now()
	if err := e.store.StartStopping(o.ID, "req1", keyedVersion, at); err != nil {
		t.Fatal(err)
	}
	if err := e.store.ParkFailedRunning(o.ID, "req1", at); err != nil {
		t.Fatal(err)
	}
	if got := e.order(acct, o.ID); got.State != orderReady {
		t.Fatalf("after a failed park: %s", got.State)
	}
	if err := e.store.ParkFailedRunning(o.ID, "req1", at); !errors.Is(err, ErrNotFound) {
		t.Fatal("a failed park was recorded twice")
	}
	if err := e.store.StartStopping(o.ID, "req2", keyedVersion, at); err != nil {
		t.Fatal(err)
	}
	if err := e.store.ParkFailedStopped(o.ID, "req2", at); err != nil {
		t.Fatal(err)
	}
	if got := e.order(acct, o.ID); got.State != orderStopping || got.ParkReportedAt == nil {
		t.Fatalf("after a park stopped part way: %+v", got)
	}
	if err := e.store.ParkFailedStopped(o.ID, "req2", at); !errors.Is(err, ErrNotFound) {
		t.Fatal("a park stopped part way was recorded twice")
	}
}

// A stopped server's kept disk is never handed to another order of the
// team, and the order holds its server for billing.
func TestStoppedDiskNotTakenByAnotherOrder(t *testing.T) {
	e := newOrderEnv(t)
	_, _, o := e.readyKeyedServer()
	at := e.clock.Now()
	if err := e.store.StartStopping(o.ID, "req1", keyedVersion, at); err != nil {
		t.Fatal(err)
	}
	if err := e.store.MarkParkSafe(o.ID, "req1", at); err != nil {
		t.Fatal(err)
	}
	if err := e.store.MarkStopped(o.ID, "req1", at); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.TeamKeptVolume(o.TeamID, o.Region, "", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the stopped server's disk is offered to another order: %v", err)
	}
	parked, err := e.store.ParkedInstalls()
	if err != nil || !parked[o.InstallRow] {
		t.Fatalf("parked installs: %v %v", parked, err)
	}
}
