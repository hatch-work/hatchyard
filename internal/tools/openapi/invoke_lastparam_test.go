package openapi

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// pathServer records the escaped path of each request.
func pathServer(t *testing.T) (*httptest.Server, *string) {
	t.Helper()
	var raw string
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw = r.URL.EscapedPath()
		io.WriteString(w, `{}`)
	}))
	t.Cleanup(s.Close)
	return s, &raw
}

var contentsParams = []Param{{"owner", "path"}, {"repo", "path"}, {"filepath", "path"}}

// A file path parameter at the end of the path, such as Gitea's {filepath},
// may hold several segments; each is escaped on its own.
func TestInvokeLastPathParamKeepsSlashes(t *testing.T) {
	s, raw := pathServer(t)
	u := up(s.URL, "GET", "/repos/{owner}/{repo}/contents/{filepath}", contentsParams, nil)
	for arg, want := range map[string]string{
		"src/main.go":     "/repos/o/r/contents/src/main.go",
		"main.go":         "/repos/o/r/contents/main.go",
		"a b/c?d#e%f.txt": "/repos/o/r/contents/a%20b/c%3Fd%23e%25f.txt",
	} {
		args, _ := json.Marshal(map[string]string{"owner": "o", "repo": "r", "filepath": arg})
		if _, err := (Executor{}).Invoke(context.Background(), u, "", args); err != nil {
			t.Fatalf("%q: %v", arg, err)
		}
		if *raw != want {
			t.Errorf("%q: path %q, want %q", arg, *raw, want)
		}
	}
}

func TestInvokeLastPathParamRefusesBadSegments(t *testing.T) {
	u := up("http://127.0.0.1:1", "GET", "/repos/{owner}/{repo}/contents/{filepath}", contentsParams, nil)
	for _, arg := range []string{"src/../x", "../x", "src/./x", "a//b", "/abs", "dir/", "", ".", ".."} {
		args, _ := json.Marshal(map[string]string{"owner": "o", "repo": "r", "filepath": arg})
		_, err := (Executor{}).Invoke(context.Background(), u, "", args)
		if err == nil || !strings.Contains(err.Error(), `argument "filepath" is not a valid path`) {
			t.Errorf("%q: got %v", arg, err)
		}
	}
}

// A parameter with something after it is still one escaped segment.
func TestInvokeMiddlePathParamEscapesSlash(t *testing.T) {
	s, raw := pathServer(t)
	u := up(s.URL, "GET", "/repos/{owner}/{repo}/contents/{filepath}", contentsParams, nil)
	args, _ := json.Marshal(map[string]string{"owner": "o", "repo": "a/b", "filepath": "f"})
	if _, err := (Executor{}).Invoke(context.Background(), u, "", args); err != nil {
		t.Fatal(err)
	}
	if *raw != "/repos/o/a%2Fb/contents/f" {
		t.Errorf("path %q", *raw)
	}
	// Followed by a suffix in the same segment: not last either.
	u = up(s.URL, "GET", "/files/{name}.json", []Param{{"name", "path"}}, nil)
	args, _ = json.Marshal(map[string]string{"name": "x/y"})
	if _, err := (Executor{}).Invoke(context.Background(), u, "", args); err != nil {
		t.Fatal(err)
	}
	if *raw != "/files/x%2Fy.json" {
		t.Errorf("path %q", *raw)
	}
}

var repoParams = []Param{{"owner", "path"}, {"repo", "path"}}

// A last parameter that is not a file path is one segment: repo "r/keys/5"
// must not reach DELETE /repos/o/r/keys/5.
func TestInvokeLastNonFileParamEscapesSlash(t *testing.T) {
	s, raw := pathServer(t)
	for _, method := range []string{"GET", "DELETE"} {
		u := up(s.URL, method, "/repos/{owner}/{repo}", repoParams, nil)
		for arg, want := range map[string]string{
			"r/keys/5":                             "/repos/o/r%2Fkeys%2F5",
			"r/actions/runners/registration-token": "/repos/o/r%2Factions%2Frunners%2Fregistration-token",
			"r/..":                                 "/repos/o/r%2F..",
		} {
			args, _ := json.Marshal(map[string]string{"owner": "o", "repo": arg})
			if _, err := (Executor{}).Invoke(context.Background(), u, "", args); err != nil {
				t.Fatalf("%s %q: %v", method, arg, err)
			}
			if *raw != want {
				t.Errorf("%s %q: path %q, want %q", method, arg, *raw, want)
			}
		}
	}
	// Gitea's branch name is last too, and is one segment.
	u := up(s.URL, "GET", "/repos/{owner}/{repo}/branches/{branch}",
		append(repoParams, Param{"branch", "path"}), nil)
	args, _ := json.Marshal(map[string]string{"owner": "o", "repo": "r", "branch": "feature/x"})
	if _, err := (Executor{}).Invoke(context.Background(), u, "", args); err != nil {
		t.Fatal(err)
	}
	if *raw != "/repos/o/r/branches/feature%2Fx" {
		t.Errorf("path %q", *raw)
	}
}

func TestInvokeLastNonFileParamRefusesDotSegments(t *testing.T) {
	u := up("http://127.0.0.1:1", "DELETE", "/repos/{owner}/{repo}", repoParams, nil)
	for _, arg := range []string{"..", ".", ""} {
		args, _ := json.Marshal(map[string]string{"owner": "o", "repo": arg})
		_, err := (Executor{}).Invoke(context.Background(), u, "", args)
		if err == nil || !strings.Contains(err.Error(), `argument "repo" is not a valid path segment`) {
			t.Errorf("%q: got %v", arg, err)
		}
	}
}

// Only a file path name filling the whole last segment keeps its slashes.
func TestKeepsSlashes(t *testing.T) {
	for _, c := range []struct {
		template, name string
		want           bool
	}{
		{"/repos/{owner}/{repo}/contents/{filepath}", "filepath", true},
		{"/repos/{owner}/{repo}/raw/{filepath}", "filepath", true},
		{"/files/{path}", "path", true},
		{"/repos/{owner}/{repo}", "repo", false},
		{"/repos/{owner}/{repo}/git/trees/{sha}", "sha", false},
		{"/files/{path}.json", "path", false},
		{"/files/x{path}", "path", false},
		{"/files/{path}/meta", "path", false},
		{"/{filepath}/x", "filepath", false},
	} {
		if got := keepsSlashes(c.template, c.name); got != c.want {
			t.Errorf("keepsSlashes(%q, %q) = %v, want %v", c.template, c.name, got, c.want)
		}
	}
}
