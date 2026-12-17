package console

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/idna"

	"github.com/hatch-work/hatchyard/internal/registrar"
	"github.com/hatch-work/hatchyard/internal/stripe"
)

// DomainsConfig turns on domain buying: team admins buy a domain through
// Stripe Checkout, and the console registers it with the registrar. nil
// means domain buying is off: no domain route is registered and there is no
// Domains link. It needs billing, because every domain is paid for through
// Stripe.
type DomainsConfig struct {
	// Registrar calls the registrar with the user
	// HATCHYARD_CONSOLE_REGISTRAR_USER and the token in the file
	// HATCHYARD_CONSOLE_REGISTRAR_TOKEN_FILE names. It uses the registrar's
	// sandbox unless HATCHYARD_CONSOLE_REGISTRAR_SANDBOX=false.
	Registrar *registrar.Client
}

// checkDomains refuses a domain buying setup the console cannot serve.
// Domains are paid for through Stripe, so they need billing, and the two
// must agree on real money: a live Stripe key with the registrar's sandbox
// would take real payments for domains that are never registered, and a
// test key with the live registrar would register real domains nobody paid
// for.
func checkDomains(d *DomainsConfig, b *BillingConfig) error {
	if d.Registrar == nil {
		return errors.New("domain buying needs HATCHYARD_CONSOLE_REGISTRAR_USER and HATCHYARD_CONSOLE_REGISTRAR_TOKEN_FILE")
	}
	if b == nil {
		return errors.New("domain buying takes payment through Stripe, so it needs billing: set the Stripe key (HATCHYARD_CONSOLE_STRIPE_KEY_FILE or HATCHYARD_CONSOLE_STRIPE_KEY) and the webhook signing secret (HATCHYARD_CONSOLE_STRIPE_WEBHOOK_SECRET_FILE or HATCHYARD_CONSOLE_STRIPE_WEBHOOK_SECRET), or turn domain buying off")
	}
	live := b.Stripe != nil && b.Stripe.Live()
	switch {
	case live && d.Registrar.Sandbox():
		return errors.New("billing takes real payments (a live Stripe key) but the registrar is its sandbox, so paid domains would never be registered: set HATCHYARD_CONSOLE_REGISTRAR_SANDBOX=false, or use a Stripe test key")
	case !live && !d.Registrar.Sandbox():
		return errors.New("the registrar is live (HATCHYARD_CONSOLE_REGISTRAR_SANDBOX=false) but billing uses a Stripe test key, so real domains would be registered without real payment: use a live Stripe key (sk_live_ or rk_live_), or set HATCHYARD_CONSOLE_REGISTRAR_SANDBOX=true")
	}
	return nil
}

// domainsOn reports whether domain buying is on.
func (s *Server) domainsOn() bool { return s.domains != nil }

// domainPriceCents is what a customer pays for a domain the registrar
// charges costCents for: the cost plus 20% or $5, whichever is more, then
// rounded up to the next whole dollar less one cent ($15.99, $31.99). It is
// Hatch's formula, in whole cents so no rounding drifts.
func domainPriceCents(costCents int64) int64 {
	withMarkup := costCents + max(500, ceilDiv(costCents*20, 100))
	return ceilDiv(withMarkup, 100)*100 - 1
}

// ceilDiv is a/b rounded up, for a >= 0 and b > 0.
func ceilDiv(a, b int64) int64 { return (a + b - 1) / b }

// Domain search limits (D15): 30 searches per team in any 10 minutes, and
// at most 10 priced names shown.
const (
	domainSearchesPerWindow = 30
	domainSearchWindow      = 10 * time.Minute
	domainOffersShown       = 10
)

func newDomainSearchLimit() *keyLimit {
	return &keyLimit{w: newWindow(domainSearchesPerWindow, domainSearchWindow)}
}

