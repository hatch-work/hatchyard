package dockerapi

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/dockerguard"
)

const (
	app   = "0123456789abcdef0123456789abcdef"
	image = "docker.io/louislam/uptime-kuma:2@sha256:1111111111111111111111111111111111111111111111111111111111111111"
)

var (
	appNet = "hy-a-" + app
	appVol = "hy-" + app + "-v-data"
)

func ptr[T any](v T) *T { return &v }

func profile() dockerguard.Profile {
	return dockerguard.Profile{Kind: dockerguard.KindApp, App: app, Network: appNet, Volumes: []string{appVol}, Images: []string{image}, User: "1000:1000"}
}

func spec() dockerguard.ContainerSpec {
	return dockerguard.ContainerSpec{
		Name: "hy-" + app, User: "1000:1000", Image: image,
		Labels: managed(app, dockerguard.LabelRole, dockerguard.RoleApp),
		HostConfig: dockerguard.HostConfig{
			NetworkMode: appNet,
			Mounts: []dockerguard.Mount{
				{Type: "volume", Source: appVol, Target: "/app/data"},
				{Type: "volume", Source: dockerguard.ProbeVolume, Target: dockerguard.ProbeTarget, ReadOnly: true},
			},
			CapDrop:     []string{"ALL"},
			SecurityOpt: []string{"no-new-privileges:true"},
			LogConfig:   &dockerguard.LogConfig{Type: "json-file", Config: map[string]string{"max-size": "10m", "max-file": "3"}},
			NanoCPUs:    5e8, Memory: 1 << 30, MemorySwap: 1 << 30, PidsLimit: ptr(int64(1024)),
		},
	}
}

// ready puts the app's network and volumes, and the probe volume, on f.
func ready(f *fakeDaemon) {
	f.addNetwork(appNet, managed(app))
	f.addVolume(appVol, managed(app))
	f.addVolume(dockerguard.ProbeVolume, managed("hatchyard", dockerguard.LabelRole, dockerguard.RoleProbe))
}

func TestFixturesDecode(t *testing.T) {
	var ct Container
	if err := json.Unmarshal(fixture(t, "container.json"), &ct); err != nil {
		t.Fatal(err)
	}
	if ct.State.Health == nil || ct.State.Health.Status != "healthy" || ct.Config.Labels[dockerguard.LabelApp] != app ||
		len(ct.NetworkSettings.Networks[appNet].Aliases) != 2 {
		t.Errorf("container fixture read as %+v", ct)
	}
	var n Network
	if err := json.Unmarshal(fixture(t, "network.json"), &n); err != nil {
		t.Fatal(err)
	}
	if n.Name != appNet || len(n.IPAM.Config) != 1 || !hasLabels(n.Labels, nil) {
		t.Errorf("network fixture read as %+v", n)
	}
	var img Image
	if err := json.Unmarshal(fixture(t, "image.json"), &img); err != nil || len(img.RepoDigests) != 1 {
		t.Errorf("image fixture read as %+v (%v)", img, err)
	}
}

func TestNew(t *testing.T) {
	for _, s := range []string{"npipe:////./pipe/docker_engine", `\\.\pipe\docker_engine`, "tcp://192.0.2.1:2375"} {
		if _, err := New(s); err == nil {
			t.Errorf("New(%q) worked", s)
		}
	}
	if _, err := New("unix:///var/run/docker.sock"); err != nil {
		t.Error(err)
	}
}

