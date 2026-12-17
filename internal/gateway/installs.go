package gateway

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	bundlesfs "github.com/hatch-work/hatchyard/bundles"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
	"github.com/hatch-work/hatchyard/internal/obs"
)

// The install queue: requests to add, upgrade or remove a bundle are stored
// here and handed to the installer agent on the box. The gateway never runs
// them; it has no power over the cluster.
const (
	// InstallLease is how long a handed-out request stays with the agent
	// without a heartbeat before it goes back to pending.
	InstallLease = 5 * time.Minute
	// MaxInstallWait is the longest a GET /api/installs/next may wait.
	MaxInstallWait = 60 * time.Second

	maxRequestedBy  = 200
	maxProgress     = 500
	maxMessage      = 4096
	maxSetEntries   = 100
	maxSetKey       = 200
	maxSetValue     = 4096
	maxInstallsList = 100
)

// queueError is a refusal with the HTTP status that goes with it, and a
// reason code for the refusals a caller tells apart (ReasonNoRoom).
type queueError struct {
	status int
	msg    string
	reason string
	// usedBy names the apps that use the one refused, sent as the
	// answer's "used_by" (ReasonBlockInUse).
	usedBy []string
}

func (e *queueError) Error() string { return e.msg }

func refuse(status int, format string, args ...any) error {
	return &queueError{status: status, msg: fmt.Sprintf(format, args...)}
}

// refuseFor is refuse with a reason code, sent as the answer's "reason".
func refuseFor(reason string, status int, format string, args ...any) error {
	return &queueError{status: status, msg: fmt.Sprintf(format, args...), reason: reason}
}

// RefusalReason is the reason code of a gateway refusal (ReasonNoRoom,
// ReasonAppLimit), or "".
func RefusalReason(err error) string {
	var qe *queueError
	if errors.As(err, &qe) {
		return qe.reason
	}
	return ""
}

// catalogNames lists the bundles in the binary's embedded catalog: every
// folder with a hatchyard.yaml. It reads the root bundles package directly,
// not internal/bundles, which imports the gateway client and would make a
// cycle.
func catalogNames(fsys fs.FS) map[string]bool {
	names := map[string]bool{}
	dirs, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return names
	}
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		if _, err := fs.Stat(fsys, path.Join(d.Name(), "hatchyard.yaml")); err == nil {
			names[d.Name()] = true
		}
	}
	return names
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic("crypto/rand failed: " + err.Error())
	}
	return hex.EncodeToString(b)
}

// initInstalls loads (or makes, at first start) the install id and the catalog.
func (g *Gateway) initInstalls() error {
	id, err := g.store.InstallID(randomHex(16))
	if err != nil {
		return fmt.Errorf("read the install id: %w", err)
	}
	g.installID = id
	g.catalog = catalogNames(bundlesfs.FS)
	g.installWake = make(chan struct{})
	return nil
}

// now is the gateway's clock; tests replace it through Options.Now.
func (g *Gateway) now() time.Time {
	if g.opts.Now != nil {
		return g.opts.Now()
	}
	return time.Now()
}

// InstallID is this install's id: random, made at first start, never changed.
func (g *Gateway) InstallID() string { return g.installID }

// wakeWaiters tells every waiting next call that a request was queued.
func (g *Gateway) wakeWaiters() {
	g.wakeMu.Lock()
	close(g.installWake)
	g.installWake = make(chan struct{})
	g.wakeMu.Unlock()
}

func (g *Gateway) wakeChan() <-chan struct{} {
	g.wakeMu.Lock()
	defer g.wakeMu.Unlock()
	return g.installWake
}

