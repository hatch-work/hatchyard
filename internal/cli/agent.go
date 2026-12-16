package cli

// hatchyard agent: the installer agent. It long-polls the gateway's install
// queue, runs each request through the same code as add, upgrade and remove,
// and reports the result. It only ever calls out to the install's own
// gateway. hatchyard agent install sets it up as a systemd service.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/hatch-work/hatchyard/internal/bundles"
	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/config"
	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
	"github.com/hatch-work/hatchyard/internal/obs"
)

func init() {
	Register(Command{Name: "agent", Summary: "Run the installs queued in the console on this box (agent install: set it up as a service)", Run: runAgent})
}

const (
	// agentWait is how long one long-poll waits. It stays under the 60
	// seconds many proxies allow an idle request.
	agentWait = 50 * time.Second
	// agentHeartbeat is how often a running request is reported, well
	// inside the gateway's 5-minute lease.
	agentHeartbeat  = 60 * time.Second
	agentBackoffMin = 2 * time.Second
	agentBackoffMax = 60 * time.Second
	// agentReportTimeout bounds one report to the gateway.
	agentReportTimeout = 30 * time.Second
	// agentReportTries is how often a final report is tried before giving up.
	agentReportTries = 5

	// agentDoneFile keeps the ids of the last agentDoneKeep finished
	// requests, so a request handed out again is not run twice.
	agentDoneFile = "agent-done.json"
	agentDoneKeep = 100

	// The gateway keeps at most this much progress and message text.
	agentMaxProgress = 500
	agentMaxMessage  = 4096
	// agentTailLines is how many output lines a final message holds at most.
	agentTailLines = 40

	agentUnitName = "hatchyard-agent"

	// agentBusyMessage is reported when a person's hatchyard command holds
	// the installer lock. The agent does not wait for it: that command may
	// run for many minutes, and a lock left by a command that died would
	// hold the agent forever. The person can queue the request again.
	agentBusyMessage = "another hatchyard command is running on the box; try again."
)

// installQueue is what the agent needs from the gateway client.
type installQueue interface {
	InstallID(ctx context.Context) (string, error)
	NextInstall(ctx context.Context, wait time.Duration) (gateway.InstallRequest, bool, error)
	ReportInstall(ctx context.Context, id string, u gateway.InstallUpdate) (gateway.InstallRequest, error)
}

// agentDeps is everything the agent does to the outside world besides the
// install itself. Tests replace it.
var agentDeps = struct {
	newQueue func(url, key string) installQueue
	// signalContext is cancelled on Ctrl-C or SIGTERM.
	signalContext func() (context.Context, context.CancelFunc)
	ticker        func(d time.Duration) (<-chan time.Time, func())
	sleep         func(ctx context.Context, d time.Duration)
	goos          func() string
	euid          func() int
	executable    func() (string, error)
	// systemctl runs systemctl with fixed arguments; nothing a person or a
	// request typed is ever passed to it.
	systemctl func(args ...string) error
	unitPath  string
}{
	newQueue: func(url, key string) installQueue { return client.New(url, key) },
	signalContext: func() (context.Context, context.CancelFunc) {
		return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	},
	ticker: func(d time.Duration) (<-chan time.Time, func()) {
		t := time.NewTicker(d)
		return t.C, t.Stop
	},
	sleep: func(ctx context.Context, d time.Duration) {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-ctx.Done():
		case <-t.C:
		}
	},
	goos: func() string { return runtime.GOOS },
	euid: os.Geteuid,
	executable: func() (string, error) {
		p, err := os.Executable()
		if err != nil {
			return "", err
		}
		return filepath.EvalSymlinks(p)
	},
	systemctl: func(args ...string) error {
		out, err := exec.Command("systemctl", args...).CombinedOutput()
		if err != nil {
			if msg := strings.TrimSpace(string(out)); msg != "" {
				return fmt.Errorf("%v: %s", err, msg)
			}
			return err
		}
		return nil
	},
	unitPath: "/etc/systemd/system/" + agentUnitName + ".service",
}

func runAgent(args []string, io IO) int {
	if len(args) > 0 && args[0] == "install" {
		return agentInstall(args[1:], io)
	}
	if len(args) > 0 && args[0] == "check-upgrade" {
		return agentCheckUpgrade(args[1:], io)
	}
	if len(args) > 0 && args[0] == "park-run" {
		return agentParkRun(args[1:], io)
	}
	fs := newFlagSet("agent", io)
	var f installFlags
	f.bind(fs)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		return fail2(io, fmt.Sprintf("agent does not take %q. Run the agent with: hatchyard agent, or set it up as a service with: sudo hatchyard agent install", fs.Arg(0)))
	}
	// The agent's log lines and the installs' output share stderr (the
	// journal under systemd); mu keeps their lines whole.
	mu := new(sync.Mutex)
	opts := obs.OptionsFromEnv("agent", Version, io.Stderr)
	opts.Out = lockedWriter{mu: mu, w: io.Stderr}
	logger, shutdownObs := obs.Setup(opts)
	shutdown := sync.OnceFunc(shutdownObs)
	defer shutdown()
	ctx, stop := agentDeps.signalContext()
	defer stop()
	a, err := newAgent(ctx, io, f.dir, mu, logger)
	if err != nil {
		return fail(io, err)
	}
	if a == nil { // stopped while starting
		return 0
	}
	a.ensureNoSSHPasswords(ctx)
	// The apps' environment Secrets are kept beside the install loop
	// (agent_env.go), so a save is written while an install runs.
	envCtx, stopEnv := context.WithCancel(ctx)
	envDone := make(chan struct{})
	go func() {
		defer close(envDone)
		a.runEnv(envCtx)
	}()
	// The outside check on the console runs beside it too.
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		a.watchConsole(envCtx)
	}()
	a.loop(ctx)
	stopEnv()
	<-envDone
	<-watchDone
	a.afterLoop(ctx)
	if a.restartInto != "" && ctx.Err() == nil {
		return a.restart(io, args, stop, shutdown)
	}
	return 0
}

