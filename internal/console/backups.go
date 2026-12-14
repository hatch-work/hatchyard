package console

// The Backups page of a stack (docs/specs/2026-12-05-hatchyard-backups.md):
// what is backed up, the last good backup and test restore of each item,
// the next run, and for admins a restore of a snapshot they pick (never
// "the newest" by itself). Restores go through the stack's install queue
// as {kind: backup, action: restore} and are audited here, refused ones
// too, and in the gateway. The page also takes the stack's repository key
// and stack id from the gateway once and keeps them sealed; it never shows
// the key.

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

// backupLate is how old a last good backup may be before the page shows
// it as late: three missed hourly runs.
const backupLate = 3 * time.Hour

var (
	backupItemRe  = regexp.MustCompile(`^(app:[0-9a-f]{32}(/[a-z][a-z0-9-]{0,30}){0,3}|[a-z][a-z0-9-]{0,40})$`)
	backupSnapRe  = regexp.MustCompile(`^[0-9a-f]{64}$`)
	backupStackRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)
)

type backupsView struct {
	Read        bool
	Configured  bool
	Target      string
	Fingerprint string
	StackID     string
	// KeyKept says the console holds a sealed copy of the key with this
	// fingerprint; KeyOther that the one it holds is another key; KeyLost
	// that the key was taken from the stack just now but could not be
	// kept.
	KeyKept  bool
	KeyOther bool
	KeyLost  bool
	// Hosted says the console ordered the workspace's server: setting up
	// its backups is our job, not the customer's.
	Hosted     bool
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
	Problem        string
	LastVerified   string
	VerifyProblem  string
	Restorable     bool
	RunsAsRoot     bool
	// Snapshots are the regular backups to pick from, newest first;
	// Undos the copies taken just before a restore.
	Snapshots []snapRow
	Undos     []snapRow
}

type snapRow struct {
	ID, When, Size, Why string
	// Last marks the last good backup.
	Last bool
}

func (s *Server) backupsPage(w http.ResponseWriter, r *http.Request, in *Install) {
	st := stateOf(r)
	row := rowOf(*in)
	p := page{Title: "Backups", Account: st.account, CSRF: st.session.CSRF, Install: &row, Backups: &backupsView{}}
	c, ok := s.installClient(in)
	if !ok {
		p.Reach = s.keyUnreadableNote(r, in)
		s.render(w, http.StatusOK, "backups", p)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), gatewayTimeout)
	defer cancel()
	status, err := c.BackupStatus(ctx)
	if err != nil {
		p.Reach = s.reachNoteOf(r, in, err)
		s.render(w, http.StatusOK, "backups", p)
		return
	}
	admin := s.canAdmin(r)
	lost := false
	if admin && status.Configured {
		lost = !s.keepBackupKey(ctx, c, in, st.account.ID)
	}
	p.Backups = s.backupsViewOf(in, status, admin, s.canDeploy(r))
	p.Backups.KeyLost = lost
	p.Backups.Hosted = s.hosted(r.Context(), in)
	if lost {
		s.log.WarnContext(r.Context(), "backups: the console could not keep its copy of the backup key", "install_id", in.ID)
	}
	if p.Backups.Hosted && !p.Backups.Configured {
		s.log.WarnContext(r.Context(), "backups: a hosted workspace has no backups set up", "install_id", in.ID)
	}
	s.logBackupProblems(r.Context(), in, p.Backups)
	s.render(w, http.StatusOK, "backups", p)
}

// logBackupProblems writes what went wrong with a stack's backups to the
// server log. A failed try is ours to fix (the gateway tries again): the
// customer sees their last good backup, site admins the detail.
func (s *Server) logBackupProblems(ctx context.Context, in *Install, v *backupsView) {
	for _, it := range v.Items {
		if it.Problem != "" || it.VerifyProblem != "" || it.Late {
			s.log.WarnContext(ctx, "backups: an item has a problem; the customer sees its last good backup",
				"install_id", in.ID, "item", it.ID, "problem", it.Problem, "verify_problem", it.VerifyProblem, "late", it.Late)
		}
	}
	if v.CheckError != "" {
		s.log.WarnContext(ctx, "backups: the weekly check found a problem", "install_id", in.ID, "problem", v.CheckError)
	}
}

