package gateway

// The first start of the enforced queue (design §8): once, before anything
// else moves, every customer ArgoCD application the build pipeline
// releases to is pinned to the commit it runs now. Nothing restarts: only
// the application's targetRevision changes, to the commit whose manifests
// are applied already, and its images stay as they are.
//
//   - An application that deployed is pinned to the commit it last
//     deployed (its newest history entry, not where its spec points),
//     recorded as a live baseline change of its app with the images it
//     ran, so a rollback can put both back. The pin is made only while it
//     still runs that commit.
//   - When its branch is ahead of that commit, the head waits in a code
//     change opened as Hatchyard itself: built, then approved by a person.
//   - An application that never deployed stays as it is; its branch's
//     head waits for approval the same way.
//   - Helm, several-source and unknown applications are skipped with a
//     plain reason, and each outcome is recorded (GET /api/changes/baseline).
//
// Saved settings need nothing here: the migration made every component's
// released version the one the server holds. ArgoCD that can't be read,
// and applications that failed, are tried again every ChangeBaselineRetry;
// those pinned or skipped are not. An application syncing, or whose spec
// names images it never deployed, is pending: looked at again every
// ChangeBaselineSyncRetry, and failed (listed with why) once it has been
// pending for ChangeBaselinePendingLimit. A server without the build queue
// has nothing to pin.

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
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

// errBaselineSyncing is runBaseline's answer while an application syncs.
var errBaselineSyncing = errors.New("a sync is under way")

// BaselineWaitingToSync starts the reason of an application whose spec
// names images its deploys never ran: pending, left as it is.
const BaselineWaitingToSync = "waiting to sync"

// baselineTick runs the first start's pinning until every application is
// pinned or skipped for good. Apps pinned already are not run again.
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
	g.chg.baselineNext = now.Add(model.ChangeBaselineRetry)
	if g.chg.images == nil {
		// No build queue on this server: nothing to pin.
		g.markBaseline(ctx, now)
		return
	}
	if !g.HasBundle("argocd") {
		// ArgoCD isn't there (yet): look again later rather than mark the
		// pinning done, so applications already running are never missed.
		return
	}
	bctx, cancel := context.WithTimeout(ctx, baselineTimeout)
	defer cancel()
	if err := g.runBaseline(asSystem(bctx)); err != nil {
		if errors.Is(err, errBaselineSyncing) {
			// An application is syncing: look again soon.
			g.chg.baselineNext = now.Add(model.ChangeBaselineSyncRetry)
			g.changeLog().InfoContext(ctx, "changes: an application is syncing; pinning it on the next round", "err", err.Error())
			return
		}
		g.changeLog().WarnContext(ctx, "changes: what runs could not all be pinned yet; trying again", "err", err.Error())
		return
	}
	g.markBaseline(ctx, now)
}

// markBaseline records the first start's pinning done; when that can't be
// saved it is tried again after model.ChangeBaselineRetry, not every tick.
func (g *Gateway) markBaseline(ctx context.Context, now time.Time) {
	if err := g.store.SetBaselineAt(now); err != nil {
		g.chg.baselineNext = now.Add(model.ChangeBaselineRetry)
		g.changeLog().WarnContext(ctx, "changes: the first start's pinning could not be recorded", "err", err.Error())
	}
}

// runBaseline pins every customer application not pinned yet, records how
// each went, and opens the changes for the commits that wait. It is safe
// to repeat: an error means some application is to be tried again.
func (g *Gateway) runBaseline(ctx context.Context) error {
	apps, err := g.chg.images.BaselineApps(ctx)
	if err != nil {
		return err
	}
	prev := map[string]model.BaselineOutcome{}
	if list, err := g.store.BaselineApps(); err == nil {
		for _, o := range list {
			prev[o.App] = o
		}
	}
	var failed, syncing []string
	for _, b := range apps {
		if p, ok := prev[b.App]; ok && (p.Outcome == model.BaselinePinned || p.Outcome == model.BaselineSkipped) {
			continue
		}
		var o model.BaselineOutcome
		if b.Operating && b.Skip == "" {
			// A sync is under way: what it runs is moving.
			o = model.BaselineOutcome{Outcome: model.BaselinePending, Reason: "a sync is under way"}
		} else {
			o = g.baselineApp(ctx, b)
		}
		o.App, o.Repo, o.At = b.App, b.Repo, g.now()
		if o.Outcome == model.BaselinePending {
			o = baselinePending(o, prev[b.App])
			if o.Outcome == model.BaselinePending {
				syncing = append(syncing, b.App)
			}
		}
		switch o.Outcome {
		case model.BaselineFailed:
			failed = append(failed, b.App+": "+o.Reason)
		case model.BaselineSkipped:
			g.changeLog().InfoContext(ctx, "changes: an application was left as it is on the first start", "argocd_app", b.App, "why", o.Reason)
		}
		if err := g.store.PutBaselineApp(o); err != nil {
			failed = append(failed, b.App+": its outcome could not be saved")
		}
	}
	if len(failed) > 0 {
		return fmt.Errorf("%s", strings.Join(failed, "; "))
	}
	if len(syncing) > 0 {
		return fmt.Errorf("%w: %s", errBaselineSyncing, strings.Join(syncing, ", "))
	}
	g.changeLog().InfoContext(ctx, "changes: pinned what runs on the first start", "apps", len(apps))
	return nil
}

