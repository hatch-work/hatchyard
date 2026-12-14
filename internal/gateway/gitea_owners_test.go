package gateway

import (
	"context"
	"encoding/json"
	"io/fs"
	"sort"
	"strings"
	"sync/atomic"
	"testing"

	"gopkg.in/yaml.v3"

	bundlesfs "github.com/hatch-work/hatchyard/bundles"
)

// ownerTools is a gitea bundle for the owner checks: repo_search and
// list_forks answer with repositories of several owners, every other tool
// echoes its arguments. calls counts the calls that reached Gitea.
func ownerTools(calls *atomic.Int32) Bundle {
	echo := func(_ HandlerContext, args json.RawMessage) (json.RawMessage, error) {
		calls.Add(1)
		return args, nil
	}
	fixed := func(answer string) func(HandlerContext, json.RawMessage) (json.RawMessage, error) {
		return func(_ HandlerContext, _ json.RawMessage) (json.RawMessage, error) {
			calls.Add(1)
			return json.RawMessage(answer), nil
		}
	}
	repos := `[{"full_name":"yard/site","owner":{"login":"yard"}},` +
		`{"full_name":"alice/diary","owner":{"login":"alice"}},` +
		`{"full_name":"Yard/Shop","owner":{"login":"Yard"}},` +
		`{"full_name":"hatchyard-admin/scratch","owner":{"login":"HatchYard-Admin"}},` +
		`{"full_name":"bob/x","owner":{"login":"bob"}},` +
		`{"full_name":"nobody"}]`
	var tools []Tool
	read, write := []string{}, []string{}
	for name := range giteaOwnerRules {
		h := echo
		switch name {
		case "repo_search":
			h = fixed(`{"ok":true,"data":` + repos + `}`)
		case "list_forks":
			h = fixed(repos)
		}
		tools = append(tools, Tool{Name: giteaToolPrefix + name, Description: name, InputSchema: json.RawMessage(`{"type":"object"}`), Handler: h})
		if strings.HasPrefix(name, "repo_get") || strings.HasPrefix(name, "repo_list") || strings.HasPrefix(name, "repo_search") ||
			name == "list_forks" || name == "org_list_repos" || name == "get_tree" || strings.HasPrefix(name, "issue_get") || name == "issue_list_issues" {
			read = append(read, giteaToolPrefix+name)
		} else {
			write = append(write, giteaToolPrefix+name)
		}
	}
	tools = append(tools, Tool{Name: "gitea.not_checked", Description: "x", InputSchema: json.RawMessage(`{"type":"object"}`), Handler: echo})
	write = append(write, "gitea.not_checked")
	return Bundle{Name: "gitea", Tools: tools, Scopes: map[string][]string{"read": read, "write": write}}
}

func newOwnerHarness(t *testing.T) (giteaHarness, *atomic.Int32) {
	t.Helper()
	h := newAPIHarness(t)
	calls := &atomic.Int32{}
	if err := h.g.RegisterBundle(context.Background(), ownerTools(calls)); err != nil {
		t.Fatal(err)
	}
	return giteaHarness{apiHarness: h}, calls
}

const memberRefusal = "Hatchyard's tools only work on repositories in the yard organisation; alice/diary belongs to someone else."

