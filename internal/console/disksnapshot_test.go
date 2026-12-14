package console

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

// --- the fake DigitalOcean's snapshots ---

func (f *fakeDO) CreateVolumeSnapshot(_ context.Context, volumeID, name string, tags []string) (VolumeSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.snapshotErr != nil {
		return VolumeSnapshot{}, f.snapshotErr
	}
	v, ok := f.volumes[volumeID]
	if !ok {
		return VolumeSnapshot{}, fmt.Errorf("%w: no such volume", errDropletGone)
	}
	f.nextSnapshot++
	sn := &VolumeSnapshot{ID: fmt.Sprintf("5a000000-0000-4000-8000-%012d", f.nextSnapshot), Name: name, ResourceID: v.ID, ResourceType: "volume",
		Regions: []string{v.Region}, MinDiskSize: v.SizeGB, Tags: slices.Clone(tags)}
	if !f.snapshotsPending {
		sn.SizeGB = 1.5
	}
	f.snapshots[sn.ID] = sn
	f.createdSnapshots = append(f.createdSnapshots, sn.ID)
	if f.lostSnapshotAnswer != nil {
		return VolumeSnapshot{}, f.lostSnapshotAnswer
	}
	return *sn, nil
}

func (f *fakeDO) VolumeSnapshots(_ context.Context, volumeID string) ([]VolumeSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.snapshotErr != nil {
		return nil, f.snapshotErr
	}
	var out []VolumeSnapshot
	for _, sn := range f.snapshots {
		if sn.ResourceID == volumeID {
			out = append(out, *sn)
		}
	}
	return out, nil
}

func (f *fakeDO) VolumeSnapshot(_ context.Context, id string) (VolumeSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.snapshotErr != nil {
		return VolumeSnapshot{}, f.snapshotErr
	}
	if f.readSnapshotErr != nil {
		return VolumeSnapshot{}, f.readSnapshotErr
	}
	sn, ok := f.snapshots[id]
	if !ok {
		return VolumeSnapshot{}, fmt.Errorf("%w: no such snapshot", errDropletGone)
	}
	return *sn, nil
}

func (f *fakeDO) DeleteVolumeSnapshot(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.snapshotErr != nil {
		return f.snapshotErr
	}
	delete(f.snapshots, id)
	f.deletedSnapshots = append(f.deletedSnapshots, id)
	return nil
}

func (f *fakeDO) CreateVolumeFromSnapshot(_ context.Context, r VolumeRequest, snapshotID string) (Volume, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.restoreErr != nil {
		return Volume{}, f.restoreErr
	}
	sn, ok := f.snapshots[snapshotID]
	if !ok {
		return Volume{}, &doError{op: "create volume", status: 404, msg: "no such snapshot"}
	}
	if r.SizeGB < sn.MinDiskSize {
		return Volume{}, &doError{op: "create volume", status: 422, msg: "smaller than the snapshot"}
	}
	for _, v := range f.volumes {
		if v.Name == r.Name && v.Region == r.Region {
			return Volume{}, &doError{op: "create volume", status: 409, msg: "a volume with that name already exists"}
		}
	}
	f.nextVolume++
	f.restores = append(f.restores, r)
	v := &Volume{ID: fmt.Sprintf("6b000000-0000-4000-8000-%012d", f.nextVolume), Name: r.Name, Region: r.Region, SizeGB: r.SizeGB}
	f.volumes[v.ID] = v
	if f.lostRestoreAnswer != nil {
		return Volume{}, f.lostRestoreAnswer
	}
	return *v, nil
}

func (f *fakeDO) DeleteArchivedVolume(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.snapshotErr != nil {
		return f.snapshotErr
	}
	if f.deleteVolumeErr != nil {
		return f.deleteVolumeErr
	}
	v, ok := f.volumes[id]
	if !ok {
		return nil
	}
	if len(v.DropletIDs) > 0 {
		return &doError{op: "delete volume", status: 409, msg: "attached"}
	}
	delete(f.volumes, id)
	f.deletedVolumes = append(f.deletedVolumes, id)
	return nil
}

