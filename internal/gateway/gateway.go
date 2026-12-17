package gateway

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hatch-work/hatchyard/internal/config"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
	"github.com/hatch-work/hatchyard/internal/recipes"
	"github.com/hatch-work/hatchyard/internal/templates"
)

// Options tunes a Gateway. Zero values are the defaults from the spec.
type Options struct {
	// Secrets encrypts bundle secrets. nil means secrets cannot be stored
	// (tests that do not need them).
	Secrets *Secrets
	// CallsPerMinute per key; 0 means 600.
	CallsPerMinute int
	// OnAuditError is told when an audit row could not be written.
	OnAuditError func(error)
	// UpstreamTimeout bounds one tool call; 0 means 60 s.
	UpstreamTimeout time.Duration
	// Now is the clock for install-request leases; nil means time.Now.
	Now func() time.Time
	// InstallPollInterval is how often a waiting GET /api/installs/next
	// looks for expired leases; 0 means 1 s.
	InstallPollInterval time.Duration
	// RecipeFS is the recipe catalog apps may use; nil means the recipes
	// built into the binary.
	RecipeFS fs.FS
	// Domain is the stack's own domain (HATCHYARD_DOMAIN). An app domain
	// equal to it or under it is refused, as the engine refuses it; empty
	// leaves that check to the engine alone.
	Domain string
	// SetupTarget is where the setup proxy sends a session's requests:
	// host:port of the app's Service. nil means the Service's cluster DNS
	// name (tests point it at a fake app).
	SetupTarget func(namespace, service string, port int) string
	// IP is the server's address in IP mode (HATCHYARD_IP), with Domain
	// empty: the gateway answers on ports of the server, not on names.
	// The setup proxy then has a listener of its own (SetupHandler), and
	// building blocks, apps and templates are refused until IP mode has
	// them.
	IP string
	// SetupURL is the setup proxy's address in IP mode
	// (HATCHYARD_SETUP_URL), such as http://127.0.0.1:8081: the start of
	// the links CreateSetupSession hands out.
	SetupURL string
	// AuditRetainDays is how many days of audit log Prune keeps; 0 means
	// DefaultRetainDays (90).
	AuditRetainDays int
	// AuditVisibleDays is how many days of audit log the API shows
	// (audit.visible_days), 1 to the retained days; 0 means all of them.
	AuditVisibleDays int
	// CookieZone is the cookie zone in force on this server
	// (HATCHYARD_COOKIE_ZONE): the shared parent domain whose cookies
	// Traefik drops. Empty means the cookie filter is off. The installer
	// sets it only once the filter is on.
	CookieZone string
	// Version is the Hatchyard release the gateway runs, such as v0.3.12,
	// or dev for a local build: hatchyard version's value.
	Version string
	// Runtime is where the apps run: RuntimeKubernetes (also "") or
	// RuntimeDocker (the Docker edition). GET /api/install reports it, so
	// the console and tool words can say what this server has.
	Runtime string
	// UploadStagingDir is where upload sessions keep their files until they
	// are finished (sites_upload_sessions.go): <data dir>/upload-staging
	// (UploadStagingDirName), emptied when the gateway starts. Empty means
	// no upload sessions: files go in one call.
	UploadStagingDir string
	// ArchiveDir is where Prune writes the rows it removes, as usage
	// metadata (archive.go): <data dir>/archive. Empty means rows older
	// than the retained days are deleted without an archive (tests and
	// development only; hatchyard serve always sets it).
	ArchiveDir string
	// ArchiveKey is the per-server secret the archive's key name hashes
	// are made with (HMAC-SHA256). Required with ArchiveDir.
	ArchiveKey []byte
	// MaxSize is the biggest size an app may be given (apps.max_size in
	// the policy): small, medium or large. Empty means large.
	MaxSize string
	// ProblemAfter is how long a problem must last before the health
	// check sends it to Sentry; 0 means DefaultProblemAfter (15m).
	ProblemAfter time.Duration
	// MaxApps is the most apps the workspace holds, a ceiling only against
	// runaway installs (room on the server is the real limit); 0 means
	// DefaultMaxApps.
	MaxApps int
	// HealthEvery is how often RunHealth looks; 0 means one minute.
	HealthEvery time.Duration
	// TokenHTTP is the client the trusted issuer's JWKS is fetched with;
	// nil means a 10 s client that follows no redirects. Tests that run a
	// console in the same process set their own.
	TokenHTTP *http.Client
}

