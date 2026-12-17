package console

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
	"github.com/hatch-work/hatchyard/internal/recipes"
	"github.com/hatch-work/hatchyard/internal/registrar"
)

// Pointing a bought domain at the team's app: the records at the
// registrar, the proof mark and the app's domain change (D11). It goes
// through the same custom-domain path as a domain the team brings
// (applyDomainChange), with the same limits, and is retried by the sweep
// until it is done.
//
// The registrar only ever writes records on a bought domain's own zone,
// never on the workspace domain or the console's (zoneAllowed), and every
// record a bought domain gets comes from boughtRecords: today one ANAME at
// the apex, answered by the app's name, never an IP and never a CAA record.

// errPointLater is a bought domain that cannot be pointed yet for a reason
// that passes: the workspace's domain limit was hit, or the workspace or the
// registrar did not answer. The sweep tries again.
var errPointLater = errors.New("pointing waits")

// domainPointStuckAfter is how long a bought domain may stay unpointed
// before the sweep raises problemDomainPointStuck.
const domainPointStuckAfter = time.Hour

func domainPointKey(name string) string { return "domain:point:" + name }

// boughtRecords is every DNS record the console writes for the bought
// domain name, pointed at target (an app's name in its workspace). Today
// that is the apex ANAME alone. It is the one place records come from, so
// later records (a mail identity's DKIM CNAMEs, D16) are added here and
// written by the same registrar.Point call.
func boughtRecords(name, target string) []registrar.Record {
	return []registrar.Record{{Host: "", Type: "ANAME", Answer: target}}
}

// writeBoughtRecords writes boughtRecords on the zone name at the
// registrar. It refuses, writing nothing, a zone that is or is under (or
// above) the workspace domain or the console's own name, and any CAA
// record, which could stop the certificate issuer.
func (s *Server) writeBoughtRecords(ctx context.Context, name, target string) error {
	if !s.zoneAllowed(name) {
		return fmt.Errorf("%s is the workspace domain or the console's, so its records are not written", name)
	}
	recs := boughtRecords(name, target)
	for _, r := range recs {
		if strings.EqualFold(r.Type, "CAA") {
			return fmt.Errorf("a CAA record on %s is never written", name)
		}
	}
	return registrar.Point(ctx, s.domains.Registrar, name, recs)
}

// pointMisses remembers, per bought domain and target, when pointing it
// first failed, for problemDomainPointStuck. It is kept in memory: after a
// restart the hour starts again.
type pointMisses struct {
	mu sync.Mutex
	m  map[string]pointMiss
}

type pointMiss struct {
	target string
	since  time.Time
}

// note records a failure to point name at target at now, and returns
// when failures at that target began.
func (p *pointMisses) note(name, target string, now time.Time) time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.m == nil {
		p.m = map[string]pointMiss{}
	}
	if m, ok := p.m[name]; ok && m.target == target {
		return m.since
	}
	p.m[name] = pointMiss{target: target, since: now}
	return now
}

func (p *pointMisses) forget(name string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.m, name)
}

