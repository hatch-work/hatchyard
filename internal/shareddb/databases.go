package shareddb

import (
	"fmt"
	"strings"
)

// The queries list every database on an instance that is not the engine's
// own: an app's (hy…), or one somebody made by hand, and on PostgreSQL
// the postgres database itself when it holds tables. None takes input.
const (
	pgDatabasesSQL = `SELECT datname FROM pg_database WHERE NOT datistemplate AND datname <> 'postgres' ORDER BY 1`
	// pgOwnTablesSQL names the postgres database too when somebody keeps
	// tables in it: the engine never does, so any is data made by hand.
	pgOwnTablesSQL = `SELECT 'postgres' WHERE EXISTS (SELECT 1 FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE c.relkind IN ('r','p','m') AND n.nspname <> 'information_schema' AND n.nspname NOT LIKE 'pg\_%')`
	myDatabasesSQL = `SELECT SCHEMA_NAME FROM information_schema.SCHEMATA WHERE SCHEMA_NAME NOT IN ('mysql','information_schema','performance_schema','sys') ORDER BY 1`
)

// DatabasesCommand lists the instance's databases, as its administrator
// inside its pod, one name per line, for ParseDatabases. A line that
// starts with "ok" comes last, so an answer cut short is never read as
// "no databases".
func (in Instance) DatabasesCommand() []string {
	if in.Name == MySQL.Name {
		return []string{"sh", "-c", fmt.Sprintf(myClient, "mysql") + " --batch --skip-column-names -e \"$1\"", "sh", myDatabasesSQL + "; SELECT 'ok'"}
	}
	return []string{"psql", "-X", "-tA", "-v", "ON_ERROR_STOP=1", "--username=" + in.Superuser, "--dbname=postgres",
		"-c", pgDatabasesSQL, "-c", pgOwnTablesSQL, "-c", "SELECT 'ok'"}
}

// ParseDatabases reads DatabasesCommand's output. It fails when the
// output does not end with the "ok" line.
func ParseDatabases(out string) ([]string, error) {
	lines := strings.Split(strings.TrimSpace(strings.ReplaceAll(out, "\r", "")), "\n")
	if len(lines) == 0 || strings.TrimSpace(lines[len(lines)-1]) != "ok" {
		return nil, fmt.Errorf("the list of databases did not come back whole")
	}
	var dbs []string
	for _, l := range lines[:len(lines)-1] {
		if l = strings.TrimSpace(l); l != "" {
			dbs = append(dbs, l)
		}
	}
	return dbs, nil
}
