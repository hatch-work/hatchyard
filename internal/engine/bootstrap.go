package engine

// Bootstrap: the app's first-run setup (recipes/bootstrap.go), run once the
// app is ready and before it has a public address.
//
// The engine applies the app without its Ingress, waits for it, then sends
// the recipe's steps to a ready pod through the cluster (Cluster.AppRequest:
// a port-forward stream, nothing listening on the box). Generated values and
// captures are kept in the gateway as they are made, so a retry after a
// failed step skips the steps that already captured what they make. The
// outputs go to the gateway with the agent key; only then is the Ingress
// applied. A failed bootstrap leaves the app private, in state needs-setup,
// with the reason.
//
// A recipe with bootstrap: manual stays private until a person confirmed
// its setup was done (the publish action). The confirmation is kept as the
// generated value recipes.SetupConfirmed.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/recipes"
)

// SetupError is an app that runs but stays private because its setup is
// not done. Failed says the bootstrap failed (the request fails); a manual
// setup that waits for a person is not a failure.
type SetupError struct {
	Msg    string
	Failed bool
}

func (e *SetupError) Error() string { return e.Msg }

// bootTries is how often one step is tried when the app cannot be reached.
const bootTries = 3

// bootPending says whether the app's setup is still to do.
func bootPending(rec *recipes.Recipe, app gateway.App, secrets gateway.AppSecrets) bool {
	b := rec.Bootstrap
	switch {
	case b == nil:
		return false
	case b.Manual:
		return secrets.Generated[app.Name+"."+recipes.SetupConfirmed] == ""
	}
	for _, o := range b.OutputNames() {
		if secrets.Outputs[app.Name+"."+o] == "" {
			return true
		}
	}
	return false
}

// manualMessage tells a person how to finish a manual setup.
func manualMessage(rec *recipes.Recipe, res *recipes.Resolved) string {
	port := 0
	for _, p := range res.Ports {
		if p.Public {
			port = p.Port
			break
		}
	}
	return fmt.Sprintf("%s runs, but it stays private: its first admin can only be made in its own web page, and whoever opens that page first would become the admin. "+
		"Open it through a private tunnel from your computer: ssh -L %d:localhost:%d root@<your server>, and on the server run k3s kubectl -n %s port-forward svc/%s %d:%d. "+
		"Then open http://localhost:%d, create the admin, and choose Publish in the console to give it its public address.",
		rec.Title, port, port, res.Namespace, res.App, port, port, port)
}

// bootstrap runs the recipe's steps against the app and keeps the outputs.
func (e *Engine) bootstrap(ctx context.Context, r *run, app gateway.App, n *node, secrets gateway.AppSecrets) error {
	res := n.resolved
	b := n.recipe.Bootstrap
	port := 0
	for _, p := range res.Ports {
		if p.Name == b.Port {
			port = p.Port
		}
	}
	if port == 0 {
		return fmt.Errorf("the bootstrap port %s is not one of the app's ports", b.Port)
	}
	key := func(name string) string { return app.Name + "." + name }

	// Values kept from an earlier try: generated ones and captures.
	have := map[string]string{}
	for name := range b.Generate {
		if v := secrets.Generated[key(name)]; v != "" {
			have[name] = v
		}
	}
	for _, s := range b.Steps {
		for name := range s.Capture {
			if v := secrets.Generated[key(name)]; v != "" {
				have[name] = v
			}
		}
	}
	vals, err := res.NewBootValues(have)
	if err != nil {
		return err
	}
	for _, name := range sortedNames(b.Generate) {
		r.remember(vals[name])
		if have[name] == "" {
			if err := e.Gateway.PutAppGenerated(ctx, app.ID, key(name), []byte(vals[name])); err != nil {
				return fmt.Errorf("could not keep the generated value %s in the gateway: %w", name, err)
			}
		}
	}

	for i, s := range b.Steps {
		what := s.Name
		if what == "" {
			what = fmt.Sprintf("step %d", i+1)
		}
		if len(s.Capture) > 0 && allKnown(s.Capture, vals) {
			r.logf("Setting up %s: %s was done before.", app.Name, what)
			continue
		}
		req, err := res.BootRequest(i, vals)
		if err != nil {
			return fmt.Errorf("%s: %w", what, err)
		}
		r.logf("Setting up %s: %s…", app.Name, what)
		call := cluster.HTTPCall{Method: req.Method, Path: req.Path, Headers: req.Headers, Body: req.Body}
		var ans cluster.AppAnswer
		for try := 1; ; try++ {
			ans, err = e.Cluster.AppRequest(ctx, app.Namespace, app.ID, res.App, port, call, recipes.MaxBootAnswer)
			if err == nil || try >= bootTries || ctx.Err() != nil {
				break
			}
			r.logf("Could not reach %s (%v); trying again…", app.Name, err)
			select {
			case <-time.After(e.bootWait()):
			case <-ctx.Done():
			}
		}
		if err != nil {
			return fmt.Errorf("%s: %w", what, err)
		}
		if !s.Expect.OK(ans.Status) {
			return fmt.Errorf("%s: the app answered %s %s with status %d: %s", what, req.Method, req.Path, ans.Status, excerpt(ans.Body))
		}
		for _, name := range sortedNames(s.Capture) {
			v, err := recipes.Capture(ans.Body, s.Capture[name])
			if err != nil {
				return fmt.Errorf("%s: %w", what, err)
			}
			r.remember(v)
			vals[name] = v
			if err := e.Gateway.PutAppGenerated(ctx, app.ID, key(name), []byte(v)); err != nil {
				return fmt.Errorf("could not keep %s in the gateway: %w", name, err)
			}
		}
	}
	outs, err := res.BootOutputs(vals)
	if err != nil {
		return err
	}
	for _, name := range sortedNames(outs) {
		if err := e.Gateway.PutAppOutput(ctx, app.ID, key(name), []byte(outs[name])); err != nil {
			return fmt.Errorf("could not keep the output %s in the gateway: %w", name, err)
		}
	}
	r.logf("%s is set up; its outputs (%s) are sealed in the gateway.", app.Name, strings.Join(sortedNames(outs), ", "))
	return nil
}

func (e *Engine) bootWait() time.Duration {
	if e.Poll > 0 && e.Poll < 2*time.Second {
		return e.Poll
	}
	return 2 * time.Second
}

func allKnown(m map[string]string, vals map[string]string) bool {
	for name := range m {
		if vals[name] == "" {
			return false
		}
	}
	return true
}

func sortedNames[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// excerpt is the start of an answer for an error message. The run scrubs
// every value it knows from it.
func excerpt(b []byte) string {
	s := strings.Join(strings.Fields(string(b)), " ")
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	if s == "" {
		return "(no body)"
	}
	return s
}

// isSetup returns the SetupError in err, if any.
func isSetup(err error) (*SetupError, bool) {
	var se *SetupError
	ok := errors.As(err, &se)
	return se, ok
}
