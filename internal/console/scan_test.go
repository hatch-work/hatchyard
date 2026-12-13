package console

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// The response scanner. TestMain puts it around every console handler made
// in this package's test run (through responseHook, which Handler applies),
// so every response body and header any test produces is checked. It learns
// the secrets from the requests themselves and from the database:
//
//   - passwords: every value posted in a password, current or new field
//   - operator keys: every value posted in a key field or sent as
//     operator_key to /api/register, and every sealed key in the installs
//     table in any common encoding, and the overview's sealed read-only keys
//   - the OpenID provider's signing keys: every sealed_private in oauth_keys,
//     in any common encoding (the private half never leaves the table), and
//     any JWK private member ("d") anywhere
//   - registration tokens: every token sent to /api/register, and by hash
//     every token_hash in the orders table, so a token is caught even if it
//     only ever travelled in a droplet's user data
//   - session ids: every session cookie sent or set
//   - sign-in cookie values (__Host-hy_sso): every one sent or set, and by
//     hash every sso_hash in sessions; never in any body or header but the
//     cookie itself
//   - app sign-in request cookies (__Host-hy_authz): every one sent or set,
//     and by hash every id_hash in oauth_requests; never in any body or
//     header but the cookie itself
//   - app sign-in codes, by every code_hash in oauth_codes: allowed only in
//     the Location header of the one GET /oauth/continue or
//     /oauth/authorize (prompt=none) that issued the code, never in a body
//   - app access and refresh tokens (hya_…, hyr_…), by every token_hash in
//     oauth_access_tokens and oauth_refresh_tokens: allowed only in the
//     body of the one POST /api/oauth/token answer that issued them, and
//     of the token answers that replay that answer inside the refresh grace
//     window (a body whose refresh token replaced one that holds a sealed
//     grace pair), never in a header; and every sealed grace pair in
//     oauth_refresh_tokens, in any common encoding
//   - the setup token and session ids again by hash: every 43-character
//     token-shaped run in a body is hashed and compared with the stored
//     hashes, so a token is caught even if no test ever posts it
//   - sign-in client secrets the same way, by every secret_hash and
//     old_secret_hash in oauth_clients: a secret is shown only by the
//     command line, never in any response; but an app's sign-in client
//     secret (app_clients) is allowed in exactly one response, the PUT
//     /api/door/app-client answer that made it or gave it
//   - password reset tokens the same way, by every token_hash in
//     password_resets, and the __Host-hy_reset cookie's value: the token
//     travels only in the mailed link and that cookie, never in any body
//     or other header
//   - invite tokens the same way: allowed in exactly one response, the one
//     that made the invite
//   - invite codes posted to sign-up (the invite field, as pasted and as
//     the token taken from it): never in any response
//   - ID tokens sent back as id_token_hint (to /oauth/logout or anywhere
//     else): never in any response but a POST /api/oauth/token body, the
//     answer that issues ID tokens
//   - client keys from the fake gateway: allowed in exactly one response, the
//     one that created the key (the overview's read-only keys, in none)
//   - server IPs: every pin_ip in the installs table, and the IP inside
//     every stack address made from one (yard.<ip>.sslip.io), written with
//     dots or dashes. A server's IP shows
//     only in the DNS record an admin or developer must create (an app's
//     domains and the stack's settings), in an sslip.io MCP address on
//     Connect your AI, and under a site admin's Technical details
//
// Any finding fails the whole test run, naming the request but never the
// secret.
func TestMain(m *testing.M) {
	responseHook = theScanner.wrap
	code := m.Run()
	removeStoreTemplate()
	if probs := theScanner.report(); len(probs) > 0 {
		fmt.Fprintf(os.Stderr, "the response scanner found secrets in %d responses:\n", len(probs))
		for _, p := range probs {
			fmt.Fprintln(os.Stderr, "  "+p)
		}
		code = 1
	} else if code == 0 && testing.Verbose() {
		fmt.Fprintf(os.Stderr, "the response scanner checked %d responses and found no secrets\n", theScanner.checked())
	}
	os.Exit(code)
}

var theScanner = newScanner()

type scanner struct {
	mu          sync.Mutex
	passwords   map[string]bool
	opKeys      map[string]bool
	regTokens   map[string]bool
	credValues  map[string]bool // credential field values posted
	sessionIDs  map[string]bool
	sealed      map[string]bool   // encodings of every sealed key seen
	tokenHashes map[string]string // hash -> what it is (setup token, session id)
	inviteHash  map[string]bool
	inviteSeen  map[string]int  // invite hash -> responses showing the token
	appSecret   map[string]bool // hashes of app sign-in client secrets
	appSecSeen  map[string]int  // app secret hash -> responses showing it
	inviteCodes map[string]bool // invite codes posted to sign-up
	idHints     map[string]bool // ID tokens sent as id_token_hint
	clientSeen  map[string]int  // client key -> responses showing it
	serverIPs   map[string]bool
	sealedIdx   substrIndex // sealed, indexed for check
	sessionIdx  substrIndex // sessionIDs, indexed for check
	ssoValues   map[string]bool
	ssoIdx      substrIndex // ssoValues, indexed for check
	authzValues map[string]bool
	authzIdx    substrIndex     // authzValues, indexed for check
	codeHashes  map[string]bool // hashes of app sign-in codes
	codeSeen    map[string]int  // code hash -> Location headers showing it
	appTokens   map[string]bool // hashes of app access and refresh tokens
	appSeen     map[string]int  // app token hash -> bodies showing it
	graceNext   map[string]bool // refresh token hashes a grace pair may replay
	problems    []string
	responses   int
}

func newScanner() *scanner {
	return &scanner{
		passwords:   map[string]bool{},
		opKeys:      map[string]bool{},
		regTokens:   map[string]bool{},
		credValues:  map[string]bool{},
		sessionIDs:  map[string]bool{},
		ssoValues:   map[string]bool{},
		authzValues: map[string]bool{},
		codeHashes:  map[string]bool{},
		codeSeen:    map[string]int{},
		appTokens:   map[string]bool{},
		appSeen:     map[string]int{},
		graceNext:   map[string]bool{},
		sealed:      map[string]bool{},
		tokenHashes: map[string]string{},
		inviteHash:  map[string]bool{},
		appSecret:   map[string]bool{},
		appSecSeen:  map[string]int{},
		inviteSeen:  map[string]int{},
		inviteCodes: map[string]bool{},
		idHints:     map[string]bool{},
		clientSeen:  map[string]int{},
		serverIPs:   map[string]bool{},
	}
}

// ipShownPath is Connect your AI, the one page that may hold a server's IP
// (an sslip.io MCP address holds it, and the page says so). The DNS records
// a domain needs are CNAMEs to the workspace's name, so no domains page or
// setting is among them.
var ipShownPath = regexp.MustCompile(`^/installs/[0-9a-f]{32}/keys$`)

