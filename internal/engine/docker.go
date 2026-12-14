package engine

// The Docker runtime (the Docker edition, docs/specs/2026-12-12-docker-
// edition.md section 6): the same resolved plan as kube.go, rendered by
// internal/dockerrender and run by internal/dockerruntime. What is the
// same on both stays in deploy.go: the recipe check, inputs, values,
// requirements, shared databases, setup, reports and scrubbing.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/dockerapi"
	"github.com/hatch-work/hatchyard/internal/dockerrender"
	"github.com/hatch-work/hatchyard/internal/dockerruntime"
	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/hyprobe"
	"github.com/hatch-work/hatchyard/internal/recipes"
	"github.com/hatch-work/hatchyard/internal/shareddb"
)

// DockerRuntime is where apps run in the Docker edition:
// *dockerruntime.Runtime is one. When Engine.Docker is set, the engine
// uses it and never Cluster.
type DockerRuntime interface {
	// Deploy makes the app run as planned, waiting for each container to
	// be healthy, and puts its routes; a failure puts back what ran.
	Deploy(ctx context.Context, p dockerrender.Plan) error
	// PlaceNetwork makes the app's network, with its egress rules, when it
	// is not there.
	PlaceNetwork(ctx context.Context, p dockerrender.Plan) error
	Remove(ctx context.Context, appID string, purge bool) (dockerruntime.Removed, error)
	// AppCall sends one request to the app's own port, from inside its
	// container.
	AppCall(ctx context.Context, appID string, port int, path string, c hyprobe.Call, maxBody int64) (hyprobe.Answer, error)
	// RouteHosts are the public hosts routed now, each with its app's id.
	RouteHosts(ctx context.Context) (map[string]string, error)

	SharedAdmin(ctx context.Context, instance string) (shareddb.Admin, error)
	EnsureShared(ctx context.Context, in shareddb.Instance, res *recipes.Resolved) error
	SharedSQL(ctx context.Context, instance, sql string) error
}

// appURL is the address people open for host.
func (e *Engine) appURL(host string) string {
	if e.AppURL != nil {
		return e.AppURL(host)
	}
	return "https://" + host
}

// placeDocker places p on Docker. An app whose setup is not done runs
// with no route; once it is set up, it is deployed again with them.
func (e *Engine) placeDocker(ctx context.Context, r *run, p placement) (Result, error) {
	app, rec, top := p.app, p.rec, p.top
	if r.routesOnly {
		return Result{}, errors.New("this server runs apps with Docker, which has no private network, so there are no routes to apply")
	}
	// Hosts: none of the app's may be routed to another app.
	routed, err := e.Docker.RouteHosts(ctx)
	if err != nil {
		return Result{}, err
	}
	var others []string
	for h, owner := range routed {
		if owner != app.ID {
			others = append(others, h)
		}
	}
	for _, n := range p.nodes {
		if err := n.resolved.CheckHosts(others); err != nil {
			return Result{}, err
		}
	}
	plan := dockerrender.Plan{
		AppID:      app.ID,
		Shared:     sharedPeers(r.shared, top.App),
		Publish:    !p.pending,
		Restricted: app.Restricted(),
		Allow:      app.AllowCIDRs(),
	}
	for _, n := range p.nodes {
		plan.Nodes = append(plan.Nodes, n.resolved)
	}
	// Its databases on the shared instances, and its network, before the
	// app counts as placed and before it starts.
	if err := e.provisionSharedDocker(ctx, r, app, p.all); err != nil {
		return Result{}, err
	}
	if err := e.Docker.PlaceNetwork(ctx, plan); err != nil {
		return Result{}, err
	}
	e.report(ctx, r, app.ID, gateway.AppStatus{State: "installing", Message: "network ready", Placed: true})
	r.logf("Starting %s (%s %s)…", app.Name, rec.Name, rec.Version)
	if err := e.Docker.Deploy(ctx, plan); err != nil {
		return Result{}, err
	}
	if p.pending {
		topNode := p.nodes[len(p.nodes)-1]
		switch {
		case rec.Bootstrap.Manual && !p.publish:
			return Result{}, &SetupError{Msg: manualMessage(rec)}
		case rec.Bootstrap.Manual:
			if err := e.setupCheck(ctx, r, app, topNode); err != nil {
				if errors.Is(err, context.Canceled) {
					return Result{}, err
				}
				return Result{}, &SetupError{Failed: true, Msg: fmt.Sprintf("%s was not published, and stays private: %s", app.Name, r.scrub(err.Error()))}
			}
			at := e.now().UTC().Format(time.RFC3339)
			if err := e.Gateway.PutAppGenerated(ctx, app.ID, app.Name+"."+recipes.SetupConfirmed, []byte(at)); err != nil {
				return Result{}, fmt.Errorf("could not keep in the gateway that the setup was done: %w", err)
			}
			r.logf("The setup of %s is done; it gets its public address now.", app.Name)
		default:
			if err := e.bootstrap(ctx, r, app, topNode, p.secrets); err != nil {
				if errors.Is(err, context.Canceled) {
					return Result{}, err
				}
				return Result{}, &SetupError{Failed: true, Msg: fmt.Sprintf("%s runs, but its first-run setup failed, so it stays private with no public address: %s. Fix the cause and choose Upgrade to try the setup again.", app.Name, r.scrub(err.Error()))}
			}
		}
		r.logf("Giving %s its public address…", app.Name)
		plan.Publish = true
		if err := e.Docker.Deploy(ctx, plan); err != nil {
			return Result{}, err
		}
	}
	res := Result{Hosts: []string{}, URLs: []string{}}
	for _, h := range top.Hosts {
		res.Hosts = append(res.Hosts, h.Host)
		res.URLs = append(res.URLs, e.appURL(h.Host))
	}
	if len(res.URLs) > 0 {
		r.logf("%s is ready at %s", app.Name, strings.Join(res.URLs, ", "))
	} else {
		r.logf("%s is ready.", app.Name)
	}
	return res, nil
}

