package cli

// hatchyard ops testruns: the console's test runs as plain tables, read
// with the ops sign-in (GET /api/ops/testruns and /api/ops/testruns/{id}).

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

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
	StartedAt *time.Time `json:"started_at"`
	EndedAt   *time.Time `json:"ended_at"`
}

type opsTestRunApp struct {
	Recipe     string `json:"recipe"`
	Version    string `json:"version"`
	Outcome    string `json:"outcome"`
	Note       string `json:"note"`
	RunningMS  int64  `json:"running_ms"`
	URLStatus  int    `json:"url_status"`
	URLMS      int64  `json:"url_ms"`
	LogExcerpt string `json:"log_excerpt"`
}

var (
	runIDRe     = regexp.MustCompile(`^[0-9a-f]{32}$`)
	runIDPartRe = regexp.MustCompile(`^[0-9a-f]{4,31}$`)
)

// opsSignedIn runs call with the saved token, signing in first when there
// is none for base or it has expired, and again when the console no longer
// takes it.
func opsSignedIn(base string, saved opsConfig, io IO, call func(token string) error) error {
	c := saved
	if c.Console != base || c.Token == "" || !opsDeps.now().Before(c.ExpiresAt) {
		var err error
		if c, err = opsLogin(base, io); err != nil {
			return err
		}
	}
	err := call(c.Token)
	var oe *opsError
	if errors.As(err, &oe) && oe.status == http.StatusUnauthorized {
		if c, err = opsLogin(base, io); err != nil {
			return err
		}
		err = call(c.Token)
	}
	return err
}

// opsTestRuns lists the runs, or shows run id (or the start of one).
func opsTestRuns(base string, saved opsConfig, limit int, id string, io IO) int {
	if limit < 0 || limit > 50 {
		return fail(io, errors.New("--limit must be from 1 to 50"))
	}
	id = strings.ToLower(strings.TrimSpace(id))
	if id != "" && !runIDRe.MatchString(id) && !runIDPartRe.MatchString(id) {
		return fail(io, errors.New("a run's id is the 32 letters and digits the list shows, or at least its first 4"))
	}
	err := opsSignedIn(base, saved, io, func(token string) error {
		if id == "" {
			q := ""
			if limit > 0 {
				q = "?limit=" + strconv.Itoa(limit)
			}
			var list struct {
				Runs []opsTestRun `json:"runs"`
			}
			if err := opsGet(base, "/api/ops/testruns"+q, token, &list); err != nil {
				return err
			}
			printTestRuns(io, list.Runs)
			return nil
		}
		full := id
		if !runIDRe.MatchString(id) {
			var list struct {
				Runs []opsTestRun `json:"runs"`
			}
			if err := opsGet(base, "/api/ops/testruns?limit=50", token, &list); err != nil {
				return err
			}
			var found []string
			for _, r := range list.Runs {
				if strings.HasPrefix(r.ID, id) {
					found = append(found, r.ID)
				}
			}
			switch len(found) {
			case 0:
				return errors.New("none of the newest 50 runs has an id starting with " + id + "; give the whole id")
			case 1:
				full = found[0]
			default:
				return errors.New("more than one run's id starts with " + id + "; give more of it")
			}
		}
		var one struct {
			Run  opsTestRun      `json:"run"`
			Apps []opsTestRunApp `json:"apps"`
		}
		if err := opsGet(base, "/api/ops/testruns/"+url.PathEscape(full), token, &one); err != nil {
			return err
		}
		printTestRun(io, one.Run, one.Apps)
		return nil
	})
	if err != nil {
		return fail(io, err)
	}
	return 0
}

// cell is a value from the console made safe for one table cell: no
// control characters, no line breaks, and "-" when empty.
func cell(s string) string {
	s = strings.Join(strings.Fields(plainText(s)), " ")
	if s == "" {
		return "-"
	}
	return s
}

// plainText drops control characters, keeping line breaks.
func plainText(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\n' {
			return r
		}
		if r == '\t' {
			return ' '
		}
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) {
			return -1
		}
		return r
	}, s)
}

func whenPtr(t *time.Time) string {
	if t == nil {
		return "-"
	}
	return when(*t)
}

// tookText is how long a run took, or "-".
func tookText(r opsTestRun) string {
	if r.StartedAt == nil || r.EndedAt == nil || r.EndedAt.Before(*r.StartedAt) {
		return "-"
	}
	return r.EndedAt.Sub(*r.StartedAt).Round(time.Second).String()
}

func runOutcome(r opsTestRun) string {
	if r.Outcome != "" {
		return r.Outcome
	}
	return r.State
}

func printTestRuns(io IO, runs []opsTestRun) {
	if len(runs) == 0 {
		fmt.Fprintln(io.Stdout, "No test runs yet.")
		return
	}
	var rows [][]string
	for _, r := range runs {
		rows = append(rows, []string{cell(r.ID), when(r.QueuedAt), cell(r.Trigger), cell(r.Release), cell(runOutcome(r)),
			strconv.Itoa(r.Passed), strconv.Itoa(r.Failed), strconv.Itoa(r.Skipped), tookText(r), cell(r.Reason)})
	}
	table(io.Stdout, []string{"ID", "QUEUED", "TRIGGER", "RELEASE", "OUTCOME", "PASSED", "FAILED", "SKIPPED", "TOOK", "REASON"}, rows)
}

func printTestRun(io IO, r opsTestRun, apps []opsTestRunApp) {
	fmt.Fprintf(io.Stdout, "Run       %s\n", cell(r.ID))
	fmt.Fprintf(io.Stdout, "Trigger   %s\nRelease   %s\nOutcome   %s\n", cell(r.Trigger), cell(r.Release), cell(runOutcome(r)))
	fmt.Fprintf(io.Stdout, "Queued    %s\nStarted   %s\nEnded     %s\n", when(r.QueuedAt), whenPtr(r.StartedAt), whenPtr(r.EndedAt))
	fmt.Fprintf(io.Stdout, "Apps      %d passed, %d failed, %d skipped\n", r.Passed, r.Failed, r.Skipped)
	fmt.Fprintf(io.Stdout, "Reason    %s\n", cell(r.Reason))
	if len(apps) == 0 {
		fmt.Fprintln(io.Stdout, "\nNo app was tried.")
		return
	}
	fmt.Fprintln(io.Stdout)
	var rows [][]string
	for _, a := range apps {
		running := "-"
		if a.RunningMS > 0 {
			running = (time.Duration(a.RunningMS) * time.Millisecond).Round(time.Second).String()
		}
		status := "-"
		if a.URLStatus > 0 {
			status = strconv.Itoa(a.URLStatus)
		}
		rows = append(rows, []string{cell(a.Recipe), cell(a.Version), cell(a.Outcome), running, status, cell(a.Note)})
	}
	table(io.Stdout, []string{"APP", "VERSION", "OUTCOME", "RUNNING AFTER", "URL STATUS", "NOTE"}, rows)
	for _, a := range apps {
		excerpt := strings.TrimSpace(plainText(a.LogExcerpt))
		if excerpt == "" {
			continue
		}
		fmt.Fprintf(io.Stdout, "\nLast log lines of %s (secrets hidden):\n", cell(a.Recipe))
		for _, l := range strings.Split(excerpt, "\n") {
			fmt.Fprintln(io.Stdout, "    "+l)
		}
	}
}
