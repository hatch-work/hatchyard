package gateway

// The change queue enforced (design §2): only a release moves what runs.
//
//   - A code change goes live by pinning each built component's ArgoCD
//     application to the commit and its image by digest (ImageReleaser, the
//     build queue); a rollback puts back what an earlier change put live,
//     as the releases table recorded it.
//   - An install request a change holds (state held) goes to the installer
//     on the box when the change goes live.
//   - A saved version of a component's settings is written to its Secret
//     when its change goes live (released_version).
//   - A template run waits for its change, then makes the application.
//
// Changes are opened by what asks for them: a push (its pusher, by email,
// from the team's members), builds.start and the tools that publish,
// install, set or remove (the calling key). The operator key, the console
// and the gateway itself act as the operator: their changes need no
// approval, but still wait for a window like any other.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
	"github.com/hatch-work/hatchyard/internal/obs"
	"github.com/hatch-work/hatchyard/internal/templates"
)

// CodePush is a commit to put live: pushed to Gitea (with its pusher, as
// Gitea names them) or built by hand.
type CodePush struct {
	Repo, Commit, Ref        string
	PusherEmail, PusherLogin string
	// Push is a push to Gitea (or the first start's own pin): whoever
	// pushed asks for it, never the caller, so a pusher that is not a
	// known member needs approval.
	Push bool
}

// BaselineApp is a customer's ArgoCD application as the first start reads
// it (changes_baseline.go).
type BaselineApp struct {
	// App is the ArgoCD application; Repo the repository it is marked
	// with (hatchyard.dev/source-repo).
	App, Repo string
	// Target is its spec's targetRevision; Running the commit it last
	// synced (status.sync.revision), "" when it never did; Synced whether
	// it runs what Target says now.
	Target, Running string
	Synced          bool
	// Head is the commit Target's branch points at, "" when Target is a
	// commit or the branch could not be read.
	Head string
	// Images are its kustomize images, name=name@sha256:digest.
	Images []string
}

// ImageReleaser puts built images live in ArgoCD, and pins what runs on
// the first start: the build queue (builds.Service).
type ImageReleaser interface {
	ReleaseImage(ctx context.Context, ri model.ReleaseImage) error
	BaselineApps(ctx context.Context) ([]BaselineApp, error)
	PinRevision(ctx context.Context, app, repo, commit string, change int64) error
}

// SetImageReleaser sets what puts images live. Call it before serving.
func (g *Gateway) SetImageReleaser(r ImageReleaser) { g.chg.images = r }

// gatewayReleaser is the queue's Releaser: what each kind's going live
// does. Every step is safe to repeat.
type gatewayReleaser struct{ g *Gateway }

func (r gatewayReleaser) Release(ctx context.Context, ch model.Change) error {
	g := r.g
	// The scheduler's list has no candidates: read the change whole.
	full, err := g.store.Change(ch.Number)
	if err != nil {
		return fmt.Errorf("the change could not be read: %w", err)
	}
	ch = full
	ctx = withReleaseCap(ctx)
	switch ch.Kind {
	case model.ChangeKindBaseline:
		return nil
	case model.ChangeKindCode:
		return g.releaseCandidates(ctx, ch)
	case model.ChangeKindRollback:
		return g.releaseRollback(ctx, ch)
	}
	rel := model.ReleaseOf(ch)
	if rel.InstallRequest != "" {
		ok, err := g.store.ReleaseHeldRequest(rel.InstallRequest, ch.Number, g.now())
		if err != nil {
			return fmt.Errorf("the install request could not be handed on: %w", err)
		}
		if ok {
			g.wakeWaiters()
		}
	}
	if rel.EnvVersion > 0 {
		if _, err := g.store.SetEnvReleased(ch.AppID, rel.EnvComponent, rel.EnvVersion); err != nil {
			return fmt.Errorf("the settings could not be put live: %w", err)
		}
		g.env.signal(&g.env.work)
	}
	if rel.TemplateRun {
		g.kickTemplates()
	}
	if ch.Kind == model.ChangeKindInstall && !rel.TemplateRun && len(ch.Candidates) > 0 {
		// The first release of an app that never ran (the first start's).
		return g.releaseCandidates(ctx, ch)
	}
	return nil
}

