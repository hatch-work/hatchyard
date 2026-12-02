package gateway

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway/store"
)

func testKey(b byte) []byte { return bytes.Repeat([]byte{b}, 32) }

func TestLoadMasterKeyAcceptsRawAndHexRejectsOtherLengths(t *testing.T) {
	dir := t.TempDir()
	raw := filepath.Join(dir, "raw")
	os.WriteFile(raw, testKey(7), 0o600)
	k, err := LoadMasterKey(raw)
	if err != nil || !bytes.Equal(k, testKey(7)) {
		t.Fatalf("raw: %v %v", k, err)
	}
	hexPath := filepath.Join(dir, "hex")
	os.WriteFile(hexPath, []byte(hex.EncodeToString(testKey(9))+"\n"), 0o600)
	k, err = LoadMasterKey(hexPath)
	if err != nil || !bytes.Equal(k, testKey(9)) {
		t.Fatalf("hex: %v %v", k, err)
	}
	short := filepath.Join(dir, "short")
	os.WriteFile(short, testKey(1)[:31], 0o600)
	if _, err := LoadMasterKey(short); err == nil || !strings.Contains(err.Error(), "must hold 32 bytes (64 hex characters)") {
		t.Fatalf("short key error = %v", err)
	}
	if _, err := LoadMasterKey(filepath.Join(dir, "missing")); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("missing file error = %v", err)
	}
}

func openSecrets(t *testing.T, key []byte) (*Secrets, *store.Store) {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "gateway.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	sec, err := NewSecrets(s, key)
	if err != nil {
		t.Fatal(err)
	}
	return sec, s
}

func TestSecretsRoundTripNonceAndDelete(t *testing.T) {
	sec, s := openSecrets(t, testKey(1))
	ctx := context.Background()
	if err := sec.Put(ctx, "gitea", "api-token", []byte("tok-abc")); err != nil {
		t.Fatal(err)
	}
	got, err := sec.Get(ctx, "gitea", "api-token")
	if err != nil || string(got) != "tok-abc" {
		t.Fatalf("get = %q, %v", got, err)
	}
	ct1, _ := s.GetSecret("gitea", "api-token")
	if bytes.Contains(ct1, []byte("tok-abc")) {
		t.Fatal("ciphertext contains the plaintext")
	}
	sec.Put(ctx, "gitea", "api-token", []byte("tok-abc"))
	ct2, _ := s.GetSecret("gitea", "api-token")
	if bytes.Equal(ct1, ct2) {
		t.Fatal("same plaintext gave the same ciphertext twice (nonce reuse)")
	}
	if _, err := sec.Get(ctx, "gitea", "nothing"); !errors.Is(err, ErrSecretNotFound) {
		t.Fatalf("missing error = %v", err)
	}
	if err := sec.Delete(ctx, "gitea", "api-token"); err != nil {
		t.Fatal(err)
	}
	if _, err := sec.Get(ctx, "gitea", "api-token"); !errors.Is(err, ErrSecretNotFound) {
		t.Fatalf("after delete error = %v", err)
	}
}

func TestSecretsWrongKeyAndMovedRowFail(t *testing.T) {
	sec, s := openSecrets(t, testKey(1))
	ctx := context.Background()
	sec.Put(ctx, "gitea", "api-token", []byte("tok"))
	ct, _ := s.GetSecret("gitea", "api-token")
	// Copy the row under another name: the aad binds bundle/name, so it must fail.
	s.PutSecret("jenkins", "api-token", ct)
	if _, err := sec.Get(ctx, "jenkins", "api-token"); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("moved row error = %v", err)
	}
	other, err := NewSecrets(s, testKey(2))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.Get(ctx, "gitea", "api-token"); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("wrong key error = %v", err)
	}
	if _, err := NewSecrets(s, []byte("short")); err == nil {
		t.Fatal("short key accepted")
	}
}
