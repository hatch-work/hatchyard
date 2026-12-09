package shareddb

import (
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/recipes"
	recipesfs "github.com/hatch-work/hatchyard/recipes"
)

const (
	appA = "0123456789abcdef0123456789abcdef"
	appB = "fedcba9876543210fedcba9876543210"
	pwA  = "AbCdEfGhIjKlMnOpQrStUvWxYz012345"
)

func shipped(t *testing.T) map[string]*recipes.Recipe {
	t.Helper()
	all, err := recipes.LoadAll(recipesfs.FS, recipes.BuiltinTypes)
	if err != nil {
		t.Fatal(err)
	}
	return all
}

func TestDatabaseName(t *testing.T) {
	a, err := DatabaseName(appA, "db")
	if err != nil {
		t.Fatal(err)
	}
	if !ValidName(a) || len(a) != 28 || len(a) > 32 {
		t.Fatalf("name %q", a)
	}
	again, _ := DatabaseName(appA, "db")
	other, _ := DatabaseName(appB, "db")
	alias, _ := DatabaseName(appA, "db2")
	if again != a || other == a || alias == a {
		t.Errorf("names not stable and apart: %s %s %s %s", a, again, other, alias)
	}
	for _, c := range []struct{ id, alias string }{
		{"not-an-id", "db"}, {strings.ToUpper(appA), "db"}, {appA, "Db"}, {appA, "db;drop"}, {appA, ""}, {appA, "d-b"},
	} {
		if _, err := DatabaseName(c.id, c.alias); err == nil {
			t.Errorf("DatabaseName(%q, %q) accepted", c.id, c.alias)
		}
	}
}

// The SQL is exactly this, for a checked name and password.
func TestProvisionSQL(t *testing.T) {
	name, _ := DatabaseName(appA, "db")
	d := Database{Name: name, Password: pwA}
	pg, err := Postgres.ProvisionSQL(d)
	if err != nil {
		t.Fatal(err)
	}
	want := strings.ReplaceAll(`SELECT 'CREATE ROLE "{N}"' WHERE NOT EXISTS (SELECT FROM pg_roles WHERE rolname = '{N}')\gexec
ALTER ROLE "{N}" WITH LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS CONNECTION LIMIT 60 PASSWORD '{P}';
SELECT 'CREATE DATABASE "{N}" OWNER "{N}"' WHERE NOT EXISTS (SELECT FROM pg_database WHERE datname = '{N}')\gexec
ALTER DATABASE "{N}" OWNER TO "{N}";
REVOKE ALL ON DATABASE "{N}" FROM PUBLIC;
GRANT CONNECT, TEMPORARY, CREATE ON DATABASE "{N}" TO "{N}";
REVOKE CONNECT, TEMPORARY ON DATABASE postgres FROM PUBLIC;
REVOKE CONNECT, TEMPORARY ON DATABASE template1 FROM PUBLIC;
\connect "{N}"
ALTER SCHEMA public OWNER TO "{N}";
REVOKE ALL ON SCHEMA public FROM PUBLIC;
`, "{N}", name)
	want = strings.ReplaceAll(want, "'{P}'", "'"+pwA+"'")
	if pg != want {
		t.Errorf("postgres SQL:\n%s\nwant:\n%s", pg, want)
	}
	my, err := MySQL.ProvisionSQL(d)
	if err != nil {
		t.Fatal(err)
	}
	wantMy := strings.ReplaceAll("CREATE DATABASE IF NOT EXISTS `{N}` CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_ai_ci;\n"+
		"CREATE USER IF NOT EXISTS '{N}'@'%' IDENTIFIED BY '{P}';\n"+
		"ALTER USER '{N}'@'%' IDENTIFIED BY '{P}' WITH MAX_USER_CONNECTIONS 60 ACCOUNT UNLOCK;\n"+
		"GRANT ALL PRIVILEGES ON `{N}`.* TO '{N}'@'%';\n", "{N}", name)
	wantMy = strings.ReplaceAll(wantMy, "'{P}'", "'"+pwA+"'")
	if my != wantMy {
		t.Errorf("mysql SQL:\n%s\nwant:\n%s", my, wantMy)
	}
	lock, _ := Postgres.LockSQL(d)
	if !strings.Contains(lock, `ALTER ROLE "`+name+`" NOLOGIN`) || !strings.Contains(lock, "pg_terminate_backend") {
		t.Errorf("postgres lock: %s", lock)
	}
	if lock, _ := MySQL.LockSQL(d); lock != "ALTER USER IF EXISTS '"+name+"'@'%' ACCOUNT LOCK;\n" {
		t.Errorf("mysql lock: %s", lock)
	}
	if drop, _ := Postgres.DropSQL(d); drop != `DROP DATABASE IF EXISTS "`+name+`" WITH (FORCE);`+"\n"+`DROP ROLE IF EXISTS "`+name+`";`+"\n" {
		t.Errorf("postgres drop: %s", drop)
	}
	if drop, _ := MySQL.DropSQL(d); drop != "DROP DATABASE IF EXISTS `"+name+"`;\nDROP USER IF EXISTS '"+name+"'@'%';\n" {
		t.Errorf("mysql drop: %s", drop)
	}
}

