package builds

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
	"github.com/hatch-work/hatchyard/internal/obs"
	"github.com/hatch-work/hatchyard/internal/templates"
)

const (
	// webhookKeyName is the gateway secret (building block "builds") every
	// repository's webhook secret is derived from.
	webhookKeyName = "webhook-key"
	// maxDelivery caps a webhook body.
	maxDelivery = 1 << 20
	// hookRecheck is how often a repository known to have its webhook is
	// looked at again.
	hookRecheck = time.Hour
)

// autoBranches are the branches a push builds, as the Jenkins pipeline's
// AUTO_BUILD_BRANCHES default.
var autoBranches = []string{"main", "master"}

// webhookKey is the key every repository's webhook secret comes from,
// made the first time it is needed and kept in the gateway's encrypted
// secrets.
func (s *Service) webhookKey(ctx context.Context, create bool) ([]byte, error) {
	v, err := s.gw.BundleSecret(ctx, bundleName, webhookKeyName)
	if err == nil && len(v) >= 32 {
		return v, nil
	}
	if !create {
		return nil, errors.New("the build queue has no webhook key yet")
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return nil, err
	}
	key := []byte(hex.EncodeToString(raw))
	if err := s.gw.PutBundleSecret(ctx, bundleName, webhookKeyName, key); err != nil {
		return nil, fmt.Errorf("could not store the build queue's webhook key: %w", err)
	}
	return key, nil
}

// repoSecret is one repository's webhook secret: an HMAC of its lower-case
// org/name under the webhook key. Each repository's is its own, and one
// cannot be worked out from another.
func repoSecret(key []byte, repo string) string {
	m := hmac.New(sha256.New, key)
	m.Write([]byte("gitea-webhook:" + strings.ToLower(repo)))
	return hex.EncodeToString(m.Sum(nil))
}

// pushEvent is what the queue reads of Gitea's push payload.
type pushEvent struct {
	Ref        string `json:"ref"`
	After      string `json:"after"`
	Repository struct {
		FullName      string `json:"full_name"`
		DefaultBranch string `json:"default_branch"`
	} `json:"repository"`
	// Pusher is who pushed, as Gitea knows them: the change of the commit
	// is asked for as the team member with that email.
	Pusher struct {
		Email string `json:"email"`
		Login string `json:"login"`
	} `json:"pusher"`
}

// Handler is the webhook Gitea delivers pushes to (gateway.BuildHookPattern).
// No gateway key: each delivery must carry the signature (X-Gitea-Signature,
// HMAC-SHA256 of the body) under the secret of the repository its path
// names, and the body must name that same repository. A push to main or
// master of a watched repository queues a build of its new commit, when
// that branch is the repository's default branch (a copied repository may
// keep its old default branch beside main, which does not build).
func (s *Service) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		repo := r.PathValue("org") + "/" + r.PathValue("repo")
		if !repoRe.MatchString(repo) {
			http.Error(w, "no such repository", http.StatusNotFound)
			return
		}
		if err := watched(repo); err != nil {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, maxDelivery+1))
		if err != nil || len(body) > maxDelivery {
			http.Error(w, "the delivery is too large", http.StatusRequestEntityTooLarge)
			return
		}
		key, err := s.webhookKey(r.Context(), false)
		if err != nil {
			http.Error(w, "this repository has no webhook secret", http.StatusUnauthorized)
			return
		}
		sig, err := hex.DecodeString(strings.TrimPrefix(r.Header.Get("X-Gitea-Signature"), "sha256="))
		m := hmac.New(sha256.New, []byte(repoSecret(key, repo)))
		m.Write(body)
		if err != nil || !hmac.Equal(sig, m.Sum(nil)) {
			http.Error(w, "the signature does not match this repository's webhook secret", http.StatusUnauthorized)
			return
		}
		if ev := r.Header.Get("X-Gitea-Event"); ev != "push" {
			writeJSON(w, http.StatusAccepted, map[string]string{"ignored": "only push events build"})
			return
		}
		var ev pushEvent
		if err := json.Unmarshal(body, &ev); err != nil || !strings.EqualFold(ev.Repository.FullName, repo) {
			http.Error(w, "the delivery does not name this repository", http.StatusBadRequest)
			return
		}
		if b, ok := strings.CutPrefix(ev.Ref, "refs/heads/"); ok && ev.Repository.DefaultBranch != "" && b != ev.Repository.DefaultBranch {
			writeJSON(w, http.StatusAccepted, map[string]string{"ignored": "only pushes to the repository's default branch build"})
			return
		}
		id, why := s.queueEvent(r.Context(), ev)
		if why != "" {
			writeJSON(w, http.StatusAccepted, map[string]string{"ignored": why})
			return
		}
		writeJSON(w, http.StatusAccepted, map[string]any{"build": id})
	})
}

