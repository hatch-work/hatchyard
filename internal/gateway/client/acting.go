package client

// Acting: the console calls a gateway with the operator key, and tells it
// for whom with "acting" (change queue 1b), so the gateway treats the call
// as that person's and may hold it as a change. There is one way to say
// it, by who the call is for:
//
//   - a person: an Acting on the call's context (WithActing). Only the
//     methods for the routes that take it read it (doActing), in the JSON
//     body or gateway.ActingHeader, so it never reaches any other call
//     made with the same context. A held call answers with the change's
//     fields and done:false; doActing keeps them in the Acting (Held).
//     QueueInstallActing is QueueInstall with one.
//   - the operator itself: {"operator":true} in gateway.ActingHeader on
//     every route that takes acting (send, actingRoute), for every call of
//     a client made with AsOperator (the box's command line), or for one
//     call whose context WithOperator marks (the console's own work).

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// Acting is who a call is made for, and, after the call, the change it
// was held as.
type Acting struct {
	Who gateway.ChangeActing
	// OnRequest sends Who in a JSON body only when the gateway asks for
	// it: the call goes without acting, and a 428 acting_required answer
	// is sent again, once, with it. For a gateway whose release is not
	// known, which may be one from before acting, whose stricter routes
	// refuse a field they do not know. A route that carries acting in
	// gateway.ActingHeader sends it at once: a header an older gateway
	// does not know is ignored.
	OnRequest bool
	// mu guards held: calls made at once with one context may each
	// answer with a change.
	mu   sync.Mutex
	held Held
}

// Held is the change the last held call made with a became, the zero
// Held when none was held.
func (a *Acting) Held() Held {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.held
}

type operatorKey struct{}

// WithOperator is ctx for a call that is the operator's own, such as the
// console's sweeps and backups: as a client made with AsOperator, its
// calls on the routes that take acting say {"operator":true}. Any
// person's Acting on ctx is dropped.
func WithOperator(ctx context.Context) context.Context {
	return context.WithValue(WithoutActing(ctx), operatorKey{}, true)
}

// operatorIn reports whether ctx is WithOperator's.
func operatorIn(ctx context.Context) bool {
	on, _ := ctx.Value(operatorKey{}).(bool)
	return on
}

// OperatorFrom reports whether ctx is WithOperator's: its calls say they
// are the operator's own.
func OperatorFrom(ctx context.Context) bool { return operatorIn(ctx) }

// ActingRoute reports whether method and path are a gateway route that
// takes acting (actingRoutes).
func ActingRoute(method, path string) bool { return actingRoute(method, path) }

// actingRequiredWord is the error of the 428 a gateway that requires
// acting answers a call on an acting route without it.
const actingRequiredWord = "acting_required"

// ActingRequired reports whether err is a gateway's 428 acting_required.
func ActingRequired(err error) bool {
	var e *apiError
	return errors.As(err, &e) && e.Status == http.StatusPreconditionRequired && e.Message == actingRequiredWord
}

// ActingFrom is the Acting on ctx, nil when none.
func ActingFrom(ctx context.Context) *Acting { return actingIn(ctx) }

// WithoutActing is ctx without an Acting, such as a person's: its calls
// send none (to a gateway from before acting), or the caller puts another
// on it with WithActing.
func WithoutActing(ctx context.Context) context.Context {
	if actingIn(ctx) == nil && !operatorIn(ctx) {
		return ctx
	}
	return context.WithValue(context.WithValue(ctx, actingKey{}, (*Acting)(nil)), operatorKey{}, false)
}

// Held is the change fields of an answer: the change the call became,
// its state, the gateway's words for it, and when it goes live when it is
// scheduled. Done is false while the change waits; an older gateway, or a
// call that was not held, sends none of them.
type Held struct {
	Change     int64             `json:"change"`
	State      model.ChangeState `json:"state"`
	StateWords string            `json:"state_words"`
	GoesLiveAt time.Time         `json:"goes_live_at,omitzero"`
	Done       *bool             `json:"done"`
	// Path is the route of the call that was held, such as
	// /api/apps/{id}/secrets/{name}; the client fills it in.
	Path string `json:"-"`
}

// Waiting reports whether the call was held as a change that has not
// gone live yet.
func (h Held) Waiting() bool { return h.Change > 0 && h.Done != nil && !*h.Done }

type actingKey struct{}

type actingHeaderKey struct{}

// WithActing is ctx carrying a for the routes that take acting; a nil a
// is ctx as it is.
func WithActing(ctx context.Context, a *Acting) context.Context {
	if a == nil {
		return ctx
	}
	return context.WithValue(ctx, actingKey{}, a)
}

