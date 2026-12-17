package console

// Installing a stack template from the marketplace (Ruling T6 of
// docs/specs/2026-12-04-hatchyard-templates.md). The form asks for a name,
// the template's inputs and its credentials (the vault pickers the app
// pages use), and shows the plan in plain words. Installing checks it all,
// records the install on the stack (a gateway app of kind template), sends
// its values, and writes the plan's steps to the console's database; the
// runner (templates_run.go) carries them out.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/recipes"
	"github.com/hatch-work/hatchyard/internal/templates"
	"github.com/hatch-work/hatchyard/internal/vault"
)

// maxInputValue caps one input's value.
const maxInputValue = 4096

// templateView is what the template pages draw.
type templateView struct {
	Template, Title, Summary string
	InstallName              string
	Action                   string
	Inputs                   []templateInput
	Plan                     []string
	Notes                    []string
	Blocked                  string
	// Addresses are the hosts the plan gives the form's name, each with
	// its pattern (planAddress); Patterns are the patterns alone.
	Addresses []planAddress
	Patterns  []string
	// Builds: the template builds code and deploys it (its form says so).
	Builds bool
	// Blocks are the building blocks Deploy installs first, in plain
	// words, and BlocksTime roughly how long that takes.
	Blocks, BlocksTime string
	// One install's progress; Label and Tone are its pill (templateShown).
	ID          string
	State       string
	Label, Tone string
	Reason      string
	// OpReason is why the install stopped when the failed step is ours to
	// fix, for site admins only; Reason is shown only for the customer's
	// own code.
	OpReason string
	Steps    []templateStepRow
	Done     string
	Running  bool
	Failed   bool
	Removed  bool
	// AppStack: the template is a set of ready-made apps, each installed
	// as an app of its own (templates_stack.go).
	AppStack bool
	// Parts are an app stack's component names, in install order.
	Parts []string
	// Workspace: the workspace's gateway runs the install (workspaceRuns),
	// and the page only shows its state; AI: an AI made it over MCP.
	// AppHref is its app's page.
	Workspace, AI bool
	AppHref       string
	// OwnSource: the template may start from the team's own code, so the
	// form asks where to start from (Starts), with the repository's
	// address and branch.
	OwnSource             bool
	Starts                []startOption
	SourceRepo, SourceRef string
	// Upload is the upload control: the form's "Upload my project", or on
	// a finished site install's page "Upload a new version". nil hides it.
	Upload *uploadBox
	// EnvHref is the app's Environment page (appenv.go), once it is
	// installed and has a built component.
	EnvHref string
}

type templateInput struct {
	Input, Label, Describe, Value string
	Secret, Required              bool
}

type templateStepRow struct {
	Title, State, Detail string
	// Label and Tone are State as a customer sees it (runStepLabel);
	// OpDetail is the runner's own words on a step that is ours to fix,
	// set for site admins only.
	Label, Tone, OpDetail string
	// Href is the page of the app an app stack's step installs.
	Href string
}

// templateRow is one install in the stack's list.
type templateRow struct {
	ID, Name, Template, State string
	// Label and Tone are its pill (templateShown).
	Label, Tone string
	// AI: an AI made the install over MCP.
	AI bool
}

func (s *Server) shippedTemplate(name string) (*templates.Template, bool) {
	t, ok := s.tmpls[name]
	return t, ok
}

// templateDomain is the stack's domain, which public hosts are planned and
// claimed under: the one its gateway says it serves (GET /api/install),
// since the gateway refuses claims outside it. A gateway from before the
// field, or one that cannot be read, leaves the domain read from its
// address.
func (s *Server) templateDomain(ctx context.Context, in *Install, c *client.Client) string {
	if s.stackDomain != nil {
		return s.stackDomain(in)
	}
	info, err := cachedRead(s, ctx, in.ID, "install", func(ctx context.Context) (gateway.InstallInfo, error) {
		return c.Install(ctx)
	})
	if err == nil && info.Domain != "" {
		return info.Domain
	}
	d, _ := stackDomainOf(in.URL)
	return d
}

