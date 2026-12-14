package client

import (
	"regexp"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// actingRoutes are the gateway's routes that take acting (the gateway's
// withActing), by method: the path, its query left out. They are the
// routes that change what is released: an app's or a building block's
// settings, secrets, code and installs, and the private network's
// changes (its reads, GET, take none). Stop, start, restart and wake are
// deliberately not among them: they change no released version, and a
// start runs only released values, so no change is held for them.
var actingRoutes = map[string][]*regexp.Regexp{
	"POST": {
		regexp.MustCompile(`^/api/installs$`),
		regexp.MustCompile(`^/api/apps/[^/]+/upgrade$`),
		regexp.MustCompile(`^/api/apps/[^/]+/env/use$`),
		regexp.MustCompile(`^/api/apps/[^/]+/env/wire$`),
		regexp.MustCompile(`^` + regexp.QuoteMeta(gateway.TemplatesInstallPath) + `$`),
		regexp.MustCompile(`^` + regexp.QuoteMeta(gateway.TemplatesInstallFilesPath) + `$`),
		regexp.MustCompile(`^/api/network/connectors$`),
		regexp.MustCompile(`^/api/network/people$`),
	},
	"DELETE": {
		regexp.MustCompile(`^/api/apps/[^/]+$`),
		regexp.MustCompile(`^/api/apps/[^/]+/secrets/[^/]+$`),
		regexp.MustCompile(`^/api/secrets/[^/]+/[^/]+$`),
		regexp.MustCompile(`^/api/network/connectors/[^/]+$`),
		regexp.MustCompile(`^/api/network/people/[^/]+$`),
		regexp.MustCompile(`^/api/network/people$`), // ?member=: a leaver's devices
	},
	"PATCH": {
		regexp.MustCompile(`^/api/apps/[^/]+$`),
		regexp.MustCompile(`^/api/apps/[^/]+/env$`),
		regexp.MustCompile(`^/api/bundles/[^/]+$`),
	},
	"PUT": {
		regexp.MustCompile(`^/api/apps/[^/]+/secrets/[^/]+$`),
		regexp.MustCompile(`^/api/apps/[^/]+/extra-hosts$`),
		regexp.MustCompile(`^/api/secrets/[^/]+/[^/]+$`),
		regexp.MustCompile(`^/api/network$`),
		regexp.MustCompile(`^/api/network/office-targets/[^/]+/[^/]+$`),
	},
}

// actingRoute reports whether method and path are a route that takes
// acting.
func actingRoute(method, path string) bool {
	for i := 0; i < len(path); i++ {
		if path[i] == '?' {
			path = path[:i]
			break
		}
	}
	for _, re := range actingRoutes[method] {
		if re.MatchString(path) {
			return true
		}
	}
	return false
}
