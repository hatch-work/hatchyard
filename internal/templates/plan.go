package templates

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/hatch-work/hatchyard/internal/recipes"
)

// StepKind says what a plan step does and which existing path runs it.
type StepKind string

// The step kinds, in the order a plan lists them.
const (
	// StepPlatform installs a platform bundle: the install queue, kind
	// bundle (POST /api/installs).
	StepPlatform StepKind = "platform"
	// StepCredential binds a credential from the team's vault: the
	// console's vault bindings. The plan waits for the person when a
	// required one is not in the vault.
	StepCredential StepKind = "credential"
	// StepRepo creates the repository in the team's yard organisation and
	// pushes the starter with the deploy/ folder Hatchyard writes: the
	// gitea tools (create_org_repo, repo_change_files) through the gateway.
	// Gitea's organisation webhook, set up by the gitea bundle, already
	// tells Jenkins about every push; no per-repository job is made.
	StepRepo StepKind = "repo"
	// StepComponents installs the recipe components and writes each built
	// component's Secret <component>-env from the wiring and credentials,
	// all in the install's one namespace: the install queue, kind template,
	// run by the agent with the engine (recipe components are installed
	// the way requires are, Ruling E2).
	StepComponents StepKind = "components"
	// StepDeploy creates the ArgoCD application of a built component from
	// the repository's deploy/ folder: argocd.app_create.
	StepDeploy StepKind = "deploy"
	// StepBuild starts the first build of a built component, which scans
	// the image and hands it to ArgoCD: jenkins.build_start, then
	// jenkins.build_wait and argocd.deploy_and_wait.
	StepBuild StepKind = "build"
)

// PlanInput is what an install adds to a template.
type PlanInput struct {
	// Name is the install's name, a DNS label: the namespace is
	// app-<Name>, the repository and hostname default to it.
	Name string
	// Domain is the stack's domain; public hosts are <label>.<Domain>.
	Domain string
	// Installed lists the platform bundles already on the stack.
	Installed []string
	// Available lists the bundles this release can install; a needed one
	// that is missing makes the plan say so instead of failing at install.
	Available []string
	// Catalog is the recipes this stack can install.
	Catalog map[string]*recipes.Recipe
	// Vault lists the credential types the team already holds.
	Vault []string
	// Org is the Gitea organisation; empty means yard.
	Org string
}

// Plan is an ordered install plan. It is data: the console shows it before
// anything runs and runs it step by step.
type Plan struct {
	Template  string
	Name      string
	Namespace string
	Steps     []Step
	// Hosts is each exposed component's public hostname.
	Hosts map[string]string
	// Tools is the gateway tool groups the AI gets for this project.
	Tools []string
	// Prompts are the first things to ask the AI.
	Prompts []string
	// Done is what the person sees when the plan has run.
	Done string
}

// Step is one thing the install does.
type Step struct {
	Kind  StepKind
	Title string // plain words, for the progress list
	// Blocked says why the step cannot run yet; empty means it can.
	Blocked string

	Bundle     string          `json:",omitempty"`
	Credential *CredentialStep `json:",omitempty"`
	Repo       *RepoStep       `json:",omitempty"`
	Components *ComponentsStep `json:",omitempty"`
	Deploy     *DeployStep     `json:",omitempty"`
	Build      *BuildStep      `json:",omitempty"`
}

// CredentialStep binds one credential type to a component.
type CredentialStep struct {
	Type      string
	Component string
	Required  bool
	InVault   bool
}

// RepoStep creates and fills the starter repository.
type RepoStep struct {
	Org, Name string
	// Starter is the template's starter folder, or Git and Ref.
	Starter  string
	Git, Ref string
	// Files are the files Hatchyard adds, by path: deploy/ per built
	// component. The person owns them after the first push.
	Files map[string]string
	// CloneURL is the repository's https address inside the stack.
	CloneURL string
}

// ComponentsStep is the one request for the install's namespace.
type ComponentsStep struct {
	Namespace string
	Apps      []RecipeApp
	Env       []ComponentEnv
}

// RecipeApp is a recipe component installed in the install's namespace.
type RecipeApp struct {
	Component string
	App       string // the object name: <install>-d-<component>
	Recipe    string
	Version   string
	Size      string
	Config    map[string]string
	// Setup is "recipe" when the recipe's bootstrap runs after first start.
	Setup string
}

// ComponentEnv is the Secret <component>-env a built component reads with
// envFrom. Values keep their ${...} references; the agent resolves them
// on the box, so no secret passes through the console.
type ComponentEnv struct {
	Component string
	Secret    string
	Env       map[string]string
	// Creds maps variables to "<type>.<field>" from the bound credentials.
	Creds map[string]string
}

