package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/hatch-work/hatchyard/internal/engine/generate"
	"github.com/hatch-work/hatchyard/internal/recipes"
)

func init() {
	Register(Command{Name: "recipe", Summary: "Check a recipe or print what it installs: recipe check <dir>, recipe render <dir>", Run: runRecipe})
}

func runRecipe(args []string, io IO) int {
	if len(args) == 0 {
		return fail2(io, "recipe needs a verb: check <dir> or render <dir>")
	}
	switch args[0] {
	case "check":
		return recipeCheck(args[1:], io)
	case "render":
		return recipeRender(args[1:], io)
	}
	return fail2(io, fmt.Sprintf("%q is not a recipe verb; use check or render", args[0]))
}

// loadRecipeDir reads <dir>/recipe.yaml. Violations name the file as
// <folder>/recipe.yaml so the name-matches-folder rule applies.
func loadRecipeDir(dir string) (*recipes.Recipe, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	return recipes.LoadWith(os.DirFS(filepath.Dir(abs)), filepath.Base(abs), recipes.BuiltinTypes)
}

func recipeCheck(args []string, io IO) int {
	fs := newFlagSet("recipe check", io)
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return 2
	}
	if len(pos) != 1 {
		return fail2(io, "recipe check takes one folder, the one holding recipe.yaml: hatchyard recipe check ./my-app")
	}
	r, err := loadRecipeDir(pos[0])
	var vs recipes.Violations
	if errors.As(err, &vs) {
		for _, v := range vs {
			fmt.Fprintln(io.Stdout, v.Error())
		}
		fmt.Fprintf(io.Stderr, "hatchyard: %d problem(s) in %s\n", len(vs), pos[0])
		return 1
	}
	if err != nil {
		return fail(io, err)
	}
	fmt.Fprintf(io.Stdout, "%s %s (revision %d) is a valid recipe.\n", r.Name, r.Version, r.Revision)
	if r.RunsAsRoot() {
		fmt.Fprintln(io.Stdout, "Note: it runs as root (run.user: 0). The marketplace card says so, and it cannot be verified.")
	}
	if len(r.Requires) > 0 {
		var names []string
		for _, q := range r.Requires {
			names = append(names, q.Recipe)
		}
		fmt.Fprintf(io.Stdout, "It requires %s; the registry checks those recipes exist and match.\n", strings.Join(names, ", "))
	}
	return 0
}

// stringList collects a repeated flag.
type stringList []string

func (s *stringList) String() string { return strings.Join(*s, ",") }

func (s *stringList) Set(v string) error {
	*s = append(*s, v)
	return nil
}

// setList collects --set key=value flags.
type setList map[string]string

func (s setList) String() string { return "" }

func (s setList) Set(v string) error {
	k, val, ok := strings.Cut(v, "=")
	if !ok || k == "" {
		return fmt.Errorf("--set needs key=value, got %q", v)
	}
	s[k] = val
	return nil
}

func recipeRender(args []string, io IO) int {
	fs := newFlagSet("recipe render", io)
	name := fs.String("name", "", "the app's name (default: the recipe's name)")
	ns := fs.String("namespace", "", "the namespace (default: the app's name)")
	domain := fs.String("domain", "example.com", "the stack's domain; public ports get <prefix>.<domain>")
	size := fs.String("size", "small", "small, medium or large")
	sets := setList{}
	fs.Var(sets, "set", "a config value, key=value; repeat for more")
	var nodeIPs stringList
	fs.Var(&nodeIPs, "node-ip", "a public address of the node, blocked for the app's egress; repeat for IPv4 and IPv6")
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return 2
	}
	if len(pos) != 1 {
		return fail2(io, "recipe render takes one folder: hatchyard recipe render ./my-app --name x --domain example.com")
	}
	r, err := loadRecipeDir(pos[0])
	var vs recipes.Violations
	if errors.As(err, &vs) {
		for _, v := range vs {
			fmt.Fprintln(io.Stderr, v.Error())
		}
		return fail(io, fmt.Errorf("the recipe has %d problem(s); run: hatchyard recipe check %s", len(vs), pos[0]))
	}
	if err != nil {
		return fail(io, err)
	}
	in := recipes.Inputs{App: *name, Namespace: *ns, Domain: *domain, Size: *size, Config: sets, InstallID: "render"}
	if in.App == "" {
		in.App = r.Name
	}
	if in.Namespace == "" {
		in.Namespace = in.App
	}
	// Placeholders stand in for what the engine supplies at install.
	in.Secrets = map[string]string{}
	for _, s := range r.Secrets {
		in.Secrets[s.Name] = "<generated " + s.Name + ">"
	}
	in.Creds = map[string]map[string]string{}
	for _, n := range r.Needs {
		fields, _ := recipes.BuiltinTypes.Fields(n.Type)
		vals := map[string]string{}
		for _, f := range fields {
			vals[f] = "<" + n.Type + " " + f + ">"
		}
		in.Creds[n.As] = vals
	}
	in.Deps = map[string]map[string]recipes.Export{}
	used := r.DepExports()
	for _, q := range r.Requires {
		exp := map[string]recipes.Export{}
		for _, e := range used[q.As] {
			exp[e] = recipes.Export{Value: "<" + q.Recipe + " " + e + ">", Secret: true}
		}
		in.Deps[q.As] = exp
	}
	if r.Source.Build != nil {
		in.Image = "registry.local/" + in.App + "@sha256:" + strings.Repeat("0", 64)
	}
	res, err := recipes.Resolve(r, in)
	if err != nil {
		return fail(io, err)
	}
	objs, err := generate.Generate(res, generate.App{NodeIPs: nodeIPs})
	if err != nil {
		return fail(io, err)
	}
	b, err := generate.YAML(objs)
	if err != nil {
		return fail(io, err)
	}
	fmt.Fprintf(io.Stdout, "# %s %s as app %s, size %s. Values in <angle brackets> are placeholders.\n", r.Name, r.Version, in.App, in.Size)
	if len(r.Requires) > 0 {
		var deps []string
		for _, q := range r.Requires {
			deps = append(deps, q.Recipe+" (as "+q.As+")")
		}
		sort.Strings(deps)
		fmt.Fprintf(io.Stdout, "# Installed with it, as their own apps: %s.\n", strings.Join(deps, ", "))
	}
	io.Stdout.Write(b)
	return 0
}
