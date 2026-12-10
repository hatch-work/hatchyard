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
	"runtime"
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
	// MaxCheck is the most names one Check may ask about (Name.com's limit).
	MaxCheck = 50
	// maxPages caps Records; a zone with more is an error, not a partial list.
	maxPages = 20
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
	// BaseURL overrides the host. Only Name.com's own hosts are accepted
	// (https, the one matching Production), or, outside production,
	// http://127.0.0.1 with any port for tests. Leave it empty to use
	// Sandbox or Production.
	BaseURL string
}

// Client talks to Name.com with a username and API token (Basic auth). The
// credentials are never written into errors, never sent anywhere but
// Name.com's API host (or 127.0.0.1 outside production), and never follow a
// redirect.
type Client struct {
	user, token string
	baseURL     string
	production  bool
	timeout     time.Duration
	pageSize    int // records per page (0: 500)
	hc          *http.Client
	// sleepFn waits out a 429 (tests: instant). nil: a timer that ends
	// with ctx.
	sleepFn func(ctx context.Context, d time.Duration) error
}

// New builds a client from cfg, reading the token from cfg.TokenFile.
func New(cfg Config) (*Client, error) {
	user := strings.TrimSpace(cfg.User)
	if user == "" || cfg.TokenFile == "" {
		return nil, errors.New("registrar: not configured (a username and a token file are needed)")
	}
	base, err := baseURL(cfg.BaseURL, cfg.Production)
	if err != nil {
		return nil, err
	}
	token, err := readToken(cfg.TokenFile)
	if err != nil {
		return nil, err
	}
	c := &Client{user: user, token: token, production: cfg.Production, timeout: cfg.Timeout, baseURL: base}
	if c.timeout <= 0 {
		c.timeout = DefaultTimeout
	}
	if !cfg.Production && !strings.HasSuffix(c.user, "-test") {
		c.user += "-test"
	}
	c.hc = &http.Client{
		Timeout: c.timeout,
		// Never follow a redirect: Go forwards Authorization on a same-host
		// redirect, even from https to http. A 3xx comes back as an error.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return c, nil
}

// baseURL is the host to call: the default for production or the sandbox,
// or raw when it is that same host or, outside production, 127.0.0.1 over
// http. The credentials go to it in every call, so nothing else is allowed.
func baseURL(raw string, production bool) (string, error) {
	if raw == "" {
		if production {
			return Production, nil
		}
		return Sandbox, nil
	}
	want := Sandbox
	if production {
		want = Production
	}
	bad := fmt.Errorf("registrar: the base URL is not allowed: use %s, or leave it empty", want)
	if !production {
		bad = fmt.Errorf("registrar: the base URL is not allowed: use %s, http://127.0.0.1:<port> for tests, or leave it empty", want)
	}
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Opaque != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" ||
		strings.ContainsAny(raw, "?#@") || (u.Path != "" && u.Path != "/") {
		return "", bad
	}
	switch {
	case u.Scheme == "https" && u.Host == strings.TrimPrefix(want, "https://"):
	case u.Scheme == "http" && !production && u.Hostname() == "127.0.0.1":
	default:
		return "", bad
	}
	return u.Scheme + "://" + u.Host, nil
}

// readToken reads the API token from path, refusing a file any user on the
// machine can read.
func readToken(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("registrar: cannot read the token file: %w", err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return "", fmt.Errorf("registrar: cannot read the token file: %w", err)
	}
	// Group-readable is allowed (a secret mount's group is the app's own);
	// world-readable is not, and that includes a Kubernetes Secret volume's
	// default 0644, which the error says how to change.
	if runtime.GOOS != "windows" && fi.Mode().Perm()&0o007 != 0 {
		return "", fmt.Errorf("registrar: the token file %s can be read by every user on this machine; make it private with chmod 600 %s, or on a Kubernetes Secret volume set defaultMode: 0400", path, path)
	}
	raw, err := io.ReadAll(io.LimitReader(f, 4097))
	if err != nil {
		return "", fmt.Errorf("registrar: cannot read the token file: %w", err)
	}
	if len(raw) > 4096 {
		return "", errors.New("registrar: the token file is too large to be a token")
	}
	token := strings.TrimSpace(string(raw))
	if token == "" {
		return "", errors.New("registrar: the token file is empty")
	}
	if len(token) < 4 {
		return "", errors.New("registrar: the token file holds something too short to be an API token")
	}
	return token, nil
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
	// CodeAlreadyOwned: the registrar refused a keyed purchase, and the
	// name is in Hatch's account, created after the order was paid
	// (Registration.Since): most likely bought by an earlier attempt whose
	// answer was lost. Register returns the Domain with it. Do not refund
	// blindly: the console must also confirm that no bought_domains row
	// exists for the name before attaching it to this order.
	CodeAlreadyOwned = "already_owned"
	// CodeOvercharged: the purchase or renewal went through, but the
	// registrar charged more than MaxCents (tax, for example). The Domain is
	// returned with it; the domain is registered or renewed.
	CodeOvercharged = "overcharged"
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
	case http.StatusConflict:
		// An idempotency key reused for a different request: sending it
		// again can never pass.
		if strings.Contains(m, "idempotency") {
			return CodeInvalid
		}
	case http.StatusUnavailableForLegalReasons:
		return CodeUnavailable
	case http.StatusUnprocessableEntity:
		if strings.Contains(m, "unsupported") || strings.Contains(m, "not supported") {
			return CodeUnavailable
		}
	}
	// 401/403/402 (our credentials or balance), other 409s, 422 pricing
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

// domainName lower-cases d, drops one final dot, and checks it is a registrable-looking name in
// ASCII (punycode): 1 to 253 characters, at least two labels, each 1 to 63
// letters, digits or hyphens, not starting or ending with a hyphen. Every
// method taking a domain checks it first, so nothing like ":action", "/" or
// ".." reaches a request path.
func domainName(d string) (string, error) {
	d = strings.TrimSuffix(strings.ToLower(d), ".")
	if !validDomain(d) {
		return "", refuse(CodeInvalid, "%q is not a valid domain name: use letters, digits and hyphens like example.com, with other scripts in punycode (xn--)", d)
	}
	return d, nil
}

func validDomain(d string) bool {
	if len(d) < 1 || len(d) > 253 {
		return false
	}
	labels := strings.Split(d, ".")
	if len(labels) < 2 {
		return false
	}
	for _, l := range labels {
		if !validLabel(l, false) {
			return false
		}
	}
	// An all-digit top label is an IP address, not a domain.
	return strings.Trim(labels[len(labels)-1], "0123456789") != ""
}

// validLabel: 1-63 of [a-z0-9-] (and "_" when underscore), no hyphen at
// either end.
func validLabel(l string, underscore bool) bool {
	if len(l) < 1 || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' {
		return false
	}
	for i := 0; i < len(l); i++ {
		switch b := l[i]; {
		case b >= 'a' && b <= 'z', b >= '0' && b <= '9', b == '-':
		case b == '_' && underscore:
		default:
			return false
		}
	}
	return true
}

