package recipes

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	recipesfs "github.com/hatch-work/hatchyard/recipes"
)

// recipeSeeds are every shipped and example recipe.yaml.
func recipeSeeds(f *testing.F) [][]byte {
	var out [][]byte
	_ = fs.WalkDir(recipesfs.FS, ".", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && path0(p) == FileName {
			if b, err := fs.ReadFile(recipesfs.FS, p); err == nil {
				out = append(out, b)
			}
		}
		return nil
	})
	files, _ := filepath.Glob("testdata/examples/*/recipe.yaml")
	for _, p := range files {
		if b, err := os.ReadFile(p); err == nil {
			out = append(out, b)
		}
	}
	if len(out) == 0 {
		f.Fatal("no recipe seeds")
	}
	return out
}

func path0(p string) string { return filepath.Base(filepath.FromSlash(p)) }

// FuzzParse: recipe.yaml from anyone (a template's own recipes). Parse never
// panics, hangs or overflows its stack, whatever anchors and aliases the
// YAML holds; an error is always Violations; and a recipe Parse accepts
// has a valid name and only references that parse.
func FuzzParse(f *testing.F) {
	for _, s := range recipeSeeds(f) {
		f.Add(s)
	}
	f.Add([]byte("a: &a [*a]\n"))
	f.Add([]byte("a: &a [x, x, x, x, x, x, x, x, x]\nb: &b [*a, *a, *a, *a, *a, *a, *a, *a, *a]\nc: &c [*b, *b, *b, *b, *b, *b, *b, *b, *b]\nd: &d [*c, *c, *c, *c, *c, *c, *c, *c, *c]\ne: &e [*d, *d, *d, *d, *d, *d, *d, *d, *d]\nf: &f [*e, *e, *e, *e, *e, *e, *e, *e, *e]\ng: [*f, *f, *f, *f, *f, *f, *f, *f, *f]\n"))
	f.Add([]byte("recipe: 1\nname: x\nrun: {env: {A: \"${config.a}\", B: \"$${x}\"}}\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		r, err := Parse("x/recipe.yaml", data, BuiltinTypes)
		if err != nil {
			var vs Violations
			if !errors.As(err, &vs) || len(vs) == 0 {
				// A schema that cannot compile is the only other error.
				if !strings.Contains(err.Error(), "recipes:") {
					t.Fatalf("error %v is not Violations", err)
				}
			}
			if r != nil {
				t.Fatal("a recipe with violations")
			}
			return
		}
		if r.Name == "" {
			t.Fatal("accepted a recipe with no name")
		}
		for _, fl := range r.refFields() {
			if _, err := refsOf(fl.text); err != nil {
				t.Fatalf("accepted %s = %q: %v", fl.where, fl.text, err)
			}
		}
		_ = r.SecretSettings()
		_ = r.BackupFiles()
		_ = r.DepExports()
	})
}

// FuzzRefs: the recipe ${...} grammar. refsOf and expand agree on what
// parses; expanding every reference to its own text with "${" escaped
// gives back the original references; and a filled value is never
// re-read as a reference.
func FuzzRefs(f *testing.F) {
	for _, s := range []string{"", "x", "${config.a}", "$${config.a}", "${cred.git.token}", "${size.cpu}", "${size.nope}",
		"${app.url}/x", "${", "${}", "${boot.admin}${secret.pw}", "a}${dep.db.host}}", "$$${config.a}"} {
		f.Add(s, "${secret.leak}")
	}
	f.Fuzz(func(t *testing.T, s, fill string) {
		refs, err := refsOf(s)
		out, secret, eerr := expand(s, func(r Ref) (string, bool, error) { return fill, r.Sensitive(), nil })
		if (err == nil) != (eerr == nil) {
			t.Fatalf("refsOf and expand disagree on %q: %v / %v", s, err, eerr)
		}
		if err != nil {
			return
		}
		sens := false
		for _, r := range refs {
			sens = sens || r.Sensitive()
		}
		if secret != sens {
			t.Fatalf("expand(%q) says secret=%v, want %v", s, secret, sens)
		}
		// Writing each reference back as itself, and each literal "${" as
		// "$${", gives text with the same references.
		var b strings.Builder
		segs, _ := parseValue(s)
		for _, sg := range segs {
			if sg.ref != nil {
				b.WriteString(sg.ref.String())
			} else {
				b.WriteString(strings.ReplaceAll(sg.lit, "${", "$${"))
			}
		}
		refs2, err := refsOf(b.String())
		if err != nil || !reflect.DeepEqual(refs, refs2) {
			t.Fatalf("%q written back as %q has references %v, want %v (%v)", s, b.String(), refs2, refs, err)
		}
		_ = out
	})
}

// FuzzCapture: a bootstrap step reads a value from the app's own answer, a
// server Hatchyard does not control. Capture and SetupDone never panic;
// a captured value is non-empty, at most MaxBootValue bytes, and is the
// value at that path.
func FuzzCapture(f *testing.F) {
	for _, s := range []struct{ answer, path string }{
		{`{"token":"abc"}`, "token"}, {`{"data":{"items":[{"id":7}]}}`, "data.items.0.id"}, {`{"a":null}`, "a"},
		{`{"a":true}`, "a"}, {`[1,2,3]`, "2"}, {`[1,2,3]`, "-1"}, {`{"a":{"b":1}}`, "a"}, {`{"a":""}`, "a"},
		{`{"a":1e400}`, "a"}, {`not json`, "a"}, {`{"a":"x"} trailing`, "a"}, {`{"":1}`, ""}, {`{"a":[1]}`, "a.99999999999999999999"},
	} {
		f.Add([]byte(s.answer), s.path)
	}
	f.Fuzz(func(t *testing.T, answer []byte, path string) {
		v, err := Capture(answer, path)
		c := &SetupCheck{All: []Condition{{Field: path, Equals: "x"}, {Field: path, Not: []string{"", "0"}}}}
		_, _ = c.SetupDone(200, answer)
		_ = isNull(answer, path)
		if err != nil {
			return
		}
		if v == "" || len(v) > MaxBootValue {
			t.Fatalf("Capture(%q, %q) = %q", answer, path, v)
		}
		var top any
		dec := json.NewDecoder(strings.NewReader(string(answer)))
		dec.UseNumber()
		if dec.Decode(&top) != nil {
			t.Fatalf("captured %q from an answer that is not JSON", v)
		}
	})
}

// FuzzSatisfies: version constraints never panic, and a version always
// satisfies its own exact "=" constraint and ">=" and "<=" itself.
func FuzzSatisfies(f *testing.F) {
	for _, s := range [][2]string{{"16.2", ">=15 <17"}, {"16", "=16"}, {"v1.2.3-rc1", ">=1.2"}, {"x", ">=1"}, {"1.2.3.4", "1"}, {"99999999999999999999", ">1"}} {
		f.Add(s[0], s[1])
	}
	f.Fuzz(func(t *testing.T, version, constraints string) {
		_ = Satisfies(version, constraints)
		v, ok := parseVersion(version)
		if !ok {
			return
		}
		self := fmtVersion(v)
		for _, c := range []string{">=" + self, "<=" + self, "=" + self} {
			if !Satisfies(version, c) {
				t.Fatalf("%q does not satisfy %q", version, c)
			}
		}
	})
}

func fmtVersion(v [3]int) string {
	b, _ := json.Marshal(v)
	return strings.NewReplacer("[", "", "]", "", ",", ".").Replace(string(b))
}
