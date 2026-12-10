package shareddb

import (
	"strings"
	"testing"
)

func TestParseConnections(t *testing.T) {
	out := "max\t200\nhy0123456789abcdef0123456789\t25\npostgres\t1\nsystem user\t2\n\t3\nhy99999999999999999999999999\t4\r\n"
	c, err := ParseConnections(out)
	if err != nil {
		t.Fatal(err)
	}
	if c.Max != 200 || c.Used != 35 {
		t.Fatalf("got max %d used %d", c.Max, c.Used)
	}
	want := []LoginConnections{{"hy0123456789abcdef0123456789", 25}, {OtherLogins, 5}, {"hy99999999999999999999999999", 4}, {"postgres", 1}}
	if len(c.Logins) != len(want) {
		t.Fatalf("logins %+v", c.Logins)
	}
	for i := range want {
		if c.Logins[i] != want[i] {
			t.Errorf("login %d: %+v, want %+v", i, c.Logins[i], want[i])
		}
	}
	for _, bad := range []string{"", "hy0123456789abcdef0123456789\t2\n", "max\t0\n", "max\tlots\n"} {
		if _, err := ParseConnections(bad); err == nil {
			t.Errorf("%q: no error", bad)
		}
	}
}

func TestConnectionsCommand(t *testing.T) {
	pg := strings.Join(Postgres.ConnectionsCommand(), " ")
	if !strings.HasPrefix(pg, "psql ") || !strings.Contains(pg, "--username=postgres") || !strings.Contains(pg, "client backend") {
		t.Errorf("postgres: %s", pg)
	}
	my := MySQL.ConnectionsCommand()
	// The query is an argument of its own ($1), never part of the script.
	if my[0] != "sh" || !strings.Contains(my[2], `-e "$1"`) || !strings.Contains(my[4], "PROCESSLIST") || strings.Contains(my[2], "PROCESSLIST") {
		t.Errorf("mysql: %q", my)
	}
}
