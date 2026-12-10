package registrar

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/registrar/registrartest"
)

var bg = context.Background()

func TestSandboxIsTheDefault(t *testing.T) {
	f := filepath.Join(t.TempDir(), "token")
	_ = os.WriteFile(f, []byte("tok-123456"), 0o600)
	c, err := New(Config{User: "example", TokenFile: f})
	if err != nil {
		t.Fatal(err)
	}
	if c.BaseURL() != Sandbox || !c.Sandbox() || c.user != "example-test" {
		t.Fatalf("default = %s sandbox=%v user=%s", c.BaseURL(), c.Sandbox(), c.user)
	}
	if Sandbox != "https://api.dev.name.com" {
		t.Fatalf("sandbox host = %s", Sandbox)
	}
	if c, _ = New(Config{User: "example-test", TokenFile: f}); c.user != "example-test" {
		t.Fatalf("suffix twice: %q", c.user)
	}
	c, err = New(Config{User: "example", TokenFile: f, Production: true})
	if err != nil || c.BaseURL() != Production || c.Sandbox() || c.user != "example" {
		t.Fatalf("production = %+v %v", c, err)
	}
}

func TestNewNeedsCredentials(t *testing.T) {
	dir := t.TempDir()
	empty := filepath.Join(dir, "empty")
	_ = os.WriteFile(empty, []byte("  \n"), 0o600)
	for name, cfg := range map[string]Config{
		"no user":      {TokenFile: empty},
		"no file":      {User: "example"},
		"missing file": {User: "example", TokenFile: filepath.Join(dir, "nope")},
		"empty token":  {User: "example", TokenFile: empty},
	} {
		if c, err := New(cfg); err == nil || c != nil {
			t.Errorf("%s: want an error, got %v", name, err)
		}
	}
	var nilClient *Client
	if _, err := nilClient.Get(bg, "example.com"); err == nil {
		t.Fatal("nil client should refuse")
	}
}

func TestCredentialsNeverInErrors(t *testing.T) {
	const token = "super-secret-token-value"
	f := filepath.Join(t.TempDir(), "token")
	_ = os.WriteFile(f, []byte(token), 0o600)
	// A server that echoes the credentials back in its error text.
	echo := func(w http.ResponseWriter, r *http.Request) {
		u, p, _ := r.BasicAuth()
		w.WriteHeader(400)
		_ = json.NewEncoder(w).Encode(map[string]string{"message": "bad login " + p, "details": "user " + u + " token " + p})
	}
	ts := newStubServer(t, echo)
	c, err := New(Config{User: "reseller", TokenFile: f, BaseURL: ts})
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Get(bg, "example.com")
	if err == nil {
		t.Fatal("want error")
	}
	for _, secret := range []string{token, "reseller"} {
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("error leaks %q: %v", secret, err)
		}
	}
	// Connection failure to a dead server whose URL carries nothing secret.
	c.baseURL = "http://127.0.0.1:1"
	_, err = c.Get(bg, "example.com")
	if err == nil || strings.Contains(err.Error(), token) {
		t.Fatalf("dead server err = %v", err)
	}
	// Wrong token against the fake: 401, still no secret in the text.
	c2, fake := newClient(t)
	fake.Token = "something-else-entirely"
	_, err = c2.Get(bg, "example.com")
	if CodeOf(err) != "" || err == nil || strings.Contains(err.Error(), registrartest.DefaultToken) {
		t.Fatalf("401 err = %v", err)
	}
}

