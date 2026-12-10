//go:build live

// The shared PostgreSQL's connection use, for the templates live test's
// failure report and the fill's measurement at its stop: how many
// connections each login holds, by state, against max_connections. It
// reads counts only, never a connection string or a password, so it is
// safe to log.
package livetest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/shareddb"
)

// pgConns is the shared PostgreSQL's connection use at one moment.
type pgConns struct {
	Label string `json:"label"`
	// Max is the instance's max_connections; PerLogin the CONNECTION
	// LIMIT each app's login has.
	Max      int `json:"max_connections"`
	PerLogin int `json:"connection_limit_per_login"`
	// Total counts every connection but the one that read this, the
	// instance's own background processes included.
	Total  int            `json:"total"`
	Logins []pgLoginConns `json:"logins"`
}

// pgLoginConns is what one login holds.
type pgLoginConns struct {
	// Who is the app and requirement the login belongs to, or the login
	// itself when no app has it.
	Who    string         `json:"who"`
	Total  int            `json:"total"`
	States map[string]int `json:"states"`
}

// pgConnsSQL counts the connections by login and state (a background
// process has no state: its type stands in), plus max_connections, one
// row each, tab-separated.
const pgConnsSQL = `SELECT 'max', '', '', current_setting('max_connections')::bigint
UNION ALL
SELECT 'use', coalesce(usename, ''), coalesce(state, backend_type), count(*)
  FROM pg_stat_activity WHERE pid <> pg_backend_pid()
  GROUP BY usename, coalesce(state, backend_type)`

// sharedPG reads the shared PostgreSQL's connection use by exec'ing psql
// in its pod as its administrator, over the pod's own socket, the way the
// engine runs its SQL there. Logins are named by the app they belong to.
func (r *tmplRun) sharedPG(ctx context.Context, label string) (*pgConns, error) {
	if r.hk == nil {
		return nil, errors.New("this test has no cluster client that can run commands in pods")
	}
	in := shareddb.Postgres
	pod, err := r.hk.PodFor(ctx, cluster.DataNamespace, cluster.AppLabel+"="+in.Name)
	if err != nil {
		return nil, fmt.Errorf("the shared %s has no running pod: %w", in.Title, err)
	}
	var out bytes.Buffer
	cmd := []string{"psql", "-X", "-tA", "-F", "\t", "-v", "ON_ERROR_STOP=1", "--username=" + in.Superuser, "--dbname=postgres", "-c", pgConnsSQL}
	if err := r.hk.Exec(ctx, cluster.DataNamespace, pod, "app", cmd, nil, &out); err != nil {
		return nil, fmt.Errorf("psql in the shared %s: %v", in.Title, redact(err.Error()))
	}
	return parsePGConns(out.String(), label, r.loginNames(ctx))
}

// parsePGConns reads pgConnsSQL's rows.
func parsePGConns(out, label string, names map[string]string) (*pgConns, error) {
	c := &pgConns{Label: label, PerLogin: shareddb.ConnectionLimit}
	by := map[string]*pgLoginConns{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		f := strings.Split(line, "\t")
		if len(f) != 4 {
			continue
		}
		n, err := strconv.Atoi(f[3])
		if err != nil {
			continue
		}
		if f[0] == "max" {
			c.Max = n
			continue
		}
		who := names[f[1]]
		switch {
		case who != "":
		case f[1] == "":
			who = "(PostgreSQL's own processes)"
		case shareddb.ValidName(f[1]):
			who = f[1] + " (no app lists it)"
		default:
			who = f[1]
		}
		l := by[who]
		if l == nil {
			l = &pgLoginConns{Who: who, States: map[string]int{}}
			by[who] = l
		}
		l.Total += n
		l.States[f[2]] += n
		c.Total += n
	}
	if c.Max == 0 {
		return nil, fmt.Errorf("psql did not answer with max_connections (%d lines)", strings.Count(out, "\n"))
	}
	for _, l := range by {
		c.Logins = append(c.Logins, *l)
	}
	sort.Slice(c.Logins, func(i, j int) bool {
		if c.Logins[i].Total != c.Logins[j].Total {
			return c.Logins[i].Total > c.Logins[j].Total
		}
		return c.Logins[i].Who < c.Logins[j].Who
	})
	return c, nil
}

