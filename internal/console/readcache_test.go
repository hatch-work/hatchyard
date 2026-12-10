package console

import (
	"context"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// countPaths is how many times the gateway was asked for a path with
// prefix since the paths were cleared.
func countPaths(f *appTeam, prefix string) int {
	f.g.mu.Lock()
	defer f.g.mu.Unlock()
	n := 0
	for _, p := range f.g.paths {
		if strings.HasPrefix(p, prefix) {
			n++
		}
	}
	return n
}

// The app page keeps its tool calls, backup status and traffic reads for a
// minute: a second view, or its 5 second refresh, asks the gateway again
// only for what it must; after the minute it reads them again; removing
// the workspace forgets them.
func TestAppPageReadsCached(t *testing.T) {
	f := newAppTeam(t)
	monitorApps(f)
	crm := crmPath(f.devIn)
	reads := []string{"/api/calls/page", "/api/backups", "/api/apps/" + hex32("1") + "/traffic"}
	f.dev.do("GET", crm, nil)
	for _, p := range reads {
		if countPaths(f, p) == 0 {
			t.Fatalf("the first view did not read %s", p)
		}
	}
	f.g.mu.Lock()
	f.g.paths = nil
	f.g.mu.Unlock()
	f.e.clock.Advance(30 * time.Second)
	f.dev.do("GET", crm, nil)
	for _, p := range reads {
		if n := countPaths(f, p); n != 0 {
			t.Errorf("a view within the minute read %s %d times", p, n)
		}
	}
	f.e.clock.Advance(31 * time.Second)
	f.dev.do("GET", crm, nil)
	for _, p := range reads {
		if countPaths(f, p) == 0 {
			t.Errorf("a view after the minute did not read %s again", p)
		}
	}
	f.e.srv.readsDrop(f.devIn)
	f.e.srv.reads.mu.Lock()
	left := len(f.e.srv.reads.m)
	f.e.srv.reads.mu.Unlock()
	if left != 0 {
		t.Errorf("dropping the workspace kept %d reads", left)
	}
	// Removing the workspace drops them too.
	f.dev.do("GET", crm, nil)
	tok := f.admin.csrf("/installs/" + f.adminIn + "/remove")
	f.admin.do("POST", "/installs/"+f.adminIn+"/remove", url.Values{"csrf": {tok}})
	f.e.srv.reads.mu.Lock()
	left = len(f.e.srv.reads.m)
	f.e.srv.reads.mu.Unlock()
	if left != 0 {
		t.Errorf("removing the workspace kept %d reads", left)
	}
}

// Concurrent misses for one key share one read; a failed read is not kept.
func TestCachedReadOneFlight(t *testing.T) {
	f := newAppTeam(t)
	s := f.e.srv
	var calls atomic.Int32
	release := make(chan struct{})
	read := func(context.Context) (int, error) {
		calls.Add(1)
		<-release
		return 7, nil
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if v, err := cachedRead(s, context.Background(), "ws", "k", read); v != 7 || err != nil {
				t.Errorf("got %d %v", v, err)
			}
		})
	}
	time.Sleep(50 * time.Millisecond)
	close(release)
	wg.Wait()
	if n := calls.Load(); n != 1 {
		t.Errorf("8 concurrent misses made %d reads", n)
	}
	fails := 0
	bad := func(context.Context) (int, error) { fails++; return 0, context.DeadlineExceeded }
	cachedRead(s, context.Background(), "ws", "bad", bad)
	cachedRead(s, context.Background(), "ws", "bad", bad)
	if fails != 2 {
		t.Errorf("a failed read was kept: %d reads", fails)
	}
}
