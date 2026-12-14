package gateway

// The release invariant (change queue, H3): what a customer's app runs
// moves only when a change goes live. ArgoCD's tools that would make an
// application or move it to another deployment (app_create, app_rollback)
// are refused unless the gateway's own release makes the call: it marks
// its context with withReleaseCap, which no MCP caller can set.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
)

// releaseOnlyTools are the ArgoCD tools only a release may call.
var releaseOnlyTools = []string{"argocd.app_create", "argocd.app_rollback"}

// releaseCapKey marks a context as the change queue's release.
type releaseCapKey struct{}

// withReleaseCap is ctx as the release's: release-only tools may run.
func withReleaseCap(ctx context.Context) context.Context {
	return context.WithValue(ctx, releaseCapKey{}, true)
}

// hasReleaseCap reports whether ctx is the release's.
func hasReleaseCap(ctx context.Context) bool {
	v, _ := ctx.Value(releaseCapKey{}).(bool)
	return v
}

// guardRelease refuses a release-only tool called outside a release. The
// one exception is the emergency path: the box's operator (the operator
// key, or in-process code acting explicitly as the operator) may call
// argocd.app_rollback, and the call is recorded as a live rollback change
// (recordEmergencyRollback).
func (g *Gateway) guardRelease(ctx context.Context, tool string) error {
	if !slices.Contains(releaseOnlyTools, tool) || hasReleaseCap(ctx) {
		return nil
	}
	if tool == "argocd.app_rollback" {
		if g.isOperatorCall(ctx) {
			return nil
		}
		return refuse(http.StatusForbidden, "Rolling back goes through the change queue: ask for a rollback change (changes.request with kind rollback and rollback_to, the live change to put back). It goes live once approved.")
	}
	return refuse(http.StatusForbidden, "Only the change queue makes ArgoCD applications, so what runs moves only when a change goes live. Install a template (templates.install) or publish the code (sites.publish), and the change it opens goes live once approved.")
}

// isOperatorCall reports whether ctx's caller is explicitly the box's
// operator: never a context without a caller.
func (g *Gateway) isOperatorCall(ctx context.Context) bool {
	pol, err := g.ChangePolicy()
	if err != nil {
		return false
	}
	a, _ := g.changeCaller(ctx, "", pol)
	return a.Operator
}

// recordEmergencyRollback records the operator's argocd.app_rollback of
// an application, made outside the queue, as a live rollback change, so
// the queue's history shows what moved.
func (g *Gateway) recordEmergencyRollback(ctx context.Context, args json.RawMessage) {
	var in struct {
		Name string `json:"name"`
		ID   any    `json:"id"`
	}
	_ = json.Unmarshal(args, &in)
	appID, appName := "argocd:"+in.Name, in.Name
	if recs, err := g.store.LastReleases(); err == nil {
		for _, r := range recs {
			if r.ArgoApp == in.Name {
				appID = r.AppID
				if a, err := g.GetApp(ctx, r.AppID); err == nil {
					appName = a.Name
				}
			}
		}
	}
	now := g.now()
	by := model.OperatorActor()
	summary := fmt.Sprintf("The operator rolled %s back with argocd.app_rollback (history %v), outside the queue.", in.Name, in.ID)
	ch := model.Change{Kind: model.ChangeKindRollback, State: model.ChangeLive, StateReason: "Live: rolled back by the operator in an emergency.",
		AppID: appID, AppName: appName, Summary: summary, Risk: model.ChangeRiskUnknown, ClientID: model.ChangeOperatorClient,
		RequestedBy: by, DecidedBy: &by, ApproverSet: model.ChangeApproversAny, OpenedAt: now, ReadyAt: now, DecidedAt: now,
		GoingLiveAt: now, LiveAt: now, Candidates: []model.ChangeCandidate{}}
	g.chg.mu.Lock()
	err := g.store.Changes(func(tx *store.ChangeTx) error {
		if err := tx.Insert(&ch); err != nil {
			return err
		}
		if err := tx.Event(model.ChangeEvent{Change: ch.Number, At: now, What: model.ChangeEventOpened, Actor: &by, Detail: summary}); err != nil {
			return err
		}
		return tx.Event(model.ChangeEvent{Change: ch.Number, At: now, What: model.ChangeEventLive, Detail: summary})
	})
	g.chg.mu.Unlock()
	if err != nil {
		g.changeLog().WarnContext(ctx, "changes: the operator's rollback could not be recorded", "argocd_app", in.Name, "err", err.Error())
		return
	}
	// What it put live is a release of its own, so a later rollback can
	// put it back.
	if recs := g.rolledBackTo(ctx, in.Name, in.ID, ch); len(recs) > 0 {
		if err := g.putReleases(ctx, ch, recs); err != nil {
			g.changeLog().WarnContext(ctx, "changes: what the operator's rollback put live could not be recorded", "argocd_app", in.Name, "err", err.Error())
		}
	}
}

// rolledBackTo is what an operator's rollback of ArgoCD application app
// to its history entry id put live, as release records of ch: the
// entry's commit and, for each component the queue released to app
// before, its image by digest. None when the entry can't be read.
func (g *Gateway) rolledBackTo(ctx context.Context, app string, id any, ch model.Change) []model.ReleaseRecord {
	last, err := g.store.LastReleases()
	if err != nil {
		return nil
	}
	cur, err := g.runTool(ctx, model.ChangeGatewayClient, "argocd.app_get", map[string]any{"name": app})
	if err != nil {
		return nil
	}
	status, _ := cur["status"].(map[string]any)
	history, _ := status["history"].([]any)
	var revision string
	var images []string
	for _, h := range history {
		e, _ := h.(map[string]any)
		if fmt.Sprint(e["id"]) != fmt.Sprint(id) {
			continue
		}
		revision, _ = e["revision"].(string)
		src, _ := e["source"].(map[string]any)
		k, _ := src["kustomize"].(map[string]any)
		list, _ := k["images"].([]any)
		for _, im := range list {
			if v, ok := im.(string); ok {
				images = append(images, v)
			}
		}
	}
	if !fullCommitRe.MatchString(revision) {
		return nil
	}
	var out []model.ReleaseRecord
	for _, r := range last {
		if r.ArgoApp != app || r.AppID != ch.AppID {
			continue
		}
		rec := model.ReleaseRecord{AppID: r.AppID, Component: r.Component, Change: ch.Number, ArgoApp: app, Commit: revision, Image: r.Image, At: g.now()}
		for _, im := range images {
			n, ref, _ := strings.Cut(im, "=")
			if img, digest, ok := strings.Cut(ref, "@"); ok && n == r.Image && strings.HasPrefix(digest, "sha256:") {
				rec.Image, rec.Digest = img, digest
			}
		}
		out = append(out, rec)
	}
	return out
}
