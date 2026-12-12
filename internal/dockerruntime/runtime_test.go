package dockerruntime

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/dockerapi"
	"github.com/hatch-work/hatchyard/internal/dockerguard"
	"github.com/hatch-work/hatchyard/internal/dockerrender"
	"github.com/hatch-work/hatchyard/internal/hyprobe"
	"github.com/hatch-work/hatchyard/internal/shareddb"
)

const (
	appA = "0123456789abcdef0123456789abcdef"
	appB = "fedcba9876543210fedcba9876543210"
)

func has(list []string, prefix string) bool {
	return slices.ContainsFunc(list, func(s string) bool { return strings.HasPrefix(s, prefix) })
}

func TestDeploy(t *testing.T) {
	ctx := context.Background()
	r, d, p, sa := newRuntime(t)
	all := shipped(t)
	plan, _ := planFor(t, all, "uptime-kuma", "status", appA, "example.com")
	if err := r.Deploy(ctx, plan); err != nil {
		t.Fatal(err)
	}
	name := "hy-" + appA
	if got := d.names(); !slices.Equal(got, []string{DefaultProxyContainer, name}) {
		t.Fatalf("containers %v", got)
	}
	// Its network is a /27 of the app range, and the proxy joined it.
	sub, _ := sa.Allocate(ctx, appA)
	if d.subnets["hy-a-"+appA] != sub.String() || !strings.HasPrefix(sub.String(), "10.") {
		t.Errorf("network range %q, allocated %v", d.subnets["hy-a-"+appA], sub)
	}
	if _, ok := d.containers[DefaultProxyContainer].networks["hy-a-"+appA]; !ok {
		t.Error("Caddy is not on the app's network")
	}
	// The volume was made and prepared for uid 1000 before the app started.
	vol := "hy-" + appA + "-v-data"
	if _, ok := d.volumes[vol]; !ok {
		t.Fatal("no volume")
	}
	if _, ok := d.volumes[dockerguard.ProbeVolume]; !ok {
		t.Error("no probe volume")
	}
	prep := slices.Index(d.ops, "start "+name+"-prepare")
	start := slices.Index(d.ops, "start "+name)
	if prep < 0 || start < prep || !slices.Contains(d.ops, "remove "+name+"-prepare") {
		t.Errorf("volume-prepare did not run first: %v", d.ops)
	}
	if len(p.routes) != 1 || p.routes[0].Host != "status.example.com" || p.routes[0].Upstream != name+":3001" || p.routes[0].App != appA {
		t.Errorf("routes %+v", p.routes)
	}
	if len(d.pulls) != 2 {
		t.Errorf("pulls %v", d.pulls)
	}

	// The same plan again changes nothing.
	d.ops = nil
	if err := r.Deploy(ctx, plan); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(d.ops, "create hy-"+appA) || has(d.ops, "stop") || has(d.ops, "rename") {
		t.Errorf("a second deploy of the same plan changed containers: %v", d.ops)
	}
	if len(d.pulls) != 2 {
		t.Errorf("held images were pulled again: %v", d.pulls)
	}

	// A change swaps the container: -prev while the new one starts, gone after.
	plan.Nodes[0].Env = append(plan.Nodes[0].Env, plan.Nodes[0].Env[0])
	plan.Nodes[0].Env[len(plan.Nodes[0].Env)-1].Name = "EXTRA"
	d.ops = nil
	if err := r.Deploy(ctx, plan); err != nil {
		t.Fatal(err)
	}
	want := []string{"stop " + name, "rename " + name + " " + name + "-prev", "create " + name, "start " + name, "remove " + name + "-prev"}
	var got []string
	for _, o := range d.ops {
		if strings.HasPrefix(o, "stop ") || strings.HasPrefix(o, "rename ") || o == "create "+name || o == "start "+name || o == "remove "+name+"-prev" {
			got = append(got, o)
		}
	}
	if !slices.Equal(got, want) {
		t.Errorf("swap %v, want %v", got, want)
	}
	if names := d.names(); !slices.Equal(names, []string{DefaultProxyContainer, name}) {
		t.Errorf("after the swap: %v", names)
	}
	st, err := r.Status(ctx, appA)
	if err != nil || st.State != "running" || len(st.Containers) != 1 || st.Containers[0].Health != "healthy" {
		t.Errorf("status %+v %v", st, err)
	}
}

