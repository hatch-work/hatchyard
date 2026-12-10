// Package registrar is the console's Name.com CORE API v1 client: availability
// and prices, registration in the customer's name, renewals, and the DNS
// records that point a domain at its app. The caller charges the customer
// first and passes what was charged as a ceiling (MaxCents); this package
// refuses to spend more, so a price rise fails the call instead of costing
// more. It talks to Name.com's sandbox unless the caller asks for production.
package registrar

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	// Sandbox is Name.com's documented sandbox API host; Production is the
	// live one. New uses the sandbox unless Config.Production is set.
	Sandbox    = "https://api.dev.name.com"
	Production = "https://api.name.com"
	// maxRetryWait caps how long a 429 is waited out before the one retry.
	maxRetryWait = 10 * time.Second
	// DefaultTimeout bounds every call (and its one retry) unless
	// Config.Timeout says otherwise.
	DefaultTimeout = 30 * time.Second
	// MaxYears is the longest term the client will ask for.
	MaxYears = 10
)

// Config is what the caller supplies. The zero value of Production means the
// sandbox.
type Config struct {
	User      string // reseller username (sandbox: "-test" is added if missing)
	TokenFile string // path of a file holding the API token
	// Production must be set explicitly to spend real money.
	Production bool
	// Timeout bounds each call; zero means DefaultTimeout.
	Timeout time.Duration
	// BaseURL overrides the host (tests: the registrartest server). Leave it
	// empty to use Sandbox or Production.
	BaseURL string
}

// Client talks to Name.com with a username and API token (Basic auth). The
// credentials are never written into errors.
type Client struct {
	user, token string
	baseURL     string
	production  bool
	timeout     time.Duration
	pageSize    int // records per page (0: 500)
	hc          *http.Client
	// Sleep waits out a 429 (tests: instant). nil: a timer that ends with ctx.
	Sleep func(ctx context.Context, d time.Duration) error
}

// New builds a client from cfg, reading the token from cfg.TokenFile.
func New(cfg Config) (*Client, error) {
	if strings.TrimSpace(cfg.User) == "" || cfg.TokenFile == "" {
		return nil, errors.New("registrar: not configured (a username and a token file are needed)")
	}
	f, err := os.Open(cfg.TokenFile)
	if err != nil {
		return nil, fmt.Errorf("registrar: cannot read the token file: %w", err)
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, 4097))
	if err != nil {
		return nil, fmt.Errorf("registrar: cannot read the token file: %w", err)
	}
	if len(raw) > 4096 {
		return nil, errors.New("registrar: the token file is too large to be a token")
	}
	token := strings.TrimSpace(string(raw))
	if token == "" {
		return nil, errors.New("registrar: the token file is empty")
	}
	c := &Client{user: strings.TrimSpace(cfg.User), token: token, production: cfg.Production, timeout: cfg.Timeout, baseURL: cfg.BaseURL}
	if c.timeout <= 0 {
		c.timeout = DefaultTimeout
	}
	if c.baseURL == "" {
		c.baseURL = Sandbox
		if cfg.Production {
			c.baseURL = Production
		}
	}
	if !cfg.Production && !strings.HasSuffix(c.user, "-test") {
		c.user += "-test"
	}
	c.hc = &http.Client{Timeout: c.timeout}
	return c, nil
}

// Sandbox reports whether the client is set to Name.com's sandbox account.
func (c *Client) Sandbox() bool { return !c.production }

// BaseURL is the host the client calls.
func (c *Client) BaseURL() string { return c.baseURL }

// Error is Name.com refusing a call, or a check done here before calling
// (Status 0). Code says whether the refusal is definitive.
type Error struct {
	Op      string
	Status  int
	Message string
	Details string
	kind    string // set for refusals made here
}

