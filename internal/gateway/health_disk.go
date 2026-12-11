package gateway

// The data disk, for the health check: a server set up with a data disk
// (docs/install.md, "A data disk") keeps every app's data on it. The
// gateway runs in a pod and cannot see the server's mounts, so the agent
// on the server looks every minute and sends what it sees here (POST
// /api/health/data-disk, agent key): whether the disk is mounted, carries
// Hatchyard's marker and holds k3s's storage, and how full it is.
//
// data_disk_missing starts when a disk is expected and is not all three;
// data_disk_full when it is over 85% full, and clears once it is under
// 80%. Both are for operators only, like every problem: a customer never
// sees anything of the disk.

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/hatch-work/hatchyard/internal/datadisk"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// diskStale is how old the agent's last look may be before it is not
// trusted: the problems then neither start nor clear.
const diskStale = 5 * time.Minute

// DataDiskReport is the agent's look at the server's data disk.
type DataDiskReport struct {
	// Expected: the server was set up with a data disk. False clears
	// both problems (a move was undone).
	Expected bool `json:"expected"`
	// Mounted: a file system is mounted at the data disk's mount point.
	Mounted bool `json:"mounted"`
	// Marker: Hatchyard's marker file is on it.
	Marker bool `json:"marker"`
	// Bound: k3s's storage folder is bound to it.
	Bound bool `json:"bound"`
	// SizeBytes and UsedBytes are its file system's, when mounted.
	SizeBytes uint64 `json:"size_bytes"`
	UsedBytes uint64 `json:"used_bytes"`
}

type diskReport struct {
	at  time.Time
	rep DataDiskReport
}

// ReportDataDisk checks and keeps the agent's look.
func (g *Gateway) ReportDataDisk(_ context.Context, rep DataDiskReport) error {
	if rep.UsedBytes > rep.SizeBytes {
		return refuse(http.StatusBadRequest, "the data disk's use is more than its size")
	}
	if !rep.Mounted && (rep.SizeBytes != 0 || rep.Marker || rep.Bound) {
		return refuse(http.StatusBadRequest, "a data disk that is not mounted has no size, marker or storage")
	}
	g.health.mu.Lock()
	g.health.disk = &diskReport{at: g.now(), rep: rep}
	g.health.mu.Unlock()
	return nil
}

func (g *Gateway) apiReportDataDisk(w http.ResponseWriter, r *http.Request) {
	var rep DataDiskReport
	if !readJSON(w, r, &rep) {
		return
	}
	if err := g.ReportDataDisk(r.Context(), rep); err != nil {
		writeQueueError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

const (
	diskMissingBase = "disk:missing"
	diskFullBase    = "disk:full"
)

// findDiskProblems raises data_disk_missing and data_disk_full from the
// agent's last look.
func (g *Gateway) findDiskProblems(_ context.Context, now time.Time, _ HealthCluster) (found []finding, unknown unknownSet) {
	g.health.mu.Lock()
	rep := g.health.disk
	fullOpen := g.health.tracker.open[diskFullBase] != nil
	g.health.mu.Unlock()
	if rep == nil {
		return nil, unknown
	}
	if now.Sub(rep.at) > diskStale {
		unknown.prefix("disk:")
		return nil, unknown
	}
	r := rep.rep
	if !r.Expected {
		return nil, unknown
	}
	st := datadisk.State{Mounted: r.Mounted, Marker: r.Marker, Bound: r.Bound, Size: r.SizeBytes, Used: r.UsedBytes}
	if p := st.Problem(datadisk.DefaultLayout()); p != "" {
		found = append(found, finding{base: diskMissingBase, kind: model.ProblemDataDiskMissing, detail: p})
		return found, unknown
	}
	pct := st.Percent()
	if pct > datadisk.FullPercent || (fullOpen && pct >= datadisk.ClearPercent) {
		found = append(found, finding{base: diskFullBase, kind: model.ProblemDataDiskFull, detail: fmt.Sprintf(
			"The data disk is %d%% full (%s used of %s). Make the disk bigger at your server provider, then run on the server: sudo hatchyard grow-data. The apps keep running while it grows.",
			pct, datadisk.HumanBytes(int64(r.UsedBytes)), datadisk.HumanBytes(int64(r.SizeBytes)))})
	}
	return found, unknown
}
