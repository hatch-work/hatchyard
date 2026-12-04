package bundles_test

import (
	"strings"
	"testing"
	"testing/fstest"

	bundlesfs "github.com/hatch-work/hatchyard/bundles"
	"github.com/hatch-work/hatchyard/internal/bundles"
)

func TestSetKeysOfTheEmbeddedCatalog(t *testing.T) {
	c, err := bundles.NewCatalog(bundlesfs.FS)
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"jenkins": "skip_orgs", "gitea": "", "argocd": ""} {
		got, err := c.SetKeys(name)
		if err != nil || strings.Join(got, ",") != want {
			t.Errorf("%s: %v, %v; want %q", name, got, err, want)
		}
	}
	if _, err := c.SetKeys("nope"); err == nil {
		t.Error("an unknown bundle has set keys")
	}
}

func TestSetKeysOnlyLiteralKeys(t *testing.T) {
	fsys := fstest.MapFS{
		"demo/hatchyard.yaml": {Data: []byte("name: demo\nversion: \"1\"\nrevision: 1\nsummary: demo\ninstall:\n  manifests: [m.yaml]\nhealth:\n  http: https://{{ .Host }}/\n")},
		"demo/m.yaml":         {Data: []byte("a: {{ .Set \"title\" \"x\" | quote }}\n{{ if .Set \"flag\" \"\" }}b: 1{{ end }}\nc: {{ .Set .Domain \"\" | quote }}\n")},
	}
	c, err := bundles.NewCatalog(fsys)
	if err != nil {
		t.Fatal(err)
	}
	got, err := c.SetKeys("demo")
	if err != nil || strings.Join(got, ",") != "flag,title" {
		t.Fatalf("%v, %v", got, err)
	}
}

func TestValidSetKey(t *testing.T) {
	for k, want := range map[string]bool{"admin.email": true, "skip_orgs": true, "9x": false, "a b": false, "": false} {
		if bundles.ValidSetKey(k) != want {
			t.Errorf("ValidSetKey(%q) != %v", k, want)
		}
	}
}
