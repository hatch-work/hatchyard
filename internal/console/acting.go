package console

// Acting (change queue 1b): the console calls a server's gateway with
// the operator key, so it tells the gateway for whom each call is made.
// Every install page runs with an Acting for the signed-in member on its
// request's context (withInstall): the client sends it on the routes that
// take it (env, secrets, upgrade, remove, install, template install, and
// the app's access), and the gateway holds the call as a change when the
// team's rules say so. Acting is built only from the session (account
// id, email, team role), never from what the request sends.
//
// An older gateway refuses a body it does not know on some routes, so
// acting is sent only to a server whose check-in says it runs
// minActingGatewayVersion or later; an unknown version gets none.
//
// Calls the console makes for itself inside a person's request (undoing
// a half-made app, backups) use client.WithoutActing. Sweeps and pushes
// never run under withInstall, so they send none.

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

// actingFor is the Acting for the signed-in member's calls to in, nil
// when in's gateway is older than minActingGatewayVersion or its version
// is not known, and for a site admin viewing someone's account.
func (s *Server) actingFor(r *http.Request, in *Install) *client.Acting {
	st := stateOf(r)
	if st.account == nil || st.member == nil || st.viewAs != nil {
		return nil
	}
	_, version, _, err := s.store.gatewayCheckin(*in)
	if err != nil || !versionAtLeast(version, minActingGatewayVersion) {
		return nil
	}
	return &client.Acting{Who: gateway.ChangeActing{Member: subjectOf(st.account.ID), Email: st.account.Email, Role: string(st.member.Role)}}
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
// change's page.
type heldLine struct{ Text, Href string }
