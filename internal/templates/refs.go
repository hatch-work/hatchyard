package templates

import (
	"fmt"
	"regexp"
	"strings"
)

// Ref is one ${...} reference in a wiring value. The list is closed:
//
//	${dep.<component>.<export>}   an export of a recipe component
//	${input.<name>}               a value asked for at install
//	${host.<component>}           a component's public hostname
//	${url.<component>}            https://<its hostname>
//
// "$${" writes a literal "${". The grammar is the recipes' (internal/recipes
// refs.go) with the kinds a template needs.
type Ref struct {
	Kind string
	Path []string
}

func (r Ref) String() string { return "${" + r.Kind + "." + strings.Join(r.Path, ".") + "}" }

var (
	refBodyRe = regexp.MustCompile(`^[a-z]+(\.[A-Za-z0-9_-]+)+$`)
	refArity  = map[string]int{"dep": 2, "input": 1, "host": 1, "url": 1}
)

// segment is literal text or one reference.
type segment struct {
	lit string
	ref *Ref
}

func parseValue(s string) ([]segment, error) {
	var out []segment
	var lit strings.Builder
	for i := 0; i < len(s); {
		if strings.HasPrefix(s[i:], "$${") {
			lit.WriteString("${")
			i += 3
			continue
		}
		if !strings.HasPrefix(s[i:], "${") {
			lit.WriteByte(s[i])
			i++
			continue
		}
		end := strings.IndexByte(s[i:], '}')
		if end < 0 {
			return nil, fmt.Errorf("%q has a ${ with no closing }; write $${ for a literal ${", s)
		}
		body := s[i+2 : i+end]
		parts := strings.Split(body, ".")
		n, ok := refArity[parts[0]]
		if !refBodyRe.MatchString(body) || !ok {
			return nil, fmt.Errorf("${%s} is not a reference a template can use; use dep, input, host or url", body)
		}
		if len(parts)-1 != n {
			return nil, fmt.Errorf("${%s} has the wrong shape; write %s", body, refShape[parts[0]])
		}
		if lit.Len() > 0 {
			out = append(out, segment{lit: lit.String()})
			lit.Reset()
		}
		out = append(out, segment{ref: &Ref{Kind: parts[0], Path: parts[1:]}})
		i += end + 1
	}
	if lit.Len() > 0 {
		out = append(out, segment{lit: lit.String()})
	}
	return out, nil
}

var refShape = map[string]string{
	"dep":   "${dep.<component>.<export>}",
	"input": "${input.<name>}",
	"host":  "${host.<component>}",
	"url":   "${url.<component>}",
}

// ParseRefs returns the references in s, or why s does not parse.
func ParseRefs(s string) ([]Ref, error) {
	segs, err := parseValue(s)
	if err != nil {
		return nil, err
	}
	var out []Ref
	for _, sg := range segs {
		if sg.ref != nil {
			out = append(out, *sg.ref)
		}
	}
	return out, nil
}

// Rewrite fills in the references fill knows and keeps the others, and
// keeps literal text literal: a "${" that was written "$${" is written
// "$${" again, so the result reads the same under the grammar and a
// literal can never become a live reference later (Ruling I8).
func Rewrite(s string, fill func(Ref) (string, bool)) (string, error) {
	segs, err := parseValue(s)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for _, sg := range segs {
		if sg.ref == nil {
			b.WriteString(strings.ReplaceAll(sg.lit, "${", "$${"))
			continue
		}
		if v, ok := fill(*sg.ref); ok {
			b.WriteString(strings.ReplaceAll(v, "${", "$${"))
			continue
		}
		b.WriteString(sg.ref.String())
	}
	return b.String(), nil
}

// Expand replaces every reference in s using lookup. The result is final
// text, not a value in the grammar.
func Expand(s string, lookup func(Ref) (string, error)) (string, error) {
	segs, err := parseValue(s)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for _, sg := range segs {
		if sg.ref == nil {
			b.WriteString(sg.lit)
			continue
		}
		v, err := lookup(*sg.ref)
		if err != nil {
			return "", err
		}
		b.WriteString(v)
	}
	return b.String(), nil
}
