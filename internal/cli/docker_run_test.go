package cli

import (
	"bytes"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadOrMakeKey(t *testing.T) {
	p := filepath.Join(t.TempDir(), "operator.key")
	k, made, err := loadOrMakeKey(p)
	if err != nil || !made || !strings.HasPrefix(k, "hy_") {
		t.Fatalf("%q %v %v", k, made, err)
	}
	again, made, err := loadOrMakeKey(p)
	if err != nil || made || again != k {
		t.Fatalf("the key changed: %v %v", made, err)
	}
	_ = os.WriteFile(p, []byte("\n"), 0o600)
	if _, _, err := loadOrMakeKey(p); err == nil {
		t.Error("an empty key file was taken")
	}
}

func TestListenUnix(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "run", "x.sock")
	ln, err := listenUnix(p, 0o660)
	if err != nil {
		t.Skipf("no unix sockets here: %v", err)
	}
	ln.Close()
	// A socket left from before is replaced; a file is never deleted.
	if ln, err := listenUnix(p, 0o660); err != nil {
		t.Errorf("a stale socket: %v", err)
	} else {
		ln.Close()
	}
	f := filepath.Join(dir, "file")
	_ = os.WriteFile(f, []byte("keep"), 0o600)
	if _, err := listenUnix(f, 0o660); err == nil {
		t.Error("a file was replaced by a socket")
	}
	if b, _ := os.ReadFile(f); string(b) != "keep" {
		t.Error("the file was changed")
	}
	var _ net.Listener = ln
}

func TestDockerCommandsRefuse(t *testing.T) {
	var out, errb bytes.Buffer
	io := IO{Stdout: &out, Stderr: &errb}
	if code := runStandalone([]string{"--domain", "local", "--data", t.TempDir(), "--run", t.TempDir()}, io); code == 0 || !strings.Contains(errb.String(), "two parts") {
		t.Errorf("standalone took a one-part domain: %d %s", code, errb.String())
	}
	errb.Reset()
	if code := runRunner([]string{"--image", "ghcr.io/hatch-work/hatchyard-docker:latest"}, io); code == 0 || !strings.Contains(errb.String(), "pinned by digest") {
		t.Errorf("runner took an image by tag: %d %s", code, errb.String())
	}
	if !localMode("localhost") || !localMode("") || localMode("example.com") {
		t.Error("localMode")
	}
}
