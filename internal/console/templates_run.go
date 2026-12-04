package console

// The template runner: every TemplateTick it moves each running install on
// by the steps that can finish now, and records each step's state in the
// console's database, so a restart carries on where it stopped. Every step
// is safe to run again: a request, commit or build already started is
// recorded in the step's ref and waited for, not started twice.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
	"github.com/hatch-work/hatchyard/internal/templates"
)

// TemplateTick is how often the runner moves installs on.
const TemplateTick = 5 * time.Second

// templateStepTimeout bounds one install's turn.
const templateStepTimeout = 3 * time.Minute

// maxStarterBytes caps the starter code pushed to a new repository.
const maxStarterBytes = 4 << 20

// templateKeyGrants are what the install's own key may do, and only while
// it runs: create and fill its repository, create and remove its ArgoCD
// applications, start and read its builds.
var templateKeyGrants = []string{"argocd:admin", "argocd:deploy", "argocd:read", "gitea:read", "gitea:write", "jenkins:build", "jenkins:read"}

var runnerMu sync.Mutex

// stepResult is what one step did this turn.
type stepResult struct {
	state  string // done, running (try again next turn) or failed
	detail string // plain words for the person
	ref    string
}

// AdvanceTemplates moves every running install on. The console runs it
// every TemplateTick.
func (s *Server) AdvanceTemplates(ctx context.Context) {
	runnerMu.Lock()
	defer runnerMu.Unlock()
	list, err := s.store.ActiveTemplateInstalls()
	if err != nil {
		fmt.Fprintf(s.log, "hatchyard console: template installs could not be read: %v\n", err)
		return
	}
	for _, ti := range list {
		if ctx.Err() != nil {
			return
		}
		tctx, cancel := context.WithTimeout(ctx, templateStepTimeout)
		s.advanceTemplate(tctx, ti)
		cancel()
	}
}

func (s *Server) advanceTemplate(ctx context.Context, ti templateInstall) {
	in, err := s.store.Install(ti.AccountID, ti.InstallRow)
	if err != nil {
		s.stopTemplate(ctx, ti, nil, "The stack this was installed on is no longer in the console of the person who started it, so the install stopped. Add the stack again, then try again.")
		return
	}
	ops, ok := s.templateOpsOf(&in)
	if !ok {
		s.stopTemplate(ctx, ti, nil, keyUnreadable)
		return
	}
	var plan templates.Plan
	if err := json.Unmarshal([]byte(ti.PlanJSON), &plan); err != nil {
		s.stopTemplate(ctx, ti, ops, "The install's plan could not be read; this is a bug in hatchyard.")
		return
	}
	for range 20 {
		steps, err := s.store.TemplateSteps(ti.ID)
		if err != nil {
			return
		}
		i := slices_index(steps)
		if i < 0 {
			s.finishTemplate(ctx, ti, ops)
			return
		}
		sp := steps[i]
		if sp.State == "failed" {
			s.stopTemplate(ctx, ti, ops, sp.Detail)
			return
		}
		res := s.runStep(ctx, &in, &ti, ops, &plan, steps, sp)
		if ctx.Err() != nil && res.state != "done" {
			return
		}
		if err := s.store.SetTemplateStep(ti.ID, sp.Idx, res.state, res.detail, res.ref, s.now()); err != nil {
			return
		}
		switch res.state {
		case "failed":
			s.stopTemplate(ctx, ti, ops, res.detail)
			return
		case "running":
			return
		}
	}
}

// slices_index is the first step not done, or -1.
func slices_index(steps []templateStep) int {
	for i, sp := range steps {
		if sp.State != "done" {
			return i
		}
	}
	return -1
}

func (s *Server) finishTemplate(ctx context.Context, ti templateInstall, ops templateOps) {
	s.dropKey(ctx, ti, ops)
	if ti.State == "removing" {
		if err := s.store.SetTemplateState(ti.ID, "removed", "", s.now()); err == nil {
			s.audit(ti.AccountID, "template_install_removed", "stack "+ti.StackID+" install "+ti.ID)
		}
		return
	}
	if err := s.store.SetTemplateState(ti.ID, "done", "", s.now()); err == nil {
		s.audit(ti.AccountID, "template_install_done", "stack "+ti.StackID+" install "+ti.ID)
	}
}

