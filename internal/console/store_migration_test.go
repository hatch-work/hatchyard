package console

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Ask was removed. A database made while it was there, with rows in every
// one of its tables, migrates cleanly: the tables and their indexes are
// gone and everything else stays.
func TestAskRemovalMigrationDropsItsTables(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", path+"?_pragma=foreign_keys(ON)")
	if err != nil {
		t.Fatal(err)
	}
	// The migration that drops Ask's tables is the 19th: build the
	// database as it was before it.
	const prev = 18
	for _, m := range migrations[:prev] {
		if _, err := db.Exec(m); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`UPDATE schema_version SET version = ?`, prev); err != nil {
		t.Fatal(err)
	}
	askObjects := func(db *sql.DB) []string {
		t.Helper()
		rows, err := db.Query(`SELECT type || ' ' || name FROM sqlite_master WHERE name LIKE 'ask\_%' ESCAPE '\' ORDER BY name`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				t.Fatal(err)
			}
			out = append(out, s)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}
	tables := 0
	for _, o := range askObjects(db) {
		if strings.HasPrefix(o, "table ") {
			tables++
		}
	}
	if tables != 10 {
		t.Fatalf("the old database has %d of Ask's tables, want 10: %v", tables, askObjects(db))
	}

	in := strings.Repeat("a", 32)
	conv, turn, art, goal := strings.Repeat("c", 32), strings.Repeat("d", 32), strings.Repeat("e", 32), strings.Repeat("f", 32)
	now := ts(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO accounts (id, email, password_hash, admin, created_at) VALUES (3, 'old.admin@example.test', 'h3', 1, ?)`, []any{now}},
		{`INSERT INTO teams (id, name, created_at) VALUES (3, 'Old team', ?)`, []any{now}},
		{`INSERT INTO memberships (team_id, account_id, role, created_at) VALUES (3, 3, 'admin', ?)`, []any{now}},
		{`INSERT INTO installs (id, account_id, team_id, name, url, install_id, sealed_key, created_at) VALUES (?, 3, 3, 'Box', 'https://a.example.test', 'gw-a', X'0a0b', ?)`, []any{in, now}},
		{`INSERT INTO ask_agents (team_id, agent_id, agent_version, environment_id, config_version, cred_id, cred_version, check_state, created_at, updated_at)
			VALUES (3, 'agent', 1, 'env', 1, 'cred', 1, 'ok', ?, ?)`, []any{now, now}},
		{`INSERT INTO ask_settings (team_id, monthly_cap_cents, updated_at) VALUES (3, 1000, ?)`, []any{now}},
		{`INSERT INTO ask_bundles (install_id, bundle, enabled_at) VALUES (?, 'uptime-kuma', ?)`, []any{in, now}},
		{`INSERT INTO ask_conversations (id, team_id, account_id, title, created_at, updated_at) VALUES (?, 3, 3, 'Builds', ?, ?)`, []any{conv, now, now}},
		{`INSERT INTO ask_turns (id, conversation_id, idx, question, state, started_at) VALUES (?, ?, 0, 'Which builds failed?', 'done', ?)`, []any{turn, conv, now}},
		{`INSERT INTO ask_artifacts (id, team_id, conversation_id, turn_id, account_id, kind, name, size, sha256, file_id, body, created_at, expires_at)
			VALUES (?, 3, ?, ?, 3, 'html', 'report.html', 4, 'x', 'file', X'00', ?, ?)`, []any{art, conv, turn, now, now}},
		{`INSERT INTO ask_events (team_id, conversation_id, artifact_id, account_id, kind, at) VALUES (3, ?, ?, 3, 'opened', ?)`, []any{conv, art, now}},
		{`INSERT INTO ask_feedback (turn_id, account_id, team_id, rating, at) VALUES (?, 3, 3, 1, ?)`, []any{turn, now}},
		{`INSERT INTO ask_goals (id, team_id, account_id, title, question, want, created_at, updated_at) VALUES (?, 3, 3, 'Builds', 'Which builds failed?', 'html', ?, ?)`, []any{goal, now, now}},
		{`INSERT INTO ask_readings (conversation_id, goal_id, name, value, at) VALUES (?, ?, 'failed', 2, ?)`, []any{conv, goal, now}},
	} {
		if _, err := db.Exec(q.sql, q.args...); err != nil {
			t.Fatalf("%s: %v", q.sql, err)
		}
	}
	db.Close()

	st, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var version int
	if err := st.db.QueryRow(`SELECT version FROM schema_version`).Scan(&version); err != nil || version != len(migrations) {
		t.Fatalf("schema version %d %v", version, err)
	}
	if left := askObjects(st.db); len(left) != 0 {
		t.Errorf("Ask's tables or indexes are still there: %v", left)
	}
	// Everything else stays.
	var accounts, teams, installs int
	if err := st.db.QueryRow(`SELECT (SELECT count(*) FROM accounts), (SELECT count(*) FROM teams), (SELECT count(*) FROM installs)`).Scan(&accounts, &teams, &installs); err != nil {
		t.Fatal(err)
	}
	if accounts != 1 || teams != 1 || installs != 1 {
		t.Errorf("after the migration: %d accounts, %d teams, %d installs, want 1 each", accounts, teams, installs)
	}
	if err := st.db.QueryRow(`PRAGMA foreign_key_check`).Scan(); err != sql.ErrNoRows {
		t.Errorf("foreign key check after the migration: %v", err)
	}
}