// planTemplate plans the template for the stack as it is now. blocked is a
// plain sentence when the plan cannot run yet.
// With readTools the plan also checks Gitea's repositories and ArgoCD's
// applications (the install itself does; the form's preview does not, so
// looking at the form makes no key). attempt is set when the plan is for
// an install being made, not the form's preview: only then is a capacity
// problem logged at Error.
func (s *Server) planTemplate(ctx context.Context, r *http.Request, in *Install, c *client.Client, t *templates.Template, name string, readTools, attempt bool) (*templates.Plan, string, error) {
	bundles, err := c.ListBundles(ctx)
	if err != nil {
		return nil, "", err
	}
	apps, err := c.ListApps(ctx)
	if err != nil {
		return nil, "", err
	}
	// The form's preview is planned before the code is chosen; an install
	// the console runs itself starts from the starter.
	pin := templates.PlanInput{Name: name, Domain: s.templateDomain(ctx, in, c), Catalog: s.recipes, Available: templates.Platform, MaxApps: gateway.DefaultMaxApps,
		Requires: s.blockRequires(), Preview: !attempt}
	for _, b := range bundles {
		pin.Installed = append(pin.Installed, b.Name)
	}
	for _, a := range apps {
		pin.Taken.Apps = append(pin.Taken.Apps, a.Name)
		pin.Taken.Hosts = append(pin.Taken.Hosts, a.Hosts...)
		pin.Taken.Hosts = append(pin.Taken.Hosts, a.ExtraHosts...)
		// An app not deployed yet has no hosts now, but will have these.
		if rec, ok := s.recipes[a.Recipe]; ok && a.Template == "" && pin.Domain != "" {
			pin.Taken.Hosts = append(pin.Taken.Hosts, recipes.PlannedHosts(rec, a.Name, pin.Domain, a.Prefixes)...)
		}
	}
	if ops, ok := s.templateOpsOf(in); ok && readTools {
		pin.Taken.Repos, pin.Taken.ArgoApps = s.takenByTools(ctx, ops, bundles)
	}
	all, err := s.vault.List(ctx, member(r))
	if err != nil {
		return nil, "", err
	}
	for _, cr := range all {
		if !cr.Orphaned() && s.vault.Can(member(r), vault.ActionBind, cr) {
			pin.Vault = append(pin.Vault, cr.Type)
		}
	}
	p, err := t.Plan(pin)
	if err != nil {
		var limit *templates.AppLimitError
		if errors.As(err, &limit) {
			_, msg := s.capacityProblem(r, in, gateway.ReasonAppLimit, sentence(err.Error()), limit.What, nil, attempt)
			return nil, msg, nil
		}
		return nil, sentence(err.Error()), nil
	}
	for _, st := range p.Steps {
		if st.Kind == templates.StepPlatform && st.Blocked != "" {
			return p, sentence(st.Blocked), nil
		}
	}
	// Missing building blocks are installed first, by someone who may.
	if msg := s.blocksProblem(r, in, planBlocks(p)); msg != "" {
		return p, msg, nil
	}
	for _, st := range p.Steps {
		if st.Blocked != "" {
			return p, sentence(st.Blocked), nil
		}
		if st.Kind == templates.StepRepo && st.Repo.Git != "" {
			return p, "This template's starter code comes from another Git repository, which the console cannot copy yet.", nil
		}
	}
	return p, "", nil
}

// takenByTools reads the repositories of the templates' Gitea organisation
// and the names of ArgoCD's applications, with a read-only key made for
// this and revoked at once (it expires on the stack within minutes
// anyway). What cannot be read is left out: the steps themselves refuse a
// repository or application that is someone else's.
func (s *Server) takenByTools(ctx context.Context, ops templateOps, bundles []gateway.Bundle) (repos, argoApps []string) {
	var grants []string
	for _, b := range bundles {
		if (b.Name == "gitea" || b.Name == "argocd") && b.Scopes["read"] != nil {
			grants = append(grants, b.Name+":read")
		}
	}
	if len(grants) == 0 {
		return nil, nil
	}
	name := "tmpl-plan-" + newTemplateID()[:10]
	key, _, err := ops.CreateKeyExpiring(ctx, name, grants, 10*time.Minute)
	if err != nil {
		return nil, nil
	}
	defer ops.RevokeKey(context.WithoutCancel(ctx), name)
	if slices.Contains(grants, "gitea:read") {
		for page := 1; page <= 20; page++ {
			out, err := ops.CallTool(ctx, key, "gitea.org_list_repos", map[string]any{"org": templates.DefaultOrg, "page": page, "limit": 50})
			if err != nil {
				break
			}
			items, _ := out["items"].([]any)
			for _, it := range items {
				m, _ := it.(map[string]any)
				if n, _ := m["name"].(string); n != "" {
					repos = append(repos, strings.ToLower(n))
				}
			}
			if len(items) < 50 {
				break
			}
		}
	}
	if slices.Contains(grants, "argocd:read") {
		if out, err := ops.CallTool(ctx, key, "argocd.app_list", map[string]any{}); err == nil {
			items, _ := out["items"].([]any)
			for _, it := range items {
				m, _ := it.(map[string]any)
				meta, _ := m["metadata"].(map[string]any)
				if n, _ := meta["name"].(string); n != "" {
					argoApps = append(argoApps, n)
				}
			}
		}
	}
	return repos, argoApps
}

