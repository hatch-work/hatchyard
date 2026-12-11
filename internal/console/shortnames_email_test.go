package console

import "testing"

// A team named after an email address takes its short name from the part
// before "@"; any other name is used whole.
func TestTeamShortNameBase(t *testing.T) {
	cases := map[string]string{
		"alice@example.com":       "alice",
		"a@example.com":           "a-co",
		"jose.maria@example.org":  "jose-maria",
		"józef.öberg@example.com": "jozef-oberg",
		"Riverside Studio":        "riverside-studio",
		"Example @ Bakery":        "example-bakery",
		"not an email@":           "not-an-email",
		"bakery.example@test":     "bakery-example",
	}
	for in, want := range cases {
		if got := teamShortNameBase(in); got != want || !validShortName(got) {
			t.Errorf("%q → %q, want %q", in, got, want)
		}
	}
}

func TestEmailTeamsShortNames(t *testing.T) {
	e := newEnv(t, "")
	a := e.addAccount("alice@example.com", "a long test password", false)
	b := e.addAccount("alice@example.org", "a long test password", false)
	c := e.addAccount("a@example.test", "a long test password", false)
	for id, want := range map[int64]string{a: "alice", b: "alice-2", c: "a-co"} {
		m, err := e.store.MembershipOf(id)
		if err != nil || m.TeamShortName != want {
			t.Errorf("account %d: short name %q (%v), want %q", id, m.TeamShortName, err, want)
		}
	}
}

// The one-time migration re-derives the short names of email-named teams,
// in team-id order, and leaves every other team's alone.
func TestMigrationRederivesEmailShortNames(t *testing.T) {
	path := freshStorePath(t)
	st, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	// Short names as the old rule gave them. Team 4 ("Alice") already holds
	// "alice", so the email teams go around it; team 3 shows a team cannot
	// collide with its own old name.
	for _, row := range [][2]string{
		{"bob@example.com", "bob-example-com"},
		{"Example Bakery", "example-bakery"},
		{"alice@example.org", "alice-example-org"},
		{"Alice", "alice"},
		{"alice@example.com", "alice-example-com"},
		{"x@example.com", "bob"},
	} {
		if _, err := st.db.Exec(`INSERT INTO teams (name, created_at, short_name) VALUES (?, ?, ?)`, row[0], ts(parseTS("")), row[1]); err != nil {
			t.Fatal(err)
		}
	}
	// Run migration 34's step again, alone, as migrate would: setting the
	// version back would replay every later migration too.
	step := migrationSteps[34]
	if step == nil {
		t.Fatal("migration 34 has no Go step")
	}
	tx, err := st.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := step(tx); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	st.Close()
	st, err = OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	want := []string{"bob", "example-bakery", "alice-2", "alice", "alice-3", "x-co"}
	for i, w := range want {
		tm, err := st.Team(int64(i + 1))
		if err != nil || tm.ShortName != w {
			t.Errorf("team %d: %q (%v), want %q", i+1, tm.ShortName, err, w)
		}
	}
}

// Short names are permanent: renaming a team, then reopening the store
// (migrations and backfill), leaves its short name as it was.
func TestRenameKeepsShortName(t *testing.T) {
	path := freshStorePath(t)
	st, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	id, err := st.CreateAccount("carol@example.com", "hash", false, parseTS(""))
	if err != nil {
		t.Fatal(err)
	}
	m, err := st.MembershipOf(id)
	if err != nil || m.TeamShortName != "carol" {
		t.Fatalf("short name %q (%v)", m.TeamShortName, err)
	}
	for _, name := range []string{"Example Bakery", "dave@example.org"} {
		if _, err := st.db.Exec(`UPDATE teams SET name = ? WHERE id = ?`, name, m.TeamID); err != nil {
			t.Fatal(err)
		}
		st.Close()
		if st, err = OpenStore(path); err != nil {
			t.Fatal(err)
		}
		tm, err := st.Team(m.TeamID)
		if err != nil || tm.ShortName != "carol" {
			t.Errorf("after rename to %q: short name %q (%v)", name, tm.ShortName, err)
		}
	}
	st.Close()
}
