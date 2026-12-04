// Package deploy holds the files that put hatchyard on a machine. The
// one-line installer is embedded, so the console can hand the reviewed copy
// to a server it orders instead of fetching one at boot.
package deploy

import _ "embed"

// InstallScript is install.sh, byte for byte.
//
//go:embed install.sh
var InstallScript string
