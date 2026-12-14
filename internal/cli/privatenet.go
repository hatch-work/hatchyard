package cli

// The private network's cluster half (cluster/tunnel.go) in up and
// upgrade. Adding it restarts Traefik once, so on a server already in use
// it is added only when the operator asks: hatchyard upgrade
// --private-network. A fresh setup (hatchyard up on a cluster with no
// gateway yet) gets it at install. Every other upgrade keeps it up to date
// where it is on, and leaves a server without it alone.

import (
	"context"
	"errors"

	"github.com/hatch-work/hatchyard/internal/cluster"
)

// privateNetworkFunc is cluster.EnsurePrivateNetwork.
type privateNetworkFunc func(ctx context.Context, k *cluster.Kube, o cluster.PrivateNetworkOpts, turnOn bool, log func(string)) error

// privateNetworkUsage is the --private-network flag's help.
const privateNetworkUsage = "set up the private network (connectors and VPN) on this server; Traefik restarts once"

// errPrivateNetworkIPMode says why a server in IP mode cannot have it.
var errPrivateNetworkIPMode = errors.New("--private-network needs a server with a domain: private apps are reached by name. This server runs in IP mode")

// errPrivateNetworkNeedsK3s says why a server not on Hatchyard's k3s
// cannot have it.
var errPrivateNetworkNeedsK3s = errors.New("--private-network needs the Traefik that comes with Hatchyard's k3s, so it cannot be set up on this cluster")

// podRanges is cluster.K3sPodRanges. Tests replace it.
var podRanges = cluster.K3sPodRanges

// privateNetwork runs ensure with the server's settings. turnOn adds it
// where it is not on yet.
func privateNetwork(ctx context.Context, ensure privateNetworkFunc, k *cluster.Kube, domain, email, image, wildcard string, dns *cluster.DNSChallenge, turnOn bool, log func(string)) error {
	ranges, err := podRanges()
	if err != nil {
		return err
	}
	return ensure(ctx, k, cluster.PrivateNetworkOpts{
		Domain: domain, Image: image, Email: email, DNS: dns, Wildcard: wildcard, PodRanges: ranges,
	}, turnOn, log)
}
