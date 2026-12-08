package cli

import (
	"fmt"
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"

	bundlesfs "github.com/hatch-work/hatchyard/bundles"
	"github.com/hatch-work/hatchyard/internal/bundles"
	"github.com/hatch-work/hatchyard/internal/config"
	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/recipes"
)

func withdrawnApp() gateway.App {
	return gateway.App{ID: testAppID, Name: "status", Recipe: "uptime-kuma", RecipeVersion: "2.5.12", RecipeRevision: 1, Size: "small", State: "running",
		Withdrawn: &gateway.AppWithdrawn{Version: "2.5.12", Revision: 1, Date: "2026-12-08",
			Reason: "The upstream release was compromised", Action: "Rotate the keys this app could read.",
			UpgradeTo: gateway.AppRevision{Version: "2.5.13", Revision: 1}}}
}

func TestAppListWarnsAboutAWithdrawnRevision(t *testing.T) {
	dir := t.TempDir()
	writeInstall(t, dir, nil)
	f := useFakeAppAPI(t)
	f.apps = []gateway.App{withdrawnApp(), {ID: testAppID, Name: "other", Recipe: "uptime-kuma", RecipeVersion: "2.5.13", RecipeRevision: 1, State: "running"}}
	code, out, _ := run(t, "app", "list", "--config-dir", dir)
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	for _, want := range []string{
		"WARNING: status runs uptime-kuma version 2.5.12 revision 1, which was withdrawn on 2026-12-08. Why: The upstream release was compromised.\n",
		"What to do: Rotate the keys this app could read.\n",
		"Upgrade it to version 2.5.13 revision 1 with: hatchyard app upgrade status",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("list lacks %q:\n%s", want, out)
		}
	}
	if strings.Count(out, "WARNING") != 1 {
		t.Errorf("one warning per withdrawn app:\n%s", out)
	}

	// While its upgrade runs, the warning says so instead.
	a := withdrawnApp()
	a.UpgradeTo = &gateway.AppRevision{Version: "2.5.13", Revision: 1}
	f.apps = []gateway.App{a}
	_, out, _ = run(t, "app", "list", "--config-dir", dir)
	if !strings.Contains(out, "The upgrade to version 2.5.13 revision 1 is under way") {
		t.Errorf("list while upgrading:\n%s", out)
	}
}

func TestAppUpgradeOffAWithdrawnRevisionSaysWhatElseToDo(t *testing.T) {
	dir := t.TempDir()
	writeInstall(t, dir, nil)
	f := useFakeAppAPI(t)
	f.apps = []gateway.App{withdrawnApp()}
	code, out, errOut := run(t, "app", "upgrade", "status", "--config-dir", dir)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if want := "This moves status off version 2.5.12 revision 1, which was withdrawn: The upstream release was compromised. The upgrade alone may not be enough. What to do: Rotate the keys this app could read."; !strings.Contains(out, want) {
		t.Errorf("upgrade lacks %q:\n%s", want, out)
	}
}

// withdrawnCatalog is the shipped tool catalog with a withdrawn.yaml for
// gitea that withdraws the revision before the one it ships.
func withdrawnCatalog(t *testing.T) *bundles.Manifest {
	t.Helper()
	c, err := bundles.NewCatalog(bundlesfs.FS)
	if err != nil {
		t.Fatal(err)
	}
	m, _, err := c.Get("gitea")
	if err != nil {
		t.Fatal(err)
	}
	if m.Revision < 2 {
		t.Skip("gitea is at revision 1; nothing older at this version to withdraw")
	}
	fsys := fstest.MapFS{}
	err = fs.WalkDir(bundlesfs.FS, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := fs.ReadFile(bundlesfs.FS, p)
		fsys[p] = &fstest.MapFile{Data: b}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	fsys["gitea/"+recipes.WithdrawnFile] = &fstest.MapFile{Data: fmt.Appendf(nil,
		"withdrawn:\n  - {version: %q, revision: %d, date: 2026-12-08, reason: The image was replaced., action: Make new Gitea tokens.}\n", m.Version, m.Revision-1)}
	saved := catalogFS
	catalogFS = fsys
	t.Cleanup(func() { catalogFS = saved })
	return m
}

func TestToolUpgradeOffAWithdrawnRevision(t *testing.T) {
	m := withdrawnCatalog(t)
	f := installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, map[string]config.Installed{"gitea": {Version: m.Version, Revision: m.Revision - 1}})
	code, out, errOut := run(t, "upgrade", "gitea", "--config-dir", dir)
	if code != 0 {
		t.Fatalf("exit %d stdout %q stderr %q", code, out, errOut)
	}
	if strings.Join(f.ops.calls, ",") != "add gitea" {
		t.Fatalf("calls %v", f.ops.calls)
	}
	for _, want := range []string{
		fmt.Sprintf("gitea upgraded to %s (revision %d)", m.Version, m.Revision),
		fmt.Sprintf("gitea no longer runs version %s revision %d, which was withdrawn: The image was replaced. The upgrade alone may not be enough. What to do: Make new Gitea tokens.", m.Version, m.Revision-1),
	} {
		if !strings.Contains(out, want) {
			t.Errorf("upgrade lacks %q:\n%s", want, out)
		}
	}
}

func TestBundleNewerComparesVersionThenRevision(t *testing.T) {
	m := &bundles.Manifest{Version: "1.22.7", Revision: 1}
	for _, c := range []struct {
		rec  config.Installed
		want bool
	}{
		{config.Installed{Version: "1.22.6", Revision: 3}, true}, // a new version starts at revision 1
		{config.Installed{Version: "1.22.7", Revision: 1}, false},
		{config.Installed{Version: "1.22.8", Revision: 1}, false},
		{config.Installed{Revision: 0}, true}, // saved without a version: by revision
		{config.Installed{Revision: 1}, false},
	} {
		if got := bundleNewer(m, c.rec); got != c.want {
			t.Errorf("%+v: got %v", c.rec, got)
		}
	}
	w := &recipes.Withdrawal{Version: "1.22.6", Revision: 3, Date: "2026-12-08", Reason: "The image was replaced", Action: "Make new tokens"}
	if got := bundleWithdrawnWarning("gitea", w, m); got != "WARNING: gitea runs version 1.22.6 revision 3, which was withdrawn on 2026-12-08. Why: The image was replaced.\nWhat to do: Make new tokens.\nUpgrade it to version 1.22.7 revision 1 with: hatchyard upgrade gitea" {
		t.Errorf("warning %q", got)
	}
}

// An app whose recipe was taken out of the catalog is listed with a note.
func TestAppListNotesAnAppNotInCatalog(t *testing.T) {
	dir := t.TempDir()
	writeInstall(t, dir, nil)
	f := useFakeAppAPI(t)
	f.apps = []gateway.App{{ID: testAppID, Name: "flows", Recipe: "gone-recipe", RecipeVersion: "1.0.0", RecipeRevision: 1, Size: "small", State: "running", NotInCatalog: true}}
	code, out, _ := run(t, "app", "list", "--config-dir", dir)
	if code != 0 || !strings.Contains(out, "flows") || !strings.Contains(out, "gone-recipe 1.0.0 r1") ||
		!strings.Contains(out, "Note: flows (gone-recipe): This app is no longer in the catalog. It keeps running; you can remove it or keep it") ||
		!strings.Contains(out, "hatchyard app remove flows") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
}
