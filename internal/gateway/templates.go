package gateway

// Template installs (docs/specs/2026-12-04-hatchyard-templates.md, T6).
//
// A template install is an app record that names a template built into the
// binary instead of a recipe. Its values are the template's inputs
// ("input.<name>") and the fields of its credentials ("<type>.<field>"),
// pushed by the console and read only by the agent. The one step that needs
// the cluster is a {kind: template} request: for add it carries the plan's
// cluster work, which is checked here against the template (and again on
// the box) so a request can name an install, its repository and its hosts,
// and nothing else. Requests come through the API with an operator key
// (the console's runner), or from the gateway's own runner for an install
// an AI asked for with templates.install (templates_run.go).

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/hatch-work/hatchyard/internal/gateway/store"
	"github.com/hatch-work/hatchyard/internal/recipes"
	"github.com/hatch-work/hatchyard/internal/templates"
	templatesfs "github.com/hatch-work/hatchyard/templates"
)

// TemplateInputNeed is the credential need a template's inputs are kept
// under: "input.<name>".
const TemplateInputNeed = "input"

// initTemplates loads the templates built into the binary against the
// recipes this gateway accepts.
func (g *Gateway) initTemplates() error {
	all, err := templates.LoadShipped(templatesfs.FS, g.recipes, recipes.BuiltinTypes)
	if err != nil {
		return fmt.Errorf("the templates built into hatchyard do not load: %w", err)
	}
	g.templates = all
	return nil
}

// template finds a template by name.
func (g *Gateway) template(name string) (*templates.Template, error) {
	t, ok := g.templates[name]
	if !ok {
		var names []string
		for n := range g.templates {
			names = append(names, n)
		}
		sort.Strings(names)
		return nil, refuse(http.StatusBadRequest, "there is no template named %s on this gateway; it has %s", name, strings.Join(names, ", "))
	}
	return t, nil
}

// createTemplateApp records a template install in state new and claims
// its planned hosts (in.Hosts) with it, under the lock every app create
// takes: of two installs planned at once that want one host, the second
// is refused.
func (g *Gateway) createTemplateApp(ctx context.Context, keyName string, in AppInput) (App, error) {
	if in.Recipe != "" || in.Size != "" || len(in.Config) > 0 || len(in.ExtraHosts) > 0 {
		return App{}, refuse(http.StatusBadRequest, "a template install names its template only; its recipe parts, sizes and settings come from the template")
	}
	if err := CheckAppName(in.Name); err != nil {
		return App{}, refuse(http.StatusBadRequest, "%s", err.Error())
	}
	t, err := g.template(in.Template)
	if err != nil {
		return App{}, err
	}
	if err := g.checkTemplateSize(t); err != nil {
		return App{}, err
	}
	g.appsMu.Lock()
	defer g.appsMu.Unlock()
	existing, err := g.store.ListApps()
	if err != nil {
		return App{}, fmt.Errorf("the apps could not be counted: %w", err)
	}
	if len(existing) >= g.maxApps() {
		return App{}, g.appLimitRefusal()
	}
	hosts, err := g.claimHosts(in.Hosts, existing)
	if err != nil {
		return App{}, err
	}
	at := g.now().UTC()
	a := App{
		ID: randomHex(16), Name: in.Name, Template: t.Name, Namespace: AppNamespace(in.Name), Config: map[string]string{}, State: "new",
		Hosts: []string{}, CreatedBy: scrubText(in.CreatedBy, maxRequestedBy), CreatedAt: at, UpdatedAt: at, Credentials: []string{},
		ExtraHosts: []string{},
	}
	if err := g.store.InsertAppClaiming(a, randomHex(24), hosts); err != nil {
		if errors.Is(err, store.ErrAppTaken) {
			return App{}, refuse(http.StatusConflict, "an app named %s already exists", in.Name)
		}
		if taken := (*store.HostTakenError)(nil); errors.As(err, &taken) {
			return App{}, refuse(http.StatusConflict, hostTakenText, taken.Host, taken.App)
		}
		return App{}, fmt.Errorf("the app could not be stored: %w", err)
	}
	g.audit(ctx, keyName, "apps.create", fmt.Sprintf(`{"app":%q,"name":%q,"template":%q}`, a.ID, a.Name, a.Template), StatusOK, "")
	return a, nil
}

