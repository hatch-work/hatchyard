package console

import (
	"errors"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Sign-up started from a sign-in client (spec §5.2): GET /signup?client_id=…
// Sign-up is by invite only, until email confirmation exists. The form takes
// the invite code (or the whole invite link), and one transaction makes the
// account, its new team or its membership, and uses the invite. Afterwards
// the browser goes to the client's registered after-sign-up address, never
// to an address from the request, or back into this browser's pending app
// sign-in.

const (
	// signUpRefused is the only thing a refused invite code ever says: a
	// bad code, a taken email and an email the invite is not for look the
	// same, so the page does not tell which emails have accounts.
	signUpRefused = "That invite code can't be used with this email. Check the code, or sign in if you already have an account."
	// signUpByInvite answers a sign-up with no invite code.
	signUpByInvite = "Sign-up is by invite. Ask a team admin for an invite link, then paste it here."
	// signupsPerHour caps sign-up attempts per address.
	signupsPerHour = 10
	// maxTeamName is the longest team name sign-up takes, in characters.
	maxTeamName = 100
	// maxName is the longest personal name, in characters.
	maxName = 100
	// personNameRule answers a name that is too long or holds line breaks or
	// invisible characters.
	personNameRule = "Use at most 100 characters, without line breaks."
)

// inviteTokenRE is the shape of an invite token: 32 random bytes,
// base64url without padding.
var inviteTokenRE = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)

// inviteTokenFrom is the invite token in what a person pasted: the code
// itself or the whole invite link. Spaces around it, anything from the
// first # and then from the first ?, and trailing slashes are dropped, and
// only what follows the last / is kept. It is "" unless that has a token's
// shape.
func inviteTokenFrom(input string) string {
	s := strings.TrimSpace(input)
	if i := strings.IndexByte(s, '#'); i >= 0 {
		s = s[:i]
	}
	if i := strings.IndexByte(s, '?'); i >= 0 {
		s = s[:i]
	}
	s = strings.TrimRight(s, "/")
	if i := strings.LastIndexByte(s, '/'); i >= 0 {
		s = s[i+1:]
	}
	if !inviteTokenRE.MatchString(s) {
		return ""
	}
	return s
}

// clientLink is a link to a sign-in client: the start page's Open <Name>.
type clientLink struct {
	Name, URL string
}

