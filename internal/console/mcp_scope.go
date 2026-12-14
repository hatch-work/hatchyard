package console

import (
	"slices"
	"sort"
	"strings"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// What a gateway access token may do. The gateway does not enforce roles:
// the grants in a token are the gate, so they are decided here, deny by
// default, as the member's role allows ∩ what the client asked for.
//
// A role allows, of the grants the gateway itself offers (its building
// blocks' scopes):
//
//   - admin: every one;
//   - developer: every one but an admin scope (such as apps:admin);
//   - contributor: read and propose scopes only. Never templates:deploy,
//     apps:admin or sites:publish, whatever the gateway lists.
//
// changes:approve is an admin's only (adminOnlyGrants): an approver who is
// not an admin approves as a person, in the console with step-up, never
// through their AI.
//
// operator, observer, agent and the machine grants (scans:report,
// registry:push), and every grant-only scope, are never in a token.
//
// A client asks with scope: hatchyard:gateway (the default, also when no
// scope is sent) for all the role allows, or a list of gateway grants such
// as apps:read gitea:propose, which is cut to what the role allows.
// offline_access is accepted and ignored: a refresh token always comes.

// tokenNeverGrants are never put in a gateway access token.
var tokenNeverGrants = map[string]bool{
	gateway.OperatorGrant: true, gateway.ObserverGrant: true, gateway.AgentGrant: true,
	gateway.ScansReportGrant: true, gateway.RegistryPushGrant: true,
	model.ChangesReportGrant: true,
}

// adminOnlyGrants go in an admin's token only, whatever their scope's name.
var adminOnlyGrants = map[string]bool{model.ChangesBundleName + ":" + model.ChangesApproveScope: true}

// contributorNever are refused to contributors by name, as well as by the
// scope rule, so no new building block's naming can give them out.
var contributorNever = map[string]bool{"templates:deploy": true, "apps:admin": true, "sites:publish": true}

// roleAllowsGrant reports whether role may hold grant (bundle:scope) in a
// token.
func roleAllowsGrant(role Role, grant string) bool {
	if tokenNeverGrants[grant] {
		return false
	}
	_, scope, ok := strings.Cut(grant, ":")
	if !ok || !keyNamePattern.MatchString(scope) {
		return false
	}
	switch role {
	case RoleAdmin:
		return true
	case RoleDeveloper:
		return scope != "admin" && !adminOnlyGrants[grant]
	case RoleContributor:
		return !contributorNever[grant] && !adminOnlyGrants[grant] && (scope == "read" || scope == "propose")
	}
	return false
}

// roleGrants is every grant the gateway offers (its bundles' scopes, less
// grant-only ones) that role allows, sorted.
func roleGrants(role Role, bundles []gateway.Bundle) []string {
	set := map[string]bool{}
	for _, b := range bundles {
		if !keyNamePattern.MatchString(b.Name) {
			continue
		}
		for scope := range b.Scopes {
			g := b.Name + ":" + scope
			if slices.Contains(b.GrantOnly, scope) || !roleAllowsGrant(role, g) {
				continue
			}
			set[g] = true
		}
	}
	out := make([]string, 0, len(set))
	for g := range set {
		out = append(out, g)
	}
	sortGrants(out)
	return out
}

// sortGrants orders grants by building block, then from least to most
// power, as the keys page does.
func sortGrants(gs []string) {
	sort.Slice(gs, func(i, j int) bool {
		bi, si, _ := strings.Cut(gs[i], ":")
		bj, sj, _ := strings.Cut(gs[j], ":")
		if bi != bj {
			return bi < bj
		}
		return scopeLess(si, sj)
	})
}

// gatewayAsk is a client's scope parameter for a gateway token: all (the
// role's every grant) or the named grants. ok is false for a scope this
// console does not give MCP clients.
type gatewayAsk struct {
	all    bool
	grants []string
}

const maxAskedScope = 2048

func parseGatewayScope(raw string) (gatewayAsk, bool) {
	if len(raw) > maxAskedScope {
		return gatewayAsk{}, false
	}
	var a gatewayAsk
	fields := strings.Fields(raw)
	if len(fields) == 0 {
		return gatewayAsk{all: true}, true
	}
	for _, f := range fields {
		switch {
		case f == gateway.GatewayScope:
			a.all = true
		case f == "offline_access", f == "openid", f == "profile", f == "email":
		default:
			b, s, ok := strings.Cut(f, ":")
			if !ok || !keyNamePattern.MatchString(b) || !keyNamePattern.MatchString(s) {
				return gatewayAsk{}, false
			}
			if !slices.Contains(a.grants, f) {
				a.grants = append(a.grants, f)
			}
		}
	}
	if len(a.grants) == 0 {
		a.all = true
	}
	return a, true
}

// give is what a token gets: allowed ∩ the ask, sorted.
func (a gatewayAsk) give(allowed []string) []string {
	if a.all {
		return slices.Clone(allowed)
	}
	var out []string
	for _, g := range allowed {
		if slices.Contains(a.grants, g) {
			out = append(out, g)
		}
	}
	return out
}

// String is the ask as stored with a pending request.
func (a gatewayAsk) String() string {
	if a.all {
		return gateway.GatewayScope
	}
	return strings.Join(a.grants, " ")
}

// stillAllowed is the stored grants scope that role still allows, in its
// order: a refresh hands out no more than the grant was given, and no more
// than the role allows today.
func stillAllowed(role Role, scope string) []string {
	var out []string
	for _, g := range strings.Fields(scope) {
		if roleAllowsGrant(role, g) {
			out = append(out, g)
		}
	}
	return out
}
