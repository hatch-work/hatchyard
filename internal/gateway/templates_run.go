package gateway

// Template installs and removes an AI asks for (templates.install, and
// apps.remove of a template install; templates_mcp.go). A person's
// install from the console is run by the console (console/templates_run.go);
// these are run here, with the same steps and the same tools:
//
//   - install: the repository in Gitea with the starter code
//     (gitea.create_org_repo and gitea.repo_change_files; or, for a
//     repository the team brought, gitea.repo_migrate and the build files
//     it lacks, templates_import.go), whose push starts the build; each
//     first build is followed until it is built and scanned; then the
//     install waits for its change (run.Change, opened when the install was
//     asked for) to go live; then the {kind: template} request with the
//     plan's cluster work (the namespace, its limits and network rules, the
//     AppProject, the recipe parts and the hosts), which the agent on the
//     box runs; then each ArgoCD application (argocd.app_create, pinned to
//     the built commit and its images by digest: the release's own call);
//     then each is followed until it runs, Healthy and Synced.
//   - remove: the remove waits for its change; then the {kind: template}
//     remove request, with purge or not. Once it is accepted the gateway
//     removes the install's ArgoCD applications (clearRemoval: with purge
//     by cascade, waited for; keeping the data they are only forgotten)
//     before an agent is handed it, so its project and namespace go only
//     after them; then a purged install's record is forgotten. A remove
//     that keeps the data leaves the record, which holds the kept data.
//
// The run is kept in the gateway's store (template_runs), step by step,
// so a restart carries on where it stopped; every step is safe to run
// again: a request, a repository or a delete already started is in the
// step's ref and waited for, not started twice. The tools are called
// in-process, as the key that asked, and audited as its calls.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
	"github.com/hatch-work/hatchyard/internal/obs"
	"github.com/hatch-work/hatchyard/internal/templates"
	templatesfs "github.com/hatch-work/hatchyard/templates"
)

const (
	// templateRunTick is how often the runner moves runs on.
	templateRunTick = 5 * time.Second
	// templateStepDeadline is the longest one step may run, and
	// templateRunDeadline the longest a whole run may: past either the
	// run stops with a plain reason, and may be tried again.
	templateStepDeadline = 30 * time.Minute
	templateRunDeadline  = 2 * time.Hour
	// maxStepsPerTurn bounds the steps one run takes in one tick.
	maxStepsPerTurn = 20
)

// The run's and its steps' states.
const (
	runWaiting = "waiting"
	runRunning = "running"
	runDone    = "done"
	runFailed  = "failed"
)

// The runs' actions (templateRun.Action).
const (
	runInstall = "install"
	runRemove  = "remove"
)

// The steps (templateStep.Kind).
const (
	stepCluster   = "cluster"
	stepDeploy    = "deploy"
	stepRepo      = "repo"
	stepBuild     = "build"
	stepUndeploy  = "undeploy"
	stepUncluster = "uncluster"
	stepForget    = "forget"
	// stepAwait waits for the run's change to go live; stepLive follows
	// one ArgoCD application until it runs.
	stepAwait = "await"
	stepLive  = "live"
)

// templateRun is one install or remove of a template install, run by the
// gateway.
type templateRun struct {
	App    string `json:"app"`
	Key    string `json:"key"`    // the key that asked; its calls carry its name
	Action string `json:"action"` // install or remove
	Purge  bool   `json:"purge,omitempty"`
	// Plan is the install's plan; a remove of an install the console made
	// has none, and goes by the install's namespace.
	Plan  *templates.Plan `json:"plan,omitempty"`
	Steps []templateStep  `json:"steps"`
	// Change is the change the run waits for (stepAwait); 0 for a run
	// from before the change queue.
	Change int64 `json:"change,omitempty"`
	// Actor and Client are who asked for the run: its in-process calls
	// (builds.start, the commits) act as them, never as the operator.
	Actor  *model.ChangeActor `json:"actor,omitempty"`
	Client string             `json:"client,omitempty"`
	State  string             `json:"state"`
	// Detail is the run's news in plain words a customer reads; Next,
	// on a run that stopped, is what the AI does about it (which tools,
	// what to fix, which tool to call again). Runs saved before Next
	// existed have it all in Detail.
	Detail  string    `json:"detail,omitempty"`
	Next    string    `json:"next,omitempty"`
	Started time.Time `json:"started"`
	Updated time.Time `json:"updated"`
}

// templateStep is one step of a run.
type templateStep struct {
	Kind string `json:"kind"`
	// N is which step of its kind it is (an install builds one
	// application per built component).
	N       int       `json:"n,omitempty"`
	Title   string    `json:"title"`
	State   string    `json:"state"`
	Ref     string    `json:"ref,omitempty"`
	Detail  string    `json:"detail,omitempty"`
	Next    string    `json:"next,omitempty"`
	Started time.Time `json:"started,omitzero"`
}

