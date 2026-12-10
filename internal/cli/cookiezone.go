package cli

// --cookie-zone: the parent domain this server shares with other servers
// (the console's workspace domain, such as example.com for
// acme.example.com). With it, Traefik drops cookies apps set for that
// parent (internal/cluster/cookieguard.go). It is never inferred from the
// domain: a self-hoster may share cookies across their own domain on
// purpose. It is saved in hatchyard.yaml (cookieZone), so later runs keep
// it; --cookie-zone none turns it off.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/config"
)

const cookieZoneUsage = "the parent domain this server shares with other servers, such as example.com for acme.example.com: Traefik then drops cookies apps set for it. Saved; none turns it off"

// cookieGuardRouteWait is how long the gateway gets to answer through
// Traefik once the cookie filter is on, before it is turned off again.
const cookieGuardRouteWait = 3 * time.Minute

var errCookieZoneNeedsK3s = errors.New("The cookie filter is set up in the Traefik that comes with k3s, and this stack runs on another cluster (--kubeconfig). Leave out --cookie-zone.")

var errCookieZoneInIPMode = errors.New("A server in IP mode has no domain, so no cookie zone; --cookie-zone needs a domain.")

// cookieZone is the cookie zone a run uses for a server named domain: the
// flag's value when given (none for off), otherwise saved. Either is
// checked against domain, so a move to a domain outside the saved zone is
// refused until the zone is changed or turned off.
func cookieZone(flag string, given bool, saved, domain string) (string, error) {
	zone := saved
	if given {
		zone = flag
		if flag == config.CookieZoneOff {
			return "", nil
		}
	}
	if zone == "" {
		return "", nil
	}
	if err := config.ValidateCookieZone(zone, domain); err != nil {
		if !given {
			return "", usageError(fmt.Sprintf("The cookie zone %s saved in hatchyard.yaml does not fit: %s. Pass the right one with --cookie-zone, or turn the filter off with --cookie-zone none.", zone, err))
		}
		return "", usageError("--cookie-zone: " + err.Error())
	}
	return zone, nil
}

// turnCookieGuard turns the cookie filter on for zone (off for ""), once
// the gateway answers at url: that request, through Traefik, is the check
// that routing still works with the filter on.
func turnCookieGuard(ctx context.Context, apply cookieGuardFunc, wait healthFunc, kube *cluster.Kube, email string, dns *cluster.DNSChallenge, zone, domain, movingFrom, url string, log func(string)) error {
	guard := cluster.CookieGuardFor(zone, domain, movingFrom)
	routes := func(ctx context.Context) error { return wait(ctx, url, cookieGuardRouteWait) }
	return apply(ctx, kube, email, dns, guard, routes, log)
}

type cookieGuardFunc func(ctx context.Context, k *cluster.Kube, email string, dns *cluster.DNSChallenge, guard *cluster.CookieGuard, routes func(context.Context) error, log func(string)) error

type healthFunc func(ctx context.Context, url string, timeout time.Duration) error

// zoneFlag is --cookie-zone as given: its value, and whether it was given.
type zoneFlag struct {
	value string
	given bool
}
