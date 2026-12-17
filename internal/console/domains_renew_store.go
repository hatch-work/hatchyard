package console

import (
	"time"
)

// domainRenewMigration adds what renewals need (domains_renew.go). A
// renewal is a domain_orders row of kind renew: renew_from is the expiry
// date it was made against, and renew_customer and renew_payment_method
// the Stripe customer and card it charges, kept so a retried charge sends
// the same request under the same idempotency key; renew_price_cents is,
// on a purchase, the yearly renewal price quoted with it. On
// bought_domains, renew_failures counts failed renewal tries since the
// last renewal, renew_error is why the last one failed, and renew_next_at
// is when the next try may start; renew_customer and renew_payment_method
// are the customer and card the domain was bought with (saved for later
// use at checkout); lapsed_at is when it was marked expired for good;
// renew_price_cents is its yearly renewal price as last quoted (0 when not
// known); renew_declines counts declined charges since the last renewal,
// renew_blocked_card is the card no longer charged (a hard decline, or too
// many), and renew_halted stops automatic tries after the registrar
// refused one (1 when nothing was charged, 2 when the charge was
// refunded); renew_noticed_for is the expiry date of the term whose
// renewal notice went out at renew_price_cents. On a renewal order,
// renew_price_cents is the price quoted when it was made (more than
// price_cents when a rise after the notice was absorbed).
const domainRenewMigration = `
ALTER TABLE domain_orders ADD COLUMN renew_from TEXT;
ALTER TABLE domain_orders ADD COLUMN renew_customer TEXT;
ALTER TABLE domain_orders ADD COLUMN renew_payment_method TEXT;
ALTER TABLE domain_orders ADD COLUMN renew_price_cents INTEGER NOT NULL DEFAULT 0;
ALTER TABLE bought_domains ADD COLUMN renew_failures INTEGER NOT NULL DEFAULT 0;
ALTER TABLE bought_domains ADD COLUMN renew_error TEXT;
ALTER TABLE bought_domains ADD COLUMN renew_next_at TEXT;
ALTER TABLE bought_domains ADD COLUMN renew_customer TEXT;
ALTER TABLE bought_domains ADD COLUMN renew_payment_method TEXT;
ALTER TABLE bought_domains ADD COLUMN lapsed_at TEXT;
ALTER TABLE bought_domains ADD COLUMN renew_price_cents INTEGER NOT NULL DEFAULT 0;
ALTER TABLE bought_domains ADD COLUMN renew_declines INTEGER NOT NULL DEFAULT 0;
ALTER TABLE bought_domains ADD COLUMN renew_blocked_card TEXT;
ALTER TABLE bought_domains ADD COLUMN renew_halted INTEGER NOT NULL DEFAULT 0;
ALTER TABLE bought_domains ADD COLUMN renew_noticed_for TEXT;
`

// renewedCols is what a renewal (or a renewal found at the registrar)
// resets on bought_domains.
const renewedCols = `renew_failures = 0, renew_error = NULL, renew_next_at = NULL, lapsed_at = NULL,
	renew_declines = 0, renew_blocked_card = NULL, renew_halted = 0`

// openOrderStates are the states of an order still under way.
const openOrderStates = "('" + domainPendingPayment + "', '" + domainPaid + "', '" + domainRegistering + "')"

// OpenRenewal is the renewal order of name still under way (waiting for
// its charge, paid or renewing), or ErrNotFound. There is at most one:
// domain_orders_open allows one open order per name.
func (s *Store) OpenRenewal(name string) (domainOrder, error) {
	return scanDomainOrder(s.db.QueryRow(`SELECT `+domainOrderCols+` FROM domain_orders
		WHERE domain = ? AND kind = ? AND state IN `+openOrderStates, name, domainKindRenew))
}

