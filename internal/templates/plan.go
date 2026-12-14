package templates

import (
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/hatch-work/hatchyard/internal/config"
	"github.com/hatch-work/hatchyard/internal/recipes"
)

// StepKind says what a plan step does and which existing path runs it.
type StepKind string

// The step kinds, in the order a plan lists them.
const (
	// StepPlatform installs a platform bundle (a building block) the
	// stack lacks: the install queue, kind bundle, action add (POST
	// /api/installs), exactly as the Platform section queues one. Each
	// comes after the bundles it requires, before every other step.
	StepPlatform StepKind = "platform"
	// StepCredential binds a credential from the team's vault: the
	// console's vault bindings. The plan waits for the person when a
	// required one is not in the vault.
	StepCredential StepKind = "credential"
	// StepNamespace makes the install's namespace with the engine's
	// hardening and its ArgoCD AppProject: the install queue, kind
	// template, run by the agent (EnsureAppNamespace).
	StepNamespace StepKind = "namespace"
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
	// StepHosts publishes a built component's hosts: Hatchyard checks them
	// again against the stack (CheckHosts) and applies the Ingresses
	// itself, in the install queue (kind template). Git never holds an
	// Ingress, so a commit cannot claim a host (Ruling T10).
	StepHosts StepKind = "hosts"
	// StepBuild is the first build of a built component: the starter push
	// runs the pipeline (audit, build, scan, deploy to the component's
	// application); the console follows the commit's statuses in Gitea and
	// then argocd.app_get until that commit runs.
	StepBuild StepKind = "build"
	// StepApp installs one component of an app stack as an app of its own,
	// exactly the way the app order page installs one: the app record (the
	// console's apps path, gateway CreateApp), its credentials and secret
	// settings, then a recipe request in the install queue (kind recipe).
	// The app gets its own space, its own copy of what its recipe requires,
	// its first-run setup before its address, its admin login, its
	// backups and its upgrades, as any app does.
	StepApp StepKind = "app"
)

// MaxAppName is the longest app name the gateway takes
// (gateway.MaxAppName): an app stack's apps are named
// <install>-<component>.
const MaxAppName = 30

// Taken is what already exists on the stack, so an install cannot take it
// over (Ruling I4).
type Taken struct {
	// Apps are the app and template install names on the stack; each owns
	// the namespace app-<name>.
	Apps []string
	// Hosts are every host the stack's Ingresses serve, wildcards included.
	Hosts []string
	// Repos are the repositories in the Gitea organisation, by name.
	Repos []string
	// ArgoApps are the ArgoCD application names.
	ArgoApps []string
}

// PlanInput is what an install adds to a template.
type PlanInput struct {
	// Name is the install's name, a DNS label: the namespace is
	// app-<Name>, the repository and hostname default to it.
	Name string
	// Domain is the stack's domain; public hosts are <label>.<Domain>.
	Domain string
	// ExtraHosts are domains of the team's own per exposed component
	// (www.example.org), checked like an app's extra hosts.
	ExtraHosts map[string][]string
	// Installed lists the platform bundles already on the stack.
	Installed []string
	// Requires is, per platform bundle, the bundles it needs installed
	// first (requires: in the bundle catalog). A needed bundle's requires
	// that are missing get steps of their own, before it. nil reads no
	// requires: the steps keep the order of Platform.
	Requires map[string][]string
	// Available lists the bundles this release can install; a needed one
	// that is missing makes the plan say so instead of failing at install.
	Available []string
	// Catalog is the recipes this stack can install.
	Catalog map[string]*recipes.Recipe
	// Vault lists the credential types the team already holds.
	Vault []string
	// Taken is what exists already.
	Taken Taken
	// MaxApps is the workspace's ceiling on apps (gateway.DefaultMaxApps,
	// a guard against runaway installs; room on the server is the real
	// limit, which the gateway checks); 0 means no limit is checked. Only an app stack reads it: it adds an
	// app per component.
	MaxApps int
	// SourceRepo and SourceRef are the team's own repository to copy
	// instead of the starter, for a template whose source says own_repo
	// (CheckSourceRepo, CheckSourceRef); empty means the starter.
	SourceRepo, SourceRef string
	// Upload says the team's files are uploaded: the repository step will
	// take them (Step.UseUpload) instead of the starter.
	Upload bool
	// Ports are the ports of the components whose port comes from the
	// team's code (Expose.FromCode), by component: Template.CodePorts.
	Ports map[string]int
	// Preview says the plan is only shown, before the code is chosen, and
	// never run: a template that builds the team's own Dockerfile is
	// planned without code, and a port that comes from the code as 0.
	Preview bool
}

