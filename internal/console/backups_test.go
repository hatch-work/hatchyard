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
	if !strings.Contains(body, "not set up on this stack yet") || strings.Contains(body, "Restore</button>") {
		t.Fatalf("not set up page:\n%s", body)
	}

	now := f.e.srv.now()
	f.g.backups = gateway.BackupStatus{Configured: true, Target: "bucket b at fra1.digitaloceanspaces.com", KeyFingerprint: "ab12-cd34-ef56",
		NextRun: now.Add(20 * time.Minute), Items: []gateway.BackupItem{
			{ID: "gateway", Title: "Hatchyard's own database", How: "a copy of its database", LastGood: now.Add(-time.Hour), LastSnapshot: strings.Repeat("a", 64), Restorable: false},
			{ID: "app:0123456789abcdef0123456789abcdef", Title: "db", How: "database dump", LastGood: now.Add(-5 * time.Hour), LastSnapshot: strings.Repeat("b", 64), Restorable: true, LastVerified: now.Add(-time.Hour)},
			{ID: "gitea", Title: "Gitea", How: "Gitea's own dump", LastError: "the bucket said no", Restorable: true},
			{ID: "bad id;", Title: "evil"},
		}}
	f.g.backupKey = &gateway.BackupKey{Key: testBackupKey, Fingerprint: "ab12-cd34-ef56"}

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
	for _, want := range []string{"Late: backups should run every hour", "The last try failed", "the bucket said no", "Restore</button>", "hatchyard backup restore gateway"} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	if strings.Contains(body, "evil") {
		t.Error("an item with a bad id was shown")
	}
	if strings.Contains(strings.ToLower(body), "railway") {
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
	if len(f.g.queued) != 0 {
		t.Fatalf("queued %+v", f.g.queued)
	}
	rec = f.admin.do("POST", restore, url.Values{"csrf": {tok}, "item": {item}, "confirm": {"yes"}})
	if rec.Code != http.StatusSeeOther || len(f.g.queued) != 1 {
		t.Fatalf("restore: %d %+v", rec.Code, f.g.queued)
	}
	if q := f.g.queued[0]; q.Kind != "backup" || q.Action != "restore" || q.Set["item"] != item || q.RequestedBy != "boss@example.test" {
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
