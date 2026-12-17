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
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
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
	// Skip is why the queue can't pin it, in plain words (a Helm source,
	// several sources); "" when it can.
	Skip string
	// Target is its spec's targetRevision; Running the commit it last
	// deployed (its newest history entry, else its last sync's result),
	// "" when it never deployed; Synced whether it runs what Target says.
	Target, Running string
	Synced          bool
	// Head is the commit Target's branch points at, "" when Target is a
	// commit or the branch could not be read.
	Head string
	// Images are its spec's kustomize images now, name=name@sha256:digest;
	// Deployed are the ones its last deploy ran.
	Images, Deployed []string
	// Operating says a sync is under way (operationState.phase Running):
	// what runs is moving, so it is not pinned until the sync ends.
	Operating bool
}

// ErrPinMoved is PinRevision's answer when the application no longer runs
// the commit it was asked to pin (it deployed again meanwhile): the pin is
// tried again on the next round.
var ErrPinMoved = errors.New("it deployed another commit meanwhile; the pin is tried again shortly")

// ErrSyncPending is wrapped by ReleaseImage's answer when the image is set
// but ArgoCD did not start the sync: the release counts, and the sync is
// started again (SyncApp).
var ErrSyncPending = errors.New("the sync will follow")

// errReleaseBusy is a release that can't be made yet: another request for
// the app waits or runs. The change stays going live and is released again
// on the next tick.
var errReleaseBusy = errors.New("another request for this app is still waiting or running")

// ImageReleaser puts built images live in ArgoCD, and pins what runs on
// the first start: the build queue (builds.Service).
type ImageReleaser interface {
	ReleaseImage(ctx context.Context, ri model.ReleaseImage) error
	BaselineApps(ctx context.Context) ([]BaselineApp, error)
	// PinRevision pins app to commit only while it still runs commit;
	// otherwise ErrPinMoved.
	PinRevision(ctx context.Context, app, repo, commit string, change int64) error
	// RestoreRevision puts app back on commit with image's override
	// removed: what ran before the queue set any image.
	RestoreRevision(ctx context.Context, app, repo, commit, image string, change int64) error
	// SyncApp starts a sync of app.
	SyncApp(ctx context.Context, app string) error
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
	if rel.Deploy != nil {
		return g.releaseConsoleDeploy(ctx, ch, rel.Deploy)
	}
	if rel.InstallRequest != "" {
		_, busy, err := g.handOnHeld(ctx, rel.InstallRequest, ch.Number)
		if err != nil {
			return fmt.Errorf("the install request could not be handed on: %w", err)
		}
		if busy {
			// The change stays going live, its request held, and is
			// tried again each tick until ChangeLiveTimeout.
			return errReleaseBusy
		}
	}
	if rel.Secret != "" {
		if err := g.promotePendingCredential(ctx, ch.AppID, rel.Secret); err != nil {
			return fmt.Errorf("the secret setting could not be put live: %w", err)
		}
		if a, err := g.GetApp(ctx, ch.AppID); err == nil && appDeployed(a) {
			// An app not deployed takes it on its next deploy.
			_ = g.redeployForSecret(ctx, model.ChangeGatewayClient, a, settingName(rel.Secret))
		}
	}
	if rel.EnvVersion > 0 {
		ok, err := g.store.SetEnvReleased(ch.AppID, rel.EnvComponent, rel.EnvVersion)
		if err != nil {
			return fmt.Errorf("the settings could not be put live: %w", err)
		}
		if !ok {
			// A newer version went live meanwhile (or this one is gone):
			// putting it live now would go backwards.
			return errReleaseOvertaken{fmt.Sprintf("Version %d of the settings can no longer go live: a newer version went live first.", rel.EnvVersion)}
		}
		g.env.signal(&g.env.work)
	}
	if rel.TemplateRun {
		g.kickTemplates()
	}
	if rel.Replay != nil {
		return g.releaseReplay(ctx, ch, *rel.Replay)
	}
	if ch.Kind == model.ChangeKindInstall && !rel.TemplateRun && len(ch.Candidates) > 0 {
		// The first release of an app that never ran (the first start's).
		return g.releaseCandidates(ctx, ch)
	}
	return nil
}

