package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	stdio "io"
	"net/http"
	"os/exec"
	"strings"
	"time"
)

// giteaOps are the Gitea operations connect exposes by default: enough for an
// AI to find, create and change repositories and open pull requests and issues.
var giteaOps = []string{
	"userGetCurrent", "userCurrentListRepos", "orgListRepos", "createOrgRepo", "createCurrentUserRepo",
	"repoGet", "repoListBranches", "repoGetContents", "repoCreateFile", "repoUpdateFile", "repoDeleteFile",
	"repoCreatePullRequest", "repoListPullRequests", "issueCreateIssue", "issueListIssues",
}

// giteaTokenScopes are what the dedicated Gitea user's token may do.
var giteaTokenScopes = []string{"write:repository", "write:organization", "write:issue", "read:user"}

const giteaUser = "hatchyard-gateway"

// runCommand runs an external program; tests replace it.
var runCommand = func(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Stdout, cmd.Stderr = nil, nil
	return cmd.Run()
}

// connectGitea is `connect gitea --url <gitea>`: like the Gitea bundle's setup
// job, but for a Gitea that Hatchyard did not install. It asks once for an
// admin sign-in in the terminal, makes a dedicated user and a scoped token
// with it, stores the token in the gateway, registers the tools, and forgets
// the admin password. Nobody handles a token.
func connectGitea(gf gatewayFlags, giteaURL string, include []string, io IO) int {
	giteaURL = strings.TrimRight(giteaURL, "/")
	if !strings.HasPrefix(giteaURL, "https://") && !strings.HasPrefix(giteaURL, "http://") {
		return fail(io, fmt.Errorf("--url must be the Gitea's address, like https://git.example.com"))
	}
	if len(include) == 0 {
		include = giteaOps
	}
	c, err := gf.client()
	if err != nil {
		return fail(io, err)
	}
	fmt.Fprintf(io.Stderr, "Sign in to %s once as an administrator so Hatchyard can make its own user there.\nGitea admin username: ", giteaURL)
	reader := bufio.NewReader(Stdin)
	user, _ := reader.ReadString('\n')
	fmt.Fprint(io.Stderr, "Gitea admin password (not shown): ")
	pass, _ := reader.ReadString('\n')
	user, pass = strings.TrimSpace(user), strings.TrimRight(pass, "\r\n")
	if user == "" || pass == "" {
		return fail(io, fmt.Errorf("the admin sign-in was empty; nothing was changed"))
	}
	admin := "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass))
	pass = ""
	hc := &http.Client{Timeout: 60 * time.Second}
	post := func(path string, body any, out any) error {
		b, _ := json.Marshal(body)
		req, err := http.NewRequest("POST", giteaURL+"/api/v1"+path, bytes.NewReader(b))
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", admin)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		resp, err := hc.Do(req)
		if err != nil {
			return fmt.Errorf("the Gitea at %s could not be reached", giteaURL)
		}
		defer resp.Body.Close()
		data, _ := stdio.ReadAll(stdio.LimitReader(resp.Body, 1<<20))
		if resp.StatusCode == 401 || resp.StatusCode == 403 {
			return fmt.Errorf("the Gitea did not accept that sign-in as an administrator (status %d)", resp.StatusCode)
		}
		if resp.StatusCode == 422 && strings.Contains(string(data), "already") {
			return errAlreadyExists
		}
		if resp.StatusCode < 200 || resp.StatusCode > 299 {
			return fmt.Errorf("the Gitea answered %d to %s: %s", resp.StatusCode, path, firstLine(string(data)))
		}
		if out != nil {
			return json.Unmarshal(data, out)
		}
		return nil
	}
	// A dedicated user with a random password nobody keeps: the token is the only way in.
	rnd := make([]byte, 24)
	readRandom(rnd)
	err = post("/admin/users", map[string]any{"username": giteaUser, "email": giteaUser + "@hatchyard.invalid", "password": base64.RawURLEncoding.EncodeToString(rnd) + "Aa1!",
		"must_change_password": false, "send_notify": false, "login_name": giteaUser, "source_id": 0}, nil)
	if err != nil && err != errAlreadyExists {
		return fail(io, err)
	}
	var tok struct {
		SHA1 string `json:"sha1"`
	}
	if err := post("/users/"+giteaUser+"/tokens", map[string]any{"name": "hatchyard-gateway-" + time.Now().UTC().Format("20060102-150405"), "scopes": giteaTokenScopes}, &tok); err != nil {
		return fail(io, err)
	}
	admin = ""
	if tok.SHA1 == "" {
		return fail(io, fmt.Errorf("the Gitea made no token"))
	}
	ctx := context.Background()
	if err := c.PutSecret(ctx, "gitea", "api-token", []byte(tok.SHA1)); err != nil {
		return fail(io, err)
	}
	tok.SHA1 = ""
	fmt.Fprintf(io.Stdout, "Made the Gitea user %s with its own token; the token is stored in the gateway and nowhere else.\n", giteaUser)
	// Now the tools, as any OpenAPI connect.
	return connectOpenAPI(gf, "gitea", giteaURL+"/swagger.v1.json", giteaURL+"/api/v1", "Authorization", "token ", "api-token", include, nil, io)
}

var errAlreadyExists = fmt.Errorf("already exists")