// templateFields is every value name a template install may hold, and the
// ones it must hold before it is deployed.
func templateFields(t *templates.Template) (all map[string]bool, required []string) {
	all = map[string]bool{}
	for _, n := range t.InputOrder {
		all[TemplateInputNeed+"."+n] = true
		if in := t.Inputs[n]; in.Default == nil {
			required = append(required, TemplateInputNeed+"."+n)
		}
	}
	for _, c := range t.Credentials {
		fields, _ := recipes.BuiltinTypes.Fields(c.Type)
		for _, f := range fields {
			all[c.Type+"."+f] = true
		}
		if c.IsRequired() {
			for _, f := range sortedValues(c.Env) {
				required = append(required, c.Type+"."+f)
			}
		}
	}
	sort.Strings(required)
	return all, dedupe(required)
}

func sortedValues(m map[string]string) []string {
	var out []string
	for _, v := range m {
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}

func dedupe(s []string) []string {
	var out []string
	for i, v := range s {
		if i == 0 || s[i-1] != v {
			out = append(out, v)
		}
	}
	return out
}

// checkTemplateValueName checks a value name a template install may hold.
func (g *Gateway) checkTemplateValueName(a App, name string) error {
	t, err := g.template(a.Template)
	if err != nil {
		return err
	}
	all, _ := templateFields(t)
	if !all[name] {
		var names []string
		for n := range all {
			names = append(names, n)
		}
		sort.Strings(names)
		if len(names) == 0 {
			return refuse(http.StatusBadRequest, "template %s takes no values", a.Template)
		}
		return refuse(http.StatusBadRequest, "template %s takes no value %q; it takes %s", a.Template, name, strings.Join(names, ", "))
	}
	return nil
}

// queueTemplate validates a {kind: template} request.
func (g *Gateway) queueTemplate(in InstallInput, r *InstallRequest) error {
	if in.Bundle != "" || len(in.Set) > 0 {
		return refuse(http.StatusBadRequest, "a template request names an app and carries its plan's cluster work, nothing else")
	}
	if in.Action != "add" && in.Action != "remove" && in.Action != RoutesAction {
		return refuse(http.StatusBadRequest, "a template request is add (which is also how it is run again), routes or remove")
	}
	a, err := g.GetApp(context.Background(), in.App)
	if err != nil {
		return err
	}
	if a.Template == "" {
		return refuse(http.StatusBadRequest, "app %s is a recipe app, not a template install", a.Name)
	}
	t, err := g.template(a.Template)
	if err != nil {
		return err
	}
	if in.Action == "remove" {
		if in.Template != nil {
			return refuse(http.StatusBadRequest, "a remove request carries no plan")
		}
		r.Kind, r.App = "template", a.ID
		return nil
	}
	if a.State == "removing" {
		return refuse(http.StatusConflict, "app %s is being removed", a.Name)
	}
	if in.Action == RoutesAction {
		if err := routable(a); err != nil {
			return err
		}
	} else if err := g.checkReinstallSize(a); err != nil {
		return err
	}
	w := in.Template
	if w == nil {
		return refuse(http.StatusBadRequest, "a template add request carries its plan's cluster work")
	}
	if w.Install != a.Name {
		return refuse(http.StatusBadRequest, "the plan is for %s, but the app is %s", w.Install, a.Name)
	}
	// The stack's own domain, never one read from the request.
	domain := g.opts.Domain
	if domain == "" {
		return refuse(http.StatusConflict, "this stack's gateway does not know its domain (HATCHYARD_DOMAIN), so it cannot check a template's addresses; run hatchyard up on the box again")
	}
	if err := templates.CheckWork(t, w, domain); err != nil {
		return refuse(http.StatusBadRequest, "%s", sentenceOf(err))
	}
	_, required := templateFields(t)
	var missing []string
	for _, n := range required {
		if !contains(a.Credentials, n) {
			missing = append(missing, n)
		}
	}
	if len(missing) > 0 {
		return refuse(http.StatusBadRequest, "install %s needs a value for %s; the console sends them before it queues the install", a.Name, strings.Join(missing, ", "))
	}
	r.Kind, r.App, r.Template = "template", a.ID, w
	return nil
}
