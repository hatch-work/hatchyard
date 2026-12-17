// Package stripetest is a fake Stripe API for tests. It listens on
// 127.0.0.1 only and serves exactly the endpoints internal/stripe calls,
// records every request, and replays the stored answer for a repeated
// idempotency key as Stripe does (errors included, except 5xx and 429; never
// for DELETE, which Stripe does not make idempotent). A POST without an
// Idempotency-Key is refused. It also signs webhook payloads.
//
// Payment method "pm_card_declined" makes a confirmed payment intent fail
// with a 402 card decline, as Stripe's test card does. A completed setup
// Checkout Session saves a test Visa ending in 4242 (or SetupCard's) for
// the session's customer.
package stripetest

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// Request is one request the fake received.
type Request struct {
	Method         string
	Path           string
	Form           url.Values // query for GET, body for other methods
	IdempotencyKey string
	StripeVersion  string
}

type stored struct {
	fingerprint string
	status      int
	body        []byte
}

type failure struct {
	status             int
	typ, code, message string
}

// Server is the fake. The zero value is not usable; call New.
type Server struct {
	// URL is the base URL to give the client.
	URL string
	// Key is the secret key the fake accepts.
	Key string

	srv *httptest.Server

	mu       sync.Mutex
	seq      int
	now      func() time.Time
	requests []Request
	idem     map[string]stored
	fail     []failure

	customers     map[string]map[string]any
	sessions      map[string]map[string]any
	subscriptions map[string]map[string]any
	prices        map[string]map[string]any
	priceOrder    []string
	intents       map[string]map[string]any
	intentOrder   []string
	products      map[string]map[string]any
	webhooks      map[string]map[string]any
	webhookOrder  []string
	stale         map[string]bool
	methods       map[string]map[string]any
	setupIntents  map[string]map[string]any
	invoices      map[string]map[string]any
	invoiceOrder  []string
	setupCard     [2]string // brand and last four of the next saved card
	loseIntent    bool      // the next payment intent is made, and its answer lost
}

// LoseNextIntent makes the next payment intent go through as usual, and
// then answers 500 instead, as when the answer is lost after Stripe acted.
func (s *Server) LoseNextIntent() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loseIntent = true
}

// ForgetIntent removes a payment intent, so Stripe answers 404 for it and
// lists it no more.
func (s *Server) ForgetIntent(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.intents, id)
	for i, x := range s.intentOrder {
		if x == id {
			s.intentOrder = append(s.intentOrder[:i:i], s.intentOrder[i+1:]...)
			break
		}
	}
}

// SetIntentStatus sets a payment intent's status, as when a processing
// payment settles. It panics when the fake has no such payment intent.
func (s *Server) SetIntentStatus(id, status string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	pi, ok := s.intents[id]
	if !ok {
		panic("stripetest: no payment intent " + id)
	}
	pi["status"] = status
	if status == "succeeded" {
		pi["amount_received"] = pi["amount"]
	}
}

// New starts a fake that accepts key, and closes it when the test ends.
func New(t testing.TB, key string) *Server {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("stripetest: listen: %v", err)
	}
	s := &Server{
		Key:           key,
		now:           time.Now,
		idem:          map[string]stored{},
		customers:     map[string]map[string]any{},
		sessions:      map[string]map[string]any{},
		subscriptions: map[string]map[string]any{},
		prices:        map[string]map[string]any{},
		intents:       map[string]map[string]any{},
		products:      map[string]map[string]any{},
		webhooks:      map[string]map[string]any{},
		methods:       map[string]map[string]any{},
		setupIntents:  map[string]map[string]any{},
		invoices:      map[string]map[string]any{},
		setupCard:     [2]string{"visa", "4242"},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/customers", s.createCustomer)
	mux.HandleFunc("POST /v1/checkout/sessions", s.createSession)
	mux.HandleFunc("GET /v1/checkout/sessions/{id}", s.getSession)
	mux.HandleFunc("GET /v1/customers/{id}", s.getCustomer)
	mux.HandleFunc("POST /v1/customers/{id}", s.updateCustomer)
	mux.HandleFunc("GET /v1/setup_intents/{id}", s.getSetupIntent)
	mux.HandleFunc("GET /v1/invoices", s.listInvoices)
	mux.HandleFunc("POST /v1/invoices/{id}/pay", s.payInvoice)
	mux.HandleFunc("GET /v1/subscriptions/{id}", s.getSubscription)
	mux.HandleFunc("POST /v1/subscriptions/{id}", s.updateSubscription)
	mux.HandleFunc("DELETE /v1/subscriptions/{id}", s.cancelSubscription)
	mux.HandleFunc("GET /v1/prices", s.listPrices)
	mux.HandleFunc("POST /v1/payment_intents", s.createIntent)
	mux.HandleFunc("GET /v1/payment_intents/{id}", s.getIntent)
	mux.HandleFunc("GET /v1/payment_intents", s.listIntents)
	mux.HandleFunc("POST /v1/refunds", s.createRefund)
	mux.HandleFunc("POST /v1/products", s.createProduct)
	mux.HandleFunc("POST /v1/prices", s.createPrice)
	mux.HandleFunc("GET /v1/webhook_endpoints", s.listWebhooks)
	mux.HandleFunc("POST /v1/webhook_endpoints", s.createWebhook)
	s.srv = httptest.NewUnstartedServer(s.wrap(mux))
	s.srv.Listener.Close()
	s.srv.Listener = ln
	s.srv.Start()
	s.URL = s.srv.URL
	t.Cleanup(s.srv.Close)
	return s
}

// SetNow sets the fake's clock (for created and expires_at fields).
func (s *Server) SetNow(now func() time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.now = now
}

// Requests returns a copy of every request received so far.
func (s *Server) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Request(nil), s.requests...)
}

// FailNext makes the next request get a Stripe error answer. Failures queue
// up in order. Like any 4xx answer, it is stored against the request's
// idempotency key and replayed for it.
func (s *Server) FailNext(status int, typ, code, message string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fail = append(s.fail, failure{status, typ, code, message})
}