// auditInstall writes the queue's audit row. It names the request, bundle,
// action and state, never the set values.
func (g *Gateway) auditInstall(ctx context.Context, keyName, tool string, r InstallRequest, extra string) {
	summary := fmt.Sprintf(`{"id":%q,"bundle":%q,"action":%q,"state":%q%s}`, r.ID, r.Bundle, r.Action, r.State, extra)
	switch r.Kind {
	case "recipe":
		if r.RecipeSHA256 != "" {
			extra = fmt.Sprintf(`,"recipe_sha256":%q`, r.RecipeSHA256) + extra
		}
		summary = fmt.Sprintf(`{"id":%q,"kind":"recipe","app":%q,"recipe":%q,"action":%q,"state":%q%s}`, r.ID, r.App, r.Recipe, r.Action, r.State, extra)
	case "template":
		tmpl := ""
		if r.Template != nil {
			tmpl = r.Template.Template
		}
		summary = fmt.Sprintf(`{"id":%q,"kind":"template","app":%q,"template":%q,"action":%q,"state":%q%s}`, r.ID, r.App, tmpl, r.Action, r.State, extra)
	}
	switch r.Kind {
	case "backup":
		summary = fmt.Sprintf(`{"id":%q,"kind":"backup","action":%q,"item":%q,"snapshot":%q,"state":%q%s}`, r.ID, r.Action, r.Set["item"], r.Set["snapshot"], r.State, extra)
	case "upgrade":
		summary = fmt.Sprintf(`{"id":%q,"kind":"upgrade","action":%q,"version":%q,"state":%q%s}`, r.ID, r.Action, r.Set[UpgradeVersionKey], r.State, extra)
	case "park":
		summary = fmt.Sprintf(`{"id":%q,"kind":"park","action":%q,"report_host":%q,"state":%q%s}`, r.ID, r.Action, reportHost(r.Set[ParkReportURLKey]), r.State, extra)
	case "policy":
		summary = fmt.Sprintf(`{"id":%q,"kind":"policy","action":%q,"retain_days":%q,"visible_days":%q,"max_size":%q,"cookie_zone":%q,"hold":%q,"state":%q%s}`, r.ID, r.Action, r.Set[PolicyRetainDays], r.Set[PolicyVisibleDays], r.Set[PolicyMaxSize], r.Set[PolicyCookieZone], r.Set[PolicyHold], r.State, extra)
	}
	_ = g.Record(ctx, Call{KeyName: keyName, Tool: tool, ArgsSummary: summary, Status: StatusOK})
}

func (g *Gateway) withInstallID(r InstallRequest) InstallRequest {
	r.InstallID = g.installID
	if r.Kind == "" {
		r.Kind = "bundle"
	}
	if r.Set == nil {
		r.Set = map[string]string{}
	}
	if r.Kind == "upgrade" {
		r.Version = r.Set[UpgradeVersionKey]
	}
	if r.Kind == "park" {
		r.ReportURL = r.Set[ParkReportURLKey]
	}
	return r
}

// QueueInstall validates and stores a request as pending.
func (g *Gateway) QueueInstall(ctx context.Context, keyName string, in InstallInput) (InstallRequest, error) {
	return g.queueInstall(ctx, keyName, in, nil)
}

