package console

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/hatch-work/hatchyard/internal/oidckeys"
)

// The keys gateway access tokens are signed with: a second oidckeys set,
// kept in oauth_at_keys and sealed with the master key like the ID-token
// keys. Every kid starts "at-" and every token has typ at+jwt, so a gateway
// (which trusts only kids with that prefix) never takes an ID token, and an
// app checking ID tokens never takes an access token. The set is published
// at gatewayJWKSPath, the jwks_uri of every gateway's trusted issuer
// policy. It rotates, reloads and is retired with the ID-token keys
// (oauth_keys.go), under the same keyOps lock.

const (
	// atKIDPrefix starts every access-token key's kid.
	atKIDPrefix = "at-"
	// atTyp is every access token's typ header.
	atTyp = "at+jwt"
	// gatewayJWKSPath publishes the access-token keys.
	gatewayJWKSPath = "/api/oauth/gateway-jwks"
	// atKeyTable is where the access-token keys live.
	atKeyTable = "oauth_at_keys"
)

func atKeyOptions(now func() time.Time) oidckeys.Options {
	return oidckeys.Options{Now: now, KIDPrefix: atKIDPrefix, Typ: atTyp, ReplaceUnopenable: true}
}

// loadGatewayKeys opens the access-token keys at start, making the first
// one on a new console. loadSigningKeys logs their warnings with its own.
func (s *Server) loadGatewayKeys(ctx context.Context) error {
	keys, err := oidckeys.New(ctx, keyTable{st: s.store, table: atKeyTable}, keySealer{s: s.sealer}, atKeyOptions(s.now))
	if err != nil {
		return fmt.Errorf("the gateway token keys could not be loaded: %w", err)
	}
	s.atKeys = keys
	return nil
}

// rotateGatewayKeys is the access-token half of the hourly key sweep. The
// caller holds keyOps.
func (s *Server) rotateGatewayKeys(ctx context.Context) error {
	_, err := s.atKeys.RotateIfDue(ctx)
	if errors.Is(err, oidckeys.ErrStaleUpdate) {
		if err = s.atKeys.Reload(ctx); err == nil {
			_, err = s.atKeys.RotateIfDue(ctx)
		}
	}
	if err != nil {
		return fmt.Errorf("the gateway token keys could not be rotated: %w", err)
	}
	if err := s.atKeys.Prune(ctx); err != nil {
		return fmt.Errorf("old gateway token keys could not be pruned: %w", err)
	}
	return nil
}

// retireGatewayKeysNow is rotate --now for the access-token keys: a new key
// signs at once and every old one leaves the key set.
func retireGatewayKeysNow(ctx context.Context, st *Store, sealer *Sealer, now func() time.Time) error {
	keys, err := oidckeys.New(ctx, keyTable{st: st, table: atKeyTable}, keySealer{s: sealer}, atKeyOptions(now))
	if err != nil {
		return fmt.Errorf("the gateway token keys could not be loaded: %w", err)
	}
	return keys.RetireNow(ctx)
}

// gatewayJWKS serves the access-token keys (GET /api/oauth/gateway-jwks).
func (s *Server) gatewayJWKS(w http.ResponseWriter, r *http.Request) {
	// Gateways fetch it again at most once a minute on an unknown kid, so
	// a short cache keeps a new key reachable soon after it is made.
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Cache-Control", "public, max-age=300")
	w.Write(s.atKeys.JWKS())
}
