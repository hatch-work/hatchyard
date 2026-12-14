package cli

// The Docker edition's two long-running commands (docs/specs/2026-12-12-
// docker-edition.md, sections 3.2 to 3.5), each the command of one
// container in deploy/docker/compose.yaml:
//
//   - standalone: the gateway (and MCP), on hy-front behind Caddy, plus a
//     unix socket for the runner. It makes the master key and the operator
//     key at first start, and a new agent key at each start.
//   - runner: the only holder of the Docker socket, with no network. It
//     takes install requests from standalone over the agent socket and runs
//     them with the engine on Docker, and serves the runtime socket.
//
// Both start as root only to hand their folders to their own user and read
// the Docker socket's group, then drop to that user for good.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/hatch-work/hatchyard/internal/caddyadmin"
	"github.com/hatch-work/hatchyard/internal/config"
	"github.com/hatch-work/hatchyard/internal/dockerapi"
	"github.com/hatch-work/hatchyard/internal/dockerruntime"
	"github.com/hatch-work/hatchyard/internal/engine"
	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
	"github.com/hatch-work/hatchyard/internal/runnerapi"
	"github.com/hatch-work/hatchyard/internal/seal"
	"github.com/hatch-work/hatchyard/internal/subnets"
)

func init() {
	Register(Command{Name: "standalone", Summary: "Docker edition: run the gateway for the runner and Caddy (the hatchyard container's command)", Run: runStandalone})
	Register(Command{Name: "runner", Summary: "Docker edition: run apps on Docker for the gateway (the runner container's command)", Run: runRunner})
	Register(Command{Name: "healthcheck", Summary: "Docker edition: exit 0 when the gateway in this container answers", Run: runHealthcheck})
}

// Users and folders of the Docker edition's containers.
const (
	standaloneUID = 10001
	runnerUID     = 10002
	// sharedGID is standalone's group; the runner has it too, for the run
	// volume's sockets and keys and Caddy's admin socket.
	sharedGID = 10001

	dockerRunDir   = "/run/hatchyard"
	dockerDataDir  = "/data"
	dockerStateDir = "/state"
	dockerProbeDir = "/run/hatchyard-probe"
	dockerProbeBin = "/usr/local/bin/hy-probe"

	dockerOpKeyFile = "operator.key"
	runnerKeyFile   = "runner.key"
	agentKeyRunFile = "agent.key"
	agentSockFile   = "agent.sock"
	runtimeSockFile = "runtime.sock"
	gatewayListen   = ":8080"
)

// localMode says the box has no domain: apps answer at <name>.localhost
// on 127.0.0.1:8080 only.
func localMode(domain string) bool { return domain == "" || domain == config.LocalDomain }

