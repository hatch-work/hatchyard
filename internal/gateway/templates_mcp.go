package gateway

// templates.install: an AI installs a stack template the way a person does
// in the console (console/templates_flow.go): the plan is made against the
// server as it is now, the install is recorded (an app of kind template)
// with its inputs, and the gateway runs the plan's steps
// (templates_run.go). An AI removes one with apps.remove (apps:admin).
//
// What only a person may do stays in the console: binding a credential
// from the team's vault (a template that needs one is refused here), and
// adding the building blocks a template needs (one with a building block
// missing is refused, naming it). An app stack (a set of ready-made apps)
// is installed app by app with apps.install.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/hatch-work/hatchyard/internal/templates"
)

// TemplatesInstallTool installs a stack template.
const TemplatesInstallTool = "templates.install"

// maxTemplateInput caps one input's value, as the console does.
const maxTemplateInput = 4096

// templateInstallTool is the templates.install tool of TemplatesBundle.
func templateInstallTool(g *Gateway) Tool {
	return Tool{
		Name: TemplatesInstallTool,
		Description: "Install a stack template (find one with templates.find) under a name of your choice: " +
			"Hatchyard prepares its own space on the server, its ArgoCD applications and its Git repository with the starter code, " +
			"whose push builds, scans and releases it. It takes a few minutes; follow it with apps.get (its progress) and builds.list. " +
			"Give the template's inputs in inputs; secret ones are never shown or logged. " +
			"To use a website the team already has in a public Git repository instead of the starter, give the website template the inputs " +
			"source_repo (its https address, such as https://github.com/example/site) and, optionally, source_ref (the branch; default its default branch): " +
			"Hatchyard copies it into Gitea and adds only the build and deploy files it lacks, never overwriting a file; with no Dockerfile of its own it is served as a static site. " +
			"Public repositories only for now: no token is taken. A template that needs a credential from the team's vault, " +
			"or a building block that is not installed, is refused with what a person must do first. Remove an install with apps.remove. " +
			"Calling it again for an install that stopped on a failed step tries again from that step.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{` +
			`"template":{"type":"string","description":"The template's name, such as website"},` +
			`"name":{"type":"string","description":"The install's name: lower-case letters, digits and dashes. Its space on the server and its address are named after it."},` +
			`"inputs":{"type":"object","additionalProperties":{"type":"string"},"description":"The template's inputs, by name. Write-only: never shown or logged."}` +
			`},"required":["template","name"],"additionalProperties":false}`),
		Handler: func(ctx HandlerContext, args json.RawMessage) (json.RawMessage, error) {
			var in struct {
				Template string            `json:"template"`
				Name     string            `json:"name"`
				Inputs   map[string]string `json:"inputs"`
			}
			if err := strictJSON(args, &in); err != nil {
				return nil, errors.New("the arguments must be template, name and inputs (an object of strings)")
			}
			defer clear(in.Inputs)
			return g.mcpTemplateInstall(ctxOf(ctx), in.Template, in.Name, in.Inputs)
		},
	}
}

