package engine

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/shareddb"
)

type execCall struct {
	instance string
	cmd      []string
	stdin    string
}

func (c *fakeCluster) EnsureDataNamespace(ctx context.Context) error {
	c.note("data namespace")
	return nil
}

func (c *fakeCluster) SharedAdmin(ctx context.Context, instance string) (shareddb.Admin, error) {
	c.admin = shareddb.Admin{Password: "SharedAdminPassword0123456789abc", Key: "shared-config-hash-key"}
	return c.admin, nil
}

func (c *fakeCluster) ExecShared(ctx context.Context, instance string, cmd []string, stdin io.Reader) error {
	b, _ := io.ReadAll(stdin)
	c.note("exec " + instance)
	c.execs = append(c.execs, execCall{instance: instance, cmd: cmd, stdin: string(b)})
	return c.execErr
}

func (c *fakeCluster) RemoveSharedAccess(ctx context.Context, appID string) error {
	c.accessRemoved = append(c.accessRemoved, appID)
	return nil
}

func errOf(s string) error { return errors.New(s) }

func sharedApp(t *testing.T, name, recipe, instance string) gateway.App {
	app := testApp(t, name, recipe)
	app.Dependencies = []gateway.AppDependency{{As: "db", Recipe: instance, Shared: true, Instance: instance}}
	return app
}

// kinds lists "Kind/name" of the docs applied into ns.
func (c *fakeCluster) appliedIn(ns string) []string {
	var out []string
	for _, a := range c.applies {
		if a.ns != ns {
			continue
		}
		for _, d := range a.docs {
			out = append(out, d["kind"].(string)+"/"+d["metadata"].(map[string]any)["name"].(string))
		}
	}
	return out
}

// An app whose database is shared gets no instance of its own: the shared
// one is made (namespace, administrator, objects), the app's database is
// made on it before the app starts, the app may reach it and nothing else
// may, and the app reads the shared address.
func TestDeploySharedDatabase(t *testing.T) {
	app := sharedApp(t, "stats", "open-webui", "postgres")
	h := newHarness(t, app)
	if _, err := h.e.Run(context.Background(), request("add", app)); err != nil {
		t.Fatalf("run: %v\nlogs:\n%s", err, h.logs)
	}
	for _, k := range h.c.appliedIn("app-stats") {
		if strings.Contains(k, "stats-d-db") {
			t.Errorf("the app got an instance of its own: %s", k)
		}
	}
	data := strings.Join(h.c.appliedIn(shareddb.Namespace), " ")
	for _, want := range []string{"Deployment/postgres", "PersistentVolumeClaim/postgres-v-data", "NetworkPolicy/postgres",
		"NetworkPolicy/postgres-app-" + appID} {
		if !strings.Contains(data, want) {
			t.Errorf("the data namespace lacks %s: %s", want, data)
		}
	}
	// Order: data namespace, the instance, its database, then the app.
	calls := strings.Join(h.c.calls, "\n")
	iData, iExec, iApp := strings.Index(calls, "data namespace"), strings.Index(calls, "exec postgres"), strings.Index(calls, "apply app-stats")
	if iData < 0 || iExec < iData || iApp < iExec {
		t.Fatalf("calls out of order:\n%s", calls)
	}
	db, _ := shareddb.DatabaseName(appID, "db")
	pw := h.g.generated["stats-d-db.password"]
	if pw == "" || len(h.c.execs) != 1 || !strings.Contains(h.c.execs[0].stdin, `CREATE DATABASE "`+db+`"`) ||
		!strings.Contains(h.c.execs[0].stdin, pw) || h.c.execs[0].cmd[0] != "psql" {
		t.Fatalf("provisioning %+v (password %q)", h.c.execs, pw)
	}
	// The app's Secret holds the shared address with its own login.
	url := "postgres://" + db + ":" + pw + "@postgres.hatchyard-data.svc:5432/" + db + "?sslmode=disable"
	found := false
	for _, a := range h.c.applies {
		for _, d := range a.docs {
			if d["kind"] == "Secret" && strings.Contains(toString(d), url) {
				found = true
			}
		}
	}
	if !found {
		t.Error("the app's Secret lacks the shared database's url")
	}
	// The app's NetworkPolicy reaches the instance's port in the data namespace.
	for _, a := range h.c.applies {
		for _, d := range a.docs {
			md := d["metadata"].(map[string]any)
			if d["kind"] != "NetworkPolicy" {
				continue
			}
			s := toString(d)
			switch {
			case md["namespace"] == "app-stats" && md["name"] == "stats":
				if !strings.Contains(s, "kubernetes.io/metadata.name="+shareddb.Namespace+";podSelector=matchLabels=hatchyard.dev/app=postgres") {
					t.Errorf("the app may not reach the shared instance: %s", s)
				}
			case md["name"] == "postgres-app-"+appID:
				if !strings.Contains(s, appID) || !strings.Contains(s, "stats") {
					t.Errorf("access policy: %s", s)
				}
			}
		}
	}
	for _, v := range []string{pw, h.c.admin.Password} {
		if strings.Contains(h.logs.String(), v) {
			t.Fatalf("logs show a password:\n%s", h.logs)
		}
	}
	// A second deploy keeps the password and makes nothing twice.
	h.c.execs = nil
	h.g.secrets.Generated = h.g.generated // what the gateway kept
	if _, err := h.e.Run(context.Background(), request("upgrade", app)); err != nil {
		t.Fatal(err)
	}
	if h.g.generated["stats-d-db.password"] != pw || len(h.c.execs) != 1 || !strings.Contains(h.c.execs[0].stdin, pw) {
		t.Errorf("second deploy: %+v", h.c.execs)
	}
}

