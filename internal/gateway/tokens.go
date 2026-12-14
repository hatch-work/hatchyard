package gateway

// Console-issued access tokens: the gateway as an OAuth 2.0 resource server.
//
// The hosted console is an authorization server. Through OAuth token
// exchange it issues short-lived JWT access tokens (RFC 9068) for one
// member and one gateway, and an OAuth client such as Hatch calls the
// gateway's /mcp and API with them, next to the gateway's own hy_ keys.
//
// The console tells the gateway which issuer to trust with PUT
// /api/admin/trusted-issuer (operator key only); DELETE clears it. The
// gateway saves the policy in its store, so it outlives a restart. Without
// one, as on a self-hosted gateway with no console, no token is accepted.
//
// A bearer that is not a known key and has the three parts of a JWT is
// checked against the policy: an ES256 signature by a key from the
// issuer's JWKS whose kid starts with the policy's kid_prefix (so an ID
// token, signed by another key, never passes), typ at+jwt, iss, aud equal
// to the policy's audience, install_id equal to the policy's, the times
// (60 s leeway, and no longer than max_ttl from iat to exp), and sub,
// client_id, team_id, role and jti present, and chg, when present,
// "request" (the change queue: an admin's client narrowed to asking for
// changes; changes_authority.go). Its grants come from scope;
// operator, observer and agent, and the machine grants scans:report and
// registry:push, are dropped, so a token never opens the operator API, the
// agent's routes or a pipeline's. The principal is an in-memory key named
// member:<sub>, with no store row; every call it makes is audited with the
// member and the client.

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// TrustedIssuer is the issuer policy: which console's access tokens the
// gateway accepts, and for what.
type TrustedIssuer struct {
	// Issuer is the tokens' iss: the console's https URL.
	Issuer string `json:"issuer"`
	// JWKSURI is where the console publishes the keys it signs access
	// tokens with: an https URL.
	JWKSURI string `json:"jwks_uri"`
	// Audience is this gateway's own URL: a token's aud must equal it.
	Audience string `json:"audience"`
	// InstallID is this install's id at the console: a token's
	// install_id must equal it.
	InstallID int64 `json:"install_id"`
	// KidPrefix starts the kid of every access-token signing key, such
	// as at-; a key without it is never used.
	KidPrefix string `json:"kid_prefix"`
	// Typ is the tokens' typ header: at+jwt.
	Typ string `json:"typ"`
	// MaxTTL is the most seconds from a token's iat to its exp, 1 to
	// MaxTokenTTL.
	MaxTTL int64 `json:"max_ttl"`
}

const (
	// AccessTokenTyp is the only typ an access token may have.
	AccessTokenTyp = "at+jwt"
	// MaxTokenTTL caps a policy's max_ttl, in seconds.
	MaxTokenTTL = 900
	// tokenLeeway is the clock skew allowed on iat, nbf and exp.
	tokenLeeway = 60 * time.Second
	// jwksMaxAge is the longest a fetched JWKS is used.
	jwksMaxAge = time.Hour
	// jwksRefetchEvery is the least time between two fetches of the
	// JWKS, so unknown kids cannot make the gateway hammer the console.
	jwksRefetchEvery = time.Minute
	// jwksMaxBytes caps a JWKS answer.
	jwksMaxBytes = 64 << 10
	// maxTokenBytes caps a bearer that is checked as a token.
	maxTokenBytes = 8 << 10
	// MemberKeyPrefix starts the name of a token's principal.
	MemberKeyPrefix = "member:"
)

var (
	memberSubRe   = regexp.MustCompile(`^[1-9][0-9]{0,18}$`)
	clientIDRe    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
	kidPrefixRe   = regexp.MustCompile(`^[A-Za-z0-9._-]{1,32}$`)
	tokenNoGrants = map[string]bool{OperatorGrant: true, ObserverGrant: true, AgentGrant: true, ScansReportGrant: true, RegistryPushGrant: true, model.ChangesReportGrant: true}
)