// mcpTemplateInstall records a template install and starts its run, or
// tries a stopped run again.
func (g *Gateway) mcpTemplateInstall(ctx context.Context, tmpl, name string, inputs map[string]string) (json.RawMessage, error) {
	keyName := mcpKeyName(ctx)
	if err := g.refuseHeld(); err != nil {
		return nil, err
	}
	if g.ipMode() {
		return nil, refuseIPMode("Deploying a template")
	}
	t, err := g.template(tmpl)
	if err != nil {
		return nil, err
	}
	if t.AppStack() {
		var parts []string
		for _, c := range t.Components {
			parts = append(parts, fmt.Sprintf("%s-%s (recipe %s)", name, c.Name, c.Recipe))
		}
		return nil, fmt.Errorf("%s is a set of ready-made apps, each installed as an app of its own: install them with apps.install, in this order: %s", t.Name, strings.Join(parts, ", "))
	}
	for _, c := range t.Credentials {
		if c.IsRequired() {
			return nil, fmt.Errorf("%s needs a %s credential from the team's vault, which only a person can bind: install it from the console", t.Name, c.Type)
		}
	}
	srcRepo, srcRef, inputs, err := sourceInputs(t, inputs)
	if err != nil {
		return nil, err
	}
	values, err := templateInputs(t, inputs)
	if err != nil {
		return nil, err
	}
	// The same name again: a run that stopped is tried again.
	if a, err := g.AppByName(ctx, name); err == nil {
		run, rerr := g.loadRun(a.ID)
		if rerr != nil {
			return nil, rerr
		}
		if a.Template != t.Name || run == nil || run.Action != "install" || run.State != runFailed {
			return nil, refuse(http.StatusConflict, "an app named %s already exists; choose another name", name)
		}
		if srcRepo != "" {
			if rs := planStep(run.Plan, templates.StepRepo, 0); rs == nil || rs.Repo == nil || rs.Repo.Import != srcRepo || rs.Repo.ImportRef != srcRef {
				return nil, refuse(http.StatusConflict, "the install %s was started with another source_repo or source_ref; call templates.install again without them to try it again, or remove it with apps.remove and install it again", name)
			}
		}
		for _, n := range sortedKeys(values) {
			if err := g.PutAppCredential(ctx, keyName, a.ID, TemplateInputNeed+"."+n, []byte(values[n])); err != nil {
				return nil, err
			}
		}
		run.Key = keyName
		if err := g.retryRun(run); err != nil {
			return nil, err
		}
		g.kickTemplates()
		g.audit(ctx, keyName, "templates.install", fmt.Sprintf(`{"app":%q,"name":%q,"template":%q,"again":true}`, a.ID, a.Name, t.Name), StatusOK, "")
		return g.templateAnswer(ctx, a.ID, "The install starts again from the step that failed. Follow it with apps.get.")
	} else if !isNotFound(err) {
		return nil, err
	}
	if srcRepo != "" {
		if _, ok := g.Tool("gitea.repo_migrate"); !ok {
			return nil, refuse(http.StatusConflict, "this server's Gitea has no gitea.repo_migrate tool, so a repository cannot be copied into it; upgrade the server's building blocks, then call templates.install again")
		}
		if err := g.checkPublicHTTPS(ctx, templates.SourceRepoInput, srcRepo); err != nil {
			return nil, refuse(http.StatusBadRequest, "%s", err.Error())
		}
	}
	p, err := g.planTemplate(ctx, keyName, t, name, srcRepo, srcRef)
	if err != nil {
		return nil, err
	}
	a, err := g.createTemplateApp(ctx, keyName, AppInput{Name: name, Template: t.Name, CreatedBy: "mcp:" + keyName})
	if err != nil {
		return nil, g.toolCapacity(ctx, keyName, name, err)
	}
	for _, n := range sortedKeys(values) {
		if err := g.PutAppCredential(ctx, keyName, a.ID, TemplateInputNeed+"."+n, []byte(values[n])); err != nil {
			_ = g.DeleteApp(context.WithoutCancel(ctx), keyName, a.ID)
			return nil, err
		}
	}
	now := g.now().UTC()
	run := &templateRun{App: a.ID, Key: keyName, Action: "install", Plan: p, Steps: installRunSteps(p), State: runRunning, Started: now}
	if err := g.saveRun(run); err != nil {
		_ = g.DeleteApp(context.WithoutCancel(ctx), keyName, a.ID)
		return nil, fmt.Errorf("the install could not be recorded: %w", err)
	}
	g.kickTemplates()
	msg := "The install has started: it prepares the install's space on the server, then its ArgoCD application and its repository, whose push builds and releases it. It takes a few minutes; follow it with apps.get."
	if srcRepo != "" {
		msg = "The install has started: it prepares the install's space on the server and its ArgoCD application, then copies " + srcRepo +
			" into Gitea and adds the build files it lacks, whose push builds, scans and releases it. It takes a few minutes; follow it with apps.get."
	}
	if len(p.Notes) > 0 {
		msg += " " + strings.Join(p.Notes, " ")
	}
	return g.templateAnswer(ctx, a.ID, msg)
}

// templateAnswer is the install's view with a message.
func (g *Gateway) templateAnswer(ctx context.Context, id, msg string) (json.RawMessage, error) {
	a, err := g.GetApp(ctx, id)
	if err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{"app": g.viewOf(a), "message": msg})
}

