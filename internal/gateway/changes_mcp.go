package gateway

// ChangesBundle is the built-in bundle with which an AI reads and asks for
// changes (changes.go):
//
//   - read:    changes.list and changes.get;
//   - propose: read, plus changes.request and changes.cancel;
//   - approve: read, plus changes.approve and changes.decline;
//   - report:  grant-only, for a pipeline's candidates; never in a token.
//
// Who the caller is comes from its key or token (keyActor): a token's
// member and role, or a key's owner. Approving needs more than the scope:
// an AI approves only as an admin's key with may_approve on
// (changes_authority.go).

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// ChangesBundle is the built-in changes bundle.
func ChangesBundle(g *Gateway) Bundle {
	read := []string{model.ChangesListTool, model.ChangesGetTool}
	propose := append(append([]string{}, read...), model.ChangesRequestTool, model.ChangesCancelTool)
	approve := append(append([]string{}, read...), model.ChangesApproveTool, model.ChangesDeclineTool)
	numberProp := `"number":{"type":"integer","minimum":1,"description":"The change's number, from changes.list"}`
	listSchema := json.RawMessage(`{"type":"object","properties":{` +
		`"app":{"type":"string","description":"Only this app's changes (its name, from apps.list)"},` +
		fmt.Sprintf(`"state":{"type":"string","enum":%s,"description":"%s (the default): changes still waiting or going live; %s: every change"},`, enumJSON(model.ChangeListStates), model.ChangeListOpen, model.ChangeListAll) +
		`"mine":{"type":"boolean","description":"Only the changes you asked for"},` +
		`"since":{"type":"integer","minimum":0,"description":"Only changes that moved since this seq, from an earlier list"},` +
		fmt.Sprintf(`"limit":{"type":"integer","minimum":1,"maximum":%d,"description":"How many, newest first (default %d)"}`, model.MaxChangeList, model.DefaultChangeList) +
		`},"additionalProperties":false}`)
	numberSchema := json.RawMessage(`{"type":"object","properties":{` + numberProp + `},"required":["number"],"additionalProperties":false}`)
	approveSchema := json.RawMessage(`{"type":"object","properties":{` + numberProp + `,"note":{"type":"string","description":"Why, for the history"}},"required":["number"],"additionalProperties":false}`)
	declineSchema := json.RawMessage(`{"type":"object","properties":{` + numberProp + `,"reason":{"type":"string","description":"Why, for whoever asked"}},"required":["number","reason"],"additionalProperties":false}`)
	requestSchema := json.RawMessage(`{"type":"object","properties":{` +
		fmt.Sprintf(`"kind":{"type":"string","enum":%s,"description":"code: a new commit of a site; settings: new settings; remove: take the app down; lockdown: tighten who may reach it; rollback: put an earlier live change back. Each needs the grant that does that work: %s"},`, enumJSON(model.RequestableChangeKinds), kindGrantsWords()) +
		`"app":{"type":"string","description":"The app's name, from apps.list"},` +
		`"commit":{"type":"string","description":"For code: the full 40-character commit to put live"},` +
		`"ref":{"type":"string","description":"For code: the branch or tag the commit is on, for people to read"},` +
		`"rollback_to":{"type":"integer","minimum":1,"description":"For rollback: the number of the live change to put back"},` +
		fmt.Sprintf(`"summary":{"type":"string","maxLength":%d,"description":"What changes, in plain words, for whoever approves it"},`, model.MaxChangeSummary) +
		fmt.Sprintf(`"risk":{"type":"string","enum":%s,"description":"What it could break: %s (%s is the default)"},`, enumJSON(model.ChangeRisks), model.OrWords(model.ChangeRisks), model.ChangeRiskUnknown) +
		`"estimate_minutes":{"type":"integer","minimum":0,"description":"How long going live takes, in minutes"},` +
		`"pages":{"type":"array","items":{"type":"string"},"description":"The pages it changes"},` +
		`"checks":{"type":"array","items":{"type":"string"},"description":"The checks you ran"},` +
		`"pr_url":{"type":"string","description":"An https link to the pull request"},` +
		`"preview_url":{"type":"string","description":"An https link where approvers can see it first"},` +
		`"client_ref":{"type":"string","description":"Your own id for this change: asking again with it gives the same change"}` +
		`},"required":["kind","app","summary"],"additionalProperties":false}`)
	note := " " + model.ChangeNotEnforcedNote
	return Bundle{
		Name: model.ChangesBundleName,
		Tools: []Tool{
			{Name: model.ChangesListTool, InputSchema: listSchema,
				Description: "List the changes asked for on this server, newest first: each with its number, app, kind, state, why it is in that state and when it goes live. Also when the next change window opens, any freeze in force, and seq, to ask only for what moved since." + note,
				Handler: func(ctx HandlerContext, args json.RawMessage) (json.RawMessage, error) {
					var in struct {
						App   string `json:"app"`
						State string `json:"state"`
						Mine  bool   `json:"mine"`
						Since int64  `json:"since"`
						Limit int    `json:"limit"`
					}
					if err := strictJSON(args, &in); err != nil || (in.State != "" && !slices.Contains(model.ChangeListStates, in.State)) {
						return nil, errors.New("the arguments are app, state (" + model.OrWords(model.ChangeListStates) + "), mine, since and limit")
					}
					c := ctxOf(ctx)
					q := ChangeQuery{App: in.App, All: in.State == model.ChangeListAll, Since: in.Since, Limit: in.Limit}
					if in.Mine {
						key, _ := keyFrom(c)
						if key.Member != "" {
							q.Member = key.Member
						} else {
							q.Key = key.Name
						}
					}
					list, err := g.ListChanges(c, q)
					if err != nil {
						return nil, err
					}
					return json.Marshal(list)
				}},
			{Name: model.ChangesGetTool, InputSchema: numberSchema,
				Description: "One change: what it is, who asked and who decided, its candidates, and its history.",
				Handler: func(ctx HandlerContext, args json.RawMessage) (json.RawMessage, error) {
					var in struct {
						Number int64 `json:"number"`
					}
					if err := strictJSON(args, &in); err != nil {
						return nil, errors.New("the only argument is number")
					}
					v, err := g.GetChange(ctxOf(ctx), in.Number)
					if err != nil {
						return nil, err
					}
					return json.Marshal(v)
				}},
			{Name: model.ChangesRequestTool, InputSchema: requestSchema,
				Description: "Ask for a change to an app. Unless you act as an admin, it waits for an admin or an approver to approve it; approved changes go live in the team's change windows (lock-downs and removals at once), never during a freeze. A code change first waits for its build. Asking again with the same client_ref gives the same change." + note,
				Handler: func(ctx HandlerContext, args json.RawMessage) (json.RawMessage, error) {
					var in ChangeRequest
					if err := strictJSON(args, &in); err != nil {
						return nil, errors.New("the arguments are kind, app, commit, ref, rollback_to, summary, risk, estimate_minutes, pages, checks, pr_url, preview_url and client_ref")
					}
					c := ctxOf(ctx)
					pol, err := g.ChangePolicy()
					if err != nil {
						return nil, err
					}
					a, err := g.siteApp(c, in.App)
					if err != nil {
						return nil, err
					}
					key, _ := keyFrom(c)
					actor := keyActor(key, a.Name, pol)
					set := key.ChangeApproverSet
					if key.Member != "" {
						set = model.ChangeApproversAny
					}
					ch, existing, err := g.RequestChange(c, actor, set, changeClient(key), in)
					if err != nil {
						return nil, err
					}
					return changeAnswer(ch, requestMessage(ch, existing))
				}},
			{Name: model.ChangesApproveTool, InputSchema: approveSchema,
				Description: "Approve a change that waits for approval: it goes live in the next change window. Only an admin's key that may approve changes can; people approve in the console.",
				Handler:     g.changeDecisionTool(model.ChangeApprove)},
			{Name: model.ChangesDeclineTool, InputSchema: declineSchema,
				Description: "Decline a change that waits for approval, with the reason whoever asked reads. Only an admin's key that may approve changes can.",
				Handler:     g.changeDecisionTool(model.ChangeDecline)},
			{Name: model.ChangesCancelTool, InputSchema: numberSchema,
				Description: "Withdraw a change you asked for, before it goes live. Admins and approvers may cancel any.",
				Handler:     g.changeDecisionTool(model.ChangeCancel)},
		},
		Scopes: map[string][]string{
			model.ChangesReadScope:    read,
			model.ChangesProposeScope: propose,
			model.ChangesApproveScope: approve,
			model.ChangesReportScope:  {},
		},
		GrantOnly: []string{model.ChangesReportScope},
	}
}

