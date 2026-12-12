package console

// The test runs for the command line (hatchyard ops testruns): the same
// results the admin Test runs pages show, read with an ops token, so a site
// admin can see which app failed without a browser. Read only and not
// audited, like the pages. A run's server address, gateway and keys are
// never in the answer.

import (
	"errors"
	"net/http"
	"strconv"
	"time"
)

const (
	// opsTestRunsDefault and opsTestRunsMax are how many runs the list
	// gives when no limit is asked, and at most.
	opsTestRunsDefault = 10
	opsTestRunsMax     = 50
)

// opsTestRun is one run as the API gives it.
type opsTestRun struct {
	ID        string     `json:"id"`
	Trigger   string     `json:"trigger"`
	State     string     `json:"state"`
	Release   string     `json:"release"`
	Outcome   string     `json:"outcome"`
	Reason    string     `json:"reason"`
	Passed    int        `json:"passed"`
	Failed    int        `json:"failed"`
	Skipped   int        `json:"skipped"`
	QueuedAt  time.Time  `json:"queued_at"`
	StartedAt *time.Time `json:"started_at,omitempty"`
	EndedAt   *time.Time `json:"ended_at,omitempty"`
}

// opsTestRunApp is one app's result as the API gives it. LogExcerpt is the
// scrubbed excerpt the admin page shows.
type opsTestRunApp struct {
	Recipe      string     `json:"recipe"`
	Version     string     `json:"version"`
	Outcome     string     `json:"outcome"`
	Note        string     `json:"note"`
	RunningMS   int64      `json:"running_ms"`
	URLStatus   int        `json:"url_status"`
	URLMS       int64      `json:"url_ms"`
	MemoryBytes int64      `json:"memory_bytes"`
	CPUMilli    int64      `json:"cpu_millicores"`
	LogExcerpt  string     `json:"log_excerpt"`
	StartedAt   *time.Time `json:"started_at,omitempty"`
	EndedAt     *time.Time `json:"ended_at,omitempty"`
}

func opsTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	u := t.UTC()
	return &u
}

func opsTestRunOf(r *TestRun) opsTestRun {
	return opsTestRun{ID: r.ID, Trigger: r.Trigger, State: r.State, Release: r.Release, Outcome: r.Outcome, Reason: r.Reason,
		Passed: r.Passed, Failed: r.Failed, Skipped: r.Skipped, QueuedAt: r.QueuedAt.UTC(),
		StartedAt: opsTime(r.StartedAt), EndedAt: opsTime(r.EndedAt)}
}

// apiOpsTestRuns lists the newest runs: ?limit=N, 10 by default, at most
// 50.
func (s *Server) apiOpsTestRuns(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.opsAccount(w, r); !ok {
		return
	}
	limit := opsTestRunsDefault
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			apiError(w, http.StatusBadRequest, "limit must be a whole number from 1 to 50")
			return
		}
		limit = min(n, opsTestRunsMax)
	}
	runs, err := s.store.ListTestRuns(limit)
	if err != nil {
		panic(err)
	}
	out := struct {
		Runs []opsTestRun `json:"runs"`
	}{Runs: []opsTestRun{}}
	for i := range runs {
		out.Runs = append(out.Runs, opsTestRunOf(&runs[i]))
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	writeJSONTo(w, out)
}

// apiOpsTestRun is one run with its apps' results.
func (s *Server) apiOpsTestRun(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.opsAccount(w, r); !ok {
		return
	}
	id := r.PathValue("id")
	if !isInstallID(id) {
		apiError(w, http.StatusNotFound, "No test run has that id. List them with: hatchyard ops testruns")
		return
	}
	run, err := s.store.TestRunByID(id)
	if errors.Is(err, ErrNotFound) {
		apiError(w, http.StatusNotFound, "No test run has that id. List them with: hatchyard ops testruns")
		return
	}
	if err != nil {
		panic(err)
	}
	apps, err := s.store.TestRunApps(id)
	if err != nil {
		panic(err)
	}
	out := struct {
		Run  opsTestRun      `json:"run"`
		Apps []opsTestRunApp `json:"apps"`
	}{Run: opsTestRunOf(&run), Apps: []opsTestRunApp{}}
	for _, a := range apps {
		out.Apps = append(out.Apps, opsTestRunApp{Recipe: a.Recipe, Version: a.Version, Outcome: a.Outcome, Note: a.Note,
			RunningMS: a.RunningMS, URLStatus: a.URLStatus, URLMS: a.URLMS, MemoryBytes: a.MemoryBytes, CPUMilli: a.CPUMilli,
			LogExcerpt: a.LogExcerpt, StartedAt: opsTime(a.StartedAt), EndedAt: opsTime(a.EndedAt)})
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	writeJSONTo(w, out)
}
