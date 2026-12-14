package engine

// Template installs (Ruling T6 of docs/specs/2026-12-04-hatchyard-templates.md):
// the console runs a template's plan step by step; the steps that need the
// cluster come here as one {kind: template} request. The engine checks the
// request's work against the template built into this binary (CheckWork),
// then makes, in the install's own namespace and with the install's app
// id on every object: the hardened namespace with its quota, limit range
// and network policy; the install's ArgoCD AppProject; the recipe
// components (installed the way requires are); each built component's
// Secret <component>-env with its references resolved here, so no secret
// leaves the box; and the Ingresses of its public hosts after checking them
// against every Ingress on the stack. Running it again is safe: every
// object is applied, generated values are reused, and what this render no
// longer has is pruned.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"strings"

	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/engine/generate"
	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/recipes"
	"github.com/hatch-work/hatchyard/internal/templates"
)

// ProjectCluster is what a template install needs beyond Cluster: the
// install's ArgoCD AppProject, through its own closed path, and stopping
// what runs in its namespace. *cluster.Kube is one.
type ProjectCluster interface {
	ApplyAppProject(ctx context.Context, appID string, obj map[string]any) error
	DeleteAppProject(ctx context.Context, name, appID string) error
	StopWorkloads(ctx context.Context, ns, appID string) error
}

// RunTemplate carries out one template request: add (also how it is run
// again) or remove. The error is already scrubbed, and logged with what
// the request was about. The install's state is reported to the gateway
// as it goes.
func (e *Engine) RunTemplate(ctx context.Context, req gateway.InstallRequest, tmplFS fs.FS) (Result, error) {
	var app gateway.App
	res, err := e.runTemplate(ctx, req, tmplFS, &app)
	if err != nil {
		recipe := app.Template
		if req.Template != nil {
			recipe = req.Template.Template
		}
		e.logFailure(ctx, req, app.Name, recipe, err)
	}
	return res, err
}

// runTemplate is RunTemplate; it fills in seen with the install as soon
// as it is read.
func (e *Engine) runTemplate(ctx context.Context, req gateway.InstallRequest, tmplFS fs.FS, seen *gateway.App) (Result, error) {
	r := &run{e: e}
	if req.Kind != "template" || req.App == "" {
		return Result{}, errors.New("this is not a template request")
	}
	pc, ok := e.Cluster.(ProjectCluster)
	if !ok {
		return Result{}, errors.New("this cluster connection cannot manage ArgoCD projects; this is a bug in hatchyard")
	}
	app, err := e.Gateway.App(ctx, req.App)
	if err != nil {
		return Result{}, fmt.Errorf("could not read install %s from the gateway: %w", req.App, err)
	}
	*seen = app
	if app.Template == "" {
		return Result{}, fmt.Errorf("%s is not a template install", app.Name)
	}
	if app.Namespace != cluster.AppNamespacePrefix+app.Name {
		return Result{}, fmt.Errorf("install %s has namespace %s, not %s%s", app.Name, app.Namespace, cluster.AppNamespacePrefix, app.Name)
	}
	switch req.Action {
	case "remove":
		// The gateway removed the install's ArgoCD applications when the
		// removal went live: with the data (purge) what they deployed
		// went with them; keeping it, they were only forgotten, and what
		// they ran is stopped here, its volumes kept.
		if err := pc.DeleteAppProject(ctx, app.Namespace, app.ID); err != nil {
			return Result{}, errors.New(r.scrub(err.Error()))
		}
		if !req.Purge {
			if err := pc.StopWorkloads(ctx, app.Namespace, app.ID); err != nil {
				return Result{}, errors.New(r.scrub(err.Error()))
			}
		}
		return Result{}, e.remove(ctx, r, app, req.Purge)
	case gateway.RoutesAction:
		return e.routes(ctx, r, app, func() (Result, error) { return e.template(ctx, r, pc, app, req.Template, tmplFS) })
	case "add":
	default:
		return Result{}, fmt.Errorf("the action %q is not add, routes or remove", req.Action)
	}
	e.report(ctx, r, app.ID, gateway.AppStatus{State: "installing", Message: "setting up the cluster part"})
	res, err := e.template(ctx, r, pc, app, req.Template, tmplFS)
	if err != nil {
		msg := r.scrub(err.Error())
		e.report(ctx, r, app.ID, gateway.AppStatus{State: "failed", Message: msg})
		return Result{}, errors.New(msg)
	}
	e.report(ctx, r, app.ID, gateway.AppStatus{State: "running", Message: "the namespace, its parts, settings and addresses are ready; the first build deploys the code", Hosts: res.Hosts})
	return res, nil
}

