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
	"strconv"
	"strings"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
	"github.com/hatch-work/hatchyard/internal/templates"
	"github.com/hatch-work/hatchyard/internal/upload"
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
			"Public repositories only for now: no token is taken. " +
			"To use a website's files the team has but no repository (someone without Git), give the website template files instead: " +
			uploadFilesHelp + " " +
			"They become the first commit of the install's new repository (its history starts there); build files are added only where missing, so a Dockerfile of the upload's own wins. " +
			"Under about " + strconv.Itoa(uploadPartBytes>>10) + " KB of files as sent, give them here; above that, send them in parts with " + SitesUploadBeginTool + " (without app) and " + SitesUploadPartTool +
			", then give its upload_id here instead of files. files and upload_id cannot go with source_repo, nor with each other. Like any install, one with files or source_repo needs only templates:deploy. Replace the files later with sites.upload, once the install runs. " +
			"An app that runs on a server (such as a Node, Python or Go server) installs with the app template, or app-postgres when it keeps data in a database: they have no starter and build the Dockerfile at the top of the team's code as it is, as one service. " +
			"Give its files, upload_id or source_repo. Its port is the input port, else the first TCP port the Dockerfile EXPOSEs (" + strconv.Itoa(templates.MinPort) + " or above), else " + strconv.Itoa(templates.DefaultPort) + ", and the app gets it as the environment variable " + templates.PortEnv + ": the server must listen on " + templates.PortEnv + ". With source_repo the input port is needed, since the repository is copied after the install starts. " +
			"Code that looks like a server app without a Dockerfile is refused for every template: write a Dockerfile that starts it. Never put a database in the Dockerfile: app-postgres adds PostgreSQL, kept and backed up, as DATABASE_URL. " +
			"A template that needs a credential from the team's vault, " +
			"or a building block that is not installed, is refused with what a person must do first. Remove an install with apps.remove. " +
			"Calling it again (without files) for an install that stopped on a failed step tries again from that step.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{` +
			`"template":{"type":"string","description":"The template's name, such as website"},` +
			`"name":{"type":"string","description":"The install's name: lower-case letters, digits and dashes. Its space on the server and its address are named after it."},` +
			`"inputs":{"type":"object","additionalProperties":{"type":"string"},"description":"The template's inputs, by name. Write-only: never shown or logged."},` +
			`"files":` + uploadFilesSchema + `,` +
			`"upload_id":{"type":"string","description":"Instead of files: an upload sent in parts, begun with ` + SitesUploadBeginTool + ` without app"}` +
			`},"required":["template","name"],"additionalProperties":false}`),
		Handler: func(ctx HandlerContext, args json.RawMessage) (json.RawMessage, error) {
			var in struct {
				Template string            `json:"template"`
				Name     string            `json:"name"`
				Inputs   map[string]string `json:"inputs"`
				Files    []upload.File     `json:"files"`
				UploadID string            `json:"upload_id"`
			}
			if err := strictJSON(args, &in); err != nil {
				return nil, errors.New("the arguments must be template, name, inputs (an object of strings), and files (a list of {path, content, encoding}) or upload_id")
			}
			defer clear(in.Inputs)
			c := ctxOf(ctx)
			keyName := mcpKeyName(c)
			ask := installAsk{keyName: keyName, template: in.Template, name: in.Name, inputs: in.Inputs, createdBy: RequestedByMCP + keyName}
			finished := func() {}
			switch {
			case in.Files != nil && in.UploadID != "":
				return nil, refuse(http.StatusBadRequest, "give files or upload_id, not both")
			case in.Files != nil:
				set, err := upload.FromFiles(in.Files)
				if err != nil {
					return nil, refuse(http.StatusBadRequest, "%s", err.Error())
				}
				ask.upload, ask.by = set, uploadByKey(keyName)
			case in.UploadID != "":
				if err := g.checkUploadAsk(c, in.Template, in.Name); err != nil {
					return nil, err
				}
				key, _ := keyFrom(c)
				set, done, release, err := g.installUploadSet(c, key.Name, in.UploadID)
				if err != nil {
					return nil, err
				}
				defer release()
				ask.upload, ask.by, finished = set, uploadByKey(keyName), done
			}
			st, err := g.startTemplateInstall(c, ask)
			if err != nil {
				return nil, err
			}
			finished()
			return g.templateAnswer(c, st.app.ID, st.message, st.upload)
		},
	}
}