// pointBought points the bought domain d at the app it names, in order:
// the app must still be there (else d points at no app); the zone must be
// one the registrar may write; the workspace's domain limit and the app's
// most domains must allow one more (else errPointLater); checkDomain must
// accept the name; then the records, the proof mark, the app's domain
// change and its deploy, and d is marked pointed. A push or queue error
// leaves d unpointed for the sweep. It never panics.
func (s *Server) pointBought(ctx context.Context, d boughtDomain) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("pointing %s stopped on an unexpected error: %v", d.Name, r)
		}
	}()
	if !s.domainsOn() {
		return errPointLater
	}
	if d.StackID == "" || d.AppID == "" {
		return nil
	}
	in, err := s.store.Install(d.TeamID, d.StackID)
	if errors.Is(err, ErrNotFound) {
		return s.pointAtNoApp(ctx, d, "its workspace is gone")
	}
	if err != nil {
		return err
	}
	domain, ipBased := stackDomainOf(in.URL)
	if ipBased || domain == "" {
		return s.pointAtNoApp(ctx, d, "its workspace has no name of its own")
	}
	// The app's deploy goes as who chose it, with their role now; when
	// they left the team, nothing is changed until an admin chooses its
	// app again (domainWords: Needs your input).
	accountID, email := s.pointedBy(d)
	acting, member := s.memberActing(in, d.TeamID, accountID)
	if !member {
		if d.PointError != domainPointerLeftText {
			return s.notePointError(d, errors.New(domainPointerLeftText))
		}
		return nil
	}
	ctx = client.WithActing(client.WithoutActing(ctx), acting)
	c, ok := s.installClient(&in)
	if !ok {
		return s.notePointError(d, errors.New(keyUnreadable))
	}
	lctx, cancel := context.WithTimeout(ctx, gatewayTimeout)
	apps, err := c.ListApps(lctx)
	cancel()
	if err != nil {
		return s.notePointError(d, fmt.Errorf("%w: the workspace did not list its apps: %v", errPointLater, errText(err)))
	}
	i := slices.IndexFunc(apps, func(a gateway.App) bool { return a.ID == d.AppID && !appGone(a.State) })
	if i < 0 {
		return s.pointAtNoApp(ctx, d, "its app is gone")
	}
	a := apps[i]
	if !s.zoneAllowed(d.Name) {
		return s.notePointError(d, fmt.Errorf("%s is the workspace domain or the console's, so it is not pointed", d.Name))
	}
	listed := slices.Contains(a.ExtraHosts, d.Name)
	if !listed {
		if msg := s.domainLimit(&in, d.Name, true); msg != "" {
			return s.notePointError(d, fmt.Errorf("%w: %s", errPointLater, msg))
		}
		if len(a.ExtraHosts) >= recipes.MaxExtraHosts {
			return s.notePointError(d, fmt.Errorf("%w: the app %s already has as many domains of its own as it may have", errPointLater, a.Name))
		}
		if bad := s.checkDomain(d.Name, &in, apps); bad != "" {
			return s.notePointError(d, pointRefusal(bad))
		}
	}
	if err := s.writeBoughtRecords(ctx, d.Name, appTarget(a, domain)); err != nil {
		if registrar.CodeOf(err) == "" {
			err = fmt.Errorf("%w: the registrar did not save the records: %v", errPointLater, errText(err))
		}
		return s.notePointError(d, err)
	}
	if err := s.store.SetDomainVerified(d.TeamID, d.Name, "host", s.now()); err != nil {
		return err
	}
	ch := domainChange{TeamID: d.TeamID, AccountID: accountID, Email: email, In: &in, C: c, App: a}
	if !listed {
		ch.Hosts, ch.Host, ch.Change = append(slices.Clone(a.ExtraHosts), d.Name), d.Name, "add"
		_, _, err = s.applyDomainChange(ctx, ch)
	} else if installAction(a) != "add" {
		// Listed by an earlier try whose deploy did not go out.
		_, err = s.redeployFor(ctx, ch, a)
	}
	var step *domainStepError
	if errors.As(err, &step) && step.Step == "save" {
		return s.notePointError(d, fmt.Errorf("%w: %v", errPointLater, err))
	}
	if err != nil {
		return s.notePointError(d, err)
	}
	if err := s.store.MarkBoughtPointed(d.Name, d.StackID, d.AppID, s.now()); errors.Is(err, ErrNotFound) {
		// Pointed somewhere else meanwhile: that target is pointed next.
		return nil
	} else if err != nil {
		return err
	}
	s.pointDone(ctx, d.Name)
	s.log.InfoContext(ctx, "domains: a bought domain points at its app", "team_id", d.TeamID, "install_id", in.ID, "app_id", a.ID)
	return nil
}

// pointRefusal is checkDomain's refusal of a bought domain: a plain
// sentence the domain page may show.
type pointRefusal string

