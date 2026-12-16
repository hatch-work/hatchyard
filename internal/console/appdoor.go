package console

// Who can reach it, the front door's part (design: front door for private
// apps). On a workspace that knows the choice (the app's access is set,
// and the server can have a door: not access_fixed), the card offers:
//
//   - Anyone, or Team members only: a Hatchyard sign-in of the team is
//     needed. Only these networks stays a checkbox, so it can go with
//     either.
//   - Under Team members only: Everyone on the team (member scope "team"),
//     or Only these people ("listed"), a checklist of the team's members.
//     Team admins always pass, so they are shown ticked and always
//     included, but never stored: "listed" with nobody listed admits the
//     team's admins only.
//   - Team members only cannot be chosen before the server has its door
//     client (door_client.go): for a server added by hand, a team admin
//     turns sign-in on first, in its settings.
//
// Only a team admin may change it; the workspace applies it
// (client.SetAppAccess) and says when (applies), as with the networks.

import (
	"context"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

// The card's words for the front door.
const (
	doorTurnOnText    = "Turn on sign-in for this server first."
	doorSettingUpText = "Sign-in for this server is being set up. Try again in a few minutes."
)

// reachPerson is one member in the card's checklist.
type reachPerson struct {
	ID          int64
	Name, Email string
	// Admin: always included. Ticked: on the app's list.
	Admin, Ticked bool
}

// doorBoxOf fills in the front door's part of card b for app a, when the
// workspace knows the choice.
func (s *Server) doorBoxOf(r *http.Request, in *Install, a gateway.App, b *reachBox) {
	if a.Access == "" || a.AccessFixed {
		return
	}
	b.Door = true
	b.Members = a.Access == gateway.AccessMembers
	b.People = b.Members && a.MemberScope == gateway.MemberScopeListed
	if why, href := s.doorOff(in); why != "" {
		b.DoorOff, b.DoorHref = why, href
	}
	if b.Members {
		ms, err := s.store.doorMembers(in.TeamID, s.now())
		if err != nil {
			panic(err)
		}
		for _, m := range ms {
			name := m.Name
			if name == "" {
				name = m.Email
			}
			admin := m.Role == string(RoleAdmin)
			b.PeopleRows = append(b.PeopleRows, reachPerson{ID: m.ID, Name: name, Email: m.Email, Admin: admin,
				Ticked: admin || slices.Contains(a.Members, m.ID)})
		}
	}
	if s.canAdmin(r) {
		b.History = s.accessHistoryOf(in, a)
	}
}

// doorOff says why in's apps cannot be made Team members only now, with
// the setting that turns it on, or "" when they can.
func (s *Server) doorOff(in *Install) (why, href string) {
	_, ready, err := s.store.doorReadyFor(in.ID)
	if err != nil {
		panic(err)
	}
	if ready {
		return "", ""
	}
	ordered, err := s.store.InstallOrdered(in.TeamID, in.ID)
	if err != nil {
		panic(err)
	}
	if ordered {
		return doorSettingUpText, ""
	}
	return doorTurnOnText, "/installs/" + in.ID + "/edit"
}

// accessHistoryOf is app a's requests of the last accessHistoryDays.
func (s *Server) accessHistoryOf(in *Install, a gateway.App) []accessLine {
	reqs, err := s.store.accessHistory(in.TeamID, in.InstallID, a.ID, s.now().Add(-accessHistoryDays*24*time.Hour), accessHistoryMax)
	if err != nil {
		panic(err)
	}
	var ids []int64
	for _, q := range reqs {
		ids = append(ids, q.AccountID, q.DecidedBy)
	}
	names, err := s.store.accountNames(ids)
	if err != nil {
		panic(err)
	}
	var out []accessLine
	for _, q := range reqs {
		out = append(out, accessLineOf(q, names))
	}
	return out
}

// reachWho saves the card's first form: Anyone or Team members only, and
// the networks checkbox. Each part that changed goes to the workspace on
// its own: the networks first, then who may open it.
func (s *Server) reachWho(w http.ResponseWriter, r *http.Request, in *Install, c *client.Client, a gateway.App) {
	if a.Access == "" || a.AccessFixed {
		s.renderApp(w, r, in, c, a, http.StatusConflict, oldGatewayText, "")
		return
	}
	access := r.PostForm.Get("access")
	switch access {
	case "", gateway.AccessAnyone, gateway.AccessMembers:
	default:
		s.renderApp(w, r, in, c, a, http.StatusBadRequest, "Choose Anyone or Team members only. Nothing was changed.", "")
		return
	}
	if access == "" { // a disabled choice is not sent: keep it
		access = a.Access
	}
	if access == gateway.AccessMembers && a.Access != gateway.AccessMembers {
		if why, _ := s.doorOff(in); why != "" {
			s.renderApp(w, r, in, c, a, http.StatusConflict, why+" Nothing was changed.", "")
			return
		}
	}
	networks := r.PostForm.Get("networks") == "on"
	// Only through your network is read only where the card offers it.
	// An app already private stays so unless the form shows it drew the
	// box (private_shown) and the box was cleared: a disabled box, a form
	// from before it, or a server whose release has no network never
	// makes it public.
	private := false
	if choice, _ := s.reachNetOf(r.Context(), in, a); choice {
		private = r.PostForm.Get(reachPrivateValue) == "on"
	}
	if a.AllowMode == client.AllowTunnel {
		switch {
		case netLocked(r.Context(), s, in, a):
			private, networks = true, false
		case r.PostForm.Get("private_shown") != "1":
			private = !networks
		}
	}
	if networks && private {
		s.renderApp(w, r, in, c, a, http.StatusBadRequest, "Choose Only these networks or "+netReachChoice+", not both. Nothing was changed.", "")
		return
	}
	mode := gateway.AllowAnyone
	switch {
	case networks:
		mode = gateway.AllowNetworks
	case private:
		mode = client.AllowTunnel
	}
	allowChange := mode != a.AllowMode
	if allowChange && private && !s.reachPrivateOK(w, r, in, c, a) {
		return
	}
	accessChange := access != a.Access
	if !allowChange && !accessChange {
		http.Redirect(w, r, "/installs/"+in.ID+"/apps/"+a.ID+"?done="+reachDone(gateway.AllowUnchanged), http.StatusSeeOther)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), gatewayTimeout)
	defer cancel()
	applies := gateway.AllowUnchanged
	account := stateOf(r).account.ID
	if allowChange {
		list := []gateway.AllowEntry(nil)
		if networks {
			list = slices.Clone(a.AllowFrom)
		}
		res, err := c.SetAppAllow(ctx, a.ID, mode, list)
		if err != nil {
			status, msg := s.reachProblem(r, in, a, err)
			s.renderApp(w, r, in, c, a, status, msg, "")
			return
		}
		applies = laterApplies(applies, res.Applies)
		s.audit(account, "app_reach", "stack "+in.InstallID+" app "+a.ID+" "+mode+" "+reachCount(len(list)))
		if mode != a.AllowMode && (mode == client.AllowTunnel || a.AllowMode == client.AllowTunnel) {
			s.kickPrivateNames() // the app's name follows it (privnames.go)
		}
	}
	if accessChange {
		res, err := c.SetAppAccess(ctx, a.ID, &access, nil)
		if err != nil {
			status, msg := s.reachProblem(r, in, a, err)
			if client.Reason(err) == gateway.ReasonNoDoor {
				status, msg = http.StatusConflict, sentence(client.RefusalText(err))+" Nothing was changed."
			}
			if allowChange {
				msg += " The networks were saved."
			}
			s.freshDrop(in.ID)
			s.readsDrop(in.ID)
			s.renderApp(w, r, in, c, a, status, msg, "")
			return
		}
		applies = laterApplies(applies, res.Applies)
		s.audit(account, "app_access", "stack "+in.InstallID+" app "+a.ID+" "+access)
	}
	s.freshDrop(in.ID)
	s.readsDrop(in.ID)
	s.accessApps.drop(in.ID)
	http.Redirect(w, r, "/installs/"+in.ID+"/apps/"+a.ID+"?done="+reachDone(applies), http.StatusSeeOther)
}

