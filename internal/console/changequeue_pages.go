package console

// The change queue's pages (design: change queue, 5.3): a workspace's
// Changes, one change, and deciding one. The gateway keeps the queue and
// decides again; the console checks first, as deny by default, so a
// person is never offered a button the gateway would refuse:
//
//   - Approve and Decline: an admin, or a member an admin marked "Can
//     approve changes", on a change waiting for approval, never their own
//     unless they are an admin, and only an admin when the change asks for
//     one. Both need a recent sign-in (stepup.go).
//   - Go live now: an admin, on an approved change (the gateway refuses
//     it during a freeze).
//   - Cancel: the requester, an approver or an admin, until it goes live.

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// changeQueueView is the Changes page: the list of changes, in groups,
// beside the change that is open.
type changeQueueView struct {
	// Read is false when the workspace's queue could not be read.
	Read bool
	// Groups are the list's groups in changeGroupOrder, empty ones left
	// out.
	Groups []changeGroup
	// Zone is the team's time zone the times are in; NextWindow when an
	// approved change would go live now; FreezeNow the freeze in force.
	Zone, NextWindow, FreezeNow string
	// Selected is the change open beside the list, nil for none. Picked
	// says the address names it: a narrow screen then shows it alone,
	// and the list otherwise.
	Selected *changeDetail
	Picked   bool
	// ListHref is the Changes page; NoneText what it says with no
	// change at all.
	ListHref, NoneText string
}

// changeGroup is one group of the list.
type changeGroup struct {
	ID, Title string
	Rows      []changeRowView
}

// changeRowView is one change in a list.
type changeRowView struct {
	Number                    int64
	Href                      string
	App, Kind, Summary, Risk  string
	State, StateTone, Because string
	GoesLive, Opened          string
	By                        changePerson
	// Yours: the viewer may approve or decline it. Current: it is the
	// change open beside the list.
	Yours, Current bool
}

// changePerson is who asked for or decided a change.
type changePerson struct {
	Name   string
	Avatar Avatar
	Known  bool
	// Via is the key or app that acted for them, "" for a person.
	Via string
}

// changeDetail is one change's page.
type changeDetail struct {
	changeRowView
	Repo, Commit, Ref, PRURL, PreviewURL string
	PreviewLabel                         string
	Pages, Checks                        []string
	Candidates                           []changePart
	Events                               []changeEventRow
	DecidedBy                            *changePerson
	DecisionNote, Error                  string
	// Approve and Decline: Decide shows them; DecideOff, when set, shows
	// them turned off with this line instead.
	Decide    bool
	DecideOff string
	// StepUp is the line and StepUpHref the link when deciding needs a
	// recent sign-in first.
	StepUp, StepUpHref string
	GoLiveNow, Cancel  bool
	// Action is where the decisions post to: Action + "/approve" and so on.
	Action string
	// Reason is a decline's reason, kept when the form comes back;
	// MaxReason its length (model.MaxChangeSummary). DeclineOpen shows the
	// reason box at once: the decline came back with a problem.
	Reason      string
	MaxReason   int
	DeclineOpen bool
	// StepUpApprove and StepUpGoLive are the buttons that send the person
	// to sign in again; StepUpHelp says why.
	StepUpApprove, StepUpGoLive, StepUpHelp string
	// CommitShort is the commit's first 12 characters.
	CommitShort string
	// ConfirmedUntil is when the person's recent sign-in stops letting
	// them decide, in the team's zone; "" when they must sign in first.
	ConfirmedUntil string
}

// changePart is one built part of a change and its scan.
type changePart struct {
	Component, Digest, Scan, Tone string
}

// changeEventRow is one line of a change's history.
type changeEventRow struct {
	What, At, Detail string
	By               *changePerson
}

// changeRoutes are the change queue's workspace routes.
func changeRoutes(s *Server) []installRoute {
	return []installRoute{
		{"GET /installs/{id}/changes", s.changesPage},
		{"GET /installs/{id}/changes/{n}", s.changePage},
		{"POST /installs/{id}/changes/{n}/{decision}", s.changeDecide},
		{"POST /installs/{id}/keys/{name}/changes", s.keyChangeSubmit},
	}
}

// changeTeam is what the pages need of the team to draw a change: its
// members by account id, who may approve, and its time zone.
type changeTeam struct {
	members   map[string]Membership
	approvers map[int64]bool
	loc       *time.Location
	zone      string
}

