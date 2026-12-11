// Package registrartest is a fake Name.com CORE v1 server for tests. It
// listens on 127.0.0.1 only, answers every call the registrar client makes,
// keeps domains and DNS records in memory, and records each request it saw.
// It does not import the registrar package, so either may be tested with it.
package registrartest

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Credentials the fake accepts by default (obviously fake values).
const (
	DefaultUser  = "example-test"
	DefaultToken = "fake-token-0123456789"
)

// Request is one call the fake received.
type Request struct {
	Method string
	URI    string // path and query as sent
	User   string
	Key    string // X-Idempotency-Key
	Body   map[string]any
	Status int // what the fake answered (0: the answer was lost)
	// Replayed: answered from the idempotency cache (X-Idempotent-Replay).
	Replayed bool
}

// Price is a name's per-year price, as Name.com writes it (a JSON number).
type Price struct {
	Purchase string // "10.99"; "" means not sold
	Renewal  string
	Premium  bool
	// Unavailable makes the name not purchasable, with Reason.
	Unavailable bool
	Reason      string
}

type fail struct {
	substr string
	status int
	body   string
	once   bool
	lose   bool // process the request, then drop the connection unanswered
}

// replay is a stored answer to an X-Idempotency-Key.
type replay struct {
	request string // the request it answered, to spot a reused key
	answer  string
}

// Server is the fake. Create one with New; it closes itself with the test.
type Server struct {
	t  testingT
	ts *httptest.Server

	mu      sync.Mutex
	User    string
	Token   string
	reqs    []Request
	prices  map[string]Price
	domains map[string]*domain
	records map[string][]record
	nextRec int64
	nextOrd int64
	replays map[string]replay // idempotency key -> stored answer (domain creation only)
	fails   []fail
	extra   float64 // added to every totalPaid (tax)
	Now     func() time.Time
}

type testingT interface {
	Helper()
	Cleanup(func())
	Fatalf(format string, args ...any)
}

type domain struct {
	Name      string
	Created   time.Time
	Expires   time.Time
	Autorenew bool
	Privacy   bool
	Locked    bool
	NS        []string
	Auth      string
}

type record struct {
	ID       int64  `json:"id"`
	Domain   string `json:"domainName"`
	Host     string `json:"host"`
	Type     string `json:"type"`
	Answer   string `json:"answer"`
	TTL      int    `json:"ttl"`
	Priority int    `json:"priority,omitempty"`
}

// New starts the fake on 127.0.0.1:0.
func New(t testingT) *Server {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("registrartest: cannot listen on 127.0.0.1: %v", err)
	}
	s := &Server{t: t, User: DefaultUser, Token: DefaultToken, Now: time.Now,
		prices: map[string]Price{}, domains: map[string]*domain{}, records: map[string][]record{}, replays: map[string]replay{}, nextRec: 100, nextOrd: 1000}
	s.ts = httptest.NewUnstartedServer(http.HandlerFunc(s.serve))
	s.ts.Listener.Close()
	s.ts.Listener = l
	s.ts.Start()
	t.Cleanup(s.ts.Close)
	return s
}

// URL is the base URL to give the client (Config.BaseURL).
func (s *Server) URL() string { return s.ts.URL }

// SetPrice sets the per-year price of a name; names without one are
// unavailable.
func (s *Server) SetPrice(name string, p Price) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prices[strings.ToLower(name)] = p
}

// FailNext makes the next request whose path contains substr answer status
// and body (once).
func (s *Server) FailNext(substr string, status int, body string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fails = append(s.fails, fail{substr: substr, status: status, body: body, once: true})
}

// LoseAnswerNext makes the next request whose path contains substr go
// through (a renewal renews, a purchase buys) and then drops the connection
// without answering, as when a timeout hits after the registrar acted.
func (s *Server) LoseAnswerNext(substr string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fails = append(s.fails, fail{substr: substr, once: true, lose: true})
}

// ForgetKeys empties the idempotency cache, as Name.com does after about
// an hour.
func (s *Server) ForgetKeys() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.replays = map[string]replay{}
}

// Surcharge adds usd (like "1.50", tax) to every totalPaid from now on.
func (s *Server) Surcharge(usd string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.extra, _ = strconv.ParseFloat(usd, 64)
}

// FailAlways is FailNext without the end.
func (s *Server) FailAlways(substr string, status int, body string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fails = append(s.fails, fail{substr: substr, status: status, body: body})
}

// AddDomain puts an owned domain in the account.
func (s *Server) AddDomain(name string, expires time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.domains[strings.ToLower(name)] = &domain{Name: strings.ToLower(name), Created: expires.AddDate(-1, 0, 0), Expires: expires, Privacy: true, Locked: true, NS: defaultNS(), Auth: "fake-auth-code"}
}

