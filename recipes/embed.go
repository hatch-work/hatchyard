// Package recipes embeds the recipes Hatchyard ships with, so a release
// carries the recipes it was tested with. Community recipes come from the
// signed registry index later (section 5 of the engine spec).
package recipes

import "embed"

// FS holds recipes/<name>/recipe.yaml.
//
//go:embed */recipe.yaml
var FS embed.FS
