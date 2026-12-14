package gateway

// The console's template runner deploys through the queue (I5): its deploy
// step asks for the change with the acting person, then polls it, instead
// of making the ArgoCD application itself.
//
//	POST /api/changes/deploy  {acting, install, commit, deploy: {app, repo_url, path, namespace, project, source_repo}}
//	  -> 201 {change, state, state_words, done[, goes_live_at]}
//	GET  /api/changes/{n}     poll until state is live (or ended)
//
// The change is an install of the repository's commit: it waits for the
// commit's build (the push's, or a pipeline's report), then for approval
// and a window as the acting person's rules say. Its release makes the
// application, pinned to the commit with the built images by digest.
// Asking again for the same install, application and commit answers the
// open change.
//
// The install's cluster request (namespace, database and the rest) was
// held under an install change of its own; request names it. When that
// change went live for the same person, install and namespace, its
// approval covers this install's first deploy too: one approval for the
// whole install. Only the first: an application that has run, a second
// deploy of the install (a retry after a failed build included) and a
// commit other than the one first pushed each need an approval of their
// own.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
)

// ChangesDeployPath is the console's deploy request.
const ChangesDeployPath = "/api/changes/deploy"

// ConsoleDeployRequest is POST ChangesDeployPath's body.
type ConsoleDeployRequest struct {
	Acting *ChangeActing `json:"acting"`
	// Install is the console's template install id.
	Install string `json:"install"`
	// Commit is the repository's commit to put live (the main branch's
	// head the console read).
	Commit string              `json:"commit"`
	Deploy model.ConsoleDeploy `json:"deploy"`
	// Request is the install's cluster request id, whose change's
	// approval this deploy goes live under; "" for none.
	Request string `json:"request,omitempty"`
}

var installIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// apiConsoleDeploy is POST ChangesDeployPath, for the operator key.
func (g *Gateway) apiConsoleDeploy(w http.ResponseWriter, r *http.Request) {
	var in ConsoleDeployRequest
	if !decodeStrict(w, r, &in, "acting, install, commit, deploy and request") {
		return
	}
	actor, err := in.Acting.actor()
	if err != nil {
		writeQueueError(w, err)
		return
	}
	ch, err := g.ConsoleDeploy(actingContext(r.Context(), actor), in)
	if err != nil {
		writeQueueError(w, err)
		return
	}
	ans := map[string]any{}
	addChange(ans, ch)
	writeJSON(w, http.StatusCreated, ans)
}

