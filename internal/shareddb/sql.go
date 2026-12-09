package shareddb

import (
	"fmt"
	"strings"
)

// ConnectionLimit is how many connections one app's login may hold at
// once, so one app cannot take every connection of the shared instance.
const ConnectionLimit = 60

// MaxConnections is the shared PostgreSQL's max_connections.
const MaxConnections = 200

// The statements are built only from a Database that passed check: a
// name of "hy" and hex digits and a password of letters and digits. The
// quoting below is still the engines' own (a doubled quote inside a
// quoted name or string), so a value that somehow got past the check
// could not end a statement.

func pgIdent(s string) string   { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }
func pgLiteral(s string) string { return `'` + strings.ReplaceAll(s, `'`, `''`) + `'` }
func myIdent(s string) string   { return "`" + strings.ReplaceAll(s, "`", "``") + "`" }
func myLiteral(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	return `'` + strings.ReplaceAll(s, `'`, `''`) + `'`
}

// ProvisionSQL makes the app's database and login on the instance, or
// puts them right when they are there: the login may sign in again (a
// remove without deleting data locks it), its password is the one given,
// and it holds every right on its own database and none on any other.
// Running it twice changes nothing more.
func (in Instance) ProvisionSQL(d Database) (string, error) {
	if err := d.check(true); err != nil {
		return "", err
	}
	switch in.Name {
	case Postgres.Name:
		n, name, pw := pgIdent(d.Name), pgLiteral(d.Name), pgLiteral(d.Password)
		var b strings.Builder
		// psql's \gexec runs each row the query returns, so CREATE runs
		// only when the role or database is missing (neither has an IF
		// NOT EXISTS, and CREATE DATABASE cannot run inside a DO block).
		fmt.Fprintf(&b, "SELECT %s WHERE NOT EXISTS (SELECT FROM pg_roles WHERE rolname = %s)\\gexec\n", pgLiteral("CREATE ROLE "+n), name)
		fmt.Fprintf(&b, "ALTER ROLE %s WITH LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS CONNECTION LIMIT %d PASSWORD %s;\n", n, ConnectionLimit, pw)
		fmt.Fprintf(&b, "SELECT %s WHERE NOT EXISTS (SELECT FROM pg_database WHERE datname = %s)\\gexec\n", pgLiteral("CREATE DATABASE "+n+" OWNER "+n), name)
		fmt.Fprintf(&b, "ALTER DATABASE %s OWNER TO %s;\n", n, n)
		// Every database lets PUBLIC (every login) connect by default:
		// take that away from this one and from the instance's own, so a
		// login reaches only the database it owns.
		fmt.Fprintf(&b, "REVOKE ALL ON DATABASE %s FROM PUBLIC;\n", n)
		fmt.Fprintf(&b, "GRANT CONNECT, TEMPORARY, CREATE ON DATABASE %s TO %s;\n", n, n)
		b.WriteString("REVOKE CONNECT, TEMPORARY ON DATABASE postgres FROM PUBLIC;\n")
		b.WriteString("REVOKE CONNECT, TEMPORARY ON DATABASE template1 FROM PUBLIC;\n")
		// Its public schema is its own too, and no one else's.
		fmt.Fprintf(&b, "\\connect %s\n", n)
		fmt.Fprintf(&b, "ALTER SCHEMA public OWNER TO %s;\n", n)
		b.WriteString("REVOKE ALL ON SCHEMA public FROM PUBLIC;\n")
		return b.String(), nil
	case MySQL.Name:
		n, user, pw := myIdent(d.Name), myLiteral(d.Name)+"@'%'", myLiteral(d.Password)
		var b strings.Builder
		fmt.Fprintf(&b, "CREATE DATABASE IF NOT EXISTS %s CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_ai_ci;\n", n)
		fmt.Fprintf(&b, "CREATE USER IF NOT EXISTS %s IDENTIFIED BY %s;\n", user, pw)
		fmt.Fprintf(&b, "ALTER USER %s IDENTIFIED BY %s WITH MAX_USER_CONNECTIONS %d ACCOUNT UNLOCK;\n", user, pw, ConnectionLimit)
		// Rights only on its own database. The name has no _ or %, so the
		// grant cannot match another database by wildcard.
		fmt.Fprintf(&b, "GRANT ALL PRIVILEGES ON %s.* TO %s;\n", n, user)
		return b.String(), nil
	}
	return "", fmt.Errorf("there is no shared instance %q", in.Name)
}