// AddRecord seeds a DNS record and returns its id.
func (s *Server) AddRecord(zone, host, typ, answer string) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextRec++
	s.records[zone] = append(s.records[zone], record{ID: s.nextRec, Domain: zone, Host: host, Type: typ, Answer: answer, TTL: 300})
	return s.nextRec
}

// Requests is a copy of every call received, in order.
func (s *Server) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Request(nil), s.reqs...)
}

// Expires is when the fake says name expires (zero if unknown).
func (s *Server) Expires(name string) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	if d := s.domains[strings.ToLower(name)]; d != nil {
		return d.Expires
	}
	return time.Time{}
}

// Count is how many requests had a path containing substr.
func (s *Server) Count(substr string) int {
	n := 0
	for _, r := range s.Requests() {
		if strings.Contains(r.URI, substr) {
			n++
		}
	}
	return n
}

func defaultNS() []string {
	return []string{"ns1.name.com", "ns2.name.com", "ns3.name.com", "ns4.name.com"}
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	user, pass, _ := r.BasicAuth()
	req := Request{Method: r.Method, URI: r.RequestURI, User: user, Key: r.Header.Get("X-Idempotency-Key")}
	var body map[string]any
	if raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20)); len(raw) > 0 {
		if json.Unmarshal(raw, &body) != nil {
			s.reply(w, &req, 400, `{"message":"Bad Request","details":"body is not JSON"}`)
			return
		}
	}
	req.Body = body
	if user != s.User || pass != s.Token {
		s.reply(w, &req, 401, `{"message":"Unauthorized"}`)
		return
	}
	lose := false
	for i, f := range s.fails {
		if strings.Contains(r.URL.Path, f.substr) {
			if f.once {
				s.fails = append(s.fails[:i], s.fails[i+1:]...)
			}
			if f.lose {
				lose = true
				break
			}
			if f.status == http.StatusTooManyRequests {
				// As Name.com does on a rate limit.
				w.Header().Set("Retry-After", "1")
				w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(s.Now().Add(time.Second).Unix(), 10))
			}
			s.reply(w, &req, f.status, f.body)
			return
		}
	}
	status, out := s.route(r, body, &req)
	if lose {
		s.reqs = append(s.reqs, req)
		if conn, _, err := http.NewResponseController(w).Hijack(); err == nil {
			conn.Close()
		}
		return
	}
	s.reply(w, &req, status, out)
}

