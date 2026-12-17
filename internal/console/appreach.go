package console

// Who can reach it: the app page's card where a team admin chooses whether
// anyone can reach the app, or only the networks they list (a client's
// office, for example). Everyone else sees it read-only. The workspace
// does the work (PATCH /api/apps/{id}, client.SetAppAllow): it checks the
// list, saves it, and deploys the app again so it applies. A workspace too
// old to know the choice answers without it, and one that cannot apply it
// (a server without a domain) says so with allow_fixed: either hides the
// card.
//
// Each button posts one change, worked out here from the list the
// workspace has now: Save (the choice), Add (one network) or Remove (one
// network). Choosing "Anyone" clears the list; choosing "Only these
// networks" with nothing listed means nobody can reach the app until a
// network is added.

import (
	"context"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

// The card's words: each choice's one line under it, and the fold that
// holds the add form while the app is not on Only these networks.
const (
	reachAnyoneNote   = "Anyone on the internet who has its address."
	reachNetworksNote = "Only the networks you list, such as an office."
	reachPrivateNote  = "Only people in an office with your connector, or on your VPN."
	reachAddLabel     = "Add a network"
)

// reachBox is the card.
type reachBox struct {
	// Restricted: only the listed networks can reach the app.
	Restricted bool
	Rows       []reachRow
	// CanEdit: a team admin of the team that added the app.
	CanEdit bool
	// Action is where the card's forms post.
	Action string
	// Door: the workspace knows who may open the app (the front door,
	// appdoor.go); Members: Team members only is chosen.
	Door, Members bool
	// DoorOff, when set, says why Team members only cannot be chosen now,
	// and DoorHref is the setting that turns it on ("" for none).
	DoorOff, DoorHref string
	// People: only the people ticked, and the team's admins, may open it.
	People     bool
	PeopleRows []reachPerson
	// History is the app's requests to open it of the last 90 days, for
	// team admins.
	History []accessLine
	// Private: only the team's private network can reach the app.
	// NetChoice offers that choice (the network is on, or the app already
	// is private); NetReady says it may be chosen (a connector or a VPN
	// device exists), else NetNone says why not. PrivateLabel and
	// PrivateValue are the choice's words and form value (network.go).
	Private, NetChoice, NetReady        bool
	NetNone, PrivateLabel, PrivateValue string
	// NetLocked: the app is private and its server's release has no
	// network (or is not known): the choice stays, and can't be changed.
	NetLocked bool
	// MoveOut, on a private app, says adding a network moves it to Only
	// these networks: the add form then asks for that choice.
	MoveOut string
	// Point, on a private app, are the lines for its names the console
	// does not keep: the team points each at its office (privnames.go).
	Point []string
	// The card's words (the const block above).
	AnyoneNote, NetworksNote, PrivateNote, AddLabel string
}

// reachRow is one network: its address or range and its name.
type reachRow struct{ CIDR, Label string }

// reachBoxOf draws the card for app a, or nil when it is hidden: the app
// is removed, or the workspace is too old to answer the choice.
func (s *Server) reachBoxOf(r *http.Request, in *Install, a gateway.App, ours bool) *reachBox {
	if a.AllowMode == "" || a.AllowFixed || appGone(a.State) || !isInstallID(a.ID) {
		return nil
	}
	b := &reachBox{Restricted: a.AllowMode == gateway.AllowNetworks, CanEdit: ours && s.canAdmin(r),
		Action: "/installs/" + in.ID + "/apps/" + a.ID + "/reach", Private: a.AllowMode == client.AllowTunnel,
		PrivateLabel: netReachChoice, PrivateValue: reachPrivateValue,
		AnyoneNote: reachAnyoneNote, NetworksNote: reachNetworksNote, PrivateNote: reachPrivateNote, AddLabel: reachAddLabel}
	b.NetChoice, b.NetReady = s.reachNetOf(r.Context(), in, a)
	if b.NetChoice && !b.NetReady {
		b.NetNone = netNoDevicesText
	}
	if b.NetLocked = netLocked(r.Context(), s, in, a); b.NetLocked {
		b.NetNone = netLockedText
	}
	if b.Private {
		b.MoveOut = netMoveOutText(a.Name)
		b.Point = s.privatePointLines(r.Context(), in, a)
	}
	for _, e := range a.AllowFrom {
		b.Rows = append(b.Rows, reachRow{CIDR: e.CIDR, Label: e.Label})
	}
	s.doorBoxOf(r, in, a, b)
	return b
}

// appReach saves one change to who can reach the app. Only a team admin of
// the team that added it may; the CSRF token was checked before this runs.
func (s *Server) appReach(w http.ResponseWriter, r *http.Request, in *Install) {
	if !s.canAdmin(r) {
		s.message(w, http.StatusForbidden, "Only team admins can do this",
			"Only a team admin can change who can reach an app. Ask one of them. Nothing was changed.")
		return
	}
	c, a, ok := s.loadOurApp(w, r, in)
	if !ok {
		return
	}
	if appGone(a.State) {
		s.appNotFound(w)
		return
	}
	if a.AllowMode == "" || a.AllowFixed {
		s.renderApp(w, r, in, c, a, http.StatusConflict, oldGatewayText, "")
		return
	}
	switch action := r.PostForm.Get("action"); {
	case netLocked(r.Context(), s, in, a) && (action == "mode" || action == "add" || action == "remove"):
		s.renderApp(w, r, in, c, a, http.StatusConflict, netLockedText+" Nothing was changed.", "")
		return
	}
	mode, list := a.AllowMode, slices.Clone(a.AllowFrom)
	switch r.PostForm.Get("action") {
	case "who":
		s.reachWho(w, r, in, c, a)
		return
	case "people":
		s.reachPeople(w, r, in, c, a)
		return
	case "mode":
		switch r.PostForm.Get("mode") {
		case gateway.AllowAnyone:
			mode, list = gateway.AllowAnyone, nil
		case gateway.AllowNetworks:
			mode = gateway.AllowNetworks
		case reachPrivateValue:
			if !s.reachPrivateOK(w, r, in, c, a) {
				return
			}
			mode, list = client.AllowTunnel, nil
		default:
			s.renderApp(w, r, in, c, a, http.StatusBadRequest, "Choose Anyone or Only these networks. Nothing was changed.", "")
			return
		}
	case "add":
		cidr := strings.TrimSpace(r.PostForm.Get("cidr"))
		if cidr == "" {
			s.renderApp(w, r, in, c, a, http.StatusBadRequest, "Type a network address or range first, for example 203.0.113.0/24. Nothing was changed.", "")
			return
		}
		if a.AllowMode == client.AllowTunnel && r.PostForm.Get("mode") != gateway.AllowNetworks {
			// It would loosen a private app: only when chosen.
			s.renderApp(w, r, in, c, a, http.StatusBadRequest, netMoveOutRefusal, "")
			return
		}
		mode = gateway.AllowNetworks
		list = append(list, gateway.AllowEntry{CIDR: cidr, Label: strings.TrimSpace(r.PostForm.Get("label"))})
	case "remove":
		cidr := r.PostForm.Get("cidr")
		list = slices.DeleteFunc(list, func(e gateway.AllowEntry) bool { return e.CIDR == cidr })
	default:
		s.renderApp(w, r, in, c, a, http.StatusBadRequest, "Nothing was changed.", "")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), gatewayTimeout)
	defer cancel()
	res, err := c.SetAppAllow(ctx, a.ID, mode, list)
	if err != nil {
		status, msg := s.reachProblem(r, in, a, err)
		s.renderApp(w, r, in, c, a, status, msg, "")
		return
	}
	s.audit(stateOf(r).account.ID, "app_reach", "stack "+in.InstallID+" app "+a.ID+" "+mode+" "+reachCount(len(list)))
	s.privateReachChanged(ctx, in, a, mode) // the app's name follows it (privnames.go)
	s.freshDrop(in.ID)
	s.readsDrop(in.ID)
	http.Redirect(w, r, "/installs/"+in.ID+"/apps/"+a.ID+"?done="+reachDone(res.Applies), http.StatusSeeOther)
}