// templateRunState is the runner's: one tick at a time, and a nudge to
// run now.
type templateRunState struct {
	mu       sync.Mutex
	kickOnce sync.Once
	kick     chan struct{}
}

func (s *templateRunState) kicks() chan struct{} {
	s.kickOnce.Do(func() { s.kick = make(chan struct{}, 1) })
	return s.kick
}

// kickTemplates asks the runner to move runs on now.
func (g *Gateway) kickTemplates() {
	select {
	case g.tmplRuns.kicks() <- struct{}{}:
	default:
	}
}

// RunTemplates moves template runs on every tick, and when one is asked
// for, until ctx ends.
func (g *Gateway) RunTemplates(ctx context.Context) {
	t := time.NewTicker(templateRunTick)
	defer t.Stop()
	for {
		g.TemplateTick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-g.tmplRuns.kicks():
		}
	}
}

// TemplateTick moves every running run on by the steps that can finish
// now. RunTemplates calls it; tests call it directly.
func (g *Gateway) TemplateTick(ctx context.Context) {
	// Upload sessions idle too long end here too, as well as on any call.
	g.SweepUploadSessions()
	g.tmplRuns.mu.Lock()
	defer g.tmplRuns.mu.Unlock()
	all, err := g.store.TemplateRuns()
	if err != nil {
		g.templateLog().ErrorContext(ctx, "template runs: the runs could not be read", "err", err.Error())
		return
	}
	for id, j := range all {
		if ctx.Err() != nil {
			return
		}
		var run templateRun
		if err := json.Unmarshal([]byte(j), &run); err != nil {
			g.templateLog().ErrorContext(ctx, "template runs: a run could not be read", "app", id, "err", err.Error())
			continue
		}
		if run.State != runRunning {
			continue
		}
		obs.Safely(ctx, "a template run", func() { g.turnTemplate(ctx, &run) })
	}
}

func (g *Gateway) templateLog() *slog.Logger {
	return slog.Default().With("kind", "template_run", "install", g.installID)
}

// turnTemplate moves one run on, step by step, and saves it after each.
func (g *Gateway) turnTemplate(ctx context.Context, run *templateRun) {
	ctx = runCaller(ctx, run)
	now := g.now().UTC()
	if now.Sub(run.Started) > templateRunDeadline {
		g.stopRun(ctx, run, "This did not finish within two hours, so it stopped.", callAgain(run)+" to try again from the failed step.")
		return
	}
	for range maxStepsPerTurn {
		i := slices.IndexFunc(run.Steps, func(s templateStep) bool { return s.State != runDone })
		if i < 0 {
			g.finishRun(ctx, run)
			return
		}
		sp := &run.Steps[i]
		if sp.State == runFailed {
			g.stopRun(ctx, run, sp.Detail, sp.Next)
			return
		}
		if sp.State == runWaiting {
			sp.State, sp.Started = runRunning, now
		}
		if !sp.Started.IsZero() && now.Sub(sp.Started) > templateStepDeadline {
			why := "The step “" + sp.Title + "” did not finish within 30 minutes"
			if sp.Detail != "" {
				why += " (last news: " + strings.TrimSuffix(sp.Detail, ".") + ")"
			}
			sp.State, sp.Detail, sp.Next = runFailed, why+".", callAgain(run)+" to try again from this step."
			g.stopRun(ctx, run, sp.Detail, sp.Next)
			return
		}
		res := g.runTemplateStep(ctx, run, sp)
		if res.forgotten {
			g.audit(ctx, run.Key, "templates.remove", fmt.Sprintf(`{"app":%q,"state":"done"}`, run.App), StatusOK, "")
			return
		}
		if ctx.Err() != nil && res.state != runDone {
			return
		}
		sp.State, sp.Detail, sp.Next, sp.Ref = res.state, res.detail, res.next, res.ref
		run.Detail, run.Next = res.detail, res.next
		if err := g.saveRun(run); err != nil {
			g.templateLog().ErrorContext(ctx, "template runs: a run could not be saved; it is tried again next tick", "app", run.App, "err", err.Error())
			return
		}
		switch res.state {
		case runFailed:
			g.stopRun(ctx, run, res.detail, res.next)
			return
		case runRunning:
			return
		}
	}
}

// callAgain is the start of the AI's next step for a run that it carries
// on by calling the tool that started it again: templates.install for an
// install, apps.remove for a remove.
func callAgain(run *templateRun) string {
	if run.Action == runRemove {
		return "Call apps.remove again"
	}
	return "Call " + TemplatesInstallTool + " again with the same name"
}

// runResult is what one step did this turn. detail is in plain words a
// customer reads (apps.get shows it as the app's message): what happened
// and why, never a tool name. next, on a failed step, is what the AI does
// about it: the tools to use, what to fix, the tool to call again; empty
// when there is nothing for it to say.
type runResult struct {
	state, detail, next, ref string
	// forgotten says the step forgot the install's record and its run:
	// there is nothing left to save.
	forgotten bool
}

