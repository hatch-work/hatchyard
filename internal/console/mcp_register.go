package console

import (
	"crypto/rand"
	"encoding/base32"
	"encoding/json"
	"mime"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// The console as the authorization server MCP clients find through a
// gateway's protected resource metadata (RFC 9728), as the MCP
// authorization spec (revision 2025-06-18) asks:
//
//   - GET /.well-known/oauth-authorization-server: RFC 8414 metadata.
//   - POST /api/oauth/register: dynamic client registration (RFC 7591),
//     for public clients only. A client gets an id that starts "dyn-" and
//     no secret: it proves nothing at the token endpoint, so PKCE (S256)
//     and exact redirect addresses are what bind its codes to it. Nothing
//     about a registered client can be changed or read back later.
//
// A registered client is shown on the consent page as self-registered:
// its name is its own claim.

const (
	mcpRegisterPath = "/api/oauth/register"
	// dynPrefix starts every self-registered client's id. oauth_clients
	// refuses ids that start with it, so the two kinds never meet.
	dynPrefix = "dyn-"
	// mcpRegistersPerHour is how many clients one address may register in
	// an hour; maxUnusedClients how many never-allowed clients may wait at
	// once (they go a day after registering).
	mcpRegistersPerHour = 20
	maxUnusedClients    = 2000
	// maxRedirects, maxRedirectLen and maxRegisterBody bound a
	// registration.
	maxRedirects    = 8
	maxRedirectLen  = 512
	maxRegisterBody = 16 << 10
	// unnamedClient is shown for a client that gave no name.
	unnamedClient = "An unnamed app"
)

// authServerMetadata serves the RFC 8414 document.
func (s *Server) authServerMetadata(w http.ResponseWriter, r *http.Request) {
	doc := map[string]any{
		"issuer":                                         s.publicURL,
		"authorization_endpoint":                         s.publicURL + "/oauth/authorize",
		"token_endpoint":                                 s.publicURL + "/api/oauth/token",
		"registration_endpoint":                          s.publicURL + mcpRegisterPath,
		"revocation_endpoint":                            s.publicURL + "/api/oauth/revoke",
		"response_types_supported":                       []string{"code"},
		"response_modes_supported":                       []string{"query"},
		"grant_types_supported":                          []string{"authorization_code", "refresh_token", grantTokenExchange},
		"token_endpoint_auth_methods_supported":          []string{"client_secret_basic", "none"},
		"revocation_endpoint_auth_methods_supported":     []string{"client_secret_basic", "none"},
		"code_challenge_methods_supported":               []string{"S256"},
		"scopes_supported":                               append([]string{gateway.GatewayScope}, knownScopes...),
		"authorization_response_iss_parameter_supported": true,
	}
	b, err := json.Marshal(doc)
	if err != nil {
		panic(err)
	}
	writePublicJSON(w, b)
}

// registration is the part of an RFC 7591 request the console reads.
// Anything else is ignored.
type registration struct {
	RedirectURIs            []string `json:"redirect_uris"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types"`
	ClientName              string   `json:"client_name"`
}

// registered is the RFC 7591 answer.
type registered struct {
	ClientID                string   `json:"client_id"`
	ClientIDIssuedAt        int64    `json:"client_id_issued_at"`
	ClientName              string   `json:"client_name"`
	RedirectURIs            []string `json:"redirect_uris"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
}

// registerError answers an RFC 7591 §3.2.2 error with a plain description.
func registerError(w http.ResponseWriter, status int, code, desc string) {
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]string{"error": code, "error_description": desc})
}

// mcpRegister is POST /api/oauth/register.
func (s *Server) mcpRegister(w http.ResponseWriter, r *http.Request) {
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "application/json" {
		registerError(w, http.StatusBadRequest, "invalid_client_metadata", "Send the registration as JSON.")
		return
	}
	now := s.now()
	if !s.mcpRegisters.take(clientIP(r, s.proxyHops), now) {
		w.Header().Set("Retry-After", "3600")
		registerError(w, http.StatusTooManyRequests, "temporarily_unavailable", "Too many apps were registered from this network. Try again in an hour.")
		return
	}
	var reg registration
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRegisterBody))
	if err := dec.Decode(&reg); err != nil {
		registerError(w, http.StatusBadRequest, "invalid_client_metadata", "The registration is not valid JSON.")
		return
	}
	name, desc := checkRegistration(&reg)
	if desc != "" {
		code := "invalid_client_metadata"
		if strings.HasPrefix(desc, "redirect") {
			code = "invalid_redirect_uri"
		}
		registerError(w, http.StatusBadRequest, code, desc)
		return
	}
	if n, err := s.store.countUnusedMCPClients(); err != nil {
		s.log.ErrorContext(r.Context(), "the registered MCP clients could not be counted", "err", err)
		registerError(w, http.StatusInternalServerError, "server_error", "The console could not register the app. Try again in a minute.")
		return
	} else if n >= maxUnusedClients {
		w.Header().Set("Retry-After", "3600")
		registerError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "The console is not taking new apps right now. Try again later.")
		return
	}
	id, err := newDynClientID()
	if err != nil {
		panic(err)
	}
	c := mcpClient{ID: id, Name: name, RedirectURIs: reg.RedirectURIs, CreatedAt: now}
	if err := s.store.addMCPClient(c); err != nil {
		s.log.ErrorContext(r.Context(), "an MCP client could not be registered", "err", err)
		registerError(w, http.StatusInternalServerError, "server_error", "The console could not register the app. Try again in a minute.")
		return
	}
	s.audit(0, "mcp_client_registered", "client "+id)
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(registered{
		ClientID: id, ClientIDIssuedAt: now.Unix(), ClientName: name, RedirectURIs: reg.RedirectURIs,
		GrantTypes: []string{"authorization_code", "refresh_token"}, ResponseTypes: []string{"code"},
		TokenEndpointAuthMethod: "none",
	})
}

// checkRegistration checks reg and returns the client's name, or a plain
// description of what is wrong. A client asking for a secret-based token
// endpoint method gets "none" instead (RFC 7591 §3.2.1 lets the server
// replace a value): no secret is ever made.
func checkRegistration(reg *registration) (string, string) {
	if len(reg.RedirectURIs) == 0 || len(reg.RedirectURIs) > maxRedirects {
		return "", "redirect_uris must list 1 to 8 addresses."
	}
	for _, u := range reg.RedirectURIs {
		if !registrableRedirect(u) {
			return "", "redirect_uris: each address must be https, or http on 127.0.0.1, [::1] or localhost, with no fragment, user or wildcard."
		}
	}
	switch reg.TokenEndpointAuthMethod {
	case "", "none", "client_secret_basic", "client_secret_post":
	default:
		return "", "token_endpoint_auth_method must be none: only public clients may register."
	}
	for _, g := range reg.GrantTypes {
		if g != "authorization_code" && g != "refresh_token" {
			return "", "grant_types may be authorization_code and refresh_token only."
		}
	}
	for _, t := range reg.ResponseTypes {
		if t != "code" {
			return "", "response_types may be code only."
		}
	}
	name := strings.TrimSpace(reg.ClientName)
	if !utf8.ValidString(name) || strings.IndexFunc(name, func(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) }) >= 0 {
		return "", "client_name must be plain text."
	}
	if utf8.RuneCountInString(name) > maxClientName {
		return "", "client_name must be at most 100 characters."
	}
	if name == "" {
		name = unnamedClient
	}
	return name, ""
}

// registrableRedirect reports whether u may be a registered redirect
// address: https with a host, or http to a loopback host (RFC 8252 §7.3),
// absolute, with no user, fragment or wildcard.
func registrableRedirect(u string) bool {
	if len(u) > maxRedirectLen || strings.ContainsAny(u, "*\\ \t\r\n") {
		return false
	}
	p, err := url.Parse(u)
	if err != nil || p.Host == "" || p.User != nil || p.Fragment != "" || p.Opaque != "" || strings.Contains(u, "#") {
		return false
	}
	switch p.Scheme {
	case "https":
		return true
	case "http":
		return isLoopbackHost(p.Hostname())
	}
	return false
}

// isLoopbackHost reports whether h is 127.0.0.1, ::1 or localhost.
func isLoopbackHost(h string) bool {
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && (ip.Equal(net.IPv4(127, 0, 0, 1)) || ip.Equal(net.IPv6loopback))
}

// redirectMatches reports whether asked is one of the client's registered
// addresses: byte for byte, or for an http loopback address the same but
// for the port (RFC 8252 §7.3: a native app gets a port when it starts).
func (c mcpClient) redirectMatches(asked string) bool {
	if asked == "" {
		return false
	}
	if slices.Contains(c.RedirectURIs, asked) {
		return true
	}
	a, err := url.Parse(asked)
	if err != nil || a.Scheme != "http" || !isLoopbackHost(a.Hostname()) || a.User != nil || a.Fragment != "" || strings.Contains(asked, "#") {
		return false
	}
	for _, reg := range c.RedirectURIs {
		b, err := url.Parse(reg)
		if err != nil || b.Scheme != "http" || b.Hostname() != a.Hostname() {
			continue
		}
		if b.EscapedPath() == a.EscapedPath() && b.RawQuery == a.RawQuery && validPort(a.Port()) {
			return true
		}
	}
	return false
}

// validPort reports whether p is empty or a port number.
func validPort(p string) bool {
	if p == "" {
		return true
	}
	if len(p) > 5 {
		return false
	}
	n := 0
	for _, c := range p {
		if c < '0' || c > '9' {
			return false
		}
		n = n*10 + int(c-'0')
	}
	return n > 0 && n <= 65535
}

// newDynClientID is dynPrefix and 26 random lowercase base32 characters.
func newDynClientID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	enc := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b)
	return dynPrefix + strings.ToLower(enc), nil
}

// isDynClientID reports whether id has the shape of a self-registered
// client's id.
func isDynClientID(id string) bool {
	if !strings.HasPrefix(id, dynPrefix) || len(id) != len(dynPrefix)+26 {
		return false
	}
	for _, c := range id[len(dynPrefix):] {
		if !(c >= 'a' && c <= 'z' || c >= '2' && c <= '7') {
			return false
		}
	}
	return true
}
