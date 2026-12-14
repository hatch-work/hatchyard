package console

import (
	"encoding/json"
	"net/http"
	"slices"
	"strconv"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// fakeChangeRoutes is the fake gateway's change queue (/api/changes,
// /api/change-policy, PATCH /api/keys/{name}), under the gateway's mu. It
// keeps the agreed contract: a policy from an older version, or another
// one at the same version, is 409 stale; a decision needs acting.
type fakeChangeRoutes struct {
	// policy is what the server holds, nil before the first PUT; puts are
	// every PUT's body; none leaves the routes out, as a gateway older
	// than the change queue.
	policy *model.ChangePolicy
	puts   []model.ChangePolicy
	none   bool
	// refusePolicy, when set, refuses every PUT with 400 and it.
	refusePolicy string
	// changes are the queue, by number.
	changes []model.Change
	events  map[int64][]model.ChangeEvent
	// decisions are every decision POST as "<n> <decision>", with its
	// body in bodies; refuse, when set, refuses them with 403 and it.
	decisions []string
	bodies    []map[string]any
	refuse    string
	// keyPatches are every PATCH /api/keys/{name}, by name.
	keyPatches []fakeKeyPatch
	// listQs are the queries of GET /api/changes.
	listQs []string
	// failGet, when set, answers every GET /api/changes/{n} with 500.
	failGet bool
}

// fakeKeyPatch is one PATCH /api/keys/{name} the fake got.
type fakeKeyPatch struct {
	Name  string
	Patch gateway.KeyChangePatch
}

// addChange puts ch on the fake's queue.
func (g *fakeGateway) addChange(ch model.Change, evs ...model.ChangeEvent) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.chg.changes = append(g.chg.changes, ch)
	if g.chg.events == nil {
		g.chg.events = map[int64][]model.ChangeEvent{}
	}
	g.chg.events[ch.Number] = evs
}

// policyPuts is a copy of the policies the fake was sent.
func (g *fakeGateway) policyPuts() []model.ChangePolicy {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.chg.puts)
}

// changeDecisions is a copy of the decisions the fake was sent.
func (g *fakeGateway) changeDecisions() ([]string, []map[string]any) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.chg.decisions), slices.Clone(g.chg.bodies)
}

// keyPatches is a copy of the key patches the fake got.
func (g *fakeGateway) keyPatches() []fakeKeyPatch {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.chg.keyPatches)
}

