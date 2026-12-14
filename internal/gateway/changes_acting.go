package gateway

// The console acts for people (change queue, I8). Every operator route the
// console uses to change what runs takes who is doing it, and the call is
// treated as that person: a developer's action opens a change that needs
// approval, an admin's goes live by the team's rules. Without acting the
// route acts as the operator (the box's CLI).
//
// acting is the object the change routes take (ChangeActing):
//
//	{"member": "<account id>", "email": "...", "role": "admin|developer|contributor"}
//	{"operator": true}
//
// sent as a top-level "acting" field of the route's JSON body, or, for a
// multipart body (install-files), as the JSON of the header
// ActingHeader. Only the operator key (the console's) may send it.
//
// While a console is linked, an operator-key call to these routes without
// acting is refused (428 acting_required): the console always says for
// whom, and the box's CLI sends {"operator": true}. A standalone box
// requires nothing. A member without free rein (a developer, a
// contributor) never has a call go live at once: its install, upgrade,
// secret and settings wait in their own pending forms, and the routes
// with none (PATCH and DELETE /api/apps/{id}) hold the whole call as a
// change (heldRoute), made as the person once it goes live.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// ActingHeader carries acting for a route whose body is not JSON.
const ActingHeader = "X-Hatchyard-Acting"

// ActingRequired is the error of an operator-key call to an acting route
// without acting while a console is linked (428): the console must say
// for whom; the box's CLI sends {"operator": true}.
const ActingRequired = "acting_required"

// actingRequiredWords is the plain sentence with it.
const actingRequiredWords = "This server is linked to a console, so a change made with the operator key must say who it is for: send acting, the member, or {\"operator\": true} for the box's own command line."

// actingHold says what change a route's request is held for, when the
// acting person's work waits for one: kind and summary, or "" for none.
type actingHold func(r *http.Request, body map[string]json.RawMessage) (model.ChangeKind, string)

// withActing wraps an operator route the console uses: it reads acting,
// takes it out of the body, and makes that person the caller of what the
// route asks for.
func (g *Gateway) withActing(h http.HandlerFunc, hold actingHold) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var acting *ChangeActing
		var fields map[string]json.RawMessage
		if v := r.Header.Get(ActingHeader); v != "" {
			acting = &ChangeActing{}
			if err := json.Unmarshal([]byte(v), acting); err != nil {
				writeError(w, http.StatusBadRequest, ActingHeader+" must be the acting object as JSON")
				return
			}
		}
		if !strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") && r.Body != nil {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				writeError(w, http.StatusBadRequest, "the request body could not be read: "+err.Error())
				return
			}
			if len(bytes.TrimSpace(body)) > 0 && json.Unmarshal(body, &fields) == nil {
				if raw, ok := fields["acting"]; ok {
					acting = &ChangeActing{}
					if err := json.Unmarshal(raw, acting); err != nil {
						writeError(w, http.StatusBadRequest, "acting must be an object: "+err.Error())
						return
					}
					delete(fields, "acting")
					if body, err = json.Marshal(fields); err != nil {
						writeError(w, http.StatusBadRequest, "the request body could not be read")
						return
					}
				}
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
		}
		k, keyed := keyFrom(r.Context())
		if acting == nil {
			if keyed && k.IsOperator() && g.consoleLinked() {
				writeJSON(w, http.StatusPreconditionRequired, map[string]string{"error": ActingRequired, "message": actingRequiredWords})
				return
			}
			h(w, r)
			return
		}
		if !keyed || !k.IsOperator() {
			writeError(w, http.StatusForbidden, "acting is for the operator key only: the console acts for its members with it")
			return
		}
		actor, err := acting.actor()
		if err != nil {
			writeQueueError(w, err)
			return
		}
		ctx := actingContext(r.Context(), actor)
		if !actor.Operator && hold != nil {
			if kind, summary := hold(r, fields); kind != "" {
				ctx = withInstallHold(ctx, kind, summary)
			}
		}
		h(w, r.WithContext(ctx))
	}
}

