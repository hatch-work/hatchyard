package oidc

import (
	"encoding/json"
	"errors"

	jose "github.com/go-jose/go-jose/v4"
)

// UserClaims are the claims about the person, in the ID token and from
// userinfo. Subject is set only in a userinfo answer; in an ID token sub is
// IDClaims.Subject.
type UserClaims struct {
	Subject       string `json:"sub,omitempty"`
	Email         string `json:"email,omitempty"`
	EmailVerified *bool  `json:"email_verified,omitempty"`
	Name          string `json:"name,omitempty"`
	TeamID        string `json:"team_id,omitempty"`
	TeamName      string `json:"team_name,omitempty"`
	TeamShortName string `json:"team_short_name,omitempty"`
	Role          string `json:"role,omitempty"`
	SiteAdmin     *bool  `json:"site_admin,omitempty"`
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
