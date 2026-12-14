package builds

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
	"github.com/hatch-work/hatchyard/internal/obs"
)

const (
	defaultWait = 50 * time.Second
	maxWait     = 300 * time.Second
	tailLines   = 50
)

func ctxOf(h gateway.HandlerContext) context.Context {
	if c, ok := h.(context.Context); ok {
		return c
	}
	return context.Background()
}

func schema(s string) json.RawMessage { return json.RawMessage(s) }

const idSchema = `{"type":"object","properties":{"id":{"type":"integer","description":"The build's id, from builds.start or builds.list"}},"required":["id"]}`

// Bundle is the builds tools: read (list, get, log) and build (start,
// wait, cancel). Grant example: --grant builds:read,build.
func (s *Service) Bundle() gateway.Bundle {
	return gateway.Bundle{
		Name: bundleName,
		Tools: []gateway.Tool{
			{Name: "builds.list", Description: "Recent builds, newest first, of one repository or of all: state (queued, running, succeeded, failed, cancelled), commit, image, application and what happened.",
				InputSchema: schema(`{"type":"object","properties":{"repo":{"type":"string","description":"org/repo on the Gitea; leave out for every repository"},"limit":{"type":"integer","description":"How many, at most 100 (default 20)"}}}`),
				Handler:     s.toolList},
			{Name: "builds.get", Description: "One build: its state, phase, image digest, application, what happened, and the last 50 lines of its log.",
				InputSchema: schema(idSchema), Handler: s.toolGet},
			{Name: "builds.log", Description: "The log of one build: the clone, kaniko and trivy output (the end of it, at most 256 KiB), with its tokens taken out.",
				InputSchema: schema(idSchema), Handler: s.toolLog},
			{Name: "builds.start", Description: "Build a commit of a repository on the Gitea by hand: build the image, push it and scan it. It goes live through the commit's change (opened as you, or the one already open for the commit), which puts it on the repository's ArgoCD application (named <org>-<repo>, with dots and underscores written --d- and --u-). " + model.ChangeWaitsNote + " Returns the build's id for builds.wait and the change's number.",
				InputSchema: schema(`{"type":"object","properties":{` +
					`"repo":{"type":"string","description":"org/repo on the Gitea"},` +
					`"commit":{"type":"string","description":"The commit, 40 hex characters; default the head of the default branch"},` +
					`"ref":{"type":"string","description":"refs/heads/<branch>, for the record; default the default branch"},` +
					`"component":{"type":"string","description":"One component of .hatchyard/pipeline.yaml; default all of them"},` +
					`"dockerfile":{"type":"string","description":"The Dockerfile, a relative path in the repository (default .hatchyard/pipeline.yaml, or Dockerfile)"},` +
					`"context":{"type":"string","description":"The build context, a relative directory (default .hatchyard/pipeline.yaml, or the root)"}},"required":["repo"]}`),
				Handler: s.toolStart},
			{Name: "builds.wait", Description: "Wait up to timeout_seconds (default 50, at most 300) for a build and return its result, digest, application and last 50 log lines, or state running, in which case call it again with the same id. A Jenkins build (a negative id, from builds.list or apps.get) is waited for the same way.",
				InputSchema: schema(`{"type":"object","properties":{"id":{"type":"integer","description":"The build's id; negative for a Jenkins build"},"timeout_seconds":{"type":"integer","description":"Seconds to wait in this call, default 50, at most 300"}},"required":["id"]}`),
				Handler:     s.toolWait, MaxWait: maxWait + 30*time.Second},
			{Name: "builds.cancel", Description: "Cancel a build: a queued one at once, a running one within seconds (its Job is deleted). A build that has ended is left as it is.",
				InputSchema: schema(idSchema), Handler: s.toolCancel},
		},
		Scopes: map[string][]string{
			"read":  {"builds.list", "builds.get", "builds.log"},
			"build": {"builds.start", "builds.wait", "builds.cancel"},
		},
	}
}

