package console

// Lean servers, the console's side: an app that sleeps when nobody visits
// it (the gateway wakes it on the next visit; nobody wakes it by hand),
// and databases on the server's shared PostgreSQL or MySQL. Both are how
// we run the service, not what the customer pays for: the pages show an
// app that is up as running and a database as what the app uses.

import (
	"regexp"
	"slices"
	"strings"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// The app states a customer sees. A customer pays for an app that is up;
// they see only what they get and what they must do:
//
//   - running: it is up. A sleeping app, or one waking after a visit, is
//     up as far as they are concerned.
//   - setting-up: it is being installed, changed or removed, or something
//     went wrong that is ours to fix. Failures and their details go to
//     the server log and to site admins, never to the customer.
//   - needs-input: only they can go on, such as its first-run setup.
//   - stopped: a member stopped it. They chose it, so it is neither a
//     problem nor work in progress; Start brings it back.
//
// A removed app, which they removed, shows as removed.
const (
	shownRunning    = "running"
	shownSettingUp  = "setting-up"
	shownNeedsInput = "needs-input"
	shownStopped    = "stopped"
	shownRemoved    = "removed"
)

// shownState is an app's gateway state as a customer sees it. Every page,
// count and map reads app states through this; the template runner and
// health checks keep the gateway's states (appUp).
func shownState(s string) string {
	switch s {
	case "":
		return ""
	case "running", "sleeping", "waking":
		return shownRunning
	case "needs-setup":
		return shownNeedsInput
	case "stopped":
		return shownStopped
	case "removed":
		return shownRemoved
	}
	return shownSettingUp
}

// shownStateOf is app a's state as a customer sees it: shownState of its
// gateway state, except that an app that would show as running while the
// uptime probe finds its address not answering (gateway.App.Health) needs
// their input: it is up as far as the server knows, yet visitors get no
// answer, which only they can fix. A health that is unknown (settling, or
// an app the probe cannot reach) or absent (an older gateway) changes
// nothing. Every page, count and map that has the app reads it through
// this; shownState stays for where only a state is known. A template
// install whose setup stopped (gateway.App.SetupStopped, one an AI
// started) needs their input too, whatever its own state says.
func shownStateOf(a gateway.App) string {
	if a.SetupStopped != "" {
		return shownNeedsInput
	}
	return shownStateWith(a.State, a.Health)
}

// shownStateWith is shownStateOf for a state and health read apart, such
// as an app in the overview's stored read.
func shownStateWith(state string, h *gateway.AppHealth) string {
	if runsNotAnswering(state, h) {
		return shownNeedsInput
	}
	return shownState(state)
}

// runsNotAnswering reports whether an app in state with health h would
// show as running, but the probe finds its address not answering.
func runsNotAnswering(state string, h *gateway.AppHealth) bool {
	return shownState(state) == shownRunning && h != nil && h.State == model.HealthDown
}

// appNotAnswering reports whether app a shows Needs your input only
// because its address is not answering: it runs, as far as the server
// knows, so Restart, Stop and Open stay offered.
func appNotAnswering(a gateway.App) bool {
	return a.SetupStopped == "" && runsNotAnswering(a.State, a.Health)
}

// appAtRest says an app is not running its code now, by its choice or
// while it sleeps: what it reads at start waits until it starts.
func appAtRest(state string) bool { return state == "stopped" || state == "sleeping" }

// appGone says an app is removed or being removed: it is gone from every
// customer view, the apps lists, counts, the map and the overview.
func appGone(state string) bool { return state == "removed" || state == "removing" }

// shownApps are the apps the customer's pages list, count and draw, in the
// gateway's order, at most maxApps: every app that is not gone (appGone).
// The apps list, the workspace page, the map and the overview all read
// them through this, so their counts always agree.
func shownApps(apps []gateway.App) []gateway.App {
	var out []gateway.App
	for _, a := range apps {
		if appGone(a.State) {
			continue
		}
		out = append(out, a)
		if len(out) == maxApps {
			break
		}
	}
	return out
}

// stateLabel is an app's state as the pages' labels show it: "Running",
// "Setting up", "Needs your input", "Stopped" or "Removed".
func stateLabel(state string) string { return shownLabel(shownState(state)) }

// stateLabelOf is app a's label (stateLabel), health included
// (shownStateOf).
func stateLabelOf(a gateway.App) string { return shownLabel(shownStateOf(a)) }

// shownLabel is the label of a shown state (shownRunning and the rest).
func shownLabel(shown string) string {
	switch shown {
	case shownRunning:
		return "Running"
	case shownNeedsInput:
		return "Needs your input"
	case shownStopped:
		return "Stopped"
	case shownRemoved:
		return "Removed"
	case shownSettingUp:
		return "Setting up"
	}
	return ""
}

// shownTone is the pill tone of an app's state as a customer sees it:
// never the red of a failure.
func shownTone(state string) string {
	switch shownState(state) {
	case shownRunning:
		return "ok"
	case shownNeedsInput, shownSettingUp:
		return "warn"
	}
	return "neutral"
}

// stClass is the class of a shown state's dot (.st-<class>): run, input,
// off (stopped or removed: the grey dot) or setup.
func stClass(shown string) string {
	switch shown {
	case shownRunning:
		return "run"
	case shownNeedsInput:
		return "input"
	case shownStopped, shownRemoved:
		return "off"
	}
	return "setup"
}

// requestLabel is an install request's state as a customer sees it: a
// failed request is ours to fix, so it shows as setting up.
func requestLabel(state string) string {
	switch state {
	case "done":
		return "Done"
	case "pending":
		return "Queued"
	}
	return "Setting up"
}

// requestTone is the pill tone of requestLabel.
func requestTone(state string) string {
	switch state {
	case "done":
		return "ok"
	case "pending":
		return "neutral"
	}
	return "warn"
}

// templateLabel is a template install's state as a customer sees it: it
// is running, setting up (or being removed), removed, or it stopped and
// needs them to press Try again. Never "failed".
func templateLabel(state string) string {
	switch state {
	case "done":
		return "Running"
	case "failed":
		return "Needs your input"
	case "removed":
		return "Removed"
	}
	return "Setting up"
}

// templateShown is a template install's label and tone from its state and
// its apps as just read: a finished one whose app's address is not
// answering needs the customer's input (shownStateOf), as the app's own
// page says. Without its apps (nil) it is templateLabel's.
func templateShown(state string, apps []gateway.App) (label, tone string) {
	if state == "done" && slices.ContainsFunc(apps, appNotAnswering) {
		return shownLabel(shownNeedsInput), "warn"
	}
	return templateLabel(state), templateTone(state)
}

// templateTone is the pill tone of templateLabel: never the red of a
// failure.
func templateTone(state string) string {
	switch state {
	case "done":
		return "ok"
	case "removed":
		return "neutral"
	}
	return "warn"
}

// runStepLabel is one template step's state as a customer sees it.
func runStepLabel(state string) string {
	switch state {
	case "done":
		return "Done"
	case "waiting":
		return "Waiting"
	case "failed":
		return "Needs your input"
	}
	return "Setting up"
}

// runStepTone is the pill tone of runStepLabel.
func runStepTone(state string) string {
	switch state {
	case "done":
		return "ok"
	case "waiting":
		return "neutral"
	}
	return "warn"
}

// ownCodeStep reports whether a template step is about the customer's
// own code (building and scanning it): its words stay theirs to read,
// failures included, since only they can fix their code. Every other
// step (the workspace's space, building blocks, apps, removal) is ours:
// its progress and failure details are for site admins and the log.
func ownCodeStep(kind string) bool { return kind == runBuild }

// customerFixable reports whether a step's failure is one only the
// customer can fix even though the step is ours: an address they chose
// that another of their apps already serves. Its words stay theirs.
func customerFixable(detail string) bool {
	return strings.Contains(detail, "is already served by another app or tool")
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
