package livetest

// This file has no build tag: it is the part of the app sign-in helper
// (appsignin.go, SignInToApp) that needs no cluster, so plain go test ./...
// checks it (signinflow_test.go). It walks a "Sign in with Hatchyard" login
// the way a browser does at the HTTP level: one client with a cookie jar,
// every redirect followed by hand so each hop is recorded, the console's
// sign-in form filled in, and the end classified as signed in, refused or
// an error.
//
// Nothing here ever logs or returns a password, a code, a token or a
// cookie value: hops are recorded through redactURL, and the only page text
// kept is a page's title, heading and plain message.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"strings"
	"time"

	"golang.org/x/net/html"
)

// Person is a console account that signs in to an app. The password goes
// to the console's own sign-in form only, never to the app.
type Person struct {
	Email, Password string
}

// AppProbe says how to sign in to one app and how to tell, once signed in,
// which role the app gave the person.
type AppProbe struct {
	// Name is the app's name in reasons, such as "Gitea".
	Name string
	// LoginURL is where the app's "Sign in with Hatchyard" starts: the
	// address that sends the browser to the console's /oauth/authorize.
	LoginURL string
	// Landing reads the role from the app's own API, with c carrying the
	// session cookies the sign-in left and base the app's origin. It
	// returns "" with no error when the person is signed in but the app
	// shows no role. A nil Landing makes a successful sign-in report
	// signed-in with no role.
	Landing func(ctx context.Context, c *http.Client, base *url.URL) (role string, err error)
	// Refused, when set, looks at the page the sign-in ended on in the app
	// (its address, status and <title>) and returns why the app refused
	// the person, or "" when the page is not a refusal. The common
	// refusals (an error= on the app's address, a 401 or 403) are
	// recognised without it.
	Refused func(final *url.URL, status int, title string) string
}

// The outcomes of SignInResult.
const (
	OutcomeSignedIn = "signed-in"
	OutcomeRefused  = "refused"
	OutcomeError    = "error"
)

// SignInResult is how one sign-in ended.
type SignInResult struct {
	// Outcome is "signed-in", "refused" or "error". refused means the
	// console or the app ended the sign-in with a refusal; error means it
	// could not be finished for another reason (a wrong setup, an address
	// that does not answer, a role check that failed).
	Outcome string
	// Role is what the app's Landing check saw, when signed in.
	Role string
	// Hops are the requests made, in order, as "METHOD URL -> STATUS" (the
	// status is missing when the request failed). Query values that may be
	// secret (code, state, nonce, tokens, csrf and the like), any user
	// information and any fragment are replaced by [redacted].
	Hops []string
	// Reason says, in plain words, why the sign-in ended this way.
	Reason string
}

// flowConfig is SignInToApp's options.
type flowConfig struct {
	base    *http.Client
	maxHops int
	logf    func(format string, args ...any)
}

const (
	defaultMaxHops = 20
	// maxBody is the most of a response body read. Sign-in pages and the
	// role APIs are far smaller.
	maxBody = 1 << 20
	// maxText bounds any page or address text put into a reason.
	maxText = 240
)

const redacted = "[redacted]"

// secretWords mark a query parameter whose value is not shown: a parameter
// is secret when its name contains one of them.
var secretWords = []string{"code", "state", "nonce", "token", "secret", "password", "passwd",
	"csrf", "session", "key", "assertion", "ticket", "otp", "jwt", "credential", "auth"}

func secretParam(name string) bool {
	n := strings.ToLower(name)
	for _, w := range secretWords {
		if strings.Contains(n, w) {
			return true
		}
	}
	return false
}

// redactURL is u for a log: the values of secret query parameters, any user
// information and any fragment replaced by [redacted]. The value of another
// parameter that is itself an address with a query (redirect_uri, next) is
// redacted the same way.
func redactURL(u *url.URL) string {
	if u == nil {
		return ""
	}
	var b strings.Builder
	if u.Scheme != "" {
		b.WriteString(u.Scheme + ":")
	}
	if u.Host != "" || u.Scheme != "" {
		b.WriteString("//")
		if u.User != nil {
			b.WriteString(redacted + "@")
		}
		b.WriteString(u.Host)
	}
	b.WriteString(u.EscapedPath())
	if u.RawQuery != "" {
		b.WriteString("?" + redactQuery(u.RawQuery))
	}
	if u.Fragment != "" || u.RawFragment != "" {
		b.WriteString("#" + redacted)
	}
	return b.String()
}