func (g *fakeGateway) changeRoutes(mux *http.ServeMux, authed func(http.HandlerFunc) http.HandlerFunc) {
	writeJSON := func(w http.ResponseWriter, status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	refuse := func(w http.ResponseWriter, status int, msg string) {
		writeJSON(w, status, map[string]string{"error": msg})
	}
	// locked runs h under mu, or answers 404 while the routes are left out.
	locked := func(h http.HandlerFunc) http.HandlerFunc {
		return authed(func(w http.ResponseWriter, r *http.Request) {
			g.mu.Lock()
			defer g.mu.Unlock()
			if g.chg.none {
				refuse(w, http.StatusNotFound, "there is no such route")
				return
			}
			h(w, r)
		})
	}
	find := func(r *http.Request) *model.Change {
		n, _ := strconv.ParseInt(r.PathValue("n"), 10, 64)
		for i := range g.chg.changes {
			if g.chg.changes[i].Number == n {
				return &g.chg.changes[i]
			}
		}
		return nil
	}
	mux.HandleFunc("PUT /api/change-policy", locked(func(w http.ResponseWriter, r *http.Request) {
		var in model.ChangePolicy
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&in); err != nil {
			refuse(w, http.StatusBadRequest, "bad body: "+err.Error())
			return
		}
		if g.chg.refusePolicy != "" {
			refuse(w, http.StatusBadRequest, g.chg.refusePolicy)
			return
		}
		if err := gateway.CheckChangePolicy(in); err != nil {
			refuse(w, http.StatusBadRequest, err.Error())
			return
		}
		g.chg.puts = append(g.chg.puts, in)
		if have := g.chg.policy; have != nil && !(in.Version == have.Version && in.ContentHash == have.ContentHash) && in.Version <= have.Version {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "stale", "have": have.Version})
			return
		}
		g.chg.policy = &in
		writeJSON(w, http.StatusOK, in)
	}))
	mux.HandleFunc("GET /api/change-policy", locked(func(w http.ResponseWriter, r *http.Request) {
		if g.chg.policy == nil {
			writeJSON(w, http.StatusOK, model.DefaultChangePolicy())
			return
		}
		writeJSON(w, http.StatusOK, g.chg.policy)
	}))
	mux.HandleFunc("GET /api/changes", locked(func(w http.ResponseWriter, r *http.Request) {
		g.chg.listQs = append(g.chg.listQs, r.URL.RawQuery)
		all := r.URL.Query().Get("state") == model.ChangeListAll
		out := gateway.ChangeList{Changes: []model.Change{}}
		for i := len(g.chg.changes) - 1; i >= 0; i-- {
			if ch := g.chg.changes[i]; (all || ch.State.Open()) && (r.URL.Query().Get("app") == "" || r.URL.Query().Get("app") == ch.AppName) {
				out.Changes = append(out.Changes, ch)
			}
		}
		writeJSON(w, http.StatusOK, out)
	}))
	mux.HandleFunc("GET /api/changes/{n}", locked(func(w http.ResponseWriter, r *http.Request) {
		if g.chg.failGet {
			refuse(w, http.StatusInternalServerError, "The change queue could not be read.")
			return
		}
		ch := find(r)
		if ch == nil {
			refuse(w, http.StatusNotFound, "There is no such change.")
			return
		}
		evs := g.chg.events[ch.Number]
		if evs == nil {
			evs = []model.ChangeEvent{}
		}
		writeJSON(w, http.StatusOK, gateway.ChangeView{Change: *ch, Events: evs})
	}))
	for _, d := range model.ChangeDecisions {
		mux.HandleFunc("POST /api/changes/{n}/"+string(d), locked(func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["acting"] == nil {
				refuse(w, http.StatusBadRequest, "acting is required")
				return
			}
			ch := find(r)
			if ch == nil {
				refuse(w, http.StatusNotFound, "There is no such change.")
				return
			}
			g.chg.decisions = append(g.chg.decisions, r.PathValue("n")+" "+string(d))
			g.chg.bodies = append(g.chg.bodies, body)
			if g.chg.refuse != "" {
				refuse(w, http.StatusForbidden, g.chg.refuse)
				return
			}
			switch d {
			case model.ChangeApprove:
				ch.State = model.ChangeScheduled
			case model.ChangeDecline:
				ch.State = model.ChangeDeclined
			case model.ChangeCancel:
				ch.State = model.ChangeCancelled
			case model.ChangeGoLiveNow:
				ch.State = model.ChangeGoingLive
			}
			writeJSON(w, http.StatusOK, ch)
		}))
	}
	mux.HandleFunc("PATCH /api/keys/{name}", locked(func(w http.ResponseWriter, r *http.Request) {
		var p gateway.KeyChangePatch
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&p); err != nil {
			refuse(w, http.StatusBadRequest, "bad body: "+err.Error())
			return
		}
		name := r.PathValue("name")
		for i := range g.keys {
			k := &g.keys[i]
			if k.Name != name || k.Revoked {
				continue
			}
			g.chg.keyPatches = append(g.chg.keyPatches, fakeKeyPatch{Name: name, Patch: p})
			if p.Owner != nil {
				k.Owner = *p.Owner
			}
			if p.ChangeMode != nil {
				k.ChangeMode = *p.ChangeMode
			}
			if p.ChangeApps != nil {
				k.ChangeApps = *p.ChangeApps
			}
			if p.ChangeApproverSet != nil {
				k.ChangeApproverSet = *p.ChangeApproverSet
			}
			if p.MayApprove != nil {
				k.MayApprove = *p.MayApprove
			}
			writeJSON(w, http.StatusOK, k)
			return
		}
		refuse(w, http.StatusNotFound, "there is no active key named "+name)
	}))
}