// TestDeployAllowList: an app only listed networks may reach gets routes
// that carry its list, a locked app with none gets routes that reach
// nobody, and opening it again clears them.
func TestDeployAllowList(t *testing.T) {
	ctx := context.Background()
	r, _, p, _ := newRuntime(t)
	plan, _ := planFor(t, shipped(t), "uptime-kuma", "status", appA, "example.com")
	plan.Restricted, plan.Allow = true, []string{"192.0.2.0/24"}
	// Docker's networks: the default bridge (inside 172.16.0.0/12 already),
	// hy-front from Docker's 192.168 pool, and one IPv6 range.
	r.NetworkRanges = func(context.Context) ([]string, error) {
		return []string{"172.17.0.0/16", "192.168.16.0/20", "fd00:1::/64"}, nil
	}
	if err := r.Deploy(ctx, plan); err != nil {
		t.Fatal(err)
	}
	if len(p.routes) != 1 || !p.routes[0].Restricted || !slices.Equal(p.routes[0].Allow, plan.Allow) {
		t.Fatalf("routes %+v", p.routes)
	}
	// The server's own ranges are refused first, one of each.
	wantRefuse := []string{"10.200.0.0/13", "10.208.0.0/12", "10.224.0.0/12", "10.240.0.0/13", "10.248.0.0/15", "10.250.0.0/16",
		"127.0.0.0/8", "172.16.0.0/12", "192.168.16.0/20", "::1/128", "fc00::/7"}
	if !slices.Equal(p.routes[0].Refuse, wantRefuse) {
		t.Errorf("refused %v, want %v", p.routes[0].Refuse, wantRefuse)
	}
	// A list that names one of them fails the deploy in plain words.
	plan.Allow = []string{"192.168.16.0/24"}
	if err := r.Deploy(ctx, plan); err == nil || !strings.Contains(err.Error(), "a range inside this server") {
		t.Errorf("overlap: %v", err)
	}
	plan.Allow = []string{"192.0.2.0/24"}
	plan.Allow = nil
	if err := r.Deploy(ctx, plan); err != nil {
		t.Fatal(err)
	}
	if len(p.routes) != 1 || !p.routes[0].Restricted || len(p.routes[0].Allow) != 0 {
		t.Fatalf("locked routes %+v", p.routes)
	}
	plan.Restricted = false
	if err := r.Deploy(ctx, plan); err != nil {
		t.Fatal(err)
	}
	if len(p.routes) != 1 || p.routes[0].Restricted {
		t.Fatalf("open routes %+v", p.routes)
	}
}

func TestDeployRollsBack(t *testing.T) {
	ctx := context.Background()
	r, d, p, _ := newRuntime(t)
	plan, _ := planFor(t, shipped(t), "uptime-kuma", "status", appA, "example.com")
	if err := r.Deploy(ctx, plan); err != nil {
		t.Fatal(err)
	}
	oldID := d.containers["hy-"+appA].id

	// A new image that never gets healthy.
	bad := strings.Replace(plan.Nodes[0].Image, "@sha256:", "@sha256:f", 1)
	bad = bad[:len(bad)-1]
	plan.Nodes[0].Image = bad
	d.unhealthy[bad] = true
	err := r.Deploy(ctx, plan)
	if err == nil || !strings.Contains(err.Error(), "did not start") || !strings.Contains(err.Error(), "previous version is running again") || !strings.Contains(err.Error(), "listening") {
		t.Fatalf("deploy of an unhealthy image: %v", err)
	}
	c := d.containers["hy-"+appA]
	if c == nil || c.id != oldID || c.state != "running" {
		t.Fatalf("the old container is not back: %+v", c)
	}
	if names := d.names(); len(names) != 2 {
		t.Errorf("left behind: %v", names)
	}
	if len(p.routes) != 1 {
		t.Errorf("routes %v", p.routes)
	}

	// A route Caddy refuses rolls the containers back too.
	delete(d.unhealthy, bad)
	p.fail = true
	if err := r.Deploy(ctx, plan); err == nil {
		t.Fatal("deployed without its route")
	}
	if c := d.containers["hy-"+appA]; c == nil || c.id != oldID || c.state != "running" {
		t.Fatalf("the old container is not back after a route failure: %+v", c)
	}
}