// Domain buying's words (spec §6.5).
const (
	domainsTitle         = "Domains"
	domainsIntro         = "Buy a domain for your apps. We register it, point it at the app you choose and keep its certificate up to date."
	domainSearchBusy     = "Too many searches. Wait a few minutes and try again."
	domainSearchNone     = "No names like that are free. Try another word or ending."
	domainSearchDown     = "Domain search isn't answering right now. Try again in a few minutes."
	domainNeedsPlan      = "Choose a hosting plan before buying a domain."
	domainPaymentsOff    = "Payments can't be taken right now. Nothing was charged."
	domainCancelled      = "Nothing was charged."
	domainConfirming     = "Your payment is being confirmed. We register the domain as soon as it goes through; you can leave this page."
	domainRegistryNote   = "The registry needs these. We hide them from public lookups where the ending allows it."
	domainStripeNote     = "Payments are handled by Stripe. We never see your card number."
	domainRenewCardNote  = "Renewals are charged to your team's billing card, or this card if there's none."
	domainBuyTitlePrefix = "Buy "
)

// domainCantBuy is the refusal of a name that is not sold here.
func domainCantBuy(name string) string { return name + " can't be bought here. Try another name." }

// domainBusyText is the refusal of a name someone else is buying or owns.
func domainBusyText(name string) string {
	return "Someone is already buying " + name + ", or it is taken. Try another name."
}

// domainPriceMoved is D9's notice: the price changed since the admin saw it.
func domainPriceMoved(name string, cents int64) string {
	return "The price of " + name + " is now " + dollars(cents) + " a year. Check it and continue."
}

// domainTermNotSold is the refusal of a term the registrar does not sell
// for a name's ending.
func domainTermNotSold(name string, years int) string {
	return name + " can't be registered for " + yearsWord(years) + ". Choose fewer years."
}

// errNotSold is a name the console does not sell: premium, with no
// one-year price, or not a name the registrar takes. errTermNotSold is a
// longer term the registrar does not sell for the name.
var (
	errNotSold     = errors.New("domain not sold")
	errTermNotSold = errors.New("domain not sold for that many years")
)

// domainOffer is a name the console sells for Years (1 when not chosen
// yet): CostCents is what the registrar charges for the whole term, and
// PriceCents what the team pays a year. The team pays Years × PriceCents.
type domainOffer struct {
	Name                  string
	Years                 int
	CostCents, PriceCents int64
	// RenewCents is what the team pays a year to renew it (0 when not
	// known). OnlyTerm offers only Years: its price was quoted for that
	// term alone.
	RenewCents int64
	OnlyTerm   bool
}

// TotalCents is what the team pays for the whole term.
func (o domainOffer) TotalCents() int64 { return int64(max(o.Years, 1)) * o.PriceCents }

// termPriceCents is what the team pays a year for a term of years the
// registrar charges costCents for in all: the yearly cost rounded up,
// priced as domainPriceCents. One year is domainPriceCents(costCents).
// Name.com's getPricing gives purchasePrice and renewalPrice as the total
// for the years asked (its API reference: "the total renewal cost for the
// requested years"), so costCents is a whole term's cost.
func termPriceCents(costCents int64, years int) int64 {
	return domainPriceCents(ceilDiv(costCents, int64(max(years, 1))))
}

// offerOf is a's one-year offer, or false when a is not sold here.
func offerOf(a registrar.Availability) (domainOffer, bool) {
	if !a.Purchasable || a.Premium || !a.Purchase.OK() || a.Purchase.Cents <= 0 {
		return domainOffer{}, false
	}
	return domainOffer{Name: a.Domain, Years: 1, CostCents: a.Purchase.Cents, PriceCents: domainPriceCents(a.Purchase.Cents)}, true
}

// asciiDomain is a typed name cleaned as cleanDomain does, in punycode, or
// false when it cannot be a domain.
func asciiDomain(raw string) (string, bool) {
	name, err := idna.Lookup.ToASCII(cleanDomain(raw))
	if err != nil || len(name) > 253 || !strings.Contains(name, ".") {
		return "", false
	}
	return name, true
}

// zoneAllowed reports whether name may be bought: never the workspace
// domain or the console's own name, a name under either, or a parent of
// either, because the registrar would then hold DNS the console relies on.
func (s *Server) zoneAllowed(name string) bool {
	name = strings.TrimSuffix(strings.ToLower(name), ".")
	if name == "" {
		return false
	}
	var own []string
	if d := s.workspaceDomain(); d != "" {
		own = append(own, d)
	}
	if u, err := url.Parse(s.publicURL); err == nil && u.Hostname() != "" {
		own = append(own, u.Hostname())
	}
	for _, z := range own {
		z = strings.TrimSuffix(strings.ToLower(z), ".")
		if name == z || strings.HasSuffix(name, "."+z) || strings.HasSuffix(z, "."+name) {
			return false
		}
	}
	return true
}