// blockRequires is each platform bundle's requires, from the console's
// bundle catalog, which is the release the workspaces run.
func (s *Server) blockRequires() map[string][]string {
	if s.catalog == nil {
		return nil
	}
	out := map[string][]string{}
	for _, n := range s.catalog.Names() {
		if m, _, err := s.catalog.Get(n); err == nil && len(m.Requires) > 0 {
			out[n] = slices.Clone(m.Requires)
		}
	}
	return out
}

// planWords is the plan in plain words: what installing does.
func planWords(p *templates.Plan) []string {
	var out []string
	for _, st := range p.Steps {
		if st.Title != "" {
			out = append(out, st.Title)
		}
	}
	return out
}

func (s *Server) templateInstallPage(w http.ResponseWriter, r *http.Request, in *Install) {
	t, ok := s.shippedTemplate(r.PathValue("template"))
	if !ok {
		s.message(w, http.StatusNotFound, "Template not in the marketplace", "There is no template by that name in the marketplace.")
		return
	}
	if !s.canDeploy(r) {
		s.deployRefused(w)
		return
	}
	s.renderTemplateNew(w, r, in, t, http.StatusOK, "", nil)
}

func (s *Server) renderTemplateNew(w http.ResponseWriter, r *http.Request, in *Install, t *templates.Template, status int, errMsg string, form url.Values) {
	st := stateOf(r)
	row := rowOf(*in)
	name := t.Name
	if form != nil {
		name = strings.TrimSpace(form.Get("name"))
	}
	base := "/installs/" + in.ID + "/market/templates/" + url.PathEscape(t.Name)
	v := templateView{Template: t.Name, Title: templateItem{t: t}.Title(), Summary: t.Summary, InstallName: name,
		Action: base + "/install"}
	if t.TakesOwnRepo() {
		v.OwnSource, v.Starts = true, startOptions(t, defaultStart(t))
		if form != nil {
			v.Starts = startOptions(t, startFromOf(t, form))
			v.SourceRepo, v.SourceRef = strings.TrimSpace(form.Get("source_repo")), strings.TrimSpace(form.Get("source_ref"))
		}
		v.Upload = newUploadBox(base+"/upload", st.session.CSRF, "Upload and install")
	}
	v.Builds = len(t.BuiltComponents()) > 0
	for _, n := range t.InputOrder {
		ti := t.Inputs[n]
		f := templateInput{Input: "input." + n, Label: inputLabel(n), Describe: ti.Describe, Secret: ti.Secret, Required: ti.Default == nil}
		if !ti.Secret {
			if ti.Default != nil {
				f.Value = *ti.Default
			}
			if form != nil {
				f.Value = form.Get(f.Input)
			}
		}
		v.Inputs = append(v.Inputs, f)
	}
	rec := templateNeeds(t)
	if t.AppStack() {
		// Each app's secret settings and credentials, as the app order
		// page asks for them.
		v.AppStack, v.Inputs, rec = true, s.stackInputs(t), s.stackNeeds(t)
		for _, c := range t.Components {
			v.Parts = append(v.Parts, c.Name)
		}
	}
	var picked map[string]string
	if form != nil {
		picked = map[string]string{}
		for _, n := range rec.Needs {
			picked[n.As] = form.Get("cred." + n.As)
		}
	}
	var needs []needField
	var err error
	if t.AppStack() {
		needs, err = s.stackNeedFields(r, t, picked)
	} else {
		needs, err = s.needFields(r, rec, "", nil, picked)
	}
	if err != nil {
		panic(err)
	}
	if c, ok := s.installClient(in); !ok {
		v.Blocked = s.keyUnreadableNote(r, in).Text
	} else {
		ctx, cancel := context.WithTimeout(r.Context(), 2*gatewayTimeout)
		defer cancel()
		planName := name
		if templates.CheckInstallName(planName) != nil {
			planName = t.Name
		}
		p, blocked, err := s.planTemplate(ctx, r, in, c, t, planName, false, false)
		switch {
		case err != nil:
			v.Blocked = s.reachNoteOf(r, in, err).Text
		default:
			v.Blocked = blocked
			if p != nil {
				v.Plan, v.Notes = planWords(p), p.Notes
				v.Addresses, v.Patterns = planAddresses(p, planName)
				v.Blocks, v.BlocksTime = blockNames(planBlocks(p)), blocksTime(planBlocks(p))
			}
		}
	}
	p := page{Title: "Install " + v.Title, Account: st.account, CSRF: st.session.CSRF, Install: &row, Error: errMsg,
		NeedFields: needs, CanDeploy: true, MaxAppName: gateway.MaxAppName, Tmpl: &v}
	for _, f := range needs {
		p.Blocked = p.Blocked || f.Blocked
	}
	s.render(w, status, "template_new", p)
}

// The add form's words about where the site goes, in one place.
const (
	addFormAddress = "Its address:"
	addFormPattern = "With another name:"
	addFormOnline  = "This builds it and puts it online. It takes a few minutes."
)

