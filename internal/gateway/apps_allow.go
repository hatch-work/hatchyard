package gateway

// Who can reach an app: anyone, or only the networks a team admin lists
// (model/allow.go decides; this file saves, deploys and records it).
//
// A change is saved on the app's record, then the app is deployed again as
// it is, so the engine puts the list on every one of its addresses. If that
// deploy cannot be queued, the record goes back to what it was and the
// change is refused: a list is never saved without being on its way to the
// server. A stopped app takes it when it is started; an app not yet
// installed when it is installed. Every change is recorded in the app's
// history (apps.allow_from), with the list before and after.
//
// The console's key (operator) may change it through PATCH
// /api/apps/{id}; the console lets only team admins. An AI may read it
// with apps:read and change it only with apps:admin, which only team
// admins' keys and tokens carry (apps_mcp.go).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"slices"
	"strings"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
	"github.com/hatch-work/hatchyard/internal/subnets"
)

// Aliases for the allowlist's model.
type AllowEntry = model.AllowEntry

// Who can reach an app (model.App.AllowMode).
const (
	AllowAnyone   = model.AllowAnyone
	AllowNetworks = model.AllowNetworks
	AllowTunnel   = model.AllowTunnel
)

// templateWorkLookback is how many of the newest requests are searched for
// a template install's last plan, to run it again.
const templateWorkLookback = 500

// When a change to who can reach an app applies (AppAllowResult.Applies).
const (
	// AllowAppliesNow: the app is being deployed again with it.
	AllowAppliesNow = "now"
	// AllowAppliesOnInstall: the app is not installed yet; its install
	// applies it.
	AllowAppliesOnInstall = "on_install"
	// AllowUnchanged: the list was already so; nothing was done.
	AllowUnchanged = "unchanged"
)

// Refusals of a change to who can reach an app.
const (
	allowStoppedText = "Start the app first, then change who can reach it."
	allowNoPlanText  = "This app can't be updated right now. Try again after its current setup finishes, or set it up again."
	allowIPModeText  = "Who can reach an app can't be set on a server without a domain: every visitor arrives through your own proxy, so limit them there."
	// allowTunnelDockerText: the Docker edition has no private network.
	allowTunnelDockerText = "Only through your network needs a Hatchyard server: this server runs apps with Docker, which has no private network. Choose Only these networks instead."
	// allowTunnelHostsText: a private app uses its Hatchyard name only
	// (design §10 "Other").
	allowTunnelHostsText = "Only through your network works with the app's Hatchyard name only, for now: remove the app's own domains first, then choose it again."
)

// AppAllowResult is a change to who can reach an app: the app as saved,
// when the change applies (AllowApplies*), and that in a sentence.
type AppAllowResult struct {
	App     App    `json:"app"`
	Applies string `json:"applies"`
	Note    string `json:"note"`
}

// allowPlan is a checked change to who can reach an app, not yet made.
type allowPlan struct {
	cur       App
	mode      string
	from      []AllowEntry
	applies   string
	work      *TemplateWork // a template app's plan, run again
	keyName   string
	unchanged bool
}

// SetAppAllow sets who can reach the app: mode "anyone" (no list) or
// "networks" with the list (model.NormalizeAllow); with "networks" a nil
// list keeps the app's own, and only an empty one clears it. It saves the
// change and deploys the app again to apply it.
func (g *Gateway) SetAppAllow(ctx context.Context, keyName, id, mode string, from []AllowEntry) (AppAllowResult, error) {
	p, err := g.planAllow(ctx, keyName, id, mode, from)
	if err != nil {
		return AppAllowResult{}, err
	}
	ctx = accessHold(ctx, model.AllowTightens(p.cur.AllowMode, p.cur.AllowFrom, p.mode, p.from))
	return g.applyAllow(ctx, p)
}

