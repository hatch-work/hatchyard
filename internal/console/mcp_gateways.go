package console

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

// The gateways the console signs access tokens for, and the trusted issuer
// policy that makes each accept them.
//
// A hosted server (one the console ordered) is told to trust this console
// right after it registers, and the issuer sweep tells every hosted server
// again every issuerSweepEvery: PUT /api/admin/trusted-issuer with the
// operator key the console holds, only when the policy the gateway reports
// differs, so the sweep is idempotent. A gateway someone added by hand
// (self-hosted) is changed only once a team admin turned sign-in on for it
// (mcp_signin.go); until then it works with pasted keys only.
//
// mcp_gateways gives each gateway a number, the install_id in its tokens.
// Only a gateway whose policy is in place (issuer_set_at) is a resource a
// client may ask a token for.

const (
	// issuerSweepEvery is how often the issuer sweep runs.
	issuerSweepEvery = 10 * time.Minute
	// gatewayTokenLife is how long a gateway access token lasts (and the
	// policy's max_ttl).
	gatewayTokenLife = 600 * time.Second
	// bundlesCacheFor is how long a gateway's building blocks are kept for
	// deciding grants.
	bundlesCacheFor = time.Minute
)

// errKeyUnopened is the install's stored operator key not opening.
var errKeyUnopened = errors.New("the stored operator key could not be opened")

// errForeignIssuer is a hand-added gateway that already trusts another
// issuer, or this console for another of its rows: it is left alone.
var errForeignIssuer = errors.New("the gateway already trusts another issuer")

// foreignIssuer is pushIssuer's answer for a gateway whose policy is not
// this console's for in: no token is made for in until it is again.
func (s *Server) foreignIssuer(g mcpGateway, in Install) (mcpGateway, error) {
	if err := s.store.clearIssuerSet(in.ID); err != nil {
		return g, err
	}
	g.SetAt = time.Time{}
	return g, errForeignIssuer
}

// mcpGateway is one row of mcp_gateways, with its install.
type mcpGateway struct {
	ID       int64
	Audience string
	SetAt    time.Time // zero: the policy is not in place
	Install  Install
}

// issuerPolicy is the trusted issuer policy for a gateway.
func (s *Server) issuerPolicy(g mcpGateway) gateway.TrustedIssuer {
	return gateway.TrustedIssuer{
		Issuer:    s.publicURL,
		JWKSURI:   s.publicURL + gatewayJWKSPath,
		Audience:  g.Audience,
		InstallID: g.ID,
		KidPrefix: atKIDPrefix,
		Typ:       atTyp,
		MaxTTL:    int64(gatewayTokenLife / time.Second),
	}
}

// gatewayAudience is the audience of a gateway at url: its https address
// without a trailing slash, or "" when it has none a token can name.
func gatewayAudience(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return ""
	}
	return strings.TrimRight(raw, "/")
}

