package console

import (
	"time"
)

// domainRenewMigration adds what renewals need (domains_renew.go). A
// renewal is a domain_orders row of kind renew: renew_from is the expiry
// date it was made against, and renew_customer and renew_payment_method
// the Stripe customer and card it charges, kept so a retried charge sends
// the same request under the same idempotency key. On bought_domains,
// renew_failures counts failed renewal tries since the last renewal,
// renew_error is why the last one failed, and renew_next_at is when the
// next try may start.
const domainRenewMigration = `
ALTER TABLE domain_orders ADD COLUMN renew_from TEXT;
ALTER TABLE domain_orders ADD COLUMN renew_customer TEXT;
ALTER TABLE domain_orders ADD COLUMN renew_payment_method TEXT;
ALTER TABLE bought_domains ADD COLUMN renew_failures INTEGER NOT NULL DEFAULT 0;
ALTER TABLE bought_domains ADD COLUMN renew_error TEXT;
ALTER TABLE bought_domains ADD COLUMN renew_next_at TEXT;
`

// OpenRenewal is the renewal order of name still under way (waiting for
// its charge, paid or renewing), or ErrNotFound. There is at most one:
// domain_orders_open allows one open order per name.
func (s *Store) OpenRenewal(name string) (domainOrder, error) {
	return scanDomainOrder(s.db.QueryRow(`SELECT `+domainOrderCols+` FROM domain_orders
		WHERE domain = ? AND kind = ? AND state IN (?, ?, ?)`,
		name, domainKindRenew, domainPendingPayment, domainPaid, domainRegistering))
}

// ClaimRenewalCharge claims the charge of the renewal order id, waiting
// for payment, that has made attempts tries, counting this one: the
// claim holds until lease, so another console (or a later sweep) charges
// it only after that. Exactly one caller with the same count wins; the
// others, and any caller while an earlier claim holds, get false.
func (s *Store) ClaimRenewalCharge(id string, attempts int, lease, at time.Time) (bool, error) {
	return changed(s.db.Exec(`UPDATE domain_orders SET attempts = attempts + 1, next_try_at = ?, updated_at = ?
		WHERE id = ? AND kind = ? AND state = ? AND attempts = ? AND (next_try_at IS NULL OR next_try_at <= ?)`,
		ts(lease), ts(at), id, domainKindRenew, domainPendingPayment, attempts, ts(at)))
}

// MarkRenewalPaid moves the renewal order id from waiting for payment to
// paid, with the PaymentIntent that paid. Its tries start again at zero,
// for the registrar. false when it was not waiting for payment.
func (s *Store) MarkRenewalPaid(id, paymentIntent string, at time.Time) (bool, error) {
	return changed(s.db.Exec(`UPDATE domain_orders SET state = ?, payment_intent_id = NULLIF(?, ''), paid_at = ?,
		attempts = 0, next_try_at = NULL, last_error = NULL, updated_at = ?
		WHERE id = ? AND kind = ? AND state = ?`, domainPaid, paymentIntent, ts(at), ts(at), id, domainKindRenew, domainPendingPayment))
}

// FailRenewalCharge closes the renewal order id, waiting for payment,
// whose charge was declined. false when it was not waiting for payment.
func (s *Store) FailRenewalCharge(id, lastErr string, at time.Time) (bool, error) {
	return changed(s.db.Exec(`UPDATE domain_orders SET state = ?, next_try_at = NULL, last_error = NULLIF(?, ''), updated_at = ?
		WHERE id = ? AND kind = ? AND state = ?`, domainPaymentFailed, lastErr, ts(at), id, domainKindRenew, domainPendingPayment))
}

// RecordRenewal records the renewal of the renewing order o in one
// transaction: the order becomes registered, and its domain expires at
// expires with no failed tries. ErrNotFound, and nothing changes, when o
// is not renewing or its domain is no longer its team's.
func (s *Store) RecordRenewal(o domainOrder, expires, at time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := mustChange(tx.Exec(`UPDATE domain_orders SET state = ?, next_try_at = NULL, last_error = NULL, updated_at = ?
		WHERE id = ? AND kind = ? AND state = ?`, domainRegistered, ts(at), o.ID, domainKindRenew, domainRegistering)); err != nil {
		return err
	}
	if err := mustChange(tx.Exec(`UPDATE bought_domains SET expires_at = ?, renew_failures = 0, renew_error = NULL, renew_next_at = NULL
		WHERE name = (SELECT domain FROM domain_orders WHERE id = ?) AND team_id = (SELECT team_id FROM domain_orders WHERE id = ?)`,
		ts(expires), o.ID, o.ID)); err != nil {
		return err
	}
	return tx.Commit()
}

// NoteRenewFailure counts a failed renewal try of the bought domain
// name, with why (renewFailPayment, renewFailOurs), and holds the next try
// until next. It returns the failures counted so far.
func (s *Store) NoteRenewFailure(name, why string, next, at time.Time) (int, error) {
	var n int
	err := s.db.QueryRow(`UPDATE bought_domains SET renew_failures = renew_failures + 1, renew_error = ?, renew_next_at = ?
		WHERE name = ? RETURNING renew_failures`, why, ts(next), name).Scan(&n)
	return n, err
}

// SyncBoughtExpiry records that name expires at expires, as the registrar
// says (renewed by hand, say), and clears its failed renewal tries.
func (s *Store) SyncBoughtExpiry(name string, expires time.Time) error {
	return mustChange(s.db.Exec(`UPDATE bought_domains SET expires_at = ?, renew_failures = 0, renew_error = NULL, renew_next_at = NULL
		WHERE name = ?`, ts(expires), name))
}

// SetBoughtAutoRenew turns auto-renew of the team's bought domain name on
// or off. Turning it on lets the next try start at once. ErrNotFound for
// another team's name.
func (s *Store) SetBoughtAutoRenew(teamID int64, name string, on bool) error {
	return mustChange(s.db.Exec(`UPDATE bought_domains SET auto_renew = ?,
		renew_next_at = CASE WHEN ? THEN NULL ELSE renew_next_at END WHERE name = ? AND team_id = ?`,
		on, on, name, teamID))
}
