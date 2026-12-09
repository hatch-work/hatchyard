package gateway

// Backups (docs/specs/2026-12-05-hatchyard-backups.md). The gateway never
// runs a backup and never sees the target's credentials. It keeps:
//
//   - the status the agent reports (POST /api/backups/status, agent key),
//     read by the console (GET /api/backups, operator key);
//   - the stack's repository key on its one-time way to the console's
//     vault: the agent puts it (PUT /api/backups/key), the console takes
//     it once (POST /api/backups/key/take) and the gateway's copy is gone;
//   - an online copy of its own database for the agent to back up
//     (GET /api/backups/db, agent key);
//   - {kind: backup} requests in the install queue: "now" and "restore".

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"

	"github.com/hatch-work/hatchyard/internal/gateway/store"
)

const (
	backupScope   = "backups"
	backupKeyName = "repo-key-handoff"
	// BackupBundle is the queue target of every backup request: one at a
	// time per stack.
	BackupBundle = "backups"

	maxBackupItems     = 200
	maxBackupSnapshots = 60
)

var (
	// backupItemRe mirrors backup.ValidItemID (that package imports this
	// one's client, so it cannot be imported here).
	backupItemRe = regexp.MustCompile(`^(app:[0-9a-f]{32}(/[a-z][a-z0-9-]{0,30}){0,3}|[a-z][a-z0-9-]{0,40})$`)
	backupSnapRe = regexp.MustCompile(`^[0-9a-f]{8,64}$`)
	// backupFullSnapRe is a whole snapshot id, as a restore names it.
	backupFullSnapRe = regexp.MustCompile(`^[0-9a-f]{64}$`)
	backupStackRe    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)
	backupReasonRe   = regexp.MustCompile(`^[a-z][a-z-]{0,30}$`)
	backupRepoKey    = regexp.MustCompile(`^[A-Za-z0-9_-]{43,128}$`)
	backupFingerRe   = regexp.MustCompile(`^[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}$`)
)

func (g *Gateway) registerBackupAgentRoutes(mux *http.ServeMux) {
	mux.Handle("POST /api/backups/status", g.authenticate(g.agentOnly(g.apiReportBackups)))
	mux.Handle("PUT /api/backups/key", g.authenticate(g.agentOnly(g.apiPutBackupKey)))
	mux.Handle("GET /api/backups/db", g.authenticate(g.agentOnly(g.apiBackupDB)))
}

func (g *Gateway) registerBackupAPI(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/backups", g.apiBackups)
	mux.HandleFunc("POST /api/backups/key/take", g.apiTakeBackupKey)
}

// ReportBackups checks and keeps the agent's backup status.
func (g *Gateway) ReportBackups(ctx context.Context, st BackupStatus) error {
	if len(st.Items) > maxBackupItems {
		return refuse(http.StatusBadRequest, "a backup status holds at most %d items", maxBackupItems)
	}
	if st.KeyFingerprint != "" && !backupFingerRe.MatchString(st.KeyFingerprint) {
		return refuse(http.StatusBadRequest, "key_fingerprint is not a fingerprint")
	}
	if st.StackID != "" && !backupStackRe.MatchString(st.StackID) {
		return refuse(http.StatusBadRequest, "stack_id is not a stack id")
	}
	if len(st.Incomplete) > maxBackupSnapshots {
		return refuse(http.StatusBadRequest, "at most %d incomplete snapshots", maxBackupSnapshots)
	}
	for _, id := range st.Incomplete {
		if !backupFullSnapRe.MatchString(id) {
			return refuse(http.StatusBadRequest, "an incomplete snapshot has no valid id")
		}
	}
	st.Target = scrubText(st.Target, 200)
	st.CheckError = scrubText(st.CheckError, maxProgress)
	for i := range st.Items {
		it := &st.Items[i]
		if !backupItemRe.MatchString(it.ID) {
			return refuse(http.StatusBadRequest, "%q is not a backup item id", it.ID)
		}
		if it.LastSnapshot != "" && !backupSnapRe.MatchString(it.LastSnapshot) {
			return refuse(http.StatusBadRequest, "last_snapshot is not a snapshot id")
		}
		if len(it.Snapshots) > maxBackupSnapshots {
			return refuse(http.StatusBadRequest, "an item lists at most %d snapshots", maxBackupSnapshots)
		}
		for _, s := range it.Snapshots {
			if !backupFullSnapRe.MatchString(s.ID) || !backupReasonRe.MatchString(s.Reason) {
				return refuse(http.StatusBadRequest, "a listed snapshot has no valid id or reason")
			}
		}
		it.Title = scrubText(it.Title, 100)
		it.How = scrubText(it.How, 60)
		it.LastError = scrubText(it.LastError, maxProgress)
		it.VerifyError = scrubText(it.VerifyError, maxProgress)
	}
	prev, _ := g.store.BackupStatus() // none yet, or unreadable: every failure is new
	if err := g.store.PutBackupStatus(st, g.now()); err != nil {
		slog.Default().ErrorContext(ctx, "the backup status could not be stored", "kind", "backup", "install", g.installID, "err", err.Error())
		return fmt.Errorf("the backup status could not be stored: %w", err)
	}
	g.logBackupFailures(ctx, prev, st)
	return nil
}

