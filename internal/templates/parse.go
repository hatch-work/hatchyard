package templates

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/hatch-work/hatchyard/internal/recipes"
)

// Rule ids. They are stable: tests and callers match on them.
const (
	RuleYAML        = "yaml"
	RuleSchema      = "schema"
	RuleFormat      = "format-version"
	RuleName        = "name-format"
	RuleFolder      = "name-matches-folder"
	RuleRequired    = "required"
	RulePlatform    = "platform"
	RuleSource      = "source"
	RuleComponent   = "component"
	RuleDuplicate   = "duplicate"
	RuleSize        = "size"
	RuleExpose      = "expose"
	RuleHost        = "host-reserved"
	RuleWiring      = "wiring"
	RuleRef         = "ref"
	RuleSecret      = "secret-literal"
	RuleInput       = "input"
	RuleCredential  = "credential"
	RulePipeline    = "pipeline"
	RuleAI          = "ai"
	RuleListing     = "listing"
	RuleTODO        = "todo"
	RuleRecipe      = "recipe-unknown"
	RuleRecipeVer   = "recipe-version"
	RuleExport      = "dep-export"
	RuleRecipeField = "recipe-field"
)

// Limits of v1.
const (
	MaxComponents = 8
	MaxPrompts    = 5
	MaxPromptLen  = 200
	MaxReplicas   = 10
)

var (
	nameRe     = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,28}[a-z0-9])?$`)
	compRe     = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,14}[a-z0-9])?$`)
	identRe    = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)
	envNameRe  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	commitRe   = regexp.MustCompile(`^[0-9a-f]{40}$`)
	secretKey  = regexp.MustCompile(`(?i)(PASSWORD|PASSWD|_PASS$|^PASS$|SECRET|TOKEN|API_?KEY|PRIVATE_?KEY|ACCESS_?KEY|(^|_)KEY$|CREDENTIALS?)`)
	secretVals = []*regexp.Regexp{
		regexp.MustCompile(`^(sk|pk|rk)_(live|test)_[A-Za-z0-9]{10,}`),
		regexp.MustCompile(`^sk-[A-Za-z0-9_-]{16,}`),
		regexp.MustCompile(`^gh[pousr]_[A-Za-z0-9]{20,}`),
		regexp.MustCompile(`^AKIA[0-9A-Z]{16}$`),
		regexp.MustCompile(`^xox[baprs]-`),
		regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----`),
		regexp.MustCompile(`://[^/\s:@]*:[^@\s$]+@`), // a password in a URL
	}
)

// Parse decodes and validates one template. file is its path, such as
// "website/template.yaml"; the name-matches-folder rule is skipped when it
// has no directory. types is the credential registry. On any violation the
// error is Violations and the template is nil.
func Parse(file string, data []byte, types recipes.CredentialTypes) (*Template, error) {
	p := &parser{file: file, types: types}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		p.add(lineOf(err.Error()), RuleYAML, strings.TrimPrefix(err.Error(), "yaml: "))
		return nil, p.vs
	}
	if len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		p.add(1, RuleSchema, "the template must be a mapping of fields")
		return nil, p.vs
	}
	p.root = doc.Content[0]

	var t Template
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&t); err != nil && !errors.Is(err, io.EOF) {
		var te *yaml.TypeError
		if !errors.As(err, &te) {
			p.add(lineOf(err.Error()), RuleSchema, err.Error())
			return nil, p.sorted()
		}
		for _, e := range te.Errors {
			line := lineOf(e)
			p.add(line, RuleSchema, strings.TrimPrefix(e, fmt.Sprintf("line %d: ", line)))
		}
		return nil, p.sorted()
	}
	t.file, t.root = file, p.root
	t.WiringOrder = mappingKeys(p.root, "wiring")
	t.InputOrder = mappingKeys(p.root, "inputs")
	p.check(&t)
	if len(p.vs) > 0 {
		return nil, p.sorted()
	}
	return &t, nil
}