// checkTrustedIssuer checks a policy the console sends.
func checkTrustedIssuer(p TrustedIssuer) error {
	for name, v := range map[string]string{"issuer": p.Issuer, "jwks_uri": p.JWKSURI, "audience": p.Audience} {
		u, err := url.Parse(v)
		if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Fragment != "" || len(v) > 512 {
			return fmt.Errorf("%s must be an https URL, such as https://console.example.com", name)
		}
	}
	if p.InstallID <= 0 {
		return errors.New("install_id must be this install's id at the console, a whole number above 0")
	}
	if !kidPrefixRe.MatchString(p.KidPrefix) {
		return errors.New("kid_prefix must be 1 to 32 letters, digits, dots, dashes or underscores, such as at-")
	}
	if p.Typ != AccessTokenTyp {
		return fmt.Errorf("typ must be %s", AccessTokenTyp)
	}
	if p.MaxTTL < 1 || p.MaxTTL > MaxTokenTTL {
		return fmt.Errorf("max_ttl must be 1 to %d seconds, such as 600", MaxTokenTTL)
	}
	return nil
}

// jwksCache holds the issuer's signing keys, by kid.
type jwksCache struct {
	mu        sync.Mutex
	uri       string // the jwks_uri the keys came from
	keys      map[string]*ecdsa.PublicKey
	fetchedAt time.Time // the last good fetch
	triedAt   time.Time // the last fetch, good or not
}