func (e *Error) Error() string {
	msg := e.Message
	if e.Details != "" && !strings.EqualFold(e.Details, e.Message) {
		msg += ": " + e.Details
	}
	if e.Status == 0 {
		return msg
	}
	return fmt.Sprintf("name.com %s: %d %s", e.Op, e.Status, msg)
}

// Codes of definitive refusals; anything else is worth trying again.
const (
	CodePriceChanged   = "price_changed"
	CodeUnavailable    = "unavailable"
	CodeInvalidContact = "invalid_contact"
	CodeInvalid        = "invalid"
	CodeNotFound       = "not_found"
)

// Code classifies the refusal: one of the Code* constants, or "" when it
// may pass later (rate limit, outage, our own account or credentials).
func (e *Error) Code() string {
	if e.kind != "" {
		return e.kind
	}
	m := strings.ToLower(e.Message + " " + e.Details)
	switch e.Status {
	case http.StatusBadRequest:
		switch {
		case strings.Contains(m, "price"):
			return CodePriceChanged
		case strings.Contains(m, "contact") || strings.Contains(m, "phone") || strings.Contains(m, "email") ||
			strings.Contains(m, "address") || strings.Contains(m, "registrant") || strings.Contains(m, "country") ||
			strings.Contains(m, "zip") || strings.Contains(m, "postal"):
			return CodeInvalidContact
		case strings.Contains(m, "not available") || strings.Contains(m, "unavailable") || strings.Contains(m, "taken") ||
			strings.Contains(m, "already") || strings.Contains(m, "exists"):
			return CodeUnavailable
		}
		return CodeInvalid
	case http.StatusNotFound:
		return CodeNotFound
	case http.StatusUnavailableForLegalReasons:
		return CodeUnavailable
	case http.StatusUnprocessableEntity:
		if strings.Contains(m, "unsupported") || strings.Contains(m, "not supported") {
			return CodeUnavailable
		}
	}
	// 401/403/402 (our credentials or balance), 409, 422 pricing
	// unavailable, 429 and 5xx: the company did nothing wrong; try later.
	return ""
}

// CodeOf is err's refusal code, "" for anything that may pass later.
func CodeOf(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Code()
	}
	return ""
}

func refuse(kind, format string, a ...any) error {
	return &Error{Message: fmt.Sprintf(format, a...), kind: kind}
}

// Amount is a price as Name.com wrote it (USD) and in whole cents, rounded
// up. Raw is sent back verbatim as purchasePrice, which must match exactly.
// The zero Amount is "no price" (null: not sold for that term).
type Amount struct {
	Cents int64
	Raw   json.Number
}

// OK reports whether there is a price.
func (a Amount) OK() bool { return a.Raw != "" }

func amount(n json.Number) (Amount, error) {
	if n == "" {
		return Amount{}, nil
	}
	c, err := Cents(n)
	if err != nil {
		return Amount{}, err
	}
	return Amount{Cents: c, Raw: n}, nil
}

// Cents converts a decimal USD amount ("10.99", "8.5", "1e1") to cents
// exactly, rounding a fraction of a cent up so Hatch never charges less
// than it pays.
func Cents(n json.Number) (int64, error) {
	r, ok := new(big.Rat).SetString(string(n))
	if !ok || r.Sign() < 0 {
		return 0, fmt.Errorf("registrar: bad price %q", string(n))
	}
	r.Mul(r, big.NewRat(100, 1))
	q, m := new(big.Int).QuoRem(r.Num(), r.Denom(), new(big.Int))
	if m.Sign() != 0 {
		q.Add(q, big.NewInt(1))
	}
	if !q.IsInt64() {
		return 0, fmt.Errorf("registrar: price %q out of range", string(n))
	}
	return q.Int64(), nil
}

// Availability is one name's answer from Check.
type Availability struct {
	Domain      string
	Purchasable bool
	Premium     bool
	Purchase    Amount // the TLD's minimum term, usually one year
	Renewal     Amount
	Reason      string
}