func hasControl(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) {
			return true
		}
	}
	return false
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
	// (X-Idempotency-Key, which Name.com remembers for about an hour): the
	// console's order id. With a Key and Since, a purchase the registrar
	// refuses is checked against the account (CodeAlreadyOwned).
	Key string
	// Since is when the order was paid. A refused purchase is claimed as
	// this order's only when the name in the account was created no
	// earlier than five minutes before it; a name bought earlier (for
	// another team, or lapsed and in its grace period) stays a refusal.
	// Zero: never claimed.
	Since time.Time
}

// claimSlack allows for clock skew between Hatch and the registrar when
// matching a name's creation to Registration.Since.
const claimSlack = 5 * time.Minute

// Renewal is a domain to renew.
type Renewal struct {
	Domain       string
	Years        int
	MaxCents     int64 // ceiling for the whole renewal, as in Registration
	AllowPremium bool
	// Expires is the expiry date the renewal order was made against
	// (required; the console saves it with the order). Renew sends the
	// renewal only while the domain still expires then, and counts the
	// order done, without sending, once the date has moved on by Years.
	Expires time.Time
	// Key is the console's renewal order id, for its own records. It is
	// not sent: Name.com's renew takes no X-Idempotency-Key (only domain
	// creation does), so it would not stop a second charge, and Go's HTTP
	// client resends a POST carrying one after a dropped connection.
	Key string
}