// DeployStep is one ArgoCD application.
type DeployStep struct {
	Component string
	App       string
	RepoURL   string
	Path      string
	Namespace string
}

// BuildStep is one first build.
type BuildStep struct {
	Component string
	Repo      string // org/name
	App       string // the ArgoCD application the build updates
	Ref       string
}

// Plan turns the template and in into an ordered install plan. It reads
// nothing and changes nothing.
func (t *Template) Plan(in PlanInput) (*Plan, error) {
	if !nameRe.MatchString(in.Name) {
		return nil, fmt.Errorf("the install name must be 1 to 30 lower-case letters, digits and dashes, starting with a letter")
	}
	if in.Domain == "" {
		return nil, fmt.Errorf("the stack has no domain; public hosts need one")
	}
	if vs := CheckCatalog(t, in.Catalog); len(vs) > 0 {
		return nil, vs
	}
	org := in.Org
	if org == "" {
		org = "yard"
	}
	ns := "app-" + in.Name
	p := &Plan{Template: t.Name, Name: in.Name, Namespace: ns, Hosts: map[string]string{}, Tools: slices.Clone(t.AI.Tools), Prompts: slices.Clone(t.AI.Prompts)}

	// Hosts first: wiring and the summary read them.
	built := t.builtComponents()
	for _, c := range built {
		if c.Expose == nil {
			continue // a background worker has no host
		}
		label := c.Expose.Host
		if label == "" {
			label = in.Name
		}
		p.Hosts[c.Name] = label + "." + in.Domain
	}

	// 1. Platform pieces, in install order.
	need := map[string]bool{}
	for _, b := range append(slices.Clone(t.NeedsPlatform), t.Implied()...) {
		need[b] = true
	}
	for _, b := range Platform {
		if !need[b] || slices.Contains(in.Installed, b) {
			continue
		}
		s := Step{Kind: StepPlatform, Bundle: b, Title: "Install " + platformTitle[b]}
		if in.Available != nil && !slices.Contains(in.Available, b) {
			s.Blocked = platformTitle[b] + " is not in this release's catalog yet"
		}
		p.Steps = append(p.Steps, s)
	}

	// 2. Credentials, before anything that reads them.
	for _, cr := range t.Credentials {
		have := slices.Contains(in.Vault, cr.Type)
		s := Step{Kind: StepCredential, Title: fmt.Sprintf("Bind the team's %s to %s", cr.Type, cr.For),
			Credential: &CredentialStep{Type: cr.Type, Component: cr.For, Required: cr.IsRequired(), InVault: have}}
		if !have && cr.IsRequired() {
			s.Blocked = fmt.Sprintf("add a %s credential to the team's vault first", cr.Type)
		}
		p.Steps = append(p.Steps, s)
	}

	// 3. The starter repository, with deploy/ for each built component.
	repoName := in.Name
	if t.Source != nil && t.Source.RepoName != "" {
		repoName = t.Source.RepoName
	}
	cloneURL := fmt.Sprintf("https://gitea.%s/%s/%s.git", in.Domain, org, repoName)
	if t.Source != nil {
		files := map[string]string{}
		for _, c := range built {
			fs, err := DeployFiles(t, c, DeployInput{Name: in.Name, Namespace: ns, Host: p.Hosts[c.Name], Image: fmt.Sprintf("gitea.%s/%s/%s", in.Domain, org, imageName(repoName, c, len(built))), Dir: deployDir(c, len(built))})
			if err != nil {
				return nil, err
			}
			for k, v := range fs {
				files[k] = v
			}
		}
		p.Steps = append(p.Steps, Step{Kind: StepRepo, Title: fmt.Sprintf("Create repository %s/%s and push the starter code", org, repoName),
			Repo: &RepoStep{Org: org, Name: repoName, Starter: t.Source.Starter, Git: t.Source.Git, Ref: t.Source.Ref, Files: files, CloneURL: cloneURL}})
	}

	// 4. The namespace: recipe components and each built component's env.
	cs := &ComponentsStep{Namespace: ns}
	for _, c := range t.Components {
		if c.Built() {
			continue
		}
		size := c.Size
		if size == "" {
			size = "small"
		}
		cfg := map[string]string{}
		for k, v := range c.Config {
			cfg[k] = v
		}
		for _, key := range t.WiringOrder {
			if parts := strings.SplitN(key, ".", 3); parts[0] == c.Name && parts[1] == "config" {
				cfg[parts[2]] = t.Wiring[key]
			}
		}
		setup := c.Setup
		if setup == "" {
			setup = "recipe"
		}
		cs.Apps = append(cs.Apps, RecipeApp{Component: c.Name, App: recipes.DependencyApp(in.Name, c.Name), Recipe: c.Recipe, Version: c.Version, Size: size, Config: cfg, Setup: setup})
	}
	for _, c := range built {
		e := ComponentEnv{Component: c.Name, Secret: c.Name + "-env", Env: map[string]string{}, Creds: map[string]string{}}
		for _, key := range t.WiringOrder {
			if parts := strings.SplitN(key, ".", 3); parts[0] == c.Name && parts[1] == "env" {
				v, err := Expand(t.Wiring[key], func(r Ref) (string, error) {
					switch r.Kind {
					case "host":
						return p.Hosts[r.Path[0]], nil
					case "url":
						return "https://" + p.Hosts[r.Path[0]], nil
					}
					return r.String(), nil // dep and input: resolved on the box
				})
				if err != nil {
					return nil, err
				}
				e.Env[parts[2]] = v
			}
		}
		for _, cr := range t.Credentials {
			if cr.For == c.Name {
				for v, f := range cr.Env {
					e.Creds[v] = cr.Type + "." + f
				}
			}
		}
		if len(e.Env)+len(e.Creds) > 0 {
			cs.Env = append(cs.Env, e)
		}
	}
	if len(cs.Apps) > 0 || len(cs.Env) > 0 {
		var what []string
		for _, a := range cs.Apps {
			what = append(what, a.Component+" ("+a.Recipe+")")
		}
		if len(cs.Env) > 0 {
			what = append(what, "the settings of "+strings.Join(names(built), ", "))
		}
		p.Steps = append(p.Steps, Step{Kind: StepComponents, Title: "Set up " + strings.Join(what, " and ") + " in " + ns, Components: cs})
	}

	// 5. ArgoCD applications, then 6. the first builds.
	var deploys, builds []Step
	for _, c := range built {
		app := appName(in.Name, c, len(built))
		deploys = append(deploys, Step{Kind: StepDeploy, Title: fmt.Sprintf("Deploy %s with ArgoCD (%s)", c.Name, strategyTitle[t.Pipeline.StrategyOrDefault()]),
			Deploy: &DeployStep{Component: c.Name, App: app, RepoURL: cloneURL, Path: deployDir(c, len(built)), Namespace: ns}})
		// The first build runs even with the pipeline off: without it
		// nothing is live.
		title := fmt.Sprintf("Build, scan and release %s", c.Name)
		if h, ok := p.Hosts[c.Name]; ok {
			title += " at https://" + h
		}
		builds = append(builds, Step{Kind: StepBuild, Title: title,
			Build: &BuildStep{Component: c.Name, Repo: org + "/" + repoName, App: app, Ref: "refs/heads/main"}})
	}
	p.Steps = append(append(p.Steps, deploys...), builds...)
	p.Done = t.doneText(p)
	return p, nil
}

