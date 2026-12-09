package console

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

const testBackupKey = "uK3nB0d1y9QpXv4mZr7sTt2wYa5cEe8gHh6jLl0nPp1"

func TestBackupsPage(t *testing.T) {
	f := newAppTeam(t)
	path := "/installs/" + f.adminIn + "/backups"

	// Not set up: plain words, how to set it up, no buttons.
	body := f.admin.do("GET", path, nil).Body.String()
	if !strings.Contains(body, "not set up on this workspace yet") || strings.Contains(body, "Restore</button>") {
		t.Fatalf("not set up page:\n%s", body)
	}

	now := f.e.srv.now()
	f.g.backups = gateway.BackupStatus{Configured: true, Target: "bucket b at fra1.digitaloceanspaces.com", KeyFingerprint: "ab12-cd34-ef56",
		NextRun: now.Add(20 * time.Minute), Items: []gateway.BackupItem{
			{ID: "gateway", Title: "Hatchyard's own database", How: "a copy of its database", LastGood: now.Add(-time.Hour), LastSnapshot: strings.Repeat("a", 64), Restorable: false},
			{ID: "app:0123456789abcdef0123456789abcdef", Title: "db", How: "database dump", LastGood: now.Add(-5 * time.Hour), LastSnapshot: strings.Repeat("b", 64), Restorable: true, LastVerified: now.Add(-time.Hour),
				Snapshots: []gateway.BackupSnapshot{
					{ID: strings.Repeat("c", 64), Time: now.Add(-time.Hour), Bytes: 2048, Reason: "pre-restore"},
					{ID: strings.Repeat("b", 64), Time: now.Add(-5 * time.Hour), Bytes: 4 << 20, Reason: "scheduled"},
					{ID: strings.Repeat("d", 64), Time: now.Add(-6 * time.Hour), Bytes: 4 << 20, Reason: "pre-upgrade"},
				}},
			{ID: "gitea", Title: "Gitea", How: "Gitea's own dump", LastError: "the bucket said no", Restorable: true},
			{ID: "bad id;", Title: "evil"},
		}}
	f.g.backups.StackID = "stack-one"
	f.g.backupKey = &gateway.BackupKey{Key: testBackupKey, Fingerprint: "ab12-cd34-ef56", StackID: "stack-one"}

	// A developer sees the page and the backup button, but no restore and
	// does not take the key.
	body = f.dev.do("GET", "/installs/"+f.devIn+"/backups", nil).Body.String()
	if !strings.Contains(body, "Back up everything now") || strings.Contains(body, "Restore</button>") || f.g.backupKey == nil {
		t.Fatalf("developer page:\n%s", body)
	}

	// The admin's visit takes the key, seals it and never shows it.
	rec := f.admin.do("GET", path, nil)
	body = rec.Body.String()
	if rec.Code != http.StatusOK || f.g.backupKey != nil {
		t.Fatalf("admin page %d, key left %v", rec.Code, f.g.backupKey)
	}
	if strings.Contains(body, testBackupKey) || !strings.Contains(body, "keeps a sealed copy too") {
		t.Fatalf("key handling on the page:\n%s", body)
	}
	var sealed []byte
	f.e.store.db.QueryRow(`SELECT sealed FROM backup_keys`).Scan(&sealed)
	if len(sealed) == 0 || strings.Contains(string(sealed), testBackupKey) {
		t.Fatal("the key is not kept sealed")
	}
	var audits int
	f.e.store.db.QueryRow(`SELECT count(*) FROM audit WHERE action = 'backup_key_kept' AND detail NOT LIKE '%` + testBackupKey + `%'`).Scan(&audits)
	if audits != 1 {
		t.Fatalf("key audits %d", audits)
	}
	var stack string
	f.e.store.db.QueryRow(`SELECT stack_id FROM backup_keys`).Scan(&stack)
	if stack != "stack-one" {
		t.Errorf("kept stack id %q", stack)
	}
	for _, want := range []string{"Last backup: ", "Restore</button>", "hatchyard backup restore gateway",
		"(last good)", "4.0 MB, hourly backup", "before an upgrade", "Copies taken just before a restore", "2.0 KB, before a restore", "--from-stack stack-one", "Choose a backup"} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	// A failed or late try is ours to fix: the customer sees the last
	// good backup, in no red, and not why.
	for _, bad := range []string{"Late", "last try failed", "the bucket said no", "pill-bad", "For site admins"} {
		if strings.Contains(body, bad) {
			t.Errorf("the team admin's page shows %q", bad)
		}
	}
	// A site admin sees the detail.
	if _, err := f.e.store.db.Exec(`UPDATE accounts SET admin = 1 WHERE id = ?`, f.adminID); err != nil {
		t.Fatal(err)
	}
	body = f.admin.do("GET", path, nil).Body.String()
	for _, want := range []string{"For site admins: late, backups should run every hour.", "For site admins: the last try failed: the bucket said no"} {
		if !strings.Contains(body, want) {
			t.Errorf("the site admin's page lacks %q", want)
		}
	}
	if _, err := f.e.store.db.Exec(`UPDATE accounts SET admin = 0 WHERE id = ?`, f.adminID); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(body, "evil") {
		t.Error("an item with a bad id was shown")
	}
	if strings.Contains(strings.ToLower(body), "rail"+"way") {
		t.Error("the page names another product")
	}

	// Restores: admins only, confirmed, valid ids, audited.
	restore := path + "/restore"
	item := "app:0123456789abcdef0123456789abcdef"
	if rec := f.dev.do("POST", "/installs/"+f.devIn+"/backups/restore", url.Values{"csrf": {f.dev.csrf("/installs/" + f.devIn + "/backups")}, "item": {item}, "confirm": {"yes"}}); rec.Code != http.StatusForbidden {
		t.Fatalf("developer restore: %d", rec.Code)
	}
	tok := f.admin.csrf(path)
	if rec := f.admin.do("POST", restore, url.Values{"csrf": {tok}, "item": {item}}); rec.Code != http.StatusBadRequest {
		t.Fatalf("unconfirmed restore: %d", rec.Code)
	}
	if rec := f.admin.do("POST", restore, url.Values{"csrf": {tok}, "item": {"gitea; rm -rf /"}, "confirm": {"yes"}}); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad item: %d", rec.Code)
	}
	// Never "the newest": no snapshot, or one the stack does not list
	// for this item, is refused.
	if rec := f.admin.do("POST", restore, url.Values{"csrf": {tok}, "item": {item}, "confirm": {"yes"}}); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "never picks one by itself") {
		t.Fatalf("restore without a snapshot: %d", rec.Code)
	}
	if rec := f.admin.do("POST", restore, url.Values{"csrf": {tok}, "item": {item}, "snapshot": {strings.Repeat("e", 64)}, "confirm": {"yes"}}); rec.Code != http.StatusBadRequest {
		t.Fatalf("an unlisted snapshot: %d", rec.Code)
	}
	if rec := f.admin.do("POST", restore, url.Values{"csrf": {tok}, "item": {"gateway"}, "snapshot": {strings.Repeat("a", 64)}, "confirm": {"yes"}}); rec.Code != http.StatusBadRequest {
		t.Fatalf("a restore of an item the console cannot restore: %d", rec.Code)
	}
	if len(f.g.queued) != 0 {
		t.Fatalf("queued %+v", f.g.queued)
	}
	f.e.store.db.QueryRow(`SELECT count(*) FROM audit WHERE action = 'backup_restore_refused'`).Scan(&audits)
	if audits < 6 {
		t.Errorf("refused restores audited: %d", audits)
	}
	undo := strings.Repeat("c", 64)
	rec = f.admin.do("POST", restore, url.Values{"csrf": {tok}, "item": {item}, "snapshot": {undo}, "confirm": {"yes"}})
	if rec.Code != http.StatusSeeOther || len(f.g.queued) != 1 {
		t.Fatalf("restore: %d %+v", rec.Code, f.g.queued)
	}
	if q := f.g.queued[0]; q.Kind != "backup" || q.Action != "restore" || q.Set["item"] != item || q.Set["snapshot"] != undo || q.RequestedBy != "boss@example.test" {
		t.Fatalf("queued %+v", q)
	}
	f.e.store.db.QueryRow(`SELECT count(*) FROM audit WHERE action = 'backup_restore_queued'`).Scan(&audits)
	if audits != 1 {
		t.Fatalf("restore audits %d", audits)
	}

	// Backup now: developers can.
	rec = f.dev.do("POST", "/installs/"+f.devIn+"/backups/now", url.Values{"csrf": {f.dev.csrf("/installs/" + f.devIn + "/backups")}})
	if rec.Code != http.StatusSeeOther || len(f.g.queued) != 2 || f.g.queued[1].Action != "now" {
		t.Fatalf("backup now: %d %+v", rec.Code, f.g.queued)
	}
	if rec := f.con.do("POST", "/installs/"+f.conIn+"/backups/now", url.Values{"csrf": {f.con.csrf("/installs/" + f.conIn + "/backups")}}); rec.Code != http.StatusForbidden {
		t.Fatalf("contributor backup now: %d", rec.Code)
	}
}

