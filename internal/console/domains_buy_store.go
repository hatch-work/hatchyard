package console

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/registrar"
)

// domainOrder is one domain a team is buying or renewing. ID is
// random and is also the Stripe idempotency key. SealedContact is the WHOIS
// contact sealed with sealContact; it is wiped (nil) once the order ends.
// SessionID and PaymentIntentID are "" until Stripe gives them.
type domainOrder struct {
	ID                    string
	TeamID, AccountID     int64
	Kind, Domain          string
	Years                 int
	CostCents, PriceCents int64
	State, StackID, AppID string
	SessionID             string
	PaymentIntentID       string
	LastError             string
	Attempts              int
	RefundAttempts        int
	PaidAt, NextTryAt     *time.Time
	SealedContact         []byte
	CreatedAt, UpdatedAt  time.Time
	// RenewFrom is the expiry date a renewal order was made against (nil
	// for a purchase): the registrar renews only while the domain still
	// expires then, so an order never renews twice.
	RenewFrom *time.Time
	// Customer and PaymentMethod are the Stripe customer and card a
	// renewal charges ("" for a purchase, which pays through Checkout).
	Customer, PaymentMethod string
	// RenewPriceCents is, on a purchase, the yearly renewal price quoted
	// with it (0 when not known); on a renewal, the price quoted when it
	// was made, which is more than PriceCents when the price rose after
	// the team was told it and the difference was absorbed.
	RenewPriceCents int64
}

// boughtDomain is a domain the console registered for a team. StackID is
// the console's install row id and AppID the app the domain points at; both
// are "" when it points at no app. PointedAt is nil while the records and
// the app change are not all done.
type boughtDomain struct {
	Name                                              string
	TeamID                                            int64
	OrderID, StackID, AppID, PointError, MailIdentity string
	// PointedBy is the account that chose its app last; 0 when none has
	// since it was bought (pointedBy).
	PointedBy int64
	PointedAt *time.Time
	ExpiresAt time.Time
	AutoRenew bool
	CreatedAt time.Time
	// RenewFailures counts the failed renewal tries since the last
	// renewal, RenewError is why the last one failed (renewFailPayment,
	// renewFailOurs; "" while none failed), and RenewNextAt is when the
	// next try may start (nil: as soon as one is due).
	RenewFailures int
	RenewError    string
	RenewNextAt   *time.Time
	// RenewCustomer and RenewPaymentMethod are the Stripe customer and
	// card the domain was bought with ("" when not known): its renewals
	// charge them when the team has no plan card or default card.
	RenewCustomer, RenewPaymentMethod string
	// LapsedAt is when the domain was marked expired for good: past its
	// expiry and not renewing (auto-renew off, or past
	// domainRenewAfterExpiry). nil while it is not.
	LapsedAt *time.Time
	// RenewPriceCents is the yearly renewal price as last quoted (0 when
	// not known). RenewDeclines counts declined charges since the last
	// renewal; RenewBlockedCard is the card no longer charged until the
	// team's card changes; RenewHalted stops automatic tries after the
	// registrar refused one, until an admin turns auto-renew on again.
	RenewPriceCents  int64
	RenewDeclines    int
	RenewBlockedCard string
	RenewHalted      bool
	// RenewRefunded is whether tries stopped after a charged renewal was
	// refused and refunded (else nothing was charged).
	RenewRefunded bool
	// RenewNoticedFor is the expiry date of the term whose renewal notice
	// went out, at RenewPriceCents: that term's renewal never charges more.
	RenewNoticedFor *time.Time
}

// Domain order kinds and states, the CHECK values of domain_orders.
const (
	domainKindBuy   = "buy"
	domainKindRenew = "renew"

	domainNoticed        = "noticed"
	domainPendingPayment = "pending_payment"
	domainPaid           = "paid"
	domainRegistering    = "registering"
	domainRegistered     = "registered"
	domainRefunding      = "refunding"
	domainRefunded       = "refunded"
	domainPaymentFailed  = "payment_failed"
	domainExpired        = "expired"
	domainPriceChanged   = "price_changed"
)

// ErrDomainBusy is a domain that is already bought, or has an open order.
var ErrDomainBusy = errors.New("domain already bought or being bought")