func (s *Server) changeTeamOf(teamID int64) (changeTeam, error) {
	ms, err := s.store.TeamMembers(teamID)
	if err != nil {
		return changeTeam{}, err
	}
	t := changeTeam{members: map[string]Membership{}, loc: time.UTC, zone: defaultChangeZone}
	for _, m := range ms {
		if !m.Expired(s.now()) {
			t.members[subjectOf(m.AccountID)] = m
		}
	}
	if t.approvers, err = s.store.ChangeApprovers(teamID); err != nil {
		return changeTeam{}, err
	}
	tz, err := s.store.TeamTimeZone(teamID)
	if err != nil {
		return changeTeam{}, err
	}
	if loc, err := time.LoadLocation(tz); tz != "" && err == nil {
		t.loc, t.zone = loc, tz
	}
	return t, nil
}

// when is at in the team's zone, "" for none.
func (t changeTeam) when(at time.Time) string {
	if at.IsZero() {
		return ""
	}
	return at.In(t.loc).Format("Mon 2 Jan 15:04")
}

// person is actor in plain words.
func (t changeTeam) person(a model.ChangeActor) changePerson {
	var p changePerson
	switch m, ok := t.members[a.Member]; {
	case a.Operator:
		p.Name = changeOperatorName
	case ok:
		p = changePerson{Name: personName(m.Email), Avatar: avatarOf(m.AccountID, m.Email, m.AvatarStyle, m.AvatarColour, m.AvatarPhoto), Known: true}
	case a.Email != "":
		p.Name = personName(a.Email)
	default:
		p.Name = changeUnknownMember
	}
	switch {
	case a.Key != "" && !strings.HasPrefix(a.Key, gateway.MemberKeyPrefix):
		p.Via = "key " + shorten(a.Key)
	case a.Client != "":
		p.Via = "an AI app"
	}
	return p
}

// row is ch as a list draws it, for the workspace with row id inID.
func (t changeTeam) row(inID string, ch model.Change) changeRowView {
	app := ch.AppName
	if app == "" {
		app = "A new app"
	}
	return changeRowView{Number: ch.Number, Href: "/installs/" + inID + "/changes/" + strconv.FormatInt(ch.Number, 10),
		App: shorten(app), Kind: changeKindWords[ch.Kind], Summary: shorten(ch.Summary), Risk: changeRiskWords[ch.Risk],
		State: ch.State.Words(), StateTone: changeTone(ch.State), Because: shorten(ch.StateReason),
		GoesLive: t.when(ch.GoesLiveAt), Opened: t.when(ch.OpenedAt), By: t.person(ch.RequestedBy)}
}

// changeTone is the pill tone of a state.
func changeTone(st model.ChangeState) string {
	switch st {
	case model.ChangeLive:
		return "ok"
	case model.ChangeDeclined, model.ChangeFailed, model.ChangeExpired:
		return "bad"
	case model.ChangeBuilding, model.ChangeWaitingApproval, model.ChangeScheduled, model.ChangeGoingLive:
		return "warn"
	}
	return "neutral"
}

// mayApprove reports whether member me may approve or decline ch, as the
// gateway decides it (changes_authority.go); when not, why in words (""
// when the change isn't waiting for a decision at all).
func (t changeTeam) mayApprove(me *Membership, ch model.Change) (bool, string) {
	switch {
	case ch.State != model.ChangeWaitingApproval:
		return false, ""
	case me.Role == RoleAdmin:
		return true, ""
	case ch.RequestedBy.Member == subjectOf(me.AccountID):
		return false, changeOwnText
	case ch.ApproverSet == model.ChangeApproversAdmins:
		return false, changeAdminsOnlyText
	case !countsAsApprover(me.Role, t.approvers[me.AccountID]):
		return false, changeNotApproverText
	}
	return true, ""
}

// mayCancel reports whether me may cancel ch: its requester, an approver
// or an admin, while it may still be cancelled.
func (t changeTeam) mayCancel(me *Membership, ch model.Change) bool {
	return ch.State.Cancellable() && (me.Role == RoleAdmin || countsAsApprover(me.Role, t.approvers[me.AccountID]) || ch.RequestedBy.Member == subjectOf(me.AccountID))
}

// changesPage is GET /installs/{id}/changes: the list, with its first
// change open beside it.
func (s *Server) changesPage(w http.ResponseWriter, r *http.Request, in *Install) {
	s.renderChanges(w, r, in, 0, http.StatusOK, "", "", "")
}