// ConsoleDeploy opens (or answers the open) change that makes the
// console's application d at commit, as ctx's caller.
func (g *Gateway) ConsoleDeploy(ctx context.Context, in ConsoleDeployRequest) (model.Change, error) {
	d := in.Deploy
	switch {
	case !installIDRe.MatchString(in.Install):
		return model.Change{}, refuse(http.StatusBadRequest, "install must be the console's install id")
	case !fullCommitRe.MatchString(in.Commit):
		return model.Change{}, refuse(http.StatusBadRequest, "commit must be the full 40-character commit")
	case !repoPathRe.MatchString(d.SourceRepo) || d.App == "" || d.RepoURL == "" || d.Namespace == "":
		return model.Change{}, refuse(http.StatusBadRequest, "deploy needs app, repo_url, namespace and source_repo (org/name)")
	}
	if g.chg.images == nil {
		return model.Change{}, refuse(http.StatusConflict, "%s", errNoBuildQueue.Error())
	}
	appID, appName := model.ChangeRepoAppPrefix+d.SourceRepo, d.App
	if a, ok := g.appForRepo(ctx, d.SourceRepo); ok {
		appID, appName = a.ID, a.Name
	}
	g.chg.mu.Lock()
	pol, err := g.ChangePolicy()
	if err != nil {
		g.chg.mu.Unlock()
		return model.Change{}, err
	}
	open, err := g.store.ListChanges(store.ChangeFilter{AppID: appID, Open: true})
	if err != nil {
		g.chg.mu.Unlock()
		return model.Change{}, asServerError("the changes could not be read", err)
	}
	for _, o := range open {
		if rel := model.ReleaseOf(o); o.Kind == model.ChangeKindInstall && rel.Deploy != nil && rel.Deploy.Install == in.Install &&
			rel.Deploy.App == d.App && o.Commit == in.Commit {
			g.chg.mu.Unlock()
			return o, nil
		}
	}
	actor, client := g.changeCaller(ctx, appName, pol)
	approvedBy := g.installApproval(in, appID, actor)
	dep := d
	dep.Install = in.Install
	ch := model.Change{Kind: model.ChangeKindInstall, AppID: appID, AppName: appName, Repo: d.SourceRepo, Commit: in.Commit,
		Ref: "refs/heads/main", Summary: fmt.Sprintf("Install %s from %s at %s.", d.App, d.SourceRepo, shortCommit(in.Commit)),
		Risk: model.ChangeRiskUnknown, ClientID: client, RequestedBy: actor, ApprovalNeeded: !freeRein(actor, pol) && approvedBy == 0,
		ApproverSet: model.ChangeApproversAny, OpenedAt: g.now(), Candidates: []model.ChangeCandidate{},
		Release: model.ChangeRelease{Deploy: &dep}.Raw()}
	// It waits for the commit's build first, as a code change does.
	ch.State, ch.StateReason = model.ChangeBuilding, fmt.Sprintf("Waits for the build of %s.", shortCommit(in.Commit))
	actorCopy := actor
	err = g.store.Changes(func(tx *store.ChangeTx) error {
		if err := tx.Insert(&ch); err != nil {
			return err
		}
		if err := tx.Event(model.ChangeEvent{Change: ch.Number, At: ch.OpenedAt, What: model.ChangeEventOpened, Actor: &actorCopy, Detail: ch.Summary}); err != nil {
			return err
		}
		if approvedBy != 0 {
			if err := tx.Event(model.ChangeEvent{Change: ch.Number, At: ch.OpenedAt, What: model.ChangeEventAutoApproved,
				Detail: fmt.Sprintf("Approved with change #%d: commit %s is the first deploy of that install.", approvedBy, shortCommit(in.Commit))}); err != nil {
				return err
			}
		}
		// The push of the install's first commit opened a code change of
		// its own: this change puts that commit live instead.
		for _, o := range open {
			if o.Kind == model.ChangeKindCode && o.Commit == in.Commit && o.ClientID == model.ChangePushClient {
				if err := supersede(tx, o, ch.Number, ch.OpenedAt); err != nil {
					return err
				}
			}
		}
		return nil
	})
	g.chg.mu.Unlock()
	if err != nil {
		return model.Change{}, asServerError("the change could not be saved", err)
	}
	// A build that ended already gives it its images now.
	_ = g.BuildEnded(ctx, d.SourceRepo, in.Commit)
	if cur, err := g.store.Change(ch.Number); err == nil {
		ch = cur
	}
	return ch, nil
}

// installApproval is the change whose approval covers a person's first
// deploy of a template install: the install change in.Request (the
// install's cluster request) was held under, live, asked for by the same
// person, for the same install and namespace. Only for the install's
// first deploy, of the first commit pushed: 0 when the application has a
// release, when the install asked for a deploy before (whatever became of
// it: a retry needs its own approval), or when code other than in.Commit
// was pushed to the repository. Called with g.chg.mu held.
func (g *Gateway) installApproval(in ConsoleDeployRequest, appID string, actor model.ChangeActor) int64 {
	d := in.Deploy
	if in.Request == "" || actor.Member == "" {
		return 0
	}
	r, err := g.store.InstallRequest(in.Request)
	if err != nil || r.ChangeID == 0 || r.Kind != "template" || r.Action != "add" || r.Template == nil ||
		r.Template.Install != in.Install || r.Template.Namespace != d.Namespace {
		return 0
	}
	ch, err := g.store.Change(r.ChangeID)
	if err != nil || ch.State != model.ChangeLive || ch.Kind != model.ChangeKindInstall || ch.RequestedBy.Member != actor.Member {
		return 0
	}
	if released, err := g.store.HasRelease(appID, d.App); err != nil || released {
		return 0
	}
	prior, err := g.store.ListChanges(store.ChangeFilter{AppID: appID})
	if err != nil {
		return 0
	}
	starter := false
	for _, o := range prior {
		if rel := model.ReleaseOf(o); o.Kind == model.ChangeKindInstall && rel.Deploy != nil && rel.Deploy.Install == in.Install {
			return 0
		}
		if o.Kind == model.ChangeKindCode && o.Commit != in.Commit {
			return 0
		}
		if o.Kind == model.ChangeKindCode && !starter {
			// The commit's change must be the install's own starter push.
			if of, err := g.store.StarterCommitOf(o.Repo, o.Commit); err == nil && of != "" && strings.HasPrefix(in.Install, of) {
				starter = true
			}
		}
	}
	if !starter {
		return 0
	}
	return ch.Number
}