// keepBackupKey takes the stack's repository key from its gateway, if one
// is waiting, and keeps it sealed. It reports false only when a key was
// taken and could not be kept: the gateway already dropped it, so the
// admin's own copy from setup is the one that counts, and the page and
// the audit log say so.
func (s *Server) keepBackupKey(ctx context.Context, c *client.Client, in *Install, accountID int64) bool {
	k, err := c.TakeBackupKey(ctx)
	if err != nil {
		return true // none waiting (the usual case), or the gateway is busy
	}
	stack := k.StackID
	if !backupStackRe.MatchString(stack) {
		stack = ""
	}
	sealed, err := s.sealer.Seal(backupKeyAAD(in.InstallID), []byte(k.Key))
	if err == nil {
		err = s.store.PutBackupKey(in.ID, sealed, k.Fingerprint, stack, s.now())
	}
	if err != nil {
		s.audit(accountID, "backup_key_not_kept", "stack "+in.InstallID+" fingerprint "+shorten(k.Fingerprint))
		return false
	}
	s.audit(accountID, "backup_key_kept", "stack "+in.InstallID+" fingerprint "+shorten(k.Fingerprint)+" backups under "+stack)
	return true
}

func backupKeyAAD(stackID string) string { return "backup-key/" + stackID }

// whyText says in words why a snapshot was taken.
func whyText(reason string) string {
	switch reason {
	case "scheduled":
		return "hourly backup"
	case "manual":
		return "taken by hand"
	case "pre-upgrade":
		return "before an upgrade"
	case "pre-remove":
		return "before a delete"
	case "pre-restore":
		return "before a restore"
	}
	return "backup"
}

func (s *Server) backupsViewOf(in *Install, st gateway.BackupStatus, admin, deploy bool) *backupsView {
	v := &backupsView{Read: true, Configured: st.Configured, Target: shorten(st.Target), Fingerprint: shorten(st.KeyFingerprint),
		CheckError: shorten(st.CheckError), CanRestore: admin, CanBackup: deploy}
	if backupStackRe.MatchString(st.StackID) {
		v.StackID = st.StackID
	}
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
		if !it.LastVerified.IsZero() {
			row.LastVerified = day(it.LastVerified)
		}
		for _, sn := range it.Snapshots {
			if !backupSnapRe.MatchString(sn.ID) {
				continue
			}
			sr := snapRow{ID: sn.ID, When: day(sn.Time), Size: plainBytes(sn.Bytes), Why: whyText(sn.Reason), Last: sn.ID == it.LastSnapshot}
			if sn.Reason == "pre-restore" {
				row.Undos = append(row.Undos, sr)
			} else {
				row.Snapshots = append(row.Snapshots, sr)
			}
		}
		v.Items = append(v.Items, row)
	}
	return v
}

