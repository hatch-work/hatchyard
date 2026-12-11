package console

import (
	"fmt"
	"math"
	"net/http"
	"slices"
	"sort"
	"strconv"
)

// The public homepage's title and description, also its Open Graph ones.
const (
	landingTitle       = "Your apps and sites, run by your AI"
	landingDescription = "Hatchyard hosts apps, sites and building blocks on a shared server or your own. Your AI runs them through MCP tool calls, with Git builds, security scans and blue/green deploys. Open source."
)

// homeView is what the homepage draws from the product itself: the tool
// names in the MCP gateway picture come from the bundle
// manifests the console ships, so they are always tools the gateway offers.
type homeView struct {
	// AINodes are the platform tools wired to the gateway, in order. The
	// first tool of each is the call the animation sends to it.
	AINodes []homeNode
	// Wave is the hero's background: small product symbols in a grid, a
	// slow ripple of opacity passing out from its centre.
	Wave []waveCell
	// Templates are the shipped stack templates, linked to their public
	// marketplace pages, so the homepage names what really ships.
	Templates []homeLink
	// Plans are the hosting plans, read from the billing catalogue, so the
	// prices on the homepage are the prices Checkout charges.
	Plans []homePlan
}

// homePlan is one plan card on the homepage: its name, who it is for, its
// prices as words ("$19") and the catalogue's lines. Never a size.
type homePlan struct {
	Name, For, Month, Year string
	Lines                  []string
}

// planFor says, in one line, who each plan is for.
var planFor = map[string]string{
	"standard": "Apps from the marketplace, on a shared server.",
	"plus":     "Your own code too: built, scanned and deployed.",
}

// homePlans lists the billing catalogue in its own order.
func homePlans() []homePlan {
	out := make([]homePlan, 0, len(billingPlans))
	for _, p := range billingPlans {
		out = append(out, homePlan{Name: p.Name, For: planFor[p.ID], Month: dollars(p.MonthCents), Year: dollars(p.YearCents), Lines: p.Lines})
	}
	return out
}

// dollars is a whole-dollar price such as "$19", or "$19.50" with cents.
func dollars(cents int64) string {
	if cents%100 == 0 {
		return "$" + strconv.FormatInt(cents/100, 10)
	}
	return fmt.Sprintf("$%d.%02d", cents/100, cents%100)
}

// homeLink is a title linked to a page.
type homeLink struct{ Title, Href string }

// homeTemplates lists the marketplace's templates in its own order.
func (s *Server) homeTemplates() []homeLink {
	out := make([]homeLink, 0, len(s.templates))
	for _, it := range s.templates {
		out = append(out, homeLink{Title: it.Title(), Href: publicHref(it)})
	}
	return out
}

// waveCell is one symbol in the hero background.
type waveCell struct {
	Icon string // a symbol id in landing.html, without its site-g- prefix
	Ring int    // which ring of the ripple it is on; app.css has a delay for each
	Wide bool   // outside the narrow grid phones show
}

// The background grid: waveCols by waveRows symbols, of which phones show
// the first waveNarrowCols columns. waveRings is how many delay classes
// app.css has (site-wave-r0 to site-wave-r15).
const (
	waveCols       = 18
	waveRows       = 9
	waveNarrowCols = 6
	waveRings      = 16
)

// waveIcons are the symbols the grid draws, all from the product: a branch,
// code, a passed check, a container, a deploy arrow, a key, a commit, a
// repository.
var waveIcons = []string{"branch", "braces", "check", "box", "arrow", "key", "commit", "repo"}

// heroWave lays out the background grid. Each cell's ring is its distance
// from the centre, so the ripple spreads out in circles; the symbols follow
// a fixed scatter so the page is the same on every load.
var heroWave = func() []waveCell {
	cells := make([]waveCell, 0, waveCols*waveRows)
	cx, cy := float64(waveCols-1)/2, float64(waveRows-1)/2
	maxD := math.Hypot(cx, cy)
	for r := range waveRows {
		for c := range waveCols {
			d := math.Hypot(float64(c)-cx, float64(r)-cy) / maxD
			cells = append(cells, waveCell{
				Icon: waveIcons[(r*5+c*3+r*c)%len(waveIcons)],
				Ring: min(int(d*waveRings), waveRings-1),
				Wide: c >= waveNarrowCols,
			})
		}
	}
	return cells
}()

// homeNode is one tool on the gateway picture.
type homeNode struct {
	Title string
	Tools []string
}

// homeTools says which bundles the picture shows and, of each one's tools,
// the ones it would rather name first: the calls a change makes on its way
// to production. A name the manifest does not list is skipped, and the
// manifest's own tools fill any gap, so the picture never names a tool the
// gateway does not have.
var homeTools = []struct {
	bundle, title string
	prefer        []string
}{
	{"gitea", "Gitea", []string{"repo_change_files", "repo_create_pull_request", "repo_get_all_commits"}},
	{"jenkins", "Jenkins", []string{"build_wait", "build_start", "build_log"}},
	{"argocd", "Argo CD", []string{"deploy_and_wait", "app_rollback", "app_history"}},
}

// homeToolsPerNode is how many tool names each node shows.
const homeToolsPerNode = 3

// homeAINodes reads the gateway picture's tool names from the catalog.
func (s *Server) homeAINodes() []homeNode {
	var out []homeNode
	for _, h := range homeTools {
		m, _, err := s.catalog.Get(h.bundle)
		if err != nil {
			continue
		}
		var all []string
		scopes := make([]string, 0, len(m.Scopes))
		for sc := range m.Scopes {
			scopes = append(scopes, sc)
		}
		sort.Strings(scopes)
		for _, sc := range scopes {
			all = append(all, m.Scopes[sc]...)
		}
		var tools []string
		for _, t := range h.prefer {
			if slices.Contains(all, t) && len(tools) < homeToolsPerNode {
				tools = append(tools, t)
			}
		}
		for _, t := range all {
			if len(tools) >= homeToolsPerNode {
				break
			}
			if !slices.Contains(tools, t) {
				tools = append(tools, t)
			}
		}
		if len(tools) > 0 {
			out = append(out, homeNode{Title: h.title, Tools: tools})
		}
	}
	return out
}

// root is GET /: the dashboard for someone signed in, the public homepage
// for everyone else.
func (s *Server) root(w http.ResponseWriter, r *http.Request) {
	if stateOf(r).session != nil {
		s.requireSession(s.home)(w, r)
		return
	}
	s.render(w, http.StatusOK, "landing", page{Title: landingTitle, Landing: true, Description: landingDescription,
		Home: &homeView{AINodes: s.homeAINodes(), Wave: heroWave, Templates: s.homeTemplates(), Plans: homePlans()}})
}