// queueInstall is QueueInstall. to, set only by UpgradeApp, is the newer
// revision a recipe upgrade request moves the app to.
func (g *Gateway) queueInstall(ctx context.Context, keyName string, in InstallInput, to *AppRevision) (InstallRequest, error) {
	if to != nil && (in.Kind != "recipe" || in.Action != "upgrade") {
		return InstallRequest{}, errors.New("only a recipe upgrade request moves an app to a newer revision")
	}
	if g.ipMode() && in.Action != "remove" {
		switch in.Kind {
		case "", "bundle":
			return InstallRequest{}, refuseIPMode("Adding a building block")
		case "recipe":
			return InstallRequest{}, refuseIPMode("Deploying an app")
		case "template":
			return InstallRequest{}, refuseIPMode("Deploying a template")
		}
	}
	if in.Kind == "backup" {
		if err := checkBackupRequest(in); err != nil {
			return InstallRequest{}, err
		}
		in.Bundle = BackupBundle
	}
	if in.Kind == "policy" {
		if err := g.checkPolicyRequest(in); err != nil {
			return InstallRequest{}, err
		}
		in.Bundle = PolicyBundle
		if _, ok := in.Set[PolicyHold]; ok {
			return g.applyHold(ctx, keyName, in)
		}
	}
	if in.Kind == "park" {
		if err := g.checkParkRequest(keyName, in); err != nil {
			return InstallRequest{}, err
		}
		in.Bundle = ParkBundle
		in.Set = map[string]string{ParkReportURLKey: in.ReportURL}
	} else if in.ReportURL != "" {
		return InstallRequest{}, refuse(http.StatusBadRequest, "report_url is only for park requests")
	}
	if in.Kind == "upgrade" {
		if err := g.checkUpgradeRequest(in); err != nil {
			return InstallRequest{}, err
		}
		in.Bundle = UpgradeBundle
		in.Set = map[string]string{UpgradeVersionKey: in.Version}
	} else if in.Version != "" {
		return InstallRequest{}, refuse(http.StatusBadRequest, "version is only for upgrade requests")
	}
	switch in.Action {
	case "now", "restore":
		if in.Kind != "backup" {
			return InstallRequest{}, refuse(http.StatusBadRequest, "now and restore are only for backups")
		}
	case "add", "upgrade", "remove":
		if in.Kind == "backup" {
			return InstallRequest{}, refuse(http.StatusBadRequest, "a backup request's action is now or restore")
		}
		if in.Kind == "policy" {
			return InstallRequest{}, refuse(http.StatusBadRequest, "a policy request's action is set")
		}
		if in.Kind == "upgrade" {
			return InstallRequest{}, refuse(http.StatusBadRequest, "an upgrade request's action is run")
		}
	case UpgradeAction:
		if in.Kind != "upgrade" && in.Kind != "park" {
			return InstallRequest{}, refuse(http.StatusBadRequest, "run is only for upgrade and park requests")
		}
	case PolicyAction:
		if in.Kind != "policy" {
			return InstallRequest{}, refuse(http.StatusBadRequest, "set is only for policy requests")
		}
	case RoutesAction:
		// An app's routes applied again, nothing else (network_routes.go).
		if in.Kind != "recipe" && in.Kind != "template" {
			return InstallRequest{}, refuse(http.StatusBadRequest, "routes is only for apps")
		}
	case "publish":
		// Publishing an app whose setup was done by hand: recipe requests only.
		if in.Kind != "recipe" {
			return InstallRequest{}, refuse(http.StatusBadRequest, "publish is only for apps")
		}
	default:
		return InstallRequest{}, refuse(http.StatusBadRequest, "action must be add, upgrade, remove, publish or routes; now or restore for a backup; set for a policy request; run for an upgrade of Hatchyard or a park")
	}
	// One at a time with a stop (appctl.go): the app's state read by
	// queueRecipe and the request stored below are one step.
	g.ctlMu.Lock()
	defer g.ctlMu.Unlock()
	// A park stops every app and puts the server away: a request queued
	// behind it would only run once the server is brought back. A second
	// park gets the queue's own answer below.
	if err := g.refuseWhileParking(in.Kind); err != nil {
		return InstallRequest{}, err
	}
	if holdBlocks(in) {
		if err := g.refuseHeld(); err != nil {
			return InstallRequest{}, err
		}
	}
	var recipeReq InstallRequest
	switch in.Kind {
	case "", "bundle":
		if in.App != "" {
			return InstallRequest{}, refuse(http.StatusBadRequest, "a building block request names a building block, not an app")
		}
		if !g.catalog[in.Bundle] {
			return InstallRequest{}, refuse(http.StatusBadRequest, "there is no tool named %s in this gateway's catalog", in.Bundle)
		}
	case "recipe":
		if in.Template != nil {
			return InstallRequest{}, refuse(http.StatusBadRequest, "a recipe request carries no template work")
		}
		if err := g.queueRecipe(keyName, in, to, &recipeReq); err != nil {
			return InstallRequest{}, err
		}
	case "template":
		if err := g.queueTemplate(in, &recipeReq); err != nil {
			return InstallRequest{}, err
		}
	case "backup", "policy", "upgrade", "park":
		recipeReq.Kind = in.Kind
	default:
		return InstallRequest{}, refuse(http.StatusBadRequest, "kind must be bundle, recipe, template, backup, policy, upgrade or park")
	}
	if in.Kind != "template" && in.Template != nil {
		return InstallRequest{}, refuse(http.StatusBadRequest, "only a template request carries template work")
	}
	if in.Purge && in.Action != "remove" {
		return InstallRequest{}, refuse(http.StatusBadRequest, "purge is only allowed with remove")
	}
	if utf8.RuneCountInString(in.RequestedBy) > maxRequestedBy {
		return InstallRequest{}, refuse(http.StatusBadRequest, "requested_by must be at most %d characters", maxRequestedBy)
	}
	if len(in.Set) > maxSetEntries {
		return InstallRequest{}, refuse(http.StatusBadRequest, "set may hold at most %d values", maxSetEntries)
	}
	for k, v := range in.Set {
		if k == "" || len(k) > maxSetKey || len(v) > maxSetValue {
			return InstallRequest{}, refuse(http.StatusBadRequest, "each set key must be 1 to %d bytes and each value at most %d bytes", maxSetKey, maxSetValue)
		}
	}
	at := g.now().UTC()
	r := InstallRequest{
		ID: randomHex(16), Nonce: randomHex(16), Kind: "bundle",
		Action: in.Action, Bundle: in.Bundle, Set: in.Set, Purge: in.Purge,
		RequestedBy: scrubText(in.RequestedBy, maxRequestedBy), KeyName: keyName,
		State: "pending", CreatedAt: at, UpdatedAt: at, TraceID: obs.TraceID(ctx), RequestID: obs.RequestID(ctx),
	}
	if recipeReq.Kind == "recipe" || recipeReq.Kind == "template" {
		r.Kind, r.App, r.Recipe, r.Template = recipeReq.Kind, recipeReq.App, recipeReq.Recipe, recipeReq.Template
	}
	if to != nil {
		name, _, _ := strings.Cut(r.Recipe, "@")
		r.Recipe, r.RecipeSHA256 = name+"@"+to.Version, to.SHA256
	}
	if recipeReq.Kind == "backup" || recipeReq.Kind == "policy" || recipeReq.Kind == "upgrade" || recipeReq.Kind == "park" {
		r.Kind = recipeReq.Kind
	}
	// An app request an AI asks for through a tool that changes what runs
	// waits for its change (H8): held, never handed to the installer until
	// the change goes live.
	hold, holding := installHoldOf(ctx)
	holding = holding && g.callerHeld(ctx) && (r.Kind == "recipe" || r.Kind == "template") && r.App != ""
	if holding {
		r.State = model.InstallHeld
	}
	if err := g.store.InsertInstallRequest(r); err != nil {
		if errors.Is(err, store.ErrOpenRequest) {
			what := in.Bundle
			switch r.Kind {
			case "backup":
				what = "backups"
			case "policy":
				what = "the policy"
			case "upgrade":
				return InstallRequest{}, refuse(http.StatusConflict, "an upgrade of Hatchyard on this server is already waiting or running; wait until it has finished, then send another")
			case "park":
				return InstallRequest{}, refuse(http.StatusConflict, "a park of this server is already waiting or running; wait for its report")
			case "bundle":
			default:
				return InstallRequest{}, g.appBusyRefusal(r.App)
			}
			return InstallRequest{}, refuse(http.StatusConflict, "a request for %s is already waiting or running", what)
		}
		return InstallRequest{}, fmt.Errorf("the request could not be stored: %w", err)
	}
	if holding {
		ch, err := g.holdForChange(ctx, r, hold)
		if err != nil {
			_, _ = g.store.EndHeldRequest(r.ID, "Its change could not be opened.", g.now())
			return InstallRequest{}, err
		}
		r.ChangeID = ch.Number
	} else {
		// Accepted: a template removal now removes the install's ArgoCD
		// applications before an agent is handed it.
		g.clearRemoval(ctx, r)
	}
	g.auditInstall(ctx, keyName, "installs.create", r, fmt.Sprintf(`,"requested_by":%q`, r.RequestedBy))
	if (r.Kind == "recipe" || r.Kind == "template") && r.App != "" && r.Action != RoutesAction {
		// A deploy renders the app again, perhaps while the private
		// network's block can't be read: its routes are applied again
		// after it (network_routes.go).
		g.routesStale(r.App)
	}
	if r.Kind == "recipe" && r.Action != RoutesAction {
		// Publishing (or any other change to the app) ends its setup page.
		g.EndSetupSessions(ctx, r.App, "a "+r.Action+" request was queued")
	}
	g.wakeWaiters()
	return g.withInstallID(r), nil
}

