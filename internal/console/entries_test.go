package console

import (
	"testing"

	"github.com/hatch-work/hatchyard/internal/catalog"
)

func TestEntriesLoaded(t *testing.T) {
	// New loads the shipped entries itself, as in production.
	srv := newEnvWith(t, "admin@example.test", func(c *Config) { c.Entries = nil }).srv
	all := srv.entries()
	if len(all) == 0 {
		t.Fatal("no catalog entries loaded")
	}
	var app, tmpl bool
	for _, e := range all {
		app = app || (e.Kind == catalog.KindApp && e.Name == "uptime-kuma")
		tmpl = tmpl || (e.Kind == catalog.KindTemplate && e.Name == "web-app-postgres")
	}
	if !app || !tmpl {
		t.Fatalf("missing shipped entries: app uptime-kuma=%v, template web-app-postgres=%v", app, tmpl)
	}
	e, ok := srv.entry(catalog.KindApp, "uptime-kuma")
	if !ok || e.Name != "uptime-kuma" || e.Kind != catalog.KindApp {
		t.Fatalf("entry(app, uptime-kuma) = %+v, %v", e, ok)
	}
	if _, ok := srv.entry(catalog.KindApp, "nope"); ok {
		t.Fatal("entry(app, nope) found something")
	}
	if got := entryKey(catalog.KindTool, "x"); got != "tool/x" {
		t.Fatalf("entryKey = %q", got)
	}
}
