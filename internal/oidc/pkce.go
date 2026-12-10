package oidc

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
)

// PKCE (RFC 7636), S256 only: the client sends base64url(SHA-256(verifier))
// as the code_challenge when it starts a sign-in, and the verifier itself
// when it exchanges the code. "plain" is never accepted.

// ValidChallenge reports whether c is a well-formed S256 code challenge:
// exactly 43 base64url characters (a SHA-256 digest, unpadded).
func ValidChallenge(c string) bool {
	if len(c) != 43 {
		return false
	}
	for i := 0; i < len(c); i++ {
		if !isBase64URL(c[i]) {
			return false
		}
	}
	return true
}

// ValidVerifier reports whether v is a well-formed code verifier: 43 to 128
// of the unreserved characters [A-Za-z0-9._~-].
func ValidVerifier(v string) bool {
	if len(v) < 43 || len(v) > 128 {
		return false
	}
	for i := 0; i < len(v); i++ {
		if c := v[i]; !isBase64URL(c) && c != '.' && c != '~' {
			return false
		}
	}
	return true
}

// VerifyPKCE reports whether verifier is well formed and
// base64url(SHA-256(verifier)) equals challenge, compared in constant time.
func VerifyPKCE(verifier, challenge string) bool {
	if !ValidVerifier(verifier) || !ValidChallenge(challenge) {
		return false
	}
	sum := sha256.Sum256([]byte(verifier))
	got := base64.RawURLEncoding.EncodeToString(sum[:])
	return subtle.ConstantTimeCompare([]byte(got), []byte(challenge)) == 1
}

func isBase64URL(c byte) bool {
	return 'A' <= c && c <= 'Z' || 'a' <= c && c <= 'z' || '0' <= c && c <= '9' || c == '-' || c == '_'
}
