package gateway_test

import (
	"context"
	"errors"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
	"github.com/hatch-work/hatchyard/internal/netpeers"
	"github.com/hatch-work/hatchyard/internal/tunnel"
)

type clientTunnel struct{ info netpeers.Info }

func (c clientTunnel) Info(context.Context, string) (netpeers.Info, error) { return c.info, nil }
func (c clientTunnel) Status(context.Context, string) ([]netpeers.Status, error) {
	return nil, nil
}

// The console's client is the contract (design §11): every one of its
// network calls works against the real routes.
func TestNetworkThroughTheConsolesClient(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "gateway.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	g, err := gateway.New(st, gateway.Options{})
	if err != nil {
		t.Fatal(err)
	}
	server, _ := tunnel.GenerateKey()
	g.SetNetworkTunnel(clientTunnel{info: netpeers.Info{PublicKey: server.Public().String(), Range: netip.MustParsePrefix("100.96.9.0/24"), Endpoint: "connect.team.example.test"}}, "team")
	key, _, err := g.CreateKey(ctx, "console", []string{gateway.OperatorGrant})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(g.Handler())
	defer srv.Close()
	c := client.New(srv.URL, key)
	admin := client.WithActing(ctx, &client.Acting{Who: gateway.ChangeActing{Member: "5", Role: "admin"}})
	dev := client.WithActing(ctx, &client.Acting{Who: gateway.ChangeActing{Member: "7", Role: "developer"}})

	n, err := c.Network(ctx)
	if err != nil || n.Enabled || n.Connectors == nil || n.People == nil || n.OfficeTargets == nil {
		t.Fatalf("%+v %v", n, err)
	}
	if err := c.SetNetwork(dev, true); err == nil {
		t.Fatal("a developer switched the network")
	}
	if err := c.SetNetwork(admin, true); err != nil {
		t.Fatal(err)
	}
	j, err := c.AddConnector(admin, "Front office")
	if err != nil || j.ID == "" || j.JoinCode == "" || !strings.Contains(j.DockerRun, j.JoinCode) {
		t.Fatalf("%+v %v", j, err)
	}
	vpn, err := c.AddVPN(dev, "Laptop")
	if err != nil || vpn.ID == "" || !strings.Contains(vpn.Config, "[Interface]") {
		t.Fatalf("%v %v", vpn.ID, err)
	}
	if _, err := c.AddVPN(ctx, "No one"); err == nil {
		t.Fatal("a VPN device without a person")
	}
	if err := c.NameOfficeTarget(admin, j.ID, "erp.lan:8080", "ERP"); err != nil {
		t.Fatal(err)
	}
	n, err = c.Network(ctx)
	if err != nil || !n.Enabled || len(n.Connectors) != 1 || n.Connectors[0].Kind != client.DeviceConnector ||
		len(n.People) != 1 || n.People[0].Member != "7" || n.People[0].Kind != client.DevicePerson ||
		len(n.OfficeTargets) != 1 || n.OfficeTargets[0].Name != "ERP" {
		t.Fatalf("%+v %v", n, err)
	}
	if err := c.RemoveVPN(dev, vpn.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := c.AddVPN(dev, "Phone"); err != nil {
		t.Fatal(err)
	}
	if err := c.RemoveMemberVPNs(client.WithOperator(ctx), "7"); err != nil {
		t.Fatal(err)
	}
	if err := c.RemoveConnector(admin, j.ID); err != nil {
		t.Fatal(err)
	}
	if err := c.RemoveConnector(admin, j.ID); !errors.Is(err, client.ErrNotFound) {
		t.Fatalf("again: %v", err)
	}
	n, _ = c.Network(ctx)
	if len(n.Connectors) != 0 || len(n.People) != 0 {
		t.Fatalf("%+v", n)
	}
}