func (g *Gateway) runTemplateStep(ctx context.Context, run *templateRun, sp *templateStep) runResult {
	switch sp.Kind {
	case stepCluster:
		return g.stepClusterWork(ctx, run, sp)
	case stepDeploy:
		return g.stepArgoApp(ctx, run, sp)
	case stepRepo:
		return g.stepStarterRepo(ctx, run, sp)
	case stepBuild:
		return g.stepFirstBuild(ctx, run, sp)
	case stepUndeploy:
		return g.stepUndeployArgo(ctx, run, sp)
	case stepUncluster:
		return g.stepRemoveWork(ctx, run, sp)
	case stepForget:
		return g.stepForgetRecord(ctx, run, sp)
	case stepAwait:
		return g.stepAwaitChange(ctx, run, sp)
	case stepLive:
		return g.stepAppLive(ctx, run, sp)
	}
	return runResult{state: runFailed, detail: "The step " + sp.Kind + " is not one this gateway knows; this is a bug in hatchyard."}
}

// saveRun writes the run.
func (g *Gateway) saveRun(run *templateRun) error {
	run.Updated = g.now().UTC()
	b, err := json.Marshal(run)
	if err != nil {
		return err
	}
	return g.store.SaveTemplateRun(run.App, string(b), run.Updated)
}