// An app recorded before shared databases keeps its own instance.
func TestDeployLegacyKeepsDedicated(t *testing.T) {
	app := testApp(t, "stats", "open-webui")
	h := newHarness(t, app)
	if _, err := h.e.Run(context.Background(), request("add", app)); err != nil {
		t.Fatalf("run: %v\nlogs:\n%s", err, h.logs)
	}
	if !strings.Contains(strings.Join(h.c.appliedIn("app-stats"), " "), "Deployment/stats-d-db") {
		t.Error("the legacy app lost its own instance")
	}
	if len(h.c.appliedIn(shareddb.Namespace)) != 0 || len(h.c.execs) != 0 {
		t.Error("the legacy app touched the shared instance")
	}
}

func TestDeploySharedMySQL(t *testing.T) {
	app := sharedApp(t, "blog", "ghost", "mysql")
	h := newHarness(t, app)
	// The fake answers none of Ghost's first-run setup, so the run ends
	// there; the database was made before Ghost started.
	if _, err := h.e.Run(context.Background(), request("add", app)); err == nil || !strings.Contains(err.Error(), "first-run setup") {
		t.Fatalf("run: %v\nlogs:\n%s", err, h.logs)
	}
	if !strings.Contains(strings.Join(h.c.appliedIn(shareddb.Namespace), " "), "Deployment/mysql") {
		t.Error("no shared mysql")
	}
	if len(h.c.execs) != 1 || !strings.Contains(h.c.execs[0].stdin, "GRANT ALL PRIVILEGES") {
		t.Errorf("mysql provisioning %+v", h.c.execs)
	}
}

func TestRemoveShared(t *testing.T) {
	db, _ := shareddb.DatabaseName(appID, "db")
	for _, purge := range []bool{false, true} {
		app := sharedApp(t, "stats", "open-webui", "postgres")
		h := newHarness(t, app)
		h.c.nothingThere = true // no volumes in the app's namespace
		req := request("remove", app)
		req.Purge = purge
		if _, err := h.e.Run(context.Background(), req); err != nil {
			t.Fatalf("remove (purge %v): %v\n%s", purge, err, h.logs)
		}
		if len(h.c.execs) != 1 {
			t.Fatalf("execs %+v", h.c.execs)
		}
		sql := h.c.execs[0].stdin
		last := h.g.reports[len(h.g.reports)-1]
		if purge {
			if !strings.Contains(sql, `DROP DATABASE IF EXISTS "`+db+`"`) || last.DataKept || !last.Purged {
				t.Errorf("purge: %s %+v", sql, last)
			}
		} else if !strings.Contains(sql, "NOLOGIN") || !last.DataKept || last.State != "removed" {
			t.Errorf("remove: %s %+v", sql, last)
		}
		if len(h.c.accessRemoved) != 1 || h.c.accessRemoved[0] != appID {
			t.Errorf("access not taken away: %v", h.c.accessRemoved)
		}
	}
}

// A shared instance that was never made holds nothing to keep or delete.
func TestRemoveSharedNoInstance(t *testing.T) {
	app := sharedApp(t, "stats", "open-webui", "postgres")
	h := newHarness(t, app)
	h.c.nothingThere = true
	h.c.execErr = cluster.ErrNoSharedInstance
	req := request("remove", app)
	req.Purge = true
	if _, err := h.e.Run(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if last := h.g.reports[len(h.g.reports)-1]; last.State != "removed" || last.DataKept {
		t.Errorf("%+v", last)
	}
}

// A failed drop on purge is reported, so the person can try again.
func TestRemoveSharedPurgeFails(t *testing.T) {
	app := sharedApp(t, "stats", "open-webui", "postgres")
	h := newHarness(t, app)
	h.c.execErr = errOf("the shared postgres is not running")
	req := request("remove", app)
	req.Purge = true
	if _, err := h.e.Run(context.Background(), req); err == nil || !strings.Contains(err.Error(), "could not be deleted") {
		t.Fatalf("err %v", err)
	}
	if last := h.g.reports[len(h.g.reports)-1]; last.State != "failed" {
		t.Errorf("%+v", last)
	}
}
