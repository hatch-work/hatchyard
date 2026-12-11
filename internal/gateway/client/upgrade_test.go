package client_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

// QueueUpgrade sends {kind: upgrade, action: run, version}; a second open
// upgrade request is ErrConflict.
func TestClientQueueUpgrade(t *testing.T) {
	var got []gateway.InstallInput
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in gateway.InstallInput
		if r.Method != "POST" || r.URL.Path != "/api/installs" || r.Header.Get("Authorization") != "Bearer op" || json.NewDecoder(r.Body).Decode(&in) != nil {
			http.Error(w, `{"error":"wrong request"}`, http.StatusBadRequest)
			return
		}
		got = append(got, in)
		if len(got) > 1 {
			w.WriteHeader(http.StatusConflict)
			json.NewEncoder(w).Encode(map[string]string{"error": "an upgrade of Hatchyard on this server is already waiting or running; wait until it has finished, then send another"})
			return
		}
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(gateway.InstallRequest{ID: "u1", Kind: "upgrade", Action: in.Action, Bundle: gateway.UpgradeBundle, Version: in.Version,
			Set: map[string]string{gateway.UpgradeVersionKey: in.Version}, State: "pending"})
	}))
	t.Cleanup(srv.Close)
	c := client.New(srv.URL, "op")
	req, err := c.QueueUpgrade(context.Background(), "v0.3.13", "console:upgrade")
	if err != nil || req.ID != "u1" || req.Kind != "upgrade" || req.Version != "v0.3.13" || req.State != "pending" {
		t.Fatalf("%+v, %v", req, err)
	}
	if len(got) != 1 || got[0].Kind != "upgrade" || got[0].Action != gateway.UpgradeAction || got[0].Version != "v0.3.13" || len(got[0].Set) != 0 || got[0].RequestedBy != "console:upgrade" {
		t.Fatalf("sent %+v", got)
	}
	if _, err := c.QueueUpgrade(context.Background(), "v0.3.14", "console:upgrade"); !errors.Is(err, client.ErrConflict) {
		t.Fatalf("second: %v", err)
	}
}