// planAddress is one public host the plan gives, and its pattern: the
// host with the name written <name>, such as <name>.example.com, which
// console.js fills in as the name is typed. Pattern is "" for a host that
// does not begin with the name: it stays as it is whatever the name.
type planAddress struct{ Host, Pattern string }

// planAddresses are plan p's public hosts for the name it was planned
// with, and the patterns among them.
func planAddresses(p *templates.Plan, name string) (out []planAddress, patterns []string) {
	for _, h := range p.PublicHosts() {
		a := planAddress{Host: h}
		if rest, ok := strings.CutPrefix(h, name); ok && name != "" {
			a.Pattern = "<name>" + rest
			patterns = append(patterns, a.Pattern)
		}
		out = append(out, a)
	}
	return out, patterns
}

// readTemplateInputs checks the posted inputs. It writes nothing.
func readTemplateInputs(t *templates.Template, form url.Values) (map[string]string, string) {
	out := map[string]string{}
	for _, n := range t.InputOrder {
		ti := t.Inputs[n]
		v := strings.TrimSpace(form.Get("input." + n))
		label := inputLabel(n)
		if v == "" {
			if ti.Default == nil {
				return nil, label + " is needed."
			}
			continue
		}
		if len(v) > maxInputValue {
			return nil, fmt.Sprintf("%s is longer than %d characters.", label, maxInputValue)
		}
		if strings.ContainsAny(v, "\x00\r") {
			return nil, label + " holds characters it may not."
		}
		if ti.Pattern != "" {
			re, err := regexp.Compile("^(?:" + ti.Pattern + ")$")
			if err != nil || !re.MatchString(v) {
				return nil, label + " is not in the form the template asks for."
			}
		}
		out[n] = v
	}
	return out, ""
}

