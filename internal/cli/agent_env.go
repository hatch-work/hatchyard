package cli

// The agent keeps each built part's environment Secret (<component>-vars,
// cluster/envvars.go) as the gateway last had it written, without the
// gateway's help between checks: a save is written as soon as the gateway
// says it waits, and every model.EnvCheckInterval (and once after the
// agent starts, so also after a restore) each Secret is compared with the
// written version by its keyed mac. One that is missing or was changed by
// hand is written again from the WRITTEN version, never a newer saved one
// the person has not had written yet. When the gateway cannot be reached
// nothing is changed. Nothing here restarts an app, and no value is ever
// logged: lines name the app and the part only.

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"time"

	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/config"
	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/obs"
)

// agentEnvTimeout bounds one write or check of one part.
const agentEnvTimeout = 30 * time.Second

// envSleep waits d or until ctx ends. It is the worker's own, not
// agentDeps.sleep, so the install loop's waits stay its own (tests count
// them).
func envSleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// envAgentEnv is how the agent reaches the gateway (with the agent key)
// and the cluster for the environment. Tests replace it.
type envAgentEnv struct {
	work   func(ctx context.Context, wait time.Duration) (gateway.EnvWork, error)
	values func(ctx context.Context, app, component string, version int) (gateway.EnvValues, error)
	report func(ctx context.Context, app string, r gateway.EnvReport) error
	read   func(ctx context.Context, ns, component string) (map[string]string, bool, error)
	write  func(ctx context.Context, ns, appID, component string, vars map[string]string, version int, mac string) error
	loaded func(ctx context.Context, ns, component string) (bool, error)
}

// newEnvAgentEnv connects to the box's cluster and, with the agent key, to
// its gateway.
var newEnvAgentEnv = func(dir string) (*envAgentEnv, error) {
	cfg, err := config.LoadInstall(dir)
	if err != nil {
		return nil, err
	}
	ak := agentKey(dir)
	if ak == "" {
		return nil, fmt.Errorf("this box has no agent key (%s). Run hatchyard upgrade on the box to make one", filepath.Join(dir, agentKeyFile))
	}
	kube, _, err := cluster.Connect(cfg.Kubeconfig)
	if err != nil {
		return nil, err
	}
	c := client.New(cfg.Gateway.URL, ak)
	return &envAgentEnv{work: c.EnvWork, values: c.AppEnvValues, report: c.ReportAppEnv,
		read: kube.ReadEnvVars, write: kube.WriteEnvVars, loaded: kube.EnvVarsRead}, nil
}

// envKeeper is the agent's environment worker.
type envKeeper struct {
	env  *envAgentEnv
	logf func(ctx context.Context, level slog.Level, format string, args ...any)
	// lastCheck is when every part was last compared with its Secret;
	// zero until the first check, which runs at once.
	lastCheck time.Time
	now       func() time.Time
}

// runEnv keeps the environment Secrets until ctx ends (agent.go starts
// it beside the install loop, so a save is never held up by an install).
func (a *agent) runEnv(ctx context.Context) {
	var k *envKeeper
	b := backoff{}
	var warned time.Time
	for ctx.Err() == nil {
		if k == nil {
			env, err := newEnvAgentEnv(a.dir)
			if err != nil {
				if warned.IsZero() || time.Since(warned) >= agentConnsWarnEvery {
					warned = time.Now()
					a.logf(ctx, slog.LevelWarn, "%s The apps' environment settings are not kept until this works.", a.scrub(sentence(err)))
				}
				envSleep(ctx, b.next())
				continue
			}
			k = &envKeeper{env: env, logf: a.logf, now: time.Now}
		}
		var err error
		if obs.Safely(ctx, "the environment settings round", func() { err = k.round(ctx) }) {
			err = errEnvRetry
		}
		switch {
		case ctx.Err() != nil:
		case errors.Is(err, errEnvRetry):
			envSleep(ctx, b.next())
		case err != nil:
			d := b.next()
			a.logf(ctx, slog.LevelWarn, "could not reach the gateway at %s for the apps' environment settings: %s Nothing is changed until it answers; trying again in %s.", a.url, a.scrub(sentence(err)), d)
			envSleep(ctx, d)
		default:
			b.reset()
		}
	}
}

// errEnvRetry is a round in which a write did not finish (each one was
// logged and reported): the next round waits a little, so a write that
// keeps failing does not run again at once.
var errEnvRetry = errors.New("an environment write did not finish")

