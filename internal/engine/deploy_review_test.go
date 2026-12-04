package engine

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/cluster"
)

func TestDeployLabelsEveryObjectWithTheAppID(t *testing.T) {
	app := testApp(t, "chat", "open-webui")
	h := newHarness(t, app)
	if _, err := h.e.Run(context.Background(), request("add", app)); err != nil {
		t.Fatal(err)
	}
	if h.c.nsAppID != app.ID {
		t.Fatalf("namespace made for app id %q", h.c.nsAppID)
	}
	n := 0
	for _, a := range h.c.applies {
		for _, d := range a.docs {
			md := d["metadata"].(map[string]any)
			labels, _ := md["labels"].(map[string]any)
			if labels[cluster.AppIDLabel] != app.ID {
				t.Fatalf("%s %s has no app id label", d["kind"], md["name"])
			}
			if !h.c.kept[d["kind"].(string)+"/"+md["name"].(string)] {
				t.Fatalf("%s %s is not in the set kept from pruning", d["kind"], md["name"])
			}
			n++
		}
	}
	if len(h.c.kept) != n {
		t.Fatalf("prune keeps %d objects, %d were applied", len(h.c.kept), n)
	}
	var placed bool
	for _, r := range h.g.reports {
		placed = placed || r.Placed
	}
	if !placed {
		t.Fatal("the namespace was never reported as placed")
	}
}

func TestReportsAreTriedAgain(t *testing.T) {
	app := testApp(t, "status", "uptime-kuma")
	h := newHarness(t, app)
	h.e.ReportBackoff = time.Millisecond
	h.g.failReports = 3
	if _, err := h.e.Run(context.Background(), request("remove", app)); err != nil {
		t.Fatal(err)
	}
	last := h.g.reports[len(h.g.reports)-1]
	if last.State != "removed" {
		t.Fatalf("last report %+v", last)
	}
	if !strings.Contains(h.logs.String(), "trying again") {
		t.Fatalf("logs %s", h.logs)
	}
}

func TestRemoveWithNothingThereKeepsNothing(t *testing.T) {
	app := testApp(t, "status", "uptime-kuma")
	h := newHarness(t, app)
	h.c.nothingThere = true
	if _, err := h.e.Run(context.Background(), request("remove", app)); err != nil {
		t.Fatal(err)
	}
	last := h.g.reports[len(h.g.reports)-1]
	if last.State != "removed" || last.DataKept || !strings.Contains(last.Message, "nothing on the box") {
		t.Fatalf("last report %+v", last)
	}
}

func TestShortValuesAreScrubbedToo(t *testing.T) {
	r := &run{e: &Engine{}}
	r.remember("ab", "x")
	if got := r.scrub("value ab and x"); strings.Contains(got, "ab") || strings.Contains(got, " x") {
		t.Fatalf("scrubbed %q", got)
	}
	r.remember("")
	if got := r.scrub("plain"); got != "plain" {
		t.Fatalf("an empty value changed the text: %q", got)
	}
}
