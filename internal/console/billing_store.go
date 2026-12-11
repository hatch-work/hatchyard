package console

import (
	"database/sql"
	"errors"
	"time"
)

// billingSub is a team's Stripe subscription as the console last read it.
// Status is the console's mapping of Stripe's (active, past_due, unpaid,
// canceled). StripeUpdated is the subscription's own change time from
// Stripe: an older write never replaces a newer one. PastDueSince is set
// when the status first leaves active for past_due or unpaid; EndedAt is the
// later of PeriodEnd and the first time the console saw canceled.
type billingSub struct {
	TeamID            int64
	SubscriptionID    string
	Plan              string
	Interval          string
	Status            string
	PeriodEnd         time.Time
	CancelAtPeriodEnd bool
	PastDueSince      *time.Time
	EndedAt           *time.Time
	StripeUpdated     int64
	UpdatedAt         time.Time
}

// billingCheckout is one Checkout the console started. ID is random and is
// also the idempotency key sent to Stripe; SessionID is "" until Stripe
// answers.
type billingCheckout struct {
	ID        string
	TeamID    int64
	AccountID int64
	Plan      string
	Interval  string
	SessionID string
	State     string
	CreatedAt time.Time
}

// Checkout states.
const (
	checkoutOpen    = "open"
	checkoutPaid    = "paid"
	checkoutExpired = "expired"
)

// Hold reasons, the CHECK values of billing_holds.reason.
const (
	holdUnpaid = "unpaid"
	holdEnded  = "ended"
)

// heldApp is an app the console stopped while holding a workspace.
type heldApp struct {
	InstallRow string
	AppID      string
}

// tsOrNil is ts(*t), or NULL when t is nil.
func tsOrNil(t *time.Time) any {
	if t == nil {
		return nil
	}
	return ts(*t)
}

// timeOrNil is the parsed time, or nil for NULL.
func timeOrNil(s sql.NullString) *time.Time {
	if !s.Valid {
		return nil
	}
	t := parseTS(s.String)
	return &t
}

// --- customers ---

