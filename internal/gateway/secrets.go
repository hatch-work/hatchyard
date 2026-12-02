package gateway

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/hatch-work/hatchyard/internal/gateway/store"
)

var (
	// ErrSecretNotFound is a bundle secret that does not exist.
	ErrSecretNotFound = errors.New("secret not found")
	// ErrDecrypt is a ciphertext the master key cannot open: wrong key, moved
	// row or corrupt data.
	ErrDecrypt = errors.New("the secret could not be decrypted with this master key")
)

const masterKeyLen = 32

// LoadMasterKey reads the master key file: 32 raw bytes, or 64 hex characters
// (surrounding whitespace ignored).
func LoadMasterKey(path string) ([]byte, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("the master key file %s is missing", path)
		}
		return nil, fmt.Errorf("read the master key file %s: %w", path, err)
	}
	if len(raw) == masterKeyLen {
		return raw, nil
	}
	trimmed := strings.TrimSpace(string(raw))
	if len(trimmed) == 2*masterKeyLen {
		if key, err := hex.DecodeString(trimmed); err == nil {
			return key, nil
		}
	}
	return nil, fmt.Errorf("the master key file %s must hold 32 bytes (64 hex characters)", path)
}

// Secrets encrypts bundle secrets with AES-256-GCM under the master key and
// keeps only ciphertext in the store. The additional data binds each value to
// its bundle and name, so a row copied elsewhere does not decrypt.
type Secrets struct {
	store *store.Store
	aead  cipher.AEAD
}

// NewSecrets wraps the store with a 32-byte master key.
func NewSecrets(s *store.Store, key []byte) (*Secrets, error) {
	if len(key) != masterKeyLen {
		return nil, fmt.Errorf("the master key must be %d bytes, got %d", masterKeyLen, len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Secrets{store: s, aead: aead}, nil
}

func aad(bundle, name string) []byte { return []byte(bundle + "/" + name) }

// Put encrypts and stores a secret, replacing any previous value.
func (s *Secrets) Put(ctx context.Context, bundle, name string, value []byte) error {
	nonce := make([]byte, s.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return err
	}
	ct := s.aead.Seal(nil, nonce, value, aad(bundle, name))
	return s.store.PutSecret(bundle, name, append(nonce, ct...))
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
	n := s.aead.NonceSize()
	if len(blob) < n {
		return nil, ErrDecrypt
	}
	pt, err := s.aead.Open(nil, blob[:n], blob[n:], aad(bundle, name))
	if err != nil {
		return nil, ErrDecrypt
	}
	return pt, nil
}

// Delete removes a secret. Deleting a missing secret is not an error.
func (s *Secrets) Delete(ctx context.Context, bundle, name string) error {
	return s.store.DeleteSecret(bundle, name)
}
