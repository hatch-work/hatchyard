package console

// Request access (design: front door for private apps). A team member who
// is not on a private app's list of people sees the door's "You don't have
// access" page, whose Request access link opens /access/request here with
// the server (install: its door's number) and the app's name. Signed in,
// they may say why (up to 500 characters) and ask; one request per person
// per app is open at a time. Someone not on the server's team is told to
// ask a team admin to invite them, with no form: invites stay invite-only.
//
// The request goes to the team admins' Needs your input queue (needs_*.go,
// source "hatchyard"), and the admins get one email for the requests of
// each five minutes (the access sweep, through the mail outbox). A team
// admin decides on /access/requests/{id}: Approve for good, for 7 days or
// for 30 days, which adds the person to the app's people on the server
// (client.SetAppAccess, the console's own operator key), or Deny, with an
// optional note. The person is emailed either way. The access sweep takes
// a person off again when their time ends and records "access ended". The
// app page's Who can reach it card shows the last 90 days of it.
//
// Every install and app named in a request is checked against the
// signed-in person's own team; another team's server is "ask to be
// invited", whatever it is, so nothing about it shows.

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

const (
	// accessRequestPath is where the door's Request access link goes.
	accessRequestPath = "/access/request"
	// accessReasonMax and accessNoteMax bound the asker's reason and the
	// admin's note, in characters.
	accessReasonMax = 500
	accessNoteMax   = 500
	// accessAsksPerHour is how many requests one account may make in an hour.
	accessAsksPerHour = 20
	// accessMailWait is how long the admins' email waits for more requests
	// to tell them of at once.
	accessMailWait = 5 * time.Minute
	// accessHistoryDays is how far back the card's Access history goes.
	accessHistoryDays = 90
	// accessHistoryMax is the most lines the card shows.
	accessHistoryMax = 50
	// accessSweepEvery is how often the access sweep runs.
	accessSweepEvery = time.Minute
	// accessSweepBatch is the most ended grants one sweep takes off.
	accessSweepBatch = 100
	// maxAppNameParam bounds the app named in a request link.
	maxAppNameParam = 100
)

// The request pages' words.
const (
	accessInviteText   = "You aren't on the team this app belongs to. Ask a team admin to invite you."
	accessLinkWrong    = "This link is not right. Go back to the app and use its Request access link again."
	accessNoAppText    = "This app is not available. Check the address, or ask a team admin."
	accessCantReadText = "We can't reach this app's server right now. Try again in a minute."
	accessAnyoneText   = "Anyone can open this app."
	accessYouCanText   = "You can open this app."
	accessWaitingText  = "You asked to open this app. A team admin will decide, and we'll email you."
	accessSentText     = "Your request was sent. A team admin will decide, and we'll email you."
	accessTooManyText  = "You have asked for access many times in the last hour. Try again later."
	accessReasonRule   = "Keep the reason to at most 500 characters."
)

// accessPage is the request and decide pages (template access.html).
type accessPage struct {
	// Lines are the page's sentences; OpenURL, when set, is the app's
	// address for an Open button.
	Lines   []string
	OpenURL string
	// AppName is the app asked for.
	AppName string
	// Ask is the request form, nil when there is nothing to ask.
	Ask *accessAsk
	// Req is the request being decided; Decide its forms, nil when it is
	// no longer open or the reader is not a team admin.
	Req    *accessLine
	Decide *accessDecide
}

// accessAsk is the request form: the server's door number and the app,
// sent back as they came (both checked), and the reason typed so far.
type accessAsk struct {
	Install, App string
	Reason       string
	ReasonMax    int
}

// accessDecide is the decide forms' address.
type accessDecide struct {
	Action  string
	NoteMax int
}

// accessLine is one request as the pages show it.
type accessLine struct {
	Who, Asked, Reason string
	// Outcome is what came of it, in one sentence.
	Outcome string
	Note    string
}

// accessTarget is a request link checked against the signed-in person:
// the server, the app on it and the person's membership.
type accessTarget struct {
	Install Install
	Client  *client.Client
	App     gateway.App
	DoorID  int64
	Member  *Membership
}

// accessCheck checks a request link's install and app for the signed-in
// person. It answers the page to show instead when they fail: invite for
// anyone not on the server's team (or a server that is not there), the
// link or app problems otherwise.
func (s *Server) accessCheck(r *http.Request, rawInstall, appName string) (accessTarget, int, string) {
	st := stateOf(r)
	id, err := strconv.ParseInt(rawInstall, 10, 64)
	if err != nil || id <= 0 || appName == "" || len(appName) > maxAppNameParam || strings.IndexFunc(appName, unicode.IsControl) >= 0 {
		return accessTarget{}, http.StatusBadRequest, accessLinkWrong
	}
	m := st.member
	if m == nil || m.Expired(s.now()) {
		return accessTarget{}, http.StatusForbidden, accessInviteText
	}
	d, err := s.store.doorGatewayOf(id)
	if errors.Is(err, ErrNotFound) || (err == nil && d.TeamID != m.TeamID) {
		return accessTarget{}, http.StatusForbidden, accessInviteText
	}
	if err != nil {
		panic(err)
	}
	c, ok := s.installClient(&d.Install)
	if !ok {
		return accessTarget{}, http.StatusServiceUnavailable, accessCantReadText
	}
	apps, err := s.accessApps.get(r.Context(), d.InstallRow, s.now(), c)
	if err != nil {
		s.log.WarnContext(r.Context(), "an app's server could not be read for a request to open it", "install_id", d.InstallRow, "err", err)
		return accessTarget{}, http.StatusServiceUnavailable, accessCantReadText
	}
	for _, a := range apps {
		if a.Name == appName && !appGone(a.State) && isInstallID(a.ID) {
			return accessTarget{Install: d.Install, Client: c, App: a, DoorID: id, Member: m}, 0, ""
		}
	}
	return accessTarget{}, http.StatusNotFound, accessNoAppText
}

