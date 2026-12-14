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

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// ActingHeader carries acting for a route whose body is not JSON.
const ActingHeader = "X-Hatchyard-Acting"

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
		if acting == nil {
			h(w, r)
			return
		}
		if k, ok := keyFrom(r.Context()); !ok || !k.IsOperator() {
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

// removeActingHold holds an app's removal.
func removeActingHold(r *http.Request, _ map[string]json.RawMessage) (model.ChangeKind, string) {
	return model.ChangeKindRemove, "Remove the app (" + r.PathValue("id") + ")."
}

// accessActingHold holds a change of who can reach or open an app.
func accessActingHold(r *http.Request, _ map[string]json.RawMessage) (model.ChangeKind, string) {
	return model.ChangeKindLockdown, "Change who can reach or open the app (" + r.PathValue("id") + ")."
}