// planAllow checks a change to who can reach app id without making it, so
// a request that changes more than this checks everything first. A change
// is refused unless it can be put on its way to the server now (or at the
// app's install): never saved to wait.
func (g *Gateway) planAllow(ctx context.Context, keyName, id, mode string, from []AllowEntry) (allowPlan, error) {
	if !appIDRe.MatchString(id) {
		return allowPlan{}, refuse(http.StatusNotFound, "there is no app %s", id)
	}
	cur, err := g.GetApp(ctx, id)
	if err != nil {
		return allowPlan{}, err
	}
	if from == nil && strings.EqualFold(strings.TrimSpace(mode), AllowNetworks) {
		from = slices.Clone(cur.AllowFrom)
	}
	if from == nil {
		from = []AllowEntry{}
	}
	mode, from, err = model.NormalizeAllow(mode, from)
	if err != nil {
		return allowPlan{}, refuse(http.StatusBadRequest, "%s", sentenceOf(err))
	}
	for _, e := range from {
		if s, ok := subnets.ServerSource(netip.MustParsePrefix(e.CIDR), g.serverSources); ok {
			return allowPlan{}, refuse(http.StatusBadRequest, "%s", sentenceOf(subnets.ServerSourceError(e.CIDR, s)))
		}
	}
	p := allowPlan{cur: cur, mode: mode, from: from, keyName: keyName, applies: AllowAppliesNow}
	switch {
	case g.ipMode():
		return allowPlan{}, refuse(http.StatusConflict, "%s", allowIPModeText)
	case mode == model.AllowTunnel && g.runtime() == RuntimeDocker:
		return allowPlan{}, refuse(http.StatusConflict, "%s", allowTunnelDockerText)
	case mode == model.AllowTunnel && len(cur.ExtraHosts) > 0:
		return allowPlan{}, refuse(http.StatusConflict, "%s", allowTunnelHostsText)
	case cur.State == "removing":
		return allowPlan{}, refuse(http.StatusConflict, "app %s is being removed", cur.Name)
	case cur.AllowMode == mode && slices.Equal(cur.AllowFrom, from):
		p.unchanged, p.applies = true, AllowUnchanged
	case cur.State == "stopped":
		// Its start deploys what was saved before the stop, not this
		// (sleep.go): refused rather than open to everyone meanwhile.
		return allowPlan{}, refuseFor(ReasonAppStopped, http.StatusConflict, "%s", allowStoppedText)
	case cur.State == "new", cur.State == "removed", cur.State == "failed" && !cur.Placed:
		p.applies = AllowAppliesOnInstall
	case cur.Template != "":
		if p.work = g.lastTemplateWork(cur.ID); p.work == nil {
			return allowPlan{}, refuse(http.StatusConflict, "%s", allowNoPlanText)
		}
	}
	return p, nil
}