// Domain is a domain in Hatch's Name.com account.
type Domain struct {
	Name string
	// Order is the registrar's order for the purchase or renewal (0 when
	// read, or when a renewal whose answer was lost was confirmed by its
	// expiry date).
	Order int64
	// Paid is what the registrar charged (zero when read; the quoted price
	// when a renewal was confirmed by its expiry date).
	Paid      Amount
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

// Check asks which of names (1 to MaxCheck) can be registered and for how
// much.
func (c *Client) Check(ctx context.Context, names []string) ([]Availability, error) {
	if len(names) < 1 || len(names) > MaxCheck {
		return nil, refuse(CodeInvalid, "check 1 to %d names at a time, not %d", MaxCheck, len(names))
	}
	clean := make([]string, len(names))
	for i, n := range names {
		var err error
		if clean[i], err = domainName(n); err != nil {
			return nil, err
		}
	}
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
	in := map[string]any{"domainNames": clean, "purchaseType": "registration"}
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
	keyword = strings.TrimSpace(keyword)
	if keyword == "" || len(keyword) > 253 || hasControl(keyword) {
		return nil, refuse(CodeInvalid, "search for a word or a domain name of 1 to 253 characters")
	}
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
	domain, err := domainName(domain)
	if err != nil {
		return Price{}, err
	}
	var out struct {
		Premium       bool        `json:"premium"`
		PurchasePrice json.Number `json:"purchasePrice"`
		RenewalPrice  json.Number `json:"renewalPrice"`
	}
	q := url.Values{"years": {strconv.Itoa(years)}}
	if err := c.call(ctx, "get pricing", http.MethodGet, "/core/v1/domains/"+domain+":getPricing", q, nil, &out); err != nil {
		return Price{}, err
	}
	p := Price{Premium: out.Premium}
	if p.Purchase, err = amount(out.PurchasePrice); err != nil {
		return Price{}, err
	}
	if p.Renewal, err = amount(out.RenewalPrice); err != nil {
		return Price{}, err
	}
	return p, nil
}

// checkTerm checks the years and the ceiling before anything is sent.
func checkTerm(years int, max int64) error {
	if years < 1 || years > MaxYears {
		return refuse(CodeInvalid, "years must be 1 to %d", MaxYears)
	}
	if max <= 0 {
		return refuse(CodeInvalid, "a price ceiling is required")
	}
	return nil
}

// quote asks for the price of years and applies the guards shared by buying
// and renewing: premium names are refused unless allowed, a name with no
// price for the term is refused, and a price above max is CodePriceChanged.
func (c *Client) quote(ctx context.Context, domain string, years int, max int64, premiumOK, renewal bool) (Amount, error) {
	if err := checkTerm(years, max); err != nil {
		return Amount{}, err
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

// overcharged is CodeOvercharged when the registrar's charge went over max.
func overcharged(d Domain, max int64) error {
	if d.Paid.Cents > max {
		return refuse(CodeOvercharged, "the registrar charged %d cents for %s, more than the %d allowed; it went through, so the difference needs settling", d.Paid.Cents, d.Name, max)
	}
	return nil
}

// Register buys r.Domain in r.Contact's name for r.Years, after checking the
// price against r.MaxCents and refusing premium names unless allowed. WHOIS
// privacy is on and the registrar's own auto-renew is off (the console
// renews, so the console charges). Nothing is sent when a check fails.
//
// Two outcomes return a Domain with an error: CodeAlreadyOwned (a purchase
// with r.Key was refused, at the quote or by the registrar, and the name
// is already in the account) and CodeOvercharged (bought, but tax or a late change took the
// charge over r.MaxCents).
func (c *Client) Register(ctx context.Context, r Registration) (Domain, error) {
	name, err := domainName(r.Domain)
	if err != nil {
		return Domain{}, err
	}
	contact, err := r.Contact.Normalize()
	if err != nil {
		return Domain{}, err
	}
	// owned: a keyed purchase that Name.com refuses, at the quote or at
	// the create, may be a retry of one that in fact bought the name (and
	// Name.com forgot the key after an hour). Look before the caller
	// refunds, but claim only a name created since the order was paid.
	// Refusals made here (Status 0) never look.
	owned := func(err error) (Domain, error) {
		var e *Error
		if r.Key == "" || r.Since.IsZero() || CodeOf(err) == "" || !errors.As(err, &e) || e.Status == 0 {
			return Domain{}, err
		}
		d, gerr := c.Get(context.WithoutCancel(ctx), name)
		if gerr != nil || d.Created.Before(r.Since.Add(-claimSlack)) {
			return Domain{}, err
		}
		return d, refuse(CodeAlreadyOwned, "%s is already in Hatch's registrar account, created after this order was paid, most likely by an earlier attempt of it; check it is not another order's before attaching it instead of refunding", name)
	}
	price, err := c.quote(ctx, name, r.Years, r.MaxCents, r.AllowPremium, false)
	if err != nil {
		return owned(err)
	}
	nc := contact.nameCom()
	in := map[string]any{
		"domain": map[string]any{
			"domainName": name, "privacyEnabled": true, "autorenewEnabled": false,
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
		return owned(err)
	}
	d := out.Domain.view(out.Order, out.TotalPaid)
	return d, overcharged(d, r.MaxCents)
}

// Get reads domain from Hatch's account (CodeNotFound when it isn't there).
func (c *Client) Get(ctx context.Context, domain string) (Domain, error) {
	domain, err := domainName(domain)
	if err != nil {
		return Domain{}, err
	}
	var out rawDomain
	if err := c.call(ctx, "get domain", http.MethodGet, "/core/v1/domains/"+domain, nil, nil, &out); err != nil {
		return Domain{}, err
	}
	return out.view(0, ""), nil
}

// renewal states of an expiry date against the one an order was made for.
const (
	renewPending = iota // still the same date: not renewed
	renewDone           // moved on by the years ordered
	renewOther          // anything else: someone else changed it
)

// renewState compares now with base, the expiry the order was made
// against. A few days' slack absorbs 29 February and time-of-day changes.
func renewState(base, now time.Time, years int) int {
	switch d := now.Sub(base); {
	case d > -24*time.Hour && d < 24*time.Hour:
		return renewPending
	case !now.Before(base.AddDate(years, 0, -3)) && now.Before(base.AddDate(years, 0, 3)):
		return renewDone
	}
	return renewOther
}

// Renew adds r.Years to r.Domain, after quoting the renewal price and
// checking it against r.MaxCents (CodePriceChanged when it is higher;
// premium names refused unless allowed). Nothing is sent when a check fails.
//
// Name.com's renew has no idempotency key, so Renew never sends it twice:
// it checks the expiry date against r.Expires first, and when the answer
// is lost (timeout, dropped connection, 5xx) it reads the date again
// instead of resending. A date moved on by r.Years means the renewal went
// through, and the Domain is returned without an error.
func (c *Client) Renew(ctx context.Context, r Renewal) (Domain, error) {
	name, err := domainName(r.Domain)
	if err != nil {
		return Domain{}, err
	}
	if err := checkTerm(r.Years, r.MaxCents); err != nil {
		return Domain{}, err
	}
	if r.Expires.IsZero() {
		return Domain{}, refuse(CodeInvalid, "a renewal needs the expiry date its order was made against (Renewal.Expires), so a retry can never pay twice")
	}
	cur, err := c.Get(ctx, name)
	if err != nil {
		return Domain{}, err
	}
	base := r.Expires
	switch renewState(base, cur.Expires, r.Years) {
	case renewDone:
		// An earlier attempt of this order went through.
		return cur, nil
	case renewOther:
		return Domain{}, refuse(CodeInvalid, "%s now expires %s, not %s as the renewal order says; check the account before renewing",
			name, cur.Expires.UTC().Format(time.DateOnly), base.UTC().Format(time.DateOnly))
	}
	price, err := c.quote(ctx, name, r.Years, r.MaxCents, r.AllowPremium, true)
	if err != nil {
		return Domain{}, err
	}
	var out struct {
		Order     int64       `json:"order"`
		TotalPaid json.Number `json:"totalPaid"`
		Domain    rawDomain   `json:"domain"`
	}
	// The quoted price goes back as purchasePrice: Name.com refuses the
	// renewal when it no longer matches, so a rise between the quote and
	// this call fails instead of costing more.
	in := map[string]any{"purchasePrice": price.Raw, "years": r.Years}
	if err := c.call(ctx, "renew domain", http.MethodPost, "/core/v1/domains/"+name+":renew", nil, in, &out); err != nil {
		if CodeOf(err) != "" {
			return Domain{}, err // refused: nothing was renewed
		}
		// The answer was lost; the renewal may still have gone through.
		after, gerr := c.Get(context.WithoutCancel(ctx), name)
		if gerr != nil {
			return Domain{}, fmt.Errorf("registrar: renewing %s may have gone through (%w), and reading it back failed (%v); outcome unknown: check the expiry (it was %s) before trying again",
				name, err, gerr, base.UTC().Format(time.RFC3339))
		}
		switch renewState(base, after.Expires, r.Years) {
		case renewDone:
			after.Paid = price
			return after, nil
		case renewPending:
			return Domain{}, fmt.Errorf("%w (%s still expires %s, but the registrar may yet act on it; outcome unknown: check the expiry before trying again)",
				err, name, base.UTC().Format(time.RFC3339))
		}
		return Domain{}, refuse(CodeInvalid, "renewing %s failed (%v) and it now expires %s, not the %s expected; check the account before renewing",
			name, err, after.Expires.UTC().Format(time.DateOnly), base.AddDate(r.Years, 0, 0).UTC().Format(time.DateOnly))
	}
	d := out.Domain.view(out.Order, out.TotalPaid)
	return d, overcharged(d, r.MaxCents)
}

// SetAutorenew turns the registrar's own auto-renew on or off.
func (c *Client) SetAutorenew(ctx context.Context, domain string, on bool) error {
	domain, err := domainName(domain)
	if err != nil {
		return err
	}
	return c.call(ctx, "update domain", http.MethodPatch, "/core/v1/domains/"+domain, nil, map[string]any{"autorenewEnabled": on}, nil)
}

// SetLock sets the transfer lock: off before a transfer out, on again
// when the owner changes their mind.
func (c *Client) SetLock(ctx context.Context, domain string, locked bool) error {
	domain, err := domainName(domain)
	if err != nil {
		return err
	}
	return c.call(ctx, "update domain", http.MethodPatch, "/core/v1/domains/"+domain, nil, map[string]any{"locked": locked}, nil)
}

// AuthCode reads the transfer (EPP) code the new registrar asks for.
func (c *Client) AuthCode(ctx context.Context, domain string) (string, error) {
	domain, err := domainName(domain)
	if err != nil {
		return "", err
	}
	var out struct {
		AuthCode string `json:"authCode"`
	}
	if err := c.call(ctx, "get auth code", http.MethodGet, "/core/v1/domains/"+domain+":getAuthCode", nil, nil, &out); err != nil {
		return "", err
	}
	if out.AuthCode == "" {
		return "", refuse(CodeInvalid, "the registrar answered without a transfer code")
	}
	return out.AuthCode, nil
}

// SetNameservers points the domain at ns (2 to 13 hostnames).
func (c *Client) SetNameservers(ctx context.Context, domain string, ns []string) error {
	domain, err := domainName(domain)
	if err != nil {
		return err
	}
	if len(ns) < 2 || len(ns) > 13 {
		return refuse(CodeInvalid, "give 2 to 13 name servers, not %d", len(ns))
	}
	clean := make([]string, len(ns))
	for i, n := range ns {
		if clean[i], err = domainName(strings.TrimSuffix(strings.TrimSpace(n), ".")); err != nil {
			return err
		}
	}
	return c.call(ctx, "set name servers", http.MethodPost, "/core/v1/domains/"+domain+":setNameservers", nil, map[string]any{"nameservers": clean}, nil)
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

// Records lists every record on zone, or fails when the zone holds more
// than the client will page through.
func (c *Client) Records(ctx context.Context, zone string) ([]Record, error) {
	zone, err := domainName(zone)
	if err != nil {
		return nil, err
	}
	per := c.pageSize
	if per <= 0 {
		per = 500
	}
	var all []Record
	for page, n := 1, 0; page > 0; n++ {
		if n == maxPages {
			return nil, refuse(CodeInvalid, "%s has more than %d DNS records; manage it at the registrar instead", zone, maxPages*per)
		}
		var out struct {
			Records  []Record `json:"records"`
			NextPage int      `json:"nextPage"`
		}
		q := url.Values{"perPage": {strconv.Itoa(per)}, "page": {strconv.Itoa(page)}}
		if err := c.call(ctx, "list records", http.MethodGet, "/core/v1/domains/"+zone+"/records", q, nil, &out); err != nil {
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

// addable are the record types the client writes.
var addable = map[string]bool{"A": true, "AAAA": true, "CNAME": true, "ANAME": true, "TXT": true, "MX": true}

// checkRecord upper-cases the type and normalizes the host ("@" -> ""),
// refusing types the client does not write, a malformed host, an empty
// answer and control characters.
func checkRecord(rec Record) (Record, error) {
	rec.Type = strings.ToUpper(strings.TrimSpace(rec.Type))
	if !addable[rec.Type] {
		return rec, refuse(CodeInvalid, "only A, AAAA, CNAME, ANAME, TXT and MX records can be written, not %q", rec.Type)
	}
	if hasControl(rec.Host) || hasControl(rec.Answer) {
		return rec, refuse(CodeInvalid, "a DNS record's host and answer cannot hold control characters")
	}
	host, err := hostName(rec.Host)
	if err != nil {
		return rec, err
	}
	rec.Host = host
	if strings.TrimSpace(rec.Answer) == "" {
		return rec, refuse(CodeInvalid, "a %s record needs an answer", rec.Type)
	}
	return rec, nil
}

// hostName is a host relative to its zone, lower-cased: "" (or "@") for
// the zone itself, else labels of letters, digits, hyphens and
// underscores, with "*" allowed as the first.
func hostName(h string) (string, error) {
	h = apex(strings.TrimSuffix(strings.TrimSpace(h), "."))
	if h == "" {
		return "", nil
	}
	ok := len(h) <= 253
	for i, l := range strings.Split(h, ".") {
		if !ok {
			break
		}
		ok = validLabel(l, true) || (i == 0 && l == "*")
	}
	if !ok {
		return "", refuse(CodeInvalid, "%q is not a valid host name within the domain (like www, or empty for the domain itself)", h)
	}
	return h, nil
}

// AddRecord creates rec on zone (TTL at least Name.com's 300 s). Only A,
// AAAA, CNAME, ANAME, TXT and MX are written.
func (c *Client) AddRecord(ctx context.Context, zone string, rec Record) (Record, error) {
	zone, err := domainName(zone)
	if err != nil {
		return Record{}, err
	}
	if rec, err = checkRecord(rec); err != nil {
		return Record{}, err
	}
	rec.ID = 0
	if rec.TTL < 300 {
		rec.TTL = 300
	}
	var out Record
	err = c.call(ctx, "create record", http.MethodPost, "/core/v1/domains/"+zone+"/records", nil, rec, &out)
	out.Host = apex(out.Host)
	return out, err
}

// DeleteRecord removes the record with id from zone.
func (c *Client) DeleteRecord(ctx context.Context, zone string, id int64) error {
	zone, err := domainName(zone)
	if err != nil {
		return err
	}
	if id <= 0 {
		return refuse(CodeInvalid, "no record id")
	}
	return c.call(ctx, "delete record", http.MethodDelete, "/core/v1/domains/"+zone+"/records/"+strconv.FormatInt(id, 10), nil, nil, nil)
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
// ":action" colon is never %3A; every domain in it was checked by
// domainName first. Credentials are scrubbed from any error.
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
	var e *Error
	if errors.As(err, &e) {
		e.Message, e.Details = c.redact(e.Message), c.redact(e.Details)
		return err
	}
	if msg := c.redact(err.Error()); msg != err.Error() {
		return &Error{Op: "request", Message: msg}
	}
	return err
}

// redact replaces the token (New guarantees at least 4 characters) and a
// username long enough not to mangle ordinary words.
func (c *Client) redact(s string) string {
	s = strings.ReplaceAll(s, c.token, "[redacted]")
	if len(c.user) >= 4 {
		s = strings.ReplaceAll(s, c.user, "[redacted]")
	}
	return s
}

func (c *Client) do(ctx context.Context, op, method, path string, q url.Values, h http.Header, in, out any) error {
	var body []byte
	if in != nil {
		var err error
		if body, err = json.Marshal(in); err != nil {
			return err
		}
	}
	base, err := url.Parse(c.baseURL)
	if err != nil {
		return errors.New("registrar: the base URL is not valid")
	}
	u := *base
	u.Path, u.RawPath, u.RawQuery = path, "", q.Encode()
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, method, u.String(), bytes.NewReader(body))
		if err != nil {
			return err
		}
		if body == nil {
			req.Body, req.ContentLength = http.NoBody, 0
		}
		req.URL.Opaque = path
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
		// A 429 was not processed, so the one retry cannot charge twice.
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
	if c.sleepFn != nil {
		return c.sleepFn(ctx, d)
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
