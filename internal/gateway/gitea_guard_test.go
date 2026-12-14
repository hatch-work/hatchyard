package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// fakeGitea is a gitea bundle whose tools answer in process: repo_get
// gives main as the default branch (and fails for the repository missing), the
// others echo their arguments.
func fakeGitea(repoGets *atomic.Int32) Bundle {
	echo := func(_ HandlerContext, args json.RawMessage) (json.RawMessage, error) { return args, nil }
	tool := func(name string) Tool {
		return Tool{Name: "gitea." + name, Description: name, InputSchema: json.RawMessage(`{"type":"object"}`), Handler: echo}
	}
	get := tool("repo_get")
	get.Handler = func(_ HandlerContext, args json.RawMessage) (json.RawMessage, error) {
		repoGets.Add(1)
		var a struct{ Owner, Repo string }
		json.Unmarshal(args, &a)
		if a.Repo == "missing" {
			return nil, errors.New("the tool answered with status 404")
		}
		return json.RawMessage(`{"full_name":"` + a.Owner + "/" + a.Repo + `","default_branch":"main"}`), nil
	}
	propose := []string{"gitea.repo_create_branch", "gitea.repo_change_files", "gitea.repo_create_file", "gitea.repo_update_file", "gitea.repo_create_pull_request", "gitea.issue_create_comment", "gitea.repo_delete_branch"}
	merge := []string{"gitea.repo_merge_pull_request", "gitea.repo_edit_pull_request"}
	tools := []Tool{get}
	for _, n := range append(append(append([]string{}, propose...), merge...), "gitea.repo_migrate") {
		tools = append(tools, tool(strings.TrimPrefix(n, "gitea.")))
	}
	write := append(append(append([]string{}, propose...), merge...), "gitea.repo_migrate")
	return Bundle{Name: "gitea", Tools: tools, Scopes: map[string][]string{
		"read":    {"gitea.repo_get"},
		"propose": propose,
		"merge":   merge,
		"write":   write,
		"admin":   {"gitea.repo_get"},
	}}
}

type giteaHarness struct {
	apiHarness
	repoGets *atomic.Int32
}

func newGiteaHarness(t *testing.T) giteaHarness {
	t.Helper()
	h := newAPIHarness(t)
	gets := &atomic.Int32{}
	if err := h.g.RegisterBundle(context.Background(), fakeGitea(gets)); err != nil {
		t.Fatal(err)
	}
	h.g.lookupIP = func(_ context.Context, host string) ([]netip.Addr, error) {
		switch host {
		case "git.example.test":
			return []netip.Addr{netip.MustParseAddr("203.0.113.10")}, nil
		case "localhost":
			return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
		case "mixed.example.test":
			return []netip.Addr{netip.MustParseAddr("203.0.113.10"), netip.MustParseAddr("10.0.0.1")}, nil
		}
		return nil, errors.New("no such host")
	}
	return giteaHarness{apiHarness: h, repoGets: gets}
}