// BillingCustomer is the team's Stripe customer id, or ErrNotFound.
func (s *Store) BillingCustomer(teamID int64) (string, error) {
	var id string
	err := s.db.QueryRow(`SELECT stripe_customer_id FROM billing_customers WHERE team_id = ?`, teamID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return id, err
}

// PutBillingCustomer records the team's Stripe customer, replacing any
// earlier one (a customer deleted in Stripe is made again).
func (s *Store) PutBillingCustomer(teamID int64, customerID string, at time.Time) error {
	_, err := s.db.Exec(`INSERT INTO billing_customers (team_id, stripe_customer_id, created_at) VALUES (?, ?, ?)
		ON CONFLICT(team_id) DO UPDATE SET stripe_customer_id = excluded.stripe_customer_id, created_at = excluded.created_at`,
		teamID, customerID, ts(at))
	return err
}

// --- checkouts ---

const checkoutCols = `id, team_id, account_id, plan, interval, COALESCE(stripe_session_id, ''), state, created_at`

func scanCheckout(row interface{ Scan(...any) error }) (billingCheckout, error) {
	var c billingCheckout
	var created string
	err := row.Scan(&c.ID, &c.TeamID, &c.AccountID, &c.Plan, &c.Interval, &c.SessionID, &c.State, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return billingCheckout{}, ErrNotFound
	}
	c.CreatedAt = parseTS(created)
	return c, err
}

// CreateCheckout records a new checkout. An empty State is open.
func (s *Store) CreateCheckout(c billingCheckout) error {
	if c.State == "" {
		c.State = checkoutOpen
	}
	_, err := s.db.Exec(`INSERT INTO billing_checkouts (id, team_id, account_id, plan, interval, stripe_session_id, state, created_at)
		VALUES (?, ?, ?, ?, ?, NULLIF(?, ''), ?, ?)`,
		c.ID, c.TeamID, c.AccountID, c.Plan, c.Interval, c.SessionID, c.State, ts(c.CreatedAt))
	return err
}

// SetCheckoutSession records the Checkout Session Stripe made for the open
// checkout id. A checkout's session is never swapped: ErrNotFound when the
// checkout is not open or already has another session.
func (s *Store) SetCheckoutSession(id, sessionID string) error {
	res, err := s.db.Exec(`UPDATE billing_checkouts SET stripe_session_id = ?
		WHERE id = ? AND state = ? AND (stripe_session_id IS NULL OR stripe_session_id = ?)`, sessionID, id, checkoutOpen, sessionID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// Checkout is the team's checkout id; another team's is ErrNotFound.
func (s *Store) Checkout(teamID int64, id string) (billingCheckout, error) {
	return scanCheckout(s.db.QueryRow(`SELECT `+checkoutCols+` FROM billing_checkouts WHERE id = ? AND team_id = ?`, id, teamID))
}

// CheckoutBySession is the checkout of a Stripe Checkout Session, or ErrNotFound.
func (s *Store) CheckoutBySession(sessionID string) (billingCheckout, error) {
	if sessionID == "" {
		return billingCheckout{}, ErrNotFound
	}
	return scanCheckout(s.db.QueryRow(`SELECT `+checkoutCols+` FROM billing_checkouts WHERE stripe_session_id = ?`, sessionID))
}

// ExpireCheckout marks the session's checkout expired, if it is still open:
// the session expired, or its delayed payment failed.
func (s *Store) ExpireCheckout(sessionID string) error {
	_, err := s.db.Exec(`UPDATE billing_checkouts SET state = ? WHERE stripe_session_id = ? AND state = ?`,
		checkoutExpired, sessionID, checkoutOpen)
	return err
}

// MarkCheckoutPending records that Stripe completed the open checkout id
// but its payment is still being confirmed. A second mark keeps the first
// time; a checkout that is no longer open is left as it is.
func (s *Store) MarkCheckoutPending(id string, at time.Time) error {
	_, err := s.db.Exec(`UPDATE billing_checkouts SET pending_since = ? WHERE id = ? AND state = ? AND pending_since IS NULL`,
		ts(at), id, checkoutOpen)
	return err
}

// CheckoutPending reports whether the team has an open checkout whose
// payment is being confirmed (MarkCheckoutPending).
func (s *Store) CheckoutPending(teamID int64) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT count(*) FROM billing_checkouts WHERE team_id = ? AND state = ? AND pending_since IS NOT NULL`,
		teamID, checkoutOpen).Scan(&n)
	return n > 0, err
}

// errLiveSubscription is ApplyPaidCheckout's answer when the team already
// has a different subscription that is not canceled: the customer paid
// twice (two tabs, or Back). The checkout is claimed as paid and nothing
// else is written; the caller raises a problem so the owner refunds by hand.
var errLiveSubscription = errors.New("the team already has a live subscription")

// ApplyPaidCheckout records a paid checkout once: it claims the open
// checkout, then writes the customer, the team's subscription and the
// team's plan tier (never lowering Enterprise), all in one transaction. An
// earlier subscription is replaced only when it is canceled, which is how a
// canceled team subscribes again; a different live one gives applied ==
// true with errLiveSubscription. applied is false, and nothing changes,
// when the checkout was not open.
func (s *Store) ApplyPaidCheckout(c billingCheckout, customerID string, sub billingSub, tier string, at time.Time) (applied bool, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`UPDATE billing_checkouts SET state = ? WHERE id = ? AND team_id = ? AND state = ?`,
		checkoutPaid, c.ID, c.TeamID, checkoutOpen)
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return false, err
	}
	var storedID, storedStatus string
	err = tx.QueryRow(`SELECT stripe_subscription_id, status FROM billing_subscriptions WHERE team_id = ?`, c.TeamID).Scan(&storedID, &storedStatus)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return false, err
	case storedID != sub.SubscriptionID && storedStatus != "canceled":
		if err := tx.Commit(); err != nil {
			return false, err
		}
		return true, errLiveSubscription
	}
	if _, err := tx.Exec(`INSERT INTO billing_customers (team_id, stripe_customer_id, created_at) VALUES (?, ?, ?)
		ON CONFLICT(team_id) DO UPDATE SET stripe_customer_id = excluded.stripe_customer_id, created_at = excluded.created_at
		WHERE billing_customers.stripe_customer_id != excluded.stripe_customer_id`,
		c.TeamID, customerID, ts(at)); err != nil {
		return false, err
	}
	var pastDue, ended *time.Time
	switch sub.Status {
	case "past_due", "unpaid":
		pastDue = &at
	case "canceled":
		e := at
		if sub.PeriodEnd.After(at) {
			e = sub.PeriodEnd
		}
		ended = &e
	}
	// A canceled row is replaced by a new subscription. The same
	// subscription is written under UpdateSubscription's rules: not over a
	// newer stamp, and never out of canceled.
	res, err = tx.Exec(`INSERT INTO billing_subscriptions (team_id, stripe_subscription_id, plan, interval, status,
			current_period_end, cancel_at_period_end, past_due_since, stripe_updated, updated_at, ended_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(team_id) DO UPDATE SET stripe_subscription_id = excluded.stripe_subscription_id,
			plan = excluded.plan, interval = excluded.interval, status = excluded.status,
			current_period_end = excluded.current_period_end, cancel_at_period_end = excluded.cancel_at_period_end,
			past_due_since = excluded.past_due_since, stripe_updated = excluded.stripe_updated,
			updated_at = excluded.updated_at, ended_at = excluded.ended_at
		WHERE billing_subscriptions.stripe_subscription_id != excluded.stripe_subscription_id
			OR (billing_subscriptions.stripe_updated <= excluded.stripe_updated
				AND NOT (billing_subscriptions.status = 'canceled' AND excluded.status != 'canceled'))`,
		c.TeamID, sub.SubscriptionID, sub.Plan, sub.Interval, sub.Status,
		ts(sub.PeriodEnd), boolInt(sub.CancelAtPeriodEnd), tsOrNil(pastDue), sub.StripeUpdated, ts(at), tsOrNil(ended))
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err != nil {
		return false, err
	} else if n > 0 {
		if _, err := tx.Exec(`UPDATE teams SET plan = ? WHERE id = ? AND plan != 'enterprise'`, tier, c.TeamID); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// UpdateSubscription writes sub over the team's stored subscription when it
// names the same Stripe subscription and its stamp is not older. Canceled
// is final in Stripe (paying again makes a new subscription), so a stored
// canceled subscription only takes further canceled writes. In the
// same statement, past_due_since keeps the first time the status left
// active (cleared when active again), and ended_at becomes the later of
// the period end and at the first time the status is canceled. The team's
// plan tier follows, never lowering Enterprise. written is false when
// nothing was written.
func (s *Store) UpdateSubscription(sub billingSub, tier string, at time.Time) (written bool, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	now, end := ts(at), ts(sub.PeriodEnd)
	res, err := tx.Exec(`UPDATE billing_subscriptions SET
			plan = ?, interval = ?, status = ?, current_period_end = ?, cancel_at_period_end = ?,
			past_due_since = CASE WHEN ? IN ('past_due', 'unpaid') THEN COALESCE(past_due_since, ?) ELSE NULL END,
			ended_at = CASE WHEN ? = 'canceled' THEN COALESCE(ended_at, MAX(?, ?)) ELSE NULL END,
			stripe_updated = ?, updated_at = ?
		WHERE team_id = ? AND stripe_subscription_id = ? AND stripe_updated <= ?
			AND NOT (status = 'canceled' AND ? != 'canceled')`,
		sub.Plan, sub.Interval, sub.Status, end, boolInt(sub.CancelAtPeriodEnd),
		sub.Status, now,
		sub.Status, end, now,
		sub.StripeUpdated, now,
		sub.TeamID, sub.SubscriptionID, sub.StripeUpdated, sub.Status)
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return false, err
	}
	if _, err := tx.Exec(`UPDATE teams SET plan = ? WHERE id = ? AND plan != 'enterprise'`, tier, sub.TeamID); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

const subCols = `team_id, stripe_subscription_id, plan, interval, status, current_period_end, cancel_at_period_end,
	past_due_since, ended_at, stripe_updated, updated_at`

func scanSub(row interface{ Scan(...any) error }) (billingSub, error) {
	var b billingSub
	var end, updated string
	var cancel int
	var pastDue, ended sql.NullString
	err := row.Scan(&b.TeamID, &b.SubscriptionID, &b.Plan, &b.Interval, &b.Status, &end, &cancel,
		&pastDue, &ended, &b.StripeUpdated, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return billingSub{}, ErrNotFound
	}
	if err != nil {
		return billingSub{}, err
	}
	b.PeriodEnd, b.UpdatedAt = parseTS(end), parseTS(updated)
	b.CancelAtPeriodEnd = cancel != 0
	b.PastDueSince, b.EndedAt = timeOrNil(pastDue), timeOrNil(ended)
	return b, nil
}

// Subscription is the team's subscription, or ErrNotFound.
func (s *Store) Subscription(teamID int64) (billingSub, error) {
	return scanSub(s.db.QueryRow(`SELECT `+subCols+` FROM billing_subscriptions WHERE team_id = ?`, teamID))
}

// SubscriptionByStripeID is the subscription with Stripe's id, or ErrNotFound.
func (s *Store) SubscriptionByStripeID(id string) (billingSub, error) {
	return scanSub(s.db.QueryRow(`SELECT `+subCols+` FROM billing_subscriptions WHERE stripe_subscription_id = ?`, id))
}

// AllSubscriptions is every team's subscription, by team id.
func (s *Store) AllSubscriptions() ([]billingSub, error) {
	rows, err := s.db.Query(`SELECT ` + subCols + ` FROM billing_subscriptions ORDER BY team_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []billingSub
	for rows.Next() {
		b, err := scanSub(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// --- Stripe events ---

// NoteStripeEvent records a webhook event id; fresh is false when it was
// already recorded.
func (s *Store) NoteStripeEvent(id, typ string, at time.Time) (fresh bool, err error) {
	res, err := s.db.Exec(`INSERT INTO stripe_events (id, type, received_at) VALUES (?, ?, ?) ON CONFLICT(id) DO NOTHING`, id, typ, ts(at))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// StripeEventSeen reports whether the webhook event id was handled before.
func (s *Store) StripeEventSeen(id string) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT count(*) FROM stripe_events WHERE id = ?`, id).Scan(&n)
	return n > 0, err
}

// ForgetStripeEvent removes an event id, so Stripe's retry is handled again
// (for an event whose handling failed).
func (s *Store) ForgetStripeEvent(id string) error {
	_, err := s.db.Exec(`DELETE FROM stripe_events WHERE id = ?`, id)
	return err
}

// PaidCheckoutsWithoutOrder are paid checkouts that still need a server
// ordered: no order carries the checkout's session, the team has no live
// order (R8: a team that pays again keeps its server), the checkout is the
// team's newest paid one, and the team's subscription is active (an old
// checkout never orders a server for a team that stopped paying, or after
// the data was deleted). Oldest first.
func (s *Store) PaidCheckoutsWithoutOrder() ([]billingCheckout, error) {
	rows, err := s.db.Query(`SELECT `+checkoutCols+` FROM billing_checkouts c
		WHERE c.state = ? AND c.stripe_session_id IS NOT NULL
		AND NOT EXISTS (SELECT 1 FROM orders o WHERE o.paid_ref = c.stripe_session_id)
		AND NOT EXISTS (SELECT 1 FROM orders o WHERE o.team_id = c.team_id
			AND o.state IN ('creating', 'booting', 'installing', 'ready'))
		AND NOT EXISTS (SELECT 1 FROM billing_checkouts n WHERE n.team_id = c.team_id AND n.state = ?
			AND (n.created_at > c.created_at OR (n.created_at = c.created_at AND n.id > c.id)))
		AND EXISTS (SELECT 1 FROM billing_subscriptions b WHERE b.team_id = c.team_id AND b.status IN ('active', 'trialing'))
		ORDER BY c.created_at, c.id`, checkoutPaid, checkoutPaid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []billingCheckout
	for rows.Next() {
		c, err := scanCheckout(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// --- holds ---

// PutHold holds the team for reason. A hold kept for the same reason keeps
// its first time; a new reason starts at at.
func (s *Store) PutHold(teamID int64, reason string, at time.Time) error {
	_, err := s.db.Exec(`INSERT INTO billing_holds (team_id, reason, held_at) VALUES (?, ?, ?)
		ON CONFLICT(team_id) DO UPDATE SET reason = excluded.reason, held_at = excluded.held_at
		WHERE billing_holds.reason != excluded.reason`, teamID, reason, ts(at))
	return err
}

// Hold is the team's hold reason and since when, or ErrNotFound.
func (s *Store) Hold(teamID int64) (reason string, at time.Time, err error) {
	var held string
	err = s.db.QueryRow(`SELECT reason, held_at FROM billing_holds WHERE team_id = ?`, teamID).Scan(&reason, &held)
	if errors.Is(err, sql.ErrNoRows) {
		return "", time.Time{}, ErrNotFound
	}
	if err != nil {
		return "", time.Time{}, err
	}
	return reason, parseTS(held), nil
}

// DeleteHold ends the team's hold. The held apps stay until each is started.
func (s *Store) DeleteHold(teamID int64) error {
	_, err := s.db.Exec(`DELETE FROM billing_holds WHERE team_id = ?`, teamID)
	return err
}

// NoteHeldApp records that the console stopped app appID on the install row
// for the team's hold. A second note keeps the first.
func (s *Store) NoteHeldApp(teamID int64, installRow, appID string, at time.Time) error {
	_, err := s.db.Exec(`INSERT INTO billing_held_apps (team_id, install_row, app_id, stopped_at) VALUES (?, ?, ?, ?)
		ON CONFLICT(install_row, app_id) DO NOTHING`, teamID, installRow, appID, ts(at))
	return err
}

// HeldApps are the apps the console stopped for the team, by install row and app.
func (s *Store) HeldApps(teamID int64) ([]heldApp, error) {
	rows, err := s.db.Query(`SELECT install_row, app_id FROM billing_held_apps WHERE team_id = ? ORDER BY install_row, app_id`, teamID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []heldApp
	for rows.Next() {
		var h heldApp
		if err := rows.Scan(&h.InstallRow, &h.AppID); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// ForgetHeldApp removes one held app, once it is started again.
func (s *Store) ForgetHeldApp(installRow, appID string) error {
	_, err := s.db.Exec(`DELETE FROM billing_held_apps WHERE install_row = ? AND app_id = ?`, installRow, appID)
	return err
}
