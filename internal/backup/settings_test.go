package backup

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestSettingsFile(t *testing.T) {
	f := SettingsFile(filepath.Join(t.TempDir(), "etc", "backup-settings.json"))
	if d, err := f.Read(); err != nil || d != nil {
		t.Fatalf("no file: %v %v", d, err)
	}
	if err := f.Write(testTarget.secretWithStack(testKey, "s1")); err != nil {
		t.Fatal(err)
	}
	d, err := f.Read()
	if err != nil {
		t.Fatal(err)
	}
	back, key, err := TargetFromSecret(d)
	if err != nil || back != testTarget || key != testKey || string(d[keyStack]) != "s1" {
		t.Fatalf("round trip %v %v", back, err)
	}
	if runtime.GOOS == "windows" {
		return
	}
	if st, _ := os.Stat(string(f)); st.Mode().Perm() != 0o600 {
		t.Errorf("mode %o", st.Mode().Perm())
	}
	if st, _ := os.Stat(filepath.Dir(string(f))); st.Mode().Perm() != 0o700 {
		t.Errorf("dir mode %o", st.Mode().Perm())
	}
	os.Chmod(string(f), 0o644)
	if _, err := f.Read(); err == nil || !strings.Contains(err.Error(), "chmod 600") {
		t.Errorf("a file others can read was used: %v", err)
	}
}
