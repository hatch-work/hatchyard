package cli

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/tools/openapi"
)

func init() {
	Register(Command{Name: "connect", Summary: "Connect a tool you already run: connect gitea --url https://git.example.com, or any OpenAPI tool with --openapi and --base", Run: runConnect})
}

var bundleNamePattern = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)

// scopeList collects --scope name=op1,op2 flags.
type scopeList map[string][]string

func (s scopeList) String() string { return "" }
func (s scopeList) Set(v string) error {
	name, ops, ok := strings.Cut(v, "=")
	if !ok || name == "" {
		return fmt.Errorf("--scope must look like read=op1,op2")
	}
	for _, op := range strings.Split(ops, ",") {
		if op = strings.TrimSpace(op); op != "" {
			s[name] = append(s[name], op)
		}
	}
	return nil
}

// runConnect registers a tool that already exists somewhere as a bundle of the
// gateway, without installing anything. For a Gitea, --url is enough: Hatchyard
// makes its own user and token there (see connect_gitea.go). For any other
// tool with an OpenAPI or Swagger document, --openapi and --base describe it
// and the token goes in separately with `secrets set`, never on this command line.
func runConnect(args []string, io IO) int {
	fs := newFlagSet("connect", io)
	var gf gatewayFlags
	gf.bind(fs)
	giteaURL := fs.String("url", "", "for connect gitea: the Gitea's address; Hatchyard makes its own user and token there")
	specURL := fs.String("openapi", "", "where the tool publishes its OpenAPI or Swagger document (https://.../swagger.v1.json)")
	base := fs.String("base", "", "the API's base URL the tools call (https://.../api/v1)")
	authHeader := fs.String("auth-header", "Authorization", "the header that carries the token")
	authPrefix := fs.String("auth-prefix", "token ", "what comes before the token in that header (Gitea: \"token \", most others: \"Bearer \")")
	secretName := fs.String("secret", "api-token", "the building block's secret holding the token; set it with: hatchyard secrets set <name> <secret>")
	include := fs.String("include", "", "comma-separated operationIds to expose as tools; nothing else is exposed")
	scopes := scopeList{}
	fs.Var(&scopes, "scope", "name=op1,op2: a scope and the operations it covers; repeatable. Default: read = GET operations, write = the rest")
	// The bundle name comes first, before the flags: connect gitea --url ...
	name := ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		name, args = args[0], args[1:]
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if name == "" && fs.NArg() == 1 {
		name = fs.Arg(0)
	}
	if name == "" {
		return fail2(io, "connect needs the building block's name, e.g. connect gitea --url https://git.example.com")
	}
	if !bundleNamePattern.MatchString(name) {
		return fail(io, fmt.Errorf("the building block name %q must be lower-case letters, digits and dashes, starting with a letter", name))
	}
	if name == "gitea" && *giteaURL != "" {
		return connectGitea(gf, *giteaURL, splitList(*include), io)
	}
	if *specURL == "" || *base == "" || *include == "" {
		return fail2(io, "connect needs --openapi, --base and --include (or, for a Gitea, just --url)")
	}
	return connectOpenAPI(gf, name, *specURL, *base, *authHeader, *authPrefix, *secretName, splitList(*include), scopes, io)
}

