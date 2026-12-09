package model

import "time"

// Build states. A build is queued, then running, then one of the three
// final states.
const (
	BuildQueued    = "queued"
	BuildRunning   = "running"
	BuildSucceeded = "succeeded"
	BuildFailed    = "failed"
	BuildCancelled = "cancelled"
)

// Build phases while running: plan reads the repository's
// .hatchyard/pipeline.yaml, build runs the clone and kaniko Job, scan the
// trivy Job, deploy hands the image to ArgoCD.
const (
	PhasePlan   = "plan"
	PhaseBuild  = "build"
	PhaseScan   = "scan"
	PhaseDeploy = "deploy"
)

// Build triggers.
const (
	TriggerPush   = "push"
	TriggerManual = "manual"
)

// Build is one build in the gateway's build queue (internal/builds). It
// holds no secret: tokens are minted or read when a phase starts, and the
// log is scrubbed of them before it is stored.
type Build struct {
	ID     int64  `json:"id"`
	Repo   string `json:"repo"` // org/name in the stack's Gitea
	Commit string `json:"commit"`
	Ref    string `json:"ref"`
	// Component is the component of a repository with several images
	// (.hatchyard/pipeline.yaml components), or "".
	Component string `json:"component,omitempty"`
	// Dockerfile and Context are from the repository root. Empty until the
	// plan phase fills them in, unless the request gave them.
	Dockerfile string `json:"dockerfile,omitempty"`
	Context    string `json:"context,omitempty"`
	// Planned is set once the plan phase has run (or was not needed).
	Planned bool `json:"-"`
	// Image is where the image is pushed, with the commit as its tag.
	Image string `json:"image,omitempty"`
	// App is the ArgoCD application the build deploys to.
	App         string `json:"app,omitempty"`
	Trigger     string `json:"trigger"`
	RequestedBy string `json:"requested_by,omitempty"`
	// RequestID is the X-Request-ID of the request that queued the build
	// (a push's webhook delivery, or builds.start): the build's log lines
	// carry it.
	RequestID string `json:"request_id,omitempty"`
	State     string `json:"state"`
	Phase     string `json:"phase,omitempty"`
	// Job is the Kubernetes Job of the current phase.
	Job string `json:"job,omitempty"`
	// Attempts counts the Jobs started for this build, also after a
	// gateway restart.
	Attempts int `json:"attempts,omitempty"`
	// Digest is the pushed image's digest, once known.
	Digest string `json:"digest,omitempty"`
	// Message says in plain words how it ended, or what it is doing.
	Message string `json:"message,omitempty"`
	// CancelRequested is set by builds.cancel for a running build.
	CancelRequested bool      `json:"cancel_requested,omitempty"`
	CreatedAt       time.Time `json:"created_at"`
	StartedAt       time.Time `json:"started_at,omitempty"`
	FinishedAt      time.Time `json:"finished_at,omitempty"`
	UpdatedAt       time.Time `json:"updated_at"`
}

// Final reports whether the build has ended.
func (b Build) Final() bool {
	return b.State == BuildSucceeded || b.State == BuildFailed || b.State == BuildCancelled
}
