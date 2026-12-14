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
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// keyChangeRow is a key's change settings on the Keys page.
type keyChangeRow struct {
	// Words: its mode, its apps and who approves, as the table says them.
	ModeWords, AppsWords, ApproversWords string
	// Owner is who acts for the key, in words: a member's name, or
	// changeOwnerUnknown or changeOwnerGone. OwnerNote marks the last two.
	Owner     string
	OwnerNote bool
	// Owners are the members an admin may set as the key's owner.
	Owners []keyChoice
	// The form: its choices with the current ones marked.
	Modes, Sets []keyChoice
	Apps        []keyChoice
	MayApprove  bool
	// MayApproveLabel names the switch (changequeue_words.go).
	MayApproveLabel string
	Action          string
	KeyName         string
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
		Action: "/installs/" + in.ID + "/keys/" + k.Name + "/changes", KeyName: k.Name, AppsWords: "All apps"}
	if len(k.ChangeApps) > 0 {
		row.AppsWords = shorten(strings.Join(k.ChangeApps, ", "))
	}
	switch m, ok := members[k.Owner]; {
	case k.Owner == "":
		row.Owner, row.OwnerNote = changeOwnerUnknown, true
	case ok:
		row.Owner = personName(m.Email)
	default:
		row.Owner, row.OwnerNote = changeOwnerGone, true
	}
	for _, sub := range slices.Sorted(maps.Keys(members)) {
		m := members[sub]
		row.Owners = append(row.Owners, keyChoice{Value: sub, Label: m.Email + " (" + string(m.Role) + ")", On: sub == k.Owner})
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

// keyMakersPage is how many key_created rows keyMakers reads at a time.
const keyMakersPage = 500

// keyMakers maps each key name made through the console for workspace in
// (any of the team's rows for the same server) to the account that made
// it, the newest maker of a name first. It reads every key_created row of
// those workspaces after audit row id after, whoever made it: a member who
// left the team made it all the same, and their key then asks for
// approval (they are not in the policy). It pages through the audit, so no
// row is too old. upTo is the newest row read (after when none).
func (s *Store) keyMakers(teamID int64, in *Install, after int64) (out map[string]int64, upTo int64, err error) {
	rows := []string{in.ID}
	ins, err := s.ListInstalls(teamID)
	if err != nil {
		return nil, 0, err
	}
	for _, o := range ins {
		if o.ID != in.ID && o.InstallID != "" && o.InstallID == in.InstallID {
			rows = append(rows, o.ID)
		}
	}
	out, upTo = map[string]int64{}, after
	for _, row := range rows {
		prefix := "install " + row + " key "
		before := int64(1) << 62
		for {
			rs, err := s.db.Query(`SELECT id, account_id, detail FROM audit WHERE action = 'key_created' AND substr(detail, 1, ?) = ? AND id < ? AND id > ?
				ORDER BY id DESC LIMIT ?`, len(prefix), prefix, before, after, keyMakersPage)
			if err != nil {
				return nil, 0, err
			}
			n := 0
			for rs.Next() {
				var (
					id, acct int64
					detail   string
				)
				if err := rs.Scan(&id, &acct, &detail); err != nil {
					rs.Close()
					return nil, 0, err
				}
				n, before, upTo = n+1, id, max(upTo, id)
				if name := detail[len(prefix):]; name != "" {
					if _, seen := out[name]; !seen {
						out[name] = acct
					}
				}
			}
			if err := rs.Close(); err != nil {
				return nil, 0, err
			}
			if err := rs.Err(); err != nil {
				return nil, 0, err
			}
			if n < keyMakersPage {
				break
			}
		}
	}
	return out, upTo, nil
}

// keyMakersMemo keeps what keyMakers read per workspace row, so a sweep
// reads only the audit rows written since the last one: a key with no row
// (made on the server) costs one full read, not one every sweep.
type keyMakersMemo struct {
	mu   sync.Mutex
	byIn map[string]keyMakersRead
}

type keyMakersRead struct {
	makers map[string]int64
	upTo   int64
}

// keyMakersOf is keyMakers for in, reading only the rows since the last
// call for in; a newer maker of a name replaces an older one.
func (s *Server) keyMakersOf(in *Install) (map[string]int64, error) {
	m := &s.keyMakersMemo
	m.mu.Lock()
	defer m.mu.Unlock()
	had := m.byIn[in.ID]
	got, upTo, err := s.store.keyMakers(in.TeamID, in, had.upTo)
	if err != nil {
		return nil, err
	}
	if had.makers == nil {
		had.makers = map[string]int64{}
	}
	maps.Copy(had.makers, got)
	had.upTo = upTo
	if m.byIn == nil {
		m.byIn = map[string]keyMakersRead{}
	}
	m.byIn[in.ID] = had
	return maps.Clone(had.makers), nil
}

// backfillKeyOwners gives every live client key of in that has no owner
// the account that made it, from the console's key_created audit. A key
// with no such row (made on the server, or before the audit) keeps no
// owner: it is logged once, and the Keys page asks an admin to set who
// acts for it. A server older than the change queue is left alone.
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
	var (
		makers  map[string]int64
		bundles []gateway.Bundle
	)
	for _, k := range keys {
		if k.Owner != "" || !aiKey(k) || k.IsOperator() || !keyNamePattern.MatchString(k.Name) {
			continue
		}
		if makers == nil {
			if makers, err = s.keyMakersOf(in); err != nil {
				s.log.ErrorContext(ctx, "the key makers could not be read from the audit", "install", in.ID, "err", err)
				return
			}
			if bundles, err = c.ListBundles(ctx); err != nil {
				return
			}
		}
		if platformKeyNote(k, bundles) != "" {
			continue
		}
		acct, ok := makers[k.Name]
		if !ok {
			if s.ownerUnknown.first(in.ID + " " + k.Name) {
				s.log.InfoContext(ctx, "a key has no owner and the console did not make it; an admin sets who acts for it on the Keys page", "install", in.ID, "key", k.Name)
			}
			continue
		}
		owner := subjectOf(acct)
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
	// owner, when chosen, is who acts for the key: a member of this team.
	if owner := f.Get("owner"); owner != "" {
		if _, ok := s.membersByAccount(in.TeamID)[owner]; !ok {
			again(http.StatusBadRequest, "Choose who acts for the key from the team's members.")
			return
		}
		p.Owner = &owner
	}
	if _, err := c.SetKeyChange(ctx, name, p); err != nil {
		switch client.StatusCode(err) {
		case http.StatusNotFound:
			again(http.StatusConflict, "The workspace doesn't know this key, or runs a Hatchyard older than the change queue. Reload the page; if the key is still listed, upgrade the workspace in its settings.")
		case http.StatusBadRequest:
			again(http.StatusBadRequest, "The workspace refused it: "+shorten(gatewayWords(err)))
		default:
			again(http.StatusBadGateway, s.problemText(r, in, err))
		}
		return
	}
	detail := "install " + in.ID + " key " + name + " mode " + mode + " approvers " + set + " may_approve " + onOff(may) + " apps " + strconv.Itoa(len(chosen))
	if p.Owner != nil {
		// Who acts for the key: its changes count as theirs.
		detail += " owner " + *p.Owner
	}
	s.audit(st.account.ID, "key_changes_set", detail)
	s.renderKeys(w, r, in, http.StatusOK, "", "Saved. "+name+" "+strings.ToLower(changeModeWords[mode][:1])+changeModeWords[mode][1:]+".", "", nil)
}
