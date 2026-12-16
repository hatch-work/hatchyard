package console

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"sync"
)

// The first gateway release each console feature needs. Each is a
// placeholder until that release ships: the gateway owner sets the real
// release in its merge commit.
const (
	// minNetworkGatewayVersion is the first release with the private
	// network's routes (network.go) that also says whether the server's
	// tunnel answers (tunnel_ready): one set up with
	// hatchyard upgrade --private-network.
	minNetworkGatewayVersion = "v0.3.45"
	// minActingGatewayVersion is the first release that takes acting (the
	// change queue, acting.go). Until a server runs it, no acting goes.
	minActingGatewayVersion = "v0.3.38"
)

// errNetworkTooOld is a read of a server whose release has no private
// network, or whose release is not known: no call is made.
var errNetworkTooOld = errors.New("console: the server's release has no private network")

// teamCheckinVersion is the release the latest check-in of in's server
// said, among the rows of in's own team only (install id and address): another
// team's row never decides this team's. "" when none checked in.
func (s *Store) teamCheckinVersion(in *Install) (string, error) {
	var version string
	err := s.db.QueryRow(`SELECT checkin_version FROM installs
		WHERE team_id = ? AND install_id = ? AND url = ? AND last_checkin_at IS NOT NULL
		ORDER BY last_checkin_at DESC, id LIMIT 1`, in.TeamID, in.InstallID, in.URL).Scan(&version)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return version, err
}

// gatewayVersionOf is the release in's server last said it runs (the
// latest check-in of a row of it in in's team), or uncheckedGatewayVersion
// for a server that never checked in; "" when not known. never says it
// never checked in and nothing stands in for it (a read error is not
// never: it is not known). readErr says the check-in could not be read:
// that answer is for now only, never kept (networkStatus).
func (s *Server) gatewayVersionOf(in *Install) (version string, never, readErr bool) {
	if in.InstallID == "" || in.URL == "" {
		return "", false, false // not a whole row: not known
	}
	version, err := s.store.teamCheckinVersion(in)
	if err != nil {
		return "", false, true
	}
	if version == "" {
		version = s.uncheckedGatewayVersion
	}
	return version, version == "", false
}

// Answers of networkStatus.
const (
	networkUnknown  = iota // the release is not known
	networkOld             // known, and older than minNetworkGatewayVersion
	networkReadyNow        // minNetworkGatewayVersion or later
	// networkNever: the server never checked in, so it cannot run the
	// network's release (check-in came first). Not ready, as unknown; the
	// member drop sweep alone counts it as old (done), not a retry.
	networkNever
)

// networkStatus is whether in's server release has the private network:
// the one check, which networkReady and the member drop sweep read. In a
// request (trace gives its context a netMemo) each server is read once;
// a read that failed is not kept, so the next ask reads again.
func (s *Server) networkStatus(ctx context.Context, in *Install) int {
	memo := netMemoOf(ctx)
	key := netMemoKeyOf(in)
	if v, ok := memo.get(key); ok {
		return v
	}
	v, readErr := s.networkStatusNow(in)
	if !readErr {
		memo.put(key, v)
	}
	return v
}

// networkStatusNow is networkStatus read now; readErr says the check-in
// could not be read (the answer is then networkUnknown).
func (s *Server) networkStatusNow(in *Install) (status int, readErr bool) {
	v, never, readErr := s.gatewayVersionOf(in)
	return releaseStatus(v, never), readErr
}

// releaseStatus is networkStatus's answer for release v.
func releaseStatus(v string, never bool) int {
	switch {
	case never:
		return networkNever
	case v == "":
		return networkUnknown
	case versionAtLeast(v, minNetworkGatewayVersion):
		return networkReadyNow
	}
	if _, _, ok := parseRelease(v); !ok {
		return networkUnknown // not a release: not known
	}
	return networkOld
}

// netMemo is one request's networkStatus answers, by server as
// gatewayVersionOf reads it (team, install id and address): a page asks
// for several (navigation, switcher, list, cards) and reads each once.
// A nil netMemo keeps nothing (a sweep reads afresh each time).
type netMemo struct {
	mu sync.Mutex
	m  map[string]int
}

func netMemoKeyOf(in *Install) string {
	return strconv.FormatInt(in.TeamID, 10) + " " + in.InstallID + " " + in.URL
}

type netMemoKey struct{}

// withNetMemo gives ctx, a request's, a new netMemo.
func withNetMemo(ctx context.Context) context.Context {
	return context.WithValue(ctx, netMemoKey{}, &netMemo{})
}

// netMemoOf is the memo of the request ctx belongs to, nil outside one.
func netMemoOf(ctx context.Context) *netMemo {
	m, _ := ctx.Value(netMemoKey{}).(*netMemo)
	return m
}

func (m *netMemo) get(key string) (int, bool) {
	if m == nil {
		return 0, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.m[key]
	return v, ok
}

func (m *netMemo) put(key string, v int) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.m == nil {
		m.m = map[string]int{}
	}
	m.m[key] = v
}

// networkReady is the private network's gate: in's server runs
// minNetworkGatewayVersion or later. Below it, or when its release is not
// known, nothing of the network shows and nothing calls it: no Team
// switch, tab, header line, badge or reach choice (an app already private
// stays so, locked), its routes answer 404, and no read, reconcile or
// revoke goes to it.
func (s *Server) networkReady(ctx context.Context, in *Install) bool {
	return s.networkStatus(ctx, in) == networkReadyNow
}

// networkShown is networkReady and the console's copy of in's network
// says on: what the sidebar, header, badge and switcher show by.
func (s *Server) networkShown(ctx context.Context, in *Install) bool {
	return s.networkReady(ctx, in) && s.store.networkOn(in.ID)
}