func (h giteaHarness) session(t *testing.T, name string, grants ...string) *mcp.ClientSession {
	t.Helper()
	key, _, err := h.g.CreateKey(context.Background(), name, grants)
	if err != nil {
		t.Fatal(err)
	}
	cs, err := mcpSession(t, h.srv.URL, key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

func repoArgs(kv ...any) map[string]any {
	m := map[string]any{"owner": "yard", "repo": "site"}
	for i := 0; i+1 < len(kv); i += 2 {
		m[kv[i].(string)] = kv[i+1]
	}
	return m
}

// A propose-only caller changes anything but the default branch.
func TestGiteaProposeKeepsOffTheDefaultBranch(t *testing.T) {
	h := newGiteaHarness(t)
	proposer := h.session(t, "proposer", "gitea:propose", "gitea:read")
	body := func(kv ...any) map[string]any {
		b := map[string]any{}
		for i := 0; i+1 < len(kv); i += 2 {
			b[kv[i].(string)] = kv[i+1]
		}
		return b
	}
	allowed := map[string]struct {
		tool string
		args map[string]any
	}{
		"file on a branch":           {"gitea.repo_create_file", repoArgs("filepath", "a.txt", "body", body("branch", "feature"))},
		"files to a new branch":      {"gitea.repo_change_files", repoArgs("body", body("branch", "main", "new_branch", "feature"))},
		"update on a branch":         {"gitea.repo_update_file", repoArgs("filepath", "a.txt", "body", body("branch", "feature"))},
		"branch from main":           {"gitea.repo_create_branch", repoArgs("body", body("new_branch_name", "feature", "old_branch_name", "main"))},
		"delete a branch":            {"gitea.repo_delete_branch", repoArgs("branch", "feature")},
		"pull request into main":     {"gitea.repo_create_pull_request", repoArgs("body", body("head", "feature", "base", "main"))},
		"comment":                    {"gitea.issue_create_comment", repoArgs("index", 1, "body", body("body", "hi"))},
		"another repo's main is not": {"gitea.repo_create_file", repoArgs("filepath", "a.txt", "body", body("branch", "trunk"))},
	}
	for name, c := range allowed {
		if text, isErr := callText(t, proposer, c.tool, c.args); isErr {
			t.Fatalf("%s: refused: %s", name, text)
		}
	}
	refused := map[string]struct {
		tool string
		args map[string]any
	}{
		"file with no branch":       {"gitea.repo_create_file", repoArgs("filepath", "a.txt", "body", body("content", "eA=="))},
		"file with no body":         {"gitea.repo_create_file", repoArgs("filepath", "a.txt")},
		"file on main":              {"gitea.repo_create_file", repoArgs("filepath", "a.txt", "body", body("branch", "main"))},
		"update on refs/heads/main": {"gitea.repo_update_file", repoArgs("filepath", "a.txt", "body", body("branch", "refs/heads/main"))},
		"files to main":             {"gitea.repo_change_files", repoArgs("body", body("branch", "feature", "new_branch", "main"))},
		"files with no branch":      {"gitea.repo_change_files", repoArgs("body", body("files", []any{}))},
		"branch named main":         {"gitea.repo_create_branch", repoArgs("body", body("new_branch_name", "main"))},
		"delete main":               {"gitea.repo_delete_branch", repoArgs("branch", "main")},
		"another casing of repo":    {"gitea.repo_delete_branch", map[string]any{"owner": "Yard", "repo": "SITE", "branch": "main"}},
	}
	for name, c := range refused {
		text, isErr := callText(t, proposer, c.tool, c.args)
		if !isErr || !strings.Contains(text, "may propose changes only") || !strings.Contains(text, "main") {
			t.Fatalf("%s: %v %q", name, isErr, text)
		}
	}
	// No repository, or one whose default branch cannot be read: refused.
	if text, isErr := callText(t, proposer, "gitea.repo_delete_branch", map[string]any{"branch": "x"}); !isErr || !strings.Contains(text, "owner and repo are required") {
		t.Fatalf("no repository: %v %q", isErr, text)
	}
	if text, isErr := callText(t, proposer, "gitea.repo_delete_branch", map[string]any{"owner": "yard", "repo": "missing", "branch": "x"}); !isErr || !strings.Contains(text, "could not be read") {
		t.Fatalf("unreadable default branch: %v %q", isErr, text)
	}
	// The default branch is read once and kept (plus the repository that
	// could not be read).
	if n := h.repoGets.Load(); n != 2 {
		t.Fatalf("repo_get was called %d times, want 2", n)
	}
	// Refusals are audited as refused.
	calls, _ := h.g.Calls(context.Background(), CallFilter{KeyName: "proposer", Tool: "gitea.repo_delete_branch", Result: ResultDenied})
	if len(calls) < 2 || calls[0].Status != StatusRefused {
		t.Fatalf("refusals audited: %+v", calls)
	}
}

// write, merge and admin may write to the default branch; propose alone
// is what the guard holds.
func TestGiteaProposeGuardSparesWriters(t *testing.T) {
	h := newGiteaHarness(t)
	for _, grants := range [][]string{{"gitea:write"}, {"gitea:propose", "gitea:write"}, {"gitea:propose", "gitea:merge"}, {"gitea:propose", "gitea:admin"}} {
		cs := h.session(t, "k-"+strings.ReplaceAll(strings.Join(grants, "-"), ":", "-"), grants...)
		if text, isErr := callText(t, cs, "gitea.repo_create_file", repoArgs("filepath", "a.txt", "body", map[string]any{"branch": "main"})); isErr {
			t.Fatalf("%v: %q", grants, text)
		}
	}
	if n := h.repoGets.Load(); n != 0 {
		t.Fatalf("writers made the guard read the repository %d times", n)
	}
	// A merger merges.
	merger := h.session(t, "merger", "gitea:merge")
	if text, isErr := callText(t, merger, "gitea.repo_merge_pull_request", repoArgs("index", 1, "body", map[string]any{"Do": "merge"})); isErr {
		t.Fatalf("merge: %q", text)
	}
	// propose has no merge, and merge no file changes.
	proposer := h.session(t, "proposer", "gitea:propose")
	if text, isErr := callText(t, proposer, "gitea.repo_merge_pull_request", repoArgs("index", 1)); !isErr || !strings.Contains(text, "no grant") {
		t.Fatalf("propose merging: %v %q", isErr, text)
	}
	if text, isErr := callText(t, merger, "gitea.repo_create_file", repoArgs("filepath", "a.txt", "body", map[string]any{"branch": "x"})); !isErr || !strings.Contains(text, "no grant") {
		t.Fatalf("merge changing files: %v %q", isErr, text)
	}
}

// gitea.repo_migrate reads only https addresses on the internet.
func TestGiteaMigrateOnlyFromPublicHTTPS(t *testing.T) {
	h := newGiteaHarness(t)
	writer := h.session(t, "writer", "gitea:write")
	migrate := func(body map[string]any) (string, bool) {
		body["repo_name"] = "copy"
		return callText(t, writer, "gitea.repo_migrate", map[string]any{"body": body})
	}
	if text, isErr := migrate(map[string]any{"clone_addr": "https://git.example.test/yard/site.git"}); isErr {
		t.Fatalf("public https: %q", text)
	}
	for name, c := range map[string]struct{ addr, want string }{
		"http":           {"http://git.example.test/yard/site.git", "must be an https address"},
		"ssh":            {"ssh://git@git.example.test/yard/site.git", "must be an https address"},
		"file":           {"file:///etc/passwd", "must be an https address"},
		"none":           {"", "must be an https address"},
		"credentials":    {"https://ana:secret@git.example.test/yard/site.git", "must not hold a user name or password"},
		"loopback":       {"https://127.0.0.1/yard/site.git", "must be a public address"},
		"loopback v6":    {"https://[::1]/yard/site.git", "must be a public address"},
		"private":        {"https://10.0.0.5/yard/site.git", "must be a public address"},
		"metadata":       {"https://169.254.169.254/latest", "must be a public address"},
		"localhost":      {"https://localhost/yard/site.git", "must be a public address"},
		"one private ip": {"https://mixed.example.test/yard/site.git", "must be a public address"},
		"unknown name":   {"https://nowhere.example.test/yard/site.git", "could not be looked up"},
		"mapped v4":      {"https://[::ffff:10.0.0.5]/yard/site.git", "must be a public address"},
	} {
		text, isErr := migrate(map[string]any{"clone_addr": c.addr})
		if !isErr || !strings.Contains(text, c.want) {
			t.Fatalf("%s: %v %q, want %q", name, isErr, text, c.want)
		}
		if strings.Contains(text, "secret") {
			t.Fatalf("%s: the refusal echoes the password: %q", name, text)
		}
	}
	if text, isErr := migrate(map[string]any{"clone_addr": "https://git.example.test/yard/site.git", "lfs_endpoint": "https://10.0.0.5/lfs"}); !isErr || !strings.Contains(text, "lfs_endpoint must be a public address") {
		t.Fatalf("private lfs_endpoint: %v %q", isErr, text)
	}
	// The refused row with credentials in clone_addr keeps neither the
	// user name nor the password.
	calls, err := h.g.Calls(context.Background(), CallFilter{KeyName: "writer", Tool: "gitea.repo_migrate"})
	if err != nil || len(calls) == 0 {
		t.Fatalf("calls = %+v, %v", calls, err)
	}
	found := false
	for _, c := range calls {
		if strings.Contains(c.ArgsSummary+c.Error, "ana") || strings.Contains(c.ArgsSummary+c.Error, "secret") {
			t.Fatalf("a migrate row keeps the credentials: %+v", c)
		}
		if strings.Contains(c.ArgsSummary, "https://[redacted]@git.example.test/yard/site.git") {
			found = true
		}
	}
	if !found {
		t.Fatalf("no row shows the redacted clone_addr: %+v", calls)
	}
}