// Load reads and validates <dir>/template.yaml in fsys, and checks the
// starter folder it names exists.
func Load(fsys fs.FS, dir string, types recipes.CredentialTypes) (*Template, error) {
	file := path.Join(dir, FileName)
	data, err := fs.ReadFile(fsys, file)
	if err != nil {
		return nil, fmt.Errorf("could not read %s: %w", file, err)
	}
	t, err := Parse(file, data, types)
	if err != nil {
		return nil, err
	}
	if s := t.Source; s != nil && s.Starter != "" {
		if st, err := fs.Stat(fsys, path.Join(dir, s.Starter)); err != nil || !st.IsDir() {
			return nil, Violations{{file, t.line("source", "starter"), RuleSource, fmt.Sprintf("the starter folder %s is not next to the template", s.Starter)}}
		}
	}
	return t, nil
}

// LoadAll loads every <name>/template.yaml at the top of fsys and checks
// each against the recipe catalog.
func LoadAll(fsys fs.FS, catalog map[string]*recipes.Recipe, types recipes.CredentialTypes) (map[string]*Template, error) {
	entries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return nil, err
	}
	out := map[string]*Template{}
	var all Violations
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if _, err := fs.Stat(fsys, path.Join(e.Name(), FileName)); err != nil {
			continue
		}
		t, err := Load(fsys, e.Name(), types)
		var vs Violations
		switch {
		case errors.As(err, &vs):
			all = append(all, vs...)
		case err != nil:
			return nil, err
		default:
			all = append(all, CheckCatalog(t, catalog)...)
			out[t.Name] = t
		}
	}
	if len(all) > 0 {
		return nil, all
	}
	return out, nil
}

type parser struct {
	file  string
	types recipes.CredentialTypes
	root  *yaml.Node
	vs    Violations
}

func (p *parser) add(line int, rule, msg string) {
	p.vs = append(p.vs, Violation{File: p.file, Line: line, Rule: rule, Msg: msg})
}

func (p *parser) at(rule, msg string, loc ...string) {
	_, line, _ := find(p.root, loc...)
	p.add(line, rule, msg)
}

func (p *parser) sorted() Violations {
	sort.SliceStable(p.vs, func(i, j int) bool { return p.vs[i].Line < p.vs[j].Line })
	return p.vs
}

func (p *parser) check(t *Template) {
	p.todo(p.root, nil)
	if t.Format != Format {
		p.at(RuleFormat, fmt.Sprintf("template must be %d, the format this Hatchyard reads", Format), "template")
	}
	if !nameRe.MatchString(t.Name) {
		p.at(RuleName, "name must be 1 to 30 lower-case letters, digits and dashes, starting with a letter", "name")
	} else if dir := path.Dir(p.file); dir != "." && dir != "" && path.Base(dir) != t.Name {
		p.at(RuleFolder, fmt.Sprintf("name %s must match its folder %s", t.Name, path.Base(dir)), "name")
	}
	if strings.TrimSpace(t.Title) == "" {
		p.at(RuleRequired, "title is required: the name people see on the marketplace", "title")
	}
	if strings.TrimSpace(t.Summary) == "" {
		p.at(RuleRequired, "summary is required: one sentence that says what the project is", "summary")
	}
	p.checkListing(t)
	p.checkSource(t)
	p.checkInputs(t)
	p.checkComponents(t)
	p.checkPlatform(t)
	p.checkWiring(t)
	p.checkCredentials(t)
	p.checkPipeline(t)
	p.checkAI(t)
}

// todo refuses the TODO markers the importer leaves where it could not
// fill a value in.
func (p *parser) todo(n *yaml.Node, loc []string) {
	n = deref(n)
	switch n.Kind {
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			p.todo(n.Content[i+1], append(slices.Clone(loc), n.Content[i].Value))
		}
	case yaml.SequenceNode:
		for i, c := range n.Content {
			p.todo(c, append(slices.Clone(loc), strconv.Itoa(i)))
		}
	case yaml.ScalarNode:
		if strings.HasPrefix(n.Value, "TODO") {
			p.add(n.Line, RuleTODO, fmt.Sprintf("%s is still a TODO the importer left: %s", strings.Join(loc, "."), n.Value))
		}
	}
}