// mayOpen says whether member m passes app a's door now.
func mayOpen(a gateway.App, m *Membership) bool {
	return a.Access != gateway.AccessMembers || m.Role == RoleAdmin || a.MemberScope != gateway.MemberScopeListed || slices.Contains(a.Members, m.AccountID)
}

// appOpenURL is the address an Open button takes for app a, "" when it
// has none.
func appOpenURL(a gateway.App) string {
	for _, h := range a.Hosts {
		if h != "" && !strings.ContainsAny(h, "/?#@") {
			return "https://" + h + "/"
		}
	}
	return ""
}

// renderAccess draws the request page.
func (s *Server) renderAccess(w http.ResponseWriter, r *http.Request, status int, title, errMsg string, v *accessPage) {
	st := stateOf(r)
	csrf := ""
	if st.session != nil {
		csrf = st.session.CSRF
	}
	s.render(w, status, "access", page{Title: title, Account: st.account, CSRF: csrf, Error: errMsg, Access: v})
}

// accessRequestPage is GET /access/request?install=&app=.
func (s *Server) accessRequestPage(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	rawInstall, ok1 := oneParam(q, "install")
	appName, ok2 := oneParam(q, "app")
	if !ok1 || !ok2 {
		s.renderAccess(w, r, http.StatusBadRequest, "Request access", "", &accessPage{Lines: []string{accessLinkWrong}})
		return
	}
	t, status, msg := s.accessCheck(r, rawInstall, appName)
	if status != 0 {
		s.renderAccess(w, r, status, "Request access", "", &accessPage{Lines: []string{msg}})
		return
	}
	s.renderAccess(w, r, http.StatusOK, "Request access to "+t.App.Name, "", s.accessViewFor(t, rawInstall, "", q.Has("sent")))
}

// accessViewFor is what the request page shows the person for target t:
// that they can open it, that they are waiting, or the form, after their
// last decision if there was one.
func (s *Server) accessViewFor(t accessTarget, rawInstall, reason string, sent bool) *accessPage {
	v := &accessPage{AppName: t.App.Name}
	if t.App.Access != gateway.AccessMembers {
		v.Lines, v.OpenURL = []string{accessAnyoneText}, appOpenURL(t.App)
		return v
	}
	if mayOpen(t.App, t.Member) {
		v.Lines, v.OpenURL = []string{accessYouCanText}, appOpenURL(t.App)
		last, err := s.store.lastAccessRequest(t.Member.TeamID, t.Install.InstallID, t.App.ID, t.Member.AccountID)
		if err == nil && last.State == reqApproved {
			v.Lines = []string{"Your request was approved. Open the app."}
			if !last.EndsAt.IsZero() {
				v.Lines = append(v.Lines, "Your access lasts until "+day(last.EndsAt)+".")
			}
		}
		return v
	}
	last, err := s.store.lastAccessRequest(t.Member.TeamID, t.Install.InstallID, t.App.ID, t.Member.AccountID)
	if err != nil && !errors.Is(err, ErrNotFound) {
		panic(err)
	}
	if err == nil && last.waiting() {
		v.Lines = []string{accessHeldAskerText(t.App.Name)}
		return v
	}
	if err == nil && last.State == reqOpen {
		v.Lines = []string{accessWaitingText}
		if sent {
			v.Lines = []string{accessSentText}
		}
		return v
	}
	v.Lines = []string{"You don't have access to " + t.App.Name + " yet. Ask the team's admins: they get your request at once."}
	if err == nil {
		switch last.State {
		case reqDenied:
			v.Lines = []string{"A team admin declined your last request to open " + t.App.Name + ". You can ask again."}
			v.Req = &accessLine{Note: last.Note}
		case reqEnded:
			v.Lines = []string{"Your access to " + t.App.Name + " ended on " + day(last.EndedAt) + ". You can ask again."}
		}
	}
	v.Ask = &accessAsk{Install: rawInstall, App: t.App.Name, Reason: reason, ReasonMax: accessReasonMax}
	return v
}

