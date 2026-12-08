package console

import (
	"fmt"
	"strings"

	"github.com/hatch-work/hatchyard/internal/listing"
)

// Section is one entry of the marketplace's Browse rail or one shelf on its
// landing page. Rule picks how its apps are chosen.
type Section struct {
	ID         int64
	Label      string
	Position   int
	Rule       string
	Categories []string
	Pinned     []string
	Shelf      bool
	Rail       bool
}

// sectionsMigration creates the sections table and seeds the four landing
// shelves and one Browse entry per category. Labels and categories are fixed
// words from this binary, never user input.
func sectionsMigration() string {
	var b strings.Builder
	b.WriteString(`
CREATE TABLE market_sections (
  id INTEGER PRIMARY KEY,
  label TEXT NOT NULL,
  position INTEGER NOT NULL,
  rule TEXT NOT NULL CHECK (rule IN ('hot','picks','used','new','category')),
  categories TEXT NOT NULL DEFAULT '',
  pinned TEXT NOT NULL DEFAULT '',
  shelf INTEGER NOT NULL DEFAULT 0,
  rail INTEGER NOT NULL DEFAULT 1
);
INSERT INTO market_sections (label, position, rule, shelf, rail) VALUES
  ('Hot this week', 1, 'hot', 1, 0),
  ('Staff picks', 2, 'picks', 1, 0),
  ('Most installed', 3, 'used', 1, 0),
  ('New this month', 4, 'new', 1, 0);
`)
	for i, c := range listing.Categories {
		fmt.Fprintf(&b, "INSERT INTO market_sections (label, position, rule, categories, shelf, rail) VALUES ('%s', %d, 'category', '%s', 0, 1);\n",
			strings.ReplaceAll(categoryLabel(c), "'", "''"), i+5, c)
	}
	return b.String()
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// Sections lists every section, in position order. The table is the source:
// nothing in the console writes it, so rows change by migration or directly in
// the database.
func (s *Store) Sections() ([]Section, error) {
	rows, err := s.db.Query(`SELECT id, label, position, rule, categories, pinned, shelf, rail FROM market_sections ORDER BY position, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Section
	for rows.Next() {
		var sec Section
		var cats, pins string
		var shelf, rail int
		if err := rows.Scan(&sec.ID, &sec.Label, &sec.Position, &sec.Rule, &cats, &pins, &shelf, &rail); err != nil {
			return nil, err
		}
		sec.Categories, sec.Pinned = splitList(cats), splitList(pins)
		sec.Shelf, sec.Rail = shelf != 0, rail != 0
		out = append(out, sec)
	}
	return out, rows.Err()
}