// round asks the gateway for the work, waiting while nothing is due, then
// writes what waits and, when the check is due, checks every part. It
// fails only when the gateway cannot be reached: then nothing changed.
func (k *envKeeper) round(ctx context.Context) error {
	wait := model.EnvAgentWait
	if !k.lastCheck.IsZero() {
		wait = min(wait, max(0, model.EnvCheckInterval-k.now().Sub(k.lastCheck)))
	} else {
		wait = 0
	}
	work, err := k.env.work(ctx, wait)
	if err != nil {
		return err
	}
	key, err := hex.DecodeString(work.MACKey)
	if err != nil || len(key) == 0 {
		return errors.New("the gateway sent no key to check the settings with")
	}
	check := k.lastCheck.IsZero() || k.now().Sub(k.lastCheck) >= model.EnvCheckInterval
	done := true
	for _, it := range work.Items {
		if ctx.Err() != nil {
			return nil
		}
		ictx, cancel := context.WithTimeout(ctx, agentEnvTimeout)
		switch {
		case it.SavedVersion != it.WrittenVersion:
			done = k.write(ictx, key, it, it.SavedVersion, false) && done
		case check:
			done = k.check(ictx, key, it) && done
		}
		cancel()
	}
	if check {
		k.lastCheck = k.now()
	}
	if !done {
		return errEnvRetry
	}
	return nil
}

// check compares one part's Secret with its written version: the same, it
// reports whether the app loads it; missing or changed, it writes the
// written version again. It says whether it finished.
func (k *envKeeper) check(ctx context.Context, key []byte, it gateway.EnvWorkItem) bool {
	if it.WrittenVersion == 0 {
		return true
	}
	vars, found, err := k.env.read(ctx, it.Namespace, it.Component)
	if err != nil {
		k.logf(ctx, slog.LevelWarn, "could not read the environment settings of app %s (%s): %s", it.App, it.Component, sentence(err))
		return false
	}
	mac := model.EnvMAC(key, vars)
	clear(vars)
	if found && mac == it.WrittenMAC {
		return k.env.report(ctx, it.App, k.withRead(ctx, it, gateway.EnvReport{Component: it.Component, WrittenVersion: it.WrittenVersion, MAC: mac})) == nil
	}
	what := "were changed on the server"
	if !found {
		what = "were missing on the server"
	}
	k.logf(ctx, slog.LevelInfo, "the environment settings of app %s (%s) %s; writing version %d again", it.App, it.Component, what, it.WrittenVersion)
	return k.write(ctx, key, it, it.WrittenVersion, true)
}

// write writes version of one part's set into its Secret and reports it;
// a failure is reported as the part's problem, in words without a value.
// It says whether it finished.
func (k *envKeeper) write(ctx context.Context, key []byte, it gateway.EnvWorkItem, version int, rewrote bool) bool {
	v, err := k.env.values(ctx, it.App, it.Component, version)
	if err != nil {
		// The gateway did not answer: nothing changes.
		return false
	}
	defer clear(v.Vars)
	if v.Version != version || model.EnvMAC(key, v.Vars) != v.MAC {
		k.fail(ctx, it, version, errors.New("the settings the gateway sent do not match their check"))
		return false
	}
	if err := k.env.write(ctx, it.Namespace, it.App, it.Component, v.Vars, version, v.MAC); err != nil {
		k.fail(ctx, it, version, err)
		return false
	}
	if err := k.env.report(ctx, it.App, k.withRead(ctx, it, gateway.EnvReport{Component: it.Component, WrittenVersion: version, MAC: v.MAC, Rewrote: rewrote})); err != nil {
		return false
	}
	k.logf(ctx, slog.LevelInfo, "wrote version %d of the environment settings of app %s (%s)", version, it.App, it.Component)
	return true
}

// withRead is r with whether the app's pod template loads the part's
// Secret, or, when the cluster could not say, why (ReadProblem): an
// unknown is never reported as not read.
func (k *envKeeper) withRead(ctx context.Context, it gateway.EnvWorkItem, r gateway.EnvReport) gateway.EnvReport {
	readOK, err := k.env.loaded(ctx, it.Namespace, it.Component)
	if err != nil {
		r.ReadProblem = sentence(err)
		k.logf(ctx, slog.LevelWarn, "could not read whether app %s (%s) loads its environment settings: %s", it.App, it.Component, r.ReadProblem)
		return r
	}
	r.ReadOK = readOK
	return r
}

func (k *envKeeper) fail(ctx context.Context, it gateway.EnvWorkItem, version int, err error) {
	msg := sentence(err)
	k.logf(ctx, slog.LevelWarn, "could not write version %d of the environment settings of app %s (%s): %s", version, it.App, it.Component, msg)
	_ = k.env.report(ctx, it.App, gateway.EnvReport{Component: it.Component, WrittenVersion: version, Problem: msg})
}