// releaseCandidates puts a change's built components live and records
// them for a rollback.
func (g *Gateway) releaseCandidates(ctx context.Context, ch model.Change) error {
	if len(ch.Candidates) == 0 {
		return errors.New("it has no built images to put live")
	}
	var recs []model.ReleaseRecord
	for _, c := range ch.Candidates {
		app, err := g.candidateApp(ch.Repo, c)
		if err != nil {
			return err
		}
		if err := g.releaseImage(ctx, model.ReleaseImage{App: app, Repo: ch.Repo, Commit: ch.Commit, Image: c.Image, Digest: c.Digest, Change: ch.Number}); err != nil {
			return err
		}
		recs = append(recs, model.ReleaseRecord{AppID: ch.AppID, Component: c.Component, Change: ch.Number, Commit: ch.Commit, Image: c.Image, Digest: c.Digest, At: g.now()})
	}
	return g.store.PutReleases(recs)
}

// releaseImage hands one image to the image releaser.
func (g *Gateway) releaseImage(ctx context.Context, ri model.ReleaseImage) error {
	if g.chg.images == nil {
		return errors.New("this server has no build queue to put images live")
	}
	if err := g.chg.images.ReleaseImage(ctx, ri); err != nil {
		return fmt.Errorf("%s: %w", ri.App, err)
	}
	return nil
}

// candidateApp is the ArgoCD application a candidate goes to: its build's,
// or the pipeline's name for its repository and component.
func (g *Gateway) candidateApp(repo string, c model.ChangeCandidate) (string, error) {
	if c.BuildID > 0 {
		if b, err := g.store.GetBuild(c.BuildID); err == nil && b.App != "" {
			return b.App, nil
		}
	}
	org, name, ok := strings.Cut(repo, "/")
	if !ok {
		return "", fmt.Errorf("the change names no repository for %s", c.Component)
	}
	return templates.PipelineApp(org, name, c.Component)
}

// releaseRollback puts back what change RollbackOf put live.
func (g *Gateway) releaseRollback(ctx context.Context, ch model.Change) error {
	target, err := g.store.Change(ch.RollbackOf)
	if err != nil {
		return fmt.Errorf("change #%d could not be read: %w", ch.RollbackOf, err)
	}
	recs, err := g.store.Releases(ch.AppID, target.Number)
	if err != nil {
		return err
	}
	if len(recs) == 0 {
		return fmt.Errorf("change #%d recorded nothing to put back", target.Number)
	}
	repo := ch.Repo
	if repo == "" {
		repo = target.Repo
	}
	var out []model.ReleaseRecord
	for _, rec := range recs {
		app, err := g.candidateApp(repo, model.ChangeCandidate{Component: rec.Component})
		if err != nil {
			return err
		}
		if rec.Digest == "" {
			// What ran when the queue started, recorded by its commit only.
			if g.chg.images == nil {
				return errors.New("this server has no build queue to put images live")
			}
			if err := g.chg.images.PinRevision(ctx, app, repo, rec.Commit, ch.Number); err != nil {
				return fmt.Errorf("%s: %w", app, err)
			}
		} else if err := g.releaseImage(ctx, model.ReleaseImage{App: app, Repo: repo, Commit: rec.Commit, Image: rec.Image, Digest: rec.Digest, Change: ch.Number}); err != nil {
			return err
		}
		rec.Change, rec.At = ch.Number, g.now()
		out = append(out, rec)
	}
	return g.store.PutReleases(out)
}

// --- who asks ---

