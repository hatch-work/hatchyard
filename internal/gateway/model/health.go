package model

import "time"

// Problem kinds (Problem.Kind).
const (
	ProblemAppFailed    = "app_failed"
	ProblemAppNotReady  = "app_not_ready"
	ProblemWakeTimeout  = "wake_timeout"
	ProblemBackupFailed = "backup_failed"
	ProblemNodeMemory   = "node_memory"
	ProblemNodeDisk     = "node_disk"
	ProblemNodeNotReady = "node_not_ready"
	ProblemDataNotReady = "data_not_ready"
	// ProblemDataConnections is a shared database instance using more
	// than 80% of its max_connections (it clears under 70%).
	ProblemDataConnections = "data_connections"
	ProblemBuildPlatform   = "build_platform"
	// ProblemArchiveSize is the tool call archive (gateway/archive.go)
	// holding more than 1 GiB; the gateway never deletes it.
	ProblemArchiveSize = "archive_size"
	// ProblemArchiveFailed is old tool call records that could not be
	// written to the archive, so they stay in the database.
	ProblemArchiveFailed = "archive_failed"
	// ProblemDataDiskMissing is a server set up with a data disk where the
	// disk is not mounted, lacks Hatchyard's marker, or k3s's storage is
	// not bound to it (docs/install.md, "A data disk").
	ProblemDataDiskMissing = "data_disk_missing"
	// ProblemDataDiskFull is the data disk over 85% full (it clears under
	// 80%).
	ProblemDataDiskFull = "data_disk_full"
	// ProblemEgressRules is the Docker edition's runner without its egress
	// rules (it stops every app until they are back).
	ProblemEgressRules = "egress_rules"
	// ProblemImageCleanup is the registry's image cleanup
	// (gateway/imagegc.go) failing several days in a row, so old images
	// stay and the registry's disk keeps filling.
	ProblemImageCleanup = "image_cleanup"
)

// Problem is one lasting problem the gateway found on its server, for the
// operators (GET /api/health/problems). It is never shown to a customer.
// It names no secret and holds no customer data beyond ids, recipe names
// and, in Detail, the names the operators need to find the problem.
type Problem struct {
	// ID is stable for as long as the problem lasts; a problem that clears
	// and comes back gets a new one.
	ID string `json:"id"`
	// Kind is one of the Problem* kinds. An app's problem may change kind
	// while it lasts (a wake that timed out, then a failed app).
	Kind string `json:"kind"`
	// Install is the gateway's install id, or "" when it is not known.
	Install string `json:"install"`
	// App is the app's id, or "" when the problem is not about one app.
	App string `json:"app"`
	// Recipe is the app's recipe, or "".
	Recipe string `json:"recipe"`
	// Since is when the gateway first saw the problem.
	Since time.Time `json:"since"`
	// Detail says what is wrong, in plain words for operators, and what
	// the gateway tried to fix it.
	Detail string `json:"detail"`
	// ClearedAt is when the problem went away; null while it lasts.
	// Cleared problems are kept for a day.
	ClearedAt *time.Time `json:"cleared_at"`
}

// LogEntry is one recent Warn or Error line of the gateway, for the
// operators (GET /api/logs/recent). Secrets are hidden as in the log
// itself, and email and IP addresses too. Attrs holds the line's other
// fields, as text.
type LogEntry struct {
	Time      time.Time         `json:"time"`
	Level     string            `json:"level"` // error or warn
	Msg       string            `json:"msg"`
	RequestID string            `json:"request_id"`
	App       string            `json:"app"`
	Recipe    string            `json:"recipe"`
	Kind      string            `json:"kind"`
	Err       string            `json:"err"`
	Attrs     map[string]string `json:"attrs"`
}