func TestDeploySecretsStayOutOfErrors(t *testing.T) {
	ctx := context.Background()
	r, d, _, _ := newRuntime(t)
	plan, _ := planFor(t, shipped(t), "umami", "stats", appA, "example.com")
	d.unhealthy[plan.Nodes[len(plan.Nodes)-1].Image] = true
	d.containers["hy-shared-postgres"] = &fakeCtr{id: strings.Repeat("d", 64), name: "hy-shared-postgres", state: "running", networks: map[string][]string{}}
	d.containers["hy-shared-postgres"].spec.Labels = map[string]string{dockerguard.LabelManaged: "1", dockerguard.LabelApp: "shared-postgres", dockerguard.LabelRole: dockerguard.RoleShared}
	err := r.Deploy(ctx, plan)
	if err == nil {
		t.Fatal("deployed an unhealthy app")
	}
	for _, e := range plan.Nodes[len(plan.Nodes)-1].Env {
		if e.Secret && strings.Contains(err.Error(), e.Value) {
			t.Errorf("the error shows the secret %s", e.Name)
		}
	}
	if !strings.Contains(err.Error(), "[hidden]") {
		t.Errorf("nothing hidden in %v", err)
	}
}

func TestImageVolumes(t *testing.T) {
	ctx := context.Background()
	r, d, _, _ := newRuntime(t)
	plan, _ := planFor(t, shipped(t), "uptime-kuma", "status", appA, "example.com")
	img := plan.Nodes[0].Image
	// /app/data is the recipe's; /var/cache/x is not.
	d.registry[img] = dockerapi.Image{ID: "sha256:x"}
	im := d.registry[img]
	im.Config.Volumes = map[string]struct{}{"/app/data": {}, "/var/cache/x/": {}}
	d.registry[img] = im
	if err := r.Deploy(ctx, plan); err != nil {
		t.Fatal(err)
	}
	spec := d.containers["hy-"+appA].spec
	if o := spec.HostConfig.Tmpfs["/var/cache/x"]; !strings.Contains(o, "size=") || !strings.Contains(o, "nosuid") {
		t.Errorf("the image's own volume is not a capped tmpfs: %v", spec.HostConfig.Tmpfs)
	}
	if _, ok := spec.HostConfig.Tmpfs["/app/data"]; ok {
		t.Error("the recipe's volume was covered by a tmpfs")
	}

	// A VOLUME inside the recipe's volume is refused.
	r2, d2, _, _ := newRuntime(t)
	im.Config.Volumes = map[string]struct{}{"/app/data/db": {}}
	d2.registry[img] = im
	if err := r2.Deploy(ctx, plan); err == nil || !strings.Contains(err.Error(), "inside its recipe's volume") {
		t.Errorf("nested VOLUME: %v", err)
	}
	if len(d2.created) != 0 {
		t.Error("a container was made")
	}
}

func TestPrepareFails(t *testing.T) {
	r, d, _, _ := newRuntime(t)
	d.prepareExit = 1
	plan, _ := planFor(t, shipped(t), "uptime-kuma", "status", appA, "example.com")
	if err := r.Deploy(context.Background(), plan); err == nil || !strings.Contains(err.Error(), "preparing the volumes") {
		t.Fatalf("%v", err)
	}
	if d.containers["hy-"+appA] != nil || d.containers["hy-"+appA+"-prepare"] != nil {
		t.Errorf("left %v", d.names())
	}
}