// starterKeyRe is a console template install's own key (its install id's
// start, then its person): the key that pushes the install's starter code.
var starterKeyRe = regexp.MustCompile(`^tmpl-([0-9a-z]{12})-m([0-9]+)-`)

// noteStarter records the commit a console template install's own key
// pushed (gitea.repo_change_files): its starter code, the one commit whose
// first deploy the install's approval covers (installApproval).
func (g *Gateway) noteStarter(ctx context.Context, key Key, name string, args, out json.RawMessage) {
	m := starterKeyRe.FindStringSubmatch(key.Name)
	if name != "gitea.repo_change_files" || m == nil {
		return
	}
	// Only a real console install key: expiring, owned by the person its
	// name says, in request mode. Any other key with such a name pushes
	// nothing an install's approval covers.
	if key.ExpiresAt.IsZero() || !key.ExpiresAt.After(g.now()) || key.Owner != m[2] || key.ChangeMode != model.ChangeModeRequest {
		return
	}
	var a struct {
		Owner string `json:"owner"`
		Repo  string `json:"repo"`
	}
	var res map[string]any
	if json.Unmarshal(args, &a) != nil || json.Unmarshal(out, &res) != nil || a.Owner == "" || a.Repo == "" {
		return
	}
	if c := commitOf(res, "sha"); c != "" {
		if err := g.store.PutStarterCommit(a.Owner+"/"+a.Repo, c, m[1], g.now()); err != nil {
			g.changeLog().WarnContext(ctx, "changes: a starter commit could not be recorded", "repo", a.Owner+"/"+a.Repo, "err", err.Error())
		}
	}
}

// releaseConsoleDeploy makes the console's application of ch: pinned to
// its commit, with its built images by digest, marked with the change.
// Each component goes to its own application: d's component to d.App;
// another component of the same repository is its own deploy's, and is
// left to that deploy's change.
func (g *Gateway) releaseConsoleDeploy(ctx context.Context, ch model.Change, d *model.ConsoleDeploy) error {
	var cands []model.ChangeCandidate
	for _, c := range ch.Candidates {
		if d.Component == "" || c.Component == d.Component || c.Component == "" {
			cands = append(cands, c)
		}
	}
	if len(cands) == 0 {
		return errors.New("it has no built images to put live")
	}
	ch.Candidates = cands
	var images []string
	var recs []model.ReleaseRecord
	for _, c := range ch.Candidates {
		images = append(images, strings.TrimSuffix(c.Image, ":"+ch.Commit)+"@"+c.Digest)
		recs = append(recs, model.ReleaseRecord{AppID: ch.AppID, Component: c.Component, Change: ch.Number, ArgoApp: d.App, Commit: ch.Commit,
			Image: strings.TrimSuffix(c.Image, ":"+ch.Commit), Digest: c.Digest, At: g.now()})
	}
	_, err := g.runTool(withReleaseCap(ctx), model.ChangeGatewayClient, "argocd.app_create", map[string]any{"name": d.App, "repo_url": d.RepoURL,
		"path": d.Path, "namespace": d.Namespace, "project": d.Project, "source_repo": d.SourceRepo, "revision": ch.Commit, "images": images, "change": ch.Number})
	if err != nil {
		cur, gerr := g.runTool(ctx, model.ChangeGatewayClient, "argocd.app_get", map[string]any{"name": d.App})
		if gerr != nil || argoProject(cur) == "" {
			return fmt.Errorf("ArgoCD did not take the application %s: %s", d.App, sentenceOf(err))
		}
		// It exists already (a release cut short): put the images live.
		for _, c := range ch.Candidates {
			if err := g.releaseImage(ctx, model.ReleaseImage{App: d.App, Repo: d.SourceRepo, Commit: ch.Commit, Image: c.Image, Digest: c.Digest, Change: ch.Number}); err != nil && !errors.Is(err, ErrSyncPending) {
				return err
			}
		}
	}
	return g.putReleases(ctx, ch, recs)
}