// releaseCandidates puts a change's built components live and records
// them for a rollback. When one fails partway, the ones put live before it
// are recorded still, so a rollback knows what runs. An image set whose
// sync did not start counts as released: its sync is started again each
// round (retrySyncs).
func (g *Gateway) releaseCandidates(ctx context.Context, ch model.Change) error {
	if len(ch.Candidates) == 0 {
		return errors.New("it has no built images to put live")
	}
	var recs []model.ReleaseRecord
	var failed error
	for _, c := range ch.Candidates {
		app, err := g.candidateApp(ch.Repo, c)
		if err != nil {
			failed = err
			break
		}
		err = g.releaseImage(ctx, model.ReleaseImage{App: app, Repo: ch.Repo, Commit: ch.Commit, Image: c.Image, Digest: c.Digest, Change: ch.Number})
		pending := errors.Is(err, ErrSyncPending)
		if err != nil && !pending {
			failed = err
			break
		}
		recs = append(recs, model.ReleaseRecord{AppID: ch.AppID, Component: c.Component, Change: ch.Number, ArgoApp: app, Commit: ch.Commit,
			Image: c.Image, Digest: c.Digest, SyncPending: pending, At: g.now()})
	}
	if err := g.putReleases(ctx, ch, recs); err != nil {
		return err
	}
	return failed
}

// putReleases records what ch put live, with an event when a sync is
// still to follow.
func (g *Gateway) putReleases(ctx context.Context, ch model.Change, recs []model.ReleaseRecord) error {
	if len(recs) == 0 {
		return nil
	}
	if err := g.store.PutReleases(recs); err != nil {
		return err
	}
	for _, r := range recs {
		if !r.SyncPending {
			continue
		}
		g.changeLog().WarnContext(ctx, "changes: the release is set, the sync will follow", "change", ch.Number, "argocd_app", r.ArgoApp)
		_ = g.store.Changes(func(tx *store.ChangeTx) error {
			return tx.Event(model.ChangeEvent{Change: ch.Number, At: g.now(), What: model.ChangeEventGoingLive,
				Detail: "The new version is set for " + cmp.Or(r.Component, "the app") + "; ArgoCD's sync will follow."})
		})
	}
	return nil
}

// retrySyncs starts again the syncs that did not start when their release
// was set.
func (g *Gateway) retrySyncs(ctx context.Context) {
	if g.chg.images == nil {
		return
	}
	recs, err := g.store.SyncPendingReleases()
	if err != nil {
		return
	}
	for _, r := range recs {
		if r.ArgoApp == "" {
			continue
		}
		if err := g.chg.images.SyncApp(ctx, r.ArgoApp); err != nil {
			g.changeLog().WarnContext(ctx, "changes: a release's sync could not be started yet", "change", r.Change, "argocd_app", r.ArgoApp, "err", err.Error())
			continue
		}
		_ = g.store.SetSyncStarted(r.AppID, r.Component, r.Change)
	}
}

// releaseImage hands one image to the image releaser.
func (g *Gateway) releaseImage(ctx context.Context, ri model.ReleaseImage) error {
	if g.chg.images == nil {
		return errNoBuildQueue
	}
	if err := g.chg.images.ReleaseImage(ctx, ri); err != nil {
		return fmt.Errorf("%s: %w", ri.App, err)
	}
	return nil
}

// errNoBuildQueue is the plain refusal of a code change or a rollback on a
// server without the build queue (one deployed by IP, with no builds).
var errNoBuildQueue = errors.New("this server has no build queue, so code changes and rollbacks can't go live here; the operator can roll an app back with argocd.app_rollback")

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

