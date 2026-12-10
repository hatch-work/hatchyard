//go:build dockerdb

package shareddb

// A check of the SQL and commands against the real images, in Docker:
//
//	go test -tags dockerdb -run Docker -v ./internal/shareddb
//
// It starts the shared instance's image (the digest the shipped recipe
// pins), makes two apps' databases on it, and checks from a second
// container on a private Docker network (the way an app's pod connects)
// that each login reaches its own database only; then dumps one database,
// changes it, restores the dump, locks the login and drops the database.
// Nothing listens on the host.

import (
	"bytes"
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/recipes"
)

const (
	appC = "00112233445566778899aabbccddeeff"
	pwB  = "ZyXwVuTsRqPoNmLkJiHgFeDcBa987654"
)

func docker(t *testing.T, stdin []byte, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("docker", args...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	if err != nil {
		return out.String(), fmt.Errorf("%v: %s", err, strings.TrimSpace(errb.String()))
	}
	return out.String(), nil
}

func mustDocker(t *testing.T, stdin []byte, args ...string) string {
	t.Helper()
	out, err := docker(t, stdin, args...)
	if err != nil {
		t.Fatalf("docker %s: %v", strings.Join(args, " "), err)
	}
	return out
}

// world is one instance's container and the private network apps use.
type world struct {
	t                  *testing.T
	net, db, image, in string
}

func start(t *testing.T, in Instance, env []string, args []string) *world {
	all := shipped(t)
	image := all[in.Recipe].Source.Image
	w := &world{t: t, net: "hy-test-" + in.Name, db: "hy-test-" + in.Name + "-db", image: image, in: in.Name}
	docker(t, nil, "rm", "-f", w.db)
	docker(t, nil, "network", "rm", w.net)
	mustDocker(t, nil, "network", "create", "--internal", w.net)
	t.Cleanup(func() {
		docker(t, nil, "rm", "-f", w.db)
		docker(t, nil, "network", "rm", w.net)
	})
	run := []string{"run", "-d", "--name", w.db, "--network", w.net, "--network-alias", in.Name, "--user", "999:999"}
	for _, e := range env {
		run = append(run, "-e", e)
	}
	run = append(run, image)
	mustDocker(t, nil, append(run, args...)...)
	return w
}

// exec runs cmd in the instance's container, as Kubernetes exec would.
func (w *world) exec(stdin string, cmd []string) (string, error) {
	args := append([]string{"exec", "-i", w.db}, cmd...)
	return docker(w.t, []byte(stdin), args...)
}

// connections reads the instance's connection use, as the agent does.
func (w *world) connections(in Instance) Connections {
	w.t.Helper()
	out, err := w.exec("", in.ConnectionsCommand())
	if err != nil {
		w.t.Fatalf("connections: %v %s", err, out)
	}
	c, err := ParseConnections(out)
	if err != nil {
		w.t.Fatalf("connections %q: %v", out, err)
	}
	return c
}

// client runs cmd in a fresh container on the network: an app's pod.
func (w *world) client(env []string, cmd ...string) (string, error) {
	args := []string{"run", "--rm", "-i", "--network", w.net}
	for _, e := range env {
		args = append(args, "-e", e)
	}
	args = append(args, "--entrypoint", cmd[0], w.image)
	return docker(w.t, nil, append(args, cmd[1:]...)...)
}

func (w *world) waitFor(check func() error) {
	deadline := time.Now().Add(3 * time.Minute)
	for {
		err := check()
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			w.t.Fatalf("the instance did not get ready: %v", err)
		}
		time.Sleep(2 * time.Second)
	}
}

func dbs(t *testing.T) (Database, Database) {
	a, _ := DatabaseName(appA, "db")
	b, _ := DatabaseName(appC, "db")
	return Database{Name: a, Password: pwA}, Database{Name: b, Password: pwB}
}