// restart starts the new hatchyard an upgrade request installed. Under
// systemd the agent writes the upgrade marker (agent_rollback.go) and
// exits with an error; systemd (Restart=always) starts the new program,
// and the unit's start check puts the one from before back if the new one
// does not reach the gateway. An agent run by hand replaces itself with
// the new program, run with the same arguments; when it cannot, it exits
// with an error.
func (a *agent) restart(io IO, args []string, stop, shutdown func()) int {
	if agentUpgradeDeps.underSystemd() {
		if a.upgradedTo != "" {
			if err := writeUpgradeMarker(a.dir, upgradeMarker{Version: a.upgradedTo, Backup: a.upgradeBackup}); err != nil {
				a.logf(context.Background(), slog.LevelWarn, "could not write %s, so the hatchyard from before is not put back if the new one does not start: %s", upgradeMarkerFile, sentence(err))
			}
		}
		a.logf(context.Background(), slog.LevelInfo, "stopping, so systemd starts the new hatchyard at %s", a.restartInto)
		stop()
		shutdown()
		fmt.Fprintf(io.Stderr, "hatchyard agent: stopping, so systemd starts the new hatchyard at %s.\n", a.restartInto)
		return 1
	}
	a.logf(context.Background(), slog.LevelInfo, "restarting into the new hatchyard at %s", a.restartInto)
	stop()
	shutdown()
	err := agentUpgradeDeps.reexec(a.restartInto, append([]string{a.restartInto, "agent"}, args...), os.Environ())
	if err == nil {
		return 0
	}
	fmt.Fprintf(io.Stderr, "hatchyard agent: could not restart into the new hatchyard at %s (%v). Stopping, so the service starts it again; if the agent runs by hand, start it again with: hatchyard agent\n", a.restartInto, err)
	return 1
}

// agent is one running installer agent.
type agent struct {
	dir       string
	url       string
	key       string
	installID string
	q         installQueue
	// agentKey is the box's agent key once a recipe request loaded it; it
	// is scrubbed like the operator key.
	agentKey string
	// nextBackupLook is when the agent next looks whether a backup round
	// is due.
	nextBackupLook time.Time
	// lastConns is when the shared databases' connections were last
	// counted, connsWarned when the agent last said it could not, and
	// conns how it counts them (agent_conns.go).
	lastConns, connsWarned time.Time
	conns                  *connsEnv
	// lastDisk is when the agent last looked at the data disk, and
	// diskWarned when it last said it could not tell the gateway
	// (agent_disk.go).
	lastDisk, diskWarned time.Time
	// lastRetire is when the agent last looked for unused shared
	// databases to retire, and retire how it does (agent_retire.go).
	lastRetire time.Time
	retire     *retireEnv
	// lastRecord is when the agent last wrote the setup record,
	// recordWarned when it last said it could not, and recordDue that a
	// request ran since (agent_record.go).
	lastRecord, recordWarned time.Time
	recordDue                bool
	// metrics is the reading sent with each check-in (agent_metrics.go);
	// noMetrics says the console refused a check-in with one (it is older
	// than the field), so the agent stops sending it until it restarts.
	metrics   *metricsReader
	sshWarned bool
	// sshReloadPending says sshd still has to read the support sign-in
	// settings again (agent_ssh.go).
	sshReloadPending bool
	noMetrics        bool
	// mu guards writing to out and errOut, and every capture.
	mu     *sync.Mutex
	out    io.Writer
	errOut io.Writer
	// log writes the agent's own lines, through obs.
	log *slog.Logger
	// restartInto, set by an upgrade request that went well, is the new
	// hatchyard program: once the request is reported, the agent stops
	// taking requests and restarts into it.
	restartInto string
	// upgradedTo and upgradeBackup are the release that request put in
	// place and where the program before it is kept.
	upgradedTo, upgradeBackup string
	// blocks is what the upgrade request being run did to the building
	// blocks, reported with it (agent_upgrade.go readBlockUpgrades).
	blocks []gateway.BlockUpgrade
	// reached is set once the agent has reached the gateway: an upgrade
	// that started it is then confirmed.
	reached bool
	// parked is set by a park request whose run parked the server
	// (agent_park.go): the agent then takes nothing else and stops.
	parked bool
	// serverStopped is set by a park request that stopped the apps, did
	// not finish, and could not start the server again.
	serverStopped bool
	// checkin is when the agent next checks in with the console
	// (agent_checkin.go).
	checkin checkinState
	// consoleLink is the console's check-in address, for the outside
	// check on the console (agent_consolewatch.go).
	consoleLink consoleLinkURL
}

