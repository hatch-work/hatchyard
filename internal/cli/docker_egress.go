package cli

// The runner's egress rules (spec section 4.5): applied by the one-shot
// netguard container at start and after every request (app networks come
// and go), and checked every 5 minutes, since Docker rebuilds its chains
// when it restarts. While they cannot be put in place, the runner starts no
// apps and says why.

import (
	"context"
	"fmt"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/hatch-work/hatchyard/internal/subnets"
)

// egressCheckEvery is how often the runner checks the rules.
const egressCheckEvery = 5 * time.Minute

// netguardRunner runs "hatchyard netguard <args>" in its container.
type netguardRunner func(ctx context.Context, args ...string) (string, error)

type egress struct {
	run   netguardRunner
	alloc *subnets.Allocator
	logf  func(string, ...any)

	mu  sync.Mutex
	err error
}

// hostRoutes are the host's routes, read by netguard on the host's network:
// the runner has no network of its own to read them from.
func hostRoutes(ctx context.Context, run netguardRunner) ([]netip.Prefix, error) {
	out, err := run(ctx, "routes")
	if err != nil {
		return nil, err
	}
	return subnets.ParsePrefixes(strings.Fields(out)), nil
}

func (g *egress) args(ctx context.Context, sub string) ([]string, error) {
	rng, err := g.alloc.Range(ctx)
	if err != nil {
		return nil, err
	}
	subs, err := g.alloc.Subnets(ctx)
	if err != nil {
		return nil, err
	}
	args := []string{sub, "--range", rng.String()}
	for _, s := range subs {
		args = append(args, "--subnet", s.String())
	}
	return args, nil
}

// apply puts the rules in place for the app range and every app network.
func (g *egress) apply(ctx context.Context) error {
	args, err := g.args(ctx, "apply")
	if err == nil {
		_, err = g.run(ctx, args...)
	}
	g.mu.Lock()
	g.err = err
	g.mu.Unlock()
	if err != nil {
		g.logf("Could not put the egress rules in place: %v", err)
	}
	return err
}

// check checks the rules, and puts them back when they are not in place.
func (g *egress) check(ctx context.Context) {
	args, err := g.args(ctx, "check")
	if err == nil {
		if _, err = g.run(ctx, args...); err == nil {
			g.mu.Lock()
			g.err = nil
			g.mu.Unlock()
			return
		}
	}
	g.logf("The egress rules are not in place (%v); putting them back.", err)
	_ = g.apply(ctx)
}

// loop checks the rules every interval until ctx ends.
func (g *egress) loop(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			g.check(ctx)
		}
	}
}

// refusal is why apps cannot be started now, or "".
func (g *egress) refusal() string {
	if g == nil {
		return ""
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.err == nil {
		return ""
	}
	return fmt.Sprintf("Hatchyard could not put its egress rules in place, so it starts no apps: without them an app could reach this server's private networks. The cause: %v. Hatchyard needs Docker's iptables firewall on Linux (the DOCKER-USER chain); the runner tries again every 5 minutes, or restart it with: docker compose -p hatchyard restart runner", g.err)
}