func (e pointRefusal) Error() string { return string(e) }

// releaseBoughtTargets makes the team's bought domains that point at app
// appID of install row stackID (any app of it for "") point at no app,
// because the app is being removed or the workspace was. They show Needs
// your input. A store error is logged; the sweep clears a gone
// workspace's domains again.
func (s *Server) releaseBoughtTargets(ctx context.Context, teamID int64, stackID, appID string) {
	names, err := s.store.ClearBoughtTargets(teamID, stackID, appID)
	if err != nil {
		s.log.ErrorContext(ctx, "domains: bought domains of a removed app could not be cleared", "team_id", teamID, "install_id", stackID, "err", err)
		return
	}
	for _, n := range names {
		s.pointDone(ctx, n)
		s.log.InfoContext(ctx, "domains: a bought domain points at no app now: its app or workspace was removed", "team_id", teamID)
	}
}

// sweepGoneTargets is the first half of SweepDomains' step e: a bought
// domain whose workspace the team no longer has points at no app.
func (s *Server) sweepGoneTargets(ctx context.Context, now time.Time) error {
	ds, err := s.store.BoughtWithGoneInstall(domainSweepBatch)
	if err != nil {
		return err
	}
	for _, d := range ds {
		if err := s.pointAtNoApp(ctx, d, "its workspace is gone"); err != nil {
			s.log.ErrorContext(ctx, "domains: a bought domain of a gone workspace could not be cleared", "team_id", d.TeamID, "err", err)
		}
	}
	return nil
}

// domainRecheckBatch is the most pointed domains one sweep re-checks.
const domainRecheckBatch = 500

// domainAppGoneAfter is how long a pointed domain's app must stay missing
// from its workspace's apps list, over at least two sweeps, before the
// domain is cleared.
const domainAppGoneAfter = 5 * time.Minute

// sweepGoneApps is part of SweepDomains' step e: a
// pointed domain whose app is no longer on its workspace (removed through
// MCP, the command line or a template, which the console does not see)
// points at no app. Each workspace is asked for its apps once a sweep. A
// workspace that does not answer, or answers with no apps at all (a
// rebuilt server), changes nothing. A domain is cleared only when its app
// is missing from answers on two sweeps at least domainAppGoneAfter apart;
// an answer that lists it again starts over.
func (s *Server) sweepGoneApps(ctx context.Context, now time.Time) error {
	ds, err := s.store.PointedBought(domainRecheckBatch)
	if err != nil {
		return err
	}
	type stack struct {
		team int64
		id   string
	}
	byStack := map[stack][]boughtDomain{}
	var order []stack
	for _, d := range ds {
		k := stack{d.TeamID, d.StackID}
		if _, ok := byStack[k]; !ok {
			order = append(order, k)
		}
		byStack[k] = append(byStack[k], d)
	}
	for _, k := range order {
		if ctx.Err() != nil {
			return nil
		}
		in, err := s.store.Install(k.team, k.id)
		if err != nil {
			// A gone workspace is sweepGoneTargets' to clear.
			continue
		}
		c, ok := s.installClient(&in)
		if !ok {
			continue
		}
		lctx, cancel := context.WithTimeout(ctx, gatewayTimeout)
		apps, err := c.ListApps(lctx)
		cancel()
		if err != nil {
			s.log.WarnContext(ctx, "domains: a workspace did not list its apps; its bought domains are checked again next sweep", "install_id", in.ID, "err", errText(err))
			continue
		}
		if len(apps) == 0 {
			s.log.WarnContext(ctx, "domains: a workspace listed no apps at all; its bought domains are left as they are", "install_id", in.ID)
			continue
		}
		for _, d := range byStack[k] {
			target := d.StackID + "/" + d.AppID
			if slices.ContainsFunc(apps, func(a gateway.App) bool { return a.ID == d.AppID && !appGone(a.State) }) {
				s.appGoneMiss.forget(d.Name)
				continue
			}
			if since := s.appGoneMiss.note(d.Name, target, now); now.Sub(since) < domainAppGoneAfter {
				continue
			}
			s.appGoneMiss.forget(d.Name)
			s.releaseBoughtTargets(ctx, d.TeamID, d.StackID, d.AppID)
		}
	}
	return nil
}

