package console

// Freshness: "Updated <n>s ago · refreshes every 5s". Pages poll a small
// version of the workspace every 5 seconds (static/console.js) and fetch
// themselves again only when it changes. The version is cached per
// workspace for freshTTL, so however many people watch, a workspace costs
// at most one read of its apps and calls per freshTTL.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

// freshTTL is how long a workspace's version is used before it is read
// again.
const freshTTL = 4 * time.Second

// freshCalls is how many of the newest calls the version looks through for
// the newest MCP tool call.
const freshCalls = 20

// freshLine is the freshness line: URL is the version's address
// ("/installs/<id>/fresh"), V the version the page was drawn with and AtMS
// the time of its read, in Unix milliseconds (0 when not known). A zero
// URL draws nothing.
type freshLine struct {
	URL, V string
	AtMS   int64
}

// freshEntry is one workspace's cached version. mu is held for the whole
// read, so one read is in flight per workspace and others wait for it.
type freshEntry struct {
	mu sync.Mutex
	// v and at are the last good read; tried is the last attempt, good or
	// not, and err its error. base is v before the personal sign-in
	// changes on their way were folded in (signinwatch.go).
	v     string
	base  string
	at    time.Time
	tried time.Time
	err   error
}

// freshEntryOf is the workspace's cache entry, made on first use.
func (s *Server) freshEntryOf(id string) *freshEntry {
	s.freshMu.Lock()
	defer s.freshMu.Unlock()
	if s.fresh == nil {
		s.fresh = map[string]*freshEntry{}
	}
	e := s.fresh[id]
	if e == nil {
		e = &freshEntry{}
		s.fresh[id] = e
	}
	return e
}

// freshHash is the version of what the customer sees: each shown app's id
// and shown state (shownStateOf, so an address that stops answering
// redraws the page), sorted, and the id of the newest MCP tool call.
func freshHash(apps []gateway.App, calls []gateway.Call) string {
	var lines []string
	for _, a := range shownApps(apps) {
		lines = append(lines, a.ID+":"+shownStateOf(a))
	}
	slices.Sort(lines)
	h := sha256.New()
	for _, l := range lines {
		h.Write([]byte(l + "\n"))
	}
	var newest int64
	for _, c := range calls { // newest first
		if aiCall(c) {
			newest = c.ID
			break
		}
	}
	h.Write([]byte("call:" + strconv.FormatInt(newest, 10)))
	return hex.EncodeToString(h.Sum(nil))[:12]
}

// freshRead reads the apps and the newest calls at once. A gateway from
// before the apps API (404) has no apps to show, which is no error here.
func freshRead(ctx context.Context, c *client.Client) (string, error) {
	var (
		apps       []gateway.App
		calls      []gateway.Call
		errA, errC error
		wg         sync.WaitGroup
	)
	wg.Go(func() { apps, errA = c.ListApps(ctx) })
	wg.Go(func() { calls, errC = c.Calls(ctx, gateway.CallFilter{Limit: freshCalls}) })
	wg.Wait()
	if errA != nil && client.StatusCode(errA) == http.StatusNotFound {
		apps, errA = nil, nil
	}
	if err := errors.Join(errA, errC); err != nil {
		return "", err
	}
	return freshHash(apps, calls), nil
}

// freshVersionOf is the workspace's version and the time of the read it
// came from, read at most once per freshTTL (by s.now). When the read
// fails it returns the last good version and its old time with the error
// ("" and the zero time when there is none). c may be nil when the
// workspace's key cannot be opened.
func (s *Server) freshVersionOf(ctx context.Context, in *Install, c *client.Client) (string, time.Time, error) {
	e := s.freshEntryOf(in.ID)
	e.mu.Lock()
	defer e.mu.Unlock()
	now := s.now()
	if age := now.Sub(e.tried); !e.tried.IsZero() && age >= 0 && age < freshTTL {
		return e.v, e.at, e.err
	}
	e.tried = now
	if c == nil {
		e.err = errors.New("the workspace's key cannot be opened")
		return e.v, e.at, e.err
	}
	// Others may be waiting on this read: it does not end with the first
	// caller's request.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), gatewayTimeout)
	defer cancel()
	base, err := freshRead(ctx, c)
	if err != nil {
		e.err = err
		return e.v, e.at, err
	}
	v := s.signinFresh(ctx, in, c, base)
	e.v, e.base, e.at, e.err = v, base, now, nil
	return v, now, nil
}

// freshLineFor is the freshness line for the workspace, drawn with version
// v read at at (zero when never read).
func freshLineFor(in *Install, v string, at time.Time) *freshLine {
	l := &freshLine{URL: "/installs/" + in.ID + "/fresh", V: v}
	if !at.IsZero() {
		l.AtMS = at.UnixMilli()
	}
	return l
}

// freshCached is the freshness line from the last good read, without
// reading the workspace: for a page whose own read failed.
func (s *Server) freshCached(in *Install) *freshLine {
	e := s.freshEntryOf(in.ID)
	e.mu.Lock()
	defer e.mu.Unlock()
	v := e.v
	if e.base != "" {
		v = s.signinBusy.fold(in.ID, e.base, s.now())
	}
	return freshLineFor(in, v, e.at)
}

// freshPut stores v, worked out from a page's own read just now, as the
// workspace's version, and returns the line for that page.
func (s *Server) freshPut(in *Install, v string) *freshLine {
	e := s.freshEntryOf(in.ID)
	e.mu.Lock()
	defer e.mu.Unlock()
	now := s.now()
	// The changes of personal sign-in on their way, as last recorded: the
	// poll folds them the same way, so the page and the poll agree.
	folded := s.signinBusy.fold(in.ID, v, now)
	e.v, e.base, e.at, e.tried, e.err = folded, v, now, now, nil
	return freshLineFor(in, folded, now)
}

// freshDrop forgets a removed workspace's version.
func (s *Server) freshDrop(id string) {
	s.freshMu.Lock()
	defer s.freshMu.Unlock()
	delete(s.fresh, id)
}

// passiveHeader marks a request console.js makes on its own (the version
// poll and the page fetch after a change), not a person's action.
const passiveHeader = "X-Hatchyard-Passive"

// passive says the request is a GET that console.js made on its own. It
// does not count as activity: it neither moves the session's idle timeout
// nor notes the last workspace used. The live log tail (".../logs/stream")
// is passive too: an EventSource cannot send the header, and a tab left
// following a log is not a person at work.
func passive(r *http.Request) bool {
	if r.Method != http.MethodGet {
		return false
	}
	return r.Header.Get(passiveHeader) == "1" || strings.HasSuffix(r.URL.Path, "/logs/stream")
}

// freshVersion answers a page's poll: {"v":"<hex>","at":<unix ms>}. When
// the workspace cannot be read it is the last good version with its old
// time, so the page's count keeps growing; with none, 503 and {}.
func (s *Server) freshVersion(w http.ResponseWriter, r *http.Request, in *Install) {
	var c *client.Client
	if key, err := s.sealer.Open(in.ID, in.SealedKey); err == nil {
		c = s.installGateway(in, string(key))
	}
	v, at, _ := s.freshVersionOf(r.Context(), in, c)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if v == "" {
		w.WriteHeader(http.StatusServiceUnavailable)
		w.Write([]byte("{}\n"))
		return
	}
	// v is hex and at a number: nothing here needs escaping.
	w.Write([]byte(`{"v":"` + v + `","at":` + strconv.FormatInt(at.UnixMilli(), 10) + "}\n"))
}
