package gateway

// Choosing an app's address. Every recipe has fixed host prefixes (Umami
// stats., Ghost blog.), so a second app of the same recipe would ask for
// the address the first one has. When the gateway records an app it picks
// prefixes no other app or Ingress has (recipes.ChoosePrefixes) and keeps
// them on the record, so the app gets an address of its own and keeps it
// through upgrades and new installs.

import (
	"context"
	"log/slog"
	"time"

	"github.com/hatch-work/hatchyard/internal/recipes"
)

// hostsInUseTimeout bounds one read of the cluster's Ingress hosts.
const hostsInUseTimeout = 10 * time.Second

// hostLister lists every host the cluster's Ingresses serve.
type hostLister func(ctx context.Context) ([]string, error)

// SetHostsInUse lets the gateway read the hosts every Ingress in the
// cluster serves (wildcards included), so a new app's address is none of
// them. Without it (tests, a gateway outside a cluster) only the app
// records are read; the engine still refuses a host another namespace
// serves before it applies anything.
func (g *Gateway) SetHostsInUse(f func(ctx context.Context) ([]string, error)) {
	if f == nil {
		g.hostsInUse.Store(nil)
		return
	}
	l := hostLister(f)
	g.hostsInUse.Store(&l)
}

// ingressHosts reads the cluster's Ingress hosts, or nothing when the
// gateway cannot: the records are then all it goes by.
func (g *Gateway) ingressHosts(ctx context.Context) []string {
	l := g.hostsInUse.Load()
	if l == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, hostsInUseTimeout)
	defer cancel()
	hosts, err := (*l)(ctx)
	if err != nil {
		slog.WarnContext(ctx, "the cluster's Ingress hosts could not be read; a new app's address is checked against the app records only", "error", err)
		return nil
	}
	return hosts
}

// recordedHosts are the hosts the app records hold or will serve: each
// app's hosts now, its domains of its own, and the hosts its recipe and
// kept prefixes give it once it runs (an app not yet deployed has no hosts
// now). A removed app's record keeps its address for a new install, so it
// counts too.
func (g *Gateway) recordedHosts(apps []App) []string {
	var out []string
	for _, o := range apps {
		out = append(out, o.Hosts...)
		out = append(out, o.ExtraHosts...)
		if o.Template != "" || g.opts.Domain == "" {
			continue
		}
		if r, ok := g.recipes[o.Recipe]; ok {
			out = append(out, recipes.PlannedHosts(r, o.Name, g.opts.Domain, o.Prefixes)...)
		}
	}
	return out
}

// choosePrefixes picks the host prefixes of a new app named name of r:
// want's when free, else free ones (recipes.ChoosePrefixes), against the
// records in apps and the cluster's Ingress hosts in ingress. A gateway
// with no domain (tests) keeps the recipe's.
func (g *Gateway) choosePrefixes(r *recipes.Recipe, name string, want map[string]string, apps []App, ingress []string) (map[string]string, error) {
	if g.opts.Domain == "" {
		return nil, nil
	}
	taken := append(g.recordedHosts(apps), ingress...)
	p, err := recipes.ChoosePrefixes(r, name, g.opts.Domain, want, taken)
	if err != nil {
		return nil, err
	}
	if len(p) == 0 {
		return nil, nil
	}
	return p, nil
}
