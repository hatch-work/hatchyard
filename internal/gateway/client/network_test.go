package client_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

// Each network method calls its agreed route with the agreed body, and
// reads the agreed answer. Changes carry the member's acting (in the body,
// or the header for a call without one); a leaver's revoke is the
// operator's; the read carries none.
func TestClientNetworkRoutes(t *testing.T) {
	type call struct{ method, path, body, acting string }
	var calls []call
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		calls = append(calls, call{r.Method, r.URL.RequestURI(), strings.TrimSpace(string(b)), r.Header.Get(gateway.ActingHeader)})
		if r.Header.Get("Authorization") != "Bearer op" {
			t.Errorf("%s %s without the operator key", r.Method, r.URL)
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "GET /api/network":
			io.WriteString(w, `{"enabled":true,"connectors":[{"id":"c1","name":"Head office","kind":"connector","connected":true,"transport":"fast","last_seen":"2026-12-14T10:00:00Z","version":"v1.2.3","created_at":"2026-12-01T00:00:00Z"}],`+
				`"people":[{"id":"p1","name":"Laptop","kind":"person","member":"7","connected":false,"created_at":"2026-12-02T00:00:00Z"}],`+
				`"office_targets":[{"connector":"c1","target":"192.0.2.10:5432","name":"Orders database"}],"range_overlap_warning":"Your office uses addresses the private network uses."}`)
		case "POST /api/network/connectors":
			io.WriteString(w, `{"id":"c2","join_code":"JOIN-CODE-1","expires_at":"2026-12-14T11:00:00Z","docker_run":"docker run example"}`)
		case "POST /api/network/people":
			io.WriteString(w, `{"id":"p2","config":"[Interface]\nPrivateKey = SECRET\n"}`)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	t.Cleanup(srv.Close)
	c := client.New(srv.URL, "op")
	who := gateway.ChangeActing{Member: "7", Email: "pat@example.com", Role: "admin"}
	whoJSON, _ := json.Marshal(who)
	ctx := client.WithActing(context.Background(), &client.Acting{Who: who})

	n, err := c.Network(ctx)
	if err != nil || !n.Enabled || len(n.Connectors) != 1 || n.Connectors[0].Transport != client.TransportFast || n.Connectors[0].Version != "v1.2.3" ||
		n.Connectors[0].LastSeen.IsZero() || len(n.People) != 1 || n.People[0].Member != "7" || n.People[0].Kind != client.DevicePerson ||
		len(n.OfficeTargets) != 1 || n.OfficeTargets[0].Target != "192.0.2.10:5432" || n.RangeOverlapWarning == "" {
		t.Fatalf("network: %+v %v", n, err)
	}
	if err := c.SetNetwork(ctx, true); err != nil {
		t.Fatal(err)
	}
	j, err := c.AddConnector(ctx, "Head office")
	if err != nil || j.ID != "c2" || j.JoinCode != "JOIN-CODE-1" || j.DockerRun != "docker run example" || j.ExpiresAt.IsZero() {
		t.Fatalf("connector: %+v %v", j, err)
	}
	if err := c.RemoveConnector(ctx, "c2"); err != nil {
		t.Fatal(err)
	}
	v, err := c.AddVPN(ctx, "Laptop")
	if err != nil || v.ID != "p2" || !strings.Contains(v.Config, "PrivateKey") {
		t.Fatalf("vpn: %+v %v", v, err)
	}
	if err := c.RemoveVPN(ctx, "p2"); err != nil {
		t.Fatal(err)
	}
	if err := c.RemoveMemberVPNs(client.WithOperator(ctx), "7"); err != nil {
		t.Fatal(err)
	}
	if err := c.NameOfficeTarget(ctx, "c1", "192.0.2.10:5432", "Orders"); err != nil {
		t.Fatal(err)
	}
	w := string(whoJSON)
	want := []call{
		{"GET", "/api/network", "", ""},
		{"PUT", "/api/network", `{"acting":` + w + `,"enabled":true}`, ""},
		{"POST", "/api/network/connectors", `{"acting":` + w + `,"name":"Head office"}`, ""},
		{"DELETE", "/api/network/connectors/c2", "", w},
		{"POST", "/api/network/people", `{"acting":` + w + `,"name":"Laptop"}`, ""},
		{"DELETE", "/api/network/people/p2", "", w},
		{"DELETE", "/api/network/people?member=7", "", `{"operator":true}`},
		{"PUT", "/api/network/office-targets/c1/192.0.2.10:5432", `{"acting":` + w + `,"name":"Orders"}`, ""},
	}
	if fmt.Sprint(calls) != fmt.Sprint(want) {
		t.Fatalf("calls:\n%v\nwant:\n%v", calls, want)
	}
}

// A VPN device is made for the member acting says, always sent with it
// (even for a release not known, on request elsewhere), never a member
// field; without a person's acting no call is made.
func TestClientAddVPNGoesAsTheMember(t *testing.T) {
	var sent []map[string]json.RawMessage
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m map[string]json.RawMessage
		json.NewDecoder(r.Body).Decode(&m)
		sent = append(sent, m)
		io.WriteString(w, `{"id":"p1","config":"x"}`)
	}))
	t.Cleanup(srv.Close)
	c := client.New(srv.URL, "op")
	for _, ctx := range []context.Context{context.Background(), client.WithOperator(context.Background())} {
		if _, err := c.AddVPN(ctx, "Phone"); err == nil {
			t.Fatal("a VPN device was made for nobody")
		}
	}
	if len(sent) != 0 {
		t.Fatalf("%d calls without a person", len(sent))
	}
	ctx := client.WithActing(context.Background(), &client.Acting{Who: gateway.ChangeActing{Member: "7"}, OnRequest: true})
	if _, err := c.AddVPN(ctx, "Phone"); err != nil {
		t.Fatal(err)
	}
	if len(sent) != 1 || len(sent[0]) != 2 || !strings.Contains(string(sent[0]["acting"]), `"member":"7"`) {
		t.Fatalf("sent %s", sent)
	}
	if _, ok := sent[0]["member"]; ok {
		t.Fatalf("a member field: %s", sent)
	}
}

// A setup or a join printed or logged by mistake shows neither the setup
// file nor the code.
func TestNetworkSecretsNeverPrinted(t *testing.T) {
	v := client.VPNSetup{ID: "p1", Config: "PrivateKey = SECRET"}
	j := client.ConnectorJoin{ID: "c1", JoinCode: "JOIN-SECRET", DockerRun: "docker run -e HATCHYARD_JOIN=JOIN-SECRET"}
	var buf bytes.Buffer
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("x", "setup", v, "join", j)
	for _, s := range []string{fmt.Sprint(v), fmt.Sprintf("%v %s", v, v), fmt.Sprint(j), fmt.Sprintf("%v", j), buf.String()} {
		if strings.Contains(s, "SECRET") {
			t.Fatalf("printed: %s", s)
		}
	}
}

// A gateway older than the routes answers 404: ErrNotFound.
func TestClientNetworkOldGateway(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(srv.Close)
	if _, err := client.New(srv.URL, "op").Network(context.Background()); client.StatusCode(err) != http.StatusNotFound {
		t.Fatalf("old gateway: %v", err)
	}
}
