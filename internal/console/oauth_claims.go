package console

import (
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/oidc"
)

// The claims an app gets about a person (spec §4.2), in the ID token and,
// later, from userinfo.

// idTokenLife is how long an ID token is valid.
const idTokenLife = 15 * time.Minute

// userClaims are a's claims for the granted scope, with m its membership
// (the zero Membership when it is in no team):
//
//   - email: email, and email_verified, always false until email
//     confirmation is built;
//   - profile: name, the person's own name, else the email;
//   - hatchyard:team: team_id, team_name, team_short_name and role, each
//     an explicit null when there is no team (Hatch suspends access only
//     on an explicit null), and site_admin, always true or false.
func (s *Server) userClaims(a Account, m Membership, scope string) oidc.UserClaims {
	granted := strings.Fields(scope)
	var u oidc.UserClaims
	if slices.Contains(granted, "email") {
		verified := false
		u.Email, u.EmailVerified = a.Email, &verified
	}
	if slices.Contains(granted, "profile") {
		u.Name = a.Email
		if a.Name != "" {
			u.Name = a.Name
		}
	}
	if slices.Contains(granted, "hatchyard:team") {
		tc := &oidc.TeamClaims{SiteAdmin: a.Admin}
		if m.TeamID != 0 {
			id, name, role := strconv.FormatInt(m.TeamID, 10), m.TeamName, string(m.Role)
			tc.TeamID, tc.TeamName, tc.Role = &id, &name, &role
			if m.TeamShortName != "" {
				short := m.TeamShortName
				tc.TeamShortName = &short
			}
		}
		u.TeamClaims = tc
	}
	return u
}

// appClaims are the hatchyard:app claims for role when scope grants
// hatchyard:app and there is a role (only an app's client has one), else
// nil.
func appClaims(scope, role string) *oidc.AppClaims {
	if role == "" || !slices.Contains(strings.Fields(scope), scopeApp) {
		return nil
	}
	return oidc.NewAppClaims(role)
}

// subjectOf is the sub claim for an account: its id in decimal. The ID
// token, userinfo and hatchyard console import's answer all use it.
func subjectOf(accountID int64) string { return strconv.FormatInt(accountID, 10) }

// idToken is a signed ID token for clientID about a, issued now and valid
// 15 minutes, never past the end of the membership m nor past g's last day
// (grantMax after it was made): sub is
// the account id, auth_time when the person signed in to the console, the
// nonce echoed when the request had one, and a's claims for g's scope.
// appRole is the person's role on the app of an app's client (appAccess),
// "" for any other client; with the hatchyard:app scope it gives the app
// claims. It fails with oidckeys.ErrCompromised while the signing key is
// being replaced.
func (s *Server) idToken(g grant, a Account, m Membership, appRole, clientID, nonce string, now time.Time) (string, error) {
	exp := now.Add(idTokenLife)
	if !m.Expires.IsZero() && m.Expires.Before(exp) {
		exp = m.Expires
	}
	if end := g.CreatedAt.Add(grantMax); end.Before(exp) {
		exp = end
	}
	c := oidc.IDClaims{
		Issuer:          s.publicURL,
		Subject:         subjectOf(a.ID),
		Audience:        clientID,
		AuthorizedParty: clientID,
		Expiry:          exp.Unix(),
		IssuedAt:        now.Unix(),
		AuthTime:        g.AuthTime.Unix(),
		Nonce:           nonce,
		UserClaims:      s.userClaims(a, m, g.Scope),
	}
	c.AppClaims = appClaims(g.Scope, appRole)
	if s.signIDFails != nil {
		if err := s.signIDFails(); err != nil {
			return "", err
		}
	}
	return s.keys.Sign(c)
}