// PendingRenewals is up to limit renewal orders waiting for their charge,
// oldest change first.
func (s *Store) PendingRenewals(limit int) ([]domainOrder, error) {
	return s.domainOrders(`SELECT `+domainOrderCols+` FROM domain_orders WHERE kind = ? AND state = ?
		ORDER BY updated_at, id LIMIT ?`, domainKindRenew, domainPendingPayment, limit)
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

// HoldRenewal holds the renewal order id, waiting for payment, until
// until: its charge is looked up again then.
func (s *Store) HoldRenewal(id string, until time.Time) error {
	_, err := s.db.Exec(`UPDATE domain_orders SET next_try_at = ? WHERE id = ? AND kind = ? AND state = ?`,
		ts(until), id, domainKindRenew, domainPendingPayment)
	return err
}

// HoldBoughtRenew holds the next renewal try of name until next.
func (s *Store) HoldBoughtRenew(name string, next time.Time) error {
	return mustChange(s.db.Exec(`UPDATE bought_domains SET renew_next_at = ? WHERE name = ?`, ts(next), name))
}

// SetRenewalIntent records the PaymentIntent Stripe made for the renewal
// order id, waiting for payment. One is never swapped for another.
func (s *Store) SetRenewalIntent(id, paymentIntent string) error {
	_, err := s.db.Exec(`UPDATE domain_orders SET payment_intent_id = ?
		WHERE id = ? AND kind = ? AND state = ? AND payment_intent_id IS NULL`, paymentIntent, id, domainKindRenew, domainPendingPayment)
	return err
}

// ReplaceRenewalIntent records paymentIntent, found by the order's id, on
// the renewal order id, waiting for payment, in place of an id Stripe did
// not know.
func (s *Store) ReplaceRenewalIntent(id, paymentIntent string) error {
	_, err := s.db.Exec(`UPDATE domain_orders SET payment_intent_id = ? WHERE id = ? AND kind = ? AND state = ?`,
		paymentIntent, id, domainKindRenew, domainPendingPayment)
	return err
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
// that was not charged (declined, or refused). false when it was not
// waiting for payment.
func (s *Store) FailRenewalCharge(id, lastErr string, at time.Time) (bool, error) {
	return changed(s.db.Exec(`UPDATE domain_orders SET state = ?, next_try_at = NULL, last_error = NULLIF(?, ''), updated_at = ?
		WHERE id = ? AND kind = ? AND state = ?`, domainPaymentFailed, lastErr, ts(at), id, domainKindRenew, domainPendingPayment))
}

// RecordRenewal records the renewal of the renewing order o in one
// transaction: the order becomes registered, and its domain expires at
// expires, renews at the order's yearly price, and has no failed tries
// and no lapse. ErrNotFound, and nothing changes, when o is not renewing
// or its domain is no longer its team's.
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
	if err := mustChange(tx.Exec(`UPDATE bought_domains SET expires_at = ?, `+renewedCols+`,
		renew_price_cents = (SELECT price_cents / MAX(years, 1) FROM domain_orders WHERE id = ?)
		WHERE name = (SELECT domain FROM domain_orders WHERE id = ?) AND team_id = (SELECT team_id FROM domain_orders WHERE id = ?)`,
		ts(expires), o.ID, o.ID, o.ID)); err != nil {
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

// NoteRenewDecline counts a declined renewal charge of name on card: a
// failed try for a payment reason, held until next. With block, card is
// not charged again until the team's card changes.
func (s *Store) NoteRenewDecline(name, card string, block bool, next time.Time) error {
	return mustChange(s.db.Exec(`UPDATE bought_domains SET renew_failures = renew_failures + 1, renew_error = ?,
		renew_declines = renew_declines + 1, renew_next_at = ?,
		renew_blocked_card = CASE WHEN ? THEN ? ELSE renew_blocked_card END WHERE name = ?`,
		renewFailPayment, ts(next), block, card, name))
}

// ClearRenewBlock lets name's renewals charge again from scratch: the
// team's card changed from the one blocked.
func (s *Store) ClearRenewBlock(name string) error {
	return mustChange(s.db.Exec(`UPDATE bought_domains SET renew_blocked_card = NULL, renew_declines = 0 WHERE name = ?`, name))
}

// HaltRenewals stops automatic renewal tries of name (the registrar
// refused one), refunded saying the charge was refunded. false when they
// were stopped already.
func (s *Store) HaltRenewals(name string, refunded bool) (bool, error) {
	return changed(s.db.Exec(`UPDATE bought_domains SET renew_halted = CASE WHEN ? THEN 2 ELSE 1 END WHERE name = ? AND renew_halted = 0`, refunded, name))
}

// NoteRenewNotice records that name's renewal notice for the term ending
// expires went out at cents a year.
func (s *Store) NoteRenewNotice(name string, cents int64, expires time.Time) error {
	return mustChange(s.db.Exec(`UPDATE bought_domains SET renew_price_cents = ?, renew_noticed_for = ? WHERE name = ?`, cents, ts(expires), name))
}

// SyncBoughtExpiry records that name expires at expires, as the registrar
// says (renewed by hand, say), and clears its failed renewal tries and its
// lapse.
func (s *Store) SyncBoughtExpiry(name string, expires time.Time) error {
	return mustChange(s.db.Exec(`UPDATE bought_domains SET expires_at = ?, `+renewedCols+` WHERE name = ?`, ts(expires), name))
}

// SetBoughtAutoRenew turns auto-renew of the team's bought domain name on
// or off. Turning it on lets the next try start at once (unless the last
// failure was a declined card, whose wait stands), starts automatic tries
// again after a halt, and takes back a lapse while the domain expired
// after renewableSince (it can still be renewed). ErrNotFound for another
// team's name.
func (s *Store) SetBoughtAutoRenew(teamID int64, name string, on bool, renewableSince time.Time) error {
	return mustChange(s.db.Exec(`UPDATE bought_domains SET auto_renew = ?,
		renew_next_at = CASE WHEN ? AND COALESCE(renew_error, '') != ? THEN NULL ELSE renew_next_at END,
		renew_halted = CASE WHEN ? THEN 0 ELSE renew_halted END,
		lapsed_at = CASE WHEN ? AND expires_at > ? THEN NULL ELSE lapsed_at END
		WHERE name = ? AND team_id = ?`,
		on, on, renewFailPayment, on, on, ts(renewableSince), name, teamID))
}

// SetOrderCard records the Stripe customer and card that paid the
// purchase order id, on it and on its bought domain if that is recorded
// already, for the domain's renewals.
func (s *Store) SetOrderCard(id, customer, card string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := mustChange(tx.Exec(`UPDATE domain_orders SET renew_customer = ?, renew_payment_method = ? WHERE id = ?`,
		customer, card, id)); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE bought_domains SET renew_customer = ?, renew_payment_method = ? WHERE order_id = ?`,
		customer, card, id); err != nil {
		return err
	}
	return tx.Commit()
}

// LapseBought marks expired for good, in one statement, each bought domain
// not marked yet that expired by now and will not be renewed: auto-renew
// is off, or it expired before renewableSince. A name with an order still
// under way is left until it ends. It returns those marked.
func (s *Store) LapseBought(now, renewableSince time.Time) ([]boughtDomain, error) {
	rows, err := s.db.Query(`UPDATE bought_domains SET lapsed_at = ?
		WHERE lapsed_at IS NULL AND expires_at <= ? AND (auto_renew = 0 OR expires_at <= ?)
		AND NOT EXISTS (SELECT 1 FROM domain_orders o WHERE o.domain = bought_domains.name AND o.state IN `+openOrderStates+`)
		RETURNING name, team_id`,
		ts(now), ts(now), ts(renewableSince))
	if err != nil {
		return nil, err
	}
	var marked []boughtDomain
	for rows.Next() {
		var d boughtDomain
		if err := rows.Scan(&d.Name, &d.TeamID); err != nil {
			rows.Close()
			return nil, err
		}
		marked = append(marked, d)
	}
	rows.Close()
	return marked, rows.Err()
}

// BoughtExpiredBetween is up to limit bought domains that expired after
// from and by to, soonest first.
func (s *Store) BoughtExpiredBetween(from, to time.Time, limit int) ([]boughtDomain, error) {
	return s.boughtDomains(`SELECT `+boughtCols+` FROM bought_domains WHERE expires_at > ? AND expires_at <= ?
		ORDER BY expires_at, name LIMIT ?`, ts(from), ts(to), limit)
}
