package bundles_test

import (
	"io/fs"
	"path"
	"testing"

	bundlesfs "github.com/hatch-work/hatchyard/bundles"
	"github.com/hatch-work/hatchyard/internal/bundles"
)

// Every file a shipped bundle renders must quote user values and secrets.
// hatchyard.yaml is not one of them: its URL fields are rendered as plain
// strings.
func TestShippedTemplatesQuoteUserValues(t *testing.T) {
	c, err := bundles.NewCatalog(bundlesfs.FS)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, name := range c.Names() {
		m, sub, err := c.Get(name)
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range m.RenderedFiles() {
			b, err := fs.ReadFile(sub, f)
			if err != nil {
				t.Fatal(err)
			}
			n++
			for _, v := range bundles.CheckTemplateQuoting(path.Join(name, f), b) {
				t.Error(v)
			}
		}
	}
	t.Logf("checked %d files", n)
}