// connectOpenAPI turns the included operations of an OpenAPI document into a
// bundle and registers it with the gateway.
func connectOpenAPI(gf gatewayFlags, name, specURL, base, authHeader, authPrefix, secretName string, ops []string, scopes scopeList, io IO) int {
	doc, err := fetchSpec(specURL)
	if err != nil {
		return fail(io, err)
	}
	generated, err := openapi.Generate(doc, ops)
	if err != nil {
		return fail(io, fmt.Errorf("the OpenAPI document could not be turned into tools: %v", err))
	}
	byID := map[string]openapi.Operation{}
	for _, op := range generated {
		byID[op.ID] = op
		byID[op.Name] = op
	}
	for _, id := range ops {
		if _, ok := byID[id]; !ok {
			return fail(io, fmt.Errorf("the document has no operation %q; check --include against the operationIds in %s", id, specURL))
		}
	}
	var auth *openapi.Auth
	if secretName != "" {
		auth = &openapi.Auth{Header: authHeader, Prefix: authPrefix, Secret: secretName}
	}
	bundle := gateway.Bundle{Name: name, Scopes: map[string][]string{}}
	for _, op := range generated {
		bundle.Tools = append(bundle.Tools, gateway.Tool{
			Name:        name + "." + op.Name,
			Description: op.Description,
			InputSchema: op.InputSchema,
			Upstream:    openapi.UpstreamFor(op, strings.TrimRight(base, "/"), auth),
		})
	}
	if len(scopes) == 0 {
		for _, op := range generated {
			scope := "write"
			if strings.EqualFold(op.Method, "GET") {
				scope = "read"
			}
			bundle.Scopes[scope] = append(bundle.Scopes[scope], name+"."+op.Name)
		}
	} else {
		for scope, list := range scopes {
			for _, id := range list {
				op, ok := byID[id]
				if !ok {
					return fail(io, fmt.Errorf("--scope %s names %q, which is not in --include", scope, id))
				}
				bundle.Scopes[scope] = append(bundle.Scopes[scope], name+"."+op.Name)
			}
		}
	}
	c, err := gf.client()
	if err != nil {
		return fail(io, err)
	}
	if err := c.RegisterBundle(context.Background(), bundle); err != nil {
		return fail(io, err)
	}
	rows := make([][]string, 0, len(bundle.Tools))
	for _, t := range bundle.Tools {
		rows = append(rows, []string{t.Name, scopesOf(bundle, t.Name), firstLine(t.Description)})
	}
	table(io.Stdout, []string{"TOOL", "SCOPES", "WHAT IT DOES"}, rows)
	fmt.Fprintf(io.Stdout, "\nConnected %s: %d tools. ", name, len(bundle.Tools))
	switch {
	case auth == nil:
		fmt.Fprintln(io.Stdout, "It needs no token.")
	case name == "gitea":
		fmt.Fprintf(io.Stdout, "Next: hatchyard keys create --name claude --grant %s:read,write --claude-code\n", name)
	default:
		fmt.Fprintf(io.Stdout, "Now give it the token: hatchyard secrets set %s %s\n", name, secretName)
	}
	return 0
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func scopesOf(b gateway.Bundle, tool string) string {
	var names []string
	for scope, tools := range b.Scopes {
		for _, t := range tools {
			if t == tool {
				names = append(names, scope)
			}
		}
	}
	sort.Strings(names)
	return strings.Join(names, ",")
}

func firstLine(s string) string {
	s = strings.TrimSpace(strings.SplitN(s, "\n", 2)[0])
	if r := []rune(s); len(r) > 70 {
		return string(r[:70]) + "…"
	}
	return s
}

func readRandom(b []byte) {
	if _, err := rand.Read(b); err != nil {
		panic("random source unavailable: " + err.Error())
	}
}

// fetchSpec downloads the document (at most 8 MiB) over https or http.
func fetchSpec(u string) ([]byte, error) {
	if !strings.HasPrefix(u, "https://") && !strings.HasPrefix(u, "http://") {
		return nil, fmt.Errorf("--openapi must be an http(s) URL")
	}
	hc := &http.Client{Timeout: 60 * time.Second}
	resp, err := hc.Get(u)
	if err != nil {
		return nil, fmt.Errorf("the OpenAPI document could not be fetched from %s", u)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("the OpenAPI document at %s answered with status %d", u, resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20+1))
	if err != nil || len(data) > 8<<20 {
		return nil, fmt.Errorf("the OpenAPI document at %s could not be read (over 8 MiB or cut off)", u)
	}
	return data, nil
}
