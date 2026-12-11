package cli

// The cookie zone through the install queue: a {kind: policy} request with
// cookie_zone alone, which the console sends for a server it ordered. The
// agent does what hatchyard upgrade --cookie-zone does to Traefik, with the
// same checked turn-on and rollback (cluster.ApplyCookieGuard), saves the
// zone in hatchyard.yaml only once the filter is on, and gives the gateway
// the zone in force, which GET /api/install reports.

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/config"
	"github.com/hatch-work/hatchyard/internal/gateway"
)

// requestFailure is an error whose message is the whole report of a failed
// request, sent as it is rather than as the tail of the run's output. With
// tail, the end of the run's output follows the message, cut so the
// message itself always fits.
type requestFailure struct {
	msg  string
	tail bool
}

func (e *requestFailure) Error() string { return e.msg }

// errGatewayKeyRemade is the error when re-applying the gateway made a new
// operator key, which only happens when its record was lost.
var errGatewayKeyRemade = errors.New("This was not expected: the gateway had lost the record of its operator key, so a new one was made. It is not shown here. If the saved operator key stops working, on a machine with a working key create another with: hatchyard keys create --name operator2 --grant operator")

// cookieZoneOf is the cookie_zone of a policy request, if it has one.
func cookieZoneOf(req gateway.InstallRequest) (string, bool) {
	zone, ok := req.Set[gateway.PolicyCookieZone]
	return zone, ok
}

// gatewayCookieZone gives the gateway zone, the cookie zone in force, when
// opts gave it another: it re-applies the gateway with it and waits until
// it answers, so GET /api/install says what Traefik does.
func gatewayCookieZone(ctx context.Context, ensure func(context.Context, *cluster.Kube, cluster.GatewayOpts) (string, bool, error), wait healthFunc, kube *cluster.Kube, opts *cluster.GatewayOpts, zone, url string, log func(string)) error {
	if opts.CookieZone == zone {
		return nil
	}
	opts.CookieZone = zone
	log("Restarting the gateway so it reports the cookie zone in force…")
	_, created, err := ensure(ctx, kube, *opts)
	if created {
		return errGatewayKeyRemade
	}
	if err != nil {
		return err
	}
	return wait(ctx, url, gatewayHealthTimeout)
}

// cookieZoneAfter is the cookie zone in force once a cookie filter step
// ended with err: the zone it asked for when it went well, otherwise what
// the cluster says (the rollback leaves the filter off). ok is false when
// the cluster cannot say.
func cookieZoneAfter(ctx context.Context, kube *cluster.Kube, asked string, err error) (string, bool) {
	if err == nil {
		return asked, true
	}
	zone, rerr := installDeps.cookieZoneInForce(ctx, kube)
	return zone, rerr == nil
}