// sourceInputs takes source_repo and source_ref out of an AI's inputs and
// checks them: they choose where the install's code comes from, so they
// go into its plan, not among the template's inputs. rest is the other
// inputs. Its errors never quote a value.
func sourceInputs(t *templates.Template, in map[string]string) (repo, ref string, rest map[string]string, err error) {
	rest = map[string]string{}
	for k, v := range in {
		switch k {
		case templates.SourceRepoInput:
			repo = strings.TrimSpace(v)
		case templates.SourceRefInput:
			ref = strings.TrimSpace(v)
		default:
			rest[k] = v
		}
	}
	if repo == "" && ref == "" {
		return "", "", rest, nil
	}
	if !t.TakesOwnRepo() {
		return "", "", nil, refuse(http.StatusBadRequest, "%s cannot use a repository of your own: source_repo and source_ref are for templates such as website", t.Name)
	}
	if repo == "" {
		return "", "", nil, refuse(http.StatusBadRequest, "source_ref goes with source_repo: give the repository's https address too")
	}
	if err := templates.CheckSourceRepo(repo); err != nil {
		return "", "", nil, refuse(http.StatusBadRequest, "%s", err.Error())
	}
	if ref != "" {
		if err := templates.CheckSourceRef(ref); err != nil {
			return "", "", nil, refuse(http.StatusBadRequest, "%s", err.Error())
		}
	}
	return repo, ref, rest, nil
}

// templateInputs checks an AI's inputs against the template's, as the
// console's form does, and fills nothing in: an input left out takes its
// default on the box. Its errors never quote a value.
func templateInputs(t *templates.Template, in map[string]string) (map[string]string, error) {
	for n := range in {
		if _, ok := t.Inputs[n]; !ok {
			names := slices.Clone(t.InputOrder)
			if t.TakesOwnRepo() {
				names = append(names, templates.SourceRepoInput, templates.SourceRefInput)
			}
			switch {
			case len(names) == 0:
				return nil, fmt.Errorf("%s takes no inputs", t.Name)
			case len(t.InputOrder) == 0:
				return nil, fmt.Errorf("%s takes no inputs other than %s", t.Name, strings.Join(names, " and "))
			}
			return nil, fmt.Errorf("%s has no input %q; its inputs: %s", t.Name, n, strings.Join(names, ", "))
		}
	}
	out := map[string]string{}
	for _, n := range t.InputOrder {
		ti := t.Inputs[n]
		v := strings.TrimSpace(in[n])
		if v == "" {
			if ti.Default == nil {
				return nil, fmt.Errorf("%s needs the input %s: %s", t.Name, n, ti.Describe)
			}
			continue
		}
		if len(v) > maxTemplateInput {
			return nil, fmt.Errorf("the input %s is longer than %d characters", n, maxTemplateInput)
		}
		if strings.ContainsAny(v, "\x00\r") {
			return nil, fmt.Errorf("the input %s holds characters it may not", n)
		}
		if ti.Pattern != "" {
			re, err := regexp.Compile("^(?:" + ti.Pattern + ")$")
			if err != nil || !re.MatchString(v) {
				return nil, fmt.Errorf("the input %s is not in the form the template asks for", n)
			}
		}
		out[n] = v
	}
	return out, nil
}

