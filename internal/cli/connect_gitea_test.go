package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

// fakeGitea answers the swagger document and the few admin calls connect uses
// to make a dedicated user and token: create user, create token for user.
type fakeGitea struct {
	mu          sync.Mutex
	adminAuth   []string
	users       []map[string]any
	tokenScopes []string
}

func (f *fakeGitea) server(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/swagger.v1.json", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(swaggerDoc)) })
	mux.HandleFunc("/api/v1/admin/users", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.adminAuth = append(f.adminAuth, r.Header.Get("Authorization"))
		var u map[string]any
		json.NewDecoder(r.Body).Decode(&u)
		f.users = append(f.users, u)
		w.WriteHeader(201)
		json.NewEncoder(w).Encode(map[string]any{"id": 7, "login": u["username"]})
	})
	mux.HandleFunc("/api/v1/users/hatchyard-gateway/tokens", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.adminAuth = append(f.adminAuth, r.Header.Get("Authorization"))
		var body struct {
			Name   string   `json:"name"`
			Scopes []string `json:"scopes"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		f.tokenScopes = body.Scopes
		w.WriteHeader(201)
		json.NewEncoder(w).Encode(map[string]any{"id": 1, "name": body.Name, "sha1": "gitea-token-minted-for-the-gateway"})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestConnectGiteaMintsItsOwnTokenFromAnAdminSignIn(t *testing.T) {
	g := cliHarness(t)
	fg := &fakeGitea{}
	srv := fg.server(t)
	old := Stdin
	Stdin = strings.NewReader("root\nadmin-pass-typed-once\n")
	t.Cleanup(func() { Stdin = old })
	code, out, errOut := run(t, "connect", "gitea", "--url", srv.URL, "--include", "repoGet,createOrgRepo")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	for _, leak := range []string{"admin-pass-typed-once", "gitea-token-minted"} {
		if strings.Contains(out, leak) || strings.Contains(errOut, leak) {
			t.Fatalf("a secret reached the output: %s %s", out, errOut)
		}
	}
	if !strings.Contains(out, "hatchyard-gateway") || !strings.Contains(out, "gitea.repo_get") {
		t.Fatalf("output = %s", out)
	}
	// The admin sign-in was used for the two admin calls only, as basic auth.
	if len(fg.adminAuth) != 2 || !strings.HasPrefix(fg.adminAuth[0], "Basic ") {
		t.Fatalf("admin calls = %v", fg.adminAuth)
	}
	if len(fg.users) != 1 || fg.users[0]["username"] != "hatchyard-gateway" || fg.users[0]["must_change_password"] != false {
		t.Fatalf("user = %v", fg.users)
	}
	if strings.Join(fg.tokenScopes, ",") != "write:repository,write:organization,write:issue,read:user" {
		t.Fatalf("token scopes = %v", fg.tokenScopes)
	}
	// The minted token is in the gateway's store under the bundle.
	ctx := context.Background()
	operator, _, _ := g.CreateKey(ctx, "ops2", []string{"operator"})
	c := client.New(gatewayURLFromEnv(t), operator)
	v, err := c.GetSecret(ctx, "gitea", "api-token")
	if err != nil || string(v) != "gitea-token-minted-for-the-gateway" {
		t.Fatalf("stored token = %q %v", v, err)
	}
	tool, ok := g.Tool("gitea.create_org_repo")
	if !ok || !strings.Contains(string(tool.Upstream), srv.URL+"/api/v1") || !strings.Contains(string(tool.Upstream), `"prefix":"token "`) {
		t.Fatalf("upstream = %s", tool.Upstream)
	}
}

func TestConnectGiteaRefusesAnEmptySignIn(t *testing.T) {
	cliHarness(t)
	fg := &fakeGitea{}
	srv := fg.server(t)
	old := Stdin
	Stdin = strings.NewReader("\n\n")
	t.Cleanup(func() { Stdin = old })
	code, _, errOut := run(t, "connect", "gitea", "--url", srv.URL, "--include", "repoGet")
	if code != 1 || !strings.Contains(errOut, "sign-in") {
		t.Fatalf("exit %d: %q", code, errOut)
	}
	if len(fg.users) != 0 {
		t.Fatal("a user was created without a sign-in")
	}
}

func TestKeysCreateCanRegisterWithClaudeCode(t *testing.T) {
	cliHarness(t)
	var ran [][]string
	old := runCommand
	runCommand = func(name string, args ...string) error {
		ran = append(ran, append([]string{name}, args...))
		return nil
	}
	t.Cleanup(func() { runCommand = old })
	code, out, errOut := run(t, "keys", "create", "--name", "claude", "--grant", "fake:read", "--claude-code")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if strings.Contains(out, "hy_") {
		t.Fatalf("the key was printed although Claude Code took it: %s", out)
	}
	if !strings.Contains(out, "Claude Code") {
		t.Fatalf("output = %s", out)
	}
	if len(ran) != 1 || ran[0][0] != "claude" || ran[0][1] != "mcp" || ran[0][2] != "add" {
		t.Fatalf("claude mcp add not run: %v", ran)
	}
	joined := strings.Join(ran[0], " ")
	if !strings.Contains(joined, "--transport http") || !strings.Contains(joined, "/mcp") || !strings.Contains(joined, "Authorization: Bearer hy_") {
		t.Fatalf("claude mcp add args = %s", joined)
	}
}
