package registrar

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/registrar/registrartest"
)

// newClient is a sandbox client talking to the fake.
func newClient(t *testing.T) (*Client, *registrartest.Server) {
	t.Helper()
	fake := registrartest.New(t)
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte(registrartest.DefaultToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := New(Config{User: "example", TokenFile: tokenFile, BaseURL: fake.URL()})
	if err != nil {
		t.Fatal(err)
	}
	c.sleepFn = func(context.Context, time.Duration) error { return nil }
	return c, fake
}

// stub answers every call with status and body (for error-path tests).
func stub(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("stub-token-abcdef"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := New(Config{User: "example", TokenFile: tokenFile, BaseURL: ts.URL})
	if err != nil {
		t.Fatal(err)
	}
	c.sleepFn = func(context.Context, time.Duration) error { return nil }
	return c
}

// newStubServer returns the URL of a server answering with h.
func newStubServer(t *testing.T, h http.HandlerFunc) string {
	t.Helper()
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	return ts.URL
}
