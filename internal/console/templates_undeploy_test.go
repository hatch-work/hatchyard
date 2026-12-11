package console

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/templates"
)

// argoOnlyOps is a workspace whose ArgoCD holds apps (by name, as
// argocd.app_get answers them); only its tool calls are used.
type argoOnlyOps struct {
	templateOps
	apps    map[string]map[string]any
	hidden  map[string]bool // listed, but gone when read
	deletes []string
}

func (o *argoOnlyOps) CallTool(_ context.Context, _, name string, args map[string]any) (map[string]any, error) {
	switch name {
	case "argocd.app_list":
		var items []any
		for n := range o.apps {
			items = append(items, map[string]any{"metadata": map[string]any{"name": n}})
		}
		return map[string]any{"items": items}, nil
	case "argocd.app_get":
		n := args["name"].(string)
		a, ok := o.apps[n]
		if !ok || o.hidden[n] {
			return nil, errors.New(`the tool answered with status 404: {"error":"application not found"}`)
		}
		return a, nil
	case "argocd.app_delete":
		if args["cascade"] != true {
			return nil, errors.New("not with cascade")
		}
		n := args["name"].(string)
		o.deletes = append(o.deletes, n)
		delete(o.apps, n)
		return map[string]any{}, nil
	}
	return nil, errors.New("no tool " + name)
}

// planned is the deploy step of the install under test.
var planned = templates.DeployStep{App: "yard-guests", Project: "app-guests", Namespace: "guests",
	RepoURL: "https://git.example.com/yard/guests-deploy.git", SourceRepo: "yard/guests"}

// argoAppOf is an application as argocd.app_get answers it.
func argoAppOf(project, ns, repoURL, sourceRepo string) map[string]any {
	return map[string]any{
		"metadata": map[string]any{"name": planned.App, "annotations": map[string]any{"hatchyard.dev/source-repo": sourceRepo}},
		"spec": map[string]any{"project": project, "destination": map[string]any{"namespace": ns},
			"source": map[string]any{"repoURL": repoURL}},
	}
}

func undeployPlan() *templates.Plan {
	d := planned
	return &templates.Plan{Steps: []templates.Step{{Kind: templates.StepDeploy, Deploy: &d}}}
}

// The install's own application is deleted with cascade, and the step
// finishes once it is gone, with no problem raised.
func TestUndeployDeletesItsOwnApp(t *testing.T) {
	e := newEnv(t, "")
	ti := &templateInstall{ID: "t1", Name: "guests", TeamID: 7}
	ops := &argoOnlyOps{apps: map[string]map[string]any{planned.App: argoAppOf(planned.Project, planned.Namespace, planned.RepoURL, planned.SourceRepo)}}
	res := e.srv.stepUndeploy(context.Background(), ti, ops, "k", undeployPlan(), templateStep{})
	if res.state != "running" || res.ref != "deleting" || !slices.Equal(ops.deletes, []string{planned.App}) {
		t.Fatalf("first turn %+v, deletes %v", res, ops.deletes)
	}
	res = e.srv.stepUndeploy(context.Background(), ti, ops, "k", undeployPlan(), templateStep{Ref: res.ref})
	if res.state != "done" || strings.Contains(res.detail, foreignAppLeft) {
		t.Fatalf("second turn %+v", res)
	}
	if ps, _ := e.store.OpenProblems(); len(ps) != 0 {
		t.Fatalf("problems %+v", ps)
	}
}

// An application that has the planned name but differs in any of the four
// is someone else's: never deleted, a problem raised, the remove goes on
// and says so in plain words.
func TestUndeployLeavesAnotherInstallsApp(t *testing.T) {
	d := planned
	for _, c := range []struct {
		field string
		app   map[string]any
	}{
		{"project", argoAppOf("app-other", d.Namespace, d.RepoURL, d.SourceRepo)},
		{"namespace", argoAppOf(d.Project, "other", d.RepoURL, d.SourceRepo)},
		{"repoURL", argoAppOf(d.Project, d.Namespace, "https://git.example.com/yard/other-deploy.git", d.SourceRepo)},
		{"source repo", argoAppOf(d.Project, d.Namespace, d.RepoURL, "yard/other")},
	} {
		t.Run(c.field, func(t *testing.T) {
			e := newEnv(t, "")
			ti := &templateInstall{ID: "t1", Name: "guests", TeamID: 7}
			ops := &argoOnlyOps{apps: map[string]map[string]any{planned.App: c.app}}
			res := e.srv.stepUndeploy(context.Background(), ti, ops, "k", undeployPlan(), templateStep{})
			if len(ops.deletes) != 0 {
				t.Fatalf("deleted %v", ops.deletes)
			}
			if res.state != "done" || !strings.Contains(res.detail, foreignAppLeft) {
				t.Fatalf("result %+v", res)
			}
			ps, _ := e.store.OpenProblems()
			if len(ps) != 1 || ps[0].Kind != problemTemplateAppNotOurs || ps[0].TeamID != 7 || !strings.Contains(ps[0].Detail, planned.App) {
				t.Fatalf("problems %+v", ps)
			}
		})
	}
}

// An application gone between the list and the read is no reason to stop.
func TestUndeployCarriesOnWhenTheAppIsGone(t *testing.T) {
	e := newEnv(t, "")
	ti := &templateInstall{ID: "t1", Name: "guests", TeamID: 7}
	ops := &argoOnlyOps{apps: map[string]map[string]any{planned.App: argoAppOf(planned.Project, planned.Namespace, planned.RepoURL, planned.SourceRepo)},
		hidden: map[string]bool{planned.App: true}}
	res := e.srv.stepUndeploy(context.Background(), ti, ops, "k", undeployPlan(), templateStep{})
	if res.state != "done" || len(ops.deletes) != 0 || strings.Contains(res.detail, foreignAppLeft) {
		t.Fatalf("result %+v, deletes %v", res, ops.deletes)
	}
	if ps, _ := e.store.OpenProblems(); len(ps) != 0 {
		t.Fatalf("problems %+v", ps)
	}
}
