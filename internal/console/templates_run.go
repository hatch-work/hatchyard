package console

// The template runner: every TemplateTick it moves each running install on
// by the steps that can finish now, and records each step's state in the
// console's database, so a restart carries on where it stopped. Every step
// is safe to run again: a request, repository or deletion already started
// is recorded in the step's ref and waited for, not started twice.
//
// Installs on different stacks move at the same time; the installs of one
// stack take turns, each turn at most templateTurn. A step that runs longer
// than templateStepDeadline, or a run longer than templateRunDeadline,
// stops the install with a plain reason; it can be tried again or removed.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/templates"
)

// TemplateTick is how often the runner moves installs on.
const TemplateTick = 5 * time.Second

const (
	// templateTurn bounds one install's turn.
	templateTurn = 3 * time.Minute
	// templateStepDeadline is the longest one step may run.
	templateStepDeadline = 30 * time.Minute
	// templateRunDeadline is the longest an install (or a remove) may run.
	templateRunDeadline = 2 * time.Hour
	// templateKeyTTL is how long the stack accepts an install's key, even
	// if the console never revokes it.
	templateKeyTTL = 2 * time.Hour
	// templateKeyMargin: a key with less than this left is made again.
	templateKeyMargin = 15 * time.Minute
)

// The install's own key may only do what its steps need: make and fill its
// repository, make its ArgoCD applications and read their state. It gets
// no builds rights: the push starts the build, the step only reads commit
// statuses in Gitea, and builds.start could build and deploy any
// repository. A removing install's key may delete applications and
// nothing else.
var (
	templateInstallGrants = []string{"argocd:deploy", "argocd:read", "gitea:read", "gitea:write"}
	templateRemoveGrants  = []string{"argocd:read"}
)

// removeKeyMark is in the name of a key made for removing.
const removeKeyMark = "-rm-"

var runnerMu sync.Mutex

// stepResult is what one step did this turn.
type stepResult struct {
	state  string // done, running (try again next turn) or failed
	detail string // plain words for the person
	ref    string
}

// AdvanceTemplates moves every running install on, and revokes the keys of
// installs that stopped. The console runs it every TemplateTick.
func (s *Server) AdvanceTemplates(ctx context.Context) {
	runnerMu.Lock()
	defer runnerMu.Unlock()
	list, err := s.store.ActiveTemplateInstalls()
	if err != nil {
		s.log.ErrorContext(ctx, "template installs could not be read", "err", err)
		return
	}
	byStack := map[string][]templateInstall{}
	var order []string
	for _, ti := range list {
		k := ti.StackID + " " + ti.StackURL
		if _, ok := byStack[k]; !ok {
			order = append(order, k)
		}
		byStack[k] = append(byStack[k], ti)
	}
	var wg sync.WaitGroup
	for _, k := range order {
		wg.Add(1)
		go func(group []templateInstall) {
			defer wg.Done()
			for _, ti := range group {
				if ctx.Err() != nil {
					return
				}
				tctx, cancel := context.WithTimeout(ctx, templateTurn)
				s.turnTemplate(tctx, ti)
				cancel()
			}
		}(byStack[k])
	}
	wg.Wait()
}

// templateStack is a connection to the install's stack: the row of the
// person who started it, else another team member's row with the same
// stack id and address whose key opens.
func (s *Server) templateStack(ti templateInstall) (*Install, templateOps, bool) {
	// Requests go to the stack's own pinned address, recorded when the
	// install started, whichever member's row carries the key.
	if in, err := s.store.Install(ti.TeamID, ti.InstallRow); err == nil && in.InstallID == ti.StackID && in.URL == ti.StackURL {
		in.PinIP = ti.StackPin
		if ops, ok := s.templateOpsOf(&in); ok {
			return &in, ops, true
		}
	}
	rows, err := s.store.TeamInstallsAt(ti.TeamID, ti.StackID, ti.StackURL)
	if err != nil {
		return nil, nil, false
	}
	for i := range rows {
		rows[i].PinIP = ti.StackPin
		if ops, ok := s.templateOpsOf(&rows[i]); ok {
			return &rows[i], ops, true
		}
	}
	return nil, nil, false
}