// openRoute is the redirect route to a platform tool or an app; its 302
// (empty body) carries the address in Location, and nothing else on it may.
var openRoute = regexp.MustCompile(`^/installs/[0-9a-f]{32}/(open/[a-z0-9-]+|apps/[0-9a-f]{32}/open)$`)

// addressIP is the IPv4 address inside a stack's address whose host is made
// from it (yard.203.0.113.7.sslip.io, or with dashes), or "".
func addressIP(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	host := u.Hostname()
	if _, ipBased := stackDomainOf(raw); !ipBased {
		return ""
	}
	m := embeddedIPv4.FindString(host)
	m = strings.Trim(m, ".-")
	ip := net.ParseIP(strings.ReplaceAll(m, "-", "."))
	if ip == nil || ip.To4() == nil {
		return ""
	}
	return ip.String()
}

// techDetails is a site admin's Technical details disclosure.
var techDetails = regexp.MustCompile(`(?s)<details class="tech">.*?</details>`)

// teeWriter passes the response through and keeps a copy of the body.
type teeWriter struct {
	http.ResponseWriter
	buf    bytes.Buffer
	status int
}

func (t *teeWriter) WriteHeader(code int) {
	if t.status == 0 {
		t.status = code
	}
	t.ResponseWriter.WriteHeader(code)
}

// Unwrap lets http.ResponseController reach the writer below, so a
// stream (the live log tail) is flushed through the scanner too.
func (t *teeWriter) Unwrap() http.ResponseWriter { return t.ResponseWriter }

func (t *teeWriter) Write(p []byte) (int, error) {
	if t.status == 0 {
		t.status = http.StatusOK
	}
	t.buf.Write(p)
	return t.ResponseWriter.Write(p)
}

func (sc *scanner) wrap(s *Server, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var form url.Values
		if r.Body != nil {
			body, err := io.ReadAll(io.LimitReader(r.Body, 2*maxFormBytes))
			if err == nil {
				// What is past the part read stays for the handler, so its
				// own body cap still sees a body that is too large.
				r.Body = struct {
					io.Reader
					io.Closer
				}{io.MultiReader(bytes.NewReader(body), r.Body), r.Body}
				form, _ = url.ParseQuery(string(body))
				var api struct {
					Token       string `json:"token"`
					OperatorKey string `json:"operator_key"`
				}
				if json.Unmarshal(body, &api) == nil {
					form = url.Values{"key": {api.OperatorKey}, "regtoken": {api.Token}}
				}
			}
		}
		sc.noteRequest(r, form)
		sc.noteStore(s)
		tee := &teeWriter{ResponseWriter: w}
		next.ServeHTTP(tee, r)
		sc.noteSetCookies(w.Header())
		sc.noteStore(s)
		sc.check(r.Method, r.URL.Path, tee.status, w.Header(), tee.buf.Bytes())
	})
}

func (sc *scanner) noteRequest(r *http.Request, form url.Values) {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	for _, f := range []string{"password", "current", "new"} {
		for _, v := range form[f] {
			if len(v) >= 8 {
				sc.passwords[v] = true
			}
		}
	}
	for _, v := range form["key"] {
		if v = strings.TrimSpace(v); len(v) >= 16 {
			sc.opKeys[v] = true
		}
	}
	for _, v := range form["invite"] {
		if v = strings.TrimSpace(v); len(v) >= 16 {
			sc.inviteCodes[v] = true
		}
		if tok := inviteTokenFrom(v); tok != "" {
			sc.inviteCodes[tok] = true
		}
	}
	for _, v := range form["regtoken"] {
		if len(v) >= 16 {
			sc.regTokens[v] = true
		}
	}
	// Credential values: every f_<field> posted, secret or not. A page may
	// show at most the last 4 characters of a field that is not secret, so
	// the whole value must never appear.
	// Secret app settings (secret.<name> on the app install form) are the
	// same: they go to the gateway and never come back.
	for name, vs := range form {
		if !strings.HasPrefix(name, "f_") && !strings.HasPrefix(name, "secret.") {
			continue
		}
		for _, v := range vs {
			if v = strings.TrimSpace(v); len(v) >= 8 {
				sc.credValues[v] = true
			}
		}
	}
	for _, v := range r.URL.Query()["id_token_hint"] {
		if len(v) >= 16 {
			sc.idHints[v] = true
		}
	}
	if c, err := r.Cookie(sessionCookie); err == nil && c.Value != "" {
		sc.noteSessionID(c.Value)
	}
	if c, err := r.Cookie(ssoCookie); err == nil && c.Value != "" {
		sc.noteSSO(c.Value)
	}
	if c, err := r.Cookie(authzCookie); err == nil && c.Value != "" {
		sc.noteAuthz(c.Value)
	}
	if c, err := r.Cookie(resetCookie); err == nil && len(c.Value) >= 16 {
		sc.tokenHashes[hashToken(c.Value)] = "a password reset token"
	}
}

func (sc *scanner) noteSetCookies(h http.Header) {
	resp := http.Response{Header: h}
	sc.mu.Lock()
	defer sc.mu.Unlock()
	for _, c := range resp.Cookies() {
		if c.Name == sessionCookie && c.Value != "" {
			sc.noteSessionID(c.Value)
		}
		if c.Name == ssoCookie && c.Value != "" {
			sc.noteSSO(c.Value)
		}
		if c.Name == authzCookie && c.Value != "" {
			sc.noteAuthz(c.Value)
		}
		if c.Name == resetCookie && len(c.Value) >= 16 {
			sc.tokenHashes[hashToken(c.Value)] = "a password reset token"
		}
	}
}

// noteAuthz adds an app sign-in request cookie value to the set and its
// index. sc.mu is held. Short values (a test's forged cookie) say nothing.
func (sc *scanner) noteAuthz(v string) {
	if len(v) >= 16 && !sc.authzValues[v] {
		sc.authzValues[v] = true
		sc.authzIdx.add(v)
	}
}

// noteSessionID adds a session id to the set and its index. sc.mu is held.
func (sc *scanner) noteSessionID(v string) {
	if !sc.sessionIDs[v] {
		sc.sessionIDs[v] = true
		sc.sessionIdx.add(v)
	}
}

// noteSSO adds a sign-in cookie value to the set and its index. sc.mu is
// held.
func (sc *scanner) noteSSO(v string) {
	if !sc.ssoValues[v] {
		sc.ssoValues[v] = true
		sc.ssoIdx.add(v)
	}
}

