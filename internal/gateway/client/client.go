// Package client talks to a gateway's operator API. The CLI verbs and the
// bundle installer use it; nothing else reaches the gateway's store directly.
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/config"
	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/obs"
)

// ErrNotFound is a secret, key, bundle or install request the gateway does
// not have.
var ErrNotFound = errors.New("not found")

// ErrConflict is the gateway refusing a change that clashes with what it
// holds: a second open install request for a bundle, or a report on a request
// that already finished.
var ErrConflict = errors.New("conflict")

// Client is one gateway and one operator key.
type Client struct {
	url  string
	key  string
	http *http.Client
	// operator sends acting {"operator": true} on the routes that take
	// acting (AsOperator): the box's own command line.
	operator bool
}

// Option tunes a Client.
type Option func(*Client)

// AsOperator makes the client say, on every route that takes acting, that
// the call is the box's operator's own ({"operator": true}), as the box's
// command line does. The console says it per call, for its own work only
// (WithOperator): its other calls act for its members.
func AsOperator() Option { return func(c *Client) { c.operator = true } }

// WithHTTPClient replaces the HTTP client (tests, custom timeouts).
func WithHTTPClient(h *http.Client) Option { return func(c *Client) { c.http = h } }

// New makes a client for the gateway at url with the operator key.
func New(url, key string, opts ...Option) *Client {
	c := &Client{url: strings.TrimRight(url, "/"), key: key, http: &http.Client{Timeout: 60 * time.Second}}
	for _, o := range opts {
		o(c)
	}
	return c
}

// URL is the gateway's base URL.
func (c *Client) URL() string { return c.url }

// apiError carries the gateway's sentence and status.
type apiError struct {
	Status  int
	Message string
}

func (e *apiError) Error() string { return e.Message }

// refusal is a 409 that carries a reason code (gateway.ReasonNoRoom,
// gateway.ReasonAppLimit, gateway.ReasonSizeNotAllowed,
// gateway.ReasonBlockInUse with the apps in use, ...). It is ErrConflict too.
type refusal struct {
	reason, msg string
	usedBy      []string
}

func (e *refusal) Error() string { return ErrConflict.Error() + ": " + e.msg }
func (e *refusal) Unwrap() error { return ErrConflict }

// Reason is the reason code of a gateway's refusal (gateway.ReasonNoRoom,
// gateway.ReasonAppLimit), or "" for any other error.
func Reason(err error) string {
	var e *refusal
	if errors.As(err, &e) {
		return e.reason
	}
	return ""
}

// UsedBy names the apps that use the one a stop was refused for
// (gateway.ReasonBlockInUse), or nil for any other error.
func UsedBy(err error) []string {
	var e *refusal
	if errors.As(err, &e) {
		return e.usedBy
	}
	return nil
}

// RefusalText is the gateway's own sentence of a refusal, without the
// "conflict: " this client puts before it.
func RefusalText(err error) string {
	var e *refusal
	if errors.As(err, &e) {
		return e.msg
	}
	return strings.TrimPrefix(err.Error(), ErrConflict.Error()+": ")
}

// staleWord is the error of a 409 that refuses a change made from an older
// version: {"error": "stale", "have": N}.
const staleWord = "stale"

// staleError is that answer. It is ErrConflict too.
type staleError struct{ have int }

func (e *staleError) Error() string { return ErrConflict.Error() + ": " + staleWord }
func (e *staleError) Unwrap() error { return ErrConflict }

// StaleHave is the version the gateway has when it refused a change as
// made from an older one (409 {"error": "stale", "have": N}); false for
// any other error.
func StaleHave(err error) (int, bool) {
	var e *staleError
	if errors.As(err, &e) {
		return e.have, true
	}
	return 0, false
}

// StatusCode is the HTTP status of a gateway's refusal (401 for a key it does
// not accept, for example), or 0 when the error did not come from a gateway
// answer: the gateway could not be reached, or the error is from elsewhere.
func StatusCode(err error) int {
	var e *apiError
	switch {
	case errors.As(err, &e):
		return e.Status
	case errors.Is(err, ErrNotFound):
		return http.StatusNotFound
	case errors.Is(err, ErrConflict):
		return http.StatusConflict
	}
	return 0
}

