package console

import (
	"database/sql"
	"log/slog"
	"time"

	"github.com/hatch-work/hatchyard/internal/obs"
)

// Problems the console raises itself (console_problems), as opposed to those
// a gateway reports. Each has a key, so the same problem raised twice is one
// row: opening an open problem changes nothing, and opening a cleared one
// starts a new episode. The Health page lists the open ones, and the health
// sweep alerts each once per episode, keyed "console:<key>".

// Console problem kinds. Each has a plain label in problemLabels (health.go).
const (
	problemPaidOrderRetrying = "paid_order_retrying"
	problemPaidOrderSlow     = "paid_order_slow"
	problemPaidUnplaced      = "paid_checkout_unplaced"
	problemStripeVersion     = "stripe_version"
	problemPlanUnknown       = "plan_unknown"
	problemPriceMismatch     = "price_mismatch"
	problemCheckoutMismatch  = "checkout_mismatch"
	problemHoldIncomplete    = "hold_incomplete"
	problemDeleteBlocked     = "delete_blocked"
	problemMailOff           = "mail_off"
	problemMailStuck         = "mail_stuck"
	problemExtraServer       = "extra_server"
	problemPaidTwice         = "paid_twice"

	problemDomainAmount         = "domain_amount_mismatch"
	problemDomainNotOurs        = "domain_already_owned"
	problemDomainGaveUp         = "domain_register_gave_up"
	problemDomainRefundStuck    = "domain_refund_stuck"
	problemDomainRefundedByHand = "domain_refunded_by_hand"
	problemDomainOvercharged    = "domain_overcharged"
	problemDomainPointStuck     = "domain_point_stuck"
	problemDomainRenewalDue     = "domain_renewal_due"
	// problemDomainRenewChargeUnknown: a renewal's charge was never
	// confirmed, so it may have been taken without a renewal.
	problemDomainRenewChargeUnknown = "domain_renew_charge_unknown"
	problemPlanUnpaid               = "plan_unpaid"
	problemPlanEnded                = "plan_ended"
	problemDomainPaidWhileOff       = "domain_paid_while_off"
	problemDomainSweep              = "domain_sweep_failed"
	problemDomainOffRegistering     = "domain_registering_while_off"

	// A template remove found an ArgoCD application with a planned name that
	// is not the install's (templates_run.go).
	problemTemplateAppNotOurs = "template_app_not_ours"

	// A platform upgrade left building blocks on their old version
	// (upgrade_blocks.go).
	problemBlockUpgrade = "block_upgrade"

	// The network watch (netwatch.go) found a server not answering, with
	// internal ports open, with a certificate close to expiring or not
	// valid, or with an address that does not point at it.
	problemServerDown    = "server_down"
	problemServerPorts   = "server_ports_open"
	problemServerCert    = "server_cert_expiring"
	problemServerAddress = "server_address"
)

// consoleProblem is one open problem the console raised. TeamID is 0 when
// the problem is not about one team.
type consoleProblem struct {
	Key, Kind, Detail string
	TeamID            int64
	OpenedAt          time.Time
}

// consoleProblemRow is a console problem as the Health page draws it.
type consoleProblemRow struct {
	key, kind string // for the sweep's alert
	teamID    int64
	Label     string // the kind in plain words
	Team      string // the team's name, or empty when it is about no team
	Since     string // "2 hours ago"
	Detail    string
}

// OpenProblem opens the problem key. It does nothing while key is open; a
// cleared key opens again with kind, team, detail and time at. teamID 0 is
// no team.
func (s *Store) OpenProblem(key, kind string, teamID int64, detail string, at time.Time) error {
	_, err := s.OpenProblemOpened(key, kind, teamID, detail, at)
	return err
}

