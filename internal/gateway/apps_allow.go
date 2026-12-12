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
	"slices"
	"strings"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
)

// Aliases for the allowlist's model.
type AllowEntry = model.AllowEntry

// Who can reach an app (model.App.AllowMode).
const (
	AllowAnyone   = model.AllowAnyone
	AllowNetworks = model.AllowNetworks
)

// templateWorkLookback is how many of the newest requests are searched for
// a template install's last plan, to run it again.
const templateWorkLookback = 500

// AppAllowResult is a change to who can reach an app: the app as saved, and
// a sentence on when the change applies.
type AppAllowResult struct {
	App  App    `json:"app"`
	Note string `json:"note"`
}

// SetAppAllow sets who can reach the app: mode "anyone" (no list) or
// "networks" with the list (model.NormalizeAllow). It saves the change and
// deploys the app again to apply it.
func (g *Gateway) SetAppAllow(ctx context.Context, keyName, id, mode string, from []AllowEntry) (AppAllowResult, error) {
	if !appIDRe.MatchString(id) {
		return AppAllowResult{}, refuse(http.StatusNotFound, "there is no app %s", id)
	}
	mode, from, err := model.NormalizeAllow(mode, from)
	if err != nil {
		return AppAllowResult{}, refuse(http.StatusBadRequest, "%s", sentenceOf(err))
	}
	cur, err := g.GetApp(ctx, id)
	if err != nil {
		return AppAllowResult{}, err
	}
	if cur.State == "removing" {
		return AppAllowResult{}, refuse(http.StatusConflict, "app %s is being removed", cur.Name)
	}
	if cur.AllowMode == mode && slices.Equal(cur.AllowFrom, from) {
		return AppAllowResult{App: cur, Note: "Nothing changed."}, nil
	}
	wasMode, wasFrom := cur.AllowMode, cur.AllowFrom
	now := g.now().UTC()
	if _, err := g.store.UpdateApp(id, func(a *App) error {
		if a.State == "removing" {
			return refuse(http.StatusConflict, "app %s is being removed", a.Name)
		}
		a.AllowMode, a.AllowFrom, a.UpdatedAt = mode, from, now
		return nil
	}); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return AppAllowResult{}, refuse(http.StatusNotFound, "there is no app %s", id)
		}
		return AppAllowResult{}, err
	}
	note, err := g.deployAllow(ctx, keyName, cur)
	if err != nil {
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
	if g.sleepOn() {
		// The waker checks the list itself for a sleeping app (waker.go).
		g.refreshWakerTable()
	}
	out, err := g.GetApp(ctx, id)
	if err != nil {
		return AppAllowResult{}, err
	}
	return AppAllowResult{App: out, Note: note}, nil
}

// deployAllow deploys app a again as it is, so a change to who can reach it
// applies, and says when it does.
func (g *Gateway) deployAllow(ctx context.Context, keyName string, a App) (string, error) {
	by := keyName + ", for who can reach it"
	switch {
	case a.State == "new", a.State == "removed", a.State == "failed" && !a.Placed:
		return "Saved. It applies when the app is installed.", nil
	case a.Template != "":
		w := g.lastTemplateWork(a.ID)
		if w == nil {
			return "Saved. It applies the next time this setup is run.", nil
		}
		if _, err := g.QueueInstall(ctx, keyName, InstallInput{Kind: "template", Action: "add", App: a.ID, Template: w, RequestedBy: by}); err != nil {
			return "", err
		}
		return "Saved. It applies in about a minute, once the app is deployed again.", nil
	}
	_, err := g.QueueInstall(ctx, keyName, InstallInput{Kind: "recipe", Action: "upgrade", App: a.ID, RequestedBy: by})
	switch {
	case err == nil:
		return "Saved. It applies in about a minute, once the app is deployed again.", nil
	case RefusalReason(err) == ReasonAppStopped:
		// Saved for the start, which deploys it (appctl.go).
		return "Saved. The app is stopped; it applies when it is started.", nil
	}
	return "", err
}

// lastTemplateWork is the plan of the template install's newest add request
// that finished, to run it again as it is; nil when there is none.
func (g *Gateway) lastTemplateWork(appID string) *TemplateWork {
	reqs, err := g.store.ListInstallRequests(templateWorkLookback)
	if err != nil {
		return nil
	}
	for _, r := range reqs {
		if r.Kind == "template" && r.App == appID && r.Action == "add" && r.State == "done" && r.Template != nil {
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
