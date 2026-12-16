package recipes

import (
	"sort"
	"testing"
	"time"

	shipped "github.com/hatch-work/hatchyard/recipes"
)

func TestParseSleep(t *testing.T) {
	for _, c := range []struct {
		in    string
		d     time.Duration
		never bool
		bad   bool
	}{
		{"", DefaultSleep, false, false},
		{"never", 0, true, false},
		{"30m", 30 * time.Minute, false, false},
		{"2h", 2 * time.Hour, false, false},
		{"5m", 5 * time.Minute, false, false},
		{"24h", 24 * time.Hour, false, false},
		{"4m", 0, false, true},
		{"25h", 0, false, true},
		{"soon", 0, false, true},
		{"-1h", 0, false, true},
	} {
		d, never, err := ParseSleep(c.in)
		if (err != nil) != c.bad || d != c.d || never != c.never {
			t.Errorf("ParseSleep(%q) = %v, %v, %v", c.in, d, never, err)
		}
	}
}

func TestFormatSleep(t *testing.T) {
	for d, want := range map[time.Duration]string{
		30 * time.Minute:             "30m",
		5 * time.Minute:              "5m",
		2 * time.Hour:                "2h",
		24 * time.Hour:               "24h",
		90 * time.Minute:             "1h30m",
		time.Hour + 30*time.Second:   "1h", // seconds are not a sleep value
		10*time.Hour + 5*time.Minute: "10h5m",
	} {
		if got := FormatSleep(d); got != want {
			t.Errorf("FormatSleep(%v) = %q, want %q", d, got, want)
		}
	}
}

func TestAppSleepOrder(t *testing.T) {
	host := Run{Ports: []Port{{Name: "http", Port: 80, Public: true}}}
	all := map[string]*Recipe{
		"engine": {Name: "engine", Sleep: "never"},
		"db":     {Name: "db"},
		"wraps":  {Name: "wraps", Requires: []Require{{Recipe: "engine", As: "e"}}},
	}
	for _, c := range []struct {
		name   string
		r      Recipe
		shared map[string]bool
		want   string
		why    string
	}{
		{"no address", Recipe{Sleep: "2h"}, nil, "never", SleepWhyNoAddress},
		{"recipe wins over category", Recipe{Run: host, Sleep: "2h", Category: "website"}, nil, "2h", SleepWhyRecipe},
		{"recipe never", Recipe{Run: host, Sleep: "never"}, nil, "never", SleepWhyRecipe},
		{"website", Recipe{Run: host, Category: "website"}, nil, "never", SleepWhyCategory},
		{"cms", Recipe{Run: host, Category: "cms"}, nil, "never", SleepWhyCategory},
		{"web-app", Recipe{Run: host, Category: "web-app"}, nil, "never", SleepWhyCategory},
		{"own engine", Recipe{Run: host, Requires: []Require{{Recipe: "engine", As: "jobs"}}}, nil, "never", SleepWhyDependency},
		{"engine two deep", Recipe{Run: host, Requires: []Require{{Recipe: "wraps", As: "w"}}}, nil, "never", SleepWhyDependency},
		{"shared one is not the app's", Recipe{Run: host, Requires: []Require{{Recipe: "engine", As: "jobs"}}}, map[string]bool{"jobs": true}, "30m", SleepWhyDefault},
		{"plain database", Recipe{Run: host, Requires: []Require{{Recipe: "db", As: "db"}}}, nil, "30m", SleepWhyDefault},
		{"default", Recipe{Run: host, Category: "ai"}, nil, "30m", SleepWhyDefault},
		{"unknown dependency skipped", Recipe{Run: host, Requires: []Require{{Recipe: "gone", As: "x"}}}, nil, "30m", SleepWhyDefault},
	} {
		got := c.r.AppSleep(all, c.shared)
		if got.Value() != c.want || got.Why != c.why {
			t.Errorf("%s: got %s (%s), want %s (%s)", c.name, got.Value(), got.Why, c.want, c.why)
		}
	}
}

// TestAppSleepGolden pins how long an app of every shipped recipe may sit
// idle. A new recipe, or a change to one's sleep:, category or hosts,
// shows up here: check the answer is right for what the app does when
// nobody has its page open.
func TestAppSleepGolden(t *testing.T) {
	want := map[string]string{
		"activepieces":    "never (recipe)",     // flows on schedules and webhooks
		"anythingllm":     "30m (default)",      // answers when asked
		"canary":          "5m (recipe)",        // the console's hourly check sees it sleep and wake
		"ghost":           "never (category)",   // cms: a website
		"immich":          "30m (default)",      // the phone app's sync wakes it
		"immich-postgres": "never (no-address)", // installed for immich, sleeps with it
		"langflow":        "30m (default)",      // runs flows when called
		"listmonk":        "never (recipe)",     // sends campaigns
		"mysql":           "never (no-address)",
		"open-webui":      "30m (default)",
		"paperless-ngx":   "never (recipe)", // consume folder and OCR
		"pgvector":        "never (no-address)",
		"postgres":        "never (no-address)",
		"postiz":          "never (recipe)",     // scheduled posts
		"temporal":        "never (no-address)", // and sleep: never for when it is a dependency
		"twenty":          "never (recipe)",     // queue worker
		"umami":           "never (recipe)",     // page views come at any time
		"uptime-kuma":     "never (recipe)",     // checks every minute
		"valkey":          "never (no-address)",
		"vaultwarden":     "never (recipe)", // clients sync at any time
	}
	all, err := LoadAll(shipped.FS, BuiltinTypes)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for n := range all {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		s := all[n].AppSleep(all, nil)
		got := s.Value() + " (" + s.Why + ")"
		if want[n] != got {
			t.Errorf("%s sleeps %q, the golden says %q", n, got, want[n])
		}
		delete(want, n)
	}
	for n := range want {
		t.Errorf("the golden names %s, which is not a shipped recipe", n)
	}
	if all["temporal"].Sleep != SleepNever {
		t.Error("temporal must say sleep: never, so an app that requires it keeps running")
	}
}
