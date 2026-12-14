package console

// Acting (change queue 1b): the console calls a server's gateway with
// the operator key, so it tells the gateway for whom each call is made.
// Every install page runs with an Acting for the signed-in member on its
// request's context (withInstall): the client sends it on the routes that
// take it (env, secrets, upgrade, remove, install, template install, and
// the app's access), and the gateway holds the call as a change when the
// team's rules say so. Acting is built only from the session (account
// id, email, team role), never from what the request sends. Work the
// console does for a person outside a request (a bought domain's deploy,
// a template run's steps) goes as that person, with their role read from
// their membership then (memberActing).
//
// Which servers get it (actingRelease): one whose check-in says it runs
// minActingGatewayVersion or later gets it; an older one gets none, as
// before (some of its routes refuse a field they do not know). One whose
// release is not known gets it only when it asks: the call goes without,
// and a 428 acting_required answer is sent again with it (the client,
// Acting.OnRequest).
//
// The console's own work on those routes (a backup, taking back an app
// that never went live, access that ended, a member removed, test runs)
// says so: {"operator":true} (asConsole), to every server but an older
// one.

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// minActingGatewayVersion is the first gateway release that takes acting.
// A placeholder until the gateway's change queue 1b is released: the
// gateway owner sets the real release then. Until then no server gets
// acting, exactly as before.
const minActingGatewayVersion = "v9.0.0"

// actingMigration: a bought domain's pointed_by is the account that chose
// its app last (domainSetApp), NULL until one does: its app's deploy goes
// as theirs (pointedBy), else as the buyer's.
const actingMigration = `
ALTER TABLE bought_domains ADD COLUMN pointed_by INTEGER;
`

// actingRelease is whether a server's gateway takes acting.
type actingRelease int

const (
	releaseOld     actingRelease = iota // older than minActingGatewayVersion: no acting
	releaseUnknown                      // not known: acting only when asked (428)
	releaseActing                       // minActingGatewayVersion or later
)

// actingReleaseOf is whether in's gateway takes acting, from the latest
// check-in of its server; uncheckedGatewayVersion stands in for a server
// that has not checked in.
func (s *Server) actingReleaseOf(in Install) actingRelease {
	_, version, _, err := s.store.gatewayCheckin(in)
	if err != nil {
		return releaseUnknown
	}
	if version == "" {
		version = s.uncheckedGatewayVersion
	}
	switch {
	case version == "":
		return releaseUnknown
	case versionAtLeast(version, minActingGatewayVersion):
		return releaseActing
	}
	return releaseOld
}

// personActing is the Acting for who's calls to in: nil for an older
// gateway, sent only on request when in's release is not known.
func (s *Server) personActing(in Install, who gateway.ChangeActing) *client.Acting {
	switch s.actingReleaseOf(in) {
	case releaseActing:
		return &client.Acting{Who: who}
	case releaseUnknown:
		return &client.Acting{Who: who, OnRequest: true}
	}
	return nil
}

// actingFor is the Acting for the signed-in member's calls to in: nil for
// a site admin viewing someone's account, and as personActing.
func (s *Server) actingFor(r *http.Request, in *Install) *client.Acting {
	st := stateOf(r)
	if st.account == nil || st.member == nil || st.viewAs != nil {
		return nil
	}
	return s.personActing(*in, gateway.ChangeActing{Member: subjectOf(st.account.ID), Email: st.account.Email, Role: string(st.member.Role)})
}

// memberActing is the Acting for work the console does outside a request
// for account accountID of team teamID (a bought domain's deploy, a
// template run's steps), with their role as it is now. ok is false when
// they are no longer a member of the team, or their access has ended:
// the work must not go on as anyone else.
func (s *Server) memberActing(in Install, teamID, accountID int64) (a *client.Acting, ok bool) {
	m, err := s.store.TeamMember(teamID, accountID)
	if err != nil || m.Expired(s.now()) {
		return nil, false
	}
	acc, err := s.store.AccountByID(accountID)
	if err != nil {
		return nil, false
	}
	return s.personActing(in, gateway.ChangeActing{Member: subjectOf(accountID), Email: acc.Email, Role: string(m.Role)}), true
}

