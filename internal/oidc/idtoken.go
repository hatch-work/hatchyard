package oidc

import (
	"encoding/json"
	"errors"

	jose "github.com/go-jose/go-jose/v4"
)

// UserClaims are the claims about the person, in the ID token and from
// userinfo. Subject is set only in a userinfo answer; in an ID token sub is
// IDClaims.Subject. Team is set exactly when the hatchyard:team scope was
// granted; without that scope its keys are absent. App is set exactly when
// an app's own sign-in client was granted the hatchyard:app scope.
type UserClaims struct {
	Subject       string `json:"sub,omitempty"`
	Email         string `json:"email,omitempty"`
	EmailVerified *bool  `json:"email_verified,omitempty"`
	Name          string `json:"name,omitempty"`
	*TeamClaims
	*AppClaims
}

// AppClaims are the hatchyard:app scope's claims: the person's role on the
// app, admin, developer or reader, as a one-item groups list and as a
// plain value, and immich_role, admin for an admin and user for anyone
// else, for apps that take a fixed claim name and values.
type AppClaims struct {
	Groups     []string `json:"groups"`
	AppRole    string   `json:"hatchyard_app_role"`
	ImmichRole string   `json:"immich_role"`
}

// NewAppClaims are the hatchyard:app claims for role.
func NewAppClaims(role string) *AppClaims {
	immich := "user"
	if role == "admin" {
		immich = "admin"
	}
	return &AppClaims{Groups: []string{role}, AppRole: role, ImmichRole: immich}
}

// TeamClaims are the hatchyard:team scope's claims. Every key is always
// written: an account with no team gets an explicit null for team_id,
// team_name, team_short_name and role (never an omitted key, which a client
// could read as "unchanged"), and site_admin is always true or false.
type TeamClaims struct {
	TeamID        *string `json:"team_id"`
	TeamName      *string `json:"team_name"`
	TeamShortName *string `json:"team_short_name"`
	Role          *string `json:"role"`
	SiteAdmin     bool    `json:"site_admin"`
}

// IDClaims are an ID token's claims. Times are Unix seconds.
type IDClaims struct {
	Issuer          string `json:"iss"`
	Subject         string `json:"sub"`
	Audience        string `json:"aud"`
	AuthorizedParty string `json:"azp"`
	Expiry          int64  `json:"exp"`
	IssuedAt        int64  `json:"iat"`
	AuthTime        int64  `json:"auth_time"`
	Nonce           string `json:"nonce,omitempty"`
	UserClaims
}

// ErrInvalidToken is a token that is not an ES256 JWS signed by a key in the
// key set. It never says more, and never carries the token.
var ErrInvalidToken = errors.New("oidc: the ID token is not valid")

// VerifyIDToken checks raw's signature against the key named by its kid in
// jwks (a JSON Web Key Set) and returns its claims. Only ES256 is accepted.
// It checks the signature and kid only: the caller checks iss, aud, exp and
// the rest.
func VerifyIDToken(raw string, jwks []byte) (IDClaims, error) {
	var set jose.JSONWebKeySet
	if err := json.Unmarshal(jwks, &set); err != nil {
		return IDClaims{}, errors.New("oidc: the key set is not valid JSON")
	}
	obj, err := jose.ParseSignedCompact(raw, []jose.SignatureAlgorithm{jose.ES256})
	if err != nil || len(obj.Signatures) != 1 {
		return IDClaims{}, ErrInvalidToken
	}
	kid := obj.Signatures[0].Header.KeyID
	if kid == "" {
		return IDClaims{}, ErrInvalidToken
	}
	keys := set.Key(kid)
	if len(keys) != 1 || !keys[0].IsPublic() || (keys[0].Algorithm != "" && keys[0].Algorithm != string(jose.ES256)) {
		return IDClaims{}, ErrInvalidToken
	}
	payload, err := obj.Verify(keys[0])
	if err != nil {
		return IDClaims{}, ErrInvalidToken
	}
	var c IDClaims
	if err := json.Unmarshal(payload, &c); err != nil {
		return IDClaims{}, ErrInvalidToken
	}
	return c, nil
}
