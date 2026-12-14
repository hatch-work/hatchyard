package builds

// The release side (change queue, H2): the gateway calls these when a
// change goes live, and on its first start to pin what runs
// (gateway/changes_release.go, changes_baseline.go). A build never moves
// what runs; only these do.

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/templates"
)

// releasable reads application name and checks that a release may change
// it: named for repo, marked as its own, in a namespace a build may write
// to, without a Helm source.
func (s *Service) releasable(ctx context.Context, tok, name, repo string) (application, error) {
	if isPlatform(name) {
		return application{}, fmt.Errorf("%q is a name the stack keeps for itself", name)
	}
	app, err := s.argo.get(ctx, tok, name)
	if err != nil {
		return application{}, fmt.Errorf("could not read application %s from ArgoCD (%s)", name, err.Error())
	}
	if app.Metadata.Name != name {
		return application{}, fmt.Errorf("ArgoCD answered for %q, not %q", app.Metadata.Name, name)
	}
	if said := app.Metadata.Annotations[templates.SourceRepoAnnotation]; repo != "" && !strings.EqualFold(said, repo) {
		return application{}, fmt.Errorf("application %s is not %s's (%s is %q)", name, repo, templates.SourceRepoAnnotation, said)
	}
	if ns := app.Spec.Destination.Namespace; !nsRe.MatchString(ns) || isPlatform(ns) {
		return application{}, fmt.Errorf("application %s deploys into %q, which a release may not write to", name, ns)
	}
	src := app.Spec.Source
	if src == nil || src.Chart != "" || (len(src.Helm) > 0 && string(src.Helm) != "null") {
		return application{}, fmt.Errorf("application %s cannot take an image override (a Helm source takes no kustomize image)", name)
	}
	return app, nil
}

// ReleaseImage puts one built component live: its ArgoCD application is
// pinned to the commit (targetRevision) and runs the image by digest,
// marked with the commit and the change, then synced. It is safe to
// repeat. ArgoCD refuses a change while it cannot reach the application's
// repository; that is tried again for HandoverWait.
func (s *Service) ReleaseImage(ctx context.Context, ri model.ReleaseImage) error {
	if !commitRe.MatchString(ri.Commit) || ri.Image == "" || !strings.HasPrefix(ri.Digest, "sha256:") {
		return errors.New("a release needs the full commit, the image and its digest")
	}
	tok, err := s.secret(ctx, "argocd", "ci-token")
	if err != nil {
		return err
	}
	app, err := s.releasable(ctx, tok, ri.App, ri.Repo)
	if err != nil {
		return err
	}
	image := strings.TrimSuffix(ri.Image, ":"+ri.Commit)
	ref := image + "@" + ri.Digest
	var images []string
	if k := app.Spec.Source.Kustomize; k != nil {
		for _, i := range k.Images {
			if n, _, _ := strings.Cut(i, "="); n != image {
				images = append(images, i)
			}
		}
	}
	images = append(images, image+"="+ref)
	ann := map[string]any{model.DeployedSHAAnnotation: ri.Commit, model.RolledBackFromAnnotation: nil}
	if ri.Change > 0 {
		ann[model.ChangeAnnotation] = strconv.FormatInt(ri.Change, 10)
	}
	patch := map[string]any{
		"metadata": map[string]any{"annotations": ann},
		"spec":     map[string]any{"source": map[string]any{"targetRevision": ri.Commit, "kustomize": map[string]any{"images": images}}},
	}
	if err := s.patchRetrying(ctx, tok, ri.App, patch); err != nil {
		return err
	}
	if _, err := s.argo.sync(ctx, tok, ri.App); err != nil {
		return fmt.Errorf("the image is set, but ArgoCD did not start the sync of application %s (%s): %w", ri.App, err.Error(), gateway.ErrSyncPending)
	}
	s.log.InfoContext(ctx, "build queue: released an image", "argocd_app", ri.App, "repo", ri.Repo, "commit", ri.Commit, "change", ri.Change)
	return nil
}

// patchRetrying patches application name, again while ArgoCD cannot reach
// its repository, for HandoverWait.
func (s *Service) patchRetrying(ctx context.Context, tok, name string, patch any) error {
	deadline := time.Now().Add(s.cfg.HandoverWait)
	every := min(s.cfg.HandoverWait/6, 10*time.Second)
	for {
		err := s.argo.patch(ctx, tok, name, patch)
		if err == nil {
			return nil
		}
		if !repoUnreachable(err) {
			return fmt.Errorf("ArgoCD did not accept the change of application %s: %s", name, err.Error())
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("ArgoCD could not reach the repository of application %s for %s, and refuses changes to it until it can. Check that ArgoCD reaches Gitea at the application's repoURL. ArgoCD said: %s",
				name, s.cfg.HandoverWait, err.Error())
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(every):
		}
	}
}

