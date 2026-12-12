//go:build dockerlive

package dockerruntime

// A run of the Docker runtime against a real daemon, on a throwaway Linux
// box (section 6.4 of the spec):
//
//	go test -c -tags dockerlive -o dockerlive.test ./internal/dockerruntime
//	HY_LIVE_OWN_IMAGE=127.0.0.1:5000/hatchyard-docker@sha256:... \
//	HY_LIVE_PROBE=/root/hy-probe ./dockerlive.test -test.run Live -test.v -test.timeout 40m
//
// It runs as root with the docker CLI at hand, and needs Hatchyard's own
// image pinned by digest (built from deploy/docker/Dockerfile and pushed
// to a registry on 127.0.0.1) and the hy-probe program. It starts Caddy
// with compose.yaml's own Caddyfile in local mode (127.0.0.1:8080 only),
// deploys Uptime Kuma and Umami (on the shared PostgreSQL), checks their
// health, routes and isolation before and after the egress rules, removes
// one keeping its data, installs it again on that data, and purges
// everything. Nothing is published but Caddy's loopback port.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/hatch-work/hatchyard/deploy/docker"
	"github.com/hatch-work/hatchyard/internal/caddyadmin"
	"github.com/hatch-work/hatchyard/internal/dockerapi"
	"github.com/hatch-work/hatchyard/internal/dockerguard"
	"github.com/hatch-work/hatchyard/internal/netguard"
	"github.com/hatch-work/hatchyard/internal/shareddb"
	"github.com/hatch-work/hatchyard/internal/subnets"
)

const (
	liveCaddyDir   = "/run/hy-live-caddy"
	liveCaddyImage = "docker.io/library/caddy:2"
	liveProbeImage = "docker.io/library/busybox:1.37"
	// liveDomain is the box's domain. recipes.Resolve refuses a one-label
	// domain such as localhost (open for local mode, spec section 11), so
	// the run uses a reserved name; requests reach Caddy on 127.0.0.1 with
	// the app's Host.
	liveDomain = "example.test"
)