func TestSharedAndRemove(t *testing.T) {
	ctx := context.Background()
	r, d, p, sa := newRuntime(t)
	all := shipped(t)
	admin := shareddb.Admin{Password: strings.Repeat("A", 32), Key: "key"}
	res, err := shareddb.Postgres.Resolve(all["postgres"], admin, "example.com")
	if err != nil {
		t.Fatal(err)
	}
	if err := r.EnsureShared(ctx, shareddb.Postgres, res); err != nil {
		t.Fatal(err)
	}
	if !d.networks["hy-shared-postgres"].Internal {
		t.Error("the shared instance's home network has a way out")
	}
	plan, pl := planFor(t, all, "umami", "stats", appA, "example.com")
	sql, err := shareddb.Postgres.ProvisionSQL(pl.dbs["postgres"])
	if err != nil {
		t.Fatal(err)
	}
	if err := r.SharedSQL(ctx, "postgres", sql); err != nil {
		t.Fatal(err)
	}
	if last := d.execs[len(d.execs)-1]; last[0] != "hy-shared-postgres" || !slices.Equal(last[1:], shareddb.Postgres.ExecCommand()) || d.execIn[len(d.execIn)-1] != sql {
		t.Errorf("exec %q", last)
	}
	if err := r.Deploy(ctx, plan); err != nil {
		t.Fatal(err)
	}
	if a := d.containers["hy-shared-postgres"].networks["hy-a-"+appA]; !slices.Equal(a, []string{"postgres.hatchyard-data.svc"}) {
		t.Errorf("the shared instance's aliases on the app's network: %v", a)
	}

	// A refused statement is an error without the password in it.
	pw := pl.dbs["postgres"].Password
	if err := r.SharedSQL(ctx, "postgres", "FAIL ALTER ROLE x PASSWORD '"+pw+"';"); err == nil || strings.Contains(err.Error(), pw) {
		t.Errorf("failed SQL: %v", err)
	}
	if err := r.SharedSQL(ctx, "redis", "SELECT 1"); err == nil {
		t.Error("SQL on an instance that does not exist")
	}

	// Replacing the shared instance keeps it on its consumers' networks.
	res.Env = append(res.Env, res.Env[0])
	res.Env[len(res.Env)-1].Name = "EXTRA"
	if err := r.EnsureShared(ctx, shareddb.Postgres, res); err != nil {
		t.Fatal(err)
	}
	if _, ok := d.containers["hy-shared-postgres"].networks["hy-a-"+appA]; !ok {
		t.Error("the new shared instance is not on the app's network")
	}

	// Remove, keeping data.
	if _, err := sa.Allocate(ctx, appA); err != nil {
		t.Fatal(err)
	}
	rm, err := r.Remove(ctx, appA, false)
	if err != nil {
		t.Fatal(err)
	}
	if d.containers["hy-"+appA] != nil || d.networks["hy-a-"+appA] != nil || len(p.routes) != 0 {
		t.Errorf("left: %v %v %v", d.names(), d.networks["hy-a-"+appA], p.routes)
	}
	if d.containers["hy-shared-postgres"] == nil || d.containers[DefaultProxyContainer] == nil {
		t.Error("the shared instance or Caddy went with the app")
	}
	st, _ := r.Status(ctx, appA)
	if st.State != "missing" {
		t.Errorf("status after remove %+v", st)
	}
	_ = rm
	// umami keeps no volume of its own; give it one to see kept data.
	d.volumes["hy-"+appB+"-v-data"] = dockerapi.Volume{Name: "hy-" + appB + "-v-data", Labels: map[string]string{dockerguard.LabelManaged: "1", dockerguard.LabelApp: appB}}
	rm, err = r.Remove(ctx, appB, false)
	if err != nil || !slices.Equal(rm.Kept, []string{"hy-" + appB + "-v-data"}) {
		t.Errorf("kept %v %v", rm.Kept, err)
	}
	if _, err := r.Remove(ctx, appB, true); err != nil {
		t.Fatal(err)
	}
	if _, ok := d.volumes["hy-"+appB+"-v-data"]; ok {
		t.Error("purge kept the volume")
	}

	if _, err := r.RemoveShared(ctx, "postgres", true); err != nil {
		t.Fatal(err)
	}
	if d.containers["hy-shared-postgres"] != nil || d.networks["hy-shared-postgres"] != nil {
		t.Error("the shared instance is still there")
	}
	if _, ok := d.volumes["hy-shared-postgres-data"]; ok {
		t.Error("the shared instance's data is still there after a purge")
	}
}

func TestRemoveKeepsDataThenPurges(t *testing.T) {
	ctx := context.Background()
	r, d, _, sa := newRuntime(t)
	plan, _ := planFor(t, shipped(t), "uptime-kuma", "status", appA, "example.com")
	if err := r.Deploy(ctx, plan); err != nil {
		t.Fatal(err)
	}
	rm, err := r.Remove(ctx, appA, false)
	if err != nil || !slices.Equal(rm.Kept, []string{"hy-" + appA + "-v-data"}) {
		t.Fatalf("%+v %v", rm, err)
	}
	subs, _ := sa.Subnets(ctx)
	if len(subs) != 0 {
		t.Errorf("the network's range was not given back: %v", subs)
	}
	// Installing again uses the kept data.
	if err := r.Deploy(ctx, plan); err != nil {
		t.Fatal(err)
	}
	if has(d.ops, "create volume hy-"+appA+"-v-data") && strings.Count(strings.Join(d.ops, "\n"), "create volume hy-"+appA+"-v-data") > 1 {
		t.Error("the kept volume was made again")
	}
	if _, err := r.Remove(ctx, appA, true); err != nil {
		t.Fatal(err)
	}
	if _, ok := d.volumes["hy-"+appA+"-v-data"]; ok {
		t.Error("purge kept the data")
	}
	if _, ok := d.volumes[dockerguard.ProbeVolume]; !ok {
		t.Error("the probe volume went with an app")
	}
	if _, err := r.Remove(ctx, "../x", false); err == nil {
		t.Error("removed a bad id")
	}
}

