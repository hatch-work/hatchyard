package console

import (
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// A team's short name: the team_short_name claim apps get (spec §4.2), made
// from the team's name with Hatch's org-name rules (its orgSlug), so a team
// keeps the same short name in both. Each team has one, unique.
//
// Short names are permanent once issued: apps store them (Hatch uses one as
// the org name in repository and preview addresses). Nothing may change a
// team's short name after it is set, not even renaming the team. The one
// exception is the migration that re-derives email-named teams' short names
// (rederiveEmailShortNames), run once before the first app was registered
// (2026-12-10), and the import's take-over of an account's own team for a
// company (adoptTeam in import.go), which sets the company's short name on
// that team only when its short name was never issued to a sign-in client:
// no member of the team has a row in oauth_grants or oauth_access_tokens
// (oauth_codes and oauth_refresh_tokens hang off a grant), checked by
// shortNameIssued. Otherwise the team keeps its short name, with one
// opt-in exception: `hatchyard console import --rename-issued`
// (ImportOptions.RenameIssued) lets a team taken over in that same run
// replace an issued short name with the file's, only when no other team
// holds the file's, never for a team already mapped to a company or made
// by the import, and only together with revoking every member's app grants
// with their tokens and codes (endTeamSignIns), so the next sign-in carries
// the new name. Never add another.

const (
	// shortNameBase is the longest a short name made from a team's name is,
	// before any -2, -3 suffix.
	shortNameBase = 32
	// maxShortName is the longest a short name is, suffix included (the
	// slugRE bound).
	maxShortName = 40
	// maxShortNameTries bounds the search for a free suffix.
	maxShortNameTries = 100000
)

// shortNameFor is name as a short name: accents taken off (NFKD, combining
// marks dropped), lower case, each run of anything but a-z and 0-9 one
// dash, no dash at either end, at most 32 characters. Shorter than 3, it
// becomes "<it>-co", or "company-co" when nothing is left.
func shortNameFor(name string) string {
	var b strings.Builder
	dash := false
	for _, r := range norm.NFKD.String(name) {
		if unicode.Is(unicode.Mn, r) {
			continue
		}
		r = unicode.ToLower(r)
		if 'a' <= r && r <= 'z' || '0' <= r && r <= '9' {
			b.WriteRune(r)
			dash = false
			continue
		}
		if !dash {
			b.WriteByte('-')
			dash = true
		}
	}
	s := strings.Trim(b.String(), "-")
	if len(s) > shortNameBase {
		s = strings.TrimRight(s[:shortNameBase], "-")
	}
	if len(s) < 3 {
		if s == "" {
			s = "company"
		}
		s = strings.TrimLeft(s+"-co", "-")
	}
	return s
}

// validShortName reports whether s is a well-formed short name: the shape
// of a client id (slugRE) with no two dashes together.
func validShortName(s string) bool {
	return slugRE.MatchString(s) && !strings.Contains(s, "--")
}

// teamShortNameBase is the short name a team called name starts from. A
// team named after an email address (as a team made without a name is)
// uses only the part before "@", so alice@example.com gives "alice";
// any other name is used whole.
func teamShortNameBase(name string) string {
	if local, ok := emailLocalPart(name); ok {
		return shortNameFor(local)
	}
	return shortNameFor(name)
}

// emailLocalPart is the part of name before its last "@", when name is an
// email address the console would accept.
func emailLocalPart(name string) (string, bool) {
	at := strings.LastIndexByte(name, '@')
	if at < 0 || !validEmail(name) {
		return "", false
	}
	return name[:at], true
}

// assignShortName gives team teamID the first free of base, base-2,
// base-3, …, where base is teamShortNameBase(name), cut so the suffix keeps it
// within 40 characters. It runs inside tx, so two new teams with one name
// cannot take the same short name (the unique index would refuse it).
func assignShortName(tx *sql.Tx, teamID int64, name string) error {
	base := teamShortNameBase(name)
	for n := 1; n <= maxShortNameTries; n++ {
		candidate := base
		if n > 1 {
			suffix := "-" + strconv.Itoa(n)
			stem := base
			if len(stem)+len(suffix) > maxShortName {
				stem = strings.TrimRight(stem[:maxShortName-len(suffix)], "-")
			}
			candidate = stem + suffix
		}
		var taken int
		err := tx.QueryRow(`SELECT 1 FROM teams WHERE short_name = ?`, candidate).Scan(&taken)
		if err == nil {
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		_, err = tx.Exec(`UPDATE teams SET short_name = ? WHERE id = ?`, candidate, teamID)
		return err
	}
	return fmt.Errorf("team %d: no free short name for %q", teamID, base)
}

// fillShortNames gives every team without a short name one, in id order
// (so the oldest team of a name keeps it plain). OpenStore runs it after
// the migrations: teams made before short names existed get theirs here.
func (s *Store) fillShortNames() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.Query(`SELECT id, name FROM teams WHERE short_name IS NULL ORDER BY id`)
	if err != nil {
		return err
	}
	type team struct {
		id   int64
		name string
	}
	var todo []team
	for rows.Next() {
		var t team
		if err := rows.Scan(&t.id, &t.name); err != nil {
			rows.Close()
			return err
		}
		todo = append(todo, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(todo) == 0 {
		return nil
	}
	for _, t := range todo {
		if err := assignShortName(tx, t.id, t.name); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// rederiveEmailShortNames is the one-time migration (2026-12-10, before any
// app was registered) that gives email-named teams their short names by
// the local-part rule. It frees all of theirs first, then assigns them in
// team-id order, so suffixes are deterministic and no team collides with
// its own old name. Teams with other names keep theirs. It runs inside the
// migration's transaction.
func rederiveEmailShortNames(tx *sql.Tx) error {
	rows, err := tx.Query(`SELECT id, name FROM teams ORDER BY id`)
	if err != nil {
		return err
	}
	type team struct {
		id   int64
		name string
	}
	var todo []team
	for rows.Next() {
		var t team
		if err := rows.Scan(&t.id, &t.name); err != nil {
			rows.Close()
			return err
		}
		if _, ok := emailLocalPart(t.name); ok {
			todo = append(todo, t)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, t := range todo {
		if _, err := tx.Exec(`UPDATE teams SET short_name = NULL WHERE id = ?`, t.id); err != nil {
			return err
		}
	}
	for _, t := range todo {
		if err := assignShortName(tx, t.id, t.name); err != nil {
			return err
		}
	}
	return nil
}
