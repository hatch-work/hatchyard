package recipes

// Bootstrap: an app's first-run setup.
//
// Many apps start with an open setup page: whoever reaches it first becomes
// the admin. A recipe says how to finish that setup without a person, as
// data: values to generate (an admin password), then a short list of HTTP
// requests the agent sends to the app inside the cluster, each with a JSON
// body whose string values may hold ${...} references, the status it must
// answer, and fields to capture from the JSON answer. The outputs (the admin
// login, an API token) are sealed in the gateway. The engine gives the app
// no public address until its bootstrap succeeded.
//
// Generated values are kept from the first try; captures never are. When a
// step answers in a way that says earlier work is already there (the admin
// exists), the engine runs on_conflict's steps instead, from the start, with
// the same generated values: so every retry reaches the same end state.
//
// An app with no headless setup says bootstrap: manual. It is never made
// public by the engine until a person finished its setup privately and
// published it; a setup_check, when the recipe has one, must then say the
// setup is done.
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

	"golang.org/x/net/http/httpguts"
	"gopkg.in/yaml.v3"
)

// Limits of a bootstrap.
const (
	// MaxBootSteps is how many requests one sequence may send.
	MaxBootSteps = 10
	// MaxBootHeaders is how many headers one step may set.
	MaxBootHeaders = 10
	// MaxBootAnswer caps the answer body the agent reads from one step.
	MaxBootAnswer = 1 << 20
	// MaxBootValue caps one captured value: the gateway keeps values of at
	// most this size.
	MaxBootValue = 16 << 10
)

// BootMethods are the methods a step may use.
var BootMethods = []string{"GET", "POST", "PUT", "PATCH", "DELETE"}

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

// Generated values the engine keeps for itself. No recipe may use the names.
const (
	// SetupConfirmed: a person finished a manual setup and published it.
	SetupConfirmed = "setup_confirmed"
	// SetupLegacy: the app was installed before automatic setup existed;
	// its admin was made by hand then, and it is not set up again.
	SetupLegacy = "setup_legacy"
)

var reservedBootNames = map[string]bool{SetupConfirmed: true, SetupLegacy: true}

// Bootstrap is the app's first-run setup: Manual, or a sequence of steps.
type Bootstrap struct {
	// Manual says the app has no headless setup: it stays private until a
	// person finished it and published it.
	Manual bool `yaml:"manual"`
	// Port is the port the steps (or the setup check) are sent to.
	Port string `yaml:"port"`
	// Generate are values made once, by name.
	Generate map[string]BootGenerate `yaml:"generate"`
	Steps    []BootStep              `yaml:"steps"`
	// OnConflict runs instead of Steps when a step's answer says the work
	// was done before (an unexpected status, or no field to capture).
	OnConflict *BootRecover `yaml:"on_conflict"`
	// Outputs are the values kept in the gateway, by name: references to
	// generated and captured values.
	Outputs map[string]string `yaml:"outputs"`
	// SetupCheck, for a manual setup, tells whether a person finished it.
	SetupCheck *SetupCheck `yaml:"setup_check"`
}

// BootRecover is the steps that reach the same end state when the first
// try met earlier work.
type BootRecover struct {
	Steps []BootStep `yaml:"steps"`
}

// SetupCheck asks the app whether a manual setup is done. It is either a
// GET whose JSON answer says so, done only when every condition in All
// holds, or, for an app that tells only over socket.io, SocketIO
// (socketio.go).
type SetupCheck struct {
	Path     string         `yaml:"path"`
	Expect   StatusList     `yaml:"expect"`
	All      []Condition    `yaml:"all"`
	SocketIO *SocketIOCheck `yaml:"socketio"`
}

