package dockerruntime

// What should run, kept by the runner (Runtime.Desired), and the two moves
// that depend on the egress rules: Halt stops every app container when the
// rules are not in place, Resume starts the ones that should run once they
// are. Docker itself never starts them (restart policy no), so after a
// reboot nothing of an app runs before the runner has put the rules back.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/dockerapi"
	"github.com/hatch-work/hatchyard/internal/dockerguard"
	"github.com/hatch-work/hatchyard/internal/dockerrender"
)

// resumeWait bounds the wait for a dependency to be healthy before the
// app that needs it is started.
const resumeWait = 3 * time.Minute

// record changes owner's AppRecord with change; nothing without Desired.
func (r *Runtime) record(ctx context.Context, owner string, change func(*AppRecord)) error {
	if r.Desired == nil {
		return nil
	}
	m, err := r.Desired.Apps(ctx)
	if err != nil {
		return err
	}
	rec := m[owner]
	change(&rec)
	return r.Desired.PutApp(ctx, owner, rec)
}

func (r *Runtime) forget(ctx context.Context, owner string) error {
	if r.Desired == nil {
		return nil
	}
	return r.Desired.DeleteApp(ctx, owner)
}

// planHosts are the hosts of every node of p.
func planHosts(p dockerrender.Plan) []string {
	var out []string
	for _, n := range p.Nodes {
		for _, h := range n.Hosts {
			out = append(out, h.Host)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// appRoles are the roles Halt stops and Resume starts.
func appRole(role string) bool {
	return role == dockerguard.RoleApp || role == dockerguard.RoleDependency || role == dockerguard.RoleShared
}

// Halt stops every running app, dependency and shared database container,
// and keeps what should run as it is, so Resume can start them again. It
// is what the runner does when its egress rules are not in place.
func (r *Runtime) Halt(ctx context.Context) (int, error) {
	cs, err := r.Docker.ListContainers(ctx, map[string]string{dockerguard.LabelManaged: dockerguard.ManagedValue})
	if err != nil {
		return 0, err
	}
	stopped := 0
	var errs []error
	for _, c := range cs {
		if !appRole(c.Labels[dockerguard.LabelRole]) || c.State != "running" {
			continue
		}
		if err := r.Docker.StopContainer(ctx, c.ID, r.stopGrace()); err != nil && !errors.Is(err, dockerapi.ErrNotFound) {
			errs = append(errs, err)
			continue
		}
		stopped++
	}
	return stopped, errors.Join(errs...)
}

// Resume starts the containers of every app and shared instance that
// should run and does not: shared instances first, then each app's
// dependencies (waiting for them to be healthy), then the app. Only call it
// with the egress rules in place.
func (r *Runtime) Resume(ctx context.Context) (int, error) {
	if r.Desired == nil {
		return 0, nil
	}
	m, err := r.Desired.Apps(ctx)
	if err != nil {
		return 0, err
	}
	owners := make([]string, 0, len(m))
	// Caddy keeps no routes across a restart: put back those of apps that
	// should run, once they do.
	for o, rec := range m {
		if rec.Running {
			owners = append(owners, o)
		}
	}
	// Shared instances (shared-<name>) before the apps that use them.
	slices.SortFunc(owners, func(a, b string) int {
		as, bs := strings.HasPrefix(a, "shared-"), strings.HasPrefix(b, "shared-")
		if as != bs {
			if as {
				return -1
			}
			return 1
		}
		return strings.Compare(a, b)
	})
	started := 0
	var errs []error
	for _, o := range owners {
		n, err := r.resumeOwner(ctx, o, m[o])
		started += n
		if err != nil {
			errs = append(errs, err)
		}
	}
	return started, errors.Join(errs...)
}

func (r *Runtime) resumeOwner(ctx context.Context, owner string, rec AppRecord) (int, error) {
	unlock := r.lock(owner)
	defer unlock()
	n, err := r.startOwner(ctx, owner)
	if err != nil {
		return n, err
	}
	if err := r.restoreRoutes(ctx, owner, rec); err != nil {
		return n, fmt.Errorf("could not put back the routes of %s: %w", owner, err)
	}
	return n, nil
}

func (r *Runtime) startOwner(ctx context.Context, owner string) (int, error) {
	cs, err := r.Docker.ListContainers(ctx, map[string]string{dockerguard.LabelApp: owner})
	if err != nil {
		return 0, err
	}
	// The app's own container last.
	slices.SortFunc(cs, func(a, b dockerapi.ContainerSummary) int {
		aa, ba := a.Labels[dockerguard.LabelRole] == dockerguard.RoleApp, b.Labels[dockerguard.LabelRole] == dockerguard.RoleApp
		switch {
		case aa == ba:
			return strings.Compare(firstName(a.Names), firstName(b.Names))
		case aa:
			return 1
		}
		return -1
	})
	started := 0
	for _, c := range cs {
		role := c.Labels[dockerguard.LabelRole]
		if !appRole(role) || c.State == "running" || strings.HasSuffix(firstName(c.Names), "-prev") {
			continue
		}
		if err := r.Docker.StartContainer(ctx, c.ID); err != nil {
			return started, err
		}
		started++
		r.logf("started %s", strings.TrimPrefix(firstName(c.Names), "/"))
		if role != dockerguard.RoleApp {
			if err := r.Docker.WaitHealthy(ctx, c.ID, resumeWait, r.poll()); err != nil {
				return started, err
			}
		}
	}
	return started, nil
}