// A reader cannot read a member's repository, in any casing or spelling,
// and Gitea is never called for it; the organisation's repositories and
// the admin's own read as before.
func TestGiteaToolsRefuseMembersRepositories(t *testing.T) {
	h, calls := newOwnerHarness(t)
	reader := h.session(t, "reader-owner", "gitea:read")
	for name, args := range map[string]map[string]any{
		"member":           {"owner": "alice", "repo": "diary", "filepath": "secret.txt"},
		"spaces":           {"owner": " alice ", "repo": "diary", "filepath": "secret.txt"},
		"owner in repo":    {"owner": "yard", "repo": "alice/diary", "filepath": "secret.txt"},
		"backslash":        {"owner": "yard", "repo": `alice\diary`, "filepath": "secret.txt"},
		"no owner":         {"repo": "diary", "filepath": "secret.txt"},
		"owner not a name": {"owner": 7, "repo": "diary", "filepath": "secret.txt"},
		"kelvin sign":      {"owner": "yarK", "repo": "diary", "filepath": "secret.txt"},
		"lookalike":        {"owner": "yard-alice", "repo": "diary", "filepath": "secret.txt"},
	} {
		text, isErr := callText(t, reader, "gitea.repo_get_contents", args)
		if !isErr {
			t.Fatalf("%s: read: %s", name, text)
		}
		if (name == "member" || name == "spaces" || name == "owner in repo" || name == "backslash") && text != memberRefusal {
			t.Fatalf("%s: refusal %q", name, text)
		}
	}
	if text, isErr := callText(t, reader, "gitea.org_list_repos", map[string]any{"org": "alice"}); !isErr || !strings.Contains(text, "alice belongs to someone else") {
		t.Fatalf("org_list_repos: %v %q", isErr, text)
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("Gitea was called %d times for refused reads", n)
	}
	for _, owner := range []string{"yard", "Yard", "YARD", "hatchyard-admin", "HatchYard-Admin"} {
		if text, isErr := callText(t, reader, "gitea.repo_get_contents", map[string]any{"owner": owner, "repo": "site", "filepath": "README.md"}); isErr {
			t.Fatalf("%s: refused: %s", owner, text)
		}
	}
	if text, isErr := callText(t, reader, "gitea.org_list_repos", map[string]any{"org": "yard"}); isErr {
		t.Fatalf("org_list_repos yard: %s", text)
	}
	// Refusals are audited as refused.
	rows, _ := h.g.Calls(context.Background(), CallFilter{KeyName: "reader-owner", Tool: "gitea.repo_get_contents", Result: ResultDenied})
	if len(rows) == 0 || rows[0].Status != StatusRefused {
		t.Fatalf("audit %+v", rows)
	}
}