func (s *Service) toolList(h gateway.HandlerContext, args json.RawMessage) (json.RawMessage, error) {
	var in struct {
		Repo  string `json:"repo"`
		Limit int    `json:"limit"`
	}
	json.Unmarshal(args, &in)
	if in.Repo != "" && !repoRe.MatchString(in.Repo) {
		return nil, errors.New("repo must look like org/repo")
	}
	if in.Limit <= 0 || in.Limit > 100 {
		in.Limit = 20
	}
	list, err := s.st.ListBuilds(in.Repo, in.Limit)
	if err != nil {
		return nil, err
	}
	if list == nil {
		list = []model.Build{}
	}
	out := map[string]any{"builds": list}
	if s.gw.HasBundle("jenkins") {
		// Jenkins builds pushes here: without its builds the list would
		// miss every push.
		jb, err := s.jenkinsBuilds(ctxOf(h), in.Repo, in.Limit)
		if err != nil {
			out["jenkins_error"] = "Jenkins builds pushes on this server, but its builds could not be read: " + err.Error()
		} else {
			out["jenkins_builds"] = jb
			out["jenkins_note"] = "Jenkins builds pushes on this server: its builds are in jenkins_builds. Read one with builds.get or builds.log and its id, which is negative (the Jenkins build number with a minus sign)."
		}
	}
	return json.Marshal(out)
}

// jenkinsRead tells a Jenkins build from a build of the queue in
// builds.get's and builds.log's arguments: builds.list gives a Jenkins
// build the id -<its number>, and jenkins_build <its number> is taken too.
// 0 is a build of the queue.
func (s *Service) jenkinsRead(args json.RawMessage) (int, error) {
	var in struct {
		ID      int64 `json:"id"`
		Jenkins int   `json:"jenkins_build"`
	}
	json.Unmarshal(args, &in)
	n := in.Jenkins
	if in.ID < 0 {
		if n != 0 && int64(n) != -in.ID {
			return 0, errors.New("id and jenkins_build name different Jenkins builds; give one of them")
		}
		n = int(-in.ID)
	} else if n != 0 && in.ID > 0 {
		return 0, errors.New("give either id or jenkins_build, not both")
	}
	if n == 0 {
		return 0, nil
	}
	if n < 0 || !s.gw.HasBundle("jenkins") {
		return 0, errors.New("there is no such Jenkins build: Jenkins is not installed on this server, or the number is not one builds.list gave")
	}
	return n, nil
}

// lastLines is the end of a log, at most tailLines lines.
func lastLines(log string) string {
	lines := strings.Split(strings.TrimRight(log, "\n"), "\n")
	if len(lines) > tailLines {
		lines = lines[len(lines)-tailLines:]
	}
	return strings.Join(lines, "\n")
}

func (s *Service) getBuild(args json.RawMessage) (model.Build, error) {
	var in struct {
		ID int64 `json:"id"`
	}
	json.Unmarshal(args, &in)
	if in.ID <= 0 {
		return model.Build{}, errors.New("give the build's id")
	}
	b, err := s.st.GetBuild(in.ID)
	if errors.Is(err, store.ErrNotFound) {
		return b, fmt.Errorf("there is no build %d", in.ID)
	}
	return b, err
}

func (s *Service) tail(id int64) string {
	log, _ := s.st.BuildLog(id)
	return lastLines(log)
}

func (s *Service) toolGet(h gateway.HandlerContext, args json.RawMessage) (json.RawMessage, error) {
	if n, err := s.jenkinsRead(args); err != nil || n > 0 {
		if err != nil {
			return nil, err
		}
		b, err := s.jenkinsBuild(ctxOf(h), n)
		if err != nil {
			return nil, err
		}
		log, err := s.jenkinsLog(ctxOf(h), n)
		if err != nil {
			return nil, err
		}
		return json.Marshal(map[string]any{"jenkins_build": b, "log_tail": lastLines(log)})
	}
	b, err := s.getBuild(args)
	if err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{"build": b, "log_tail": s.tail(b.ID)})
}

func (s *Service) toolLog(h gateway.HandlerContext, args json.RawMessage) (json.RawMessage, error) {
	if n, err := s.jenkinsRead(args); err != nil || n > 0 {
		if err != nil {
			return nil, err
		}
		b, err := s.jenkinsBuild(ctxOf(h), n)
		if err != nil {
			return nil, err
		}
		log, err := s.jenkinsLog(ctxOf(h), n)
		if err != nil {
			return nil, err
		}
		return json.Marshal(map[string]any{"jenkins_build": n, "state": b.State, "log": log})
	}
	b, err := s.getBuild(args)
	if err != nil {
		return nil, err
	}
	log, err := s.st.BuildLog(b.ID)
	if err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{"id": b.ID, "state": b.State, "log": log})
}