// pointAtNoApp makes the bought domain d point at no app, because why.
func (s *Server) pointAtNoApp(ctx context.Context, d boughtDomain, why string) error {
	if err := s.store.SetBoughtTarget(d.TeamID, d.Name, "", "", 0); err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	s.pointDone(ctx, d.Name)
	s.log.InfoContext(ctx, "domains: a bought domain points at no app now: "+why, "team_id", d.TeamID)
	return nil
}

// pointDone clears what an unpointed domain left: its stuck problem and
// its first failure.
func (s *Server) pointDone(ctx context.Context, name string) {
	s.pointMiss.forget(name)
	s.clearProblem(ctx, domainPointKey(name))
}

// notePointError records err as why d is not pointed yet, and returns it.
func (s *Server) notePointError(d boughtDomain, err error) error {
	msg := strings.TrimPrefix(err.Error(), errPointLater.Error()+": ")
	if nerr := s.store.NoteBoughtPointError(d.Name, capLen(msg, 300)); nerr != nil && !errors.Is(nerr, ErrNotFound) {
		return errors.Join(err, nerr)
	}
	return err
}

// pointedBy is who a bought domain's app change is made for: the admin
// who chose its app last, else the one who paid for it, while that
// account exists.
func (s *Server) pointedBy(d boughtDomain) (int64, string) {
	if d.PointedBy != 0 {
		if a, err := s.store.AccountByID(d.PointedBy); err == nil {
			return a.ID, a.Email
		}
		return d.PointedBy, "domains"
	}
	o, err := s.store.DomainOrder(d.OrderID)
	if err != nil || o.AccountID == 0 {
		return 0, "domains"
	}
	a, err := s.store.AccountByID(o.AccountID)
	if err != nil {
		return o.AccountID, "domains"
	}
	return a.ID, a.Email
}

// pointRegistered points the domain the order o just registered, once,
// within the caller's bound. What fails is left for the sweep.
func (s *Server) pointRegistered(ctx context.Context, o domainOrder) {
	d, err := s.store.BoughtDomain(o.TeamID, o.Domain)
	if err != nil {
		s.log.ErrorContext(ctx, "domains: a registered domain could not be read to point it; the sweep points it", "order_id", o.ID, "err", err)
		return
	}
	if err := s.pointBought(ctx, d); err != nil {
		s.pointMiss.note(d.Name, d.StackID+"/"+d.AppID, s.now())
		s.log.WarnContext(ctx, "domains: a registered domain is not pointed at its app yet; the sweep tries again", "order_id", o.ID, "err", errText(err))
	}
}

// sweepPointDomains is SweepDomains' step e: every bought domain with an
// app that is not pointed yet is pointed. One unpointed for more than
// domainPointStuckAfter raises problemDomainPointStuck; pointing it clears
// the problem.
func (s *Server) sweepPointDomains(ctx context.Context, now time.Time) error {
	ds, err := s.store.UnpointedBought(domainSweepBatch)
	if err != nil {
		return err
	}
	for _, d := range ds {
		if ctx.Err() != nil {
			return nil
		}
		func() {
			sctx, cancel := context.WithTimeout(ctx, domainSweepBound)
			defer cancel()
			err := s.pointBought(sctx, d)
			if err == nil {
				return
			}
			since := s.pointMiss.note(d.Name, d.StackID+"/"+d.AppID, now)
			s.log.WarnContext(ctx, "domains: a bought domain is not pointed at its app yet; the next sweep tries again", "team_id", d.TeamID, "err", errText(err))
			if now.Sub(since) > domainPointStuckAfter {
				s.raiseProblem(ctx, domainPointKey(d.Name), problemDomainPointStuck, d.TeamID,
					fmt.Sprintf("%s has not pointed at its app (workspace %s, app %s) since %s: %s. The sweep keeps trying every few minutes.",
						d.Name, d.StackID, d.AppID, since.UTC().Format("2 Jan 2006 15:04 UTC"), capLen(errText(err), 300)))
			}
		}()
	}
	return nil
}

