package stripe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

// ID is a reference to another Stripe object. Stripe sends either the id or,
// when expanded, the object; both decode to the id.
type ID string

// UnmarshalJSON accepts "id", {"id": "..."} or null.
func (id *ID) UnmarshalJSON(b []byte) error {
	if string(b) == "null" {
		*id = ""
		return nil
	}
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		*id = ID(s)
		return nil
	}
	var o struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(b, &o); err != nil {
		return err
	}
	*id = ID(o.ID)
	return nil
}

// Customer holds the customer fields billing reads. InvoiceSettings'
// default payment method is an object only when GetCustomer expanded it.
type Customer struct {
	ID              string            `json:"id"`
	Email           string            `json:"email"`
	Name            string            `json:"name"`
	Metadata        map[string]string `json:"metadata"`
	Livemode        bool              `json:"livemode"`
	InvoiceSettings struct {
		DefaultPaymentMethod PaymentMethodRef `json:"default_payment_method"`
	} `json:"invoice_settings"`
}

// PaymentMethod holds the payment method fields billing reads. Of a card
// Stripe only ever sends the brand, the last four digits and the expiry;
// never the number.
type PaymentMethod struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Created  int64  `json:"created"`
	Customer ID     `json:"customer"`
	Card     *Card  `json:"card"`
}

// Card is what Stripe shows of a card payment method.
type Card struct {
	Brand    string `json:"brand"`
	Last4    string `json:"last4"`
	ExpMonth int64  `json:"exp_month"`
	ExpYear  int64  `json:"exp_year"`
}

// PaymentMethodRef is a reference to a payment method: its id, and the
// object too when the request expanded it (Object is nil otherwise).
type PaymentMethodRef struct {
	ID     string
	Object *PaymentMethod
}

// UnmarshalJSON accepts "pm_...", the expanded object, or null.
func (r *PaymentMethodRef) UnmarshalJSON(b []byte) error {
	*r = PaymentMethodRef{}
	if string(b) == "null" {
		return nil
	}
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		r.ID = s
		return nil
	}
	var pm PaymentMethod
	if err := json.Unmarshal(b, &pm); err != nil {
		return err
	}
	r.ID, r.Object = pm.ID, &pm
	return nil
}

// SetupIntent holds the setup intent fields billing reads: a Checkout
// Session in setup mode saves a card through one.
type SetupIntent struct {
	ID            string            `json:"id"`
	Status        string            `json:"status"` // succeeded once the card is saved
	Customer      ID                `json:"customer"`
	PaymentMethod PaymentMethodRef  `json:"payment_method"`
	Created       int64             `json:"created"`
	Metadata      map[string]string `json:"metadata"`
}

// Price holds the price fields billing reads.
type Price struct {
	ID         string     `json:"id"`
	Active     bool       `json:"active"`
	Currency   string     `json:"currency"`
	UnitAmount *int64     `json:"unit_amount"`
	LookupKey  string     `json:"lookup_key"`
	Product    ID         `json:"product"`
	Recurring  *Recurring `json:"recurring"`
}

// Recurring is a price's billing interval.
type Recurring struct {
	Interval      string `json:"interval"`
	IntervalCount int64  `json:"interval_count"`
}

// CheckoutSession holds the Checkout Session fields billing and domain
// buying read. AmountTotal and Currency are what was charged in payment mode.
type CheckoutSession struct {
	ID                string            `json:"id"`
	URL               string            `json:"url"`
	Mode              string            `json:"mode"`
	Status            string            `json:"status"`         // open, complete, expired
	PaymentStatus     string            `json:"payment_status"` // paid, unpaid, no_payment_required
	Customer          ID                `json:"customer"`
	Subscription      ID                `json:"subscription"`
	PaymentIntent     ID                `json:"payment_intent"`
	SetupIntent       ID                `json:"setup_intent"`
	ClientReferenceID string            `json:"client_reference_id"`
	Metadata          map[string]string `json:"metadata"`
	AmountTotal       int64             `json:"amount_total"`
	Currency          string            `json:"currency"`
	ExpiresAt         int64             `json:"expires_at"`
	Created           int64             `json:"created"`
	Livemode          bool              `json:"livemode"`
}