// finishSnapshots finishes every unfinished snapshot.
func (f *fakeDO) finishSnapshots() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, sn := range f.snapshots {
		if sn.SizeGB == 0 {
			sn.SizeGB = 1.5
		}
	}
}

func (f *fakeDO) set(fn func(f *fakeDO)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func (f *fakeDO) snapshotIDs() (made, deleted []string, live int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.createdSnapshots), slices.Clone(f.deletedSnapshots), len(f.snapshots)
}

func (f *fakeDO) hasSnapshot(id string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.snapshots[id]
	return ok
}

func (f *fakeDO) hasVolume(id string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.volumes[id]
	return ok
}

// openProblems counts the open problems of kind.
func (e *orderEnv) openProblems(kind string) int {
	e.t.Helper()
	var n int
	if err := e.store.db.QueryRow(`SELECT count(*) FROM console_problems WHERE kind = ? AND cleared_at IS NULL`, kind).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

// stoppedFor makes order id look stopped, its disk kept, for d.
func (e *orderEnv) stoppedFor(acct int64, id string, d time.Duration) Order {
	e.t.Helper()
	at := ts(e.clock.Now().Add(-d))
	if _, err := e.store.db.Exec(`UPDATE orders SET stopped_at = ?, volume_detached_at = ? WHERE id = ?`, at, at, id); err != nil {
		e.t.Fatal(err)
	}
	return e.order(acct, id)
}

// longStoppedServer is stoppedServer, stopped for snapshotAfterStopped, so
// its disk is due to be archived.
func (e *orderEnv) longStoppedServer() (*browser, int64, Order) {
	e.t.Helper()
	b, acct, o := e.stoppedServer()
	return b, acct, e.stoppedFor(acct, o.ID, snapshotAfterStopped)
}

// archivedServer is longStoppedServer, then sweeps until its disk is
// archived.
func (e *orderEnv) archivedServer() (*browser, int64, Order) {
	t := e.t
	t.Helper()
	b, acct, o := e.longStoppedServer()
	e.sweep()
	e.sweep()
	got := e.order(acct, o.ID)
	if got.VolumeState != volumeArchived || got.SnapshotID == "" {
		t.Fatalf("not archived: %+v", got)
	}
	return b, acct, got
}

// --- archiving a stopped server's disk ---

// The sweep makes one snapshot of a stopped server's disk, named and
// tagged for its order, and keeps the disk while the snapshot is not
// finished, or finished for another size. Only a finished one lets it
// delete the disk; the order is archived, keeping the size to restore to.
func TestStoppedDiskArchivedOnceSnapshotFinished(t *testing.T) {
	e := newOrderEnv(t)
	e.do.set(func(f *fakeDO) { f.snapshotsPending = true })
	b, acct, o := e.longStoppedServer()
	vol := o.VolumeID
	for range 3 {
		e.sweep()
	}
	made, _, _ := e.do.snapshotIDs()
	if len(made) != 1 {
		t.Fatalf("%d snapshots made", len(made))
	}
	sn, _ := e.do.VolumeSnapshot(context.Background(), made[0])
	if sn.ResourceID != vol || !strings.HasPrefix(sn.Name, snapshotNamePrefix+strings.ToLower(o.ID[:12])+"-") ||
		!slices.Equal(sn.Tags, []string{orderTag(o.ID)}) {
		t.Fatalf("snapshot: %+v", sn)
	}
	if got := e.order(acct, o.ID); got.VolumeState != volumeKept || got.VolumeID != vol || !e.do.hasVolume(vol) {
		t.Fatalf("the disk went before the snapshot finished: %+v", got)
	}
	// Finished for another size is not finished.
	e.do.set(func(f *fakeDO) { f.snapshots[made[0]].SizeGB, f.snapshots[made[0]].MinDiskSize = 1.5, 5 })
	e.sweep()
	if !e.do.hasVolume(vol) {
		t.Fatal("the disk was deleted for a snapshot of another size")
	}
	e.do.set(func(f *fakeDO) { f.snapshots[made[0]].MinDiskSize = o.VolumeGB })
	e.sweep()
	got := e.order(acct, o.ID)
	if e.do.hasVolume(vol) || got.VolumeState != volumeArchived || got.VolumeID != "" || got.SnapshotID != made[0] ||
		got.VolumeGB != o.VolumeGB || got.VolumeName != o.VolumeName || got.DiskArchivedAt == nil || got.SnapshotUsedGB != 1.5 {
		t.Fatalf("after the snapshot finished: %+v", got)
	}
	if e.auditCount("order_disk_archived", "order "+o.ID+" volume "+vol+" snapshot "+made[0]) != 1 {
		t.Error("the archive was not audited")
	}
	// More sweeps change nothing.
	e.sweep()
	if m, d, _ := e.do.snapshotIDs(); len(m) != 1 || len(d) != 0 {
		t.Fatalf("made %v, deleted %v", m, d)
	}
	// The customer reads the same Stopped and can start it.
	page := settingsOf(t, b, o.InstallRow)
	if !strings.Contains(page, "Stopped") || !strings.Contains(page, `href="/installs/`+o.InstallRow+`/start"`) {
		t.Fatal("the archived server is not Stopped with its Start button")
	}
	for _, w := range []string{"snapshot", "archived", "volume"} {
		if strings.Contains(strings.ToLower(page), w) {
			t.Errorf("the customer reads %q", w)
		}
	}
	// A site admin reads the disk's state and the snapshot.
	if rec := b.do("GET", "/servers/"+o.ID, nil); !strings.Contains(rec.Body.String(), "archived (1.5 GB used)") || !strings.Contains(rec.Body.String(), made[0]) {
		t.Fatalf("admin order page: %s", rec.Body.String())
	}
}

// A sweep that made the snapshot but could not record it (an answer lost
// on the way back) makes no second one: the next sweep finds it on the
// disk by its name.
func TestSnapshotLostAnswerMakesNoSecond(t *testing.T) {
	e := newOrderEnv(t)
	_, acct, o := e.longStoppedServer()
	e.do.set(func(f *fakeDO) { f.lostSnapshotAnswer = &doError{op: "create snapshot", status: 500} })
	e.sweep()
	e.do.set(func(f *fakeDO) { f.lostSnapshotAnswer = nil })
	e.sweep()
	e.sweep()
	made, _, _ := e.do.snapshotIDs()
	if len(made) != 1 {
		t.Fatalf("%d snapshots made", len(made))
	}
	if got := e.order(acct, o.ID); got.VolumeState != volumeArchived || got.SnapshotID != made[0] {
		t.Fatalf("order: %+v", got)
	}
}

// A snapshot from before the disk was last kept is never taken for this
// stop's, even unrecorded and named for the order.
func TestSnapshotFromEarlierStopNotAdopted(t *testing.T) {
	e := newOrderEnv(t)
	_, acct, o := e.longStoppedServer()
	old := snapshotName(o.ID, o.VolumeDetachedAt.Add(-time.Hour))
	e.do.CreateVolumeSnapshot(context.Background(), o.VolumeID, old, nil)
	e.sweep()
	made, _, _ := e.do.snapshotIDs()
	if len(made) != 2 {
		t.Fatalf("%d snapshots made", len(made))
	}
	e.sweep()
	if got := e.order(acct, o.ID); got.SnapshotID != made[1] {
		t.Fatalf("the archive is the old snapshot: %+v", got)
	}
}

// A snapshot that fails or never finishes keeps the disk: the operators
// are told, and the sweep keeps trying; once it finishes, the problem
// clears.
func TestSnapshotFailsOrNeverFinishesKeepsDisk(t *testing.T) {
	e := newOrderEnv(t)
	_, acct, o := e.longStoppedServer()
	e.do.set(func(f *fakeDO) { f.snapshotErr = &doError{op: "create snapshot", status: 500, msg: "boom"} })
	e.sweep()
	if !e.do.hasVolume(o.VolumeID) || !e.problemOpen(diskArchiveKey(o.ID)) {
		t.Fatal("an error deleted the disk or told nobody")
	}
	e.do.set(func(f *fakeDO) { f.snapshotErr, f.snapshotsPending = nil, true })
	e.sweep()
	e.sweep()
	if !e.do.hasVolume(o.VolumeID) {
		t.Fatal("an unfinished snapshot deleted the disk")
	}
	e.clock.Advance(snapshotGiveUpAfter + time.Minute)
	e.sweep()
	var detail string
	e.store.db.QueryRow(`SELECT detail FROM console_problems WHERE key = ? AND cleared_at IS NULL`, diskArchiveKey(o.ID)).Scan(&detail)
	if !strings.Contains(detail, "not finished") || !e.do.hasVolume(o.VolumeID) || e.order(acct, o.ID).VolumeState != volumeKept {
		t.Fatalf("after 24 hours: %q", detail)
	}
	if problemLabel(problemDiskArchive) == "" || strings.HasPrefix(problemLabel(problemDiskArchive), "Other problem") {
		t.Error("no label")
	}
	e.do.finishSnapshots()
	e.sweep()
	if got := e.order(acct, o.ID); got.VolumeState != volumeArchived || e.problemOpen(diskArchiveKey(o.ID)) {
		t.Fatalf("after it finished: %+v", got)
	}
}

// A token without snapshot scope keeps the disk, opens one problem for the
// operators, and the customer reads nothing new.
func TestSnapshotNoScopeKeepsDisk(t *testing.T) {
	e := newOrderEnv(t)
	b, acct, o := e.longStoppedServer()
	e.do.set(func(f *fakeDO) {
		f.snapshotErr = &doError{op: "create snapshot", status: 403, msg: "missing block_storage_snapshot:create"}
	})
	for range 3 {
		e.sweep()
	}
	if !e.do.hasVolume(o.VolumeID) || e.order(acct, o.ID).VolumeState != volumeKept {
		t.Fatal("the disk is gone")
	}
	if n := e.openProblems(problemSnapshotNoAccess); n != 1 || e.problemOpen(diskArchiveKey(o.ID)) {
		t.Fatalf("%d no-access problems, order problem %t", n, e.problemOpen(diskArchiveKey(o.ID)))
	}
	if page := settingsOf(t, b, o.InstallRow); !strings.Contains(page, htmlText(lineStoppedServer)) {
		t.Error("the customer reads something new")
	}
	e.do.set(func(f *fakeDO) { f.snapshotErr = nil })
	e.sweep()
	if e.openProblems(problemSnapshotNoAccess) != 0 {
		t.Fatal("the no-access problem stays open once the scope is there")
	}
}

// --- starting from an archive ---

// Start on an archived server makes its disk again from the snapshot, with
// the same name, size, region and tag, and the new server gets it. The
// snapshot is kept as a spare copy for 7 days after the server is running
// again, then deleted.
func TestStartFromArchivedDisk(t *testing.T) {
	e := newOrderEnv(t)
	b, acct, o := e.archivedServer()
	if rec := startServer(t, b, o.InstallRow); rec.Code != http.StatusSeeOther {
		t.Fatalf("start: %d %s", rec.Code, rec.Body.String())
	}
	e.do.mu.Lock()
	restores := slices.Clone(e.do.restores)
	e.do.mu.Unlock()
	if len(restores) != 1 {
		t.Fatalf("%d restores", len(restores))
	}
	r := restores[0]
	if r.Name != o.VolumeName || r.Region != o.Region || r.SizeGB != o.VolumeGB || !slices.Equal(r.Tags, []string{orderTag(o.ID)}) {
		t.Fatalf("restore: %+v", r)
	}
	got := e.order(acct, o.ID)
	req := e.lastCreated()
	if got.VolumeID == "" || len(req.Volumes) != 1 || req.Volumes[0] != got.VolumeID || got.VolumeState != volumeWithServer || got.SnapshotID != "" {
		t.Fatalf("order %+v, droplet volumes %v", got, req.Volumes)
	}
	if e.auditCount("order_disk_restored", "order "+o.ID+" volume "+got.VolumeID+" snapshot "+o.SnapshotID) != 1 {
		t.Error("the restore was not audited")
	}
	tok := e.do.tokenOf(t, 1)
	if rec := e.progress(tok, "naming", false); rec.Code != http.StatusOK {
		t.Fatalf("naming: %d", rec.Code)
	}
	if rec := e.register(tok, e.gw.URL(), gwKeyA); rec.Code != http.StatusOK {
		t.Fatalf("register: %d %s", rec.Code, rec.Body.String())
	}
	e.clock.Advance(snapshotKeepAfterStart - time.Hour)
	e.sweep()
	if !e.do.hasSnapshot(o.SnapshotID) {
		t.Fatal("the spare copy went before 7 days")
	}
	e.clock.Advance(2 * time.Hour)
	e.sweep()
	if e.do.hasSnapshot(o.SnapshotID) || e.auditCount("order_snapshot_deleted", "order "+o.ID+" snapshot "+o.SnapshotID) != 1 {
		t.Fatal("the spare copy was not deleted after 7 days")
	}
	if !e.do.hasVolume(got.VolumeID) {
		t.Fatal("the running server's disk is gone")
	}
}

// A start whose disk was made but not recorded (an answer lost) fails
// plainly; the next start takes that disk by its name and makes no second.
func TestStartFromArchiveReusesDiskByName(t *testing.T) {
	e := newOrderEnv(t)
	b, acct, o := e.archivedServer()
	e.do.set(func(f *fakeDO) { f.lostRestoreAnswer = &doError{op: "create volume", status: 500} })
	rec := startServer(t, b, o.InstallRow)
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), htmlText(lineStartLater)) {
		t.Fatalf("start: %d", rec.Code)
	}
	if got := e.order(acct, o.ID); got.State != orderStopped || got.VolumeState != volumeArchived {
		t.Fatalf("order: %+v", got)
	}
	e.do.set(func(f *fakeDO) { f.lostRestoreAnswer = nil })
	if rec := startServer(t, b, o.InstallRow); rec.Code != http.StatusSeeOther {
		t.Fatalf("second start: %d %s", rec.Code, rec.Body.String())
	}
	e.do.mu.Lock()
	n := len(e.do.restores)
	e.do.mu.Unlock()
	got := e.order(acct, o.ID)
	v, ok := e.volumeOf(o.ID)
	if n != 1 || !ok || got.VolumeID != v.ID || e.lastCreated().Volumes[0] != v.ID {
		t.Fatalf("%d restores, order %+v", n, got)
	}
}

