package console

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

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

// sectionRules are the rules a section may use, in the order the page lists
// them, with the words the admin page shows.
var sectionRules = []struct{ Rule, Label string }{
	{"hot", "Hot this week"},
	{"picks", "Staff picks"},
	{"used", "Most installed"},
	{"new", "Newest"},
	{"category", "A category"},
}

func validSectionRule(r string) bool {
	for _, x := range sectionRules {
		if x.Rule == r {
			return true
		}
	}
	return false
}

// CategoriesText is the categories as the admin page's field holds them.
func (s Section) CategoriesText() string { return strings.Join(s.Categories, ", ") }

// PinnedText is the pinned entries as the admin page's field holds them.
func (s Section) PinnedText() string { return strings.Join(s.Pinned, ", ") }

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

var errNoSection = errors.New("there is no such section")

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// Sections lists every section, in position order.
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

// checkSection says what is wrong with sec, in words for the admin.
func checkSection(sec Section) error {
	if n := utf8.RuneCountInString(sec.Label); n < 1 || n > 40 {
		return errors.New("The name must be 1 to 40 characters.")
	}
	if !validSectionRule(sec.Rule) {
		return errors.New("Pick one of the listed ways to choose apps.")
	}
	for _, c := range sec.Categories {
		if !listing.IsCategory(c) {
			return fmt.Errorf("%q is not a category. Use one of: %s.", c, strings.Join(listing.Categories, ", "))
		}
	}
	if sec.Rule == "category" && len(sec.Categories) == 0 {
		return errors.New("A category section needs at least one category.")
	}
	for _, p := range sec.Pinned {
		if strings.ContainsAny(p, ", \t\r\n") {
			return fmt.Errorf("%q is not an app or template name.", p)
		}
	}
	return nil
}

// SaveSection adds sec when its ID is 0 (at the end), and otherwise changes
// the section with that ID. Position is not changed here; use MoveSection.
func (s *Store) SaveSection(sec Section) error {
	if err := checkSection(sec); err != nil {
		return err
	}
	cats, pins := strings.Join(sec.Categories, ","), strings.Join(sec.Pinned, ",")
	if sec.ID == 0 {
		_, err := s.db.Exec(`INSERT INTO market_sections (label, position, rule, categories, pinned, shelf, rail)
			VALUES (?, (SELECT COALESCE(MAX(position), 0) + 1 FROM market_sections), ?, ?, ?, ?, ?)`,
			sec.Label, sec.Rule, cats, pins, b2i(sec.Shelf), b2i(sec.Rail))
		return err
	}
	res, err := s.db.Exec(`UPDATE market_sections SET label = ?, rule = ?, categories = ?, pinned = ?, shelf = ?, rail = ? WHERE id = ?`,
		sec.Label, sec.Rule, cats, pins, b2i(sec.Shelf), b2i(sec.Rail), sec.ID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errNoSection
	}
	return nil
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// MoveSection swaps the section with its neighbour above (up) or below. At
// either end it does nothing.
func (s *Store) MoveSection(id int64, up bool) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var pos int
	if err := tx.QueryRow(`SELECT position FROM market_sections WHERE id = ?`, id).Scan(&pos); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return errNoSection
		}
		return err
	}
	q := `SELECT id, position FROM market_sections WHERE position > ? ORDER BY position, id LIMIT 1`
	if up {
		q = `SELECT id, position FROM market_sections WHERE position < ? ORDER BY position DESC, id DESC LIMIT 1`
	}
	var other int64
	var opos int
	if err := tx.QueryRow(q, pos).Scan(&other, &opos); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	if _, err := tx.Exec(`UPDATE market_sections SET position = ? WHERE id = ?`, opos, id); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE market_sections SET position = ? WHERE id = ?`, pos, other); err != nil {
		return err
	}
	return tx.Commit()
}

// DeleteSection removes a section.
func (s *Store) DeleteSection(id int64) error {
	res, err := s.db.Exec(`DELETE FROM market_sections WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errNoSection
	}
	return nil
}

func (s *Store) section(id int64) (Section, bool, error) {
	all, err := s.Sections()
	if err != nil {
		return Section{}, false, err
	}
	for _, sec := range all {
		if sec.ID == id {
			return sec, true, nil
		}
	}
	return Section{}, false, nil
}

