package console

// Lean servers, the console's side: an app that sleeps when nobody visits
// it (the gateway wakes it on the next visit; nobody wakes it by hand),
// and databases on the server's shared PostgreSQL or MySQL. Both are how
// we run the service, not what the customer pays for: the pages show an
// app that is up as running and a database as what the app uses.

import (
	"regexp"
	"strings"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// shownState is an app's gateway state as a customer sees it. A customer
// pays for an app that is up: an app the gateway put to sleep, or is
// waking after a visit, is up as far as they are concerned, so both show
// as running. Every page, count and map reads app states through this;
// the template runner keeps the gateway's states (appUp).
func shownState(s string) string {
	switch s {
	case "sleeping", "waking":
		return "running"
	}
	return s
}

// stateLabel is an app's state as the pages' labels show it, capitalised
// like every label: "Running", "Needs setup".
func stateLabel(state string) string {
	state = shownState(state)
	if state == "" {
		return ""
	}
	v := strings.ReplaceAll(state, "-", " ")
	return strings.ToUpper(v[:1]) + v[1:]
}

// appUp reports whether an app is up as far as the template runner is
// concerned: running, waiting for its setup, sleeping (its next visit
// wakes it) or waking (starting after a visit).
func appUp(state string) bool {
	return state == "running" || state == "sleeping" || state == "waking" || state == "needs-setup"
}

// needsFirstRe is the installer's refusal of a building block whose
// requirement is missing: "jenkins needs gitea installed first".
var needsFirstRe = regexp.MustCompile(`\b([a-z][a-z0-9-]{0,39}) needs ([a-z][a-z0-9-]{0,39}) installed first\b`)

// plainRequestMessage puts the installer's "X needs Y installed first.
// Run: hatchyard add Y" in plain words with titles and no command; other
// messages stay as they are.
func plainRequestMessage(msg string) string {
	m := needsFirstRe.FindStringSubmatch(msg)
	if m == nil {
		return msg
	}
	block, need := platformTitle(m[1]), platformTitle(m[2])
	return need + " did not install, so " + block + " was not installed. Open " + need + "'s request to see why, then install " + block + " again."
}

// appDepRowsOf is what the app uses, as the gateway recorded it; nil when
// the gateway does not say (an older one).
func (s *Server) appDepRowsOf(a gateway.App) []appDepRow {
	var out []appDepRow
	for _, d := range a.Dependencies {
		out = append(out, appDepRow{As: d.As, Title: shorten(s.recipeTitle(d.Recipe))})
	}
	return out
}

// dataKeptOnRemove reports whether removing the app keeps its data until
// it is deleted: true when the gateway recorded a database for it on a
// shared instance, which outlives the app.
func dataKeptOnRemove(a gateway.App) bool {
	for _, d := range a.Dependencies {
		if d.Shared {
			return true
		}
	}
	return false
}