// withPorts is t with the port of each component that takes it from the
// team's code set from ports. A port missing from ports is refused, or
// left 0 for a preview.
func (t *Template) withPorts(ports map[string]int, preview bool) (*Template, error) {
	var out *Template
	for i, c := range t.Components {
		if !c.Built() || !c.Expose.FromCode() {
			continue
		}
		p, ok := ports[c.Name]
		switch {
		case !ok && preview:
			continue
		case !ok:
			return nil, fmt.Errorf("the port %s listens on is not known: it comes from your Dockerfile's EXPOSE or the template's input", c.Name)
		case p < MinPort || p > MaxPort:
			return nil, fmt.Errorf("%s's port must be %d to %d, not %d", c.Name, MinPort, MaxPort, p)
		}
		if out == nil {
			cp := *t
			cp.Components = slices.Clone(t.Components)
			out = &cp
		}
		e := *c.Expose
		e.Port = p
		out.Components[i].Expose = &e
	}
	if out == nil {
		return t, nil
	}
	return out, nil
}

// DefaultOrg is the Gitea organisation template repositories live in; the
// stack refuses work naming another (CheckWork).
const DefaultOrg = "yard"

// GiteaAdmin is the Gitea site admin the gitea bundle's setup job makes
// (bundles/gitea/setup.yaml) and whose token the gateway's Gitea tools
// act with: a commit by it was made through the gateway.
const GiteaAdmin = "hatchyard-admin"

// GiteaToolOwners are the only Gitea owners whose repositories the gitea
// tools may read or change: the organisation Hatchyard's own repositories
// live in, and the admin's own namespace, where a repository made with
// gitea.create_current_user_repo or a fork with no organisation lands.
// Members' own accounts (personal sign-in) are never on it. Owners compare
// without regard to case, as Gitea's do.
var GiteaToolOwners = []string{DefaultOrg, GiteaAdmin}

// BuildOwners are the only Gitea owners whose repositories are built and
// put online (the build queue, its push webhook, builds.start, site
// publishing, ArgoCD applications): the organisation alone, whose
// repositories CI and ArgoCD can read and an admin supervises. A member's
// personal repository, or one in the admin's own namespace, never builds.
var BuildOwners = []string{DefaultOrg}

// IsGiteaToolOwner reports whether owner is on GiteaToolOwners.
func IsGiteaToolOwner(owner string) bool { return ownerIn(GiteaToolOwners, owner) }

// IsBuildOwner reports whether owner is on BuildOwners.
func IsBuildOwner(owner string) bool { return ownerIn(BuildOwners, owner) }

// CheckBuildRepo refuses repo ("owner/name") unless its owner is on
// BuildOwners.
func CheckBuildRepo(repo string) error {
	owner, _, _ := strings.Cut(strings.TrimSpace(repo), "/")
	if IsBuildOwner(owner) {
		return nil
	}
	return fmt.Errorf("Only repositories in the %s organisation are built and put online; %s is a personal repository.", DefaultOrg, strings.TrimSpace(repo))
}

// ownerIn reports whether owner is on list, compared without regard to
// case, as Gitea compares names. Only Gitea's own name characters (ASCII
// letters, digits, '-', '_', '.') can match, so no Unicode folding or
// stray character slips through; spaces around the name are ignored.
func ownerIn(list []string, owner string) bool {
	owner = strings.TrimSpace(owner)
	if owner == "" {
		return false
	}
	for _, r := range owner {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.') {
			return false
		}
	}
	for _, o := range list {
		if strings.EqualFold(owner, o) {
			return true
		}
	}
	return false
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
	// Notes say where the plan departed from the template's names because
	// they were taken.
	Notes []string
	// Done is what the person sees when the plan has run.
	Done string
}

// PublicHosts are the plan's hosts (Hosts), sorted: what the install
// claims when its app is recorded (gateway AppInput.Hosts).
func (p *Plan) PublicHosts() []string {
	return slices.Sorted(maps.Values(p.Hosts))
}

// Step is one thing the install does.
type Step struct {
	Kind  StepKind
	Title string // plain words, for the progress list
	// Blocked says why the step cannot run yet; empty means it can.
	Blocked string

	Bundle     string          `json:",omitempty"`
	Credential *CredentialStep `json:",omitempty"`
	Namespace  *NamespaceStep  `json:",omitempty"`
	Repo       *RepoStep       `json:",omitempty"`
	Components *ComponentsStep `json:",omitempty"`
	Deploy     *DeployStep     `json:",omitempty"`
	Hosts      *HostsStep      `json:",omitempty"`
	Build      *BuildStep      `json:",omitempty"`
	App        *AppStep        `json:",omitempty"`
}