func (s *Server) turnTemplate(ctx context.Context, ti templateInstall) {
	in, ops, ok := s.templateStack(ti)
	if ti.State != "running" && ti.State != "removing" {
		// Stopped or finished, with a key the stack has not revoked yet.
		if ok {
			s.dropKey(ctx, ti, ops)
		}
		return
	}
	if !ok {
		s.stopTemplate(ctx, ti, nil, "No one in your team has this workspace in their console any more, so the install stopped. Add the workspace again, then try again.")
		return
	}
	if !ti.StartedAt.IsZero() && s.now().Sub(ti.StartedAt) > templateRunDeadline {
		s.stopTemplate(ctx, ti, ops, "This did not finish within two hours, so it stopped. Try again from the failed step, or remove the install.")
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
		i := firstUndone(steps)
		if i < 0 {
			s.finishTemplate(ctx, ti, ops)
			return
		}
		sp := steps[i]
		if sp.State == "failed" {
			s.stopTemplate(ctx, ti, ops, sp.Detail)
			return
		}
		if sp.State == "running" && !sp.StartedAt.IsZero() && s.now().Sub(sp.StartedAt) > templateStepDeadline {
			why := "The step “" + sp.Title + "” did not finish within 30 minutes"
			if sp.Detail != "" {
				why += " (last news: " + strings.TrimSuffix(sp.Detail, ".") + ")"
			}
			_ = s.store.SetTemplateStep(ti.ID, ti.State, sp.Idx, "failed", why+".", sp.Ref, s.now())
			s.stopTemplate(ctx, ti, ops, why+". Try again from the failed step, or remove the install.")
			return
		}
		res := s.runStep(ctx, in, &ti, ops, &plan, steps, sp)
		if ctx.Err() != nil && res.state != "done" {
			return
		}
		if err := s.store.SetTemplateStep(ti.ID, ti.State, sp.Idx, res.state, res.detail, res.ref, s.now()); err != nil {
			// Removed or retried meanwhile: the next turn reads it afresh.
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

// firstUndone is the first step not done, or -1.
func firstUndone(steps []templateStep) int {
	for i, sp := range steps {
		if sp.State != "done" {
			return i
		}
	}
	return -1
}

func (s *Server) finishTemplate(ctx context.Context, ti templateInstall, ops templateOps) {
	to, event := "done", "template_install_done"
	if ti.State == "removing" {
		to, event = "removed", "template_install_removed"
	}
	if err := s.store.SetTemplateState(ti.ID, ti.State, to, "", s.now()); err == nil {
		s.audit(ti.AccountID, event, "stack "+ti.StackID+" install "+ti.ID)
	}
	s.dropKey(ctx, ti, ops)
}

// stopTemplate marks the install failed with its plain reason and revokes
// its key; Try again starts from the failed step.
func (s *Server) stopTemplate(ctx context.Context, ti templateInstall, ops templateOps, reason string) {
	if reason == "" {
		reason = "A step failed."
	}
	if err := s.store.SetTemplateState(ti.ID, ti.State, "failed", reason, s.now()); err == nil {
		s.audit(ti.AccountID, "template_install_failed", "stack "+ti.StackID+" install "+ti.ID)
		// Once, as it stops: the customer sees what to do, the log why.
		s.log.WarnContext(ctx, "template install stopped on a failed step", "install_id", ti.InstallRow, "template_install", ti.ID, "reason", reason)
	}
	if ops != nil {
		s.dropKey(ctx, ti, ops)
	}
}

// installKey is the install's own client key, made on first use with the
// grants its state needs, expiring on the stack after templateKeyTTL. A
// key made for installing is revoked before a removing install gets its
// own.
func (s *Server) installKey(ctx context.Context, ti *templateInstall, ops templateOps) (string, error) {
	removing := ti.State == "removing"
	if ti.KeyName != "" {
		// A key near its expiry on the stack (Try again after a revoke that
		// did not get through) is made again rather than used.
		fresh := !ti.KeyAt.IsZero() && s.now().Sub(ti.KeyAt) < templateKeyTTL-templateKeyMargin
		if fresh && removing == strings.Contains(ti.KeyName, removeKeyMark) && strings.Contains(ti.KeyName, keyOwnerMark(ti.AccountID)) {
			if plain, err := s.sealer.Open(templateKeyAAD(ti.ID), ti.KeySealed); err == nil {
				return plain2s(plain), nil
			}
		}
		// The wrong kind, old, or one that cannot be opened: revoked first.
		if err := ops.RevokeKey(ctx, ti.KeyName); err != nil && client.StatusCode(err) != 404 && fresh {
			return "", err
		}
		if err := s.store.SetTemplateKey(ti.ID, "", nil, time.Time{}); err != nil {
			return "", err
		}
		ti.KeyName, ti.KeySealed = "", nil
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
	want, mark := templateInstallGrants, "-"
	if removing {
		want, mark = templateRemoveGrants, removeKeyMark
	}
	var grants []string
	for _, g := range want {
		if have[g] {
			grants = append(grants, g)
		}
	}
	now := s.now()
	name := "tmpl-" + ti.ID[:12] + mark + keyOwnerMark(ti.AccountID)[1:] + newTemplateID()[:6]
	// The key acts for the member who started the install, in request
	// mode: what it changes waits for approval by the team's rules.
	ko, ok := ops.(ownedKeyOps)
	if !ok {
		return "", errors.New("this console can't make a member's key on the workspace; update the console")
	}
	plain, _, err := ko.CreateKeyFor(ctx, name, grants, templateKeyTTL, strconv.FormatInt(ti.AccountID, 10), model.ChangeModeRequest)
	if err != nil {
		return "", err
	}
	sealed, err := s.sealer.Seal(templateKeyAAD(ti.ID), []byte(plain))
	if err == nil {
		err = s.store.SetTemplateKey(ti.ID, name, sealed, now)
	}
	if err != nil {
		_ = ops.RevokeKey(ctx, name)
		return "", err
	}
	ti.KeyName, ti.KeySealed, ti.KeyAt = name, sealed, now
	return plain, nil
}

func plain2s(b []byte) string { return string(b) }

// ownedKeyOps makes a key owned by a member, in a change mode.
type ownedKeyOps interface {
	CreateKeyFor(ctx context.Context, name string, grants []string, ttl time.Duration, owner, mode string) (string, gateway.Key, error)
}

// templateKeyAAD binds a sealed install key to its install.
func templateKeyAAD(id string) string { return "template-key/" + id }

// dropKey revokes the install's key and forgets it. When the stack does
// not answer, the key stays recorded and the next tick tries again (it
// expires on the stack by itself after templateKeyTTL).
func (s *Server) dropKey(ctx context.Context, ti templateInstall, ops templateOps) {
	if ti.KeyName == "" {
		return
	}
	if err := ops.RevokeKey(ctx, ti.KeyName); err != nil && client.StatusCode(err) != 404 {
		s.audit(ti.AccountID, "template_key_revoke_failed", "stack "+ti.StackID+" install "+ti.ID+" key "+ti.KeyName)
		return
	}
	_ = s.store.SetTemplateKey(ti.ID, "", nil, time.Time{})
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
	return stepResult{state: "failed", detail: what + ": " + plainErr(err)}
}

// plainErr is an error from the workspace in plain words, for a step's
// detail (which site admins read): what the gateway answered, but never
// the raw text of a connection error, which names the gateway's address
// and may name an IP.
func plainErr(err error) string {
	msg := err.Error()
	if client.StatusCode(err) == 0 && (strings.Contains(msg, "://") || ipLike.MatchString(msg) || strings.Contains(msg, "could not be reached")) {
		return "the workspace did not answer."
	}
	return shorten(sentence(msg))
}

func (s *Server) runStep(ctx context.Context, in *Install, ti *templateInstall, ops templateOps, p *templates.Plan, steps []templateStep, sp templateStep) stepResult {
	// Every step acts for the run's person; once their access has ended
	// the step stops in plain words and nothing goes out.
	a, err := s.runActing(ti)
	if err != nil {
		return stepResult{state: "failed", ref: sp.Ref, detail: sentence(err.Error())}
	}
	ctx = withRunActing(ctx, a)
	switch sp.Kind {
	case runBlock:
		// The Platform section's request, with the operator key: no tool
		// key is made before the blocks it would grant exist.
		return s.stepBlock(ctx, ops, p, steps, sp)
	case runCluster:
		return s.stepCluster(ctx, ti, ops, p, sp)
	case runUncluster:
		return s.stepUncluster(ctx, ti, ops, sp)
	case runForget:
		return s.stepForget(ctx, ti, ops, steps, sp)
	// An app stack's steps use the stack's install queue and apps with the
	// operator key, as the app pages do: no tool key is made for them.
	case runApp:
		return s.stepApp(ctx, ops, p, steps, sp)
	case runUnapp:
		return s.stepUnapp(ctx, ops, sp)
	case runForgetApps:
		return s.stepForgetApps(ctx, ti, ops, steps)
	}
	key, err := s.installKey(ctx, ti, ops)
	if err != nil {
		return stepResult{state: "running", ref: sp.Ref, detail: "The console could not get a key for the install's steps from the workspace yet; trying again."}
	}
	switch sp.Kind {
	case runRepo:
		return s.stepRepo(ctx, ti, ops, key, p, sp)
	case runDeploy:
		d := stepOf(p, templates.StepDeploy, nth(steps, sp), func(st templates.Step) *templates.DeployStep { return st.Deploy })
		if d == nil {
			return stepResult{state: "failed", detail: "The plan has no such deploy step; this is a bug in hatchyard."}
		}
		// Only a change going live makes the application: the build step
		// asks for it once the code is built (stepBuild).
		return stepResult{state: "done", detail: "The application " + d.App + " is made when its change goes live, once the code is built."}
	case runBuild:
		return s.stepBuild(ctx, ti, ops, key, p, steps, sp)
	case runUndeploy:
		return s.stepUndeploy(ctx, ti, ops, key, p, sp)
	}
	return stepResult{state: "failed", detail: "The step " + sp.Kind + " is not one this console knows; update the console."}
}

// changeDeployOps asks the workspace's change queue for a deploy and reads
// the change: the workspace's client has both.
type changeDeployOps interface {
	RequestDeploy(ctx context.Context, in gateway.ConsoleDeployRequest) (model.ChangeAnswer, error)
	GetChange(ctx context.Context, n int64) (gateway.ChangeView, error)
}

// requestDeploy asks the workspace's change queue for the change that makes
// application d at commit sha, as the person who started the install; the
// next ref ("change:<n>:<sha>") and the words for the person.
func (s *Server) requestDeploy(ctx context.Context, ti *templateInstall, ops templateOps, d *templates.DeployStep, sha, request string) stepResult {
	dep, ok := ops.(changeDeployOps)
	if !ok {
		return stepResult{state: "failed", detail: "This console can't deploy through the workspace's change queue; update the console."}
	}
	acting, err := s.runActing(ti)
	if err != nil {
		return stepResult{state: "failed", detail: sentence(err.Error())}
	}
	// request is the install's cluster request: its change's approval
	// covers this first deploy.
	ans, err := dep.RequestDeploy(ctx, gateway.ConsoleDeployRequest{Acting: acting, Install: ti.ID, Commit: sha, Request: request, Deploy: model.ConsoleDeploy{
		Component: d.Component, App: d.App, RepoURL: d.RepoURL, Path: d.Path, Namespace: d.Namespace, Project: d.Project, SourceRepo: d.SourceRepo}})
	if err != nil {
		r := toolProblem("The workspace did not take the deploy of "+d.App, err)
		r.ref = "deploy:" + sha
		return r
	}
	n := strconv.FormatInt(ans.Change, 10)
	return stepResult{state: "running", ref: "change:" + n + ":" + sha, detail: "Change #" + n + ": " + ans.Words}
}

// clusterRequest is the install's cluster request id, from its step.
func clusterRequest(steps []templateStep) string {
	for _, x := range steps {
		if x.Kind == runCluster {
			return x.Ref
		}
	}
	return ""
}

// followDeploy reads the deploy's change (ref "change:<n>:<sha>"): live
// goes on to wait for ArgoCD to run it (ref "built:<sha>").
func followDeploy(ctx context.Context, ops templateOps, ref string) stepResult {
	dep, ok := ops.(changeDeployOps)
	if !ok {
		return stepResult{state: "failed", ref: ref, detail: "This console can't deploy through the workspace's change queue; update the console."}
	}
	n, sha, _ := strings.Cut(strings.TrimPrefix(ref, "change:"), ":")
	num, _ := strconv.ParseInt(n, 10, 64)
	v, err := dep.GetChange(ctx, num)
	if err != nil {
		return stepResult{state: "running", ref: ref, detail: "The workspace's change queue could not be read just now; trying again."}
	}
	a := model.AnswerOf(v.Change)
	switch {
	case v.Change.State == model.ChangeLive:
		return stepResult{state: "running", ref: "built:" + sha, detail: "Change #" + n + " is live. Waiting for ArgoCD to run the new version…"}
	case v.Change.State.Open():
		return stepResult{state: "running", ref: ref, detail: "Change #" + n + ": " + a.Words}
	}
	return stepResult{state: "failed", ref: ref, detail: "Change #" + n + " didn't go live: " + a.Words + " Try again to ask for a new change."}
}

// stepCluster queues the template request once and waits for it.
func (s *Server) stepCluster(ctx context.Context, ti *templateInstall, ops templateOps, p *templates.Plan, sp templateStep) stepResult {
	if sp.Ref == "" {
		w, err := templates.PlanWork(p)
		if err != nil {
			return stepResult{state: "failed", detail: "The plan could not be made ready for the workspace: " + sentence(err.Error())}
		}
		// As the person: a member who may not install alone gets the
		// request held under a change, and nothing of the install starts
		// (namespace, database and the rest) until it is approved.
		q, err := queueAsMember(ctx, ops, gateway.InstallInput{Kind: "template", Action: "add", App: ti.AppID, Template: w, RequestedBy: "console:template"})
		if client.StatusCode(err) == 409 && strings.Contains(err.Error(), "domain") {
			return toolProblem("The workspace did not take the request", err)
		}
		if client.StatusCode(err) == 409 {
			return stepResult{state: "running", detail: "Waiting for another change to this install to finish."}
		}
		if err != nil {
			return toolProblem("The workspace did not take the request", err)
		}
		return stepResult{state: "running", detail: "Waiting for the workspace's installer to pick it up.", ref: q.ID}
	}
	return s.waitRequest(ctx, ops, sp, "The workspace could not prepare the install")
}

// heldDetail says what a held request waits for: its change, in the
// change queue's words.
func heldDetail(ctx context.Context, ops templateOps, n int64) string {
	num := strconv.FormatInt(n, 10)
	if dep, ok := ops.(changeDeployOps); ok {
		if v, err := dep.GetChange(ctx, n); err == nil {
			return "Change #" + num + ": " + model.AnswerOf(v.Change).Words
		}
	}
	return "Waiting for change #" + num + " to be approved."
}

func (s *Server) waitRequest(ctx context.Context, ops templateOps, sp templateStep, failWhat string) stepResult {
	reqs, err := ops.ListInstalls(ctx, 100)
	if err != nil {
		return stepResult{state: "running", detail: "The workspace could not be reached; trying again.", ref: sp.Ref}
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
		case model.InstallHeld:
			return stepResult{state: "running", detail: heldDetail(ctx, ops, q.ChangeID), ref: sp.Ref}
		case "running":
			d := "The workspace's installer is working on it."
			if q.Progress != "" {
				d = shorten(q.Progress)
			}
			return stepResult{state: "running", detail: d, ref: sp.Ref}
		}
		if q.Progress != "" { // a removal stopping what ArgoCD runs first
			return stepResult{state: "running", detail: shorten(q.Progress), ref: sp.Ref}
		}
		return stepResult{state: "running", detail: "Waiting for the workspace's installer to pick it up.", ref: sp.Ref}
	}
	return stepResult{state: "running", detail: "Waiting for the workspace's queue.", ref: sp.Ref}
}

// stepUndeploy checks the install's ArgoCD applications before the
// removal is asked for. It deletes nothing: the workspace's removal of
// the install (the next step, asked as the person, held for approval by
// the team's rules) removes the applications once it is accepted, before
// it takes the namespace away: with purge by cascade, keeping the data
// only forgotten (what ran is stopped and its volumes kept). Nothing
// stops before the removal is approved.
//
// An application is the install's only when the plan names it and ArgoCD's
// record of it is what the plan's deploy step made (argoAppIs). One that
// only shares a planned name belongs to something else, another install
// that planned the same name: its cascade delete would take down what it
// runs, so it is left alone, a console problem is raised, and the remove
// goes on without it.
func (s *Server) stepUndeploy(ctx context.Context, ti *templateInstall, ops templateOps, key string, p *templates.Plan, sp templateStep) stepResult {
	planned := map[string]*templates.DeployStep{}
	for _, st := range p.Steps {
		if st.Kind == templates.StepDeploy && st.Deploy != nil {
			planned[st.Deploy.App] = st.Deploy
		}
	}
	out, err := ops.CallTool(ctx, key, "argocd.app_list", map[string]any{})
	if err != nil {
		return stepResult{state: "running", ref: sp.Ref, detail: "ArgoCD could not be read just now; trying again."}
	}
	var ours, foreign []string
	items, _ := out["items"].([]any)
	for _, it := range items {
		meta, _ := it.(map[string]any)["metadata"].(map[string]any)
		name, _ := meta["name"].(string)
		d, ok := planned[name]
		if !ok || slices.Contains(ours, name) || slices.Contains(foreign, name) {
			continue
		}
		// The list may leave out the project and the annotations: the
		// application itself is read to tell whose it is.
		cur, err := ops.CallTool(ctx, key, "argocd.app_get", map[string]any{"name": name})
		if toolNotFound(err) {
			continue // gone since the list
		}
		if err != nil {
			return stepResult{state: "running", ref: sp.Ref, detail: "ArgoCD could not be read just now; trying again."}
		}
		if argoAppIs(cur, d) {
			ours = append(ours, name)
		} else {
			foreign = append(foreign, name)
		}
	}
	sort.Strings(foreign)
	for _, n := range foreign {
		s.log.ErrorContext(ctx, "a template remove left an ArgoCD application in place: it is not the install's",
			"template_install", ti.ID, "install_id", ti.InstallRow, "argocd_app", n)
		s.raiseProblem(ctx, "template-app-not-ours:"+ti.ID+":"+n, problemTemplateAppNotOurs, ti.TeamID,
			"Removing the install "+ti.Name+" left the ArgoCD application "+n+" in place: its project, destination, repository or source repository is not what the install made, so it belongs to something else. Check whose it is by hand.")
	}
	detail := "ArgoCD no longer deploys the install, and what it ran has stopped."
	if len(ours) > 0 {
		detail = "The removal stops what ArgoCD deploys for the install (" + strings.Join(ours, ", ") + ") once it goes live."
	}
	if len(foreign) > 0 {
		detail += " " + foreignAppLeft
	}
	return stepResult{state: "done", ref: sp.Ref, detail: detail}
}

// foreignAppLeft is what the person reads when a remove left an ArgoCD
// application in place because it is not the install's.
const foreignAppLeft = "One part of this app was left in place because it doesn't belong to it; the Hatchyard team has been told."

// toolNotFound reports whether a workspace tool answered 404 (the gateway
// passes an upstream refusal on as "the tool answered with status 404").
func toolNotFound(err error) bool {
	return err != nil && strings.Contains(err.Error(), "answered with status 404")
}

// argoSourceRepoAnnotation marks an ArgoCD application as a Gitea
// repository's (argocd.AnnotationSourceRepo).
const argoSourceRepoAnnotation = "hatchyard.dev/source-repo"

// argoAppIs reports whether app, as argocd.app_get answers it, is the one
// the deploy step d makes: the same project, destination namespace,
// repository and source repository. It mirrors the gateway's own check,
// argoAppIs in internal/gateway/templates_run.go (unexported there); keep
// the two the same.
func argoAppIs(app map[string]any, d *templates.DeployStep) bool {
	if d == nil || d.Project == "" || d.Namespace == "" {
		return false
	}
	meta, _ := app["metadata"].(map[string]any)
	notes, _ := meta["annotations"].(map[string]any)
	spec, _ := app["spec"].(map[string]any)
	dest, _ := spec["destination"].(map[string]any)
	src, _ := spec["source"].(map[string]any)
	project, _ := spec["project"].(string)
	ns, _ := dest["namespace"].(string)
	repoURL, _ := src["repoURL"].(string)
	sourceRepo, _ := notes[argoSourceRepoAnnotation].(string)
	return project == d.Project && ns == d.Namespace && repoURL == d.RepoURL && sourceRepo == d.SourceRepo
}

func (s *Server) stepUncluster(ctx context.Context, ti *templateInstall, ops templateOps, sp templateStep) stepResult {
	purge := strings.HasPrefix(sp.Ref, "purge")
	if sp.Ref == "" || sp.Ref == "purge" {
		q, err := queueAsMember(ctx, ops, gateway.InstallInput{Kind: "template", Action: "remove", App: ti.AppID, Purge: purge, RequestedBy: "console:template"})
		if client.StatusCode(err) == 404 {
			return stepResult{state: "done", detail: "The install was not in the workspace any more."}
		}
		if client.StatusCode(err) == 409 {
			return stepResult{state: "running", detail: "Waiting for another change to this install to finish.", ref: sp.Ref}
		}
		if err != nil {
			return toolProblem("The workspace did not take the request", err)
		}
		ref := q.ID
		if purge {
			ref = "purge:" + q.ID
		}
		return stepResult{state: "running", detail: "Waiting for the workspace's installer to pick it up.", ref: ref}
	}
	return s.waitRequest(ctx, ops, sp, "The workspace could not remove the install")
}

// stepForget drops the install's credentials and the team's record of it.
// After a remove that kept the data, the stack keeps its own record of
// the install, which holds the kept data, until it is purged.
//
// A forget the workspace holds under a change (ref "forget:<n>") keeps
// the console's record until that change goes live.
func (s *Server) stepForget(ctx context.Context, ti *templateInstall, ops templateOps, steps []templateStep, sp templateStep) stepResult {
	purged := false
	for _, x := range steps {
		if x.Kind == runUncluster && strings.HasPrefix(x.Ref, "purge") {
			purged = true
		}
	}
	if runActingOf(ctx) == nil {
		return stepResult{state: "failed", detail: sentence(errNoRunMember.Error())}
	}
	kept := false
	if n, ok := strings.CutPrefix(sp.Ref, "forget:"); ok {
		if r, done := s.forgetChange(ctx, ops, n, sp.Ref); !done {
			return r
		}
	} else if held, err := deleteAsMember(ctx, ops, ti.AppID); err != nil && client.StatusCode(err) != 404 {
		if purged || client.StatusCode(err) != 409 {
			return toolProblem("The workspace did not forget the install", err)
		}
		kept = true // the stack keeps the record of the kept data
	} else if held != 0 {
		return stepResult{state: "running", ref: "forget:" + strconv.FormatInt(held, 10),
			detail: "Waiting for change #" + strconv.FormatInt(held, 10) + " to forget the install; the console keeps its record until then."}
	}
	creds, err := s.store.AppCreds(ti.TeamID, ti.StackID, ti.AppID)
	if err == nil {
		for _, c := range creds {
			_ = s.vault.ReleaseApp(ctx, ti.TeamID, c.CredentialID, appRef(ti.StackID, ti.AppID))
		}
	}
	_ = s.store.SetAppCreds(ti.TeamID, ti.StackID, ti.AppID, nil)
	if !kept {
		_ = s.store.DeleteStackApp(ti.TeamID, ti.StackID, ti.AppID)
	}
	if kept {
		return stepResult{state: "done", detail: "Removed. Kept: its data in the workspace until you delete it (from the app's page in this workspace), and its repository in Gitea, which is your code."}
	}
	if purged {
		return stepResult{state: "done", detail: "Removed with its data. Kept: its repository in Gitea, which is your code."}
	}
	return stepResult{state: "done", detail: "Removed. Kept: its repository in Gitea, which is your code."}
}

// forgetChange follows the change a held forget waits for (n): done once
// it is live; until then the step keeps waiting, and a change that ended
// otherwise stops it with its reason.
func (s *Server) forgetChange(ctx context.Context, ops templateOps, n, ref string) (stepResult, bool) {
	num, err := strconv.ParseInt(n, 10, 64)
	dep, ok := ops.(changeDeployOps)
	if err != nil || !ok {
		return stepResult{state: "failed", ref: ref, detail: "The forget's change could not be followed; update the console."}, false
	}
	v, err := dep.GetChange(ctx, num)
	if err != nil {
		return stepResult{state: "running", ref: ref, detail: "Waiting for change #" + n + " to forget the install."}, false
	}
	switch {
	case v.Change.State == model.ChangeLive:
		return stepResult{}, true
	case v.Change.State.Open():
		return stepResult{state: "running", ref: ref, detail: "Waiting for change #" + n + " to forget the install: " + model.AnswerOf(v.Change).Words}, false
	}
	return stepResult{state: "failed", ref: ref, detail: "Change #" + n + " did not go live, so the install was not forgotten: " + sentence(v.Change.StateReason)}, false
}

// repoMarker is in the description of a repository an install made, so a
// retry knows the repository is its own.
func repoMarker(ti *templateInstall) string { return "hatchyard-install:" + ti.ID[:16] }

// stepRepo creates the repository once and pushes the starter once. The
// ref records how far it got: "created" (written as soon as the repository
// exists), then the starter commit.
func (s *Server) stepRepo(ctx context.Context, ti *templateInstall, ops templateOps, key string, p *templates.Plan, sp templateStep) stepResult {
	rs := stepOf(p, templates.StepRepo, 0, func(st templates.Step) *templates.RepoStep { return st.Repo })
	if rs == nil {
		return stepResult{state: "failed", detail: "The plan has no repository step; this is a bug in hatchyard."}
	}
	full := rs.Org + "/" + rs.Name
	if sp.Ref == "" {
		_, err := ops.CallTool(ctx, key, "gitea.create_org_repo", map[string]any{"org": rs.Org,
			"body": map[string]any{"name": rs.Name, "private": true, "auto_init": true, "default_branch": "main",
				"description": "Starter code of the " + p.Template + " template (" + repoMarker(ti) + ")"}})
		if err != nil {
			// Made by an earlier turn of this install that did not record it?
			cur, gerr := ops.CallTool(ctx, key, "gitea.repo_get", map[string]any{"owner": rs.Org, "repo": rs.Name})
			if desc, _ := cur["description"].(string); gerr != nil || !strings.Contains(desc, repoMarker(ti)) {
				if gerr == nil {
					return stepResult{state: "failed", detail: "Gitea already has a repository called " + full + " that this install did not make, so it was left alone. Remove the install and choose another name."}
				}
				return toolProblem("Gitea did not create the repository "+full, err)
			}
		}
		sp.Ref = "created"
		if err := s.store.SetTemplateStep(ti.ID, ti.State, sp.Idx, "running", "Created "+full+".", sp.Ref, s.now()); err != nil {
			return stepResult{state: "running", ref: sp.Ref}
		}
	}
	if sp.Ref != "created" {
		return stepResult{state: "done", ref: sp.Ref, detail: "The starter code is in " + full + "."}
	}
	message := "Starter code from the " + p.Template + " template"
	// Pushed by an earlier turn that did not record it: the branch's head is
	// the starter commit.
	if b, err := ops.CallTool(ctx, key, "gitea.repo_get_branch", map[string]any{"owner": rs.Org, "repo": rs.Name, "branch": "main"}); err == nil {
		c, _ := b["commit"].(map[string]any)
		if msg, _ := c["message"].(string); strings.HasPrefix(strings.TrimSpace(msg), message) {
			if sha := commitOf(b, "id"); sha != "" {
				return stepResult{state: "done", ref: sha, detail: "The starter code is in " + full + "."}
			}
		}
	}
	files, err := templates.StarterFiles(s.templateFS, p.Template, rs)
	if err != nil {
		return stepResult{state: "failed", ref: sp.Ref, detail: sentence(err.Error())}
	}
	var changes []map[string]any
	for _, f := range files {
		op := map[string]any{"operation": "create", "path": f.Path, "content": base64.StdEncoding.EncodeToString(f.Data)}
		if f.Path == "README.md" {
			// Gitea made one; the starter's replaces it.
			cur, err := ops.CallTool(ctx, key, "gitea.repo_get_contents", map[string]any{"owner": rs.Org, "repo": rs.Name, "filepath": "README.md", "ref": "main"})
			if sha, ok := cur["sha"].(string); err == nil && ok {
				op["operation"], op["sha"] = "update", sha
			}
		}
		changes = append(changes, op)
	}
	out, err := ops.CallTool(ctx, key, "gitea.repo_change_files", map[string]any{"owner": rs.Org, "repo": rs.Name,
		"body": map[string]any{"files": changes, "branch": "main", "message": message}})
	if err != nil {
		return stepResult{state: "failed", ref: sp.Ref, detail: "Gitea did not take the starter code: " + plainErr(err)}
	}
	sha := commitOf(out, "sha")
	if sha == "" {
		return stepResult{state: "failed", ref: sp.Ref, detail: "Gitea took the starter code but did not say which commit it made."}
	}
	return stepResult{state: "done", ref: sha, detail: "The starter code is in " + full + "; its push started the build."}
}

func commitOf(m map[string]any, field string) string {
	c, _ := m["commit"].(map[string]any)
	v, _ := c[field].(string)
	if !isSHA(v) {
		return ""
	}
	return v
}

func isSHA(v string) bool {
	if len(v) != 40 {
		return false
	}
	for _, r := range v {
		if !strings.ContainsRune("0123456789abcdef", r) {
			return false
		}
	}
	return true
}

// statusOf is one commit status context's state and description.
func statusOf(out map[string]any, context string) (string, string) {
	list, _ := out["statuses"].([]any)
	for _, x := range list {
		st, _ := x.(map[string]any)
		if c, _ := st["context"].(string); c == context {
			state, _ := st["status"].(string)
			if state == "" {
				state, _ = st["state"].(string)
			}
			desc, _ := st["description"].(string)
			return state, desc
		}
	}
	return "", ""
}

// stepBuild follows the build the push started: no build is started here.
// It reads the head commit of main once (ref "sha:<commit>"), so a retry
// after a fix follows the newest push; waits for that commit's build
// status in Gitea, hatchyard/build-<component> where the build queue sets
// one per component, else hatchyard/build; then asks the change queue for
// the change that makes the application (ref "change:<n>:<commit>",
// "deploy:<commit>" while asking failed) and waits for it to go live by
// the team's rules; then (ref "built:<commit>") for the ArgoCD application
// to run that commit (hatchyard.dev/deployed-sha) Healthy and Synced. A failed hatchyard/audit (set where Jenkins audits
// the code) stops it too; the step never waits for one.
func (s *Server) stepBuild(ctx context.Context, ti *templateInstall, ops templateOps, key string, p *templates.Plan, steps []templateStep, sp templateStep) stepResult {
	b := stepOf(p, templates.StepBuild, nth(steps, sp), func(st templates.Step) *templates.BuildStep { return st.Build })
	d := stepOf(p, templates.StepDeploy, nth(steps, sp), func(st templates.Step) *templates.DeployStep { return st.Deploy })
	if b == nil || d == nil {
		return stepResult{state: "failed", detail: "The plan has no such build step; this is a bug in hatchyard."}
	}
	owner, repo, _ := strings.Cut(b.Repo, "/")
	switch {
	case sp.Ref == "":
		br, err := ops.CallTool(ctx, key, "gitea.repo_get_branch", map[string]any{"owner": owner, "repo": repo, "branch": "main"})
		sha := commitOf(br, "id")
		if err != nil || sha == "" {
			return stepResult{state: "running", detail: "Gitea could not be read just now; trying again."}
		}
		return stepResult{state: "running", detail: "Waiting for the build to start…", ref: "sha:" + sha}
	case strings.HasPrefix(sp.Ref, "sha:"):
		sha := strings.TrimPrefix(sp.Ref, "sha:")
		out, err := ops.CallTool(ctx, key, "gitea.repo_get_combined_status_by_ref", map[string]any{"owner": owner, "repo": repo, "ref": sha})
		if err != nil {
			return stepResult{state: "running", ref: sp.Ref, detail: "Gitea could not be read just now; trying again."}
		}
		audit, auditWhy := statusOf(out, "hatchyard/audit")
		build, buildWhy := statusOf(out, "hatchyard/build-"+b.Component)
		if build == "" {
			build, buildWhy = statusOf(out, "hatchyard/build")
		}
		switch {
		case audit == "failure" || audit == "error":
			return stepResult{state: "failed", ref: sp.Ref, detail: "The security check of the code stopped this deploy (" + shorten(strings.TrimSuffix(auditWhy, ".")) +
				"). Your AI can read the report with scans.latest. Push a new commit when you are ready, then try again."}
		case build == "failure" || build == "error":
			// builds.list and builds.log cover both the build queue's builds
			// and Jenkins push builds (negative ids).
			tools := "find the build with builds.list and read its log with builds.log"
			return stepResult{state: "failed", ref: sp.Ref, detail: "The build of " + b.Repo + " did not pass (" + shorten(strings.TrimSuffix(buildWhy, ".")) +
				"). Ask your AI to " + tools + ", fix it and push, then try again."}
		case build == "success":
			// Built and scanned: what runs moves only through its change.
			return s.requestDeploy(ctx, ti, ops, d, sha, clusterRequest(steps))
		case build != "":
			return stepResult{state: "running", ref: sp.Ref, detail: "Building, scanning and releasing…"}
		}
		return stepResult{state: "running", ref: sp.Ref, detail: "Waiting for the build to start…"}
	case strings.HasPrefix(sp.Ref, "deploy:"):
		return s.requestDeploy(ctx, ti, ops, d, strings.TrimPrefix(sp.Ref, "deploy:"), clusterRequest(steps))
	case strings.HasPrefix(sp.Ref, "change:"):
		return followDeploy(ctx, ops, sp.Ref)
	case strings.HasPrefix(sp.Ref, "built:"):
		sha := strings.TrimPrefix(sp.Ref, "built:")
		out, err := ops.CallTool(ctx, key, "argocd.app_get", map[string]any{"name": d.App})
		if err != nil {
			return stepResult{state: "running", ref: sp.Ref, detail: "ArgoCD could not be read just now; trying again."}
		}
		meta, _ := out["metadata"].(map[string]any)
		notes, _ := meta["annotations"].(map[string]any)
		status, _ := out["status"].(map[string]any)
		health, _ := status["health"].(map[string]any)
		syncSt, _ := status["sync"].(map[string]any)
		h, _ := health["status"].(string)
		sy, _ := syncSt["status"].(string)
		deployed, _ := notes["hatchyard.dev/deployed-sha"].(string)
		if deployed != "" && h == "Healthy" && sy == "Synced" && (deployed == sha || descendsFrom(ctx, ops, key, owner, repo, deployed, sha)) {
			// The starter, or a commit pushed on top of it since.
			return stepResult{state: "done", ref: sp.Ref, detail: b.Component + " runs."}
		}
		detail := "Waiting for ArgoCD to run the new version…"
		if h == "Degraded" {
			detail = "ArgoCD reports " + b.Component + " as not healthy yet; waiting. Ask your AI to look with argocd.app_get if this stays."
		}
		return stepResult{state: "running", ref: sp.Ref, detail: detail}
	}
	return stepResult{state: "running", detail: "Waiting for the build to start…"}
}

// descendsFrom reports whether ancestor is among the last 50 commits of
// commit's history in Gitea: someone pushed on top of the starter while
// the install waited, and the pipeline deployed that instead.
func descendsFrom(ctx context.Context, ops templateOps, key, owner, repo, commit, ancestor string) bool {
	out, err := ops.CallTool(ctx, key, "gitea.repo_get_all_commits", map[string]any{"owner": owner, "repo": repo, "sha": commit, "limit": 50})
	if err != nil {
		return false
	}
	items, _ := out["items"].([]any)
	for _, it := range items {
		if c, _ := it.(map[string]any); c != nil && c["sha"] == ancestor {
			return true
		}
	}
	return false
}
