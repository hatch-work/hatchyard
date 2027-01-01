package console

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hatch-work/hatchyard/deploy"
	hb "github.com/hatch-work/hatchyard/internal/bundles"
	"github.com/hatch-work/hatchyard/internal/catalog"
	"github.com/hatch-work/hatchyard/internal/console/credtypes"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
	"github.com/hatch-work/hatchyard/internal/mail"
	"github.com/hatch-work/hatchyard/internal/obs"
	"github.com/hatch-work/hatchyard/internal/oidc"
	"github.com/hatch-work/hatchyard/internal/oidckeys"
	"github.com/hatch-work/hatchyard/internal/recipes"
	"github.com/hatch-work/hatchyard/internal/stripe"
	"github.com/hatch-work/hatchyard/internal/templates"
	"github.com/hatch-work/hatchyard/internal/vault"
	templatesfs "github.com/hatch-work/hatchyard/templates"
	"golang.org/x/sync/singleflight"
)

//go:embed templates/*
var templateFS embed.FS

// The console's fonts, Geist and Geist Mono (SIL Open Font License, the
// licence is static/OFL.txt). Served by the console itself, like the CSS.
// Beside them, the homepage's "See it work" clip and its poster frame: a
// real recording of a template install, a pushed change and its blue/green
// release.
//
//go:embed static/geist.woff2 static/geist-mono.woff2 static/hatchyard-demo.webm static/hatchyard-demo.jpg
var fontFS embed.FS

// demoModTime is a fixed time for the demo files' Last-Modified, so
// conditional requests work although embedded files carry no time.
var demoModTime = time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)

// faviconSVG is the tab icon: the wordmark's mark on its own.
//
//go:embed static/favicon.svg
var faviconSVG []byte

// scriptFS holds the console's first-party scripts. Pages link them as
// /static/<name>?v=<hash of the bytes>; no other script is ever served.
//
//go:embed static/market.js static/field.js static/console.js static/env.js
var scriptFS embed.FS

// hashOf is the first 12 hex digits of the SHA-256 of body: the ?v= value
// pages link their static files with.
func hashOf(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:6])
}

// scriptHashes maps each first-party script's name to the hash of its
// bytes, worked out once at start. It is the only list of scripts served.
var scriptHashes = func() map[string]string {
	m := map[string]string{}
	for _, name := range []string{"market.js", "field.js", "console.js", "env.js"} {
		if body, err := scriptFS.ReadFile("static/" + name); err == nil {
			m[name] = hashOf(body)
		}
	}
	return m
}()

// scriptURL is a first-party script's address with a hash of its bytes, or ""
// for any name but market.js, field.js, console.js and env.js.
func scriptURL(name string) string {
	h, ok := scriptHashes[name]
	if !ok {
		return ""
	}
	return "/static/" + name + "?v=" + h
}

// setStaticCache marks a versioned file immutable only when the request asks
// for the hash of the bytes being served. A missing or other ?v= (an old page
// during an overlapping deploy) gets the current bytes and no-cache, so old
// bytes are never pinned under a new address.
func setStaticCache(w http.ResponseWriter, r *http.Request, hash string) {
	if v := r.URL.Query().Get("v"); v != "" && v == hash {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		return
	}
	w.Header().Set("Cache-Control", "no-cache")
}

// The console's Content-Security-Policy. No inline script or style anywhere.
var csp = cspWith()

// cspWith is the console's Content-Security-Policy with forms also allowed
// to go (or be redirected) to the given origins.
func cspWith(formOrigins ...string) string {
	form := append([]string{"'self'"}, formOrigins...)
	return strings.Join([]string{
		"default-src 'self'",
		"script-src 'self'",
		"frame-ancestors 'none'",
		"form-action " + strings.Join(form, " "),
		"base-uri 'none'",
	}, "; ")
}

// maxFormBytes bounds every request body the console reads, but for the
// routes bodyCaps names.
const maxFormBytes = 64 << 10

// bodyCaps are the routes whose body may be larger than maxFormBytes, by
// path pattern ({x} is any one segment).
var bodyCaps = []struct {
	pattern string
	limit   int64
}{
	// Stripe's events are larger than a form; the webhook reads only after
	// this cap.
	{StripeWebhookPath, stripe.MaxWebhookBody},
	// A server's people list for up to 200 apps.
	{peoplePath, maxPeopleBody},
	// The avatar photo upload, the one form that takes a file.
	{avatarPhotoPath, maxAvatarUploadBytes},
	// An app's Environment: every row of a component (appenv.go).
	{envSavePath, envFormBytes},
}

// bodyLimit is the most a request to path may send.
func bodyLimit(path string) int64 {
	for _, c := range bodyCaps {
		if pathMatches(c.pattern, path) {
			return c.limit
		}
	}
	return maxFormBytes
}

// pathMatches says path is pattern, where a {x} segment of pattern stands
// for any one non-empty segment.
func pathMatches(pattern, path string) bool {
	want, got := strings.Split(pattern, "/"), strings.Split(path, "/")
	if len(want) != len(got) {
		return false
	}
	for i, w := range want {
		if strings.HasPrefix(w, "{") && strings.HasSuffix(w, "}") {
			if got[i] == "" {
				return false
			}
		} else if w != got[i] {
			return false
		}
	}
	return true
}

// Config is what the console needs to run.
type Config struct {
	Store  *Store
	Sealer *Sealer
	// PublicURL is the https address people reach the console at. It is used
	// for links and is the only Origin a form may be posted from.
	PublicURL string
	// AdminEmail is HATCHYARD_CONSOLE_ADMIN_EMAIL: the first admin's email.
	AdminEmail string
	// ProxyHops is how many trusted proxies stand in front of the console
	// (HATCHYARD_CONSOLE_TRUST_PROXY=1 with HATCHYARD_CONSOLE_TRUST_PROXY_HOPS,
	// default 1). 0 means none: the client address is the TCP peer. With n,
	// it is the X-Forwarded-For entry n from the right.
	ProxyHops int
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// Log receives the one-time setup token notice, as plain lines. Never
	// passwords, session ids or keys. Without Logger, the console's log
	// records are written to it too, as text with secrets hidden.
	Log io.Writer
	// Logger receives the console's log records: the logger from obs.Setup,
	// which hides secrets, keeps recent errors and reports them. nil means
	// a plain text logger on Log, or no log at all when Log is nil too.
	Logger *slog.Logger
	// GatewayHTTP is the HTTP client for talking to gateways; nil means a
	// plain one. Either way the console replaces its dialing with one that
	// checks every address (see AllowPrivateGateways), uses no proxy, never
	// follows a redirect and gives up after 10 seconds.
	GatewayHTTP *http.Client
	// AllowPrivateGateways (HATCHYARD_CONSOLE_ALLOW_PRIVATE_GATEWAYS=1) lets
	// gateway addresses resolve to private networks such as 10/8 and
	// 192.168/16, for a console run on a LAN. Off by default. Loopback,
	// link-local and cloud metadata addresses stay refused either way.
	AllowPrivateGateways bool
	// Provision turns on ordering servers on DigitalOcean (spec §2.5). nil
	// means ordering is not set up.
	Provision *ProvisionConfig
	// SentryIssuesURL is HATCHYARD_SENTRY_ISSUES_URL, the address of the
	// Sentry project's issues, such as
	// https://sentry.example.com/organizations/example/issues/. When set,
	// each error on the Health page links to its Sentry issues by trace ID.
	// Empty means no links.
	SentryIssuesURL string
	// SentryDSN is HATCHYARD_SENTRY_DSN, the console's own Sentry address.
	// It is checked here and never handed to a server the console orders:
	// those report only to a DSN their customer gives on the order form.
	// It is never logged or shown.
	SentryDSN string
	// AbuseEmail is HATCHYARD_ABUSE_EMAIL: where abuse reports go. It is
	// published in /.well-known/security.txt and named in the suspended banner.
	AbuseEmail string
	// Entries replaces the shipped catalog entries, for tests. nil means
	// the entries shipped in the binary.
	Entries []catalog.Entry
	// OIDCDevClients is HATCHYARD_CONSOLE_OIDC_DEV_CLIENTS=1: sign-in
	// clients registered with --dev (plain http to localhost) are accepted.
	// Off by default; never on a console people use.
	OIDCDevClients bool
	// Mail sends the console's email (password reset links); nil means
	// this console sends no email, and its forgotten-password page says to
	// ask an admin.
	Mail mail.Sender
	// Billing turns on paying for hosting through Stripe (billing.go). nil
	// means billing is off and the console behaves as without it. It needs
	// Provision with workspace names.
	Billing *BillingConfig
	// Domains turns on buying domains (domains_buy.go). nil means domain
	// buying is off: no domain route and no Domains link. It needs Billing,
	// in the same mode (Stripe test key with the registrar's sandbox, live
	// key with the live registrar).
	Domains *DomainsConfig
	// TestRuns sets the scheduled test runs (testrun.go). They run only
	// when Provision is set.
	TestRuns TestRunConfig
}

