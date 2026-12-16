package recipes_test

import (
	"slices"
	"testing"

	"github.com/hatch-work/hatchyard/internal/recipes"
	recipesfs "github.com/hatch-work/hatchyard/recipes"
)

func TestListedField(t *testing.T) {
	for _, c := range []struct {
		name, extra string
		unlisted    bool
	}{
		{"absent", "", false},
		{"true", "listed: true\n", false},
		{"false", "listed: false\n", true},
	} {
		r, vs := parse(t, base+c.extra)
		if vs != nil {
			t.Fatalf("%s: %v", c.name, vs)
		}
		if r.Unlisted() != c.unlisted {
			t.Errorf("%s: Unlisted() = %v, want %v", c.name, r.Unlisted(), c.unlisted)
		}
	}
	if _, vs := parse(t, base+"listed: no thanks\n"); vs == nil {
		t.Error("listed took a value that is not true or false")
	}
}

// The console's test page: shipped, valid, unlisted, with no listing, and
// small enough to run on any server.
func TestCanaryRecipe(t *testing.T) {
	all, err := recipes.LoadShipped(recipesfs.FS, recipes.BuiltinTypes)
	if err != nil {
		t.Fatal(err)
	}
	r, ok := all["canary"]
	if !ok {
		t.Fatal("the canary recipe is not shipped")
	}
	if !r.Unlisted() {
		t.Error("canary must say listed: false")
	}
	if r.Listing != nil || r.Verified() {
		t.Error("canary carries a listing; an unlisted recipe needs none")
	}
	if r.RunsAsRoot() || r.Run.User == nil || !r.Run.ReadOnlyRoot {
		t.Error("canary must run as a non-root user with a read-only root")
	}
	if len(r.Needs) != 0 || len(r.Requires) != 0 || len(r.Config) != 0 || r.Bootstrap != nil {
		t.Error("canary must need nothing and ask nothing")
	}
	if len(r.Run.Volumes) != 1 || r.Run.Volumes[0].Path != "/www" || r.Backup != nil {
		t.Error("canary keeps its page on one volume at /www, backed up as files")
	}
	if len(r.Hosts) != 1 || r.Health.HTTP == nil || r.Health.HTTP.Path != "/" {
		t.Error("canary needs a host and an http health check on /")
	}
	if _, never, err := recipes.ParseSleep(r.Sleep); err != nil || never {
		t.Error("canary must be able to sleep")
	}
	if !slices.Equal(r.Maintainers, []string{"hatch-work"}) {
		t.Errorf("maintainers %v", r.Maintainers)
	}
	// Every other shipped recipe stays listed.
	for n, o := range all {
		if n != "canary" && o.Unlisted() {
			t.Errorf("%s is unlisted", n)
		}
	}
}