// changeCaller is who asks, through ctx, for a change of the app named
// appName, and the client they ask through: the calling key's or token's
// actor, or the operator for the operator key, the console and the
// gateway itself.
func (g *Gateway) changeCaller(ctx context.Context, appName string, pol model.ChangePolicy) (model.ChangeActor, string) {
	k, ok := keyFrom(ctx)
	if !ok || k.IsOperator() {
		return model.ChangeActor{Operator: true}, model.ChangeOperatorClient
	}
	return keyActor(k, appName, pol), changeClient(k)
}

// callerHeld reports whether what ctx's caller asks for waits for a
// change: a key or a token, not the operator, the console or the gateway.
func callerHeld(ctx context.Context) bool {
	k, ok := keyFrom(ctx)
	return ok && !k.IsOperator()
}

// pusherActor is the team member who pushed, by email; an unknown pusher
// is no one, whose change an admin or an approver approves.
func pusherActor(p CodePush, pol model.ChangePolicy) model.ChangeActor {
	if e := strings.TrimSpace(p.PusherEmail); e != "" {
		for _, m := range pol.Members {
			if strings.EqualFold(m.Email, e) {
				return model.ChangeActor{Member: m.Account, Email: m.Email, Role: m.Role}
			}
		}
	}
	return model.ChangeActor{Email: clipEmail(p.PusherEmail), Role: model.ChangeRequesterUnknown}
}

// clipEmail is an email as a change keeps it: at most MaxChangeEmail.
func clipEmail(e string) string {
	e = strings.TrimSpace(e)
	if len(e) > model.MaxChangeEmail {
		return ""
	}
	return e
}

// --- opening changes for what tools do ---

// changeOpen is a change the gateway opens for a tool, a push or the first
// start.
type changeOpen struct {
	Kind              model.ChangeKind
	AppID, AppName    string
	Repo, Commit, Ref string
	Summary           string
	Release           model.ChangeRelease
	Actor             model.ChangeActor
	ClientID          string
	ApproverSet       string
	Candidates        []model.ChangeCandidate
}

// openChange opens o under the queue's lock.
func (g *Gateway) openChange(o changeOpen) (model.Change, error) {
	g.chg.mu.Lock()
	defer g.chg.mu.Unlock()
	pol, err := g.ChangePolicy()
	if err != nil {
		return model.Change{}, err
	}
	return g.openChangeLocked(o, pol)
}

func (g *Gateway) openChangeLocked(o changeOpen, pol model.ChangePolicy) (model.Change, error) {
	now := g.now()
	approvers := o.ApproverSet
	if approvers != model.ChangeApproversAdmins {
		approvers = model.ChangeApproversAny
	}
	ch := model.Change{Kind: o.Kind, AppID: o.AppID, AppName: o.AppName, Repo: o.Repo, Commit: o.Commit, Ref: o.Ref,
		Summary: o.Summary, Risk: model.ChangeRiskUnknown, ClientID: o.ClientID, RequestedBy: o.Actor,
		ApprovalNeeded: !freeRein(o.Actor, pol), ApproverSet: approvers, OpenedAt: now, Candidates: []model.ChangeCandidate{}}
	if (o.Release != model.ChangeRelease{}) {
		ch.Release = o.Release.Raw()
	}
	if err := g.insertChange(&ch, pol, now); err != nil {
		return model.Change{}, asServerError("the change could not be saved", err)
	}
	if len(o.Candidates) > 0 {
		if err := g.store.Changes(func(tx *store.ChangeTx) error { return tx.PutCandidates(ch.Number, o.Candidates) }); err != nil {
			return model.Change{}, asServerError("the change could not be saved", err)
		}
		ch.Candidates = o.Candidates
	}
	g.kickChanges()
	return ch, nil
}

// openToolChange opens the change of what a tool asks for on app a, as
// ctx's caller.
func (g *Gateway) openToolChange(ctx context.Context, kind model.ChangeKind, a App, summary string, rel model.ChangeRelease) (model.Change, error) {
	return g.openRepoChange(ctx, kind, a, "", summary, rel)
}

