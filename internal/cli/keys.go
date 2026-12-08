package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

func init() {
	Register(Command{Name: "keys", Summary: "Manage client keys: keys create --name claude --grant gitea:read,write", Run: runKeys})
}

// grantList collects --grant flags; each may hold several comma-separated grants.
type grantList []string

func (g *grantList) String() string { return strings.Join(*g, ",") }
func (g *grantList) Set(v string) error {
	for _, part := range strings.Split(v, ",") {
		if p := strings.TrimSpace(part); p != "" {
			*g = append(*g, p)
		}
	}
	return nil
}

func runKeys(args []string, io IO) int {
	if len(args) == 0 {
		return fail2(io, "keys needs a subcommand: create, list or revoke")
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "create":
		return keysCreate(rest, io)
	case "list":
		return keysList(rest, io)
	case "revoke":
		return keysRevoke(rest, io)
	}
	return fail2(io, fmt.Sprintf("%q is not a keys subcommand; use create, list or revoke", sub))
}

func fail2(io IO, msg string) int {
	fmt.Fprintln(io.Stderr, "hatchyard: "+msg)
	return 2
}

func keysCreate(args []string, io IO) int {
	fs := newFlagSet("keys create", io)
	var gf gatewayFlags
	gf.bind(fs)
	name := fs.String("name", "", "a short name for who gets this key, e.g. claude")
	var grants grantList
	fs.Var(&grants, "grant", "<building block>:<scope>, repeatable or comma-separated, e.g. gitea:read,write")
	claudeCode := fs.Bool("claude-code", false, "hand the key straight to Claude Code on this machine (runs claude mcp add); the key is never shown")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *name == "" {
		return fail2(io, "keys create needs --name")
	}
	c, err := gf.client()
	if err != nil {
		return fail(io, err)
	}
	// "gitea:read,write" means gitea:read and gitea:write.
	expanded := expandGrants(grants)
	plain, key, err := c.CreateKey(context.Background(), *name, expanded)
	if err != nil {
		return fail(io, err)
	}
	if *claudeCode {
		// Claude Code keeps the key in its own settings; nobody reads it off a screen.
		if err := runCommand("claude", "mcp", "add", "--transport", "http", "hatchyard", strings.TrimRight(gf.url, "/")+"/mcp", "--header", "Authorization: Bearer "+plain); err != nil {
			return fail(io, fmt.Errorf("the key was made but Claude Code could not be told about it (is the claude command installed?): %v; revoke it with: hatchyard keys revoke %s", err, key.Name))
		}
		plain = ""
		fmt.Fprintf(io.Stdout, "Claude Code now has a key named %s for this gateway (grants: %s). Start a new Claude Code session and it will see the tools.\n", key.Name, strings.Join(key.Grants, ", "))
		return 0
	}
	fmt.Fprintf(io.Stdout, "Your new key for %s (shown once, store it safely): %s\n", key.Name, plain)
	fmt.Fprintf(io.Stdout, "Grants: %s\n", strings.Join(key.Grants, ", "))
	return 0
}

// expandGrants turns "gitea:read,write" (already split on commas by grantList
// into "gitea:read" and "write") back into fully qualified grants: a bare
// scope takes the bundle of the grant before it.
func expandGrants(in []string) []string {
	var out []string
	lastBundle := ""
	for _, g := range in {
		if strings.Contains(g, ":") || g == gateway.OperatorGrant || g == gateway.ObserverGrant {
			out = append(out, g)
			lastBundle, _, _ = strings.Cut(g, ":")
			continue
		}
		if lastBundle != "" {
			out = append(out, lastBundle+":"+g)
		} else {
			out = append(out, g) // the gateway will explain what is wrong with it
		}
	}
	return out
}

func keysList(args []string, io IO) int {
	fs := newFlagSet("keys list", io)
	var gf gatewayFlags
	gf.bind(fs)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	c, err := gf.client()
	if err != nil {
		return fail(io, err)
	}
	keys, err := c.ListKeys(context.Background())
	if err != nil {
		return fail(io, err)
	}
	rows := make([][]string, 0, len(keys))
	for _, k := range keys {
		state := "active"
		if k.Revoked {
			state = "revoked"
		}
		rows = append(rows, []string{k.Name, strings.Join(k.Grants, ","), when(k.CreatedAt), when(k.LastUsedAt), state})
	}
	table(io.Stdout, []string{"NAME", "GRANTS", "CREATED", "LAST USED", "STATE"}, rows)
	return 0
}

func keysRevoke(args []string, io IO) int {
	fs := newFlagSet("keys revoke", io)
	var gf gatewayFlags
	gf.bind(fs)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		return fail2(io, "keys revoke needs the key's name")
	}
	c, err := gf.client()
	if err != nil {
		return fail(io, err)
	}
	if err := c.RevokeKey(context.Background(), fs.Arg(0)); err != nil {
		return fail(io, errors.New(err.Error()))
	}
	fmt.Fprintf(io.Stdout, "The key %s is revoked. Calls with it are refused from now on.\n", fs.Arg(0))
	return 0
}