// AddPrice adds an active recurring price (interval "month" or "year"; empty
// means one-off) and returns its id.
func (s *Server) AddPrice(lookupKey, currency string, unitAmount int64, interval string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := s.newID("price")
	p := map[string]any{
		"id": id, "object": "price", "active": true, "currency": currency,
		"unit_amount": unitAmount, "lookup_key": lookupKey, "product": s.newID("prod"),
		"recurring": nil,
	}
	if interval != "" {
		p["recurring"] = map[string]any{"interval": interval, "interval_count": 1}
	}
	s.prices[id] = p
	s.priceOrder = append(s.priceOrder, id)
	return id
}

// AddWebhookEndpoint adds an enabled webhook endpoint for url, pinned to
// apiVersion ("" means the account's default, sent as null), and returns
// its id.
func (s *Server) AddWebhookEndpoint(url, apiVersion string, events []string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.addWebhook(url, apiVersion, events)
}

// DeleteWebhookEndpoint removes an endpoint, as deleting it in the Stripe
// dashboard does.
func (s *Server) DeleteWebhookEndpoint(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deleteWebhook(id)
}

// ReplayStaleNext makes the next POST to path ("/v1/prices" or
// "/v1/webhook_endpoints") answer 200 with a well-formed object that is not
// in the account, as Stripe does when it replays a stored answer for an
// idempotency key whose object was deleted or archived since.
func (s *Server) ReplayStaleNext(path string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stale == nil {
		s.stale = map[string]bool{}
	}
	s.stale[path] = true
}

// CompleteCheckout marks a session complete, as if the customer paid or,
// in setup mode, saved a card: subscription mode makes a subscription paid
// by a new card, payment mode a succeeded payment intent, and setup mode a
// succeeded setup intent with a new card attached to the customer. It
// returns the session JSON, ready for SignedEvent.
func (s *Server) CompleteCheckout(sessionID string) (json.RawMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cs, ok := s.sessions[sessionID]
	if !ok {
		return nil, fmt.Errorf("stripetest: no session %s", sessionID)
	}
	cs["status"] = "complete"
	if cs["mode"] == "setup" {
		cs["payment_status"] = "no_payment_required"
		pm := s.newMethod(cs["customer"])
		si := s.newID("seti")
		s.setupIntents[si] = map[string]any{
			"id": si, "object": "setup_intent", "status": "succeeded", "customer": cs["customer"],
			"payment_method": pm, "created": s.now().Unix(), "metadata": cs["_si_metadata"],
		}
		cs["setup_intent"] = si
		return json.Marshal(public(cs))
	}
	cs["payment_status"] = "paid"
	if cs["customer"] == nil {
		cus := s.newID("cus")
		s.customers[cus] = map[string]any{"id": cus, "object": "customer", "metadata": map[string]string{}, "livemode": false,
			"invoice_settings": map[string]any{"default_payment_method": nil}}
		cs["customer"] = cus
	}
	lines := cs["_lines"].([]map[string]any)
	if cs["mode"] == "subscription" {
		subID := s.newID("sub")
		var items []map[string]any
		for _, li := range lines {
			items = append(items, map[string]any{
				"id": s.newID("si"), "object": "subscription_item", "price": li["price"],
				"quantity": li["quantity"], "current_period_end": s.now().AddDate(0, 1, 0).Unix(),
			})
		}
		s.subscriptions[subID] = map[string]any{
			"id": subID, "object": "subscription", "customer": cs["customer"], "status": "active",
			"cancel_at_period_end": false, "canceled_at": nil, "created": s.now().Unix(),
			"default_payment_method": s.newMethod(cs["customer"]), "latest_invoice": s.newID("in"),
			"metadata": cs["_sub_metadata"], "livemode": false,
			"items": map[string]any{"object": "list", "data": items},
		}
		cs["subscription"] = subID
	} else {
		piID := s.newID("pi")
		s.intents[piID] = map[string]any{
			"id": piID, "object": "payment_intent", "status": "succeeded",
			"amount": cs["amount_total"], "amount_received": cs["amount_total"],
			"currency": cs["currency"], "customer": cs["customer"],
			"latest_charge": s.newID("ch"), "metadata": cs["_pi_metadata"],
			"payment_method": s.newMethod(nil),
		}
		if cs["_pi_sfu"] != "" {
			// The card is saved on the customer, as with setup_future_usage.
			s.methods[s.intents[piID]["payment_method"].(string)]["customer"] = cs["customer"]
		}
		cs["payment_intent"] = piID
	}
	return json.Marshal(public(cs))
}

// newMethod saves a card payment method for customer (nil for none), the
// brand and last four digits SetupCard set, and returns its id.
func (s *Server) newMethod(customer any) string {
	id := s.newID("pm")
	s.methods[id] = map[string]any{
		"id": id, "object": "payment_method", "type": "card", "created": s.now().Unix(), "customer": customer,
		"card": map[string]any{"brand": s.setupCard[0], "last4": s.setupCard[1], "exp_month": int64(12), "exp_year": int64(2030)},
	}
	return id
}

// SetupCard sets the brand and last four digits of the cards saved from
// now on (a Visa ending in 4242 at first).
func (s *Server) SetupCard(brand, last4 string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.setupCard = [2]string{brand, last4}
}

// SetDefaultCard saves a card with id pmID for customer and makes it the
// customer's default, as a card saved on Billing would be. A confirmed
// payment intent with "pm_card_declined" is declined. It panics when the
// fake has no such customer.
func (s *Server) SetDefaultCard(customer, pmID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.customers[customer]
	if !ok {
		panic("stripetest: no customer " + customer)
	}
	s.methods[pmID] = map[string]any{
		"id": pmID, "object": "payment_method", "type": "card", "created": s.now().Unix(), "customer": customer,
		"card": map[string]any{"brand": s.setupCard[0], "last4": s.setupCard[1], "exp_month": int64(12), "exp_year": int64(2030)},
	}
	c["invoice_settings"] = map[string]any{"default_payment_method": pmID}
}

// SetupIntentJSON is the setup intent id as it stands. It panics when the
// fake has no such setup intent.
func (s *Server) SetupIntentJSON(id string) json.RawMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	si, ok := s.setupIntents[id]
	if !ok {
		panic("stripetest: no setup intent " + id)
	}
	return mustJSON(si)
}