func runStandalone(args []string, io IO) int {
	fs := newFlagSet("standalone", io)
	data := fs.String("data", dockerDataDir, "the data folder (the hatchyard-data volume)")
	run := fs.String("run", dockerRunDir, "the run folder (the hatchyard-run volume): sockets and keys")
	domain := fs.String("domain", envOr("HATCHYARD_DOMAIN", config.LocalDomain), "the box's domain, or localhost for local mode (or HATCHYARD_DOMAIN)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if err := config.ValidateStackDomain(*domain); err != nil {
		return fail(io, fmt.Errorf("HATCHYARD_DOMAIN: %v", err))
	}
	if err := dropTo(standaloneUID, sharedGID, []int{sharedGID}, *data, *run); err != nil {
		return fail(io, err)
	}
	if _, err := seal.LoadOrCreateMasterKey(filepath.Join(*data, "master.key")); err != nil {
		return fail(io, err)
	}
	opKey, made, err := loadOrMakeKey(filepath.Join(*data, dockerOpKeyFile))
	if err != nil {
		return fail(io, err)
	}
	if made {
		fmt.Fprintf(io.Stdout, "Made the operator key; it is in %s on the hatchyard-data volume.\n", filepath.Join(*data, dockerOpKeyFile))
	}
	// The runner's own operator key, named runner: rotating or revoking the
	// first operator key leaves it working. The runner reads its copy, and
	// the agent key, from the run volume, which only standalone and the
	// runner mount; the first operator key is never copied there.
	runnerKey, _, err := loadOrMakeKey(filepath.Join(*data, runnerKeyFile))
	if err != nil {
		return fail(io, err)
	}
	if err := writeRunFile(filepath.Join(*run, runnerKeyFile), runnerKey, 0o640); err != nil {
		return fail(io, err)
	}
	// One left by an older standalone.
	_ = os.Remove(filepath.Join(*run, dockerOpKeyFile))
	agentPlain, agentHash := gateway.NewKey()
	if err := writeRunFile(filepath.Join(*run, agentKeyRunFile), agentPlain, 0o640); err != nil {
		return fail(io, err)
	}
	os.Setenv("HATCHYARD_BOOTSTRAP_KEY_SHA256", gateway.HashKey(opKey))
	os.Setenv("HATCHYARD_AGENT_KEY_SHA256", agentHash)
	os.Setenv("HATCHYARD_RUNNER_KEY_SHA256", gateway.HashKey(runnerKey))
	serveArgs := []string{
		"--listen", gatewayListen,
		"--db", filepath.Join(*data, "gateway.db"),
		"--master-key-file", filepath.Join(*data, "master.key"),
		"--policy", filepath.Join(*data, "policy.yaml"),
		"--domain", *domain,
		"--runtime", gateway.RuntimeDocker,
		"--runtime-socket", filepath.Join(*run, runtimeSockFile),
		"--agent-socket", filepath.Join(*run, agentSockFile),
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runServeContext(ctx, serveArgs, io)
}

// loadOrMakeKey reads the key in path, or makes one and keeps it there
// (mode 0600). made says it was made now.
func loadOrMakeKey(path string) (key string, made bool, err error) {
	b, err := os.ReadFile(path)
	if err == nil {
		if k := strings.TrimSpace(string(b)); k != "" {
			return k, false, nil
		}
		return "", false, fmt.Errorf("%s is empty; remove it to have a new key made", path)
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return "", false, err
	}
	plain, _ := gateway.NewKey()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", false, err
	}
	if _, err := f.WriteString(plain + "\n"); err != nil {
		f.Close()
		return "", false, err
	}
	return plain, true, f.Close()
}

// writeRunFile writes s to path with mode, replacing what was there in
// one step.
func writeRunFile(path, s string, mode os.FileMode) error {
	tmp := path + ".new"
	_ = os.Remove(tmp)
	if err := os.WriteFile(tmp, []byte(s+"\n"), mode); err != nil {
		return err
	}
	if err := os.Chmod(tmp, mode); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func runHealthcheck(args []string, io IO) int {
	c := &http.Client{Timeout: 4 * time.Second}
	resp, err := c.Get("http://127.0.0.1" + gatewayListen + "/healthz")
	if err != nil {
		return fail(io, err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fail(io, fmt.Errorf("the gateway answered %d", resp.StatusCode))
	}
	return 0
}

// unixClient is an HTTP client whose every request goes to the socket.
func unixClient(socket string, timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", socket)
		},
		MaxIdleConns: 4, IdleConnTimeout: time.Minute,
	}}
}

// runnerOptions are the runner's settings.
type runnerOptions struct {
	dockerSock, caddySock, run, state, probeDir string
	ownImage, domain                            string
}

