package console

// People who leave a team come off its private apps' lists, and their VPN
// devices on every server are revoked (network.go). A membership
// that ends for any reason leaves a row in door_member_drops (a trigger,
// door_store.go); the push sweep (SweepIssuers) takes the person off
// every app of the team's servers that lists them, as a removal each
// server makes to its list as saved (client.RemoveAppMembers), and drops
// the row once every server with a front door took it. A server that does
// not answer keeps the row, tried again after 1 minute, then twice as
// long each time up to 6 hours; after 7 days the sweep gives up on the
// apps' lists with a warning (the server's door still refuses anyone not
// on the team, so a leftover entry opens nothing until they are invited
// back). So an invite back starts with no app opened by an old list, and
// their grants for a time are recorded ended. The VPN half never gives
// up: a VPN device lets its holder in by itself, so the row stays while
// any server of the team still has to revoke it. Every read of a server's
// network revokes leftovers too (revokeLeavers), so a server that was away
// for longer is caught when it is back.

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

// memberDrop is one person to take off a team's apps.
type memberDrop struct {
	TeamID, AccountID int64
	// SeenAt is when a sweep first saw it (zero: this sweep); Tries how
	// many sweeps failed.
	SeenAt time.Time
	Tries  int
}

// Member drop timing: the first wait after a failure, the longest, and
// when the sweep gives up.
const (
	memberDropFirstWait = time.Minute
	memberDropMaxWait   = 6 * time.Hour
	memberDropGiveUp    = 7 * 24 * time.Hour
)

