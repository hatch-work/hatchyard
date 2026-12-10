package registrar

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/registrar/registrartest"
)

func tokenFile(t *testing.T, token string, mode os.FileMode) string {
	t.Helper()
	f := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(f, []byte(token), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(f, mode); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestRenewAnswerLostIsNotChargedTwice(t *testing.T) {
	c, fake := newClient(t)
	fake.SetPrice("example.com", registrartest.Price{Purchase: "10.99", Renewal: "12.50"})
	exp := time.Date(2027, 3, 3, 0, 0, 0, 0, time.UTC)
	fake.AddDomain("example.com", exp)
	// Name.com renews, then the answer never arrives.
	fake.LoseAnswerNext(":renew")
	d, err := c.Renew(bg, Renewal{Domain: "example.com", Years: 1, MaxCents: 1250, Expires: exp})
	if err != nil || d.Expires.Year() != 2028 || d.Order != 0 || d.Paid.Cents != 1250 {
		t.Fatalf("renew = %+v %v", d, err)
	}
	if n := fake.Count(":renew"); n != 1 {
		t.Fatalf("renewals sent = %d, want 1", n)
	}
	// The caller retries the order, as it would after any doubt: nothing
	// is sent, and the expiry stays a single year on.
	if _, err := c.Renew(bg, Renewal{Domain: "example.com", Years: 1, MaxCents: 1250, Expires: exp}); err != nil {
		t.Fatal(err)
	}
	if n, got := fake.Count(":renew"), fake.Expires("example.com"); n != 1 || !got.Equal(exp.AddDate(1, 0, 0)) {
		t.Fatalf("after retry: %d renewals, expires %v", n, got)
	}
}

func TestRenewFailedBeforeActingSaysSo(t *testing.T) {
	c, fake := newClient(t)
	fake.SetPrice("example.com", registrartest.Price{Renewal: "12.50"})
	exp := time.Date(2027, 3, 3, 0, 0, 0, 0, time.UTC)
	fake.AddDomain("example.com", exp)
	fake.FailNext(":renew", 503, `{"message":"Service Unavailable"}`)
	_, err := c.Renew(bg, Renewal{Domain: "example.com", Years: 1, MaxCents: 1250, Expires: exp})
	if err == nil || CodeOf(err) != "" || !strings.Contains(err.Error(), "outcome unknown: check the expiry before trying again") {
		t.Fatalf("err = %v (%s)", err, CodeOf(err))
	}
	if n := fake.Count(":renew"); n != 1 {
		t.Fatalf("renewals sent = %d, want 1 (never resent)", n)
	}
	// Retrying against the same expiry renews once.
	if _, err := c.Renew(bg, Renewal{Domain: "example.com", Years: 1, MaxCents: 1250, Expires: exp}); err != nil {
		t.Fatal(err)
	}
	if got := fake.Expires("example.com"); !got.Equal(exp.AddDate(1, 0, 0)) {
		t.Fatalf("expires %v", got)
	}
}

func TestRenewOutcomeUnknownNamesTheSafeRetry(t *testing.T) {
	var mu sync.Mutex
	gets, renews := 0, 0
	c := stub(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.HasSuffix(r.URL.Path, ":getPricing"):
			_, _ = io.WriteString(w, `{"premium":false,"purchasePrice":10.99,"renewalPrice":12.50}`)
		case strings.HasSuffix(r.URL.Path, ":renew"):
			renews++
			conn, _, _ := http.NewResponseController(w).Hijack()
			conn.Close()
		default:
			gets++
			if gets > 1 {
				w.WriteHeader(500)
				return
			}
			_, _ = io.WriteString(w, `{"domainName":"example.com","expireDate":"2027-03-03T00:00:00Z"}`)
		}
	})
	_, err := c.Renew(bg, Renewal{Domain: "example.com", Years: 1, MaxCents: 1250, Expires: time.Date(2027, 3, 3, 0, 0, 0, 0, time.UTC)})
	if err == nil || !strings.Contains(err.Error(), "outcome unknown") || !strings.Contains(err.Error(), "2027-03-03") {
		t.Fatalf("err = %v", err)
	}
	if renews != 1 {
		t.Fatalf("renewals sent = %d", renews)
	}
}