// stopTemplate marks the install failed with its plain reason and revokes
// its key; Try again starts from the failed step.
func (s *Server) stopTemplate(ctx context.Context, ti templateInstall, ops templateOps, reason string) {
	if ops != nil {
		s.dropKey(ctx, ti, ops)
	}
	if reason == "" {
		reason = "A step failed."
	}
	if err := s.store.SetTemplateState(ti.ID, "failed", reason, s.now()); err == nil {
		s.audit(ti.AccountID, "template_install_failed", "stack "+ti.StackID+" install "+ti.ID)
	}
}

// installKey is the install's own client key, made on first use.
func (s *Server) installKey(ctx context.Context, ti *templateInstall, ops templateOps) (string, error) {
	if ti.KeySealed != nil {
		if plain, err := s.sealer.Open(templateKeyAAD(ti.ID), ti.KeySealed); err == nil {
			return string(plain), nil
		}
		// A key that cannot be opened is revoked and a new one made.
		_ = ops.RevokeKey(ctx, ti.KeyName)
	}
	bundles, err := ops.ListBundles(ctx)
	if err != nil {
		return "", err
	}
	have := map[string]bool{}
	for _, b := range bundles {
		for sc := range b.Scopes {
			have[b.Name+":"+sc] = true
		}
	}
	var grants []string
	for _, g := range templateKeyGrants {
		if have[g] {
			grants = append(grants, g)
		}
	}
	name := "tmpl-" + ti.ID[:12] + "-" + newTemplateID()[:6]
	plain, _, err := ops.CreateKey(ctx, name, grants)
	if err != nil {
		return "", err
	}
	sealed, err := s.sealer.Seal(templateKeyAAD(ti.ID), []byte(plain))
	if err != nil {
		_ = ops.RevokeKey(ctx, name)
		return "", err
	}
	if err := s.store.SetTemplateKey(ti.ID, name, sealed); err != nil {
		_ = ops.RevokeKey(ctx, name)
		return "", err
	}
	ti.KeyName, ti.KeySealed = name, sealed
	return plain, nil
}

// templateKeyAAD binds a sealed install key to its install.
func templateKeyAAD(id string) string { return "template-key/" + id }

// dropKey revokes the install's key and forgets it.
func (s *Server) dropKey(ctx context.Context, ti templateInstall, ops templateOps) {
	if ti.KeyName == "" {
		return
	}
	if err := ops.RevokeKey(ctx, ti.KeyName); err != nil && client.StatusCode(err) != 404 {
		s.audit(ti.AccountID, "template_key_revoke_failed", "stack "+ti.StackID+" install "+ti.ID+" key "+ti.KeyName)
		return
	}
	_ = s.store.SetTemplateKey(ti.ID, "", nil)
}

func stepOf[T any](p *templates.Plan, kind templates.StepKind, n int, get func(templates.Step) *T) *T {
	i := 0
	for _, st := range p.Steps {
		if st.Kind == kind {
			if i == n {
				return get(st)
			}
			i++
		}
	}
	return nil
}

// nth is which step of its kind sp is.
func nth(steps []templateStep, sp templateStep) int {
	n := 0
	for _, x := range steps[:sp.Idx] {
		if x.Kind == sp.Kind {
			n++
		}
	}
	return n
}

func toolProblem(what string, err error) stepResult {
	return stepResult{state: "failed", detail: what + ": " + shorten(sentence(err.Error()))}
}

func (s *Server) runStep(ctx context.Context, in *Install, ti *templateInstall, ops templateOps, p *templates.Plan, steps []templateStep, sp templateStep) stepResult {
	switch sp.Kind {
	case runCluster:
		return s.stepCluster(ctx, ti, ops, p, sp)
	case runUncluster:
		return s.stepUncluster(ctx, ti, ops, sp)
	case runForget:
		return s.stepForget(ctx, ti, ops)
	}
	key, err := s.installKey(ctx, ti, ops)
	if err != nil {
		return toolProblem("The console could not make a key for the install's steps", err)
	}
	switch sp.Kind {
	case runRepo:
		return s.stepRepo(ctx, ops, key, p, sp)
	case runDeploy:
		d := stepOf(p, templates.StepDeploy, nth(steps, sp), func(st templates.Step) *templates.DeployStep { return st.Deploy })
		if d == nil {
			return stepResult{state: "failed", detail: "The plan has no such deploy step; this is a bug in hatchyard."}
		}
		_, err := ops.CallTool(ctx, key, "argocd.app_create", map[string]any{"name": d.App, "repo_url": d.RepoURL, "path": d.Path, "namespace": d.Namespace, "project": d.Project})
		if err != nil {
			return toolProblem("ArgoCD did not take the application "+d.App, err)
		}
		return stepResult{state: "done", detail: "ArgoCD deploys " + d.App + " from the repository."}
	case runBuild:
		return s.stepBuild(ctx, ops, key, p, steps, sp)
	case runUndeploy:
		for _, st := range p.Steps {
			if st.Kind != templates.StepDeploy {
				continue
			}
			_, err := ops.CallTool(ctx, key, "argocd.app_delete", map[string]any{"name": st.Deploy.App, "cascade": false})
			if err != nil && !strings.Contains(strings.ToLower(err.Error()), "not found") {
				return toolProblem("ArgoCD did not remove the application "+st.Deploy.App, err)
			}
		}
		return stepResult{state: "done", detail: "ArgoCD no longer deploys the install."}
	}
	return stepResult{state: "failed", detail: "The step " + sp.Kind + " is not one this console knows; update the console."}
}

