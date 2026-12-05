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
//   - registration tokens: every token sent to /api/register, and by hash
//     every token_hash in the orders table, so a token is caught even if it
//     only ever travelled in a droplet's user data
//   - session ids: every session cookie sent or set
//   - the setup token and session ids again by hash: every 43-character
//     token-shaped run in a body is hashed and compared with the stored
//     hashes, so a token is caught even if no test ever posts it
//   - invite tokens the same way: allowed in exactly one response, the one
//     that made the invite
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
	inviteSeen  map[string]int // invite hash -> responses showing the token
	clientSeen  map[string]int // client key -> responses showing it
	serverIPs   map[string]bool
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
		sealed:      map[string]bool{},
		tokenHashes: map[string]string{},
		inviteHash:  map[string]bool{},
		inviteSeen:  map[string]int{},
		clientSeen:  map[string]int{},
		serverIPs:   map[string]bool{},
	}
}

// ipShownPath are the pages that may show a server's IP: the stack's
// settings (and saving its base domain), whose DNS
// records cannot be made without it, and Connect your AI (an sslip.io MCP
// address holds the IP, and the page says so). No listing is among them.
var ipShownPath = regexp.MustCompile(`^/installs/[0-9a-f]{32}/(edit|domain|keys)$`)

// domainsPath is an app's domains page. It names no address made from the
// IP, except, for a team admin only, the A record's value in the records a
// new domain needs: adminRecord is that card, and it says it is for team
// admins.
var (
	domainsPath = regexp.MustCompile(`^/installs/[0-9a-f]{32}/apps/[0-9a-f]{32}/domains$`)
	adminRecord = regexp.MustCompile(`(?s)<section class="card">\s*<h2>Point [^<]* at this workspace</h2>.*?to team admins only, because the record cannot be made without it\..*?</section>`)
)

// openRoute is the redirect route to a platform tool or an app; its 302
// (empty body) carries the address in Location, and nothing else on it may.
var openRoute = regexp.MustCompile(`^/installs/[0-9a-f]{32}/(open/[a-z0-9-]+|apps/[0-9a-f]{32}/open)$`)

// embeddedIPv4 finds four numbers joined by dots or dashes inside a name.
var embeddedIPv4 = regexp.MustCompile(`(^|[.-])\d{1,3}([.-]\d{1,3}){3}([.-]|$)`)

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
				r.Body = io.NopCloser(bytes.NewReader(body))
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
	if c, err := r.Cookie(sessionCookie); err == nil && c.Value != "" {
		sc.sessionIDs[c.Value] = true
	}
}

func (sc *scanner) noteSetCookies(h http.Header) {
	resp := http.Response{Header: h}
	sc.mu.Lock()
	defer sc.mu.Unlock()
	for _, c := range resp.Cookies() {
		if c.Name == sessionCookie && c.Value != "" {
			sc.sessionIDs[c.Value] = true
		}
	}
}

