package templates_test

import (
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/hatch-work/hatchyard/internal/recipes"
	"github.com/hatch-work/hatchyard/internal/templates"
)

const meta = "use_when: A shop with a database.\ntags: [shop, database]\n"

func TestUseWhenAndTagsParse(t *testing.T) {
	tp, vs := parse(t, base+meta)
	if vs != nil {
		t.Fatal(vs)
	}
	if tp.UseWhen != "A shop with a database." || !slices.Equal(tp.Tags, []string{"shop", "database"}) {
		t.Fatalf("use_when %q, tags %v", tp.UseWhen, tp.Tags)
	}
}

func TestTagRules(t *testing.T) {
	cases := map[string]string{
		"upper case":  "tags: [Shop]\n",
		"space":       "tags: [\"big shop\"]\n",
		"digit first": "tags: [1shop]\n",
		"too long":    "tags: [" + strings.Repeat("a", 25) + "]\n",
		"twice":       "tags: [shop, shop]\n",
		"too many":    "tags: [a, b, c, d, e, f, g, h, i]\n",
		"long use":    "use_when: " + strings.Repeat("x", templates.MaxUseWhen+1) + "\n",
	}
	for name, add := range cases {
		_, vs := parse(t, base+add)
		if vs == nil {
			t.Errorf("%s: passed", name)
			continue
		}
		if vs[0].Rule != templates.RuleMeta {
			t.Errorf("%s: rule %s, want %s: %v", name, vs[0].Rule, templates.RuleMeta, vs)
		}
	}
	// The limit is in characters, not bytes.
	if _, vs := parse(t, base+"use_when: "+strings.Repeat("é", templates.MaxUseWhen)+"\n"); vs != nil {
		t.Errorf("%d characters refused: %v", templates.MaxUseWhen, vs)
	}
	// A long-enough tag is fine.
	if _, vs := parse(t, base+"tags: ["+strings.Repeat("a", 24)+", a-b, x9]\n"); vs != nil {
		t.Errorf("good tags refused: %v", vs)
	}
}

func TestUseWhenIsRequiredOnlyForShippedTemplates(t *testing.T) {
	fsys := fstest.MapFS{"shop/template.yaml": {Data: []byte(base)}, "shop/starter/Dockerfile": {Data: []byte("FROM scratch\n")}}
	if _, err := templates.Load(fsys, "shop", recipes.BuiltinTypes); err != nil {
		t.Fatalf("a local template without use_when refused: %v", err)
	}
	_, err := templates.LoadShippedTemplate(fsys, "shop", recipes.BuiltinTypes)
	if err == nil || !strings.Contains(err.Error(), "use_when") {
		t.Fatalf("a shipped template without use_when: %v", err)
	}
	if _, err := templates.LoadShipped(fsys, catalog(t), recipes.BuiltinTypes); err == nil || !strings.Contains(err.Error(), "use_when") {
		t.Fatalf("LoadShipped without use_when: %v", err)
	}
	fsys["shop/template.yaml"] = &fstest.MapFile{Data: []byte(base + meta)}
	if _, err := templates.LoadShippedTemplate(fsys, "shop", recipes.BuiltinTypes); err != nil {
		t.Fatal(err)
	}
}

func TestShippedTemplatesSayWhenToUseThem(t *testing.T) {
	all := shipped(t)
	want := map[string]struct {
		title string
		tags  []string
	}{
		"website":          {"Website with a build", []string{"website", "build-step", "blue-green"}},
		"web-app-postgres": {"Web app with a database", []string{"web-app", "database", "build-step", "blue-green"}},
	}
	for name, w := range want {
		tp := all[name]
		if tp == nil {
			t.Fatalf("%s is not shipped", name)
		}
		if tp.Title != w.title || !slices.Equal(tp.Tags, w.tags) || tp.UseWhen == "" {
			t.Errorf("%s: title %q, tags %v, use_when %q", name, tp.Title, tp.Tags, tp.UseWhen)
		}
	}
}
