package gateway

// The door's calls to the console: the token endpoint (a sign-in's code,
// a session's refresh), the ID-token key set, the revocation of a
// refresh token at sign-out, the team's members (for apps.access) and
// the private hosts the console registers as redirect addresses. Each
// authenticates with the door client (HTTP Basic). None is ever logged
// with its token, code or secret.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/store"
	"github.com/hatch-work/hatchyard/internal/oidc"
)

// idClaims are an ID token's claims.
type idClaims = oidc.IDClaims

// The limits of the door's console calls.
const (
	doorAnswerMax    = 256 << 10
	doorJWKSMaxAge   = time.Hour
	doorJWKSRefetch  = time.Minute
	doorMembersTTL   = 5 * time.Minute
	doorHostsEvery   = 10 * time.Minute
	doorTokenLeeway  = 60 * time.Second
	doorMaxIDTokenSz = 16 << 10
)

// consoleCache is one value read from the console, with when.
type consoleCache[T any] struct {
	mu      sync.Mutex
	val     T
	ok      bool
	at, try time.Time
}

func (c *consoleCache[T]) reset() {
	c.mu.Lock()
	var zero T
	c.val, c.ok, c.at, c.try = zero, false, time.Time{}, time.Time{}
	c.mu.Unlock()
}

// doorHTTP is the client the door calls the console with: 10 s, no
// redirects.
func (g *Gateway) doorHTTP() *http.Client {
	if g.tokenHTTP != nil {
		return g.tokenHTTP
	}
	return newTokenHTTP()
}

// doorTokens is a token endpoint's answer.
type doorTokens struct {
	IDToken      string `json:"id_token"`
	RefreshToken string `json:"refresh_token"`
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
}

// doorTokenError is a token endpoint's refusal: its status and error code.
type doorTokenError struct {
	Status int
	Code   string
}

func (e *doorTokenError) Error() string {
	return fmt.Sprintf("the console refused the sign-in (%d %s)", e.Status, e.Code)
}

// doorToken posts form to the console's token endpoint. status is the
// answer's status, 0 when the console could not be reached.
func (g *Gateway) doorToken(ctx context.Context, c *doorClient, form url.Values) (doorTokens, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.tokenURL(), strings.NewReader(form.Encode()))
	if err != nil {
		return doorTokens{}, 0, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.SetBasicAuth(url.QueryEscape(c.ClientID), url.QueryEscape(c.Secret))
	resp, err := g.doorHTTP().Do(req)
	if err != nil {
		return doorTokens{}, 0, errors.New("the console could not be reached")
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, doorAnswerMax))
	if err != nil {
		return doorTokens{}, 0, errors.New("the console's answer could not be read")
	}
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(body, &e)
		return doorTokens{}, resp.StatusCode, &doorTokenError{Status: resp.StatusCode, Code: e.Error}
	}
	var t doorTokens
	if err := json.Unmarshal(body, &t); err != nil {
		return doorTokens{}, resp.StatusCode, errors.New("the console's answer was not understood")
	}
	return t, resp.StatusCode, nil
}

// doorRefresh refreshes a session with the console. A refusal of the
// grant (400 invalid_grant, or any 4xx but 401 and 429) revokes it; the
// console out of reach, a 5xx, a 429 or a refusal of the door client
// itself (401: the client's secret is being rotated) is unreachable, so
// the grace applies.
func (g *Gateway) doorRefresh(ctx context.Context, c *doorClient, s store.DoorSession) (store.DoorSession, refreshOutcome) {
	if len(s.Refresh) == 0 || g.secrets == nil {
		return s, refreshRevoked
	}
	rt, err := g.secrets.OpenInternal(doorRefreshPurpose, s.IDHash, s.Refresh)
	if err != nil {
		return s, refreshRevoked
	}
	tok, status, err := g.doorToken(ctx, c, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {string(rt)}})
	clear(rt)
	if err != nil {
		switch {
		case status == 0, status >= 500, status == http.StatusTooManyRequests, status == http.StatusUnauthorized:
			return s, refreshUnreachable
		default:
			return s, refreshRevoked
		}
	}
	next := s
	if tok.RefreshToken != "" {
		sealed, err := g.secrets.SealInternal(doorRefreshPurpose, s.IDHash, []byte(tok.RefreshToken))
		if err != nil {
			return s, refreshUnreachable
		}
		next.Refresh = sealed
	}
	if tok.IDToken == "" {
		// The console always sends one for openid: without it the team
		// and role are not checked, so this counts as a failed check (the
		// grace, then denied). The rotated refresh token is kept.
		return next, refreshUnchecked
	}
	claims, err := g.verifyDoorIDToken(ctx, c, tok.IDToken, "")
	if err != nil || claims.Subject != s.Sub {
		return s, refreshRevoked
	}
	d := doorClaimsOf(claims)
	next.TeamID, next.Role = d.TeamID, d.Role
	if claims.Email != "" {
		next.Email = claims.Email
	}
	next.CheckedAt = g.now().UTC()
	return next, refreshOK
}

