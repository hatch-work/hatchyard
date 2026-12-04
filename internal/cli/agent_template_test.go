package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/engine"
	"github.com/hatch-work/hatchyard/internal/gateway"
)

func (f *fakeRunner) RunTemplate(ctx context.Context, req gateway.InstallRequest) (engine.Result, error) {
	f.got = append(f.got, req)
	f.log("Publishing guests.example.com… with " + fakeAgentKeyVal)
	return f.res, f.err
}

func templateRequest(id, action string) gateway.InstallRequest {
	r := gateway.InstallRequest{ID: id, InstallID: testInstallID, Nonce: "n-" + id, Kind: "template", Action: action, App: testAppID,
		Set: map[string]string{}, CreatedAt: time.Now()}
	if action == "add" {
		r.Template = &gateway.TemplateWork{Template: "website", Install: "guests", Namespace: "app-guests"}
	}
	return r
}

func TestAgentRunsATemplateRequest(t *testing.T) {
	h := newAgentHarness(t, nil)
	os.WriteFile(filepath.Join(h.dir, agentKeyFile), []byte(fakeAgentKeyVal), 0o600)
	f := &fakeRunner{res: engine.Result{URLs: []string{"https://guests.example.com"}}}
	useFakeRunner(t, f)
	h.q.pending = []gateway.InstallRequest{templateRequest("t1", "add"), templateRequest("t2", "remove")}
	h.q.wantFinals = 2
	_, out, errOut := h.run(t)
	finals := h.q.finalUpdates()
	if len(finals) != 2 || finals[0].State != "done" || !strings.Contains(finals[0].Message, "https://guests.example.com") ||
		finals[1].State != "done" || !strings.Contains(finals[1].Message, "removed") {
		t.Fatalf("finals %+v", finals)
	}
	if len(f.got) != 2 || f.got[0].Template == nil || f.got[0].Template.Install != "guests" {
		t.Fatalf("runner got %+v", f.got)
	}
	for _, s := range []string{out, errOut, finals[0].Message} {
		if strings.Contains(s, fakeAgentKeyVal) {
			t.Fatalf("the agent key was shown: %q", s)
		}
	}
	if len(h.f.ops.calls) != 0 {
		t.Fatalf("bundle installer called: %v", h.f.ops.calls)
	}
}

func TestAgentRefusesBadTemplateRequests(t *testing.T) {
	noPlan := templateRequest("t1", "add")
	noPlan.Template = nil
	upgrade := templateRequest("t2", "upgrade")
	badApp := templateRequest("t3", "add")
	badApp.App = "../x"
	withBundle := templateRequest("t4", "add")
	withBundle.Bundle = "gitea"
	removePlan := templateRequest("t5", "remove")
	removePlan.Template = &gateway.TemplateWork{}
	recipePlan := recipeRequest("t6", "add")
	recipePlan.Template = &gateway.TemplateWork{}
	h := newAgentHarness(t, nil)
	os.WriteFile(filepath.Join(h.dir, agentKeyFile), []byte(fakeAgentKeyVal), 0o600)
	f := &fakeRunner{}
	useFakeRunner(t, f)
	h.q.pending = []gateway.InstallRequest{noPlan, upgrade, badApp, withBundle, removePlan, recipePlan}
	h.q.wantFinals = 6
	h.run(t)
	finals := h.q.finalUpdates()
	if len(finals) != 6 {
		t.Fatalf("finals %+v", finals)
	}
	for _, u := range finals {
		if u.State != "failed" || (!strings.Contains(u.Message, "nothing was run") && !strings.Contains(u.Message, "Nothing was run")) {
			t.Fatalf("final %+v", u)
		}
	}
	if len(f.got) != 0 {
		t.Fatalf("ran %+v", f.got)
	}
}