func (p *parser) checkListing(t *Template) {
	l := t.Listing
	if l == nil {
		return
	}
	if l.Icon != "" && (!relPath(l.Icon) || path.Ext(l.Icon) != ".svg") {
		p.at(RuleListing, "the icon must be an .svg file in the template's folder", "listing", "icon")
	}
	if len(l.Screenshots) > 4 {
		p.at(RuleListing, "at most 4 screenshots", "listing", "screenshots")
	}
	for i, s := range l.Screenshots {
		if ext := path.Ext(s); !relPath(s) || (ext != ".png" && ext != ".webp") {
			p.at(RuleListing, "a screenshot must be a .png or .webp file in the template's folder", "listing", "screenshots", strconv.Itoa(i))
		}
	}
	if strings.TrimSpace(l.Publisher.Name) == "" {
		p.at(RuleListing, "listing.publisher.name is required: who maintains this template", "listing")
	}
	for k, u := range map[string]string{"source_url": l.SourceURL, "docs_url": l.DocsURL} {
		if u != "" && !strings.HasPrefix(u, "https://") {
			p.at(RuleListing, k+" must be an https address", "listing", k)
		}
	}
	if u := l.Publisher.URL; u != "" && !strings.HasPrefix(u, "https://") {
		p.at(RuleListing, "the publisher's url must be an https address", "listing", "publisher", "url")
	}
}

func relPath(s string) bool {
	if s == "" || strings.HasPrefix(s, "/") || strings.Contains(s, "\\") {
		return false
	}
	c := path.Clean(s)
	return c != ".." && !strings.HasPrefix(c, "../")
}

func (p *parser) checkSource(t *Template) {
	s := t.Source
	if s == nil {
		return
	}
	switch {
	case s.Starter != "" && s.Git != "":
		p.at(RuleSource, "source has both starter and git; keep one", "source")
	case s.Starter == "" && s.Git == "":
		p.at(RuleSource, "source needs starter (a folder next to the template) or git (a public https repository) and ref", "source")
	case s.Starter != "":
		if !relPath(s.Starter) {
			p.at(RuleSource, "source.starter must be a folder inside the template's folder", "source", "starter")
		}
		if s.Ref != "" {
			p.at(RuleSource, "source.ref goes with git, not starter", "source", "ref")
		}
	default:
		if !strings.HasPrefix(s.Git, "https://") {
			p.at(RuleSource, "source.git must be a public https address", "source", "git")
		}
		if !commitRe.MatchString(s.Ref) {
			p.at(RuleSource, "source.ref must be a commit, 40 hex characters; a branch or tag can change under the template", "source", "ref")
		}
	}
	if s.RepoName != "" && !nameRe.MatchString(s.RepoName) {
		p.at(RuleSource, "repo_name must be lower-case letters, digits and dashes", "source", "repo_name")
	}
}

func (p *parser) checkInputs(t *Template) {
	for _, name := range t.InputOrder {
		in := t.Inputs[name]
		if !identRe.MatchString(name) {
			p.at(RuleInput, fmt.Sprintf("input %q must be lower-case letters, digits and underscores", name), "inputs", name)
		}
		if in.Secret && in.Default != nil {
			p.at(RuleInput, fmt.Sprintf("input %s is secret, so it cannot have a default: a default would be in the template for everyone", name), "inputs", name, "default")
		}
		if !in.Secret && (secretKey.MatchString(name)) {
			p.at(RuleInput, fmt.Sprintf("input %s sounds like a secret; mark it secret: true", name), "inputs", name)
		}
		if in.Default != nil && looksSecret(*in.Default) {
			p.at(RuleSecret, fmt.Sprintf("input %s has a default that looks like a real credential", name), "inputs", name, "default")
		}
		if in.Pattern != "" {
			if _, err := regexp.Compile(in.Pattern); err != nil {
				p.at(RuleInput, fmt.Sprintf("input %s: pattern does not compile: %v", name, err), "inputs", name, "pattern")
			}
		}
	}
}