// Server is the console's HTTP side.
type Server struct {
	store      *Store
	sealer     *Sealer
	publicURL  string
	origin     string
	adminEmail string
	// contactEmail is the public contact address: the contactEmail
	// constant, which tests may change on their own console.
	contactEmail string
	abuseEmail   string
	proxyHops    int
	now          func() time.Time
	log          *slog.Logger
	// notice is where the setup token is printed, once: Config.Log.
	notice  io.Writer
	limits  *limits
	pages   map[string]*template.Template
	css     []byte
	cssHash string

	// lastNoted is each account's last workspace as stored, so a page view
	// that changes nothing writes nothing.
	lastNoted sync.Map
	// lastNoteMu holds a *sync.Mutex per account, so the stored write and
	// the lastNoted update happen as one step.
	lastNoteMu sync.Map
	// fresh caches each workspace's version for freshTTL (fresh.go);
	// freshMu guards the map.
	freshMu sync.Mutex
	fresh   map[string]*freshEntry
	// signinBusy is each workspace's personal sign-in changes on their
	// way, which the freshness poll also reads (appsignin.go).
	signinBusy signinWatch
	// logPing is how often the live log tail sends the browser a
	// heartbeat (appLogPing; tests make it short).
	logPing time.Duration
	// usage caches each workspace's MCP tool calls per day for usageTTL
	// (mcpcalls.go); usageMu guards the map.
	usageMu sync.Mutex
	usage   map[string]usageEntry
	// usageFlight shares one usage read among concurrent misses.
	usageFlight singleflight.Group
	// reads keeps the app page's slower reads (readcache.go).
	reads readCache

	params   argonParams
	dummyMu  sync.Mutex
	dummy    string
	onVerify func() // tests: called before each real password check
	// signIDFails, set only by tests, is asked before each ID token is
	// signed; its error stands in for a signing failure. No flag or
	// variable sets it.
	signIDFails func() error

	gatewayHTTP          *http.Client
	allowPrivateGateways bool
	installAdds          *installAddLimit
	keyCreates           *keyLimit
	photoLimits          *photoLimits
	catalog              *hb.Catalog
	// recipes is the embedded recipe catalog (community apps), by name;
	// recipeNames lists the listed ones sorted: the ones the marketplace
	// offers. An unlisted recipe is in recipes only.
	recipes     map[string]*recipes.Recipe
	recipeNames []string
	// assetHashes version the marketplace's icon and screenshot addresses.
	assetHashes map[string]string
	// templates are the stack templates the marketplace lists first; tmpls
	// are the same by name, and templateFS holds their starter code.
	templates  []marketItem
	tmpls      map[string]*templates.Template
	templateFS fs.FS
	// wireWords are the words of the links between apps, from the
	// templates' says: (fit.go).
	wireWords map[wireKey]templates.WireSays
	// templateOpsFor and stackDomain replace the stack's tools and its
	// domain for a template install. Only tests set them.
	templateOpsFor func(in *Install) (templateOps, bool)
	stackDomain    func(in *Install) string
	vault          *vault.Vault
	// allowLoopbackHTTP lets a gateway address be plain http to 127.0.0.1.
	// Only tests set it, for their httptest gateways; there is no flag or
	// environment variable for it.
	allowLoopbackHTTP bool
	// uncheckedGatewayVersion is the release taken for a server that has
	// not checked in (acting.go, gateway_versions.go): "" (not known)
	// outside tests, which set it for their fake gateways, which never
	// check in.
	uncheckedGatewayVersion string
	// gatewayDialTimeout, when set, bounds each connection attempt to a
	// gateway instead of gatewayTimeout, so an address where nothing
	// answers fails in moments. Only tests set it; there is no flag or
	// environment variable for it.
	gatewayDialTimeout time.Duration

	// provision.Names is the configured workspace-name setting; it never
	// changes after New. names is the live one: nil while names are off,
	// though configured, because their check failed. Every reader goes
	// through liveNames.
	provision *ProvisionConfig
	names     atomic.Pointer[WorkspaceNames]
	// namesOff is why workspace names are off although they were set up: the
	// Health page shows it. nil when they are on or were never configured.
	namesOff atomic.Pointer[string]
	apiCalls *rateLimit
	// orderGatewayURL is the only gateway address an ordered server at a
	// public IP may register (see orderGatewayURL). Tests point it at their
	// httptest gateways.
	orderGatewayURL func(o *Order, ip, domain string) string
	// slugGen, when set, makes new workspace addresses in place of
	// randomSlug. Only tests set it.
	slugGen func() (string, error)
	// checkOrderGateway checks an ordered server's gateway before it is
	// stored, connecting to ip whatever DNS says for url. Only tests replace
	// it, for gateways at a workspace name they cannot serve.
	checkOrderGateway func(ctx context.Context, url, key string, ip netip.Addr) (string, *checkProblem)
	// namesMu serialises the console's DNS writes, so two calls never make
	// the same record twice.
	namesMu sync.Mutex
	// privNamesKick asks RunPrivateNames for a run now (privnames.go).
	privNamesKick chan struct{}
	// privNamesSkipped is when each workspace's skip reason was last
	// logged ("<order id> <reason>"); only the private names sweep uses it.
	privNamesSkipped map[string]time.Time
	// powerMu serialises stopping and starting servers (stopstart.go): park
	// reports, stop and start requests, so a report sent twice, or two
	// clicks, act once.
	powerMu sync.Mutex
	// resolver is the DNS resolver for gateway names; nil means the
	// system's. Only tests set it.
	resolver *net.Resolver
	// lookupIP, lookupCNAME, lookupTXT and probeCert replace the DNS
	// lookups and the certificate probe of the domain pages. Only tests
	// set them.
	lookupIP    func(ctx context.Context, host string) ([]netip.Addr, error)
	lookupCNAME func(ctx context.Context, host string) (string, error)
	probeCert   func(ctx context.Context, host string) bool
	lookupTXT   func(ctx context.Context, name string) ([]string, error)
	// overviewTimeout bounds one stack's read on the overview
	// (overviewStackTimeout; tests shorten it).
	overviewTimeout time.Duration
	// The overview's refreshes (overview_refresh.go) and key locks
	// (overview_keys.go). overviewMu guards the maps.
	overviewMu      sync.Mutex
	overviewLocks   map[string]*sync.Mutex
	overviewLast    map[int64]time.Time
	overviewFlights map[string]<-chan struct{}
	overviewSem     chan struct{}
	// sweep is the overview sweep's slots and back-off (overview_sweep.go).
	sweep sweepState
	// diskAccess is whether the DigitalOcean token may use block storage,
	// so new servers get a data disk (datadisk.go).
	diskAccess diskAccessState
	// certs caches certificate probe answers per host.
	certs certCache
	// bell caches whether each team's bell is lit (teamNeedsAttention).
	bell bellCache

	// The Health page and its sweep (health.go). capture sends an alert,
	// one Sentry issue per key (obs.CaptureKey; tests replace it).
	// healthTimeout bounds each gateway's answer (healthGatewayTimeout);
	// healthDeadline all of them together for the page
	// (healthReportDeadline) and sweepDeadline for the sweep
	// (healthSweepDeadline). Tests shorten them.
	health          *healthState
	callDays        callDaysState
	cookieZone      cookieZoneState
	upgrades        upgradeState
	capture         func(ctx context.Context, msg, key string, attrs ...slog.Attr)
	healthTimeout   time.Duration
	healthDeadline  time.Duration
	sweepDeadline   time.Duration
	sentryIssuesURL string

	// shipped holds every catalog entry in catalog order; entryIndex
	// finds one by entryKey (entries.go).
	shipped    []catalog.Entry
	entryIndex map[string]int

	// The OpenID provider (oauth_keys.go). keys are its signing keys;
	// keysState is the last reload problem logged ("" for none), so a
	// failing reload is logged once, not every minute; keysMu guards it.
	// discoveryDoc is /.well-known/openid-configuration, made once.
	keys      *oidckeys.Keys
	keysMu    sync.Mutex
	keysState string
	// atKeys sign gateway access tokens (mcp_keys.go); keysState covers
	// their reload problems too.
	atKeys       *oidckeys.Keys
	discoveryDoc []byte
	// keyOps orders the two things that need both the database connection
	// and the signing keys' lock (oauth_keys.go, RotateSigningKeys): token
	// answers hold it shared, the key sweep alone.
	keyOps sync.RWMutex
	// keySweepStarted, set only by tests, is called when RotateSigningKeys
	// starts, before it waits for keyOps. No flag or variable sets it.
	keySweepStarted func()

	// The sign-in clients (oauth_clients.go). devClients accepts clients
	// registered with --dev; clientFails counts wrong client secrets per
	// client and address and holds each lockout (oauth_clients.go). onSecretCompare is called for
	// each secret compare; only tests set it.
	devClients      bool
	clientFails     *clientLockout
	onSecretCompare func()
	// authorizeLimit caps GET /oauth/authorize per address (oauth_authorize.go).
	authorizeLimit *rateLimit
	// signups caps POST /signup per address (signup.go).
	signups *rateLimit
	// tokenFails counts failed client authentications at the token
	// endpoint per address; clientAuthAudits caps their audit lines for all
	// addresses together (oauth_limits.go).
	tokenFails       *addrFails
	clientAuthAudits *authAuditCap
	// workspaceCalls caps GET /api/workspace per access token
	// (workspace_api.go).
	workspaceCalls *rateLimit
	// needsCalls caps the /api/needs calls of one access token
	// (needs_api.go); exchanges caps the assistant tokens one access token
	// may be exchanged for (oauth_exchange.go).
	needsCalls *rateLimit
	exchanges  *rateLimit
	// doorCalls caps the front door calls of one door client
	// (door_api.go); accessAsks the access requests of one account
	// (access_requests.go).
	doorCalls  *rateLimit
	accessAsks *rateLimit
	// acmeCalls caps the ACME calls of one server's credential, by order;
	// acmeMu orders the ACME endpoint's record changes and its sweep
	// (acme.go).
	acmeCalls *rateLimit
	acmeMu    sync.Mutex
	// accessApps keeps each server's apps for the request page a short
	// while (access_requests.go).
	accessApps appsCache
	// Sign-in for MCP clients (mcp_*.go): mcpRegisters caps client
	// registrations per address; mcpBundles keeps each gateway's building
	// blocks a minute.
	mcpRegisters *rateLimit
	mcpBundles   bundlesCache
	// issuerMu runs one change of a gateway's trusted issuer at a time:
	// the sweep's pushes and a team admin turning sign-in on or off
	// (mcp_signin.go), so a sweep cannot put back a policy just cleared.
	issuerMu sync.Mutex
	// settingsUnoffered are the servers that take no team settings yet
	// (teamsettings.go).
	settingsUnoffered teamSettingsUnoffered
	// netReads are each server's last private network read (network.go).
	netReads netReads
	// netOnces are the Private network create forms' used one-time values.
	netOnces netOnce
	// leaverBudget limits the private network's leaver revoke per server.
	leaverBudget leaverBudget
	// policyUnoffered are the servers that take no change policy yet
	// (changequeue_policy.go).
	policyUnoffered teamSettingsUnoffered
	// ownerUnknown are the keys logged once as having no known owner
	// (changequeue_keys.go), by "<install row> <key name>".
	ownerUnknown teamSettingsUnoffered
	// keyMakersMemo is what the key owner backfill read of the audit.
	keyMakersMemo keyMakersMemo
	// checkins is the servers' check-ins and console links (checkin.go).
	checkins checkinState
	// sshCA is the console's SSH certificate key and its limits
	// (ops_ssh.go); opsDevices caps command line sign-ins per address
	// (ops_device.go).
	sshCA      sshCAState
	opsDevices *rateLimit
	// mail is Config.Mail (nil: no email); resets holds the forgotten-
	// password limits and background sends (reset.go).
	mail   mail.Sender
	resets *passwordResets
	// afterOutboxRead, when set (tests only), runs in SweepMail between
	// reading the due emails and claiming them.
	afterOutboxRead func()
	// billing is Config.Billing: nil while billing is off (billingOn).
	billing *BillingConfig
	// domains is Config.Domains: nil while domain buying is off
	// (domainsOn).
	domains *DomainsConfig
	// domainSearches counts each team's domain searches (D15).
	domainSearches *keyLimit
	// pointMiss is when each unpointed bought domain first failed to
	// point (domains_point.go).
	pointMiss pointMisses
	// appGoneMiss is when each pointed bought domain's app was first
	// missing from its workspace's apps list (sweepGoneApps).
	appGoneMiss pointMisses
	// tmplGoneMiss is when each template install's app was first missing
	// from its workspace's apps (syncTemplateRows).
	tmplGoneMiss pointMisses
	// uploads are the results of the last uploads, for their pages
	// (sites_upload.go).
	uploadsMu sync.Mutex
	uploads   map[string]uploadRecord

	// The network watch (netwatch.go): netw is what it last found for each
	// server. netTimeout bounds each check (netCheckTimeout when 0; tests
	// shorten it). netDial, netHealth and netTLS replace the TCP dial, the
	// /healthz call and the certificate check; nil means the real ones.
	// Only tests set them; no flag or variable does.
	netw       netState
	netTimeout time.Duration
	netDial    func(ctx context.Context, network, addr string) (net.Conn, error)
	netHealth  func(ctx context.Context, in *Install) error
	// stuckWait replaces the pause between Finish the stop's checks; nil
	// means the real wait. Only tests set it.
	stuckWait func()
	netTLS    func(ctx context.Context, ip, host string) (*x509.Certificate, error)
	// netSleep replaces the wait between traffic calls (netWait); nil
	// means a real timer. Only tests set it.
	netSleep func(ctx context.Context, d time.Duration) error
	// afterHealthReport, when set (tests only), runs in sweepHealthOnce
	// between reading the report and acting on it.
	afterHealthReport func()
	// testRuns is the scheduled test runs (testrun.go).
	testRuns *testRunState
	// canary is the hourly test customer (canary.go).
	canary *canaryState
}

