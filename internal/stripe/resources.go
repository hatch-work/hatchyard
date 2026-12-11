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

// Customer holds the customer fields billing reads.
type Customer struct {
	ID       string            `json:"id"`
	Email    string            `json:"email"`
	Name     string            `json:"name"`
	Metadata map[string]string `json:"metadata"`
	Livemode bool              `json:"livemode"`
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
	ClientReferenceID string            `json:"client_reference_id"`
	Metadata          map[string]string `json:"metadata"`
	AmountTotal       int64             `json:"amount_total"`
	Currency          string            `json:"currency"`
	ExpiresAt         int64             `json:"expires_at"`
	Created           int64             `json:"created"`
	Livemode          bool              `json:"livemode"`
}

// PortalSession is a billing portal session; send the customer to URL.
type PortalSession struct {
	ID  string `json:"id"`
	URL string `json:"url"`
}

// Subscription holds the subscription fields billing reads.
type Subscription struct {
	ID                   string            `json:"id"`
	Customer             ID                `json:"customer"`
	Status               string            `json:"status"`
	CancelAtPeriodEnd    bool              `json:"cancel_at_period_end"`
	CanceledAt           int64             `json:"canceled_at"`
	Created              int64             `json:"created"`
	DefaultPaymentMethod ID                `json:"default_payment_method"`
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
	Metadata       map[string]string `json:"metadata"`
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
// invoice.payment_failed. Under the basil API version the subscription is at
// parent.subscription_details.subscription; use SubscriptionID.
type Invoice struct {
	ID            string         `json:"id"`
	Status        string         `json:"status"`
	Customer      ID             `json:"customer"`
	AmountDue     int64          `json:"amount_due"`
	AmountPaid    int64          `json:"amount_paid"`
	Currency      string         `json:"currency"`
	BillingReason string         `json:"billing_reason"`
	Created       int64          `json:"created"`
	Livemode      bool           `json:"livemode"`
	Parent        *InvoiceParent `json:"parent"`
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
	Mode              string // "subscription" or "payment"
	Customer          string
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
}

// CreateCheckoutSession creates a Checkout Session.
func (c *Client) CreateCheckoutSession(ctx context.Context, p CheckoutSessionParams, idemKey string) (*CheckoutSession, error) {
	if p.Mode != "subscription" && p.Mode != "payment" {
		return nil, errors.New(`stripe: checkout mode must be "subscription" or "payment"`)
	}
	if p.SuccessURL == "" || p.CancelURL == "" {
		return nil, errors.New("stripe: checkout needs a success URL and a cancel URL")
	}
	if len(p.LineItems) == 0 {
		return nil, errors.New("stripe: checkout needs at least one line item")
	}
	for _, m := range []map[string]string{p.Metadata, p.SubscriptionMetadata, p.PaymentIntentMetadata} {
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
		"line_items":  items,
	}
	setString(params, "customer", p.Customer)
	setString(params, "client_reference_id", p.ClientReferenceID)
	if !p.ExpiresAt.IsZero() {
		params["expires_at"] = p.ExpiresAt.Unix()
	}
	setMetadata(params, "metadata", p.Metadata)
	if len(p.SubscriptionMetadata) > 0 {
		params["subscription_data"] = map[string]any{"metadata": p.SubscriptionMetadata}
	}
	if len(p.PaymentIntentMetadata) > 0 {
		params["payment_intent_data"] = map[string]any{"metadata": p.PaymentIntentMetadata}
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

// PortalSessionParams creates a billing portal session.
type PortalSessionParams struct {
	Customer  string
	ReturnURL string
}

// CreatePortalSession creates a billing portal session.
func (c *Client) CreatePortalSession(ctx context.Context, p PortalSessionParams, idemKey string) (*PortalSession, error) {
	if p.Customer == "" || p.ReturnURL == "" {
		return nil, errors.New("stripe: a portal session needs a customer and a return URL")
	}
	params := map[string]any{"customer": p.Customer, "return_url": p.ReturnURL}
	var out PortalSession
	if err := c.call(ctx, http.MethodPost, "/v1/billing_portal/sessions", params, idemKey, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetSubscription reads a subscription, with its items' prices.
func (c *Client) GetSubscription(ctx context.Context, id string) (*Subscription, error) {
	path, err := objectPath("/v1/subscriptions", id)
	if err != nil {
		return nil, err
	}
	var out Subscription
	if err := c.call(ctx, http.MethodGet, path, nil, "", &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ChangeSubscriptionPrice moves one subscription item to another price (a
// plan change), paid up front: the proration is invoiced and charged at
// once (proration_behavior=always_invoice), and if that payment does not go
// through the change waits as a pending update instead of taking effect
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
