package console

import (
	"bytes"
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
	// own, while set, marks write calls as the console's own: the
	// guard (requireActing) lets them go without acting.
	own bool
}

type fakeActingCall struct {
	Method, Path string
	Acting       *gateway.ChangeActing
	Own          bool
}

// serveActing records the call's acting, then serves it with next; a held
// call's answer gets hold's change fields.
func (g *fakeGateway) serveActing(next http.Handler, w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		next.ServeHTTP(w, r)
		return
	}
	var who *gateway.ChangeActing
	if h := r.Header.Get(client.ActingHeader); h != "" {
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
	g.mu.Lock()
	g.act.seen = append(g.act.seen, fakeActingCall{r.Method, r.URL.Path, who, g.act.own})
	hold := g.act.hold
	g.mu.Unlock()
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
	for k, v := range hold {
		m[k] = v
	}
	m["done"] = false
	code := rec.Code
	if code == http.StatusNoContent {
		code = http.StatusAccepted
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(m)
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

// actingRoutes are the gateway routes that take acting
// (gateway/client/acting.go), as method and path patterns.
var actingRoutes = []struct {
	method string
	path   *regexp.Regexp
}{
	{"POST", regexp.MustCompile(`^/api/installs$`)},
	{"PATCH", regexp.MustCompile(`^/api/apps/[^/]+$`)},
	{"DELETE", regexp.MustCompile(`^/api/apps/[^/]+$`)},
	{"POST", regexp.MustCompile(`^/api/apps/[^/]+/upgrade$`)},
	{"PATCH", regexp.MustCompile(`^/api/apps/[^/]+/env$`)},
	{"POST", regexp.MustCompile(`^/api/apps/[^/]+/env/use$`)},
	{"PUT", regexp.MustCompile(`^/api/apps/[^/]+/secrets/[^/]+$`)},
	{"POST", regexp.MustCompile(`^/api/templates/install(-files)?$`)},
}

func isActingRoute(method, path string) bool {
	for _, rt := range actingRoutes {
		if rt.method == method && rt.path.MatchString(path) {
			return true
		}
	}
	return false
}

// requireActing fails t, at its end, for every call to an acting route
// that went without acting, unless it was marked the console's own
// (asOwn). Tests whose gateway takes acting (gatewayAt) get it: no call
// a person makes from a console page may reach those routes as the
// operator's.
func (g *fakeGateway) requireActing(t *testing.T) {
	t.Cleanup(func() { g.checkActing(t) })
}

// checkActing reports each call to an acting route that went without
// acting and was not the console's own.
func (g *fakeGateway) checkActing(t interface{ Errorf(string, ...any) }) {
	for _, c := range g.actingSeen() {
		if c.Acting == nil && !c.Own && isActingRoute(c.Method, c.Path) {
			t.Errorf("%s %s went without acting, on a gateway that takes it", c.Method, c.Path)
		}
	}
}

// asOwn runs fn with its calls marked as the console's own.
func (g *fakeGateway) asOwn(fn func()) {
	g.mu.Lock()
	g.act.own = true
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		g.act.own = false
		g.mu.Unlock()
	}()
	fn()
}
