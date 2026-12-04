package console

// The Backups page of a stack (docs/specs/2026-12-05-hatchyard-backups.md):
// what is backed up, the last good backup and test restore of each item,
// the next run, and for admins a Restore button. Restores go through the
// stack's install queue as {kind: backup, action: restore} and are audited
// here and in the gateway. The page also takes the stack's repository key
// from the gateway once and keeps it sealed; it never shows it.

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"regexp"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

// backupLate is how old a last good backup may be before the page shows
// it as late: three missed hourly runs.
const backupLate = 3 * time.Hour

var (
	backupItemRe = regexp.MustCompile(`^(app:[0-9a-f]{32}(/[a-z][a-z0-9-]{0,30}){0,3}|[a-z][a-z0-9-]{0,40})$`)
	backupSnapRe = regexp.MustCompile(`^[0-9a-f]{8,64}$`)
)

type backupsView struct {
	Read        bool
	Configured  bool
	Target      string
	Fingerprint string
	// KeyKept says the console holds a sealed copy of the key with this
	// fingerprint; KeyOther that the one it holds is another key.
	KeyKept    bool
	KeyOther   bool
	NextRun    string
	LastCheck  string
	CheckError string
	Items      []backupRow
	CanRestore bool
	CanBackup  bool
}

type backupRow struct {
	ID, Title, How string
	LastGood       string
	Late           bool
	Snapshot       string
	Problem        string
	LastVerified   string
	VerifyProblem  string
	Restorable     bool
	RunsAsRoot     bool
}

func (s *Server) backupsPage(w http.ResponseWriter, r *http.Request, in *Install) {
	st := stateOf(r)
	row := rowOf(*in)
	p := page{Title: "Backups", Account: st.account, CSRF: st.session.CSRF, Install: &row, Backups: &backupsView{}}
	c, ok := s.installClient(in)
	if !ok {
		p.Error = keyUnreadable
		s.render(w, http.StatusOK, "backups", p)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), gatewayTimeout)
	defer cancel()
	status, err := c.BackupStatus(ctx)
	if err != nil {
		p.Error = gatewayReadProblem(err)
		s.render(w, http.StatusOK, "backups", p)
		return
	}
	admin := s.canCleanUp(r)
	if admin && status.Configured {
		s.keepBackupKey(ctx, c, in, st.account.ID)
	}
	p.Backups = s.backupsViewOf(in, status, admin, s.canDeploy(r))
	s.render(w, http.StatusOK, "backups", p)
}

// keepBackupKey takes the stack's repository key from its gateway, if one
// is waiting, and keeps it sealed. A key that cannot be kept is left
// nowhere: the gateway already dropped it, and the admin's own copy from
// setup is the one that counts; the audit log says so.
func (s *Server) keepBackupKey(ctx context.Context, c *client.Client, in *Install, accountID int64) {
	k, err := c.TakeBackupKey(ctx)
	if err != nil {
		return // none waiting (the usual case), or the gateway is busy
	}
	sealed, err := s.sealer.Seal(backupKeyAAD(in.InstallID), []byte(k.Key))
	if err == nil {
		err = s.store.PutBackupKey(in.ID, sealed, k.Fingerprint, s.now())
	}
	if err != nil {
		s.audit(accountID, "backup_key_not_kept", "stack "+in.InstallID+" fingerprint "+shorten(k.Fingerprint))
		return
	}
	s.audit(accountID, "backup_key_kept", "stack "+in.InstallID+" fingerprint "+shorten(k.Fingerprint))
}

func backupKeyAAD(stackID string) string { return "backup-key/" + stackID }

func (s *Server) backupsViewOf(in *Install, st gateway.BackupStatus, admin, deploy bool) *backupsView {
	v := &backupsView{Read: true, Configured: st.Configured, Target: shorten(st.Target), Fingerprint: shorten(st.KeyFingerprint),
		CheckError: shorten(st.CheckError), CanRestore: admin, CanBackup: deploy}
	if fp, ok, err := s.store.BackupKeyFingerprint(in.ID); err == nil && ok {
		v.KeyKept = fp == st.KeyFingerprint
		v.KeyOther = fp != st.KeyFingerprint
	}
	if !st.NextRun.IsZero() {
		v.NextRun = day(st.NextRun)
	}
	if !st.LastCheck.IsZero() {
		v.LastCheck = day(st.LastCheck)
	}
	now := s.now()
	for _, it := range st.Items {
		if !backupItemRe.MatchString(it.ID) {
			continue
		}
		row := backupRow{ID: it.ID, Title: shorten(it.Title), How: shorten(it.How), Problem: shorten(it.LastError),
			VerifyProblem: shorten(it.VerifyError), Restorable: it.Restorable, RunsAsRoot: it.RunsAsRoot}
		if !it.LastGood.IsZero() {
			row.LastGood = day(it.LastGood)
			row.Late = now.Sub(it.LastGood) > backupLate
		}
		if backupSnapRe.MatchString(it.LastSnapshot) {
			row.Snapshot = it.LastSnapshot[:8]
		}
		if !it.LastVerified.IsZero() {
			row.LastVerified = day(it.LastVerified)
		}
		v.Items = append(v.Items, row)
	}
	return v
}

