package console

// The workspace Overview: the page a member lands on after signing in.
// Two reads of the workspace (its apps and its keys), run at once, and
// every section still draws, calmly, when either is not known.

import (
	"context"
	"html/template"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// wsApps is how many apps Your apps lists; the rest are a link away.
const wsApps = 6

// wsView is the workspace Overview.
type wsView struct {
	// Name is the title; Domain is the line under it ("" hides the
	// domain).
	Name, Domain string
	// AddApps and Connect are the two page actions' addresses.
	AddApps, Connect string
	// KeysActive is the members' API keys in use, when KeysRead.
	KeysActive int
	KeysRead   bool
	// Keys is API keys in the rail: at most wsKeys, the most called
	// first, when KeysRead. Changes is Workspace changes (changes.go).
	Keys    []keyTile
	Changes []changeRow
	// OpenChanges is the change queue's line above Workspace changes
	// (changequeue_lines.go); nil when nothing is open or not known.
	OpenChanges *changesLine
	// Apps is Your apps: at most wsApps, sorted (sortTiles). AppTotal is
	// every app the customer sees, when AppsRead.
	Apps     []appTile
	AppTotal int
	AppsRead bool
	// Health is the app health ring; HealthRows its states, each a link
	// to the Apps page filtered to it: input, setting up, running.
	Health     template.HTML
	HealthRows []healthRow
	// Input is Needs your input.
	Input []inputItem
	// Uptime is the Uptime card: whether each app's address answers, and
	// the recent incidents (apphealth.go); nil when the apps are not known.
	Uptime *healthCard
	// GoLive is How your sites go online (golive.go); nil hides it.
	GoLive []goLiveStep
	// Fresh is "Updated <n>s ago · refreshes every 5s" (fresh.go).
	Fresh *freshLine
	// MCP is MCP tool calls: the chart, the builds chart beside it on a
	// workspace that builds code, and Recent tool calls (mcpcalls.go).
	MCP *mcpView
	// Fit is the small How it fits together, when AppsRead.
	Fit *fitView
	// Blocks are the lines about building blocks the last platform
	// upgrade left on their old version (upgrade_blocks.go).
	Blocks []string
	// Start is Get started, which takes the place of Your apps, the
	// charts and How it fits together while the workspace has no apps
	// (workspaceEmpty).
	Start *startView
}

// appTile is one app on the Overview, as a customer sees it.
type appTile struct {
	ID, Name, Kind string
	// State is shownState; Word is stateLabel; Line is the short line
	// under the state.
	State, Word, Line string
	// Address is the app's domain, or what stands in for it.
	Address string
	// Href is the app's page; Open where Open goes, "" when it is shown
	// unavailable.
	Href, Open string
	// Mark is the app's icon address, "" for its initial.
	Mark string
	// Todo and Why are what a needs-input app waits for, and why.
	Todo, Why string
	// NotAnswering is an app that needs input only because its address is
	// not answering (appNotAnswering): Line says why, Fix what a member
	// who can deploy does about it, and it keeps its address and Open.
	NotAnswering bool
	Fix          string
	lastUsed     time.Time
}

// healthRow is one state in App health.
type healthRow struct {
	State, Word, Href string
	Count             int
}

// inputItem is one thing in Needs your input.
type inputItem struct{ Todo, Why, Href, Button string }

// appTileOf draws app a of workspace in.
func (s *Server) appTileOf(in *Install, a gateway.App, now time.Time) appTile {
	t := appTile{ID: a.ID, Name: shorten(a.Name), State: shownStateOf(a), Word: stateLabelOf(a), lastUsed: a.LastRequest, NotAnswering: appNotAnswering(a)}
	if isInstallID(a.ID) {
		t.Href = "/installs/" + in.ID + "/apps/" + a.ID
	}
	title := shorten(s.recipeTitle(a.Recipe))
	if rec, ok := s.recipes[a.Recipe]; ok {
		t.Kind = categoryLabel(rec.Category)
		t.Mark = s.listingInfoOf(rec.Listing, rec.Name+"/", rec.Verified()).Icon
	} else if a.Template != "" {
		t.Kind, title = "Website", shorten(a.Template)
	}
	urls := appURLs(a)
	switch {
	case t.NotAnswering:
		t.Line, t.Fix = healthReason(a.Health, now), healthFix(a.Health)
		t.Address = liveAddress(urls)
	case t.State == shownRunning:
		t.Line = "Working. Nothing to do."
		if !a.LastRequest.IsZero() {
			t.Line = "Last used " + agoText(now, a.LastRequest)
		}
		t.Address = liveAddress(urls)
	case a.SetupStopped != "":
		// A template install an AI started whose setup stopped: the
		// gateway's reason, in the customer's words.
		why := []rune(a.SetupStopped)
		if len(why) > 300 {
			why = append(why[:300], '…')
		}
		t.Line = "Its setup stopped."
		t.Address = "None until its setup is done"
		t.Todo = "Its setup stopped"
		t.Why = string(why) + " The AI that started it can fix this and try again."
	case t.State == shownNeedsInput:
		t.Line = "One step is waiting on you."
		t.Address = "Private until its setup is done"
		what := []rune(strings.TrimSuffix(firstLine(a.Message), "."))
		if len(what) > 80 {
			what = what[:80]
		}
		t.Todo = "Finish setup"
		if len(what) > 0 {
			t.Todo += ": " + string(what)
		}
		t.Why = title + " asks for this on its own setup page. It stays private, with no address, until you do."
	case t.State == shownStopped:
		// A member stopped it: nothing reaches it until it is started.
		t.Line = "Stopped by your team. Its data is kept."
		t.Address = "None while it is stopped"
	default:
		t.Line = "Usually a few minutes. Nothing to do."
		t.Address = "Address soon"
	}
	// An app that runs can be opened, even while its address does not
	// answer: that is how its member sees what visitors see.
	if t.State == shownRunning || t.NotAnswering {
		switch {
		case len(urls) > 0:
			t.Open = urls[0]
		case appOpenable(a) && t.Href != "":
			t.Open = appOpenPath(in.ID, a.ID)
		}
	}
	return t
}

// liveAddress is the address a running app's tile shows: the host of its
// first address, or "Address soon".
func liveAddress(urls []string) string {
	if len(urls) > 0 {
		if u, err := url.Parse(urls[0]); err == nil && u.Host != "" {
			return u.Host
		}
	}
	return "Address soon"
}

// tileRank orders the states in Your apps: what waits on the customer
// first, then what is on its way, then what runs, then what is stopped.
func tileRank(state string) int {
	switch state {
	case shownNeedsInput:
		return 0
	case shownSettingUp:
		return 1
	case shownStopped:
		return 3
	}
	return 2
}

// sortTiles puts tiles in Your apps' order: needs input, then setting up,
// then the most recently used, then by name.
func sortTiles(ts []appTile) {
	slices.SortStableFunc(ts, func(a, b appTile) int {
		if d := tileRank(a.State) - tileRank(b.State); d != 0 {
			return d
		}
		if c := b.lastUsed.Compare(a.lastUsed); c != 0 {
			return c
		}
		return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	})
}

// aiKey reports whether k is an API key a member made for an MCP client:
// not revoked, not the operator's, an observer, the box's agent or one of
// the console's own overview keys.
func aiKey(k gateway.Key) bool {
	switch {
	case k.Revoked, k.Name == gateway.AgentKeyName, strings.HasPrefix(k.Name, overviewKeyPrefix):
		return false
	case slices.Contains(k.Grants, gateway.OperatorGrant), slices.Contains(k.Grants, gateway.ObserverGrant):
		return false
	}
	return true
}

// activeAPIKeys counts the API keys members made for MCP clients that
// are in use at now: not revoked and not expired.
func activeAPIKeys(keys []gateway.Key, now time.Time) int {
	n := 0
	for _, k := range keys {
		if aiKey(k) && (k.ExpiresAt.IsZero() || k.ExpiresAt.After(now)) {
			n++
		}
	}
	return n
}

// inputItems is Needs your input: each app waiting on its setup, the
// workspace's key when only the team can reconnect it, and a team admin's
// own to-dos for this workspace.
func (s *Server) inputItems(r *http.Request, in *Install, tiles []appTile, reach *reachNote) []inputItem {
	var out []inputItem
	for _, t := range tiles {
		if t.State != shownNeedsInput {
			continue
		}
		if t.NotAnswering {
			// Why, and what to do for a member who can; the app's page
			// offers Restart.
			it := inputItem{Todo: t.Name, Why: t.Line}
			if s.canDeploy(r) && t.Fix != "" {
				it.Why += " " + t.Fix + "."
			}
			if t.Href != "" && s.canDeploy(r) {
				it.Href, it.Button = t.Href, healthButton
			}
			out = append(out, it)
			continue
		}
		it := inputItem{Todo: t.Todo + " (" + t.Name + ")", Why: t.Why}
		// An app with no page of its own (an id the console cannot link)
		// gets no button, and a member who cannot finish it reads the
		// to-do only.
		if t.Href != "" && s.canDeploy(r) {
			it.Href, it.Button = t.Href+"#setup", "Finish setup"
		}
		out = append(out, it)
	}
	if reach != nil && reach.NeedsInput {
		it := inputItem{Todo: reach.Text}
		if s.canAdmin(r) {
			it.Href, it.Button = "/installs/"+in.ID+"/edit", "Open settings"
		}
		out = append(out, it)
	}
	if m := stateOf(r).member; m != nil {
		for _, a := range s.teamAttention(m, []Install{*in}, "") {
			out = append(out, inputItem{Todo: a.Text, Href: a.Link, Button: a.LinkText})
		}
	}
	return out
}

// installOverview is the workspace Overview.
func (s *Server) installOverview(w http.ResponseWriter, r *http.Request, in *Install) {
	st := stateOf(r)
	row := rowOf(*in)
	p := page{Title: in.Name, Account: st.account, CSRF: st.session.CSRF, Install: &row, TeamAdmin: s.canAdmin(r), CanDeploy: s.canDeploy(r), OwnHead: true, Wide: true}
	base := "/installs/" + in.ID
	ws := &wsView{Name: in.Name, Domain: row.Domain, AddApps: base + "/market", Connect: base + "/keys", Blocks: s.blockUpgradeLines(in.ID)}
	p.WS = ws
	key, err := s.sealer.Open(in.ID, in.SealedKey)
	if err != nil {
		p.Reach = s.keyUnreadableNote(r, in)
		ws.Fresh = s.freshCached(in)
		ws.Changes = s.workspaceChanges(r, in, nil, wsChanges)
		ws.Input = s.inputItems(r, in, nil, p.Reach)
		ws.MCP = s.mcpSection(in, nil, problemNoKey, nil, mcpUsage{}, problemNoKey)
		s.render(w, http.StatusOK, "install", p)
		return
	}
	c := s.installGateway(in, string(key))
	var (
		apps             []gateway.App
		appsAt           time.Time
		keys             []gateway.Key
		calls, recent    []gateway.Call
		usage            mcpUsage
		incidents        incidentsRead
		errA, errK, errC error
		errU, errR, errI error
		wg               sync.WaitGroup
	)
	// The freshness version is worked out from the newest calls and this
	// page's own apps read: the page never carries a newer version than
	// the state it shows.
	wg.Go(func() {
		ctx, cancel := context.WithTimeout(r.Context(), gatewayTimeout)
		defer cancel()
		calls, errC = c.Calls(ctx, gateway.CallFilter{Limit: recentRead})
	})
	// Recent tool calls are members' calls only: the gateway leaves out
	// its own, the console's and building blocks' keys. A gateway without
	// the calls page (404) leaves the newest calls above to stand in.
	wg.Go(func() {
		ctx, cancel := context.WithTimeout(r.Context(), gatewayTimeout)
		defer cancel()
		var pg gateway.CallPage
		pg, errR = c.CallPage(ctx, gateway.CallFilter{Limit: recentRead, ExcludeInternal: true})
		recent = pg.Calls
	})
	wg.Go(func() {
		ctx, cancel := context.WithTimeout(r.Context(), gatewayTimeout)
		defer cancel()
		appsAt = s.now()
		apps, errA = c.ListApps(ctx)
	})
	// The Uptime card's incidents, kept a minute like the page's other
	// slower reads; so is a gateway's 404 from before the probe.
	wg.Go(func() {
		incidents, errI = cachedRead(s, r.Context(), in.ID, "incidents", func(ctx context.Context) (incidentsRead, error) {
			list, err := c.Incidents(ctx, "", false)
			if client.StatusCode(err) == http.StatusNotFound {
				return incidentsRead{Unsupported: true}, nil
			}
			return incidentsRead{List: list}, err
		})
	})
	var open []model.Change
	openRead := false
	wg.Go(func() { open, openRead = s.openChanges(r.Context(), c, "") })
	// The chart's numbers are read per API key, so after the keys.
	wg.Go(func() {
		ctx, cancel := context.WithTimeout(r.Context(), gatewayTimeout)
		defer cancel()
		keys, errK = c.ListKeys(ctx)
		if errK != nil {
			errU = errK
			return
		}
		ctx, cancel = context.WithTimeout(r.Context(), gatewayTimeout)
		defer cancel()
		usage, errU = s.mcpUsageCached(ctx, in, c, keys)
	})
	wg.Wait()
	// The version looks at the same newest calls the poll reads.
	newest := calls[:min(len(calls), freshCalls)]
	if appsKnown := errA == nil || client.StatusCode(errA) == http.StatusNotFound; appsKnown && errC == nil {
		if errA != nil {
			ws.Fresh = s.freshPut(in, freshHash(nil, newest))
		} else {
			ws.Fresh = s.freshPut(in, freshHash(apps, newest))
		}
	} else {
		ws.Fresh = s.freshCached(in)
	}
	// A gateway from before the apps API answers 404 for them: its apps
	// are not known, which is no problem of its own to tell anyone about.
	// The 404 still says what is wrong when the keys could not be read
	// either.
	switch {
	case errK != nil:
		p.Reach = s.reachNoteOf(r, in, errA, errK)
	case errA != nil && client.StatusCode(errA) != http.StatusNotFound:
		p.Reach = s.reachNoteOf(r, in, errA)
	}
	ws.Changes = s.workspaceChanges(r, in, apps, wsChanges)
	if openRead {
		ws.OpenChanges = s.railChangesLine(in, open)
	}
	if errK == nil {
		ws.KeysRead = true
		now := s.now()
		ws.Keys = s.keyTiles(in.TeamID, in, keys, usage, now)
		ws.Keys = ws.Keys[:min(len(ws.Keys), wsKeys)]
		ws.KeysActive = activeAPIKeys(keys, now)
	}
	var tiles []appTile
	if errA == nil {
		s.keepLiveApps(r.Context(), in, apps, appsAt)
		ws.AppsRead = true
		now := s.now()
		shown := shownApps(apps)
		for _, a := range shown {
			tiles = append(tiles, s.appTileOf(in, a, now))
		}
		sortTiles(tiles)
		ws.AppTotal = len(tiles)
		ws.Apps = tiles[:min(len(tiles), wsApps)]
		byShown := map[string]int{}
		for _, a := range shown {
			byShown[shownStateOf(a)]++
		}
		segs := appHealthShown(byShown)
		// A gateway from before the uptime probe has no incidents (404):
		// the card leaves them out, as it does when they could not be read.
		ws.Uptime = healthCardOf(tiles, shown, incidents.List, errI == nil && !incidents.Unsupported, now)
		ws.Health = donutRing(segs)
		for _, h := range []struct {
			state string
			seg   donutSlice
		}{{shownNeedsInput, segs[2]}, {shownSettingUp, segs[1]}, {shownRunning, segs[0]}, {shownStopped, stoppedSlice(segs)}} {
			if h.state == shownStopped && h.seg.Count == 0 {
				continue
			}
			ws.HealthRows = append(ws.HealthRows, healthRow{State: h.state, Word: strings.ToLower(h.seg.Label), Count: h.seg.Count,
				Href: base + "/apps?state=" + h.state})
		}
	}
	ws.Input = s.inputItems(r, in, tiles, p.Reach)
	if client.StatusCode(errR) == http.StatusNotFound {
		recent, errR = calls, errC
	}
	ws.MCP = s.mcpSection(in, recent, errR, apps, usage, errU)
	var sn *stackSnap
	if c, err := s.store.OverviewCache(in.ID); err == nil {
		sn = decodeSnap(c.Body)
	}
	ws.GoLive = s.goLiveOf(r, in, sn, ws.MCP.BuildsCode)
	if workspaceEmpty(ws) {
		ws.Start = s.startOf(r, in, ws, usage, errU == nil)
	}
	if errA == nil {
		ws.Fit = buildFit(s.fitInputOf(in, apps, fitReads{Tiles: tiles, BuildsCode: ws.MCP != nil && ws.MCP.BuildsCode,
			Keys: ws.KeysActive, KeysKnown: ws.KeysRead, Small: true}))
	}
	s.render(w, http.StatusOK, "install", p)
}

// keysWord is the status beside Connect your AI.
func keysWord(n int) string {
	switch n {
	case 0:
		return "No API keys yet"
	case 1:
		return "1 API key active"
	}
	return strconv.Itoa(n) + " API keys active"
}
