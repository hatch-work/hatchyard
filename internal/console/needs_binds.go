package console

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/hatch-work/hatchyard/internal/vault"
)

// Credential binds in the "Needs you" queue. When a member asks to use
// another member's personal credential for an app, the console adds an
// approval for the credential's owner (source "hatchyard"). The vault's
// binding stays the one record of the decision: deciding the item over the
// API approves or declines the binding first, and approving or declining
// on the Credentials page closes the item, so the two never disagree.

// bindNeedPrefix starts the source_ref of a bind approval:
// "bind:<credential id>:<app ref>".
const bindNeedPrefix = "bind:"

func bindNeedRef(credID, appRef string) string { return bindNeedPrefix + credID + ":" + appRef }

// parseBindNeedRef splits a ref bindNeedRef made.
func parseBindNeedRef(ref string) (credID, appRef string, ok bool) {
	rest, ok := strings.CutPrefix(ref, bindNeedPrefix)
	if !ok {
		return "", "", false
	}
	credID, appRef, ok = strings.Cut(rest, ":")
	return credID, appRef, ok && credID != "" && appRef != ""
}

// bindNeedTitle is the item's title for an app named appName. It never
// names the credential: others in the team may not see its label.
func bindNeedTitle(appName string) string {
	if appName == "" {
		appName = "an app"
	}
	t := "Approve your credential for " + appName
	for utf8.RuneCountInString(t) > maxNeedTitle {
		_, size := utf8.DecodeLastRuneInString(t)
		t = t[:len(t)-size]
	}
	return t
}

// needBindRequested adds the approval for a bind m just asked for (or
// opens it again, when an earlier one for the same credential and app was
// closed). A failure is logged: the request itself stands, and the owner
// still sees it on the Credentials page.
func (s *Server) needBindRequested(ctx context.Context, m vault.Member, credID, appRef, appName string) {
	f, err := s.vault.FactsOf(ctx, m.TeamID, credID)
	if err != nil || f.Owner == 0 {
		if err != nil {
			s.logFrom(ctx).Error("a bind approval could not be added to the queue", "err", err)
		}
		return
	}
	ref := bindNeedRef(credID, appRef)
	it, created, err := s.store.CreateNeed(needItem{TeamID: m.TeamID, Kind: needApproval, Title: bindNeedTitle(appName),
		Link: "/credentials", Source: sourceHatchyard, SourceRef: ref, CreatedBy: m.AccountID, Approvers: []int64{f.Owner}}, 0, s.now())
	if err != nil {
		s.logFrom(ctx).Error("a bind approval could not be added to the queue", "err", err)
		return
	}
	if created || it.State == needOpen {
		return
	}
	// Open it again only for a request that really waits: asking for a
	// binding already approved changes nothing in the vault.
	if b, err := s.vault.BindingOf(ctx, m.TeamID, credID, appRef); err != nil || b.State != vault.BindingRequested {
		return
	}
	if _, err := s.store.ChangeNeed(m.TeamID, it.ID, s.now(), func(it *needItem) (needEvent, error) {
		if it.State == needOpen {
			return needEvent{}, errNeedNotOpen
		}
		was := it.State
		reopenNeed(it)
		return needEvent{Action: needEventReopen, Actor: m.AccountID, Detail: was + ": asked again"}, nil
	}); err != nil && !errors.Is(err, errNeedNotOpen) {
		s.logFrom(ctx).Error("a bind approval could not be opened again", "err", err)
	}
}

// needBindDecided closes the open approval for a bind that was approved or
// declined (state) by actor on the Credentials page. A failure is logged.
func (s *Server) needBindDecided(ctx context.Context, teamID int64, credID, appRef, state string, actor int64) {
	it, err := s.store.NeedBySourceRef(teamID, sourceHatchyard, bindNeedRef(credID, appRef))
	if errors.Is(err, ErrNotFound) {
		return
	}
	if err == nil && it.State == needOpen {
		decision := "approve"
		if state == needDeclined {
			decision = "decline"
		}
		_, err = s.store.ChangeNeed(teamID, it.ID, s.now(), func(it *needItem) (needEvent, error) {
			if it.State != needOpen {
				return needEvent{}, errNeedNotOpen
			}
			closeNeed(it, state, actor, false, "", s.now())
			return needEvent{Action: needEventDecide, Actor: actor, Detail: decision + " on the Credentials page"}, nil
		})
	}
	if err != nil && !errors.Is(err, errNeedNotOpen) {
		s.logFrom(ctx).Error("a bind approval in the queue could not be closed", "err", err)
	}
}

