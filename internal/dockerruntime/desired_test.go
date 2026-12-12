package dockerruntime

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"github.com/hatch-work/hatchyard/internal/dockerguard"
)

// Nothing of an app starts on its own: every app container has restart
// policy no, and the runner starts what should run, after a Halt too.
func TestHaltAndResume(t *testing.T) {
	ctx := context.Background()
	r, d, p, _ := newRuntime(t)
	des := &MemoryDesired{}
	r.Desired = des
	plan, _ := planFor(t, shipped(t), "uptime-kuma", "status", appA, "example.com")
	if err := r.Deploy(ctx, plan); err != nil {
		t.Fatal(err)
	}
	for _, c := range d.created {
		if role := c.Labels[dockerguard.LabelRole]; appRole(role) && (c.HostConfig.RestartPolicy == nil || c.HostConfig.RestartPolicy.Name != "no") {
			t.Errorf("%s restarts on its own: %+v", c.Name, c.HostConfig.RestartPolicy)
		}
	}
	m, _ := des.Apps(ctx)
	if rec := m[appA]; !rec.Running || len(rec.Hosts) == 0 {
		t.Fatalf("record %+v", rec)
	}

	n, err := r.Halt(ctx)
	if err != nil || n == 0 {
		t.Fatalf("halt: %d %v", n, err)
	}
	if st, _ := r.Status(ctx, appA); st.State == "running" {
		t.Errorf("after halt: %+v", st)
	}
	if m, _ := des.Apps(ctx); !m[appA].Running {
		t.Error("halt changed what should run")
	}
	if d.containers[DefaultProxyContainer].state != "running" {
		t.Error("halt stopped Caddy")
	}
	n, err = r.Resume(ctx)
	if err != nil || n == 0 {
		t.Fatalf("resume: %d %v", n, err)
	}
	if st, _ := r.Status(ctx, appA); st.State != "running" {
		t.Errorf("after resume: %+v", st)
	}
	if n, _ := r.Resume(ctx); n != 0 {
		t.Errorf("resume started %d running containers again", n)
	}
	// Caddy restarted (no routes) as a new container (on no app network):
	// Resume puts both back.
	routes := slices.Clone(p.routes)
	if len(routes) == 0 {
		t.Fatal("the plan has no route to lose")
	}
	p.mu.Lock()
	p.routes = nil
	p.mu.Unlock()
	d.mu.Lock()
	for name := range d.containers[DefaultProxyContainer].networks {
		if name != "hy-front" {
			delete(d.containers[DefaultProxyContainer].networks, name)
			delete(d.networks[name].Containers, d.containers[DefaultProxyContainer].id)
		}
	}
	d.mu.Unlock()
	if _, err := r.Resume(ctx); err != nil {
		t.Fatal(err)
	}
	if got, _ := p.Routes(ctx); len(got) != len(routes) || got[0].Host != routes[0].Host || got[0].Upstream != routes[0].Upstream {
		t.Errorf("routes after resume %+v, want %+v", got, routes)
	}
	if len(d.containers[DefaultProxyContainer].networks) < 1 {
		t.Error("Caddy did not join the app's network again")
	}

	// An app stopped on purpose stays stopped.
	if err := r.Control(ctx, appA, Stop); err != nil {
		t.Fatal(err)
	}
	_, _ = r.Halt(ctx)
	if n, _ := r.Resume(ctx); n != 0 {
		t.Errorf("resume started %d containers of a stopped app", n)
	}
	if err := r.Control(ctx, appA, Start); err != nil {
		t.Fatal(err)
	}
	if m, _ := des.Apps(ctx); !m[appA].Running {
		t.Error("start did not mark it running")
	}

	if _, err := r.Remove(ctx, appA, false); err != nil {
		t.Fatal(err)
	}
	if m, _ := des.Apps(ctx); len(m) != 0 {
		t.Errorf("remove kept %v", m)
	}
}

// An app that runs with no route yet (its setup is not done) still holds
// its hosts: another app cannot take them.
func TestUnpublishedHostsAreTaken(t *testing.T) {
	ctx := context.Background()
	r, _, p, _ := newRuntime(t)
	r.Desired = &MemoryDesired{}
	plan, _ := planFor(t, shipped(t), "uptime-kuma", "status", appA, "example.com")
	plan.Publish = false
	if err := r.Deploy(ctx, plan); err != nil {
		t.Fatal(err)
	}
	if len(p.routes) != 0 {
		t.Fatalf("routes %+v", p.routes)
	}
	hosts, err := r.RouteHosts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	h := plan.Nodes[len(plan.Nodes)-1].Hosts[0].Host
	if hosts[h] != appA {
		t.Errorf("%s is not held by the app: %v", h, hosts)
	}
	if _, err := r.Remove(ctx, appA, true); err != nil {
		t.Fatal(err)
	}
	if hosts, _ := r.RouteHosts(ctx); len(hosts) != 0 {
		t.Errorf("a removed app holds %v", hosts)
	}
}

func TestFileStateApps(t *testing.T) {
	ctx := context.Background()
	f := &FileState{Dir: t.TempDir()}
	if m, err := f.Apps(ctx); err != nil || len(m) != 0 {
		t.Fatalf("%v %v", m, err)
	}
	if err := f.DeleteApp(ctx, appA); err != nil {
		t.Fatal(err)
	}
	if err := f.PutApp(ctx, appA, AppRecord{Hosts: []string{"a.example.com"}, Running: true}); err != nil {
		t.Fatal(err)
	}
	if err := f.PutApp(ctx, "shared-postgres", AppRecord{Running: true}); err != nil {
		t.Fatal(err)
	}
	again := &FileState{Dir: f.Dir}
	m, err := again.Apps(ctx)
	if err != nil || !m[appA].Running || m[appA].Hosts[0] != "a.example.com" || !m["shared-postgres"].Running {
		t.Fatalf("%v %v", m, err)
	}
	if err := again.DeleteApp(ctx, appA); err != nil {
		t.Fatal(err)
	}
	if m, _ := f.Apps(ctx); len(m) != 1 {
		t.Errorf("after delete %v", m)
	}
	if runtime.GOOS != "windows" {
		if fi, err := os.Stat(filepath.Join(f.Dir, appsFile)); err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("mode %v %v", fi.Mode(), err)
		}
	}
}
