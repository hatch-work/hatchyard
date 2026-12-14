package gateway

// Who may open an app: anyone, or the team's members only (the front
// door, door.go; model/access.go decides). This file saves and records
// it, with the allowlist's rules (apps_allow.go):
//
//   - Changing Access deploys the app again, so the engine puts the door
//     on (or takes it off) every one of its addresses. It is refused while
//     the app is stopped, when a template app's plan cannot run again, in
//     IP mode, and, for "members", until the server has a door client.
//     If the deploy cannot be queued the record goes back.
//   - Changing only MemberScope or Members needs no deploy: the door reads
//     them on every request. It is never refused for a stopped app.
//   - Each of access, member_scope and members left out is kept: members
//     without member_scope keeps the scope, so emptying the list of an
//     app limited to the people listed leaves team admins only, never the
//     whole team. A private app's scope starts as the whole team.
//   - members_add and members_remove change the list as it is when the
//     change is saved, inside the store's transaction, so two changes at
//     once both survive (a full members list would put back whoever the
//     other removed). They cannot come with a full members list.
//   - Opening an app to anyone ends its sign-ins (door_sessions), so a
//     later change back asks everyone again.
//
// Every change is recorded in the app's history (apps.access), with the
// choice and the people before and after.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
)

// Who may open an app (model.App.Access), and who on the team
// (model.App.MemberScope).
const (
	AccessAnyone      = model.AccessAnyone
	AccessMembers     = model.AccessMembers
	MemberScopeTeam   = model.MemberScopeTeam
	MemberScopeListed = model.MemberScopeListed
)

// Refusals of a change to who may open an app.
const (
	accessStoppedText = "Start the app first, then change who can open it."
	accessNoDoorText  = "Turn on sign-in for this server first: then only your team can open its apps."
	accessIPModeText  = "Who can open an app can't be set on a server without a domain: every visitor arrives through your own proxy, so limit them there."
)

// accessPlan is a checked change to who may open an app, not yet made.
type accessPlan struct {
	cur       App
	access    string
	scope     string
	members   []int64
	add, drop []int64 // members_add, members_remove: applied when saved
	applies   string
	deploy    bool          // Access changes: deploy the app again
	work      *TemplateWork // a template app's plan, run again
	keyName   string
	unchanged bool
}

// AppAccessResult is a change to who may open an app: the app as saved,
// when the change applies (AllowApplies*), and that in a sentence.
type AppAccessResult = AppAllowResult

// AccessChange is a change to who may open an app; a nil field keeps
// what the app has.
type AccessChange struct {
	Access      *string
	MemberScope *string
	Members     *[]int64
	// MembersAdd and MembersRemove change the list as it is when saved.
	MembersAdd    *[]int64
	MembersRemove *[]int64
}

func (c AccessChange) empty() bool {
	return c.Access == nil && c.MemberScope == nil && c.Members == nil && c.MembersAdd == nil && c.MembersRemove == nil
}

// editMembers is list with add put in and drop taken out, checked and
// kept sorted.
func editMembers(list, add, drop []int64) ([]int64, error) {
	out := make([]int64, 0, len(list)+len(add))
	for _, m := range list {
		if !slices.Contains(drop, m) {
			out = append(out, m)
		}
	}
	for _, m := range add {
		if !slices.Contains(drop, m) {
			out = append(out, m)
		}
	}
	_, out, err := model.NormalizeAccess(AccessMembers, out)
	return out, err
}

// SetAppAccess sets who may open app id (see the top of this file).
func (g *Gateway) SetAppAccess(ctx context.Context, keyName, id string, ch AccessChange) (AppAccessResult, error) {
	p, err := g.planAccess(ctx, keyName, id, ch)
	if err != nil {
		return AppAccessResult{}, err
	}
	ctx = accessHold(ctx, model.AccessTightens(p.cur.Access, curScope(p.cur), p.access, p.scope, len(p.add)))
	return g.applyAccess(ctx, p, true)
}