func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	_, err := c.doWith(ctx, c.http, method, path, in, out)
	return err
}

// doWith sends one request with the given HTTP client and returns the status
// of a successful answer.
func (c *Client) doWith(ctx context.Context, h *http.Client, method, path string, in, out any) (int, error) {
	var body io.Reader
	contentType := ""
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return 0, err
		}
		body, contentType = bytes.NewReader(b), "application/json"
	}
	return c.send(ctx, h, method, path, body, contentType, out)
}

// send sends one request with body (of contentType, when not empty) and
// decodes a successful answer into out.
func (c *Client) send(ctx context.Context, h *http.Client, method, path string, body io.Reader, contentType string, out any) (int, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.url+path, body)
	if err != nil {
		return 0, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if v, ok := ctx.Value(actingHeaderKey{}).(string); ok {
		req.Header.Set(gateway.ActingHeader, v)
	}
	if c.key != "" {
		req.Header.Set("Authorization", "Bearer "+c.key)
	}
	if (c.operator || operatorIn(ctx)) && actingRoute(method, path) && req.Header.Get(gateway.ActingHeader) == "" {
		req.Header.Set(gateway.ActingHeader, `{"operator":true}`)
	}
	setTrace(req)
	resp, err := h.Do(req)
	if err != nil {
		return 0, fmt.Errorf("the gateway could not be reached: %w", err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return resp.StatusCode, answerError(resp.StatusCode, data)
	}
	if out != nil && len(bytes.TrimSpace(data)) > 0 {
		return resp.StatusCode, json.Unmarshal(data, out)
	}
	return resp.StatusCode, nil
}

// answerError is the error of a gateway answer that is not a success.
func answerError(status int, data []byte) error {
	msg := strings.TrimSpace(string(data))
	var e struct {
		Error  string   `json:"error"`
		Reason string   `json:"reason"`
		UsedBy []string `json:"used_by"`
		Have   *int     `json:"have"`
	}
	if json.Unmarshal(data, &e) == nil && e.Error != "" {
		msg = e.Error
	}
	if msg == "" {
		msg = fmt.Sprintf("the gateway answered with status %d", status)
	}
	switch status {
	case http.StatusNotFound:
		return fmt.Errorf("%w: %s", ErrNotFound, msg)
	case http.StatusConflict:
		if e.Error == staleWord && e.Have != nil {
			return &staleError{have: *e.Have}
		}
		if e.Reason != "" {
			return &refusal{reason: e.Reason, msg: msg, usedBy: e.UsedBy}
		}
		return fmt.Errorf("%w: %s", ErrConflict, msg)
	}
	return &apiError{Status: status, Message: msg}
}

// setTrace sends the trace ID of req's context, when it has one, as a W3C
// traceparent, and its request ID as X-Request-ID, so the gateway's log
// lines for this call carry the same IDs.
func setTrace(req *http.Request) {
	if id := obs.TraceID(req.Context()); id != "" {
		req.Header.Set("traceparent", obs.Traceparent(id))
	}
	obs.SetRequestHeader(req)
}

// Health checks the open /healthz route.
func (c *Client) Health(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, "GET", c.url+"/healthz", nil)
	if err != nil {
		return err
	}
	setTrace(req)
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("the gateway could not be reached: %w", err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("the gateway answered %d on /healthz", resp.StatusCode)
	}
	return nil
}

// CreateKey makes a client key and returns its plain value, shown once.
func (c *Client) CreateKey(ctx context.Context, name string, grants []string) (string, gateway.Key, error) {
	var out struct {
		Key    string   `json:"key"`
		Name   string   `json:"name"`
		Grants []string `json:"grants"`
	}
	if err := c.do(ctx, "POST", "/api/keys", map[string]any{"name": name, "grants": grants}, &out); err != nil {
		return "", gateway.Key{}, err
	}
	return out.Key, gateway.Key{Name: out.Name, Grants: out.Grants}, nil
}