// releaseRollback puts back what change RollbackOf put live: each
// component's commit and image (or, for what ran before the queue set any
// image, the commit with the override removed).
func (g *Gateway) releaseRollback(ctx context.Context, ch model.Change) error {
	if g.chg.images == nil {
		return errNoBuildQueue
	}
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
	repo := cmp.Or(ch.Repo, target.Repo)
	var out []model.ReleaseRecord
	var failed error
	for _, rec := range recs {
		app := rec.ArgoApp
		if app == "" {
			if app, err = g.candidateApp(repo, model.ChangeCandidate{Component: rec.Component}); err != nil {
				failed = err
				break
			}
		}
		if rec.Digest == "" {
			image := rec.Image
			if image == "" {
				if org, name, ok := strings.Cut(repo, "/"); ok {
					image, _ = templates.PipelineImage(org, name, rec.Component)
				}
			}
			err = g.chg.images.RestoreRevision(ctx, app, repo, rec.Commit, image, ch.Number)
			if err != nil && !errors.Is(err, ErrSyncPending) {
				err = fmt.Errorf("%s: %w", app, err)
			}
		} else {
			err = g.releaseImage(ctx, model.ReleaseImage{App: app, Repo: repo, Commit: rec.Commit, Image: rec.Image, Digest: rec.Digest, Change: ch.Number})
		}
		pending := errors.Is(err, ErrSyncPending)
		if err != nil && !pending {
			failed = err
			break
		}
		rec.Change, rec.ArgoApp, rec.SyncPending, rec.At = ch.Number, app, pending, g.now()
		out = append(out, rec)
	}
	if err := g.putReleases(ctx, ch, out); err != nil {
		return err
	}
	return failed
}

// --- who asks ---

// changeCaller is who asks, through ctx, for a change of the app named
// appName, and the client they ask through: the calling key's or token's
// actor, or the operator for the operator key, the console and the
// gateway itself.
func (g *Gateway) changeCaller(ctx context.Context, appName string, pol model.ChangePolicy) (model.ChangeActor, string) {
	if c, ok := ctx.Value(callerKey{}).(changeCallerOf); ok {
		return c.actor, c.client
	}
	k, ok := keyFrom(ctx)
	switch {
	case !ok:
		// No caller at all: Hatchyard on its own, never the operator.
		return model.SystemActor(), model.ChangeGatewayClient
	case k.IsOperator():
		return model.OperatorActor(), model.ChangeOperatorClient
	}
	return keyActor(k, appName, pol), changeClient(k)
}

// callerKey carries an explicit caller in a context.
type callerKey struct{}

type changeCallerOf struct {
	actor  model.ChangeActor
	client string
}

// withCaller makes actor (with client) the caller of whatever ctx asks
// for: in-process calls (a template run, the first start) and the
// console's acting person.
func withCaller(ctx context.Context, actor model.ChangeActor, client string) context.Context {
	return context.WithValue(ctx, callerKey{}, changeCallerOf{actor: actor, client: client})
}

// asOperator is ctx acting explicitly as the box's operator.
func asOperator(ctx context.Context) context.Context {
	return withCaller(ctx, model.OperatorActor(), model.ChangeOperatorClient)
}

// asSystem is ctx acting as Hatchyard on its own.
func asSystem(ctx context.Context) context.Context {
	return withCaller(ctx, model.SystemActor(), model.ChangeGatewayClient)
}

// callerHeld reports whether what ctx's caller asks for waits for a
// change: anyone but the explicit operator.
func (g *Gateway) callerHeld(ctx context.Context) bool {
	pol, err := g.ChangePolicy()
	if err != nil {
		return true
	}
	a, _ := g.changeCaller(ctx, "", pol)
	return !a.Operator
}