// searchDomains is what the registrar offers for q, priced: for a query
// with a dot, that name first (Check), then names like it (Search). Only
// names the console sells and nobody holds or is buying are kept, at most
// domainOffersShown. An error is the registrar not answering; a query the
// registrar refuses is no names.
func (s *Server) searchDomains(ctx context.Context, q string) ([]domainOffer, error) {
	reg := s.domains.Registrar
	var found []registrar.Availability
	keyword := strings.ToLower(strings.TrimSpace(q))
	if strings.Contains(keyword, ".") {
		name, ok := asciiDomain(keyword)
		if !ok {
			return nil, nil
		}
		keyword = name
		res, err := reg.Check(ctx, []string{name})
		if err != nil {
			return nil, ignoreRefusal(err)
		}
		found = append(found, res...)
	} else if a, err := idna.Lookup.ToASCII(keyword); err == nil {
		keyword = a
	}
	res, err := reg.Search(ctx, keyword)
	if err != nil {
		return nil, ignoreRefusal(err)
	}
	found = append(found, res...)
	var offers []domainOffer
	var names []string
	seen := map[string]bool{}
	for _, a := range found {
		o, ok := offerOf(a)
		if !ok || seen[o.Name] || !s.zoneAllowed(o.Name) {
			continue
		}
		seen[o.Name] = true
		offers = append(offers, o)
		names = append(names, o.Name)
	}
	taken, err := s.store.TakenDomains(names)
	if err != nil {
		return nil, err
	}
	out := offers[:0]
	for _, o := range offers {
		if !taken[o.Name] && len(out) < domainOffersShown {
			out = append(out, o)
		}
	}
	return out, nil
}

// ignoreRefusal is nil for the registrar's definitive refusal of a query
// (it is no names), and err for anything that may pass later.
func ignoreRefusal(err error) error {
	if registrar.CodeOf(err) != "" {
		return nil
	}
	return err
}

// quoteDomain is the price of name for years now. errNotSold for a
// premium name, or one the registrar refuses to price or has no price for;
// errTermNotSold when that is so only for more than one year.
func (s *Server) quoteDomain(ctx context.Context, name string, years int) (domainOffer, error) {
	notSold := errNotSold
	if years > 1 {
		notSold = errTermNotSold
	}
	p, err := s.domains.Registrar.Pricing(ctx, name, years)
	if err != nil {
		if registrar.CodeOf(err) != "" {
			return domainOffer{}, notSold
		}
		return domainOffer{}, err
	}
	if p.Premium {
		return domainOffer{}, errNotSold
	}
	if !p.Purchase.OK() || p.Purchase.Cents <= 0 {
		return domainOffer{}, notSold
	}
	offer := domainOffer{Name: name, Years: years, CostCents: p.Purchase.Cents, PriceCents: termPriceCents(p.Purchase.Cents, years)}
	if p.Renewal.OK() && p.Renewal.Cents > 0 {
		offer.RenewCents = termPriceCents(p.Renewal.Cents, years)
	}
	return offer, nil
}

// appChoice is an app a bought domain may point at. StackID is the
// console's install row id (D4); Value is "<StackID>/<AppID>". App is the
// app's name as the Apps page shows it, Workspace its workspace's, Href
// the app's page, and Label both together for a sentence.
type appChoice struct {
	Value, Label, StackID, AppID string
	App, Workspace, Href         string
}

// appGroup is a workspace's apps, for a picker's option group.
type appGroup struct {
	Workspace string
	Apps      []appChoice
}

// groupApps groups apps by workspace, in order.
func groupApps(apps []appChoice) []appGroup {
	var out []appGroup
	for _, a := range apps {
		if n := len(out); n > 0 && out[n-1].Workspace == a.Workspace && out[n-1].Apps[0].StackID == a.StackID {
			out[n-1].Apps = append(out[n-1].Apps, a)
			continue
		}
		out = append(out, appGroup{Workspace: a.Workspace, Apps: []appChoice{a}})
	}
	return out
}

