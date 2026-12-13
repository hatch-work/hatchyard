package console

// The front door's calls to the console (door_client.go): a gateway reads
// its team's members (GET /api/door/members) and registers the addresses
// of its private apps (PUT /api/door/hosts). Each authenticates with its
// door client, HTTP Basic gw-<n>:<secret>, n the install query parameter:
// the secret's hash is compared in constant time with the current and the
// previous one, as at the token endpoint, and wrong secrets count against
// the address the same way. A door client may call only for its own
// server, and at most doorCallsPerMinute times a minute.

import (
	"context"
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

const (
	// doorCallsPerMinute caps one door client's calls. The gateway reads
	// the members every five minutes and sends its hosts every ten, or on
	// a change.
	doorCallsPerMinute = 60
	// maxDoorHosts is the most hosts one PUT may register.
	maxDoorHosts = 1000
	// doorCallbackPath is where the door finishes a sign-in on an app's
	// own address.
	doorCallbackPath = model.DoorPrefix + "callback"
)

// dnsLabelRE is one label of a host name, lower case.
var dnsLabelRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// writeDoorError answers a door call's refusal: {"error": msg}.
func writeDoorError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

// doorCaller authenticates a door call, or answers the refusal and
// reports false: the client's credentials, then that it is the door client
// of the install the query names, then that server's sign-in.
func (s *Server) doorCaller(w http.ResponseWriter, r *http.Request) (doorGateway, bool) {
	w.Header().Set("Cache-Control", "no-store")
	client, ok := s.clientForEndpoint(w, r)
	if !ok {
		return doorGateway{}, false
	}
	raw, one := oneParam(r.URL.Query(), "install")
	id, err := strconv.ParseInt(raw, 10, 64)
	if !one || err != nil || id <= 0 || !isDoorClientID(client.ID) || client.ID != doorClientID(id) {
		writeDoorError(w, http.StatusForbidden, "this client may only call for its own server")
		return doorGateway{}, false
	}
	if !s.doorCalls.take(client.ID, s.now()) {
		w.Header().Set("Retry-After", "60")
		writeDoorError(w, http.StatusTooManyRequests, "too many calls; try again in a minute")
		return doorGateway{}, false
	}
	d, err := s.store.doorGatewayOf(id)
	if errors.Is(err, ErrNotFound) {
		writeDoorError(w, http.StatusNotFound, "sign-in for this server is not on")
		return doorGateway{}, false
	}
	if err != nil {
		s.log.ErrorContext(r.Context(), "a front door call could not be answered", "err", err)
		writeDoorError(w, http.StatusInternalServerError, "the console could not answer; try again in a minute")
		return doorGateway{}, false
	}
	return d, true
}

// doorMembersAPI is GET /api/door/members?install=<n>: the members of the
// server's team, with their account id, name, email and role.
func (s *Server) doorMembersAPI(w http.ResponseWriter, r *http.Request) {
	d, ok := s.doorCaller(w, r)
	if !ok {
		return
	}
	ms, err := s.store.doorMembers(d.TeamID, s.now())
	if err != nil {
		s.log.ErrorContext(r.Context(), "a team's members could not be read for its front door", "err", err)
		writeDoorError(w, http.StatusInternalServerError, "the console could not answer; try again in a minute")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(struct {
		Members []doorMember `json:"members"`
	}{ms})
}

// doorHostsAPI is PUT /api/door/hosts?install=<n> {hosts: [...]}: the
// hosts of the server's private apps. Each host the team may use (see
// doorHostOK) becomes a redirect address of the door client,
// https://<host>/.hatchyard/door/callback; the client's list becomes
// exactly those. Every other host is refused and listed in the answer.
func (s *Server) doorHostsAPI(w http.ResponseWriter, r *http.Request) {
	d, ok := s.doorCaller(w, r)
	if !ok {
		return
	}
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		writeDoorError(w, http.StatusUnsupportedMediaType, "send the hosts as JSON")
		return
	}
	var in struct {
		Hosts []string `json:"hosts"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeDoorError(w, http.StatusBadRequest, "the body must be {\"hosts\": [...]}")
		return
	}
	if len(in.Hosts) > maxDoorHosts {
		writeDoorError(w, http.StatusBadRequest, "at most "+strconv.Itoa(maxDoorHosts)+" hosts")
		return
	}
	accepted, refused := []string{}, []string{}
	var uris []string
	for _, h := range in.Hosts {
		if slices.Contains(accepted, h) || slices.Contains(refused, h) {
			continue
		}
		ok, err := s.doorHostOK(&d.Install, h)
		if err != nil {
			s.log.ErrorContext(r.Context(), "a front door host could not be checked", "err", err)
			writeDoorError(w, http.StatusInternalServerError, "the console could not answer; try again in a minute")
			return
		}
		if !ok {
			refused = append(refused, h)
			continue
		}
		accepted = append(accepted, h)
		uris = append(uris, "https://"+h+doorCallbackPath)
	}
	slices.Sort(uris)
	if err := s.store.setDoorRedirects(d.ClientID, uris); err != nil {
		s.log.ErrorContext(r.Context(), "a front door's addresses could not be saved", "err", err)
		writeDoorError(w, http.StatusInternalServerError, "the console could not answer; try again in a minute")
		return
	}
	if len(refused) > 0 {
		// The hosts are the gateway's, not a person's: safe to log, and the
		// operator needs to see which.
		s.log.WarnContext(r.Context(), "a server asked to register hosts its team does not own for sign-in; they were refused",
			"install", d.InstallRow, "refused", capLen(strings.Join(refused, ","), 500))
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(struct {
		Hosts   []string `json:"hosts"`
		Refused []string `json:"refused"`
	}{accepted, refused})
}

// doorHostOK says whether host may be a redirect address of in's door: a
// lower-case host name that is one app name under the workspace's own
// domain or its verified base domain, or a domain the team proved it owns.
// The console's own name, the gateway's, the setup host and any name made
// from an IP address never are.
func (s *Server) doorHostOK(in *Install, host string) (bool, error) {
	if len(host) > 253 || host != strings.ToLower(host) || strings.Count(host, ".") < 1 || ipBasedHost(host) {
		return false, nil
	}
	for _, l := range strings.Split(host, ".") {
		if !dnsLabelRE.MatchString(l) {
			return false, nil
		}
	}
	if u, err := url.Parse(s.publicURL); err == nil && strings.EqualFold(u.Hostname(), host) {
		return false, nil
	}
	if u, err := url.Parse(in.URL); err == nil && strings.EqualFold(u.Hostname(), host) {
		return false, nil
	}
	domain, ipBased := stackDomainOf(in.URL)
	if !ipBased && domain != "" {
		if host == gateway.SetupHost(domain) {
			return false, nil
		}
		if l, ok := strings.CutSuffix(host, "."+domain); ok && !strings.Contains(l, ".") {
			return true, nil
		}
	}
	if in.BaseDomain != "" && in.BaseVerified {
		if l, ok := strings.CutSuffix(host, "."+in.BaseDomain); ok && !strings.Contains(l, ".") {
			return true, nil
		}
	}
	return s.store.DomainVerified(in.TeamID, host)
}

// recheckDoorRedirects drops, at once, every door redirect address that
// no longer passes doorHostOK: a verified domain was removed, a base
// domain changed, or a server moved to a new domain. Each door client of
// team teamID's servers, and of every server row of stack stackID (a move
// changes them all), is checked. The door registers its hosts again
// within ten minutes; until then an address dropped here cannot sign in.
// The servers' app clients are checked the same way (recheckAppRedirects).
// A failure is logged.
func (s *Server) recheckDoorRedirects(ctx context.Context, teamID int64, stackID string) {
	rows, err := s.store.db.Query(`SELECT d.client_id, i.id, i.team_id FROM door_clients d
		JOIN mcp_gateways g ON g.id = d.gateway_id JOIN installs i ON i.id = g.install_row
		WHERE i.team_id = ? OR i.install_id = ?`, teamID, stackID)
	if err != nil {
		s.logFrom(ctx).Error("the door's sign-in addresses could not be read", "err", err)
		return
	}
	type door struct {
		client, row string
		team        int64
	}
	var ds []door
	for rows.Next() {
		var d door
		if err := rows.Scan(&d.client, &d.row, &d.team); err != nil {
			rows.Close()
			s.logFrom(ctx).Error("the door's sign-in addresses could not be read", "err", err)
			return
		}
		ds = append(ds, d)
	}
	rows.Close()
	for _, d := range ds {
		if err := s.recheckDoor(d.client, d.row, d.team); err != nil {
			s.logFrom(ctx).Error("a door's sign-in addresses could not be checked again", "err", err)
		}
	}
	s.recheckAppRedirects(ctx, teamID, stackID)
}

// recheckDoor keeps those of door client clientID's redirect addresses
// that still pass doorHostOK for install row of team.
func (s *Server) recheckDoor(clientID, row string, team int64) error {
	in, err := s.store.Install(team, row)
	if err != nil {
		return err
	}
	c, err := s.store.OAuthClient(clientID)
	if err != nil {
		return err
	}
	var keep []string
	for _, u := range c.RedirectURIs {
		host, ok := strings.CutPrefix(u, "https://")
		if ok {
			host, ok = strings.CutSuffix(host, doorCallbackPath)
		}
		if !ok {
			continue
		}
		if good, err := s.doorHostOK(&in, host); err != nil {
			return err
		} else if good {
			keep = append(keep, u)
		}
	}
	if len(keep) == len(c.RedirectURIs) {
		return nil
	}
	return s.store.setDoorRedirects(clientID, keep)
}
