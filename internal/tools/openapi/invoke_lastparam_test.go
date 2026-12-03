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

// A path parameter at the end of the path, such as Gitea's file path, may
// hold several segments; each is escaped on its own.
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