// AppStep is one app of an app stack: what the app order page would post
// for it.
type AppStep struct {
	Component string
	// App is the app's name on the stack: <install>-<component>.
	App     string
	Recipe  string
	Version string
	Size    string
	// Config is the recipe's plain settings the stack fixes; the rest are
	// the recipe's defaults. Secret settings are asked at install.
	Config map[string]string
	// Brings is what the app's recipe requires, deepest first: each is
	// the app's own copy in its own space, installed before it, not
	// shared with the other apps (as for a single install).
	Brings []string
	// Setup says how the app's first run is set up: "automatic" when its
	// recipe has a bootstrap (an admin is made before it gets its
	// address), "manual" when the person finishes it on the app's page.
	Setup string
	// Wires are the values the app takes from apps installed before it
	// (the component's wire:); the form does not ask for them.
	Wires []AppWire `json:",omitempty"`
	// Prefixes are the host prefixes of the app's public ports, by port
	// name: the recipe's when free, else free ones
	// (recipes.ChoosePrefixes). The gateway takes them when it records the
	// app and they are still free. Empty when the stack has no domain.
	Prefixes map[string]string `json:",omitempty"`
}

// WiredNeed reports whether the app's need as is filled by its wires.
func (a *AppStep) WiredNeed(as string) bool {
	var to []string
	for _, w := range a.Wires {
		to = append(to, w.To)
	}
	return recipes.WiredNeed(to, as)
}

// WiredSetting reports whether the app's secret setting name is filled by
// its wires.
func (a *AppStep) WiredSetting(name string) bool {
	return slices.ContainsFunc(a.Wires, func(w AppWire) bool { return w.To == recipes.SettingsNeed+"."+name })
}

// HostsStep is the public hosts of one built component.
type HostsStep struct {
	Component string
	Namespace string
	Service   string
	// Hosts are the stack's host first, then the team's own domains.
	Hosts []string
	// Ingresses is the YAML Hatchyard applies (HostIngresses).
	Ingresses string
}

// CredentialStep binds one credential type to a component.
type CredentialStep struct {
	Type      string
	Component string
	Required  bool
	InVault   bool
}

// NamespaceStep makes the install's namespace with the engine's
// hardening (EnsureAppNamespace: pod security labels, NetworkPolicy,
// ResourceQuota, LimitRange) and the install's ArgoCD AppProject. It runs
// for every template, recipe components or not (Ruling I5).
type NamespaceStep struct {
	Namespace string
	// Quota is what the built components may use at most, blue/green
	// copies included; the engine adds each recipe component's own.
	QuotaCPU, QuotaMemory, QuotaEphemeral string
	QuotaPods                             int
	// IngressPorts are the container ports Traefik may reach.
	IngressPorts []int
	// Project is the AppProject the install's ArgoCD applications use:
	// destination this namespace only, no cluster-scoped kinds, and only
	// the namespaced kinds an app needs. A commit that adds a
	// ClusterRoleBinding or an Ingress to deploy/ is refused by ArgoCD.
	Project map[string]any
	// RepoURL is the install's repository, the project's only source.
	RepoURL string
}

// RepoStep creates and fills the starter repository.
type RepoStep struct {
	Org, Name string
	// Starter is the template's starter folder, or Git and Ref.
	Starter  string
	Git, Ref string
	// Import, when set, is the team's own public repository (an https
	// address) copied into Org/Name instead of the starter, and ImportRef
	// the branch to copy from (empty: the repository's default branch). It
	// gets only the files it lacks (ImportFiles).
	Import    string `json:",omitempty"`
	ImportRef string `json:",omitempty"`
	// Upload, when set, is the commit the team's uploaded files became,
	// the first commit of Org/Name on SiteBranch, made when the install
	// was asked for. Like a copy, it gets only the files it lacks.
	Upload string `json:",omitempty"`
	// Files are the files Hatchyard adds, by path: deploy/ per built
	// component. The person owns them after the first push.
	Files map[string]string
	// CloneURL is the repository's https address inside the stack.
	CloneURL string
}

// Brought reports whether the repository's code is the team's own, copied
// (Import) or uploaded (Upload), rather than the starter.
func (rs *RepoStep) Brought() bool { return rs != nil && (rs.Import != "" || rs.Upload != "") }