// revokeDoorRefresh tells the console a session's refresh token is no
// longer used, at sign-out. Best effort: the session ends either way.
func (g *Gateway) revokeDoorRefresh(ctx context.Context, s store.DoorSession) {
	c := g.doorClientNow()
	if c == nil || len(s.Refresh) == 0 || g.secrets == nil {
		return
	}
	rt, err := g.secrets.OpenInternal(doorRefreshPurpose, s.IDHash, s.Refresh)
	if err != nil {
		return
	}
	form := url.Values{"token": {string(rt)}, "token_type_hint": {"refresh_token"}}
	clear(rt)
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodPost, c.revokeURL(), strings.NewReader(form.Encode()))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(url.QueryEscape(c.ClientID), url.QueryEscape(c.Secret))
	if resp, err := g.doorHTTP().Do(req); err == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, doorAnswerMax))
		resp.Body.Close()
	}
}

// doorGet GETs a console address with the door client's credentials and
// decodes its JSON answer into v. status is 0 when it could not be reached.
func (g *Gateway) doorConsoleJSON(ctx context.Context, c *doorClient, method, u string, in, v any) (int, error) {
	return g.doorConsoleDo(ctx, c, method, u, in, v, nil)
}

// doorConsoleCall is doorConsoleJSON with no body, which also reads a
// refusal's JSON into errV.
func (g *Gateway) doorConsoleCall(ctx context.Context, c *doorClient, method, u string, v, errV any) (int, error) {
	return g.doorConsoleDo(ctx, c, method, u, nil, v, errV)
}

func (g *Gateway) doorConsoleDo(ctx context.Context, c *doorClient, method, u string, in, v, errV any) (int, error) {
	var body io.Reader
	if in != nil {
		b, _ := json.Marshal(in)
		body = strings.NewReader(string(b))
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.SetBasicAuth(url.QueryEscape(c.ClientID), url.QueryEscape(c.Secret))
	resp, err := g.doorHTTP().Do(req)
	if err != nil {
		return 0, errors.New("the console could not be reached")
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, doorAnswerMax))
	if err != nil {
		return resp.StatusCode, errors.New("the console's answer could not be read")
	}
	if resp.StatusCode/100 != 2 {
		if errV != nil {
			_ = json.Unmarshal(b, errV)
		}
		return resp.StatusCode, fmt.Errorf("the console answered %d", resp.StatusCode)
	}
	if v != nil {
		if err := json.Unmarshal(b, v); err != nil {
			return resp.StatusCode, errors.New("the console's answer was not understood")
		}
	}
	return resp.StatusCode, nil
}

