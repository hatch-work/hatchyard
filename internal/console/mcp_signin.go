package console

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

// Sign-in for AI apps on a workspace the team added by hand. A server the
// console ordered takes sign-in tokens from the start (mcp_gateways.go). A
// workspace added with its gateway address and operator key is never
// changed on its own: a team admin turns sign-in on in its settings, and
// the console then sends its gateway the trusted issuer policy at once,
// and the issuer sweep keeps it there. Turning it off clears the policy on
// the gateway (DELETE /api/admin/trusted-issuer), stops the console making
// tokens for it, and ends every app signed in to it.

// signInSetting is the settings page's sign-in part.
type signInSetting struct {
	// Hosted: a server the console ordered, always on.
	Hosted bool
	// On: a team admin turned it on. Ready: the gateway took the policy.
	On, Ready bool
	// Blocked, when not "", says why it cannot be turned on.
	Blocked string
}

// signInBlocked says why in cannot take sign-in tokens, or "".
func (s *Server) signInBlocked(in *Install) string {
	if gatewayAudience(in.URL) == "" {
		return "Sign-in needs a gateway address that starts with https://, so that each sign-in token names this workspace alone and travels encrypted. This workspace's address does not. Give the server a domain with sudo hatchyard move --domain, then turn sign-in on."
	}
	if !strings.HasPrefix(s.publicURL, "https://") {
		return "This console has no https address, so AI apps cannot sign in through it. Its operator sets the console's public address to an https one."
	}
	return ""
}

// signInSettingFor is the sign-in part of in's settings. A store error is
// logged and hides it.
func (s *Server) signInSettingFor(ctx context.Context, in *Install, hosted bool) *signInSetting {
	on, err := s.store.installSignIn(in.ID)
	if err == nil {
		var ready bool
		ready, err = s.store.issuerReady(in.ID, gatewayAudience(in.URL))
		if err == nil {
			v := &signInSetting{Hosted: hosted, On: on, Ready: ready}
			if !hosted && !on {
				v.Blocked = s.signInBlocked(in)
			}
			return v
		}
	}
	s.log.ErrorContext(ctx, "the workspace's sign-in setting could not be read", "install_id", in.ID, "err", err)
	return nil
}

// installSignIn is POST /installs/{id}/signin: a team admin turns sign-in
// on (action=on) or off (action=off) for a workspace added by hand.
func (s *Server) installSignIn(w http.ResponseWriter, r *http.Request, in *Install) {
	if !s.canAdmin(r) {
		s.teamAdminRefused(w)
		return
	}
	st := stateOf(r)
	again := func(status int, msg string) {
		s.renderSettings(w, r, status, in, msg, "", in.Name, nil)
	}
	ordered, err := s.store.InstallOrdered(in.TeamID, in.ID)
	if err != nil {
		panic(err)
	}
	if ordered {
		again(http.StatusConflict, "Hatchyard runs this server, so sign-in for AI apps is always on. Nothing was changed.")
		return
	}
	switch r.PostForm.Get("action") {
	case "on":
		s.signInOn(w, r, in, st.account.ID, again)
	case "off":
		s.signInOff(w, r, in, st.account.ID)
	default:
		again(http.StatusBadRequest, "Choose Turn on or Turn off. Nothing was changed.")
	}
}

func (s *Server) signInOn(w http.ResponseWriter, r *http.Request, in *Install, accountID int64, again func(int, string)) {
	if why := s.signInBlocked(in); why != "" {
		s.audit(accountID, "gateway_signin_refused", "install "+in.ID+": no https address")
		again(http.StatusConflict, why)
		return
	}
	s.issuerMu.Lock()
	defer s.issuerMu.Unlock()
	// Saved first, so a policy the gateway took is never one the console
	// would not stand behind; taken back when the gateway did not take it.
	if err := s.store.setInstallSignIn(in.TeamID, in.ID, true); errors.Is(err, ErrNotFound) {
		s.installNotFound(w)
		return
	} else if err != nil {
		panic(err)
	}
	g, err := s.pushIssuer(r.Context(), *in)
	if err != nil || g.SetAt.IsZero() {
		if err2 := s.store.setInstallSignIn(in.TeamID, in.ID, false); err2 != nil && !errors.Is(err2, ErrNotFound) {
			panic(err2)
		}
		if err2 := s.store.clearIssuerSet(in.ID); err2 != nil {
			panic(err2)
		}
		msg := "This workspace's gateway is too old for sign-in. Upgrade the server with sudo hatchyard upgrade, then turn sign-in on again."
		if err != nil {
			s.log.WarnContext(r.Context(), "a workspace could not be told to accept sign-in tokens", "install_id", in.ID, "err", err)
			msg = signInGatewayProblem(err)
		}
		s.audit(accountID, "gateway_signin_failed", "install "+in.ID)
		again(http.StatusBadGateway, msg+" Sign-in stays off.")
		return
	}
	s.audit(accountID, "gateway_signin_on", "install "+in.ID)
	s.renderInstallEditNotice(w, r, in, "Sign-in is on. Claude and other AI apps can now connect to this workspace with its MCP URL and a Hatchyard account. Members find the steps on Connect your AI.")
}