// loadChanges reads the workspace's queue into v's list.
func (s *Server) loadChanges(ctx context.Context, r *http.Request, c *client.Client, in *Install, team changeTeam, v *changeQueueView) (error, error) {
	open, err1 := c.ListChanges(ctx, "", false, model.MaxChangeList)
	all, err2 := c.ListChanges(ctx, "", true, model.DefaultChangeList)
	if err1 != nil || err2 != nil {
		return err1, err2
	}
	v.NextWindow = team.when(open.NextWindow)
	if f := open.FreezeNow; f != nil {
		v.FreezeNow = shorten(f.Reason)
		if v.FreezeNow == "" {
			v.FreezeNow = "A freeze is on"
		}
	}
	me := stateOf(r).member
	rows := map[string][]changeRowView{}
	for _, ch := range open.Changes {
		rv := team.row(in.ID, ch)
		g := changeGroupScheduled
		switch ch.State {
		case model.ChangeBuilding:
			g = changeGroupBuilding
		case model.ChangeWaitingApproval:
			g = changeGroupWaiting
			if rv.Yours, _ = team.mayApprove(me, ch); rv.Yours {
				g = changeGroupYours
			}
		}
		rows[g] = append(rows[g], rv)
	}
	for _, ch := range all.Changes {
		if !ch.State.Open() {
			rows[changeGroupDone] = append(rows[changeGroupDone], team.row(in.ID, ch))
		}
	}
	for _, g := range changeGroupOrder {
		if len(rows[g]) > 0 {
			v.Groups = append(v.Groups, changeGroup{ID: g, Title: changeGroupTitles[g], Rows: rows[g]})
		}
	}
	return nil, nil
}

// firstChange is the number of the list's first change, 0 for none.
func (v *changeQueueView) firstChange() int64 {
	if len(v.Groups) == 0 {
		return 0
	}
	return v.Groups[0].Rows[0].Number
}

// markCurrent marks the row of change n.
func (v *changeQueueView) markCurrent(n int64) {
	for gi := range v.Groups {
		for ri := range v.Groups[gi].Rows {
			v.Groups[gi].Rows[ri].Current = v.Groups[gi].Rows[ri].Number == n
		}
	}
}

// changeNumberOf is the route's {n}, or false.
func changeNumberOf(r *http.Request) (int64, bool) {
	n, err := strconv.ParseInt(r.PathValue("n"), 10, 64)
	return n, err == nil && n > 0
}

func (s *Server) changeNotFound(w http.ResponseWriter) {
	s.message(w, http.StatusNotFound, "Change not found", "There is no such change in this workspace. Changes lists them.")
}

// changePage is GET /installs/{id}/changes/{n}: the list, with change n
// open beside it.
func (s *Server) changePage(w http.ResponseWriter, r *http.Request, in *Install) {
	s.renderChange(w, r, in, http.StatusOK, "", "", "")
}

// renderChange draws change {n} with errMsg or notice; reason is a
// decline's reason to keep in its field.
func (s *Server) renderChange(w http.ResponseWriter, r *http.Request, in *Install, status int, errMsg, notice, reason string) {
	n, ok := changeNumberOf(r)
	if !ok {
		s.changeNotFound(w)
		return
	}
	s.renderChanges(w, r, in, n, status, errMsg, notice, reason)
}

// renderChanges draws the Changes page with change n open, or with the
// list's first change open when n is 0.
func (s *Server) renderChanges(w http.ResponseWriter, r *http.Request, in *Install, n int64, status int, errMsg, notice, reason string) {
	st := stateOf(r)
	row := rowOf(*in)
	team, err := s.changeTeamOf(in.TeamID)
	if err != nil {
		panic(err)
	}
	v := &changeQueueView{Zone: team.zone, Picked: n > 0, ListHref: "/installs/" + in.ID + "/changes", NoneText: changeNoneText}
	p := page{Title: "Changes", Account: st.account, CSRF: st.session.CSRF, Install: &row, ChangeQ: v, Wide: true, Error: errMsg, Notice: notice}
	c, ok := s.installClient(in)
	if !ok {
		p.Reach = s.keyUnreadableNote(r, in)
		s.render(w, http.StatusOK, "changes", p)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*gatewayTimeout)
	defer cancel()
	if err1, err2 := s.loadChanges(ctx, r, c, in, team, v); err1 != nil || err2 != nil {
		p.Reach = s.reachNoteOf(r, in, err1, err2)
		s.render(w, http.StatusOK, "changes", p)
		return
	}
	v.Read = true
	open := n
	if open == 0 {
		open = v.firstChange()
	}
	if open > 0 {
		cv, err := c.GetChange(ctx, open)
		switch {
		case errors.Is(err, client.ErrNotFound) && n > 0:
			s.changeNotFound(w)
			return
		case err != nil && n > 0:
			p.Reach = s.reachNoteOf(r, in, err)
			s.render(w, http.StatusOK, "changes", p)
			return
		case err == nil:
			v.Selected = s.changeDetailOf(r, in, team, cv, reason)
			v.markCurrent(open)
		}
	}
	s.render(w, status, "changes", p)
}

