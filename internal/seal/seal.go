// Package seal is the AES-256-GCM sealing shared by the gateway's secret store
// and the console's stored operator keys, plus the master key file both load.
//
// A sealed value is nonce || ciphertext, with a random 12-byte nonce. The
// additional data binds a value to where it belongs (a bundle and name, or an
// install id), so a row copied elsewhere does not open.
package seal

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// KeyLen is the master key length: 32 bytes, for AES-256.
const KeyLen = 32

// ErrOpen is a sealed value the key cannot open: wrong key, wrong additional
// data, or corrupt data.
var ErrOpen = errors.New("the value could not be opened with this master key")

// LoadMasterKey reads the master key file: 32 raw bytes, or 64 hex characters
// (surrounding whitespace ignored). A missing file is an error.
func LoadMasterKey(path string) ([]byte, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("the master key file %s is missing", path)
		}
		return nil, fmt.Errorf("read the master key file %s: %w", path, err)
	}
	return parseKey(path, raw)
}

// LoadOrCreateMasterKey reads the master key file like LoadMasterKey, but when
// the file does not exist it writes 32 fresh random bytes to it with mode 0600
// (owner read and write only) and returns them. An existing file is never
// overwritten, even when two processes race to create it.
func LoadOrCreateMasterKey(path string) ([]byte, error) {
	raw, err := os.ReadFile(path)
	if err == nil {
		return parseKey(path, raw)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read the master key file %s: %w", path, err)
	}
	key := make([]byte, KeyLen)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return LoadMasterKey(path)
		}
		return nil, fmt.Errorf("the master key file %s could not be created: %w", path, err)
	}
	if _, err := f.Write(key); err != nil {
		f.Close()
		os.Remove(path)
		return nil, fmt.Errorf("the master key file %s could not be written: %w", path, err)
	}
	// Flush the key, then the directory entry, so a crash right after first
	// start cannot leave an empty key file behind.
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(path)
		return nil, fmt.Errorf("the master key file %s could not be written: %w", path, err)
	}
	if err := f.Close(); err != nil {
		os.Remove(path)
		return nil, fmt.Errorf("the master key file %s could not be written: %w", path, err)
	}
	syncDir(filepath.Dir(path))
	return key, nil
}

// syncDir flushes a directory's entries. It is best effort: Windows cannot
// sync a directory, and the file itself is already flushed.
func syncDir(dir string) {
	d, err := os.Open(dir)
	if err != nil {
		return
	}
	d.Sync()
	d.Close()
}

func parseKey(path string, raw []byte) ([]byte, error) {
	if len(raw) == KeyLen {
		return raw, nil
	}
	trimmed := strings.TrimSpace(string(raw))
	if len(trimmed) == 2*KeyLen {
		if key, err := hex.DecodeString(trimmed); err == nil {
			return key, nil
		}
	}
	return nil, fmt.Errorf("the master key file %s must hold 32 bytes (64 hex characters)", path)
}

// Sealer seals and opens values under one master key.
type Sealer struct {
	aead cipher.AEAD
}

// New makes a Sealer from a 32-byte master key.
func New(key []byte) (*Sealer, error) {
	if len(key) != KeyLen {
		return nil, fmt.Errorf("the master key must be %d bytes, got %d", KeyLen, len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Sealer{aead: aead}, nil
}

// Seal encrypts plaintext bound to aad and returns nonce || ciphertext.
func (s *Sealer) Seal(plaintext, aad []byte) ([]byte, error) {
	nonce := make([]byte, s.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return append(nonce, s.aead.Seal(nil, nonce, plaintext, aad)...), nil
}

// Open decrypts a value made by Seal with the same aad. Any failure is ErrOpen.
func (s *Sealer) Open(sealed, aad []byte) ([]byte, error) {
	n := s.aead.NonceSize()
	if len(sealed) < n {
		return nil, ErrOpen
	}
	pt, err := s.aead.Open(nil, sealed[:n], sealed[n:], aad)
	if err != nil {
		return nil, ErrOpen
	}
	return pt, nil
}