// CreateKeyExpiring is CreateKey for a key the gateway stops accepting after
// ttl (whole seconds).
func (c *Client) CreateKeyExpiring(ctx context.Context, name string, grants []string, ttl time.Duration) (string, gateway.Key, error) {
	var out struct {
		Key    string   `json:"key"`
		Name   string   `json:"name"`
		Grants []string `json:"grants"`
	}
	if err := c.do(ctx, "POST", "/api/keys", map[string]any{"name": name, "grants": grants, "expires_in_seconds": int(ttl.Seconds())}, &out); err != nil {
		return "", gateway.Key{}, err
	}
	return out.Key, gateway.Key{Name: out.Name, Grants: out.Grants}, nil
}

// CreateKeyFor makes a key that expires after ttl, owned by the console
// account owner and deciding its changes in mode (model.ChangeModeRequest
// for a member's work: never free rein).
func (c *Client) CreateKeyFor(ctx context.Context, name string, grants []string, ttl time.Duration, owner, mode string) (string, gateway.Key, error) {
	var out struct {
		Key    string   `json:"key"`
		Name   string   `json:"name"`
		Grants []string `json:"grants"`
	}
	body := map[string]any{"name": name, "grants": grants, "expires_in_seconds": int(ttl.Seconds()), "owner": owner, "change_mode": mode}
	if err := c.do(ctx, "POST", "/api/keys", body, &out); err != nil {
		return "", gateway.Key{}, err
	}
	return out.Key, gateway.Key{Name: out.Name, Grants: out.Grants}, nil
}

// ListKeys lists keys without their values.
func (c *Client) ListKeys(ctx context.Context) ([]gateway.Key, error) {
	var out []gateway.Key
	err := c.do(ctx, "GET", "/api/keys", nil, &out)
	return out, err
}

// RevokeKey revokes a key. Revoking an already revoked key is fine; a key that
// never existed is ErrNotFound.
func (c *Client) RevokeKey(ctx context.Context, name string) error {
	return c.do(ctx, "DELETE", "/api/keys/"+url.PathEscape(name), nil, nil)
}

// RegisterBundle registers or replaces a bundle's tools and scopes.
func (c *Client) RegisterBundle(ctx context.Context, b gateway.Bundle) error {
	return c.do(ctx, "POST", "/api/bundles", b, nil)
}

// ListBundles lists the registered bundles.
func (c *Client) ListBundles(ctx context.Context) ([]gateway.Bundle, error) {
	var out []gateway.Bundle
	err := c.do(ctx, "GET", "/api/bundles", nil, &out)
	return out, err
}

// DeleteBundle unregisters a bundle; ErrNotFound when it is not registered.
func (c *Client) DeleteBundle(ctx context.Context, name string) error {
	return c.do(ctx, "DELETE", "/api/bundles/"+url.PathEscape(name), nil, nil)
}

// PutSecret stores a bundle secret in the gateway.
func (c *Client) PutSecret(ctx context.Context, bundle, name string, value []byte) error {
	return c.act(ctx, "PUT", "/api/secrets/"+url.PathEscape(bundle)+"/"+url.PathEscape(name), map[string]string{"value": string(value)}, nil)
}

// GetSecret reads a bundle secret; ErrNotFound when absent.
func (c *Client) GetSecret(ctx context.Context, bundle, name string) ([]byte, error) {
	var out struct {
		Value string `json:"value"`
	}
	if err := c.do(ctx, "GET", "/api/secrets/"+url.PathEscape(bundle)+"/"+url.PathEscape(name), nil, &out); err != nil {
		return nil, err
	}
	return []byte(out.Value), nil
}

