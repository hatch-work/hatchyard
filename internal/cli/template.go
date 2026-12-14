package cli

import (
	"context"
	"errors"
	"fmt"
	iopkg "io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	bundlesfs "github.com/hatch-work/hatchyard/bundles"
	"github.com/hatch-work/hatchyard/internal/bundles"
	"github.com/hatch-work/hatchyard/internal/recipes"
	"github.com/hatch-work/hatchyard/internal/templates"
	recipesfs "github.com/hatch-work/hatchyard/recipes"
	templatesfs "github.com/hatch-work/hatchyard/templates"
)

func init() {
	Register(Command{Name: "template", Summary: "Stack templates: template check <dir>, template plan <dir|name>, template import <docker-compose.yml>", Run: runTemplate})
}

func runTemplate(args []string, io IO) int {
	if len(args) == 0 {
		return fail2(io, "template needs a verb: check <dir>, plan <dir|name> or import <docker-compose.yml>")
	}
	switch args[0] {
	case "check":
		return templateCheck(args[1:], io)
	case "plan":
		return templatePlan(args[1:], io)
	case "import":
		return templateImport(args[1:], io)
	}
	return fail2(io, fmt.Sprintf("%q is not a template verb; use check, plan or import", args[0]))
}

// templateCatalog is the built-in recipes plus any recipes/<name>/recipe.yaml
// next to the template (an import writes them there). Problems in the local
// recipes are returned, not fatal, so check can show them all.
func templateCatalog(dir string) (map[string]*recipes.Recipe, []string, error) {
	cat, err := recipes.LoadAll(recipesfs.FS, recipes.BuiltinTypes)
	if err != nil {
		return nil, nil, err
	}
	var problems []string
	if dir == "" {
		return cat, nil, nil
	}
	local := filepath.Join(dir, "recipes")
	entries, err := os.ReadDir(local)
	if err != nil {
		return cat, nil, nil
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		file := filepath.Join(local, e.Name(), recipes.FileName)
		data, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		shown := path.Join("recipes", e.Name(), recipes.FileName)
		if _, builtin := cat[e.Name()]; builtin {
			problems = append(problems, fmt.Sprintf("%s:1: recipe-shadow: %s is a built-in recipe; a local recipe may not replace it. Rename the folder and its name, and point the component at the new name", shown, e.Name()))
			continue
		}
		for _, f := range templates.ScanSecrets(data) {
			problems = append(problems, fmt.Sprintf("%s:%d: secret-literal: %s holds what looks like a real credential; use a secret setting or a generated secret", shown, f.Line, f.Where))
		}
		for i, line := range strings.Split(string(data), "\n") {
			if t := strings.TrimSpace(line); !strings.HasPrefix(t, "#") && strings.Contains(t, "TODO") {
				problems = append(problems, fmt.Sprintf("%s:%d: todo: %s", shown, i+1, t))
			}
		}
		r, err := recipes.Parse(path.Join(e.Name(), recipes.FileName), data, recipes.BuiltinTypes)
		var vs recipes.Violations
		switch {
		case errors.As(err, &vs):
			for _, v := range vs {
				problems = append(problems, fmt.Sprintf("%s:%d: %s: %s", shown, v.Line, v.Rule, v.Msg))
			}
		case err != nil:
			return nil, nil, err
		default:
			if _, builtin := cat[r.Name]; builtin {
				problems = append(problems, fmt.Sprintf("%s:1: recipe-shadow: %s is a built-in recipe; a local recipe may not replace it", shown, r.Name))
				continue
			}
			cat[r.Name] = r
		}
	}
	return cat, problems, nil
}

// loadTemplate reads <dir>/template.yaml, or the shipped template of that
// name when no such folder exists.
func loadTemplate(arg string) (*templates.Template, string, error) {
	if st, err := os.Stat(arg); err == nil && st.IsDir() {
		abs, err := filepath.Abs(arg)
		if err != nil {
			return nil, "", err
		}
		t, err := templates.Load(os.DirFS(filepath.Dir(abs)), filepath.Base(abs), recipes.BuiltinTypes)
		return t, abs, err
	}
	if _, err := fs.Stat(templatesfs.FS, path.Join(arg, templates.FileName)); err == nil {
		t, err := templates.LoadShippedTemplate(templatesfs.FS, arg, recipes.BuiltinTypes)
		return t, "", err
	}
	names, _ := fs.Glob(templatesfs.FS, "*/"+templates.FileName)
	for i := range names {
		names[i] = path.Dir(names[i])
	}
	return nil, "", fmt.Errorf("%s is neither a folder with a template.yaml nor a shipped template (%s)", arg, strings.Join(names, ", "))
}

func printViolations(io IO, err error) bool {
	var vs templates.Violations
	if errors.As(err, &vs) {
		for _, v := range vs {
			fmt.Fprintln(io.Stdout, v.Error())
		}
		return true
	}
	return false
}

