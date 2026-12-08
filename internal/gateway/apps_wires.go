package gateway

// Wires: values one app of an app stack takes from another app on the
// same stack (section 8 of docs/specs/2026-12-04-hatchyard-templates.md).
//
// The console records them with the taking app (AppInput.Wires): where
// each value goes and which app and value it comes from, never a value.
// The gateway checks them against both recipes (recipes.CheckWire, the
// rules the template checker applies too), and keeps them with the app.
// It resolves them only for the agent, inside AppSecretsFor, from the
// giving app's sealed bootstrap outputs or its address inside the
// cluster: the value never passes through the console, the AI or any
// answer of an operator key. No key may overwrite a wired value
// (PutAppCredential refuses it).
//
// A wire also lets the taking app reach the giving app's main port inside
// the cluster, and nothing else of it: the answer for each app carries the
// port in its wires and, on the giving app, the apps that may reach it
// (ReachedBy), which the engine turns into NetworkPolicy rules.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/hatch-work/hatchyard/internal/gateway/store"
	"github.com/hatch-work/hatchyard/internal/recipes"
)

// maxAppWires is how many values one app may take from others.
const maxAppWires = 20

// checkWires checks the wires of a new app with recipe r against the apps
// on the stack, and sets each plain setting a wire fills in cfg. It
// returns the wires as kept: without a port, which every answer works out.
func (g *Gateway) checkWires(r *recipes.Recipe, wires []AppWire, existing []App, cfg map[string]string) ([]AppWire, error) {
	if len(wires) == 0 {
		return nil, nil
	}
	if len(wires) > maxAppWires {
		return nil, refuse(http.StatusBadRequest, "an app may take at most %d values from other apps", maxAppWires)
	}
	targets := map[string]string{}
	var out []AppWire
	for _, w := range wires {
		if !appIDRe.MatchString(w.From) {
			return nil, refuse(http.StatusBadRequest, "a wire's from must be an app id")
		}
		i := slices.IndexFunc(existing, func(a App) bool { return a.ID == w.From })
		if i < 0 {
			return nil, refuse(http.StatusBadRequest, "there is no app %s to take %s from", w.From, w.Value)
		}
		src := existing[i]
		if src.Template != "" {
			return nil, refuse(http.StatusBadRequest, "%s is a template install; an app takes values only from another app", src.Name)
		}
		// Only from an app recorded with this one and never installed: the
		// apps of one app stack are all recorded before the first installs.
		// So no new app can be pointed at the token of an app that already
		// runs, made by someone else for something else.
		if src.State != "new" {
			return nil, refuse(http.StatusConflict, "%s is already installed; an app takes values only from an app recorded with it, as the apps of one stack are", src.Name)
		}
		sr, err := g.recipe(src.Recipe)
		if err != nil {
			return nil, err
		}
		t, err := recipes.ParseWireTarget(r, w.To)
		if err != nil {
			return nil, refuse(http.StatusBadRequest, "%s", sentenceOf(err))
		}
		if _, dup := targets[t.String()]; dup {
			return nil, refuse(http.StatusBadRequest, "%s is wired twice", t)
		}
		if err := recipes.CheckWire(sr, w.Value, r, t); err != nil {
			return nil, refuse(http.StatusBadRequest, "%s", sentenceOf(err))
		}
		targets[t.String()] = src.ID
		if t.Setting != "" {
			v, err := recipes.WireAddress(src.Name, sr, w.Value)
			if err != nil {
				return nil, refuse(http.StatusBadRequest, "%s", sentenceOf(err))
			}
			cfg[t.Setting] = v
		}
		out = append(out, AppWire{To: t.String(), From: src.ID, Value: w.Value})
	}
	if err := recipes.CheckWireSet(r, targets); err != nil {
		return nil, refuse(http.StatusBadRequest, "%s", sentenceOf(err))
	}
	return out, nil
}

