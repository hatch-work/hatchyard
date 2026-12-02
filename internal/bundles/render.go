package bundles

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"text/template"

	"gopkg.in/yaml.v3"
)

// Data is what a bundle template is filled in with.
type Data struct {
	Domain, Host, Email string
	Set                 map[string]string
	Secrets             func(name string) (string, error)
}

var setKeyRe = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_.-]*$`)

// view is the value templates run against. It exposes Data through
// .Domain, .Host, .Email, .Secret and .Set.
type view struct {
	Domain, Host, Email string
	set                 map[string]string
	secrets             func(string) (string, error)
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
	v := view{Domain: d.Domain, Host: d.Host, Email: d.Email, set: d.Set, secrets: d.Secrets}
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
