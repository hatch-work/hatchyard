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
//   - deletes the stored DNS records of orders that are deleted or gone
//   - records the data disk of a removed server as kept, and keeps a
//     console problem open for each kept disk; it never deletes a disk
//     (datadisk.go)
//
// Every droplet delete goes by an order tag, and every DNS record delete by
// a stored record id; a workspace's records go before its droplet. Errors
// are logged, and the next sweep tries again.
func (s *Server) SweepOrders(ctx context.Context) {
	if s.provision == nil {
		return
	}
	// Names that are configured but off (their check failed) are checked
	// again, and turned on when the check passes.
	s.checkNames(ctx)
	// Whether the token may use block storage, for new servers' data
	// disks: checked at the first sweep, at startup, and again while not
	// known to be there.
	s.sweepDiskAccess(ctx)
	// Every line says it came from the sweep. Failures are Error; what the
	// sweep did is Info. An order failing is logged by expireOrder.
	failed := func(msg string, args ...any) { s.log.ErrorContext(ctx, "sweep: "+msg, args...) }
	did := func(msg string, args ...any) { s.log.InfoContext(ctx, "sweep: "+msg, args...) }
	retention := s.provision.FailedRetention
	all, err := s.store.AllOrders()
	if err != nil {
		failed("the orders could not be read", "err", err)
		return
	}
	for _, ao := range all {
		o := ao.Order
		now := s.now()
		switch {
		case o.waiting() && now.After(o.TokenExpiresAt):
			s.expireOrder(ctx, &o) // logs the failure itself
		case o.State == orderFailed && o.Restarting:
			// A start of a stopped server that failed is never deleted:
			// its server goes, and the order is stopped again.
			s.sweepRestart(ctx, &o, retention)
		case o.State == orderFailed && !o.FailedAt.IsZero() && now.Sub(o.FailedAt) >= retention:
			dctx, cancel := context.WithTimeout(ctx, doTimeout)
			err := s.dropRecords(dctx, o.ID)
			if err != nil {
				cancel()
				s.logRecordsKept(ctx, o.ID, err)
				continue
			}
			err = s.provision.DO.DeleteDropletsByTag(dctx, orderTag(o.ID))
			cancel()
			if err != nil {
				failed("order: DigitalOcean did not delete the server", "order_id", o.ID, "err", err)
				continue
			}
			reason := fmt.Sprintf("%s It was deleted automatically %d hours after it failed.", o.Reason, int(retention.Hours()))
			if err := s.store.DeleteOrder(o.AccountID, o.ID, strings.TrimSpace(reason), now); err != nil && !errors.Is(err, ErrNotFound) {
				failed("order could not be marked deleted", "order_id", o.ID, "err", err)
				continue
			}
			s.releaseSlug(ctx, o.ID)
			s.audit(o.AccountID, "order_auto_deleted", "order "+o.ID)
			// The server is gone; its data disk is kept.
			s.keepVolume(ctx, &o)
			did("deleted the droplet of order, failed since "+day(o.FailedAt), "order_id", o.ID)
		case o.State == orderDeleting && now.Sub(o.UpdatedAt) > 2*doTimeout:
			// The create call that was running is over by now.
			if s.finishDeleting(ctx, &o) {
				did("finished deleting order", "order_id", o.ID)
			}
		}
	}

	s.sweepOrphanRecords(ctx)
	s.sweepACMEChallenges(ctx)
	if all, err := s.store.AllOrders(); err == nil {
		s.sweepKeptVolumes(ctx, all)
		s.sweepStops(ctx, all)
	} else {
		failed("the orders could not be read again for their data disks", "err", err)
	}
	// Read again, so a stop just finished gets its snapshot asked for: a
	// stopped server's disk moves one step a sweep (disksnapshot.go).
	if all, err := s.store.AllOrders(); err == nil {
		s.sweepDiskArchive(ctx, all)
	} else {
		failed("the orders could not be read again for their disk snapshots", "err", err)
	}

	lctx, cancel := context.WithTimeout(ctx, doTimeout)
	droplets, err := s.provision.DO.OrderDroplets(lctx)
	cancel()
	if err != nil {
		failed("the droplets could not be listed", "err", err)
		return
	}
	keep := map[int64]bool{}
	extra := map[string]bool{}
	for _, d := range droplets {
		tag, _ := d.orderTag()
		o, err := s.store.AnyOrder(strings.TrimPrefix(tag, orderTagPrefix))
		if err != nil && !errors.Is(err, ErrNotFound) {
			failed("droplet: its order could not be read", "droplet", d.ID, "err", err)
			keep[d.ID] = true
			continue
		}
		if err == nil && o.State == orderDeleting {
			dctx, cancel := context.WithTimeout(ctx, doTimeout)
			if err := s.dropRecords(dctx, o.ID); err != nil {
				s.logRecordsKept(ctx, o.ID, err)
			} else if err := s.provision.DO.DeleteDropletsByTag(dctx, tag); err != nil {
				failed("order: DigitalOcean did not delete the server", "order_id", o.ID, "err", err)
			} else {
				did(fmt.Sprintf("deleted droplet %d of order, which was deleted while it was being made", d.ID), "order_id", o.ID)
			}
			cancel()
			continue
		}
		if err == nil && o.State != orderDeleted {
			// A live order's droplet. A second one with the same tag (a
			// create whose answer was lost, then a retry) is reported,
			// never deleted: a delete by tag would take the real one too.
			// A stopped order has no server: one with its tag is a start
			// whose answer was lost, reported the same way; not in the
			// first minutes after the stop, while DigitalOcean may still
			// list the droplet it was asked to delete.
			if (o.DropletID != 0 && d.ID != o.DropletID) || (o.State == orderStopped && s.now().Sub(o.UpdatedAt) >= stoppedListGrace) {
				key := extraServerKey(o.ID)
				extra[key] = true
				failed(fmt.Sprintf("droplet %d carries the tag of an order whose server is droplet %d", d.ID, o.DropletID), "order_id", o.ID)
				s.raiseProblem(ctx, key, problemExtraServer, o.TeamID,
					fmt.Sprintf("A second server was made for one order; check it and delete the extra one. Order %s, extra server %d at DigitalOcean.", o.ID, d.ID))
			}
			continue
		}
		now := s.now()
		rec, err := s.store.NoteOrphan(d.ID, tag, now)
		if err != nil {
			failed("droplet: it could not be noted as an orphan", "droplet", d.ID, "err", err)
			continue
		}
		keep[d.ID] = true
		if now.Sub(rec.FirstSeen) < retention {
			if rec.FirstSeen.Equal(now) {
				did(fmt.Sprintf("droplet %d carries %s but no live order; it is deleted after %d hours unless it is claimed", d.ID, tag, int(retention.Hours())))
			}
			continue
		}
		// A droplet whose order still has DNS records stays until they are
		// gone, so they never point at an address someone else may get.
		orderID := strings.TrimPrefix(tag, orderTagPrefix)
		if recs, err := s.store.DNSRecords(orderID); err != nil || len(recs) > 0 {
			if err != nil {
				failed("droplet: its order's DNS records could not be read", "droplet", d.ID, "err", err)
			} else {
				s.log.WarnContext(ctx, fmt.Sprintf("sweep: droplet %d is kept until its order's DNS records are deleted", d.ID), "order_id", orderID)
			}
			continue
		}
		dctx, cancel := context.WithTimeout(ctx, doTimeout)
		err = s.provision.DO.DeleteDropletsByTag(dctx, tag)
		cancel()
		if err != nil {
			failed("droplet: DigitalOcean did not delete it", "droplet", d.ID, "err", err)
			continue
		}
		delete(keep, d.ID)
		s.audit(0, "orphan_droplet_deleted", fmt.Sprintf("droplet %d", d.ID))
		did(fmt.Sprintf("deleted droplet %d, an orphan since %s", d.ID, day(rec.FirstSeen)))
	}
	if err := s.store.ForgetOrphans(keep); err != nil {
		failed("the orphan list could not be updated", "err", err)
	}
	s.clearProblemsExcept(ctx, problemExtraServer, extra)
}