func (p *parser) checkComponents(t *Template) {
	if len(t.Components) == 0 {
		p.at(RuleComponent, "a template needs at least one component", "components")
	}
	if len(t.Components) > MaxComponents {
		p.at(RuleComponent, fmt.Sprintf("a template may have at most %d components", MaxComponents), "components")
	}
	seen := map[string]bool{}
	hosts := map[string]bool{}
	for i, c := range t.Components {
		loc := []string{"components", strconv.Itoa(i)}
		at := func(rule, msg string, sub ...string) { p.at(rule, msg, append(slices.Clone(loc), sub...)...) }
		if !compRe.MatchString(c.Name) {
			at(RuleComponent, "a component's name must be 1 to 16 lower-case letters, digits and dashes", "name")
		} else if seen[c.Name] {
			at(RuleDuplicate, fmt.Sprintf("there are two components named %s", c.Name), "name")
		}
		seen[c.Name] = true
		switch {
		case c.Recipe != "" && c.Build != nil:
			at(RuleComponent, fmt.Sprintf("component %s has both recipe and build; keep one", c.Name))
		case c.Recipe == "" && c.Build == nil:
			at(RuleComponent, fmt.Sprintf("component %s needs recipe (from the catalog) or build (from the starter repo)", c.Name))
		}
		if c.Size != "" && !slices.Contains(recipes.SizeNames, c.Size) {
			at(RuleSize, "size must be small, medium or large", "size")
		}
		if c.Setup != "" && c.Setup != "recipe" && c.Setup != "none" {
			at(RuleComponent, "setup must be recipe (run the recipe's bootstrap) or none", "setup")
		}
		if c.Build != nil {
			b := c.Build
			if b.From != "source" {
				at(RuleComponent, "build.from must be source: the starter repository is the only thing a template builds", "build", "from")
			}
			if t.Source == nil {
				at(RuleSource, fmt.Sprintf("component %s is built, so the template needs a source", c.Name), "build")
			}
			for k, v := range map[string]string{"dockerfile": b.Dockerfile, "context": b.Context} {
				if v != "" && !relPath(v) {
					at(RuleComponent, "build."+k+" must be a path inside the repository", "build", k)
				}
			}
			if len(c.Config) > 0 {
				at(RuleComponent, "config is for recipe components; set a built component's environment in wiring", "config")
			}
			if c.Setup != "" {
				at(RuleComponent, "setup is for recipe components; a built component sets itself up from its own code", "setup")
			}
			if r := c.Run; r != nil {
				if r.User != nil && *r.User <= 0 {
					at(RuleComponent, "run.user must be a uid above 0: built components never run as root", "run", "user")
				}
				for j, d := range r.Tmp {
					if !strings.HasPrefix(d, "/") || path.Clean(d) != d || d == "/" {
						at(RuleComponent, "run.tmp holds absolute folders, such as /tmp", "run", "tmp", strconv.Itoa(j))
					}
				}
			}
			if c.Replicas < 0 || c.Replicas > MaxReplicas {
				at(RuleComponent, fmt.Sprintf("replicas must be 1 to %d", MaxReplicas), "replicas")
			}
			if c.Expose == nil && c.Health != nil {
				at(RuleComponent, fmt.Sprintf("%s has no expose, so it is a background worker; health checks the exposed port, so leave health out", c.Name), "health")
			}
		} else {
			if c.Recipe != "" && !nameRe.MatchString(c.Recipe) {
				at(RuleComponent, "recipe must be a recipe's name, such as postgres", "recipe")
			}
			if c.Replicas != 0 {
				at(RuleComponent, "replicas is fixed by the recipe", "replicas")
			}
			if c.Health != nil {
				at(RuleComponent, "health is fixed by the recipe", "health")
			}
			if c.Run != nil {
				at(RuleComponent, "run is fixed by the recipe", "run")
			}
			if c.Expose != nil {
				at(RuleExpose, "a recipe's public ports and hosts come from the recipe; expose is for built components", "expose")
			}
		}
		if c.Version != "" && c.Recipe == "" {
			at(RuleComponent, "version goes with recipe", "version")
		}
		if e := c.Expose; e != nil && c.Build != nil {
			if e.Port < 1 || e.Port > 65535 {
				at(RuleExpose, "expose.port must be 1 to 65535", "expose", "port")
			} else if e.Port < 1024 {
				at(RuleExpose, "expose.port must be 1024 or more: programs run without root and cannot listen below 1024", "expose", "port")
			}
			h := e.Host
			if h != "" {
				switch {
				case !nameRe.MatchString(h):
					at(RuleExpose, "expose.host must be a host label: lower-case letters, digits and dashes", "expose", "host")
				case h != "www" && recipes.IsReservedHost(h):
					at(RuleHost, fmt.Sprintf("%s is a host Hatchyard keeps for itself; www and the install's name are the hosts a template may take", h), "expose", "host")
				}
			}
			if hosts[h] {
				what := h
				if h == "" {
					what = "of the install's name (set expose.host on one of them)"
				}
				at(RuleExpose, fmt.Sprintf("two components ask for the host %s", what), "expose", "host")
			}
			hosts[h] = true
		}
		if h := c.Health; h != nil && !strings.HasPrefix(h.Path, "/") {
			at(RuleComponent, "health.path must start with /", "health", "path")
		}
	}
}