// stepCluster queues the template request once and waits for it.
func (s *Server) stepCluster(ctx context.Context, ti *templateInstall, ops templateOps, p *templates.Plan, sp templateStep) stepResult {
	if sp.Ref == "" {
		w, err := templates.PlanWork(p)
		if err != nil {
			return stepResult{state: "failed", detail: "The plan could not be made ready for the stack: " + sentence(err.Error())}
		}
		q, err := ops.QueueInstall(ctx, gateway.InstallInput{Kind: "template", Action: "add", App: ti.AppID, Template: w, RequestedBy: "console:template"})
		if client.StatusCode(err) == 409 {
			return stepResult{state: "running", detail: "Waiting for another change to this install to finish."}
		}
		if err != nil {
			return toolProblem("The stack did not take the request", err)
		}
		return stepResult{state: "running", detail: "Waiting for the installer on the server to pick it up.", ref: q.ID}
	}
	return s.waitRequest(ctx, ops, sp, "The server could not prepare the install")
}

func (s *Server) waitRequest(ctx context.Context, ops templateOps, sp templateStep, failWhat string) stepResult {
	reqs, err := ops.ListInstalls(ctx, 100)
	if err != nil {
		return stepResult{state: "running", detail: "The stack could not be reached; trying again.", ref: sp.Ref}
	}
	id := strings.TrimPrefix(sp.Ref, "purge:")
	for _, q := range reqs {
		if q.ID != id {
			continue
		}
		switch q.State {
		case "done":
			return stepResult{state: "done", ref: sp.Ref}
		case "failed":
			msg := q.Message
			if i := strings.LastIndex(strings.TrimSpace(msg), "\n"); i >= 0 {
				msg = strings.TrimSpace(msg)[i+1:]
			}
			msg = strings.TrimPrefix(strings.TrimSpace(msg), "hatchyard: ")
			return stepResult{state: "failed", detail: failWhat + ": " + shorten(sentence(msg)), ref: sp.Ref}
		case "running":
			d := "The installer on the server is working on it."
			if q.Progress != "" {
				d = shorten(q.Progress)
			}
			return stepResult{state: "running", detail: d, ref: sp.Ref}
		}
		return stepResult{state: "running", detail: "Waiting for the installer on the server to pick it up.", ref: sp.Ref}
	}
	return stepResult{state: "running", detail: "Waiting for the stack's queue.", ref: sp.Ref}
}

func (s *Server) stepUncluster(ctx context.Context, ti *templateInstall, ops templateOps, sp templateStep) stepResult {
	purge := strings.HasPrefix(sp.Ref, "purge")
	if sp.Ref == "" || sp.Ref == "purge" {
		q, err := ops.QueueInstall(ctx, gateway.InstallInput{Kind: "template", Action: "remove", App: ti.AppID, Purge: purge, RequestedBy: "console:template"})
		if client.StatusCode(err) == 404 {
			return stepResult{state: "done", detail: "The install was not on the stack any more."}
		}
		if client.StatusCode(err) == 409 {
			return stepResult{state: "running", detail: "Waiting for another change to this install to finish.", ref: sp.Ref}
		}
		if err != nil {
			return toolProblem("The stack did not take the request", err)
		}
		ref := q.ID
		if purge {
			ref = "purge:" + q.ID
		}
		return stepResult{state: "running", detail: "Waiting for the installer on the server to pick it up.", ref: ref}
	}
	return s.waitRequest(ctx, ops, sp, "The server could not remove the install")
}

