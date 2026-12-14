package engine

// A routes request (gateway.RoutesAction): the app is rendered as a deploy
// renders it, and only its routes are applied: its Ingresses and the
// Middlewares they name (who can reach it, the private network's allow
// list, the door). Nothing else is touched: no workload, Service, volume
// or Secret, no backup, no wake, no building block, no prune, and no state
// report, so the app does not restart and its status does not move. The
// gateway sends one when a tunnel-only app may have been deployed while
// the private network's block was not known (gateway/network_routes.go).

import (
	"context"
	"fmt"

	"github.com/hatch-work/hatchyard/internal/engine/generate"
	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// routes runs render for app's routes only, if it has any to apply.
func (e *Engine) routes(ctx context.Context, r *run, app gateway.App, render func() (Result, error)) (Result, error) {
	if !model.HasRoutes(app.State, app.Placed) {
		return Result{}, fmt.Errorf("%s is %s and not ready to route, so it has no routes to apply; its next deploy applies them", app.Name, app.State)
	}
	if app.AllowMode == model.AllowTunnel && app.TunnelBlock == "" {
		// Rendered now it would be closed to everyone, and a run that
		// succeeds is not sent again: failing, it is (network_routes.go).
		return Result{}, fmt.Errorf("the private network's address range for %s could not be read, so its routes were not changed; Hatchyard tries again within a minute", app.Name)
	}
	r.routesOnly = true
	res, err := render()
	if err != nil {
		return Result{}, fmt.Errorf("%s", r.scrub(err.Error()))
	}
	return res, nil
}

// routeKinds are the kinds a routes request applies.
func routeKind(o generate.Object) bool {
	switch {
	case o.GetKind() == "Ingress" && o.GetAPIVersion() == "networking.k8s.io/v1":
		return true
	case o.GetKind() == "Middleware" && o.GetAPIVersion() == "traefik.io/v1alpha1":
		return true
	}
	return false
}

// applyRoutes applies the Middlewares of sets, then their Ingresses, in
// namespace ns, and nothing else.
func (e *Engine) applyRoutes(ctx context.Context, r *run, app gateway.App, ns string, sets [][]generate.Object) (Result, error) {
	var mws, ings []generate.Object
	for _, set := range sets {
		for _, o := range set {
			if !routeKind(o) {
				continue
			}
			if o.GetNamespace() != "" && o.GetNamespace() != ns {
				return Result{}, fmt.Errorf("the generator put %s %s in namespace %s, not %s", o.GetKind(), o.GetName(), o.GetNamespace(), ns)
			}
			if o.GetKind() == "Middleware" {
				mws = append(mws, o)
			} else {
				ings = append(ings, o)
			}
		}
	}
	objs := append(mws, ings...)
	if len(objs) == 0 {
		r.logf("%s has no routes to apply.", app.Name)
		return Result{}, nil
	}
	manifests, err := generate.YAML(objs)
	if err != nil {
		return Result{}, err
	}
	r.logf("Applying the routes of %s (%d objects); nothing else is changed.", app.Name, len(objs))
	if err := e.Cluster.Apply(ctx, ns, manifests); err != nil {
		return Result{}, err
	}
	res := Result{Hosts: []string{}, URLs: []string{}}
	return res, nil
}