// New checks the configuration and builds the server.
func New(cfg Config) (*Server, error) {
	if cfg.Store == nil {
		return nil, errors.New("the console needs its database")
	}
	if cfg.Sealer == nil {
		return nil, errors.New("the console needs its master key to seal operator keys")
	}
	if err := CheckSentryIssuesURL(cfg.SentryIssuesURL); err != nil {
		return nil, err
	}
	if err := obs.CheckDSN(cfg.SentryDSN); err != nil {
		return nil, err
	}
	if cfg.ProxyHops < 0 {
		return nil, errors.New("the number of trusted proxies cannot be negative")
	}
	if cfg.AbuseEmail != "" && !validEmail(cfg.AbuseEmail) {
		return nil, errors.New("HATCHYARD_ABUSE_EMAIL must be a plain email address, such as abuse@example.com")
	}
	u, err := parsePublicURL(cfg.PublicURL)
	if err != nil {
		return nil, err
	}
	cat, err := loadShippedCatalog()
	if err != nil {
		return nil, fmt.Errorf("the embedded marketplace is broken: %w", err)
	}
	recs, err := loadShippedRecipes()
	if err != nil {
		return nil, fmt.Errorf("the embedded recipes are broken: %w", err)
	}
	s := &Server{
		privNamesKick: make(chan struct{}, 1),
		logPing:       appLogPing,
		recipes:       recs,
		store:         cfg.Store,
		sealer:        cfg.Sealer,
		publicURL:     strings.TrimRight(u.String(), "/"),
		origin:        u.Scheme + "://" + u.Host,
		adminEmail:    normalizeEmail(cfg.AdminEmail),
		contactEmail:  contactEmail,
		abuseEmail:    cfg.AbuseEmail,
		proxyHops:     cfg.ProxyHops,
		now:           cfg.Now,
		log:           consoleLogger(cfg),
		notice:        cfg.Log,
		limits:        newLimits(),
		pages:         map[string]*template.Template{},
		params:        passwordParams,

		allowPrivateGateways: cfg.AllowPrivateGateways,
		installAdds:          newInstallAddLimit(),
		keyCreates:           newKeyLimit(),
		domainSearches:       newDomainSearchLimit(),
		photoLimits:          newPhotoLimits(),
		catalog:              cat,

		apiCalls:        newRateLimit(apiPerWindow, apiWindow),
		opsDevices:      newRateLimit(opsDevicesPerHour, time.Hour),
		orderGatewayURL: orderGatewayURL,
		overviewTimeout: overviewStackTimeout,
		overviewSem:     make(chan struct{}, overviewGlobal),
		sweep:           newSweepState(),

		health:          newHealthState(),
		capture:         obs.CaptureKey,
		healthTimeout:   healthGatewayTimeout,
		healthDeadline:  healthReportDeadline,
		sweepDeadline:   healthSweepDeadline,
		sentryIssuesURL: cfg.SentryIssuesURL,

		devClients:       cfg.OIDCDevClients,
		clientFails:      newClientLockout(),
		authorizeLimit:   newRateLimit(authorizePerMinute, time.Minute),
		signups:          newRateLimit(signupsPerHour, time.Hour),
		tokenFails:       newAddrFails(),
		clientAuthAudits: &authAuditCap{},
		workspaceCalls:   newRateLimit(workspaceCallsPerMinute, time.Minute),
		needsCalls:       newRateLimit(needsCallsPerMinute, time.Minute),
		exchanges:        newRateLimit(exchangesPerMinute, time.Minute),
		doorCalls:        newRateLimit(doorCallsPerMinute, time.Minute),
		accessAsks:       newRateLimit(accessAsksPerHour, time.Hour),
		acmeCalls:        newRateLimit(acmeCallsPerHour, time.Hour),
		mcpRegisters:     newRateLimit(mcpRegistersPerHour, time.Hour),
		mail:             cfg.Mail,
		resets:           newPasswordResets(),
	}
	s.sshCA.certs = newRateLimit(sshCertsPerHour, time.Hour)
	for n, r := range recs {
		if r.Unlisted() {
			continue
		}
		s.recipeNames = append(s.recipeNames, n)
	}
	if s.tmpls, err = loadShippedTemplates(recs); err != nil {
		return nil, fmt.Errorf("the embedded templates are broken: %w", err)
	}
	s.templateFS = templatesfs.FS
	s.wireWords = wireWordsIndex(s.tmpls)
	s.templates = templateItems(s.tmpls, recs)
	sort.Strings(s.recipeNames)
	if err := s.loadAssetHashes(); err != nil {
		return nil, fmt.Errorf("the embedded marketplace listings are broken: %w", err)
	}
	if cfg.Provision != nil {
		if err := checkProvision(cfg.Provision); err != nil {
			return nil, err
		}
		// The console's own address must not be a workspace name, nor sit
		// in the zone the console writes workspace records to.
		if n := cfg.Provision.Names; n != nil {
			host, dom := strings.ToLower(u.Hostname()), strings.ToLower(strings.TrimSuffix(n.Domain, "."))
			if host == dom || strings.HasSuffix(host, "."+dom) {
				return nil, errors.New("HATCHYARD_WORKSPACE_DOMAIN must be a separate domain from the console's own address.")
			}
		}
		pc := *cfg.Provision
		if pc.MaxServers == 0 {
			pc.MaxServers = defaultMaxServers
		}
		if pc.MaxOrdersPerHour == 0 {
			pc.MaxOrdersPerHour = defaultMaxOrdersPerHour
		}
		if pc.FailedRetention == 0 {
			pc.FailedRetention = defaultFailedRetention
		}
		s.provision = &pc
	}
	if cfg.Billing != nil {
		if err := checkBilling(cfg.Billing, cfg.Provision); err != nil {
			return nil, err
		}
		s.billing = cfg.Billing
	}
	if cfg.Domains != nil {
		if err := checkDomains(cfg.Domains, cfg.Billing); err != nil {
			return nil, err
		}
		s.domains = cfg.Domains
	}
	if s.gatewayHTTP, err = s.newGatewayHTTPClient(cfg.GatewayHTTP); err != nil {
		return nil, err
	}
	s.checkOrderGateway = func(ctx context.Context, url, key string, ip netip.Addr) (string, *checkProblem) {
		return checkGatewayWith(ctx, s.pinnedGatewayClient(url, key, ip))
	}
	s.setupTestRuns(cfg.TestRuns)
	s.setupCanary()
	if s.now == nil {
		s.now = time.Now
	}
	if s.billing != nil {
		// Webhook signatures are checked against the console's clock.
		s.billing.Webhook.Now = s.now
	}
	if s.discoveryDoc, err = oidc.DiscoveryDoc(s.publicURL); err != nil {
		return nil, err
	}
	if err := s.loadSigningKeys(context.Background()); err != nil {
		return nil, err
	}
	if err := s.RotateSigningKeys(context.Background()); err != nil {
		return nil, err
	}
	types, err := credtypes.Builtin()
	if err != nil {
		return nil, fmt.Errorf("the embedded credential types are broken: %w", err)
	}
	if cfg.Entries != nil {
		s.shipped = cfg.Entries
	} else if s.shipped, err = catalog.LoadShipped(recipes.BuiltinTypes); err != nil {
		return nil, fmt.Errorf("catalog: %w", err)
	}
	s.entryIndex = make(map[string]int, len(s.shipped))
	for i, e := range s.shipped {
		s.entryIndex[entryKey(e.Kind, e.Name)] = i
	}
	auth := teamAuth{store: s.store, now: s.now}
	if s.vault, err = vault.New(vault.Config{DB: s.store.db, Sealer: s.sealer.raw(), Types: types, Auth: auth, Dir: auth, Now: s.now}); err != nil {
		return nil, err
	}
	if s.notice == nil {
		s.notice = io.Discard
	}
	if s.provision != nil {
		release := "the latest hatchyard release, because this console is not a release build"
		if v := pinnedVersion(s.provision.Version); v != "" {
			release = "hatchyard " + v
		}
		s.log.InfoContext(context.Background(), fmt.Sprintf("ordering servers is on (%s in %s, at most %d servers and %d orders an hour); ordered servers install %s.",
			s.provision.Size, s.provision.Region, s.provision.MaxServers, s.provision.MaxOrdersPerHour, release))
		s.checkNames(context.Background())
	}
	if s.domains != nil {
		mode := "live"
		if s.domains.Registrar.Sandbox() {
			mode = "sandbox"
		}
		s.log.InfoContext(context.Background(), "domain buying is on (registrar "+mode+")")
	}
	if s.allowPrivateGateways {
		s.log.WarnContext(context.Background(), "gateways on private networks are allowed (HATCHYARD_CONSOLE_ALLOW_PRIVATE_GATEWAYS=1). Loopback, link-local and cloud metadata addresses are still refused.")
	}
	if s.devClients {
		s.log.WarnContext(context.Background(), "dev sign-in clients are allowed (HATCHYARD_CONSOLE_OIDC_DEV_CLIENTS=1). Never set this on a console people use.")
	}
	for _, page := range []string{"landing", "signin", "signup", "setup", "home", "message", "invite", "account", "admin",
		"install_new", "install", "install_edit", "install_remove", "server_power", "market", "request", "keys", "key_created", "key_revoke", "calls", "scans",
		"servers", "server_new", "server", "server_delete", "admin_servers", "admin_server", "ops_device", "health",
		"ended", "oauth", "oauth_consent", "logout", "team", "credentials", "credential_new", "credential_edit", "credential_delete", "hub",
		"apps", "app_new", "app", "apps_cleanup", "market_app", "app_domains", "app_env", "confirm",
		"template_new", "template_run", "templates", "upload_result", "overview", "backups",
		"marketplace", "search", "abuse", "reset_request", "reset", "billing_plans", "billing", "billing_confirm",
		"domains", "domains_buy", "domain", "suggest", "report", "admin_testruns", "admin_testrun", "access", "changes", "network"} {
		t, err := parsePage(page)
		if err != nil {
			return nil, fmt.Errorf("console template %s: %w", page, err)
		}
		s.pages[page] = t
	}
	if s.css, err = templateFS.ReadFile("templates/app.css"); err != nil {
		return nil, err
	}
	s.cssHash = hashOf(s.css)
	cssURL.Store("/static/app.css?v=" + s.cssHash)
	return s, nil
}

// namesCheckTimeout bounds the startup check that the DNS token can read the
// workspace domain.
const namesCheckTimeout = 15 * time.Second

// workspaceDomain is the domain ordered workspaces are named under, or "" when
// names are off.
func (s *Server) workspaceDomain() string {
	if n := s.liveNames(); n != nil {
		return n.Domain
	}
	return ""
}

