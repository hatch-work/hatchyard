package console

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
)

// workspaceTTL is the TTL of a workspace's records, in seconds.
const workspaceTTL = 300

// workspaceGatewayURL is the gateway address of a workspace named slug under
// domain: hatchyard up --domain <slug>.<domain> puts it at yard.<domain>.
func workspaceGatewayURL(slug, domain string) string { return "https://yard." + slug + "." + domain }

var (
	errNamesOff = errors.New("workspace names are off on this console")
	// errOrderNotNamable is an order that is no longer waiting for or
	// running a server: its records must not be made (again).
	errOrderNotNamable = errors.New("the order is not one whose address can be made")
	// errAddressRefused is a droplet address the console will not name: one
	// it would not connect to either.
	errAddressRefused = errors.New("the server's address is not one the console gives a name")
)

// orderIP is the public IPv4 address DigitalOcean reports for the order's
// own droplet. It never comes from the request. An address the console
// would not connect to (see dialCheck) is errAddressRefused.
func (s *Server) orderIP(ctx context.Context, o *Order) (netip.Addr, error) {
	if o.DropletID == 0 {
		return netip.Addr{}, errAddressRefused
	}
	d, err := s.provision.DO.Droplet(ctx, o.DropletID)
	if err != nil {
		return netip.Addr{}, err
	}
	ip, err := netip.ParseAddr(d.PublicIPv4)
	if err != nil || !ip.Is4() || !d.HasTag(orderTag(o.ID)) {
		return netip.Addr{}, errAddressRefused
	}
	if err := s.dialCheck(net.JoinHostPort(ip.String(), "443")); err != nil {
		return netip.Addr{}, errAddressRefused
	}
	return ip, nil
}

// ensureRecords makes sure the order's workspace has its two records,
// <slug> and *.<slug>, pointing at its droplet. It creates only the ones
// with no stored row and stores each id as soon as its create returns, so
// calling it again after a failure finishes the job and makes nothing twice.
func (s *Server) ensureRecords(ctx context.Context, o *Order) error {
	n := s.provision.Names
	if n == nil {
		return errNamesOff
	}
	slug, err := checkSlug(o.Slug)
	if err != nil || slug != o.Slug {
		return fmt.Errorf("order %s has no usable address", o.ID)
	}
	ip, err := s.orderIP(ctx, o)
	if err != nil {
		return err
	}
	s.namesMu.Lock()
	defer s.namesMu.Unlock()
	// Read the order again under the lock: a delete that came in meanwhile
	// has dropped the records already, and nothing may make them again.
	cur, err := s.store.AnyOrder(o.ID)
	if errors.Is(err, ErrNotFound) {
		return errOrderNotNamable
	}
	if err != nil {
		return err
	}
	if cur.State != orderBooting && cur.State != orderInstalling && cur.State != orderReady {
		return errOrderNotNamable
	}
	have, err := s.store.DNSRecords(o.ID)
	if err != nil {
		return err
	}
	stored := map[string]bool{}
	for _, r := range have {
		stored[r.Type+" "+r.Name] = true
	}
	for _, name := range []string{slug, "*." + slug} {
		if stored["A "+name] {
			continue
		}
		r := DNSRecord{Type: "A", Name: name, Data: ip.String(), TTL: workspaceTTL}
		id, err := n.DNS.CreateRecord(ctx, n.Domain, r)
		if err != nil {
			s.log.WarnContext(ctx, fmt.Sprintf("names: a DNS record may have been created without its ID being stored; check %s in the zone by hand", name), "order_id", o.ID, "record", name)
			return err
		}
		r.ID = id
		if err := s.store.AddDNSRecord(o.ID, r, s.now()); err != nil {
			// A record whose id is not stored could never be deleted: remove
			// it now, by the id just returned.
			if derr := n.DNS.DeleteRecord(ctx, n.Domain, id); derr != nil {
				s.log.ErrorContext(ctx, fmt.Sprintf("names: record %d could not be stored or deleted; delete it by hand", id), "order_id", o.ID, "err", derr)
			}
			return err
		}
	}
	return nil
}

// dropRecords deletes every stored record of the order, by its stored id
// only, and forgets each one once DigitalOcean has deleted it (or says it is
// already gone). It never lists the zone. While names are off and the order
// still has records it returns errNamesOff, so the caller keeps the server:
// records must never outlive the address they point at.
func (s *Server) dropRecords(ctx context.Context, orderID string) error {
	s.namesMu.Lock()
	defer s.namesMu.Unlock()
	recs, err := s.store.DNSRecords(orderID)
	if err != nil || len(recs) == 0 {
		return err
	}
	n := s.provision.Names
	if n == nil {
		return fmt.Errorf("%d DNS records of the order remain: %w", len(recs), errNamesOff)
	}
	for _, r := range recs {
		if err := n.DNS.DeleteRecord(ctx, n.Domain, r.ID); err != nil {
			return err
		}
		if err := s.store.RemoveDNSRecord(r.ID); err != nil {
			return err
		}
	}
	return nil
}

// nameOrder answers the naming step: it makes the workspace's records. The
// first-boot script asks again until it gets 200.
func (s *Server) nameOrder(w http.ResponseWriter, r *http.Request, o *Order) {
	if o.Slug == "" {
		w.WriteHeader(http.StatusOK)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), doTimeout)
	defer cancel()
	switch err := s.ensureRecords(ctx, o); {
	case errors.Is(err, errOrderNotNamable):
		apiError(w, http.StatusConflict, "that order is not waiting for a server")
		return
	case errors.Is(err, errAddressRefused):
		s.log.ErrorContext(r.Context(), "names: the server's address cannot be named", "order_id", o.ID)
		apiError(w, http.StatusForbidden, "this server's address cannot be given a name")
		return
	case err != nil:
		// DNS client errors are scrubbed of the token already.
		s.log.ErrorContext(r.Context(), "names: the workspace's records could not be made", "order_id", o.ID, "err", err)
		apiError(w, http.StatusServiceUnavailable, "try again")
		return
	}
	if err := s.store.OrderProgress(o.AccountID, o.ID, "naming", orderInstalling, s.now()); errors.Is(err, ErrNotFound) {
		apiError(w, http.StatusConflict, "that order is not waiting for a server")
		return
	} else if err != nil {
		panic(err)
	}
	w.WriteHeader(http.StatusOK)
}

// sweepOrphanRecords deletes the stored records of orders that are deleted
// or gone: what a crash between deleting an order and its records leaves.
func (s *Server) sweepOrphanRecords(ctx context.Context) {
	if s.provision.Names == nil {
		return
	}
	ids, err := s.store.OrphanDNSOrders()
	if err != nil {
		s.log.ErrorContext(ctx, "sweep: the orphan DNS records could not be read", "err", err)
		return
	}
	for _, id := range ids {
		dctx, cancel := context.WithTimeout(ctx, doTimeout)
		err := s.dropRecords(dctx, id)
		cancel()
		if err != nil {
			s.log.ErrorContext(ctx, "sweep: an orphan order's DNS records could not be deleted", "order_id", id, "err", err)
			continue
		}
		s.audit(0, "orphan_dns_deleted", "order "+id)
		s.log.InfoContext(ctx, "sweep: deleted the DNS records of an order that is gone", "order_id", id)
	}
}