// Price is a domain's cost for a number of years (totals, not per year).
type Price struct {
	Premium  bool
	Purchase Amount
	Renewal  Amount
}

// Contact is the WHOIS registrant, as the console collects it. It goes to the registry as all four contacts.
type Contact struct {
	FirstName    string `json:"firstName"`
	LastName     string `json:"lastName"`
	Organization string `json:"organization,omitempty"`
	Email        string `json:"email"`
	Phone        string `json:"phone"`
	Address1     string `json:"address1"`
	Address2     string `json:"address2,omitempty"`
	City         string `json:"city"`
	State        string `json:"state"`
	PostalCode   string `json:"postalCode"`
	Country      string `json:"country"`
}

var (
	countryRe = regexp.MustCompile(`^[A-Z]{2}$`)
	phoneRe   = regexp.MustCompile(`^\+[1-9]\d{7,14}$`)
	phoneJunk = strings.NewReplacer(" ", "", ".", "", "-", "", "(", "", ")", "")
)

// Normalize trims every field, upper-cases the country and turns the phone
// into E.164 ("+44.20 7123-4567" -> "+442071234567"), or says what is
// missing or malformed (CodeInvalidContact).
func (c Contact) Normalize() (Contact, error) {
	for _, f := range []*string{&c.FirstName, &c.LastName, &c.Organization, &c.Email, &c.Phone, &c.Address1, &c.Address2, &c.City, &c.State, &c.PostalCode, &c.Country} {
		*f = strings.TrimSpace(*f)
	}
	c.Country = strings.ToUpper(c.Country)
	c.Phone = phoneJunk.Replace(c.Phone)
	for _, f := range []struct{ name, v string }{
		{"first name", c.FirstName}, {"last name", c.LastName}, {"email", c.Email}, {"phone", c.Phone},
		{"address", c.Address1}, {"city", c.City}, {"state or region", c.State}, {"postal code", c.PostalCode}, {"country", c.Country},
	} {
		if f.v == "" {
			return c, refuse(CodeInvalidContact, "the registrant's %s is required", f.name)
		}
	}
	if !countryRe.MatchString(c.Country) {
		return c, refuse(CodeInvalidContact, "the registrant's country must be a two-letter code like GB or US")
	}
	if !phoneRe.MatchString(c.Phone) {
		return c, refuse(CodeInvalidContact, "the registrant's phone must be in international form, like +44 20 7123 4567")
	}
	if i := strings.Index(c.Email, "@"); i < 1 || !strings.Contains(c.Email[i:], ".") || strings.ContainsAny(c.Email, " \t") {
		return c, refuse(CodeInvalidContact, "the registrant's email is not an email address")
	}
	return c, nil
}

// nameComContact is Name.com's ContactRequest.
type nameComContact struct {
	FirstName   string `json:"firstName"`
	LastName    string `json:"lastName"`
	CompanyName string `json:"companyName,omitempty"`
	Address1    string `json:"address1"`
	Address2    string `json:"address2,omitempty"`
	City        string `json:"city"`
	State       string `json:"state"`
	Zip         string `json:"zip"`
	Country     string `json:"country"`
	Email       string `json:"email"`
	Phone       string `json:"phone"`
}

func (c Contact) nameCom() nameComContact {
	return nameComContact{FirstName: c.FirstName, LastName: c.LastName, CompanyName: c.Organization, Address1: c.Address1, Address2: c.Address2,
		City: c.City, State: c.State, Zip: c.PostalCode, Country: c.Country, Email: c.Email, Phone: c.Phone}
}

// Registration is a domain to buy.
type Registration struct {
	Domain  string
	Years   int
	Contact Contact
	// MaxCents is the most the registrar may charge for the whole term: what
	// the customer paid for. Register quotes first and refuses (CodePriceChanged)
	// when the quote is higher.
	MaxCents int64
	// AllowPremium lets a premium (aftermarket) name through; default refuses.
	AllowPremium bool
	// Key makes a repeat of the same purchase a replay at Name.com
	// (X-Idempotency-Key): the console's order id.
	Key string
}