// Nothing but a name DatabaseName makes and a password Hatchyard makes
// ever reaches a statement or a command.
func TestRefusesUncheckedValues(t *testing.T) {
	good, _ := DatabaseName(appA, "db")
	bad := []Database{
		{Name: `x"; DROP DATABASE postgres; --`, Password: pwA},
		{Name: "app", Password: pwA},
		{Name: "hy" + strings.Repeat("g", 26), Password: pwA},
		{Name: "HY" + strings.Repeat("a", 26), Password: pwA},
		{Name: good, Password: "short"},
		{Name: good, Password: pwA + "'; DROP USER root; --"},
		{Name: good, Password: strings.Repeat("a", 30) + `\`},
	}
	for _, in := range Instances {
		for _, d := range bad {
			if s, err := in.ProvisionSQL(d); err == nil {
				t.Errorf("%s provisioned %+v: %s", in.Name, d, s)
			}
		}
		for _, d := range bad[:4] {
			if _, err := in.LockSQL(d); err == nil {
				t.Errorf("%s locks %q", in.Name, d.Name)
			}
			if _, err := in.DropSQL(d); err == nil {
				t.Errorf("%s drops %q", in.Name, d.Name)
			}
			if _, err := in.DumpCommand(d); err == nil {
				t.Errorf("%s dumps %q", in.Name, d.Name)
			}
			if _, err := in.RestoreCommand(d); err == nil {
				t.Errorf("%s restores %q", in.Name, d.Name)
			}
		}
	}
	if _, err := (Instance{Name: "oracle"}).ProvisionSQL(Database{Name: good, Password: pwA}); err == nil {
		t.Error("an unknown instance made SQL")
	}
}

// The quoting doubles a quote even when the check is bypassed.
func TestQuoting(t *testing.T) {
	if got := pgIdent(`a"b`); got != `"a""b"` {
		t.Error(got)
	}
	if got := pgLiteral(`a'b`); got != `'a''b'` {
		t.Error(got)
	}
	if got := myIdent("a`b"); got != "`a``b`" {
		t.Error(got)
	}
	if got := myLiteral(`a'b\`); got != `'a''b\\'` {
		t.Error(got)
	}
}

func TestCommands(t *testing.T) {
	name, _ := DatabaseName(appA, "db")
	d := Database{Name: name}
	dump, _ := Postgres.DumpCommand(d)
	if strings.Join(dump, " ") != "pg_dump --format=custom --username=postgres --dbname="+name {
		t.Errorf("pg dump %q", dump)
	}
	restore, _ := Postgres.RestoreCommand(d)
	if !strings.Contains(strings.Join(restore, " "), "--role="+name) || !strings.Contains(strings.Join(restore, " "), "--dbname="+name) {
		t.Errorf("pg restore %q", restore)
	}
	// The MySQL name is the script's $1, never part of the script.
	for _, cmd := range [][]string{must(MySQL.DumpCommand(d)), must(MySQL.RestoreCommand(d))} {
		if len(cmd) != 5 || cmd[0] != "sh" || strings.Contains(cmd[2], name) || cmd[4] != name {
			t.Errorf("mysql command %q", cmd)
		}
	}
	if c := Postgres.ExecCommand(); c[0] != "psql" || !strings.Contains(strings.Join(c, " "), "ON_ERROR_STOP=1") {
		t.Errorf("psql %q", c)
	}
}

func must(c []string, err error) []string {
	if err != nil {
		panic(err)
	}
	return c
}

// Which shipped app gets a shared database: every plain postgres or mysql
// requirement but temporal's, which makes its own databases. Immich's
// database is its own recipe (it needs VectorChord), so it never is.
func TestDecideShipped(t *testing.T) {
	all := shipped(t)
	got := map[string]string{}
	for _, r := range all {
		for _, q := range r.Requires {
			c := Decide(q, all)
			key := r.Name + "/" + q.As
			switch {
			case c.Shared:
				got[key] = c.Instance
			case c.Note != "":
				got[key] = "dedicated: " + c.Note
			default:
				got[key] = "own recipe"
			}
		}
	}
	want := map[string]string{
		"ghost/db":         "mysql",
		"langflow/db":      "postgres",
		"listmonk/db":      "postgres",
		"open-webui/db":    "postgres",
		"paperless-ngx/db": "postgres",
		"postiz/db":        "postgres",
		"twenty/db":        "postgres",
		"umami/db":         "postgres",
		"vaultwarden/db":   "postgres",
		"temporal/db":      "dedicated: Its recipe asks for a PostgreSQL of its own.",
		"immich/db":        "own recipe",
		"activepieces/db":  "own recipe",
	}
	for k, w := range want {
		if got[k] != w {
			t.Errorf("%s: %q, want %q", k, got[k], w)
		}
	}
}

func TestDecideFallsBack(t *testing.T) {
	all := shipped(t)
	c := Decide(recipes.Require{Recipe: "postgres", As: "db", Version: ">=18"}, all)
	if c.Shared || !strings.Contains(c.Note, ">=18") {
		t.Errorf("a version the shared one does not meet: %+v", c)
	}
	c = Decide(recipes.Require{Recipe: "postgres", As: "db"}, map[string]*recipes.Recipe{})
	if c.Shared || c.Note == "" {
		t.Errorf("no recipe: %+v", c)
	}
	moved := *all["postgres"]
	moved.Version = "18.1"
	c = Decide(recipes.Require{Recipe: "postgres", As: "db"}, map[string]*recipes.Recipe{"postgres": &moved})
	if c.Shared || !strings.Contains(c.Note, "version 17") {
		t.Errorf("another major: %+v", c)
	}
	if err := Postgres.CheckRecipe(&moved); err == nil {
		t.Error("the instance would run another major version")
	}
}

func TestMajorOf(t *testing.T) {
	if got := Postgres.MajorOf("17.12"); got != "17" {
		t.Error(got)
	}
	if got := MySQL.MajorOf("8.4.13"); got != "8.4" {
		t.Error(got)
	}
	all := shipped(t)
	for _, in := range Instances {
		if err := in.CheckRecipe(all[in.Recipe]); err != nil {
			t.Errorf("the shipped %s recipe is not the pinned major: %v", in.Recipe, err)
		}
	}
}

// The exports are the dedicated recipe's, pointing at the shared instance.
func TestExports(t *testing.T) {
	all := shipped(t)
	name, _ := DatabaseName(appA, "db")
	d := Database{Name: name, Password: pwA}
	x, err := Postgres.Exports(all["postgres"], d, "yard.example.com")
	if err != nil {
		t.Fatal(err)
	}
	if x["host"].Value != "postgres.hatchyard-data.svc" || x["port"].Value != "5432" || x["user"].Value != name ||
		x["database"].Value != name || x["password"].Value != pwA || !x["password"].Secret || !x["url"].Secret {
		t.Errorf("postgres exports %+v", x)
	}
	if want := "postgres://" + name + ":" + pwA + "@postgres.hatchyard-data.svc:5432/" + name + "?sslmode=disable"; x["url"].Value != want {
		t.Errorf("url %s", x["url"].Value)
	}
	m, err := MySQL.Exports(all["mysql"], d, "yard.example.com")
	if err != nil {
		t.Fatal(err)
	}
	if m["host"].Value != "mysql.hatchyard-data.svc" || m["user"].Value != name || m["database"].Value != name {
		t.Errorf("mysql exports %+v", m)
	}
	if _, err := Postgres.Exports(all["postgres"], Database{Name: name, Password: "x"}, "yard.example.com"); err == nil {
		t.Error("exports with an unchecked password")
	}
}

func TestResolveInstance(t *testing.T) {
	all := shipped(t)
	admin := Admin{Password: pwA, Key: "key"}
	pg, err := Postgres.Resolve(all["postgres"], admin, "yard.example.com")
	if err != nil {
		t.Fatal(err)
	}
	if pg.App != "postgres" || pg.Namespace != Namespace || pg.Memory != "1Gi" || strings.Join(pg.Args, " ") != "-c max_connections=200" {
		t.Errorf("postgres instance %+v", pg)
	}
	env := map[string]recipes.EnvVar{}
	for _, e := range pg.Env {
		env[e.Name] = e
	}
	if env["POSTGRES_USER"].Value != "postgres" || env["POSTGRES_PASSWORD"].Value != pwA || !env["POSTGRES_PASSWORD"].Secret {
		t.Errorf("postgres env %+v", pg.Env)
	}
	my, err := MySQL.Resolve(all["mysql"], admin, "yard.example.com")
	if err != nil {
		t.Fatal(err)
	}
	env = map[string]recipes.EnvVar{}
	for i, e := range my.Env {
		env[e.Name] = e
		if i > 0 && my.Env[i-1].Name >= e.Name {
			t.Errorf("env not sorted: %v", my.Env)
		}
	}
	for _, gone := range []string{"MYSQL_USER", "MYSQL_PASSWORD", "MYSQL_DATABASE", "MYSQL_RANDOM_ROOT_PASSWORD"} {
		if _, ok := env[gone]; ok {
			t.Errorf("mysql instance keeps %s", gone)
		}
	}
	if env["MYSQL_ROOT_PASSWORD"].Value != pwA || !env["MYSQL_ROOT_PASSWORD"].Secret || env["MYSQL_ROOT_HOST"].Value != "127.0.0.1" {
		t.Errorf("mysql env %+v", my.Env)
	}
	if _, err := Postgres.Resolve(all["postgres"], Admin{Password: "short", Key: "k"}, "yard.example.com"); err == nil {
		t.Error("an instance with a weak administrator password")
	}
}