// loadRun reads the run of the template install id, or nil when it has
// none.
func (g *Gateway) loadRun(id string) (*templateRun, error) {
	j, err := g.store.TemplateRun(id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var run templateRun
	if err := json.Unmarshal([]byte(j), &run); err != nil {
		return nil, err
	}
	return &run, nil
}

func (g *Gateway) finishRun(ctx context.Context, run *templateRun) {
	run.State, run.Next = runDone, ""
	if run.Action == runInstall && run.Plan != nil && run.Plan.Done != "" {
		run.Detail = run.Plan.Done
	}
	if err := g.saveRun(run); err != nil {
		g.templateLog().ErrorContext(ctx, "template runs: a finished run could not be saved", "app", run.App, "err", err.Error())
		return
	}
	g.audit(ctx, run.Key, "templates."+run.Action, fmt.Sprintf(`{"app":%q,"state":"done"}`, run.App), StatusOK, "")
}

// stopRun marks the run failed with its plain reason, for the customer,
// and next, what the AI does about it. The same tool called again tries
// again from the failed step.
func (g *Gateway) stopRun(ctx context.Context, run *templateRun, reason, next string) {
	if reason == "" {
		reason = "A step failed."
	}
	run.State, run.Detail, run.Next = runFailed, reason, next
	if err := g.saveRun(run); err != nil {
		g.templateLog().ErrorContext(ctx, "template runs: a stopped run could not be saved", "app", run.App, "err", err.Error())
		return
	}
	g.audit(ctx, run.Key, "templates."+run.Action, fmt.Sprintf(`{"app":%q,"state":"failed"}`, run.App), StatusRefused, withNext(reason, next))
	g.templateLog().WarnContext(ctx, "template runs: a template run stopped on a failed step", "app", run.App, "action", run.Action, "reason", reason, "next", next)
}

// retryRun starts a failed run again from its failed step.
func (g *Gateway) retryRun(run *templateRun) error {
	for i := range run.Steps {
		sp := &run.Steps[i]
		if sp.State != runFailed {
			continue
		}
		sp.State, sp.Started, sp.Next = runWaiting, time.Time{}, ""
		// A request that failed is queued again, and a build is followed
		// from the newest push (the fix); a repository that was made
		// carries on from its ref.
		switch {
		case sp.Kind == stepRepo:
		case sp.Kind == stepUncluster && run.Purge:
			sp.Ref = "purge"
		default:
			sp.Ref = ""
		}
	}
	run.State, run.Detail, run.Next, run.Started = runRunning, "", "", g.now().UTC()
	return g.saveRun(run)
}

// notThereError is a tool's answer that what it was asked about does not
// exist: the HTTP API behind it answered 404 (argocd.app_get of an
// application ArgoCD does not have).
type notThereError struct{ msg string }

func (e *notThereError) Error() string { return e.msg }

// isNotThere reports whether err is runTool's answer that the thing asked
// about does not exist.
func isNotThere(err error) bool {
	var nt *notThereError
	return errors.As(err, &nt)
}

// toolStatusError is a tool's answer that the API behind it refused the
// call with an HTTP status other than 404.
type toolStatusError struct {
	status int
	msg    string
}

func (e *toolStatusError) Error() string { return e.msg }

// toolStatus is the HTTP status the API behind a tool refused a call with,
// or 0 when the call failed some other way.
func toolStatus(err error) int {
	var se *toolStatusError
	if errors.As(err, &se) {
		return se.status
	}
	if isNotThere(err) {
		return http.StatusNotFound
	}
	return 0
}

// httpKind reports whether t passes an HTTP API's answer on as it is
// (upstream kind http): its answer is {"status": <code>, "body": ...}.
func httpKind(t Tool) bool {
	if t.Handler != nil {
		return false
	}
	var head upstreamHead
	return json.Unmarshal(t.Upstream, &head) == nil && head.Kind == "http"
}

// httpToolBody is the body of an http-kind tool's answer (upstream.go
// wraps it as {"status": <code>, "body": <the answer>}). A status outside
// 2xx is an error, a 404 a notThereError.
func httpToolBody(name string, out json.RawMessage) (json.RawMessage, error) {
	var w struct {
		Status *int            `json:"status"`
		Body   json.RawMessage `json:"body"`
	}
	if err := json.Unmarshal(out, &w); err != nil || w.Status == nil {
		return nil, fmt.Errorf("the tool %s answered without the status of its request; this is a bug in hatchyard", name)
	}
	switch {
	case *w.Status == http.StatusNotFound:
		return nil, &notThereError{msg: fmt.Sprintf("the tool %s found nothing by that name (HTTP 404)", name)}
	case *w.Status < 200 || *w.Status > 299:
		return nil, &toolStatusError{status: *w.Status, msg: fmt.Sprintf("the tool %s was refused (HTTP %d)", name, *w.Status)}
	}
	return w.Body, nil
}

// runTool runs a registered tool in-process as the key named keyName,
// audited as its call, and returns its answer as an object: a list comes
// as {"items": [...]}, and an http-kind tool's answer is its body, as the
// console reads it (console/templates_ops.go toolAnswer). A 404 from the
// API behind the tool is a notThereError (isNotThere).
func (g *Gateway) runTool(ctx context.Context, keyName, name string, args map[string]any) (map[string]any, error) {
	return g.runToolWait(ctx, keyName, name, args, 0)
}

// runToolWait is runTool with the call allowed up to wait (at most
// MaxUpstreamWait) instead of the tool's own limit, when wait is longer.
func (g *Gateway) runToolWait(ctx context.Context, keyName, name string, args map[string]any, wait time.Duration) (map[string]any, error) {
	t, ok := g.Tool(name)
	if !ok {
		bundle, _, _ := strings.Cut(name, ".")
		return nil, fmt.Errorf("the %s tools are not on this server; its building block %s is not installed", bundle, bundle)
	}
	if wait > 0 {
		if t.Handler != nil {
			t.MaxWait = max(t.MaxWait, wait)
		} else {
			var up map[string]any
			if err := json.Unmarshal(t.Upstream, &up); err == nil {
				up["timeout_seconds"] = int(wait / time.Second)
				if b, err := json.Marshal(up); err == nil {
					t.Upstream = b
				}
			}
		}
	}
	raw, err := json.Marshal(args)
	if err != nil {
		return nil, err
	}
	id, err := g.begin(ctx, Call{KeyName: keyName, Tool: name, ArgsSummary: SummarizeCall(name, raw), RequestBytes: int64(len(raw))})
	if err != nil {
		return nil, err
	}
	start := time.Now()
	out, err := g.executeSafely(ctx, t, raw)
	if err != nil {
		var ue *UpstreamError
		switch {
		case errors.As(err, &ue):
			g.finish(ctx, id, StatusUpstreamError, ue.Error(), time.Since(start), ue.Status, len(ue.Body))
			if ue.Status == http.StatusNotFound {
				return nil, &notThereError{msg: scrubError(err.Error())}
			}
			return nil, &toolStatusError{status: ue.Status, msg: scrubError(err.Error())}
		default:
			g.finish(ctx, id, StatusHandlerError, err.Error(), time.Since(start), 0, 0)
		}
		return nil, errors.New(scrubError(err.Error()))
	}
	g.finish(ctx, id, StatusOK, "", time.Since(start), 0, len(out))
	if g.toolDone != nil {
		g.toolDone(name)
	}
	if httpKind(t) {
		if out, err = httpToolBody(name, out); err != nil {
			return nil, err
		}
	}
	m := map[string]any{}
	if len(out) > 0 {
		var v any
		if err := json.Unmarshal(out, &v); err != nil {
			return nil, fmt.Errorf("the tool %s answered something that is not JSON", name)
		}
		switch x := v.(type) {
		case map[string]any:
			m = x
		case []any:
			m["items"] = x
		}
	}
	return m, nil
}

// withNext is a stopped run's reason with the AI's next step after it, for
// the audit log: it keeps both.
func withNext(detail, next string) string {
	if next == "" {
		return detail
	}
	if detail == "" {
		return next
	}
	return detail + " " + next
}

// repoTaken is a step that found the repository's name taken by one this
// install did not make.
func repoTaken(full string) runResult {
	return runResult{state: runFailed, detail: "Gitea already has a repository called " + full + " that this install did not make, so it was left alone.",
		next: "Remove the install with apps.remove and install it again with another name."}
}

// toolProblem is a failed step that names what did not happen.
func toolProblem(what string, err error) runResult {
	return runResult{state: runFailed, detail: what + ": " + sentenceOf(err)}
}

// planStep is the n-th step of kind in the run's plan.
func planStep(p *templates.Plan, kind templates.StepKind, n int) *templates.Step {
	if p == nil {
		return nil
	}
	i := 0
	for k := range p.Steps {
		if p.Steps[k].Kind == kind {
			if i == n {
				return &p.Steps[k]
			}
			i++
		}
	}
	return nil
}

// stepClusterWork queues the template request with the plan's cluster
// work once, then waits for the agent to run it.
func (g *Gateway) stepClusterWork(ctx context.Context, run *templateRun, sp *templateStep) runResult {
	if sp.Ref == "" {
		w, err := templates.PlanWork(run.Plan)
		if err != nil {
			return runResult{state: runFailed, detail: "The plan could not be made ready for the server: " + sentenceOf(err)}
		}
		q, err := g.QueueInstall(ctx, run.Key, InstallInput{Kind: "template", Action: "add", App: run.App, Template: w, RequestedBy: RequestedByMCP + run.Key})
		if err != nil {
			if waitsItsTurn(err) {
				return runResult{state: runRunning, detail: "Waiting for another change to this install to finish."}
			}
			return toolProblem("The server did not take the request", err)
		}
		return runResult{state: runRunning, detail: "Waiting for the server's installer to pick it up.", ref: q.ID}
	}
	return g.waitRequest(sp, "The server could not prepare the install")
}

// stepRemoveWork queues the template remove request once, then waits.
func (g *Gateway) stepRemoveWork(ctx context.Context, run *templateRun, sp *templateStep) runResult {
	if sp.Ref == "" || sp.Ref == "purge" {
		q, err := g.QueueInstall(ctx, run.Key, InstallInput{Kind: "template", Action: "remove", App: run.App, Purge: run.Purge, RequestedBy: RequestedByMCP + run.Key})
		if err != nil {
			var qe *queueError
			switch {
			case errors.As(err, &qe) && qe.status == http.StatusNotFound:
				return runResult{state: runDone, detail: "The install was not on the server any more."}
			case waitsItsTurn(err):
				return runResult{state: runRunning, detail: "Waiting for another change to this install to finish.", ref: sp.Ref}
			}
			return toolProblem("The server did not take the request", err)
		}
		return runResult{state: runRunning, detail: "Waiting for the server's installer to pick it up.", ref: "request:" + q.ID}
	}
	return g.waitRequest(sp, "The server could not remove the install")
}

// waitsItsTurn reports whether a refused request only waits for one
// already open for the same install; any other refusal (a hold, a
// missing domain) stops the run with its reason.
func waitsItsTurn(err error) bool {
	var qe *queueError
	return errors.As(err, &qe) && qe.status == http.StatusConflict && strings.Contains(qe.msg, "already waiting or running")
}

// waitRequest follows the install request in the step's ref.
func (g *Gateway) waitRequest(sp *templateStep, failWhat string) runResult {
	id := strings.TrimPrefix(sp.Ref, "request:")
	q, err := g.store.InstallRequest(id)
	if errors.Is(err, store.ErrNotFound) {
		return runResult{state: runFailed, detail: failWhat + ": its request is gone from the queue.", ref: sp.Ref}
	}
	if err != nil {
		return runResult{state: runRunning, detail: "The install queue could not be read; trying again.", ref: sp.Ref}
	}
	switch q.State {
	case "done":
		return runResult{state: runDone, ref: sp.Ref, detail: "Done."}
	case "failed":
		msg := strings.TrimSpace(q.Message)
		if i := strings.LastIndex(msg, "\n"); i >= 0 {
			msg = strings.TrimSpace(msg[i+1:])
		}
		msg = strings.TrimPrefix(msg, "hatchyard: ")
		return runResult{state: runFailed, ref: sp.Ref, detail: failWhat + ": " + capText(sentenceOf(errors.New(msg)), 300)}
	case "running":
		d := "The server's installer is working on it."
		if q.Progress != "" {
			d = capText(q.Progress, 300)
		}
		return runResult{state: runRunning, detail: d, ref: sp.Ref}
	}
	if q.Progress != "" { // a removal waiting for ArgoCD (InstallArgoClearing)
		return runResult{state: runRunning, detail: capText(q.Progress, 300), ref: sp.Ref}
	}
	return runResult{state: runRunning, detail: "Waiting for the server's installer to pick it up.", ref: sp.Ref}
}

// stepArgoApp creates one ArgoCD application of the plan. One that exists
// already is this install's: the plan was made with the names ArgoCD had.
func (g *Gateway) stepArgoApp(ctx context.Context, run *templateRun, sp *templateStep) runResult {
	st := planStep(run.Plan, templates.StepDeploy, sp.N)
	if st == nil || st.Deploy == nil {
		return runResult{state: runFailed, detail: "The plan has no such deploy step; this is a bug in hatchyard."}
	}
	d := st.Deploy
	if run.Change == 0 {
		return runResult{state: runFailed, detail: "This install started before changes went through the change queue, so it can't make its application now.", next: "Call templates.install again to carry on."}
	}
	commit, images, err := g.runRelease(ctx, run, sp.N)
	if err != nil {
		return runResult{state: runFailed, detail: sentenceOf(err)}
	}
	// Only the change queue's release makes applications: this step is
	// it, once the run's change went live (stepAwait).
	_, err = g.runTool(withReleaseCap(ctx), run.Key, "argocd.app_create", map[string]any{"name": d.App, "repo_url": d.RepoURL, "path": d.Path,
		"namespace": d.Namespace, "project": d.Project, "source_repo": d.SourceRepo, "revision": commit, "images": images, "change": run.Change})
	if err != nil {
		cur, gerr := g.runTool(ctx, run.Key, "argocd.app_get", map[string]any{"name": d.App})
		if gerr != nil || !argoAppIs(cur, d) {
			return toolProblem("ArgoCD did not take the application "+d.App, err)
		}
	}
	return runResult{state: runDone, detail: "ArgoCD runs " + d.App + " at commit " + shortCommit(commit) + "."}
}

// argoProject is an ArgoCD application's project.
func argoProject(app map[string]any) string {
	spec, _ := app["spec"].(map[string]any)
	p, _ := spec["project"].(string)
	return p
}

// argoAppIs reports whether app, as argocd.app_get answers it, is the one
// the deploy step d makes: the same project, destination namespace,
// repository and source repository. argocd.app_create refuses to make an
// application whose name is taken by one that differs in any of them, so
// only the install's own matches.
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

// repoMarker is in the description of a repository an install made, so a
// retry knows the repository is its own.
func repoMarker(appID string) string { return repoMarkerPrefix + appID[:16] }

// stepStarterRepo creates the repository once and pushes the starter
// once. The ref records how far it got: "created", then the starter
// commit.
func (g *Gateway) stepStarterRepo(ctx context.Context, run *templateRun, sp *templateStep) runResult {
	st := planStep(run.Plan, templates.StepRepo, 0)
	if st == nil || st.Repo == nil {
		return runResult{state: runFailed, detail: "The plan has no repository step; this is a bug in hatchyard."}
	}
	rs := st.Repo
	// The starter, an upload or a source_repo copy all land in the
	// repository the install builds: only ever the organisation's.
	if err := templates.CheckBuildRepo(rs.Org + "/" + rs.Name); err != nil {
		return runResult{state: runFailed, detail: err.Error()}
	}
	switch {
	case rs.Upload != "":
		return g.stepUploadRepo(ctx, run, sp, rs)
	case rs.Import != "":
		return g.stepImportRepo(ctx, run, sp, rs)
	}
	full := rs.Org + "/" + rs.Name
	if sp.Ref == "" {
		_, err := g.runTool(ctx, run.Key, "gitea.create_org_repo", map[string]any{"org": rs.Org,
			"body": map[string]any{"name": rs.Name, "private": true, "auto_init": true, "default_branch": templates.SiteBranch,
				"description": "Starter code of the " + run.Plan.Template + " template (" + repoMarker(run.App) + ")"}})
		if err != nil {
			// Made by an earlier turn that did not record it?
			cur, gerr := g.runTool(ctx, run.Key, "gitea.repo_get", map[string]any{"owner": rs.Org, "repo": rs.Name})
			if desc, _ := cur["description"].(string); gerr != nil || !strings.Contains(desc, repoMarker(run.App)) {
				if gerr == nil {
					return repoTaken(full)
				}
				return toolProblem("Gitea did not create the repository "+full, err)
			}
		}
		sp.Ref = "created"
		sp.Detail = "Created " + full + "."
		if err := g.saveRun(run); err != nil {
			return runResult{state: runRunning, ref: sp.Ref, detail: sp.Detail}
		}
	}
	if sp.Ref != "created" {
		return runResult{state: runDone, ref: sp.Ref, detail: "The starter code is in " + full + "."}
	}
	message := starterMessage + run.Plan.Template + " template"
	// Pushed by an earlier turn that did not record it: the branch's head
	// is the starter commit.
	if b, err := g.runTool(ctx, run.Key, "gitea.repo_get_branch", map[string]any{"owner": rs.Org, "repo": rs.Name, "branch": templates.SiteBranch}); err == nil {
		c, _ := b["commit"].(map[string]any)
		if msg, _ := c["message"].(string); strings.HasPrefix(strings.TrimSpace(msg), message) {
			if sha := commitOf(b, "id"); sha != "" {
				return runResult{state: runDone, ref: sha, detail: "The starter code is in " + full + "."}
			}
		}
	}
	files, err := templates.StarterFiles(templatesfs.FS, run.Plan.Template, rs)
	if err != nil {
		return runResult{state: runFailed, ref: sp.Ref, detail: sentenceOf(err)}
	}
	var changes []map[string]any
	for _, f := range files {
		op := map[string]any{"operation": "create", "path": f.Path, "content": base64.StdEncoding.EncodeToString(f.Data)}
		if f.Path == "README.md" {
			// Gitea made one; the starter's replaces it.
			cur, err := g.runTool(ctx, run.Key, "gitea.repo_get_contents", map[string]any{"owner": rs.Org, "repo": rs.Name, "filepath": "README.md", "ref": templates.SiteBranch})
			if sha, ok := cur["sha"].(string); err == nil && ok {
				op["operation"], op["sha"] = "update", sha
			}
		}
		changes = append(changes, op)
	}
	out, err := g.runTool(ctx, run.Key, "gitea.repo_change_files", map[string]any{"owner": rs.Org, "repo": rs.Name,
		"body": map[string]any{"files": changes, "branch": templates.SiteBranch, "message": message}})
	if err != nil {
		return runResult{state: runFailed, ref: sp.Ref, detail: "Gitea did not take the starter code: " + sentenceOf(err)}
	}
	sha := commitOf(out, "sha")
	if sha == "" {
		return runResult{state: runFailed, ref: sp.Ref, detail: "Gitea took the starter code but did not say which commit it made."}
	}
	return runResult{state: runDone, ref: sha, detail: "The starter code is in " + full + "; its push started the build."}
}

func commitOf(m map[string]any, field string) string {
	c, _ := m["commit"].(map[string]any)
	v, _ := c[field].(string)
	if len(v) != 40 || strings.Trim(v, "0123456789abcdef") != "" {
		return ""
	}
	return v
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

// stepFirstBuild follows the build the starter push started; no build is
// started here, except for a copied repository's commit that no push built
// (startImportBuild, ref "started:<commit>"). It reads the head of main
// (ref "sha:<commit>"), and again on each turn until that commit's build
// succeeds: a newer push is followed instead. It
// waits for that commit's build status in Gitea (hatchyard/build-<component>,
// else hatchyard/build), then (ref "built:<commit>") for the ArgoCD
// application to run a commit, Healthy and Synced.
func (g *Gateway) stepFirstBuild(ctx context.Context, run *templateRun, sp *templateStep) runResult {
	bs, ds := planStep(run.Plan, templates.StepBuild, sp.N), planStep(run.Plan, templates.StepDeploy, sp.N)
	if bs == nil || ds == nil || bs.Build == nil || ds.Deploy == nil {
		return runResult{state: runFailed, detail: "The plan has no such build step; this is a bug in hatchyard."}
	}
	b := bs.Build
	owner, repo, _ := strings.Cut(b.Repo, "/")
	switch {
	case sp.Ref == "":
		br, err := g.runTool(ctx, run.Key, "gitea.repo_get_branch", map[string]any{"owner": owner, "repo": repo, "branch": templates.SiteBranch})
		sha := commitOf(br, "id")
		if err != nil || sha == "" {
			return runResult{state: runRunning, detail: "Gitea could not be read just now; trying again."}
		}
		return runResult{state: runRunning, detail: "Waiting for the build to start.", ref: "sha:" + sha}
	case strings.HasPrefix(sp.Ref, "sha:") || strings.HasPrefix(sp.Ref, "started:"):
		sha := sp.Ref[strings.Index(sp.Ref, ":")+1:]
		// A newer push (an AI uploading its files right after the
		// install) is followed instead, as retryRun does: its build is the
		// one that counts, not the starter's.
		if br, err := g.runTool(ctx, run.Key, "gitea.repo_get_branch", map[string]any{"owner": owner, "repo": repo, "branch": templates.SiteBranch}); err == nil {
			if head := commitOf(br, "id"); head != "" && head != sha {
				return runResult{state: runRunning, detail: "A newer commit was pushed; waiting for its build.", ref: "sha:" + head}
			}
		}
		out, err := g.runTool(ctx, run.Key, "gitea.repo_get_combined_status_by_ref", map[string]any{"owner": owner, "repo": repo, "ref": sha})
		if err != nil {
			return runResult{state: runRunning, ref: sp.Ref, detail: "Gitea could not be read just now; trying again."}
		}
		audit, auditWhy := statusOf(out, "hatchyard/audit")
		build, buildWhy := statusOf(out, "hatchyard/build-"+b.Component)
		if build == "" {
			build, buildWhy = statusOf(out, "hatchyard/build")
		}
		switch {
		case audit == "failure" || audit == "error":
			return runResult{state: runFailed, ref: sp.Ref, detail: "The security check of the code did not pass (" + capText(strings.TrimSuffix(auditWhy, "."), 200) + ").",
				next: "Read it with scans.latest, fix it and push, then call templates.install again."}
		case build == "failure" || build == "error":
			return runResult{state: runFailed, ref: sp.Ref, detail: "The build of " + b.Repo + " did not pass (" + capText(strings.TrimSuffix(buildWhy, "."), 200) + ").",
				next: "Find it with builds.list and read its log with builds.log, fix it and push, then call templates.install again."}
		case build == "success" || build == "warning":
			// warning: the scan found things to review, and the version
			// can go live all the same.
			return runResult{state: runDone, ref: "built:" + sha, detail: "Built and scanned " + b.Component + "."}
		case build != "":
			return runResult{state: runRunning, ref: sp.Ref, detail: "Building, scanning and releasing."}
		}
		if g.startImportBuild(ctx, run, sp, b.Repo, sha) {
			return runResult{state: runRunning, ref: "started:" + sha, detail: "No push started a build, so one was started. Waiting for it."}
		}
		return runResult{state: runRunning, ref: sp.Ref, detail: "Waiting for the build to start."}
	case strings.HasPrefix(sp.Ref, "built:"):
		return runResult{state: runDone, ref: sp.Ref, detail: "Built and scanned " + b.Component + "."}
	}
	return runResult{state: runRunning, detail: "Waiting for the build to start."}
}

// stepAppLive follows the ArgoCD application of deploy step N until it
// runs the commit its release pinned, Healthy and Synced.
func (g *Gateway) stepAppLive(ctx context.Context, run *templateRun, sp *templateStep) runResult {
	ds := planStep(run.Plan, templates.StepDeploy, sp.N)
	if ds == nil || ds.Deploy == nil {
		return runResult{state: runFailed, detail: "The plan has no such deploy step; this is a bug in hatchyard."}
	}
	d := ds.Deploy
	what := d.App
	if bs := planStep(run.Plan, templates.StepBuild, sp.N); bs != nil && bs.Build != nil && bs.Build.Component != "" {
		what = bs.Build.Component
	}
	{
		out, err := g.runTool(ctx, run.Key, "argocd.app_get", map[string]any{"name": d.App})
		if isNotThere(err) {
			return runResult{state: runFailed, ref: sp.Ref, detail: "ArgoCD has no application " + d.App + ".",
				next: "If it was deleted, remove the install with apps.remove and install it again."}
		}
		if err != nil {
			return runResult{state: runRunning, ref: sp.Ref, detail: "ArgoCD could not be read just now; trying again."}
		}
		meta, _ := out["metadata"].(map[string]any)
		notes, _ := meta["annotations"].(map[string]any)
		status, _ := out["status"].(map[string]any)
		health, _ := status["health"].(map[string]any)
		syncSt, _ := status["sync"].(map[string]any)
		h, _ := health["status"].(string)
		sy, _ := syncSt["status"].(string)
		// The release pinned it; a later change may have moved it on since:
		// either is the install running.
		_, pinned := notes[changeAnnotation].(string)
		if pinned && h == "Healthy" && sy == "Synced" {
			return runResult{state: runDone, ref: sp.Ref, detail: what + " runs."}
		}
		detail := "Waiting for ArgoCD to run the new version."
		if h == "Degraded" {
			detail = "ArgoCD reports " + what + " as not healthy yet; waiting. Look with argocd.app_get if this stays."
		}
		return runResult{state: runRunning, ref: sp.Ref, detail: detail}
	}
}

// stepUndeployArgo is done at once: the removal request (stepRemoveWork)
// removes the install's ArgoCD applications once it is accepted, through
// the one removal path every removal takes (clearRemoval): with purge
// what they deployed goes with them; keeping the data they are only
// forgotten, and the box stops what ran and keeps the volumes.
// It needs no plan: the removal tells the install's applications by its
// own project and namespace.
func (g *Gateway) stepUndeployArgo(_ context.Context, _ *templateRun, sp *templateStep) runResult {
	return runResult{state: runDone, ref: sp.Ref, detail: "Its ArgoCD applications are removed with the install, once the removal is accepted."}
}

// stepForgetRecord forgets the record of an install removed with its
// data, and its run with it. One whose data is kept keeps its record,
// which holds that data, until it is purged.
func (g *Gateway) stepForgetRecord(ctx context.Context, run *templateRun, sp *templateStep) runResult {
	a, err := g.GetApp(ctx, run.App)
	if isNotFound(err) {
		return runResult{state: runDone, detail: "Removed."}
	}
	if err != nil {
		return runResult{state: runRunning, detail: "The install's record could not be read; trying again."}
	}
	if a.State == "removed" && a.DataKept {
		return runResult{state: runDone, detail: "Removed. Its data is kept until you delete it (remove it again with purge to delete it), and its repository stays in Gitea: it is your code."}
	}
	if err := g.DeleteApp(ctx, run.Key, a.ID); err != nil && !isNotFound(err) {
		return toolProblem("The install's record could not be forgotten", err)
	}
	if err := g.store.DeleteTemplateRun(a.ID); err != nil {
		return runResult{state: runRunning, detail: "The install's run could not be forgotten; trying again."}
	}
	return runResult{state: runDone, forgotten: true, detail: "Removed with its data. Its repository stays in Gitea: it is your code."}
}
