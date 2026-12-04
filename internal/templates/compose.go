package templates

import (
	"context"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/hatch-work/hatchyard/internal/recipes"
)

// ImportInput is a docker-compose file to draft a template from.
type ImportInput struct {
	// Name is the template's name; empty means "imported".
	Name string
	// File is the compose file's name, for the notes.
	File    string
	Compose []byte
	// Catalog is the recipe catalog: a service whose image is a catalog
	// recipe (postgres, say) becomes that recipe instead of a new one.
	Catalog map[string]*recipes.Recipe
	// Resolve pins an image by digest ("postgres:16" ->
	// "docker.io/library/postgres:16@sha256:..."). Nil, or an error,
	// leaves a TODO marker the validator refuses.
	Resolve func(ctx context.Context, image string) (string, error)
}

// Imported is the draft: template.yaml, a recipe.yaml per service that
// runs an image not in the catalog, and what could not be converted, in
// plain words.
type Imported struct {
	Template []byte
	Recipes  map[string][]byte
	Notes    []string
}

// draft types: the template and recipe as written, with empty fields left
// out.
type draftTemplate struct {
	Format        int                   `yaml:"template"`
	Name          string                `yaml:"name"`
	Title         string                `yaml:"title"`
	Summary       string                `yaml:"summary"`
	NeedsPlatform []string              `yaml:"needs_platform,omitempty,flow"`
	Source        *draftSource          `yaml:"source,omitempty"`
	Inputs        map[string]draftInput `yaml:"inputs,omitempty"`
	Components    []draftComponent      `yaml:"components"`
	Wiring        map[string]string     `yaml:"wiring,omitempty"`
	Credentials   []draftCredential     `yaml:"credentials,omitempty"`
	AI            map[string]any        `yaml:"ai,omitempty"`
}

type draftSource struct {
	Starter string `yaml:"starter"`
}

type draftInput struct {
	Default  *string `yaml:"default,omitempty"`
	Secret   bool    `yaml:"secret,omitempty"`
	Describe string  `yaml:"describe,omitempty"`
}

type draftComponent struct {
	Name   string            `yaml:"name"`
	Recipe string            `yaml:"recipe,omitempty"`
	Build  *ComponentBuild   `yaml:"build,omitempty,flow"`
	Config map[string]string `yaml:"config,omitempty"`
	Expose *draftExpose      `yaml:"expose,omitempty,flow"`
	Health *Health           `yaml:"health,omitempty,flow"`
	Run    *draftRun         `yaml:"run,omitempty,flow"`
}

type draftExpose struct {
	Host string `yaml:"host,omitempty"`
	Port int    `yaml:"port"`
}

type draftRun struct {
	User any `yaml:"user,omitempty"`
}

type draftCredential struct {
	Type string            `yaml:"type"`
	For  string            `yaml:"for"`
	Env  map[string]string `yaml:"env,omitempty,flow"`
}

type draftRecipe struct {
	Format   int                          `yaml:"recipe"`
	Name     string                       `yaml:"name"`
	Version  string                       `yaml:"version"`
	Revision int                          `yaml:"revision"`
	Title    string                       `yaml:"title"`
	Summary  string                       `yaml:"summary"`
	Homepage string                       `yaml:"homepage"`
	License  string                       `yaml:"license"`
	Source   map[string]string            `yaml:"source"`
	Run      draftRecipeRun               `yaml:"run"`
	Config   map[string]draftRecipeInput  `yaml:"config,omitempty"`
	Sizes    map[string]map[string]string `yaml:"sizes"`
	Exports  map[string]string            `yaml:"exports,omitempty"`
	Health   map[string]any               `yaml:"health,omitempty"`
	Upgrade  map[string]string            `yaml:"upgrade"`
	Tools    string                       `yaml:"tools"`
}

type draftRecipeRun struct {
	User    any                 `yaml:"user"`
	Command []string            `yaml:"command,omitempty,flow"`
	Args    []string            `yaml:"args,omitempty,flow"`
	Env     map[string]string   `yaml:"env,omitempty"`
	Ports   []map[string]any    `yaml:"ports,omitempty"`
	Volumes []map[string]string `yaml:"volumes,omitempty"`
}

