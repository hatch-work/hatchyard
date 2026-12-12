package console

// The fleet: every server Hatchyard runs, on the site admin's Servers page
// (GET /admin/servers), worst first, and one server's own page (GET
// /admin/servers/{id}) with its charts, problems, apps, workspaces and
// recent changes. Customers never see servers: Hatchyard places their
// workspaces. A server is one gateway: its install id and its address, the
// address the console reaches (a gateway that only reports another's install
// id is a server of its own). Its workspaces are the console's install rows
// for that gateway; an ordered row leads. A row with no order
// is a server someone added by hand to a console they run themselves:
// it is marked self-hosted.
//
// The numbers come from the servers' own check-ins (checkin.go,
// fleet_metrics.go) and the problems the console already keeps
// (problems.go, health.go), so drawing the list calls no server. One
// server's page asks its gateway for its problems and apps, within
// gatewayTimeout.

import (
	"context"
	"fmt"
	"html/template"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/obs"
)

// fleetWorkspace is one workspace on a server.
type fleetWorkspace struct {
	ID, Name, Team, Plan, Email string
	AccountID                   int64
	// CanView says the account may be viewed read only (not a site admin).
	CanView bool
}

// fleetRow is one server on the list.
type fleetRow struct {
	ID         string // the first workspace's install row: the page's address
	Name       string
	SelfHosted bool
	Workspaces []fleetWorkspace
	Size       string
	Release    string
	Checkin    string
	Status     string
	Tone       string
	CPU, Mem   string
	Root, Data string
	Load       string
	Problems   int
	score      float64
	// checkinRow is the install row the server checks in as: its readings.
	checkinRow string
}

// fleetView is the Servers page's list.
type fleetView struct {
	Rows []fleetRow
}

// fleetGroup is a server: its install rows (the first is shown) and their
// orders, when the console made it.
type fleetGroup struct {
	rows  []adminInstall
	order *Order
}

// fleetGroups is every server, by its gateway's install id and address, in the order
// their first workspace comes.
func (s *Server) fleetGroups() ([]*fleetGroup, error) {
	installs, err := s.store.AllInstalls()
	if err != nil {
		return nil, err
	}
	orders, err := s.store.AllOrders()
	if err != nil {
		return nil, err
	}
	byRow := map[string]*Order{}
	for i := range orders {
		o := &orders[i].Order
		if o.InstallRow != "" && o.State != orderDeleted {
			byRow[o.InstallRow] = o
		}
	}
	var out []*fleetGroup
	byGW := map[string]*fleetGroup{}
	for _, ai := range installs {
		key := ai.InstallID + "\x00" + ai.URL
		g := byGW[key]
		if g == nil {
			g = &fleetGroup{}
			byGW[key] = g
			out = append(out, g)
		}
		g.rows = append(g.rows, ai)
		if o := byRow[ai.ID]; o != nil && g.order == nil {
			g.order = o
			// The ordered row leads: its name is the server's.
			g.rows[0], g.rows[len(g.rows)-1] = g.rows[len(g.rows)-1], g.rows[0]
		}
	}
	return out, nil
}

// problemCounts is how many problems are open on each install row: those
// the console raised about it, and those its gateway reported at the last
// health sweep.
func (s *Server) problemCounts() map[string]int {
	out := map[string]int{}
	if ps, err := s.store.OpenProblems(); err == nil {
		for _, p := range ps {
			if _, id, ok := strings.Cut(p.Key, ":"); ok && isInstallID(id) {
				out[id]++
			}
		}
	}
	s.health.mu.Lock()
	for key := range s.health.since {
		rest, ok := strings.CutPrefix(key, "problem:")
		if !ok {
			rest, ok = strings.CutPrefix(key, "unreachable:")
		}
		if !ok {
			continue
		}
		id, _, _ := strings.Cut(rest, ":")
		out[id]++
	}
	s.health.mu.Unlock()
	return out
}

func pctText(v float64) string {
	if v < 0 {
		return "—"
	}
	return fmt.Sprintf("%.0f%%", v)
}

