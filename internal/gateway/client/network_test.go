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

	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

// Each network method calls its agreed route with the agreed body, and
// reads the agreed answer.
func TestClientNetworkRoutes(t *testing.T) {
	type call struct{ method, path, body string }
	var calls []call
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		calls = append(calls, call{r.Method, r.URL.RequestURI(), strings.TrimSpace(string(b))})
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
	ctx := context.Background()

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
	if err := c.RemoveMemberVPNs(ctx, "7"); err != nil {
		t.Fatal(err)
	}
	if err := c.NameOfficeTarget(ctx, "c1", "192.0.2.10:5432", "Orders"); err != nil {
		t.Fatal(err)
	}
	want := []call{
		{"GET", "/api/network", ""},
		{"PUT", "/api/network", `{"enabled":true}`},
		{"POST", "/api/network/connectors", `{"name":"Head office"}`},
		{"DELETE", "/api/network/connectors/c2", ""},
		{"POST", "/api/network/people", `{"name":"Laptop"}`},
		{"DELETE", "/api/network/people/p2", ""},
		{"DELETE", "/api/network/people?member=7", ""},
		{"PUT", "/api/network/office-targets/c1/192.0.2.10:5432", `{"name":"Orders"}`},
	}
	if fmt.Sprint(calls) != fmt.Sprint(want) {
		t.Fatalf("calls:\n%v\nwant:\n%v", calls, want)
	}
}

// The person's VPN setup is never in the body the console's own call
// sends: the gateway takes the member from acting.
func TestClientAddVPNSendsNoMember(t *testing.T) {
	var sent map[string]json.RawMessage
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewDecoder(r.Body).Decode(&sent)
		io.WriteString(w, `{"id":"p1","config":"x"}`)
	}))
	t.Cleanup(srv.Close)
	if _, err := client.New(srv.URL, "op").AddVPN(context.Background(), "Phone"); err != nil {
		t.Fatal(err)
	}
	if _, ok := sent["member"]; ok || len(sent) != 1 {
		t.Fatalf("sent %s", sent)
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
