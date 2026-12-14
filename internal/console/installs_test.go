package console

import (
	"cmp"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// fakeGateway is an httptest gateway with the routes the console reads. It
// accepts only its own operator key.
type fakeGateway struct {
	// act records acting and answers held calls (acting_test.go).
	act       fakeActing
	t         *testing.T
	srv       *httptest.Server
	key       string
	installID string
	bundles   []gateway.Bundle
	requests  []gateway.InstallRequest
	hits      atomic.Int64
	mu        sync.Mutex
	authSeen  []string // Authorization headers seen, for redirect tests
	paths     []string
	queued    []gateway.InstallInput
	refuse    int // when set, POST /api/installs answers this status
	// proposals, when not nil under mu, is what GET
	// /api/admin/gitea-proposals answers; nil answers 404, as a gateway
	// older than the route does.
	proposals []gateway.GiteaProposal
	refuseMsg string
	// refuseReason, when set, is the reason code of that refusal.
	refuseReason string
	// refuseBundle, when set, limits refuse to requests for that bundle.
	refuseBundle string
	// queueDelay, when set under mu, holds POST /api/installs that long
	// before taking the request, and drops it if the caller gave up;
	// with queueKept the request is taken first, so only the reply is
	// late, as when it is lost.
	queueDelay time.Duration
	queueKept  bool
	// keys, calls and scans pages
	keys    []gateway.Key
	keyReqs []gateway.Key // name and grants of each create request
	// holdChange, when set, holds each app request asked as a person
	// under that change, as a workspace whose rules need approval does.
	holdChange int64
	// appDeleteHold, when set, holds DELETE /api/apps/{id} asked as a
	// person under this change (202), the app kept.
	appDeleteHold int64
	// queuedActing is each install request's acting (nil for none).
	queuedActing []*gateway.ChangeActing
	// overviewKeys are the observer keys the overview made (not in
	// keyReqs); observers holds their plain values, which the fake accepts
	// on the observer routes only, like a real gateway.
	overviewKeys []gateway.Key
	observers    map[string]bool
	// mcp, when set, serves /mcp for observer keys.
	mcp http.Handler
	// slow, when set, delays every answer that long.
	slow time.Duration
	// down, when set under mu, is the status every answer has, as from a
	// proxy in front of a gateway that is not up.
	down int
	// noAppsAPI, when set under mu, answers 404 for the apps list, like a
	// gateway from before apps.
	noAppsAPI  bool
	keyRefuse  string // when set, POST /api/keys answers 400 with this
	revoked    []string
	revokeFail bool  // DELETE /api/keys answers 502
	keysFail   int   // when set under mu, GET /api/keys answers this status
	keyTTLs    []int // expires_in_seconds of each create request
	// overviewTTLs are the expires_in_seconds of the overview keys.
	overviewTTLs []int
	calls        []gateway.Call
	scans        []gateway.Scan
	scanQueries  []string // the query of each /api/scans/latest read
	callsLimit   string
	// retainDays is the RetainDays GET /api/calls/stats answers (default
	// 7); statsFail, when set, is the status that route answers instead.
	retainDays int
	statsFail  int
	// siteHook, when set under mu, answers the site routes.
	siteHook http.HandlerFunc
	// apps
	apps      []gateway.App
	appInputs []gateway.AppInput
	appRefuse int // when set, POST /api/apps answers this status
	// appRefuseName, when set, refuses POST /api/apps for that name only.
	appRefuseName string
	// roomRefuse, when set, refuses POST /api/apps/room with this (409),
	// for roomReason (default no_room); rooms are the room checks asked.
	// noRoomRoute answers 405 for the route, as a gateway from before room
	// checks does.
	roomRefuse  string
	roomReason  string
	rooms       []gateway.RoomInput
	noRoomRoute bool
	// appRefuseReason, when set, refuses POST /api/apps with 409, this
	// reason code and appRefuseText.
	appRefuseReason, appRefuseText string
	secretPuts                     []secretPut
	secretDels                     []string // <app>/<name>
	appDeletes                     []string
	// putFailAfter, when set to n, lets n-1 more secret PUTs through and
	// fails the next ones; appDeleteRefuse fails DELETE /api/apps/{id}.
	putFailAfter    int
	appDeleteRefuse int
	// hostSets are the lists PUT /api/apps/{id}/extra-hosts got.
	hostSets [][]string
	// allowSets are the changes PATCH /api/apps/{id} got to who can reach
	// an app ("<mode> <cidr>,<cidr>"); allowRefuse, when set, refuses them
	// with 400 and this sentence.
	allowSets   []string
	allowRefuse string
	// allowStopped, when set, refuses them as a stopped app's.
	allowStopped bool
	// accessSets are the changes PATCH /api/apps/{id} got to who may open
	// an app ("access=members scope=listed members=1,2", "add=3",
	// "remove=3": the parts sent); accessNoDoor,
	// when set, refuses access "members" as a server without a door client.
	accessSets   []string
	accessNoDoor bool
	// reveals counts admin logins given out.
	reveals int
	// setupBy lists who setup sessions were made for; setupURL, when set,
	// is the link the fake answers with.
	setupBy  []string
	setupURL string
	// setupLive is the stack's live setup session (GET /api/setup-session).
	setupLive *gateway.SetupSession
	// backups is GET /api/backups; backupKey the key waiting to be taken.
	backups   gateway.BackupStatus
	backupKey *gateway.BackupKey
	// problems is GET /api/health/problems; problemsStatus, when set, is
	// the status that route answers instead, and noProblems leaves the
	// route out, like a gateway older than it.
	problems       []gateway.Problem
	problemsStatus int
	noProblems     bool
	// logs is GET /api/logs/recent (newest first); logsStatus, when set,
	// is the status it answers instead, noLogs leaves the route out, and
	// logQueries are the level=..&limit=.. each request asked.
	logs       []gateway.LogEntry
	logsStatus int
	noLogs     bool
	logQueries []string
	// appLogs is GET /api/apps/{id}/logs by app id, and appLogQs the
	// queries it was asked; appLogsStatus, when set, is the status it
	// answers instead, and noAppLogs leaves out it and the stream, like a
	// gateway older than them.
	appLogs       map[string]gateway.AppLogs
	appLogsStatus int
	noAppLogs     bool
	appLogQs      []url.Values
	// streamEvents are the SSE events GET /api/apps/{id}/logs/stream
	// sends, each a whole event; streamHold keeps it open
	// after them until the request ends; streamStatus, when set, refuses
	// it. streamEnded gets one value each time a stream's request ends.
	streamEvents []string
	streamHold   bool
	streamStatus int
	streamEnded  chan struct{}
	// traffic is GET /api/apps/{id}/traffic by "<id> <window>";
	// noTraffic leaves the route out, and trafficWindows are the windows
	// asked.
	traffic        map[string]gateway.AppTraffic
	noTraffic      bool
	trafficWindows []string
	// v038 makes the fake answer like a v0.3.8 gateway: call numbers take
	// days, group=key and exclude=internal (internalKeys are the keys
	// that count as internal besides the operator's and the agent's),
	// calls/page takes exclude=internal, and logs take download=1 (up to
	// 10000 lines as text; logsTruncated sets X-Log-Truncated). Without
	// it they are ignored, and a download's tail of 10000 is refused with
	// 400, as an older gateway does. statsQs and pageQs are the queries
	// the two call routes were asked.
	v038          bool
	now           func() time.Time // the day for days=; nil: the real clock
	internalKeys  map[string]bool
	logsTruncated bool
	statsQs       []url.Values
	pageQs        []url.Values
	// controlCalls are the POST /api/apps/{id}/restart, /stop and /start
	// the fake answered, as "<action> <id>"; controlRefuse, when its
	// status is set, is the answer they get instead. noControl leaves the
	// routes out, like a gateway older than them.
	controlCalls  []string
	controlRefuse controlRefusal
	noControl     bool
	// info, when any field is set under mu, is what GET /api/install
	// answers besides the id, as a v0.3.11 gateway does; unset, the
	// answer is the id alone, as from an older gateway.
	info gateway.InstallInfo
	// signIn is personal sign-in and roles by app id, or "bundle:<name>"
	// for a building block (appsignin_test.go); none leaves the fields
	// out, like a gateway older than them.
	signIn map[string]*fakeSignIn
	// env is the environment routes and team settings (appenv_fake_test.go).
	env fakeEnvRoutes
	// chg is the change queue (changequeue_fake_test.go).
	chg fakeChangeRoutes
	// net is the private network (network_fake_test.go).
	net fakeNetRoutes
	// incidents is GET /api/incidents; noIncidents leaves the route out,
	// like a gateway older than the uptime probe.
	incidents   []gateway.Incident
	noIncidents bool
}

// controlRefusal is how the fake refuses an app control: the status and,
// for a 409, the reason and the apps that use the app.
type controlRefusal struct {
	status int
	reason string
	usedBy []string
}

// internal reports whether a call's key counts as internal to a v0.3.8
// gateway's exclude=internal.
func (g *fakeGateway) internal(key string) bool {
	return key == "" || key == gateway.OperatorGrant || key == gateway.AgentKeyName || strings.HasPrefix(key, overviewKeyPrefix) || g.internalKeys[key]
}

// fakeAdminPassword is the admin password the fake reveals.
const fakeAdminPassword = "fake-admin-password-0123456789abcd"

// secretPut is one PUT /api/apps/{id}/secrets/{name} the fake saw.
type secretPut struct {
	App, Name, Value string
}

func newFakeGateway(t *testing.T, key, installID string) *fakeGateway {
	g := &fakeGateway{t: t, key: key, installID: installID, observers: map[string]bool{}}
	g.bundles = []gateway.Bundle{{Name: "gitea", Revision: 3}, {Name: "plane", Revision: 1}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok\n")) })
	authed := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer "+g.key {
				w.WriteHeader(http.StatusUnauthorized)
				json.NewEncoder(w).Encode(map[string]string{"error": "that key is not valid"})
				return
			}
			h(w, r)
		}
	}
	// readable is a route an observer key may also read.
	readable := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			g.mu.Lock()
			ok := g.observers[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
			g.mu.Unlock()
			if ok {
				h(w, r)
				return
			}
			authed(h)(w, r)
		}
	}
	// The site routes (sites_upload_test.go): siteHook answers them, or 404.
	for _, p := range []string{"POST /api/templates/install", "POST /api/templates/install-files", "POST /api/sites/upload-files"} {
		mux.HandleFunc(p, authed(func(w http.ResponseWriter, r *http.Request) {
			g.mu.Lock()
			h := g.siteHook
			g.mu.Unlock()
			if h == nil {
				http.NotFound(w, r)
				return
			}
			h(w, r)
		}))
	}
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		ok := g.observers[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
		h := g.mcp
		g.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if h == nil {
			http.NotFound(w, r)
			return
		}
		h.ServeHTTP(w, r)
	})
	writeJSON := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(v)
	}
	mux.HandleFunc("GET /api/install", readable(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		info := g.info
		g.mu.Unlock()
		if info.VisibleDays == 0 && info.RetainDays == 0 && info.MaxSize == "" && info.Version == "" && info.Domain == "" {
			writeJSON(w, map[string]string{"id": g.installID})
			return
		}
		info.ID = g.installID
		writeJSON(w, info)
	}))
	mux.HandleFunc("GET /api/admin/gitea-proposals", authed(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		ps := g.proposals
		g.mu.Unlock()
		if ps == nil {
			w.WriteHeader(http.StatusNotFound)
			json.NewEncoder(w).Encode(map[string]string{"error": "there is no such route"})
			return
		}
		writeJSON(w, gateway.GiteaProposals{Proposals: ps})
	}))
	mux.HandleFunc("GET /api/bundles", readable(func(w http.ResponseWriter, r *http.Request) { writeJSON(w, g.bundles) }))
	mux.HandleFunc("GET /api/backups", authed(func(w http.ResponseWriter, r *http.Request) { writeJSON(w, g.backups) }))
	mux.HandleFunc("POST /api/backups/key/take", authed(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.backupKey == nil {
			w.WriteHeader(http.StatusNotFound)
			json.NewEncoder(w).Encode(map[string]string{"error": "no key is waiting"})
			return
		}
		writeJSON(w, g.backupKey)
		g.backupKey = nil
	}))
	mux.HandleFunc("GET /api/health/problems", authed(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.noProblems {
			http.NotFound(w, r)
			return
		}
		if g.problemsStatus != 0 {
			w.WriteHeader(g.problemsStatus)
			json.NewEncoder(w).Encode(map[string]string{"error": "the health check is not available"})
			return
		}
		out := g.problems
		if out == nil {
			out = []gateway.Problem{}
		}
		writeJSON(w, out)
	}))
	mux.HandleFunc("GET /api/logs/recent", authed(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.noLogs {
			http.NotFound(w, r)
			return
		}
		q := r.URL.Query()
		g.logQueries = append(g.logQueries, "level="+q.Get("level")+"&limit="+q.Get("limit"))
		if g.logsStatus != 0 {
			w.WriteHeader(g.logsStatus)
			json.NewEncoder(w).Encode(map[string]string{"error": "the log is not available"})
			return
		}
		out := []gateway.LogEntry{}
		for _, e := range g.logs {
			if q.Get("level") == "warn" || e.Level == "error" {
				out = append(out, e)
			}
		}
		writeJSON(w, out)
	}))
	mux.HandleFunc("GET /api/installs", authed(func(w http.ResponseWriter, r *http.Request) {
		if l := r.URL.Query().Get("limit"); l != "20" && l != "100" {
			t.Errorf("the console asked for limit %q, want 20 or 100", l)
		}
		out := g.requests
		if out == nil {
			out = []gateway.InstallRequest{}
		}
		writeJSON(w, out)
	}))
	mux.HandleFunc("POST /api/installs", authed(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var in gateway.InstallInput
		json.Unmarshal(raw, &in)
		var who struct {
			Acting *gateway.ChangeActing `json:"acting"`
		}
		json.Unmarshal(raw, &who)
		if who.Acting == nil {
			who.Acting = actingOfCall(r)
		}
		g.mu.Lock()
		g.queuedActing = append(g.queuedActing, who.Acting)
		delay, kept := g.queueDelay, g.queueKept
		g.mu.Unlock()
		if delay > 0 && !kept {
			time.Sleep(delay)
			if r.Context().Err() != nil {
				return
			}
		}
		if delay > 0 && kept {
			// Runs after the unlock below: the reply is held, not the fake.
			defer time.Sleep(delay)
		}
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.refuse != 0 && (g.refuseBundle == "" || g.refuseBundle == in.Bundle) {
			w.WriteHeader(g.refuse)
			json.NewEncoder(w).Encode(map[string]string{"error": g.refuseMsg, "reason": g.refuseReason})
			return
		}
		g.queued = append(g.queued, in)
		req := gateway.InstallRequest{ID: "req" + strings.Repeat("a", 5) + string(rune('0'+len(g.queued))), Kind: in.Kind, Action: in.Action, Bundle: in.Bundle, App: in.App, Version: in.Version, Set: in.Set, RequestedBy: in.RequestedBy, State: "pending"}
		if g.holdChange != 0 && who.Acting != nil && (in.Kind == "recipe" || in.Kind == "template") {
			req.State, req.ChangeID = "held", g.holdChange
		}
		if in.Kind == "recipe" {
			for _, a := range g.apps {
				if a.ID == in.App {
					req.Recipe = a.Recipe + "@" + a.RecipeVersion
				}
			}
		}
		g.requests = append(g.requests, req)
		w.WriteHeader(http.StatusCreated)
		writeJSON(w, req)
	}))
	mux.HandleFunc("POST /api/keys", authed(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Name   string   `json:"name"`
			Grants []string `json:"grants"`
			TTL    int      `json:"expires_in_seconds"`
			Owner  string   `json:"owner"`
			Mode   string   `json:"change_mode"`
		}
		json.NewDecoder(r.Body).Decode(&in)
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.keyRefuse != "" {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]string{"error": g.keyRefuse})
			return
		}
		if slices.Contains(in.Grants, gateway.ObserverGrant) {
			g.overviewKeys = append(g.overviewKeys, gateway.Key{Name: in.Name, Grants: in.Grants})
			g.overviewTTLs = append(g.overviewTTLs, in.TTL)
		} else {
			g.keyReqs = append(g.keyReqs, gateway.Key{Name: in.Name, Grants: in.Grants, Owner: in.Owner, ChangeMode: in.Mode})
			g.keyTTLs = append(g.keyTTLs, in.TTL)
		}
		g.keys = append(g.keys, gateway.Key{Name: in.Name, Grants: in.Grants})
		w.WriteHeader(http.StatusCreated)
		// A fresh random key each time, so the response scanner can tell
		// one key's responses from another's across the whole test run.
		fresh, err := randomToken()
		if err != nil {
			t.Error(err)
		}
		if slices.Contains(in.Grants, gateway.ObserverGrant) {
			g.observers["hy_CLIENTKEY"+fresh] = true
		}
		writeJSON(w, map[string]any{"key": "hy_CLIENTKEY" + fresh, "name": in.Name, "grants": in.Grants})
	}))
	mux.HandleFunc("GET /api/keys", authed(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		fail := g.keysFail
		g.mu.Unlock()
		if fail != 0 {
			http.Error(w, "no", fail)
			return
		}
		out := g.keys
		if out == nil {
			out = []gateway.Key{}
		}
		writeJSON(w, out)
	}))
	mux.HandleFunc("DELETE /api/keys/{name}", authed(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.revokeFail {
			w.WriteHeader(http.StatusBadGateway)
			json.NewEncoder(w).Encode(map[string]string{"error": "the fake is down"})
			return
		}
		g.revoked = append(g.revoked, r.PathValue("name"))
		for i := range g.keys {
			if g.keys[i].Name == r.PathValue("name") {
				g.keys[i].Revoked = true
			}
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	mux.HandleFunc("GET /api/calls", readable(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		g.callsLimit = r.URL.Query().Get("limit")
		g.mu.Unlock()
		out := g.calls
		if out == nil {
			out = []gateway.Call{}
		}
		writeJSON(w, out)
	}))
	// GET /api/calls/page is g.calls of one bundle since a time, in one
	// page, like the gateway.
	mux.HandleFunc("GET /api/calls/page", readable(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		q := r.URL.Query()
		g.pageQs = append(g.pageQs, q)
		since, _ := time.Parse(time.RFC3339, q.Get("since"))
		exclude := g.v038 && q.Get("exclude") == "internal"
		out := gateway.CallPage{InstallID: g.installID, Calls: []gateway.Call{}}
		for _, c := range g.calls {
			if exclude && g.internal(c.KeyName) {
				continue
			}
			if (q.Get("bundle") == "" || c.Bundle == q.Get("bundle")) && !c.At.Before(since) {
				out.Calls = append(out.Calls, c)
			}
		}
		writeJSON(w, out)
	}))
	// GET /api/calls/stats sums g.calls for the key (key or client) since
	// a time, per tool and per day (UTC), like the gateway.
	mux.HandleFunc("GET /api/calls/stats", readable(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		fail, retain, v038 := g.statsFail, cmp.Or(g.retainDays, 7), g.v038
		q := r.URL.Query()
		g.statsQs = append(g.statsQs, q)
		g.mu.Unlock()
		if fail != 0 {
			w.WriteHeader(fail)
			return
		}
		key := cmp.Or(q.Get("key"), q.Get("client"))
		var since time.Time
		if s := q.Get("since"); s != "" {
			since, _ = time.Parse(time.RFC3339, s)
		}
		out := gateway.CallStats{RetainDays: retain, Tools: []gateway.ToolCounts{}, Days: []gateway.DayCounts{}}
		exclude, group := false, false
		if v038 {
			exclude, group = q.Get("exclude") == "internal", q.Get("group") == "key"
			if n, err := strconv.Atoi(q.Get("days")); err == nil && n > 0 {
				y, m, d := time.Now().UTC().Date()
				if g.now != nil {
					y, m, d = g.now().UTC().Date()
				}
				since, out.Daily = time.Date(y, m, d, 0, 0, 0, 0, time.UTC).AddDate(0, 0, -(n-1)), true
			}
			if group {
				out.Keys = []gateway.KeyCounts{}
			}
		}
		type dayTool struct{ day, tool string }
		days := map[dayTool]int64{}
		keys := map[string]int64{}
		keyDays := map[[2]string]int64{}
		g.mu.Lock()
		for _, c := range g.calls {
			if (key != "" && c.KeyName != key) || c.At.Before(since) || (exclude && g.internal(c.KeyName)) {
				continue
			}
			out.Totals.Calls++
			day := c.At.UTC().Format(time.DateOnly)
			days[dayTool{day, c.Tool}]++
			keys[c.KeyName]++
			keyDays[[2]string{day, c.KeyName}]++
		}
		g.mu.Unlock()
		for k, n := range days {
			out.Days = append(out.Days, gateway.DayCounts{Day: k.day, Tool: k.tool, CallCounts: gateway.CallCounts{Calls: n}})
		}
		if group {
			for k, n := range keys {
				out.Keys = append(out.Keys, gateway.KeyCounts{Key: k, Kind: gateway.KeyKindMember, CallCounts: gateway.CallCounts{Calls: n}})
			}
			for k, n := range keyDays {
				out.KeyDays = append(out.KeyDays, gateway.KeyDayCounts{Day: k[0], Key: k[1], CallCounts: gateway.CallCounts{Calls: n}})
			}
		}
		writeJSON(w, out)
	}))
	mux.HandleFunc("POST /api/apps/room", authed(func(w http.ResponseWriter, r *http.Request) {
		var in gateway.RoomInput
		json.NewDecoder(r.Body).Decode(&in)
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.noRoomRoute {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		g.rooms = append(g.rooms, in)
		if g.roomRefuse != "" {
			w.WriteHeader(http.StatusConflict)
			json.NewEncoder(w).Encode(map[string]string{"error": g.roomRefuse, "reason": cmp.Or(g.roomReason, gateway.ReasonNoRoom)})
			return
		}
		writeJSON(w, map[string]bool{"fits": true})
	}))
	mux.HandleFunc("POST /api/apps", authed(func(w http.ResponseWriter, r *http.Request) {
		var in gateway.AppInput
		json.NewDecoder(r.Body).Decode(&in)
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.appRefuseReason != "" {
			w.WriteHeader(http.StatusConflict)
			json.NewEncoder(w).Encode(map[string]string{"error": g.appRefuseText, "reason": g.appRefuseReason})
			return
		}
		if g.appRefuse != 0 || (g.appRefuseName != "" && in.Name == g.appRefuseName) {
			w.WriteHeader(max(g.appRefuse, http.StatusConflict))
			json.NewEncoder(w).Encode(map[string]string{"error": "refused by the fake"})
			return
		}
		if err := gateway.CheckAppName(in.Name); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		for _, a := range g.apps {
			if a.Name == in.Name {
				w.WriteHeader(http.StatusConflict)
				json.NewEncoder(w).Encode(map[string]string{"error": "an app named " + in.Name + " already exists"})
				return
			}
		}
		g.appInputs = append(g.appInputs, in)
		id := fmt.Sprintf("%032x", len(g.appInputs)+0xa000)
		a := gateway.App{ID: id, Name: in.Name, Recipe: in.Recipe, Template: in.Template, RecipeVersion: "1.0", Size: in.Size, Config: in.Config, State: "new",
			Namespace: "app-" + in.Name, Hosts: []string{}, Credentials: []string{}, CreatedAt: time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC), UpdatedAt: time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC),
			Wires: in.Wires}
		g.apps = append(g.apps, a)
		w.WriteHeader(http.StatusCreated)
		a.RevealToken = "reveal-token-of-" + id
		a.SetupToken = "setup-token-of-" + id
		writeJSON(w, a)
	}))
	mux.HandleFunc("GET /api/apps", readable(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		out, old := append([]gateway.App{}, g.apps...), g.noAppsAPI
		g.mu.Unlock()
		if old {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, out)
	}))
	mux.HandleFunc("GET /api/apps/{id}", authed(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		for _, a := range g.apps {
			if a.ID == r.PathValue("id") {
				writeJSON(w, g.withSignIn(a, g.signIn[a.ID]))
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"error": "there is no app"})
	}))
	mux.HandleFunc("GET /api/apps/{id}/logs", authed(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.noAppLogs {
			http.NotFound(w, r)
			return
		}
		q := r.URL.Query()
		g.appLogQs = append(g.appLogQs, q)
		if g.appLogsStatus != 0 {
			w.WriteHeader(g.appLogsStatus)
			json.NewEncoder(w).Encode(map[string]string{"error": "the logs of 192.0.2.9 cannot be read"})
			return
		}
		if q.Get("download") == "1" {
			if !g.v038 {
				// An older gateway knows no download, and its tail stops at 1000.
				if n, _ := strconv.Atoi(q.Get("tail")); n > gateway.MaxLogTail {
					w.WriteHeader(http.StatusBadRequest)
					json.NewEncoder(w).Encode(map[string]string{"error": "tail must be a number of lines from 1 to 1000"})
					return
				}
			} else {
				h := w.Header()
				h.Set("Content-Type", "text/plain; charset=utf-8")
				h.Set("X-Log-Truncated", strconv.FormatBool(g.logsTruncated))
				for _, l := range g.appLogs[r.PathValue("id")].Lines {
					io.WriteString(w, l.T.UTC().Format(time.RFC3339Nano)+" "+l.Pod+" "+l.Text+"\n")
				}
				return
			}
		}
		writeJSON(w, g.appLogs[r.PathValue("id")])
	}))
	mux.HandleFunc("GET /api/apps/{id}/logs/stream", authed(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		old, status, events, hold, ended := g.noAppLogs, g.streamStatus, slices.Clone(g.streamEvents), g.streamHold, g.streamEnded
		g.mu.Unlock()
		if ended != nil {
			defer func() { ended <- struct{}{} }()
		}
		if old {
			http.NotFound(w, r)
			return
		}
		if status != 0 {
			w.WriteHeader(status)
			json.NewEncoder(w).Encode(map[string]string{"error": "This app already has 3 live logs open, which is its limit."})
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		rc := http.NewResponseController(w)
		for _, ev := range events {
			io.WriteString(w, ev)
			rc.Flush()
		}
		if hold {
			<-r.Context().Done()
		}
	}))
	mux.HandleFunc("GET /api/incidents", readable(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		out, old := append([]gateway.Incident{}, g.incidents...), g.noIncidents
		g.mu.Unlock()
		if old {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, out)
	}))
	mux.HandleFunc("GET /api/apps/{id}/traffic", authed(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.noTraffic {
			http.NotFound(w, r)
			return
		}
		win := r.URL.Query().Get("window")
		g.trafficWindows = append(g.trafficWindows, win)
		writeJSON(w, g.traffic[r.PathValue("id")+" "+win])
	}))
	mux.HandleFunc("DELETE /api/apps/{id}", authed(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.appDeleteRefuse != 0 {
			w.WriteHeader(g.appDeleteRefuse)
			json.NewEncoder(w).Encode(map[string]string{"error": "refused by the fake"})
			return
		}
		var body struct {
			Acting *gateway.ChangeActing `json:"acting"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if g.appDeleteHold != 0 && (body.Acting != nil || actingOfCall(r) != nil) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusAccepted)
			json.NewEncoder(w).Encode(map[string]any{"change": g.appDeleteHold, "state": "waiting_approval", "done": false, "message": "It waits for its change."})
			return
		}
		for i, a := range g.apps {
			if a.ID == r.PathValue("id") {
				g.apps = append(g.apps[:i], g.apps[i+1:]...)
				g.appDeletes = append(g.appDeletes, a.ID)
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"error": "there is no app"})
	}))
	for _, action := range []string{"restart", "stop", "start"} {
		mux.HandleFunc("POST /api/apps/{id}/"+action, authed(func(w http.ResponseWriter, r *http.Request) {
			g.mu.Lock()
			defer g.mu.Unlock()
			if g.noControl {
				http.NotFound(w, r)
				return
			}
			if rf := g.controlRefuse; rf.status != 0 {
				w.WriteHeader(rf.status)
				writeJSON(w, map[string]any{"error": "refused by the fake: secret gateway words", "reason": rf.reason, "used_by": rf.usedBy})
				return
			}
			for i, a := range g.apps {
				if a.ID != r.PathValue("id") {
					continue
				}
				g.controlCalls = append(g.controlCalls, action+" "+a.ID)
				switch action {
				case "stop":
					g.apps[i].State = "stopped"
				case "start":
					g.apps[i].State = "installing"
				}
				if action == "restart" {
					w.WriteHeader(http.StatusAccepted)
				} else {
					w.WriteHeader(http.StatusNoContent)
				}
				return
			}
			w.WriteHeader(http.StatusNotFound)
			writeJSON(w, map[string]string{"error": "there is no app"})
		}))
	}
	mux.HandleFunc("PUT /api/apps/{id}/secrets/{name}", authed(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Value string `json:"value"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.putFailAfter != 0 {
			if g.putFailAfter == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				json.NewEncoder(w).Encode(map[string]string{"error": "the secret store is down"})
				return
			}
			g.putFailAfter--
		}
		g.secretPuts = append(g.secretPuts, secretPut{App: r.PathValue("id"), Name: r.PathValue("name"), Value: body.Value})
		for i := range g.apps {
			if g.apps[i].ID == r.PathValue("id") && !slices.Contains(g.apps[i].Credentials, r.PathValue("name")) {
				g.apps[i].Credentials = append(g.apps[i].Credentials, r.PathValue("name"))
			}
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	mux.HandleFunc("PUT /api/apps/{id}/extra-hosts", authed(func(w http.ResponseWriter, r *http.Request) {
		var in gateway.AppHostsInput
		json.NewDecoder(r.Body).Decode(&in)
		g.mu.Lock()
		defer g.mu.Unlock()
		for i := range g.apps {
			if g.apps[i].ID == r.PathValue("id") {
				g.hostSets = append(g.hostSets, in.ExtraHosts)
				g.apps[i].ExtraHosts = in.ExtraHosts
				writeJSON(w, g.apps[i])
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"error": "there is no app"})
	}))
	mux.HandleFunc("PATCH /api/apps/{id}", authed(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if g.patchRoles(w, r.PathValue("id"), body) {
			return
		}
		var in gateway.AppPatch
		json.Unmarshal(body, &in)
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.allowRefuse != "" {
			w.WriteHeader(http.StatusBadRequest)
			writeJSON(w, map[string]string{"error": g.allowRefuse})
			return
		}
		if g.allowStopped {
			w.WriteHeader(http.StatusConflict)
			writeJSON(w, map[string]string{"error": "Start the app first, then change who can reach it.", "reason": gateway.ReasonAppStopped})
			return
		}
		for i := range g.apps {
			if g.apps[i].ID != r.PathValue("id") {
				continue
			}
			note, applies := "", ""
			if in.AllowMode != nil {
				var cidrs []string
				from := []gateway.AllowEntry{}
				if in.AllowFrom != nil {
					from = *in.AllowFrom
				}
				for _, e := range from {
					cidrs = append(cidrs, e.CIDR)
				}
				g.allowSets = append(g.allowSets, *in.AllowMode+" "+strings.Join(cidrs, ","))
				g.apps[i].AllowMode, g.apps[i].AllowFrom = *in.AllowMode, from
				note, applies = "Saved. It applies in about a minute, once the app is deployed again.", gateway.AllowAppliesNow
			}
			if in.Access != nil || in.MemberScope != nil || in.Members != nil || in.MembersAdd != nil || in.MembersRemove != nil {
				if in.Members != nil && (in.MembersAdd != nil || in.MembersRemove != nil) {
					w.WriteHeader(http.StatusBadRequest)
					writeJSON(w, map[string]string{"error": "send either members or members_add and members_remove, not both"})
					return
				}
				ids := func(l []int64) string {
					var out []string
					for _, m := range l {
						out = append(out, strconv.FormatInt(m, 10))
					}
					return strings.Join(out, ",")
				}
				var parts []string
				if in.Access != nil {
					if *in.Access == gateway.AccessMembers && g.accessNoDoor {
						w.WriteHeader(http.StatusConflict)
						writeJSON(w, map[string]string{"error": "Turn on sign-in for this server first: then only your team can open its apps.", "reason": gateway.ReasonNoDoor})
						return
					}
					parts = append(parts, "access="+*in.Access)
					g.apps[i].Access = *in.Access
					note, applies = "Saved. It applies in about a minute, once the app is deployed again.", gateway.AllowAppliesNow
				}
				if in.MemberScope != nil {
					parts = append(parts, "scope="+*in.MemberScope)
					g.apps[i].MemberScope = *in.MemberScope
				}
				list := slices.Clone(g.apps[i].Members)
				if in.Members != nil {
					parts = append(parts, "members="+ids(*in.Members))
					list = slices.Clone(*in.Members)
				}
				if in.MembersAdd != nil {
					parts = append(parts, "add="+ids(*in.MembersAdd))
					for _, m := range *in.MembersAdd {
						if !slices.Contains(list, m) {
							list = append(list, m)
						}
					}
				}
				if in.MembersRemove != nil {
					parts = append(parts, "remove="+ids(*in.MembersRemove))
					list = slices.DeleteFunc(list, func(m int64) bool { return slices.Contains(*in.MembersRemove, m) })
				}
				slices.Sort(list)
				g.apps[i].Members = list
				if applies == "" {
					note, applies = "Saved. It applies at once.", gateway.AllowAppliesNow
				}
				g.accessSets = append(g.accessSets, strings.Join(parts, " "))
			}
			writeJSON(w, gateway.AppPatched{App: g.apps[i], Applies: applies, Note: note})
			return
		}
		w.WriteHeader(http.StatusNotFound)
		writeJSON(w, map[string]string{"error": "there is no app"})
	}))
	mux.HandleFunc("POST /api/apps/{id}/setup-session", authed(func(w http.ResponseWriter, r *http.Request) {
		var in gateway.SetupSessionInput
		json.NewDecoder(r.Body).Decode(&in)
		g.mu.Lock()
		defer g.mu.Unlock()
		for i := range g.apps {
			if g.apps[i].ID != r.PathValue("id") {
				continue
			}
			if g.apps[i].State != "needs-setup" {
				w.WriteHeader(http.StatusConflict)
				json.NewEncoder(w).Encode(map[string]string{"error": "only an app waiting for its setup has a setup page to open"})
				return
			}
			if in.Token != "setup-token-of-"+g.apps[i].ID {
				w.WriteHeader(http.StatusForbidden)
				json.NewEncoder(w).Encode(map[string]string{"error": "only the console that installed it can open its setup page"})
				return
			}
			g.setupBy = append(g.setupBy, in.By)
			u := g.setupURL
			if u == "" {
				u = "https://hatchyard-setup.example.com/_hatchyard/setup/" + g.apps[i].ID + "/hys_" + strings.Repeat("T", 43)
			}
			live := gateway.SetupSession{AppID: g.apps[i].ID, AppName: g.apps[i].Name, ExpiresAt: time.Now().Add(30 * time.Minute)}
			g.setupLive = &live
			w.WriteHeader(http.StatusCreated)
			out := live
			out.URL = u
			json.NewEncoder(w).Encode(out)
			return
		}
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"error": "there is no app"})
	}))
	mux.HandleFunc("GET /api/setup-session", authed(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.setupLive == nil {
			w.WriteHeader(http.StatusNotFound)
			json.NewEncoder(w).Encode(map[string]string{"error": "no setup page is open"})
			return
		}
		writeJSON(w, *g.setupLive)
	}))
	mux.HandleFunc("POST /api/apps/{id}/login/reveal", authed(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		for i := range g.apps {
			if g.apps[i].ID != r.PathValue("id") {
				continue
			}
			var body struct {
				Token string `json:"token"`
			}
			json.NewDecoder(r.Body).Decode(&body)
			if body.Token != "reveal-token-of-"+g.apps[i].ID {
				w.WriteHeader(http.StatusForbidden)
				json.NewEncoder(w).Encode(map[string]string{"error": "wrong reveal token"})
				return
			}
			if g.apps[i].Login != "ready" {
				w.WriteHeader(http.StatusGone)
				json.NewEncoder(w).Encode(map[string]string{"error": "already shown"})
				return
			}
			g.apps[i].Login = "revealed"
			g.reveals++
			writeJSON(w, gateway.AppLogin{Username: "admin@" + g.apps[i].Name + ".local", Password: fakeAdminPassword, URLs: g.apps[i].URLs()})
			return
		}
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"error": "there is no app"})
	}))
	mux.HandleFunc("DELETE /api/apps/{id}/secrets/{name}", authed(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.secretDels = append(g.secretDels, r.PathValue("id")+"/"+r.PathValue("name"))
		w.WriteHeader(http.StatusNoContent)
	}))
	mux.HandleFunc("GET /api/scans/latest", readable(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		g.scanQueries = append(g.scanQueries, r.URL.RawQuery)
		g.mu.Unlock()
		// One repository's scan carries its list; the listing never does.
		if repo := r.URL.Query().Get("repo"); repo != "" {
			for _, sc := range g.scans {
				if sc.Repo == repo {
					if sc.VulnerabilitiesKnown && sc.Vulnerabilities == nil {
						sc.Vulnerabilities = []gateway.Vulnerability{}
					}
					writeJSON(w, gateway.CommitScan{Scan: sc})
					return
				}
			}
			w.WriteHeader(http.StatusNotFound)
			json.NewEncoder(w).Encode(map[string]string{"error": "there is no scan for " + repo + " yet"})
			return
		}
		out := []gateway.Scan{}
		for _, sc := range g.scans {
			sc.Vulnerabilities, sc.VulnerabilitiesTruncated = nil, false
			out = append(out, sc)
		}
		writeJSON(w, out)
	}))
	g.signInRoutes(mux, authed)
	g.envRoutes(mux, authed)
	g.changeRoutes(mux, authed)
	g.netRoutes(mux, authed)
	g.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.hits.Add(1)
		g.mu.Lock()
		g.authSeen = append(g.authSeen, r.Header.Get("Authorization"))
		g.paths = append(g.paths, r.URL.Path)
		slow, down := g.slow, g.down
		g.mu.Unlock()
		if down != 0 {
			w.WriteHeader(down)
			return
		}
		if slow > 0 {
			select {
			case <-time.After(slow):
			case <-r.Context().Done():
				return
			}
		}
		g.serveActing(mux, w, r)
	}))
	t.Cleanup(g.srv.Close)
	// As every linked gateway does: a call to an acting route without
	// acting is answered 428 acting_required, and fails the test.
	g.act.requires = true
	g.guardActing(t)
	return g
}

