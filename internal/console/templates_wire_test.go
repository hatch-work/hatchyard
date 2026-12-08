package console

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/recipes"
	"github.com/hatch-work/hatchyard/internal/templates"
)

// wiredKit is an app stack whose later apps take values from the first:
// the mailing list its admin password from the document app's API token,
// and the hub its docs key, a whole credential.
const wiredKit = `template: 1
name: kit
kind: app-stack
title: Wired kit
summary: Apps that take values from each other.
components:
  - name: docs
    recipe: anythingllm
  - name: mail
    recipe: listmonk
    wire:
      admin_password: docs.api_token
  - name: hub
    recipe: hub
    wire:
      docs.value: docs.api_token
ai:
  tools: [apps]
`

// setWiredKit adds the hub recipe (anythingllm with a required generic
// API key) and the wired kit to the console's catalog.
func setWiredKit(t *testing.T, s *Server) {
	t.Helper()
	hub := *s.recipes["anythingllm"]
	hub.Name = "hub"
	hub.Needs = append(slices.Clone(hub.Needs), recipes.Need{Type: "generic.api_key", As: "docs", Env: map[string]string{"DOCS_KEY": "value"}})
	s.recipes["hub"] = &hub
	tp, err := templates.Parse("kit/template.yaml", []byte(wiredKit), recipes.BuiltinTypes)
	if err != nil {
		t.Fatal(err)
	}
	if vs := templates.CheckCatalog(tp, s.recipes); len(vs) > 0 {
		t.Fatal(vs)
	}
	s.tmpls["kit"] = tp
}

func (g *fakeGateway) setOutputs(name string, outs ...string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for i := range g.apps {
		if g.apps[i].Name == name {
			g.apps[i].Outputs = outs
		}
	}
}

// A stack's wires are never asked for, never sent by the console, and
// reach the gateway as where each value comes from; an app waits for the
// app it takes from to run and to have the value.
func TestAppStackWires(t *testing.T) {
	e, a, g, _, id := templateSetup(t)
	setWiredKit(t, e.srv)
	ctx := context.Background()
	path := "/installs/" + id + "/market/templates/kit/install"

	body := a.do("GET", path, nil).Body.String()
	if strings.Contains(body, "listmonk (mail): Admin password") || strings.Contains(body, "cred.hub.docs") {
		t.Fatalf("the form asks for a wired value: %s", body)
	}
	if !strings.Contains(body, "takes the API token of kit-docs, so you are not asked for them") || !strings.Contains(body, "cred.hub.openai") {
		t.Fatalf("the form does not say what is wired: %s", body)
	}

	rec := a.do("POST", path, url.Values{"csrf": {a.csrf(path)}, "name": {"team"}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("install: %d %s", rec.Code, rec.Body.String())
	}
	if len(g.appInputs) != 3 {
		t.Fatalf("apps %+v", g.appInputs)
	}
	docsID := g.apps[0].ID
	want := []gateway.AppWire{{To: "settings.admin_password", From: docsID, Value: "api_token"}}
	if !slices.Equal(g.appInputs[1].Wires, want) {
		t.Fatalf("mail's wires %+v, want %+v", g.appInputs[1].Wires, want)
	}
	want = []gateway.AppWire{{To: "docs.value", From: docsID, Value: "api_token"}}
	if !slices.Equal(g.appInputs[2].Wires, want) {
		t.Fatalf("hub's wires %+v, want %+v", g.appInputs[2].Wires, want)
	}
	if len(g.appInputs[0].Wires) != 0 || len(g.secretPuts) != 0 {
		t.Fatalf("docs' wires %+v; puts %+v", g.appInputs[0].Wires, g.secretPuts)
	}

	// docs first; mail only once docs runs and has its API token.
	e.srv.AdvanceTemplates(ctx)
	mailID, hubID := g.apps[1].ID, g.apps[2].ID
	if len(g.queuedFor(docsID)) != 1 || len(g.queued) != 1 {
		t.Fatalf("queued %+v", g.queued)
	}
	g.finishRequests("done", "")
	g.setApp("team-docs", "running", "", "docs.example.com")
	g.setOutputs("team-docs", "admin_username", "admin_password", "api_token")
	e.srv.AdvanceTemplates(ctx)
	if len(g.queuedFor(mailID)) != 1 {
		t.Fatalf("mail not queued: %+v", g.queued)
	}
	g.finishRequests("done", "")
	g.setApp("team-mail", "running", "", "mail.example.com")
	e.srv.AdvanceTemplates(ctx)
	if len(g.queuedFor(hubID)) != 1 {
		t.Fatalf("hub not queued: %+v", g.queued)
	}

	// An update of the hub's credentials neither asks for nor drops the
	// wired one.
	hub, _ := appByID(g.apps, hubID)
	got := unwired(e.srv.recipes["hub"], hub)
	if len(got.Needs) != 1 || got.Needs[0].As != "openai" || len(e.srv.recipes["hub"].Needs) != 2 {
		t.Fatalf("the hub's needs as the console sees them: %+v", got.Needs)
	}
	mail, _ := appByID(g.apps, mailID)
	if s := unwired(e.srv.recipes["listmonk"], mail).SecretSettings(); len(s) != 0 {
		t.Fatalf("mail's secret settings as the console sees them: %v", s)
	}
}

// An app does not install while the app it takes a value from cannot give
// it, and says which and why.
func TestAppStackWireWaitsForTheGiver(t *testing.T) {
	docs := gateway.App{ID: strings.Repeat("a", 32), Name: "team-docs", State: "installing"}
	mail := gateway.App{ID: strings.Repeat("b", 32), Name: "team-mail", State: "new",
		Wires: []gateway.AppWire{{To: "settings.admin_password", From: docs.ID, Value: "api_token"}}}
	ref := stackRef{app: mail.ID}
	res, wait := wiresReady(ref, mail, []gateway.App{docs, mail})
	if !wait || res.state != "running" || !strings.Contains(res.detail, "Waiting for team-docs") {
		t.Fatalf("installing giver: %+v %v", res, wait)
	}
	docs.State = "running"
	res, wait = wiresReady(ref, mail, []gateway.App{docs, mail})
	if !wait || res.state != "failed" || !strings.Contains(res.detail, "first-run setup did not make it") {
		t.Fatalf("giver without the value: %+v %v", res, wait)
	}
	docs.Outputs = []string{"api_token"}
	if res, wait = wiresReady(ref, mail, []gateway.App{docs, mail}); wait {
		t.Fatalf("ready giver: %+v", res)
	}
	docs.State = "needs-setup"
	if res, wait = wiresReady(ref, mail, []gateway.App{docs, mail}); !wait || res.state != "failed" || !strings.Contains(res.detail, "fix team-docs first") {
		t.Fatalf("giver waiting for its setup: %+v", res)
	}
	if res, wait = wiresReady(ref, mail, []gateway.App{mail}); !wait || res.state != "failed" {
		t.Fatalf("giver gone: %+v", res)
	}
}
