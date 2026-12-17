package gateway

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeForge is Gitea and ArgoCD as the template runner sees them, through
// tools with in-process handlers.
type fakeForge struct {
	mu      sync.Mutex
	repos   map[string]string            // "org/name" -> description
	files   map[string]map[string][]byte // "org/name" -> path -> content
	head    map[string][2]string         // "org/name" -> sha, message
	argo    map[string]map[string]any    // name -> app
	deleted []string
	// forgot are applications deleted without cascade.
	forgot []string
	built  bool
	// buildOf, when it has a commit, is that commit's hatchyard/build
	// status, whatever built says.
	buildOf map[string]string
	// buildWhy, when it has a commit, is the description of that commit's
	// buildOf status; else "the build of <commit>".
	buildWhy map[string]string
	// commits counts the commits repo_change_files made; lastChange is
	// the last one's body.
	commits    int
	lastChange map[string]any
	// listFails makes the list tools fail, as Gitea or ArgoCD down does.
	listFails bool
	// sources are the public repositories repo_migrate can copy, by
	// address; any other address is refused as Gitea refuses a private or
	// missing one. migrated is each copy's body.
	sources  map[string]fakeSource
	migrated []map[string]any
	// defaults is a repository's default branch (main when unset), and
	// branches, when set for a repository, the branches it has.
	defaults map[string]string
	branches map[string]map[string]bool
	// parents is each commit's parent; edits are the repository edits
	// the gateway made itself; editFails makes them fail.
	parents   map[string]string
	edits     []map[string]any
	editFails bool
	// empty marks a repository Gitea is still copying; deployed, when
	// set, is the commit ArgoCD runs; copyGate, when set, holds each
	// repo_migrate until it is closed or sent to.
	empty    map[string]bool
	deployed string
	copyGate chan struct{}
	// api is the fake ArgoCD REST API behind the http-kind tools.
	api *httptest.Server
	// created is each create_org_repo body, changes each
	// repo_change_files body; treePage, when set, is get_tree's page size.
	created  []map[string]any
	changes  []map[string]any
	treePage int
	// lostAnswer makes repo_change_files commit, then answer as Gitea's
	// answer is lost: "big" with a body over MaxUpstreamBody, "error" with
	// an error. failCommit makes it fail without committing. removed are
	// the repositories repo_delete deleted.
	lostAnswer string
	failCommit bool
	removed    []string
	// failCall, when set, makes that repo_change_files call (counted in
	// calls from 1) fail with a 500 without committing. lostCreate makes
	// create_org_repo make the repository, then answer with an error.
	failCall, calls int
	lostCreate      bool
}

// argoApp is an ArgoCD application as argocd.app_get answers it.
func argoApp(name, project, ns, repoURL, sourceRepo string) map[string]any {
	return map[string]any{
		"metadata": map[string]any{"name": name, "annotations": map[string]any{"hatchyard.dev/source-repo": sourceRepo}},
		"spec": map[string]any{"project": project, "destination": map[string]any{"namespace": ns},
			"source": map[string]any{"repoURL": repoURL}},
		"status": map[string]any{"health": map[string]any{"status": "Missing"}, "sync": map[string]any{"status": "OutOfSync"}},
	}
}

func newFakeForge() *fakeForge {
	return &fakeForge{repos: map[string]string{}, files: map[string]map[string][]byte{}, head: map[string][2]string{}, argo: map[string]map[string]any{}, built: true,
		sources: map[string]fakeSource{}, defaults: map[string]string{}, branches: map[string]map[string]bool{}, parents: map[string]string{}, empty: map[string]bool{}}
}

// fakeSource is a public repository repo_migrate copies: its files, and
// its default branch (its only one) when not main.
type fakeSource struct {
	files  map[string]string
	branch string
	// otherMain gives the copy a branch main of its own besides branch.
	otherMain bool
}

func (f *fakeForge) tool(name string, do func(args map[string]any) (any, error)) Tool {
	return Tool{Name: name, Description: name, InputSchema: json.RawMessage(`{"type":"object"}`),
		Handler: func(_ HandlerContext, raw json.RawMessage) (json.RawMessage, error) {
			var args map[string]any
			if err := json.Unmarshal(raw, &args); err != nil {
				return nil, err
			}
			if name == "gitea.repo_migrate" && f.copyGate != nil {
				<-f.copyGate
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			out, err := do(args)
			if err != nil {
				return nil, err
			}
			return json.Marshal(out)
		}}
}

// httpTool is an http-kind tool against the fake ArgoCD API (argoAPI),
// run by the gateway's real HTTP executor.
func (f *fakeForge) httpTool(t *testing.T, name, path string) Tool {
	if f.api == nil {
		f.api = httptest.NewServer(http.HandlerFunc(f.argoAPI))
		t.Cleanup(f.api.Close)
	}
	up, _ := json.Marshal(map[string]any{"kind": "http", "method": "GET", "url": f.api.URL + path, "body": "none"})
	return Tool{Name: name, Description: name, InputSchema: json.RawMessage(`{"type":"object","properties":{"name":{"type":"string"}}}`), Upstream: up}
}

// argoAPI answers GET /api/v1/applications and /api/v1/applications/<name>
// as ArgoCD's REST API does.
func (f *fakeForge) argoAPI(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	name, one := strings.CutPrefix(r.URL.Path, "/api/v1/applications/")
	switch {
	case r.Method != http.MethodGet:
		http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
	case one:
		app, ok := f.argo[name]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprintf(w, `{"error":"applications.argoproj.io \"%s\" not found","code":5}`, name)
			return
		}
		if f.built {
			// The pipeline deployed the build of the repository's head.
			notes := app["metadata"].(map[string]any)["annotations"].(map[string]any)
			sha := strings.Repeat("2", 40)
			if f.deployed != "" {
				notes["hatchyard.dev/deployed-sha"] = f.deployed
				app["status"] = map[string]any{"health": map[string]any{"status": "Healthy"}, "sync": map[string]any{"status": "Synced"}}
				_ = json.NewEncoder(w).Encode(app)
				return
			}
			if h, ok := f.head[str(notes, "hatchyard.dev/source-repo")]; ok && h[0] != strings.Repeat("1", 40) {
				sha = h[0]
			}
			notes["hatchyard.dev/deployed-sha"] = sha
			app["status"] = map[string]any{"health": map[string]any{"status": "Healthy"}, "sync": map[string]any{"status": "Synced"}}
		}
		_ = json.NewEncoder(w).Encode(app)
	case r.URL.Path == "/api/v1/applications":
		if f.listFails {
			w.WriteHeader(http.StatusServiceUnavailable)
			fmt.Fprint(w, `{"error":"unavailable"}`)
			return
		}
		// As the real tool asks ArgoCD: the name, the repository and the
		// destination only (bundles/argocd/tools.yaml).
		out := []any{}
		for name, app := range f.argo {
			spec := app["spec"].(map[string]any)
			out = append(out, map[string]any{"metadata": map[string]any{"name": name},
				"spec": map[string]any{"source": spec["source"], "destination": spec["destination"]}})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"items": out})
	default:
		http.NotFound(w, r)
	}
}

