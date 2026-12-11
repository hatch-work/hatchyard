package shareddb

import (
	"slices"
	"strings"
	"testing"
)

func TestParseDatabases(t *testing.T) {
	dbs, err := ParseDatabases("hy0123\r\nnotes\nok\n")
	if err != nil || !slices.Equal(dbs, []string{"hy0123", "notes"}) {
		t.Fatalf("%v %v", dbs, err)
	}
	if dbs, err := ParseDatabases("ok"); err != nil || len(dbs) != 0 {
		t.Fatalf("none: %v %v", dbs, err)
	}
	for _, cut := range []string{"", "hy0123\n", "hy0123\nok-ish"} {
		if _, err := ParseDatabases(cut); err == nil {
			t.Errorf("%q was read as whole", cut)
		}
	}
	for _, in := range Instances {
		if c := strings.Join(in.DatabasesCommand(), " "); !strings.Contains(c, "'ok'") {
			t.Errorf("%s: %s", in.Name, c)
		}
	}
	// The postgres database counts when it holds tables of its own.
	if c := strings.Join(Postgres.DatabasesCommand(), " "); !strings.Contains(c, pgOwnTablesSQL) {
		t.Errorf("postgres: %s", c)
	}
}