func templateCheck(args []string, io IO) int {
	fset := newFlagSet("template check", io)
	pos, err := parseInterspersed(fset, args)
	if err != nil {
		return 2
	}
	if len(pos) != 1 {
		return fail2(io, "template check takes one folder, the one holding template.yaml: hatchyard template check ./my-project")
	}
	t, dir, err := loadTemplate(pos[0])
	if printViolations(io, err) {
		fmt.Fprintf(io.Stderr, "hatchyard: %s is not a valid template yet\n", pos[0])
		return 1
	}
	if err != nil {
		return fail(io, err)
	}
	cat, problems, err := templateCatalog(dir)
	if err != nil {
		return fail(io, err)
	}
	for _, p := range problems {
		fmt.Fprintln(io.Stdout, p)
	}
	vs := templates.CheckCatalog(t, cat)
	for _, v := range vs {
		fmt.Fprintln(io.Stdout, v.Error())
	}
	if n := len(problems) + len(vs); n > 0 {
		fmt.Fprintf(io.Stderr, "hatchyard: %d problem(s) in %s\n", n, pos[0])
		return 1
	}
	fmt.Fprintf(io.Stdout, "%s is a valid template: %d component(s), runs on %s.\n", t.Name, len(t.Components), strings.Join(t.NeedsPlatform, ", "))
	return 0
}

func templatePlan(args []string, io IO) int {
	fset := newFlagSet("template plan", io)
	name := fset.String("name", "", "the install's name (default: the template's name)")
	domain := fset.String("domain", "example.com", "the stack's domain")
	var installed, vault, takenApps, takenHosts, takenRepos stringList
	fset.Var(&takenApps, "taken-app", "an app or install already on the stack; repeat for more")
	fset.Var(&takenHosts, "taken-host", "a host the stack already serves; repeat for more")
	fset.Var(&takenRepos, "taken-repo", "a repository already in the yard organisation; repeat for more")
	fset.Var(&installed, "installed", "a building block already on the stack; repeat for more")
	fset.Var(&vault, "vault", "a credential type the team's vault holds; repeat for more")
	pos, err := parseInterspersed(fset, args)
	if err != nil {
		return 2
	}
	if len(pos) != 1 {
		return fail2(io, "template plan takes one folder or shipped template: hatchyard template plan website --name acme --domain acme.example")
	}
	t, dir, err := loadTemplate(pos[0])
	if printViolations(io, err) {
		return fail(io, fmt.Errorf("the template has problems; run: hatchyard template check %s", pos[0]))
	}
	if err != nil {
		return fail(io, err)
	}
	cat, problems, err := templateCatalog(dir)
	if err != nil {
		return fail(io, err)
	}
	if len(problems) > 0 {
		return fail(io, fmt.Errorf("its recipes have problems; run: hatchyard template check %s", pos[0]))
	}
	if *name == "" {
		*name = t.Name
	}
	var avail []string
	entries, _ := fs.ReadDir(bundlesfs.FS, ".")
	for _, e := range entries {
		if e.IsDir() {
			avail = append(avail, e.Name())
		}
	}
	// Each missing piece brings what its bundle requires, before it.
	requires := map[string][]string{}
	if bc, err := bundles.NewCatalog(bundlesfs.FS); err == nil {
		for _, n := range bc.Names() {
			if m, _, err := bc.Get(n); err == nil {
				requires[n] = m.Requires
			}
		}
	}
	// A plan to read, never run: a port the team's code gives is shown as 0.
	p, err := t.Plan(templates.PlanInput{Name: *name, Domain: *domain, Installed: installed, Available: avail, Requires: requires, Catalog: cat, Vault: vault, Preview: true,
		Taken: templates.Taken{Apps: takenApps, Hosts: takenHosts, Repos: takenRepos}})
	if printViolations(io, err) {
		return 1
	}
	if err != nil {
		return fail(io, err)
	}
	if t.AppStack() {
		fmt.Fprintf(io.Stdout, "Installing app stack %s as %s, each app on its own:\n\n", t.Name, p.Name)
	} else {
		fmt.Fprintf(io.Stdout, "Installing template %s as %s in namespace %s:\n\n", t.Name, p.Name, p.Namespace)
	}
	for i, s := range p.Steps {
		fmt.Fprintf(io.Stdout, "%2d. %s\n", i+1, s.Title)
		if s.Blocked != "" {
			fmt.Fprintf(io.Stdout, "    waiting: %s\n", s.Blocked)
		}
		if s.Repo != nil {
			files := make([]string, 0, len(s.Repo.Files))
			for f := range s.Repo.Files {
				files = append(files, f)
			}
			sort.Strings(files)
			fmt.Fprintf(io.Stdout, "    adds %s\n", strings.Join(files, ", "))
		}
		if a := s.App; a != nil {
			fmt.Fprintf(io.Stdout, "    %s: recipe %s, size %s, as the app %s\n", a.Component, a.Recipe, a.Size, a.App)
		}
		if c := s.Components; c != nil {
			for _, a := range c.Apps {
				fmt.Fprintf(io.Stdout, "    %s: recipe %s, size %s, as %s\n", a.Component, a.Recipe, a.Size, a.App)
			}
			for _, e := range c.Env {
				vars := make([]string, 0, len(e.Env)+len(e.Creds))
				for k := range e.Env {
					vars = append(vars, k)
				}
				for k := range e.Creds {
					vars = append(vars, k)
				}
				sort.Strings(vars)
				fmt.Fprintf(io.Stdout, "    %s reads Secret %s: %s\n", e.Component, e.Secret, strings.Join(vars, ", "))
			}
		}
	}
	for _, n := range p.Notes {
		fmt.Fprintf(io.Stdout, "Note: %s\n", n)
	}
	fmt.Fprintf(io.Stdout, "\nThen: %s\n", p.Done)
	if len(p.Tools) > 0 {
		fmt.Fprintf(io.Stdout, "The AI gets the %s tools.\n", strings.Join(p.Tools, ", "))
	}
	return 0
}