func newTemplateID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func (s *Server) templateCreate(w http.ResponseWriter, r *http.Request, in *Install) {
	t, ok := s.shippedTemplate(r.PathValue("template"))
	if !ok {
		s.message(w, http.StatusNotFound, "Template not in the marketplace", "There is no template by that name in the marketplace. Nothing was installed.")
		return
	}
	if !s.canDeploy(r) {
		s.deployRefused(w)
		return
	}
	st := stateOf(r)
	m := member(r)
	again := func(status int, msg string) { s.renderTemplateNew(w, r, in, t, status, msg, r.PostForm) }
	name := strings.TrimSpace(r.PostForm.Get("name"))
	if err := templates.CheckInstallName(name); err != nil {
		again(http.StatusBadRequest, sentence(err.Error())+" Nothing was installed.")
		return
	}
	if t.AppStack() {
		s.stackCreate(w, r, in, t, name)
		return
	}
	if t.TakesOwnRepo() {
		switch startFromOf(t, r.PostForm) {
		case startRepo:
			s.templateFromRepo(w, r, in, t, name, again)
			return
		case startUpload:
			again(http.StatusBadRequest, uploadNeedsJS+" Nothing was installed.")
			return
		}
	}
	inputs, bad := readTemplateInputs(t, r.PostForm)
	if bad != "" {
		again(http.StatusBadRequest, bad+" Nothing was installed.")
		return
	}
	rec := templateNeeds(t)
	picks, bad, err := s.readNeeds(r, rec, "", nil)
	if err != nil {
		panic(err)
	}
	if bad != "" {
		again(http.StatusBadRequest, bad+" Nothing was installed.")
		return
	}
	for _, p := range picks {
		if p.ask {
			again(http.StatusBadRequest, "A template install cannot wait for a credential's owner yet. Pick one you can use, or ask its owner to share it first. Nothing was installed.")
			return
		}
	}
	c, ok := s.installClient(in)
	if !ok {
		again(http.StatusInternalServerError, s.keyUnreadableText(r, in))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 4*gatewayTimeout)
	defer cancel()
	plan, blocked, err := s.planTemplate(ctx, r, in, c, t, name, true, true)
	if err != nil {
		again(http.StatusBadGateway, s.problemText(r, in, err)+" Nothing was installed.")
		return
	}
	if blocked != "" {
		again(http.StatusConflict, blocked+" Nothing was installed.")
		return
	}
	if _, err := templates.PlanWork(plan); err != nil {
		again(http.StatusInternalServerError, "The plan could not be made ready for the workspace: "+sentence(err.Error())+" Nothing was installed.")
		return
	}
	planJSON, err := json.Marshal(plan)
	if err != nil {
		panic(err)
	}

	// Then write: the install on the stack, the team's record, the values,
	// the steps.
	a, err := c.CreateApp(ctx, gateway.AppInput{Name: name, Template: t.Name, CreatedBy: "console:" + normalizeEmail(st.account.Email), Hosts: plan.PublicHosts()})
	if err != nil {
		status, msg := s.appGatewayProblem(r, in, err)
		again(status, msg+" Nothing was installed.")
		return
	}
	if !isInstallID(a.ID) || a.Template != t.Name {
		again(http.StatusBadGateway, "The gateway recorded the install but answered in a way this console does not understand. Look at the workspace's apps.")
		return
	}
	ref := appRef(in.InstallID, a.ID)
	var bound []string
	fail := func(status int, msg string) { again(status, msg+" "+s.undoCreate(r, in, c, a, bound)) }
	fp, ok := s.keyFingerprint(in)
	if !ok {
		fail(http.StatusInternalServerError, s.keyUnreadableText(r, in))
		return
	}
	if err := s.store.InsertStackApp(stackApp{TeamID: m.TeamID, StackID: in.InstallID, AppID: a.ID, URL: in.URL, KeySHA256: fp,
		AppName: a.Name, CreatedBy: m.AccountID, CreatedAt: s.now()}); err != nil {
		if errors.Is(err, errAppTaken) {
			s.audit(m.AccountID, "app_create_id_reused", "stack "+in.InstallID+" app "+a.ID)
			again(http.StatusConflict, "The workspace answered with an app id this console already has for another app, so nothing more was done. Check the workspace's apps.")
			return
		}
		panic(err)
	}
	chosen := map[string]string{}
	for _, p := range picks {
		if p.none {
			continue
		}
		if err := s.vault.Bind(r.Context(), m, p.credID, ref); err != nil {
			fail(http.StatusForbidden, "A credential you picked cannot be used for this install.")
			return
		}
		chosen[p.need.As] = p.credID
		bound = append(bound, p.credID)
	}
	push, missing, err := s.planPush(ctx, m.TeamID, ref, rec, a, chosen, nil)
	if err == nil && len(missing) > 0 {
		err = errors.New("missing")
	}
	if err != nil {
		status, msg := s.pushProblem(r, in, err, missing)
		fail(status, msg)
		return
	}
	for _, n := range t.InputOrder {
		if v, ok := inputs[n]; ok {
			push.puts = append(push.puts, pushItem{gateway.TemplateInputNeed + "." + n, v})
		}
	}
	clear(inputs)
	if _, err := execPush(ctx, c, a.ID, &push); err != nil {
		status, msg := s.appGatewayProblem(r, in, err)
		fail(status, msg)
		return
	}
	if err := s.store.SetAppCreds(m.TeamID, in.InstallID, a.ID, credRows(chosen, m.AccountID, s.now())); err != nil {
		panic(err)
	}
	now := s.now()
	ti := templateInstall{ID: newTemplateID(), TeamID: m.TeamID, StackID: in.InstallID, StackURL: in.URL, StackPin: in.PinIP, InstallRow: in.ID, AccountID: m.AccountID,
		Template: t.Name, Name: name, AppID: a.ID, PlanJSON: string(planJSON), State: "running", CreatedAt: now, UpdatedAt: now}
	if err := s.store.InsertTemplateInstall(ti, installSteps(plan)); err != nil {
		if errors.Is(err, errTemplateTaken) {
			fail(http.StatusConflict, "Your team already has an install called "+name+" in this workspace.")
			return
		}
		panic(err)
	}
	s.audit(st.account.ID, "template_install_started", "stack "+in.InstallID+" template "+t.Name+" install "+ti.ID)
	http.Redirect(w, r, "/installs/"+in.ID+"/templates/"+ti.ID, http.StatusSeeOther)
}

// Runner step kinds.
const (
	runCluster   = "cluster"
	runRepo      = "repo"
	runDeploy    = "deploy"
	runBuild     = "build"
	runUndeploy  = "undeploy"
	runUncluster = "uncluster"
	runForget    = "forget"
)

// installSteps are the runner's steps for a plan: the building blocks the
// workspace lacks first (templates_blocks.go), then the cluster part
// (namespace, project, recipe components, settings, addresses: one
// template request), then the ArgoCD applications, then the repository
// with its starter code, whose push starts the pipeline (audit, build,
// scan, deploy to those applications), then the wait for each to run. The
// applications come before the push so the pipeline finds them.
func installSteps(p *templates.Plan) []templateStep {
	var parts []string
	for _, st := range p.Steps {
		if st.Kind == templates.StepComponents {
			for _, a := range st.Components.Apps {
				parts = append(parts, a.Component)
			}
		}
	}
	title := "Prepare the install's own space in the workspace, its settings and its address"
	if len(parts) > 0 {
		title = "Prepare the install's own space in the workspace with its " + strings.Join(parts, ", ") + ", its settings and its address"
	}
	out := append(blockSteps(p), templateStep{Kind: runCluster, Title: title, State: "waiting"})
	out[len(out)-1].Idx = len(out) - 1
	add := func(kind, title string) {
		out = append(out, templateStep{Idx: len(out), Kind: kind, Title: title, State: "waiting"})
	}
	for _, kind := range []templates.StepKind{templates.StepDeploy, templates.StepRepo, templates.StepBuild} {
		for _, st := range p.Steps {
			if st.Kind == kind {
				add(map[templates.StepKind]string{templates.StepDeploy: runDeploy, templates.StepRepo: runRepo, templates.StepBuild: runBuild}[kind], st.Title)
			}
		}
	}
	return out
}