// SetSetupIntent changes the setup intent id in place, as SetSubscription
// does. It panics when the fake has no such setup intent.
func (s *Server) SetSetupIntent(id string, f func(si map[string]any)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	si, ok := s.setupIntents[id]
	if !ok {
		panic("stripetest: no setup intent " + id)
	}
	f(si)
}

// CustomerJSON is the customer id as it stands, its default payment method
// not expanded. It panics when the fake has no such customer.
func (s *Server) CustomerJSON(id string) json.RawMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.customers[id]
	if !ok {
		panic("stripetest: no customer " + id)
	}
	return mustJSON(c)
}

// InvoiceSpec is an invoice for AddInvoice. A zero Created is now; a zero
// PeriodStart and PeriodEnd give the invoice no line.
type InvoiceSpec struct {
	Customer                        string
	Subscription                    string
	Status                          string // "" is paid
	Total                           int64
	Currency                        string // "" is usd
	Created, PeriodStart, PeriodEnd time.Time
}

// AddInvoice adds a finalized invoice (a draft when Status is "draft") and
// returns its id. Listing shows the newest first, the last added first
// among equal times.
func (s *Server) AddInvoice(spec InvoiceSpec) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := s.newID("in")
	status, currency := spec.Status, spec.Currency
	if status == "" {
		status = "paid"
	}
	if currency == "" {
		currency = "usd"
	}
	created := spec.Created
	if created.IsZero() {
		created = s.now()
	}
	paid := int64(0)
	if status == "paid" {
		paid = spec.Total
	}
	var lines []map[string]any
	if !spec.PeriodEnd.IsZero() {
		lines = append(lines, map[string]any{"id": s.newID("il"), "object": "line_item", "amount": spec.Total,
			"period": map[string]any{"start": spec.PeriodStart.Unix(), "end": spec.PeriodEnd.Unix()}})
	}
	in := map[string]any{
		"id": id, "object": "invoice", "number": fmt.Sprintf("TEST-%04d", s.seq), "status": status,
		"customer": spec.Customer, "total": spec.Total, "amount_due": spec.Total, "amount_paid": paid,
		"currency": currency, "created": created.Unix(), "livemode": false,
		"period_start": created.Unix(), "period_end": created.Unix(),
		"hosted_invoice_url": "https://invoice.stripe.com/i/" + id, "invoice_pdf": "https://pay.stripe.com/invoice/" + id + "/pdf",
		"lines": map[string]any{"object": "list", "data": lines},
	}
	if status == "draft" {
		in["hosted_invoice_url"], in["invoice_pdf"], in["number"] = nil, nil, nil
	}
	if spec.Subscription != "" {
		in["parent"] = map[string]any{"type": "subscription_details",
			"subscription_details": map[string]any{"subscription": spec.Subscription}}
	}
	s.invoices[id] = in
	s.invoiceOrder = append(s.invoiceOrder, id)
	return id
}

// InvoiceStatus is the invoice id's status, "" when the fake has none.
func (s *Server) InvoiceStatus(id string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, _ := s.invoices[id]["status"].(string)
	return st
}

// SetPaymentStatus sets a session's payment_status, such as "unpaid" for a
// completed session whose delayed payment is still on its way.
func (s *Server) SetPaymentStatus(sessionID, status string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cs, ok := s.sessions[sessionID]
	if !ok {
		return fmt.Errorf("stripetest: no session %s", sessionID)
	}
	cs["payment_status"] = status
	return nil
}

// SetSubscription changes the subscription id in place, as Stripe would
// (a renewal that fails, a plan changed in the dashboard, a cancel), by calling
// f with it under the fake's lock. Its items are under
// sub["items"].(map[string]any)["data"].([]map[string]any). It panics when
// the fake has no such subscription.
func (s *Server) SetSubscription(id string, f func(sub map[string]any)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sub, ok := s.subscriptions[id]
	if !ok {
		panic("stripetest: no subscription " + id)
	}
	f(sub)
}

// SubscriptionJSON is the subscription id as it stands, ready to be a
// customer.subscription.* event's object. It panics when the fake has no
// such subscription.
func (s *Server) SubscriptionJSON(id string) json.RawMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	sub, ok := s.subscriptions[id]
	if !ok {
		panic("stripetest: no subscription " + id)
	}
	return mustJSON(sub)
}

// InvoiceJSON is an invoice invoiceID billing the subscription subID, ready
// to be an invoice.paid or invoice.payment_failed event's object: paid when
// the subscription is active, open otherwise. Under the pinned API version
// the subscription is at parent.subscription_details.subscription. It panics
// when the fake has no such subscription.
func (s *Server) InvoiceJSON(subID, invoiceID string) json.RawMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	sub, ok := s.subscriptions[subID]
	if !ok {
		panic("stripetest: no subscription " + subID)
	}
	var amount int64
	currency := ""
	if items, _ := sub["items"].(map[string]any)["data"].([]map[string]any); len(items) > 0 {
		if p, ok := items[0]["price"].(map[string]any); ok {
			amount, _ = p["unit_amount"].(int64)
			currency, _ = p["currency"].(string)
		}
	}
	status, paid := "open", int64(0)
	if sub["status"] == "active" {
		status, paid = "paid", amount
	}
	return mustJSON(map[string]any{
		"id": invoiceID, "object": "invoice", "status": status, "customer": sub["customer"],
		"amount_due": amount, "amount_paid": paid, "currency": currency,
		"billing_reason": "subscription_cycle", "created": s.now().Unix(), "livemode": false,
		"parent": map[string]any{
			"type":                 "subscription_details",
			"subscription_details": map[string]any{"subscription": subID},
		},
	})
}

// ExpireCheckout marks an open session expired, as Stripe does when nobody
// pays in time, and returns it, ready to be a checkout.session.expired
// event's object. It panics when the fake has no such session.
func (s *Server) ExpireCheckout(sessionID string) json.RawMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	cs, ok := s.sessions[sessionID]
	if !ok {
		panic("stripetest: no session " + sessionID)
	}
	if cs["status"] == "open" {
		cs["status"] = "expired"
	}
	return mustJSON(public(cs))
}

func mustJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

// Event describes a webhook event for SignedEvent.
type Event struct {
	ID                 string
	Type               string
	Created            time.Time
	Livemode           bool
	Object             json.RawMessage
	PreviousAttributes json.RawMessage // optional
	APIVersion         string          // empty means 2025-03-31.basil
}