// A disk that can't be made from the snapshot fails the start with the
// plain line; the order stays stopped and archived, the snapshot kept.
func TestStartFromArchiveFailsKeepsSnapshot(t *testing.T) {
	e := newOrderEnv(t)
	b, acct, o := e.archivedServer()
	e.do.set(func(f *fakeDO) { f.restoreErr = &doError{op: "create volume", status: 422, msg: "region full"} })
	rec := startServer(t, b, o.InstallRow)
	body := rec.Body.String()
	if rec.Code != http.StatusBadGateway || !strings.Contains(body, htmlText(lineStartLater)) || strings.Contains(body, "region full") {
		t.Fatalf("start: %d %s", rec.Code, body)
	}
	for _, w := range []string{"snapshot", "volume", "disk"} {
		if strings.Contains(strings.ToLower(htmlTextOnly(body)), w) {
			t.Errorf("the customer reads %q", w)
		}
	}
	got := e.order(acct, o.ID)
	if got.State != orderStopped || got.VolumeState != volumeArchived || got.SnapshotID != o.SnapshotID || !e.do.hasSnapshot(o.SnapshotID) {
		t.Fatalf("order %+v", got)
	}
	if e.do.createdCount() != 1 || !e.problemOpen(startFailedKey(o.ID)) {
		t.Fatal("a server was made, or nobody was told")
	}
}