func str(m map[string]any, k string) string { s, _ := m[k].(string); return s }

func (f *fakeForge) bundles(t *testing.T) []Bundle {
	gitea := []Tool{
		f.tool("gitea.org_list_repos", func(a map[string]any) (any, error) {
			if f.listFails {
				return nil, &UpstreamError{Status: 503, Body: "unavailable"}
			}
			out := []any{}
			for full := range f.repos {
				org, name, _ := strings.Cut(full, "/")
				if org == str(a, "org") {
					out = append(out, map[string]any{"name": name})
				}
			}
			return out, nil
		}),
		f.tool("gitea.create_org_repo", func(a map[string]any) (any, error) {
			body, _ := a["body"].(map[string]any)
			full := str(a, "org") + "/" + str(body, "name")
			if _, ok := f.repos[full]; ok {
				return nil, &UpstreamError{Status: 409, Body: "exists"}
			}
			f.repos[full] = str(body, "description")
			f.created = append(f.created, body)
			if body["auto_init"] == false {
				// Empty, as Gitea makes it: no branch until a first commit.
				f.files[full] = map[string][]byte{}
				f.empty[full] = true
				if f.lostCreate {
					return nil, context.DeadlineExceeded
				}
				return map[string]any{"name": str(body, "name")}, nil
			}
			f.files[full] = map[string][]byte{"README.md": []byte("# made by gitea")}
			f.head[full] = [2]string{strings.Repeat("1", 40), "Initial commit"}
			return map[string]any{"name": str(body, "name")}, nil
		}),
		f.tool("gitea.repo_get", func(a map[string]any) (any, error) {
			d, ok := f.repos[str(a, "owner")+"/"+str(a, "repo")]
			if !ok {
				return nil, &UpstreamError{Status: 404, Body: "not found"}
			}
			def := f.defaults[str(a, "owner")+"/"+str(a, "repo")]
			if def == "" {
				def = "main"
			}
			return map[string]any{"description": d, "default_branch": def, "empty": f.empty[str(a, "owner")+"/"+str(a, "repo")]}, nil
		}),
		f.tool("gitea.repo_get_branch", func(a map[string]any) (any, error) {
			full := str(a, "owner") + "/" + str(a, "repo")
			h, ok := f.head[full]
			if bs := f.branches[full]; !ok || bs != nil && !bs[str(a, "branch")] {
				return nil, &UpstreamError{Status: 404, Body: "not found"}
			}
			if str(a, "branch") == "main" && f.defaults[full] != "" && f.defaults[full] != "main" && h[1] == "Their last commit" {
				// A main of the copy's own, not made from its default branch.
				h = [2]string{strings.Repeat("b", 40), "Their main"}
			}
			return map[string]any{"commit": map[string]any{"id": h[0], "message": h[1]}}, nil
		}),
		f.tool("gitea.repo_get_contents", func(a map[string]any) (any, error) {
			data, ok := f.files[str(a, "owner")+"/"+str(a, "repo")][str(a, "filepath")]
			if !ok {
				return nil, &UpstreamError{Status: 404, Body: "not found"}
			}
			return map[string]any{"type": "file", "sha": strings.Repeat("c", 40), "content": base64.StdEncoding.EncodeToString(data)}, nil
		}),
		f.tool("gitea.repo_change_files", func(a map[string]any) (any, error) {
			full := str(a, "owner") + "/" + str(a, "repo")
			body, _ := a["body"].(map[string]any)
			f.calls++
			if f.failCommit || f.calls == f.failCall {
				return nil, &UpstreamError{Status: 500, Body: "Gitea broke"}
			}
			files, _ := body["files"].([]any)
			for _, x := range files {
				op, _ := x.(map[string]any)
				if str(op, "operation") == "delete" {
					delete(f.files[full], str(op, "path"))
					continue
				}
				data, err := base64.StdEncoding.DecodeString(str(op, "content"))
				if err != nil {
					return nil, err
				}
				f.files[full][str(op, "path")] = data
			}
			if nb := str(body, "new_branch"); nb != "" && f.branches[full] != nil {
				if f.branches[full][nb] {
					return nil, &UpstreamError{Status: 409, Body: "branch exists"}
				}
				f.branches[full][nb] = true
			}
			sha := strings.Repeat(string(rune('2'+f.commits%8)), 40)
			f.commits++
			f.lastChange = body
			f.changes = append(f.changes, body)
			delete(f.empty, full)
			f.parents[sha] = f.head[full][0]
			f.head[full] = [2]string{sha, str(body, "message")}
			switch f.lostAnswer {
			case "big":
				return nil, &UpstreamError{Status: 201, Body: "the tool's answer is over 1 MiB, which the gateway does not pass on; ask for less at a time"}
			case "error":
				return nil, context.DeadlineExceeded
			}
			return map[string]any{"commit": map[string]any{"sha": sha}}, nil
		}),
		f.tool("gitea.repo_delete", func(a map[string]any) (any, error) {
			full := str(a, "owner") + "/" + str(a, "repo")
			if _, ok := f.repos[full]; !ok {
				return nil, &UpstreamError{Status: 404, Body: "not found"}
			}
			delete(f.repos, full)
			delete(f.files, full)
			delete(f.head, full)
			delete(f.empty, full)
			f.removed = append(f.removed, full)
			return map[string]any{}, nil
		}),
		f.tool("gitea.repo_migrate", func(a map[string]any) (any, error) {
			body, _ := a["body"].(map[string]any)
			f.migrated = append(f.migrated, body)
			full := str(body, "repo_owner") + "/" + str(body, "repo_name")
			if _, ok := f.repos[full]; ok {
				return nil, &UpstreamError{Status: 409, Body: "The repository with the same name already exists."}
			}
			src, ok := f.sources[str(body, "clone_addr")]
			if !ok {
				return nil, &UpstreamError{Status: 422, Body: "Authentication failed: fatal: could not read Username for 'https://github.com'"}
			}
			f.repos[full] = str(body, "description")
			f.files[full] = map[string][]byte{}
			for p, d := range src.files {
				f.files[full][p] = []byte(d)
			}
			f.head[full] = [2]string{strings.Repeat("a", 40), "Their last commit"}
			if src.branch != "" {
				f.defaults[full] = src.branch
				f.branches[full] = map[string]bool{src.branch: true, "main": src.otherMain}
			}
			return map[string]any{"name": str(body, "repo_name")}, nil
		}),
		f.tool("gitea.get_tree", func(a map[string]any) (any, error) {
			// One page of the repository's files, as Gitea's tree API
			// pages them: every file when recursive, else one folder's own
			// files and folders. A folder's tree id is "tree:<folder>"; any
			// other sha is the top.
			full := str(a, "owner") + "/" + str(a, "repo")
			var all []any
			paths := slices.Sorted(maps.Keys(f.files[full]))
			if a["recursive"] == true {
				for _, p := range paths {
					all = append(all, map[string]any{"path": p, "type": "blob", "sha": gitBlobID(f.files[full][p])})
				}
			} else {
				folder, _ := strings.CutPrefix(str(a, "sha"), "tree:")
				if !strings.HasPrefix(str(a, "sha"), "tree:") {
					folder = ""
				}
				prefix := folder
				if prefix != "" {
					prefix += "/"
				}
				dirs := map[string]bool{}
				for _, p := range paths {
					rest, ok := strings.CutPrefix(p, prefix)
					if !ok {
						continue
					}
					if d, _, sub := strings.Cut(rest, "/"); sub {
						if !dirs[d] {
							dirs[d] = true
							all = append(all, map[string]any{"path": d, "type": "tree", "sha": "tree:" + prefix + d})
						}
						continue
					}
					all = append(all, map[string]any{"path": rest, "type": "blob", "sha": gitBlobID(f.files[full][p])})
				}
			}
			page, per := int(a["page"].(float64)), int(a["per_page"].(float64))
			if f.treePage > 0 {
				per = f.treePage
			}
			from, to := min((page-1)*per, len(all)), min(page*per, len(all))
			return map[string]any{"tree": all[from:to], "total_count": len(all), "page": page, "truncated": false}, nil
		}),
		f.tool("gitea.repo_get_single_commit", func(a map[string]any) (any, error) {
			p, ok := f.parents[str(a, "sha")]
			if !ok {
				return nil, &UpstreamError{Status: 404, Body: "not found"}
			}
			if p == "" {
				// A repository's first commit.
				return map[string]any{"sha": str(a, "sha"), "parents": []any{}}, nil
			}
			return map[string]any{"sha": str(a, "sha"), "parents": []any{map[string]any{"sha": p}}}, nil
		}),
		f.tool("gitea.repo_create_branch", func(a map[string]any) (any, error) {
			full := str(a, "owner") + "/" + str(a, "repo")
			body, _ := a["body"].(map[string]any)
			if bs := f.branches[full]; bs != nil {
				bs[str(body, "new_branch_name")] = true
			}
			return map[string]any{"name": str(body, "new_branch_name")}, nil
		}),
		f.tool("gitea.repo_get_combined_status_by_ref", func(a map[string]any) (any, error) {
			if st, ok := f.buildOf[str(a, "ref")]; ok {
				why, ok := f.buildWhy[str(a, "ref")]
				if !ok {
					why = "the build of " + str(a, "ref")
				}
				return map[string]any{"statuses": []any{map[string]any{"context": "hatchyard/build", "status": st, "description": why}}}, nil
			}
			if !f.built {
				return map[string]any{"statuses": []any{}}, nil
			}
			return map[string]any{"statuses": []any{map[string]any{"context": "hatchyard/build", "status": "success"}}}, nil
		}),
	}
	argo := []Tool{
		f.tool("argocd.app_create", func(a map[string]any) (any, error) {
			if f.argo[str(a, "name")] != nil {
				return nil, &UpstreamError{Status: 409, Body: "ArgoCD already has an application called " + str(a, "name") + " that deploys something else"}
			}
			app := argoApp(str(a, "name"), str(a, "project"), str(a, "namespace"), str(a, "repo_url"), str(a, "source_repo"))
			// As the real tool: pinned to the commit, marked with the change.
			app["spec"].(map[string]any)["source"].(map[string]any)["targetRevision"] = str(a, "revision")
			if n, _ := a["change"].(float64); n > 0 {
				app["metadata"].(map[string]any)["annotations"].(map[string]any)[changeAnnotation] = fmt.Sprint(int64(n))
			}
			f.argo[str(a, "name")] = app
			return app, nil
		}),
		// app_get and app_list are http-kind tools, as in
		// bundles/argocd/tools.yaml: the gateway's own HTTP executor calls
		// the fake ArgoCD API and wraps its answer as the real one does.
		f.httpTool(t, "argocd.app_get", "/api/v1/applications/{name}"),
		f.httpTool(t, "argocd.app_list", "/api/v1/applications"),
		f.tool("argocd.app_delete", func(a map[string]any) (any, error) {
			if a["cascade"] != true {
				delete(f.argo, str(a, "name"))
				f.forgot = append(f.forgot, str(a, "name"))
				return map[string]any{}, nil
			}
			delete(f.argo, str(a, "name"))
			f.deleted = append(f.deleted, str(a, "name"))
			return map[string]any{}, nil
		}),
	}
	noop := func(name string) Tool {
		return f.tool(name, func(map[string]any) (any, error) { return map[string]any{}, nil })
	}
	names := func(ts []Tool) []string {
		var out []string
		for _, t := range ts {
			out = append(out, t.Name)
		}
		return out
	}
	return []Bundle{
		{Name: "gitea", Tools: gitea, Scopes: map[string][]string{"read": names(gitea), "write": names(gitea), "propose": {"gitea.repo_change_files"}}},
		{Name: "argocd", Tools: argo, Scopes: map[string][]string{"read": names(argo)}},
		{Name: "registry", Tools: []Tool{noop("registry.list")}, Scopes: map[string][]string{"read": {"registry.list"}}},
		{Name: "rollouts", Tools: []Tool{noop("rollouts.list")}, Scopes: map[string][]string{"read": {"rollouts.list"}}},
	}
}