const domainOrderCols = `id, team_id, COALESCE(account_id, 0), kind, domain, years, cost_cents, price_cents, state,
	COALESCE(stack_id, ''), COALESCE(app_id, ''), COALESCE(stripe_session_id, ''), COALESCE(payment_intent_id, ''),
	paid_at, attempts, refund_attempts, next_try_at, sealed_contact, COALESCE(last_error, ''), created_at, updated_at,
	renew_from, COALESCE(renew_customer, ''), COALESCE(renew_payment_method, ''), renew_price_cents`

func scanDomainOrder(row interface{ Scan(...any) error }) (domainOrder, error) {
	var o domainOrder
	var paid, next, from sql.NullString
	var created, updated string
	err := row.Scan(&o.ID, &o.TeamID, &o.AccountID, &o.Kind, &o.Domain, &o.Years, &o.CostCents, &o.PriceCents, &o.State,
		&o.StackID, &o.AppID, &o.SessionID, &o.PaymentIntentID,
		&paid, &o.Attempts, &o.RefundAttempts, &next, &o.SealedContact, &o.LastError, &created, &updated,
		&from, &o.Customer, &o.PaymentMethod, &o.RenewPriceCents)
	if errors.Is(err, sql.ErrNoRows) {
		return domainOrder{}, ErrNotFound
	}
	if err != nil {
		return domainOrder{}, err
	}
	o.PaidAt, o.NextTryAt, o.RenewFrom = timeOrNil(paid), timeOrNil(next), timeOrNil(from)
	o.CreatedAt, o.UpdatedAt = parseTS(created), parseTS(updated)
	return o, nil
}

func (s *Store) domainOrders(query string, args ...any) ([]domainOrder, error) {
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domainOrder
	for rows.Next() {
		o, err := scanDomainOrder(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// changed is whether res changed a row.
func changed(res sql.Result, err error) (bool, error) {
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// mustChange is changed, with ErrNotFound when no row changed.
func mustChange(res sql.Result, err error) error {
	ok, err := changed(res, err)
	if err == nil && !ok {
		return ErrNotFound
	}
	return err
}

// CreateDomainOrder records a new order. ErrDomainBusy, and nothing stored,
// when the name has another open order, or (for a buy) is already bought.
func (s *Store) CreateDomainOrder(o domainOrder) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if o.Kind == domainKindBuy {
		var n int
		if err := tx.QueryRow(`SELECT count(*) FROM bought_domains WHERE name = ?`, o.Domain).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return ErrDomainBusy
		}
	}
	var account any
	if o.AccountID != 0 {
		account = o.AccountID
	}
	_, err = tx.Exec(`INSERT INTO domain_orders (id, team_id, account_id, kind, domain, years, cost_cents, price_cents, state,
		stack_id, app_id, stripe_session_id, payment_intent_id, paid_at, attempts, refund_attempts, next_try_at,
		sealed_contact, last_error, created_at, updated_at, renew_from, renew_customer, renew_payment_method, renew_price_cents)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), ?, ?, ?, ?, ?, NULLIF(?, ''), ?, ?,
		?, NULLIF(?, ''), NULLIF(?, ''), ?)`,
		o.ID, o.TeamID, account, o.Kind, o.Domain, o.Years, o.CostCents, o.PriceCents, o.State,
		o.StackID, o.AppID, o.SessionID, o.PaymentIntentID, tsOrNil(o.PaidAt), o.Attempts, o.RefundAttempts, tsOrNil(o.NextTryAt),
		o.SealedContact, o.LastError, ts(o.CreatedAt), ts(o.UpdatedAt), tsOrNil(o.RenewFrom), o.Customer, o.PaymentMethod, o.RenewPriceCents)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint failed: domain_orders.domain") {
			return ErrDomainBusy
		}
		return err
	}
	return tx.Commit()
}

// SetDomainOrderSession records the Checkout Session Stripe made for the
// pending order id. A session is never swapped: ErrNotFound when the order
// is not pending or already has another session.
func (s *Store) SetDomainOrderSession(id, sessionID string, at time.Time) error {
	return mustChange(s.db.Exec(`UPDATE domain_orders SET stripe_session_id = ?, updated_at = ?
		WHERE id = ? AND state = ? AND (stripe_session_id IS NULL OR stripe_session_id = ?)`,
		sessionID, ts(at), id, domainPendingPayment, sessionID))
}

// DomainOrder is the order id, or ErrNotFound.
func (s *Store) DomainOrder(id string) (domainOrder, error) {
	return scanDomainOrder(s.db.QueryRow(`SELECT `+domainOrderCols+` FROM domain_orders WHERE id = ?`, id))
}

