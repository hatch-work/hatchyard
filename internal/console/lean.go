package console

// Lean servers, the console's side: an app that sleeps when nobody visits
// it (the gateway wakes it on the next visit; nobody wakes it by hand),
// and databases on the server's shared PostgreSQL or MySQL.

import (
	"time"

	"github.com/hatch-work/hatchyard/internal/recipes"
)

// sharedEngines are the database recipes a server runs one shared
// instance of; an app that requires one without dedicated: true gets a
// database and a login of its own on it.
var sharedEngines = map[string]bool{"postgres": true, "mysql": true}

// depWords says whether a recipe's requires entry is a database on the
// server's shared instance, and the words the app page and the map use for
// it.
func (s *Server) depWords(recipe string, dedicated bool) (bool, string) {
	return depWordsIn(s.recipes, recipe, dedicated)
}

// depWordsIn is depWords with the recipes to read titles from.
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

// stateLabel is an app's state as the pages show it.
func stateLabel(state string) string {
	if state == "sleeping" {
		return "Sleeping"
	}
	return state
}