// noteStore learns the hashes and sealed keys the console holds right now.
// A closed or broken store is skipped: the test that broke it is checking
// something else.
func (sc *scanner) noteStore(s *Server) {
	db := s.store.db
	var hashes []struct{ h, kind string }
	var invites, appSecrets []string
	var blobs [][]byte
	if rows, err := db.Query(`SELECT hash FROM setup_token`); err == nil {
		for rows.Next() {
			var h string
			if rows.Scan(&h) == nil {
				hashes = append(hashes, struct{ h, kind string }{h, "the setup token"})
			}
		}
		rows.Close()
	}
	if rows, err := db.Query(`SELECT id_hash FROM sessions`); err == nil {
		for rows.Next() {
			var h string
			if rows.Scan(&h) == nil {
				hashes = append(hashes, struct{ h, kind string }{h, "a session id"})
			}
		}
		rows.Close()
	}
	if rows, err := db.Query(`SELECT sso_hash FROM sessions WHERE sso_hash IS NOT NULL`); err == nil {
		for rows.Next() {
			var h string
			if rows.Scan(&h) == nil {
				hashes = append(hashes, struct{ h, kind string }{h, "a sign-in cookie"})
			}
		}
		rows.Close()
	}
	if rows, err := db.Query(`SELECT id_hash FROM oauth_requests`); err == nil {
		for rows.Next() {
			var h string
			if rows.Scan(&h) == nil {
				hashes = append(hashes, struct{ h, kind string }{h, "an app sign-in request cookie"})
			}
		}
		rows.Close()
	}
	var codes []string
	if rows, err := db.Query(`SELECT code_hash FROM oauth_codes`); err == nil {
		for rows.Next() {
			var h string
			if rows.Scan(&h) == nil {
				codes = append(codes, h)
			}
		}
		rows.Close()
	}
	// App tokens are deleted when their grant is revoked; the scanner keeps
	// every hash it has seen.
	var appTokens []string
	if rows, err := db.Query(`SELECT token_hash FROM oauth_access_tokens UNION ALL SELECT token_hash FROM oauth_refresh_tokens`); err == nil {
		for rows.Next() {
			var h string
			if rows.Scan(&h) == nil {
				appTokens = append(appTokens, h)
			}
		}
		rows.Close()
	}
	// The refresh tokens a grace pair names: the answer that gave one may be
	// given again while the pair is kept.
	var graceNext []string
	if rows, err := db.Query(`SELECT replaced_by FROM oauth_refresh_tokens WHERE grace_sealed IS NOT NULL AND replaced_by IS NOT NULL`); err == nil {
		for rows.Next() {
			var h string
			if rows.Scan(&h) == nil {
				graceNext = append(graceNext, h)
			}
		}
		rows.Close()
	}
	if rows, err := db.Query(`SELECT token_hash FROM orders WHERE token_hash IS NOT NULL`); err == nil {
		for rows.Next() {
			var h string
			if rows.Scan(&h) == nil {
				hashes = append(hashes, struct{ h, kind string }{h, "a registration token"})
			}
		}
		rows.Close()
	}
	// Sign-in client secrets, current and old: shown only by the command
	// line that made them, never in an HTTP response.
	if rows, err := db.Query(`SELECT secret_hash FROM oauth_clients UNION SELECT old_secret_hash FROM oauth_clients WHERE old_secret_hash IS NOT NULL`); err == nil {
		for rows.Next() {
			var h string
			if rows.Scan(&h) == nil {
				hashes = append(hashes, struct{ h, kind string }{h, "a sign-in client secret"})
			}
		}
		rows.Close()
	}
	if rows, err := db.Query(`SELECT o.secret_hash FROM oauth_clients o JOIN app_clients a ON a.client_id = o.id
		UNION SELECT o.old_secret_hash FROM oauth_clients o JOIN app_clients a ON a.client_id = o.id WHERE o.old_secret_hash IS NOT NULL`); err == nil {
		for rows.Next() {
			var h string
			if rows.Scan(&h) == nil {
				appSecrets = append(appSecrets, h)
			}
		}
		rows.Close()
	}
	if rows, err := db.Query(`SELECT token_hash FROM password_resets`); err == nil {
		for rows.Next() {
			var h string
			if rows.Scan(&h) == nil {
				hashes = append(hashes, struct{ h, kind string }{h, "a password reset token"})
			}
		}
		rows.Close()
	}
	if rows, err := db.Query(`SELECT token_hash FROM invites`); err == nil {
		for rows.Next() {
			var h string
			if rows.Scan(&h) == nil {
				invites = append(invites, h)
			}
		}
		rows.Close()
	}
	var ips []string
	if rows, err := db.Query(`SELECT pin_ip FROM installs WHERE pin_ip != ''`); err == nil {
		for rows.Next() {
			var ip string
			if rows.Scan(&ip) == nil {
				ips = append(ips, ip)
			}
		}
		rows.Close()
	}
	// The IP inside a stack's own address (yard.<ip>.sslip.io), even when
	// the connection is pinned elsewhere.
	if rows, err := db.Query(`SELECT url FROM installs`); err == nil {
		for rows.Next() {
			var u string
			if rows.Scan(&u) == nil {
				if ip := addressIP(u); ip != "" {
					ips = append(ips, ip)
				}
			}
		}
		rows.Close()
	}
	sc.mu.Lock()
	for _, ip := range ips {
		sc.serverIPs[ip] = true
	}
	sc.mu.Unlock()
	if rows, err := db.Query(`SELECT sealed_key FROM installs`); err == nil {
		for rows.Next() {
			var b []byte
			if rows.Scan(&b) == nil && len(b) > 0 {
				blobs = append(blobs, b)
			}
		}
		rows.Close()
	}
	// The sealed keys of template installs.
	if rows, err := db.Query(`SELECT key_sealed FROM template_installs WHERE key_sealed IS NOT NULL`); err == nil {
		for rows.Next() {
			var b []byte
			if rows.Scan(&b) == nil && len(b) > 0 {
				blobs = append(blobs, b)
			}
		}
		rows.Close()
	}
	// The overview's sealed read-only keys, the OpenID provider's sealed
	// signing keys, and the sealed token pairs kept for a refresh's grace
	// window.
	for _, q := range []string{`SELECT sealed_key FROM overview_keys`, `SELECT sealed_op FROM overview_revokes`, `SELECT sealed_private FROM oauth_keys`,
		`SELECT grace_sealed FROM oauth_refresh_tokens WHERE grace_sealed IS NOT NULL`} {
		rows, err := db.Query(q)
		if err != nil {
			continue
		}
		for rows.Next() {
			var b []byte
			if rows.Scan(&b) == nil && len(b) > 0 {
				blobs = append(blobs, b)
			}
		}
		rows.Close()
	}
	// Each sealed credential field, and the stored JSON whole.
	if rows, err := db.Query(`SELECT sealed_fields FROM credentials`); err == nil {
		for rows.Next() {
			var b []byte
			if rows.Scan(&b) == nil && len(b) > 0 {
				blobs = append(blobs, b)
				var fields map[string][]byte
				if json.Unmarshal(b, &fields) == nil {
					for _, f := range fields {
						blobs = append(blobs, f)
					}
				}
			}
		}
		rows.Close()
	}
	sc.mu.Lock()
	defer sc.mu.Unlock()
	for _, x := range hashes {
		sc.tokenHashes[x.h] = x.kind
	}
	for _, h := range invites {
		sc.inviteHash[h] = true
	}
	for _, h := range appSecrets {
		sc.appSecret[h] = true
	}
	for _, h := range codes {
		sc.codeHashes[h] = true
	}
	for _, h := range appTokens {
		sc.appTokens[h] = true
	}
	for _, h := range graceNext {
		sc.graceNext[h] = true
	}
	for _, b := range blobs {
		for _, enc := range []string{
			string(b),
			hex.EncodeToString(b),
			base64.StdEncoding.EncodeToString(b),
			base64.RawStdEncoding.EncodeToString(b),
			base64.URLEncoding.EncodeToString(b),
			base64.RawURLEncoding.EncodeToString(b),
		} {
			if !sc.sealed[enc] {
				sc.sealed[enc] = true
				sc.sealedIdx.add(enc)
			}
		}
	}
}

