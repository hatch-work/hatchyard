package dockerruntime

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/hatch-work/hatchyard/internal/dockerguard"
)

func TestNetguard(t *testing.T) {
	r, d, _, _ := newRuntime(t)
	d.registry[ownImage] = d.images[ownImage]
	ctx := context.Background()
	out, err := r.Netguard(ctx, "apply", "--range", "10.200.0.0/16", "--subnet", "10.200.1.0/24")
	if err != nil {
		t.Fatal(err)
	}
	if out != "ran netguard apply --range 10.200.0.0/16 --subnet 10.200.1.0/24" {
		t.Errorf("out %q", out)
	}
	c := d.created[len(d.created)-1]
	if c.HostConfig.NetworkMode != "host" || c.Labels[dockerguard.LabelRole] != dockerguard.RoleNetguard ||
		strings.Join(c.HostConfig.CapAdd, ",") != "NET_ADMIN" {
		t.Errorf("spec %+v", c.HostConfig)
	}
	if _, ok := d.containers["hy-netguard"]; ok {
		t.Error("the netguard container was left behind")
	}
	// A check that finds the rules missing exits 1: an error with its words.
	d.netguardExit = 1
	if _, err := r.Netguard(ctx, "check", "--range", "10.200.0.0/16"); err == nil || !strings.Contains(err.Error(), "ran netguard check") {
		t.Errorf("check: %v", err)
	}
	// Nothing but netguard's own words reaches its command line.
	for _, bad := range [][]string{nil, {"apply", "--range", "10.0.0.0/8; rm -rf /"}, {"sh"}, {"apply", "--iptables", "x"}} {
		if _, err := r.Netguard(ctx, bad...); err == nil {
			t.Errorf("%q was run", bad)
		}
	}
}

// Netguard runs share one container name, so they run one at a time.
func TestNetguardOneAtATime(t *testing.T) {
	r, d, _, _ := newRuntime(t)
	d.registry[ownImage] = d.images[ownImage]
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := r.Netguard(context.Background(), "check", "--range", "10.200.0.0/16")
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Error(err)
		}
	}
}

// The egress rules cover a new app network before anything joins it, and a
// deploy stops when they cannot.
func TestOnNetwork(t *testing.T) {
	ctx := context.Background()
	r, d, _, _ := newRuntime(t)
	var calls int
	r.OnNetwork = func(context.Context) error {
		calls++
		if n := len(d.created); n != 0 && d.created[n-1].Labels[dockerguard.LabelRole] != dockerguard.RolePrepare {
			t.Errorf("a container was made before the rules: %s", d.created[n-1].Name)
		}
		return nil
	}
	plan, _ := planFor(t, shipped(t), "uptime-kuma", "status", appA, "example.com")
	if err := r.Deploy(ctx, plan); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Errorf("OnNetwork ran %d times", calls)
	}
	if err := r.Deploy(ctx, plan); err != nil || calls != 1 {
		t.Errorf("a network already there: %v, %d calls", err, calls)
	}
	// PlaceNetwork alone makes the network of a new app, with its rules,
	// and no container.
	plan2, _ := planFor(t, shipped(t), "uptime-kuma", "status2", appB, "example.com")
	made := len(d.created)
	if err := r.PlaceNetwork(ctx, plan2); err != nil || calls != 2 || len(d.created) != made {
		t.Errorf("place network: %v, %d calls, %d containers made", err, calls, len(d.created)-made)
	}
	if _, ok := d.networks["hy-a-"+appB]; !ok {
		t.Error("no network was made")
	}
	r2, _, _, _ := newRuntime(t)
	r2.OnNetwork = func(context.Context) error { return errors.New("no iptables") }
	if err := r2.Deploy(ctx, plan); err == nil || !strings.Contains(err.Error(), "egress rules are not in place") {
		t.Errorf("deploy without rules: %v", err)
	}
}