// actingContext is ctx with actor, a person acting through the console,
// as its caller.
func actingContext(ctx context.Context, actor model.ChangeActor) context.Context {
	if actor.Operator {
		return asOperator(ctx)
	}
	return withCaller(ctx, actor, model.ChangeConsoleClient)
}

// installActingHold holds an app's install, upgrade or removal asked for
// through POST /api/installs.
func installActingHold(_ *http.Request, body map[string]json.RawMessage) (model.ChangeKind, string) {
	var action, app string
	_ = json.Unmarshal(body["action"], &action)
	_ = json.Unmarshal(body["app"], &app)
	if action == "remove" {
		return model.ChangeKindRemove, "Remove the app (" + app + ")."
	}
	return model.ChangeKindInstall, "Install or upgrade the app (" + app + ")."
}

// upgradeActingHold holds an app's upgrade.
func upgradeActingHold(r *http.Request, _ map[string]json.RawMessage) (model.ChangeKind, string) {
	return model.ChangeKindInstall, "Upgrade the app (" + r.PathValue("id") + ")."
}

// accessHold is ctx with its held change's kind set by whether the access
// or network change tightens (model.AccessChangeKind).
func accessHold(ctx context.Context, tightens bool) context.Context {
	h, ok := installHoldOf(ctx)
	if !ok {
		return ctx
	}
	return withInstallHold(ctx, model.AccessChangeKind(tightens), h.summary)
}

// consoleLinked reports whether a console link is set: then the operator
// key's calls to the acting routes must name who they are for. A box with
// no console (standalone) has no such rule.
func (g *Gateway) consoleLinked() bool {
	raw, err := g.store.ConsoleLink()
	return err != nil || raw != "" // deny by default: an unreadable link counts as set
}

// --- calls held as a whole ---

// heldRoute wraps a route (inside withActing) whose work has no pending
// form of its own: a person acting without free rein gets the whole call
// held as a change (202, with the change's answer), and the release makes
// the call as them. Anyone with free rein, and the operator, go on at
// once. kind says the change's kind and summary.
func (g *Gateway) heldRoute(route string, h http.HandlerFunc, kind func(r *http.Request, body []byte) (model.ChangeKind, string)) http.HandlerFunc {
	g.chg.replay[route] = h
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		if replaying(ctx) || !g.callerHeld(ctx) {
			h(w, r)
			return
		}
		pol, err := g.ChangePolicy()
		if err != nil {
			writeQueueError(w, err)
			return
		}
		if a, _ := g.changeCaller(ctx, "", pol); freeRein(a, pol) {
			h(w, r)
			return
		}
		a, err := g.GetApp(ctx, r.PathValue("id"))
		if err != nil {
			writeQueueError(w, err)
			return
		}
		var body []byte
		if r.Body != nil {
			if body, err = io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10)); err != nil {
				writeError(w, http.StatusBadRequest, "the request body could not be read")
				return
			}
		}
		if len(bytes.TrimSpace(body)) > 0 && !json.Valid(body) {
			writeError(w, http.StatusBadRequest, "the body must be JSON")
			return
		}
		k, summary := kind(r.WithContext(ctx), body)
		rp := &model.ChangeReplay{Route: route, ID: a.ID}
		if len(bytes.TrimSpace(body)) > 0 {
			rp.Body = json.RawMessage(body)
		}
		ch, err := g.openToolChange(ctx, k, a, summary, model.ChangeRelease{Replay: rp})
		if err != nil {
			writeQueueError(w, err)
			return
		}
		ans := map[string]any{"message": "It waits for change #" + strconv.FormatInt(ch.Number, 10) + ": " + model.AnswerOf(ch).Words}
		addChange(ans, ch)
		writeJSON(w, http.StatusAccepted, ans)
	}
}

