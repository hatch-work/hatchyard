package setuprecord

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
)

// KeyPrefix starts every recovery key's text.
const KeyPrefix = "hyrk_"

// Key is a recovery key: 32 random bytes. It seals the setup record; it is
// never written to the data disk.
type Key [32]byte

// NewKey makes a new random recovery key.
func NewKey() (Key, error) {
	var k Key
	if _, err := rand.Read(k[:]); err != nil {
		return k, errors.New("could not make a recovery key: this machine's random source failed")
	}
	return k, nil
}

// errKeyText is any text that is not a recovery key. It never repeats
// what it was given.
var errKeyText = errors.New("that is not a recovery key: a recovery key starts with " + KeyPrefix + " followed by 43 letters, digits, - or _")

// ParseKey reads a recovery key's text; spaces and line ends around it are
// ignored.
func ParseKey(s string) (Key, error) {
	var k Key
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, KeyPrefix) {
		return k, errKeyText
	}
	b, err := base64.RawURLEncoding.DecodeString(s[len(KeyPrefix):])
	if err != nil || len(b) != len(k) {
		return k, errKeyText
	}
	copy(k[:], b)
	return k, nil
}

// String is the key's text, for the operator to keep.
func (k Key) String() string { return KeyPrefix + base64.RawURLEncoding.EncodeToString(k[:]) }

// ID names the key without giving it away: the first 8 bytes of a SHA-256
// of the key, in hex. The record's header carries it, so a wrong key is
// told apart from a damaged record.
func (k Key) ID() string {
	h := sha256.New()
	h.Write([]byte("hatchyard recovery key id\x00"))
	h.Write(k[:])
	return hex.EncodeToString(h.Sum(nil)[:8])
}
