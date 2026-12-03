package cli

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/hatch-work/hatchyard/internal/bundles"
)

func init() {
	Register(Command{Name: "add", Summary: "Install a tool: add gitea", Run: runAdd})
}

// setFlag collects repeated --set key=value flags.
type setFlag map[string]string

func (s setFlag) String() string { return "" }

func (s setFlag) Set(v string) error {
	k, val, ok := strings.Cut(v, "=")
	if !ok || strings.TrimSpace(k) == "" {
		return errors.New("--set needs key=value, for example: --set admin.email=me@example.com")
	}
	s[strings.TrimSpace(k)] = val
	return nil
}

func runAdd(args []string, io IO) int {
	fs := newFlagSet("add", io)
	var f installFlags
	f.bind(fs)
	set := setFlag{}
	fs.Var(set, "set", "a setting for the tool, as key=value (repeatable)")
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return 2
	}
	if len(pos) != 1 {
		return fail2(io, "add needs the name of one tool, for example: hatchyard add gitea")
	}
	name := pos[0]

	env, err := openInstall(f.dir)
	if err != nil {
		return fail(io, err)
	}
	m, _, err := env.catalog.Get(name)
	if err != nil {
		return fail(io, err)
	}
	ops, err := env.installer(io, true)
	if err != nil {
		return fail(io, fmt.Errorf("%s Check the kubeconfig at %s, then run again: hatchyard add %s", sentence(err), env.cfg.Kubeconfig, name))
	}
	ctx, stop := installContext()
	defer stop()
	if err := env.addAndRecord(ctx, ops, m, env.target(env.savedSet(name, set))); err != nil {
		return fail(io, err)
	}
	for _, h := range hosts(m, env.cfg.Domain) {
		fmt.Fprintf(io.Stdout, "%s is ready at https://%s\n", name, h)
	}
	if scopes := hintScopes(m); len(scopes) > 0 {
		fmt.Fprintf(io.Stdout, "Give an AI access with: hatchyard keys create --name claude --grant %s:%s\n", name, strings.Join(scopes, ","))
	}
	return 0
}

// hintScopes are the scopes to suggest granting: the bundle's scopes other
// than admin, sorted, or admin alone when it has no other.
func hintScopes(m *bundles.Manifest) []string {
	var out []string
	for s := range m.Scopes {
		if s != "admin" {
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		if _, ok := m.Scopes["admin"]; ok {
			out = append(out, "admin")
		}
	}
	sort.Strings(out)
	return out
}