// DomainOrderBySession is the order of a Stripe Checkout Session, or ErrNotFound.
func (s *Store) DomainOrderBySession(sessionID string) (domainOrder, error) {
	if sessionID == "" {
		return domainOrder{}, ErrNotFound
	}
	return scanDomainOrder(s.db.QueryRow(`SELECT `+domainOrderCols+` FROM domain_orders WHERE stripe_session_id = ?`, sessionID))
}

// DomainOrderByPaymentIntent is the order a Stripe PaymentIntent paid, or ErrNotFound.
func (s *Store) DomainOrderByPaymentIntent(pi string) (domainOrder, error) {
	if pi == "" {
		return domainOrder{}, ErrNotFound
	}
	return scanDomainOrder(s.db.QueryRow(`SELECT `+domainOrderCols+` FROM domain_orders WHERE payment_intent_id = ?`, pi))
}

// MarkDomainPaid moves a pending order to paid, with its PaymentIntent and
// paid_at. false when the order was not pending.
func (s *Store) MarkDomainPaid(id, paymentIntent string, at time.Time) (bool, error) {
	return changed(s.db.Exec(`UPDATE domain_orders SET state = ?, payment_intent_id = NULLIF(?, ''), paid_at = ?, updated_at = ?
		WHERE id = ? AND state = ?`, domainPaid, paymentIntent, ts(at), ts(at), id, domainPendingPayment))
}

// ExpireDomainOrder moves a pending order to expired and wipes its contact.
// false when the order was not pending.
func (s *Store) ExpireDomainOrder(id string, at time.Time) (bool, error) {
	return changed(s.db.Exec(`UPDATE domain_orders SET state = ?, sealed_contact = NULL, updated_at = ?
		WHERE id = ? AND state = ?`, domainExpired, ts(at), id, domainPendingPayment))
}

// ClaimDomainRegister moves a paid order that has made attempts tries to
// registering, counting this try. Exactly one caller with the same count
// wins; the others get false.
func (s *Store) ClaimDomainRegister(id string, attempts int, at time.Time) (bool, error) {
	return changed(s.db.Exec(`UPDATE domain_orders SET state = ?, attempts = attempts + 1, updated_at = ?
		WHERE id = ? AND state = ? AND attempts = ?`, domainRegistering, ts(at), id, domainPaid, attempts))
}

// RetryDomainLater moves a registering order back to paid, to be tried
// again at next. ErrNotFound when the order was not registering.
func (s *Store) RetryDomainLater(id string, next time.Time, lastErr string, at time.Time) error {
	return mustChange(s.db.Exec(`UPDATE domain_orders SET state = ?, next_try_at = ?, last_error = NULLIF(?, ''), updated_at = ?
		WHERE id = ? AND state = ?`, domainPaid, ts(next), lastErr, ts(at), id, domainRegistering))
}

// StartDomainRefund moves a paid or registering order to refunding, due
// now, with reason as its last error, and wipes its contact. ErrNotFound
// when the order was in neither state.
func (s *Store) StartDomainRefund(id, reason string, at time.Time) error {
	return mustChange(s.db.Exec(`UPDATE domain_orders SET state = ?, sealed_contact = NULL, last_error = NULLIF(?, ''),
		next_try_at = NULL, updated_at = ? WHERE id = ? AND state IN (?, ?)`,
		domainRefunding, reason, ts(at), id, domainPaid, domainRegistering))
}

// RefundPayment moves an order whose payment must not lead to a
// registration to refunding, due now, with the PaymentIntent that paid, its
// paid time and reason as its last error, and wipes its contact. It takes
// an order still waiting for payment (a wrong amount, or domain buying
// off), or one closed before the payment came (expired, or its delayed
// payment failed): a payment is never dropped, and a late one is refunded
// rather than registered, because the name may be someone else's by now.
// In one statement, so no sweep can claim the order for registration in
// between. false when the order was in none of these states.
func (s *Store) RefundPayment(id, paymentIntent, reason string, at time.Time) (bool, error) {
	return changed(s.db.Exec(`UPDATE domain_orders SET state = ?, payment_intent_id = COALESCE(payment_intent_id, NULLIF(?, '')),
		paid_at = COALESCE(paid_at, ?), sealed_contact = NULL, last_error = NULLIF(?, ''), next_try_at = NULL, updated_at = ?
		WHERE id = ? AND state IN (?, ?, ?)`,
		domainRefunding, paymentIntent, ts(at), reason, ts(at), id, domainPendingPayment, domainExpired, domainPaymentFailed))
}