// A writer cannot change, fork, migrate into, or open a pull request from a
// member's repository; the organisation's still work.
func TestGiteaWriteToolsRefuseMembersRepositories(t *testing.T) {
	h, calls := newOwnerHarness(t)
	writer := h.session(t, "writer-owner", "gitea:write")
	body := map[string]any{"branch": "main", "files": []any{}}
	refused := map[string]struct {
		tool string
		args map[string]any
		want string
	}{
		"change files":       {"gitea.repo_change_files", map[string]any{"owner": "alice", "repo": "diary", "body": body}, memberRefusal},
		"change files cased": {"gitea.repo_change_files", map[string]any{"owner": "Alice", "repo": "diary", "body": body}, "Alice/diary belongs to someone else"},
		"delete file":        {"gitea.repo_delete_file", map[string]any{"owner": "alice", "repo": "diary", "filepath": "a"}, memberRefusal},
		"fork from member":   {"gitea.create_fork", map[string]any{"owner": "alice", "repo": "diary"}, memberRefusal},
		"fork into member":   {"gitea.create_fork", map[string]any{"owner": "yard", "repo": "site", "body": map[string]any{"organization": "alice", "name": "diary"}}, memberRefusal},
		"fork into, cased key": {"gitea.create_fork", map[string]any{"owner": "yard", "repo": "site",
			"body": map[string]any{"organization": "yard", "Organization": "alice", "name": "diary"}}, memberRefusal},
		"migrate into member": {"gitea.repo_migrate", map[string]any{"body": map[string]any{"repo_owner": "alice", "repo_name": "diary", "clone_addr": "https://git.example.test/a.git"}}, memberRefusal},
		"migrate by uid":      {"gitea.repo_migrate", map[string]any{"body": map[string]any{"uid": 5, "repo_name": "diary", "clone_addr": "https://git.example.test/a.git"}}, "uid names an owner by number"},
		"repo in member org":  {"gitea.create_org_repo", map[string]any{"org": "alice", "body": map[string]any{"name": "diary"}}, memberRefusal},
		"pull from member":    {"gitea.repo_create_pull_request", map[string]any{"owner": "yard", "repo": "site", "body": map[string]any{"head": "alice:main", "base": "main"}}, "alice belongs to someone else"},
		"pull from member repo": {"gitea.repo_create_pull_request", map[string]any{"owner": "yard", "repo": "site",
			"body": map[string]any{"head": "alice/diary:main", "base": "main"}}, memberRefusal},
		"delete repo":    {"gitea.repo_delete", map[string]any{"owner": "alice", "repo": "diary"}, memberRefusal},
		"unchecked tool": {"gitea.not_checked", map[string]any{"owner": "yard", "repo": "site"}, "not one of the Gitea tools Hatchyard has checked"},
	}
	for name, c := range refused {
		text, isErr := callText(t, writer, c.tool, c.args)
		if !isErr || !strings.Contains(text, c.want) {
			t.Fatalf("%s: %v %q, want %q", name, isErr, text, c.want)
		}
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("Gitea was called %d times for refused writes", n)
	}
	allowed := map[string]struct {
		tool string
		args map[string]any
	}{
		"change yard files":    {"gitea.repo_change_files", map[string]any{"owner": "yard", "repo": "site", "body": body}},
		"change Yard files":    {"gitea.repo_change_files", map[string]any{"owner": "Yard", "repo": "site", "body": body}},
		"fork into admin":      {"gitea.create_fork", map[string]any{"owner": "yard", "repo": "site"}},
		"fork into yard":       {"gitea.create_fork", map[string]any{"owner": "hatchyard-admin", "repo": "scratch", "body": map[string]any{"organization": "YARD"}}},
		"migrate into yard":    {"gitea.repo_migrate", map[string]any{"body": map[string]any{"repo_owner": "yard", "repo_name": "copy", "clone_addr": "https://git.example.test/a.git"}}},
		"migrate as admin":     {"gitea.repo_migrate", map[string]any{"body": map[string]any{"repo_name": "copy", "clone_addr": "https://git.example.test/a.git"}}},
		"pull in yard":         {"gitea.repo_create_pull_request", map[string]any{"owner": "yard", "repo": "site", "body": map[string]any{"head": "feature", "base": "main"}}},
		"own repo":             {"gitea.create_current_user_repo", map[string]any{"body": map[string]any{"name": "scratch"}}},
		"yard repo":            {"gitea.create_org_repo", map[string]any{"org": "yard", "body": map[string]any{"name": "site"}}},
		"pull from admin fork": {"gitea.repo_create_pull_request", map[string]any{"owner": "yard", "repo": "site", "body": map[string]any{"head": "hatchyard-admin:feature", "base": "main"}}},
	}
	for name, c := range allowed {
		if text, isErr := callText(t, writer, c.tool, c.args); isErr && !strings.Contains(text, "could not be looked up") {
			t.Fatalf("%s: refused: %s", name, text)
		}
	}
}

// Searching and listing forks show only the organisation's and the admin's
// repositories, in any casing.
func TestGiteaSearchFiltered(t *testing.T) {
	h, _ := newOwnerHarness(t)
	reader := h.session(t, "reader-search", "gitea:read")
	names := func(text string, data bool) []string {
		var list []struct {
			FullName string `json:"full_name"`
		}
		if data {
			var obj struct {
				OK   bool              `json:"ok"`
				Data []json.RawMessage `json:"data"`
			}
			if err := json.Unmarshal([]byte(text), &obj); err != nil || !obj.OK {
				t.Fatalf("answer %q", text)
			}
			b, _ := json.Marshal(obj.Data)
			text = string(b)
		}
		if err := json.Unmarshal([]byte(text), &list); err != nil {
			t.Fatalf("answer %q", text)
		}
		var out []string
		for _, r := range list {
			out = append(out, r.FullName)
		}
		return out
	}
	want := "yard/site,Yard/Shop,hatchyard-admin/scratch"
	text, isErr := callText(t, reader, "gitea.repo_search", map[string]any{"q": "diary"})
	if isErr || strings.Join(names(text, true), ",") != want {
		t.Fatalf("search: %v %s", isErr, text)
	}
	text, isErr = callText(t, reader, "gitea.list_forks", map[string]any{"owner": "yard", "repo": "site"})
	if isErr || strings.Join(names(text, false), ",") != want {
		t.Fatalf("forks: %v %s", isErr, text)
	}
	// An answer that cannot be read is not passed on.
	if _, err := filterGiteaAnswer("gitea.repo_search", json.RawMessage(`{"truncated":true,"body":"[{\"owner\":{\"login\":\"alice\"}}"}`)); err == nil {
		t.Fatal("a cut answer was passed on")
	}
	if _, err := filterGiteaAnswer("gitea.list_forks", json.RawMessage(`"text"`)); err == nil {
		t.Fatal("an odd answer was passed on")
	}
}

