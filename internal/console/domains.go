package console

// Domains: a stack is shown by its name and its domain, never by its IP;
// an app can get domains of its own; a stack can have a base domain under
// which new apps also get <app>.<base>.
//
// Certificates are automatic: Traefik asks Let's Encrypt for one (HTTP-01,
// on port 80) for every host an Ingress names, so a domain works as soon
// as its DNS points at the server and the app's next deploy names it. The
// one place the console shows the server's IP is the DNS record a team
// admin or developer has to create, on the app's domains page and the
// stack's settings.
//
// The console resolves names and probes certificates itself. Both only
// ever touch the public name being added: the DNS check reads its
// addresses, and the certificate probe dials it on 443 through a dial
// guard that refuses every address but a public one (no loopback, private
// network, link-local or metadata address, whatever the console's
// settings), and never follows anything.

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
	"github.com/hatch-work/hatchyard/internal/recipes"
)

const (
	// dnsTimeout bounds one DNS lookup; probeTimeout one certificate probe.
	dnsTimeout   = 5 * time.Second
	probeTimeout = 5 * time.Second
	// maxProbes caps the certificate probes one page makes.
	maxProbes = 12
)

// ipNameSuffixes are DNS services whose names are made from an IP address.
var ipNameSuffixes = []string{".sslip.io", ".nip.io", ".xip.io", ".traefik.me"}

// embeddedIPv4 finds four numbers joined by dots or dashes inside a name.
var embeddedIPv4 = regexp.MustCompile(`(^|[.-])\d{1,3}([.-]\d{1,3}){3}([.-]|$)`)

// stackDomainOf is the stack's domain from its gateway address (the
// gateway is yard.<domain>), and whether that address is made from the
// server's IP: an IP itself, or a name such as yard.203.0.113.7.sslip.io.
func stackDomainOf(gwURL string) (domain string, ipBased bool) {
	u, err := url.Parse(gwURL)
	if err != nil {
		return "", true
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if _, err := netip.ParseAddr(host); err == nil || host == "" {
		return "", true
	}
	domain = strings.TrimPrefix(host, "yard.")
	for _, s := range ipNameSuffixes {
		if strings.HasSuffix(host, s) {
			return domain, true
		}
	}
	return domain, embeddedIPv4.MatchString(host)
}

// platformDomain is the domain the stack names apps under, for
// recipes.CheckExtraHost.
func platformDomain(in *Install) string {
	d, _ := stackDomainOf(in.URL)
	return d
}

// baseDomainHosts is the extra host a new app gets from its stack's base
// domain: <app>.<base>, when the stack has one and the recipe serves a
// public port.
func baseDomainHosts(in *Install, rec *recipes.Recipe, name string) []string {
	if in.BaseDomain == "" {
		return nil
	}
	public := false
	for _, p := range rec.Run.Ports {
		public = public || p.Public
	}
	host := name + "." + in.BaseDomain
	if !public || recipes.CheckExtraHost(host, platformDomain(in)) != nil {
		return nil
	}
	return []string{host}
}

// cleanDomain lower-cases a typed domain and drops a trailing dot and a
// scheme or path someone pasted with it.
func cleanDomain(raw string) string {
	h := strings.ToLower(strings.TrimSpace(raw))
	h = strings.TrimPrefix(strings.TrimPrefix(h, "https://"), "http://")
	h, _, _ = strings.Cut(h, "/")
	return strings.TrimSuffix(h, ".")
}

// checkDomain refuses a domain no app of this stack may take: what
// recipes.CheckExtraHost refuses (with the stack's own domain as the
// platform's), the console's own name, and a name another app has or asked
// for. The gateway checks again, and the engine checks against every
// Ingress on the cluster before it applies anything.
func (s *Server) checkDomain(host string, in *Install, apps []gateway.App) string {
	if len(host) > 253 {
		return "That domain is too long."
	}
	if err := recipes.CheckExtraHost(host, platformDomain(in)); err != nil {
		return sentence(err.Error())
	}
	if u, err := url.Parse(s.publicURL); err == nil && strings.EqualFold(u.Hostname(), host) {
		return host + " is this console's own address; choose another."
	}
	for _, o := range apps {
		if slices.Contains(o.Hosts, host) || slices.Contains(o.ExtraHosts, host) {
			return host + " is already a domain of the app " + shorten(o.Name) + "."
		}
	}
	return ""
}

// lookup resolves a name to its addresses, with a timeout. Tests replace
// it (Server.lookupIP).
func (s *Server) lookup(ctx context.Context, host string) ([]netip.Addr, error) {
	if s.lookupIP != nil {
		return s.lookupIP(ctx, host)
	}
	if a, err := netip.ParseAddr(host); err == nil {
		return []netip.Addr{a.Unmap()}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, dnsTimeout)
	defer cancel()
	res := s.resolver
	if res == nil {
		res = net.DefaultResolver
	}
	addrs, err := res.LookupNetIP(ctx, "ip", host)
	for i := range addrs {
		addrs[i] = addrs[i].Unmap()
	}
	return addrs, err
}

// stackAddrs are the server's public addresses: the IP DigitalOcean
// reported for an ordered server, else what the gateway's name resolves to.
func (s *Server) stackAddrs(ctx context.Context, in *Install) []netip.Addr {
	var addrs []netip.Addr
	if ip, err := netip.ParseAddr(in.PinIP); err == nil {
		addrs = []netip.Addr{ip.Unmap()}
	} else if u, err := url.Parse(in.URL); err == nil {
		addrs, _ = s.lookup(ctx, u.Hostname())
	}
	var out []netip.Addr
	for _, a := range addrs {
		if addrClass(a) == addrPublic && !slices.Contains(out, a) {
			out = append(out, a)
		}
	}
	return out
}

// certIssued reports whether https://host answers with a certificate that
// verifies for host. Tests replace it (Server.probeCert).
func (s *Server) certIssued(ctx context.Context, host string) bool {
	if s.probeCert != nil {
		return s.probeCert(ctx, host)
	}
	if len(host) > 253 || !hostShownRe.MatchString(host) {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	d := tls.Dialer{
		NetDialer: &net.Dialer{Timeout: probeTimeout, Resolver: s.resolver, Control: func(_, address string, _ syscall.RawConn) error {
			return publicOnly(address)
		}},
		Config: &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12},
	}
	conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(host, "443"))
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

// publicOnly is the certificate probe's dial guard: only a public address,
// whatever the console allows for gateways.
func publicOnly(address string) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return errors.New("not an IP address")
	}
	if addrClass(ip) != addrPublic {
		return errors.New("the console probes only public addresses")
	}
	return nil
}

