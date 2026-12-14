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
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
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
// once. kind says the change's kind and summary for app a; an empty kind
// is a call that needs no change (made at once).
func (g *Gateway) heldRoute(route string, h http.HandlerFunc, kind func(r *http.Request, body []byte, a App) (model.ChangeKind, string)) http.HandlerFunc {
	return g.heldRouteFor(route, h, func(ctx context.Context, r *http.Request) (App, error) { return g.GetApp(ctx, r.PathValue("id")) }, kind)
}

// heldRouteFor is heldRoute for a call on what subject names: an app, or
// a building block as its change's app (blockSubject).
func (g *Gateway) heldRouteFor(route string, h http.HandlerFunc, subject func(ctx context.Context, r *http.Request) (App, error), kind func(r *http.Request, body []byte, a App) (model.ChangeKind, string)) http.HandlerFunc {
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
		a, err := subject(ctx, r)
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
		k, summary := kind(r.WithContext(ctx), body, a)
		if k == "" {
			r.Body = io.NopCloser(bytes.NewReader(body))
			h(w, r)
			return
		}
		rp := &model.ChangeReplay{Route: route, ID: a.ID, Name: r.PathValue("name"), Path: r.URL.Path, Values: map[string]string{}}
		for _, v := range []string{"id", "name", "bundle"} {
			if x := r.PathValue(v); x != "" {
				rp.Values[v] = x
			}
		}
		if route == blockSecretPutRoute {
			// The value is kept sealed, never in the change.
			if body, err = g.holdSecretValue(ctx, body); err != nil {
				writeQueueError(w, err)
				return
			}
		}
		if len(bytes.TrimSpace(body)) > 0 {
			rp.Body = json.RawMessage(body)
		}
		ch, err := g.openToolChange(ctx, k, a, summary, model.ChangeRelease{Replay: rp})
		if err != nil {
			g.dropHeldValue(ctx, rp)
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
	method, pattern, _ := strings.Cut(rp.Route, " ")
	ctx = withCaller(ctx, ch.RequestedBy, model.ChangeConsoleClient)
	ctx = context.WithValue(ctx, replayKey{}, true)
	ctx = WithKey(ctx, Key{Name: model.ChangeGatewayClient})
	path := strings.NewReplacer("{id}", url.PathEscape(rp.ID), "{name}", url.PathEscape(rp.Name)).Replace(pattern)
	values := map[string]string{"id": rp.ID}
	if rp.Name != "" {
		values["name"] = rp.Name
	}
	if rp.Path != "" {
		path, values = rp.Path, rp.Values
	}
	body := []byte(rp.Body)
	held := ""
	var err error
	if rp.Route == blockSecretPutRoute {
		if body, held, err = g.heldSecretValue(ctx, body); err != nil {
			return err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	for k, v := range values {
		req.SetPathValue(k, v)
	}
	req.Header.Set("Content-Type", "application/json")
	// A lockdown was approved as one: it goes on only while it still
	// only tightens who can reach or open the app, judged against the app
	// as it is now.
	if rp.Route == patchAppRoute && ch.Kind == model.AccessChangeKind(true) {
		a, err := g.GetApp(ctx, rp.ID)
		if err != nil {
			return err
		}
		if k, _ := g.patchHold(req, rp.Body, a); k != ch.Kind {
			return errors.New("the app's access changed since this was approved as a lockdown, and it would now let more people in, so it was not applied; ask for it again")
		}
	}
	rec := &replayRecorder{header: http.Header{}}
	h(rec, req)
	if held != "" && rec.status < 400 {
		_ = g.secrets.Delete(ctx, heldValuesBundle, held)
	}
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

// patchAppRoute is PATCH /api/apps/{id}'s route as heldRoute keeps it.
const patchAppRoute = "PATCH /api/apps/{id}"

// patchHold is the change a person's PATCH /api/apps/{id} on app a is held
// as: a lockdown when it only tightens who can reach or open the app
// (model.AccessChangeKind), else a settings change. Its summary names the
// app and says what changes (patchWords).
func (g *Gateway) patchHold(r *http.Request, body []byte, a App) (model.ChangeKind, string) {
	id := a.ID
	var in AppPatch
	if json.Unmarshal(body, &in) != nil {
		return model.ChangeKindSettings, "Change " + a.Name + "'s settings."
	}
	ctx := r.Context()
	summary := "Change " + a.Name + ": " + strings.Join(g.patchWords(ctx, a, in), "; ") + "."
	if in.Sleep != nil || in.Roles != nil {
		return model.ChangeKindSettings, summary
	}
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
	return model.AccessChangeKind(tight), summary
}

// patchWords says, one plain phrase each, what PATCH in changes on app a:
// "Access: team only → anyone", "Give ana@example.com the admin role".
func (g *Gateway) patchWords(ctx context.Context, a App, in AppPatch) []string {
	team, _ := g.DoorMembers(ctx)
	who := func(id int64) string {
		for _, m := range team {
			if m.ID == id {
				return cmp.Or(m.Email, m.Name)
			}
		}
		return "member #" + strconv.FormatInt(id, 10)
	}
	people := func(ids []int64) string {
		if len(ids) == 0 {
			return "nobody"
		}
		names := make([]string, 0, len(ids))
		for i, id := range ids {
			if i == patchWordsPeople {
				names = append(names, fmt.Sprintf("%d more", len(ids)-i))
				break
			}
			names = append(names, who(id))
		}
		return strings.Join(names, ", ")
	}
	var out []string
	if in.Sleep != nil {
		out = append(out, "Sleep: "+sleepWords(a.SleepOverride)+" → "+sleepWords(*in.Sleep))
	}
	if in.AllowMode != nil || in.AllowFrom != nil {
		mode := AllowNetworks
		if in.AllowMode != nil {
			mode = *in.AllowMode
		}
		var from []AllowEntry
		if in.AllowFrom != nil {
			from = *in.AllowFrom
		}
		out = append(out, "Reach: "+reachWords(a.AllowMode, a.AllowFrom)+" → "+reachWords(mode, from))
	}
	if in.Access != nil || in.MemberScope != nil {
		access, scope := cmp.Or(a.Access, model.AccessAnyone), curScope(a)
		if in.Access != nil {
			access = *in.Access
		}
		if in.MemberScope != nil {
			scope = *in.MemberScope
		}
		out = append(out, "Access: "+accessWords(cmp.Or(a.Access, model.AccessAnyone), curScope(a))+" → "+accessWords(access, scope))
	}
	if in.Members != nil {
		out = append(out, "People listed: "+people(*in.Members))
	}
	if in.MembersAdd != nil && len(*in.MembersAdd) > 0 {
		out = append(out, "Let "+people(*in.MembersAdd)+" open it")
	}
	if in.MembersRemove != nil && len(*in.MembersRemove) > 0 {
		out = append(out, "Stop "+people(*in.MembersRemove)+" opening it")
	}
	if in.Roles != nil {
		emails := slices.Sorted(maps.Keys(*in.Roles))
		for i, e := range emails {
			if i == patchWordsPeople {
				out = append(out, fmt.Sprintf("and %d more role changes", len(emails)-i))
				break
			}
			if role := (*in.Roles)[e]; role == AppRoleTeam {
				out = append(out, "Give "+e+" their team role back")
			} else {
				out = append(out, "Give "+e+" the "+role+" role")
			}
		}
	}
	if len(out) == 0 {
		out = append(out, "its settings")
	}
	return out
}

// patchWordsPeople is how many people a held change's summary names
// before "and N more".
const patchWordsPeople = 5

// sleepWords is an app's sleep setting in words.
func sleepWords(s string) string {
	switch s {
	case "":
		return "the app's default"
	case "never":
		return "never"
	}
	return "after " + s
}

// reachWords is who can reach an app over the network, in words.
func reachWords(mode string, from []AllowEntry) string {
	if mode == "" || mode == AllowAnyone {
		return "any network"
	}
	if mode == model.AllowTunnel {
		return "only your private network"
	}
	if len(from) == 0 {
		return "no network"
	}
	nets := make([]string, len(from))
	for i, e := range from {
		nets[i] = e.CIDR
	}
	return "only " + strings.Join(nets, ", ")
}

// accessWords is who may open an app, in words.
func accessWords(access, scope string) string {
	switch {
	case access == model.AccessAnyone:
		return "anyone"
	case scope == model.MemberScopeListed:
		return "listed people only"
	}
	return "team only"
}

// hostsHold is the change a person's PUT /api/apps/{id}/extra-hosts is
// held as: a settings change, the next deploy applying it.
func hostsHold(_ *http.Request, body []byte, a App) (model.ChangeKind, string) {
	var in AppHostsInput
	_ = json.Unmarshal(body, &in)
	list := func(hosts []string) string { return cmp.Or(strings.Join(hosts, ", "), "none") }
	return model.ChangeKindSettings, "Change " + a.Name + "'s own domains: " + list(a.ExtraHosts) + " → " + list(in.ExtraHosts) + "."
}

// secretDeleteHold is the change a person's DELETE
// /api/apps/{id}/secrets/{name} is held as: the value stays until it is
// live. An app never placed has nothing running to protect: made at once.
func secretDeleteHold(r *http.Request, _ []byte, a App) (model.ChangeKind, string) {
	if neverPlaced(a) {
		return "", ""
	}
	return model.ChangeKindSettings, "Remove " + settingName(r.PathValue("name")) + " from " + a.Name + "'s settings."
}

// The building blocks' routes that change what they run with, held as
// app routes are. A block is its change's app: id "bundle:<name>", named
// by its title.
const (
	blockSecretPutRoute    = "PUT /api/secrets/{bundle}/{name}"
	blockSecretDeleteRoute = "DELETE /api/secrets/{bundle}/{name}"
	blockPatchRoute        = "PATCH /api/bundles/{name}"
)

// heldValuesBundle is where a held secret's value is kept, sealed, until
// its change goes live.
const heldValuesBundle = "held-values"

// blockSubject is the building block a secrets route (or, with "name",
// the bundles route) names, as its change's app.
func (g *Gateway) blockSubject(param string) func(ctx context.Context, r *http.Request) (App, error) {
	return func(_ context.Context, r *http.Request) (App, error) {
		name := r.PathValue(param)
		if !namePattern.MatchString(name) || name == heldValuesBundle {
			return App{}, refuse(http.StatusNotFound, "there is no building block by that name")
		}
		return App{ID: bundleSigninID(name), Name: blockTitle(name)}, nil
	}
}

// holdSecretValue keeps a held secret's value sealed and answers the body
// the change keeps instead: {"held": <ref>}.
func (g *Gateway) holdSecretValue(ctx context.Context, body []byte) ([]byte, error) {
	if g.secrets == nil {
		return nil, refuse(http.StatusServiceUnavailable, "this gateway has no secret store")
	}
	var in struct {
		Value string `json:"value"`
	}
	if json.Unmarshal(body, &in) != nil {
		return nil, refuse(http.StatusBadRequest, "the body must be {\"value\": ...}")
	}
	ref := randomHex(16)
	if err := g.secrets.Put(ctx, heldValuesBundle, ref, []byte(in.Value)); err != nil {
		return nil, asServerError("the value could not be kept until its change goes live", err)
	}
	return json.Marshal(map[string]string{"held": ref})
}

// dropHeldValue deletes the kept value of held call rp, if it has one.
func (g *Gateway) dropHeldValue(ctx context.Context, rp *model.ChangeReplay) {
	var in struct {
		Held string `json:"held"`
	}
	if rp == nil || rp.Route != blockSecretPutRoute || g.secrets == nil || json.Unmarshal(rp.Body, &in) != nil || in.Held == "" {
		return
	}
	_ = g.secrets.Delete(ctx, heldValuesBundle, in.Held)
}

// sweepHeldValues deletes the kept values no open change needs: its
// change ended without going live (rejected, cancelled, superseded,
// failed), or went live and its release's own delete did not get through.
// A value no change holds (the gateway stopped between keeping it and
// opening its change) goes once it is older than any change can stay
// open.
func (g *Gateway) sweepHeldValues(ctx context.Context) {
	if g.secrets == nil {
		return
	}
	refs, err := g.store.SecretAges(heldValuesBundle)
	if err != nil {
		return
	}
	for ref, at := range refs {
		st, found, err := g.store.HeldValueChangeState(blockSecretPutRoute, ref)
		switch {
		case err != nil:
			continue
		case found && !st.Open(), !found && g.now().Sub(at) > model.HeldValueOrphanAge:
			_ = g.secrets.Delete(ctx, heldValuesBundle, ref)
		}
	}
}

// heldSecretValue is the body a held secret's release makes the call
// with, and the kept value's ref, deleted once the call is made.
func (g *Gateway) heldSecretValue(ctx context.Context, body []byte) ([]byte, string, error) {
	var in struct {
		Held string `json:"held"`
	}
	if json.Unmarshal(body, &in) != nil || in.Held == "" || g.secrets == nil {
		return nil, "", errors.New("the held value is not there any more; set it again")
	}
	v, err := g.secrets.Get(ctx, heldValuesBundle, in.Held)
	if err != nil {
		return nil, "", errors.New("the held value is not there any more; set it again")
	}
	out, err := json.Marshal(map[string]string{"value": string(v)})
	return out, in.Held, err
}

// blockSecretHold is the change a person's write of a building block's
// secret is held as.
func blockSecretHold(r *http.Request, _ []byte, a App) (model.ChangeKind, string) {
	if r.Method == http.MethodDelete {
		return model.ChangeKindSettings, "Remove " + r.PathValue("name") + " from " + a.Name + "'s settings."
	}
	return model.ChangeKindSettings, "Set " + r.PathValue("name") + " in " + a.Name + "'s settings."
}

// blockPatchHold is the change a person's PATCH /api/bundles/{name} is
// held as: people's roles in the block.
func blockPatchHold(_ *http.Request, body []byte, a App) (model.ChangeKind, string) {
	var in struct {
		Roles map[string]string `json:"roles"`
	}
	_ = json.Unmarshal(body, &in)
	var words []string
	for _, e := range slices.Sorted(maps.Keys(in.Roles)) {
		if in.Roles[e] == AppRoleTeam {
			words = append(words, "Give "+e+" their team role back")
		} else {
			words = append(words, "Give "+e+" the "+in.Roles[e]+" role")
		}
	}
	return model.ChangeKindSettings, "Change " + a.Name + ": " + cmp.Or(strings.Join(words, "; "), "its roles") + "."
}

// deleteHold is the change a person's DELETE /api/apps/{id} is held as.
// Forgetting an app already removed is made at once: its removal went
// through its own change, and the record is all that is left.
func deleteHold(_ *http.Request, _ []byte, a App) (model.ChangeKind, string) {
	if a.State == "removed" {
		return "", ""
	}
	return model.ChangeKindRemove, "Forget " + a.Name + " and its values."
}