func (s *Service) toolStart(h gateway.HandlerContext, args json.RawMessage) (json.RawMessage, error) {
	ctx := ctxOf(h)
	var in struct {
		Repo       string `json:"repo"`
		Commit     string `json:"commit"`
		Ref        string `json:"ref"`
		Component  string `json:"component"`
		Dockerfile string `json:"dockerfile"`
		Context    string `json:"context"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return nil, errors.New("arguments must be a JSON object")
	}
	if !repoRe.MatchString(in.Repo) {
		return nil, errors.New("repo must look like org/repo")
	}
	if err := watched(in.Repo); err != nil {
		return nil, err
	}
	if in.Commit != "" && !commitRe.MatchString(in.Commit) {
		return nil, errors.New("commit must be the full 40-character commit id, in lower case")
	}
	if in.Ref != "" && !refRe.MatchString(in.Ref) {
		return nil, errors.New("ref must look like refs/heads/<branch>")
	}
	// Checked as the plan checks them, before anything is queued.
	if in.Component != "" && (!componentRe.MatchString(in.Component) || len(in.Component) > 30) {
		return nil, errors.New("component must be lower-case letters, digits and -, at most 30")
	}
	for label, p := range map[string]string{"dockerfile": in.Dockerfile, "context": in.Context} {
		if p != "" {
			if err := checkPath(p, label); err != nil {
				return nil, err
			}
		}
	}
	if in.Commit == "" || in.Ref == "" {
		tok, err := s.secret(ctx, "gitea", "argocd-token")
		if err != nil {
			return nil, err
		}
		rp, err := s.gitea.repo(ctx, tok, in.Repo)
		if err != nil {
			return nil, fmt.Errorf("could not read %s from Gitea: %w", in.Repo, err)
		}
		if in.Ref == "" {
			in.Ref = "refs/heads/" + rp.DefaultBranch
		}
		if in.Commit == "" {
			branch, ok := strings.CutPrefix(in.Ref, "refs/heads/")
			if !ok {
				return nil, errors.New("give the commit, or a ref of a branch")
			}
			if in.Commit, err = s.gitea.branchHead(ctx, tok, in.Repo, branch); err != nil {
				return nil, fmt.Errorf("could not read branch %s of %s: %w", branch, in.Repo, err)
			}
			if !commitRe.MatchString(in.Commit) {
				return nil, fmt.Errorf("Gitea gave no commit for branch %s", branch)
			}
		}
	}
	who := ""
	if k, ok := gateway.KeyFromContext(ctx); ok {
		who = k.Name
	}
	// The build's image goes live only through the commit's change: opened
	// here as the caller, or the one already open for the commit.
	ch, err := s.gw.OpenCodeChange(ctx, gateway.CodePush{Repo: in.Repo, Commit: in.Commit, Ref: in.Ref})
	if err != nil {
		return nil, err
	}
	id, err := s.st.InsertBuild(model.Build{Repo: in.Repo, Commit: in.Commit, Ref: in.Ref, Component: in.Component,
		Dockerfile: in.Dockerfile, Context: in.Context, Trigger: model.TriggerManual, RequestedBy: who, RequestID: obs.RequestID(ctx)})
	if errors.Is(err, store.ErrBuildOpen) {
		return json.Marshal(map[string]any{"id": id, "state": "already queued or building", "change": ch.Number,
			"note": fmt.Sprintf("This commit is already queued or building; pass id to builds.wait. It goes live with change #%d.", ch.Number)})
	}
	if err != nil {
		return nil, err
	}
	s.Wake()
	s.KickHooks()
	return json.Marshal(map[string]any{"id": id, "state": model.BuildQueued, "commit": in.Commit, "change": ch.Number,
		"note": fmt.Sprintf("Pass id to builds.wait to wait for the result. The image goes live with change #%d, once it is approved (changes.get).", ch.Number)})
}

func (s *Service) toolWait(h gateway.HandlerContext, args json.RawMessage) (json.RawMessage, error) {
	ctx := ctxOf(h)
	var in struct {
		ID             int64 `json:"id"`
		TimeoutSeconds int   `json:"timeout_seconds"`
	}
	json.Unmarshal(args, &in)
	limit := defaultWait
	if in.TimeoutSeconds > 0 {
		limit = min(time.Duration(in.TimeoutSeconds)*time.Second, maxWait)
	}
	deadline := time.Now().Add(limit)
	if n, err := s.jenkinsRead(args); err != nil || n > 0 {
		if err != nil {
			return nil, err
		}
		return s.waitJenkins(ctx, n, deadline)
	}
	b, err := s.getBuild(args)
	if err != nil {
		return nil, err
	}
	for !b.Final() {
		if time.Now().After(deadline) {
			return json.Marshal(map[string]any{"state": b.State, "id": b.ID, "phase": b.Phase, "message": b.Message,
				"hint": "call builds.wait again with the same id"})
		}
		select {
		case <-ctx.Done():
			return nil, context.DeadlineExceeded
		case <-time.After(min(s.cfg.Poll, time.Until(deadline)+time.Millisecond)):
		}
		if b, err = s.st.GetBuild(b.ID); err != nil {
			return nil, err
		}
	}
	out := map[string]any{"state": "finished", "id": b.ID, "result": b.State, "message": b.Message, "repo": b.Repo,
		"commit": b.Commit, "component": b.Component, "image": b.Image, "digest": b.Digest, "app": b.App, "log_tail": s.tail(b.ID)}
	if b.StartedAt.After(time.Time{}) && b.FinishedAt.After(b.StartedAt) {
		out["duration_ms"] = b.FinishedAt.Sub(b.StartedAt).Milliseconds()
	}
	// The other components of the same commit, for a repository with several.
	if others, err := s.st.BuildsForCommit(b.Repo, b.Commit); err == nil {
		var ids []int64
		for _, o := range others {
			if o.ID != b.ID && o.CreatedAt.After(b.CreatedAt.Add(-time.Second)) && o.Trigger == b.Trigger {
				ids = append(ids, o.ID)
			}
		}
		if len(ids) > 0 {
			out["other_components"] = ids
		}
	}
	return json.Marshal(out)
}

// waitJenkins is builds.wait for Jenkins build n: its run read again
// every poll until it ends or deadline passes, then its result and the
// end of its log, as for a build of the queue.
func (s *Service) waitJenkins(ctx context.Context, n int, deadline time.Time) (json.RawMessage, error) {
	for {
		b, err := s.jenkinsBuild(ctx, n)
		if err != nil {
			return nil, err
		}
		if b.State != model.BuildRunning {
			out := map[string]any{"state": "finished", "id": b.ID, "jenkins_build": n, "result": b.State, "repo": b.Repo,
				"commit": b.Commit, "component": b.Component}
			if b.DurationMS > 0 {
				out["duration_ms"] = b.DurationMS
			}
			if log, err := s.jenkinsLog(ctx, n); err == nil {
				out["log_tail"] = lastLines(log)
			}
			return json.Marshal(out)
		}
		if time.Now().After(deadline) {
			return json.Marshal(map[string]any{"state": b.State, "id": b.ID, "jenkins_build": n, "hint": "call builds.wait again with the same id"})
		}
		select {
		case <-ctx.Done():
			return nil, context.DeadlineExceeded
		case <-time.After(min(s.cfg.Poll, time.Until(deadline)+time.Millisecond)):
		}
	}
}

func (s *Service) toolCancel(h gateway.HandlerContext, args json.RawMessage) (json.RawMessage, error) {
	b, err := s.getBuild(args)
	if err != nil {
		return nil, err
	}
	who := "by hand"
	if k, ok := gateway.KeyFromContext(ctxOf(h)); ok {
		who = "by " + k.Name
	}
	b, err = s.st.CancelBuild(b.ID, "the build was cancelled "+who)
	if err != nil {
		return nil, err
	}
	note := "cancelled"
	switch {
	case b.State == model.BuildRunning:
		note = "the build stops within seconds; builds.wait shows when it has"
	case b.Final() && b.State != model.BuildCancelled:
		note = "the build had already ended"
	}
	return json.Marshal(map[string]any{"id": b.ID, "state": b.State, "note": note})
}
