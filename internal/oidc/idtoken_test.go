package oidc

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	jose "github.com/go-jose/go-jose/v4"
)

// testKey is a fresh P-256 key, its kid (RFC 7638 thumbprint) and a JWKS
// holding its public half.
func testKey(t *testing.T) (*ecdsa.PrivateKey, string, []byte) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pub := jose.JSONWebKey{Key: &priv.PublicKey, Algorithm: string(jose.ES256), Use: "sig"}
	tp, err := pub.Thumbprint(crypto.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	pub.KeyID = base64.RawURLEncoding.EncodeToString(tp)
	set, err := json.Marshal(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{pub}})
	if err != nil {
		t.Fatal(err)
	}
	return priv, pub.KeyID, set
}

// sign makes a compact JWS the way oidckeys.Keys.Sign does.
func sign(t *testing.T, priv *ecdsa.PrivateKey, kid string, claims any) string {
	t.Helper()
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: jose.JSONWebKey{Key: priv, KeyID: kid}}, (&jose.SignerOptions{}).WithType("JWT"))
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	obj, err := signer.Sign(payload)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := obj.CompactSerialize()
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func sampleClaims() IDClaims {
	yes := true
	str := func(s string) *string { return &s }
	return IDClaims{
		Issuer: "https://console.example.com", Subject: "42", Audience: "hatch", AuthorizedParty: "hatch",
		Expiry: 1800000300, IssuedAt: 1800000000, AuthTime: 1799999000, Nonce: "n-0S6_WzA2Mj",
		UserClaims: UserClaims{Email: "person@example.com", EmailVerified: &yes, Name: "Person",
			TeamClaims: &TeamClaims{TeamID: str("7"), TeamName: str("Example team"), TeamShortName: str("example"), Role: str("admin")}},
	}
}

func TestIDTokenVerifiesAgainstJWKS(t *testing.T) {
	priv, kid, set := testKey(t)
	c := sampleClaims()
	tok := sign(t, priv, kid, c)
	got, err := VerifyIDToken(tok, set)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, c) {
		t.Fatalf("claims:\n got %+v\nwant %+v", got, c)
	}
	obj, err := jose.ParseSignedCompact(tok, []jose.SignatureAlgorithm{jose.ES256})
	if err != nil {
		t.Fatal(err)
	}
	h := obj.Signatures[0].Header
	if h.Algorithm != "ES256" || h.KeyID != kid {
		t.Fatalf("header: alg %q kid %q", h.Algorithm, h.KeyID)
	}
	// The ID token's claim names are the ones OpenID Connect defines; the
	// userinfo-only sub inside UserClaims does not show up twice.
	payload := obj.UnsafePayloadWithoutVerification()
	var raw map[string]any
	if err := json.Unmarshal(payload, &raw); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"iss", "sub", "aud", "azp", "exp", "iat", "auth_time", "nonce", "email", "email_verified", "name", "team_id", "team_name", "team_short_name", "role", "site_admin"} {
		if _, ok := raw[k]; !ok {
			t.Errorf("claim %s missing: %s", k, payload)
		}
	}
	if raw["sub"] != "42" || strings.Count(string(payload), `"sub"`) != 1 {
		t.Errorf("sub: %s", payload)
	}
}

// Without the hatchyard:team scope the team keys are absent, and empty
// optional claims are left out.
func TestIDTokenWithoutTeamScopeHasNoTeamKeys(t *testing.T) {
	priv, kid, set := testKey(t)
	c := IDClaims{Issuer: "https://console.example.com", Subject: "1", Audience: "hatch", AuthorizedParty: "hatch", Expiry: 2, IssuedAt: 1, AuthTime: 1}
	tok := sign(t, priv, kid, c)
	obj, _ := jose.ParseSignedCompact(tok, []jose.SignatureAlgorithm{jose.ES256})
	payload := string(obj.UnsafePayloadWithoutVerification())
	for _, k := range []string{"nonce", "email", "email_verified", "name", "team_id", "team_name", "team_short_name", "role", "site_admin"} {
		if strings.Contains(payload, `"`+k+`"`) {
			t.Errorf("%s is in a token without its scope or value: %s", k, payload)
		}
	}
	got, err := VerifyIDToken(tok, set)
	if err != nil || got.TeamClaims != nil {
		t.Fatalf("round trip: %+v %v", got, err)
	}
}

