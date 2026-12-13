package console

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/hatch-work/hatchyard/internal/oidc"
)

// The sign-in clients: apps, such as Hatch, that sign people in with
// Hatchyard (spec §4.1). Each is a row in oauth_clients, added with
// `hatchyard console client add`, never through a web page. A client is
// confidential: it proves itself with HTTP Basic (client_secret_basic), and
// only the SHA-256 of its secret is stored.
const (
	// clientFailLimit wrong secrets from one address for one client within
	// clientFailWindow lock that client out from that address for
	// clientFailWindow from the failure that reached the limit (ruling S1).
	clientFailLimit  = 20
	clientFailWindow = 15 * time.Minute
	// oldClientSecretFor is how long the previous secret keeps working
	// after `client secret` makes a new one.
	oldClientSecretFor = 24 * time.Hour
	// maxClientName bounds a client's name.
	maxClientName = 100
)

// clientLockout counts wrong client secrets per key (client and address)
// and holds each lockout for a fixed clientFailWindow from the failure that
// started it, however the tries are spaced. Both maps are bounded like the
// sign-in limits; expired locks go first when room is needed.
type clientLockout struct {
	mu    sync.Mutex
	fails *window
	until map[string]time.Time
}

func newClientLockout() *clientLockout {
	return &clientLockout{fails: newWindow(clientFailLimit, clientFailWindow), until: map[string]time.Time{}}
}

// locked reports whether key is locked out at now.
func (l *clientLockout) locked(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	t, ok := l.until[key]
	if ok && !now.Before(t) {
		delete(l.until, key)
		return false
	}
	return ok
}

// fail counts one wrong secret for key. It reports whether this failure
// started a lockout: the limit was reached, so key is locked until
// now+clientFailWindow and its count starts again from zero.
func (l *clientLockout) fail(key string, now time.Time) (started bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.fails.add(key, now)
	if !l.fails.full(key, now) {
		return false
	}
	delete(l.fails.events, key)
	makeRoom(l.until, now, func(k string) {
		if !now.Before(l.until[k]) {
			delete(l.until, k)
		}
	}, func(t time.Time) time.Time { return t })
	l.until[key] = now.Add(clientFailWindow)
	return true
}

