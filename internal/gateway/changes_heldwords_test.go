package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/templates"
)

// An install held by its change says so plainly, to the AI and in the
// progress a person reads: waiting for a person to approve change #N, and
// where. Removing it then is allowed: nothing of it runs yet, so its change
// is closed and the remove takes its place.
func TestHeldTemplateInstallSaysSoAndCanBeRemoved(t *testing.T) {
	h, _ := templateHarness(t)
	ctx := context.Background()
	dev := heldSession(t, h, "templates:deploy", "apps:admin")
	text, isErr := callText(t, dev, "templates.install", map[string]any{"template": "website", "name": "acme"})
	if isErr {
		t.Fatalf("install: %s", text)
	}
	a, err := h.g.AppByName(ctx, "acme")
	if err != nil {
		t.Fatal(err)
	}
	var run *templateRun
	for range 60 {
		h.g.TemplateTick(ctx)
		if run, err = h.g.loadRun(a.ID); err != nil {
			t.Fatal(err)
		}
		if run != nil && strings.HasPrefix(run.Detail, "Waiting for a person to approve change #") {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	if run == nil || run.Change == 0 {
		t.Fatalf("run: %+v", run)
	}
	want := model.ChangeHeldWords(model.Change{Number: run.Change, State: model.ChangeWaitingApproval})
	if run.Detail != want || !strings.Contains(run.Next, "Changes page") || !strings.Contains(run.Next, "apps.remove") {
		t.Fatalf("held run: detail %q next %q", run.Detail, run.Next)
	}
	got, _ := callText(t, dev, "apps.get", map[string]any{"name": "acme"})
	if !strings.Contains(got, want) || strings.Contains(got, "released") {
		t.Fatalf("apps.get: %s", got)
	}

	// Remove while it only waits: allowed, and the install's change closes.
	text, isErr = callText(t, dev, "apps.remove", map[string]any{"name": "acme", "purge": true})
	if isErr || !strings.Contains(text, "is closed") || !strings.Contains(text, "Waiting for a person to approve change #") {
		t.Fatalf("remove: %s", text)
	}
	ch, err := h.g.store.Change(run.Change)
	if err != nil || ch.State != model.ChangeClosed || !strings.Contains(ch.StateReason, "removal was asked for") {
		t.Fatalf("the install's change: %+v %v", ch, err)
	}
	if next, _ := h.g.loadRun(a.ID); next == nil || next.Action != runRemove || next.Change == run.Change {
		t.Fatalf("the remove's run: %+v", next)
	}
}

// An install at work refuses a remove with what it is doing, since when,
// and what to do: a running build names its id and builds.cancel.
func TestRemoveRefusalNamesWhatIsBuilding(t *testing.T) {
	h, _ := templateHarness(t)
	a := App{ID: "app1", Name: "acme"}
	sha := strings.Repeat("a", 40)
	id, err := h.g.store.InsertBuild(model.Build{Repo: "yard/site", Commit: sha, Component: "web", Trigger: model.TriggerPush})
	if err != nil {
		t.Fatal(err)
	}
	started := time.Date(2026, 12, 16, 9, 30, 0, 0, time.UTC)
	run := &templateRun{App: a.ID, Action: runInstall, State: runRunning, Started: started,
		Plan:  &templates.Plan{Steps: []templates.Step{{Kind: templates.StepBuild, Build: &templates.BuildStep{Component: "web", Repo: "yard/site"}}}},
		Steps: []templateStep{{Kind: stepBuild, Title: "Build web", State: runRunning, Ref: "sha:" + sha, Started: started}}}
	_, err = h.g.installOnlyWaits(run, a)
	var qe *queueError
	if !errors.As(err, &qe) || qe.status != http.StatusConflict || RefusalReason(err) != ReasonBusy {
		t.Fatalf("refusal: %v", err)
	}
	if !strings.Contains(err.Error(), fmt.Sprintf("build %d, started ", id)) {
		t.Fatalf("refusal %q names no build %d", err, id)
	}
	for _, w := range []string{"A build of acme is running", "builds.cancel (id ", "then remove the app"} {
		if !strings.Contains(err.Error(), w) {
			t.Fatalf("refusal %q lacks %q", err, w)
		}
	}

	// Being set up on the server: the step, since when, and to wait.
	run.Steps = []templateStep{{Kind: stepCluster, Title: "Make the install's space", State: runRunning, Started: started}}
	_, err = h.g.installOnlyWaits(run, a)
	if err == nil || !strings.Contains(err.Error(), "“Make the install's space”, since Wed 16 Dec 09:30 UTC") || !strings.Contains(err.Error(), "then remove the app") {
		t.Fatalf("set-up refusal: %v", err)
	}
}

// A built version its change still holds back says it isn't live, and
// what it waits for; one whose change is going live keeps the build's
// own words.
func TestHeldBuildSaysItIsNotLive(t *testing.T) {
	b := &model.AppBuild{State: model.BuildSucceeded, Message: model.BuildWords(model.BuildSucceeded), Next: buildNext(&model.AppBuild{State: model.BuildSucceeded})}
	heldBuild(b, model.Change{Number: 4, State: model.ChangeWaitingApproval})
	if !strings.Contains(b.Message, "Waiting for a person to approve change #4 before it goes live.") ||
		!strings.Contains(b.Next, "isn't live yet") || !strings.Contains(b.Next, "Changes page") || !strings.Contains(b.Next, "changes.get (number 4)") {
		t.Fatalf("held build: %+v", b)
	}
	b2 := &model.AppBuild{State: model.BuildSucceeded, Message: "built", Next: "next"}
	heldBuild(b2, model.Change{Number: 4, State: model.ChangeGoingLive})
	if b2.Message != "built" || b2.Next != "next" {
		t.Fatalf("a build going live: %+v", b2)
	}
}

// A recipe app's install an AI asks for while it waits for approval says
// so, never that the installer is running it.
func TestHeldAppInstallSaysWhoApproves(t *testing.T) {
	h := newAppsHarness(t)
	dev := heldSession(t, h, "apps:deploy")
	text, isErr := callText(t, dev, "apps.install", map[string]any{"recipe": "uptime-kuma", "name": "status"})
	if isErr {
		t.Fatalf("install: %s", text)
	}
	if !strings.Contains(text, "Waiting for a person to approve change #") || !strings.Contains(text, "Changes page") ||
		strings.Contains(text, "the agent on the box runs it") {
		t.Fatalf("held install: %s", text)
	}
}
