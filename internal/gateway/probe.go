package gateway

// The uptime probe: whether each app's public address answers. An app's
// State says what the gateway did (deployed it, the agent saw it start);
// this says whether a visitor gets an answer. Layer 1 of the uptime design:
//
//   - Every model.ProbeInterval a worker (StartProber) asks the address of
//     each running app, through Traefik and the front door, the way a
//     visitor would: its recipe's or template's HTTP health path on the
//     host Hatchyard gave it (never a domain of the app's own: the gateway
//     does not ask addresses a customer's DNS points), falling back to /.
//     Apps that sleep, are stopped, are setting up or are removed are never
//     asked, so a probe never wakes an app; nor are apps only some networks
//     may reach (the probe's address may not be one of them), or a server
//     in IP mode (its apps have no names).
//   - Every probe is a HEAD request. It carries no body, so it adds no
//     byte to an app's traffic; the sleeper never counts a HEAD as a visit
//     (sleep_metrics.go), so a probe never keeps an app awake; and the
//     traffic takes the probe's own requests out of each app's request
//     counts (noteProbeRequests, traffic.go), so a probe is never counted
//     as a customer's traffic. A HEAD answered 405 or 501 (the app does not
//     take HEAD) counts as answering.
//   - The front door: every answer the door of private apps makes itself
//     carries model.DoorHeader (door.go): a sign-in (401, or 302 to its
//     sign-in page), "not set up" (403), "can't check" (503). Any of them
//     counts as answering, whatever its status: Traefik, the certificate
//     and Hatchyard's door work, and that is what a visitor reaches first;
//     the app behind the door is not checked through it, and the request
//     never reaches it. A 401 without the header (a public app's own) is a
//     client_error. Every 3xx counts as answering: a redirect on the same
//     host is followed (at most model.ProbeMaxRedirects), one to another
//     host never is.
//   - model.ProbeFailsDown failed checks in a row make the app not
//     answering (HealthDown) and open an incident; model.ProbeOksUp good
//     ones make it answer again and end it. Within model.ProbeUnknownGrace
//     of the app's last change (or the probe's start) no incident opens.
//     A 404 is a failure: the app is not serving its address. A 404 or 5xx
//     of an app with no workload at all in its namespace is
//     ProbeCauseNoDeploy.
//   - The probe only observes. It never restarts, moves or resizes anything.

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
	"github.com/hatch-work/hatchyard/internal/recipes"
)

// probeState is the prober's settings and when it started. Tests replace
// urlFor (to point an app at an httptest server), the caps and workloads.
type probeState struct {
	mu sync.Mutex
	// startedAt is when StartProber ran; zero before.
	startedAt time.Time
	// client makes the probes; nil means probeClient().
	client *http.Client
	// urlFor builds the address probed for an app's host and health path;
	// nil means https://<host><path>.
	urlFor func(host, path string) string
	// concurrency and perRound cap the probes at once and per round; 0
	// means model.ProbeConcurrency and model.ProbeMaxPerRound.
	concurrency, perRound int
	// workloads lists an app's workloads, to tell no_deploy; nil means the
	// sleeper's cluster, when sleeping is on.
	workloads func(ctx context.Context, ns, appID string) ([]Workload, error)
}

// probeClient is the probes' HTTP client: no proxy, no kept connections
// (each probe makes its own, as a new visitor does), and redirects followed
// only on the same host.
func probeClient() *http.Client {
	d := &net.Dialer{Timeout: model.ProbeTimeout}
	return &http.Client{
		Timeout: model.ProbeTimeout,
		Transport: &http.Transport{
			Proxy:                  nil,
			DialContext:            d.DialContext,
			TLSClientConfig:        &tls.Config{MinVersion: tls.VersionTLS12},
			TLSHandshakeTimeout:    model.ProbeTimeout,
			ResponseHeaderTimeout:  model.ProbeTimeout,
			DisableKeepAlives:      true,
			MaxResponseHeaderBytes: model.ProbeBodyCap * 16,
		},
		CheckRedirect: probeRedirect,
	}
}

// probeRedirect follows a redirect only on the probed host, and at most
// model.ProbeMaxRedirects; otherwise the redirect itself is the answer.
func probeRedirect(req *http.Request, via []*http.Request) error {
	if len(via) > model.ProbeMaxRedirects || req.URL.Host != via[0].URL.Host {
		return http.ErrUseLastResponse
	}
	return nil
}

// probeTarget is one app to probe.
type probeTarget struct {
	app         App
	host, url   string
	lastCheckAt time.Time
}

