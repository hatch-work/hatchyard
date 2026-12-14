package tunnel

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"strings"

	"golang.org/x/crypto/curve25519"
)

// KeySize is the length of a key in bytes.
const KeySize = 32

// PrivateKey is a Curve25519 private key. It never prints: every fmt verb
// gives a placeholder, so a key can't end up in a log by accident.
type PrivateKey [KeySize]byte

// PublicKey is the public half, safe to show and store.
type PublicKey [KeySize]byte

// GenerateKey makes a new private key.
func GenerateKey() (PrivateKey, error) {
	var k PrivateKey
	if _, err := rand.Read(k[:]); err != nil {
		return k, err
	}
	// Clamp, as Curve25519 keys are.
	k[0] &= 248
	k[31] = (k[31] & 127) | 64
	return k, nil
}

// Public returns the key's public half.
func (k PrivateKey) Public() PublicKey {
	var p PublicKey
	out, err := curve25519.X25519(k[:], curve25519.Basepoint)
	if err == nil {
		copy(p[:], out)
	}
	return p
}

// String hides the key.
func (k PrivateKey) String() string { return hiddenKey }

// GoString hides the key from %#v too.
func (k PrivateKey) GoString() string { return hiddenKey }

// Format hides the key from every other verb.
func (k PrivateKey) Format(f fmt.State, _ rune) { _, _ = f.Write([]byte(hiddenKey)) }

// LogValue hides the key from slog, whatever the handler.
func (k PrivateKey) LogValue() slog.Value { return slog.StringValue(hiddenKey) }

// MarshalText and MarshalJSON hide the key from encoders.
func (k PrivateKey) MarshalText() ([]byte, error) { return []byte(hiddenKey), nil }
func (k PrivateKey) MarshalJSON() ([]byte, error) { return []byte(`"` + hiddenKey + `"`), nil }

const hiddenKey = "(private key)"

func (k PrivateKey) encode() string { return base64.StdEncoding.EncodeToString(k[:]) }
func (k PrivateKey) hex() string    { return hex.EncodeToString(k[:]) }

// String is the usual base64 form.
func (p PublicKey) String() string { return base64.StdEncoding.EncodeToString(p[:]) }

// Hex is the hex form the device's configuration uses.
func (p PublicKey) Hex() string { return hex.EncodeToString(p[:]) }

// UAPI is the device configuration line that sets this key. Pass it only
// to a device's IpcSet, never to a log.
func (k PrivateKey) UAPI() string { return "private_key=" + k.hex() + "\n" }

func hexKey(s string) ([KeySize]byte, error) {
	var k [KeySize]byte
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != KeySize {
		return k, errors.New("not a hex key")
	}
	copy(k[:], b)
	return k, nil
}

// ParsePublicKey reads the base64 form.
func ParsePublicKey(s string) (PublicKey, error) {
	var p PublicKey
	b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(s))
	if err != nil || len(b) != KeySize {
		return p, errors.New("a public key is 44 characters of base64")
	}
	copy(p[:], b)
	return p, nil
}

func parsePrivateKey(s string) (PrivateKey, error) {
	var k PrivateKey
	b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(s))
	if err != nil || len(b) != KeySize {
		return k, errors.New("the key file does not hold a key (44 characters of base64)")
	}
	copy(k[:], b)
	return k, nil
}

// LoadKey reads the private key kept at path. When the file doesn't exist and
// create is true, it makes a new key and writes it there, readable only by
// its owner.
func LoadKey(path string, create bool) (PrivateKey, error) {
	raw, err := os.ReadFile(path)
	if err == nil {
		k, perr := parsePrivateKey(string(raw))
		if perr != nil {
			return k, fmt.Errorf("%s: %w", path, perr)
		}
		return k, nil
	}
	if !errors.Is(err, fs.ErrNotExist) || !create {
		return PrivateKey{}, fmt.Errorf("the key file %s could not be read: %w", path, err)
	}
	k, err := GenerateKey()
	if err != nil {
		return k, err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return PrivateKey{}, fmt.Errorf("the key file %s could not be made: %w", path, err)
	}
	if _, err := f.WriteString(k.encode() + "\n"); err != nil {
		f.Close()
		return PrivateKey{}, fmt.Errorf("the key file %s could not be written: %w", path, err)
	}
	if err := f.Close(); err != nil {
		return PrivateKey{}, fmt.Errorf("the key file %s could not be written: %w", path, err)
	}
	return k, nil
}
