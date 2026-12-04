package backup

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"regexp"
)

// repoKeyRe is a repository key: 32 random bytes as unpadded base64url
// (43 characters), or a longer key a person brings from elsewhere.
var repoKeyRe = regexp.MustCompile(`^[A-Za-z0-9_-]{43,128}$`)

// NewRepoKey makes a stack's repository key: 32 bytes from crypto/rand.
func NewRepoKey() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// ValidRepoKey reports whether s looks like a repository key.
func ValidRepoKey(s string) bool { return repoKeyRe.MatchString(s) }

// Fingerprint names a repository key without giving it away: the first 12
// hex characters of its SHA-256, in groups of four.
func Fingerprint(key string) string {
	sum := sha256.Sum256([]byte("hatchyard backup key\x00" + key))
	h := hex.EncodeToString(sum[:6])
	return h[0:4] + "-" + h[4:8] + "-" + h[8:12]
}
