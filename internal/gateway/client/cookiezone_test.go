package client_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

// QueueCookieZone sends a {kind: policy} request with cookie_zone alone;
// Install reads the zone in force and the gateway's release.
func TestClientQueueCookieZone(t *testing.T) {
	var got []gateway.InstallInput
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" && r.URL.Path == "/api/install" {
			fmt.Fprint(w, `{"id":"abc","max_size":"large","retain_days":90,"visible_days":90,"cookie_zone":"example.com","version":"v0.3.12"}`)
			return
		}
		var in gateway.InstallInput
		if r.Method != "POST" || r.URL.Path != "/api/installs" || json.NewDecoder(r.Body).Decode(&in) != nil {
			http.Error(w, `{"error":"wrong request"}`, http.StatusBadRequest)
			return
		}
		got = append(got, in)
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(gateway.InstallRequest{ID: "r1", Kind: "policy", Set: in.Set})
	}))
	t.Cleanup(srv.Close)
	c := client.New(srv.URL, "op")
	ctx := context.Background()
	for _, zone := range []string{"example.com", "none"} {
		if _, err := c.QueueCookieZone(ctx, zone, "console:order"); err != nil {
			t.Fatal(err)
		}
	}
	if len(got) != 2 {
		t.Fatalf("sent %+v", got)
	}
	for i, zone := range []string{"example.com", "none"} {
		in := got[i]
		if in.Kind != "policy" || in.Action != gateway.PolicyAction || len(in.Set) != 1 || in.Set[gateway.PolicyCookieZone] != zone || in.RequestedBy != "console:order" {
			t.Fatalf("sent %+v", in)
		}
	}
	info, err := c.Install(ctx)
	if err != nil || info.CookieZone != "example.com" || info.Version != "v0.3.12" {
		t.Fatalf("%+v, %v", info, err)
	}
}