// TestAppCall: a setup step goes through hy-probe call with the request
// as JSON on stdin, and its answer is read back whatever its status.
func TestAppCall(t *testing.T) {
	ctx := context.Background()
	r, d, _, _ := newRuntime(t)
	plan, _ := planFor(t, shipped(t), "uptime-kuma", "status", appA, "example.com")
	if err := r.Deploy(ctx, plan); err != nil {
		t.Fatal(err)
	}
	a, err := r.AppCall(ctx, appA, 3001, "/api/setup", hyprobe.Call{Method: "POST", Body: []byte(`{"u":"a"}`)}, 1<<20)
	if err != nil || a.Status != 201 || !strings.Contains(string(a.Body), `"method":"POST"`) {
		t.Fatalf("%+v %v", a, err)
	}
	last := d.execs[len(d.execs)-1]
	if !slices.Equal(last, []string{"hy-" + appA, dockerguard.ProbeBinary, "call", "http://127.0.0.1:3001/api/setup"}) {
		t.Errorf("exec %v", last)
	}
	if _, err := r.AppCall(ctx, appA, 3001, "/../x", hyprobe.Call{Method: "GET"}, 0); err == nil {
		t.Error("a path with .. was sent")
	}
}

func TestAppRequestLogsControl(t *testing.T) {
	ctx := context.Background()
	r, d, _, _ := newRuntime(t)
	plan, _ := planFor(t, shipped(t), "uptime-kuma", "status", appA, "example.com")
	if err := r.Deploy(ctx, plan); err != nil {
		t.Fatal(err)
	}
	ans, ok, err := r.AppRequest(ctx, appA, 3001, "/api/status")
	if err != nil || !ok || ans != "200 OK\nhello" {
		t.Fatalf("%q %v %v", ans, ok, err)
	}
	last := d.execs[len(d.execs)-1]
	if !slices.Equal(last, []string{"hy-" + appA, dockerguard.ProbeBinary, "request", "http://127.0.0.1:3001/api/status"}) {
		t.Errorf("exec %q", last)
	}
	if _, _, err := r.AppRequest(ctx, appA, 3001, "/a b"); err == nil {
		t.Error("a bad path was requested")
	}
	logs, err := r.Logs(ctx, appA, 10)
	if err != nil || !strings.Contains(logs, "listening") {
		t.Errorf("%q %v", logs, err)
	}
	if err := r.Control(ctx, appA, Stop); err != nil {
		t.Fatal(err)
	}
	if st, _ := r.Status(ctx, appA); st.State != "stopped" {
		t.Errorf("after stop %+v", st)
	}
	if err := r.Control(ctx, appA, Start); err != nil {
		t.Fatal(err)
	}
	if err := r.Control(ctx, appA, "kill"); err == nil {
		t.Error("an unknown op ran")
	}
}

func TestFillProbe(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(t.TempDir(), "hy-probe")
	if err := os.WriteFile(src, []byte("v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := FillProbe(dir, src); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "hy-probe")); string(b) != "v1" {
		t.Errorf("%q", b)
	}
	_ = os.WriteFile(src, []byte("v2"), 0o755)
	if err := FillProbe(dir, src); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "hy-probe")); string(b) != "v2" {
		t.Errorf("%q", b)
	}
	if _, err := os.Stat(filepath.Join(dir, ".hy-probe.new")); err == nil {
		t.Error("the temporary file is left")
	}
}

// TestEveryRecipeDeploys runs every catalog recipe through a deploy on
// the fake daemon: each spec, after the runtime's changes, passes the
// guard.
func TestEveryRecipeDeploys(t *testing.T) {
	all := shipped(t)
	for name, rec := range all {
		if rec.Name == "postgres" || rec.Name == "mysql" {
			continue
		}
		t.Run(name, func(t *testing.T) {
			r, d, _, _ := newRuntime(t)
			for _, in := range shareddb.Instances {
				c := &fakeCtr{id: strings.Repeat("e", 63) + in.Name[:1], name: "hy-shared-" + in.Name, state: "running", networks: map[string][]string{}}
				c.spec.Labels = map[string]string{dockerguard.LabelManaged: "1", dockerguard.LabelApp: dockerrender.SharedApp(in.Name), dockerguard.LabelRole: dockerguard.RoleShared}
				d.containers[c.name] = c
			}
			plan, _ := planFor(t, all, name, name, appA, "example.com")
			if err := r.Deploy(context.Background(), plan); err != nil {
				t.Fatal(err)
			}
		})
	}
}
