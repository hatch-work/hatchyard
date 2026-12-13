package oidc

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestDiscoveryAdvertisesOnlyWhatWeDo(t *testing.T) {
	b, err := DiscoveryDoc("https://console.example.com")
	if err != nil {
		t.Fatal(err)
	}
	var d map[string]any
	if err := json.Unmarshal(b, &d); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"issuer":                                         "https://console.example.com",
		"authorization_endpoint":                         "https://console.example.com/oauth/authorize",
		"token_endpoint":                                 "https://console.example.com/api/oauth/token",
		"userinfo_endpoint":                              "https://console.example.com/api/oauth/userinfo",
		"jwks_uri":                                       "https://console.example.com/api/oauth/jwks",
		"revocation_endpoint":                            "https://console.example.com/api/oauth/revoke",
		"end_session_endpoint":                           "https://console.example.com/oauth/logout",
		"response_types_supported":                       []any{"code"},
		"response_modes_supported":                       []any{"query"},
		"grant_types_supported":                          []any{"authorization_code", "refresh_token", "urn:ietf:params:oauth:grant-type:token-exchange"},
		"code_challenge_methods_supported":               []any{"S256"},
		"token_endpoint_auth_methods_supported":          []any{"client_secret_basic"},
		"revocation_endpoint_auth_methods_supported":     []any{"client_secret_basic"},
		"id_token_signing_alg_values_supported":          []any{"ES256"},
		"subject_types_supported":                        []any{"public"},
		"scopes_supported":                               []any{"openid", "email", "profile", "hatchyard:team", "hatchyard:needs", "hatchyard:app"},
		"prompt_values_supported":                        []any{"none", "login"},
		"authorization_response_iss_parameter_supported": true,
		"claims_supported":                               []any{"sub", "iss", "aud", "exp", "iat", "auth_time", "nonce", "azp", "email", "email_verified", "name", "team_id", "team_name", "team_short_name", "role", "site_admin", "groups", "hatchyard_app_role", "immich_role"},
	}
	if !reflect.DeepEqual(d, want) {
		t.Fatalf("discovery:\n got %v\nwant %v", d, want)
	}
	// The fields come in a fixed order, issuer first.
	if !strings.HasPrefix(string(b), `{"issuer":"https://console.example.com",`) {
		t.Fatalf("discovery does not start with the issuer: %s", b)
	}
}

func TestDiscoveryIssuerIsExactlyThePublicURL(t *testing.T) {
	for _, bad := range []string{"", "http://console.example.com", "https://console.example.com/", "https://console.example.com?x=1", "https://console.example.com#f", "console.example.com"} {
		if _, err := DiscoveryDoc(bad); err == nil {
			t.Errorf("DiscoveryDoc(%q) accepted", bad)
		}
	}
	b, err := DiscoveryDoc("https://example.com/console")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"jwks_uri":"https://example.com/console/api/oauth/jwks"`) {
		t.Fatalf("a path issuer: %s", b)
	}
}