// htmlTextOnly is a page's main text: what is between <main> and </main>,
// or all of it.
func htmlTextOnly(s string) string {
	if i := strings.Index(s, "<main"); i >= 0 {
		s = s[i:]
	}
	if i := strings.Index(s, "</main>"); i >= 0 {
		s = s[:i]
	}
	return s
}

// A server stopped again before its spare copy's 7 days keeps the old
// snapshot until the new one is finished, then deletes it.
func TestRestopKeepsOldSnapshotUntilNewFinished(t *testing.T) {
	e := newOrderEnv(t)
	b, acct, o := e.archivedServer()
	first := o.SnapshotID
	if rec := startServer(t, b, o.InstallRow); rec.Code != http.StatusSeeOther {
		t.Fatalf("start: %d", rec.Code)
	}
	tok := e.do.tokenOf(t, 1)
	e.progress(tok, "naming", false)
	if rec := e.register(tok, e.gw.URL(), gwKeyA); rec.Code != http.StatusOK {
		t.Fatalf("register: %d", rec.Code)
	}
	e.clock.Advance(time.Hour)
	if rec := stopServer(t, b, o.InstallRow); rec.Code != http.StatusSeeOther {
		t.Fatalf("stop: %d %s", rec.Code, rec.Body.String())
	}
	o2 := e.order(acct, o.ID)
	if rec := e.sendParkReport(parkedReport(o2), gwKeyA); rec.Code != http.StatusNoContent {
		t.Fatalf("report: %d", rec.Code)
	}
	o2 = e.order(acct, o.ID)
	if o2.State != orderStopped || o2.VolumeState != volumeKept {
		t.Fatalf("not stopped: %+v", o2)
	}
	e.do.set(func(f *fakeDO) { f.snapshotsPending = true })
	e.sweep()
	if made, _, _ := e.do.snapshotIDs(); len(made) != 1 {
		t.Fatal("a snapshot was made before the week was over")
	}
	o2 = e.stoppedFor(acct, o.ID, snapshotAfterStopped)
	e.sweep()
	e.clock.Advance(snapshotKeepAfterStart + time.Hour)
	e.sweep()
	made, _, _ := e.do.snapshotIDs()
	if len(made) != 2 || !e.do.hasSnapshot(first) || !e.do.hasVolume(o2.VolumeID) {
		t.Fatalf("made %v; old kept %t; disk kept %t", made, e.do.hasSnapshot(first), e.do.hasVolume(o2.VolumeID))
	}
	e.do.finishSnapshots()
	e.sweep()
	got := e.order(acct, o.ID)
	if got.VolumeState != volumeArchived || got.SnapshotID != made[1] || e.do.hasSnapshot(first) || !e.do.hasSnapshot(made[1]) || e.do.hasVolume(o2.VolumeID) {
		t.Fatalf("after the new one finished: %+v, old kept %t", got, e.do.hasSnapshot(first))
	}
}