type replayKey struct{}

// replaying reports whether ctx is a held call's release.
func replaying(ctx context.Context) bool { return ctx.Value(replayKey{}) != nil }

// releaseReplay makes a held call as the person who asked: change ch went
// live. A call that finds the app gone counts as done.
func (g *Gateway) releaseReplay(ctx context.Context, ch model.Change, rp model.ChangeReplay) error {
	h, ok := g.chg.replay[rp.Route]
	if !ok {
		return fmt.Errorf("this gateway can't make the held call %s", rp.Route)
	}
	method, _, _ := strings.Cut(rp.Route, " ")
	ctx = withCaller(ctx, ch.RequestedBy, model.ChangeConsoleClient)
	ctx = context.WithValue(ctx, replayKey{}, true)
	ctx = WithKey(ctx, Key{Name: model.ChangeGatewayClient})
	req, err := http.NewRequestWithContext(ctx, method, "/api/apps/"+rp.ID, bytes.NewReader(rp.Body))
	if err != nil {
		return err
	}
	req.SetPathValue("id", rp.ID)
	req.Header.Set("Content-Type", "application/json")
	rec := &replayRecorder{header: http.Header{}}
	h(rec, req)
	switch {
	case rec.status == http.StatusNotFound && method == http.MethodDelete:
		return nil
	case rec.status >= 400:
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(rec.body.Bytes(), &e)
		return fmt.Errorf("the held call was refused: %s", e.Error)
	}
	return nil
}

// replayRecorder takes a held call's answer.
type replayRecorder struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (r *replayRecorder) Header() http.Header { return r.header }
func (r *replayRecorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	return r.body.Write(b)
}
func (r *replayRecorder) WriteHeader(code int) {
	if r.status == 0 {
		r.status = code
	}
}

// patchHold is the change a person's PATCH /api/apps/{id} is held as: a
// lockdown when it only tightens who can reach or open the app
// (model.AccessChangeKind), else a settings change.
func (g *Gateway) patchHold(r *http.Request, body []byte) (model.ChangeKind, string) {
	id := r.PathValue("id")
	summary := "Change the app's settings (" + id + ")."
	var in AppPatch
	if json.Unmarshal(body, &in) != nil || in.Sleep != nil || in.Roles != nil {
		return model.ChangeKindSettings, summary
	}
	ctx := r.Context()
	tight := in.AllowMode != nil || in.AllowFrom != nil || in.Access != nil || in.MemberScope != nil || in.Members != nil || in.MembersAdd != nil || in.MembersRemove != nil
	if ch := (AccessChange{Access: in.Access, MemberScope: in.MemberScope, Members: in.Members, MembersAdd: in.MembersAdd, MembersRemove: in.MembersRemove}); tight && !ch.empty() {
		p, err := g.planAccess(ctx, "", id, ch)
		tight = err == nil && model.AccessTightens(p.cur.Access, curScope(p.cur), p.access, p.scope, len(p.add))
	}
	if tight && (in.AllowMode != nil || in.AllowFrom != nil) {
		mode := AllowNetworks
		if in.AllowMode != nil {
			mode = *in.AllowMode
		}
		var from []AllowEntry
		if in.AllowFrom != nil {
			from = *in.AllowFrom
		}
		p, err := g.planAllow(ctx, "", id, mode, from)
		tight = err == nil && model.AllowTightens(p.cur.AllowMode, p.cur.AllowFrom, p.mode, p.from)
	}
	if tight {
		return model.AccessChangeKind(true), "Change who can reach or open the app (" + id + ")."
	}
	return model.ChangeKindSettings, summary
}

// deleteHold is the change a person's DELETE /api/apps/{id} is held as.
func deleteHold(r *http.Request, _ []byte) (model.ChangeKind, string) {
	return model.ChangeKindRemove, "Forget the app (" + r.PathValue("id") + ") and its values."
}
