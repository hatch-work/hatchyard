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
	moved := *in
	moved.URL = gwURL
	ctx, cancel := context.WithTimeout(r.Context(), 3*gatewayTimeout)
	defer cancel()
	gwID, cp := checkGatewayWith(ctx, s.installGateway(&moved, string(key)))
	if cp != nil {
		s.audit(st.account.ID, "install_move_check_failed", "install "+in.ID)
		again(cp.status, cp.msg)
		return
	}
	if gwID != in.InstallID {
		s.audit(st.account.ID, "install_move_refused", "install "+in.ID+": another gateway answers at the new address")
		again(http.StatusConflict, "A different workspace answers at that address: its install id is not this workspace's.")
		return
	}
	// The old address's domain, when it was a name of its own: a base
	// domain under it, or one made from an IP, is cleared.
	oldDomain, oldIPBased := stackDomainOf(in.URL)
	if oldIPBased {
		oldDomain = ""
	}
	clearBase := in.BaseDomain != "" && ipBasedHost(in.BaseDomain)
	err = s.store.MoveInstall(st.account.ID, in.TeamID, in.ID, in.InstallID, in.URL, gwURL, oldDomain, domain, clearBase, s.now())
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
