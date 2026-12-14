package client

// Acting: the console calls a gateway with the operator key, and tells it
// for whom with "acting" (change queue 1b), so the gateway treats the call
// as that person's and may hold it as a change. The caller puts an Acting
// on the call's context with WithActing; only the methods for the routes
// that take it read it (doActing), so it never reaches any other call made
// with the same context. A held call answers with the change's fields and
// done:false; doActing keeps them in the Acting (Acting.Held).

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

// ActingHeader carries acting on a route with no JSON body: DELETE
// /api/apps/{id} and the multipart POST /api/templates/install-files.
const ActingHeader = "X-Hatchyard-Acting"

// Acting is who a call is made for, and, after the call, the change it
// was held as.
type Acting struct {
	Who gateway.ChangeActing
	// OnRequest sends Who in a JSON body only when the gateway asks for
	// it: the call goes without acting, and a 428 acting_required answer
	// is sent again, once, with it. For a gateway whose release is not
	// known, which may be one from before acting, whose stricter routes
	// refuse a field they do not know. A route that carries acting in
	// ActingHeader sends it at once: a header an older gateway does not
	// know is ignored.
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

// OperatorActing is the Acting of the console's own work, such as a sweep
// or a backup: {"operator":true}, sent at once.
func OperatorActing() *Acting { return &Acting{Who: gateway.ChangeActing{Operator: true}} }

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
	if actingIn(ctx) == nil {
		return ctx
	}
	return context.WithValue(ctx, actingKey{}, (*Acting)(nil))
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
	var held Held
	if json.Unmarshal(data, &held) == nil && held.Change > 0 {
		held.Path = h.path
		h.acting.mu.Lock()
		h.acting.held = held
		h.acting.mu.Unlock()
	}
	return nil
}

// doActing is do for a route that takes acting: with an Acting on ctx, in
// gets an "acting" field (or, with a nil in, the ActingHeader), and the
// answer's change fields go in the Acting (Held). An Acting sent
// OnRequest goes in the body only after a 428 acting_required: the one
// place that answer is handled.
func (c *Client) doActing(ctx context.Context, h *http.Client, method, path string, in, out any) (int, error) {
	a := actingIn(ctx)
	if a == nil {
		return c.doWith(ctx, h, method, path, in, out)
	}
	route, _, _ := strings.Cut(path, "?")
	dest := &heldInto{out: out, acting: a, path: route}
	if in == nil {
		var err error
		if ctx, err = withActingHeader(ctx, a); err != nil {
			return 0, err
		}
		return c.doWith(ctx, h, method, path, nil, dest)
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

// withActingHeader is ctx with a's JSON for send to put in ActingHeader.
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
