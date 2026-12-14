package gateway

// Which Gitea repositories the gitea tools may reach.
//
// The gitea bundle's tools call Gitea with the token of its site admin
// (templates.GiteaAdmin), which can read and change every repository on
// the instance. Since personal sign-in, members have their own Gitea
// accounts, which may hold private repositories of their own. So every
// gitea.* call is checked here before Gitea is called, deny by default:
//
//   - a tool not in giteaOwnerRules is refused, so a tool added to the
//     bundle's include list is refused until it has a rule here;
//   - a repository-addressed tool (owner and repo, or org) runs only when
//     that owner is on templates.GiteaToolOwners;
//   - a tool that puts a repository somewhere (gitea.create_fork's
//     organization, gitea.repo_migrate's repo_owner) runs only when that
//     destination is on the list too; left empty, Gitea uses the admin's
//     own namespace, which is on it. repo_migrate's uid (an owner by
//     number, which cannot be checked by name) is refused;
//   - a pull request whose head names another owner ("owner:branch") is
//     refused;
//   - a tool whose answer lists repositories (gitea.repo_search,
//     gitea.list_forks) has every repository of another owner dropped
//     from the answer.
//
// The check runs for the MCP tools (guardTool, audited as refused) and
// again in executeSafely, which every in-process call (runTool) goes
// through as well, so the gateway's own work (template installs, site
// edits, the source_repo copy) cannot be pointed outside the list either.
//
// Follow-up (not built): give the gitea tools the token of a Gitea user
// that is not a site admin and owns (or is a team owner in) the yard
// organisation only. Gitea itself would then refuse members' private
// repositories, and this list would be a second wall instead of the only
// one. org_create and admin_create_user need the admin and would keep its
// token, on their own tools.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/hatch-work/hatchyard/internal/templates"
)

// giteaToolPrefix starts the name of every gitea bundle tool.
const giteaToolPrefix = "gitea."

// giteaOwnerRefusal is the one refusal for a repository outside the list.
const giteaOwnerRefusal = "Hatchyard's tools only work on repositories in the %s organisation; %s belongs to someone else."

// giteaOwnerRule says which arguments of a gitea tool name an owner.
type giteaOwnerRule struct {
	// owner is the argument naming the owner of the repository the tool
	// reads or changes ("owner", or "org" for an organisation's
	// repositories); empty when the tool names none.
	owner string
	// dest is the body field naming the owner a new repository is put
	// under; empty means the tool has none. The field left empty is the
	// admin's own namespace.
	dest string
	// destName is the body field naming the new repository, for the
	// refusal.
	destName string
	// head: the body's head may name another owner, as "owner:branch".
	head bool
	// noUID: the body's uid names an owner by number; set, it is refused.
	noUID bool
	// filter: the answer lists repositories; another owner's are dropped.
	filter bool
}

var (
	repoRule = giteaOwnerRule{owner: "owner"}
	noRule   = giteaOwnerRule{}
)

// giteaOwnerRules holds every gitea tool the bundle offers
// (bundles/gitea/hatchyard.yaml scopes); a test keeps them in step.
var giteaOwnerRules = map[string]giteaOwnerRule{
	// read
	"repo_get":                        repoRule,
	"repo_search":                     {filter: true},
	"org_list_repos":                  {owner: "org"},
	"repo_list_branches":              repoRule,
	"repo_get_contents":               repoRule,
	"repo_list_pull_requests":         repoRule,
	"repo_get_pull_request":           repoRule,
	"issue_list_issues":               repoRule,
	"issue_get_issue":                 repoRule,
	"repo_get_contents_list":          repoRule,
	"get_tree":                        repoRule,
	"repo_get_raw_file":               repoRule,
	"repo_get_all_commits":            repoRule,
	"repo_get_single_commit":          repoRule,
	"repo_get_branch":                 repoRule,
	"list_forks":                      {owner: "owner", filter: true},
	"repo_get_pull_request_files":     repoRule,
	"repo_list_pull_reviews":          repoRule,
	"repo_get_combined_status_by_ref": repoRule,
	// write
	"create_org_repo":          {owner: "org", destName: "name"},
	"create_current_user_repo": noRule, // the admin's own namespace
	"repo_create_file":         repoRule,
	"repo_update_file":         repoRule,
	"repo_create_branch":       repoRule,
	"repo_create_pull_request": {owner: "owner", head: true},
	"repo_merge_pull_request":  repoRule,
	"issue_create_issue":       repoRule,
	"issue_create_comment":     repoRule,
	"repo_change_files":        repoRule,
	"repo_delete_file":         repoRule,
	"create_fork":              {owner: "owner", dest: "organization", destName: "name"},
	"repo_create_pull_review":  repoRule,
	"repo_edit_pull_request":   repoRule,
	"repo_delete_branch":       repoRule,
	"repo_migrate":             {dest: "repo_owner", destName: "repo_name", noUID: true},
	// admin: neither reads nor changes a repository. A new organisation
	// is not on the list, so the other tools refuse its repositories.
	"org_create":        noRule,
	"admin_create_user": noRule,
	"repo_delete":       repoRule,
}

