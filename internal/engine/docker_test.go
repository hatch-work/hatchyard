package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/hatch-work/hatchyard/internal/dockerapi"
	"github.com/hatch-work/hatchyard/internal/dockerrender"
	"github.com/hatch-work/hatchyard/internal/dockerruntime"
	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/hyprobe"
	"github.com/hatch-work/hatchyard/internal/recipes"
	"github.com/hatch-work/hatchyard/internal/shareddb"
)

// fakeDocker is the Docker runtime in memory.
type fakeDocker struct {
	mu      sync.Mutex
	plans   []dockerrender.Plan
	calls   []hyprobe.Call
	paths   []string
	answers map[string]hyprobe.Answer
	routes  map[string]string
	shared  map[string]bool
	sql     []string
	removed []string
	fail    error
	netFail error
	// onNet, when set, is called when the app's network is placed.
	onNet func()
}

func (d *fakeDocker) PlaceNetwork(_ context.Context, p dockerrender.Plan) error {
	if d.netFail != nil {
		return d.netFail
	}
	if d.onNet != nil {
		d.onNet()
	}
	return nil
}

func (d *fakeDocker) Deploy(_ context.Context, p dockerrender.Plan) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.fail != nil {
		return d.fail
	}
	if _, err := dockerrender.Render(p); err != nil {
		return err
	}
	d.plans = append(d.plans, p)
	if p.Publish {
		for _, h := range p.Nodes[len(p.Nodes)-1].Hosts {
			d.routes[h.Host] = p.AppID
		}
	}
	return nil
}

func (d *fakeDocker) Remove(_ context.Context, appID string, purge bool) (dockerruntime.Removed, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.removed = append(d.removed, fmt.Sprintf("%s purge=%v", appID, purge))
	if purge {
		return dockerruntime.Removed{}, nil
	}
	return dockerruntime.Removed{Kept: []string{"hy-" + appID + "-v-data"}}, nil
}

func (d *fakeDocker) AppCall(_ context.Context, appID string, port int, path string, c hyprobe.Call, maxBody int64) (hyprobe.Answer, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls = append(d.calls, c)
	d.paths = append(d.paths, path)
	a, ok := d.answers[c.Method+" "+path]
	if !ok {
		return hyprobe.Answer{Status: 404}, nil
	}
	return a, nil
}

func (d *fakeDocker) RouteHosts(context.Context) (map[string]string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := map[string]string{}
	for k, v := range d.routes {
		out[k] = v
	}
	return out, nil
}

func (d *fakeDocker) SharedAdmin(_ context.Context, name string) (shareddb.Admin, error) {
	return shareddb.Admin{Password: strings.Repeat("a", shareddb.PasswordLength), Key: "the-admin-key-of-" + name}, nil
}

func (d *fakeDocker) EnsureShared(_ context.Context, in shareddb.Instance, res *recipes.Resolved) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.shared[in.Name] = true
	return nil
}

func (d *fakeDocker) SharedSQL(_ context.Context, name, sql string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.shared[name] {
		return fmt.Errorf("no such container: %w", dockerapi.ErrNotFound)
	}
	d.sql = append(d.sql, sql)
	return nil
}

func dockerHarness(t *testing.T, app gateway.App) (harness, *fakeDocker) {
	h := newHarness(t, app)
	d := &fakeDocker{routes: map[string]string{}, shared: map[string]bool{}, answers: map[string]hyprobe.Answer{
		"POST /api/v1/auths/signup":  {Status: 200, Body: []byte(`{"id":"u1","token":"` + sessionValue + `","role":"admin"}`)},
		"POST /api/v1/auths/api_key": {Status: 200, Body: []byte(`{"api_key":"` + apiKeyValue + `"}`)},
	}}
	h.e.Cluster = nil // the Docker edition has no cluster: any use panics
	h.e.Docker = d
	h.e.AppURL = func(host string) string { return "http://" + host + ":8080" }
	return h, d
}

// TestDockerDeploy: an app with a first-run setup runs first with no
// route, is set up from inside its container, then gets its routes; its
// allow list goes on them; the cluster is never asked.
func TestDockerDeploy(t *testing.T) {
	app := testApp(t, "chat", "open-webui")
	app.AllowMode, app.AllowFrom = "networks", []gateway.AllowEntry{{CIDR: "192.0.2.0/24"}}
	h, d := dockerHarness(t, app)
	res, err := h.e.Run(context.Background(), request("add", app))
	if err != nil {
		t.Fatalf("run: %v\nlogs:\n%s", err, h.logs)
	}
	if strings.Join(res.URLs, ",") != "http://chat.example.com:8080" {
		t.Errorf("urls %v", res.URLs)
	}
	if len(d.plans) != 2 || d.plans[0].Publish || !d.plans[1].Publish {
		t.Fatalf("plans %+v", d.plans)
	}
	p := d.plans[1]
	if p.AppID != app.ID || !p.Restricted || strings.Join(p.Allow, ",") != "192.0.2.0/24" || p.Nodes[len(p.Nodes)-1].App != "chat" {
		t.Errorf("plan %+v", p)
	}
	if len(d.calls) < 1 || d.paths[0] != "/api/v1/auths/signup" || d.calls[0].Method != "POST" || d.calls[0].Headers["Content-Type"] != "application/json" {
		t.Errorf("setup calls %v", d.paths)
	}
	if len(h.g.outputs) == 0 {
		t.Error("the setup's outputs were not kept")
	}
	if last := h.g.reports[len(h.g.reports)-1]; last.State != "running" || strings.Join(last.Hosts, ",") != "chat.example.com" {
		t.Errorf("last report %+v", last)
	}
	// A host another app holds is refused before anything runs.
	other := testApp(t, "chat", "open-webui")
	other.ID = strings.Repeat("e", 32)
	h2, d2 := dockerHarness(t, other)
	d2.routes["chat.example.com"] = app.ID
	if _, err := h2.e.Run(context.Background(), request("add", other)); err == nil || len(d2.plans) != 0 {
		t.Errorf("a taken host: %v, %d plans", err, len(d2.plans))
	}
}