// Gateway is the in-process heart of the service: the registry, keys, grants,
// secrets and audit, over one store.
type Gateway struct {
	store   *store.Store
	secrets *Secrets
	opts    Options

	api      http.Handler // the operator API, set by newAPI
	limiters limiters
	// serverSources are ranges an app's list of networks may not name
	// (SetServerSources, Docker edition only). Set before serving.
	serverSources []netip.Prefix
	// anonSeen samples audit rows for unauthenticated requests: one per
	// address per anonWindow, so the internet cannot fill the log.
	anonSeen sync.Map // remote address -> time.Time
	// auditBroken makes every audited call refuse (tests; a failing store does
	// the same through Record's error).
	auditBroken atomic.Bool

	mu        sync.RWMutex
	bundles   map[string]Bundle // by bundle name
	tools     map[string]Tool   // by tool name, with Handler when registered in-process
	executors map[string]Executor

	// The install queue (installs.go).
	installID   string
	catalog     map[string]bool // bundle names in the embedded catalog
	wakeMu      sync.Mutex
	installWake chan struct{} // closed and replaced when a request is queued
	// hold is the workspace hold in force (hold.go): "", unpaid or ended.
	hold atomic.Pointer[string]
	// sitesTiming is how sites.publish waits (sites.go); zero is the
	// defaults, tests set it shorter.
	sitesTiming siteTiming
	// issuer is the trusted issuer of access tokens (tokens.go), nil for
	// none; jwks caches its signing keys, fetched with tokenHTTP (nil
	// means newTokenHTTP; tests set their own).
	issuer    atomic.Pointer[TrustedIssuer]
	jwks      jwksCache
	tokenHTTP *http.Client
	// giteaDefaults caches repositories' default branches for the
	// gitea:propose guard (gitea_guard.go); lookupIP resolves a migration's
	// host (nil means the system resolver; tests set their own).
	giteaDefaults defaultBranches
	lookupIP      func(ctx context.Context, host string) ([]netip.Addr, error)

	// The recipes apps may use (apps.go).
	recipeFS fs.FS
	recipes  map[string]*recipes.Recipe
	appsMu   sync.Mutex // one app create at a time, for the cap
	// ctlMu makes a stop, a start or a restart of an app (appctl.go) and
	// the queueing of a request (queueInstall) one at a time: a request
	// never slips in between a stop's check that nothing runs and the
	// stop itself. Taken before sleep.mu, and after appsMu.
	ctlMu sync.Mutex
	// hostsInUse reads the cluster's Ingress hosts (SetHostsInUse), or nil.
	hostsInUse atomic.Pointer[hostLister]
	// room reads the server's room for new apps (SetRoomCluster), or nil.
	room atomic.Pointer[roomReader]

	// Private setup sessions for manual apps (setup.go).
	setup setupState
	// The templates template installs may use (templates.go).
	templates map[string]*templates.Template
	// buildHook is the build queue's webhook handler (builds.go), or nil.
	buildHook http.Handler
	// toolDone is told the name of every tool call that succeeded
	// (builds.go), or nil.
	toolDone func(tool string)
	// Sleeping apps and their waker (sleep.go, waker.go).
	sleep sleepState
	// The health check's problems (health.go).
	health healthState
	// An app's own logs (applogs.go) and its traffic (traffic.go), with
	// its bytes per day waiting to be written (traffic_days.go).
	logs        appLogState
	traffic     trafficState
	trafficDays trafficDays
	// What an app uses now (resources.go).
	usage usageState
	// The call archive (archive.go).
	archive archiveState
	// Template installs and removes an AI asked for (templates_run.go).
	tmplRuns templateRunState
	// Repositories being copied for template installs, and how a copied
	// repository's settings are changed in Gitea (templates_import.go).
	tmplImports importState
	// Uploads of a website's files being committed now (templates_upload.go).
	uploads uploadGate
	// uploadSessions are the uploads sent in parts.
	uploadSessions uploadSessions
	// repoLocks serialise the gateway's commits per repository (repoLock).
	repoLocks repoLocks
	// The front door of private apps (door.go).
	door doorState
	// Per-member app accounts (appaccounts.go).
	accts appAccountsState
	// bg counts the goroutines the gateway starts on its own
	// (goBackground); WaitBackground waits for them.
	bg sync.WaitGroup
	// The environment of built components (env.go).
	env envRuntime
	// The uptime probe of apps' addresses (probe.go).
	probe probeState
	// The change queue (changes.go).
	chg changeState
	// The team's private network (network.go).
	net networkState
	// The registry's image cleanup (imagegc.go).
	imageGC imageGCState
}