// teamAppChoices are the apps on the team's installs that have a name of
// their own (not one made from an IP). An install that does not answer
// within gatewayTimeout is left out.
func (s *Server) teamAppChoices(ctx context.Context, teamID int64) []appChoice {
	ins, err := s.store.ListInstalls(teamID)
	if err != nil {
		s.log.ErrorContext(ctx, "domains: the team's workspaces could not be read", "team_id", teamID, "err", err)
		return nil
	}
	per := make([][]appChoice, len(ins))
	var wg sync.WaitGroup
	for i := range ins {
		in := &ins[i]
		if _, ipBased := stackDomainOf(in.URL); ipBased {
			continue
		}
		c, ok := s.installClient(in)
		if !ok {
			continue
		}
		wg.Go(func() {
			cctx, cancel := context.WithTimeout(ctx, gatewayTimeout)
			defer cancel()
			apps, err := c.ListApps(cctx)
			if err != nil {
				s.log.InfoContext(ctx, "domains: a workspace did not list its apps, so they are not offered", "install_id", in.ID, "err", errText(err))
				return
			}
			for _, a := range apps {
				if appGone(a.State) {
					continue
				}
				name, ws := shorten(a.Name), shorten(in.Name)
				per[i] = append(per[i], appChoice{Value: in.ID + "/" + a.ID, Label: name + " (" + ws + ")", StackID: in.ID, AppID: a.ID,
					App: name, Workspace: ws, Href: "/installs/" + in.ID + "/apps/" + a.ID})
			}
		})
	}
	wg.Wait()
	var out []appChoice
	for _, p := range per {
		out = append(out, p...)
	}
	return out
}

// shopView is GET /domains: the team's bought domains and the search.
type shopView struct {
	Query    string
	Searched bool
	Offers   []offerRow
	Bought   []boughtRow
	// Refunds are the notices of D14, one per refunded order.
	Refunds  []string
	Unplaced bool
}

// offerRow is one search result: "example.com — $14.99 a year [Buy]".
type offerRow struct {
	Name, Price, BuyHref string
}

// buyView is the page before payment for one domain. Price is the yearly
// price shown (ShownCents), Terms the years the admin may choose.
type buyView struct {
	Name       string
	Price      string
	ShownCents int64
	Terms      []termOption
	Apps       []appChoice
	Groups     []appGroup
	App        string
	Contact    registrar.Contact
	RegNote    string
	StripeNote string
	CardNote   string
	// Renews is the yearly renewal price ("" when not known).
	Renews string
}

// domainsPage is GET /domains. Stripe's cancel address comes back here
// with ?cancelled=1.
func (s *Server) domainsPage(w http.ResponseWriter, r *http.Request) {
	notice := ""
	switch {
	case r.URL.Query().Get("cancelled") == "1":
		notice = domainCancelled
	case r.URL.Query().Get("confirming") == "1":
		notice = domainConfirming
	}
	s.renderShop(w, r, http.StatusOK, &shopView{}, notice, "")
}

// renderShop draws /domains with the team's bought domains and open
// orders filled in, each with its status (domainWords), and the notice of
// each recent refund (D14).
func (s *Server) renderShop(w http.ResponseWriter, r *http.Request, status int, v *shopView, notice, errMsg string) {
	st := stateOf(r)
	v.Refunds = s.shopRows(r.Context(), st.member.TeamID, v)
	s.render(w, status, "domains", page{Title: domainsTitle, Account: st.account, CSRF: st.session.CSRF, TeamAdmin: true,
		Notice: notice, Error: errMsg, Message: domainsIntro, Shop: v})
}

// domainSearch is GET /domains/search?q=.
func (s *Server) domainSearch(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	st := stateOf(r)
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if len(q) > 253 {
		q = q[:253]
	}
	if q == "" {
		seeOther(w, "/domains")
		return
	}
	v := &shopView{Query: q}
	if !s.domainSearches.take(st.member.TeamID, s.now()) {
		s.renderShop(w, r, http.StatusTooManyRequests, v, "", domainSearchBusy)
		return
	}
	offers, err := s.searchDomains(ctx, q)
	if err != nil {
		s.log.WarnContext(ctx, "domains: the registrar did not answer a search", "team_id", st.member.TeamID, "err", err)
		s.renderShop(w, r, http.StatusBadGateway, v, "", domainSearchDown)
		return
	}
	v.Searched = true
	for _, o := range offers {
		v.Offers = append(v.Offers, offerRow{Name: o.Name, Price: dollars(o.PriceCents) + " a year",
			BuyHref: "/domains/buy?name=" + url.QueryEscape(o.Name)})
	}
	s.renderShop(w, r, http.StatusOK, v, "", "")
}

