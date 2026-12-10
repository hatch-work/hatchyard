package cli

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/config"
)

// dnsProviderOff is the --dns-provider value that turns wildcard
// certificates off again (hatchyard upgrade).
const dnsProviderOff = "none"

// dnsFlags are --dns-provider and --dns-token-file: wildcard certificates
// by DNS-01 (docs/install.md, Wildcard certificates).
type dnsFlags struct {
	provider, tokenFile string
}

const (
	dnsProviderUsage  = "turn on wildcard certificates by DNS-01 with this DNS provider: digitalocean (with --dns-token-file); upgrade takes none to turn them off"
	dnsTokenFileUsage = "with --dns-provider: the file holding the provider's API token, mode 600, owned by root"
)

// given reports whether either flag was set.
func (d dnsFlags) given() bool { return d.provider != "" || d.tokenFile != "" }

// certificates checks the flags and gives the settings they ask for: nil
// for --dns-provider none, or for no flags at all. allowOff is whether
// none is accepted (upgrade); up starts with wildcard certificates off.
func (d dnsFlags) certificates(allowOff bool) (*config.Certificates, error) {
	if !d.given() {
		return nil, nil
	}
	if d.provider == dnsProviderOff {
		if !allowOff {
			return nil, usageError("--dns-provider none is for hatchyard upgrade, to turn wildcard certificates off; up starts with them off")
		}
		if d.tokenFile != "" {
			return nil, usageError("--dns-provider none turns wildcard certificates off, so it takes no --dns-token-file")
		}
		return nil, nil
	}
	if d.provider == "" || d.tokenFile == "" {
		return nil, usageError("wildcard certificates need both --dns-provider and --dns-token-file, for example: --dns-provider digitalocean --dns-token-file /etc/hatchyard/dns-token")
	}
	if err := config.ValidateDNSProvider(d.provider); err != nil {
		return nil, usageError("--dns-provider: " + err.Error())
	}
	path := d.tokenFile
	if abs, err := filepath.Abs(path); err == nil && !strings.HasPrefix(path, "/") {
		path = abs
	}
	return &config.Certificates{DNSProvider: d.provider, TokenFile: path}, nil
}

// loadDNSChallenge reads the DNS token the settings name, checking the
// file first. Nil settings mean wildcard certificates are off: nil, nil.
// The token is never in the error.
func loadDNSChallenge(c *config.Certificates) (*cluster.DNSChallenge, error) {
	if c == nil {
		return nil, nil
	}
	dns, err := cluster.LoadDNSChallenge(c.DNSProvider, c.TokenFile)
	if err != nil {
		return nil, fmt.Errorf("Wildcard certificates are on, but %s. Fix the file, or turn wildcard certificates off with: hatchyard upgrade --dns-provider none", lowerFirst(sentence(err)))
	}
	return dns, nil
}

// errDNSNeedsK3s refuses wildcard certificates on a cluster whose Traefik
// Hatchyard does not set up.
var errDNSNeedsK3s = errors.New("Wildcard certificates are set up in the Traefik that comes with k3s, and this stack runs on another cluster (--kubeconfig). Leave out --dns-provider and --dns-token-file, or set up DNS-01 in your cluster's own ingress controller.")

// errDNSInIPMode refuses wildcard certificates in IP mode.
var errDNSInIPMode = errors.New("A server in IP mode has no names, so no certificates; --dns-provider and --dns-token-file need a domain.")

// lowerFirst lower-cases the first letter of s, to continue a sentence.
func lowerFirst(s string) string {
	s = strings.TrimSuffix(s, ".")
	if s == "" {
		return s
	}
	return strings.ToLower(s[:1]) + s[1:]
}
