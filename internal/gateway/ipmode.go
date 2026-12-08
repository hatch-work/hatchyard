package gateway

// IP mode (docs/specs/notes/ip-mode.md), step 1: the gateway and its setup
// proxy answer on ports of the server. Building blocks, apps and templates
// still route by name, so they are refused here, plainly, until IP mode has
// them, rather than half working.

import "net/http"

// ipMode reports whether this gateway serves a server with no domain.
func (g *Gateway) ipMode() bool { return g.opts.IP != "" }

// refuseIPMode is the refusal for what IP mode does not do yet.
func refuseIPMode(what string) error {
	return refuse(http.StatusConflict, "%s is not yet in IP mode; it is coming next. This server runs in IP mode (no domain), and for now building blocks, apps and templates need a domain.", what)
}