func (s *Server) signInOff(w http.ResponseWriter, r *http.Request, in *Install, accountID int64) {
	s.issuerMu.Lock()
	defer s.issuerMu.Unlock()
	if err := s.store.setInstallSignIn(in.TeamID, in.ID, false); errors.Is(err, ErrNotFound) {
		s.installNotFound(w)
		return
	} else if err != nil {
		panic(err)
	}
	// The console's side first: no token is made for this gateway from
	// now on, whatever the gateway answers.
	ended, err := s.store.endGatewaySignIn(in.ID, s.now())
	if err != nil {
		panic(err)
	}
	cleared := false
	var gwErr error
	if c, ok := s.installClient(in); !ok {
		gwErr = errKeyUnopened
	} else {
		ctx, cancel := context.WithTimeout(r.Context(), gatewayTimeout)
		gwErr = c.ClearTrustedIssuer(ctx)
		cancel()
		if client.StatusCode(gwErr) == http.StatusNotFound {
			// A gateway older than access tokens never took a policy.
			gwErr = nil
		}
		cleared = gwErr == nil
	}
	detail := "install " + in.ID + ": " + strconv.Itoa(ended) + " signed-in apps disconnected"
	if !cleared {
		detail += "; the gateway could not be told"
	}
	s.audit(accountID, "gateway_signin_off", detail)
	apps := "No app was signed in."
	switch ended {
	case 0:
	case 1:
		apps = "1 app signed in to it was disconnected."
	default:
		apps = strconv.Itoa(ended) + " apps signed in to it were disconnected."
	}
	if !cleared {
		s.log.WarnContext(r.Context(), "a workspace's gateway could not be told to stop accepting sign-in tokens", "install_id", in.ID, "err", gwErr)
		s.renderInstallEditNotice(w, r, in, "Sign-in is off: the console makes no more sign-in tokens for this workspace. "+apps+
			" "+signInGatewayProblem(gwErr)+" Tokens already given out stop working within 10 minutes. To clear the gateway's setting too, turn sign-in off again once it answers.")
		return
	}
	s.renderInstallEditNotice(w, r, in, "Sign-in is off. "+apps+" AI apps connect to this workspace with API keys only.")
}

// signInGatewayProblem says in plain words why the gateway did not take a
// sign-in change.
func signInGatewayProblem(err error) string {
	if errors.Is(err, errKeyUnopened) {
		return keyUnreadable
	}
	switch gatewayProblem(err) {
	case problemKey:
		return "The gateway refused the operator key the console keeps. Reconnect the workspace with a current operator key, then try again."
	case problemUnreachable:
		return "The console could not reach the gateway. Check that the server is running and try again in a minute."
	}
	return "The gateway did not take the change. Try again in a minute; if it keeps failing, upgrade the server with sudo hatchyard upgrade."
}

// --- store ---

// installSignIn says whether a team admin turned sign-in on for install
// row installRow.
func (s *Store) installSignIn(installRow string) (bool, error) {
	var on int
	err := s.db.QueryRow(`SELECT mcp_signin FROM installs WHERE id = ?`, installRow).Scan(&on)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return on == 1, err
}

// setInstallSignIn turns sign-in on or off for teamID's install
// installRow; ErrNotFound when the team has no such install.
func (s *Store) setInstallSignIn(teamID int64, installRow string, on bool) error {
	v := 0
	if on {
		v = 1
	}
	res, err := s.db.Exec(`UPDATE installs SET mcp_signin = ? WHERE id = ? AND team_id = ?`, v, installRow, teamID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// signInWanted says whether installRow's gateway should trust this
// console: a live order registered it, or a team admin turned sign-in on.
func (s *Store) signInWanted(installRow string) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT count(*) FROM installs i WHERE i.id = ? AND (i.mcp_signin = 1
		OR EXISTS (SELECT 1 FROM orders o WHERE o.install_row = i.id AND o.state != ?))`, installRow, orderDeleted).Scan(&n)
	return n > 0, err
}

// issuerReady says whether installRow's gateway took the policy for
// audience ("" is never ready).
func (s *Store) issuerReady(installRow, audience string) (bool, error) {
	if audience == "" {
		return false, nil
	}
	var n int
	err := s.db.QueryRow(`SELECT count(*) FROM mcp_gateways WHERE install_row = ? AND audience = ? AND issuer_set_at IS NOT NULL`, installRow, audience).Scan(&n)
	return n > 0, err
}

// clearIssuerSet marks installRow's gateway as not taking the policy: no
// token is made for it until it is sent again.
func (s *Store) clearIssuerSet(installRow string) error {
	_, err := s.db.Exec(`UPDATE mcp_gateways SET issuer_set_at = NULL WHERE install_row = ?`, installRow)
	return err
}

// endGatewaySignIn, in one transaction, marks installRow's gateway as not
// taking the policy and revokes every live grant for it, with their
// refresh tokens. It returns how many grants it ended.
func (s *Store) endGatewaySignIn(installRow string, at time.Time) (int, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE mcp_gateways SET issuer_set_at = NULL WHERE install_row = ?`, installRow); err != nil {
		return 0, err
	}
	const ofGateway = `SELECT g.id FROM mcp_grants g JOIN mcp_gateways w ON w.id = g.gateway_id WHERE w.install_row = ?`
	if _, err := tx.Exec(`DELETE FROM mcp_refresh_tokens WHERE grant_id IN (`+ofGateway+`)`, installRow); err != nil {
		return 0, err
	}
	res, err := tx.Exec(`UPDATE mcp_grants SET revoked_at = ? WHERE revoked_at IS NULL AND id IN (`+ofGateway+`)`, ts(at), installRow)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	return int(n), tx.Commit()
}