// lockedWriter writes to w holding mu.
type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (l lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// newAgent loads the install and, when the config has no install id yet,
// asks the gateway for it and saves it. It returns nil when ctx ends first.
func newAgent(ctx context.Context, io IO, dir string, mu *sync.Mutex, log *slog.Logger) (*agent, error) {
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	cfg, err := config.LoadInstall(dir)
	if err != nil {
		return nil, err
	}
	key, err := operatorKey(dir)
	if err != nil {
		return nil, err
	}
	a := &agent{dir: dir, url: cfg.Gateway.URL, key: key, agentKey: agentKey(dir), installID: cfg.Gateway.InstallID,
		q: agentDeps.newQueue(cfg.Gateway.URL, key), mu: mu, out: io.Stdout, errOut: io.Stderr, log: log}
	if a.installID != "" {
		a.logInstallID()
		return a, nil
	}
	b := backoff{}
	for {
		id, err := a.q.InstallID(ctx)
		if ctx.Err() != nil {
			return nil, nil
		}
		if err == nil && id != "" {
			a.installID = id
			a.logInstallID()
			break
		}
		if err == nil {
			err = errors.New("the gateway sent an empty install id")
		}
		d := b.next()
		a.logf(ctx, slog.LevelWarn, "could not reach the gateway at %s to read its install id: %s Trying again in %s.", a.url, sentence(err), d)
		agentDeps.sleep(ctx, d)
	}
	if err := saveAgentInstallID(dir, a.installID); err != nil {
		a.logf(ctx, slog.LevelWarn, "%s The install id is kept in memory for now.", sentence(err))
	} else {
		a.logf(ctx, slog.LevelInfo, "saved the gateway's install id in %s", filepath.Join(dir, "hatchyard.yaml"))
	}
	return a, nil
}

func saveAgentInstallID(dir, id string) error {
	in, err := config.LoadInstall(dir)
	if err != nil {
		return err
	}
	in.Gateway.InstallID = id
	return config.SaveInstall(dir, in)
}

// logInstallID makes every later line of the agent, and every Sentry event
// from it, carry the gateway's install id.
func (a *agent) logInstallID() {
	if a.log == nil {
		a.log = slog.Default()
	}
	a.log = a.log.With(slog.String("install_id", a.installID))
}

// logf writes one line of the agent's own to stderr (the journal under
// systemd), through obs: a request's lines carry its install_request,
// request_id, trace_id, kind, app and recipe from ctx. It is never handed
// the operator key.
func (a *agent) logf(ctx context.Context, level slog.Level, format string, args ...any) {
	log := a.log
	if log == nil {
		log = slog.Default()
	}
	log.Log(ctx, level, fmt.Sprintf(format, args...))
}

// requestContext is ctx carrying req's ID (install_request), its trace ID,
// the request ID of the request that queued it (request_id), and what it
// is about (kind, app, recipe): the agent's lines about req carry them,
// and its calls to the gateway, its reports included, send the trace ID
// as traceparent and the request ID as X-Request-ID. A request from an
// older gateway has neither; one that is not well formed is left out,
// never passed on.
func requestContext(ctx context.Context, req gateway.InstallRequest) context.Context {
	if _, ok := obs.ParseTraceparent(obs.Traceparent(req.TraceID)); ok {
		ctx = obs.WithTrace(ctx, req.TraceID)
	}
	ctx = obs.WithRequestID(ctx, req.RequestID)
	attrs := []slog.Attr{slog.String("install_request", req.ID), slog.String("kind", gateway.InstallKind(req))}
	if req.App != "" {
		attrs = append(attrs, slog.String("app", req.App))
	}
	switch {
	case req.Recipe != "":
		attrs = append(attrs, slog.String("recipe", req.Recipe))
	case req.Template != nil:
		attrs = append(attrs, slog.String("recipe", req.Template.Template))
	}
	return obs.WithAttrs(ctx, attrs...)
}

// scrub takes the operator key and secret-looking tokens out of text the
// agent passes on.
func (a *agent) scrub(s string) string {
	if a.key != "" {
		s = strings.ReplaceAll(s, a.key, "[redacted]")
	}
	if a.agentKey != "" {
		s = strings.ReplaceAll(s, a.agentKey, "[redacted]")
	}
	return cluster.ScrubLog(s)
}

// loop takes requests until ctx ends.
func (a *agent) loop(ctx context.Context) {
	a.logf(ctx, slog.LevelInfo, "waiting for install requests from %s", a.url)
	b := backoff{}
	for ctx.Err() == nil {
		obs.Safely(ctx, "the backup round", func() { a.maybeBackup(ctx) })
		obs.Safely(ctx, "the count of database connections", func() { a.maybeCountConnections(ctx) })
		obs.Safely(ctx, "the look at the data disk", func() { a.maybeReportDataDisk(ctx) })
		obs.Safely(ctx, "the retiring of unused shared databases", func() { a.maybeRetireShared(ctx) })
		obs.Safely(ctx, "the setup record", func() { a.maybeWriteRecord(ctx) })
		obs.Safely(ctx, "the check-in with the console", func() { a.maybeCheckIn(ctx) })
		req, ok, err := a.q.NextInstall(ctx, agentWait)
		if ctx.Err() != nil {
			break
		}
		if err != nil {
			d := b.next()
			a.logf(ctx, slog.LevelWarn, "could not reach the gateway at %s: %s Trying again in %s.", a.url, sentence(err), d)
			agentDeps.sleep(ctx, d)
			continue
		}
		b.reset()
		if !a.reached {
			a.reached = true
			a.confirmUpgrade(ctx)
		}
		if ok {
			rctx := requestContext(ctx, req)
			// A panic is logged with its stack and the request reported
			// failed; the agent takes the next one.
			if obs.Safely(rctx, "the request "+req.ID, func() { a.handle(rctx, req) }) {
				a.finish(rctx, req.ID, "failed", "The agent stopped this request unexpectedly; the agent's log on the box has the details. Queue it again.", true)
			}
			a.recordDue = true
		}
		if a.restartInto != "" {
			// An upgrade put a new hatchyard in place and is reported: the
			// agent restarts into it before it takes anything else.
			break
		}
		if a.parked {
			// The server is parked: k3s, the gateway and the data disk
			// are gone until it is started again.
			break
		}
	}
	a.logf(ctx, slog.LevelInfo, "stopping")
}

// confirmUpgrade removes the upgrade marker once the agent reached the
// gateway: the program it runs works, and is kept.
func (a *agent) confirmUpgrade(ctx context.Context) {
	m, _ := loadUpgradeMarker(a.dir)
	cleared, err := clearUpgradeMarker(a.dir)
	if err != nil {
		a.logf(ctx, slog.LevelWarn, "could not remove %s: %s", upgradeMarkerFile, sentence(err))
		return
	}
	if cleared && m != nil {
		a.logf(ctx, slog.LevelInfo, "hatchyard %s started and reached the gateway: the upgrade to it is kept", m.Version)
	}
}

// handle checks, runs and reports one request. ctx carries the request's
// IDs (requestContext).
func (a *agent) handle(ctx context.Context, req gateway.InstallRequest) {
	switch req.Kind {
	case "recipe":
		a.logf(ctx, slog.LevelInfo, "request %s: %s app %s (%s)", req.ID, req.Action, req.App, req.Recipe)
	case "template":
		a.logf(ctx, slog.LevelInfo, "request %s: %s template install %s", req.ID, req.Action, req.App)
	case "backup":
		a.logf(ctx, slog.LevelInfo, "request %s: backup %s %s", req.ID, req.Action, req.Set["item"])
	case "upgrade":
		a.logf(ctx, slog.LevelInfo, "request %s: upgrade hatchyard to %q", req.ID, upgradeVersionOf(req))
	case "park":
		a.logf(ctx, slog.LevelInfo, "request %s: park this server, reporting to %s", req.ID, reportHostOf(parkReportURLOf(req)))
	case "policy":
		a.logf(ctx, slog.LevelInfo, "request %s: policy retain_days %q, visible_days %q, max_size %q, cookie_zone %q", req.ID, req.Set[gateway.PolicyRetainDays], req.Set[gateway.PolicyVisibleDays], req.Set[gateway.PolicyMaxSize], req.Set[gateway.PolicyCookieZone])
	default:
		a.logf(ctx, slog.LevelInfo, "request %s: %s %s", req.ID, req.Action, req.Bundle)
	}
	if req.InstallID != a.installID {
		a.finish(ctx, req.ID, "failed", "This request is for another Hatchyard install: its install id does not match this box's, so nothing was run.", true)
		return
	}
	done, err := loadAgentDone(a.dir)
	if err != nil {
		a.logf(ctx, slog.LevelError, "%s", sentence(err))
	}
	for _, e := range done {
		if e.ID == req.ID {
			state := e.State
			if state != "done" {
				state = "failed"
			}
			a.finish(ctx, req.ID, state, "This request was already handled on this box, so it was not run again.", false)
			return
		}
	}
	if reason := a.check(req); reason != "" {
		a.finish(ctx, req.ID, "failed", reason, true)
		return
	}
	a.blocks = nil
	state, msg, stopped := a.execute(ctx, req)
	if stopped {
		a.logf(ctx, slog.LevelInfo, "stopping: request %s is left running; the gateway hands it out again when its lease ends", req.ID)
		return
	}
	if req.Kind == "park" {
		a.finishPark(ctx, req, state, msg)
		return
	}
	a.finishWithin(ctx, req.ID, state, msg, true, reportPatience(req))
}

// check refuses a request this agent must not run, saying why. Nothing is
// taken from the request but action, bundle, set and purge.
func (a *agent) check(req gateway.InstallRequest) string {
	switch req.Kind {
	case "recipe":
		if req.Template != nil {
			return "A recipe request carries no template plan, so nothing was run."
		}
		return a.checkRecipe(req)
	case "template":
		return a.checkTemplate(req)
	case "backup":
		if req.Template != nil {
			return "A backup request carries no template plan, so nothing was run."
		}
		return a.checkBackup(req)
	case "policy":
		return a.checkPolicy(req)
	case "upgrade":
		return a.checkUpgrade(req)
	case "park":
		return a.checkPark(req)
	case "", "bundle":
		if req.Template != nil {
			return "A building block request carries no template plan, so nothing was run."
		}
	default:
		return fmt.Sprintf("The request kind %q is not one this agent knows (bundle, recipe, template, backup, policy, upgrade or park), so nothing was run.", req.Kind)
	}
	switch req.Action {
	case "add", "upgrade", "remove":
	default:
		return fmt.Sprintf("The action %q is not one this agent knows (add, upgrade or remove), so nothing was run.", req.Action)
	}
	if req.Purge && req.Action != "remove" {
		return "purge is only allowed with remove, so nothing was run."
	}
	cat, err := bundles.NewCatalog(catalogFS)
	if err != nil {
		return fmt.Sprintf("The tool catalog built into hatchyard is broken (%v); this is a bug in hatchyard.", err)
	}
	if _, _, err := cat.Get(req.Bundle); err != nil {
		return fmt.Sprintf("There is no tool called %q in the hatchyard on this box. If the console's catalog is newer, update hatchyard on the box, then queue the request again.", req.Bundle)
	}
	if len(req.Set) == 0 {
		return ""
	}
	if req.Action != "add" {
		return fmt.Sprintf("Settings are only taken with add; %s uses the settings %s was installed with. Nothing was run.", req.Action, req.Bundle)
	}
	declared, err := cat.SetKeys(req.Bundle)
	if err != nil {
		return fmt.Sprintf("The settings of %s could not be read (%v); this is a bug in hatchyard.", req.Bundle, err)
	}
	keys := make([]string, 0, len(req.Set))
	for k := range req.Set {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		// The same checks as --set: the flag's own, then Render's.
		one := setFlag{}
		if err := one.Set(k + "=" + req.Set[k]); err != nil {
			return sentence(err) + " Nothing was run."
		}
		if _, ok := one[k]; !ok || !bundles.ValidSetKey(k) {
			return fmt.Sprintf("invalid --set key %q: keys start with a letter and use only letters, digits, '.', '_' and '-'. Nothing was run.", k)
		}
		if !slices.Contains(declared, k) {
			known := "none"
			if len(declared) > 0 {
				known = strings.Join(declared, ", ")
			}
			return fmt.Sprintf("%s has no setting called %s, so nothing was run. Its settings: %s.", req.Bundle, k, known)
		}
	}
	return ""
}

// execute runs a checked request, sending a heartbeat with the latest
// output line every agentHeartbeat. stopped is true when ctx ended during
// the run: the request is then left for its lease.
func (a *agent) execute(ctx context.Context, req gateway.InstallRequest) (state, msg string, stopped bool) {
	c := newCapture(a.mu, a.scrub)
	runIO := IO{Stdout: c.writer(a.out), Stderr: c.writer(a.errOut)}
	start := func() (context.Context, context.CancelFunc) { return context.WithCancel(ctx) }

	tick, stopTick := agentDeps.ticker(agentHeartbeat)
	quit := make(chan struct{})
	var wg sync.WaitGroup
	// stopBeats ends the heartbeats; deferred too, so a panic in the run
	// does not leave them going.
	stopBeats := sync.OnceFunc(func() {
		close(quit)
		wg.Wait()
		stopTick()
	})
	defer stopBeats()
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-quit:
				return
			case <-tick:
				u := gateway.InstallUpdate{State: "running", Progress: capHead(c.lastLine(), agentMaxProgress)}
				rctx, cancel := context.WithTimeout(ctx, agentReportTimeout)
				_, err := a.q.ReportInstall(rctx, req.ID, u)
				cancel()
				if err != nil && ctx.Err() == nil {
					a.logf(ctx, slog.LevelWarn, "could not send a heartbeat for request %s: %s", req.ID, sentence(err))
				}
			}
		}
	}()

	var err error
	// summary, when set, is the whole message of a request that went well.
	var summary string
	switch {
	case req.Kind == "policy":
		rctx, cancel := start()
		summary, err = a.runPolicyRequest(rctx, runIO, req)
		cancel()
	case req.Kind == "upgrade":
		rctx, cancel := start()
		summary, err = a.runUpgradeRequest(rctx, runIO, req)
		cancel()
	case req.Kind == "park":
		rctx, cancel := start()
		summary, err = a.runParkRequest(rctx, runIO, req)
		cancel()
	case req.Kind == "recipe" || req.Kind == "template":
		rctx, cancel := start()
		err = a.runRecipe(rctx, runIO, req)
		cancel()
	case req.Kind == "backup":
		rctx, cancel := start()
		err = a.runBackupRequest(rctx, runIO, req)
		cancel()
	case req.Action == "add":
		err = addBundle(start, runIO, a.dir, req.Bundle, req.Set)
	case req.Action == "upgrade":
		err = upgradeOne(start, runIO, a.dir, req.Bundle)
	case req.Action == "remove":
		err = removeBundle(start, runIO, a.dir, req.Bundle, req.Purge, true, false)
	}
	stopBeats()

	if err != nil && ctx.Err() != nil {
		c.flush()
		return "", "", true
	}
	if err != nil {
		if errors.Is(err, errInstallerBusy) {
			c.flush()
			a.logf(ctx, slog.LevelWarn, "%s", sentence(err))
			return "failed", agentBusyMessage + " The lock file is " + filepath.Join(a.dir, lockFile) + ". If nothing else is running on the box, delete that file and try again.", false
		}
		// The output so far, before the error is added to it: a failure
		// that carries the tail has the error in its message already.
		c.flush()
		tail := c.tail()
		fmt.Fprintln(runIO.Stderr, "hatchyard: "+err.Error())
		c.flush()
		var rf *requestFailure
		if errors.As(err, &rf) {
			if rf.tail {
				return "failed", withOutputTail(rf.msg, tail), false
			}
			return "failed", rf.msg, false
		}
		return "failed", c.tail(), false
	}
	c.flush()
	if summary != "" {
		return "done", summary, false
	}
	return "done", c.tail(), false
}

