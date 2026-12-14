package gateway

// The first start of the enforced queue (design §8): once, before anything
// else moves, every customer ArgoCD application the build pipeline
// releases to is pinned to the commit it runs now. Nothing restarts: only
// the application's targetRevision changes, to the commit whose manifests
// are applied already, and its images stay as they are.
//
//   - An application that synced is pinned to the commit it last synced,
//     recorded as a live baseline change of its app (a rollback can put it
//     back).
//   - When its branch is ahead of that commit, the head waits in a code
//     change: built, then approved like any other.
//   - An application that never synced is pinned to its branch's head (the
//     commit it was trying already), and that commit waits in a code
//     change too.
//
// Saved settings need nothing here: the migration made every component's
// released version its saved one. ArgoCD that can't be read is tried again
// every ChangeBaselineRetry; a server without the build queue has nothing
// to pin.

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
	"github.com/hatch-work/hatchyard/internal/templates"
)

// baselineTimeout bounds one try of the first start's pinning.
const baselineTimeout = 2 * time.Minute

// baselinePusher names the head commits the first start puts in changes:
// no team member pushed them through the queue, so they need approval.
const baselinePusher = "hatchyard-change-queue"

// baselineTick runs the first start's pinning, once.
func (g *Gateway) baselineTick(ctx context.Context) {
	if !g.chg.baselineMu.TryLock() {
		return
	}
	defer g.chg.baselineMu.Unlock()
	at, err := g.store.BaselineAt()
	if err != nil || !at.IsZero() {
		return
	}
	now := g.now()
	if now.Before(g.chg.baselineNext) {
		return
	}
	if g.chg.images == nil {
		// No build queue on this server: nothing to pin.
		_ = g.store.SetBaselineAt(now)
		return
	}
	if !g.HasBundle("argocd") {
		// ArgoCD isn't there (yet): look again later rather than mark the
		// pinning done, so applications already running are never missed.
		g.chg.baselineNext = now.Add(model.ChangeBaselineRetry)
		return
	}
	bctx, cancel := context.WithTimeout(ctx, baselineTimeout)
	defer cancel()
	if err := g.runBaseline(bctx); err != nil {
		g.chg.baselineNext = now.Add(model.ChangeBaselineRetry)
		g.changeLog().WarnContext(ctx, "changes: what runs could not be pinned yet; trying again", "err", err.Error())
		return
	}
	if err := g.store.SetBaselineAt(now); err != nil {
		g.changeLog().WarnContext(ctx, "changes: the first start's pinning could not be recorded", "err", err.Error())
	}
}

// runBaseline pins every customer application, and opens the changes for
// the commits that wait. It is safe to repeat.
func (g *Gateway) runBaseline(ctx context.Context) error {
	apps, err := g.chg.images.BaselineApps(ctx)
	if err != nil {
		return err
	}
	var failed []string
	for _, b := range apps {
		if err := g.baselineApp(ctx, b); err != nil {
			failed = append(failed, b.App+": "+err.Error())
		}
	}
	if len(failed) > 0 {
		return fmt.Errorf("%s", strings.Join(failed, "; "))
	}
	g.changeLog().InfoContext(ctx, "changes: pinned what runs on the first start", "apps", len(apps))
	return nil
}

func (g *Gateway) baselineApp(ctx context.Context, b BaselineApp) error {
	org, name, ok := strings.Cut(b.Repo, "/")
	if !ok {
		return fmt.Errorf("its repository %q is not org/name", b.Repo)
	}
	appID, appName := model.ChangeRepoAppPrefix+b.Repo, b.Repo
	if a, ok := g.appForRepo(ctx, b.Repo); ok {
		appID, appName = a.ID, a.Name
	}
	component := baselineComponent(org, name, b.App)
	running := b.Running
	if running == "" {
		// Never synced: it was trying its branch's head; it stays there.
		if b.Head == "" {
			return fmt.Errorf("it never synced and its branch's head can't be read")
		}
		if err := g.chg.images.PinRevision(ctx, b.App, b.Repo, b.Head, 0); err != nil {
			return err
		}
		return g.baselineWaiting(ctx, b, model.ChangeBaselineFirstSummary)
	}
	ch, err := g.baselineChange(appID, appName, b.Repo, running)
	if err != nil {
		return err
	}
	if b.Target != running {
		if err := g.chg.images.PinRevision(ctx, b.App, b.Repo, running, ch.Number); err != nil {
			return err
		}
	}
	image, digest := baselineImage(org, name, component, b.Images)
	if err := g.store.PutReleases([]model.ReleaseRecord{{AppID: appID, Component: component, Change: ch.Number, Commit: running,
		Image: image, Digest: digest, At: g.now()}}); err != nil {
		return err
	}
	if b.Head != "" && b.Head != running {
		return g.baselineWaiting(ctx, b, model.ChangeBaselineAheadSummary)
	}
	return nil
}