// SignedEvent builds an event payload and a valid Stripe-Signature header
// for it, signed at time at with the webhook signing secret.
func SignedEvent(secret string, at time.Time, e Event) (payload []byte, header string) {
	data := map[string]any{"object": e.Object}
	if len(e.PreviousAttributes) > 0 {
		data["previous_attributes"] = e.PreviousAttributes
	}
	version := e.APIVersion
	if version == "" {
		version = "2025-03-31.basil"
	}
	payload, err := json.Marshal(map[string]any{
		"id": e.ID, "object": "event", "type": e.Type, "created": e.Created.Unix(),
		"livemode": e.Livemode, "api_version": version, "data": data,
	})
	if err != nil {
		panic(err)
	}
	return payload, Sign(payload, secret, at)
}

// Sign returns a Stripe-Signature header for payload: "t=<unix>,v1=<hex>".
func Sign(payload []byte, secret string, at time.Time) string {
	ts := strconv.FormatInt(at.Unix(), 10)
	return "t=" + ts + ",v1=" + Signature(payload, secret, at)
}

// Signature returns the bare hex v1 signature, to build odd headers in tests.
func Signature(payload []byte, secret string, at time.Time) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(strconv.FormatInt(at.Unix(), 10) + "."))
	mac.Write(payload)
	return hex.EncodeToString(mac.Sum(nil))
}

// --- plumbing ---

func (s *Server) newID(prefix string) string {
	s.seq++
	return fmt.Sprintf("%s_test%d", prefix, s.seq)
}

// public drops the fake's private "_" fields.
func public(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		if !strings.HasPrefix(k, "_") {
			out[k] = v
		}
	}
	return out
}

type recorder struct {
	status int
	header http.Header
	body   []byte
}

func (r *recorder) Header() http.Header         { return r.header }
func (r *recorder) WriteHeader(code int)        { r.status = code }
func (r *recorder) Write(b []byte) (int, error) { r.body = append(r.body, b...); return len(b), nil }

// wrap checks the key, records the request, injects failures and handles
// idempotency. Handlers run one at a time under s.mu.
func (s *Server) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		var form url.Values
		if r.Method == http.MethodGet {
			form = r.URL.Query()
		} else {
			form, _ = url.ParseQuery(string(body))
		}
		r.Form = form
		idemKey := r.Header.Get("Idempotency-Key")

		s.mu.Lock()
		defer s.mu.Unlock()
		s.requests = append(s.requests, Request{
			Method: r.Method, Path: r.URL.Path, Form: form,
			IdempotencyKey: idemKey, StripeVersion: r.Header.Get("Stripe-Version"),
		})
		reqID := s.newID("req")
		w.Header().Set("Request-Id", reqID)
		w.Header().Set("Content-Type", "application/json")

		if r.Header.Get("Authorization") != "Bearer "+s.Key {
			writeErr(w, http.StatusUnauthorized, "invalid_request_error", "", "Invalid API Key provided.")
			return
		}
		if r.Method == http.MethodPost && idemKey == "" {
			writeErr(w, http.StatusBadRequest, "invalid_request_error", "idempotency_key_missing",
				"This fake needs an Idempotency-Key on every POST.")
			return
		}
		fp := r.Method + " " + r.URL.Path + "?" + form.Encode()
		if r.Method == http.MethodPost {
			if st, ok := s.idem[idemKey]; ok {
				if st.fingerprint != fp {
					writeErr(w, http.StatusBadRequest, "idempotency_error", "",
						"Keys for idempotent requests can only be used with the same parameters they were first used with.")
					return
				}
				w.Header().Set("Idempotent-Replayed", "true")
				w.WriteHeader(st.status)
				_, _ = w.Write(st.body)
				return
			}
		}
		rec := &recorder{status: http.StatusOK, header: w.Header()}
		if len(s.fail) > 0 {
			f := s.fail[0]
			s.fail = s.fail[1:]
			writeErr(rec, f.status, f.typ, f.code, f.message)
		} else {
			next.ServeHTTP(rec, r)
		}
		if r.Method == http.MethodPost && rec.status < 500 && rec.status != http.StatusTooManyRequests {
			s.idem[idemKey] = stored{fp, rec.status, rec.body}
		}
		w.WriteHeader(rec.status)
		_, _ = w.Write(rec.body)
	})
}

func writeErr(w http.ResponseWriter, status int, typ, code, message string) {
	writeErrWith(w, status, typ, code, message, nil)
}

func writeErrWith(w http.ResponseWriter, status int, typ, code, message string, extra map[string]any) {
	e := map[string]any{"type": typ, "message": message}
	if code != "" {
		e["code"] = code
	}
	for k, v := range extra {
		e[k] = v
	}
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": e})
}

func writeJSON(w http.ResponseWriter, v any) {
	_ = json.NewEncoder(w).Encode(v)
}

func missing(w http.ResponseWriter, what, id string) {
	writeErr(w, http.StatusNotFound, "invalid_request_error", "resource_missing", fmt.Sprintf("No such %s: '%s'", what, id))
}

func required(w http.ResponseWriter, form url.Values, keys ...string) bool {
	for _, k := range keys {
		if form.Get(k) == "" {
			writeErr(w, http.StatusBadRequest, "invalid_request_error", "parameter_missing", "Missing required param: "+k+".")
			return false
		}
	}
	return true
}

// nested collects form keys like prefix[k] into a map.
func nested(form url.Values, prefix string) map[string]string {
	out := map[string]string{}
	for k, v := range form {
		if strings.HasPrefix(k, prefix+"[") && strings.HasSuffix(k, "]") {
			inner := k[len(prefix)+1 : len(k)-1]
			if !strings.Contains(inner, "[") {
				out[inner] = v[0]
			}
		}
	}
	return out
}

func (s *Server) createCustomer(w http.ResponseWriter, r *http.Request) {
	id := s.newID("cus")
	c := map[string]any{
		"id": id, "object": "customer", "email": r.Form.Get("email"), "name": r.Form.Get("name"),
		"metadata": nested(r.Form, "metadata"), "livemode": false, "created": s.now().Unix(),
		"invoice_settings": map[string]any{"default_payment_method": nil},
	}
	s.customers[id] = c
	writeJSON(w, c)
}