// installAsk is a template install asked for: over MCP (templates.install)
// or by the console (POST /api/templates/install and install-files).
type installAsk struct {
	keyName        string
	template, name string
	// inputs are the template's inputs, with source_repo and source_ref
	// among them for a template that takes the team's own repository.
	inputs map[string]string
	// upload, when set, is the team's uploaded files, committed as by.
	upload *upload.Set
	by     uploadCommit
	// createdBy is who the install's record says made it.
	createdBy string
}

// installStarted is an install started, or tried again.
type installStarted struct {
	app     App
	message string
	upload  *UploadResult
}

// installRefusal is why templates.install never takes t, whatever the
// server holds, or nil when it may: an app stack is installed app by app
// with apps.install (as name-<component>), and a credential from the
// team's vault is bound only by a person, in the console. templates.find
// reports a template it refuses as installable: false.
func installRefusal(t *templates.Template, name string) error {
	if t.AppStack() {
		var parts []string
		for _, c := range t.Components {
			parts = append(parts, fmt.Sprintf("%s-%s (recipe %s)", name, c.Name, c.Recipe))
		}
		return fmt.Errorf("%s is a set of ready-made apps, each installed as an app of its own: install them with apps.install, in this order: %s", t.Name, strings.Join(parts, ", "))
	}
	for _, c := range t.Credentials {
		if c.IsRequired() {
			return fmt.Errorf("%s needs a %s credential from the team's vault, which only a person can bind: install it from the console", t.Name, c.Type)
		}
	}
	return nil
}