// openRepoChange is openToolChange for a change that also names the
// repository it puts live. A change approved at once (the caller acts as
// an admin) and due now goes live before this returns.
func (g *Gateway) openRepoChange(ctx context.Context, kind model.ChangeKind, a App, repo, summary string, rel model.ChangeRelease) (model.Change, error) {
	pol, err := g.ChangePolicy()
	if err != nil {
		return model.Change{}, err
	}
	actor, client := g.changeCaller(ctx, a.Name, pol)
	ch, err := g.openChange(changeOpen{Kind: kind, AppID: a.ID, AppName: a.Name, Repo: repo, Summary: summary, Release: rel, Actor: actor, ClientID: client})
	if err != nil || ch.State != model.ChangeScheduled {
		return ch, err
	}
	g.goLiveNow(context.WithoutCancel(ctx), ch.Number)
	if cur, err := g.store.Change(ch.Number); err == nil {
		ch = cur
	}
	return ch, nil
}

// goLiveNow moves the queue on at once rather than at its next tick:
// change n, when it is due, is released before this returns; any other
// change due now is released in the background, as a tick would.
func (g *Gateway) goLiveNow(ctx context.Context, n int64) {
	for _, ch := range g.advanceUnderLock(ctx) {
		if ch.Number == n {
			obs.Safely(ctx, "the release of a change", func() { g.release(ctx, ch) })
			continue
		}
		g.goBackground(func() {
			obs.Safely(ctx, "the release of a change", func() { g.release(ctx, ch) })
		})
	}
}

// appForRepo is the app built from repo (org/name), or ok false.
func (g *Gateway) appForRepo(ctx context.Context, repo string) (App, bool) {
	apps, err := g.store.ListApps()
	if err != nil {
		return App{}, false
	}
	for _, a := range apps {
		if a.Template == "" || gone(a) || a.State == "removed" {
			continue
		}
		if strings.EqualFold(g.changeAppRepo(a), repo) {
			return a, true
		}
	}
	return App{}, false
}

// OpenCodeChange opens the code change that puts p's commit live, as ctx's
// caller (a key, a token), else as the pusher. A change already open for
// the commit is joined: when a push opened it, a known caller takes it
// over. A repository whose app is being installed opens nothing: the
// install's change puts its first commit live.
func (g *Gateway) OpenCodeChange(ctx context.Context, p CodePush) (model.Change, error) {
	if !fullCommitRe.MatchString(p.Commit) || p.Repo == "" {
		return model.Change{}, refuse(http.StatusBadRequest, "a code change needs the repository and the full commit")
	}
	a, known := g.appForRepo(ctx, p.Repo)
	appID, appName := model.ChangeRepoAppPrefix+p.Repo, p.Repo
	if known {
		appID, appName = a.ID, a.Name
	}
	g.chg.mu.Lock()
	pol, err := g.ChangePolicy()
	if err != nil {
		g.chg.mu.Unlock()
		return model.Change{}, err
	}
	actor, client := g.changeCaller(ctx, appName, pol)
	if p.Push {
		actor, client = pusherActor(p, pol), model.ChangePushClient
	}
	open, err := g.store.ListChanges(store.ChangeFilter{AppID: appID, Open: true})
	if err != nil {
		g.chg.mu.Unlock()
		return model.Change{}, asServerError("the changes could not be read", err)
	}
	for _, o := range open {
		if o.Kind == model.ChangeKindInstall && strings.EqualFold(o.Repo, p.Repo) {
			g.chg.mu.Unlock()
			return o, nil
		}
		if o.Kind == model.ChangeKindCode && o.Commit == p.Commit {
			ch, err := g.takeOver(o, actor, client, pol)
			g.chg.mu.Unlock()
			return ch, err
		}
	}
	ch, err := g.openChangeLocked(changeOpen{Kind: model.ChangeKindCode, AppID: appID, AppName: appName, Repo: p.Repo, Commit: p.Commit, Ref: p.Ref,
		Summary: "Put commit " + shortCommit(p.Commit) + " of " + p.Repo + " live.", Actor: actor, ClientID: client}, pol)
	g.chg.mu.Unlock()
	if err != nil {
		return model.Change{}, err
	}
	// Its builds may have ended already (a build started before).
	_ = g.BuildEnded(ctx, p.Repo, p.Commit)
	if cur, err := g.store.Change(ch.Number); err == nil {
		ch = cur
	}
	return ch, nil
}