type draftRecipeInput struct {
	Type     string `yaml:"type"`
	Secret   bool   `yaml:"secret,omitempty"`
	Env      string `yaml:"env,omitempty"`
	Describe string `yaml:"describe,omitempty"`
}

// service is one compose service, read loosely: compose has several
// spellings for most fields.
type service struct {
	key     string // the compose name
	name    string // the component name
	raw     map[string]any
	image   string
	build   *ComponentBuild
	ports   []composePort
	volumes []composeVolume
	env     []kv
	deps    []string
	user    string
	health  []string // exec form
	start   string
	recipe  *recipes.Recipe // a catalog recipe this service is
}

type composePort struct {
	container int
	published bool
}

type composeVolume struct {
	source, target string
	named          bool
}

type kv struct{ k, v string }

var (
	interpRe   = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(:?-([^}]*))?\}|\$([A-Za-z_][A-Za-z0-9_]*)`)
	httpURLRe  = regexp.MustCompile(`https?://(?:localhost|127\.0\.0\.1|0\.0\.0\.0)(?::\d+)?(/[^\s'"]*)?`)
	compClean  = regexp.MustCompile(`[^a-z0-9-]+`)
	dbURLRe    = regexp.MustCompile(`^postgres(ql)?://`)
	inputClean = regexp.MustCompile(`[^a-z0-9_]+`)
)

// known service keys that need no conversion: Hatchyard does the same
// thing its own way.
var ignoredKeys = map[string]string{
	"restart":        "Hatchyard restarts containers itself",
	"container_name": "Hatchyard names the objects itself",
	"networks":       "each install has one private network; services reach each other by name inside it",
	"hostname":       "Hatchyard names the objects itself",
	"labels":         "labels are Hatchyard's",
	"logging":        "logs go to the stack's log view",
	"stdin_open":     "", "tty": "", "init": "",
}

var refusedKeys = map[string]string{
	"privileged":   "it ran privileged; Hatchyard never does",
	"cap_add":      "it added Linux capabilities; Hatchyard drops them all",
	"network_mode": "it used another network mode; Hatchyard gives each install its own network",
	"pid":          "it shared the host's processes",
	"ipc":          "it shared the host's IPC",
	"devices":      "it used host devices",
	"security_opt": "Hatchyard sets the security options",
	"sysctls":      "Hatchyard sets kernel settings",
	"extra_hosts":  "Hatchyard does not edit /etc/hosts",
	"env_file":     "env files are not read: the values in them would be copied, secrets too. Add the settings it held to wiring and the secrets as secret inputs",
	"secrets":      "compose secrets are files on the host; ask for them as secret inputs or credentials",
	"configs":      "compose configs are files on the host",
	"deploy":       "resource limits come from the size (small, medium, large)",
	"profiles":     "",
	"extends":      "extends is not followed; merge the service first",
	"expose":       "",
}

