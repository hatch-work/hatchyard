package cli

// The agent counts the shared database instances' connections every
// minute and sends the counts to the gateway, whose health check raises
// data_connections when one runs short. The gateway may only read the
// cluster, so it cannot ask the databases itself; the agent already runs
// SQL in them as their administrator. Counts and login names only.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"time"

	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/config"
	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
	"github.com/hatch-work/hatchyard/internal/shareddb"
)

const (
	// agentConnsEvery is how often the agent counts the connections.
	agentConnsEvery = time.Minute
	// agentConnsWarnEvery is how often, at most, it logs that it could not.
	agentConnsWarnEvery = time.Hour
)

// connsEnv is how the agent reads the counts and sends them.
type connsEnv struct {
	// query runs cmd in the shared instance's pod and returns its output;
	// cluster.ErrNoSharedInstance when the instance was never made.
	query func(ctx context.Context, instance string, cmd []string) (string, error)
	send  func(ctx context.Context, rep gateway.DataConnectionsReport) error
}

// newConnsEnv connects to the box's cluster and, with the agent key, to
// its gateway. Tests replace it.
var newConnsEnv = func(dir string) (*connsEnv, error) {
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
	return &connsEnv{query: kube.QueryShared, send: client.New(cfg.Gateway.URL, ak).ReportDataConnections}, nil
}

// countConnections counts every shared instance that is there. It fails,
// sending nothing, when one that is there cannot be read: a partial count
// would look like that instance had gone, and clear its problem.
func countConnections(ctx context.Context, query func(context.Context, string, []string) (string, error)) (gateway.DataConnectionsReport, error) {
	rep := gateway.DataConnectionsReport{Instances: []gateway.DataConnections{}}
	for _, in := range shareddb.Instances {
		out, err := query(ctx, in.Name, in.ConnectionsCommand())
		if errors.Is(err, cluster.ErrNoSharedInstance) {
			continue
		}
		if err != nil {
			return gateway.DataConnectionsReport{}, fmt.Errorf("could not count the shared %s's connections: %w", in.Title, err)
		}
		c, err := shareddb.ParseConnections(out)
		if err != nil {
			return gateway.DataConnectionsReport{}, fmt.Errorf("could not count the shared %s's connections: %w", in.Title, err)
		}
		dc := gateway.DataConnections{Instance: in.Name, Max: c.Max, Used: c.Used, Logins: []gateway.LoginConnections{}}
		for _, l := range c.Logins {
			dc.Logins = append(dc.Logins, gateway.LoginConnections{Login: l.Login, Count: l.Count})
		}
		rep.Instances = append(rep.Instances, dc)
	}
	return rep, nil
}

// maybeCountConnections counts and sends the connections, once a minute.
func (a *agent) maybeCountConnections(ctx context.Context) {
	now := time.Now()
	if !a.lastConns.IsZero() && now.Sub(a.lastConns) < agentConnsEvery {
		return
	}
	a.lastConns = now
	err := func() error {
		if a.conns == nil {
			env, err := newConnsEnv(a.dir)
			if err != nil {
				return err
			}
			a.conns = env
		}
		cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		rep, err := countConnections(cctx, a.conns.query)
		if err != nil {
			return err
		}
		if err := a.conns.send(cctx, rep); err != nil {
			return fmt.Errorf("could not send the shared databases' connection counts to the gateway: %w", err)
		}
		return nil
	}()
	if err != nil && ctx.Err() == nil && (a.connsWarned.IsZero() || now.Sub(a.connsWarned) >= agentConnsWarnEvery) {
		a.connsWarned = now
		a.logf(ctx, slog.LevelWarn, "%s The health check cannot warn about running out of database connections until this works.", a.scrub(sentence(err)))
	}
}