// withOutputTail is msg followed by the end of the run's output, cut so
// that the whole fits in a report with msg kept whole.
func withOutputTail(msg, tail string) string {
	const head = "\n\nThe end of the output:\n"
	room := agentMaxMessage - len(msg) - len(head)
	if tail == "" || room <= 0 {
		return msg
	}
	return msg + head + capTail(tail, room)
}

// finish records a finished request (when record) and reports its final
// state. A 409 means the request was already finished elsewhere, after its
// lease ran out; it stays recorded here.
func (a *agent) finish(ctx context.Context, id, state, msg string, record bool) {
	a.finishWithin(ctx, id, state, msg, record, 0)
}

// finishWithin is finish, trying the report agentReportTries times and,
// beyond that, until the waits between tries add up to patience: a request
// that restarts the gateway is reported once the gateway is back. The
// bound keeps a gateway that never comes back from holding the agent.
func (a *agent) finishWithin(ctx context.Context, id, state, msg string, record bool, patience time.Duration) {
	if record {
		if err := recordAgentDone(a.dir, agentDoneEntry{ID: id, State: state}); err != nil {
			a.logf(ctx, slog.LevelError, "%s", sentence(err))
		}
	}
	u := gateway.InstallUpdate{State: state, Message: capTail(msg, agentMaxMessage), Blocks: a.blocks}
	a.blocks = nil
	b := backoff{}
	var waited time.Duration
	for try := 1; ; try++ {
		// The report is sent even when the agent is stopping.
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), agentReportTimeout)
		_, err := a.q.ReportInstall(rctx, id, u)
		cancel()
		switch {
		case err == nil:
			if state == "failed" {
				a.logFailed(ctx, id, msg)
				return
			}
			a.logf(ctx, slog.LevelInfo, "request %s: %s", id, state)
			return
		case errors.Is(err, client.ErrConflict):
			a.logf(ctx, slog.LevelWarn, "request %s was already handled elsewhere (the gateway says: %s); it is recorded here as finished", id, strings.TrimSuffix(sentence(err), "."))
			return
		case errors.Is(err, client.ErrNotFound):
			a.logf(ctx, slog.LevelWarn, "the gateway no longer knows request %s, so its result (%s) was not reported", id, state)
			return
		case (try >= agentReportTries && waited >= patience) || ctx.Err() != nil:
			a.logf(ctx, slog.LevelError, "could not report request %s as %s: %s If the gateway hands it out again, it is acknowledged without running again.", id, state, sentence(err))
			return
		}
		d := b.next()
		waited += d
		a.logf(ctx, slog.LevelWarn, "could not report request %s as %s: %s Trying again in %s.", id, state, sentence(err), d)
		agentDeps.sleep(ctx, d)
	}
}

