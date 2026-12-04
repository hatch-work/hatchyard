package vault

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/console/credtypes"
	"github.com/hatch-work/hatchyard/internal/seal"
	_ "modernc.org/sqlite"
)

type fakeDir map[[2]int64]Member

func (d fakeDir) Member(_ context.Context, team, acct int64) (Member, error) {
	m, ok := d[[2]int64{team, acct}]
	if !ok {
		return Member{}, ErrNotFound
	}
	return m, nil
}

type env struct {
	t     *testing.T
	db    *sql.DB
	v     *Vault
	dir   fakeDir
	clock time.Time
	ctx   context.Context
}

const (
	team1 = 1
	team2 = 2
)

var (
	admin = Member{TeamID: team1, AccountID: 10, Role: RoleAdmin}
	dev   = Member{TeamID: team1, AccountID: 11, Role: RoleDeveloper}
	dev2  = Member{TeamID: team1, AccountID: 13, Role: RoleDeveloper}
	con   = Member{TeamID: team1, AccountID: 12, Role: RoleContributor}
	other = Member{TeamID: team2, AccountID: 20, Role: RoleAdmin}
)

func newEnv(t *testing.T) *env {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "v.db")+"?_pragma=foreign_keys(ON)")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(`CREATE TABLE audit (id INTEGER PRIMARY KEY AUTOINCREMENT, at TEXT NOT NULL, account_id INTEGER, action TEXT NOT NULL, detail TEXT NOT NULL DEFAULT '');` + SchemaV1 + SchemaV2); err != nil {
		t.Fatal(err)
	}
	sl, _ := seal.New(bytes.Repeat([]byte{7}, 32))
	types, err := credtypes.Builtin()
	if err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, db: db, dir: fakeDir{}, clock: time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC), ctx: context.Background()}
	for _, m := range []Member{admin, dev, dev2, con, other} {
		e.dir[[2]int64{m.TeamID, m.AccountID}] = m
	}
	con2 := con
	con2.Expires = e.clock.Add(24 * time.Hour)
	e.dir[[2]int64{con.TeamID, con.AccountID}] = con2
	e.v, err = New(Config{DB: db, Sealer: sl, Types: types, Auth: Roles{}, Dir: e.dir, Now: func() time.Time { return e.clock }})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

var (
	ghToken  = "ghp_" + strings.Repeat("G", 36)
	ghToken2 = "ghp_" + strings.Repeat("H", 36)
	awsID    = "AKIA" + strings.Repeat("Z", 16)
	awsSec   = strings.Repeat("s", 40)
)

func (e *env) create(m Member, personal bool, label string) *Credential {
	e.t.Helper()
	c, err := e.v.Create(e.ctx, m, NewCredential{Type: "github.token", Label: label, Personal: personal, Values: map[string]string{"token": ghToken}})
	if err != nil {
		e.t.Fatalf("create %s: %v", label, err)
	}
	return c
}

func TestRoleTable(t *testing.T) {
	e := newEnv(t)
	teamC := e.create(admin, false, "team")
	adminP := e.create(admin, true, "admin's")
	devP := e.create(dev, true, "dev's")
	conP := e.create(con, true, "con's")

	type row struct {
		m    Member
		c    *Credential
		a    Action
		want bool
	}
	var rows []row
	add := func(m Member, c *Credential, want map[Action]bool) {
		for _, a := range []Action{ActionView, ActionReplace, ActionDelete, ActionBind, ActionRequestBind, ActionApproveBind} {
			rows = append(rows, row{m, c, a, want[a]})
		}
	}
	add(admin, teamC, map[Action]bool{ActionView: true, ActionReplace: true, ActionDelete: true, ActionBind: true})
	add(admin, adminP, map[Action]bool{ActionView: true, ActionReplace: true, ActionDelete: true, ActionBind: true, ActionApproveBind: true})
	add(admin, devP, map[Action]bool{ActionView: true, ActionDelete: true, ActionRequestBind: true})
	add(dev, teamC, map[Action]bool{ActionView: true, ActionBind: true})
	add(dev, devP, map[Action]bool{ActionView: true, ActionReplace: true, ActionDelete: true, ActionBind: true, ActionApproveBind: true})
	add(dev, adminP, map[Action]bool{ActionRequestBind: true})
	add(con, teamC, map[Action]bool{})
	add(con, devP, map[Action]bool{})
	add(con, conP, map[Action]bool{ActionView: true, ActionReplace: true, ActionDelete: true})
	add(other, teamC, map[Action]bool{})
	add(other, devP, map[Action]bool{})
	for _, r := range rows {
		if got := e.v.Can(r.m, r.a, r.c); got != r.want {
			t.Errorf("%s (%s) %s %q: %v, want %v", r.m.Role, itoa(r.m.AccountID), r.a, r.c.Label, got, r.want)
		}
	}
	// Creating: team credentials are for admins; anyone makes their own.
	for _, m := range []Member{dev, con} {
		if _, err := e.v.Create(e.ctx, m, NewCredential{Type: "github.token", Label: "x", Values: map[string]string{"token": ghToken}}); !errors.Is(err, ErrForbidden) {
			t.Errorf("%s made a team credential: %v", m.Role, err)
		}
	}
	// What each sees.
	for _, c := range []struct {
		m    Member
		want string
	}{{admin, "team admin's con's dev's"}, {dev, "team dev's"}, {con, "con's"}, {other, ""}} {
		cs, _ := e.v.List(e.ctx, c.m)
		var got []string
		for _, x := range cs {
			got = append(got, x.Label)
		}
		if strings.Join(got, " ") != c.want {
			t.Errorf("%s sees %v, want %s", c.m.Role, got, c.want)
		}
	}
	// Another team's id is not found, whatever the role.
	if _, err := e.v.Get(e.ctx, other, teamC.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("other team get: %v", err)
	}
	if err := e.v.Delete(e.ctx, other, teamC.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("other team delete: %v", err)
	}
	// An expired member can do nothing.
	e.clock = e.clock.Add(48 * time.Hour)
	expired := e.dir[[2]int64{con.TeamID, con.AccountID}]
	if e.v.Can(expired, ActionView, conP) {
		t.Fatal("an expired contributor can still see their credential")
	}
}