// backupRestore queues a restore of one item from the snapshot the admin
// picked: team admins only, confirmed, and only a snapshot the stack
// lists for that item. Refusals are audited too.
func (s *Server) backupRestore(w http.ResponseWriter, r *http.Request, in *Install) {
	st := stateOf(r)
	item, snap := r.PostFormValue("item"), r.PostFormValue("snapshot")
	refused := func(status int, title, msg, why string) {
		s.audit(st.account.ID, "backup_restore_refused", "stack "+in.InstallID+" item "+shorten(item)+" snapshot "+shorten(snap)+": "+why)
		s.message(w, status, title, msg)
	}
	if !s.canAdmin(r) {
		refused(http.StatusForbidden, "Only team admins can restore",
			"A restore puts an app back as it was in a backup and overwrites what it holds now, so only an admin of your team can start one. Nothing was changed.", "not an admin")
		return
	}
	if !s.recentlyConfirmed(r) {
		s.audit(st.account.ID, "backup_restore_refused", "stack "+in.InstallID+" item "+shorten(item)+" snapshot "+shorten(snap)+": not confirmed recently")
		http.Redirect(w, r, stepUpHrefFor("/installs/"+in.ID+"/backups", stepUpRestore), http.StatusSeeOther)
		return
	}
	if !backupItemRe.MatchString(item) {
		refused(http.StatusBadRequest, "That is not something to restore", "Go back to the Backups page and use its Restore button. Nothing was changed.", "bad item")
		return
	}
	if !backupSnapRe.MatchString(snap) {
		refused(http.StatusBadRequest, "Pick the backup to restore",
			"Choose one of the listed backups under Restore. Hatchyard never picks one by itself. Nothing was changed.", "no snapshot")
		return
	}
	if r.PostFormValue("confirm") != "yes" {
		refused(http.StatusBadRequest, "Tick the box to restore",
			"A restore overwrites what the app holds now with the backup. Tick the box under Restore to say that is what you want. Nothing was changed.", "not confirmed")
		return
	}
	// The snapshot must be one the stack lists for this item now.
	c, ok := s.installClient(in)
	if !ok {
		s.message(w, http.StatusBadGateway, "This workspace is setting up", s.keyUnreadableText(r, in))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), gatewayTimeout)
	defer cancel()
	status, err := c.BackupStatus(ctx)
	if err != nil {
		s.message(w, http.StatusBadGateway, "This workspace is setting up", s.problemText(r, in, err)+" Nothing was queued.")
		return
	}
	listed := false
	for _, it := range status.Items {
		if it.ID != item || !it.Restorable {
			continue
		}
		for _, sn := range it.Snapshots {
			listed = listed || sn.ID == snap
		}
	}
	if !listed {
		refused(http.StatusBadRequest, "That backup is not on the list",
			"The workspace does not list that backup for this app any more (it may have been dropped as too old). Go back to the Backups page and pick one again. Nothing was changed.", "snapshot not listed")
		return
	}
	s.queueBackup(w, r, in, gateway.InstallInput{Kind: "backup", Action: backupRestoreAction, Set: map[string]string{"item": item, "snapshot": snap}, RequestedBy: st.account.Email},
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

// backupAppName is the name of the app a backup item ("app:<id>/...") is
// of, read from the workspace; "" when it is not an app's or cannot be read.
func (s *Server) backupAppName(ctx context.Context, c *client.Client, item string) string {
	id, ok := strings.CutPrefix(item, "app:")
	if !ok {
		return ""
	}
	id, _, _ = strings.Cut(id, "/")
	a, err := c.App(ctx, id)
	if err != nil {
		return ""
	}
	return a.Name
}

func (s *Server) queueBackup(w http.ResponseWriter, r *http.Request, in *Install, req gateway.InstallInput, action, detail string) {
	st := stateOf(r)
	c, ok := s.installClient(in)
	if !ok {
		s.message(w, http.StatusBadGateway, "This workspace is setting up", s.keyUnreadableText(r, in))
		return
	}
	// A backup is the console's own work. A restore (admins only, after
	// Confirm it's you) is not a change kind either, but it overwrites
	// what an app holds: it goes as the admin, from the session.
	actx := s.asConsole(r.Context(), *in)
	if req.Action == backupRestoreAction {
		actx = client.WithActing(client.WithoutActing(r.Context()), s.actingFor(r, in))
	}
	ctx, cancel := context.WithTimeout(actx, gatewayTimeout)
	defer cancel()
	q, err := c.QueueInstall(ctx, req)
	if err != nil {
		status, msg, ok := appStoppedProblem(err, s.backupAppName(ctx, c, req.Set["item"]))
		if !ok {
			status, msg = s.appGatewayProblem(r, in, err)
		}
		s.message(w, status, "Nothing was queued", msg+" Nothing was queued.")
		return
	}
	s.readsDrop(in.ID) // the backup status is about to change
	s.audit(st.account.ID, action, detail)
	http.Redirect(w, r, "/installs/"+in.ID+"/requests/"+q.ID, http.StatusSeeOther)
}

// PutBackupKey keeps a stack's sealed repository key and stack id,
// replacing older ones.
func (st *Store) PutBackupKey(installRow string, sealed []byte, fingerprint, stackID string, at time.Time) error {
	_, err := st.db.Exec(`INSERT INTO backup_keys (install_row, sealed, fingerprint, stack_id, kept_at) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(install_row) DO UPDATE SET sealed = excluded.sealed, fingerprint = excluded.fingerprint, stack_id = excluded.stack_id, kept_at = excluded.kept_at`,
		installRow, sealed, fingerprint, stackID, ts(at))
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

// backupRestoreAction is a backup request's action that restores.
const backupRestoreAction = "restore"