// asConsole is ctx for the console's own calls to in: {"operator":true}
// to a gateway that takes acting or whose release is not known, none to
// an older one. Any person's Acting on ctx is dropped.
func (s *Server) asConsole(ctx context.Context, in Install) context.Context {
	return s.asConsoleAt(ctx, in, "")
}

// asConsoleAt is asConsole for a caller that has just read the release
// in's gateway runs (live, from GET /api/install): that release decides,
// not the last check-in. "" is not known: as asConsole.
func (s *Server) asConsoleAt(ctx context.Context, in Install, live string) context.Context {
	old := s.actingReleaseOf(in) == releaseOld
	if live != "" {
		old = !versionAtLeast(live, minActingGatewayVersion)
	}
	if old {
		return client.WithoutActing(ctx)
	}
	return client.WithOperator(ctx)
}

// withActing is r with the Acting for in on its context, or r as it is.
// The response w (the request's logWriter) learns of it too, so a page
// drawn or a redirect made after a held call says so (heldNow,
// heldRedirect). A GET sent on with ?held=<n> shows that change's line,
// when the change is in and still waits or is scheduled.
func (s *Server) withActing(w http.ResponseWriter, r *http.Request, in *Install) *http.Request {
	lw, _ := w.(*logWriter)
	if lw != nil && r.Method == http.MethodGet && r.URL.Query().Has(heldParam) {
		lw.held = s.heldLineAt(r, in)
	} else if lw != nil && r.Method == http.MethodGet && r.URL.Query().Has(waitingParam) {
		lw.held = s.waitingLineAt(r, in)
	}
	a := s.actingFor(r, in)
	if a == nil {
		return r
	}
	if lw != nil {
		lw.acting = a
		lw.heldOf = func(h client.Held) *heldLine { return s.heldLineOf(in, h.Change, h.GoesLiveAt, isSecretRoute(h.Path)) }
	}
	return r.WithContext(client.WithActing(r.Context(), a))
}

const (
	// heldParam and heldWhatParam carry a held change to the page a form
	// redirects to: its number, and heldSecret for a secret's new value.
	heldParam     = "held"
	heldWhatParam = "what"
	heldSecret    = "secret"
	// waitingParam carries the change a save that went live at once does
	// not include (an environment's AppEnv.Waiting) to the page it lands
	// on.
	waitingParam = "waiting"
)

// isSecretRoute reports whether path is a secret's route: its line says
// the app keeps the current value.
func isSecretRoute(path string) bool { return strings.Contains(path, "/secrets/") }

// heldLineOf is the line for change n of in: it waits for approval (for a
// secret, the app keeps its value), or it goes live at goesLive.
func (s *Server) heldLineOf(in *Install, n int64, goesLive time.Time, secret bool) *heldLine {
	l := &heldLine{Text: changeWaitsText, Href: "/installs/" + in.ID + "/changes/" + strconv.FormatInt(n, 10)}
	switch when := s.changeWhen(in.TeamID, goesLive); {
	case when != "":
		l.Text = changeGoesLiveText + when + "."
	case secret:
		l.Text = changeSecretWaitsText
	}
	return l
}

// waitingLineAt is the line for ?waiting=<n>, after the page's own notice:
// the gateway's words for an environment change that still waits, read
// from in's gateway; nil when it is not in or no longer waits.
func (s *Server) waitingLineAt(r *http.Request, in *Install) *heldLine {
	n, err := strconv.ParseInt(r.URL.Query().Get(waitingParam), 10, 64)
	if err != nil || n <= 0 {
		return nil
	}
	c, ok := s.installClient(in)
	if !ok {
		return nil
	}
	ctx, cancel := context.WithTimeout(r.Context(), gatewayTimeout)
	defer cancel()
	cv, err := c.GetChange(ctx, n)
	if err != nil || (cv.Change.State != model.ChangeWaitingApproval && cv.Change.State != model.ChangeScheduled) {
		return nil
	}
	return &heldLine{Text: model.EnvWaitingWords(n), Href: "/installs/" + in.ID + "/changes/" + strconv.FormatInt(n, 10), KeepNotice: true}
}

