package recipes

import (
	"slices"
	"testing"

	"github.com/hatch-work/hatchyard/internal/config"
)

// The policy's app sizes (apps.max_size) are the recipes' size presets, in
// the same order.
func TestPolicySizesAreRecipeSizes(t *testing.T) {
	if !slices.Equal(config.AppSizes, SizeNames) {
		t.Fatalf("config.AppSizes %v, recipes.SizeNames %v", config.AppSizes, SizeNames)
	}
}