// fleetRowOf draws server g at now.
func (s *Server) fleetRowOf(g *fleetGroup, counts map[string]int, now time.Time) fleetRow {
	lead := g.rows[0]
	row := fleetRow{ID: lead.ID, Name: lead.Name, SelfHosted: g.order == nil, Release: "—", Checkin: "never",
		CPU: "—", Mem: "—", Root: "—", Data: "—", Load: "—"}
	if g.order != nil {
		row.Size = g.order.Size
	}
	for _, ai := range g.rows {
		row.Workspaces = append(row.Workspaces, s.fleetWorkspaceOf(ai))
		row.Problems += counts[ai.ID]
	}
	at, version, ckRow, _ := s.store.gatewayCheckin(lead.Install)
	row.checkinRow = ckRow
	if version != "" {
		row.Release = version
	}
	if !at.IsZero() {
		row.Checkin = agoText(now, at)
	}
	worst := -1.0
	if m, ok, _ := s.store.latestMetric(ckRow); ok {
		row.CPU, row.Mem, row.Root, row.Data = pctText(m.cpu()), pctText(m.mem()), pctText(m.root()), pctText(m.data())
		row.Load = fmt.Sprintf("%.2f", m.load())
		worst = max(m.cpu(), m.mem(), m.root(), m.data())
	}
	switch {
	case g.order != nil && (g.order.State == orderStopped || g.order.State == orderStopping):
		row.Status, row.Tone = "Stopped, disk kept", "plain"
	case at.IsZero():
		row.Status, row.Tone = "No check-in yet", "warn"
		row.score = 1e5
	case now.Sub(at) > checkinFresh:
		row.Status, row.Tone = "Not reachable since "+agoText(now, at), "bad"
		row.score = 1e6
	default:
		row.Status, row.Tone = "Running", "ok"
	}
	row.score += float64(row.Problems)*1e3 + worst
	return row
}

func (s *Server) fleetWorkspaceOf(ai adminInstall) fleetWorkspace {
	ws := fleetWorkspace{ID: ai.ID, Name: ai.Name, Email: ai.Email, AccountID: ai.AccountID, Plan: "—"}
	if t, err := s.store.Team(ai.TeamID); err == nil {
		ws.Team = t.Name
	}
	if plan, err := s.store.TeamPlan(ai.TeamID); err == nil {
		ws.Plan = planName(plan)
	}
	if a, err := s.store.AccountByID(ai.AccountID); err == nil {
		ws.CanView = !a.Admin
	}
	return ws
}

// fleetList is every server, worst first: not reachable, then not checked
// in yet, then by open problems, then by the fullest of CPU, memory and
// disk.
func (s *Server) fleetList() *fleetView {
	groups, err := s.fleetGroups()
	if err != nil {
		panic(err)
	}
	counts := s.problemCounts()
	now := s.now()
	v := &fleetView{}
	for _, g := range groups {
		v.Rows = append(v.Rows, s.fleetRowOf(g, counts, now))
	}
	sort.SliceStable(v.Rows, func(i, j int) bool { return v.Rows[i].score > v.Rows[j].score })
	return v
}

// --- one server ---

// fleetChart is one measure, over a day and over a week.
type fleetChart struct {
	Title     string
	Day, Week template.HTML
}

type fleetApp struct {
	Name, What, State string
}

type fleetChange struct {
	When, What string
}

// fleetServerView is one server's page.
type fleetServerView struct {
	Row      fleetRow
	Charts   []fleetChart
	Problems []problemRow
	// ProblemsNote says why the server's own problems are not listed.
	ProblemsNote string
	Apps         []fleetApp
	AppsNote     string
	Changes      []fleetChange
}