// probeable says whether app a is probed, and where: its host and health
// path.
func (g *Gateway) probeable(a App) (host, path string, ok bool) {
	if a.State != "running" || a.Asleep != nil || a.Stopped != nil || a.AllowMode == model.AllowNetworks || g.ipMode() || g.opts.Domain == "" {
		return "", "", false
	}
	var ours []string
	for _, h := range a.Hosts {
		if strings.HasSuffix(h, "."+g.opts.Domain) {
			ours = append(ours, h)
		}
	}
	if len(ours) == 0 {
		return "", "", false
	}
	host, path = ours[0], model.ProbeDefaultPath
	label := func(h string) string { l, _, _ := strings.Cut(h, "."); return l }
	pick := func(want, p string) {
		for _, h := range ours {
			if label(h) == want && strings.HasPrefix(p, "/") {
				host, path = h, p
				return
			}
		}
	}
	switch {
	case a.Template != "":
		if t, found := g.templates[a.Template]; found {
			for _, c := range t.Components {
				if !c.Built() || c.Expose == nil || c.Health == nil || c.Health.Path == "" {
					continue
				}
				want := c.Expose.Host
				if want == "" {
					want = a.Name
				}
				pick(want, c.Health.Path)
				break
			}
		}
	default:
		r, found := g.recipes[a.Recipe]
		if !found || r.Health.HTTP == nil {
			break
		}
		port := r.Health.HTTP.Port
		if prefix := a.Prefixes[port]; prefix != "" {
			pick(prefix, r.Health.HTTP.Path)
		} else if first := firstPublicPort(r); first == port && strings.HasPrefix(r.Health.HTTP.Path, "/") {
			path = r.Health.HTTP.Path
		}
	}
	return host, path, true
}

// firstPublicPort is the name of the recipe's first public port, whose
// host is the app's first.
func firstPublicPort(r *recipes.Recipe) string {
	for _, p := range r.Run.Ports {
		if p.Public {
			return p.Name
		}
	}
	return ""
}

// StartProber starts the uptime probe (probe.go) as one of the gateway's
// own goroutines: a round now, then one every model.ProbeInterval, until
// ctx ends. WaitBackground waits for it.
func (g *Gateway) StartProber(ctx context.Context) {
	p := &g.probe
	p.mu.Lock()
	p.startedAt = g.now()
	p.mu.Unlock()
	g.goBackground(func() {
		t := time.NewTicker(model.ProbeInterval)
		defer t.Stop()
		for {
			g.ProbeRound(ctx)
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	})
}

// ProbeRound probes the apps due, at most the round's cap, the ones
// checked longest ago first, a few at a time, and keeps what each saw.
// Apps no longer probed lose their row and their open incident ends.
// StartProber calls it every interval; tests call it directly.
func (g *Gateway) ProbeRound(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	log := g.sleepLog()
	apps, err := g.ListApps(ctx)
	if err != nil {
		log.ErrorContext(ctx, "probe: the apps could not be read", "kind", "probe", "err", err.Error())
		return
	}
	rows, err := g.store.ProbeRows()
	if err != nil {
		log.ErrorContext(ctx, "probe: the probe records could not be read", "kind", "probe", "err", err.Error())
		return
	}
	p := &g.probe
	p.mu.Lock()
	client, urlFor, conc, per, workloads := p.client, p.urlFor, p.concurrency, p.perRound, p.workloads
	p.mu.Unlock()
	if client == nil {
		client = probeClient()
	}
	if urlFor == nil {
		urlFor = func(host, path string) string { return "https://" + host + path }
	}
	if conc <= 0 {
		conc = model.ProbeConcurrency
	}
	if per <= 0 {
		per = model.ProbeMaxPerRound
	}
	if workloads == nil {
		g.sleep.mu.Lock()
		if g.sleep.on && g.sleep.opts.Cluster != nil {
			workloads = g.sleep.opts.Cluster.Workloads
		}
		g.sleep.mu.Unlock()
	}
	keep := map[string]bool{}
	var due []probeTarget
	for _, a := range apps {
		host, path, ok := g.probeable(a)
		if !ok {
			continue
		}
		keep[a.ID] = true
		due = append(due, probeTarget{app: a, host: host, url: urlFor(host, path), lastCheckAt: rows[a.ID].Last.At})
	}
	if err := g.store.ForgetProbes(keep, g.now().UTC()); err != nil {
		log.ErrorContext(ctx, "probe: the records of apps no longer probed could not be dropped", "kind", "probe", "err", err.Error())
	}
	sort.SliceStable(due, func(i, j int) bool {
		if !due[i].lastCheckAt.Equal(due[j].lastCheckAt) {
			return due[i].lastCheckAt.Before(due[j].lastCheckAt)
		}
		return due[i].app.Name < due[j].app.Name
	})
	if len(due) > per {
		due = due[:per]
	}
	sem := make(chan struct{}, conc)
	var wg sync.WaitGroup
	for _, t := range due {
		select {
		case <-ctx.Done():
		case sem <- struct{}{}:
		}
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			c, reached := probeOnce(ctx, client, t, g.now)
			g.noteProbeRequests(t.app.ID, reached, g.now())
			if ctx.Err() != nil {
				return // the gateway stops: not the app's failure
			}
			if !c.OK && workloads != nil && (c.Cause == model.ProbeCauseNotFound || c.Cause == model.ProbeCauseServerError) {
				wctx, cancel := context.WithTimeout(ctx, model.ProbeNoDeployTimeout)
				ws, err := workloads(wctx, t.app.Namespace, t.app.ID)
				cancel()
				switch {
				case err != nil:
					g.appLog(log, "probe", t.app).DebugContext(ctx, "probe: the app's workloads could not be read", "err", err.Error())
				case len(ws) == 0:
					c.Cause = model.ProbeCauseNoDeploy
				}
			}
			if _, err := g.store.RecordProbe(t.app.ID, t.app.Name, "https://"+t.host, c, g.probeQuietUntil(t.app)); err != nil {
				g.appLog(log, "probe", t.app).ErrorContext(ctx, "probe: the check could not be kept", "err", err.Error())
			}
		}()
	}
	wg.Wait()
}