// RegistryToken mints a token for the in-cluster registry: actions (pull,
// push) on one repository, valid for ttl. The builder hands it to kaniko.
func (c *Client) RegistryToken(ctx context.Context, repository string, actions []string, ttl time.Duration) (string, error) {
	var out gateway.RegistryToken
	in := gateway.RegistryTokenRequest{Repository: repository, Actions: actions, TTLSeconds: int(ttl.Seconds()), Subject: "build"}
	if err := c.do(ctx, "POST", "/api/registry/tokens", in, &out); err != nil {
		return "", err
	}
	return out.Token, nil
}

// RegistryCert is the certificate the in-cluster registry trusts. The
// gateway makes the signing seed on first use and never returns it.
func (c *Client) RegistryCert(ctx context.Context) (string, error) {
	var out struct {
		Cert string `json:"cert"`
	}
	if err := c.do(ctx, "GET", "/api/registry/cert", nil, &out); err != nil {
		return "", err
	}
	return out.Cert, nil
}

// BundleSigninSettings reads what bundle's templates render its personal
// sign-in from. It holds no secret: the client secret is in a Secret the
// gateway writes into the bundle's namespace. ErrNotFound when the bundle
// cannot sign people in, or the gateway is older than personal sign-in.
func (c *Client) BundleSigninSettings(ctx context.Context, bundle string) (gateway.BundleSigninSettings, error) {
	var out gateway.BundleSigninSettings
	err := c.do(ctx, "GET", "/api/bundles/"+url.PathEscape(bundle)+"/signin-settings", nil, &out)
	return out, err
}

// DeleteSecret removes a bundle secret.
func (c *Client) DeleteSecret(ctx context.Context, bundle, name string) error {
	return c.act(ctx, "DELETE", "/api/secrets/"+url.PathEscape(bundle)+"/"+url.PathEscape(name), nil, nil)
}

// Calls reads the audit log, newest first.
func (c *Client) Calls(ctx context.Context, f gateway.CallFilter) ([]gateway.Call, error) {
	q := url.Values{}
	if f.KeyName != "" {
		q.Set("client", f.KeyName)
	}
	if !f.Since.IsZero() {
		q.Set("since", f.Since.UTC().Format(time.RFC3339))
	}
	if f.Limit > 0 {
		q.Set("limit", strconv.Itoa(f.Limit))
	}
	path := "/api/calls"
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	var out []gateway.Call
	err := c.do(ctx, "GET", path, nil, &out)
	return out, err
}

// LatestScans reads the newest scan of each repository, counts only:
// without findings or vulnerability list.
func (c *Client) LatestScans(ctx context.Context) ([]gateway.Scan, error) {
	var out []gateway.Scan
	err := c.do(ctx, "GET", "/api/scans/latest", nil, &out)
	return out, err
}

// LatestRepoScan reads one repository's combined newest scan, as
// scans.latest gives it, with the vulnerability list.
func (c *Client) LatestRepoScan(ctx context.Context, repo string) (gateway.CommitScan, error) {
	var out gateway.CommitScan
	err := c.do(ctx, "GET", "/api/scans/latest?repo="+url.QueryEscape(repo), nil, &out)
	return out, err
}

// InstallID returns the gateway's install id.
func (c *Client) InstallID(ctx context.Context) (string, error) {
	var out struct {
		ID string `json:"id"`
	}
	err := c.do(ctx, "GET", "/api/install", nil, &out)
	return out.ID, err
}

// QueueInstall queues an add, upgrade or remove for the installer agent. A
// second open request for the same bundle is ErrConflict.
func (c *Client) QueueInstall(ctx context.Context, in gateway.InstallInput) (gateway.InstallRequest, error) {
	var out gateway.InstallRequest
	err := c.act(ctx, "POST", "/api/installs", in, &out)
	return out, err
}

// QueueRetainDays queues a {kind: policy} request: the installer agent sets
// audit.retain_days in the stack's policy.yaml to days (1 to 3650) and
// restarts the gateway with it. A second open policy request is
// ErrConflict. The request is done once the gateway answers again; its
// message says what changed.
func (c *Client) QueueRetainDays(ctx context.Context, days int, requestedBy string) (gateway.InstallRequest, error) {
	return c.QueueInstall(ctx, gateway.InstallInput{
		Kind: "policy", Action: gateway.PolicyAction,
		Set:         map[string]string{gateway.PolicyRetainDays: strconv.Itoa(days)},
		RequestedBy: requestedBy,
	})
}

