package console

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// The stored side of sign-in for MCP clients (mcp_*.go): self-registered
// clients, pending requests, grants, one-time codes and refresh tokens.
// Codes, refresh tokens and request cookies are kept only as SHA-256
// hashes. Access tokens are signed JWTs and are not stored at all.

const (
	// mcpRefreshRace is how long after a refresh token was used that
	// showing it again is taken for a retry (refused, the grant kept)
	// rather than theft (the grant revoked).
	mcpRefreshRace = 30 * time.Second
	// mcpSpentKeep is how long a used refresh token is kept, so showing it
	// again ends its grant; older, it is unknown (refused, nothing ends).
	mcpSpentKeep = 24 * time.Hour
	// mcpUnusedClientLife is how long a registered client that no member
	// ever allowed is kept; mcpIdleClientLife how long one with no live
	// grant is kept after it was last allowed.
	mcpUnusedClientLife = 30 * 24 * time.Hour
	mcpIdleClientLife   = grantMax
)

// mcpClient is a self-registered MCP client.
type mcpClient struct {
	ID, Name     string
	RedirectURIs []string
	CreatedAt    time.Time
	LastUsedAt   time.Time // zero: never allowed by anyone
}

// mcpRequest is a pending sign-in.
type mcpRequest struct {
	IDHash, ClientID, RedirectURI, State, CodeChallenge, Resource, Scope string
	CreatedAt, ExpiresAt                                                 time.Time
}

// mcpGrant is a member's approval of a client for one gateway.
type mcpGrant struct {
	ID, ClientID string
	AccountID    int64
	TeamID       int64
	Role         Role
	GatewayID    int64
	Scope        string
	CreatedAt    time.Time
	LastUsedAt   time.Time
}

// grantAnswer is what a code exchange or refresh answers: the grant, the live
// membership and the gateway, as they are now.
type grantAnswer struct {
	Grant   mcpGrant
	Member  Membership
	Gateway mcpGateway
	// Scope is what the new access token carries: the grant's scope, cut
	// to what the role still allows and to what the client asked.
	Scope []string
	// Expires is when the new access token stops.
	Expires time.Time
	// Token is the access token, signed inside the transaction.
	Token string
	// Replay, on a refresh repeated within mcpRefreshRace, is the first
	// answer's refresh token, sealed for the spent one.
	Replay []byte
}

// answerSigner signs the access token of an answer about to be given; its
// error rolls everything back.
type answerSigner func(v grantAnswer) (string, error)

// addMCPClient stores c. When maxUnused clients that no member allowed
// are kept already, the oldest of them goes first.
func (s *Store) addMCPClient(c mcpClient, maxUnused int) error {
	uris, err := json.Marshal(c.RedirectURIs)
	if err != nil {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var n int
	if err := tx.QueryRow(`SELECT count(*) FROM mcp_clients WHERE last_used_at IS NULL`).Scan(&n); err != nil {
		return err
	}
	if n >= maxUnused {
		if _, err := tx.Exec(`DELETE FROM mcp_clients WHERE id IN (SELECT id FROM mcp_clients WHERE last_used_at IS NULL
			ORDER BY created_at, id LIMIT ?)`, n-maxUnused+1); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`INSERT INTO mcp_clients (id, name, redirect_uris, created_at) VALUES (?, ?, ?, ?)`,
		c.ID, c.Name, string(uris), ts(c.CreatedAt)); err != nil {
		return err
	}
	return tx.Commit()
}

func scanMCPClient(row rowScanner) (mcpClient, error) {
	var c mcpClient
	var uris, created string
	var used sql.NullString
	if err := row.Scan(&c.ID, &c.Name, &uris, &created, &used); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return mcpClient{}, ErrNotFound
		}
		return mcpClient{}, err
	}
	if err := json.Unmarshal([]byte(uris), &c.RedirectURIs); err != nil {
		return mcpClient{}, fmt.Errorf("MCP client %s: its redirect addresses are not readable: %w", c.ID, err)
	}
	c.CreatedAt = parseTS(created)
	if used.Valid {
		c.LastUsedAt = parseTS(used.String)
	}
	return c, nil
}