// A failed test restore or weekly check is ours to fix: the customer sees
// no red and no detail; a site admin sees the detail.
func TestBackupsProblemsAreForSiteAdmins(t *testing.T) {
	f := newAppTeam(t)
	path := "/installs/" + f.adminIn + "/backups"
	now := f.e.srv.now()
	f.g.backups = gateway.BackupStatus{Configured: true, Target: "bucket b", KeyFingerprint: "ab12", CheckError: "pack 7 is damaged",
		Items: []gateway.BackupItem{{ID: "gitea", Title: "Gitea", How: "Gitea's own dump", LastGood: now.Add(-time.Hour),
			LastSnapshot: strings.Repeat("a", 64), VerifyError: "the dump would not load", Restorable: true}}}
	body := f.con.do("GET", "/installs/"+f.conIn+"/backups", nil).Body.String()
	if !strings.Contains(body, `<span class="pill pill-ok">Last backup: `) {
		t.Errorf("the customer does not see the last backup:\n%s", body)
	}
	for _, bad := range []string{"pill-bad", "pack 7 is damaged", "would not load", "found a problem", "Could not be put back"} {
		if strings.Contains(body, bad) {
			t.Errorf("the customer sees %q", bad)
		}
	}
	if _, err := f.e.store.db.Exec(`UPDATE accounts SET admin = 1 WHERE id = ?`, f.adminID); err != nil {
		t.Fatal(err)
	}
	body = f.admin.do("GET", path, nil).Body.String()
	for _, want := range []string{"For site admins: the weekly check of the backups found a problem: pack 7 is damaged",
		"For site admins: the test restore did not work: the dump would not load"} {
		if !strings.Contains(body, want) {
			t.Errorf("the site admin does not see %q", want)
		}
	}
	if strings.Contains(body, "pill-bad") {
		t.Error("the site admin's page has a red pill")
	}
}