func TestRegisterAlreadyOwnedAfterKeyExpiry(t *testing.T) {
	c, fake := newClient(t)
	fake.SetPrice("example.com", registrartest.Price{Purchase: "10.99", Renewal: "12.50"})
	r := Registration{Domain: "example.com", Years: 1, MaxCents: 1099, Contact: contact, Key: "order-7", Since: time.Now()}
	d1, err := c.Register(bg, r)
	if err != nil {
		t.Fatal(err)
	}
	// Within the hour: a replay, marked as such.
	if d, err := c.Register(bg, r); err != nil || d.Order != d1.Order {
		t.Fatalf("replay = %+v %v", d, err)
	}
	reqs := fake.Requests()
	if last := reqs[len(reqs)-1]; !last.Replayed {
		t.Fatalf("not a replay: %+v", last)
	}
	// The same key for a different purchase (a changed price, say): 409,
	// which never passes, but the name is ours, so no refund.
	r2 := r
	r2.Years, r2.MaxCents = 2, 2198
	if d, err := c.Register(bg, r2); CodeOf(err) != CodeAlreadyOwned || d.Name != "example.com" {
		t.Fatalf("reused key: %+v %v (%s)", d, err, CodeOf(err))
	}
	if reqs := fake.Requests(); reqs[len(reqs)-2].Status != 409 {
		t.Fatalf("create = %+v", reqs[len(reqs)-2])
	}
	// A 409 for a name that is not ours stays a refusal.
	fake.SetPrice("other.example", registrartest.Price{Purchase: "10.99"})
	fake.FailNext("/core/v1/domains", 409, `{"message":"Conflict","details":"Idempotency key has been reused for a different request"}`)
	if _, err := c.Register(bg, Registration{Domain: "other.example", Years: 1, MaxCents: 1099, Contact: contact, Key: "order-8", Since: time.Now()}); CodeOf(err) != CodeInvalid {
		t.Fatalf("409, not ours: %v (%s)", err, CodeOf(err))
	}
	// After Name.com forgets the key, the retry is "not available": the
	// client sees the name is already Hatch's instead of letting a refund
	// happen.
	fake.ForgetKeys()
	d, err := c.Register(bg, r)
	if CodeOf(err) != CodeAlreadyOwned || d.Name != "example.com" || d.Expires.IsZero() {
		t.Fatalf("after expiry = %+v %v (%s)", d, err, CodeOf(err))
	}
	// Without a key there is no order to match: plain unavailable.
	r.Key = ""
	if _, err := c.Register(bg, r); CodeOf(err) != CodeUnavailable {
		t.Fatalf("no key: %v (%s)", err, CodeOf(err))
	}
}

func TestRegisterRetryWhoseQuoteFailsFindsTheName(t *testing.T) {
	c, fake := newClient(t)
	fake.SetPrice("example.com", registrartest.Price{Purchase: "10.99"})
	r := Registration{Domain: "example.com", Years: 1, MaxCents: 1099, Contact: contact, Key: "order-9", Since: time.Now()}
	if _, err := c.Register(bg, r); err != nil {
		t.Fatal(err)
	}
	// Once bought, the name has no purchase price: the retry's quote fails.
	fake.SetPrice("example.com", registrartest.Price{Unavailable: true})
	d, err := c.Register(bg, r)
	if CodeOf(err) != CodeAlreadyOwned || d.Name != "example.com" {
		t.Fatalf("retry = %+v %v (%s)", d, err, CodeOf(err))
	}
	if n := fake.Count("/core/v1/domains"); n != 4 { // quote, create, quote, get
		t.Fatalf("requests = %d", n)
	}
	// Without a key, or for a name not ours, the refusal stands.
	r.Key = ""
	if _, err := c.Register(bg, r); CodeOf(err) != CodeNotFound {
		t.Fatalf("no key: %v (%s)", err, CodeOf(err))
	}
	if _, err := c.Register(bg, Registration{Domain: "nobody.example", Years: 1, MaxCents: 1099, Contact: contact, Key: "order-10", Since: time.Now()}); CodeOf(err) != CodeNotFound {
		t.Fatalf("not ours: %v (%s)", err, CodeOf(err))
	}
}

