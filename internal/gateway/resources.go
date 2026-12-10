package gateway

// An app's resources, for the operator's own tracking (never shown to a
// customer):
//
//	GET /api/apps/{id}/resources
//
// The app's size, what it may use at most (its limits), what the server
// holds for it (its requests) and what it uses now. Limits and requests
// come from the app's recipe the way the engine generates them
// (generate.Requests), times its replicas, with the instances of its own
// it starts for what it requires; shared database instances are the
// server's, not the app's, and are left out. A template install counts its
// components. What the app uses now is read from the cluster's metrics API
// for the app's namespace; when that cannot be read (no metrics server, a
// slow answer) used is null and the rest is still answered.
//
// Operator keys only: an observer key does not reach it (observerAllowed).

import (
	"context"
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/hatch-work/hatchyard/internal/engine/generate"
	"github.com/hatch-work/hatchyard/internal/recipes"
	"github.com/hatch-work/hatchyard/internal/templates"
)

// usageTimeout bounds the metrics read.
const usageTimeout = 5 * time.Second

// AppUsage reads what the pods of a namespace use now: CPU in millicores
// and memory (working set) in bytes. tools/kube implements it over the
// metrics API (metrics.k8s.io).
type AppUsage interface {
	NamespaceUsage(ctx context.Context, namespace string) (cpuM, memB int64, err error)
}

type usageReader struct{ u AppUsage }

// usageState holds the metrics reader (SetAppUsage), or nil.
type usageState struct {
	r atomic.Pointer[usageReader]
}

// SetAppUsage lets the gateway read what an app uses now. Without it
// (tests, a gateway outside a cluster) used is always null.
func (g *Gateway) SetAppUsage(u AppUsage) {
	if u == nil {
		g.usage.r.Store(nil)
		return
	}
	g.usage.r.Store(&usageReader{u: u})
}

// Resources is CPU in millicores and memory in bytes.
type Resources struct {
	CPUMillicores int64 `json:"cpu_millicores"`
	MemoryBytes   int64 `json:"memory_bytes"`
}

func (r *Resources) add(o Resources) {
	r.CPUMillicores += o.CPUMillicores
	r.MemoryBytes += o.MemoryBytes
}

// AppResources is the answer of GET /api/apps/{id}/resources.
type AppResources struct {
	App  string `json:"app"`
	Name string `json:"name"`
	// Size is the app's size; empty for a template install, whose
	// components each have their own.
	Size string `json:"size"`
	// Limit is the most the app may use; Reserved what the server holds
	// for it. Both null when its recipe is no longer in the catalog.
	Limit    *Resources `json:"limit"`
	Reserved *Resources `json:"reserved"`
	// Used is what the app's namespace uses now, or null when the
	// cluster's metrics could not be read.
	Used *Resources `json:"used"`
}

// AppResourcesFor is the resources of the app with id.
func (g *Gateway) AppResourcesFor(ctx context.Context, id string) (AppResources, error) {
	a, err := g.GetApp(ctx, id)
	if err != nil {
		return AppResources{}, err
	}
	out := AppResources{App: a.ID, Name: a.Name, Size: a.Size}
	var limit, reserved Resources
	ok := true
	if a.Template != "" {
		t, found := g.templates[a.Template]
		if ok = found; ok {
			limit, reserved = g.templateResources(t)
		}
	} else {
		r, found := g.recipes[a.Recipe]
		if ok = found; ok {
			limit, reserved = g.recipeResources(r, a.Size, a.Dependencies)
		}
	}
	if ok {
		out.Limit, out.Reserved = &limit, &reserved
	}
	out.Used = g.readUsage(ctx, a.Namespace)
	return out, nil
}

// readUsage is what namespace uses now, or nil when it cannot be read.
func (g *Gateway) readUsage(ctx context.Context, namespace string) *Resources {
	ur := g.usage.r.Load()
	if ur == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, usageTimeout)
	defer cancel()
	cpu, mem, err := ur.u.NamespaceUsage(ctx, namespace)
	if err != nil {
		slog.WarnContext(ctx, "what an app uses could not be read from the cluster's metrics", "namespace", namespace, "error", err)
		return nil
	}
	return &Resources{CPUMillicores: cpu, MemoryBytes: mem}
}

// recipeResources is the limits and requests of an app of r at size, and
// of the instances of its own it starts (deps says which are shared).
func (g *Gateway) recipeResources(r *recipes.Recipe, size string, deps []AppDependency) (limit, reserved Resources) {
	l, q := sizeResources(r, size)
	limit.add(l)
	reserved.add(q)
	shared := map[string]bool{}
	for _, d := range deps {
		shared[d.As] = d.Shared
	}
	for _, req := range r.Requires {
		if !shared[req.As] {
			g.addDependencyResources(req, size, 0, &limit, &reserved)
		}
	}
	return limit, reserved
}

func (g *Gateway) addDependencyResources(q recipes.Require, size string, depth int, limit, reserved *Resources) {
	dep := g.recipes[q.Recipe]
	if dep == nil || depth > maxDependencyDepth {
		return
	}
	s := dependencySize(dep, q, size)
	l, r := sizeResources(dep, s)
	limit.add(l)
	reserved.add(r)
	for _, qq := range dep.Requires {
		g.addDependencyResources(qq, s, depth+1, limit, reserved)
	}
}

// sizeResources is the limits and requests of one app of r at size, times
// its replicas.
func sizeResources(r *recipes.Recipe, size string) (limit, reserved Resources) {
	sz, ok := r.Sizes[size]
	if !ok {
		return
	}
	cpu, err1 := resource.ParseQuantity(sz.CPU)
	mem, err2 := resource.ParseQuantity(sz.Memory)
	if err1 != nil || err2 != nil {
		return
	}
	c, m := generate.Requests(cpu, mem, sz.Reserve)
	n := int64(max(r.Run.Replicas, 1))
	return Resources{cpu.MilliValue() * n, mem.Value() * n}, Resources{c.MilliValue() * n, m.Value() * n}
}

// templateResources is the limits and requests of a template install's
// components: built ones at their size times their replicas, recipe ones
// as recipe apps.
func (g *Gateway) templateResources(t *templates.Template) (limit, reserved Resources) {
	for _, c := range t.Components {
		size := c.Size
		if size == "" {
			size = "small"
		}
		if c.Built() {
			n := int64(max(c.Replicas, 1))
			if cpu, mem, ok := templates.BuiltSize(size); ok {
				limit.add(quantities(cpu, mem, n))
			}
			if cpu, mem, ok := templates.BuiltRequest(size); ok {
				reserved.add(quantities(cpu, mem, n))
			}
			continue
		}
		if r, ok := g.recipes[c.Recipe]; ok {
			l, q := g.recipeResources(r, size, g.decideDependencies(r))
			limit.add(l)
			reserved.add(q)
		}
	}
	return limit, reserved
}

// quantities is cpu and mem, Kubernetes quantities, times n.
func quantities(cpu, mem string, n int64) Resources {
	c, err1 := resource.ParseQuantity(cpu)
	m, err2 := resource.ParseQuantity(mem)
	if err1 != nil || err2 != nil {
		return Resources{}
	}
	return Resources{c.MilliValue() * n, m.Value() * n}
}

func (g *Gateway) apiAppResources(w http.ResponseWriter, r *http.Request) {
	out, err := g.AppResourcesFor(r.Context(), r.PathValue("id"))
	if err != nil {
		writeQueueError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}