// --- the admin page ---

type orphanRow struct {
	DropletID int64
	Tag       string
	FirstSeen string
}

func (s *Server) adminServersPage(w http.ResponseWriter, r *http.Request) {
	s.renderAdminServers(w, r, http.StatusOK, "")
}

func (s *Server) renderAdminServers(w http.ResponseWriter, r *http.Request, status int, errMsg string) {
	st := stateOf(r)
	all, err := s.store.AllOrders()
	if err != nil {
		panic(err)
	}
	orphans, err := s.store.ListOrphans()
	if err != nil {
		panic(err)
	}
	p := page{Title: "Servers", Account: st.account, CSRF: st.session.CSRF, OrderingOff: s.orderingUnavailable(), Error: errMsg, Fleet: s.fleetList()}
	for _, ao := range all {
		row := orderRowOf(ao.Order)
		row.Email = ao.Email
		p.Orders = append(p.Orders, row)
	}
	for _, o := range orphans {
		p.Orphans = append(p.Orphans, orphanRow{DropletID: o.DropletID, Tag: o.Tag, FirstSeen: day(o.FirstSeen)})
	}
	installs, err := s.store.AllInstalls()
	if err != nil {
		panic(err)
	}
	p.NetRows = s.netRows(installs)
	if p.Storage, err = s.storageView(all); err != nil {
		panic(err)
	}
	s.render(w, status, "admin_servers", p)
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

// --- suspend and restore ---

// maxSuspendReason is the longest reason a suspend or restore takes.
const maxSuspendReason = 200

const (
	suspendNeedsReason = "Give a reason; it goes in the audit log."
	suspendNotRunning  = "Only a running workspace with its own name can be suspended."
	suspendNamesOff    = "Workspace names are off, so this workspace's address can't be removed right now. Check Health."
)

// withSiteAdminOrder loads any account's order for a site admin. Everyone
// else, and a signed-out browser, gets a plain 404.
func (s *Server) withSiteAdminOrder(h orderHandler) http.HandlerFunc {
	return s.requireSiteAdmin(func(w http.ResponseWriter, r *http.Request) {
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

// adminOrderSuspend removes a workspace's address records, so its sites stop
// resolving, and marks it suspended. The server itself is not touched.
func (s *Server) adminOrderSuspend(w http.ResponseWriter, r *http.Request, o *Order) {
	st := stateOf(r)
	reason, ok := cleanText(r.PostForm.Get("reason"), maxSuspendReason)
	if !ok {
		s.renderAdminServers(w, r, http.StatusBadRequest, suspendNeedsReason)
		return
	}
	if o.State != orderReady || o.Slug == "" || o.SuspendedAt != nil || s.provision == nil {
		s.renderAdminServers(w, r, http.StatusConflict, suspendNotRunning)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), doTimeout)
	defer cancel()
	if err := s.dropRecords(ctx, o.ID); errors.Is(err, errNamesOff) {
		s.renderAdminServers(w, r, http.StatusServiceUnavailable, suspendNamesOff)
		return
	} else if errors.Is(err, errDomainChanged) {
		s.logRecordsKept(r.Context(), o.ID, err)
		s.renderAdminServers(w, r, http.StatusConflict, domainChangedMsg)
		return
	} else if err != nil {
		s.log.ErrorContext(r.Context(), "order: the workspace's DNS records were not deleted", "order_id", o.ID, "err", err)
		s.renderAdminServers(w, r, http.StatusBadGateway, "DigitalOcean did not remove the workspace's address just now, so it is not suspended. Try again in a moment.")
		return
	}
	if err := s.store.SuspendOrder(o.ID, reason, s.now()); errors.Is(err, ErrNotFound) {
		s.renderAdminServers(w, r, http.StatusConflict, suspendNotRunning)
		return
	} else if err != nil {
		panic(err)
	}
	s.audit(st.account.ID, "workspace_suspended", "order "+o.ID+": "+reason)
	http.Redirect(w, r, "/admin/servers", http.StatusSeeOther)
}

// adminOrderRestore makes a suspended workspace's address records again.
func (s *Server) adminOrderRestore(w http.ResponseWriter, r *http.Request, o *Order) {
	st := stateOf(r)
	reason, ok := cleanText(r.PostForm.Get("reason"), maxSuspendReason)
	if !ok {
		s.renderAdminServers(w, r, http.StatusBadRequest, suspendNeedsReason)
		return
	}
	if o.SuspendedAt == nil || o.State != orderReady || s.provision == nil {
		s.renderAdminServers(w, r, http.StatusConflict, "That workspace is not suspended.")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), doTimeout)
	defer cancel()
	if err := s.ensureRecords(ctx, o); errors.Is(err, errNamesOff) {
		s.renderAdminServers(w, r, http.StatusServiceUnavailable, "Workspace names are off, so this workspace's address can't be made right now. Check Health.")
		return
	} else if err != nil {
		s.log.ErrorContext(r.Context(), "order: the workspace's DNS records were not made again", "order_id", o.ID, "err", err)
		s.renderAdminServers(w, r, http.StatusBadGateway, "The workspace's address could not be made just now, so it is still suspended. Try again in a moment.")
		return
	}
	if err := s.store.RestoreOrder(o.ID); errors.Is(err, ErrNotFound) {
		s.renderAdminServers(w, r, http.StatusConflict, "That workspace is not suspended.")
		return
	} else if err != nil {
		panic(err)
	}
	s.audit(st.account.ID, "workspace_restored", "order "+o.ID+": "+reason)
	http.Redirect(w, r, "/admin/servers", http.StatusSeeOther)
}