func TestUnixSocket(t *testing.T) {
	dir, err := os.MkdirTemp("", "hyd")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	sock := filepath.Join(dir, "d.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Skipf("no unix sockets here: %v", err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v"+APIVersion+"/_ping" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte("OK"))
	}), ReadHeaderTimeout: time.Second}
	go func() { _ = srv.Serve(l) }()
	defer srv.Close()
	c, err := New(sock)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Ping(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestVersion(t *testing.T) {
	f, c := newFake(t)
	v, err := c.Version(context.Background())
	if err != nil || v.APIVersion != "1.47" {
		t.Fatalf("%+v %v", v, err)
	}
	f.version = "version-old.json"
	if _, err := c.Version(context.Background()); err == nil || !strings.Contains(err.Error(), "Docker Engine 25") {
		t.Fatalf("old daemon: %v", err)
	}
}

func TestPullImage(t *testing.T) {
	f, c := newFake(t)
	var got []PullProgress
	if err := c.PullImage(context.Background(), image, func(p PullProgress) { got = append(got, p) }); err != nil {
		t.Fatal(err)
	}
	if len(got) != 7 || got[2].Current != 1048576 || got[2].Total != 29126484 {
		t.Errorf("progress %+v", got)
	}
	// The tag is dropped and the digest pulled.
	if q := f.queries[0]; !strings.Contains(q, "fromImage=docker.io%2Flouislam%2Fuptime-kuma&") || !strings.Contains(q, "tag=sha256%3A1111") {
		t.Errorf("pull query %s", q)
	}

	f2, c2 := newFake(t)
	f2.pull = "pull-error.jsonl"
	if err := c2.PullImage(context.Background(), image, nil); err == nil || !strings.Contains(err.Error(), "manifest unknown") {
		t.Errorf("error in the stream: %v", err)
	}

	f3, c3 := newFake(t)
	for _, ref := range []string{"docker.io/louislam/uptime-kuma:2", "busybox", "a/../../containers/x@sha256:1111111111111111111111111111111111111111111111111111111111111111"} {
		if err := c3.PullImage(context.Background(), ref, nil); err == nil {
			t.Errorf("pulled %q", ref)
		}
	}
	if len(f3.calls) != 0 {
		t.Errorf("an unpinned pull reached the daemon: %v", f3.calls)
	}
}

func TestPullRegistryWithPort(t *testing.T) {
	repo, digest, err := splitRef("registry.example.com:5000/team/app:1.2@sha256:1111111111111111111111111111111111111111111111111111111111111111")
	if err != nil || repo != "registry.example.com:5000/team/app" || !strings.HasPrefix(digest, "sha256:") {
		t.Fatalf("%q %q %v", repo, digest, err)
	}
	repo, _, _ = splitRef("registry.example.com:5000/team/app@sha256:1111111111111111111111111111111111111111111111111111111111111111")
	if repo != "registry.example.com:5000/team/app" {
		t.Fatal(repo)
	}
}

func TestCreateContainer(t *testing.T) {
	f, c := newFake(t)
	ready(f)
	id, err := c.CreateContainer(context.Background(), spec(), profile())
	if err != nil {
		t.Fatal(err)
	}
	if id != "hy-"+app || len(f.created) != 1 {
		t.Fatalf("id %q, created %d", id, len(f.created))
	}
	// What reached the daemon is the checked spec: Docker's field names.
	got := f.created[0]
	if got.HostConfig.NetworkMode != appNet || got.HostConfig.Memory != 1<<30 || got.HostConfig.CapDrop[0] != "ALL" {
		t.Errorf("daemon got %+v", got.HostConfig)
	}
}

// TestCreateContainerRunsTheGuard: a spec the guard refuses never reaches
// the daemon.
func TestCreateContainerRunsTheGuard(t *testing.T) {
	for name, mut := range map[string]func(*dockerguard.ContainerSpec){
		"privileged":   func(s *dockerguard.ContainerSpec) { s.HostConfig.Privileged = true },
		"host network": func(s *dockerguard.ContainerSpec) { s.HostConfig.NetworkMode = "host" },
		"docker socket": func(s *dockerguard.ContainerSpec) {
			s.HostConfig.Mounts = append(s.HostConfig.Mounts, dockerguard.Mount{Type: "bind", Source: "/var/run/docker.sock", Target: "/var/run/docker.sock"})
		},
		"by tag":    func(s *dockerguard.ContainerSpec) { s.Image = "docker.io/louislam/uptime-kuma:2" },
		"no memory": func(s *dockerguard.ContainerSpec) { s.HostConfig.Memory, s.HostConfig.MemorySwap = 0, 0 },
		"as root":   func(s *dockerguard.ContainerSpec) { s.User = "0:0" },
		"published": func(s *dockerguard.ContainerSpec) {
			s.HostConfig.PortBindings = map[string][]dockerguard.PortBinding{"3001/tcp": {{HostPort: "3001"}}}
		},
		"capabilities": func(s *dockerguard.ContainerSpec) { s.HostConfig.CapAdd = []string{"SYS_ADMIN"} },
	} {
		t.Run(name, func(t *testing.T) {
			f, c := newFake(t)
			ready(f)
			s := spec()
			mut(&s)
			_, err := c.CreateContainer(context.Background(), s, profile())
			var r *dockerguard.Refusal
			if !errors.As(err, &r) {
				t.Fatalf("not refused by the guard: %v", err)
			}
			if len(f.calls) != 0 {
				t.Fatalf("a refused spec reached the daemon: %v", f.calls)
			}
		})
	}
}

// TestCreateContainerChecksVolumesAndNetwork: the named volumes and the
// network must be this app's on the daemon too, not only by name.
func TestCreateContainerChecksVolumesAndNetwork(t *testing.T) {
	cases := map[string]func(*fakeDaemon){
		"volume of another app": func(f *fakeDaemon) { f.addVolume(appVol, managed("ffffffffffffffffffffffffffffffff")) },
		"volume not ours":       func(f *fakeDaemon) { f.addVolume(appVol, nil) },
		"volume missing":        func(f *fakeDaemon) { delete(f.volumes, appVol) },
		"probe not ours":        func(f *fakeDaemon) { f.addVolume(dockerguard.ProbeVolume, nil) },
		"network not ours":      func(f *fakeDaemon) { f.addNetwork(appNet, nil) },
	}
	for name, mut := range cases {
		t.Run(name, func(t *testing.T) {
			f, c := newFake(t)
			ready(f)
			mut(f)
			if _, err := c.CreateContainer(context.Background(), spec(), profile()); err == nil {
				t.Fatal("created")
			}
			if f.called("POST /containers/create") != 0 {
				t.Fatal("reached create")
			}
		})
	}
}

// TestOnlyCreateContainerCreates holds the package to one call site of the
// create endpoint, inside CreateContainer, after the guard.
func TestOnlyCreateContainerCreates(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	sites := 0
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		src := string(b)
		n := strings.Count(src, `"/containers/create"`)
		sites += n
		if n == 0 {
			continue
		}
		body := regexp.MustCompile(`(?s)func \(c \*Client\) CreateContainer\(.*?\n}\n`).FindString(src)
		if file != "containers.go" || !strings.Contains(body, `"/containers/create"`) {
			t.Errorf("%s calls the create endpoint outside CreateContainer", file)
		}
		guard := strings.Index(body, "dockerguard.Check(")
		call := strings.Index(body, `"/containers/create"`)
		if guard < 0 || guard > call {
			t.Error("CreateContainer does not run dockerguard.Check before the create call")
		}
	}
	if sites != 1 {
		t.Errorf("%d call sites of the create endpoint, want 1", sites)
	}
}

