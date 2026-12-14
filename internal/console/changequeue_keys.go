package console

// How an AI key's changes are decided (design: change queue, 3.5 and
// 5.3), on the Keys page, for team admins after a recent sign-in:
//
//   - "Acts as an admin (no approval)" or "Asks for approval", and the
//     apps it acts as an admin on (none ticked: all);
//   - who approves its changes: approvers and admins, or admins only;
//   - whether it may approve others' changes (off unless ticked, the
//     owner's rule for an admin's AI).
//
// Every new key records the admin who made it as its owner, and the issuer
// sweep fills in the owner of older keys from the console's audit
// (keyMembers), so a key whose owner stops being an admin only asks.

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// keyChangeRow is a key's change settings on the Keys page.
type keyChangeRow struct {
	// Words: its mode, its apps and who approves, as the table says them.
	ModeWords, AppsWords, ApproversWords string
	// Owner is who made the key, "" when not known.
	Owner string
	// The form: its choices with the current ones marked.
	Modes, Sets []keyChoice
	Apps        []keyChoice
	MayApprove  bool
	// MayApproveLabel names the switch (changequeue_words.go).
	MayApproveLabel string
	Action          string
	// StepUp and StepUpHref ask for a recent sign-in before saving.
	StepUp, StepUpHref string
}

// keyChoice is one choice in the form.
type keyChoice struct {
	Value, Label string
	On           bool
}

// keyChangeRowOf is k's row, for a team admin, given the workspace's app
// names (nil when not known) and the team's members by account id.
func (s *Server) keyChangeRowOf(r *http.Request, in *Install, k gateway.Key, apps []string, members map[string]Membership) *keyChangeRow {
	mode := k.ChangeMode
	if mode == "" {
		mode = model.ChangeModeAdmin
	}
	set := k.ChangeApproverSet
	if set == "" {
		set = model.ChangeApproversAny
	}
	row := &keyChangeRow{ModeWords: changeModeWords[mode], ApproversWords: changeApproverSetWords[set], MayApprove: k.MayApprove, MayApproveLabel: changeMayApproveLabel,
		Action: "/installs/" + in.ID + "/keys/" + k.Name + "/changes", AppsWords: "All apps"}
	if len(k.ChangeApps) > 0 {
		row.AppsWords = shorten(strings.Join(k.ChangeApps, ", "))
	}
	if m, ok := members[k.Owner]; ok {
		row.Owner = personName(m.Email)
	}
	for _, v := range []string{model.ChangeModeAdmin, model.ChangeModeRequest} {
		row.Modes = append(row.Modes, keyChoice{Value: v, Label: changeModeWords[v], On: v == mode})
	}
	for _, v := range []string{model.ChangeApproversAny, model.ChangeApproversAdmins} {
		row.Sets = append(row.Sets, keyChoice{Value: v, Label: changeApproverSetWords[v], On: v == set})
	}
	for _, a := range apps {
		row.Apps = append(row.Apps, keyChoice{Value: a, Label: a, On: slices.Contains(k.ChangeApps, a)})
	}
	if !s.recentlyConfirmed(r) {
		row.StepUp, row.StepUpHref = stepUpWords[stepUpChangeRules].Text, stepUpHrefFor("/installs/"+in.ID+"/keys", stepUpChangeRules)
	}
	return row
}

// appNames are the names of a workspace's apps, sorted.
func appNames(apps []gateway.App) []string {
	var out []string
	for _, a := range apps {
		if gateway.CheckAppName(a.Name) == nil && !slices.Contains(out, a.Name) {
			out = append(out, a.Name)
		}
	}
	slices.Sort(out)
	return out
}

// membersByAccount are team teamID's members by account id (subjectOf).
func (s *Server) membersByAccount(teamID int64) map[string]Membership {
	out := map[string]Membership{}
	ms, err := s.store.TeamMembers(teamID)
	if err != nil {
		return out
	}
	for _, m := range ms {
		out[subjectOf(m.AccountID)] = m
	}
	return out
}

// setKeyOwner records accountID as the owner of the key just made. A
// gateway older than the change queue (404) has nowhere to keep it; any
// other failure is logged, and the sweep tries again from the audit.
func (s *Server) setKeyOwner(ctx context.Context, c *client.Client, in *Install, name string, accountID int64) {
	owner := subjectOf(accountID)
	if _, err := c.SetKeyChange(ctx, name, gateway.KeyChangePatch{Owner: &owner}); err != nil && client.StatusCode(err) != http.StatusNotFound {
		s.log.WarnContext(ctx, "a new key's owner could not be recorded on its server; the issuer sweep tries again", "install", in.ID, "err", err)
	}
}

