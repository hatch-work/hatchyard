package oidc

import (
	"encoding/json"
	"errors"
	"net/url"
)

// discovery is the provider's metadata (OpenID Connect Discovery 1.0). The
// fields are in the order they are written. It advertises only what the
// provider does.
type discovery struct {
	Issuer                            string   `json:"issuer"`
	AuthorizationEndpoint             string   `json:"authorization_endpoint"`
	TokenEndpoint                     string   `json:"token_endpoint"`
	UserinfoEndpoint                  string   `json:"userinfo_endpoint"`
	JWKSURI                           string   `json:"jwks_uri"`
	RevocationEndpoint                string   `json:"revocation_endpoint"`
	EndSessionEndpoint                string   `json:"end_session_endpoint"`
	ResponseTypes                     []string `json:"response_types_supported"`
	ResponseModes                     []string `json:"response_modes_supported"`
	GrantTypes                        []string `json:"grant_types_supported"`
	CodeChallengeMethods              []string `json:"code_challenge_methods_supported"`
	TokenAuthMethods                  []string `json:"token_endpoint_auth_methods_supported"`
	RevocationAuthMethods             []string `json:"revocation_endpoint_auth_methods_supported"`
	IDTokenAlgs                       []string `json:"id_token_signing_alg_values_supported"`
	SubjectTypes                      []string `json:"subject_types_supported"`
	Scopes                            []string `json:"scopes_supported"`
	Prompts                           []string `json:"prompt_values_supported"`
	AuthorizationResponseISSParameter bool     `json:"authorization_response_iss_parameter_supported"`
	Claims                            []string `json:"claims_supported"`
}

// DiscoveryDoc is the document served at /.well-known/openid-configuration
// for issuer, which must be exactly the console's public address: https,
// with no trailing slash, query or fragment. Every endpoint is under it.
func DiscoveryDoc(issuer string) ([]byte, error) {
	u, err := url.Parse(issuer)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		u.ForceQuery || (len(issuer) > 0 && issuer[len(issuer)-1] == '/') {
		return nil, errors.New("oidc: the issuer must be the console's https address with no trailing slash, query or fragment")
	}
	return json.Marshal(discovery{
		Issuer:                            issuer,
		AuthorizationEndpoint:             issuer + "/oauth/authorize",
		TokenEndpoint:                     issuer + "/api/oauth/token",
		UserinfoEndpoint:                  issuer + "/api/oauth/userinfo",
		JWKSURI:                           issuer + "/api/oauth/jwks",
		RevocationEndpoint:                issuer + "/api/oauth/revoke",
		EndSessionEndpoint:                issuer + "/oauth/logout",
		ResponseTypes:                     []string{"code"},
		ResponseModes:                     []string{"query"},
		GrantTypes:                        []string{"authorization_code", "refresh_token", "urn:ietf:params:oauth:grant-type:token-exchange"},
		CodeChallengeMethods:              []string{"S256"},
		TokenAuthMethods:                  []string{"client_secret_basic"},
		RevocationAuthMethods:             []string{"client_secret_basic"},
		IDTokenAlgs:                       []string{"ES256"},
		SubjectTypes:                      []string{"public"},
		Scopes:                            []string{"openid", "email", "profile", "hatchyard:team", "hatchyard:needs", "hatchyard:app"},
		Prompts:                           []string{"none", "login"},
		AuthorizationResponseISSParameter: true,
		Claims: []string{"sub", "iss", "aud", "exp", "iat", "auth_time", "nonce", "azp",
			"email", "email_verified", "name", "team_id", "team_name", "team_short_name", "role", "site_admin",
			"groups", "hatchyard_app_role", "immich_role"},
	})
}