// templateHarness is an apps harness with the templates tools, a domain,
// and Gitea and ArgoCD as fakes.
func templateHarness(t *testing.T) (appsHarness, *fakeForge) {
	t.Helper()
	h := newAppsHarness(t)
	h.g.opts.Domain = "d.example"
	// What the build queue does when a change goes live, in memory.
	h.g.SetImageReleaser(&fakeImages{})
	ctx := context.Background()
	if err := h.g.RegisterBundle(ctx, TemplatesBundle(h.g)); err != nil {
		t.Fatal(err)
	}
	f := newFakeForge()
	for _, b := range f.bundles(t) {
		if err := h.g.RegisterBundle(ctx, b); err != nil {
			t.Fatalf("register %s: %v", b.Name, err)
		}
	}
	// The gateway's own repository edits (a copy's default branch).
	h.g.tmplImports.edit = func(_ context.Context, owner, repo string, body map[string]any) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.editFails {
			return fmt.Errorf("Gitea answered 500")
		}
		full := owner + "/" + repo
		f.edits = append(f.edits, body)
		if b := str(body, "default_branch"); b != "" {
			f.defaults[full] = b
		}
		if d := str(body, "description"); d != "" {
			f.repos[full] = d
		}
		return nil
	}
	return h, f
}

// agentRuns plays the agent for the next request: it must be of kind
// template with action, it is reported done, and the app gets state.
func (h appsHarness) agentRuns(t *testing.T, action, state string, status map[string]any) {
	t.Helper()
	// The install's repository, build and change come first: the runner
	// moves on until it hands the agent the cluster work.
	var req InstallRequest
	var ok bool
	var err error
	for range 100 {
		h.g.TemplateTick(context.Background())
		if req, ok, err = h.g.NextInstall(context.Background(), "agent", 20*time.Millisecond); ok || err != nil {
			break
		}
	}
	if err != nil || !ok {
		t.Fatalf("next: %v %v", ok, err)
	}
	if req.Kind != "template" || req.Action != action {
		t.Fatalf("handed out %s %s", req.Kind, req.Action)
	}
	if action == "add" && req.Template == nil {
		t.Fatal("an add without its work")
	}
	status["state"] = state
	if code, _, raw := h.do(t, h.agent, "POST", "/api/apps/"+req.App+"/status", status); code != http.StatusOK {
		t.Fatalf("report: %d %s", code, raw)
	}
	if _, err := h.g.ReportInstall(context.Background(), "agent", req.ID, InstallUpdate{State: "done"}); err != nil {
		t.Fatal(err)
	}
}

