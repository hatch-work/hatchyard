package engine

// Bootstrap: the app's first-run setup (recipes/bootstrap.go), run once the
// app is ready and before it has a public address.
//
// The engine applies the app without its Ingress (deleting one left from
// before), waits for it, then sends the recipe's steps to a ready pod
// (Cluster.AppRequest: a port-forward stream, or for a pod in gVisor a
// connection to the pod's address from the server; nothing listens on the
// box). Generated values are kept in the gateway before the
// first request, so every try uses the same ones; captures (a session token)
// are never kept. When a step's answer says the work was done before (the
// admin exists), the recipe's on_conflict steps run instead, from the start,
// so a retry always reaches the same end state. The outputs go to the
// gateway with the agent key; only then is the Ingress applied. A failed
// bootstrap leaves the app private, in state needs-setup, with the reason.
//
// A recipe with bootstrap: manual stays private until a person published
// it. Publishing first asks the app, through the recipe's setup_check (a
// JSON GET, or a question over socket.io), whether its setup is done, and
// refuses unless the app says so; the confirmation is kept as the
// generated value recipes.SetupConfirmed.
//
// An app that was running before this engine existed was set up by hand
// then: it is marked recipes.SetupLegacy and keeps its address.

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
	case secrets.Generated[app.Name+"."+recipes.SetupLegacy] != "":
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

// legacyApp says the app was public before its setup could be pending: it
// was installed before automatic setup existed. An app installed since
// never reaches running with an address until its setup is done.
func legacyApp(app gateway.App) bool {
	return app.State == "running" && len(app.Hosts) > 0
}

// manualMessage tells a person how to finish a manual setup: through the
// console's Finish setup link (gateway/setup.go), never a tunnel.
func manualMessage(rec *recipes.Recipe) string {
	return fmt.Sprintf("%s runs, but it stays private: its first admin can only be made in its own web page, and whoever opened that page first would become the admin. "+
		"Choose Finish setup on this app's page in the console: it opens %s's own setup page privately, only for you, for 30 minutes. "+
		"Create the admin there, then choose publish to give the app its public address.",
		rec.Title, rec.Title)
}

// portOf is the number of the named port.
func portOf(res *recipes.Resolved, name string) int {
	for _, p := range res.Ports {
		if p.Name == name {
			return p.Port
		}
	}
	return 0
}

// setupCheck asks the app whether a manual setup is done.
func (e *Engine) setupCheck(ctx context.Context, r *run, app gateway.App, n *node) error {
	b := n.recipe.Bootstrap
	c := b.SetupCheck
	if c == nil {
		r.logf("%s has no setup check; publishing on the word of the person who did the setup.", app.Name)
		return nil
	}
	port := portOf(n.resolved, b.Port)
	if port == 0 {
		return fmt.Errorf("the setup check's port %s is not one of the app's ports", b.Port)
	}
	var done bool
	var err error
	if c.SocketIO != nil {
		// Several requests in one socket.io session; any error is
		// "could not tell", so the app stays private.
		done, err = c.SocketIO.SetupDone(func(call recipes.SocketCall) (int, []byte, error) {
			ans, err := e.request(ctx, r, app, n.resolved.App, port, cluster.HTTPCall{Method: call.Method, Path: call.Path, Body: call.Body})
			return ans.Status, ans.Body, err
		})
	} else {
		var ans cluster.AppAnswer
		ans, err = e.request(ctx, r, app, n.resolved.App, port, cluster.HTTPCall{Method: "GET", Path: c.Path})
		if err != nil {
			return fmt.Errorf("could not ask %s whether its setup is done: %w", app.Name, err)
		}
		done, err = c.SetupDone(ans.Status, ans.Body)
	}
	if err != nil {
		return fmt.Errorf("could not tell from %s whether its setup is done: %w", app.Name, err)
	}
	if !done {
		return fmt.Errorf("%s still shows its setup page, so no admin was made yet. Make the admin first (whoever opens a public setup page would become the admin), then publish again", n.recipe.Title)
	}
	return nil
}