// withWaiting is page, a redirect's target, with ?waiting= for the change
// env's answer says still waits; page as it is when none.
func withWaiting(page string, env gateway.AppEnv) string {
	n := env.WaitingChange
	if n <= 0 {
		return page
	}
	sep := "?"
	if strings.Contains(page, "?") {
		sep = "&"
	}
	return page + sep + waitingParam + "=" + strconv.FormatInt(n, 10)
}

// heldLineFor is the line for held change h of in, for a page drawn by a
// handler outside withInstall: text while it waits, or when it goes live
// when it is scheduled. It keeps the page's own notice.
func (s *Server) heldLineFor(in *Install, h client.Held, text string) *heldLine {
	l := s.heldLineOf(in, h.Change, h.GoesLiveAt, false)
	if h.GoesLiveAt.IsZero() {
		l.Text = text
	}
	l.KeepNotice = true
	return l
}

// setHeldLine has the page drawn next on w show l.
func setHeldLine(w http.ResponseWriter, l *heldLine) {
	if lw, ok := w.(*logWriter); ok {
		lw.held = l
	}
}

// heldShown reports whether the page drawn next on w shows a held line.
func heldShown(w http.ResponseWriter) bool {
	lw, ok := w.(*logWriter)
	return ok && lw.heldNow() != nil
}

// heldLineAt is the line for ?held=<n>, read from in's gateway: nil when
// n is no number, the change is not in, or it no longer waits.
func (s *Server) heldLineAt(r *http.Request, in *Install) *heldLine {
	n, err := strconv.ParseInt(r.URL.Query().Get(heldParam), 10, 64)
	if err != nil || n <= 0 {
		return nil
	}
	c, ok := s.installClient(in)
	if !ok {
		return nil
	}
	ctx, cancel := context.WithTimeout(r.Context(), gatewayTimeout)
	defer cancel()
	cv, err := c.GetChange(ctx, n)
	if err != nil {
		return nil
	}
	switch cv.Change.State {
	case model.ChangeWaitingApproval:
		return s.heldLineOf(in, n, time.Time{}, r.URL.Query().Get(heldWhatParam) == heldSecret)
	case model.ChangeScheduled:
		return s.heldLineOf(in, n, cv.Change.GoesLiveAt, false)
	}
	return nil
}

// heldNow is the line the page being drawn shows: for a call of this
// request that was held, else for ?held=; nil for none.
func (lw *logWriter) heldNow() *heldLine {
	if lw.acting != nil && lw.heldOf != nil {
		if h := lw.acting.Held(); h.Waiting() {
			return lw.heldOf(h)
		}
	}
	return lw.held
}

// heldRedirect sends a form's redirect on with the change a call of the
// request was held as, in place of its "done" notice: the page it lands
// on says the change waits instead of "Saved".
func (lw *logWriter) heldRedirect() {
	if lw.acting == nil {
		return
	}
	h := lw.acting.Held()
	loc := lw.Header().Get("Location")
	if !h.Waiting() || !strings.HasPrefix(loc, "/") || strings.HasPrefix(loc, "//") {
		return
	}
	u, err := url.Parse(loc)
	if err != nil {
		return
	}
	q := u.Query()
	q.Del("done")
	q.Set(heldParam, strconv.FormatInt(h.Change, 10))
	if isSecretRoute(h.Path) {
		q.Set(heldWhatParam, heldSecret)
	}
	u.RawQuery = q.Encode()
	lw.Header().Set("Location", u.String())
}

// heldLine is a page's line about a held change: its words and the
// change's page. KeepNotice keeps the page's own notice above it (a save
// that went live, while another change waits).
type heldLine struct {
	Text, Href string
	KeepNotice bool
}