// planAccess checks a change to who may open app id without making it.
func (g *Gateway) planAccess(ctx context.Context, keyName, id string, ch AccessChange) (accessPlan, error) {
	access, members := ch.Access, ch.Members
	if members != nil && (ch.MembersAdd != nil || ch.MembersRemove != nil) {
		return accessPlan{}, refuse(http.StatusBadRequest, "send either members (the whole list) or members_add and members_remove (changes to it), not both")
	}
	var add, drop []int64
	if ch.MembersAdd != nil {
		add = append([]int64{}, *ch.MembersAdd...)
	}
	if ch.MembersRemove != nil {
		drop = append([]int64{}, *ch.MembersRemove...)
	}
	for _, m := range append(slices.Clone(add), drop...) {
		if m <= 0 {
			return accessPlan{}, refuse(http.StatusBadRequest, "%d is not a person's account id", m)
		}
	}
	if !appIDRe.MatchString(id) {
		return accessPlan{}, refuse(http.StatusNotFound, "there is no app %s", id)
	}
	cur, err := g.GetApp(ctx, id)
	if err != nil {
		return accessPlan{}, err
	}
	want := cur.Access
	if access != nil {
		want = *access
	}
	list := slices.Clone(cur.Members)
	if add != nil || drop != nil {
		// As it would be now; saved against the list as it is then.
		if list, err = editMembers(list, add, drop); err != nil {
			return accessPlan{}, refuse(http.StatusBadRequest, "%s", sentenceOf(err))
		}
	}
	if members != nil {
		list = *members
		if list == nil {
			list = []int64{}
		}
	}
	want, list, err = model.NormalizeAccess(want, list)
	if err != nil {
		return accessPlan{}, refuse(http.StatusBadRequest, "%s", sentenceOf(err))
	}
	scope := cur.MemberScope
	if ch.MemberScope != nil {
		scope = *ch.MemberScope
	}
	if scope, err = model.NormalizeScope(scope); err != nil {
		return accessPlan{}, refuse(http.StatusBadRequest, "%s", sentenceOf(err))
	}
	p := accessPlan{cur: cur, access: want, scope: scope, members: list, add: add, drop: drop, keyName: keyName, applies: AllowAppliesNow}
	curAccess := cur.Access
	if curAccess == "" {
		curAccess = AccessAnyone
	}
	p.deploy = want != curAccess
	switch {
	case cur.State == "removing":
		return accessPlan{}, refuse(http.StatusConflict, "app %s is being removed", cur.Name)
	case !p.deploy && add == nil && drop == nil && slices.Equal(cur.Members, list) && scope == curScope(cur):
		// Never for an edit: it is made against the list as saved then,
		// which may differ from the one read here.
		p.unchanged, p.applies = true, AllowUnchanged
		return p, nil
	case !p.deploy:
		return p, nil // the people only: read on every request
	case g.ipMode():
		return accessPlan{}, refuse(http.StatusConflict, "%s", accessIPModeText)
	case want == AccessMembers && g.doorClientNow() == nil:
		return accessPlan{}, refuseFor(ReasonNoDoor, http.StatusConflict, "%s", accessNoDoorText)
	case cur.State == "stopped":
		return accessPlan{}, refuseFor(ReasonAppStopped, http.StatusConflict, "%s", accessStoppedText)
	case cur.State == "new", cur.State == "removed", cur.State == "failed" && !cur.Placed:
		p.applies = AllowAppliesOnInstall
	case cur.Template != "":
		if p.work = g.lastTemplateWork(cur.ID); p.work == nil {
			return accessPlan{}, refuse(http.StatusConflict, "%s", allowNoPlanText)
		}
	}
	return p, nil
}

// curScope is the app's member scope, the whole team when unset.
func curScope(a App) string {
	if a.MemberScope == model.MemberScopeListed {
		return model.MemberScopeListed
	}
	return model.MemberScopeTeam
}

// ReasonNoDoor: the server has no door client, so no app can be private.
const ReasonNoDoor = "no_door"