// maxLoggedFailure is how much of a failed request's message its log line
// carries: the end, where the reason is.
const maxLoggedFailure = 1000

// logFailed writes the Error line of a request that failed: ctx carries
// what it was about (requestContext); the line adds the install and the
// end of the message, scrubbed.
func (a *agent) logFailed(ctx context.Context, id, msg string) {
	log := a.log
	if log == nil {
		log = slog.Default()
	}
	log.ErrorContext(ctx, fmt.Sprintf("request %s: failed", id), "install", a.installID, "err", a.scrub(capTail(msg, maxLoggedFailure)))
}

// backoff is 2s doubling to 60s.
type backoff struct{ d time.Duration }

func (b *backoff) next() time.Duration {
	if b.d == 0 {
		b.d = agentBackoffMin
	} else {
		b.d = min(2*b.d, agentBackoffMax)
	}
	return b.d
}

func (b *backoff) reset() { b.d = 0 }

// capHead is s cut to at most n bytes, on a character boundary.
func capHead(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[:n]
	for !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}

// capTail is the last n bytes of s at most, on a character boundary.
func capTail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[len(s)-n:]
	for !utf8.ValidString(s) {
		s = s[1:]
	}
	return s
}

// capture passes an install's output through, line by line and scrubbed,
// and keeps its last line (the heartbeat's progress) and its tail (the
// final message).
type capture struct {
	mu      *sync.Mutex
	scrub   func(string) string
	last    string
	lines   []string
	writers []*captureWriter
}