// fleetServerPage is one server's page; id is any of its workspaces'
// install rows.
func (s *Server) fleetServerPage(w http.ResponseWriter, r *http.Request) {
	st := stateOf(r)
	id := r.PathValue("id")
	notFound := func() {
		s.message(w, http.StatusNotFound, "Server not found", "There is no such server. Go back to Servers.")
	}
	if !isInstallID(id) {
		notFound()
		return
	}
	groups, err := s.fleetGroups()
	if err != nil {
		panic(err)
	}
	var g *fleetGroup
	for _, cand := range groups {
		for _, ai := range cand.rows {
			if ai.ID == id {
				g = cand
			}
		}
	}
	now := s.now()
	if g == nil {
		// An order's id finds its server too; one not set up yet has a
		// page with what the order says.
		o, err := s.store.AnyOrder(id)
		if err != nil || o.State == orderDeleted {
			notFound()
			return
		}
		for _, cand := range groups {
			for _, ai := range cand.rows {
				if ai.ID == o.InstallRow {
					g = cand
				}
			}
		}
		if g == nil {
			row := orderRowOf(o)
			v := &fleetServerView{Row: fleetRow{ID: o.ID, Name: o.Name, Size: o.Size, Status: row.Status, Tone: tone(o.State),
				Release: "—", Checkin: "never", CPU: "—", Mem: "—", Root: "—", Data: "—", Load: "—"},
				ProblemsNote: "This server has not been set up yet.", AppsNote: "This server has not been set up yet."}
			if err := s.fleetCharts(v, "", now); err != nil {
				panic(err)
			}
			s.render(w, http.StatusOK, "admin_server", page{Title: v.Row.Name, Account: st.account, CSRF: st.session.CSRF, FleetServer: v})
			return
		}
	}
	v := &fleetServerView{Row: s.fleetRowOf(g, s.problemCounts(), now)}
	lead := g.rows[0]
	if err := s.fleetCharts(v, v.Row.checkinRow, now); err != nil {
		panic(err)
	}
	// The problems the console raised about any of its workspaces.
	ids := map[string]bool{}
	for _, ai := range g.rows {
		ids[ai.ID] = true
	}
	if ps, err := s.store.OpenProblems(); err == nil {
		for _, p := range ps {
			if _, pid, ok := strings.Cut(p.Key, ":"); ok && ids[pid] {
				v.Problems = append(v.Problems, problemRow{Label: problemLabel(p.Kind), What: "Whole server", Since: agoText(now, p.OpenedAt), Detail: shorten(obs.HidePII(p.Detail))})
			}
		}
	}
	// The server's own problems and its apps, from its gateway.
	in := lead.Install
	if c, ok := s.installClient(&in); !ok {
		v.ProblemsNote, v.AppsNote = "The console could not open this server's key.", "The console could not open this server's key."
	} else {
		ctx, cancel := context.WithTimeout(r.Context(), gatewayTimeout)
		defer cancel()
		if ps, err := c.Problems(ctx); err != nil {
			v.ProblemsNote = "The server's own problems could not be read: its gateway did not answer."
		} else {
			for _, p := range ps {
				if p.ClearedAt == nil {
					row := problemRowOf(p, in.ID, now)
					row.Link = ""
					v.Problems = append(v.Problems, row)
				}
			}
		}
		if apps, err := c.ListApps(ctx); err != nil {
			v.AppsNote = "The apps could not be read: the server's gateway did not answer."
		} else {
			for _, a := range apps {
				what := a.Recipe
				if a.Template != "" {
					what = "Template: " + a.Template
				}
				v.Apps = append(v.Apps, fleetApp{Name: shorten(a.Name), What: shorten(what), State: shorten(a.State)})
			}
		}
	}
	rowIDs := make([]string, 0, len(g.rows))
	for _, ai := range g.rows {
		rowIDs = append(rowIDs, ai.ID)
	}
	rowIDs = append(rowIDs, lead.InstallID)
	if g.order != nil {
		rowIDs = append(rowIDs, g.order.ID)
	}
	changes, err := s.store.auditMentioning(rowIDs, 20)
	if err != nil {
		panic(err)
	}
	for _, a := range changes {
		v.Changes = append(v.Changes, fleetChange{When: day(a.At), What: changeWords(a.Action)})
	}
	s.render(w, http.StatusOK, "admin_server", page{Title: v.Row.Name, Account: st.account, CSRF: st.session.CSRF, FleetServer: v})
}

// changeWords is an audit action in words, for a server's Recent changes.
// The autoscaler's actions (docs/specs/2026-12-12-fleet-placement.md)
// add theirs here.
func changeWords(action string) string {
	if w, ok := fleetChangeWords[action]; ok {
		return w
	}
	return strings.ReplaceAll(action, "_", " ")
}

var fleetChangeWords = map[string]string{
	"order_created":            "Server ordered",
	"order_deleted":            "Server removed",
	"order_auto_deleted":       "Server removed after it failed",
	"workspace_suspended":      "Workspace suspended",
	"workspace_restored":       "Workspace restored",
	"gateway_address_updated":  "Address changed after a move",
	"gateway_address_refused":  "A new address was refused",
	"gateway_console_link_set": "Told where to check in",
	"ssh_cert_issued":          "Support shell opened",
	"install_added":            "Workspace added",
	"install_moved":            "Workspace moved",
}

// auditMentioning is the newest audit rows whose detail names one of ids.
func (s *Store) auditMentioning(ids []string, limit int) ([]auditRow, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	var conds []string
	var args []any
	for _, id := range ids {
		if id == "" {
			continue
		}
		conds = append(conds, `instr(detail, ?) > 0`)
		args = append(args, id)
	}
	if len(conds) == 0 {
		return nil, nil
	}
	args = append(args, limit)
	rows, err := s.db.Query(`SELECT at, coalesce(account_id, 0), action, detail FROM audit WHERE `+strings.Join(conds, " OR ")+` ORDER BY id DESC LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []auditRow
	for rows.Next() {
		var a auditRow
		var at string
		if err := rows.Scan(&at, &a.AccountID, &a.Action, &a.Detail); err != nil {
			return nil, err
		}
		a.At = parseTS(at)
		out = append(out, a)
	}
	return out, rows.Err()
}
