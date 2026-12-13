package console

// Signing in to an app with its own sign-in client (appaccounts_api.go).
// The client is first party, like the front door's: no consent screen and
// no Choose a plan. It may ask for openid, email, profile and
// hatchyard:app only, with a code or a refresh token. It signs in only
// current members of its server's team who pass the app's people list as
// the server last sent it (an app with no list signs nobody in), while
// sign-in is on for that server; this is checked when the code is asked
// for, when it is exchanged, at every refresh and at userinfo, so a person
// taken off the list is refused at the app's next refresh. It may leave
// PKCE out when it sends a nonce, as it proves itself with its secret.

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"

	"github.com/hatch-work/hatchyard/internal/oidc"
)

// scopeApp asks for the person's role on the app.
const scopeApp = "hatchyard:app"

// appScopes are the only scopes an app's client may ask for.
var appScopes = []string{"openid", "email", "profile", scopeApp}

// appScopeOK says whether every scope in scope is one an app's client may
// have.
func appScopeOK(scope string) bool {
	for _, sc := range strings.Fields(scope) {
		if !slices.Contains(appScopes, sc) {
			return false
		}
	}
	return true
}

// pkceMatches says whether a code exchange's verifier fits the challenge
// its code was asked for with. A code asked for without PKCE, which only an
// app's client may do, is exchanged without a verifier.
func pkceMatches(clientID, verifier, challenge string) bool {
	if challenge == "" {
		return isAppClientID(clientID) && verifier == ""
	}
	return verifier != "" && oidc.VerifyPKCE(verifier, challenge)
}

// appAccess is the role on app client clientID's app of m, a live member,
// at now: a grantDenied when the client is not a live app client of a
// server of m's team with sign-in on, the app has no people list, or m is
// not on it. The role is m's override on the app's list, else their team
// role: admin, developer, or reader for a contributor.
func appAccess(q queryRower, clientID string, m Membership) (string, error) {
	var gatewayID, team int64
	var app string
	err := q.QueryRow(`SELECT c.gateway_id, c.app, i.team_id FROM app_clients c
		JOIN mcp_gateways g ON g.id = c.gateway_id JOIN installs i ON i.id = g.install_row
		WHERE c.client_id = ? AND `+signInLive, clientID, orderDeleted).Scan(&gatewayID, &app, &team)
	if errors.Is(err, sql.ErrNoRows) {
		return "", grantDenied{"app_client"}
	}
	if err != nil {
		return "", err
	}
	if m.TeamID == 0 || team != m.TeamID {
		return "", grantDenied{"app_team"}
	}
	// An app or bundle with no row in the server's latest list signs nobody
	// in, on purpose (deny by default): a bundle too needs its row, which
	// the gateway sends for every bundle with personal sign-in on.
	p, err := appPeopleOf(q, gatewayID, app)
	if errors.Is(err, ErrNotFound) {
		return "", grantDenied{"app_list"}
	}
	if err != nil {
		return "", err
	}
	if p.MemberScope != "team" && !(p.MemberScope == "listed" && (m.Role == RoleAdmin || slices.Contains(p.Members, m.AccountID))) {
		return "", grantDenied{"app_list"}
	}
	if r, ok := p.Roles[subjectOf(m.AccountID)]; ok && slices.Contains(appRoles, r) {
		return r, nil
	}
	return teamAppRole(m.Role), nil
}

// teamAppRole is the role on an app a team role gives.
func teamAppRole(r Role) string {
	switch r {
	case RoleAdmin:
		return "admin"
	case RoleDeveloper:
		return "developer"
	}
	return "reader"
}

// appSignInRefusal is the page title and message that refuse m signing in
// with app client clientID, or "" when they may. A store error is logged
// and refuses.
func (s *Server) appSignInRefusal(ctx context.Context, clientID string, m Membership) (string, string) {
	_, err := appAccess(s.store.db, clientID, m)
	var d grantDenied
	switch {
	case err == nil:
		return "", ""
	case errors.As(err, &d) && d.Reason == "app_team":
		return "Not your team's app", doorOtherTeam
	case errors.As(err, &d) && d.Reason == "app_list":
		return "Not on this app's list", appNotListed
	case errors.As(err, &d):
		return "Sign-in link not right", linkNotRight
	}
	s.log.ErrorContext(ctx, "an app's list of people could not be read", "err", err)
	return "Try again in a minute", "The console could not check this app's list of people. Try again in a minute."
}

// appRoleIn is appAccess for grant g's client when it is an app's, and ""
// for any other client.
func appRoleIn(q queryRower, clientID string, m Membership) (string, error) {
	if !isAppClientID(clientID) {
		return "", nil
	}
	return appAccess(q, clientID, m)
}