// openClients are the enabled clients that have an after-sign-up address,
// by name: the start page links to each, so a person who signed up through
// an invite link opened directly can go on to the app.
func (s *Server) openClients() []clientLink {
	cs, err := s.store.ListOAuthClients()
	if err != nil {
		s.log.Error("the sign-in clients could not be read", "err", err)
		return nil
	}
	var out []clientLink
	for _, c := range cs {
		if s.clientUsable(c) && c.AfterSignupURI != "" {
			out = append(out, clientLink{Name: c.Name, URL: c.AfterSignupURI})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// termsLinks are a client's Terms of Service, Privacy Policy and Acceptable
// Use Policy: /terms, /privacy and /acceptable-use on the site of its
// after-sign-up address. ok is false when it has no such address.
func termsLinks(c OAuthClient) (terms, privacy, acceptableUse string, ok bool) {
	o := c.origin(c.AfterSignupURI)
	if o == "" {
		return "", "", "", false
	}
	return o + "/terms", o + "/privacy", o + "/acceptable-use", true
}

// signUpClient is the client a sign-up started from, as the page shows it.
type signUpClient struct {
	ID, Name                      string
	Terms, Privacy, AcceptableUse string
	// start is the registered after-sign-up address; origin is its site.
	start, origin string
}

// signUpClientFor is client id when sign-up may end there: enabled, with an
// after-sign-up address. Anything else is nil, and the sign-up is a plain
// one; the id itself is never shown.
func (s *Server) signUpClientFor(id string) *signUpClient {
	if !slugRE.MatchString(id) {
		return nil
	}
	c, ok := s.enabledClient(id)
	if !ok {
		return nil
	}
	terms, privacy, aup, ok := termsLinks(c)
	if !ok {
		return nil
	}
	return &signUpClient{ID: c.ID, Name: c.Name, Terms: terms, Privacy: privacy, AcceptableUse: aup,
		start: c.AfterSignupURI, origin: c.origin(c.AfterSignupURI)}
}

// signUpFlow is where a sign-up may end: its client, and whether this
// browser's pending app sign-in (with that client, or with none chosen)
// is the place to go back to.
type signUpFlow struct {
	client *signUpClient
	resume bool
}

// signUpFlowOf reads the flow for a sign-up page or post: the client named
// by id, else the client of the browser's pending app sign-in. It sets the
// CSP so the forms, and the redirects after them, may end at that client.
func (s *Server) signUpFlowOf(w http.ResponseWriter, r *http.Request, id string) signUpFlow {
	f := signUpFlow{client: s.signUpClientFor(id)}
	req, pc, pending := s.pendingRequest(w, r)
	var origins []string
	if pending {
		if f.client == nil && id == "" {
			f.client = s.signUpClientFor(pc.ID)
		}
		f.resume = f.client == nil || f.client.ID == pc.ID
		origins = append(origins, pc.origin(req.RedirectURI))
	}
	if f.client != nil && (len(origins) == 0 || origins[0] != f.client.origin) {
		origins = append(origins, f.client.origin)
	}
	if len(origins) > 0 {
		w.Header().Set("Content-Security-Policy", cspWith(origins...))
	}
	return f
}

// signedInTo is where a browser that is already signed in goes.
func (f signUpFlow) signedInTo() string {
	switch {
	case f.resume:
		return continuePath
	case f.client != nil:
		return f.client.start
	}
	return "/"
}

func (f signUpFlow) page(csrf string) page {
	p := page{Title: "Create your account", CSRF: csrf, Client: f.client}
	if f.resume {
		p.Next = continuePath
	}
	return p
}

func (s *Server) signUpPage(w http.ResponseWriter, r *http.Request) {
	f := s.signUpFlowOf(w, r, r.URL.Query().Get("client_id"))
	// A browser sent here from the app carries only the Lax sign-in
	// cookie; it is already signed in, so it goes straight on.
	if st := s.browserSession(w, r); st.session != nil {
		seeOther(w, f.signedInTo())
		return
	}
	tok, err := anonCSRF(w, r)
	if err != nil {
		panic(err)
	}
	s.render(w, http.StatusOK, "signup", f.page(tok))
}

// cleanPersonName is in with its edges trimmed, and whether it may be stored: at
// most 100 characters, valid text, and no control character nor invisible
// or direction-changing format character (Unicode category Cf, such as the
// zero-width and bidirectional marks). "" is allowed: no name.
func cleanPersonName(in string) (string, bool) {
	name := strings.TrimSpace(in)
	if !utf8.ValidString(name) || utf8.RuneCountInString(name) > maxName {
		return "", false
	}
	if hasHiddenChar(name) {
		return "", false
	}
	return name, true
}

// hasHiddenChar says whether s holds a control character, or an invisible
// or direction-changing format character or a line or paragraph separator
// (Unicode categories Cf, Zl and Zp): characters that make a name show as
// something other than what it is.
func hasHiddenChar(s string) bool {
	return strings.IndexFunc(s, func(r rune) bool { return unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp) }) >= 0
}

// teamNameProblem is what is wrong with a new team's name, or "".
func teamNameProblem(name string) string {
	switch {
	case name == "":
		return "Enter your team's name."
	case utf8.RuneCountInString(name) > maxTeamName:
		return "Keep your team's name to 100 characters or fewer."
	case hasHiddenChar(name) || !utf8.ValidString(name):
		return "Your team's name can only hold letters, numbers, spaces and punctuation."
	}
	return ""
}

func (s *Server) signUpSubmit(w http.ResponseWriter, r *http.Request) {
	f := s.signUpFlowOf(w, r, r.PostForm.Get("client_id"))
	if stateOf(r).session != nil {
		seeOther(w, f.signedInTo())
		return
	}
	email := normalizeEmail(r.PostForm.Get("email"))
	password := r.PostForm.Get("password")
	teamName := strings.Join(strings.Fields(r.PostForm.Get("team_name")), " ")
	code := r.PostForm.Get("invite")
	rawName := r.PostForm.Get("name")
	name, nameOK := cleanPersonName(rawName)
	// The page never shows the password or the invite code again.
	again := func(status int, msg string) {
		tok, err := anonCSRF(w, r)
		if err != nil {
			panic(err)
		}
		p := f.page(tok)
		p.Email, p.TeamName, p.Error = email, teamName, msg
		if nameOK {
			p.FormName = name
		}
		s.render(w, status, "signup", p)
	}
	if !s.signups.take(clientIP(r, s.proxyHops), s.now()) {
		again(http.StatusTooManyRequests, "Too many sign-ups from this address. Please try again later.")
		return
	}
	if !validEmail(email) {
		again(http.StatusBadRequest, "Enter your email address, such as name@example.com.")
		return
	}
	if !passwordOK(password) {
		again(http.StatusBadRequest, passwordRule)
		return
	}
	if !nameOK {
		again(http.StatusBadRequest, personNameRule)
		return
	}
	if f.client != nil && r.PostForm.Get("terms") != "yes" {
		again(http.StatusBadRequest, "Agree to the terms to create your account.")
		return
	}
	if strings.TrimSpace(code) == "" {
		again(http.StatusForbidden, signUpByInvite)
		return
	}
	// The password is hashed before the invite is checked, so a taken and a
	// free email take the same time.
	pwHash, err := hashPasswordWith(r.Context(), s.params, password)
	if errors.Is(err, ErrBusy) {
		w.Header().Set("Retry-After", "10")
		again(http.StatusServiceUnavailable, "The console is busy right now. Please try again in a moment.")
		return
	}
	if err != nil {
		panic(err)
	}
	tok := inviteTokenFrom(code)
	if tok == "" {
		again(http.StatusForbidden, signUpRefused)
		return
	}
	hash := hashToken(tok)
	inv, err := s.store.OpenInvite(hash, s.now())
	if errors.Is(err, ErrInviteInvalid) {
		again(http.StatusForbidden, signUpRefused)
		return
	}
	if err != nil {
		panic(err)
	}
	newTeam := ""
	if inv.TeamID == 0 { // a site invite makes a team; a team invite ignores the name
		if msg := teamNameProblem(teamName); msg != "" {
			again(http.StatusBadRequest, msg)
			return
		}
		newTeam = teamName
	}
	id, err := s.store.RedeemInvite(hash, email, pwHash, newTeam, s.now())
	switch {
	case errors.Is(err, ErrInviteInvalid), errors.Is(err, ErrInviteEmail), errors.Is(err, ErrEmailTaken):
		// One answer for all three; the invite stays unused.
		again(http.StatusForbidden, signUpRefused)
		return
	case err != nil:
		panic(err)
	}
	if name != "" {
		// The account exists and the invite is spent, so a failure here
		// must not end the sign-up; the name can be set on the account page.
		if err := s.store.SetName(id, name); err != nil {
			s.log.WarnContext(r.Context(), "the name given at sign-up could not be saved; the person can add it on the account page", "account", id, "err", err)
		}
	}
	if err := s.store.TouchSignIn(id, s.now()); err != nil {
		panic(err)
	}
	returnClient, detail := "", ""
	if f.client != nil {
		returnClient, detail = f.client.ID, "client "+f.client.ID
	}
	idHash, err := s.startSessionHash(w, r, id, returnClient)
	if err != nil {
		panic(err)
	}
	s.audit(id, "signup", detail)
	se, err := s.store.SessionByHash(idHash)
	if err != nil {
		panic(err)
	}
	st := s.stateForSession(w, r, se)
	// Choose a plan first, when billing asks for it; return_client stays
	// on the session so paying ends at the client.
	if to := s.planGate(r, st, returnClient); to != "" {
		seeOther(w, to)
		return
	}
	if f.resume {
		if _, err := s.store.TakeReturnClient(idHash); err != nil {
			s.log.ErrorContext(r.Context(), "the app to go back to could not be cleared", "err", err)
		}
		seeOther(w, continuePath)
		return
	}
	s.sendBackToClient(w, r, st.session)
}