// TestDockerSharedAndRemove: a shared database is made on the shared
// instance before the app starts, the instance is in the plan, and remove
// keeps (locks) or drops the database and keeps or purges the volumes.
func TestDockerSharedAndRemove(t *testing.T) {
	app := testApp(t, "flows", "temporal")
	app.Dependencies = []gateway.AppDependency{{As: "db", Recipe: "postgres", Shared: true, Instance: "postgres"}}
	h, d := dockerHarness(t, app)
	if _, err := h.e.Run(context.Background(), request("add", app)); err != nil {
		t.Fatalf("run: %v\nlogs:\n%s", err, h.logs)
	}
	if !d.shared["postgres"] || len(d.sql) != 1 || !strings.Contains(d.sql[0], "CREATE") {
		t.Fatalf("shared %v sql %v", d.shared, d.sql)
	}
	if p := d.plans[len(d.plans)-1]; strings.Join(p.Shared, ",") != "postgres" || len(p.Nodes) != 1 {
		t.Errorf("plan shared %v nodes %d", p.Shared, len(p.Nodes))
	}
	h.g.reports = nil
	rm := request("remove", app)
	if _, err := h.e.Run(context.Background(), rm); err != nil {
		t.Fatal(err)
	}
	last := h.g.reports[len(h.g.reports)-1]
	if last.State != "removed" || !last.DataKept || len(d.sql) != 2 {
		t.Errorf("remove: %+v sql %d", last, len(d.sql))
	}
	rm.Purge = true
	if _, err := h.e.Run(context.Background(), rm); err != nil {
		t.Fatal(err)
	}
	if last := h.g.reports[len(h.g.reports)-1]; !last.Purged || !strings.Contains(d.sql[len(d.sql)-1], "DROP") {
		t.Errorf("purge: %+v %v", last, d.sql)
	}
	if strings.Join(d.removed, ";") != app.ID+" purge=false;"+app.ID+" purge=true" {
		t.Errorf("removed %v", d.removed)
	}
}

// TestDockerPlaced: the app counts as placed only once its shared
// database and its network are there; when the network cannot be made, it
// never does.
func TestDockerPlaced(t *testing.T) {
	app := testApp(t, "flows", "temporal")
	app.Dependencies = []gateway.AppDependency{{As: "db", Recipe: "postgres", Shared: true, Instance: "postgres"}}
	h, d := dockerHarness(t, app)
	netAt, sqlAtNet := -1, -1
	d.onNet = func() { netAt, sqlAtNet = len(h.g.reports), len(d.sql) }
	if _, err := h.e.Run(context.Background(), request("add", app)); err != nil {
		t.Fatalf("run: %v\nlogs:\n%s", err, h.logs)
	}
	if sqlAtNet != 1 {
		t.Errorf("the network was placed before the shared database (%d statements)", sqlAtNet)
	}
	for i, rep := range h.g.reports {
		if rep.Placed {
			if i < netAt {
				t.Errorf("placed reported (%d) before the network was there (%d)", i, netAt)
			}
			break
		}
	}

	h2, d2 := dockerHarness(t, app)
	d2.netFail = errors.New("the egress rules are not in place")
	if _, err := h2.e.Run(context.Background(), request("add", app)); err == nil {
		t.Fatal("deploy without a network")
	}
	for _, rep := range h2.g.reports {
		if rep.Placed {
			t.Errorf("placed reported with no network: %+v", rep)
		}
	}
	if len(d2.plans) != 0 {
		t.Errorf("containers were deployed with no network")
	}
}

// TestDockerDeployFails: the runtime's error is reported, scrubbed.
func TestDockerDeployFails(t *testing.T) {
	app := testApp(t, "chat", "open-webui")
	h, d := dockerHarness(t, app)
	d.fail = fmt.Errorf("chat did not become healthy; it said %s", credValue)
	_, err := h.e.Run(context.Background(), request("add", app))
	if err == nil || strings.Contains(err.Error(), credValue) {
		t.Fatalf("%v", err)
	}
	if last := h.g.reports[len(h.g.reports)-1]; last.State != "failed" || strings.Contains(last.Message, credValue) {
		t.Errorf("report %+v", last)
	}
}