func TestRegisterClaimsOnlyANameBoughtSinceTheOrder(t *testing.T) {
	c, fake := newClient(t)
	fake.SetPrice("example.com", registrartest.Price{Purchase: "10.99"})
	paid := time.Now()
	// Another team's name, bought a year ago: a plain refusal, no claim.
	fake.AddDomain("example.com", paid.AddDate(0, 0, 1)) // created a year before
	r := Registration{Domain: "example.com", Years: 1, MaxCents: 1099, Contact: contact, Key: "order-11", Since: paid}
	if d, err := c.Register(bg, r); CodeOf(err) != CodeUnavailable || d.Name != "" {
		t.Fatalf("older name = %+v %v (%s)", d, err, CodeOf(err))
	}
	// A name created after the order was paid (less the slack): claimed.
	fake.SetPrice("example.net", registrartest.Price{Purchase: "10.99"})
	fake.Now = func() time.Time { return paid.Add(-4 * time.Minute) }
	if _, err := c.Register(bg, Registration{Domain: "example.net", Years: 1, MaxCents: 1099, Contact: contact}); err != nil {
		t.Fatal(err)
	}
	r = Registration{Domain: "example.net", Years: 1, MaxCents: 1099, Contact: contact, Key: "order-12", Since: paid}
	if d, err := c.Register(bg, r); CodeOf(err) != CodeAlreadyOwned || d.Name != "example.net" {
		t.Fatalf("newer name = %+v %v (%s)", d, err, CodeOf(err))
	}
	// The same, with no Since: never claimed.
	r.Since = time.Time{}
	if d, err := c.Register(bg, r); CodeOf(err) != CodeUnavailable || d.Name != "" {
		t.Fatalf("zero Since = %+v %v (%s)", d, err, CodeOf(err))
	}
}

func TestRegisterLocalRefusalDoesNotLook(t *testing.T) {
	c, fake := newClient(t)
	fake.SetPrice("example.com", registrartest.Price{Purchase: "10.99"})
	fake.AddDomain("example.com", time.Now().AddDate(1, 0, 0))
	for name, r := range map[string]Registration{
		"over the ceiling": {Domain: "example.com", Years: 1, MaxCents: 1000, Contact: contact},
		"bad years":        {Domain: "example.com", Years: 11, MaxCents: 5000, Contact: contact},
	} {
		r.Key, r.Since = "order-13", time.Now().AddDate(-2, 0, 0)
		if _, err := c.Register(bg, r); CodeOf(err) == CodeAlreadyOwned || CodeOf(err) == "" {
			t.Errorf("%s: err = %v (%s)", name, err, CodeOf(err))
		}
	}
	for _, q := range fake.Requests() {
		if q.URI == "/core/v1/domains/example.com" {
			t.Fatalf("a local refusal read the domain: %+v", q)
		}
	}
}

func TestRenewNeedsTheOrderExpiry(t *testing.T) {
	c, fake := newClient(t)
	fake.SetPrice("example.com", registrartest.Price{Renewal: "12.50"})
	fake.AddDomain("example.com", fakeExpiry)
	if _, err := c.Renew(bg, Renewal{Domain: "example.com", Years: 1, MaxCents: 1250}); CodeOf(err) != CodeInvalid || !strings.Contains(err.Error(), "Renewal.Expires") {
		t.Fatalf("err = %v", err)
	}
	if n := len(fake.Requests()); n != 0 {
		t.Fatalf("%d requests were sent", n)
	}
}

func TestOvercharged(t *testing.T) {
	c, fake := newClient(t)
	fake.SetPrice("example.com", registrartest.Price{Purchase: "10.99", Renewal: "12.50"})
	fake.Surcharge("1.50")
	d, err := c.Register(bg, Registration{Domain: "example.com", Years: 1, MaxCents: 1099, Contact: contact})
	if CodeOf(err) != CodeOvercharged || d.Name != "example.com" || d.Paid.Cents != 1249 {
		t.Fatalf("register = %+v %v", d, err)
	}
	d, err = c.Renew(bg, Renewal{Domain: "example.com", Years: 1, MaxCents: 1250, Expires: fake.Expires("example.com")})
	if CodeOf(err) != CodeOvercharged || d.Paid.Cents != 1400 || d.Order == 0 {
		t.Fatalf("renew = %+v %v", d, err)
	}
}

