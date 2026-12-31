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
			return &signInSetting{Hosted: hosted, On: on, Ready: ready, Blocked: s.signInBlocked(in)}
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
	g, err := s.pushIssuer(r.Context(), *in, false)
	if err != nil || g.SetAt.IsZero() {
		if err2 := s.store.setInstallSignIn(in.TeamID, in.ID, false); err2 != nil && !errors.Is(err2, ErrNotFound) {
			panic(err2)
		}
		if err2 := s.store.clearIssuerSet(in.ID); err2 != nil {
			panic(err2)
		}
		// The gateway may have taken the policy before the failure (an
		// answer lost on the way back): take it back, when it is ours.
		if err != nil && !errors.Is(err, errForeignIssuer) {
			if err2 := s.clearOwnIssuer(r.Context(), in); err2 != nil {
				s.log.WarnContext(r.Context(), "a policy a failed turn-on may have left could not be cleared", "install_id", in.ID, "err", err2)
			}
		}
		var msg string
		if err != nil {
			s.log.WarnContext(r.Context(), "a workspace could not be told to accept sign-in tokens", "install_id", in.ID, "err", err)
			msg = s.signInGatewayProblem(r.Context(), in, err)
		} else {
			msg = s.signInNotKnown(r.Context(), in)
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
	// The front door's client ends with it: nobody signs in to the
	// server's private apps until sign-in is on again (door_client.go).
	if err := s.endDoor(r.Context(), in); err != nil {
		s.log.WarnContext(r.Context(), "the front door of a workspace whose sign-in was turned off could not be cleared on its gateway", "install_id", in.ID, "err", err)
	}
	// Only a policy this console set for this workspace is cleared: one
	// for another issuer is not the console's to remove.
	gwErr := s.clearOwnIssuer(r.Context(), in)
	cleared := gwErr == nil
	detail := "install " + in.ID + ": " + strconv.Itoa(ended) + " signed-in apps disconnected"
	if !cleared {
		detail += "; the gateway could not be told"
	}
	s.audit(accountID, "gateway_signin_off", detail)
	apps := "No app had signed in on a Hatchyard page."
	switch ended {
	case 0:
	case 1:
		apps = "1 app that signed in on a Hatchyard page was disconnected."
	default:
		apps = strconv.Itoa(ended) + " apps that signed in on a Hatchyard page were disconnected."
	}
	apps += " No app, Hatch included, gets a new sign-in token for it."
	if !cleared {
		s.log.WarnContext(r.Context(), "a workspace's gateway could not be told to stop accepting sign-in tokens", "install_id", in.ID, "err", gwErr)
		s.renderInstallEditNotice(w, r, in, "Sign-in is off: the console makes no more sign-in tokens for this workspace. "+apps+
			" "+s.signInGatewayProblem(r.Context(), in, gwErr)+" Tokens already given out stop working within 10 minutes. To clear the gateway's setting too, turn sign-in off again once it answers.")
		return
	}
	s.renderInstallEditNotice(w, r, in, "Sign-in is off. "+apps+" AI apps connect to this workspace with API keys only.")
}

// clearOwnIssuer clears in's gateway's trusted issuer policy when it is
// the one this console set for in (its issuer and install id); any other
// policy, or none, is left as it is.
func (s *Server) clearOwnIssuer(ctx context.Context, in *Install) error {
	var id int64
	err := s.store.db.QueryRow(`SELECT id FROM mcp_gateways WHERE install_row = ?`, in.ID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		// Never pushed: the console set nothing there.
		return nil
	}
	if err != nil {
		return err
	}
	c, ok := s.installClient(in)
	if !ok {
		return errKeyUnopened
	}
	ctx, cancel := context.WithTimeout(ctx, gatewayTimeout)
	defer cancel()
	have, err := c.TrustedIssuer(ctx)
	if err != nil {
		if client.StatusCode(err) == http.StatusNotFound {
			return nil
		}
		return err
	}
	if have == nil || have.Issuer != s.publicURL || have.InstallID != id {
		return nil
	}
	if err := c.ClearTrustedIssuer(ctx); err != nil && client.StatusCode(err) != http.StatusNotFound {
		return err
	}
	return nil
}

// signInKeyRefused is the sign-in answer for a gateway that refused the
// operator key the console keeps.
const signInKeyRefused = "The gateway refused the operator key the console keeps. Reconnect the workspace with a current operator key, then try again."

// signInGatewayProblem says in plain words why in's gateway did not take a
// sign-in change.
func (s *Server) signInGatewayProblem(ctx context.Context, in *Install, err error) string {
	if errors.Is(err, errKeyUnopened) {
		return keyUnreadable
	}
	if errors.Is(err, errForeignIssuer) {
		return "This workspace's gateway already accepts sign-in tokens from another console, or for another entry of this same server here. The console does not change that. Its operator can clear it with DELETE /api/admin/trusted-issuer, then turn sign-in on here."
	}
	switch gatewayProblem(err) {
	case problemKey:
		return signInKeyRefused
	case problemUnreachable:
		return "The console could not reach the gateway at this workspace's saved address" + savedAddress(in.URL) + ". Check that the server is running and try again in a minute. " + movedHint
	}
	msg := "The gateway did not take the change. Try again in a minute."
	if u := s.serverUpgradeFor(ctx, in); u != nil && u.CanUpgrade {
		msg += " If it keeps failing, upgrade the server to " + u.To + " with Upgrade server under Hatchyard version on this page."
	} else if u != nil && u.Manual != "" {
		msg += " If it keeps failing, upgrade the server: " + manualUpgrade + "."
	}
	return msg
}

// movedHint is what to do when a workspace's server moved to a new domain
// and the console still holds its old address.
const movedHint = `If the server moved to a new domain, a site admin saves its new address under "Moved to a new address" on this page.`

// signInNotKnown says why in's gateway answered the sign-in setting with
// 404, as a gateway older than sign-in does. Something else at the saved
// address may answer every path so, as a web server at a domain the
// server has left does: the gateway is asked who it is (GET /api/install)
// before the console says it is too old.
func (s *Server) signInNotKnown(ctx context.Context, in *Install) string {
	c, ok := s.installClient(in)
	if !ok {
		return keyUnreadable
	}
	readCtx, cancel := context.WithTimeout(ctx, gatewayTimeout)
	defer cancel()
	info, err := c.Install(readCtx)
	if err != nil {
		s.log.WarnContext(ctx, "a workspace's gateway did not answer at its saved address after refusing the sign-in setting", "install_id", in.ID, "err", err)
		if errors.Is(err, errKeyUnopened) {
			return keyUnreadable
		}
		if gatewayProblem(err) == problemKey {
			return signInKeyRefused
		}
		return "The console cannot reach this workspace's gateway at its saved address" + savedAddress(in.URL) + ". " + movedHint + " Then turn sign-in on again."
	}
	v := info.Version
	pin := s.upgradePin()
	runs := "Hatchyard " + v
	switch {
	case v == "":
		runs = "a Hatchyard release older than " + upgradeSince
	case !releaseVersion.MatchString(v):
		runs = "a local build of Hatchyard"
	}
	switch {
	case pin != "" && versionAtLeast(v, pin):
		// As new as this console, so it knows sign-in: something in front
		// of it hides the setting.
		return "This workspace's gateway runs " + runs + ", but did not take the sign-in setting: something in front of the gateway may block /api/admin/trusted-issuer. Check the server's proxy settings, then turn sign-in on again."
	case pin != "" && versionAtLeast(v, upgradeSince):
		if u := s.serverUpgradeFor(ctx, in); u != nil && u.Open != "" {
			return "This workspace's gateway runs " + runs + ", which is too old for sign-in. Its upgrade to " + u.Open + " is in progress; turn sign-in on again once it is done."
		} else if u != nil && u.CanUpgrade {
			return "This workspace's gateway runs " + runs + ", which is too old for sign-in. Upgrade it to " + pin + " with Upgrade server under Hatchyard version on this page, then turn sign-in on again."
		}
	}
	return "This workspace's gateway runs " + runs + ", which is too old for sign-in. Upgrade the server: " + manualUpgrade + ". Then turn sign-in on again."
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
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`UPDATE installs SET mcp_signin = ? WHERE id = ? AND team_id = ?`, v, installRow, teamID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	// Off on a server added by hand: its ACME credential goes too (an
	// ordered server keeps sign-in, and its credential, through its order).
	if !on {
		if _, err := tx.Exec(`DELETE FROM acme_credentials WHERE install_row = ?
			AND NOT EXISTS (SELECT 1 FROM orders o WHERE o.install_row = ? AND o.state != ?)`, installRow, installRow, orderDeleted); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// signInStateOf says whether a live order registered installRow
// (ordered) and whether a team admin turned sign-in on for it (optedIn).
func (s *Store) signInStateOf(installRow string) (ordered, optedIn bool, err error) {
	var o, on int
	err = s.db.QueryRow(`SELECT i.mcp_signin, EXISTS (SELECT 1 FROM orders o WHERE o.install_row = i.id AND o.state != ?)
		FROM installs i WHERE i.id = ?`, orderDeleted, installRow).Scan(&on, &o)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	}
	return o == 1, on == 1, err
}

// audienceTakenElsewhere says whether another of this console's gateway
// rows with g's address holds the policy: the same server added twice.
func (s *Store) audienceTakenElsewhere(g mcpGateway) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT count(*) FROM mcp_gateways WHERE audience = ? AND id != ? AND issuer_set_at IS NOT NULL`, g.Audience, g.ID).Scan(&n)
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
