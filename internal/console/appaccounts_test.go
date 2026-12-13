package console

import (
	"strings"
	"testing"
)

// The app accounts' tables come right after the door's, numbered 54.
func TestAppAccountsMigrationIsNext(t *testing.T) {
	if len(migrations) < 54 || migrations[52] != doorMigration || migrations[53] != appAccountsMigration {
		t.Fatal("appAccountsMigration is not migration 54, right after doorMigration")
	}
}

// App clients are a<n>, n from 10 and never used twice; bundle clients b<gw>-<bundle>.
// Calling again keeps the id and the secret; each is a slug of at most 40.
func TestAppClientIDs(t *testing.T) {
	f := newDoorFix(t)
	st, now := f.e.store, f.e.clock.Now()
	app1, app2 := strings.Repeat("1", 32), strings.Repeat("2", 32)
	id1, made, err := st.putAppClient(f.gw, app1, hashToken("s1"), []string{"https://crm.acme.example.test/cb"}, now)
	if err != nil || !made || id1 != "a10" {
		t.Fatalf("first app: %q %v %v", id1, made, err)
	}
	again, made, err := st.putAppClient(f.gw, app1, hashToken("other"), []string{"https://crm.acme.example.test/cb2"}, now)
	if err != nil || made || again != id1 {
		t.Fatalf("again: %q %v %v", again, made, err)
	}
	c, err := st.OAuthClient(id1)
	if err != nil || c.SecretHash != hashToken("s1") || len(c.RedirectURIs) != 1 || c.RedirectURIs[0] != "https://crm.acme.example.test/cb2" {
		t.Fatalf("client after the second call: %+v (%v)", c, err)
	}
	id2, _, err := st.putAppClient(f.gw, app2, hashToken("s2"), nil, now)
	if err != nil || id2 != "a11" {
		t.Fatalf("second app: %q %v", id2, err)
	}
	// A removed client's number is never given again.
	if _, err := st.db.Exec(`DELETE FROM app_clients WHERE client_id = ?`, id2); err != nil {
		t.Fatal(err)
	}
	if _, err := st.OAuthClient(id2); err == nil {
		t.Fatal("the client's oauth_clients row outlived it")
	}
	id3, _, err := st.putAppClient(f.gw, app2, hashToken("s3"), nil, now)
	if err != nil || id3 != "a12" {
		t.Fatalf("after a delete: %q %v", id3, err)
	}
	b, made, err := st.putAppClient(f.gw, "bundle:gitea", hashToken("s4"), nil, now)
	if err != nil || !made || b != "b"+gwNum(f.gw)+"-gitea" {
		t.Fatalf("bundle: %q %v %v", b, made, err)
	}
	for _, id := range []string{id1, id3, b} {
		if !isAppClientID(id) || !slugRE.MatchString(id) || len(id) > 40 {
			t.Errorf("%s is not a good app client id", id)
		}
	}
	// The server going takes its clients with it.
	if _, err := st.db.Exec(`DELETE FROM mcp_gateways WHERE id = ?`, f.gw); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := st.db.QueryRow(`SELECT count(*) FROM oauth_clients WHERE id IN (?, ?, ?)`, id1, id3, b).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d clients left after the server went (%v)", n, err)
	}
}

func TestIsAppClientID(t *testing.T) {
	for _, id := range []string{"a1", "a42", "a" + strings.Repeat("9", 18), "b1-gitea", "b7-jenkins", "b" + strings.Repeat("9", 18) + "-jenkins"} {
		if !isAppClientID(id) {
			t.Errorf("%s is an app client", id)
		}
	}
	for _, id := range []string{"a", "a0", "a01", "a1x", "a" + strings.Repeat("9", 19), "b1", "b0-gitea", "b1-immich", "b1-gitea-x",
		"gw-1", "hatch", "xa1", "A1", "b01-gitea"} {
		if isAppClientID(id) {
			t.Errorf("%s is not an app client", id)
		}
	}
	for _, app := range []string{strings.Repeat("a", 32), "0123456789abcdef0123456789abcdef", "bundle:gitea", "bundle:jenkins"} {
		if !appValueOK(app) {
			t.Errorf("%s is a good app", app)
		}
	}
	for _, app := range []string{"", strings.Repeat("A", 32), strings.Repeat("a", 31), strings.Repeat("a", 33), "bundle:", "bundle:immich", "gitea", "bundle:gitea "} {
		if appValueOK(app) {
			t.Errorf("%q is not a good app", app)
		}
	}
}

// No one makes an app client's id by hand, nor gives one a secret.
func TestAppClientIDsAreKept(t *testing.T) {
	for _, id := range []string{"a10", "a42", "a00", "b7-gitea", "b7-jenkins", "b12-anything"} {
		c := oidcHatch
		c.ID = id
		if err := CheckClient(c); err == nil || !strings.Contains(err.Error(), "kept for the apps") {
			t.Errorf("CheckClient(%s): %v", id, err)
		}
	}
	for _, id := range []string{"hatch", "ab1", "app", "b-gitea", "bob"} {
		c := oidcHatch
		c.ID = id
		if err := CheckClient(c); err != nil {
			t.Errorf("CheckClient(%s): %v", id, err)
		}
	}
	f := newDoorFix(t)
	id, _, err := f.e.store.putAppClient(f.gw, strings.Repeat("1", 32), hashToken("s"), nil, f.e.clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewClientSecret(f.e.store, id, f.e.clock.Now()); err == nil {
		t.Fatal("an app client got a secret by hand")
	}
}
