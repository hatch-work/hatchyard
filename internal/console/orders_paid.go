package console

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Paid orders (billing spec §5.5): one server per payment, retried until it
// is made, and never silent. A paid order carries its Checkout session in
// PaidRef, which is unique, so a payment orders one server however often it
// is placed. It skips the per-hour caps and keeps the live caps, which are
// checked before each try at creating its droplet: a full cap is a failed
// try, never a refusal. Each try is claimed first (NoteCreateAttempt), so
// only one caller creates at a time, and before any retry SweepBilling looks
// for a droplet that already carries the order's tag and takes it instead
// of making a second one. Once DigitalOcean has created the droplet, nothing
// here returns an error: a droplet that could not be recorded is found by
// its tag on the next sweep.

const (
	// paidTokenTTL is how long a paid order's registration token lives
	// (R9): a retry runs from the sweep, long after the payment.
	paidTokenTTL = 24 * time.Hour
	// paidAlertAttempts is the failed try after which the owner is told
	// (spec §5.5.4: retries after 5, 15 and 45 minutes, then a problem).
	paidAlertAttempts = 4
	// paidSlowAfter is how long a paid order may wait for its server before
	// it is reported as slow. It is never failed.
	paidSlowAfter = 2 * time.Hour
	// paidUnplacedAfter is how long a paid checkout may be without an order
	// before it is reported.
	paidUnplacedAfter = 15 * time.Minute
	// paidUnknownWait is the least time after a try whose outcome is unknown
	// (a lost answer may still have made a droplet) before the next, and
	// paidAbsentChecks how many sweeps in that time must find no droplet
	// with the order's tag.
	paidUnknownWait  = 30 * time.Minute
	paidAbsentChecks = 2
)

// paidRetryAfter is how long after its last try a paid order that failed
// attempts tries waits before the next: 5, 15 and 45 minutes, then every
// hour.
func paidRetryAfter(attempts int) time.Duration {
	switch {
	case attempts <= 0:
		return 0
	case attempts == 1:
		return 5 * time.Minute
	case attempts == 2:
		return 15 * time.Minute
	case attempts == 3:
		return 45 * time.Minute
	}
	return time.Hour
}

// The console problem keys of paid orders.
func paidOrderKey(orderID string) string        { return "paid-order:" + orderID }
func paidSlowKey(orderID string) string         { return "paid-order-slow:" + orderID }
func paidUnplacedKey(checkoutID string) string  { return "paid-checkout:" + checkoutID }
func paidRetryingMailKey(orderID string) string { return "paid-order-retrying:" + orderID }

// extraServerKey is the console problem key of a second droplet that
// carries the order's tag (SweepOrders).
func extraServerKey(orderID string) string { return "extra-server:" + orderID }

// paidRetryingSubject is the admin email's subject when a paid order's
// server could not be created after paidAlertAttempts tries.
const paidRetryingSubject = "A paid workspace could not be set up yet"

// placePaidOrder is placeOrder for a paid order. The order for req.PaidRef
// comes back if it is stored already. Otherwise it is stored, and its first
// try at creating the droplet runs. It returns an error only when no order
// was stored: orderingReady's errors, errNoFreeAddress or a store error. The
// sweep places the payment again.
func (s *Server) placePaidOrder(ctx context.Context, req orderRequest) (Order, error) {
	if o, err := s.store.OrderByPaidRef(req.PaidRef); err == nil {
		return o, nil
	} else if !errors.Is(err, ErrNotFound) {
		return Order{}, err
	}
	if _, err := s.orderingReady(); err != nil {
		return Order{}, err
	}
	id, err := newRowID()
	if err != nil {
		return Order{}, err
	}
	var o Order
	for try := 0; ; try++ {
		if try == slugTries {
			s.log.ErrorContext(ctx, "paid order: no free workspace address was found", "tries", slugTries)
			return Order{}, errNoFreeAddress
		}
		slug, err := s.newSlug()
		if err != nil {
			return Order{}, err
		}
		if slug, err = checkSlug(slug); err != nil {
			continue
		}
		now := s.now()
		stored, err := s.store.CreatePaidOrder(Order{ID: id, TeamID: req.TeamID, AccountID: req.AccountID, Name: req.Name,
			TokenExpiresAt: now.Add(paidTokenTTL), Region: s.provision.Region, Size: s.provision.Size, Image: s.provision.Image,
			CreatedAt: now, Slug: slug, PaidRef: req.PaidRef})
		if errors.Is(err, errSlugTaken) || errors.Is(err, errSlugHeld) {
			continue
		}
		if err != nil {
			return Order{}, err
		}
		if stored.ID != id {
			return stored, nil // another call stored this payment's order first
		}
		o = stored
		break
	}
	s.audit(req.AccountID, "order_created", "order "+id)
	s.tryCreatePaid(ctx, &o, req.Email)
	return s.orderNow(o), nil
}