// accessRequestSubmit is POST /access/request: the person asks.
func (s *Server) accessRequestSubmit(w http.ResponseWriter, r *http.Request) {
	rawInstall, appName := r.PostForm.Get("install"), r.PostForm.Get("app")
	t, status, msg := s.accessCheck(r, rawInstall, appName)
	if status != 0 {
		s.renderAccess(w, r, status, "Request access", "", &accessPage{Lines: []string{msg}})
		return
	}
	again := func(status int, errMsg, reason string) {
		s.renderAccess(w, r, status, "Request access to "+t.App.Name, errMsg, s.accessViewFor(t, rawInstall, reason, false))
	}
	reason, ok := freeText(r.PostForm.Get("reason"), accessReasonMax)
	if !ok {
		again(http.StatusBadRequest, accessReasonRule, "")
		return
	}
	if t.App.Access != gateway.AccessMembers || mayOpen(t.App, t.Member) {
		again(http.StatusOK, "", "")
		return
	}
	if last, err := s.store.lastAccessRequest(t.Member.TeamID, t.Install.InstallID, t.App.ID, t.Member.AccountID); err == nil && last.waiting() {
		// Approved, waiting for its change: nothing to ask.
		again(http.StatusOK, "", "")
		return
	}
	if !s.accessAsks.take(subjectOf(t.Member.AccountID), s.now()) {
		again(http.StatusTooManyRequests, accessTooManyText, reason)
		return
	}
	req, err := s.store.createAccessRequest(accessRequest{TeamID: t.Member.TeamID, StackID: t.Install.InstallID, AppID: t.App.ID,
		AppName: t.App.Name, AccountID: t.Member.AccountID, Reason: reason}, s.now())
	if errors.Is(err, errAccessOpen) {
		again(http.StatusOK, "", "")
		return
	}
	if err != nil {
		panic(err)
	}
	s.accessNeedAdded(r.Context(), req)
	s.audit(t.Member.AccountID, "access_requested", "stack "+t.Install.InstallID+" app "+t.App.ID)
	http.Redirect(w, r, accessRequestPath+"?"+url.Values{"install": {rawInstall}, "app": {t.App.Name}, "sent": {"1"}}.Encode(), http.StatusSeeOther)
}

// freeText is a person's free text: line ends made \n, spaces trimmed,
// and no control characters but new lines and tabs; false when it is
// longer than max characters or holds other control characters.
func freeText(raw string, max int) (string, bool) {
	t := strings.TrimSpace(strings.ReplaceAll(raw, "\r\n", "\n"))
	if !utf8.ValidString(t) || utf8.RuneCountInString(t) > max {
		return "", false
	}
	if strings.IndexFunc(t, func(c rune) bool { return unicode.IsControl(c) && c != '\n' && c != '\t' }) >= 0 {
		return "", false
	}
	return t, true
}

// accessNeedRef is the Needs your input item of request id.
func accessNeedRef(id string) string { return accessNeedPrefix + id }

// accessNeedPrefix starts the source_ref of a request's item.
const accessNeedPrefix = "access:"

// accessNeedTitle is the item's title: "<name> asks to open <app>", with
// the reason when there is room.
func accessNeedTitle(name, app, reason string) string {
	t := name + " asks to open " + app
	if reason != "" {
		t += ": " + strings.Join(strings.Fields(reason), " ")
	}
	if utf8.RuneCountInString(t) <= maxNeedTitle {
		return t
	}
	rs := []rune(t)
	return string(rs[:maxNeedTitle-1]) + "…"
}

// accessNeedAdded adds request req to the team admins' Needs your input
// queue. A failure is logged: the request stands, and the admins' email
// still names it.
func (s *Server) accessNeedAdded(ctx context.Context, req accessRequest) {
	admins, err := s.teamAdminIDs(req.TeamID)
	if err == nil {
		var names map[string]string
		if names, err = s.store.accountNames([]int64{req.AccountID}); err == nil {
			_, _, err = s.store.CreateNeed(needItem{TeamID: req.TeamID, Kind: needApproval,
				Title: accessNeedTitle(names[subjectOf(req.AccountID)], req.AppName, req.Reason), Link: "/access/requests/" + req.ID,
				Source: sourceHatchyard, SourceRef: accessNeedRef(req.ID), CreatedBy: req.AccountID, Approvers: admins}, 0, s.now())
		}
	}
	if err != nil {
		s.logFrom(ctx).Error("a request to open an app could not be added to Needs your input", "err", err)
	}
}

// accessNeedClosed closes request req's item as state (needApproved,
// needDeclined or needDismissed) by actor. A failure is logged.
func (s *Server) accessNeedClosed(ctx context.Context, req accessRequest, state string, actor int64, reason string) {
	it, err := s.store.NeedBySourceRef(req.TeamID, sourceHatchyard, accessNeedRef(req.ID))
	if errors.Is(err, ErrNotFound) {
		return
	}
	if err == nil && it.State == needOpen {
		_, err = s.store.ChangeNeed(req.TeamID, it.ID, s.now(), func(it *needItem) (needEvent, error) {
			if it.State != needOpen {
				return needEvent{}, errNeedNotOpen
			}
			closeNeed(it, state, actor, false, reason, s.now())
			action := needEventDecide
			if state == needDismissed {
				action = needEventClose
			}
			return needEvent{Action: action, Actor: actor, Detail: state + " on the request's page"}, nil
		})
	}
	if err != nil && !errors.Is(err, errNeedNotOpen) {
		s.logFrom(ctx).Error("a request's item in Needs your input could not be closed", "err", err)
	}
}

// --- deciding ---

// accessOf is the request in the path for a team admin, or false after
// answering the page.
func (s *Server) accessOf(w http.ResponseWriter, r *http.Request) (accessRequest, bool) {
	if !s.canAdmin(r) {
		s.message(w, http.StatusForbidden, "Only team admins can do this",
			"Only a team admin can decide who may open an app. Ask one of them.")
		return accessRequest{}, false
	}
	req, err := s.store.accessRequestOf(stateOf(r).member.TeamID, r.PathValue("id"))
	if errors.Is(err, ErrNotFound) {
		s.message(w, http.StatusNotFound, "Request not found", "There is no such request in your team. Go to the start page.")
		return accessRequest{}, false
	}
	if err != nil {
		panic(err)
	}
	return req, true
}