// probeQuietUntil is when app a's grace ends: model.ProbeUnknownGrace
// after its last change, or after the probe started, whichever is later.
func (g *Gateway) probeQuietUntil(a App) time.Time {
	g.probe.mu.Lock()
	from := g.probe.startedAt
	g.probe.mu.Unlock()
	if a.UpdatedAt.After(from) {
		from = a.UpdatedAt
	}
	return from.Add(model.ProbeUnknownGrace).UTC()
}

// probeOnce asks t's address once, with a HEAD. reached is how many of
// its requests (redirects followed included) reached the app through
// Traefik: every answer but the front door's, which the app never sees.
func probeOnce(ctx context.Context, client *http.Client, t probeTarget, now func() time.Time) (c model.ProbeCheck, reached int) {
	c = model.ProbeCheck{At: now().UTC()}
	ctx, cancel := context.WithTimeout(ctx, model.ProbeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, t.url, nil)
	if err != nil {
		c.Cause = model.ProbeCauseDNS
		return c, 0
	}
	req.Header.Set("User-Agent", model.ProbeUserAgent)
	// The redirects followed are answers too: count them.
	counting := *client
	follow := client.CheckRedirect
	if follow == nil {
		follow = probeRedirect
	}
	counting.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		err := follow(next, via)
		if err == nil && next.Response != nil && !fromDoor(next.Response) {
			reached++
		}
		return err
	}
	start := time.Now()
	resp, err := counting.Do(req)
	if err != nil {
		c.MS, c.Cause = time.Since(start).Milliseconds(), probeErrCause(err)
		return c, reached
	}
	_, _ = io.CopyN(io.Discard, resp.Body, model.ProbeBodyCap)
	resp.Body.Close()
	if !fromDoor(resp) {
		reached++
	}
	c.MS, c.Status = time.Since(start).Milliseconds(), resp.StatusCode
	c.OK, c.Cause = probeJudge(resp.StatusCode, fromDoor(resp))
	return c, reached
}

// fromDoor says the front door made the answer itself (model.DoorHeader).
func fromDoor(resp *http.Response) bool {
	return resp.Header.Get(model.DoorHeader) == model.DoorHeaderValue
}

// probeJudge says whether an answer to a HEAD counts as answering, and
// why not. door says the front door made it.
func probeJudge(status int, door bool) (bool, string) {
	switch {
	case door:
		return true, "" // Hatchyard's door answers for the app
	case status >= 200 && status < 400:
		return true, ""
	case status == http.StatusMethodNotAllowed || status == http.StatusNotImplemented:
		return true, "" // the app answers, only not to HEAD
	case status == http.StatusNotFound || status == http.StatusGone:
		return false, model.ProbeCauseNotFound
	case status >= 400 && status < 500:
		return false, model.ProbeCauseClientError
	default:
		return false, model.ProbeCauseServerError
	}
}