// baselinePending is pending outcome o, its At the time it first became
// pending (from p, the application's last outcome): once that is
// ChangeBaselinePendingLimit ago it is failed, with why. A failure of
// this kind stays failed until the application settles.
func baselinePending(o, p model.BaselineOutcome) model.BaselineOutcome {
	since := o.At
	if p.Outcome == model.BaselinePending || (p.Outcome == model.BaselineFailed && strings.HasPrefix(p.Reason, baselineStillPrefix)) {
		since = p.At
	}
	if o.At.Sub(since) < model.ChangeBaselinePendingLimit {
		o.At = since
		return o
	}
	return model.BaselineOutcome{App: o.App, Repo: o.Repo, Outcome: model.BaselineFailed, At: since,
		Reason: fmt.Sprintf("%s %s (%s), so it was not pinned; it is pinned once it settles", baselineStillPrefix, model.ChangeBaselinePendingLimit, o.Reason)}
}

// baselineStillPrefix starts the reason of an application failed for
// staying pending too long.
const baselineStillPrefix = "It did not settle within"

// baselineApp pins one application: what it ran when the queue started
// becomes a live baseline change of its app (a rollback can put it back,
// its commit and its images), and a branch ahead of it waits in a code
// change for approval. Nothing restarts.
func (g *Gateway) baselineApp(ctx context.Context, b BaselineApp) model.BaselineOutcome {
	skip := func(why string) model.BaselineOutcome {
		return model.BaselineOutcome{Outcome: model.BaselineSkipped, Reason: why}
	}
	failed := func(why string) model.BaselineOutcome {
		return model.BaselineOutcome{Outcome: model.BaselineFailed, Reason: why}
	}
	if b.Skip != "" {
		return skip(b.Skip)
	}
	org, name, ok := strings.Cut(b.Repo, "/")
	if !ok {
		return skip(fmt.Sprintf("its repository %q is not org/name", b.Repo))
	}
	component, ok := g.baselineComponent(org, name, b.App)
	if !ok {
		return skip("it isn't an application its repository's pipeline deploys to, so the queue can't tell which part of the code it runs")
	}
	appID, appName := model.ChangeRepoAppPrefix+b.Repo, b.Repo
	if a, ok := g.appForRepo(ctx, b.Repo); ok {
		appID, appName = a.ID, a.Name
	}
	if b.Running == "" {
		// Never deployed: it stays as it is. Its branch's head waits for
		// approval; nothing is pinned before that.
		if b.Head == "" {
			return skip("it never deployed and its branch's head can't be read")
		}
		ch, err := g.baselineWaiting(ctx, b, model.ChangeBaselineFirstSummary)
		if err != nil {
			return failed(sentenceOf(err))
		}
		o := skip("it never deployed; it stays as it is until its branch's head is approved")
		o.Change, o.Head = ch, b.Head
		return o
	}
	if len(b.Images) > 0 && !b.Synced && !sameImages(b.Images, b.Deployed) {
		// Its spec names images that never synced: pinning would put them
		// live. It stays as it is and is looked at again.
		return model.BaselineOutcome{Outcome: model.BaselinePending, Reason: BaselineWaitingToSync + ": its spec names images it never deployed, so the queue can't tell what runs"}
	}
	ch, err := g.baselineChange(appID, appName, b.Repo, b.Running)
	if err != nil {
		return failed("its baseline change could not be saved")
	}
	if b.Target != b.Running {
		err := g.chg.images.PinRevision(ctx, b.App, b.Repo, b.Running, ch.Number)
		switch {
		case errors.Is(err, ErrPinMoved):
			return failed(ErrPinMoved.Error())
		case err != nil:
			return failed(sentenceOf(err))
		}
	}
	image, digest := baselineImage(org, name, component, b.Deployed)
	if err := g.store.PutReleases([]model.ReleaseRecord{{AppID: appID, Component: component, Change: ch.Number, ArgoApp: b.App, Commit: b.Running,
		Image: image, Digest: digest, At: g.now()}}); err != nil {
		return failed("what it runs could not be recorded")
	}
	o := model.BaselineOutcome{Outcome: model.BaselinePinned, Change: ch.Number}
	if b.Head != "" && b.Head != b.Running {
		if _, err := g.baselineWaiting(ctx, b, model.ChangeBaselineAheadSummary); err != nil {
			return failed(sentenceOf(err))
		}
		o.Head = b.Head
	}
	return o
}

