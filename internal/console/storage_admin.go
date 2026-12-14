package console

import (
	"encoding/csv"
	"errors"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"
)

// Servers and storage: a card on /admin/servers, and the same rows as CSV
// (GET /admin/servers/storage.csv), for site admins only. One row per
// order: its state, its data disk (kept, waiting for its snapshot,
// archiving, archived, restoring), the snapshots, the team's payment, and
// what its storage costs us a month. Customers never see it.

// What storage costs us a month, in US dollars a GB: a block storage
// volume on its whole size, a snapshot on the data it holds.
const (
	diskCostPerGBMonth     = 0.10
	snapshotCostPerGBMonth = 0.06
)

// dataDeletionNotScheduled is the Data deletion column for every order:
// nothing deletes a customer's data yet.
const dataDeletionNotScheduled = "Not scheduled"

// dataDeletionOf is when order o's data is to be deleted.
//
// TODO(unpaid-deletion): the 90-day rule for unpaid stopped servers is not
// built; when it is, return its date here (and only here). Until then no
// data is ever scheduled for deletion.
func dataDeletionOf(Order) string { return dataDeletionNotScheduled }

// The State column.
const (
	storageRunning  = "Running"
	storageStopping = "Stopping"
	storageStopped  = "Stopped"
	storageStarting = "Starting"
	storageFailed   = "Failed"
	storageRemoved  = "Removed"
)

// storageRank orders the rows: stopped first, then the ones changing,
// then running.
var storageRank = map[string]int{storageStopped: 0, storageStopping: 1, storageStarting: 2, storageFailed: 3, storageRunning: 4, storageRemoved: 5}

// storageRow is one order in Servers and storage.
type storageRow struct {
	ID, Server, Team, Plan string
	State                  string
	StateSince             time.Time
	Disk                   string
	SnapshotTaken          *time.Time
	// SnapshotPending is true while a snapshot newer than SnapshotTaken
	// is being made.
	SnapshotPending bool
	// archived is the disk kept as a snapshot, for the sort.
	archived            bool
	SafetyCopyRemovedOn *time.Time
	Payment             string
	// CostUSD is what the order's disk and snapshots cost us a month.
	CostUSD  float64
	Deletion string
	Removed  bool
}

// Since and the other dates as the page shows them.
func (r storageRow) Since() string { return day(r.StateSince) }
func (r storageRow) Taken() string {
	if r.SnapshotPending {
		return "pending"
	}
	return optDay(r.SnapshotTaken)
}
func (r storageRow) SafetyOn() string {
	return optDay(r.SafetyCopyRemovedOn)
}
func (r storageRow) Cost() string { return usd(r.CostUSD) }

// Tone is the State pill's colour.
func (r storageRow) Tone() string {
	switch r.State {
	case storageRunning:
		return "ok"
	case storageFailed:
		return "bad"
	case storageRemoved:
		return "neutral"
	}
	return "warn"
}

func optDay(t *time.Time) string {
	if t == nil {
		return "—"
	}
	return day(*t)
}

// usd is a dollar amount to the cent.
func usd(v float64) string { return fmt.Sprintf("$%.2f", cents(v)) }

// storageView is the card: the rows still there, the removed ones, and the
// totals. CostUSD totals the rows shown; RemovedUSD the removed ones,
// folded away. Each adds the rows' costs as shown, to the cent.
type storageView struct {
	Rows, Removed       []storageRow
	Running, Stopped    int
	CostUSD, RemovedUSD float64
}

func (v *storageView) Cost() string        { return usd(v.CostUSD) }
func (v *storageView) RemovedCost() string { return usd(v.RemovedUSD) }

// cents is v rounded to the cent.
func cents(v float64) float64 { return math.Round(v*100) / 100 }

// add puts row r in the card and its totals.
func (v *storageView) add(r storageRow) {
	switch r.State {
	case storageRunning:
		v.Running++
	case storageStopped:
		v.Stopped++
	}
	if r.Removed {
		v.Removed = append(v.Removed, r)
		v.RemovedUSD += cents(r.CostUSD)
		return
	}
	v.Rows = append(v.Rows, r)
	v.CostUSD += cents(r.CostUSD)
}