// slugRE is the shape of a client id: 3 to 40 lowercase letters, digits and
// dashes, not starting or ending with a dash.
var slugRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,38}[a-z0-9]$`)

// noSecretHash stands in for a missing secret slot, so every check makes
// the same two compares. It is not hex, so no presented secret's hash can
// ever equal it.
var noSecretHash = strings.Repeat("-", 64)

var (
	// ErrClientExists is AddClient with an id already registered.
	ErrClientExists = errors.New("a sign-in client with that id already exists")
	// errClientAuth is a client that did not prove itself: unknown, wrong
	// secret, disabled, or a dev client while dev clients are off. The
	// token endpoints answer it with 401 invalid_client.
	errClientAuth = errors.New("client authentication failed")
	// errClientLocked is errClientAuth for a wrong secret while this client
	// and address are locked out. It is not counted or audited again.
	errClientLocked = fmt.Errorf("%w: too many wrong secrets from this address", errClientAuth)
)

// OAuthClient is one registered sign-in client.
type OAuthClient struct {
	ID, Name                  string
	SecretHash, OldSecretHash string
	// OldSecretUntil is when the old secret stops working; zero with no
	// old secret.
	OldSecretUntil time.Time
	// RedirectURIs and LogoutURIs are matched byte for byte.
	RedirectURIs, LogoutURIs []string
	// AfterSignupURI is the one address a person who signed up from this
	// client is sent to afterwards.
	AfterSignupURI string
	Dev, Disabled  bool
	CreatedAt      time.Time
}

// NewClient is what `client add` registers.
type NewClient struct {
	ID, Name                 string
	RedirectURIs, LogoutURIs []string
	AfterSignupURI           string
	Dev                      bool
}

// CheckClient reports whether c may be registered: a valid id, a short
// plain name, at least one redirect address, and every redirect, logout and
// after-sign-up address allowed by oidc.CheckRedirectURI.
func CheckClient(c NewClient) error {
	if !slugRE.MatchString(c.ID) {
		return errors.New("The client id must be 3 to 40 lowercase letters, digits and dashes, not starting or ending with a dash, such as hatch")
	}
	if c.ID == sourceHatchyard {
		return errors.New("The client id hatchyard is kept for the console itself. Choose another")
	}
	if strings.HasPrefix(c.ID, dynPrefix) {
		return errors.New("Client ids starting dyn- are kept for apps that register themselves. Choose another")
	}
	if strings.HasPrefix(c.ID, doorClientPrefix) {
		return errors.New("Client ids starting gw- are kept for the front doors of servers, which the console makes itself. Choose another")
	}
	if keptAppIDRE.MatchString(c.ID) {
		return errors.New("Client ids that are a or b followed by digits are kept for the apps on servers, which the console makes itself. Choose another")
	}
	if len(c.Name) > maxClientName || strings.IndexFunc(c.Name, unicode.IsControl) >= 0 {
		return fmt.Errorf("The client name must be plain text of at most %d characters", maxClientName)
	}
	if len(c.RedirectURIs) == 0 {
		return errors.New("A client needs at least one redirect address (--redirect)")
	}
	for _, u := range c.RedirectURIs {
		if err := oidc.CheckRedirectURI(u, c.Dev); err != nil {
			return err
		}
	}
	for _, u := range c.LogoutURIs {
		if err := oidc.CheckRedirectURI(u, c.Dev); err != nil {
			return fmt.Errorf("Sign-out address: %w", err)
		}
	}
	if c.AfterSignupURI == "" {
		return errors.New("A client needs its after sign-up address (--after-signup)")
	}
	if err := oidc.CheckRedirectURI(c.AfterSignupURI, c.Dev); err != nil {
		return fmt.Errorf("After sign-up address: %w", err)
	}
	return nil
}

// AddClient registers c and returns its secret: 32 random bytes, shown to
// the operator once. Only its hash is stored. An empty name is the id.
func AddClient(st *Store, c NewClient, now time.Time) (secret string, err error) {
	if c.Name == "" {
		c.Name = c.ID
	}
	if err := CheckClient(c); err != nil {
		return "", err
	}
	if secret, err = randomToken(); err != nil {
		return "", err
	}
	redirects, err := json.Marshal(nonNil(c.RedirectURIs))
	if err != nil {
		return "", err
	}
	logouts, err := json.Marshal(nonNil(c.LogoutURIs))
	if err != nil {
		return "", err
	}
	res, err := st.db.Exec(`INSERT INTO oauth_clients (id, name, secret_hash, redirect_uris, logout_uris, after_signup_uri, dev, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT(id) DO NOTHING`,
		c.ID, c.Name, hashToken(secret), string(redirects), string(logouts), c.AfterSignupURI, c.Dev, ts(now))
	if err != nil {
		return "", err
	}
	if n, err := res.RowsAffected(); err != nil {
		return "", err
	} else if n == 0 {
		return "", ErrClientExists
	}
	return secret, nil
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// NewClientSecret gives client id a new secret and returns it. The previous
// secret keeps working until now+24h, so the client can be redeployed with
// the new one without a gap. ErrNotFound for an unknown id.
func NewClientSecret(st *Store, id string, now time.Time) (string, error) {
	if isDoorClientID(id) {
		return "", errors.New("A server's front door gets a new secret by itself, with its operator key. Nothing was changed")
	}
	if isAppClientID(id) {
		return "", errors.New("An app's sign-in client gets a new secret only when a team admin asks for one on the app's server. Nothing was changed")
	}
	return newClientSecret(st, id, now)
}

// newClientSecret is NewClientSecret for any client, the console's own
// included.
func newClientSecret(st *Store, id string, now time.Time) (string, error) {
	secret, err := randomToken()
	if err != nil {
		return "", err
	}
	res, err := st.db.Exec(`UPDATE oauth_clients SET old_secret_hash = secret_hash, old_secret_until = ?, secret_hash = ? WHERE id = ?`,
		ts(now.Add(oldClientSecretFor)), hashToken(secret), id)
	if err != nil {
		return "", err
	}
	if n, err := res.RowsAffected(); err != nil {
		return "", err
	} else if n == 0 {
		return "", ErrNotFound
	}
	return secret, nil
}

// SetClientDisabled turns client id off or on. Turning it off also revokes
// every grant it holds, with every token, in the same transaction: turned
// on again, it signs people in afresh. ErrNotFound for an unknown id.
func (s *Store) SetClientDisabled(id string, disabled bool, at time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`UPDATE oauth_clients SET disabled = ? WHERE id = ?`, disabled, id)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrNotFound
	}
	if disabled {
		if err := revokeClientGrants(tx, id, at); err != nil {
			return err
		}
	}
	return tx.Commit()
}

const clientColumns = `id, name, secret_hash, old_secret_hash, old_secret_until, redirect_uris, logout_uris, after_signup_uri, dev, disabled, created_at`

func scanClient(row interface{ Scan(...any) error }) (OAuthClient, error) {
	var c OAuthClient
	var oldHash, oldUntil sql.NullString
	var redirects, logouts, created string
	if err := row.Scan(&c.ID, &c.Name, &c.SecretHash, &oldHash, &oldUntil, &redirects, &logouts, &c.AfterSignupURI, &c.Dev, &c.Disabled, &created); err != nil {
		return OAuthClient{}, err
	}
	c.OldSecretHash = oldHash.String
	if oldUntil.Valid {
		c.OldSecretUntil = parseTS(oldUntil.String)
	}
	c.CreatedAt = parseTS(created)
	if err := json.Unmarshal([]byte(redirects), &c.RedirectURIs); err != nil {
		return OAuthClient{}, fmt.Errorf("client %s: its redirect addresses are not readable: %w", c.ID, err)
	}
	if err := json.Unmarshal([]byte(logouts), &c.LogoutURIs); err != nil {
		return OAuthClient{}, fmt.Errorf("client %s: its sign-out addresses are not readable: %w", c.ID, err)
	}
	return c, nil
}

// OAuthClient reads client id, or ErrNotFound.
func (s *Store) OAuthClient(id string) (OAuthClient, error) {
	c, err := scanClient(s.db.QueryRow(`SELECT `+clientColumns+` FROM oauth_clients WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return OAuthClient{}, ErrNotFound
	}
	return c, err
}