// tryCreatePaid makes one try at creating the paid order o's droplet, for
// the account email. It claims the try first; when another caller has it,
// nothing is done. A try that creates nothing is logged, and from the
// paidAlertAttempts-th the owner is told on Health and by email.
func (s *Server) tryCreatePaid(ctx context.Context, o *Order, email string) {
	tok, err := randomToken()
	if err != nil {
		s.log.ErrorContext(ctx, "paid order: no registration token could be made", "order_id", o.ID, "err", err)
		return
	}
	now := s.now()
	n, err := s.store.NoteCreateAttempt(o.ID, o.CreateAttempts, hashToken(tok), now.Add(paidTokenTTL), now)
	if errors.Is(err, ErrNotFound) {
		return // another caller has this try, or the order moved on
	}
	if err != nil {
		s.log.ErrorContext(ctx, "paid order: the try could not be recorded, so nothing was created", "order_id", o.ID, "err", err)
		return
	}
	o.CreateAttempts = n
	o.LastCreateOutcome = outcomeUnknown
	dropletID, why, refused := s.createPaid(ctx, o, email, tok)
	if why != "" {
		if refused {
			if ok, err := s.store.NoteCreateRefused(o.ID); err != nil {
				s.log.ErrorContext(ctx, "paid order: a refused try could not be recorded; it is waited on as unknown", "order_id", o.ID, "err", err)
			} else if ok {
				o.LastCreateOutcome = outcomeRefused
			}
		}
		s.paidTryFailed(ctx, o, why)
		return
	}
	s.adoptDroplet(ctx, o, dropletID)
}

