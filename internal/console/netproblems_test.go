package console

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

func TestNetworkProblemsOf(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	conn := func(id string, connected bool, seenAgo, madeAgo time.Duration) client.Device {
		d := client.Device{ID: id, Name: "Office " + id, Kind: client.DeviceConnector, Connected: connected}
		if seenAgo >= 0 {
			d.LastSeen = now.Add(-seenAgo)
		}
		if madeAgo >= 0 {
			d.CreatedAt = now.Add(-madeAgo)
		}
		return d
	}
	person := func(id string, connected bool, seenAgo, madeAgo time.Duration) client.Device {
		d := conn(id, connected, seenAgo, madeAgo)
		d.Kind, d.Name = client.DevicePerson, "Laptop "+id
		return d
	}
	for _, tc := range []struct {
		name string
		n    client.Network
		want []string // keys
	}{
		{"network off", client.Network{Connectors: []client.Device{conn("a", false, time.Hour, -1)}}, nil},
		{"all well", client.Network{Enabled: true, TunnelReady: true,
			Connectors: []client.Device{conn("a", true, -1, -1)}, People: []client.Device{person("p", false, 2*time.Hour, 48*time.Hour)}}, nil},
		{"tunnel down", client.Network{Enabled: true}, []string{"net-tunnel:srv"}},
		{"connector offline past the grace", client.Network{Enabled: true, TunnelReady: true,
			Connectors: []client.Device{conn("a", false, 6*time.Minute, -1), conn("b", false, 4*time.Minute, -1)}}, []string{"net-conn:srv:a"}},
		{"connector never connected", client.Network{Enabled: true, TunnelReady: true,
			Connectors: []client.Device{conn("new", false, -1, 30*time.Minute), conn("old", false, -1, 2*time.Hour)}}, []string{"net-conn:srv:old"}},
		{"a VPN laptop that is off is no problem", client.Network{Enabled: true, TunnelReady: true,
			People: []client.Device{person("p", false, 30*24*time.Hour, 60*24*time.Hour)}}, nil},
		{"a VPN setup that never connected", client.Network{Enabled: true, TunnelReady: true,
			People: []client.Device{person("fresh", false, -1, 10*time.Minute), person("stuck", false, -1, 3*time.Hour)}}, []string{"net-vpn:srv:stuck"}},
	} {
		var got []string
		for _, p := range networkProblemsOf("srv", "Acme box", tc.n, now) {
			got = append(got, p.key)
			if !strings.HasPrefix(p.detail, "Acme box: ") || problemLabel(p.kind) == p.kind {
				t.Errorf("%s: %+v has no server name or no label", tc.name, p)
			}
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

// openNetProblems are the open network problems' keys, sorted.
func openNetProblems(t *testing.T, st *Store) []string {
	t.Helper()
	ps, err := st.OpenProblems()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, p := range ps {
		if _, ok := netProblemPrefixes[p.Kind]; ok {
			out = append(out, p.Key)
		}
	}
	slices.Sort(out)
	return out
}

// A server we host: each fresh read raises what it shows and clears what
// no longer holds, a removed connector included.
func TestNetworkProblemsRaisedAndCleared(t *testing.T) {
	p := newPrivEnv(t)
	in, err := p.store.Install(p.order.TeamID, p.order.InstallRow)
	if err != nil {
		t.Fatal(err)
	}
	read := func(n client.Network) []string {
		t.Helper()
		p.gw.setNet(n)
		p.srv.netReads.drop(in.ID)
		if _, err := p.srv.readNetwork(context.Background(), &in, false); err != nil {
			t.Fatal(err)
		}
		return openNetProblems(t, p.store)
	}
	off := client.Device{ID: "conn-a", Name: "Head office", Kind: client.DeviceConnector, LastSeen: p.clock.Now().Add(-time.Hour)}
	if got := read(client.Network{Enabled: true, Connectors: []client.Device{off}}); !slices.Equal(got, []string{"net-conn:" + in.ID + ":conn-a"}) {
		t.Fatalf("offline connector: %v", got)
	}
	// Seen again: cleared.
	off.Connected = true
	if got := read(client.Network{Enabled: true, Connectors: []client.Device{off}}); len(got) != 0 {
		t.Fatalf("connected again: %v", got)
	}
	// Offline again, then removed: cleared.
	off.Connected = false
	if got := read(client.Network{Enabled: true, Connectors: []client.Device{off}}); len(got) != 1 {
		t.Fatalf("offline again: %v", got)
	}
	if got := read(client.Network{Enabled: true}); len(got) != 0 {
		t.Fatalf("connector removed: %v", got)
	}
	// The network turned off clears everything.
	if got := read(client.Network{Enabled: true, Connectors: []client.Device{off}}); len(got) != 1 {
		t.Fatalf("offline: %v", got)
	}
	if got := read(client.Network{}); len(got) != 0 {
		t.Fatalf("network off: %v", got)
	}
}

// The tunnel's own problem, from the fake's tunnel_ready.
func TestNetworkProblemTunnelDown(t *testing.T) {
	p := newPrivEnv(t)
	in, err := p.store.Install(p.order.TeamID, p.order.InstallRow)
	if err != nil {
		t.Fatal(err)
	}
	p.gw.mu.Lock()
	p.gw.net.noTunnel = true
	p.gw.mu.Unlock()
	if _, err := p.srv.readNetwork(context.Background(), &in, false); err != nil {
		t.Fatal(err)
	}
	if got := openNetProblems(t, p.store); !slices.Equal(got, []string{"net-tunnel:" + in.ID}) {
		t.Fatalf("tunnel down: %v", got)
	}
	ps, _ := p.store.OpenProblems()
	for _, pr := range ps {
		if pr.Kind == problemNetTunnelDown && pr.TeamID != in.TeamID {
			t.Fatalf("problem about team %d, want %d", pr.TeamID, in.TeamID)
		}
	}
}

// A server linked by hand, not ordered, raises its network problems too:
// an office connector that dropped matters as much there. A team that
// holds the server in two rows sees each problem once, under the earlier.
func TestNetworkProblemsForLinkedServersOncePerServer(t *testing.T) {
	f := netTeam(t)
	f.g.setNet(client.Network{Enabled: true, Connectors: []client.Device{
		{ID: "c", Name: "Office", Kind: client.DeviceConnector, LastSeen: f.e.clock.Now().Add(-time.Hour)}}})
	// A team can hold one server in two rows only from before installs
	// belonged to teams (insertInstall): such a row is made here directly.
	first, err := f.e.store.Install(f.team(t), f.adminIn)
	if err != nil {
		t.Fatal(err)
	}
	second, err := newRowID()
	if err != nil {
		t.Fatal(err)
	}
	dup := first
	dup.ID, dup.Name, dup.CreatedAt = second, "Boss box again", first.CreatedAt.Add(time.Minute)
	if dup.SealedKey, err = f.e.srv.sealer.Seal(second, []byte(gwKeyA)); err != nil {
		t.Fatal(err)
	}
	// As such a row was stored: CreateInstall refuses it today.
	if _, err := f.e.store.db.Exec(`INSERT INTO installs (`+installInsertColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		dup.ID, dup.TeamID, f.devID, dup.Name, dup.URL, dup.InstallID, dup.SealedKey, ts(dup.CreatedAt), dup.PinIP); err != nil {
		t.Fatal(err)
	}
	for _, row := range []string{second, f.adminIn} {
		if rec := f.admin.do("GET", "/installs/"+row+"/network", nil); rec.Code != 200 {
			t.Fatalf("page of %s: %d", row, rec.Code)
		}
	}
	if got := openNetProblems(t, f.e.store); !slices.Equal(got, []string{"net-conn:" + f.adminIn + ":c"}) {
		t.Fatalf("open: %v, want the connector once, under the earlier row", got)
	}
}

// A server that is gone gets no more reads: the network watch's removal
// sweep clears its network problems, and only its own.
func TestNetworkProblemsOfAGoneServerCleared(t *testing.T) {
	p := newPrivEnv(t)
	for _, k := range []string{"net-conn:row1:dev", "net-tunnel:row1", "net-vpn:row1:x", "net-conn:row10:dev"} {
		kind := problemNetConnectorOffline
		switch {
		case strings.HasPrefix(k, "net-tunnel"):
			kind = problemNetTunnelDown
		case strings.HasPrefix(k, "net-vpn"):
			kind = problemNetVPNNeverConnected
		}
		p.srv.raiseProblem(context.Background(), k, kind, 0, "x")
	}
	p.srv.netClearRemoved(context.Background(), map[string]bool{"row10": true})
	if got := openNetProblems(t, p.store); !slices.Equal(got, []string{"net-conn:row10:dev"}) {
		t.Fatalf("left open: %v", got)
	}
}

// The network's problems wait alertAfter before they alert.
func TestNetworkProblemsWaitBeforeAlerting(t *testing.T) {
	for kind := range netProblemPrefixes {
		if consoleHealthProblem(consoleProblemRow{key: "k", kind: kind}).now {
			t.Errorf("%s alerts at once", kind)
		}
	}
	if !consoleHealthProblem(consoleProblemRow{key: "k", kind: problemMailOff}).now {
		t.Error("other console problems no longer alert at once")
	}
}
