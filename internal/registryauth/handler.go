package registryauth

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"time"
)

// Handler is the token endpoint the registry names as its realm. Only the
// pull user may sign in, with HTTP basic auth, and it gets pull on the
// repositories it asks for: never push, never delete. Build tokens are not
// issued here; the operator API mints them.
type Handler struct {
	// Secret reads one of the registry bundle's secrets (SeedSecret,
	// PullPasswordSecret) from the gateway's store.
	Secret func(ctx context.Context, name string) ([]byte, error)
	// Refused is told about each refused request, for the audit log.
	Refused func(r *http.Request, why string)
	// Now is the clock; nil is time.Now.
	Now func() time.Time
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "use GET", http.StatusMethodNotAllowed)
		return
	}
	refuse := func(status int, why string) {
		if h.Refused != nil {
			h.Refused(r, why)
		}
		if status == http.StatusUnauthorized {
			w.Header().Set("WWW-Authenticate", `Basic realm="hatchyard registry"`)
		}
		http.Error(w, why, status)
	}
	q := r.URL.Query()
	if q.Get("service") != Service {
		refuse(http.StatusBadRequest, "unknown service")
		return
	}
	user, pass, ok := r.BasicAuth()
	if !ok || user != PullUser {
		refuse(http.StatusUnauthorized, "sign in as the registry's pull user")
		return
	}
	want, err := h.Secret(r.Context(), PullPasswordSecret)
	if err != nil || len(want) == 0 {
		refuse(http.StatusServiceUnavailable, "the registry is not set up")
		return
	}
	if subtle.ConstantTimeCompare([]byte(pass), want) != 1 {
		refuse(http.StatusUnauthorized, "wrong password for the pull user")
		return
	}
	seed, err := h.Secret(r.Context(), SeedSecret)
	if err != nil {
		refuse(http.StatusServiceUnavailable, "the registry is not set up")
		return
	}
	now := time.Now()
	if h.Now != nil {
		now = h.Now()
	}
	tok, err := Issue(string(seed), PullUser, PullScopes(q["scope"]), NodeTTL, now)
	if err != nil {
		refuse(http.StatusServiceUnavailable, "could not issue a token")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(map[string]any{
		"token": tok, "access_token": tok,
		"expires_in": int(NodeTTL.Seconds()), "issued_at": now.UTC().Format(time.RFC3339),
	})
}