func TestBaseURLRefused(t *testing.T) {
	f := tokenFile(t, "tok-123456", 0o600)
	for _, tc := range []struct {
		url  string
		prod bool
	}{
		{"http://127.0.0.1:8080", true},
		{"https://api.dev.name.com", true},
		{"https://api.name.com", false},
		{"http://api.name.com", true},
		{"https://api.name.com.example", true},
		{"https://api.name.com:8443", true},
		{"https://user:pass@api.dev.name.com", false},
		{"https://api.dev.name.com?x=1", false},
		{"https://api.dev.name.com#x", false},
		{"https://api.dev.name.com/v2", false},
		{"http://localhost:8080", false},
		{"http://192.0.2.1:8080", false},
		{"https://127.0.0.1:8080", false},
		{"ftp://api.dev.name.com", false},
		{"api.dev.name.com", false},
	} {
		if c, err := New(Config{User: "example", TokenFile: f, BaseURL: tc.url, Production: tc.prod}); err == nil || c != nil {
			t.Errorf("%s (production %v): accepted", tc.url, tc.prod)
		} else if strings.Contains(err.Error(), "pass") {
			t.Errorf("%s: error repeats the URL: %v", tc.url, err)
		}
	}
	for _, tc := range []struct {
		url  string
		prod bool
	}{
		{"https://api.dev.name.com", false},
		{"https://api.dev.name.com/", false},
		{"https://api.name.com", true},
		{"http://127.0.0.1:8080", false},
	} {
		if _, err := New(Config{User: "example", TokenFile: f, BaseURL: tc.url, Production: tc.prod}); err != nil {
			t.Errorf("%s: %v", tc.url, err)
		}
	}
}

func TestRedirectsNotFollowed(t *testing.T) {
	var mu sync.Mutex
	hits := 0
	target := newStubServer(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
	})
	for _, code := range []int{301, 302, 307, 308} {
		c := stub(t, func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target+r.URL.Path, code)
		})
		if _, err := c.Get(bg, "example.com"); err == nil {
			t.Errorf("%d: followed", code)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if hits != 0 {
		t.Fatalf("the redirect target was called %d times", hits)
	}
}

func TestTokenFileChecks(t *testing.T) {
	if _, err := New(Config{User: "example", TokenFile: tokenFile(t, "abc\n", 0o600)}); err == nil {
		t.Fatal("a 3-character token was accepted")
	}
	if runtime.GOOS == "windows" {
		t.Skip("file modes are Unix")
	}
	for _, mode := range []os.FileMode{0o644, 0o604, 0o444} {
		f := tokenFile(t, "tok-123456", mode)
		_, err := New(Config{User: "example", TokenFile: f})
		if err == nil || !strings.Contains(err.Error(), "chmod 600 "+f) || !strings.Contains(err.Error(), "defaultMode: 0400") {
			t.Errorf("%o: err = %v", mode, err)
		}
	}
	for _, mode := range []os.FileMode{0o600, 0o400, 0o640, 0o440} {
		if _, err := New(Config{User: "example", TokenFile: tokenFile(t, "tok-123456", mode)}); err != nil {
			t.Errorf("%o: %v", mode, err)
		}
	}
}

func TestValidDomain(t *testing.T) {
	for _, d := range []string{"example.com", "a.example", "shop.co.example", "xn--bcher-kva.example", "a-b.example", "1.example",
		strings.Repeat("a", 63) + ".example"} {
		if !validDomain(d) {
			t.Errorf("%q refused", d)
		}
	}
	for _, d := range []string{"", "..", ".", "example", "x.example:getAuthCode", "a..example", "../example.com", ".example.com", "example.com.",
		"example.com/records", "example.com?x", "example.com#x", " example.com", "example.com\n", "-a.example", "a-.example", "a_b.example",
		"bücher.example", "Example.com", "%2e%2e.example", "192.0.2.1", "*.example", strings.Repeat("a", 64) + ".example",
		strings.Repeat("abcdefghi.", 26) + "example"} {
		if validDomain(d) {
			t.Errorf("%q accepted", d)
		}
	}
	for in, want := range map[string]string{"Example.COM": "example.com", "example.com.": "example.com", "a.example.": "a.example"} {
		if d, err := domainName(in); err != nil || d != want {
			t.Errorf("domainName(%q) = %q %v", in, d, err)
		}
	}
	for _, in := range []string{"example.com..", ".", "..", "example."} {
		if d, err := domainName(in); err == nil {
			t.Errorf("domainName(%q) = %q", in, d)
		}
	}
}

