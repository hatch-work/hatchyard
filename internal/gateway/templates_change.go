package gateway

// A template run and its change (design §2.5): an install builds first,
// then waits for its change to go live before anything runs on the server;
// a remove waits for its change before anything stops.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/templates"
)

// changeAnnotation is on an ArgoCD application a release made or moved.
const changeAnnotation = model.ChangeAnnotation

// runCaller is ctx acting as whoever asked for run: its in-process calls
// (builds.start, its commits) open changes as them. A run from before the
// queue knew its asker acts as Hatchyard itself, whose changes need
// approval.
func runCaller(ctx context.Context, run *templateRun) context.Context {
	if run.Actor == nil {
		return asSystem(ctx)
	}
	return withCaller(ctx, *run.Actor, run.Client)
}

// openRunChange opens the change run waits for, as ctx's caller (who
// becomes the run's asker), unless the run's change is still open. A
// change that went live is never reused: a retry after it asks again, and
// the run waits for the new change before going on.
func (g *Gateway) openRunChange(ctx context.Context, run *templateRun, a App) error {
	pol, err := g.ChangePolicy()
	if err != nil {
		return err
	}
	actor, client := g.changeCaller(ctx, a.Name, pol)
	run.Actor, run.Client = &actor, client
	if run.Change > 0 {
		if ch, err := g.store.Change(run.Change); err == nil && ch.State.Open() {
			return nil
		}
		for i := range run.Steps {
			if run.Steps[i].Kind == stepAwait {
				run.Steps[i].State, run.Steps[i].Started, run.Steps[i].Detail, run.Steps[i].Next = runWaiting, time.Time{}, "", ""
			}
		}
	}
	kind, summary := model.ChangeKindInstall, "Install "+a.Name+" (the "+a.Template+" template)."
	if run.Action == runRemove {
		kind, summary = model.ChangeKindRemove, "Remove "+a.Name+"."
		if run.Purge {
			summary = "Remove " + a.Name + " and delete its data."
		}
	}
	repo := ""
	if rs := planStep(run.Plan, templates.StepRepo, 0); kind == model.ChangeKindInstall && rs != nil && rs.Repo != nil {
		// The install's change puts the repository's first commit live:
		// its push opens no change of its own (OpenCodeChange).
		repo = rs.Repo.Org + "/" + rs.Repo.Name
	}
	ch, err := g.openRepoChange(ctx, kind, a, repo, summary, model.ChangeRelease{TemplateRun: true})
	if err != nil {
		return err
	}
	run.Change = ch.Number
	return nil
}

// stepAwaitChange waits for the run's change to go live.
func (g *Gateway) stepAwaitChange(ctx context.Context, run *templateRun, sp *templateStep) runResult {
	if run.Change == 0 {
		return runResult{state: runFailed, detail: "This run has no change to wait for.", next: callAgain(run) + " to ask for one."}
	}
	ch, err := g.store.Change(run.Change)
	if err != nil {
		return runResult{state: runRunning, detail: "The change queue could not be read just now; trying again."}
	}
	switch {
	case ch.State == model.ChangeLive:
		return runResult{state: runDone, detail: fmt.Sprintf("Change #%d is live.", ch.Number)}
	case !ch.State.Open():
		return runResult{state: runFailed, detail: fmt.Sprintf("Change #%d didn't go live (%s).", ch.Number, strings.TrimSuffix(ch.StateReason, ".")), next: callAgain(run) + " to ask again."}
	}
	res := runResult{state: runRunning, detail: model.ChangeHeldWords(ch)}
	if ch.State == model.ChangeWaitingApproval {
		res.next = model.ChangeApproveWhere
		if run.Action == runInstall {
			res.next += " " + removeWhileHeldWords
		}
	}
	return res
}

// runRelease is what deploy step n of run puts live: the commit its build
// built, and the images of that build by digest. A deploy step without a
// build runs the repository's branch head as it is now.
func (g *Gateway) runRelease(ctx context.Context, run *templateRun, n int) (string, []string, error) {
	bs := planStep(run.Plan, templates.StepBuild, n)
	var built *templateStep
	for i := range run.Steps {
		if run.Steps[i].Kind == stepBuild && run.Steps[i].N == n {
			built = &run.Steps[i]
		}
	}
	if bs == nil || bs.Build == nil || built == nil {
		rs := planStep(run.Plan, templates.StepRepo, 0)
		if rs == nil || rs.Repo == nil {
			return "", nil, errors.New("the plan has no repository to deploy; this is a bug in hatchyard")
		}
		head, _, err := g.branchHead(ctx, run.Key, rs.Repo, templates.SiteBranch)
		if err != nil || !fullCommitRe.MatchString(head) {
			return "", nil, errors.New("the repository's main branch could not be read; try again")
		}
		return head, nil, nil
	}
	commit, ok := strings.CutPrefix(built.Ref, "built:")
	if !ok || !fullCommitRe.MatchString(commit) {
		return "", nil, errors.New("the build of this install is not known; call the same tool again to build it again")
	}
	builds, err := g.store.BuildsForCommit(bs.Build.Repo, commit)
	if err != nil {
		return "", nil, err
	}
	var last *model.Build
	for i := range builds {
		if builds[i].Component == bs.Build.Component && builds[i].State == model.BuildSucceeded && builds[i].Digest != "" {
			last = &builds[i]
		}
	}
	if last == nil {
		// Built by Jenkins: no image by digest is known here, so the
		// commit's manifests run as they are; a rollback to this install
		// puts the commit back with no override.
		rec := model.ReleaseRecord{AppID: run.App, Component: bs.Build.Component, Change: run.Change, Commit: commit, At: g.now()}
		if err := g.store.PutReleases([]model.ReleaseRecord{rec}); err != nil {
			return "", nil, err
		}
		return commit, nil, nil
	}
	image := strings.TrimSuffix(last.Image, ":"+last.Commit)
	rec := model.ReleaseRecord{AppID: run.App, Component: last.Component, Change: run.Change, ArgoApp: last.App, Commit: commit, Image: image, Digest: last.Digest, At: g.now()}
	if err := g.store.PutReleases([]model.ReleaseRecord{rec}); err != nil {
		return "", nil, err
	}
	return commit, []string{image + "@" + last.Digest}, nil
}
