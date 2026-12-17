// Package registryauth issues the tokens the in-cluster registry
// (bundles/registry) accepts. The registry runs distribution's token auth:
// it trusts one self-signed Ed25519 certificate and accepts a JWT signed by
// that key whose access list grants the request.
//
// The key comes from one random seed, registry/token-seed, that the gateway
// makes and keeps sealed in its store; no route returns it. The gateway
// hands out only the certificate derived from it, which the bundle's
// template writes for the registry (the same seed always gives the same
// certificate, so a re-render changes nothing), and signs with it:
//
//   - build tokens, minted per build through the operator API: push and pull
//     on one repository, <team>/<app>, valid until the build's deadline;
//   - node tokens, from the token endpoint the registry names as its realm:
//     the node's containerd signs in there as the pull user and gets pull on
//     the repositories it asks for, never push, never delete;
//   - cleanup tokens, minted only inside the gateway for its image cleanup
//     (IssueCleanup): the catalog, and pull and delete on one repository,
//     for two minutes. No route returns one.
package registryauth

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	// Bundle is the bundle whose secrets hold the seed and the pull password.
	Bundle = "registry"
	// SeedSecret is the name of the seed in the gateway's store.
	SeedSecret = "token-seed"
	// PullPasswordSecret is the pull user's password in the gateway's store.
	PullPasswordSecret = "pull-password"
	// PullUser is the user the node signs in to the token endpoint as.
	PullUser = "pull"
	// Service is the registry's service name: the token's audience.
	Service = "hatchyard-registry"
	// Issuer is the token's issuer.
	Issuer = "hatchyard"
	// TokenPath is where the gateway serves the token endpoint.
	TokenPath = "/registry/token"

	// MaxTTL is the longest a token may live.
	MaxTTL = 2 * time.Hour
	// NodeTTL is how long a node's pull token lives.
	NodeTTL = 10 * time.Minute
)

// Access is one grant: actions on a named resource.
type Access struct {
	Type    string   `json:"type"`
	Name    string   `json:"name"`
	Actions []string `json:"actions"`
}

var (
	// repoRe is exactly <team>/<app>: two lowercase path components in
	// the registry's own grammar (separators ., _, __ or dashes), so a
	// component's image <team>/<app>--c-<component> can have a token.
	repoRe     = regexp.MustCompile(`^[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*/[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*$`)
	seedRe     = regexp.MustCompile(`^[A-Za-z0-9]{32,128}$`)
	allActions = []string{"pull", "push"}
)

// ValidRepository reports whether name is a repository a token may name.
func ValidRepository(name string) bool { return len(name) <= 200 && repoRe.MatchString(name) }

// NewSeed makes a signing seed: 64 random letters and digits.
func NewSeed() (string, error) {
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	const limit = 256 - 256%len(alphabet)
	out := make([]byte, 0, 64)
	buf := make([]byte, 128)
	for len(out) < 64 {
		if _, err := rand.Read(buf); err != nil {
			return "", err
		}
		for _, b := range buf {
			if int(b) < limit && len(out) < 64 {
				out = append(out, alphabet[int(b)%len(alphabet)])
			}
		}
	}
	return string(out), nil
}

// maxScopes caps the scope parameters one token request may carry.
const maxScopes = 16

// key derives the signing key from the seed.
func key(seed string) (ed25519.PrivateKey, error) {
	if !seedRe.MatchString(seed) {
		return nil, errors.New("the registry token seed is not one Hatchyard made; run hatchyard add registry")
	}
	return keyFor(seed), nil
}

// keyFor derives the key without checking the seed. Only CertPEM uses it:
// uninstalling renders the templates with stand-in secrets.
func keyFor(seed string) ed25519.PrivateKey {
	sum := sha256.Sum256([]byte("hatchyard registry token key\x00" + seed))
	return ed25519.NewKeyFromSeed(sum[:])
}

// certDER is the self-signed certificate of the seed's key. Everything in
// it is fixed or derived from the key, and Ed25519 signatures are
// deterministic, so the same seed always gives the same bytes.
func certDER(k ed25519.PrivateKey) ([]byte, error) {
	pub := k.Public().(ed25519.PublicKey)
	sum := sha256.Sum256(pub)
	tmpl := &x509.Certificate{
		SerialNumber:          new(big.Int).SetBytes(sum[:16]),
		Subject:               pkix.Name{CommonName: "hatchyard registry token issuer"},
		NotBefore:             time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		NotAfter:              time.Date(2126, 1, 1, 0, 0, 0, 0, time.UTC),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
		SubjectKeyId:          sum[:20],
	}
	return x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, k)
}

// CertPEM is the certificate the registry trusts, for the seed. The
// bundle's template writes it into the registry's rootcertbundle.
func CertPEM(seed string) (string, error) {
	if seed == "" {
		return "", errors.New("the registry token seed is empty")
	}
	der, err := certDER(keyFor(seed))
	if err != nil {
		return "", fmt.Errorf("could not make the registry token certificate: %w", err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})), nil
}