// Implied lists the platform bundles the components need: every built
// component needs Gitea, Jenkins and ArgoCD, and blue/green needs Argo
// Rollouts.
func (t *Template) Implied() []string {
	need := map[string]bool{}
	for _, c := range t.Components {
		if c.Built() {
			need["gitea"], need["jenkins"], need["argocd"] = true, true, true
			if t.Pipeline.StrategyOrDefault() == "bluegreen" {
				need["rollouts"] = true
			}
		}
	}
	var out []string
	for _, b := range Platform {
		if need[b] {
			out = append(out, b)
		}
	}
	return out
}

func (p *parser) checkPlatform(t *Template) {
	seen := map[string]bool{}
	for i, b := range t.NeedsPlatform {
		if !slices.Contains(Platform, b) {
			p.at(RulePlatform, fmt.Sprintf("%s is not a platform piece; use %s", b, strings.Join(Platform, ", ")), "needs_platform", strconv.Itoa(i))
		}
		if seen[b] {
			p.at(RuleDuplicate, fmt.Sprintf("%s is listed twice", b), "needs_platform", strconv.Itoa(i))
		}
		seen[b] = true
	}
	for _, b := range t.Implied() {
		if !seen[b] {
			p.at(RulePlatform, fmt.Sprintf("needs_platform must list %s: %s", b, impliedWhy[b]), "needs_platform")
		}
	}
}

var impliedWhy = map[string]string{
	"gitea":    "a built component's code lives in the team's Gitea",
	"jenkins":  "Jenkins builds and scans a built component",
	"argocd":   "ArgoCD deploys a built component",
	"rollouts": "blue/green deploys run on Argo Rollouts",
}