func (s *Server) stepForget(ctx context.Context, ti *templateInstall, ops templateOps) stepResult {
	if err := ops.DeleteApp(ctx, ti.AppID); err != nil && client.StatusCode(err) != 404 {
		return toolProblem("The stack did not forget the install", err)
	}
	creds, err := s.store.AppCreds(ti.TeamID, ti.StackID, ti.AppID)
	if err == nil {
		for _, c := range creds {
			_ = s.vault.ReleaseApp(ctx, ti.TeamID, c.CredentialID, appRef(ti.StackID, ti.AppID))
		}
	}
	_ = s.store.SetAppCreds(ti.TeamID, ti.StackID, ti.AppID, nil)
	_ = s.store.DeleteStackApp(ti.TeamID, ti.StackID, ti.AppID)
	return stepResult{state: "done", detail: "The repository stays in Gitea: it is your code."}
}

// stepRepo creates the repository once and pushes the starter once. The
// ref records how far it got: "created", then the commit.
func (s *Server) stepRepo(ctx context.Context, ops templateOps, key string, p *templates.Plan, sp templateStep) stepResult {
	rs := stepOf(p, templates.StepRepo, 0, func(st templates.Step) *templates.RepoStep { return st.Repo })
	if rs == nil {
		return stepResult{state: "failed", detail: "The plan has no repository step; this is a bug in hatchyard."}
	}
	full := rs.Org + "/" + rs.Name
	if sp.Ref == "" {
		_, err := ops.CallTool(ctx, key, "gitea.create_org_repo", map[string]any{"org": rs.Org,
			"body": map[string]any{"name": rs.Name, "private": true, "auto_init": true, "default_branch": "main"}})
		if err != nil {
			if strings.Contains(strings.ToLower(err.Error()), "already exist") || strings.Contains(err.Error(), "409") {
				return stepResult{state: "failed", detail: "Gitea already has a repository called " + full + " that this install did not make, so it was left alone. Remove the install and choose another name."}
			}
			return toolProblem("Gitea did not create the repository "+full, err)
		}
		sp.Ref = "created"
	}
	if sp.Ref != "created" {
		return stepResult{state: "done", ref: sp.Ref, detail: "The starter code is in " + full + "."}
	}
	files, err := s.starterFiles(p.Template, rs)
	if err != nil {
		return stepResult{state: "failed", ref: sp.Ref, detail: sentence(err.Error())}
	}
	var ops_ []map[string]any
	for _, f := range files {
		op := map[string]any{"operation": "create", "path": f.path, "content": base64.StdEncoding.EncodeToString(f.data)}
		if f.path == "README.md" {
			// Gitea made one; the starter's replaces it.
			cur, err := ops.CallTool(ctx, key, "gitea.repo_get_contents", map[string]any{"owner": rs.Org, "repo": rs.Name, "filepath": "README.md", "ref": "main"})
			if sha, ok := cur["sha"].(string); err == nil && ok {
				op["operation"], op["sha"] = "update", sha
			}
		}
		ops_ = append(ops_, op)
	}
	out, err := ops.CallTool(ctx, key, "gitea.repo_change_files", map[string]any{"owner": rs.Org, "repo": rs.Name,
		"body": map[string]any{"files": ops_, "branch": "main", "message": "Starter code from the " + p.Template + " template"}})
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "already exist") {
			// A turn that pushed but did not record it: read the commit.
			if b, err := ops.CallTool(ctx, key, "gitea.repo_get_branch", map[string]any{"owner": rs.Org, "repo": rs.Name, "branch": "main"}); err == nil {
				if sha := commitOf(b, "id"); sha != "" {
					return stepResult{state: "done", ref: sha, detail: "The starter code is in " + full + "."}
				}
			}
		}
		return stepResult{state: "failed", ref: sp.Ref, detail: "Gitea did not take the starter code: " + shorten(sentence(err.Error()))}
	}
	sha := commitOf(out, "sha")
	if sha == "" {
		return stepResult{state: "failed", ref: sp.Ref, detail: "Gitea took the starter code but did not say which commit it made."}
	}
	return stepResult{state: "done", ref: sha, detail: "The starter code is in " + full + "."}
}

