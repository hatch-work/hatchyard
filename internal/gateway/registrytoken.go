package gateway

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"slices"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"github.com/hatch-work/hatchyard/internal/registryauth"
)

// The in-cluster registry's tokens (see internal/registryauth). The signing
// seed is reserved: the gateway makes it, signs with it and derives the
// registry's certificate from it, and no route returns or replaces it
// (GET, PUT and DELETE on /api/secrets/registry/token-seed are refused).
// The pull password is an ordinary bundle secret.

// realmPerMinute is how many token requests one source address may make.
const realmPerMinute = 60

var subjectRe = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{0,62}$`)

// registrySecret reads one of the registry bundle's secrets.
func (g *Gateway) registrySecret(ctx context.Context, name string) ([]byte, error) {
	if g.secrets == nil {
		return nil, errors.New("secrets are not enabled")
	}
	return g.secrets.Get(ctx, registryauth.Bundle, name)
}

// seedMu makes the seed exactly once when two first requests race.
var seedMu sync.Mutex

// registrySeed returns the signing seed, making and storing it the first
// time.
func (g *Gateway) registrySeed(ctx context.Context) (string, error) {
	if g.secrets == nil {
		return "", errors.New("secrets are not enabled")
	}
	seedMu.Lock()
	defer seedMu.Unlock()
	v, err := g.secrets.Get(ctx, registryauth.Bundle, registryauth.SeedSecret)
	if err == nil {
		return string(v), nil
	}
	if !errors.Is(err, ErrSecretNotFound) {
		return "", err
	}
	seed, err := registryauth.NewSeed()
	if err != nil {
		return "", err
	}
	if err := g.secrets.Put(ctx, registryauth.Bundle, registryauth.SeedSecret, []byte(seed)); err != nil {
		return "", err
	}
	return seed, nil
}

// apiReservedSecret refuses every operator route to the seed.
func (g *Gateway) apiReservedSecret(w http.ResponseWriter, r *http.Request) {
	key, _ := keyFrom(r.Context())
	_ = g.Record(r.Context(), Call{KeyName: key.Name, Tool: "secrets", Status: StatusRefused, Error: "the registry token seed is reserved"})
	writeError(w, http.StatusForbidden, "the registry token seed is used inside the gateway only")
}

// apiRegistryCert returns the certificate the registry trusts, making the
// seed when there is none yet. The bundle's template reads it.
func (g *Gateway) apiRegistryCert(w http.ResponseWriter, r *http.Request) {
	seed, err := g.registrySeed(r.Context())
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "this gateway has no secret store")
		return
	}
	cert, err := registryauth.CertPEM(seed)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not make the registry certificate")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"cert": cert})
}

// realmLimiter is one rate limiter per source address.
type realmLimiter struct {
	mu   sync.Mutex
	seen map[string]*rate.Limiter
	at   time.Time
}

func (l *realmLimiter) allow(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	// Forget everyone once an hour, so the map stays small.
	if l.seen == nil || time.Since(l.at) > time.Hour {
		l.seen, l.at = map[string]*rate.Limiter{}, time.Now()
	}
	lim := l.seen[host]
	if lim == nil {
		lim = rate.NewLimiter(rate.Every(time.Minute/realmPerMinute), realmPerMinute)
		l.seen[host] = lim
	}
	return lim.Allow()
}

// registryTokenHandler is the registry's realm: the node's pull user signs
// in here and gets pull-only tokens, at most realmPerMinute requests a
// minute from one address.
func (g *Gateway) registryTokenHandler() http.Handler {
	h := &registryauth.Handler{
		Secret: func(ctx context.Context, name string) ([]byte, error) {
			if name == registryauth.SeedSecret {
				s, err := g.registrySeed(ctx)
				return []byte(s), err
			}
			return g.registrySecret(ctx, name)
		},
		Refused: func(r *http.Request, why string) { g.recordAnon(r, StatusRefused, "registry token: "+why) },
	}
	lim := &realmLimiter{}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !lim.allow(r) {
			g.recordAnon(r, StatusRateLimited, "registry token: too many requests")
			http.Error(w, "too many token requests; wait a minute", http.StatusTooManyRequests)
			return
		}
		h.ServeHTTP(w, r)
	})
}

// RegistryTokenRequest asks for a build token: actions (pull, push) on one
// repository, <team>/<app>, for at most registryauth.MaxTTL.
type RegistryTokenRequest struct {
	Repository string   `json:"repository"`
	Actions    []string `json:"actions"`
	TTLSeconds int      `json:"ttl_seconds"`
	Subject    string   `json:"subject"`
}

// RegistryToken is a minted token and when it expires.
type RegistryToken struct {
	Token   string    `json:"token"`
	Expires time.Time `json:"expires"`
}

// apiRegistryToken mints a build token. Operator only, like the rest of /api.
func (g *Gateway) apiRegistryToken(w http.ResponseWriter, r *http.Request) {
	var in RegistryTokenRequest
	if !readJSON(w, r, &in) {
		return
	}
	if !registryauth.ValidRepository(in.Repository) {
		writeError(w, http.StatusBadRequest, "repository must be <team>/<app> in lowercase")
		return
	}
	if len(in.Actions) == 0 {
		writeError(w, http.StatusBadRequest, "name the actions: pull, push")
		return
	}
	for _, a := range in.Actions {
		if a != "pull" && a != "push" {
			writeError(w, http.StatusBadRequest, "a registry token may grant pull and push only")
			return
		}
	}
	ttl := time.Duration(in.TTLSeconds) * time.Second
	if ttl <= 0 || ttl > registryauth.MaxTTL {
		writeError(w, http.StatusBadRequest, "ttl_seconds must be 1 to 7200")
		return
	}
	subject := in.Subject
	if subject == "" {
		subject = "build"
	}
	if !subjectRe.MatchString(subject) {
		writeError(w, http.StatusBadRequest, "subject must be lowercase letters, digits, '.' and '-'")
		return
	}
	seed, err := g.registrySeed(r.Context())
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "this gateway has no secret store")
		return
	}
	now := time.Now()
	acts := slices.Compact(slices.Sorted(slices.Values(in.Actions)))
	tok, err := registryauth.Issue(seed, subject, []registryauth.Access{{Type: "repository", Name: in.Repository, Actions: acts}}, ttl, now)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	key, _ := keyFrom(r.Context())
	_ = g.Record(r.Context(), Call{KeyName: key.Name, Tool: "registry.token", Status: StatusOK,
		ArgsSummary: fmt.Sprintf(`{"repository":%q,"actions":%q,"ttl_seconds":%d}`, in.Repository, acts, in.TTLSeconds)})
	writeJSON(w, http.StatusOK, RegistryToken{Token: tok, Expires: now.Add(ttl).UTC()})
}

// RegistryPushGrant is what the CI pipeline holds to get build tokens. It
// gives no tools and no other route: only POST /api/registry/build-tokens.
const RegistryPushGrant = "registry:push"

// buildTokenMaxTTL is the longest a CI build token lives: a build's deadline
// is 45 minutes.
const buildTokenMaxTTL = time.Hour

// apiBuildToken is POST /api/registry/build-tokens: a pipeline holding the
// registry:push grant gets a token for one repository (the build's own image),
// pull and push or pull only, for at most buildTokenMaxTTL. The subject is
// always "ci": the key cannot ask for another, a longer life or any other
// action, and it is not an operator key, so no other route opens to it.
func (g *Gateway) apiBuildToken(w http.ResponseWriter, r *http.Request) {
	key, _ := keyFrom(r.Context())
	if !g.hasGrant(key, RegistryPushGrant) {
		_ = g.Record(r.Context(), Call{KeyName: key.Name, Tool: "registry.build_token", Status: StatusRefused, Error: "no registry:push grant"})
		writeError(w, http.StatusForbidden, "this key may not ask for build tokens")
		return
	}
	var in RegistryTokenRequest
	if !readJSON(w, r, &in) {
		return
	}
	if !registryauth.ValidRepository(in.Repository) {
		writeError(w, http.StatusBadRequest, "repository must be <team>/<app> in lowercase")
		return
	}
	acts := slices.Compact(slices.Sorted(slices.Values(in.Actions)))
	if !slices.Equal(acts, []string{"pull"}) && !slices.Equal(acts, []string{"pull", "push"}) {
		writeError(w, http.StatusBadRequest, "a build token grants pull, or pull and push")
		return
	}
	ttl := time.Duration(in.TTLSeconds) * time.Second
	if ttl <= 0 || ttl > buildTokenMaxTTL {
		writeError(w, http.StatusBadRequest, "ttl_seconds must be 1 to 3600")
		return
	}
	seed, err := g.registrySeed(r.Context())
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "this gateway has no secret store")
		return
	}
	now := time.Now()
	tok, err := registryauth.Issue(seed, "ci", []registryauth.Access{{Type: "repository", Name: in.Repository, Actions: acts}}, ttl, now)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	_ = g.Record(r.Context(), Call{KeyName: key.Name, Tool: "registry.build_token", Status: StatusOK,
		ArgsSummary: fmt.Sprintf(`{"repository":%q,"actions":%q,"ttl_seconds":%d}`, in.Repository, acts, in.TTLSeconds)})
	writeJSON(w, http.StatusOK, RegistryToken{Token: tok, Expires: now.Add(ttl).UTC()})
}