func TestUnmanagedContainersAreNotTouched(t *testing.T) {
	f, c := newFake(t)
	f.addContainer("someone-elses", map[string]string{"com.example": "x"}, "running")
	f.addContainer("hy-caddy", managed("hatchyard", dockerguard.LabelRole, dockerguard.RoleCaddy), "running")
	f.addContainer("hatchyard-runner-1", managed("hatchyard", dockerguard.LabelRole, "runner"), "running")
	ctx := context.Background()
	for _, id := range []string{"someone-elses", "hy-caddy", "hatchyard-runner-1"} {
		for name, op := range map[string]func() error{
			"start":   func() error { return c.StartContainer(ctx, id) },
			"stop":    func() error { return c.StopContainer(ctx, id, time.Second) },
			"restart": func() error { return c.RestartContainer(ctx, id, time.Second) },
			"rename":  func() error { return c.RenameContainer(ctx, id, "hy-x-prev") },
			"remove":  func() error { return c.RemoveContainer(ctx, id, true) },
		} {
			if err := op(); !errors.Is(err, ErrNotManaged) {
				t.Errorf("%s %s: %v", name, id, err)
			}
		}
	}
	if _, err := c.InspectContainer(ctx, "someone-elses"); !errors.Is(err, ErrNotManaged) {
		t.Errorf("inspect: %v", err)
	}
	if _, err := c.LogTail(ctx, "someone-elses", 10); !errors.Is(err, ErrNotManaged) {
		t.Errorf("logs: %v", err)
	}
	for _, call := range f.calls {
		if !strings.HasPrefix(call, "GET ") {
			t.Errorf("changed an object that is not ours: %s", call)
		}
	}
	// The runner's one-shot netguard container is its own to remove.
	f.addContainer("hy-netguard", managed("hatchyard", dockerguard.LabelRole, dockerguard.RoleNetguard), "exited")
	if err := c.RemoveContainer(ctx, "hy-netguard", true); err != nil {
		t.Errorf("remove netguard: %v", err)
	}
	if _, err := c.InspectContainer(ctx, "../../images/x"); err == nil {
		t.Error("a path in an id worked")
	}
}

