package console

// The ACME DNS-01 endpoint for workspace wildcard certificates. Each
// server's Traefik gets one *.<slug>.<domain> certificate per workspace
// through lego's httpreq provider pointed at this console, which alone
// holds the DNS token for the whole zone (hatchyard upgrade --dns-provider
// console). So this endpoint writes nothing but the asking server's own
// challenge records.
//
// The workspace addresses a server holds: an ordered server, its order's
// address (workspace_slugs, not released); a server added by hand with
// sign-in on, the address of its own gateway, yard.<slug>.<domain>, when
// no order holds that address or held it within its hold, and it claimed
// it first (acme_linked_slugs, taken when it asks for its credential; no
// order or other install may take it then). An address under another
// domain is none.
//
// The server first takes its credential, with its door client (HTTP Basic
// gw-<n>:<secret>, form-encoded, as for /api/door/*):
//
//	POST /api/acme/credential?install=<n>
//	-> {"username": "acme-…", "password": "…", "endpoint": "https://<console>/api/acme", "zone": "<slug>.<domain>"}
//
// It is refused unless the server holds its own address now; zone is that
// address, the one domain the credential's certificate can be for. The
// answer is shown once (no-store) and replaces any earlier credential of
// that server at once. Turning sign-in off, or removing the server or its
// order, deletes the credential. Traefik's lego then runs with
// HTTPREQ_ENDPOINT=<endpoint>, HTTPREQ_USERNAME and HTTPREQ_PASSWORD (kept
// in a kube-system Secret), in httpreq's default mode, and calls
//
//	POST <endpoint>/present  {"fqdn": "_acme-challenge.<slug>.<domain>.", "value": "<43 base64url>"}
//	POST <endpoint>/cleanup  (the same body)
//
// with HTTP Basic username:password. lego takes any 2xx as success.
//
// present makes a TXT record (TTL 60) only for a workspace address the
// calling server holds now, at most acmeMaxValues values per name. cleanup
// deletes only a record present stored with that exact name and value for
// that server; an unknown pair is a success that deletes nothing. A sweep
// deletes stored records older than acmeRecordMaxAge. Each credential has
// acmeCallsPerHour calls an hour. The password and the values are never
// logged or audited.

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	// acmeCallsPerHour caps one credential's present and cleanup calls.
	// A certificate takes one of each per workspace.
	acmeCallsPerHour = 30
	// acmeRecordMaxAge is how long a challenge record may stay; the sweep
	// deletes older ones.
	acmeRecordMaxAge = time.Hour
	// acmeMaxValues is the most live values one challenge name may hold:
	// a wildcard and its base name can be asked for together.
	acmeMaxValues = 2
	// acmeTTL is the challenge records' TTL, in seconds.
	acmeTTL = 60
	// maxACMEBody bounds a present or cleanup body.
	maxACMEBody = 1 << 10
	// acmeChallengeLabel starts every challenge name.
	acmeChallengeLabel = "_acme-challenge"
)

var (
	// acmeChallengeName is the only shape of record name present makes,
	// relative to the zone: _acme-challenge.<slug>. It is apart from
	// dnsRecordName, which stays as tight as it was.
	acmeChallengeName = regexp.MustCompile(`^_acme-challenge\.[a-z][a-z0-9-]{1,30}[a-z0-9]$`)
	// acmeValueRE is a DNS-01 value: the unpadded base64url SHA-256 of a
	// key authorization.
	acmeValueRE = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
	// acmeDummyHash is compared with when the username names no
	// credential, so an unknown user costs what a wrong password does.
	acmeDummyHash = hashToken("no ACME credential has this name")
)

const (
	acmeNamesOff = "workspace names are off on this console"
	acmeBadAuth  = "the ACME username or password is wrong"
	acmeTryLater = "the console could not answer; try again in a minute"
	acmeNotYours = "this server may only answer challenges for its own workspace addresses"
	acmeBadName  = "fqdn must be exactly _acme-challenge.<workspace address>.<workspace domain>. with the final dot"
	acmeBadValue = "value must be exactly 43 base64url characters"
	acmeBadBody  = `the body must be JSON {"fqdn": "...", "value": "..."} and at most 1 KiB`
	acmeTooMany  = "this name already has two challenge values; clean one up first"
	// acmeNoAddress takes the workspace domain.
	acmeNoAddress = "this server's address is not a workspace address under %s, so the console cannot answer its certificate challenges; use a DNS token of your own instead (--dns-provider digitalocean)"
	// acmeAddressTaken takes the address.
	acmeAddressTaken = "the workspace address %s already belongs to another server or order, so the console cannot answer this server's certificate challenges; move this server to an address of its own, or use a DNS token of your own (--dns-provider digitalocean)"
	// acmeNotHeld takes the workspace domain.
	acmeNotHeld = "this server does not hold a workspace address under %s now (its address was released, or never given), so the console cannot answer its certificate challenges; use a DNS token of your own (--dns-provider digitalocean), or turn wildcard certificates off"
)

