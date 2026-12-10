package recipes

import (
	"fmt"
	"strconv"
)

// maxPrefixTries bounds the numbered prefixes ChoosePrefixes tries
// (<prefix>-2 up to <prefix>-<maxPrefixTries>).
const maxPrefixTries = 99

// hostPrefix is the host prefix public port p of an app of r gets: the
// install's own (chosen), else the recipe's, else the app's name (and
// <app>-<port> beyond the first public port). Resolve uses it.
func hostPrefix(r *Recipe, app string, chosen map[string]string, p Port, first bool) string {
	if v := chosen[p.Name]; v != "" {
		return v
	}
	for _, h := range r.Hosts {
		if h.Port == p.Name && h.Prefix != "" {
			return h.Prefix
		}
	}
	if first {
		return app
	}
	return app + "-" + p.Name
}

// PlannedHosts are the public hosts an app of r named app serves on domain
// with the prefixes chosen for it (nil for the recipe's own), in port
// order. Domains of the app's own are not among them.
func PlannedHosts(r *Recipe, app, domain string, chosen map[string]string) []string {
	var out []string
	first := true
	for _, p := range r.Run.Ports {
		if !p.Public {
			continue
		}
		out = append(out, hostPrefix(r, app, chosen, p, first)+"."+domain)
		first = false
	}
	return out
}

// ChoosePrefixes picks the host prefix of each public port of a new app of
// r named app, by port name, so that none of its hosts on domain is one in
// taken (by CheckHosts' rules, wildcards included) or another of its own.
// For each port it tries, in order: want's prefix for it, the recipe's
// prefix, the app's name (<app>-<port> beyond the first port), then the
// recipe's prefix numbered: <prefix>-2, <prefix>-3 and on. App names are
// unique on a stack, so the app's name is nearly always free. A recipe with
// no public port gets an empty map.
//
// The prefixes are kept on the app's record (Inputs.Prefixes), so its
// address never changes on an upgrade or a new install of the same app.
func ChoosePrefixes(r *Recipe, app, domain string, want map[string]string, taken []string) (map[string]string, error) {
	out := map[string]string{}
	used := append([]string(nil), taken...)
	first := true
	for _, p := range r.Run.Ports {
		if !p.Public {
			continue
		}
		def := hostPrefix(r, app, nil, p, first)
		named := app
		if !first {
			named = app + "-" + p.Name
		}
		cands := []string{want[p.Name], def, named}
		for i := 2; i <= maxPrefixTries; i++ {
			cands = append(cands, def+"-"+strconv.Itoa(i))
		}
		got := ""
		for _, c := range cands {
			if c == "" || len(c) > 63 || !labelOK(c) || IsReservedHost(c) {
				continue
			}
			host := c + "." + domain
			try := Resolved{Hosts: []ResolvedHost{{Host: host, Port: p.Name, Number: p.Port}}}
			if try.CheckHosts(used) != nil {
				continue
			}
			got = c
			used = append(used, host)
			break
		}
		if got == "" {
			return nil, fmt.Errorf("no free address was found for %s's port %s on %s", app, p.Name, domain)
		}
		out[p.Name] = got
		first = false
	}
	return out, nil
}