var platformTitle = map[string]string{
	"gitea": "Gitea (code hosting)", "registry": "the image registry", "jenkins": "Jenkins (build and scan)",
	"argocd": "ArgoCD (deploys)", "rollouts": "Argo Rollouts (blue/green)",
}

var strategyTitle = map[string]string{"bluegreen": "blue/green", "recreate": "replace in place"}

func (t *Template) builtComponents() []Component {
	var out []Component
	for _, c := range t.Components {
		if c.Built() {
			out = append(out, c)
		}
	}
	return out
}

func names(cs []Component) []string {
	var out []string
	for _, c := range cs {
		out = append(out, c.Name)
	}
	return out
}

// appName is the ArgoCD application (and Kubernetes objects) of a built
// component: the install's name when there is one built component.
func appName(install string, c Component, built int) string {
	if built == 1 {
		return install
	}
	return install + "-" + c.Name
}

func imageName(repo string, c Component, built int) string {
	if built == 1 {
		return repo
	}
	return repo + "-" + c.Name
}

func deployDir(c Component, built int) string {
	if built == 1 {
		return "deploy"
	}
	return "deploy/" + c.Name
}

func (t *Template) doneText(p *Plan) string {
	var b strings.Builder
	var comps []string
	for c := range p.Hosts {
		comps = append(comps, c)
	}
	sort.Strings(comps)
	for _, c := range comps {
		fmt.Fprintf(&b, "Your %s is live at https://%s. ", strings.ToLower(t.Title), p.Hosts[c])
		break
	}
	if len(comps) > 1 {
		var rest []string
		for _, c := range comps[1:] {
			rest = append(rest, c+" at https://"+p.Hosts[c])
		}
		fmt.Fprintf(&b, "Also running: %s. ", strings.Join(rest, ", "))
	}
	if len(p.Prompts) > 0 {
		fmt.Fprintf(&b, "Ask your AI: %q", p.Prompts[0])
	} else {
		b.WriteString("Ask your AI to change it: it can edit the code, build and deploy.")
	}
	return strings.TrimSpace(b.String())
}
