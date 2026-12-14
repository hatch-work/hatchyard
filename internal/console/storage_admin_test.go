package console

import (
	"encoding/csv"
	"math"
	"net/http"
	"strings"
	"testing"
	"time"
)

// The Disk column for each state of a disk, with the countdown to its
// snapshot.
func TestStorageDiskWords(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) *time.Time { t := now.Add(-d); return &t }
	cases := []struct {
		name string
		o    Order
		want string
	}{
		{"running", Order{State: orderReady, VolumeID: "v", VolumeGB: 20}, "Kept, 20 GB"},
		{"stopped 2 days", Order{State: orderStopped, VolumeID: "v", VolumeGB: 20, VolumeState: volumeKept, VolumeDetachedAt: ago(48 * time.Hour)}, "Snapshot in 5 days"},
		{"stopped 6 days 23 hours", Order{State: orderStopped, VolumeID: "v", VolumeState: volumeKept, VolumeDetachedAt: ago(snapshotAfterStopped - time.Hour)}, "Snapshot in 1 day"},
		{"stopped 8 days", Order{State: orderStopped, VolumeID: "v", VolumeState: volumeKept, VolumeDetachedAt: ago(8 * 24 * time.Hour)}, "Archiving"},
		{"archived", Order{State: orderStopped, VolumeState: volumeArchived, SnapshotID: "s", SnapshotUsedGB: 1.5}, "Archived, 1.5 GB used"},
		{"archived whole", Order{State: orderStopped, VolumeState: volumeArchived, SnapshotID: "s", SnapshotUsedGB: 2}, "Archived, 2 GB used"},
		{"restoring", Order{State: orderBooting, Restarting: true, VolumeID: "v"}, "Restoring"},
		{"no disk", Order{State: orderReady}, "No data disk"},
		{"moved", Order{State: orderDeleted, VolumeID: "v", VolumeState: volumeMoved}, "No data disk"},
	}
	for _, c := range cases {
		if got := storageDisk(c.o, now); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

// What storage costs us: $0.10 a GB of disk, $0.06 a GB a finished
// snapshot holds; an unfinished snapshot counts nothing yet.
func TestStorageCost(t *testing.T) {
	if diskCostPerGBMonth != 0.10 || snapshotCostPerGBMonth != 0.06 {
		t.Fatal("the prices changed")
	}
	done := time.Now()
	near := func(a, b float64) bool { return math.Abs(a-b) < 1e-9 }
	kept := Order{VolumeID: "v", VolumeGB: 20, VolumeState: volumeKept}
	archived := Order{VolumeState: volumeArchived, SnapshotID: "s"}
	snap := []orderSnapshot{{ID: "s", DoneAt: &done, UsedGB: 1.5}}
	if c := storageCost(kept, nil); !near(c, 2.0) || usd(c) != "$2.00" {
		t.Errorf("kept: %v", c)
	}
	if c := storageCost(archived, snap); !near(c, 0.09) || usd(c) != "$0.09" {
		t.Errorf("archived: %v", c)
	}
	if c := storageCost(kept, snap); !near(c, 2.09) {
		t.Errorf("both: %v", c)
	}
	if c := storageCost(kept, []orderSnapshot{{ID: "x"}}); !near(c, 2.0) {
		t.Errorf("unfinished: %v", c)
	}
	if c := storageCost(Order{VolumeID: "v", VolumeGB: 20, VolumeState: volumeMoved}, nil); c != 0 {
		t.Errorf("moved: %v", c)
	}
}

// Stopped first, archived first among them, then the ones changing, then
// running.
func TestStorageSort(t *testing.T) {
	rows := []storageRow{
		{Server: "a", State: storageRunning},
		{Server: "b", State: storageStopped, Disk: "Kept, 20 GB"},
		{Server: "c", State: storageStarting},
		{Server: "d", State: storageStopped, Disk: "Archived, 1 GB used", archived: true},
	}
	sortStorage(rows)
	var got []string
	for _, r := range rows {
		got = append(got, r.Server)
	}
	if strings.Join(got, "") != "dbca" {
		t.Fatalf("order %v", got)
	}
}

func TestCSVCellNeverAFormula(t *testing.T) {
	for in, want := range map[string]string{"=1+1": "'=1+1", "+x": "'+x", "-x": "'-x", "@x": "'@x", "Team server": "Team server", "": "", " =HYPERLINK(1)": "' =HYPERLINK(1)", "\t@x": "'\t@x"} {
		if got := csvCell(in); got != want {
			t.Errorf("%q: %q", in, got)
		}
	}
}

// The card on /admin/servers: an archived server's row, the totals, the
// safety copy's date once it runs again, and payment from billing.
func TestStorageCardRows(t *testing.T) {
	e := newOrderEnv(t)
	b, acct, o := e.archivedServer()
	page := b.do("GET", "/admin/servers", nil).Body.String()
	for _, want := range []string{"Servers and storage", "Archived, 1.5 GB used", "$0.09", "0 running, 1 stopped", dataDeletionNotScheduled,
		`href="/admin/servers/storage.csv"`, "No plan", "Team server"} {
		if !strings.Contains(page, want) {
			t.Errorf("the card lacks %q", want)
		}
	}
	// Unpaid for 3 days, as billing records it.
	pastDue := ts(e.clock.Now().Add(-72 * time.Hour))
	if _, err := e.store.db.Exec(`INSERT INTO billing_subscriptions (team_id, stripe_subscription_id, plan, interval, status, current_period_end,
		cancel_at_period_end, past_due_since, stripe_updated, updated_at) VALUES (?, 'sub_test1', 'standard', 'month', 'past_due', ?, 0, ?, 1, ?)`,
		o.TeamID, ts(e.clock.Now()), pastDue, ts(e.clock.Now())); err != nil {
		t.Fatal(err)
	}
	if page := b.do("GET", "/admin/servers", nil).Body.String(); !strings.Contains(page, "Unpaid 3 days") {
		t.Error("the payment column does not say unpaid 3 days")
	}
	// Running again: the safety copy goes 7 days after.
	if rec := startServer(t, b, o.InstallRow); rec.Code != http.StatusSeeOther {
		t.Fatalf("start: %d", rec.Code)
	}
	if page := b.do("GET", "/admin/servers", nil).Body.String(); !strings.Contains(page, "Restoring") {
		t.Error("no Restoring while it starts")
	}
	tok := e.do.tokenOf(t, 1)
	e.progress(tok, "naming", false)
	if rec := e.register(tok, e.gw.URL(), gwKeyA); rec.Code != http.StatusOK {
		t.Fatalf("register: %d", rec.Code)
	}
	page = b.do("GET", "/admin/servers", nil).Body.String()
	if !strings.Contains(page, day(e.clock.Now().Add(snapshotKeepAfterStart))) || !strings.Contains(page, "1 running, 0 stopped") {
		t.Errorf("after the start: %s", page)
	}
	_ = acct
}

// The CSV: the card's columns, plain values, dates in UTC ISO.
func TestStorageCSV(t *testing.T) {
	e := newOrderEnv(t)
	b, _, o := e.archivedServer()
	rec := b.do("GET", "/admin/servers/storage.csv", nil)
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/csv") {
		t.Fatalf("csv: %d %s", rec.Code, rec.Header().Get("Content-Type"))
	}
	lines, err := csv.NewReader(strings.NewReader(rec.Body.String())).ReadAll()
	if err != nil || len(lines) != 2 {
		t.Fatalf("csv: %v %v", lines, err)
	}
	if got := strings.Join(lines[0], ","); got != "order_id,server,team,plan,state,state_since,disk,snapshot_taken,safety_copy_removed_on,payment,storage_cost_usd_month,data_deletion" {
		t.Fatalf("header %s", got)
	}
	row := lines[1]
	if row[0] != o.ID || row[1] != "Team server" || row[4] != "Stopped" || row[6] != "Archived, 1.5 GB used" || row[10] != "0.09" || row[11] != "Not scheduled" {
		t.Fatalf("row %v", row)
	}
	for _, i := range []int{5, 7} {
		if at, err := time.Parse(time.RFC3339, row[i]); err != nil || !strings.HasSuffix(row[i], "Z") || at.IsZero() {
			t.Errorf("column %s: %q", lines[0][i], row[i])
		}
	}
	if row[8] != "" {
		t.Errorf("a safety copy date for a stopped server: %q", row[8])
	}
}