func templateImport(args []string, io IO) int {
	fset := newFlagSet("template import", io)
	name := fset.String("name", "", "the template's name (default: the compose file's folder)")
	out := fset.String("o", "", "the folder to write template.yaml and recipes/ into (default: the compose file's folder)")
	offline := fset.Bool("offline", false, "do not ask registries for image digests; leave TODO markers")
	force := fset.Bool("force", false, "replace an existing template.yaml")
	pos, err := parseInterspersed(fset, args)
	if err != nil {
		return 2
	}
	if len(pos) != 1 {
		return fail2(io, "template import takes one compose file: hatchyard template import ./docker-compose.yml")
	}
	f, err := os.Open(pos[0])
	if err != nil {
		return fail(io, err)
	}
	data, err := iopkg.ReadAll(iopkg.LimitReader(f, maxCompose+1))
	f.Close()
	if err != nil {
		return fail(io, err)
	}
	if len(data) > maxCompose {
		return fail(io, fmt.Errorf("%s is larger than %d bytes; that is not a compose file this importer reads", pos[0], maxCompose))
	}
	abs, err := filepath.Abs(pos[0])
	if err != nil {
		return fail(io, err)
	}
	dir := *out
	if dir == "" {
		dir = filepath.Dir(abs)
	}
	if *name == "" {
		*name = sanitizeName(filepath.Base(filepath.Dir(abs)))
	}
	target := filepath.Join(dir, templates.FileName)
	if _, err := os.Stat(target); err == nil && !*force {
		return fail(io, fmt.Errorf("%s already exists; pass --force to replace it", target))
	}
	cat, err := recipes.LoadAll(recipesfs.FS, recipes.BuiltinTypes)
	if err != nil {
		return fail(io, err)
	}
	in := templates.ImportInput{Name: *name, File: filepath.Base(pos[0]), Compose: data, Catalog: cat}
	if !*offline {
		in.Resolve = templates.Registry{}.Resolve
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	res, err := templates.Import(ctx, in)
	if err != nil {
		return fail(io, err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fail(io, err)
	}
	if err := os.WriteFile(target, res.Template, 0o644); err != nil {
		return fail(io, err)
	}
	fmt.Fprintf(io.Stdout, "Wrote %s\n", target)
	for _, n := range sortedRecipeNames(res.Recipes) {
		rdir := filepath.Join(dir, "recipes", n)
		if err := os.MkdirAll(rdir, 0o755); err != nil {
			return fail(io, err)
		}
		f := filepath.Join(rdir, recipes.FileName)
		if _, err := os.Stat(f); err == nil && !*force {
			fmt.Fprintf(io.Stdout, "Kept %s (it exists; --force replaces it)\n", f)
			continue
		}
		if err := os.WriteFile(f, res.Recipes[n], 0o644); err != nil {
			return fail(io, err)
		}
		fmt.Fprintf(io.Stdout, "Wrote %s\n", f)
	}
	if len(res.Notes) > 0 {
		fmt.Fprintln(io.Stdout, "\nWhat to look at:")
		for _, n := range res.Notes {
			fmt.Fprintf(io.Stdout, "- %s\n", n)
		}
	}
	fmt.Fprintf(io.Stdout, "\nNext: hatchyard template check %s\n", dir)
	return 0
}

// maxCompose caps the compose file the importer reads.
const maxCompose = 1 << 20

func sortedRecipeNames(m map[string][]byte) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// sanitizeName turns a folder name into a template name.
func sanitizeName(s string) string {
	s = strings.ToLower(s)
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		default:
			b.WriteRune('-')
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" || out[0] < 'a' || out[0] > 'z' {
		out = "imported"
	}
	if len(out) > 30 {
		out = strings.TrimRight(out[:30], "-")
	}
	return out
}