// --- the words ---

// Bought domain words (spec §6.5).
func domainSettingUpLine(name string) string {
	return "We're registering " + name + " and pointing it at your app. This usually takes a few minutes."
}

// domainPointerLeftText is why a bought domain is not pointed: who chose
// its app (or bought it) left the team. It is kept as its point error.
const domainPointerLeftText = "The person who chose this domain's app is no longer on your team, so its app wasn't changed. Choose its app again to point it."

func domainNoAppLine(name string) string {
	return name + " isn't pointing at an app. Choose one."
}

func domainRefundedNotice(name string) string {
	return "We couldn't register " + name + ", so we refunded your payment in full. Refunds take 5 to 10 days to show on your card."
}

// domainWords is the status and line a customer sees for a domain: o is
// its order while there is no bought domain yet, d the bought domain, and
// issued whether its certificate answers. A refunding or refunded order
// has no status: /domains shows the refund notice instead.
func domainWords(o *domainOrder, d *boughtDomain, issued bool) (status, line string) {
	switch {
	case d != nil && d.LapsedAt != nil:
		return domainExpiredWord, domainExpiredLine(*d)
	case d != nil && d.AutoRenew && d.RenewFailures > 0 && d.RenewError == renewFailPayment:
		return shownLabel(shownNeedsInput), domainRenewPaymentLine(d.ExpiresAt)
	case d != nil && (d.StackID == "" || d.AppID == ""):
		return shownLabel(shownNeedsInput), domainNoAppLine(d.Name)
	case d != nil && d.PointedAt == nil && d.PointError == domainPointerLeftText:
		return shownLabel(shownNeedsInput), domainPointerLeftText
	case d != nil && (d.PointedAt == nil || !issued):
		return shownLabel(shownSettingUp), domainSettingUpLine(d.Name)
	case d != nil:
		return shownLabel(shownRunning), ""
	case o == nil:
		return "", ""
	case o.State == domainPaid || o.State == domainRegistering || o.State == domainRegistered:
		return shownLabel(shownSettingUp), domainSettingUpLine(o.Domain)
	}
	return "", ""
}

// shownOfLabel is the shown state of one of shownLabel's words, for the dot.
func shownOfLabel(label string) string {
	if label == domainExpiredWord {
		return shownStopped
	}
	for _, st := range []string{shownRunning, shownSettingUp, shownNeedsInput, shownStopped} {
		if shownLabel(st) == label {
			return st
		}
	}
	return shownSettingUp
}

// boughtRow is one domain on /domains.
type boughtRow struct {
	Name, Href, Word, Class, Line string
}

// domainCertBound bounds the certificate checks of one /domains view.
const domainCertBound = 3 * time.Second

// boughtIssued is whether each pointed domain in ds answers with its
// certificate: cached answers first, then at most maxProbesPerView probes,
// all within domainCertBound.
func (s *Server) boughtIssued(ctx context.Context, ds []boughtDomain) []bool {
	out := make([]bool, len(ds))
	now := s.now()
	ctx, cancel := context.WithTimeout(ctx, domainCertBound)
	defer cancel()
	var wg sync.WaitGroup
	probes := 0
	for i, d := range ds {
		if d.PointedAt == nil || d.AppID == "" {
			continue
		}
		if issued, ok := s.certs.get(d.Name, now); ok {
			out[i] = issued
			continue
		}
		if probes >= maxProbesPerView {
			continue
		}
		probes++
		wg.Go(func() {
			issued := s.certIssued(ctx, d.Name)
			s.certs.put(d.Name, issued, now)
			out[i] = issued
		})
	}
	wg.Wait()
	return out
}