// planTemplate plans t as an install called name against the server as
// it is now: its apps and hosts, its building blocks, and the
// repositories and ArgoCD applications that exist. It refuses what the
// install cannot do by itself, with what a person must do first.
func (g *Gateway) planTemplate(ctx context.Context, keyName string, t *templates.Template, name, srcRepo, srcRef string) (*templates.Plan, error) {
	if err := CheckAppName(name); err != nil {
		return nil, refuse(http.StatusBadRequest, "%s", err.Error())
	}
	if g.opts.Domain == "" {
		return nil, refuse(http.StatusConflict, "this server's gateway does not know its domain (HATCHYARD_DOMAIN), so a template's addresses cannot be planned")
	}
	apps, err := g.store.ListApps()
	if err != nil {
		return nil, fmt.Errorf("the apps could not be read: %w", err)
	}
	pin := templates.PlanInput{Name: name, Domain: g.opts.Domain, Catalog: g.recipes, Available: templates.Platform, SourceRepo: srcRepo, SourceRef: srcRef}
	g.mu.RLock()
	for b := range g.bundles {
		pin.Installed = append(pin.Installed, b)
	}
	g.mu.RUnlock()
	sort.Strings(pin.Installed)
	for _, a := range apps {
		pin.Taken.Apps = append(pin.Taken.Apps, a.Name)
	}
	pin.Taken.Hosts = append(g.recordedHosts(apps), g.ingressHosts(ctx)...)
	if pin.Taken.Repos, pin.Taken.ArgoApps, err = g.takenByTools(ctx, keyName); err != nil {
		return nil, err
	}
	p, err := t.Plan(pin)
	if err != nil {
		return nil, refuse(http.StatusConflict, "%s", sentenceOf(err))
	}
	var missing []string
	for _, st := range p.Steps {
		if st.Kind == templates.StepPlatform {
			missing = append(missing, st.Bundle)
		}
	}
	if len(missing) > 0 {
		return nil, refuse(http.StatusConflict, "%s needs building blocks that are not installed yet: %s. A team admin adds them in the console (Deploy installs them first), then call templates.install again.", t.Name, strings.Join(missing, ", "))
	}
	for _, st := range p.Steps {
		if st.Blocked != "" {
			return nil, refuse(http.StatusConflict, "%s", sentenceOf(errors.New(st.Blocked)))
		}
		if st.Kind == templates.StepRepo && (st.Repo == nil || st.Repo.Starter == "") {
			return nil, refuse(http.StatusConflict, "%s's starter code comes from another Git repository, which cannot be copied yet", t.Name)
		}
	}
	if _, err := templates.PlanWork(p); err != nil {
		return nil, fmt.Errorf("the plan could not be made ready for the server: %w", err)
	}
	return p, nil
}

// takenByTools reads the repositories of the templates' Gitea
// organisation and the names of ArgoCD's applications, as keyName. The
// plan picks its names from what is free, so what cannot be read refuses
// the install: a name planned blind could be another install's repository
// or application.
func (g *Gateway) takenByTools(ctx context.Context, keyName string) (repos, argoApps []string, err error) {
	const pages, perPage = 20, 50
	if _, ok := g.Tool("gitea.org_list_repos"); ok {
		whole := false
		for page := 1; page <= pages; page++ {
			out, err := g.runTool(ctx, keyName, "gitea.org_list_repos", map[string]any{"org": templates.DefaultOrg, "page": page, "limit": perPage})
			if err != nil {
				return nil, nil, refuse(http.StatusServiceUnavailable, "Gitea's repositories could not be read just now (%s), so the install's names cannot be checked; try again in a minute", strings.TrimSuffix(sentenceOf(err), "."))
			}
			items, _ := out["items"].([]any)
			for _, it := range items {
				m, _ := it.(map[string]any)
				if n, _ := m["name"].(string); n != "" {
					repos = append(repos, strings.ToLower(n))
				}
			}
			if len(items) < perPage {
				whole = true
				break
			}
		}
		if !whole {
			return nil, nil, refuse(http.StatusConflict, "Gitea's %s organisation has more than %d repositories, too many to check the install's names against; install it from the console", templates.DefaultOrg, pages*perPage)
		}
	}
	if _, ok := g.Tool("argocd.app_list"); ok {
		out, err := g.runTool(ctx, keyName, "argocd.app_list", map[string]any{})
		if err != nil {
			return nil, nil, refuse(http.StatusServiceUnavailable, "ArgoCD's applications could not be read just now (%s), so the install's names cannot be checked; try again in a minute", strings.TrimSuffix(sentenceOf(err), "."))
		}
		items, _ := out["items"].([]any)
		for _, it := range items {
			m, _ := it.(map[string]any)
			meta, _ := m["metadata"].(map[string]any)
			if n, _ := meta["name"].(string); n != "" {
				argoApps = append(argoApps, n)
			}
		}
	}
	return repos, argoApps, nil
}