// consoleLogger is cfg.Logger, or a text logger on cfg.Log that hides
// secrets by the same rules as obs, or a logger that writes nothing.
func consoleLogger(cfg Config) *slog.Logger {
	switch {
	case cfg.Logger != nil:
		return cfg.Logger
	case cfg.Log != nil:
		return slog.New(obs.NewRedactHandler(slog.NewTextHandler(cfg.Log, nil))).With("component", "console")
	default:
		return slog.New(slog.DiscardHandler)
	}
}

// doSlug is a DigitalOcean region, size or image slug.
var doSlug = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

func checkProvision(p *ProvisionConfig) error {
	if p.DO == nil {
		return errors.New("ordering servers needs a DigitalOcean client")
	}
	if p.MaxServers < 0 || p.MaxOrdersPerHour < 0 || p.FailedRetention < 0 {
		return errors.New("the limits on ordered servers cannot be negative")
	}
	for _, v := range []struct{ name, val string }{
		{"HATCHYARD_CONSOLE_DO_REGION", p.Region}, {"HATCHYARD_CONSOLE_DO_SIZE", p.Size}, {"HATCHYARD_CONSOLE_DO_IMAGE", p.Image},
	} {
		if !doSlug.MatchString(v.val) {
			return fmt.Errorf("%s must be a DigitalOcean slug such as nyc3, s-2vcpu-8gb or ubuntu-24-04-x64 (got %q)", v.name, v.val)
		}
	}
	return nil
}

// CheckPublicURL reports whether u can be the console's public address: an
// absolute https URL.
func CheckPublicURL(u string) error {
	_, err := parsePublicURL(u)
	return err
}

func parsePublicURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("HATCHYARD_CONSOLE_PUBLIC_URL must be the console's https address, such as https://console.example.com (got %q)", raw)
	}
	return u, nil
}

// PrepareSetup runs at start. With no admin yet and an admin email set, it
// makes a one-time setup token, stores only its SHA-256 (replacing any older
// token) and prints the token once to the log. With an admin, it does nothing.
func (s *Server) PrepareSetup() error {
	has, err := s.store.HasAdmin()
	if err != nil {
		return err
	}
	if has {
		return s.store.DeleteSetupToken()
	}
	if s.adminEmail == "" {
		s.log.WarnContext(context.Background(), "there is no admin account yet. Set HATCHYARD_CONSOLE_ADMIN_EMAIL and restart the console to get a one-time setup token.")
		return nil
	}
	tok, err := randomToken()
	if err != nil {
		return err
	}
	if err := s.store.PutSetupToken(hashToken(tok), s.now()); err != nil {
		return err
	}
	// The token goes to the notice writer as it is: a log record would hide
	// it, and the operator needs to read it. These are the only lines the
	// console writes outside its logger. The admin's email is not printed.
	fmt.Fprintf(s.notice, "Console setup token (shown once): %s\n", tok)
	fmt.Fprintf(s.notice, "Open %s/setup, paste the token and choose a password for the admin account. A restart before then makes a new token.\n", s.publicURL)
	return nil
}

// Handler is the console's whole HTTP surface.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	s.routes(func(pattern string, h func(http.ResponseWriter, *http.Request)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			// The access log names the request by its route.
			if lw, ok := w.(*logWriter); ok {
				lw.pattern = pattern
			}
			h(w, r)
		})
	})
	h := s.wrap(mux)
	if responseHook != nil {
		h = responseHook(s, h)
	}
	return h
}

// responseHook, when set, wraps the whole handler. Only the console's tests
// set it, to check every response body the test run produces for keys,
// passwords and tokens. There is no flag or environment variable for it.
var responseHook func(*Server, http.Handler) http.Handler