// queueEvent opens the change of a push's commit (or joins the one open for
// it) and queues its build, or says why the push builds nothing. Where
// Jenkins builds pushes the change is still opened here: Jenkins reports
// the images it built to it, and only the change puts them live.
func (s *Service) queueEvent(ctx context.Context, ev pushEvent) (int64, string) {
	repo, ref, commit := ev.Repository.FullName, ev.Ref, ev.After
	if err := watched(repo); err != nil {
		return 0, err.Error()
	}
	branch, ok := strings.CutPrefix(ref, "refs/heads/")
	if !ok || !contains(autoBranches, branch) {
		return 0, "only pushes to main or master build"
	}
	if !commitRe.MatchString(commit) || strings.Trim(commit, "0") == "" {
		return 0, "the push deleted the branch"
	}
	if _, err := s.gw.OpenCodeChange(ctx, gateway.CodePush{Repo: repo, Commit: commit, Ref: ref, PusherEmail: ev.Pusher.Email, PusherLogin: ev.Pusher.Login, Push: true}); err != nil {
		s.log.WarnContext(ctx, "build queue: could not open the change of a push", "kind", "changes", "repo", repo, "commit", commit, "err", err.Error())
	}
	if s.gw.HasBundle("jenkins") {
		return 0, "Jenkins builds pushes on this server"
	}
	id, err := s.st.InsertBuild(model.Build{Repo: repo, Commit: commit, Ref: ref, Trigger: model.TriggerPush, RequestedBy: "gitea",
		RequestID: obs.RequestID(ctx)})
	if errors.Is(err, store.ErrBuildOpen) {
		return id, ""
	}
	if err != nil {
		s.log.ErrorContext(ctx, "build queue: could not queue a push", "kind", "build", "repo", repo, "install", s.cfg.InstallID, "err", err.Error())
		return 0, "the build could not be queued"
	}
	_ = s.gw.Record(ctx, gateway.Call{KeyName: "gitea-webhook", Tool: "builds.webhook", Status: gateway.StatusOK,
		ArgsSummary: fmt.Sprintf(`{"repo":%q,"commit":%q,"build":%d}`, repo, commit, id)})
	s.Wake()
	return id, ""
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

// keepHooks gives every repository of the watched organisations its push
// webhook, now and every HookEvery, until ctx ends. Where Jenkins is
// installed too: Jenkins builds there, but each push still opens its
// change here.
func (s *Service) keepHooks(ctx context.Context) {
	for {
		if err := s.syncHooks(ctx); err != nil && ctx.Err() == nil {
			s.log.Debug("build queue: webhooks not checked", "reason", err.Error())
		}
		select {
		case <-ctx.Done():
			return
		case <-s.kick:
		case <-time.After(s.cfg.HookEvery):
		}
	}
}

// KickHooks asks the hook keeper to look at the repositories now.
func (s *Service) KickHooks() {
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

// repoCreatingTools are the gateway tools that make a repository in an
// organisation the queue may watch.
var repoCreatingTools = map[string]bool{"gitea.create_org_repo": true}

// ToolDone is told each tool call that succeeded (gateway.SetToolDone).
// After one that made a repository, the hook keeper looks at once, so the
// new repository has its webhook before its first push, rather than up to
// HookEvery later. It does not wait for the hook keeper.
func (s *Service) ToolDone(tool string) {
	if repoCreatingTools[tool] {
		s.KickHooks()
	}
}

// syncHooks makes the missing webhooks. A repository whose webhook is new
// and that has never built gets a build of its default branch's head, so a
// first push made before the webhook existed (a template's starter) still
// builds.
func (s *Service) syncHooks(ctx context.Context) error {
	if !s.gw.HasBundle("gitea") {
		return errors.New("no Gitea")
	}
	tok, err := s.secret(ctx, "gitea", "api-token")
	if err != nil {
		return err
	}
	key, err := s.webhookKey(ctx, true)
	if err != nil {
		return err
	}
	for _, org := range templates.BuildOwners {
		repos, err := s.gitea.orgRepos(ctx, tok, org)
		if err != nil {
			return err
		}
		for _, rp := range repos {
			if !repoRe.MatchString(rp.FullName) || rp.Archived || watched(rp.FullName) != nil {
				continue
			}
			s.hookMu.Lock()
			seen, ok := s.hooked[rp.FullName]
			s.hookMu.Unlock()
			if ok && time.Since(seen) < hookRecheck {
				continue
			}
			created, err := s.ensureHook(ctx, tok, key, rp.FullName)
			if err != nil {
				s.log.Warn("build queue: could not give a repository its webhook", "repo", rp.FullName, "err", err.Error())
				continue
			}
			s.hookMu.Lock()
			s.hooked[rp.FullName] = time.Now()
			s.hookMu.Unlock()
			if created && rp.Empty {
				// Listed empty, but a first push may have landed before
				// the webhook existed (a repository made a moment ago,
				// its starter pushed at once): look again.
				if now, err := s.gitea.repo(ctx, tok, rp.FullName); err == nil {
					rp = now
				}
			}
			if created && !rp.Empty && !strings.Contains(rp.Description, templates.CopyingMarker) {
				// A copy still marked as copying gets its first build
				// from the install, of main, not of its old default
				// branch.
				s.firstBuild(ctx, tok, rp)
			}
		}
	}
	return nil
}

func (s *Service) hookTarget(repo string) string { return s.cfg.HookURL + "/" + repo }

// ensureHook adds the repository's webhook unless one points at the queue
// already; created says it was added now.
func (s *Service) ensureHook(ctx context.Context, tok string, key []byte, repo string) (bool, error) {
	hooks, err := s.gitea.hooks(ctx, tok, repo)
	if err != nil {
		return false, err
	}
	target := s.hookTarget(repo)
	for _, h := range hooks {
		if h.Config["url"] == target {
			return false, nil
		}
	}
	if err := s.gitea.createHook(ctx, tok, repo, target, repoSecret(key, repo)); err != nil {
		return false, err
	}
	s.log.Info("build queue: webhook added", "repo", repo)
	return true, nil
}

// firstBuild queues a build of the default branch's head for a repository
// that has never built.
func (s *Service) firstBuild(ctx context.Context, tok string, rp giteaRepo) {
	n, err := s.st.CountBuilds(rp.FullName)
	if err != nil {
		s.log.Warn("build queue: could not count a repository's builds, so its first build waits for a push", "repo", rp.FullName, "err", err.Error())
		return
	}
	if n > 0 {
		return
	}
	branch := rp.DefaultBranch
	if !contains(autoBranches, branch) {
		return
	}
	sha, err := s.gitea.branchHead(ctx, tok, rp.FullName, branch)
	if err != nil {
		s.log.Warn("build queue: could not read a new repository's branch, so its first build waits for a push", "repo", rp.FullName, "err", err.Error())
		return
	}
	s.queuePush(ctx, rp.FullName, "refs/heads/"+branch, sha)
}

// queuePush is queueEvent for a push of commit to ref of repo by no one
// known (a repository's first build).
func (s *Service) queuePush(ctx context.Context, repo, ref, commit string) (int64, string) {
	var ev pushEvent
	ev.Repository.FullName, ev.Ref, ev.After = repo, ref, commit
	return s.queueEvent(ctx, ev)
}
