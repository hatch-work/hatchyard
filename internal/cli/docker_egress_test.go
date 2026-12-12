package cli

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/subnets"
)

type fakeNetguard struct {
	mu       sync.Mutex
	ran      []string
	applyErr error
	checkErr error
}

func (f *fakeNetguard) run(_ context.Context, args ...string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ran = append(f.ran, strings.Join(args, " "))
	switch args[0] {
	case "routes":
		return "0.0.0.0/0\n192.0.2.0/24\n", nil
	case "apply":
		return "", f.applyErr
	case "check":
		return "", f.checkErr
	}
	return "", errors.New("unknown")
}

func (f *fakeNetguard) runs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.ran...)
}

func TestEgress(t *testing.T) {
	ctx := context.Background()
	f := &fakeNetguard{}
	routes, err := hostRoutes(ctx, f.run)
	if err != nil || len(routes) != 2 || routes[1] != netip.MustParsePrefix("192.0.2.0/24") {
		t.Fatalf("routes %v %v", routes, err)
	}
	alloc := &subnets.Allocator{Store: &subnets.MemoryStore{}}
	sub, err := alloc.Allocate(ctx, "0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	rng, _ := alloc.Range(ctx)
	var lmu sync.Mutex
	var logs []string
	var halts, resumes atomic.Int32
	g := &egress{run: f.run, alloc: alloc,
		logf: func(s string, a ...any) { lmu.Lock(); logs = append(logs, fmt.Sprintf(s, a...)); lmu.Unlock() },
		halt: func(context.Context) (int, error) { halts.Add(1); return 3, nil },
		resume: func(context.Context) (int, error) {
			if g := g0.Load(); g != nil && g.refusal() != "" {
				t.Error("resumed while the rules were missing")
			}
			resumes.Add(1)
			return 1, nil
		}}
	g0.Store(g)
	if err := g.apply(ctx); err != nil || g.refusal() != "" {
		t.Fatalf("apply: %v %q", err, g.refusal())
	}
	want := "apply --range " + rng.String() + " --subnet " + sub.String()
	if r := f.runs(); r[len(r)-1] != want {
		t.Errorf("ran %q, want %q", r[len(r)-1], want)
	}
	if halts.Load() != 0 {
		t.Error("halted with the rules in place")
	}
	// A failed apply stops every app at once, says why and what to do,
	// and starts none.
	f.mu.Lock()
	f.applyErr = errors.New("iptables: no chain DOCKER-USER")
	f.mu.Unlock()
	_ = g.apply(ctx)
	if halts.Load() != 1 {
		t.Errorf("halts %d", halts.Load())
	}
	if r := g.refusal(); !strings.Contains(r, "stopped every app") || !strings.Contains(r, "DOCKER-USER") || !strings.Contains(r, "restart runner") {
		t.Errorf("refusal %q", r)
	}
	lmu.Lock()
	joined := strings.Join(logs, "\n")
	lmu.Unlock()
	if !strings.Contains(joined, "Stopped 3 app containers") {
		t.Errorf("logs %s", joined)
	}
	g.up(ctx)
	if resumes.Load() != 0 {
		t.Error("started apps without the rules")
	}
	// A check that finds them gone puts them back; once that works, what
	// should run starts again.
	f.mu.Lock()
	f.applyErr, f.checkErr = nil, errors.New("missing")
	f.mu.Unlock()
	g.check(ctx)
	if r := f.runs(); !strings.HasPrefix(r[len(r)-2], "check ") || !strings.HasPrefix(r[len(r)-1], "apply ") || g.refusal() != "" {
		t.Errorf("check then apply: %v %q", r, g.refusal())
	}
	waitFor(t, func() bool { return resumes.Load() == 1 }, "resume after the rules came back")
	f.mu.Lock()
	f.checkErr = nil
	f.mu.Unlock()
	n := len(f.runs())
	g.check(ctx)
	if len(f.runs()) != n+1 {
		t.Error("a check that passed re-applied")
	}
	// The loop checks the rules and starts what should run on its own.
	lctx, cancel := context.WithCancel(ctx)
	before := resumes.Load()
	go g.loop(lctx, 5*time.Millisecond, 5*time.Millisecond)
	waitFor(t, func() bool { return len(f.runs()) >= n+3 && resumes.Load() > before }, "the loop")
	cancel()
	var nilEgress *egress
	if nilEgress.refusal() != "" {
		t.Error("nil egress refused")
	}
}

var g0 atomic.Pointer[egress]

func waitFor(t *testing.T, ok func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("%s did not happen", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}