func actingIn(ctx context.Context) *Acting {
	a, _ := ctx.Value(actingKey{}).(*Acting)
	return a
}

// heldInto decodes an answer into out and, as well, its change fields
// into held.
type heldInto struct {
	out    any
	acting *Acting
	path   string
}

func (h *heldInto) UnmarshalJSON(data []byte) error {
	if h.out != nil {
		if err := json.Unmarshal(data, h.out); err != nil {
			return err
		}
	}
	held, ok := heldOf(data)
	if ok {
		held.Path = h.path
		h.acting.mu.Lock()
		h.acting.held = held
		h.acting.mu.Unlock()
	}
	return nil
}

// heldOf reads an answer's change: its fields at the top (a held call,
// an install request), or, in an environment's answer, the change object
// it is saved for (model.ChangeAnswer), which waits until it is live.
func heldOf(data []byte) (Held, bool) {
	var flat Held
	if json.Unmarshal(data, &flat) == nil && flat.Change > 0 {
		return flat, true
	}
	var nested struct {
		Change *model.ChangeAnswer `json:"change"`
	}
	if json.Unmarshal(data, &nested) != nil || nested.Change == nil || nested.Change.Change <= 0 {
		return Held{}, false
	}
	c := nested.Change
	done := c.State == model.ChangeLive
	return Held{Change: c.Change, State: c.State, StateWords: c.Words, GoesLiveAt: c.GoesLiveAt, Done: &done}, true
}

// doActing is do for a route that takes acting: with an Acting on ctx, in
// gets an "acting" field (or, with a nil in, gateway.ActingHeader), and the
// answer's change fields go in the Acting (Held). An Acting sent
// OnRequest goes in the body only after a 428 acting_required: the one
// place that answer is handled.
//
// The header alone is not enough: a server's HTTPS entry point removes
// every X-Hatchyard- header a request brings (the door's strip), so a call
// through it arrives without acting and is answered 428 acting_required.
// That answer means nothing was done, so the call is sent again, once,
// with acting in a JSON body (an empty object's, for a call without one).
// The operator (AsOperator, WithOperator) sends {"operator": true} the
// same way, on the routes that take acting.
func (c *Client) doActing(ctx context.Context, h *http.Client, method, path string, in, out any) (int, error) {
	a := actingIn(ctx)
	if a == nil && (c.operator || operatorIn(ctx)) && actingRoute(method, path) {
		a = &Acting{Who: gateway.ChangeActing{Operator: true}, OnRequest: true}
	}
	if a == nil {
		return c.doWith(ctx, h, method, path, in, out)
	}
	route, _, _ := strings.Cut(path, "?")
	dest := &heldInto{out: out, acting: a, path: route}
	if in == nil {
		hctx, err := withActingHeader(ctx, a)
		if err != nil {
			return 0, err
		}
		status, err := c.doWith(hctx, h, method, path, nil, dest)
		if !ActingRequired(err) {
			return status, err
		}
		body, err := withActingField(map[string]any{}, a.Who)
		if err != nil {
			return 0, err
		}
		return c.doWith(ctx, h, method, path, body, dest)
	}
	if a.OnRequest {
		status, err := c.doWith(ctx, h, method, path, in, dest)
		if !ActingRequired(err) {
			return status, err
		}
	}
	body, err := withActingField(in, a.Who)
	if err != nil {
		return 0, err
	}
	return c.doWith(ctx, h, method, path, body, dest)
}

// withActingHeader is ctx with a's JSON for send to put in
// gateway.ActingHeader.
func withActingHeader(ctx context.Context, a *Acting) (context.Context, error) {
	b, err := json.Marshal(a.Who)
	if err != nil {
		return nil, err
	}
	return context.WithValue(ctx, actingHeaderKey{}, string(b)), nil
}

// withActingField is in, a JSON object, with "acting" added.
func withActingField(in any, who gateway.ChangeActing) (map[string]json.RawMessage, error) {
	b, err := json.Marshal(in)
	if err != nil {
		return nil, err
	}
	m := map[string]json.RawMessage{}
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	w, err := json.Marshal(who)
	if err != nil {
		return nil, err
	}
	m["acting"] = w
	return m, nil
}

// act is doActing with the client's own HTTP client.
func (c *Client) act(ctx context.Context, method, path string, in, out any) error {
	_, err := c.doActing(ctx, c.http, method, path, in, out)
	return err
}
