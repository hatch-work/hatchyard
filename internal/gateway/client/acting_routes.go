package client

import (
	"regexp"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// actingRoutes are the gateway's routes that take acting (the gateway's
// withActing), by method: the path, its query left out.
var actingRoutes = map[string][]*regexp.Regexp{
	"POST": {
		regexp.MustCompile(`^/api/installs$`),
		regexp.MustCompile(`^/api/apps/[^/]+/upgrade$`),
		regexp.MustCompile(`^/api/apps/[^/]+/env/use$`),
		regexp.MustCompile(`^/api/apps/[^/]+/env/wire$`),
		regexp.MustCompile(`^` + regexp.QuoteMeta(gateway.TemplatesInstallPath) + `$`),
		regexp.MustCompile(`^` + regexp.QuoteMeta(gateway.TemplatesInstallFilesPath) + `$`),
	},
	"DELETE": {
		regexp.MustCompile(`^/api/apps/[^/]+$`),
		regexp.MustCompile(`^/api/apps/[^/]+/secrets/[^/]+$`),
	},
	"PATCH": {
		regexp.MustCompile(`^/api/apps/[^/]+$`),
		regexp.MustCompile(`^/api/apps/[^/]+/env$`),
	},
	"PUT": {
		regexp.MustCompile(`^/api/apps/[^/]+/secrets/[^/]+$`),
		regexp.MustCompile(`^/api/apps/[^/]+/extra-hosts$`),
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
