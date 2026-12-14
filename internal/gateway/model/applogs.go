package model

import "time"

// AppLogLine is one line of an app's own log (GET /api/apps/{id}/logs, and
// the "line" event of its stream), scrubbed by the gateway before it is
// sent: credentials, the app's stored values, email and IP addresses and
// home folder names are "[hidden]".
type AppLogLine struct {
	// T is when the app wrote it, as the cluster recorded it.
	T time.Time `json:"t"`
	// Pod is the pod it came from: an app with several replicas, or one
	// that was replaced, has lines from several.
	Pod  string `json:"pod"`
	Text string `json:"text"`
	// Level is "error", "warn", "info" or "debug" when the line says so
	// plainly (a JSON level, lvl or severity field, a level= pair, or a
	// leading ERROR, WARN, WARNING, INFO or DEBUG); "" otherwise.
	Level string `json:"level"`
	// BeforeRestart marks a line of the container's previous instance,
	// before its last restart (previous=true).
	BeforeRestart bool `json:"before_restart,omitempty"`
}

// AppLogs is the answer of GET /api/apps/{id}/logs: the last lines, oldest
// first. Truncated says there were more lines in the time asked for than
// were sent.
type AppLogs struct {
	Lines     []AppLogLine `json:"lines"`
	Truncated bool         `json:"truncated"`
}

// AppLogQuery is what GET /api/apps/{id}/logs takes. Zero values mean the
// gateway's defaults.
type AppLogQuery struct {
	// Tail is how many lines, at most 1000 (default 200); a download
	// (download=1, client.AppLogsDownload) takes up to 10000.
	Tail int
	// Since is how far back, at most 24h (default 1h).
	Since time.Duration
	// Previous asks for the container's previous instance, before its
	// last restart: why a crashed app stopped.
	Previous bool
	// Q keeps only the lines that hold it (case does not matter), looked
	// for in the last 1000 lines after they are scrubbed.
	Q string
}

// AppLogGap is the "gap" event of a log stream: a pod of the app
// restarted or was replaced, so lines may be missing around T.
type AppLogGap struct {
	T   time.Time `json:"t"`
	Pod string    `json:"pod"`
}

// AppTraffic is the answer of GET /api/apps/{id}/traffic: requests that
// reached the app through Traefik over the window, from Traefik's
// counters as the gateway reads them each minute. An app that sleeps or
// is stopped has 0 requests.
type AppTraffic struct {
	// Since is the earliest time the gateway holds traffic for: it keeps
	// 24 hours of minutes and 7 days of hours in memory, and starts empty
	// when it restarts. Absent when
	// it holds nothing yet.
	Since time.Time `json:"since,omitzero"`
	// RPM is requests per minute over the part of the window held;
	// Errors the requests answered with a 5xx code, and ErrorsPct their
	// share; P50ms the median response time in milliseconds.
	RPM       float64 `json:"rpm"`
	P50ms     float64 `json:"p50_ms"`
	ErrorsPct float64 `json:"errors_pct"`
	Errors    int64   `json:"errors"`
	// BytesIn is what Traefik received for the app over the window (the
	// requests' bytes), BytesOut what it sent (the responses' bytes).
	// BytesKnown says Traefik's byte counters were in the gateway's last
	// read: false from an older Traefik or gateway, and the bytes are 0.
	// Not counted: the app's own outgoing calls, and traffic that is not
	// HTTP through Traefik.
	BytesIn    int64 `json:"bytes_in"`
	BytesOut   int64 `json:"bytes_out"`
	BytesKnown bool  `json:"bytes_known"`
	// Month is the month to date, from the gateway's store; nil when it
	// holds nothing for this month.
	Month *AppTrafficMonth `json:"month,omitempty"`
	// MonthKnown says the month was read: with Month nil, nothing was
	// served this month. False when the read failed (or an older gateway).
	MonthKnown bool `json:"month_known"`
	// Series is one point a minute for a 1h window, one every 15 minutes
	// for 24h, one an hour for 7d, oldest first, from Since on. T is the
	// start of its step.
	Series []AppTrafficPoint `json:"series"`
}

// AppTrafficPoint is one step of AppTraffic.Series.
type AppTrafficPoint struct {
	T         time.Time `json:"t"`
	RPM       float64   `json:"rpm"`
	P50ms     float64   `json:"p50_ms"`
	ErrorsPct float64   `json:"errors_pct"`
	Errors    int64     `json:"errors"`
	BytesIn   int64     `json:"bytes_in"`
	BytesOut  int64     `json:"bytes_out"`
}

// AppTrafficMonth is an app's bytes in and out this month, by UTC day:
// Since is the start of the current UTC month, or the first day after it
// the gateway holds for the app when that is later. It survives the
// gateway's restarts and feeds usage pricing.
type AppTrafficMonth struct {
	Since time.Time `json:"since"`
	In    int64     `json:"bytes_in"`
	Out   int64     `json:"bytes_out"`
}

// The bounds of an app's traffic (gateway/traffic.go).
const (
	// TrafficMaxServices is the most Traefik services one read of its
	// metrics holds; a read past it counts no traffic (its baselines
	// stay) and the gateway warns once per start.
	TrafficMaxServices = 10000
	// TrafficMaxPendingDays is the most (app, day) sums waiting to be
	// written; past it, after a failed write, they are dropped.
	TrafficMaxPendingDays = 10000
	// TrafficKeepDays is how many days each app's daily traffic is kept.
	TrafficKeepDays = 400
	// TrafficMaxMetricsBytes bounds one read of Traefik's metrics. The
	// body is parsed as it streams, so memory follows the services held
	// (TrafficMaxServices), not the body; a body past it is cut and the
	// read counts no traffic, like a capped one.
	TrafficMaxMetricsBytes = 64 << 20
	// TrafficMaxRetired is the most forgotten Traefik processes the
	// gateway remembers, so one that comes back is never counted twice;
	// past it the oldest go.
	TrafficMaxRetired = 1000
)