// acmeCredentialAPI is POST /api/acme/credential?install=<n>: a fresh
// ACME credential for the calling server, which must be the server's own
// door client (doorCaller).
func (s *Server) acmeCredentialAPI(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	names := s.liveNames()
	if names == nil {
		writeDoorError(w, http.StatusNotFound, acmeNamesOff)
		return
	}
	d, ok := s.doorCaller(w, r)
	if !ok {
		return
	}
	// The server's own workspace address: its order's, or for one added by
	// hand its gateway's, claimed now. It must hold it, and the answer
	// names it, so the server can check its own domain is that zone.
	slug, status, msg, err := s.acmeOwnSlug(&d.Install, d.InstallRow, names.Domain)
	if err != nil {
		s.log.ErrorContext(r.Context(), "an ACME credential could not be made", "err", err)
		writeDoorError(w, http.StatusInternalServerError, acmeTryLater)
		return
	}
	if status != 0 {
		writeDoorError(w, status, msg)
		return
	}
	var u [16]byte
	var p [32]byte
	if _, err := rand.Read(u[:]); err != nil {
		panic(err)
	}
	if _, err := rand.Read(p[:]); err != nil {
		panic(err)
	}
	username := "acme-" + hex.EncodeToString(u[:])
	password := base64.RawURLEncoding.EncodeToString(p[:])
	if err := s.store.putACMECredential(d.InstallRow, username, hashToken(password), s.now()); err != nil {
		s.log.ErrorContext(r.Context(), "an ACME credential could not be saved", "err", err)
		writeDoorError(w, http.StatusInternalServerError, acmeTryLater)
		return
	}
	s.audit(0, "acme_credential", "install "+d.InstallRow+": a new ACME credential replaced any earlier one")
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(struct {
		Username string `json:"username"`
		Password string `json:"password"`
		Endpoint string `json:"endpoint"`
		Zone     string `json:"zone"`
	}{username, password, strings.TrimRight(s.publicURL, "/") + "/api/acme", slug + "." + names.Domain})
}

// acmeOwnSlug is the workspace address the server of install row row
// holds now, which its credential is for. A server added by hand claims
// its gateway's address here. A refusal is a status and its sentence.
func (s *Server) acmeOwnSlug(in *Install, row, domain string) (slug string, status int, msg string, err error) {
	order, err := s.store.acmeOrderOfInstall(row)
	switch {
	case err == nil:
		if slug, err = s.store.orderSlug(order); err != nil {
			return "", 0, "", err
		}
	case errors.Is(err, ErrNotFound):
		if slug = acmeLinkedSlug(in, domain); slug == "" || s.acmeConsoleName(slug, domain) {
			return "", http.StatusNotFound, fmt.Sprintf(acmeNoAddress, domain), nil
		}
		ok, err := s.store.claimLinkedSlug(slug, row, s.now())
		if err != nil {
			return "", 0, "", err
		}
		if !ok {
			return "", http.StatusConflict, fmt.Sprintf(acmeAddressTaken, slug+"."+domain), nil
		}
	default:
		return "", 0, "", err
	}
	holds := false
	if slug != "" {
		if holds, err = s.acmeHolds(row, slug, domain); err != nil {
			return "", 0, "", err
		}
	}
	if !holds {
		return "", http.StatusForbidden, fmt.Sprintf(acmeNotHeld, domain), nil
	}
	return slug, 0, "", nil
}