func sh(t *testing.T, name string, args ...string) (string, error) {
	t.Helper()
	out, err := exec.Command(name, args...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func mustSh(t *testing.T, name string, args ...string) string {
	t.Helper()
	out, err := sh(t, name, args...)
	if err != nil {
		t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, out)
	}
	return out
}

func randomID(t *testing.T) string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

// result logs one check as PASS or FAIL, and fails the test on FAIL.
func result(t *testing.T, name string, ok bool, detail string) {
	t.Helper()
	word := "PASS"
	if !ok {
		word = "FAIL"
		t.Errorf("CHECK %s: %s %s", name, word, detail)
		return
	}
	t.Logf("CHECK %s: %s %s", name, word, detail)
}

// composeCaddy is the Caddyfile inside compose.yaml, as Caddy reads it
// once compose has turned $$ into $, and Caddy's environment in local mode
// (every ${VAR:-default} at its default) as docker run -e arguments.
func composeCaddy(t *testing.T) (caddyfile string, env []string) {
	var c struct {
		Services map[string]struct {
			Environment map[string]string `yaml:"environment"`
		} `yaml:"services"`
		Configs map[string]struct {
			Content string `yaml:"content"`
		} `yaml:"configs"`
	}
	if err := yaml.Unmarshal(docker.Compose, &c); err != nil {
		t.Fatal(err)
	}
	for k, v := range c.Services["caddy"].Environment {
		if i := strings.Index(v, ":-"); strings.HasPrefix(v, "${") && i > 0 {
			v = strings.TrimSuffix(v[i+2:], "}")
		}
		env = append(env, "-e", k+"="+v)
	}
	return strings.ReplaceAll(c.Configs["caddyfile"].Content, "$$", "$"), env
}

// startCaddy starts Caddy as compose.yaml does in local mode: on hy-front,
// 127.0.0.1:8080 only, its admin API on a socket in a folder the test
// reads.
func startCaddy(t *testing.T) {
	_, _ = sh(t, "docker", "rm", "-f", DefaultProxyContainer)
	_, _ = sh(t, "docker", "network", "rm", "hy-front")
	mustSh(t, "docker", "network", "create", "--label", "work.hatch.managed=1", "--label", "work.hatch.app=hatchyard", "--label", "work.hatch.role=network", "hy-front")
	if err := os.MkdirAll(liveCaddyDir, 0o750); err != nil {
		t.Fatal(err)
	}
	cf := filepath.Join(liveCaddyDir, "Caddyfile")
	content, env := composeCaddy(t)
	if err := os.WriteFile(cf, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(filepath.Join(liveCaddyDir, "admin.sock"))
	args := []string{"run", "-d", "--name", DefaultProxyContainer,
		"--label", "work.hatch.managed=1", "--label", "work.hatch.app=hatchyard", "--label", "work.hatch.role=caddy",
		"--network", "hy-front", "-p", "127.0.0.1:8080:8080"}
	args = append(args, env...)
	args = append(args, "-v", liveCaddyDir+":/run/caddy", "-v", cf+":/etc/caddy/Caddyfile:ro",
		"--cap-drop", "ALL", "--cap-add", "NET_BIND_SERVICE", "--security-opt", "no-new-privileges:true",
		liveCaddyImage, "caddy", "run", "--config", "/etc/caddy/Caddyfile", "--adapter", "caddyfile")
	out, err := sh(t, "docker", args...)
	result(t, "caddy starts with compose.yaml's Caddyfile (local mode)", err == nil, out)
	if err != nil {
		t.FailNow()
	}
	for i := 0; i < 30; i++ {
		if _, err := os.Stat(filepath.Join(liveCaddyDir, "admin.sock")); err == nil {
			return
		}
		time.Sleep(time.Second)
	}
	logs, _ := sh(t, "docker", "logs", "--tail", "30", DefaultProxyContainer)
	t.Fatalf("Caddy's admin socket did not appear:\n%s", logs)
}

// viaCaddy is one GET through Caddy's loopback port with host as Host.
func viaCaddy(host, path string) (int, string, error) {
	req, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:8080"+path, nil)
	req.Host = host
	c := &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := c.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return resp.StatusCode, string(b), nil
}

// fromNetwork runs a throwaway busybox on network and reports whether it
// reached addr:port over TCP.
func fromNetwork(t *testing.T, network, addr string, port int) bool {
	_, err := sh(t, "docker", "run", "--rm", "--network", network, liveProbeImage, "nc", "-z", "-w", "4", addr, fmt.Sprint(port))
	return err == nil
}

// fromNetworkHTTP runs a throwaway busybox on network and reports whether
// a GET of u got an answer.
func fromNetworkHTTP(t *testing.T, network, u string) bool {
	_, err := sh(t, "docker", "run", "--rm", "--network", network, liveProbeImage, "wget", "-q", "-T", "5", "-O", "/dev/null", u)
	return err == nil
}

func containerIP(t *testing.T, container, network string) string {
	return mustSh(t, "docker", "inspect", "-f", "{{(index .NetworkSettings.Networks \""+network+"\").IPAddress}}", container)
}

func hostIP(t *testing.T) string {
	f := strings.Fields(mustSh(t, "ip", "-4", "route", "get", "1.1.1.1"))
	for i, w := range f {
		if w == "src" && i+1 < len(f) {
			return f[i+1]
		}
	}
	t.Fatal("no source address")
	return ""
}

func TestLive(t *testing.T) {
	ownImage := os.Getenv("HY_LIVE_OWN_IMAGE")
	probe := os.Getenv("HY_LIVE_PROBE")
	if ownImage == "" || probe == "" {
		t.Skip("set HY_LIVE_OWN_IMAGE and HY_LIVE_PROBE")
	}
	ctx := context.Background()
	client, err := dockerapi.New("")
	if err != nil {
		t.Fatal(err)
	}
	v, err := client.Version(ctx)
	result(t, "docker engine 25 or newer", err == nil, fmt.Sprintf("engine %s api %s", v.Version, v.APIVersion))
	if err != nil {
		t.FailNow()
	}
	mustSh(t, "docker", "pull", "-q", liveCaddyImage)
	mustSh(t, "docker", "pull", "-q", liveProbeImage)
	startCaddy(t)

	alloc := &subnets.Allocator{Store: &subnets.MemoryStore{}, InUse: func(ctx context.Context) ([]netip.Prefix, error) {
		nets, err := client.NetworkSubnets(ctx)
		if err != nil {
			return nil, err
		}
		f, err := os.Open("/proc/net/route")
		if err != nil {
			return nil, err
		}
		defer f.Close()
		routes, err := subnets.ParseProcRoute(f)
		return append(subnets.ParsePrefixes(nets), routes...), err
	}}
	proxy := caddyadmin.New(filepath.Join(liveCaddyDir, "admin.sock"))
	rt := &Runtime{
		Docker: client, Proxy: proxy, Subnets: alloc, OwnImage: ownImage,
		ProxyAliases: []string{"console.localhost", "yard.localhost"}, Poll: 2 * time.Second,
		Logf: t.Logf,
	}
	appA, appB := randomID(t), randomID(t)
	// The egress rules are written from Hatchyard's own image, on the
	// host's network with NET_ADMIN only, as the runner's one-shot does.
	var rng netip.Prefix
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = rt.Remove(bg, appA, true)
		_, _ = rt.Remove(bg, appB, true)
		_, _ = rt.RemoveShared(bg, "postgres", true)
		if rng.IsValid() {
			_, _ = sh(t, "docker", "run", "--rm", "--network", "host", "--cap-drop", "ALL", "--cap-add", "NET_ADMIN", ownImage, "netguard", "remove", "--range", rng.String())
		}
		_, _ = sh(t, "docker", "rm", "-f", DefaultProxyContainer)
		_, _ = sh(t, "docker", "network", "rm", "hy-front")
		_, _ = sh(t, "docker", "volume", "rm", dockerguard.ProbeVolume)
	})

	// The probe volume, filled as the runner fills it.
	if err := rt.EnsureProbe(ctx); err != nil {
		t.Fatal(err)
	}
	pv, err := client.InspectVolume(ctx, dockerguard.ProbeVolume)
	if err != nil {
		t.Fatal(err)
	}
	if err := FillProbe(pv.Mountpoint, probe); err != nil {
		t.Fatal(err)
	}

	all := shipped(t)
	// The shared PostgreSQL.
	pw := randomID(t)
	res, err := shareddb.Postgres.Resolve(all["postgres"], shareddb.Admin{Password: pw, Key: randomID(t)[:16]}, liveDomain)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	err = rt.EnsureShared(ctx, shareddb.Postgres, res)
	result(t, "shared postgres healthy", err == nil, fmt.Sprintf("%v (%s)", err, time.Since(start).Round(time.Second)))
	if err != nil {
		t.FailNow()
	}

	// App A: Uptime Kuma, a volume and a non-root user (volume-prepare).
	planA, _ := planFor(t, all, "uptime-kuma", "status", appA, liveDomain)
	start = time.Now()
	err = rt.Deploy(ctx, planA)
	result(t, "uptime-kuma deploys healthy", err == nil, fmt.Sprintf("%v (%s)", err, time.Since(start).Round(time.Second)))
	if err != nil {
		t.FailNow()
	}

	// App B: Umami on the shared PostgreSQL.
	planB, plB := planFor(t, all, "umami", "stats", appB, liveDomain)
	sql, err := shareddb.Postgres.ProvisionSQL(plB.dbs["postgres"])
	if err != nil {
		t.Fatal(err)
	}
	err = rt.SharedSQL(ctx, "postgres", sql)
	result(t, "umami's database made on the shared postgres (exec)", err == nil, fmt.Sprint(err))
	start = time.Now()
	err = rt.Deploy(ctx, planB)
	result(t, "umami deploys healthy (reaches postgres.hatchyard-data.svc)", err == nil, fmt.Sprintf("%v (%s)", err, time.Since(start).Round(time.Second)))
	if err != nil {
		t.FailNow()
	}

	// Status, routes and answers through Caddy.
	for _, a := range []string{appA, appB} {
		st, err := rt.Status(ctx, a)
		result(t, "status running "+a[:6], err == nil && st.State == "running", fmt.Sprintf("%+v %v", st, err))
	}
	routes, err := proxy.Routes(ctx)
	hosts := []string{}
	for _, r := range routes {
		hosts = append(hosts, r.Host)
	}
	slices.Sort(hosts)
	result(t, "caddy routes", err == nil && slices.Equal(hosts, []string{"stats.example.test", "status.example.test"}), fmt.Sprint(hosts, err))
	code, _, err := viaCaddy("status.example.test", "/")
	result(t, "uptime-kuma answers through caddy", err == nil && code >= 200 && code < 400, fmt.Sprint(code, err))
	code, body, err := viaCaddy("stats.example.test", "/api/heartbeat")
	result(t, "umami answers through caddy", err == nil && code == 200, fmt.Sprintf("%d %.60q %v", code, body, err))
	code, body, err = viaCaddy("nothing.example.test", "/")
	result(t, "an unknown host gets no app", err == nil && code != http.StatusFound && body == "", fmt.Sprint(code, err))
	ans, ok, err := rt.AppRequest(ctx, appA, 3001, "/")
	first, _, _ := strings.Cut(ans, "\n")
	result(t, "hy-probe request inside the app (exec)", err == nil && ok, fmt.Sprint(first, err))
	_, _, err = client.ExecAllowed(ctx, "hy-"+appA, []string{"sh", "-c", "id"}, nil, nil)
	result(t, "a shell exec is refused by the client", err != nil, "")

	// Isolation, before and after the egress rules.
	netA, netB := "hy-a-"+appA, "hy-a-"+appB
	ipA := containerIP(t, "hy-"+appA, netA)
	ipB := containerIP(t, "hy-"+appB, netB)
	host := hostIP(t)
	metaBefore := fromNetworkHTTP(t, netA, "http://169.254.169.254/metadata/v1/id")
	t.Logf("before the egress rules: metadata reachable from an app network = %v", metaBefore)
	sshBefore := fromNetwork(t, netA, host, 22)
	t.Logf("before the egress rules: host SSH reachable from an app network = %v", sshBefore)
	result(t, "app A cannot reach app B (docker isolation)", !fromNetwork(t, netA, ipB, 3000), "")

	rng, err = alloc.Range(ctx)
	if err != nil {
		t.Fatal(err)
	}
	subs, _ := alloc.Subnets(ctx)
	netguardRun := func(op string) (string, error) {
		args := []string{"run", "--rm", "--network", "host", "--cap-drop", "ALL", "--cap-add", "NET_ADMIN", ownImage, "netguard", op, "--range", rng.String()}
		for _, s := range subs {
			args = append(args, "--subnet", s.String())
		}
		return sh(t, "docker", args...)
	}
	out, err := netguardRun("apply")
	result(t, "netguard apply from hatchyard's image (host network, NET_ADMIN only)", err == nil, out)
	out, err = netguardRun("check")
	result(t, "netguard check matches iptables -S", err == nil, out)
	again, err := netguardRun("apply")
	jumps := mustSh(t, "iptables", "-S", netguard.DockerChain)
	result(t, "netguard apply twice adds one jump", err == nil && strings.Count(jumps, "-j "+netguard.EgressChain) == 1, again)

	result(t, "metadata address blocked", !fromNetworkHTTP(t, netA, "http://169.254.169.254/metadata/v1/id"), fmt.Sprintf("(reachable before: %v)", metaBefore))
	result(t, "host SSH port blocked", !fromNetwork(t, netA, host, 22), fmt.Sprintf("(reachable before: %v)", sshBefore))
	result(t, "app A still cannot reach app B", !fromNetwork(t, netA, ipB, 3000), "")
	result(t, "app B cannot reach app A (not through the shared database either)", !fromNetwork(t, netB, ipA, 3001), "")
	result(t, "same network still works (A's network to uptime-kuma)", fromNetwork(t, netA, ipA, 3001), "")
	result(t, "B's network reaches the shared postgres by its alias", fromNetwork(t, netB, shareddb.Postgres.Host(), 5432), "")
	result(t, "the internet is reachable", fromNetworkHTTP(t, netA, "http://example.com/"), "")
	st, err := rt.Status(ctx, appB)
	result(t, "umami still healthy behind the rules", err == nil && st.State == "running", fmt.Sprint(st.State, err))

	// A changed app is swapped with -prev and comes back healthy.
	planA.Nodes[len(planA.Nodes)-1].Env = append(planA.Nodes[len(planA.Nodes)-1].Env, planA.Nodes[len(planA.Nodes)-1].Env[0])
	planA.Nodes[len(planA.Nodes)-1].Env[len(planA.Nodes[len(planA.Nodes)-1].Env)-1].Name = "HY_LIVE_CHANGE"
	err = rt.Deploy(ctx, planA)
	_, prevErr := client.InspectContainer(ctx, "hy-"+appA+"-prev")
	result(t, "a changed app is replaced and -prev removed", err == nil && prevErr != nil, fmt.Sprint(err))

	// Remove A keeping its data, install it again on that data, purge.
	rm, err := rt.Remove(ctx, appA, false)
	_, netErr := client.InspectNetwork(ctx, netA)
	result(t, "remove keeps data", err == nil && slices.Equal(rm.Kept, []string{"hy-" + appA + "-v-data"}) && netErr != nil, fmt.Sprint(rm.Kept, err))
	code, body, _ = viaCaddy("status.example.test", "/")
	result(t, "a removed app's route is gone", code != http.StatusFound && body == "", fmt.Sprint(code))
	err = rt.Deploy(ctx, planA)
	result(t, "install again on the kept data", err == nil, fmt.Sprint(err))
	_, err = rt.Remove(ctx, appA, true)
	vols, _ := client.ListVolumes(ctx, map[string]string{dockerguard.LabelApp: appA})
	result(t, "purge removes the data", err == nil && len(vols) == 0, fmt.Sprint(len(vols), err))

	// B: lock then drop its database, remove, purge.
	lock, _ := shareddb.Postgres.LockSQL(plB.dbs["postgres"])
	drop, _ := shareddb.Postgres.DropSQL(plB.dbs["postgres"])
	errLock := rt.SharedSQL(ctx, "postgres", lock)
	_, errRm := rt.Remove(ctx, appB, false)
	errDrop := rt.SharedSQL(ctx, "postgres", drop)
	_, errPurge := rt.Remove(ctx, appB, true)
	result(t, "umami removed, its database locked then dropped", errLock == nil && errRm == nil && errDrop == nil && errPurge == nil, fmt.Sprint(errLock, errRm, errDrop, errPurge))
	_, err = rt.RemoveShared(ctx, "postgres", true)
	result(t, "shared postgres purged", err == nil, fmt.Sprint(err))

	out, err = sh(t, "docker", "run", "--rm", "--network", "host", "--cap-drop", "ALL", "--cap-add", "NET_ADMIN", ownImage, "netguard", "remove", "--range", rng.String())
	_, chainErr := sh(t, "iptables", "-S", netguard.EgressChain)
	result(t, "netguard remove leaves no chain", err == nil && chainErr != nil, out)

	left, _ := client.ListContainers(ctx, nil)
	var ours []string
	for _, c := range left {
		if c.Labels[dockerguard.LabelApp] != dockerguard.AppHatchyard {
			ours = append(ours, firstName(c.Names))
		}
	}
	nets, _ := client.ListNetworks(ctx, map[string]string{dockerguard.LabelRole: dockerguard.RoleNetwork})
	var appNets []string
	for _, n := range nets {
		if n.Labels[dockerguard.LabelApp] != dockerguard.AppHatchyard {
			appNets = append(appNets, n.Name)
		}
	}
	result(t, "nothing of the apps is left", len(ours) == 0 && len(appNets) == 0, fmt.Sprint(ours, appNets))
}