// UseUpload makes the repository step take the team's uploaded files,
// already committed as commit, instead of the starter.
func (s *Step) UseUpload(commit string) {
	s.Repo.Upload = commit
	s.Title = fmt.Sprintf("Add the build files your upload lacks to %s/%s", s.Repo.Org, s.Repo.Name)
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
// envFrom. Values are in the ${...} grammar: the agent resolves dep and
// input references on the box, so no secret passes through the console;
// "$${" stays a literal (Rewrite).
type ComponentEnv struct {
	Component string
	Secret    string
	Env       map[string]string
	// Creds maps variables to "<type>.<field>" from the bound credentials.
	Creds map[string]string
}

// DeployStep is one ArgoCD application, in the install's AppProject. It is
// named <org>-<repo>[-<component>] and marked with SourceRepo, so the
// build pipeline deploys each push of the repository to it and to nothing
// else.
type DeployStep struct {
	Component  string
	App        string
	Project    string
	RepoURL    string
	Path       string
	Namespace  string
	SourceRepo string // org/repo
}

// BuildStep is one first build: the starter push builds, scans and
// deploys through the pipeline; the step waits for it.
type BuildStep struct {
	Component string
	Repo      string // org/name
	App       string // the ArgoCD application the build updates
	Ref       string
}

// ArgoNamespace is where ArgoCD keeps its applications and projects.
const ArgoNamespace = "argocd"

// CheckInstallName refuses a name an install may not have: the app name
// rule and the names Hatchyard keeps for itself (gateway.CheckAppName).
func CheckInstallName(name string) error {
	if !nameRe.MatchString(name) {
		return fmt.Errorf("the install name must be 1 to 30 lower-case letters, digits and dashes, starting with a letter")
	}
	if recipes.IsReservedHost(name) {
		return fmt.Errorf("%s is a name Hatchyard keeps for itself; choose another", name)
	}
	return nil
}

// Plan turns the template and in into an ordered install plan. It reads
// nothing and changes nothing; it refuses names and hosts that are taken.
func (t *Template) Plan(in PlanInput) (*Plan, error) {
	if err := CheckInstallName(in.Name); err != nil {
		return nil, err
	}
	if err := t.checkSourceInputs(in.SourceRepo, in.SourceRef); err != nil {
		return nil, err
	}
	if t.AppStack() {
		return t.planAppStack(in)
	}
	if t.OwnDockerfile() && !in.Preview && in.SourceRepo == "" && !in.Upload {
		return nil, t.NeedsCode()
	}
	t, err := t.withPorts(in.Ports, in.Preview)
	if err != nil {
		return nil, err
	}
	if slices.Contains(in.Taken.Apps, in.Name) {
		return nil, fmt.Errorf("there is already an app or install named %s on this stack; choose another name", in.Name)
	}
	if in.Domain == "" {
		return nil, fmt.Errorf("the stack has no domain; public hosts need one")
	}
	if err := config.ValidateDomain(in.Domain); err != nil {
		return nil, fmt.Errorf("the stack's domain: %w", err)
	}
	if vs := CheckCatalog(t, in.Catalog); len(vs) > 0 {
		return nil, vs
	}
	org := DefaultOrg
	ns := "app-" + in.Name
	p := &Plan{Template: t.Name, Name: in.Name, Namespace: ns, Hosts: map[string]string{}, Tools: slices.Clone(t.AI.Tools), Prompts: slices.Clone(t.AI.Prompts)}
	built := t.builtComponents()

	// Names: the template's fixed repository and host are defaults for the
	// first install; a later one falls back to its own name.
	for _, c := range t.Components {
		if dep := recipes.DependencyApp(in.Name, c.Name); slices.Contains(in.Taken.Apps, dep) {
			return nil, fmt.Errorf("%s is already an app on this stack; choose another install name", dep)
		}
	}
	repoName := in.Name
	if t.Source != nil && t.Source.RepoName != "" {
		repoName = t.Source.RepoName
		// The template's repository name is a default: when the repository
		// or its ArgoCD application exists, the install's own name is used.
		app, _ := PipelineApp(org, repoName, "")
		taken := slices.Contains(in.Taken.Repos, repoName) || slices.ContainsFunc(in.Taken.ArgoApps, func(a string) bool {
			return a == app || strings.HasPrefix(a, app+"-")
		})
		if taken {
			p.Notes = append(p.Notes, fmt.Sprintf("Repository %s/%s exists already, so this install uses %s/%s.", org, repoName, org, in.Name))
			repoName = in.Name
		}
	}
	if t.Source != nil && slices.Contains(in.Taken.Repos, repoName) {
		return nil, fmt.Errorf("repository %s/%s exists already; choose another install name", org, repoName)
	}
	// The ArgoCD applications and images are named for the repository, the
	// way the build pipeline names them, so a push deploys only to its own.
	argoApps, images := map[string]string{}, map[string]string{}
	for _, c := range built {
		comp := ""
		if len(built) > 1 {
			comp = c.Name
		}
		a, err := PipelineApp(org, repoName, comp)
		if err != nil {
			return nil, err
		}
		if slices.Contains(in.Taken.ArgoApps, a) {
			return nil, fmt.Errorf("ArgoCD already has an application named %s; choose another install name", a)
		}
		if images[c.Name], err = PipelineImage(org, repoName, comp); err != nil {
			return nil, err
		}
		argoApps[c.Name] = a
	}

	// Hosts: the install's name, or the label a component fixes (a second
	// exposed component needs one) while it is free; then every host goes
	// through the engine's collision check.
	var resolved recipes.Resolved
	extra := map[string][]string{}
	for _, c := range built {
		if c.Expose == nil {
			if len(in.ExtraHosts[c.Name]) > 0 {
				return nil, fmt.Errorf("%s has no public port, so it cannot have domains", c.Name)
			}
			continue // a background worker has no host
		}
		label := c.Expose.Host
		if label == "" {
			label = in.Name
		}
		host := label + "." + in.Domain
		if label != in.Name && takenHost(in.Taken.Hosts, host) {
			p.Notes = append(p.Notes, fmt.Sprintf("%s is served already, so %s gets %s.%s.", host, c.Name, in.Name, in.Domain))
			label, host = in.Name, in.Name+"."+in.Domain
		}
		if recipes.IsReservedHost(label) {
			return nil, fmt.Errorf("%s is a host Hatchyard keeps for itself; choose another install name", label)
		}
		p.Hosts[c.Name] = host
		resolved.Hosts = append(resolved.Hosts, recipes.ResolvedHost{Host: host, Port: c.Name, Number: c.Expose.Port})
		if hs := in.ExtraHosts[c.Name]; len(hs) > 0 {
			if err := recipes.CheckExtraHosts(hs, in.Domain); err != nil {
				return nil, fmt.Errorf("%s: %w", c.Name, err)
			}
			for _, h := range hs {
				resolved.Hosts = append(resolved.Hosts, recipes.ResolvedHost{Host: h, Port: c.Name, Number: c.Expose.Port, Extra: true})
			}
			extra[c.Name] = hs
		}
	}
	seen := map[string]bool{}
	for _, h := range resolved.Hosts {
		if seen[h.Host] {
			return nil, fmt.Errorf("%s is asked for twice", h.Host)
		}
		seen[h.Host] = true
	}
	if err := resolved.CheckHosts(in.Taken.Hosts); err != nil {
		return nil, err
	}
	for c := range in.ExtraHosts {
		if _, ok := p.Hosts[c]; !ok {
			if _, isComp := t.component(c); !isComp {
				return nil, fmt.Errorf("domains are given for %s, which is not a component", c)
			}
		}
	}

	// 1. Platform pieces and what they require, each after what it needs:
	// the template's own, and those its recipe components need.
	p.Steps = append(p.Steps, platformSteps(append(append(slices.Clone(t.NeedsPlatform), t.Implied()...), t.recipeBlocks(in.Catalog)...), in)...)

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

	// 3. The namespace, always, with the install's AppProject.
	cloneURL := fmt.Sprintf("https://gitea.%s/%s/%s.git", in.Domain, org, repoName)
	nsStep, err := t.namespaceStep(in.Name, ns, cloneURL, built)
	if err != nil {
		return nil, err
	}
	p.Steps = append(p.Steps, Step{Kind: StepNamespace, Title: "Prepare namespace " + ns + " (limits, network rules, deploy permissions)", Namespace: nsStep})

	// 4. The starter repository, with deploy/ for each built component.
	if t.Source != nil {
		files := map[string]string{".hatchyard/pipeline.yaml": pipelineFile(built)}
		for _, c := range built {
			fs, err := DeployFiles(t, c, DeployInput{Name: in.Name, App: appName(in.Name, c, len(built)), Namespace: ns,
				Image: images[c.Name], Dir: deployDir(c, len(built))})
			if err != nil {
				return nil, err
			}
			for k, v := range fs {
				files[k] = v
			}
		}
		rs := &RepoStep{Org: org, Name: repoName, Starter: t.Source.Starter, Git: t.Source.Git, Ref: t.Source.Ref, Files: files, CloneURL: cloneURL}
		title := fmt.Sprintf("Create repository %s/%s and push the starter code", org, repoName)
		if t.OwnDockerfile() {
			title = fmt.Sprintf("Create repository %s/%s with your code and its Dockerfile", org, repoName)
		}
		if in.SourceRepo != "" {
			rs.Import, rs.ImportRef = in.SourceRepo, in.SourceRef
			title = fmt.Sprintf("Copy %s into %s/%s and add the build files it lacks", in.SourceRepo, org, repoName)
		}
		p.Steps = append(p.Steps, Step{Kind: StepRepo, Title: title, Repo: rs})
	}

	// 5. Recipe components and each built component's env.
	cs := &ComponentsStep{Namespace: ns, Apps: t.recipeApps(in.Name)}
	if cs.Env, err = t.componentEnv(built, p.Hosts); err != nil {
		return nil, err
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

	// 6. ArgoCD applications (sync off), 7. the hosts, then 8. the first
	// builds, which hand each application its image and sync it.
	var deploys, hostSteps, builds []Step
	for _, c := range built {
		app, objects := argoApps[c.Name], appName(in.Name, c, len(built))
		deploys = append(deploys, Step{Kind: StepDeploy, Title: fmt.Sprintf("Create the ArgoCD application for %s (%s)", c.Name, strategyTitle[t.Pipeline.StrategyOrDefault()]),
			Deploy: &DeployStep{Component: c.Name, App: app, Project: ns, RepoURL: cloneURL, Path: deployDir(c, len(built)), Namespace: ns,
				SourceRepo: org + "/" + repoName}})
		if h, ok := p.Hosts[c.Name]; ok {
			hosts := append([]string{h}, extra[c.Name]...)
			ing, err := HostIngresses(in.Name, objects, hosts)
			if err != nil {
				return nil, err
			}
			hostSteps = append(hostSteps, Step{Kind: StepHosts, Title: "Publish " + c.Name + " at " + strings.Join(hosts, ", "),
				Hosts: &HostsStep{Component: c.Name, Namespace: ns, Service: objects, Hosts: hosts, Ingresses: ing}})
		}
		// The first build runs even with the pipeline off: without it
		// nothing is live.
		title := fmt.Sprintf("Build, scan and release %s", c.Name)
		if h, ok := p.Hosts[c.Name]; ok {
			title += " at https://" + h
		}
		builds = append(builds, Step{Kind: StepBuild, Title: title,
			Build: &BuildStep{Component: c.Name, Repo: org + "/" + repoName, App: app, Ref: "refs/heads/main"}})
	}
	p.Steps = append(append(append(p.Steps, deploys...), hostSteps...), builds...)
	p.Done = t.doneText(p)
	return p, nil
}

// platformSteps are the StepPlatform steps for the building blocks need
// names that in.Installed lacks, with what they require, each after what it
// needs (PlatformOrder). They come before every step that needs them, and
// the console's runner waits for each to be installed and ready before it
// goes on.
func platformSteps(need []string, in PlanInput) []Step {
	var out []Step
	for _, b := range PlatformOrder(need, in.Requires) {
		if slices.Contains(in.Installed, b) {
			continue
		}
		s := Step{Kind: StepPlatform, Bundle: b, Title: "Install " + PlatformTitle(b)}
		if in.Available != nil && !slices.Contains(in.Available, b) {
			s.Blocked = PlatformTitle(b) + " is not in this release's catalog yet"
		}
		out = append(out, s)
	}
	return out
}

// recipeBlocks are the building blocks the template's recipe components
// need on the cluster (recipes.Recipe.Blocks): Argo Rollouts when one of
// them, or a recipe it requires, upgrades blue/green.
func (t *Template) recipeBlocks(catalog map[string]*recipes.Recipe) []string {
	var out []string
	for _, c := range t.Components {
		if c.Built() {
			continue
		}
		for _, b := range catalog[c.Recipe].Blocks(catalog) {
			if !slices.Contains(out, b) {
				out = append(out, b)
			}
		}
	}
	return out
}

// recipeApps is the recipe components of an install, in template order.
func (t *Template) recipeApps(install string) []RecipeApp {
	var out []RecipeApp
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
		out = append(out, RecipeApp{Component: c.Name, App: recipes.DependencyApp(install, c.Name), Recipe: c.Recipe, Version: c.Version, Size: size, Config: cfg, Setup: setup})
	}
	return out
}

// componentEnv is each built component's Secret <component>-env, with the
// host and url references filled from hosts (component -> its stack host)
// and the dep and input references kept for the box.
func (t *Template) componentEnv(built []Component, hosts map[string]string) ([]ComponentEnv, error) {
	var out []ComponentEnv
	for _, c := range built {
		e := ComponentEnv{Component: c.Name, Secret: c.Name + "-env", Env: map[string]string{}, Creds: map[string]string{}}
		for _, key := range t.WiringOrder {
			if parts := strings.SplitN(key, ".", 3); parts[0] == c.Name && parts[1] == "env" {
				v, err := Rewrite(t.Wiring[key], func(r Ref) (string, bool) {
					switch r.Kind {
					case "host":
						return hosts[r.Path[0]], true
					case "url":
						return "https://" + hosts[r.Path[0]], true
					}
					return "", false // dep and input: resolved on the box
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
		if t.SetsPort(c) && c.Expose.Port > 0 { // 0: a preview, planned without code
			e.Env[PortEnv] = strconv.Itoa(c.Expose.Port)
		}
		if len(e.Env)+len(e.Creds) > 0 {
			out = append(out, e)
		}
	}
	return out, nil
}

func takenHost(taken []string, host string) bool {
	r := recipes.Resolved{Hosts: []recipes.ResolvedHost{{Host: host}}}
	return r.CheckHosts(taken) != nil
}

// projectKinds are the namespaced kinds an install's ArgoCD applications
// may create. Ingress is not one: Hatchyard owns every public host
// (Ruling T10).
var projectKinds = [][2]string{
	{"apps", "Deployment"}, {"argoproj.io", "Rollout"}, {"", "Service"},
	{"", "ConfigMap"}, {"", "PersistentVolumeClaim"},
}

// DeployKindAllowed reports whether a document of apiVersion and kind may
// be committed to an install's deploy/ folder: one of the kinds its
// AppProject lets ArgoCD create (Project), or the folder's own
// kustomization, which ArgoCD reads and never creates. Ingress is never
// allowed: Hatchyard owns every public host. sites.publish checks a
// change with it before the commit, so the refusal comes at once instead
// of from ArgoCD's sync.
func DeployKindAllowed(apiVersion, kind string) bool {
	group, _, ok := strings.Cut(apiVersion, "/")
	if !ok {
		group = ""
	}
	if group == "kustomize.config.k8s.io" && kind == "Kustomization" {
		return true
	}
	for _, k := range projectKinds {
		if k[0] == group && k[1] == kind {
			return true
		}
	}
	return false
}

// namespaceStep sizes the namespace for the built components and writes
// the install's AppProject.
func (t *Template) namespaceStep(install, ns, repoURL string, built []Component) (*NamespaceStep, error) {
	var cpu, mem, eph resource.Quantity
	pods := 0
	var ports []int
	for _, c := range built {
		size := c.Size
		if size == "" {
			size = "small"
		}
		sz := builtSizes[size]
		copies := max(c.Replicas, 1)
		if c.Expose != nil {
			ports = append(ports, c.Expose.Port)
			if t.Pipeline.StrategyOrDefault() == "bluegreen" {
				copies *= 2
			}
		} else {
			copies++ // a rolling update starts one more
		}
		for range copies {
			cpu.Add(resource.MustParse(sz.cpu))
			mem.Add(resource.MustParse(sz.memory))
			eph.Add(resource.MustParse(sz.ephemeral))
		}
		pods += copies
	}
	return &NamespaceStep{Namespace: ns, QuotaCPU: cpu.String(), QuotaMemory: mem.String(), QuotaEphemeral: eph.String(), QuotaPods: pods, IngressPorts: ports,
		Project: Project(install, ns, repoURL), RepoURL: repoURL}, nil
}

// Project is the ArgoCD AppProject of an install (Ruling T9): its own
// repository as the only source, its own namespace as the only destination,
// no cluster-scoped kinds, and only the namespaced kinds an app needs. It
// is named after the namespace and lives in ArgoCD's namespace.
func Project(install, ns, repoURL string) map[string]any {
	var kinds []any
	for _, k := range projectKinds {
		kinds = append(kinds, map[string]any{"group": k[0], "kind": k[1]})
	}
	return map[string]any{
		"apiVersion": "argoproj.io/v1alpha1",
		"kind":       "AppProject",
		"metadata":   map[string]any{"name": ns, "namespace": ArgoNamespace, "labels": map[string]any{"app.kubernetes.io/managed-by": "hatchyard", "app.kubernetes.io/part-of": install}},
		"spec": map[string]any{
			"description":                "Hatchyard install " + install + ": deploys only into " + ns,
			"sourceRepos":                []any{repoURL},
			"destinations":               []any{map[string]any{"server": "https://kubernetes.default.svc", "namespace": ns}},
			"clusterResourceWhitelist":   []any{},
			"namespaceResourceWhitelist": kinds,
		},
	}
}

var platformTitle = map[string]string{
	"gitea": "Gitea (code hosting)", "registry": "the image registry", "jenkins": "Jenkins (build and scan)",
	"argocd": "ArgoCD (deploys)", "rollouts": "Argo Rollouts (blue/green)",
}

// PlatformTitle is a platform piece in plain words, for a plan step.
func PlatformTitle(b string) string {
	if t := platformTitle[b]; t != "" {
		return t
	}
	return b
}

// PlatformOrder is the platform pieces need names, with every piece they
// require (at any depth, from requires: a piece's requires in the bundle
// catalog), each listed once and after everything it requires: the order
// they can be installed in, since the installer refuses a piece whose
// requires are missing. Ties keep the order of Platform, then names.
// A cycle cannot come from a checked catalog; a piece in one is listed
// once all the same.
func PlatformOrder(need []string, requires map[string][]string) []string {
	all := map[string]bool{}
	var add func(b string)
	add = func(b string) {
		if all[b] {
			return
		}
		all[b] = true
		for _, d := range requires[b] {
			add(d)
		}
	}
	for _, b := range need {
		add(b)
	}
	left := make([]string, 0, len(all))
	for b := range all {
		left = append(left, b)
	}
	sortPlatform(left)
	var out []string
	placed := map[string]bool{}
	for len(left) > 0 {
		pick := 0 // in a cycle, the first left
		for i, b := range left {
			ready := true
			for _, d := range requires[b] {
				ready = ready && placed[d]
			}
			if ready {
				pick = i
				break
			}
		}
		placed[left[pick]] = true
		out = append(out, left[pick])
		left = slices.Delete(left, pick, pick+1)
	}
	return out
}

// sortPlatform sorts names in the order of Platform, unknown names last by
// name.
func sortPlatform(names []string) {
	rank := func(b string) int {
		if i := slices.Index(Platform, b); i >= 0 {
			return i
		}
		return len(Platform)
	}
	sort.SliceStable(names, func(i, j int) bool {
		ri, rj := rank(names[i]), rank(names[j])
		if ri != rj {
			return ri < rj
		}
		return names[i] < names[j]
	})
}

var strategyTitle = map[string]string{"bluegreen": "blue/green", "recreate": "replace in place"}

// BuiltComponents are the template's built components, in its order:
// the ones with an environment of their own (Environment).
func (t *Template) BuiltComponents() []Component { return t.builtComponents() }

// DeployDir is the folder of the built component's deploy files in the
// install's repository, as the plan writes it.
func (t *Template) DeployDir(component string) string {
	built := t.builtComponents()
	for _, c := range built {
		if c.Name == component {
			return deployDir(c, len(built))
		}
	}
	return ""
}

// WiredEnvNames are the names the plan writes into component's Secret
// <component>-env, sorted: its wiring and its credentials' variables. No
// variable of the team's may take one.
func (t *Template) WiredEnvNames(component string) []string {
	set := map[string]bool{}
	for _, key := range t.WiringOrder {
		if parts := strings.SplitN(key, ".", 3); len(parts) == 3 && parts[0] == component && parts[1] == "env" {
			set[parts[2]] = true
		}
	}
	for _, cr := range t.Credentials {
		if cr.For == component {
			for v := range cr.Env {
				set[v] = true
			}
		}
	}
	for _, c := range t.Components {
		if c.Name == component && t.SetsPort(c) {
			set[PortEnv] = true
		}
	}
	out := make([]string, 0, len(set))
	for n := range set {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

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

func deployDir(c Component, built int) string {
	if built == 1 {
		return "deploy"
	}
	return DeployFolder + c.Name
}

func (t *Template) doneText(p *Plan) string {
	var b strings.Builder
	var comps []string
	for c := range p.Hosts {
		comps = append(comps, c)
	}
	sort.Strings(comps)
	for _, c := range comps {
		fmt.Fprintf(&b, "Your %s is live at https://%s. ", lowerFirst(t.Title), p.Hosts[c])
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

// lowerFirst is s with its first letter in lower case, so a title reads
// inside a sentence and keeps its names (Dockerfile).
func lowerFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToLower(s[:1]) + s[1:]
}
