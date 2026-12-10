package console

import (
	"bytes"
	"database/sql"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A database from before workspaces belonged to the team keeps every
// install and order, and each one gets a team: its adder's, or, for an
// adder in no team, a new team of their own with them as its admin.
func TestTeamMigrationBackfills(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", path+"?_pragma=foreign_keys(ON)")
	if err != nil {
		t.Fatal(err)
	}
	const prev = 16
	for _, m := range migrations[:prev] {
		if _, err := db.Exec(m); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`UPDATE schema_version SET version = ?`, prev); err != nil {
		t.Fatal(err)
	}
	a, b, c := strings.Repeat("a", 32), strings.Repeat("b", 32), strings.Repeat("c", 32)
	o1, o2 := "o1"+strings.Repeat("1", 30), "o2"+strings.Repeat("2", 30)
	now := ts(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC))
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO accounts (id, email, password_hash, admin, created_at) VALUES (3, 'old.admin@example.test', 'h3', 1, ?), (7, 'old-dev@example.test', 'h7', 0, ?), (9, 'gone@example.test', 'h9', 0, ?)`, []any{now, now, now}},
		{`INSERT INTO teams (id, name, created_at) VALUES (3, 'Old team', ?)`, []any{now}},
		{`INSERT INTO memberships (team_id, account_id, role, created_at) VALUES (3, 3, 'admin', ?), (3, 7, 'developer', ?)`, []any{now, now}},
		{`INSERT INTO installs (id, account_id, name, url, install_id, sealed_key, created_at) VALUES
			(?, 3, 'Admin box', 'https://a.example.test', 'gw-a', X'0a0b', ?),
			(?, 7, 'Dev box', 'https://b.example.test', 'gw-b', X'0b0c', ?),
			(?, 9, 'Gone box', 'https://c.example.test', 'gw-c', X'0c0d', ?)`, []any{a, now, b, now, c, now}},
		{`INSERT INTO orders (id, account_id, name, state, token_expires_at, region, size, image, install_row, created_at, updated_at) VALUES
			(?, 3, 'Ordered', 'ready', ?, 'r', 's', 'i', ?, ?, ?),
			(?, 9, 'Gone order', 'failed', ?, 'r', 's', 'i', NULL, ?, ?)`, []any{o1, now, a, now, now, o2, now, now, now}},
	} {
		if _, err := db.Exec(q.sql, q.args...); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()

	st, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var version int
	if err := st.db.QueryRow(`SELECT version FROM schema_version`).Scan(&version); err != nil || version != len(migrations) {
		t.Fatalf("schema version %d %v", version, err)
	}
	teamOfRow := func(table, id string) int64 {
		t.Helper()
		var team sql.NullInt64
		if err := st.db.QueryRow(`SELECT team_id FROM `+table+` WHERE id = ?`, id).Scan(&team); err != nil {
			t.Fatalf("%s %s: %v", table, id, err)
		}
		return team.Int64
	}
	if teamOfRow("installs", a) != 3 || teamOfRow("installs", b) != 3 {
		t.Errorf("installs a and b: teams %d and %d, want 3", teamOfRow("installs", a), teamOfRow("installs", b))
	}
	if teamOfRow("orders", o1) != 3 {
		t.Errorf("order o1: team %d, want 3", teamOfRow("orders", o1))
	}
	gone := teamOfRow("installs", c)
	if gone == 0 || gone == 3 || teamOfRow("orders", o2) != gone {
		t.Errorf("install c team %d, order o2 team %d: want one new team", gone, teamOfRow("orders", o2))
	}
	m, err := st.MembershipOf(9)
	if err != nil || m.TeamID != gone || m.Role != RoleAdmin {
		t.Errorf("account 9 after the migration: %+v %v", m, err)
	}
	var name string
	if err := st.db.QueryRow(`SELECT name FROM teams WHERE id = ?`, gone).Scan(&name); err != nil || name != "gone@example.test" {
		t.Errorf("the new team's name: %q %v", name, err)
	}
	for _, table := range []string{"installs", "orders"} {
		var nulls int
		if err := st.db.QueryRow(`SELECT count(*) FROM ` + table + ` WHERE team_id IS NULL`).Scan(&nulls); err != nil || nulls != 0 {
			t.Errorf("%s without a team: %d %v", table, nulls, err)
		}
	}
	var installs, orders int
	st.db.QueryRow(`SELECT count(*) FROM installs`).Scan(&installs)
	st.db.QueryRow(`SELECT count(*) FROM orders`).Scan(&orders)
	if installs != 3 || orders != 2 {
		t.Fatalf("rows after the migration: %d installs, %d orders", installs, orders)
	}
	for id, want := range map[string]struct {
		key       []byte
		name, url string
	}{
		a: {[]byte{0x0a, 0x0b}, "Admin box", "https://a.example.test"},
		b: {[]byte{0x0b, 0x0c}, "Dev box", "https://b.example.test"},
		c: {[]byte{0x0c, 0x0d}, "Gone box", "https://c.example.test"},
	} {
		var key []byte
		var name, u string
		if err := st.db.QueryRow(`SELECT sealed_key, name, url FROM installs WHERE id = ?`, id).Scan(&key, &name, &u); err != nil ||
			!bytes.Equal(key, want.key) || name != want.name || u != want.url {
			t.Errorf("install %s changed: %x %q %q %v", id[:4], key, name, u, err)
		}
	}
	// The adder is kept as "added by".
	in, err := st.Install(3, b)
	if err != nil || in.AccountID != 7 || in.TeamID != 3 {
		t.Errorf("install b through the store: %+v %v", in, err)
	}
	// Opening it again runs nothing twice.
	st.Close()
	st2, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	st2.Close()
}

// spareTeam adds a team with no members, so the teams made after it have
// ids that differ from their accounts' ids: a test that mixes the two up
// then fails.
func spareTeam(t *testing.T, e *testEnv) {
	t.Helper()
	if _, err := e.store.db.Exec(`INSERT INTO teams (name, created_at) VALUES ('Spare', ?)`, ts(e.clock.Now())); err != nil {
		t.Fatal(err)
	}
}

// seedTeamInstall stores an install of g in the team, added by acct, the
// way the store is meant to be used: with the team's id.
func seedTeamInstall(t *testing.T, e *testEnv, teamID, acct int64, name string, g *fakeGateway) string {
	t.Helper()
	id, err := newRowID()
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := e.srv.sealer.Seal(id, []byte(g.key))
	if err != nil {
		t.Fatal(err)
	}
	if err := e.store.CreateInstall(Install{ID: id, TeamID: teamID, AccountID: acct, Name: name, URL: g.URL(),
		InstallID: g.installID, SealedKey: sealed, CreatedAt: e.clock.Now()}); err != nil {
		t.Fatal(err)
	}
	return id
}

// seedLegacyInstall stores a second install of g's stack in the team, as
// members could add before installs belonged to the team (the migration
// keeps such rows). CreateInstall refuses it now, so it is written as the
// old console wrote it.
func seedLegacyInstall(t *testing.T, e *testEnv, teamID, acct int64, name string, g *fakeGateway) string {
	t.Helper()
	id, err := newRowID()
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := e.srv.sealer.Seal(id, []byte(g.key))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.db.Exec(`INSERT INTO installs (`+installInsertColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, teamID, acct, name, g.URL(), g.installID, sealed, ts(e.clock.Now()), ""); err != nil {
		t.Fatal(err)
	}
	return id
}

// workspaceTeam is an admin with a developer and a contributor in the same
// team, and one workspace the admin added.
type workspaceTeam struct {
	e                     *testEnv
	g                     *fakeGateway
	admin, dev, con       *browser
	adminID, devID, conID int64
	team                  int64
	id                    string
}

func newWorkspaceTeam(t *testing.T) *workspaceTeam {
	t.Helper()
	e := newInstallEnv(t)
	f := &workspaceTeam{e: e, g: newFakeGateway(t, gwKeyA, gwInstallID)}
	f.admin, f.adminID = e.signedInBrowser("boss@example.test", "192.0.2.120")
	f.dev, f.devID = joinTeam(t, f.admin, "dev@example.test", "developer", "", "192.0.2.121")
	f.con, f.conID = joinTeam(t, f.admin, "con@example.test", "contributor", "30", "192.0.2.122")
	f.team = teamOf(t, e, f.adminID)
	f.id = seedTeamInstall(t, e, f.team, f.adminID, "Team box", f.g)
	return f
}

func TestDeveloperSeesAdminsWorkspace(t *testing.T) {
	f := newWorkspaceTeam(t)
	base := "/installs/" + f.id
	for _, p := range []string{base, base + "/apps", base + "/apps?view=fit", base + "/calls", base + "/scans"} {
		if rec := f.dev.do("GET", p, nil); rec.Code != http.StatusOK {
			t.Errorf("developer GET %s: %d", p, rec.Code)
		}
	}
	sw := between(f.dev.do("GET", "/workspaces", nil).Body.String(), `<details class="switcher"`, `</details>`)
	if !strings.Contains(sw, base) || !strings.Contains(sw, "Team box") {
		t.Errorf("the admin's workspace is not in the developer's switcher: %s", sw)
	}
	if body := f.dev.do("GET", "/search?q=Team+box", nil).Body.String(); !strings.Contains(body, base) {
		t.Error("search does not find the team's workspace for the developer")
	}
}

// fillPattern turns a route pattern into a path: {id} is the install, every
// other wildcard is "x".
func fillPattern(pattern, id string) (string, string) {
	method, path, _ := strings.Cut(pattern, " ")
	path = strings.Replace(path, "{id}", id, 1)
	for {
		i := strings.Index(path, "{")
		if i < 0 {
			break
		}
		j := strings.Index(path[i:], "}")
		path = path[:i] + "x" + path[i+j+1:]
	}
	return method, path
}

func TestOtherTeamGets404Everywhere(t *testing.T) {
	f := newWorkspaceTeam(t)
	outsider, _ := f.e.signedInBrowser("outsider@example.test", "192.0.2.123")
	if _, err := f.e.store.RemoveMember(f.team, f.devID, f.e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	f.dev.mustSignIn("dev@example.test", "a long test password")
	routes := installRoutes(f.e.srv)
	before := f.g.hits.Load()
	for who, b := range map[string]*browser{"another team's member": outsider, "a removed member": f.dev} {
		tok := b.csrf("/account")
		for _, rt := range routes {
			method, path := fillPattern(rt.pattern, f.id)
			var form url.Values
			if method == "POST" {
				form = url.Values{"csrf": {tok}, "name": {"taken over"}}
			}
			if rec := b.do(method, path, form); rec.Code != http.StatusNotFound {
				t.Errorf("%s: %s %s: %d", who, method, path, rec.Code)
			}
		}
	}
	if f.g.hits.Load() != before {
		t.Fatal("a request from outside the team reached the team's gateway")
	}
	if in, err := f.e.store.Install(f.team, f.id); err != nil || in.Name != "Team box" {
		t.Fatalf("the team's workspace changed: %+v %v", in, err)
	}
}

func TestContributorSeesWorkspaceReadOnly(t *testing.T) {
	f := newWorkspaceTeam(t)
	base := "/installs/" + f.id
	for _, p := range []string{base, base + "/apps"} {
		if rec := f.con.do("GET", p, nil); rec.Code != http.StatusOK {
			t.Errorf("contributor GET %s: %d", p, rec.Code)
		}
	}
	tok := f.con.csrf(base + "/apps")
	if rec := f.con.do("POST", base+"/apps", url.Values{"csrf": {tok}, "recipe": {"uptime-kuma"}, "name": {"kuma"}, "size": {"small"}}); rec.Code != http.StatusForbidden {
		t.Fatalf("contributor installing an app: %d", rec.Code)
	}
}

func TestInstallStaysWithTeamAfterAdderLeaves(t *testing.T) {
	e := newInstallEnv(t)
	g := newFakeGateway(t, gwKeyA, gwInstallID)
	first, firstID := e.signedInBrowser("first@example.test", "192.0.2.130")
	second, _ := joinTeam(t, first, "second@example.test", "admin", "", "192.0.2.131")
	team := teamOf(t, e, firstID)
	id := first.mustAddInstall("First's box", g.URL(), gwKeyA)
	tok := second.csrf("/team")
	if rec := second.do("POST", "/team/members/"+itoa(firstID)+"/remove", url.Values{"csrf": {tok}}); rec.Code != http.StatusOK {
		t.Fatalf("remove: %d %s", rec.Code, rec.Body.String())
	}
	ins, err := e.store.ListInstalls(team)
	if err != nil || len(ins) != 1 || ins[0].ID != id || ins[0].AccountID != firstID {
		t.Fatalf("the team's workspaces after the adder left: %+v %v", ins, err)
	}
	if rec := second.do("GET", "/installs/"+id, nil); rec.Code != http.StatusOK {
		t.Fatalf("the remaining admin opens it: %d", rec.Code)
	}
}

func TestSameGatewayTwiceInOneTeamRefused(t *testing.T) {
	e := newInstallEnv(t)
	a := e.addAccount("a@example.test", "a long test password", false)
	other := e.addAccount("other@example.test", "a long test password", false)
	in := Install{ID: strings.Repeat("1", 32), TeamID: teamOf(t, e, a), AccountID: a, Name: "One", URL: "https://gw.example.test",
		InstallID: gwInstallID, SealedKey: []byte{1}, CreatedAt: e.clock.Now()}
	if err := e.store.CreateInstall(in); err != nil {
		t.Fatal(err)
	}
	// Another member of the same team adding it again is refused.
	dev := e.addAccount("dev@example.test", "a long test password", false)
	if _, err := e.store.db.Exec(`UPDATE memberships SET team_id = ?, role = 'developer' WHERE account_id = ?`, in.TeamID, dev); err != nil {
		t.Fatal(err)
	}
	again := in
	again.ID, again.AccountID, again.Name = strings.Repeat("2", 32), dev, "Two"
	if err := e.store.CreateInstall(again); err != ErrInstallTaken {
		t.Fatalf("the same gateway twice in one team: %v", err)
	}
	elsewhere := in
	elsewhere.ID, elsewhere.AccountID, elsewhere.TeamID = strings.Repeat("3", 32), other, teamOf(t, e, other)
	if err := e.store.CreateInstall(elsewhere); err != nil {
		t.Fatalf("the same gateway in another team: %v", err)
	}
	// A different account and gateway install id, so only the explicit
	// guard on the team id can refuse it, not a uniqueness check.
	third := e.addAccount("third@example.test", "a long test password", false)
	noTeam := in
	noTeam.ID, noTeam.TeamID, noTeam.AccountID, noTeam.InstallID = strings.Repeat("4", 32), 0, third, "0123456789abcdef0123456789abcdef"
	// The database's own foreign key would refuse team 0 too, so check
	// that the explicit guard is what answered.
	if err := e.store.CreateInstall(noTeam); err == nil || err.Error() != "an install must belong to a team" {
		t.Fatalf("an install without a team: %v", err)
	}
}
