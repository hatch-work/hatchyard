package console

import (
	"context"
	"fmt"
)

// SweepBilling looks after what payments ordered, so a paid server is never
// lost or late without the owner knowing. The console runs it with
// SweepOrders, every SweepEvery; everything it needs is in the database. It:
//   - places an order for each paid checkout that has none, when the team
//     needs a server (R8)
//   - finds the droplet of a paid order that could not be recorded by its
//     tag, and tries again to create the droplet of a paid order that is
//     due a retry
//   - reports paid orders still waiting for their server after 2 hours
//
// Each opens or clears its console problems; the health sweep alerts them.
func (s *Server) SweepBilling(ctx context.Context) {
	if s.provision == nil {
		return
	}
	s.placePaidCheckouts(ctx)
	s.retryPaidOrders(ctx)
	s.reportSlowPaidOrders(ctx)
}

// placePaidCheckouts places the order of each paid checkout that has none.
// A checkout that could not be placed paidUnplacedAfter after it was made
// opens problemPaidUnplaced; it clears once the checkout has its order or
// no longer needs one.
func (s *Server) placePaidCheckouts(ctx context.Context) {
	cs, err := s.store.PaidCheckoutsWithoutOrder()
	if err != nil {
		s.log.ErrorContext(ctx, "billing: the paid checkouts could not be read", "err", err)
		return
	}
	waiting := map[string]bool{}
	for _, c := range cs {
		key := paidUnplacedKey(c.ID)
		needs, err := s.teamNeedsServer(c.TeamID)
		if err != nil {
			s.log.ErrorContext(ctx, "billing: the team's orders could not be read", "checkout_id", c.ID, "team_id", c.TeamID, "err", err)
			waiting[key] = true
			continue
		}
		if !needs {
			continue
		}
		req, err := s.paidOrderRequest(c)
		if err == nil {
			_, err = s.placeOrder(ctx, req)
		}
		if err == nil {
			s.clearProblem(ctx, key)
			continue
		}
		waiting[key] = true
		s.log.ErrorContext(ctx, "billing: a paid checkout's server could not be ordered yet; the next sweep tries again",
			"checkout_id", c.ID, "team_id", c.TeamID, "err", err)
		if s.now().Sub(c.CreatedAt) >= paidUnplacedAfter {
			s.raiseProblem(ctx, key, problemPaidUnplaced, c.TeamID,
				fmt.Sprintf("A team paid, but no server could be ordered for it yet (checkout %s): %v. The console tries again every 5 minutes.", c.ID, err))
		}
	}
	s.clearProblemsExcept(ctx, problemPaidUnplaced, waiting)
}

// retryPaidOrders looks after each paid order whose droplet is still to be
// made. A droplet that already carries the order's tag is taken, whatever
// the order's tries: it was made by a try whose answer was lost or not
// recorded. Otherwise an order due a retry gets one. Without the droplet
// list, only an order never tried is tried, as any other could make a
// second droplet.
func (s *Server) retryPaidOrders(ctx context.Context) {
	orders, err := s.store.PaidOrdersToCreate()
	if err != nil {
		s.log.ErrorContext(ctx, "billing: the paid orders could not be read", "err", err)
		return
	}
	keep := map[string]bool{}
	if len(orders) > 0 {
		lctx, cancel := context.WithTimeout(ctx, doTimeout)
		droplets, listErr := s.provision.DO.OrderDroplets(lctx)
		cancel()
		if listErr != nil {
			s.log.ErrorContext(ctx, "billing: the droplets could not be listed, so paid orders already tried wait for the next sweep", "err", listErr)
		}
		for i := range orders {
			o := &orders[i]
			keep[paidOrderKey(o.ID)] = true
			if listErr == nil {
				if id, ok := taggedDroplet(droplets, orderTag(o.ID)); ok {
					s.log.InfoContext(ctx, "billing: a paid order's server was found by its tag", "order_id", o.ID, "droplet", id)
					s.adoptDroplet(ctx, o, id)
					continue
				}
			} else if o.CreateAttempts > 0 {
				continue
			}
			if o.CreateAttempts > 0 && s.now().Before(o.UpdatedAt.Add(paidRetryAfter(o.CreateAttempts))) {
				continue
			}
			acct, err := s.store.AccountByID(o.AccountID)
			if err != nil {
				s.log.ErrorContext(ctx, "billing: a paid order's account could not be read", "order_id", o.ID, "err", err)
				continue
			}
			s.tryCreatePaid(ctx, o, acct.Email)
		}
	}
	s.clearProblemsExcept(ctx, problemPaidOrderRetrying, keep)
}

// taggedDroplet is the id of the first droplet in ds that carries tag.
func taggedDroplet(ds []Droplet, tag string) (int64, bool) {
	for _, d := range ds {
		if d.HasTag(tag) {
			return d.ID, true
		}
	}
	return 0, false
}

// reportSlowPaidOrders opens problemPaidOrderSlow for each paid order still
// waiting for its server paidSlowAfter after it was ordered, and clears it
// once the order is no longer waiting.
func (s *Server) reportSlowPaidOrders(ctx context.Context) {
	orders, err := s.store.WaitingPaidOrders()
	if err != nil {
		s.log.ErrorContext(ctx, "billing: the waiting paid orders could not be read", "err", err)
		return
	}
	slow := map[string]bool{}
	for _, o := range orders {
		if !s.paidOrderSlow(o) {
			continue
		}
		key := paidSlowKey(o.ID)
		slow[key] = true
		s.raiseProblem(ctx, key, problemPaidOrderSlow, o.TeamID,
			fmt.Sprintf("A paid server has not finished setting up 2 hours after it was ordered (order %s, %s). It is kept: check it on All servers.", o.ID, o.State))
	}
	s.clearProblemsExcept(ctx, problemPaidOrderSlow, slow)
}

// clearProblemsExcept clears every open console problem of kind whose key
// is not in keep.
func (s *Server) clearProblemsExcept(ctx context.Context, kind string, keep map[string]bool) {
	ps, err := s.store.OpenProblems()
	if err != nil {
		s.log.ErrorContext(ctx, "billing: the console's problems could not be read", "err", err)
		return
	}
	for _, p := range ps {
		if p.Kind == kind && !keep[p.Key] {
			s.clearProblem(ctx, p.Key)
		}
	}
}
