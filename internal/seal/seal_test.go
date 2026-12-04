package seal

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestSealOpenRoundTripAndAADBinding(t *testing.T) {
	s, err := New(bytes.Repeat([]byte{3}, KeyLen))
	if err != nil {
		t.Fatal(err)
	}
	a, _ := s.Seal([]byte("value"), []byte("here"))
	b, _ := s.Seal([]byte("value"), []byte("here"))
	if bytes.Equal(a, b) {
		t.Fatal("two seals of the same value are equal (nonce reuse)")
	}
	if got, err := s.Open(a, []byte("here")); err != nil || string(got) != "value" {
		t.Fatalf("open = %q, %v", got, err)
	}
	if _, err := s.Open(a, []byte("there")); !errors.Is(err, ErrOpen) {
		t.Fatalf("wrong aad error = %v", err)
	}
	if _, err := s.Open(a[:5], []byte("here")); !errors.Is(err, ErrOpen) {
		t.Fatalf("short value error = %v", err)
	}
	if _, err := New([]byte("short")); err == nil {
		t.Fatal("short key accepted")
	}
}

func TestLoadOrCreateMasterKeyKeepsAnExistingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "master.key")
	k1, err := LoadOrCreateMasterKey(path)
	if err != nil || len(k1) != KeyLen {
		t.Fatalf("create: %d bytes, %v", len(k1), err)
	}
	k2, err := LoadOrCreateMasterKey(path)
	if err != nil || !bytes.Equal(k1, k2) {
		t.Fatalf("second load differs or failed: %v", err)
	}
	bad := filepath.Join(t.TempDir(), "bad.key")
	os.WriteFile(bad, []byte("short"), 0o600)
	if _, err := LoadOrCreateMasterKey(bad); err == nil {
		t.Fatal("a bad existing file was accepted")
	}
	if raw, _ := os.ReadFile(bad); string(raw) != "short" {
		t.Fatal("a bad existing file was overwritten")
	}
}
