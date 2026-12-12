package gateway

// Sign-in for MCP clients: the gateway as an OAuth protected resource (RFC
// 9728), as the MCP authorization spec asks.
//
// When a trusted issuer is set (tokens.go), the gateway says where to sign
// in: GET /.well-known/oauth-protected-resource answers its resource (the
// policy's audience, this gateway's own URL) and the console as its one
// authorization server, and every 401 carries
// WWW-Authenticate: Bearer resource_metadata="<that address>". An MCP
// client such as Claude then registers itself at the console, sends the
// person there to sign in, and comes back with a short access token for
// this gateway alone. With no trusted issuer, as on a self-hosted gateway
// with no console, the metadata is 404 and the 401 names only the realm:
// pasted hy_ keys are the only way in.

import (
	"net/http"
	"strings"
)

const (
	// protectedResourcePath is the RFC 9728 well-known address.
	protectedResourcePath = "/.well-known/oauth-protected-resource"
	// GatewayScope is the console's scope for "whatever my role allows on
	// this gateway". The gateway lists it so MCP clients ask for it; the
	// console turns it into the gateway's own grants.
	GatewayScope = "hatchyard:gateway"
)

// protectedResourceMeta is the RFC 9728 document.
type protectedResourceMeta struct {
	Resource               string   `json:"resource"`
	AuthorizationServers   []string `json:"authorization_servers"`
	BearerMethodsSupported []string `json:"bearer_methods_supported"`
	ScopesSupported        []string `json:"scopes_supported"`
	ResourceName           string   `json:"resource_name"`
	ResourceDocumentation  string   `json:"resource_documentation,omitempty"`
}

// protectedResource serves the metadata for the resource audience+suffix:
// suffix "" for the gateway itself, "/mcp" for its MCP address (RFC 9728
// §3.1 puts the path after the well-known part). 404 with no trusted
// issuer.
func (g *Gateway) protectedResource(suffix string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p := g.TrustedIssuerPolicy()
		if p == nil {
			writeError(w, http.StatusNotFound, "this gateway has no sign-in server: connect with an API key")
			return
		}
		w.Header().Set("Cache-Control", "public, max-age=300")
		writeJSON(w, http.StatusOK, protectedResourceMeta{
			Resource:               strings.TrimRight(p.Audience, "/") + suffix,
			AuthorizationServers:   []string{p.Issuer},
			BearerMethodsSupported: []string{"header"},
			ScopesSupported:        []string{GatewayScope},
			ResourceName:           "Hatchyard MCP gateway",
		})
	}
}

// bearerChallenge is the WWW-Authenticate value of a 401: the realm, and
// with a trusted issuer the address of the resource metadata (RFC 9728
// §5.1). The address is built from the policy only, never from the
// request's Host.
func (g *Gateway) bearerChallenge() string {
	p := g.TrustedIssuerPolicy()
	if p == nil || strings.ContainsAny(p.Audience, "\"\\") {
		return `Bearer realm="hatchyard"`
	}
	return `Bearer realm="hatchyard", resource_metadata="` + strings.TrimRight(p.Audience, "/") + protectedResourcePath + `"`
}
