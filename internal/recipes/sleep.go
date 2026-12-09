package recipes

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

// DefaultSleep is how long an app may go without a request before it is
// stopped, when its recipe and its own setting say nothing.
const DefaultSleep = 30 * time.Minute

// SleepNever is the sleep value of an app that must keep running.
const SleepNever = "never"

// The bounds of a sleep duration.
const (
	minSleep = 5 * time.Minute
	maxSleep = 24 * time.Hour
)

// ParseSleep reads a sleep value: "" (the default), "never", or a duration
// from 5m to 24h such as 30m or 2h.
func ParseSleep(s string) (d time.Duration, never bool, err error) {
	switch strings.TrimSpace(s) {
	case "":
		return DefaultSleep, false, nil
	case SleepNever:
		return 0, true, nil
	}
	d, err = time.ParseDuration(s)
	if err != nil || d < minSleep || d > maxSleep {
		return 0, false, fmt.Errorf("sleep %q is not a time from 5m to 24h (such as 30m or 2h) or never", s)
	}
	return d, false, nil
}

// FormatSleep writes a sleep duration the way recipes write it: 30m, 2h,
// 1h30m.
func FormatSleep(d time.Duration) string {
	h, m := int(d/time.Hour), int(d%time.Hour/time.Minute)
	switch {
	case h == 0:
		return fmt.Sprintf("%dm", m)
	case m == 0:
		return fmt.Sprintf("%dh", h)
	}
	return fmt.Sprintf("%dh%dm", h, m)
}

// AlwaysOnCategories are the listing categories whose apps never sleep:
// people open websites at any time, and the first visitor must not wait.
var AlwaysOnCategories = []string{"cms", "web-app", "website"}

// Why a recipe's app sleeps or not (SleepRule.Why).
const (
	SleepWhyRecipe     = "recipe"     // the recipe's own sleep:
	SleepWhyNoAddress  = "no-address" // no public address, so no request can wake it
	SleepWhyCategory   = "category"   // a website, cms or web-app
	SleepWhyDependency = "dependency" // an instance of its own that must keep running
	SleepWhyDefault    = "default"    // DefaultSleep
)

// SleepRule is how long an app of a recipe may go without a request
// before it sleeps, from the recipe alone.
type SleepRule struct {
	// Never says the app keeps running; Duration is the idle time
	// otherwise.
	Never    bool
	Duration time.Duration
	// Why is one of the SleepWhy values.
	Why string
}

// Value is the rule as a sleep value: "never" or a duration such as 30m.
func (s SleepRule) Value() string {
	if s.Never {
		return SleepNever
	}
	return FormatSleep(s.Duration)
}

// AppSleep is the sleep of an app of r, in this order:
//
//  1. An app with no public address never sleeps: no request can reach
//     it to wake it again.
//  2. The recipe's own sleep: wins.
//  3. A website, cms or web-app (its listing category) never sleeps.
//  4. An instance of the app's own whose recipe says sleep: never (a
//     workflow engine, say) keeps the app running too: it sleeps with
//     its app or not at all, never on its own.
//  5. Otherwise DefaultSleep.
//
// all holds the recipes r requires; shared lists the requirements (by
// as) met by the server's shared instance, which is not the app's and
// never sleeps. A requirement missing from all is skipped.
func (r *Recipe) AppSleep(all map[string]*Recipe, shared map[string]bool) SleepRule {
	if !r.hasPublicPort() {
		return SleepRule{Never: true, Why: SleepWhyNoAddress}
	}
	if r.Sleep != "" {
		d, never, err := ParseSleep(r.Sleep)
		if err != nil {
			// Validation refuses this; a recipe that got through anyway
			// keeps running.
			return SleepRule{Never: true, Why: SleepWhyRecipe}
		}
		return SleepRule{Never: never, Duration: d, Why: SleepWhyRecipe}
	}
	if slices.Contains(AlwaysOnCategories, r.Category) {
		return SleepRule{Never: true, Why: SleepWhyCategory}
	}
	if depNeverSleeps(r, all, shared, 0) {
		return SleepRule{Never: true, Why: SleepWhyDependency}
	}
	return SleepRule{Duration: DefaultSleep, Why: SleepWhyDefault}
}

// depNeverSleeps reports whether an instance r installs for itself (not
// a shared one) says sleep: never, at any depth.
func depNeverSleeps(r *Recipe, all map[string]*Recipe, shared map[string]bool, depth int) bool {
	if depth > 8 {
		return true // the catalog check refuses this; keep running
	}
	for _, q := range r.Requires {
		if depth == 0 && shared[q.As] {
			continue
		}
		dep, ok := all[q.Recipe]
		if !ok {
			continue
		}
		if strings.TrimSpace(dep.Sleep) == SleepNever || depNeverSleeps(dep, all, nil, depth+1) {
			return true
		}
	}
	return false
}
