package gateway

// GET /api/logs/recent (operator keys only): the gateway's last Warn and
// Error lines, newest first, from the ring obs keeps in memory. Secrets are
// hidden as in the log; email and IP addresses are hidden too, since the
// console may show these lines.

import (
	"log/slog"
	"net/http"
	"strconv"

	"github.com/hatch-work/hatchyard/internal/obs"
)

const (
	// DefaultRecentLogs and MaxRecentLogs bound ?limit=.
	DefaultRecentLogs = 100
	MaxRecentLogs     = 500
)

// topLogKeys are the attrs a LogEntry has fields for; every other attr
// goes into Attrs.
var topLogKeys = map[string]bool{"request_id": true, "app": true, "recipe": true, "kind": true, "err": true, "error": true}

// RecentLogs returns up to limit of the gateway's recent lines at min or
// above, newest first.
func RecentLogs(min slog.Level, limit int) []LogEntry {
	recs := obs.RecentLogs(min, limit)
	out := make([]LogEntry, 0, len(recs))
	for _, r := range recs {
		e := LogEntry{
			Time:      r.Time.UTC(),
			Level:     "warn",
			Msg:       obs.HidePII(r.Message),
			RequestID: r.RequestID,
			App:       obs.HidePII(r.Attrs["app"]),
			Recipe:    obs.HidePII(r.Attrs["recipe"]),
			Kind:      obs.HidePII(r.Attrs["kind"]),
			Err:       obs.HidePII(r.Attrs["err"]),
			Attrs:     map[string]string{},
		}
		if r.Level >= slog.LevelError {
			e.Level = "error"
		}
		if e.Err == "" {
			e.Err = obs.HidePII(r.Attrs["error"])
		}
		for k, v := range r.Attrs {
			if !topLogKeys[k] {
				e.Attrs[k] = obs.HidePII(v)
			}
		}
		if r.TraceID != "" {
			e.Attrs["trace_id"] = r.TraceID
		}
		out = append(out, e)
	}
	return out
}

// appLog is log with the fields of a line about app a: the kind of work
// (sleep, wake, deploy...), the app's id, name and recipe, and the install.
func (g *Gateway) appLog(log *slog.Logger, kind string, a App) *slog.Logger {
	return log.With("kind", kind, "app", a.ID, "app_name", a.Name, "recipe", a.Recipe, "install", g.installID)
}

func (g *Gateway) apiRecentLogs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	min := slog.LevelError
	switch q.Get("level") {
	case "", "error":
	case "warn":
		min = slog.LevelWarn
	default:
		writeError(w, http.StatusBadRequest, "level must be error or warn")
		return
	}
	limit := DefaultRecentLogs
	if s := q.Get("limit"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 || n > MaxRecentLogs {
			writeError(w, http.StatusBadRequest, "limit must be a whole number from 1 to 500")
			return
		}
		limit = n
	}
	writeJSON(w, http.StatusOK, RecentLogs(min, limit))
}