// backupRestore queues a restore of one item: team admins only, with the
// box asked to confirm.
func (s *Server) backupRestore(w http.ResponseWriter, r *http.Request, in *Install) {
	st := stateOf(r)
	if !s.canCleanUp(r) {
		s.message(w, http.StatusForbidden, "Only team admins can restore",
			"A restore puts an app back as it was in a backup and overwrites what it holds now, so only an admin of your team can start one. Nothing was changed.")
		return
	}
	item, snap := r.PostFormValue("item"), r.PostFormValue("snapshot")
	if !backupItemRe.MatchString(item) || (snap != "" && !backupSnapRe.MatchString(snap)) {
		s.message(w, http.StatusBadRequest, "That is not something to restore", "Go back to the Backups page and use its Restore button. Nothing was changed.")
		return
	}
	if r.PostFormValue("confirm") != "yes" {
		s.message(w, http.StatusBadRequest, "Tick the box to restore",
			"A restore overwrites what the app holds now with the backup. Tick the box under Restore to say that is what you want. Nothing was changed.")
		return
	}
	set := map[string]string{"item": item}
	if snap != "" {
		set["snapshot"] = snap
	}
	s.queueBackup(w, r, in, gateway.InstallInput{Kind: "backup", Action: "restore", Set: set, RequestedBy: st.account.Email},
		"backup_restore_queued", "stack "+in.InstallID+" item "+item+" snapshot "+snap)
}

// backupNow queues a backup of one item, or all of them: admins and
// developers.
func (s *Server) backupNow(w http.ResponseWriter, r *http.Request, in *Install) {
	st := stateOf(r)
	if !s.canDeploy(r) {
		s.deployRefused(w)
		return
	}
	item := r.PostFormValue("item")
	set := map[string]string{}
	if item != "" {
		if !backupItemRe.MatchString(item) {
			s.message(w, http.StatusBadRequest, "That is not something to back up", "Go back to the Backups page and use its buttons. Nothing was changed.")
			return
		}
		set["item"] = item
	}
	s.queueBackup(w, r, in, gateway.InstallInput{Kind: "backup", Action: "now", Set: set, RequestedBy: st.account.Email},
		"backup_queued", "stack "+in.InstallID+" item "+item)
}

func (s *Server) queueBackup(w http.ResponseWriter, r *http.Request, in *Install, req gateway.InstallInput, action, detail string) {
	st := stateOf(r)
	c, ok := s.installClient(in)
	if !ok {
		s.message(w, http.StatusBadGateway, "The stack cannot be reached", keyUnreadable)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), gatewayTimeout)
	defer cancel()
	q, err := c.QueueInstall(ctx, req)
	if err != nil {
		status, msg := appGatewayProblem(err)
		s.message(w, status, "Nothing was queued", msg+" Nothing was queued.")
		return
	}
	s.audit(st.account.ID, action, detail)
	http.Redirect(w, r, "/installs/"+in.ID+"/requests/"+q.ID, http.StatusSeeOther)
}

// PutBackupKey keeps a stack's sealed repository key, replacing an older one.
func (st *Store) PutBackupKey(installRow string, sealed []byte, fingerprint string, at time.Time) error {
	_, err := st.db.Exec(`INSERT INTO backup_keys (install_row, sealed, fingerprint, kept_at) VALUES (?, ?, ?, ?)
		ON CONFLICT(install_row) DO UPDATE SET sealed = excluded.sealed, fingerprint = excluded.fingerprint, kept_at = excluded.kept_at`,
		installRow, sealed, fingerprint, ts(at))
	return err
}

// BackupKeyFingerprint is the fingerprint of the key kept for a stack.
func (st *Store) BackupKeyFingerprint(installRow string) (string, bool, error) {
	var fp string
	err := st.db.QueryRow(`SELECT fingerprint FROM backup_keys WHERE install_row = ?`, installRow).Scan(&fp)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return fp, err == nil, err
}