func TestDockerPostgres(t *testing.T) {
	in := Postgres
	admin := "AdminAdminAdminAdmin0123456789ab"
	w := start(t, in, []string{"POSTGRES_USER=postgres", "POSTGRES_DB=postgres", "POSTGRES_PASSWORD=" + admin},
		[]string{"-c", fmt.Sprintf("max_connections=%d", MaxConnections)})
	w.waitFor(func() error {
		_, err := w.exec("SELECT 1;", in.ExecCommand())
		return err
	})
	a, b := dbs(t)
	for _, d := range []Database{a, b, a} { // a twice: it is idempotent
		sql, err := in.ProvisionSQL(d)
		if err != nil {
			t.Fatal(err)
		}
		if out, err := w.exec(sql, in.ExecCommand()); err != nil {
			t.Fatalf("provision %s: %v %s", d.Name, err, out)
		}
	}
	if c := w.connections(in); c.Max != MaxConnections || c.Used < 0 {
		t.Errorf("connections %+v", c)
	}
	psql := func(d Database, dbname, sql string) (string, error) {
		return w.client([]string{"PGPASSWORD=" + d.Password}, "psql", "-X", "-tA", "-v", "ON_ERROR_STOP=1",
			"--host=postgres", "--username="+d.Name, "--dbname="+dbname, "-c", sql)
	}
	if _, err := psql(a, a.Name, "CREATE TABLE notes (id int primary key, body text); INSERT INTO notes VALUES (1, 'kept');"); err != nil {
		t.Fatalf("app A cannot use its own database: %v", err)
	}
	if _, err := psql(a, a.Name, `CREATE EXTENSION IF NOT EXISTS pgcrypto;`); err != nil {
		t.Errorf("app A cannot turn on a trusted extension in its own database: %v", err)
	}
	t.Log("app A made a table and an extension in its own database")
	for _, other := range []string{b.Name, "postgres", "template1"} {
		out, err := psql(a, other, "SELECT 1")
		if err == nil {
			t.Errorf("app A connected to %s: %s", other, out)
		} else {
			t.Logf("app A refused by %s: %v", other, lastLine(err))
		}
	}
	if _, err := psql(a, a.Name, "CREATE DATABASE other"); err == nil {
		t.Error("app A made a database")
	}
	if _, err := psql(a, a.Name, "CREATE ROLE other"); err == nil {
		t.Error("app A made a role")
	}
	if _, err := psql(Database{Name: a.Name, Password: pwB}, a.Name, "SELECT 1"); err == nil {
		t.Error("app A's login took the wrong password")
	}

	// Dump, change, restore.
	dump, _ := in.DumpCommand(a)
	file, err := w.exec("", dump)
	if err != nil || len(file) == 0 {
		t.Fatalf("dump: %v", err)
	}
	t.Logf("dump of A: %d bytes", len(file))
	if _, err := psql(a, a.Name, "UPDATE notes SET body = 'changed'; CREATE TABLE later (x int);"); err != nil {
		t.Fatal(err)
	}
	restore, _ := in.RestoreCommand(a)
	if out, err := w.exec(file, restore); err != nil {
		t.Fatalf("restore: %v %s", err, out)
	}
	got, err := psql(a, a.Name, "SELECT body FROM notes WHERE id = 1")
	if err != nil || strings.TrimSpace(got) != "kept" {
		t.Errorf("after restore: %q %v", got, err)
	}
	owner, _ := psql(a, a.Name, "SELECT tableowner FROM pg_tables WHERE tablename = 'notes'")
	if strings.TrimSpace(owner) != a.Name {
		t.Errorf("restored table owned by %q", owner)
	}
	if _, err := psql(b, b.Name, "SELECT 1"); err != nil {
		t.Errorf("app B lost its database in A's restore: %v", err)
	}
	t.Log("restored A's dump: the row is back, the table is A's, B untouched")

	// A remove that keeps the data, then a new deploy.
	lock, _ := in.LockSQL(a)
	if out, err := w.exec(lock, in.ExecCommand()); err != nil {
		t.Fatalf("lock: %v %s", err, out)
	}
	if _, err := psql(a, a.Name, "SELECT 1"); err == nil {
		t.Error("a locked login signed in")
	}
	sql, _ := in.ProvisionSQL(a)
	if _, err := w.exec(sql, in.ExecCommand()); err != nil {
		t.Fatal(err)
	}
	if got, err := psql(a, a.Name, "SELECT body FROM notes"); err != nil || strings.TrimSpace(got) != "kept" {
		t.Errorf("after unlock: %q %v", got, err)
	}
	// A remove that deletes the data.
	drop, _ := in.DropSQL(a)
	for range 2 {
		if out, err := w.exec(drop, in.ExecCommand()); err != nil {
			t.Fatalf("drop: %v %s", err, out)
		}
	}
	left, _ := w.exec("SELECT count(*) FROM pg_database WHERE datname = '"+a.Name+"'; SELECT count(*) FROM pg_roles WHERE rolname = '"+a.Name+"';",
		[]string{"psql", "-X", "-tA", "--username=postgres", "--dbname=postgres"})
	if strings.Fields(left)[0] != "0" || strings.Fields(left)[1] != "0" {
		t.Errorf("after drop: %q", left)
	}
	if _, err := psql(b, b.Name, "SELECT 1"); err != nil {
		t.Errorf("app B lost its database when A's was dropped: %v", err)
	}
	t.Log("locked, opened again, dropped A twice; B untouched")
	mem, _ := docker(t, nil, "stats", "--no-stream", "--format", "{{.MemUsage}}", w.db)
	t.Logf("shared postgres memory with two databases: %s", strings.TrimSpace(mem))
}