// requestActionWords say what the installer does for each action of an
// app's request.
var requestActionWords = map[string]string{
	"add":        "installing",
	"upgrade":    "deploying",
	"remove":     "removing",
	"publish":    "publishing",
	RoutesAction: "applying the routes of",
}

// appBusyRefusal refuses a second request for app id while one is
// already waiting for the installer or running: which, since when, and
// what to do. A request held for its change blocks nothing, so is never
// the one named here.
func (g *Gateway) appBusyRefusal(id string) error {
	name := id
	if a, _, err := g.store.GetApp(id); err == nil {
		name = a.Name
	}
	open, err := g.store.OpenInstallRequests()
	if err == nil {
		for _, q := range open {
			if q.App != id {
				continue
			}
			doing := requestActionWords[q.Action]
			if doing == "" {
				doing = "working on"
			}
			if q.State == "running" {
				at := q.StartedAt
				if at.IsZero() {
					at = q.CreatedAt
				}
				return refuseFor(ReasonBusy, http.StatusConflict, "The installer is %s %s now (started %s); a request for it is already waiting or running. Wait for it to finish, which apps.get shows, then try again.", doing, name, model.ChangeTimeWords(at))
			}
			return refuseFor(ReasonBusy, http.StatusConflict, "A request for %s is already waiting or running: the installer starts %s it shortly (asked %s). Wait for it to finish, which apps.get shows, then try again.", name, doing, model.ChangeTimeWords(q.CreatedAt))
		}
	}
	return refuseFor(ReasonBusy, http.StatusConflict, "A request for %s is already waiting or running. Wait for it to finish, which apps.get shows, then try again.", name)
}

