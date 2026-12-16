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

// liveNames is the workspace-name setting while names are on, or nil.
func (s *Server) liveNames() *WorkspaceNames { return s.names.Load() }

// namesConfiguredButOff reports whether names are set up but off because
// their check failed. New orders are refused then: they would get a bare IP
// address.
func (s *Server) namesConfiguredButOff() bool {
	return s.provision != nil && s.provision.Names != nil && s.liveNames() == nil
}

// namesOffText is why names are off though configured, or "".
func (s *Server) namesOffText() string {
	if p := s.namesOff.Load(); p != nil {
		return *p
	}
	return ""
}

// checkNames checks that the DNS token can read the configured workspace
// domain, and turns names on when it can. New runs it at startup and
// SweepOrders again while names are off. Without names configured, or with
// them on already, it does nothing.
func (s *Server) checkNames(ctx context.Context) {
	if s.provision == nil || s.provision.Names == nil || s.liveNames() != nil {
		return
	}
	n := s.provision.Names
	cctx, cancel := context.WithTimeout(ctx, namesCheckTimeout)
	err := n.DNS.CheckDomain(cctx, n.Domain)
	cancel()
	if err != nil {
		msg := namesOffReason(n.Domain, err)
		s.namesOff.Store(&msg)
		s.log.WarnContext(ctx, msg, "err", err)
		return
	}
	if !s.names.CompareAndSwap(nil, n) {
		return
	}
	s.namesOff.Store(nil)
	s.log.InfoContext(ctx, fmt.Sprintf("workspace names are on (%s)", n.Domain))
}

// namesOffReason is the Health page's sentence for a failed check of domain:
// the token text when DigitalOcean refused the token or has no such domain
// for it, and a passing failure otherwise, which the sweep checks again.
func namesOffReason(domain string, err error) string {
	var de *doError
	if !errors.As(err, &de) || (de.status != http.StatusUnauthorized && de.status != http.StatusForbidden && de.status != http.StatusNotFound) {
		return fmt.Sprintf("Workspace names are off: the console could not check %s at DigitalOcean just now. It checks again every few minutes.", domain)
	}
	return fmt.Sprintf("Workspace names are off: the DigitalOcean token can't read %s. Make a new token with the scopes domain:read, domain:create, domain:update and domain:delete, and point HATCHYARD_CONSOLE_DO_DNS_TOKEN_FILE at it.", domain)
}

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
	// errDomainChanged is an order with records under a domain other than
	// the configured one: they cannot be deleted, so its server is kept.
	errDomainChanged = errors.New("the workspace's DNS records are under a different domain than HATCHYARD_WORKSPACE_DOMAIN")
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
	n := s.liveNames()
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
		if r.App == "" {
			stored[r.Domain+" "+r.Type+" "+r.Name] = true
		}
	}
	for _, name := range []string{slug, "*." + slug} {
		if stored[n.Domain+" A "+name] {
			continue
		}
		r := DNSRecord{Type: "A", Name: name, Data: ip.String(), TTL: workspaceTTL}
		if err := s.addStoredRecord(ctx, n, o.ID, r); err != nil {
			return err
		}
	}
	return nil
}

// dropRecords deletes every stored record of the order, by its stored id
// under its stored domain only, and forgets each one once DigitalOcean has
// deleted it (or says it is already gone). It never lists the zone. While
// names are off and the order still has records it returns errNamesOff, and
// errDomainChanged when any record is under a domain other than the
// configured one, so the caller keeps the server: records must never
// outlive the address they point at.
func (s *Server) dropRecords(ctx context.Context, orderID string) error {
	s.namesMu.Lock()
	defer s.namesMu.Unlock()
	recs, err := s.store.DNSRecords(orderID)
	if err != nil || len(recs) == 0 {
		return err
	}
	n := s.liveNames()
	if n == nil {
		return fmt.Errorf("%d DNS records of the order remain: %w", len(recs), errNamesOff)
	}
	for _, r := range recs {
		if r.Domain != n.Domain {
			return fmt.Errorf("record %d is under %s: %w", r.ID, r.Domain, errDomainChanged)
		}
	}
	for _, r := range recs {
		if err := s.removeStoredRecord(ctx, n, r); err != nil {
			return err
		}
	}
	return nil
}

// addStoredRecord makes r in n's zone for the order and stores its id at
// once, so a record is never made that the console cannot later delete.
// The caller holds namesMu.
func (s *Server) addStoredRecord(ctx context.Context, n *WorkspaceNames, orderID string, r DNSRecord) error {
	id, err := n.DNS.CreateRecord(ctx, n.Domain, r)
	if err != nil {
		// An Error, so it reaches Health: only a person can find the
		// record in the zone. The DNS client's errors hold no token.
		s.log.ErrorContext(ctx, fmt.Sprintf("names: a DNS record may have been created without its ID being stored; check %s.%s in the zone by hand", r.Name, n.Domain),
			"order_id", orderID, "record", r.Name, "domain", n.Domain, "err", err)
		return err
	}
	r.ID = id
	r.Domain = n.Domain
	// The first stored record marks the address as named, so it is held
	// for 30 days once given up.
	if err := s.store.AddDNSRecord(orderID, r, s.now()); err != nil {
		// A record whose id is not stored could never be deleted: remove
		// it now, by the id just returned.
		if derr := n.DNS.DeleteRecord(ctx, n.Domain, id); derr != nil {
			s.log.ErrorContext(ctx, fmt.Sprintf("names: record %d could not be stored or deleted; delete it by hand", id), "order_id", orderID, "err", derr)
		}
		return err
	}
	return nil
}

// removeStoredRecord deletes stored record r, by its stored id under its
// stored domain, and forgets it once DigitalOcean has deleted it (or says
// it is already gone). The caller holds namesMu.
func (s *Server) removeStoredRecord(ctx context.Context, n *WorkspaceNames, r DNSRecord) error {
	if err := n.DNS.DeleteRecord(ctx, r.Domain, r.ID); err != nil {
		return err
	}
	return s.store.RemoveDNSRecord(r.ID)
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
	if s.liveNames() == nil {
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