// syncBindNeeds brings the team's open bind approvals among items in step
// with the vault before they are shown: a binding approved some other way
// closes its item as approved, and a request that no longer waits (its app
// removed, the credential changed or deleted) closes it as dismissed. The
// console (actor 0) closes them. It returns items with those changes; a
// vault or store error is logged and leaves the item as it was.
func (s *Server) syncBindNeeds(ctx context.Context, teamID int64, items []needItem) []needItem {
	for i, it := range items {
		if it.State != needOpen || it.Source != sourceHatchyard {
			continue
		}
		credID, appRef, ok := parseBindNeedRef(it.SourceRef)
		if !ok {
			continue
		}
		b, err := s.vault.BindingOf(ctx, teamID, credID, appRef)
		var state, reason, detail string
		var by int64
		switch {
		case err == nil && b.State == vault.BindingRequested:
			continue
		case err == nil && b.State == vault.BindingActive:
			state, by, detail = needApproved, b.BoundBy, "approved elsewhere"
		case err == nil || errors.Is(err, vault.ErrNotFound):
			state, reason, detail = needDismissed, "The request is no longer waiting.", "request gone"
		default:
			s.logFrom(ctx).Error("a bind approval could not be checked", "err", err)
			continue
		}
		got, err := s.store.ChangeNeed(teamID, it.ID, s.now(), func(it *needItem) (needEvent, error) {
			if it.State != needOpen {
				return needEvent{}, errNeedNotOpen
			}
			closeNeed(it, state, by, false, reason, s.now())
			action := needEventClose
			if state == needApproved {
				action = needEventDecide
			}
			return needEvent{Action: action, Detail: detail}, nil
		})
		if err != nil {
			if !errors.Is(err, errNeedNotOpen) {
				s.logFrom(ctx).Error("a bind approval could not be closed", "err", err)
			}
			continue
		}
		items[i] = got
	}
	return items
}

// decideBind makes the decision on the vault's binding that the console's
// approval it stands for. A request no longer waiting (withdrawn, or the
// app removed) dismisses the item and is refused.
func (s *Server) decideBind(r *http.Request, c needsCaller, it needItem, state string) error {
	if strings.HasPrefix(it.SourceRef, prNeedPrefix) {
		return refuse(http.StatusConflict, "cannot_decide", "Review this pull request in Gitea, then merge or close it there. This item closes on its own when you do.")
	}
	if strings.HasPrefix(it.SourceRef, accessNeedPrefix) {
		return refuse(http.StatusConflict, "cannot_decide", "Open this request's link to approve it for good, for 7 days or for 30 days, or to deny it.")
	}
	credID, appRef, ok := parseBindNeedRef(it.SourceRef)
	if !ok {
		return refuse(http.StatusConflict, "cannot_decide", "This approval cannot be decided here. Open its link to decide it.")
	}
	m := c.v.Member.vaultMember()
	var err error
	if state == needApproved {
		err = s.vault.ApproveBind(r.Context(), m, credID, appRef)
	} else {
		err = s.vault.Withdraw(r.Context(), m, credID, appRef, vault.BindingRequested)
	}
	switch {
	case err == nil:
		return nil
	case errors.Is(err, vault.ErrForbidden):
		return refuse(http.StatusForbidden, "not_an_approver", "Your role cannot approve the use of this credential.")
	case errors.Is(err, vault.ErrNotFound):
		_, cerr := s.store.ChangeNeed(c.team(), it.ID, s.now(), func(it *needItem) (needEvent, error) {
			if it.State != needOpen {
				return needEvent{}, errNeedNotOpen
			}
			closeNeed(it, needDismissed, c.account(), false, "The request is no longer waiting.", s.now())
			return needEvent{Action: needEventClose, Actor: c.account(), Detail: "request gone"}, nil
		})
		if cerr != nil {
			return cerr
		}
		return refuse(http.StatusConflict, "request_gone", "Nobody is waiting for this credential any more, so the item was closed.")
	}
	return err
}