func (g *fakeGateway) URL() string { return g.srv.URL }

const (
	gwKeyA      = "hy_op_generated_test_key_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	gwKeyB      = "hy_op_generated_test_key_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	gwInstallID = "0123456789abcdef0123456789abcdef"
)

// newInstallEnv is a console whose gateway client may talk plain http to
// 127.0.0.1 (the httptest servers), which only tests can turn on.
func newInstallEnv(t *testing.T) *testEnv {
	e := newEnv(t, "")
	e.srv.allowLoopbackHTTP = true
	return e
}

// signedInBrowser makes an account and signs a browser in as it.
func (e *testEnv) signedInBrowser(email, ip string) (*browser, int64) {
	e.t.Helper()
	id := e.addAccount(email, "a long test password", false)
	b := e.browser(ip)
	b.mustSignIn(email, "a long test password")
	return b, id
}

// signedInSiteAdmin is signedInBrowser for a site admin: only site admins
// reach Hosting, where servers are ordered.
func (e *testEnv) signedInSiteAdmin(email, ip string) (*browser, int64) {
	e.t.Helper()
	id := e.addAccount(email, "a long test password", true)
	b := e.browser(ip)
	b.mustSignIn(email, "a long test password")
	return b, id
}

var installLink = regexp.MustCompile(`^/installs/([0-9a-f]{32})$`)