// BaselineApps reads the customer applications a build pipeline may
// release to (marked with their repository, not the stack's own), with the
// commit each last deployed and the head of the branch each follows.
func (s *Service) BaselineApps(ctx context.Context) ([]gateway.BaselineApp, error) {
	tok, err := s.secret(ctx, "argocd", "ci-token")
	if err != nil {
		return nil, err
	}
	apps, err := s.argo.list(ctx, tok)
	if err != nil {
		return nil, err
	}
	gtok, gerr := s.secret(ctx, "gitea", "ci-token")
	var out []gateway.BaselineApp
	for _, a := range apps {
		repo := a.Metadata.Annotations[templates.SourceRepoAnnotation]
		if repo == "" || isPlatform(a.Metadata.Name) {
			continue
		}
		if ns := a.Spec.Destination.Namespace; !nsRe.MatchString(ns) || isPlatform(ns) {
			continue
		}
		b := gateway.BaselineApp{App: a.Metadata.Name, Repo: repo, Synced: a.Status.Sync.Status == "Synced"}
		if op := a.Status.OperationState; op != nil && op.Phase == "Running" {
			b.Operating = true
		}
		src := a.Spec.Source
		switch {
		case src == nil && len(a.Spec.Sources) > 0:
			b.Skip = "it deploys from several sources, which the change queue can't pin yet"
		case src == nil:
			b.Skip = "it names no source to deploy from"
		case src.Chart != "" || (len(src.Helm) > 0 && string(src.Helm) != "null"):
			b.Skip = "it deploys a Helm chart, which takes no image from a build"
		}
		if b.Skip != "" {
			out = append(out, b)
			continue
		}
		b.Target = src.TargetRevision
		b.Running, b.Deployed = a.deployed()
		if !commitRe.MatchString(b.Running) {
			b.Running = ""
		}
		if k := src.Kustomize; k != nil {
			b.Images = append([]string(nil), k.Images...)
		}
		branch := b.Target
		if branch == "" || branch == "HEAD" {
			branch = "main"
		}
		if !commitRe.MatchString(branch) && gerr == nil {
			if head, err := s.gitea.branchHead(ctx, gtok, repo, strings.TrimPrefix(branch, "refs/heads/")); err == nil && commitRe.MatchString(head) {
				b.Head = head
			}
		}
		out = append(out, b)
	}
	return out, nil
}

// PinRevision pins application name to commit, the one it last deployed,
// and marks it with change. It reads the application again first and pins
// only while it still runs commit (gateway.ErrPinMoved otherwise). Only
// targetRevision moves: the manifests at that commit are the ones applied
// already, so nothing restarts.
func (s *Service) PinRevision(ctx context.Context, name, repo, commit string, change int64) error {
	if !commitRe.MatchString(commit) {
		return errors.New("a pin needs the full commit")
	}
	tok, err := s.secret(ctx, "argocd", "ci-token")
	if err != nil {
		return err
	}
	app, err := s.releasable(ctx, tok, name, repo)
	if err != nil {
		return err
	}
	if running, _ := app.deployed(); running != commit {
		return gateway.ErrPinMoved
	}
	patch := map[string]any{
		"metadata": map[string]any{"annotations": map[string]any{model.ChangeAnnotation: strconv.FormatInt(change, 10)}},
		"spec":     map[string]any{"source": map[string]any{"targetRevision": commit}},
	}
	return s.patchRetrying(ctx, tok, name, patch)
}

// RestoreRevision puts application name back on commit and removes its
// override of image: a rollback to what ran before the queue set an image.
func (s *Service) RestoreRevision(ctx context.Context, name, repo, commit, image string, change int64) error {
	if !commitRe.MatchString(commit) {
		return errors.New("a rollback needs the full commit")
	}
	tok, err := s.secret(ctx, "argocd", "ci-token")
	if err != nil {
		return err
	}
	app, err := s.releasable(ctx, tok, name, repo)
	if err != nil {
		return err
	}
	images := []string{}
	if k := app.Spec.Source.Kustomize; k != nil {
		for _, i := range k.Images {
			if n, _, _ := strings.Cut(i, "="); image == "" || n != image {
				images = append(images, i)
			}
		}
	}
	ann := map[string]any{model.DeployedSHAAnnotation: commit, model.ChangeAnnotation: strconv.FormatInt(change, 10)}
	patch := map[string]any{
		"metadata": map[string]any{"annotations": ann},
		"spec":     map[string]any{"source": map[string]any{"targetRevision": commit, "kustomize": map[string]any{"images": images}}},
	}
	if err := s.patchRetrying(ctx, tok, name, patch); err != nil {
		return err
	}
	if _, err := s.argo.sync(ctx, tok, name); err != nil {
		return fmt.Errorf("application %s is set back, but ArgoCD did not start its sync (%s): %w", name, err.Error(), gateway.ErrSyncPending)
	}
	return nil
}

// SyncApp starts a sync of application name: one a release set but whose
// sync did not start.
func (s *Service) SyncApp(ctx context.Context, name string) error {
	if isPlatform(name) {
		return fmt.Errorf("%q is a name the stack keeps for itself", name)
	}
	tok, err := s.secret(ctx, "argocd", "ci-token")
	if err != nil {
		return err
	}
	_, err = s.argo.sync(ctx, tok, name)
	return err
}
