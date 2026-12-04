package recipes

import (
	"strings"
	"testing"
	"testing/fstest"
)

func TestCheckHostsWildcards(t *testing.T) {
	r := &Resolved{Hosts: []ResolvedHost{{Host: "status.example.com", Port: "http"}}}
	for _, tc := range []struct {
		existing []string
		refused  bool
	}{
		{[]string{"*.example.com"}, true},
		{[]string{"*.EXAMPLE.com."}, true},
		{[]string{"*.other.example.com"}, false},
		{[]string{"*.com"}, false}, // one label only, as an Ingress wildcard
		{[]string{"gitea.example.com"}, false},
		{[]string{"status.example.com"}, true},
	} {
		err := r.CheckHosts(tc.existing)
		if (err != nil) != tc.refused {
			t.Errorf("%v: err %v, refused want %v", tc.existing, err, tc.refused)
		}
	}
}

func TestDigestCoversDependencies(t *testing.T) {
	app := "recipe: 1\nname: app\nrequires:\n  - recipe: db\n    as: db\n"
	fsys := fstest.MapFS{
		"app/recipe.yaml": {Data: []byte(app)},
		"db/recipe.yaml":  {Data: []byte("recipe: 1\nname: db\nversion: \"16\"\n")},
	}
	a, err := Digest(fsys, "app")
	if err != nil {
		t.Fatal(err)
	}
	fsys["db/recipe.yaml"] = &fstest.MapFile{Data: []byte("recipe: 1\nname: db\nversion: \"17\"\n")}
	b, err := Digest(fsys, "app")
	if err != nil {
		t.Fatal(err)
	}
	if a == b {
		t.Fatal("a change in a dependency does not change the digest")
	}
	delete(fsys, "db/recipe.yaml")
	if _, err := Digest(fsys, "app"); err == nil || !strings.Contains(err.Error(), "no recipe named db") {
		t.Fatalf("missing dependency: %v", err)
	}
}
