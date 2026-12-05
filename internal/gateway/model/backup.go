package model

import "time"

// BackupStatus is what the agent on the box reports about the stack's
// backups (docs/specs/2026-12-05-hatchyard-backups.md). It names no
// credential and no key: the target is described in words, and the
// repository key only by its fingerprint.
type BackupStatus struct {
	// Configured is false until hatchyard backup setup has run on the box.
	Configured bool `json:"configured"`
	// Target describes where backups go, such as "bucket hatchyard-backups
	// at fra1.digitaloceanspaces.com". Never a key.
	Target string `json:"target,omitempty"`
	// KeyFingerprint names the repository key without giving it away, so
	// an admin can tell which saved key opens these backups.
	KeyFingerprint string    `json:"key_fingerprint,omitempty"`
	NextRun        time.Time `json:"next_run,omitzero"`
	LastPrune      time.Time `json:"last_prune,omitzero"`
	LastCheck      time.Time `json:"last_check,omitzero"`
	CheckError     string    `json:"check_error,omitempty"`
	// StackID names this stack's snapshots in the repository. It stays
	// the same when the stack moves to a new box, so the new box can find
	// them (hatchyard backup restore --from-stack).
	StackID string `json:"stack_id,omitempty"`
	// Incomplete are snapshots a failed backup left that could not be
	// deleted yet; they are never offered for a restore and are deleted
	// at the next run.
	Incomplete []string     `json:"incomplete,omitempty"`
	Items      []BackupItem `json:"items"`
	ReportedAt time.Time    `json:"reported_at,omitzero"`
}

// BackupSnapshot is one saved copy of an item, as an admin picks it for a
// restore.
type BackupSnapshot struct {
	ID    string    `json:"id"`
	Time  time.Time `json:"time"`
	Bytes int64     `json:"bytes"`
	// Reason is scheduled, manual, pre-upgrade, pre-remove or
	// pre-restore: a pre-restore copy is what an item held just before a
	// restore, kept so the restore can be undone.
	Reason string `json:"reason"`
}

// BackupItem is one thing backed up on its own: an app, a platform tool or
// the gateway.
type BackupItem struct {
	// ID is app:<app id>, app:<app id>/<alias> for an app's dependency,
	// or a platform tool's name (gitea, jenkins, registry) or gateway.
	ID string `json:"id"`
	// Title is the plain name people see: the app's name, "Gitea".
	Title string `json:"title"`
	// How is "database dump", "files" or "tool dump", in words.
	How          string    `json:"how"`
	LastGood     time.Time `json:"last_good,omitzero"`
	LastSnapshot string    `json:"last_snapshot,omitempty"`
	LastBytes    int64     `json:"last_bytes,omitempty"`
	LastTry      time.Time `json:"last_try,omitzero"`
	LastError    string    `json:"last_error,omitempty"`
	LastVerified time.Time `json:"last_verified,omitzero"`
	VerifyError  string    `json:"verify_error,omitempty"`
	// RunsAsRoot says the backup pod reads the volume as root, because
	// the app itself runs as root.
	RunsAsRoot bool `json:"runs_as_root,omitempty"`
	// Restorable is false for an item Hatchyard cannot put back by itself
	// yet (Gitea's dump, the gateway): its snapshot can still be saved to
	// a file on the box.
	Restorable bool `json:"restorable"`
	// Snapshots are the item's newest snapshots, newest first, to pick
	// one for a restore; pre-restore copies are among them, marked by
	// their reason.
	Snapshots []BackupSnapshot `json:"snapshots,omitempty"`
}

// BackupKey is the stack's repository key on its one-time way from the box
// to the console's vault, with the stack id its snapshots are kept under.
type BackupKey struct {
	Key         string `json:"key"`
	Fingerprint string `json:"fingerprint"`
	StackID     string `json:"stack_id,omitempty"`
}