type captureWriter struct {
	c    *capture
	sink io.Writer
	buf  []byte
}

func newCapture(mu *sync.Mutex, scrub func(string) string) *capture {
	return &capture{mu: mu, scrub: scrub}
}

// writer is a writer whose lines go, scrubbed, to sink.
func (c *capture) writer(sink io.Writer) io.Writer {
	w := &captureWriter{c: c, sink: sink}
	c.writers = append(c.writers, w)
	return w
}

func (w *captureWriter) Write(p []byte) (int, error) {
	w.c.mu.Lock()
	defer w.c.mu.Unlock()
	w.buf = append(w.buf, p...)
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			break
		}
		w.c.line(w.sink, string(w.buf[:i]))
		w.buf = w.buf[i+1:]
	}
	return len(p), nil
}

// line handles one whole line; the caller holds mu.
func (c *capture) line(sink io.Writer, s string) {
	s = c.scrub(strings.TrimRight(s, "\r"))
	fmt.Fprintln(sink, s)
	if strings.TrimSpace(s) == "" {
		return
	}
	c.last = s
	c.lines = append(c.lines, s)
	if len(c.lines) > agentTailLines {
		c.lines = c.lines[len(c.lines)-agentTailLines:]
	}
}

// flush passes on what is left of unfinished lines.
func (c *capture) flush() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, w := range c.writers {
		if len(w.buf) > 0 {
			c.line(w.sink, string(w.buf))
			w.buf = nil
		}
	}
}