// Only site admins reach the card's CSV.
func TestStorageCSVOnlyForSiteAdmins(t *testing.T) {
	e := newOrderEnv(t)
	b, _, o := e.readyKeyedServer()
	dev, _ := joinTeam(t, b, "dev@example.test", "developer", "", "192.0.2.91")
	rec := dev.do("GET", "/admin/servers/storage.csv", nil)
	if rec.Code != http.StatusForbidden && rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), o.ID) {
		t.Fatalf("a team member: %d", rec.Code)
	}
	if page := dev.do("GET", "/admin/servers", nil); strings.Contains(page.Body.String(), "Servers and storage") {
		t.Fatal("a team member sees the card")
	}
	anon := e.browser("192.0.2.92")
	if rec := anon.do("GET", "/admin/servers/storage.csv", nil); rec.Code == http.StatusOK || strings.Contains(rec.Body.String(), o.ID) {
		t.Fatalf("signed out: %d", rec.Code)
	}
}

// The Total counts the rows shown, not the removed ones folded away; those
// have their own total. Rows and totals are rounded to the cent alike.
func TestStorageTotalLeavesOutRemoved(t *testing.T) {
	e := newOrderEnv(t)
	_, _, o := e.archivedServer()
	removed := o
	removed.ID, removed.Name, removed.State, removed.DeletedAt = strings.Repeat("e", 32), "Old server", orderDeleted, e.clock.Now()
	removed.VolumeState, removed.VolumeID, removed.VolumeGB = volumeKept, "v", 20
	all := []adminOrder{{Order: o}, {Order: removed}}
	v, err := e.srv.storageView(all)
	if err != nil {
		t.Fatal(err)
	}
	if v.Cost() != "$0.09" || v.RemovedCost() != "$2.00" || len(v.Removed) != 1 {
		t.Fatalf("total %s, removed %s", v.Cost(), v.RemovedCost())
	}
	// Three rows of 1/3 cent... each rounds to $0.00, and so does the total.
	odd := storageView{}
	for range 3 {
		odd.add(storageRow{CostUSD: 0.004})
	}
	if odd.Cost() != "$0.00" {
		t.Fatalf("rounded total %s", odd.Cost())
	}
}

// Snapshot taken is when the newest finished snapshot was confirmed, and
// "pending" while a newer one is being made.
func TestStorageSnapshotTaken(t *testing.T) {
	a := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	b := a.Add(48 * time.Hour)
	if r := snapshotTaken([]orderSnapshot{{RequestedAt: a.Add(-time.Hour), DoneAt: &a}}); r.at == nil || !r.at.Equal(a) || r.pending {
		t.Fatalf("finished: %+v", r)
	}
	if r := snapshotTaken([]orderSnapshot{{RequestedAt: a, DoneAt: &a}, {RequestedAt: b}}); !r.pending {
		t.Fatalf("a newer one being made: %+v", r)
	}
	if r := snapshotTaken(nil); r.at != nil || r.pending {
		t.Fatalf("none: %+v", r)
	}
}