// Import drafts a template from a docker-compose file. It never copies a
// value that looks like a secret: such values become secret inputs or
// credentials, asked for at install.
func Import(ctx context.Context, in ImportInput) (*Imported, error) {
	var doc struct {
		Services yaml.Node `yaml:"services"`
	}
	if err := yaml.Unmarshal(in.Compose, &doc); err != nil {
		return nil, fmt.Errorf("%s is not YAML: %w", in.File, err)
	}
	if doc.Services.Kind != yaml.MappingNode || len(doc.Services.Content) == 0 {
		return nil, fmt.Errorf("%s has no services", in.File)
	}
	name := in.Name
	if name == "" {
		name = "imported"
	}
	out := &Imported{Recipes: map[string][]byte{}}
	note := func(f string, a ...any) { out.Notes = append(out.Notes, fmt.Sprintf(f, a...)) }

	// Read every service first: wiring needs to know all of them.
	var svcs []*service
	byKey := map[string]*service{}
	for i := 0; i+1 < len(doc.Services.Content); i += 2 {
		key := doc.Services.Content[i].Value
		var raw map[string]any
		if err := doc.Services.Content[i+1].Decode(&raw); err != nil {
			return nil, fmt.Errorf("service %s: %w", key, err)
		}
		s := readService(key, raw, note)
		if s.image == "" && s.build == nil {
			note("%s has neither image nor build, so it was left out.", key)
			continue
		}
		if s.build == nil {
			if r := catalogRecipe(s.image, in.Catalog); r != nil {
				s.recipe = r
			}
		}
		svcs = append(svcs, s)
		byKey[key] = s
	}
	// A service that publishes no port is still reached on the port the
	// others name: redis:6379.
	for _, s := range svcs {
		if s.build != nil || len(s.ports) > 0 {
			continue
		}
		re := regexp.MustCompile(`(^|[/@=,\s])` + regexp.QuoteMeta(s.key) + `:(\d+)`)
		for _, o := range svcs {
			for _, e := range o.env {
				if m := re.FindStringSubmatch(e.v); m != nil {
					if n, err := strconv.Atoi(m[2]); err == nil && len(s.ports) == 0 {
						s.ports = []composePort{{container: n}}
					}
				}
			}
		}
	}
	names := map[string]bool{}
	for _, s := range svcs {
		for names[s.name] {
			s.name = s.name[:min(len(s.name), 14)] + "-2"
		}
		names[s.name] = true
	}

	t := draftTemplate{Format: Format, Name: name, Title: titleOf(name),
		Summary: fmt.Sprintf("Imported from %s.", path.Base(in.File)),
		Inputs:  map[string]draftInput{}, Wiring: map[string]string{}}
	anyBuilt := false
	hostTaken := false
	for _, s := range svcs {
		c := draftComponent{Name: s.name}
		switch {
		case s.build != nil:
			anyBuilt = true
			c.Build = s.build
			if p := firstPort(s.ports); p != 0 {
				c.Expose = &draftExpose{Port: p}
				if hostTaken {
					c.Expose.Host = s.name
					if recipes.IsReservedHost(s.name) {
						c.Expose.Host = "TODO-pick-a-host"
						note("%s would be served at %s.<domain>, but Hatchyard keeps that name; pick another host.", s.key, s.name)
					}
				}
				hostTaken = true
				if p < 1024 {
					note("%s listens on port %d. Programs here run without root and cannot listen below 1024; change it to 8080 or another port above 1024.", s.key, p)
				}
				if len(s.ports) > 1 {
					note("%s publishes %d ports; only %d is public. A built component has one public port.", s.key, len(s.ports), p)
				}
				if path := httpHealthPath(s.health); path != "" {
					c.Health = &Health{Path: path}
				} else if len(s.health) > 0 {
					note("%s's healthcheck runs a command; a built component is checked with an HTTP GET of / instead. Set health.path if it has a better page.", s.key)
				}
			} else {
				note("%s publishes no port, so it runs as a background worker with no address.", s.key)
			}
			if u, err := strconv.ParseInt(s.user, 10, 64); err == nil && u > 0 {
				c.Run = &draftRun{User: u}
			} else if s.user != "" {
				note("%s runs as user %q; a built component runs as a numeric uid above 0, so set run.user or a numeric USER in its Dockerfile.", s.key, s.user)
			}
			for _, v := range s.volumes {
				note("%s keeps data in %s. Built components are replaced on every deploy and keep nothing; keep that data in a database component instead.", s.key, v.target)
			}
			convertBuiltEnv(s, byKey, &t, note)
		case s.recipe != nil:
			c.Recipe = s.recipe.Name
			c.Config = recipeConfig(s, note)
			note("%s runs %s, which is the catalog recipe %s: it uses the recipe (its own generated password, its volume, its health check) instead of the compose settings.", s.key, s.image, s.recipe.Name)
		default:
			r, err := draftRecipeFor(ctx, s, in.Resolve, note)
			if err != nil {
				return nil, err
			}
			out.Recipes[s.name] = r
			c.Recipe = s.name
		}
		t.Components = append(t.Components, c)
		for _, d := range s.deps {
			if _, ok := byKey[d]; !ok {
				note("%s depends on %s, which is not a service in the file.", s.key, d)
			}
		}
	}
	if anyBuilt {
		t.NeedsPlatform = slices.Clone(Platform)
		t.Source = &draftSource{Starter: "."}
		t.AI = map[string]any{"tools": ToolGroups}
		note("The folder holding %s is the starter: it is pushed to the team's Gitea at install, and Hatchyard adds deploy/ to it.", path.Base(in.File))
	} else {
		t.AI = map[string]any{"tools": []string{"apps"}}
	}

	var b strings.Builder
	fmt.Fprintf(&b, "# Drafted by: hatchyard template import %s\n", path.Base(in.File))
	b.WriteString("# Check it, fill every TODO, then run: hatchyard template check <folder>\n")
	b.WriteString("# The check refuses the file while a TODO is left.\n")
	body, err := yaml.Marshal(t)
	if err != nil {
		return nil, err
	}
	b.Write(body)
	out.Template = []byte(b.String())
	return out, nil
}

