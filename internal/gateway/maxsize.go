package gateway

// The biggest size an app may be given on this server (apps.max_size in
// policy.yaml, Options.MaxSize). A hosted server lets its team pick sizes
// only up to its plan's; a server that sets nothing allows every size.
//
// Every way a size is picked is checked here: a new app (the console, the
// API and the MCP tool apps.install), an app stack's room check, a
// template install's components, the instances of its own an app starts
// for what it requires, and installing again an app recorded but not yet
// running (new or removed). An app already running at a bigger size keeps
// running, and is upgraded at its size: only new or bigger sizes are
// refused. Shared database instances are the server's own, not the app's,
// so their size is not the app's to pick and is not checked.

import (
	"net/http"

	"github.com/hatch-work/hatchyard/internal/config"
	"github.com/hatch-work/hatchyard/internal/recipes"
	"github.com/hatch-work/hatchyard/internal/templates"
)

// ReasonSizeNotAllowed: the size asked for is bigger than the server
// allows (Gateway.MaxSize).
const ReasonSizeNotAllowed = "size_not_allowed"

// maxDependencyDepth bounds the walk through requirements of requirements,
// as the room check does.
const maxDependencyDepth = 8

// MaxSize is the biggest size an app may be given on this server: small,
// medium or large.
func (g *Gateway) MaxSize() string {
	if g == nil || g.opts.MaxSize == "" {
		return config.LargestSize
	}
	return g.opts.MaxSize
}

// AllowedSizes are the sizes an app may be given here, smallest first.
func (g *Gateway) AllowedSizes() []string {
	return config.AppSizes[:config.SizeRank(g.MaxSize())+1]
}

// sizeAllowed reports whether size is no bigger than MaxSize. A name that
// is no size is left to the checks that refuse it.
func (g *Gateway) sizeAllowed(size string) bool {
	rank := config.SizeRank(size)
	return rank < 0 || rank <= config.SizeRank(g.MaxSize())
}

// capSize is size, or MaxSize when size is bigger.
func (g *Gateway) capSize(size string) string {
	if g.sizeAllowed(size) {
		return size
	}
	return g.MaxSize()
}

// sizeRefusal refuses a size bigger than MaxSize, in plain words.
func (g *Gateway) sizeRefusal() error {
	return refuseFor(ReasonSizeNotAllowed, http.StatusConflict, "This server allows apps up to size %s. A bigger size needs a server that allows it.", g.MaxSize())
}

// dependencySize is the size the engine starts an instance of dep at for
// the requirement q of an app of size (engine.resolve): q's own size, or
// the app's for none or "inherit", or small when dep has no such size.
func dependencySize(dep *recipes.Recipe, q recipes.Require, size string) string {
	s := q.Size
	if s == "" || s == "inherit" {
		s = size
	}
	if _, ok := dep.Sizes[s]; !ok {
		s = "small"
	}
	return s
}

// checkAppSize refuses an app of r at size when it, or an instance of its
// own it starts for a requirement (deps says which are shared), is bigger
// than MaxSize.
func (g *Gateway) checkAppSize(r *recipes.Recipe, size string, deps []AppDependency) error {
	if !g.sizeAllowed(size) {
		return g.sizeRefusal()
	}
	shared := map[string]bool{}
	for _, d := range deps {
		shared[d.As] = d.Shared
	}
	for _, q := range r.Requires {
		if shared[q.As] {
			continue
		}
		if err := g.checkDependencySize(q, size, 0); err != nil {
			return err
		}
	}
	return nil
}

func (g *Gateway) checkDependencySize(q recipes.Require, size string, depth int) error {
	dep := g.recipes[q.Recipe]
	if dep == nil || depth > maxDependencyDepth {
		return nil
	}
	s := dependencySize(dep, q, size)
	if !g.sizeAllowed(s) {
		return g.sizeRefusal()
	}
	for _, qq := range dep.Requires {
		if err := g.checkDependencySize(qq, s, depth+1); err != nil {
			return err
		}
	}
	return nil
}

// checkTemplateSize refuses a template whose components, or what they
// require, are bigger than MaxSize. A component with no size is small.
func (g *Gateway) checkTemplateSize(t *templates.Template) error {
	for _, c := range t.Components {
		size := c.Size
		if size == "" {
			size = "small"
		}
		if c.Built() {
			if !g.sizeAllowed(size) {
				return g.sizeRefusal()
			}
			continue
		}
		r, ok := g.recipes[c.Recipe]
		if !ok {
			if !g.sizeAllowed(size) {
				return g.sizeRefusal()
			}
			continue
		}
		if err := g.checkAppSize(r, size, g.decideDependencies(r)); err != nil {
			return err
		}
	}
	return nil
}

// checkReinstallSize refuses installing again, above MaxSize, an app that
// is not running yet: one recorded (new) before the server's sizes were
// limited, or one removed. An app that runs keeps its size.
func (g *Gateway) checkReinstallSize(a App) error {
	if a.State != "new" && a.State != "removed" {
		return nil
	}
	if a.Template != "" {
		t, ok := g.templates[a.Template]
		if !ok {
			return nil
		}
		return g.checkTemplateSize(t)
	}
	r, ok := g.recipes[a.Recipe]
	if !ok {
		return nil
	}
	c := a
	g.fillDependencies(&c)
	return g.checkAppSize(r, c.Size, c.Dependencies)
}