// noteStore learns the hashes and sealed keys the console holds right now.
// A closed or broken store is skipped: the test that broke it is checking
// something else.
func (sc *scanner) noteStore(s *Server) {
	db := s.store.db
	var hashes []struct{ h, kind string }
	var invites []string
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
	if rows, err := db.Query(`SELECT token_hash FROM orders WHERE token_hash IS NOT NULL`); err == nil {
		for rows.Next() {
			var h string
			if rows.Scan(&h) == nil {
				hashes = append(hashes, struct{ h, kind string }{h, "a registration token"})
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
	// The overview's sealed read-only keys.
	for _, q := range []string{`SELECT sealed_key FROM overview_keys`, `SELECT sealed_op FROM overview_revokes`} {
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
	for _, b := range blobs {
		for _, enc := range []string{
			string(b),
			hex.EncodeToString(b),
			base64.StdEncoding.EncodeToString(b),
			base64.RawStdEncoding.EncodeToString(b),
			base64.URLEncoding.EncodeToString(b),
			base64.RawURLEncoding.EncodeToString(b),
		} {
			sc.sealed[enc] = true
		}
	}
}

var tokenRun = regexp.MustCompile(`[A-Za-z0-9_-]{43,}`)

// keyCreatePath is the one route whose response may show a new client key.
var keyCreatePath = regexp.MustCompile(`^/installs/[0-9a-f]{32}/keys$`)

// check scans one response. method and path name the request in findings.
func (sc *scanner) check(method, path string, status int, h http.Header, body []byte) {
	text := string(body)
	for name, vs := range h {
		if http.CanonicalHeaderKey(name) == "Set-Cookie" {
			continue // the session cookie itself is where a session id belongs
		}
		text += "\n" + strings.Join(vs, "\n")
	}
	where := method + " " + loggablePath(path)

	// Hash every token-shaped window before taking the lock.
	var windowHashes []string
	for _, run := range tokenRun.FindAllString(text, -1) {
		for i := 0; i+43 <= len(run); i++ {
			windowHashes = append(windowHashes, hashToken(run[i:i+43]))
		}
	}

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
	for v := range sc.credValues {
		if strings.Contains(text, v) || strings.Contains(text, template.HTMLEscapeString(v)) {
			add("a credential value")
		}
	}
	for v := range sc.sealed {
		if len(v) >= 16 && strings.Contains(text, v) {
			add("a sealed operator key")
		}
	}
	for v := range sc.sessionIDs {
		if strings.Contains(text, v) {
			add("a session id")
		}
	}
	if !ipShownPath.MatchString(path) && !(openRoute.MatchString(path) && status == http.StatusFound && len(body) == 0) && !strings.HasPrefix(path, "/api/") {
		shown := techDetails.ReplaceAllString(text, "")
		if domainsPath.MatchString(path) {
			shown = adminRecord.ReplaceAllString(shown, "")
		}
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
	invitesHere := map[string]bool{}
	for _, wh := range windowHashes {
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
	sc.tokenHashes[hashToken(setupTok)] = "the setup token"
	sc.inviteHash[hashToken(inviteTok)] = true
	sc.inviteHash[hashToken(teamTok)] = true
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
		{"setup token", "GET", "/setup", "<code>" + setupTok + "</code>", 1},
		{"invite on its own page", "POST", "/admin/invites", "/invite/" + inviteTok + "<", 0},
		{"invite again", "GET", "/invite/x", `action="/invite/` + inviteTok + `"`, 1},
		{"client key on create", "POST", "/installs/0123456789abcdef0123456789abcdef/keys", clientKey, 0},
		{"client key again", "GET", "/installs/0123456789abcdef0123456789abcdef/keys", clientKey, 1},
		{"registration token", "GET", "/servers/0123456789abcdef0123456789abcdef", "TOKEN='" + regTok + "'", 1},
		{"clean", "GET", "/", "<p>nothing to see</p>", 0},
		{"credential value", "GET", "/credentials", "<td>sk-ant-scanner-self-test</td>", 1},
		{"credential last 4", "GET", "/credentials", "<td>ends in test</td>", 0},
		{"team invite on its own page", "POST", "/team/invites", "/invite/" + teamTok + "<", 0},
		{"server IP on the overview", "GET", stack, "<dd>yard.203.0.113.99.sslip.io</dd>", 1},
		{"server IP in technical details", "GET", stack, `<details class="tech"><code>203.0.113.99</code></details>`, 0},
		{"server IP in a team admin's DNS record", "POST", stack + "/apps/0123456789abcdef0123456789abcdef/domains", `<section class="card">
    <h2>Point app.example.com at this workspace</h2>
    <p>The A record's value is this workspace's address: it is shown here, to team admins only, because the record cannot be made without it.</p><code>203.0.113.99</code></section>`, 0},
		{"server IP in a DNS record for anyone else", "POST", stack + "/apps/0123456789abcdef0123456789abcdef/domains", `<section class="card"><h2>Point app.example.com at this workspace</h2><code>203.0.113.99</code></section>`, 1},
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
	sc.check("GET", "/", http.StatusOK, http.Header{"Set-Cookie": {sessionCookie + "=" + sessionID}}, nil)
	if got := len(sc.problems) - before; got != 1 {
		t.Errorf("headers: %d findings, want 1", got)
	}
	for _, p := range sc.problems {
		for _, secret := range []string{sessionID, setupTok, inviteTok, gwKeyA, clientKey, regTok} {
			if strings.Contains(p, secret) {
				t.Fatal("a finding names the secret")
			}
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
		"/":                                    {"2 running, 0 starting, 1 waiting for setup", "alpha-wiki on Domain box is waiting for its setup."},
		"/apps":                                nil,
		"/marketplace":                         nil,
		stack:                                  nil,
		stack + "/apps":                        {`href="https://alpha-status.example.org"`, `<a href="` + open + `" rel="noreferrer">Open</a>`},
		withDomain:                             {`href="https://alpha-status.example.org"`},
		stack + "/apps/" + ipOnly:              {`<a href="` + open + `" rel="noreferrer">Open</a>`, `href="` + open + `" rel="noreferrer">Sign in to`},
		stack + "/map":                         nil,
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
	// The stack itself, found by name, says it has no domain yet.
	for q, wants := range map[string][]string{
		"alpha":      {`href="` + stack + `/apps/` + ipOnly + `"`, "alpha-chat", `href="` + withDomain + `"`},
		"domain box": {`<a class="stack-item" href="` + stack + `">`, "No domain yet"},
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

	// A developer and a contributor, each with a workspace on the same
	// address: an app's domains page names no address made from the IP.
	for i, m := range []struct{ role, days string }{{"developer", ""}, {"contributor", "30"}} {
		mb, mID := joinTeam(t, b, m.role+"@example.test", m.role, m.days, fmt.Sprintf("192.0.2.%d", 170+i))
		mid := strings.Repeat(fmt.Sprint(4+i), 32)
		domainInstallAt(t, e, mID, mid, "yard."+ip+".sslip.io", g, gwKeyA)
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
// name that holds the server's IP, so Connect your AI shows it, with its
// note, only to a team admin whose access has not ended. A developer and a
// contributor, each on the IP-stack fixture, see neither the address nor
// the IP, on the page or after making a key, and are asked to get a team
// admin's help, never to hand over their key. On a workspace with its own
// domain every member sees the address.
func TestConnectYourAIAddressOnlyForTeamAdmins(t *testing.T) {
	const ip = "203.0.113.8"
	e := newInstallEnv(t)
	g := stackFixture(t, gwKeyA, gwInstallID, "beta", e.clock.Now())
	e.addAccount("lead@example.test", "a long test password", false)
	admin := e.browser("192.0.2.160")
	admin.mustSignIn("lead@example.test", "a long test password")
	dev, devID := joinTeam(t, admin, "dev@example.test", "developer", "", "192.0.2.161")
	con, conID := joinTeam(t, admin, "con@example.test", "contributor", "30", "192.0.2.162")
	adminAcct, err := e.store.AccountByEmail("lead@example.test")
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]string{"admin": strings.Repeat("6", 32), "dev": strings.Repeat("7", 32), "con": strings.Repeat("8", 32)}
	domainInstallAt(t, e, adminAcct.ID, ids["admin"], "yard."+ip+".sslip.io", g, gwKeyA)
	domainInstallAt(t, e, devID, ids["dev"], "yard."+ip+".sslip.io", g, gwKeyA)
	domainInstallAt(t, e, conID, ids["con"], "yard."+ip+".sslip.io", g, gwKeyA)

	const ask = "Only team admins see this workspace's AI address for now."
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
			strings.Contains(body, "send you the address") || !strings.Contains(body, "Ask a team admin to connect your AI with you. Keep your key to yourself.") {
			t.Errorf("a %s's Connect your AI: %d, shows the address or lacks the ask:\n%s", who, rec.Code, body)
		}
		rec = b.do("POST", keys, url.Values{"csrf": {b.csrf(keys)}, "name": {"laptop-" + who}, "grant": {gateway.ScansReportGrant}})
		body = rec.Body.String()
		if rec.Code != http.StatusOK || !strings.Contains(body, "Your new key") || showsIP(body) || strings.Contains(body, "/mcp") || !strings.Contains(body, ask) {
			t.Errorf("a %s's new key: %d, shows the address or lacks the ask:\n%s", who, rec.Code, body)
		}
		if strings.Contains(body, "give them the key") || strings.Contains(body, "send you the address") || !strings.Contains(body, "Ask a team admin to connect your AI with you. Keep your key to yourself.") {
			t.Errorf("a %s's new key page does not tell them to keep the key", who)
		}
	}

	body := admin.do("GET", "/installs/"+ids["admin"]+"/keys", nil).Body.String()
	if !strings.Contains(body, "yard."+ip+".sslip.io") || !strings.Contains(body, "Add your own domain") || strings.Contains(body, ask) {
		t.Errorf("a team admin's Connect your AI lacks the address or its note:\n%s", body)
	}

	// A workspace with its own domain: a developer sees the address.
	dev2, dev2ID := joinTeam(t, admin, "dev2@example.test", "developer", "", "192.0.2.163")
	named := strings.Repeat("5", 32)
	domainInstallAt(t, e, dev2ID, named, "yard.example.com", g, gwKeyA)
	keys := "/installs/" + named + "/keys"
	body = dev2.do("GET", keys, nil).Body.String()
	if !strings.Contains(body, "http://yard.example.com:") || !strings.Contains(body, "/mcp</pre>") || strings.Contains(body, ask) {
		t.Errorf("a developer's Connect your AI on a workspace with a domain lacks the address:\n%s", body)
	}
	body = dev2.do("POST", keys, url.Values{"csrf": {dev2.csrf(keys)}, "name": {"laptop-named"}, "grant": {gateway.ScansReportGrant}}).Body.String()
	if !strings.Contains(body, "Your new key") || !strings.Contains(body, "http://yard.example.com:") || strings.Contains(body, ask) {
		t.Errorf("a developer's new key on a workspace with a domain lacks the address:\n%s", body)
	}
}
