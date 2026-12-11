// Package stripetest is a fake Stripe API for tests. It listens on
// 127.0.0.1 only and serves exactly the endpoints internal/stripe calls,
// records every request, and replays the stored answer for a repeated
// idempotency key as Stripe does (errors included, except 5xx and 429; never
// for DELETE, which Stripe does not make idempotent). A POST without an
// Idempotency-Key is refused. It also signs webhook payloads.
//
// Payment method "pm_card_declined" makes a confirmed payment intent fail
// with a 402 card decline, as Stripe's test card does.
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
	products      map[string]map[string]any
	webhooks      map[string]map[string]any
	webhookOrder  []string
	stale         map[string]bool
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
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/customers", s.createCustomer)
	mux.HandleFunc("POST /v1/checkout/sessions", s.createSession)
	mux.HandleFunc("GET /v1/checkout/sessions/{id}", s.getSession)
	mux.HandleFunc("POST /v1/billing_portal/sessions", s.createPortal)
	mux.HandleFunc("GET /v1/subscriptions/{id}", s.getSubscription)
	mux.HandleFunc("POST /v1/subscriptions/{id}", s.updateSubscription)
	mux.HandleFunc("DELETE /v1/subscriptions/{id}", s.cancelSubscription)
	mux.HandleFunc("GET /v1/prices", s.listPrices)
	mux.HandleFunc("POST /v1/payment_intents", s.createIntent)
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

// CompleteCheckout marks a session paid and complete, as if the customer
// paid: subscription mode makes a subscription, payment mode a succeeded
// payment intent. It returns the session JSON, ready for SignedEvent.
func (s *Server) CompleteCheckout(sessionID string) (json.RawMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cs, ok := s.sessions[sessionID]
	if !ok {
		return nil, fmt.Errorf("stripetest: no session %s", sessionID)
	}
	cs["status"] = "complete"
	cs["payment_status"] = "paid"
	if cs["customer"] == nil {
		cus := s.newID("cus")
		s.customers[cus] = map[string]any{"id": cus, "object": "customer", "metadata": map[string]string{}, "livemode": false}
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
			"default_payment_method": s.newID("pm"), "latest_invoice": s.newID("in"),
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
		}
		cs["payment_intent"] = piID
	}
	return json.Marshal(public(cs))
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
// (a renewal that fails, a plan changed in the portal, a cancel), by calling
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
	if mode != "subscription" && mode != "payment" {
		writeErr(w, http.StatusBadRequest, "invalid_request_error", "parameter_invalid_empty", "Invalid mode.")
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
	if len(lines) == 0 {
		writeErr(w, http.StatusBadRequest, "invalid_request_error", "parameter_missing", "Missing required param: line_items.")
		return
	}
	id := s.newID("cs")
	expires := s.now().Add(24 * time.Hour).Unix()
	if e := f.Get("expires_at"); e != "" {
		expires, _ = strconv.ParseInt(e, 10, 64)
	}
	cs := map[string]any{
		"id": id, "object": "checkout.session", "url": s.URL + "/pay/" + id, "mode": mode,
		"status": "open", "payment_status": "unpaid", "customer": customer,
		"subscription": nil, "payment_intent": nil,
		"client_reference_id": f.Get("client_reference_id"), "metadata": nested(f, "metadata"),
		"amount_total": total, "currency": currency, "expires_at": expires,
		"created": s.now().Unix(), "livemode": false,
		"success_url": f.Get("success_url"), "cancel_url": f.Get("cancel_url"),
		"_lines": lines, "_sub_metadata": nested(f, "subscription_data[metadata]"),
		"_pi_metadata": nested(f, "payment_intent_data[metadata]"),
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

func (s *Server) createPortal(w http.ResponseWriter, r *http.Request) {
	if !required(w, r.Form, "customer", "return_url") {
		return
	}
	c := r.Form.Get("customer")
	if _, ok := s.customers[c]; !ok {
		writeErr(w, http.StatusBadRequest, "invalid_request_error", "resource_missing", "No such customer: '"+c+"'")
		return
	}
	id := s.newID("bps")
	writeJSON(w, map[string]any{
		"id": id, "object": "billing_portal.session", "url": s.URL + "/portal/" + id,
		"customer": c, "return_url": r.Form.Get("return_url"),
	})
}

func (s *Server) getSubscription(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	sub, ok := s.subscriptions[id]
	if !ok {
		missing(w, "subscription", id)
		return
	}
	writeJSON(w, sub)
}

func (s *Server) updateSubscription(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	sub, ok := s.subscriptions[id]
	if !ok {
		missing(w, "subscription", id)
		return
	}
	if !required(w, r.Form, "items[0][id]", "items[0][price]") {
		return
	}
	if !required(w, r.Form, "proration_behavior", "payment_behavior") {
		return
	}
	switch r.Form.Get("proration_behavior") {
	case "always_invoice", "create_prorations", "none":
	default:
		writeErr(w, http.StatusBadRequest, "invalid_request_error", "parameter_invalid", "Invalid proration_behavior.")
		return
	}
	switch r.Form.Get("payment_behavior") {
	case "allow_incomplete", "default_incomplete", "error_if_incomplete", "pending_if_incomplete":
	default:
		writeErr(w, http.StatusBadRequest, "invalid_request_error", "parameter_invalid", "Invalid payment_behavior.")
		return
	}
	priceID := r.Form.Get("items[0][price]")
	price, ok := s.prices[priceID]
	if !ok {
		writeErr(w, http.StatusBadRequest, "invalid_request_error", "resource_missing", "No such price: '"+priceID+"'")
		return
	}
	items := sub["items"].(map[string]any)["data"].([]map[string]any)
	found := false
	for _, it := range items {
		if it["id"] == r.Form.Get("items[0][id]") {
			it["price"] = price
			found = true
		}
	}
	if !found {
		writeErr(w, http.StatusBadRequest, "invalid_request_error", "resource_missing", "No such subscription item.")
		return
	}
	if r.Form.Get("proration_behavior") == "always_invoice" {
		// The change is invoiced at once: a new latest invoice.
		sub["latest_invoice"] = s.newID("in")
	}
	writeJSON(w, sub)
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
	s.intents[id] = pi
	if confirm && f.Get("payment_method") == "pm_card_declined" {
		pi["status"] = "requires_payment_method"
		writeErrWith(w, http.StatusPaymentRequired, "card_error", "card_declined", "Your card was declined.",
			map[string]any{"decline_code": "generic_decline", "payment_intent": public(pi)})
		return
	}
	if confirm {
		pi["status"], pi["amount_received"], pi["latest_charge"] = "succeeded", amount, s.newID("ch")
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
