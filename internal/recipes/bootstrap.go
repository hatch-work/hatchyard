package recipes

// Bootstrap: an app's first-run setup.
//
// Many apps start with an open setup page: whoever reaches it first becomes
// the admin. A recipe says how to finish that setup without a person, as
// data: values to generate (an admin password), then a short list of HTTP
// requests the agent sends to the app's own Service inside the cluster,
// each with a JSON body whose string values may hold ${...} references, the
// status it must answer, and fields to capture from the JSON answer. The
// outputs (the admin login, an API token) are sealed in the gateway. The
// engine gives the app no public address until its bootstrap succeeded.
//
// An app with no headless setup says bootstrap: manual. It is never made
// public by the engine until a person finished its setup privately and
// confirmed it.
//
// No recipe code runs: there is no shell, no script and no image of the
// recipe's choosing. References are replaced in Go, in string values only,
// so no value can change a request's structure.

import (
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// Limits of a bootstrap.
const (
	// MaxBootSteps is how many requests one bootstrap may send.
	MaxBootSteps = 10
	// MaxBootHeaders is how many headers one step may set.
	MaxBootHeaders = 10
	// MaxBootAnswer caps the answer the agent reads from one step.
	MaxBootAnswer = 1 << 20
)

// Output names with a meaning beyond being kept.
const (
	// OutputAdminUsername and OutputAdminPassword are the admin login,
	// shown once to the person who installed the app and saved in their
	// vault as an app.login credential.
	OutputAdminUsername = "admin_username"
	OutputAdminPassword = "admin_password"
	// OutputAPIToken is the token MCP tools use for the app.
	OutputAPIToken = "api_token"
)

// SetupConfirmed is the generated value the engine keeps once a person
// confirmed they finished a manual setup. No recipe may use the name.
const SetupConfirmed = "setup_confirmed"

// Bootstrap is the app's first-run setup: Manual, or a sequence of steps.
type Bootstrap struct {
	// Manual says the app has no headless setup: it stays private until a
	// person finished it and confirmed.
	Manual bool
	// Port is the port the steps are sent to.
	Port string `yaml:"port"`
	// Generate are values made once, by name.
	Generate map[string]BootGenerate `yaml:"generate"`
	Steps    []BootStep              `yaml:"steps"`
	// Outputs are the values kept in the gateway, by name: references to
	// generated and captured values.
	Outputs map[string]string `yaml:"outputs"`
}

// BootGenerate is a random value of Length letters and digits, or a fixed
// Value that may hold ${app.*} and ${config.*} references.
type BootGenerate struct {
	Length int    `yaml:"length"`
	Value  string `yaml:"value"`
}

// BootStep is one HTTP request.
type BootStep struct {
	Name    string            `yaml:"name"`
	Method  string            `yaml:"method"`
	Path    string            `yaml:"path"`
	Headers map[string]string `yaml:"headers"`
	// JSON is the body, sent as application/json; nil sends none.
	JSON any `yaml:"json"`
	// Expect lists the statuses that mean success; empty means 200-299.
	Expect StatusList `yaml:"expect"`
	// Capture keeps fields of the JSON answer: name -> dotted path.
	Capture map[string]string `yaml:"capture"`
}

// StatusList is one status or a list of them.
type StatusList []int

// UnmarshalYAML reads 200 or [200, 201].
func (s *StatusList) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		var v int
		if err := n.Decode(&v); err != nil {
			return err
		}
		*s = StatusList{v}
		return nil
	}
	var vs []int
	if err := n.Decode(&vs); err != nil {
		return err
	}
	*s = vs
	return nil
}

// OK reports whether status is a success for the step.
func (s StatusList) OK(status int) bool {
	if len(s) == 0 {
		return status >= 200 && status < 300
	}
	return slices.Contains(s, status)
}

