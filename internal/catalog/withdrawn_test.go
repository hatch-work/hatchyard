package catalog_test

import (
	"encoding/json"
	"errors"
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"

	shippedbundles "github.com/hatch-work/hatchyard/bundles"
	"github.com/hatch-work/hatchyard/internal/bundles"
	"github.com/hatch-work/hatchyard/internal/catalog"
	"github.com/hatch-work/hatchyard/internal/recipes"
	shippedrecipes "github.com/hatch-work/hatchyard/recipes"
)

// copyWith is fsys with extra files added.
func copyWith(t *testing.T, fsys fs.FS, extra map[string]string) fstest.MapFS {
	t.Helper()
	m := fstest.MapFS{}
	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := fs.ReadFile(fsys, p)
		m[p] = &fstest.MapFile{Data: b}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	for p, s := range extra {
		m[p] = &fstest.MapFile{Data: []byte(s)}
	}
	return m
}

const kumaMark = `withdrawn:
  - version: 2.5.12
    revision: 1
    date: 2026-12-08
    reason: The upstream release was compromised.
    action: Upgrade now, then rotate the keys this app could read.
`

func TestWithdrawnRevisionsReachTheEntryAndTheUpdate(t *testing.T) {
	plainRecs, err := recipes.LoadAll(shippedrecipes.FS, recipes.BuiltinTypes)
	if err != nil {
		t.Fatal(err)
	}
	fsys := copyWith(t, shippedrecipes.FS, map[string]string{"uptime-kuma/" + recipes.WithdrawnFile: kumaMark})
	recs, err := recipes.LoadAll(fsys, recipes.BuiltinTypes)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := catalog.FromRecipe(plainRecs["uptime-kuma"], plainRecs, shippedrecipes.FS)
	if err != nil {
		t.Fatal(err)
	}
	e, err := catalog.FromRecipe(recs["uptime-kuma"], recs, fsys)
	if err != nil {
		t.Fatal(err)
	}
	if len(e.Withdrawn) != 1 || e.Withdrawn[0].Version != "2.5.12" || e.Withdrawn[0].Reason != "The upstream release was compromised." {
		t.Fatalf("withdrawn %+v", e.Withdrawn)
	}
	// The mark is outside the manifest: the entry's SHA-256, which an
	// install records, does not change.
	if e.SHA256 != plain.SHA256 {
		t.Fatal("a withdrawn mark changed the entry's SHA-256")
	}
	data, _ := json.Marshal(e)
	if !strings.Contains(string(data), `"withdrawn":[{"version":"2.5.12","revision":1,"date":"2026-12-08","reason":"The upstream release was compromised.","action":"Upgrade now, then rotate the keys this app could read."}]`) {
		t.Errorf("json: %s", data)
	}
	if plainData, _ := json.Marshal(plain); strings.Contains(string(plainData), "withdrawn") {
		t.Error("an entry with no marks names withdrawn")
	}

	// An install on the withdrawn revision gets the update with the mark.
	u, err := e.Update("2.5.12", 1, shaB)
	if err != nil || u == nil || u.Withdrawn == nil || u.Withdrawn.Action != "Upgrade now, then rotate the keys this app could read." || u.ToVersion != e.Version {
		t.Fatalf("update %+v %v", u, err)
	}
	// Another older revision gets a plain update.
	if u, err := e.Update("2.5.12", 2, shaB); err != nil || u == nil || u.Withdrawn != nil {
		t.Fatalf("update from 2.5.12 r2: %+v %v", u, err)
	}
	// The tamper rule still holds: the same version and revision with
	// other contents is never an update, mark or not.
	if u, err := e.Update(e.Version, e.Revision, shaB); !errors.Is(err, catalog.ErrTampered) || u != nil {
		t.Fatalf("tampered: %+v %v", u, err)
	}
	if u, err := e.Update(e.Version, e.Revision, e.SHA256); err != nil || u != nil {
		t.Fatalf("up to date: %+v %v", u, err)
	}
	if w := e.WithdrawnAt("2.5.12.", 1); w != nil {
		t.Errorf("a version that is not one matched: %+v", w)
	}
}

func TestWithdrawnBundleRevision(t *testing.T) {
	c, err := bundles.NewCatalog(shippedbundles.FS)
	if err != nil {
		t.Fatal(err)
	}
	m, _, err := c.Get("gitea")
	if err != nil {
		t.Fatal(err)
	}
	mark := "withdrawn:\n  - {version: \"" + m.Version + "\", revision: 1, date: 2026-12-08, reason: The image was replaced., action: Upgrade now.}\n"
	if m.Revision < 2 {
		t.Skip("gitea is at revision 1; nothing older at this version to withdraw")
	}
	marked, err := bundles.NewCatalog(copyWith(t, shippedbundles.FS, map[string]string{"gitea/" + recipes.WithdrawnFile: mark}))
	if err != nil {
		t.Fatal(err)
	}
	plain, err := catalog.FromBundle(c, "gitea")
	if err != nil {
		t.Fatal(err)
	}
	e, err := catalog.FromBundle(marked, "gitea")
	if err != nil {
		t.Fatal(err)
	}
	if len(e.Withdrawn) != 1 || e.WithdrawnAt(m.Version, 1) == nil || e.SHA256 != plain.SHA256 {
		t.Fatalf("withdrawn %+v, sha %s vs %s", e.Withdrawn, e.SHA256, plain.SHA256)
	}
	// A mark on the revision the catalog ships is refused.
	bad := "withdrawn:\n  - {version: \"" + m.Version + "\", revision: 99, date: 2026-12-08, reason: r, action: a}\n"
	if _, err := bundles.NewCatalog(copyWith(t, shippedbundles.FS, map[string]string{"gitea/" + recipes.WithdrawnFile: bad})); err == nil || !strings.Contains(err.Error(), "gitea/withdrawn.yaml") {
		t.Fatalf("a mark on a newer revision loaded: %v", err)
	}
}