// LockSQL stops the app's login from signing in, and ends its sessions,
// and keeps its database: a remove that keeps the data. ProvisionSQL
// opens it again. A login that is not there is fine.
func (in Instance) LockSQL(d Database) (string, error) {
	if err := d.check(false); err != nil {
		return "", err
	}
	switch in.Name {
	case Postgres.Name:
		n, name := pgIdent(d.Name), pgLiteral(d.Name)
		var b strings.Builder
		fmt.Fprintf(&b, "SELECT %s WHERE EXISTS (SELECT FROM pg_roles WHERE rolname = %s)\\gexec\n", pgLiteral("ALTER ROLE "+n+" NOLOGIN"), name)
		fmt.Fprintf(&b, "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE usename = %s;\n", name)
		return b.String(), nil
	case MySQL.Name:
		return fmt.Sprintf("ALTER USER IF EXISTS %s@'%%' ACCOUNT LOCK;\n", myLiteral(d.Name)), nil
	}
	return "", fmt.Errorf("there is no shared instance %q", in.Name)
}

// DropSQL deletes the app's database and login: a remove that deletes the
// data. Ones that are not there are fine.
func (in Instance) DropSQL(d Database) (string, error) {
	if err := d.check(false); err != nil {
		return "", err
	}
	switch in.Name {
	case Postgres.Name:
		n := pgIdent(d.Name)
		// WITH (FORCE) ends the database's sessions first.
		return fmt.Sprintf("DROP DATABASE IF EXISTS %s WITH (FORCE);\nDROP ROLE IF EXISTS %s;\n", n, n), nil
	case MySQL.Name:
		return fmt.Sprintf("DROP DATABASE IF EXISTS %s;\nDROP USER IF EXISTS %s@'%%';\n", myIdent(d.Name), myLiteral(d.Name)), nil
	}
	return "", fmt.Errorf("there is no shared instance %q", in.Name)
}

// The MySQL commands sign in as root over TCP to the pod's own 127.0.0.1
// (root may sign in from there only: MYSQL_ROOT_HOST), with the password
// from the container's own environment. The MySQL client's default socket
// was not found when the dedicated recipe's hook ran (smoke run of
// 2026-12-08), so it uses TCP the same way.
const myClient = `MYSQL_PWD="$MYSQL_ROOT_PASSWORD" exec %s --protocol=TCP --host=127.0.0.1 --port=3306 --user=root`

// ExecCommand runs SQL read from stdin as the instance's administrator,
// inside its pod, and stops at the first error.
func (in Instance) ExecCommand() []string {
	if in.Name == MySQL.Name {
		return []string{"sh", "-c", fmt.Sprintf(myClient, "mysql") + " --batch"}
	}
	// The postgres image trusts connections over the pod's own socket.
	return []string{"psql", "-X", "-q", "-v", "ON_ERROR_STOP=1", "--username=" + in.Superuser, "--dbname=postgres"}
}

// DumpCommand writes a dump of database d alone to stdout, in the same
// form as a dedicated instance's backup hook.
func (in Instance) DumpCommand(d Database) ([]string, error) {
	if err := d.check(false); err != nil {
		return nil, err
	}
	if in.Name == MySQL.Name {
		// The name is passed as $1, never put into the script.
		return []string{"sh", "-c", fmt.Sprintf(myClient, "mysqldump") + ` --single-transaction --no-tablespaces "$1"`, "sh", d.Name}, nil
	}
	return []string{"pg_dump", "--format=custom", "--username=" + in.Superuser, "--dbname=" + d.Name}, nil
}

// RestoreCommand reads a dump from stdin back into database d alone. A
// PostgreSQL dump is restored as d's own login (--role), so every object
// is the app's, whichever instance the dump came from: a dump of a
// dedicated instance restores into a shared database too.
func (in Instance) RestoreCommand(d Database) ([]string, error) {
	if err := d.check(false); err != nil {
		return nil, err
	}
	if in.Name == MySQL.Name {
		return []string{"sh", "-c", fmt.Sprintf(myClient, "mysql") + ` "$1"`, "sh", d.Name}, nil
	}
	return []string{"pg_restore", "--clean", "--if-exists", "--no-owner", "--no-privileges", "--single-transaction",
		"--role=" + d.Name, "--username=" + in.Superuser, "--dbname=" + d.Name}, nil
}