// Renewal is a domain to renew.
type Renewal struct {
	Domain       string
	Years        int
	MaxCents     int64 // ceiling for the whole renewal, as in Registration
	AllowPremium bool
	Key          string // X-Idempotency-Key: the renewal order id
}

// Domain is a domain in Hatch's Name.com account.
type Domain struct {
	Name      string
	Order     int64  // the registrar's order for the purchase or renewal (0 when read)
	Paid      Amount // what the registrar charged (zero when read)
	Created   time.Time
	Expires   time.Time
	Autorenew bool
	Privacy   bool
	// Locked: the transfer lock (clientTransferProhibited); off before a
	// transfer out.
	Locked bool
	// TransferLockUntil: when the registrar says a transfer is allowed
	// again (the registry's 60 days after a registration); zero if unknown.
	TransferLockUntil time.Time
	Nameservers       []string
}

type rawDomain struct {
	DomainName            string    `json:"domainName"`
	CreateDate            time.Time `json:"createDate"`
	ExpireDate            time.Time `json:"expireDate"`
	AutorenewEnabled      bool      `json:"autorenewEnabled"`
	PrivacyEnabled        bool      `json:"privacyEnabled"`
	Locked                bool      `json:"locked"`
	TransferLockExpiresAt string    `json:"transferLockExpiresAt"`
	Nameservers           []string  `json:"nameservers"`
}

func (r rawDomain) view(order int64, paid json.Number) Domain {
	d := Domain{Paid: paidAmount(paid), Name: r.DomainName, Order: order, Created: r.CreateDate, Expires: r.ExpireDate, Autorenew: r.AutorenewEnabled, Privacy: r.PrivacyEnabled, Locked: r.Locked, Nameservers: r.Nameservers}
	if t, err := time.Parse(time.RFC3339, r.TransferLockExpiresAt); err == nil {
		d.TransferLockUntil = t
	}
	return d
}

func paidAmount(n json.Number) Amount {
	a, err := amount(n)
	if err != nil {
		return Amount{}
	}
	return a
}

// defaultNameservers are Name.com's own, where the records Hatch writes live.
var defaultNameservers = []string{"ns1.name.com", "ns2.name.com", "ns3.name.com", "ns4.name.com"}

// DefaultNameservers is the registrar's own set (a copy).
func DefaultNameservers() []string {
	return append([]string(nil), defaultNameservers...)
}

// IsDefaultNameservers: every name server is one of the registrar's own.
func IsDefaultNameservers(ns []string) bool {
	if len(ns) == 0 {
		return true
	}
	for _, n := range ns {
		n = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(n), "."))
		ok := false
		for _, d := range defaultNameservers {
			if n == d {
				ok = true
				break
			}
		}
		if !ok {
			return false
		}
	}
	return true
}

// Check asks which of names (at most 50) can be registered and for how
// much.
func (c *Client) Check(ctx context.Context, names []string) ([]Availability, error) {
	var out struct {
		Results []struct {
			DomainName    string      `json:"domainName"`
			Purchasable   bool        `json:"purchasable"`
			Premium       bool        `json:"premium"`
			PurchasePrice json.Number `json:"purchasePrice"`
			RenewalPrice  json.Number `json:"renewalPrice"`
			Reason        string      `json:"reason"`
		} `json:"results"`
	}
	in := map[string]any{"domainNames": names, "purchaseType": "registration"}
	if err := c.call(ctx, "check availability", http.MethodPost, "/core/v1/domains:checkAvailability", nil, in, &out); err != nil {
		return nil, err
	}
	res := make([]Availability, 0, len(out.Results))
	for _, r := range out.Results {
		a := Availability{Domain: strings.ToLower(r.DomainName), Purchasable: r.Purchasable, Premium: r.Premium, Reason: r.Reason}
		var err error
		if a.Purchase, err = amount(r.PurchasePrice); err != nil {
			return nil, err
		}
		if a.Renewal, err = amount(r.RenewalPrice); err != nil {
			return nil, err
		}
		res = append(res, a)
	}
	return res, nil
}