// memberDrops is the people due to be taken off their old team's apps
// at now, at most limit, those never tried first.
func (s *Store) memberDrops(now time.Time, limit int) ([]memberDrop, error) {
	rows, err := s.db.Query(`SELECT team_id, account_id, seen_at, tries FROM door_member_drops
		WHERE next_try_at IS NULL OR next_try_at <= ? ORDER BY next_try_at IS NOT NULL, next_try_at, rowid LIMIT ?`, ts(now), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []memberDrop
	for rows.Next() {
		var d memberDrop
		var seen sql.NullString
		if err := rows.Scan(&d.TeamID, &d.AccountID, &seen, &d.Tries); err != nil {
			return nil, err
		}
		if seen.Valid {
			d.SeenAt = parseTS(seen.String)
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// memberDropWait is how long d waits after its tries-th failure.
func memberDropWait(tries int) time.Duration {
	w := memberDropFirstWait
	for i := 1; i < tries && w < memberDropMaxWait; i++ {
		w *= 2
	}
	return min(w, memberDropMaxWait)
}

// memberDropFailed records a failed try of d at now: it waits longer.
func (s *Store) memberDropFailed(d memberDrop, now time.Time) error {
	seen := d.SeenAt
	if seen.IsZero() {
		seen = now
	}
	_, err := s.db.Exec(`UPDATE door_member_drops SET seen_at = ?, tries = ?, next_try_at = ? WHERE team_id = ? AND account_id = ?`,
		ts(seen), d.Tries+1, ts(now.Add(memberDropWait(d.Tries+1))), d.TeamID, d.AccountID)
	return err
}

// memberDropDone forgets d, and records d's running grants for a time
// on the team's apps as ended at at.
func (s *Store) memberDropDone(d memberDrop, at time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE access_requests SET state = ?, ended_at = ? WHERE team_id = ? AND account_id = ? AND state = ? AND ends_at IS NOT NULL`,
		reqEnded, ts(at), d.TeamID, d.AccountID, reqApproved); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE access_requests SET state = ?, decided_at = ? WHERE team_id = ? AND account_id = ? AND state = ?`,
		reqDropped, ts(at), d.TeamID, d.AccountID, reqOpen); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM door_member_drops WHERE team_id = ? AND account_id = ?`, d.TeamID, d.AccountID); err != nil {
		return err
	}
	return tx.Commit()
}

// memberDropBatch is the most people one sweep takes off apps.
const memberDropBatch = 50

// dropLeftMembers takes the people who left a team off its apps' lists.
func (s *Server) dropLeftMembers(ctx context.Context) {
	ds, err := s.store.memberDrops(s.now(), memberDropBatch)
	if err != nil {
		s.log.ErrorContext(ctx, "the people who left a team could not be read", "err", err)
		return
	}
	for _, d := range ds {
		if ctx.Err() != nil {
			return
		}
		appsOK, vpnOK := s.dropFromTeamApps(ctx, d)
		if !appsOK || !vpnOK {
			if vpnOK && !d.SeenAt.IsZero() && s.now().Sub(d.SeenAt) >= memberDropGiveUp {
				s.log.WarnContext(ctx, "a person who left a team could not be taken off its apps for 7 days; giving up (the servers' doors still refuse them)",
					"team", d.TeamID, "account", d.AccountID)
			} else {
				if err := s.store.memberDropFailed(d, s.now()); err != nil {
					s.log.ErrorContext(ctx, "a failed try to take a person off a team's apps could not be recorded", "err", err)
				}
				continue
			}
		}
		if err := s.store.memberDropDone(d, s.now()); err != nil {
			s.log.ErrorContext(ctx, "a person who left a team could not be marked done", "err", err)
		}
	}
}

// dropFromTeamApps takes d's person off every app of the team's servers
// that lists them (appsOK) and revokes their VPN devices on every server
// (vpnOK); each is false when a server did not answer or refused. The two
// are independent: one failing never skips the other.
func (s *Server) dropFromTeamApps(ctx context.Context, d memberDrop) (appsOK, vpnOK bool) {
	ins, err := s.store.ListInstalls(d.TeamID)
	if err != nil {
		s.log.ErrorContext(ctx, "a team's servers could not be read", "err", err)
		return false, false
	}
	// Invited back: their devices since are theirs to keep. Not known
	// (a database error): revoke nothing this time.
	back, known := false, true
	if m, err := s.store.MembershipOf(d.AccountID); err == nil {
		back = m.TeamID == d.TeamID && !m.Expired(s.now())
	} else if !errors.Is(err, ErrNotFound) {
		s.log.ErrorContext(ctx, "whether a person who left was invited back could not be read; their VPN devices wait for the next sweep", "err", err)
		known = false
	}
	appsOK, vpnOK = true, true
	for i := range ins {
		in := &ins[i]
		c, opened := s.installClient(in)
		if !opened {
			s.log.WarnContext(ctx, "a server's key could not be opened to take a person who left the team off it; the sweep tries again", "install", in.ID)
			appsOK, vpnOK = false, false
			continue
		}
		// Their VPN devices on every server, front door or not (network.go):
		// a private network turned off keeps its devices.
		// A server whose release is known to have no private network has
		// no devices: done, and so does one that never checked in (it
		// cannot run that release). Once it has, a read revokes leavers
		// (revokeLeavers). A release not known (a read error, or not a
		// release) is tried again.
		switch status := s.networkStatus(ctx, in); {
		case status == networkOld:
		case status == networkNever:
			// Said once per member drop: a row that never checks in (one
			// added again after its server last checked in) is not retried.
			s.log.InfoContext(ctx, "a server that never checked in has no VPN devices to revoke for a person who left; counted as done", "install", in.ID)
		case status == networkUnknown:
			s.log.WarnContext(ctx, "a server's release is not known, so a person who left could not have their VPN devices revoked there yet; the sweep tries again", "install", in.ID)
			vpnOK = false
		case !known:
			vpnOK = false
		case !back && !s.revokeMemberVPNs(ctx, c, d.AccountID):
			s.log.WarnContext(ctx, "a person who left the team could not have their VPN devices revoked on a server yet; the sweep tries again", "install", in.ID)
			vpnOK = false
		}
		// A server without a front door lets no one in by these lists. A
		// member removed loses access at once: the console's own call.
		if _, ready, err := s.store.doorReadyFor(in.ID); err != nil {
			s.log.ErrorContext(ctx, "a server's front door could not be read", "err", err)
			appsOK = false
		} else if ready && !s.dropFromServer(s.asConsole(ctx, *in), c, d.AccountID) {
			s.log.WarnContext(ctx, "a person who left the team could not be taken off a server's apps yet; the sweep tries again", "install", in.ID)
			appsOK = false
		}
	}
	return appsOK, vpnOK
}

// dropFromServer takes account off every app of c that lists it.
func (s *Server) dropFromServer(ctx context.Context, c *client.Client, account int64) bool {
	lctx, cancel := context.WithTimeout(ctx, gatewayTimeout)
	defer cancel()
	apps, err := c.ListApps(lctx)
	if client.StatusCode(err) == http.StatusNotFound {
		return true // a server without apps
	}
	if err != nil {
		return false
	}
	for _, a := range apps {
		if a.Access == "" || !slices.Contains(a.Members, account) || appGone(a.State) || !isInstallID(a.ID) {
			continue
		}
		if _, err := c.RemoveAppMembers(lctx, a.ID, []int64{account}); err != nil && client.StatusCode(err) != http.StatusNotFound {
			return false
		}
	}
	return true
}