// shopRows fills v with the team's bought domains and open orders, and
// returns the refund notices of D14.
func (s *Server) shopRows(ctx context.Context, teamID int64, v *shopView) []string {
	bought, err := s.store.TeamBoughtDomains(teamID)
	if err != nil {
		panic(err)
	}
	issued := s.boughtIssued(ctx, bought)
	for i := range bought {
		d := &bought[i]
		word, line := domainWords(nil, d, issued[i])
		v.Bought = append(v.Bought, boughtRow{Name: d.Name, Href: "/domains/" + d.Name, Word: word,
			Class: stClass(shownOfLabel(word)), Line: line})
	}
	orders, err := s.store.TeamDomainOrders(teamID, s.now().Add(-14*24*time.Hour))
	if err != nil {
		panic(err)
	}
	var notices []string
	for i := range orders {
		o := &orders[i]
		if o.State == domainRefunding || o.State == domainRefunded {
			notices = append(notices, domainRefundedNotice(o.Domain))
			continue
		}
		if word, line := domainWords(o, nil, false); word != "" {
			v.Bought = append(v.Bought, boughtRow{Name: o.Domain, Word: word, Class: stClass(shownOfLabel(word)), Line: line})
		}
	}
	return notices
}

// --- the domain page ---

// domainView is GET /domains/{name}.
type domainView struct {
	Name, Word, Class, Line string
	// App is the app it points at, "" for none, AppHref its page and
	// Workspace its workspace.
	App, AppHref, Workspace string
	Expires                 string
	// Renewal is its renewal in words (renewalLine), AutoRenew whether it
	// renews on its own, and UpdateCard whether its renewal waits for a
	// new payment method.
	Renewal    string
	AutoRenew  bool
	UpdateCard bool
	// CanToggle is whether auto-renew may be changed (not once it can no
	// longer be renewed).
	CanToggle bool
	Groups    []appGroup
	Current   string
}

// teamBought is the request's team's bought domain named in the path, or
// false after a 404.
func (s *Server) teamBought(w http.ResponseWriter, r *http.Request) (boughtDomain, bool) {
	name := strings.ToLower(strings.TrimSuffix(r.PathValue("name"), "."))
	d, err := s.store.BoughtDomain(stateOf(r).member.TeamID, name)
	if errors.Is(err, ErrNotFound) {
		s.notFound(w)
		return d, false
	}
	if err != nil {
		panic(err)
	}
	return d, true
}

// domainPage is GET /domains/{name}.
func (s *Server) domainPage(w http.ResponseWriter, r *http.Request) {
	d, ok := s.teamBought(w, r)
	if !ok {
		return
	}
	s.renderDomain(w, r, http.StatusOK, d, nil, "", "")
}

// renderDomain draws the domain page of d. apps are the team's app
// choices, read again when nil.
func (s *Server) renderDomain(w http.ResponseWriter, r *http.Request, status int, d boughtDomain, apps []appChoice, notice, errMsg string) {
	st := stateOf(r)
	if apps == nil {
		apps = s.teamAppChoices(r.Context(), st.member.TeamID)
	}
	word, line := domainWords(nil, &d, s.boughtIssued(r.Context(), []boughtDomain{d})[0])
	v := &domainView{Name: d.Name, Word: word, Class: stClass(shownOfLabel(word)), Line: line,
		Expires: d.ExpiresAt.Format(domainDateLayout), Renewal: renewalLine(d, s.now()), AutoRenew: d.AutoRenew,
		UpdateCard: d.AutoRenew && d.RenewFailures > 0 && d.RenewError == renewFailPayment && d.LapsedAt == nil,
		CanToggle:  canToggleRenew(d, s.now()), Groups: groupApps(apps)}
	if s.renewalPaidFor(d.Name) {
		v.Renewal = domainPaidFinishes + " Registered until " + d.ExpiresAt.Format(domainDateLayout) + " until then."
		v.UpdateCard = false
	}
	if d.StackID != "" && d.AppID != "" {
		v.Current = d.StackID + "/" + d.AppID
		v.App = "Your app"
		for _, a := range apps {
			if a.Value == v.Current {
				v.App, v.AppHref, v.Workspace = a.App, a.Href, a.Workspace
			}
		}
	}
	s.render(w, status, "domain", page{Title: d.Name, Account: st.account, CSRF: st.session.CSRF, TeamAdmin: true,
		Notice: notice, Error: errMsg, Bought: v})
}

