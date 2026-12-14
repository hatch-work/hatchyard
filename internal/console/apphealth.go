package console

// Whether each app's address answers, as the gateway's uptime probe sees
// it (gateway.App.Health, GET /api/incidents), in the customer's words: an
// app that runs while its address does not answer needs their input
// (shownStateOf), with one sentence saying why and one saying what to do.
// Never "down", "failed" or how the check is made.

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// healthWords is what the pages say about one cause of an address not
// answering: Reason, the sentence under the state ({status} is the
// answer's HTTP status); Fix, what a member who can deploy does about it;
// Short, the cause in a few words in an incident's row.
type healthWords struct{ Reason, Fix, Short string }

// healthCauseWords is every cause the gateway reports, in one place.
var healthCauseWords = map[string]healthWords{
	model.ProbeCauseNotFound:    {`Its address answers "page not found" (404).`, "Check that your app serves its home page", "page not found"},
	model.ProbeCauseNoDeploy:    {"It isn't online yet: nothing has been deployed to it.", "Deploy it from its setup page", "nothing deployed yet"},
	model.ProbeCauseServerError: {"Its address answers with a server error ({status}).", "Look at its logs for the error, then restart it", "server error"},
	model.ProbeCauseClientError: {"Its address refuses requests ({status}).", "Check that your app lets visitors open its home page", "requests refused"},
	model.ProbeCauseTimeout:     {"Its address took too long to answer.", "Look at its logs, then restart it", "too slow to answer"},
	model.ProbeCauseTLS:         {"Its address's security certificate isn't working.", "Check its domain on its Domains page", "certificate not working"},
	model.ProbeCauseDNS:         {"Its address can't be found.", "Check that its domain points to this workspace", "address not found"},
	model.ProbeCauseRefused:     {"Its address isn't accepting connections.", "Restart it from its page", "connections refused"},
}

// healthCauseOther is the words for a cause this console does not know.
var healthCauseOther = healthWords{"Its address isn't answering.", "Restart it from its page", "no answer"}

// The Uptime card's words and limits.
const (
	// uptimeTitle is the card's name: not "Health", which the App health
	// ring beside it is.
	uptimeTitle = "Uptime"
	// healthIncidents is how many incidents the card lists at most.
	healthIncidents = 5
	// healthIncidentDays is how far back the card's incidents go.
	healthIncidentDays = 7
	// healthButton is the Needs your input button of an app whose address
	// is not answering: its page says why and offers Restart.
	healthButton = "View app"
)

func healthWordsOf(cause string) healthWords {
	if w, ok := healthCauseWords[cause]; ok {
		return w
	}
	return healthCauseOther
}

// healthReason is why app health h needs the customer: its cause's
// sentence and when the address was last checked.
func healthReason(h *gateway.AppHealth, now time.Time) string {
	if h == nil {
		return ""
	}
	out := healthWordsOf(h.Cause).Reason
	if h.Status > 0 {
		out = strings.ReplaceAll(out, "{status}", strconv.Itoa(h.Status))
	} else {
		out = strings.ReplaceAll(out, " ({status})", "")
	}
	if h.CheckedAt != nil {
		out += " Last checked " + agoText(now, *h.CheckedAt) + "."
	}
	return out
}

// healthFix is what a member who can deploy does about health h.
func healthFix(h *gateway.AppHealth) string {
	if h == nil {
		return ""
	}
	return healthWordsOf(h.Cause).Fix
}

// spanWords is a length of time in short words: "12 min", "2 h", "3 days".
func spanWords(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "under 1 min"
	case d < time.Hour:
		return strconv.Itoa(int(d/time.Minute)) + " min"
	case d < 48*time.Hour:
		return strconv.Itoa(int(d/time.Hour)) + " h"
	}
	return plural(int(d/(24*time.Hour)), "day", "days")
}

