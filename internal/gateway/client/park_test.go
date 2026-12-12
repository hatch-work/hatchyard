package client_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

// QueuePark sends {kind: park, action: run, report_url} and nothing else.
func TestClientQueuePark(t *testing.T) {
	var raw map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/api/installs" || json.NewDecoder(r.Body).Decode(&raw) != nil {
			http.Error(w, `{"error":"wrong request"}`, http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(gateway.InstallRequest{ID: "p1", Kind: "park", Action: "run", Bundle: gateway.ParkBundle,
			ReportURL: "https://console.example.com/r", State: "pending"})
	}))
	t.Cleanup(srv.Close)
	req, err := client.New(srv.URL, "op").QueuePark(context.Background(), "https://console.example.com/r", "console:park")
	if err != nil || req.ID != "p1" || req.Kind != "park" || req.ReportURL != "https://console.example.com/r" {
		t.Fatalf("%+v, %v", req, err)
	}
	want := map[string]any{"kind": "park", "action": "run", "report_url": "https://console.example.com/r", "requested_by": "console:park"}
	if len(raw) != len(want) {
		t.Fatalf("sent %v", raw)
	}
	for k, v := range want {
		if raw[k] != v {
			t.Fatalf("sent %v", raw)
		}
	}
}