// netLocked says app a is reached only through the private network while
// in's server release has none, or is not known: nothing may change how
// it is reached until the server is updated.
func netLocked(ctx context.Context, s *Server, in *Install, a gateway.App) bool {
	return a.AllowMode == client.AllowTunnel && !s.networkReady(ctx, in)
}

// reachNetOf says whether the card offers Only through your network
// (choice: the private network is on, or the app already is private) and
// whether it may be chosen (ready: the network is on and has a connector
// or a VPN device). A team whose network is off, by the console's copy,
// costs no gateway call.
func (s *Server) reachNetOf(ctx context.Context, in *Install, a gateway.App) (choice, ready bool) {
	private := a.AllowMode == client.AllowTunnel
	if private && !s.networkReady(ctx, in) {
		return true, false // stays shown and chosen: never public by accident
	}
	if !s.networkReady(ctx, in) || !private && !s.store.networkOn(in.ID) {
		return false, false
	}
	n, err := s.readNetwork(ctx, in, true)
	if err != nil {
		return private, false
	}
	return n.Enabled || private, n.Enabled && len(n.Connectors)+len(n.People) > 0
}

// reachPrivateOK checks app a may be made reachable only through the
// private network now; else it draws the app page with why, and false.
func (s *Server) reachPrivateOK(w http.ResponseWriter, r *http.Request, in *Install, c *client.Client, a gateway.App) bool {
	if a.AllowMode == client.AllowTunnel {
		return true
	}
	choice, ready := s.reachNetOf(r.Context(), in, a)
	switch {
	case !choice:
		s.renderApp(w, r, in, c, a, http.StatusConflict, netOffText+" Nothing was changed.", "")
	case !ready:
		s.renderApp(w, r, in, c, a, http.StatusConflict, netNoDevicesText+" Nothing was changed.", "")
	default:
		return true
	}
	return false
}