// Issue signs a token for subject with the access list, valid from now for
// ttl. Only repository grants of pull and push on valid names are allowed.
func Issue(seed, subject string, access []Access, ttl time.Duration, now time.Time) (string, error) {
	for _, a := range access {
		if a.Type != "repository" || !ValidRepository(a.Name) {
			return "", fmt.Errorf("%s %q is not a repository a token may name", a.Type, a.Name)
		}
		for _, act := range a.Actions {
			if !slices.Contains(allActions, act) {
				return "", fmt.Errorf("a registry token may grant pull and push only, not %q", act)
			}
		}
	}
	return sign(seed, subject, access, ttl, now)
}

// CleanupSubject is the subject of the gateway's image cleanup tokens.
const CleanupSubject = "image-cleanup"

// CleanupTTL is how long an image cleanup token lives: one request.
const CleanupTTL = 2 * time.Minute

// IssueCleanup signs a token for the gateway's own image cleanup
// (internal/registrygc): the registry's catalog (registry:catalog:*) when
// catalog is set, and pull and delete on one repository when repository is
// not "". Never push. No route mints it: only the gateway's cleanup, in
// process, with the seed it keeps to itself.
func IssueCleanup(seed string, catalog bool, repository string, now time.Time) (string, error) {
	var access []Access
	if catalog {
		access = append(access, Access{Type: "registry", Name: "catalog", Actions: []string{"*"}})
	}
	if repository != "" {
		if !ValidRepository(repository) {
			return "", fmt.Errorf("repository %q is not a repository a token may name", repository)
		}
		access = append(access, Access{Type: "repository", Name: repository, Actions: []string{"delete", "pull"}})
	}
	if len(access) == 0 {
		return "", errors.New("an image cleanup token names the catalog or a repository")
	}
	return sign(seed, CleanupSubject, access, CleanupTTL, now)
}

// sign signs a token whose access list was checked by its caller.
func sign(seed, subject string, access []Access, ttl time.Duration, now time.Time) (string, error) {
	if ttl <= 0 || ttl > MaxTTL {
		return "", fmt.Errorf("a registry token lives at most %s", MaxTTL)
	}
	k, err := key(seed)
	if err != nil {
		return "", err
	}
	der, err := certDER(k)
	if err != nil {
		return "", err
	}
	var jti [16]byte
	if _, err := rand.Read(jti[:]); err != nil {
		return "", err
	}
	if access == nil {
		access = []Access{}
	}
	header, _ := json.Marshal(map[string]any{
		"alg": "EdDSA", "typ": "JWT",
		"x5c": []string{base64.StdEncoding.EncodeToString(der)},
	})
	claims, _ := json.Marshal(map[string]any{
		"iss": Issuer, "sub": subject, "aud": Service,
		"iat": now.Unix(), "nbf": now.Add(-time.Minute).Unix(), "exp": now.Add(ttl).Unix(),
		"jti":    hex.EncodeToString(jti[:]),
		"access": access,
	})
	enc := base64.RawURLEncoding
	signing := enc.EncodeToString(header) + "." + enc.EncodeToString(claims)
	sig := ed25519.Sign(k, []byte(signing))
	return signing + "." + enc.EncodeToString(sig), nil
}

// Verified is a token Verify accepted.
type Verified struct {
	Subject string
	Expires time.Time
	Access  []Access
}

// Verify checks a token the way the registry does: the signature by the
// seed's key, the issuer, the audience and the time. Tests and the build's
// own checks use it.
func Verify(seed, token string, now time.Time) (*Verified, error) {
	k, err := key(seed)
	if err != nil {
		return nil, err
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, errors.New("not a JWT")
	}
	enc := base64.RawURLEncoding
	sig, err := enc.DecodeString(parts[2])
	if err != nil || !ed25519.Verify(k.Public().(ed25519.PublicKey), []byte(parts[0]+"."+parts[1]), sig) {
		return nil, errors.New("bad signature")
	}
	raw, err := enc.DecodeString(parts[1])
	if err != nil {
		return nil, err
	}
	var c struct {
		Iss    string   `json:"iss"`
		Sub    string   `json:"sub"`
		Aud    string   `json:"aud"`
		Exp    int64    `json:"exp"`
		Nbf    int64    `json:"nbf"`
		Access []Access `json:"access"`
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, err
	}
	if c.Iss != Issuer || c.Aud != Service {
		return nil, errors.New("wrong issuer or audience")
	}
	if now.Unix() > c.Exp || now.Unix() < c.Nbf {
		return nil, errors.New("expired or not yet valid")
	}
	return &Verified{Subject: c.Sub, Expires: time.Unix(c.Exp, 0), Access: c.Access}, nil
}

// PullScopes reads the scope parameters of a token request ("repository:
// team/app:pull,push", several allowed) and grants pull, and nothing else,
// on each valid repository named. Other resource types, other actions and
// bad names are dropped, as the token spec allows.
func PullScopes(scopes []string) []Access {
	var out []Access
	for _, s := range scopes {
		for _, one := range strings.Fields(s) {
			typ, rest, ok := strings.Cut(one, ":")
			if !ok || typ != "repository" {
				continue
			}
			i := strings.LastIndex(rest, ":")
			if i < 0 {
				continue
			}
			name, actions := rest[:i], strings.Split(rest[i+1:], ",")
			if !ValidRepository(name) || !slices.Contains(actions, "pull") {
				continue
			}
			if len(out) >= maxScopes {
				return out
			}
			out = append(out, Access{Type: "repository", Name: name, Actions: []string{"pull"}})
		}
	}
	return out
}