// acmeCaller authenticates a present or cleanup call with HTTP Basic, or
// answers the refusal and reports false. Every refusal of a credential is
// the same 401, and is counted against the address as at the token
// endpoint. A known credential then takes one of its calls this hour.
func (s *Server) acmeCaller(w http.ResponseWriter, r *http.Request) (string, bool) {
	w.Header().Set("Cache-Control", "no-store")
	if s.liveNames() == nil {
		writeDoorError(w, http.StatusNotFound, acmeNamesOff)
		return "", false
	}
	ip, at := clientIP(r, s.proxyHops), s.now()
	reserved := s.tokenFails.reserve(ip, at)
	row, err := s.acmeAuthenticate(r)
	if reserved && !errors.Is(err, errClientAuth) {
		s.tokenFails.release(ip, at)
	}
	switch {
	case errors.Is(err, errClientAuth) && !reserved:
		w.Header().Set("Retry-After", "60")
		writeDoorError(w, http.StatusTooManyRequests, "too many failed sign-ins from this address; try again in a minute")
		return "", false
	case errors.Is(err, errClientAuth):
		w.Header().Set("WWW-Authenticate", `Basic realm="hatchyard-acme"`)
		writeDoorError(w, http.StatusUnauthorized, acmeBadAuth)
		return "", false
	case err != nil:
		s.log.ErrorContext(r.Context(), "an ACME call could not be answered", "err", err)
		writeDoorError(w, http.StatusInternalServerError, acmeTryLater)
		return "", false
	}
	if wait, ok := s.acmeCalls.takeOrWait(row, at); !ok {
		w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
		writeDoorError(w, http.StatusTooManyRequests, "too many ACME calls from this server; try again later")
		return "", false
	}
	return row, true
}

// acmeAuthenticate is the install row of the request's ACME credential, or
// errClientAuth. The password's hash is compared in constant time, with a
// dummy hash for an unknown user.
func (s *Server) acmeAuthenticate(r *http.Request) (string, error) {
	user, pass, ok := r.BasicAuth()
	if !ok {
		return "", errClientAuth
	}
	row, stored, err := s.store.acmeCredential(user)
	if errors.Is(err, ErrNotFound) {
		s.compareSecret(hashToken(pass), acmeDummyHash)
		return "", errClientAuth
	}
	if err != nil {
		return "", err
	}
	if !s.compareSecret(hashToken(pass), stored) {
		return "", errClientAuth
	}
	return row, nil
}