func (e *Engine) template(ctx context.Context, r *run, pc ProjectCluster, app gateway.App, w *gateway.TemplateWork, tmplFS fs.FS) (Result, error) {
	types := e.Types
	if types == nil {
		types = recipes.BuiltinTypes
	}
	all, err := recipes.LoadAll(e.Recipes, types)
	if err != nil {
		return Result{}, fmt.Errorf("the recipes built into hatchyard on this box do not load: %w", err)
	}
	tmpls, err := templates.LoadShipped(tmplFS, all, types)
	if err != nil {
		return Result{}, fmt.Errorf("the templates built into hatchyard on this box do not load: %w", err)
	}
	t, ok := tmpls[app.Template]
	if !ok {
		return Result{}, fmt.Errorf("the template %s is not built into hatchyard on this box. Update hatchyard on the box if the console's is newer", app.Template)
	}
	if w == nil {
		return Result{}, errors.New("the request carries no plan")
	}
	if w.Install != app.Name {
		return Result{}, fmt.Errorf("the plan is for %s, but the install is %s", w.Install, app.Name)
	}
	if err := templates.CheckWork(t, w, e.Domain); err != nil {
		return Result{}, err
	}
	ns := app.Namespace

	secrets, err := e.Gateway.AppSecrets(ctx, app.ID)
	if err != nil {
		return Result{}, fmt.Errorf("could not read the install's values from the gateway: %w", err)
	}
	if secrets.Generated == nil {
		secrets.Generated = map[string]string{}
	}
	if secrets.HashKey == "" {
		return Result{}, errors.New("the gateway sent no hash key for the install")
	}
	for _, fields := range secrets.Creds {
		for _, v := range fields {
			r.remember(v)
		}
	}
	for _, v := range secrets.Generated {
		r.remember(v)
	}

	// The recipe components, resolved the way requires are.
	var nodes []*node
	byComponent := map[string]*recipes.Resolved{}
	for _, a := range w.Apps {
		rec, ok := all[a.Recipe]
		if !ok {
			return Result{}, fmt.Errorf("%s needs the recipe %s, which is not built into hatchyard on this box", a.Component, a.Recipe)
		}
		if rec.Bootstrap != nil && a.Setup != "none" {
			return Result{}, fmt.Errorf("%s (%s) has a first-run setup of its own, which a template cannot run yet", a.Component, rec.Name)
		}
		if len(rec.RequiredCredentialFields()) > 0 {
			return Result{}, fmt.Errorf("%s (%s) needs a credential of its own, which a template cannot give it yet", a.Component, rec.Name)
		}
		if rec.Source.Image == "" {
			return Result{}, fmt.Errorf("%s (%s) is built from source, which this hatchyard cannot do yet", a.Component, rec.Name)
		}
		if err := recipes.CheckInputs(rec, a.Size, a.Config); err != nil {
			return Result{}, fmt.Errorf("%s: %w", a.Component, err)
		}
		res, err := e.resolve(ctx, r, all, rec, app, secrets, a.App, a.Size, a.Config, nil, 1, &nodes)
		if err != nil {
			return Result{}, err
		}
		byComponent[a.Component] = res
	}

	// Hosts: none of the install's may be served by anything else.
	existing, err := e.Cluster.IngressHosts(ctx)
	if err != nil {
		return Result{}, err
	}
	var others []string
	for _, h := range existing {
		if h.Namespace != ns {
			others = append(others, h.Host)
		}
	}
	var resolvedHosts recipes.Resolved
	for _, h := range w.Hosts {
		for i, x := range h.Hosts {
			resolvedHosts.Hosts = append(resolvedHosts.Hosts, recipes.ResolvedHost{Host: x, Port: h.Component, Extra: i > 0})
		}
	}
	if err := resolvedHosts.CheckHosts(others); err != nil {
		return Result{}, err
	}
	for _, n := range nodes {
		if err := n.resolved.CheckHosts(others); err != nil {
			return Result{}, err
		}
	}
	// The building blocks its components run on, installed and ready
	// first; routes only run on what is there.
	if !r.routesOnly {
		if err := e.ensureBlocks(ctx, r, app.Name, nodes); err != nil {
			return Result{}, err
		}
	}

	// Generate: the namespace's guards, the recipe components, the env
	// Secrets and the Ingresses. Every object carries the install's id.
	ips, err := e.Cluster.NodeIPs(ctx)
	if err != nil {
		return Result{}, err
	}
	var deps []*recipes.Resolved
	for _, n := range nodes {
		deps = append(deps, n.resolved)
	}
	guards, err := generate.TemplateGuards(ns, app.Name, generate.TemplateQuota{CPU: w.Quota.CPU, Memory: w.Quota.Memory, Ephemeral: w.Quota.Ephemeral, Pods: w.Quota.Pods},
		deps, w.IngressPorts, ips)
	if err != nil {
		return Result{}, err
	}
	var sets [][]generate.Object
	for _, n := range nodes {
		objs, err := generate.Generate(n.resolved, generate.App{IngressClass: e.IngressClass, Wildcard: e.Wildcard, NodeIPs: ips, Dependency: true})
		if err != nil {
			return Result{}, fmt.Errorf("could not build %s's objects: %w", n.resolved.App, err)
		}
		n.objects = objs
		sets = append(sets, objs)
	}
	var envs []generate.Object
	for _, env := range w.Env {
		data, err := e.resolveEnv(r, t, env, byComponent, secrets)
		if err != nil {
			return Result{}, err
		}
		o, err := generate.EnvSecret(ns, app.Name, env.Secret, data)
		if err != nil {
			return Result{}, err
		}
		envs = append(envs, o)
	}
	class := e.IngressClass
	if class == "" {
		class = "traefik"
	}
	var ings []generate.Object
	res := Result{Hosts: []string{}, URLs: []string{}}
	for _, h := range w.Hosts {
		for _, ing := range templates.HostIngressObjects(app.Name, h.Service, h.Hosts, class, e.Wildcard) {
			o, err := generate.IngressObject(ing)
			if err != nil {
				return Result{}, err
			}
			ings = append(ings, o)
		}
		for _, x := range h.Hosts {
			res.Hosts = append(res.Hosts, x)
			res.URLs = append(res.URLs, "https://"+x)
		}
	}
	// Who can reach and open it: the allow list and the door on every
	// Ingress, the Middlewares with the guards, which go first.
	every := append(append([][]generate.Object{guards}, sets...), envs, ings)
	if every, err = generate.Reach(ns, app.Name, app.AllowMode, app.AllowCIDRs(), app.Access, tunnelOf(app), every); err != nil {
		return Result{}, err
	}
	guards, envs, ings = every[0], every[len(every)-2], every[len(every)-1]
	for i, n := range nodes {
		n.objects = every[1+i]
	}
	sets = every[1 : 1+len(nodes)]
	if err := generate.CheckNames(append(append(append(sets, guards), envs), ings)...); err != nil {
		return Result{}, err
	}
	rendered := map[string]bool{}
	label := func(objs []generate.Object) {
		for i := range objs {
			l := objs[i].GetLabels()
			if l == nil {
				l = map[string]string{}
			}
			l[cluster.AppIDLabel] = app.ID
			objs[i].SetLabels(l)
			rendered[objs[i].GetKind()+"/"+objs[i].GetName()] = true
		}
	}
	for _, n := range nodes {
		for _, o := range n.objects {
			if o.GetKind() == "Namespace" {
				return Result{}, fmt.Errorf("the generator made a namespace for component %s", n.resolved.App)
			}
		}
		label(n.objects)
	}
	label(guards)
	label(envs)
	label(ings)
	if r.routesOnly {
		return e.applyRoutes(ctx, r, app, ns, append(append([][]generate.Object{guards}, sets...), ings))
	}

	// Apply: the namespace through its own closed path, the project
	// through its own, then the rest in order.
	r.logf("Preparing namespace %s…", ns)
	held, err := e.Cluster.EnsureAppNamespace(ctx, ns, app.ID, generate.TemplateNamespaceLabels(app.Name))
	if err != nil {
		return Result{}, err
	}
	if held != "" {
		// An install from before restricted, whose pods or pod templates
		// (its team's own deploy/ files) would not start again under it.
		// Every run checks again and logs it to the operator's agent log
		// for as long as it holds; the customer's status does not show
		// it, since there is nothing they need to do now.
		r.logf("%s", held)
	}
	e.report(ctx, r, app.ID, gateway.AppStatus{State: "installing", Message: "namespace ready", Placed: true})
	if err := e.Cluster.KeepAppData(ctx, ns, app.ID); err != nil {
		return Result{}, err
	}
	r.logf("Limiting what ArgoCD may deploy for %s to namespace %s…", app.Name, ns)
	if err := pc.ApplyAppProject(ctx, app.ID, templates.Project(app.Name, ns, w.RepoURL)); err != nil {
		return Result{}, err
	}
	apply := func(what string, objs []generate.Object) error {
		if len(objs) == 0 {
			return nil
		}
		manifests, err := generate.YAML(objs)
		if err != nil {
			return err
		}
		r.logf("%s", what)
		return e.Cluster.Apply(ctx, ns, manifests)
	}
	if err := apply("Applying the namespace's limits and network rules…", guards); err != nil {
		return Result{}, err
	}
	for _, n := range nodes {
		if err := apply(fmt.Sprintf("Applying %s (%s %s)…", n.resolved.App, n.recipe.Name, n.recipe.Version), n.objects); err != nil {
			return Result{}, err
		}
		if err := e.wait(ctx, r, ns, n); err != nil {
			return Result{}, err
		}
	}
	if err := apply("Writing the settings of "+strings.Join(envNames(w), ", ")+"…", envs); err != nil {
		return Result{}, err
	}
	if err := apply("Publishing "+strings.Join(res.Hosts, ", ")+"…", ings); err != nil {
		return Result{}, err
	}
	pruned, err := e.Cluster.PruneApp(ctx, ns, app.ID, rendered)
	if err != nil {
		return Result{}, err
	}
	for _, p := range pruned {
		r.logf("Deleted %s, which this install no longer has.", p)
	}
	r.logf("The cluster part of %s is ready.", app.Name)
	return res, nil
}