// accessLineOf is req as the pages show it, with names from names.
func accessLineOf(req accessRequest, names map[string]string) accessLine {
	who := names[subjectOf(req.AccountID)]
	if who == "" {
		who = "A former member"
	}
	by := names[subjectOf(req.DecidedBy)]
	if by == "" {
		by = "a team admin"
	}
	l := accessLine{Who: who, Asked: day(req.CreatedAt), Reason: req.Reason, Note: req.Note}
	switch req.State {
	case reqOpen:
		l.Outcome = "Waiting for a team admin."
	case reqApproved, reqReplaced:
		switch {
		case req.waiting() && req.EndsAt.IsZero():
			l.Outcome = "Approved for good by " + by + " on " + day(req.DecidedAt) + "; waiting for its change to go live."
		case req.waiting():
			l.Outcome = "Approved by " + by + " on " + day(req.DecidedAt) + ", until " + day(req.EndsAt) + "; waiting for its change to go live."
		case req.EndsAt.IsZero():
			l.Outcome = "Approved for good by " + by + " on " + day(req.DecidedAt) + "."
		default:
			l.Outcome = "Approved by " + by + " on " + day(req.DecidedAt) + ", until " + day(req.EndsAt) + "."
		}
	case reqEnded:
		l.Outcome = "Approved by " + by + " on " + day(req.DecidedAt) + ". Access ended on " + day(req.EndedAt) + "."
	case reqDenied:
		l.Outcome = "Declined by " + by + " on " + day(req.DecidedAt) + "."
	case reqDropped:
		l.Outcome = "Closed: they are no longer on the team."
	}
	return l
}

// accessDecidePage is GET /access/requests/{id}.
func (s *Server) accessDecidePage(w http.ResponseWriter, r *http.Request) {
	req, ok := s.accessOf(w, r)
	if !ok {
		return
	}
	s.renderDecide(w, r, http.StatusOK, req, "", "")
}

func (s *Server) renderDecide(w http.ResponseWriter, r *http.Request, status int, req accessRequest, errMsg, notice string) {
	names, err := s.store.accountNames([]int64{req.AccountID, req.DecidedBy})
	if err != nil {
		panic(err)
	}
	if req.HeldChange > 0 {
		req = s.settleAccess(r.Context(), req)
		if req.waiting() {
			if l := s.accessHeldLine(r.Context(), req); l != nil {
				setHeldLine(w, l)
			}
		}
	}
	l := accessLineOf(req, names)
	v := &accessPage{AppName: req.AppName, Req: &l}
	if notice != "" {
		v.Lines = []string{notice}
	}
	if req.State == reqOpen {
		v.Decide = &accessDecide{Action: "/access/requests/" + req.ID, NoteMax: accessNoteMax}
	}
	s.renderAccess(w, r, status, l.Who+" asks to open "+req.AppName, errMsg, v)
}

// accessDecideSubmit is POST /access/requests/{id}: approve (for good, 7
// or 30 days) or deny with an optional note.
func (s *Server) accessDecideSubmit(w http.ResponseWriter, r *http.Request) {
	req, ok := s.accessOf(w, r)
	if !ok {
		return
	}
	if req.HeldChange > 0 {
		req = s.settleAccess(r.Context(), req)
	}
	if req.waiting() {
		s.renderDecide(w, r, http.StatusConflict, req, accessWaitingRefusal(req.HeldChange), "")
		return
	}
	if req.State != reqOpen {
		s.renderDecide(w, r, http.StatusConflict, req, "This request was already decided. Nothing was changed.", "")
		return
	}
	admin := stateOf(r).member.AccountID
	switch r.PostForm.Get("decision") {
	case "approve":
		var ends time.Time
		switch r.PostForm.Get("for") {
		case "good":
		case "7":
			ends = s.now().Add(7 * 24 * time.Hour)
		case "30":
			ends = s.now().Add(30 * 24 * time.Hour)
		default:
			s.renderDecide(w, r, http.StatusBadRequest, req, "Choose for how long: for good, 7 days or 30 days. Nothing was changed.", "")
			return
		}
		s.approveAccess(w, r, req, admin, ends)
	case "deny":
		note, ok := freeText(r.PostForm.Get("note"), accessNoteMax)
		if !ok {
			s.renderDecide(w, r, http.StatusBadRequest, req, "Keep the note to at most 500 characters. Nothing was changed.", "")
			return
		}
		got, err := s.store.decideAccess(req.TeamID, req.ID, reqDenied, admin, note, time.Time{}, s.now())
		if errors.Is(err, errAccessDecided) {
			s.renderDecide(w, r, http.StatusConflict, req, "This request was already decided. Nothing was changed.", "")
			return
		}
		if err != nil {
			panic(err)
		}
		s.accessNeedClosed(r.Context(), got, needDeclined, admin, "")
		s.mailAccessDecided(r.Context(), got)
		s.audit(admin, "access_denied", "stack "+got.StackID+" app "+got.AppID+" account "+subjectOf(got.AccountID))
		s.renderDecide(w, r, http.StatusOK, got, "", "Declined. We emailed them.")
	default:
		s.renderDecide(w, r, http.StatusBadRequest, req, "Choose Approve or Deny. Nothing was changed.", "")
	}
}

