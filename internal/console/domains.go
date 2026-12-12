package console

// Domains: a stack is shown by its name and its domain, never by its IP;
// an app can get domains of its own; a stack can have a base domain under
// which new apps also get <app>.<base>.
//
// Certificates are automatic: Traefik asks Let's Encrypt for one (HTTP-01,
// on port 80) for every host an Ingress names, so a domain works as soon
// as its DNS points at the server and the app's next deploy names it. The
// DNS records the console asks for are CNAME records (or, at a bare domain,
// ALIAS or ANAME records) pointing at the workspace's own name, never at an
// IP: the console shows no server's IP to anyone. A workspace whose only
// name is made from its IP gets no custom domains until it has a name.
//
// The console resolves names and probes certificates itself. Both only
// ever touch the public name being added: the DNS check reads its CNAME
// chain and addresses and compares them, on the server only, with the
// workspace's own name and addresses; the certificate probe dials it on
// 443 through a dial guard that refuses every address but a public one (no
// loopback, private network, link-local or metadata address, whatever the
// console's settings), and never follows anything.

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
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
)

// ipNameSuffixes are DNS services whose names are made from an IP address
// (sslip.io also writes it in hex: app.c0000207.sslip.io).
var ipNameSuffixes = []string{".sslip.io", ".nip.io", ".xip.io", ".traefik.me"}

// embeddedIPv4 finds four whole labels or dash-joined parts of one to three
// digits inside a name (203-0-113-7.example.com), but not numbers that are
// part of a longer word (build-2024-12-05-1, v1.2.3.4).
var embeddedIPv4 = regexp.MustCompile(`(^|[.-])\d{1,3}([.-]\d{1,3}){3}([.-]|$)`)

// ipBasedHost says whether a host name, or the host of a URL, is made from
// a server's IP address: an IP itself, a name under one of ipNameSuffixes
// (dotted, dashed or hex), or a name with an IPv4 address written into it
// as whole labels (see embeddedIPv4).
// It is the one test of that for every page that shows an address.
func ipBasedHost(hostOrURL string) bool {
	host := hostOrURL
	if strings.Contains(host, "://") {
		u, err := url.Parse(host)
		if err != nil {
			return true
		}
		host = u.Hostname()
	}
	host = strings.ToLower(strings.TrimSuffix(strings.Trim(host, "[]"), "."))
	if host == "" {
		return true
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return true
	}
	for _, s := range ipNameSuffixes {
		if strings.HasSuffix(host, s) || host == s[1:] {
			return true
		}
	}
	return embeddedIPv4.MatchString(host)
}