// probeErrCause names why a probe got no answer. The error's own text is
// never kept: it can hold an address.
func probeErrCause(err error) string {
	var dnsErr *net.DNSError
	var recErr tls.RecordHeaderError
	var certErr *tls.CertificateVerificationError
	var alert tls.AlertError
	var unknownCA x509.UnknownAuthorityError
	var hostErr x509.HostnameError
	var invalid x509.CertificateInvalidError
	var netErr net.Error
	switch {
	case errors.As(err, &dnsErr):
		return model.ProbeCauseDNS
	case errors.As(err, &recErr), errors.As(err, &certErr), errors.As(err, &alert),
		errors.As(err, &unknownCA), errors.As(err, &hostErr), errors.As(err, &invalid):
		return model.ProbeCauseTLS
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &netErr) && netErr.Timeout():
		return model.ProbeCauseTimeout
	default:
		return model.ProbeCauseRefused
	}
}

// healthOf is app a's health for an answer, from its probe row (had false:
// none).
func (g *Gateway) healthOf(a App, row store.ProbeRow, had bool) *AppHealth {
	if _, _, ok := g.probeable(a); !ok {
		return &AppHealth{State: model.HealthUnknown}
	}
	h := &AppHealth{State: model.HealthUnknown}
	if had {
		at := row.Last.At
		h.CheckedAt, h.Status, h.MS = &at, row.Last.Status, row.Last.MS
		if !row.Last.OK {
			h.Cause = row.Last.Cause
		}
	}
	if !had || row.State == model.HealthUnknown || (row.State != model.HealthUp && row.State != model.HealthDown) {
		until := g.probeQuietUntil(a)
		h.UnknownUntil = &until
		return h
	}
	since := row.Since
	h.State, h.Since = row.State, &since
	if h.State == model.HealthDown && h.Cause == "" {
		h.Cause = row.IncidentCause
	}
	return h
}

// fillHealthAll sets Health on every app of a read.
func (g *Gateway) fillHealthAll(apps []App) {
	rows, err := g.store.ProbeRows()
	if err != nil {
		rows = nil
	}
	for i := range apps {
		row, had := rows[apps[i].ID]
		apps[i].Health = g.healthOf(apps[i], row, had)
	}
}

// fillHealthOne sets Health on one app of a read.
func (g *Gateway) fillHealthOne(a *App) {
	row, had, err := g.store.ProbeRowOf(a.ID)
	if err != nil {
		had = false
	}
	a.Health = g.healthOf(*a, row, had)
}

// AppHealthOf reads one app's health (GET /api/apps/{id}/health).
func (g *Gateway) AppHealthOf(ctx context.Context, id string) (AppHealth, error) {
	a, err := g.GetApp(ctx, id)
	if err != nil {
		return AppHealth{}, err
	}
	return *a.Health, nil
}

// Incidents reads the incidents, newest first (at most
// model.ProbeIncidentsMax): of the app with id appID when it is not "",
// only open ones with openOnly.
func (g *Gateway) Incidents(ctx context.Context, appID string, openOnly bool) ([]Incident, error) {
	if appID != "" && !appIDRe.MatchString(appID) {
		return nil, refuse(http.StatusBadRequest, "app must be an app's id")
	}
	out, err := g.store.ListIncidents(appID, openOnly, model.ProbeIncidentsMax)
	if err != nil {
		return nil, errors.New("the incidents could not be read")
	}
	return out, nil
}

// pruneIncidents removes incidents that ended more than
// model.ProbeIncidentKeepDays ago (Prune calls it).
func (g *Gateway) pruneIncidents(now time.Time) error {
	_, err := g.store.DeleteIncidentsEndedBefore(now.Add(-model.ProbeIncidentKeepDays * 24 * time.Hour))
	return err
}

func (g *Gateway) apiAppHealth(w http.ResponseWriter, r *http.Request) {
	out, err := g.AppHealthOf(r.Context(), r.PathValue("id"))
	if err != nil {
		writeQueueError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (g *Gateway) apiIncidents(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	open := false
	switch q.Get("open") {
	case "", "false", "0":
	case "true", "1":
		open = true
	default:
		writeError(w, http.StatusBadRequest, "open must be true or false")
		return
	}
	out, err := g.Incidents(r.Context(), q.Get("app"), open)
	if err != nil {
		writeQueueError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// mcpIncidents is apps.incidents: an app's (by name) or every app's
// incidents, only open ones with open_only.
func (g *Gateway) mcpIncidents(_ HandlerContext, args json.RawMessage) (json.RawMessage, error) {
	var in struct {
		App      string `json:"app"`
		OpenOnly bool   `json:"open_only"`
	}
	if err := strictJSON(args, &in); err != nil {
		return nil, errors.New("the arguments must be app and open_only")
	}
	ctx := context.Background()
	id := ""
	if in.App != "" {
		a, err := g.AppByName(ctx, in.App)
		if err != nil {
			return nil, err
		}
		id = a.ID
	}
	out, err := g.Incidents(ctx, id, in.OpenOnly)
	if err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{"incidents": out})
}