func TestContainerLifecycle(t *testing.T) {
	f, c := newFake(t)
	ctx := context.Background()
	f.addContainer("hy-"+app, managed(app, dockerguard.LabelRole, dockerguard.RoleApp), "created")
	if err := c.StartContainer(ctx, "hy-"+app); err != nil {
		t.Fatal(err)
	}
	if err := c.StopContainer(ctx, "hy-"+app, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := c.RenameContainer(ctx, "hy-"+app, "hy-"+app+"-prev"); err != nil {
		t.Fatal(err)
	}
	if err := c.RenameContainer(ctx, "hy-"+app+"-prev", "caddy"); err == nil {
		t.Error("renamed to a name Hatchyard does not give")
	}
	if err := c.RemoveContainer(ctx, "hy-"+app+"-prev", false); err != nil {
		t.Fatal(err)
	}
	// Removing never takes volumes with it.
	for i, call := range f.calls {
		if strings.HasPrefix(call, "DELETE /containers/") && !strings.Contains(f.queries[i], "v=false") {
			t.Errorf("remove without v=false: %s", f.queries[i])
		}
		if strings.HasPrefix(call, "POST /containers/") && strings.HasSuffix(call, "/stop") && f.queries[i] != "t=5" {
			t.Errorf("stop query %s", f.queries[i])
		}
	}
	if _, err := c.InspectContainer(ctx, "hy-"+app+"-prev"); !errors.Is(err, ErrNotFound) {
		t.Errorf("after remove: %v", err)
	}
}

func TestListContainersChecksLabels(t *testing.T) {
	f, c := newFake(t)
	f.addContainer("hy-a", managed(app, dockerguard.LabelRole, dockerguard.RoleApp), "running")
	f.addContainer("hy-b", managed("ffffffffffffffffffffffffffffffff"), "running")
	f.addContainer("theirs", nil, "running")
	got, err := c.ListContainers(context.Background(), map[string]string{dockerguard.LabelApp: app})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != "hy-a" {
		t.Fatalf("listed %+v", got)
	}
	q := f.queries[len(f.queries)-1]
	if !strings.Contains(q, "all=1") || !strings.Contains(q, "work.hatch.managed%3D1") {
		t.Errorf("list query %s", q)
	}
	all, _ := c.ListContainers(context.Background(), nil)
	if len(all) != 2 {
		t.Errorf("listed %d managed containers, want 2", len(all))
	}
}

func TestLogTail(t *testing.T) {
	f, c := newFake(t)
	f.addContainer("hy-a", managed(app), "running")
	f.logs = append(append(frame(1, "listening on 3001\n"), frame(2, "warning: slow disk\n")...), frame(1, "ready\n")...)
	got, err := c.LogTail(context.Background(), "hy-a", 50)
	if err != nil {
		t.Fatal(err)
	}
	if got != "listening on 3001\nwarning: slow disk\nready\n" {
		t.Fatalf("logs %q", got)
	}
	if q := f.queries[len(f.queries)-1]; !strings.Contains(q, "tail=50") {
		t.Errorf("logs query %s", q)
	}
	// A frame cut short is an error, with what was read.
	f.logs = append(frame(1, "one\n"), frame(1, "two\n")[:10]...)
	if got, err := c.LogTail(context.Background(), "hy-a", 5); err == nil || got != "one\n" {
		t.Errorf("cut frame: %q %v", got, err)
	}
}

func TestDemuxLimit(t *testing.T) {
	big := strings.Repeat("x", 100)
	got, err := demux(strings.NewReader(string(frame(1, big))+string(frame(1, big))), 150)
	if err != nil || len(got) != 150 {
		t.Fatalf("%d %v", len(got), err)
	}
}

func TestWaitHealthy(t *testing.T) {
	ctx := context.Background()
	f, c := newFake(t)
	f.addContainer("hy-a", managed(app), "running")
	f.healthSeq["hy-a"] = []string{"starting", "starting", "healthy"}
	if err := c.WaitHealthy(ctx, "hy-a", 5*time.Second, time.Millisecond); err != nil {
		t.Fatal(err)
	}

	f.healthSeq["hy-a"] = []string{"starting", "unhealthy"}
	err := c.WaitHealthy(ctx, "hy-a", 5*time.Second, time.Millisecond)
	if !errors.Is(err, ErrUnhealthy) || !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("unhealthy: %v", err)
	}

	f.addContainer("hy-b", managed(app), "exited")
	if err := c.WaitHealthy(ctx, "hy-b", 5*time.Second, time.Millisecond); !errors.Is(err, ErrUnhealthy) {
		t.Fatalf("exited: %v", err)
	}

	f.addContainer("hy-c", managed(app), "running")
	f.healthSeq["hy-c"] = []string{"starting"}
	if err := c.WaitHealthy(ctx, "hy-c", 30*time.Millisecond, 5*time.Millisecond); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("never healthy: %v", err)
	}

	// No health check: running is enough.
	f.addContainer("hy-d", managed(app), "running")
	if err := c.WaitHealthy(ctx, "hy-d", time.Second, time.Millisecond); err != nil {
		t.Fatal(err)
	}
}