// domainBuyPage is GET /domains/buy?name=: the price, the app to point at
// and the registrant, before payment.
func (s *Server) domainBuyPage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	st := stateOf(r)
	raw := r.URL.Query().Get("name")
	name, ok := asciiDomain(raw)
	if !ok || !s.zoneAllowed(name) {
		s.message(w, http.StatusBadRequest, "Not sold here", domainCantBuy(shorten(cmp.Or(name, cleanDomain(raw)))))
		return
	}
	if s.refuseUnplaced(w, r) {
		return
	}
	offer, err := s.quoteDomain(ctx, name, 1)
	switch {
	case errors.Is(err, errNotSold):
		s.message(w, http.StatusBadRequest, "Not sold here", domainCantBuy(name))
		return
	case err != nil:
		s.log.WarnContext(ctx, "domains: the registrar did not price a name", "team_id", st.member.TeamID, "err", err)
		s.message(w, http.StatusBadGateway, "Domain search isn't answering", domainSearchDown)
		return
	}
	s.renderBuy(w, r, http.StatusOK, offer, s.teamAppChoices(ctx, st.member.TeamID), "", registrar.Contact{}, "", "")
}

// refuseUnplaced answers D2's refusal, and reports true, when the team has
// no hosting plan yet.
func (s *Server) refuseUnplaced(w http.ResponseWriter, r *http.Request) bool {
	unplaced, err := s.teamUnplaced(stateOf(r).member.TeamID)
	if err != nil {
		panic(err)
	}
	if unplaced {
		s.renderShop(w, r, http.StatusConflict, &shopView{Unplaced: true}, "", domainNeedsPlan)
	}
	return unplaced
}

// renderBuy draws the page before payment for offer.
func (s *Server) renderBuy(w http.ResponseWriter, r *http.Request, status int, offer domainOffer, apps []appChoice, app string, c registrar.Contact, notice, errMsg string) {
	st := stateOf(r)
	w.Header().Set("Content-Security-Policy", domainsCSP)
	s.render(w, status, "domains_buy", page{Title: domainBuyTitlePrefix + offer.Name, Account: st.account, CSRF: st.session.CSRF,
		TeamAdmin: true, Notice: notice, Error: errMsg,
		Buy: &buyView{Name: offer.Name, Price: dollars(offer.PriceCents), ShownCents: offer.PriceCents, Terms: termsOf(offer),
			Apps: apps, Groups: groupApps(apps), App: app, Renews: renewsWord(offer.RenewCents),
			Contact: c, RegNote: domainRegistryNote, StripeNote: domainStripeNote, CardNote: domainRenewCardNote}})
}

// termsOf is the terms offer's page offers: only its own when its price
// was quoted for that term alone, so every label is its own quote.
func termsOf(offer domainOffer) []termOption {
	all := termOptions(offer.PriceCents, offer.Years)
	if !offer.OnlyTerm {
		return all
	}
	for _, t := range all {
		if t.Selected {
			return []termOption{t}
		}
	}
	return all
}

// renewsWord is a yearly renewal price for the buy page, "" when not known.
func renewsWord(cents int64) string {
	if cents <= 0 {
		return ""
	}
	return dollars(cents) + " a year"
}

// domainsCSP is the policy of the page whose form ends at Stripe.
var domainsCSP = cspWith("https://checkout.stripe.com")

// contactOf is the registrant the buy form posted.
func contactOf(r *http.Request) registrar.Contact {
	f := func(k string) string { return capLen(r.PostFormValue(k), 200) }
	return registrar.Contact{FirstName: f("first_name"), LastName: f("last_name"), Organization: f("organization"),
		Email: f("email"), Phone: f("phone"), Address1: f("address1"), Address2: f("address2"), City: f("city"),
		State: f("state"), PostalCode: f("postal_code"), Country: f("country")}
}

