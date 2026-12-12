package console

import (
	"errors"
	"net/http"
	"strconv"
	"time"
)

// GET /api/workspace (spec §3.4): the state of the caller's team's
// workspace for Hatch, in the customer's words only. Every member may ask;
// the links are for team admins. A bearer token with scope hatchyard:team.

const (
	// workspaceCallsPerMinute caps the calls of one access token.
	workspaceCallsPerMinute = 60

	// The plan statuses billing will report (spec §3.4).
	planNone = "none"
)

// The workspace's lines, the same words as the console's pages (billing
// spec §5.6). Never an IP, a size, "failed", "down" or "sleeping".
const (
	lineRunning      = "Your workspace is running."
	lineStopped      = "Your workspace's apps are stopped. Their data is kept. Start them in the console."
	lineStoppedAsk   = "Your workspace's apps are stopped. Their data is kept. Ask a team admin or developer to start them."
	lineSettingUp    = "We're setting up your workspace. This takes a few minutes."
	lineTakingLonger = "This is taking longer than usual. We have been told and are working on it."
	lineNoneAdmin    = "Your team has no workspace yet. Add one in the console."
	lineNoneMember   = "Your team has no workspace yet. Ask a team admin to add one."
	lineNoPlanAdmin  = "Your team has no hosting plan yet. Choose one in Billing."
	lineNoPlanMember = "Your team has no hosting plan yet. Ask a team admin to choose one in Billing."

	linePastDueAdmin  = "Your last payment didn't go through. Update your card to keep your workspace running."
	linePastDueMember = "Your team's last payment didn't go through. Ask a team admin to update the card in Billing."
	lineUnpaidAdmin   = "Your workspace is stopped because the plan is unpaid. Your data is kept. Update your card to start it again."
	lineUnpaidMember  = "Your workspace is stopped because the plan is unpaid. Your data is kept. Ask a team admin to update the card in Billing."
	// A canceled plan before its workspace is held: the apps still run.
	lineCanceledAdmin  = "Your plan has ended. Choose a plan to keep your workspace running."
	lineCanceledMember = "Your team's plan has ended. Ask a team admin to choose a plan in Billing."
	// A canceled plan whose workspace is held: the apps are stopped. Its
	// data is never deleted automatically, so the line gives no date.
	lineEndedAdmin  = "Your plan has ended, so your workspace's apps are stopped. Their data is kept. Choose a plan to start them again."
	lineEndedMember = "Your team's plan has ended, so the workspace's apps are stopped. Their data is kept. Ask a team admin to choose a plan in Billing."
	// A server a team admin stopped, or started again (stopstart.go).
	lineServerStopping      = "Your workspace's server is stopping. Its apps and data are kept."
	lineServerStoppedAdmin  = "Your workspace's server is stopped. Its apps and data are kept. Start it again in the workspace's settings."
	lineServerStoppedMember = "Your workspace's server is stopped. Its apps and data are kept. Ask a team admin to start it again."
	lineServerStarting      = "Your workspace's server is starting. This takes a few minutes."
)

// billingDate is how billing's pages and lines write a date: 12 Jan 2027.
const billingDate = "2 Jan 2006"

// workspaceState is a team's workspace as a customer sees it: one of the
// four words, its line, and whether a server is there.
type workspaceState struct {
	Status, Line string
	ServerExists bool
}

// workspaceFacts are what decides a team's workspaceState.
type workspaceFacts struct {
	// Servers: the team has a server (an install).
	Servers bool
	// AllStopped: the last reads of its servers show apps, and every one
	// that is not removed was stopped by a member.
	AllStopped bool
	// Waiting: an order of the team waits for its server; Failed: one went
	// wrong (ours to fix).
	Waiting, Failed bool
	// Slow: a paid order of the team still waits for its server 2 hours
	// after it was ordered (it is never failed).
	Slow bool
	// NoPlan: billing is on and the team has no hosting plan. Pending: its
	// payment is being confirmed.
	NoPlan, Pending bool
	// PastDue: the plan's last payment did not go through (past_due, or
	// unpaid before the workspace is held). Ended: the plan is canceled
	// and the workspace not yet held, so its apps still run.
	PastDue, Ended bool
	// Held is why billing stops the workspace: "", holdUnpaid or holdEnded.
	Held string
	// ServerStopping, ServerStopped and ServerStarting: a team admin
	// stopped the workspace's server, or started it again (stopstart.go).
	ServerStopping, ServerStopped, ServerStarting bool
}