// routes registers every route of the console with handle. Handler passes
// the mux's HandleFunc; the tests pass a recorder, so they walk exactly the
// routes the console serves.
func (s *Server) routes(handle func(pattern string, h func(http.ResponseWriter, *http.Request))) {
	handle("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		io.WriteString(w, "ok\n")
	})
	handle("GET /static/app.css", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
		// Pages link the file as /static/app.css?v=<hash of its bytes>, so a new
		// build gets a new address and browsers never keep an old copy.
		setStaticCache(w, r, s.cssHash)
		w.Write(s.css)
	})
	for name, hash := range scriptHashes {
		body, _ := scriptFS.ReadFile("static/" + name)
		handle("GET /static/"+name, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
			setStaticCache(w, r, hash)
			w.Write(body)
		})
	}
	for _, font := range []string{"geist.woff2", "geist-mono.woff2"} {
		body, _ := fontFS.ReadFile("static/" + font)
		handle("GET /static/"+font, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "font/woff2")
			w.Header().Set("Cache-Control", "public, max-age=86400")
			w.Write(body)
		})
	}
	// The demo clip and its poster. http.ServeContent answers Range
	// requests, which browsers need to play and seek a video.
	for file, ctype := range map[string]string{"hatchyard-demo.webm": "video/webm", "hatchyard-demo.jpg": "image/jpeg"} {
		body, _ := fontFS.ReadFile("static/" + file)
		handle("GET /static/"+file, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", ctype)
			w.Header().Set("Cache-Control", "public, max-age=86400")
			http.ServeContent(w, r, file, demoModTime, bytes.NewReader(body))
		})
	}
	// The tab icon is the same for everyone, so it needs no session.
	handle("GET /favicon.svg", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/svg+xml")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		w.Header().Set("Content-Security-Policy", assetCSP)
		w.Write(faviconSVG)
	})
	handle("GET /favicon.ico", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/favicon.svg", http.StatusMovedPermanently)
	})
	// Marketplace icons and screenshots, from the binary. They are the
	// same for everyone, so they need no session and may be cached.
	handle("GET /marketplace/assets/{recipe}/{file}", s.recipeAsset)
	handle("GET /marketplace/assets/tools/{bundle}/{file}", s.toolAsset)
	handle("GET /marketplace/assets/templates/{template}/{file}", s.templateAsset)
	// The public marketplace: the catalog and one page per item, open to
	// anyone. Import signs in first, then picks the stack.
	handle("GET /marketplace", s.marketplacePage)
	for _, k := range mktKinds {
		handle("GET /marketplace/"+k.slug+"/{name}", s.marketplaceItemPage(k.kind))
		handle("GET /marketplace/"+k.slug+"/{name}/import", s.marketplaceImport(k.kind))
	}
	handle("GET /robots.txt", s.robots)
	handle("GET /.well-known/security.txt", s.securityTxt)
	handle("GET /abuse", s.abusePage)
	// The OpenID provider's public documents: no session, cached an hour.
	handle("GET /.well-known/openid-configuration", s.discovery)
	handle("GET /api/oauth/jwks", s.jwksHandler)
	// Sign-in for MCP clients (mcp_*.go): the authorization server's
	// metadata, client registration, the gateway token keys, and the
	// consent page a person allows a client on.
	handle("GET /.well-known/oauth-authorization-server", s.authServerMetadata)
	handle("POST "+mcpRegisterPath, s.mcpRegister)
	handle("GET "+gatewayJWKSPath, s.gatewayJWKS)
	handle("GET "+consentPath, s.consentPage)
	handle("POST "+consentPath, s.consentSubmit)
	// App sign-in (oauth_authorize.go): open to anyone; each finds the
	// session itself, through the Lax sign-in cookie if need be.
	handle("GET /oauth/authorize", s.oauthAuthorize)
	handle("GET /oauth/continue", s.oauthContinue)
	// Sign-out a client starts (oauth_logout.go): GET only, and it ends a
	// session only for a valid id_token_hint naming this browser's account.
	handle("GET /oauth/logout", s.logoutPage)
	// The token endpoint (oauth_token.go): clients prove themselves with
	// HTTP Basic; there is no session.
	handle("POST /api/oauth/token", s.tokenEndpoint)
	handle("POST /api/oauth/revoke", s.revokeEndpoint)
	// Bearer calls from a client's server (oauth_userinfo.go,
	// workspace_api.go): an access token in the Authorization header.
	handle("GET /api/oauth/userinfo", s.userinfo)
	handle("GET /api/workspace", s.workspaceAPI)
	// The "Needs you" queue (needs_api.go): an access token with
	// hatchyard:needs, or an assistant token from token exchange.
	handle("GET /api/needs", s.needsListAPI)
	handle("POST /api/needs", s.needsCreateAPI)
	handle("GET /api/needs/closed", s.needsClosedAPI)
	handle("GET /api/needs/{id}", s.needsGetAPI)
	handle("POST /api/needs/{id}/done", s.needsDoneAPI)
	handle("POST /api/needs/{id}/dismiss", s.needsDismissAPI)
	handle("POST /api/needs/{id}/reopen", s.needsReopenAPI)
	handle("POST /api/needs/{id}/assign", s.needsAssignAPI)
	handle("POST /api/needs/{id}/decide", s.needsDecideAPI)
	// The front door of private apps (door_api.go): a server's door
	// client, with HTTP Basic, reads its team and registers its hosts.
	handle("GET /api/door/members", s.doorMembersAPI)
	handle("PUT /api/door/hosts", s.doorHostsAPI)
	// Per-member app accounts (appaccounts_api.go): the same door client
	// asks for its apps' sign-in clients and sends their lists of people.
	handle("PUT /api/door/app-client", s.appClientPutAPI)
	handle("DELETE /api/door/app-client", s.appClientDeleteAPI)
	handle("PUT "+peoplePath, s.peoplePutAPI)
	// Workspace certificates by DNS-01 (acme.go): the door client takes an
	// ACME credential; lego's httpreq provider calls present and cleanup
	// with it.
	handle("POST /api/acme/credential", s.acmeCredentialAPI)
	handle("POST /api/acme/present", s.acmePresentAPI)
	handle("POST /api/acme/cleanup", s.acmeCleanupAPI)
	// Asking to open a private app, and deciding (access_requests.go).
	handle("GET "+accessRequestPath, s.withBrowserSession(s.requireSignedIn(s.accessRequestPage)))
	handle("POST "+accessRequestPath, s.requireSignedIn(s.accessRequestSubmit))
	handle("GET /access/requests/{id}", s.requireSession(s.accessDecidePage))
	handle("POST /access/requests/{id}", s.requireSession(s.accessDecideSubmit))
	// The one-line installer the docs give: curl -fsSL https://<console>/install.sh | sh.
	// It is the same reviewed copy ordered servers get, built into the binary.
	handle("GET /install.sh", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		io.WriteString(w, deploy.InstallScript)
	})
	handle("GET /setup", s.setupPage)
	handle("POST /setup", s.setupSubmit)
	handle("GET /signin", s.signInPage)
	handle("POST /signin", s.signInSubmit)
	handle("GET /signup", s.signUpPage)
	handle("POST /signup", s.signUpSubmit)
	// Forgotten password (reset.go): the mailed link moves its token into a
	// cookie, so the form's address holds none.
	handle("GET /password/forgot", s.forgotPage)
	handle("POST /password/forgot", s.forgotSubmit)
	handle("GET /password/reset/{token}", s.resetLink)
	handle("GET /password/reset", s.resetPage)
	handle("POST /password/reset", s.resetSubmit)
	handle("GET /invite/{token}", s.invitePage)
	handle("POST /invite/{token}", s.inviteSubmit)
	handle("GET /account", s.requireSession(s.accountPage))
	handle("POST /account/password", s.requireSession(s.changePassword))
	handle("GET "+stepUpPath, s.requireSession(s.confirmPage))
	handle("POST "+stepUpPath, s.requireSession(s.confirmSubmit))
	handle("POST /account/avatar", s.requireSession(s.setAvatar))
	handle("POST /account/name", s.requireSession(s.setName))
	handle("POST "+avatarPhotoPath, s.requireSession(s.uploadAvatarPhoto))
	handle("POST /account/avatar/photo/remove", s.requireSession(s.removeAvatarPhoto))
	handle("GET /avatars/{file}", s.requireSession(s.avatarPhoto))
	handle("GET /admin", s.requireAdmin(s.adminPage))
	handle("POST /admin/invites", s.requireAdmin(s.createInvite))
	handle("POST /admin/accounts/{id}/disable", s.requireAdmin(s.disableAccount))
	handle("POST /admin/accounts/{id}/enable", s.requireAdmin(s.enableAccount))
	// The operations panel (fleet.go, viewas.go): site admins only; anyone
	// else gets "Page not found".
	handle("POST /admin/accounts/{id}/view-as", s.requireSiteAdmin(s.viewAsStart))
	handle("POST "+viewAsExitPath, s.requireSignedIn(s.viewAsExit))
	handle("GET /admin/servers/{id}", s.requireSiteAdmin(s.fleetServerPage))
	// Support shells (ops_ssh.go, ops_device.go): the command line's
	// device sign-in and certificates. The /api/ calls carry an ops token
	// (or, to start a sign-in, nothing); the page is for site admins.
	handle("GET "+OpsDevicePath, s.requireSiteAdmin(s.opsDevicePage))
	handle("POST "+OpsDevicePath, s.requireSiteAdmin(s.opsDeviceSubmit))
	handle("POST "+OpsDevicePath+"/decide", s.requireSiteAdmin(s.opsDeviceDecide))
	handle("POST /api/ops/device", s.apiOpsDevice)
	handle("POST /api/ops/device/token", s.apiOpsDeviceToken)
	handle("POST /api/ops/ssh-cert", s.apiSSHCert)
	handle("POST /api/ops/logout", s.apiOpsLogout)
	// The test runs, read only (ops_testruns.go).
	handle("GET /api/ops/testruns", s.apiOpsTestRuns)
	handle("GET /api/ops/testruns/{id}", s.apiOpsTestRun)
	handle("GET /admin/servers", s.requireAdmin(s.adminServersPage))
	handle("GET /admin/servers/storage.csv", s.requireAdmin(s.adminStorageCSV))
	handle("GET /admin/servers/{id}/delete", s.withAdminOrder(s.adminOrderDeletePage))
	handle("POST /admin/servers/{id}/delete", s.withAdminOrder(s.adminOrderDelete))
	handle("POST /admin/servers/{id}/suspend", s.withSiteAdminOrder(s.adminOrderSuspend))
	handle("POST /admin/servers/{id}/restore", s.withSiteAdminOrder(s.adminOrderRestore))
	handle("POST /admin/servers/{id}/mark-running", s.withSiteAdminOrder(s.adminMarkRunning))
	handle("POST /admin/servers/{id}/finish-stop", s.withSiteAdminOrder(s.adminFinishStop))
	handle("GET /admin/health", s.requireSiteAdmin(s.healthPage))
	handle("GET /admin/testruns", s.requireSiteAdmin(s.testRunsPage))
	handle("GET /admin/testruns/{id}", s.requireSiteAdmin(s.testRunPage))
	handle("POST /admin/testruns/run", s.requireSiteAdmin(s.testRunNow))
	handle("POST /signout", s.requireSignedIn(s.signOut))
	handle("POST /signout-everywhere", s.requireSignedIn(s.signOutEverywhere))
	handle("GET /team", s.requireRole(s.teamPage, RoleAdmin, RoleDeveloper))
	handle("POST /team/invites", s.requireRole(s.teamInvite, RoleAdmin))
	handle("POST /team/settings", s.requireRole(s.teamSettingsSubmit, RoleAdmin))
	handle("POST "+teamChangesPath, s.requireRole(s.teamChangesSubmit, RoleAdmin))
	handle("POST /team/invites/{id}/withdraw", s.requireRole(s.withdrawInvite, RoleAdmin))
	handle("GET /search", s.requireSession(s.searchPage))
	// Feature suggestions (suggest.go): any signed-in account.
	handle("GET /suggest", s.requireSignedIn(s.suggestPage))
	handle("POST /suggest", s.requireSignedIn(s.suggestSubmit))
	// Report a problem (report.go): any signed-in account.
	handle("GET /report", s.requireSignedIn(s.reportPage))
	handle("POST /report", s.requireSignedIn(s.reportSubmit))
	handle("GET /credentials", s.requireSession(s.credentialsPage))
	handle("GET /credentials/new", s.requireSession(s.credentialNewPage))
	handle("POST /credentials", s.requireSession(s.credentialCreate))
	for _, rt := range memberRoutes(s) {
		handle(rt.pattern, s.withMember(rt.h))
	}
	for _, rt := range credentialRoutes(s) {
		handle(rt.pattern, s.withCredential(rt.h))
	}
	handle("GET /{$}", s.root)
	handle("GET /workspaces", s.requireSession(s.teamOverview))
	handle("GET "+overviewFreshURL, s.requireSession(s.overviewFreshVersion))
	handle("GET /installs", s.requireSession(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/workspaces", http.StatusSeeOther)
	}))
	handle("GET /installs/new", s.requireSession(s.installNewPage))
	handle("POST /installs", s.requireSession(s.installAdd))
	for _, rt := range installRoutes(s) {
		handle(rt.pattern, s.withInstall(rt.h))
	}
	for _, rt := range hubRoutes {
		handle("GET "+rt.path, s.requireSession(s.hubPage(rt)))
	}
	handle("GET /map", s.requireSession(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/apps", http.StatusSeeOther)
	}))
	handle("GET /servers", s.requireHosting(s.ordersPage))
	handle("GET /servers/new", s.requireHosting(s.orderNewPage))
	handle("POST /servers", s.requireHosting(s.orderCreate))
	for _, rt := range orderRoutes(s) {
		handle(rt.pattern, s.withOrder(rt.h))
	}
	// The ordered server's calls. No session: the registration token in the
	// JSON body is the only credential (see sessionAndCSRF).
	handle("POST /api/register", s.apiRegister)
	handle("POST /api/register/progress", s.apiProgress)
	handle("POST /api/orders/recovery-key", s.apiRecoveryKey)
	// A park's report (stopstart.go): its signature with the server's own
	// operator key is the only credential.
	handle("POST "+parkReportPath, s.apiParkReport)
	// A server's check-in (checkin.go): signed with its operator key, as
	// a park's report.
	handle("POST "+checkinPath, s.apiCheckin)
	if s.billingOn() {
		// Billing (billing.go): team admins only; everyone else gets the
		// catch-all's 404. Stripe sends the browser back to the GET pages
		// from another site (after paying, after cancelling a payment, and
		// after entering a card), so they may find the session by the
		// sign-in cookie (ssoRoutes). The webhook proves itself with
		// Stripe's signature. Managing the plan (billing_manage.go) is
		// all on the console's pages: there is no Stripe customer portal.
		handle("GET /billing", s.withBrowserSession(s.requireBillingAdmin(s.billingPage)))
		handle("GET /billing/plans", s.withBrowserSession(s.requireBillingAdmin(s.billingPlansPage)))
		handle("POST /billing/checkout", s.requireBillingAdmin(s.billingCheckout))
		handle("GET "+billingSwitchPath, s.requireBillingAdmin(s.billingSwitchPage))
		handle("POST "+billingSwitchPath, s.requireBillingAdmin(s.billingChangePlan))
		handle("POST "+billingCardPath, s.requireBillingAdmin(s.billingCard))
		handle("GET "+billingCardReturnPath, s.withBrowserSession(s.requireBillingAdmin(s.billingCardReturn)))
		handle("GET "+billingCancelPath, s.requireBillingAdmin(s.billingCancelPage))
		handle("POST "+billingCancelPath, s.requireBillingAdmin(s.billingCancel))
		handle("POST "+billingResumePath, s.requireBillingAdmin(s.billingResume))
		handle("GET /billing/return", s.withBrowserSession(s.requireBillingAdmin(s.billingReturn)))
		handle("POST "+StripeWebhookPath, s.stripeWebhook)
	}
	if s.domainsOn() {
		// Domain buying (domains_buy.go): team admins only, as billing.
		// Stripe comes back to /domains and /domains/return from another
		// site (ssoRoutes).
		handle("GET /domains", s.withBrowserSession(s.requireBillingAdmin(s.domainsPage)))
		handle("GET /domains/search", s.requireBillingAdmin(s.domainSearch))
		handle("GET /domains/buy", s.requireBillingAdmin(s.domainBuyPage))
		handle("POST /domains/checkout", s.requireBillingAdmin(s.domainCheckout))
		handle("GET /domains/return", s.withBrowserSession(s.requireBillingAdmin(s.domainReturn)))
		handle("GET /domains/{name}", s.requireBillingAdmin(s.domainPage))
		handle("POST /domains/{name}/app", s.requireBillingAdmin(s.domainSetApp))
		handle("POST /domains/{name}/renew", s.requireBillingAdmin(s.domainSetAutoRenew))
	}
	handle("/", func(w http.ResponseWriter, r *http.Request) {
		s.message(w, http.StatusNotFound, "Page not found", "There is no page at this address. Go to the start page.")
	})
}

// wrap puts every response behind the trace and request IDs, the access
// log, the security headers, the public-address redirect, panic recovery,
// the session lookup and the CSRF check, in that order.
func (s *Server) wrap(h http.Handler) http.Handler {
	return s.trace(s.accessLog(s.headers(s.canonicalHost(s.recovery(s.sessionAndCSRF(h))))))
}

// trace gives every request a trace ID and a request ID. The trace ID is the
// one in a well-formed incoming traceparent header, or a new one; the
// request ID is a well-formed incoming X-Request-ID (16 lower-case hex
// characters), or a new one. Both are in the request's context, so log lines
// and calls to gateways carry them, and in the X-Trace-Id and X-Request-ID
// response headers, so a person reporting a problem can quote them.
func (s *Server) trace(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, ok := obs.ParseTraceparent(r.Header.Get("traceparent"))
		if !ok {
			id = obs.NewTraceID()
		}
		reqID := r.Header.Get(requestIDHeader)
		if !validRequestID(reqID) {
			reqID = newRequestID()
		}
		w.Header().Set("X-Trace-Id", id)
		w.Header().Set(requestIDHeader, reqID)
		ctx := withNetMemo(withRequestID(obs.WithTrace(r.Context(), id), reqID))
		next.ServeHTTP(&logWriter{ResponseWriter: w, ctx: ctx}, r.WithContext(ctx))
	})
}

