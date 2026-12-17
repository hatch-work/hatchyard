package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/hatch-work/hatchyard/internal/config"
	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
	"github.com/hatch-work/hatchyard/internal/netpeers"
	"github.com/hatch-work/hatchyard/internal/obs"
	"github.com/hatch-work/hatchyard/internal/ports"
	"github.com/hatch-work/hatchyard/internal/runnerapi"
	"github.com/hatch-work/hatchyard/internal/subnets"
	"github.com/hatch-work/hatchyard/internal/tools/argocd"
	"github.com/hatch-work/hatchyard/internal/tools/fake"
	"github.com/hatch-work/hatchyard/internal/tools/jenkins"
	"github.com/hatch-work/hatchyard/internal/tools/kube"
	"github.com/hatch-work/hatchyard/internal/tools/openapi"
)

func init() {
	Register(Command{Name: "serve", Summary: "Run the gateway", Run: runServe})
}

// maxAppsCeiling is the highest app ceiling an operator may set.
const maxAppsCeiling = 10000

func runServe(args []string, io IO) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runServeContext(ctx, args, io)
}

// backgroundWait is the longest serve waits, as it stops, for the work the
// gateway started on its own.
const backgroundWait = 10 * time.Second

// runServeContext is serve with a caller-controlled lifetime (tests).
func runServeContext(ctx context.Context, args []string, io IO) int {
	// The gateway logs through slog.Default, which Setup sets.
	logger, shutdown := obs.Setup(obs.OptionsFromEnv("gateway", Version, io.Stderr))
	defer shutdown()
	fs := newFlagSet("serve", io)
	listen := fs.String("listen", envOr("HATCHYARD_LISTEN", ":8080"), "address to listen on (or HATCHYARD_LISTEN)")
	dbPath := fs.String("db", envOr("HATCHYARD_DB", "/var/lib/hatchyard/gateway.db"), "SQLite file (or HATCHYARD_DB)")
	keyFile := fs.String("master-key-file", envOr("HATCHYARD_MASTER_KEY_FILE", ""), "file holding the 32-byte master key (or HATCHYARD_MASTER_KEY_FILE)")
	kubeAPI := fs.String("kube-api", envOr("HATCHYARD_KUBE_API", ""), "Kubernetes API address for the kube tools (default: in-cluster when a service account token is present)")
	kubeToken := fs.String("kube-token-file", envOr("HATCHYARD_KUBE_TOKEN_FILE", kube.DefaultTokenFile), "service account token for the kube tools")
	kubeCA := fs.String("kube-ca-file", envOr("HATCHYARD_KUBE_CA_FILE", kube.DefaultCAFile), "cluster certificate for the kube tools")
	policyPath := fs.String("policy", envOr("HATCHYARD_POLICY", filepath.Join(config.Dir(), "policy.yaml")), "policy file (or HATCHYARD_POLICY); absent means the defaults")
	devFake := fs.Bool("dev-fake-bundle", false, "development only: register the fake tools (fake.echo, fake.upper) so an AI has something to call")
	devPrint := fs.Bool("dev-print-key", false, "development only: with no bootstrap hash and an empty store, make an operator key and print it once")
	domain := fs.String("domain", envOr("HATCHYARD_DOMAIN", ""), "the stack's domain (or HATCHYARD_DOMAIN); app domains under it are refused")
	ipAddr := fs.String("ip", envOr("HATCHYARD_IP", ""), "IP mode: the server's address, for a server with no domain (or HATCHYARD_IP)")
	setupListen := fs.String("setup-listen", envOr("HATCHYARD_SETUP_LISTEN", ""), "IP mode: the setup proxy's own listener, whose connections start with a PROXY line from the port forwarder (or HATCHYARD_SETUP_LISTEN)")
	setupURL := fs.String("setup-url", envOr("HATCHYARD_SETUP_URL", ""), "IP mode: the setup proxy's address for links, such as http://127.0.0.1:8081 (or HATCHYARD_SETUP_URL)")
	traefikMetrics := fs.String("traefik-metrics", envOr("HATCHYARD_TRAEFIK_METRICS", ""), "Traefik's metrics address, such as http://traefik-metrics.kube-system.svc:9100/metrics (or HATCHYARD_TRAEFIK_METRICS); with it, apps nobody uses go to sleep")
	ingressClass := fs.String("ingress-class", envOr("HATCHYARD_INGRESS_CLASS", "traefik"), "the Ingress class of the waker of sleeping apps (or HATCHYARD_INGRESS_CLASS)")
	wildcardZone := fs.String("wildcard-zone", envOr("HATCHYARD_WILDCARD_ZONE", ""), "the stack's domain when wildcard certificates (DNS-01) are on, so the waker of sleeping apps uses that certificate (or HATCHYARD_WILDCARD_ZONE)")
	cookieZoneF := fs.String("cookie-zone", envOr("HATCHYARD_COOKIE_ZONE", ""), "the cookie zone in force, which GET /api/install reports: the shared parent domain whose cookies Traefik drops (or HATCHYARD_COOKIE_ZONE); empty when the cookie filter is off. The installer sets it")
	problemAfter := fs.Duration("problem-after", 0, "how long a problem must last before the health check sends it to Sentry, such as 15m (or HATCHYARD_PROBLEM_AFTER; default 15m)")
	maxApps := fs.Int("max-apps", 0, fmt.Sprintf("the most apps the workspace holds, a ceiling only against runaway installs (or HATCHYARD_MAX_APPS; default %d)", gateway.DefaultMaxApps))
	retain := fs.Int("retain-days", 0, "days of audit log to keep (overrides the policy file)")
	visible := fs.Int("visible-days", 0, "days of audit log to show, at most the days kept (overrides the policy file)")
	perMinute := fs.Int("calls-per-minute", 0, "calls a minute each key may make (overrides the policy file)")
	runtimeF := fs.String("runtime", envOr("HATCHYARD_RUNTIME", gateway.RuntimeKubernetes), "where the apps run: kubernetes, or docker in the Docker edition (or HATCHYARD_RUNTIME)")
	runtimeSock := fs.String("runtime-socket", envOr("HATCHYARD_RUNTIME_SOCKET", ""), "Docker edition: the runner's runtime socket, for app logs (or HATCHYARD_RUNTIME_SOCKET)")
	agentSock := fs.String("agent-socket", envOr("HATCHYARD_AGENT_SOCKET", ""), "Docker edition: also serve the gateway on this unix socket, the runner's only way to it (or HATCHYARD_AGENT_SOCKET)")
	maxSize := fs.String("max-size", "", "the biggest size an app may be given: small, medium or large (overrides the policy file)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *problemAfter == 0 {
		if v := os.Getenv("HATCHYARD_PROBLEM_AFTER"); v != "" {
			d, err := time.ParseDuration(v)
			if err != nil || d < time.Minute {
				return fail(io, errors.New("HATCHYARD_PROBLEM_AFTER must be a time of at least a minute, such as 15m"))
			}
			*problemAfter = d
		}
	}
	if *wildcardZone != "" && *wildcardZone != *domain {
		return fail(io, fmt.Errorf("--wildcard-zone must be the stack's domain %q, not %q", *domain, *wildcardZone))
	}
	if *problemAfter != 0 && *problemAfter < time.Minute {
		return fail(io, errors.New("--problem-after must be at least a minute, such as 15m"))
	}
	if *maxApps == 0 {
		if v := os.Getenv("HATCHYARD_MAX_APPS"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 || n > maxAppsCeiling {
				return fail(io, fmt.Errorf("HATCHYARD_MAX_APPS must be a whole number from 1 to %d, such as %d", maxAppsCeiling, gateway.DefaultMaxApps))
			}
			*maxApps = n
		}
	}
	if *maxApps < 0 || *maxApps > maxAppsCeiling {
		return fail(io, fmt.Errorf("--max-apps must be a whole number from 1 to %d, such as %d", maxAppsCeiling, gateway.DefaultMaxApps))
	}
	policy, err := config.LoadPolicy(*policyPath)
	if err != nil {
		return fail(io, fmt.Errorf("the policy file %s is not usable: %v", *policyPath, err))
	}
	if *retain == 0 {
		*retain = policy.Audit.RetainDays
	}
	if *visible != 0 {
		// Given on the command line: it must fit the days kept.
		if err := config.ValidateVisibleDays(*visible, *retain); err != nil {
			return fail(io, fmt.Errorf("--visible-days %v", err))
		}
	} else if v := policy.Audit.VisibleDays; v > *retain {
		// From the policy file, over a --retain-days given here: show
		// every day kept rather than not start.
		logger.Warn(fmt.Sprintf("audit.visible_days in %s is %d, more than the %d days kept (--retain-days); showing %d days", *policyPath, v, *retain, *retain), "kind", "audit")
		*visible = *retain
	} else {
		// 0 (not set) shows every day kept.
		*visible = v
	}
	if *perMinute == 0 {
		*perMinute = policy.Limits.CallsPerMinute
	}
	if *maxSize == "" {
		*maxSize = policy.MaxSize()
	}
	if err := config.ValidateMaxSize(*maxSize); err != nil {
		return fail(io, fmt.Errorf("--max-size %v", err))
	}
	if *cookieZoneF != "" {
		// Reported only: a zone that does not fit is left out, with a
		// warning, rather than keep the gateway from starting.
		if err := config.ValidateCookieZone(*cookieZoneF, *domain); err != nil {
			logger.Warn(fmt.Sprintf("--cookie-zone %s is left out: %v", *cookieZoneF, err), "kind", "install")
			*cookieZoneF = ""
		}
	}
	if *runtimeF != gateway.RuntimeKubernetes && *runtimeF != gateway.RuntimeDocker {
		return fail(io, fmt.Errorf("--runtime is kubernetes or docker, not %q", *runtimeF))
	}
	docker := *runtimeF == gateway.RuntimeDocker
	if (*runtimeSock != "" || *agentSock != "") && !docker {
		return fail(io, errors.New("--runtime-socket and --agent-socket are for the Docker edition; set --runtime docker too"))
	}
	if *keyFile == "" {
		return fail(io, errors.New("the gateway needs its master key: pass --master-key-file or set HATCHYARD_MASTER_KEY_FILE"))
	}
	masterKey, err := gateway.LoadMasterKey(*keyFile)
	if err != nil {
		return fail(io, err)
	}
	if err := os.MkdirAll(filepath.Dir(*dbPath), 0o750); err != nil {
		return fail(io, fmt.Errorf("the database folder could not be created: %v", err))
	}
	st, err := store.Open(*dbPath)
	if err != nil {
		return fail(io, fmt.Errorf("the database could not be opened: %v", err))
	}
	defer st.Close()
	secrets, err := gateway.NewSecrets(st, masterKey)
	if err != nil {
		return fail(io, err)
	}
	if *setupListen != "" && *ipAddr == "" {
		return fail(io, errors.New("--setup-listen is only for IP mode; set --ip (HATCHYARD_IP) too"))
	}
	g, err := gateway.New(st, gateway.Options{Secrets: secrets, CallsPerMinute: *perMinute, Domain: *domain, IP: *ipAddr, SetupURL: *setupURL, AuditRetainDays: *retain, AuditVisibleDays: *visible, CookieZone: *cookieZoneF, Version: Version, ArchiveDir: filepath.Join(filepath.Dir(*dbPath), "archive"), UploadStagingDir: filepath.Join(filepath.Dir(*dbPath), gateway.UploadStagingDirName), ArchiveKey: gateway.ArchiveKeyFrom(masterKey), MaxSize: *maxSize, ProblemAfter: *problemAfter, MaxApps: *maxApps, Runtime: *runtimeF, OnAuditError: func(err error) {
		logger.Error("the audit log could not be written", "kind", "audit", "err", err.Error())
	}})
	if err != nil {
		return fail(io, err)
	}
	// The background workers stop when serve returns, and serve waits for
	// them and for the goroutines the gateway started on its own: none
	// outlives serve (it would log or use the store after it).
	ctx, stopWorkers := context.WithCancel(ctx)
	var workers sync.WaitGroup
	defer func() {
		stopWorkers()
		workers.Wait()
		wctx, cancel := context.WithTimeout(context.Background(), backgroundWait)
		defer cancel()
		if !g.WaitBackground(wctx) {
			logger.Warn(fmt.Sprintf("the gateway stopped with work of its own still running after %s", backgroundWait), "kind", "install")
		}
	}()
	// keepRunning runs fn as a background worker (obs.KeepRunning).
	keepRunning := func(what string, fn func(context.Context)) {
		workers.Add(1)
		go func() {
			defer workers.Done()
			obs.KeepRunning(ctx, what, fn)
		}()
	}
	if err := bootstrapOperator(ctx, g, st, io, *devPrint); err != nil {
		return fail(io, err)
	}
	// The agent key: made only from the hash the installer on the box sets,
	// never through the API.
	// A problem with it never stops the gateway: it is logged, and the
	// gateway serves without an agent key until hatchyard upgrade makes a new one.
	bootstrapAgent(ctx, g, io, os.Getenv("HATCHYARD_AGENT_KEY_SHA256"))
	// The Docker edition runner's own operator key. A problem with it is
	// logged in plain words; the gateway serves anyway.
	if err := bootstrapRunner(st, os.Getenv("HATCHYARD_RUNNER_KEY_SHA256")); err != nil {
		fmt.Fprintln(io.Stderr, "hatchyard: "+err.Error())
	}
	// Executors for the upstream kinds bundles may use: http is built in;
	// openapi runs the tools generated from a tool's OpenAPI document.
	g.RegisterExecutor(openapi.Executor{})
	g.RegisterExecutor(&jenkins.Executor{})
	ax := &argocd.Executor{}
	g.RegisterExecutor(ax)
	// Built-in bundles: the gateway's own tools.
	if err := g.RegisterBundle(ctx, gateway.ScansBundle(g)); err != nil {
		return fail(io, fmt.Errorf("the built-in scans tools could not be registered: %v", err))
	}
	if err := g.RegisterBundle(ctx, gateway.InstalledBundle(g)); err != nil {
		return fail(io, fmt.Errorf("the built-in hatchyard tools could not be registered: %v", err))
	}
	if err := g.RegisterBundle(ctx, gateway.AppsBundle(g)); err != nil {
		return fail(io, fmt.Errorf("the built-in apps tools could not be registered: %v", err))
	}
	if err := g.RegisterBundle(ctx, gateway.TemplatesBundle(g)); err != nil {
		return fail(io, fmt.Errorf("the built-in templates tools could not be registered: %v", err))
	}
	if err := g.RegisterBundle(ctx, gateway.EnvBundle(g)); err != nil {
		return fail(io, fmt.Errorf("the built-in env tools could not be registered: %v", err))
	}
	if err := g.RegisterBundle(ctx, gateway.ChangesBundle(g)); err != nil {
		return fail(io, fmt.Errorf("the built-in changes tools could not be registered: %v", err))
	}
	if err := g.RegisterBundle(ctx, gateway.NetworkBundle(g)); err != nil {
		return fail(io, fmt.Errorf("the built-in network tools could not be registered: %v", err))
	}
	if *devFake {
		if err := g.RegisterBundle(ctx, fake.Bundle()); err != nil {
			return fail(io, err)
		}
	}
	// The kube tools exist only where a service account token is present (inside
	// the cluster, or when pointed at one with the flags).
	if docker {
		// The Docker edition: no cluster. An app's log comes from the
		// runner; the kube tools, builds and sleep are not here.
		// An app's list of networks may not name the server's own ranges:
		// Caddy refuses them whatever the list says.
		g.SetServerSources(subnets.ServerSources())
		if *runtimeSock != "" {
			rc := runnerapi.New(*runtimeSock)
			g.SetAppLogs(runnerapi.AppLogs{C: rc})
			// The health page says when the runner stopped the apps.
			g.SetEgressSource(rc.Egress)
		}
	} else if _, statErr := os.Stat(*kubeToken); statErr == nil {
		caFile := *kubeCA
		if _, err := os.Stat(caFile); err != nil {
			caFile = ""
		}
		kx, err := kube.New(*kubeAPI, *kubeToken, caFile, nil)
		if err != nil {
			return fail(io, err)
		}
		g.RegisterExecutor(kx)
		ax.URLs = kx.IngressURLs
		// The setup proxy checks an app's namespace in the cluster first.
		g.SetSetupNamespaceCheck(kx.AppNamespaceOwned)
		// The health check reads app workloads, node conditions and the
		// shared database instances.
		g.SetHealthCluster(kube.Health{E: kx})
		// A new app's address is none the cluster's Ingresses serve.
		g.SetHostsInUse(kx.IngressHosts)
		// A new app is recorded only when the server has room for it.
		g.SetRoomCluster(kube.Room{E: kx})
		// What an app uses now, for the operator's tracking.
		g.SetAppUsage(kube.Usage{E: kx})
		// An app's own log, for its page in the console.
		g.SetAppLogs(kube.AppLogs{E: kx})
		// Gitea's and Jenkins' sign-in client, written into the one Secret
		// each block's Role lets the gateway change.
		g.SetSigninSecrets(kube.SigninSecrets{E: kx})
		if err := g.RegisterBundle(ctx, kube.Bundle()); err != nil {
			return fail(io, fmt.Errorf("the built-in kube tools could not be registered: %v", err))
		}
		// The build queue: domain mode only (it needs the stack's Gitea
		// and ArgoCD by name), with the gateway's Role in hatchyard-build.
		if *domain != "" && *ipAddr == "" {
			q, err := newBuildQueue(g, st, *kubeAPI, *kubeToken, caFile, *domain, policy.Scans.BlockOn)
			if err != nil {
				return fail(io, err)
			}
			if err := g.RegisterBundle(ctx, q.Bundle()); err != nil {
				return fail(io, fmt.Errorf("the built-in builds tools could not be registered: %v", err))
			}
			// sites.publish commits, builds and deploys a site in one
			// call: only where the build queue is.
			if err := g.RegisterBundle(ctx, gateway.SitesBundle(g)); err != nil {
				return fail(io, fmt.Errorf("the built-in sites tools could not be registered: %v", err))
			}
			g.SetBuildHook(q.Handler())
			// Only the change queue's release puts images live, and its
			// first start pins what runs, through the build queue.
			g.SetImageReleaser(q)
			g.SetToolDone(q.ToolDone)
			keepRunning("the build queue", q.Run)
			// The registry's image cleanup: once a day, and after an app
			// is removed with its data. It reads what the cluster runs
			// through the build queue's client.
			g.SetImageCleanup(gateway.ImageCleanup{InUse: q.ImagesInUse, Installed: q.RegistryInstalled})
			keepRunning("the image cleanup", g.RunImageCleanup)
		}
		// Sleeping apps: only where Traefik's request counts can be read
		// (a server with a domain). SetSleep does nothing in IP mode. The
		// same read each minute keeps the apps' traffic (traffic.go).
		if *traefikMetrics != "" {
			g.SetSleep(gateway.SleepOptions{
				Cluster:  kube.Sleep{E: kx, IngressClass: *ingressClass, Wildcard: *wildcardZone},
				Requests: g.CountingRequests(gateway.TraefikScrape(*traefikMetrics, nil)),
			})
		}
		// The front door of private apps: the gateway routes their sign-in
		// pages with one Ingress of its own. It does nothing until the
		// console has given it a door client, and never in IP mode.
		g.SetDoorCluster(kube.Sleep{E: kx, IngressClass: *ingressClass, Wildcard: *wildcardZone})
		// The private network: the machine's tunnel, which knows this
		// gateway's workspace by its namespace. Domain mode only.
		if ws := gateway.NetworkWorkspace(*kubeToken); ws != "" && *domain != "" && *ipAddr == "" {
			g.SetNetworkTunnel(&netpeers.TunnelClient{BaseURL: gateway.DefaultTunnelURL}, ws)
		}
	}

	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		return fail(io, fmt.Errorf("could not listen on %s: %v", *listen, err))
	}
	// The server's own errors go through obs too, at Warn: they are about a
	// connection (a bad TLS handshake, say), not a failure of ours.
	srv := &http.Server{Handler: g.Handler(), ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout: 60 * time.Second,
		ErrorLog:    slog.NewLogLogger(logger.Handler(), slog.LevelWarn)}
	fmt.Fprintf(io.Stderr, "hatchyard gateway listening on %s\n", ln.Addr())
	errc := make(chan error, 2)
	// IP mode: the setup proxy on a listener of its own. Every connection
	// comes through the port forwarder and starts with a PROXY line naming
	// the browser's address, which the setup session is tied to.
	var setupSrv *http.Server
	if *setupListen != "" {
		sln, err := net.Listen("tcp", *setupListen)
		if err != nil {
			ln.Close()
			return fail(io, fmt.Errorf("could not listen on %s for the setup proxy: %v", *setupListen, err))
		}
		// Only the forwarder may name a client: it reaches this pod from
		// the server itself. Any other peer (another pod) is closed unread.
		pl := ports.NewProxyListener(sln, ports.ProxyOptions{
			HeaderTimeout: 5 * time.Second,
			AllowPeer:     ports.NodePeers(os.Getenv("HATCHYARD_NODE_IP"), ports.ReadRoutes()),
			OnRefused:     func(err error) { logger.Warn("setup proxy: " + err.Error()) },
		})
		setupSrv = &http.Server{Handler: g.SetupHandler(), ReadHeaderTimeout: 10 * time.Second,
			IdleTimeout: 60 * time.Second,
			ErrorLog:    slog.NewLogLogger(logger.Handler(), slog.LevelWarn)}
		fmt.Fprintf(io.Stderr, "hatchyard setup proxy listening on %s\n", sln.Addr())
		go func() { errc <- setupSrv.Serve(pl) }()
	}
	// The background workers: a panic in one is logged with its stack and
	// the worker starts again; the gateway keeps serving.
	keepRunning("the audit log pruner", func(ctx context.Context) { prune(ctx, g, *retain) })
	keepRunning("the sleeper", g.RunSleeper)
	keepRunning("the health check", g.RunHealth)
	keepRunning("the template runner", g.RunTemplates)
	keepRunning("the door", g.RunDoor)
	keepRunning("the change queue", g.RunChanges)
	keepRunning("the private network's member check", g.RunNetwork)
	// The uptime probe runs as the gateway's own goroutine, which the
	// deferred WaitBackground waits for.
	g.StartProber(ctx)
	go func() { errc <- srv.Serve(ln) }()
	if *agentSock != "" {
		aln, err := listenUnix(*agentSock, 0o660)
		if err != nil {
			ln.Close()
			return fail(io, fmt.Errorf("could not listen on the agent socket %s: %v", *agentSock, err))
		}
		asrv := &http.Server{Handler: g.Handler(), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute,
			ErrorLog: slog.NewLogLogger(logger.Handler(), slog.LevelWarn)}
		fmt.Fprintf(io.Stderr, "hatchyard gateway listening on %s for the runner\n", *agentSock)
		go func() { errc <- asrv.Serve(aln) }()
		defer asrv.Close()
	}
	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if setupSrv != nil {
			setupSrv.Shutdown(shutdownCtx)
		}
		srv.Shutdown(shutdownCtx)
		return 0
	case err := <-errc:
		if errors.Is(err, http.ErrServerClosed) {
			return 0
		}
		return fail(io, err)
	}
}

