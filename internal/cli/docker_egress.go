package cli

// The runner's egress rules (spec section 4.5): applied by the one-shot
// netguard container at start, whenever a new app network is made and
// after every request, and checked every 5 minutes, since Docker rebuilds
// its chains when it restarts.
//
// It fails closed. App containers never start on their own (restart
// policy no), so after a reboot nothing of an app runs until the runner
// has put the rules back and started what should run. Whenever the rules
// cannot be put in place, the runner stops every app container, refuses to
// start any, and says why in its log and on the health page; once the rules
// are back, it starts them again.

import (
	"context"
	"fmt"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/hatch-work/hatchyard/internal/subnets"
)

const (
	// egressCheckEvery is how often the runner checks the rules.
	egressCheckEvery = 5 * time.Minute
	// reconcileEvery is how often the runner starts what should run and
	// does not (an app that stopped by itself), while the rules are in
	// place.
	reconcileEvery = 30 * time.Second
)

// netguardRunner runs "hatchyard netguard <args>" in its container.
type netguardRunner func(ctx context.Context, args ...string) (string, error)

type egress struct {
	run   netguardRunner
	alloc *subnets.Allocator
	logf  func(string, ...any)
	// halt stops every app container; resume starts what should run. Both
	// return how many containers they changed.
	halt, resume func(ctx context.Context) (int, error)

	mu  sync.Mutex
	err error
	// upMu keeps resumes one at a time.
	upMu sync.Mutex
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

// set records the outcome of putting the rules in place, and reports
// whether they were missing before.
func (g *egress) set(err error) (wasDown bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	wasDown = g.err != nil
	g.err = err
	return wasDown
}

// apply puts the rules in place for the app range and every app network.
// When it cannot, every app container is stopped. When the rules were
// missing before, what should run is started again, in the background: a
// deploy may hold an app's lock while it calls apply.
func (g *egress) apply(ctx context.Context) error {
	args, err := g.args(ctx, "apply")
	if err == nil {
		_, err = g.run(ctx, args...)
	}
	wasDown := g.set(err)
	if err != nil {
		g.logf("Could not put the egress rules in place: %v", err)
		g.down(ctx)
		return err
	}
	if wasDown {
		g.logf("The egress rules are in place again; starting the apps that should run.")
		go g.up(context.WithoutCancel(ctx))
	}
	return nil
}

// check checks the rules, and puts them back when they are not in place.
func (g *egress) check(ctx context.Context) {
	args, err := g.args(ctx, "check")
	if err == nil {
		if _, err = g.run(ctx, args...); err == nil {
			if g.set(nil) {
				g.up(ctx)
			}
			return
		}
	}
	g.logf("The egress rules are not in place (%v); putting them back.", err)
	_ = g.apply(ctx)
}

// down stops every app container, saying why.
func (g *egress) down(ctx context.Context) {
	if g.halt == nil {
		return
	}
	n, err := g.halt(context.WithoutCancel(ctx))
	if n > 0 {
		g.logf("Stopped %d app containers: without the egress rules an app could reach this server's private networks. They start again once the rules are back.", n)
	}
	if err != nil {
		g.logf("Could not stop every app container: %v", err)
	}
}

// up starts what should run and does not, while the rules are in place.
func (g *egress) up(ctx context.Context) {
	if g.resume == nil || g.refusal() != "" {
		return
	}
	g.upMu.Lock()
	defer g.upMu.Unlock()
	n, err := g.resume(ctx)
	if n > 0 {
		g.logf("Started %d app containers that should run.", n)
	}
	if err != nil {
		g.logf("Could not start every app that should run: %v", err)
	}
}

// loop checks the rules every checkEvery and starts what should run every
// reconcileEvery, until ctx ends.
func (g *egress) loop(ctx context.Context, checkEvery, reconcile time.Duration) {
	ct := time.NewTicker(checkEvery)
	defer ct.Stop()
	rt := time.NewTicker(reconcile)
	defer rt.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ct.C:
			g.check(ctx)
		case <-rt.C:
			g.up(ctx)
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
	return fmt.Sprintf("Hatchyard could not put its egress rules in place, so it has stopped every app and starts none: without the rules an app could reach this server's private networks. The cause: %v. %s", g.err, egressHelp)
}

// egressHelp is what to do when the rules cannot be put in place.
const egressHelp = "Hatchyard needs Docker's own iptables firewall, with its DOCKER-USER chain: Docker Engine 20.10 or newer with iptables left on (no \"iptables\": false in /etc/docker/daemon.json). Check with: sudo iptables -S DOCKER-USER. Fix that, then restart the runner with: docker compose -p hatchyard restart runner. It also tries again every 5 minutes."