func (c *capture) lastLine() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.last
}

func (c *capture) tail() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return strings.Join(c.lines, "\n")
}

// agentDoneEntry is one finished request.
type agentDoneEntry struct {
	ID    string `json:"id"`
	State string `json:"state"`
}

type agentDoneList struct {
	Finished []agentDoneEntry `json:"finished"`
}

// loadAgentDone reads the finished requests, oldest first. A missing file
// is an empty list.
func loadAgentDone(dir string) ([]agentDoneEntry, error) {
	path := filepath.Join(dir, agentDoneFile)
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("could not read %s: %v", path, err)
	}
	var l agentDoneList
	if err := json.Unmarshal(b, &l); err != nil {
		return nil, fmt.Errorf("%s is not valid, so requests run before may run again; it is rewritten after the next request", path)
	}
	return l.Finished, nil
}

// recordAgentDone adds e to the finished requests, keeping the newest
// agentDoneKeep, in a file only its owner can read.
func recordAgentDone(dir string, e agentDoneEntry) error {
	list, _ := loadAgentDone(dir)
	list = slices.DeleteFunc(list, func(x agentDoneEntry) bool { return x.ID == e.ID })
	list = append(list, e)
	if len(list) > agentDoneKeep {
		list = list[len(list)-agentDoneKeep:]
	}
	b, err := json.MarshalIndent(agentDoneList{Finished: list}, "", "  ")
	if err != nil {
		return fmt.Errorf("could not encode the finished requests: %v", err)
	}
	return writeFile0600(filepath.Join(dir, agentDoneFile), append(b, '\n'))
}

// agentInstall writes the systemd unit and enables it. Running it again is
// safe: an unchanged unit is left alone, a changed one is replaced and the
// service restarted.
func agentInstall(args []string, io IO) int {
	fs := newFlagSet("agent install", io)
	var f installFlags
	f.bind(fs)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		return fail2(io, fmt.Sprintf("agent install does not take %q; for example: sudo hatchyard agent install", fs.Arg(0)))
	}
	unitPath := agentDeps.unitPath
	if agentDeps.goos() != "linux" {
		return fail(io, errors.New("hatchyard agent install sets up a systemd service, which needs Linux. On this machine, run the agent in the foreground instead: hatchyard agent"))
	}
	if agentDeps.euid() != 0 {
		return fail(io, fmt.Errorf("hatchyard agent install writes %s and starts a service, so it needs root. Run: sudo hatchyard agent install", unitPath))
	}
	dir := f.dir
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	cfg, err := config.LoadInstall(dir)
	if err != nil {
		return fail(io, err)
	}
	if _, err := operatorKey(dir); err != nil {
		return fail(io, err)
	}
	// The service cannot see home folders (ProtectHome).
	for _, p := range []string{dir, cfg.Kubeconfig} {
		if underHome(p) {
			return fail(io, fmt.Errorf("the agent service cannot read %s, because it runs without access to home folders. Keep the install's files outside /home and /root (for example in /etc/hatchyard), then run again: sudo hatchyard agent install", p))
		}
	}
	exe, err := agentDeps.executable()
	if err != nil {
		return fail(io, fmt.Errorf("could not find where this hatchyard program is (%v). Run it by its full path, for example: sudo /usr/local/bin/hatchyard agent install", err))
	}
	for _, p := range []string{exe, dir} {
		if strings.ContainsAny(p, "\n\r$") {
			return fail(io, fmt.Errorf("the path %q has a character a systemd unit cannot hold. Move it to a plain path, then run again: sudo hatchyard agent install", p))
		}
	}
	// HATCHYARD_SENTRY_DSN set means use it ("" turns reporting off); unset
	// keeps what the agent has now, so a rerun does not drop it.
	envPath := filepath.Join(dir, agentEnvFile)
	old, readErr := os.ReadFile(unitPath)
	dsn, set := os.LookupEnv("HATCHYARD_SENTRY_DSN")
	if err := obs.CheckDSN(dsn); err != nil {
		return fail2(io, err.Error())
	}
	if !set {
		dsn = currentAgentDSN(envPath, string(old))
	}
	envChanged, err := writeAgentEnv(envPath, dsn)
	if err != nil {
		return fail(io, fmt.Errorf("%s Then run again: sudo hatchyard agent install", sentence(err)))
	}
	ensureSSHTrustDir()
	unit := agentUnit(exe, dir)

	changed := readErr != nil || string(old) != unit
	if changed {
		if err := writeFile0600(unitPath, []byte(unit)); err != nil {
			return fail(io, fmt.Errorf("%s Then run again: sudo hatchyard agent install", sentence(err)))
		}
		if err := os.Chmod(unitPath, 0o644); err != nil {
			return fail(io, fmt.Errorf("could not make %s readable: %v. Then run again: sudo hatchyard agent install", unitPath, err))
		}
		fmt.Fprintf(io.Stdout, "Wrote %s.\n", unitPath)
	} else {
		fmt.Fprintf(io.Stdout, "%s is already up to date.\n", unitPath)
	}
	steps := [][]string{{"daemon-reload"}, {"enable", "--now", agentUnitName}}
	if (changed || envChanged) && readErr == nil {
		// enable --now leaves a running service alone; a new unit or settings need a restart.
		steps = append(steps, []string{"restart", agentUnitName})
	}
	for _, argv := range steps {
		if err := agentDeps.systemctl(argv...); err != nil {
			return fail(io, fmt.Errorf("systemctl %s failed: %s Check that systemd runs on this box, then run again: sudo hatchyard agent install", strings.Join(argv, " "), sentence(err)))
		}
	}
	fmt.Fprintf(io.Stdout, "%s is enabled and running, and starts again after a reboot.\nIt runs the installs queued in the console, as root, and only connects to %s.\nSee what it does with: journalctl -u %s -f\n", agentUnitName, cfg.Gateway.URL, agentUnitName)
	return 0
}

