package console

import (
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// Scans report; the customer decides. The console shows what a scan found,
// in neutral words, and never tells anyone they must fix it. Only a scan
// that stopped a deploy (a policy the customer chose) is a warning.

// vulnTally is how many known vulnerabilities a scan reports, by severity.
type vulnTally struct {
	Critical int `json:"critical,omitempty"`
	High     int `json:"high,omitempty"`
	Medium   int `json:"medium,omitempty"`
	Low      int `json:"low,omitempty"`
	Unknown  int `json:"unknown,omitempty"`
	Total    int `json:"total,omitempty"`
	// Known: the scan looked for vulnerabilities. Older scans did not, and
	// show "—", never 0.
	Known bool `json:"known,omitempty"`
}

// vulnCounts is a scan's vulnerabilities by severity. It is the one place
// that reads the counts from the scan summary, never from a list, which
// only one repository's scan carries and which is cut at 500. In a scan
// with VulnerabilitiesKnown each vulnerability counts once, by its own
// severity (older scans' High also held critical without a fix, which is
// why they are not read here).
func vulnCounts(sc gateway.Scan) vulnTally {
	if !sc.VulnerabilitiesKnown {
		return vulnTally{}
	}
	s := sc.Summary
	return vulnTally{Critical: s.Critical, High: s.High, Medium: s.Medium, Low: s.Low, Unknown: s.Unknown, Total: s.Vulnerabilities, Known: true}
}

// TotalText is the total for a page: "—" when not known.
func (t vulnTally) TotalText() string {
	if !t.Known {
		return "—"
	}
	return strconv.Itoa(t.Total)
}

// Breakdown is the non-zero severities, most severe first, such as
// "2 critical · 5 high".
func (t vulnTally) Breakdown() string {
	var parts []string
	for _, c := range []struct {
		n    int
		word string
	}{{t.Critical, "critical"}, {t.High, "high"}, {t.Medium, "medium"}, {t.Low, "low"}, {t.Unknown, "unrated"}} {
		if c.n > 0 {
			parts = append(parts, strconv.Itoa(c.n)+" "+c.word)
		}
	}
	return strings.Join(parts, " · ")
}

// vulnRow is one vulnerability as the scans page draws it.
type vulnRow struct {
	ID, URL, Package, Target, Installed, Fixed, Severity string
}

func vulnRows(list []gateway.Vulnerability) []vulnRow {
	out := make([]vulnRow, 0, len(list))
	for _, v := range list {
		sev := strings.ToLower(v.Severity)
		switch sev {
		case "critical", "high", "medium", "low":
		default:
			sev = "unrated"
		}
		out = append(out, vulnRow{ID: shorten(v.ID), URL: advisoryURL(v.URL), Package: shorten(v.Package), Target: shorten(v.Target),
			Installed: shorten(v.Installed), Fixed: shorten(v.Fixed), Severity: sev})
	}
	return out
}

// scanRepoPattern is a repository name as the gateway takes it: org/name.
var scanRepoPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*/[A-Za-z0-9][A-Za-z0-9_.-]*$`)

// advisoryURL is the link to an advisory when it is a plain https address
// with a host and no user name or password, else "" (and the id shows as
// text). The gateway keeps only known advisory hosts; this checks again.
func advisoryURL(raw string) string {
	if raw == "" || len(raw) > 2048 {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Opaque != "" {
		return ""
	}
	return u.String()
}

// scanVerdict is a scan's result in words, and the tone of its pill. Only
// a scan that stopped a deploy is a warning: findings are information.
func scanVerdict(verdict string) (word, tone string) {
	switch verdict {
	case "clean":
		return "Clean", "ok"
	case "findings":
		return "Findings", "neutral"
	case "blocked":
		return "Blocked", "warn"
	case "error":
		return "Scan did not finish", "neutral"
	}
	return shorten(verdict), "neutral"
}