// Condition is one field of the answer: it holds when the field's value
// is none of Not (a missing field is none of them), or when it is Equals
// (a missing field is not).
type Condition struct {
	Field  string   `yaml:"field"`
	Not    []string `yaml:"not"`
	Equals string   `yaml:"equals"`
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

// UnmarshalYAML reads "manual" or the mapping.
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

// checkPath checks a step's path.
func (p *parser) checkBootPath(loc []string, where, path string) bool {
	if path == "" || !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") || strings.Contains(path, "..") ||
		strings.ContainsAny(path, "# \t\r\n\\") {
		p.at(RulePath, fmt.Sprintf("%s: path %q must start with one / and hold no .., #, spaces or backslashes", where, path), loc...)
		return false
	}
	return true
}

// checkBootstrap checks a recipe's bootstrap.
func (p *parser) checkBootstrap(r *Recipe) {
	for _, s := range r.Secrets {
		if reservedBootNames[s.Name] {
			p.at(RuleIdent, fmt.Sprintf("secret name %q is kept for Hatchyard; choose another", s.Name), "secrets")
		}
	}
	b := r.Bootstrap
	if b == nil {
		return
	}
	if n, _, ok := find(p.root, "bootstrap"); ok && n.Kind == yaml.ScalarNode && n.Value != "manual" {
		p.at(RuleBootstrap, fmt.Sprintf("bootstrap must be manual or a mapping, not %q", n.Value), "bootstrap")
		return
	}
	if b.Manual {
		p.checkManual(r, b)
		return
	}
	if b.SetupCheck != nil {
		p.at(RuleBootstrap, "setup_check is for a manual setup; an automatic one is checked by its own steps", "bootstrap", "setup_check")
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

	// Generated values share one name space with secrets; captures may not
	// take those names, but the two sequences may capture the same names.
	taken := map[string]bool{}
	for k := range reservedBootNames {
		taken[k] = true
	}
	for _, s := range r.Secrets {
		taken[s.Name] = true
	}
	generated := map[string]bool{}
	for _, name := range sortedKeys(b.Generate) {
		g := b.Generate[name]
		loc := []string{"bootstrap", "generate", name}
		p.claimBootName(loc, "generated value", name, taken)
		taken[name] = true
		generated[name] = true
		switch {
		case (g.Length == 0) == (g.Value == ""):
			p.at(RuleBootstrap, fmt.Sprintf("generated value %s needs exactly one of length or value", name), loc...)
		case g.Length != 0 && (g.Length < 16 || g.Length > 128):
			p.at(RuleBound, fmt.Sprintf("generated value %s: length must be 16 to 128", name), append(loc, "length")...)
		case g.Value != "":
			p.bootRefs(r, append(loc, "value"), "bootstrap.generate."+name, g.Value, bootGenKinds, nil)
		}
	}
	main := p.checkSteps(r, b.Steps, []string{"bootstrap", "steps"}, "bootstrap.steps", generated, taken)
	paths := []map[string]bool{main}
	if b.OnConflict != nil {
		if len(b.OnConflict.Steps) == 0 || len(b.OnConflict.Steps) > MaxBootSteps {
			p.at(RuleBootstrap, fmt.Sprintf("on_conflict needs 1 to %d steps", MaxBootSteps), "bootstrap", "on_conflict", "steps")
		}
		paths = append(paths, p.checkSteps(r, b.OnConflict.Steps, []string{"bootstrap", "on_conflict", "steps"}, "bootstrap.on_conflict.steps", generated, taken))
	}
	for _, name := range sortedKeys(b.Outputs) {
		loc := []string{"bootstrap", "outputs", name}
		if !identRe.MatchString(name) {
			p.at(RuleIdent, fmt.Sprintf("output name %q must be lower-case letters, digits and underscores, starting with a letter", name), loc...)
		}
		// Every way through must make every output.
		for i, known := range paths {
			where := "bootstrap.outputs." + name
			if i == 1 {
				where += " (after on_conflict)"
			}
			p.bootRefs(r, loc, where, b.Outputs[name], bootOutKinds, known)
		}
	}
	_, hasUser := b.Outputs[OutputAdminUsername]
	_, hasPass := b.Outputs[OutputAdminPassword]
	if hasUser != hasPass {
		p.at(RuleBootstrap, fmt.Sprintf("outputs %s and %s go together: they are the admin login", OutputAdminUsername, OutputAdminPassword), "bootstrap", "outputs")
	}
}

func (p *parser) claimBootName(loc []string, what, name string, taken map[string]bool) {
	switch {
	case !identRe.MatchString(name):
		p.at(RuleIdent, fmt.Sprintf("%s name %q must be lower-case letters, digits and underscores, starting with a letter", what, name), loc...)
	case reservedBootNames[name]:
		p.at(RuleIdent, fmt.Sprintf("%s name %q is kept for Hatchyard; choose another", what, name), loc...)
	case taken[name]:
		p.at(RuleDuplicate, fmt.Sprintf("%s name %q is already a secret, a generated value or a capture", what, name), loc...)
	}
}

// checkSteps checks one sequence and returns the boot values known after it.
func (p *parser) checkSteps(r *Recipe, steps []BootStep, base []string, wbase string, generated, taken map[string]bool) map[string]bool {
	known := map[string]bool{}
	for k := range generated {
		known[k] = true
	}
	captured := map[string]bool{}
	for i, s := range steps {
		loc := append(slices.Clone(base), strconv.Itoa(i))
		where := fmt.Sprintf("%s[%d]", wbase, i)
		if !slices.Contains(BootMethods, s.Method) {
			p.at(RuleBootstrap, fmt.Sprintf("%s: method %q is not one of %s", where, s.Method, strings.Join(BootMethods, ", ")), append(loc, "method")...)
		}
		if p.checkBootPath(append(loc, "path"), where, s.Path) {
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
			if !httpguts.ValidHeaderFieldValue(s.Headers[h]) {
				p.at(RuleBootstrap, fmt.Sprintf("%s: header %s holds a character a header may not", where, h), hloc...)
				continue
			}
			p.bootRefs(r, hloc, where+".headers."+h, s.Headers[h], bootKinds, known)
		}
		if s.JSON != nil {
			if s.Method == "GET" || s.Method == "DELETE" {
				p.at(RuleBootstrap, fmt.Sprintf("%s: a %s sends no body; leave json out", where, s.Method), append(loc, "json")...)
			}
			walkJSON(s.JSON, nil, func(path []string, kind int, text string) {
				jloc := append(append(slices.Clone(loc), "json"), path...)
				w := where + ".json"
				if len(path) > 0 {
					w += "." + strings.Join(path, ".")
				}
				switch kind {
				case jsonBadKey:
					p.at(RuleBootstrap, fmt.Sprintf("%s: every key must be a string", w), jloc...)
				case jsonKey:
					if strings.Contains(text, "${") {
						p.at(RuleRefPlace, fmt.Sprintf("%s: a key cannot hold a reference; only string values can", w), jloc...)
					}
				default:
					p.bootRefs(r, jloc, w, text, bootKinds, known)
				}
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
			p.claimBootName(cloc, "capture", name, mergeSets(taken, captured))
			captured[name] = true
			known[name] = true
		}
	}
	return known
}

func mergeSets(a, b map[string]bool) map[string]bool {
	out := map[string]bool{}
	for k := range a {
		out[k] = true
	}
	for k := range b {
		out[k] = true
	}
	return out
}

// checkManual checks bootstrap: manual and its setup check.
func (p *parser) checkManual(r *Recipe, b *Bootstrap) {
	if !r.hasPublicPort() {
		p.at(RuleBootstrap, "bootstrap: manual keeps the app private until its setup is done, but it has no public port; leave bootstrap out", "bootstrap")
	}
	if len(b.Generate) > 0 || len(b.Steps) > 0 || len(b.Outputs) > 0 || b.OnConflict != nil {
		p.at(RuleBootstrap, "a manual bootstrap has no generate, steps, on_conflict or outputs: a person does the setup", "bootstrap")
	}
	c := b.SetupCheck
	if c == nil {
		return
	}
	if _, ok := r.port(b.Port); !ok {
		p.at(RulePortRef, fmt.Sprintf("bootstrap port %q is not in run.ports; the setup check is sent to it", b.Port), "bootstrap", "port")
	}
	loc := []string{"bootstrap", "setup_check"}
	if sc := c.SocketIO; sc != nil {
		sloc := append(slices.Clone(loc), "socketio")
		if c.Path != "" || len(c.All) > 0 || len(c.Expect) > 0 {
			p.at(RuleBootstrap, "bootstrap.setup_check: a socketio check has no path, expect or all of its own", loc...)
		}
		if sc.Path != "" && p.checkBootPath(append(sloc, "path"), "bootstrap.setup_check.socketio", sc.Path) && strings.Contains(sc.Path, "${") {
			p.at(RuleRefPlace, "bootstrap.setup_check.socketio.path: the setup check takes no references", append(sloc, "path")...)
		}
		for _, bad := range sc.validate() {
			p.at(RuleBootstrap, "bootstrap.setup_check.socketio: "+bad, sloc...)
		}
		return
	}
	if p.checkBootPath(append(loc, "path"), "bootstrap.setup_check", c.Path) && strings.Contains(c.Path, "${") {
		p.at(RuleRefPlace, "bootstrap.setup_check.path: the setup check takes no references", append(loc, "path")...)
	}
	if len(c.All) == 0 {
		p.at(RuleBootstrap, "bootstrap.setup_check: all must list at least one condition", append(loc, "all")...)
	}
	for i, cond := range c.All {
		cloc := append(slices.Clone(loc), "all", strconv.Itoa(i))
		if !capturePath.MatchString(cond.Field) {
			p.at(RuleBootstrap, fmt.Sprintf("bootstrap.setup_check.all[%d]: field %q must be field names joined by dots, like data.state", i, cond.Field), append(cloc, "field")...)
		}
		if (len(cond.Not) == 0) == (cond.Equals == "") {
			p.at(RuleBootstrap, fmt.Sprintf("bootstrap.setup_check.all[%d]: needs exactly one of not (the values that mean the setup is not done) or equals (the value that means it is)", i), cloc...)
		}
	}
	for _, st := range c.Expect {
		if st < 100 || st > 599 {
			p.at(RuleBootstrap, fmt.Sprintf("bootstrap.setup_check: expect %d is not an HTTP status", st), append(loc, "expect")...)
		}
	}
}

// Kinds walkJSON reports.
const (
	jsonValue = iota
	jsonKey
	jsonBadKey
)

// walkJSON calls fn for every map key and string value under v, with its
// path.
func walkJSON(v any, path []string, fn func(path []string, kind int, text string)) {
	switch x := v.(type) {
	case map[string]any:
		for _, k := range sortedKeys(x) {
			p := append(slices.Clone(path), k)
			fn(p, jsonKey, k)
			walkJSON(x[k], p, fn)
		}
	case map[any]any:
		fn(path, jsonBadKey, "")
	case []any:
		for i, y := range x {
			walkJSON(y, append(slices.Clone(path), strconv.Itoa(i)), fn)
		}
	case string:
		fn(path, jsonValue, x)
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
// values. escape, when set, is applied to each replaced value.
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

// bootPath fills a path: values in the path part are path-escaped, values
// after the ? are query-escaped, so no value adds a segment or a parameter.
func (r *Resolved) bootPath(s string, boot map[string]string) (string, error) {
	pathPart, query, hasQuery := strings.Cut(s, "?")
	out, err := r.BootValue(pathPart, boot, url.PathEscape)
	if err != nil || !hasQuery {
		return out, err
	}
	q, err := r.BootValue(query, boot, url.QueryEscape)
	if err != nil {
		return "", err
	}
	return out + "?" + q, nil
}

// StepRequest builds a step with boot's values.
func (r *Resolved) StepRequest(s BootStep, boot map[string]string) (BootRequest, error) {
	if !slices.Contains(BootMethods, s.Method) {
		return BootRequest{}, fmt.Errorf("method %q is not allowed", s.Method)
	}
	out := BootRequest{Method: s.Method, Headers: map[string]string{}}
	var err error
	if out.Path, err = r.bootPath(s.Path, boot); err != nil {
		return out, err
	}
	for k, v := range s.Headers {
		hv, err := r.BootValue(v, boot, nil)
		if err != nil {
			return out, err
		}
		if !httpguts.ValidHeaderFieldValue(hv) {
			return out, fmt.Errorf("header %s would hold a character a header may not", k)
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

// BootRequest builds step i of the bootstrap's main sequence.
func (r *Resolved) BootRequest(i int, boot map[string]string) (BootRequest, error) {
	b := r.Recipe.Bootstrap
	if b == nil || i < 0 || i >= len(b.Steps) {
		return BootRequest{}, fmt.Errorf("there is no bootstrap step %d", i)
	}
	return r.StepRequest(b.Steps[i], boot)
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
// boolean is written as JSON writes it; an object, a list, null, an empty
// string or a value over MaxBootValue bytes is an error.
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
	var out string
	switch x := v.(type) {
	case string:
		out = x
	case json.Number:
		out = x.String()
	case bool:
		out = strconv.FormatBool(x)
	default:
		return "", fmt.Errorf("the answer's %s is not a single value", path)
	}
	if out == "" {
		return "", fmt.Errorf("the answer's %s is empty", path)
	}
	if len(out) > MaxBootValue {
		return "", fmt.Errorf("the answer's %s is longer than %d bytes", path, MaxBootValue)
	}
	return out, nil
}

// isNull reports whether the value at the dotted path of the JSON answer
// is null.
func isNull(answer []byte, path string) bool {
	var v any
	if json.Unmarshal(answer, &v) != nil {
		return false
	}
	for _, part := range strings.Split(path, ".") {
		switch x := v.(type) {
		case map[string]any:
			y, ok := x[part]
			if !ok {
				return false
			}
			v = y
		case []any:
			i, err := strconv.Atoi(part)
			if err != nil || i < 0 || i >= len(x) {
				return false
			}
			v = x[i]
		default:
			return false
		}
	}
	return v == nil
}

// SetupDone reads a setup check's answer: whether the setup is done.
// A socket.io check, or one with no condition, is never read this way.
func (c *SetupCheck) SetupDone(status int, answer []byte) (bool, error) {
	if c.SocketIO != nil || len(c.All) == 0 {
		return false, fmt.Errorf("the setup check is not one JSON answer")
	}
	if !c.Expect.OK(status) {
		return false, fmt.Errorf("the setup check answered with status %d", status)
	}
	var top any
	if err := json.Unmarshal(answer, &top); err != nil {
		return false, fmt.Errorf("the setup check's answer is not JSON")
	}
	for _, cond := range c.All {
		v, err := Capture(answer, cond.Field)
		// A JSON null counts as missing: Uptime Kuma 2.5 answers
		// "entryPage": null until someone saves its settings.
		missing := err != nil && (strings.Contains(err.Error(), "has no ") || isNull(answer, cond.Field))
		if err != nil && !missing {
			return false, err
		}
		switch {
		case cond.Equals != "":
			if missing || v != cond.Equals {
				return false, nil
			}
		case !missing && slices.Contains(cond.Not, v):
			return false, nil
		}
	}
	return true, nil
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