// New builds a Gateway over an open store and loads the registered bundles.
func New(s *store.Store, opts Options) (*Gateway, error) {
	if opts.CallsPerMinute == 0 {
		opts.CallsPerMinute = 600
	}
	if opts.MaxSize != "" {
		if err := config.ValidateMaxSize(opts.MaxSize); err != nil {
			return nil, fmt.Errorf("the biggest app size %v", err)
		}
	}
	if opts.AuditVisibleDays != 0 {
		retain := opts.AuditRetainDays
		if retain <= 0 {
			retain = DefaultRetainDays
		}
		if err := config.ValidateVisibleDays(opts.AuditVisibleDays, retain); err != nil {
			return nil, fmt.Errorf("the days of tool call records shown %v", err)
		}
	}
	if opts.ArchiveDir != "" && len(opts.ArchiveKey) < 16 {
		return nil, errors.New("the call archive needs its key (ArchiveKey, at least 16 bytes)")
	}
	if opts.IP != "" {
		if opts.Domain != "" {
			return nil, errors.New("the gateway takes a domain (HATCHYARD_DOMAIN) or an IP address (HATCHYARD_IP), not both")
		}
		if net.ParseIP(opts.IP) == nil {
			return nil, fmt.Errorf("HATCHYARD_IP %q is not an IP address", opts.IP)
		}
		u, err := url.Parse(opts.SetupURL)
		if opts.SetupURL != "" && (err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Path != "" || u.RawQuery != "" || u.User != nil) {
			return nil, fmt.Errorf("HATCHYARD_SETUP_URL %q is not an address like http://127.0.0.1:8081", opts.SetupURL)
		}
	}
	g := &Gateway{store: s, secrets: opts.Secrets, opts: opts, bundles: map[string]Bundle{}, tools: map[string]Tool{}, executors: map[string]Executor{}, tokenHTTP: opts.TokenHTTP}
	g.executors["http"] = HTTPExecutor{}
	g.health.init()
	g.chg.init(g)
	if err := g.initInstalls(); err != nil {
		return nil, err
	}
	if err := g.initHold(); err != nil {
		return nil, err
	}
	if err := g.initTrustedIssuer(); err != nil {
		return nil, err
	}
	if err := g.initDoorClient(); err != nil {
		return nil, err
	}
	if err := g.initRecipes(); err != nil {
		return nil, err
	}
	if err := g.initTemplates(); err != nil {
		return nil, err
	}
	if err := g.clearUploadStaging(); err != nil {
		return nil, err
	}
	g.api = g.newAPI()
	bundles, err := s.ListBundles()
	if err != nil {
		return nil, fmt.Errorf("load bundles: %w", err)
	}
	for _, b := range bundles {
		g.index(b)
	}
	return g, nil
}

// index puts a bundle into the in-memory maps. Caller holds mu.
func (g *Gateway) index(b Bundle) {
	if old, ok := g.bundles[b.Name]; ok {
		for _, t := range old.Tools {
			delete(g.tools, t.Name)
		}
	}
	g.bundles[b.Name] = b
	for _, t := range b.Tools {
		g.tools[t.Name] = t
	}
}

// RegisterBundle stores a bundle and makes its tools callable, replacing a prior
// registration of the same name. Validation rules are in registry.go.
func (g *Gateway) RegisterBundle(ctx context.Context, b Bundle) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.validateBundle(b); err != nil {
		return err
	}
	if err := g.store.PutBundle(b); err != nil {
		return err
	}
	g.index(b)
	return nil
}

// UnregisterBundle removes a bundle and its tools.
func (g *Gateway) UnregisterBundle(ctx context.Context, name string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.store.DeleteBundle(name); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("no building block named %q", name)
		}
		return err
	}
	if old, ok := g.bundles[name]; ok {
		for _, t := range old.Tools {
			delete(g.tools, t.Name)
		}
		delete(g.bundles, name)
	}
	return nil
}

// Bundles returns the registered bundles, by name.
func (g *Gateway) Bundles() []Bundle {
	g.mu.RLock()
	defer g.mu.RUnlock()
	out := make([]Bundle, 0, len(g.bundles))
	for _, b := range g.bundles {
		out = append(out, b)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Tool looks a tool up by its full name.
func (g *Gateway) Tool(name string) (Tool, bool) {
	g.mu.RLock()
	defer g.mu.RUnlock()
	t, ok := g.tools[name]
	return t, ok
}

// RegisterExecutor makes tools of the executor's kind runnable.
func (g *Gateway) RegisterExecutor(e Executor) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.executors[e.Kind()] = e
}

// scopesOf returns a bundle's scope names, sorted, or false when unknown.
func (g *Gateway) scopesOf(bundle string) ([]string, bool) {
	b, ok := g.bundles[bundle]
	if !ok {
		return nil, false
	}
	names := make([]string, 0, len(b.Scopes))
	for s := range b.Scopes {
		names = append(names, s)
	}
	sort.Strings(names)
	return names, true
}