func (s *Server) createSession(w http.ResponseWriter, r *http.Request) {
	f := r.Form
	if !required(w, f, "mode", "success_url", "cancel_url") {
		return
	}
	mode := f.Get("mode")
	if mode != "subscription" && mode != "payment" && mode != "setup" {
		writeErr(w, http.StatusBadRequest, "invalid_request_error", "parameter_invalid_empty", "Invalid mode.")
		return
	}
	if mode == "setup" && f.Get("currency") == "" {
		writeErr(w, http.StatusBadRequest, "invalid_request_error", "parameter_missing", "Missing required param: currency.")
		return
	}
	var customer any
	if c := f.Get("customer"); c != "" {
		if _, ok := s.customers[c]; !ok {
			writeErr(w, http.StatusBadRequest, "invalid_request_error", "resource_missing", "No such customer: '"+c+"'")
			return
		}
		customer = c
	}
	var lines []map[string]any
	var total int64
	currency := ""
	for i := 0; ; i++ {
		p := fmt.Sprintf("line_items[%d]", i)
		price := f.Get(p + "[price]")
		amount := f.Get(p + "[price_data][unit_amount]")
		if price == "" && amount == "" {
			break
		}
		q, _ := strconv.ParseInt(f.Get(p+"[quantity]"), 10, 64)
		if q <= 0 {
			q = 1
		}
		var pobj map[string]any
		if price != "" {
			var ok bool
			if pobj, ok = s.prices[price]; !ok {
				writeErr(w, http.StatusBadRequest, "invalid_request_error", "resource_missing", "No such price: '"+price+"'")
				return
			}
		} else {
			ua, _ := strconv.ParseInt(amount, 10, 64)
			pobj = map[string]any{
				"id": s.newID("price"), "object": "price", "active": false,
				"currency": f.Get(p + "[price_data][currency]"), "unit_amount": ua,
				"product": s.newID("prod"), "recurring": nil, "lookup_key": nil,
			}
		}
		total += pobj["unit_amount"].(int64) * q
		currency = pobj["currency"].(string)
		lines = append(lines, map[string]any{"price": pobj, "quantity": q})
	}
	switch {
	case mode == "setup" && len(lines) > 0:
		writeErr(w, http.StatusBadRequest, "invalid_request_error", "parameter_unknown", "line_items cannot be used in setup mode.")
		return
	case mode != "setup" && len(lines) == 0:
		writeErr(w, http.StatusBadRequest, "invalid_request_error", "parameter_missing", "Missing required param: line_items.")
		return
	case mode == "setup":
		currency = f.Get("currency")
	}
	id := s.newID("cs")
	expires := s.now().Add(24 * time.Hour).Unix()
	if e := f.Get("expires_at"); e != "" {
		expires, _ = strconv.ParseInt(e, 10, 64)
	}
	cs := map[string]any{
		"id": id, "object": "checkout.session", "url": s.URL + "/pay/" + id, "mode": mode,
		"status": "open", "payment_status": "unpaid", "customer": customer,
		"subscription": nil, "payment_intent": nil, "setup_intent": nil,
		"client_reference_id": f.Get("client_reference_id"), "metadata": nested(f, "metadata"),
		"amount_total": total, "currency": currency, "expires_at": expires,
		"created": s.now().Unix(), "livemode": false,
		"success_url": f.Get("success_url"), "cancel_url": f.Get("cancel_url"),
		"_lines": lines, "_sub_metadata": nested(f, "subscription_data[metadata]"),
		"_pi_metadata": nested(f, "payment_intent_data[metadata]"),
		"_pi_sfu":      f.Get("payment_intent_data[setup_future_usage]"),
		"_si_metadata": nested(f, "setup_intent_data[metadata]"),
	}
	s.sessions[id] = cs
	writeJSON(w, public(cs))
}

func (s *Server) getSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	cs, ok := s.sessions[id]
	if !ok {
		missing(w, "checkout.session", id)
		return
	}
	writeJSON(w, public(cs))
}

// expanded is m with each field in fields that names a saved payment
// method replaced by the method, as an expand[] asks.
func (s *Server) expanded(m map[string]any, fields map[string]bool) map[string]any {
	out := public(m)
	for _, f := range []string{"payment_method", "default_payment_method"} {
		if id, ok := out[f].(string); ok && fields[f] && s.methods[id] != nil {
			out[f] = s.methods[id]
		}
	}
	if fields["invoice_settings.default_payment_method"] {
		is, _ := out["invoice_settings"].(map[string]any)
		if id, ok := is["default_payment_method"].(string); ok && s.methods[id] != nil {
			out["invoice_settings"] = map[string]any{"default_payment_method": s.methods[id]}
		}
	}
	return out
}

func expandOf(form url.Values) map[string]bool {
	out := map[string]bool{}
	for _, e := range form["expand[]"] {
		out[e] = true
	}
	return out
}

func (s *Server) getCustomer(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	c, ok := s.customers[id]
	if !ok {
		missing(w, "customer", id)
		return
	}
	writeJSON(w, s.expanded(c, expandOf(r.Form)))
}

// updateCustomer sets invoice_settings[default_payment_method], which must
// be a payment method attached to the customer, as in Stripe.
func (s *Server) updateCustomer(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	c, ok := s.customers[id]
	if !ok {
		missing(w, "customer", id)
		return
	}
	if !required(w, r.Form, "invoice_settings[default_payment_method]") {
		return
	}
	pm := r.Form.Get("invoice_settings[default_payment_method]")
	if m, ok := s.methods[pm]; !ok || m["customer"] != id {
		writeErr(w, http.StatusBadRequest, "invalid_request_error", "resource_missing",
			"No such PaymentMethod: '"+pm+"'; it must be attached to the customer.")
		return
	}
	c["invoice_settings"] = map[string]any{"default_payment_method": pm}
	writeJSON(w, public(c))
}

func (s *Server) getSetupIntent(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	si, ok := s.setupIntents[id]
	if !ok {
		missing(w, "setup_intent", id)
		return
	}
	writeJSON(w, s.expanded(si, expandOf(r.Form)))
}