// runCookieZoneRequest turns the cookie filter on for zone, or off for
// none, under the installer lock. The zone is saved in hatchyard.yaml only
// once the filter is on. When turning it on fails, Traefik is back as it
// was and the request fails with the guard's message and reason; what the
// cluster showed goes to the agent's log.
func runCookieZoneRequest(ctx context.Context, io IO, dir, zone string) (string, error) {
	env, err := openInstall(dir)
	if err != nil {
		return "", err
	}
	unlock, err := env.hold()
	if err != nil {
		return "", err
	}
	defer unlock()
	if err := env.reload(); err != nil {
		return "", err
	}
	cfg := env.cfg
	want := zone
	if zone == config.CookieZoneOff {
		want = ""
	}
	onK3s := cfg.Kubeconfig == cluster.K3sKubeconfig
	switch {
	case want != "" && cfg.IPMode():
		return "", fmt.Errorf("%s Nothing was changed.", errCookieZoneInIPMode.Error())
	case want != "" && !onK3s:
		return "", errors.New("The cookie filter is set up in the Traefik that comes with k3s, and this server runs on another cluster, so it cannot have one. Nothing was changed.")
	case want != "":
		if err := config.ValidateCookieZone(want, cfg.Domain); err != nil {
			return "", fmt.Errorf("cookie_zone: %s. Nothing was changed.", err.Error())
		}
	case cfg.IPMode() || !onK3s:
		// No filter to turn off here.
		if cfg.CookieZone != "" {
			cfg.CookieZone = ""
			if err := config.SaveInstall(env.dir, cfg); err != nil {
				return "", err
			}
		}
		msg := "The cookie filter is off."
		fmt.Fprintln(io.Stdout, msg)
		return msg, nil
	}
	log := stepLogger(io.Stderr)

	kube, _, err := installDeps.connect(cfg.Kubeconfig)
	if err != nil {
		return "", fmt.Errorf("%s Nothing was changed.", sentence(err))
	}
	dns, err := loadDNSChallenge(cfg.Certificates)
	if err != nil {
		return "", fmt.Errorf("%s Nothing was changed.", sentence(err))
	}
	// The gateway as it runs, to give it the zone in force afterwards.
	image, err := moveDeps.gatewayImage(ctx, kube)
	if err != nil {
		return "", fmt.Errorf("%s Nothing was changed.", sentence(err))
	}
	if image == "" {
		return "", errors.New("There is no Hatchyard gateway in the cluster, so nothing was changed. Run on the server: sudo hatchyard upgrade")
	}
	dsn, err := installDeps.gatewaySentryDSN(ctx, kube)
	if err != nil {
		return "", fmt.Errorf("%s Nothing was changed.", sentence(err))
	}
	policy, _, err := gatewayPolicy(env, policyChange{})
	if err != nil {
		return "", err
	}
	opts, err := gatewayOpts(env, image, cfg.Listen, dns != nil, policy)
	if err != nil {
		return "", err
	}
	opts.SentryDSN = dsn
	if before, err := installDeps.cookieZoneInForce(ctx, kube); err == nil {
		opts.CookieZone = before
	}

	// Traefik's settings as upgrade leaves them: the filter's step starts
	// from them.
	if err := installDeps.applyTraefikACME(ctx, kube, cfg.Email, dns, log); err != nil {
		return "", fmt.Errorf("%s Nothing was changed.", sentence(err))
	}
	gerr := turnCookieGuard(ctx, installDeps.applyCookieGuard, installDeps.waitHealthy, kube, cfg.Email, dns, want, cfg.Domain, cfg.MovingFrom, cfg.Gateway.URL, log)
	if gerr != nil {
		msg, evidence, _ := strings.Cut(gerr.Error(), "\n\n")
		if evidence != "" {
			fmt.Fprintln(io.Stderr, evidence)
		}
		// The gateway reports what is in force after the rollback.
		if inForce, ok := cookieZoneAfter(ctx, kube, want, gerr); ok {
			if err := gatewayCookieZone(ctx, installDeps.ensureGateway, installDeps.waitHealthy, kube, &opts, inForce, cfg.Gateway.URL, log); err != nil {
				log("The gateway could not be given the cookie zone in force: " + sentence(err))
			}
		}
		return "", &requestFailure{msg: strings.TrimSpace(msg)}
	}
	if cfg.CookieZone != want {
		cfg.CookieZone = want
		if err := config.SaveInstall(env.dir, cfg); err != nil {
			return "", fmt.Errorf("%s The cookie filter was changed in Traefik, but hatchyard.yaml still has the old zone; run on the server: sudo hatchyard upgrade --cookie-zone %s", sentence(err), zone)
		}
	}
	if err := gatewayCookieZone(ctx, installDeps.ensureGateway, installDeps.waitHealthy, kube, &opts, want, cfg.Gateway.URL, log); err != nil {
		return "", fmt.Errorf("%s The cookie filter is changed and saved, but the gateway does not report it yet. Check it on the server with: hatchyard status", sentence(err))
	}
	msg := "The cookie filter is off: cookies apps set pass unchanged."
	if want != "" {
		msg = "The cookie filter is on: Traefik drops cookies apps set for " + want + " and for other workspaces under it."
	}
	fmt.Fprintln(io.Stdout, msg)
	return msg, nil
}
