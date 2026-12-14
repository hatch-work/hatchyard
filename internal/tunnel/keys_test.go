package tunnel

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestKeyFileCreateAndLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tunnel.key")
	if _, err := LoadKey(path, false); err == nil {
		t.Fatal("a missing key file was accepted without create")
	}
	k, err := LoadKey(path, true)
	if err != nil {
		t.Fatal(err)
	}
	again, err := LoadKey(path, true)
	if err != nil {
		t.Fatal(err)
	}
	if again != k {
		t.Fatal("second load gave another key")
	}
	if k.Public() == (PublicKey{}) {
		t.Fatal("zero public key")
	}
	pub, err := ParsePublicKey(k.Public().String())
	if err != nil || pub != k.Public() {
		t.Fatalf("public key round trip: %v", err)
	}
}

func TestKeyFileRejectsGarbage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bad.key")
	if err := os.WriteFile(path, []byte("not a key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadKey(path, true); err == nil {
		t.Fatal("garbage accepted as a key")
	}
	if _, err := ParsePublicKey("abc"); err == nil {
		t.Fatal("short public key accepted")
	}
}

func TestPrivateKeyNeverPrints(t *testing.T) {
	k, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	enc := k.encode()
	var jsonLog, textLog bytes.Buffer
	slog.New(slog.NewJSONHandler(&jsonLog, nil)).Info("x", "key", k, "cfg", struct{ K PrivateKey }{k})
	slog.New(slog.NewTextHandler(&textLog, nil)).Info("x", "key", k)
	js, err := json.Marshal(struct {
		K PrivateKey
		M map[string]PrivateKey
	}{k, map[string]PrivateKey{"a": k}})
	if err != nil {
		t.Fatal(err)
	}
	txt, _ := k.MarshalText()
	for _, s := range []string{fmt.Sprint(k), fmt.Sprintf("%v %+v %s %#v %x %q", k, k, k, k, k, k),
		jsonLog.String(), textLog.String(), string(js), string(txt)} {
		if strings.Contains(s, enc) || strings.Contains(s, k.hex()) || !strings.Contains(s, hiddenKey) {
			t.Fatalf("private key leaked into %q", s)
		}
	}
}
