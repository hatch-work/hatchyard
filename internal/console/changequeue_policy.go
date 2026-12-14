package console

// The change queue's policy (design: change queue, 3.4 and 3.7): when a
// team's changes go live (its time zone, any time or in windows, and its
// freezes) and who approves them (admins by role, and the members an admin
// marks "Can approve changes"). The console keeps it; every server of the
// team gets it whole (PUT /api/change-policy) when an admin changes it,
// when a member's role changes or they leave, and again on every issuer
// sweep, the way team settings are sent (teamsettings.go).
//
// The version goes up whenever what would be sent differs from what was
// last sent, so a member who joins, leaves or whose access ends reaches
// every server at the next sweep, and a server never sees two policies
// with one version.

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/client"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// changeQueueMigration is migration 59: the approvers an admin marked, the
// team's schedule, and its time zone. A team without a change_policies
// row has the day-1 schedule (any time, no freezes).
const changeQueueMigration = `
-- The members a team admin marked "Can approve changes" (changequeue_policy.go).
-- Admins approve by their role and are never listed.
CREATE TABLE change_approvers (
  team_id    INTEGER NOT NULL REFERENCES teams(id) ON DELETE CASCADE,
  account_id INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
  granted_by INTEGER NOT NULL,
  granted_at TEXT NOT NULL,
  PRIMARY KEY (team_id, account_id)
);
-- When the team's changes go live: values_json is {any_time, windows,
-- freezes}. version is the last version sent to its servers and
-- content_hash what was sent at it; a change to what would be sent takes
-- the next version.
CREATE TABLE change_policies (
  team_id      INTEGER PRIMARY KEY REFERENCES teams(id) ON DELETE CASCADE,
  version      INTEGER NOT NULL CHECK (version >= 0),
  values_json  TEXT NOT NULL DEFAULT '{}',
  content_hash TEXT NOT NULL DEFAULT '',
  updated_by   INTEGER NOT NULL DEFAULT 0,
  updated_at   TEXT NOT NULL
);
-- The team's IANA time zone, such as Europe/Amsterdam; '' until an admin
-- chooses one.
ALTER TABLE teams ADD COLUMN time_zone TEXT NOT NULL DEFAULT '';
`

// changeSchedule is when a team's changes go live, as the Team page keeps
// it: any time, or only in Windows; never during Freezes.
type changeSchedule struct {
	AnyTime bool                 `json:"any_time"`
	Windows []model.ChangeWindow `json:"windows"`
	Freezes []model.ChangeFreeze `json:"freezes"`
}

// defaultChangeSchedule is a team's schedule before an admin chooses one:
// any time (design 8.1), no freezes.
func defaultChangeSchedule() changeSchedule {
	return changeSchedule{AnyTime: true, Windows: []model.ChangeWindow{}, Freezes: []model.ChangeFreeze{}}
}

// defaultChangeZone is the zone sent while a team has chosen none. With
// changes going live at any time it decides nothing.
const defaultChangeZone = "UTC"

// TeamTimeZone is team teamID's time zone, "" when none is chosen.
func (s *Store) TeamTimeZone(teamID int64) (string, error) {
	return teamTimeZoneIn(s.db, teamID)
}

func teamTimeZoneIn(q queryRower, teamID int64) (string, error) {
	var tz string
	err := q.QueryRow(`SELECT time_zone FROM teams WHERE id = ?`, teamID).Scan(&tz)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return tz, err
}

// ChangeSchedule is team teamID's schedule.
func (s *Store) ChangeSchedule(teamID int64) (changeSchedule, error) {
	sch, _, _, err := changePolicyRowIn(s.db, teamID)
	return sch, err
}