// applyAllow makes a planned change: saves it, then deploys the app again.
// If the deploy cannot be queued the record goes back to what it was.
func (g *Gateway) applyAllow(ctx context.Context, p allowPlan) (AppAllowResult, error) {
	cur, mode, from, keyName := p.cur, p.mode, p.from, p.keyName
	if p.unchanged {
		return AppAllowResult{App: cur, Applies: AllowUnchanged, Note: "Nothing changed."}, nil
	}
	id := cur.ID
	wasMode, wasFrom := cur.AllowMode, cur.AllowFrom
	now := g.now().UTC()
	if _, err := g.store.UpdateApp(id, func(a *App) error {
		if a.State == "removing" {
			return refuse(http.StatusConflict, "app %s is being removed", a.Name)
		}
		if a.State == "stopped" {
			return refuseFor(ReasonAppStopped, http.StatusConflict, "%s", allowStoppedText)
		}
		// Checked again here: domains of its own may have been added
		// since the plan.
		if mode == model.AllowTunnel && len(a.ExtraHosts) > 0 {
			return refuse(http.StatusConflict, "%s", allowTunnelHostsText)
		}
		a.AllowMode, a.AllowFrom, a.UpdatedAt = mode, from, now
		return nil
	}); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return AppAllowResult{}, refuse(http.StatusNotFound, "there is no app %s", id)
		}
		return AppAllowResult{}, err
	}
	if err := g.deployAllow(ctx, p); err != nil {
		// Never saved without being on its way: put back what was.
		if _, rerr := g.store.UpdateApp(id, func(a *App) error {
			if a.AllowMode != mode || !slices.Equal(a.AllowFrom, from) {
				return errSleepSkip // changed again meanwhile
			}
			a.AllowMode, a.AllowFrom = wasMode, wasFrom
			return nil
		}); rerr != nil && !errors.Is(rerr, errSleepSkip) {
			return AppAllowResult{}, fmt.Errorf("the change could not be deployed (%v), and could not be undone: %w", err, rerr)
		}
		g.audit(ctx, keyName, "apps.allow_from", allowSummary(cur, mode, from, wasMode, wasFrom), StatusRefused, err.Error())
		return AppAllowResult{}, err
	}
	g.audit(ctx, keyName, "apps.allow_from", allowSummary(cur, mode, from, wasMode, wasFrom), StatusOK, "")
	// The door checks the network itself on its own routes.
	g.invalidateDoorTable()
	if g.sleepOn() {
		// The waker checks the list itself for a sleeping app (waker.go).
		g.refreshWakerTable()
	}
	out, err := g.GetApp(ctx, id)
	if err != nil {
		return AppAllowResult{}, err
	}
	note := "Saved. It applies in about a minute, once the app is deployed again."
	if p.applies == AllowAppliesOnInstall {
		note = "Saved. It applies when the app is installed."
	}
	return AppAllowResult{App: out, Applies: p.applies, Note: note}, nil
}

// deployAllow deploys the app again as it is, so a change to who can reach
// it applies; nothing for an app not installed yet, whose install does.
func (g *Gateway) deployAllow(ctx context.Context, p allowPlan) error {
	by := p.keyName + ", for who can reach it"
	switch {
	case p.applies == AllowAppliesOnInstall:
		return nil
	case p.work != nil:
		_, err := g.QueueInstall(ctx, p.keyName, InstallInput{Kind: "template", Action: "add", App: p.cur.ID, Template: p.work, RequestedBy: by})
		return err
	}
	_, err := g.QueueInstall(ctx, p.keyName, InstallInput{Kind: "recipe", Action: "upgrade", App: p.cur.ID, RequestedBy: by})
	if RefusalReason(err) == ReasonAppStopped {
		// Stopped since the check: the start would not apply it.
		return refuseFor(ReasonAppStopped, http.StatusConflict, "%s", allowStoppedText)
	}
	return err
}

// lastTemplateWork is the plan of the template install's newest add or
// routes request that finished, to run it again as it is; nil when there
// is none. A routes request carries the plan it was given, so routes
// requests never push the plan out of the window looked at.
func (g *Gateway) lastTemplateWork(appID string) *TemplateWork {
	reqs, err := g.store.ListInstallRequests(templateWorkLookback)
	if err != nil {
		return nil
	}
	for _, r := range reqs {
		if r.Kind == "template" && r.App == appID && (r.Action == "add" || r.Action == RoutesAction) && r.State == "done" && r.Template != nil {
			return r.Template
		}
	}
	return nil
}

// allowSummary is the history line of a change: the list after and before,
// so it can be put back by hand.
func allowSummary(a App, mode string, from []AllowEntry, wasMode string, wasFrom []AllowEntry) string {
	b, _ := json.Marshal(map[string]any{
		"app": a.ID, "name": a.Name,
		"mode": mode, "from": allowWords(from),
		"was_mode": wasMode, "was_from": allowWords(wasFrom),
	})
	return string(b)
}

// allowWords is a list as one line: "203.0.113.0/24 (Head office), ...".
func allowWords(from []AllowEntry) string {
	parts := make([]string, 0, len(from))
	for _, e := range from {
		if e.Label != "" {
			parts = append(parts, e.CIDR+" ("+e.Label+")")
		} else {
			parts = append(parts, e.CIDR)
		}
	}
	return strings.Join(parts, ", ")
}