// createPaid asks DigitalOcean for the paid order o's droplet, with the
// registration token tok. It returns the droplet id, or why none was
// returned; refused is true when certainly nothing was made (nothing was
// sent, or DigitalOcean refused it).
func (s *Server) createPaid(ctx context.Context, o *Order, email, tok string) (id int64, why string, refused bool) {
	domain, err := s.orderingReady()
	if err != nil {
		return 0, err.Error(), true
	}
	which, err := s.store.LiveOrderRoom(o.AccountID, s.orderLimits(), o.ID)
	if err != nil {
		s.log.ErrorContext(ctx, "paid order: the live servers could not be counted", "order_id", o.ID, "err", err)
		return 0, "the live servers could not be counted", true
	}
	if which != "" {
		return 0, "the limit on " + which + " is reached", true
	}
	// The team's plan was set before the order was placed, so the server
	// keeps the paid plan's days and size from its first boot.
	plan, err := s.store.TeamPlan(o.TeamID)
	if err != nil {
		s.log.ErrorContext(ctx, "paid order: the team's plan could not be read", "order_id", o.ID, "err", err)
		return 0, "the team's plan could not be read", true
	}
	version := pinnedVersion(s.provision.Version)
	// Whether this try's server gets a data disk is decided once: the same
	// answer gives the volume and the --data-disk flag. The payment is
	// made, so a caller that goes away does not cut it short.
	disk, err := s.orderDataDisk(context.WithoutCancel(ctx), version)
	if err != nil {
		s.log.ErrorContext(ctx, "paid order: it is not known whether the server can have a data disk", "order_id", o.ID, "attempts", o.CreateAttempts, "err", err)
		return 0, "DigitalOcean did not answer whether the console's token may use block storage", true
	}
	// A server with a data disk gets its recovery key, made once for the
	// order and the same on every try, before anything is made.
	if recoveryKeyOn(disk, version) {
		if err := s.keepRecoveryKey(o.ID); err != nil {
			s.log.ErrorContext(ctx, "paid order: the server's recovery key could not be stored", "order_id", o.ID, "attempts", o.CreateAttempts, "err", err)
			return 0, "the server's recovery key could not be stored", true
		}
	}
	retain, visible := callDaysFor(plan, version)
	userData, err := renderUserData(userDataInput{OrderID: o.ID, ConsoleURL: s.publicURL, Token: tok, Email: email, Version: version,
		Domain: o.Slug + "." + domain, RetainDays: retain, VisibleDays: visible, MaxSize: maxSizeFor(plan), DataDisk: disk})
	if err != nil {
		return 0, "the server's setup could not be written: " + err.Error(), true
	}
	// The payment is made: a caller that goes away does not cut the call
	// short. The data disk comes first; one an earlier try made is reused,
	// and none is ever deleted here. Without it no droplet is created, so
	// the try is refused and retried like any other.
	volumes, err := s.orderVolumes(context.WithoutCancel(ctx), o, plan, disk)
	if err != nil {
		s.log.ErrorContext(ctx, "paid order: DigitalOcean did not create the server's data disk", "order_id", o.ID, "attempts", o.CreateAttempts, "err", err)
		return 0, "DigitalOcean did not create the server's data disk", true
	}
	doCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), doTimeout)
	defer cancel()
	id, err = s.provision.DO.CreateDroplet(doCtx, DropletRequest{
		Name: "hatchyard-" + o.ID[:12], Region: o.Region, Size: o.Size, Image: o.Image, UserData: userData, Tags: []string{orderTag(o.ID)},
		Volumes: volumes,
	})
	if err != nil {
		s.noteCreateDiskErr(ctx, err, volumes)
		refused = createRefused(err)
		s.log.ErrorContext(ctx, "paid order: DigitalOcean did not create the server", "order_id", o.ID, "attempts", o.CreateAttempts,
			"refused", refused, "err", err)
		if refused {
			return 0, "DigitalOcean refused to create the server", true
		}
		return 0, "DigitalOcean did not answer whether it created the server", false
	}
	return id, "", false
}

// adoptDroplet records the droplet dropletID, made for the paid order o, and
// moves o to booting. When the droplet cannot be recorded, the order stays
// creating with a problem open, and the next sweep finds the droplet by its
// tag: it never creates a second one.
func (s *Server) adoptDroplet(ctx context.Context, o *Order, dropletID int64) {
	if err := s.store.RecordDroplet(o.AccountID, o.ID, dropletID, s.now()); err != nil {
		s.log.ErrorContext(ctx, "paid order: the server was created but could not be recorded; the next sweep finds it by its tag",
			"order_id", o.ID, "droplet", dropletID, "err", err)
		s.raiseProblem(ctx, paidOrderKey(o.ID), problemPaidOrderRetrying, o.TeamID,
			fmt.Sprintf("A paid server was created, but the console could not record it (order %s). The next sweep picks it up.", o.ID))
		return
	}
	o.DropletID = dropletID
	switch err := s.store.StartBooting(o.AccountID, o.ID, s.now()); {
	case errors.Is(err, ErrNotFound):
		// Deleted while DigitalOcean was creating it: delete it now. If this
		// fails, the sweeper does it.
		if cur, err := s.store.Order(o.AccountID, o.ID); err == nil && cur.State == orderDeleting {
			s.finishDeleting(context.WithoutCancel(ctx), &cur)
		}
	case err != nil:
		s.log.ErrorContext(ctx, "paid order: the server was recorded but the order could not move on", "order_id", o.ID, "err", err)
	}
	s.clearProblem(ctx, paidOrderKey(o.ID))
}

