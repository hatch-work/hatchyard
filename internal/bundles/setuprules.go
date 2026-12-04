package bundles

import (
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// rawDoc is one YAML document of a bundle file, read as text before any
// template is filled in.
type rawDoc struct {
	// first and last are the document's first and last lines (1-based),
	// separators excluded.
	first, last int
	text        string
	// kind is the value of the document's top-level kind: line, or "".
	kind string
}

var (
	// topKindRe is a top-level "kind:" line. Indented lines, such as a kind
	// inside a script, do not count.
	topKindRe = regexp.MustCompile(`^kind:\s*["']?([^"'#\s]+)["']?\s*(#.*)?$`)
	// actionRe is one template action, possibly over several lines.
	actionRe = regexp.MustCompile(`(?s)\{\{.*?\}\}`)
)

// splitDocs splits a bundle file on its "---" separator lines.
func splitDocs(text string) []rawDoc {
	lines := strings.Split(text, "\n")
	var docs []rawDoc
	cur := rawDoc{first: 1}
	var body []string
	flush := func(last int) {
		cur.last = last
		cur.text = strings.Join(body, "\n")
		docs = append(docs, cur)
	}
	for i, l := range lines {
		t := strings.TrimRight(l, " \t\r")
		if t == "---" || strings.HasPrefix(t, "--- ") {
			flush(i)
			cur, body = rawDoc{first: i + 2}, nil
			continue
		}
		if cur.kind == "" {
			if m := topKindRe.FindStringSubmatch(t); m != nil {
				cur.kind = m[1]
			}
		}
		body = append(body, l)
	}
	flush(len(lines))
	return docs
}

// parseDoc reads a document as YAML with every template action replaced
// by a plain word, keeping the line numbers. It gives nil when the
// document is empty or still not a YAML mapping.
func parseDoc(d rawDoc) *yaml.Node {
	text := actionRe.ReplaceAllStringFunc(d.text, func(a string) string {
		return "TEMPLATE" + strings.Repeat("\n", strings.Count(a, "\n"))
	})
	var n yaml.Node
	if yaml.Unmarshal([]byte(text), &n) != nil || len(n.Content) == 0 || n.Content[0].Kind != yaml.MappingNode {
		return nil
	}
	return n.Content[0]
}

// scalars is the values of a sequence node, or of a single scalar.
func scalars(n *yaml.Node) []string {
	n = deref(n)
	if n == nil {
		return nil
	}
	if n.Kind == yaml.ScalarNode {
		return []string{n.Value}
	}
	var out []string
	for _, c := range n.Content {
		if c = deref(c); c.Kind == yaml.ScalarNode {
			out = append(out, c.Value)
		}
	}
	return out
}

// listAt is the values of the list under key in mapping n; ok is false
// when n has no such key.
func listAt(n *yaml.Node, key string) ([]string, bool) {
	v, _, ok := find(n, key)
	if !ok {
		return nil, false
	}
	return scalars(v), true
}

// scalarAt is the scalar value at loc and its line; ok is false when there
// is no scalar there.
func scalarAt(n *yaml.Node, loc ...string) (string, int, bool) {
	v, line, ok := find(n, loc...)
	if !ok || v.Kind != yaml.ScalarNode {
		return "", line, false
	}
	return v.Value, line, true
}

// checkSetupRights checks the setup job's file: a Job that names a service
// account must create it in the same file, and every Role there may grant
// only create on secrets, plus get and delete on secrets it names in
// resourceNames. A RoleBinding there may bind only a Role. The file is read
// unrendered, with each template action standing in as a plain word.
func (c *Catalog) checkSetupRights(n string) (Violations, error) {
	m := c.manifests[n]
	if m.Setup == nil || m.Setup.Job == "" {
		return nil, nil
	}
	file := path.Join(n, m.Setup.Job)
	data, ok, err := c.readBundleFile(file)
	if err != nil || !ok {
		return nil, err // a missing file is file-missing already
	}
	base := path.Base(m.Setup.Job)
	var vs Violations
	add := func(line int, rule, msg string) {
		vs = append(vs, Violation{File: file, Line: line, Rule: rule, Msg: msg})
	}
	type saUse struct {
		name string
		line int
	}
	var uses []saUse
	declared := map[string]bool{}
	for _, d := range splitDocs(string(data)) {
		root := parseDoc(d)
		if root == nil {
			continue
		}
		off := d.first - 1
		kind, _, _ := scalarAt(root, "kind")
		name, _, _ := scalarAt(root, "metadata", "name")
		switch kind {
		case "ServiceAccount":
			declared[name] = true
		case "Job":
			for _, key := range []string{"serviceAccountName", "serviceAccount"} {
				if sa, line, ok := scalarAt(root, "spec", "template", "spec", key); ok && sa != "" {
					uses = append(uses, saUse{sa, line + off})
				}
			}
		case "Role":
			rules, _, _ := find(root, "rules")
			for _, r := range rules.Content {
				if r = deref(r); r.Kind != yaml.MappingNode {
					continue
				}
				if why := roleRuleProblem(r); why != "" {
					add(r.Line+off, RuleSetupRoleTooBroad, fmt.Sprintf(
						"Role %s may grant only create on secrets, plus get and delete on secrets named in resourceNames; %s is not allowed. Narrow the rule in %s", name, why, base))
				}
			}
		case "RoleBinding":
			if k, line, ok := scalarAt(root, "roleRef", "kind"); ok && k != "Role" {
				role, _, _ := scalarAt(root, "roleRef", "name")
				add(line+off, RuleSetupRoleTooBroad, fmt.Sprintf(
					"RoleBinding %s binds the %s %s; the setup job may use only a Role made in %s", name, k, role, base))
			}
		}
	}
	for _, u := range uses {
		if !declared[u.name] {
			add(u.line, RuleSetupSAUndeclared, fmt.Sprintf(
				"the setup Job runs as service account %s, but %s does not create a ServiceAccount of that name; add one to %s, so the job never borrows the rights of an account the chart made",
				u.name, base, base))
		}
	}
	return vs, nil
}

// roleRuleProblem says what a Role rule grants beyond create on secrets
// and get or delete on named secrets, or "" when it grants nothing more.
func roleRuleProblem(r *yaml.Node) string {
	if _, _, ok := find(r, "nonResourceURLs"); ok {
		return "nonResourceURLs"
	}
	g, hasGroups := listAt(r, "apiGroups")
	for _, x := range g {
		if x != "" {
			return "the API group " + x
		}
	}
	if !hasGroups || len(g) != 1 {
		return `a rule without apiGroups [""]`
	}
	res, _ := listAt(r, "resources")
	if len(res) == 0 {
		return "a rule without resources [secrets]"
	}
	for _, x := range res {
		if x != "secrets" {
			return "the resource " + x
		}
	}
	names, _ := listAt(r, "resourceNames")
	named := len(names) > 0
	verbs, _ := listAt(r, "verbs")
	for _, v := range verbs {
		switch {
		case v == "create":
		case (v == "get" || v == "delete") && named:
		case v == "get" || v == "delete":
			return v + " on secrets without resourceNames"
		default:
			return v + " on secrets"
		}
	}
	return ""
}

// checkSecretPlacement makes sure every .Secret and .Shared in the bundle's
// manifests and setup job sits in a document of kind Secret, so a value
// reaches a pod only through secretKeyRef and never shows in a Job,
// ConfigMap or Deployment. Helm values are not checked: the chart decides
// where they go.
func (c *Catalog) checkSecretPlacement(n string) (Violations, error) {
	m := c.manifests[n]
	files := append(append([]string(nil), m.Install.Manifests...), m.Install.AfterHelm...)
	if m.Setup != nil && m.Setup.Job != "" {
		files = append(files, m.Setup.Job)
	}
	var vs Violations
	var seen []string
	for _, f := range files {
		if slices.Contains(seen, f) {
			continue
		}
		seen = append(seen, f)
		file := path.Join(n, f)
		data, ok, err := c.readBundleFile(file)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue // file-missing
		}
		docs := splitDocs(string(data))
		for _, line := range secretUses(data) {
			kind := ""
			for _, d := range docs {
				if line >= d.first && line <= d.last {
					kind = d.kind
					break
				}
			}
			if kind == "Secret" {
				continue
			}
			what, object := "a "+kind, kind
			if kind == "" {
				what, object = "a document with no kind", "document"
			}
			vs = append(vs, Violation{File: file, Line: line, Rule: RuleSecretOutsideSecret, Msg: fmt.Sprintf(
				"%s puts a secret into %s; put it in a Secret and read it with secretKeyRef, so the value never shows in the %s itself",
				path.Base(f), what, object)})
		}
	}
	return vs, nil
}