// handOnHeld hands held request id on once its change is live: accepted
// (pending, or busy behind another request for its app), and a template
// removal then removes the install's ArgoCD applications (clearRemoval).
// Nothing is removed before the request is accepted.
func (g *Gateway) handOnHeld(ctx context.Context, id string, change int64) (ok, busy bool, err error) {
	ok, busy, err = g.store.ReleaseHeldRequest(id, change, g.now())
	if err != nil || !ok {
		return ok, busy, err
	}
	if r, err := g.store.InstallRequest(id); err == nil {
		g.clearRemoval(ctx, r)
	}
	g.wakeWaiters()
	return true, false, nil
}

// clearRemovals moves on each accepted template removal still waiting for
// its install's ArgoCD applications to go.
func (g *Gateway) clearRemovals(ctx context.Context) {
	list, err := g.store.ArgoClearing()
	if err != nil {
		g.changeLog().WarnContext(ctx, "changes: the removals waiting for ArgoCD could not be read", "err", err.Error())
		return
	}
	start := time.Now()
	for _, r := range list {
		if time.Since(start) > model.InstallArgoClearBudget {
			return // the rest next tick
		}
		g.clearRemoval(ctx, r)
	}
}

// clearRemoval removes accepted template removal r's ArgoCD applications
// and, once none is left, hands it on to the agents, which then delete
// the install's project and namespace (and, keeping the data, stop what
// ran and keep its volumes). Not done within InstallArgoClearLimit, the
// request fails and nothing of it is carried out.
func (g *Gateway) clearRemoval(ctx context.Context, r InstallRequest) {
	if r.Kind != "template" || r.Action != "remove" || r.State != "pending" {
		return
	}
	left, err := g.removeInstallArgoApps(ctx, r.ID, r.App, r.Purge)
	if err == nil && left > 0 {
		// A delete without cascade, or one ArgoCD finished at once, is
		// gone on a second look.
		left, err = g.removeInstallArgoApps(ctx, r.ID, r.App, r.Purge)
	}
	if err == nil && left == 0 {
		if ok, _ := g.store.ArgoCleared(r.ID, g.now()); ok {
			g.chg.forgetCleared(r.ID)
			g.wakeWaiters()
		}
		return
	}
	if g.now().Sub(r.UpdatedAt) < model.InstallArgoClearLimit {
		return // the next tick looks again
	}
	if ok, _ := g.store.FailClearing(r.ID, clearFailWords(r.Purge, err, g.chg.cleared(r.ID)), g.now()); ok {
		g.chg.forgetCleared(r.ID)
	}
}

// clearFailWords says why a removal stopped waiting for its ArgoCD
// applications, and what of it ArgoCD may still do or has done.
func clearFailWords(purge bool, err error, forgot []string) string {
	what := "ArgoCD was still removing the install's applications after 30 minutes"
	if err != nil {
		what = "ArgoCD could not remove the install's applications within 30 minutes (" + strings.TrimSuffix(sentenceOf(err), ".") + ")"
	}
	what += ", so the removal stopped: the install's namespace, project and record were kept."
	if purge {
		return what + " ArgoCD may still finish deleting what the install ran. Ask for the removal again once ArgoCD answers."
	}
	if len(forgot) == 0 {
		return what + " No application was forgotten in ArgoCD yet. Ask for the removal again once ArgoCD answers."
	}
	return what + " Already forgotten in ArgoCD (what they ran keeps running, with its data): " + strings.Join(forgot, ", ") + ". Ask for the removal again once ArgoCD answers."
}