// backfillKeyOwners gives every live client key of in that has no owner
// the member who made it, from the console's key_created audit. A server
// older than the change queue is left alone.
func (s *Server) backfillKeyOwners(ctx context.Context, in *Install) {
	c, ok := s.installClient(in)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 2*gatewayTimeout)
	defer cancel()
	keys, err := c.ListKeys(ctx)
	if err != nil {
		return
	}
	var makers map[string]Membership
	for _, k := range keys {
		if k.Owner != "" || !aiKey(k) || !keyNamePattern.MatchString(k.Name) {
			continue
		}
		if makers == nil {
			makers = s.keyMembers(in.TeamID, in)
		}
		m, ok := makers[k.Name]
		if !ok {
			continue
		}
		owner := subjectOf(m.AccountID)
		if _, err := c.SetKeyChange(ctx, k.Name, gateway.KeyChangePatch{Owner: &owner}); err != nil {
			// 404: a server older than the change queue, or a key revoked
			// just now; either way there is nothing to record.
			if client.StatusCode(err) != http.StatusNotFound {
				s.log.WarnContext(ctx, "a key's owner could not be recorded on its server; the next sweep tries again", "install", in.ID, "err", err)
			}
			return
		}
	}
}

// keyChangeSubmit is POST /installs/{id}/keys/{name}/changes, for team
// admins after a recent sign-in.
func (s *Server) keyChangeSubmit(w http.ResponseWriter, r *http.Request, in *Install) {
	if !s.canAdmin(r) {
		s.teamAdminRefused(w)
		return
	}
	st := stateOf(r)
	name := r.PathValue("name")
	again := func(status int, msg string) { s.renderKeys(w, r, in, status, msg, "", "", nil) }
	if !keyNamePattern.MatchString(name) || len(name) > maxKeyName {
		again(http.StatusBadRequest, "That is not a key name.")
		return
	}
	if !s.recentlyConfirmed(r) {
		again(http.StatusForbidden, stepUpWords[stepUpChangeRules].Text)
		return
	}
	f := r.PostForm
	mode, set := f.Get("change_mode"), f.Get("change_approver_set")
	if _, ok := changeModeWords[mode]; !ok {
		again(http.StatusBadRequest, "Choose whether the key acts as an admin or asks for approval.")
		return
	}
	if _, ok := changeApproverSetWords[set]; !ok {
		again(http.StatusBadRequest, "Choose who approves the key's changes.")
		return
	}
	c, ok := s.installClient(in)
	if !ok {
		again(http.StatusInternalServerError, s.keyUnreadableText(r, in))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*gatewayTimeout)
	defer cancel()
	keys, errK := c.ListKeys(ctx)
	bundles, errB := c.ListBundles(ctx)
	apps, errA := c.ListApps(ctx)
	if err := errors.Join(errK, errB, errA); err != nil {
		again(http.StatusBadGateway, s.problemText(r, in, err))
		return
	}
	i := slices.IndexFunc(keys, func(k gateway.Key) bool { return k.Name == name && !k.Revoked })
	if i < 0 {
		again(http.StatusNotFound, "There is no live key called "+name+" on this workspace.")
		return
	}
	if k := keys[i]; k.IsOperator() || !aiKey(k) || platformKeyNote(k, bundles) != "" {
		again(http.StatusBadRequest, "The console sets how changes are decided only for keys made for AI tools.")
		return
	}
	known := appNames(apps)
	var chosen []string
	for _, a := range f["app"] {
		if !slices.Contains(known, a) {
			again(http.StatusBadRequest, "Choose apps from the list on this page.")
			return
		}
		if !slices.Contains(chosen, a) {
			chosen = append(chosen, a)
		}
	}
	if len(chosen) > model.MaxChangeApps {
		again(http.StatusBadRequest, "Choose at most "+strconv.Itoa(model.MaxChangeApps)+" apps, or none for all of them.")
		return
	}
	if chosen == nil {
		chosen = []string{}
	}
	may := f.Get("may_approve") == "on"
	p := gateway.KeyChangePatch{ChangeMode: &mode, ChangeApps: &chosen, ChangeApproverSet: &set, MayApprove: &may}
	if _, err := c.SetKeyChange(ctx, name, p); err != nil {
		switch client.StatusCode(err) {
		case http.StatusNotFound:
			again(http.StatusConflict, "This workspace's Hatchyard is older than the change queue. Upgrade it in its settings first.")
		case http.StatusBadRequest:
			again(http.StatusBadRequest, "The workspace refused it: "+shorten(gatewayWords(err)))
		default:
			again(http.StatusBadGateway, s.problemText(r, in, err))
		}
		return
	}
	s.audit(st.account.ID, "key_changes_set", "install "+in.ID+" key "+name+" mode "+mode+" approvers "+set+" may_approve "+onOff(may)+" apps "+strconv.Itoa(len(chosen)))
	s.renderKeys(w, r, in, http.StatusOK, "", "Saved. "+name+" "+strings.ToLower(changeModeWords[mode][:1])+changeModeWords[mode][1:]+".", "", nil)
}