// Search asks the registrar for names like keyword (a word or a whole
// domain) that can be registered now: its own suggestion engine, the
// "similar names" a person sees when the one they wanted is taken.
// Only plain registrations come back, never aftermarket or premium names.
func (c *Client) Search(ctx context.Context, keyword string) ([]Availability, error) {
	var out struct {
		Results []struct {
			DomainName    string      `json:"domainName"`
			Purchasable   bool        `json:"purchasable"`
			Premium       bool        `json:"premium"`
			PurchaseType  string      `json:"purchaseType"`
			PurchasePrice json.Number `json:"purchasePrice"`
			RenewalPrice  json.Number `json:"renewalPrice"`
			Reason        string      `json:"reason"`
		} `json:"results"`
	}
	in := map[string]any{"keyword": keyword, "purchaseType": "registration", "timeout": 2000}
	if err := c.call(ctx, "search domains", http.MethodPost, "/core/v1/domains:search", nil, in, &out); err != nil {
		return nil, err
	}
	res := make([]Availability, 0, len(out.Results))
	for _, r := range out.Results {
		if !r.Purchasable || r.Premium || r.PurchaseType != "" && r.PurchaseType != "registration" {
			continue
		}
		a := Availability{Domain: strings.ToLower(r.DomainName), Purchasable: true, Reason: r.Reason}
		var err error
		if a.Purchase, err = amount(r.PurchasePrice); err != nil {
			return nil, err
		}
		if a.Renewal, err = amount(r.RenewalPrice); err != nil {
			return nil, err
		}
		res = append(res, a)
	}
	return res, nil
}

// Pricing is what registering (and renewing) domain for years costs, in
// total.
func (c *Client) Pricing(ctx context.Context, domain string, years int) (Price, error) {
	var out struct {
		Premium       bool        `json:"premium"`
		PurchasePrice json.Number `json:"purchasePrice"`
		RenewalPrice  json.Number `json:"renewalPrice"`
	}
	q := url.Values{"years": {strconv.Itoa(years)}}
	if err := c.call(ctx, "get pricing", http.MethodGet, "/core/v1/domains/"+url.PathEscape(domain)+":getPricing", q, nil, &out); err != nil {
		return Price{}, err
	}
	p := Price{Premium: out.Premium}
	var err error
	if p.Purchase, err = amount(out.PurchasePrice); err != nil {
		return Price{}, err
	}
	if p.Renewal, err = amount(out.RenewalPrice); err != nil {
		return Price{}, err
	}
	return p, nil
}

// quote asks for the price of years and applies the guards shared by buying
// and renewing: premium names are refused unless allowed, a name with no
// price for the term is refused, and a price above max is CodePriceChanged.
func (c *Client) quote(ctx context.Context, domain string, years int, max int64, premiumOK, renewal bool) (Amount, error) {
	if domain == "" || strings.ContainsAny(domain, "/?#: \t\r\n") {
		return Amount{}, refuse(CodeInvalid, "the domain name is not valid")
	}
	if years < 1 || years > MaxYears {
		return Amount{}, refuse(CodeInvalid, "years must be 1 to %d", MaxYears)
	}
	if max <= 0 {
		return Amount{}, refuse(CodeInvalid, "a price ceiling is required")
	}
	p, err := c.Pricing(ctx, domain, years)
	if err != nil {
		return Amount{}, err
	}
	if p.Premium && !premiumOK {
		return Amount{}, refuse(CodeUnavailable, "%s is a premium name, which is not sold here", domain)
	}
	a := p.Purchase
	if renewal {
		a = p.Renewal
	}
	if !a.OK() {
		return Amount{}, refuse(CodeUnavailable, "%s has no price for %d year(s)", domain, years)
	}
	if a.Cents > max {
		return Amount{}, refuse(CodePriceChanged, "the registrar now charges %d cents for %s, more than the %d allowed", a.Cents, domain, max)
	}
	return a, nil
}