// provisionSharedDocker makes sure each shared instance the app uses runs,
// then makes the app's database and login on it (or puts them right). The
// instance joins the app's network when the app is deployed.
func (e *Engine) provisionSharedDocker(ctx context.Context, r *run, app gateway.App, all map[string]*recipes.Recipe) error {
	ready := map[string]bool{}
	for _, u := range r.shared {
		if !ready[u.in.Name] {
			admin, err := e.Docker.SharedAdmin(ctx, u.in.Name)
			if err != nil {
				return err
			}
			r.remember(admin.Password, admin.Key)
			rec := all[u.in.Recipe]
			res, err := u.in.Resolve(rec, admin, e.Domain)
			if err != nil {
				return err
			}
			r.logf("Starting the shared %s (%s %s)…", u.in.Title, rec.Name, rec.Version)
			if err := e.Docker.EnsureShared(ctx, u.in, res); err != nil {
				return err
			}
			ready[u.in.Name] = true
		}
		sql, err := u.in.ProvisionSQL(u.db)
		if err != nil {
			return err
		}
		r.logf("Making %s's database on the shared %s…", app.Name, u.in.Title)
		if err := e.Docker.SharedSQL(ctx, u.in.Name, sql); err != nil {
			return fmt.Errorf("could not make %s's database on the shared %s: %w", app.Name, u.in.Title, err)
		}
	}
	return nil
}

// sharedExec runs sql in shared instance in: on Docker through the
// runtime, else in its pod. cluster.ErrNoSharedInstance means it was
// never made.
func (e *Engine) sharedExec(ctx context.Context, in shareddb.Instance, sql string) error {
	if e.Docker == nil {
		return e.Cluster.ExecShared(ctx, in.Name, in.ExecCommand(), strings.NewReader(sql))
	}
	err := e.Docker.SharedSQL(ctx, in.Name, sql)
	if errors.Is(err, dockerapi.ErrNotFound) {
		return cluster.ErrNoSharedInstance
	}
	return err
}

// appCall sends one setup request to the app: on Docker from inside its
// container, else to a ready pod.
func (e *Engine) appCall(ctx context.Context, app gateway.App, name string, port int, call cluster.HTTPCall) (cluster.AppAnswer, error) {
	if e.Docker == nil {
		return e.Cluster.AppRequest(ctx, app.Namespace, app.ID, name, port, call, recipes.MaxBootAnswer)
	}
	if name != app.Name {
		return cluster.AppAnswer{}, fmt.Errorf("a setup request goes to the app itself, not %s", name)
	}
	c := hyprobe.Call{Method: call.Method, Headers: map[string]string{}, Body: call.Body}
	for k, v := range call.Headers {
		c.Headers[k] = v
	}
	if len(call.Body) > 0 && c.Headers["Content-Type"] == "" {
		// As on Kubernetes: a body is sent as JSON.
		c.Headers["Content-Type"] = "application/json"
	}
	a, err := e.Docker.AppCall(ctx, app.ID, port, call.Path, c, recipes.MaxBootAnswer)
	return cluster.AppAnswer{Status: a.Status, Body: a.Body}, err
}

// removeApp takes the app's containers, network and routes away: its
// volumes too with purge. kept says data was kept.
func (e *Engine) removeApp(ctx context.Context, app gateway.App, purge bool) (bool, error) {
	if e.Docker == nil {
		return e.Cluster.RemoveApp(ctx, app.Namespace, app.ID, purge)
	}
	rm, err := e.Docker.Remove(ctx, app.ID, purge)
	return len(rm.Kept) > 0, err
}
