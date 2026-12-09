package client_test

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway/client"
	"github.com/hatch-work/hatchyard/internal/obs"
)

func TestClientRecentLogs(t *testing.T) {
	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })
	_, shutdown := obs.Setup(obs.Options{Component: "gateway", Version: "test", Format: "json", Out: &bytes.Buffer{}})
	t.Cleanup(shutdown)
	c, _ := harness(t)
	ctx := context.Background()
	slog.Warn("a warning", "kind", "sleep")
	slog.Error("an error", "kind", "deploy", "err", "it broke")

	errs, err := c.RecentLogs(ctx, "", 0)
	if err != nil || len(errs) != 1 || errs[0].Msg != "an error" || errs[0].Kind != "deploy" || errs[0].Err != "it broke" {
		t.Fatalf("errors: %+v %v", errs, err)
	}
	all, err := c.RecentLogs(ctx, "warn", 10)
	if err != nil || len(all) != 2 || all[1].Level != "warn" {
		t.Fatalf("warn: %+v %v", all, err)
	}
	if _, err := c.RecentLogs(ctx, "debug", 0); client.StatusCode(err) != http.StatusBadRequest {
		t.Fatalf("level debug: %v", err)
	}
}

// A call made with a request ID in its context sends it as X-Request-ID; a
// call without one sends none.
func TestClientSendsRequestID(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Header.Get("X-Request-ID"))
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	c := client.New(srv.URL, "op-key")
	const id = "0123456789abcdef"
	if err := c.RevokeKey(obs.WithRequestID(context.Background(), id), "k"); err != nil {
		t.Fatal(err)
	}
	if err := c.RevokeKey(context.Background(), "k"); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != id || got[1] != "" {
		t.Fatalf("X-Request-ID sent: %q", got)
	}
}