func (p *parser) checkWiring(t *Template) {
	for _, key := range t.WiringOrder {
		val := t.Wiring[key]
		loc := []string{"wiring", key}
		parts := strings.SplitN(key, ".", 3)
		if len(parts) != 3 || (parts[1] != "env" && parts[1] != "config") {
			p.at(RuleWiring, fmt.Sprintf("%s must be <component>.env.<VARIABLE> or <component>.config.<setting>", key), loc...)
			continue
		}
		c, ok := t.component(parts[0])
		if !ok {
			p.at(RuleWiring, fmt.Sprintf("%s sets component %s, which is not in components", key, parts[0]), loc...)
			continue
		}
		switch {
		case parts[1] == "env" && !c.Built():
			p.at(RuleWiring, fmt.Sprintf("%s: %s is a recipe; its environment is the recipe's. Set its settings with %s.config.<setting>", key, c.Name, c.Name), loc...)
		case parts[1] == "env" && !envNameRe.MatchString(parts[2]):
			p.at(RuleWiring, fmt.Sprintf("%s is not an environment variable name", parts[2]), loc...)
		case parts[1] == "config" && c.Built():
			p.at(RuleWiring, fmt.Sprintf("%s: %s is built; set its environment with %s.env.<VARIABLE>", key, c.Name, c.Name), loc...)
		}
		refs, err := ParseRefs(val)
		if err != nil {
			p.at(RuleRef, fmt.Sprintf("%s: %v", key, err), loc...)
			continue
		}
		for _, r := range refs {
			switch r.Kind {
			case "dep":
				d, ok := t.component(r.Path[0])
				switch {
				case !ok:
					p.at(RuleRef, fmt.Sprintf("%s reads %s, but there is no component %s", key, r, r.Path[0]), loc...)
				case d.Built():
					p.at(RuleRef, fmt.Sprintf("%s reads %s, but %s is built and exports nothing; use ${host.%s}", key, r, d.Name, d.Name), loc...)
				case d.Name == c.Name:
					p.at(RuleRef, fmt.Sprintf("%s reads its own component", key), loc...)
				case parts[1] == "config":
					p.at(RuleRef, fmt.Sprintf("%s: a recipe's settings cannot read another component; recipes reach each other through their own requires", key), loc...)
				}
			case "input":
				if _, ok := t.Inputs[r.Path[0]]; !ok {
					p.at(RuleRef, fmt.Sprintf("%s reads %s, which is not in inputs", key, r), loc...)
				} else if t.Inputs[r.Path[0]].Secret && parts[1] == "config" {
					p.at(RuleRef, fmt.Sprintf("%s: a secret input goes to a built component's environment, never into a recipe's settings", key), loc...)
				}
			case "host", "url":
				if d, ok := t.component(r.Path[0]); !ok || d.Expose == nil {
					p.at(RuleRef, fmt.Sprintf("%s reads %s, but %s has no public host", key, r, r.Path[0]), loc...)
				}
			}
		}
		if len(refs) == 0 && parts[1] == "env" && secretKey.MatchString(parts[2]) && strings.TrimSpace(val) != "" {
			p.at(RuleSecret, fmt.Sprintf("%s holds a fixed value, but its name says it is a secret; use ${input.<name>} with secret: true, a credential, or ${dep...}", key), loc...)
		} else if looksSecret(val) {
			p.at(RuleSecret, fmt.Sprintf("%s looks like a real credential. Never put one in a template", key), loc...)
		}
	}
}

func looksSecret(v string) bool {
	for _, re := range secretVals {
		if re.MatchString(v) {
			return true
		}
	}
	return false
}

func (p *parser) checkCredentials(t *Template) {
	for i, cr := range t.Credentials {
		loc := []string{"credentials", strconv.Itoa(i)}
		fields, ok := p.types.Fields(cr.Type)
		if !ok {
			p.at(RuleCredential, fmt.Sprintf("%s is not a credential type this Hatchyard knows", cr.Type), append(loc, "type")...)
		}
		c, cok := t.component(cr.For)
		if !cok {
			p.at(RuleCredential, fmt.Sprintf("credentials[%d] is for %q, which is not a component", i, cr.For), append(loc, "for")...)
			continue
		}
		if !c.Built() {
			if len(cr.Env) > 0 {
				p.at(RuleCredential, fmt.Sprintf("%s is a recipe; where the credential goes is the recipe's needs, so leave env out", c.Name), append(loc, "env")...)
			}
			continue
		}
		if len(cr.Env) == 0 {
			p.at(RuleCredential, fmt.Sprintf("%s is built, so say which variables get which fields: env: { VAR: field }", c.Name), loc...)
		}
		for _, v := range sortedKeys(cr.Env) {
			if !envNameRe.MatchString(v) {
				p.at(RuleCredential, fmt.Sprintf("%s is not an environment variable name", v), append(loc, "env", v)...)
			}
			if ok && !slices.Contains(fields, cr.Env[v]) {
				p.at(RuleCredential, fmt.Sprintf("%s has no field %s; it has %s", cr.Type, cr.Env[v], strings.Join(fields, ", ")), append(loc, "env", v)...)
			}
			if _, dup := t.Wiring[c.Name+".env."+v]; dup {
				p.at(RuleCredential, fmt.Sprintf("%s is set by both wiring and this credential", v), append(loc, "env", v)...)
			}
		}
	}
}

