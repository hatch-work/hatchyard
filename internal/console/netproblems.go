package console

// Private network problems on Health: a connector that dropped, a server
// whose tunnel stopped, or a VPN setup that never worked. Every fresh read
// of a server's network (readNetwork) records them as console problems,
// for every server with its network on, ordered or linked by hand (one row
// per server and team: netProblemRow): the health sweep alerts each
// once it has lasted alertAfter, and each read clears what no longer
// holds. Customers never see these; they see Connected / Not connected on
// their own page. Design: docs/superpowers/specs/2026-12-16-solo-ops-design.md.

import (
	"context"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

// The private network's problem kinds. Each has a label in problemLabels
// (health.go).
const (
	problemNetConnectorOffline  = "network_connector_offline"
	problemNetTunnelDown        = "network_tunnel_down"
	problemNetVPNNeverConnected = "network_vpn_never_connected"
)

// netProblemPrefixes are each kind's key prefix; a key is
// "<prefix>:<install row id>[:<device id>]", the server's row that
// netProblemRow picks, so two rows of one server raise it once. The
// network watch clears a removed server's (netClearRemoved).
var netProblemPrefixes = map[string]string{
	problemNetConnectorOffline:  "net-conn",
	problemNetTunnelDown:        "net-tunnel",
	problemNetVPNNeverConnected: "net-vpn",
}

const (
	// connectorOfflineAfter is how long after a connector was last seen it
	// counts as offline: private names stop following it (privnames.go)
	// and Health shows it. A router reboot is shorter.
	connectorOfflineAfter = 5 * time.Minute
	// netSetupGrace is how long a new connector or VPN device may go
	// without ever connecting before that is a problem: time for a person
	// to run the docker line or import the setup.
	netSetupGrace = time.Hour
)

// privNetProblem is one problem a network read shows.
type privNetProblem struct{ key, kind, detail string }

// networkProblemsOf are the problems network n of server serverID (its
// install row id), named name, shows at now. The details hold no ages, so
// a problem's detail does not change from read to read (Health shows
// since when). A network that is off
// shows none.
func networkProblemsOf(serverID, name string, n client.Network, now time.Time) []privNetProblem {
	if !n.Enabled {
		return nil
	}
	key := func(kind, dev string) string {
		k := netProblemPrefixes[kind] + ":" + serverID
		if dev != "" {
			k += ":" + dev
		}
		return k
	}
	var out []privNetProblem
	if !n.TunnelReady {
		out = append(out, privNetProblem{key(problemNetTunnelDown, ""), problemNetTunnelDown,
			name + ": the private network is on but the server's tunnel does not answer."})
	}
	for _, d := range n.Connectors {
		if d.Connected {
			continue
		}
		switch {
		case !d.LastSeen.IsZero() && now.Sub(d.LastSeen) > connectorOfflineAfter:
			out = append(out, privNetProblem{key(problemNetConnectorOffline, d.ID), problemNetConnectorOffline,
				name + ": connector " + d.Name + " is not connected."})
		case d.LastSeen.IsZero() && !d.CreatedAt.IsZero() && now.Sub(d.CreatedAt) > netSetupGrace:
			out = append(out, privNetProblem{key(problemNetConnectorOffline, d.ID), problemNetConnectorOffline,
				name + ": connector " + d.Name + " has never connected since it was added."})
		}
	}
	for _, d := range n.People {
		// A laptop that is off is not a problem; a setup that never
		// connected is.
		if d.Connected || !d.LastSeen.IsZero() || d.CreatedAt.IsZero() || now.Sub(d.CreatedAt) <= netSetupGrace {
			continue
		}
		out = append(out, privNetProblem{key(problemNetVPNNeverConnected, d.ID), problemNetVPNNeverConnected,
			name + ": VPN device " + d.Name + " has never connected since it was set up."})
	}
	return out
}

// noteNetworkProblems records the problems a fresh read n of in's network
// shows, and clears that server's that no longer hold. The team of in is
// the team the problems are about. Only the row netProblemRow picks
// records them.
func (s *Server) noteNetworkProblems(ctx context.Context, in *Install, n client.Network) {
	if !s.netProblemRow(in) {
		return
	}
	now := s.now()
	keep := map[string]bool{}
	for _, p := range networkProblemsOf(in.ID, in.Name, n, now) {
		keep[p.key] = true
		s.raiseProblem(ctx, p.key, p.kind, in.TeamID, p.detail)
	}
	open, err := s.store.OpenProblems()
	if err != nil {
		s.log.ErrorContext(ctx, "network problems: the console's problems could not be read", "err", err)
		return
	}
	for _, p := range open {
		if prefix, ok := netProblemPrefixes[p.Kind]; ok && !keep[p.Key] && isServerKey(p.Key, prefix, in.ID) {
			s.clearProblem(ctx, p.Key)
		}
	}
}

// netProblemRow says in is the row its server's network problems are
// recorded under, for its team: a team may hold one server in several rows
// (two members added it), and each problem must show once. The row of the
// server's order when there is one, else the earliest added (the lowest id
// on a tie). A row whose server cannot be told apart from another's
// (stackIdentity) is its own.
func (s *Server) netProblemRow(in *Install) bool {
	if ordered, err := s.store.InstallOrdered(in.TeamID, in.ID); err == nil && ordered {
		return true
	}
	ins, err := s.store.ListInstalls(in.TeamID)
	if err != nil {
		return false
	}
	me := s.stackIdentity(*in)
	for _, o := range ins {
		if o.ID == in.ID || s.stackIdentity(o) != me {
			continue
		}
		if ordered, err := s.store.InstallOrdered(o.TeamID, o.ID); err != nil || ordered {
			return false
		}
		if o.CreatedAt.Before(in.CreatedAt) || o.CreatedAt.Equal(in.CreatedAt) && o.ID < in.ID {
			return false
		}
	}
	return true
}

// netProblemServer is the install row id a network problem's key names.
func netProblemServer(key, prefix string) (string, bool) {
	rest, ok := strings.CutPrefix(key, prefix+":")
	if !ok {
		return "", false
	}
	id, _, _ := strings.Cut(rest, ":")
	return id, true
}

// isServerKey says key is "<prefix>:<serverID>" or one of its devices'.
func isServerKey(key, prefix, serverID string) bool {
	base := prefix + ":" + serverID
	return key == base || strings.HasPrefix(key, base+":")
}
