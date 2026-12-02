// Package bundles embeds the marketplace so a release carries the bundles it
// was tested with.
package bundles

import "embed"

// FS holds bundles/<name>/*. Top-level files such as README.md and
// index.yaml are not matched by the pattern.
//
//go:embed */*
var FS embed.FS