// installRunSteps are an install's steps, in the console's order: the
// cluster work, then the ArgoCD applications, the repository and the
// first builds.
func installRunSteps(p *templates.Plan) []templateStep {
	out := []templateStep{{Kind: stepCluster, Title: "Prepare the install's own space on the server, its settings and its address", State: runWaiting}}
	for _, kind := range []templates.StepKind{templates.StepDeploy, templates.StepRepo, templates.StepBuild} {
		n := 0
		for _, st := range p.Steps {
			if st.Kind != kind {
				continue
			}
			out = append(out, templateStep{Kind: map[templates.StepKind]string{templates.StepDeploy: stepDeploy, templates.StepRepo: stepRepo, templates.StepBuild: stepBuild}[kind],
				N: n, Title: st.Title, State: runWaiting})
			n++
		}
	}
	return out
}

// removeRunSteps are a remove's steps.
func removeRunSteps(purge bool) []templateStep {
	what := "Remove the install's space on the server; its data is kept until it is removed again with purge"
	ref := ""
	if purge {
		what, ref = "Remove the install's space on the server and delete its data", "purge"
	}
	return []templateStep{
		{Kind: stepUndeploy, Title: "Stop ArgoCD deploying the install", State: runWaiting},
		{Kind: stepUncluster, Title: what, State: runWaiting, Ref: ref},
		{Kind: stepForget, Title: "Forget the install's record when nothing of it is kept", State: runWaiting},
	}
}

// removeTemplateApp starts the remove of a template install (apps.remove):
// the same steps as the console's remove.
func (g *Gateway) removeTemplateApp(ctx context.Context, keyName string, a App, purge bool) (json.RawMessage, error) {
	run, err := g.loadRun(a.ID)
	if err != nil {
		return nil, err
	}
	if run != nil && run.State == runRunning {
		if run.Action == "remove" {
			return g.templateAnswer(ctx, a.ID, "The remove is already running. Follow it with apps.get.")
		}
		return nil, refuseFor(ReasonBusy, http.StatusConflict, "%s is still being installed. Remove it once the install has finished or stopped.", a.Name)
	}
	if run == nil || run.Plan == nil {
		// Made in the console: the console keeps its plan and its own
		// record of it, so a person removes it there.
		return nil, refuse(http.StatusConflict, "%s was installed in the console, so it is removed there: a person removes it on its page in the console.", a.Name)
	}
	if a.State == "removed" && (!a.DataKept || !purge) {
		return nil, refuse(http.StatusConflict, "%s is already removed", a.Name)
	}
	next := &templateRun{App: a.ID, Key: keyName, Action: "remove", Purge: purge, Plan: run.Plan, Steps: removeRunSteps(purge), State: runRunning, Started: g.now().UTC()}
	if err := g.saveRun(next); err != nil {
		return nil, fmt.Errorf("the remove could not be recorded: %w", err)
	}
	g.kickTemplates()
	g.audit(ctx, keyName, "templates.remove", fmt.Sprintf(`{"app":%q,"name":%q,"purge":%t}`, a.ID, a.Name, purge), StatusOK, "")
	msg := "The remove has started: ArgoCD stops deploying the install, then its space on the server goes; its data is kept until it is removed again with purge. Its repository stays in Gitea. Follow it with apps.get."
	if purge {
		msg = "The remove has started: ArgoCD stops deploying the install, then its space on the server and its data go. Its repository stays in Gitea. Follow it with apps.get."
	}
	return g.templateAnswer(ctx, a.ID, msg)
}

// templateProgress is what an AI sees of an install's run.
type templateProgress struct {
	Action string   `json:"action"`
	State  string   `json:"state"`
	Detail string   `json:"detail,omitempty"`
	Steps  []string `json:"steps"`
}

// progressOf is the run of the template install id, or nil.
func (g *Gateway) progressOf(id string) *templateProgress {
	run, err := g.loadRun(id)
	if err != nil || run == nil {
		return nil
	}
	p := &templateProgress{Action: run.Action, State: run.State, Detail: run.Detail}
	for _, s := range run.Steps {
		p.Steps = append(p.Steps, s.State+": "+s.Title)
	}
	if !slices.Contains([]string{runRunning, runDone, runFailed}, p.State) {
		p.State = runRunning
	}
	return p
}
