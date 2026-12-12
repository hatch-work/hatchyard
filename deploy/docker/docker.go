// Package docker holds the Docker edition's compose file
// (docs/specs/2026-12-12-docker-edition.md, section 3): the one file a
// self-hoster downloads, with Caddy's starting config inside it. It is
// embedded so the release and the install command hand out the reviewed
// copy.
package docker

import _ "embed"

// Compose is compose.yaml, byte for byte.
//
//go:embed compose.yaml
var Compose []byte