// domainSetApp is POST /domains/{name}/app: point the domain at another
// of the team's apps, or at none (D12). The old app gives the name up
// first; if it cannot, nothing changes. A new app is pointed at once,
// within domainInlineBound, and otherwise by the sweep.
func (s *Server) domainSetApp(w http.ResponseWriter, r *http.Request) {
	d, ok := s.teamBought(w, r)
	if !ok {
		return
	}
	st := stateOf(r)
	ctx := r.Context()
	apps := s.teamAppChoices(ctx, st.member.TeamID)
	app := r.PostFormValue("app")
	var choice *appChoice
	for i := range apps {
		if apps[i].Value == app {
			choice = &apps[i]
		}
	}
	if app != "" && choice == nil {
		s.renderDomain(w, r, http.StatusBadRequest, d, apps, "", "Choose one of your apps, or No app. Nothing was changed.")
		return
	}
	stack, appID := "", ""
	if choice != nil {
		stack, appID = choice.StackID, choice.AppID
	}
	if stack == d.StackID && appID == d.AppID {
		if choice == nil || d.PointedAt != nil || d.PointError != domainPointerLeftText {
			s.renderDomain(w, r, http.StatusOK, d, apps, "Nothing was changed.", "")
			return
		}
		// The same app again, after who chose it left the team: it is
		// pointed as this admin now.
		if err := s.store.SetBoughtPointer(d.TeamID, d.Name, st.account.ID); errors.Is(err, ErrNotFound) {
			s.notFound(w)
			return
		} else if err != nil {
			panic(err)
		}
		s.audit(st.account.ID, "domain_target", "domain "+d.Name+" stack "+stack+" app "+appID)
		d.PointError, d.PointedBy = "", st.account.ID
		s.pointChosen(w, r, d, apps, choice, "")
		return
	}
	note, errMsg, status := s.releaseBought(ctx, r, d)
	if errMsg != "" {
		s.renderDomain(w, r, status, d, apps, "", errMsg)
		return
	}
	if err := s.store.SetBoughtTarget(d.TeamID, d.Name, stack, appID, st.account.ID); errors.Is(err, ErrNotFound) {
		s.notFound(w)
		return
	} else if err != nil {
		panic(err)
	}
	s.audit(st.account.ID, "domain_target", "domain "+d.Name+" stack "+stack+" app "+appID)
	d.StackID, d.AppID, d.PointedAt, d.PointError, d.PointedBy = stack, appID, nil, "", st.account.ID
	if choice == nil {
		s.pointDone(ctx, d.Name)
		s.renderDomain(w, r, http.StatusOK, d, apps, strings.TrimSpace(d.Name+" isn't pointing at an app now. "+note), "")
		return
	}
	s.pointChosen(w, r, d, apps, choice, note)
}