// Register buys r.Domain in r.Contact's name for r.Years, after checking the
// price against r.MaxCents and refusing premium names unless allowed. WHOIS
// privacy is on and the registrar's own auto-renew is off (the console
// renews, so the console charges). Nothing is sent when a check fails.
func (c *Client) Register(ctx context.Context, r Registration) (Domain, error) {
	contact, err := r.Contact.Normalize()
	if err != nil {
		return Domain{}, err
	}
	price, err := c.quote(ctx, r.Domain, r.Years, r.MaxCents, r.AllowPremium, false)
	if err != nil {
		return Domain{}, err
	}
	nc := contact.nameCom()
	in := map[string]any{
		"domain": map[string]any{
			"domainName": r.Domain, "privacyEnabled": true, "autorenewEnabled": false,
			"contacts": map[string]any{"registrant": nc, "admin": nc, "tech": nc, "billing": nc},
		},
		"purchasePrice": price.Raw,
		"purchaseType":  "registration",
		"years":         r.Years,
	}
	var out struct {
		Order     int64       `json:"order"`
		TotalPaid json.Number `json:"totalPaid"`
		Domain    rawDomain   `json:"domain"`
	}
	h := http.Header{}
	if r.Key != "" {
		h.Set("X-Idempotency-Key", r.Key)
	}
	if err := c.callH(ctx, "create domain", http.MethodPost, "/core/v1/domains", nil, h, in, &out); err != nil {
		return Domain{}, err
	}
	return out.Domain.view(out.Order, out.TotalPaid), nil
}

// Get reads domain from Hatch's account (CodeNotFound when it isn't there).
func (c *Client) Get(ctx context.Context, domain string) (Domain, error) {
	var out rawDomain
	if err := c.call(ctx, "get domain", http.MethodGet, "/core/v1/domains/"+url.PathEscape(domain), nil, nil, &out); err != nil {
		return Domain{}, err
	}
	return out.view(0, ""), nil
}

// Renew adds r.Years to r.Domain, after quoting the renewal price and
// checking it against r.MaxCents (CodePriceChanged when it is higher;
// premium names refused unless allowed). The quoted price is sent as
// purchasePrice, so a rise between quote and call fails at the registrar
// instead of costing more. Nothing is sent when a check fails.
func (c *Client) Renew(ctx context.Context, r Renewal) (Domain, error) {
	price, err := c.quote(ctx, r.Domain, r.Years, r.MaxCents, r.AllowPremium, true)
	if err != nil {
		return Domain{}, err
	}
	var out struct {
		Order     int64       `json:"order"`
		TotalPaid json.Number `json:"totalPaid"`
		Domain    rawDomain   `json:"domain"`
	}
	in := map[string]any{"purchasePrice": price.Raw, "years": r.Years}
	h := http.Header{}
	if r.Key != "" {
		h.Set("X-Idempotency-Key", r.Key)
	}
	if err := c.callH(ctx, "renew domain", http.MethodPost, "/core/v1/domains/"+url.PathEscape(r.Domain)+":renew", nil, h, in, &out); err != nil {
		return Domain{}, err
	}
	return out.Domain.view(out.Order, out.TotalPaid), nil
}

// SetAutorenew turns the registrar's own auto-renew on or off.
func (c *Client) SetAutorenew(ctx context.Context, domain string, on bool) error {
	return c.call(ctx, "update domain", http.MethodPatch, "/core/v1/domains/"+url.PathEscape(domain), nil, map[string]any{"autorenewEnabled": on}, nil)
}