// --- the pages ---

// domainRow is one host of an app on its domains page.
type domainRow struct {
	Host string
	URL  string
	// Own says it is a domain of the app's own (it can be removed).
	Own bool
	// Live says the app serves it now; otherwise it waits for a deploy.
	Live bool
	// Cert is "issued" or "waiting", for a live host.
	Cert string
}

// dnsRecord is the record to create for a domain, and what a check found.
type dnsRecord struct {
	Host     string
	Type     string // A, or AAAA for a server with only an IPv6 address
	Name     string // the record's name: the host, or *.<base>
	Value    string // the server's IP
	IPv6     string // the server's IPv6 address, when it has one too
	Checked  bool
	Found    []string // what the name resolves to now
	Problem  string
	Wildcard bool
}

// domainsInfo is what the domains page and the stack settings draw.
type domainsInfo struct {
	Hosts   []domainRow
	Record  *dnsRecord
	Host    string // the add form's value
	CanEdit bool
	Max     int
}

// recordFor is the DNS record that points name at the stack, or nil when
// the console does not know the stack's public address.
func (s *Server) recordFor(ctx context.Context, in *Install, host, name string) *dnsRecord {
	rec := &dnsRecord{Host: host, Name: name, Wildcard: strings.HasPrefix(name, "*.")}
	for _, a := range s.stackAddrs(ctx, in) {
		switch {
		case a.Is4() && rec.Value == "":
			rec.Type, rec.Value = "A", a.String()
		case a.Is6() && rec.IPv6 == "":
			rec.IPv6 = a.String()
		}
	}
	if rec.Value == "" && rec.IPv6 != "" {
		rec.Type, rec.Value, rec.IPv6 = "AAAA", rec.IPv6, ""
	}
	if rec.Value == "" {
		return nil
	}
	return rec
}

// checkDNS looks host up and says whether every address it has is the
// server's. Let's Encrypt may use any of them, so one elsewhere (an old
// AAAA record, say) is a mismatch.
func (s *Server) checkDNS(ctx context.Context, in *Install, rec *dnsRecord) bool {
	rec.Checked = true
	found, err := s.lookup(ctx, rec.Host)
	if err != nil || len(found) == 0 {
		rec.Problem = rec.Host + " does not resolve yet. Create the record below; a new record usually works within minutes, but some DNS providers take up to an hour."
		return false
	}
	server := s.stackAddrs(ctx, in)
	ok := true
	for _, a := range found {
		rec.Found = append(rec.Found, a.String())
		if !slices.Contains(server, a) {
			ok = false
		}
	}
	if !ok {
		rec.Problem = rec.Host + " points somewhere other than this server. Change its records so they hold only the value below (remove any other A or AAAA record for it), then check again. An old answer can stay cached for a while."
	}
	return ok
}