func (s *Server) sectionsRender(w http.ResponseWriter, r *http.Request, status int, problem string) {
	st := stateOf(r)
	secs, err := s.store.Sections()
	if err != nil {
		s.log.ErrorContext(r.Context(), "the marketplace sections could not be read", "err", err)
		s.message(w, http.StatusInternalServerError, "Something went wrong", "The sections could not be read. Try again in a moment.")
		return
	}
	s.render(w, status, "admin_sections", page{Title: "Marketplace sections", Account: st.account, CSRF: st.session.CSRF,
		Sections: secs, Error: problem})
}

func (s *Server) sectionsPage(w http.ResponseWriter, r *http.Request) {
	s.sectionsRender(w, r, http.StatusOK, "")
}

func (s *Server) sectionNotFound(w http.ResponseWriter) {
	s.message(w, http.StatusNotFound, "Section not found", "There is no such section. Go back to the sections page and try again.")
}

func sectionID(r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	return id, err == nil && id > 0
}

// sectionSave is POST /admin/sections: a new section when no id is sent,
// otherwise a change to that section.
func (s *Server) sectionSave(w http.ResponseWriter, r *http.Request) {
	st := stateOf(r)
	sec := Section{
		Label:      strings.TrimSpace(r.PostFormValue("label")),
		Rule:       r.PostFormValue("rule"),
		Categories: splitList(r.PostFormValue("categories")),
		Pinned:     splitList(r.PostFormValue("pinned")),
		Shelf:      r.PostFormValue("shelf") != "",
		Rail:       r.PostFormValue("rail") != "",
	}
	if raw := r.PostFormValue("id"); raw != "" {
		id, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || id <= 0 {
			s.sectionNotFound(w)
			return
		}
		if _, ok, err := s.store.section(id); err != nil || !ok {
			if err != nil {
				s.log.ErrorContext(r.Context(), "a marketplace section could not be read", "err", err)
			}
			s.sectionNotFound(w)
			return
		}
		sec.ID = id
	}
	for _, p := range sec.Pinned {
		if _, ok := s.entryIndex[p]; !ok {
			s.sectionsRender(w, r, http.StatusBadRequest, fmt.Sprintf("%q is not an app or template in the marketplace. Write each one as kind/name, such as app/example.", p))
			return
		}
	}
	if err := s.store.SaveSection(sec); err != nil {
		if checkSection(sec) != nil {
			s.sectionsRender(w, r, http.StatusBadRequest, err.Error())
			return
		}
		s.log.ErrorContext(r.Context(), "a marketplace section could not be saved", "err", err)
		s.message(w, http.StatusInternalServerError, "Something went wrong", "The section was not saved. Try again in a moment.")
		return
	}
	s.audit(st.account.ID, "marketplace_section_changed", sec.Label)
	http.Redirect(w, r, "/admin/sections", http.StatusSeeOther)
}

func (s *Server) sectionMove(w http.ResponseWriter, r *http.Request) {
	id, ok := sectionID(r)
	if !ok {
		s.sectionNotFound(w)
		return
	}
	sec, found, err := s.store.section(id)
	if err != nil || !found {
		s.sectionNotFound(w)
		return
	}
	if err := s.store.MoveSection(id, r.PostFormValue("dir") == "up"); err != nil {
		if errors.Is(err, errNoSection) {
			s.sectionNotFound(w)
			return
		}
		s.log.ErrorContext(r.Context(), "a marketplace section could not be moved", "err", err)
		s.message(w, http.StatusInternalServerError, "Something went wrong", "The section was not moved. Try again in a moment.")
		return
	}
	s.audit(stateOf(r).account.ID, "marketplace_section_changed", sec.Label)
	http.Redirect(w, r, "/admin/sections", http.StatusSeeOther)
}

func (s *Server) sectionDelete(w http.ResponseWriter, r *http.Request) {
	id, ok := sectionID(r)
	if !ok {
		s.sectionNotFound(w)
		return
	}
	sec, found, err := s.store.section(id)
	if err != nil || !found {
		s.sectionNotFound(w)
		return
	}
	if err := s.store.DeleteSection(id); err != nil {
		if errors.Is(err, errNoSection) {
			s.sectionNotFound(w)
			return
		}
		s.log.ErrorContext(r.Context(), "a marketplace section could not be deleted", "err", err)
		s.message(w, http.StatusInternalServerError, "Something went wrong", "The section was not deleted. Try again in a moment.")
		return
	}
	s.audit(stateOf(r).account.ID, "marketplace_section_changed", sec.Label)
	http.Redirect(w, r, "/admin/sections", http.StatusSeeOther)
}