// TestParsePGConns needs no cluster: go test -tags live -run TestParsePGConns.
func TestParsePGConns(t *testing.T) {
	const app = "hy0123456789abcdef0123456789"
	out := "max\t\t\t200\nuse\t" + app + "\tidle\t24\nuse\t" + app + "\tactive\t1\nuse\t\tcheckpointer\t1\nuse\thy99999999999999999999999999\tidle\t2\n"
	c, err := parsePGConns(out, "now", map[string]string{app: "fill-05-listmonk (db)"})
	if err != nil {
		t.Fatal(err)
	}
	if c.Max != 200 || c.Total != 28 || c.PerLogin != shareddb.ConnectionLimit || len(c.Logins) != 3 {
		t.Fatalf("got %+v", c)
	}
	if l := c.Logins[0]; l.Who != "fill-05-listmonk (db)" || l.Total != 25 || l.states() != "idle 24, active 1" {
		t.Errorf("first login %+v", l)
	}
	if !strings.Contains(c.text(), "28 of max_connections 200") || !strings.Contains(c.markdown(), "no app lists it") {
		t.Errorf("text:\n%s\nmarkdown:\n%s", c.text(), c.markdown())
	}
	if _, err := parsePGConns("", "now", nil); err == nil {
		t.Error("no max_connections row was taken")
	}
}

// loginNames maps each app's shared-database login to "app (requirement)".
func (r *tmplRun) loginNames(ctx context.Context) map[string]string {
	names := map[string]string{shareddb.Postgres.Superuser: "the administrator (" + shareddb.Postgres.Superuser + ")"}
	apps, err := r.gw.ListApps(ctx)
	if err != nil {
		return names
	}
	for _, a := range apps {
		rec := r.recs[a.Recipe]
		if rec == nil {
			continue
		}
		for _, q := range rec.Requires {
			if n, err := shareddb.DatabaseName(a.ID, q.As); err == nil {
				names[n] = a.Name + " (" + q.As + ")"
			}
		}
	}
	return names
}

// logSharedPG logs the shared PostgreSQL's connection use, or why it
// could not be read, and returns it. It never fails the test.
func (r *tmplRun) logSharedPG(ctx context.Context, label string) *pgConns {
	c, err := r.sharedPG(ctx, label)
	if err != nil {
		r.t.Logf("---- the shared PostgreSQL's connections %s could not be read: %v", label, err)
		return nil
	}
	r.t.Logf("---- the shared PostgreSQL's connections %s:\n%s", label, c.text())
	return c
}

// states says a login's connections by state, most first.
func (l pgLoginConns) states() string {
	type kv struct {
		k string
		v int
	}
	var xs []kv
	for k, v := range l.States {
		xs = append(xs, kv{k, v})
	}
	sort.Slice(xs, func(i, j int) bool {
		if xs[i].v != xs[j].v {
			return xs[i].v > xs[j].v
		}
		return xs[i].k < xs[j].k
	})
	parts := make([]string, len(xs))
	for i, x := range xs {
		parts[i] = fmt.Sprintf("%s %d", x.k, x.v)
	}
	return strings.Join(parts, ", ")
}

func (c *pgConns) text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "  %d of max_connections %d in use (%s); each app's login may hold at most %d\n", c.Total, c.Max, pct(int64(c.Total), int64(c.Max)), c.PerLogin)
	for _, l := range c.Logins {
		fmt.Fprintf(&b, "    %-40s %3d  (%s)\n", l.Who, l.Total, l.states())
	}
	return b.String()
}

func (c *pgConns) markdown() string {
	var b strings.Builder
	fmt.Fprintf(&b, "**Shared PostgreSQL connections %s:** %d of max_connections %d (%s); each app's login may hold at most %d.\n\n", c.Label, c.Total, c.Max, pct(int64(c.Total), int64(c.Max)), c.PerLogin)
	b.WriteString("<details><summary>Connections by login</summary>\n\n| Login | Connections | By state |\n|---|---|---|\n")
	for _, l := range c.Logins {
		fmt.Fprintf(&b, "| %s | %d | %s |\n", strings.ReplaceAll(l.Who, "|", "/"), l.Total, l.states())
	}
	b.WriteString("\n</details>\n\n")
	return b.String()
}
