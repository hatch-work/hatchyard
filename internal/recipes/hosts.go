package recipes

import (
	"fmt"
	"io/fs"
	"sort"
	"strings"

	bundlesfs "github.com/hatch-work/hatchyard/bundles"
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