// NextInstall hands out the oldest pending request under a lease, waiting up
// to wait for one. False means nothing came in time.
func (g *Gateway) NextInstall(ctx context.Context, keyName string, wait time.Duration) (InstallRequest, bool, error) {
	poll := g.opts.InstallPollInterval
	if poll <= 0 {
		poll = time.Second
	}
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	for {
		wake := g.wakeChan()
		now := g.now().UTC()
		r, expired, err := g.store.NextInstallRequest(now, now.Add(InstallLease))
		for _, e := range expired {
			g.auditInstall(ctx, keyName, "installs.expire", e, "")
		}
		switch {
		case err == nil:
			g.auditInstall(ctx, keyName, "installs.next", r, "")
			return g.withInstallID(r), true, nil
		case !errors.Is(err, store.ErrNotFound):
			return InstallRequest{}, false, fmt.Errorf("the queue could not be read: %w", err)
		}
		select {
		case <-wake:
		case <-ticker.C:
		case <-deadline.C:
			return InstallRequest{}, false, nil
		case <-ctx.Done():
			return InstallRequest{}, false, nil
		}
	}
}

// capText scrubs secret-looking tokens and cuts the text to max bytes on a
// character boundary.
func capText(s string, max int) string {
	s = tokenWord.ReplaceAllString(s, "[redacted]")
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// capBlocks is an upgrade's building block outcomes as a request keeps
// them: at most MaxBlockUpgrades, each text cut short and scrubbed of
// anything that looks like a token.
func capBlocks(in []BlockUpgrade) []BlockUpgrade {
	out := make([]BlockUpgrade, 0, min(len(in), model.MaxBlockUpgrades))
	for _, b := range in[:min(len(in), model.MaxBlockUpgrades)] {
		state := b.State
		if state != "upgraded" {
			state = "failed"
		}
		out = append(out, BlockUpgrade{Bundle: capText(b.Bundle, 64), From: capText(b.From, 64), To: capText(b.To, 64),
			State: state, Message: capText(b.Message, 1000)})
	}
	return out
}

// ReportInstall records the agent's word on a request it holds: running is a
// heartbeat that extends the lease; done and failed are final.
func (g *Gateway) ReportInstall(ctx context.Context, keyName, id string, u InstallUpdate) (InstallRequest, error) {
	switch u.State {
	case "running", "done", "failed":
	default:
		return InstallRequest{}, refuse(http.StatusBadRequest, "state must be running, done or failed")
	}
	now := g.now().UTC()
	r, err := g.store.UpdateInstallRequest(id, func(r *InstallRequest) error {
		switch r.State {
		case "done", "failed":
			return refuse(http.StatusConflict, "request %s already finished as %s", r.ID, r.State)
		case "pending":
			return refuse(http.StatusConflict, "request %s is waiting to be handed out, not running", r.ID)
		}
		r.UpdatedAt = now
		if u.Progress != "" {
			r.Progress = capText(u.Progress, maxProgress)
		}
		if u.Message != "" {
			r.Message = capText(u.Message, maxMessage)
		}
		if u.State != "running" && r.Kind == "upgrade" && len(u.Blocks) > 0 {
			r.Blocks = capBlocks(u.Blocks)
		}
		if u.State == "running" {
			r.Heartbeats++
			r.HeartbeatAt = now
			r.LeaseUntil = now.Add(InstallLease)
			return nil
		}
		r.State = u.State
		r.LeaseUntil = time.Time{}
		r.FinishedAt = now
		return nil
	})
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return InstallRequest{}, refuse(http.StatusNotFound, "there is no install request %s", id)
		}
		var qe *queueError
		if errors.As(err, &qe) {
			return InstallRequest{}, err
		}
		return InstallRequest{}, fmt.Errorf("the request could not be updated: %w", err)
	}
	if u.State != "running" && r.Kind == "recipe" && r.RecipeSHA256 != "" {
		g.finishUpgrade(ctx, keyName, r.App, r.RecipeSHA256, u.State == "done", u.Message)
	}
	if u.State != "running" && r.Kind == "bundle" && r.Bundle != "" {
		// A building block applied again: its personal sign-in moves on.
		g.bundleSigninReported(ctx, r.Bundle, u.State)
	}
	if u.State == "failed" {
		g.logInstallFailure(ctx, r)
		if r.Action == RoutesAction {
			g.routesStale(r.App)
		}
	}
	switch {
	case u.State != "running":
		g.auditInstall(ctx, keyName, "installs.finish", r, "")
	case r.Heartbeats == 1 || r.Heartbeats%10 == 0:
		g.auditInstall(ctx, keyName, "installs.heartbeat", r, fmt.Sprintf(`,"heartbeat":%d`, r.Heartbeats))
	}
	return g.withInstallID(r), nil
}