// OpenProblemOpened is OpenProblem that also reports whether this call
// opened the problem, starting a new episode: false when key was already
// open.
func (s *Store) OpenProblemOpened(key, kind string, teamID int64, detail string, at time.Time) (bool, error) {
	var team any
	if teamID != 0 {
		team = teamID
	}
	res, err := s.db.Exec(`INSERT INTO console_problems (key, kind, team_id, detail, opened_at) VALUES (?, ?, ?, ?, ?)
ON CONFLICT(key) DO UPDATE SET kind = excluded.kind, team_id = excluded.team_id, detail = excluded.detail,
  opened_at = excluded.opened_at, cleared_at = NULL
WHERE console_problems.cleared_at IS NOT NULL`, key, kind, team, detail, ts(at))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// SetProblemDetail changes the open problem key's detail; a cleared or
// unknown key is left as it is.
func (s *Store) SetProblemDetail(key, detail string) error {
	_, err := s.db.Exec(`UPDATE console_problems SET detail = ? WHERE key = ? AND cleared_at IS NULL`, detail, key)
	return err
}

// ProblemKnown reports whether the problem key was ever opened, open or
// cleared.
func (s *Store) ProblemKnown(key string) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT count(*) FROM console_problems WHERE key = ?`, key).Scan(&n)
	return n > 0, err
}

// ClearProblem clears the problem key at at, if it is open.
func (s *Store) ClearProblem(key string, at time.Time) error {
	_, err := s.ClearProblemCleared(key, at)
	return err
}

// ClearProblemCleared is ClearProblem that also reports whether this call
// cleared the problem: false when key was not open.
func (s *Store) ClearProblemCleared(key string, at time.Time) (bool, error) {
	res, err := s.db.Exec(`UPDATE console_problems SET cleared_at = ? WHERE key = ? AND cleared_at IS NULL`, ts(at), key)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// OpenProblems lists the open problems, oldest first.
func (s *Store) OpenProblems() ([]consoleProblem, error) {
	rows, err := s.db.Query(`SELECT key, kind, team_id, detail, opened_at FROM console_problems
WHERE cleared_at IS NULL ORDER BY opened_at, key`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []consoleProblem
	for rows.Next() {
		var p consoleProblem
		var team sql.NullInt64
		var opened string
		if err := rows.Scan(&p.Key, &p.Kind, &team, &p.Detail, &opened); err != nil {
			return nil, err
		}
		p.TeamID = team.Int64
		p.OpenedAt = parseTS(opened)
		out = append(out, p)
	}
	return out, rows.Err()
}

// consoleProblemKey is the health sweep's key, and the alert's, for the
// console problem key.
func consoleProblemKey(key string) string { return "console:" + key }

// consoleProblemRows are the open console problems as the Health page draws
// them; ok is false when they could not be read.
func (s *Server) consoleProblemRows(now time.Time) (rows []consoleProblemRow, ok bool) {
	ps, err := s.store.OpenProblems()
	if err != nil {
		s.log.Error("health: the console's own problems could not be read", "err", err)
		return nil, false
	}
	names := map[int64]string{}
	for _, p := range ps {
		row := consoleProblemRow{key: p.Key, kind: p.Kind, teamID: p.TeamID, Label: problemLabel(p.Kind),
			Since: agoText(now, p.OpenedAt), Detail: shorten(obs.HidePII(p.Detail))}
		if p.TeamID != 0 {
			name, seen := names[p.TeamID]
			if !seen {
				if t, err := s.store.Team(p.TeamID); err == nil {
					name = t.Name
				} else {
					name = "Removed team"
				}
				names[p.TeamID] = name
			}
			row.Team = shorten(name)
		}
		rows = append(rows, row)
	}
	return rows, true
}

// alertAfterKinds are the console problem kinds raised the moment a read
// sees them, which the health sweep alerts only once they have lasted
// alertAfter: a tunnel that blips during a restart pages nobody.
var alertAfterKinds = map[string]bool{
	problemNetConnectorOffline:  true,
	problemNetTunnelDown:        true,
	problemNetVPNNeverConnected: true,
}

// consoleHealthProblem is the health sweep's watch on one open console
// problem: it alerts at once, as the code that raised it already waited,
// except a kind in alertAfterKinds, which waits alertAfter.
func consoleHealthProblem(p consoleProblemRow) healthProblem {
	attrs := []slog.Attr{slog.String("problem_key", p.key), slog.String("kind", p.kind), slog.String("message", p.Detail)}
	if p.teamID != 0 {
		attrs = append(attrs, slog.Int64("team_id", p.teamID))
	}
	return healthProblem{"health: the console raised a problem: " + p.Label, consoleProblemKey(p.key), attrs, !alertAfterKinds[p.kind]}
}