// changeDetailOf is cv as its page draws it for the person asking.
func (s *Server) changeDetailOf(r *http.Request, in *Install, team changeTeam, cv gateway.ChangeView, reason string) *changeDetail {
	ch := cv.Change
	me := stateOf(r).member
	d := &changeDetail{changeRowView: team.row(in.ID, ch), Repo: shorten(ch.Repo), Commit: shorten(ch.Commit), Ref: shorten(ch.Ref),
		Pages: shortenList(ch.Pages, model.MaxChangePages), Checks: shortenList(ch.Checks, model.MaxChangeChecks), Candidates: changeParts(ch.Candidates), DecisionNote: shorten(ch.DecisionNote), Error: shorten(ch.Error), Reason: reason, MaxReason: model.MaxChangeSummary}
	d.Action = d.Href
	d.CommitShort = d.Commit
	if len(d.CommitShort) > 12 {
		d.CommitShort = d.CommitShort[:12]
	}
	d.DeclineOpen = reason != "" || model.ChangeDecision(r.PathValue("decision")) == model.ChangeDecline
	if httpsLink(ch.PRURL) {
		d.PRURL = ch.PRURL
	}
	if httpsLink(ch.PreviewURL) {
		d.PreviewURL, d.PreviewLabel = ch.PreviewURL, changePreviewLabel
	}
	if ch.DecidedBy != nil {
		p := team.person(*ch.DecidedBy)
		d.DecidedBy = &p
	}
	for _, e := range cv.Events {
		er := changeEventRow{What: changeEventWords[e.What], At: team.when(e.At), Detail: shorten(e.Detail)}
		if er.What == "" {
			er.What = string(e.What)
		}
		if e.Actor != nil {
			p := team.person(*e.Actor)
			er.By = &p
		}
		d.Events = append(d.Events, er)
	}
	d.Decide, d.DecideOff = team.mayApprove(me, ch)
	d.GoLiveNow = me.Role == RoleAdmin && ch.State == model.ChangeScheduled
	d.Cancel = team.mayCancel(me, ch)
	if stateOf(r).viewAs != nil {
		// An admin viewing an account decides nothing as it.
		d.Decide, d.GoLiveNow, d.Cancel = false, false, false
		d.DecideOff = changeViewAsText
	}
	if (d.Decide || d.GoLiveNow) && !s.recentlyConfirmed(r) {
		d.StepUp, d.StepUpHref = stepUpWords[stepUpChanges].Text, stepUpHrefFor(d.Href, stepUpChanges)
		d.StepUpApprove, d.StepUpGoLive, d.StepUpHelp = changeStepUpApprove, changeStepUpGoLive, changeStepUpHelp
	} else if d.Decide || d.GoLiveNow {
		if se := stateOf(r).session; se != nil {
			d.ConfirmedUntil = se.CreatedAt.Add(SecretStepUpWindow).In(team.loc).Format("15:04")
		}
	}
	return d
}

// changeParts are a change's built parts as its page lists them.
func changeParts(v []model.ChangeCandidate) []changePart {
	var out []changePart
	for _, c := range shortenCandidates(v) {
		w, ok := changeScanWords[c.Scan]
		if !ok {
			w = changeScanWords[model.ChangeScanError]
		}
		out = append(out, changePart{Component: c.Component, Digest: c.Digest, Scan: w.Words, Tone: w.Tone})
	}
	return out
}

// httpsLink reports whether u is an https address the page may link to.
func httpsLink(u string) bool {
	return strings.HasPrefix(u, "https://") && len(u) <= model.MaxChangeURL && !strings.ContainsAny(u, " \t\r\n\"'<>")
}

