// Package templates embeds the stack templates Hatchyard ships with: each
// folder holds template.yaml, a README.md and the starter code pushed into
// the team's Gitea at install. The format is
// docs/specs/2026-12-04-hatchyard-templates.md.
package templates

import "embed"

// FS holds templates/<name>/template.yaml, icon.svg, README.md and starter/.
//
//go:embed */template.yaml */icon.svg */README.md all:*/starter
var FS embed.FS