// QueueMaxSize queues a {kind: policy} request: the installer agent sets
// apps.max_size in the stack's policy.yaml to size (small, medium or
// large), the biggest size an app may be given, and restarts the gateway
// with it. Apps already bigger keep running. A second open policy request
// is ErrConflict.
func (c *Client) QueueMaxSize(ctx context.Context, size, requestedBy string) (gateway.InstallRequest, error) {
	return c.QueuePolicy(ctx, 0, size, requestedBy)
}

// QueuePolicy queues one {kind: policy} request for both settings: days
// above 0 sets audit.retain_days, a size sets apps.max_size. At least one
// must be given. QueuePolicySettings also sets audit.visible_days.
func (c *Client) QueuePolicy(ctx context.Context, days int, size, requestedBy string) (gateway.InstallRequest, error) {
	return c.QueuePolicySettings(ctx, PolicySettings{RetainDays: days, MaxSize: size}, requestedBy)
}

// QueueVisibleDays queues a {kind: policy} request: the installer agent
// sets audit.visible_days in the stack's policy.yaml to days, how many
// days of tool call records the gateway shows (1 to the days it keeps),
// and restarts the gateway with it. Older records are still kept, up to
// audit.retain_days, but never shown. A second open policy request is
// ErrConflict.
func (c *Client) QueueVisibleDays(ctx context.Context, days int, requestedBy string) (gateway.InstallRequest, error) {
	return c.QueuePolicySettings(ctx, PolicySettings{VisibleDays: days}, requestedBy)
}

// PolicySettings are the settings of one {kind: policy} request. A zero
// field is left as it is.
type PolicySettings struct {
	// RetainDays sets audit.retain_days: how many days of tool call
	// records the gateway keeps.
	RetainDays int
	// VisibleDays sets audit.visible_days: how many of them it shows. It
	// must not be more than the days kept after the request.
	VisibleDays int
	// MaxSize sets apps.max_size: small, medium or large.
	MaxSize string
}

// QueuePolicySettings queues one {kind: policy} request for any of the
// settings, which the agent sets together, so a plan change can raise
// retain_days and lower visible_days at once. At least one must be given.
func (c *Client) QueuePolicySettings(ctx context.Context, p PolicySettings, requestedBy string) (gateway.InstallRequest, error) {
	set := map[string]string{}
	if p.RetainDays > 0 {
		set[gateway.PolicyRetainDays] = strconv.Itoa(p.RetainDays)
	}
	if p.VisibleDays > 0 {
		set[gateway.PolicyVisibleDays] = strconv.Itoa(p.VisibleDays)
	}
	if p.MaxSize != "" {
		set[gateway.PolicyMaxSize] = p.MaxSize
	}
	return c.QueueInstall(ctx, gateway.InstallInput{Kind: "policy", Action: gateway.PolicyAction, Set: set, RequestedBy: requestedBy})
}

// QueueCookieZone queues a {kind: policy} request with cookie_zone alone:
// the installer agent turns the cookie filter on for zone, the shared
// parent domain of this server's domain (such as example.com for
// acme.example.com), so Traefik drops cookies apps set for it. zone none
// turns the filter off. When Traefik does not work with the filter, the
// agent puts it back and the request fails with "The cookie filter could
// not be turned on; Traefik is back as it was." and the reason. Install
// reports the zone in force once the request is done. A second open
// policy request is ErrConflict.
func (c *Client) QueueCookieZone(ctx context.Context, zone, requestedBy string) (gateway.InstallRequest, error) {
	return c.QueueInstall(ctx, gateway.InstallInput{
		Kind: "policy", Action: gateway.PolicyAction,
		Set:         map[string]string{gateway.PolicyCookieZone: zone},
		RequestedBy: requestedBy,
	})
}