// changeDecide is POST /installs/{id}/changes/{n}/{decision}: the console
// checks the person may make it, then the gateway decides again.
func (s *Server) changeDecide(w http.ResponseWriter, r *http.Request, in *Install) {
	n, ok := changeNumberOf(r)
	d := model.ChangeDecision(r.PathValue("decision"))
	if !ok || !slices.Contains(model.ChangeDecisions, d) {
		s.changeNotFound(w)
		return
	}
	st := stateOf(r)
	me := st.member
	reason := strings.TrimSpace(r.PostForm.Get("reason"))
	refused := func(status int, msg string) { s.renderChange(w, r, in, status, msg, "", reason) }
	c, ok := s.installClient(in)
	if !ok {
		refused(http.StatusInternalServerError, s.keyUnreadableText(r, in))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*gatewayTimeout)
	defer cancel()
	cv, err := c.GetChange(ctx, n)
	if errors.Is(err, client.ErrNotFound) {
		s.changeNotFound(w)
		return
	}
	if err != nil {
		refused(http.StatusBadGateway, s.problemText(r, in, err))
		return
	}
	team, err := s.changeTeamOf(in.TeamID)
	if err != nil {
		panic(err)
	}
	ch := cv.Change
	var text string
	switch d {
	case model.ChangeApprove, model.ChangeDecline:
		if ok, why := team.mayApprove(me, ch); !ok {
			if why == "" {
				why = "This change is " + ch.State.Words() + ", so it takes no decision now."
			}
			refused(http.StatusForbidden, why)
			return
		}
		if d == model.ChangeDecline {
			if reason == "" {
				refused(http.StatusBadRequest, changeReasonText)
				return
			}
			if utf8.RuneCountInString(reason) > model.MaxChangeSummary {
				refused(http.StatusBadRequest, "Keep the reason to "+strconv.Itoa(model.MaxChangeSummary)+" characters.")
				return
			}
			text = reason
		}
	case model.ChangeGoLiveNow:
		if me.Role != RoleAdmin || ch.State != model.ChangeScheduled {
			refused(http.StatusForbidden, "Only an admin makes an approved change go live now.")
			return
		}
	case model.ChangeCancel:
		if !team.mayCancel(me, ch) {
			refused(http.StatusForbidden, "Only its requester, an approver or an admin cancels a change, and only before it goes live.")
			return
		}
	default:
		// A decision the console has no rule for is refused (deny by
		// default), even when the gateway knows it.
		s.changeNotFound(w)
		return
	}
	if d != model.ChangeCancel && !s.recentlyConfirmed(r) {
		refused(http.StatusForbidden, stepUpWords[stepUpChanges].Text)
		return
	}
	acting := gateway.ChangeActing{Member: subjectOf(st.account.ID), Email: st.account.Email, Role: string(me.Role)}
	if _, err := c.DecideChange(ctx, n, d, acting, text); err != nil {
		if code := client.StatusCode(err); code >= 400 && code < 500 {
			refused(http.StatusConflict, "The workspace refused it: "+shorten(gatewayWords(err)))
			return
		}
		refused(http.StatusBadGateway, s.problemText(r, in, err))
		return
	}
	s.audit(st.account.ID, "change_decided", "install "+in.ID+" change "+strconv.FormatInt(n, 10)+" "+string(d))
	s.renderChange(w, r, in, http.StatusOK, "", changeDecisionWords[d].Done, "")
}

// shortenList is gateway-supplied items, at most max of them, each cut
// as shorten does.
func shortenList(v []string, max int) []string {
	out := make([]string, 0, min(len(v), max))
	for _, s := range v[:min(len(v), max)] {
		out = append(out, shorten(s))
	}
	return out
}

// shortenCandidates is a change's build candidates, bounded as
// shortenList bounds items.
func shortenCandidates(v []model.ChangeCandidate) []model.ChangeCandidate {
	out := make([]model.ChangeCandidate, 0, min(len(v), maxShownCandidates))
	for _, c := range v[:min(len(v), maxShownCandidates)] {
		c.Component, c.Digest = shorten(c.Component), shorten(c.Digest)
		out = append(out, c)
	}
	return out
}

// maxShownCandidates caps a change's build candidates on its page.
const maxShownCandidates = 50

// gatewayWords is a gateway's refusal in its own words, without the
// client's prefix.
func gatewayWords(err error) string {
	if t := client.RefusalText(err); t != "" {
		return t
	}
	msg := err.Error()
	for _, e := range []error{client.ErrConflict, client.ErrNotFound} {
		msg = strings.TrimPrefix(msg, e.Error()+": ")
	}
	return msg
}
