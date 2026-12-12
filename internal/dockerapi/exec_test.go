package dockerapi

import (
	"bytes"
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/dockerguard"
	"github.com/hatch-work/hatchyard/internal/shareddb"
)

const dbName = "hy0123456789abcdef0123456789"

func TestExecAllowList(t *testing.T) {
	appL := managed(app, dockerguard.LabelRole, dockerguard.RoleApp)
	depL := managed(app, dockerguard.LabelRole, dockerguard.RoleDependency)
	pgL := managed("shared-postgres", dockerguard.LabelRole, dockerguard.RoleShared)
	myL := managed("shared-mysql", dockerguard.LabelRole, dockerguard.RoleShared)
	d := shareddb.Database{Name: dbName}
	pgDump, _ := shareddb.Postgres.DumpCommand(d)
	pgRestore, _ := shareddb.Postgres.RestoreCommand(d)
	myDump, _ := shareddb.MySQL.DumpCommand(d)
	myRestore, _ := shareddb.MySQL.RestoreCommand(d)
	probe := func(u string) []string { return []string{dockerguard.ProbeBinary, "request", u} }

	ok := []struct {
		labels map[string]string
		argv   []string
	}{
		{appL, probe("http://127.0.0.1:3001/")},
		{appL, probe("http://127.0.0.1:8080/api/health?full=1")},
		{depL, probe("http://127.0.0.1:5678/setup")},
		{appL, []string{dockerguard.ProbeBinary, "call", "http://127.0.0.1:3001/api/setup"}},
		{pgL, shareddb.Postgres.ExecCommand()},
		{pgL, pgDump},
		{pgL, pgRestore},
		{myL, shareddb.MySQL.ExecCommand()},
		{myL, myDump},
		{myL, myRestore},
	}
	for _, c := range ok {
		if err := execAllowed(c.labels, c.argv); err != nil {
			t.Errorf("%q in %v refused: %v", c.argv, c.labels[dockerguard.LabelApp], err)
		}
	}

	bad := []struct {
		labels map[string]string
		argv   []string
	}{
		{appL, []string{"sh", "-c", "id"}},
		{appL, []string{dockerguard.ProbeBinary, "http", "3001", "/", "x"}},
		{appL, probe("http://192.0.2.1:3001/")},
		{appL, probe("http://169.254.169.254/latest/meta-data/")},
		{appL, probe("http://127.0.0.1:3001")},
		{appL, probe("http://127.0.0.1:03001/")},
		{appL, probe("http://127.0.0.1:70000/")},
		{appL, probe("http://127.0.0.1:3001/a b")},
		{appL, probe("http://127.0.0.1:3001/../etc")},
		{appL, probe("http://127.0.0.1:3001/#x")},
		{appL, probe("http://user@127.0.0.1:3001/")},
		{appL, probe("https://127.0.0.1:3001/")},
		{appL, append(probe("http://127.0.0.1:3001/"), "extra")},
		{appL, []string{"/bin/hy-probe", "request", "http://127.0.0.1:3001/"}},
		{appL, []string{dockerguard.ProbeBinary, "call", "http://192.0.2.1:3001/"}},
		{appL, []string{dockerguard.ProbeBinary, "exec", "http://127.0.0.1:3001/"}},
		{pgL, []string{dockerguard.ProbeBinary, "call", "http://127.0.0.1:5432/"}},
		{appL, shareddb.Postgres.ExecCommand()},
		{pgL, probe("http://127.0.0.1:5432/")},
		{pgL, shareddb.MySQL.ExecCommand()},
		{pgL, myDump},
		{pgL, []string{"psql", "-c", "DROP DATABASE postgres"}},
		{pgL, []string{"pg_dump", "--format=custom", "--username=postgres", "--dbname=postgres"}},
		{pgL, append(pgDump, "--extra")},
		{myL, []string{"sh", "-c", "mysql -e 'select 1'"}},
		{managed("shared-redis", dockerguard.LabelRole, dockerguard.RoleShared), shareddb.Postgres.ExecCommand()},
		{managed(app, dockerguard.LabelRole, dockerguard.RolePrepare), probe("http://127.0.0.1:3001/")},
		{managed(app), probe("http://127.0.0.1:3001/")},
	}
	for _, c := range bad {
		if err := execAllowed(c.labels, c.argv); err == nil {
			t.Errorf("%q in %v (role %q) allowed", c.argv, c.labels[dockerguard.LabelApp], c.labels[dockerguard.LabelRole])
		}
	}
}