// baselineWaiting opens the code change of b's branch head, needing
// approval, and starts its build where the build queue has none of it.
func (g *Gateway) baselineWaiting(ctx context.Context, b BaselineApp, summary string) error {
	ch, err := g.OpenCodeChange(ctx, CodePush{Repo: b.Repo, Commit: b.Head, Ref: "refs/heads/main", PusherLogin: baselinePusher, Push: true})
	if err != nil {
		return err
	}
	if ch.Summary != summary && ch.State == model.ChangeBuilding && ch.ClientID == model.ChangePushClient {
		_ = g.store.Changes(func(tx *store.ChangeTx) error {
			ch.Summary = summary
			return tx.Update(ch, model.ChangeBuilding)
		})
	}
	if builds, err := g.store.BuildsForCommit(b.Repo, b.Head); err == nil && len(builds) == 0 {
		if _, ok := g.Tool("builds.start"); ok {
			if _, err := g.runTool(ctx, model.ChangeGatewayClient, "builds.start", map[string]any{"repo": b.Repo, "commit": b.Head}); err != nil {
				g.changeLog().WarnContext(ctx, "changes: the build of a commit waiting since the first start could not be started", "repo", b.Repo, "err", err.Error())
			}
		}
	}
	return nil
}

// baselineChange is app's live baseline change, made now if it has none.
func (g *Gateway) baselineChange(appID, appName, repo, commit string) (model.Change, error) {
	g.chg.mu.Lock()
	defer g.chg.mu.Unlock()
	live, err := g.store.ListChanges(store.ChangeFilter{AppID: appID, States: []model.ChangeState{model.ChangeLive}})
	if err != nil {
		return model.Change{}, err
	}
	for _, c := range live {
		if c.Kind == model.ChangeKindBaseline {
			return c, nil
		}
	}
	now := g.now()
	by := model.ChangeActor{Operator: true}
	ch := model.Change{Kind: model.ChangeKindBaseline, State: model.ChangeLive, StateReason: "Live: what ran when the change queue started.",
		AppID: appID, AppName: appName, Repo: repo, Commit: commit, Summary: model.ChangeBaselineSummary, Risk: model.ChangeRiskUnknown,
		ClientID: model.ChangeGatewayClient, RequestedBy: by, DecidedBy: &by, ApproverSet: model.ChangeApproversAny,
		OpenedAt: now, ReadyAt: now, DecidedAt: now, GoingLiveAt: now, LiveAt: now, Candidates: []model.ChangeCandidate{}}
	err = g.store.Changes(func(tx *store.ChangeTx) error {
		if err := tx.Insert(&ch); err != nil {
			return err
		}
		if err := tx.Event(model.ChangeEvent{Change: ch.Number, At: now, What: model.ChangeEventOpened, Actor: &by, Detail: ch.Summary}); err != nil {
			return err
		}
		return tx.Event(model.ChangeEvent{Change: ch.Number, At: now, What: model.ChangeEventLive, Detail: "Pinned to " + shortCommit(commit) + ", the commit it ran; nothing restarted."})
	})
	return ch, err
}

// baselineComponent is the component of pipeline application app of
// org/name: "" for the repository's own.
func baselineComponent(org, name, app string) string {
	base, err := templates.PipelineApp(org, name, "")
	if err != nil || app == base {
		return ""
	}
	return strings.TrimPrefix(app, base+"-")
}

// baselineImage is the pipeline's image of a component among an
// application's kustomize images, with its digest; "" when it runs none
// by digest.
func baselineImage(org, name, component string, images []string) (string, string) {
	want, err := templates.PipelineImage(org, name, component)
	if err != nil {
		return "", ""
	}
	for _, im := range images {
		n, ref, ok := strings.Cut(im, "=")
		if !ok || n != want {
			continue
		}
		if img, digest, ok := strings.Cut(ref, "@"); ok && strings.HasPrefix(digest, "sha256:") {
			return img, digest
		}
	}
	return "", ""
}
