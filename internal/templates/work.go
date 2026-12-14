package templates

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/hatch-work/hatchyard/internal/config"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/recipes"
)

// The cluster part of a plan: the steps namespace, components and hosts,
// sent as one queue request of kind template (Ruling T6). The console
// builds it from the plan it showed (PlanWork); the gateway and the agent
// check it with CheckWork, which builds the same work again from the
// template built into their own binary (Work) and refuses anything else.
// So a request can name an install, its repository and its hosts, and
// nothing else: every object the agent makes comes from the template.

// gitNameRe is an organisation or repository name Hatchyard makes.
var gitNameRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// labelRe is one DNS label.
var labelRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// Work builds the cluster work of an install: install is its name, domain
// the stack's, repoURL its repository and hosts each exposed built
// component's public hosts, the stack's own first, and ports the ports
// that come from the team's code (PlanInput.Ports). It reads nothing and
// is deterministic, so the agent can build it again and compare.
func (t *Template) Work(install, domain, repoURL string, hosts map[string][]string, ports map[string]int) (*model.TemplateWork, error) {
	t, err := t.withPorts(ports, false)
	if err != nil {
		return nil, err
	}
	ns := "app-" + install
	built := t.builtComponents()
	nsStep, err := t.namespaceStep(install, ns, repoURL, built)
	if err != nil {
		return nil, err
	}
	first := map[string]string{}
	for c, hs := range hosts {
		if len(hs) > 0 {
			first[c] = hs[0]
		}
	}
	env, err := t.componentEnv(built, first)
	if err != nil {
		return nil, err
	}
	w := &model.TemplateWork{Template: t.Name, Install: install, Namespace: ns, RepoURL: repoURL,
		Quota:        model.TemplateQuota{CPU: nsStep.QuotaCPU, Memory: nsStep.QuotaMemory, Ephemeral: nsStep.QuotaEphemeral, Pods: nsStep.QuotaPods},
		IngressPorts: slices.Clone(nsStep.IngressPorts),
		Apps:         modelApps(t.recipeApps(install)), Env: modelEnv(env)}
	for _, c := range built {
		if hs := hosts[c.Name]; c.Expose != nil && len(hs) > 0 {
			w.Hosts = append(w.Hosts, model.TemplateHosts{Component: c.Name, Service: appName(install, c, len(built)), Hosts: slices.Clone(hs)})
		}
	}
	return normalWork(w), nil
}

// PlanWork is the cluster work of a plan: the namespace, components and
// hosts steps as the queue request carries them.
func PlanWork(p *Plan) (*model.TemplateWork, error) {
	w := &model.TemplateWork{Template: p.Template, Install: p.Name, Namespace: p.Namespace}
	found := false
	for _, s := range p.Steps {
		switch s.Kind {
		case StepNamespace:
			n := s.Namespace
			found = true
			w.RepoURL = n.RepoURL
			w.Quota = model.TemplateQuota{CPU: n.QuotaCPU, Memory: n.QuotaMemory, Ephemeral: n.QuotaEphemeral, Pods: n.QuotaPods}
			w.IngressPorts = slices.Clone(n.IngressPorts)
		case StepComponents:
			w.Apps = modelApps(s.Components.Apps)
			w.Env = modelEnv(s.Components.Env)
		case StepHosts:
			w.Hosts = append(w.Hosts, model.TemplateHosts{Component: s.Hosts.Component, Service: s.Hosts.Service, Hosts: slices.Clone(s.Hosts.Hosts)})
		}
	}
	if !found && len(p.StackApps()) > 0 {
		return nil, errors.New("an app stack has no cluster work of its own: each of its apps is installed as an app")
	}
	if !found {
		return nil, errors.New("the plan has no namespace step")
	}
	return normalWork(w), nil
}

func modelApps(in []RecipeApp) []model.TemplateApp {
	var out []model.TemplateApp
	for _, a := range in {
		cfg := map[string]string{}
		for k, v := range a.Config {
			cfg[k] = v
		}
		out = append(out, model.TemplateApp{Component: a.Component, App: a.App, Recipe: a.Recipe, Version: a.Version, Size: a.Size, Config: cfg, Setup: a.Setup})
	}
	return out
}

func modelEnv(in []ComponentEnv) []model.TemplateEnv {
	var out []model.TemplateEnv
	for _, e := range in {
		env, creds := map[string]string{}, map[string]string{}
		for k, v := range e.Env {
			env[k] = v
		}
		for k, v := range e.Creds {
			creds[k] = v
		}
		out = append(out, model.TemplateEnv{Component: e.Component, Secret: e.Secret, Env: env, Creds: creds})
	}
	return out
}

// normalWork gives every list and map a value, so two works compare equal
// whatever JSON they came through.
func normalWork(w *model.TemplateWork) *model.TemplateWork {
	if w.IngressPorts == nil {
		w.IngressPorts = []int{}
	}
	if w.Apps == nil {
		w.Apps = []model.TemplateApp{}
	}
	if w.Env == nil {
		w.Env = []model.TemplateEnv{}
	}
	if w.Hosts == nil {
		w.Hosts = []model.TemplateHosts{}
	}
	for i := range w.Apps {
		if w.Apps[i].Config == nil {
			w.Apps[i].Config = map[string]string{}
		}
	}
	for i := range w.Env {
		if w.Env[i].Env == nil {
			w.Env[i].Env = map[string]string{}
		}
		if w.Env[i].Creds == nil {
			w.Env[i].Creds = map[string]string{}
		}
	}
	for i := range w.Hosts {
		if w.Hosts[i].Hosts == nil {
			w.Hosts[i].Hosts = []string{}
		}
	}
	return w
}

