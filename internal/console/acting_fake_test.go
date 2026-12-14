package console

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

// fakeActing is what the fake gateway saw of acting, and the change it
// answers a call with when hold is set.
type fakeActing struct {
	// seen is every write call: its method and path, and the acting it
	// carried (in the body or the header), nil when none.
	seen []fakeActingCall
	// hold, when set, makes every write call that carries acting answer
	// with these change fields (done:false); a 204 becomes a 202.
	hold map[string]any
	// old makes the fake a gateway from before acting: the guard
	// (checkActing) is off. gatewayAt sets it for an older release.
	old bool
	// requires makes the fake a gateway that requires acting: a call to
	// an acting route without it answers 428 acting_required. Every fake
	// gateway starts with it (newFakeGateway), unless it is old.
	requires bool
}

type fakeActingCall struct {
	Method, Path string
	Acting       *gateway.ChangeActing
	// Refused is a call the fake answered 428 acting_required (requires).
	Refused bool
	// Old is a call made while the fake was a gateway from before acting
	// (oldLocked): judged by the release at the time of the call, not by
	// a release the fake moved to later.
	Old bool
}

// serveActing records the call's acting, then serves it with next; a held
// call's answer gets hold's change fields.
func (g *fakeGateway) serveActing(next http.Handler, w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		next.ServeHTTP(w, r)
		return
	}
	var who *gateway.ChangeActing
	if h := r.Header.Get(gateway.ActingHeader); h != "" {
		who = &gateway.ChangeActing{}
		json.Unmarshal([]byte(h), who)
	}
	if r.Body != nil && r.Header.Get("Content-Type") == "application/json" {
		b, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(b))
		var body struct {
			Acting *gateway.ChangeActing `json:"acting"`
		}
		if json.Unmarshal(b, &body) == nil && body.Acting != nil {
			who = body.Acting
		}
		if who != nil && isActingRoute(r.Method, r.URL.Path) {
			// The fake's own handlers for these routes decode strictly
			// in places: they get the body without acting. The change
			// queue's routes read acting themselves, so keep it there.
			var m map[string]json.RawMessage
			json.Unmarshal(b, &m)
			delete(m, "acting")
			b, _ = json.Marshal(m)
			r.Body = io.NopCloser(bytes.NewReader(b))
			r.ContentLength = int64(len(b))
		}
	}
	// The fake's handlers that record acting read it here (actingOfCall).
	r = r.WithContext(context.WithValue(r.Context(), fakeActingKey{}, who))
	g.mu.Lock()
	old := g.oldLocked()
	hold, requires := g.act.hold, g.act.requires && !old
	refuse := requires && who == nil && isActingRoute(r.Method, r.URL.Path)
	g.act.seen = append(g.act.seen, fakeActingCall{r.Method, r.URL.Path, who, refuse, old})
	g.mu.Unlock()
	if refuse {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusPreconditionRequired)
		io.WriteString(w, `{"error":"acting_required","message":"say for whom this call is made"}`)
		return
	}
	if who == nil || hold == nil || !isActingRoute(r.Method, r.URL.Path) {
		next.ServeHTTP(w, r)
		return
	}
	rec := httptest.NewRecorder()
	next.ServeHTTP(rec, r)
	if rec.Code < 200 || rec.Code > 299 {
		for k, v := range rec.Header() {
			w.Header()[k] = v
		}
		w.WriteHeader(rec.Code)
		w.Write(rec.Body.Bytes())
		return
	}
	m := map[string]any{}
	json.Unmarshal(rec.Body.Bytes(), &m)
	if envRoute.MatchString(r.URL.Path) {
		// An environment's answer says its change as an object
		// (AppEnv.Change), as the gateway's does.
		m["change"] = map[string]any{"change": hold["change"], "state": hold["state"], "state_words": hold["state_words"], "goes_live_at": hold["goes_live_at"]}
	} else {
		for k, v := range hold {
			m[k] = v
		}
		m["done"] = false
	}
	code := rec.Code
	if code == http.StatusNoContent {
		code = http.StatusAccepted
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(m)
}

type fakeActingKey struct{}

// actingOfCall is the acting the call r carried, as serveActing read it
// (its body's field is taken out before the fake's handlers see it).
func actingOfCall(r *http.Request) *gateway.ChangeActing {
	a, _ := r.Context().Value(fakeActingKey{}).(*gateway.ChangeActing)
	return a
}

// actingSeen is a copy of the write calls the fake saw.
func (g *fakeGateway) actingSeen() []fakeActingCall {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.act.seen)
}

// holdCalls makes the fake answer every call that carries acting as held
// as change n, scheduled at goesLive when it is not "".
func (g *fakeGateway) holdCalls(n int64, goesLive string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.act.hold = map[string]any{"change": n, "state": "waiting_approval", "state_words": "waiting for approval"}
	if goesLive != "" {
		g.act.hold["state"], g.act.hold["state_words"], g.act.hold["goes_live_at"] = "scheduled", "scheduled", goesLive
	}
}

// isActingRoute is the client's list of the routes that take acting: one
// list, the client's.
func isActingRoute(method, path string) bool { return client.ActingRoute(method, path) }

// envRoute is a component environment's save routes, whose answer is the
// environment.
var envRoute = regexp.MustCompile(`^/api/apps/[^/]+/env(/use)?$`)

// guardActing fails t, at its end, for every call to an acting route that
// went without acting, unless the fake was an older gateway at that call (Old). Every
// fake gateway has it (newFakeGateway): no call the console makes, for a
// person or for itself, may reach those routes without saying for whom.
func (g *fakeGateway) guardActing(t *testing.T) {
	t.Cleanup(func() { g.checkActing(t) })
}

// checkActing reports each call to an acting route that went without
// acting.
func (g *fakeGateway) checkActing(t interface{ Errorf(string, ...any) }) {
	for _, c := range g.actingSeen() {
		if c.Acting == nil && !c.Refused && !c.Old && isActingRoute(c.Method, c.Path) {
			t.Errorf("%s %s went without acting, on a gateway that takes it", c.Method, c.Path)
		}
	}
}

// oldLocked reports whether the fake is a gateway from before acting:
// set so (old), or saying it runs an older release. g.mu is held.
func (g *fakeGateway) oldLocked() bool {
	return g.act.old || (g.info.Version != "" && !versionAtLeast(g.info.Version, minActingGatewayVersion))
}

// setActing sets the fake's old and requires (fakeActing).
func (g *fakeGateway) setActing(old, requires bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.act.old, g.act.requires = old, requires
}