// wiredNames are the credential names ("<need>.<field>" and
// "settings.<name>") the app's wires fill.
func wiredNames(a App) []string {
	var out []string
	for _, w := range a.Wires {
		if !strings.HasPrefix(w.To, recipes.WireConfig+".") {
			out = append(out, w.To)
		}
	}
	return out
}

// withPeers fills in, on each app of list, the port of each of its wires
// and the apps that may reach it, from every app on the stack (all).
func (g *Gateway) withPeers(list []App, all []App) {
	byID := map[string]App{}
	for _, a := range all {
		byID[a.ID] = a
	}
	port := func(a App) int {
		r, ok := g.recipes[a.Recipe]
		if !ok {
			return 0
		}
		p, _ := recipes.MainPort(r)
		return p.Port
	}
	for i := range list {
		a := &list[i]
		for j := range a.Wires {
			a.Wires[j].Port = 0
			if src, ok := byID[a.Wires[j].From]; ok {
				a.Wires[j].Port = port(src)
			}
		}
		a.ReachedBy = nil
		p := port(*a)
		for _, o := range all {
			if o.ID == a.ID || p == 0 {
				continue
			}
			if slices.ContainsFunc(o.Wires, func(w AppWire) bool { return w.From == a.ID }) {
				a.ReachedBy = append(a.ReachedBy, AppPeer{App: o.ID, Port: p})
			}
		}
	}
}

// peered is one app with withPeers applied.
func (g *Gateway) peered(a App) (App, error) {
	all, err := g.store.ListApps()
	if err != nil {
		return App{}, err
	}
	one := []App{a}
	g.withPeers(one, all)
	return one[0], nil
}

// resolveWires opens the values the app's wires take, for the agent, into
// creds (need -> field -> value). It says which app is not ready when a
// value is not there yet.
func (g *Gateway) resolveWires(ctx context.Context, a App, creds map[string]map[string]string) error {
	for _, w := range a.Wires {
		need, field, _ := strings.Cut(w.To, ".")
		if need == recipes.WireConfig {
			continue // in the app's settings already
		}
		src, _, err := g.store.GetApp(w.From)
		if errors.Is(err, store.ErrNotFound) {
			return refuse(http.StatusConflict, "%s takes its %s from an app that is no longer on this stack; install the stack again", a.Name, w.To)
		}
		if err != nil {
			return err
		}
		var v []byte
		if recipes.IsAddress(w.Value) {
			sr, err := g.recipe(src.Recipe)
			if err != nil {
				return err
			}
			s, err := recipes.WireAddress(src.Name, sr, w.Value)
			if err != nil {
				return refuse(http.StatusConflict, "%s", sentenceOf(err))
			}
			v = []byte(s)
		} else {
			v, err = g.secrets.Get(ctx, store.AppSecretScope(src.ID), store.AppOutputPrefix+src.Name+"."+w.Value)
			if err != nil || len(v) == 0 {
				return refuse(http.StatusConflict, "%s takes the %s of %s, which %s does not have yet: its first-run setup has not finished. Install %s first, then try again",
					a.Name, w.Value, src.Name, src.Name, src.Name)
			}
		}
		if creds[need] == nil {
			creds[need] = map[string]string{}
		}
		creds[need][field] = string(v)
	}
	return nil
}

// wiredFrom says which app a wired credential name takes its value from,
// or "" when it is not wired.
func wiredFrom(a App, name string) string {
	for _, w := range a.Wires {
		if w.To == name {
			return w.From
		}
	}
	return ""
}

func (g *Gateway) refuseWired(a App, name string) error {
	from := wiredFrom(a, name)
	if from == "" {
		return nil
	}
	giver := from
	if src, _, err := g.store.GetApp(from); err == nil {
		giver = src.Name
	}
	return refuse(http.StatusConflict, "%s of app %s comes from app %s on this stack, not from a credential", name, a.Name, giver)
}

// describeWires is the audit's summary of an app's wires: names only.
func describeWires(ws []AppWire) string {
	var out []string
	for _, w := range ws {
		out = append(out, fmt.Sprintf("%s<-%s.%s", w.To, w.From, w.Value))
	}
	return strings.Join(out, ",")
}