// startTemplateInstall records a template install and starts its run, or
// tries a stopped run again.
func (g *Gateway) startTemplateInstall(ctx context.Context, ask installAsk) (installStarted, error) {
	keyName, name, inputs := ask.keyName, ask.name, ask.inputs
	if err := g.refuseHeld(); err != nil {
		return installStarted{}, err
	}
	if g.ipMode() {
		return installStarted{}, refuseIPMode("Deploying a template")
	}
	t, err := g.template(ask.template)
	if err != nil {
		return installStarted{}, err
	}
	started := func(id, msg string, up *UploadResult) (installStarted, error) {
		a, err := g.GetApp(ctx, id)
		return installStarted{app: a, message: msg, upload: up}, err
	}
	if err := installRefusal(t, name); err != nil {
		return installStarted{}, err
	}
	srcRepo, srcRef, inputs, err := sourceInputs(t, inputs)
	if err != nil {
		return installStarted{}, err
	}
	if ask.upload != nil {
		if err := checkUploadInstall(t, srcRepo, ask.upload); err != nil {
			return installStarted{}, err
		}
	}
	values, err := templateInputs(t, inputs)
	if err != nil {
		return installStarted{}, err
	}
	// The same name again: a run that stopped is tried again.
	if a, err := g.AppByName(ctx, name); err == nil {
		run, rerr := g.loadRun(a.ID)
		if rerr != nil {
			return installStarted{}, asServerError("the install's record could not be read", rerr)
		}
		if a.Template != t.Name || run == nil || run.Action != runInstall || run.State != runFailed {
			return installStarted{}, refuse(http.StatusConflict, "an app named %s already exists; choose another name", name)
		}
		if srcRepo != "" {
			if rs := planStep(run.Plan, templates.StepRepo, 0); rs == nil || rs.Repo == nil || rs.Repo.Import != srcRepo || rs.Repo.ImportRef != srcRef {
				return installStarted{}, refuse(http.StatusConflict, "the install %s was started with another source_repo or source_ref; call templates.install again without them to try it again, or remove it with apps.remove and install it again", name)
			}
		}
		if ask.upload != nil {
			return installStarted{}, refuse(http.StatusConflict, "the install %s has its files already; call templates.install again without files to try it again. Once it runs, replace its files with sites.upload", name)
		}
		for _, n := range sortedKeys(values) {
			if err := g.PutAppCredential(ctx, keyName, a.ID, TemplateInputNeed+"."+n, []byte(values[n])); err != nil {
				return installStarted{}, asServerError("the install's settings could not be saved", err)
			}
		}
		run.Key = keyName
		if !hasStep(run, stepAwait) {
			// Started before the change queue: its steps are made again in
			// the order that waits for a change; the repository and builds
			// made already are found again by their steps.
			run.Steps = installRunSteps(run.Plan)
		}
		if err := g.openRunChange(ctx, run, a); err != nil {
			return installStarted{}, err
		}
		if err := g.retryRun(run); err != nil {
			return installStarted{}, asServerError("the install could not be started again", err)
		}
		g.kickTemplates()
		g.audit(ctx, keyName, TemplatesInstallTool, fmt.Sprintf(`{"app":%q,"name":%q,"template":%q,"again":true}`, a.ID, a.Name, t.Name), StatusOK, "")
		return started(a.ID, "The install starts again from the step that failed. Follow it with apps.get.", nil)
	} else if !isNotFound(err) {
		return installStarted{}, asServerError("the apps could not be read", err)
	}
	if srcRepo != "" {
		if _, ok := g.Tool("gitea.repo_migrate"); !ok {
			return installStarted{}, refuse(http.StatusConflict, "this server's Gitea has no gitea.repo_migrate tool, so a repository cannot be copied into it; upgrade the server's building blocks, then call templates.install again")
		}
		if err := g.checkPublicHTTPS(ctx, templates.SourceRepoInput, srcRepo); err != nil {
			return installStarted{}, refuse(http.StatusBadRequest, "%s", err.Error())
		}
	}
	code, err := installCode(t, srcRepo, ask.upload, values)
	if err != nil {
		return installStarted{}, err
	}
	code.name, code.srcRef = name, srcRef
	p, err := g.planTemplate(ctx, keyName, t, code)
	if err != nil {
		return installStarted{}, err
	}
	a, err := g.createTemplateApp(ctx, keyName, AppInput{Name: name, Template: t.Name, CreatedBy: ask.createdBy, Hosts: p.PublicHosts()})
	if err != nil {
		return installStarted{}, g.toolCapacity(ctx, keyName, name, err)
	}
	// undo takes back what this call made: the app, and the repository
	// of its upload once committed.
	var uploadRepo *templates.RepoStep
	undo := func(err error) (installStarted, error) {
		if uploadRepo != nil {
			g.removeUploadRepo(ctx, keyName, uploadRepo, a.ID)
		}
		_ = g.DeleteApp(context.WithoutCancel(ctx), keyName, a.ID)
		return installStarted{}, err
	}
	for _, n := range sortedKeys(values) {
		if err := g.PutAppCredential(ctx, keyName, a.ID, TemplateInputNeed+"."+n, []byte(values[n])); err != nil {
			return undo(asServerError("the install's settings could not be saved", err))
		}
	}
	var uploaded *UploadResult
	if ask.upload != nil {
		st := planStep(p, templates.StepRepo, 0)
		sha, err := g.commitInstallUpload(ctx, keyName, st.Repo, t.Name, a.ID, ask.upload, ask.by)
		if err != nil {
			return undo(err)
		}
		uploadRepo = st.Repo
		st.UseUpload(sha)
		r := ask.upload.Result(st.Repo.Org+"/"+st.Repo.Name, sha)
		uploaded = &r
	}
	now := g.now().UTC()
	run := &templateRun{App: a.ID, Key: keyName, Action: runInstall, Plan: p, Steps: installRunSteps(p), State: runRunning, Started: now}
	if err := g.openRunChange(ctx, run, a); err != nil {
		return undo(err)
	}
	if err := g.saveRun(run); err != nil {
		return undo(asServerError("the install could not be recorded", err))
	}
	g.kickTemplates()
	msg := "The install has started: it makes its repository, whose push builds and scans it; once its change is live it prepares the install's space on the server and its ArgoCD application. Follow it with apps.get."
	switch {
	case srcRepo != "":
		msg = "The install has started: it copies " + srcRepo + " into Gitea and adds the build files it lacks, whose push builds and scans it; " +
			"once its change is live it prepares the install's space on the server and its ArgoCD application. Follow it with apps.get."
	case uploaded != nil:
		msg = fmt.Sprintf("The install has started: your %d files are the first commit of %s. It adds the build files your upload lacks, whose push builds and scans it; "+
			"once its change is live it prepares the install's space on the server and its ArgoCD application. Follow it with apps.get.", uploaded.Files, uploaded.Repo)
		if note := skippedNote(uploaded); note != "" {
			msg += " " + note
		}
	}
	if len(p.Notes) > 0 {
		msg += " " + strings.Join(p.Notes, " ")
	}
	return started(a.ID, msg, uploaded)
}