// takeOver gives a change a push opened to a known caller that asks for
// the same commit (sites.publish, builds.start), approved at once when the
// caller has free rein. Any other change is joined as it is.
func (g *Gateway) takeOver(o model.Change, actor model.ChangeActor, client string, pol model.ChangePolicy) (model.Change, error) {
	if o.ClientID != model.ChangePushClient || client == model.ChangePushClient ||
		(o.State != model.ChangeBuilding && o.State != model.ChangeWaitingApproval) {
		return o, nil
	}
	now := g.now()
	from := o.State
	o.RequestedBy, o.ClientID, o.ApprovalNeeded = actor, client, !freeRein(actor, pol)
	var auto *model.ChangeEvent
	if o.State == model.ChangeWaitingApproval && !o.ApprovalNeeded {
		auto = ready(&o, pol, now)
	}
	err := g.store.Changes(func(tx *store.ChangeTx) error {
		if err := tx.Update(o, from); err != nil {
			return err
		}
		if err := tx.Event(model.ChangeEvent{Change: o.Number, At: now, What: model.ChangeEventOpened, Actor: &actor, Detail: "Asked for by " + actorWords(actor) + "."}); err != nil {
			return err
		}
		if auto != nil {
			auto.Change = o.Number
			return tx.Event(*auto)
		}
		return nil
	})
	if err != nil {
		return model.Change{}, asServerError("the change could not be saved", err)
	}
	g.kickChanges()
	return o, nil
}

// actorWords names an actor in plain words.
func actorWords(a model.ChangeActor) string {
	switch {
	case a.Operator:
		return "the server's operator"
	case a.Key != "":
		return "the key " + a.Key
	case a.Email != "":
		return a.Email
	}
	return "a team member"
}

// BuildEnded gives the code changes of repo at commit what the commit's
// builds made, once the newest build of each component has ended: all
// built and scanned makes them ready for approval; one failed or cancelled
// fails them.
func (g *Gateway) BuildEnded(ctx context.Context, repo, commit string) error {
	builds, err := g.store.BuildsForCommit(repo, commit)
	if err != nil || len(builds) == 0 {
		return err
	}
	latest := map[string]model.Build{}
	var order []string
	for _, b := range builds {
		if _, ok := latest[b.Component]; !ok {
			order = append(order, b.Component)
		}
		latest[b.Component] = b
	}
	var cands []model.ChangeCandidate
	for _, comp := range order {
		b := latest[comp]
		switch b.State {
		case model.BuildQueued, model.BuildRunning:
			return nil
		case model.BuildFailed, model.BuildCancelled:
			why := strings.TrimSpace(b.Message)
			if why == "" {
				why = "build #" + fmt.Sprint(b.ID) + " didn't finish"
			}
			return g.FailBuild(ctx, repo, commit, why)
		}
		if b.Digest == "" {
			continue
		}
		cands = append(cands, model.ChangeCandidate{Component: b.Component, Image: strings.TrimSuffix(b.Image, ":"+b.Commit),
			Digest: b.Digest, BuildID: b.ID, Scan: model.ChangeScanPassed})
	}
	if len(cands) == 0 {
		return nil
	}
	if err := g.OfferCandidates(ctx, repo, commit, cands); err != nil {
		return err
	}
	// A change approved at once goes live now, not at the next tick.
	g.goLiveNow(context.WithoutCancel(ctx), 0)
	return nil
}