// The card's note, from the constants it explains.
func (v *storageView) DiskDays() int         { return int(snapshotAfterStopped.Hours() / 24) }
func (v *storageView) SpareDays() int        { return int(snapshotKeepAfterStart.Hours() / 24) }
func (v *storageView) DiskPrice() string     { return usd(diskCostPerGBMonth) }
func (v *storageView) SnapshotPrice() string { return usd(snapshotCostPerGBMonth) }

// storageCost is what an order's storage costs us a month: its disk while
// DigitalOcean has it, and each finished snapshot by the data it holds.
func storageCost(o Order, snaps []orderSnapshot) float64 {
	var c float64
	if o.VolumeID != "" && o.VolumeState != volumeMoved {
		c += float64(o.VolumeGB) * diskCostPerGBMonth
	}
	for _, sn := range snaps {
		if sn.DoneAt != nil {
			c += sn.UsedGB * snapshotCostPerGBMonth
		}
	}
	return c
}

// storageState is the State column of o, and since when.
func storageState(o Order) (string, time.Time) {
	switch {
	case o.State == orderDeleted || o.State == orderDeleting:
		if !o.DeletedAt.IsZero() {
			return storageRemoved, o.DeletedAt
		}
		return storageRemoved, o.UpdatedAt
	case o.Restarting:
		return storageStarting, o.UpdatedAt
	case o.State == orderStopping:
		if o.ParkRequestedAt != nil {
			return storageStopping, *o.ParkRequestedAt
		}
		return storageStopping, o.UpdatedAt
	case o.State == orderStopped:
		if o.StoppedAt != nil {
			return storageStopped, *o.StoppedAt
		}
		return storageStopped, o.UpdatedAt
	case o.State == orderFailed:
		return storageFailed, o.FailedAt
	case o.State == orderReady:
		if o.StoppedAt != nil {
			// Running again after a stop.
			return storageRunning, o.UpdatedAt
		}
		return storageRunning, o.CreatedAt
	}
	return storageStarting, o.CreatedAt
}

// storageDisk is the Disk column of o at now.
func storageDisk(o Order, now time.Time) string {
	switch {
	case o.VolumeState == volumeArchived:
		return "Archived, " + usedGB(o.SnapshotUsedGB) + " used"
	case o.VolumeID == "" || o.VolumeState == volumeMoved:
		return "No data disk"
	case o.Restarting:
		return "Restoring"
	case o.State == orderStopped && o.VolumeState == volumeKept:
		since := o.VolumeDetachedAt
		if since == nil {
			since = o.StoppedAt
		}
		if since != nil {
			if left := since.Add(snapshotAfterStopped).Sub(now); left > 0 {
				return "Snapshot in " + plainCount(int(math.Ceil(left.Hours()/24)), "day", "days")
			}
		}
		return "Archiving"
	}
	return fmt.Sprintf("Kept, %d GB", o.VolumeGB)
}

// paymentWords is the Payment column for team teamID on tier: what the
// billing records say, and for how long a plan has gone unpaid.
func (s *Server) paymentWords(teamID int64, tier string, now time.Time) string {
	if tier == planEnterprise {
		return "Enterprise"
	}
	sub, err := s.store.Subscription(teamID)
	switch {
	case errors.Is(err, ErrNotFound):
		return "No plan"
	case err != nil:
		return "Unknown"
	}
	held, _, herr := s.store.Hold(teamID)
	switch {
	case sub.Status == subPastDue || sub.Status == subUnpaid || (herr == nil && held == holdUnpaid):
		if sub.PastDueSince != nil {
			return fmt.Sprintf("Unpaid %d days", int(now.Sub(*sub.PastDueSince).Hours()/24))
		}
		return "Unpaid"
	case sub.Status == subCanceled:
		return "Canceled"
	}
	return "Paid"
}

