package bundles

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"text/template"
	"text/template/parse"

	"gopkg.in/yaml.v3"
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
}

var setKeyRe = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_.-]*$`)

// view is the value templates run against. It exposes Data through
// .Domain, .Host, .Email, .Secret, .Shared and .Set.
type view struct {
	Domain, Host, Email string
	set                 map[string]string
	secrets             func(string) (string, error)
	shared              func(string, string) (string, error)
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
// Quoting rule: every .Set, .Secret, .Shared and .Email used in YAML must end with
// "| quote", for example `title: {{ .Set "title" "" | quote }}`. Without it a
// value such as "x\nevil: 1" adds keys to the YAML and still parses, so the
// YAML check below cannot catch it. CheckTemplateQuoting enforces the rule.
// .Domain and .Host are safe unquoted because config.ValidateDomain allows
// only [A-Za-z0-9.-]. .Email must be quoted because mail addresses can start
// with & or !, which YAML reads as an anchor or a tag.
func Render(name string, tmpl []byte, d Data) ([]byte, error) {
	for k := range d.Set {
		if !setKeyRe.MatchString(k) {
			return nil, fmt.Errorf("invalid --set key %q: keys start with a letter and use only letters, digits, '.', '_' and '-'", k)
		}
	}
	t, err := template.New(name).Funcs(template.FuncMap{"quote": quote}).Option("missingkey=error").Parse(string(tmpl))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	var buf bytes.Buffer
	v := view{Domain: d.Domain, Host: d.Host, Email: d.Email, set: d.Set, secrets: d.Secrets, shared: d.Shared}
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

var quotedFields = map[string]bool{"Set": true, "Secret": true, "Shared": true, "Email": true}

// CheckTemplateQuoting reports every {{ }} action in tmpl that prints .Set,
// .Secret, .Shared or .Email without ending in "| quote". See the rule on Render.
func CheckTemplateQuoting(name string, tmpl []byte) []Violation {
	t, err := template.New(name).Funcs(template.FuncMap{"quote": quote}).Parse(string(tmpl))
	if err != nil {
		return []Violation{{File: name, Line: 1, Rule: "template-parse", Msg: fmt.Sprintf("%s: %v", name, err)}}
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