// listInvoices lists a customer's invoices, newest first, limit at a time
// after starting_after, as Stripe does.
func (s *Server) listInvoices(w http.ResponseWriter, r *http.Request) {
	f := r.Form
	limit := 10
	if l := f.Get("limit"); l != "" {
		n, err := strconv.Atoi(l)
		if err != nil || n < 1 || n > 100 {
			writeErr(w, http.StatusBadRequest, "invalid_request_error", "parameter_invalid_integer", "Invalid limit.")
			return
		}
		limit = n
	}
	var all []map[string]any
	for i := len(s.invoiceOrder) - 1; i >= 0; i-- {
		in := s.invoices[s.invoiceOrder[i]]
		if c := f.Get("customer"); c != "" && in["customer"] != c {
			continue
		}
		all = append(all, in)
	}
	// Newest first; among equal times the last added first.
	for i := 1; i < len(all); i++ {
		for j := i; j > 0 && all[j]["created"].(int64) > all[j-1]["created"].(int64); j-- {
			all[j], all[j-1] = all[j-1], all[j]
		}
	}
	if after := f.Get("starting_after"); after != "" {
		at := -1
		for i, in := range all {
			if in["id"] == after {
				at = i
			}
		}
		if at < 0 {
			missing(w, "invoice", after)
			return
		}
		all = all[at+1:]
	}
	more := len(all) > limit
	if more {
		all = all[:limit]
	}
	if all == nil {
		all = []map[string]any{}
	}
	writeJSON(w, map[string]any{"object": "list", "url": "/v1/invoices", "has_more": more, "data": all})
}

// payInvoice pays an open invoice in full.
func (s *Server) payInvoice(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	in, ok := s.invoices[id]
	if !ok {
		missing(w, "invoice", id)
		return
	}
	if in["status"] != "open" {
		writeErr(w, http.StatusBadRequest, "invalid_request_error", "invoice_not_open", "Invoice is not open: it is "+fmt.Sprint(in["status"])+".")
		return
	}
	in["status"], in["amount_paid"] = "paid", in["amount_due"]
	writeJSON(w, in)
}

func (s *Server) getSubscription(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	sub, ok := s.subscriptions[id]
	if !ok {
		missing(w, "subscription", id)
		return
	}
	writeJSON(w, s.expanded(sub, expandOf(r.Form)))
}

// updateSubscription changes the item's price (items[0], with
// proration_behavior and payment_behavior), cancel_at_period_end, or
// default_payment_method: at least one of the three, as the client sends
// them.
func (s *Server) updateSubscription(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	sub, ok := s.subscriptions[id]
	if !ok {
		missing(w, "subscription", id)
		return
	}
	f := r.Form
	items := f.Get("items[0][id]") != "" || f.Get("items[0][price]") != ""
	cancel, pm := f.Get("cancel_at_period_end"), f.Get("default_payment_method")
	if !items && cancel == "" && pm == "" {
		writeErr(w, http.StatusBadRequest, "invalid_request_error", "parameter_missing", "Nothing to update.")
		return
	}
	if sub["status"] == "canceled" {
		writeErr(w, http.StatusBadRequest, "invalid_request_error", "",
			"A canceled subscription can only update its cancellation_details and metadata.")
		return
	}
	if cancel != "" && cancel != "true" && cancel != "false" {
		writeErr(w, http.StatusBadRequest, "invalid_request_error", "parameter_invalid", "Invalid boolean: "+cancel)
		return
	}
	if pm != "" {
		if m, ok := s.methods[pm]; !ok || m["customer"] != sub["customer"] {
			writeErr(w, http.StatusBadRequest, "invalid_request_error", "resource_missing",
				"No such PaymentMethod: '"+pm+"'; it must be attached to the subscription's customer.")
			return
		}
	}
	var price map[string]any
	if items {
		if !required(w, f, "items[0][id]", "items[0][price]", "proration_behavior", "payment_behavior") {
			return
		}
		switch f.Get("proration_behavior") {
		case "always_invoice", "create_prorations", "none":
		default:
			writeErr(w, http.StatusBadRequest, "invalid_request_error", "parameter_invalid", "Invalid proration_behavior.")
			return
		}
		switch f.Get("payment_behavior") {
		case "allow_incomplete", "default_incomplete", "error_if_incomplete", "pending_if_incomplete":
		default:
			writeErr(w, http.StatusBadRequest, "invalid_request_error", "parameter_invalid", "Invalid payment_behavior.")
			return
		}
		priceID := f.Get("items[0][price]")
		if price, ok = s.prices[priceID]; !ok {
			writeErr(w, http.StatusBadRequest, "invalid_request_error", "resource_missing", "No such price: '"+priceID+"'")
			return
		}
		found := false
		for _, it := range sub["items"].(map[string]any)["data"].([]map[string]any) {
			if it["id"] == f.Get("items[0][id]") {
				found = true
			}
		}
		if !found {
			writeErr(w, http.StatusBadRequest, "invalid_request_error", "resource_missing", "No such subscription item.")
			return
		}
	}
	if price != nil {
		var oldInterval any
		for _, it := range sub["items"].(map[string]any)["data"].([]map[string]any) {
			if it["id"] == f.Get("items[0][id]") {
				if old, ok := it["price"].(map[string]any); ok {
					oldInterval = intervalOf(old)
				}
				it["price"] = price
				if intervalOf(price) != oldInterval {
					// A new interval starts a new period now, invoiced at once.
					it["current_period_end"] = periodEnd(s.now(), intervalOf(price))
				}
			}
		}
		if f.Get("proration_behavior") == "always_invoice" || intervalOf(price) != oldInterval {
			// The change is invoiced at once: a new latest invoice.
			sub["latest_invoice"] = s.newID("in")
		}
	}
	if cancel != "" {
		sub["cancel_at_period_end"] = cancel == "true"
	}
	if pm != "" {
		sub["default_payment_method"] = pm
	}
	writeJSON(w, sub)
}

// intervalOf is a price's recurring interval, nil for a one-off price.
func intervalOf(price map[string]any) any {
	if rec, ok := price["recurring"].(map[string]any); ok {
		return rec["interval"]
	}
	return nil
}

// periodEnd is the end of a period of interval starting at from.
func periodEnd(from time.Time, interval any) int64 {
	if interval == "year" {
		return from.AddDate(1, 0, 0).Unix()
	}
	return from.AddDate(0, 1, 0).Unix()
}