// Subscription holds the subscription fields billing reads.
type Subscription struct {
	ID                   string            `json:"id"`
	Customer             ID                `json:"customer"`
	Status               string            `json:"status"`
	CancelAtPeriodEnd    bool              `json:"cancel_at_period_end"`
	CanceledAt           int64             `json:"canceled_at"`
	Created              int64             `json:"created"`
	DefaultPaymentMethod PaymentMethodRef  `json:"default_payment_method"` // expanded by GetSubscription
	LatestInvoice        ID                `json:"latest_invoice"`
	Metadata             map[string]string `json:"metadata"`
	Livemode             bool              `json:"livemode"`
	Items                struct {
		Data []SubscriptionItem `json:"data"`
	} `json:"items"`
}

// SubscriptionItem is one line of a subscription. Since the basil API
// version the period end lives here, not on the subscription.
type SubscriptionItem struct {
	ID               string `json:"id"`
	Price            Price  `json:"price"`
	Quantity         int64  `json:"quantity"`
	CurrentPeriodEnd int64  `json:"current_period_end"`
}

// PaymentIntent holds the payment intent fields renewals read.
type PaymentIntent struct {
	ID             string            `json:"id"`
	Status         string            `json:"status"`
	Amount         int64             `json:"amount"`
	AmountReceived int64             `json:"amount_received"`
	Currency       string            `json:"currency"`
	Customer       ID                `json:"customer"`
	LatestCharge   ID                `json:"latest_charge"`
	PaymentMethod  ID                `json:"payment_method"`
	Metadata       map[string]string `json:"metadata"`
	Created        int64             `json:"created"`
	// LastPaymentError is why the last try to pay failed (nil when none).
	LastPaymentError *struct {
		Code        string `json:"code"`
		DeclineCode string `json:"decline_code"`
	} `json:"last_payment_error"`
}

// Refund holds the refund fields billing reads.
type Refund struct {
	ID            string `json:"id"`
	Status        string `json:"status"`
	Amount        int64  `json:"amount"`
	Currency      string `json:"currency"`
	PaymentIntent ID     `json:"payment_intent"`
	Charge        ID     `json:"charge"`
}

// Charge holds the charge fields domain buying reads from charge.refunded:
// which payment intent it paid, and how much of it is refunded.
type Charge struct {
	ID             string `json:"id"`
	PaymentIntent  ID     `json:"payment_intent"`
	Amount         int64  `json:"amount"`
	AmountRefunded int64  `json:"amount_refunded"`
	Refunded       bool   `json:"refunded"`
}

// Invoice holds the invoice fields billing reads from invoice.paid and
// invoice.payment_failed, and the Billing page's invoice list. Under the
// basil API version the subscription is at
// parent.subscription_details.subscription; use SubscriptionID.
type Invoice struct {
	ID            string `json:"id"`
	Number        string `json:"number"`
	Status        string `json:"status"` // draft, open, paid, uncollectible, void
	Customer      ID     `json:"customer"`
	AmountDue     int64  `json:"amount_due"`
	AmountPaid    int64  `json:"amount_paid"`
	Total         int64  `json:"total"`
	Currency      string `json:"currency"`
	BillingReason string `json:"billing_reason"`
	// AttemptCount is how many times Stripe tried to charge the invoice.
	AttemptCount int64          `json:"attempt_count"`
	Created      int64          `json:"created"`
	PeriodStart  int64          `json:"period_start"`
	PeriodEnd    int64          `json:"period_end"`
	Livemode     bool           `json:"livemode"`
	Parent       *InvoiceParent `json:"parent"`
	// HostedInvoiceURL is Stripe's page of the invoice, InvoicePDF its PDF;
	// both are "" for a draft.
	HostedInvoiceURL string `json:"hosted_invoice_url"`
	InvoicePDF       string `json:"invoice_pdf"`
	Lines            struct {
		Data []InvoiceLine `json:"data"`
	} `json:"lines"`
}

// InvoiceLine is one line of an invoice and the time it bills.
type InvoiceLine struct {
	ID     string `json:"id"`
	Amount int64  `json:"amount"`
	Period struct {
		Start int64 `json:"start"`
		End   int64 `json:"end"`
	} `json:"period"`
}

// ServicePeriod is the time the invoice bills, for people: the period of
// the line that runs latest, which is the plan's new period on a renewal
// or a switch. (An invoice's own period_start and period_end are when its
// lines were gathered: the period before.) ok is false for an invoice
// without a line period.
func (in *Invoice) ServicePeriod() (start, end int64, ok bool) {
	for _, l := range in.Lines.Data {
		if l.Period.End > end {
			start, end = l.Period.Start, l.Period.End
		}
	}
	return start, end, end > 0
}