// laterApplies is the one of two applies a person must wait for longest.
func laterApplies(a, b string) string {
	rank := map[string]int{gateway.AllowUnchanged: 0, gateway.AllowAppliesOnInstall: 1, gateway.AllowAppliesNow: 2}
	if rank[b] > rank[a] {
		return b
	}
	return a
}

// reachPeople saves the card's people: Everyone on the team, or Only these
// people, the members ticked. Only the team's members may be ticked; its
// admins are always included and never stored. Switching to Only these
// people sends the whole list; on a list already saved, only the people
// ticked or unticked since the page was drawn (the form's "was") are sent,
// as additions and removals, so a change made meanwhile (an approval, an
// access that ended) is kept. A person ticked gets a lasting place: a
// grant for a time they had no longer ends it. A person unticked loses
// any grant for a time, recorded as ended.
func (s *Server) reachPeople(w http.ResponseWriter, r *http.Request, in *Install, c *client.Client, a gateway.App) {
	if a.Access == "" || a.AccessFixed {
		s.renderApp(w, r, in, c, a, http.StatusConflict, oldGatewayText, "")
		return
	}
	if a.Access != gateway.AccessMembers {
		s.renderApp(w, r, in, c, a, http.StatusConflict, "Choose Team members only and save it first. Nothing was changed.", "")
		return
	}
	ms, err := s.store.doorMembers(in.TeamID, s.now())
	if err != nil {
		panic(err)
	}
	// ids is the members ticked. A person ticked when the card was drawn
	// (in "was") who has left the team since is skipped; anyone else not
	// on the team is refused.
	ids := func(field string) ([]int64, bool) {
		var out []int64
		for _, raw := range r.PostForm[field] {
			id, err := strconv.ParseInt(raw, 10, 64)
			i := slices.IndexFunc(ms, func(m doorMember) bool { return m.ID == id })
			if err == nil && i < 0 && slices.Contains(r.PostForm["was"], raw) {
				continue
			}
			if err != nil || i < 0 {
				return nil, false
			}
			if ms[i].Role != string(RoleAdmin) && !slices.Contains(out, id) {
				out = append(out, id)
			}
		}
		slices.Sort(out)
		return out, true
	}
	ctx, cancel := context.WithTimeout(r.Context(), gatewayTimeout)
	defer cancel()
	var added, removed []int64
	var res gateway.AppPatched
	switch r.PostForm.Get("people") {
	case "everyone":
		scope := gateway.MemberScopeTeam
		res, err = c.SetAppMemberAccess(ctx, a.ID, nil, &scope, nil)
	case "some":
		ticked, ok := ids("member")
		if !ok {
			s.renderApp(w, r, in, c, a, http.StatusBadRequest, "Tick only people on your team. Nothing was changed.", "")
			return
		}
		if a.MemberScope != gateway.MemberScopeListed {
			scope := gateway.MemberScopeListed
			added = ticked
			res, err = c.SetAppMemberAccess(ctx, a.ID, nil, &scope, &ticked)
			break
		}
		// Who was ticked when the card was drawn. Someone who left the team
		// since is skipped (the push sweep takes them off), and the rest
		// still count, so the admin's removals apply.
		var was []int64
		for _, raw := range r.PostForm["was"] {
			id, err := strconv.ParseInt(raw, 10, 64)
			if err == nil && slices.ContainsFunc(ms, func(m doorMember) bool { return m.ID == id && m.Role != string(RoleAdmin) }) && !slices.Contains(was, id) {
				was = append(was, id)
			}
		}
		for _, id := range ticked {
			if !slices.Contains(was, id) {
				added = append(added, id)
			}
		}
		for _, id := range was {
			if !slices.Contains(ticked, id) {
				removed = append(removed, id)
			}
		}
		res.Applies = gateway.AllowUnchanged
		if len(added) > 0 {
			res, err = c.AddAppMembers(ctx, a.ID, added)
		}
		if err == nil && len(removed) > 0 {
			res, err = c.RemoveAppMembers(ctx, a.ID, removed)
		}
	default:
		s.renderApp(w, r, in, c, a, http.StatusBadRequest, "Choose Everyone on the team or Only these people. Nothing was changed.", "")
		return
	}
	if err != nil {
		status, msg := s.reachProblem(r, in, a, err)
		s.renderApp(w, r, in, c, a, status, msg, "")
		return
	}
	account := stateOf(r).account.ID
	s.grantsAfterSave(r.Context(), in, a.ID, added, removed)
	who := "everyone on the team"
	if r.PostForm.Get("people") == "some" {
		who = "listed, " + strconv.Itoa(len(added)) + " added, " + strconv.Itoa(len(removed)) + " removed"
	}
	s.audit(account, "app_access_people", "stack "+in.InstallID+" app "+a.ID+" "+who)
	s.freshDrop(in.ID)
	s.readsDrop(in.ID)
	s.accessApps.drop(in.ID)
	done := "people-saved"
	if res.Applies == gateway.AllowUnchanged {
		done = reachDone(gateway.AllowUnchanged)
	}
	http.Redirect(w, r, "/installs/"+in.ID+"/apps/"+a.ID+"?done="+done, http.StatusSeeOther)
}

// grantsAfterSave brings the app's grants for a time in line with a save
// of its people: a person added keeps their place for good (their grant
// no longer ends it), a person removed has their grant recorded as ended.
func (s *Server) grantsAfterSave(ctx context.Context, in *Install, appID string, added, removed []int64) {
	for _, id := range added {
		// Added for good: an ended approval's change going live later
		// takes nothing away.
		if err := s.store.keepHeldAfterAdmin(in.TeamID, in.InstallID, appID, id); err != nil {
			s.log.ErrorContext(ctx, "an app's waiting approvals could not be kept", "err", err)
		}
	}
	gs, err := s.store.runningAccessGrants(in.TeamID, in.InstallID, appID)
	if err != nil {
		s.log.ErrorContext(ctx, "an app's grants for a time could not be read", "err", err)
		return
	}
	for _, g := range gs {
		switch {
		case slices.Contains(added, g.AccountID):
			err = s.store.keepAccessGrant(g.ID)
		case slices.Contains(removed, g.AccountID):
			_, err = s.store.endAccessGrant(g.ID, s.now())
		default:
			continue
		}
		if err != nil {
			s.log.ErrorContext(ctx, "an app's grant for a time could not be changed", "err", err)
		}
	}
}