func redactQuery(raw string) string {
	parts := strings.Split(raw, "&")
	for i, p := range parts {
		k, v, hasV := strings.Cut(p, "=")
		name, err := url.QueryUnescape(k)
		if err != nil {
			name = k
		}
		switch {
		case !hasV:
		case secretParam(name):
			parts[i] = k + "=" + redacted
		default:
			val, err := url.QueryUnescape(v)
			if err != nil || !strings.Contains(val, "?") && !strings.Contains(val, "#") {
				continue
			}
			if nested, err := url.Parse(val); err == nil {
				parts[i] = k + "=" + url.QueryEscape(redactURL(nested))
			} else {
				parts[i] = k + "=" + redacted
			}
		}
	}
	return strings.Join(parts, "&")
}

// origin is u's scheme and host (with port), lower case.
func origin(u *url.URL) string {
	return strings.ToLower(u.Scheme + "://" + u.Host)
}

// --- pages ---

// pageInfo is what is kept of an HTML page: its title, first heading, the
// text of its alert (role=alert), the text of its <main> (or <body>), and
// its forms. Input values are kept in forms only, never in the texts.
type pageInfo struct {
	Title, H1, Alert, Main string
	Forms                  []htmlForm
}

// htmlForm is one <form>: its action resolved against the page's address.
type htmlForm struct {
	Action *url.URL
	Method string // upper case; GET when the form gives none
	Fields []formField
}

type formField struct {
	Name, Type, Value, Autocomplete string
}

// parsePage reads body as HTML; base resolves form actions. A body that is
// not HTML gives an empty page.
func parsePage(body []byte, base *url.URL) pageInfo {
	var p pageInfo
	doc, err := html.Parse(bytes.NewReader(body))
	if err != nil {
		return p
	}
	var main, bodyEl *html.Node
	var walk func(n *html.Node, form *htmlForm)
	walk = func(n *html.Node, form *htmlForm) {
		if n.Type == html.ElementNode {
			switch n.Data {
			case "title":
				if p.Title == "" {
					p.Title = clip(nodeText(n))
				}
			case "h1":
				if p.H1 == "" {
					p.H1 = clip(nodeText(n))
				}
			case "main":
				if main == nil {
					main = n
				}
			case "body":
				bodyEl = n
			case "form":
				f := htmlForm{Method: strings.ToUpper(attr(n, "method")), Action: base}
				if f.Method == "" {
					f.Method = http.MethodGet
				}
				if a := attr(n, "action"); a != "" && base != nil {
					if u, err := base.Parse(a); err == nil {
						f.Action = u
					}
				}
				for c := n.FirstChild; c != nil; c = c.NextSibling {
					walk(c, &f)
				}
				p.Forms = append(p.Forms, f)
				return
			case "input", "textarea":
				if form != nil && attr(n, "name") != "" {
					typ := strings.ToLower(attr(n, "type"))
					if n.Data == "textarea" {
						typ = "textarea"
					}
					if typ == "" {
						typ = "text"
					}
					if (typ == "checkbox" || typ == "radio") && !hasAttr(n, "checked") {
						break
					}
					if typ == "submit" || typ == "button" || typ == "image" || typ == "reset" || typ == "file" {
						break
					}
					form.Fields = append(form.Fields, formField{Name: attr(n, "name"), Type: typ,
						Value: attr(n, "value"), Autocomplete: strings.ToLower(attr(n, "autocomplete"))})
				}
			}
			if p.Alert == "" && attr(n, "role") == "alert" {
				p.Alert = clip(nodeText(n))
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c, form)
		}
	}
	walk(doc, nil)
	switch {
	case main != nil:
		p.Main = clip(nodeText(main))
	case bodyEl != nil:
		p.Main = clip(nodeText(bodyEl))
	}
	return p
}

func attr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Namespace == "" && strings.EqualFold(a.Key, key) {
			return a.Val
		}
	}
	return ""
}

func hasAttr(n *html.Node, key string) bool {
	for _, a := range n.Attr {
		if a.Namespace == "" && strings.EqualFold(a.Key, key) {
			return true
		}
	}
	return false
}