// applyAccess makes a planned change: saves it, then, when Access changed
// and deploy is set, deploys the app again. If the deploy cannot be
// queued the record goes back to what it was.
func (g *Gateway) applyAccess(ctx context.Context, p accessPlan, deploy bool) (AppAccessResult, error) {
	cur := p.cur
	if p.unchanged {
		return AppAccessResult{App: cur, Applies: AllowUnchanged, Note: "Nothing changed."}, nil
	}
	id := cur.ID
	now := g.now().UTC()
	if _, err := g.store.UpdateApp(id, func(a *App) error {
		if a.State == "removing" {
			return refuse(http.StatusConflict, "app %s is being removed", a.Name)
		}
		if p.deploy && a.State == "stopped" {
			return refuseFor(ReasonAppStopped, http.StatusConflict, "%s", accessStoppedText)
		}
		// The history's "before" is the list as it was when saved.
		p.cur.Members = slices.Clone(a.Members)
		if p.add != nil || p.drop != nil {
			list, err := editMembers(a.Members, p.add, p.drop)
			if err != nil {
				return refuse(http.StatusBadRequest, "%s", sentenceOf(err))
			}
			p.members = list
		}
		a.Access, a.MemberScope, a.Members, a.UpdatedAt = p.access, p.scope, p.members, now
		return nil
	}); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return AppAccessResult{}, refuse(http.StatusNotFound, "there is no app %s", id)
		}
		return AppAccessResult{}, err
	}
	g.kickDoor()
	g.markPeopleDirty() // who may sign in to it, with personal sign-in
	if p.deploy && deploy {
		if err := g.deployAllow(ctx, allowPlan{cur: cur, applies: p.applies, work: p.work, keyName: p.keyName}); err != nil {
			g.undoAccess(id, p)
			g.audit(ctx, p.keyName, "apps.access", accessSummary(p), StatusRefused, err.Error())
			return AppAccessResult{}, err
		}
	}
	if p.access == AccessAnyone && cur.Access == AccessMembers {
		g.endAppDoorSessions(ctx, id)
	}
	g.audit(ctx, p.keyName, "apps.access", accessSummary(p), StatusOK, "")
	if g.sleepOn() {
		g.refreshWakerTable()
	}
	out, err := g.GetApp(ctx, id)
	if err != nil {
		return AppAccessResult{}, err
	}
	note := "Saved. It applies now."
	switch {
	case p.deploy && p.applies == AllowAppliesOnInstall:
		note = "Saved. It applies when the app is installed."
	case p.deploy:
		note = "Saved. It applies in about a minute, once the app is deployed again."
	}
	applies := p.applies
	if !p.deploy {
		applies = AllowAppliesNow
	}
	return AppAccessResult{App: out, Applies: applies, Note: note}, nil
}

// undoAccess puts back who may open an app after its deploy was refused.
func (g *Gateway) undoAccess(id string, p accessPlan) {
	_, _ = g.store.UpdateApp(id, func(a *App) error {
		if a.Access != p.access || a.MemberScope != p.scope || !slices.Equal(a.Members, p.members) {
			return errSleepSkip // changed again meanwhile
		}
		a.Access, a.MemberScope, a.Members = p.cur.Access, p.cur.MemberScope, p.cur.Members
		return nil
	})
	g.kickDoor()
	g.markPeopleDirty()
}

// endAppDoorSessions ends every sign-in to app id: it is open to anyone
// now, or removed. A failure is logged; the sessions still end on their
// own, and a session of another app never opens this one.
func (g *Gateway) endAppDoorSessions(ctx context.Context, id string) {
	if _, err := g.store.DeleteDoorSessionsForApp(id); err != nil {
		g.doorLog().WarnContext(ctx, "door: could not end an app's sign-ins", "kind", "door", "app", id, "err", err.Error())
	}
	g.door.mu.Lock()
	for h, s := range g.door.sessions {
		if s.AppID == id {
			delete(g.door.sessions, h)
			delete(g.door.failedAt, h)
		}
	}
	g.door.mu.Unlock()
}

// accessSummary is the history line of a change: the choice, the scope
// and the people after and before, so it can be put back by hand.
func accessSummary(p accessPlan) string {
	b, _ := json.Marshal(map[string]any{
		"app": p.cur.ID, "name": p.cur.Name,
		"access": p.access, "member_scope": p.scope, "members": p.members,
		"was_access": p.cur.Access, "was_member_scope": curScope(p.cur), "was_members": p.cur.Members,
	})
	return string(b)
}

// accessFixed says "members" cannot be chosen on this server now.
func (g *Gateway) accessFixed() bool { return g.ipMode() || g.doorClientNow() == nil }

// newAppAccess is who may open a new app of a recipe whose default is
// def: def when the server has sign-in, anyone otherwise.
func (g *Gateway) newAppAccess(def string) string {
	if g.accessFixed() {
		return AccessAnyone
	}
	return def
}

// checkNewAppAccess checks the access a create asks for ("" for the
// recipe's default).
func (g *Gateway) checkNewAppAccess(asked, def string) (string, error) {
	switch asked {
	case "":
		return g.newAppAccess(def), nil
	case AccessAnyone:
		return AccessAnyone, nil
	case AccessMembers:
		if g.ipMode() {
			return "", refuse(http.StatusConflict, "%s", accessIPModeText)
		}
		if g.doorClientNow() == nil {
			return "", refuseFor(ReasonNoDoor, http.StatusConflict, "%s", accessNoDoorText)
		}
		return AccessMembers, nil
	}
	return "", refuse(http.StatusBadRequest, "who can open the app is either anyone or members, not %q", asked)
}