// removeInstallArgoApps removes template install app's ArgoCD
// applications, the ones in its own project deploying to its own
// namespace, and answers how many of them are still there. With purge,
// what they deployed goes with them (cascade); keeping the data, they are
// only forgotten, and the box stops what they ran and keeps the volumes.
// One ArgoCD is already deleting is not asked again. A server without
// ArgoCD has none.
//
// request names the removal, so the applications it forgot are said if it
// fails (changeState.cleared).
func (g *Gateway) removeInstallArgoApps(ctx context.Context, request, appID string, purge bool) (int, error) {
	if _, ok := g.Tool("argocd.app_list"); !ok {
		return 0, nil
	}
	a, err := g.GetApp(ctx, appID)
	if isNotFound(err) {
		return 0, nil // gone already: nothing of it runs
	}
	if err != nil {
		return 0, fmt.Errorf("the install's record could not be read: %w", err) // tried again next tick
	}
	if a.Namespace == "" {
		return 0, nil
	}
	out, err := g.runTool(ctx, model.ChangeGatewayClient, "argocd.app_list", map[string]any{})
	if err != nil {
		return 0, fmt.Errorf("ArgoCD could not be read to remove %s's applications: %s", a.Name, sentenceOf(err))
	}
	left := 0
	items, _ := out["items"].([]any)
	for _, it := range items {
		m, _ := it.(map[string]any)
		meta, _ := m["metadata"].(map[string]any)
		name, _ := meta["name"].(string)
		if name == "" {
			continue
		}
		// The list leaves out the project: the application itself is
		// read to tell whose it is.
		cur, err := g.runTool(ctx, model.ChangeGatewayClient, "argocd.app_get", map[string]any{"name": name})
		if isNotThere(err) {
			continue
		}
		if err != nil {
			return 0, fmt.Errorf("ArgoCD could not be read to remove %s's applications: %s", a.Name, sentenceOf(err))
		}
		spec, _ := cur["spec"].(map[string]any)
		dest, _ := spec["destination"].(map[string]any)
		project, _ := spec["project"].(string)
		ns, _ := dest["namespace"].(string)
		if project != a.Namespace || ns != a.Namespace {
			continue
		}
		left++
		if cm, _ := cur["metadata"].(map[string]any); cm["deletionTimestamp"] != nil {
			continue // ArgoCD is deleting it
		}
		_, err = g.runTool(ctx, model.ChangeGatewayClient, "argocd.app_delete", map[string]any{"name": name, "cascade": purge})
		if err != nil && !isNotThere(err) {
			return 0, fmt.Errorf("ArgoCD did not remove the application %s: %s", name, sentenceOf(err))
		}
		if !purge {
			g.chg.noteCleared(request, name)
		}
	}
	return left, nil
}

// errReleaseOvertaken is a release that can no longer move what runs
// forward: the change ends superseded, with why, rather than live.
type errReleaseOvertaken struct{ why string }

func (e errReleaseOvertaken) Error() string { return e.why }

// pusherAccount is the member account whose Gitea account pushed p, by
// the account's external login: the console sign-in source's (the
// hatchyard source, learnt as giteaAccountOf does) subject, the member's
// account id, read with the gateway's Gitea admin token. Never by name
// or by the push's email (Gitea lets a person add any email to their
// account without confirming it). "" when it can't be told: personal
// sign-in off, a local or another source's account, Gitea unreachable.
// It calls Gitea: never with g.chg.mu held.
func (g *Gateway) pusherAccount(ctx context.Context, p CodePush) string {
	login := strings.TrimSpace(p.PusherLogin)
	if !giteaLoginRe.MatchString(login) || !g.giteaSigninOn() {
		return ""
	}
	src, err := g.store.BundleSource("gitea")
	if err != nil || src == 0 {
		return ""
	}
	base, auth, err := g.blockAccess(ctx, "gitea")
	if err != nil {
		// Said once until it works again: every push's change needs
		// approval meanwhile.
		if !g.chg.pusherNoAccess.Swap(true) {
			g.changeLog().WarnContext(ctx, "changes: Gitea's admin token is missing or Gitea cannot be reached, so no push can be credited to a member and every push's change needs approval", "err", err.Error())
		}
		return ""
	}
	g.chg.pusherNoAccess.Store(false)
	var u giteaUser
	if err := g.appCallAuth(ctx, http.MethodGet, base+"/api/v1/users/"+url.PathEscape(login), auth, nil, &u); err != nil {
		var se *appStatusError
		if errors.As(err, &se) && se.status == http.StatusNotFound {
			g.chg.pusherUnreachable.Store(false)
			return "" // no such account: no one's
		}
		// Said once per outage: every push's change needs approval meanwhile.
		if !g.chg.pusherUnreachable.Swap(true) {
			g.changeLog().WarnContext(ctx, "changes: Gitea could not be asked who pushed, so pushes are credited to no one and their changes need approval until it answers", "err", err.Error())
		}
		return ""
	}
	g.chg.pusherUnreachable.Store(false)
	if !strings.EqualFold(u.Login, login) || u.SourceID != src || u.ProhibitLogin || !memberSubRe.MatchString(u.LoginName) {
		return ""
	}
	return u.LoginName
}