// workspaceWords is the state for f, as a member with role reads it: a
// workspace billing holds, then a payment that did not go through, then a
// server means running (or stopped, when every app is), then an order on
// its way, then nothing yet. Only team admins can act on billing.
func workspaceWords(f workspaceFacts, role Role) workspaceState {
	admin := role == RoleAdmin
	switch {
	case f.Held == holdEnded && admin:
		return workspaceState{shownLabel(shownStopped), lineEndedAdmin, f.Servers}
	case f.Held == holdEnded:
		return workspaceState{shownLabel(shownStopped), lineEndedMember, f.Servers}
	case f.Held == holdUnpaid && admin:
		return workspaceState{shownLabel(shownStopped), lineUnpaidAdmin, f.Servers}
	case f.Held == holdUnpaid:
		return workspaceState{shownLabel(shownStopped), lineUnpaidMember, f.Servers}
	case f.Ended && admin:
		return workspaceState{shownLabel(shownNeedsInput), lineCanceledAdmin, f.Servers}
	case f.Ended:
		return workspaceState{shownLabel(shownNeedsInput), lineCanceledMember, f.Servers}
	case f.PastDue && admin:
		return workspaceState{shownLabel(shownNeedsInput), linePastDueAdmin, f.Servers}
	case f.PastDue:
		return workspaceState{shownLabel(shownNeedsInput), linePastDueMember, f.Servers}
	// A stopped server keeps its workspace: the words are the four known
	// ones, and the line says what happens.
	case f.ServerStarting:
		return workspaceState{shownLabel(shownSettingUp), lineServerStarting, true}
	case f.ServerStopping:
		return workspaceState{shownLabel(shownStopped), lineServerStopping, true}
	case f.ServerStopped && admin:
		return workspaceState{shownLabel(shownStopped), lineServerStoppedAdmin, true}
	case f.ServerStopped:
		return workspaceState{shownLabel(shownStopped), lineServerStoppedMember, true}
	case f.Servers && f.AllStopped && (role == RoleAdmin || role == RoleDeveloper):
		return workspaceState{shownLabel(shownStopped), lineStopped, true}
	case f.Servers && f.AllStopped:
		// Only admins and developers start apps (canDeploy, apps.go).
		return workspaceState{shownLabel(shownStopped), lineStoppedAsk, true}
	case f.Servers:
		return workspaceState{shownLabel(shownRunning), lineRunning, true}
	case f.Slow:
		return workspaceState{shownLabel(shownSettingUp), lineTakingLonger, false}
	case f.Waiting:
		return workspaceState{shownLabel(shownSettingUp), lineSettingUp, false}
	case f.Failed:
		return workspaceState{shownLabel(shownSettingUp), lineTakingLonger, false}
	case f.Pending:
		return workspaceState{shownLabel(shownSettingUp), linePaymentPending, false}
	case f.NoPlan && role == RoleAdmin:
		return workspaceState{shownLabel(shownNeedsInput), lineNoPlanAdmin, false}
	case f.NoPlan:
		return workspaceState{shownLabel(shownNeedsInput), lineNoPlanMember, false}
	case role == RoleAdmin:
		return workspaceState{shownLabel(shownNeedsInput), lineNoneAdmin, false}
	}
	return workspaceState{shownLabel(shownNeedsInput), lineNoneMember, false}
}

// teamWorkspace is the state of teamID's workspace for a member with role.
// Billing's overview calls it too, so the two never disagree.
func (s *Server) teamWorkspace(teamID int64, role Role) (workspaceState, error) {
	var f workspaceFacts
	ins, err := s.store.ListInstalls(teamID)
	if err != nil {
		return workspaceState{}, err
	}
	f.Servers = len(ins) > 0
	if f.Servers {
		if f.AllStopped, err = s.allAppsStopped(ins); err != nil {
			return workspaceState{}, err
		}
	}
	orders, err := s.store.TeamOrders(teamID)
	if err != nil {
		return workspaceState{}, err
	}
	for _, o := range orders {
		// A start of a stopped server, even one that did not finish, is
		// that server starting: never an order that went wrong.
		f.Waiting = f.Waiting || (o.waiting() && !o.Restarting)
		f.Failed = f.Failed || (o.State == orderFailed && !o.Restarting)
		f.Slow = f.Slow || s.paidOrderSlow(o)
		f.ServerStarting = f.ServerStarting || o.Restarting
		f.ServerStopping = f.ServerStopping || o.State == orderStopping
		f.ServerStopped = f.ServerStopped || o.State == orderStopped
	}
	p, err := s.teamPlan(teamID)
	if err != nil {
		return workspaceState{}, err
	}
	f.NoPlan = p != nil && p.Status == planNone
	if f.NoPlan {
		if f.Pending, err = s.store.CheckoutPending(teamID); err != nil {
			return workspaceState{}, err
		}
	}
	if p != nil && p.Status != planNone {
		sub, held, err := s.teamBilling(teamID)
		if err != nil {
			return workspaceState{}, err
		}
		if sub != nil {
			f.Held = held
			f.PastDue = held == "" && (sub.Status == subPastDue || sub.Status == subUnpaid)
			f.Ended = held == "" && sub.Status == subCanceled
		}
	}
	return workspaceWords(f, role), nil
}

// allAppsStopped says whether the last reads of ins show at least one app
// and every app not gone is stopped. A server never read counts as not
// stopped: the console does not know, so it does not say.
func (s *Server) allAppsStopped(ins []Install) (bool, error) {
	seen := false
	for _, in := range ins {
		c, err := s.store.OverviewCache(in.ID)
		if errors.Is(err, ErrNotFound) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		sn := decodeSnap(c.Body)
		if sn == nil {
			return false, nil
		}
		for _, a := range sn.Apps {
			if appGone(a.State) {
				continue
			}
			if shownState(a.State) != shownStopped {
				return false, nil
			}
			seen = true
		}
	}
	return seen, nil
}