// nodeText is the text under n with runs of white space made one space;
// scripts, styles and templates are skipped.
func nodeText(n *html.Node) string {
	var b strings.Builder
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode && (n.Data == "script" || n.Data == "style" || n.Data == "template") {
			return
		}
		if n.Type == html.TextNode {
			b.WriteString(n.Data)
			b.WriteByte(' ')
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	return strings.Join(strings.Fields(b.String()), " ")
}

// clip cuts s to maxText bytes, at a rune boundary, marking the cut.
func clip(s string) string {
	if len(s) <= maxText {
		return s
	}
	cut := maxText
	for cut > 0 && !utf8Start(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

func utf8Start(b byte) bool { return b&0xC0 != 0x80 }

// signInForm is the page's first form with a password field.
func (p pageInfo) signInForm() (htmlForm, bool) {
	for _, f := range p.Forms {
		for _, fl := range f.Fields {
			if fl.Type == "password" {
				return f, true
			}
		}
	}
	return htmlForm{}, false
}

// fill is the form's values with the person's email and password put in:
// the password in every password field, the email in the field a browser
// would fill with the username (type email, autocomplete username, or a
// name such as email or username). Hidden fields such as the CSRF token
// and next are kept.
func (f htmlForm) fill(p Person) (url.Values, error) {
	v := url.Values{}
	gotEmail, gotPassword := false, false
	for _, fl := range f.Fields {
		val := fl.Value
		switch {
		case fl.Type == "password":
			val, gotPassword = p.Password, true
		case !gotEmail && isUsernameField(fl):
			val, gotEmail = p.Email, true
		}
		v.Add(fl.Name, val)
	}
	if !gotPassword {
		return nil, errors.New("the sign-in form has no password field")
	}
	if !gotEmail {
		return nil, errors.New("the sign-in form has no email field")
	}
	return v, nil
}

func isUsernameField(fl formField) bool {
	if fl.Type == "email" || fl.Autocomplete == "username" || fl.Autocomplete == "email" {
		return true
	}
	if fl.Type != "text" {
		return false
	}
	switch strings.ToLower(fl.Name) {
	case "email", "username", "login", "user", "user_name":
		return true
	}
	return false
}

// --- walking ---

// walker makes a sign-in's requests and records each one as a hop.
type walker struct {
	c       *http.Client // a cookie jar and no redirect following
	maxHops int
	hops    []string
	urls    []*url.URL // the addresses asked, unredacted, for classifyEnd only
	logf    func(format string, args ...any)
}

// newWalker is a walker on a client of its own: base's transport and
// timeout (when base is set), a new cookie jar, and redirects left to the
// walker.
func newWalker(cfg flowConfig) (*walker, error) {
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, err
	}
	c := &http.Client{Jar: jar, Timeout: 30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if cfg.base != nil {
		c.Transport = cfg.base.Transport
		if cfg.base.Timeout > 0 {
			c.Timeout = cfg.base.Timeout
		}
	}
	n := cfg.maxHops
	if n <= 0 {
		n = defaultMaxHops
	}
	return &walker{c: c, maxHops: n, logf: cfg.logf}, nil
}

// followingClient is a client on the walker's jar and transport that
// follows redirects itself, for an app's Landing check.
func (w *walker) followingClient() *http.Client {
	return &http.Client{Jar: w.c.Jar, Transport: w.c.Transport, Timeout: w.c.Timeout}
}

var errTooManyHops = errors.New("too many redirects")

// response is one answer: its address, status, Location (resolved) and
// up to maxBody bytes of its body.
type response struct {
	URL      *url.URL
	Status   int
	Location *url.URL
	Body     []byte
}

// do makes one request and records it as a hop. form, when set, is posted
// as application/x-www-form-urlencoded with the browser's Origin and
// Referer headers.
func (w *walker) do(ctx context.Context, method string, u *url.URL, form url.Values, referer *url.URL) (*response, error) {
	if len(w.hops) >= w.maxHops {
		return nil, errTooManyHops
	}
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/json;q=0.9,*/*;q=0.8")
	req.Header.Set("User-Agent", "hatchyard-livetest-signin")
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", origin(u))
	}
	if referer != nil {
		req.Header.Set("Referer", referer.Scheme+"://"+referer.Host+referer.EscapedPath())
	}
	entry := method + " " + redactURL(u)
	w.urls = append(w.urls, u)
	resp, err := w.c.Do(req)
	if err != nil {
		w.record(entry + " -> failed")
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxBody))
	w.record(fmt.Sprintf("%s -> %d", entry, resp.StatusCode))
	if err != nil {
		return nil, err
	}
	out := &response{URL: u, Status: resp.StatusCode, Body: b}
	if loc := resp.Header.Get("Location"); loc != "" && isRedirect(resp.StatusCode) {
		l, err := u.Parse(loc)
		if err != nil {
			return nil, fmt.Errorf("%s answered with a Location that is not an address", redactURL(u))
		}
		out.Location = l
	}
	return out, nil
}

// visited is the addresses asked, in order.
func (w *walker) visited() []*url.URL { return w.urls }

func (w *walker) record(hop string) {
	w.hops = append(w.hops, hop)
	if w.logf != nil {
		w.logf("sign-in hop %d: %s", len(w.hops), hop)
	}
}

func isRedirect(status int) bool {
	switch status {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther,
		http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		return true
	}
	return false
}

// follow takes r's redirects with GET, the way a browser does after a
// sign-in form or a login link, until an answer that is not a redirect.
func (w *walker) follow(ctx context.Context, r *response) (*response, error) {
	for r.Location != nil {
		next, err := w.do(ctx, http.MethodGet, r.Location, nil, r.URL)
		if err != nil {
			return nil, err
		}
		r = next
	}
	return r, nil
}

// --- the flow ---

// runSignIn is SignInToApp: open the app's login address, follow it to the
// console, sign in there with the person's email and password (only on a
// page of the console's own origin), follow the console back to the app,
// classify the end, and when it is the app's own page run its Landing.
func runSignIn(ctx context.Context, cfg flowConfig, console *url.URL, p Person, app AppProbe) SignInResult {
	w, err := newWalker(cfg)
	if err != nil {
		return SignInResult{Outcome: OutcomeError, Reason: "could not make a cookie jar: " + err.Error()}
	}
	res := func(outcome, reason string) SignInResult {
		return SignInResult{Outcome: outcome, Hops: w.hops, Reason: reason}
	}
	name := app.Name
	if name == "" {
		name = "the app"
	}
	if console == nil || console.Scheme == "" || console.Host == "" {
		return res(OutcomeError, "the console's address is missing or not absolute")
	}
	login, err := url.Parse(app.LoginURL)
	if err != nil || login.Scheme == "" || login.Host == "" {
		return res(OutcomeError, name+"'s login address is not an absolute address")
	}
	if origin(login) == origin(console) {
		return res(OutcomeError, name+"'s login address is on the console's own origin")
	}
	stepErr := func(err error) SignInResult {
		if errors.Is(err, errTooManyHops) {
			return res(OutcomeError, fmt.Sprintf("the sign-in took more than %d requests; it is probably going round in a loop", w.maxHops))
		}
		return res(OutcomeError, "a request failed: "+redactErr(err))
	}

	r, err := w.do(ctx, http.MethodGet, login, nil, nil)
	if err != nil {
		return stepErr(err)
	}
	if r, err = w.follow(ctx, r); err != nil {
		return stepErr(err)
	}
	// The sign-in form is filled in once, and only on a page of the
	// console's own origin: a sign-in page shown again after the post is the
	// console's answer (a wrong password, say), which classifyEnd reads.
	submitted := false
	if origin(r.URL) == origin(console) && r.Status == http.StatusOK {
		if f, ok := parsePage(r.Body, r.URL).signInForm(); ok {
			if f.Method != http.MethodPost {
				return res(OutcomeError, "the console's sign-in form does not post; the helper will not put a password in an address")
			}
			if f.Action == nil || origin(f.Action) != origin(console) {
				return res(OutcomeError, "the console's sign-in form posts to another site; the password was not sent")
			}
			vals, err := f.fill(p)
			if err != nil {
				return res(OutcomeError, "the console's sign-in page could not be filled in: "+err.Error())
			}
			submitted = true
			if r, err = w.do(ctx, http.MethodPost, f.Action, vals, r.URL); err != nil {
				return stepErr(err)
			}
			if r, err = w.follow(ctx, r); err != nil {
				return stepErr(err)
			}
		}
	}

	outcome, reason, landing := classifyEnd(endState{
		Console: console, App: login, AppName: name, Final: r.URL, Status: r.Status,
		Page: parsePage(r.Body, r.URL), Submitted: submitted, Visited: w.visited(),
	}, app.Refused)
	if !landing {
		return res(outcome, reason)
	}
	if app.Landing == nil {
		return res(OutcomeSignedIn, "signed in; no role check was given")
	}
	base := &url.URL{Scheme: login.Scheme, Host: login.Host, Path: "/"}
	role, err := app.Landing(ctx, w.followingClient(), base)
	if err != nil {
		return res(OutcomeError, "the sign-in came back to "+name+", but its role check failed: "+redactErr(err))
	}
	out := res(OutcomeSignedIn, "signed in to "+name+" as "+roleWords(role))
	out.Role = role
	return out
}

func roleWords(role string) string {
	if role == "" {
		return "no role (the app shows none)"
	}
	return role
}

// redactErr is err's text with the address of any url.Error in it
// redacted.
func redactErr(err error) string {
	s := err.Error()
	var ue *url.Error
	if errors.As(err, &ue) && ue.URL != "" {
		if u, perr := url.Parse(ue.URL); perr == nil {
			s = strings.ReplaceAll(s, ue.URL, redactURL(u))
		} else {
			s = strings.ReplaceAll(s, ue.URL, redacted)
		}
	}
	return clip(s)
}

// --- classifying the end ---

// endState is where a sign-in stopped: the last answer, the page it showed
// and every address asked on the way.
type endState struct {
	Console, App *url.URL // the console's address, the app's login address
	AppName      string
	Final        *url.URL
	Status       int
	Page         pageInfo
	Submitted    bool // the console's sign-in form was posted
	Visited      []*url.URL
}

// oauthWord is an OAuth error code or other short value, safe to show.
var oauthWord = regexp.MustCompile(`^[A-Za-z0-9_.:\- ]{1,200}$`)

func shownValue(v string) string {
	if oauthWord.MatchString(v) {
		return v
	}
	return clip(strings.Join(strings.Fields(v), " "))
}

// classifyEnd reads where a sign-in stopped. It returns landing true when
// the sign-in came back to the app's own page with no sign of refusal, so
// the app's Landing check decides; otherwise the outcome and its reason.
// refused is the app's own refusal check (AppProbe.Refused), or nil.
func classifyEnd(e endState, refused func(final *url.URL, status int, title string) string) (outcome, reason string, landing bool) {
	consoleO, appO := origin(e.Console), origin(e.App)
	// An error= on the app's address after the browser was at the console:
	// the console sent an OAuth error to the app's callback (access_denied
	// at prompt=none, say), or the app ended its own sign-in with one.
	sawConsole := false
	for i, u := range e.Visited {
		o := origin(u)
		if o == consoleO {
			sawConsole = true
			continue
		}
		if !sawConsole || o != appO {
			continue
		}
		q := u.Query()
		if !q.Has("error") {
			continue
		}
		what := "error=" + shownValue(q.Get("error"))
		if d := q.Get("error_description"); d != "" {
			what += " (" + shownValue(d) + ")"
		}
		if i > 0 && origin(e.Visited[i-1]) == consoleO {
			return OutcomeRefused, fmt.Sprintf("the console sent the sign-in back to %s with %s, at %s", e.AppName, what, u.EscapedPath()), false
		}
		return OutcomeRefused, fmt.Sprintf("%s ended the sign-in with %s, at %s", e.AppName, what, u.EscapedPath()), false
	}
	if !sawConsole {
		return OutcomeError, fmt.Sprintf("%s never sent the browser to the console; it stopped at %s with %d%s",
			e.AppName, redactURL(e.Final), e.Status, titled(e.Page.Title)), false
	}
	switch origin(e.Final) {
	case consoleO:
		return classifyConsoleEnd(e)
	case appO:
	default:
		return OutcomeError, fmt.Sprintf("the sign-in ended at another site, %s, with %d", redactURL(e.Final), e.Status), false
	}
	if refused != nil {
		if why := refused(e.Final, e.Status, e.Page.Title); why != "" {
			return OutcomeRefused, why, false
		}
	}
	switch {
	case e.Status == http.StatusUnauthorized || e.Status == http.StatusForbidden:
		return OutcomeRefused, fmt.Sprintf("%s answered %d at %s%s", e.AppName, e.Status, e.Final.EscapedPath(), titled(e.Page.Title)), false
	case e.Status >= 400:
		return OutcomeError, fmt.Sprintf("%s answered %d at %s%s", e.AppName, e.Status, e.Final.EscapedPath(), titled(e.Page.Title)), false
	}
	return "", "", true
}

// classifyConsoleEnd reads a sign-in that stopped on a console page.
func classifyConsoleEnd(e endState) (string, string, bool) {
	pg := e.Page
	if _, ok := pg.signInForm(); ok {
		alert := pg.Alert
		if alert == "" {
			alert = "no message"
		}
		switch {
		case e.Status == http.StatusUnauthorized:
			return OutcomeRefused, "the console refused the sign-in: " + alert, false
		case e.Status == http.StatusTooManyRequests || e.Status == http.StatusServiceUnavailable:
			return OutcomeError, fmt.Sprintf("the console could not check the password (%d): %s", e.Status, alert), false
		case !e.Submitted:
			return OutcomeError, fmt.Sprintf("the console showed its sign-in page with %d; it was not filled in", e.Status), false
		}
		return OutcomeError, fmt.Sprintf("the console showed its sign-in page again (%d): %s", e.Status, alert), false
	}
	if e.Final.Path == "/billing/plans" {
		return OutcomeError, "the console sent the person to Choose a plan: their team has no plan yet, and a team admin goes there before any app", false
	}
	msg := consoleMessage(pg)
	if e.Status == http.StatusForbidden {
		return OutcomeRefused, "the console refused: " + msg, false
	}
	return OutcomeError, fmt.Sprintf("the sign-in stopped at the console's %s with %d: %s", e.Final.EscapedPath(), e.Status, msg), false
}

// consoleMessage is a console page's heading and message, for a reason.
func consoleMessage(pg pageInfo) string {
	body := strings.TrimSpace(strings.TrimPrefix(pg.Main, pg.H1))
	switch {
	case pg.H1 == "" && body == "":
		return "an empty page" + titled(pg.Title)
	case pg.H1 == "":
		return body
	case body == "":
		return pg.H1
	}
	return pg.H1 + ". " + body
}

func titled(title string) string {
	if title == "" {
		return ""
	}
	return fmt.Sprintf(" (page %q)", title)
}

// --- reading roles from the apps' answers ---

// The roles a Hatchyard ID token's groups claim carries, strongest first.
var hatchyardRoles = []string{"admin", "developer", "reader"}

// jenkinsRole is the strongest Hatchyard role among Jenkins's authorities
// (whoAmI's authorities list, which the oic-auth plugin fills from the
// groups claim), or "".
func jenkinsRole(authorities []string) string {
	for _, r := range hatchyardRoles {
		for _, a := range authorities {
			if strings.EqualFold(a, r) {
				return r
			}
		}
	}
	return ""
}

// giteaTeam is the part of Gitea's api.Team read here
// (modules/structs/org_team.go).
type giteaTeam struct {
	Name         string `json:"name"`
	Organization *struct {
		Name     string `json:"name"`
		UserName string `json:"username"`
	} `json:"organization"`
}

// giteaRole is the role Gitea gives: "admin" for a site admin, else
// "developer" for a member of org's developers team, "reader" for a member
// of its readers team, else "".
func giteaRole(isAdmin bool, teams []giteaTeam, org string) string {
	if isAdmin {
		return "admin"
	}
	got := map[string]bool{}
	for _, t := range teams {
		if t.Organization == nil {
			continue
		}
		o := t.Organization.Name
		if o == "" {
			o = t.Organization.UserName
		}
		if strings.EqualFold(o, org) {
			got[strings.ToLower(t.Name)] = true
		}
	}
	switch {
	case got["developers"]:
		return "developer"
	case got["readers"]:
		return "reader"
	}
	return ""
}

// giteaNewToken is the access token Gitea shows once, in its info flash
// (templates/base/alert.tmpl, flash-info), on the applications page right
// after it was made: 40 hexadecimal characters.
var giteaNewToken = regexp.MustCompile(`flash-info">\s*<p>([0-9a-f]{40})</p>`)

func giteaTokenFrom(page []byte) (string, bool) {
	m := giteaNewToken.FindSubmatch(page)
	if m == nil {
		return "", false
	}
	return string(m[1]), true
}

// giteaTokenID is the id of the access token named name on the
// applications page: the data-id of the first delete button after the
// name (templates/user/settings/applications.tmpl).
func giteaTokenID(page []byte, name string) (string, bool) {
	i := bytes.Index(page, []byte(">"+name+"<"))
	if i < 0 {
		return "", false
	}
	m := regexp.MustCompile(`data-id="(\d+)"`).FindSubmatch(page[i:])
	if m == nil {
		return "", false
	}
	return string(m[1]), true
}