// serveAgent does the cluster work the runner asks the agent for, if it
// asks: placed, done.
func (h appsHarness) serveAgent(t *testing.T) {
	t.Helper()
	req, ok, err := h.g.NextInstall(context.Background(), "agent", time.Millisecond)
	if err != nil || !ok || req.Kind != "template" {
		return
	}
	if req.Action == "add" {
		if code, _, raw := h.do(t, h.agent, "POST", "/api/apps/"+req.App+"/status", map[string]any{"state": "running", "placed": true}); code != http.StatusOK {
			t.Fatalf("report: %d %s", code, raw)
		}
	}
	if _, err := h.g.ReportInstall(context.Background(), "agent", req.ID, InstallUpdate{State: "done"}); err != nil {
		t.Fatal(err)
	}
}

// ticksUntil runs the template runner until the run of app is in state.
func (h appsHarness) ticksUntil(t *testing.T, id, state string) *templateRun {
	t.Helper()
	for range 40 {
		time.Sleep(2 * time.Millisecond) // a copy runs in the background
		h.g.TemplateTick(context.Background())
		h.serveAgent(t)
		run, err := h.g.loadRun(id)
		if err != nil {
			t.Fatal(err)
		}
		if run == nil || run.State == state {
			return run
		}
	}
	run, _ := h.g.loadRun(id)
	t.Fatalf("the run did not reach %s: %+v", state, run)
	return nil
}