// approveAccess adds the asker to the app's people on its server, then
// records the approval. An asker no longer on the team closes the request.
func (s *Server) approveAccess(w http.ResponseWriter, r *http.Request, req accessRequest, admin int64, ends time.Time) {
	ctx := r.Context()
	if _, err := s.store.TeamMember(req.TeamID, req.AccountID); errors.Is(err, ErrNotFound) {
		got, err := s.store.decideAccess(req.TeamID, req.ID, reqDropped, admin, "", time.Time{}, s.now())
		if err != nil && !errors.Is(err, errAccessDecided) {
			panic(err)
		}
		s.accessNeedClosed(ctx, req, needDismissed, admin, "They are no longer on the team.")
		if err == nil {
			req = got
		}
		s.renderDecide(w, r, http.StatusConflict, req, "They are no longer on the team, so the request was closed. Nothing else was changed.", "")
		return
	} else if err != nil {
		panic(err)
	}
	lasting, status, msg, held := s.addToApp(ctx, req, admin)
	if status != 0 {
		s.renderDecide(w, r, status, req, msg, "")
		return
	}
	if lasting {
		// Already on the list for good: a time would take that away.
		ends = time.Time{}
	}
	got, err := s.store.decideAccess(req.TeamID, req.ID, reqApproved, admin, "", ends, s.now())
	if errors.Is(err, errAccessDecided) {
		s.renderDecide(w, r, http.StatusConflict, req, "This request was already decided. Nothing else was changed.", "")
		return
	}
	if err != nil {
		panic(err)
	}
	how := "for good"
	if !ends.IsZero() {
		how = "until " + ts(ends)
	}
	if held > 0 {
		// The workspace holds the addition for approval: the grant is
		// recorded now, with its end, so the access sweep ends it on
		// time whatever the change does; it waits for change held, and
		// the item in Needs your input, the mail and "they can open it"
		// wait for it to go live (settleAccess).
		if err := s.store.holdAccess(got.ID, held); err != nil {
			panic(err)
		}
		got.HeldChange = held
		s.audit(admin, "access_approval_held", "stack "+got.StackID+" app "+got.AppID+" account "+subjectOf(got.AccountID)+" "+how+" change "+strconv.FormatInt(held, 10))
		s.renderDecide(w, r, http.StatusOK, got, "", "")
		return
	}
	s.accessNeedClosed(ctx, got, needApproved, admin, "")
	s.mailAccessDecided(ctx, got)
	s.audit(admin, "access_approved", "stack "+got.StackID+" app "+got.AppID+" account "+subjectOf(got.AccountID)+" "+how)
	s.renderDecide(w, r, http.StatusOK, got, "", "Approved. They can open "+got.AppName+" now, and we emailed them.")
}

// accessApp is the server client and app of request req, read now.
func (s *Server) accessApp(ctx context.Context, req accessRequest) (*client.Client, gateway.App, Install, error) {
	in, err := s.store.teamInstallOfStack(req.TeamID, req.StackID)
	if err != nil {
		return nil, gateway.App{}, Install{}, err
	}
	c, ok := s.installClient(&in)
	if !ok {
		return nil, gateway.App{}, Install{}, errKeyUnopened
	}
	// The app's people are about to change: the request page reads them
	// again.
	s.accessApps.drop(in.ID)
	ctx, cancel := context.WithTimeout(ctx, gatewayTimeout)
	defer cancel()
	a, err := c.App(ctx, req.AppID)
	return c, a, in, err
}

// addToApp puts req's asker on the app's people, as an addition the
// server makes to its list as saved (no read-modify-write). lasting
// reports that they already had a place for good there, or need none
// (everyone on the team may open it): an approval for a time must then
// not end it. It answers a status and the page's words when it could not.
func (s *Server) addToApp(ctx context.Context, req accessRequest, admin int64) (lasting bool, status int, msg string, held int64) {
	c, a, in, err := s.accessApp(ctx, req)
	if errors.Is(err, ErrNotFound) || client.StatusCode(err) == http.StatusNotFound || (err == nil && appGone(a.State)) {
		return false, http.StatusConflict, "This app is no longer on the team's servers. Nothing was changed.", 0
	}
	if err != nil {
		s.log.WarnContext(ctx, "an app's server could not be read to approve a request", "err", err)
		return false, http.StatusBadGateway, accessCantReadText + " Nothing was changed.", 0
	}
	if a.Access != gateway.AccessMembers || a.MemberScope != gateway.MemberScopeListed {
		return true, 0, "", 0
	}
	if slices.Contains(a.Members, req.AccountID) {
		timed, err := s.store.hasRunningGrant(req.TeamID, req.StackID, req.AppID, req.AccountID)
		if err != nil {
			panic(err)
		}
		if !timed {
			return true, 0, "", 0
		}
	}
	// The approving admin adds them (acting, with their role now).
	who, ok := s.memberActing(in, req.TeamID, admin)
	if !ok {
		return false, http.StatusForbidden, "Only a team admin can approve this. Nothing was changed.", 0
	}
	cctx, cancel := context.WithTimeout(client.WithActing(client.WithoutActing(ctx), who), gatewayTimeout)
	defer cancel()
	if _, err := c.AddAppMembers(cctx, a.ID, []int64{req.AccountID}); err != nil {
		if client.StatusCode(err) == http.StatusBadRequest {
			if t := client.RefusalText(err); t != "" {
				return false, http.StatusBadRequest, sentence(t) + " Nothing was changed.", 0
			}
		}
		s.log.WarnContext(ctx, "an app's server did not take a new person", "err", err)
		return false, http.StatusBadGateway, "The app's server did not take the change. Try again in a minute. Nothing was changed.", 0
	}
	s.accessApps.drop(in.ID)
	if who != nil {
		if h := who.Held(); h.Waiting() {
			// Held for the team's approval: they can open it once the
			// change goes live.
			return false, 0, "", h.Change
		}
	}
	return false, 0, "", 0
}

