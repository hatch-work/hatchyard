package console

import "errors"

// The first gateway release each console feature needs. Each is a
// placeholder until that release ships: the gateway owner sets the real
// release in its merge commit. minActingGatewayVersion (acting.go on
// c1-acting) joins this file when that branch merges.
const (
	// minNetworkGatewayVersion is the first release with the private
	// network's routes (network.go).
	minNetworkGatewayVersion = "v9.0.0"
)

// errNetworkTooOld is a read of a server whose release has no private
// network, or whose release is not known: no call is made.
var errNetworkTooOld = errors.New("console: the server's release has no private network")

// gatewayVersionOf is the release in's server last said it runs (the
// latest check-in of any row of it), or uncheckedGatewayVersion for a
// server that never checked in; "" when not known.
func (s *Server) gatewayVersionOf(in *Install) string {
	if in.InstallID == "" || in.URL == "" {
		return "" // not a whole row: not known
	}
	_, version, _, err := s.store.gatewayCheckin(*in)
	if err != nil {
		return ""
	}
	if version == "" {
		version = s.uncheckedGatewayVersion
	}
	return version
}

// networkReady is the one check for the private network: in's server runs
// minNetworkGatewayVersion or later. Below it, or when its release is not
// known, nothing of the network shows and nothing calls it: no Team
// switch, tab, header line, badge or reach choice, its routes answer 404,
// and no read, reconcile or revoke goes to it.
func (s *Server) networkReady(in *Install) bool {
	v := s.gatewayVersionOf(in)
	return v != "" && versionAtLeast(v, minNetworkGatewayVersion)
}

// networkShown is networkReady and the console's copy of in's network
// says on: what the sidebar, header, badge and switcher show by.
func (s *Server) networkShown(in *Install) bool {
	return s.networkReady(in) && s.store.networkOn(in.ID)
}
