package model

import (
	"fmt"
	"strings"
	"time"
)

// The uptime probe (gateway/probe.go): every ProbeInterval the gateway asks
// each running app's public address for its health path, through Traefik
// and the front door, the way a visitor would. It only observes: it never
// restarts, moves or resizes anything.
const (
	// ProbeInterval is how often each app is probed.
	ProbeInterval = time.Minute
	// ProbeTimeout bounds one probe, redirects included.
	ProbeTimeout = 10 * time.Second
	// ProbeFailsDown failed checks in a row make an app not answering
	// (HealthDown) and open an incident.
	ProbeFailsDown = 3
	// ProbeOksUp good checks in a row make it answer again (HealthUp) and
	// close the incident.
	ProbeOksUp = 2
	// ProbeIncidentKeepDays is how long an ended incident is kept. They
	// are records, not customer data; an open one is never pruned.
	ProbeIncidentKeepDays = 90
	// ProbeUnknownGrace is how long an app may stay HealthUnknown after
	// its last deploy or change of state (or the probe's start) before
	// its first checks settle it. No incident opens within it.
	ProbeUnknownGrace = 5 * time.Minute
	// ProbeConcurrency is how many probes run at once.
	ProbeConcurrency = 8
	// ProbeMaxPerRound is how many apps one round probes at most; the ones
	// checked longest ago go first, so every app gets its turn.
	ProbeMaxPerRound = 200
	// ProbeBodyCap is how much of an answer's body a probe reads.
	ProbeBodyCap = 4 << 10
	// ProbeMaxRedirects is how many redirects on the same address a probe
	// follows. A redirect to another host is never followed: the answer
	// itself counts.
	ProbeMaxRedirects = 3
	// ProbeUserAgent is the probe's User-Agent.
	ProbeUserAgent = "hatchyard-probe"
	// ProbeDefaultPath is probed when the app's recipe or template names no
	// HTTP health path for its address.
	ProbeDefaultPath = "/"
	// ProbeIncidentsMax is how many incidents one read returns, newest
	// first.
	ProbeIncidentsMax = 500
	// ProbeNoDeployTimeout bounds the look at a failing app's workloads
	// that tells ProbeCauseNoDeploy.
	ProbeNoDeployTimeout = 5 * time.Second
	// ProbeTrafficKeep is how long the probe's own requests to an app wait
	// to be taken out of its traffic (gateway/traffic.go): a minute's read
	// of Traefik may miss a probe that ended as it was read, so they carry
	// over to the next reads, and are dropped after this.
	ProbeTrafficKeep = 5 * time.Minute
)

// DoorHeader, set to DoorHeaderValue, marks every answer the front door
// of private apps makes itself (gateway/door.go): a sign-in, a refusal,
// "can't check". The probe counts such an answer as the app's address
// answering, whatever its status: it is Hatchyard's door, not the app.
const (
	DoorHeader      = "Hatchyard-Door"
	DoorHeaderValue = "1"
)

// Health states (AppHealth.State). These are API values; a person reads
// "not answering".
const (
	HealthUp      = "up"
	HealthDown    = "not_answering"
	HealthUnknown = "unknown"
)

// Why a check failed (AppHealth.Cause, Incident.Cause): stable codes.
const (
	// ProbeCauseNotFound is a 404 or 410: the app is not serving the
	// address.
	ProbeCauseNotFound = "not_found"
	// ProbeCauseServerError is a 5xx answer.
	ProbeCauseServerError = "server_error"
	// ProbeCauseClientError is any other 4xx answer.
	ProbeCauseClientError = "client_error"
	// ProbeCauseTimeout is no answer within ProbeTimeout.
	ProbeCauseTimeout = "timeout"
	// ProbeCauseTLS is a failed secure connection (certificate or
	// handshake).
	ProbeCauseTLS = "tls"
	// ProbeCauseDNS is a name that could not be looked up.
	ProbeCauseDNS = "dns"
	// ProbeCauseRefused is a connection refused or cut.
	ProbeCauseRefused = "refused"
	// ProbeCauseNoDeploy is an HTTP failure (404 or 5xx) of an app whose
	// namespace holds no workload at all: nothing is deployed for it.
	ProbeCauseNoDeploy = "no_deploy"
)

// ProbeCauseText says, for operators and AIs, what a cause means, as a
// sentence; %d is the HTTP status where the cause has one. It never says
// "down", and never holds an address or an error's own text.
var ProbeCauseText = map[string]string{
	ProbeCauseNotFound:    "The address answered %d: the app is not serving it.",
	ProbeCauseServerError: "The address answered %d: the app hit an error.",
	ProbeCauseClientError: "The address answered %d.",
	ProbeCauseTimeout:     "The address is not answering: no answer within the time allowed.",
	ProbeCauseTLS:         "The address is not answering: its secure connection could not be made.",
	ProbeCauseDNS:         "The address is not answering: its name could not be looked up.",
	ProbeCauseRefused:     "The address is not answering: the connection was refused or cut.",
	ProbeCauseNoDeploy:    "The address answered %d and nothing is deployed for the app.",
}

// ProbeDetail is the sentence for a failed check's cause and status.
func ProbeDetail(cause string, status int) string {
	text, ok := ProbeCauseText[cause]
	if !ok {
		return "The address is not answering."
	}
	if status > 0 && strings.Contains(text, "%d") {
		return fmt.Sprintf(text, status)
	}
	return text
}

// ProbeCheck is one probe of an app's address.
type ProbeCheck struct {
	At time.Time
	// Status is the HTTP status of the answer; 0 when there was none.
	Status int
	MS     int64
	OK     bool
	// Cause is one of the ProbeCause* codes when OK is false.
	Cause string
}

// AppHealth is whether an app's public address answers, as the probe last
// saw it (App.Health, GET /api/apps/{id}/health). State is HealthUnknown
// when the app was not probed yet or cannot be (it is not running, has no
// address, or only some networks may reach it); then UnknownUntil, when
// the app is probed, says by when its checks settle it. Cause is set
// whenever State is HealthDown, and after any failed check.
type AppHealth struct {
	State     string     `json:"state"`
	CheckedAt *time.Time `json:"checked_at"`
	Status    int        `json:"status"`
	MS        int64      `json:"ms"`
	Cause     string     `json:"cause,omitempty"`
	// Since is when State began; null while it is HealthUnknown.
	Since        *time.Time `json:"since"`
	UnknownUntil *time.Time `json:"unknown_until,omitempty"`
}

// Incident is a time an app's address was not answering: opened after
// ProbeFailsDown failed checks in a row (StartedAt is the first of them),
// ended after ProbeOksUp good ones (EndedAt is the first of those). Cause
// and Detail are the latest failed check's; ChecksFailed counts the failed
// checks while it lasted.
type Incident struct {
	ID           int64       `json:"id"`
	App          IncidentApp `json:"app"`
	StartedAt    time.Time   `json:"started_at"`
	EndedAt      *time.Time  `json:"ended_at,omitempty"`
	Cause        string      `json:"cause"`
	Detail       string      `json:"detail"`
	LastStatus   int         `json:"last_status"`
	ChecksFailed int         `json:"checks_failed"`
	// AppID is the app's id, for the gateway's own reads; never sent.
	AppID string `json:"-"`
}

// IncidentApp names the app of an incident and the address probed.
type IncidentApp struct {
	Name string `json:"name"`
	URL  string `json:"url"`
}