// agentEnvFile holds the agent's HATCHYARD_SENTRY_DSN, in the config folder,
// readable by root only. The unit reads it with EnvironmentFile.
const agentEnvFile = "agent.env"

const agentDSNVar = "HATCHYARD_SENTRY_DSN"

// currentAgentDSN is the DSN the agent has now: from its env file, else from
// an Environment= line of a unit an earlier version wrote. A value that fails
// obs.CheckDSN is not reused.
func currentAgentDSN(envPath, unit string) string {
	var cands []string
	if b, err := os.ReadFile(envPath); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			if v, ok := strings.CutPrefix(strings.TrimSpace(line), agentDSNVar+"="); ok {
				cands = append(cands, v)
			}
		}
	}
	for _, line := range strings.Split(unit, "\n") {
		line, ok := strings.CutPrefix(strings.TrimSpace(line), "Environment=")
		if !ok {
			continue
		}
		line = strings.TrimSuffix(strings.TrimPrefix(line, `"`), `"`)
		if v, ok := strings.CutPrefix(line, agentDSNVar+"="); ok {
			cands = append(cands, strings.ReplaceAll(v, "%%", "%"))
		}
	}
	for _, v := range cands {
		if v != "" && obs.CheckDSN(v) == nil {
			return v
		}
	}
	return ""
}

// writeAgentEnv makes the agent's env file hold dsn (0600), or removes it
// when dsn is empty. It reports whether anything changed.
func writeAgentEnv(path, dsn string) (bool, error) {
	old, err := os.ReadFile(path)
	if dsn == "" {
		if err != nil {
			return false, nil
		}
		return true, os.Remove(path)
	}
	want := agentDSNVar + "=" + dsn + "\n"
	if err == nil && string(old) == want {
		return false, nil
	}
	return true, writeFile0600(path, []byte(want))
}

// agentUnit is the systemd unit that runs the agent. Its Sentry address, if
// any, comes from the env file, so the world-readable unit never holds it.
func agentUnit(exe, dir string) string {
	// With the program in its own folder (programLayout.dir), the service
	// may write that folder, where an upgrade request puts a new hatchyard,
	// and each start first runs the check that puts the one from before
	// back when a new one does not start (agent_rollback.go). Its "-" lets
	// the start go on when there is no program from before. A program
	// anywhere else, such as /usr/local/bin, stays read-only.
	// The service may also write /etc/ssh/hatchyard (made when the unit is
	// written, by ensureSSHTrustDir) and /etc/ssh/sshd_config.d, and nothing
	// else of /etc/ssh: support sign-in (agent_ssh.go).
	rw, pre := systemdArg(dir), ""
	if bin := path.Dir(filepath.ToSlash(exe)); bin == filepath.ToSlash(programLayout.dir) {
		rw += " " + systemdArg(bin)
		pre = "ExecStartPre=-" + systemdArg(bin+"/"+previousProgram) + " agent check-upgrade --config-dir " + systemdArg(dir) + "\n"
	}
	return fmt.Sprintf(`[Unit]
Description=Hatchyard installer agent (runs the installs queued in the console)
Wants=network-online.target
After=network-online.target

[Service]
%sExecStart=%s agent --config-dir %s
Restart=always
RestartSec=10
User=root
NoNewPrivileges=yes
ProtectSystem=full
ProtectHome=yes
PrivateTmp=yes
ReadWritePaths=%s
ReadWritePaths=-/etc/ssh/hatchyard -/etc/ssh/sshd_config.d
Environment=XDG_CACHE_HOME=/var/cache
EnvironmentFile=-%s

[Install]
WantedBy=multi-user.target
`, pre, systemdArg(exe), systemdArg(dir), rw, systemdArg(filepath.Join(dir, agentEnvFile)))
}

// systemdArg writes s as one word of a systemd unit line: % and $ doubled
// so they are not expanded, and quoted when it holds a space, a quote or a
// backslash.
func systemdArg(s string) string {
	s = strings.NewReplacer("%", "%%", "$", "$$").Replace(s)
	if !strings.ContainsAny(s, " \t\"'\\;") {
		return s
	}
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

// underHome reports whether p is inside a folder the service cannot see.
func underHome(p string) bool {
	p = filepath.ToSlash(p)
	for _, h := range []string{"/home", "/root", "/run/user"} {
		if p == h || strings.HasPrefix(p, h+"/") {
			return true
		}
	}
	return false
}