func runRunner(args []string, io IO) int {
	fs := newFlagSet("runner", io)
	var o runnerOptions
	fs.StringVar(&o.dockerSock, "docker-socket", "/var/run/docker.sock", "the Docker socket")
	fs.StringVar(&o.caddySock, "caddy-socket", caddyadmin.DefaultSocket, "Caddy's admin socket")
	fs.StringVar(&o.run, "run", dockerRunDir, "the run folder shared with standalone")
	fs.StringVar(&o.state, "state", dockerStateDir, "the runner's own state folder (the hatchyard-runner volume)")
	fs.StringVar(&o.probeDir, "probe-dir", dockerProbeDir, "the probe volume, filled with hy-probe at start")
	fs.StringVar(&o.ownImage, "image", envOr("HATCHYARD_IMAGE", ""), "Hatchyard's own image, pinned by digest (or HATCHYARD_IMAGE)")
	fs.StringVar(&o.domain, "domain", envOr("HATCHYARD_DOMAIN", config.LocalDomain), "the box's domain, or localhost for local mode (or HATCHYARD_DOMAIN)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if err := config.ValidateStackDomain(o.domain); err != nil {
		return fail(io, fmt.Errorf("HATCHYARD_DOMAIN: %v", err))
	}
	if !strings.Contains(o.ownImage, "@sha256:") {
		return fail(io, errors.New("the runner needs Hatchyard's own image pinned by digest (HATCHYARD_IMAGE); compose.yaml sets it"))
	}
	if os.Geteuid() == 0 {
		dgid, err := fileGID(o.dockerSock)
		if err != nil {
			return fail(io, fmt.Errorf("could not read the Docker socket's group: %w", err))
		}
		if err := dropTo(runnerUID, sharedGID, []int{sharedGID, dgid}, o.state, o.probeDir); err != nil {
			return fail(io, err)
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := runnerLoop(ctx, o, io); err != nil && ctx.Err() == nil {
		return fail(io, err)
	}
	return 0
}

// waitFile waits until path holds a value, and returns it.
func waitFile(ctx context.Context, path string) (string, error) {
	for {
		b, err := os.ReadFile(path)
		if err == nil && strings.TrimSpace(string(b)) != "" {
			return strings.TrimSpace(string(b)), nil
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func runnerLoop(ctx context.Context, o runnerOptions, io IO) error {
	logf := func(format string, args ...any) { fmt.Fprintf(io.Stdout, format+"\n", args...) }
	if err := dockerruntime.FillProbe(o.probeDir, dockerProbeBin); err != nil {
		return err
	}
	dk, err := dockerapi.New(o.dockerSock)
	if err != nil {
		return err
	}
	state := &dockerruntime.FileState{Dir: o.state}
	var routes []netip.Prefix
	alloc := &subnets.Allocator{Store: state, InUse: func(ctx context.Context) ([]netip.Prefix, error) {
		nets, err := dk.NetworkSubnets(ctx)
		if err != nil {
			return nil, err
		}
		return append(subnets.ParsePrefixes(nets), routes...), nil
	}}
	rt := &dockerruntime.Runtime{Docker: dk, Proxy: caddyadmin.New(o.caddySock), Subnets: alloc, OwnImage: o.ownImage,
		Admins: state, Desired: state, NetworkRanges: dk.NetworkSubnets, Logf: logf}
	local := localMode(o.domain)
	if local {
		rt.ProxyAliases = []string{"console.localhost", "yard.localhost"}
	}

	// The egress rules, before any app can start: after a reboot nothing
	// of an app runs (restart policy no) until they are in place.
	eg := &egress{run: rt.Netguard, alloc: alloc, logf: logf, halt: rt.Halt, resume: rt.Resume}
	rt.OnNetwork = eg.apply
	if routes, err = hostRoutes(ctx, rt.Netguard); err != nil {
		logf("Could not read the host's routes: %v", err)
	}
	if eg.apply(ctx) == nil {
		eg.up(ctx)
	} else {
		logf("%s", eg.refusal())
	}
	go eg.loop(ctx, egressCheckEvery, reconcileEvery)

	// The runtime socket, for standalone only.
	ln, err := listenUnix(filepath.Join(o.run, runtimeSockFile), 0o660)
	if err != nil {
		return err
	}
	srv := &runnerapi.Server{RT: rt, AllowPeer: func(c net.Conn) bool {
		uid, err := runnerapi.PeerUID(c)
		return err == nil && uid == standaloneUID
	}, OnRefused: func(err error) { logf("%v", err) }, Blocked: eg.refusal}
	go func() { _ = srv.Serve(ctx, ln) }()

	opKey, err := waitFile(ctx, filepath.Join(o.run, runnerKeyFile))
	if err != nil {
		return err
	}
	agentKey, err := waitFile(ctx, filepath.Join(o.run, agentKeyRunFile))
	if err != nil {
		return err
	}
	hc := unixClient(filepath.Join(o.run, agentSockFile), 2*time.Minute)
	op := client.New("http://hatchyard", opKey, client.WithHTTPClient(hc), client.AsOperator())
	ag := client.New("http://hatchyard", agentKey, client.WithHTTPClient(hc))
	eng := &engine.Engine{Docker: rt, Gateway: appGateway{op: op, agent: ag}, Recipes: recipeCatalogFS, Domain: o.domain,
		Logger: slog.Default()}
	if local {
		eng.AppURL = func(host string) string { return "http://" + host + ":8080" }
	}
	logf("The runner is waiting for install requests.")
	var installID string
	for ctx.Err() == nil {
		if installID == "" {
			info, err := op.Install(ctx)
			if err != nil {
				logf("%s", gatewayTrouble("Could not reach the gateway yet", err))
				sleepCtx(ctx, 3*time.Second)
				continue
			}
			installID = info.ID
		}
		req, ok, err := op.NextInstall(ctx, 50*time.Second)
		if err != nil {
			if ctx.Err() == nil {
				logf("%s", gatewayTrouble("Could not take a request from the gateway", err))
				sleepCtx(ctx, 3*time.Second)
			}
			continue
		}
		if ok {
			runnerHandle(ctx, op, eng, eg, installID, req, logf)
		}
	}
	return ctx.Err()
}

// gatewayTrouble says what went wrong talking to the gateway; a refused
// key gets its own plain words, since trying again will not help.
func gatewayTrouble(what string, err error) string {
	if c := client.StatusCode(err); c == http.StatusUnauthorized || c == http.StatusForbidden {
		return "The gateway refused the runner's key (runner.key), so the runner takes no install requests. To give it a new one, remove the key and restart: docker compose -p hatchyard exec -u 10001 hatchyard rm /data/runner.key && docker compose -p hatchyard restart hatchyard runner"
	}
	return fmt.Sprintf("%s (%v); trying again.", what, err)
}

func sleepCtx(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

// runnerHandle runs one request and reports it. Recipe apps are all the
// Docker edition runs; anything else is refused in plain words.
func runnerHandle(ctx context.Context, q *client.Client, eng *engine.Engine, eg *egress, installID string, req gateway.InstallRequest, logf func(string, ...any)) {
	var mu sync.Mutex
	var lines []string
	runLog := func(s string) {
		logf("%s", s)
		mu.Lock()
		lines = append(lines, s)
		mu.Unlock()
	}
	finish := func(state, msg string) {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if _, err := q.ReportInstall(rctx, req.ID, gateway.InstallUpdate{State: state, Message: capTail(msg, agentMaxMessage)}); err != nil {
			logf("Could not report request %s (%s): %v", req.ID, state, err)
		}
	}
	logf("Request %s: %s %s app %s.", req.ID, req.Kind, req.Action, req.App)
	switch {
	case req.InstallID != installID:
		finish("failed", "This request is for another Hatchyard install, so nothing was run.")
		return
	case req.Kind != "recipe":
		finish("failed", fmt.Sprintf("The Docker edition runs catalog apps only; a %s request is not something it does yet, so nothing was run.", orWord(req.Kind, "building block")))
		return
	}
	if reason := eg.refusal(); reason != "" && req.Action != "remove" {
		finish("failed", reason)
		return
	}
	if eg != nil {
		// App networks change with the request: the rules follow.
		defer func() { _ = eg.apply(context.WithoutCancel(ctx)) }()
	}
	if reason := (&agent{}).checkRecipe(req); reason != "" {
		finish("failed", reason)
		return
	}
	// Heartbeats while it runs, so the gateway keeps the lease.
	hctx, stopBeat := context.WithCancel(ctx)
	defer stopBeat()
	go func() {
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-hctx.Done():
				return
			case <-t.C:
				_, _ = q.ReportInstall(hctx, req.ID, gateway.InstallUpdate{State: "running"})
			}
		}
	}()
	e := *eng
	e.Log = runLog
	res, err := e.Run(ctx, req)
	stopBeat()
	mu.Lock()
	log := strings.Join(lines, "\n")
	mu.Unlock()
	if err != nil {
		finish("failed", log+"\n"+err.Error())
		return
	}
	msg := log
	if len(res.URLs) > 0 {
		msg += "\nThe app is ready at " + strings.Join(res.URLs, ", ")
	}
	finish("done", msg)
}

func orWord(s, def string) string {
	if s == "" {
		return def
	}
	return s
}
