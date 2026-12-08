package catalog_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/catalog"
	"github.com/hatch-work/hatchyard/internal/listing"
	"github.com/hatch-work/hatchyard/internal/recipes"
)

var (
	shaA = strings.Repeat("a", 64)
	shaB = strings.Repeat("b", 64)
)

func TestUpdate(t *testing.T) {
	scan := &listing.Scan{Scanner: "trivy", High: 1}
	entry := catalog.Entry{Kind: catalog.KindApp, Name: "app", Version: "2.5.13", Revision: 2, SHA256: shaA, SecurityFix: true, Scan: scan}
	cases := []struct {
		name     string
		entry    catalog.Entry
		version  string
		revision int
		sha      string
		kind     catalog.UpdateKind // "" means no update
		tampered bool
	}{
		{"up to date", entry, "2.5.13", 2, shaA, "", false},
		{"up to date, sha in capitals", entry, "2.5.13", 2, strings.ToUpper(shaA), "", false},
		{"recipe fix", entry, "2.5.13", 1, shaB, catalog.UpdateRevision, false},
		{"patch", entry, "2.5.12", 5, shaB, catalog.UpdatePatch, false},
		{"minor", entry, "2.4.20", 1, shaB, catalog.UpdateMinor, false},
		{"major", entry, "1.23.4", 3, shaB, catalog.UpdateMajor, false},
		{"two parts against three", entry, "2.5", 9, shaB, catalog.UpdatePatch, false},
		{"v prefix is the same version", entry, "v2.5.13", 1, shaB, catalog.UpdateRevision, false},
		{"installed is newer", entry, "2.6.0", 1, shaB, "", false},
		{"installed has a later revision", entry, "2.5.13", 3, shaB, "", false},
		// The same version and revision with other contents is never an
		// update.
		{"same version, other contents", entry, "2.5.13", 2, shaB, "", true},
		{"same version, unknown contents", entry, "2.5.13", 2, "", "", false},
		{"word versions, the same", catalog.Entry{Version: "latest", Revision: 2, SHA256: shaA}, "latest", 1, shaB, catalog.UpdateRevision, false},
		{"word versions differ", catalog.Entry{Version: "bookworm", Revision: 1, SHA256: shaA}, "bullseye", 4, shaB, catalog.UpdateMajor, false},
		{"word against number", catalog.Entry{Version: "2.0.0", Revision: 1, SHA256: shaA}, "nightly", 1, shaB, catalog.UpdateMajor, false},
		{"revoked offers nothing", catalog.Entry{Version: "3.0.0", Revision: 1, Revoked: &catalog.Revoked{Action: "stop"}}, "2.0.0", 1, shaB, "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			u, err := c.entry.Update(c.version, c.revision, c.sha)
			if c.tampered {
				if !errors.Is(err, catalog.ErrTampered) || u != nil {
					t.Fatalf("got %+v, %v; want tampering", u, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if c.kind == "" {
				if u != nil {
					t.Fatalf("update %+v, want none", u)
				}
				return
			}
			if u == nil || u.Kind != c.kind {
				t.Fatalf("update %+v, want kind %s", u, c.kind)
			}
			if u.ToVersion != c.entry.Version || u.ToRevision != c.entry.Revision || u.Security != c.entry.SecurityFix || u.Scan != c.entry.Scan {
				t.Errorf("update %+v does not describe the entry", u)
			}
		})
	}
}

func TestUpdateReadFirst(t *testing.T) {
	cases := []struct {
		kind  catalog.UpdateKind
		notes string
		want  bool
	}{
		{catalog.UpdateRevision, "", false},
		{catalog.UpdatePatch, "", false},
		{catalog.UpdateMinor, "", false},
		{catalog.UpdateMajor, "", true},
		{catalog.UpdatePatch, "Take a backup first.", true},
	}
	for _, c := range cases {
		if got := (&catalog.Update{Kind: c.kind, Notes: c.notes}).ReadFirst(); got != c.want {
			t.Errorf("%s with notes %q: %v", c.kind, c.notes, got)
		}
	}
	e := catalog.Entry{Version: "1.0.0", Revision: 2, UpgradeNotes: "Take a backup first."}
	u, err := e.Update("1.0.0", 1, "")
	if err != nil || u == nil || u.Notes != e.UpgradeNotes || !u.ReadFirst() {
		t.Fatalf("%+v, %v", u, err)
	}
}

func TestNewest(t *testing.T) {
	app := func(version string, revision int, origin catalog.Origin) catalog.Entry {
		return catalog.Entry{Kind: catalog.KindApp, Name: "app", Version: version, Revision: revision, Origin: origin}
	}
	revoked := app("9.0.0", 1, catalog.OriginIndex)
	revoked.Revoked = &catalog.Revoked{Action: "warn"}
	entries := []catalog.Entry{
		app("1.2.0", 3, catalog.OriginIndex),
		app("1.10.0", 1, catalog.OriginIndex),
		app("1.10.0", 2, catalog.OriginIndex),
		app("1.9.9", 9, catalog.OriginIndex),
		revoked,
		app("5.0.0", 1, catalog.OriginShipped),
		{Kind: catalog.KindTemplate, Name: "app", Version: "8.0.0", Revision: 1, Origin: catalog.OriginIndex},
		{Kind: catalog.KindApp, Name: "other", Version: "8.0.0", Revision: 1, Origin: catalog.OriginIndex},
	}
	n := catalog.Newest(entries, catalog.KindApp, "app", catalog.OriginIndex)
	if n == nil || n.Version != "1.10.0" || n.Revision != 2 {
		t.Fatalf("newest %+v, want 1.10.0 revision 2", n)
	}
	if n := catalog.Newest(entries, catalog.KindApp, "app", catalog.OriginShipped); n == nil || n.Version != "5.0.0" {
		t.Fatalf("newest shipped %+v", n)
	}
	if n := catalog.Newest(entries, catalog.KindApp, "app", catalog.OriginTeam); n != nil {
		t.Fatalf("newest from a team %+v, want none", n)
	}
	// Versions that are not numbers: the later one listed wins.
	words := []catalog.Entry{app("bullseye", 1, catalog.OriginIndex), app("bookworm", 1, catalog.OriginIndex)}
	if n := catalog.Newest(words, catalog.KindApp, "app", catalog.OriginIndex); n == nil || n.Version != "bookworm" {
		t.Fatalf("newest of words %+v", n)
	}
}

// The shipped catalog offers an installed app its newer revision, as the
// gateway records apps.
func TestShippedUpdate(t *testing.T) {
	all, err := catalog.LoadShipped(recipes.BuiltinTypes)
	if err != nil {
		t.Fatal(err)
	}
	pg := catalog.Newest(all, catalog.KindApp, "postgres", catalog.OriginShipped)
	if pg == nil {
		t.Fatal("no postgres")
	}
	if u, err := pg.Update(pg.Version, pg.Revision, pg.SHA256); u != nil || err != nil {
		t.Errorf("the same postgres: %+v, %v", u, err)
	}
	if pg.Revision > 1 {
		if u, err := pg.Update(pg.Version, pg.Revision-1, shaB); err != nil || u == nil || u.Kind != catalog.UpdateRevision {
			t.Errorf("an older revision: %+v, %v", u, err)
		}
	}
	if u, err := pg.Update(pg.Version, pg.Revision, shaB); !errors.Is(err, catalog.ErrTampered) || u != nil {
		t.Errorf("other contents: %+v, %v", u, err)
	}
}