// tokenRun is what tokenRuns finds; TestTokenRunsMatchesRegexp holds them
// together.
var tokenRun = regexp.MustCompile(`[A-Za-z0-9_-]{43,}`)

// privateJWK is a JWK's private member: a P-256 key's "d" is 43 base64url
// characters.
var privateJWK = regexp.MustCompile(`"d"\s*:\s*"[A-Za-z0-9_-]{40,}"`)

// appToken is an app access or refresh token: its prefix and 32 random
// bytes, base64url. Its hash is of the whole value.
var appToken = regexp.MustCompile(`hy[ar]_[A-Za-z0-9_-]{43}`)

// keyCreatePath is the one route whose response may show a new client key.
var keyCreatePath = regexp.MustCompile(`^/installs/[0-9a-f]{32}/keys$`)

// check scans one response. method and path name the request in findings.
func (sc *scanner) check(method, path string, status int, h http.Header, body []byte) {
	// text is the body and every header but the cookies; loc is the
	// Location header, kept apart too because one may hold an app's code.
	text, loc := string(body), ""
	headers := ""
	for name, vs := range h {
		switch http.CanonicalHeaderKey(name) {
		case "Set-Cookie":
			continue // the session cookie itself is where a session id belongs
		case "Location":
			loc = strings.Join(vs, "\n")
			continue
		}
		text += "\n" + strings.Join(vs, "\n")
		headers += "\n" + strings.Join(vs, "\n")
	}
	where := method + " " + loggablePath(path)
	appHashes := func(s string) []string {
		var out []string
		for _, tok := range uniq(appToken.FindAllString(s, -1)) {
			out = append(out, hashToken(tok))
		}
		return out
	}
	bodyApp, headerApp := appHashes(string(body)), appHashes(headers+"\n"+loc)

	// Hash every token-shaped window before taking the lock.
	windows := func(s string) []string {
		var out []string
		for _, run := range tokenRuns(s) {
			for i := 0; i+43 <= len(run); i++ {
				out = append(out, hashToken(run[i:i+43]))
			}
		}
		return out
	}
	textHashes, locHashes := windows(text), windows(loc)
	windowHashes := append(append([]string(nil), textHashes...), locHashes...)
	text += "\n" + loc

	sc.mu.Lock()
	defer sc.mu.Unlock()
	sc.responses++
	found := map[string]bool{}
	add := func(what string) {
		if !found[what] {
			found[what] = true
			sc.problems = append(sc.problems, fmt.Sprintf("%s: the response shows %s", where, what))
		}
	}
	for v := range sc.passwords {
		if strings.Contains(text, v) {
			add("a password")
		}
	}
	for v := range sc.opKeys {
		if strings.Contains(text, v) {
			add("an operator key")
		}
	}
	for v := range sc.regTokens {
		if strings.Contains(text, v) {
			add("a registration token")
		}
	}
	for v := range sc.inviteCodes {
		if strings.Contains(text, v) || strings.Contains(text, template.HTMLEscapeString(v)) {
			add("an invite code posted to sign-up")
		}
	}
	if method != http.MethodPost || path != "/api/oauth/token" {
		for v := range sc.idHints {
			if strings.Contains(text, v) {
				add("an ID token sent as id_token_hint")
			}
		}
	}
	for v := range sc.credValues {
		if strings.Contains(text, v) || strings.Contains(text, template.HTMLEscapeString(v)) {
			add("a credential value")
		}
	}
	sc.sealedIdx.sync(sc.sealed)
	if sc.sealedIdx.containsAny(text, 16) {
		add("a sealed operator key")
	}
	sc.sessionIdx.sync(sc.sessionIDs)
	if sc.sessionIdx.containsAny(text, 0) {
		add("a session id")
	}
	sc.ssoIdx.sync(sc.ssoValues)
	if sc.ssoIdx.containsAny(text, 0) {
		add("a sign-in cookie")
	}
	sc.authzIdx.sync(sc.authzValues)
	if sc.authzIdx.containsAny(text, 0) {
		add("an app sign-in request cookie")
	}
	for _, wh := range textHashes {
		if sc.codeHashes[wh] {
			add("an app sign-in code outside the redirect to its app")
		}
	}
	codesHere := map[string]bool{}
	for _, wh := range locHashes {
		if sc.codeHashes[wh] {
			codesHere[wh] = true
		}
	}
	for ch := range codesHere {
		sc.codeSeen[ch]++
		if method != http.MethodGet || (path != "/oauth/continue" && path != "/oauth/authorize") || sc.codeSeen[ch] > 1 {
			add("an app sign-in code outside the one redirect that issued it")
		}
	}
	for _, th := range headerApp {
		if sc.appTokens[th] {
			add("an app token in a header")
		}
	}
	// A grace replay shows again the pair an earlier answer issued.
	replay := false
	for _, th := range bodyApp {
		replay = replay || sc.graceNext[th]
	}
	for _, th := range bodyApp {
		if !sc.appTokens[th] {
			continue
		}
		sc.appSeen[th]++
		if method != http.MethodPost || path != "/api/oauth/token" || (sc.appSeen[th] > 1 && !replay) {
			add("an app token outside the one token answer that issued it")
		}
	}
	if privateJWK.MatchString(text) {
		add("a private signing key")
	}
	if !ipShownPath.MatchString(path) && !(openRoute.MatchString(path) && status == http.StatusFound && len(body) == 0) && !strings.HasPrefix(path, "/api/") {
		shown := techDetails.ReplaceAllString(text, "")
		for ip := range sc.serverIPs {
			// A loopback address names the machine itself, never a server:
			// tests pin installs to it, and the installer mentions it.
			if a := net.ParseIP(ip); a != nil && a.IsLoopback() {
				continue
			}
			// sslip.io names may write the address with dashes.
			if strings.Contains(shown, ip) || strings.Contains(shown, strings.ReplaceAll(ip, ".", "-")) {
				add("a server's IP")
			}
		}
	}
	invitesHere, appSecretsHere := map[string]bool{}, map[string]bool{}
	for _, wh := range windowHashes {
		if sc.appSecret[wh] {
			appSecretsHere[wh] = true
			continue
		}
		if kind, ok := sc.tokenHashes[wh]; ok {
			add(kind)
		}
		if sc.inviteHash[wh] {
			invitesHere[wh] = true
		}
	}
	for ih := range invitesHere {
		sc.inviteSeen[ih]++
		if method != http.MethodPost || (path != "/admin/invites" && path != "/team/invites") || sc.inviteSeen[ih] > 1 {
			add("an invite token outside the one page that made it")
		}
	}
	for h := range appSecretsHere {
		sc.appSecSeen[h]++
		if method != http.MethodPut || path != "/api/door/app-client" || sc.appSecSeen[h] > 1 {
			add("an app's sign-in client secret outside the one answer that made it")
		}
	}
	for _, k := range uniq(clientKeyInPage.FindAllString(text, -1)) {
		sc.clientSeen[k]++
		if method != http.MethodPost || !keyCreatePath.MatchString(path) || sc.clientSeen[k] > 1 {
			add("a client key outside the one page that created it")
		}
	}
}

