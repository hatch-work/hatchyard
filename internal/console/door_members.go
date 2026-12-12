package console

// People who leave a team come off its private apps' lists. A membership
// that ends for any reason leaves a row in door_member_drops (a trigger,
// door_store.go); the push sweep (SweepIssuers) takes the person off
// every app of the team's servers that lists them, as a removal each
// server makes to its list as saved (client.RemoveAppMembers), and drops
// the row once every server took it. A server that does not answer keeps
// the row for the next sweep. So an invite back starts with no app
// opened by an old list, and their grants for a time are recorded ended.

import (
	"context"
	"net/http"
	"slices"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

// memberDrop is one person to take off a team's apps.
type memberDrop struct {
	TeamID, AccountID int64
}

// memberDrops is the people still to take off their old team's apps,
// at most limit.
func (s *Store) memberDrops(limit int) ([]memberDrop, error) {
	rows, err := s.db.Query(`SELECT team_id, account_id FROM door_member_drops ORDER BY rowid LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []memberDrop
	for rows.Next() {
		var d memberDrop
		if err := rows.Scan(&d.TeamID, &d.AccountID); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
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
	ds, err := s.store.memberDrops(memberDropBatch)
	if err != nil {
		s.log.ErrorContext(ctx, "the people who left a team could not be read", "err", err)
		return
	}
	for _, d := range ds {
		if ctx.Err() != nil {
			return
		}
		if !s.dropFromTeamApps(ctx, d) {
			continue
		}
		if err := s.store.memberDropDone(d, s.now()); err != nil {
			s.log.ErrorContext(ctx, "a person who left a team could not be marked done", "err", err)
		}
	}
}

// dropFromTeamApps takes d's person off every app of the team's servers
// that lists them; false when a server did not answer or refused.
func (s *Server) dropFromTeamApps(ctx context.Context, d memberDrop) bool {
	ins, err := s.store.ListInstalls(d.TeamID)
	if err != nil {
		s.log.ErrorContext(ctx, "a team's servers could not be read", "err", err)
		return false
	}
	ok := true
	for i := range ins {
		in := &ins[i]
		c, opened := s.installClient(in)
		if !opened {
			ok = false
			continue
		}
		if !s.dropFromServer(ctx, c, d.AccountID) {
			s.log.WarnContext(ctx, "a person who left the team could not be taken off a server's apps yet; the sweep tries again", "install", in.ID)
			ok = false
		}
	}
	return ok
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