// storageView builds the card from every order.
func (s *Server) storageView(all []adminOrder) (*storageView, error) {
	snaps, err := s.store.AllOrderSnapshots()
	if err != nil {
		return nil, err
	}
	now := s.now()
	v := &storageView{}
	teams := map[int64][3]string{}
	for _, ao := range all {
		o := ao.Order
		t, ok := teams[o.TeamID]
		if !ok {
			t[0] = fmt.Sprintf("team %d", o.TeamID)
			if tm, err := s.store.Team(o.TeamID); err == nil {
				t[0] = tm.Name
			}
			tier, _ := s.store.TeamPlan(o.TeamID)
			t[1] = tier
			if sub, err := s.store.Subscription(o.TeamID); err == nil && tier != planEnterprise {
				t[1] = sub.Plan
			}
			t[2] = s.paymentWords(o.TeamID, tier, now)
			teams[o.TeamID] = t
		}
		state, since := storageState(o)
		r := storageRow{ID: o.ID, Server: o.Name, Team: t[0], Plan: t[1], State: state, StateSince: since, Disk: storageDisk(o, now),
			Payment: t[2], CostUSD: storageCost(o, snaps[o.ID]), Deletion: dataDeletionOf(o), Removed: state == storageRemoved,
			archived: o.VolumeState == volumeArchived}
		taken := snapshotTaken(snaps[o.ID])
		r.SnapshotTaken, r.SnapshotPending = taken.at, taken.pending
		for _, sn := range snaps[o.ID] {
			if sn.SpareSince != nil && state == storageRunning {
				on := sn.SpareSince.Add(snapshotKeepAfterStart)
				if r.SafetyCopyRemovedOn == nil || on.Before(*r.SafetyCopyRemovedOn) {
					r.SafetyCopyRemovedOn = &on
				}
			}
		}
		v.add(r)
	}
	sortStorage(v.Rows)
	sortStorage(v.Removed)
	return v, nil
}

func sortStorage(rows []storageRow) {
	sort.SliceStable(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if storageRank[a.State] != storageRank[b.State] {
			return storageRank[a.State] < storageRank[b.State]
		}
		// Archived first among the stopped.
		if a.archived != b.archived {
			return a.archived
		}
		return a.Server < b.Server
	})
}

// storageCSVHeader is the CSV's first line: the card's columns.
var storageCSVHeader = []string{"order_id", "server", "team", "plan", "state", "state_since", "disk", "snapshot_taken",
	"safety_copy_removed_on", "payment", "storage_cost_usd_month", "data_deletion"}

// csvCell is a value as a CSV cell, never read as a formula by a
// spreadsheet: names come from customers.
func csvCell(s string) string {
	// Some spreadsheets trim leading spaces before they read a formula.
	if t := strings.TrimLeft(s, " "); t != "" && strings.ContainsRune("=+-@\t\r", rune(t[0])) {
		return "'" + s
	}
	return s
}

func isoOpt(t *time.Time) string {
	if t == nil || t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// adminStorageCSV is GET /admin/servers/storage.csv: Servers and storage,
// removed orders included, one line an order.
func (s *Server) adminStorageCSV(w http.ResponseWriter, r *http.Request) {
	all, err := s.store.AllOrders()
	if err != nil {
		panic(err)
	}
	v, err := s.storageView(all)
	if err != nil {
		panic(err)
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="servers-and-storage.csv"`)
	w.Header().Set("Cache-Control", "no-store")
	cw := csv.NewWriter(w)
	cw.Write(storageCSVHeader)
	for _, row := range append(append([]storageRow(nil), v.Rows...), v.Removed...) {
		taken := isoOpt(row.SnapshotTaken)
		if row.SnapshotPending {
			taken = "pending"
		}
		cw.Write([]string{row.ID, csvCell(row.Server), csvCell(row.Team), csvCell(row.Plan), row.State, isoOpt(&row.StateSince), row.Disk,
			taken, isoOpt(row.SafetyCopyRemovedOn), row.Payment, fmt.Sprintf("%.2f", cents(row.CostUSD)), row.Deletion})
	}
	cw.Flush()
	if err := cw.Error(); err != nil {
		// The answer is cut short; the admin downloads it again.
		s.log.WarnContext(r.Context(), "the servers and storage CSV could not be written in full", "err", err)
	}
}

// takenSnapshot is the Snapshot taken column's value.
type takenSnapshot struct {
	at      *time.Time
	pending bool
}

// snapshotTaken is when the newest finished snapshot of snaps (oldest
// first) was found finished, and whether a newer one is being made.
func snapshotTaken(snaps []orderSnapshot) takenSnapshot {
	var t takenSnapshot
	for _, sn := range snaps {
		if sn.DoneAt != nil {
			at := *sn.DoneAt
			t.at, t.pending = &at, false
		} else {
			t.pending = true
		}
	}
	return t
}
