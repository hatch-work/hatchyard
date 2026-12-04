package kube

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// The setup proxy reaches an app only in a namespace named app-<name>,
// made by Hatchyard and labelled with that app's id.
func TestAppNamespaceOwned(t *testing.T) {
	const id = "0123456789abcdef0123456789abcdef"
	mux := http.NewServeMux()
	ns := func(name, body string) {
		mux.HandleFunc("/api/v1/namespaces/"+name, func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(body)) })
	}
	ns("app-status", `{"metadata":{"name":"app-status","labels":{"app.kubernetes.io/managed-by":"hatchyard","hatchyard.dev/app-id":"`+id+`"}}}`)
	ns("app-other", `{"metadata":{"name":"app-other","labels":{"app.kubernetes.io/managed-by":"hatchyard","hatchyard.dev/app-id":"ffffffffffffffffffffffffffffffff"}}}`)
	ns("app-hand", `{"metadata":{"name":"app-hand","labels":{"hatchyard.dev/app-id":"`+id+`"}}}`)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	tokenFile := filepath.Join(t.TempDir(), "token")
	os.WriteFile(tokenFile, []byte("t"), 0o600)
	e, err := New(srv.URL, tokenFile, "", srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := e.AppNamespaceOwned(ctx, "app-status", id); err != nil {
		t.Fatalf("own namespace refused: %v", err)
	}
	for _, n := range []string{"app-other", "app-hand", "app-missing", "kube-system", "hatchyard", "default", "gitea", "app-"} {
		if err := e.AppNamespaceOwned(ctx, n, id); err == nil {
			t.Errorf("%s accepted", n)
		}
	}
	if err := e.AppNamespaceOwned(ctx, "app-status", "not-an-id"); err == nil {
		t.Error("a bad id was accepted")
	}
}