// The contract with Hatch: under hatchyard:team a teamless account gets
// every team key with an explicit null, and site_admin false. An omitted
// key would let a removed member keep access.
func TestTeamlessAccountGetsExplicitNulls(t *testing.T) {
	priv, kid, set := testKey(t)
	c := IDClaims{Issuer: "https://console.example.com", Subject: "1", Audience: "hatch", AuthorizedParty: "hatch", Expiry: 2, IssuedAt: 1, AuthTime: 1,
		UserClaims: UserClaims{TeamClaims: &TeamClaims{}}}
	userinfo, err := json.Marshal(UserClaims{Subject: "1", TeamClaims: &TeamClaims{}})
	if err != nil {
		t.Fatal(err)
	}
	tok := sign(t, priv, kid, c)
	obj, _ := jose.ParseSignedCompact(tok, []jose.SignatureAlgorithm{jose.ES256})
	for name, b := range map[string][]byte{"ID token": obj.UnsafePayloadWithoutVerification(), "userinfo": userinfo} {
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(b, &raw); err != nil {
			t.Fatal(err)
		}
		for _, k := range []string{"team_id", "team_name", "team_short_name", "role"} {
			if v, ok := raw[k]; !ok || string(v) != "null" {
				t.Errorf("%s: %s is %q (present %v), want an explicit null: %s", name, k, v, ok, b)
			}
		}
		if v, ok := raw["site_admin"]; !ok || string(v) != "false" {
			t.Errorf("%s: site_admin is %q (present %v), want false: %s", name, v, ok, b)
		}
	}
	got, err := VerifyIDToken(tok, set)
	if err != nil || got.TeamClaims == nil || got.TeamID != nil || got.Role != nil || got.SiteAdmin {
		t.Fatalf("round trip: %+v %v", got, err)
	}
}

func TestUserClaimsSubjectOnlyWhenSet(t *testing.T) {
	b, err := json.Marshal(UserClaims{Email: "person@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != `{"email":"person@example.com"}` {
		t.Fatalf("userinfo without sub: %s", b)
	}
	b, _ = json.Marshal(UserClaims{Subject: "9"})
	if string(b) != `{"sub":"9"}` {
		t.Fatalf("userinfo with sub: %s", b)
	}
}

// handMade builds a compact token with any header and signature bytes.
func handMade(header, payload string, sig []byte) string {
	enc := base64.RawURLEncoding
	return enc.EncodeToString([]byte(header)) + "." + enc.EncodeToString([]byte(payload)) + "." + enc.EncodeToString(sig)
}

func TestIDTokenRefusesOtherAlgs(t *testing.T) {
	_, kid, set := testKey(t)
	payload := `{"iss":"https://console.example.com","sub":"1"}`
	hs, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.HS256, Key: []byte("0123456789abcdef0123456789abcdef")}, (&jose.SignerOptions{}).WithHeader("kid", kid))
	if err != nil {
		t.Fatal(err)
	}
	obj, err := hs.Sign([]byte(payload))
	if err != nil {
		t.Fatal(err)
	}
	hsTok, _ := obj.CompactSerialize()
	for name, tok := range map[string]string{
		"HS256":       hsTok,
		"none":        handMade(`{"alg":"none","kid":"`+kid+`"}`, payload, nil),
		"none, empty": strings.TrimSuffix(handMade(`{"alg":"none","kid":"`+kid+`"}`, payload, nil), "."),
		"RS256":       handMade(`{"alg":"RS256","kid":"`+kid+`"}`, payload, []byte("not a signature")),
		"garbage":     "a.b.c",
		"empty":       "",
	} {
		if _, err := VerifyIDToken(tok, set); err == nil {
			t.Errorf("%s token accepted", name)
		}
	}
}

func TestIDTokenUnknownKidRefused(t *testing.T) {
	priv, kid, set := testKey(t)
	other, otherKid, _ := testKey(t)
	c := sampleClaims()
	if _, err := VerifyIDToken(sign(t, other, otherKid, c), set); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("another key's token: %v", err)
	}
	// The right kid with another key's signature.
	if _, err := VerifyIDToken(sign(t, other, kid, c), set); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("a forged signature under a known kid: %v", err)
	}
	// No kid at all.
	signer, _ := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: priv}, nil)
	obj, _ := signer.Sign([]byte(`{"sub":"1"}`))
	noKid, _ := obj.CompactSerialize()
	if _, err := VerifyIDToken(noKid, set); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("a token without a kid: %v", err)
	}
	// A JWKS that is not one.
	if _, err := VerifyIDToken(sign(t, priv, kid, c), []byte("{")); err == nil {
		t.Fatal("a broken JWKS verified a token")
	}
}

// The app claims: groups and hatchyard_app_role carry the role, and
// immich_role is admin only for an admin. Without them, no key at all.
func TestAppClaims(t *testing.T) {
	for role, immich := range map[string]string{"admin": "admin", "developer": "user", "reader": "user"} {
		b, err := json.Marshal(UserClaims{Email: "a@example.test", AppClaims: NewAppClaims(role)})
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(m["groups"], []any{role}) || m["hatchyard_app_role"] != role || m["immich_role"] != immich {
			t.Errorf("%s: %s", role, b)
		}
	}
	b, _ := json.Marshal(UserClaims{Email: "a@example.test"})
	for _, k := range []string{"groups", "hatchyard_app_role", "immich_role"} {
		if strings.Contains(string(b), k) {
			t.Errorf("%s without the app claims: %s", k, b)
		}
	}
}