// A stopped server's disk is kept as it is for a week, so a start within it
// is quick; the snapshot is asked for only after.
func TestSnapshotWaitsAWeekAfterStop(t *testing.T) {
	e := newOrderEnv(t)
	_, acct, o := e.stoppedServer()
	e.clock.Advance(snapshotAfterStopped - time.Hour)
	e.sweep()
	if made, _, _ := e.do.snapshotIDs(); len(made) != 0 {
		t.Fatalf("a snapshot at 6 days 23 hours: %v", made)
	}
	e.clock.Advance(2 * time.Hour)
	e.sweep()
	if made, _, _ := e.do.snapshotIDs(); len(made) != 1 || e.order(acct, o.ID).VolumeState != volumeKept {
		t.Fatalf("after 7 days: %v", made)
	}
	if snapshotAfterStopped != 7*24*time.Hour {
		t.Fatal("the week changed")
	}
}

// A snapshot found finished is read again right before every delete of
// its disk: one gone since (after a delete that failed) keeps the disk,
// the archive starts over, and the operators are told.
func TestDiskDeleteReadsSnapshotAgain(t *testing.T) {
	e := newOrderEnv(t)
	_, acct, o := e.longStoppedServer()
	e.sweep() // asks
	e.do.set(func(f *fakeDO) { f.deleteVolumeErr = &doError{op: "delete volume", status: 500} })
	e.sweep() // finished, recorded; the delete fails
	made, _, _ := e.do.snapshotIDs()
	if len(made) != 1 || !e.do.hasVolume(o.VolumeID) {
		t.Fatalf("made %v", made)
	}
	e.do.set(func(f *fakeDO) { f.deleteVolumeErr = nil; delete(f.snapshots, made[0]) })
	e.sweep()
	if !e.do.hasVolume(o.VolumeID) || e.order(acct, o.ID).VolumeState != volumeKept || !e.problemOpen(diskArchiveKey(o.ID)) {
		t.Fatal("the disk was deleted with no snapshot behind it, or nobody was told")
	}
	if snaps, _ := e.store.OrderSnapshots(o.ID); len(snaps) != 0 {
		t.Fatalf("the gone snapshot is still recorded: %+v", snaps)
	}
	// The archive starts over: a new snapshot, then the disk goes.
	e.sweep()
	e.sweep()
	made, _, _ = e.do.snapshotIDs()
	if got := e.order(acct, o.ID); len(made) != 2 || got.VolumeState != volumeArchived || got.SnapshotID != made[1] {
		t.Fatalf("made %v, order %+v", made, got)
	}
}