// incidentText is one incident's row: "Not answering for 12 min, ended 2 h
// ago — page not found", or "... so far" while it goes on.
func incidentText(inc gateway.Incident, now time.Time) string {
	short := healthWordsOf(inc.Cause).Short
	if inc.EndedAt == nil {
		return fmt.Sprintf("Not answering for %s so far — %s", spanWords(now.Sub(inc.StartedAt)), short)
	}
	return fmt.Sprintf("Not answering for %s, ended %s ago — %s", spanWords(inc.EndedAt.Sub(inc.StartedAt)), spanWords(now.Sub(*inc.EndedAt)), short)
}

// recentIncidents are the incidents the Health card lists: the open ones
// and those that ended in the last healthIncidentDays, newest first, at
// most healthIncidents.
func recentIncidents(all []gateway.Incident, now time.Time) []gateway.Incident {
	from := now.Add(-healthIncidentDays * 24 * time.Hour)
	var out []gateway.Incident
	for _, inc := range all {
		if inc.EndedAt == nil || inc.EndedAt.After(from) {
			out = append(out, inc)
		}
	}
	slices.SortStableFunc(out, func(a, b gateway.Incident) int { return b.StartedAt.Compare(a.StartedAt) })
	return out[:min(len(out), healthIncidents)]
}

// healthCard is the Overview's Uptime card: the shown apps in Your apps'
// order (at most wsApps; More says there are others), each with its state
// word, how fast its address answered and when it was checked, and the
// recent incidents of the apps shown. IncidentsRead is false when the
// gateway is older than incidents (the part is hidden) or they could not
// be read.
type healthCard struct {
	Rows          []healthCardRow
	More          bool
	Incidents     []incidentRow
	IncidentsRead bool
}

// incidentsRead is a workspace's incidents as kept in the read cache;
// Unsupported is a gateway from before the uptime probe (404), kept like
// an answer so it is not asked again on every view.
type incidentsRead struct {
	List        []gateway.Incident
	Unsupported bool
}

// healthCardRow is one app on the Health card.
type healthCardRow struct {
	Name, Href, State, Word string
	// MS is "120 ms" while the address answers; Checked "Checked 3
	// minutes ago"; both "" when not known.
	MS, Checked string
}

// incidentRow is one incident on the Health card.
type incidentRow struct{ App, Href, Text string }

// healthCardOf draws the Uptime card from the shown apps' tiles (in Your
// apps' order), their health and the incidents read (read false when they
// were not). It is nil when no app has a health: a gateway from before the
// probe has nothing to say that Your apps does not.
func healthCardOf(tiles []appTile, apps []gateway.App, incidents []gateway.Incident, read bool, now time.Time) *healthCard {
	byID := map[string]gateway.App{}
	probed := false
	for _, a := range apps {
		byID[a.ID] = a
		probed = probed || a.Health != nil
	}
	if !probed {
		return nil
	}
	hrefs := map[string]string{}
	card := &healthCard{IncidentsRead: read, More: len(tiles) > wsApps}
	for i, t := range tiles {
		hrefs[t.Name] = t.Href
		if i >= wsApps {
			continue
		}
		row := healthCardRow{Name: t.Name, Href: t.Href, State: t.State, Word: t.Word}
		if h := byID[t.ID].Health; h != nil && h.CheckedAt != nil {
			row.Checked = "Checked " + agoText(now, *h.CheckedAt)
			if h.State == model.HealthUp && h.MS > 0 {
				row.MS = strconv.FormatInt(h.MS, 10) + " ms"
			}
		}
		card.Rows = append(card.Rows, row)
	}
	// Only the apps shown: one removed is gone from every view.
	var shown []gateway.Incident
	for _, inc := range incidents {
		if _, ok := hrefs[shorten(inc.App.Name)]; ok {
			shown = append(shown, inc)
		}
	}
	for _, inc := range recentIncidents(shown, now) {
		name := shorten(inc.App.Name)
		card.Incidents = append(card.Incidents, incidentRow{App: name, Href: hrefs[name], Text: incidentText(inc, now)})
	}
	return card
}