// argoCreateTool makes an ArgoCD application, which puts a repository
// online.
const argoCreateTool = "argocd.app_create"

// guardOwners runs the owner checks every tool call goes through: the
// gitea tools' owner list, and an ArgoCD application only ever deploying
// the organisation's repositories.
func (g *Gateway) guardOwners(tool string, args json.RawMessage) error {
	if err := guardGiteaOwner(tool, args); err != nil {
		return err
	}
	if tool == argoCreateTool {
		return g.guardArgoSource(args)
	}
	return nil
}

// guardArgoSource refuses an ArgoCD application whose source_repo, or
// whose repo_url on this server's Gitea, is not in templates.BuildOwners:
// a member's personal repository is never put online. A repo_url on
// another host is left to the ArgoCD project's sourceRepos, which a
// template install sets to its own repository alone.
func (g *Gateway) guardArgoSource(args json.RawMessage) error {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(args, &top); err != nil {
		return errors.New("the arguments must be a JSON object")
	}
	src, err := stringArg(top, "source_repo")
	if err != nil {
		return err
	}
	if strings.TrimSpace(src) != "" {
		if err := templates.CheckBuildRepo(src); err != nil {
			return err
		}
	}
	repoURL, err := stringArg(top, "repo_url")
	if err != nil {
		return err
	}
	u, err := url.Parse(strings.TrimSpace(repoURL))
	if err != nil {
		return errors.New("repo_url must be an https Git URL")
	}
	host := strings.ToLower(u.Hostname())
	// This server's Gitea; with no domain known, any gitea. host counts
	// as it, so nothing slips through.
	ours := host == strings.ToLower("gitea."+g.opts.Domain)
	if g.opts.Domain == "" {
		ours = strings.HasPrefix(host, "gitea.")
	}
	if !ours {
		return nil
	}
	p := strings.Trim(u.EscapedPath(), "/")
	if unescaped, err := url.PathUnescape(p); err == nil {
		p = unescaped
	}
	owner, name, _ := strings.Cut(p, "/")
	name, _, _ = strings.Cut(name, "/")
	return templates.CheckBuildRepo(owner + "/" + strings.TrimSuffix(name, ".git"))
}

// giteaOwnerRefused is the refusal for owner/name.
func giteaOwnerRefused(owner, name string) error {
	target := strings.TrimSpace(owner)
	if name = strings.TrimSpace(name); name != "" {
		target += "/" + name
	}
	return fmt.Errorf(giteaOwnerRefusal, templates.DefaultOrg, target)
}