// changeDecisionTool is the tool of one decision, by the caller's key.
func (g *Gateway) changeDecisionTool(d model.ChangeDecision) func(HandlerContext, json.RawMessage) (json.RawMessage, error) {
	return func(ctx HandlerContext, args json.RawMessage) (json.RawMessage, error) {
		var in struct {
			Number int64  `json:"number"`
			Note   string `json:"note"`
			Reason string `json:"reason"`
		}
		if err := strictJSON(args, &in); err != nil || (in.Note != "" && d != model.ChangeApprove) || (in.Reason != "" && d != model.ChangeDecline) {
			return nil, errors.New(map[model.ChangeDecision]string{
				model.ChangeApprove: "the arguments are number and note",
				model.ChangeDecline: "the arguments are number and reason",
				model.ChangeCancel:  "the only argument is number",
			}[d])
		}
		c := ctxOf(ctx)
		pol, err := g.ChangePolicy()
		if err != nil {
			return nil, err
		}
		cur, err := g.GetChange(c, in.Number)
		if err != nil {
			return nil, err
		}
		key, _ := keyFrom(c)
		actor := keyActor(key, cur.Change.AppName, pol)
		var ch model.Change
		switch d {
		case model.ChangeApprove:
			ch, err = g.ApproveChange(c, actor, in.Number, in.Note)
		case model.ChangeDecline:
			ch, err = g.DeclineChange(c, actor, in.Number, in.Reason)
		case model.ChangeCancel:
			ch, err = g.CancelChange(c, actor, in.Number)
		}
		if err != nil {
			return nil, err
		}
		return changeAnswer(ch, fmt.Sprintf("Change #%d: %s", ch.Number, ch.StateReason))
	}
}

// requestMessage says where a change just asked for stands.
func requestMessage(ch model.Change, existing bool) string {
	msg := fmt.Sprintf("Change #%d: %s", ch.Number, ch.StateReason)
	if existing {
		msg = fmt.Sprintf("This is change #%d, asked for before with the same client_ref: %s", ch.Number, ch.StateReason)
	}
	return msg + " " + model.ChangeNotEnforcedNote
}

// changeAnswer is a tool's answer: the change and a sentence.
func changeAnswer(ch model.Change, msg string) (json.RawMessage, error) {
	return json.Marshal(map[string]any{"change": ch, "message": msg})
}

// enumJSON is a list as a JSON schema enum.
func enumJSON[T ~string](xs []T) string {
	b, _ := json.Marshal(xs)
	return string(b)
}

// kindGrantsWords says, for each kind changes.request takes, the grants
// that do its work (model.ChangeKindGrants).
func kindGrantsWords() string {
	parts := make([]string, len(model.RequestableChangeKinds))
	for i, k := range model.RequestableChangeKinds {
		parts[i] = string(k) + " needs " + model.KindGrantWords(k)
	}
	return strings.Join(parts, "; ")
}