// The gateway's own work through runTool is held to the same list.
func TestGiteaInProcessCallsHeldToo(t *testing.T) {
	h, calls := newOwnerHarness(t)
	ctx := context.Background()
	if _, err := h.g.runTool(ctx, "internal", "gitea.repo_change_files", map[string]any{"owner": "alice", "repo": "diary", "body": map[string]any{}}); err == nil || !strings.Contains(err.Error(), "belongs to someone else") {
		t.Fatalf("runTool: %v", err)
	}
	if calls.Load() != 0 {
		t.Fatal("Gitea was called")
	}
	if _, err := h.g.runTool(ctx, "internal", "gitea.repo_get", map[string]any{"owner": "yard", "repo": "site"}); err != nil {
		t.Fatalf("yard: %v", err)
	}
	if err := h.g.editGiteaRepo(ctx, "alice", "diary", map[string]any{}); err == nil || !strings.Contains(err.Error(), "personal repository") {
		t.Fatalf("editGiteaRepo: %v", err)
	}
}

// An ArgoCD application only ever deploys the organisation's repositories
// from this server's Gitea.
func TestArgoAppOnlyFromTheOrganisation(t *testing.T) {
	g := &Gateway{opts: Options{Domain: "example.test"}}
	args := func(kv ...string) json.RawMessage {
		m := map[string]string{"name": "x", "path": "deploy", "namespace": "app-x", "project": "app-x"}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		b, _ := json.Marshal(m)
		return b
	}
	for name, a := range map[string]json.RawMessage{
		"member repo_url":    args("repo_url", "https://gitea.example.test/alice/diary.git"),
		"cased host":         args("repo_url", "https://GITEA.example.test/alice/diary.git"),
		"escaped path":       args("repo_url", "https://gitea.example.test/%61lice/diary.git"),
		"member source_repo": args("repo_url", "https://gitea.example.test/yard/site.git", "source_repo", "alice/diary"),
		"admin repo_url":     args("repo_url", "https://gitea.example.test/hatchyard-admin/scratch.git"),
	} {
		if err := g.guardOwners(argoCreateTool, a); err == nil || !strings.Contains(err.Error(), "is a personal repository") {
			t.Fatalf("%s: %v", name, err)
		}
	}
	for name, a := range map[string]json.RawMessage{
		"yard":      args("repo_url", "https://gitea.example.test/yard/site.git", "source_repo", "yard/site"),
		"Yard":      args("repo_url", "https://gitea.example.test/Yard/site.git", "source_repo", "YARD/site"),
		"elsewhere": args("repo_url", "https://git.example.com/team/manifests.git"),
	} {
		if err := g.guardOwners(argoCreateTool, a); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
}

// Every gitea tool the bundle offers has an owner rule, and every rule a
// tool: a tool added to the bundle is refused until it has one.
func TestGiteaOwnerRulesCoverTheBundle(t *testing.T) {
	raw, err := fs.ReadFile(bundlesfs.FS, "gitea/hatchyard.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var m struct {
		Scopes map[string][]string `yaml:"scopes"`
	}
	if err := yaml.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	offered := map[string]bool{}
	for _, tools := range m.Scopes {
		for _, n := range tools {
			offered[n] = true
		}
	}
	var missing, extra []string
	for n := range offered {
		if _, ok := giteaOwnerRules[n]; !ok {
			missing = append(missing, n)
		}
	}
	for n := range giteaOwnerRules {
		if !offered[n] {
			extra = append(extra, n)
		}
	}
	sort.Strings(missing)
	sort.Strings(extra)
	if len(missing)+len(extra) > 0 {
		t.Fatalf("no owner rule for %v; rules for tools the bundle lacks %v", missing, extra)
	}
}