// InvoiceParent says what an invoice was made for.
type InvoiceParent struct {
	Type                string `json:"type"` // e.g. subscription_details
	SubscriptionDetails *struct {
		Subscription ID `json:"subscription"`
	} `json:"subscription_details"`
}

// SubscriptionID is the subscription the invoice bills, or "".
func (in *Invoice) SubscriptionID() string {
	if in == nil || in.Parent == nil || in.Parent.SubscriptionDetails == nil {
		return ""
	}
	return string(in.Parent.SubscriptionDetails.Subscription)
}

// CustomerParams creates a customer.
type CustomerParams struct {
	Email    string
	Name     string
	Metadata map[string]string
}

// CreateCustomer creates a customer.
func (c *Client) CreateCustomer(ctx context.Context, p CustomerParams, idemKey string) (*Customer, error) {
	if err := checkMetadata(p.Metadata); err != nil {
		return nil, err
	}
	params := map[string]any{}
	setString(params, "email", p.Email)
	setString(params, "name", p.Name)
	setMetadata(params, "metadata", p.Metadata)
	var out Customer
	if err := c.call(ctx, http.MethodPost, "/v1/customers", params, idemKey, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// LineItem is one Checkout line: either a Price id (subscriptions) or
// PriceData (a one-off amount, such as a domain).
type LineItem struct {
	Price     string
	PriceData *PriceData
	Quantity  int64 // at least 1
}

// PriceData is an inline one-off price.
type PriceData struct {
	Currency    string
	UnitAmount  int64 // in the smallest unit, e.g. cents
	ProductName string
}

// CheckoutSessionParams creates a Checkout Session.
type CheckoutSessionParams struct {
	Mode     string // "subscription", "payment" or "setup"
	Customer string
	// Currency is required in setup mode, which has no line items.
	Currency          string
	ClientReferenceID string
	SuccessURL        string
	CancelURL         string
	LineItems         []LineItem
	// ExpiresAt, if set, closes the session early (Stripe allows 30
	// minutes to 24 hours from now).
	ExpiresAt time.Time
	Metadata  map[string]string
	// SubscriptionMetadata is copied onto the subscription (subscription mode).
	SubscriptionMetadata map[string]string
	// PaymentIntentMetadata is copied onto the payment intent (payment mode).
	PaymentIntentMetadata map[string]string
	// SetupFutureUsage ("off_session" or "on_session", payment mode) saves
	// the card paid with on the customer, for later payments such as an
	// off-session renewal. It needs Customer.
	SetupFutureUsage string
	// SetupIntentMetadata is copied onto the setup intent (setup mode).
	SetupIntentMetadata map[string]string
}

// CreateCheckoutSession creates a Checkout Session. Setup mode saves a
// card for an existing customer, for later payments: it takes no line
// items, and needs the customer and the currency.
func (c *Client) CreateCheckoutSession(ctx context.Context, p CheckoutSessionParams, idemKey string) (*CheckoutSession, error) {
	if p.Mode != "subscription" && p.Mode != "payment" && p.Mode != "setup" {
		return nil, errors.New(`stripe: checkout mode must be "subscription", "payment" or "setup"`)
	}
	if p.SuccessURL == "" || p.CancelURL == "" {
		return nil, errors.New("stripe: checkout needs a success URL and a cancel URL")
	}
	if p.Mode == "setup" {
		if len(p.LineItems) > 0 || p.Customer == "" || p.Currency == "" {
			return nil, errors.New("stripe: a setup checkout takes no line items, and needs a customer and a currency")
		}
	} else if len(p.LineItems) == 0 {
		return nil, errors.New("stripe: checkout needs at least one line item")
	}
	for _, m := range []map[string]string{p.Metadata, p.SubscriptionMetadata, p.PaymentIntentMetadata, p.SetupIntentMetadata} {
		if err := checkMetadata(m); err != nil {
			return nil, err
		}
	}
	items := make([]map[string]any, 0, len(p.LineItems))
	for i, li := range p.LineItems {
		if (li.Price == "") == (li.PriceData == nil) {
			return nil, fmt.Errorf("stripe: checkout line item %d needs a price or price data, not both", i)
		}
		if li.Quantity < 1 {
			return nil, fmt.Errorf("stripe: checkout line item %d needs a quantity of at least 1", i)
		}
		if pd := li.PriceData; pd != nil && (pd.UnitAmount <= 0 || pd.Currency == "" || pd.ProductName == "") {
			return nil, fmt.Errorf("stripe: checkout line item %d needs a positive amount, a currency and a product name", i)
		}
		item := map[string]any{"quantity": li.Quantity}
		if li.Price != "" {
			item["price"] = li.Price
		} else {
			item["price_data"] = map[string]any{
				"currency":     li.PriceData.Currency,
				"unit_amount":  li.PriceData.UnitAmount,
				"product_data": map[string]any{"name": li.PriceData.ProductName},
			}
		}
		items = append(items, item)
	}
	params := map[string]any{
		"mode":        p.Mode,
		"success_url": p.SuccessURL,
		"cancel_url":  p.CancelURL,
	}
	if len(items) > 0 {
		params["line_items"] = items
	}
	setString(params, "customer", p.Customer)
	setString(params, "currency", p.Currency)
	setString(params, "client_reference_id", p.ClientReferenceID)
	if !p.ExpiresAt.IsZero() {
		params["expires_at"] = p.ExpiresAt.Unix()
	}
	setMetadata(params, "metadata", p.Metadata)
	if len(p.SubscriptionMetadata) > 0 {
		params["subscription_data"] = map[string]any{"metadata": p.SubscriptionMetadata}
	}
	if p.SetupFutureUsage != "" && (p.Mode != "payment" || p.Customer == "") {
		return nil, errors.New("stripe: saving the card (setup_future_usage) needs payment mode and a customer")
	}
	if len(p.PaymentIntentMetadata) > 0 || p.SetupFutureUsage != "" {
		pid := map[string]any{}
		if len(p.PaymentIntentMetadata) > 0 {
			pid["metadata"] = p.PaymentIntentMetadata
		}
		setString(pid, "setup_future_usage", p.SetupFutureUsage)
		params["payment_intent_data"] = pid
	}
	if len(p.SetupIntentMetadata) > 0 {
		params["setup_intent_data"] = map[string]any{"metadata": p.SetupIntentMetadata}
	}
	var out CheckoutSession
	if err := c.call(ctx, http.MethodPost, "/v1/checkout/sessions", params, idemKey, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetCheckoutSession reads a Checkout Session.
func (c *Client) GetCheckoutSession(ctx context.Context, id string) (*CheckoutSession, error) {
	path, err := objectPath("/v1/checkout/sessions", id)
	if err != nil {
		return nil, err
	}
	var out CheckoutSession
	if err := c.call(ctx, http.MethodGet, path, nil, "", &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetSubscription reads a subscription, with its items' prices and its
// default payment method expanded (the card its payments use first).
func (c *Client) GetSubscription(ctx context.Context, id string) (*Subscription, error) {
	path, err := objectPath("/v1/subscriptions", id)
	if err != nil {
		return nil, err
	}
	var out Subscription
	params := map[string]any{"expand": []string{"default_payment_method"}}
	if err := c.call(ctx, http.MethodGet, path, params, "", &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ChangeSubscriptionPrice moves one subscription item to another price (a
// plan change), paid up front (proration_behavior=always_invoice): the
// difference for the rest of the period is invoiced and charged at once.
// When that invoice comes to less than nothing (a cheaper plan), nothing is
// charged and Stripe keeps the rest as credit on the customer, taken off
// the next invoices. A change of interval starts a new period at once,
// invoiced less a credit for the unused time. If a payment does not go
// through, the change waits as a pending update instead of taking effect
// (payment_behavior=pending_if_incomplete).
func (c *Client) ChangeSubscriptionPrice(ctx context.Context, subscriptionID, itemID, priceID, idemKey string) (*Subscription, error) {
	path, err := objectPath("/v1/subscriptions", subscriptionID)
	if err != nil {
		return nil, err
	}
	if itemID == "" || priceID == "" {
		return nil, errors.New("stripe: a plan change needs the subscription item and the new price")
	}
	params := map[string]any{
		"items":              []map[string]any{{"id": itemID, "price": priceID}},
		"proration_behavior": "always_invoice",
		"payment_behavior":   "pending_if_incomplete",
	}
	var out Subscription
	if err := c.call(ctx, http.MethodPost, path, params, idemKey, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// SetCancelAtPeriodEnd sets whether the subscription ends at the end of
// its current period (cancel true) or renews as usual (false, which undoes
// a cancel that has not taken effect yet).
func (c *Client) SetCancelAtPeriodEnd(ctx context.Context, subscriptionID string, cancel bool, idemKey string) (*Subscription, error) {
	path, err := objectPath("/v1/subscriptions", subscriptionID)
	if err != nil {
		return nil, err
	}
	var out Subscription
	if err := c.call(ctx, http.MethodPost, path, map[string]any{"cancel_at_period_end": cancel}, idemKey, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// SetSubscriptionPaymentMethod makes paymentMethodID the subscription's
// default payment method, which Stripe uses before the customer's.
func (c *Client) SetSubscriptionPaymentMethod(ctx context.Context, subscriptionID, paymentMethodID, idemKey string) (*Subscription, error) {
	path, err := objectPath("/v1/subscriptions", subscriptionID)
	if err != nil {
		return nil, err
	}
	if paymentMethodID == "" {
		return nil, errors.New("stripe: no payment method given")
	}
	var out Subscription
	if err := c.call(ctx, http.MethodPost, path, map[string]any{"default_payment_method": paymentMethodID}, idemKey, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetCustomer reads a customer, with its invoices' default payment method
// expanded.
func (c *Client) GetCustomer(ctx context.Context, id string) (*Customer, error) {
	path, err := objectPath("/v1/customers", id)
	if err != nil {
		return nil, err
	}
	params := map[string]any{"expand": []string{"invoice_settings.default_payment_method"}}
	var out Customer
	if err := c.call(ctx, http.MethodGet, path, params, "", &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// SetCustomerPaymentMethod makes paymentMethodID the default payment method
// of the customer's invoices (invoice_settings.default_payment_method). It
// must be attached to the customer already, as a setup Checkout Session for
// the customer leaves it.
func (c *Client) SetCustomerPaymentMethod(ctx context.Context, customerID, paymentMethodID, idemKey string) (*Customer, error) {
	path, err := objectPath("/v1/customers", customerID)
	if err != nil {
		return nil, err
	}
	if paymentMethodID == "" {
		return nil, errors.New("stripe: no payment method given")
	}
	params := map[string]any{"invoice_settings": map[string]any{"default_payment_method": paymentMethodID}}
	var out Customer
	if err := c.call(ctx, http.MethodPost, path, params, idemKey, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetSetupIntent reads a setup intent, with its payment method expanded.
func (c *Client) GetSetupIntent(ctx context.Context, id string) (*SetupIntent, error) {
	path, err := objectPath("/v1/setup_intents", id)
	if err != nil {
		return nil, err
	}
	var out SetupIntent
	if err := c.call(ctx, http.MethodGet, path, map[string]any{"expand": []string{"payment_method"}}, "", &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// MaxInvoicePage is the most invoices Stripe lists at once.
const MaxInvoicePage = 100

// InvoicePage is one page of a customer's invoices, newest first. HasMore
// says older ones follow: list again with startingAfter the last one's id.
type InvoicePage struct {
	Data    []Invoice `json:"data"`
	HasMore bool      `json:"has_more"`
}

// ListInvoices lists the customer's invoices, newest first: up to limit of
// them (1 to MaxInvoicePage), after the invoice startingAfter when it is
// set.
func (c *Client) ListInvoices(ctx context.Context, customerID string, limit int, startingAfter string) (*InvoicePage, error) {
	if customerID == "" {
		return nil, errors.New("stripe: listing invoices needs a customer")
	}
	if limit < 1 || limit > MaxInvoicePage {
		return nil, fmt.Errorf("stripe: an invoice page holds 1 to %d invoices", MaxInvoicePage)
	}
	params := map[string]any{"customer": customerID, "limit": limit}
	setString(params, "starting_after", startingAfter)
	var out InvoicePage
	if err := c.call(ctx, http.MethodGet, "/v1/invoices", params, "", &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// PayInvoice tries to pay an open invoice now with the default payment
// method, such as after the card was updated. A decline is an *Error of
// Type "card_error".
func (c *Client) PayInvoice(ctx context.Context, invoiceID, idemKey string) (*Invoice, error) {
	path, err := objectPath("/v1/invoices", invoiceID)
	if err != nil {
		return nil, err
	}
	var out Invoice
	if err := c.call(ctx, http.MethodPost, path+"/pay", nil, idemKey, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// CancelSubscription cancels a subscription now. The key is sent, but
// Stripe ignores idempotency keys on DELETE requests, so cancelling a
// subscription that is already canceled answers with an error rather than
// the earlier result; callers treat that as done after re-reading it.
func (c *Client) CancelSubscription(ctx context.Context, id, idemKey string) (*Subscription, error) {
	path, err := objectPath("/v1/subscriptions", id)
	if err != nil {
		return nil, err
	}
	var out Subscription
	if err := c.call(ctx, http.MethodDelete, path, nil, idemKey, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ErrPriceNotFound means no active price has the lookup key.
var ErrPriceNotFound = errors.New("stripe: no active price has that lookup key")

// PriceByLookupKey finds the active price with a lookup key such as
// hatchyard_<plan>_<interval>.
func (c *Client) PriceByLookupKey(ctx context.Context, lookupKey string) (*Price, error) {
	if lookupKey == "" {
		return nil, errors.New("stripe: no lookup key given")
	}
	params := map[string]any{"lookup_keys": []string{lookupKey}, "active": true}
	var out struct {
		Data []Price `json:"data"`
	}
	if err := c.call(ctx, http.MethodGet, "/v1/prices", params, "", &out); err != nil {
		return nil, err
	}
	for i := range out.Data {
		if out.Data[i].LookupKey == lookupKey && out.Data[i].Active {
			return &out.Data[i], nil
		}
	}
	return nil, fmt.Errorf("%w: %s", ErrPriceNotFound, lookupKey)
}

// PaymentIntentParams creates and confirms a payment intent, such as an
// off-session domain renewal charge. With Confirm set, the intent is made
// with automatic payment methods that never redirect, since an off-session
// charge has no customer to send anywhere (and no return_url).
type PaymentIntentParams struct {
	Amount        int64 // in the smallest unit, e.g. cents
	Currency      string
	Customer      string
	PaymentMethod string
	OffSession    bool
	Confirm       bool
	Description   string
	Metadata      map[string]string
}

// CreatePaymentIntent creates a payment intent.
func (c *Client) CreatePaymentIntent(ctx context.Context, p PaymentIntentParams, idemKey string) (*PaymentIntent, error) {
	if p.Amount <= 0 || p.Currency == "" {
		return nil, errors.New("stripe: a payment intent needs a positive amount and a currency")
	}
	if err := checkMetadata(p.Metadata); err != nil {
		return nil, err
	}
	params := map[string]any{"amount": p.Amount, "currency": p.Currency}
	setString(params, "customer", p.Customer)
	setString(params, "payment_method", p.PaymentMethod)
	setString(params, "description", p.Description)
	if p.OffSession {
		params["off_session"] = true
	}
	if p.Confirm {
		params["confirm"] = true
		params["automatic_payment_methods"] = map[string]any{"enabled": true, "allow_redirects": "never"}
	}
	setMetadata(params, "metadata", p.Metadata)
	var out PaymentIntent
	if err := c.call(ctx, http.MethodPost, "/v1/payment_intents", params, idemKey, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetPaymentIntent reads a payment intent.
func (c *Client) GetPaymentIntent(ctx context.Context, id string) (*PaymentIntent, error) {
	path, err := objectPath("/v1/payment_intents", id)
	if err != nil {
		return nil, err
	}
	var out PaymentIntent
	if err := c.call(ctx, http.MethodGet, path, nil, "", &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// maxIntentPages bounds ListPaymentIntents.
const maxIntentPages = 10

// ListPaymentIntents lists customer's payment intents created at or after
// since (Unix seconds), newest first, up to 1,000.
func (c *Client) ListPaymentIntents(ctx context.Context, customer string, since int64) ([]PaymentIntent, error) {
	if customer == "" {
		return nil, errors.New("stripe: listing payment intents needs a customer")
	}
	var all []PaymentIntent
	after := ""
	for range maxIntentPages {
		params := map[string]any{"customer": customer, "limit": 100, "created": map[string]any{"gte": since}}
		setString(params, "starting_after", after)
		var out struct {
			Data    []PaymentIntent `json:"data"`
			HasMore bool            `json:"has_more"`
		}
		if err := c.call(ctx, http.MethodGet, "/v1/payment_intents", params, "", &out); err != nil {
			return nil, err
		}
		all = append(all, out.Data...)
		if !out.HasMore || len(out.Data) == 0 {
			return all, nil
		}
		after = out.Data[len(out.Data)-1].ID
	}
	return nil, errors.New("stripe: too many payment intents to list")
}

// RefundParams refunds a payment intent: in full (Full), or Amount in the
// smallest unit. Exactly one of the two is set.
type RefundParams struct {
	PaymentIntent string
	Full          bool
	Amount        int64
	Metadata      map[string]string
}

// CreateRefund creates a refund.
func (c *Client) CreateRefund(ctx context.Context, p RefundParams, idemKey string) (*Refund, error) {
	if p.PaymentIntent == "" {
		return nil, errors.New("stripe: a refund needs a payment intent")
	}
	if p.Full == (p.Amount != 0) || p.Amount < 0 {
		return nil, errors.New("stripe: a refund is either in full or for a positive amount, not both")
	}
	if err := checkMetadata(p.Metadata); err != nil {
		return nil, err
	}
	params := map[string]any{"payment_intent": p.PaymentIntent}
	if !p.Full {
		params["amount"] = p.Amount
	}
	setMetadata(params, "metadata", p.Metadata)
	var out Refund
	if err := c.call(ctx, http.MethodPost, "/v1/refunds", params, idemKey, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func setString(params map[string]any, k, v string) {
	if v != "" {
		params[k] = v
	}
}

// Stripe's metadata limits.
const (
	maxMetadataKeys     = 50
	maxMetadataKeyLen   = 40
	maxMetadataValueLen = 500
)

// checkMetadata refuses metadata Stripe would refuse, or that would not
// form-encode as one key (brackets).
func checkMetadata(m map[string]string) error {
	if len(m) > maxMetadataKeys {
		return fmt.Errorf("stripe: metadata has more than %d keys", maxMetadataKeys)
	}
	for k, v := range m {
		if k == "" || strings.ContainsAny(k, "[]") || len(k) > maxMetadataKeyLen {
			return fmt.Errorf("stripe: metadata keys must be 1 to %d characters without [ or ]", maxMetadataKeyLen)
		}
		if len(v) > maxMetadataValueLen {
			return fmt.Errorf("stripe: metadata values must be at most %d characters", maxMetadataValueLen)
		}
	}
	return nil
}

func setMetadata(params map[string]any, k string, m map[string]string) {
	if len(m) > 0 {
		params[k] = m
	}
}

// Product holds the product fields billing-setup reads.
type Product struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Active bool   `json:"active"`
}

// ProductParams creates a product.
type ProductParams struct {
	Name     string
	Metadata map[string]string
}

// CreateProduct creates a product, such as a hosting plan.
func (c *Client) CreateProduct(ctx context.Context, p ProductParams, idemKey string) (*Product, error) {
	if p.Name == "" {
		return nil, errors.New("stripe: a product needs a name")
	}
	if err := checkMetadata(p.Metadata); err != nil {
		return nil, err
	}
	params := map[string]any{"name": p.Name}
	setMetadata(params, "metadata", p.Metadata)
	var out Product
	if err := c.call(ctx, http.MethodPost, "/v1/products", params, idemKey, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// PriceParams creates a price. Interval "month" or "year" makes it
// recurring; "" makes it one-off. TransferLookupKey moves LookupKey from the
// price that has it now to this one, which is how a plan's amount changes:
// prices cannot be edited, and checkout finds the price by its lookup key.
type PriceParams struct {
	Product           string
	Currency          string
	UnitAmount        int64 // in the smallest unit, e.g. cents
	Interval          string
	LookupKey         string
	TransferLookupKey bool
}

// CreatePrice creates a price.
func (c *Client) CreatePrice(ctx context.Context, p PriceParams, idemKey string) (*Price, error) {
	if p.Product == "" || p.Currency == "" || p.UnitAmount <= 0 {
		return nil, errors.New("stripe: a price needs a product, a currency and a positive amount")
	}
	if p.Interval != "" && p.Interval != "month" && p.Interval != "year" {
		return nil, errors.New(`stripe: a price's interval must be "month", "year" or empty`)
	}
	if p.TransferLookupKey && p.LookupKey == "" {
		return nil, errors.New("stripe: transferring a lookup key needs the lookup key")
	}
	params := map[string]any{"product": p.Product, "currency": p.Currency, "unit_amount": p.UnitAmount}
	if p.Interval != "" {
		params["recurring"] = map[string]any{"interval": p.Interval}
	}
	setString(params, "lookup_key", p.LookupKey)
	if p.TransferLookupKey {
		params["transfer_lookup_key"] = true
	}
	var out Price
	if err := c.call(ctx, http.MethodPost, "/v1/prices", params, idemKey, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// WebhookEndpoint is a webhook endpoint. Secret, the signing secret, is
// only filled in by CreateWebhookEndpoint: Stripe shows it once, when the
// endpoint is made. Printing or logging an endpoint never shows it; read it
// with SigningSecret.
type WebhookEndpoint struct {
	ID            string
	URL           string
	APIVersion    string // "" when the endpoint uses the account's default version
	Status        string // enabled or disabled
	EnabledEvents []string
	Secret        secret
}

// UnmarshalJSON reads Stripe's webhook_endpoint object.
func (e *WebhookEndpoint) UnmarshalJSON(b []byte) error {
	var raw struct {
		ID            string   `json:"id"`
		URL           string   `json:"url"`
		APIVersion    *string  `json:"api_version"`
		Status        string   `json:"status"`
		EnabledEvents []string `json:"enabled_events"`
		Secret        string   `json:"secret"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	*e = WebhookEndpoint{ID: raw.ID, URL: raw.URL, Status: raw.Status, EnabledEvents: raw.EnabledEvents}
	if raw.APIVersion != nil {
		e.APIVersion = *raw.APIVersion
	}
	if raw.Secret != "" {
		e.Secret = newSecret(raw.Secret)
	}
	return nil
}

// SigningSecret is the endpoint's signing secret (whsec_), or "" when
// Stripe did not send it (any read after the endpoint was made).
func (e *WebhookEndpoint) SigningSecret() string {
	if e == nil {
		return ""
	}
	return e.Secret.reveal()
}

// String describes the endpoint without its secret.
func (e WebhookEndpoint) String() string {
	return fmt.Sprintf("stripe.WebhookEndpoint{id: %s, url: %s, api_version: %s, status: %s, events: %d, secret: [redacted]}",
		e.ID, e.URL, e.APIVersion, e.Status, len(e.EnabledEvents))
}

// GoString is String, so %#v does not show the secret either.
func (e WebhookEndpoint) GoString() string { return e.String() }

// LogValue logs the endpoint without its secret.
func (e WebhookEndpoint) LogValue() slog.Value {
	return slog.GroupValue(slog.String("id", e.ID), slog.String("url", e.URL),
		slog.String("api_version", e.APIVersion), slog.String("status", e.Status),
		slog.Int("events", len(e.EnabledEvents)), slog.String("secret", "[redacted]"))
}

// maxWebhookPages bounds ListWebhookEndpoints: Stripe allows 16 endpoints
// per account, so one page of 100 is already plenty.
const maxWebhookPages = 10

// ListWebhookEndpoints lists the account's webhook endpoints, without their
// secrets.
func (c *Client) ListWebhookEndpoints(ctx context.Context) ([]WebhookEndpoint, error) {
	var all []WebhookEndpoint
	after := ""
	for range maxWebhookPages {
		params := map[string]any{"limit": 100}
		setString(params, "starting_after", after)
		var out struct {
			Data    []WebhookEndpoint `json:"data"`
			HasMore bool              `json:"has_more"`
		}
		if err := c.call(ctx, http.MethodGet, "/v1/webhook_endpoints", params, "", &out); err != nil {
			return nil, err
		}
		all = append(all, out.Data...)
		if !out.HasMore || len(out.Data) == 0 {
			return all, nil
		}
		after = out.Data[len(out.Data)-1].ID
	}
	return nil, fmt.Errorf("stripe: more than %d pages of webhook endpoints", maxWebhookPages)
}

// CreateWebhookEndpoint creates a webhook endpoint for events, pinned to
// APIVersion so its events have the shapes this package reads. The answer
// holds the signing secret (SigningSecret), which Stripe never shows again.
func (c *Client) CreateWebhookEndpoint(ctx context.Context, endpointURL string, events []string, idemKey string) (*WebhookEndpoint, error) {
	if endpointURL == "" || len(events) == 0 {
		return nil, errors.New("stripe: a webhook endpoint needs a URL and at least one event")
	}
	params := map[string]any{
		"url":            endpointURL,
		"enabled_events": events,
		"api_version":    APIVersion,
	}
	var out WebhookEndpoint
	if err := c.call(ctx, http.MethodPost, "/v1/webhook_endpoints", params, idemKey, &out); err != nil {
		return nil, err
	}
	return &out, nil
}