// domainCheckout is POST /domains/checkout: the server's own quote, a
// pending order holding the sealed registrant, a payment-mode Checkout
// Session, then 303 to Stripe. The price charged is always the one quoted
// here and stored on the order; the form's shown_cents is only compared
// (D9). Nothing is charged before Stripe's page, and every refusal says so.
func (s *Server) domainCheckout(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	st := stateOf(r)
	teamID := st.member.TeamID
	unplaced, err := s.teamUnplaced(teamID)
	if err != nil {
		panic(err)
	}
	if unplaced {
		s.renderShop(w, r, http.StatusConflict, &shopView{Unplaced: true}, "", domainNeedsPlan)
		return
	}
	raw := r.PostFormValue("name")
	name, ok := asciiDomain(raw)
	if !ok || !s.zoneAllowed(name) {
		s.message(w, http.StatusBadRequest, "Not sold here", domainCantBuy(shorten(cmp.Or(name, cleanDomain(raw)))))
		return
	}
	contact := contactOf(r)
	app := r.PostFormValue("app")
	shown, _ := strconv.ParseInt(r.PostFormValue("shown_cents"), 10, 64)
	years, yearsOK := parseYears(r.PostFormValue("years"))
	// Until the quote below, the page is drawn again at the price the
	// admin saw; that price is only ever shown, never charged.
	seen := domainOffer{Name: name, Years: max(years, 1), PriceCents: shown}
	apps := s.teamAppChoices(ctx, teamID)
	if !yearsOK {
		s.renderBuy(w, r, http.StatusBadRequest, seen, apps, app, contact, "", domainYearsInvalid)
		return
	}
	if contact, err = contact.Normalize(); err != nil {
		s.renderBuy(w, r, http.StatusBadRequest, seen, apps, app, contact, "", sentence(err.Error()))
		return
	}
	var choice *appChoice
	for i := range apps {
		if apps[i].Value == app {
			choice = &apps[i]
		}
	}
	if app != "" && choice == nil {
		s.renderBuy(w, r, http.StatusBadRequest, seen, apps, "", contact, "", "Choose one of your apps, or No app.")
		return
	}
	offer, err := s.quoteDomain(ctx, name, years)
	switch {
	case errors.Is(err, errNotSold):
		s.message(w, http.StatusBadRequest, "Not sold here", domainCantBuy(name))
		return
	case errors.Is(err, errTermNotSold):
		s.renderBuy(w, r, http.StatusBadRequest, domainOffer{Name: name, Years: 1, PriceCents: shown}, apps, app, contact, "", domainTermNotSold(name, years))
		return
	case err != nil:
		s.log.WarnContext(ctx, "domains: the registrar did not price a name at checkout; nothing was charged", "team_id", teamID, "err", err)
		s.message(w, http.StatusBadGateway, "Domain search isn't answering", domainSearchDown+" Nothing was charged.")
		return
	}
	if offer.PriceCents != shown {
		offer.OnlyTerm = true
		s.renderBuy(w, r, http.StatusConflict, offer, apps, app, contact, domainPriceMoved(name, offer.PriceCents), "")
		return
	}
	id, err := newRowID()
	if err != nil {
		panic(err)
	}
	customer, err := s.store.BillingCustomer(teamID)
	if errors.Is(err, ErrNotFound) {
		// An Enterprise team pays no plan, so it may have no customer yet.
		customer, err = s.newStripeCustomer(ctx, teamID, st.account.Email, "customer:dom:"+id)
	}
	if err != nil {
		s.log.ErrorContext(ctx, "domains: the team's Stripe customer could not be read or made", "team_id", teamID, "err", err)
		s.message(w, http.StatusServiceUnavailable, "Payments are unavailable", domainPaymentsOff)
		return
	}
	sealed, err := s.sealContact(id, contact)
	if err != nil {
		panic(err)
	}
	now := s.now()
	o := domainOrder{ID: id, TeamID: teamID, AccountID: st.account.ID, Kind: domainKindBuy, Domain: name, Years: offer.Years,
		CostCents: offer.CostCents, PriceCents: offer.TotalCents(), RenewPriceCents: offer.RenewCents, State: domainPendingPayment,
		SealedContact: sealed, CreatedAt: now, UpdatedAt: now}
	if choice != nil {
		o.StackID, o.AppID = choice.StackID, choice.AppID
	}
	switch err := s.store.CreateDomainOrder(o); {
	case errors.Is(err, ErrDomainBusy):
		s.message(w, http.StatusConflict, "Taken", domainBusyText(name))
		return
	case err != nil:
		panic(err)
	}
	team := strconv.FormatInt(teamID, 10)
	params := stripe.CheckoutSessionParams{
		Mode: "payment", Customer: customer, ClientReferenceID: id,
		SuccessURL: s.publicURL + "/domains/return?o=" + id,
		CancelURL:  s.publicURL + "/domains?cancelled=1",
		LineItems: []stripe.LineItem{{Quantity: int64(offer.Years), PriceData: &stripe.PriceData{Currency: "usd", UnitAmount: offer.PriceCents,
			ProductName: name + " (1 year)"}}},
		ExpiresAt:             now.Add(checkoutExpiry),
		Metadata:              map[string]string{"team_id": team, "domain_order_id": id},
		PaymentIntentMetadata: map[string]string{"domain_order_id": id},
		// The card is saved on the team's customer, so the domain's
		// renewals can charge it (domains_renew.go).
		SetupFutureUsage: "off_session",
	}
	cs, err := s.billing.Stripe.CreateCheckoutSession(ctx, params, id)
	if customerMissing(err) {
		// The stored customer was deleted in Stripe: make it again, once.
		s.log.WarnContext(ctx, "domains: the team's Stripe customer is gone; a new one is made", "team_id", teamID)
		if params.Customer, err = s.newStripeCustomer(ctx, teamID, st.account.Email, "customer:dom:"+id+":2"); err == nil {
			cs, err = s.billing.Stripe.CreateCheckoutSession(ctx, params, id+":2")
		}
	}
	if err == nil {
		if err = s.store.SetDomainOrderSession(id, cs.ID, s.now()); err != nil {
			err = errors.Join(errors.New("the Checkout Session could not be recorded, so it is not used"), err)
		}
	}
	if err != nil {
		s.log.ErrorContext(ctx, "domains: the Checkout Session could not be made; the order is closed and nothing was charged", "team_id", teamID, "order_id", id, "err", err)
		if _, xerr := s.store.ExpireDomainOrder(id, s.now()); xerr != nil {
			s.log.ErrorContext(ctx, "domains: an order whose checkout failed could not be closed", "order_id", id, "err", xerr)
		}
		s.message(w, http.StatusServiceUnavailable, "Payments are unavailable", domainPaymentsOff)
		return
	}
	s.audit(st.account.ID, "domain_checkout", "order "+id+" domain "+name+" years "+strconv.Itoa(o.Years)+" price "+strconv.FormatInt(o.PriceCents, 10))
	seeOther(w, cs.URL)
}