// RepoURL is the address of an install's repository in the stack's Gitea.
func RepoURL(domain, org, repo string) string {
	return fmt.Sprintf("https://gitea.%s/%s/%s.git", domain, org, repo)
}

// CheckWork refuses cluster work that is not exactly what t makes for the
// install, repository and hosts it names: the names must be well-formed,
// the repository in the stack's Gitea, every host either the component's
// own label (or the install's name) under the stack's domain or a domain
// of the team's own that CheckExtraHosts accepts, and the rest must equal
// t.Work for those names. It reads nothing; the agent checks the hosts
// against the stack's Ingresses itself.
func CheckWork(t *Template, w *model.TemplateWork, domain string) error {
	if w == nil {
		return errors.New("the request carries no template work")
	}
	if w.Template != t.Name {
		return fmt.Errorf("the request is for template %q, not %s", w.Template, t.Name)
	}
	if err := CheckInstallName(w.Install); err != nil {
		return err
	}
	if w.Namespace != "app-"+w.Install {
		return fmt.Errorf("install %s deploys into app-%s, not %s", w.Install, w.Install, w.Namespace)
	}
	if err := config.ValidateDomain(domain); err != nil || domain == "" {
		return fmt.Errorf("the stack has no usable domain, so a template cannot be installed")
	}
	prefix, rest := "https://gitea."+domain+"/", ""
	if !strings.HasPrefix(w.RepoURL, prefix) || !strings.HasSuffix(w.RepoURL, ".git") {
		return fmt.Errorf("the repository must be in this stack's Gitea (%s...)", prefix)
	}
	rest = strings.TrimSuffix(strings.TrimPrefix(w.RepoURL, prefix), ".git")
	org, repo, ok := strings.Cut(rest, "/")
	if !ok || !gitNameRe.MatchString(org) || !gitNameRe.MatchString(repo) {
		return fmt.Errorf("the repository address is not <org>/<name> in lower-case letters, digits and dashes")
	}
	// The plan puts the repository in the stack's organisation, named for
	// the install or as the template names it: nothing else.
	if org != DefaultOrg {
		return fmt.Errorf("the repository must be in the %s organisation, not %s", DefaultOrg, org)
	}
	if repo != w.Install && (t.Source == nil || repo != t.Source.RepoName) {
		return fmt.Errorf("the repository must be named %s (or the template's own name for it), not %s", w.Install, repo)
	}

	built := t.builtComponents()
	hosts := map[string][]string{}
	seen := map[string]bool{}
	for _, h := range w.Hosts {
		c, ok := t.component(h.Component)
		if !ok || !c.Built() || c.Expose == nil {
			return fmt.Errorf("%q is not a component of %s with a public port", h.Component, t.Name)
		}
		if _, dup := hosts[c.Name]; dup {
			return fmt.Errorf("the hosts of %s are given twice", c.Name)
		}
		if len(h.Hosts) == 0 {
			return fmt.Errorf("%s has no host", c.Name)
		}
		for _, x := range h.Hosts {
			if seen[x] {
				return fmt.Errorf("%s is asked for twice", x)
			}
			seen[x] = true
		}
		label, under := strings.CutSuffix(h.Hosts[0], "."+domain)
		if !under || !labelRe.MatchString(label) || (label != c.Expose.Host && label != w.Install) {
			return fmt.Errorf("%s's own host must be %s.%s or %s.%s", c.Name, orName(c.Expose.Host, w.Install), domain, w.Install, domain)
		}
		if label != c.Expose.Host && recipes.IsReservedHost(label) {
			return fmt.Errorf("%s is a host Hatchyard keeps for itself", label)
		}
		if len(h.Hosts) > 1 {
			if err := recipes.CheckExtraHosts(h.Hosts[1:], domain); err != nil {
				return fmt.Errorf("%s: %w", c.Name, err)
			}
		}
		hosts[c.Name] = h.Hosts
	}
	for _, c := range built {
		if c.Expose != nil && len(hosts[c.Name]) == 0 {
			return fmt.Errorf("the request gives %s no host", c.Name)
		}
	}
	want, err := t.Work(w.Install, domain, w.RepoURL, hosts, workPorts(t, w))
	if err != nil {
		return err
	}
	a, _ := json.Marshal(want)
	cp := *w
	b, _ := json.Marshal(normalWork(&cp))
	if string(a) != string(b) {
		return fmt.Errorf("the request is not what template %s makes for install %s; nothing was run", t.Name, w.Install)
	}
	return nil
}

// workPorts are the ports from the team's code that w carries: its
// ingress ports are those of t's exposed built components, in order
// (namespaceStep), so the one at a component's place is its port. Work
// checks each is a port a component may listen on, and the comparison
// with Work refuses anything else.
func workPorts(t *Template, w *model.TemplateWork) map[string]int {
	out := map[string]int{}
	i := 0
	for _, c := range t.builtComponents() {
		if c.Expose == nil {
			continue
		}
		if c.Expose.FromCode() && i < len(w.IngressPorts) {
			out[c.Name] = w.IngressPorts[i]
		}
		i++
	}
	return out
}

func orName(label, install string) string {
	if label == "" {
		return install
	}
	return label
}
