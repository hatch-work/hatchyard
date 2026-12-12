package console

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

// The queue's migration keeps every access token there was working as a
// person's token, and adds its tables.
func TestNeedsMigrationKeepsAccessTokens(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", path+"?_pragma=foreign_keys(ON)")
	if err != nil {
		t.Fatal(err)
	}
	const prev = 43 // the migration before the queue's
	if len(migrations) <= prev || migrations[prev] == "" {
		t.Fatal("the queue's migration is missing")
	}
	for _, m := range migrations[:prev] {
		if _, err := db.Exec(m); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`UPDATE schema_version SET version = ?`, prev); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO accounts (id, email, password_hash, admin, created_at) VALUES (3, 'old@example.test', 'h', 0, ?)`, []any{ts(now)}},
		{`INSERT INTO teams (id, name, created_at) VALUES (3, 'Old team', ?)`, []any{ts(now)}},
		{`INSERT INTO memberships (team_id, account_id, role, created_at) VALUES (3, 3, 'admin', ?)`, []any{ts(now)}},
		{`INSERT INTO oauth_clients (id, name, secret_hash, redirect_uris, logout_uris, after_signup_uri, dev, created_at)
			VALUES ('hatch', 'Hatch', 'x', '[]', '[]', 'https://hatch.example.test/', 0, ?)`, []any{ts(now)}},
		{`INSERT INTO oauth_grants (id, client_id, account_id, scope, auth_time, created_at, last_used_at) VALUES ('g1', 'hatch', 3, 'openid', ?, ?, ?)`, []any{ts(now), ts(now), ts(now)}},
		{`INSERT INTO oauth_access_tokens (token_hash, grant_id, account_id, scope, expires_at) VALUES ('t1', 'g1', 3, 'openid', ?)`, []any{ts(now.Add(time.Minute))}},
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
	v, err := st.AccessToken("t1", now)
	if err != nil || v.Act != "" || v.assistant() || v.Account.ID != 3 {
		t.Fatalf("an old token after the migration: %+v %v", v, err)
	}
	var tables int
	if err := st.db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name IN ('needs_items', 'needs_events')`).Scan(&tables); err != nil || tables != 2 {
		t.Fatalf("queue tables %d %v", tables, err)
	}
}

// An item made from a source_ref that is taken returns the first, and the
// assistant's cap counts only open items it made in that team.
func TestCreateNeedStore(t *testing.T) {
	e := newEnv(t, "")
	a := e.addAccount("one@example.test", "a long test password", false)
	team := teamOf(t, e, a)
	now := e.clock.Now()
	it := needItem{TeamID: team, Kind: needTask, Title: "x", Source: "hatch", SourceRef: "r1", CreatedBy: a}
	first, created, err := e.store.CreateNeed(it, assistantOpenMax, now)
	if err != nil || !created {
		t.Fatal(created, err)
	}
	again, created, err := e.store.CreateNeed(it, assistantOpenMax, now)
	if err != nil || created || again.ID != first.ID {
		t.Fatalf("again: %+v %v %v", again, created, err)
	}
	ai := needItem{TeamID: team, Kind: needTask, Title: "x", Source: "hatch", CreatedBy: a, CreatedByAssistant: true}
	for i := 0; i < 2; i++ {
		if _, _, err := e.store.CreateNeed(ai, 2, now); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := e.store.CreateNeed(ai, 2, now); err != errAssistantLimit {
		t.Fatalf("third: %v", err)
	}
}