// SetLock sets the transfer lock: off before a transfer out, on again
// when the owner changes their mind.
func (c *Client) SetLock(ctx context.Context, domain string, locked bool) error {
	return c.call(ctx, "update domain", http.MethodPatch, "/core/v1/domains/"+url.PathEscape(domain), nil, map[string]any{"locked": locked}, nil)
}

// AuthCode reads the transfer (EPP) code the new registrar asks for.
func (c *Client) AuthCode(ctx context.Context, domain string) (string, error) {
	var out struct {
		AuthCode string `json:"authCode"`
	}
	if err := c.call(ctx, "get auth code", http.MethodGet, "/core/v1/domains/"+url.PathEscape(domain)+":getAuthCode", nil, nil, &out); err != nil {
		return "", err
	}
	if out.AuthCode == "" {
		return "", refuse(CodeInvalid, "the registrar answered without a transfer code")
	}
	return out.AuthCode, nil
}

// SetNameservers points the domain at ns (2 to 13 hostnames).
func (c *Client) SetNameservers(ctx context.Context, domain string, ns []string) error {
	return c.call(ctx, "set name servers", http.MethodPost, "/core/v1/domains/"+url.PathEscape(domain)+":setNameservers", nil, map[string]any{"nameservers": ns}, nil)
}

// Record is one DNS record on a Name.com zone. Host is relative to the zone,
// "" for the zone itself.
type Record struct {
	ID     int64  `json:"id,omitempty"`
	Host   string `json:"host"`
	Type   string `json:"type"`
	Answer string `json:"answer"`
	TTL    int    `json:"ttl,omitempty"`
	// Priority is for MX (and SRV) records; Name.com refuses an MX without one.
	Priority int `json:"priority,omitempty"`
}

// Records lists every record on zone.
func (c *Client) Records(ctx context.Context, zone string) ([]Record, error) {
	var all []Record
	for page := 1; page > 0 && page <= 20; {
		var out struct {
			Records  []Record `json:"records"`
			NextPage int      `json:"nextPage"`
		}
		per := c.pageSize
		if per <= 0 {
			per = 500
		}
		q := url.Values{"perPage": {strconv.Itoa(per)}, "page": {strconv.Itoa(page)}}
		if err := c.call(ctx, "list records", http.MethodGet, "/core/v1/domains/"+url.PathEscape(zone)+"/records", q, nil, &out); err != nil {
			return nil, err
		}
		for _, r := range out.Records {
			r.Host = apex(r.Host)
			all = append(all, r)
		}
		page = out.NextPage
	}
	return all, nil
}

// AddRecord creates rec on zone (TTL at least Name.com's 300 s).
func (c *Client) AddRecord(ctx context.Context, zone string, rec Record) (Record, error) {
	rec.ID = 0
	if rec.TTL < 300 {
		rec.TTL = 300
	}
	var out Record
	err := c.call(ctx, "create record", http.MethodPost, "/core/v1/domains/"+url.PathEscape(zone)+"/records", nil, rec, &out)
	out.Host = apex(out.Host)
	return out, err
}

// DeleteRecord removes the record with id from zone.
func (c *Client) DeleteRecord(ctx context.Context, zone string, id int64) error {
	return c.call(ctx, "delete record", http.MethodDelete, "/core/v1/domains/"+url.PathEscape(zone)+"/records/"+strconv.FormatInt(id, 10), nil, nil, nil)
}

func apex(host string) string {
	if host == "@" {
		return ""
	}
	return strings.ToLower(host)
}

func (c *Client) call(ctx context.Context, op, method, path string, q url.Values, in, out any) error {
	return c.callH(ctx, op, method, path, q, nil, in, out)
}