// doorJWKS is the console's ID-token key set; fresh asks for a new read
// (at most once a minute).
func (g *Gateway) doorJWKS(ctx context.Context, c *doorClient, fresh bool) ([]byte, error) {
	k := &g.door.jwks
	k.mu.Lock()
	defer k.mu.Unlock()
	now := g.now()
	if k.ok && !fresh && now.Sub(k.at) < doorJWKSMaxAge {
		return k.val, nil
	}
	if k.ok && now.Sub(k.try) < doorJWKSRefetch {
		return k.val, nil
	}
	k.try = now
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.jwksURL(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := g.doorHTTP().Do(req)
	if err != nil {
		if k.ok {
			return k.val, nil
		}
		return nil, errors.New("the console's keys could not be read")
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil || resp.StatusCode != http.StatusOK || !json.Valid(b) {
		if k.ok {
			return k.val, nil
		}
		return nil, errors.New("the console's keys could not be read")
	}
	k.val, k.ok, k.at = b, true, now
	return b, nil
}

// verifyDoorIDToken checks an ID token from the console: an ES256
// signature by a key of the console's ID-token set (never an access
// token: typ at+jwt, or a kid of the trusted issuer's access-token
// prefix, is refused), iss the console, aud and azp the door client,
// not expired, and nonce when one is given.
func (g *Gateway) verifyDoorIDToken(ctx context.Context, c *doorClient, raw, nonce string) (idClaims, error) {
	if raw == "" || len(raw) > doorMaxIDTokenSz || strings.Count(raw, ".") != 2 {
		return idClaims{}, errors.New("no ID token")
	}
	var hdr struct {
		Typ string `json:"typ"`
		Kid string `json:"kid"`
	}
	hb, err := base64.RawURLEncoding.DecodeString(raw[:strings.IndexByte(raw, '.')])
	if err != nil || json.Unmarshal(hb, &hdr) != nil {
		return idClaims{}, errors.New("the ID token's header is not valid")
	}
	if strings.EqualFold(hdr.Typ, AccessTokenTyp) {
		return idClaims{}, errors.New("an access token is not an ID token")
	}
	if p := g.TrustedIssuerPolicy(); p != nil && strings.HasPrefix(hdr.Kid, p.KidPrefix) {
		return idClaims{}, errors.New("an access token's key is not an ID token's")
	}
	keys, err := g.doorJWKS(ctx, c, false)
	if err != nil {
		return idClaims{}, err
	}
	claims, err := oidc.VerifyIDToken(raw, keys)
	if err != nil {
		if keys, err = g.doorJWKS(ctx, c, true); err != nil {
			return idClaims{}, err
		}
		if claims, err = oidc.VerifyIDToken(raw, keys); err != nil {
			return idClaims{}, err
		}
	}
	now := g.now()
	switch {
	case claims.Issuer != c.Issuer:
		return idClaims{}, errors.New("the ID token is from another issuer")
	case claims.Audience != c.ClientID:
		return idClaims{}, errors.New("the ID token is for another client")
	case claims.AuthorizedParty != "" && claims.AuthorizedParty != c.ClientID:
		return idClaims{}, errors.New("the ID token was issued to another client")
	case claims.Expiry == 0 || now.After(time.Unix(claims.Expiry, 0).Add(doorTokenLeeway)):
		return idClaims{}, errors.New("the ID token has expired")
	case claims.IssuedAt != 0 && time.Unix(claims.IssuedAt, 0).After(now.Add(doorTokenLeeway)):
		return idClaims{}, errors.New("the ID token is from the future")
	case nonce != "" && claims.Nonce != nonce:
		return idClaims{}, errors.New("the ID token is for another sign-in")
	case !memberSubRe.MatchString(claims.Subject):
		return idClaims{}, errors.New("the ID token names nobody")
	}
	return claims, nil
}

// DoorMember is one member of the server's team, as the console lists
// them for the door (GET /api/door/members).
type DoorMember struct {
	ID    int64  `json:"id"`
	Name  string `json:"name"`
	Email string `json:"email"`
	Role  string `json:"role"`
}

// DoorMembers lists the team's members, read from the console at most
// every five minutes.
func (g *Gateway) DoorMembers(ctx context.Context) ([]DoorMember, error) {
	c := g.doorClientNow()
	if c == nil {
		return nil, refuse(http.StatusConflict, "%s", accessNoDoorText)
	}
	m := &g.door.members
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ok && g.now().Sub(m.at) < doorMembersTTL {
		return m.val, nil
	}
	var out struct {
		Members []DoorMember `json:"members"`
	}
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if _, err := g.doorConsoleJSON(cctx, c, http.MethodGet, c.membersURL(), nil, &out); err != nil {
		if m.ok {
			return m.val, nil
		}
		return nil, refuse(http.StatusServiceUnavailable, "the team's members could not be read from the console right now; try again in a minute")
	}
	m.val, m.ok, m.at = out.Members, true, g.now()
	return out.Members, nil
}

// pushDoorHosts tells the console the hosts of this server's private
// apps, so it registers exactly their callback addresses for the door
// client: on a change, and every ten minutes.
func (g *Gateway) pushDoorHosts(ctx context.Context, hosts []string) {
	c := g.doorClientNow()
	if c == nil {
		return
	}
	key := strings.Join(hosts, ",")
	d := &g.door
	d.pushedMu.Lock()
	same := d.pushed == key && g.now().Sub(d.pushedAt) < doorHostsEvery
	d.pushedMu.Unlock()
	if same {
		return
	}
	if hosts == nil {
		hosts = []string{}
	}
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	status, err := g.doorConsoleJSON(cctx, c, http.MethodPut, c.hostsURL(), map[string]any{"hosts": hosts}, nil)
	if err != nil && status != http.StatusNotFound {
		g.doorLog().WarnContext(ctx, "door: the console could not be told the private apps' addresses; trying again next minute", "kind", "door", "status", status)
		return
	}
	d.pushedMu.Lock()
	d.pushed, d.pushedAt = key, g.now()
	d.pushedMu.Unlock()
}

// itoa64 is n in decimal.
func itoa64(n int64) string { return strconv.FormatInt(n, 10) }