// An AI with templates:deploy installs the website template end to end,
// and with apps:admin removes it again, with the console's steps.
func TestTemplatesInstallOverMCP(t *testing.T) {
	h, f := templateHarness(t)
	ctx := context.Background()

	read := appsSession(t, h, "templates:read", "apps:deploy")
	if text, isErr := callText(t, read, "templates.install", map[string]any{"template": "website", "name": "acme"}); !isErr || !strings.Contains(text, "no grant") {
		t.Fatalf("installed without templates:deploy: %s", text)
	}
	if text, _ := callText(t, read, "templates.find", map[string]any{}); strings.Contains(text, "the usual way") {
		t.Fatalf("templates.find: %s", text)
	}
	ai := appsSession(t, h, "templates:deploy", "apps:admin")
	// Wrong inputs and app stacks are refused before anything is recorded.
	if text, isErr := callText(t, ai, "templates.install", map[string]any{"template": "website", "name": "acme", "inputs": map[string]any{"nope": "x"}}); !isErr || !strings.Contains(text, "takes no inputs") {
		t.Fatalf("unknown input: %s", text)
	}
	if text, isErr := callText(t, ai, "templates.install", map[string]any{"template": "marketing-kit", "name": "kit"}); !isErr || !strings.Contains(text, "apps.install") {
		t.Fatalf("app stack: %s", text)
	}
	text, isErr := callText(t, ai, "templates.install", map[string]any{"template": "website", "name": "acme"})
	if isErr || !strings.Contains(text, "has started") || !strings.Contains(text, `"template":"website"`) {
		t.Fatalf("install: %s", text)
	}
	a, err := h.g.AppByName(ctx, "acme")
	if err != nil || a.Template != "website" {
		t.Fatalf("record: %+v %v", a, err)
	}
	// The cluster work goes to the agent first.
	h.g.TemplateTick(ctx)
	h.agentRuns(t, "add", "running", map[string]any{"placed": true, "hosts": []string{"www.d.example"}})
	run := h.ticksUntil(t, a.ID, runDone)
	if run.State != runDone || !strings.Contains(run.Detail, "https://") && run.Detail == "" {
		t.Fatalf("run: %+v", run)
	}
	f.mu.Lock()
	desc, made := f.repos["yard/site"]
	files := f.files["yard/site"]
	app := f.argo["yard-site"]
	f.mu.Unlock()
	if !made || !strings.Contains(desc, repoMarker(a.ID)) {
		t.Fatalf("repository: %v %q", made, desc)
	}
	if files["index.html"] == nil || files[".hatchyard/pipeline.yaml"] == nil || files["Dockerfile"] == nil {
		var names []string
		for n := range files {
			names = append(names, n)
		}
		t.Fatalf("starter files: %v", names)
	}
	if app == nil || argoProject(app) != "app-acme" {
		t.Fatalf("ArgoCD application: %v", app)
	}
	text, _ = callText(t, ai, "apps.get", map[string]any{"name": "acme"})
	if !strings.Contains(text, `"progress":{"action":"install","state":"done"`) {
		t.Fatalf("apps.get: %s", text)
	}
	// Every tool call of the run is the asking key's, in the audit log.
	calls, _ := h.g.Calls(ctx, CallFilter{Tool: "gitea.repo_change_files", Limit: 10})
	if len(calls) != 1 || calls[0].KeyName != "ai-templates-deploy-apps-admin" || calls[0].Status != StatusOK {
		t.Fatalf("audit of the push: %+v", calls)
	}

	// A second install of the same name is refused.
	if text, isErr := callText(t, ai, "templates.install", map[string]any{"template": "website", "name": "acme"}); !isErr || !strings.Contains(text, "already exists") {
		t.Fatalf("second install: %s", text)
	}

	// Remove with purge: ArgoCD's application first, then the space, then
	// the record.
	text, isErr = callText(t, ai, "apps.remove", map[string]any{"name": "acme", "purge": true})
	if isErr || !strings.Contains(text, "remove is asked for") {
		t.Fatalf("remove: %s", text)
	}
	for range 3 {
		h.g.TemplateTick(ctx)
	}
	f.mu.Lock()
	deleted := strings.Join(f.deleted, ",")
	f.mu.Unlock()
	if deleted != "yard-site" {
		t.Fatalf("ArgoCD deletes: %q", deleted)
	}
	h.agentRuns(t, "remove", "removed", map[string]any{"purged": true})
	h.ticksUntil(t, a.ID, runDone)
	if _, err := h.g.AppByName(ctx, "acme"); err == nil {
		t.Fatal("the purged install's record is still there")
	}
	if run, _ := h.g.loadRun(a.ID); run != nil {
		t.Fatalf("the purged install's run is still there: %+v", run)
	}
	if text, _ := callText(t, ai, "apps.list", map[string]any{}); strings.Contains(text, "acme") {
		t.Fatalf("apps.list: %s", text)
	}
}

// A run that stops on a failed step says why, and templates.install again
// tries again from that step.
func TestTemplatesInstallRetriesAFailedStep(t *testing.T) {
	h, f := templateHarness(t)
	ctx := context.Background()
	ai := appsSession(t, h, "templates:deploy", "apps:read")
	if text, isErr := callText(t, ai, "templates.install", map[string]any{"template": "website", "name": "acme"}); isErr {
		t.Fatalf("install: %s", text)
	}
	a, _ := h.g.AppByName(ctx, "acme")
	h.g.TemplateTick(ctx)
	// The build never reports: past the step's deadline the run stops.
	f.mu.Lock()
	f.built = false
	f.mu.Unlock()
	for range 5 {
		h.g.TemplateTick(ctx)
	}
	clock := time.Now().Add(31 * time.Minute)
	h.g.opts.Now = func() time.Time { return clock }
	run := h.ticksUntil(t, a.ID, runFailed)
	if !strings.Contains(run.Detail, "did not finish within 30 minutes") {
		t.Fatalf("stopped: %+v", run)
	}
	text, _ := callText(t, ai, "apps.get", map[string]any{"name": "acme"})
	if !strings.Contains(text, `"state":"failed"`) {
		t.Fatalf("apps.get: %s", text)
	}
	f.mu.Lock()
	f.built = true
	f.mu.Unlock()
	if text, isErr := callText(t, ai, "templates.install", map[string]any{"template": "website", "name": "acme"}); isErr || !strings.Contains(text, "starts again") {
		t.Fatalf("again: %s", text)
	}
	if run := h.ticksUntil(t, a.ID, runDone); run.State != runDone {
		t.Fatalf("after the retry: %+v", run)
	}
}