// logWriter carries the request's log context with its ResponseWriter, so
// helpers that get only the writer, such as message, log with the trace ID,
// the request ID and the account. It also notes what the access log needs:
// the status, the bytes written and the route that served the request.
type logWriter struct {
	http.ResponseWriter
	ctx     context.Context
	status  int
	bytes   int64
	pattern string
	// aborted says the request was cut off after a panic.
	aborted bool
	// view is the read-only view's banner (viewas.go), nil outside one.
	view *viewAsBanner
	// acting is who an install page's calls are made for (acting.go),
	// and held the line a page shows for a change one of them, or the
	// ?held= the page was sent to, was held as; nil when none.
	acting *client.Acting
	heldOf func(client.Held) *heldLine
	held   *heldLine
}

func (lw *logWriter) WriteHeader(code int) {
	if lw.status == 0 && code >= 300 && code < 400 {
		lw.heldRedirect()
	}
	if lw.status == 0 && code >= 200 {
		lw.status = code
	}
	lw.ResponseWriter.WriteHeader(code)
}

func (lw *logWriter) Write(b []byte) (int, error) {
	if lw.status == 0 {
		lw.status = http.StatusOK
	}
	n, err := lw.ResponseWriter.Write(b)
	lw.bytes += int64(n)
	return n, err
}

// wroteHeader says whether the answer's status line has gone out.
func (lw *logWriter) wroteHeader() bool { return lw.status != 0 }

// Unwrap lets http.ResponseController reach the underlying writer.
func (lw *logWriter) Unwrap() http.ResponseWriter { return lw.ResponseWriter }

// logCtx is the log context of the request w answers, or a bare context for
// a writer that did not come through trace.
func logCtx(w http.ResponseWriter) context.Context {
	if lw, ok := w.(*logWriter); ok {
		return lw.ctx
	}
	return context.Background()
}

// withLogAttrs adds attrs to the log context of both r and w.
func withLogAttrs(w http.ResponseWriter, r *http.Request, attrs ...slog.Attr) *http.Request {
	ctx := obs.WithAttrs(r.Context(), attrs...)
	if lw, ok := w.(*logWriter); ok {
		lw.ctx = obs.WithAttrs(lw.ctx, attrs...)
	}
	return r.WithContext(ctx)
}

// canonicalHost sends a request that reached the console under any other
// name (an older address, say) to the same path on the public address. The
// console only accepts sign-ins from its public address, so without this a
// visitor on an old address sees pages but can never sign in. Two kinds of
// request are served under any name: /healthz, which the host's health check
// calls by an internal name, and /api/, which ordered servers call at the
// address they were given when they were made.
func (s *Server) canonicalHost(next http.Handler) http.Handler {
	host := strings.TrimPrefix(s.origin, "https://")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.EqualFold(r.Host, host) || r.URL.Path == "/healthz" || strings.HasPrefix(r.URL.Path, "/api/") {
			next.ServeHTTP(w, r)
			return
		}
		// The target is always the public origin, so no request can send a
		// visitor to another site; only the path and query are carried over.
		code := http.StatusMovedPermanently
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			code = http.StatusPermanentRedirect
		}
		http.Redirect(w, r, s.origin+r.URL.RequestURI(), code)
	})
}

// headers sets the security headers on every response before anything runs.
func (s *Server) headers(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", csp)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Strict-Transport-Security", "max-age=31536000")
		h.Set("X-Frame-Options", "DENY")
		if !strings.HasPrefix(r.URL.Path, "/static/") {
			h.Set("Cache-Control", "no-store")
		}
		next.ServeHTTP(w, r)
	})
}

// recovery turns a panic into a plain 500 page that gives the request ID as
// a reference, and one Error line with the path, the request ID and the
// stack. A panic that is an error (handlers panic on a database failure) is
// logged with its text, secrets and personal details hidden; any other
// panic value is never logged: it may hold anything.
func (s *Server) recovery(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			v := recover()
			if v == nil {
				return
			}
			if v == http.ErrAbortHandler {
				panic(v)
			}
			ctx := logCtx(w)
			args := []any{"path", loggablePath(r.URL.Path), "stack", string(debug.Stack())}
			if err, ok := v.(error); ok {
				args = append(args, "err", obs.HidePII(err.Error()))
			}
			s.logFrom(ctx).Error("a request failed unexpectedly", args...)
			if lw, ok := w.(*logWriter); ok && lw.wroteHeader() {
				// Part of the page has gone out; another one cannot follow.
				// Drop the connection, so the browser does not take the
				// half page for a whole one; the access log records a 500.
				lw.aborted = true
				panic(http.ErrAbortHandler)
			}
			s.render(w, http.StatusInternalServerError, "message", page{Title: "Something went wrong", Message: ourFault(ctx)})
		}()
		next.ServeHTTP(w, r)
	})
}

// ourFault is what a page says when the console failed: a calm sentence and
// the request ID, which the logs carry, for the person to quote.
func ourFault(ctx context.Context) string {
	msg := "Something went wrong on our side. Try again in a moment."
	if id := requestIDOf(ctx); id != "" {
		msg += " Reference: " + id
	}
	return msg
}

// loggablePath is a request path that is safe to write to a log: an invite
// link's and a password reset link's token is part of its path, so
// everything after /invite/ and /password/reset/ is dropped.
// It takes a path, never a query: the /oauth/ routes' queries carry an app's
// state and PKCE values, which are never logged.
func loggablePath(p string) string {
	if strings.HasPrefix(p, "/invite/") {
		return "/invite/(token hidden)"
	}
	if strings.HasPrefix(p, "/password/reset/") {
		return "/password/reset/(token hidden)"
	}
	return p
}

