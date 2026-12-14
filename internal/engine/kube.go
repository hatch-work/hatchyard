package engine

// The Kubernetes runtime: an app's resolved plan becomes objects
// (internal/engine/generate) applied to the cluster (Cluster), checked
// against every Ingress, waited for, set up and pruned. Moved here from
// deploy.go unchanged; the Docker runtime is docker.go.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/engine/generate"
	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/recipes"
)

// placement is one app's resolved plan, ready for a runtime to place: the
// catalog, the app's recipe and record, its values, its nodes in install
// order (the app last, top) and whether its setup is still to be done.
type placement struct {
	all     map[string]*recipes.Recipe
	rec     *recipes.Recipe
	app     gateway.App
	secrets gateway.AppSecrets
	nodes   []*node
	top     *recipes.Resolved
	// pending says the app's first-run setup is not done; publish that
	// this request publishes an app set up by hand.
	pending, publish bool
}

// tunnelOf is where app is routed when it is reached only through the
// private network, as the gateway said on its read.
func tunnelOf(app gateway.App) generate.Tunnel {
	return generate.Tunnel{Workspace: app.TunnelWorkspace, Block: app.TunnelBlock}
}

// placeKube places p on the cluster.
func (e *Engine) placeKube(ctx context.Context, r *run, p placement) (_ Result, retErr error) {
	all, rec, app, secrets, nodes, top, pending, publish := p.all, p.rec, p.app, p.secrets, p.nodes, p.top, p.pending, p.publish
	if r.routesOnly && pending {
		// Its address is held back until its setup is done; nothing is
		// rendered, so nothing of its setup is touched either.
		return Result{}, fmt.Errorf("%s waits for its setup, so it has no routes to apply yet", app.Name)
	}
	// Hosts: none of the app's may be served by anything else.
	existing, err := e.Cluster.IngressHosts(ctx)
	if err != nil {
		return Result{}, err
	}
	var others []string
	for _, h := range existing {
		if h.Namespace != app.Namespace {
			others = append(others, h.Host)
		}
	}
	for _, n := range nodes {
		if err := n.resolved.CheckHosts(others); err != nil {
			return Result{}, err
		}
	}
	// The building blocks it runs on, installed and ready first; routes
	// only run on what is there.
	if !r.routesOnly {
		if err := e.ensureBlocks(ctx, r, app.Name, nodes); err != nil {
			return Result{}, err
		}
	}

	// Generate.
	ips, err := e.Cluster.NodeIPs(ctx)
	if err != nil {
		return Result{}, err
	}
	var deps []*recipes.Resolved
	for _, n := range nodes {
		if n.resolved != top {
			deps = append(deps, n.resolved)
		}
	}
	// While a manual setup waits, the gateway may reach its one port, for
	// the private setup page (gateway/setup.go). closedPolicy is the app's
	// NetworkPolicy without that, applied once the app is published.
	manualWait := pending && rec.Bootstrap.Manual
	var closedPolicy *generate.Object
	var sets [][]generate.Object
	for _, n := range nodes {
		place := generate.App{IngressClass: e.IngressClass, Wildcard: e.Wildcard, NodeIPs: ips, Dependency: n.resolved != top}
		if n.resolved == top {
			place.Deps = deps
			place.Reach, place.ReachedBy = wirePeers(app)
			place.Shared = sharedPeers(r.shared, n.resolved.App)
			if manualWait {
				closed, err := generate.Generate(n.resolved, place)
				if err != nil {
					return Result{}, fmt.Errorf("could not build %s's objects: %w", n.resolved.App, err)
				}
				for i := range closed {
					if closed[i].GetKind() == "NetworkPolicy" {
						closedPolicy = &closed[i]
					}
				}
				if place.SetupPort = portOf(n.resolved, rec.Bootstrap.Port); place.SetupPort == 0 {
					return Result{}, fmt.Errorf("the setup port %s is not one of the app's ports", rec.Bootstrap.Port)
				}
			}
		}
		objs, err := generate.Generate(n.resolved, place)
		if err != nil {
			return Result{}, fmt.Errorf("could not build %s's objects: %w", n.resolved.App, err)
		}
		n.objects = objs
		sets = append(sets, objs)
	}
	// Who can reach and open it: the allow list and the door
	// (generate.DoorRouting) on every Ingress of the app and its
	// dependencies, the Middlewares in the first set applied.
	if sets, err = generate.Reach(app.Namespace, app.Name, app.AllowMode, app.AllowCIDRs(), app.Access, tunnelOf(app), sets); err != nil {
		return Result{}, err
	}
	for i, n := range nodes {
		n.objects = sets[i]
	}
	if closedPolicy != nil {
		l := closedPolicy.GetLabels()
		if l == nil {
			l = map[string]string{}
		}
		l[cluster.AppIDLabel] = app.ID
		closedPolicy.SetLabels(l)
		// Whenever the run ends with the app anywhere but waiting for its
		// setup (failed, or published but its last apply failed), the
		// gateway's way to the setup port is closed again.
		defer func() {
			if retErr == nil {
				return
			}
			if se, ok := isSetup(retErr); ok && se != nil {
				return // still needs-setup: the setup page stays reachable
			}
			e.closeSetupPort(ctx, r, app, *closedPolicy)
		}()
	}
	if err := generate.CheckNames(sets...); err != nil {
		return Result{}, err
	}

	// Namespace: through its own closed path, never Apply. Every other
	// object carries the app's id, which removal, kept data and pruning go
	// by.
	var nsLabels map[string]string
	rendered := map[string]bool{}
	for _, n := range nodes {
		kept := n.objects[:0:0]
		for _, o := range n.objects {
			if o.GetKind() == "Namespace" && o.GetAPIVersion() == "v1" {
				if o.GetName() != app.Namespace {
					return Result{}, fmt.Errorf("the generator made namespace %s for app %s", o.GetName(), app.Name)
				}
				nsLabels = o.GetLabels()
				continue
			}
			l := o.GetLabels()
			if l == nil {
				l = map[string]string{}
			}
			l[cluster.AppIDLabel] = app.ID
			o.SetLabels(l)
			rendered[o.GetKind()+"/"+o.GetName()] = true
			kept = append(kept, o)
		}
		n.objects = kept
	}
	if nsLabels == nil {
		return Result{}, errors.New("the generator made no namespace for the app")
	}
	if r.routesOnly {
		var routeSets [][]generate.Object
		for _, n := range nodes {
			routeSets = append(routeSets, n.objects)
		}
		return e.applyRoutes(ctx, r, app, app.Namespace, routeSets)
	}
	var held []generate.Object
	if pending {
		topNode := nodes[len(nodes)-1]
		kept := topNode.objects[:0:0]
		for _, o := range topNode.objects {
			if o.GetKind() == "Ingress" {
				held = append(held, o)
				delete(rendered, o.GetKind()+"/"+o.GetName())
				continue
			}
			kept = append(kept, o)
		}
		topNode.objects = kept
	}
	r.logf("Preparing namespace %s…", app.Namespace)
	if _, err := e.Cluster.EnsureAppNamespace(ctx, app.Namespace, app.ID, nsLabels); err != nil {
		return Result{}, err
	}
	e.report(ctx, r, app.ID, gateway.AppStatus{State: "installing", Message: "namespace ready", Placed: true})
	if err := e.Cluster.KeepAppData(ctx, app.Namespace, app.ID); err != nil {
		return Result{}, err
	}
	// Its databases on the shared instances, before the app starts.
	if err := e.provisionShared(ctx, r, app, all, ips); err != nil {
		return Result{}, err
	}

	// Apply and wait, dependencies first.
	for _, n := range nodes {
		manifests, err := generate.YAML(n.objects)
		if err != nil {
			return Result{}, err
		}
		r.logf("Applying %s (%s %s)…", n.resolved.App, n.recipe.Name, n.recipe.Version)
		if err := e.Cluster.Apply(ctx, app.Namespace, manifests); err != nil {
			if strings.Contains(err.Error(), "does not know the kind Rollout") {
				return Result{}, fmt.Errorf("%s upgrades blue/green, which runs on Argo Rollouts, and the server does not have it yet. Install Argo Rollouts from the building blocks, then try again", n.recipe.Name)
			}
			return Result{}, err
		}
		if err := e.wait(ctx, r, app.Namespace, n); err != nil {
			return Result{}, err
		}
	}
	if pending {
		topNode := nodes[len(nodes)-1]
		// No public address while private: an Ingress from before goes.
		pruned, err := e.Cluster.PruneApp(ctx, app.Namespace, app.ID, rendered)
		if err != nil {
			return Result{}, err
		}
		for _, p := range pruned {
			r.logf("Deleted %s: the app stays private until its setup is done.", p)
		}
		switch {
		case rec.Bootstrap.Manual && !publish:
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
			// Its setup page is closed to the gateway again.
			if closedPolicy != nil {
				held = append([]generate.Object{*closedPolicy}, held...)
			}
		default:
			if err := e.bootstrap(ctx, r, app, topNode, secrets); err != nil {
				if errors.Is(err, context.Canceled) {
					return Result{}, err
				}
				return Result{}, &SetupError{Failed: true, Msg: fmt.Sprintf("%s runs, but its first-run setup failed, so it stays private with no public address: %s. Fix the cause and choose Upgrade to try the setup again.", app.Name, r.scrub(err.Error()))}
			}
		}
		for _, o := range held {
			rendered[o.GetKind()+"/"+o.GetName()] = true
		}
		if len(held) > 0 {
			manifests, err := generate.YAML(held)
			if err != nil {
				return Result{}, err
			}
			r.logf("Giving %s its public address…", app.Name)
			if err := e.Cluster.Apply(ctx, app.Namespace, manifests); err != nil {
				return Result{}, err
			}
		}
	}
	// Prune what this render no longer has (an upgrade that dropped an
	// Ingress, a dependency or a ConfigMap). Only this app id's objects are
	// looked at, and volumes are never pruned.
	pruned, err := e.Cluster.PruneApp(ctx, app.Namespace, app.ID, rendered)
	if err != nil {
		return Result{}, err
	}
	for _, p := range pruned {
		r.logf("Deleted %s, which this version no longer has.", p)
	}
	res := Result{Hosts: []string{}, URLs: []string{}}
	for _, h := range top.Hosts {
		res.Hosts = append(res.Hosts, h.Host)
		res.URLs = append(res.URLs, "https://"+h.Host)
	}
	if len(res.URLs) > 0 {
		r.logf("%s is ready at %s", app.Name, strings.Join(res.URLs, ", "))
	} else {
		r.logf("%s is ready.", app.Name)
	}
	return res, nil
}