// QueueHold sets the workspace hold with a {kind: policy} request with
// hold alone: reason is gateway.HoldUnpaid or gateway.HoldEnded, or "" to
// clear it. The gateway applies it at once and answers with the request
// already done; the agent is never handed it. While it is on, a start,
// restart, wake, install, deploy or upgrade, Hatchyard's own included, is
// refused with 409 and
// reason workspace_held (gateway.ReasonWorkspaceHeld); stopping apps is
// not, so the console stops them itself. Install reports the hold.
func (c *Client) QueueHold(ctx context.Context, reason, requestedBy string) (gateway.InstallRequest, error) {
	return c.QueueInstall(ctx, gateway.InstallInput{
		Kind: "policy", Action: gateway.PolicyAction,
		Set:         map[string]string{gateway.PolicyHold: reason},
		RequestedBy: requestedBy,
	})
}

// SetTrustedIssuer sets the gateway's issuer policy with PUT
// /api/admin/trusted-issuer (an operator key): from then on the gateway
// accepts the access tokens that console issues for it (gateway/tokens.go).
// A policy that does not pass the gateway's checks is refused with 400.
func (c *Client) SetTrustedIssuer(ctx context.Context, p gateway.TrustedIssuer) error {
	return c.do(ctx, http.MethodPut, "/api/admin/trusted-issuer", p, nil)
}

// ClearTrustedIssuer clears the gateway's issuer policy: it accepts no
// access token after it.
func (c *Client) ClearTrustedIssuer(ctx context.Context) error {
	return c.do(ctx, http.MethodDelete, "/api/admin/trusted-issuer", nil, nil)
}

// TrustedIssuer reads the gateway's issuer policy; nil when none is set.
func (c *Client) TrustedIssuer(ctx context.Context) (*gateway.TrustedIssuer, error) {
	var p gateway.TrustedIssuer
	if err := c.do(ctx, http.MethodGet, "/api/admin/trusted-issuer", nil, &p); err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return &p, nil
}

// SetConsoleLink sets where the gateway's installer agent checks in, with
// PUT /api/admin/console-link (an operator key). A gateway older than the
// route answers 404 (StatusCode).
func (c *Client) SetConsoleLink(ctx context.Context, l gateway.ConsoleLink) error {
	return c.do(ctx, http.MethodPut, "/api/admin/console-link", l, nil)
}

// GiteaProposals lists the pull requests propose-only callers opened
// through the gateway, open and lately ended, with GET
// /api/admin/gitea-proposals (an operator key). A gateway older than the
// route answers 404 (ErrNotFound).
func (c *Client) GiteaProposals(ctx context.Context) ([]gateway.GiteaProposal, error) {
	var p gateway.GiteaProposals
	if err := c.do(ctx, http.MethodGet, "/api/admin/gitea-proposals", nil, &p); err != nil {
		return nil, err
	}
	return p.Proposals, nil
}

// ConsoleLink reads the gateway's console link; its fields are empty when
// none is set. A gateway older than the route answers 404 (ErrNotFound).
func (c *Client) ConsoleLink(ctx context.Context) (gateway.ConsoleLink, error) {
	var l gateway.ConsoleLink
	err := c.do(ctx, http.MethodGet, "/api/admin/console-link", nil, &l)
	return l, err
}

// QueueUpgrade queues a {kind: upgrade} request: the installer agent
// downloads the hatchyard release version (such as v0.3.12) from GitHub,
// checks the Sigstore signature on the release's SHA256SUMS, checks the
// download against it and the version it prints, puts it in place of the
// hatchyard on the box (keeping the old one as hatchyard-previous), runs
// its hatchyard upgrade and restarts itself into it. When that upgrade
// fails, or the new agent does not start, the old hatchyard is put back. The gateway refuses a version
// lower than the one it runs (Install's Version), any version when it runs
// a local build (dev), and a second open upgrade request (ErrConflict).
func (c *Client) QueueUpgrade(ctx context.Context, version, requestedBy string) (gateway.InstallRequest, error) {
	return c.QueueInstall(ctx, gateway.InstallInput{
		Kind: "upgrade", Action: gateway.UpgradeAction, Version: version,
		RequestedBy: requestedBy,
	})
}