func envNames(w *gateway.TemplateWork) []string {
	var out []string
	for _, e := range w.Env {
		out = append(out, e.Component)
	}
	if len(out) == 0 {
		out = []string{"no component"}
	}
	return out
}

// resolveEnv fills one built component's settings: ${dep...} from the
// recipe components' exports, ${input...} from the install's inputs (or
// the template's default), and credentials from the bound values. A
// credential field with no value is left out when the credential is
// optional, and refused when it is required.
func (e *Engine) resolveEnv(r *run, t *templates.Template, env gateway.TemplateEnv, deps map[string]*recipes.Resolved, secrets gateway.AppSecrets) (map[string]string, error) {
	out := map[string]string{}
	keys := make([]string, 0, len(env.Env))
	for k := range env.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v, err := templates.Expand(env.Env[k], func(ref templates.Ref) (string, error) {
			switch ref.Kind {
			case "dep":
				d, ok := deps[ref.Path[0]]
				if !ok || len(ref.Path) < 2 {
					return "", fmt.Errorf("%s reads %s, which is not a recipe component", env.Component, ref)
				}
				x, ok := d.Exports[ref.Path[1]]
				if !ok {
					return "", fmt.Errorf("%s reads %s, which %s does not export", env.Component, ref, ref.Path[0])
				}
				return x.Value, nil
			case "input":
				if v, ok := secrets.Creds[gateway.TemplateInputNeed][ref.Path[0]]; ok {
					return v, nil
				}
				if in, ok := t.Inputs[ref.Path[0]]; ok && in.Default != nil {
					return *in.Default, nil
				}
				return "", fmt.Errorf("%s reads %s, which was not given at install", env.Component, ref)
			}
			return "", fmt.Errorf("%s reads %s, which is not resolved on the box", env.Component, ref)
		})
		if err != nil {
			return nil, err
		}
		r.remember(v)
		out[k] = v
	}
	required := map[string]bool{}
	for _, c := range t.Credentials {
		if c.For == env.Component && c.IsRequired() {
			required[c.Type] = true
		}
	}
	// The gateway splits a value's name at its first dot; a type may hold
	// one itself (openai.api_key), so names are compared whole.
	byName := map[string]string{}
	for need, fields := range secrets.Creds {
		for f, v := range fields {
			byName[need+"."+f] = v
		}
	}
	for k, ref := range env.Creds {
		i := strings.LastIndex(ref, ".")
		if i <= 0 {
			return nil, fmt.Errorf("%s: %q is not <type>.<field>", env.Component, ref)
		}
		typ, field := ref[:i], ref[i+1:]
		v := byName[ref]
		if v == "" {
			if required[typ] {
				return nil, fmt.Errorf("%s needs the %s credential's %s, which the install has no value for; bind the credential in the console", env.Component, typ, field)
			}
			continue
		}
		out[k] = v
	}
	return out, nil
}
