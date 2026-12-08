package console

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/listing"
)

func TestSectionsSeeded(t *testing.T) {
	e, _ := healthEnv(t)
	secs, err := e.store.Sections()
	if err != nil {
		t.Fatal(err)
	}
	if len(secs) != 4+len(listing.Categories) {
		t.Fatalf("got %d sections", len(secs))
	}
	for i := 0; i < 4; i++ {
		if !secs[i].Shelf || secs[i].Rail {
			t.Errorf("section %d (%s) should be a shelf outside the rail", i, secs[i].Label)
		}
	}
	if secs[0].Label != "Hot this week" || secs[0].Rule != "hot" {
		t.Fatalf("first section is %+v", secs[0])
	}
	if c := secs[4]; c.Rule != "category" || c.Shelf || !c.Rail || c.Label != categoryLabel(listing.Categories[0]) || len(c.Categories) != 1 {
		t.Fatalf("first category section is %+v", c)
	}
}

func TestSectionsAdminOnly(t *testing.T) {
	e, a := healthEnv(t)
	// Like the Health page, the page does not show that it exists to anyone
	// who is not a site admin.
	if rec := e.browser("192.0.2.11").do("GET", "/admin/sections", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("signed out: %d", rec.Code)
	}
	u, _ := e.signedInBrowser("user@example.test", "192.0.2.12")
	if rec := u.do("GET", "/admin/sections", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("non-admin: %d", rec.Code)
	}
	if rec := u.do("POST", "/admin/sections/1/delete", url.Values{}); rec.Code == http.StatusSeeOther || rec.Code == http.StatusOK {
		t.Fatalf("non-admin delete: %d", rec.Code)
	}
	rec := a.do("GET", "/admin/sections", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin: %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{"Hot this week", "Move up", "Move down", "Delete", "Add section"} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	if strings.Contains(body, "style=") || strings.Contains(body, "<script") || strings.Contains(body, "<iframe") {
		t.Error("the page has a script, inline style or iframe")
	}
	for _, bad := range []string{"droplet", "bundle"} {
		if strings.Contains(strings.ToLower(body), bad) {
			t.Errorf("the page says %q", bad)
		}
	}
}

func TestSaveSectionRejectsUnknownCategory(t *testing.T) {
	e, _ := healthEnv(t)
	err := e.store.SaveSection(Section{Label: "Odd", Rule: "category", Categories: []string{"not-a-category"}, Rail: true})
	if err == nil {
		t.Fatal("an unknown category was accepted")
	}
	for _, sec := range []Section{
		{Label: "", Rule: "hot"},
		{Label: strings.Repeat("x", 41), Rule: "hot"},
		{Label: "Fine", Rule: "bogus"},
	} {
		if e.store.SaveSection(sec) == nil {
			t.Errorf("%+v was accepted", sec)
		}
	}
}

func TestSaveSectionRejectsUnknownPinned(t *testing.T) {
	e, a := healthEnv(t)
	tok := a.csrf("/admin/sections")
	rec := a.do("POST", "/admin/sections", url.Values{"csrf": {tok}, "label": {"Picks 2"}, "rule": {"picks"}, "pinned": {"app/no-such-app-anywhere"}})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "not an app or template") {
		t.Fatalf("unknown pinned: %d %s", rec.Code, rec.Body.String())
	}
	secs, _ := e.store.Sections()
	for _, s := range secs {
		if s.Label == "Picks 2" {
			t.Fatal("the section was saved")
		}
	}
}

func TestSectionsEditMoveDelete(t *testing.T) {
	e, a := healthEnv(t)
	tok := a.csrf("/admin/sections")
	secs, _ := e.store.Sections()
	first, second := secs[0], secs[1]

	// Rename, and an audit row follows.
	rec := a.do("POST", "/admin/sections", url.Values{"csrf": {tok}, "id": {itoa(first.ID)}, "label": {"Trending"}, "rule": {"hot"}, "shelf": {"1"}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("rename: %d %s", rec.Code, rec.Body.String())
	}
	var n int
	if err := e.store.db.QueryRow(`SELECT count(*) FROM audit WHERE action = 'marketplace_section_changed' AND detail = 'Trending'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("audit rows: %d %v", n, err)
	}
	// Move down swaps with the next one.
	if rec := a.do("POST", "/admin/sections/"+itoa(first.ID)+"/move", url.Values{"csrf": {tok}, "dir": {"down"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("move: %d", rec.Code)
	}
	secs, _ = e.store.Sections()
	if secs[0].ID != second.ID || secs[1].ID != first.ID || secs[1].Label != "Trending" {
		t.Fatalf("order after move: %+v", secs[:2])
	}
	// Moving the top one up does nothing.
	if err := e.store.MoveSection(secs[0].ID, true); err != nil {
		t.Fatal(err)
	}
	// Unknown ids are 404.
	for _, path := range []string{"/admin/sections/99999/move", "/admin/sections/99999/delete", "/admin/sections/x/delete"} {
		if rec := a.do("POST", path, url.Values{"csrf": {tok}}); rec.Code != http.StatusNotFound {
			t.Errorf("%s: %d", path, rec.Code)
		}
	}
	if rec := a.do("POST", "/admin/sections", url.Values{"csrf": {tok}, "id": {"99999"}, "label": {"Ghost"}, "rule": {"hot"}}); rec.Code != http.StatusNotFound {
		t.Errorf("update of an unknown id: %d", rec.Code)
	}
	// Delete.
	if rec := a.do("POST", "/admin/sections/"+itoa(first.ID)+"/delete", url.Values{"csrf": {tok}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("delete: %d", rec.Code)
	}
	secs, _ = e.store.Sections()
	if len(secs) != 3+len(listing.Categories) {
		t.Fatalf("after delete: %d sections", len(secs))
	}
	// A post without the token is refused.
	if rec := a.do("POST", "/admin/sections/"+itoa(second.ID)+"/delete", url.Values{}); rec.Code == http.StatusSeeOther {
		t.Fatal("a delete without a token went through")
	}
}

func TestSectionChangeShowsOnMarketplace(t *testing.T) {
	t.Skip("after Task 6")
	e, a := healthEnv(t)
	tok := a.csrf("/admin/sections")
	secs, _ := e.store.Sections()
	a.do("POST", "/admin/sections", url.Values{"csrf": {tok}, "id": {itoa(secs[0].ID)}, "label": {"Brand new name"}, "rule": {"hot"}, "shelf": {"1"}})
	if body := e.browser("192.0.2.30").do("GET", "/marketplace", nil).Body.String(); !strings.Contains(body, "Brand new name") {
		t.Fatal("the new label is not on the marketplace")
	}
}
