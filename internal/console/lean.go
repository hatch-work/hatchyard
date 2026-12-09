package console

// Lean servers, the console's side: an app that sleeps when nobody visits
// it (the gateway wakes it on the next visit; nobody wakes it by hand),
// and databases on the server's shared PostgreSQL or MySQL.

import (
	"regexp"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/recipes"
)

// sharedEngines are the database recipes a server runs one shared
// instance of; an app that requires one without dedicated: true gets a
// database and a login of its own on it.
var sharedEngines = map[string]bool{"postgres": true, "mysql": true}

// depWordsIn says whether a recipe's requires entry will be a database on
// the server's shared instance, and in words: what a new install gets, for
// a template's preview. The app page and the live map read what the
// gateway recorded instead (appDepRowsOf).
func depWordsIn(all map[string]*recipes.Recipe, recipe string, dedicated bool) (bool, string) {
	if !dedicated && sharedEngines[recipe] {
		return true, "Shared database on this server"
	}
	rec := all[recipe]
	if dedicated || sharedEngines[recipe] || rec != nil && rec.Category == "database" {
		return false, "Its own database"
	}
	if rec != nil && rec.Title != "" {
		return false, "Its own " + shorten(rec.Title)
	}
	return false, "Its own " + shorten(recipe)
}

// depNote is the few words on a dependency's box on the map.
func depNote(shared bool) string {
	if shared {
		return "shared on this server"
	}
	return "its own"
}

// sleepWords is a sleep time in words ("30 minutes", "1 hour 30
// minutes"), or "" for never and for a value that is not a sleep time.
func sleepWords(v string) string {
	if v == "" {
		return ""
	}
	d, never, err := recipes.ParseSleep(v)
	if err != nil || never {
		return ""
	}
	h, m := int(d/time.Hour), int(d%time.Hour/time.Minute)
	var out string
	if h > 0 {
		out = plural(h, "hour", "hours")
	}
	if m > 0 {
		if out != "" {
			out += " "
		}
		out += plural(m, "minute", "minutes")
	}
	return out
}

// sleepSetting is the read-only line of how an app sleeps: "Always on" or
// "Sleeps after 30 minutes without visits". It is "" when the gateway
// does not report sleep (an older one) or reports a value it cannot read.
func sleepSetting(v string) string {
	if v == recipes.SleepNever {
		return "Always on"
	}
	if w := sleepWords(v); w != "" {
		return "Sleeps after " + w + " without visits"
	}
	return ""
}

// sleepingLine is the plain line under a sleeping app's state, or "" when
// the gateway does not report sleep.
func sleepingLine(v string) string {
	if v == "" {
		return ""
	}
	if w := sleepWords(v); w != "" {
		return "Sleeping since it had no visits for " + w + ". The next visit wakes it in a few seconds."
	}
	return "Sleeping. The next visit wakes it in a few seconds."
}

// stateLabel is an app's state as the pages' labels show it, capitalised
// like every label: "Running", "Sleeping", "Waking up", "Needs setup".
func stateLabel(state string) string {
	switch state {
	case "":
		return ""
	case "waking":
		return "Waking up"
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

// appDepRowsOf is how the gateway says each requirement of the app is met,
// in words; nil when the gateway does not say (an older one).
func (s *Server) appDepRowsOf(a gateway.App) []appDepRow {
	var out []appDepRow
	for _, d := range a.Dependencies {
		out = append(out, appDepRow{As: d.As, Title: shorten(s.recipeTitle(d.Recipe)), Shared: d.Shared, Words: s.dependencyWords(d)})
	}
	return out
}

// dependencyWords is one recorded requirement in words: "Database on the
// server's shared PostgreSQL", or "Its own PostgreSQL" with the gateway's
// reason when it gives one.
func (s *Server) dependencyWords(d gateway.AppDependency) string {
	if d.Shared {
		inst := d.Instance
		if inst == "" {
			inst = d.Recipe
		}
		return "Database on the server's shared " + shorten(s.recipeTitle(inst))
	}
	w := "Its own " + shorten(s.recipeTitle(d.Recipe))
	if d.Note != "" {
		w += ". " + shorten(sentence(d.Note))
	}
	return w
}

// sharedInstance is the title of the shared instance an app has a
// database on ("PostgreSQL"), or "" when it has none.
func (s *Server) sharedInstance(a gateway.App) string {
	for _, d := range a.Dependencies {
		if d.Shared {
			inst := d.Instance
			if inst == "" {
				inst = d.Recipe
			}
			return shorten(s.recipeTitle(inst))
		}
	}
	return ""
}