func TestNetworks(t *testing.T) {
	ctx := context.Background()
	f, c := newFake(t)
	if _, err := c.CreateNetwork(ctx, NetworkSpec{Name: appNet, Subnet: "10.213.0.32/27", Labels: managed(app)}); err != nil {
		t.Fatal(err)
	}
	for name, s := range map[string]NetworkSpec{
		"no labels":       {Name: "hy-x"},
		"not hy-":         {Name: "x", Labels: managed(app)},
		"public subnet":   {Name: "hy-x", Subnet: "198.51.100.0/27", Labels: managed(app)},
		"unmasked subnet": {Name: "hy-x", Subnet: "10.213.0.33/27", Labels: managed(app)},
	} {
		if _, err := c.CreateNetwork(ctx, s); err == nil {
			t.Errorf("%s: created", name)
		}
	}
	if n := f.called("POST /networks/create"); n != 1 {
		t.Errorf("%d creates reached the daemon, want 1", n)
	}

	f.addNetwork("bridge", nil)
	f.addContainer("hy-shared-postgres", managed("shared-postgres", dockerguard.LabelRole, dockerguard.RoleShared), "running")
	f.addContainer("theirs", nil, "running")
	if err := c.ConnectNetwork(ctx, appNet, "hy-shared-postgres", []string{"postgres.hatchyard-data.svc"}); err != nil {
		t.Fatal(err)
	}
	if err := c.ConnectNetwork(ctx, "bridge", "hy-shared-postgres", nil); !errors.Is(err, ErrNotManaged) {
		t.Errorf("connect to a network not ours: %v", err)
	}
	if err := c.ConnectNetwork(ctx, appNet, "theirs", nil); !errors.Is(err, ErrNotManaged) {
		t.Errorf("connect a container not ours: %v", err)
	}
	if err := c.ConnectNetwork(ctx, appNet, "hy-shared-postgres", []string{"Bad_Alias"}); err == nil {
		t.Error("connected with a bad alias")
	}
	if err := c.DisconnectNetwork(ctx, appNet, "hy-shared-postgres"); err != nil {
		t.Fatal(err)
	}
	if err := c.RemoveNetwork(ctx, "bridge"); !errors.Is(err, ErrNotManaged) {
		t.Errorf("remove bridge: %v", err)
	}
	f.addNetwork("hy-front", managed(dockerguard.AppHatchyard))
	if err := c.RemoveNetwork(ctx, "hy-front"); !errors.Is(err, ErrNotManaged) {
		t.Errorf("remove hy-front: %v", err)
	}
	got, err := c.ListNetworks(ctx, map[string]string{dockerguard.LabelApp: app})
	if err != nil || len(got) != 1 || got[0].Name != appNet {
		t.Fatalf("list %+v %v", got, err)
	}
	if err := c.RemoveNetwork(ctx, appNet); err != nil {
		t.Fatal(err)
	}
}

