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
	defer g.chg.mu.Unlock()
	err := g.store.Changes(func(tx *store.ChangeTx) error {
		if err := tx.Insert(&ch); err != nil {
			return err
		}
		if err := tx.Event(model.ChangeEvent{Change: ch.Number, At: now, What: model.ChangeEventOpened, Actor: &by, Detail: summary}); err != nil {
			return err
		}
		return tx.Event(model.ChangeEvent{Change: ch.Number, At: now, What: model.ChangeEventLive, Detail: summary})
	})
	if err != nil {
		g.changeLog().WarnContext(ctx, "changes: the operator's rollback could not be recorded", "argocd_app", in.Name, "err", err.Error())
	}
}