func TestPersonalBindingNeedsOwner(t *testing.T) {
	e := newEnv(t)
	devP := e.create(dev, true, "dev's")
	// The admin cannot bind it, only ask.
	if err := e.v.Bind(e.ctx, admin, devP.ID, "app-1"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("admin bind: %v", err)
	}
	if err := e.v.RequestBind(e.ctx, admin, devP.ID, "app-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.v.Resolve(e.ctx, team1, "app-1", Ref{CredentialID: devP.ID}); !errors.Is(err, ErrUnusable) {
		t.Fatalf("resolved before approval: %v", err)
	}
	// Another developer cannot approve it; the owner can.
	if err := e.v.ApproveBind(e.ctx, dev2, devP.ID, "app-1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("dev2 approve: %v", err)
	}
	if err := e.v.ApproveBind(e.ctx, admin, devP.ID, "app-1"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("admin approve: %v", err)
	}
	if err := e.v.ApproveBind(e.ctx, dev, devP.ID, "app-1"); err != nil {
		t.Fatal(err)
	}
	vals, err := e.v.Resolve(e.ctx, team1, "app-1", Ref{CredentialID: devP.ID})
	if err != nil || vals["token"] != ghToken {
		t.Fatalf("resolve after approval: %v", err)
	}
	// Bound to app-1 only.
	if _, err := e.v.Resolve(e.ctx, team1, "app-2", Ref{CredentialID: devP.ID}); !errors.Is(err, ErrUnusable) {
		t.Fatalf("resolved for another app: %v", err)
	}
	users, _ := e.v.UsersOf(e.ctx, team1, devP.ID)
	if len(users) != 1 || users[0].AppRef != "app-1" || users[0].State != BindingActive {
		t.Fatalf("users = %+v", users)
	}
	// Contributors do not bind.
	conP := e.create(con, true, "con's")
	if err := e.v.Bind(e.ctx, con, conP.ID, "app-1"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("contributor bind: %v", err)
	}
	// ForApp gives the bound values.
	teamC := e.create(admin, false, "team")
	if err := e.v.Bind(e.ctx, dev, teamC.ID, "app-1"); err != nil {
		t.Fatal(err)
	}
	all, err := e.v.ForApp(e.ctx, team1, "app-1")
	if err != nil || len(all) != 2 || all[teamC.ID]["token"] != ghToken {
		t.Fatalf("for app: %v %d", err, len(all))
	}
	if all, _ := e.v.ForApp(e.ctx, team2, "app-1"); len(all) != 0 {
		t.Fatal("another team's app got the credentials")
	}
}