func uniq(in []string) []string {
	m := map[string]bool{}
	var out []string
	for _, s := range in {
		if !m[s] {
			m[s] = true
			out = append(out, s)
		}
	}
	return out
}

func (sc *scanner) report() []string {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	out := append([]string(nil), sc.problems...)
	sort.Strings(out)
	return out
}

func (sc *scanner) checked() int {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	return sc.responses
}

// The scanner itself catches each kind of secret, so a quiet run means
// something. It uses its own scanner, not the one the run reports from.
func TestResponseScannerCatchesEachSecret(t *testing.T) {
	sc := newScanner()
	sessionID, _ := randomToken()
	setupTok, _ := randomToken()
	inviteTok, _ := randomToken()
	teamTok, _ := randomToken()
	sc.passwords["a generated test password"] = true
	sc.credValues["sk-ant-scanner-self-test"] = true
	sc.opKeys[gwKeyA] = true
	regTok, _ := randomToken()
	sc.tokenHashes[hashToken(regTok)] = "a registration token"
	sc.sessionIDs[sessionID] = true
	ssoValue, _ := randomToken()
	ssoHashed, _ := randomToken()
	sc.ssoValues[ssoValue] = true
	sc.tokenHashes[hashToken(ssoHashed)] = "a sign-in cookie"
	sc.tokenHashes[hashToken(setupTok)] = "the setup token"
	clientSecret, _ := randomToken()
	sc.tokenHashes[hashToken(clientSecret)] = "a sign-in client secret"
	appSecret, _ := randomToken()
	sc.tokenHashes[hashToken(appSecret)] = "a sign-in client secret"
	sc.appSecret[hashToken(appSecret)] = true
	resetTok, _ := randomToken()
	sc.tokenHashes[hashToken(resetTok)] = "a password reset token"
	sc.inviteHash[hashToken(inviteTok)] = true
	sc.inviteHash[hashToken(teamTok)] = true
	signUpCode, _ := randomToken()
	sc.inviteCodes[signUpCode] = true
	idHint := "eyJhbGciOiJFUzI1NiJ9.eyJzdWIiOiIxIn0.c2Nhbm5lci1zZWxmLXRlc3Q"
	sc.idHints[idHint] = true
	sealed := []byte("sealed-bytes-for-the-scanner-self-test")
	sc.sealed[base64.StdEncoding.EncodeToString(sealed)] = true
	clientKey := "hy_CLIENTKEY" + strings.Repeat("z", 20)
	sc.serverIPs["203.0.113.99"] = true
	stack := "/installs/0123456789abcdef0123456789abcdef"

	cases := []struct {
		name, method, path, body string
		want                     int
	}{
		{"password", "GET", "/", "<p>a generated test password</p>", 1},
		{"operator key", "GET", "/", gwKeyA, 1},
		{"sealed", "GET", "/", base64.StdEncoding.EncodeToString(sealed), 1},
		{"session", "GET", "/", "x" + sessionID + "x", 1},
		{"sign-in cookie", "GET", "/oauth/continue", "x" + ssoValue + "x", 1},
		{"sign-in cookie by hash", "GET", "/oauth/authorize", "<code>" + ssoHashed + "</code>", 1},
		{"setup token", "GET", "/setup", "<code>" + setupTok + "</code>", 1},
		{"invite on its own page", "POST", "/admin/invites", "/invite/" + inviteTok + "<", 0},
		{"invite again", "GET", "/invite/x", `action="/invite/` + inviteTok + `"`, 1},
		{"client key on create", "POST", "/installs/0123456789abcdef0123456789abcdef/keys", clientKey, 0},
		{"client key again", "GET", "/installs/0123456789abcdef0123456789abcdef/keys", clientKey, 1},
		{"registration token", "GET", "/servers/0123456789abcdef0123456789abcdef", "TOKEN='" + regTok + "'", 1},
		{"clean", "GET", "/", "<p>nothing to see</p>", 0},
		{"client secret", "POST", "/api/oauth/token", `{"secret":"` + clientSecret + `"}`, 1},
		{"app client secret in its answer", "PUT", "/api/door/app-client", `{"client_secret":"` + appSecret + `"}`, 0},
		{"app client secret again", "PUT", "/api/door/app-client", `{"client_secret":"` + appSecret + `"}`, 1},
		{"app client secret elsewhere", "GET", "/api/door/members", `{"x":"` + appSecret + `"}`, 1},
		{"password reset token on its form", "GET", "/password/reset", `<form action="/password/reset/` + resetTok + `">`, 1},
		{"password reset token after the request", "POST", "/password/forgot", "<p>" + resetTok + "</p>", 1},
		{"private JWK", "GET", "/api/oauth/jwks", `{"keys":[{"kty":"EC","d": "` + strings.Repeat("A", 43) + `"}]}`, 1},
		{"credential value", "GET", "/credentials", "<td>sk-ant-scanner-self-test</td>", 1},
		{"credential last 4", "GET", "/credentials", "<td>ends in test</td>", 0},
		{"team invite on its own page", "POST", "/team/invites", "/invite/" + teamTok + "<", 0},
		{"invite code posted to sign-up", "POST", "/signup", `<input name="invite" value="` + signUpCode + `">`, 1},
		{"ID token hint on the sign-out page", "GET", "/oauth/logout", `<a href="/x?h=` + idHint + `">`, 1},
		{"ID token hint in the token answer", "POST", "/api/oauth/token", `{"id_token":"` + idHint + `"}`, 0},
		{"server IP on the overview", "GET", stack, "<dd>yard.203.0.113.99.sslip.io</dd>", 1},
		{"server IP in technical details", "GET", stack, `<details class="tech"><code>203.0.113.99</code></details>`, 0},
		{"server IP in a DNS record", "GET", stack + "/edit", `<td>A</td><td><code>*.apps.example.com</code></td><td><code>203.0.113.99</code></td>`, 1},
		{"server IP in a DNS record for anyone", "POST", stack + "/apps/0123456789abcdef0123456789abcdef/domains", `<section class="card"><h2>Point app.example.com at this workspace</h2><code>203.0.113.99</code></section>`, 1},
		{"server IP in an app's domains list", "GET", stack + "/apps/0123456789abcdef0123456789abcdef/domains", `<a href="https://chat.203.0.113.99.sslip.io">`, 1},
		{"server IP in the MCP address", "GET", stack + "/keys", "https://yard.203.0.113.99.sslip.io/mcp", 0},
		{"server IP on an order", "GET", "/servers/0123456789abcdef0123456789abcdef", "203.0.113.99", 1},
		{"server IP with dashes", "GET", stack + "/apps", `<a href="https://chat.203-0-113-99.sslip.io">`, 1},
		{"server IP in an app listing", "GET", stack + "/apps", `<a href="https://chat.203.0.113.99.sslip.io">`, 1},
		{"server IP on an app's page", "GET", stack + "/apps/0123456789abcdef0123456789abcdef", "https://chat.203.0.113.99.sslip.io", 1},
	}
	for _, tc := range cases {
		before := len(sc.problems)
		sc.check(tc.method, tc.path, http.StatusOK, http.Header{}, []byte(tc.body))
		if got := len(sc.problems) - before; got != tc.want {
			t.Errorf("%s: %d findings, want %d", tc.name, got, tc.want)
		}
	}
	// A header counts too, except the session cookie.
	before := len(sc.problems)
	sc.check("GET", "/", http.StatusOK, http.Header{"Location": {"/x?k=" + gwKeyA}}, nil)
	sc.check("GET", "/", http.StatusOK, http.Header{"Set-Cookie": {sessionCookie + "=" + sessionID, ssoCookie + "=" + ssoValue}}, nil)
	sc.check("GET", "/password/reset/x", http.StatusSeeOther, http.Header{"Location": {"/password/reset?t=" + resetTok}}, nil)
	if got := len(sc.problems) - before; got != 2 {
		t.Errorf("headers: %d findings, want 2", got)
	}
	for _, p := range sc.problems {
		for _, secret := range []string{sessionID, ssoValue, ssoHashed, setupTok, inviteTok, gwKeyA, clientKey, regTok, clientSecret, signUpCode, idHint, resetTok} {
			if strings.Contains(p, secret) {
				t.Fatal("a finding names the secret")
			}
		}
	}
	// App sign-in codes: only in the Location of the one response that
	// issued them. Request cookies: never outside the cookie.
	code, _ := randomToken()
	other, _ := randomToken()
	authz, _ := randomToken()
	authzHashed, _ := randomToken()
	sc.codeHashes[hashToken(code)] = true
	sc.codeHashes[hashToken(other)] = true
	sc.authzValues[authz] = true
	sc.tokenHashes[hashToken(authzHashed)] = "an app sign-in request cookie"
	back := "https://hatch.example.test/cb?code="
	for _, tc := range []struct {
		name, method, path string
		h                  http.Header
		body               string
		want               int
	}{
		{"code in its redirect", "GET", "/oauth/continue", http.Header{"Location": {back + code + "&state=x"}}, "", 0},
		{"code in a second redirect", "GET", "/oauth/continue", http.Header{"Location": {back + code}}, "", 1},
		{"code in a page", "GET", "/oauth/continue", nil, "<p>" + other + "</p>", 1},
		{"code in a redirect elsewhere", "GET", "/signin", http.Header{"Location": {"/x?code=" + other}}, "", 1},
		{"code in another header", "GET", "/oauth/authorize", http.Header{"X-Debug": {other}}, "", 1},
		{"request cookie in a page", "GET", "/signin", nil, "<input value=\"" + authz + "\">", 1},
		{"request cookie as its cookie", "GET", "/oauth/authorize", http.Header{"Set-Cookie": {authzCookie + "=" + authz}}, "", 0},
		{"request cookie by hash", "GET", "/oauth/continue", nil, "<code>" + authzHashed + "</code>", 1},
	} {
		before := len(sc.problems)
		sc.check(tc.method, tc.path, http.StatusSeeOther, tc.h, []byte(tc.body))
		if got := len(sc.problems) - before; got != tc.want {
			t.Errorf("%s: %d findings, want %d", tc.name, got, tc.want)
		}
	}
	for _, p := range sc.problems {
		for _, secret := range []string{code, other, authz, authzHashed} {
			if strings.Contains(p, secret) {
				t.Fatal("a finding names the secret")
			}
		}
	}
	// App tokens: only in the body of the one token answer that issued
	// them.
	access, refresh := newToken(accessPrefix), newToken(refreshPrefix)
	sc.appTokens[hashToken(access)] = true
	sc.appTokens[hashToken(refresh)] = true
	unknown := newToken(accessPrefix)
	issuedBody := `{"access_token":"` + access + `","refresh_token":"` + refresh + `"}`
	// A pair a grace window may give again.
	gAccess, gRefresh := newToken(accessPrefix), newToken(refreshPrefix)
	sc.appTokens[hashToken(gAccess)] = true
	sc.appTokens[hashToken(gRefresh)] = true
	sc.graceNext[hashToken(gRefresh)] = true
	graceBody := `{"access_token":"` + gAccess + `","refresh_token":"` + gRefresh + `"}`
	for _, tc := range []struct {
		name, method, path string
		h                  http.Header
		body               string
		want               int
	}{
		{"tokens in their answer", "POST", "/api/oauth/token", nil, issuedBody, 0},
		{"tokens in a second answer", "POST", "/api/oauth/token", nil, issuedBody, 1},
		{"a grace pair in its answer", "POST", "/api/oauth/token", nil, graceBody, 0},
		{"a grace pair replayed", "POST", "/api/oauth/token", nil, graceBody, 0},
		{"a grace pair on a page", "GET", "/account", nil, graceBody, 1},
		{"a grace pair's access token alone again", "POST", "/api/oauth/token", nil, `{"access_token":"` + gAccess + `"}`, 1},
		{"a token on a page", "GET", "/account", nil, "<p>" + newTokenFor(t, sc, accessPrefix) + "</p>", 1},
		{"a token in a header", "POST", "/api/oauth/token", http.Header{"X-Debug": {newTokenFor(t, sc, refreshPrefix)}}, "", 1},
		{"a token in a redirect", "GET", "/oauth/continue", http.Header{"Location": {"/x?t=" + newTokenFor(t, sc, accessPrefix)}}, "", 1},
		{"a token-shaped value never issued", "GET", "/", nil, unknown, 0},
	} {
		before := len(sc.problems)
		sc.check(tc.method, tc.path, http.StatusOK, tc.h, []byte(tc.body))
		if got := len(sc.problems) - before; got != tc.want {
			t.Errorf("%s: %d findings, want %d", tc.name, got, tc.want)
		}
	}
	for _, p := range sc.problems {
		if strings.Contains(p, access) || strings.Contains(p, refresh) {
			t.Fatal("a finding names the token")
		}
	}
	if responseHook == nil {
		t.Fatal("the scanner is not installed on the console's handler")
	}
}