// InstallKind names the work of an install request in a log line: deploy,
// upgrade, publish or remove for an app or a template install; backup or
// restore; policy; hatchyard_upgrade for an upgrade of Hatchyard itself;
// park;
// building_block_add (and _upgrade, _remove) for a building block.
func InstallKind(r InstallRequest) string {
	switch r.Kind {
	case "recipe", "template":
		switch r.Action {
		case "add":
			return "deploy"
		case RoutesAction:
			return RoutesAction
		}
		return r.Action
	case "backup":
		if r.Action == "restore" {
			return "restore"
		}
		return "backup"
	case "policy":
		return "policy"
	case "upgrade":
		return "hatchyard_upgrade"
	case "park":
		return "park"
	}
	return "building_block_" + r.Action
}

// maxLoggedMessage is how much of a failed request's message its log line
// carries: the end, where the reason is.
const maxLoggedMessage = 1000

// logInstallFailure writes one Error line for a request the agent reported
// failed: the kind of work, the app (id, name, recipe) or building block,
// the request, the install and the agent's message, already scrubbed when
// it was stored. The line carries the request ID of the agent's report,
// which is the one of the request that queued it when the agent passes it
// on.
func (g *Gateway) logInstallFailure(ctx context.Context, r InstallRequest) {
	msg := r.Message
	if len(msg) > maxLoggedMessage {
		msg = msg[len(msg)-maxLoggedMessage:]
		for len(msg) > 0 && !utf8.RuneStart(msg[0]) {
			msg = msg[1:]
		}
	}
	attrs := []any{"kind", InstallKind(r), "install_request", r.ID, "install", g.installID, "err", msg}
	switch r.Kind {
	case "recipe", "template":
		attrs = append(attrs, "app", r.App)
		if a, _, err := g.store.GetApp(r.App); err == nil {
			attrs = append(attrs, "app_name", a.Name)
		}
		recipe := r.Recipe
		if r.Template != nil {
			recipe = r.Template.Template
		}
		attrs = append(attrs, "recipe", recipe)
	case "backup":
		attrs = append(attrs, "item", r.Set["item"])
	case "upgrade":
		attrs = append(attrs, "version", r.Set[UpgradeVersionKey])
	case "park":
		attrs = append(attrs, "report_host", reportHost(r.Set[ParkReportURLKey]))
	case "policy":
		attrs = append(attrs, "retain_days", r.Set[PolicyRetainDays], "visible_days", r.Set[PolicyVisibleDays], "max_size", r.Set[PolicyMaxSize], "cookie_zone", r.Set[PolicyCookieZone])
	default:
		attrs = append(attrs, "building_block", r.Bundle)
	}
	if r.RequestID != "" && r.RequestID != obs.RequestID(ctx) {
		attrs = append(attrs, "queued_by_request", r.RequestID)
	}
	slog.Default().ErrorContext(ctx, "an install request failed", attrs...)
}

