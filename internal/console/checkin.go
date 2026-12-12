package console

// Check-ins: every server's installer agent tells the console where its
// gateway answers now, so a server moved with hatchyard move --domain is
// found again on its own, whether the console ordered it or a team added
// it by hand.
//
// The console gives each gateway a console link (PUT
// /api/admin/console-link, gateway/console_link.go): this console's
// check-in address and the install's row id. It is sent right after a
// workspace is added by hand and after an ordered server registers, and
// the link sweep sends it every linkSweepEvery to each gateway that
// answers without it. A gateway older than the link (404 on the route) is
// left alone.
//
// The agent POSTs a gateway.Checkin to CheckinPath, signed with the
// operator key. It has no session: the signature with the key the console
// keeps for the install is the only credential. An unknown install and a
// bad signature get the same answer. A good check-in records when it came
// and the release the agent runs. When it names another gateway address
// than the console has, that address is not taken on its word: it must be
// a name of its own under yard. (moveURL), and the gateway there must
// answer with the stored key and the same install id. Only then is the
// move recorded, as the move form would (recordMove), and audited as
// gateway_address_updated. Address changes are capped per install.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

const (
	// linkSweepEvery is how often the link sweep runs.
	linkSweepEvery = 10 * time.Minute
	// checkinFresh is how recent a check-in must be for the sweep to
	// leave its gateway's link alone: it works.
	checkinFresh = 15 * time.Minute
	// checkinSkew is how far a check-in's time may be from the console's.
	checkinSkew = 10 * time.Minute
	// checkinsPerWindow is how many check-ins one address may send in
	// checkinWindow: a server sends one every 5 minutes.
	checkinsPerWindow = 120
	checkinWindow     = 10 * time.Minute
	// addressTriesPerHour caps the address changes one install's
	// check-ins may try.
	addressTriesPerHour = 6
)

// checkinPath is the check-in route.
const checkinPath = gateway.CheckinPath

// checkinRefused is the one answer to a check-in that is not taken before
// its signature is checked: it never says whether the install exists.
const checkinRefused = "that is not a check-in this console takes"

