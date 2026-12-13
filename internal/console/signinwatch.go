package console

// Refreshing while personal sign-in turns on or off (appsignin.go,
// toolsignin.go). The pages that show an app's or a tool's sign-in are
// kept fresh by the workspace's version (fresh.go): while a change is on
// its way, that version also carries the change's state, so it moves
// exactly once, when the change is done.
//
// signinWatch keeps, per workspace, each app or tool last seen turning on
// or off, with its state and when it was first seen so. A page that draws
// one records what it saw (seen); the freshness poll reads the state of
// what is watched from the gateway and records it too. Both fold the
// recorded states into the version the same way (fold), with no gateway
// read on the page's side, so a page and the poll agree until the state
// changes. A change that stays on its way longer than signinWatchFor is no
// longer read or folded, even with a page open; it is kept as such until
// it is seen settled, or for signinWatchKeep.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

const (
	// signinWatchFor is how long after it was first seen on its way a
	// change is read and folded; signinWatchKeep how long one that stayed
	// on its way is remembered, so a page does not watch it again.
	signinWatchFor  = 15 * time.Minute
	signinWatchKeep = 24 * time.Hour
	// signinWatchMax is the most changes watched per workspace.
	signinWatchMax = 8
)

// watchEntry is one change on its way: its state, when it was first seen
// on its way, and its last state on its way (busy). A change that failed
// keeps its entry, no longer live, so Try again knows which way it went.
type watchEntry struct {
	first       time.Time
	state, busy string
}

// signinWatch is the changes on their way, per workspace and key (an app
// id or "bundle:<name>").
type signinWatch struct {
	mu sync.Mutex
	m  map[string]map[string]*watchEntry
}

// seen records key's state on workspace ws: a change on its way is
// watched from the first time it is seen so (later sightings keep that
// time); any other state ends the watch.
func (w *signinWatch) seen(ws, key, state string, now time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	e := w.m[ws][key]
	switch {
	case state == gateway.SigninFailed && e != nil:
		e.state = state
	case !signinChanging(state):
		delete(w.m[ws], key)
		if len(w.m[ws]) == 0 {
			delete(w.m, ws)
		}
	case e != nil:
		if !signinChanging(e.state) {
			// Tried again after it failed: a new change.
			e.first = now
		}
		e.state, e.busy = state, state
	default:
		if w.m == nil {
			w.m = map[string]map[string]*watchEntry{}
		}
		if w.m[ws] == nil {
			w.m[ws] = map[string]*watchEntry{}
		}
		if len(w.m[ws]) < signinWatchMax {
			w.m[ws][key] = &watchEntry{first: now, state: state, busy: state}
		}
	}
}

// last is key's state as last seen on its way, or "".
func (w *signinWatch) last(ws, key string) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if e := w.m[ws][key]; e != nil {
		return e.busy
	}
	return ""
}

// live is what ws watches now, sorted with its states: neither past
// signinWatchFor (no longer read) nor past signinWatchKeep (forgotten).
func (w *signinWatch) live(ws string, now time.Time) ([]string, map[string]string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	var keys []string
	states := map[string]string{}
	for k, e := range w.m[ws] {
		age := now.Sub(e.first)
		if age > signinWatchKeep {
			delete(w.m[ws], k)
			continue
		}
		if age > signinWatchFor || !signinChanging(e.state) {
			continue
		}
		keys = append(keys, k)
		states[k] = e.state
	}
	if len(w.m[ws]) == 0 {
		delete(w.m, ws)
	}
	slices.Sort(keys)
	return keys, states
}

// fold is version v with the states of what ws watches now; v itself
// when nothing is.
func (w *signinWatch) fold(ws, v string, now time.Time) string {
	keys, states := w.live(ws, now)
	if len(keys) == 0 {
		return v
	}
	h := sha256.New()
	h.Write([]byte(v + "\n"))
	for _, k := range keys {
		h.Write([]byte("signin:" + k + ":" + states[k] + "\n"))
	}
	return hex.EncodeToString(h.Sum(nil))[:12]
}

// signinFresh reads the state of what ws watches from the gateway,
// records it, and returns v folded with what is still on its way.
func (s *Server) signinFresh(ctx context.Context, in *Install, c *client.Client, v string) string {
	now := s.now()
	keys, _ := s.signinBusy.live(in.ID, now)
	for _, k := range keys {
		var (
			sv  signinView
			err error
		)
		if name, ok := strings.CutPrefix(k, "bundle:"); ok {
			var bv client.BundleSignInView
			bv, err = c.BundleSignIn(ctx, name)
			sv = bundleSignin(bv)
		} else {
			var a gateway.App
			a, err = c.App(ctx, k)
			sv = appSignin(a)
		}
		if err != nil {
			// A failed read says nothing about the change: keep what was
			// last seen, so its direction and its 15 minutes are kept.
			continue
		}
		state := ""
		if sv.PS != nil {
			state = sv.PS.State
		}
		s.signinBusy.seen(in.ID, k, state, now)
	}
	return s.signinBusy.fold(in.ID, v, now)
}