func (s *Server) reply(w http.ResponseWriter, req *Request, status int, body string) {
	req.Status = status
	s.reqs = append(s.reqs, *req)
	w.Header().Set("Content-Type", "application/json")
	if req.Replayed {
		w.Header().Set("X-Idempotent-Replay", "true")
	}
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

func jsonOf(v any) string { b, _ := json.Marshal(v); return string(b) }

func errBody(msg, details string) string {
	return jsonOf(map[string]string{"message": msg, "details": details})
}

func years(v any) int {
	if f, ok := v.(float64); ok && f >= 1 && f <= 10 {
		return int(f)
	}
	return 0
}

// total multiplies a per-year price string by n, as a JSON number string.
func total(perYear string, n int) string {
	if perYear == "" {
		return "null"
	}
	r, err := strconv.ParseFloat(perYear, 64)
	if err != nil {
		return "null"
	}
	return strconv.FormatFloat(r*float64(n), 'f', 2, 64)
}

func num(v any) string {
	f, ok := v.(float64)
	if !ok {
		return ""
	}
	return strconv.FormatFloat(f, 'f', 2, 64)
}

func (s *Server) domainJSON(d *domain) map[string]any {
	return map[string]any{"domainName": d.Name, "createDate": d.Created.UTC().Format(time.RFC3339), "expireDate": d.Expires.UTC().Format(time.RFC3339),
		"autorenewEnabled": d.Autorenew, "privacyEnabled": d.Privacy, "locked": d.Locked, "nameservers": d.NS, "contacts": map[string]any{}}
}

func (s *Server) route(r *http.Request, body map[string]any, req *Request) (int, string) {
	p := strings.TrimPrefix(r.URL.EscapedPath(), "/core/v1/")
	if p == r.URL.EscapedPath() {
		return 404, errBody("Not Found", "no such route")
	}
	switch {
	case p == "domains:checkAvailability" && r.Method == "POST":
		return s.check(body, false)
	case p == "domains:search" && r.Method == "POST":
		return s.check(map[string]any{"domainNames": s.like(str(body["keyword"]))}, true)
	case p == "domains" && r.Method == "POST":
		return s.create(body, req)
	}
	rest, ok := strings.CutPrefix(p, "domains/")
	if !ok {
		return 404, errBody("Not Found", "no such route")
	}
	if i := strings.Index(rest, "/records"); i >= 0 {
		return s.recordsRoute(r, rest[:i], rest[i+len("/records"):], body)
	}
	name, action, _ := strings.Cut(rest, ":")
	name = strings.ToLower(name)
	switch {
	case action == "getPricing" && r.Method == "GET":
		n := years(float64(atoi(r.URL.Query().Get("years"))))
		pr, ok := s.prices[name]
		if n == 0 || !ok || pr.Unavailable {
			return 404, errBody("Not Found", "no pricing for that name")
		}
		return 200, `{"premium":` + strconv.FormatBool(pr.Premium) + `,"purchasePrice":` + total(pr.Purchase, n) + `,"renewalPrice":` + total(pr.Renewal, n) + `}`
	case action == "renew" && r.Method == "POST":
		return s.renew(name, body)
	}
	d := s.domains[name]
	if d == nil {
		return 404, errBody("Not Found", "The requested domain does not exist.")
	}
	switch {
	case action == "" && r.Method == "GET":
		return 200, jsonOf(s.domainJSON(d))
	case action == "" && r.Method == "PATCH":
		if v, ok := body["autorenewEnabled"].(bool); ok {
			d.Autorenew = v
		}
		if v, ok := body["locked"].(bool); ok {
			d.Locked = v
		}
		return 200, jsonOf(s.domainJSON(d))
	case action == "getAuthCode" && r.Method == "GET":
		return 200, jsonOf(map[string]string{"authCode": d.Auth})
	case action == "setNameservers" && r.Method == "POST":
		ns := append([]string(nil), asSlice(body["nameservers"])...)
		if len(ns) < 2 {
			return 400, errBody("Bad Request", "at least two name servers")
		}
		d.NS = ns
		return 200, jsonOf(s.domainJSON(d))
	}
	return 404, errBody("Not Found", "no such route")
}

func atoi(s string) int { n, _ := strconv.Atoi(s); return n }

func asSlice(v any) []string {
	var out []string
	if a, ok := v.([]any); ok {
		for _, x := range a {
			if s, ok := x.(string); ok {
				out = append(out, s)
			}
		}
	}
	return out
}

func (s *Server) check(body map[string]any, search bool) (int, string) {
	var res []string
	for _, n := range asSlice(body["domainNames"]) {
		n = strings.ToLower(n)
		pr, ok := s.prices[n]
		if search && !ok {
			continue
		}
		if !ok || pr.Unavailable {
			reason := pr.Reason
			if reason == "" {
				reason = "Domain is not available."
			}
			res = append(res, `{"domainName":`+jsonOf(n)+`,"purchasable":false,"reason":`+jsonOf(reason)+`}`)
			continue
		}
		res = append(res, `{"domainName":`+jsonOf(n)+`,"purchasable":true,"premium":`+strconv.FormatBool(pr.Premium)+
			`,"purchaseType":"registration","purchasePrice":`+total(pr.Purchase, 1)+`,"renewalPrice":`+total(pr.Renewal, 1)+`}`)
	}
	return 200, `{"results":[` + strings.Join(res, ",") + `]}`
}

// like is what the fake suggests for a search: every priced name that
// contains the keyword's first label, by name, as Name.com suggests names
// like the word asked for.
func (s *Server) like(keyword string) []any {
	word, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(keyword)), ".")
	var names []string
	for n := range s.prices {
		if word != "" && strings.Contains(n, word) {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	out := make([]any, len(names))
	for i, n := range names {
		out[i] = n
	}
	return out
}

// paid is a total plus any surcharge, as a JSON number.
func (s *Server) paid(total string) json.Number {
	if s.extra == 0 {
		return json.Number(total)
	}
	f, _ := strconv.ParseFloat(total, 64)
	return json.Number(strconv.FormatFloat(f+s.extra, 'f', 2, 64))
}

// create is CreateDomain. Like Name.com, it remembers X-Idempotency-Key:
// the same key and request again is answered from the cache, the same key
// with a different request is a 409.
func (s *Server) create(body map[string]any, req *Request) (int, string) {
	if req.Key != "" {
		if prev, ok := s.replays[req.Key]; ok {
			if prev.request != jsonOf(body) {
				return 409, errBody("Conflict", "Idempotency key has been reused for a different request")
			}
			req.Replayed = true
			return 200, prev.answer
		}
	}
	dm, _ := body["domain"].(map[string]any)
	name, _ := dm["domainName"].(string)
	name = strings.ToLower(name)
	n := years(body["years"])
	pr, ok := s.prices[name]
	if name == "" || n == 0 || !ok || pr.Unavailable || s.domains[name] != nil {
		return 400, errBody("Bad Request", "Domain is not available")
	}
	if num(body["purchasePrice"]) != total(pr.Purchase, n) {
		return 400, errBody("Bad Request", "Purchase price does not match the current price")
	}
	contacts, _ := dm["contacts"].(map[string]any)
	for _, role := range []string{"registrant", "admin", "tech", "billing"} {
		if _, ok := contacts[role]; !ok {
			return 400, errBody("Bad Request", "missing "+role+" contact")
		}
	}
	now := s.Now().UTC()
	d := &domain{Name: name, Created: now, Expires: now.AddDate(n, 0, 0), Privacy: dm["privacyEnabled"] == true, Autorenew: dm["autorenewEnabled"] == true, Locked: true, NS: defaultNS(), Auth: "fake-auth-code"}
	s.domains[name] = d
	s.nextOrd++
	out := jsonOf(map[string]any{"order": s.nextOrd, "totalPaid": s.paid(total(pr.Purchase, n)), "domain": s.domainJSON(d)})
	if req.Key != "" {
		s.replays[req.Key] = replay{request: jsonOf(body), answer: out}
	}
	return 200, out
}

// renew is RenewDomain. Name.com takes no idempotency key here, so neither
// does the fake: every call renews and charges again.
func (s *Server) renew(name string, body map[string]any) (int, string) {
	d := s.domains[name]
	if d == nil {
		return 404, errBody("Not Found", "The requested domain does not exist.")
	}
	n := years(body["years"])
	pr := s.prices[name]
	if n == 0 || pr.Renewal == "" {
		return 400, errBody("Bad Request", "Invalid years")
	}
	if num(body["purchasePrice"]) != total(pr.Renewal, n) {
		return 400, errBody("Bad Request", "Purchase price does not match the current price")
	}
	d.Expires = d.Expires.AddDate(n, 0, 0)
	s.nextOrd++
	return 200, jsonOf(map[string]any{"order": s.nextOrd, "totalPaid": s.paid(total(pr.Renewal, n)), "domain": s.domainJSON(d)})
}

func (s *Server) recordsRoute(r *http.Request, zone, tail string, body map[string]any) (int, string) {
	zone = strings.ToLower(zone)
	if s.domains[zone] == nil && len(s.records[zone]) == 0 {
		return 404, errBody("Not Found", "The requested domain does not exist.")
	}
	switch {
	case tail == "" && r.Method == "GET":
		per, page := atoi(r.URL.Query().Get("perPage")), atoi(r.URL.Query().Get("page"))
		if per < 1 || per > 1000 {
			per = 1000
		}
		if page < 1 {
			page = 1
		}
		all := s.records[zone]
		lo := min((page-1)*per, len(all))
		hi := min(lo+per, len(all))
		out := map[string]any{"records": append([]record{}, all[lo:hi]...), "totalCount": len(all)}
		if hi < len(all) {
			out["nextPage"] = page + 1
		}
		return 200, jsonOf(out)
	case tail == "" && r.Method == "POST":
		rec := record{Domain: zone, Host: str(body["host"]), Type: str(body["type"]), Answer: str(body["answer"]), TTL: int(fnum(body["ttl"])), Priority: int(fnum(body["priority"]))}
		if rec.Type == "" || rec.Answer == "" || rec.TTL < 300 {
			return 400, errBody("Bad Request", "type, answer and a ttl of at least 300 are required")
		}
		if _, has := body["id"]; has {
			return 400, errBody("Bad Request", "id must not be sent")
		}
		s.nextRec++
		rec.ID = s.nextRec
		s.records[zone] = append(s.records[zone], rec)
		return 200, jsonOf(rec)
	case strings.HasPrefix(tail, "/") && r.Method == "DELETE":
		id, _ := strconv.ParseInt(tail[1:], 10, 64)
		for i, rec := range s.records[zone] {
			if rec.ID == id {
				s.records[zone] = append(s.records[zone][:i], s.records[zone][i+1:]...)
				return 200, `{}`
			}
		}
		return 404, errBody("Not Found", "no such record")
	}
	return 404, errBody("Not Found", "no such route")
}

func str(v any) string   { s, _ := v.(string); return s }
func fnum(v any) float64 { f, _ := v.(float64); return f }

// Records is the zone's records as the fake holds them: host, type, answer.
func (s *Server) Records(zone string) [][3]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out [][3]string
	for _, r := range s.records[strings.ToLower(zone)] {
		out = append(out, [3]string{r.Host, r.Type, r.Answer})
	}
	return out
}
