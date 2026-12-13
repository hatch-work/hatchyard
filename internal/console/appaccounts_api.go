package console

// A server asks for the sign-in client of one of its apps or bundles when a
// team admin turns personal sign-in on there (PUT /api/door/app-client),
// and turns it off again (DELETE). Both are door calls (door_api.go): HTTP
// Basic gw-<n>, ?install=<n>, for its own server only, capped per client.
// The client may redirect only to https://<host><path> for the hosts the
// team owns (doorHostOK) and the paths the app's recipe names.

import (
	"context"
	"encoding/json"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

const (
	// maxAppRedirectPaths and maxAppHosts bound one app client's redirect
	// addresses: at most 4 paths on at most 16 hosts.
	maxAppRedirectPaths = 4
	maxAppHosts         = 16
	// maxAppRedirectPath is the longest redirect path.
	maxAppRedirectPath = 200
)

// appRedirectPathOK says whether p may be an app's redirect path: it
// starts with "/", is at most 200 printable ASCII characters with no
// whitespace, and has no "..", "?", "#" or "\".
func appRedirectPathOK(p string) bool {
	return strings.HasPrefix(p, "/") && visibleASCII(p, 1, maxAppRedirectPath) &&
		!strings.Contains(p, "..") && !strings.ContainsAny(p, "?#\\")
}

// appClientAnswer is PUT /api/door/app-client's answer. ClientSecret is
// set only when the client was made now or a new secret was asked for.
type appClientAnswer struct {
	ClientID     string   `json:"client_id"`
	ClientSecret string   `json:"client_secret,omitempty"`
	Issuer       string   `json:"issuer"`
	Hosts        []string `json:"hosts"`
	Refused      []string `json:"refused"`
}

// consoleBusy answers a store failure of a door call.
func (s *Server) consoleBusy(w http.ResponseWriter, r *http.Request, what string, err error) {
	s.log.ErrorContext(r.Context(), what, "err", err)
	writeDoorError(w, http.StatusInternalServerError, "the console could not answer; try again in a minute")
}

// appClientPutAPI is PUT /api/door/app-client?install=<n> {app,
// redirect_paths, hosts, new_secret}: it makes the app's sign-in client, or
// sets its redirect addresses and turns it on again, keeping its id. The
// addresses become exactly host x path for the hosts the team owns; the
// rest are refused and listed, and when every host is refused nothing
// changes and the answer is 400. The secret is in the answer only when
// the client was made now, or new_secret asked for a new one (the old one
// then works 24 hours more).
func (s *Server) appClientPutAPI(w http.ResponseWriter, r *http.Request) {
	d, ok := s.doorCaller(w, r)
	if !ok {
		return
	}
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		writeDoorError(w, http.StatusUnsupportedMediaType, "send the app's client as JSON")
		return
	}
	var in struct {
		App           string   `json:"app"`
		RedirectPaths []string `json:"redirect_paths"`
		Hosts         []string `json:"hosts"`
		NewSecret     bool     `json:"new_secret"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeDoorError(w, http.StatusBadRequest, "the body must be {\"app\", \"redirect_paths\", \"hosts\", \"new_secret\"}")
		return
	}
	if !appValueOK(in.App) {
		writeDoorError(w, http.StatusBadRequest, "app must be an app id (32 lower-case hex characters), bundle:gitea or bundle:jenkins")
		return
	}
	if len(in.RedirectPaths) < 1 || len(in.RedirectPaths) > maxAppRedirectPaths {
		writeDoorError(w, http.StatusBadRequest, "send 1 to "+strconv.Itoa(maxAppRedirectPaths)+" redirect paths")
		return
	}
	for _, p := range in.RedirectPaths {
		if !appRedirectPathOK(p) {
			writeDoorError(w, http.StatusBadRequest, "each redirect path must start with /, be at most "+strconv.Itoa(maxAppRedirectPath)+
				" characters, and have no spaces, .., ?, # or \\")
			return
		}
	}
	if len(in.Hosts) < 1 || len(in.Hosts) > maxAppHosts {
		writeDoorError(w, http.StatusBadRequest, "send 1 to "+strconv.Itoa(maxAppHosts)+" hosts")
		return
	}
	accepted, refused := []string{}, []string{}
	for _, h := range in.Hosts {
		if slices.Contains(accepted, h) || slices.Contains(refused, h) {
			continue
		}
		ok, err := s.doorHostOK(&d.Install, h)
		if err != nil {
			s.consoleBusy(w, r, "an app's sign-in host could not be checked", err)
			return
		}
		if ok {
			accepted = append(accepted, h)
		} else {
			refused = append(refused, h)
		}
	}
	if len(refused) > 0 {
		// The hosts are the gateway's, not a person's: safe to log.
		s.log.WarnContext(r.Context(), "a server asked for an app's sign-in on hosts its team does not own; they were refused",
			"install", d.InstallRow, "refused", capLen(strings.Join(refused, ","), 500))
	}
	if len(accepted) == 0 {
		writeDoorError(w, http.StatusBadRequest, "none of these hosts belongs to the team, so the app cannot sign people in on them")
		return
	}
	var uris []string
	for _, h := range accepted {
		for _, p := range in.RedirectPaths {
			if u := "https://" + h + p; !slices.Contains(uris, u) {
				uris = append(uris, u)
			}
		}
	}
	slices.Sort(uris)
	secret, err := randomToken()
	if err != nil {
		s.consoleBusy(w, r, "an app's sign-in secret could not be made", err)
		return
	}
	id, made, err := s.store.putAppClient(d.GatewayID, in.App, hashToken(secret), uris, s.now())
	if err != nil {
		s.consoleBusy(w, r, "an app's sign-in client could not be saved", err)
		return
	}
	out := appClientAnswer{ClientID: id, Issuer: s.publicURL, Hosts: accepted, Refused: refused}
	switch {
	case made:
		out.ClientSecret = secret
		s.audit(d.Install.AccountID, "app_client_made", "install "+d.InstallRow+", client "+id)
	case in.NewSecret:
		if out.ClientSecret, err = newClientSecret(s.store, id, s.now()); err != nil {
			s.consoleBusy(w, r, "an app's sign-in client could not get a new secret", err)
			return
		}
		s.audit(d.Install.AccountID, "app_client_rotated", "install "+d.InstallRow+", client "+id)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

// appClientDeleteAPI is DELETE /api/door/app-client?install=<n>&app=<app>:
// the app's sign-in client is turned off, which ends every sign-in it
// holds, and the app's people list is dropped. 204, also when there was no
// such client.
func (s *Server) appClientDeleteAPI(w http.ResponseWriter, r *http.Request) {
	d, ok := s.doorCaller(w, r)
	if !ok {
		return
	}
	app, one := oneParam(r.URL.Query(), "app")
	if !one || !appValueOK(app) {
		writeDoorError(w, http.StatusBadRequest, "app must be an app id (32 lower-case hex characters), bundle:gitea or bundle:jenkins")
		return
	}
	id, err := s.store.endAppClient(d.GatewayID, app, s.now())
	if err != nil {
		s.consoleBusy(w, r, "an app's sign-in client could not be turned off", err)
		return
	}
	if id != "" {
		s.audit(d.Install.AccountID, "app_client_ended", "install "+d.InstallRow+", client "+id)
	}
	w.WriteHeader(http.StatusNoContent)
}

// recheckAppRedirects keeps, for every app client of the servers
// recheckDoorRedirects names, only the redirect addresses whose host still
// passes doorHostOK. The server sends the hosts again when the app's
// addresses change; until then an address dropped here cannot sign in.
func (s *Server) recheckAppRedirects(ctx context.Context, teamID int64, stackID string) {
	rows, err := s.store.db.Query(`SELECT c.client_id, i.id, i.team_id FROM app_clients c
		JOIN mcp_gateways g ON g.id = c.gateway_id JOIN installs i ON i.id = g.install_row
		WHERE i.team_id = ? OR i.install_id = ?`, teamID, stackID)
	if err != nil {
		s.logFrom(ctx).Error("the apps' sign-in addresses could not be read", "err", err)
		return
	}
	type app struct {
		client, row string
		team        int64
	}
	var as []app
	for rows.Next() {
		var a app
		if err := rows.Scan(&a.client, &a.row, &a.team); err != nil {
			rows.Close()
			s.logFrom(ctx).Error("the apps' sign-in addresses could not be read", "err", err)
			return
		}
		as = append(as, a)
	}
	rows.Close()
	for _, a := range as {
		if err := s.recheckApp(a.client, a.row, a.team); err != nil {
			s.logFrom(ctx).Error("an app's sign-in addresses could not be checked again", "err", err)
		}
	}
}

// recheckApp keeps those of app client clientID's redirect addresses whose
// host still passes doorHostOK for install row of team.
func (s *Server) recheckApp(clientID, row string, team int64) error {
	in, err := s.store.Install(team, row)
	if err != nil {
		return err
	}
	c, err := s.store.OAuthClient(clientID)
	if err != nil {
		return err
	}
	var keep []string
	for _, raw := range c.RedirectURIs {
		u, err := url.Parse(raw)
		if err != nil || u.Scheme != "https" {
			continue
		}
		if good, err := s.doorHostOK(&in, u.Host); err != nil {
			return err
		} else if good {
			keep = append(keep, raw)
		}
	}
	if len(keep) == len(c.RedirectURIs) {
		return nil
	}
	return s.store.setDoorRedirects(clientID, keep)
}
