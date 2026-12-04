// Package recipes embeds the recipes Hatchyard ships with, so a release
// carries the recipes it was tested with. Community recipes come from the
// signed registry index later (section 5 of the engine spec).
package recipes

import "embed"

// FS holds recipes/<name>/recipe.yaml and the listing files next to it: the
// icon (icon.svg) and screenshots (*.png, *.webp) the console serves on the
// marketplace. ASSETS.md, where each file's source and licence are
// recorded, is embedded too and never served.
//
//go:embed */*
var FS embed.FS