// UnmarshalYAML reads "manual" or the steps.
func (b *Bootstrap) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		b.Manual = n.Value == "manual"
		return nil
	}
	type plain Bootstrap
	var p plain
	if err := n.Decode(&p); err != nil {
		return err
	}
	*b = Bootstrap(p)
	return nil
}

// Automatic reports whether the recipe has steps the engine runs.
func (b *Bootstrap) Automatic() bool { return b != nil && !b.Manual && len(b.Steps) > 0 }

// HasLogin reports whether the outputs hold an admin login.
func (b *Bootstrap) HasLogin() bool {
	if b == nil {
		return false
	}
	_, u := b.Outputs[OutputAdminUsername]
	_, p := b.Outputs[OutputAdminPassword]
	return u && p
}

// OutputNames lists the outputs, sorted.
func (b *Bootstrap) OutputNames() []string {
	if b == nil {
		return nil
	}
	return sortedKeys(b.Outputs)
}

var (
	bootKinds    = map[string]bool{"config": true, "secret": true, "app": true, "boot": true}
	bootGenKinds = map[string]bool{"config": true, "app": true}
	bootOutKinds = map[string]bool{"config": true, "app": true, "boot": true}
	headerNameRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9-]{0,63}$`)
	capturePath  = regexp.MustCompile(`^[A-Za-z0-9_-]+(\.[A-Za-z0-9_-]+){0,9}$`)
	// noHeaders are headers the agent sets itself or that change how the
	// request travels.
	noHeaders = map[string]bool{"host": true, "content-length": true, "content-type": true, "connection": true,
		"transfer-encoding": true, "te": true, "upgrade": true, "expect": true, "keep-alive": true,
		"proxy-authorization": true, "proxy-connection": true, "trailer": true}
)

// bootRefs checks the references in text: their kinds, that config and
// secrets are declared, and that boot values are known by now.
func (p *parser) bootRefs(r *Recipe, loc []string, where, text string, kinds map[string]bool, known map[string]bool) {
	refs, err := refsOf(text)
	if err != nil {
		p.at(RuleRef, where+": "+err.Error(), loc...)
		return
	}
	for _, ref := range refs {
		if !kinds[ref.Kind] {
			var names []string
			for k := range kinds {
				names = append(names, k)
			}
			slices.Sort(names)
			p.at(RuleRefPlace, fmt.Sprintf("%s: %s cannot be used here; a bootstrap may use %s", where, ref, strings.Join(names, ", ")), loc...)
			continue
		}
		if ref.Kind == "boot" {
			if !known[ref.Path[0]] {
				p.at(RuleRefUndeclared, fmt.Sprintf("%s: %s is not generated and not captured by an earlier step", where, ref), loc...)
			}
			continue
		}
		if msg := r.undeclared(ref, p.types); msg != "" {
			p.at(RuleRefUndeclared, where+": "+msg, loc...)
		}
	}
	p.checkLiteral(field{loc: loc, where: where, text: text}, refs)
}

// checkBootstrap checks a recipe's bootstrap and that nothing else uses the
// boot references.
func (p *parser) checkBootstrap(r *Recipe) {
	for _, s := range r.Secrets {
		if s.Name == SetupConfirmed {
			p.at(RuleIdent, fmt.Sprintf("secret name %q is kept for Hatchyard; choose another", s.Name), "secrets")
		}
	}
	b := r.Bootstrap
	if b == nil {
		return
	}
	if b.Manual {
		if !r.hasPublicPort() {
			p.at(RuleBootstrap, "bootstrap: manual keeps the app private until its setup is done, but it has no public port; leave bootstrap out", "bootstrap")
		}
		return
	}
	if n, _, ok := find(p.root, "bootstrap"); ok && n.Kind == yaml.ScalarNode {
		p.at(RuleBootstrap, fmt.Sprintf("bootstrap must be manual or a mapping with port, steps and outputs, not %q", n.Value), "bootstrap")
		return
	}
	if _, ok := r.port(b.Port); !ok {
		p.at(RulePortRef, fmt.Sprintf("bootstrap port %q is not in run.ports", b.Port), "bootstrap", "port")
	}
	if len(b.Steps) == 0 || len(b.Steps) > MaxBootSteps {
		p.at(RuleBootstrap, fmt.Sprintf("bootstrap needs 1 to %d steps", MaxBootSteps), "bootstrap", "steps")
	}
	if len(b.Outputs) == 0 {
		p.at(RuleBootstrap, "bootstrap needs at least one output; without one Hatchyard cannot tell it was done", "bootstrap", "outputs")
	}

	// Generated and captured values share one name space with secrets.
	known := map[string]bool{}
	taken := map[string]bool{SetupConfirmed: true}
	for _, s := range r.Secrets {
		taken[s.Name] = true
	}
	claim := func(loc []string, what, name string) {
		switch {
		case !identRe.MatchString(name):
			p.at(RuleIdent, fmt.Sprintf("%s name %q must be lower-case letters, digits and underscores, starting with a letter", what, name), loc...)
		case name == SetupConfirmed:
			p.at(RuleIdent, fmt.Sprintf("%s name %q is kept for Hatchyard; choose another", what, name), loc...)
		case taken[name]:
			p.at(RuleDuplicate, fmt.Sprintf("%s name %q is already a secret, a generated value or a capture", what, name), loc...)
		}
		taken[name] = true
		known[name] = true
	}
	for _, name := range sortedKeys(b.Generate) {
		g := b.Generate[name]
		loc := []string{"bootstrap", "generate", name}
		claim(loc, "generated value", name)
		switch {
		case (g.Length == 0) == (g.Value == ""):
			p.at(RuleBootstrap, fmt.Sprintf("generated value %s needs exactly one of length or value", name), loc...)
		case g.Length != 0 && (g.Length < 16 || g.Length > 128):
			p.at(RuleBound, fmt.Sprintf("generated value %s: length must be 16 to 128", name), append(loc, "length")...)
		case g.Value != "":
			p.bootRefs(r, append(loc, "value"), "bootstrap.generate."+name, g.Value, bootGenKinds, nil)
		}
	}
	for i, s := range b.Steps {
		loc := []string{"bootstrap", "steps", strconv.Itoa(i)}
		where := fmt.Sprintf("bootstrap.steps[%d]", i)
		if s.Path == "" || !strings.HasPrefix(s.Path, "/") || strings.HasPrefix(s.Path, "//") || strings.Contains(s.Path, "..") ||
			strings.ContainsAny(s.Path, "# \t\r\n\\") {
			p.at(RulePath, fmt.Sprintf("%s: path %q must start with one / and hold no .., #, spaces or backslashes", where, s.Path), append(loc, "path")...)
		} else {
			p.bootRefs(r, append(loc, "path"), where+".path", s.Path, bootKinds, known)
		}
		if len(s.Headers) > MaxBootHeaders {
			p.at(RuleBound, fmt.Sprintf("%s: at most %d headers", where, MaxBootHeaders), append(loc, "headers")...)
		}
		for _, h := range sortedKeys(s.Headers) {
			hloc := append(slices.Clone(loc), "headers", h)
			if !headerNameRe.MatchString(h) {
				p.at(RuleBootstrap, fmt.Sprintf("%s: %q is not a header name", where, h), hloc...)
				continue
			}
			if noHeaders[strings.ToLower(h)] {
				p.at(RuleBootstrap, fmt.Sprintf("%s: the agent sets %s itself", where, h), hloc...)
				continue
			}
			p.bootRefs(r, hloc, where+".headers."+h, s.Headers[h], bootKinds, known)
		}
		if s.JSON != nil {
			if s.Method == "GET" || s.Method == "DELETE" {
				p.at(RuleBootstrap, fmt.Sprintf("%s: a %s sends no body; leave json out", where, s.Method), append(loc, "json")...)
			}
			walkJSON(s.JSON, nil, func(path []string, key bool, text string) {
				jloc := append(append(slices.Clone(loc), "json"), path...)
				w := where + ".json"
				if len(path) > 0 {
					w += "." + strings.Join(path, ".")
				}
				if key {
					if strings.Contains(text, "${") {
						p.at(RuleRefPlace, fmt.Sprintf("%s: a key cannot hold a reference; only string values can", w), jloc...)
					}
					return
				}
				p.bootRefs(r, jloc, w, text, bootKinds, known)
			})
		}
		for _, st := range s.Expect {
			if st < 100 || st > 599 {
				p.at(RuleBootstrap, fmt.Sprintf("%s: expect %d is not an HTTP status", where, st), append(loc, "expect")...)
			}
		}
		for _, name := range sortedKeys(s.Capture) {
			cloc := append(slices.Clone(loc), "capture", name)
			if !capturePath.MatchString(s.Capture[name]) {
				p.at(RuleBootstrap, fmt.Sprintf("%s: capture %s path %q must be field names joined by dots, like data.token", where, name, s.Capture[name]), cloc...)
			}
			claim(cloc, "capture", name)
		}
	}
	for _, name := range sortedKeys(b.Outputs) {
		loc := []string{"bootstrap", "outputs", name}
		if !identRe.MatchString(name) {
			p.at(RuleIdent, fmt.Sprintf("output name %q must be lower-case letters, digits and underscores, starting with a letter", name), loc...)
		}
		p.bootRefs(r, loc, "bootstrap.outputs."+name, b.Outputs[name], bootOutKinds, known)
	}
	_, hasUser := b.Outputs[OutputAdminUsername]
	_, hasPass := b.Outputs[OutputAdminPassword]
	if hasUser != hasPass {
		p.at(RuleBootstrap, fmt.Sprintf("outputs %s and %s go together: they are the admin login", OutputAdminUsername, OutputAdminPassword), "bootstrap", "outputs")
	}
}

// walkJSON calls fn for every map key and string value under v, with its
// path.
func walkJSON(v any, path []string, fn func(path []string, key bool, text string)) {
	switch x := v.(type) {
	case map[string]any:
		for _, k := range sortedKeys(x) {
			p := append(slices.Clone(path), k)
			fn(p, true, k)
			walkJSON(x[k], p, fn)
		}
	case []any:
		for i, y := range x {
			walkJSON(y, append(slices.Clone(path), strconv.Itoa(i)), fn)
		}
	case string:
		fn(path, false, x)
	}
}

// BootRequest is one step with every reference replaced.
type BootRequest struct {
	Method  string
	Path    string
	Headers map[string]string
	Body    []byte // JSON, or nil
}

// BootValue replaces the references in s with the app's values and the boot
// values. escape, when set, is applied to each replaced value (a path).
func (r *Resolved) BootValue(s string, boot map[string]string, escape func(string) string) (string, error) {
	v, _, err := expand(s, func(ref Ref) (string, bool, error) {
		var val string
		if ref.Kind == "boot" {
			v, ok := boot[ref.Path[0]]
			if !ok {
				return "", true, fmt.Errorf("%s has no value yet", ref)
			}
			val = v
		} else {
			if r.lookup == nil {
				return "", false, fmt.Errorf("%s: the app is not resolved", ref)
			}
			v, _, err := r.lookup(ref)
			if err != nil {
				return "", false, err
			}
			val = v
		}
		if escape != nil {
			val = escape(val)
		}
		return val, true, nil
	})
	return v, err
}

// BootRequest builds step i of the bootstrap with boot's values.
func (r *Resolved) BootRequest(i int, boot map[string]string) (BootRequest, error) {
	b := r.Recipe.Bootstrap
	if b == nil || i < 0 || i >= len(b.Steps) {
		return BootRequest{}, fmt.Errorf("there is no bootstrap step %d", i)
	}
	s := b.Steps[i]
	out := BootRequest{Method: s.Method, Headers: map[string]string{}}
	var err error
	if out.Path, err = r.BootValue(s.Path, boot, url.PathEscape); err != nil {
		return out, err
	}
	for k, v := range s.Headers {
		hv, err := r.BootValue(v, boot, nil)
		if err != nil {
			return out, err
		}
		if strings.ContainsAny(hv, "\r\n") {
			return out, fmt.Errorf("header %s would hold a line break", k)
		}
		out.Headers[k] = hv
	}
	if s.JSON != nil {
		body, err := r.bootJSON(s.JSON, boot)
		if err != nil {
			return out, err
		}
		if out.Body, err = json.Marshal(body); err != nil {
			return out, err
		}
	}
	return out, nil
}

func (r *Resolved) bootJSON(v any, boot map[string]string) (any, error) {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, y := range x {
			z, err := r.bootJSON(y, boot)
			if err != nil {
				return nil, err
			}
			out[k] = z
		}
		return out, nil
	case []any:
		out := make([]any, len(x))
		for i, y := range x {
			z, err := r.bootJSON(y, boot)
			if err != nil {
				return nil, err
			}
			out[i] = z
		}
		return out, nil
	case string:
		return r.BootValue(x, boot, nil)
	}
	return v, nil
}

// Capture reads the dotted path from a JSON answer as text. A number or
// boolean is written as JSON writes it; an object, a list or null is an
// error.
func Capture(answer []byte, path string) (string, error) {
	var v any
	dec := json.NewDecoder(strings.NewReader(string(answer)))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return "", fmt.Errorf("the answer is not JSON")
	}
	for _, part := range strings.Split(path, ".") {
		switch x := v.(type) {
		case map[string]any:
			y, ok := x[part]
			if !ok {
				return "", fmt.Errorf("the answer has no %s", path)
			}
			v = y
		case []any:
			i, err := strconv.Atoi(part)
			if err != nil || i < 0 || i >= len(x) {
				return "", fmt.Errorf("the answer has no %s", path)
			}
			v = x[i]
		default:
			return "", fmt.Errorf("the answer has no %s", path)
		}
	}
	switch x := v.(type) {
	case string:
		if x == "" {
			return "", fmt.Errorf("the answer's %s is empty", path)
		}
		return x, nil
	case json.Number:
		return x.String(), nil
	case bool:
		return strconv.FormatBool(x), nil
	}
	return "", fmt.Errorf("the answer's %s is not a single value", path)
}

// NewBootValues returns have plus a value for every generated value have
// lacks: random letters and digits, or the fixed value with the app's
// references replaced.
func (r *Resolved) NewBootValues(have map[string]string) (map[string]string, error) {
	out := map[string]string{}
	for k, v := range have {
		out[k] = v
	}
	b := r.Recipe.Bootstrap
	if b == nil {
		return out, nil
	}
	for _, name := range sortedKeys(b.Generate) {
		if out[name] != "" {
			continue
		}
		g := b.Generate[name]
		if g.Value != "" {
			v, err := r.BootValue(g.Value, nil, nil)
			if err != nil {
				return nil, fmt.Errorf("bootstrap.generate.%s: %w", name, err)
			}
			out[name] = v
			continue
		}
		v, err := randomText(g.Length)
		if err != nil {
			return nil, err
		}
		out[name] = v
	}
	return out, nil
}

// BootOutputs computes the outputs from the boot values.
func (r *Resolved) BootOutputs(boot map[string]string) (map[string]string, error) {
	b := r.Recipe.Bootstrap
	out := map[string]string{}
	if b == nil {
		return out, nil
	}
	for _, name := range sortedKeys(b.Outputs) {
		v, err := r.BootValue(b.Outputs[name], boot, nil)
		if err != nil {
			return nil, fmt.Errorf("bootstrap.outputs.%s: %w", name, err)
		}
		if v == "" {
			return nil, fmt.Errorf("bootstrap.outputs.%s is empty", name)
		}
		out[name] = v
	}
	return out, nil
}
