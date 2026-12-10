package oidc

import (
	"strings"
	"testing"
)

// RFC 7636 appendix B.
const (
	rfcVerifier  = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	rfcChallenge = "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"
)

func TestPKCERFCVector(t *testing.T) {
	if !ValidVerifier(rfcVerifier) || !ValidChallenge(rfcChallenge) {
		t.Fatal("the RFC 7636 values are not accepted as well formed")
	}
	if !VerifyPKCE(rfcVerifier, rfcChallenge) {
		t.Fatal("the RFC 7636 appendix B verifier does not match its challenge")
	}
}

func TestPKCEOneCharacterChangeFails(t *testing.T) {
	v := []byte(rfcVerifier)
	v[10] ^= 1
	if VerifyPKCE(string(v), rfcChallenge) {
		t.Error("a changed verifier matched")
	}
	c := []byte(rfcChallenge)
	c[0] = 'F'
	if VerifyPKCE(rfcVerifier, string(c)) {
		t.Error("a changed challenge matched")
	}
}

func TestPKCEPlainFails(t *testing.T) {
	// plain: the challenge is the verifier itself.
	if VerifyPKCE(rfcVerifier, rfcVerifier) {
		t.Error("a plain-style challenge (equal to the verifier) matched")
	}
}

func TestPKCELengths(t *testing.T) {
	for _, n := range []int{0, 42, 129} {
		if ValidVerifier(strings.Repeat("a", n)) {
			t.Errorf("a verifier of %d characters is accepted", n)
		}
		if VerifyPKCE(strings.Repeat("a", n), rfcChallenge) {
			t.Errorf("a verifier of %d characters matched", n)
		}
	}
	for _, n := range []int{43, 128} {
		if !ValidVerifier(strings.Repeat("a", n)) {
			t.Errorf("a verifier of %d characters is refused", n)
		}
	}
	if !ValidVerifier("az-AZ_09.~" + strings.Repeat("x", 33)) {
		t.Error("the unreserved characters are refused in a verifier")
	}
	for _, bad := range []string{"+", "/", "=", " ", "%"} {
		if ValidVerifier(bad + strings.Repeat("a", 42)) {
			t.Errorf("a verifier with %q is accepted", bad)
		}
	}
	for _, c := range []string{"", strings.Repeat("A", 42), strings.Repeat("A", 44), strings.Repeat("A", 42) + "=", strings.Repeat("A", 42) + "+", strings.Repeat("A", 42) + "."} {
		if ValidChallenge(c) {
			t.Errorf("challenge %q is accepted", c)
		}
	}
	if VerifyPKCE(rfcVerifier, "") {
		t.Error("an empty challenge matched")
	}
}