// A stack with no domain of its own: its address and its apps' addresses
// are sslip.io names made from the server's IP. The scanner learns that IP
// from the install's address, and no listing may show it. An app with a
// real domain shows that domain; an app reached only through the IP name
// is linked to its own page and opened through the console's route.
func TestListingsOnIPStackShowNoIP(t *testing.T) {
	const ip = "203.0.113.7"
	e := newInstallEnv(t)
	g := stackFixture(t, gwKeyA, gwInstallID, "alpha", e.clock.Now())
	ipOnly := strings.Repeat("3", 32)
	g.apps = append(g.apps, gateway.App{ID: ipOnly, Name: "alpha-chat", Recipe: "uptime-kuma", RecipeVersion: "1.23", State: "running",
		Hosts: []string{"chat." + ip + ".sslip.io"}, UpdatedAt: e.clock.Now()})
	// The fake's MCP endpoint guards against DNS rebinding: it answers a
	// request for the stack's name as if it came for 127.0.0.1.
	tools := g.mcp
	g.mcp = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Host = "127.0.0.1"
		tools.ServeHTTP(w, r)
	})
	acct := e.addAccount("ipstack@example.test", "a long test password", false)
	id := strings.Repeat("9", 32)
	domainInstallAt(t, e, acct, id, "yard."+ip+".sslip.io", g, gwKeyA)
	b := e.browser("192.0.2.154")
	b.mustSignIn("ipstack@example.test", "a long test password")
	e.clock.Advance(time.Second)

	stack := "/installs/" + id
	withDomain := stack + "/apps/" + strings.Repeat("1", 32)
	open := stack + "/apps/" + ipOnly + "/open"
	pages := map[string][]string{
		"/workspaces":                          {"2 running, 0 setting up, 1 needs your input", "alpha-wiki on Domain box needs your input to finish its setup."},
		"/apps":                                nil,
		"/marketplace":                         nil,
		stack:                                  nil,
		stack + "/apps":                        {`href="https://alpha-status.example.org"`, `href="` + open + `" rel="noreferrer"`},
		withDomain:                             {`href="https://alpha-status.example.org"`},
		stack + "/apps/" + ipOnly:              {`<a class="btn btn-arrow" href="` + open + `" rel="noreferrer">Open `},
		stack + "/apps?view=fit":               nil,
		stack + "/apps/" + ipOnly + "/domains": {`<a href="` + open + `" rel="noreferrer">Open</a>`, "It has no name of its own yet."},
		withDomain + "/domains":                {"alpha-status.example.org"},
		stack + "/market":                      nil,
		stack + "/calls":                       nil,
		stack + "/scans":                       nil,
	}
	for p, wants := range pages {
		rec := b.do("GET", p, nil)
		body := rec.Body.String()
		if rec.Code != http.StatusOK {
			t.Errorf("%s: status %d", p, rec.Code)
		}
		if strings.Contains(body, ip) || strings.Contains(body, strings.ReplaceAll(ip, ".", "-")) || strings.Contains(body, "sslip.io") {
			t.Errorf("%s shows the server's IP", p)
		}
		for _, w := range wants {
			if !strings.Contains(body, w) {
				t.Errorf("%s lacks %q", p, w)
			}
		}
	}

	// Search finds the apps on the stack, from what the overview read
	// above, and links each to its own page: no address, so no IP.
	// The stack itself, found by name, says only that it is a workspace.
	for q, wants := range map[string][]string{
		"alpha":      {`href="` + stack + `/apps/` + ipOnly + `"`, "alpha-chat", `href="` + withDomain + `"`},
		"domain box": {`<a class="stack-item" href="` + stack + `">`, "Workspace"},
	} {
		rec := b.do("GET", "/search?q="+url.QueryEscape(q), nil)
		body := rec.Body.String()
		if rec.Code != http.StatusOK {
			t.Errorf("search %q: status %d", q, rec.Code)
		}
		if strings.Contains(body, ip) || strings.Contains(body, strings.ReplaceAll(ip, ".", "-")) || strings.Contains(body, "sslip.io") {
			t.Errorf("search %q shows the server's IP", q)
		}
		for _, w := range wants {
			if !strings.Contains(body, w) {
				t.Errorf("search %q lacks %q", q, w)
			}
		}
	}

	// The Open route reaches the app, with its address only in the header.
	rec := b.do("GET", open, nil)
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "https://chat."+ip+".sslip.io" || rec.Body.Len() != 0 {
		t.Errorf("open: %d %q, %d bytes of body", rec.Code, rec.Header().Get("Location"), rec.Body.Len())
	}
	// It prefers a real domain.
	rec = b.do("GET", withDomain+"/open", nil)
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "https://alpha-status.example.org" {
		t.Errorf("open with a domain: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	// An app still private until its setup is done has nothing to open.
	if rec := b.do("GET", stack+"/apps/"+strings.Repeat("2", 32)+"/open", nil); rec.Code != http.StatusNotFound {
		t.Errorf("open before setup: %d", rec.Code)
	}

	// A developer and a contributor of the team, on the team's workspace:
	// an app's domains page names no address made from the IP.
	for i, m := range []struct{ role, days string }{{"developer", ""}, {"contributor", "30"}} {
		mb, _ := joinTeam(t, b, m.role+"@example.test", m.role, m.days, fmt.Sprintf("192.0.2.%d", 170+i))
		mid := id
		mopen := "/installs/" + mid + "/apps/" + ipOnly + "/open"
		for p, wants := range map[string][]string{
			"/installs/" + mid + "/apps/" + ipOnly + "/domains":                  {`<a href="` + mopen + `" rel="noreferrer">Open</a>`, "It has no name of its own yet."},
			"/installs/" + mid + "/apps/" + strings.Repeat("1", 32) + "/domains": {"alpha-status.example.org"},
		} {
			rec := mb.do("GET", p, nil)
			body := rec.Body.String()
			if rec.Code != http.StatusOK {
				t.Errorf("a %s's %s: status %d", m.role, p, rec.Code)
			}
			if strings.Contains(body, ip) || strings.Contains(body, strings.ReplaceAll(ip, ".", "-")) || strings.Contains(body, "sslip.io") {
				t.Errorf("a %s's %s shows the server's IP", m.role, p)
			}
			for _, w := range wants {
				if !strings.Contains(body, w) {
					t.Errorf("a %s's %s lacks %q", m.role, p, w)
				}
			}
		}
	}

	theScanner.mu.Lock()
	learned := theScanner.serverIPs[ip]
	theScanner.mu.Unlock()
	if !learned {
		t.Error("the scanner did not learn the IP in the stack's address")
	}
}

// On a workspace with no domain of its own the MCP address is an sslip.io
// name that holds the server's IP, so Connect your AI shows it to nobody,
// team admins included: everyone reads one calm line instead, with no
// instructions. Only team admins make keys, and a new key's page shows the
// calm line too. On a workspace with its own domain every member sees the
// address.
func TestConnectYourAIAddressOnlyForTeamAdmins(t *testing.T) {
	const ip = "203.0.113.8"
	e := newInstallEnv(t)
	g := stackFixture(t, gwKeyA, gwInstallID, "beta", e.clock.Now())
	e.addAccount("lead@example.test", "a long test password", false)
	admin := e.browser("192.0.2.160")
	admin.mustSignIn("lead@example.test", "a long test password")
	dev, _ := joinTeam(t, admin, "dev@example.test", "developer", "", "192.0.2.161")
	con, _ := joinTeam(t, admin, "con@example.test", "contributor", "30", "192.0.2.162")
	adminAcct, err := e.store.AccountByEmail("lead@example.test")
	if err != nil {
		t.Fatal(err)
	}
	// One workspace, the team's: every member opens the same one.
	team := strings.Repeat("6", 32)
	ids := map[string]string{"admin": team, "dev": team, "con": team}
	domainInstallAt(t, e, adminAcct.ID, team, "yard."+ip+".sslip.io", g, gwKeyA)

	const ask = "The MCP address is being set up. It will appear here shortly."
	showsIP := func(body string) bool {
		return strings.Contains(body, ip) || strings.Contains(body, strings.ReplaceAll(ip, ".", "-")) || strings.Contains(body, "sslip.io")
	}
	for _, m := range []struct {
		who string
		b   *browser
		id  string
	}{{"developer", dev, ids["dev"]}, {"contributor", con, ids["con"]}} {
		who, b, keys := m.who, m.b, "/installs/"+m.id+"/keys"
		rec := b.do("GET", keys, nil)
		body := rec.Body.String()
		if rec.Code != http.StatusOK || showsIP(body) || strings.Contains(body, "/mcp") || !strings.Contains(body, ask) || strings.Contains(body, "Add your own domain") ||
			strings.Contains(body, "Admin: ") ||
			!strings.Contains(body, "Only a team admin can make or revoke keys.") {
			t.Errorf("a %s's Connect your AI: %d, shows the address or lacks the ask:\n%s", who, rec.Code, body)
		}
		// Only team admins make keys.
		rec = b.do("POST", keys, url.Values{"csrf": {b.csrf(keys)}, "name": {"laptop-" + who}, "grant": {gateway.ScansReportGrant}})
		if body = rec.Body.String(); rec.Code != http.StatusForbidden || showsIP(body) || strings.Contains(body, "/mcp") {
			t.Errorf("a %s's new key: %d, made or shows the address:\n%s", who, rec.Code, body)
		}
	}
	if len(g.keyReqs) != 0 {
		t.Fatalf("a developer or contributor made a key: %v", g.keyReqs)
	}

	body := admin.do("GET", "/installs/"+ids["admin"]+"/keys", nil).Body.String()
	if showsIP(body) || strings.Contains(body, "/mcp") || strings.Contains(body, "Add your own domain") || !strings.Contains(body, ask) {
		t.Errorf("a team admin's Connect your AI shows the address or lacks the calm line:\n%s", body)
	}
	tk := "/installs/" + ids["admin"] + "/keys"
	rec := admin.do("POST", tk, url.Values{"csrf": {admin.csrf(tk)}, "name": {"laptop-admin"}, "grant": {gateway.ScansReportGrant}})
	if body = rec.Body.String(); rec.Code != http.StatusOK || !strings.Contains(body, "Your new key") || showsIP(body) || strings.Contains(body, "/mcp") ||
		strings.Contains(body, "claude mcp add") || !strings.Contains(body, ask) {
		t.Errorf("a team admin's new key on an IP-based workspace: %d, shows the address or lacks the calm line:\n%s", rec.Code, body)
	}

	// A workspace with its own domain: a developer sees the address.
	dev2, dev2ID := joinTeam(t, admin, "dev2@example.test", "developer", "", "192.0.2.163")
	named := strings.Repeat("5", 32)
	g2 := stackFixture(t, gwKeyA, "b0000000000000000000000000000002", "gamma", e.clock.Now())
	domainInstallAt(t, e, dev2ID, named, "yard.example.com", g2, gwKeyA)
	keys := "/installs/" + named + "/keys"
	body = dev2.do("GET", keys, nil).Body.String()
	if !strings.Contains(body, "http://yard.example.com:") || !strings.Contains(body, "/mcp</pre>") || strings.Contains(body, ask) {
		t.Errorf("a developer's Connect your AI on a workspace with a domain lacks the address:\n%s", body)
	}
	body = admin.do("POST", keys, url.Values{"csrf": {admin.csrf(keys)}, "name": {"laptop-named"}, "grant": {gateway.ScansReportGrant}}).Body.String()
	if !strings.Contains(body, "Your new key") || !strings.Contains(body, "http://yard.example.com:") || strings.Contains(body, ask) {
		t.Errorf("a team admin's new key on a workspace with a domain lacks the address:\n%s", body)
	}
}

// newTokenFor is a new app token with prefix that sc knows as issued.
func newTokenFor(t *testing.T, sc *scanner, prefix string) string {
	t.Helper()
	tok := newToken(prefix)
	sc.appTokens[hashToken(tok)] = true
	return tok
}