// stackDomainOf is the stack's domain from its gateway address (the
// gateway is yard.<domain>), and whether that address is made from the
// server's IP (see ipBasedHost), such as yard.203.0.113.7.sslip.io.
func stackDomainOf(gwURL string) (domain string, ipBased bool) {
	u, err := url.Parse(gwURL)
	if err != nil {
		return "", true
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if _, err := netip.ParseAddr(host); err == nil || host == "" {
		return "", true
	}
	return strings.TrimPrefix(host, "yard."), ipBasedHost(host)
}

// platformDomain is the domain the stack names apps under, for
// recipes.CheckExtraHost.
func platformDomain(in *Install) string {
	d, _ := stackDomainOf(in.URL)
	return d
}

// baseDomainHosts is the extra host a new app gets from its stack's base
// domain: <app>.<base>, when the stack has a verified one and the recipe
// serves a public port. problem says why a name the form promised cannot
// be given.
func baseDomainHosts(in *Install, rec *recipes.Recipe, name string) (hosts []string, problem string) {
	if in.BaseDomain == "" || !in.BaseVerified {
		return nil, ""
	}
	public := false
	for _, p := range rec.Run.Ports {
		public = public || p.Public
	}
	if !public {
		return nil, ""
	}
	host := name + "." + in.BaseDomain
	if err := recipes.CheckExtraHost(host, platformDomain(in)); err != nil {
		return nil, "The app would also answer at " + host + ", which cannot be used: " + sentence(err.Error()) + " Choose another name, or clear the workspace's base domain."
	}
	return []string{host}, ""
}

// Let's Encrypt limits how many certificates one server may ask for, and
// the whole stack shares one account, so the console limits domain changes.
const (
	// maxDomainAddsPerDay is how many domains one stack may add a day.
	maxDomainAddsPerDay = 10
	// maxHostChangesPerDay is how often one name may be added or removed
	// on a stack a day.
	maxHostChangesPerDay = 3
)

// domainLimit says, in plain words, why host may not be added (add) or
// removed now, or "" when it may.
func (s *Server) domainLimit(in *Install, host string, add bool) string {
	adds, ofHost, err := s.store.DomainChangeCounts(in.InstallID, host, s.now().Add(-24*time.Hour))
	if err != nil {
		panic(err)
	}
	if add && adds >= maxDomainAddsPerDay {
		return fmt.Sprintf("This workspace has added %d domains in the last 24 hours, the most it may add in a day. Each new domain asks Let's Encrypt for a certificate, and Let's Encrypt limits how many one address may ask for. Try again tomorrow. Nothing was changed.", adds)
	}
	if ofHost >= maxHostChangesPerDay {
		return fmt.Sprintf("%s was added or removed %d times in this workspace in the last 24 hours, the most allowed in a day, so Let's Encrypt is not asked for it again. Try again tomorrow. Nothing was changed.", host, ofHost)
	}
	return ""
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

// stackAddrs are the server's public addresses: the public IP
// DigitalOcean reported for an ordered server, else what the gateway's name
// resolves to. They are only ever compared, never shown.
func (s *Server) stackAddrs(ctx context.Context, in *Install) []netip.Addr {
	var addrs []netip.Addr
	if ip, err := netip.ParseAddr(in.PinIP); err == nil && addrClass(ip.Unmap()) == addrPublic {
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

// --- certificate status, cached ---

const (
	// certCacheFor is how long a certificate probe's answer is kept, per
	// host; maxProbesPerView is how many hosts one page view may probe.
	certCacheFor     = 10 * time.Minute
	maxProbesPerView = 3
)

type certEntry struct {
	issued bool
	at     time.Time
}

// certCache keeps certificate probe answers, so a page view (by anyone
// who can see the app) probes at most a few hosts, each at most every 10
// minutes.
type certCache struct {
	mu sync.Mutex
	m  map[string]certEntry
}

func (c *certCache) get(host string, now time.Time) (bool, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[host]
	if !ok || now.Sub(e.at) >= certCacheFor {
		return false, false
	}
	return e.issued, true
}

func (c *certCache) put(host string, issued bool, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[string]certEntry{}
	}
	for h, e := range c.m { // keep it small: drop stale answers
		if now.Sub(e.at) >= certCacheFor {
			delete(c.m, h)
		}
	}
	c.m[host] = certEntry{issued: issued, at: now}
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
	// Cert is "issued", "waiting", or "" when not checked in this view.
	Cert string
}

// dnsRecord is what a new domain needs in DNS, and what a check found.
// It names no address: the record points at the workspace's own name.
type dnsRecord struct {
	Host     string
	Type     string // CNAME, or "ALIAS or ANAME" at a bare domain
	Name     string // the record's name: the host, or *.<base>
	Value    string // the workspace's own name the record points at
	Apex     bool   // a bare domain (example.org), which cannot have a CNAME
	TXTName  string // _hatchyard-verify.<host or base>
	TXTValue string // the team's token
	Verified bool   // the team already proved it owns the name
	Wildcard bool
	Checked  bool
	AOK      bool
	TXTOK    bool
	Problem  string
}

// domainsInfo is what the domains page and the stack settings draw.
type domainsInfo struct {
	Hosts    []domainRow // served now or waiting for a deploy
	Removing []domainRow // removed from the app, still served until a deploy
	// IPHidden says the app answers at names made from the server's IP,
	// which no page lists; OpenPath, when set, is the console's route that
	// opens the app there.
	IPHidden bool
	OpenPath string
	Record   *dnsRecord
	Host     string // the add form's value
	CanEdit  bool
	Max      int
	// BaseVerified, on the settings, says the base domain is in use.
	BaseVerified bool
	// NoName says the workspace's only name is made from its IP, so it
	// cannot take custom domains yet.
	NoName bool
}

// noNameLine is what a workspace without a name of its own shows where
// custom domains would be.
const noNameLine = "Custom domains are available once this workspace has its own name."

// verifyName is the TXT record that proves a team owns name.
func verifyName(name string) string { return "_hatchyard-verify." + name }

// apexDomain says whether host is a bare domain such as example.org, which
// cannot have a CNAME record.
func apexDomain(host string) bool { return strings.Count(host, ".") == 1 }

// appTarget is the name a custom domain of app a points at: the app's own
// name under the workspace's domain, or the domain itself.
func appTarget(a gateway.App, domain string) string {
	for _, h := range a.Hosts {
		if strings.HasSuffix(h, "."+domain) && len(h) <= 253 && hostShownRe.MatchString(h) && !ipBasedHost(h) {
			return h
		}
	}
	return domain
}

// cnameTarget is the workspace name a record points at: preferred when it
// resolves only to the workspace's addresses, else the gateway's own name,
// which always does. "" when the workspace has no name of its own.
func (s *Server) cnameTarget(ctx context.Context, in *Install, preferred string, server []netip.Addr) string {
	u, err := url.Parse(in.URL)
	if err != nil || ipBasedHost(u.Hostname()) {
		return ""
	}
	if addrs, err := s.lookup(ctx, preferred); err == nil && len(addrs) > 0 {
		ok := true
		for _, a := range addrs {
			ok = ok && slices.Contains(server, a)
		}
		if ok {
			return preferred
		}
	}
	return strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
}

// recordFor is what pointing name at the stack takes: a CNAME record to
// the workspace's own name (preferred, when it resolves there), with the
// team's TXT proof for host, or nil when the workspace has no name of its
// own or the console does not know its public address.
func (s *Server) recordFor(ctx context.Context, in *Install, teamID int64, host, name, preferred string) *dnsRecord {
	if _, ipBased := stackDomainOf(in.URL); ipBased {
		return nil
	}
	server := s.stackAddrs(ctx, in)
	if len(server) == 0 {
		return nil
	}
	rec := &dnsRecord{Host: host, Name: name, Type: "CNAME", Wildcard: strings.HasPrefix(name, "*.")}
	if rec.Value = s.cnameTarget(ctx, in, preferred, server); rec.Value == "" {
		return nil
	}
	if !rec.Wildcard && apexDomain(host) {
		rec.Type, rec.Apex = "ALIAS or ANAME", true
	}
	tok, err := s.store.TeamDomainToken(teamID, s.now())
	if err != nil {
		panic(err)
	}
	rec.TXTName, rec.TXTValue = verifyName(host), tok
	if rec.Verified, err = s.store.DomainVerified(teamID, host); err != nil {
		panic(err)
	}
	return rec
}

// canonicalName is where name's CNAME chain ends, lower-case and without
// the trailing dot, with a timeout. Tests replace it (Server.lookupCNAME).
func (s *Server) canonicalName(ctx context.Context, name string) (string, error) {
	var cn string
	var err error
	if s.lookupCNAME != nil {
		cn, err = s.lookupCNAME(ctx, name)
	} else {
		ctx, cancel := context.WithTimeout(ctx, dnsTimeout)
		defer cancel()
		res := s.resolver
		if res == nil {
			res = net.DefaultResolver
		}
		cn, err = res.LookupCNAME(ctx, name)
	}
	return strings.ToLower(strings.TrimSuffix(cn, ".")), err
}

// lookupTXTRecords reads a name's TXT records, with a timeout. Tests
// replace it (Server.lookupTXT).
func (s *Server) lookupTXTRecords(ctx context.Context, name string) ([]string, error) {
	if s.lookupTXT != nil {
		return s.lookupTXT(ctx, name)
	}
	ctx, cancel := context.WithTimeout(ctx, dnsTimeout)
	defer cancel()
	res := s.resolver
	if res == nil {
		res = net.DefaultResolver
	}
	return res.LookupTXT(ctx, name)
}

// pointsHere looks name up and says whether it reaches this workspace:
// its CNAME chain ends at the record's target or another name under the
// workspace's domain, or every address it has is the server's (an ALIAS
// record, or a chain through some other name). Let's Encrypt may use any
// address, so one elsewhere (an old AAAA record, say) is a mismatch. The
// addresses are compared here and never shown.
func (s *Server) pointsHere(ctx context.Context, in *Install, name, target string) (ok, resolved bool) {
	addrs, err := s.lookup(ctx, name)
	if err != nil || len(addrs) == 0 {
		return false, false
	}
	domain, ipBased := stackDomainOf(in.URL)
	if cn, err := s.canonicalName(ctx, name); err == nil && cn != name && !ipBased && domain != "" &&
		(cn == target || cn == domain || strings.HasSuffix(cn, "."+domain)) {
		return true, true
	}
	server := s.stackAddrs(ctx, in)
	if len(server) == 0 {
		return false, true
	}
	for _, a := range addrs {
		if !slices.Contains(server, a) {
			return false, true
		}
	}
	return true, true
}

// checkDNS checks a record: the name (or for a wildcard, a random name
// under it) points only at the server, and the team's TXT proof is there,
// unless the team proved the name before.
func (s *Server) checkDNS(ctx context.Context, in *Install, rec *dnsRecord) bool {
	rec.Checked = true
	probe := rec.Host
	if rec.Wildcard {
		b := make([]byte, 6)
		rand.Read(b)
		probe = "hy" + hex.EncodeToString(b) + "." + rec.Host
	}
	ok, resolved := s.pointsHere(ctx, in, probe, rec.Value)
	rec.AOK = ok
	rec.TXTOK = rec.Verified
	if !rec.TXTOK {
		txts, _ := s.lookupTXTRecords(ctx, rec.TXTName)
		for _, t := range txts {
			if strings.TrimSpace(t) == rec.TXTValue {
				rec.TXTOK = true
			}
		}
	}
	var problems []string
	switch {
	case !resolved && rec.Wildcard:
		problems = append(problems, "Names under "+rec.Host+" do not resolve yet: create the wildcard record "+rec.Name+".")
	case !resolved:
		problems = append(problems, rec.Host+" does not resolve yet: create its "+rec.Type+" record pointing at "+rec.Value+".")
	case !ok:
		problems = append(problems, rec.Name+" points somewhere else. Point it at "+rec.Value+" with a "+rec.Type+" record, and remove any A or AAAA record for it.")
	}
	if !rec.TXTOK {
		problems = append(problems, "The TXT record "+rec.TXTName+" with your team's token is not there yet; it proves the name is yours.")
	}
	if len(problems) > 0 {
		rec.Problem = strings.Join(problems, " ") + " A new record usually works within minutes, but some DNS providers take up to an hour, and an old answer can stay cached for a while. Nothing was changed."
	}
	return rec.AOK && rec.TXTOK
}

func (s *Server) appDomainsPage(w http.ResponseWriter, r *http.Request, in *Install) {
	c, a, ok := s.loadApp(w, r, in)
	if !ok {
		return
	}
	s.renderDomains(w, r, in, c, a, http.StatusOK, "", "", nil, "")
}

// renderDomains draws an app's domains: every host it has, with the
// certificate's state for those it serves now, the ones being removed, and
// for a member who may change the app, the add form and the records a new
// domain needs.
func (s *Server) renderDomains(w http.ResponseWriter, r *http.Request, in *Install, c *client.Client, a gateway.App, status int, errMsg, notice string, rec *dnsRecord, typed string) {
	st := stateOf(r)
	row := rowOf(*in)
	ar := s.appRowOf(r, in, a)
	info := &domainsInfo{CanEdit: s.canDeploy(r) && ar.Ours, Record: rec, Host: typed, Max: recipes.MaxExtraHosts}
	if _, ipBased := stackDomainOf(in.URL); ipBased {
		info.NoName = true
	}
	if !info.CanEdit || info.NoName {
		info.Record = nil // the token is only for those who can add a domain
	}
	for _, h := range a.Hosts {
		if len(h) > 253 || !hostShownRe.MatchString(h) {
			continue
		}
		if ipBasedHost(h) {
			info.IPHidden = true
			continue
		}
		d := domainRow{Host: h, URL: "https://" + h, Own: slices.Contains(a.ExtraHosts, h), Live: true}
		if !d.Own {
			// Served, not on the record, and last taken off by the console:
			// a removal whose deploy has not happened (or failed).
			last, err := s.store.LastDomainChange(in.InstallID, h)
			if err != nil {
				panic(err)
			}
			if last == "remove" {
				info.Removing = append(info.Removing, d)
				continue
			}
		}
		info.Hosts = append(info.Hosts, d)
	}
	for _, h := range a.ExtraHosts {
		if len(h) > 253 || !hostShownRe.MatchString(h) || slices.Contains(a.Hosts, h) || ipBasedHost(h) {
			continue
		}
		info.Hosts = append(info.Hosts, domainRow{Host: h, URL: "https://" + h, Own: true})
	}
	if info.IPHidden && appOpenable(a) {
		info.OpenPath = appOpenPath(in.ID, a.ID)
	}
	// Certificates: cached answers first, then a few probes at once.
	now := s.now()
	ctx, cancel := context.WithTimeout(r.Context(), probeTimeout+time.Second)
	defer cancel()
	var wg sync.WaitGroup
	probes := 0
	for i := range info.Hosts {
		d := &info.Hosts[i]
		if !d.Live {
			continue
		}
		if issued, ok := s.certs.get(d.Host, now); ok {
			d.Cert = certWord(issued)
			continue
		}
		if probes >= maxProbesPerView {
			continue
		}
		probes++
		wg.Add(1)
		go func(d *domainRow) {
			defer wg.Done()
			issued := s.certIssued(ctx, d.Host)
			s.certs.put(d.Host, issued, now)
			d.Cert = certWord(issued)
		}(d)
	}
	wg.Wait()
	p := page{Title: "Domains of " + ar.Name, Account: st.account, CSRF: st.session.CSRF, Install: &row, App: &ar, Error: errMsg, Notice: notice,
		CanDeploy: info.CanEdit, Domains: info, TeamAdmin: s.canAdmin(r)}
	s.render(w, status, "app_domains", p)
}

func certWord(issued bool) string {
	if issued {
		return "issued"
	}
	return "waiting"
}

// appDomains adds a domain (action add: check the name and show the
// records to create; action check: look them up and, once the name points
// at the server and the team's TXT proof is there, keep it on the app and
// deploy), removes one (action remove), or deploys again to finish a
// removal (action retry).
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
		if _, ipBased := stackDomainOf(in.URL); ipBased {
			again(http.StatusConflict, noNameLine+" Nothing was changed.", nil)
			return
		}
	case "remove":
		if !slices.Contains(a.ExtraHosts, host) {
			again(http.StatusBadRequest, "That is not a domain of this app's own. Nothing was changed.", nil)
			return
		}
		if msg := s.domainLimit(in, host, false); msg != "" {
			again(http.StatusTooManyRequests, msg, nil)
			return
		}
		rest := slices.DeleteFunc(slices.Clone(a.ExtraHosts), func(h string) bool { return h == host })
		s.setDomains(ctx, w, r, in, c, a, rest, host, "remove", host+" is removed from "+a.Name+".")
		return
	case "retry":
		last, err := s.store.LastDomainChange(in.InstallID, host)
		if err != nil {
			panic(err)
		}
		if last != "remove" || slices.Contains(a.ExtraHosts, host) || !slices.Contains(a.Hosts, host) {
			again(http.StatusBadRequest, "That domain is not being removed. Nothing was changed.", nil)
			return
		}
		s.redeploy(ctx, w, r, in, c, a, host+" is being removed from "+a.Name+".")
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
		_, msg := s.appGatewayProblem(r, in, err)
		again(http.StatusBadGateway, msg+" Nothing was changed.", nil)
		return
	}
	if bad := s.checkDomain(host, in, apps); bad != "" {
		again(http.StatusBadRequest, bad+" Nothing was changed.", nil)
		return
	}
	if msg := s.domainLimit(in, host, true); msg != "" {
		again(http.StatusTooManyRequests, msg, nil)
		return
	}
	domain, _ := stackDomainOf(in.URL)
	rec := s.recordFor(ctx, in, st.member.TeamID, host, host, appTarget(a, domain))
	if rec == nil {
		again(http.StatusConflict, "The console does not know this workspace's public address, so it cannot say which record to create or check it. A domain needs a workspace with a public address, reachable on ports 80 and 443. Nothing was changed.", nil)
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
	if err := s.store.SetDomainVerified(st.member.TeamID, host, "host", s.now()); err != nil {
		panic(err)
	}
	s.setDomains(ctx, w, r, in, c, a, append(slices.Clone(a.ExtraHosts), host), host, "add",
		host+" is yours, points at this workspace and is added to "+a.Name+".")
}

// setDomains stores the app's domains of its own on the stack, notes the
// change (for the limits, and a removal's state), and when the app is on
// the server, deploys it again so its Ingresses follow.
func (s *Server) setDomains(ctx context.Context, w http.ResponseWriter, r *http.Request, in *Install, c *client.Client, a gateway.App, hosts []string, host, change, done string) {
	ch := s.domainChangeOf(r, in, c, a)
	ch.Hosts, ch.Host, ch.Change = hosts, host, change
	a, queued, err := s.applyDomainChange(ctx, ch)
	if err == nil && installAction(a) == "add" {
		s.renderDomains(w, r, in, c, a, http.StatusOK, "", done+" It is used when the app is installed.", nil, "")
		return
	}
	s.renderDomainDeploy(w, r, in, c, a, queued, err, done)
}

// redeploy sends the app's values and queues an upgrade, so its Ingresses
// follow its domains.
func (s *Server) redeploy(ctx context.Context, w http.ResponseWriter, r *http.Request, in *Install, c *client.Client, a gateway.App, done string) {
	queued, err := s.redeployFor(ctx, s.domainChangeOf(r, in, c, a), a)
	s.renderDomainDeploy(w, r, in, c, a, queued, err, done)
}

// domainChangeOf is a change to app a by the person of the request; the
// caller fills in the hosts.
func (s *Server) domainChangeOf(r *http.Request, in *Install, c *client.Client, a gateway.App) domainChange {
	st := stateOf(r)
	return domainChange{TeamID: st.member.TeamID, AccountID: st.account.ID, Email: st.account.Email, In: in, C: c, App: a}
}

// renderDomainDeploy draws the domains page after applyDomainChange or
// redeployFor.
func (s *Server) renderDomainDeploy(w http.ResponseWriter, r *http.Request, in *Install, c *client.Client, a gateway.App, queued bool, err error, done string) {
	var step *domainStepError
	switch {
	case errors.As(err, &step) && step.Step == "save":
		status, msg, ok := appStoppedProblem(step.Err, a.Name)
		if !ok {
			status, msg = s.appGatewayProblem(r, in, step.Err)
		}
		s.renderDomains(w, r, in, c, a, status, msg+" Nothing was changed.", "", nil, "")
	case errors.As(err, &step) && step.Step == "push":
		status, msg := s.pushCurrentProblem(r, in, a, step.Done, step.Missing, step.Err)
		s.renderDomains(w, r, in, c, a, status, "The domains are saved, but the app was not deployed again: "+msg+" Use Retry, or Upgrade on the app's page.", "", nil, "")
	case errors.As(err, &step):
		_, msg := s.appGatewayProblem(r, in, step.Err)
		s.renderDomains(w, r, in, c, a, http.StatusBadGateway, "The domains are saved, but the deploy was not queued. "+msg+" Use Retry, or Upgrade on the app's page.", "", nil, "")
	case err != nil:
		// Not a step of the change: nothing names it, so the page says
		// only that the workspace did not answer as expected.
		s.logFrom(r.Context()).Warn("a domain change failed outside its steps", "install_id", in.ID, "err", errText(err))
		s.renderDomains(w, r, in, c, a, http.StatusBadGateway, gatewayReadProblem(err), "", nil, "")
	case !queued:
		// Stopped: the gateway keeps the deploy for when it starts.
		s.renderDomains(w, r, in, c, a, http.StatusOK, "", appStoppedSavedText(a.Name), nil, "")
	default:
		s.renderDomains(w, r, in, c, a, http.StatusOK, "", done+" The app is deployed again to follow; a new name's certificate follows within a few minutes.", nil, "")
	}
}

// domainChange is a change to an app's domains of its own, by a person
// of a team, with or without a page request.
type domainChange struct {
	TeamID, AccountID int64
	Email             string
	In                *Install
	C                 *client.Client
	App               gateway.App
	// Hosts is the app's new list; Host the one added or removed, and
	// Change "add" or "remove".
	Hosts        []string
	Host, Change string
}

// domainStepError is a domain change that stopped at a step: "save"
// (nothing changed), "push" or "queue" (the hosts are saved, the app was
// not deployed again). Missing and Done are the push's, as pushCurrentFor
// returns them.
type domainStepError struct {
	Step          string
	Err           error
	Missing, Done []string
}

func (e *domainStepError) Error() string {
	if e.Err == nil {
		return "domain change " + e.Step + ": nothing usable for " + strings.Join(e.Missing, ", ")
	}
	return "domain change " + e.Step + ": " + e.Err.Error()
}

func (e *domainStepError) Unwrap() error { return e.Err }

// applyDomainChange stores the app's domains of its own on the stack,
// notes the change (for the limits, and a removal's state), and when the
// app is on the server, deploys it again so its Ingresses follow. It
// returns the app as the stack now has it, and whether a deploy was
// queued: a stopped app's deploy is kept by the gateway for when it
// starts, and an app not yet installed takes its hosts when it is.
func (s *Server) applyDomainChange(ctx context.Context, ch domainChange) (gateway.App, bool, error) {
	a := ch.App
	updated, err := ch.C.SetAppExtraHosts(ctx, a.ID, ch.Hosts)
	if err != nil {
		return a, false, &domainStepError{Step: "save", Err: err}
	}
	if updated.ID == a.ID {
		a = updated
	} else {
		a.ExtraHosts = ch.Hosts
	}
	if err := s.store.RecordDomainChange(ch.In.InstallID, ch.Host, ch.Change, s.now()); err != nil {
		panic(err)
	}
	if ch.Change == "remove" {
		// Adding it back means proving it again.
		if err := s.store.ForgetDomainVerified(ch.TeamID, ch.Host); err != nil {
			panic(err)
		}
		s.recheckDoorRedirects(ctx, ch.TeamID, "")
	}
	s.audit(ch.AccountID, "domain_"+ch.Change, "stack "+ch.In.InstallID+" app "+a.ID+" host "+ch.Host)
	if installAction(a) == "add" {
		return a, false, nil
	}
	queued, err := s.redeployFor(ctx, ch, a)
	return a, queued, err
}

// redeployFor sends app a's values and queues an upgrade, so its
// Ingresses follow its domains. A stopped app is not queued (false) and
// not an error: the gateway keeps the deploy for when it starts.
func (s *Server) redeployFor(ctx context.Context, ch domainChange, a gateway.App) (bool, error) {
	if done, missing, err := s.pushCurrentFor(ctx, ch.TeamID, ch.In, ch.C, a); err != nil || len(missing) > 0 {
		return false, &domainStepError{Step: "push", Err: err, Missing: missing, Done: done}
	}
	if _, err := ch.C.QueueInstall(ctx, appInput("upgrade", a.ID, false, ch.Email)); err != nil {
		if appStoppedSaved(err) {
			return false, nil
		}
		return false, &domainStepError{Step: "queue", Err: err}
	}
	s.audit(ch.AccountID, "app_request_queued", "stack "+ch.In.InstallID+" app "+a.ID+" upgrade")
	return true, nil
}

// --- the stack's base domain ---

// installBaseDomain sets, checks or clears the stack's base domain. Only
// team admins may: it decides the names new apps get. A base domain is
// saved unverified; action check looks for the team's TXT proof at
// _hatchyard-verify.<base> and that *.<base> points at the server, and only
// then do new apps get names under it.
func (s *Server) installBaseDomain(w http.ResponseWriter, r *http.Request, in *Install) {
	if !s.canAdmin(r) {
		s.teamAdminRefused(w)
		return
	}
	st := stateOf(r)
	ctx, cancel := context.WithTimeout(r.Context(), 3*dnsTimeout)
	defer cancel()
	domain, ipBased := stackDomainOf(in.URL)
	if ipBased && (r.PostForm.Get("action") == "check" || cleanDomain(r.PostForm.Get("base")) != "") {
		s.renderInstallEdit(w, r, http.StatusConflict, in, noNameLine+" Nothing was changed.", in.Name)
		return
	}
	if r.PostForm.Get("action") == "check" {
		if in.BaseDomain == "" {
			s.renderInstallEdit(w, r, http.StatusBadRequest, in, "Save a base domain first. Nothing was changed.", in.Name)
			return
		}
		rec := s.recordFor(ctx, in, st.member.TeamID, in.BaseDomain, "*."+in.BaseDomain, domain)
		if rec == nil {
			s.renderInstallEdit(w, r, http.StatusConflict, in, "The console does not know this workspace's public address, so it cannot check the records. Nothing was changed.", in.Name)
			return
		}
		if !s.checkDNS(ctx, in, rec) {
			s.renderSettings(w, r, http.StatusOK, in, rec.Problem, "", in.Name, rec)
			return
		}
		if err := s.store.SetDomainVerified(st.member.TeamID, in.BaseDomain, "base", s.now()); err != nil {
			panic(err)
		}
		if err := s.store.SetInstallBaseDomain(st.member.TeamID, in.ID, in.BaseDomain, true); err != nil {
			panic(err)
		}
		in.BaseVerified = true
		s.audit(st.account.ID, "install_base_domain_verified", "install "+in.ID)
		s.renderInstallEditNotice(w, r, in, "The base domain is yours and points at this workspace. New apps also get <app>."+in.BaseDomain+".")
		return
	}
	base := cleanDomain(r.PostForm.Get("base"))
	if base != "" {
		if err := recipes.CheckExtraHost(base, platformDomain(in)); err != nil {
			s.renderInstallEdit(w, r, http.StatusBadRequest, in, sentence(err.Error())+" Nothing was changed.", in.Name)
			return
		}
		if u, err := url.Parse(s.publicURL); err == nil && strings.HasSuffix("."+strings.ToLower(u.Hostname()), "."+base) {
			s.renderInstallEdit(w, r, http.StatusBadRequest, in, "This console runs under "+base+", so it cannot be a workspace's base domain. Nothing was changed.", in.Name)
			return
		}
	}
	if base == in.BaseDomain {
		s.renderInstallEditNotice(w, r, in, "The base domain is unchanged.")
		return
	}
	if old := in.BaseDomain; old != "" {
		// Using it again means proving it again.
		if err := s.store.ForgetDomainVerified(st.member.TeamID, old); err != nil {
			panic(err)
		}
	}
	if err := s.store.SetInstallBaseDomain(st.member.TeamID, in.ID, base, false); errors.Is(err, ErrNotFound) {
		s.installNotFound(w)
		return
	} else if err != nil {
		panic(err)
	}
	in.BaseDomain, in.BaseVerified = base, false
	s.recheckDoorRedirects(r.Context(), st.member.TeamID, "")
	s.audit(st.account.ID, "install_base_domain", "install "+in.ID)
	notice := "The base domain is cleared. New apps get only the workspace's own names."
	if base != "" {
		notice = "The base domain is saved. Create the two records below and choose Check DNS; until both are there, new apps get no name under " + base + "."
	}
	s.renderInstallEditNotice(w, r, in, notice)
}