func (s *Store) mcpClient(id string) (mcpClient, error) {
	return scanMCPClient(s.db.QueryRow(`SELECT id, name, redirect_uris, created_at, last_used_at FROM mcp_clients WHERE id = ?`, id))
}

func (s *Store) putMCPRequest(replaceHash string, req mcpRequest) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if replaceHash != "" {
		if _, err := tx.Exec(`DELETE FROM mcp_requests WHERE id_hash = ?`, replaceHash); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`INSERT INTO mcp_requests (id_hash, client_id, redirect_uri, state, code_challenge, resource, scope, created_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`, req.IDHash, req.ClientID, req.RedirectURI, req.State, req.CodeChallenge, req.Resource, req.Scope,
		ts(req.CreatedAt), ts(req.ExpiresAt)); err != nil {
		return err
	}
	return tx.Commit()
}

// mcpRequestFor is the live pending request idHash names, or ErrNotFound.
func (s *Store) mcpRequestFor(idHash string, now time.Time) (mcpRequest, error) {
	var r mcpRequest
	var created, expires string
	err := s.db.QueryRow(`SELECT id_hash, client_id, redirect_uri, state, code_challenge, resource, scope, created_at, expires_at
		FROM mcp_requests WHERE id_hash = ?`, idHash).Scan(&r.IDHash, &r.ClientID, &r.RedirectURI, &r.State, &r.CodeChallenge, &r.Resource, &r.Scope, &created, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return mcpRequest{}, ErrNotFound
	}
	if err != nil {
		return mcpRequest{}, err
	}
	r.CreatedAt, r.ExpiresAt = parseTS(created), parseTS(expires)
	if !now.Before(r.ExpiresAt) {
		return mcpRequest{}, ErrNotFound
	}
	return r, nil
}

func (s *Store) deleteMCPRequest(idHash string) error {
	_, err := s.db.Exec(`DELETE FROM mcp_requests WHERE id_hash = ?`, idHash)
	return err
}