// ensureGateway gives install in its row, with its current address as
// audience. A changed address clears issuer_set_at: the policy must be
// sent again before tokens name it.
func (s *Store) ensureGateway(in Install, audience string) (mcpGateway, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return mcpGateway{}, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO mcp_gateways (install_row, audience) VALUES (?, ?) ON CONFLICT(install_row) DO NOTHING`, in.ID, audience); err != nil {
		return mcpGateway{}, err
	}
	if _, err := tx.Exec(`UPDATE mcp_gateways SET audience = ?, issuer_set_at = NULL WHERE install_row = ? AND audience != ?`, audience, in.ID, audience); err != nil {
		return mcpGateway{}, err
	}
	g := mcpGateway{Install: in}
	var set sql.NullString
	if err := tx.QueryRow(`SELECT id, audience, issuer_set_at FROM mcp_gateways WHERE install_row = ?`, in.ID).Scan(&g.ID, &g.Audience, &set); err != nil {
		return mcpGateway{}, err
	}
	if set.Valid {
		g.SetAt = parseTS(set.String)
	}
	return g, tx.Commit()
}

// markIssuerSet records that gateway id took the policy for audience.
func (s *Store) markIssuerSet(id int64, audience string, at time.Time) error {
	_, err := s.db.Exec(`UPDATE mcp_gateways SET issuer_set_at = ? WHERE id = ? AND audience = ?`, ts(at), id, audience)
	return err
}

// signInInstalls is every install whose gateway should trust this
// console: those a live order registered, and those a team admin turned
// sign-in on for.
func (s *Store) signInInstalls() ([]Install, error) {
	rows, err := s.db.Query(`SELECT `+installColumnsOf("i")+` FROM installs i
		WHERE i.mcp_signin = 1 OR EXISTS (SELECT 1 FROM orders o WHERE o.install_row = i.id AND o.state != ?) ORDER BY i.id`, orderDeleted)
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

// signInLive is the condition, on installs i, that the install should
// take sign-in tokens: a live order registered it (its one argument is
// orderDeleted), or a team admin turned sign-in on. A gateway that fails
// it is no resource a token is made for, whatever issuer_set_at says.
const signInLive = `(i.mcp_signin = 1 OR EXISTS (SELECT 1 FROM orders o WHERE o.install_row = i.id AND o.state != ?))`

// teamGatewayFor is the gateway of one of teamID's installs whose audience
// is audience and whose policy is in place, or ErrNotFound.
func (s *Store) teamGatewayFor(teamID int64, audience string) (mcpGateway, error) {
	var g mcpGateway
	var set string
	err := s.db.QueryRow(`SELECT g.id, g.audience, g.issuer_set_at, i.id FROM mcp_gateways g JOIN installs i ON i.id = g.install_row
		WHERE i.team_id = ? AND g.audience = ? AND g.issuer_set_at IS NOT NULL AND `+signInLive, teamID, audience, orderDeleted).Scan(&g.ID, &g.Audience, &set, &g.Install.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return mcpGateway{}, ErrNotFound
	}
	if err != nil {
		return mcpGateway{}, err
	}
	g.SetAt = parseTS(set)
	if g.Install, err = s.Install(teamID, g.Install.ID); err != nil {
		return mcpGateway{}, err
	}
	return g, nil
}

// teamExchangeGateway is the address of teamID's first gateway (the
// oldest row) that teamGatewayFor would take as a token exchange's
// resource: its policy in place and sign-in live. An address made from a
// server's IP is skipped: it is never shown. "" when there is none.
func (s *Store) teamExchangeGateway(teamID int64) (string, error) {
	rows, err := s.db.Query(`SELECT g.audience FROM mcp_gateways g JOIN installs i ON i.id = g.install_row
		WHERE i.team_id = ? AND g.issuer_set_at IS NOT NULL AND `+signInLive+` ORDER BY g.id`, teamID, orderDeleted)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	for rows.Next() {
		var aud string
		if err := rows.Scan(&aud); err != nil {
			return "", err
		}
		if aud != "" && resourceAudience(aud) == aud && !ipBasedHost(aud) {
			return aud, nil
		}
	}
	return "", rows.Err()
}

// gatewayByID is gateway id when it belongs to an install of teamID and its
// policy is in place, else ErrNotFound.
func gatewayByID(q queryRower, teamID, id int64) (mcpGateway, error) {
	var g mcpGateway
	var set sql.NullString
	err := q.QueryRow(`SELECT g.id, g.audience, g.issuer_set_at, i.id, i.name FROM mcp_gateways g JOIN installs i ON i.id = g.install_row
		WHERE g.id = ? AND i.team_id = ? AND `+signInLive, id, teamID, orderDeleted).Scan(&g.ID, &g.Audience, &set, &g.Install.ID, &g.Install.Name)
	if errors.Is(err, sql.ErrNoRows) {
		return mcpGateway{}, ErrNotFound
	}
	if err != nil {
		return mcpGateway{}, err
	}
	if set.Valid {
		g.SetAt = parseTS(set.String)
	}
	g.Install.TeamID = teamID
	return g, nil
}

// resourceAudience is the audience a client's resource names: the
// gateway's address, with or without /mcp and a trailing slash (RFC 8707
// asks for an absolute URI with no fragment). "" for anything else.
func resourceAudience(resource string) string {
	if len(resource) > maxGatewayURL {
		return ""
	}
	r := strings.TrimRight(resource, "/")
	r = strings.TrimSuffix(r, "/mcp")
	return gatewayAudience(r)
}

// pushIssuer makes in's gateway trust this console, when in has an https
// address and this console has one too. The caller holds issuerMu and has
// checked that in should have sign-in (signInStateOf). It reports the
// gateway row (SetAt zero when the policy is not in place).
//
// takeOver is true for a server the console ordered: its gateway is the
// console's own to set. A workspace added by hand is false: a policy for
// another issuer, or for another of this console's rows with the same
// address, is left alone and errForeignIssuer returned.
func (s *Server) pushIssuer(ctx context.Context, in Install, takeOver bool) (mcpGateway, error) {
	audience := gatewayAudience(in.URL)
	if audience == "" || !strings.HasPrefix(s.publicURL, "https://") {
		// No address a token can name: no token is made for it.
		return mcpGateway{}, s.store.clearIssuerSet(in.ID)
	}
	g, err := s.store.ensureGateway(in, audience)
	if err != nil {
		return mcpGateway{}, err
	}
	if !takeOver {
		if other, err := s.store.audienceTakenElsewhere(g); err != nil {
			return g, err
		} else if other {
			return s.foreignIssuer(g, in)
		}
	}
	c, ok := s.installClient(&in)
	if !ok {
		return g, errKeyUnopened
	}
	outer := ctx
	ctx, cancel := context.WithTimeout(ctx, gatewayTimeout)
	defer cancel()
	want := s.issuerPolicy(g)
	have, err := c.TrustedIssuer(ctx)
	if err != nil {
		return g, err
	}
	if have != nil && !takeOver && (have.Issuer != want.Issuer || have.InstallID != want.InstallID) {
		return s.foreignIssuer(g, in)
	}
	if have == nil || *have != want {
		if err := c.SetTrustedIssuer(ctx, want); err != nil {
			if client.StatusCode(err) == http.StatusNotFound {
				// A gateway older than access tokens: keys only, until it
				// is upgraded.
				g.SetAt = time.Time{}
				return g, s.store.clearIssuerSet(in.ID)
			}
			return g, err
		}
		s.audit(in.AccountID, "gateway_issuer_set", "install "+in.ID)
	}
	now := s.now()
	if err := s.store.markIssuerSet(g.ID, g.Audience, now); err != nil {
		return g, err
	}
	g.SetAt = now
	// The front door's client goes with the policy (door_client.go).
	s.pushDoorAfterIssuer(outer, in, g)
	return g, nil
}

// pushIssuerAfterRegister is pushIssuer right after an ordered server
// registered. A failure is only logged: the sweep tries again.
func (s *Server) pushIssuerAfterRegister(ctx context.Context, in Install) {
	s.issuerMu.Lock()
	defer s.issuerMu.Unlock()
	if _, err := s.pushIssuer(ctx, in, true); err != nil {
		s.log.WarnContext(ctx, "a new server could not be told to accept sign-in tokens yet; the issuer sweep tries again", "install", in.ID, "err", err)
	}
}

// SweepIssuers is one issuer sweep: the policy of every server that
// should have sign-in (signInInstalls) is checked and set where it
// differs, then old MCP sign-in rows are removed, people who left come
// off their team's apps, and every server is sent its team's settings.
func (s *Server) SweepIssuers(ctx context.Context) {
	defer func() {
		if err := s.store.PruneMCP(s.now()); err != nil {
			s.log.ErrorContext(ctx, "old MCP sign-in records could not be removed", "err", err)
		}
		// People who left a team come off its private apps (door_members.go).
		s.dropLeftMembers(ctx)
		// Every server's private network is read: its state for the
		// sidebar, and leftover VPN devices revoked (network.go).
		s.reconcileNetworks(ctx)
		// Every server gets its team's settings again (teamsettings.go),
		// and its change policy (changequeue_policy.go).
		s.syncTeamSettings(ctx)
		s.syncChangePolicies(ctx)
	}()
	ins, err := s.store.signInInstalls()
	if err != nil {
		s.log.ErrorContext(ctx, "the issuer sweep could not list the servers", "err", err)
		return
	}
	for _, in := range ins {
		if ctx.Err() != nil {
			return
		}
		if err := s.sweepOne(ctx, in); err != nil {
			s.log.WarnContext(ctx, "a server could not be told to accept sign-in tokens; it is tried again in 10 minutes", "install", in.ID, "err", err)
		}
	}
}

// sweepOne pushes in's policy under issuerMu, when in still should have
// sign-in: a team admin may have turned it off, or the install changed,
// since the list was read.
func (s *Server) sweepOne(ctx context.Context, listed Install) error {
	s.issuerMu.Lock()
	defer s.issuerMu.Unlock()
	in, err := s.store.Install(listed.TeamID, listed.ID)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	ordered, optedIn, err := s.store.signInStateOf(in.ID)
	if err != nil || (!ordered && !optedIn) {
		return err
	}
	_, err = s.pushIssuer(ctx, in, ordered)
	return err
}

// RunIssuerSweep runs SweepIssuers at start and every issuerSweepEvery
// until ctx ends.
func (s *Server) RunIssuerSweep(ctx context.Context) {
	t := time.NewTicker(issuerSweepEvery)
	defer t.Stop()
	for {
		s.SweepIssuers(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// bundlesCache keeps each gateway's building blocks for bundlesCacheFor,
// so a token exchange does not ask the gateway every time.
type bundlesCache struct {
	mu sync.Mutex
	m  map[string]bundlesEntry
}

type bundlesEntry struct {
	at      time.Time
	bundles []gateway.Bundle
}

// gatewayBundles is in's building blocks, from the cache when fresh.
func (s *Server) gatewayBundles(ctx context.Context, in Install) ([]gateway.Bundle, error) {
	now := s.now()
	s.mcpBundles.mu.Lock()
	e, ok := s.mcpBundles.m[in.ID]
	s.mcpBundles.mu.Unlock()
	if ok && now.Sub(e.at) < bundlesCacheFor && !now.Before(e.at) {
		return e.bundles, nil
	}
	c, ok := s.installClient(&in)
	if !ok {
		return nil, errKeyUnopened
	}
	ctx, cancel := context.WithTimeout(ctx, gatewayTimeout)
	defer cancel()
	bs, err := c.ListBundles(ctx)
	if err != nil {
		return nil, err
	}
	s.mcpBundles.mu.Lock()
	if s.mcpBundles.m == nil || len(s.mcpBundles.m) > 10000 {
		s.mcpBundles.m = map[string]bundlesEntry{}
	}
	s.mcpBundles.m[in.ID] = bundlesEntry{at: now, bundles: bs}
	s.mcpBundles.mu.Unlock()
	return bs, nil
}
