package recipes_test

import (
	"slices"
	"testing"

	recipesfs "github.com/hatch-work/hatchyard/recipes"

	"github.com/hatch-work/hatchyard/internal/recipes"
)

func TestChoosePrefixes(t *testing.T) {
	all, err := recipes.LoadAll(recipesfs.FS, recipes.BuiltinTypes)
	if err != nil {
		t.Fatal(err)
	}
	umami := all["umami"]
	for _, c := range []struct {
		name, app string
		want      map[string]string
		taken     []string
		got       string
	}{
		{"free: the recipe's", "a", nil, nil, "stats"},
		{"taken: the app's name", "shop", nil, []string{"stats.example.com"}, "shop"},
		{"taken written another way", "shop", nil, []string{"STATS.example.com."}, "shop"},
		{"through a wildcard: numbered", "shop", nil, []string{"*.example.com"}, ""},
		{"name taken too: numbered", "shop", nil, []string{"stats.example.com", "shop.example.com"}, "stats-2"},
		{"and the next", "shop", nil, []string{"stats.example.com", "shop.example.com", "stats-2.example.com"}, "stats-3"},
		{"a free wish", "shop", map[string]string{"http": "web"}, nil, "web"},
		{"a reserved wish is passed over", "shop", map[string]string{"http": "gitea"}, nil, "stats"},
		{"a wish that is no label is passed over", "shop", map[string]string{"http": "Not A Label"}, nil, "stats"},
	} {
		got, err := recipes.ChoosePrefixes(umami, c.app, "example.com", c.want, c.taken)
		if c.got == "" {
			if err == nil {
				t.Errorf("%s: %v, want no free address", c.name, got)
			}
			continue
		}
		if err != nil || got["http"] != c.got {
			t.Errorf("%s: %v %v, want %s", c.name, got, err, c.got)
		}
	}
	// What Resolve serves is what was chosen.
	p, _ := recipes.ChoosePrefixes(umami, "shop", "example.com", nil, []string{"stats.example.com"})
	if hs := recipes.PlannedHosts(umami, "shop", "example.com", p); !slices.Equal(hs, []string{"shop.example.com"}) {
		t.Errorf("planned %v", hs)
	}
	// None kept: the recipe's, as for an app recorded before.
	if hs := recipes.PlannedHosts(umami, "shop", "example.com", nil); !slices.Equal(hs, []string{"stats.example.com"}) {
		t.Errorf("planned without prefixes %v", hs)
	}
}