// checkinVersionRe is a release name an agent may report.
var checkinVersionRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.+_-]{0,63}$`)

// checkinState is the check-ins' memory: the time of the last check-in
// taken per install (a body sent again is taken once), the caps, and
// linkMu, which runs one change of a gateway's link at a time.
type checkinState struct {
	mu       sync.Mutex
	lastAt   map[string]time.Time
	perAddr  *rateLimit
	addrTry  *rateLimit
	linkMu   sync.Mutex
	initOnce sync.Once
}

func (c *checkinState) init() {
	c.initOnce.Do(func() {
		c.lastAt = map[string]time.Time{}
		c.perAddr = newRateLimit(checkinsPerWindow, checkinWindow)
		c.addrTry = newRateLimit(addressTriesPerHour, time.Hour)
	})
}

// newer records at as install id's last check-in when it is later than
// the one before; false means this check-in was taken already.
func (c *checkinState) newer(id string, at time.Time) bool {
	c.init()
	c.mu.Lock()
	defer c.mu.Unlock()
	if last, ok := c.lastAt[id]; ok && !at.After(last) {
		return false
	}
	if len(c.lastAt) > 100000 {
		c.lastAt = map[string]time.Time{}
	}
	c.lastAt[id] = at
	return true
}

// --- the store ---

// installByRow is the install with row id, whatever its team.
func (s *Store) installByRow(id string) (Install, error) {
	return scanInstall(s.db.QueryRow(`SELECT `+installColumns+` FROM installs WHERE id = ?`, id))
}

// recordCheckin notes a good check-in on install row id: the row the
// check-in named and whose key signed it. Other rows of the same gateway
// see it through gatewayCheckin, by the gateway's address as well as its
// install id, so a gateway that only says another's install id is not
// taken for it.
func (s *Store) recordCheckin(id, version string, at time.Time) error {
	_, err := s.db.Exec(`UPDATE installs SET last_checkin_at = ?, checkin_version = ? WHERE id = ?`, ts(at), version, id)
	return err
}

// gatewayCheckin is the latest check-in of in's gateway: on any row with
// in's install id and address. row is the row that took it ("" when none
// has), whose readings (fleet_metrics.go) are the server's.
func (s *Store) gatewayCheckin(in Install) (at time.Time, version, row string, err error) {
	var when string
	err = s.db.QueryRow(`SELECT id, last_checkin_at, checkin_version FROM installs
		WHERE install_id = ? AND url = ? AND last_checkin_at IS NOT NULL ORDER BY last_checkin_at DESC, id LIMIT 1`,
		in.InstallID, in.URL).Scan(&row, &when, &version)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, "", "", nil
	}
	if err != nil {
		return time.Time{}, "", "", err
	}
	return parseTS(when), version, row, nil
}

// installCheckin is when install row id last checked in (zero: never) and
// the release it said it runs.
func (s *Store) installCheckin(id string) (time.Time, string, error) {
	var at *string
	var version string
	err := s.db.QueryRow(`SELECT last_checkin_at, checkin_version FROM installs WHERE id = ?`, id).Scan(&at, &version)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, "", ErrNotFound
	}
	if err != nil || at == nil {
		return time.Time{}, version, err
	}
	return parseTS(*at), version, nil
}

// serverCheckin is gatewayCheckin for install row id: when its server
// last checked in and the release it said it runs.
func (s *Store) serverCheckin(id string) (time.Time, string, error) {
	in, err := s.installByRow(id)
	if err != nil {
		return time.Time{}, "", err
	}
	at, version, _, err := s.gatewayCheckin(in)
	return at, version, err
}

// linkInstalls is every install whose server may answer: all but those of
// an order that is stopping, stopped or deleted.
func (s *Store) linkInstalls() ([]Install, error) {
	rows, err := s.db.Query(`SELECT `+installColumnsOf("i")+` FROM installs i
		WHERE NOT EXISTS (SELECT 1 FROM orders o WHERE o.install_row = i.id AND o.state IN (?, ?, ?)) ORDER BY i.id`,
		orderStopping, orderStopped, orderDeleted)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Install
	for rows.Next() {
		in, err := scanInstall(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, in)
	}
	return out, rows.Err()
}

// --- the link ---

// consoleLink is the link install in's gateway should have.
func (s *Server) consoleLink(in *Install) gateway.ConsoleLink {
	return gateway.ConsoleLink{CheckinURL: s.publicURL + gateway.CheckinPath, ConsoleInstall: in.ID}
}

// pushLink gives in's gateway this console's link for in, when it lacks
// it. A gateway older than the link is left alone. A link to another
// console is left alone too, unless takeOver (the console ordered the
// server); a link to another row of this console for the same gateway
// (another team added it too) is kept. The caller holds checkins.linkMu.
func (s *Server) pushLink(ctx context.Context, in *Install, takeOver bool) error {
	want := s.consoleLink(in)
	if gateway.CheckConsoleLink(want) != nil {
		// This console has no address a gateway takes (plain http).
		return nil
	}
	c, ok := s.installClient(in)
	if !ok {
		return errKeyUnopened
	}
	ctx, cancel := context.WithTimeout(ctx, gatewayTimeout)
	defer cancel()
	have, err := c.ConsoleLink(ctx)
	if client.StatusCode(err) == http.StatusNotFound {
		return nil
	}
	if err != nil {
		return err
	}
	switch {
	case have == want:
		return nil
	case have.CheckinURL == want.CheckinURL:
		if other, err := s.store.installByRow(have.ConsoleInstall); err == nil && other.InstallID == in.InstallID {
			return nil
		}
	case have.CheckinURL != "" && !takeOver:
		return nil
	}
	if err := c.SetConsoleLink(ctx, want); err != nil {
		if client.StatusCode(err) == http.StatusNotFound {
			return nil
		}
		return err
	}
	s.audit(0, "gateway_console_link_set", "install "+in.ID)
	return nil
}

// pushLinkNow is pushLink for a workspace just added or registered. A
// failure is only logged: the link sweep tries again.
func (s *Server) pushLinkNow(ctx context.Context, in Install, takeOver bool) {
	s.checkins.linkMu.Lock()
	defer s.checkins.linkMu.Unlock()
	if err := s.pushLink(ctx, &in, takeOver); err != nil {
		s.log.WarnContext(ctx, "a server could not be told where to check in yet; the link sweep tries again", "install", in.ID, "err", err)
	}
}

// SweepLinks is one link sweep: every install that has not checked in
// lately gets its link, when its gateway answers without it.
func (s *Server) SweepLinks(ctx context.Context) {
	ins, err := s.store.linkInstalls()
	if err != nil {
		s.log.ErrorContext(ctx, "the link sweep could not list the servers", "err", err)
		return
	}
	now := s.now()
	for _, in := range ins {
		if ctx.Err() != nil {
			return
		}
		if at, _, _, err := s.store.gatewayCheckin(in); err == nil && !at.IsZero() && now.Sub(at) < checkinFresh {
			continue
		}
		if err := s.sweepLink(ctx, in); err != nil {
			s.log.InfoContext(ctx, "a server could not be told where to check in; it is tried again in 10 minutes", "install", in.ID, "err", err)
		}
	}
}

func (s *Server) sweepLink(ctx context.Context, listed Install) error {
	s.checkins.linkMu.Lock()
	defer s.checkins.linkMu.Unlock()
	in, err := s.store.Install(listed.TeamID, listed.ID)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	ordered, _, err := s.store.signInStateOf(in.ID)
	if err != nil {
		return err
	}
	return s.pushLink(ctx, &in, ordered)
}

// RunLinkSweep runs SweepLinks at start and every linkSweepEvery until ctx
// ends.
func (s *Server) RunLinkSweep(ctx context.Context) {
	t := time.NewTicker(linkSweepEvery)
	defer t.Stop()
	for {
		s.SweepLinks(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// --- the check-in ---

// apiCheckin takes a check-in from a server's installer agent.
func (s *Server) apiCheckin(w http.ResponseWriter, r *http.Request) {
	s.checkins.init()
	if !s.checkins.perAddr.take(clientIP(r, s.proxyHops), s.now()) {
		w.Header().Set("Retry-After", "60")
		apiError(w, http.StatusTooManyRequests, "too many requests from this address; try again later")
		return
	}
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		apiError(w, http.StatusUnsupportedMediaType, "send JSON with Content-Type: application/json")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, gateway.MaxCheckinBytes))
	if err != nil {
		apiError(w, http.StatusRequestEntityTooLarge, "the check-in is too large")
		return
	}
	var c gateway.Checkin
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		apiError(w, http.StatusBadRequest, gateway.CheckinNotUnderstood)
		return
	}
	refuse := func(why string) {
		s.log.WarnContext(r.Context(), "check-in: refused; nothing was changed", "why", why)
		apiError(w, http.StatusForbidden, checkinRefused)
	}
	if !isInstallID(c.ConsoleInstall) {
		refuse("the console install is not an id")
		return
	}
	in, err := s.store.installByRow(c.ConsoleInstall)
	if errors.Is(err, ErrNotFound) && s.testRunCheckin(c, body, r.Header.Get(gateway.CheckinSignatureHeader)) {
		w.WriteHeader(http.StatusNoContent) // a test run's server (testrun.go)
		return
	}
	if errors.Is(err, ErrNotFound) {
		refuse("no install has that id")
		return
	}
	if err != nil {
		panic(err)
	}
	key, err := s.sealer.Open(in.ID, in.SealedKey)
	if err != nil {
		s.log.ErrorContext(r.Context(), "check-in: the install's operator key could not be opened, so the check-in can't be checked", "install", in.ID)
		refuse("the operator key could not be opened")
		return
	}
	if !gateway.VerifyCheckin(string(key), body, r.Header.Get(gateway.CheckinSignatureHeader)) {
		refuse("the signature does not match")
		return
	}
	if c.InstallID == "" || c.InstallID != in.InstallID {
		refuse("the check-in is for another gateway")
		return
	}
	now := s.now()
	if c.At.IsZero() || c.At.Sub(now) > checkinSkew || now.Sub(c.At) > checkinSkew {
		apiError(w, http.StatusBadRequest, "the check-in's time is more than 10 minutes from the console's clock; check the server's clock")
		return
	}
	if !checkinVersionRe.MatchString(c.Version) {
		apiError(w, http.StatusBadRequest, "the check-in's version is not a release name")
		return
	}
	if !s.checkins.newer(in.ID, c.At) {
		// Sent again: taken already. The answer is the same.
		writeCheckinAnswer(w, s.sshAnswer(&in))
		return
	}
	if err := s.store.recordCheckin(in.ID, c.Version, now); err != nil {
		panic(err)
	}
	if c.Metrics != nil {
		// A reading out of range is left out; the check-in still counts.
		if err := gateway.CheckMetrics(c.Metrics); err != nil {
			s.log.WarnContext(r.Context(), "check-in: the server's reading was left out", "install", in.ID, "why", err.Error())
		} else if err := s.store.recordMetrics(in.ID, now, c.Metrics); err != nil {
			s.log.ErrorContext(r.Context(), "check-in: the server's reading could not be kept", "install", in.ID, "err", err)
		}
	}
	s.checkinAddress(context.WithoutCancel(r.Context()), &in, string(key), c.GatewayURL)
	writeCheckinAnswer(w, s.sshAnswer(&in))
}

// checkinAddress moves in to the gateway address a good check-in named,
// when it differs from the stored one and checks out.
func (s *Server) checkinAddress(ctx context.Context, in *Install, key, raw string) {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.EqualFold(strings.TrimRight(raw, "/"), in.URL) {
		return
	}
	gwURL, domain, problem := moveURL(raw)
	if gwURL == in.URL {
		return
	}
	log := s.log.With("install", in.ID)
	if problem != "" {
		log.InfoContext(ctx, "check-in: the server names an address the console does not move a workspace to; the stored one is kept")
		return
	}
	if !s.checkins.addrTry.take(in.ID, s.now()) {
		log.InfoContext(ctx, "check-in: too many address changes tried for this install; the next check-in tries again later")
		return
	}
	cp, other := s.checkMovedGateway(ctx, in, key, gwURL)
	if cp != nil || other {
		why := "another gateway answers there"
		if cp != nil {
			why = cp.msg
		}
		s.audit(0, "gateway_address_refused", "install "+in.ID+": "+why)
		log.WarnContext(ctx, "check-in: the server's new address did not check out; the stored one is kept", "why", why)
		return
	}
	if err := s.recordMove(0, in, gwURL, domain); err != nil {
		if errors.Is(err, ErrNotFound) {
			return
		}
		log.ErrorContext(ctx, "check-in: the new address could not be saved", "err", err)
		return
	}
	s.audit(0, "gateway_address_updated", "install "+in.ID+" stack "+in.InstallID+" to "+domain)
	log.InfoContext(ctx, "check-in: the workspace's gateway moved; the console now uses its new address", "domain", domain)
	// Sign-in tokens name the new address once the issuer is sent again.
	if moved, err := s.store.Install(in.TeamID, in.ID); err == nil {
		if err := s.sweepOne(ctx, moved); err != nil {
			log.WarnContext(ctx, "check-in: the moved gateway could not be told to accept sign-in tokens yet; the issuer sweep tries again", "err", err)
		}
	}
}

// --- what pages show ---

// checkinNote is a site admin's line about install id's last check-in, or
// "" when it has never checked in.
func (s *Server) checkinNote(id string) string {
	if s.store == nil {
		return ""
	}
	at, version, err := s.store.serverCheckin(id)
	if err != nil || at.IsZero() {
		return ""
	}
	line := "the server last checked in " + agoText(s.now(), at)
	if version != "" {
		line += ", running hatchyard " + version
	}
	return line
}