// A finished verdict from an earlier sweep does not hold when the snapshot
// reads as unfinished now: the disk is kept and the mark cleared.
func TestDiskDeleteRefusedWhenSnapshotNoLongerFinished(t *testing.T) {
	e := newOrderEnv(t)
	_, acct, o := e.longStoppedServer()
	e.sweep()
	e.do.set(func(f *fakeDO) { f.deleteVolumeErr = &doError{op: "delete volume", status: 500} })
	e.sweep()
	made, _, _ := e.do.snapshotIDs()
	e.do.set(func(f *fakeDO) { f.deleteVolumeErr = nil; f.snapshots[made[0]].SizeGB = 0 })
	e.sweep()
	if !e.do.hasVolume(o.VolumeID) || e.order(acct, o.ID).VolumeState != volumeKept {
		t.Fatal("the disk was deleted on an old verdict")
	}
	if snaps, _ := e.store.OrderSnapshots(o.ID); len(snaps) != 1 || snaps[0].DoneAt != nil {
		t.Fatalf("the done mark stays: %+v", snaps)
	}
}

// A disk with no time it was kept is never archived (one problem), and a
// snapshot asked for before the order's last start is never taken for
// it: the path of a failed start a person set back to stopped by hand.
func TestNoArchiveAfterFailedStartSetBackByHand(t *testing.T) {
	e := newOrderEnv(t)
	b, acct, o := e.longStoppedServer()
	e.do.set(func(f *fakeDO) { f.snapshotsPending = true })
	e.sweep()
	made, _, _ := e.do.snapshotIDs()
	if len(made) != 1 {
		t.Fatalf("made %v", made)
	}
	e.clock.Advance(time.Minute)
	if rec := startServer(t, b, o.InstallRow); rec.Code != http.StatusSeeOther {
		t.Fatalf("start: %d", rec.Code)
	}
	// The start failed after it may have mounted the disk; a person
	// removed its server and set the order back to stopped by hand.
	e.do.DeleteDropletsByTag(context.Background(), orderTag(o.ID))
	if _, err := e.store.db.Exec(`UPDATE orders SET state = ?, restarting = 0, volume_state = ?, droplet_id = 0 WHERE id = ?`,
		orderStopped, volumeKept, o.ID); err != nil {
		t.Fatal(err)
	}
	e.do.finishSnapshots()
	e.clock.Advance(time.Hour)
	e.sweep()
	e.sweep()
	got := e.order(acct, o.ID)
	if got.VolumeDetachedAt != nil || !e.do.hasVolume(o.VolumeID) || got.VolumeState != volumeKept || !e.problemOpen(diskArchiveKey(o.ID)) {
		t.Fatalf("archived with no time kept: %+v", got)
	}
	// The person also gives it a kept time from before the start: the old
	// snapshot is still not this disk's.
	e.stoppedFor(acct, o.ID, snapshotAfterStopped+time.Hour)
	e.sweep()
	if !e.do.hasVolume(o.VolumeID) {
		t.Fatal("the disk was deleted on a snapshot from before the start")
	}
	if m, _, _ := e.do.snapshotIDs(); len(m) != 2 {
		t.Fatalf("no new snapshot: %v", m)
	}
	e.do.finishSnapshots()
	e.sweep()
	if got := e.order(acct, o.ID); got.VolumeState != volumeArchived || got.SnapshotID == made[0] {
		t.Fatalf("archived on the old snapshot: %+v", got)
	}
}

