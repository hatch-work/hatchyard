package bundles

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"text/template"
	"text/template/parse"

	"gopkg.in/yaml.v3"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// Data is what a bundle template is filled in with.
type Data struct {
	Domain, Host, Email string
	Set                 map[string]string
	// Secrets looks up a generated secret by name. It must never put a
	// secret value in the error it returns, because Render passes that
	// error on to the caller.
	Secrets func(name string) (string, error)
	// Shared looks up a secret another bundle shares (its manifest lists
	// it under shares), for {{ .Shared "<bundle>" "<name>" }}. The same
	// rule applies: its error must never contain a secret value.
	Shared func(bundle, name string) (string, error)
	// IngressClass is the ingress class the bundle's routes use. Empty
	// means "traefik". It must be a DNS label, so it is safe unquoted.
	IngressClass string
	// Wildcard is Target.Wildcard. It reaches only the host Ingresses
	// Hatchyard builds, not the bundle's templates.
	Wildcard string
	// Policy reads one setting of the install's policy by its dotted path,
	// for {{ .Policy "scans.block_on" | quote }}. An unknown path is an
	// error that names it.
	Policy func(path string) (string, error)
	// ExistingOutputs is, for a setup job, the names of its outputs the
	// gateway holds already, joined with commas: the job must leave those
	// alone and make only the others. Empty when every output is to be
	// made. Templates read it as {{ .ExistingOutputs | quote }}.
	ExistingOutputs string
	// RegistryCert gets the in-cluster registry's token certificate from
	// the gateway, for {{ .RegistryCert | quote }}. Nil when the gateway
	// client cannot give it.
	RegistryCert func() (string, error)
	// Signin is the bundle's personal sign-in, for {{ if .Signin.On }}:
	// whether it is on, the console's address and the client id, and the
	// name of the Secret, in the bundle's namespace, that holds the client
	// id and secret (the gateway writes it; no template ever sees the
	// secret). Nil renders it off (tests and tools that only read the
	// values); the installer always sets it, and there a bundle with no
	// login block asking for it is an error.
	Signin func() (model.BundleSigninSettings, error)
}

// DefaultIngressClass is the ingress class used when none is given: the
// Traefik that k3s ships.
const DefaultIngressClass = "traefik"