// removeSteps are the runner's steps for taking an install away. The
// repository stays: it is the team's code.
func removeSteps(purge bool) []templateStep {
	what := "Remove the install's space in the workspace; its data is kept until you delete it"
	if purge {
		what = "Remove the install's space in the workspace and delete its data"
	}
	return []templateStep{
		{Idx: 0, Kind: runUndeploy, Title: "Stop ArgoCD deploying the install", State: "waiting"},
		{Idx: 1, Kind: runUncluster, Title: what, State: "waiting", Ref: map[bool]string{true: "purge", false: ""}[purge]},
		{Idx: 2, Kind: runForget, Title: "Forget the install's record and credentials", State: "waiting"},
	}
}

// --- pages ---

// workspaceInstallWords is why the console does not retry or remove an
// install the workspace runs, by who made it.
var workspaceInstallWords = map[string]string{
	madeByAI:        "Your AI made this install, so your AI changes it: ask it to try again or to remove it.",
	madeByWorkspace: "Your workspace runs this install itself. Open its app's page to see it or to remove it.",
}

// workspaceFailedWords is what to do when an install the workspace runs
// stopped, by who made it.
var workspaceFailedWords = map[string]string{
	madeByAI:        "A step stopped. Ask your AI to install it again: it carries on from the step that stopped.",
	madeByWorkspace: "A step stopped. Open its app's page to see why, then remove it and start again.",
}

// liveApps are workspace in's apps as its gateway lists them now, or nil
// when they cannot be read: the pages then show what they knew without.
func (s *Server) liveApps(ctx context.Context, in *Install) []gateway.App {
	c, ok := s.installClient(in)
	if !ok {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, gatewayTimeout)
	defer cancel()
	apps, err := c.ListApps(ctx)
	if err != nil {
		return nil
	}
	return apps
}

// templateApps are the apps of apps that template install ti made: its
// own, and each app of an app stack.
func (s *Server) templateApps(ti templateInstall, apps []gateway.App) []gateway.App {
	if apps == nil || ti.State != "done" {
		return nil
	}
	ids := map[string]bool{ti.AppID: ti.AppID != ""}
	if steps, err := s.store.TemplateSteps(ti.ID); err == nil {
		for _, sp := range steps {
			if id := parseStackRef(sp.Ref).app; sp.Kind == runApp && id != "" {
				ids[id] = true
			}
		}
	}
	var out []gateway.App
	for _, a := range apps {
		if ids[a.ID] {
			out = append(out, a)
		}
	}
	return out
}

// loadTemplateInstall loads the team's install named by {tinst} on in.
func (s *Server) loadTemplateInstall(w http.ResponseWriter, r *http.Request, in *Install) (templateInstall, bool) {
	ti, err := s.store.TemplateInstall(member(r).TeamID, in.InstallID, r.PathValue("tinst"))
	if errors.Is(err, ErrNotFound) {
		s.message(w, http.StatusNotFound, "Install not found", "There is no template install at this address in this workspace.")
		return ti, false
	}
	if err != nil {
		panic(err)
	}
	return ti, true
}

func (s *Server) templatesPage(w http.ResponseWriter, r *http.Request, in *Install) {
	st := stateOf(r)
	row := rowOf(*in)
	list, err := s.store.TemplateInstalls(member(r).TeamID, in.InstallID)
	if err != nil {
		panic(err)
	}
	var apps []gateway.App
	if slices.ContainsFunc(list, func(ti templateInstall) bool { return ti.State == "done" }) {
		apps = s.liveApps(r.Context(), in)
	}
	var rows []templateRow
	for _, ti := range list {
		row := templateRow{ID: ti.ID, Name: ti.Name, Template: ti.Template, State: ti.State, AI: ti.MadeBy == madeByAI}
		row.Label, row.Tone = templateShown(ti.State, s.templateApps(ti, apps))
		rows = append(rows, row)
	}
	s.render(w, http.StatusOK, "templates", page{Title: "Template installs", Account: st.account, CSRF: st.session.CSRF, Install: &row,
		TmplRows: rows, CanDeploy: s.canDeploy(r)})
}

func (s *Server) templateRunPage(w http.ResponseWriter, r *http.Request, in *Install) {
	ti, ok := s.loadTemplateInstall(w, r, in)
	if !ok {
		return
	}
	s.renderTemplateRun(w, r, in, ti, http.StatusOK, "")
}