// checkUploadAsk refuses an install with uploaded files before the upload
// takes one of the server's upload slots (uploadGate) or is read: a
// template that takes no files, a name an app may not have, and a name
// already in use, which an upload can never retry. startTemplateInstall
// checks all of it again.
func (g *Gateway) checkUploadAsk(ctx context.Context, template, name string) error {
	t, err := g.template(template)
	if err != nil {
		return err
	}
	if !t.TakesOwnRepo() {
		return refuse(http.StatusBadRequest, "%s cannot take uploaded files: files are for templates such as website", t.Name)
	}
	if err := CheckAppName(name); err != nil {
		return refuse(http.StatusBadRequest, "%s", err.Error())
	}
	if _, err := g.AppByName(ctx, name); err == nil {
		return refuse(http.StatusConflict, "an app named %s already exists, so these files cannot make it; choose another name, or replace a running site's files with sites.upload", name)
	} else if !isNotFound(err) {
		return asServerError("the apps could not be read", err)
	}
	return nil
}

// checkUploadInstall refuses uploaded files for a template that does not
// take the team's own code, or together with source_repo, or with deploy
// files ArgoCD would refuse, or that look like a server app for a template
// that serves a website as files (source.static_site).
func checkUploadInstall(t *templates.Template, srcRepo string, set *upload.Set) error {
	if !t.TakesOwnRepo() {
		return refuse(http.StatusBadRequest, "%s cannot take uploaded files: files are for templates such as website", t.Name)
	}
	if srcRepo != "" {
		return refuse(http.StatusBadRequest, "files and %s cannot be used together: give the files, or the repository's address", templates.SourceRepoInput)
	}
	if err := checkUploadDeploy(set); err != nil {
		return err
	}
	return refuseCodeUpload(t, set)
}

