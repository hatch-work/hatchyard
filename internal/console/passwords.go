package console

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"strings"

	"golang.org/x/crypto/argon2"
)

// argonParams are argon2id's cost settings.
type argonParams struct {
	time    uint32
	memory  uint32 // KiB
	threads uint8
	saltLen int
	keyLen  uint32
}

// passwordParams: t=3, m=64 MiB, p=2, a 16-byte salt and a 32-byte key.
var passwordParams = argonParams{time: 3, memory: 64 * 1024, threads: 2, saltLen: 16, keyLen: 32}

// Password length bounds. The upper bound keeps a single request cheap to read.
const (
	minPasswordLen = 12
	maxPasswordLen = 1024
)

// Bounds a stored hash must sit inside before it is verified, so a corrupt or
// planted row cannot make one sign-in allocate gigabytes.
const (
	maxVerifyMemory = 256 * 1024
	maxVerifyTime   = 10
	maxVerifyKeyLen = 64
)

// hashSlots caps concurrent hashing: each one holds 64 MiB.
var hashSlots = make(chan struct{}, 4)

// HashPassword hashes a password with argon2id and returns a PHC string:
// $argon2id$v=19$m=65536,t=3,p=2$<salt>$<key>, base64 without padding.
func HashPassword(password string) (string, error) {
	return hashPasswordWith(passwordParams, password)
}

func hashPasswordWith(p argonParams, password string) (string, error) {
	salt := make([]byte, p.saltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	hashSlots <- struct{}{}
	key := argon2.IDKey([]byte(password), salt, p.time, p.memory, p.threads, p.keyLen)
	<-hashSlots
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s", argon2.Version, p.memory, p.time, p.threads,
		base64.RawStdEncoding.EncodeToString(salt), base64.RawStdEncoding.EncodeToString(key)), nil
}

// VerifyPassword checks a password against a PHC string made by HashPassword,
// comparing in constant time. Anything malformed is false.
func VerifyPassword(phc, password string) bool {
	parts := strings.Split(phc, "$")
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" || parts[2] != fmt.Sprintf("v=%d", argon2.Version) {
		return false
	}
	var p argonParams
	if n, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &p.memory, &p.time, &p.threads); err != nil || n != 3 {
		return false
	}
	if p.memory == 0 || p.memory > maxVerifyMemory || p.time == 0 || p.time > maxVerifyTime || p.threads == 0 {
		return false
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil || len(salt) < 8 {
		return false
	}
	want, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil || len(want) < 16 || len(want) > maxVerifyKeyLen {
		return false
	}
	hashSlots <- struct{}{}
	got := argon2.IDKey([]byte(password), salt, p.time, p.memory, p.threads, uint32(len(want)))
	<-hashSlots
	return subtle.ConstantTimeCompare(got, want) == 1
}
