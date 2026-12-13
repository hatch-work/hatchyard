package gateway

import (
	"context"
	"crypto/hkdf"
	"crypto/sha256"
	"errors"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
	"github.com/hatch-work/hatchyard/internal/seal"
)

var (
	// ErrSecretNotFound is a bundle secret that does not exist.
	ErrSecretNotFound = errors.New("secret not found")
	// ErrDecrypt is a ciphertext the master key cannot open: wrong key, moved
	// row or corrupt data.
	ErrDecrypt = errors.New("the secret could not be decrypted with this master key")
)

// LoadMasterKey reads the master key file: 32 raw bytes, or 64 hex characters
// (surrounding whitespace ignored).
func LoadMasterKey(path string) ([]byte, error) { return seal.LoadMasterKey(path) }

// Secrets encrypts bundle secrets with AES-256-GCM under the master key and
// keeps only ciphertext in the store. The additional data binds each value to
// its bundle and name, so a row copied elsewhere does not decrypt.
type Secrets struct {
	store  *store.Store
	sealer *seal.Sealer
	// envMACKey is the key of every environment's model.EnvMAC, derived
	// from the master key (model.EnvMACInfo).
	envMACKey []byte
}

// NewSecrets wraps the store with a 32-byte master key.
func NewSecrets(s *store.Store, key []byte) (*Secrets, error) {
	sealer, err := seal.New(key)
	if err != nil {
		return nil, err
	}
	macKey, err := hkdf.Key(sha256.New, key, nil, model.EnvMACInfo, sha256.Size)
	if err != nil {
		return nil, err
	}
	return &Secrets{store: s, sealer: sealer, envMACKey: macKey}, nil
}

func aad(bundle, name string) []byte { return []byte(bundle + "/" + name) }

// Put encrypts and stores a secret, replacing any previous value.
func (s *Secrets) Put(ctx context.Context, bundle, name string, value []byte) error {
	sealed, err := s.sealer.Seal(value, aad(bundle, name))
	if err != nil {
		return err
	}
	return s.store.PutSecret(bundle, name, sealed)
}

// Get decrypts a secret. The plaintext lives only in the caller's memory.
func (s *Secrets) Get(ctx context.Context, bundle, name string) ([]byte, error) {
	blob, err := s.store.GetSecret(bundle, name)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, ErrSecretNotFound
		}
		return nil, err
	}
	pt, err := s.sealer.Open(blob, aad(bundle, name))
	if err != nil {
		return nil, ErrDecrypt
	}
	return pt, nil
}

// Delete removes a secret. Deleting a missing secret is not an error.
func (s *Secrets) Delete(ctx context.Context, bundle, name string) error {
	return s.store.DeleteSecret(bundle, name)
}

// internalAAD is the additional data of a value the gateway seals for its
// own use (the door's client secret, a door session's refresh token). It
// starts with a NUL, which no bundle name holds, so it never matches a
// bundle secret's.
func internalAAD(purpose, id string) []byte { return []byte("\x00hatchyard/" + purpose + "/" + id) }

// SealInternal seals value for the gateway's own use under purpose and id.
func (s *Secrets) SealInternal(purpose, id string, value []byte) ([]byte, error) {
	return s.sealer.Seal(value, internalAAD(purpose, id))
}

// OpenInternal opens what SealInternal sealed under the same purpose and id.
func (s *Secrets) OpenInternal(purpose, id string, blob []byte) ([]byte, error) {
	pt, err := s.sealer.Open(blob, internalAAD(purpose, id))
	if err != nil {
		return nil, ErrDecrypt
	}
	return pt, nil
}