func TestProbeRequestURL(t *testing.T) {
	u, err := ProbeRequestURL(3001, "/api/status")
	if err != nil || u != "http://127.0.0.1:3001/api/status" || !probeURLOK(u) {
		t.Errorf("%q %v", u, err)
	}
	for _, c := range []struct {
		port int
		path string
	}{{0, "/"}, {65536, "/"}, {80, ""}, {80, "x"}, {80, "/a\nb"}, {80, "/.."}, {80, "/a?b c"}} {
		if _, err := ProbeRequestURL(c.port, c.path); err == nil {
			t.Errorf("ProbeRequestURL(%d, %q) worked", c.port, c.path)
		}
	}
}

func TestExecAllowed(t *testing.T) {
	f, c := newFake(t)
	f.addContainer("hy-"+app, managed(app, dockerguard.LabelRole, dockerguard.RoleApp), "running")
	f.addContainer("hy-shared-postgres", managed("shared-postgres", dockerguard.LabelRole, dockerguard.RoleShared), "running")
	ctx := context.Background()

	u, _ := ProbeRequestURL(3001, "/")
	var out bytes.Buffer
	exit, stderr, err := c.ExecAllowed(ctx, "hy-"+app, []string{dockerguard.ProbeBinary, "request", u}, nil, &out)
	if err != nil || exit != 0 || out.String() != "out:" || stderr != "warn" {
		t.Fatalf("probe: exit %d stderr %q out %q err %v", exit, stderr, out.String(), err)
	}

	out.Reset()
	f.execExit = 3
	exit, _, err = c.ExecAllowed(ctx, "hy-shared-postgres", shareddb.Postgres.ExecCommand(), strings.NewReader("SELECT 1;\n"), &out)
	if err != nil || exit != 3 || out.String() != "out:SELECT 1;\n" || f.execIn != "SELECT 1;\n" {
		t.Fatalf("sql: exit %d out %q in %q err %v", exit, out.String(), f.execIn, err)
	}
	if len(f.execs) != 2 {
		t.Fatalf("execs %v", f.execs)
	}

	// Refused before the daemon is asked.
	before := f.called("POST /containers/")
	if _, _, err := c.ExecAllowed(ctx, "hy-"+app, []string{"sh", "-c", "id"}, nil, nil); err == nil {
		t.Error("a shell ran")
	}
	if _, _, err := c.ExecAllowed(ctx, "hy-shared-postgres", []string{"psql", "-c", "SELECT 1"}, nil, nil); err == nil {
		t.Error("psql with a command line ran")
	}
	f.addContainer("theirs", map[string]string{"x": "y"}, "running")
	if _, _, err := c.ExecAllowed(ctx, "theirs", []string{dockerguard.ProbeBinary, "request", u}, nil, nil); err == nil {
		t.Error("ran in a container Hatchyard did not make")
	}
	f.addContainer("hy-caddy", managed("hatchyard", dockerguard.LabelRole, dockerguard.RoleCaddy), "running")
	if _, _, err := c.ExecAllowed(ctx, "hy-caddy", []string{dockerguard.ProbeBinary, "request", u}, nil, nil); err == nil {
		t.Error("ran in Hatchyard's own container")
	}
	f.addContainer("hy-stopped", managed(app, dockerguard.LabelRole, dockerguard.RoleApp), "exited")
	if _, _, err := c.ExecAllowed(ctx, "hy-stopped", []string{dockerguard.ProbeBinary, "request", u}, nil, nil); err == nil {
		t.Error("ran in a stopped container")
	}
	if n := f.called("POST /containers/"); n != before {
		t.Errorf("%d exec calls reached the daemon for refused commands", n-before)
	}
}

func TestNetworkSubnets(t *testing.T) {
	f, c := newFake(t)
	n := &Network{ID: "theirs", Name: "theirs"}
	n.IPAM.Config = append(n.IPAM.Config, struct {
		Subnet string `json:"Subnet"`
	}{"192.0.2.0/24"})
	f.networks["theirs"] = n
	got, err := c.NetworkSubnets(context.Background())
	if err != nil || len(got) != 1 || got[0] != "192.0.2.0/24" {
		t.Fatalf("%v %v", got, err)
	}
}

// TestExecHasOneCaller: the exec endpoint is called from exec.go only, and
// ExecAllowed has exactly one caller in the whole module, in the Docker
// runtime. A new caller is a new way to run a command in a container and
// needs a review of its own.
func TestExecHasOneCaller(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), `/exec`) != (file == "exec.go") {
			t.Errorf("%s names the exec endpoint", file)
		}
	}

	root := filepath.Join("..", "..")
	call := regexp.MustCompile(`\.ExecAllowed\(`)
	var sites []string
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if n := d.Name(); p != root && (strings.HasPrefix(n, ".") || n == "node_modules" || n == "testdata") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		for range call.FindAllIndex(b, -1) {
			sites = append(sites, filepath.ToSlash(p))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(sites) != 1 || !strings.HasPrefix(sites[0], "../../internal/dockerruntime/") {
		t.Errorf("ExecAllowed is called from %v; want one call, in internal/dockerruntime", sites)
	}
}