// --- held install requests ---

// sweepHeld hands on the held install requests whose change went live (a
// release cut short by a restart), and ends those whose change ended
// without going live.
func (g *Gateway) sweepHeld(ctx context.Context) {
	held, err := g.store.HeldRequests()
	if err != nil {
		g.changeLog().WarnContext(ctx, "changes: the held install requests could not be read", "err", err.Error())
		return
	}
	for _, r := range held {
		ch, err := g.store.Change(r.ChangeID)
		switch {
		case errors.Is(err, store.ErrNotFound):
			_, _ = g.store.EndHeldRequest(r.ID, fmt.Sprintf("Its change #%d is gone.", r.ChangeID), g.now())
		case err != nil:
			continue
		case ch.State == model.ChangeLive:
			if ok, _ := g.store.ReleaseHeldRequest(r.ID, ch.Number, g.now()); ok {
				g.wakeWaiters()
			}
		case !ch.State.Open():
			_, _ = g.store.EndHeldRequest(r.ID, fmt.Sprintf("Change #%d didn't go live: %s", ch.Number, ch.StateReason), g.now())
		}
	}
}

// checkBuilding offers the code changes still building the builds that
// ended meanwhile (a build that ended before its change was opened, or a
// report lost to a restart).
func (g *Gateway) checkBuilding(ctx context.Context) {
	list, err := g.store.ListChanges(store.ChangeFilter{States: []model.ChangeState{model.ChangeBuilding}})
	if err != nil {
		return
	}
	for _, ch := range list {
		if ch.Repo != "" && ch.Commit != "" {
			_ = g.BuildEnded(ctx, ch.Repo, ch.Commit)
		}
	}
}

// changeWaitPoll is how often a tool waiting for its change reads it.
const changeWaitPoll = 250 * time.Millisecond

// CandidatesPath is where a pipeline that builds outside the gateway (the
// jenkins building block) reports what it built, with the changes:report
// grant only: POST {repo, commit, candidates: [{component, image, digest,
// scan}]}. The commit's change gets them as a build of the queue's would.
const CandidatesPath = "/api/changes/candidates"

// apiPostCandidates is POST CandidatesPath.
func (g *Gateway) apiPostCandidates(w http.ResponseWriter, r *http.Request) {
	key, _ := keyFrom(r.Context())
	if !g.hasGrant(key, model.ChangesReportGrant) {
		_ = g.Record(r.Context(), Call{KeyName: key.Name, Tool: "changes.report", Status: StatusRefused, Error: "no changes:report grant"})
		writeError(w, http.StatusForbidden, "this key may not report builds")
		return
	}
	var in struct {
		Repo       string                  `json:"repo"`
		Commit     string                  `json:"commit"`
		Candidates []model.ChangeCandidate `json:"candidates"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	row := Call{KeyName: key.Name, Tool: "changes.report", ArgsSummary: fmt.Sprintf(`{"repo":%q,"commit":%q,"candidates":%d}`, in.Repo, in.Commit, len(in.Candidates))}
	err := errors.New("repo must be org/name and commit the full 40-character commit")
	if repoPathRe.MatchString(in.Repo) && fullCommitRe.MatchString(in.Commit) {
		for i := range in.Candidates {
			in.Candidates[i].BuildID = 0 // a build of the queue's only, never a report's
		}
		err = g.OfferCandidates(r.Context(), in.Repo, in.Commit, in.Candidates)
	}
	if err != nil {
		row.Status, row.Error = StatusHandlerError, err.Error()
		_ = g.Record(r.Context(), row)
		writeError(w, http.StatusBadRequest, sentenceOf(err))
		return
	}
	row.Status = StatusOK
	_ = g.Record(r.Context(), row)
	writeJSON(w, http.StatusAccepted, map[string]any{"ok": true})
}

// repoPathRe is a Gitea repository as org/name.
var repoPathRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*/[A-Za-z0-9][A-Za-z0-9_.-]*$`)
