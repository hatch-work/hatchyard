package console

// The workspace Overview of a workspace with no apps yet: instead of empty
// charts, a short list of first steps, each with a link and a mark that
// says whether it is done, worked out from the team's real state, and a
// small summary of the team.

import (
	"net/http"
	"strconv"
)

// startView is Get started and Your team.
type startView struct {
	Steps []startStep
	// Done is how many Steps are done.
	Done int
	// Plan is the team's plan in words; Workspaces, Apps and Members are
	// counts; Calls is MCP tool calls in the chart's days, "" when there
	// were none or they are not known.
	Plan                     string
	Workspaces, Apps, Member int
	Calls                    string
}

// startStep is one first step.
type startStep struct {
	Title string
	// Words say what the step does while it is not done, and what was
	// done once it is.
	Words string
	Done  bool
	// Next is the first step not done: its link is the page's one
	// primary button.
	Next bool
	// Href and Button are the step's link; "" when the member cannot take
	// the step themselves.
	Href, Button string
}

// workspaceEmpty reports whether ws is a workspace whose apps were read
// and that has none: its Overview is Get started.
func workspaceEmpty(ws *wsView) bool { return ws.AppsRead && ws.AppTotal == 0 }

// startOf fills Get started for workspace in. usage is the MCP tool calls
// read for the chart, known when usageKnown.
func (s *Server) startOf(r *http.Request, in *Install, ws *wsView, usage mcpUsage, usageKnown bool) *startView {
	st := stateOf(r)
	admin := s.canAdmin(r)
	v := &startView{Apps: ws.AppTotal}
	if ins, err := s.store.ListInstalls(in.TeamID); err == nil {
		v.Workspaces = len(s.dedupeStacks(ins, st.account.ID))
	}
	members := 1
	if ms, err := s.store.TeamMembers(in.TeamID); err == nil && len(ms) > 0 {
		members = len(ms)
	}
	v.Member = members
	if usageKnown && usage.Total > 0 {
		v.Calls = plural(usage.Total, "MCP tool call", "MCP tool calls") + " in the last " + strconv.Itoa(len(usage.Days)) + " days"
	}

	app := startStep{Title: "Add your first app", Words: "Pick an open-source app from the marketplace. It runs in " + in.Name + " at its own address.",
		Href: ws.AddApps, Button: "Browse the marketplace"}
	keys := startStep{Title: "Connect your AI", Words: "Make an API key and give your MCP client the workspace's MCP address. It can then call tools in every app.",
		Href: ws.Connect, Button: "Connect your AI"}
	if ws.KeysActive > 0 {
		keys.Done = true
		keys.Words = keysWord(ws.KeysActive) + "."
		keys.Button = "Manage API keys"
	}
	invite := startStep{Title: "Invite your team", Words: "Invite the people you work with. Each one signs in with their own account."}
	switch {
	case members > 1:
		invite.Done = true
		invite.Words = plural(members, "member", "members") + " in your team."
		if s.canDeploy(r) {
			invite.Href, invite.Button = "/team", "See your team"
		}
	case admin:
		invite.Href, invite.Button = "/team", "Invite people"
	default:
		invite.Words = "A team admin can invite the people you work with."
	}
	v.Steps = []startStep{app, keys, invite}

	tier, _ := s.store.TeamPlan(in.TeamID)
	v.Plan = planName(tier)
	if s.billingOn() {
		p, err := s.teamPlan(in.TeamID)
		plan := startStep{Title: "Choose a plan", Words: "Pick the plan your team runs on. You pay monthly, up front."}
		if err == nil && p != nil {
			switch {
			case p.Status == subActive:
				plan.Done = true
				if p.Name != "" {
					v.Plan = p.Name
				}
				plan.Words = "Your team is on " + v.Plan + "."
			case p.Status == planNone:
				v.Plan = "No plan yet"
			}
		}
		switch {
		case admin && plan.Done:
			plan.Href, plan.Button = "/billing", "Open billing"
		case admin:
			plan.Href, plan.Button = "/billing/plans", "Choose a plan"
		case !plan.Done:
			plan.Words = "A team admin chooses the plan your team runs on."
		}
		v.Steps = append(v.Steps, plan)
	}
	next := false
	for i := range v.Steps {
		switch {
		case v.Steps[i].Done:
			v.Done++
		case !next:
			v.Steps[i].Next, next = true, true
		}
	}
	return v
}