// A template whose building blocks are not installed is refused, naming
// them, and nothing is recorded.
func TestTemplatesInstallNeedsItsBuildingBlocks(t *testing.T) {
	h := newAppsHarness(t)
	h.g.opts.Domain = "d.example"
	if err := h.g.RegisterBundle(context.Background(), TemplatesBundle(h.g)); err != nil {
		t.Fatal(err)
	}
	ai := appsSession(t, h, "templates:deploy")
	text, isErr := callText(t, ai, "templates.install", map[string]any{"template": "website", "name": "acme"})
	if !isErr || !strings.Contains(text, "building blocks that are not installed yet") || !strings.Contains(text, "gitea") {
		t.Fatalf("install: %s", text)
	}
	if _, err := h.g.AppByName(context.Background(), "acme"); err == nil {
		t.Fatal("a refused install was recorded")
	}
}

// A commit pushed to the branch while the install still follows the
// starter's build (an AI uploading its files right after the install) is
// the one the install follows: the starter's failed check does not stop
// the run.
func TestTemplatesInstallFollowsTheNewestPush(t *testing.T) {
	h, f := templateHarness(t)
	ctx := context.Background()
	ai := appsSession(t, h, "templates:deploy", "apps:read")
	f.mu.Lock()
	f.built = false
	f.mu.Unlock()
	if text, isErr := callText(t, ai, "templates.install", map[string]any{"template": "website", "name": "acme"}); isErr {
		t.Fatalf("install: %s", text)
	}
	a, _ := h.g.AppByName(ctx, "acme")
	buildStep := func() templateStep {
		run, err := h.g.loadRun(a.ID)
		if err != nil || run == nil {
			t.Fatalf("run: %+v %v", run, err)
		}
		i := slices.IndexFunc(run.Steps, func(s templateStep) bool { return s.Kind == stepBuild })
		if i < 0 {
			t.Fatalf("no build step: %+v", run.Steps)
		}
		return run.Steps[i]
	}
	for range 20 {
		h.g.TemplateTick(ctx)
		h.serveAgent(t)
		if strings.HasPrefix(buildStep().Ref, "sha:") {
			break
		}
	}
	sp := buildStep()
	starter := strings.TrimPrefix(sp.Ref, "sha:")
	if !strings.HasPrefix(sp.Ref, "sha:") || len(starter) != 40 {
		t.Fatalf("the build step follows no commit: %+v", sp)
	}
	newer := strings.Repeat("e", 40)
	f.mu.Lock()
	f.head["yard/site"] = [2]string{newer, "Upload the site"}
	f.buildOf = map[string]string{starter: "failure", newer: "success"}
	f.built = true
	f.mu.Unlock()
	if run := h.ticksUntil(t, a.ID, runDone); run.State != runDone {
		t.Fatalf("run: %+v", run)
	}
	if sp := buildStep(); sp.Ref != "built:"+newer {
		t.Fatalf("the build step followed %q, want the newest push %s", sp.Ref, newer)
	}
}

// A template install whose run stopped is not left looking like it is
// still setting up: apps.get and apps.list give the app the state that
// asks for the customer's input, with the run's reason as its message.
// Once templates.install starts the run again, and after it finishes, the
// app's own state is back.
func TestTemplatesStoppedInstallNeedsInput(t *testing.T) {
	h, f := templateHarness(t)
	ctx := context.Background()
	ai := appsSession(t, h, "templates:deploy", "apps:read")
	if text, isErr := callText(t, ai, "templates.install", map[string]any{"template": "website", "name": "acme"}); isErr {
		t.Fatalf("install: %s", text)
	}
	a, _ := h.g.AppByName(ctx, "acme")
	h.g.TemplateTick(ctx)
	f.mu.Lock()
	f.built = false
	f.mu.Unlock()
	for range 5 {
		h.g.TemplateTick(ctx)
	}
	clock := time.Now().Add(31 * time.Minute)
	h.g.opts.Now = func() time.Time { return clock }
	run := h.ticksUntil(t, a.ID, runFailed)

	type view struct {
		State    string `json:"state"`
		Message  string `json:"message"`
		Progress *struct {
			State string `json:"state"`
		} `json:"progress"`
	}
	get := func() view {
		t.Helper()
		text, isErr := callText(t, ai, "apps.get", map[string]any{"name": "acme"})
		var v view
		if isErr || json.Unmarshal([]byte(text), &v) != nil {
			t.Fatalf("apps.get: %s", text)
		}
		return v
	}
	text, isErr := callText(t, ai, "apps.list", map[string]any{})
	var list struct {
		Apps []view `json:"apps"`
	}
	if isErr || json.Unmarshal([]byte(text), &list) != nil || len(list.Apps) != 1 {
		t.Fatalf("apps.list: %s", text)
	}
	for name, v := range map[string]view{"apps.get": get(), "apps.list": list.Apps[0]} {
		if v.State != appNeedsInput || v.Message != run.Detail || v.Progress == nil || v.Progress.State != runFailed {
			t.Fatalf("%s of a stopped install: %+v, want state %s and message %q", name, v, appNeedsInput, run.Detail)
		}
	}

	// Tried again: the app is setting up again under its own state.
	f.mu.Lock()
	f.built = true
	f.mu.Unlock()
	if text, isErr := callText(t, ai, "templates.install", map[string]any{"template": "website", "name": "acme"}); isErr || !strings.Contains(text, "starts again") {
		t.Fatalf("again: %s", text)
	}
	a, _ = h.g.AppByName(ctx, "acme")
	if v := get(); v.State != a.State || v.State == appNeedsInput || v.Message == run.Detail {
		t.Fatalf("apps.get of a retried install: %+v, want its own state %q", v, a.State)
	}
	h.ticksUntil(t, a.ID, runDone)
	a, _ = h.g.AppByName(ctx, "acme")
	if v := get(); v.State != a.State || v.State == appNeedsInput || v.Progress == nil || v.Progress.State != runDone {
		t.Fatalf("apps.get of a finished install: %+v, want its own state %q", v, a.State)
	}
}