var (
	setKeyRe = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_.-]*$`)
	// dnsLabelRe is a DNS-1123 label: at most 63 characters, checked apart.
	dnsLabelRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)
)

// ValidIngressClass reports whether s is a DNS-1123 label, the only form
// an ingress class may take here.
func ValidIngressClass(s string) bool { return len(s) <= 63 && dnsLabelRe.MatchString(s) }

// view is the value templates run against. It exposes Data through
// .Domain, .Host, .Email, .IngressClass, .ExistingOutputs, .Secret, .Shared,
// .Policy and .Set.
type view struct {
	Domain, Host, Email string
	IngressClass        string
	ExistingOutputs     string
	set                 map[string]string
	secrets             func(string) (string, error)
	shared              func(string, string) (string, error)
	policy              func(string) (string, error)
	registryCert        func() (string, error)
	signin              func() (model.BundleSigninSettings, error)
}

// Signin returns the bundle's personal sign-in settings (Data.Signin).
func (v view) Signin() (model.BundleSigninSettings, error) {
	if v.signin == nil {
		return model.BundleSigninSettings{}, nil
	}
	return v.signin()
}

// Policy returns the policy setting at the dotted path.
func (v view) Policy(path string) (string, error) {
	if v.policy == nil {
		return "", fmt.Errorf("policy setting %q is not available here", path)
	}
	s, err := v.policy(path)
	if err != nil {
		return "", fmt.Errorf("policy setting %q: %w", path, err)
	}
	return s, nil
}

// Secret returns the generated secret with the given name.
func (v view) Secret(name string) (string, error) {
	if v.secrets == nil {
		return "", fmt.Errorf("secret %q is not available", name)
	}
	s, err := v.secrets(name)
	if err != nil {
		return "", fmt.Errorf("secret %q: %w", name, err)
	}
	return s, nil
}

// Shared returns the secret name that bundle shares with this one.
func (v view) Shared(bundle, name string) (string, error) {
	if v.shared == nil {
		return "", fmt.Errorf("shared secret %s/%s is not available here", bundle, name)
	}
	s, err := v.shared(bundle, name)
	if err != nil {
		return "", fmt.Errorf("shared secret %s/%s: %w", bundle, name, err)
	}
	return s, nil
}

// RegistryCert returns the certificate the in-cluster registry trusts
// (internal/registryauth). The gateway derives it from a seed only it
// reads; the certificate is public.
func (v view) RegistryCert() (string, error) {
	if v.registryCert == nil {
		return "", fmt.Errorf("the registry certificate is not available here")
	}
	return v.registryCert()
}

// Set returns the --set value for key, or def when it was not given.
func (v view) Set(key, def string) string {
	if s, ok := v.set[key]; ok {
		return s
	}
	return def
}

// quote encodes s as a JSON string, which is also a valid YAML scalar.
func quote(s string) (string, error) {
	b, err := json.Marshal(s)
	return string(b), err
}

// Render fills in tmpl and checks that the result is still valid YAML.
// name is used in error messages only.
//
// Quoting rule: every .Set, .Secret, .Shared, .Policy, .Email and
// .ExistingOutputs used in YAML must end with
// "| quote", for example `title: {{ .Set "title" "" | quote }}`. Without it a
// value such as "x\nevil: 1" adds keys to the YAML and still parses, so the
// YAML check below cannot catch it. CheckTemplateQuoting enforces the rule.
// .Domain and .Host are safe unquoted because config.ValidateDomain allows
// only [a-z0-9.-], and .IngressClass because Render accepts only a DNS
// label for it. .Email must be quoted because mail addresses can start
// with & or !, which YAML reads as an anchor or a tag. .ExistingOutputs
// holds only output names, but it is quoted too so that an empty list is
// still a string.
func Render(name string, tmpl []byte, d Data) ([]byte, error) {
	for k := range d.Set {
		if !setKeyRe.MatchString(k) {
			return nil, fmt.Errorf("invalid --set key %q: keys start with a letter and use only letters, digits, '.', '_' and '-'", k)
		}
	}
	class := d.IngressClass
	if class == "" {
		class = DefaultIngressClass
	}
	if !ValidIngressClass(class) {
		return nil, fmt.Errorf("invalid ingress class %q: use lowercase letters, digits and '-', at most 63 characters", class)
	}
	t, err := template.New(name).Funcs(template.FuncMap{"quote": quote}).Option("missingkey=error").Parse(string(tmpl))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	var buf bytes.Buffer
	v := view{Domain: d.Domain, Host: d.Host, Email: d.Email, IngressClass: class, ExistingOutputs: d.ExistingOutputs,
		set: d.Set, secrets: d.Secrets, shared: d.Shared, policy: d.Policy, registryCert: d.RegistryCert, signin: d.Signin}
	if err := t.Execute(&buf, v); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	// The rendered text may contain secrets, so it never goes in an error.
	dec := yaml.NewDecoder(bytes.NewReader(buf.Bytes()))
	for {
		var n yaml.Node
		err := dec.Decode(&n)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("%s did not produce valid YAML after filling in your settings", name)
		}
	}
	return buf.Bytes(), nil
}

var quotedFields = map[string]bool{"Set": true, "Secret": true, "Shared": true, "Policy": true, "Email": true, "ExistingOutputs": true, "RegistryCert": true}

// CheckTemplateQuoting reports every {{ }} action in tmpl that prints .Set,
// .Secret, .Shared, .Policy, .Email or .ExistingOutputs without ending in
// "| quote". See the
// rule on Render.
func CheckTemplateQuoting(name string, tmpl []byte) []Violation {
	t, err := template.New(name).Funcs(template.FuncMap{"quote": quote}).Parse(string(tmpl))
	if err != nil {
		return []Violation{{File: name, Line: 1, Rule: RuleTemplateParse, Msg: fmt.Sprintf("%s: %v", name, err)}}
	}
	var out []Violation
	var walk func(n parse.Node)
	walk = func(n parse.Node) {
		switch n := n.(type) {
		case *parse.ListNode:
			if n != nil {
				for _, c := range n.Nodes {
					walk(c)
				}
			}
		case *parse.IfNode:
			walk(n.List)
			walk(n.ElseList)
		case *parse.RangeNode:
			walk(n.List)
			walk(n.ElseList)
		case *parse.WithNode:
			walk(n.List)
			walk(n.ElseList)
		case *parse.ActionNode:
			if len(n.Pipe.Decl) == 0 && usesQuotedField(n.Pipe) && !endsWithQuote(n.Pipe) {
				out = append(out, Violation{File: name, Line: n.Line, Rule: "unquoted-template-value",
					Msg: fmt.Sprintf("%s: %s must end with | quote so the value cannot change the YAML", name, n.String())})
			}
		}
	}
	for _, a := range t.Templates() {
		if a.Tree != nil && a.Tree.Root != nil {
			walk(a.Tree.Root)
		}
	}
	return out
}

// sharedRef is one {{ .Shared "<bundle>" "<name>" }} in a template.
type sharedRef struct {
	Bundle, Name string
	Line         int
}

// sharedRefs finds every use of .Shared in tmpl by walking its parse tree, so
// no spelling of the call can hide from the access checks. A use is accepted
// only as the first word of a command followed by exactly two string
// literals (quoted or raw); any other use is a shared-not-literal violation.
// A template that does not parse gives one template-parse violation, because
// its uses cannot be checked.
func sharedRefs(file, tmpl string) ([]sharedRef, Violations) {
	t, err := template.New(file).Funcs(template.FuncMap{"quote": quote}).Parse(tmpl)
	if err != nil {
		return nil, Violations{{File: file, Line: templateErrLine(err), Rule: RuleTemplateParse,
			Msg: fmt.Sprintf("the template cannot be read, so its uses of .Shared cannot be checked: %v", err)}}
	}
	var refs []sharedRef
	var vs Violations
	lineOfNode := func(n parse.Node) int {
		return 1 + strings.Count(tmpl[:min(int(n.Position()), len(tmpl))], "\n")
	}
	var walk func(n parse.Node)
	var walkPipe func(p *parse.PipeNode)
	walkCmd := func(c *parse.CommandNode) {
		for i, a := range c.Args {
			if !namesShared(a) {
				walk(a)
				continue
			}
			if i == 0 && len(c.Args) == 3 {
				b, okB := c.Args[1].(*parse.StringNode)
				n, okN := c.Args[2].(*parse.StringNode)
				if okB && okN {
					refs = append(refs, sharedRef{Bundle: b.Text, Name: n.Text, Line: lineOfNode(a)})
					continue
				}
			}
			vs = append(vs, Violation{File: file, Line: lineOfNode(a), Rule: RuleSharedNotLiteral,
				Msg: ".Shared must name the bundle and the secret as plain quoted text"})
		}
	}
	walkPipe = func(p *parse.PipeNode) {
		if p == nil {
			return
		}
		for _, c := range p.Cmds {
			walkCmd(c)
		}
	}
	walk = func(n parse.Node) {
		switch n := n.(type) {
		case *parse.ListNode:
			if n != nil {
				for _, c := range n.Nodes {
					walk(c)
				}
			}
		case *parse.ActionNode:
			walkPipe(n.Pipe)
		case *parse.IfNode:
			walkPipe(n.Pipe)
			walk(n.List)
			walk(n.ElseList)
		case *parse.RangeNode:
			walkPipe(n.Pipe)
			walk(n.List)
			walk(n.ElseList)
		case *parse.WithNode:
			walkPipe(n.Pipe)
			walk(n.List)
			walk(n.ElseList)
		case *parse.TemplateNode:
			walkPipe(n.Pipe)
		case *parse.PipeNode:
			walkPipe(n)
		case *parse.ChainNode:
			walk(n.Node)
		}
	}
	for _, a := range t.Templates() {
		if a.Tree != nil && a.Tree.Root != nil {
			walk(a.Tree.Root)
		}
	}
	sort.SliceStable(refs, func(i, j int) bool { return refs[i].Line < refs[j].Line })
	sort.SliceStable(vs, func(i, j int) bool { return vs[i].Line < vs[j].Line })
	return refs, vs
}

// namesShared reports whether an argument is .Shared, $.Shared, $x.Shared or
// (...).Shared: any field chain that ends in Shared.
func namesShared(n parse.Node) bool {
	switch n := n.(type) {
	case *parse.FieldNode:
		return len(n.Ident) > 0 && n.Ident[len(n.Ident)-1] == "Shared"
	case *parse.VariableNode:
		return len(n.Ident) > 1 && n.Ident[len(n.Ident)-1] == "Shared"
	case *parse.ChainNode:
		return len(n.Field) > 0 && n.Field[len(n.Field)-1] == "Shared"
	}
	return false
}

// templateErrLine pulls the line out of a text/template parse error, which
// reads "template: <name>:<line>: ...". For an action left open it is the
// line the action started on. It returns 1 when there is no line.
func templateErrLine(err error) int {
	for _, re := range []*regexp.Regexp{templateStartRe, templateLineRe} {
		if m := re.FindStringSubmatch(err.Error()); m != nil {
			if n, err := strconv.Atoi(m[1]); err == nil {
				return n
			}
		}
	}
	return 1
}

var (
	templateLineRe  = regexp.MustCompile(`^template: .*?:(\d+):`)
	templateStartRe = regexp.MustCompile(`started at .*:(\d+)$`)
)

func endsWithQuote(p *parse.PipeNode) bool {
	if len(p.Cmds) == 0 {
		return false
	}
	last := p.Cmds[len(p.Cmds)-1]
	if len(last.Args) != 1 {
		return false
	}
	id, ok := last.Args[0].(*parse.IdentifierNode)
	return ok && id.Ident == "quote"
}

func usesQuotedField(n parse.Node) bool {
	switch n := n.(type) {
	case *parse.PipeNode:
		for _, c := range n.Cmds {
			if usesQuotedField(c) {
				return true
			}
		}
	case *parse.CommandNode:
		for _, a := range n.Args {
			if usesQuotedField(a) {
				return true
			}
		}
	case *parse.FieldNode:
		return len(n.Ident) > 0 && quotedFields[n.Ident[0]]
	case *parse.ChainNode:
		return usesQuotedField(n.Node)
	}
	return false
}