// ListOAuthClients is every registered client, by id.
func (s *Store) ListOAuthClients() ([]OAuthClient, error) {
	rows, err := s.db.Query(`SELECT ` + clientColumns + ` FROM oauth_clients ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OAuthClient
	for rows.Next() {
		c, err := scanClient(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// origin is the scheme://host of one of the client's addresses, for
// cspWith; "" when u is not an absolute address.
func (o OAuthClient) origin(u string) string {
	p, err := url.Parse(u)
	if err != nil || p.Scheme == "" || p.Host == "" {
		return ""
	}
	return p.Scheme + "://" + p.Host
}

// redirectAllowed reports whether u is byte for byte one of the client's
// redirect addresses.
func (o OAuthClient) redirectAllowed(u string) bool {
	return u != "" && slices.Contains(o.RedirectURIs, u)
}

// logoutAllowed reports whether u is byte for byte one of the client's
// sign-out addresses.
func (o OAuthClient) logoutAllowed(u string) bool {
	return u != "" && slices.Contains(o.LogoutURIs, u)
}

// enabledClient is client id when it may be used now: it exists, is not
// disabled, and is not a dev client unless this console accepts them. A
// store error is logged and refuses.
func (s *Server) enabledClient(id string) (OAuthClient, bool) {
	c, err := s.store.OAuthClient(id)
	if err != nil {
		if !errors.Is(err, ErrNotFound) {
			s.log.ErrorContext(context.Background(), "the sign-in clients could not be read", "err", err)
		}
		return OAuthClient{}, false
	}
	if !s.clientUsable(c) {
		return OAuthClient{}, false
	}
	return c, true
}

// clientUsable reports whether c may be used now: not disabled, and not a
// dev client unless this console accepts them.
func (s *Server) clientUsable(c OAuthClient) bool {
	return !c.Disabled && (!c.Dev || s.devClients)
}

// compareSecret compares two secret hashes in constant time.
func (s *Server) compareSecret(a, b string) bool {
	if s.onSecretCompare != nil {
		s.onSecretCompare()
	}
	return equalTokens(a, b)
}

// authenticateClient checks the HTTP Basic client credentials of a token,
// refresh or revoke request (client_secret_basic; both parts form-encoded
// first, RFC 6749 §2.3.1). It answers the enabled client, or:
//
//   - errClientAuth for an unknown client, a wrong secret, a disabled
//     client or a dev client while dev clients are off. Each is counted
//     against that client and the source address (every id that names no
//     client against one shared count per address), and audited. A
//     request with no credentials at all is refused but not counted.
//   - errClientLocked (which is also errClientAuth) for a wrong secret
//     while that client and address are locked out: for 15 minutes after
//     the 20th failure within 15 minutes. It is not counted or audited
//     again. The secret is still checked, and the right one gets in
//     without clearing the lock (ruling I2: hosted Hatch may share its
//     outgoing address with other apps, and a 32-byte secret cannot be
//     guessed, so the lock limits noise, not guessing).
//   - any other error when the store cannot be read. That is the console's
//     fault, not a guess, so it is never counted (the caller answers 500).
//
// Every check that reaches the compare hashes the presented secret once and
// compares it with both the current and the old slot (a value no hash can
// match stands in for an empty one), so the time taken does not show
// whether the client exists or has an old secret.
func (s *Server) authenticateClient(r *http.Request) (OAuthClient, error) {
	now := s.now()
	rawID, rawSecret, given := r.BasicAuth()
	id, idErr := url.QueryUnescape(rawID)
	secret, secretErr := url.QueryUnescape(rawSecret)
	var c OAuthClient
	found := false
	if given && idErr == nil && slugRE.MatchString(id) {
		var err error
		c, err = s.store.OAuthClient(id)
		switch {
		case err == nil:
			found = true
		case !errors.Is(err, ErrNotFound):
			return OAuthClient{}, fmt.Errorf("the sign-in clients could not be read: %w", err)
		}
	}
	// The lockout counts per registered client and address; every id that
	// names no client shares one count per address, so making up ids buys
	// no extra guesses.
	ip := clientIP(r, s.proxyHops)
	key := "\x00" + ip
	if found {
		key = c.ID + key
	}
	locked := given && s.clientFails.locked(key, now)
	presented := hashToken(secret)
	current, old := noSecretHash, noSecretHash
	if found {
		current = c.SecretHash
		if c.OldSecretHash != "" && now.Before(c.OldSecretUntil) {
			old = c.OldSecretHash
		}
	}
	matchCurrent := s.compareSecret(presented, current)
	matchOld := s.compareSecret(presented, old)
	if found && secretErr == nil && (matchCurrent || matchOld) && !c.Disabled && (!c.Dev || s.devClients) {
		return c, nil
	}
	if !given {
		return OAuthClient{}, errClientAuth
	}
	shown := "an unknown client"
	if found {
		shown = "client " + c.ID
	}
	if locked {
		return OAuthClient{}, errClientLocked
	}
	s.auditClientFailure(r.Context(), "oauth_client_auth_failed", shown)
	if s.clientFails.fail(key, now) {
		s.auditClientFailure(r.Context(), "oauth_client_locked_out", shown+" locked out from "+ip)
		s.log.ErrorContext(r.Context(), fmt.Sprintf("a sign-in client is locked out from one address for 15 minutes after %d wrong client secrets", clientFailLimit),
			"client", shown, "address", ip)
	}
	return OAuthClient{}, errClientAuth
}