// QueuePark queues a park of the server (POST /api/installs, kind park):
// the installer agent stops every app and k3s, writes the setup record
// and unmounts the data disk. Park stops the gateway, so the outcome is
// not read back from it: the agent POSTs a gateway.ParkReport to
// reportURL, signed with the operator key (gateway.VerifyParkReport).
// Only a verified report with safe_to_delete true for this request's id
// says the server may be deleted.
func (c *Client) QueuePark(ctx context.Context, reportURL, requestedBy string) (gateway.InstallRequest, error) {
	return c.QueueInstall(ctx, gateway.InstallInput{
		Kind: "park", Action: gateway.ParkAction, ReportURL: reportURL,
		RequestedBy: requestedBy,
	})
}

// Install reads GET /api/install: the stack's id, the biggest app size,
// the days of tool call records kept and shown, the cookie zone in force
// ("" when the cookie filter is off), the workspace hold ("" when none),
// and the release the gateway runs (dev for a local build). A gateway
// from before a field leaves it at its zero value; MaxSize reads it as
// large.
func (c *Client) Install(ctx context.Context) (gateway.InstallInfo, error) {
	var out gateway.InstallInfo
	err := c.do(ctx, "GET", "/api/install", nil, &out)
	return out, err
}

// MaxSize reads the biggest size an app may be given on the stack: small,
// medium or large. A gateway from before the setting allows every size,
// so it reads as large.
func (c *Client) MaxSize(ctx context.Context) (string, error) {
	var out struct {
		MaxSize string `json:"max_size"`
	}
	if err := c.do(ctx, "GET", "/api/install", nil, &out); err != nil {
		return "", err
	}
	if out.MaxSize == "" {
		return config.LargestSize, nil
	}
	return out.MaxSize, nil
}

// longPollSlack is how much longer than a long poll's wait its request may
// take: the gateway's answer and the way back.
const longPollSlack = 15 * time.Second

// longPollHTTP is the HTTP client for a long poll of wait: its own
// timeout outlasts the wait.
func (c *Client) longPollHTTP(wait time.Duration) *http.Client {
	h := c.http
	if h.Timeout != 0 && h.Timeout < wait+longPollSlack {
		cp := *h
		cp.Timeout = wait + longPollSlack
		h = &cp
	}
	return h
}

// NextInstall takes the oldest pending request under a lease, waiting up to
// wait (at most a minute) for one. False means none came in time.
func (c *Client) NextInstall(ctx context.Context, wait time.Duration) (gateway.InstallRequest, bool, error) {
	h := c.longPollHTTP(wait)
	path := "/api/installs/next"
	if wait > 0 {
		path += "?wait=" + url.QueryEscape(wait.String())
	}
	var out gateway.InstallRequest
	status, err := c.doWith(ctx, h, "GET", path, nil, &out)
	if err != nil || status == http.StatusNoContent {
		return gateway.InstallRequest{}, false, err
	}
	return out, true, nil
}

// ReportInstall sends a heartbeat (state running) or the final state of a
// request. A report on a finished request is ErrConflict; an unknown id is
// ErrNotFound.
func (c *Client) ReportInstall(ctx context.Context, id string, u gateway.InstallUpdate) (gateway.InstallRequest, error) {
	var out gateway.InstallRequest
	err := c.do(ctx, "PATCH", "/api/installs/"+url.PathEscape(id), u, &out)
	return out, err
}

// ListInstalls returns up to limit requests (at most 100), newest first.
func (c *Client) ListInstalls(ctx context.Context, limit int) ([]gateway.InstallRequest, error) {
	path := "/api/installs"
	if limit > 0 {
		path += "?limit=" + strconv.Itoa(limit)
	}
	var out []gateway.InstallRequest
	err := c.do(ctx, "GET", path, nil, &out)
	return out, err
}