// bootstrapOperator makes sure an active operator key exists. The installer's
// way is HATCHYARD_BOOTSTRAP_KEY_SHA256: the key with that hash is created
// silently, also after the previous operator key was revoked. Without it the
// gateway refuses to start, unless --dev-print-key asks for a key to be made
// and printed once (development on a laptop, never in a cluster).
func bootstrapOperator(ctx context.Context, g *gateway.Gateway, st *store.Store, io IO, devPrint bool) error {
	has, err := st.HasOperatorKey()
	if err != nil {
		return err
	}
	if has {
		return nil
	}
	if hash := os.Getenv("HATCHYARD_BOOTSTRAP_KEY_SHA256"); hash != "" {
		if !bootstrapHashPattern.MatchString(hash) {
			return errors.New("HATCHYARD_BOOTSTRAP_KEY_SHA256 must be the key's SHA-256 as 64 lower-case hex characters")
		}
		if _, err := st.InsertKey("operator", hash, []string{gateway.OperatorGrant}); err != nil {
			return fmt.Errorf("the operator key could not be created: %v", err)
		}
		return nil
	}
	if !devPrint {
		return errors.New("this gateway has no operator key; set HATCHYARD_BOOTSTRAP_KEY_SHA256 (the installer does this), or pass --dev-print-key on a development machine to have one made and printed once")
	}
	plain, _, err := g.CreateKey(ctx, "operator", []string{gateway.OperatorGrant})
	if err != nil {
		return err
	}
	fmt.Fprintf(io.Stdout, "Your operator key (shown once, store it safely): %s\n", plain)
	return nil
}

