package console

// Changes waiting for approval in the "Needs you" queue (change queue
// design §6). The proposal sweep reads every server's open changes: each
// change waiting for approval gets one approval item (source "hatchyard",
// source_ref "change:<install row>:<n>") for the people who may approve
// it, minus whoever asked for it, linking to the change's page. Once the
// change no longer waits (decided on its page, cancelled, expired), the
// item is dismissed. A person (never the assistant) may decide it from the
// queue: the console checks as its own page does, then asks the server
// with that person acting, and the server checks again.

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// changeNeedPrefix starts the source_ref of a change's approval.
const changeNeedPrefix = "change:"

func changeNeedRef(inID string, n int64) string {
	return changeNeedPrefix + inID + ":" + strconv.FormatInt(n, 10)
}

// parseChangeNeedRef is changeNeedRef read back.
func parseChangeNeedRef(ref string) (inID string, n int64, ok bool) {
	rest, ok := strings.CutPrefix(ref, changeNeedPrefix)
	if !ok {
		return "", 0, false
	}
	inID, num, ok := strings.Cut(rest, ":")
	n, err := strconv.ParseInt(num, 10, 64)
	if !ok || inID == "" || err != nil || n <= 0 {
		return "", 0, false
	}
	return inID, n, true
}

// changeNeedTitle is "Approve a change to <app>: <summary>", cut to
// maxNeedTitle; the summary is left out when it is not one plain line.
func changeNeedTitle(ch model.Change) string {
	app := ch.AppName
	if app == "" {
		app = "a new app"
	}
	t := "Approve change #" + strconv.FormatInt(ch.Number, 10) + " to " + app
	if s := strings.TrimSpace(ch.Summary); s != "" && plainLine(s) {
		t += ": " + s
	}
	if !plainLine(t) {
		t = "Approve change #" + strconv.FormatInt(ch.Number, 10)
	}
	for utf8.RuneCountInString(t) > maxNeedTitle {
		_, size := utf8.DecodeLastRuneInString(t)
		t = t[:len(t)-size]
	}
	return t
}

// changeNeedApprovers are the account ids that may approve ch, as the
// console's own check says (mayApprove): admins, and marked developers
// unless only admins approve it; never whoever asked for it. At most
// maxNeedApprovers, admins first.
func changeNeedApprovers(team changeTeam, ch model.Change) []int64 {
	var admins, devs []int64
	for _, sub := range slices.Sorted(maps.Keys(team.members)) {
		m := team.members[sub]
		if ok, _ := team.mayApprove(&m, ch); !ok || sub == ch.RequestedBy.Member {
			continue
		}
		if m.Role == RoleAdmin {
			admins = append(admins, m.AccountID)
		} else {
			devs = append(devs, m.AccountID)
		}
	}
	out := append(admins, devs...)
	return out[:min(len(out), maxNeedApprovers)]
}

// syncChangeNeeds brings the team's queue in step with in's open changes.
// A server older than the change queue (404) is no error.
func (s *Server) syncChangeNeeds(ctx context.Context, in *Install) error {
	c, ok := s.installClient(in)
	if !ok {
		return errKeyUnopened
	}
	rctx, cancel := context.WithTimeout(ctx, gatewayTimeout)
	l, err := c.ListChanges(rctx, "", false, model.MaxChangeList)
	cancel()
	if client.StatusCode(err) == http.StatusNotFound {
		return nil
	}
	if err != nil {
		return err
	}
	waiting := map[string]bool{}
	var team *changeTeam
	for _, ch := range l.Changes {
		if ch.State != model.ChangeWaitingApproval || ch.Number <= 0 {
			continue
		}
		ref := changeNeedRef(in.ID, ch.Number)
		waiting[ref] = true
		if team == nil {
			t, err := s.changeTeamOf(in.TeamID)
			if err != nil {
				return err
			}
			team = &t
		}
		approvers := changeNeedApprovers(*team, ch)
		it, made, err := s.store.CreateNeed(needItem{TeamID: in.TeamID, Kind: needApproval, Title: changeNeedTitle(ch),
			Link: "/installs/" + in.ID + "/changes/" + strconv.FormatInt(ch.Number, 10), Source: sourceHatchyard, SourceRef: ref,
			Approvers: approvers}, 0, s.now())
		if err != nil {
			s.log.ErrorContext(ctx, "a change's approval could not be added to the queue", "install", in.ID, "err", err)
			continue
		}
		// Who may approve changes as members, marks and roles change: the
		// item follows at every sweep.
		if !made && it.State == needOpen && !slices.Equal(it.Approvers, approvers) {
			if err := s.store.SetNeedApprovers(in.TeamID, it.ID, approvers); err != nil {
				s.log.ErrorContext(ctx, "a change's approvers in the queue could not be updated", "install", in.ID, "err", err)
			}
		}
	}
	// The list holds every open change unless it is full; only then can a
	// waiting change be missing from it, and nothing is dismissed.
	if len(l.Changes) >= model.MaxChangeList {
		return nil
	}
	items, err := s.store.OpenNeeds(in.TeamID)
	if err != nil {
		return err
	}
	for _, it := range items {
		if it.Source != sourceHatchyard || waiting[it.SourceRef] {
			continue
		}
		if inID, _, ok := parseChangeNeedRef(it.SourceRef); ok && inID == in.ID {
			s.dismissChangeNeed(ctx, in.TeamID, it.ID, 0)
		}
	}
	return nil
}