// A read of the snapshot that fails for a moment keeps the disk and its
// finished mark; the next sweep reads it again and deletes the disk.
func TestSnapshotReadErrorKeepsFinishedMark(t *testing.T) {
	e := newOrderEnv(t)
	_, acct, o := e.longStoppedServer()
	e.sweep() // asks
	e.do.set(func(f *fakeDO) { f.deleteVolumeErr = &doError{op: "delete volume", status: 500} })
	e.sweep() // finished, recorded; the delete fails
	e.do.set(func(f *fakeDO) {
		f.deleteVolumeErr, f.readSnapshotErr = nil, &doError{op: "read snapshot", status: 503}
	})
	e.sweep()
	if !e.do.hasVolume(o.VolumeID) || !e.problemOpen(diskArchiveKey(o.ID)) {
		t.Fatal("a read error deleted the disk, or told nobody")
	}
	if snaps, _ := e.store.OrderSnapshots(o.ID); len(snaps) != 1 || snaps[0].DoneAt == nil {
		t.Fatalf("a read error cleared the finished mark: %+v", snaps)
	}
	e.do.set(func(f *fakeDO) { f.readSnapshotErr = nil })
	e.sweep()
	if got := e.order(acct, o.ID); e.do.hasVolume(o.VolumeID) || got.VolumeState != volumeArchived || e.problemOpen(diskArchiveKey(o.ID)) {
		t.Fatalf("after a good read: %+v", got)
	}
}