// pointChosen points d at choice, its app now, within domainInlineBound,
// and draws the domain page; the sweep goes on with what is left.
func (s *Server) pointChosen(w http.ResponseWriter, r *http.Request, d boughtDomain, apps []appChoice, choice *appChoice, note string) {
	ctx := r.Context()
	stack, appID := choice.StackID, choice.AppID
	pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), domainInlineBound)
	err := s.pointBought(pctx, d)
	cancel()
	if cur, rerr := s.store.BoughtDomain(d.TeamID, d.Name); rerr == nil {
		d = cur
	}
	var step *domainStepError
	switch {
	case err == nil:
		s.renderDomain(w, r, http.StatusOK, d, apps, strings.TrimSpace(d.Name+" points at "+choice.Label+". Its certificate follows within a few minutes. "+note), "")
	case errors.Is(err, errPointLater) || errors.As(err, &step):
		s.pointMiss.note(d.Name, stack+"/"+appID, s.now())
		s.renderDomain(w, r, http.StatusOK, d, apps, strings.TrimSpace(d.Name+" is saved and will point at "+choice.Label+" within a few minutes. "+note), "")
	default:
		// Only checkDomain's own sentence is shown; anything else (a
		// registrar's or the store's words) is logged, never drawn.
		s.pointMiss.note(d.Name, stack+"/"+appID, s.now())
		s.log.WarnContext(ctx, "domains: a bought domain could not be pointed at the app chosen", "team_id", d.TeamID, "err", errText(err))
		why := ""
		var refusal pointRefusal
		if errors.As(err, &refusal) {
			why = " " + sentence(string(refusal))
		}
		s.renderDomain(w, r, http.StatusOK, d, apps, "", "Your choice is saved, but "+d.Name+" can't point at "+choice.Label+" yet."+why+" We try again every few minutes.")
	}
}

// releaseBought takes the bought domain d off the app it points at, when
// that app lists it. errMsg, with its status, says why it could not, and
// then nothing changed; note is a line for the page when the app gives the
// name up at its next deploy.
func (s *Server) releaseBought(ctx context.Context, r *http.Request, d boughtDomain) (note, errMsg string, status int) {
	if d.StackID == "" || d.AppID == "" {
		return "", "", 0
	}
	in, err := s.store.Install(d.TeamID, d.StackID)
	if errors.Is(err, ErrNotFound) {
		return "", "", 0
	}
	if err != nil {
		panic(err)
	}
	c, ok := s.installClient(&in)
	if !ok {
		return "", keyUnreadable + " Nothing was changed.", http.StatusConflict
	}
	// The old app's deploy without the name is the admin's change.
	actx := client.WithActing(client.WithoutActing(ctx), s.actingFor(r, &in))
	gctx, cancel := context.WithTimeout(actx, 3*gatewayTimeout)
	defer cancel()
	apps, err := c.ListApps(gctx)
	if err != nil {
		_, msg := s.appGatewayProblem(r, &in, err)
		return "", msg + " Nothing was changed.", http.StatusBadGateway
	}
	i := slices.IndexFunc(apps, func(a gateway.App) bool { return a.ID == d.AppID })
	if i < 0 || !slices.Contains(apps[i].ExtraHosts, d.Name) {
		return "", "", 0
	}
	a := apps[i]
	if msg := s.domainLimit(&in, d.Name, false); msg != "" {
		return "", msg, http.StatusTooManyRequests
	}
	ch := s.domainChangeOf(r, &in, c, a)
	ch.Hosts = slices.DeleteFunc(slices.Clone(a.ExtraHosts), func(h string) bool { return h == d.Name })
	ch.Host, ch.Change = d.Name, "remove"
	_, _, err = s.applyDomainChange(gctx, ch)
	var step *domainStepError
	switch {
	case err == nil:
		return "", "", 0
	case errors.As(err, &step) && step.Step == "save":
		status, msg, ok := appStoppedProblem(step.Err, a.Name)
		if !ok {
			status, msg = s.appGatewayProblem(r, &in, step.Err)
		}
		return "", msg + " Nothing was changed.", status
	case errors.As(err, &step):
		// The name is off the app's list; its deploy follows later.
		s.log.WarnContext(ctx, "domains: a bought domain was taken off its old app, which was not deployed again", "install_id", in.ID, "err", errText(err))
		return a.Name + " stops answering at " + d.Name + " at its next deploy.", "", 0
	default:
		s.log.WarnContext(ctx, "domains: a bought domain could not be taken off its old app", "install_id", in.ID, "err", errText(err))
		return "", gatewayReadProblem(err) + " Nothing was changed.", http.StatusBadGateway
	}
}
