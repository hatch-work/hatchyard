package gateway

// Choosing an app's address. Every recipe has fixed host prefixes (Umami
// stats., Ghost blog.), so a second app of the same recipe would ask for
// the address the first one has. When the gateway records an app it picks
// prefixes no other app or Ingress has (recipes.ChoosePrefixes) and keeps
// them on the record, so the app gets an address of its own and keeps it
// through upgrades and new installs.

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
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

// hostTakenText is the refusal for an address another app has.
const hostTakenText = "The address %s is already used by %s; choose another name."

// hostOwners maps each host the app records hold, will serve or have
// claimed to the app's name: each app's hosts now, its domains of its own,
// the hosts its recipe and kept prefixes give it once it runs, and the
// hosts a template install claimed when it was recorded (an app not yet
// deployed has no hosts now). A removed app's record keeps its address for
// a new install, so it counts too.
func (g *Gateway) hostOwners(apps []App) (map[string]string, error) {
	out, err := g.store.HostClaims()
	if err != nil {
		return nil, fmt.Errorf("the claimed hosts could not be read: %w", err)
	}
	for _, o := range apps {
		hosts := append(slices.Clone(o.Hosts), o.ExtraHosts...)
		if r, ok := g.recipes[o.Recipe]; ok && o.Template == "" && g.opts.Domain != "" {
			hosts = append(hosts, recipes.PlannedHosts(r, o.Name, g.opts.Domain, o.Prefixes)...)
		}
		for _, h := range hosts {
			out[h] = o.Name
		}
	}
	return out, nil
}

// recordedHosts are the hosts of hostOwners.
func (g *Gateway) recordedHosts(apps []App) ([]string, error) {
	owners, err := g.hostOwners(apps)
	if err != nil {
		return nil, err
	}
	return slices.Sorted(maps.Keys(owners)), nil
}

// claimHosts checks the hosts a template install wants (AppInput.Hosts)
// and returns them in lower case: host names under the server's domain,
// none twice and none another app in apps holds. The store's unique claim
// is the last word (InsertAppClaiming); this check names the app first.
func (g *Gateway) claimHosts(hosts []string, apps []App) ([]string, error) {
	if len(hosts) > maxAppHosts {
		return nil, refuse(http.StatusBadRequest, "at most %d hosts", maxAppHosts)
	}
	owners, err := g.hostOwners(apps)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(hosts))
	for _, h := range hosts {
		h = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(h), "."))
		if !hostRe.MatchString(h) || len(h) > 253 || (g.opts.Domain != "" && !strings.HasSuffix(h, "."+g.opts.Domain)) {
			return nil, refuse(http.StatusBadRequest, "%q is not a host name under this server's domain", h)
		}
		if slices.Contains(out, h) {
			return nil, refuse(http.StatusBadRequest, "%s is asked for twice", h)
		}
		if o, ok := owners[h]; ok {
			return nil, refuse(http.StatusConflict, hostTakenText, h, o)
		}
		out = append(out, h)
	}
	return out, nil
}

// choosePrefixes picks the host prefixes of a new app named name of r:
// want's when free, else free ones (recipes.ChoosePrefixes), against the
// records in apps and the cluster's Ingress hosts in ingress. A gateway
// with no domain (tests) keeps the recipe's.
func (g *Gateway) choosePrefixes(r *recipes.Recipe, name string, want map[string]string, apps []App, ingress []string) (map[string]string, error) {
	if g.opts.Domain == "" {
		return nil, nil
	}
	taken, err := g.recordedHosts(apps)
	if err != nil {
		return nil, err
	}
	taken = append(taken, ingress...)
	p, err := recipes.ChoosePrefixes(r, name, g.opts.Domain, want, taken)
	if err != nil {
		return nil, err
	}
	if len(p) == 0 {
		return nil, nil
	}
	return p, nil
}