func (s *Server) cancelSubscription(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	sub, ok := s.subscriptions[id]
	if !ok {
		missing(w, "subscription", id)
		return
	}
	if sub["status"] == "canceled" {
		writeErr(w, http.StatusBadRequest, "invalid_request_error", "",
			"A canceled subscription can only update its cancellation_details and metadata.")
		return
	}
	sub["status"] = "canceled"
	sub["canceled_at"] = s.now().Unix()
	writeJSON(w, sub)
}

func (s *Server) listPrices(w http.ResponseWriter, r *http.Request) {
	keys := r.Form["lookup_keys[]"]
	activeOnly := r.Form.Get("active") == "true"
	data := []map[string]any{}
	for _, id := range s.priceOrder {
		p := s.prices[id]
		if activeOnly && p["active"] != true {
			continue
		}
		if len(keys) > 0 {
			match := false
			for _, k := range keys {
				if p["lookup_key"] == k {
					match = true
				}
			}
			if !match {
				continue
			}
		}
		data = append(data, p)
	}
	writeJSON(w, map[string]any{"object": "list", "url": "/v1/prices", "has_more": false, "data": data})
}

func (s *Server) createIntent(w http.ResponseWriter, r *http.Request) {
	f := r.Form
	if !required(w, f, "amount", "currency") {
		return
	}
	amount, err := strconv.ParseInt(f.Get("amount"), 10, 64)
	if err != nil || amount <= 0 {
		writeErr(w, http.StatusBadRequest, "invalid_request_error", "amount_too_small", "Amount must be positive.")
		return
	}
	confirm := f.Get("confirm") == "true"
	if confirm && f.Get("payment_method") == "" {
		writeErr(w, http.StatusBadRequest, "invalid_request_error", "parameter_missing", "Missing required param: payment_method.")
		return
	}
	// Automatic payment methods are on by default, so confirming needs a
	// return_url unless redirects are turned off.
	if confirm && f.Get("return_url") == "" &&
		(f.Get("automatic_payment_methods[enabled]") != "true" || f.Get("automatic_payment_methods[allow_redirects]") != "never") {
		writeErr(w, http.StatusBadRequest, "invalid_request_error", "",
			"This PaymentIntent is configured to accept payment methods enabled in your Dashboard that require redirects; pass a return_url or set automatic_payment_methods[allow_redirects] to never.")
		return
	}
	id := s.newID("pi")
	pi := map[string]any{
		"id": id, "object": "payment_intent", "status": "requires_confirmation", "amount": amount,
		"amount_received": int64(0), "currency": f.Get("currency"), "customer": f.Get("customer"),
		"latest_charge": nil, "metadata": nested(f, "metadata"),
	}
	if f.Get("payment_method") == "pm_card_missing" {
		// A test card Stripe no longer has.
		writeErrWith(w, http.StatusBadRequest, "invalid_request_error", "resource_missing", "No such PaymentMethod: 'pm_card_missing'",
			map[string]any{"param": "payment_method"})
		return
	}
	if f.Get("payment_method") == "pm_bad_request" {
		// A test card Stripe refuses the request for, as it does a
		// payment method it cannot use: nothing is made.
		writeErr(w, http.StatusBadRequest, "invalid_request_error", "payment_method_unexpected_state", "The payment method cannot be used.")
		return
	}
	pi["created"], pi["payment_method"], pi["last_payment_error"] = s.now().Unix(), f.Get("payment_method"), nil
	s.intents[id] = pi
	s.intentOrder = append(s.intentOrder, id)
	// Test cards: pm_card_declined is a soft decline, pm_card_lost a hard
	// one, pm_card_processing stays processing (pm_bad_request is refused
	// above).
	if decline := map[string]string{"pm_card_declined": "generic_decline", "pm_card_lost": "lost_card"}[f.Get("payment_method")]; confirm && decline != "" {
		pi["status"] = "requires_payment_method"
		pi["last_payment_error"] = map[string]any{"code": "card_declined", "decline_code": decline}
		writeErrWith(w, http.StatusPaymentRequired, "card_error", "card_declined", "Your card was declined.",
			map[string]any{"decline_code": decline, "payment_intent": public(pi)})
		return
	}
	switch {
	case confirm && f.Get("payment_method") == "pm_card_processing":
		pi["status"] = "processing"
	case confirm:
		pi["status"], pi["amount_received"], pi["latest_charge"] = "succeeded", amount, s.newID("ch")
	}
	if s.loseIntent {
		s.loseIntent = false
		writeErr(w, http.StatusInternalServerError, "api_error", "", "The answer was lost.")
		return
	}
	writeJSON(w, public(pi))
}

// listIntents lists payment intents by customer and created[gte], newest
// first, in one page.
func (s *Server) listIntents(w http.ResponseWriter, r *http.Request) {
	f := r.Form
	since, _ := strconv.ParseInt(f.Get("created[gte]"), 10, 64)
	var data []map[string]any
	for i := len(s.intentOrder) - 1; i >= 0; i-- {
		pi := s.intents[s.intentOrder[i]]
		if c := f.Get("customer"); c != "" && pi["customer"] != c {
			continue
		}
		if created, _ := pi["created"].(int64); created < since {
			continue
		}
		data = append(data, public(pi))
	}
	writeJSON(w, map[string]any{"object": "list", "url": "/v1/payment_intents", "has_more": false, "data": data})
}

func (s *Server) getIntent(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	pi, ok := s.intents[id]
	if !ok {
		missing(w, "payment_intent", id)
		return
	}
	writeJSON(w, public(pi))
}