// ListInstalls returns the newest requests first.
func (g *Gateway) ListInstalls(ctx context.Context, limit int) ([]InstallRequest, error) {
	rs, err := g.store.ListInstallRequests(limit)
	if err != nil {
		return nil, err
	}
	out := make([]InstallRequest, 0, len(rs))
	for _, r := range rs {
		out = append(out, g.withInstallID(r))
	}
	return out, nil
}

// --- HTTP ---

func writeQueueError(w http.ResponseWriter, err error) {
	var qe *queueError
	if errors.As(err, &qe) {
		if qe.usedBy != nil {
			writeJSON(w, qe.status, map[string]any{"error": qe.msg, "reason": qe.reason, "used_by": qe.usedBy})
			return
		}
		if qe.reason != "" {
			writeJSON(w, qe.status, map[string]string{"error": qe.msg, "reason": qe.reason})
			return
		}
		writeError(w, qe.status, qe.msg)
		return
	}
	writeError(w, http.StatusInternalServerError, "the install queue could not be used right now")
}

// InstallInfo is GET /api/install: the stack's id and the policy
// settings the console shows or works within.
type InstallInfo struct {
	ID string `json:"id"`
	// MaxSize is the biggest size an app may be given here, for the
	// console to offer no bigger one.
	MaxSize string `json:"max_size"`
	// RetainDays is how many days of tool call records the gateway
	// keeps; VisibleDays how many of them it shows.
	RetainDays  int `json:"retain_days"`
	VisibleDays int `json:"visible_days"`
	// CookieZone is the cookie zone in force: the shared parent domain
	// whose cookies Traefik drops, or "" when the cookie filter is off.
	CookieZone string `json:"cookie_zone"`
	// Hold is the workspace hold in force (hold.go): unpaid or ended, or
	// "" when there is none.
	Hold string `json:"hold"`
	// Version is the Hatchyard release the gateway runs, such as v0.3.12,
	// or dev for a local build.
	Version string `json:"version"`
	// Runtime is where the apps run: kubernetes or docker. A gateway from
	// before the field sends none, which means kubernetes.
	Runtime string `json:"runtime"`
	// Domain is the server's own domain (HATCHYARD_DOMAIN): apps' hosts
	// are planned and claimed under it. A gateway from before the field,
	// or one in IP mode, sends none.
	Domain string `json:"domain,omitempty"`
}