// apps.remove deletes only the ArgoCD applications the install made: an
// application under a name the plan holds that deploys something else
// (another install's, made under the same name meanwhile), and one that
// only deploys into the install's namespace, are left alone.
func TestTemplatesRemoveLeavesOtherArgoAppsAlone(t *testing.T) {
	h, f := templateHarness(t)
	ctx := context.Background()
	ai := appsSession(t, h, "templates:deploy", "apps:admin")
	if text, isErr := callText(t, ai, "templates.install", map[string]any{"template": "website", "name": "acme"}); isErr {
		t.Fatalf("install: %s", text)
	}
	a, _ := h.g.AppByName(ctx, "acme")
	h.g.TemplateTick(ctx)
	h.agentRuns(t, "add", "running", map[string]any{"placed": true})
	h.ticksUntil(t, a.ID, runDone)

	f.mu.Lock()
	// yard-site is now another install's, and something else deploys into
	// app-acme from the default project.
	f.argo["yard-site"] = argoApp("yard-site", "app-other", "app-other", "https://gitea.d.example/yard/site.git", "yard/site")
	f.argo["intruder"] = argoApp("intruder", "default", "app-acme", "https://git.example.com/x.git", "")
	f.mu.Unlock()

	before, _ := h.g.Calls(ctx, CallFilter{Tool: "argocd.app_get", Limit: 100})
	if text, isErr := callText(t, ai, "apps.remove", map[string]any{"name": "acme", "purge": true}); isErr {
		t.Fatalf("remove: %s", text)
	}
	for range 3 {
		h.g.TemplateTick(ctx)
	}
	// The remove read ArgoCD's list and looked at yard-site itself before
	// leaving it alone.
	if after, _ := h.g.Calls(ctx, CallFilter{Tool: "argocd.app_get", Limit: 100}); len(after) <= len(before) {
		t.Fatalf("the remove never read yard-site: %d app_get calls before, %d after", len(before), len(after))
	}
	f.mu.Lock()
	deleted := strings.Join(f.deleted, ",")
	_, site := f.argo["yard-site"]
	_, intruder := f.argo["intruder"]
	f.mu.Unlock()
	if deleted != "" || !site || !intruder {
		t.Fatalf("ArgoCD deletes: %q (yard-site kept %v, intruder kept %v)", deleted, site, intruder)
	}
	run, _ := h.g.loadRun(a.ID)
	if run == nil || run.Steps[1].State != runDone {
		t.Fatalf("the undeploy step: %+v", run)
	}
}

// When Gitea or ArgoCD cannot be read, the install's names cannot be
// checked, so it is refused and nothing is recorded.
func TestTemplatesInstallRefusedWhenNamesCannotBeChecked(t *testing.T) {
	h, f := templateHarness(t)
	f.mu.Lock()
	f.listFails = true
	f.mu.Unlock()
	ai := appsSession(t, h, "templates:deploy")
	text, isErr := callText(t, ai, "templates.install", map[string]any{"template": "website", "name": "acme"})
	if !isErr || !strings.Contains(text, "could not be read just now") {
		t.Fatalf("install: %s", text)
	}
	if _, err := h.g.AppByName(context.Background(), "acme"); err == nil {
		t.Fatal("a refused install was recorded")
	}
}

// A template install the console made has no plan in the gateway: an AI
// cannot tell its ArgoCD applications, so apps.remove refuses it.
func TestTemplatesRemoveRefusesAConsoleInstall(t *testing.T) {
	h, f := templateHarness(t)
	ctx := context.Background()
	a, err := h.g.createTemplateApp(ctx, "console", AppInput{Name: "acme", Template: "website", CreatedBy: "console"})
	if err != nil {
		t.Fatal(err)
	}
	ai := appsSession(t, h, "apps:admin")
	text, isErr := callText(t, ai, "apps.remove", map[string]any{"name": "acme"})
	if !isErr || !strings.Contains(text, "installed in the console") {
		t.Fatalf("remove: %s", text)
	}
	if run, _ := h.g.loadRun(a.ID); run != nil {
		t.Fatalf("a run was recorded: %+v", run)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.deleted) > 0 {
		t.Fatalf("ArgoCD deletes: %v", f.deleted)
	}
}

// The install reads ArgoCD's applications through the http-kind
// argocd.app_list: a name ArgoCD already gives to something else is not
// planned again.
func TestTemplatesInstallAvoidsTakenArgoNames(t *testing.T) {
	h, f := templateHarness(t)
	ctx := context.Background()
	f.mu.Lock()
	f.argo["yard-site"] = argoApp("yard-site", "app-other", "app-other", "https://git.example.com/other.git", "other/site")
	f.mu.Unlock()
	ai := appsSession(t, h, "templates:deploy", "apps:read")
	if text, isErr := callText(t, ai, "templates.install", map[string]any{"template": "website", "name": "acme"}); isErr {
		t.Fatalf("install: %s", text)
	}
	a, _ := h.g.AppByName(ctx, "acme")
	h.g.TemplateTick(ctx)
	h.agentRuns(t, "add", "running", map[string]any{"placed": true})
	h.ticksUntil(t, a.ID, runDone)
	f.mu.Lock()
	defer f.mu.Unlock()
	if p := argoProject(f.argo["yard-site"]); p != "app-other" {
		t.Fatalf("the other application was taken over: project %q", p)
	}
	ours := 0
	for _, app := range f.argo {
		if argoProject(app) == "app-acme" {
			ours++
		}
	}
	if ours != 1 {
		t.Fatalf("the install's ArgoCD applications: %d of %d", ours, len(f.argo))
	}
}

