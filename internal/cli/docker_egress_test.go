package cli

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"sync"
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
	var logs []string
	g := &egress{run: f.run, alloc: alloc, logf: func(s string, a ...any) { logs = append(logs, s) }}
	if err := g.apply(ctx); err != nil || g.refusal() != "" {
		t.Fatalf("apply: %v %q", err, g.refusal())
	}
	want := "apply --range " + rng.String() + " --subnet " + sub.String()
	if r := f.runs(); r[len(r)-1] != want {
		t.Errorf("ran %q, want %q", r[len(r)-1], want)
	}
	// A failed apply stops apps, with why and what to do.
	f.applyErr = errors.New("iptables: no chain DOCKER-USER")
	_ = g.apply(ctx)
	if r := g.refusal(); !strings.Contains(r, "starts no apps") || !strings.Contains(r, "DOCKER-USER") || !strings.Contains(r, "restart runner") {
		t.Errorf("refusal %q", r)
	}
	// A check that finds them gone puts them back; once that works, apps
	// may start again.
	f.applyErr, f.checkErr = nil, errors.New("missing")
	g.check(ctx)
	if r := f.runs(); !strings.HasPrefix(r[len(r)-2], "check ") || !strings.HasPrefix(r[len(r)-1], "apply ") || g.refusal() != "" {
		t.Errorf("check then apply: %v %q", r, g.refusal())
	}
	f.checkErr = nil
	n := len(f.runs())
	g.check(ctx)
	if len(f.runs()) != n+1 {
		t.Error("a check that passed re-applied")
	}
	// The loop checks on its own.
	lctx, cancel := context.WithCancel(ctx)
	go g.loop(lctx, 5*time.Millisecond)
	deadline := time.Now().Add(5 * time.Second)
	for len(f.runs()) < n+3 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	if len(f.runs()) < n+3 {
		t.Error("the loop did not check")
	}
	var nilEgress *egress
	if nilEgress.refusal() != "" {
		t.Error("nil egress refused")
	}
}
