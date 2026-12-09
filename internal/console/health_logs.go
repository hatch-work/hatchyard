package console

// Each server's recent errors on the Health page, read from its gateway's
// GET /api/logs/recent, and the search for one request id ("reference")
// across every server's recent log and the console's own.

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/client"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/obs"
)

const (
	// healthLogLimit is how many recent lines each server's list shows.
	healthLogLimit = 20
	// healthFindLimit is how many lines are read from each gateway to
	// search for a reference: all it keeps that it will give.
	healthFindLimit = 500

	logsNotYet      = "This server doesn't share its log yet."
	logsUnreachable = "Could not read the log: the console cannot reach this server's gateway (see above)."
	logsNotInTime   = "Could not read the log: the time for asking this server ran out first."
	// findInvalid is the answer to a reference that is not 16 hex
	// characters. The text asked is never echoed.
	findInvalid = "That is not a reference. A reference is 16 characters, each 0 to 9 or a to f, such as 0123456789abcdef. Copy it again from the error page or the log and try once more."
)

// healthLogQuery is what the Health page reads from each gateway's log:
// level and limit for GET /api/logs/recent (level "" reads nothing), warn
// to list warnings too, and ref a reference to search for.
type healthLogQuery struct {
	level string
	limit int
	warn  bool
	ref   string
}

// healthLogQueryOf reads ?warn=1 and ?ref= from r. A ref that is not a
// valid request id is dropped, and the plain words for it returned.
func healthLogQueryOf(r *http.Request) (healthLogQuery, string) {
	q := r.URL.Query()
	lq := healthLogQuery{level: "error", limit: healthLogLimit, warn: q.Get("warn") == "1"}
	if lq.warn {
		lq.level = "warn"
	}
	ref := strings.TrimSpace(q.Get("ref"))
	if ref == "" {
		return lq, ""
	}
	if !validRequestID(ref) {
		return lq, findInvalid
	}
	// The search reads every warning and error the gateway will give; the
	// server lists are cut from the same answer.
	lq.ref, lq.level, lq.limit = ref, "warn", healthFindLimit
	return lq, ""
}

// readGatewayLog reads c's recent log as lq asks, within ctx (the
// gateway's share of the report's time): the lines, or why not.
func readGatewayLog(ctx context.Context, c *client.Client, lq healthLogQuery) ([]model.LogEntry, bool, string) {
	if ctx.Err() != nil {
		return nil, false, logsNotInTime
	}
	logs, err := c.RecentLogs(ctx, lq.level, lq.limit)
	switch {
	case err == nil:
		return logs, true, ""
	case client.StatusCode(err) == http.StatusNotFound:
		return nil, false, logsNotYet
	case client.StatusCode(err) == 0 && ctx.Err() != nil:
		return nil, false, logsNotInTime
	default:
		return nil, false, "Could not read the log: " + shorten(obs.HidePII(err.Error()))
	}
}

// logRow is one log line as the Health page draws it. Every field is
// gateway text, cut short; the template escapes it.
type logRow struct {
	teamID  int64 // the install's team: only its members may follow Link
	Server  string
	Warning bool
	When    string // "20 minutes ago"
	Kind    string
	App     string // the app's name, or its id
	Link    string // the app's page, or empty; healthPage keeps it only for the viewer's own team
	Recipe  string
	Msg     string
	Err     string
	Ref     string // the request id
}

// logRowOf is gateway line e of install in as the page draws it.
func logRowOf(e model.LogEntry, in *Install, now time.Time) logRow {
	row := logRow{teamID: in.TeamID, Server: in.Name, Warning: e.Level != "error", When: agoText(now, e.Time),
		Kind: shorten(obs.HidePII(e.Kind)), Recipe: shorten(obs.HidePII(e.Recipe)),
		Msg: shorten(obs.HidePII(e.Msg)), Err: shorten(obs.HidePII(e.Err)), Ref: shorten(e.RequestID)}
	row.App = shorten(obs.HidePII(e.Attrs["app_name"]))
	if row.App == "" {
		row.App = shorten(obs.HidePII(e.App))
	}
	if e.App != "" && linkableRequestID(e.App) != "" {
		row.Link = "/installs/" + in.ID + "/apps/" + e.App
	}
	return row
}

// serverLogRows is the list under a server's problems: its errors, and
// with warn its warnings too, newest first, at most healthLogLimit.
func serverLogRows(logs []model.LogEntry, in *Install, warn bool, now time.Time) []logRow {
	var out []logRow
	for _, e := range logs {
		if len(out) == healthLogLimit {
			break
		}
		if !warn && e.Level != "error" {
			continue
		}
		out = append(out, logRowOf(e, in, now))
	}
	return out
}

// refSearch is what the reference search found.
type refSearch struct {
	Ref string
	// Lines are the servers' lines with the reference, in the order of
	// the servers, each newest first.
	Lines []logRow
	// Unread names the servers whose log could not be searched.
	Unread []string
	// Console are the console's own warnings and errors with the
	// reference, from the ones it keeps in memory, newest first.
	Console []consoleLogRow
}

// consoleLogRow is one of the console's own log lines.
type consoleLogRow struct {
	When    string
	Warning bool
	Part    string
	Msg     string
	Err     string
}

// findRef searches the gateways' answers and the console's own recent log
// for lines with request id ref.
func findRef(ref string, installs []adminInstall, answers []gatewayAnswer, now time.Time) *refSearch {
	f := &refSearch{Ref: ref}
	for i, ai := range installs {
		a := answers[i]
		if !a.logsRead {
			f.Unread = append(f.Unread, ai.Name)
			continue
		}
		for _, e := range a.logs {
			if e.RequestID == ref {
				f.Lines = append(f.Lines, logRowOf(e, &ai.Install, now))
			}
		}
	}
	for _, rec := range obs.RecentLogs(slog.LevelWarn, 0) {
		if rec.RequestID != ref {
			continue
		}
		errText := rec.Attrs["err"]
		if errText == "" {
			errText = rec.Attrs["error"]
		}
		f.Console = append(f.Console, consoleLogRow{When: agoText(now, rec.Time), Warning: rec.Level < slog.LevelError,
			Part: shorten(rec.Component), Msg: shorten(obs.HidePII(rec.Message)), Err: shorten(obs.HidePII(errText))})
	}
	return f
}

// logTable is a list of log lines for the "log-table" template; Server
// adds a column naming each line's server.
type logTable struct {
	Rows   []logRow
	Server bool
}

// Table is the search's server lines as a table with the server column.
func (f *refSearch) Table() logTable { return logTable{Rows: f.Lines, Server: true} }

// LogTable is a server's recent log lines as a table.
func (sp serverProblems) LogTable() logTable { return logTable{Rows: sp.Logs} }
