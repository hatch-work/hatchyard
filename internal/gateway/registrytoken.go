package gateway

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/hatch-work/hatchyard/internal/registryauth"
)

// The in-cluster registry's tokens (see internal/registryauth). The signing
// seed and the pull password are the registry bundle's secrets in this
// store; neither leaves the gateway through these routes.

// registrySecret reads one of the registry bundle's secrets.
func (g *Gateway) registrySecret(ctx context.Context, name string) ([]byte, error) {
	if g.secrets == nil {
		return nil, errors.New("secrets are not enabled")
	}
	return g.secrets.Get(ctx, registryauth.Bundle, name)
}

// registryTokenHandler is the registry's realm: the node's pull user signs
// in here and gets pull-only tokens.
func (g *Gateway) registryTokenHandler() http.Handler {
	return &registryauth.Handler{
		Secret:  g.registrySecret,
		Refused: func(r *http.Request, why string) { g.recordAnon(r, StatusRefused, "registry token: "+why) },
	}
}

// RegistryTokenRequest asks for a build token: actions (pull, push) on one
// repository for at most registryauth.MaxTTL.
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
	seed, err := g.registrySecret(r.Context(), registryauth.SeedSecret)
	if err != nil {
		writeError(w, http.StatusConflict, "the registry is not installed; run hatchyard add registry")
		return
	}
	subject := in.Subject
	if subject == "" {
		subject = "build"
	}
	now := time.Now()
	acts := slices.Compact(slices.Sorted(slices.Values(in.Actions)))
	tok, err := registryauth.Issue(string(seed), subject, []registryauth.Access{{Type: "repository", Name: in.Repository, Actions: acts}}, ttl, now)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	key, _ := keyFrom(r.Context())
	_ = g.Record(r.Context(), Call{KeyName: key.Name, Tool: "registry.token", Status: StatusOK, Error: in.Repository})
	writeJSON(w, http.StatusOK, RegistryToken{Token: tok, Expires: now.Add(ttl).UTC()})
}