// acmeRequest reads a present or cleanup body and checks it: the value's
// shape, then that the name is _acme-challenge.<slug>.<domain>. for an
// address the server of install row row holds. It answers the refusal and
// reports false.
func (s *Server) acmeRequest(w http.ResponseWriter, r *http.Request, row string) (acmeChallenge, bool) {
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		writeDoorError(w, http.StatusBadRequest, acmeBadBody)
		return acmeChallenge{}, false
	}
	var in struct {
		FQDN  string `json:"fqdn"`
		Value string `json:"value"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxACMEBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		writeDoorError(w, http.StatusBadRequest, acmeBadBody)
		return acmeChallenge{}, false
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		writeDoorError(w, http.StatusBadRequest, acmeBadBody)
		return acmeChallenge{}, false
	}
	if !acmeValueRE.MatchString(in.Value) {
		writeDoorError(w, http.StatusBadRequest, acmeBadValue)
		return acmeChallenge{}, false
	}
	names := s.liveNames()
	if names == nil {
		writeDoorError(w, http.StatusNotFound, acmeNamesOff)
		return acmeChallenge{}, false
	}
	slug, ok := acmeSlugOf(in.FQDN, names.Domain)
	if !ok {
		writeDoorError(w, http.StatusBadRequest, acmeBadName)
		return acmeChallenge{}, false
	}
	holds, err := s.acmeHolds(row, slug, names.Domain)
	if err != nil {
		s.log.ErrorContext(r.Context(), "an ACME call's name could not be checked", "err", err)
		writeDoorError(w, http.StatusInternalServerError, acmeTryLater)
		return acmeChallenge{}, false
	}
	if !holds {
		s.log.WarnContext(r.Context(), "an ACME credential asked for a name that is not its server's; it was refused",
			"install_row", row, "name", capLen(in.FQDN, 300))
		writeDoorError(w, http.StatusForbidden, acmeNotYours)
		return acmeChallenge{}, false
	}
	return acmeChallenge{InstallRow: row, Domain: names.Domain, Name: acmeChallengeLabel + "." + slug, Value: in.Value}, true
}

// acmeSlugOf is the slug of fqdn when fqdn is exactly
// _acme-challenge.<slug>.<domain>. with slug one valid, unreserved label.
// The zone apex, wildcards, extra labels, upper case and anything after
// the final dot never are. A reserved slug passes here; acmeHolds
// refuses it.
func acmeSlugOf(fqdn, domain string) (string, bool) {
	rest, ok := strings.CutSuffix(fqdn, "."+domain+".")
	if !ok || domain == "" || !acmeChallengeName.MatchString(rest) {
		return "", false
	}
	return strings.TrimPrefix(rest, acmeChallengeLabel+"."), true
}

// acmeHolds says whether the server of install row row holds the
// workspace address slug under domain now (see the top of this file).
// <slug>.<domain> being one of the console's own names, or a reserved
// slug, never does.
func (s *Server) acmeHolds(row, slug, domain string) (bool, error) {
	if s.acmeConsoleName(slug, domain) {
		return false, nil
	}
	order, err := s.store.acmeOrderOfInstall(row)
	switch {
	case err == nil:
		orders, err := s.store.acmeMachineOrders(order)
		if err != nil {
			return false, err
		}
		owner, err := s.store.acmeSlugOwner(slug, orders)
		return owner != "", err
	case !errors.Is(err, ErrNotFound):
		return false, err
	}
	// Added by hand: its gateway's own address, which no order may hold
	// or have held while the address is kept from reuse.
	in, err := s.store.installByRow(row)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if acmeLinkedSlug(&in, domain) != slug {
		return false, nil
	}
	claimed, err := s.store.acmeSlugClaimed(slug)
	if err != nil || claimed {
		return false, err
	}
	holder, err := s.store.linkedSlugHolder(slug)
	return err == nil && holder == row, err
}

// acmeConsoleName says whether slug is reserved, or <slug>.<domain> is
// (under) one of the console's own names: never a server's.
func (s *Server) acmeConsoleName(slug, domain string) bool {
	if reserved[slug] {
		return true
	}
	host := slug + "." + domain
	if u, err := url.Parse(s.publicURL); err == nil {
		if h := strings.ToLower(u.Hostname()); h == host || strings.HasSuffix(h, "."+host) {
			return true
		}
	}
	return false
}

// acmeLinkedSlug is the workspace address of in, a server added by hand:
// the slug of its gateway address https://yard.<slug>.<domain>, when that
// is one valid label directly under the workspace domain; else "".
func acmeLinkedSlug(in *Install, domain string) string {
	u, err := url.Parse(in.URL)
	if err != nil || u.Scheme != "https" || domain == "" {
		return ""
	}
	stack, ipBased := stackDomainOf(in.URL)
	if ipBased || !strings.HasPrefix(strings.ToLower(u.Hostname()), "yard.") {
		return ""
	}
	slug, ok := strings.CutSuffix(stack, "."+domain)
	if !ok || !acmeChallengeName.MatchString(acmeChallengeLabel+"."+slug) {
		return ""
	}
	return slug
}

// acmePresentAPI is POST /api/acme/present.
func (s *Server) acmePresentAPI(w http.ResponseWriter, r *http.Request) {
	row, ok := s.acmeCaller(w, r)
	if !ok {
		return
	}
	c, ok := s.acmeRequest(w, r, row)
	if !ok {
		return
	}
	s.acmeMu.Lock()
	defer s.acmeMu.Unlock()
	held, err := s.store.acmeChallengesNamed(c.Domain, c.Name)
	if err != nil {
		s.log.ErrorContext(r.Context(), "the ACME challenge records could not be read", "err", err)
		writeDoorError(w, http.StatusInternalServerError, acmeTryLater)
		return
	}
	for _, h := range held {
		if h.Value == c.Value && h.InstallRow == c.InstallRow {
			writeACMEOK(w)
			return
		}
	}
	if len(held) >= acmeMaxValues {
		writeDoorError(w, http.StatusConflict, acmeTooMany)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), doTimeout)
	defer cancel()
	names := s.liveNames()
	if names == nil {
		writeDoorError(w, http.StatusNotFound, acmeNamesOff)
		return
	}
	id, err := names.DNS.CreateRecord(ctx, c.Domain, DNSRecord{Type: "TXT", Name: c.Name, Data: c.Value, TTL: acmeTTL})
	if err != nil {
		s.log.ErrorContext(r.Context(), "an ACME challenge record could not be made", "install_row", c.InstallRow, "name", c.Name, "err", err)
		writeDoorError(w, http.StatusBadGateway, "the challenge record could not be made; try again in a minute")
		return
	}
	c.RecordID = id
	if err := s.store.addACMEChallenge(c, s.now()); err != nil {
		s.log.ErrorContext(r.Context(), "an ACME challenge record could not be stored; deleting it", "install_row", c.InstallRow, "name", c.Name, "err", err)
		if derr := names.DNS.DeleteRecord(ctx, c.Domain, id); derr != nil {
			s.log.ErrorContext(r.Context(), "an unstored ACME challenge record could not be deleted", "record_id", id, "err", derr)
		}
		writeDoorError(w, http.StatusInternalServerError, acmeTryLater)
		return
	}
	s.audit(0, "acme_present", "install "+c.InstallRow+": "+c.Name+"."+c.Domain)
	s.log.InfoContext(r.Context(), "made an ACME challenge record", "install_row", c.InstallRow, "name", c.Name)
	writeACMEOK(w)
}

// acmeCleanupAPI is POST /api/acme/cleanup.
func (s *Server) acmeCleanupAPI(w http.ResponseWriter, r *http.Request) {
	row, ok := s.acmeCaller(w, r)
	if !ok {
		return
	}
	c, ok := s.acmeRequest(w, r, row)
	if !ok {
		return
	}
	s.acmeMu.Lock()
	defer s.acmeMu.Unlock()
	held, err := s.store.acmeChallengesNamed(c.Domain, c.Name)
	if err != nil {
		s.log.ErrorContext(r.Context(), "the ACME challenge records could not be read", "err", err)
		writeDoorError(w, http.StatusInternalServerError, acmeTryLater)
		return
	}
	for _, h := range held {
		if h.Value != c.Value || h.InstallRow != c.InstallRow {
			continue
		}
		if err := s.dropACMEChallenge(r.Context(), h); err != nil {
			s.log.ErrorContext(r.Context(), "an ACME challenge record could not be deleted", "install_row", h.InstallRow, "name", h.Name, "err", err)
			writeDoorError(w, http.StatusBadGateway, "the challenge record could not be deleted; the console deletes it within the hour")
			return
		}
		s.audit(0, "acme_cleanup", "install "+h.InstallRow+": "+h.Name+"."+h.Domain)
		s.log.InfoContext(r.Context(), "deleted an ACME challenge record", "install_row", h.InstallRow, "name", h.Name)
	}
	writeACMEOK(w)
}

// dropACMEChallenge deletes a stored challenge record by its stored id and
// domain, then forgets it.
func (s *Server) dropACMEChallenge(ctx context.Context, c acmeChallenge) error {
	names := s.liveNames()
	if names == nil {
		return errors.New("workspace names are off")
	}
	dctx, cancel := context.WithTimeout(ctx, doTimeout)
	defer cancel()
	if err := names.DNS.DeleteRecord(dctx, c.Domain, c.RecordID); err != nil {
		return err
	}
	return s.store.removeACMEChallenge(c.RecordID)
}

// sweepACMEChallenges deletes the challenge records stored more than
// acmeRecordMaxAge ago. A failure is logged and tried at the next sweep.
func (s *Server) sweepACMEChallenges(ctx context.Context) {
	if s.liveNames() == nil {
		return
	}
	s.acmeMu.Lock()
	defer s.acmeMu.Unlock()
	stale, err := s.store.staleACMEChallenges(s.now().Add(-acmeRecordMaxAge))
	if err != nil {
		s.log.ErrorContext(ctx, "sweep: the ACME challenge records could not be read", "err", err)
		return
	}
	for _, c := range stale {
		if err := s.dropACMEChallenge(ctx, c); err != nil {
			s.log.ErrorContext(ctx, "sweep: a stale ACME challenge record could not be deleted", "install_row", c.InstallRow, "name", c.Name, "err", err)
			continue
		}
		s.audit(0, "acme_cleanup", "install "+c.InstallRow+": "+c.Name+"."+c.Domain+" (older than an hour)")
		s.log.InfoContext(ctx, "sweep: deleted a stale ACME challenge record", "install_row", c.InstallRow, "name", c.Name)
	}
}

// writeACMEOK answers a present or cleanup that succeeded.
func writeACMEOK(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"ok":true}`+"\n")
}

// takeOrWait is take, and when refused, how long until key's oldest event
// leaves the window.
func (l *rateLimit) takeOrWait(key string, now time.Time) (time.Duration, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if ev := l.w.prune(key, now); len(ev) >= l.w.limit {
		return ev[0].Add(l.w.span).Sub(now), false
	}
	l.w.add(key, now)
	return 0, true
}