// Where apps run (Options.Runtime, InstallInfo.Runtime).
const (
	RuntimeKubernetes = "kubernetes"
	RuntimeDocker     = "docker"
)

// runtime is where the apps run; kubernetes when none was given.
func (g *Gateway) runtime() string {
	if g.opts.Runtime == RuntimeDocker {
		return RuntimeDocker
	}
	return RuntimeKubernetes
}

// version is the release the gateway runs; dev when none was given.
func (g *Gateway) version() string {
	if g.opts.Version == "" {
		return "dev"
	}
	return g.opts.Version
}

func (g *Gateway) apiInstallID(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, InstallInfo{ID: g.installID, MaxSize: g.MaxSize(), RetainDays: g.RetainDays(), VisibleDays: g.VisibleDays(), CookieZone: g.opts.CookieZone, Hold: g.Hold(), Version: g.version(), Runtime: g.runtime(), Domain: g.opts.Domain})
}

func (g *Gateway) apiQueueInstall(w http.ResponseWriter, r *http.Request) {
	key, _ := keyFrom(r.Context())
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "the request body could not be read: "+err.Error())
		return
	}
	var in InstallInput
	if err := json.Unmarshal(body, &in); err != nil {
		writeError(w, http.StatusBadRequest, "the request body is not valid JSON: "+err.Error())
		return
	}
	if in.Kind == "policy" {
		if err := strictPolicyBody(body); err != nil {
			writeQueueError(w, err)
			return
		}
	}
	if in.Kind == "upgrade" {
		if err := strictUpgradeBody(body); err != nil {
			writeQueueError(w, err)
			return
		}
	}
	if in.Kind == "park" {
		if err := strictParkBody(body); err != nil {
			writeQueueError(w, err)
			return
		}
	}
	req, err := g.QueueInstall(r.Context(), key.Name, in)
	if err != nil {
		writeQueueError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, req)
}

// parseWait reads ?wait= as a duration ("30s") or whole seconds ("30").
func parseWait(s string) (time.Duration, error) {
	if s == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		n, nerr := strconv.Atoi(s)
		if nerr != nil {
			return 0, refuse(http.StatusBadRequest, "wait must be a duration like 30s")
		}
		// Checked before multiplying: a huge n would overflow and wrap
		// round into range (18446744074 seconds became 0.29 s).
		if n < 0 || n > int(MaxInstallWait/time.Second) {
			return 0, refuse(http.StatusBadRequest, "wait must be between 0s and 60s")
		}
		d = time.Duration(n) * time.Second
	}
	if d < 0 || d > MaxInstallWait {
		return 0, refuse(http.StatusBadRequest, "wait must be between 0s and 60s")
	}
	return d, nil
}

func (g *Gateway) apiNextInstall(w http.ResponseWriter, r *http.Request) {
	key, _ := keyFrom(r.Context())
	wait, err := parseWait(r.URL.Query().Get("wait"))
	if err != nil {
		writeQueueError(w, err)
		return
	}
	req, ok, err := g.NextInstall(r.Context(), key.Name, wait)
	if err != nil {
		writeQueueError(w, err)
		return
	}
	if !ok {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	writeJSON(w, http.StatusOK, req)
}

func (g *Gateway) apiReportInstall(w http.ResponseWriter, r *http.Request) {
	key, _ := keyFrom(r.Context())
	var u InstallUpdate
	if !readJSON(w, r, &u) {
		return
	}
	req, err := g.ReportInstall(r.Context(), key.Name, r.PathValue("id"), u)
	if err != nil {
		writeQueueError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, req)
}

func (g *Gateway) apiListInstalls(w http.ResponseWriter, r *http.Request) {
	limit := maxInstallsList
	if s := r.URL.Query().Get("limit"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 || n > maxInstallsList {
			writeError(w, http.StatusBadRequest, "limit must be a whole number from 1 to 100")
			return
		}
		limit = n
	}
	list, err := g.ListInstalls(r.Context(), limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "the install requests could not be read")
		return
	}
	writeJSON(w, http.StatusOK, list)
}