// runnerKeyName is the Docker edition runner's own operator key. It is not
// the first operator key, so rotating or revoking that one leaves the
// runner working.
const runnerKeyName = "runner"

// bootstrapRunner makes sure the runner's key (HATCHYARD_RUNNER_KEY_SHA256,
// set by standalone) is an active operator key named runner. A new hash
// (runner.key made again) replaces the old key. A key revoked by a person
// stays revoked: the error says how to make a new one.
func bootstrapRunner(st *store.Store, hash string) error {
	hash = strings.TrimSpace(hash)
	if hash == "" {
		return nil
	}
	if !bootstrapHashPattern.MatchString(hash) {
		return errors.New("HATCHYARD_RUNNER_KEY_SHA256 must be the key's SHA-256 as 64 lower-case hex characters")
	}
	k, err := st.KeyByHash(hash)
	switch {
	case err == nil && k.Revoked:
		return errors.New("the runner's key was revoked, so the runner cannot take install requests. To give it a new one, remove runner.key from the hatchyard-data volume and restart: docker compose -p hatchyard exec -u 10001 hatchyard rm /data/runner.key && docker compose -p hatchyard restart hatchyard runner")
	case err == nil && k.Name != runnerKeyName:
		return fmt.Errorf("the runner's key is already the key %q; remove runner.key from the hatchyard-data volume and restart hatchyard to have a new one made", k.Name)
	case err == nil:
		return nil
	case !errors.Is(err, store.ErrNotFound):
		return err
	}
	// A runner key from before, with another hash: runner.key was made again.
	if err := st.RevokeKey(runnerKeyName); err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if _, err := st.InsertKey(runnerKeyName, hash, []string{gateway.OperatorGrant}); err != nil {
		return fmt.Errorf("the runner's key could not be created: %v", err)
	}
	return nil
}

// bootstrapAgent makes the agent key from its hash, or, with no hash,
// revokes any agent key left from before. It only logs; it never fails.
func bootstrapAgent(ctx context.Context, g *gateway.Gateway, io IO, hash string) {
	hash = strings.TrimSpace(hash)
	var err error
	switch {
	case hash == "":
		err = g.RevokeAgentKeys(ctx)
	case !bootstrapHashPattern.MatchString(hash):
		err = errors.New("HATCHYARD_AGENT_KEY_SHA256 is not a SHA-256 as 64 lower-case hex characters, so the gateway runs without an agent key; run hatchyard upgrade --rotate-agent-key on the box")
	default:
		err = g.BootstrapAgentKey(ctx, hash)
	}
	if err != nil {
		fmt.Fprintln(io.Stderr, "hatchyard: "+err.Error())
	}
}

var bootstrapHashPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

func prune(ctx context.Context, g *gateway.Gateway, retainDays int) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		if _, err := g.Prune(ctx, retainDays); err != nil && ctx.Err() == nil {
			slog.Default().Error("the audit log could not be pruned", "kind", "audit", "err", err.Error())
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