// Where backups are kept is ours to know: only site admins see the target.
func TestBackupsTargetIsForSiteAdmins(t *testing.T) {
	f := newAppTeam(t)
	path := "/installs/" + f.adminIn + "/backups"
	f.g.backups = gateway.BackupStatus{Configured: true, Target: "bucket b at storage.example.test", KeyFingerprint: "ab12"}
	if body := f.admin.do("GET", path, nil).Body.String(); strings.Contains(body, "storage.example.test") || !strings.Contains(body, "backs itself up every hour") {
		t.Errorf("the customer sees the target:\n%s", body)
	}
	if _, err := f.e.store.db.Exec(`UPDATE accounts SET admin = 1 WHERE id = ?`, f.adminID); err != nil {
		t.Fatal(err)
	}
	if body := f.admin.do("GET", path, nil).Body.String(); !strings.Contains(body, "to bucket b at storage.example.test (shown to site admins only)") {
		t.Error("a site admin does not see the target")
	}
}

// Backups not set up: on a workspace the console ordered it is our job,
// so the customer reads when they start; on one they run themselves it
// needs their input, in the attention tone, never the error style.
func TestBackupsNotSetUpHostedOrSelfHosted(t *testing.T) {
	f := newAppTeam(t)
	path := "/installs/" + f.adminIn + "/backups"
	body := f.admin.do("GET", path, nil).Body.String()
	if !strings.Contains(body, `<p class="callout callout-warn" role="status"><strong>Needs your input.</strong> Backups are not set up on this workspace yet.`) ||
		!strings.Contains(body, "hatchyard backup setup") || strings.Contains(body, `class="error"`) {
		t.Errorf("self-hosted, not set up:\n%s", body)
	}
	now := ts(f.e.clock.Now())
	if _, err := f.e.store.db.Exec(`INSERT INTO orders (id, account_id, team_id, name, state, token_expires_at, region, size, image, install_row, created_at, updated_at)
		VALUES (?, ?, ?, 'Hosted box', 'ready', ?, 'nyc3', 's-2vcpu-4gb', 'ubuntu-24-04-x64', ?, ?, ?)`,
		strings.Repeat("e", 32), f.adminID, teamOf(t, f.e, f.adminID), now, f.adminIn, now, now); err != nil {
		t.Fatal(err)
	}
	body = f.admin.do("GET", path, nil).Body.String()
	if !strings.Contains(body, "Backups start within a day of setup.") {
		t.Errorf("hosted, not set up:\n%s", body)
	}
	for _, bad := range []string{"not set up", "Needs your input", "lose its data", "hatchyard backup setup", "For site admins"} {
		if strings.Contains(body, bad) {
			t.Errorf("hosted: the customer reads %q", bad)
		}
	}
	if _, err := f.e.store.db.Exec(`UPDATE accounts SET admin = 1 WHERE id = ?`, f.adminID); err != nil {
		t.Fatal(err)
	}
	if body := f.admin.do("GET", path, nil).Body.String(); !strings.Contains(body, "For site admins: backups are not set up on this workspace yet.") {
		t.Error("hosted: a site admin does not see the real state")
	}
}