// workspacePlan is the team's hosting plan, once billing is on.
type workspacePlan struct {
	Status string `json:"status"`
	Name   string `json:"name,omitempty"`
}

// billingOn says whether billing is on (Config.Billing). While it is off,
// plan is null and there is no billing link.
func (s *Server) billingOn() bool { return s.billing != nil }

// teamPlan is teamID's hosting plan, nil while billing is off. An
// Enterprise team (set by the owner, never through Checkout) is active on
// Enterprise. A team without a subscription is planNone, which
// teamWorkspace shows as the no-plan line. Otherwise it is the
// subscription's status and its plan's name.
func (s *Server) teamPlan(teamID int64) (*workspacePlan, error) {
	if !s.billingOn() {
		return nil, nil
	}
	tier, err := s.store.TeamPlan(teamID)
	if err != nil {
		return nil, err
	}
	if tier == planEnterprise {
		return &workspacePlan{Status: subActive, Name: planName(planEnterprise)}, nil
	}
	sub, err := s.store.Subscription(teamID)
	if errors.Is(err, ErrNotFound) {
		return &workspacePlan{Status: planNone}, nil
	}
	if err != nil {
		return nil, err
	}
	p, _ := planByID(sub.Plan)
	return &workspacePlan{Status: sub.Status, Name: p.Name}, nil
}

// adminLinks are the console pages Hatch links to for m: nil unless m is
// a team admin; then the team page, and billing once it is on (domains
// later).
func (s *Server) adminLinks(m Membership) map[string]string {
	if m.Role != RoleAdmin {
		return nil
	}
	links := map[string]string{"team": s.publicURL + "/team"}
	if s.billingOn() {
		links["billing"] = s.publicURL + "/billing"
	}
	return links
}

// workspaceAnswer is the body of GET /api/workspace.
type workspaceAnswer struct {
	Team struct {
		ID   string `json:"id"`
		Name string `json:"name"`
		// ShortName is null for a team that has none yet.
		ShortName *string `json:"short_name"`
	} `json:"team"`
	Role      string `json:"role"`
	Workspace struct {
		Status string `json:"status"`
		Line   string `json:"line"`
		// GatewayURL is the address Hatch passes, unchanged, as resource
		// in the token exchange for a gateway token (mcp_exchange.go);
		// MCPURL is that gateway's MCP endpoint, as "Connect your AI"
		// shows it. Both are left out while the team has no gateway that
		// takes sign-in tokens, and never name an IP-based address.
		GatewayURL string `json:"gateway_url,omitempty"`
		MCPURL     string `json:"mcp_url,omitempty"`
	} `json:"workspace"`
	Plan   *workspacePlan `json:"plan"`
	Server struct {
		Exists bool `json:"exists"`
	} `json:"server"`
	Links map[string]string `json:"links,omitempty"`
}

// workspaceAPI is GET /api/workspace.
func (s *Server) workspaceAPI(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	v, ok := s.bearerFor(w, r, true)
	if !ok {
		return
	}
	if !v.hasScope("hatchyard:team") {
		w.Header().Set("WWW-Authenticate", `Bearer error="insufficient_scope", scope="hatchyard:team"`)
		writeAPIError(w, http.StatusForbidden, "insufficient_scope")
		return
	}
	if !s.workspaceCalls.take(v.TokenHash, s.now()) {
		w.Header().Set("Retry-After", strconv.Itoa(int(time.Minute.Seconds())))
		writeAPIError(w, http.StatusTooManyRequests, "rate_limited")
		return
	}
	m := v.Member
	st, err := s.teamWorkspace(m.TeamID, m.Role)
	if err != nil {
		s.workspaceFailed(w, r, err)
		return
	}
	p, err := s.teamPlan(m.TeamID)
	if err != nil {
		s.workspaceFailed(w, r, err)
		return
	}
	var a workspaceAnswer
	a.Team.ID, a.Team.Name = strconv.FormatInt(m.TeamID, 10), m.TeamName
	if m.TeamShortName != "" {
		short := m.TeamShortName
		a.Team.ShortName = &short
	}
	a.Role = string(m.Role)
	a.Workspace.Status, a.Workspace.Line = st.Status, st.Line
	if st.ServerExists {
		gw, err := s.store.teamExchangeGateway(m.TeamID)
		if err != nil {
			s.workspaceFailed(w, r, err)
			return
		}
		if gw != "" {
			a.Workspace.GatewayURL, a.Workspace.MCPURL = gw, mcpURL(gw)
		}
	}
	a.Plan = p
	a.Server.Exists = st.ServerExists
	a.Links = s.adminLinks(m)
	writeAPIJSON(w, a)
}

// workspaceFailed answers a store error: 500, logged.
func (s *Server) workspaceFailed(w http.ResponseWriter, r *http.Request, err error) {
	s.log.ErrorContext(r.Context(), "a workspace summary could not be read", "err", err)
	writeAPIError(w, http.StatusInternalServerError, "server_error")
}