// templateAnswer is the install's view with a message, and the commit its
// uploaded files became, if any.
func (g *Gateway) templateAnswer(ctx context.Context, id, msg string, up *UploadResult) (json.RawMessage, error) {
	a, err := g.GetApp(ctx, id)
	if err != nil {
		return nil, err
	}
	ans := map[string]any{"app": g.viewOf(a), "message": msg}
	if up != nil {
		ans["upload"] = up
	}
	if run, err := g.loadRun(id); err == nil && run != nil && run.Change > 0 {
		if ch, err := g.store.Change(run.Change); err == nil {
			addChange(ans, ch)
			ans["done"] = false
			if ch.State != model.ChangeLive {
				ans["message"] = msg + " " + model.ChangeHeldNote(ch)
			}
		}
	}
	return json.Marshal(ans)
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

// planCode is what an install is planned with besides the template: its
// name, and the code it brings (a repository to copy, or uploaded files)
// with the ports read from that code (templates.Template.CodePorts).
type planCode struct {
	name    string
	srcRepo string
	srcRef  string
	upload  bool
	ports   map[string]int
}

// installCode is the code an install of t brings and the ports read from
// it: the repository srcRepo, or the uploaded files set (nil for none),
// with the template's inputs values. A template that builds the team's own
// Dockerfile needs one of them, and its port from the files or an input.
func installCode(t *templates.Template, srcRepo string, set *upload.Set, values map[string]string) (planCode, error) {
	if t.OwnDockerfile() && srcRepo == "" && set == nil {
		return planCode{}, refuse(http.StatusBadRequest, "%s", t.NeedsCode().Error())
	}
	var files templates.RepoFiles
	if set != nil {
		files = uploadFiles(set)
	}
	ports, err := t.CodePorts(files, values)
	if err != nil {
		return planCode{}, refuse(http.StatusBadRequest, "%s", err.Error())
	}
	return planCode{srcRepo: srcRepo, upload: set != nil, ports: ports}, nil
}

// planTemplate plans t as an install with code against the server as it
// is now: its apps and hosts, its building blocks, and the repositories
// and ArgoCD applications that exist. It refuses what the install cannot
// do by itself, with what a person must do first.
func (g *Gateway) planTemplate(ctx context.Context, keyName string, t *templates.Template, code planCode) (*templates.Plan, error) {
	name := code.name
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
	pin := templates.PlanInput{Name: name, Domain: g.opts.Domain, Catalog: g.recipes, Available: templates.Platform, SourceRepo: code.srcRepo, SourceRef: code.srcRef,
		Upload: code.upload, Ports: code.ports}
	g.mu.RLock()
	for b := range g.bundles {
		pin.Installed = append(pin.Installed, b)
	}
	g.mu.RUnlock()
	sort.Strings(pin.Installed)
	for _, a := range apps {
		pin.Taken.Apps = append(pin.Taken.Apps, a.Name)
	}
	if pin.Taken.Hosts, err = g.recordedHosts(apps); err != nil {
		return nil, err
	}
	pin.Taken.Hosts = append(pin.Taken.Hosts, g.ingressHosts(ctx)...)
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
		if st.Kind == templates.StepRepo && (st.Repo == nil || st.Repo.Git != "") {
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

// installRunSteps are an install's steps: the repository and the first
// builds, then the wait for the install's change, then the cluster work,
// the ArgoCD applications (pinned to the build) and each one running.
// Nothing runs on the server before the change is live.
func installRunSteps(p *templates.Plan) []templateStep {
	var out []templateStep
	add := func(kind templates.StepKind, step string) {
		n := 0
		for _, st := range p.Steps {
			if st.Kind != kind {
				continue
			}
			out = append(out, templateStep{Kind: step, N: n, Title: st.Title, State: runWaiting})
			n++
		}
	}
	add(templates.StepRepo, stepRepo)
	add(templates.StepBuild, stepBuild)
	out = append(out, templateStep{Kind: stepAwait, Title: "Wait for the install's change to be approved and go live", State: runWaiting},
		templateStep{Kind: stepCluster, Title: "Prepare the install's own space on the server, its settings and its address", State: runWaiting})
	add(templates.StepDeploy, stepDeploy)
	n := 0
	for _, st := range p.Steps {
		if st.Kind == templates.StepDeploy && st.Deploy != nil {
			out = append(out, templateStep{Kind: stepLive, N: n, Title: "Wait for " + st.Deploy.App + " to run", State: runWaiting})
			n++
		}
	}
	return out
}

// hasStep reports whether a run has a step of kind.
func hasStep(run *templateRun, kind string) bool {
	return slices.ContainsFunc(run.Steps, func(s templateStep) bool { return s.Kind == kind })
}

// removeRunSteps are a remove's steps.
func removeRunSteps(purge bool) []templateStep {
	what := "Remove the install's space on the server; its data is kept until it is removed again with purge"
	ref := ""
	if purge {
		what, ref = "Remove the install's space on the server and delete its data", "purge"
	}
	return []templateStep{
		{Kind: stepAwait, Title: "Wait for the remove's change to be approved and go live", State: runWaiting},
		{Kind: stepUndeploy, Title: "Stop ArgoCD deploying the install", State: runWaiting},
		{Kind: stepUncluster, Title: what, State: runWaiting, Ref: ref},
		{Kind: stepForget, Title: "Forget the install's record when nothing of it is kept", State: runWaiting},
	}
}

// removeTemplateApp starts the remove of a template install (apps.remove):
// the same steps as the console's remove.
//
// An install that only waits for its change (waiting for approval, or
// approved and waiting for its time) is removed all the same: nothing of
// it runs on the server yet, so its change is closed and the remove takes
// its place. Only an install truly at work (building, or being set up on
// the server) refuses, with what it is doing and what to do.
func (g *Gateway) removeTemplateApp(ctx context.Context, keyName string, a App, purge bool) (json.RawMessage, error) {
	// The runner moves no run on meanwhile: the install's run is read,
	// replaced and its change closed as one step.
	g.tmplRuns.mu.Lock()
	defer g.tmplRuns.mu.Unlock()
	run, err := g.loadRun(a.ID)
	if err != nil {
		return nil, err
	}
	var dropped int64 // the install's change the remove closes
	if run != nil && run.State == runRunning {
		if run.Action == runRemove {
			return g.templateAnswer(ctx, a.ID, "The remove is already running. Follow it with apps.get.", nil)
		}
		n, err := g.installOnlyWaits(run, a)
		if err != nil {
			return nil, err
		}
		dropped = n
	}
	if run == nil || run.Plan == nil {
		// Made in the console: the console keeps its plan and its own
		// record of it, so a person removes it there.
		return nil, refuse(http.StatusConflict, "%s was installed in the console, so it is removed there: a person removes it on its page in the console.", a.Name)
	}
	if a.State == "removed" && (!a.DataKept || !purge) {
		return nil, refuse(http.StatusConflict, "%s is already removed", a.Name)
	}
	next := &templateRun{App: a.ID, Key: keyName, Action: runRemove, Purge: purge, Plan: run.Plan, Steps: removeRunSteps(purge), State: runRunning, Started: g.now().UTC()}
	if err := g.openRunChange(ctx, next, a); err != nil {
		return nil, err
	}
	if err := g.saveRun(next); err != nil {
		return nil, fmt.Errorf("the remove could not be recorded: %w", err)
	}
	if dropped > 0 {
		// The install never reached the server: its change can't go live
		// any more. One that moved on meanwhile (going live) is left to
		// its release, which deploys nothing without the install's run.
		if err := g.closeChange(dropped, fmt.Sprintf(model.ChangeClosedByRemoval, next.Change)); err != nil && !errors.Is(err, store.ErrChangeMoved) {
			g.changeLog().WarnContext(ctx, "changes: the change of an install that was removed could not be closed; removing the app closes it", "change", dropped, "err", err.Error())
		}
	}
	g.kickTemplates()
	g.audit(ctx, keyName, "templates.remove", fmt.Sprintf(`{"app":%q,"name":%q,"purge":%t}`, a.ID, a.Name, purge), StatusOK, "")
	msg := "The remove is asked for: once its change goes live, ArgoCD stops deploying the install, then its space on the server goes; its data is kept until it is removed again with purge. Its repository stays in Gitea. Follow it with apps.get."
	if purge {
		msg = "The remove is asked for: once its change goes live, ArgoCD stops deploying the install, then its space on the server and its data go. Its repository stays in Gitea. Follow it with apps.get."
	}
	if dropped > 0 {
		msg = fmt.Sprintf("The install was only waiting for change #%d, so that change is closed and nothing of it will go live. ", dropped) + msg
	}
	return g.templateAnswer(ctx, a.ID, msg, nil)
}

// removeWhileHeldWords tells an AI that an install waiting for its change
// can still be removed.
const removeWhileHeldWords = "To drop the install instead, remove it with apps.remove: that closes its change."

// installOnlyWaits says whether install run of a can make way for a
// remove: it returns the run's change, which only holds the install back
// (waiting for approval, or approved and waiting for its time), so nothing
// of it runs on the server yet. An install at work is refused: what it is
// doing, since when, and what to do.
func (g *Gateway) installOnlyWaits(run *templateRun, a App) (int64, error) {
	i := slices.IndexFunc(run.Steps, func(s templateStep) bool { return s.State != runDone })
	if i < 0 {
		return 0, refuseFor(ReasonBusy, http.StatusConflict, "%s is finishing its install. Try apps.remove again in a few seconds.", a.Name)
	}
	sp := run.Steps[i]
	since := run.Started
	if !sp.Started.IsZero() {
		since = sp.Started
	}
	at := model.ChangeTimeWords(since)
	switch sp.Kind {
	case stepAwait:
		ch, err := g.store.Change(run.Change)
		if err != nil {
			return 0, asServerError("the install's change could not be read", err)
		}
		if model.ChangeHolds(ch) {
			return ch.Number, nil
		}
		return 0, refuseFor(ReasonBusy, http.StatusConflict, "%s is going live now (change #%d, approved). Wait for it to finish, which apps.get shows, then remove the app.", a.Name, ch.Number)
	case stepBuild:
		if b, ok := g.runningBuild(run, sp); ok {
			began := b.CreatedAt
			if !b.StartedAt.IsZero() {
				began = b.StartedAt
			}
			return 0, refuseFor(ReasonBusy, http.StatusConflict, "A build of %s is running (build %d, started %s). Wait for it to finish, or cancel it with builds.cancel (id %d), then remove the app.", a.Name, b.ID, model.ChangeTimeWords(began), b.ID)
		}
		return 0, refuseFor(ReasonBusy, http.StatusConflict, "The first build of %s is running (since %s). Wait for it to finish, which apps.get shows, or cancel it with builds.cancel (its id is in builds.list), then remove the app.", a.Name, at)
	}
	return 0, refuseFor(ReasonBusy, http.StatusConflict, "%s is being set up now (step “%s”, since %s). Wait for it to finish or stop, which apps.get shows, then remove the app.", a.Name, sp.Title, at)
}

// runningBuild is the build of the queue that build step sp follows and
// that has not ended, if one is known.
func (g *Gateway) runningBuild(run *templateRun, sp templateStep) (model.Build, bool) {
	bs := planStep(run.Plan, templates.StepBuild, sp.N)
	_, sha, ok := strings.Cut(sp.Ref, ":")
	if bs == nil || bs.Build == nil || !ok || sha == "" {
		return model.Build{}, false
	}
	builds, err := g.store.BuildsForCommit(bs.Build.Repo, sha)
	if err != nil {
		return model.Build{}, false
	}
	for i := len(builds) - 1; i >= 0; i-- {
		if b := builds[i]; !b.Final() && (bs.Build.Component == "" || b.Component == bs.Build.Component) {
			return b, true
		}
	}
	return model.Build{}, false
}

// templateProgress is what an AI sees of an install's run. Detail is in
// the customer's words; Next, on a run that stopped, is what the AI does
// about it.
type templateProgress struct {
	Action string   `json:"action"`
	State  string   `json:"state"`
	Detail string   `json:"detail,omitempty"`
	Next   string   `json:"next,omitempty"`
	Steps  []string `json:"steps"`
}

// progressOf is the run of the template install id, or nil.
func (g *Gateway) progressOf(id string) *templateProgress {
	run, err := g.loadRun(id)
	if err != nil || run == nil {
		return nil
	}
	p := &templateProgress{Action: run.Action, State: run.State, Detail: run.Detail, Next: run.Next}
	for _, s := range run.Steps {
		p.Steps = append(p.Steps, s.State+": "+s.Title)
	}
	if !slices.Contains([]string{runRunning, runDone, runFailed}, p.State) {
		p.State = runRunning
	}
	return p
}