func titleOf(name string) string {
	s := strings.ReplaceAll(name, "-", " ")
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

func componentName(key string) string {
	s := compClean.ReplaceAllString(strings.ToLower(strings.ReplaceAll(key, "_", "-")), "-")
	s = strings.Trim(s, "-")
	if s == "" || s[0] < 'a' || s[0] > 'z' {
		s = "s-" + s
	}
	if len(s) > 16 {
		s = strings.TrimRight(s[:16], "-")
	}
	return s
}

func readService(key string, raw map[string]any, note func(string, ...any)) *service {
	s := &service{key: key, name: componentName(key), raw: raw}
	for _, k := range sortedKeys(raw) {
		v := raw[k]
		switch k {
		case "image":
			s.image, _ = v.(string)
		case "build":
			s.build = &ComponentBuild{From: "source", Context: ".", Dockerfile: "Dockerfile"}
			switch b := v.(type) {
			case string:
				s.build.Context = cleanRel(b)
			case map[string]any:
				if c, ok := b["context"].(string); ok {
					s.build.Context = cleanRel(c)
				}
				if d, ok := b["dockerfile"].(string); ok {
					s.build.Dockerfile = cleanRel(d)
				}
				if _, ok := b["args"]; ok {
					note("%s passes build args; they are not converted. Put defaults in its Dockerfile (never secrets).", key)
				}
				if _, ok := b["target"]; ok {
					note("%s builds a target stage; Jenkins builds the Dockerfile's last stage, so make that the one to run.", key)
				}
			}
			if !strings.HasPrefix(s.build.Dockerfile, s.build.Context) && s.build.Context != "." {
				s.build.Dockerfile = path.Join(s.build.Context, s.build.Dockerfile)
			}
		case "ports":
			s.ports = readPorts(key, v, note)
		case "volumes":
			s.volumes = readVolumes(key, v, note)
		case "environment":
			s.env = readEnv(v)
		case "depends_on":
			switch d := v.(type) {
			case []any:
				for _, x := range d {
					if n, ok := x.(string); ok {
						s.deps = append(s.deps, n)
					}
				}
			case map[string]any:
				s.deps = sortedKeys(d)
			}
		case "user":
			s.user = strings.SplitN(fmt.Sprint(v), ":", 2)[0]
		case "healthcheck":
			if h, ok := v.(map[string]any); ok {
				switch tst := h["test"].(type) {
				case string:
					s.health = []string{"sh", "-c", tst}
				case []any:
					var parts []string
					for _, x := range tst {
						parts = append(parts, fmt.Sprint(x))
					}
					if len(parts) > 0 && parts[0] == "CMD-SHELL" {
						parts = []string{"sh", "-c", strings.Join(parts[1:], " ")}
					} else if len(parts) > 0 && parts[0] == "CMD" {
						parts = parts[1:]
					} else if len(parts) > 0 && parts[0] == "NONE" {
						parts = nil
					}
					s.health = parts
				}
				if sp, ok := h["start_period"].(string); ok {
					s.start = sp
				}
			}
		case "command", "entrypoint":
			// handled with the recipe
		default:
			if why, ok := refusedKeys[k]; ok {
				if why != "" {
					note("%s: %s is not converted: %s.", key, k, why)
				}
			} else if why, ok := ignoredKeys[k]; ok {
				_ = why // nothing to say: Hatchyard does it itself
			} else {
				note("%s: %s is not converted.", key, k)
			}
		}
	}
	return s
}

func cleanRel(p string) string {
	c := path.Clean(strings.ReplaceAll(p, "\\", "/"))
	return strings.TrimPrefix(c, "./")
}

func readPorts(key string, v any, note func(string, ...any)) []composePort {
	list, _ := v.([]any)
	var out []composePort
	for _, p := range list {
		switch x := p.(type) {
		case int:
			out = append(out, composePort{container: x})
		case string:
			x = strings.TrimSuffix(strings.TrimSuffix(x, "/tcp"), "/udp")
			parts := strings.Split(x, ":")
			last := parts[len(parts)-1]
			if strings.Contains(last, "-") {
				note("%s publishes the port range %s; ranges are not converted.", key, last)
				continue
			}
			n, err := strconv.Atoi(last)
			if err != nil {
				note("%s: port %q is not converted.", key, x)
				continue
			}
			out = append(out, composePort{container: n, published: len(parts) > 1})
		case map[string]any:
			if n, ok := x["target"].(int); ok {
				_, pub := x["published"]
				out = append(out, composePort{container: n, published: pub})
			}
		}
	}
	return out
}

func readVolumes(key string, v any, note func(string, ...any)) []composeVolume {
	list, _ := v.([]any)
	var out []composeVolume
	for _, x := range list {
		var src, dst string
		switch y := x.(type) {
		case string:
			parts := strings.Split(y, ":")
			if len(parts) == 1 {
				dst = parts[0]
			} else {
				src, dst = parts[0], parts[1]
			}
		case map[string]any:
			src, _ = y["source"].(string)
			dst, _ = y["target"].(string)
		}
		if dst == "" {
			continue
		}
		named := src == "" || (!strings.HasPrefix(src, ".") && !strings.HasPrefix(src, "/") && !strings.HasPrefix(src, "~") && !strings.Contains(src, "\\"))
		if !named {
			note("%s mounts %s from the host at %s. Host folders are not converted: bake the files into the image, or keep the data in a volume.", key, src, dst)
			continue
		}
		out = append(out, composeVolume{source: src, target: dst, named: true})
	}
	return out
}

func readEnv(v any) []kv {
	var out []kv
	switch e := v.(type) {
	case map[string]any:
		for _, k := range sortedKeys(e) {
			val := ""
			if e[k] != nil {
				val = fmt.Sprint(e[k])
			}
			out = append(out, kv{k, val})
		}
	case []any:
		for _, x := range e {
			s := fmt.Sprint(x)
			k, val, _ := strings.Cut(s, "=")
			out = append(out, kv{k, val})
		}
	}
	return out
}

func firstPort(ps []composePort) int {
	if len(ps) == 0 {
		return 0
	}
	return ps[0].container
}

func httpHealthPath(h []string) string {
	m := httpURLRe.FindStringSubmatch(strings.Join(h, " "))
	if m == nil {
		return ""
	}
	if m[1] == "" {
		return "/"
	}
	return m[1]
}

// catalogRecipe is the catalog recipe an image is, by the image's last
// path part: docker.io/library/postgres:16 is postgres.
func catalogRecipe(image string, catalog map[string]*recipes.Recipe) *recipes.Recipe {
	repo := image
	if i := strings.Index(repo, "@"); i >= 0 {
		repo = repo[:i]
	}
	if i := strings.LastIndex(repo, ":"); i > strings.LastIndex(repo, "/") {
		repo = repo[:i]
	}
	base := path.Base(repo)
	if r, ok := catalog[base]; ok && (repo == base || strings.HasSuffix(repo, "library/"+base) || strings.HasSuffix(repo, "/"+base)) {
		return r
	}
	return nil
}

// recipeConfig maps a catalog recipe service's environment onto the
// recipe's settings, through the variables the recipe sets from them.
func recipeConfig(s *service, note func(string, ...any)) map[string]string {
	r := s.recipe
	fromEnv := map[string]string{}
	for k, v := range r.Run.Env {
		if strings.HasPrefix(v, "${config.") && strings.HasSuffix(v, "}") && strings.Count(v, "${") == 1 {
			fromEnv[k] = strings.TrimSuffix(strings.TrimPrefix(v, "${config."), "}")
		}
	}
	for k, item := range r.Config {
		if item.Env != "" {
			fromEnv[item.Env] = k
		}
	}
	generated := map[string]bool{}
	for _, sec := range r.Secrets {
		generated[sec.Env] = true
	}
	cfg := map[string]string{}
	for _, e := range s.env {
		switch {
		case generated[e.k]:
			note("%s: %s is not copied; the %s recipe generates it and keeps it on the server.", s.key, e.k, r.Name)
		case fromEnv[e.k] != "" && !isSecret(e.k, e.v) && !strings.Contains(e.v, "$"):
			if item := r.Config[fromEnv[e.k]]; !item.Secret {
				cfg[fromEnv[e.k]] = e.v
			}
		default:
			note("%s: %s is not converted; the %s recipe has no setting for it.", s.key, e.k, r.Name)
		}
	}
	for _, v := range s.volumes {
		note("%s's volume %s is replaced by the %s recipe's own volume.", s.key, v.target, r.Name)
	}
	if len(cfg) == 0 {
		return nil
	}
	return cfg
}

func isSecret(k, v string) bool {
	return secretKey.MatchString(k) || looksSecret(v) || dbURLRe.MatchString(v) && strings.Contains(v, "@")
}

func inputName(k string) string {
	n := strings.ToLower(k)
	n = inputClean.ReplaceAllString(n, "_")
	if n == "" || n[0] < 'a' || n[0] > 'z' {
		n = "v_" + n
	}
	return n
}

// credentialFor maps well-known variables to credential types.
var credentialFor = map[string][2]string{
	"OPENAI_API_KEY": {"openai.api_key", "key"},
	"OPENAI_ORG":     {"openai.api_key", "org"},
	"GITHUB_TOKEN":   {"github.token", "token"},
	"SMTP_HOST":      {"smtp", "host"}, "SMTP_PORT": {"smtp", "port"},
	"SMTP_USER": {"smtp", "username"}, "SMTP_USERNAME": {"smtp", "username"},
	"SMTP_PASSWORD": {"smtp", "password"}, "SMTP_PASS": {"smtp", "password"},
	"SMTP_FROM": {"smtp", "from"},
}

// convertBuiltEnv turns a built service's environment into wiring,
// inputs and credentials.
func convertBuiltEnv(s *service, byKey map[string]*service, t *draftTemplate, note func(string, ...any)) {
	creds := map[string]*draftCredential{}
	for _, e := range s.env {
		key := s.name + ".env." + e.k
		if ct, ok := credentialFor[e.k]; ok {
			c := creds[ct[0]]
			if c == nil {
				c = &draftCredential{Type: ct[0], For: s.name, Env: map[string]string{}}
				creds[ct[0]] = c
			}
			c.Env[e.k] = ct[1]
			continue
		}
		if v, ok := wireToService(s, e, byKey, note); ok {
			t.Wiring[key] = v
			continue
		}
		if isSecret(e.k, e.v) {
			n := inputName(e.k)
			t.Inputs[n] = draftInput{Secret: true, Describe: fmt.Sprintf("%s for %s.", e.k, s.key)}
			t.Wiring[key] = "${input." + n + "}"
			if e.v != "" {
				note("%s: %s had a value in the compose file. It was not copied: it is a secret input now, asked for at install.", s.key, e.k)
			}
			continue
		}
		v, interp := convertInterp(e.v, t)
		if interp {
			note("%s: %s read the host's environment (%s); it is an input now.", s.key, e.k, e.v)
		}
		if e.v == "" {
			n := inputName(e.k)
			t.Inputs[n] = draftInput{Describe: fmt.Sprintf("%s for %s.", e.k, s.key)}
			v = "${input." + n + "}"
		}
		t.Wiring[key] = v
	}
	for _, typ := range sortedKeys(creds) {
		t.Credentials = append(t.Credentials, *creds[typ])
		note("%s reads a credential of type %s; it is bound from the team's vault at install.", s.key, typ)
	}
}

// convertInterp turns compose's ${VAR:-default} into inputs and escapes
// any other $.
func convertInterp(v string, t *draftTemplate) (string, bool) {
	found := false
	out := interpRe.ReplaceAllStringFunc(v, func(m string) string {
		sm := interpRe.FindStringSubmatch(m)
		name := sm[1]
		if name == "" {
			name = sm[4]
		}
		found = true
		n := inputName(name)
		in := draftInput{Describe: name + " (it came from the host's environment)."}
		if sm[2] != "" {
			d := sm[3]
			in.Default = &d
		}
		if secretKey.MatchString(name) {
			in = draftInput{Secret: true, Describe: in.Describe}
		}
		t.Inputs[n] = in
		return "\x00{input." + n + "}"
	})
	out = strings.ReplaceAll(out, "${", "$${")
	out = strings.ReplaceAll(out, "\x00{", "${")
	return out, found
}

// wireToService rewrites a value that points at another service: a
// catalog recipe's url, host or password, or another component's host.
func wireToService(s *service, e kv, byKey map[string]*service, note func(string, ...any)) (string, bool) {
	for _, k := range sortedKeys(byKey) {
		d := byKey[k]
		if d == s || !mentionsHost(e.v, k) {
			continue
		}
		switch {
		case d.recipe != nil && d.recipe.Exports["url"] != "" && (dbURLRe.MatchString(e.v) || strings.Contains(e.v, "://")):
			note("%s: %s pointed at %s; it is wired to the %s recipe's url, with its generated password.", s.key, e.k, k, d.recipe.Name)
			return "${dep." + d.name + ".url}", true
		case d.build == nil:
			v := e.v
			if strings.Contains(v, "@") && strings.Contains(v, "://") {
				note("%s: %s pointed at %s with a password in it. The password was not copied; %s is a secret input now.", s.key, e.k, k, e.k)
				return "", false
			}
			v = strings.ReplaceAll(v, "$", "$$")
			v = replaceHost(v, k, "${dep."+d.name+".host}")
			return v, true
		default:
			if d.ports != nil {
				note("%s: %s pointed at %s, another built component; it now uses %s's public address. Check that is what it needs.", s.key, e.k, k, k)
				return "${url." + d.name + "}", true
			}
		}
	}
	// A secret that equals a catalog recipe's generated value.
	for _, k := range sortedKeys(byKey) {
		d := byKey[k]
		if d.recipe == nil {
			continue
		}
		for _, de := range d.env {
			if de.v != "" && de.v == e.v && secretKey.MatchString(de.k) && d.recipe.Exports["password"] != "" {
				note("%s: %s held %s's password; it is wired to the password the %s recipe generates.", s.key, e.k, k, d.recipe.Name)
				return "${dep." + d.name + ".password}", true
			}
		}
	}
	return "", false
}

func hostPattern(host string) *regexp.Regexp {
	return regexp.MustCompile(`(^|[/@=,\s])` + regexp.QuoteMeta(host) + `(:\d+)?([/?,\s]|$)`)
}

func mentionsHost(v, host string) bool { return hostPattern(host).MatchString(v) }

func replaceHost(v, host, with string) string {
	re := hostPattern(host)
	return re.ReplaceAllStringFunc(v, func(m string) string {
		sm := re.FindStringSubmatch(m)
		return sm[1] + with + sm[2] + sm[3]
	})
}

// draftRecipeFor writes a recipe for a service whose image is not in the
// catalog.
func draftRecipeFor(ctx context.Context, s *service, resolve func(context.Context, string) (string, error), note func(string, ...any)) ([]byte, error) {
	r := draftRecipe{Format: recipes.Format, Name: s.name, Revision: 1, Title: s.key,
		Summary:  fmt.Sprintf("%s, imported from a compose file.", s.key),
		Homepage: "TODO-https-homepage", License: "TODO-spdx-licence", Tools: "none",
		Upgrade: map[string]string{"auto": "none"}}
	tag := imageTag(s.image)
	r.Version = strings.TrimPrefix(tag, "v")
	if tag == "" || tag == "latest" {
		r.Version = "TODO-version"
		note("%s runs %s with no version; pin a version tag.", s.key, s.image)
	}
	image := s.image
	if !strings.Contains(image, "@sha256:") {
		pinned := ""
		if resolve != nil {
			if p, err := resolve(ctx, image); err == nil {
				pinned = p
			} else {
				note("%s: %s could not be pinned by digest (%v).", s.key, image, err)
			}
		}
		if pinned == "" {
			image = "TODO-pin-digest " + image
			note("%s: pin %s by digest (image@sha256:...); recipes run only pinned images.", s.key, s.image)
		} else {
			image = pinned
		}
	}
	r.Source = map[string]string{"image": image}
	if u, err := strconv.ParseInt(s.user, 10, 64); err == nil {
		r.Run.User = u
	} else {
		r.Run.User = "TODO-uid"
		note("%s: set run.user to the uid the image runs as (0 only if it must run as root).", s.key)
	}
	if cmd, ok := s.raw["command"]; ok {
		r.Run.Args = toArgs(cmd)
	}
	if ep, ok := s.raw["entrypoint"]; ok {
		r.Run.Command = toArgs(ep)
	}
	for _, p := range s.ports {
		r.Run.Ports = append(r.Run.Ports, map[string]any{"name": fmt.Sprintf("p%d", p.container), "port": p.container})
		if p.published {
			note("%s published port %d on the host. Inside a template it stays private; only built components are public.", s.key, p.container)
		}
	}
	for _, v := range s.volumes {
		n := componentName(v.source)
		if v.source == "" {
			n = "data"
		}
		if len(n) > 20 {
			n = n[:20]
		}
		r.Run.Volumes = append(r.Run.Volumes, map[string]string{"name": strings.Trim(n, "-"), "path": v.target, "size": "${size.storage}"})
	}
	r.Run.Env = map[string]string{}
	for _, e := range s.env {
		if isSecret(e.k, e.v) {
			if r.Config == nil {
				r.Config = map[string]draftRecipeInput{}
			}
			r.Config[inputName(e.k)] = draftRecipeInput{Type: "string", Secret: true, Env: e.k, Describe: e.k + ", set at install."}
			if e.v != "" {
				note("%s: %s had a value in the compose file. It was not copied: it is a secret setting of the %s recipe now.", s.key, e.k, s.name)
			}
			continue
		}
		if strings.Contains(e.v, "$") {
			note("%s: %s read the host's environment (%s); set it in the recipe.", s.key, e.k, e.v)
			r.Run.Env[e.k] = "TODO-value"
			continue
		}
		r.Run.Env[e.k] = e.v
	}
	storage := len(r.Run.Volumes) > 0
	size := func(cpu, mem, st string) map[string]string {
		m := map[string]string{"cpu": cpu, "memory": mem}
		if storage {
			m["storage"] = st
		}
		return m
	}
	r.Sizes = map[string]map[string]string{"small": size("250m", "256Mi", "1Gi"), "medium": size("1", "1Gi", "10Gi"), "large": size("2", "2Gi", "50Gi")}
	if storage {
		r.Upgrade["strategy"] = "recreate"
	}
	if len(s.ports) > 0 {
		r.Exports = map[string]string{"host": "${app.name}.${app.namespace}.svc", "port": strconv.Itoa(s.ports[0].container)}
	}
	switch {
	case len(s.health) > 0:
		r.Health = map[string]any{"exec": s.health}
		if s.start != "" {
			r.Health["start"] = s.start
		}
	case len(s.ports) > 0:
		r.Health = map[string]any{"tcp": map[string]string{"port": fmt.Sprintf("p%d", s.ports[0].container)}}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# Drafted from the compose service %s. Fill every TODO, then check it\n# with: hatchyard recipe check <this folder>\n", s.key)
	body, err := yaml.Marshal(r)
	if err != nil {
		return nil, err
	}
	b.Write(body)
	return []byte(b.String()), nil
}

func toArgs(v any) []string {
	switch c := v.(type) {
	case string:
		return strings.Fields(c)
	case []any:
		var out []string
		for _, x := range c {
			out = append(out, fmt.Sprint(x))
		}
		return out
	}
	return nil
}

func imageTag(image string) string {
	i := image
	if j := strings.Index(i, "@"); j >= 0 {
		i = i[:j]
	}
	if j := strings.LastIndex(i, ":"); j > strings.LastIndex(i, "/") {
		return i[j+1:]
	}
	return ""
}
