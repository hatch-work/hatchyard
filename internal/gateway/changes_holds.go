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
	"time"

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

// heldMessage is a tool's answer about what change ch holds back, while it
// does: where the change stands, who approves it, and that nothing on the
// server moves until it goes live (model.ChangeHeldNote). Once the change
// is going live or live, it is msg, what the call itself did.
func heldMessage(ch model.Change, msg string) string {
	if !model.ChangeHolds(ch) {
		return msg + " " + model.ChangeHeldWords(ch)
	}
	return model.ChangeHeldNote(ch) + " " + heldUntilWords + fmt.Sprintf(" changes.get (number %d) shows where it stands.", ch.Number)
}

// heldUntilWords says nothing moves before a held change goes live.
const heldUntilWords = "Nothing changes on the server until then."

// requestAnswer is a tool's answer about install request req: fields and
// msg, with where its change stands when one holds it (change, state,
// goes_live_at, done false).
func (g *Gateway) requestAnswer(fields map[string]any, req InstallRequest, msg string) (json.RawMessage, error) {
	// No change: nothing waits for approval, so the call is done.
	fields["done"] = true
	if req.ChangeID > 0 {
		if ch, err := g.store.Change(req.ChangeID); err == nil {
			addChange(fields, ch)
			msg = heldMessage(ch, msg)
		}
	}
	fields["message"] = msg
	return json.Marshal(fields)
}

// addChange puts where change ch stands into a tool's answer (the answer
// contract callers build on):
//
//   - change, state and state_words, always;
//   - done true only when the change is live within the call; false
//     while it waits for approval, waits for its time or is still going
//     live;
//   - goes_live_at, RFC3339 UTC, only when it is approved and scheduled
//     with a time; omitted (never null or a zero time) otherwise.
//
// Callers read state to tell held (waiting_approval, scheduled) from on
// its way, and from didn't go live (ChangeStateWords); done only says
// nothing more will happen. An answer with no change has nothing held.
func addChange(fields map[string]any, ch model.Change) {
	a := model.AnswerOf(ch)
	fields["change"], fields["state"], fields["state_words"] = a.Change, a.State, a.Words
	delete(fields, "goes_live_at")
	if at := answerLiveAt(ch); at != "" {
		fields["goes_live_at"] = at
	}
	fields["done"] = ch.State == model.ChangeLive
}

// answerLiveAt is when ch goes live as an answer gives it: RFC3339 UTC
// while it is scheduled with a time, else "".
func answerLiveAt(ch model.Change) string {
	if at := model.AnswerOf(ch).GoesLiveAt; !at.IsZero() {
		return at.Format(time.RFC3339)
	}
	return ""
}
