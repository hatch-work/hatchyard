// Package credtypes is the catalog of credential types the console's vault
// knows: what fields a GitHub token, an SMTP server or an AWS access key has,
// which of them are secret, and what a valid value looks like. Each type is a
// YAML file in this directory, embedded in the binary. Apps declare the types
// they need; the vault fills them in.
package credtypes

import (
	"bytes"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

//go:embed *.yaml
var builtin embed.FS

// MaxValueLen is the longest value any field takes, in bytes.
const MaxValueLen = 4096

// MaxNoteLen is the longest note a type may have, in characters.
const MaxNoteLen = 400

// Field is one value a credential holds.
type Field struct {
	Name    string `yaml:"name"`
	Title   string `yaml:"title"`
	Secret  bool   `yaml:"secret"`
	Pattern string `yaml:"pattern"`

	re *regexp.Regexp
}

// Type is one kind of credential, such as github.token.
type Type struct {
	Name  string `yaml:"name"`
	Title string `yaml:"title"`
	Help  string `yaml:"help"`
	// Note is one optional line the form shows under the fields: where
	// the person makes the key and what to give the other side, such as
	// the address a network sends them back to after they sign in.
	Note   string  `yaml:"note"`
	Fields []Field `yaml:"fields"`
}

// Registry holds every known type by name.
type Registry struct {
	types map[string]*Type
	names []string
}

var (
	typeName  = regexp.MustCompile(`^[a-z][a-z0-9]*(\.[a-z][a-z0-9_]*)*$`)
	fieldName = regexp.MustCompile(`^[a-z][a-z0-9_]{0,39}$`)
)

// Builtin loads the types shipped with this binary.
func Builtin() (*Registry, error) { return Load(builtin) }

// Load reads every *.yaml file at the top of fsys and checks it. A file must
// be named after its type (github.token.yaml holds github.token).
func Load(fsys fs.FS) (*Registry, error) {
	files, err := fs.Glob(fsys, "*.yaml")
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, errors.New("no credential types found")
	}
	r := &Registry{types: map[string]*Type{}}
	for _, f := range files {
		raw, err := fs.ReadFile(fsys, f)
		if err != nil {
			return nil, err
		}
		t, err := parse(raw)
		if err != nil {
			return nil, fmt.Errorf("credential type %s: %w", f, err)
		}
		if want := strings.TrimSuffix(path.Base(f), ".yaml"); t.Name != want {
			return nil, fmt.Errorf("credential type %s: the file must be named after its type (%s.yaml)", f, t.Name)
		}
		if _, dup := r.types[t.Name]; dup {
			return nil, fmt.Errorf("credential type %s is defined twice", t.Name)
		}
		r.types[t.Name] = t
		r.names = append(r.names, t.Name)
	}
	sort.Strings(r.names)
	return r, nil
}

func parse(raw []byte) (*Type, error) {
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	var t Type
	if err := dec.Decode(&t); err != nil {
		return nil, err
	}
	if !typeName.MatchString(t.Name) || len(t.Name) > 64 {
		return nil, fmt.Errorf("name %q must be lower case words joined by dots, such as github.token", t.Name)
	}
	if strings.TrimSpace(t.Title) == "" {
		return nil, errors.New("title is missing")
	}
	u, err := url.Parse(t.Help)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return nil, errors.New("help must be an https address")
	}
	if utf8.RuneCountInString(t.Note) > MaxNoteLen || strings.ContainsAny(t.Note, "\r\n\t") || strings.TrimSpace(t.Note) != t.Note {
		return nil, fmt.Errorf("note must be one line of at most %d characters, with no space at either end", MaxNoteLen)
	}
	if len(t.Fields) == 0 {
		return nil, errors.New("a type needs at least one field")
	}
	seen := map[string]bool{}
	secrets := 0
	for i := range t.Fields {
		f := &t.Fields[i]
		if !fieldName.MatchString(f.Name) {
			return nil, fmt.Errorf("field name %q must be lower case letters, digits and _", f.Name)
		}
		if seen[f.Name] {
			return nil, fmt.Errorf("field %s is listed twice", f.Name)
		}
		seen[f.Name] = true
		if strings.TrimSpace(f.Title) == "" {
			return nil, fmt.Errorf("field %s has no title", f.Name)
		}
		if f.Pattern != "" {
			if !strings.HasPrefix(f.Pattern, "^") || !strings.HasSuffix(f.Pattern, "$") {
				return nil, fmt.Errorf("field %s: the pattern must match the whole value (start with ^ and end with $)", f.Name)
			}
			re, err := regexp.Compile(f.Pattern)
			if err != nil {
				return nil, fmt.Errorf("field %s: the pattern does not compile: %w", f.Name, err)
			}
			f.re = re
		}
		if f.Secret {
			secrets++
		}
	}
	if secrets == 0 {
		return nil, errors.New("a type needs at least one secret field")
	}
	return &t, nil
}

// Get returns a type by name.
func (r *Registry) Get(name string) (*Type, bool) {
	t, ok := r.types[name]
	return t, ok
}

// All returns every type, by name.
func (r *Registry) All() []*Type {
	out := make([]*Type, 0, len(r.names))
	for _, n := range r.names {
		out = append(out, r.types[n])
	}
	return out
}

// Field returns one of the type's fields by name.
func (t *Type) Field(name string) (*Field, bool) {
	for i := range t.Fields {
		if t.Fields[i].Name == name {
			return &t.Fields[i], true
		}
	}
	return nil, false
}

// Check reports whether v is an acceptable value for the field. The error
// never repeats the value.
func (f *Field) Check(v string) error {
	if v == "" {
		return fmt.Errorf("%s is missing", f.Title)
	}
	if len(v) > MaxValueLen {
		return fmt.Errorf("%s is too long", f.Title)
	}
	if strings.ContainsAny(v, "\x00\r\n") {
		return fmt.Errorf("%s must be on one line", f.Title)
	}
	if f.re != nil && !f.re.MatchString(v) {
		return fmt.Errorf("%s does not look right", f.Title)
	}
	return nil
}

// Check checks a full set of values: every field present and valid, and no
// field the type does not have.
func (t *Type) Check(values map[string]string) error {
	for k := range values {
		if _, ok := t.Field(k); !ok {
			return fmt.Errorf("%s has no field %q", t.Title, k)
		}
	}
	for i := range t.Fields {
		if err := t.Fields[i].Check(values[t.Fields[i].Name]); err != nil {
			return err
		}
	}
	return nil
}