// callH makes one call, waiting out a 429 and trying once more, all inside
// the client's timeout. The path goes out as written (URL.Opaque), so the
// ":action" colon is never %3A. Credentials are scrubbed from any error.
func (c *Client) callH(ctx context.Context, op, method, path string, q url.Values, h http.Header, in, out any) error {
	if c == nil || c.user == "" || c.token == "" {
		return errors.New("registrar: not configured")
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	return c.scrub(c.do(ctx, op, method, path, q, h, in, out))
}

// scrub makes sure the username and token appear in no error text.
func (c *Client) scrub(err error) error {
	if err == nil {
		return nil
	}
	clean := func(s string) string {
		for _, secret := range []string{c.token, c.user} {
			if len(secret) >= 4 {
				s = strings.ReplaceAll(s, secret, "[redacted]")
			}
		}
		return s
	}
	var e *Error
	if errors.As(err, &e) {
		e.Message, e.Details = clean(e.Message), clean(e.Details)
		return err
	}
	if msg := err.Error(); clean(msg) != msg {
		if errors.Is(err, context.DeadlineExceeded) {
			return &Error{Op: "request", Message: "timed out", kind: ""}
		}
		return &Error{Op: "request", Message: clean(msg)}
	}
	return err
}

func (c *Client) do(ctx context.Context, op, method, path string, q url.Values, h http.Header, in, out any) error {
	var body []byte
	if in != nil {
		var err error
		if body, err = json.Marshal(in); err != nil {
			return err
		}
	}
	base, err := url.Parse(strings.TrimSuffix(c.baseURL, "/"))
	if err != nil {
		return errors.New("registrar: the base URL is not valid")
	}
	u := *base
	u.Path, u.RawPath, u.RawQuery = base.Path+path, "", q.Encode()
	opaque := base.EscapedPath() + path
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, method, u.String(), bytes.NewReader(body))
		if err != nil {
			return err
		}
		if body == nil {
			req.Body, req.ContentLength = http.NoBody, 0
		}
		req.URL.Opaque = opaque
		for k, v := range h {
			req.Header[k] = v
		}
		req.SetBasicAuth(c.user, c.token)
		req.Header.Set("Accept", "application/json")
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		res, err := c.hc.Do(req)
		if err != nil {
			return fmt.Errorf("name.com %s: %w", op, err)
		}
		raw, _ := io.ReadAll(io.LimitReader(res.Body, 4<<20))
		res.Body.Close()
		if res.StatusCode == http.StatusTooManyRequests && attempt == 0 {
			if err := c.sleep(ctx, retryAfter(res.Header, time.Now())); err != nil {
				return err
			}
			continue
		}
		if res.StatusCode >= 300 {
			e := &Error{Op: op, Status: res.StatusCode}
			var msg struct {
				Message string `json:"message"`
				Details string `json:"details"`
			}
			if json.Unmarshal(raw, &msg) == nil {
				e.Message, e.Details = msg.Message, msg.Details
			}
			if e.Message == "" {
				e.Message = http.StatusText(res.StatusCode)
			}
			return e
		}
		if out == nil || len(bytes.TrimSpace(raw)) == 0 {
			return nil
		}
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if err := dec.Decode(out); err != nil {
			return fmt.Errorf("name.com %s: bad answer: %w", op, err)
		}
		return nil
	}
}

// retryAfter reads Retry-After (seconds or a date) or X-RateLimit-Reset (a
// UTC epoch), at least a second and at most maxRetryWait.
func retryAfter(h http.Header, now time.Time) time.Duration {
	d := time.Second
	if v := h.Get("Retry-After"); v != "" {
		if s, err := strconv.Atoi(v); err == nil {
			d = time.Duration(s) * time.Second
		} else if t, err := http.ParseTime(v); err == nil {
			d = t.Sub(now)
		}
	} else if v := h.Get("X-RateLimit-Reset"); v != "" {
		if s, err := strconv.ParseInt(v, 10, 64); err == nil {
			d = time.Unix(s, 0).Sub(now)
		}
	}
	return min(max(d, time.Second), maxRetryWait)
}

func (c *Client) sleep(ctx context.Context, d time.Duration) error {
	if c.Sleep != nil {
		return c.Sleep(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
