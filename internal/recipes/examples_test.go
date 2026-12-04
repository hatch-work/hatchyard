package recipes_test

import (
	"os"
	"testing"

	"github.com/hatch-work/hatchyard/internal/recipes"
	recipesfs "github.com/hatch-work/hatchyard/recipes"
)

// The shipped recipes load and pass every rule, together.
func TestShippedRecipesLoad(t *testing.T) {
	all, err := recipes.LoadAll(recipesfs.FS, recipes.BuiltinTypes)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"uptime-kuma", "open-webui", "postgres"} {
		if all[n] == nil {
			t.Errorf("recipe %s missing", n)
		}
	}
}

// The three examples of section 2 of the engine spec pass too.
func TestSpecExamplesLoad(t *testing.T) {
	all, err := recipes.LoadAll(os.DirFS("testdata/examples"), recipes.BuiltinTypes)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 4 {
		t.Fatalf("got %d recipes, want 4", len(all))
	}
	if all["linkding"].Source.Build == nil {
		t.Error("linkding should be a build")
	}
	if got := all["chat-ui"].Strategy(); got != "bluegreen" {
		t.Errorf("chat-ui strategy %s, want bluegreen", got)
	}
	if got := all["linkding"].Strategy(); got != "recreate" {
		t.Errorf("linkding strategy %s, want recreate", got)
	}
}