// NoteRefundTry counts a failed refund try of a refunding order, to be
// tried again at next. ErrNotFound when the order is not refunding.
func (s *Store) NoteRefundTry(id string, next time.Time, lastErr string, at time.Time) error {
	return mustChange(s.db.Exec(`UPDATE domain_orders SET refund_attempts = refund_attempts + 1, next_try_at = ?,
		last_error = NULLIF(?, ''), updated_at = ? WHERE id = ? AND state = ?`,
		ts(next), lastErr, ts(at), id, domainRefunding))
}

// FinishDomainRefund moves a refunding order to refunded. ErrNotFound when
// the order was not refunding.
func (s *Store) FinishDomainRefund(id string, at time.Time) error {
	return mustChange(s.db.Exec(`UPDATE domain_orders SET state = ?, next_try_at = NULL, updated_at = ?
		WHERE id = ? AND state = ?`, domainRefunded, ts(at), id, domainRefunding))
}

// RecordBoughtDomain records the registered domain of the registering order
// o in one transaction: the order becomes registered with its contact
// wiped, and bought_domains gets the name for the order's team, pointing at
// the order's app, not yet pointed. ErrDomainBusy, and nothing changes,
// when the name already has a row; ErrNotFound when o is not registering.
func (s *Store) RecordBoughtDomain(o domainOrder, expires time.Time, at time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var n int
	if err := tx.QueryRow(`SELECT count(*) FROM bought_domains WHERE name = ?`, o.Domain).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return ErrDomainBusy
	}
	if err := mustChange(tx.Exec(`UPDATE domain_orders SET state = ?, sealed_contact = NULL, next_try_at = NULL, updated_at = ?
		WHERE id = ? AND state = ?`, domainRegistered, ts(at), o.ID, domainRegistering)); err != nil {
		return err
	}
	// The row's team, name and app come from the stored order, not from o.
	if _, err := tx.Exec(`INSERT INTO bought_domains (name, team_id, order_id, stack_id, app_id, expires_at, created_at,
		renew_customer, renew_payment_method, renew_price_cents)
		SELECT domain, team_id, id, stack_id, app_id, ?, ?, renew_customer, renew_payment_method, renew_price_cents FROM domain_orders WHERE id = ?`,
		ts(expires), ts(at), o.ID); err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint failed: bought_domains.") {
			return ErrDomainBusy
		}
		return err
	}
	return tx.Commit()
}

const boughtCols = `name, team_id, order_id, COALESCE(stack_id, ''), COALESCE(app_id, ''), COALESCE(point_error, ''),
	mail_identity, pointed_at, expires_at, auto_renew, created_at, COALESCE(pointed_by, 0),
	renew_failures, COALESCE(renew_error, ''), renew_next_at,
	COALESCE(renew_customer, ''), COALESCE(renew_payment_method, ''), lapsed_at,
	renew_price_cents, renew_declines, COALESCE(renew_blocked_card, ''), renew_halted != 0, renew_halted = 2, renew_noticed_for`

func scanBought(row interface{ Scan(...any) error }) (boughtDomain, error) {
	var d boughtDomain
	var pointed, next, lapsed, noticed sql.NullString
	var expires, created string
	var renew int
	err := row.Scan(&d.Name, &d.TeamID, &d.OrderID, &d.StackID, &d.AppID, &d.PointError, &d.MailIdentity,
		&pointed, &expires, &renew, &created, &d.PointedBy, &d.RenewFailures, &d.RenewError, &next,
		&d.RenewCustomer, &d.RenewPaymentMethod, &lapsed,
		&d.RenewPriceCents, &d.RenewDeclines, &d.RenewBlockedCard, &d.RenewHalted, &d.RenewRefunded, &noticed)
	if errors.Is(err, sql.ErrNoRows) {
		return boughtDomain{}, ErrNotFound
	}
	if err != nil {
		return boughtDomain{}, err
	}
	d.PointedAt, d.RenewNextAt, d.LapsedAt, d.RenewNoticedFor = timeOrNil(pointed), timeOrNil(next), timeOrNil(lapsed), timeOrNil(noticed)
	d.ExpiresAt, d.CreatedAt = parseTS(expires), parseTS(created)
	d.AutoRenew = renew != 0
	return d, nil
}