func (s *Server) createRefund(w http.ResponseWriter, r *http.Request) {
	if !required(w, r.Form, "payment_intent") {
		return
	}
	piID := r.Form.Get("payment_intent")
	pi, ok := s.intents[piID]
	if !ok {
		writeErr(w, http.StatusBadRequest, "invalid_request_error", "resource_missing", "No such payment_intent: '"+piID+"'")
		return
	}
	received, _ := pi["amount_received"].(int64)
	refunded, _ := pi["_refunded"].(int64)
	left := received - refunded
	if left <= 0 {
		writeErr(w, http.StatusBadRequest, "invalid_request_error", "charge_already_refunded", "This payment has already been refunded.")
		return
	}
	amount := left
	if a := r.Form.Get("amount"); a != "" {
		n, err := strconv.ParseInt(a, 10, 64)
		if err != nil || n <= 0 {
			writeErr(w, http.StatusBadRequest, "invalid_request_error", "parameter_invalid_integer", "Invalid amount.")
			return
		}
		if n > left {
			writeErr(w, http.StatusBadRequest, "invalid_request_error", "amount_too_large",
				"Refund amount is greater than the amount left to refund.")
			return
		}
		amount = n
	}
	pi["_refunded"] = refunded + amount
	writeJSON(w, map[string]any{
		"id": s.newID("re"), "object": "refund", "status": "succeeded", "amount": amount,
		"currency": pi["currency"], "payment_intent": piID, "charge": pi["latest_charge"],
		"metadata": nested(r.Form, "metadata"),
	})
}

func (s *Server) createProduct(w http.ResponseWriter, r *http.Request) {
	if !required(w, r.Form, "name") {
		return
	}
	id := s.newID("prod")
	p := map[string]any{
		"id": id, "object": "product", "name": r.Form.Get("name"), "active": true,
		"metadata": nested(r.Form, "metadata"), "livemode": false, "created": s.now().Unix(),
	}
	s.products[id] = p
	writeJSON(w, p)
}

// knownProduct is a product made here, or one an AddPrice price names.
func (s *Server) knownProduct(id string) bool {
	if _, ok := s.products[id]; ok {
		return true
	}
	for _, p := range s.prices {
		if p["product"] == id {
			return true
		}
	}
	return false
}

// createPrice makes a price. As in Stripe, a lookup key another price has
// is refused unless transfer_lookup_key=true, which moves it to this price
// (the old price stays active, without a lookup key).
func (s *Server) createPrice(w http.ResponseWriter, r *http.Request) {
	f := r.Form
	if !required(w, f, "product", "currency", "unit_amount") {
		return
	}
	product := f.Get("product")
	if !s.knownProduct(product) {
		writeErr(w, http.StatusBadRequest, "invalid_request_error", "resource_missing", "No such product: '"+product+"'")
		return
	}
	amount, err := strconv.ParseInt(f.Get("unit_amount"), 10, 64)
	if err != nil || amount <= 0 {
		writeErr(w, http.StatusBadRequest, "invalid_request_error", "parameter_invalid_integer", "Invalid unit_amount.")
		return
	}
	var recurring any
	switch iv := f.Get("recurring[interval]"); iv {
	case "":
	case "day", "week", "month", "year":
		recurring = map[string]any{"interval": iv, "interval_count": 1}
	default:
		writeErr(w, http.StatusBadRequest, "invalid_request_error", "parameter_invalid", "Invalid recurring[interval].")
		return
	}
	if s.takeStale("/v1/prices") {
		writeJSON(w, map[string]any{
			"id": s.newID("price"), "object": "price", "active": false, "currency": f.Get("currency"),
			"unit_amount": amount, "lookup_key": nil, "product": product, "recurring": recurring,
		})
		return
	}
	var lookup any
	if k := f.Get("lookup_key"); k != "" {
		lookup = k
		var holder map[string]any
		for _, id := range s.priceOrder {
			if s.prices[id]["lookup_key"] == k {
				holder = s.prices[id]
			}
		}
		if holder != nil {
			if f.Get("transfer_lookup_key") != "true" {
				writeErr(w, http.StatusBadRequest, "invalid_request_error", "lookup_key_exists",
					fmt.Sprintf("A price (`%s`) already uses that lookup key.", holder["id"]))
				return
			}
			holder["lookup_key"] = nil
		}
	}
	id := s.newID("price")
	p := map[string]any{
		"id": id, "object": "price", "active": true, "currency": f.Get("currency"),
		"unit_amount": amount, "lookup_key": lookup, "product": product, "recurring": recurring,
	}
	s.prices[id] = p
	s.priceOrder = append(s.priceOrder, id)
	writeJSON(w, p)
}

func (s *Server) addWebhook(url, apiVersion string, events []string) string {
	id := s.newID("we")
	var version any
	if apiVersion != "" {
		version = apiVersion
	}
	s.webhooks[id] = map[string]any{
		"id": id, "object": "webhook_endpoint", "url": url, "api_version": version,
		"status": "enabled", "enabled_events": append([]string(nil), events...),
		"livemode": false, "created": s.now().Unix(),
	}
	s.webhookOrder = append(s.webhookOrder, id)
	return id
}

// listWebhooks lists endpoints, oldest first, without their secrets, as
// Stripe never shows a secret after the endpoint is made.
func (s *Server) listWebhooks(w http.ResponseWriter, r *http.Request) {
	data := []map[string]any{}
	for _, id := range s.webhookOrder {
		data = append(data, s.webhooks[id])
	}
	writeJSON(w, map[string]any{"object": "list", "url": "/v1/webhook_endpoints", "has_more": false, "data": data})
}

// createWebhook makes an endpoint and answers with its signing secret,
// the only time the secret is shown.
func (s *Server) createWebhook(w http.ResponseWriter, r *http.Request) {
	if !required(w, r.Form, "url") {
		return
	}
	events := r.Form["enabled_events[]"]
	if len(events) == 0 {
		writeErr(w, http.StatusBadRequest, "invalid_request_error", "parameter_missing", "Missing required param: enabled_events.")
		return
	}
	id := s.addWebhook(r.Form.Get("url"), r.Form.Get("api_version"), events)
	out := map[string]any{}
	for k, v := range s.webhooks[id] {
		out[k] = v
	}
	out["secret"] = fmt.Sprintf("whsec_fake%d", s.seq)
	if s.takeStale("/v1/webhook_endpoints") {
		s.deleteWebhook(id)
	}
	writeJSON(w, out)
}

func (s *Server) deleteWebhook(id string) {
	delete(s.webhooks, id)
	for i, w := range s.webhookOrder {
		if w == id {
			s.webhookOrder = append(s.webhookOrder[:i], s.webhookOrder[i+1:]...)
			break
		}
	}
}

func (s *Server) takeStale(path string) bool {
	if !s.stale[path] {
		return false
	}
	delete(s.stale, path)
	return true
}
