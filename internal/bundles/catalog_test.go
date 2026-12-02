package bundles_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	bundlesfs "github.com/hatch-work/hatchyard/bundles"
	"github.com/hatch-work/hatchyard/internal/bundles"
)

func manifest(name, requires string) *fstest.MapFile {
	s := "name: " + name + "\nversion: 1.0.0\nrevision: 1\nsummary: The " + name + " tool.\n"
	if requires != "" {
		s += "requires:\n  - " + requires + "\n"
	}
	s += "install: {}\nhealth:\n  http: https://{{ .Host }}/\n"
	return &fstest.MapFile{Data: []byte(s)}
}

func TestCatalogRequiresCycle(t *testing.T) {
	fsys := fstest.MapFS{
		"a/hatchyard.yaml": manifest("a", "b"),
		"b/hatchyard.yaml": manifest("b", "a"),
	}
	_, err := bundles.NewCatalog(fsys)
	vs, ok := err.(bundles.Violations)
	if !ok {
		t.Fatalf("want Violations, got %T: %v", err, err)
	}
	if len(vs) != 1 || vs[0].Rule != "requires-cycle" {
		t.Fatalf("want one requires-cycle, got %v", vs)
	}
	if !strings.Contains(vs[0].Msg, "a requires b, which requires a") {
		t.Errorf("message = %q", vs[0].Msg)
	}
	if vs[0].Line != 6 {
		t.Errorf("line = %d, want 6", vs[0].Line)
	}
}

func TestCatalogRequiresUnknown(t *testing.T) {
	fsys := fstest.MapFS{"a/hatchyard.yaml": manifest("a", "ghost")}
	_, err := bundles.NewCatalog(fsys)
	vs, ok := err.(bundles.Violations)
	if !ok || len(vs) != 1 || vs[0].Rule != "requires-unknown" {
		t.Fatalf("got %v", err)
	}
	if !strings.Contains(vs[0].Msg, "ghost") || vs[0].File != "a/hatchyard.yaml" {
		t.Errorf("violation = %+v", vs[0])
	}
}

func TestCatalogGetAndNames(t *testing.T) {
	fsys := fstest.MapFS{
		"b/hatchyard.yaml": manifest("b", ""),
		"a/hatchyard.yaml": manifest("a", "b"),
		"a/values.yaml":    {Data: []byte("x: 1\n")},
	}
	c, err := bundles.NewCatalog(fsys)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(c.Names(), ","); got != "a,b" {
		t.Errorf("Names = %s", got)
	}
	m, sub, err := c.Get("a")
	if err != nil || m.Name != "a" {
		t.Fatalf("Get: %v %v", m, err)
	}
	if _, err := sub.Open("values.yaml"); err != nil {
		t.Errorf("sub fs not rooted at the bundle: %v", err)
	}
	_, _, err = c.Get("nope")
	if err == nil || err.Error() != `There is no bundle called "nope". Available: a, b` {
		t.Errorf("err = %v", err)
	}
}

func TestEmbeddedBundlesValidate(t *testing.T) {
	if _, err := bundles.NewCatalog(bundlesfs.FS); err != nil {
		t.Fatal(err)
	}
}

func TestIndexUpToDate(t *testing.T) {
	c, err := bundles.NewCatalog(bundlesfs.FS)
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile(filepath.Join("..", "..", "bundles", "index.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if string(c.Index()) != string(want) {
		t.Fatal("bundles/index.yaml is out of date; run: go run ./internal/bundles/genindex")
	}
}
