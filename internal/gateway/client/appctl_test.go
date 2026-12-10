package client_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

// RestartApp, StopApp and StartApp post to the app's route with the key,
// take 204 as done, and keep a refusal's reason and the apps in use.
func TestClientAppControl(t *testing.T) {
	var got []string
	answer := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.Header.Get("Authorization") != "Bearer op" {
			http.Error(w, `{"error":"wrong request"}`, http.StatusBadRequest)
			return
		}
		got = append(got, r.URL.Path)
		if a, ok := answer[r.URL.Path]; ok {
			w.WriteHeader(http.StatusConflict)
			fmt.Fprint(w, a)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	c := client.New(srv.URL, "op")
	ctx := context.Background()
	base := "/api/apps/" + logsAppID
	if err := c.RestartApp(ctx, logsAppID); err != nil {
		t.Fatal(err)
	}
	if err := c.StopApp(ctx, logsAppID); err != nil {
		t.Fatal(err)
	}
	if err := c.StartApp(ctx, logsAppID); err != nil {
		t.Fatal(err)
	}
	if want := []string{base + "/restart", base + "/stop", base + "/start"}; !slices.Equal(got, want) {
		t.Fatalf("sent %v, want %v", got, want)
	}

	answer[base+"/stop"] = `{"error":"docs is in use by crm and blog, which would stop working. Stop blog and crm first.","reason":"block_in_use","used_by":["blog","crm"]}`
	err := c.StopApp(ctx, logsAppID)
	if client.Reason(err) != gateway.ReasonBlockInUse || !errors.Is(err, client.ErrConflict) || !slices.Equal(client.UsedBy(err), []string{"blog", "crm"}) ||
		client.RefusalText(err) != "docs is in use by crm and blog, which would stop working. Stop blog and crm first." {
		t.Fatalf("in use: %v %q %v", err, client.Reason(err), client.UsedBy(err))
	}
	answer[base+"/restart"] = `{"error":"docs is stopped, so there is nothing to restart. Start it instead.","reason":"not_running"}`
	err = c.RestartApp(ctx, logsAppID)
	if client.Reason(err) != gateway.ReasonNotRunning || client.UsedBy(err) != nil {
		t.Fatalf("not running: %v", err)
	}
	answer[base+"/start"] = `{"error":"docs is failed, not stopped, so there is nothing to start.","reason":"not_stopped"}`
	if err := c.StartApp(ctx, logsAppID); client.Reason(err) != gateway.ReasonNotStopped {
		t.Fatalf("not stopped: %v", err)
	}
	if client.UsedBy(errors.New("other")) != nil {
		t.Fatal("UsedBy of another error")
	}
}
