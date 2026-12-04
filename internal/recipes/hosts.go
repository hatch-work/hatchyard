package recipes

import (
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"strings"

	bundlesfs "github.com/hatch-work/hatchyard/bundles"
	"github.com/hatch-work/hatchyard/internal/config"
)

// staticReserved are host labels no app may take: the gateway (yard), the
// platform's own and well-known service names. The platform bundles' names
// are added from the embedded bundles, so a new bundle is reserved too; a
// test checks every bundle's host names are covered.
var staticReserved = []string{
	"yard", "gitea", "jenkins", "argocd", "rollouts", "console", "registry",
	"www", "api", "admin", "mail", "smtp", "imap", "auth", "login", "sso",
	"default",
}

var reservedHosts = func() map[string]bool {
	m := map[string]bool{}
	for _, s := range staticReserved {
		m[s] = true
	}
	entries, _ := fs.ReadDir(bundlesfs.FS, ".")
	for _, e := range entries {
		if e.IsDir() {
			m[e.Name()] = true
		}
	}
	return m
}()

// IsReservedHost reports whether label is a host label only Hatchyard may
// serve: a platform name, or anything starting with "hatchyard".
func IsReservedHost(label string) bool {
	return reservedHosts[label] || strings.HasPrefix(label, "hatchyard")
}

// ReservedHosts lists the reserved labels (the "hatchyard" prefix aside).
func ReservedHosts() []string {
	out := make([]string, 0, len(reservedHosts))
	for k := range reservedHosts {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// CheckHosts refuses the app when any of its hosts is already served by
// another app or a bundle. existing is every host the cluster's Ingresses
// serve, except this app's own (an upgrade keeps its hosts). The engine
// calls it before applying anything.
//
// A wildcard host ("*.example.com") covers every host one label under it,
// as an Ingress wildcard does, so an app may not take one of those either.
func (r *Resolved) CheckHosts(existing []string) error {
	taken := map[string]bool{}
	wild := map[string]string{} // the part after "*." -> the wildcard
	for _, h := range existing {
		h = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(h), "."))
		if rest, ok := strings.CutPrefix(h, "*."); ok {
			wild[rest] = h
			continue
		}
		taken[h] = true
	}
	for _, h := range r.Hosts {
		if h.Extra {
			if taken[h.Host] {
				return fmt.Errorf("%s is already served by another app or tool; remove it there first or choose another domain", h.Host)
			}
			if _, parent, ok := strings.Cut(h.Host, "."); ok && wild[parent] != "" {
				return fmt.Errorf("%s is already served by another app or tool through %s; choose another domain", h.Host, wild[parent])
			}
			continue
		}
		if taken[h.Host] {
			return fmt.Errorf("%s is already served by another app or tool; choose another prefix for port %s", h.Host, h.Port)
		}
		if _, parent, ok := strings.Cut(h.Host, "."); ok {
			if w, ok := wild[parent]; ok {
				return fmt.Errorf("%s is already served by another app or tool through %s; choose another prefix for port %s", h.Host, w, h.Port)
			}
		}
	}
	return nil
}

// MaxExtraHosts is how many domains of its own one app may have.
const MaxExtraHosts = 10

// specialSuffixes are names that never reach a server on the internet, or
// that name one by its IP address, so an app may not take them as its own
// domain.
var specialSuffixes = []string{
	"localhost", "local", "internal", "intranet", "lan", "home", "corp", "private",
	"arpa", "test", "example", "invalid", "onion", "alt",
	"example.com", "example.net", "example.org",
	"sslip.io", "nip.io", "xip.io", "traefik.me", "localtest.me",
}

// CheckExtraHost refuses a domain an app may not add as its own (an extra
// host, served beside the names Hatchyard gives it). Only a lower-case,
// fully qualified name of two labels or more passes, ending in an
// alphabetic top-level label; not a wildcard (every name gets its own
// HTTP-01 certificate), not a name for the local network or one that embeds
// an IP address, not a name starting with "hatchyard", and not the stack's
// own domain or anything under it: platform is that domain, where the
// gateway lives and apps are named by their host prefixes. Whether another
// app or tool already serves the name is CheckHosts' job.
func CheckExtraHost(host, platform string) error {
	if host == "" {
		return errors.New("the domain is empty")
	}
	if len(host) > 253 {
		return errors.New("the domain is longer than 253 characters")
	}
	if strings.HasPrefix(host, "*.") {
		return fmt.Errorf("%s is a wildcard; add each name on its own, since every name gets its own certificate", host)
	}
	if err := config.ValidateDomain(host); err != nil {
		return err
	}
	labels := strings.Split(host, ".")
	if tld := labels[len(labels)-1]; len(tld) < 2 || strings.Trim(tld, "abcdefghijklmnopqrstuvwxyz") != "" {
		return fmt.Errorf("%s does not end in a top-level domain such as .com or .org", host)
	}
	if strings.HasPrefix(labels[0], "hatchyard") {
		return fmt.Errorf("%s is a name Hatchyard keeps for itself; choose another", host)
	}
	for _, s := range specialSuffixes {
		if host == s || strings.HasSuffix(host, "."+s) {
			return fmt.Errorf("%s is not a public name a certificate can be issued for; use a domain you own", host)
		}
	}
	if platform = strings.ToLower(strings.TrimSuffix(platform, ".")); platform != "" {
		if host == platform || strings.HasSuffix(host, "."+platform) {
			return fmt.Errorf("%s is the stack's own domain, where Hatchyard names apps itself; use a domain of your own", host)
		}
	}
	return nil
}

// CheckExtraHosts checks a whole list with CheckExtraHost: at most
// MaxExtraHosts, none twice.
func CheckExtraHosts(hosts []string, platform string) error {
	if len(hosts) > MaxExtraHosts {
		return fmt.Errorf("an app may have at most %d domains of its own", MaxExtraHosts)
	}
	seen := map[string]bool{}
	for _, h := range hosts {
		if err := CheckExtraHost(h, platform); err != nil {
			return err
		}
		if seen[h] {
			return fmt.Errorf("%s is listed twice", h)
		}
		seen[h] = true
	}
	return nil
}