// sameImages reports whether a and b name the same images, in any order.
func sameImages(a, b []string) bool {
	return len(a) == len(b) && !slices.ContainsFunc(a, func(x string) bool { return !slices.Contains(b, x) })
}

// baselineWaiting opens the code change of b's branch head as Hatchyard
// itself, so it needs approval, and starts its build where the build queue
// has none of it. A head that already had a change (declined, failed or
// any other) is not opened again.
func (g *Gateway) baselineWaiting(ctx context.Context, b BaselineApp, summary string) (int64, error) {
	if prior, err := g.store.ListChanges(store.ChangeFilter{Repo: b.Repo, Commit: b.Head}); err == nil && len(prior) > 0 {
		return prior[0].Number, nil
	}
	ctx = asSystem(ctx)
	ch, err := g.OpenCodeChange(ctx, CodePush{Repo: b.Repo, Commit: b.Head, Ref: "refs/heads/main", PusherLogin: baselinePusher})
	if err != nil {
		return 0, err
	}
	if ch.Summary != summary && ch.State == model.ChangeBuilding && ch.RequestedBy.System {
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
	return ch.Number, nil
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
	by := model.SystemActor()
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

// baselineComponent is the component ArgoCD application app runs for
// org/name, from the recorded mapping: a build of the repository that
// deployed to app, else the repository's own pipeline application. ok is
// false when app is neither.
func (g *Gateway) baselineComponent(org, name, app string) (string, bool) {
	if builds, err := g.store.ListBuilds(org+"/"+name, 200); err == nil {
		for _, b := range builds {
			if b.App == app {
				return b.Component, true
			}
		}
	}
	if base, err := templates.PipelineApp(org, name, ""); err == nil && app == base {
		return "", true
	}
	return "", false
}

// baselineImage is the pipeline's image of a component among the
// kustomize images an application deployed, with its digest; the image
// alone, with "" digest, when it ran none by digest (its manifests' own).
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
	return want, ""
}

// BaselineReport is GET /api/changes/baseline: how the first start's
// pinning went, per ArgoCD application, and any application whose image
// moved since the queue's last release of it ("changed outside the
// queue").
type BaselineReport struct {
	Done bool                    `json:"done"`
	At   *time.Time              `json:"at,omitempty"`
	Apps []model.BaselineOutcome `json:"apps"`
}

// ChangedOutsideWords is how the baseline report marks an application
// whose image no release of the queue set.
const ChangedOutsideWords = "changed outside the queue"

// BaselineReport reads the report, checking what each pinned application
// runs now against the queue's last release of it.
func (g *Gateway) BaselineReport(ctx context.Context) (BaselineReport, error) {
	at, err := g.store.BaselineAt()
	if err != nil {
		return BaselineReport{}, err
	}
	apps, err := g.store.BaselineApps()
	if err != nil {
		return BaselineReport{}, err
	}
	rep := BaselineReport{Done: !at.IsZero(), Apps: apps}
	if rep.Done {
		rep.At = &at
	}
	if rep.Apps == nil {
		rep.Apps = []model.BaselineOutcome{}
	}
	if g.chg.images == nil {
		return rep, nil
	}
	live, err := g.chg.images.BaselineApps(ctx)
	if err != nil {
		return rep, nil // the report stands without the check
	}
	last, err := g.store.LastReleases()
	if err != nil {
		return rep, nil
	}
	found := g.outsideFindings(live, last)
	g.recordOutside(ctx, found, last)
	for i, o := range rep.Apps {
		rep.Apps[i].Outside = found[o.App]
		delete(found, o.App)
	}
	// A pinned application the first start never saw (released since)
	// is reported too.
	for _, app := range slices.Sorted(maps.Keys(found)) {
		if found[app] != "" {
			rep.Apps = append(rep.Apps, model.BaselineOutcome{App: app, Outside: found[app]})
		}
	}
	return rep, nil
}

// outsideFindings checks every application the queue released to (its
// last release records, last) against what ArgoCD says now (live): its
// targetRevision and its image overrides. The answer is, per ArgoCD
// application, ChangedOutsideWords with what runs, or "" when it is what
// the queue put live. An application syncing, or whose release's sync
// hasn't started, is left out.
func (g *Gateway) outsideFindings(live []BaselineApp, last []model.ReleaseRecord) map[string]string {
	byApp := map[string][]model.ReleaseRecord{}
	for _, r := range last {
		byApp[r.ArgoApp] = append(byApp[r.ArgoApp], r)
	}
	// LastReleases is one record per application; every component's
	// record of that change counts.
	for app, rs := range byApp {
		if all, err := g.store.Releases(rs[0].AppID, rs[0].Change); err == nil {
			for _, r := range all {
				if r.ArgoApp == app && r.Component != rs[0].Component {
					byApp[app] = append(byApp[app], r)
				}
			}
		}
	}
	out := map[string]string{}
	for _, b := range live {
		rs, ok := byApp[b.App]
		if !ok || b.Operating || b.Skip != "" {
			continue
		}
		// After the operator's emergency rollback (argocd.app_rollback,
		// recorded as a live rollback change) the spec still points
		// where it did: what runs is what its last deploy ran.
		target, images := b.Target, b.Images
		if g.emergencyRollback(rs[0].Change) {
			target, images = b.Running, b.Deployed
		}
		words := ""
		for _, r := range rs {
			if r.SyncPending {
				words, ok = "", false
				break
			}
			if words == "" && target != "" && fullCommitRe.MatchString(r.Commit) && target != r.Commit {
				words = ChangedOutsideWords + ": it points at " + shortRef(target) + ", not change #" + fmt.Sprint(r.Change) + "'s commit " + shortCommit(r.Commit)
			}
			if words == "" {
				words = outsideWords(r, images)
			}
		}
		if ok {
			out[b.App] = words
		}
	}
	return out
}

// shortRef is a revision as the report shows it: a commit cut short, a
// branch as it is.
func shortRef(rev string) string {
	if fullCommitRe.MatchString(rev) {
		return shortCommit(rev)
	}
	return rev
}

// emergencyRollback reports whether change n is the operator's emergency
// rollback, recorded by recordEmergencyRollback.
func (g *Gateway) emergencyRollback(n int64) bool {
	ch, err := g.store.Change(n)
	return err == nil && ch.Kind == model.ChangeKindRollback && ch.ClientID == model.ChangeOperatorClient && ch.RequestedBy.Operator
}

// outsideTick runs the "changed outside the queue" check every
// model.ChangeOutsideEvery (a tick that comes sooner, a kick, does not
// read ArgoCD again).
func (g *Gateway) outsideTick(ctx context.Context) {
	if g.chg.images == nil {
		return
	}
	now := g.now()
	g.chg.outsideMu.Lock()
	due := !now.Before(g.chg.outsideNext)
	if due {
		g.chg.outsideNext = now.Add(model.ChangeOutsideEvery)
	}
	g.chg.outsideMu.Unlock()
	if !due {
		return
	}
	last, err := g.store.LastReleases()
	if err != nil || len(last) == 0 {
		return
	}
	live, err := g.chg.images.BaselineApps(ctx)
	if err != nil {
		return
	}
	g.recordOutside(ctx, g.outsideFindings(live, last), last)
}

// recordOutside logs each new finding of the outside check (found, per
// ArgoCD application) as a warning and records it as an event on the
// application's latest change, once.
func (g *Gateway) recordOutside(ctx context.Context, found map[string]string, last []model.ReleaseRecord) {
	g.chg.outsideMu.Lock()
	defer g.chg.outsideMu.Unlock()
	appOf := map[string]string{}
	for _, r := range last {
		appOf[r.ArgoApp] = r.AppID
	}
	for app, words := range found {
		if g.chg.outside[app] == words {
			continue
		}
		g.chg.outside[app] = words
		if words == "" {
			continue
		}
		g.changeLog().WarnContext(ctx, "changes: what runs was changed outside the queue", "argocd_app", app, "found", words)
		g.chg.mu.Lock()
		_ = g.store.Changes(func(tx *store.ChangeTx) error {
			list, err := tx.List(store.ChangeFilter{AppID: appOf[app]})
			if err != nil || len(list) == 0 {
				return err
			}
			latest := list[0]
			for _, c := range list {
				if c.Number > latest.Number {
					latest = c
				}
			}
			return tx.Event(model.ChangeEvent{Change: latest.Number, At: g.now(), What: model.ChangeEventChangedOutside, Detail: "ArgoCD application " + app + ": " + words + "."})
		})
		g.chg.mu.Unlock()
	}
}

// outsideWords is ChangedOutsideWords, with what runs, when the
// application's image override isn't what release r set; "" when it is.
func outsideWords(r model.ReleaseRecord, images []string) string {
	if r.Image == "" {
		return ""
	}
	set := ""
	for _, im := range images {
		if n, ref, ok := strings.Cut(im, "="); ok && n == r.Image {
			set = ref
		}
	}
	want := ""
	if r.Digest != "" {
		want = r.Image + "@" + r.Digest
	}
	if set == want {
		return ""
	}
	if set == "" {
		return ChangedOutsideWords + ": it runs its manifests' own image, not change #" + fmt.Sprint(r.Change) + "'s"
	}
	return ChangedOutsideWords + ": it runs " + set + ", not what change #" + fmt.Sprint(r.Change) + " released"
}
