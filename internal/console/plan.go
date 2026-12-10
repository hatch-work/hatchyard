package console

import (
	"net/http"
	"strconv"
	"strings"
)

// A team's plan (teams.plan). There is no page to change it: the owner sets
// it in the database. It decides how many days of MCP tool call records the
// team's servers show, and whether the team sees app sizes.
const (
	planStandard   = "standard"
	planEnterprise = "enterprise"
)

// visibleDaysFor is how many days of MCP tool call records a plan's
// members see: 90 on Enterprise, 7 on every other plan, including one this
// console does not know.
func visibleDaysFor(plan string) int {
	if plan == planEnterprise {
		return 90
	}
	return 7
}

// keptCallDays is how many days of MCP tool call records every server
// keeps from visibleDaysSince on, whatever the plan; older ones the
// gateway archives as metadata.
const keptCallDays = 90

// callDaysFor is how many days of MCP tool call records a new server for
// the plan keeps (hatchyard up --retain-days) and shows (--visible-days)
// when it installs release version. From visibleDaysSince every server
// keeps keptCallDays and shows the plan's days. An older release (or none
// pinned) keeps the plan's days, as before, and is given no days to show
// (0): it would refuse --visible-days.
func callDaysFor(plan, version string) (retain, visible int) {
	if versionAtLeast(version, visibleDaysSince) {
		return keptCallDays, visibleDaysFor(plan)
	}
	return visibleDaysFor(plan), 0
}

// planName is a plan as a team admin reads it.
func planName(plan string) string {
	if plan == planEnterprise {
		return "Enterprise"
	}
	return "Standard"
}

// sizesShown reports whether a plan's members see app sizes and their CPU,
// memory and disk: only on Enterprise. Every other plan installs every app
// small and never reads a size; the limits stay on the apps all the same.
func sizesShown(plan string) bool {
	return plan == planEnterprise
}

// maxSizeFor is the largest app size a new server for the plan allows
// (hatchyard up --max-size): small, except on Enterprise, which is not
// capped ("").
func maxSizeFor(plan string) string {
	if plan == planEnterprise {
		return ""
	}
	return "small"
}

// standardSize is the size every install asks for on a plan that does not
// show sizes.
const standardSize = "small"

// teamSeesSizes reports whether the signed-in member's team is on a plan
// that shows app sizes. Signed out, in no team, or a plan that cannot be
// read: no.
func (s *Server) teamSeesSizes(r *http.Request) bool {
	m := stateOf(r).member
	if m == nil {
		return false
	}
	plan, err := s.store.TeamPlan(m.TeamID)
	return err == nil && sizesShown(plan)
}

// retainDaysSince is the first release whose hatchyard up takes
// --retain-days.
const retainDaysSince = "v0.3.8"

// maxSizeSince is the first release whose hatchyard up takes --max-size.
const maxSizeSince = "v0.3.9"

// visibleDaysSince is the first release whose hatchyard up takes
// --visible-days, and whose gateway archives old tool call records.
const visibleDaysSince = "v0.3.11"

// versionAtLeast reports whether release v (vX.Y.Z, or a pre-release such
// as vX.Y.Z-rc.1) is min or later, comparing numbers, not text: v0.3.10 is
// after v0.3.9, and a pre-release comes before its release. A version that
// is not a release is never at least anything.
func versionAtLeast(v, min string) bool {
	a, aPre, ok := parseRelease(v)
	b, bPre, ok2 := parseRelease(min)
	if !ok || !ok2 {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return a[i] > b[i]
		}
	}
	switch {
	case aPre == bPre:
		return true
	case aPre == "":
		return true
	case bPre == "":
		return false
	}
	return comparePre(aPre, bPre) >= 0
}

// parseRelease splits a release tag into its three numbers and its
// pre-release part ("" for a release).
func parseRelease(v string) ([3]int, string, bool) {
	var n [3]int
	if !releaseVersion.MatchString(v) {
		return n, "", false
	}
	core, pre, _ := strings.Cut(strings.TrimPrefix(v, "v"), "-")
	parts := strings.Split(core, ".")
	for i, p := range parts {
		x, err := strconv.Atoi(p)
		if err != nil {
			return n, "", false
		}
		n[i] = x
	}
	return n, pre, true
}

// comparePre orders two pre-release parts such as rc.1 and rc.10: the
// label by text (alpha < beta < rc), then the number by value.
func comparePre(a, b string) int {
	split := func(s string) (string, int) {
		i := strings.IndexAny(s, "0123456789")
		if i < 0 {
			return s, 0
		}
		n, _ := strconv.Atoi(s[i:])
		return strings.TrimSuffix(s[:i], "."), n
	}
	al, an := split(a)
	bl, bn := split(b)
	switch {
	case al < bl:
		return -1
	case al > bl:
		return 1
	case an < bn:
		return -1
	case an > bn:
		return 1
	}
	return 0
}
