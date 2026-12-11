package console

import (
	"strings"
	"testing"
)

// Stats counts accounts, teams, orders by state, and email-named teams whose
// short name is not the one today's rule gives. Its text holds no names.
func TestStats(t *testing.T) {
	e := newEnv(t, "")
	a := e.addAccount("alice@example.com", "a long test password", false)
	e.addAccount("bob@example.org", "a long test password", false)
	now := ts(e.clock.Now())
	for i, state := range []string{"ready", "ready", "failed"} {
		if _, err := e.store.db.Exec(`INSERT INTO orders (id, account_id, team_id, name, state, token_expires_at, region, size, image, created_at, updated_at)
			VALUES (?, ?, ?, 'Box', ?, ?, 'nyc3', 's-2vcpu-4gb', 'ubuntu-24-04-x64', ?, ?)`,
			strings.Repeat(string(rune('a'+i)), 32), a, teamOf(t, e, a), state, now, now, now); err != nil {
			t.Fatal(err)
		}
	}
	// Give bob's team an old-style short name, as before migration 34.
	if _, err := e.store.db.Exec(`UPDATE teams SET short_name = 'bob-example-org' WHERE name = 'bob@example.org'`); err != nil {
		t.Fatal(err)
	}
	st, err := e.store.Stats()
	if err != nil {
		t.Fatal(err)
	}
	if st.Accounts != 2 || st.Teams != 2 || st.EmailTeams != 2 || st.EmailTeamsOldShortName != 1 {
		t.Errorf("stats = %+v", st)
	}
	if st.OrdersByState["ready"] != 2 || st.OrdersByState["failed"] != 1 {
		t.Errorf("orders = %v", st.OrdersByState)
	}
	text := st.String()
	for _, want := range []string{"ordered servers: 3\n", "  failed: 1\n", "  ready: 2\n", "short name not from the part before @: 1\n"} {
		if !strings.Contains(text, want) {
			t.Errorf("text lacks %q:\n%s", want, text)
		}
	}
	for _, private := range []string{"alice", "bob", "example"} {
		if strings.Contains(text, private) {
			t.Errorf("text holds %q:\n%s", private, text)
		}
	}
}
