package gateway

// The Docker edition's runner keeps egress rules in the host's firewall;
// without them it stops every app (section 4.5 of the Docker edition's
// spec). The health check asks the runner, through the runtime socket,
// whether they are in place, so the health page says why the apps stopped.

import (
	"context"
	"net/netip"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

const egressBase = "runner:egress"

// EgressSource says why the runner starts no apps now, or "" when its
// egress rules are in place.
type EgressSource func(ctx context.Context) (string, error)

// SetEgressSource sets where the health check reads the runner's egress
// rules from (Docker edition only).
func (g *Gateway) SetEgressSource(src EgressSource) {
	g.health.mu.Lock()
	defer g.health.mu.Unlock()
	g.health.egress = src
}

func (g *Gateway) findEgressProblems(ctx context.Context, _ time.Time, _ HealthCluster) (found []finding, unknown unknownSet) {
	g.health.mu.Lock()
	src := g.health.egress
	g.health.mu.Unlock()
	if src == nil {
		return nil, unknown
	}
	why, err := src(ctx)
	if err != nil {
		unknown.add(egressBase)
		return nil, unknown
	}
	if why != "" {
		found = append(found, finding{base: egressBase, kind: model.ProblemEgressRules, detail: why})
	}
	return found, unknown
}

// SetServerSources sets the source ranges an app's list of networks may not
// name (subnets.ServerSources, Docker edition only): a request from one of
// them comes from inside the server, and Caddy refuses it whatever the list
// says.
func (g *Gateway) SetServerSources(src []netip.Prefix) {
	g.serverSources = src
}
