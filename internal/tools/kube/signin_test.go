package kube

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The sign-in Secret is patched by name in the block's own namespace, with
// the values in the body only; any other namespace is refused before a
// call, and an error never holds the secret.
func TestSigninSecrets(t *testing.T) {
	type got struct{ method, path, ctype, body string }
	var calls []got
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		calls = append(calls, got{r.Method, r.URL.Path, r.Header.Get("Content-Type"), string(b)})
		w.WriteHeader(status)
		w.Write([]byte(`{"kind":"Status","message":"nope ` + string(b) + `"}`))
	}))
	t.Cleanup(srv.Close)
	tokenFile := filepath.Join(t.TempDir(), "token")
	os.WriteFile(tokenFile, []byte("sa-token\n"), 0o600)
	e, err := New(srv.URL, tokenFile, "", srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	s := SigninSecrets{E: e}
	ctx := context.Background()
	const secret = "the-client-secret-value"

	if err := s.PutSigninSecret(ctx, "gitea", "b7-gitea", secret); err != nil {
		t.Fatal(err)
	}
	c := calls[0]
	if c.method != "PATCH" || c.path != "/api/v1/namespaces/gitea/secrets/hatchyard-signin" || c.ctype != "application/merge-patch+json" {
		t.Fatalf("call: %+v", c)
	}
	var body struct {
		Data map[string]string `json:"data"`
	}
	json.Unmarshal([]byte(c.body), &body)
	key, _ := base64.StdEncoding.DecodeString(body.Data["key"])
	sec, _ := base64.StdEncoding.DecodeString(body.Data["secret"])
	if string(key) != "b7-gitea" || string(sec) != secret {
		t.Fatalf("data: %s", c.body)
	}

	if err := s.ClearSigninSecret(ctx, "jenkins"); err != nil {
		t.Fatal(err)
	}
	if c := calls[1]; c.path != "/api/v1/namespaces/jenkins/secrets/hatchyard-signin" || c.body != `{"data":{"key":null,"secret":null}}` {
		t.Fatalf("clear: %+v", c)
	}

	// Only the blocks' own namespaces.
	for _, ns := range []string{"hatchyard", "kube-system", "app-chat", "gitea/../x"} {
		if err := s.PutSigninSecret(ctx, ns, "id", secret); err == nil {
			t.Fatalf("%s was written", ns)
		}
	}
	if len(calls) != 2 {
		t.Fatalf("calls: %d", len(calls))
	}

	// A refusal names no value; a Secret already gone is cleared.
	b64 := base64.StdEncoding.EncodeToString([]byte(secret))
	for _, st := range []int{http.StatusForbidden, http.StatusUnprocessableEntity, http.StatusInternalServerError} {
		status = st
		err = s.PutSigninSecret(ctx, "gitea", "b7-gitea", secret)
		if err == nil || strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), b64) {
			t.Fatalf("refused %d: %v", st, err)
		}
	}
	status = http.StatusNotFound
	if err := s.ClearSigninSecret(ctx, "gitea"); err != nil {
		t.Fatalf("gone: %v", err)
	}
}