// request sends one call, trying again when the app cannot be reached.
func (e *Engine) request(ctx context.Context, r *run, app gateway.App, name string, port int, call cluster.HTTPCall) (cluster.AppAnswer, error) {
	var ans cluster.AppAnswer
	var err error
	for try := 1; ; try++ {
		ans, err = e.Cluster.AppRequest(ctx, app.Namespace, app.ID, name, port, call, recipes.MaxBootAnswer)
		if err == nil || try >= bootTries || ctx.Err() != nil {
			return ans, err
		}
		r.logf("Could not reach %s (%v); trying again…", app.Name, err)
		select {
		case <-time.After(e.bootWait()):
		case <-ctx.Done():
		}
	}
}

// conflict is a step whose answer says the work may have been done before.
type conflict struct{ err error }

func (c *conflict) Error() string { return c.err.Error() }
func (c *conflict) Unwrap() error { return c.err }

// runSteps sends one sequence and returns the boot values it ends with.
func (e *Engine) runSteps(ctx context.Context, r *run, app gateway.App, n *node, port int, steps []recipes.BootStep, start map[string]string) (map[string]string, error) {
	vals := map[string]string{}
	for k, v := range start {
		vals[k] = v
	}
	res := n.resolved
	for i, s := range steps {
		what := s.Name
		if what == "" {
			what = fmt.Sprintf("step %d", i+1)
		}
		req, err := res.StepRequest(s, vals)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", what, err)
		}
		r.logf("Setting up %s: %s…", app.Name, what)
		ans, err := e.request(ctx, r, app, res.App, port, cluster.HTTPCall{Method: req.Method, Path: req.Path, Headers: req.Headers, Body: req.Body})
		if err != nil {
			return nil, fmt.Errorf("%s: %w", what, err)
		}
		if !s.Expect.OK(ans.Status) {
			return nil, &conflict{fmt.Errorf("%s: the app answered %s %s with status %d: %s", what, req.Method, req.Path, ans.Status, excerpt(ans.Body))}
		}
		for _, name := range sortedNames(s.Capture) {
			v, err := recipes.Capture(ans.Body, s.Capture[name])
			if err != nil {
				return nil, &conflict{fmt.Errorf("%s: %w", what, err)}
			}
			r.remember(v)
			vals[name] = v
		}
	}
	return vals, nil
}

// bootstrap runs the recipe's steps against the app and keeps the outputs.
func (e *Engine) bootstrap(ctx context.Context, r *run, app gateway.App, n *node, secrets gateway.AppSecrets) error {
	res := n.resolved
	b := n.recipe.Bootstrap
	port := portOf(res, b.Port)
	if port == 0 {
		return fmt.Errorf("the bootstrap port %s is not one of the app's ports", b.Port)
	}
	key := func(name string) string { return app.Name + "." + name }

	// Generated values: kept before the first request, so every try uses
	// the same admin password.
	have := map[string]string{}
	for name := range b.Generate {
		if v := secrets.Generated[key(name)]; v != "" {
			have[name] = v
		}
	}
	gen, err := res.NewBootValues(have)
	if err != nil {
		return err
	}
	for _, name := range sortedNames(b.Generate) {
		r.remember(gen[name])
		if have[name] == "" {
			if err := e.Gateway.PutAppGenerated(ctx, app.ID, key(name), []byte(gen[name])); err != nil {
				return fmt.Errorf("could not keep the generated value %s in the gateway: %w", name, err)
			}
		}
	}

	vals, err := e.runSteps(ctx, r, app, n, port, b.Steps, gen)
	var c *conflict
	if errors.As(err, &c) && b.OnConflict != nil {
		r.logf("Setting up %s met earlier work (%s); recovering…", app.Name, r.scrub(c.Error()))
		vals, err = e.runSteps(ctx, r, app, n, port, b.OnConflict.Steps, gen)
		if err != nil {
			return fmt.Errorf("%s; recovering failed too: %w", c.Error(), err)
		}
	}
	if err != nil {
		return err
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