// sessionAndCSRF loads the session, then refuses any state-changing request
// (anything but GET, HEAD and OPTIONS) unless its form carries the right CSRF
// token and it does not come from another site.
func (s *Server) sessionAndCSRF(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// /api/ calls come from ordered servers, not browsers. They are never
		// signed in (no session is loaded, so a cookie gives them nothing)
		// and carry their own token, so they skip the form CSRF check; they
		// must be JSON, which a cross-site form cannot send.
		if strings.HasPrefix(r.URL.Path, "/api/") {
			r.Body = http.MaxBytesReader(w, r.Body, bodyLimit(r.URL.Path))
			next.ServeHTTP(w, withState(r, &reqState{}))
			return
		}
		st := s.loadSession(w, r)
		r = withState(r, st)
		if st.account != nil {
			r = withLogAttrs(w, r, slog.Int64("account_id", st.account.ID))
		}
		if st.member != nil {
			r = withLogAttrs(w, r, slog.Int64("team_id", st.member.TeamID))
		}
		if st.viewAs != nil {
			r = withLogAttrs(w, r, slog.Int64("viewing_admin_id", st.viewAs.Admin.ID))
			if lw, ok := w.(*logWriter); ok {
				lw.view = viewBannerOf(st, s.now())
			}
			if why := viewRefusal(r); why != "" {
				s.message(w, http.StatusForbidden, "Read only", why)
				return
			}
		}
		switch r.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
			next.ServeHTTP(w, r)
			return
		}
		// An upload streams: only its first part, the csrf field, is read
		// here (sites_upload.go). Any other body goes on as a form, which
		// the upload's handler refuses.
		if isUploadPath(r.URL.Path) && strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
			r.Body = http.MaxBytesReader(w, r.Body, maxUploadBody)
			if r.ContentLength > maxUploadBody {
				writeUploadText(w, http.StatusRequestEntityTooLarge, tooBig().Error())
				return
			}
			reason := "origin"
			if s.sameOrigin(r) {
				st.upload, reason = s.openUpload(r, st)
			}
			if reason != "" {
				s.log.WarnContext(r.Context(), "an upload was refused", "reason", reason, "path", loggablePath(r.URL.Path))
				status, msg := http.StatusForbidden, "This page was out of date or came from another site, so nothing was uploaded. Reload the page and try again."
				if reason == "content-type" {
					status, msg = http.StatusBadRequest, uploadNeedsJS
				}
				writeUploadText(w, status, msg)
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		// One form takes a file: the avatar photo upload. Every other path
		// reads only urlencoded forms (ParseForm ignores a multipart body,
		// so its CSRF field is missing and it is refused).
		r.Body = http.MaxBytesReader(w, r.Body, bodyLimit(r.URL.Path))
		if reason, args := s.formRefusal(r, st); reason != "" {
			// Say why: a console whose public address is out of date
			// refuses every form, and only this line shows it.
			args = append([]any{"reason", reason, "path", loggablePath(r.URL.Path)}, args...)
			s.log.WarnContext(r.Context(), "a form was refused", args...)
			s.message(w, http.StatusForbidden, "Please try again",
				"This page was out of date or came from another site, so nothing was changed. Go back, reload the page and try again.")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// formRefusal says why a state-changing request is refused, with what to log
// beside the reason, or returns "" when it may go ahead. The origins named
// are public addresses.
func (s *Server) formRefusal(r *http.Request, st *reqState) (reason string, args []any) {
	if !s.sameOrigin(r) {
		return "origin", []any{"origin", capLen(r.Header.Get("Origin"), maxLoggedOrigin), "expected_origin", s.origin, "sec_fetch_site", capLen(r.Header.Get("Sec-Fetch-Site"), maxLoggedOrigin)}
	}
	if r.ParseForm() != nil {
		return "form", nil
	}
	if r.URL.Path == avatarPhotoPath && strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
		// The whole request is already capped, so the parts stay in memory.
		if r.ParseMultipartForm(maxAvatarUploadBytes) != nil {
			return "form", nil
		}
	}
	if !s.csrfOK(r, st) {
		return "csrf", nil
	}
	return "", nil
}

// maxLoggedOrigin caps a request's Origin header in the log: the client
// chooses it, and it could be long.
const maxLoggedOrigin = 200

// capLen is s cut to at most n bytes.
func capLen(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// sameOrigin refuses a request whose Origin (when the browser sends one) is
// not the console's own, or that the browser marks as cross-site. Browsers
// serialize Origin as "null" on form posts from pages that sent no Referer,
// so "null" is accepted only when Sec-Fetch-Site says same-origin.
func (s *Server) sameOrigin(r *http.Request) bool {
	site := r.Header.Get("Sec-Fetch-Site")
	if site == "cross-site" {
		return false
	}
	switch o := r.Header.Get("Origin"); o {
	case "", s.origin:
		return true
	case "null":
		return site == "same-origin"
	default:
		return false
	}
}

func (s *Server) csrfOK(r *http.Request, st *reqState) bool {
	got := r.PostForm.Get("csrf")
	if st.session != nil && equalTokens(got, st.session.CSRF) {
		return true
	}
	// The sign-in form also takes the pre-sign-in token from a signed-in
	// browser: an app asking for a fresh sign-in (prompt=login) sends the
	// browser here from another site, so the Strict session cookie was not
	// sent with the page and its form carries that token instead.
	if st.session != nil && r.URL.Path != "/signin" {
		return false
	}
	c, err := r.Cookie(csrfCookie)
	if err != nil {
		return false
	}
	return equalTokens(got, c.Value)
}

// requireSignedIn sends a browser that is not signed in to the sign-in page.
// Only signing out uses it alone: every other page needs requireSession.
func (s *Server) requireSignedIn(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if stateOf(r).session == nil {
			http.Redirect(w, r, signInFor(r), http.StatusSeeOther)
			return
		}
		h(w, r)
	}
}

// signInFor is the sign-in page for a signed-out request: a page opened
// with GET is passed on as next, so signing in comes back to it; anything
// else (a form post whose session ran out) goes to the plain page.
func signInFor(r *http.Request) string {
	if r.Method == http.MethodGet {
		if next := safeNext(r.URL.RequestURI()); next != "" && next != "/" {
			return "/signin?next=" + url.QueryEscape(next)
		}
	}
	return "/signin"
}

// requireSession sends a browser that is not signed in to the sign-in page,
// and refuses an account that is in no team or whose access to its team has
// ended (a contributor past their end date): such an account can only sign
// out.
func (s *Server) requireSession(h http.HandlerFunc) http.HandlerFunc {
	return s.requireSignedIn(func(w http.ResponseWriter, r *http.Request) {
		m := stateOf(r).member
		if m == nil || m.Expired(s.now()) {
			s.render(w, http.StatusForbidden, "ended", page{Title: "Your access has ended", Account: stateOf(r).account, CSRF: stateOf(r).session.CSRF})
			return
		}
		h(w, r)
	})
}

// page is what every template sees.
type page struct {
	// Consent is the MCP consent page's content (mcp_authorize.go);
	// SignIn the keys page's MCP sign-in section (mcp_connections.go).
	Consent *consentView
	SignIn  *signInSection
	// Teams and TeamID are the order form's team choice.
	Teams   []Team
	TeamID  int64
	Title   string
	Account *Account
	CSRF    string
	Error   string
	// Hosted says the console ordered the workspace's server: its agent
	// and keys are ours to look after.
	Hosted bool
	// Reach is the calm note when the workspace could not be read.
	Reach *reachNote
	// Power is a hosted workspace's server, stopped or running, on its
	// settings and on the stop and start confirm pages (stopstart.go).
	Power *serverPower
	// NoRemove, when set, says why the workspace can't be removed from the
	// console now; the Remove button is then hidden.
	NoRemove string
	Message  string
	Email    string
	Notice   string
	// Held is the line about a change what the person saved was held as
	// (acting.go); it takes the place of Notice.
	Held *heldLine
	// ContactEmail is the public contact address (contactEmail); render
	// sets it on every page.
	ContactEmail string
	// Suggest is the feature suggestion form (suggest.go).
	Suggest *suggestForm
	// Report is the Report a problem form (report.go).
	Report *reportForm
	// ReportReq, on an error page, is its request ID for the Report a
	// problem link.
	ReportReq string
	// Access is the request access and decide pages (access_requests.go).
	Access *accessPage
	// Invite sign-up. The form posts back to the page's own address, so the
	// invite token is never written into the page.
	EmailLocked bool
	// Admin page.
	Accounts []accountRow
	Invites  []inviteRow
	NewLink  string
	// Installs.
	Installs []installRow
	Install  *installRow
	// Suspended says the install's workspace is suspended: pages show a banner.
	Suspended bool
	// AbuseEmail is the support address the suspended banner names, if set.
	AbuseEmail string
	Name       string
	// Domain is the workspace domain new orders get an address under, ""
	// when names are off.
	Domain       string
	GatewayURL   string
	Bundles      []bundleRow
	BundlesRead  bool
	Requests     []requestRow
	RequestsRead bool
	LastContact  string
	// Marketplace and requests.
	Tools   []toolRow
	Request *requestRow
	Refresh bool
	// Keys, calls and scans.
	Keys     []keyRow
	KeysRead bool
	Grants   []grantChoice
	// GrantGroups is Grants by building block, for the keys page's form.
	GrantGroups []grantGroup
	MCPURL      string
	NewKey      *createdKey
	Calls       []callRow
	CallsRead   bool
	// Changes is Workspace changes on Activity.
	Changes   []changeRow
	Scans     []scanRow
	ScansRead bool
	// ScanDetail is one repository's scan with its vulnerabilities, on
	// the scans page with ?repo=.
	ScanDetail *scanDetail
	// Ordered servers.
	Orders      []orderRow
	Order       *orderRow
	OrderingOff bool
	Orphans     []orphanRow
	// NetRows are each server's network checks (netwatch.go), on the
	// admin Servers page.
	NetRows []netRow
	// Storage is Servers and storage on /admin/servers (storage_admin.go).
	Storage    *storageView
	FormAction string
	Back       string
	// ToWorkspaces points a message page at All workspaces, not the start page.
	ToWorkspaces bool
	// Team and credentials.
	TeamAdmin bool
	MaxDays   int
	Members   []memberRow
	// RoleConfirm asks to confirm granting or taking away admin;
	// InviteOpen opens the invite form; PastInvites are the used,
	// withdrawn and expired ones (Invites, the open ones).
	RoleConfirm *roleConfirm
	InviteOpen  bool
	PastInvites []inviteRow
	// MailOn says the console can send email (invites are mailed).
	MailOn bool
	// PlanLine is the team's plan, read-only, for team admins.
	PlanLine string
	// TeamSettings are the team's settings, for team admins
	// (teamsettings.go).
	TeamSettings []teamSettingRow
	// The account page's avatar form.
	Avatar        Avatar
	AvatarStyles  []avatarChoice
	AvatarColours []avatarChoice
	Creds         []credRow
	Cred          *credRow
	CredTypes     []*credTypeRow
	CredType      *credTypeRow
	Label         string
	Scope         string
	OrphanCreds   int
	Waits         []waitRow
	InUse         []waitRow
	// Apps from recipes.
	Recipes  []recipeRow
	Recipe   *recipeRow
	Apps     []appRow
	AppsRead bool
	App      *appRow
	// AppV is the app page (apppage.go).
	AppV *appView
	// Upload is an upload's result (sites_upload.go).
	Upload       *uploadView
	ConfigFields []configField
	NeedFields   []needField
	Deps         []string
	Blocked      bool
	CanDeploy    bool
	MaxAppName   int
	// Stack map: the marketplace's "What it sets up" preview.
	Map *stackMap
	// View is the Apps page's view, "list" or "fit"; Fit is How it fits
	// together on it.
	View string
	Fit  *fitView
	// List is the Apps page's list.
	List *appsList
	// Overview is the team's start page; WS is a workspace's Overview.
	Overview *overviewView
	WS       *wsView
	// Fresh is the freshness line on a workspace page without WS (the
	// Overview's is WS.Fresh); nil draws nothing.
	Fresh *freshLine
	// TitleIcon is an icon drawn next to the page title.
	TitleIcon string
	// The marketplace: templates first, then building blocks (apps), and
	// one item's own page.
	Templates []cardRow
	Blocks    []cardRow
	Item      *itemView
	// Tmpl is a template's install form or one install's progress;
	// TmplRows the stack's template installs.
	Tmpl     *templateView
	TmplRows []templateRow
	// Domains is an app's domains page, or the stack's base domain.
	Domains *domainsInfo
	// Env is an app's Environment page (appenv.go).
	Env *envView
	// SignInSetting is the settings page's sign-in part (mcp_signin.go).
	SignInSetting *signInSetting
	// ToolSignIns are the settings page's personal sign-in sections for
	// Gitea and Jenkins (toolsignin.go).
	ToolSignIns []*signinBox
	// Upgrade is the settings page's Hatchyard version part, for a team
	// admin on a workspace added by hand (upgrade_button.go).
	Upgrade *serverUpgrade
	// Login is an app's admin login, on the one page that shows it.
	Login *shownLogin
	// SetupNotice says which app's private setup page is open on the
	// stack, on an app page that shows Finish setup.
	SetupNotice string
	// Backups is a stack's Backups page.
	Backups *backupsView
	// Hub is set on the pages that ask which stack to open.
	Hub *hubInfo
	// Health is the site admin's Health page (health.go).
	Health *healthReport
	// TestRuns is the site admin's Test runs pages (testrun_pages.go).
	TestRuns *testRunsView
	// Nav is the sidebar and page header; render fills it in.
	Nav navInfo
	// Landing is the public homepage (signed out, at /): its own layout,
	// with Description as the meta and Open Graph description.
	Landing     bool
	Description string
	// Home is what the homepage's pictures read from the product.
	Home *homeView
	// Public is a marketplace page drawn for someone signed out: the
	// homepage's header and footer around it (with Landing set).
	Public bool
	// Canonical is the page's own full address, for search engines and
	// link previews.
	Canonical string
	// Market is the marketplace front page (market_front.go).
	Market *frontView
	// Wide pages use the whole width of the screen; OwnHead pages draw
	// their own heading, so the console's page header is left out.
	Wide    bool
	OwnHead bool
	// Search is the search page's query and results.
	Search *searchView
	// Next is where sign-in goes afterwards: a path on this console,
	// checked by safeNext.
	Next string
	// StepUpFor is what Confirm it's you is for (stepup.go).
	StepUpFor string
	// ChangeQ is the change queue's pages: the list, one change, and the
	// Team page's Changes section (changequeue_*.go).
	ChangeQ *changeQueueView
	// TeamChanges is the Team page's Changes section, for team admins.
	TeamChanges *teamChangesView
	// Net is the Private network page; TeamNet the Team page's Private
	// network card, for team admins (network.go).
	Net     *networkView
	TeamNet *teamNetworkView
	// Client is the sign-in client a sign-up started from, nil for a plain
	// sign-up; TeamName is the sign-up form's team name (signup.go).
	Client   *signUpClient
	TeamName string
	// FormName is the sign-up form's optional name.
	FormName string
	// OpenClients are the start page's links to the sign-in clients.
	OpenClients []clientLink
	// Plans are billing's Choose a plan cards; PlanNote is the line under
	// each card's button. ChangePlan draws them as Change plan, each
	// leading to Switch plan (GET /billing/plan). Billing is the Billing
	// page; BillingConfirm is Switch plan or Cancel plan.
	Plans    []planCard
	PlanNote string
	// Enterprise is the Enterprise card beside the plans, nil when hidden.
	Enterprise     *enterpriseCard
	ChangePlan     bool
	Billing        *billingView
	BillingConfirm *confirmView
	// Shop is the domain buying page with its search; Buy is the page
	// before payment for one domain (domains_buy.go).
	Shop *shopView
	Buy  *buyView
	// Bought is one bought domain's page (domains_point.go).
	Bought *domainView
	// ViewAs is the banner of a site admin's read-only view of an account
	// (viewas.go); render sets it.
	ViewAs *viewAsBanner
	// Fleet is the site admin's Servers page; FleetServer one server's
	// page (fleet.go).
	Fleet       *fleetView
	OpsDevice   *opsDeviceConfirm
	FleetServer *fleetServerView
}

// render executes a page into a buffer first, so a template error is a clean
// 500 rather than half a page.
func (s *Server) render(w http.ResponseWriter, status int, name string, p page) {
	ctx := context.Background()
	if lw, ok := w.(*logWriter); ok && lw.ctx != nil {
		ctx = lw.ctx // the request's, with its netMemo
	}
	p.Nav = s.navFor(ctx, name, &p)
	p.ContactEmail = s.contactEmail
	if lw, ok := w.(*logWriter); ok && lw.view != nil {
		p.ViewAs = lw.view
	}
	if lw, ok := w.(*logWriter); ok {
		if p.Held = lw.heldNow(); p.Held != nil && !p.Held.KeepNotice {
			p.Notice = ""
		}
	}
	if p.Install != nil {
		if sus, err := s.store.InstallSuspended(p.Install.ID); err != nil {
			s.log.ErrorContext(logCtx(w), "the workspace's suspension could not be read", "err", err)
		} else {
			p.Suspended = sus
			p.AbuseEmail = s.abuseEmail
		}
	}
	var buf bytes.Buffer
	if err := s.pages[name].ExecuteTemplate(&buf, "base", p); err != nil {
		// Nothing of the page has been sent: it is drawn into buf first.
		s.logFrom(logCtx(w)).Error(fmt.Sprintf("the %s page could not be drawn", name), "template", name, "err", err)
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusInternalServerError)
		io.WriteString(w, ourFault(logCtx(w))+"\n")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	w.Write(buf.Bytes())
}

// message answers with a plain page: a title and what to do next. A server
// side failure is logged with what the page says: at Warn when a gateway did
// not answer or answered badly (502, 504), which is about that gateway, and
// at Error for any other 5xx, which is ours.
func (s *Server) message(w http.ResponseWriter, status int, title, msg string) {
	switch {
	case status == http.StatusBadGateway || status == http.StatusGatewayTimeout:
		s.log.WarnContext(logCtx(w), "a request failed: "+title, "status", status, "detail", msg)
	case status >= 500:
		s.log.ErrorContext(logCtx(w), "a request failed: "+title, "status", status, "detail", msg)
	}
	pg := page{Title: title, Message: msg}
	if status >= 500 {
		pg.ReportReq = w.Header().Get(requestIDHeader)
	}
	s.render(w, status, "message", pg)
}

func (s *Server) audit(accountID int64, action, detail string) {
	if err := s.store.Audit(accountID, action, detail, s.now()); err != nil {
		s.log.ErrorContext(context.Background(), "the audit log could not be written", "err", err)
	}
}

// --- pages ---

func (s *Server) signInPage(w http.ResponseWriter, r *http.Request) {
	next := safeNext(r.URL.Query().Get("next"))
	se := stateOf(r).session
	req, _, pending := s.pendingRequest(w, r)
	// A signed-in browser goes on, unless an app asked it to sign in again
	// (prompt=login) and it has not since the app asked.
	if se != nil && !(next == continuePath && pending && loginDue(req, se)) {
		// Someone signed in who comes here on the way to a page whose
		// decisions need a recent sign-in (approving a change) asks to
		// sign in again: that is Confirm it's you. Sending them straight
		// on would do nothing. An admin viewing an account cannot confirm
		// it, so goes on as before.
		if purpose, ok := stepUpPageOf(next); ok && stateOf(r).viewAs == nil && !s.recentlyConfirmed(r) {
			http.Redirect(w, r, stepUpHrefFor(next, purpose), http.StatusSeeOther)
			return
		}
		http.Redirect(w, r, afterSignIn(next), http.StatusSeeOther)
		return
	}
	var tok string
	if se != nil {
		tok = se.CSRF
	} else {
		var err error
		if tok, err = anonCSRF(w, r); err != nil {
			panic(err)
		}
	}
	s.render(w, http.StatusOK, "signin", page{Title: "Sign in", CSRF: tok, Next: next})
}

// afterSignIn is where a signed-in browser goes: next when it is set (and
// already checked by safeNext), else the start page.
func afterSignIn(next string) string {
	if next == "" {
		return "/"
	}
	return next
}

// signInWrong is the only thing a failed sign-in ever says: an unknown email,
// a wrong password and a turned-off account look the same.
const signInWrong = "That email or password is wrong."

func (s *Server) signInSubmit(w http.ResponseWriter, r *http.Request) {
	email := normalizeEmail(r.PostForm.Get("email"))
	password := r.PostForm.Get("password")
	next := safeNext(r.PostForm.Get("next"))
	ip := clientIP(r, s.proxyHops)
	now := s.now()
	s.pendingRequest(w, r) // the CSP, for the redirects that may end at an app
	again := func(status int, msg string) {
		tok, err := anonCSRF(w, r)
		if err != nil {
			panic(err)
		}
		if st := stateOf(r); st.session != nil {
			tok = st.session.CSRF
		}
		s.render(w, status, "signin", page{Title: "Sign in", CSRF: tok, Error: msg, Email: email, Next: next})
	}
	busy := func() {
		w.Header().Set("Retry-After", "10")
		again(http.StatusServiceUnavailable, "The console is busy right now, so your password was not checked. Please try again in a moment.")
	}
	// The attempt is counted before the password is checked, in one step with
	// the limit check, so the right password is refused too while a limit is
	// reached and parallel requests cannot get past it.
	res, ok, auditIt := s.limits.reserve(email, ip, now)
	if !ok {
		if auditIt {
			s.audit(0, "signin_limited", "")
		}
		again(http.StatusTooManyRequests, "Too many failed sign-ins. "+limitLiftsText)
		return
	}
	acct, err := s.store.AccountByEmail(email)
	if err != nil && !errors.Is(err, ErrNotFound) {
		s.limits.release(res)
		panic(err)
	}
	good := false
	if err == nil && !acct.Disabled && len(password) <= maxPasswordLen {
		if s.onVerify != nil {
			s.onVerify()
		}
		good, err = verifyPassword(r.Context(), acct.PasswordHash, password)
	} else {
		// Spend the same time as a real check, so timing does not tell which
		// emails have accounts or which are turned off.
		var dummy string
		if dummy, err = s.dummyHash(r.Context()); err == nil {
			_, err = verifyPassword(r.Context(), dummy, password[:min(len(password), maxPasswordLen)])
		}
	}
	if errors.Is(err, ErrBusy) {
		s.limits.release(res)
		busy()
		return
	}
	if err != nil {
		s.limits.release(res)
		panic(err)
	}
	if !good {
		s.audit(0, "signin_failed", "")
		again(http.StatusUnauthorized, signInWrong)
		return
	}
	// A correct password takes back this attempt's reservation only; the
	// failures already counted for the account and the address stay.
	s.limits.release(res)
	if acct.Disabled { // not reached: a turned-off account never gets a real check
		again(http.StatusUnauthorized, signInWrong)
		return
	}
	if err := s.store.TouchSignIn(acct.ID, now); err != nil {
		panic(err)
	}
	if err := s.startSession(w, r, acct.ID, ""); err != nil {
		panic(err)
	}
	s.audit(acct.ID, "signin", "")
	http.Redirect(w, r, afterSignIn(next), http.StatusSeeOther)
}

// dummyHash is a hash of a random password, checked against when the email
// has no account. It is made on first use.
func (s *Server) dummyHash(ctx context.Context) (string, error) {
	s.dummyMu.Lock()
	defer s.dummyMu.Unlock()
	if s.dummy != "" {
		return s.dummy, nil
	}
	tok, err := randomToken()
	if err != nil {
		return "", err
	}
	h, err := hashPasswordWith(ctx, s.params, tok)
	if err != nil {
		return "", err
	}
	s.dummy = h
	return h, nil
}

func (s *Server) signOut(w http.ResponseWriter, r *http.Request) {
	st := stateOf(r)
	s.endViewBeforeSignOut(st)
	if err := s.store.DeleteSession(st.session.IDHash, st.session.AccountID); err != nil {
		panic(err)
	}
	s.endBrowserSession(w)
	s.audit(st.session.AccountID, "signout", "")
	http.Redirect(w, r, "/signin", http.StatusSeeOther)
}

func (s *Server) signOutEverywhere(w http.ResponseWriter, r *http.Request) {
	st := stateOf(r)
	s.endViewBeforeSignOut(st)
	if err := s.store.DeleteAccountSessions(st.session.AccountID); err != nil {
		panic(err)
	}
	// Everywhere includes the apps signed in through Hatchyard.
	if err := s.store.RevokeAccountGrants(st.session.AccountID, s.now()); err != nil {
		panic(err)
	}
	s.endBrowserSession(w)
	s.audit(st.session.AccountID, "signout_everywhere", "")
	http.Redirect(w, r, "/signin", http.StatusSeeOther)
}

// setupOpen reports whether first-admin setup can still happen.
func (s *Server) setupOpen() bool {
	if s.adminEmail == "" {
		return false
	}
	if has, err := s.store.HasAdmin(); err != nil || has {
		return false
	}
	_, err := s.store.SetupTokenHash()
	return err == nil
}

func (s *Server) setupClosed(w http.ResponseWriter) {
	s.message(w, http.StatusNotFound, "Setup is not open",
		"The first admin account already exists, or no setup token was made. Sign in instead; if nobody can, set HATCHYARD_CONSOLE_ADMIN_EMAIL on an empty console and restart it.")
}

// emailTaken answers a setup whose admin email already has an account that
// is not an admin. The setup token is not burned.
func (s *Server) emailTaken(w http.ResponseWriter) {
	s.message(w, http.StatusConflict, "That email already has an account",
		"An account with "+s.adminEmail+" already exists but is not an admin, so setup cannot create it. Set HATCHYARD_CONSOLE_ADMIN_EMAIL to another address and restart the console.")
}

func (s *Server) setupPage(w http.ResponseWriter, r *http.Request) {
	if !s.setupOpen() {
		s.setupClosed(w)
		return
	}
	tok, err := anonCSRF(w, r)
	if err != nil {
		panic(err)
	}
	if st := stateOf(r); st.session != nil {
		tok = st.session.CSRF
	}
	s.render(w, http.StatusOK, "setup", page{Title: "Set up the console", CSRF: tok, Email: s.adminEmail})
}

func (s *Server) setupSubmit(w http.ResponseWriter, r *http.Request) {
	if !s.setupOpen() {
		s.setupClosed(w)
		return
	}
	csrf := r.PostForm.Get("csrf")
	again := func(status int, msg string) {
		s.render(w, status, "setup", page{Title: "Set up the console", CSRF: csrf, Email: s.adminEmail, Error: msg})
	}
	given := hashToken(r.PostForm.Get("token"))
	stored, err := s.store.SetupTokenHash()
	if err != nil || !equalTokens(given, stored) {
		again(http.StatusForbidden, "That setup token is not right. Use the token printed in the console's log when it started.")
		return
	}
	password := r.PostForm.Get("password")
	if len([]rune(password)) < minPasswordLen || len(password) > maxPasswordLen {
		again(http.StatusBadRequest, "Choose a password of at least 12 characters (and at most 1024).")
		return
	}
	if _, err := s.store.AccountByEmail(s.adminEmail); err == nil {
		s.emailTaken(w)
		return
	}
	hash, err := hashPasswordWith(r.Context(), s.params, password)
	if errors.Is(err, ErrBusy) {
		w.Header().Set("Retry-After", "10")
		again(http.StatusServiceUnavailable, "The console is busy right now. Please try again in a moment.")
		return
	}
	if err != nil {
		panic(err)
	}
	id, err := s.store.CompleteSetup(func(stored string) bool { return equalTokens(given, stored) }, s.adminEmail, hash, s.now())
	if errors.Is(err, ErrSetupClosed) {
		s.setupClosed(w)
		return
	}
	if errors.Is(err, ErrEmailTaken) {
		s.emailTaken(w)
		return
	}
	if err != nil {
		panic(err)
	}
	if err := s.startSession(w, r, id, ""); err != nil {
		panic(err)
	}
	s.audit(id, "setup_admin", "")
	s.log.InfoContext(r.Context(), "the first admin account was created; the setup token no longer works.")
	http.Redirect(w, r, "/", http.StatusSeeOther)
}