// paidTryFailed logs a try at creating the paid order o's droplet that
// created nothing, for why. From the paidAlertAttempts-th failed try a
// problem is open on Health (the health sweep alerts it), and the console's
// admin gets one email for the order.
func (s *Server) paidTryFailed(ctx context.Context, o *Order, why string) {
	s.log.ErrorContext(ctx, "paid order: the server was not created; the console tries again", "order_id", o.ID,
		"attempts", o.CreateAttempts, "retry_in", paidRetryAfter(o.CreateAttempts).String(), "why", why)
	s.audit(o.AccountID, "paid_order_create_failed", "order "+o.ID)
	if o.CreateAttempts < paidAlertAttempts {
		return
	}
	s.raiseProblem(ctx, paidOrderKey(o.ID), problemPaidOrderRetrying, o.TeamID,
		fmt.Sprintf("A team paid, but its server was not created after %s (order %s): %s. The console tries again every hour.",
			plural(o.CreateAttempts, "try", "tries"), o.ID, why))
	if s.adminEmail == "" {
		s.log.WarnContext(ctx, "paid order: no admin email is set, so only Health shows that its server was not created", "order_id", o.ID)
		return
	}
	body := fmt.Sprintf("A team paid for a workspace, but the console could not create its server after %s. It keeps trying every hour.\n\n"+
		"Order: %s\nTeam: %d\n\nSee why on the Health page: %s/admin/health\n",
		plural(o.CreateAttempts, "try", "tries"), o.ID, o.TeamID, s.publicURL)
	if err := s.enqueueMail(paidRetryingMailKey(o.ID), s.adminEmail, paidRetryingSubject, body); err != nil {
		s.log.ErrorContext(ctx, "paid order: the email to the admin could not be queued", "order_id", o.ID, "err", err)
	}
}

// paidOrderSlow reports whether o is a paid order still waiting for its
// server paidSlowAfter after it was ordered.
func (s *Server) paidOrderSlow(o Order) bool {
	return o.PaidRef != "" && !o.Restarting && o.waiting() && s.now().Sub(o.CreatedAt) >= paidSlowAfter
}

// teamNeedsServer reports whether a payment of teamID should order a server
// (R8): the team has no order creating, booting, installing or ready, and
// none stopping, stopped or starting again (holdsServer). A team that pays
// again keeps the server it has; a stopped one stays on its plan and is
// started again, never ordered anew.
func (s *Server) teamNeedsServer(teamID int64) (bool, error) {
	orders, err := s.store.TeamOrders(teamID)
	if err != nil {
		return false, err
	}
	for _, o := range orders {
		if o.holdsServer() {
			return false, nil
		}
	}
	return true, nil
}

// paidOrderRequest is the order a paid checkout places: a server for the
// checkout's team, ordered by the admin who paid, named after the team.
func (s *Server) paidOrderRequest(c billingCheckout) (orderRequest, error) {
	acct, err := s.store.AccountByID(c.AccountID)
	if err != nil {
		return orderRequest{}, err
	}
	t, err := s.store.Team(c.TeamID)
	if err != nil {
		return orderRequest{}, err
	}
	name, ok := cleanName(t.Name)
	if !ok {
		name = "Workspace"
	}
	return orderRequest{TeamID: c.TeamID, AccountID: c.AccountID, Email: acct.Email, Name: name, PaidRef: c.SessionID}, nil
}

// raiseProblem opens the console problem key about teamID (0 for none), or
// brings an open one's detail up to date.
func (s *Server) raiseProblem(ctx context.Context, key, kind string, teamID int64, detail string) {
	err := s.store.OpenProblem(key, kind, teamID, detail, s.now())
	if err == nil {
		err = s.store.SetProblemDetail(key, detail)
	}
	if err != nil {
		s.log.ErrorContext(ctx, "a console problem could not be recorded", "problem_key", key, "err", err)
	}
}

// clearProblem clears the console problem key, if it is open.
func (s *Server) clearProblem(ctx context.Context, key string) {
	if err := s.store.ClearProblem(key, s.now()); err != nil {
		s.log.ErrorContext(ctx, "a console problem could not be cleared", "problem_key", key, "err", err)
	}
}