// changePolicyRowIn is team teamID's schedule, the version last sent and
// its hash; the default schedule at version 0 without a row.
func changePolicyRowIn(q queryRower, teamID int64) (changeSchedule, int, string, error) {
	var (
		version   int
		raw, hash string
	)
	err := q.QueryRow(`SELECT version, values_json, content_hash FROM change_policies WHERE team_id = ?`, teamID).Scan(&version, &raw, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		return defaultChangeSchedule(), 0, "", nil
	}
	if err != nil {
		return changeSchedule{}, 0, "", err
	}
	sch := defaultChangeSchedule()
	if err := json.Unmarshal([]byte(raw), &sch); err != nil {
		return changeSchedule{}, 0, "", err
	}
	if sch.Windows == nil {
		sch.Windows = []model.ChangeWindow{}
	}
	if sch.Freezes == nil {
		sch.Freezes = []model.ChangeFreeze{}
	}
	return sch, version, hash, nil
}

// SetChangeSchedule stores team teamID's time zone and schedule for
// account accountID, with an audit line, in one transaction. It reports
// whether anything changed; the next send takes a new version.
func (s *Store) SetChangeSchedule(teamID, accountID int64, tz string, sch changeSchedule, at time.Time) (bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	curTZ, err := teamTimeZoneIn(tx, teamID)
	if err != nil {
		return false, err
	}
	cur, version, hash, err := changePolicyRowIn(tx, teamID)
	if err != nil {
		return false, err
	}
	was, _ := json.Marshal(cur)
	now, err := json.Marshal(sch)
	if err != nil {
		return false, err
	}
	if curTZ == tz && string(was) == string(now) {
		return false, nil
	}
	if _, err := tx.Exec(`UPDATE teams SET time_zone = ? WHERE id = ?`, tz, teamID); err != nil {
		return false, err
	}
	if _, err := tx.Exec(`INSERT INTO change_policies (team_id, version, values_json, content_hash, updated_by, updated_at) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (team_id) DO UPDATE SET values_json = excluded.values_json, updated_by = excluded.updated_by, updated_at = excluded.updated_at`,
		teamID, version, string(now), hash, accountID, ts(at)); err != nil {
		return false, err
	}
	how := "any time"
	if !sch.AnyTime {
		how = plainCount(len(sch.Windows), "window", "windows")
	}
	detail := "team " + strconv.FormatInt(teamID, 10) + ": zone " + orNone(tz) + ", " + how + ", " + plainCount(len(sch.Freezes), "freeze", "freezes")
	if err := auditTo(tx, accountID, "change_policy_changed", detail, at); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// orNone is v, or "none" when it is empty, for the audit log.
func orNone(v string) string {
	if v == "" {
		return "none"
	}
	return v
}

// ChangeApprovers are the members of team teamID an admin marked "Can
// approve changes".
func (s *Store) ChangeApprovers(teamID int64) (map[int64]bool, error) {
	return changeApproversIn(s.db, teamID)
}

// querier is a database or a transaction, for reads of many rows.
type querier interface {
	Query(string, ...any) (*sql.Rows, error)
}

func changeApproversIn(q querier, teamID int64) (map[int64]bool, error) {
	rows, err := q.Query(`SELECT account_id FROM change_approvers WHERE team_id = ?`, teamID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]bool{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

// SetChangeApprover marks member accountID of team teamID as one who may
// approve changes, or not, for admin byID, with an audit line. It reports
// whether anything changed.
func (s *Store) SetChangeApprover(teamID, accountID, byID int64, on bool, at time.Time) (bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var res sql.Result
	if on {
		res, err = tx.Exec(`INSERT INTO change_approvers (team_id, account_id, granted_by, granted_at) VALUES (?, ?, ?, ?) ON CONFLICT DO NOTHING`,
			teamID, accountID, byID, ts(at))
	} else {
		res, err = tx.Exec(`DELETE FROM change_approvers WHERE team_id = ? AND account_id = ?`, teamID, accountID)
	}
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return false, err
	}
	detail := "team " + strconv.FormatInt(teamID, 10) + " account " + strconv.FormatInt(accountID, 10) + " " + onOff(on)
	if err := auditTo(tx, byID, "change_approver_set", detail, at); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// approverRole is the one role an admin may mark "Can approve changes":
// admins approve by their role, and contributors (the team's outside,
// time-limited people) never approve.
const approverRole = RoleDeveloper

// countsAsApprover reports whether a member with role and an approver
// mark (marked) may approve as one: the mark counts for approverRole only,
// wherever it is read (the policy, the console's own check, the Team page).
func countsAsApprover(role Role, marked bool) bool { return role == approverRole && marked }

// dropChangeApprover forgets that a member who left team teamID could
// approve, so they would not again were they to come back.
func (s *Store) dropChangeApprover(teamID, accountID int64) error {
	_, err := s.db.Exec(`DELETE FROM change_approvers WHERE team_id = ? AND account_id = ?`, teamID, accountID)
	return err
}

// changePolicyMembers are team teamID's members as the policy lists them:
// turned-on accounts whose access has not ended at now, by account id.
func changePolicyMembers(tx *sql.Tx, teamID int64, now time.Time) ([]model.ChangeMember, error) {
	approvers, err := changeApproversIn(tx, teamID)
	if err != nil {
		return nil, err
	}
	rows, err := tx.Query(`SELECT `+membershipColumns+membershipFrom+activeMember+`m.team_id = ? ORDER BY m.account_id`, teamID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.ChangeMember{}
	for rows.Next() {
		m, err := scanMembership(rows)
		if err != nil {
			return nil, err
		}
		if m.Expired(now) {
			continue
		}
		out = append(out, model.ChangeMember{Account: subjectOf(m.AccountID), Email: m.Email, Role: string(m.Role),
			Approver: countsAsApprover(m.Role, approvers[m.AccountID])})
	}
	return out, rows.Err()
}

// changePolicyHash is the hex SHA-256 of p as JSON without its version
// and hash: what the policy says.
func changePolicyHash(p model.ChangePolicy) string {
	p.Version, p.ContentHash = 0, ""
	b, err := json.Marshal(p)
	if err != nil {
		panic(err) // the policy is plain values; it always encodes
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// changePolicyToSend is team teamID's policy as its servers take it at
// now. When it says something other than the last one sent, it takes the
// next version, kept in the same transaction.
func (s *Store) changePolicyToSend(teamID int64, now time.Time) (model.ChangePolicy, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return model.ChangePolicy{}, err
	}
	defer tx.Rollback()
	tz, err := teamTimeZoneIn(tx, teamID)
	if err != nil {
		return model.ChangePolicy{}, err
	}
	if tz == "" {
		tz = defaultChangeZone
	}
	sch, version, hash, err := changePolicyRowIn(tx, teamID)
	if err != nil {
		return model.ChangePolicy{}, err
	}
	members, err := changePolicyMembers(tx, teamID, now)
	if err != nil {
		return model.ChangePolicy{}, err
	}
	p := model.ChangePolicy{TimeZone: tz, AnyTime: sch.AnyTime, Windows: sch.Windows, Freezes: sch.Freezes, Members: members}
	p.ContentHash = changePolicyHash(p)
	if p.ContentHash == hash && version >= 1 {
		p.Version = version
		return p, nil
	}
	p.Version = version + 1
	vals, err := json.Marshal(sch)
	if err != nil {
		return model.ChangePolicy{}, err
	}
	if _, err := tx.Exec(`INSERT INTO change_policies (team_id, version, values_json, content_hash, updated_at) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (team_id) DO UPDATE SET version = excluded.version, content_hash = excluded.content_hash`,
		teamID, p.Version, string(vals), p.ContentHash, ts(now)); err != nil {
		return model.ChangePolicy{}, err
	}
	return p, tx.Commit()
}

// RaiseChangePolicyVersion makes team teamID's policy version at least
// have, and its next send take the version after: a server already had
// have (the console's database came back from an older backup).
func (s *Store) RaiseChangePolicyVersion(teamID int64, have int, at time.Time) error {
	_, err := s.db.Exec(`INSERT INTO change_policies (team_id, version, values_json, updated_at) VALUES (?, ?, ?, ?)
		ON CONFLICT (team_id) DO UPDATE SET version = max(version, excluded.version), content_hash = ''`,
		teamID, have, mustJSON(defaultChangeSchedule()), ts(at))
	return err
}

// mustJSON is v as JSON; v is plain values that always encode.
func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// pushChangePolicy sends in's server its team's change policy. A server
// that already has a newer version (409 stale) has the console's version
// raised past it and is sent the policy once more. A server without the
// route (404, older than the change queue) is logged once and left alone.
func (s *Server) pushChangePolicy(ctx context.Context, in *Install) error {
	c, ok := s.installClient(in)
	if !ok {
		return errKeyUnopened
	}
	ctx, cancel := context.WithTimeout(ctx, gatewayTimeout)
	defer cancel()
	for try := 0; ; try++ {
		p, err := s.store.changePolicyToSend(in.TeamID, s.now())
		if err != nil {
			return err
		}
		_, err = c.PutChangePolicy(ctx, p)
		if have, stale := client.StaleHave(err); stale && try == 0 {
			if err := s.store.RaiseChangePolicyVersion(in.TeamID, have, s.now()); err != nil {
				return err
			}
			continue
		}
		switch {
		case err == nil:
			s.policyUnoffered.forget(in.ID)
			return nil
		case client.StatusCode(err) == http.StatusNotFound:
			if s.policyUnoffered.first(in.ID) {
				s.log.InfoContext(ctx, "a server takes no change policy yet, so it lets changes go live at any time and only admins approve until it is upgraded", "install", in.ID)
			}
			return nil
		}
		return err
	}
}

// policyPush is how sending a team's change policy to its servers went.
type policyPush int

const (
	policySent      policyPush = iota // every server has it
	policyUnreached                   // some server could not be reached; the sweep tries again
	policyRefused                     // some server refused it; trying again changes nothing
)

// pushChangePolicyAll sends every server of team teamID its change
// policy, and says how that went (the worst outcome of any server).
func (s *Server) pushChangePolicyAll(ctx context.Context, teamID int64) policyPush {
	ins, err := s.store.ListInstalls(teamID)
	if err != nil {
		s.log.ErrorContext(ctx, "the team's servers could not be listed to send its change policy", "err", err)
		return policyUnreached
	}
	worst := policySent
	for i := range ins {
		worst = max(worst, s.pushChangePolicyLogged(ctx, &ins[i]))
	}
	return worst
}

// pushChangePolicyLogged is pushChangePolicy with a failure logged: a
// refusal (the server answered 4xx) at error level, since every sweep
// will be refused the same way until someone acts.
func (s *Server) pushChangePolicyLogged(ctx context.Context, in *Install) policyPush {
	err := s.pushChangePolicy(ctx, in)
	switch code := client.StatusCode(err); {
	case err == nil:
		return policySent
	case code >= 400 && code < 500:
		s.log.ErrorContext(ctx, "a server refused its team's change policy; it keeps the last one it took", "install", in.ID, "err", err)
		return policyRefused
	}
	s.log.WarnContext(ctx, "a server could not be sent its team's change policy; the issuer sweep tries again", "install", in.ID, "err", err)
	return policyUnreached
}

// policyNotice is what an admin is told after a change that is sent to
// the team's servers, given how sending went.
func policyNotice(p policyPush) string {
	switch p {
	case policyRefused:
		return " A server refused it and keeps its last rules. Upgrade that workspace in its settings; if it still refuses, contact support."
	case policyUnreached:
		return " A server that couldn't be reached right now gets it within " + plainMinutes(issuerSweepEvery.Minutes()) + "."
	}
	return ""
}

// syncChangePolicies sends every server its team's change policy: the
// periodic resync, run by the issuer sweep.
func (s *Server) syncChangePolicies(ctx context.Context) {
	ins, err := s.store.allInstalls()
	if err != nil {
		s.log.ErrorContext(ctx, "the servers could not be listed to send their teams' change policies", "err", err)
		return
	}
	for i := range ins {
		if ctx.Err() != nil {
			return
		}
		if s.pushChangePolicyLogged(ctx, &ins[i]) == policySent {
			s.backfillKeyOwners(ctx, &ins[i])
		}
	}
}
