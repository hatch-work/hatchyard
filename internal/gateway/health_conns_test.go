package gateway

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/shareddb"
)

// sendConns sends the agent's count of the shared PostgreSQL.
func (h *healthHarness) sendConns(t *testing.T, used int, logins ...LoginConnections) {
	t.Helper()
	rep := DataConnectionsReport{Instances: []DataConnections{{Instance: "postgres", Max: 200, Used: used, Logins: logins}}}
	if code, _, raw := h.do(t, h.agent, "POST", "/api/health/data-connections", rep); code != http.StatusNoContent {
		t.Fatalf("report: %d %s", code, raw)
	}
}

func connsProblems(ps []Problem) []Problem {
	var out []Problem
	for _, p := range openOnly(ps) {
		if p.Kind == model.ProblemDataConnections {
			out = append(out, p)
		}
	}
	return out
}

func TestHealthDataConnectionsRaisedOver80ClearedUnder70(t *testing.T) {
	h := newHealthHarness(t)
	h.g.opts.ProblemAfter = 10 * time.Minute
	login, _ := shareddb.DatabaseName(h.id, "db")

	// 80% exactly is not over it.
	h.sendConns(t, 160, LoginConnections{login, 25})
	if ps := connsProblems(h.tick(0)); len(ps) != 0 {
		t.Fatalf("raised at 80%%: %+v", ps)
	}
	h.sendConns(t, 172, LoginConnections{"hy99999999999999999999999999", 20}, LoginConnections{login, 25}, LoginConnections{"postgres", 1})
	ps := connsProblems(h.tick(time.Minute))
	if len(ps) != 1 || ps[0].App != "" {
		t.Fatalf("not raised over 80%%: %+v", ps)
	}
	// Sorted here, busiest first; the harness's app (chat, open-webui on
	// the shared PostgreSQL) is named by its name, the rest by login.
	want := "The shared PostgreSQL is using 172 of 200 connections; the busiest logins are chat (25), hy99999999999999999999999999 (20), postgres (1)."
	if ps[0].Detail != want {
		t.Fatalf("detail\n got %q\nwant %q", ps[0].Detail, want)
	}
	// Sent to Sentry once it lasted the problem-after time, with no detail.
	h.sendConns(t, 175)
	h.tick(5 * time.Minute)
	if h.alertCount() != 0 {
		t.Fatalf("alerted before the sustain window: %d", h.alertCount())
	}
	h.sendConns(t, 175)
	h.tick(5 * time.Minute)
	if h.alertCount() != 1 || h.alerts[0].tags["kind"] != model.ProblemDataConnections || strings.Contains(h.alerts[0].msg, "172") {
		t.Fatalf("alerts %+v", h.alerts)
	}
	// Between 70% and 80% it stays open.
	h.sendConns(t, 150)
	if ps := connsProblems(h.tick(time.Minute)); len(ps) != 1 || !strings.Contains(ps[0].Detail, "150 of 200") {
		t.Fatalf("cleared at 75%%: %+v", ps)
	}
	// An old count neither clears nor starts it.
	h.sendConns(t, 10)
	h.g.health.mu.Lock()
	h.g.health.conns.at = h.clock.Now().Add(-10 * time.Minute)
	h.g.health.mu.Unlock()
	if ps := connsProblems(h.tick(0)); len(ps) != 1 {
		t.Fatalf("a stale count cleared it: %+v", ps)
	}
	// Under 70% it clears, and shows through the route as cleared.
	h.sendConns(t, 139)
	if ps := connsProblems(h.tick(time.Minute)); len(ps) != 0 {
		t.Fatalf("not cleared under 70%%: %+v", ps)
	}
	code, _, raw := h.do(t, h.operator, "GET", "/api/health/problems", nil)
	if code != http.StatusOK || !strings.Contains(raw, `"kind":"data_connections"`) || !strings.Contains(raw, "150 of 200") || strings.Contains(raw, `"cleared_at":null`) {
		t.Fatalf("route: %d %s", code, raw)
	}
	// Once under 70%, it takes more than 80% again to start a new one.
	h.sendConns(t, 150)
	if ps := connsProblems(h.tick(time.Minute)); len(ps) != 0 {
		t.Fatalf("started again at 75%%: %+v", ps)
	}
}

func TestDataConnectionsDetailNamesApps(t *testing.T) {
	const id = "0123456789abcdef0123456789abcdef"
	login, _ := shareddb.DatabaseName(id, "db")
	names := map[string]string{login: "newsletter"}
	got := connsDetail(shareddb.Postgres, DataConnections{Used: 190, Max: 200, Logins: []LoginConnections{{login, 30}, {"postgres", 0}}}, names)
	if want := "The shared PostgreSQL is using 190 of 200 connections; the busiest login is newsletter (30)."; got != want {
		t.Fatalf("got %q want %q", got, want)
	}
	if got := connsDetail(shareddb.MySQL, DataConnections{Used: 140, Max: 151}, nil); got != "The shared MySQL is using 140 of 151 connections." {
		t.Fatalf("%q", got)
	}
}

func TestDataConnectionsRouteIsForTheAgentOnly(t *testing.T) {
	h := newHealthHarness(t)
	ok := DataConnectionsReport{Instances: []DataConnections{{Instance: "mysql", Max: 151, Used: 3, Logins: []LoginConnections{{"root", 1}, {shareddb.OtherLogins, 2}}}}}
	for name, key := range map[string]string{"operator": h.operator, "reader": h.reader} {
		if code, _, raw := h.do(t, key, "POST", "/api/health/data-connections", ok); code != http.StatusForbidden {
			t.Fatalf("%s key: %d %s", name, code, raw)
		}
	}
	if code, _, raw := h.do(t, h.agent, "POST", "/api/health/data-connections", ok); code != http.StatusNoContent {
		t.Fatalf("agent: %d %s", code, raw)
	}
	for name, bad := range map[string]DataConnections{
		"unknown instance": {Instance: "oracle", Max: 10},
		"no max":           {Instance: "postgres", Max: 0},
		"bad login":        {Instance: "postgres", Max: 10, Used: 1, Logins: []LoginConnections{{"a b; drop", 1}}},
		"negative":         {Instance: "postgres", Max: 10, Used: -1},
	} {
		rep := DataConnectionsReport{Instances: []DataConnections{bad}}
		if code, _, raw := h.do(t, h.agent, "POST", "/api/health/data-connections", rep); code != http.StatusBadRequest {
			t.Fatalf("%s: %d %s", name, code, raw)
		}
	}
	twice := DataConnectionsReport{Instances: []DataConnections{ok.Instances[0], ok.Instances[0]}}
	if err := h.g.ReportDataConnections(context.Background(), twice); err == nil {
		t.Fatal("an instance counted twice was taken")
	}
}
