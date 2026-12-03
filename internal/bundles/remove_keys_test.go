package bundles

import "testing"

// A plain remove keeps the data and generated passwords, but the bundle's
// gateway keys stop working: their grants name tools that are gone. A
// later add makes a fresh key.
func TestRemoveRevokesGrantKeys(t *testing.T) {
	e := newEnv(t, testFS(nil))
	e.mustAdd("git")
	e.mustAdd("ci", "git")
	oldKey := e.gw.secret("ci", "scans-key")
	pw := e.gw.secret("ci", "admin-password")
	e.rec.calls = nil
	if err := e.remove("ci", false, "git", "ci"); err != nil {
		t.Fatal(err)
	}
	for _, c := range []string{"gw.RevokeKey ci-scans-key", "gw.DeleteSecret ci/scans-key"} {
		if !e.rec.has(c) {
			t.Errorf("%s was not called: %q", c, e.rec.all())
		}
	}
	for _, c := range []string{"gw.DeleteSecret ci/admin-password", "kube.DeletePVCs", "kube.DeleteNamespace"} {
		if e.rec.has(c) {
			t.Errorf("%s was called without purge", c)
		}
	}
	if e.gw.keys["ci-scans-key"] != "revoked" {
		t.Error("the scans key is still active")
	}
	if e.gw.secret("ci", "scans-key") != "" {
		t.Error("the revoked key is still stored")
	}
	if e.gw.secret("ci", "admin-password") != pw {
		t.Error("the admin password was changed or deleted")
	}
	// Removing again is fine: the key is revoked and the secret gone.
	if err := e.remove("ci", false, "git", "ci"); err != nil {
		t.Fatalf("second remove: %v", err)
	}

	e.rec.calls = nil
	e.mustAdd("ci", "git")
	if !e.rec.has("gw.CreateKey ci-scans-key") {
		t.Errorf("no fresh key: %q", e.rec.all())
	}
	if e.gw.keys["ci-scans-key"] != "active" {
		t.Error("the new key is not active")
	}
	if nk := e.gw.secret("ci", "scans-key"); nk == "" || nk == oldKey {
		t.Error("the stored key was not replaced by a fresh one")
	}
	if e.gw.secret("ci", "admin-password") != pw {
		t.Error("re-adding changed the admin password")
	}
}
