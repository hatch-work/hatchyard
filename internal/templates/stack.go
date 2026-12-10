package templates

import (
	"fmt"
	"slices"
	"strings"

	"github.com/hatch-work/hatchyard/internal/recipes"
)

// planAppStack plans an app stack: the building blocks its apps need that
// the workspace lacks, the credentials each app's recipe asks
// for and the stack does not wire, then one StepApp per component in the
// order written, which is the install order. Each app brings its own copy
// of what its recipe requires, installed before it in its own space, as a
// single install does (Brings); what an app takes from another (its
// wires) only ever comes from an app written before it. No namespace, repository, deploy, host or build step:
// each app gets its own space and address from the ordinary app path.
func (t *Template) planAppStack(in PlanInput) (*Plan, error) {
	if vs := CheckCatalog(t, in.Catalog); len(vs) > 0 {
		return nil, vs
	}
	if in.MaxApps > 0 && len(in.Taken.Apps)+len(t.Components) > in.MaxApps {
		return nil, &AppLimitError{Have: len(in.Taken.Apps), Adds: len(t.Components), Max: in.MaxApps, What: t.titleOrName()}
	}
	p := &Plan{Template: t.Name, Name: in.Name, Hosts: map[string]string{}, Tools: slices.Clone(t.AI.Tools), Prompts: slices.Clone(t.AI.Prompts)}
	// First the building blocks the apps need on the cluster and the
	// workspace lacks (Argo Rollouts for an app that upgrades blue/green),
	// so no app is installed before what it runs on is ready.
	p.Steps = append(p.Steps, platformSteps(t.recipeBlocks(in.Catalog), in)...)
	var apps []Step
	// taken grows with each app's hosts, so two apps of one recipe in the
	// stack get two addresses.
	taken := slices.Clone(in.Taken.Hosts)
	for _, c := range t.Components {
		app := StackApp(in.Name, c.Name)
		if len(app) > MaxAppName {
			return nil, fmt.Errorf("the app for %s would be called %s, which is longer than %d characters; choose an install name of at most %d characters",
				c.Name, app, MaxAppName, MaxAppName-len(c.Name)-1)
		}
		if recipes.IsReservedHost(app) {
			return nil, fmt.Errorf("%s is a name Hatchyard keeps for itself; choose another install name", app)
		}
		if slices.Contains(in.Taken.Apps, app) {
			return nil, fmt.Errorf("there is already an app named %s on this workspace; choose another install name", app)
		}
		r := in.Catalog[c.Recipe]
		wires, err := t.planWires(c, r, in)
		if err != nil {
			return nil, err
		}
		var wired []string
		for _, w := range wires {
			wired = append(wired, w.To)
		}
		for _, n := range r.Needs {
			if recipes.WiredNeed(wired, n.As) {
				continue // the stack fills it from another of its apps
			}
			have := slices.Contains(in.Vault, n.Type)
			s := Step{Kind: StepCredential, Title: fmt.Sprintf("Bind the team's %s to %s", n.Type, c.Name),
				Credential: &CredentialStep{Type: n.Type, Component: c.Name, Required: !n.Optional, InVault: have}}
			if !have && !n.Optional {
				s.Blocked = fmt.Sprintf("add a %s credential to the team's vault first: %s needs one", n.Type, c.Name)
			}
			p.Steps = append(p.Steps, s)
		}
		size := c.Size
		if size == "" {
			size = "small"
		}
		cfg := map[string]string{}
		for k, v := range c.Config {
			cfg[k] = v
		}
		for _, w := range wires {
			if w.Address != "" {
				cfg[strings.TrimPrefix(w.To, recipes.WireConfig+".")] = w.Address
			}
		}
		setup := "manual"
		if r.Bootstrap != nil {
			setup = "automatic"
		}
		a := &AppStep{Component: c.Name, App: app, Recipe: c.Recipe, Version: c.Version, Size: size, Config: cfg, Brings: brings(r, in.Catalog, 0), Setup: setup, Wires: wires}
		if in.Domain != "" {
			// The app's address: its recipe's, or one of its own when another
			// app or tool serves that already.
			if a.Prefixes, err = recipes.ChoosePrefixes(r, app, in.Domain, nil, taken); err != nil {
				return nil, err
			}
			want := recipes.PlannedHosts(r, app, in.Domain, nil)
			got := recipes.PlannedHosts(r, app, in.Domain, a.Prefixes)
			for i := range got {
				if got[i] != want[i] {
					p.Notes = append(p.Notes, fmt.Sprintf("%s is used by another app already, so %s will be at %s.", want[i], app, got[i]))
				}
			}
			taken = append(taken, got...)
			if len(a.Prefixes) == 0 {
				a.Prefixes = nil
			}
		}
		apps = append(apps, Step{Kind: StepApp, Title: appTitle(a, in.Catalog), App: a})
	}
	p.Steps = append(p.Steps, apps...)
	p.Done = t.stackDone(apps)
	return p, nil
}

// AppLimitError is an app stack that would take the workspace past its
// ceiling on apps (PlanInput.MaxApps), a guard against runaway installs.
type AppLimitError struct {
	Have, Adds, Max int
	// What is the stack's title.
	What string
}

