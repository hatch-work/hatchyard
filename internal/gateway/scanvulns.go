package gateway

import (
	"net/url"
	"slices"
	"strings"
	"unicode"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// Caps on each string of a stored vulnerability, in runes.
const (
	vulnTextMax = 200
	vulnURLMax  = 500
)

// vulnSeverityRank orders severities from most to least severe, as
// model.VulnerabilitySeverities lists them.
var vulnSeverityRank = func() map[string]int {
	m := make(map[string]int, len(model.VulnerabilitySeverities))
	for i, s := range model.VulnerabilitySeverities {
		m[s] = i
	}
	return m
}()

// advisoryHosts are the hosts an advisory link may point at. A link to any
// other host, or not https, is dropped: what a pipeline posts is not
// trusted, and the console shows the link.
var advisoryHosts = map[string]string{
	"avd.aquasec.com":             "",
	"nvd.nist.gov":                "",
	"github.com":                  "/advisories/",
	"security-tracker.debian.org": "",
	"ubuntu.com":                  "",
	"access.redhat.com":           "",
	"osv.dev":                     "",
}

// advisoryURL is s when it is an https link to a known advisory host (for
// github.com, only under /advisories/), else "".
func advisoryURL(s string) string {
	if s == "" || len(s) > vulnURLMax || strings.ContainsFunc(s, unicode.IsControl) {
		return ""
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Port() != "" || u.Opaque != "" {
		return ""
	}
	prefix, ok := advisoryHosts[strings.ToLower(u.Hostname())]
	if !ok || !strings.HasPrefix(u.Path, prefix) {
		return ""
	}
	return u.String()
}

// vulnText is a posted string made safe to keep and show: control
// characters out, secret-looking tokens redacted, cut to max runes.
func vulnText(s string, max int) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
	s = strings.TrimSpace(tokenWord.ReplaceAllString(s, "[redacted]"))
	if r := []rune(s); len(r) > max {
		return string(r[:max])
	}
	return s
}

// cleanVuln is a posted vulnerability with every field checked and capped.
func cleanVuln(v model.Vulnerability) model.Vulnerability {
	sev := strings.ToLower(strings.TrimSpace(v.Severity))
	if _, ok := vulnSeverityRank[sev]; !ok {
		sev = model.SeverityUnknown
	}
	return model.Vulnerability{
		ID: vulnText(v.ID, vulnTextMax), Package: vulnText(v.Package, vulnTextMax),
		Installed: vulnText(v.Installed, vulnTextMax), Fixed: vulnText(v.Fixed, vulnTextMax),
		Severity: sev, URL: advisoryURL(v.URL), Target: vulnText(v.Target, vulnTextMax),
	}
}

// compareVulns orders by severity (most severe first), then id, then
// package, then installed version and target, so the order is stable.
func compareVulns(a, b model.Vulnerability) int {
	if d := vulnSeverityRank[a.Severity] - vulnSeverityRank[b.Severity]; d != 0 {
		return d
	}
	for _, p := range [][2]string{{a.ID, b.ID}, {a.Package, b.Package}, {a.Installed, b.Installed}, {a.Target, b.Target}} {
		if c := strings.Compare(p[0], p[1]); c != 0 {
			return c
		}
	}
	return 0
}

// cleanVulns checks, sorts and caps a scan's vulnerability list; truncated
// is true when the sender cut it or this does. nil stays nil: a scan that
// sent no list.
func cleanVulns(list []model.Vulnerability, truncated bool) ([]model.Vulnerability, bool) {
	if list == nil {
		return nil, false
	}
	out := make([]model.Vulnerability, 0, min(len(list), model.MaxVulnerabilities))
	for _, v := range list {
		out = append(out, cleanVuln(v))
	}
	slices.SortFunc(out, compareVulns)
	if len(out) > model.MaxVulnerabilities {
		out, truncated = out[:model.MaxVulnerabilities], true
	}
	return slices.Clip(out), truncated
}

// vulnKey is what makes two findings the same one across a commit's
// scans: the same advisory on the same package at the same version.
type vulnKey struct{ id, pkg, installed string }

// mergeVulns combines the lists of a commit's scans: each finding once (by
// id, package and installed version), sorted and capped. nil when no scan
// had a list.
func mergeVulns(scans []model.Scan) ([]model.Vulnerability, bool) {
	var out []model.Vulnerability
	truncated := false
	seen := map[vulnKey]bool{}
	for _, sc := range scans {
		if sc.Vulnerabilities == nil {
			continue
		}
		if out == nil {
			out = []model.Vulnerability{}
		}
		truncated = truncated || sc.VulnerabilitiesTruncated
		for _, v := range sc.Vulnerabilities {
			k := vulnKey{v.ID, v.Package, v.Installed}
			if seen[k] {
				continue
			}
			seen[k] = true
			out = append(out, v)
		}
	}
	if out == nil {
		return nil, false
	}
	return cleanVulns(out, truncated)
}
