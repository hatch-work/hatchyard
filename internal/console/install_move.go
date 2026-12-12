package console

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
)

// Moving a workspace to a new address: when `hatchyard move --domain`
// has moved a server's gateway, building blocks and app hosts to a new
// domain, a site admin tells the console here. It is not a customer
// feature: only site admins see the form, and anyone else gets "Page not
// found".

// moveURL checks a new gateway address for a move: https, a real domain
// name (never one made from the server's IP), and a host that starts with
// "yard.". It returns the address as it is stored and the domain after
// "yard.", or a plain sentence saying what is wrong.
func moveURL(raw string) (gwURL, domain, problem string) {
	const rule = "Enter the gateway's new address as https://yard.<domain>, such as https://yard.example.com."
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > maxGatewayURL {
		return "", "", rule
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" ||
		u.Port() != "" || strings.Trim(u.EscapedPath(), "/") != "" {
		return "", "", rule + " Only https is accepted, with nothing after the name."
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if ipBasedHost(host) {
		return "", "", "That address is made from the server's IP. A workspace moves only to a name of its own, such as https://yard.example.com."
	}
	domain, ok := strings.CutPrefix(host, "yard.")
	if !ok || domain == "" || !hostShownRe.MatchString(host) || !strings.Contains(domain, ".") {
		return "", "", rule + " The name must start with yard."
	}
	return "https://" + host, domain, ""
}

// installMove records that the workspace's gateway now answers at a new
// address. The new address must answer with the install's stored operator
// key and the same gateway install id the console has; otherwise nothing
// is saved.
func (s *Server) installMove(w http.ResponseWriter, r *http.Request, in *Install) {
	st := stateOf(r)
	if st.account == nil || !st.account.Admin {
		s.message(w, http.StatusNotFound, "Page not found", "There is no page at this address. Go to the start page.")
		return
	}
	again := func(status int, msg string) {
		s.renderSettings(w, r, status, in, msg+" Nothing was saved.", "", in.Name, nil)
	}
	gwURL, domain, problem := moveURL(r.PostForm.Get("url"))
	if problem != "" {
		again(http.StatusBadRequest, problem)
		return
	}
	if gwURL == in.URL {
		again(http.StatusBadRequest, "The workspace already uses that address.")
		return
	}
	key, err := s.sealer.Open(in.ID, in.SealedKey)
	if err != nil {
		s.log.WarnContext(r.Context(), "the stored operator key could not be opened for a move", "install_id", in.ID)
		again(http.StatusConflict, "The console could not open this workspace's stored operator key, so it cannot check the new address.")
		return
	}
	cp, other := s.checkMovedGateway(r.Context(), in, string(key), gwURL)
	if cp != nil {
		s.audit(st.account.ID, "install_move_check_failed", "install "+in.ID)
		again(cp.status, cp.msg)
		return
	}
	if other {
		s.audit(st.account.ID, "install_move_refused", "install "+in.ID+": another gateway answers at the new address")
		again(http.StatusConflict, "A different workspace answers at that address: its install id is not this workspace's.")
		return
	}
	err = s.recordMove(st.account.ID, in, gwURL, domain)
	if errors.Is(err, ErrNotFound) {
		again(http.StatusConflict, "The workspace changed while its new address was checked. Open its settings again and retry.")
		return
	}
	if err != nil {
		panic(err)
	}
	fresh, err := s.loadInstall(r.Context(), in.TeamID, in.ID)
	if err != nil {
		panic(err)
	}
	s.renderInstallEditNotice(w, r, &fresh, "The workspace now uses "+domain+".")
}

// checkMovedGateway checks the gateway at in's new address gwURL with the
// install's operator key: cp says why it could not be read, and other
// that it answers with another install id. Both nil and false: it is the
// same gateway. Shared by the move form and check-ins (checkin.go).
func (s *Server) checkMovedGateway(ctx context.Context, in *Install, key, gwURL string) (cp *checkProblem, other bool) {
	moved := *in
	moved.URL = gwURL
	ctx, cancel := context.WithTimeout(ctx, 3*gatewayTimeout)
	defer cancel()
	gwID, cp := checkGatewayWith(ctx, s.installGateway(&moved, key))
	if cp != nil {
		return cp, false
	}
	return nil, gwID != in.InstallID
}

// recordMove saves in's new, checked address gwURL (domain is the part
// after "yard."). The old address's domain, when it was a name of its own,
// is cleared from what is kept under it; a base domain made from an IP is
// cleared. ErrNotFound: the install changed meanwhile.
func (s *Server) recordMove(accountID int64, in *Install, gwURL, domain string) error {
	oldDomain, oldIPBased := stackDomainOf(in.URL)
	if oldIPBased {
		oldDomain = ""
	}
	clearBase := in.BaseDomain != "" && ipBasedHost(in.BaseDomain)
	if err := s.store.MoveInstall(accountID, in.TeamID, in.ID, in.InstallID, in.URL, gwURL, oldDomain, domain, clearBase, s.now()); err != nil {
		return err
	}
	// The door's addresses under the old domain go at once (door_api.go).
	s.recheckDoorRedirects(context.Background(), in.TeamID, in.InstallID)
	return nil
}