// logBackupFailures writes one Error line for each item whose newest try
// failed and was not in the status before: the agent reports the same
// status again and again, and a failure is logged once.
func (g *Gateway) logBackupFailures(ctx context.Context, prev, st BackupStatus) {
	before := map[string]BackupItem{}
	for _, it := range prev.Items {
		before[it.ID] = it
	}
	for _, it := range st.Items {
		if it.LastError == "" {
			continue
		}
		if p, ok := before[it.ID]; ok && p.LastError != "" && p.LastTry.Equal(it.LastTry) {
			continue
		}
		attrs := []any{"kind", "backup", "item", it.ID, "install", g.installID, "err", it.LastError}
		if app, ok := strings.CutPrefix(it.ID, "app:"); ok {
			app, _, _ = strings.Cut(app, "/")
			attrs = append(attrs, "app", app, "app_name", it.Title)
		}
		slog.Default().ErrorContext(ctx, "a backup failed", attrs...)
	}
}

// BackupStatus is the latest status the agent reported; a stack whose
// agent never reported one is not configured.
func (g *Gateway) BackupStatus(ctx context.Context) (BackupStatus, error) {
	st, err := g.store.BackupStatus()
	if errors.Is(err, store.ErrNotFound) {
		return BackupStatus{Items: []BackupItem{}}, nil
	}
	if st.Items == nil {
		st.Items = []BackupItem{}
	}
	return st, err
}