// addInstall posts the add form and returns the response.
func (b *browser) addInstall(name, gwURL, key string) *httptest.ResponseRecorder {
	b.e.t.Helper()
	tok := b.csrf("/installs/new")
	return b.do("POST", "/installs", url.Values{"csrf": {tok}, "name": {name}, "url": {gwURL}, "key": {key}})
}

// mustAddInstall adds an install and returns its console id.
func (b *browser) mustAddInstall(name, gwURL, key string) string {
	b.e.t.Helper()
	rec := b.addInstall(name, gwURL, key)
	m := installLink.FindStringSubmatch(rec.Header().Get("Location"))
	if rec.Code != http.StatusSeeOther || m == nil {
		b.e.t.Fatalf("add install: status %d location %q body %s", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}
	return m[1]
}

func countInstalls(t *testing.T, e *testEnv) int {
	t.Helper()
	var n int
	if err := e.store.db.QueryRow(`SELECT count(*) FROM installs`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestAddInstallChecksAndSeals(t *testing.T) {
	e := newInstallEnv(t)
	g := newFakeGateway(t, gwKeyA, gwInstallID)
	now := e.clock.Now()
	g.requests = []gateway.InstallRequest{
		{ID: "r3", Action: "add", Bundle: "plane", State: "pending", CreatedAt: now.Add(-time.Minute), UpdatedAt: now.Add(-time.Minute)},
		{ID: "r2", Action: "add", Bundle: "gitea", State: "done", CreatedAt: now.Add(-3 * time.Hour), UpdatedAt: now.Add(-2 * time.Hour)},
		{ID: "r1", Action: "upgrade", Bundle: "gitea", State: "failed", Message: "the box ran out of disk", CreatedAt: now.Add(-5 * time.Hour), UpdatedAt: now.Add(-4 * time.Hour)},
	}
	b, acct := e.signedInBrowser("a@example.test", "192.0.2.10")

	id := b.mustAddInstall("Home box", g.URL()+"/", gwKeyA)
	got := strings.Join(g.paths, " ")
	for _, p := range []string{"/healthz", "/api/install", "/api/bundles"} {
		if !strings.Contains(got, p) {
			t.Errorf("the check did not call %s (called %s)", p, got)
		}
	}

	inst, err := e.store.Install(teamOf(t, e, acct), id)
	if err != nil {
		t.Fatal(err)
	}
	if inst.Name != "Home box" || inst.URL != g.URL() || inst.InstallID != gwInstallID || inst.AccountID != acct {
		t.Fatalf("stored install = %+v", inst)
	}
	if strings.Contains(string(inst.SealedKey), gwKeyA) {
		t.Fatal("the operator key is stored in the clear")
	}
	key, err := e.srv.sealer.Open(id, inst.SealedKey)
	if err != nil || string(key) != gwKeyA {
		t.Fatalf("the sealed key does not open with its row id: %v", err)
	}
	if _, err := e.srv.sealer.Open("ffffffffffffffffffffffffffffffff", inst.SealedKey); err == nil {
		t.Fatal("the sealed key opens with another row's id")
	}

	// The list shows it; the overview draws it with the stored key, and its
	// settings say when the installer agent last took a request.
	if body := b.do("GET", "/workspaces", nil).Body.String(); !strings.Contains(body, "Home box") || !strings.Contains(body, "/installs/"+id) {
		t.Fatalf("the install list does not show the install: %s", body)
	}
	rec := b.do("GET", "/installs/"+id, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("overview status %d: %s", rec.Code, rec.Body.String())
	}
	if body := rec.Body.String(); !strings.Contains(body, "Home box") {
		t.Errorf("the overview lacks the workspace's name")
	}
	if !strings.Contains(strings.Join(g.authSeen, " "), "Bearer "+gwKeyA) {
		t.Fatal("the overview did not use the stored key")
	}
	body := b.do("GET", "/installs/"+id+"/edit", nil).Body.String()
	for _, want := range []string{"Workspace details", "Installer agent", "Last contact: " + day(now.Add(-2*time.Hour))} {
		if !strings.Contains(body, want) {
			t.Errorf("the settings lack %q", want)
		}
	}
	if strings.Contains(body, "the box ran out of disk") {
		t.Error("the settings show a request's failure")
	}

	// An install with only pending requests (or none) says so plainly.
	g.requests = nil
	if body := b.do("GET", "/installs/"+id+"/edit", nil).Body.String(); !strings.Contains(body, "No agent has picked up a request yet") {
		t.Fatalf("settings with no requests: %s", body)
	}

	// Adding was audited, without the key.
	var detail string
	if err := e.store.db.QueryRow(`SELECT detail FROM audit WHERE action = 'install_added' AND account_id = ?`, acct).Scan(&detail); err != nil {
		t.Fatalf("no audit row: %v", err)
	}
	if strings.Contains(detail, gwKeyA) {
		t.Fatal("the audit row holds the key")
	}
}

func TestAddInstallRejectsHTTP(t *testing.T) {
	g := newFakeGateway(t, gwKeyA, gwInstallID)
	for _, tc := range []struct {
		name     string
		loopback bool
		url      string
	}{
		{"plain http", true, "http://gateway.example.test"},
		{"http to localhost by name", true, "http://localhost:1"},
		{"http to 127.0.0.1 without the test option", false, g.URL()},
		{"no scheme", true, "gateway.example.test"},
		{"another scheme", true, "ftp://gateway.example.test"},
		{"user info", true, "https://user:pass@gateway.example.test"},
		{"query", true, "https://gateway.example.test/?a=b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, "")
			e.srv.allowLoopbackHTTP = tc.loopback
			b, _ := e.signedInBrowser("a@example.test", "192.0.2.11")
			before := g.hits.Load()
			rec := b.addInstall("Box", tc.url, gwKeyA)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status %d, want 400: %s", rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), "https://") {
				t.Fatalf("the refusal does not say what to use: %s", rec.Body.String())
			}
			if g.hits.Load() != before {
				t.Fatal("the console contacted the gateway before refusing the address")
			}
			if n := countInstalls(t, e); n != 0 {
				t.Fatalf("%d installs stored", n)
			}
		})
	}
}

func TestAddInstallBadKeyNotStored(t *testing.T) {
	e := newInstallEnv(t)
	g := newFakeGateway(t, gwKeyA, gwInstallID)
	b, _ := e.signedInBrowser("a@example.test", "192.0.2.12")
	wrong := "hy_op_generated_wrong_key_zzzzzzzzzzzzzzzzzzzzzzzzzzzzz"
	rec := b.addInstall("Box", g.URL(), wrong)
	if rec.Code == http.StatusSeeOther || rec.Code == http.StatusOK {
		t.Fatalf("a wrong key was accepted: %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "operator key") {
		t.Fatalf("the refusal does not name the key: %s", body)
	}
	if strings.Contains(body, wrong) {
		t.Fatal("the form came back with the key in it")
	}
	if !strings.Contains(body, `value="Box"`) || !strings.Contains(body, `value="`+g.URL()+`"`) {
		t.Fatal("the form did not keep the name and address")
	}
	if n := countInstalls(t, e); n != 0 {
		t.Fatalf("%d installs stored", n)
	}

	// A gateway that is down, or that is not a gateway, is not stored either.
	down := httptest.NewServer(http.NotFoundHandler())
	down.Close()
	if rec := b.addInstall("Box", down.URL, gwKeyA); rec.Code != http.StatusBadGateway {
		t.Fatalf("unreachable gateway: status %d", rec.Code)
	}
	g.installID = "not an install id"
	if rec := b.addInstall("Box", g.URL(), gwKeyA); rec.Code != http.StatusBadGateway {
		t.Fatalf("bad install id: status %d", rec.Code)
	}
	if n := countInstalls(t, e); n != 0 {
		t.Fatalf("%d installs stored", n)
	}
}

func TestAddInstallForm(t *testing.T) {
	e := newInstallEnv(t)
	b, _ := e.signedInBrowser("a@example.test", "192.0.2.13")
	body := b.do("GET", "/installs/new", nil).Body.String()
	if !regexp.MustCompile(`<input[^>]*name="key"[^>]*type="password"[^>]*autocomplete="off"`).MatchString(body) {
		t.Fatalf("the key field is not a password field with autocomplete off: %s", body)
	}
	g := newFakeGateway(t, gwKeyA, gwInstallID)
	for _, tc := range []struct{ name, url, key string }{
		{"", g.URL(), gwKeyA},
		{strings.Repeat("x", 101), g.URL(), gwKeyA},
		{"Box", g.URL(), ""},
		{"Box", "", gwKeyA},
	} {
		if rec := b.addInstall(tc.name, tc.url, tc.key); rec.Code != http.StatusBadRequest {
			t.Errorf("%+v: status %d", tc, rec.Code)
		}
	}
	if n := countInstalls(t, e); n != 0 {
		t.Fatalf("%d installs stored", n)
	}
}

func TestDuplicateInstall(t *testing.T) {
	e := newInstallEnv(t)
	g := newFakeGateway(t, gwKeyA, gwInstallID)
	a, _ := e.signedInBrowser("a@example.test", "192.0.2.14")
	a.mustAddInstall("Box", g.URL(), gwKeyA)
	rec := a.addInstall("Box again", g.URL(), gwKeyA)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "already added") {
		t.Fatalf("second add by one account: %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), gwKeyA) {
		t.Fatal("the refusal holds the key")
	}
	// Another account holds its own key to the same install.
	b, _ := e.signedInBrowser("b@example.test", "192.0.2.15")
	b.mustAddInstall("Shared box", g.URL(), gwKeyA)
	if n := countInstalls(t, e); n != 2 {
		t.Fatalf("%d installs stored, want 2", n)
	}
}

func TestEditAndRemoveInstall(t *testing.T) {
	e := newInstallEnv(t)
	g := newFakeGateway(t, gwKeyA, gwInstallID)
	a, acct := e.signedInBrowser("a@example.test", "192.0.2.16")
	id := a.mustAddInstall("Box", g.URL(), gwKeyA)

	tok := a.csrf("/installs/" + id + "/edit")
	if rec := a.do("POST", "/installs/"+id+"/edit", url.Values{"csrf": {tok}, "name": {"Renamed box"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("rename: %d %s", rec.Code, rec.Body.String())
	}
	if inst, _ := e.store.Install(teamOf(t, e, acct), id); inst.Name != "Renamed box" {
		t.Fatalf("name = %q", inst.Name)
	}
	if rec := a.do("POST", "/installs/"+id+"/edit", url.Values{"csrf": {tok}, "name": {""}}); rec.Code != http.StatusBadRequest {
		t.Fatalf("empty name: %d", rec.Code)
	}

	// Removing asks first, then deletes only the console's row.
	confirm := a.do("GET", "/installs/"+id+"/remove", nil)
	if confirm.Code != http.StatusOK || !strings.Contains(confirm.Body.String(), "Renamed box") {
		t.Fatalf("confirm page: %d", confirm.Code)
	}
	if n := countInstalls(t, e); n != 1 {
		t.Fatal("the confirm page removed the install")
	}
	before := g.hits.Load()
	tok = csrfField.FindStringSubmatch(confirm.Body.String())[1]
	if rec := a.do("POST", "/installs/"+id+"/remove", url.Values{"csrf": {tok}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("remove: %d %s", rec.Code, rec.Body.String())
	}
	if n := countInstalls(t, e); n != 0 {
		t.Fatal("the install is still stored")
	}
	if g.hits.Load() != before {
		t.Fatal("removing from the console contacted the gateway")
	}
	if rec := a.do("GET", "/installs/"+id, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("removed install: %d", rec.Code)
	}
}

// Every route that takes an install id, hit by another signed-in account,
// answers the same 404 as an unknown id and changes nothing.
func TestInstallIsolation(t *testing.T) {
	e := newInstallEnv(t)
	spareTeam(t, e) // team ids differ from account ids
	g := newFakeGateway(t, gwKeyA, gwInstallID)
	a, acctA := e.signedInBrowser("a@example.test", "192.0.2.20")
	id := a.mustAddInstall("A's box", g.URL(), gwKeyA)
	b, acctB := e.signedInBrowser("b@example.test", "192.0.2.21")
	bOwn := b.mustAddInstall("B's box", g.URL(), gwKeyA)
	csrfB := b.csrf("/workspaces")
	unknown := "ffffffffffffffffffffffffffffffff"

	routes := installRoutes(e.srv)
	if len(routes) < 4 {
		t.Fatalf("only %d install routes", len(routes))
	}
	hitsBefore := g.hits.Load()
	for _, rt := range routes {
		method, path, _ := strings.Cut(rt.pattern, " ")
		var form url.Values
		if method == "POST" {
			form = url.Values{"csrf": {csrfB}, "name": {"taken over"}}
		}
		foreign := b.do(method, strings.Replace(path, "{id}", id, 1), form)
		missing := b.do(method, strings.Replace(path, "{id}", unknown, 1), form)
		if foreign.Code != http.StatusNotFound {
			t.Errorf("%s on another account's install: status %d", rt.pattern, foreign.Code)
		}
		if foreign.Body.String() != missing.Body.String() || missing.Code != http.StatusNotFound {
			t.Errorf("%s: another account's install does not look like an unknown one", rt.pattern)
		}
		// A malformed id is the same 404 too.
		if rec := b.do(method, strings.Replace(path, "{id}", "1", 1), form); rec.Code != http.StatusNotFound {
			t.Errorf("%s with a malformed id: %d", rt.pattern, rec.Code)
		}
	}
	if g.hits.Load() != hitsBefore {
		t.Fatal("another account's request reached A's gateway")
	}
	inst, err := e.store.Install(teamOf(t, e, acctA), id)
	if err != nil || inst.Name != "A's box" {
		t.Fatalf("A's install changed: %+v %v", inst, err)
	}
	if _, err := e.store.Install(teamOf(t, e, acctB), id); err != ErrNotFound {
		t.Fatalf("the store loads A's install for B: %v", err)
	}
	if body := b.do("GET", "/workspaces", nil).Body.String(); strings.Contains(body, id) || strings.Contains(body, "A's box") {
		t.Fatal("B's list shows A's install")
	}
	// B's own install still works through the same routes.
	if rec := b.do("GET", "/installs/"+bOwn, nil); rec.Code != http.StatusOK {
		t.Fatalf("B's own install: %d", rec.Code)
	}
	// Signed out, every install route goes to sign-in.
	anon := e.browser("192.0.2.22")
	for _, rt := range routes {
		method, path, _ := strings.Cut(rt.pattern, " ")
		if method != "GET" {
			continue
		}
		if rec := anon.do(method, strings.Replace(path, "{id}", id, 1), nil); rec.Code != http.StatusSeeOther {
			t.Errorf("%s signed out: %d", rt.pattern, rec.Code)
		}
	}
}

// Every response the install pages produce, and the log, is free of the
// operator key and of the sealed value.
func TestSealedKeyNeverRendered(t *testing.T) {
	e := newInstallEnv(t)
	g := newFakeGateway(t, gwKeyA, gwInstallID)
	g.requests = []gateway.InstallRequest{{ID: "r1", Action: "add", Bundle: "gitea", State: "running", CreatedAt: e.clock.Now(), UpdatedAt: e.clock.Now()}}
	a, acct := e.signedInBrowser("a@example.test", "192.0.2.30")
	var bodies []string
	keep := func(rec *httptest.ResponseRecorder) {
		bodies = append(bodies, rec.Body.String())
		for k, vs := range rec.Header() {
			bodies = append(bodies, k+": "+strings.Join(vs, ","))
		}
	}
	keep(a.addInstall("Box", g.URL(), gwKeyB))         // wrong key
	keep(a.addInstall("Box", "http://x.test", gwKeyA)) // refused address
	keep(a.addInstall("", g.URL(), gwKeyA))            // missing name
	keep(a.addInstall("Box", g.URL(), gwKeyA))         // added
	id := installLink.FindStringSubmatch(a.last.Header().Get("Location"))[1]
	keep(a.addInstall("Box", g.URL(), gwKeyA)) // duplicate
	for _, p := range []string{"/", "/installs", "/installs/new", "/installs/" + id, "/installs/" + id + "/edit", "/installs/" + id + "/remove"} {
		keep(a.do("GET", p, nil))
	}
	tok := a.csrf("/installs/" + id + "/edit")
	keep(a.do("POST", "/installs/"+id+"/edit", url.Values{"csrf": {tok}, "name": {"Renamed"}}))
	g.srv.Close() // the overview with the gateway down
	keep(a.do("GET", "/installs/"+id, nil))

	inst, err := e.store.Install(teamOf(t, e, acct), id)
	if err != nil {
		t.Fatal(err)
	}
	sealed := []string{string(inst.SealedKey), hex.EncodeToString(inst.SealedKey)}
	for i, body := range bodies {
		for _, secret := range append([]string{gwKeyA, gwKeyB}, sealed...) {
			if strings.Contains(body, secret) {
				t.Fatalf("response %d holds key material: %s", i, body)
			}
		}
	}
	for _, secret := range []string{gwKeyA, gwKeyB} {
		if strings.Contains(e.log.String(), secret) {
			t.Fatal("the log holds a key")
		}
	}
}

// The console's gateway client never follows a redirect, so a gateway cannot
// send the operator key to another host.
func TestGatewayRedirectRefused(t *testing.T) {
	e := newInstallEnv(t)
	other := newFakeGateway(t, gwKeyA, gwInstallID)
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			w.Write([]byte("ok\n"))
			return
		}
		http.Redirect(w, r, other.URL()+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(redirect.Close)
	a, _ := e.signedInBrowser("a@example.test", "192.0.2.40")
	rec := a.addInstall("Box", redirect.URL, gwKeyA)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	if other.hits.Load() != 0 {
		t.Fatal("the console followed the gateway's redirect")
	}
	if n := countInstalls(t, e); n != 0 {
		t.Fatal("stored")
	}
}

// The dial check, with private gateways off and on. Loopback, link-local and
// metadata addresses stay refused either way; 127.0.0.1 opens only with the
// test option.
func TestGatewayDialRefusesInternalAddresses(t *testing.T) {
	const (
		pub   = "public"
		priv  = "private"
		never = "never"
	)
	cases := []struct{ ip, kind string }{
		{"8.8.8.8", pub},
		{"1.1.1.1", pub},
		{"2606:4700::1111", pub},
		{"::ffff:8.8.8.8", pub},
		{"64:ff9b::808:808", priv}, // NAT64 of a public address is still a translator
		{"2002:808:808::1", priv},  // 6to4 of a public address
		{"10.0.0.1", priv},
		{"10.255.255.254", priv},
		{"172.16.0.1", priv},
		{"172.31.255.254", priv},
		{"192.168.1.1", priv},
		{"100.64.0.1", priv},
		{"100.127.255.254", priv},
		{"192.0.0.8", priv},
		{"198.18.0.1", priv},
		{"198.19.255.254", priv},
		{"192.0.2.1", priv},
		{"203.0.113.7", priv},
		{"fc00::1", priv},
		{"fd12:3456::1", priv},
		{"2001::1", priv}, // Teredo
		{"2001:db8::1", priv},
		{"64:ff9b:1::1", priv},
		{"64:ff9b::a00:1", priv},  // NAT64 of 10.0.0.1
		{"2002:a00:1::1", priv},   // 6to4 of 10.0.0.1
		{"::ffff:10.0.0.1", priv}, // mapped
		{"::ffff:192.168.1.1", priv},
		{"::ffff:100.64.0.1", priv},
		{"0.0.0.0", never},
		{"0.1.2.3", never},
		{"127.0.0.1", never},
		{"127.1.2.3", never},
		{"169.254.169.254", never},
		{"100.100.100.200", never},
		{"224.0.0.1", never},
		{"240.0.0.1", never},
		{"255.255.255.255", never},
		{"::", never},
		{"::1", never},
		{"fe80::1", never},
		{"ff02::1", never},
		{"fd00:ec2::254", never},
		{"::ffff:127.0.0.1", never},
		{"::ffff:169.254.169.254", never},
		{"64:ff9b::7f00:1", never},    // NAT64 of 127.0.0.1
		{"64:ff9b::a9fe:a9fe", never}, // NAT64 of 169.254.169.254
		{"2002:7f00:1::1", never},     // 6to4 of 127.0.0.1
		{"2002:a9fe:a9fe::1", never},  // 6to4 of 169.254.169.254
		{"2002:6464:64c8::1", never},  // 6to4 of 100.100.100.200
	}
	for _, allowPrivate := range []bool{false, true} {
		e := newEnv(t, "")
		e.srv.allowPrivateGateways = allowPrivate
		for _, tc := range cases {
			addr := net.JoinHostPort(tc.ip, "443")
			err := e.srv.dialCheck(addr)
			want := tc.kind == pub || (tc.kind == priv && allowPrivate)
			if (err == nil) != want {
				t.Errorf("private allowed=%v: %s (%s): err = %v", allowPrivate, tc.ip, tc.kind, err)
			}
		}
		// The test option opens 127.0.0.1 only.
		e.srv.allowLoopbackHTTP = true
		if err := e.srv.dialCheck("127.0.0.1:443"); err != nil {
			t.Errorf("test option: 127.0.0.1 refused: %v", err)
		}
		for _, ip := range []string{"127.0.0.2", "::1", "169.254.169.254"} {
			if err := e.srv.dialCheck(net.JoinHostPort(ip, "443")); err == nil {
				t.Errorf("test option opened %s", ip)
			}
		}
	}
}

// The server's gateway client: a timeout, no redirects, and the checked
// dialer even when a client is injected.
func TestGatewayClientIsAlwaysChecked(t *testing.T) {
	g := newFakeGateway(t, gwKeyA, gwInstallID)
	for _, injected := range []*http.Client{nil, {}, {Transport: &http.Transport{}}} {
		e := newEnv(t, "")
		c, err := e.srv.newGatewayHTTPClient(injected)
		if err != nil {
			t.Fatal(err)
		}
		if c.Timeout != gatewayTimeout || c.CheckRedirect == nil {
			t.Fatal("the gateway client has no timeout or follows redirects")
		}
		if _, err := c.Get(g.URL() + "/healthz"); err == nil {
			t.Fatalf("injected %v: the client reached 127.0.0.1 without the test option", injected)
		}
		e.srv.allowLoopbackHTTP = true
		resp, err := c.Get(g.URL() + "/healthz")
		if err != nil {
			t.Fatalf("injected %v: with the test option: %v", injected, err)
		}
		resp.Body.Close()
	}
	// A transport the console cannot check is refused at start.
	e := newEnv(t, "")
	if _, err := e.srv.newGatewayHTTPClient(&http.Client{Transport: roundTripFunc(nil)}); err == nil {
		t.Fatal("an unchecked transport was accepted")
	}
	// Turning private gateways on is logged once at start.
	st, _ := OpenStore(t.TempDir() + "/c.db")
	defer st.Close()
	sealer, _ := NewSealer(make([]byte, 32))
	var log strings.Builder
	if _, err := New(Config{Store: st, Sealer: sealer, PublicURL: testPublicURL, Log: &log, AllowPrivateGateways: true}); err != nil {
		t.Fatal(err)
	}
	if strings.Count(log.String(), "HATCHYARD_CONSOLE_ALLOW_PRIVATE_GATEWAYS=1") != 1 {
		t.Fatalf("log = %q", log.String())
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// The overview lists at most wsApps apps, with long text cut.
func TestOverviewCapsGatewayData(t *testing.T) {
	e := newInstallEnv(t)
	g := newFakeGateway(t, gwKeyA, gwInstallID)
	a, _ := e.signedInBrowser("a@example.test", "192.0.2.50")
	id := a.mustAddInstall("Box", g.URL(), gwKeyA)
	long := strings.Repeat("m", 5000)
	for i := range 40 {
		g.apps = append(g.apps, gateway.App{ID: fmt.Sprintf("%032x", i+1), Name: long, Recipe: "twenty", State: "running", Hosts: []string{"crm.example.com"}})
	}
	body := a.do("GET", "/installs/"+id, nil).Body.String()
	if n := strings.Count(body, "data-key="); n != wsApps {
		t.Errorf("%d app rows, want %d", n, wsApps)
	}
	if !strings.Contains(body, "See all 40 apps") {
		t.Error("the overview does not count every app")
	}
	if !strings.Contains(body, strings.Repeat("m", maxShownField)+"…") || strings.Contains(body, strings.Repeat("m", maxShownField+1)) {
		t.Error("a name was not cut")
	}
}

// Each account may try at most 10 adds an hour; the 11th does not reach the
// gateway.
func TestAddInstallRateLimited(t *testing.T) {
	e := newInstallEnv(t)
	g := newFakeGateway(t, gwKeyA, gwInstallID)
	a, _ := e.signedInBrowser("a@example.test", "192.0.2.51")
	for i := range installAddsPerHour {
		if rec := a.addInstall("Box", g.URL(), gwKeyB); rec.Code == http.StatusTooManyRequests {
			t.Fatalf("attempt %d limited", i+1)
		}
	}
	before := g.hits.Load()
	rec := a.addInstall("Box", g.URL(), gwKeyA)
	if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "try again later") {
		t.Fatalf("11th add: %d %s", rec.Code, rec.Body.String())
	}
	if g.hits.Load() != before {
		t.Fatal("a limited add reached the gateway")
	}
	// Another account is not affected.
	b, _ := e.signedInBrowser("b@example.test", "192.0.2.52")
	b.mustAddInstall("Box", g.URL(), gwKeyA)
	// The limit lifts within the hour.
	e.clock.Advance(installAddWindow + time.Second)
	a.mustAddInstall("Box", g.URL(), gwKeyA)
}

func TestInstallNameRefusesFormatCharacters(t *testing.T) {
	for _, bad := range []string{"Box\u202e", "\u200fBox", "B\u2066ox", "Box\u0007", "Box\u00ad"} {
		if _, ok := cleanName(bad); ok {
			t.Errorf("%q accepted", bad)
		}
	}
	if n, ok := cleanName("  Café box 1 "); !ok || n != "Café box 1" {
		t.Errorf("plain name: %q %v", n, ok)
	}
}