// appsCacheFor is how long the request page keeps a server's apps: a
// page anyone on the team may load must not call the server each time.
const appsCacheFor = 30 * time.Second

// appsCache is each server's app list, by install row, for appsCacheFor.
type appsCache struct {
	mu sync.Mutex
	m  map[string]cachedApps
}

type cachedApps struct {
	apps []gateway.App
	at   time.Time
}

// get is install row's apps, read through c when not kept or older than
// appsCacheFor. The lock is not held while the server is read, so a slow
// server holds up no other.
func (k *appsCache) get(ctx context.Context, row string, now time.Time, c *client.Client) ([]gateway.App, error) {
	k.mu.Lock()
	e, ok := k.m[row]
	k.mu.Unlock()
	if ok && now.Sub(e.at) < appsCacheFor && !now.Before(e.at) {
		return e.apps, nil
	}
	ctx, cancel := context.WithTimeout(ctx, gatewayTimeout)
	defer cancel()
	apps, err := c.ListApps(ctx)
	if err != nil {
		return nil, err
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.m == nil {
		k.m = map[string]cachedApps{}
	}
	for r, e := range k.m { // forget the old ones
		if now.Sub(e.at) >= appsCacheFor {
			delete(k.m, r)
		}
	}
	k.m[row] = cachedApps{apps: apps, at: now}
	return apps, nil
}

// drop forgets install row's apps, after a change made here.
func (k *appsCache) drop(row string) {
	k.mu.Lock()
	delete(k.m, row)
	k.mu.Unlock()
}

// --- mail ---

// mailAccessDecided emails the asker the decision on req. A failure to
// queue it is logged.
func (s *Server) mailAccessDecided(ctx context.Context, req accessRequest) {
	acct, err := s.store.AccountByID(req.AccountID)
	if err != nil {
		if !errors.Is(err, ErrNotFound) {
			s.logFrom(ctx).Error("the person who asked to open an app could not be read", "err", err)
		}
		return
	}
	var subject, body string
	switch req.State {
	case reqApproved:
		subject = "You can open " + req.AppName + " now"
		body = "A team admin approved your request to open " + req.AppName + "."
		if !req.EndsAt.IsZero() {
			body += " Your access lasts until " + day(req.EndsAt) + "."
		}
		body += "\n\nOpen it from the app's address, or from your team's apps: " + s.publicURL + "/apps\n"
	case reqDenied:
		subject = "Your request to open " + req.AppName
		body = "A team admin declined your request to open " + req.AppName + "."
		if req.Note != "" {
			body += "\n\nTheir note:\n" + req.Note
		}
		body += "\n\nYou can ask again from the app's address.\n"
	default:
		return
	}
	if err := s.enqueueMail("access-decided:"+req.ID, acct.Email, subject, body); err != nil {
		s.logFrom(ctx).Error("the email about a request to open an app could not be queued", "err", err)
	}
}

// mailAccessAsked tells each admin of team teamID of its requests they
// were not told of, in one email each, once the oldest is accessMailWait
// old.
func (s *Server) mailAccessAsked(ctx context.Context) {
	now := s.now()
	teams, err := s.store.accessMailTeams(now.Add(-accessMailWait))
	if err != nil {
		s.log.ErrorContext(ctx, "the access sweep could not read the requests to email", "err", err)
		return
	}
	for _, team := range teams {
		reqs, err := s.store.unmailedAccess(team)
		if err != nil || len(reqs) == 0 {
			if err != nil {
				s.log.ErrorContext(ctx, "the access sweep could not read a team's requests", "err", err)
			}
			continue
		}
		var ids, lines []string
		var who []int64
		for _, q := range reqs {
			ids = append(ids, q.ID)
			who = append(who, q.AccountID)
		}
		names, err := s.store.accountNames(who)
		if err != nil {
			s.log.ErrorContext(ctx, "the access sweep could not read who asked", "err", err)
			continue
		}
		for _, q := range reqs {
			if q.State != reqOpen {
				continue
			}
			l := names[subjectOf(q.AccountID)] + " asks to open " + q.AppName + "."
			if q.Reason != "" {
				l += "\nWhy: " + q.Reason
			}
			l += "\nDecide: " + s.publicURL + "/access/requests/" + q.ID
			lines = append(lines, l)
		}
		// The email's key names the whole batch, so a batch that differs
		// in any request is a new email.
		sorted := slices.Clone(ids)
		slices.Sort(sorted)
		batch := hashToken(strings.Join(sorted, ","))
		ok := true
		if len(lines) > 0 {
			ms, err := s.store.TeamMembers(team)
			if err != nil {
				s.log.ErrorContext(ctx, "the access sweep could not read a team's admins", "err", err)
				continue
			}
			subject := "Someone asks to open an app"
			if len(lines) > 1 {
				subject = strconv.Itoa(len(lines)) + " people ask to open apps"
			}
			body := strings.Join(lines, "\n\n") + "\n\nThey are also in Needs your input.\n"
			for _, m := range ms {
				if m.Role != RoleAdmin || m.Expired(now) {
					continue
				}
				if err := s.enqueueMail("access-asked:"+batch+":"+subjectOf(m.AccountID), m.Email, subject, body); err != nil {
					s.log.ErrorContext(ctx, "an email about requests to open apps could not be queued", "err", err)
					ok = false
				}
			}
		}
		if !ok {
			continue
		}
		if err := s.store.markAccessMailed(ids, now); err != nil {
			s.log.ErrorContext(ctx, "the access sweep could not mark requests as told", "err", err)
		}
	}
}

// --- the sweep ---

// SweepAccess is one access sweep: the admins' emails that are due, then
// the grants for a time that have ended.
func (s *Server) SweepAccess(ctx context.Context) {
	s.mailAccessAsked(ctx)
	s.settleHeldAccess(ctx)
	s.settlePageForgets(ctx)
	s.endAccessGrants(ctx)
}

// settleHeldAccess settles each approval still waiting for its change
// (settleAccess).
func (s *Server) settleHeldAccess(ctx context.Context) {
	after := ""
	for {
		held, err := s.store.heldAccessAfter(after, accessSweepBatch)
		if err != nil {
			s.log.ErrorContext(ctx, "the access sweep could not read the approvals that wait for a change", "err", err)
			return
		}
		for _, req := range held {
			if ctx.Err() != nil {
				return
			}
			s.settleAccess(ctx, req)
		}
		if len(held) < accessSweepBatch {
			return
		}
		after = held[len(held)-1].ID
	}
}

// heldOutcome is where an approval's change stands, as settleAccess
// acts on it.
type heldOutcome int

const (
	// heldWaits: the change is open, or could not be read now.
	heldWaits heldOutcome = iota
	// heldLive: the change went live.
	heldLive
	// heldNotLive: the change ended without going live, or it or its
	// server is gone.
	heldNotLive
)

// accessChangeOf reads req's change on its server: the install, the
// change (when read) and the outcome.
func (s *Server) accessChangeOf(ctx context.Context, req accessRequest) (Install, model.Change, heldOutcome) {
	return s.heldChangeOf(ctx, req.TeamID, req.StackID, req.HeldChange)
}

// heldChangeOf is where change n on team teamID's stack stackID stands: a
// server or change that is gone did not go live; one that does not
// answer still waits.
func (s *Server) heldChangeOf(ctx context.Context, teamID int64, stackID string, n int64) (Install, model.Change, heldOutcome) {
	in, err := s.store.teamInstallOfStack(teamID, stackID)
	if errors.Is(err, ErrNotFound) {
		return Install{}, model.Change{}, heldNotLive
	}
	if err != nil {
		return Install{}, model.Change{}, heldWaits
	}
	c, ok := s.installClient(&in)
	if !ok {
		return in, model.Change{}, heldWaits
	}
	cctx, cancel := context.WithTimeout(ctx, gatewayTimeout)
	defer cancel()
	cv, err := c.GetChange(cctx, n)
	switch {
	case client.StatusCode(err) == http.StatusNotFound:
		return in, model.Change{}, heldNotLive
	case err != nil, cv.Change.State.Open():
		return in, cv.Change, heldWaits
	case cv.Change.State == model.ChangeLive:
		return in, cv.Change, heldLive
	}
	return in, cv.Change, heldNotLive
}

// mayStillOpen reports whether req's person may open its app by another
// way than req: another approval live and not ended, or for good (as a
// team admin's adding them makes it). Taking them off is then wrong. An
// error counts as yes: nobody is taken off on a guess.
func (s *Server) mayStillOpen(ctx context.Context, req accessRequest) bool {
	ok, err := s.store.accessEntitled(req.TeamID, req.StackID, req.AppID, req.AccountID, req.ID, s.now())
	if err != nil {
		s.log.ErrorContext(ctx, "whether a person may still open an app could not be read", "err", err)
		return true
	}
	return ok
}

// settleAccess settles approval req, which waits for its change, by
// where that change stands now, deciding from its row as it is (each
// step happens once), and answers req as it is then:
//   - still open (or not readable now): it waits;
//   - live: it no longer waits; while it runs, the item in Needs your
//     input closes and the asker is emailed; when its time ended while
//     the change waited, the person is taken off again, unless they may
//     still open the app another way (mayStillOpen);
//   - did not go live (declined, failed, cancelled, the change or its
//     server gone): the grant is cancelled and the request is open again
//     for an admin.
func (s *Server) settleAccess(ctx context.Context, req accessRequest) accessRequest {
	if req.HeldChange == 0 {
		return req
	}
	_, ch, out := s.accessChangeOf(ctx, req)
	switch out {
	case heldWaits:
		return req
	case heldNotLive:
		got, done, err := s.store.cancelHeldAccess(ctx, req.ID, accessChangeEndedNote(ch.State))
		if err != nil {
			s.log.ErrorContext(ctx, "an approval whose change did not go live could not be cancelled", "err", err)
			return req
		}
		if done {
			s.audit(0, "access_approval_cancelled", "stack "+req.StackID+" app "+req.AppID+" account "+subjectOf(req.AccountID)+" change "+strconv.FormatInt(req.HeldChange, 10)+" "+string(ch.State))
			if got.State == reqDenied {
				s.accessNeedClosed(ctx, got, needDismissed, 0, got.Note)
			}
		}
		return got
	}
	cur, err := s.store.accessRequestOf(req.TeamID, req.ID)
	if err != nil {
		return req
	}
	switch {
	case cur.HeldChange == 0:
		return cur
	case cur.State == reqEnded:
		if !s.mayStillOpen(ctx, cur) {
			if err := s.removeFromApp(ctx, cur); err != nil {
				s.log.WarnContext(ctx, "a person whose access ended while its change waited could not be taken off an app yet; the access sweep tries again", "err", err)
				return cur
			}
		}
		got, done, err := s.store.settleHeldLive(ctx, cur.ID, reqEnded)
		if err != nil {
			s.log.ErrorContext(ctx, "an approval's change going live could not be recorded", "err", err)
			return cur
		}
		if done {
			got.HeldChange = 0
			s.audit(0, "access_ended_change_live", "stack "+got.StackID+" app "+got.AppID+" account "+subjectOf(got.AccountID))
		}
		return got
	case cur.State == reqApproved:
		got, done, err := s.store.settleHeldLive(ctx, cur.ID, reqApproved)
		if err != nil {
			s.log.ErrorContext(ctx, "an approval's change going live could not be recorded", "err", err)
			return cur
		}
		if !done {
			if got.State == reqEnded && got.HeldChange != 0 {
				// Its time ended in between: settle it as ended.
				return s.settleAccess(ctx, got)
			}
			return got
		}
		got.HeldChange = 0
		s.accessNeedClosed(ctx, got, needApproved, got.DecidedBy, "")
		s.mailAccessDecided(ctx, got)
		s.audit(0, "access_approval_live", "stack "+got.StackID+" app "+got.AppID+" account "+subjectOf(got.AccountID))
		return got
	}
	return cur
}

// accessHeldLine is the page's line for approval req, which waits for its
// change: the words and the change's page, or when it goes live.
func (s *Server) accessHeldLine(ctx context.Context, req accessRequest) *heldLine {
	in, ch, out := s.accessChangeOf(ctx, req)
	if in.ID == "" {
		return nil
	}
	h := client.Held{Change: req.HeldChange}
	if out == heldWaits && ch.State == model.ChangeScheduled {
		h.GoesLiveAt = ch.GoesLiveAt
	}
	return s.heldLineFor(&in, h, accessHeldText(req.AppName))
}

// RunAccessSweep runs SweepAccess at start and every accessSweepEvery
// until ctx ends.
func (s *Server) RunAccessSweep(ctx context.Context) {
	t := time.NewTicker(accessSweepEvery)
	defer t.Stop()
	for {
		s.SweepAccess(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// endAccessGrants takes each person whose grant for a time has ended off
// the app's people, and records that their access ended. A server that
// does not answer is tried again at the next sweep; an app that is gone
// ends the grant at once.
func (s *Server) endAccessGrants(ctx context.Context) {
	due, err := s.store.dueAccessGrants(s.now(), accessSweepBatch)
	if err != nil {
		s.log.ErrorContext(ctx, "the access sweep could not read the grants that ended", "err", err)
		return
	}
	for _, g := range due {
		if ctx.Err() != nil {
			return
		}
		// Another approval, or a team admin, may keep them on: then only
		// this grant ends.
		if !s.mayStillOpen(ctx, g) {
			if err := s.removeFromApp(ctx, g); err != nil {
				s.log.WarnContext(ctx, "a person whose access ended could not be taken off an app yet; the access sweep tries again", "err", err)
				continue
			}
		}
		ended, err := s.store.endAccessGrant(g.ID, s.now())
		if err != nil {
			s.log.ErrorContext(ctx, "an ended grant could not be recorded", "err", err)
			continue
		}
		if ended {
			s.audit(0, "access_ended", "stack "+g.StackID+" app "+g.AppID+" account "+subjectOf(g.AccountID))
		}
	}
}

// removeFromApp takes g's person off the app's people, as a removal the
// server makes to its list as saved. An app or server that is gone needs
// nothing. With nobody left listed, the team's admins alone may open it.
func (s *Server) removeFromApp(ctx context.Context, g accessRequest) error {
	c, a, in, err := s.accessApp(ctx, g)
	if errors.Is(err, ErrNotFound) || client.StatusCode(err) == http.StatusNotFound || (err == nil && appGone(a.State)) {
		return nil
	}
	if err != nil {
		return err
	}
	if !slices.Contains(a.Members, g.AccountID) {
		return nil
	}
	// Access that ended goes at once: the console's own call.
	cctx, cancel := context.WithTimeout(s.asConsole(ctx, in), gatewayTimeout)
	defer cancel()
	if _, err = c.RemoveAppMembers(cctx, a.ID, []int64{g.AccountID}); err != nil {
		return err
	}
	s.accessApps.drop(in.ID)
	return nil
}

// accessHeldText says an approval waits for its change.
func accessHeldText(app string) string {
	return "Waiting for approval. They can open " + app + " once the change goes live."
}

// accessWaitingRefusal refuses a second decision on an approval that
// waits for change n.
func accessWaitingRefusal(n int64) string {
	return "This request is approved and waits for change #" + strconv.FormatInt(n, 10) + " to go live, so it can't be decided again. If that change is declined, the request opens again. Nothing was changed."
}

// accessChangeEndedNote is why an approval was closed when its change
// ended in state st without going live.
func accessChangeEndedNote(st model.ChangeState) string {
	return "The change that would have added them was " + st.Words() + ", so they were not added."
}

// accessHeldAskerText is the asker's line while their approval waits for
// its change.
func accessHeldAskerText(app string) string {
	return "A team admin approved your request. It waits for the team's change to go live; then you can open " + app + "."
}