func TestEveryMethodChecksTheDomain(t *testing.T) {
	c, fake := newClient(t)
	fake.SetPrice("example.com", registrartest.Price{Purchase: "10.99", Renewal: "12.50"})
	for _, bad := range []string{"x.example:getAuthCode", "..", "example.com/records/1", ""} {
		calls := map[string]error{}
		_, calls["Get"] = c.Get(bg, bad)
		_, calls["Pricing"] = c.Pricing(bg, bad, 1)
		_, calls["AuthCode"] = c.AuthCode(bg, bad)
		calls["SetLock"] = c.SetLock(bg, bad, false)
		calls["SetAutorenew"] = c.SetAutorenew(bg, bad, true)
		calls["SetNameservers"] = c.SetNameservers(bg, bad, []string{"ns1.example.net", "ns2.example.net"})
		_, calls["Records"] = c.Records(bg, bad)
		_, calls["AddRecord"] = c.AddRecord(bg, bad, Record{Host: "www", Type: "CNAME", Answer: "app.example.net"})
		calls["DeleteRecord"] = c.DeleteRecord(bg, bad, 5)
		_, calls["Register"] = c.Register(bg, Registration{Domain: bad, Years: 1, MaxCents: 5000, Contact: contact})
		_, calls["Renew"] = c.Renew(bg, Renewal{Domain: bad, Years: 1, MaxCents: 5000, Expires: fakeExpiry})
		_, calls["Check"] = c.Check(bg, []string{"example.com", bad})
		calls["Point"] = Point(bg, c, bad, []Record{{Host: "www", Type: "CNAME", Answer: "app.example.net"}})
		calls["PointAt"] = PointAt(bg, c, bad, "www", "app.example.net")
		for name, err := range calls {
			if CodeOf(err) != CodeInvalid {
				t.Errorf("%s(%q): err = %v", name, bad, err)
			}
		}
	}
	// Name servers and hosts are checked too.
	if err := c.SetNameservers(bg, "example.com", []string{"ns1.example.net", "ns2.example.net:x"}); CodeOf(err) != CodeInvalid {
		t.Errorf("bad name server: %v", err)
	}
	if err := c.SetNameservers(bg, "example.com", []string{"ns1.example.net"}); CodeOf(err) != CodeInvalid {
		t.Errorf("one name server: %v", err)
	}
	if err := c.DeleteRecord(bg, "example.com", 0); CodeOf(err) != CodeInvalid {
		t.Errorf("record 0: %v", err)
	}
	names := make([]string, MaxCheck+1)
	for i := range names {
		names[i] = fmt.Sprintf("n%d.example", i)
	}
	if _, err := c.Check(bg, names); CodeOf(err) != CodeInvalid {
		t.Errorf("51 names: %v", err)
	}
	if _, err := c.Check(bg, nil); CodeOf(err) != CodeInvalid {
		t.Errorf("no names: %v", err)
	}
	if _, err := c.Search(bg, "sh\nop"); CodeOf(err) != CodeInvalid {
		t.Errorf("search: %v", err)
	}
	if n := len(fake.Requests()); n != 0 {
		t.Fatalf("%d requests were sent: %+v", n, fake.Requests())
	}
}

func TestAddRecordRefusals(t *testing.T) {
	c, fake := newClient(t)
	fake.AddDomain("example.com", fakeExpiry)
	for _, r := range []Record{
		{Host: "www", Type: "NS", Answer: "ns1.example.net"},
		{Host: "_sip", Type: "SRV", Answer: "1 1 5060 sip.example.net"},
		{Host: "www\n", Type: "A", Answer: "192.0.2.1"},
		{Host: "www", Type: "TXT", Answer: "a\x00b"},
		{Host: "www", Type: "TXT", Answer: "a\r\nb"},
		{Host: "../x", Type: "A", Answer: "192.0.2.1"},
		{Host: "w w", Type: "A", Answer: "192.0.2.1"},
		{Host: "www", Type: "A", Answer: " "},
	} {
		if _, err := c.AddRecord(bg, "example.com", r); CodeOf(err) != CodeInvalid {
			t.Errorf("%+v: err = %v", r, err)
		}
	}
	if n := len(fake.Requests()); n != 0 {
		t.Fatalf("%d requests were sent", n)
	}
	for _, r := range []Record{
		{Host: "@", Type: "mx", Answer: "mx.example.net", Priority: 10},
		{Host: "*", Type: "A", Answer: "192.0.2.1"},
		{Host: "_dmarc", Type: "TXT", Answer: "v=DMARC1; p=none"},
	} {
		if _, err := c.AddRecord(bg, "example.com", r); err != nil {
			t.Errorf("%+v: %v", r, err)
		}
	}
}