func (g *Gateway) apiReportBackups(w http.ResponseWriter, r *http.Request) {
	var st BackupStatus
	if !readJSON(w, r, &st) {
		return
	}
	if err := g.ReportBackups(r.Context(), st); err != nil {
		writeQueueError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (g *Gateway) apiBackups(w http.ResponseWriter, r *http.Request) {
	st, err := g.BackupStatus(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "the backup status could not be read")
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (g *Gateway) apiPutBackupKey(w http.ResponseWriter, r *http.Request) {
	key, _ := keyFrom(r.Context())
	var in BackupKey
	if !readJSON(w, r, &in) {
		return
	}
	if !backupRepoKey.MatchString(in.Key) || !backupFingerRe.MatchString(in.Fingerprint) || (in.StackID != "" && !backupStackRe.MatchString(in.StackID)) {
		writeError(w, http.StatusBadRequest, "that is not a repository key and its fingerprint")
		return
	}
	if g.secrets == nil {
		writeError(w, http.StatusServiceUnavailable, "this gateway has no secret store")
		return
	}
	b, _ := json.Marshal(in)
	if err := g.secrets.Put(r.Context(), backupScope, backupKeyName, b); err != nil {
		writeError(w, http.StatusInternalServerError, "the key could not be kept for the console")
		return
	}
	g.audit(r.Context(), key.Name, "backups.key.put", fmt.Sprintf(`{"fingerprint":%q}`, in.Fingerprint), StatusOK, "")
	w.WriteHeader(http.StatusNoContent)
}

// TakeBackupKey hands the waiting repository key over once: it is deleted
// before it is returned, so a second take gets nothing.
func (g *Gateway) TakeBackupKey(ctx context.Context, keyName string) (BackupKey, error) {
	if g.secrets == nil {
		return BackupKey{}, refuse(http.StatusServiceUnavailable, "this gateway has no secret store")
	}
	b, err := g.secrets.Get(ctx, backupScope, backupKeyName)
	if errors.Is(err, ErrSecretNotFound) {
		return BackupKey{}, refuse(http.StatusNotFound, "no backup key is waiting: it was taken already, or backups are not set up on the box")
	}
	if err != nil {
		return BackupKey{}, errors.New("the waiting backup key could not be opened")
	}
	var k BackupKey
	if json.Unmarshal(b, &k) != nil {
		return BackupKey{}, errors.New("the waiting backup key is damaged")
	}
	if err := g.secrets.Delete(ctx, backupScope, backupKeyName); err != nil {
		return BackupKey{}, errors.New("the waiting backup key could not be dropped, so it was not handed over")
	}
	g.audit(ctx, keyName, "backups.key.take", fmt.Sprintf(`{"fingerprint":%q}`, k.Fingerprint), StatusOK, "")
	return k, nil
}

func (g *Gateway) apiTakeBackupKey(w http.ResponseWriter, r *http.Request) {
	key, _ := keyFrom(r.Context())
	k, err := g.TakeBackupKey(r.Context(), key.Name)
	if err != nil {
		writeQueueError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, k)
}

func (g *Gateway) apiBackupDB(w http.ResponseWriter, r *http.Request) {
	key, _ := keyFrom(r.Context())
	w.Header().Set("Content-Type", "application/octet-stream")
	// Content-Length lets the agent tell a whole copy from one cut short.
	setLen := func(n int64) { w.Header().Set("Content-Length", strconv.FormatInt(n, 10)) }
	if err := g.store.Snapshot(r.Context(), os.TempDir(), w, setLen); err != nil {
		g.audit(r.Context(), key.Name, "backups.db", "{}", StatusHandlerError, err.Error())
		// Headers may be gone already; a broken body tells the agent.
		http.Error(w, "the database could not be copied", http.StatusInternalServerError)
		return
	}
	g.audit(r.Context(), key.Name, "backups.db", "{}", StatusOK, "")
}

// checkBackupRequest checks a {kind: backup} request: action now (item
// optional: all items) or restore (item required, snapshot optional:
// the newest), and no other settings.
func checkBackupRequest(in InstallInput) error {
	switch in.Action {
	case "now", "restore":
	default:
		return refuse(http.StatusBadRequest, "a backup request's action is now or restore")
	}
	if in.App != "" || in.Purge || (in.Bundle != "" && in.Bundle != BackupBundle) {
		return refuse(http.StatusBadRequest, "a backup request names an item in set, and nothing else")
	}
	for k := range in.Set {
		if k != "item" && k != "snapshot" {
			return refuse(http.StatusBadRequest, "a backup request takes only item and snapshot")
		}
	}
	item, snap := in.Set["item"], in.Set["snapshot"]
	if item != "" && !backupItemRe.MatchString(item) {
		return refuse(http.StatusBadRequest, "%q is not a backup item", item)
	}
	if snap != "" && !backupSnapRe.MatchString(snap) {
		return refuse(http.StatusBadRequest, "%q is not a snapshot id", snap)
	}
	if in.Action == "restore" && (item == "" || !backupFullSnapRe.MatchString(snap)) {
		return refuse(http.StatusBadRequest, "a restore names the item and the full id of the snapshot to restore; it never picks one by itself")
	}
	if in.Action == "now" && snap != "" {
		return refuse(http.StatusBadRequest, "a backup takes no snapshot id")
	}
	return nil
}