// dismissChangeNeed closes item id: its change no longer waits. by is who
// found that out (0 for the console).
func (s *Server) dismissChangeNeed(ctx context.Context, teamID int64, id string, by int64) {
	_, err := s.store.ChangeNeed(teamID, id, s.now(), func(it *needItem) (needEvent, error) {
		if it.State != needOpen {
			return needEvent{}, errNeedNotOpen
		}
		closeNeed(it, needDismissed, by, false, "The change no longer waits for approval.", s.now())
		return needEvent{Action: needEventClose, Actor: by, Detail: "change no longer waits"}, nil
	})
	if err != nil && !errors.Is(err, errNeedNotOpen) {
		s.log.ErrorContext(ctx, "a change's approval in the queue could not be closed", "err", err)
	}
}

// decideChangeNeed approves or declines the change item it stands for,
// as c's person, after the checks the change's own page makes. A decline
// needs reason. A change that no longer waits dismisses the item and is
// refused.
func (s *Server) decideChangeNeed(r *http.Request, c needsCaller, it needItem, state, reason string) error {
	inID, n, ok := parseChangeNeedRef(it.SourceRef)
	if !ok {
		return refuse(http.StatusConflict, "cannot_decide", "This approval cannot be decided here. Open its link to decide it.")
	}
	// Deciding a change needs a recent sign-in, as on the change's page:
	// the token's sign-in, not merely a token Hatch still holds. The
	// person signs in again (prompt=login) or decides on the page.
	if s.now().Sub(c.v.Grant.AuthTime) > SecretStepUpWindow {
		r := refuse(http.StatusForbidden, "step_up_needed", stepUpWords[stepUpChanges].Text+" Sign in to Hatchyard again, or decide it on its page.")
		r.link = s.publicURL + "/installs/" + inID + "/changes/" + strconv.FormatInt(n, 10)
		return r
	}
	d := model.ChangeApprove
	if state == needDeclined {
		d = model.ChangeDecline
		switch {
		case reason == "":
			return refuse(http.StatusBadRequest, "reason_needed", changeReasonText)
		case utf8.RuneCountInString(reason) > model.MaxChangeSummary || !plainLine(reason):
			return refuse(http.StatusBadRequest, "bad_reason", "Keep the reason to one line of "+strconv.Itoa(model.MaxChangeSummary)+" characters.")
		}
	}
	gone := func() error {
		s.dismissChangeNeed(r.Context(), c.team(), it.ID, c.account())
		return refuse(http.StatusConflict, "change_gone", "This change no longer waits for approval, so the item was closed.")
	}
	in, err := s.store.Install(c.team(), inID)
	if errors.Is(err, ErrNotFound) {
		return gone()
	}
	if err != nil {
		return err
	}
	cl, ok := s.installClient(&in)
	if !ok {
		return refuse(http.StatusBadGateway, "unreachable", "The workspace couldn't be reached. Try again in a minute.")
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*gatewayTimeout)
	defer cancel()
	cv, err := cl.GetChange(ctx, n)
	switch {
	case client.StatusCode(err) == http.StatusNotFound:
		return gone()
	case err != nil:
		return refuse(http.StatusBadGateway, "unreachable", "The workspace couldn't be reached. Try again in a minute.")
	case cv.Change.State != model.ChangeWaitingApproval:
		return gone()
	}
	team, err := s.changeTeamOf(c.team())
	if err != nil {
		return err
	}
	me := c.v.Member
	if ok, why := team.mayApprove(&me, cv.Change); !ok {
		return refuse(http.StatusForbidden, "not_an_approver", why)
	}
	acting := gateway.ChangeActing{Member: subjectOf(c.account()), Email: c.v.Account.Email, Role: string(me.Role)}
	if _, err := cl.DecideChange(ctx, n, d, acting, reason); err != nil {
		if code := client.StatusCode(err); code >= 400 && code < 500 {
			return refuse(http.StatusConflict, "cannot_decide", "The workspace refused it: "+shorten(gatewayWords(err)))
		}
		return refuse(http.StatusBadGateway, "unreachable", "The workspace couldn't be reached. Try again in a minute.")
	}
	s.audit(c.account(), "change_decided", "install "+in.ID+" change "+strconv.FormatInt(n, 10)+" "+string(d)+" from the queue")
	return nil
}