// pusherActor is the team member whose account is account (pusherAccount),
// or the unknown pusher, whose change needs approval.
func pusherActor(p CodePush, pol model.ChangePolicy, account string) model.ChangeActor {
	unknown := model.ChangeActor{Email: clipEmail(p.PusherEmail), Role: model.ChangeRequesterUnknown}
	if account == "" {
		return unknown
	}
	i := slices.IndexFunc(pol.Members, func(m model.ChangeMember) bool { return m.Account == account })
	if i < 0 {
		return unknown
	}
	m := pol.Members[i]
	return model.ChangeActor{Member: m.Account, Email: m.Email, Role: m.Role}
}

// giteaSigninOn reports whether Gitea's personal sign-in is on: only then
// are its accounts the team's members' own.
func (g *Gateway) giteaSigninOn() bool {
	row, err := g.store.AppSignin(bundleSigninID("gitea"))
	return err == nil && row.State == SigninOn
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
	pusher := ""
	if p.Push {
		pusher = g.pusherAccount(ctx, p)
	}
	g.chg.mu.Lock()
	pol, err := g.ChangePolicy()
	if err != nil {
		g.chg.mu.Unlock()
		return model.Change{}, err
	}
	actor, client := g.changeCaller(ctx, appName, pol)
	if p.Push {
		actor, client = pusherActor(p, pol, pusher), model.ChangePushClient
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
	if o.ClientID != model.ChangePushClient || client == model.ChangePushClient || actor.System ||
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
	case a.System:
		return "Hatchyard itself"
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
	// A build that ended long ago (a change opened again for its commit)
	// may have lost its image to the image cleanup: never offer an image
	// that is gone.
	for _, c := range cands {
		if g.imageGone(ctx, c.Image, c.Digest) {
			return g.FailBuild(ctx, repo, commit, fmt.Sprintf("build #%d's image was removed from the registry by the image cleanup since it was built; build the commit again (builds.start) or push it again", c.BuildID))
		}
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
			_, _, _ = g.handOnHeld(ctx, r.ID, ch.Number)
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
	now := g.now()
	for _, ch := range list {
		if ch.Repo == "" || ch.Commit == "" {
			continue
		}
		if g.chg.joinDue(ch.Number, now) {
			// A pipeline reported some components and the rest never
			// came: go on with what it built.
			_ = g.changesOfCommit(ch.Repo, ch.Commit, func(tx *store.ChangeTx, c model.Change, pol model.ChangePolicy, now time.Time) error {
				if c.Number != ch.Number {
					return nil
				}
				g.chg.forgetJoin(c.Number)
				return readyBuilt(tx, c, pol, now)
			})
			continue
		}
		_ = g.BuildEnded(ctx, ch.Repo, ch.Commit)
	}
}

// expectedComponents are the components repo's pipeline builds, as far
// as the gateway knows them: those its builds and its releases named.
func (g *Gateway) expectedComponents(ctx context.Context, repo string) []string {
	seen := map[string]bool{}
	if builds, err := g.store.ListBuilds(repo, 50); err == nil {
		for _, b := range builds {
			seen[b.Component] = true
		}
	}
	if a, ok := g.appForRepo(ctx, repo); ok {
		if recs, err := g.store.LastReleases(); err == nil {
			for _, r := range recs {
				if r.AppID == a.ID {
					seen[r.Component] = true
				}
			}
		}
	}
	out := []string{}
	for c := range seen {
		out = append(out, c)
	}
	slices.Sort(out)
	return out
}

// changeWaitPoll is how often a tool waiting for its change reads it.
const changeWaitPoll = 250 * time.Millisecond

// CandidatesPath is where a pipeline that builds outside the gateway (the
// jenkins building block) reports what it built, with the changes:report
// grant only: POST {repo, commit, candidates: [{component, image, digest,
// scan}]}. The commit's change gets them as a build of the queue's would.
const CandidatesPath = "/api/changes/candidates"

// ReasonReplaced is the "reason" of a 409 to a pipeline's report when the
// commit's change was replaced by a newer one: a normal end of that build,
// not a failure.
const ReasonReplaced = "replaced"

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
	status, err := http.StatusBadRequest, errors.New("repo must be org/name and commit the full 40-character commit")
	if repoPathRe.MatchString(in.Repo) && fullCommitRe.MatchString(in.Commit) {
		status, err = g.reportCandidates(r.Context(), in.Repo, in.Commit, in.Candidates)
	}
	if err != nil {
		row.Status, row.Error = StatusHandlerError, err.Error()
		_ = g.Record(r.Context(), row)
		if reason := RefusalReason(err); reason != "" {
			writeJSON(w, status, map[string]string{"error": sentenceOf(err), "reason": reason})
			return
		}
		writeError(w, status, sentenceOf(err))
		return
	}
	row.Status = StatusOK
	_ = g.Record(r.Context(), row)
	writeJSON(w, http.StatusAccepted, map[string]any{"ok": true})
}

// reportCandidates checks a pipeline's report and hands it to the change
// building repo at commit: each image must be the pipeline's image of its
// component; a commit with no change building gets a plain 409, never a
// silent accept.
func (g *Gateway) reportCandidates(ctx context.Context, repo, commit string, cands []model.ChangeCandidate) (int, error) {
	org, name, _ := strings.Cut(repo, "/")
	for i := range cands {
		cands[i].BuildID = 0 // a build of the queue's only, never a report's
		want, err := templates.PipelineImage(org, name, cands[i].Component)
		if err != nil {
			return http.StatusBadRequest, err
		}
		if strings.TrimSuffix(cands[i].Image, ":"+commit) != want {
			return http.StatusBadRequest, fmt.Errorf("the image of %s must be %s, the pipeline's image for it", cmp.Or(cands[i].Component, "the repository"), want)
		}
	}
	all, err := g.store.ListChanges(store.ChangeFilter{Repo: repo, Commit: commit})
	if err != nil {
		return http.StatusInternalServerError, asServerError("the changes could not be read", err)
	}
	building := false
	var past model.Change
	for _, ch := range all {
		if ch.Kind != model.ChangeKindCode && ch.Kind != model.ChangeKindInstall {
			continue
		}
		if ch.State == model.ChangeBuilding {
			building = true
		} else if ch.Number > past.Number {
			past = ch
		}
	}
	switch {
	case !building && past.State == model.ChangeSuperseded:
		return http.StatusConflict, refuseFor(ReasonReplaced, http.StatusConflict, "change #%d of this commit is past building (%s), so it takes no more images; push again to make a new change", past.Number, past.State.Words())
	case !building && past.Number > 0:
		return http.StatusConflict, fmt.Errorf("change #%d of this commit is past building (%s), so it takes no more images; push again to make a new change", past.Number, past.State.Words())
	case !building:
		return http.StatusConflict, errors.New("no change waits for this commit yet: the push's change opens when Gitea reports the push. Send the report again shortly")
	}
	if err := g.offerCandidates(ctx, repo, commit, cands, g.expectedComponents(ctx, repo)); err != nil {
		return http.StatusBadRequest, err
	}
	g.goLiveNow(context.WithoutCancel(ctx), 0)
	return 0, nil
}

// repoPathRe is a Gitea repository as org/name.
var repoPathRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*/[A-Za-z0-9][A-Za-z0-9_.-]*$`)