func TestCents(t *testing.T) {
	good := map[string]int64{"10.99": 1099, "8.5": 850, "12": 1200, "0.1": 10, "0.07": 7, "8.991": 900, "8.999": 900, "1e1": 1000, "24.990000001": 2500, "0": 0}
	for in, want := range good {
		if got, err := Cents(json.Number(in)); err != nil || got != want {
			t.Errorf("Cents(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"", "abc", "-1", "1e40"} {
		if got, err := Cents(json.Number(in)); err == nil {
			t.Errorf("Cents(%q) = %d, want an error", in, got)
		}
	}
}

func TestCheckRequestAndPrices(t *testing.T) {
	c, fake := newClient(t)
	fake.SetPrice("example.com", registrartest.Price{Purchase: "10.99", Renewal: "12.50"})
	fake.SetPrice("example.net", registrartest.Price{Purchase: "2500.00", Renewal: "45", Premium: true})
	fake.SetPrice("shop.example", registrartest.Price{Unavailable: true, Reason: "Registry is in maintenance."})
	res, err := c.Check(bg, []string{"Example.com", "example.net", "shop.example"})
	if err != nil {
		t.Fatal(err)
	}
	s := fake.Requests()[0]
	if s.Method != "POST" || s.URI != "/core/v1/domains:checkAvailability" || s.User != "example-test" {
		t.Fatalf("request = %+v", s)
	}
	if names, _ := s.Body["domainNames"].([]any); len(names) != 3 || s.Body["purchaseType"] != "registration" {
		t.Fatalf("body = %v", s.Body)
	}
	if len(res) != 3 || res[0].Domain != "example.com" || res[0].Purchase.Cents != 1099 || res[0].Renewal.Cents != 1250 || res[0].Purchase.Raw != "10.99" {
		t.Fatalf("com = %+v", res[0])
	}
	if !res[1].Premium || res[1].Purchase.Cents != 250000 {
		t.Fatalf("io = %+v", res[1])
	}
	if res[2].Purchasable || res[2].Purchase.OK() || res[2].Reason == "" {
		t.Fatalf("net = %+v", res[2])
	}
}

func TestSearchSkipsPremium(t *testing.T) {
	c, fake := newClient(t)
	fake.SetPrice("example.com", registrartest.Price{Purchase: "10.99", Renewal: "12.50"})
	res, err := c.Search(bg, "example.com")
	if err != nil || len(res) != 1 || res[0].Domain != "example.com" || res[0].Purchase.Cents != 1099 {
		t.Fatalf("search = %+v %v", res, err)
	}
	fake.SetPrice("example.com", registrartest.Price{Purchase: "99", Premium: true})
	if res, err = c.Search(bg, "example.com"); err != nil || len(res) != 0 {
		t.Fatalf("premium search = %+v %v", res, err)
	}
}

func TestPricingNullAndPath(t *testing.T) {
	c, fake := newClient(t)
	fake.SetPrice("shop.co.example", registrartest.Price{Purchase: "12.495"})
	p, err := c.Pricing(bg, "shop.co.example", 2)
	if err != nil {
		t.Fatal(err)
	}
	if u := fake.Requests()[0].URI; u != "/core/v1/domains/shop.co.example:getPricing?years=2" {
		t.Fatalf("uri = %s", u)
	}
	if p.Purchase.Cents != 2499 || p.Renewal.OK() {
		t.Fatalf("price = %+v", p)
	}
}

var contact = Contact{FirstName: "Ada", LastName: "Lovelace", Email: "ada@example.com", Phone: "+44.20 7123-4567",
	Address1: "1 Example St", City: "London", State: "London", PostalCode: "N1 1AA", Country: "gb"}

func TestRegisterRequest(t *testing.T) {
	c, fake := newClient(t)
	fake.SetPrice("example.com", registrartest.Price{Purchase: "10.99", Renewal: "12.50"})
	d, err := c.Register(bg, Registration{Domain: "example.com", Years: 2, MaxCents: 2198, Contact: contact, Key: "order-1"})
	if err != nil {
		t.Fatal(err)
	}
	if d.Order == 0 || d.Expires.Before(time.Now().AddDate(1, 11, 0)) || !d.Privacy || d.Autorenew || d.Paid.Cents != 2198 {
		t.Fatalf("domain = %+v", d)
	}
	s := fake.Requests()[1] // 0 is the price quote
	if s.URI != "/core/v1/domains" || s.Key != "order-1" {
		t.Fatalf("request = %+v", s)
	}
	raw, _ := json.Marshal(s.Body)
	for _, want := range []string{`"purchasePrice":21.98`, `"years":2`, `"purchaseType":"registration"`, `"privacyEnabled":true`, `"autorenewEnabled":false`,
		`"phone":"+442071234567"`, `"country":"GB"`, `"zip":"N1 1AA"`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("body lacks %s: %s", want, raw)
		}
	}
	contacts := s.Body["domain"].(map[string]any)["contacts"].(map[string]any)
	var roles []string
	for k := range contacts {
		roles = append(roles, k)
	}
	sort.Strings(roles)
	if strings.Join(roles, ",") != "admin,billing,registrant,tech" {
		t.Fatalf("contacts = %v", roles)
	}
	// The same key again is a replay: one domain, one order.
	d2, err := c.Register(bg, Registration{Domain: "example.com", Years: 2, MaxCents: 2198, Contact: contact, Key: "order-1"})
	if err != nil || d2.Order != d.Order {
		t.Fatalf("replay = %+v %v", d2, err)
	}
}

func TestRegisterRefusesBadContactLocally(t *testing.T) {
	c, fake := newClient(t)
	bad := contact
	bad.Phone = "020 7123"
	_, err := c.Register(bg, Registration{Domain: "example.com", Years: 1, MaxCents: 1099, Contact: bad})
	if CodeOf(err) != CodeInvalidContact || len(fake.Requests()) != 0 {
		t.Fatalf("err = %v (%s)", err, CodeOf(err))
	}
}

func TestPriceGuardOnRegister(t *testing.T) {
	c, fake := newClient(t)
	fake.SetPrice("example.com", registrartest.Price{Purchase: "10.99", Renewal: "12.50"})
	// Ceiling below the quote: refused, nothing bought.
	_, err := c.Register(bg, Registration{Domain: "example.com", Years: 1, MaxCents: 1098, Contact: contact})
	if CodeOf(err) != CodePriceChanged {
		t.Fatalf("err = %v (%s)", err, CodeOf(err))
	}
	for _, r := range fake.Requests() {
		if r.Method == "POST" && r.URI == "/core/v1/domains" {
			t.Fatal("a purchase was sent")
		}
	}
	// Exactly the ceiling is fine.
	if _, err := c.Register(bg, Registration{Domain: "example.com", Years: 1, MaxCents: 1099, Contact: contact}); err != nil {
		t.Fatal(err)
	}
	for name, r := range map[string]Registration{
		"no ceiling": {Domain: "a.example", Years: 1, Contact: contact},
		"zero years": {Domain: "a.example", MaxCents: 5000, Contact: contact},
		"many years": {Domain: "a.example", Years: 11, MaxCents: 5000, Contact: contact},
		"bad domain": {Domain: "a.example/x", Years: 1, MaxCents: 5000, Contact: contact},
		"empty":      {Years: 1, MaxCents: 5000, Contact: contact},
		"with colon": {Domain: "a.example:renew", Years: 1, MaxCents: 5000, Contact: contact},
	} {
		if _, err := c.Register(bg, r); CodeOf(err) != CodeInvalid {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestPremiumRefusedUnlessAllowed(t *testing.T) {
	c, fake := newClient(t)
	fake.SetPrice("rare.example", registrartest.Price{Purchase: "300", Renewal: "300", Premium: true})
	_, err := c.Register(bg, Registration{Domain: "rare.example", Years: 1, MaxCents: 100000, Contact: contact})
	if CodeOf(err) != CodeUnavailable || !strings.Contains(err.Error(), "premium") {
		t.Fatalf("err = %v", err)
	}
	fake.SetPrice("rare.example", registrartest.Price{Purchase: "300", Renewal: "300", Premium: true})
	if _, err = c.Register(bg, Registration{Domain: "rare.example", Years: 1, MaxCents: 30000, Contact: contact, AllowPremium: true}); err != nil {
		t.Fatalf("allowed premium: %v", err)
	}
	if _, err = c.Renew(bg, Renewal{Domain: "rare.example", Years: 1, MaxCents: 30000, Expires: fake.Expires("rare.example")}); CodeOf(err) != CodeUnavailable {
		t.Fatalf("premium renew: %v", err)
	}
	if _, err = c.Renew(bg, Renewal{Domain: "rare.example", Years: 1, MaxCents: 30000, AllowPremium: true, Expires: fake.Expires("rare.example")}); err != nil {
		t.Fatalf("allowed premium renew: %v", err)
	}
}

func TestRenew(t *testing.T) {
	c, fake := newClient(t)
	fake.SetPrice("example.com", registrartest.Price{Purchase: "10.99", Renewal: "12.50"})
	exp := time.Date(2027, 3, 3, 0, 0, 0, 0, time.UTC)
	fake.AddDomain("example.com", exp)
	d, err := c.Renew(bg, Renewal{Domain: "example.com", Years: 1, MaxCents: 1250, Key: "renew-9", Expires: exp})
	if err != nil || d.Order == 0 || d.Expires.Year() != 2028 || d.Paid.Cents != 1250 {
		t.Fatalf("renew = %+v %v", d, err)
	}
	reqs := fake.Requests()
	if g := reqs[0]; g.Method != "GET" || g.URI != "/core/v1/domains/example.com" {
		t.Fatalf("expiry read = %+v", g)
	}
	if q := reqs[1]; q.Method != "GET" || q.URI != "/core/v1/domains/example.com:getPricing?years=1" {
		t.Fatalf("quote = %+v", q)
	}
	s := reqs[2]
	// No idempotency key: Name.com's renew takes none, and Go would resend
	// a POST carrying one after a dropped connection.
	if s.Method != "POST" || s.URI != "/core/v1/domains/example.com:renew" || s.Key != "" || s.Body["years"] != float64(1) || s.Body["purchasePrice"] != 12.5 {
		t.Fatalf("renew request = %+v", s)
	}
	// A retry of the same order, made against the old expiry, sends nothing.
	d2, err := c.Renew(bg, Renewal{Domain: "example.com", Years: 1, MaxCents: 1250, Expires: exp})
	if err != nil || d2.Expires.Year() != 2028 {
		t.Fatalf("retry = %+v %v", d2, err)
	}
	if n := fake.Count(":renew"); n != 1 {
		t.Fatalf("renewals sent = %d", n)
	}
	if got := fake.Expires("example.com"); got.Year() != 2028 {
		t.Fatalf("renewed twice: %v", got)
	}
	// An expiry that is neither the order's nor a year on: refused, not sent.
	if _, err := c.Renew(bg, Renewal{Domain: "example.com", Years: 1, MaxCents: 1250, Expires: exp.AddDate(0, -6, 0)}); CodeOf(err) != CodeInvalid {
		t.Fatalf("stale order: %v", err)
	}
	if n := fake.Count(":renew"); n != 1 {
		t.Fatalf("renewals sent = %d", n)
	}
}

func TestRenewPriceGuard(t *testing.T) {
	c, fake := newClient(t)
	exp := time.Date(2027, 3, 3, 0, 0, 0, 0, time.UTC)
	fake.AddDomain("example.com", exp)
	fake.SetPrice("example.com", registrartest.Price{Purchase: "10.99", Renewal: "14.99"})
	_, err := c.Renew(bg, Renewal{Domain: "example.com", Years: 1, MaxCents: 1250, Expires: exp})
	if CodeOf(err) != CodePriceChanged {
		t.Fatalf("err = %v (%s)", err, CodeOf(err))
	}
	for _, r := range fake.Requests() {
		if strings.HasSuffix(r.URI, ":renew") {
			t.Fatal("a renewal was sent")
		}
	}
	if !fake.Expires("example.com").Equal(exp) {
		t.Fatal("expiry moved")
	}
	// No renewal price at all.
	fake.SetPrice("example.com", registrartest.Price{Purchase: "10.99"})
	if _, err = c.Renew(bg, Renewal{Domain: "example.com", Years: 1, MaxCents: 99999, Expires: exp}); CodeOf(err) != CodeUnavailable {
		t.Fatalf("no price: %v", err)
	}
	// The registrar itself refuses a stale price (rise between quote and call).
	fake.SetPrice("example.com", registrartest.Price{Renewal: "12.50"})
	fake.FailNext(":renew", 400, `{"message":"Purchase price does not match"}`)
	if _, err = c.Renew(bg, Renewal{Domain: "example.com", Years: 1, MaxCents: 1250, Expires: exp}); CodeOf(err) != CodePriceChanged {
		t.Fatalf("stale price: %v", err)
	}
}

func TestAutorenewLockAuthNameservers(t *testing.T) {
	c, fake := newClient(t)
	fake.AddDomain("example.com", time.Date(2027, 3, 3, 0, 0, 0, 0, time.UTC))
	if err := c.SetAutorenew(bg, "example.com", true); err != nil {
		t.Fatal(err)
	}
	if err := c.SetLock(bg, "example.com", false); err != nil {
		t.Fatal(err)
	}
	d, err := c.Get(bg, "example.com")
	if err != nil || !d.Autorenew || d.Locked || !IsDefaultNameservers(d.Nameservers) {
		t.Fatalf("domain = %+v %v", d, err)
	}
	if s := fake.Requests()[0]; s.Method != "PATCH" || s.URI != "/core/v1/domains/example.com" || s.Body["autorenewEnabled"] != true {
		t.Fatalf("patch = %+v", s)
	}
	if code, err := c.AuthCode(bg, "example.com"); err != nil || code == "" {
		t.Fatalf("auth = %q %v", code, err)
	}
	if err := c.SetNameservers(bg, "example.com", []string{"ns1.example.net", "ns2.example.net"}); err != nil {
		t.Fatal(err)
	}
	if d, _ = c.Get(bg, "example.com"); IsDefaultNameservers(d.Nameservers) {
		t.Fatalf("ns = %v", d.Nameservers)
	}
	if _, err := c.Get(bg, "gone.example"); CodeOf(err) != CodeNotFound {
		t.Fatalf("missing: %v", err)
	}
}

func TestErrorCodes(t *testing.T) {
	cases := []struct {
		status    int
		body, out string
	}{
		{400, `{"message":"Purchase price does not match"}`, CodePriceChanged},
		{400, `{"message":"Invalid years"}`, CodeInvalid},
		{400, `{"message":"Bad Request","details":"Invalid phone number for registrant contact"}`, CodeInvalidContact},
		{400, `{"message":"Domain is not available"}`, CodeUnavailable},
		{404, `{"message":"Not Found","details":"The requested domain does not exist."}`, CodeNotFound},
		{451, `{"message":"Unavailable for Legal Reasons"}`, CodeUnavailable},
		{422, `{"message":"Unsupported TLD"}`, CodeUnavailable},
		{422, `{"message":"Domain pricing unavailable"}`, ""},
		{409, `{"message":"Conflict","details":"Idempotency key has been reused for a different request"}`, CodeInvalid},
		{409, `{"message":"Conflict"}`, ""},
		{302, ``, ""},
		{402, `{"message":"Payment failed","details":"Insufficient Funds"}`, ""},
		{503, `{"message":"Service Unavailable"}`, ""},
		{500, `not json`, ""},
	}
	for _, tc := range cases {
		c := stub(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(tc.status)
			_, _ = io.WriteString(w, tc.body)
		})
		_, err := c.Get(bg, "example.com")
		var e *Error
		if !errors.As(err, &e) || e.Code() != tc.out {
			t.Errorf("%d %s: err = %v, code %q; want %q", tc.status, tc.body, err, CodeOf(err), tc.out)
		}
	}
}

func TestRetriesOnce429(t *testing.T) {
	n := 0
	c := stub(t, func(w http.ResponseWriter, r *http.Request) {
		n++
		if n == 1 {
			w.Header().Set("Retry-After", "3")
			w.WriteHeader(429)
			_, _ = io.WriteString(w, `{"message":"Rate Limit Exceeded"}`)
			return
		}
		_, _ = io.WriteString(w, `{"domainName":"example.com","expireDate":"2027-01-01T00:00:00Z"}`)
	})
	var waited time.Duration
	c.sleepFn = func(_ context.Context, d time.Duration) error { waited = d; return nil }
	d, err := c.Get(bg, "example.com")
	if err != nil || d.Expires.Year() != 2027 || n != 2 || waited != 3*time.Second {
		t.Fatalf("d = %+v, err %v, calls %d, waited %v", d, err, n, waited)
	}

	// Twice in a row: the second 429 is the answer (transient).
	n = 0
	c = stub(t, func(w http.ResponseWriter, r *http.Request) { n++; w.WriteHeader(429) })
	_, err = c.Get(bg, "example.com")
	var e *Error
	if !errors.As(err, &e) || e.Status != 429 || CodeOf(err) != "" || n != 2 {
		t.Fatalf("err = %v, calls %d", err, n)
	}
}

func TestRetryAfter(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	for _, tc := range []struct {
		h    http.Header
		want time.Duration
	}{
		{http.Header{}, time.Second},
		{http.Header{"Retry-After": {"5"}}, 5 * time.Second},
		{http.Header{"Retry-After": {"600"}}, maxRetryWait},
		{http.Header{"X-Ratelimit-Reset": {"1000004"}}, 4 * time.Second},
	} {
		if got := retryAfter(tc.h, now); got != tc.want {
			t.Errorf("retryAfter(%v) = %v, want %v", tc.h, got, tc.want)
		}
	}
}

func TestTimeoutAndContext(t *testing.T) {
	release := make(chan struct{})
	c := stub(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})
	t.Cleanup(func() { close(release) })
	c.timeout = 100 * time.Millisecond
	c.hc.Timeout = 5 * time.Second
	start := time.Now()
	if _, err := c.Get(bg, "example.com"); err == nil || time.Since(start) > 3*time.Second {
		t.Fatalf("timeout err = %v after %v", err, time.Since(start))
	}
	ctx, cancel := context.WithCancel(bg)
	cancel()
	c.timeout = 5 * time.Second
	if _, err := c.Get(ctx, "example.com"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled err = %v", err)
	}
}