// newTokenHTTP is the client the JWKS is fetched with: 10 s, no redirects.
func newTokenHTTP() *http.Client {
	return &http.Client{
		Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// initTrustedIssuer reads the issuer policy saved in the store.
func (g *Gateway) initTrustedIssuer() error {
	raw, err := g.store.TrustedIssuer()
	if err != nil {
		return fmt.Errorf("read the trusted issuer: %w", err)
	}
	if raw == "" {
		return nil
	}
	var p TrustedIssuer
	if err := json.Unmarshal([]byte(raw), &p); err != nil || checkTrustedIssuer(p) != nil {
		// A saved policy that no longer passes accepts no tokens; the
		// console sends it again.
		slog.Default().Warn("tokens: the saved trusted issuer is not valid; no access token is accepted until the console sends it again", "kind", "token")
		return nil
	}
	g.issuer.Store(&p)
	return nil
}

// TrustedIssuerPolicy is the issuer policy in force, or nil for none.
func (g *Gateway) TrustedIssuerPolicy() *TrustedIssuer {
	return g.issuer.Load()
}

// SetTrustedIssuer checks, saves and applies an issuer policy; nil clears
// it, and then no token is accepted.
func (g *Gateway) SetTrustedIssuer(p *TrustedIssuer) error {
	raw := ""
	if p != nil {
		if err := checkTrustedIssuer(*p); err != nil {
			return refuse(http.StatusBadRequest, "%s", err.Error())
		}
		b, _ := json.Marshal(p)
		raw = string(b)
	}
	if err := g.store.SetTrustedIssuer(raw); err != nil {
		return fmt.Errorf("the trusted issuer could not be saved: %w", err)
	}
	if p == nil {
		g.issuer.Store(nil)
	} else {
		cp := *p
		g.issuer.Store(&cp)
	}
	// The keys of another issuer are never used.
	g.jwks.mu.Lock()
	g.jwks.keys, g.jwks.uri, g.jwks.fetchedAt, g.jwks.triedAt = nil, "", time.Time{}, time.Time{}
	g.jwks.mu.Unlock()
	return nil
}

// looksLikeJWT reports whether a bearer has the three dot-separated parts
// of a signed JWT.
func looksLikeJWT(s string) bool {
	return len(s) <= maxTokenBytes && strings.Count(s, ".") == 2 && !strings.HasPrefix(s, "hy_")
}

// accessClaims are the claims an access token must carry.
type accessClaims struct {
	Iss       string          `json:"iss"`
	Aud       json.RawMessage `json:"aud"`
	Sub       string          `json:"sub"`
	ClientID  string          `json:"client_id"`
	TeamID    *int64          `json:"team_id"`
	InstallID *int64          `json:"install_id"`
	Role      string          `json:"role"`
	Chg       string          `json:"chg"`
	Scope     string          `json:"scope"`
	Iat       *int64          `json:"iat"`
	Nbf       *int64          `json:"nbf"`
	Exp       *int64          `json:"exp"`
	Jti       string          `json:"jti"`
}

// errToken is why a token was not accepted, for the log only: the caller
// is told only that a valid key is required.
type errToken string

func (e errToken) Error() string { return "access token refused: " + string(e) }

// authenticateToken checks a console-issued access token and returns its
// principal. Any failure is ErrUnauthenticated; the reason is logged.
func (g *Gateway) authenticateToken(ctx context.Context, raw string) (Key, error) {
	key, err := g.verifyToken(ctx, raw)
	if err != nil {
		slog.Default().InfoContext(ctx, "tokens: an access token was refused", "kind", "token", "reason", err.Error())
		return Key{}, ErrUnauthenticated
	}
	return key, nil
}

func (g *Gateway) verifyToken(ctx context.Context, raw string) (Key, error) {
	p := g.issuer.Load()
	if p == nil {
		return Key{}, errToken("no trusted issuer is set")
	}
	tok, err := jwt.ParseSigned(raw, []jose.SignatureAlgorithm{jose.ES256})
	if err != nil {
		return Key{}, errToken("not an ES256 JWT")
	}
	if len(tok.Headers) != 1 {
		return Key{}, errToken("not one signature")
	}
	h := tok.Headers[0]
	if h.Algorithm != string(jose.ES256) {
		return Key{}, errToken("alg is not ES256")
	}
	typ, _ := h.ExtraHeaders[jose.HeaderType].(string)
	if !strings.EqualFold(typ, p.Typ) && !strings.EqualFold(typ, "application/"+p.Typ) {
		return Key{}, errToken("typ is not " + p.Typ)
	}
	if h.KeyID == "" || !strings.HasPrefix(h.KeyID, p.KidPrefix) {
		return Key{}, errToken("kid is not an access-token key")
	}
	pub, err := g.tokenKey(ctx, p, h.KeyID)
	if err != nil {
		return Key{}, err
	}
	var c accessClaims
	if err := tok.Claims(pub, &c); err != nil {
		return Key{}, errToken("bad signature or claims")
	}
	return checkAccessClaims(p, c, g.now())
}

// checkAccessClaims checks a verified token's claims against the policy
// at now, and makes the principal.
func checkAccessClaims(p *TrustedIssuer, c accessClaims, now time.Time) (Key, error) {
	if c.Iss != p.Issuer {
		return Key{}, errToken("wrong iss")
	}
	var aud string
	if err := json.Unmarshal(c.Aud, &aud); err != nil || aud != p.Audience {
		return Key{}, errToken("aud is not this gateway")
	}
	if c.InstallID == nil || *c.InstallID != p.InstallID {
		return Key{}, errToken("install_id is not this install")
	}
	if c.TeamID == nil || *c.TeamID <= 0 {
		return Key{}, errToken("no team_id")
	}
	if !memberSubRe.MatchString(c.Sub) {
		return Key{}, errToken("sub is not an account id")
	}
	if !clientIDRe.MatchString(c.ClientID) {
		return Key{}, errToken("no client_id")
	}
	if !slices.Contains(model.MemberRoles, c.Role) {
		return Key{}, errToken("role is not admin, developer or contributor")
	}
	if c.Chg != "" && c.Chg != model.ChangeClaimRequest {
		return Key{}, errToken("chg is not request")
	}
	if c.Jti == "" || len(c.Jti) > 256 {
		return Key{}, errToken("no jti")
	}
	if c.Iat == nil || c.Nbf == nil || c.Exp == nil {
		return Key{}, errToken("iat, nbf and exp are required")
	}
	iat, nbf, exp := time.Unix(*c.Iat, 0), time.Unix(*c.Nbf, 0), time.Unix(*c.Exp, 0)
	switch {
	case !now.Before(exp.Add(tokenLeeway)):
		return Key{}, errToken("expired")
	case nbf.After(now.Add(tokenLeeway)):
		return Key{}, errToken("not valid yet")
	case iat.After(now.Add(tokenLeeway)):
		return Key{}, errToken("issued in the future")
	case !exp.After(iat) || nbf.After(exp):
		return Key{}, errToken("times out of order")
	case *c.Exp > *c.Iat+p.MaxTTL: // iat is bounded above by now, so this cannot wrap
		return Key{}, errToken("lives longer than max_ttl")
	}
	var grants []string
	for _, gr := range strings.Fields(c.Scope) {
		if tokenNoGrants[gr] || slices.Contains(grants, gr) {
			continue
		}
		if bundle, _, err := ParseGrant(gr); err != nil || bundle == "" {
			continue
		}
		grants = append(grants, gr)
	}
	// An admin's token acts as an admin in the change queue, unless the
	// admin narrowed this client to requests (chg); any other role's asks.
	mode := model.ChangeModeRequest
	if c.Role == model.RoleAdmin && c.Chg == "" {
		mode = model.ChangeModeAdmin
	}
	return Key{
		Name:       MemberKeyPrefix + c.Sub,
		Grants:     grants,
		CreatedAt:  iat,
		ExpiresAt:  exp,
		Member:     c.Sub,
		ClientID:   c.ClientID,
		Role:       c.Role,
		ChangeMode: mode,
	}, nil
}

// tokenKey is the issuer's signing key with kid: from the cached JWKS when
// it is under jwksMaxAge old, else fetched again, at most once a
// jwksRefetchEvery (an unknown kid included).
func (g *Gateway) tokenKey(ctx context.Context, p *TrustedIssuer, kid string) (*ecdsa.PublicKey, error) {
	c := &g.jwks
	c.mu.Lock()
	defer c.mu.Unlock()
	now := g.now()
	fresh := c.uri == p.JWKSURI && c.keys != nil && now.Sub(c.fetchedAt) < jwksMaxAge
	if fresh {
		if k, ok := c.keys[kid]; ok {
			return k, nil
		}
	}
	if !c.triedAt.IsZero() && c.uri == p.JWKSURI && now.Sub(c.triedAt) < jwksRefetchEvery {
		if !fresh {
			return nil, errToken("the issuer's keys could not be fetched lately")
		}
		return nil, errToken("unknown kid")
	}
	c.triedAt, c.uri = now, p.JWKSURI
	keys, err := g.fetchJWKS(ctx, p)
	if err != nil {
		slog.Default().WarnContext(ctx, "tokens: the issuer's keys could not be fetched", "kind", "token", "err", err.Error())
		if !fresh {
			c.keys = nil
		}
		return nil, errToken("the issuer's keys could not be fetched")
	}
	c.keys, c.fetchedAt = keys, now
	if k, ok := keys[kid]; ok {
		return k, nil
	}
	return nil, errToken("unknown kid")
}

// fetchJWKS gets the issuer's JWKS and keeps the P-256 signing keys whose
// kid starts with the policy's kid_prefix.
func (g *Gateway) fetchJWKS(ctx context.Context, p *TrustedIssuer) (map[string]*ecdsa.PublicKey, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.JWKSURI, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	client := g.tokenHTTP
	if client == nil {
		client = newTokenHTTP()
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the JWKS answered %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, jwksMaxBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > jwksMaxBytes {
		return nil, errors.New("the JWKS is too big")
	}
	var set jose.JSONWebKeySet
	if err := json.Unmarshal(body, &set); err != nil {
		return nil, fmt.Errorf("the JWKS is not valid: %w", err)
	}
	out := map[string]*ecdsa.PublicKey{}
	for _, k := range set.Keys {
		if k.KeyID == "" || !strings.HasPrefix(k.KeyID, p.KidPrefix) || !k.Valid() || !k.IsPublic() {
			continue
		}
		if k.Use != "" && k.Use != "sig" {
			continue
		}
		if k.Algorithm != "" && k.Algorithm != string(jose.ES256) {
			continue
		}
		pub, ok := k.Key.(*ecdsa.PublicKey)
		if !ok || pub.Curve != elliptic.P256() {
			continue
		}
		out[k.KeyID] = pub
	}
	return out, nil
}

// --- the admin route ---

// apiPutTrustedIssuer sets the issuer policy (operator key only).
func (g *Gateway) apiPutTrustedIssuer(w http.ResponseWriter, r *http.Request) {
	var p TrustedIssuer
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		writeError(w, http.StatusBadRequest, "the trusted issuer takes issuer, jwks_uri, audience, install_id, kid_prefix, typ and max_ttl: "+err.Error())
		return
	}
	err := g.SetTrustedIssuer(&p)
	g.auditChange(r, "trusted_issuer.set", nameSummary("issuer", p.Issuer, "audience", p.Audience), err)
	if err != nil {
		writeQueueError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

// apiGetTrustedIssuer reads the issuer policy: 404 when there is none.
func (g *Gateway) apiGetTrustedIssuer(w http.ResponseWriter, r *http.Request) {
	p := g.TrustedIssuerPolicy()
	if p == nil {
		writeError(w, http.StatusNotFound, "no trusted issuer is set: no access token is accepted")
		return
	}
	writeJSON(w, http.StatusOK, p)
}

// apiDeleteTrustedIssuer clears the issuer policy: no token is accepted
// after it.
func (g *Gateway) apiDeleteTrustedIssuer(w http.ResponseWriter, r *http.Request) {
	err := g.SetTrustedIssuer(nil)
	g.auditChange(r, "trusted_issuer.clear", "", err)
	if err != nil {
		writeQueueError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