func (s *Server) appDomainsPage(w http.ResponseWriter, r *http.Request, in *Install) {
	c, a, ok := s.loadApp(w, r, in)
	if !ok {
		return
	}
	s.renderDomains(w, r, in, c, a, http.StatusOK, "", "", nil, "")
}

// renderDomains draws an app's domains: every host it has, with the
// certificate's state for those it serves now, and for a member who may
// change the app, the add form and the record a new domain needs.
func (s *Server) renderDomains(w http.ResponseWriter, r *http.Request, in *Install, c *client.Client, a gateway.App, status int, errMsg, notice string, rec *dnsRecord, typed string) {
	st := stateOf(r)
	row := rowOf(*in)
	ar := s.appRowOf(r, in, a)
	info := &domainsInfo{CanEdit: s.canDeploy(r) && ar.Ours, Record: rec, Host: typed, Max: recipes.MaxExtraHosts}
	if !info.CanEdit {
		info.Record = nil // the server's IP is only for those who can add a domain
	}
	for _, h := range a.Hosts {
		if len(h) > 253 || !hostShownRe.MatchString(h) {
			continue
		}
		info.Hosts = append(info.Hosts, domainRow{Host: h, URL: "https://" + h, Own: slices.Contains(a.ExtraHosts, h), Live: true})
	}
	for _, h := range a.ExtraHosts {
		if len(h) > 253 || !hostShownRe.MatchString(h) || slices.Contains(a.Hosts, h) {
			continue
		}
		info.Hosts = append(info.Hosts, domainRow{Host: h, URL: "https://" + h, Own: true})
	}
	// Probe the live hosts' certificates at once, a few at most.
	ctx, cancel := context.WithTimeout(r.Context(), probeTimeout+time.Second)
	defer cancel()
	var wg sync.WaitGroup
	for i := range info.Hosts[:min(len(info.Hosts), maxProbes)] {
		if !info.Hosts[i].Live {
			continue
		}
		wg.Add(1)
		go func(d *domainRow) {
			defer wg.Done()
			d.Cert = "waiting"
			if s.certIssued(ctx, d.Host) {
				d.Cert = "issued"
			}
		}(&info.Hosts[i])
	}
	wg.Wait()
	p := page{Title: "Domains of " + ar.Name, Account: st.account, CSRF: st.session.CSRF, Install: &row, App: &ar, Error: errMsg, Notice: notice,
		CanDeploy: info.CanEdit, Domains: info}
	s.render(w, status, "app_domains", p)
}

// appDomains adds a domain (action add: check the name and show the record
// to create; action check: look the name up and, once it points at the
// server, keep it on the app and deploy) or removes one (action remove).
func (s *Server) appDomains(w http.ResponseWriter, r *http.Request, in *Install) {
	c, a, ok := s.loadOurApp(w, r, in)
	if !ok {
		return
	}
	st := stateOf(r)
	host := cleanDomain(r.PostForm.Get("host"))
	again := func(status int, msg string, rec *dnsRecord) {
		s.renderDomains(w, r, in, c, a, status, msg, "", rec, host)
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*gatewayTimeout)
	defer cancel()
	action := r.PostForm.Get("action")
	switch action {
	case "add", "check":
	case "remove":
		if !slices.Contains(a.ExtraHosts, host) {
			again(http.StatusBadRequest, "That is not a domain of this app's own. Nothing was changed.", nil)
			return
		}
		rest := slices.DeleteFunc(slices.Clone(a.ExtraHosts), func(h string) bool { return h == host })
		s.setDomains(ctx, w, r, in, c, a, rest, "domain_removed", host+" is removed from "+a.Name+".")
		return
	default:
		again(http.StatusBadRequest, "Choose to add, check or remove a domain. Nothing was changed.", nil)
		return
	}
	if len(a.ExtraHosts) >= recipes.MaxExtraHosts {
		again(http.StatusBadRequest, "This app already has as many domains of its own as it may have. Remove one first.", nil)
		return
	}
	apps, err := c.ListApps(ctx)
	if err != nil {
		_, msg := appGatewayProblem(err)
		again(http.StatusBadGateway, msg+" Nothing was changed.", nil)
		return
	}
	if bad := s.checkDomain(host, in, apps); bad != "" {
		again(http.StatusBadRequest, bad+" Nothing was changed.", nil)
		return
	}
	rec := s.recordFor(ctx, in, host, host)
	if rec == nil {
		again(http.StatusConflict, "The console does not know this server's public address, so it cannot say which record to create or check it. A domain needs a server with a public address, reachable on ports 80 and 443. Nothing was changed.", nil)
		return
	}
	if action == "add" {
		s.audit(st.account.ID, "domain_record_shown", "stack "+in.InstallID+" app "+a.ID+" host "+host)
		s.renderDomains(w, r, in, c, a, http.StatusOK, "", "", rec, host)
		return
	}
	if !s.checkDNS(ctx, in, rec) {
		again(http.StatusOK, rec.Problem, rec)
		return
	}
	s.setDomains(ctx, w, r, in, c, a, append(slices.Clone(a.ExtraHosts), host), "domain_added",
		host+" points at this server and is added to "+a.Name+".")
}

