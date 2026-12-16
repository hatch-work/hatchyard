package console

// Private network problems on Health: a connector that dropped, a server
// whose tunnel stopped, or a VPN setup that never worked. Every fresh read
// of a server's network (readNetwork) records them as console problems,
// only for servers we host (InstallOrdered): the health sweep alerts each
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
// "<prefix>:<server install id>[:<device id>]". The server is named by its
// gateway's install id, so two console rows of one server raise it once.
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
// gateway's install id), named name, shows at now. A network that is off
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
				name + ": connector " + d.Name + " last seen " + agoText(now, d.LastSeen) + "."})
		case d.LastSeen.IsZero() && !d.CreatedAt.IsZero() && now.Sub(d.CreatedAt) > netSetupGrace:
			out = append(out, privNetProblem{key(problemNetConnectorOffline, d.ID), problemNetConnectorOffline,
				name + ": connector " + d.Name + " has never connected; it was added " + agoText(now, d.CreatedAt) + "."})
		}
	}
	for _, d := range n.People {
		// A laptop that is off is not a problem; a setup that never
		// connected is.
		if d.Connected || !d.LastSeen.IsZero() || d.CreatedAt.IsZero() || now.Sub(d.CreatedAt) <= netSetupGrace {
			continue
		}
		out = append(out, privNetProblem{key(problemNetVPNNeverConnected, d.ID), problemNetVPNNeverConnected,
			name + ": VPN device " + d.Name + " has never connected; it was set up " + agoText(now, d.CreatedAt) + "."})
	}
	return out
}

// noteNetworkProblems records the problems a fresh read n of in's network
// shows, for a server we host, and clears that server's that no longer
// hold. teamID is the team the problems are about.
func (s *Server) noteNetworkProblems(ctx context.Context, in *Install, n client.Network) {
	if in.InstallID == "" {
		return
	}
	if ordered, err := s.store.InstallOrdered(in.TeamID, in.ID); err != nil || !ordered {
		return
	}
	now := s.now()
	keep := map[string]bool{}
	for _, p := range networkProblemsOf(in.InstallID, in.Name, n, now) {
		keep[p.key] = true
		s.raiseProblem(ctx, p.key, p.kind, in.TeamID, p.detail)
	}
	open, err := s.store.OpenProblems()
	if err != nil {
		s.log.ErrorContext(ctx, "network problems: the console's problems could not be read", "err", err)
		return
	}
	for _, p := range open {
		if prefix, ok := netProblemPrefixes[p.Kind]; ok && !keep[p.Key] && isServerKey(p.Key, prefix, in.InstallID) {
			s.clearProblem(ctx, p.Key)
		}
	}
}

// isServerKey says key is "<prefix>:<serverID>" or one of its devices'.
func isServerKey(key, prefix, serverID string) bool {
	base := prefix + ":" + serverID
	return key == base || strings.HasPrefix(key, base+":")
}
