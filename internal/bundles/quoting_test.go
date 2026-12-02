package bundles_test

import (
	"io/fs"
	"path"
	"testing"

	bundlesfs "github.com/hatch-work/hatchyard/bundles"
	"github.com/hatch-work/hatchyard/internal/bundles"
)

// Every YAML template shipped in a bundle must quote user values and secrets.
// hatchyard.yaml is skipped: its URL fields are rendered as plain strings.
func TestShippedTemplatesQuoteUserValues(t *testing.T) {
	n := 0
	err := fs.WalkDir(bundlesfs.FS, ".", func(p string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() || path.Ext(p) != ".yaml" || path.Base(p) == "hatchyard.yaml" {
			return err
		}
		b, err := fs.ReadFile(bundlesfs.FS, p)
		if err != nil {
			return err
		}
		n++
		for _, v := range bundles.CheckTemplateQuoting(p, b) {
			t.Error(v)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("checked %d files", n)
}
