package bundles

import (
	"path"
	"sort"
	"text/template"
	"text/template/parse"
)

// ValidSetKey reports whether k has the shape Render accepts for a --set
// key: a letter, then letters, digits, '.', '_' and '-'.
func ValidSetKey(k string) bool { return setKeyRe.MatchString(k) }

// SetKeys returns, sorted, the --set keys a bundle declares: every key its
// templates read as {{ .Set "<key>" ... }} with the key written as plain
// text, in the files the installer renders and in the manifest's templated
// fields. A key read any other way is not declared.
func (c *Catalog) SetKeys(name string) ([]string, error) {
	m, _, err := c.Get(name)
	if err != nil {
		return nil, err
	}
	keys := map[string]bool{}
	for _, f := range manifestTemplates(m) {
		setRefs(f.text, keys)
	}
	for _, p := range m.RenderedFiles() {
		data, ok, err := c.readBundleFile(path.Join(name, p))
		if err != nil {
			return nil, err
		}
		if ok {
			setRefs(string(data), keys)
		}
	}
	out := make([]string, 0, len(keys))
	for k := range keys {
		out = append(out, k)
	}
	sort.Strings(out)
	return out, nil
}

// setRefs adds to keys every literal key tmpl reads with .Set. A template
// that does not parse declares nothing (the catalog checks refuse it).
func setRefs(tmpl string, keys map[string]bool) {
	t, err := template.New("t").Funcs(template.FuncMap{"quote": quote}).Parse(tmpl)
	if err != nil {
		return
	}
	var walk func(n parse.Node)
	walkPipe := func(p *parse.PipeNode) {
		if p == nil {
			return
		}
		for _, c := range p.Cmds {
			if len(c.Args) >= 2 {
				if f, ok := c.Args[0].(*parse.FieldNode); ok && len(f.Ident) == 1 && f.Ident[0] == "Set" {
					if s, ok := c.Args[1].(*parse.StringNode); ok {
						keys[s.Text] = true
					}
				}
			}
			for _, a := range c.Args {
				walk(a)
			}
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
		}
	}
	for _, a := range t.Templates() {
		if a.Tree != nil {
			walk(a.Tree.Root)
		}
	}
}