func (s *Server) renderTemplateRun(w http.ResponseWriter, r *http.Request, in *Install, ti templateInstall, status int, errMsg string) {
	st := stateOf(r)
	row := rowOf(*in)
	steps, err := s.store.TemplateSteps(ti.ID)
	if err != nil {
		panic(err)
	}
	v := templateView{ID: ti.ID, Template: ti.Template, InstallName: ti.Name, State: ti.State,
		Running: ti.State == "running" || ti.State == "removing", Failed: ti.State == "failed", Removed: ti.State == "removed"}
	var apps []gateway.App
	if ti.State == "done" { // only a finished one's label reads its apps
		apps = s.liveApps(r.Context(), in)
	}
	v.Label, v.Tone = templateShown(ti.State, s.templateApps(ti, apps))
	if t, ok := s.shippedTemplate(ti.Template); ok {
		v.Title = templateItem{t: t}.Title()
	}
	if workspaceRuns(ti.MadeBy) {
		// The gateway runs it: the page shows its state as the last read
		// of the workspace saw it.
		v.Workspace, v.AI = true, ti.MadeBy == madeByAI
		if isInstallID(ti.AppID) && ti.State != "removed" {
			v.AppHref = "/installs/" + in.ID + "/apps/" + ti.AppID
		}
		if ti.State == "failed" {
			v.Reason = workspaceFailedWords[ti.MadeBy]
		}
		s.render(w, status, "template_run", page{Title: ti.Name, Account: st.account, CSRF: st.session.CSRF, Install: &row, Error: errMsg,
			Tmpl: &v, CanDeploy: s.canDeploy(r)})
		return
	}
	var p templates.Plan
	planOK := json.Unmarshal([]byte(ti.PlanJSON), &p) == nil
	v.AppStack = planOK && len(p.StackApps()) > 0
	admin := st.account != nil && st.account.Admin
	reasonOurs := ti.State == "failed"
	for _, sp := range steps {
		row := templateStepRow{Title: sp.Title, State: sp.State, Label: runStepLabel(sp.State), Tone: runStepTone(sp.State)}
		switch {
		case ownCodeStep(sp.Kind) || sp.State == "done" || customerFixable(sp.Detail):
			row.Detail = sp.Detail
			if sp.State == "failed" {
				reasonOurs = false
			}
		default:
			if sp.State == "failed" {
				row.Detail = "Press Try again to go on, or remove the install."
			}
			if admin {
				row.OpDetail = sp.Detail
			}
		}
		if id := parseStackRef(sp.Ref).app; sp.Kind == runApp && isInstallID(id) {
			row.Href = "/installs/" + in.ID + "/apps/" + id
		}
		v.Steps = append(v.Steps, row)
	}
	if ti.State == "done" && planOK {
		v.Done = p.Done
	}
	if t, ok := s.shippedTemplate(ti.Template); ok && t.TakesOwnRepo() && ti.State == "done" && isInstallID(ti.AppID) && s.canDeploy(r) {
		v.Upload = newUploadBox("/installs/"+in.ID+"/apps/"+ti.AppID+"/upload", st.session.CSRF, "Upload a new version")
	}
	if ti.State == "done" && isInstallID(ti.AppID) && len(s.builtComponents(ti.Template)) > 0 {
		// Through the setup's own address, which sends the browser on to
		// its app's Environment.
		v.EnvHref = "/installs/" + in.ID + "/templates/" + ti.ID + "/env"
	}
	switch {
	case !reasonOurs:
		v.Reason = ti.Reason
	case admin:
		v.OpReason = ti.Reason
	}
	s.render(w, status, "template_run", page{Title: ti.Name, Account: st.account, CSRF: st.session.CSRF, Install: &row, Error: errMsg,
		Tmpl: &v, Refresh: v.Running, CanDeploy: s.canDeploy(r)})
}

