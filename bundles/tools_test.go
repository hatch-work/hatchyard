package bundles_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/hatch-work/hatchyard/internal/bundles"
)

// Every bundle's tools.yaml parses with the gateway's rules, so a bad line is
// caught here and not at install time.
func TestEveryToolsFileParses(t *testing.T) {
	files, err := filepath.Glob("*/tools.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Skip("no tools.yaml files yet")
	}
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		tools, err := bundles.ParseTools(f, data)
		if err != nil {
			t.Errorf("%s: %v", f, err)
			continue
		}
		if len(tools) == 0 {
			t.Errorf("%s: no tools", f)
		}
	}
}