// issueMCPCode finishes request reqHash: it deletes the request, stores
// the grant g and the code (by hash) bound to the request's redirect
// address and PKCE challenge, and marks the client used, in one
// transaction. ErrNotFound when the request is gone or names another
// client, so of two finishes only one gets a code, or when the gateway no
// longer takes sign-in tokens.
func (s *Store) issueMCPCode(reqHash string, g mcpGrant, codeHash string, expires time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var clientID, redirect, challenge string
	err = tx.QueryRow(`SELECT client_id, redirect_uri, code_challenge FROM mcp_requests WHERE id_hash = ?`, reqHash).Scan(&clientID, &redirect, &challenge)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && clientID != g.ClientID) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	// The gateway may have been turned off while the member chose: no
	// grant for a gateway that takes no tokens.
	if gw, err := gatewayByID(tx, g.TeamID, g.GatewayID); err != nil {
		return err
	} else if gw.SetAt.IsZero() {
		return ErrNotFound
	}
	if _, err := tx.Exec(`DELETE FROM mcp_requests WHERE id_hash = ?`, reqHash); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO mcp_grants (id, client_id, account_id, team_id, role, gateway_id, scope, created_at, last_used_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`, g.ID, g.ClientID, g.AccountID, g.TeamID, string(g.Role), g.GatewayID, g.Scope, ts(g.CreatedAt), ts(g.LastUsedAt)); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO mcp_codes (code_hash, grant_id, redirect_uri, code_challenge, expires_at) VALUES (?, ?, ?, ?, ?)`,
		codeHash, g.ID, redirect, challenge, ts(expires)); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE mcp_clients SET last_used_at = ? WHERE id = ?`, ts(g.CreatedAt), g.ClientID); err != nil {
		return err
	}
	return tx.Commit()
}

const mcpGrantColumns = `g.id, g.client_id, g.account_id, g.team_id, g.role, g.gateway_id, g.scope, g.created_at, g.last_used_at, g.revoked_at`

func scanMCPGrant(row rowScanner, extra ...any) (mcpGrant, bool, error) {
	var g mcpGrant
	var role, created, used string
	var revoked sql.NullString
	dest := append([]any{&g.ID, &g.ClientID, &g.AccountID, &g.TeamID, &role, &g.GatewayID, &g.Scope, &created, &used, &revoked}, extra...)
	if err := row.Scan(dest...); err != nil {
		return mcpGrant{}, false, err
	}
	g.Role = Role(role)
	g.CreatedAt, g.LastUsedAt = parseTS(created), parseTS(used)
	return g, revoked.Valid, nil
}

// revokeMCPGrant revokes grant id inside tx: marked revoked, its refresh
// tokens deleted.
func revokeMCPGrant(tx *sql.Tx, id string, at time.Time) error {
	if _, err := tx.Exec(`UPDATE mcp_grants SET revoked_at = COALESCE(revoked_at, ?) WHERE id = ?`, ts(at), id); err != nil {
		return err
	}
	_, err := tx.Exec(`DELETE FROM mcp_refresh_tokens WHERE grant_id = ?`, id)
	return err
}

// revokeAccountMCPGrants revokes every MCP grant of accountID inside tx. It
// runs with revokeAccountGrants: removal from the team, a turned-off
// account, a new password, signing out everywhere.
func revokeAccountMCPGrants(tx *sql.Tx, accountID int64, at time.Time) error {
	if _, err := tx.Exec(`UPDATE mcp_grants SET revoked_at = COALESCE(revoked_at, ?) WHERE account_id = ?`, ts(at), accountID); err != nil {
		return err
	}
	_, err := tx.Exec(`DELETE FROM mcp_refresh_tokens WHERE grant_id IN (SELECT id FROM mcp_grants WHERE account_id = ?)`, accountID)
	return err
}

// revokeAllMCPGrants revokes every MCP grant inside tx: after a signing
// key may have been stolen.
func revokeAllMCPGrants(tx *sql.Tx, at time.Time) error {
	if _, err := tx.Exec(`DELETE FROM mcp_refresh_tokens`); err != nil {
		return err
	}
	_, err := tx.Exec(`UPDATE mcp_grants SET revoked_at = ? WHERE revoked_at IS NULL`, ts(at))
	return err
}

// errGatewayNotReady is a grant whose gateway is not yet told to trust
// this console (it moved): refused for now, kept.
var errGatewayNotReady = errors.New("the server is not ready for sign-in tokens yet")

// mcpLive checks, inside tx, that g may still be used at now: its account
// is on and still a member of g's team with g's role, the grant is not
// past grantIdle or grantMax, and its gateway still belongs to the team
// with the policy in place. It fills v. A failure is a grantDenied.
func mcpLive(tx *sql.Tx, g mcpGrant, now time.Time, v *grantAnswer) error {
	if !now.Before(g.LastUsedAt.Add(grantIdle)) {
		return grantDenied{"idle"}
	}
	if !now.Before(g.CreatedAt.Add(grantMax)) {
		return grantDenied{"age"}
	}
	_, m, err := liveMember(tx, g.AccountID, now)
	if err != nil {
		return err
	}
	if m.TeamID != g.TeamID {
		return grantDenied{"team"}
	}
	if m.Role != g.Role {
		return grantDenied{"role"}
	}
	gw, err := gatewayByID(tx, g.TeamID, g.GatewayID)
	if errors.Is(err, ErrNotFound) {
		return grantDenied{"gateway"}
	}
	if err != nil {
		return err
	}
	if gw.SetAt.IsZero() {
		// The server moved and is being told its new address: for a
		// few minutes, no tokens, but the grant stays.
		return errGatewayNotReady
	}
	v.Grant, v.Member, v.Gateway = g, m, gw
	v.Scope = stillAllowed(m.Role, g.Scope)
	if len(v.Scope) == 0 {
		return grantDenied{"scope"}
	}
	v.Expires = mcpTokenExpires(g, m, now)
	return nil
}

// mcpTokenExpires is when an access token made now under g for m stops:
// gatewayTokenLife on, never past the membership's end or the grant's
// last day.
func mcpTokenExpires(g mcpGrant, m Membership, now time.Time) time.Time {
	exp := now.Add(gatewayTokenLife)
	if !m.Expires.IsZero() && m.Expires.Before(exp) {
		exp = m.Expires
	}
	if end := g.CreatedAt.Add(grantMax); end.Before(exp) {
		exp = end
	}
	return exp
}

// exchangeMCPCode exchanges code codeHash for a refresh token
// (refreshHash) and an access token sign makes, in one transaction:
//
//   - unknown: "unknown". Used before: "code_reuse", and the grant is
//     revoked. Expired or another client's: "expired" or "client",
//     nothing changes.
//   - otherwise the code is used up, and a wrong redirect address, a
//     PKCE verifier pkceOK refuses, a revoked grant, a grant mcpLive
//     refuses, or an audience (when not "") other than the grant's
//     gateway's is a denial that revokes the grant.
//
// A store or signing error changes nothing.
func (s *Store) exchangeMCPCode(codeHash, clientID, redirectURI, audience string, pkceOK func(challenge string) bool, refreshHash string, sign answerSigner, now time.Time) (grantAnswer, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return grantAnswer{}, err
	}
	defer tx.Rollback()
	var redirect, challenge, expires string
	var used sql.NullString
	g, revoked, err := scanMCPGrant(tx.QueryRow(`SELECT `+mcpGrantColumns+`, c.redirect_uri, c.code_challenge, c.expires_at, c.used_at
		FROM mcp_codes c JOIN mcp_grants g ON g.id = c.grant_id WHERE c.code_hash = ?`, codeHash), &redirect, &challenge, &expires, &used)
	if errors.Is(err, sql.ErrNoRows) {
		return grantAnswer{}, grantDenied{"unknown"}
	}
	if err != nil {
		return grantAnswer{}, err
	}
	deny := func(reason string) (grantAnswer, error) {
		if err := revokeMCPGrant(tx, g.ID, now); err != nil {
			return grantAnswer{}, err
		}
		if err := auditTo(tx, g.AccountID, "mcp_grant_revoked", "client "+g.ClientID+" grant "+g.ID+": "+reason, now); err != nil {
			return grantAnswer{}, err
		}
		if err := tx.Commit(); err != nil {
			return grantAnswer{}, err
		}
		return grantAnswer{}, grantDenied{reason}
	}
	if used.Valid {
		return deny("code_reuse")
	}
	if !now.Before(parseTS(expires)) {
		return grantAnswer{}, grantDenied{"expired"}
	}
	if g.ClientID != clientID {
		return grantAnswer{}, grantDenied{"client"}
	}
	res, err := tx.Exec(`UPDATE mcp_codes SET used_at = ? WHERE code_hash = ? AND used_at IS NULL`, ts(now), codeHash)
	if err != nil {
		return grantAnswer{}, err
	}
	if n, err := res.RowsAffected(); err != nil {
		return grantAnswer{}, err
	} else if n != 1 {
		return deny("code_reuse")
	}
	if redirect != redirectURI {
		return deny("redirect")
	}
	if !pkceOK(challenge) {
		return deny("pkce")
	}
	if revoked {
		if err := tx.Commit(); err != nil {
			return grantAnswer{}, err
		}
		return grantAnswer{}, grantDenied{"revoked"}
	}
	var v grantAnswer
	var d grantDenied
	if err := mcpLive(tx, g, now, &v); errors.As(err, &d) {
		return deny(d.Reason)
	} else if err != nil {
		return grantAnswer{}, err
	}
	if audience != "" && audience != v.Gateway.Audience {
		if _, err := deny("resource"); err != nil && !errors.As(err, new(grantDenied)) {
			return grantAnswer{}, err
		}
		return grantAnswer{}, errWrongTarget
	}
	if _, err := tx.Exec(`INSERT INTO mcp_refresh_tokens (token_hash, grant_id, created_at) VALUES (?, ?, ?)`, refreshHash, g.ID, ts(now)); err != nil {
		return grantAnswer{}, err
	}
	if _, err := tx.Exec(`UPDATE mcp_grants SET last_used_at = ? WHERE id = ?`, ts(now), g.ID); err != nil {
		return grantAnswer{}, err
	}
	if v.Token, err = sign(v); err != nil {
		return grantAnswer{}, err
	}
	if err := auditTo(tx, g.AccountID, "mcp_token_issued", "client "+g.ClientID+" grant "+g.ID+" gateway "+fmt.Sprint(g.GatewayID)+" by code", now); err != nil {
		return grantAnswer{}, err
	}
	return v, tx.Commit()
}

// refreshMCP rotates refresh token refreshHash for newHash and an access
// token sign makes, in one transaction, deny by default:
//
//   - unknown or revoked: "unknown" or "revoked", nothing changes.
//   - another client's: "client", and the grant is revoked.
//   - already used: within mcpRefreshRace of its use (a client that sent
//     the same refresh twice), the first answer's refresh token, sealed,
//     as Replay, and a new access token, nothing else changed; later,
//     "reuse", and the grant is revoked.
//   - a grant mcpLive refuses (idle, too old, account off, no longer a
//     member, another team or role, gateway gone): revoked.
//
// asked, when not nil, narrows the new token's scope; a grant it does not
// hold is errScopeNotGranted, and nothing changes.
//
// sealed is newHash's token sealed for refreshHash, kept for the replay.
func (s *Store) refreshMCP(refreshHash, clientID string, asked *gatewayAsk, newHash string, sealed []byte, sign answerSigner, now time.Time) (grantAnswer, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return grantAnswer{}, err
	}
	defer tx.Rollback()
	var used sql.NullString
	var grace []byte
	g, revoked, err := scanMCPGrant(tx.QueryRow(`SELECT `+mcpGrantColumns+`, r.used_at, r.grace_sealed
		FROM mcp_refresh_tokens r JOIN mcp_grants g ON g.id = r.grant_id WHERE r.token_hash = ?`, refreshHash), &used, &grace)
	if errors.Is(err, sql.ErrNoRows) {
		return grantAnswer{}, grantDenied{"unknown"}
	}
	if err != nil {
		return grantAnswer{}, err
	}
	if revoked {
		return grantAnswer{}, grantDenied{"revoked"}
	}
	deny := func(reason string) (grantAnswer, error) {
		if err := revokeMCPGrant(tx, g.ID, now); err != nil {
			return grantAnswer{}, err
		}
		if err := auditTo(tx, g.AccountID, "mcp_grant_revoked", "client "+g.ClientID+" grant "+g.ID+": "+reason, now); err != nil {
			return grantAnswer{}, err
		}
		if err := tx.Commit(); err != nil {
			return grantAnswer{}, err
		}
		return grantAnswer{}, grantDenied{reason}
	}
	if g.ClientID != clientID {
		return deny("client")
	}
	replay := false
	if used.Valid {
		if now.Sub(parseTS(used.String)) >= mcpRefreshRace || len(grace) == 0 {
			return deny("reuse")
		}
		replay = true
	}
	var v grantAnswer
	var d grantDenied
	if err := mcpLive(tx, g, now, &v); errors.As(err, &d) {
		return deny(d.Reason)
	} else if err != nil {
		return grantAnswer{}, err
	}
	if asked != nil && !asked.all {
		for _, a := range asked.grants {
			if !strings.Contains(" "+strings.Join(v.Scope, " ")+" ", " "+a+" ") {
				return grantAnswer{}, errScopeNotGranted
			}
		}
		v.Scope = asked.give(v.Scope)
	}
	if replay {
		if v.Token, err = sign(v); err != nil {
			return grantAnswer{}, err
		}
		v.Replay = grace
		if err := auditTo(tx, g.AccountID, "mcp_token_issued", "client "+g.ClientID+" grant "+g.ID+" gateway "+fmt.Sprint(g.GatewayID)+" by refresh (repeat)", now); err != nil {
			return grantAnswer{}, err
		}
		return v, tx.Commit()
	}
	res, err := tx.Exec(`UPDATE mcp_refresh_tokens SET used_at = ?, grace_sealed = ? WHERE token_hash = ? AND used_at IS NULL`, ts(now), sealed, refreshHash)
	if err != nil {
		return grantAnswer{}, err
	}
	if n, err := res.RowsAffected(); err != nil {
		return grantAnswer{}, err
	} else if n != 1 {
		return deny("reuse")
	}
	if _, err := tx.Exec(`INSERT INTO mcp_refresh_tokens (token_hash, grant_id, created_at) VALUES (?, ?, ?)`, newHash, g.ID, ts(now)); err != nil {
		return grantAnswer{}, err
	}
	// Spent tokens are kept a day, to catch one shown again.
	if _, err := tx.Exec(`DELETE FROM mcp_refresh_tokens WHERE grant_id = ? AND used_at IS NOT NULL AND used_at <= ?`, g.ID, ts(now.Add(-mcpSpentKeep))); err != nil {
		return grantAnswer{}, err
	}
	if _, err := tx.Exec(`UPDATE mcp_grants SET last_used_at = ? WHERE id = ?`, ts(now), g.ID); err != nil {
		return grantAnswer{}, err
	}
	if v.Token, err = sign(v); err != nil {
		return grantAnswer{}, err
	}
	if err := auditTo(tx, g.AccountID, "mcp_token_issued", "client "+g.ClientID+" grant "+g.ID+" gateway "+fmt.Sprint(g.GatewayID)+" by refresh", now); err != nil {
		return grantAnswer{}, err
	}
	return v, tx.Commit()
}

// revokeMCPToken is RFC 7009 revocation by clientID of refresh token
// tokenHash: its grant ends. Any other token changes nothing.
func (s *Store) revokeMCPToken(tokenHash, clientID string, at time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var grantID string
	var accountID int64
	err = tx.QueryRow(`SELECT g.id, g.account_id FROM mcp_refresh_tokens r JOIN mcp_grants g ON g.id = r.grant_id
		WHERE r.token_hash = ? AND g.client_id = ?`, tokenHash, clientID).Scan(&grantID, &accountID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := revokeMCPGrant(tx, grantID, at); err != nil {
		return err
	}
	if err := auditTo(tx, accountID, "mcp_grant_revoked", "client "+clientID+" grant "+grantID+": revoked by the client", at); err != nil {
		return err
	}
	return tx.Commit()
}

// mcpConnection is a live grant as the console's pages list it.
type mcpConnection struct {
	GrantID    string
	ClientName string
	Email      string
	AccountID  int64
	Scope      string
	CreatedAt  time.Time
	LastUsedAt time.Time
}

// mcpConnections is the live grants for gateway installRow in teamID: of
// accountID alone, or of everyone in the team when accountID is 0.
func (s *Store) mcpConnections(teamID int64, installRow string, accountID int64) ([]mcpConnection, error) {
	rows, err := s.db.Query(`SELECT g.id, c.name, a.email, g.account_id, g.scope, g.created_at, g.last_used_at
		FROM mcp_grants g JOIN mcp_clients c ON c.id = g.client_id JOIN accounts a ON a.id = g.account_id
		JOIN mcp_gateways gw ON gw.id = g.gateway_id
		WHERE g.team_id = ? AND gw.install_row = ? AND g.revoked_at IS NULL AND (? = 0 OR g.account_id = ?)
		AND EXISTS (SELECT 1 FROM mcp_refresh_tokens r WHERE r.grant_id = g.id AND r.used_at IS NULL)
		ORDER BY g.last_used_at DESC LIMIT 200`, teamID, installRow, accountID, accountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []mcpConnection
	for rows.Next() {
		var c mcpConnection
		var created, used string
		if err := rows.Scan(&c.GrantID, &c.ClientName, &c.Email, &c.AccountID, &c.Scope, &created, &used); err != nil {
			return nil, err
		}
		c.CreatedAt, c.LastUsedAt = parseTS(created), parseTS(used)
		out = append(out, c)
	}
	return out, rows.Err()
}

// revokeMCPConnection revokes grant id of teamID's gateway installRow, when
// it is accountID's or accountID is 0 (a team admin). ErrNotFound
// otherwise.
func (s *Store) revokeMCPConnection(teamID int64, installRow, id string, accountID int64, at time.Time) (mcpGrant, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return mcpGrant{}, err
	}
	defer tx.Rollback()
	g, revoked, err := scanMCPGrant(tx.QueryRow(`SELECT `+mcpGrantColumns+` FROM mcp_grants g JOIN mcp_gateways gw ON gw.id = g.gateway_id
		WHERE g.id = ? AND g.team_id = ? AND gw.install_row = ? AND (? = 0 OR g.account_id = ?)`, id, teamID, installRow, accountID, accountID))
	if errors.Is(err, sql.ErrNoRows) || (err == nil && revoked) {
		return mcpGrant{}, ErrNotFound
	}
	if err != nil {
		return mcpGrant{}, err
	}
	if err := revokeMCPGrant(tx, g.ID, at); err != nil {
		return mcpGrant{}, err
	}
	return g, tx.Commit()
}

// PruneMCP removes, at now: expired requests; codes a day past their
// time; grants revoked revokedKeep ago, unused for grantIdle or made
// grantMax ago (with their codes and tokens); grants that never got a
// refresh token and have no code left; refresh tokens used mcpSpentKeep
// ago; clients no
// member allowed within mcpUnusedClientLife; and clients with no grant
// left, last allowed mcpIdleClientLife ago.
func (s *Store) PruneMCP(now time.Time) error {
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`DELETE FROM mcp_requests WHERE expires_at <= ?`, []any{ts(now)}},
		{`DELETE FROM mcp_codes WHERE expires_at <= ?`, []any{ts(now.Add(-codeKeep))}},
		{`DELETE FROM mcp_refresh_tokens WHERE used_at IS NOT NULL AND used_at <= ?`, []any{ts(now.Add(-mcpSpentKeep))}},
		{`DELETE FROM mcp_grants WHERE revoked_at <= ? OR last_used_at <= ? OR created_at <= ?
			OR (revoked_at IS NULL AND NOT EXISTS (SELECT 1 FROM mcp_refresh_tokens r WHERE r.grant_id = mcp_grants.id)
				AND NOT EXISTS (SELECT 1 FROM mcp_codes c WHERE c.grant_id = mcp_grants.id))`,
			[]any{ts(now.Add(-revokedKeep)), ts(now.Add(-grantIdle)), ts(now.Add(-grantMax))}},
		{`DELETE FROM mcp_clients WHERE last_used_at IS NULL AND created_at <= ?`, []any{ts(now.Add(-mcpUnusedClientLife))}},
		{`DELETE FROM mcp_clients WHERE last_used_at IS NOT NULL AND last_used_at <= ?
			AND NOT EXISTS (SELECT 1 FROM mcp_grants g WHERE g.client_id = mcp_clients.id)`, []any{ts(now.Add(-mcpIdleClientLife))}},
	} {
		if _, err := s.db.Exec(q.sql, q.args...); err != nil {
			return err
		}
	}
	return nil
}