// reachProblem is the status and sentence for a change the workspace
// refused: its own words for a list it would not take (they name only the
// address the member typed) and for a stopped app, else the page's usual
// sentences.
func (s *Server) reachProblem(r *http.Request, in *Install, a gateway.App, err error) (int, string) {
	if client.Reason(err) == gateway.ReasonAppStopped {
		return http.StatusConflict, sentence(client.RefusalText(err)) + " Nothing was changed."
	}
	if client.StatusCode(err) == http.StatusBadRequest {
		if t := client.RefusalText(err); t != "" {
			return http.StatusBadRequest, sentence(t) + " Nothing was changed."
		}
	}
	if client.StatusCode(err) == http.StatusNotFound || client.StatusCode(err) == http.StatusMethodNotAllowed {
		return http.StatusConflict, oldGatewayText
	}
	return s.appGatewayProblem(r, in, err)
}

// reachCount is "n networks" for the audit line.
func reachCount(n int) string {
	if n == 1 {
		return "1 network"
	}
	return strconv.Itoa(n) + " networks"
}

// reachDone is the notice key for when the workspace says a change
// applies (gateway.AllowApplies*).
func reachDone(applies string) string {
	switch applies {
	case gateway.AllowUnchanged:
		return "reach-same"
	case gateway.AllowAppliesOnInstall:
		return "reach-install"
	}
	return "reach-saved"
}

// reachNotice is the app page's notice after a change (controlNotice).
func reachNotice(done, name string) string {
	switch done {
	case "reach-saved":
		return "Saved. It applies to " + name + " in about a minute."
	case "reach-same":
		return "Nothing changed."
	case "reach-install":
		return "Saved. It applies when " + name + " is installed."
	case "people-saved":
		return "Saved. It applies to " + name + " at once."
	case "signin-on":
		return "Personal sign-in is turning on. " + name + " restarts for about a minute."
	case "signin-off":
		return "Personal sign-in is turning off. " + name + " restarts for about a minute."
	case "roles-saved":
		return "Saved. A new role applies the next time that person signs in to " + name + "."
	}
	return ""
}
