package cli

// The agent retires a shared database instance (hatchyard-data) that no
// app needs any more: once it holds no database at all and no app is
// recorded on it, it is marked, and a day later, still so, its objects and
// its volume are deleted. Its administrator values are kept, so an app
// that needs it later gets it back as it was.
//
// A database is never deleted here: an instance that holds any, an app's
// kept one (a removed app's data, kept until it is purged) or one made by
// hand, is never retired. The agent takes requests one at a time, and this
// runs between them, so no install is making a database meanwhile; one
// that comes later makes the instance again.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/config"
	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
	"github.com/hatch-work/hatchyard/internal/shareddb"
)

const (
	// agentRetireEvery is how often the agent looks.
	agentRetireEvery = time.Hour
	// sharedRetireAfter is how long an instance stays unused before it
	// is retired.
	sharedRetireAfter = 24 * time.Hour
)

// retireEnv is how the agent looks at the shared instances and retires
// one. Tests replace it.
type retireEnv struct {
	apps        func(ctx context.Context) ([]gateway.App, error)
	query       func(ctx context.Context, instance string, cmd []string) (string, error)
	unusedSince func(ctx context.Context, instance string) (time.Time, error)
	mark        func(ctx context.Context, instance string, since time.Time) error
	access      func(ctx context.Context, instance string) (int, error)
	retire      func(ctx context.Context, instance string) ([]string, error)
}

// newRetireEnv connects to the box's cluster and its gateway (with the
// operator key, which may read the apps).
var newRetireEnv = func(dir, url, key string) (*retireEnv, error) {
	cfg, err := config.LoadInstall(dir)
	if err != nil {
		return nil, err
	}
	kube, _, err := cluster.Connect(cfg.Kubeconfig)
	if err != nil {
		return nil, err
	}
	return &retireEnv{apps: client.New(url, key).ListApps, query: kube.QueryShared, unusedSince: kube.SharedUnusedSince,
		mark: kube.MarkSharedUnused, access: kube.SharedAccessCount, retire: kube.RetireShared}, nil
}

// retireShared looks at every shared instance once, and retires those
// unused for sharedRetireAfter. It returns the retired instances.
func retireShared(ctx context.Context, env *retireEnv, now time.Time) ([]string, error) {
	apps, err := env.apps(ctx)
	if err != nil {
		return nil, fmt.Errorf("could not read the apps from the gateway: %w", err)
	}
	var retired []string
	var errs []error
	for _, in := range shareddb.Instances {
		ok, err := retireOne(ctx, env, in, apps, now)
		if err != nil {
			errs = append(errs, err)
		}
		if ok {
			retired = append(retired, in.Name)
		}
	}
	return retired, errors.Join(errs...)
}

// sharedInUse says whether an app is recorded on the instance: any app
// with a database on it that is not removed with its data.
func sharedInUse(apps []gateway.App, instance string) bool {
	for _, a := range apps {
		if a.State == "removed" && !a.DataKept {
			continue
		}
		for _, d := range a.Dependencies {
			if d.Shared && d.Instance == instance {
				return true
			}
		}
	}
	return false
}

func retireOne(ctx context.Context, env *retireEnv, in shareddb.Instance, apps []gateway.App, now time.Time) (bool, error) {
	since, err := env.unusedSince(ctx, in.Name)
	if errors.Is(err, cluster.ErrNoSharedInstance) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// In use: take any mark away, so the wait starts again next time.
	inUse := func() (bool, error) {
		if since.IsZero() {
			return false, nil
		}
		return false, env.mark(ctx, in.Name, time.Time{})
	}
	if sharedInUse(apps, in.Name) {
		return inUse()
	}
	out, err := env.query(ctx, in.Name, in.DatabasesCommand())
	if errors.Is(err, cluster.ErrNoSharedInstance) {
		return false, nil
	}
	if err != nil {
		// Not known to be empty: not retired.
		if _, merr := inUse(); merr != nil {
			return false, merr
		}
		return false, fmt.Errorf("could not list the shared %s's databases: %w", in.Title, err)
	}
	dbs, err := shareddb.ParseDatabases(out)
	if err != nil {
		if _, merr := inUse(); merr != nil {
			return false, merr
		}
		return false, fmt.Errorf("could not list the shared %s's databases: %w", in.Title, err)
	}
	if len(dbs) > 0 {
		return inUse()
	}
	n, err := env.access(ctx, in.Name)
	if err != nil {
		return false, err
	}
	if n > 0 {
		return inUse()
	}
	if since.IsZero() {
		return false, env.mark(ctx, in.Name, now)
	}
	if now.Sub(since) < sharedRetireAfter {
		return false, nil
	}
	if _, err := env.retire(ctx, in.Name); err != nil {
		return false, fmt.Errorf("could not retire the shared %s: %w", in.Title, err)
	}
	return true, nil
}

// maybeRetireShared retires unused shared instances, once an hour.
func (a *agent) maybeRetireShared(ctx context.Context) {
	now := time.Now()
	if !a.lastRetire.IsZero() && now.Sub(a.lastRetire) < agentRetireEvery {
		return
	}
	a.lastRetire = now
	if a.retire == nil {
		env, err := newRetireEnv(a.dir, a.url, a.key)
		if err != nil {
			a.logf(ctx, slog.LevelWarn, "could not look for unused shared databases: %s", a.scrub(sentence(err)))
			return
		}
		a.retire = env
	}
	cctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	retired, err := retireShared(cctx, a.retire, now)
	for _, in := range retired {
		a.logf(ctx, slog.LevelInfo, "retired the shared %s: no app has used it for a day and it held no database. It comes back when an app needs it", in)
	}
	if err != nil && ctx.Err() == nil {
		a.logf(ctx, slog.LevelWarn, "could not look for unused shared databases: %s", a.scrub(sentence(err)))
	}
}
