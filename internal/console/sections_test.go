package console

import (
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

func TestSectionTableDrivesMarketplace(t *testing.T) {
	e, _ := healthEnv(t)
	seedMarketCount(t, e)
	secs, _ := e.store.Sections()
	if _, err := e.store.db.Exec(`UPDATE market_sections SET label = ? WHERE id = ?`, "Brand new name", secs[0].ID); err != nil {
		t.Fatal(err)
	}
	if body := e.browser("192.0.2.30").do("GET", "/marketplace", nil).Body.String(); !strings.Contains(body, "Brand new name") {
		t.Fatal("the new label is not on the marketplace")
	}
}
