package console

import (
	"strings"
	"testing"
)

func TestShortNameRules(t *testing.T) {
	cases := map[string]string{
		"Riverside Studio":                 "riverside-studio",
		"Example Bakery":                   "example-bakery",
		"Café Olé":                         "cafe-ole",
		"!!!":                              "company-co",
		"日本":                               "company-co",
		"ab":                               "ab-co",
		"a":                                "a-co",
		"":                                 "company-co",
		"alice@example.test":               "alice-example-test",
		"  --Two  -- Spaces--":             "two-spaces",
		"Ｆｕｌｌ Ｗｉｄｔｈ":                       "full-width",
		strings.Repeat("a", 200):           strings.Repeat("a", 32),
		strings.Repeat("a", 31) + " b":     strings.Repeat("a", 31),
		strings.Repeat("ab", 15) + "a-bcd": strings.Repeat("ab", 15) + "a",
		strings.Repeat("ab", 15) + "-bcd":  strings.Repeat("ab", 15) + "-b",
		"Ünïcödé Ltd.":                     "unicode-ltd",
		"x" + strings.Repeat("é", 50) + " Corporation": "x" + strings.Repeat("e", 31),
	}
	for in, want := range cases {
		if got := shortNameFor(in); got != want || !validShortName(got) {
			t.Errorf("%q → %q (valid %v), want %q", in, got, validShortName(got), want)
		}
	}
	for _, bad := range []string{"ab", "a--b", "-abc", "abc-", "ABC", strings.Repeat("a", 41), "a b c"} {
		if validShortName(bad) {
			t.Errorf("%q is valid", bad)
		}
	}
	if !validShortName(strings.Repeat("a", 40)) {
		t.Error("40 characters is not valid")
	}
}

// Review Focus 3: each email-named team gets a short name from its local
// part, two teams with one name get distinct short names, and a
// database whose teams have none gets them when it is opened.
func TestShortNamesUniqueAndBackfilled(t *testing.T) {
	e := newEnv(t, "")
	a := e.addAccount("bakery@example.test", "a long test password", false)
	b := e.addAccount("bakery.example@test", "a long test password", false)
	ma, _ := e.store.MembershipOf(a)
	mb, _ := e.store.MembershipOf(b)
	if ma.TeamShortName != "bakery" || mb.TeamShortName != "bakery-example" {
		t.Fatalf("short names %q %q", ma.TeamShortName, mb.TeamShortName)
	}

	// Two teams called "Example Bakery", and one whose name fills the
	// whole length, made before short names: OpenStore gives them out in
	// id order.
	path := freshStorePath(t)
	st, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("z", 32)
	for _, name := range []string{"Example Bakery", "Example Bakery", long, long + "!", "Riverside"} {
		if _, err := st.db.Exec(`INSERT INTO teams (name, created_at) VALUES (?, ?)`, name, ts(e.clock.Now())); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.db.Exec(`UPDATE teams SET short_name = NULL`); err != nil {
		t.Fatal(err)
	}
	// A team that already has the plain name keeps it; the backfill goes
	// around it.
	if _, err := st.db.Exec(`UPDATE teams SET short_name = 'riverside' WHERE name = 'Example Bakery' AND id = (SELECT max(id) FROM teams WHERE name = 'Example Bakery')`); err != nil {
		t.Fatal(err)
	}
	st.Close()
	st, err = OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	teams, err := st.AllTeams()
	if err != nil {
		t.Fatal(err)
	}
	got := map[int64]string{}
	seen := map[string]bool{}
	for _, tm := range teams {
		if !validShortName(tm.ShortName) || seen[tm.ShortName] || len(tm.ShortName) > 40 {
			t.Errorf("team %d %q: short name %q", tm.ID, tm.Name, tm.ShortName)
		}
		seen[tm.ShortName] = true
		got[tm.ID] = tm.ShortName
	}
	want := []string{"example-bakery", "riverside", long, long + "-2", "riverside-2"}
	for i, w := range want {
		if got[int64(i+1)] != w {
			t.Errorf("team %d: %q, want %q", i+1, got[int64(i+1)], w)
		}
	}
	tm, err := st.Team(1)
	if err != nil || tm.ShortName != "example-bakery" {
		t.Errorf("Team(1): %+v %v", tm, err)
	}
}

func TestShortNameTakesTheNextFreeSuffix(t *testing.T) {
	e := newEnv(t, "")
	tx, err := e.store.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	base := strings.Repeat("q", 32)
	// base, base-2 … base-11 are taken.
	for i, sn := range []string{base, base + "-2", base + "-3", base + "-4", base + "-5", base + "-6", base + "-7", base + "-8", base + "-9", base + "-10", base + "-11"} {
		if _, err := tx.Exec(`INSERT INTO teams (name, created_at, short_name) VALUES (?, ?, ?)`, "t"+string(rune('a'+i)), ts(e.clock.Now()), sn); err != nil {
			t.Fatal(err)
		}
	}
	res, err := tx.Exec(`INSERT INTO teams (name, created_at) VALUES (?, ?)`, base, ts(e.clock.Now()))
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	if err := assignShortName(tx, id, base); err != nil {
		t.Fatal(err)
	}
	var got string
	if err := tx.QueryRow(`SELECT short_name FROM teams WHERE id = ?`, id).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != base+"-12" || !validShortName(got) {
		t.Fatalf("got %q", got)
	}
}
