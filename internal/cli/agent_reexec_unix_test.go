//go:build unix

package cli

import (
	"os"
	"strings"
	"testing"
)

// The root folder is root's own; a temporary folder is not (it belongs to
// the user running the test, or, for root, sits in a folder anyone may
// write).
func TestRootOnlyFolder(t *testing.T) {
	if fi, err := os.Stat("/"); err != nil || fi.Mode().Perm()&0o022 != 0 {
		t.Skip("this machine's / is not root's alone")
	}
	if err := rootOnlyFolder("/"); err != nil {
		t.Fatalf("/: %v", err)
	}
	err := rootOnlyFolder(t.TempDir())
	if err == nil || !(strings.Contains(err.Error(), "not root") || strings.Contains(err.Error(), "users other than root")) {
		t.Fatalf("temporary folder: %v", err)
	}
	if err := rootOnlyFolder("/no/such/folder"); err == nil {
		t.Fatal("a missing folder passed")
	}
}
