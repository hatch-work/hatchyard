package gateway

// The holds on install requests (change queue, H8). A tool that changes
// what an app runs marks its context with the kind of change it is
// (withInstallHold); an app request queued under that mark by a key or a
// token waits, held, for its change. Requests the gateway queues itself
// (a health repair, an app started again, the operator's and the
// console's) are not marked, and are handed on as before.

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// changeHold is the change an app request waits for.
type changeHold struct {
	kind    model.ChangeKind
	summary string
}

type installHoldKey struct{}

// withInstallHold marks ctx: an app request an AI queues under it waits
// for a change of kind, with summary.
func withInstallHold(ctx context.Context, kind model.ChangeKind, summary string) context.Context {
	return context.WithValue(ctx, installHoldKey{}, changeHold{kind: kind, summary: summary})
}

func installHoldOf(ctx context.Context) (changeHold, bool) {
	h, ok := ctx.Value(installHoldKey{}).(changeHold)
	return h, ok
}

// holdForChange opens the change held request r waits for.
func (g *Gateway) holdForChange(ctx context.Context, r InstallRequest, h changeHold) (model.Change, error) {
	a, err := g.GetApp(ctx, r.App)
	if err != nil {
		return model.Change{}, err
	}
	ch, err := g.openToolChange(ctx, h.kind, a, h.summary, model.ChangeRelease{InstallRequest: r.ID})
	if err != nil {
		return model.Change{}, err
	}
	if err := g.store.SetHeldChange(r.ID, ch.Number); err != nil {
		return model.Change{}, asServerError("the request could not be held", err)
	}
	return ch, nil
}

// heldWords says, for a tool's answer, what a held request waits for.
func heldWords(ch model.Change) string {
	return fmt.Sprintf("It waits for change #%d: %s", ch.Number, model.AnswerOf(ch).Words)
}

// requestAnswer is a tool's answer about install request req: fields and
// msg, with where its change stands when one holds it (change, state,
// goes_live_at, done false).
func (g *Gateway) requestAnswer(fields map[string]any, req InstallRequest, msg string) (json.RawMessage, error) {
	if req.ChangeID > 0 {
		if ch, err := g.store.Change(req.ChangeID); err == nil {
			addChange(fields, ch)
			msg += " " + heldWords(ch)
		}
	}
	fields["message"] = msg
	return json.Marshal(fields)
}

// addChange puts where change ch stands into a tool's answer: change,
// state, goes_live_at (when known) and done, false until it is live.
func addChange(fields map[string]any, ch model.Change) {
	a := model.AnswerOf(ch)
	fields["change"], fields["state"], fields["state_words"] = a.Change, a.State, a.Words
	if !a.GoesLiveAt.IsZero() {
		fields["goes_live_at"] = a.GoesLiveAt
	}
	fields["done"] = ch.State == model.ChangeLive
}