func commitOf(m map[string]any, field string) string {
	c, _ := m["commit"].(map[string]any)
	v, _ := c[field].(string)
	if len(v) != 40 {
		return ""
	}
	for _, r := range v {
		if !strings.ContainsRune("0123456789abcdef", r) {
			return ""
		}
	}
	return v
}

type starterFile struct {
	path string
	data []byte
}

// starterFiles are the template's starter folder plus the deploy/ files
// Hatchyard writes, in path order.
func (s *Server) starterFiles(tmpl string, rs *templates.RepoStep) ([]starterFile, error) {
	byPath := map[string][]byte{}
	total := 0
	root := path.Join(tmpl, rs.Starter)
	err := fs.WalkDir(s.templateFS, root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		data, err := fs.ReadFile(s.templateFS, p)
		if err != nil {
			return err
		}
		total += len(data)
		byPath[strings.TrimPrefix(p, root+"/")] = data
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("the template's starter code could not be read: %v", err)
	}
	for p, c := range rs.Files {
		byPath[p] = []byte(c)
		total += len(c)
	}
	if total > maxStarterBytes {
		return nil, errors.New("the starter code is larger than the console pushes in one go")
	}
	var out []starterFile
	for p, d := range byPath {
		out = append(out, starterFile{p, d})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].path < out[j].path })
	return out, nil
}

// stepBuild starts the first build once, waits for it, then waits for
// ArgoCD to have the new version healthy. The ref is "q:<queue id>", then
// "built".
func (s *Server) stepBuild(ctx context.Context, ops templateOps, key string, p *templates.Plan, steps []templateStep, sp templateStep) stepResult {
	b := stepOf(p, templates.StepBuild, nth(steps, sp), func(st templates.Step) *templates.BuildStep { return st.Build })
	if b == nil {
		return stepResult{state: "failed", detail: "The plan has no such build step; this is a bug in hatchyard."}
	}
	sha := ""
	for _, x := range steps {
		if x.Kind == runRepo {
			sha = x.Ref
		}
	}
	switch {
	case sp.Ref == "":
		out, err := ops.CallTool(ctx, key, "jenkins.build_start", map[string]any{"REPO_FULL_NAME": b.Repo, "SHA": sha, "REF": b.Ref, "APP": b.App})
		if err != nil {
			return toolProblem("Jenkins did not start the build of "+b.Component, err)
		}
		id, ok := out["queue_id"].(float64)
		if !ok || id <= 0 {
			return stepResult{state: "failed", detail: "Jenkins started the build but did not say how to follow it."}
		}
		return stepResult{state: "running", detail: "Building " + b.Component + "…", ref: "q:" + strconv.Itoa(int(id))}
	case strings.HasPrefix(sp.Ref, "q:"):
		id, _ := strconv.Atoi(strings.TrimPrefix(sp.Ref, "q:"))
		out, err := ops.CallTool(ctx, key, "jenkins.build_wait", map[string]any{"queue_id": id, "timeout_seconds": 20})
		if err != nil {
			return stepResult{state: "running", detail: "Building " + b.Component + "… (Jenkins could not be read just now)", ref: sp.Ref}
		}
		if out["state"] != "finished" {
			return stepResult{state: "running", detail: "Building " + b.Component + "…", ref: sp.Ref}
		}
		if r, _ := out["result"].(string); r != "SUCCESS" {
			return stepResult{state: "failed", ref: sp.Ref, detail: "The first build of " + b.Component + " did not pass (" + shorten(strings.ToLower(r)) +
				"). Ask your AI to read the build log with jenkins.build_log and fix it, then try again."}
		}
		return stepResult{state: "running", detail: "Built. Waiting for ArgoCD to run the new version…", ref: "built"}
	}
	d := stepOf(p, templates.StepDeploy, nth(steps, sp), func(st templates.Step) *templates.DeployStep { return st.Deploy })
	if d == nil {
		return stepResult{state: "done", ref: sp.Ref}
	}
	out, err := ops.CallTool(ctx, key, "argocd.deploy_and_wait", map[string]any{"name": d.App, "repo_url": d.RepoURL, "path": d.Path, "namespace": d.Namespace, "timeout_seconds": 20})
	if err != nil {
		return toolProblem("ArgoCD could not run "+b.Component, err)
	}
	if out["state"] != "healthy" {
		return stepResult{state: "running", detail: "Waiting for ArgoCD to run the new version…", ref: sp.Ref}
	}
	return stepResult{state: "done", detail: b.Component + " runs.", ref: sp.Ref}
}
