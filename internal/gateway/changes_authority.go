package gateway

// Who may do what in the change queue (changes.go). Everything here is
// pure: it reads an actor, a change and the policy, nothing else, and
// denies when it cannot tell.
//
// An actor is an admin when it is the box's operator, a key made on the
// box (no owner), or a member whose role says admin: the token's role or
// the console's acting body, and, once the console has sent a policy, the
// policy's role too (a member the policy no longer lists is no admin).
// Approvers are the policy's members with Approver set. With no policy
// yet, only admins approve.
//
// An AI approves only as an admin's key whose owner turned on may_approve
// (owner decision, 2026-12-14). A token (an OAuth client such as Hatch)
// never approves: people approve in the console.

import (
	"net/http"
	"slices"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// isAdmin reports whether a acts with admin rights under p.
func isAdmin(a model.ChangeActor, p model.ChangePolicy) bool {
	if a.Operator {
		return true
	}
	if a.Member == "" {
		// A key made on the box acts for the operator.
		return a.Key != "" && a.Client == "" && a.Role == model.RoleAdmin
	}
	if a.Role != model.RoleAdmin {
		return false
	}
	if p.Version >= 1 {
		m, ok := p.Member(a.Member)
		return ok && m.Role == model.RoleAdmin
	}
	return true
}

// isApprover reports whether a is one of p's approvers.
func isApprover(a model.ChangeActor, p model.ChangePolicy) bool {
	if p.Version < 1 {
		return false
	}
	m, ok := p.Member(a.Member)
	return ok && m.Approver
}

// freeRein reports whether a's own changes need no approval under p: the
// operator, an admin acting as a person, or an admin's key or token in
// admin mode.
func freeRein(a model.ChangeActor, p model.ChangePolicy) bool {
	if a.Operator {
		return true
	}
	if a.AI() && a.Mode != model.ChangeModeAdmin {
		return false
	}
	return isAdmin(a, p)
}

// approvalRight says whether a may approve or decline ch under p, in any
// state: nil, or the refusal in plain words.
func approvalRight(a model.ChangeActor, ch model.Change, p model.ChangePolicy) error {
	admin := isAdmin(a, p)
	switch {
	case a.Client != "":
		return refuse(http.StatusForbidden, "An AI client can't approve changes: a person approves them in the console.")
	case a.AI():
		if admin && a.Mode == model.ChangeModeAdmin && a.MayApprove {
			return nil
		}
		return refuse(http.StatusForbidden, "This AI key may not approve changes. An admin can allow it for an admin's key on the Keys page (May approve changes).")
	case admin:
		return nil
	case p.Version < 1:
		return refuse(http.StatusForbidden, "Only admins approve changes for now: the approvers list hasn't reached this server yet.")
	case !isApprover(a, p):
		return refuse(http.StatusForbidden, "You aren't an approver: an admin or an approver decides on this change.")
	case ch.ApproverSet == model.ChangeApproversAdmins:
		return refuse(http.StatusForbidden, "Only an admin may decide on this change.")
	case a.Member == ch.RequestedBy.Member:
		return refuse(http.StatusForbidden, "You asked for this change, so someone else decides on it. To withdraw it, cancel it.")
	}
	return nil
}

// mayApprove says whether a may approve (or decline) ch now under p.
func mayApprove(a model.ChangeActor, ch model.Change, p model.ChangePolicy) error {
	if ch.State != model.ChangeWaitingApproval {
		return refuse(http.StatusConflict, "Change #%d isn't waiting for approval: it is %s.", ch.Number, stateWords(ch.State))
	}
	return approvalRight(a, ch, p)
}

// stillApproved says whether ch's approval still holds under p, as it is
// checked again at go-live: the decider (the requester, for free rein)
// must still have the right.
func stillApproved(ch model.Change, decider model.ChangeActor, p model.ChangePolicy) error {
	if !ch.ApprovalNeeded {
		if freeRein(decider, p) {
			return nil
		}
		return refuse(http.StatusForbidden, "whoever asked for it no longer acts as an admin, so it needs approval")
	}
	if err := approvalRight(decider, ch, p); err != nil {
		return refuse(http.StatusForbidden, "whoever approved it no longer may")
	}
	return nil
}

// mayCancel says whether a may cancel ch: its requester (the same member,
// or the same key or client for one with no member), or an admin or an
// approver.
func mayCancel(a model.ChangeActor, ch model.Change, p model.ChangePolicy) error {
	if !ch.State.Cancellable() {
		return refuse(http.StatusConflict, "Change #%d can't be cancelled: it is %s.", ch.Number, stateWords(ch.State))
	}
	r := ch.RequestedBy
	switch {
	case a.Member != "" && a.Member == r.Member:
		return nil
	case a.Member == "" && r.Member == "" && a.Key != "" && a.Key == r.Key:
		return nil
	case isAdmin(a, p), isApprover(a, p) && !a.AI():
		return nil
	}
	return refuse(http.StatusForbidden, "Only whoever asked for change #%d, an admin or an approver may cancel it.", ch.Number)
}

// mayGoLiveNow says whether a may put ch live at once, outside a window:
// an admin as a person or the operator, for an approved change, never in
// a freeze (unless its kind goes live in freezes).
func mayGoLiveNow(a model.ChangeActor, ch model.Change, p model.ChangePolicy, frozen *model.ChangeFreeze) error {
	switch {
	case a.AI() || !isAdmin(a, p):
		return refuse(http.StatusForbidden, "Only an admin may put a change live now.")
	case ch.State != model.ChangeScheduled:
		return refuse(http.StatusConflict, "Change #%d isn't approved and waiting to go live: it is %s.", ch.Number, stateWords(ch.State))
	case frozen != nil && !model.ChangeKindRules[ch.Kind].SkipsFreezes:
		return refuse(http.StatusConflict, "Nothing goes live during a freeze (%s, %s to %s).", freezeWords(*frozen), frozen.From, frozen.To)
	}
	return nil
}

// freezeWords names a freeze: its reason, or "a freeze".
func freezeWords(f model.ChangeFreeze) string {
	if f.Reason != "" {
		return f.Reason
	}
	return "a freeze"
}

// stateWords is a change's state in plain words.
func stateWords(s model.ChangeState) string {
	if w, ok := changeStateWords[s]; ok {
		return w
	}
	return "in an unknown state"
}

var changeStateWords = map[model.ChangeState]string{
	model.ChangeBuilding:        "waiting for its build",
	model.ChangeWaitingApproval: "waiting for approval",
	model.ChangeScheduled:       "approved and waiting to go live",
	model.ChangeGoingLive:       "going live",
	model.ChangeLive:            "live",
	model.ChangeDeclined:        "declined",
	model.ChangeFailed:          "failed",
	model.ChangeCancelled:       "cancelled",
	model.ChangeSuperseded:      "replaced by a newer change",
	model.ChangeExpired:         "expired",
	model.ChangeRolledBack:      "rolled back",
}

// keyActor is the actor of a key or a token acting on app (a name; "" for
// none), under p. A key's role is its owner's in the policy, or admin for
// a key made on the box; its admin mode covers only its ChangeApps when it
// lists any.
func keyActor(k Key, app string, p model.ChangePolicy) model.ChangeActor {
	if k.Member != "" {
		mode := model.ChangeModeRequest
		if k.ChangeMode == model.ChangeModeAdmin {
			mode = model.ChangeModeAdmin
		}
		return model.ChangeActor{Member: k.Member, Role: k.Role, Key: k.Name, Client: k.ClientID, Mode: mode}
	}
	a := model.ChangeActor{Member: k.Owner, Key: k.Name, Mode: model.ChangeModeRequest, MayApprove: k.MayApprove}
	if k.ChangeMode == model.ChangeModeAdmin && (len(k.ChangeApps) == 0 || slices.Contains(k.ChangeApps, app)) {
		a.Mode = model.ChangeModeAdmin
	}
	if k.Owner == "" {
		a.Role = model.RoleAdmin
	} else if m, ok := p.Member(k.Owner); ok {
		a.Role, a.Email = m.Role, m.Email
	}
	return a
}