func (p *parser) checkPipeline(t *Template) {
	steps := t.Pipeline.Steps()
	for i, s := range steps {
		if s != "build" && s != "scan" && s != "deploy" {
			p.at(RulePipeline, fmt.Sprintf("%s is not a pipeline step; use build, scan and deploy", s), "pipeline", "on_push", strconv.Itoa(i))
		}
	}
	if slices.Contains(steps, "deploy") && !slices.Contains(steps, "scan") {
		p.at(RulePipeline, "deploy needs scan: nothing is deployed that was not scanned", "pipeline", "on_push")
	}
	if slices.Contains(steps, "scan") && !slices.Contains(steps, "build") {
		p.at(RulePipeline, "scan needs build: the scan is of the image just built", "pipeline", "on_push")
	}
	if s := t.Pipeline.Strategy; s != "" && s != "bluegreen" && s != "recreate" {
		p.at(RulePipeline, "strategy must be bluegreen or recreate", "pipeline", "strategy")
	}
}

func (p *parser) checkAI(t *Template) {
	for i, g := range t.AI.Tools {
		if !slices.Contains(ToolGroups, g) {
			p.at(RuleAI, fmt.Sprintf("%s is not a tool group; use %s", g, strings.Join(ToolGroups, ", ")), "ai", "tools", strconv.Itoa(i))
		} else if g != "apps" && !slices.Contains(t.NeedsPlatform, g) {
			p.at(RuleAI, fmt.Sprintf("the AI gets %s tools, so needs_platform must list %s", g, g), "ai", "tools", strconv.Itoa(i))
		}
	}
	if len(t.AI.Prompts) > MaxPrompts {
		p.at(RuleAI, fmt.Sprintf("at most %d first prompts", MaxPrompts), "ai", "first_prompt_suggestions")
	}
	for i, s := range t.AI.Prompts {
		if len(s) > MaxPromptLen || strings.TrimSpace(s) == "" {
			p.at(RuleAI, fmt.Sprintf("a first prompt is 1 to %d characters", MaxPromptLen), "ai", "first_prompt_suggestions", strconv.Itoa(i))
		}
	}
}