func (s *Server) templateRetry(w http.ResponseWriter, r *http.Request, in *Install) {
	if !s.canDeploy(r) {
		s.deployRefused(w)
		return
	}
	ti, ok := s.loadTemplateInstall(w, r, in)
	if !ok {
		return
	}
	if workspaceRuns(ti.MadeBy) {
		s.renderTemplateRun(w, r, in, ti, http.StatusConflict, workspaceInstallWords[ti.MadeBy])
		return
	}
	if ti.State != "failed" {
		s.renderTemplateRun(w, r, in, ti, http.StatusConflict, "Only an install that stopped on a failed step can be tried again.")
		return
	}
	steps, err := s.store.TemplateSteps(ti.ID)
	if err != nil {
		panic(err)
	}
	// A failed or stopped build or cluster request starts over; the other
	// steps carry on from what they recorded.
	refs := map[int]string{}
	state := "running"
	for _, sp := range steps {
		if sp.State == "failed" || sp.State == "running" {
			ref := sp.Ref
			if sp.Kind == runBuild || sp.Kind == runCluster || sp.Kind == runUncluster || sp.Kind == runBlock {
				ref = keepPurge(sp)
			}
			if sp.Kind == runApp || sp.Kind == runUnapp {
				// The app's request starts over; the app stays the same.
				sr := parseStackRef(sp.Ref)
				ref = stackRef{app: sr.app, purge: sr.purge}.String()
			}
			refs[sp.Idx] = ref
		}
		if sp.Kind == runUndeploy || sp.Kind == runUnapp || sp.Kind == runForget {
			state = "removing"
		}
	}
	// The run acts for whoever retried it from here on: only when the
	// retry is taken.
	if err := s.store.RetryTemplate(ti.ID, state, refs, member(r).AccountID, s.now()); err != nil {
		if errors.Is(err, errTemplateMoved) {
			s.renderTemplateRun(w, r, in, ti, http.StatusConflict, "The install changed while you asked; look at it again.")
			return
		}
		panic(err)
	}
	s.audit(member(r).AccountID, "template_install_retried", "stack "+in.InstallID+" install "+ti.ID)
	http.Redirect(w, r, "/installs/"+in.ID+"/templates/"+ti.ID, http.StatusSeeOther)
}

func keepPurge(sp templateStep) string {
	if sp.Kind == runUncluster && strings.HasPrefix(sp.Ref, "purge") {
		return "purge"
	}
	return ""
}

// removeBusyWords says why an install still running its steps can't be
// removed yet, and what to do: the step it is on, since when, or the
// change it waits for, which a person can cancel to stop it.
func (s *Server) removeBusyWords(id string) string {
	steps, err := s.store.TemplateSteps(id)
	if err != nil {
		return "The install is still running its steps. Wait until it is done or has stopped, then remove it."
	}
	for _, sp := range steps {
		if sp.State == "done" {
			continue
		}
		if n, _, ok := strings.Cut(strings.TrimPrefix(sp.Ref, "change:"), ":"); ok && strings.HasPrefix(sp.Ref, "change:") {
			return "The install waits for change #" + n + " before it goes live. To remove it instead, cancel that change on the Changes page: the install then stops, and you can remove it."
		}
		since := ""
		if !sp.StartedAt.IsZero() {
			since = " since " + model.ChangeTimeWords(sp.StartedAt)
		}
		return "The install is busy with “" + sp.Title + "”" + since + ". Wait until it is done or has stopped, then remove it."
	}
	return "The install is finishing its steps. Try again in a few seconds."
}

func (s *Server) templateRemove(w http.ResponseWriter, r *http.Request, in *Install) {
	if !s.canDeploy(r) {
		s.deployRefused(w)
		return
	}
	ti, ok := s.loadTemplateInstall(w, r, in)
	if !ok {
		return
	}
	if workspaceRuns(ti.MadeBy) {
		s.renderTemplateRun(w, r, in, ti, http.StatusConflict, workspaceInstallWords[ti.MadeBy])
		return
	}
	if !slices.Contains([]string{"done", "failed"}, ti.State) {
		s.renderTemplateRun(w, r, in, ti, http.StatusConflict, s.removeBusyWords(ti.ID))
		return
	}
	purge := r.PostForm.Get("purge") != ""
	if r.PostForm.Get("confirm") != ti.Name {
		s.renderTemplateRun(w, r, in, ti, http.StatusBadRequest, "Nothing was removed. To remove "+ti.Name+", type its name, "+ti.Name+", exactly.")
		return
	}
	steps := removeSteps(purge)
	var p templates.Plan
	if json.Unmarshal([]byte(ti.PlanJSON), &p) == nil && len(p.StackApps()) > 0 {
		// An app stack: each of its apps is removed as an app.
		cur, err := s.store.TemplateSteps(ti.ID)
		if err != nil {
			panic(err)
		}
		steps = stackRemoveSteps(&p, cur, purge)
	} else if s.neverReachedCluster(ti.ID) {
		// Stopped while installing building blocks: nothing of the install
		// is in the workspace yet, only its record. The blocks stay.
		steps = []templateStep{{Idx: 0, Kind: runForget, Title: "Forget the install's record and credentials", State: "waiting"}}
	}
	// The removal acts for the person removing it: only when it is taken.
	if err := s.store.ReplaceTemplateSteps(ti.ID, ti.State, "removing", steps, member(r).AccountID, s.now()); err != nil {
		if errors.Is(err, errTemplateMoved) {
			s.renderTemplateRun(w, r, in, ti, http.StatusConflict, "The install changed while you asked, so nothing was removed; look at it again.")
			return
		}
		panic(err)
	}
	s.audit(member(r).AccountID, "template_install_remove", fmt.Sprintf("stack %s install %s purge %t", in.InstallID, ti.ID, purge))
	http.Redirect(w, r, "/installs/"+in.ID+"/templates/"+ti.ID, http.StatusSeeOther)
}