func TestRecordsPageCap(t *testing.T) {
	c, fake := newClient(t)
	fake.AddDomain("example.com", fakeExpiry)
	for i := 0; i < maxPages+1; i++ {
		fake.AddRecord("example.com", fmt.Sprintf("h%d", i), "A", "192.0.2.1")
	}
	c.pageSize = 1
	if recs, err := c.Records(bg, "example.com"); err == nil || recs != nil {
		t.Fatalf("records = %d, err %v", len(recs), err)
	}
	if n := fake.Count("/records"); n != maxPages {
		t.Fatalf("pages read = %d", n)
	}
	c.pageSize = 2
	if recs, err := c.Records(bg, "example.com"); err != nil || len(recs) != maxPages+1 {
		t.Fatalf("records = %d, err %v", len(recs), err)
	}
}

func TestPointAtChoosesTheType(t *testing.T) {
	z := &fakeZone{}
	if err := PointAt(bg, z, "example.com", "@", "app.example.net"); err != nil {
		t.Fatal(err)
	}
	if err := PointAt(bg, z, "example.com", "www", "app.example.net."); err != nil {
		t.Fatal(err)
	}
	want := `add ANAME "" app.example.net` + "\n" + `add CNAME "www" app.example.net.`
	if got := strings.Join(z.ops, "\n"); got != want {
		t.Fatalf("ops:\n%s\nwant:\n%s", got, want)
	}
	for _, target := range []string{"192.0.2.10", "2001:db8::1", "::ffff:192.0.2.1", "", "app", "app.example.net:80", "http://app.example.net"} {
		if err := PointAt(bg, z, "example.com", "www", target); CodeOf(err) != CodeInvalid {
			t.Errorf("target %q: err = %v", target, err)
		}
	}
	if len(z.ops) != 2 {
		t.Fatalf("ops = %v", z.ops)
	}
}