// CheckCatalog checks what a template cannot check alone: each recipe
// component's recipe exists in the catalog and matches its version, the
// exports wiring reads exist, the settings it sets exist, and credentials
// for a recipe component match one of the recipe's needs.
func CheckCatalog(t *Template, catalog map[string]*recipes.Recipe) Violations {
	var vs Violations
	add := func(rule, msg string, loc ...string) {
		vs = append(vs, Violation{t.file, t.line(loc...), rule, msg})
	}
	for i, c := range t.Components {
		if c.Built() {
			continue
		}
		loc := []string{"components", strconv.Itoa(i)}
		r, ok := catalog[c.Recipe]
		if !ok {
			add(RuleRecipe, fmt.Sprintf("component %s uses recipe %s, which is not in the catalog", c.Name, c.Recipe), append(loc, "recipe")...)
			continue
		}
		if c.Version != "" && !recipes.Satisfies(r.Version, c.Version) {
			add(RuleRecipeVer, fmt.Sprintf("component %s wants %s %s, but the catalog has %s", c.Name, c.Recipe, c.Version, r.Version), append(loc, "version")...)
		}
		for _, k := range sortedKeys(c.Config) {
			if err := checkSetting(r, k); err != nil {
				add(RuleRecipeField, fmt.Sprintf("component %s: %v", c.Name, err), append(loc, "config", k)...)
			}
		}
	}
	for _, key := range t.WiringOrder {
		parts := strings.SplitN(key, ".", 3)
		if len(parts) == 3 && parts[1] == "config" {
			if c, ok := t.component(parts[0]); ok && !c.Built() {
				if r, ok := catalog[c.Recipe]; ok {
					if err := checkSetting(r, parts[2]); err != nil {
						add(RuleRecipeField, fmt.Sprintf("%s: %v", key, err), "wiring", key)
					}
				}
			}
		}
		refs, _ := ParseRefs(t.Wiring[key])
		for _, ref := range refs {
			if ref.Kind != "dep" {
				continue
			}
			c, ok := t.component(ref.Path[0])
			if !ok || c.Built() {
				continue
			}
			if r, ok := catalog[c.Recipe]; ok {
				if _, ok := r.Exports[ref.Path[1]]; !ok {
					add(RuleExport, fmt.Sprintf("%s reads %s, but %s exports only %s", key, ref, c.Recipe, strings.Join(sortedKeys(r.Exports), ", ")), "wiring", key)
				}
			}
		}
	}
	for i, cr := range t.Credentials {
		c, ok := t.component(cr.For)
		if !ok || c.Built() {
			continue
		}
		r, ok := catalog[c.Recipe]
		if !ok {
			continue
		}
		found := false
		for _, n := range r.Needs {
			found = found || n.Type == cr.Type
		}
		if !found {
			add(RuleCredential, fmt.Sprintf("%s does not ask for a %s credential", c.Recipe, cr.Type), "credentials", strconv.Itoa(i), "type")
		}
	}
	return vs
}

func checkSetting(r *recipes.Recipe, name string) error {
	item, ok := r.Config[name]
	if !ok {
		return fmt.Errorf("recipe %s has no setting %s; it has %s", r.Name, name, strings.Join(r.ConfigOrder, ", "))
	}
	if item.Secret {
		return fmt.Errorf("%s is a secret setting of %s; the person installing sets it, never the template", name, r.Name)
	}
	return nil
}

// lineOf pulls the first "line N" out of a message, or returns 1.
func lineOf(msg string) int {
	if m := lineRe.FindStringSubmatch(msg); m != nil {
		if n, err := strconv.Atoi(m[1]); err == nil {
			return n
		}
	}
	return 1
}

var lineRe = regexp.MustCompile(`line (\d+)`)

func deref(n *yaml.Node) *yaml.Node {
	for n != nil && n.Kind == yaml.AliasNode {
		n = n.Alias
	}
	return n
}

// find walks loc from n and returns the deepest node reached, its line and
// whether the whole path exists.
func find(n *yaml.Node, loc ...string) (*yaml.Node, int, bool) {
	cur := deref(n)
	if cur == nil {
		return nil, 1, false
	}
	line := cur.Line
	for _, tok := range loc {
		switch cur.Kind {
		case yaml.MappingNode:
			found := false
			for i := 0; i+1 < len(cur.Content); i += 2 {
				if cur.Content[i].Value == tok {
					line = cur.Content[i].Line
					cur = deref(cur.Content[i+1])
					found = true
					break
				}
			}
			if !found {
				return cur, line, false
			}
		case yaml.SequenceNode:
			idx, err := strconv.Atoi(tok)
			if err != nil || idx < 0 || idx >= len(cur.Content) {
				return cur, line, false
			}
			cur = deref(cur.Content[idx])
			line = cur.Line
		default:
			return cur, line, false
		}
	}
	return cur, line, true
}

func mappingKeys(root *yaml.Node, loc ...string) []string {
	n, _, ok := find(root, loc...)
	if !ok || n.Kind != yaml.MappingNode {
		return nil
	}
	var out []string
	for i := 0; i+1 < len(n.Content); i += 2 {
		out = append(out, n.Content[i].Value)
	}
	return out
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