// runTool hands back the body of an http-kind tool's answer, a 404 as
// "not there", and another status as a plain error.
func TestRunToolReadsHTTPAnswers(t *testing.T) {
	h, f := templateHarness(t)
	ctx := context.Background()
	f.mu.Lock()
	f.argo["one"] = argoApp("one", "app-x", "app-x", "https://git.example.com/x.git", "yard/x")
	f.mu.Unlock()
	out, err := h.g.runTool(ctx, "test", "argocd.app_get", map[string]any{"name": "one"})
	if err != nil || argoProject(out) != "app-x" {
		t.Fatalf("app_get: %v %v", out, err)
	}
	out, err = h.g.runTool(ctx, "test", "argocd.app_list", map[string]any{})
	if items, _ := out["items"].([]any); err != nil || len(items) != 1 {
		t.Fatalf("app_list: %v %v", out, err)
	}
	if _, err := h.g.runTool(ctx, "test", "argocd.app_get", map[string]any{"name": "none"}); !isNotThere(err) {
		t.Fatalf("a missing application: %v", err)
	}
	f.mu.Lock()
	f.listFails = true
	f.mu.Unlock()
	if _, err := h.g.runTool(ctx, "test", "argocd.app_list", map[string]any{}); err == nil || isNotThere(err) {
		t.Fatalf("ArgoCD down: %v", err)
	}
	for _, c := range []struct {
		raw     string
		ok      bool
		notThis bool
	}{
		{`{"status":200,"body":{"a":1}}`, true, false},
		{`{"status":404,"body":"x"}`, false, true},
		{`{"status":500,"body":"x"}`, false, false},
		{`{"a":1}`, false, false},
	} {
		body, err := httpToolBody("argocd.app_get", json.RawMessage(c.raw))
		if (err == nil) != c.ok || isNotThere(err) != c.notThis || (c.ok && string(body) != `{"a":1}`) {
			t.Fatalf("%s: %s %v", c.raw, body, err)
		}
	}
}

// apps.remove keeping the data forgets the install's ArgoCD applications
// (no cascade: what they deployed, its volumes included, stays for the
// box, which stops what ran and keeps the volumes) and never deletes them
// with cascade.
func TestTemplatesRemoveKeepingDataForgetsArgoApps(t *testing.T) {
	h, f := templateHarness(t)
	ctx := context.Background()
	ai := appsSession(t, h, "templates:deploy", "apps:admin")
	if text, isErr := callText(t, ai, "templates.install", map[string]any{"template": "website", "name": "acme"}); isErr {
		t.Fatalf("install: %s", text)
	}
	a, _ := h.g.AppByName(ctx, "acme")
	h.g.TemplateTick(ctx)
	h.agentRuns(t, "add", "running", map[string]any{"placed": true})
	h.ticksUntil(t, a.ID, runDone)
	f.mu.Lock()
	var ours []string
	for n, app := range f.argo {
		if argoProject(app) == a.Namespace {
			ours = append(ours, n)
		}
	}
	f.mu.Unlock()
	if len(ours) == 0 {
		t.Fatal("the install made no ArgoCD application")
	}
	if text, isErr := callText(t, ai, "apps.remove", map[string]any{"name": "acme", "purge": false}); isErr {
		t.Fatalf("remove: %s", text)
	}
	for range 3 {
		h.g.TemplateTick(ctx)
	}
	f.mu.Lock()
	deleted, forgot := strings.Join(f.deleted, ","), f.forgot
	f.mu.Unlock()
	if deleted != "" || len(forgot) != len(ours) {
		t.Fatalf("cascade deletes %q, forgotten %v, the install's %v", deleted, forgot, ours)
	}
	// The removal the agent is handed keeps the data: it stops what ran
	// and keeps the volumes (engine.Remove without purge).
	r, ok, err := h.g.NextInstall(ctx, "agent", 20*time.Millisecond)
	if err != nil || !ok || r.Action != "remove" || r.Purge {
		t.Fatalf("the removal handed on: %+v %v %v", r, ok, err)
	}
}

// A build whose scan found things to review posts "warning" on its commit:
// the version can go live, so the install's build step is done, not left
// waiting.
func TestTemplatesInstallBuildWarningIsBuilt(t *testing.T) {
	h, f := templateHarness(t)
	ctx := context.Background()
	ai := appsSession(t, h, "templates:deploy", "apps:read")
	f.mu.Lock()
	f.built = false
	f.mu.Unlock()
	if text, isErr := callText(t, ai, "templates.install", map[string]any{"template": "website", "name": "acme"}); isErr {
		t.Fatalf("install: %s", text)
	}
	a, _ := h.g.AppByName(ctx, "acme")
	var sha string
	for range 20 {
		h.g.TemplateTick(ctx)
		h.serveAgent(t)
		run, _ := h.g.loadRun(a.ID)
		if i := slices.IndexFunc(run.Steps, func(s templateStep) bool { return s.Kind == stepBuild }); i >= 0 && strings.HasPrefix(run.Steps[i].Ref, "sha:") {
			sha = strings.TrimPrefix(run.Steps[i].Ref, "sha:")
			break
		}
	}
	if sha == "" {
		t.Fatal("the build step follows no commit")
	}
	f.mu.Lock()
	f.buildOf = map[string]string{sha: "warning"}
	f.built = true
	f.mu.Unlock()
	if run := h.ticksUntil(t, a.ID, runDone); run.State != runDone {
		t.Fatalf("run: %+v", run)
	}
}
