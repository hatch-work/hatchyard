package bundles_test

import (
	"errors"
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"

	shipped "github.com/hatch-work/hatchyard/bundles"
	"github.com/hatch-work/hatchyard/internal/bundles"
)

// Every platform tool has a marketplace listing with an icon that passes
// the SVG check, and the catalog hands out only declared listing files.
func TestEveryBundleHasAListing(t *testing.T) {
	cat, err := bundles.NewCatalog(shipped.FS)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range cat.Names() {
		m, _, err := cat.Get(n)
		if err != nil {
			t.Fatal(err)
		}
		if m.Listing == nil || m.Listing.Icon == "" || m.Listing.Publisher.Name == "" {
			t.Errorf("%s has no listing icon or publisher", n)
			continue
		}
		if _, err := cat.ListingFile(n, m.Listing.Icon); err != nil {
			t.Errorf("%s icon: %v", n, err)
		}
		for _, f := range []string{"hatchyard.yaml", "values.yaml", "README.md", "../gitea/icon.svg", ""} {
			if _, err := cat.ListingFile(n, f); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("%s: %q was served: %v", n, f, err)
			}
		}
	}
	if _, err := cat.ListingFile("nope", "icon.svg"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("unknown bundle: %v", err)
	}
}

// The verified badge needs the shipped catalog: a manifest that says
// verified: true gets nothing from NewCatalog.
func TestBundleVerifiedNeedsShipped(t *testing.T) {
	fsys := fstest.MapFS{}
	entries, _ := fs.ReadDir(shipped.FS, "gitea")
	for _, e := range entries {
		b, _ := fs.ReadFile(shipped.FS, "gitea/"+e.Name())
		if e.Name() == "hatchyard.yaml" {
			b = []byte(strings.Replace(string(b), "listing:\n", "listing:\n  verified: true\n", 1))
		}
		fsys["gitea/"+e.Name()] = &fstest.MapFile{Data: b}
	}
	plain, err := bundles.NewCatalog(fsys)
	if err != nil {
		t.Fatal(err)
	}
	if plain.Verified("gitea") {
		t.Error("a catalog not from the binary gave the verified badge")
	}
	ship, err := bundles.NewShippedCatalog(fsys)
	if err != nil {
		t.Fatal(err)
	}
	if !ship.Verified("gitea") || ship.Verified("nope") {
		t.Error("the shipped catalog's badge is wrong")
	}
}

// A listing icon with a script is refused when the catalog loads.
func TestBundleIconWithScriptRefused(t *testing.T) {
	fsys := fstest.MapFS{}
	for _, n := range []string{"gitea"} {
		data, err := fs.ReadFile(shipped.FS, n+"/hatchyard.yaml")
		if err != nil {
			t.Fatal(err)
		}
		fsys[n+"/hatchyard.yaml"] = &fstest.MapFile{Data: data}
		entries, _ := fs.ReadDir(shipped.FS, n)
		for _, e := range entries {
			b, _ := fs.ReadFile(shipped.FS, n+"/"+e.Name())
			fsys[n+"/"+e.Name()] = &fstest.MapFile{Data: b}
		}
	}
	if _, err := bundles.NewCatalog(fsys); err != nil {
		t.Fatalf("a copy of the shipped bundle: %v", err)
	}
	fsys["gitea/icon.svg"] = &fstest.MapFile{Data: []byte(`<svg xmlns="http://www.w3.org/2000/svg" onload="alert(1)"/>`)}
	_, err := bundles.NewCatalog(fsys)
	var vs bundles.Violations
	if !errors.As(err, &vs) || len(vs) != 1 || vs[0].Rule != bundles.RuleListingFile {
		t.Fatalf("script icon: %v", err)
	}
}
