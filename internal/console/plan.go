package console

import (
	"strconv"
	"strings"
)

// A team's plan (teams.plan). There is no page to change it: the owner sets
// it in the database. It decides how long a new server keeps MCP tool call
// records.
const (
	planStandard   = "standard"
	planEnterprise = "enterprise"
)

// retainDaysFor is how many days of MCP tool call records a plan keeps:
// 90 on Enterprise, 7 on every other plan, including one this console does
// not know.
func retainDaysFor(plan string) int {
	if plan == planEnterprise {
		return 90
	}
	return 7
}

// planName is a plan as a team admin reads it.
func planName(plan string) string {
	if plan == planEnterprise {
		return "Enterprise"
	}
	return "Standard"
}

// retainDaysSince is the first release whose hatchyard up takes
// --retain-days.
const retainDaysSince = "v0.3.8"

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
