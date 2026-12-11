package gateway

// Shared database connections, for the health check: how many connections
// each shared instance in hatchyard-data has in use, against its
// max_connections. The gateway may only read the cluster, so it cannot
// ask the databases itself; the agent on the box, which already runs SQL
// in them as their administrator, reads the counts every minute and sends
// them here (POST /api/health/data-connections, agent key). Counts and
// login names only.
//
// A data_connections problem starts when an instance uses more than 80% of
// its max_connections, and clears once it is under 70%, so a count that
// wavers around 80% does not open and clear it again and again.

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/shareddb"
)

const (
	// connsRaisePct and connsClearPct are the data_connections problem's
	// bounds: over the first it starts, under the second it clears.
	connsRaisePct = 80
	connsClearPct = 70
	// connsStale is how old the agent's last count may be before it is
	// not trusted: the problem then neither starts nor clears.
	connsStale = 5 * time.Minute
	// connsBusiest is how many logins a problem's detail names.
	connsBusiest  = 3
	maxConnLogins = 1000
)

// DataConnectionsReport is the agent's count of every shared instance on
// the server; an instance not in it is not there.
type DataConnectionsReport struct {
	Instances []DataConnections `json:"instances"`
}

// DataConnections is one shared instance's connection use.
type DataConnections struct {
	// Instance is the shared instance's name (postgres, mysql).
	Instance string `json:"instance"`
	Max      int    `json:"max_connections"`
	Used     int    `json:"used"`
	// Logins are the connections each login holds, the busiest first.
	Logins []LoginConnections `json:"logins"`
}

// LoginConnections is how many connections one login holds.
type LoginConnections struct {
	Login string `json:"login"`
	Count int    `json:"count"`
}

// connsLoginRe is a login name the agent may send.
var connsLoginRe = regexp.MustCompile(`^[A-Za-z0-9_]{1,63}$`)

// connsReport is the last count the gateway was sent, and when.
type connsReport struct {
	at        time.Time
	instances map[string]DataConnections
}

// ReportDataConnections checks and keeps the agent's count.
func (g *Gateway) ReportDataConnections(_ context.Context, rep DataConnectionsReport) error {
	kept := map[string]DataConnections{}
	for _, c := range rep.Instances {
		in, ok := shareddb.ByName(c.Instance)
		if !ok {
			return refuse(http.StatusBadRequest, "%q is not a shared database instance", c.Instance)
		}
		if _, dup := kept[in.Name]; dup {
			return refuse(http.StatusBadRequest, "the shared %s is counted twice", in.Title)
		}
		if c.Max < 1 || c.Max > 1_000_000 || c.Used < 0 || c.Used > 10*c.Max {
			return refuse(http.StatusBadRequest, "the count of the shared %s is out of range", in.Title)
		}
		if len(c.Logins) > maxConnLogins {
			return refuse(http.StatusBadRequest, "the count of the shared %s names too many logins", in.Title)
		}
		for _, l := range c.Logins {
			if (l.Login != shareddb.OtherLogins && !connsLoginRe.MatchString(l.Login)) || l.Count < 0 || l.Count > c.Used {
				return refuse(http.StatusBadRequest, "the count of the shared %s has a login that is not well formed", in.Title)
			}
		}
		c.Logins = append([]LoginConnections(nil), c.Logins...)
		sort.SliceStable(c.Logins, func(i, j int) bool { return c.Logins[i].Count > c.Logins[j].Count })
		kept[in.Name] = c
	}
	g.health.mu.Lock()
	g.health.conns = &connsReport{at: g.now(), instances: kept}
	g.health.mu.Unlock()
	return nil
}

func (g *Gateway) apiReportDataConnections(w http.ResponseWriter, r *http.Request) {
	var rep DataConnectionsReport
	if !readJSON(w, r, &rep) {
		return
	}
	if err := g.ReportDataConnections(r.Context(), rep); err != nil {
		writeQueueError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (g *Gateway) registerHealthAgentRoutes(mux *http.ServeMux) {
	mux.Handle("POST /api/health/data-connections", g.authenticate(g.agentOnly(g.apiReportDataConnections)))
	mux.Handle("POST /api/health/data-disk", g.authenticate(g.agentOnly(g.apiReportDataDisk)))
}

// findConnProblems raises data_connections from the agent's last count.
func (g *Gateway) findConnProblems(ctx context.Context, now time.Time, _ HealthCluster) (found []finding, unknown unknownSet) {
	g.health.mu.Lock()
	rep := g.health.conns
	open := map[string]bool{}
	for _, in := range shareddb.Instances {
		open[connsBase(in.Name)] = g.health.tracker.open[connsBase(in.Name)] != nil
	}
	g.health.mu.Unlock()
	if rep == nil {
		return nil, unknown // no count yet: nothing is known
	}
	if now.Sub(rep.at) > connsStale {
		unknown.prefix("conns:")
		return nil, unknown
	}
	var names map[string]string
	for _, in := range shareddb.Instances {
		c, ok := rep.instances[in.Name]
		if !ok {
			continue
		}
		base := connsBase(in.Name)
		over := c.Used*100 > c.Max*connsRaisePct
		held := open[base] && c.Used*100 >= c.Max*connsClearPct
		if !over && !held {
			continue
		}
		if names == nil {
			names = g.connLoginNames(ctx)
		}
		found = append(found, finding{base: base, kind: model.ProblemDataConnections, detail: connsDetail(in, c, names)})
	}
	return found, unknown
}

func connsBase(instance string) string { return "conns:" + instance }

// connLoginNames maps each app's login on a shared instance to the app's
// name.
func (g *Gateway) connLoginNames(ctx context.Context) map[string]string {
	names := map[string]string{}
	apps, err := g.ListApps(ctx)
	if err != nil {
		return names
	}
	for _, a := range apps {
		for _, d := range a.Dependencies {
			if !d.Shared {
				continue
			}
			if n, err := shareddb.DatabaseName(a.ID, d.As); err == nil {
				names[n] = a.Name
			}
		}
	}
	return names
}

// connsDetail says the problem in plain words, for operators: counts and
// login names (an app's name where one is known), nothing else.
func connsDetail(in shareddb.Instance, c DataConnections, names map[string]string) string {
	s := fmt.Sprintf("The shared %s is using %d of %d connections", in.Title, c.Used, c.Max)
	var busy []string
	for _, l := range c.Logins {
		if len(busy) == connsBusiest || l.Count == 0 {
			break
		}
		who := l.Login
		if n := names[l.Login]; n != "" {
			who = n
		}
		busy = append(busy, fmt.Sprintf("%s (%d)", who, l.Count))
	}
	switch len(busy) {
	case 0:
		return s + "."
	case 1:
		return s + "; the busiest login is " + busy[0] + "."
	}
	return s + "; the busiest logins are " + strings.Join(busy, ", ") + "."
}
