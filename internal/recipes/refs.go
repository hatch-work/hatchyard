package recipes

import (
	"fmt"
	"regexp"
	"strings"
)

// Ref is one ${...} reference in a recipe value. Kind is config, secret,
// cred, dep, size or app; Path is the rest, split on dots.
//
//	${config.<name>}          a config value (user, size, then default)
//	${secret.<name>}          a secret the engine generated
//	${cred.<need>.<field>}    a field of a bound credential
//	${dep.<alias>.<export>}   an export of a required recipe
//	${size.cpu|memory|storage}
//	${app.name|namespace|host|url}
//	${boot.<name>}            a bootstrap value (only inside bootstrap)
//	${login.client_id|client_secret|issuer|discovery_url}
//	                          the app's sign-in client (only in login.env)
//
// "$${" writes a literal "${". References are replaced in Go, as text; the
// result is always one whole string in one object field, so no value can
// change the structure around it.
type Ref struct {
	Kind string
	Path []string
}

func (r Ref) String() string { return "${" + r.Kind + "." + strings.Join(r.Path, ".") + "}" }

// Sensitive reports whether the reference can carry a secret value. Dep
// exports are sensitive only when the export is; Resolve knows which.
func (r Ref) Sensitive() bool {
	return r.Kind == "secret" || r.Kind == "cred" || r.Kind == "boot" || r.Kind == "login"
}

var refBodyRe = regexp.MustCompile(`^[a-z]+(\.[A-Za-z0-9_-]+)+$`)

// refArity is the number of path parts after the kind.
var refArity = map[string]int{"config": 1, "secret": 1, "cred": 2, "dep": 2, "size": 1, "app": 1, "boot": 1, "login": 1}

var sizeFields = map[string]bool{"cpu": true, "memory": true, "storage": true}
var appFields = map[string]bool{"name": true, "namespace": true, "host": true, "url": true}

// loginFields are the parts of the app's sign-in client a login.env value
// may read (Inputs.Login).
var loginFields = map[string]bool{LoginClientID: true, LoginClientSecret: true, LoginIssuer: true, LoginDiscoveryURL: true}

// segment is literal text or one reference.
type segment struct {
	lit string
	ref *Ref
}

// parseValue splits s into literal text and references. It fails on an
// unclosed or unknown reference.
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
		ref, err := parseRef(body)
		if err != nil {
			return nil, err
		}
		if lit.Len() > 0 {
			out = append(out, segment{lit: lit.String()})
			lit.Reset()
		}
		out = append(out, segment{ref: &ref})
		i += end + 1
	}
	if lit.Len() > 0 {
		out = append(out, segment{lit: lit.String()})
	}
	return out, nil
}

func parseRef(body string) (Ref, error) {
	if !refBodyRe.MatchString(body) {
		return Ref{}, fmt.Errorf("${%s} is not a reference a recipe can use; use config, secret, cred, dep, size or app", body)
	}
	parts := strings.Split(body, ".")
	r := Ref{Kind: parts[0], Path: parts[1:]}
	n, ok := refArity[r.Kind]
	if !ok {
		return Ref{}, fmt.Errorf("${%s} is not a reference a recipe can use; use config, secret, cred, dep, size or app", body)
	}
	if len(r.Path) != n {
		return Ref{}, fmt.Errorf("${%s} has the wrong shape; write %s", body, refShape[r.Kind])
	}
	switch r.Kind {
	case "size":
		if !sizeFields[r.Path[0]] {
			return Ref{}, fmt.Errorf("${%s} does not exist; use ${size.cpu}, ${size.memory} or ${size.storage}", body)
		}
	case "app":
		if !appFields[r.Path[0]] {
			return Ref{}, fmt.Errorf("${%s} does not exist; use ${app.name}, ${app.namespace}, ${app.host} or ${app.url}", body)
		}
	case "login":
		if !loginFields[r.Path[0]] {
			return Ref{}, fmt.Errorf("${%s} does not exist; use ${login.client_id}, ${login.client_secret}, ${login.issuer} or ${login.discovery_url}", body)
		}
	}
	return r, nil
}

var refShape = map[string]string{
	"config": "${config.<name>}",
	"secret": "${secret.<name>}",
	"cred":   "${cred.<need>.<field>}",
	"dep":    "${dep.<alias>.<export>}",
	"size":   "${size.cpu|memory|storage}",
	"app":    "${app.name|namespace|host|url}",
	"boot":   "${boot.<name>}",
	"login":  "${login.client_id|client_secret|issuer|discovery_url}",
}

// refsOf returns the references in s, or the parse error.
func refsOf(s string) ([]Ref, error) {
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

// expand replaces every reference in s using lookup. secret is true when
// any looked-up value was sensitive.
func expand(s string, lookup func(Ref) (val string, sensitive bool, err error)) (out string, secret bool, err error) {
	segs, err := parseValue(s)
	if err != nil {
		return "", false, err
	}
	var b strings.Builder
	for _, sg := range segs {
		if sg.ref == nil {
			b.WriteString(sg.lit)
			continue
		}
		v, sens, err := lookup(*sg.ref)
		if err != nil {
			return "", false, err
		}
		secret = secret || sens
		b.WriteString(v)
	}
	return b.String(), secret, nil
}