func (e *AppLimitError) Error() string {
	return fmt.Sprintf("this workspace holds %d apps, and %s would add %d, past its limit of %d apps, which guards against runaway installs. An operator can raise it",
		e.Have, e.What, e.Adds, e.Max)
}

// AppWire is one value an app of a stack takes from an app installed
// before it: never the value itself, which the gateway opens for the
// agent only.
type AppWire struct {
	// To is where the value goes, as the gateway names it:
	// "<need>.<field>", "settings.<name>" or "config.<name>".
	To string
	// From is the giving component, and FromApp its app's name.
	From, FromApp string
	// Value is the giving app's bootstrap output, or url, host or port.
	Value string
	// Address is the value of a plain setting (config.<name>): the giving
	// app's address inside the cluster, which is no secret. Empty for
	// every other wire.
	Address string
}

// planWires are component c's wires, checked against the catalog, in key
// order.
func (t *Template) planWires(c Component, r *recipes.Recipe, in PlanInput) ([]AppWire, error) {
	var out []AppWire
	for _, k := range sortedKeys(c.Wire) {
		comp, value := wireSource(c.Wire[k])
		src, ok := t.component(comp)
		if !ok {
			return nil, fmt.Errorf("%s takes %s from %s, which is not in the stack", c.Name, k, comp)
		}
		tg, err := WireTarget(r, k)
		if err != nil {
			return nil, err
		}
		w := AppWire{To: tg.String(), From: comp, FromApp: StackApp(in.Name, comp), Value: value}
		if tg.Setting != "" {
			if w.Address, err = recipes.WireAddress(w.FromApp, in.Catalog[src.Recipe], value); err != nil {
				return nil, err
			}
		}
		out = append(out, w)
	}
	return out, nil
}

// wireWords says what an app takes from the others, such as "takes the
// API token of team-docs".
func wireWords(ws []AppWire) string {
	by := map[string][]string{}
	var order []string
	for _, w := range ws {
		if _, ok := by[w.FromApp]; !ok {
			order = append(order, w.FromApp)
		}
		what := strings.ReplaceAll(w.Value, "_", " ")
		switch w.Value {
		case recipes.OutputAPIToken:
			what = "API token"
		case recipes.WireURL, recipes.WireHost, recipes.WirePort:
			what = "address"
		}
		if !slices.Contains(by[w.FromApp], what) {
			by[w.FromApp] = append(by[w.FromApp], what)
		}
	}
	var parts []string
	for _, app := range order {
		parts = append(parts, "the "+joinAnd(by[app])+" of "+app)
	}
	return "takes " + joinAnd(parts)
}

// StackApp is the name of an app stack's app for one component.
func StackApp(install, component string) string { return install + "-" + component }

// brings is what r requires, deepest first, one entry per copy.
func brings(r *recipes.Recipe, catalog map[string]*recipes.Recipe, depth int) []string {
	var out []string
	if depth > maxRequiresDepth {
		return out
	}
	for _, q := range r.Requires {
		if dep, ok := catalog[q.Recipe]; ok {
			out = append(out, brings(dep, catalog, depth+1)...)
		}
		out = append(out, q.Recipe)
	}
	return out
}

func recipeTitle(name string, catalog map[string]*recipes.Recipe) string {
	if r, ok := catalog[name]; ok && r.Title != "" {
		return r.Title
	}
	return name
}

// appTitle is a StepApp in plain words, such as "Install Activepieces as
// team-automate, with its own pgvector and Valkey".
func appTitle(a *AppStep, catalog map[string]*recipes.Recipe) string {
	s := "Install " + recipeTitle(a.Recipe, catalog) + " as " + a.App
	if len(a.Brings) > 0 {
		var ts []string
		for _, b := range a.Brings {
			ts = append(ts, recipeTitle(b, catalog))
		}
		s += ", with its own " + joinAnd(ts)
	}
	if a.Setup == "automatic" {
		s += "; its admin is made before it gets its address"
	}
	if len(a.Wires) > 0 {
		s += "; it " + wireWords(a.Wires) + ", so you are not asked for them"
	}
	return s
}

func joinAnd(ws []string) string {
	switch len(ws) {
	case 0:
		return ""
	case 1:
		return ws[0]
	}
	return strings.Join(ws[:len(ws)-1], ", ") + " and " + ws[len(ws)-1]
}

func (t *Template) titleOrName() string {
	if t.Title != "" {
		return t.Title
	}
	return t.Name
}

// stackDone is what the person reads when every app of the stack runs.
func (t *Template) stackDone(apps []Step) string {
	var names []string
	for _, s := range apps {
		names = append(names, s.App.App)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Your %s is installed: %s. ", strings.ToLower(t.titleOrName()), joinAnd(names))
	b.WriteString("Each app has its own page under Apps, with its address, its admin login (shown once, to you) and its backups.")
	if len(t.AI.Prompts) > 0 {
		fmt.Fprintf(&b, " Ask your AI: %q", t.AI.Prompts[0])
	}
	return b.String()
}

// StackApps are the app steps of a plan, in install order.
func (p *Plan) StackApps() []*AppStep {
	var out []*AppStep
	for _, s := range p.Steps {
		if s.Kind == StepApp && s.App != nil {
			out = append(out, s.App)
		}
	}
	return out
}