// A delete that went through though its answer was lost, then a read
// error, then the disk gone: the order is archived, not stuck.
func TestLostDeleteThenReadErrorNotStuck(t *testing.T) {
	e := newOrderEnv(t)
	_, acct, o := e.longStoppedServer()
	e.sweep()
	e.do.set(func(f *fakeDO) { f.deleteVolumeErr = &doError{op: "delete volume", status: 504} })
	e.sweep() // finished; the delete's answer is lost (DigitalOcean still lists it)
	e.do.set(func(f *fakeDO) {
		f.deleteVolumeErr, f.readSnapshotErr = nil, &doError{op: "read snapshot", status: 503}
	})
	e.sweep() // the read fails
	// DigitalOcean finishes the delete it was asked for.
	e.do.set(func(f *fakeDO) { f.readSnapshotErr = nil; delete(f.volumes, o.VolumeID) })
	e.sweep()
	if got := e.order(acct, o.ID); got.VolumeState != volumeArchived || e.problemOpen(diskArchiveKey(o.ID)) {
		t.Fatalf("stuck: %+v", got)
	}
}

// A disk gone while its snapshot is not marked finished: the snapshot is
// read, and when it is finished for that disk the order is archived.
func TestDiskGoneSnapshotFinishedIsArchived(t *testing.T) {
	e := newOrderEnv(t)
	_, acct, o := e.longStoppedServer()
	e.do.set(func(f *fakeDO) { f.snapshotsPending = true })
	e.sweep()
	e.do.finishSnapshots()
	e.do.set(func(f *fakeDO) { delete(f.volumes, o.VolumeID) })
	e.sweep()
	if got := e.order(acct, o.ID); got.VolumeState != volumeArchived {
		t.Fatalf("not archived: %+v", got)
	}
}