// setDomains stores the app's domains of its own on the stack and, when
// the app is on the server, deploys it again so its Ingresses follow.
func (s *Server) setDomains(ctx context.Context, w http.ResponseWriter, r *http.Request, in *Install, c *client.Client, a gateway.App, hosts []string, event, done string) {
	st := stateOf(r)
	updated, err := c.SetAppExtraHosts(ctx, a.ID, hosts)
	if err != nil {
		status, msg := appGatewayProblem(err)
		s.renderDomains(w, r, in, c, a, status, msg+" Nothing was changed.", "", nil, "")
		return
	}
	if updated.ID == a.ID {
		a = updated
	} else {
		a.ExtraHosts = hosts
	}
	s.audit(st.account.ID, event, "stack "+in.InstallID+" app "+a.ID)
	if installAction(a) == "add" {
		s.renderDomains(w, r, in, c, a, http.StatusOK, "", done+" It is used when the app is installed.", nil, "")
		return
	}
	if status, msg := s.pushCurrent(ctx, r, in, c, a); status != 0 {
		s.renderDomains(w, r, in, c, a, status, "The domains are saved, but the app was not deployed again: "+msg+" Use Upgrade on the app's page.", "", nil, "")
		return
	}
	if _, err := c.QueueInstall(ctx, appInput("upgrade", a.ID, false, st.account.Email)); err != nil {
		_, msg := appGatewayProblem(err)
		s.renderDomains(w, r, in, c, a, http.StatusBadGateway, "The domains are saved, but the deploy was not queued. "+msg+" Use Upgrade on the app's page.", "", nil, "")
		return
	}
	s.audit(st.account.ID, "app_request_queued", "stack "+in.InstallID+" app "+a.ID+" upgrade")
	s.renderDomains(w, r, in, c, a, http.StatusOK, "", done+" The app is deployed again to serve it; the certificate follows within a few minutes.", nil, "")
}

// --- the stack's base domain ---

// installBaseDomain sets or clears the stack's base domain. Only admins
// and developers may: it decides the names new apps get.
func (s *Server) installBaseDomain(w http.ResponseWriter, r *http.Request, in *Install) {
	if !s.canDeploy(r) {
		s.deployRefused(w)
		return
	}
	st := stateOf(r)
	base := cleanDomain(r.PostForm.Get("base"))
	if base != "" {
		if err := recipes.CheckExtraHost(base, platformDomain(in)); err != nil {
			s.renderInstallEdit(w, r, http.StatusBadRequest, in, sentence(err.Error())+" Nothing was changed.", in.Name)
			return
		}
		if u, err := url.Parse(s.publicURL); err == nil && strings.HasSuffix("."+strings.ToLower(u.Hostname()), "."+base) {
			s.renderInstallEdit(w, r, http.StatusBadRequest, in, "This console runs under "+base+", so it cannot be a stack's base domain. Nothing was changed.", in.Name)
			return
		}
	}
	if err := s.store.SetInstallBaseDomain(st.account.ID, in.ID, base); errors.Is(err, ErrNotFound) {
		s.installNotFound(w)
		return
	} else if err != nil {
		panic(err)
	}
	in.BaseDomain = base
	s.audit(st.account.ID, "install_base_domain", "install "+in.ID)
	notice := "The base domain is cleared. New apps get only the stack's own names."
	if base != "" {
		notice = "New apps also get <app>." + base + ". Apps installed before keep their domains."
	}
	s.renderInstallEditNotice(w, r, in, notice)
}
