package console

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// --- the sweeper ---

// SweepOrders looks after ordered servers so none keeps costing money
// unnoticed. The console runs it every SweepEvery; everything it needs is in
// the database, so a restart loses nothing. It:
//   - fails waiting orders past their 2 hours
//   - deletes the droplet of an order failed longer than the retention time
//   - finishes deletes asked for while a droplet was being created
//   - records droplets with an order tag but no live order (orphans), and
//     deletes them once they have been orphans for the retention time
//
// Every delete goes by an order tag. Errors are logged, and the next sweep
// tries again.
func (s *Server) SweepOrders(ctx context.Context) {
	if s.provision == nil {
		return
	}
	logf := func(format string, a ...any) { fmt.Fprintf(s.log, "hatchyard console: sweep: "+format+"\n", a...) }
	retention := s.provision.FailedRetention
	all, err := s.store.AllOrders()
	if err != nil {
		logf("the orders could not be read: %v", err)
		return
	}
	for _, ao := range all {
		o := ao.Order
		now := s.now()
		switch {
		case o.waiting() && now.After(o.TokenExpiresAt):
			s.expireOrder(&o)
			logf("order %s did not finish within 2 hours and is now failed", o.ID)
		case o.State == orderFailed && !o.FailedAt.IsZero() && now.Sub(o.FailedAt) >= retention:
			dctx, cancel := context.WithTimeout(ctx, doTimeout)
			err := s.provision.DO.DeleteDropletsByTag(dctx, orderTag(o.ID))
			cancel()
			if err != nil {
				logf("order %s: %v", o.ID, err)
				continue
			}
			reason := fmt.Sprintf("%s It was deleted automatically %d hours after it failed.", o.Reason, int(retention.Hours()))
			if err := s.store.DeleteOrder(o.AccountID, o.ID, strings.TrimSpace(reason), now); err != nil && !errors.Is(err, ErrNotFound) {
				logf("order %s could not be marked deleted: %v", o.ID, err)
				continue
			}
			s.audit(o.AccountID, "order_auto_deleted", "order "+o.ID)
			logf("deleted the droplet of order %s, failed since %s", o.ID, day(o.FailedAt))
		case o.State == orderDeleting && now.Sub(o.UpdatedAt) > 2*doTimeout:
			// The create call that was running is over by now.
			if s.finishDeleting(ctx, &o) {
				logf("finished deleting order %s", o.ID)
			}
		}
	}

	lctx, cancel := context.WithTimeout(ctx, doTimeout)
	droplets, err := s.provision.DO.OrderDroplets(lctx)
	cancel()
	if err != nil {
		logf("the droplets could not be listed: %v", err)
		return
	}
	keep := map[int64]bool{}
	for _, d := range droplets {
		tag, _ := d.orderTag()
		o, err := s.store.AnyOrder(strings.TrimPrefix(tag, orderTagPrefix))
		if err != nil && !errors.Is(err, ErrNotFound) {
			logf("droplet %d: %v", d.ID, err)
			keep[d.ID] = true
			continue
		}
		if err == nil && o.State == orderDeleting {
			dctx, cancel := context.WithTimeout(ctx, doTimeout)
			if err := s.provision.DO.DeleteDropletsByTag(dctx, tag); err != nil {
				logf("order %s: %v", o.ID, err)
			} else {
				logf("deleted droplet %d of order %s, which was deleted while it was being made", d.ID, o.ID)
			}
			cancel()
			continue
		}
		if err == nil && o.State != orderDeleted {
			continue // a live order's droplet
		}
		now := s.now()
		rec, err := s.store.NoteOrphan(d.ID, tag, now)
		if err != nil {
			logf("droplet %d: %v", d.ID, err)
			continue
		}
		keep[d.ID] = true
		if now.Sub(rec.FirstSeen) < retention {
			if rec.FirstSeen.Equal(now) {
				logf("droplet %d carries %s but no live order; it is deleted after %d hours unless it is claimed", d.ID, tag, int(retention.Hours()))
			}
			continue
		}
		dctx, cancel := context.WithTimeout(ctx, doTimeout)
		err = s.provision.DO.DeleteDropletsByTag(dctx, tag)
		cancel()
		if err != nil {
			logf("droplet %d: %v", d.ID, err)
			continue
		}
		delete(keep, d.ID)
		s.audit(0, "orphan_droplet_deleted", fmt.Sprintf("droplet %d", d.ID))
		logf("deleted droplet %d, an orphan since %s", d.ID, day(rec.FirstSeen))
	}
	if err := s.store.ForgetOrphans(keep); err != nil {
		logf("the orphan list could not be updated: %v", err)
	}
}

// --- the admin page ---

type orphanRow struct {
	DropletID int64
	Tag       string
	FirstSeen string
}

func (s *Server) adminServersPage(w http.ResponseWriter, r *http.Request) {
	st := stateOf(r)
	all, err := s.store.AllOrders()
	if err != nil {
		panic(err)
	}
	orphans, err := s.store.ListOrphans()
	if err != nil {
		panic(err)
	}
	p := page{Title: "All ordered servers", Account: st.account, CSRF: st.session.CSRF, OrderingOff: s.provision == nil}
	for _, ao := range all {
		row := orderRowOf(ao.Order)
		row.Email = ao.Email
		p.Orders = append(p.Orders, row)
	}
	for _, o := range orphans {
		p.Orphans = append(p.Orphans, orphanRow{DropletID: o.DropletID, Tag: o.Tag, FirstSeen: day(o.FirstSeen)})
	}
	s.render(w, http.StatusOK, "admin_servers", p)
}

// withAdminOrder loads any account's order for an admin.
func (s *Server) withAdminOrder(h orderHandler) http.HandlerFunc {
	return s.requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if !isInstallID(id) {
			s.orderNotFound(w)
			return
		}
		o, err := s.store.AnyOrder(id)
		if errors.Is(err, ErrNotFound) {
			s.orderNotFound(w)
			return
		}
		if err != nil {
			panic(err)
		}
		h(w, r, &o)
	})
}

func (s *Server) adminOrderDeletePage(w http.ResponseWriter, r *http.Request, o *Order) {
	s.renderOrderDelete(w, r, http.StatusOK, o, "", "/admin/servers/"+o.ID, "/admin/servers")
}

func (s *Server) adminOrderDelete(w http.ResponseWriter, r *http.Request, o *Order) {
	s.deleteOrderForm(w, r, o, "/admin/servers/"+o.ID, "/admin/servers")
}