// guardGiteaOwner refuses a gitea tool call that names, or would put a
// repository under, an owner not on templates.GiteaToolOwners. Other
// tools pass.
func guardGiteaOwner(tool string, args json.RawMessage) error {
	short, ok := strings.CutPrefix(tool, giteaToolPrefix)
	if !ok {
		return nil
	}
	rule, ok := giteaOwnerRules[short]
	if !ok {
		return fmt.Errorf("%s is not one of the Gitea tools Hatchyard has checked, so it is refused", tool)
	}
	// Read the arguments as the openapi tools do (a map, the last of
	// repeated names winning), so the owner checked is the one sent.
	var top map[string]json.RawMessage
	if len(bytes.TrimSpace(args)) > 0 {
		if err := json.Unmarshal(args, &top); err != nil {
			return errors.New("the arguments must be a JSON object")
		}
	}
	repo, err := stringArg(top, "repo")
	if err != nil {
		return err
	}
	if strings.ContainsAny(repo, `/\`) {
		// "owner/name" in repo: check its owner part too, then refuse,
		// since Gitea wants the name alone.
		owner, name, _ := strings.Cut(strings.ReplaceAll(repo, `\`, "/"), "/")
		if !templates.IsGiteaToolOwner(owner) {
			return giteaOwnerRefused(owner, name)
		}
		return errors.New("repo is the repository's name alone, such as site: give its owner in owner")
	}
	needsBody := rule.dest != "" || rule.head || rule.noUID || rule.destName != ""
	var body map[string]json.RawMessage
	if needsBody {
		if body, err = bodyFields(top); err != nil {
			return err
		}
	}
	// The new repository's name, for a refusal that names no repo.
	newName := ""
	if rule.destName != "" {
		if vals, err := fieldStrings(body, rule.destName); err == nil && len(vals) > 0 {
			newName = vals[len(vals)-1]
		}
	}
	if rule.owner != "" {
		owner, err := stringArg(top, rule.owner)
		if err != nil {
			return err
		}
		if strings.TrimSpace(owner) == "" {
			if rule.owner == "org" {
				return errors.New("the call names no organisation: org is required")
			}
			return errors.New("the call names no repository: owner and repo are required")
		}
		if !templates.IsGiteaToolOwner(owner) {
			if repo == "" {
				return giteaOwnerRefused(owner, newName)
			}
			return giteaOwnerRefused(owner, repo)
		}
	}
	if !needsBody {
		return nil
	}
	name := repo
	if newName != "" {
		name = newName
	}
	if rule.dest != "" {
		dests, err := fieldStrings(body, rule.dest)
		if err != nil {
			return err
		}
		for _, d := range dests {
			if strings.TrimSpace(d) != "" && !templates.IsGiteaToolOwner(d) {
				return giteaOwnerRefused(d, name)
			}
		}
	}
	if rule.noUID {
		for k, v := range body {
			if strings.EqualFold(k, "uid") {
				if s := string(bytes.TrimSpace(v)); s != "null" && s != "0" && s != `""` {
					return fmt.Errorf("uid names an owner by number, which Hatchyard cannot check: leave it out and name the owner in repo_owner (%s)", templates.DefaultOrg)
				}
			}
		}
	}
	if rule.head {
		heads, err := fieldStrings(body, "head")
		if err != nil {
			return err
		}
		for _, h := range heads {
			// "owner:branch" or "owner/repo:branch" names another
			// repository as the head.
			if who, _, ok := strings.Cut(h, ":"); ok {
				owner, hrepo, _ := strings.Cut(who, "/")
				if !templates.IsGiteaToolOwner(owner) {
					return giteaOwnerRefused(owner, hrepo)
				}
			}
		}
	}
	return nil
}

// stringArg is the argument name of top as a string: "" when it is
// missing or null, an error when it is not a string.
func stringArg(top map[string]json.RawMessage, name string) (string, error) {
	raw, ok := top[name]
	if !ok || string(bytes.TrimSpace(raw)) == "null" {
		return "", nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", fmt.Errorf("%s must be a name, in quotes", name)
	}
	return s, nil
}

// bodyFields is the call's body as an object; none is an empty one.
func bodyFields(top map[string]json.RawMessage) (map[string]json.RawMessage, error) {
	raw, ok := top["body"]
	if !ok || string(bytes.TrimSpace(raw)) == "null" {
		return nil, nil
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, errors.New("body must be a JSON object")
	}
	return body, nil
}

// fieldStrings is every value of body whose name is field in any casing
// (Gitea reads its JSON without regard to case), each a string or null.
func fieldStrings(body map[string]json.RawMessage, field string) ([]string, error) {
	var out []string
	for k, v := range body {
		if !strings.EqualFold(k, field) || string(bytes.TrimSpace(v)) == "null" {
			continue
		}
		var s string
		if err := json.Unmarshal(v, &s); err != nil {
			return nil, fmt.Errorf("%s must be a name, in quotes", field)
		}
		out = append(out, s)
	}
	return out, nil
}

// filterGiteaAnswer drops from a listing tool's answer every repository
// whose owner is not on templates.GiteaToolOwners. The answer is a list of
// repositories, or an object whose data is one (gitea.repo_search). An
// answer it cannot read is refused, never passed on unchecked.
func filterGiteaAnswer(tool string, out json.RawMessage) (json.RawMessage, error) {
	short, ok := strings.CutPrefix(tool, giteaToolPrefix)
	if !ok || !giteaOwnerRules[short].filter {
		return out, nil
	}
	unreadable := fmt.Errorf("the answer of %s could not be checked for repositories outside the %s organisation, so it is not shown; ask for fewer with limit", tool, templates.DefaultOrg)
	trimmed := bytes.TrimSpace(out)
	if len(trimmed) > 0 && trimmed[0] == '[' {
		return filterRepoList(trimmed, unreadable)
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return nil, unreadable
	}
	if _, truncated := obj["truncated"]; truncated {
		return nil, unreadable
	}
	data, ok := obj["data"]
	if !ok {
		return nil, unreadable
	}
	kept, err := filterRepoList(data, unreadable)
	if err != nil {
		return nil, err
	}
	obj["data"] = kept
	return json.Marshal(obj)
}

// filterRepoList keeps the repositories of list whose owner is on the
// list.
func filterRepoList(list json.RawMessage, unreadable error) (json.RawMessage, error) {
	var repos []json.RawMessage
	if err := json.Unmarshal(list, &repos); err != nil {
		return nil, unreadable
	}
	kept := make([]json.RawMessage, 0, len(repos))
	for _, r := range repos {
		var repo struct {
			Owner struct {
				Login string `json:"login"`
			} `json:"owner"`
		}
		if json.Unmarshal(r, &repo) == nil && templates.IsGiteaToolOwner(repo.Owner.Login) {
			kept = append(kept, r)
		}
	}
	return json.Marshal(kept)
}
