package console

import (
	"net/url"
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
	// Exact is false when the scan's list was cut, so the counts are of
	// its first part only.
	Exact bool `json:"exact,omitempty"`
	// Known: the scan reports vulnerabilities at all. Older scans do not.
	Known bool `json:"known,omitempty"`
}

// vulnCounts counts a scan's vulnerabilities by severity. It is the one
// place that does: today it counts the list, which the gateway cuts at 500;
// when the scan summary carries full counts it can read those instead.
//
// A scan whose list is empty and not cut is either older than the list or
// found none; the gateway omits an empty list, so the two look the same and
// both show as not known.
func vulnCounts(sc gateway.Scan) vulnTally {
	t := vulnTally{Known: sc.Vulns != nil || sc.VulnsTruncated, Exact: !sc.VulnsTruncated}
	for _, v := range sc.Vulns {
		switch strings.ToLower(v.Severity) {
		case "critical":
			t.Critical++
		case "high":
			t.High++
		case "medium":
			t.Medium++
		case "low":
			t.Low++
		default:
			t.Unknown++
		}
	}
	t.Total = len(sc.Vulns)
	return t
}

// TotalText is the total for a page: "—" when not known, "500+" when the
// list was cut.
func (t vulnTally) TotalText() string {
	switch {
	case !t.Known:
		return "—"
	case !t.Exact:
		return strconv.Itoa(t.Total) + "+"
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

func vulnRows(list []gateway.Vuln) []vulnRow {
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