// domainReturn is GET /domains/return?o=<order>, Stripe's success address.
// It applies the session as the webhook would, so nobody waits for the
// webhook, then goes back to /domains.
func (s *Server) domainReturn(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	st := stateOf(r)
	o, err := s.store.DomainOrder(r.URL.Query().Get("o"))
	if errors.Is(err, ErrNotFound) || (err == nil && o.TeamID != st.member.TeamID) {
		s.notFound(w)
		return
	}
	if err != nil {
		panic(err)
	}
	next := "/domains"
	if o.State == domainPendingPayment && o.SessionID != "" {
		cs, err := s.billing.Stripe.GetCheckoutSession(ctx, o.SessionID)
		if err == nil {
			if cs.Status == "complete" && cs.PaymentStatus != "paid" {
				next = "/domains?confirming=1"
			}
			err = s.applyDomainCheckout(ctx, cs)
		}
		if err != nil {
			s.log.ErrorContext(ctx, "domains: the payment could not be applied on return; the webhook applies it", "order_id", o.ID, "err", err)
		}
	}
	seeOther(w, next)
}

// expireDomainCheckout closes the domain order of a Checkout Session that
// expired or whose delayed payment failed, so the name is free again.
func (s *Server) expireDomainCheckout(ctx context.Context, cs *stripe.CheckoutSession) error {
	o, err := s.store.DomainOrderBySession(cs.ID)
	if errors.Is(err, ErrNotFound) {
		s.log.InfoContext(ctx, "domains: a Checkout Session the console did not start was ignored", "session", cs.ID)
		return nil
	}
	if err != nil {
		return err
	}
	_, err = s.store.ExpireDomainOrder(o.ID, s.now())
	return err
}