func (s *Store) boughtDomains(query string, args ...any) ([]boughtDomain, error) {
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []boughtDomain
	for rows.Next() {
		d, err := scanBought(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// BoughtDomain is the team's bought domain name; another team's is ErrNotFound.
func (s *Store) BoughtDomain(teamID int64, name string) (boughtDomain, error) {
	return scanBought(s.db.QueryRow(`SELECT `+boughtCols+` FROM bought_domains WHERE name = ? AND team_id = ?`, name, teamID))
}

// BoughtDomainExists is whether any team bought name.
func (s *Store) BoughtDomainExists(name string) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT count(*) FROM bought_domains WHERE name = ?`, name).Scan(&n)
	return n > 0, err
}

// TeamBoughtDomains is the team's bought domains, by name.
func (s *Store) TeamBoughtDomains(teamID int64) ([]boughtDomain, error) {
	return s.boughtDomains(`SELECT `+boughtCols+` FROM bought_domains WHERE team_id = ? ORDER BY name`, teamID)
}

// TeamDomainOrders is the team's purchases that took payment and are not
// yet a bought domain (paid, registering, refunding, refunded), changed
// since since, newest first. Renewals are shown on their domain's page.
func (s *Store) TeamDomainOrders(teamID int64, since time.Time) ([]domainOrder, error) {
	return s.domainOrders(`SELECT `+domainOrderCols+` FROM domain_orders
		WHERE team_id = ? AND kind = ? AND updated_at >= ? AND state IN (?, ?, ?, ?) ORDER BY updated_at DESC, id`,
		teamID, domainKindBuy, ts(since), domainPaid, domainRegistering, domainRefunding, domainRefunded)
}

// DomainOrdersIn is up to limit orders in state, oldest change first.
func (s *Store) DomainOrdersIn(state string, limit int) ([]domainOrder, error) {
	return s.domainOrders(`SELECT `+domainOrderCols+` FROM domain_orders WHERE state = ? ORDER BY updated_at, id LIMIT ?`,
		state, limit)
}

// SetBoughtTarget points the team's bought domain at app appID of install
// row stackID ("" and "" is no app) and marks it not pointed. ErrNotFound,
// and nothing changes, for another team's name, for an install that is
// not the team's, or for an install without an app (or an app without an
// install): a domain never points at another team's app.
func (s *Store) SetBoughtTarget(teamID int64, name, stackID, appID string, by int64) error {
	if (stackID == "") != (appID == "") {
		return ErrNotFound
	}
	return mustChange(s.db.Exec(`UPDATE bought_domains SET stack_id = NULLIF(?, ''), app_id = NULLIF(?, ''),
		pointed_at = NULL, point_error = NULL, pointed_by = COALESCE(NULLIF(?, 0), pointed_by) WHERE name = ? AND team_id = ?
		AND (? = '' OR EXISTS (SELECT 1 FROM installs WHERE id = ? AND team_id = ?))`,
		stackID, appID, by, name, teamID, stackID, stackID, teamID))
}

// SetBoughtPointer makes account by the one the bought domain name's app
// deploy goes as, and clears why it was not pointed.
func (s *Store) SetBoughtPointer(teamID int64, name string, by int64) error {
	return mustChange(s.db.Exec(`UPDATE bought_domains SET pointed_by = ?, point_error = NULL WHERE name = ? AND team_id = ?`, by, name, teamID))
}

// ClearBoughtTargets makes the team's bought domains that point at app
// appID of install row stackID (every app of it when appID is "") point at
// no app, because the app or its workspace is gone. It returns their names.
func (s *Store) ClearBoughtTargets(teamID int64, stackID, appID string) ([]string, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	where := `team_id = ? AND stack_id = ? AND (? = '' OR app_id = ?)`
	rows, err := tx.Query(`SELECT name FROM bought_domains WHERE `+where+` ORDER BY name`, teamID, stackID, appID, appID)
	if err != nil {
		return nil, err
	}
	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			rows.Close()
			return nil, err
		}
		names = append(names, n)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`UPDATE bought_domains SET stack_id = NULL, app_id = NULL, pointed_at = NULL, point_error = NULL
		WHERE `+where, teamID, stackID, appID, appID); err != nil {
		return nil, err
	}
	return names, tx.Commit()
}

// BoughtWithGoneInstall is up to limit bought domains that point at an
// install row their team no longer has.
func (s *Store) BoughtWithGoneInstall(limit int) ([]boughtDomain, error) {
	return s.boughtDomains(`SELECT `+boughtCols+` FROM bought_domains b WHERE stack_id IS NOT NULL
		AND NOT EXISTS (SELECT 1 FROM installs i WHERE i.id = b.stack_id AND i.team_id = b.team_id)
		ORDER BY name LIMIT ?`, limit)
}

// PointedBought is up to limit bought domains pointed at an app, by team,
// install row and name.
func (s *Store) PointedBought(limit int) ([]boughtDomain, error) {
	return s.boughtDomains(`SELECT `+boughtCols+` FROM bought_domains WHERE app_id IS NOT NULL AND pointed_at IS NOT NULL
		ORDER BY team_id, stack_id, name LIMIT ?`, limit)
}

// MarkBoughtPointed records that name's records and app change are done
// for app appID of install row stackID. ErrNotFound when the domain points
// elsewhere by now.
func (s *Store) MarkBoughtPointed(name, stackID, appID string, at time.Time) error {
	return mustChange(s.db.Exec(`UPDATE bought_domains SET pointed_at = ?, point_error = NULL
		WHERE name = ? AND stack_id = ? AND app_id = ?`, ts(at), name, stackID, appID))
}

// NoteBoughtPointError records why name could not be pointed yet.
func (s *Store) NoteBoughtPointError(name, msg string) error {
	return mustChange(s.db.Exec(`UPDATE bought_domains SET point_error = NULLIF(?, '') WHERE name = ?`, msg, name))
}

// UnpointedBought is up to limit bought domains with an app that are not
// pointed at it yet, oldest first.
func (s *Store) UnpointedBought(limit int) ([]boughtDomain, error) {
	return s.boughtDomains(`SELECT `+boughtCols+` FROM bought_domains
		WHERE app_id IS NOT NULL AND pointed_at IS NULL ORDER BY created_at, name LIMIT ?`, limit)
}

// BoughtExpiringBetween is up to limit bought domains, not lapsed, that
// expire after from and before to, soonest first.
func (s *Store) BoughtExpiringBetween(from, to time.Time, limit int) ([]boughtDomain, error) {
	return s.boughtDomains(`SELECT `+boughtCols+` FROM bought_domains WHERE expires_at > ? AND expires_at < ?
		AND lapsed_at IS NULL ORDER BY expires_at, name LIMIT ?`, ts(from), ts(to), limit)
}

// domainContactAAD binds a sealed contact to its order, so a contact copied
// onto another order's row does not open.
func domainContactAAD(orderID string) string { return "domain-order:" + orderID }

// sealContact seals the WHOIS contact c for the order orderID.
func (s *Server) sealContact(orderID string, c registrar.Contact) ([]byte, error) {
	b, err := json.Marshal(c)
	if err != nil {
		return nil, err
	}
	return s.sealer.Seal(domainContactAAD(orderID), b)
}

// openContact opens a contact sealContact sealed for the order orderID.
func (s *Server) openContact(orderID string, sealed []byte) (registrar.Contact, error) {
	b, err := s.sealer.Open(domainContactAAD(orderID), sealed)
	if err != nil {
		return registrar.Contact{}, err
	}
	var c registrar.Contact
	if err := json.Unmarshal(b, &c); err != nil {
		return registrar.Contact{}, err
	}
	return c, nil
}

// TakenDomains is which of names are already bought, or have an open order
// (one still waiting for payment or being registered), so search never
// offers them.
func (s *Store) TakenDomains(names []string) (map[string]bool, error) {
	taken := map[string]bool{}
	if len(names) == 0 {
		return taken, nil
	}
	marks := strings.TrimSuffix(strings.Repeat("?, ", len(names)), ", ")
	args := make([]any, 0, 2*len(names)+4)
	for _, n := range names {
		args = append(args, n)
	}
	args = append(args, domainPendingPayment, domainPaid, domainRegistering, domainNoticed)
	for _, n := range names {
		args = append(args, n)
	}
	rows, err := s.db.Query(`SELECT domain FROM domain_orders WHERE domain IN (`+marks+`) AND state IN (?, ?, ?, ?)
		UNION SELECT name FROM bought_domains WHERE name IN (`+marks+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		taken[n] = true
	}
	return taken, rows.Err()
}
