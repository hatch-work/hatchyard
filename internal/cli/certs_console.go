package cli

// Wildcard certificates through the console (hatchyard upgrade
// --dns-provider console). The console holds the only DNS token of its
// workspace zone; this server gets a credential for the console's ACME
// endpoint instead, which writes only the server's own challenge records
// (console/acme.go). The gateway asks for it with its door client
// (gateway/acme_credential.go), so the server must be linked to a console
// that has sign-in on for it.
//
// Each new credential makes the console drop the one before, so upgrade
// asks for one only when the cluster has none, when the one it has is for
// another console address, or with --renew-acme-credential. A new one is
// saved in the cluster at once, and Traefik restarts to read it. The
// password is never printed or logged.

import (
	"context"
	"errors"
	"fmt"

	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

const renewACMEUsage = "with --dns-provider console (given now or saved): get a new certificate credential from the console even though the cluster has one; the old one stops working"

// errRenewNeedsConsole is --renew-acme-credential on a server whose
// certificates do not go through the console.
var errRenewNeedsConsole = errors.New("--renew-acme-credential is for wildcard certificates through the console: run it with --dns-provider console, or on a server that has them already")

// errGatewayTooOld is a gateway older than POST /api/admin/acme-credential.
var errGatewayTooOld = errors.New("this server's gateway is older than this hatchyard and cannot get the console's certificate credential yet")

// consoleACMEDeps are the calls consoleACME makes. Tests replace them.
var consoleACMEDeps = struct {
	state      func(ctx context.Context, k *cluster.Kube) (cluster.ConsoleACMEState, error)
	put        func(ctx context.Context, k *cluster.Kube, c *cluster.ConsoleACME) error
	doorClient func(ctx context.Context, url, key string) (gateway.DoorClientView, error)
	credential func(ctx context.Context, url, key string) (gateway.ACMECredential, error)
}{
	state: func(ctx context.Context, k *cluster.Kube) (cluster.ConsoleACMEState, error) {
		return k.ConsoleACMESecret(ctx)
	},
	put: func(ctx context.Context, k *cluster.Kube, c *cluster.ConsoleACME) error {
		return k.PutConsoleACME(ctx, c)
	},
	doorClient: func(ctx context.Context, url, key string) (gateway.DoorClientView, error) {
		return client.New(url, key, client.AsOperator()).DoorClient(ctx)
	},
	credential: func(ctx context.Context, url, key string) (gateway.ACMECredential, error) {
		return client.New(url, key, client.AsOperator()).ACMECredential(ctx)
	},
}

// consoleACME makes sure the cluster has a working console credential
// before upgrade changes anything. It gives the new credential it got and
// saved, or nil when the cluster's own stays. check is whether the server
// must be linked even with a credential in place (--dns-provider console
// given now); renew is --renew-acme-credential. errGatewayTooOld means
// nothing was asked for and nothing changed.
func consoleACME(ctx context.Context, env *installEnv, kube *cluster.Kube, check, renew bool, log func(string)) (*cluster.ConsoleACME, error) {
	st, err := consoleACMEDeps.state(ctx, kube)
	if err != nil {
		return nil, err
	}
	domain := env.cfg.Domain
	// A credential for another zone than the server's domain could never
	// get its certificate: such a one is replaced, or refused below.
	kept := st.Present && gateway.SameZone(st.Zone, domain)
	if kept && !check && !renew {
		return nil, nil
	}
	key, err := operatorKey(env.dir)
	if err != nil {
		return nil, fmt.Errorf("%s Wildcard certificates through the console need it, to ask the gateway for the console's credential.", sentence(err))
	}
	url := env.cfg.Gateway.URL
	door, err := consoleACMEDeps.doorClient(ctx, url, key)
	switch {
	case errors.Is(err, client.ErrNotFound):
		// A gateway older than the door client has no such route.
		return nil, errGatewayTooOld
	case err != nil:
		return nil, fmt.Errorf("could not ask the gateway at %s whether this server is linked to a console: %s", url, sentence(err))
	case !door.Set:
		return nil, errors.New(gateway.NotLinkedText)
	}
	endpoint := gateway.ACMEEndpoint(door.Issuer)
	switch {
	case kept && !renew && st.Endpoint == endpoint:
		log("The console's certificate credential is in the cluster already; keeping it.")
		return nil, nil
	case kept && !renew:
		log("The certificate credential in the cluster is for another console address; getting a new one from " + door.Issuer + "…")
	case st.Present && !renew:
		log("The certificate credential in the cluster is not for " + domain + "; getting a new one from " + door.Issuer + "…")
	default:
		log("Getting a certificate credential from the console at " + door.Issuer + "…")
	}
	cred, err := consoleACMEDeps.credential(ctx, url, key)
	switch {
	case errors.Is(err, client.ErrNotFound):
		return nil, errGatewayTooOld
	case err != nil:
		return nil, fmt.Errorf("the console did not give a certificate credential: %s", sentence(err))
	}
	// The gateway checks this too; an older one may not check the zone.
	if err := gateway.CheckACMECredential(cred, door.Issuer, domain); err != nil {
		return nil, err
	}
	c := &cluster.ConsoleACME{Endpoint: cred.Endpoint, Username: cred.Username, Password: cluster.DNSToken(cred.Password), Zone: cred.Zone}
	// The console dropped the credential before this one: keep the new
	// one at once, so a run that stops here still leaves a working one.
	if err := consoleACMEDeps.put(ctx, kube, c); err != nil {
		return nil, fmt.Errorf("%s The console already replaced the old credential; run again with: sudo hatchyard upgrade --renew-acme-credential", sentence(err))
	}
	log("Saved the console's certificate credential in the cluster (Secret kube-system/traefik-acme-console).")
	return c, nil
}