func TestDockerMySQL(t *testing.T) {
	in := MySQL
	all := shipped(t)
	res, err := in.Resolve(all["mysql"], Admin{Password: "AdminAdminAdminAdmin0123456789ab", Key: "k"}, "yard.example.com")
	if err != nil {
		t.Fatal(err)
	}
	var env []string
	for _, e := range res.Env {
		env = append(env, e.Name+"="+e.Value)
	}
	w := start(t, in, env, res.Args)
	w.waitFor(func() error {
		_, err := w.exec("SELECT 1;", in.ExecCommand())
		return err
	})
	a, b := dbs(t)
	for _, d := range []Database{a, b, a} {
		sql, err := in.ProvisionSQL(d)
		if err != nil {
			t.Fatal(err)
		}
		if out, err := w.exec(sql, in.ExecCommand()); err != nil {
			t.Fatalf("provision %s: %v %s", d.Name, err, out)
		}
	}
	if c := w.connections(in); c.Max <= 0 || c.Used < 0 {
		t.Errorf("connections %+v", c)
	}
	mysql := func(d Database, dbname, sql string) (string, error) {
		args := []string{"mysql", "--host=mysql", "--user=" + d.Name, "--batch", "--skip-column-names", "-e", sql}
		if dbname != "" {
			args = append(args, dbname)
		}
		return w.client([]string{"MYSQL_PWD=" + d.Password}, args...)
	}
	if _, err := mysql(a, a.Name, "CREATE TABLE notes (id int primary key, body text); INSERT INTO notes VALUES (1, 'kept');"); err != nil {
		t.Fatalf("app A cannot use its own database: %v", err)
	}
	if out, err := mysql(a, b.Name, "SELECT 1"); err == nil {
		t.Errorf("app A used B's database: %s", out)
	} else {
		t.Logf("app A refused by B's database: %v", lastLine(err))
	}
	if out, err := mysql(a, "", "SHOW DATABASES"); err != nil || strings.Contains(out, b.Name) || strings.Contains(out, "mysql\n") {
		t.Errorf("app A sees: %q %v", out, err)
	}
	if _, err := mysql(a, "", "CREATE DATABASE other"); err == nil {
		t.Error("app A made a database")
	}
	if _, err := w.client([]string{"MYSQL_PWD=AdminAdminAdminAdmin0123456789ab"}, "mysql", "--host=mysql", "--user=root", "-e", "SELECT 1"); err == nil {
		t.Error("root signed in from another container")
	} else {
		t.Logf("root refused from another container: %v", lastLine(err))
	}

	dump, _ := in.DumpCommand(a)
	file, err := w.exec("", dump)
	if err != nil || !strings.Contains(file, "CREATE TABLE `notes`") {
		t.Fatalf("dump: %v %q", err, file)
	}
	t.Logf("dump of A: %d bytes", len(file))
	if _, err := mysql(a, a.Name, "UPDATE notes SET body = 'changed'"); err != nil {
		t.Fatal(err)
	}
	restore, _ := in.RestoreCommand(a)
	if out, err := w.exec(file, restore); err != nil {
		t.Fatalf("restore: %v %s", err, out)
	}
	if got, err := mysql(a, a.Name, "SELECT body FROM notes WHERE id = 1"); err != nil || strings.TrimSpace(got) != "kept" {
		t.Errorf("after restore: %q %v", got, err)
	}
	t.Log("restored A's dump: the row is back")

	lock, _ := in.LockSQL(a)
	if out, err := w.exec(lock, in.ExecCommand()); err != nil {
		t.Fatalf("lock: %v %s", err, out)
	}
	if _, err := mysql(a, a.Name, "SELECT 1"); err == nil {
		t.Error("a locked login signed in")
	}
	sql, _ := in.ProvisionSQL(a)
	if _, err := w.exec(sql, in.ExecCommand()); err != nil {
		t.Fatal(err)
	}
	if got, err := mysql(a, a.Name, "SELECT body FROM notes"); err != nil || strings.TrimSpace(got) != "kept" {
		t.Errorf("after unlock: %q %v", got, err)
	}
	drop, _ := in.DropSQL(a)
	for range 2 {
		if out, err := w.exec(drop, in.ExecCommand()); err != nil {
			t.Fatalf("drop: %v %s", err, out)
		}
	}
	if _, err := mysql(a, "", "SELECT 1"); err == nil {
		t.Error("a dropped login signed in")
	}
	if _, err := mysql(b, b.Name, "SELECT 1"); err != nil {
		t.Errorf("app B lost its database: %v", err)
	}
	t.Log("locked, opened again, dropped A twice; B untouched")
	mem, _ := docker(t, nil, "stats", "--no-stream", "--format", "{{.MemUsage}}", w.db)
	t.Logf("shared mysql memory with two databases: %s", strings.TrimSpace(mem))
}

func lastLine(err error) string {
	s := strings.TrimSpace(err.Error())
	if i := strings.LastIndex(s, "\n"); i >= 0 {
		s = s[i+1:]
	}
	return s
}

var _ = recipes.Satisfies
