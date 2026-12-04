package console

import (
	"errors"

	"github.com/hatch-work/hatchyard/internal/seal"
)

// ErrUnseal is a sealed operator key that does not open: another master key,
// another install's row, or corrupt data.
var ErrUnseal = errors.New("the stored key could not be opened with this master key")

// LoadMasterKey reads the console's master key file (32 raw bytes or 64 hex
// characters). A missing file is created with 32 random bytes and mode 0600.
// The file lives on the console's volume; it is never read from the
// environment and never logged.
func LoadMasterKey(path string) ([]byte, error) { return seal.LoadOrCreateMasterKey(path) }

// Sealer seals each install's operator key with AES-256-GCM under the master
// key, with the install id as additional data, so a sealed key copied onto
// another install's row does not open.
type Sealer struct {
	s *seal.Sealer
}

// NewSealer makes a Sealer from a 32-byte master key.
func NewSealer(key []byte) (*Sealer, error) {
	s, err := seal.New(key)
	if err != nil {
		return nil, err
	}
	return &Sealer{s: s}, nil
}

// raw is the underlying sealer, for the credential vault, which binds its
// values with its own additional data (team/credential/version/field).
func (s *Sealer) raw() *seal.Sealer { return s.s }

// Seal encrypts plaintext for the install: a random 12-byte nonce followed by
// the ciphertext and tag.
func (s *Sealer) Seal(installID string, plaintext []byte) ([]byte, error) {
	return s.s.Seal(plaintext, []byte(installID))
}

// Open decrypts a value sealed for the same install.
func (s *Sealer) Open(installID string, sealed []byte) ([]byte, error) {
	pt, err := s.s.Open(sealed, []byte(installID))
	if err != nil {
		return nil, ErrUnseal
	}
	return pt, nil
}