func TestResolve(t *testing.T) {
	e := newEnv(t)
	teamC := e.create(admin, false, "team")
	// Not bound to anything: refused, by id or by type, with or without an app.
	for _, app := range []string{"", "app"} {
		for _, ref := range []Ref{{CredentialID: teamC.ID}, {Type: "github.token", Owner: "team"}} {
			if _, err := e.v.Resolve(e.ctx, team1, app, ref); !errors.Is(err, ErrUnusable) {
				t.Fatalf("unbound team credential, app %q: %v", app, err)
			}
		}
	}
	// A contributor cannot bind it; a developer can.
	if err := e.v.Bind(e.ctx, con, teamC.ID, "app"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("contributor bound a team credential: %v", err)
	}
	if err := e.v.Bind(e.ctx, dev, teamC.ID, "app"); err != nil {
		t.Fatal(err)
	}
	if users, _ := e.v.UsersOf(e.ctx, team1, teamC.ID); len(users) != 1 || users[0].BoundBy != dev.AccountID {
		t.Fatalf("binding does not record who bound it: %+v", users)
	}
	if users, _ := e.v.UsersOf(e.ctx, team2, teamC.ID); len(users) != 0 {
		t.Fatal("another team lists the bindings")
	}
	vals, err := e.v.Resolve(e.ctx, team1, "app", Ref{Type: "github.token", Owner: "team"})
	if err != nil || vals["token"] != ghToken {
		t.Fatalf("by type: %v", err)
	}
	if _, err := e.v.Resolve(e.ctx, team1, "", Ref{CredentialID: teamC.ID}); !errors.Is(err, ErrUnusable) {
		t.Fatalf("empty app: %v", err)
	}
	if _, err := e.v.Resolve(e.ctx, team1, "other-app", Ref{CredentialID: teamC.ID}); !errors.Is(err, ErrUnusable) {
		t.Fatalf("another app: %v", err)
	}
	c, _ := e.v.Get(e.ctx, admin, teamC.ID)
	if !c.LastUsedAt.Equal(e.clock) {
		t.Fatalf("last used = %v", c.LastUsedAt)
	}
	if _, err := e.v.Resolve(e.ctx, team2, "app", Ref{CredentialID: teamC.ID}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another team resolved it: %v", err)
	}
	e.create(admin, false, "team 2")
	if _, err := e.v.Resolve(e.ctx, team1, "app", Ref{Type: "github.token", Owner: "team"}); !errors.Is(err, ErrAmbiguous) {
		t.Fatalf("two matches: %v", err)
	}
	for _, owner := range []string{"", "x", "0", "-1", "011"} {
		if _, err := e.v.Resolve(e.ctx, team1, "app", Ref{Type: "github.token", Owner: owner}); !errors.Is(err, ErrNotFound) {
			t.Errorf("owner %q: %v", owner, err)
		}
	}
	// A personal credential whose owner left, or whose access ended, does
	// not resolve even when bound.
	devP := e.create(dev, true, "dev's")
	if err := e.v.Bind(e.ctx, dev, devP.ID, "app"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.v.Resolve(e.ctx, team1, "app", Ref{Type: "github.token", Owner: itoa(dev.AccountID)}); err != nil {
		t.Fatalf("bound personal: %v", err)
	}
	delete(e.dir, [2]int64{team1, dev.AccountID})
	if _, err := e.v.Resolve(e.ctx, team1, "app", Ref{CredentialID: devP.ID}); !errors.Is(err, ErrUnusable) {
		t.Fatalf("owner gone: %v", err)
	}
	// Orphaned: never resolves.
	if _, err := e.db.Exec(`UPDATE credentials SET orphaned_at = 'x' WHERE id = ?`, teamC.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.v.Resolve(e.ctx, team1, "app", Ref{CredentialID: teamC.ID}); !errors.Is(err, ErrUnusable) {
		t.Fatalf("orphaned: %v", err)
	}
}

func TestSealBindsTeamCredentialVersionField(t *testing.T) {
	e := newEnv(t)
	c, err := e.v.Create(e.ctx, admin, NewCredential{Type: "aws.access_key", Label: "aws", Values: map[string]string{"id": awsID, "secret": awsSec, "region": "eu-west-1"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.v.openAll(c); err != nil {
		t.Fatal(err)
	}
	var stored map[string][]byte
	json.Unmarshal(c.sealed, &stored)
	for k, b := range stored {
		if bytes.Contains(b, []byte(awsSec)) || bytes.Contains(b, []byte(awsID)) {
			t.Fatal("a value is stored in the clear")
		}
		if _, err := e.v.seal.Open(b, aad(c.TeamID, c.ID, c.Version, k)); err != nil {
			t.Fatalf("right additional data: %v", err)
		}
		for _, wrong := range [][]byte{
			aad(team2, c.ID, c.Version, k),
			aad(c.TeamID, strings.Repeat("0", 32), c.Version, k),
			aad(c.TeamID, c.ID, c.Version+1, k),
			aad(c.TeamID, c.ID, c.Version, k+"x"),
		} {
			if _, err := e.v.seal.Open(b, wrong); err == nil {
				t.Fatalf("opened with wrong additional data %s", wrong)
			}
		}
	}
	// A field swapped onto another field does not open.
	stored["id"], stored["secret"] = stored["secret"], stored["id"]
	swapped, _ := json.Marshal(stored)
	c2 := *c
	c2.sealed = swapped
	if _, err := e.v.openAll(&c2); !errors.Is(err, ErrUnseal) {
		t.Fatalf("swapped fields opened: %v", err)
	}
	// A row moved to another team does not open.
	c3 := *c
	c3.TeamID = team2
	if _, err := e.v.openAll(&c3); !errors.Is(err, ErrUnseal) {
		t.Fatalf("moved row opened: %v", err)
	}
}

func TestReplaceBumpsVersionAndKeepsEmptyFields(t *testing.T) {
	e := newEnv(t)
	c, err := e.v.Create(e.ctx, admin, NewCredential{Type: "aws.access_key", Label: "aws", Values: map[string]string{"id": awsID, "secret": awsSec, "region": "eu-west-1"}})
	if err != nil {
		t.Fatal(err)
	}
	nc, err := e.v.Replace(e.ctx, admin, c.ID, "", map[string]string{"id": "", "secret": strings.Repeat("t", 40), "region": ""})
	if err != nil {
		t.Fatal(err)
	}
	if nc.Version != 2 || nc.Label != "aws" {
		t.Fatalf("after replace: %+v", nc)
	}
	vals, _ := e.v.openAll(nc)
	if vals["id"] != awsID || vals["secret"] != strings.Repeat("t", 40) || vals["region"] != "eu-west-1" {
		t.Fatal("replace did not keep the empty fields and change the given one")
	}
	if _, err := e.v.Replace(e.ctx, admin, c.ID, "", map[string]string{"secret": "short"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad value: %v", err)
	}
	if _, err := e.v.Replace(e.ctx, dev, c.ID, "", nil); !errors.Is(err, ErrForbidden) {
		t.Fatalf("developer replaced a team credential: %v", err)
	}
	hints, err := e.v.Hints(e.ctx, admin, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range hints {
		switch h.Name {
		case "id":
			if h.Last4 != "ZZZZ" || !h.Set {
				t.Errorf("id hint %+v", h)
			}
		case "secret":
			if h.Last4 != "" || !h.Set {
				t.Errorf("a secret field shows characters: %+v", h)
			}
		case "region":
			if h.Last4 != "st-1" {
				t.Errorf("region hint %+v", h)
			}
		}
	}
}

// Every audit row the vault writes is free of values.
func TestAuditHasNoValues(t *testing.T) {
	e := newEnv(t)
	c := e.create(admin, false, "team")
	e.v.Replace(e.ctx, admin, c.ID, "renamed", map[string]string{"token": ghToken2})
	e.v.Bind(e.ctx, admin, c.ID, "app")
	e.v.Resolve(e.ctx, team1, "app", Ref{CredentialID: c.ID})
	e.v.ForApp(e.ctx, team1, "app")
	e.v.Unbind(e.ctx, admin, c.ID, "app")
	p := e.create(dev, true, "dev's")
	e.v.RequestBind(e.ctx, admin, p.ID, "app")
	e.v.ApproveBind(e.ctx, dev, p.ID, "app")
	e.v.Delete(e.ctx, admin, c.ID)
	rows, err := e.db.Query(`SELECT action, detail FROM audit`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	seen := map[string]bool{}
	for rows.Next() {
		var action, detail string
		rows.Scan(&action, &detail)
		seen[action] = true
		for _, v := range []string{ghToken, ghToken2, ghToken[len(ghToken)-4:]} {
			if strings.Contains(detail, v) {
				t.Fatalf("audit row %s holds a value", action)
			}
		}
	}
	for _, a := range []string{"credential_created", "credential_replaced", "credential_bound", "credential_used", "credential_unbound",
		"credential_bind_requested", "credential_bind_approved", "credential_deleted"} {
		if !seen[a] {
			t.Errorf("no %s audit row", a)
		}
	}
}

func TestCreateRefusesBadInput(t *testing.T) {
	e := newEnv(t)
	for name, in := range map[string]NewCredential{
		"unknown type":  {Type: "nope", Label: "x", Values: map[string]string{"token": ghToken}},
		"empty label":   {Type: "github.token", Label: " ", Values: map[string]string{"token": ghToken}},
		"long label":    {Type: "github.token", Label: strings.Repeat("x", MaxLabel+1), Values: map[string]string{"token": ghToken}},
		"control label": {Type: "github.token", Label: "a\nb", Values: map[string]string{"token": ghToken}},
		"bad token":     {Type: "github.token", Label: "x", Values: map[string]string{"token": "nope"}},
		"extra field":   {Type: "github.token", Label: "x", Values: map[string]string{"token": ghToken, "x": "y"}},
	} {
		_, err := e.v.Create(e.ctx, admin, in)
		if !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
		if err != nil && strings.Contains(err.Error(), ghToken) {
			t.Errorf("%s: the error holds the value", name)
		}
	}
}