func TestPointRefusesWhatDoesNotRouteByName(t *testing.T) {
	z := &fakeZone{recs: []Record{
		{ID: 1, Host: "mail", Type: "MX", Answer: "mx.example.net"},
		{ID: 2, Host: "alias", Type: "CNAME", Answer: "elsewhere.example.net"},
	}}
	for name, want := range map[string][]Record{
		"A record":           {{Host: "", Type: "A", Answer: "192.0.2.10"}},
		"AAAA record":        {{Host: "www", Type: "AAAA", Answer: "2001:db8::1"}},
		"CNAME at apex":      {{Host: "@", Type: "CNAME", Answer: "app.example.net"}},
		"ANAME on sub-host":  {{Host: "www", Type: "ANAME", Answer: "app.example.net"}},
		"CNAME to an IP":     {{Host: "www", Type: "CNAME", Answer: "192.0.2.10"}},
		"two routing":        {{Host: "", Type: "ANAME", Answer: "a.example.net"}, {Host: "@", Type: "ANAME", Answer: "b.example.net"}},
		"CNAME and TXT":      {{Host: "www", Type: "CNAME", Answer: "app.example.net"}, {Host: "www", Type: "TXT", Answer: "x"}},
		"CNAME beside MX":    {{Host: "mail", Type: "CNAME", Answer: "app.example.net"}},
		"TXT beside a CNAME": {{Host: "alias", Type: "TXT", Answer: "token=1"}},
		"unknown type":       {{Host: "www", Type: "NS", Answer: "ns1.example.net"}},
	} {
		// The fine record first: nothing is written when any is refused.
		want = append([]Record{{Host: "_ok", Type: "TXT", Answer: "fine"}}, want...)
		if err := Point(bg, z, "example.com", want); CodeOf(err) != CodeInvalid {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if len(z.ops) != 0 {
		t.Fatalf("ops = %v", z.ops)
	}
}

func TestPointAddsBeforeDeleting(t *testing.T) {
	z := &fakeZone{nextID: 100, recs: []Record{
		{ID: 1, Host: "", Type: "A", Answer: "192.0.2.10"},
		{ID: 2, Host: "www", Type: "A", Answer: "192.0.2.10"},
	}}
	if err := PointAt(bg, z, "example.com", "", "app.example.net"); err != nil {
		t.Fatal(err)
	}
	if err := PointAt(bg, z, "example.com", "www", "app.example.net"); err != nil {
		t.Fatal(err)
	}
	// ANAME can stand beside the A while it is replaced; a CNAME cannot.
	want := strings.Join([]string{
		`add ANAME "" app.example.net`,
		`delete A "" 192.0.2.10`,
		`delete A "www" 192.0.2.10`,
		`add CNAME "www" app.example.net`,
	}, "\n")
	if got := strings.Join(z.ops, "\n"); got != want {
		t.Fatalf("ops:\n%s\nwant:\n%s", got, want)
	}
}

func TestPointErrorSaysWhatIsLeft(t *testing.T) {
	// The add fails for a passing reason: the old A stays and says so.
	z := &fakeZone{recs: []Record{{ID: 1, Host: "", Type: "A", Answer: "192.0.2.10"}}, failAdd: []error{errors.New("connection reset")}}
	err := PointAt(bg, z, "example.com", "", "app.example.net")
	if err == nil || !strings.Contains(err.Error(), "example.com now has: A 192.0.2.10") || len(z.ops) != 0 {
		t.Fatalf("err = %v, ops %v", err, z.ops)
	}
	// The registrar refuses an ANAME beside the A: replace it instead.
	z = &fakeZone{recs: []Record{{ID: 1, Host: "", Type: "A", Answer: "192.0.2.10"}}, failAdd: []error{refuse(CodeInvalid, "conflicts with A")}}
	if err := PointAt(bg, z, "example.com", "", "app.example.net"); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(z.ops, "\n"); got != `delete A "" 192.0.2.10`+"\n"+`add ANAME "" app.example.net` {
		t.Fatalf("ops = %v", z.ops)
	}
	// The fallback's own add fails too: the deleted record is put back.
	z = &fakeZone{nextID: 100, recs: []Record{{ID: 1, Host: "", Type: "A", Answer: "192.0.2.10", TTL: 600}},
		failAdd: []error{refuse(CodeInvalid, "conflicts with A"), errors.New("registrar down")}}
	err = PointAt(bg, z, "example.com", "", "app.example.net")
	if err == nil || !strings.Contains(err.Error(), "put back") || !strings.Contains(err.Error(), "example.com now has: A 192.0.2.10") {
		t.Fatalf("err = %v", err)
	}
	if got := strings.Join(z.ops, "\n"); got != `delete A "" 192.0.2.10`+"\n"+`add A "" 192.0.2.10` {
		t.Fatalf("ops = %v", z.ops)
	}
	if len(z.recs) != 1 || z.recs[0].TTL != 600 || z.recs[0].ID == 1 {
		t.Fatalf("recs = %+v", z.recs)
	}
	// A CNAME's add fails after the old record went: it is put back.
	z = &fakeZone{recs: []Record{{ID: 1, Host: "www", Type: "A", Answer: "192.0.2.10"}}, failAdd: []error{errors.New("timeout")}}
	err = PointAt(bg, z, "example.com", "www", "app.example.net")
	if err == nil || !strings.Contains(err.Error(), "put back") || !strings.Contains(err.Error(), "www.example.com now has: A 192.0.2.10") {
		t.Fatalf("err = %v", err)
	}
	// And when the put-back fails too, the error says the host is dark,
	// so the caller can act.
	z = &fakeZone{recs: []Record{{ID: 1, Host: "www", Type: "A", Answer: "192.0.2.10"}}, failAdd: []error{errors.New("timeout"), errors.New("timeout")}}
	err = PointAt(bg, z, "example.com", "www", "app.example.net")
	if err == nil || !strings.Contains(err.Error(), "www.example.com now has no records") {
		t.Fatalf("err = %v", err)
	}
	// A CNAME's deletes fail part-way: the ones removed are put back.
	z = &fakeZone{nextID: 100, recs: []Record{{ID: 1, Host: "www", Type: "A", Answer: "192.0.2.10"}, {ID: 2, Host: "www", Type: "AAAA", Answer: "2001:db8::1"}},
		failDelete: true, deletesOK: 1}
	err = PointAt(bg, z, "example.com", "www", "app.example.net")
	if err == nil || !strings.Contains(err.Error(), "put back") || !strings.Contains(err.Error(), "AAAA 2001:db8::1, A 192.0.2.10") {
		t.Fatalf("err = %v", err)
	}
	if got := strings.Join(z.ops, "\n"); got != `delete A "www" 192.0.2.10`+"\n"+`add A "www" 192.0.2.10` {
		t.Fatalf("ops = %v", z.ops)
	}
	// A failed delete names what is still there.
	z = &fakeZone{recs: []Record{{ID: 1, Host: "", Type: "A", Answer: "192.0.2.10"}}, failDelete: true}
	err = PointAt(bg, z, "example.com", "", "app.example.net")
	if err == nil || !strings.Contains(err.Error(), "A 192.0.2.10") || !strings.Contains(err.Error(), "ANAME app.example.net") {
		t.Fatalf("err = %v", err)
	}
}

func TestPointTXTIsExact(t *testing.T) {
	z := &fakeZone{recs: []Record{{ID: 1, Host: "_check", Type: "TXT", Answer: "Token=ABC"}}}
	if err := Point(bg, z, "example.com", []Record{{Host: "_check", Type: "TXT", Answer: "token=abc"}}); err != nil {
		t.Fatal(err)
	}
	if len(z.ops) != 1 || z.ops[0] != `add TXT "_check" token=abc` {
		t.Fatalf("ops = %v", z.ops)
	}
}

func TestFakeRateLimitAndReplayHeaders(t *testing.T) {
	c, fake := newClient(t)
	fake.AddDomain("example.com", fakeExpiry)
	fake.FailNext("/domains/example.com", 429, `{"message":"Rate Limit Exceeded"}`)
	var waited time.Duration
	c.sleepFn = func(_ context.Context, d time.Duration) error { waited = d; return nil }
	if _, err := c.Get(bg, "example.com"); err != nil || waited != time.Second {
		t.Fatalf("err %v, waited %v", err, waited)
	}

	// The headers themselves, read raw.
	send := func(method, path, key, body string) *http.Response {
		t.Helper()
		req, _ := http.NewRequest(method, fake.URL()+path, strings.NewReader(body))
		req.SetBasicAuth(registrartest.DefaultUser, registrartest.DefaultToken)
		if key != "" {
			req.Header.Set("X-Idempotency-Key", key)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, res.Body)
		res.Body.Close()
		return res
	}
	fake.FailNext("/domains/example.com", 429, `{}`)
	res := send("GET", "/core/v1/domains/example.com", "", "")
	if res.StatusCode != 429 || res.Header.Get("Retry-After") == "" || res.Header.Get("X-RateLimit-Reset") == "" {
		t.Fatalf("429 = %d %v", res.StatusCode, res.Header)
	}
	fake.SetPrice("new.example", registrartest.Price{Purchase: "10.00"})
	body := `{"domain":{"domainName":"new.example","contacts":{"registrant":{},"admin":{},"tech":{},"billing":{}}},"purchasePrice":10,"years":1}`
	if res = send("POST", "/core/v1/domains", "k1", body); res.StatusCode != 200 || res.Header.Get("X-Idempotent-Replay") != "" {
		t.Fatalf("first = %d %v", res.StatusCode, res.Header)
	}
	if res = send("POST", "/core/v1/domains", "k1", body); res.StatusCode != 200 || res.Header.Get("X-Idempotent-Replay") != "true" {
		t.Fatalf("replay = %d %v", res.StatusCode, res.Header)
	}
	if res = send("POST", "/core/v1/domains", "k1", strings.Replace(body, `"years":1`, `"years":2`, 1)); res.StatusCode != 409 {
		t.Fatalf("reused key = %d", res.StatusCode)
	}
}