func TestVolumes(t *testing.T) {
	ctx := context.Background()
	f, c := newFake(t)
	if _, err := c.CreateVolume(ctx, VolumeSpec{Name: appVol, Labels: managed(app)}); err != nil {
		t.Fatal(err)
	}
	// Made again: Docker hands back the existing one.
	if _, err := c.CreateVolume(ctx, VolumeSpec{Name: appVol, Labels: managed(app)}); err != nil {
		t.Fatal(err)
	}
	f.addVolume("hy-taken", nil)
	if _, err := c.CreateVolume(ctx, VolumeSpec{Name: "hy-taken", Labels: managed(app)}); !errors.Is(err, ErrNotManaged) {
		t.Errorf("existing volume not ours: %v", err)
	}
	if _, err := c.CreateVolume(ctx, VolumeSpec{Name: "hy-x"}); err == nil {
		t.Error("created a volume without labels")
	}
	if _, err := c.CreateVolume(ctx, VolumeSpec{Name: dockerguard.ProbeVolume, Labels: managed("hatchyard", dockerguard.LabelRole, dockerguard.RoleProbe)}); err != nil {
		t.Errorf("probe volume: %v", err)
	}
	if err := c.RemoveVolume(ctx, "hy-taken"); !errors.Is(err, ErrNotManaged) {
		t.Errorf("remove a volume not ours: %v", err)
	}
	if err := c.RemoveVolume(ctx, dockerguard.ProbeVolume); !errors.Is(err, ErrNotManaged) {
		t.Errorf("remove the probe volume: %v", err)
	}
	if f.called("DELETE /volumes/hy-taken") != 0 {
		t.Error("deleted a volume that is not ours")
	}
	// The list fixture holds one of ours and one that is not.
	got, err := c.ListVolumes(ctx, map[string]string{dockerguard.LabelApp: app})
	if err != nil || len(got) != 1 || got[0].Name != appVol {
		t.Fatalf("list %+v %v", got, err)
	}
	if err := c.RemoveVolume(ctx, appVol); err != nil {
		t.Fatal(err)
	}
}

func TestErrors(t *testing.T) {
	_, c := newFake(t)
	_, err := c.InspectVolume(context.Background(), "hy-nope")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing volume: %v", err)
	}
	var ae *APIError
	if !errors.As(err, &ae) || ae.Message != "No such volume" {
		t.Errorf("api error %+v", ae)
	}
}

func TestDeadline(t *testing.T) {
	block := make(chan struct{})
	srv := newBlockingServer(t, block)
	c := newHTTP(srv.URL, srv.Client())
	c.Timeout = 50 * time.Millisecond
	start := time.Now()
	err := c.Ping(context.Background())
	close(block)
	if err == nil || time.Since(start) > 5*time.Second {
		t.Fatalf("no deadline: %v after %s", err, time.Since(start))
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("error %v is not a deadline", err)
	}
}

func TestLabelFilter(t *testing.T) {
	f, err := labelFilter(map[string]string{dockerguard.LabelApp: app})
	if err != nil {
		t.Fatal(err)
	}
	var m map[string][]string
	if err := json.Unmarshal([]byte(f), &m); err != nil || len(m["label"]) != 2 {
		t.Fatalf("%s %v", f, err)
	}
	if _, err := labelFilter(map[string]string{"a=b": "c"}); err == nil {
		t.Error("a key with = passed")
	}
}

func TestVersionAtLeast(t *testing.T) {
	for _, c := range []struct {
		have string
		ok   bool
	}{{"1.44", true}, {"1.47", true}, {"2.0", true}, {"1.43", false}, {"1", false}, {"x.y", false}} {
		if got := versionAtLeast(c.have, "1.44"); got != c.ok {
			t.Errorf("%s: %v", c.have, got)
		}
	}
}
