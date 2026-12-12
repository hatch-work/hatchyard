package gateway

// Where things live on this server, for an AI: the Gitea organization, the
// ArgoCD projects and how applications are named, and the domain apps get
// addresses under. An AI told none of this guesses, and a guessed ArgoCD
// name only earns "permission denied". The same facts go two ways: in the
// MCP server's instructions at initialize (whereInstructions), and in the
// hatchyard.where tool (whereFor), which also lists the install projects.
//
// Each part is shown only to a key that can already see it through its own
// grants: the organization to a key with a Gitea tool, the projects and the
// application names to a key with an ArgoCD tool, the domain to a key with
// an ArgoCD, apps or templates tool. No IP address is ever shown: a server
// in IP mode has no domain, and the domain is left out.

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/hatch-work/hatchyard/internal/templates"
)

// WhereTool tells an AI where things live, for its own key.
const WhereTool = "hatchyard.where"

// whereProjectRule and whereAppRule are how template installs name their
// ArgoCD project and applications (templates.Plan, templates.PipelineApp).
var (
	whereProjectRule = "app-<install name>"
	whereAppRule     = templates.DefaultOrg + "-<repo>, or " + templates.DefaultOrg + "-<repo>-<component> when one repository builds more than one part"
)

// whereTool is hatchyard.where in InstalledBundle.
func whereTool(g *Gateway) Tool {
	return Tool{
		Name: WhereTool,
		Description: "Where things live for this key: the Gitea organization code lives in, the ArgoCD project of each install and how ArgoCD applications are named, " +
			"and the domain apps get addresses under. Call it before looking up a repository or an application, instead of guessing names.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
		Handler: func(ctx HandlerContext, _ json.RawMessage) (json.RawMessage, error) {
			c := ctxOf(ctx)
			key, _ := keyFrom(c)
			out, err := g.whereFor(c, key)
			if err != nil {
				return nil, err
			}
			return json.Marshal(out)
		},
	}
}

// whereSees says which parts of the answer key may see.
type whereSees struct{ gitea, argocd, domain bool }

func (g *Gateway) whereSeesFor(key Key) whereSees {
	s := whereSees{gitea: g.canCallBundle(key, "gitea"), argocd: g.canCallBundle(key, "argocd")}
	s.domain = g.opts.Domain != "" && (s.argocd || g.canCallBundle(key, "apps") || g.canCallBundle(key, "templates"))
	return s
}

// canCallBundle reports whether key may call any tool of the bundle.
func (g *Gateway) canCallBundle(key Key, bundle string) bool {
	g.mu.RLock()
	defer g.mu.RUnlock()
	b, ok := g.bundles[bundle]
	if !ok {
		return false
	}
	for _, t := range b.Tools {
		if g.allowed(key, t.Name) {
			return true
		}
	}
	return false
}

// hasAnyGrant reports whether one of key's grants names a scope with a
// tool of an installed building block. Called with g.mu held.
func (g *Gateway) hasAnyGrant(key Key) bool {
	for _, gr := range key.Grants {
		bundle, scope, err := ParseGrant(gr)
		if err != nil || bundle == "" {
			continue
		}
		if b, ok := g.bundles[bundle]; ok && len(b.Scopes[scope]) > 0 {
			return true
		}
	}
	return false
}

// whereFor is hatchyard.where's answer for key: only the parts its grants
// already show.
func (g *Gateway) whereFor(ctx context.Context, key Key) (map[string]any, error) {
	s := g.whereSeesFor(key)
	out := map[string]any{}
	if s.gitea {
		out["gitea_orgs"] = []string{templates.DefaultOrg}
	}
	if s.argocd {
		projects, err := g.installProjects(ctx)
		if err != nil {
			return nil, err
		}
		out["argocd_project"] = whereProjectRule
		out["argocd_projects"] = projects
		out["argocd_app_names"] = whereAppRule
	}
	if s.domain {
		out["apps_domain"] = g.opts.Domain
	}
	out["notes"] = whereNotes(s, g.opts.Domain)
	return out, nil
}

// installProjects is the ArgoCD project of each template install on the
// server, sorted: the project is named after the install's namespace.
func (g *Gateway) installProjects(ctx context.Context) ([]string, error) {
	apps, err := g.ListApps(ctx)
	if err != nil {
		return nil, fmt.Errorf("could not read the installs: %w", err)
	}
	out := []string{}
	for _, a := range apps {
		if a.Template == "" || a.Namespace == "" || a.State == "removed" || a.State == "removing" {
			continue
		}
		out = append(out, a.Namespace)
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// whereNotes are the plain sentences for what s may see.
func whereNotes(s whereSees, domain string) []string {
	notes := []string{}
	if s.gitea {
		notes = append(notes, fmt.Sprintf("Code lives in the Gitea organization %s. Use it; do not guess another organization.", templates.DefaultOrg))
	}
	if s.argocd {
		notes = append(notes,
			"Each install deploys through its own ArgoCD project, named "+whereProjectRule+".",
			"ArgoCD application names follow the repository: "+whereAppRule+".",
			"ArgoCD answers \"permission denied\" for an application that does not exist, so find the exact name with argocd.app_list first.")
	}
	if s.domain {
		notes = append(notes, "Apps get addresses under "+domain+".")
	}
	return notes
}

// whereInstructions are the MCP server's instructions for key, sent at
// initialize: what every key is told, then where things live, from the
// same rules as hatchyard.where. They read no database: the server is
// made for every request.
func (g *Gateway) whereInstructions(key Key) string {
	parts := []string{"Hatchyard gateway. Each tool is named <building block>.<operation>; you see only the tools this key may call."}
	s := g.whereSeesFor(key)
	parts = append(parts, whereNotes(s, g.opts.Domain)...)
	if g.Allowed(key, WhereTool) && (s.gitea || s.argocd) {
		parts = append(parts, "Call "+WhereTool+" to see these names again, with the project of each install.")
	}
	return strings.Join(parts, " ")
}

// whereHint is the line added to the description of every Gitea and ArgoCD
// tool, so an AI that skipped the instructions still finds the names.
const whereHint = " Call " + WhereTool + " first for the Gitea organization and the ArgoCD project; do not guess them."

// describeFor is t's description as key sees it in tools/list.
func describeFor(t Tool) string {
	if strings.HasPrefix(t.Name, "gitea.") || strings.HasPrefix(t.Name, "argocd.") {
		return t.Description + whereHint
	}
	return t.Description
}
